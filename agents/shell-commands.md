# Writing shell commands for agent harnesses

Claude Code checks `rm` and `rmdir` before running them and stops to ask when it can't work out what they would delete, even in bypass-permissions mode. A prompt like that stalls an unattended run until someone answers it. Write removals so the checker can resolve them:

- Use absolute or literal paths. Don't `cd` and then remove a relative path or glob in the same command (`cd X && rm -f out/*`); write `rm -f /abs/X/out/*`, or run the `cd` in an earlier call.
- Guard every variable in a removal: `rm -rf "${DIR:?}"` or `rm -rf "${DIR:?}"/*`, never a bare `rm -rf $DIR`. Prefer a literal path when the value is known, and enable `set -euo pipefail` in cleanup bash scripts.
- Don't remove paths built from command substitution (`rm -rf "$(...)"`) or from inline `sh -c`/`bash -c`/`eval` strings. Compute the path first, then remove it in a separate command with a literal or guarded path.
- Put temporary output in a fresh directory under the session's scratch or temp area and remove that one directory by absolute path, rather than clearing globs inside the working tree.

# Cross-platform SSH and PowerShell 5.1 commands

Windows OpenSSH defaults to `cmd.exe` out of the box, and hosts configured with a PowerShell 5.1 `DefaultShell` fail under POSIX shell assumptions. Apply these rules when targeting Windows SSH hosts whose `DefaultShell` is Windows PowerShell 5.1:

- **Do not use `&&` or `||`:** PowerShell 5.1 rejects `&&` as an invalid statement separator. Use `;` with `$?` or `$LASTEXITCODE` checks (e.g. `New-Item -ItemType Directory -Force -Path "C:\path" | Out-Null; if ($?) { python --version }`).
- **Never pass raw `@identifier` or complex nested quotes in SSH argv:** PowerShell parses `@name` (including Python's `@dataclass`) as splatting and mangles quotes across SSH argument joining. Pipe scripts via stdin (`ssh "$host" 'python -' <<'PY' ... PY`) or pass ASCII base64 (`python -c "import base64; exec(base64.b64decode('...'))"` / PowerShell `-EncodedCommand`).
