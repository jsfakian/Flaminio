#!/usr/bin/env bash
# The history client of a chaos run in a lab VM: flaminio-history, which the run has copied to the home directory.
# SEGDIR is chaos-<16 hex>/<segment>, under ~/.flaminio-lab. Usage:
#   history.sh prepare SEGDIR              makes the segment's directory, which must be new
#   history.sh run SEGDIR                  the client, until it is told to stop (chaos.sh stop-client). Environment:
#                                          DEV SEGMENT RUN_NONCE NODE BLOCKS (B,B,...) MAX_BYTES
#   history.sh end SEGDIR                  marks the end of the history, once its client is gone
#   history.sh status SEGDIR               prints how many operations were answered with success
#   history.sh clock                       prints the boot id and the time since the boot, in ns
#   history.sh collect SEGDIR MAX_BYTES    prints the history, and one byte more than MAX_BYTES if it is longer
#   history.sh unit-state UNIT             prints what systemd says of a unit of the run
#   history.sh unit-kill UNIT              SIGKILL to such a unit. It fails if the unit still runs 30 s later
# A unit is flaminio-history-<16 hex>-<n> or flaminio-fio-<16 hex>-<n>.
export LC_ALL=C # stat's words, and the ranges of the patterns
tool=$HOME/flaminio-history

bad() {
    echo "history.sh: $*" >&2
    exit 2
}
usage() { bad "usage: prepare|run|end|status SEGDIR | collect SEGDIR MAX_BYTES | unit-state|unit-kill UNIT | clock"; }
# up_to VALUE MAX: a whole number from 1 to MAX.
up_to() { [[ $1 =~ ^[1-9][0-9]{0,8}$ ]] && (($1 <= $2)); }
# segment SEGDIR: its whole path in `dir`.
segment() {
    [[ $1 =~ ^chaos-[0-9a-f]{16}/[1-9][0-9]{0,3}$ ]] || bad "not a segment's directory: $(printf %q "$1")"
    dir=$HOME/.flaminio-lab/$1
}
# real DIR: it is there, with no link in its path below the home directory.
real() { [[ -d $1 && $(realpath -e -- "$1") == "$(realpath -e -- "$HOME")${1#"$HOME"}" ]] || die "$1 is missing, or is reached through a link"; }
unit() {
    [[ $1 =~ ^flaminio-(history|fio)-[0-9a-f]{16}-[1-9][0-9]{0,3}$ ]] || bad "not a unit of a chaos run: $(printf %q "$1")"
}
# state UNIT: systemd's word for it. It fails without one.
state() {
    local word
    # is-active fails for each state but one.
    word=$(systemctl is-active "$1") || true
    [[ $word =~ ^[a-z-]+$ ]] || die "systemd does not say whether $1 runs"
    echo "$word"
}

case "${1:-} $#" in
    "prepare 2")
        segment "$2"
        mkdir -p -- "${dir%/*}"
        real "${dir%/*}"
        mkdir -m 0700 -- "$dir"
        ;;
    "run 2")
        segment "$2"
        : "${DEV:?}" "${SEGMENT:?}" "${RUN_NONCE:?}" "${NODE:?}" "${BLOCKS:?}" "${MAX_BYTES:?}"
        ublk_device "$DEV"
        [[ $SEGMENT == "${2#*/}" ]] || bad "SEGMENT is not that of the directory"
        up_to "$SEGMENT" 1024 || bad "SEGMENT must be 1 to 1024"
        [[ $RUN_NONCE =~ ^[0-9a-f]{64}$ ]] || bad "RUN_NONCE must be 64 hex digits"
        [[ $NODE =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]] || bad "NODE is not a node's name"
        [[ $BLOCKS =~ ^(0|[1-9][0-9]{0,17})(,(0|[1-9][0-9]{0,17})){0,511}$ ]] || bad "BLOCKS must be numbers with commas between them"
        up_to "$MAX_BYTES" 134217728 || bad "MAX_BYTES must be 1 to 134217728"
        real "$dir"
        exec sudo "$tool" run --device "$DEV" --segment "$SEGMENT" --history "$dir/history" --run-nonce "$RUN_NONCE" \
            --node "$NODE" --blocks "$BLOCKS" --max-bytes "$MAX_BYTES"
        ;;
    "end 2" | "status 2")
        segment "$2"
        real "$dir"
        exec sudo "$tool" "$1" --history "$dir/history"
        ;;
    "clock 1") exec "$tool" clock ;;
    "collect 3")
        segment "$2"
        up_to "$3" 134217728 || bad "MAX_BYTES must be 1 to 134217728"
        real "$dir"
        # Of the link itself, if it is one: root would read any file through it.
        kind=$(sudo stat -c '%F:%u' -- "$dir/history") || die "no history in $dir"
        [[ $kind == "regular file:0" || $kind == "regular empty file:0" ]] || die "$dir/history is not a file of root ($kind)"
        exec sudo head -c "$(($3 + 1))" -- "$dir/history"
        ;;
    "unit-state 2")
        unit "$2"
        state "$2"
        ;;
    "unit-kill 2")
        unit "$2"
        # It fails on a unit that has ended.
        sudo systemctl kill --signal=KILL "$2" 2>/dev/null || true
        for ((i = 0; i < 300; i++)); do
            now=$(state "$2" 2>/dev/null) || now="no answer"
            [[ $now != inactive && $now != failed ]] || break
            sleep 0.1
        done
        [[ $now == inactive || $now == failed ]] || die "$2 still runs 30 s after its SIGKILL ($now)"
        sudo systemctl reset-failed "$2" 2>/dev/null || true
        ;;
    *) usage ;;
esac
