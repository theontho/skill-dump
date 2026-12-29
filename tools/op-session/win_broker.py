#!/usr/bin/env python3
"""Windows per-user named-pipe broker for op-session.

Security model:
- The background broker listens on a per-user local named pipe
  (`\\\\.\\pipe\\op-session-<USER_SID>`) with `PIPE_REJECT_REMOTE_CLIENTS`,
  `FILE_FLAG_FIRST_PIPE_INSTANCE` on its first instance, and an explicit SDDL
  granting access only to `SYSTEM` and the owning user's SID (adding a Medium
  mandatory label when started from an elevated shell so Medium-integrity shells
  of the same user can still connect while Low-integrity sandboxes and all other
  users are denied by the kernel).
- Clients validate that the pipe name is in the local `\\\\.\\pipe\\` namespace,
  connect with `SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION`, and verify
  the pipe owner is the current user, `Administrators`, or `SYSTEM` before
  sending any request. The broker verifies each client's process token SID
  matches the owning user.
- In CLI password sign-in mode, the 1Password session token (`OP_SESSION_*`) is
  passed once over an anonymous stdin pipe to the broker and held strictly in
  broker memory — never written to disk, command-line arguments, user profiles,
  or logs.
- In desktop-app mode, the broker process itself executes `op` sign-in,
  keepalives, and client commands as its direct children so 1Password desktop
  authorization remains bound to the broker process across all user shells.
- Commands execute via `subprocess.Popen(..., shell=False)` with framed duplex
  overlapped pipe I/O preserving exact argv, cwd, piped/redirected stdin,
  unbuffered stdout/stderr, and exit code.
"""

from __future__ import annotations

import json
import ntpath
import os
from pathlib import Path
import re
import shutil
import struct
import subprocess
import sys
import threading
import time
from typing import BinaryIO, Callable, Mapping, TypedDict, cast


class _ReplyRequired(TypedDict):
    code: int


class Reply(_ReplyRequired, total=False):
    remaining: int
    expires: int
    auth_mode: str
    error: str


class BrokerInit(TypedDict, total=False):
    auth_mode: str
    duration: float
    account: str
    session_var: str
    session_token: str
    op_exe: str
    address: str
    email: str
    shorthand: str


FRAME_REQ = b"R"
FRAME_STDIN = b"I"
FRAME_STDOUT = b"O"
FRAME_STDERR = b"E"
FRAME_REPLY = b"Y"
MAX_CONTROL_BYTES = 65536
STREAM_CHUNK = 16384

# Explicit client pipe rights: read/write data & attributes + READ_CONTROL + SYNCHRONIZE,
# deliberately excluding FILE_CREATE_PIPE_INSTANCE (0x0004).
CLIENT_PIPE_ACCESS = 0x0012_0183
ADMIN_SID = "S-1-5-32-544"
SYSTEM_SID = "S-1-5-18"

# Characters interpreted specially by cmd.exe /c that would break exact-argv guarantees.
_BATCH_META_RE = re.compile(r'[&|<>^%!"\r\n]')
_LOCAL_PIPE_RE = re.compile(r"^\\\\\.\\pipe\\([^\\/\0]+)$", re.IGNORECASE)


def validate_local_pipe_name(name: str) -> str:
    """Ensure a named pipe path stays within the local machine pipe namespace."""
    if not _LOCAL_PIPE_RE.fullmatch(name):
        raise ValueError(f"Named pipe must be local (\\\\.\\pipe\\<name>): {name!r}")
    return name


def pipe_sddl(user_sid: str, *, elevated: bool = False) -> str:
    """Build the SDDL securing the broker's per-user named pipe."""
    base = (
        f"D:P(A;;GA;;;{SYSTEM_SID})"
        f"(A;;GA;;;{user_sid})"
    )
    if elevated:
        # Allow Medium-integrity shells of the same user to connect when the
        # broker was started from an elevated shell; keep Low/AppContainer out.
        return f"{base}S:(ML;;NW;;;ME)"
    return base


def resolve_command(args: list[str], *, cwd: str | None = None, path_env: str | None = None) -> list[str]:
    """Resolve executable paths against cwd/PATH and guard .cmd/.bat shims without shell=True."""
    if not args:
        return args
    cmd = args[0]
    has_sep = any(sep in cmd for sep in ("\\", "/"))
    if has_sep:
        if not ntpath.isabs(cmd) and cwd:
            resolved = ntpath.normpath(ntpath.join(cwd, cmd))
        else:
            resolved = cmd
        if not os.path.exists(resolved):
            for ext in os.environ.get("PATHEXT", ".COM;.EXE;.BAT;.CMD").split(";"):
                if ext and os.path.exists(resolved + ext):
                    resolved = resolved + ext
                    break
    else:
        found = shutil.which(cmd, path=path_env)
        resolved = found if found else cmd

    suffix = Path(resolved).suffix.lower()
    if suffix in (".cmd", ".bat"):
        if _BATCH_META_RE.search(resolved):
            raise ValueError("Refusing to run batch path containing cmd.exe metacharacters")
        for arg in args[1:]:
            if _BATCH_META_RE.search(arg):
                raise ValueError(
                    "Refusing to pass cmd.exe metacharacters to batch script; "
                    "invoke cmd.exe explicitly or target an .exe"
                )
        comspec = system_executable("cmd.exe") if sys.platform == "win32" else os.environ.get("COMSPEC", "cmd.exe")
        return [comspec, "/d", "/c", resolved, *args[1:]]
    return [resolved, *args[1:]]


def _parse_reply(value: object) -> Reply:
    if not isinstance(value, dict):
        raise RuntimeError("Invalid reply from op-session broker")
    fields = cast("dict[str, object]", value)
    if (not isinstance(fields.get("code"), int)
            or ("remaining" in fields and not isinstance(fields["remaining"], int))
            or ("expires" in fields and not isinstance(fields["expires"], int))
            or ("auth_mode" in fields and not isinstance(fields["auth_mode"], str))
            or ("error" in fields and not isinstance(fields["error"], str))):
        raise RuntimeError("Invalid reply from op-session broker")
    return cast(Reply, fields)


def _command_arguments(value: object) -> list[str] | None:
    if not isinstance(value, list) or not value:
        return None
    arguments: list[str] = []
    for item in cast("list[object]", value):
        if not isinstance(item, str) or "\0" in item:
            return None
        arguments.append(item)
    return arguments


