# Writing shell commands for agent harnesses

Claude Code checks `rm` and `rmdir` before running them and stops to ask when it can't work out what they would delete, even in bypass-permissions mode. A prompt like that stalls an unattended run until someone answers it. Write removals so the checker can resolve them:

- Use absolute or literal paths. Don't `cd` and then remove a relative path or glob in the same command (`cd X && rm -f out/*`); write `rm -f /abs/X/out/*`, or run the `cd` in an earlier call.
- Guard every variable in a removal: `rm -rf "${DIR:?}"` or `rm -rf "${DIR:?}"/*`, never a bare `rm -rf $DIR`. Prefer a literal path when the value is known.
- Don't remove paths built from command substitution (`rm -rf "$(...)"`) or from inline `sh -c`/`bash -c`/`eval` strings. Compute the path first, then remove it in a separate command with a literal or guarded path.
- Put temporary output in a fresh directory under the session's scratch or temp area and remove that one directory by absolute path, rather than clearing globs inside the working tree.
