# Retire stale agent worktrees (Linux and macOS)

`skill-dump update` installs `cleanup-worktrees`. It needs Git and Python 3.11+
(`/usr/bin/python3` on Linux, `python3` on PATH on macOS). It does not install
or enable the Linux inspector or a schedule.
Create `~/.config/worktree-cleanup/config.toml` from
[`config.example.toml`](config.example.toml), outside the product checkout.
For multiple projects, pass `--config /absolute/path/to/project.toml`. Run
from the configured primary checkout on `main`:

```sh
cleanup-worktrees                              # offline audit, using local origin/main
cleanup-worktrees --github                     # also verify PR eligibility
cleanup-worktrees --github --inspector         # preview with all-user activity checks
cleanup-worktrees --github --inspector --apply  # retire eligible worktrees
```

By default, nothing is removed. `--github` requests PR metadata from github.com
using `gh`; the authenticated login must match the configured maintainer.
Branch names, commit IDs and worktree contents are matched locally, not sent.
The primary checkout is never removed. By default, only registered direct children
of the configured worktree directory are considered. Set `sibling_worktrees = true`
to also consider registered `../wt-*` and `../wt-batch/*` checkouts. The Linux
socket inspector supports only the configured directory, not sibling layouts.
The branch tip must exactly match the head of its latest same-repository PR,
authored by the configured account and merged into or closed against `main` at
least a day ago. Without a finished PR, the tip must instead be reachable from
local `origin/main`, the branch reflog must record a commit made on that branch
that is still in its history, and both the tip and the checkout metadata must
be at least seven days old. Checkout metadata includes the worktree directory,
its `.git` registration, and its Git HEAD, index and HEAD reflog. Reports say
why unused or recently used branches were kept. The tool does not fetch
`origin/main`; update it yourself before a run. A closed PR is checked again
just before removal so a reopened PR keeps its worktree.
Git removes the worktree without `--force` and leaves the branch. See the private
`out/worktree-cleanup/` report for skips, planned actions, removals and errors.

Detached worktrees are retained unless `--include-detached` is passed. Their
exact HEAD must be reachable from `origin/main` or match a finished PR as above.
An in-progress Git operation or reflog-only commits also block retirement.
Apply saves the exact detached HEAD as
`refs/worktree-cleanup/detached/<head>`; use the ref in the report to recover
with `git worktree add --detach <destination> <ref>`.

Dirty, locked, active and dependent worktrees are retained. Git-tracked files
must match committed blobs byte for byte, except that small explicitly marked
`text eol=crlf` files may match after converting uniform CRLF. Unreadable
dependencies or hidden process state stop cleanup rather than allowing a
best-effort delete. Reserve a worktree with `git worktree lock` before queuing
work: process inspection cannot see an idle reservation. Do not start work in
an eligible checkout during cleanup. Symlinks from registered checkouts, Git
metadata, hooks and the certification reference store are checked. The optional
existing `out/shared/config.toml` setting `certification_reference_store`
supplies the absolute store path; otherwise the store is
`out/shared/certification-reference`. Arbitrary `hook.<name>.command` settings
block cleanup.

Unknown files, including samples, keep the worktree. On Linux `--trim-caches` allows
independently verified Pixi, Ruff, mypy and pytest caches to be trimmed in a
retained worktree; package checksums and bytecode must be verifiable locally.
`--disposable-output 'scratch/build/*.o'` (repeatable) explicitly approves
ignored files you can recreate under `out/`, `tmp/` or `scratch/`; `*` does not
cross `/`, and the pattern does not approve whole directories or bypass Git,
activity, link or sensitive-name checks. Check `disposable_outputs` and
`planned_outputs` before applying. Recognised small text evidence from `out/`,
scratch sources and last-run state is archived under
`out/archive/<worktree>/<run>/` without following links before anything is
removed. Do not put secrets in evidence.

## macOS activity checks

A normal macOS preview checks the current user's processes. Applying on macOS
requires `--inspector`: it runs only Apple's `/usr/sbin/lsof` with non-interactive
`sudo` to check open files and working directories across users. Run the cleanup
command itself as the checkout owner, not with `sudo`. If the read-only command
is not authorized or process visibility is incomplete, the tool stops. Verify
`--inspector` without `--apply` first; a normal preview is not evidence that the
all-user check will pass. There is no macOS cleanup schedule.

## Install the read-only inspector (Linux administrator)

The optional socket service inspects process references across UIDs. It
accepts only inode-verified registered worktrees of one configured primary
checkout, authenticates the Unix peer, and returns numeric PIDs or an
unverifiable result. It cannot run Git, execute caller commands or remove
files. `--inspector` never falls back when the socket is missing, untrusted or
serving a different digest. Local checks also fail closed when any task cannot
be verified.

Install only from an independently reviewed `skill-dump` commit. Stage its
exact blobs as the ordinary owner, from the primary checkout. Keep the owner
UID and checkout and candidate directory in local settings, not Git:

```sh
reviewed=FULL_REVIEWED_COMMIT_SHA
tooling="$HOME/.local/share/skill-dump"
source_path=tools/worktree-cleanup
stage=out/worktree-inspector-install
mkdir -p "$stage"
git -C "$tooling" show "$reviewed:$source_path/scripts/worktree_activity_inspector.py" \
  > "$stage/inspector.py"
for unit in worktree-activity-inspector.service worktree-activity-inspector.socket; do
  git -C "$tooling" show "$reviewed:$source_path/worktree-inspector/$unit" > "$stage/$unit" || break
done
printf '[Socket]\nSocketUser=%s\n' "$(id -u)" > "$stage/owner.conf"
```

