#!/usr/bin/env bash
# Type-check the Python tools with pyright in basic mode.
#
# Pyright reads standard-library stubs with one project-wide Python version and
# platform, so each target gets its own pass: the root pyrightconfig.json covers
# the tools that run on Python 3.10, and tools that need 3.11 or Linux have their
# own pyrightconfig.json. Cross-platform tools are checked for Linux and macOS.
# Pyright only collects *.py files, so extensionless Python entry points are
# named explicitly. tools/agent-coord is not checked here.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
pyright=node_modules/.bin/pyright
[ -x "$pyright" ] || { echo "typecheck: run npm ci first" >&2; exit 1; }

status=0
check() {
  echo "pyright $*"
  "$pyright" "$@" || status=1
}

for platform in Linux Darwin; do
  check --pythonplatform "$platform" tools tools/agent-wait/agent-wait
  check --pythonplatform "$platform" -p tools/pr-coordinator \
    tools/pr-coordinator tools/pr-coordinator/pr-coord
  check --pythonplatform "$platform" -p tools/agent-usage \
    tools/agent-usage tools/agent-usage/agent-usage
  check --pythonplatform "$platform" -p tools/host-telemetry \
    tools/host-telemetry tools/host-telemetry/host-telemetry
done
check -p tools/worktree-cleanup
exit "$status"