if sys.platform == "win32":
    import ctypes
    from ctypes import wintypes

    _kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    _advapi32 = ctypes.WinDLL("advapi32", use_last_error=True)

    INVALID_HANDLE_VALUE = ctypes.c_void_p(-1).value
    OPEN_EXISTING = 3

    ERROR_FILE_NOT_FOUND = 2
    ERROR_ACCESS_DENIED = 5
    ERROR_BROKEN_PIPE = 109
    ERROR_PIPE_BUSY = 231
    ERROR_NO_DATA = 232
    ERROR_PIPE_NOT_CONNECTED = 233
    ERROR_PIPE_CONNECTED = 535
    ERROR_IO_PENDING = 997

    PIPE_ACCESS_DUPLEX = 0x0000_0003
    FILE_FLAG_FIRST_PIPE_INSTANCE = 0x0008_0000
    FILE_FLAG_OVERLAPPED = 0x4000_0000
    PIPE_TYPE_BYTE = 0x0000_0000
    PIPE_READMODE_BYTE = 0x0000_0000
    PIPE_WAIT = 0x0000_0000
    PIPE_REJECT_REMOTE_CLIENTS = 0x0000_0008
    SECURITY_SQOS_PRESENT = 0x0010_0000
    SECURITY_IDENTIFICATION = 0x0001_0000

    TOKEN_QUERY = 0x0008
    TOKEN_USER_CLASS = 1
    TOKEN_ELEVATION_CLASS = 20
    PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
    SE_KERNEL_OBJECT = 6
    OWNER_SECURITY_INFORMATION = 0x0000_0001
    SDDL_REVISION_1 = 1
    WAIT_OBJECT_0 = 0
    WAIT_TIMEOUT = 0x0000_0102
    INFINITE = 0xFFFF_FFFF
    CREATE_NO_WINDOW = 0x0800_0000
    DETACHED_PROCESS = 0x0000_0008
    CREATE_NEW_CONSOLE = 0x0000_0010
    CREATE_NEW_PROCESS_GROUP = 0x0000_0200
    CREATE_BREAKAWAY_FROM_JOB = 0x0100_0000
    PIPE_BUF = 65536
    MAX_INSTANCES = 32

    class _OVERLAPPED(ctypes.Structure):
        _fields_ = [
            ("Internal", ctypes.c_size_t),
            ("InternalHigh", ctypes.c_size_t),
            ("Offset", wintypes.DWORD),
            ("OffsetHigh", wintypes.DWORD),
            ("hEvent", wintypes.HANDLE),
        ]

    class _SECURITY_ATTRIBUTES(ctypes.Structure):
        _fields_ = [
            ("nLength", wintypes.DWORD),
            ("lpSecurityDescriptor", ctypes.c_void_p),
            ("bInheritHandle", wintypes.BOOL),
        ]

    class _TOKEN_ELEVATION(ctypes.Structure):
        _fields_ = [("TokenIsElevated", wintypes.DWORD)]

    class _SID_AND_ATTRIBUTES(ctypes.Structure):
        _fields_ = [("Sid", ctypes.c_void_p), ("Attributes", wintypes.DWORD)]

    _kernel32.GetCurrentProcess.argtypes = []
    _kernel32.GetCurrentProcess.restype = wintypes.HANDLE
    _kernel32.GetCurrentProcessId.argtypes = []
    _kernel32.GetCurrentProcessId.restype = wintypes.DWORD
    _kernel32.ProcessIdToSessionId.argtypes = [wintypes.DWORD, ctypes.POINTER(wintypes.DWORD)]
    _kernel32.ProcessIdToSessionId.restype = wintypes.BOOL
    _kernel32.OpenProcess.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
    _kernel32.OpenProcess.restype = wintypes.HANDLE
    _kernel32.CloseHandle.argtypes = [wintypes.HANDLE]
    _kernel32.CloseHandle.restype = wintypes.BOOL
    _kernel32.LocalFree.argtypes = [ctypes.c_void_p]
    _kernel32.LocalFree.restype = ctypes.c_void_p
    _kernel32.GetSystemDirectoryW.argtypes = [wintypes.LPWSTR, wintypes.UINT]
    _kernel32.GetSystemDirectoryW.restype = wintypes.UINT
    _kernel32.CreateEventW.argtypes = [ctypes.c_void_p, wintypes.BOOL, wintypes.BOOL, wintypes.LPCWSTR]
    _kernel32.CreateEventW.restype = wintypes.HANDLE
    _kernel32.SetEvent.argtypes = [wintypes.HANDLE]
    _kernel32.SetEvent.restype = wintypes.BOOL
    _kernel32.ResetEvent.argtypes = [wintypes.HANDLE]
    _kernel32.ResetEvent.restype = wintypes.BOOL
    _kernel32.CreateNamedPipeW.argtypes = [
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, wintypes.DWORD,
        wintypes.DWORD, wintypes.DWORD, wintypes.DWORD, ctypes.POINTER(_SECURITY_ATTRIBUTES),
    ]
    _kernel32.CreateNamedPipeW.restype = wintypes.HANDLE
    _kernel32.ConnectNamedPipe.argtypes = [wintypes.HANDLE, ctypes.POINTER(_OVERLAPPED)]
    _kernel32.ConnectNamedPipe.restype = wintypes.BOOL
    _kernel32.DisconnectNamedPipe.argtypes = [wintypes.HANDLE]
    _kernel32.DisconnectNamedPipe.restype = wintypes.BOOL
    _kernel32.FlushFileBuffers.argtypes = [wintypes.HANDLE]
    _kernel32.FlushFileBuffers.restype = wintypes.BOOL
    _kernel32.CreateFileW.argtypes = [
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, ctypes.c_void_p,
        wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE,
    ]
    _kernel32.CreateFileW.restype = wintypes.HANDLE
    _kernel32.WaitNamedPipeW.argtypes = [wintypes.LPCWSTR, wintypes.DWORD]
    _kernel32.WaitNamedPipeW.restype = wintypes.BOOL
    _kernel32.ReadFile.argtypes = [
        wintypes.HANDLE, ctypes.c_void_p, wintypes.DWORD,
        ctypes.POINTER(wintypes.DWORD), ctypes.POINTER(_OVERLAPPED),
    ]
    _kernel32.ReadFile.restype = wintypes.BOOL
    _kernel32.WriteFile.argtypes = [
        wintypes.HANDLE, ctypes.c_void_p, wintypes.DWORD,
        ctypes.POINTER(wintypes.DWORD), ctypes.POINTER(_OVERLAPPED),
    ]
    _kernel32.WriteFile.restype = wintypes.BOOL
    _kernel32.GetOverlappedResult.argtypes = [
        wintypes.HANDLE, ctypes.POINTER(_OVERLAPPED),
        ctypes.POINTER(wintypes.DWORD), wintypes.BOOL,
    ]
    _kernel32.GetOverlappedResult.restype = wintypes.BOOL
    _kernel32.WaitForSingleObject.argtypes = [wintypes.HANDLE, wintypes.DWORD]
    _kernel32.WaitForSingleObject.restype = wintypes.DWORD
    _kernel32.WaitForMultipleObjects.argtypes = [
        wintypes.DWORD, ctypes.POINTER(wintypes.HANDLE), wintypes.BOOL, wintypes.DWORD,
    ]
    _kernel32.WaitForMultipleObjects.restype = wintypes.DWORD
    _kernel32.CancelIoEx.argtypes = [wintypes.HANDLE, ctypes.POINTER(_OVERLAPPED)]
    _kernel32.CancelIoEx.restype = wintypes.BOOL
    _kernel32.GetNamedPipeClientProcessId.argtypes = [wintypes.HANDLE, ctypes.POINTER(wintypes.DWORD)]
    _kernel32.GetNamedPipeClientProcessId.restype = wintypes.BOOL
    _kernel32.GetExitCodeProcess.argtypes = [wintypes.HANDLE, ctypes.POINTER(wintypes.DWORD)]
    _kernel32.GetExitCodeProcess.restype = wintypes.BOOL

    _advapi32.OpenProcessToken.argtypes = [wintypes.HANDLE, wintypes.DWORD, ctypes.POINTER(wintypes.HANDLE)]
    _advapi32.OpenProcessToken.restype = wintypes.BOOL
    _advapi32.GetTokenInformation.argtypes = [
        wintypes.HANDLE, wintypes.DWORD, ctypes.c_void_p, wintypes.DWORD, ctypes.POINTER(wintypes.DWORD),
    ]
    _advapi32.GetTokenInformation.restype = wintypes.BOOL
    _advapi32.ConvertSidToStringSidW.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_void_p)]
    _advapi32.ConvertSidToStringSidW.restype = wintypes.BOOL
    _advapi32.ConvertStringSecurityDescriptorToSecurityDescriptorW.argtypes = [
        wintypes.LPCWSTR, wintypes.DWORD, ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(wintypes.DWORD),
    ]
    _advapi32.ConvertStringSecurityDescriptorToSecurityDescriptorW.restype = wintypes.BOOL
    _advapi32.GetSecurityInfo.argtypes = [
        wintypes.HANDLE, wintypes.DWORD, wintypes.DWORD,
        ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    _advapi32.GetSecurityInfo.restype = wintypes.DWORD

    def _os_error(code: int, message: str = "") -> OSError:
        err = ctypes.WinError(code)
        if message:
            err.strerror = f"{message}: {err.strerror}"
        return err

    def _close_handle(handle: int | None) -> None:
        if handle and handle != INVALID_HANDLE_VALUE:
            _kernel32.CloseHandle(handle)

    def _make_event() -> int:
        ev = cast(int, _kernel32.CreateEventW(None, True, False, None))
        if not ev:
            raise _os_error(ctypes.get_last_error(), "CreateEventW failed")
        return ev

    def system_directory() -> Path:
        buf = ctypes.create_unicode_buffer(32768)
        n = cast(int, _kernel32.GetSystemDirectoryW(buf, len(buf)))
        if n == 0 or n >= len(buf):
            raise _os_error(ctypes.get_last_error(), "GetSystemDirectoryW failed")
        return Path(buf.value)

    def system_executable(relative: str) -> str:
        return str(system_directory() / relative)

    def current_session_id() -> int:
        """Return the Windows Terminal Services session ID (0 for headless/service Session 0)."""
        session_id = wintypes.DWORD(0)
        pid = cast(int, _kernel32.GetCurrentProcessId())
        if not _kernel32.ProcessIdToSessionId(pid, ctypes.byref(session_id)):
            return 1
        return int(session_id.value)

    def _sid_to_string(sid_ptr: int) -> str:
        raw = ctypes.c_void_p()
        if not _advapi32.ConvertSidToStringSidW(sid_ptr, ctypes.byref(raw)):
            raise _os_error(ctypes.get_last_error(), "ConvertSidToStringSidW failed")
        try:
            text = ctypes.wstring_at(raw.value) if raw.value else ""
            if not text:
                raise RuntimeError("Empty SID string")
            return text
        finally:
            if raw.value:
                _kernel32.LocalFree(raw.value)

    def _token_user_sid(process_handle: int) -> str:
        token = wintypes.HANDLE()
        if not _advapi32.OpenProcessToken(process_handle, TOKEN_QUERY, ctypes.byref(token)):
            raise _os_error(ctypes.get_last_error(), "OpenProcessToken failed")
        try:
            needed = wintypes.DWORD(0)
            _advapi32.GetTokenInformation(token, TOKEN_USER_CLASS, None, 0, ctypes.byref(needed))
            if needed.value == 0:
                raise _os_error(ctypes.get_last_error(), "GetTokenInformation(TokenUser) failed")
            buf = (ctypes.c_ubyte * needed.value)()
            if not _advapi32.GetTokenInformation(token, TOKEN_USER_CLASS, buf, needed.value, ctypes.byref(needed)):
                raise _os_error(ctypes.get_last_error(), "GetTokenInformation(TokenUser) failed")
            sa = _SID_AND_ATTRIBUTES.from_buffer(buf)
            if not sa.Sid:
                raise RuntimeError("Missing SID in TOKEN_USER")
            return _sid_to_string(sa.Sid)
        finally:
            _close_handle(token.value)

    def current_user_sid() -> str:
        """Return the current process user's SID string (S-1-5-21-...)."""
        return _token_user_sid(cast(int, _kernel32.GetCurrentProcess()))

    def is_elevated() -> bool:
        """Return True if the current process holds an elevated Administrator token."""
        token = wintypes.HANDLE()
        if not _advapi32.OpenProcessToken(_kernel32.GetCurrentProcess(), TOKEN_QUERY, ctypes.byref(token)):
            return False
        try:
            elev = _TOKEN_ELEVATION()
            needed = wintypes.DWORD(0)
            if not _advapi32.GetTokenInformation(
                token, TOKEN_ELEVATION_CLASS, ctypes.byref(elev),
                ctypes.sizeof(elev), ctypes.byref(needed),
            ):
                return False
            return bool(elev.TokenIsElevated)
        finally:
            _close_handle(token.value)

    def default_pipe_name(user_sid: str | None = None) -> str:
        override = os.environ.get("OP_SESSION_PIPE", "").strip()
        if override:
            return validate_local_pipe_name(override)
        return validate_local_pipe_name(f"\\\\.\\pipe\\op-session-{user_sid or current_user_sid()}")

    def _verify_pipe_owner(handle: int, expected_user_sid: str) -> None:
        owner = ctypes.c_void_p()
        sd = ctypes.c_void_p()
        rc = cast(int, _advapi32.GetSecurityInfo(
            handle, SE_KERNEL_OBJECT, OWNER_SECURITY_INFORMATION,
            ctypes.byref(owner), None, None, None, ctypes.byref(sd),
        ))
        if rc != 0:
            raise _os_error(rc, "GetSecurityInfo failed")
        try:
            if not owner.value:
                raise RuntimeError("Pipe has no owner SID")
            owner_sid = _sid_to_string(owner.value)
        finally:
            if sd.value:
                _kernel32.LocalFree(sd.value)
        if owner_sid not in {expected_user_sid, ADMIN_SID, SYSTEM_SID}:
            raise RuntimeError(f"Refusing to trust named pipe owned by unexpected SID {owner_sid}")

    def _verify_client_sid(pipe_handle: int, expected_user_sid: str) -> bool:
        pid = wintypes.DWORD(0)
        if not _kernel32.GetNamedPipeClientProcessId(pipe_handle, ctypes.byref(pid)) or pid.value == 0:
            return False
        proc = cast(int, _kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid.value))
        if not proc:
            return False
        try:
            return _token_user_sid(proc) == expected_user_sid
        except OSError:
            return False
        finally:
            _close_handle(proc)

    def _make_sd(sddl: str) -> ctypes.c_void_p:
        sd = ctypes.c_void_p()
        if not _advapi32.ConvertStringSecurityDescriptorToSecurityDescriptorW(
            sddl, SDDL_REVISION_1, ctypes.byref(sd), None,
        ):
            raise _os_error(ctypes.get_last_error(), "ConvertStringSecurityDescriptorToSecurityDescriptorW failed")
        return sd

    def _create_pipe_instance(name: str, sd: ctypes.c_void_p, *, first: bool) -> int:
        validate_local_pipe_name(name)
        sa = _SECURITY_ATTRIBUTES(
            nLength=ctypes.sizeof(_SECURITY_ATTRIBUTES),
            lpSecurityDescriptor=sd.value,
            bInheritHandle=False,
        )
        open_mode = PIPE_ACCESS_DUPLEX | FILE_FLAG_OVERLAPPED | (FILE_FLAG_FIRST_PIPE_INSTANCE if first else 0)
        pipe_mode = PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_WAIT | PIPE_REJECT_REMOTE_CLIENTS
        h = cast(int, _kernel32.CreateNamedPipeW(
            name, open_mode, pipe_mode, MAX_INSTANCES, PIPE_BUF, PIPE_BUF, 0, ctypes.byref(sa),
        ))
        if h == INVALID_HANDLE_VALUE:
            err = ctypes.get_last_error()
            if first and err == ERROR_ACCESS_DENIED:
                raise RuntimeError("An op-session broker is already running")
            raise _os_error(err, f"CreateNamedPipeW({name}) failed")
        return h

    def _pipe_io(handle: int, event: int, buf: ctypes.Array[ctypes.c_char], count: int, *, read: bool, timeout_ms: int) -> int:
        _kernel32.ResetEvent(event)
        ov = _OVERLAPPED(hEvent=event)
        transferred = wintypes.DWORD(0)
        fn = _kernel32.ReadFile if read else _kernel32.WriteFile
        ok = bool(fn(handle, buf, count, ctypes.byref(transferred), ctypes.byref(ov)))
        if ok:
            return int(transferred.value)
        err = ctypes.get_last_error()
        if err in (ERROR_BROKEN_PIPE, ERROR_PIPE_NOT_CONNECTED, ERROR_NO_DATA):
            return 0
        if err != ERROR_IO_PENDING:
            raise _os_error(err, "Pipe read failed" if read else "Pipe write failed")
        wait_rc = cast(int, _kernel32.WaitForSingleObject(event, timeout_ms))
        if wait_rc != WAIT_OBJECT_0:
            _kernel32.CancelIoEx(handle, ctypes.byref(ov))
            _kernel32.GetOverlappedResult(handle, ctypes.byref(ov), ctypes.byref(transferred), True)
            if wait_rc == WAIT_TIMEOUT:
                raise TimeoutError("Timed out waiting on op-session pipe")
            raise RuntimeError("op-session pipe wait failed")
        if not _kernel32.GetOverlappedResult(handle, ctypes.byref(ov), ctypes.byref(transferred), True):
            err = ctypes.get_last_error()
            if err in (ERROR_BROKEN_PIPE, ERROR_PIPE_NOT_CONNECTED, ERROR_NO_DATA):
                return 0
            raise _os_error(err, "GetOverlappedResult failed")
        return int(transferred.value)

    def _read_exact(handle: int, event: int, size: int, timeout_ms: int = INFINITE) -> bytes:
        out = bytearray()
        while len(out) < size:
            need = size - len(out)
            buf = ctypes.create_string_buffer(need)
            n = _pipe_io(handle, event, buf, need, read=True, timeout_ms=timeout_ms)
            if n == 0:
                raise EOFError("op-session broker disconnected before returning a result")
            out.extend(buf.raw[:n])
        return bytes(out)

    def _write_all(handle: int, event: int, data: bytes, timeout_ms: int = INFINITE) -> None:
        view = memoryview(data)
        off = 0
        while off < len(view):
            chunk = bytes(view[off:off + 65536])
            buf = ctypes.create_string_buffer(chunk, len(chunk))
            n = _pipe_io(handle, event, buf, len(chunk), read=False, timeout_ms=timeout_ms)
            if n == 0:
                raise BrokenPipeError("op-session pipe closed during write")
            off += n

    def _send_frame(handle: int, event: int, kind: bytes, payload: bytes, timeout_ms: int = INFINITE) -> None:
        header = struct.pack("!cI", kind, len(payload))
        _write_all(handle, event, header + payload, timeout_ms=timeout_ms)

    def _recv_frame(handle: int, event: int, max_len: int, timeout_ms: int = INFINITE) -> tuple[bytes, bytes]:
        header = _read_exact(handle, event, 5, timeout_ms=timeout_ms)
        kind, size = struct.unpack("!cI", header)
        if size > max_len:
            raise ValueError(f"Frame payload exceeds limit ({size} > {max_len})")
        payload = _read_exact(handle, event, size, timeout_ms=timeout_ms) if size else b""
        return kind, payload

    def _connect_pipe(name: str, expected_user_sid: str) -> int:
        validate_local_pipe_name(name)
        deadline = time.monotonic() + 2.0
        while True:
            flags = FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION
            h = cast(int, _kernel32.CreateFileW(
                name, CLIENT_PIPE_ACCESS, 0, None, OPEN_EXISTING, flags, None,
            ))
            if h != INVALID_HANDLE_VALUE:
                try:
                    _verify_pipe_owner(h, expected_user_sid)
                except Exception:
                    _close_handle(h)
                    raise
                return h
            err = ctypes.get_last_error()
            if err == ERROR_FILE_NOT_FOUND:
                raise FileNotFoundError(name)
            if err == ERROR_PIPE_BUSY and time.monotonic() < deadline:
                _kernel32.WaitNamedPipeW(name, 200)
                continue
            raise _os_error(err, f"Cannot connect to {name}")

    def request(
        payload: Mapping[str, object],
        *,
        pipe: str | None = None,
        stdin_stream: BinaryIO | None = None,
        stdout_stream: BinaryIO | None = None,
        stderr_stream: BinaryIO | None = None,
    ) -> Reply:
        """Send a request to the Windows op-session broker and stream stdio for exec."""
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name()
        user_sid = current_user_sid()
        handle = _connect_pipe(target, user_sid)
        read_ev = _make_event()
        write_ev = _make_event()
        stdin_done = threading.Event()
        stdin_lock = threading.Lock()
        stdin_errors: list[Exception] = []
        try:
            body = json.dumps(payload).encode()
            if len(body) > MAX_CONTROL_BYTES:
                raise ValueError("Command request exceeds 64 KiB")
            _send_frame(handle, write_ev, FRAME_REQ, body, timeout_ms=5000)

            action = payload.get("action")
            if action == "exec" and payload.get("has_stdin") and stdin_stream is not None:
                stdin_fd: int | None = None
                try:
                    stdin_fd = stdin_stream.fileno()
                except (OSError, AttributeError, ValueError):
                    stdin_fd = None

                def _pump_stdin() -> None:
                    pump_ev = _make_event()
                    try:
                        while not stdin_done.is_set():
                            if stdin_fd is not None:
                                # Raw os.read avoids holding BufferedReader's C lock across a
                                # blocking pipe read, which would abort Python 3.13+ shutdown.
                                chunk = os.read(stdin_fd, STREAM_CHUNK)
                            else:
                                chunk = stdin_stream.read(STREAM_CHUNK)
                            with stdin_lock:
                                if stdin_done.is_set():
                                    break
                                if not chunk:
                                    _send_frame(handle, pump_ev, FRAME_STDIN, b"", timeout_ms=INFINITE)
                                    break
                                _send_frame(handle, pump_ev, FRAME_STDIN, chunk, timeout_ms=INFINITE)
                    except (OSError, EOFError, RuntimeError, TimeoutError) as err:
                        if not stdin_done.is_set():
                            stdin_errors.append(err)
                            _kernel32.CancelIoEx(handle, None)
                    finally:
                        _close_handle(pump_ev)

                threading.Thread(target=_pump_stdin, daemon=True).start()

            while True:
                kind, data = _recv_frame(handle, read_ev, max_len=max(MAX_CONTROL_BYTES, STREAM_CHUNK * 4))
                if kind == FRAME_STDOUT:
                    if stdout_stream is not None and data:
                        stdout_stream.write(data)
                        stdout_stream.flush()
                elif kind == FRAME_STDERR:
                    if stderr_stream is not None and data:
                        stderr_stream.write(data)
                        stderr_stream.flush()
                elif kind == FRAME_REPLY:
                    return _parse_reply(json.loads(data))
                else:
                    raise RuntimeError(f"Unexpected frame from op-session broker: {kind!r}")
        except (EOFError, OSError, RuntimeError) as error:
            if stdin_errors:
                raise RuntimeError(f"Failed forwarding stdin to op-session broker: {stdin_errors[0]}") from None
            if isinstance(error, EOFError):
                raise RuntimeError(str(error)) from None
            raise
        finally:
            stdin_done.set()
            _kernel32.CancelIoEx(handle, None)
            with stdin_lock:
                _close_handle(read_ev)
                _close_handle(write_ev)
                _close_handle(handle)

    def pid_alive(pid: int) -> bool:
        proc = cast(int, _kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid))
        if not proc:
            return False
        try:
            code = wintypes.DWORD(0)
            if not _kernel32.GetExitCodeProcess(proc, ctypes.byref(code)):
                return False
            return code.value == 259  # STILL_ACTIVE
        finally:
            _close_handle(proc)

    def pending_file(state_dir: Path) -> Path:
        return state_dir / "pending.pid"

    def write_pending(state_dir: Path, pid: int | None = None) -> None:
        state_dir.mkdir(parents=True, exist_ok=True)
        pending_file(state_dir).write_text(f"{pid or os.getpid()}\n", encoding="utf-8")

    def clear_pending(state_dir: Path, *, expected_pid: int | None = None) -> None:
        path = pending_file(state_dir)
        if expected_pid is not None:
            try:
                if int(path.read_text(encoding="utf-8").strip()) != expected_pid:
                    return
            except (OSError, ValueError):
                return
        path.unlink(missing_ok=True)

    def pending(state_dir: Path) -> bool:
        path = pending_file(state_dir)
        try:
            pid = int(path.read_text(encoding="utf-8").strip())
        except (OSError, ValueError):
            return False
        if pid_alive(pid):
            return True
        path.unlink(missing_ok=True)
        return False

    def broker_executable() -> str:
        exe = Path(sys.executable)
        if exe.name.lower() == "python.exe":
            pythonw = exe.with_name("pythonw.exe")
            if pythonw.is_file():
                return str(pythonw)
        return str(exe)

    def console_executable() -> str:
        exe = Path(sys.executable)
        if exe.name.lower() == "pythonw.exe":
            python = exe.with_name("python.exe")
            if python.is_file():
                return str(python)
        return str(exe)

    def spawn_detached_broker(
        script: Path,
        init_payload: BrokerInit,
        *,
        pipe: str | None = None,
        state_root: Path,
        env: Mapping[str, str] | None = None,
    ) -> subprocess.Popen[bytes]:
        """Launch the detached background broker and pass init data strictly via stdin pipe."""
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name()
        exe = broker_executable()
        argv = [
            exe, "-I", str(script), "_serve",
            "--pipe", target,
            "--state-root", str(state_root),
        ]
        base_flags = DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
        spawn_env = dict(env if env is not None else os.environ)
        spawn_env.pop("OP_SECRET_KEY", None)
        try:
            proc = subprocess.Popen(
                argv,
                stdin=subprocess.PIPE,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=spawn_env,
                creationflags=base_flags | CREATE_BREAKAWAY_FROM_JOB,
                close_fds=True,
            )
        except OSError:
            proc = subprocess.Popen(
                argv,
                stdin=subprocess.PIPE,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=spawn_env,
                creationflags=base_flags,
                close_fds=True,
            )
        assert proc.stdin is not None
        encoded = json.dumps(init_payload).encode("utf-8") + b"\n"
        try:
            proc.stdin.write(encoded)
            proc.stdin.flush()
        finally:
            proc.stdin.close()
        return proc

    def launch_console_window(
        argv: list[str],
        *,
        env: Mapping[str, str] | None = None,
    ) -> bool:
        """Open a real interactive Windows console window running argv."""
        base_flags = CREATE_NEW_CONSOLE | CREATE_NEW_PROCESS_GROUP
        spawn_env = dict(env if env is not None else os.environ)
        for flags in (base_flags | CREATE_BREAKAWAY_FROM_JOB, base_flags):
            try:
                subprocess.Popen(
                    argv,
                    env=spawn_env,
                    creationflags=flags,
                    close_fds=True,
                )
                return True
            except OSError:
                if flags == base_flags:
                    return False
        return False

    def serve(
        init_data: BrokerInit,
        *,
        state_dir: Path,
        audit: Callable[[str, str], None],
        record_status: Callable[[str], None],
        append_log: Callable[[str], None],
        authenticate_app: Callable[[str, str, Callable[[str], None], Callable[[str], None]], str] | None = None,
        pipe: str | None = None,
    ) -> int:
        """Run the per-user named-pipe broker until expiry, keepalive failure, or stop."""
        user_sid = current_user_sid()
        elevated = is_elevated()
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name(user_sid)
        auth_mode = init_data.get("auth_mode") or "cli"
        duration = float(init_data.get("duration") or 3600)
        op_exe = init_data.get("op_exe") or shutil.which("op") or "op"
        account = init_data.get("account") or ""
        session_var = init_data.get("session_var") or ""
        session_token = init_data.get("session_token") or ""
        keepalive_interval = float(os.environ.get("AGENT_SESSION_KEEPALIVE_SECONDS") or 45)
        server_keepalive_interval = float(os.environ.get("AGENT_SESSION_SERVER_KEEPALIVE_SECONDS") or 600)

        def _session_env() -> dict[str, str]:
            env = dict(os.environ)
            env.pop("OP_SECRET_KEY", None)
            if auth_mode == "cli":
                env["OP_BIOMETRIC_UNLOCK_ENABLED"] = "false"
                if account:
                    env["OP_ACCOUNT"] = account
                if session_var and session_token:
                    env[session_var] = session_token
            else:
                env.pop("OP_BIOMETRIC_UNLOCK_ENABLED", None)
                if account:
                    env["OP_ACCOUNT"] = account
            return env

        def _run_op_quiet(op_args: list[str]) -> int:
            try:
                cmd = resolve_command([op_exe, *op_args])
                res = subprocess.run(
                    cmd,
                    env=_session_env(),
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    creationflags=CREATE_NO_WINDOW,
                    check=False,
                )
                return res.returncode
            except OSError:
                return 127

        if auth_mode == "app":
            if authenticate_app is None:
                record_status("1Password sign-in failed (missing app authenticator)")
                return 77
            try:
                account = authenticate_app(op_exe, account, record_status, append_log)
            except SystemExit as stop:
                code = stop.code if isinstance(stop.code, int) else 77
                return code if code != 0 else 77
            except Exception as error:
                append_log(f"{error}\n")
                record_status(f"1Password sign-in failed ({error})")
                return 77
        else:
            if not session_var or not session_token:
                record_status("1Password sign-in failed (missing session token)")
                return 77
            record_status("validating 1Password authentication")
            rc = _run_op_quiet(["whoami"])
            if rc != 0:
                record_status(f"validating 1Password authentication failed (exit {rc})")
                return 77

        sd = _make_sd(pipe_sddl(user_sid, elevated=elevated))
        state_lock = threading.Lock()
        audit_lock = threading.Lock()
        slot_sem = threading.Semaphore(MAX_INSTANCES - 1)
        now_mono = time.monotonic()
        now_wall = time.time()
        deadline = now_mono + duration
        expires_wall = int(now_wall + duration)
        active = True
        active_execs = 0
        end_reason = "stopped"
        workers: list[threading.Thread] = []
        stop_ev = _make_event()
        conn_ev = _make_event()
        listener: int | None = None

        def _write_expires(epoch: int) -> None:
            tmp = state_dir / "expires.tmp"
            tmp.write_text(f"{epoch}\n", encoding="utf-8")
            tmp.replace(state_dir / "expires")

        def _audit(action: str, detail: str = "") -> None:
            with audit_lock:
                audit(action, detail)

        def _keepalive_loop() -> None:
            nonlocal active, end_reason
            last_server_refresh = time.monotonic()
            server_failures = 0
            while True:
                with state_lock:
                    if not active:
                        return
                    rem = deadline - time.monotonic()
                    if rem <= 0:
                        active = False
                        end_reason = "expired"
                        _kernel32.SetEvent(stop_ev)
                        return
                    sleep_ms = max(1, int(min(keepalive_interval, rem) * 1000))
                wait_rc = cast(int, _kernel32.WaitForSingleObject(stop_ev, sleep_ms))
                if wait_rc == WAIT_OBJECT_0:
                    return
                with state_lock:
                    if not active:
                        return
                    if time.monotonic() >= deadline:
                        active = False
                        end_reason = "expired"
                        _kernel32.SetEvent(stop_ev)
                        return
                    busy = active_execs > 0
                if busy:
                    continue
                rc = _run_op_quiet(["whoami"])
                if rc != 0:
                    with state_lock:
                        if active:
                            active = False
                            end_reason = (
                                f"1Password keepalive failed (exit {rc}); "
                                "app lock, exit or restart can revoke authorization"
                            )
                            _kernel32.SetEvent(stop_ev)
                    return
                if (auth_mode == "cli" and server_keepalive_interval > 0
                        and time.monotonic() - last_server_refresh >= server_keepalive_interval):
                    srv_rc = _run_op_quiet(["account", "get", "--cache=false"])
                    if srv_rc == 0:
                        last_server_refresh = time.monotonic()
                        server_failures = 0
                    else:
                        server_failures += 1
                        if server_failures >= 3:
                            with state_lock:
                                if active:
                                    active = False
                                    end_reason = (
                                        f"1Password server keepalive failed (exit {srv_rc}); "
                                        "session expired or server unreachable"
                                    )
                                    _kernel32.SetEvent(stop_ev)
                            return

        def _handle_client(client_pipe: int) -> None:
            nonlocal active, deadline, expires_wall, active_execs, end_reason
            read_ev = _make_event()
            write_ev = _make_event()
            write_lock = threading.Lock()
            t_in: threading.Thread | None = None
            counted_exec = False

            def _send(kind: bytes, data: bytes) -> None:
                with write_lock:
                    _send_frame(client_pipe, write_ev, kind, data, timeout_ms=30_000)

            def _reply(payload: Mapping[str, object]) -> None:
                try:
                    _send(FRAME_REPLY, json.dumps(payload).encode())
                    _kernel32.FlushFileBuffers(client_pipe)
                except (OSError, RuntimeError, TimeoutError):
                    pass

            try:
                if not _verify_client_sid(client_pipe, user_sid):
                    _audit("reject", " reason=unauthorized_sid")
                    return
                kind, raw = _recv_frame(client_pipe, read_ev, max_len=MAX_CONTROL_BYTES, timeout_ms=5000)
                if kind != FRAME_REQ:
                    _reply({"code": 1, "error": "Expected request frame"})
                    return
                received: object = json.loads(raw)
                if not isinstance(received, dict):
                    _reply({"code": 1, "error": "Invalid command request"})
                    return
                payload = cast("dict[str, object]", received)
                action = payload.get("action")
                control_reply: dict[str, object] | None = None
                audit_call: tuple[str, str] | None = None
                new_expires: int | None = None
                with state_lock:
                    now = time.monotonic()
                    if not active or now >= deadline:
                        if active:
                            active = False
                            end_reason = "expired"
                            _kernel32.SetEvent(stop_ev)
                        control_reply = {"code": 1, "error": "op session expired"}
                    elif action == "status":
                        rem = max(0, int(deadline - now))
                        control_reply = {
                            "code": 0,
                            "remaining": rem,
                            "expires": expires_wall,
                            "auth_mode": auth_mode,
                        }
                    elif action == "stop":
                        active = False
                        end_reason = "stopped"
                        _kernel32.SetEvent(stop_ev)
                        audit_call = ("stop", "")
                        control_reply = {"code": 0}
                    elif action == "extend":
                        ext = payload.get("duration")
                        if type(ext) is not int or not 0 < ext <= sys.maxsize:
                            control_reply = {"code": 1, "error": "Invalid extension duration"}
                        else:
                            target_mono = now + ext
                            if target_mono > deadline:
                                deadline = target_mono
                                expires_wall = int(time.time() + ext)
                                new_expires = expires_wall
                                audit_call = ("extend", f" remaining_seconds={ext}")
                            rem = max(0, int(deadline - now))
                            control_reply = {
                                "code": 0,
                                "remaining": rem,
                                "expires": expires_wall,
                                "auth_mode": auth_mode,
                            }
                    elif action == "exec":
                        active_execs += 1
                        counted_exec = True
                if new_expires is not None:
                    _write_expires(new_expires)
                if audit_call is not None:
                    _audit(*audit_call)
                if control_reply is not None:
                    _reply(control_reply)
                    return
                if action != "exec":
                    _reply({"code": 1, "error": "Unknown session action"})
                    return

                args = _command_arguments(payload.get("args"))
                cwd = payload.get("cwd")
                has_stdin = bool(payload.get("has_stdin"))
                verbatim = bool(payload.get("verbatim"))
                if args is None or not isinstance(cwd, str):
                    _reply({"code": 1, "error": "Invalid command arguments or working directory"})
                    return
                command = list(args) if verbatim else [op_exe, *args]
                if verbatim and command[0].lower() in ("op", "op.exe"):
                    command[0] = op_exe
                cmd_name = Path(args[0]).name
                try:
                    exec_args = resolve_command(command, cwd=cwd)
                except ValueError as error:
                    _reply({"code": 1, "error": str(error)})
                    return
                try:
                    proc = subprocess.Popen(
                        exec_args,
                        cwd=cwd,
                        env=_session_env(),
                        stdin=subprocess.PIPE if has_stdin else subprocess.DEVNULL,
                        stdout=subprocess.PIPE,
                        stderr=subprocess.PIPE,
                        bufsize=0,
                        creationflags=CREATE_NO_WINDOW,
                    )
                except OSError as error:
                    _reply({"code": 1, "error": str(error)})
                    return

                def _pump_out(stream: BinaryIO | None, frame_kind: bytes) -> None:
                    if stream is None:
                        return
                    try:
                        while True:
                            chunk = stream.read(STREAM_CHUNK)
                            if not chunk:
                                break
                            _send(frame_kind, chunk)
                    except (OSError, RuntimeError, TimeoutError):
                        pass
                    finally:
                        stream.close()

                t_out = threading.Thread(target=_pump_out, args=(proc.stdout, FRAME_STDOUT), daemon=True)
                t_err = threading.Thread(target=_pump_out, args=(proc.stderr, FRAME_STDERR), daemon=True)
                t_out.start()
                t_err.start()

                if has_stdin and proc.stdin is not None:
                    stdin_pipe = proc.stdin

                    def _pump_in() -> None:
                        in_ev = _make_event()
                        try:
                            while True:
                                fkind, fdata = _recv_frame(client_pipe, in_ev, max_len=STREAM_CHUNK * 4)
                                if fkind != FRAME_STDIN or not fdata:
                                    break
                                stdin_pipe.write(fdata)
                                stdin_pipe.flush()
                        except (OSError, EOFError, RuntimeError, TimeoutError):
                            pass
                        finally:
                            try:
                                stdin_pipe.close()
                            except OSError:
                                pass
                            _close_handle(in_ev)

                    t_in = threading.Thread(target=_pump_in, daemon=True)
                    t_in.start()

                code = proc.wait()
                t_out.join()
                t_err.join()
                _audit("run", f" command={cmd_name} exit={code}")
                _reply({"code": code})
            except (ValueError, OSError, EOFError, RuntimeError, TimeoutError) as error:
                _reply({"code": 1, "error": str(error)})
            finally:
                if counted_exec:
                    with state_lock:
                        active_execs = max(0, active_execs - 1)
                if t_in is not None and t_in.is_alive():
                    _kernel32.CancelIoEx(client_pipe, None)
                    t_in.join(2.0)
                _kernel32.DisconnectNamedPipe(client_pipe)
                _close_handle(read_ev)
                _close_handle(write_ev)
                _close_handle(client_pipe)
                slot_sem.release()

        keepalive_thread: threading.Thread | None = None
        try:
            listener = _create_pipe_instance(target, sd, first=True)
            _write_expires(expires_wall)
            record_status("authenticated")
            _audit("start", f" duration_seconds={int(duration)}")
            keepalive_thread = threading.Thread(target=_keepalive_loop, daemon=True)
            keepalive_thread.start()

            while True:
                with state_lock:
                    if not active or time.monotonic() >= deadline:
                        if active:
                            active = False
                            end_reason = "expired"
                            _kernel32.SetEvent(stop_ev)
                        break
                _kernel32.ResetEvent(conn_ev)
                ov = _OVERLAPPED(hEvent=conn_ev)
                connected = bool(_kernel32.ConnectNamedPipe(listener, ctypes.byref(ov)))
                if not connected:
                    err = ctypes.get_last_error()
                    if err == ERROR_PIPE_CONNECTED:
                        connected = True
                    elif err == ERROR_IO_PENDING:
                        handles = (wintypes.HANDLE * 2)(conn_ev, stop_ev)
                        while True:
                            with state_lock:
                                if not active:
                                    break
                                rem_ms = int(max(0.0, (deadline - time.monotonic()) * 1000.0))
                                if rem_ms == 0:
                                    active = False
                                    end_reason = "expired"
                                    _kernel32.SetEvent(stop_ev)
                                    break
                                wait_ms = min(rem_ms, 100)
                            rc = cast(int, _kernel32.WaitForMultipleObjects(2, handles, False, wait_ms))
                            if rc == WAIT_OBJECT_0:
                                n = wintypes.DWORD(0)
                                connected = bool(_kernel32.GetOverlappedResult(listener, ctypes.byref(ov), ctypes.byref(n), True))
                                break
                            if rc == WAIT_OBJECT_0 + 1:
                                break
                        if not connected:
                            _kernel32.CancelIoEx(listener, ctypes.byref(ov))
                            n = wintypes.DWORD(0)
                            _kernel32.GetOverlappedResult(listener, ctypes.byref(ov), ctypes.byref(n), True)
                    else:
                        raise _os_error(err, "ConnectNamedPipe failed")
                if not connected:
                    continue
                client_pipe = listener
                listener = None
                acquired = False
                while not acquired:
                    if slot_sem.acquire(timeout=0.1):
                        acquired = True
                    else:
                        with state_lock:
                            if not active or time.monotonic() >= deadline:
                                break
                if not acquired:
                    _kernel32.DisconnectNamedPipe(client_pipe)
                    _close_handle(client_pipe)
                    break
                worker = threading.Thread(target=_handle_client, args=(client_pipe,))
                worker.start()
                workers = [w for w in workers if w.is_alive()]
                workers.append(worker)
                while True:
                    with state_lock:
                        if not active or time.monotonic() >= deadline:
                            break
                    try:
                        listener = _create_pipe_instance(target, sd, first=False)
                        break
                    except OSError as error:
                        if getattr(error, "winerror", None) == ERROR_PIPE_BUSY:
                            time.sleep(0.05)
                            continue
                        raise
                if listener is None:
                    break
        finally:
            _kernel32.SetEvent(stop_ev)
            (state_dir / "expires").unlink(missing_ok=True)
            if end_reason == "stopped":
                (state_dir / "auth-status").unlink(missing_ok=True)
            else:
                record_status(end_reason)
                _audit("end", f" reason={end_reason}")
            _close_handle(listener)
            for worker in workers:
                worker.join()
            if keepalive_thread is not None:
                keepalive_thread.join(2.0)
            if auth_mode == "cli" and session_token:
                _run_op_quiet(["signout"])
            session_token = ""
            _close_handle(conn_ev)
            _close_handle(stop_ev)
            if sd.value:
                _kernel32.LocalFree(sd.value)
        return 0
