-- Opt-in template. Follow tools/worktree-cleanup/README.md before approving.
herdr.caps { agents_per_run = 0, tokens_per_day = 0, wall_time = "30m" }

herdr.every("1d", { name = "stale-worktrees" }, function()
  -- Pin the entry point (which checks its helpers) and the project settings.
  local result = sh(
    "PATH=\"$HOME/.local/bin:$PATH\" agent-coord run --cores 1 --mem 2G --lock worktree-cleanup --max-wait 2m --expect 15m --label stale-worktrees -- /usr/bin/python3 -I -B -c '" ..
    "import hashlib, sys\nfrom pathlib import Path\n" ..
    "script = Path.home() / \".local/share/skill-dump/tools/worktree-cleanup/scripts/cleanup_worktrees.py\"\n" ..
    "data = script.read_bytes()\n" ..
    "if hashlib.sha256(data).hexdigest() != \"fb759956eee1cd6fc5632c5775e87ed6c378885fc5b256d1633801a2f432b504\":\n    raise SystemExit(\"Cleanup script changed since approval\")\n" ..
    "__file__ = sys.argv[0] = str(script)\nexec(compile(data, __file__, \"exec\"))' " ..
    "--config \"$HOME/.config/worktree-cleanup/config.toml\" --config-sha256 @CONFIG_SHA256@ --github --inspector --trim-caches --apply",
    { check = false, timeout = "28m" }
  )
  if result.ok then
    notify("Worktree cleanup completed:\n" .. result.log_tail)
  else
    notify("Worktree cleanup failed. See this run's log and out/worktree-cleanup/ for details.")
  end
end)
