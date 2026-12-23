#!/usr/bin/env python3
"""Windows UAC-elevated named-pipe broker for sudo-session.

Security model:
- Elevation happens strictly through Windows UAC (`ShellExecuteExW` with the
  `"runas"` verb), or via a one-time UAC-installed S4U At-Boot/At-Logon/on-demand
  Scheduled Task running Administrator-owned scripts copied to
  `%ProgramData%\\sudo-session\\bin`.
  This helper never prompts for, reads, or stores passwords.
- The elevated broker listens on a per-user local named pipe
  (`\\\\.\\pipe\\sudo-session-<USER_SID>`) with `PIPE_REJECT_REMOTE_CLIENTS`,
  `FILE_FLAG_FIRST_PIPE_INSTANCE` on its first instance, and an explicit SDDL:
  owner `BUILTIN\\Administrators` (`O:BA`), `SYSTEM` + `Administrators` full
  control, the user's SID granted client read/write/attributes (deliberately
  omitting `FILE_CREATE_PIPE_INSTANCE`), and a Medium mandatory label
  (`S:(ML;;NW;;;ME)`) so Medium-integrity shells of the same user can connect
  while Low-integrity / AppContainer sandboxes and all other users are denied
  by the kernel.
- Clients validate that the pipe name is in the local `\\\\.\\pipe\\` namespace,
  connect with `SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION`, and verify
  the pipe owner is `Administrators` or `SYSTEM` before sending any command.
  The broker verifies each client's process token SID matches the owning user.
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
import tempfile
import threading
import time
from typing import BinaryIO, Callable, Mapping, TypedDict, cast
from xml.sax.saxutils import escape as xml_escape


class _ReplyRequired(TypedDict):
    code: int


class Reply(_ReplyRequired, total=False):
    remaining: int
    persistent: bool
    locked: bool
    error: str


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
ERROR_CANCELLED = 1223
TASK_CREATE_OR_UPDATE = 6
TASK_DONT_ADD_PRINCIPAL_ACE = 16
TASK_LOGON_S4U = 2

# Characters interpreted specially by cmd.exe /c that would break exact-argv guarantees.
_BATCH_META_RE = re.compile(r'[&|<>^%!"\r\n]')
_LOCAL_PIPE_RE = re.compile(r"^\\\\\.\\pipe\\([^\\/\0]+)$", re.IGNORECASE)


def validate_local_pipe_name(name: str) -> str:
    """Ensure a named pipe path stays within the local machine pipe namespace."""
    if not _LOCAL_PIPE_RE.fullmatch(name):
        raise ValueError(f"Named pipe must be local (\\\\.\\pipe\\<name>): {name!r}")
    return name


def task_name(user_sid: str | None = None) -> str:
    override = os.environ.get("SUDO_SESSION_TASK_NAME", "").strip()
    if override:
        return override
    sid = user_sid or (current_user_sid() if sys.platform == "win32" else "")
    return f"sudo-session-{sid}" if sid else "sudo-session"


def task_sddl(user_sid: str) -> str:
    """SDDL for the scheduled task: Admins/SYSTEM full control, owning user Read+Execute only."""
    return f"D:(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;{user_sid})"


def task_xml(
    executable: str,
    script: Path,
    user_sid: str,
    *,
    pipe: str | None = None,
    require_password: bool = True,
) -> str:
    """Build Task Scheduler XML for an S4U At-Boot + At-Logon + on-demand elevated broker."""
    mode_flag = "--require-password" if require_password else "--persistent"
    args = ["-I", str(script), "_serve", mode_flag, "--user-sid", user_sid]
    if pipe:
        args.extend(["--pipe", pipe])
    cmdline = subprocess.list2cmdline(args)
    return (
        '<?xml version="1.0" encoding="UTF-16"?>\n'
        '<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">\n'
        '  <RegistrationInfo>\n'
        '    <Description>Audited elevated named-pipe broker for sudo-session</Description>\n'
        '  </RegistrationInfo>\n'
        '  <Triggers>\n'
        '    <BootTrigger>\n'
        '      <Enabled>true</Enabled>\n'
        '    </BootTrigger>\n'
        '    <LogonTrigger>\n'
        '      <Enabled>true</Enabled>\n'
        f'      <UserId>{xml_escape(user_sid)}</UserId>\n'
        '    </LogonTrigger>\n'
        '  </Triggers>\n'
        '  <Principals>\n'
        '    <Principal id="Author">\n'
        f'      <UserId>{xml_escape(user_sid)}</UserId>\n'
        '      <LogonType>S4U</LogonType>\n'
        '      <RunLevel>HighestAvailable</RunLevel>\n'
        '    </Principal>\n'
        '  </Principals>\n'
        '  <Settings>\n'
        '    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n'
        '    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n'
        '    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n'
        '    <AllowHardTerminate>true</AllowHardTerminate>\n'
        '    <StartWhenAvailable>true</StartWhenAvailable>\n'
        '    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>\n'
        '    <IdleSettings>\n'
        '      <StopOnIdleEnd>false</StopOnIdleEnd>\n'
        '      <RestartOnIdle>false</RestartOnIdle>\n'
        '    </IdleSettings>\n'
        '    <AllowStartOnDemand>true</AllowStartOnDemand>\n'
        '    <Enabled>true</Enabled>\n'
        '    <Hidden>true</Hidden>\n'
        '    <RunOnlyIfIdle>false</RunOnlyIfIdle>\n'
        '    <WakeToRun>false</WakeToRun>\n'
        '    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\n'
        '    <Priority>7</Priority>\n'
        '    <RestartOnFailure>\n'
        '      <Interval>PT1M</Interval>\n'
        '      <Count>3</Count>\n'
        '    </RestartOnFailure>\n'
        '  </Settings>\n'
        '  <Actions Context="Author">\n'
        '    <Exec>\n'
        f'      <Command>{xml_escape(executable)}</Command>\n'
        f'      <Arguments>{xml_escape(cmdline)}</Arguments>\n'
        f'      <WorkingDirectory>{xml_escape(str(script.parent))}</WorkingDirectory>\n'
        '    </Exec>\n'
        '  </Actions>\n'
        '</Task>\n'
    )


def pipe_sddl(user_sid: str, *, elevated: bool) -> str:
    """Build the SDDL securing the broker's named pipe."""
    if elevated:
        return (
            f"O:BAD:P(A;;GA;;;{SYSTEM_SID})(A;;GA;;;{ADMIN_SID})"
            f"(A;;0x{CLIENT_PIPE_ACCESS:08x};;;{user_sid})"
            "S:(ML;;NW;;;ME)"
        )
    # Unelevated test mode: Medium-integrity self-only DACL (no SACL required).
    return f"D:P(A;;GA;;;{SYSTEM_SID})(A;;GA;;;{user_sid})"


