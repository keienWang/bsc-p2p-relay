#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Only loopback HTTP / in-process MsgPipe. No public networking or transactions.
set -euo pipefail
usage='Usage: run_unique_capacity.sh [--short|--default-ttl|--failure-probe|--help|-h]'
if (( $# > 1 )); then
    printf '%s\n' "$usage" >&2
    exit 2
fi
mode=${1---short}
case "$mode" in
  --help|-h) printf '%s\n' "$usage"; exit 0 ;;
  --short) run='^TestUnique(Capacity|HTTP.*|CountAudit.*|TransportAudit.*)$'; timeout=60s; unset RELAY_UNIQUE_DEFAULTS RELAY_UNIQUE_FAILURE_PROBE ;;
  --default-ttl) run='^TestUniqueCapacityDefaultTTL$'; timeout=180s; export RELAY_UNIQUE_DEFAULTS=1; unset RELAY_UNIQUE_FAILURE_PROBE ;;
  --failure-probe) run='^TestUniqueCapacityFailureReport$'; timeout=30s; export RELAY_UNIQUE_FAILURE_PROBE=1; unset RELAY_UNIQUE_DEFAULTS ;;
  *) printf '%s\n' "$usage" >&2; exit 2 ;;
esac
if [[ "$mode" == --failure-probe ]]; then
    # Failures before the Go test or while writing the status file must not
    # look like the verified intentional exit. Explicit exit below is unchanged.
    trap 'echo "ERROR: intentional failure probe setup or artifact write failed" >&2; exit 2' ERR
fi
cd "$(dirname "$0")/.."
command -v python3 >/dev/null || { echo 'python3 is required to validate report.json' >&2; exit 2; }
source scripts/load_lock.sh
acquire_relay_load_lock
output=$(mktemp -d "${TMPDIR:-/tmp}/bsc-relay-unique.XXXXXX")
export GOMAXPROCS=2 GOTOOLCHAIN=local GOPROXY=off
export RELAY_UNIQUE_REPORT="$output/report.json"
{
  date -u
  go version
  uname -a
  printf 'harness_revision=unique-capacity-v1\nmode=%s\nGOMAXPROCS=2\n' "$mode"
  git rev-parse HEAD
  git status --short
  sha256sum internal/relay/unique_capacity*_test.go internal/relay/soak*_test.go scripts/run_unique_capacity.sh scripts/check_load_report.py scripts/load_lock.sh
  test ! -r /proc/loadavg || cat /proc/loadavg
} > "$output/environment.txt"
printf 'Report and log directory: %s\n' "$output"
args=(-p=1 -count=1 -timeout="$timeout" -run="$run" -v)
if [[ "${RELAY_UNIQUE_RACE:-0}" == 1 ]]; then args+=(-race); fi
# The pipeline is conditional so an expected nonzero cannot trigger ERR
# before both component statuses are captured.
if go test "${args[@]}" ./internal/relay 2>&1 | tee "$output/test.log"; then
    statuses=("${PIPESTATUS[@]}")
else
    statuses=("${PIPESTATUS[@]}")
fi
test_status=${statuses[0]}
log_status=${statuses[1]}
status=$test_status
summary_fd=1
if (( log_status != 0 )); then
    if [[ "$mode" == --failure-probe ]]; then status=2
    elif (( status == 0 )); then status=$log_status; fi
    printf 'ERROR: log capture failed (tee exit %s); test exit=%s; log may be incomplete\n' \
        "$log_status" "$test_status" >&2
    summary_fd=2
elif [[ "$mode" == --failure-probe ]]; then
    if (( test_status != 1 )); then
        if (( test_status == 0 )); then
            echo 'ERROR: intentional failure probe unexpectedly exited zero' >&2
        else
            printf 'ERROR: intentional failure probe Go test exited %s, expected 1\n' "$test_status" >&2
        fi
        status=2
        summary_fd=2
    elif ! python3 scripts/check_load_report.py unique "$output/report.json" --unique-mode failure-probe; then
        status=2
        summary_fd=2
    else
        echo 'Verified intentional HTTP-500 failure evidence (exit 1).'
    fi
elif (( status == 0 )) && ! python3 scripts/check_load_report.py unique "$output/report.json" --unique-mode "${mode#--}"; then
    # A zero Go status and a captured log do not establish usable evidence.
    status=1
    summary_fd=2
fi
printf '%s\n' "$status" > "$output/exit-code.txt"
printf 'Exit=%s; artifacts: %s\n' "$status" "$output" >&"$summary_fd"
exit "$status"
