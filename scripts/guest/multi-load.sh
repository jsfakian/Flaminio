#!/usr/bin/env bash
# shellcheck disable=SC2031
# Repeated finite SIZE write+verify rounds. Each round retains its own JSON and IOPS log.
# No time-based fio cutoff: the final round always finishes its complete verification.
: "${LOG:?}" "${DEV:?}" "${SEED:?}" "${SIZE:?}"
ublk_device "$DEV"
[[ $LOG == /tmp/flaminio-multi-* && $LOG != *[!a-zA-Z0-9/._-]* ]] || die "invalid campaign log directory"
case "${1:-run}" in
    run)
        duration=${MULTI_SECONDS:-660}
        if ! [[ $duration =~ ^[1-9][0-9]{2,5}$ ]] || ((duration < 600)); then die "MULTI_SECONDS must be at least 600"; fi
        mkdir "$LOG"
        start=$(python3 -c 'import time; print(time.monotonic_ns())')
        printf '%s\n' "$start" >"$LOG/start.monotonic"
        printf '%s %s %s\n' "$DEV" "$SEED" "$SIZE" >"$LOG/settings"
        round=0
        while true; do
            round=$((round + 1))
            # LOG is intentionally rebound only in this round's child.
            # shellcheck disable=SC2030,SC1091
            (LOG="$LOG/round-$round"; export LOG; source "$HOME/flaminio/scripts/guest/write-load.sh")
            end=$(python3 -c 'import time; print(time.monotonic_ns())')
            ((end - start < duration * 1000000000)) || break
        done
        printf '%s\n' "$end" >"$LOG/end.monotonic"
        ;;
    collect) tar -C "$LOG" -czf - . ;;
    *) die "usage: multi-load.sh run|collect" ;;
esac