else:
    def system_directory() -> Path:
        raise RuntimeError("Windows broker is only supported on Windows")

    def system_executable(relative: str) -> str:
        raise RuntimeError("Windows broker is only supported on Windows")

    def current_session_id() -> int:
        return 1

    def current_user_sid() -> str:
        raise RuntimeError("Windows broker is only supported on Windows")

    def is_elevated() -> bool:
        return False

    def default_pipe_name(user_sid: str | None = None) -> str:
        raise RuntimeError("Windows broker is only supported on Windows")

    def request(
        payload: Mapping[str, object],
        *,
        pipe: str | None = None,
        stdin_stream: BinaryIO | None = None,
        stdout_stream: BinaryIO | None = None,
        stderr_stream: BinaryIO | None = None,
    ) -> Reply:
        raise RuntimeError("Windows broker is only supported on Windows")

    def pid_alive(pid: int) -> bool:
        return False

    def pending_file(state_dir: Path) -> Path:
        return state_dir / "pending.pid"

    def write_pending(state_dir: Path, pid: int | None = None) -> None:
        pass

    def clear_pending(state_dir: Path, *, expected_pid: int | None = None) -> None:
        pass

    def pending(state_dir: Path) -> bool:
        return False

    def broker_executable() -> str:
        return sys.executable

    def console_executable() -> str:
        return sys.executable

    def spawn_detached_broker(
        script: Path,
        init_payload: BrokerInit,
        *,
        pipe: str | None = None,
        state_root: Path,
        env: Mapping[str, str] | None = None,
    ) -> subprocess.Popen[bytes]:
        raise RuntimeError("Windows broker is only supported on Windows")

    def launch_console_window(
        argv: list[str],
        *,
        env: Mapping[str, str] | None = None,
    ) -> bool:
        return False

    def serve(
        init_data: BrokerInit,
        *,
        state_dir: Path,
        audit: Callable[[str, str], None],
        record_status: Callable[[str], None],
        append_log: Callable[[str], None],
        authenticate_app: Callable[[str, str, Callable[[str], None], Callable[[str], None]], str] | None = None,
        pipe: str | None = None,
    ) -> int:
        raise RuntimeError("Windows broker is only supported on Windows")
