#!/usr/bin/env bash
# The parts of scripts/checks/dirty-resync.sh (docs/issues/44) that run in a VM.
# Usage: dirty-resync.sh write base|first|second | verify | watch VOLUME SERVER NODE NODE
#   write   writes that part of the workload to VOLUME, at DEV
#   verify  reads the whole of VOLUME, at DEV, and compares it with everything `write` writes
#   watch   prints this VM's clock (ns), asks the metadata service at SERVER until every chunk's ISR is
#           both NODEs, and prints the clock again. Exits 1 instead once LIMIT seconds have passed.
# The data is a key stream of SEED, a different one for each part, at its offset in the volume: no two
# blocks are equal, and nothing has to be stored to compare it. write and verify run as the transient
# unit UNIT, so that the check can end one whose ssh is gone: a later device may get DEV's name. Before each
# range they ask the node whether DEV is still VOLUME's.
LIMIT=300
chunks=64 chunk=256 # MiB
unit=1048576        # the bytes of a "MiB": the script test's are smaller
[[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || unit=${MIB:-$unit}

# Every part of the volume, in order: KIND OFFSET LENGTH, in MiB. 64 MiB are written at the start of each
# chunk (base). While the member is away, 2 MiB of that are overwritten and 2 MiB written where nothing
# was, in chunks 0 to 15 (first) and 16 to 31 (second): 128 MiB in all.
layout() {
    local c o new
    for ((c = 0; c < chunks; c++)); do
        o=$((c * chunk)) new=""
        ((c >= 32)) || new=second
        ((c >= 16)) || new=first
        if [[ -n $new ]]; then
            printf '%s\n' "base $o 8" "$new $((o + 8)) 2" "base $((o + 10)) 54" "zero $((o + 64)) 64" \
                "$new $((o + 128)) 2" "zero $((o + 130)) 126"
        else
            printf '%s\n' "base $o 64" "zero $((o + 64)) 192"
        fi
    done
}

# What `write PART` writes. The base is there before anything overwrites it.
part() {
    local c
    if [[ $1 == base ]]; then
        for ((c = 0; c < chunks; c++)); do echo "base $((c * chunk)) 64"; done
    else
        layout | grep "^$1 "
    fi
}

# data KIND OFFSET LENGTH: what the volume holds there. Needs `keys`.
declare -A key=()
keys() {
    local kind
    for kind in base first second; do key[$kind]=$(printf '%s' "$SEED $kind" | sha256sum | cut -d' ' -f1); done
}
data() {
    if [[ $1 == zero ]]; then
        head -c $(($3 * unit)) /dev/zero
    else
        head -c $(($3 * unit)) /dev/zero |
            openssl enc -aes-256-ctr -K "${key[$1]}" -iv "$(printf '%032x' $(($2 * unit / 16)))"
    fi
}

# DEV is the device of VOLUME, which runs.
still_ours() {
    local answer
    answer=$(control "status $VOLUME" </dev/null) || return
    [[ $answer =~ ^ok\ ([^\ ]+)\ running\ ([^\ ]+)\ [0-9]+:[0-9]+\ [0-9]+\ [0-9]+$ && ${BASH_REMATCH[1]} == "$VOLUME" && ${BASH_REMATCH[2]} == "$DEV" ]]
}

write() {
    local kind off len
    while read -r kind off len; do
        still_ours || die "$DEV is not $VOLUME's device any more"
        data "$kind" "$off" "$len" |
            dd of="$DEV" bs="$unit" seek="$off" iflag=fullblock oflag=direct conv=notrunc,nocreat,fsync status=none ||
            die "writing $kind at $off MiB failed"
    done < <(part "$1")
}

verify() {
    local kind off len
    while read -r kind off len; do
        still_ours || die "$DEV is not $VOLUME's device any more"
        dd if="$DEV" bs="$unit" skip="$off" count="$len" iflag=direct status=none | cmp -s - <(data "$kind" "$off" "$len") ||
            die "$len MiB at $off MiB are not the $kind data (or cannot be read)"
    done < <(layout)
}

watch() {
    local meta=/usr/local/bin/flaminio-meta p=/etc/flaminio/pki t0 now info
    [[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || meta=${META_BIN:-$meta}
    t0=$(date +%s%N)
    echo "$t0"
    while true; do
        # A failed poll is polled again.
        info=$(sudo timeout 10 "$meta" --server "$2" --cert "$p/admin.crt" --key "$p/admin.key" --ca "$p/ca.crt" get "$1") || info=""
        now=$(date +%s%N)
        ((now - t0 <= LIMIT * 1000000000)) || die "the ISRs of $1 are not full after $LIMIT s"
        # Not jq's status: for an empty answer, some versions give 0.
        [[ $(jq --argjson n "$chunks" '(.volume.chunks | length) == $n and all(.volume.chunks[];
            (if ((.isrRefs // []) | length) > 0 then [.isrRefs[].node] else (.isr // []) end | sort) == ($ARGS.positional | sort))' \
            --args "$3" "$4" <<<"$info" 2>/dev/null) != true ]] || break
        sleep 0.5
    done
    echo "$now"
}

case "${1:-}" in
    write | verify)
        checked_ublk_device "${DEV:?}"
        : "${UNIT:?}" "${SEED:?}" "${VOLUME:?}"
        [[ $UNIT =~ ^flaminio-dirty-resync-[0-9a-f-]+$ && $SEED =~ ^[0-9a-f]{32}$ && $VOLUME =~ ^dirty-resync-[0-9a-f-]+$ ]] || die "invalid UNIT, SEED or VOLUME"
        sudo systemd-run --quiet --pipe --wait --collect --unit="$UNIT" --property=TimeoutStopSec=10 --setenv=HOME="$HOME" \
            --setenv=DEV="$DEV" --setenv=SEED="$SEED" --setenv=VOLUME="$VOLUME" bash "$0" "unit-$1" "${2:-}" </dev/null
        ;;
    unit-write) keys; write "$2" ;;
    unit-verify) keys; verify ;;
    layout) layout ;;
    watch) watch "${@:2}" ;;
    *) die "usage: dirty-resync.sh write base|first|second | verify | watch VOLUME SERVER NODE NODE" ;;
esac
