#!/usr/bin/env bash

# cleanup_port_forward preserves the verifier's result while terminating its port-forward and
# reporting cleanup failures that are not the expected SIGTERM status.
cleanup_port_forward() {
    local original_status=$1
    local process_id=$2
    shift 2
    local cleanup_status=0
    local probe_status
    local wait_status
    local file

    if kill -0 "$process_id" 2>/dev/null; then
        if ! kill "$process_id" 2>/dev/null; then
            printf 'could not terminate live port-forward process %s\n' "$process_id" >&2
            cleanup_status=1
        else
            if wait "$process_id" 2>/dev/null; then
                wait_status=0
            else
                wait_status=$?
            fi
            if [ "$wait_status" -ne 0 ] && [ "$wait_status" -ne 143 ]; then
                printf 'port-forward process %s exited with unexpected status %s\n' "$process_id" "$wait_status" >&2
                cleanup_status=1
            fi
        fi
    else
        probe_status=$?
        if [ "$probe_status" -ne 1 ]; then
            printf 'could not inspect port-forward process %s: status %s\n' "$process_id" "$probe_status" >&2
            cleanup_status=1
        elif wait "$process_id" 2>/dev/null; then
            wait_status=0
        else
            wait_status=$?
            printf 'port-forward process %s had already exited with status %s\n' "$process_id" "$wait_status" >&2
            cleanup_status=1
        fi
    fi

    for file in "$@"; do
        if ! rm -f -- "$file"; then
            printf 'could not remove verifier file %s\n' "$file" >&2
            cleanup_status=1
        fi
    done

    if [ "$original_status" -ne 0 ]; then
        return "$original_status"
    fi
    return "$cleanup_status"
}