def resolve_command(args: list[str], *, cwd: str | None = None) -> list[str]:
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
            # Support extensionless relative paths like .\tool -> .\tool.exe via PATHEXT
            for ext in os.environ.get("PATHEXT", ".COM;.EXE;.BAT;.CMD").split(";"):
                if ext and os.path.exists(resolved + ext):
                    resolved = resolved + ext
                    break
    else:
        found = shutil.which(cmd)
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
        raise RuntimeError("Invalid reply from credential session")
    fields = cast("dict[str, object]", value)
    if (not isinstance(fields.get("code"), int)
            or ("remaining" in fields and not isinstance(fields["remaining"], int))
            or ("persistent" in fields and not isinstance(fields["persistent"], bool))
            or ("locked" in fields and not isinstance(fields["locked"], bool))
            or ("error" in fields and not isinstance(fields["error"], str))):
        raise RuntimeError("Invalid reply from credential session")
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
    _shell32 = ctypes.WinDLL("shell32", use_last_error=True)

    INVALID_HANDLE_VALUE = ctypes.c_void_p(-1).value
    INVALID_FILE_ATTRIBUTES = 0xFFFF_FFFF
    FILE_ATTRIBUTE_REPARSE_POINT = 0x0400
    FILE_FLAG_OPEN_REPARSE_POINT = 0x0020_0000
    FILE_APPEND_DATA = 0x0004
    FILE_SHARE_READ = 0x0001
    FILE_SHARE_WRITE = 0x0002
    OPEN_ALWAYS = 4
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
    SE_FILE_OBJECT = 1
    SE_KERNEL_OBJECT = 6
    OWNER_SECURITY_INFORMATION = 0x0000_0001
    DACL_SECURITY_INFORMATION = 0x0000_0004
    PROTECTED_DACL_SECURITY_INFORMATION = 0x8000_0000
    SDDL_REVISION_1 = 1
    WAIT_OBJECT_0 = 0
    WAIT_TIMEOUT = 0x0000_0102
    INFINITE = 0xFFFF_FFFF
    SEE_MASK_NOCLOSEPROCESS = 0x0000_0040
    SW_HIDE = 0
    CREATE_NO_WINDOW = 0x0800_0000
    DETACHED_PROCESS = 0x0000_0008
    CREATE_NEW_CONSOLE = 0x0000_0010
    CREATE_NEW_PROCESS_GROUP = 0x0000_0200
    CREATE_BREAKAWAY_FROM_JOB = 0x0100_0000
    LOGON32_LOGON_INTERACTIVE = 2
    LOGON32_LOGON_NETWORK = 3
    LOGON32_PROVIDER_DEFAULT = 0
    ERROR_ACCOUNT_RESTRICTION = 1327
    ERROR_LOGON_TYPE_NOT_GRANTED = 1385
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

    class _SHELLEXECUTEINFOW(ctypes.Structure):
        _fields_ = [
            ("cbSize", wintypes.DWORD),
            ("fMask", wintypes.ULONG),
            ("hwnd", wintypes.HWND),
            ("lpVerb", wintypes.LPCWSTR),
            ("lpFile", wintypes.LPCWSTR),
            ("lpParameters", wintypes.LPCWSTR),
            ("lpDirectory", wintypes.LPCWSTR),
            ("nShow", ctypes.c_int),
            ("hInstApp", wintypes.HINSTANCE),
            ("lpIDList", ctypes.c_void_p),
            ("lpClass", wintypes.LPCWSTR),
            ("hkeyClass", wintypes.HKEY),
            ("dwHotKey", wintypes.DWORD),
            ("hMonitor", wintypes.HANDLE),
            ("hProcess", wintypes.HANDLE),
        ]

    class _TOKEN_ELEVATION(ctypes.Structure):
        _fields_ = [("TokenIsElevated", wintypes.DWORD)]

    class _SID_AND_ATTRIBUTES(ctypes.Structure):
        _fields_ = [("Sid", ctypes.c_void_p), ("Attributes", wintypes.DWORD)]

    # kernel32 prototypes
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
    _kernel32.GetFileAttributesW.argtypes = [wintypes.LPCWSTR]
    _kernel32.GetFileAttributesW.restype = wintypes.DWORD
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
    _kernel32.IsProcessInJob.argtypes = [wintypes.HANDLE, wintypes.HANDLE, ctypes.POINTER(wintypes.BOOL)]
    _kernel32.IsProcessInJob.restype = wintypes.BOOL

    # advapi32 prototypes
    _advapi32.OpenProcessToken.argtypes = [wintypes.HANDLE, wintypes.DWORD, ctypes.POINTER(wintypes.HANDLE)]
    _advapi32.OpenProcessToken.restype = wintypes.BOOL
    _advapi32.GetTokenInformation.argtypes = [
        wintypes.HANDLE, wintypes.DWORD, ctypes.c_void_p, wintypes.DWORD, ctypes.POINTER(wintypes.DWORD),
    ]
    _advapi32.GetTokenInformation.restype = wintypes.BOOL
    _advapi32.ConvertSidToStringSidW.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_void_p)]
    _advapi32.ConvertSidToStringSidW.restype = wintypes.BOOL
    _advapi32.ConvertStringSidToSidW.argtypes = [wintypes.LPCWSTR, ctypes.POINTER(ctypes.c_void_p)]
    _advapi32.ConvertStringSidToSidW.restype = wintypes.BOOL
    _advapi32.LookupAccountSidW.argtypes = [
        wintypes.LPCWSTR, ctypes.c_void_p, wintypes.LPWSTR, ctypes.POINTER(wintypes.DWORD),
        wintypes.LPWSTR, ctypes.POINTER(wintypes.DWORD), ctypes.POINTER(wintypes.DWORD),
    ]
    _advapi32.LookupAccountSidW.restype = wintypes.BOOL
    _advapi32.LogonUserW.argtypes = [
        wintypes.LPCWSTR, wintypes.LPCWSTR, wintypes.LPCWSTR,
        wintypes.DWORD, wintypes.DWORD, ctypes.POINTER(wintypes.HANDLE),
    ]
    _advapi32.LogonUserW.restype = wintypes.BOOL
    _advapi32.ConvertStringSecurityDescriptorToSecurityDescriptorW.argtypes = [
        wintypes.LPCWSTR, wintypes.DWORD, ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(wintypes.DWORD),
    ]
    _advapi32.ConvertStringSecurityDescriptorToSecurityDescriptorW.restype = wintypes.BOOL
    _advapi32.GetSecurityDescriptorDacl.argtypes = [
        ctypes.c_void_p, ctypes.POINTER(wintypes.BOOL),
        ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(wintypes.BOOL),
    ]
    _advapi32.GetSecurityDescriptorDacl.restype = wintypes.BOOL
    _advapi32.GetSecurityDescriptorOwner.argtypes = [
        ctypes.c_void_p, ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(wintypes.BOOL),
    ]
    _advapi32.GetSecurityDescriptorOwner.restype = wintypes.BOOL
    _advapi32.GetSecurityInfo.argtypes = [
        wintypes.HANDLE, wintypes.DWORD, wintypes.DWORD,
        ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p), ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    _advapi32.GetSecurityInfo.restype = wintypes.DWORD
    _advapi32.SetNamedSecurityInfoW.argtypes = [
        wintypes.LPWSTR, wintypes.DWORD, wintypes.DWORD,
        ctypes.c_void_p, ctypes.c_void_p, ctypes.c_void_p, ctypes.c_void_p,
    ]
    _advapi32.SetNamedSecurityInfoW.restype = wintypes.DWORD

    # shell32 prototype
    _shell32.ShellExecuteExW.argtypes = [ctypes.POINTER(_SHELLEXECUTEINFOW)]
    _shell32.ShellExecuteExW.restype = wintypes.BOOL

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

    def admin_data_root() -> Path:
        base = os.environ.get("ProgramData") or os.environ.get("ALLUSERSPROFILE") or r"C:\ProgramData"
        return Path(base) / "sudo-session"

    def _assert_not_reparse_point(path: Path) -> None:
        attrs = cast(int, _kernel32.GetFileAttributesW(str(path)))
        if attrs != INVALID_FILE_ATTRIBUTES and (attrs & FILE_ATTRIBUTE_REPARSE_POINT):
            raise RuntimeError(f"Refusing to follow reparse point: {path}")

    def _apply_file_sddl(path: Path, sddl: str) -> None:
        _assert_not_reparse_point(path)
        sd = _make_sd(sddl)
        try:
            owner = ctypes.c_void_p()
            owner_def = wintypes.BOOL(0)
            dacl_present = wintypes.BOOL(0)
            dacl = ctypes.c_void_p()
            dacl_def = wintypes.BOOL(0)
            if not _advapi32.GetSecurityDescriptorOwner(sd, ctypes.byref(owner), ctypes.byref(owner_def)):
                raise _os_error(ctypes.get_last_error(), "GetSecurityDescriptorOwner failed")
            if not _advapi32.GetSecurityDescriptorDacl(
                sd, ctypes.byref(dacl_present), ctypes.byref(dacl), ctypes.byref(dacl_def),
            ):
                raise _os_error(ctypes.get_last_error(), "GetSecurityDescriptorDacl failed")
            info = DACL_SECURITY_INFORMATION | PROTECTED_DACL_SECURITY_INFORMATION
            if owner.value:
                info |= OWNER_SECURITY_INFORMATION
            rc = cast(int, _advapi32.SetNamedSecurityInfoW(
                str(path), SE_FILE_OBJECT, info, owner.value, None, dacl.value, None,
            ))
            if rc != 0:
                raise _os_error(rc, f"SetNamedSecurityInfoW({path}) failed")
        finally:
            if sd.value:
                _kernel32.LocalFree(sd.value)

    def _ensure_admin_dir(path: Path, *, executable: bool) -> Path:
        root = admin_data_root()
        for p in (root, path):
            if p.exists():
                _assert_not_reparse_point(p)
            else:
                p.mkdir(parents=True, exist_ok=True)
            _assert_not_reparse_point(p)
            rights = "GRGX" if executable and p == path else "GR"
            sddl = f"O:BAD:P(A;OICI;FA;;;{SYSTEM_SID})(A;OICI;FA;;;{ADMIN_SID})(A;OICI;{rights};;;BU)"
            _apply_file_sddl(p, sddl)
        return path

    def write_elevated_audit(message: str) -> None:
        """Append an audit line to Administrator-owned %ProgramData%\\sudo-session\\audit.log."""
        root = _ensure_admin_dir(admin_data_root(), executable=False)
        log_path = root / "audit.log"
        _assert_not_reparse_point(log_path)
        line = f"{time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())} kind=sudo {message}\n".encode("utf-8")
        h = cast(int, _kernel32.CreateFileW(
            str(log_path), FILE_APPEND_DATA, FILE_SHARE_READ | FILE_SHARE_WRITE, None,
            OPEN_ALWAYS, FILE_FLAG_OPEN_REPARSE_POINT, None,
        ))
        if h == INVALID_HANDLE_VALUE:
            raise _os_error(ctypes.get_last_error(), f"Cannot open {log_path}")
        try:
            _assert_not_reparse_point(log_path)
            _apply_file_sddl(
                log_path,
                f"O:BAD:P(A;;FA;;;{SYSTEM_SID})(A;;FA;;;{ADMIN_SID})(A;;GR;;;BU)",
            )
            written = wintypes.DWORD(0)
            buf = ctypes.create_string_buffer(line, len(line))
            if not _kernel32.WriteFile(h, buf, len(line), ctypes.byref(written), None):
                raise _os_error(ctypes.get_last_error(), f"WriteFile({log_path}) failed")
        finally:
            _close_handle(h)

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

    def current_session_id() -> int:
        """Return the Windows Terminal Services session ID (0 for headless/service Session 0)."""
        session_id = wintypes.DWORD(0)
        pid = cast(int, _kernel32.GetCurrentProcessId())
        if not _kernel32.ProcessIdToSessionId(pid, ctypes.byref(session_id)):
            return 1
        return int(session_id.value)

    def lookup_account_sid(user_sid: str) -> tuple[str, str]:
        """Resolve (username, domain) strictly from a Windows SID string."""
        sid_ptr = ctypes.c_void_p()
        if not _advapi32.ConvertStringSidToSidW(user_sid, ctypes.byref(sid_ptr)):
            raise _os_error(ctypes.get_last_error(), "ConvertStringSidToSidW failed")
        try:
            name_len = wintypes.DWORD(0)
            dom_len = wintypes.DWORD(0)
            sid_use = wintypes.DWORD(0)
            _advapi32.LookupAccountSidW(
                None, sid_ptr, None, ctypes.byref(name_len),
                None, ctypes.byref(dom_len), ctypes.byref(sid_use),
            )
            if name_len.value == 0:
                raise _os_error(ctypes.get_last_error(), "LookupAccountSidW failed")
            name_buf = ctypes.create_unicode_buffer(name_len.value)
            dom_buf = ctypes.create_unicode_buffer(max(dom_len.value, 1))
            if not _advapi32.LookupAccountSidW(
                None, sid_ptr, name_buf, ctypes.byref(name_len),
                dom_buf, ctypes.byref(dom_len), ctypes.byref(sid_use),
            ):
                raise _os_error(ctypes.get_last_error(), "LookupAccountSidW failed")
            return name_buf.value, dom_buf.value
        finally:
            if sid_ptr.value:
                _kernel32.LocalFree(sid_ptr.value)

    def verify_user_password(user_sid: str, password: str) -> bool:
        """Verify the Windows account password for user_sid via LogonUserW; never stores it."""
        if not password or "\0" in password:
            return False
        try:
            username, domain = lookup_account_sid(user_sid)
        except OSError:
            return False
        token = wintypes.HANDLE()
        ok = bool(_advapi32.LogonUserW(
            username, domain, password,
            LOGON32_LOGON_NETWORK, LOGON32_PROVIDER_DEFAULT, ctypes.byref(token),
        ))
        if not ok:
            err = ctypes.get_last_error()
            if err in (ERROR_LOGON_TYPE_NOT_GRANTED, ERROR_ACCOUNT_RESTRICTION):
                ok = bool(_advapi32.LogonUserW(
                    username, domain, password,
                    LOGON32_LOGON_INTERACTIVE, LOGON32_PROVIDER_DEFAULT, ctypes.byref(token),
                ))
        if ok:
            _close_handle(token.value)
            return True
        return False

    def _verify_client_elevated(pipe_handle: int) -> bool:
        pid = wintypes.DWORD(0)
        if not _kernel32.GetNamedPipeClientProcessId(pipe_handle, ctypes.byref(pid)) or pid.value == 0:
            return False
        proc = cast(int, _kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid.value))
        if not proc:
            return False
        token = wintypes.HANDLE()
        try:
            if not _advapi32.OpenProcessToken(proc, TOKEN_QUERY, ctypes.byref(token)):
                return False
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
            _close_handle(proc)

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
        override = os.environ.get("SUDO_SESSION_PIPE", "").strip()
        if override:
            return validate_local_pipe_name(override)
        return validate_local_pipe_name(f"\\\\.\\pipe\\sudo-session-{user_sid or current_user_sid()}")

    def _allow_unelevated_test() -> bool:
        return bool(os.environ.get("SUDO_SESSION_PIPE")) and os.environ.get("SUDO_SESSION_ALLOW_UNELEVATED_TEST") == "1"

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
        allowed = {ADMIN_SID, SYSTEM_SID}
        if _allow_unelevated_test():
            allowed.add(expected_user_sid)
        if owner_sid not in allowed:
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
                raise RuntimeError("A credential session is already running")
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
                raise TimeoutError("Timed out waiting on credential session pipe")
            raise RuntimeError("Credential session pipe wait failed")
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
                raise EOFError("Credential session disconnected before returning a result")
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
                raise BrokenPipeError("Credential session pipe closed during write")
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
        """Send a request to the Windows elevated broker and stream stdio for exec."""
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
                    raise RuntimeError(f"Unexpected frame from credential session: {kind!r}")
        except (EOFError, OSError, RuntimeError) as error:
            if stdin_errors:
                raise RuntimeError(f"Failed forwarding stdin to credential session: {stdin_errors[0]}") from None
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

    def _pending_file(state_root: Path) -> Path:
        return state_root / "sudo-session" / "pending.pid"

    def _pid_alive(pid: int) -> bool:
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

    def pending(state_root: Path) -> bool:
        path = _pending_file(state_root)
        try:
            pid = int(path.read_text(encoding="utf-8").strip())
        except (OSError, ValueError):
            return False
        if _pid_alive(pid):
            return True
        path.unlink(missing_ok=True)
        return False

    def console_executable() -> str:
        exe = Path(sys.executable)
        if exe.name.lower() == "pythonw.exe":
            python = exe.with_name("python.exe")
            if python.is_file():
                return str(python)
        return str(exe)

    def launch_console_window(argv: list[str]) -> bool:
        """Open a real interactive Windows console window running argv."""
        base_flags = CREATE_NEW_CONSOLE | CREATE_NEW_PROCESS_GROUP
        for flags in (base_flags | CREATE_BREAKAWAY_FROM_JOB, base_flags):
            try:
                subprocess.Popen(argv, creationflags=flags, close_fds=True)
                return True
            except OSError:
                if flags == base_flags:
                    return False
        return False

    def _broker_executable() -> str:
        exe = Path(sys.executable)
        if exe.name.lower() == "python.exe":
            pythonw = exe.with_name("pythonw.exe")
            if pythonw.is_file():
                return str(pythonw)
        return str(exe)

    def shell_execute_runas(executable: str, parameters: str, directory: str) -> tuple[int | None, int]:
        """Invoke ShellExecuteExW with the 'runas' verb; returns (hProcess, win32_error)."""
        sei = _SHELLEXECUTEINFOW()
        sei.cbSize = ctypes.sizeof(_SHELLEXECUTEINFOW)
        sei.fMask = SEE_MASK_NOCLOSEPROCESS
        sei.lpVerb = "runas"
        sei.lpFile = executable
        sei.lpParameters = parameters
        sei.lpDirectory = directory
        sei.nShow = SW_HIDE
        if not _shell32.ShellExecuteExW(ctypes.byref(sei)):
            return None, ctypes.get_last_error()
        return sei.hProcess, 0

    def _in_job() -> bool:
        flag = wintypes.BOOL(0)
        if not _kernel32.IsProcessInJob(_kernel32.GetCurrentProcess(), None, ctypes.byref(flag)):
            return False
        return bool(flag.value)

    def maybe_breakaway_serve(
        script: Path,
        duration: float,
        *,
        pipe: str | None = None,
        persistent: bool = False,
        expected_user_sid: str | None = None,
    ) -> bool:
        """If running inside a harness Job Object, respawn detached outside the job."""
        if not _in_job():
            return False
        exe = _broker_executable()
        argv = ["-I", str(script), "_serve"]
        if persistent:
            argv.append("--persistent")
        else:
            argv.extend(["--duration", f"{max(1, int(duration))}s"])
        if pipe:
            argv.extend(["--pipe", pipe])
        if expected_user_sid:
            argv.extend(["--user-sid", expected_user_sid])
        flags = CREATE_BREAKAWAY_FROM_JOB | DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
        try:
            subprocess.Popen(
                [exe, *argv],
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                creationflags=flags,
                close_fds=True,
            )
            return True
        except OSError:
            return False

    def _run_powershell_script(script_text: str) -> subprocess.CompletedProcess[str]:
        ps = system_executable(r"WindowsPowerShell\v1.0\powershell.exe")
        return subprocess.run(
            [ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script_text],
            capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
        )

    def _stage_admin_scripts(source_script: Path) -> Path:
        """Copy sudo_session.py and win_broker.py into Administrator-owned %ProgramData%\\sudo-session\\bin."""
        bin_dir = _ensure_admin_dir(admin_data_root() / "bin", executable=True)
        src_dir = source_script.resolve().parent
        file_sddl = f"O:BAD:P(A;;FA;;;{SYSTEM_SID})(A;;FA;;;{ADMIN_SID})(A;;GRGX;;;BU)"
        for fname in ("sudo_session.py", "win_broker.py"):
            src = src_dir / fname
            if not src.is_file():
                raise RuntimeError(f"Missing required broker file: {src}")
            dst = bin_dir / fname
            _assert_not_reparse_point(dst)
            fd, raw_tmp = tempfile.mkstemp(prefix=f".{fname}.", suffix=".tmp", dir=str(bin_dir))
            tmp = Path(raw_tmp)
            try:
                with os.fdopen(fd, "wb") as stream:
                    stream.write(src.read_bytes())
                _apply_file_sddl(tmp, file_sddl)
                _assert_not_reparse_point(dst)
                os.replace(tmp, dst)
                _apply_file_sddl(dst, file_sddl)
            except BaseException:
                tmp.unlink(missing_ok=True)
                raise
        return bin_dir / "sudo_session.py"

    def _verify_expected_sid(expected_user_sid: str | None) -> str:
        actual = current_user_sid()
        if expected_user_sid and actual != expected_user_sid:
            raise RuntimeError(
                f"UAC elevated as SID {actual}, which does not match requesting user {expected_user_sid}"
            )
        return actual

    def install_task_elevated(
        script: Path,
        *,
        name: str | None = None,
        pipe: str | None = None,
        expected_user_sid: str | None = None,
        start_now: bool = True,
        require_password: bool = True,
    ) -> None:
        """Register the S4U At-Boot + At-Logon + on-demand elevated Scheduled Task (must be elevated)."""
        if not is_elevated():
            raise RuntimeError("Installing the scheduled task requires an elevated Administrator token")
        user_sid = _verify_expected_sid(expected_user_sid)
        tname = name or task_name(user_sid)
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name(user_sid)
        schtasks = system_executable("schtasks.exe")
        exe = _broker_executable()
        staged_script = _stage_admin_scripts(script)
        xml_text = task_xml(exe, staged_script, user_sid, pipe=pipe, require_password=require_password)
        sddl = task_sddl(user_sid)
        reg_flags = TASK_CREATE_OR_UPDATE | TASK_DONT_ADD_PRINCIPAL_ACE
        with tempfile.NamedTemporaryFile("w", encoding="utf-16", suffix=".xml", delete=False) as tf:
            tf.write(xml_text)
            xml_path = Path(tf.name)
        try:
            ps_code = (
                "$ErrorActionPreference = 'Stop'; "
                f"$xml = Get-Content -LiteralPath '{str(xml_path).replace(chr(39), chr(39) * 2)}' -Raw; "
                "$svc = New-Object -ComObject 'Schedule.Service'; "
                "$svc.Connect(); "
                "$folder = $svc.GetFolder('\\'); "
                f"$task = $folder.RegisterTask('{tname.replace(chr(39), chr(39) * 2)}', $xml, "
                f"{reg_flags}, $null, $null, {TASK_LOGON_S4U}, '{sddl}'); "
                "$actual = $task.GetSecurityDescriptor(4); "
                f"if ($actual -notlike '*{user_sid}*') {{ throw \"Unexpected task DACL: $actual\" }}"
            )
            res = _run_powershell_script(ps_code)
            if res.returncode != 0:
                detail = (res.stderr or res.stdout).strip()
                raise RuntimeError(f"Failed to register scheduled task '{tname}': {detail}")
        finally:
            xml_path.unlink(missing_ok=True)
        mode_desc = "password-gated" if require_password else "persistent"
        write_elevated_audit(
            f"Installed {mode_desc} scheduled task '{tname}' for {user_sid} using {staged_script}"
        )
        if start_now:
            for action in ("shutdown", "stop"):
                try:
                    request({"action": action}, pipe=target)
                    break
                except (FileNotFoundError, ConnectionRefusedError, OSError, RuntimeError):
                    pass
            subprocess.run(
                [schtasks, "/End", "/TN", tname],
                capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
            )
            retire_deadline = time.monotonic() + 5.0
            while time.monotonic() < retire_deadline:
                try:
                    request({"action": "status"}, pipe=target)
                except (FileNotFoundError, ConnectionRefusedError, BrokenPipeError, RuntimeError):
                    break
                except OSError as error:
                    if getattr(error, "winerror", None) != ERROR_PIPE_BUSY:
                        break
                time.sleep(0.05)
            run_res = subprocess.run(
                [schtasks, "/Run", "/TN", tname],
                capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
            )
            if run_res.returncode != 0:
                detail = (run_res.stderr or run_res.stdout).strip()
                raise RuntimeError(f"Registered task '{tname}' but failed to start it: {detail}")

    def uninstall_task_elevated(*, name: str | None = None, expected_user_sid: str | None = None) -> None:
        """Delete the elevated Scheduled Task and stop any running broker (must be elevated)."""
        if not is_elevated():
            raise RuntimeError("Removing the scheduled task requires an elevated Administrator token")
        user_sid = _verify_expected_sid(expected_user_sid)
        tname = name or task_name(user_sid)
        target = default_pipe_name(user_sid)
        for action in ("shutdown", "stop"):
            try:
                request({"action": action}, pipe=target)
                break
            except (FileNotFoundError, ConnectionRefusedError, OSError, RuntimeError):
                pass
        schtasks = system_executable("schtasks.exe")
        subprocess.run(
            [schtasks, "/End", "/TN", tname],
            capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
        )
        res = subprocess.run(
            [schtasks, "/Delete", "/TN", tname, "/F"],
            capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
        )
        if res.returncode != 0:
            detail = (res.stderr or res.stdout).strip()
            if "cannot find" not in detail.lower() and "does not exist" not in detail.lower():
                raise RuntimeError(f"Failed to delete scheduled task '{tname}': {detail}")
        write_elevated_audit(f"Removed scheduled task '{tname}' for {user_sid}")

    def try_start_task(*, name: str | None = None, pipe: str | None = None, wait_seconds: int = 15) -> Reply | None:
        """If the elevated Scheduled Task is installed, start it without UAC and wait for the pipe.

        Retries /Run briefly if a just-stopped broker instance is still draining in-flight commands.
        Returns a reply with either code==0 (active/persistent) or locked==True (password-gated).
        """
        tname = name or task_name()
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name()
        schtasks = system_executable("schtasks.exe")
        deadline = time.monotonic() + max(wait_seconds, 1)
        last_run = 0.0
        while True:
            now = time.monotonic()
            if now - last_run >= 0.5:
                res = subprocess.run(
                    [schtasks, "/Run", "/TN", tname],
                    capture_output=True, text=True, creationflags=CREATE_NO_WINDOW,
                )
                last_run = now
                if res.returncode != 0:
                    detail = (res.stderr or res.stdout).lower()
                    if any(tok in detail for tok in ("cannot find", "does not exist", "access is denied")):
                        return None
            try:
                reply = request({"action": "status"}, pipe=target)
                if reply["code"] == 0 or reply.get("locked"):
                    return reply
            except (FileNotFoundError, ConnectionRefusedError, BrokenPipeError, RuntimeError):
                pass
            if time.monotonic() >= deadline:
                return None
            time.sleep(0.1)

    def run_elevated_setup(
        script: Path,
        subcommand: str,
        extra_args: list[str],
        state_root: Path,
        *,
        wait_seconds: int = 300,
    ) -> None:
        """Run an internal elevated setup action (_install-task / _uninstall-task) via UAC."""
        exe = _broker_executable()
        caller_sid = current_user_sid()
        argv = ["-I", str(script), subcommand, "--user-sid", caller_sid, *extra_args]
        pend = _pending_file(state_root)
        pend.parent.mkdir(parents=True, exist_ok=True)
        pend.write_text(str(os.getpid()), encoding="utf-8")
        proc_handle: int | None = None
        try:
            proc_handle, err = shell_execute_runas(exe, subprocess.list2cmdline(argv), str(script.parent))
            if err != 0:
                if err == ERROR_CANCELLED:
                    raise RuntimeError("UAC elevation was cancelled by the user")
                raise _os_error(err, "ShellExecuteExW(runas) failed")
            if not proc_handle:
                raise RuntimeError("ShellExecuteExW did not return a process handle for elevated setup")
            wait_rc = cast(int, _kernel32.WaitForSingleObject(proc_handle, max(wait_seconds, 1) * 1000))
            if wait_rc != WAIT_OBJECT_0:
                raise TimeoutError("Timed out waiting for elevated setup to finish")
            code = wintypes.DWORD(0)
            if not _kernel32.GetExitCodeProcess(proc_handle, ctypes.byref(code)):
                raise _os_error(ctypes.get_last_error(), "GetExitCodeProcess failed")
            if code.value != 0:
                raise RuntimeError(
                    f"Elevated setup ({subcommand}) failed with exit code {code.value}; "
                    f"check {admin_data_root() / 'audit.log'}"
                )
        finally:
            pend.unlink(missing_ok=True)
            _close_handle(proc_handle)

    def launch_elevated(
        script: Path,
        duration: int,
        state_root: Path,
        *,
        pipe: str | None = None,
        wait_seconds: int = 300,
    ) -> int:
        """Start the elevated broker (via UAC if unelevated) and wait until ready."""
        caller_sid = current_user_sid()
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name(caller_sid)
        exe = _broker_executable()
        argv = [
            "-I", str(script), "_serve",
            "--duration", f"{duration}s",
            "--pipe", target,
            "--user-sid", caller_sid,
            "--detach",
        ]
        if is_elevated():
            flags = DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
            try:
                proc = subprocess.Popen(
                    [exe, *argv[:-1]],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    creationflags=flags | CREATE_BREAKAWAY_FROM_JOB,
                    close_fds=True,
                )
            except OSError:
                proc = subprocess.Popen(
                    [exe, *argv[:-1]],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    creationflags=flags,
                    close_fds=True,
                )
            proc_handle: int | None = None
            deadline = time.monotonic() + min(wait_seconds, 30)
            while True:
                try:
                    reply = request({"action": "status"}, pipe=target)
                    if reply["code"] == 0:
                        return reply.get("remaining", duration)
                except FileNotFoundError:
                    pass
                if proc.poll() is not None:
                    raise RuntimeError(f"Elevated broker exited early with code {proc.returncode}")
                if time.monotonic() >= deadline:
                    raise RuntimeError("Timed out waiting for elevated broker to start")
                time.sleep(0.05)
        # Unelevated: invoke native Windows UAC (`runas`).
        pend = _pending_file(state_root)
        pend.parent.mkdir(parents=True, exist_ok=True)
        pend.write_text(str(os.getpid()), encoding="utf-8")
        proc_handle = None
        try:
            proc_handle, err = shell_execute_runas(exe, subprocess.list2cmdline(argv), str(script.parent))
            if err != 0:
                if err == ERROR_CANCELLED:
                    raise RuntimeError("UAC elevation was cancelled by the user")
                raise _os_error(err, "ShellExecuteExW(runas) failed")
            deadline = time.monotonic() + max(wait_seconds, 1)
            while True:
                try:
                    reply = request({"action": "status"}, pipe=target)
                    if reply["code"] == 0:
                        return reply.get("remaining", duration)
                except FileNotFoundError:
                    pass
                if proc_handle and _kernel32.WaitForSingleObject(proc_handle, 0) == WAIT_OBJECT_0:
                    code = wintypes.DWORD(0)
                    _kernel32.GetExitCodeProcess(proc_handle, ctypes.byref(code))
                    if code.value != 0:
                        raise RuntimeError(
                            f"Elevated broker exited without establishing a session (exit code {code.value})"
                        )
                    _close_handle(proc_handle)
                    proc_handle = None
                if time.monotonic() >= deadline:
                    raise TimeoutError("Timed out waiting for elevated broker after UAC approval")
                time.sleep(0.1)
        finally:
            pend.unlink(missing_ok=True)
            _close_handle(proc_handle)

    def serve(
        duration: float,
        *,
        audit: Callable[[str], None],
        format_duration: Callable[[float], str],
        pipe: str | None = None,
        persistent: bool = False,
        require_password: bool = False,
        expected_user_sid: str | None = None,
        password_verifier: Callable[[str, str], bool] | None = None,
    ) -> None:
        """Run the elevated named-pipe broker until expiry, stop, or shutdown."""
        elevated = is_elevated()
        if not elevated and not _allow_unelevated_test():
            raise RuntimeError("Windows sudo-session broker requires an elevated Administrator token")
        user_sid = _verify_expected_sid(expected_user_sid)
        target = validate_local_pipe_name(pipe) if pipe else default_pipe_name(user_sid)
        sd = _make_sd(pipe_sddl(user_sid, elevated=elevated))
        state_lock = threading.Lock()
        auth_lock = threading.Lock()
        audit_lock = threading.Lock()
        slot_sem = threading.Semaphore(MAX_INSTANCES - 1)
        # In require_password mode the broker starts locked (deadline=None) and
        # stays alive across lock/unlock cycles until elevated shutdown.
        deadline: float | None = None if (persistent or require_password) else time.monotonic() + duration
        active = True
        failed_attempts = 0
        fail_delay = float(os.environ.get("SUDO_SESSION_FAIL_DELAY", "1.0"))
        verifier = password_verifier or verify_user_password
        workers: list[threading.Thread] = []
        stop_ev = _make_event()
        conn_ev = _make_event()
        listener: int | None = None

        def _audit(message: str) -> None:
            with audit_lock:
                if elevated and not _allow_unelevated_test():
                    write_elevated_audit(message)
                else:
                    audit(message)

        def _handle_client(client_pipe: int) -> None:
            nonlocal active, deadline, failed_attempts
            read_ev = _make_event()
            write_ev = _make_event()
            write_lock = threading.Lock()
            t_in: threading.Thread | None = None

            def _send(kind: bytes, data: bytes) -> None:
                with write_lock:
                    _send_frame(client_pipe, write_ev, kind, data, timeout_ms=30_000)

            def _reply(payload: Mapping[str, object]) -> None:
                try:
                    _send(FRAME_REPLY, json.dumps(payload).encode())
                    _kernel32.FlushFileBuffers(client_pipe)
                except (OSError, RuntimeError, TimeoutError):
                    _audit("Client disconnected before receiving command result")

            try:
                if not _verify_client_sid(client_pipe, user_sid):
                    _audit("Rejected named-pipe connection from unauthorized user SID")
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

                if action == "unlock":
                    if not require_password:
                        _reply({"code": 1, "error": "Unlock is only supported on password-gated sessions"})
                        return
                    dur = payload.get("duration")
                    pwd = payload.get("password")
                    if type(dur) is not int or not 0 < dur <= sys.maxsize:
                        _reply({"code": 1, "locked": True, "error": "Invalid session duration"})
                        return
                    if not isinstance(pwd, str) or not pwd or "\0" in pwd:
                        _reply({"code": 1, "locked": True, "error": "Authentication failed"})
                        return
                    with auth_lock:
                        verified = verifier(user_sid, pwd)
                        pwd = ""
                        if not verified:
                            failed_attempts += 1
                            delay = min(fail_delay * failed_attempts, 5.0)
                            _audit("Failed password authentication attempt")
                            if delay > 0:
                                time.sleep(delay)
                            _reply({"code": 1, "locked": True, "error": "Authentication failed"})
                            return
                        failed_attempts = 0
                        with state_lock:
                            if not active:
                                _reply({"code": 1, "error": "Credential session closed"})
                                return
                            now = time.monotonic()
                            deadline = max(deadline or 0.0, now + dur)
                            rem = max(0, int(deadline - now))
                        _audit(
                            f"Unlocked {format_duration(dur)} password-authenticated session ({dur} seconds)"
                        )
                        _reply({"code": 0, "remaining": rem})
                    return

                if action == "shutdown":
                    if not _allow_unelevated_test() and not _verify_client_elevated(client_pipe):
                        _audit("Rejected unelevated shutdown request")
                        _reply({"code": 1, "error": "Shutting down the broker requires an elevated token"})
                        return
                    with state_lock:
                        active = False
                        deadline = None
                        _kernel32.SetEvent(stop_ev)
                    _audit("Shutting down credential session broker")
                    _reply({"code": 0})
                    return

                control_reply: dict[str, object] | None = None
                audit_note: str | None = None
                with state_lock:
                    now = time.monotonic()
                    if require_password:
                        if deadline is not None and now >= deadline:
                            deadline = None
                            audit_note = "Expired password-authenticated session; locked"
                        if not active:
                            control_reply = {"code": 1, "error": "Credential session closed"}
                        elif action == "status":
                            if deadline is None:
                                control_reply = {"code": 1, "locked": True}
                            else:
                                control_reply = {"code": 0, "remaining": max(0, int(deadline - now))}
                        elif action == "stop":
                            if deadline is not None:
                                deadline = None
                                audit_note = "Locked password-authenticated session; already-running commands may finish"
                            control_reply = {"code": 0}
                        elif action == "extend":
                            ext = payload.get("duration")
                            if type(ext) is not int or not 0 < ext <= sys.maxsize:
                                control_reply = {"code": 1, "error": "Invalid extension duration"}
                            elif deadline is None:
                                control_reply = {"code": 1, "locked": True, "error": "Credential session expired"}
                            else:
                                deadline = max(deadline, now + ext)
                                rem = max(0, int(deadline - now))
                                audit_note = f"Extended password-authenticated session: {rem} seconds remaining"
                                control_reply = {"code": 0, "remaining": rem}
                        elif action == "exec" and deadline is None:
                            control_reply = {
                                "code": 1,
                                "locked": True,
                                "error": "No active sudo session; authenticate with sudo-session start",
                            }
                    else:
                        if not active or (deadline is not None and now >= deadline):
                            active = False
                            _kernel32.SetEvent(stop_ev)
                            control_reply = {"code": 1, "error": "Credential session expired"}
                        elif action == "status":
                            if deadline is None:
                                control_reply = {"code": 0, "remaining": 0, "persistent": True}
                            else:
                                control_reply = {"code": 0, "remaining": max(0, int(deadline - now))}
                        elif action == "stop":
                            active = False
                            _kernel32.SetEvent(stop_ev)
                            control_reply = {"code": 0}
                        elif action == "extend":
                            ext = payload.get("duration")
                            if type(ext) is not int or not 0 < ext <= sys.maxsize:
                                control_reply = {"code": 1, "error": "Invalid extension duration"}
                            elif deadline is None:
                                control_reply = {"code": 0, "remaining": 0, "persistent": True}
                            else:
                                deadline = max(deadline, now + ext)
                                rem = max(0, int(deadline - now))
                                audit_note = f"Extended authenticated UAC session: {rem} seconds remaining"
                                control_reply = {"code": 0, "remaining": rem}
                if audit_note:
                    _audit(audit_note)
                if control_reply is not None:
                    _reply(control_reply)
                    return
                if action != "exec":
                    _reply({"code": 1, "error": "Unknown session action"})
                    return

                args = _command_arguments(payload.get("args"))
                cwd = payload.get("cwd")
                has_stdin = bool(payload.get("has_stdin"))
                if args is None or not isinstance(cwd, str):
                    _reply({"code": 1, "error": "Invalid command arguments or working directory"})
                    return
                cmd_name = Path(args[0]).name
                exec_args = resolve_command(args, cwd=cwd)
                try:
                    proc = subprocess.Popen(
                        exec_args,
                        cwd=cwd,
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
                _audit(f"command={cmd_name} exit={code}")
                _reply({"code": code})
            except (ValueError, OSError, EOFError, RuntimeError, TimeoutError) as error:
                _reply({"code": 1, "error": str(error)})
            finally:
                if t_in is not None and t_in.is_alive():
                    _kernel32.CancelIoEx(client_pipe, None)
                    t_in.join(2.0)
                _kernel32.DisconnectNamedPipe(client_pipe)
                _close_handle(read_ev)
                _close_handle(write_ev)
                _close_handle(client_pipe)
                slot_sem.release()

        try:
            listener = _create_pipe_instance(target, sd, first=True)
            if require_password:
                _audit("Started password-gated Windows session broker (locked)")
            elif deadline is None:
                _audit("Started persistent authenticated Windows session")
            else:
                lifetime = format_duration(duration)
                _audit(f"Started {lifetime} authenticated UAC session ({int(duration)} seconds)")
            while True:
                expired_locked = False
                with state_lock:
                    if not active:
                        break
                    if deadline is not None and time.monotonic() >= deadline:
                        if require_password:
                            deadline = None
                            expired_locked = True
                        else:
                            active = False
                            break
                if expired_locked:
                    _audit("Expired password-authenticated session; locked")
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
                            expired_locked = False
                            with state_lock:
                                if not active:
                                    break
                                if deadline is None:
                                    wait_ms = INFINITE
                                else:
                                    rem_ms = int(max(0.0, (deadline - time.monotonic()) * 1000.0))
                                    if rem_ms == 0:
                                        if require_password:
                                            deadline = None
                                            expired_locked = True
                                            wait_ms = INFINITE
                                        else:
                                            active = False
                                            break
                                    else:
                                        wait_ms = min(rem_ms, 100)
                            if expired_locked:
                                _audit("Expired password-authenticated session; locked")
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
                # Reserve a worker slot before launching; spawn the client worker first
                # so control requests (e.g. stop) always proceed even under full concurrency.
                acquired = False
                while not acquired:
                    if slot_sem.acquire(timeout=0.1):
                        acquired = True
                    else:
                        with state_lock:
                            if not active or (not require_password and deadline is not None and time.monotonic() >= deadline):
                                break
                if not acquired:
                    _kernel32.DisconnectNamedPipe(client_pipe)
                    _close_handle(client_pipe)
                    break
                # Create the next listener instance before dispatching the worker so
                # rapid back-to-back client requests never see a 0-instance window.
                next_listener: int | None = None
                while True:
                    with state_lock:
                        if not active or (not require_password and deadline is not None and time.monotonic() >= deadline):
                            break
                    try:
                        next_listener = _create_pipe_instance(target, sd, first=False)
                        break
                    except OSError as error:
                        if getattr(error, "winerror", None) == ERROR_PIPE_BUSY:
                            time.sleep(0.05)
                            continue
                        raise
                worker = threading.Thread(target=_handle_client, args=(client_pipe,))
                worker.start()
                workers = [w for w in workers if w.is_alive()]
                workers.append(worker)
                listener = next_listener
                if listener is None:
                    break
        finally:
            _close_handle(listener)
            _audit("Revoked credential session; already-running commands may finish")
            for worker in workers:
                worker.join()
            _close_handle(conn_ev)
            _close_handle(stop_ev)
            if sd.value:
                _kernel32.LocalFree(sd.value)
            _audit("Closed authenticated UAC session")
else:
    def system_directory() -> Path:
        raise RuntimeError("Windows broker is only supported on Windows")

    def system_executable(relative: str) -> str:
        raise RuntimeError("Windows broker is only supported on Windows")

    def admin_data_root() -> Path:
        raise RuntimeError("Windows broker is only supported on Windows")

    def write_elevated_audit(message: str) -> None:
        raise RuntimeError("Windows broker is only supported on Windows")

    def current_session_id() -> int:
        return 1

    def lookup_account_sid(user_sid: str) -> tuple[str, str]:
        raise RuntimeError("Windows broker is only supported on Windows")

    def verify_user_password(user_sid: str, password: str) -> bool:
        return False

    def console_executable() -> str:
        return sys.executable

    def launch_console_window(argv: list[str]) -> bool:
        return False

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

    def pending(state_root: Path) -> bool:
        return False

    def shell_execute_runas(executable: str, parameters: str, directory: str) -> tuple[int | None, int]:
        raise RuntimeError("Windows broker is only supported on Windows")

    def maybe_breakaway_serve(
        script: Path,
        duration: float,
        *,
        pipe: str | None = None,
        persistent: bool = False,
        expected_user_sid: str | None = None,
    ) -> bool:
        return False

    def install_task_elevated(
        script: Path,
        *,
        name: str | None = None,
        pipe: str | None = None,
        expected_user_sid: str | None = None,
        start_now: bool = True,
        require_password: bool = True,
    ) -> None:
        raise RuntimeError("Windows broker is only supported on Windows")

    def uninstall_task_elevated(*, name: str | None = None, expected_user_sid: str | None = None) -> None:
        raise RuntimeError("Windows broker is only supported on Windows")

    def try_start_task(*, name: str | None = None, pipe: str | None = None, wait_seconds: int = 15) -> Reply | None:
        return None

    def run_elevated_setup(
        script: Path,
        subcommand: str,
        extra_args: list[str],
        state_root: Path,
        *,
        wait_seconds: int = 300,
    ) -> None:
        raise RuntimeError("Windows broker is only supported on Windows")

    def launch_elevated(
        script: Path,
        duration: int,
        state_root: Path,
        *,
        pipe: str | None = None,
        wait_seconds: int = 300,
    ) -> int:
        raise RuntimeError("Windows broker is only supported on Windows")

    def serve(
        duration: float,
        *,
        audit: Callable[[str], None],
        format_duration: Callable[[float], str],
        pipe: str | None = None,
        persistent: bool = False,
        require_password: bool = False,
        expected_user_sid: str | None = None,
        password_verifier: Callable[[str, str], bool] | None = None,
    ) -> None:
        raise RuntimeError("Windows broker is only supported on Windows")
