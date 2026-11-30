# SPDX-License-Identifier: GPL-3.0-or-later
# Sourced by both local load wrappers. FD 9 stays open for the whole run.
acquire_relay_load_lock() {
    local lock status
    command -v flock >/dev/null || { echo 'flock is required for the relay load lock' >&2; return 2; }
    if [[ "${HOME:-}" != /* ]]; then
        echo 'An absolute HOME is required for the relay load lock' >&2
        return 2
    fi
    lock="$HOME/.cache/bsc-p2p-relay/load.lock.d"
    if ! mkdir -p -m 700 -- "$lock" || [[ ! -d "$lock" || ! -O "$lock" || -L "$lock" ]]; then
        echo 'Cannot initialize the owned relay load lock directory' >&2
        return 2
    fi
    # Lock the directory itself without truncating or replacing an inode.
    # Artifact directories may use distinct TMPDIR values on the same host.
    if ! exec 9<"$lock"; then
        echo 'Cannot open the relay load lock directory' >&2
        return 2
    fi
    if flock -n -E 73 9; then
        return 0
    else
        status=$?
    fi
    if (( status == 73 )); then
        echo 'Another relay load experiment is running; not starting competing load' >&2
    else
        printf 'Cannot acquire the relay load lock (flock exit %s)\n' "$status" >&2
    fi
    return 2
}