Create `"$stage/config.toml"` based on
[`worktree-inspector/config.example.toml`](worktree-inspector/config.example.toml).
Set the same repository and `worktree_directory` as the user config and the
ordinary owner's numeric `uid`. Use a canonical absolute path.

Only an administrator installs the files. Stop any previous socket and service
before replacement (including the old product-specific units if migrating).
Use systemd and system Python 3.11+. Stop on any failure. The following
example uses an authorized `sudo-session`:

```sh
sudo-session run -- /usr/bin/install -d -m 0755 \
  /usr/local/lib/worktree-activity-inspector /etc/worktree-activity-inspector \
  /etc/systemd/system/worktree-activity-inspector.socket.d
sudo-session run -- /usr/bin/install -m 0644 "$stage/inspector.py" \
  /usr/local/lib/worktree-activity-inspector/inspector.py
sudo-session run -- /usr/bin/install -m 0644 \
  "$stage/worktree-activity-inspector.service" \
  "$stage/worktree-activity-inspector.socket" /etc/systemd/system/
sudo-session run -- /usr/bin/install -m 0644 "$stage/config.toml" \
  /etc/worktree-activity-inspector/config.toml
sudo-session run -- /usr/bin/install -m 0644 "$stage/owner.conf" \
  /etc/systemd/system/worktree-activity-inspector.socket.d/owner.conf
```

Before enabling, compare the installed units directly to the reviewed Git
blobs. Confirm the inspector's printed SHA-256 matches `INSPECTOR_SHA256` in
the same commit's `scripts/cleanup_worktrees.py`, and verify that the installed
settings and socket drop-in name the intended repository, directory and UID.

```sh
for unit in worktree-activity-inspector.service worktree-activity-inspector.socket; do
  git -C "$tooling" show "$reviewed:$source_path/worktree-inspector/$unit" \
    | cmp - "/etc/systemd/system/$unit" || break
done
/usr/bin/sha256sum /usr/local/lib/worktree-activity-inspector/inspector.py
printf '[Socket]\nSocketUser=%s\n' "$(id -u)" \
  | cmp - /etc/systemd/system/worktree-activity-inspector.socket.d/owner.conf
```

Only if all those checks pass:

```sh
sudo-session run -- /usr/bin/systemd-analyze verify \
  worktree-activity-inspector.service worktree-activity-inspector.socket
sudo-session run -- /usr/bin/systemctl daemon-reload
sudo-session run -- /usr/bin/systemctl enable --now worktree-activity-inspector.socket
cleanup-worktrees --github --inspector
```

Without `--apply`, verify that the report identifies a live test process in a
candidate as busy and correctly reports an otherwise eligible clear candidate.
Disable the socket and stop the service to suspend inspection; also pause any
schedule. Reinstall the reviewed inspector after its digest changes.

## Optional daily cleanup in Sheprd

This schedule is off by default and does not include detached cleanup. First
verify the installed inspector with the dry run above. Register the configured
primary checkout as the repository in Sheprd; use the owner's automation
service with `agent-coord` and authenticated `gh` available. Store the rendered
plan in the checkout's ignored `.herdr/automations/` directory, or use a local
Git exclude before copying. Disable any former schedule before replacing its
plan. The template uses the default installation and config paths; update both
paths before approval if using a custom location.

```sh
config="$HOME/.config/worktree-cleanup/config.toml"
digest=$(/usr/bin/sha256sum < "$config" | cut -d ' ' -f 1)
exclude=$(git rev-parse --git-path info/exclude)
grep -qxF '/.herdr/automations/stale-worktrees.luau' "$exclude" ||
  printf '%s\n' '/.herdr/automations/stale-worktrees.luau' >> "$exclude"
mkdir -p .herdr/automations
sed "s/@CONFIG_SHA256@/$digest/g" \
  "$HOME/.local/share/skill-dump/tools/worktree-cleanup/worktree-inspector/stale-worktrees.luau" \
  > .herdr/automations/stale-worktrees.luau
sheprd-automate repo add "$PWD"
sheprd-automate check .herdr/automations/stale-worktrees.luau
sheprd automation approve .herdr/automations/stale-worktrees.luau
sheprd-automate status
```

Only the owner approves the exact plan. When the pinned cleanup script or
project config changes, regenerate the plan and repeat exact-plan approval.
To pause, use `sheprd-automate disable SCRIPT` with the script ID from
`status`; use `sheprd-automate stop RUN` to stop an existing run. To re-enable,
check the prerequisites and use `sheprd-automate enable SCRIPT`.

## Tool tests

With pytest installed, run `npm run tools:test:worktree-cleanup` on Linux or macOS.
Tests create disposable Git worktrees and fake GitHub responses. Some process
tests require unprivileged user and mount namespaces and skip if unavailable.

## License and origin

This tool was moved from
[WGSExtract/wgsextract-cli](https://github.com/WGSExtract/wgsextract-cli/tree/510799dbe)
to make the worktree directory and maintainer settings local to the agent.
The cleanup code, inspector, units, schedule and tests retain their
[GPL-3.0-or-later license](LICENSE).
