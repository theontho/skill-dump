#!/usr/bin/env bash
# End-to-end test of elastic leases with real systemd user scopes (Linux).
#
# Builds agent-coord, starts a private service (its own socket, state,
# history and config in a temporary directory; never the shared service),
# runs an idle `run --cores 1:2` job and checks that:
#   - the job's scope has the CPUQuota of its grant (2 cores),
#   - the service shrinks the idle lease to its MIN: the scope's CPUQuota and
#     the job's COMPUTE_LEASE_FILE both change to 1 core,
#   - history records a `resized` event.
#
# Needs a systemd user session (systemctl --user works, XDG_RUNTIME_DIR/bus
# exists), go, jq and at least 3 CPUs (so the lease starts above its MIN).
# Usage: tools/agent-coord/e2e_elastic.sh   (about 75 s: 60 s warmup + idle)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
timeout_s=${E2E_TIMEOUT:-180}

die() { echo "e2e: FAIL: $*" >&2; exit 1; }
log() { echo "e2e: $*" >&2; }

[[ $(uname -s) == Linux ]] || die "needs Linux (systemd user scopes)"
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
[[ -S $XDG_RUNTIME_DIR/bus ]] || die "no user bus at $XDG_RUNTIME_DIR/bus"
systemctl --user is-system-running >/dev/null 2>&1 ||
  systemctl --user show -p Version >/dev/null || die "systemctl --user does not work"
command -v jq >/dev/null || die "needs jq"

work=$(mktemp -d "${TMPDIR:-/tmp}/agent-coord-e2e.XXXXXX")
export AGENT_COORD_STATE_DIR=$work/state
export AGENT_COORD_RUNTIME_DIR=$work/run
export AGENT_COORD_CONFIG=$work/config.toml
export AGENT_COORD_AS=e2e
mkdir -p "$AGENT_COORD_STATE_DIR" "$AGENT_COORD_RUNTIME_DIR"
# Short idle shrink: an idle lease is offered down after 5 s idle (once its
# 60 s warmup is over), at most every 5 s.
cat >"$AGENT_COORD_CONFIG" <<'EOF'
idle_after = 5
resize_interval = 5
EOF

server_pid='' job_pid='' scope=''
cleanup() {
  status=$?
  [[ -z $job_pid ]] || kill "$job_pid" 2>/dev/null || true
  [[ -z $scope ]] || systemctl --user stop "$scope" 2>/dev/null || true
  [[ -z $server_pid ]] || { kill "$server_pid" 2>/dev/null; wait "$server_pid" 2>/dev/null; } || true
  if ((status != 0)); then
    echo "--- service log" >&2; cat "$work/serve.log" >&2 || true
    echo "--- job log" >&2; cat "$work/job.log" >&2 || true
    echo "--- history" >&2; cat "$AGENT_COORD_STATE_DIR/history.jsonl" >&2 || true
  fi
  rm -rf "${work:?}"
}
trap cleanup EXIT

bin=$work/agent-coord
log "building"
(cd "$here" && go build -o "$bin" .)

log "starting a private service in $work"
"$bin" serve >"$work/serve.log" 2>&1 &
server_pid=$!
for _ in $(seq 100); do
  [[ -S $AGENT_COORD_RUNTIME_DIR/sock ]] && break
  sleep 0.1
done
[[ -S $AGENT_COORD_RUNTIME_DIR/sock ]] || die "service did not start"

log "running an idle elastic job (--cores 1:2)"
# shellcheck disable=SC2016 # expanded by the job's shell
"$bin" run --cores 1:2 --mem 512M --label e2e -- \
  sh -c 'echo "$COMPUTE_LEASE_FILE" >"$0"; exec sleep 600' "$work/leasefile.path" \
  >"$work/job.log" 2>&1 &
job_pid=$!

# wait_for SECONDS DESCRIPTION COMMAND...: poll until COMMAND succeeds.
wait_for() {
  local limit=$1 what=$2
  shift 2
  local end=$((SECONDS + limit))
  until "$@"; do
    ((SECONDS < end)) || die "timed out after ${limit}s waiting for $what"
    kill -0 "$job_pid" 2>/dev/null || die "job exited while waiting for $what"
    sleep 1
  done
}

lease_json() { "$bin" status --json | jq -c '.leases[] | select(.label == "e2e")'; }
quota() { systemctl --user show -p CPUQuotaPerSecUSec --value "$scope" 2>/dev/null; }
lease_cores() { head -n1 "$lease_file"; }
scope_active() { [[ $(systemctl --user show -p ActiveState --value "$scope" 2>/dev/null) == active ]]; }
have_lease_file() { [[ -s $work/leasefile.path ]] && lease_file=$(cat "$work/leasefile.path") && [[ -s $lease_file ]]; }

lease_present() { [[ -n $(lease_json) ]]; }
wait_for 30 "the lease" lease_present
lease=$(lease_json)
log "lease: $lease"
id=$(jq -r .id <<<"$lease")
scope=$(jq -r '.scope // empty' <<<"$lease")
granted=$(jq -r .cores <<<"$lease")
[[ $(jq -r '.elastic // false' <<<"$lease") == true ]] || die "lease $id is not elastic (no scopes?)"
[[ -n $scope ]] || die "lease $id has no scope"
[[ $granted == 2 ]] || die "lease $id started at $granted cores, not 2 (too few free CPUs to test a shrink?)"

lease_file=''
wait_for 30 "the lease file" have_lease_file
wait_for 30 "scope $scope" scope_active
[[ $(quota) == 2s ]] || die "scope $scope CPUQuota is $(quota), want 2s (2 cores)"
[[ $(lease_cores) == 2 ]] || die "lease file says $(lease_cores) cores, want 2"
log "scope $scope has CPUQuota 2 cores; lease file $lease_file says 2"

log "waiting for the idle shrink to 1 core (warmup 60 s + idle 5 s)"
shrunk() { [[ $(quota) == 1s && $(lease_cores) == 1 ]]; }
wait_for "$timeout_s" "the idle shrink" shrunk
log "scope CPUQuota is now 1 core; lease file says 1"

[[ $(lease_json | jq -r .cores) == 1 ]] || die "status still shows $(lease_json | jq -r .cores) cores"
"$bin" history --json >"$work/history.out"
grep -q '"resized"' "$work/history.out" || die "history shows no resized event"
grep '"resized"' "$work/history.out" | head -n3 >&2
log "PASS"
