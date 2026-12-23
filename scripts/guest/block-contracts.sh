#!/usr/bin/env bash
# The node's side of scripts/checks/block-contracts.sh (docs/issues/84/kernel-check.md): what the
# kernel advertises for the run's volume, and which requests it issues to it.
# Usage: block-contracts.sh state | run
#   state   read-only; one word: "leftover" (an earlier run's directory or trace instance), "none"
#           (no volume attached), an attached volume's id, or "invalid". Exit 3, printing nothing:
#           the node's socket does not answer
#   run     RUN, the check's own volume, attached here: writes under 32 MiB to it. Prints one JSON
#           line; exit 0 pass, 1 fail, 3 unsupported, 2 a bad RUN (nothing done)
# It deletes and detaches nothing, and signals no process.
sysfs=/sys tracefs=/sys/kernel/tracing proc=/proc workroot=/run
if [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then
    sysfs=${SYSFS_ROOT:-$sysfs} tracefs=${TRACEFS_ROOT:-$tracefs} proc=${PROC_ROOT:-$proc} workroot=${WORK_ROOT:-$workroot}
fi
work=$workroot/flaminio-bc
instance=$tracefs/instances/flaminio-bc
run_id='^bc-[0-9]+-[0-9a-f]{8}$'
limits=(logical_block_size physical_block_size minimum_io_size optimal_io_size write_cache fua
    discard_max_bytes write_zeroes_max_bytes)
declare -A expected=([logical_block_size]=4096 [physical_block_size]=4096 [minimum_io_size]=4096
    [optimal_io_size]=65536 [write_cache]="write through" [fua]=0 [discard_max_bytes]=0
    [write_zeroes_max_bytes]=0)

state() {
    sudo true || die "sudo failed"
    if sudo test -e "$work" || sudo test -e "$instance"; then
        echo leftover
        return
    fi
    local answer words i found=""
    answer=$(control list 2>/dev/null) || exit 3
    [[ -n $answer ]] || exit 3
    # ok limit N [VOLUME STATE]...: a volume that is starting or stopping is attached too.
    read -r -a words <<<"$answer"
    if ! [[ $answer =~ ^ok\ limit\ [0-9]+(\ [^ ]+\ (starting|running|stopping))*$ ]]; then
        echo invalid
        return
    fi
    for ((i = 3; i < ${#words[@]}; i += 2)); do
        # An id that reads as one of the other answers is not printed as an id.
        if ! [[ ${words[i]} =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ && ! ${words[i]} =~ ^(none|invalid|leftover)$ ]]; then
            echo invalid
            return
        fi
        # A volume that is not a run's says more than a run's.
        [[ -n $found && ${words[i]} =~ $run_id ]] || found=${words[i]}
    done
    echo "${found:-none}"
}

# --- run ---

declare -A advertised=()
kernel="" virt="" mode="" queues="" mq="" writes="" flushes="" discards="" lost="" ioctl="" readback=""
backing="" backing_cache="" backing_flushes=""
dev="" name="" devno="" lifetime="" trace_made=0

# Ends the run with its JSON line: end REASON (none: a pass).
end() {
    local limit args=() rc=1
    for limit in "${limits[@]}"; do args+=("$limit" "${advertised[$limit]:-}"); done
    python3 -c 'import json, sys
a = sys.argv[1:]
num = lambda s: int(s) if s else None
keys = "reason kernel virt mode queues writes flush_or_fua discards lost ioctl readback device cache backing_flushes".split()
v, rest = dict(zip(keys, a)), a[len(keys):]
print(json.dumps({
    "reason": v["reason"], "kernel": v["kernel"], "virt": v["virt"], "faults": "none", "mode": v["mode"],
    "queues": num(v["queues"]), "advertised": dict(zip(rest[::2], rest[1::2])),
    "issued": {k: num(v[k]) for k in ("writes", "flush_or_fua", "discards", "lost")},
    "discard_ioctl": v["ioctl"], "readback": v["readback"],
    "backing": {"device": v["device"], "write_cache": v["cache"], "flush_or_fua": num(v["backing_flushes"])}}))' \
        "${1:-}" "$kernel" "$virt" "$mode" "$queues" "$writes" "$flushes" "$discards" "$lost" "$ioctl" "$readback" \
        "$backing" "$backing_cache" "$backing_flushes" "${args[@]}" mq "$mq"
    case "${1:-}" in
        "") rc=0 ;;
        no-block-trace) rc=3 ;;
    esac
    exit "$rc"
}
guard() {
    log "guard: $*"
    end guard
}

# Removes the run's trace instance and directory, once the current command has ended.
cleanup() {
    trap '' HUP INT TERM PIPE
    ((trace_made == 0)) || sudo rmdir "$instance" || true
    sudo rm -r "$work" || true
}

deadline() { (($(date +%s) - started < 300)) || guard "300 s have passed before $1"; }

# Every command that opens the device: in the foreground, bounded, and timeout may signal it.
on_device() { sudo timeout -k 10 60 "$@"; }

# The device is still the run's volume, in the lifetime the run began with, and the only one
# attached here; nothing else uses it.
identity() {
    local answer n
    answer=$(control "status $RUN") || guard "the node does not answer"
    [[ $answer =~ ^ok\ $RUN\ running\ /dev/ublkb(0|[1-9][0-9]{0,6})\ ([0-9]+:[0-9]+)\ [1-9][0-9]*\ [1-9][0-9]*$ ]] ||
        guard "$RUN has no running device: $answer"
    n=${BASH_REMATCH[1]}
    ((n <= 1048575)) || guard "invalid device: $answer"
    : "${lifetime:=$answer}"
    [[ $answer == "$lifetime" ]] || guard "the attachment changed: $answer"
    name=ublkb$n dev=/dev/ublkb$n devno=${BASH_REMATCH[2]}
    answer=$(control list) || guard "the node does not answer"
    [[ $answer =~ ^ok\ limit\ [0-9]+\ $RUN\ running$ ]] || guard "$RUN is not the only volume attached: $answer"
    ! sudo test -L "$dev" || guard "$dev is a link"
    sudo test -b "$dev" || guard "$dev is not a block device"
    answer=$(sudo stat -c '%t %T' "$dev") || guard "cannot read $dev's number"
    [[ $answer =~ ^([0-9a-f]+)\ ([0-9a-f]+)$ && $((16#${BASH_REMATCH[1]})):$((16#${BASH_REMATCH[2]})) == "$devno" ]] ||
        guard "$dev is not device $devno: $answer"
    [[ $(cat "$sysfs/block/$name/dev") == "$devno" ]] || guard "$dev is not device $devno"
    answer=$(on_device blockdev --getsize64 "$dev") || guard "cannot read $dev's size"
    [[ $answer == 1073741824 ]] || guard "$dev has $answer bytes"
    answer=$(ls -A "$sysfs/block/$name/holders") || guard "cannot list $dev's holders"
    [[ -z $answer ]] || guard "$dev has a holder: $answer"
    n=0
    answer=$(findmnt -rn -S "$dev" -o TARGET) || n=$?
    [[ $n == 1 && -z $answer ]] || guard "$dev is mounted, or findmnt failed ($n): $answer"
}

# read_range OFFSET BYTES: that range of the device, past the page cache, into $work/read. Not with
# dd: the Rust coreutils' reads with O_DIRECT fail (Ubuntu 26.04).
read_range() {
    on_device python3 -I -c 'import mmap, os, sys
dev, out, at, left = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
fd, buf = os.open(dev, os.O_RDONLY | os.O_DIRECT), memoryview(mmap.mmap(-1, 1 << 20))
with open(out, "wb") as f:
    while left:
        n = os.preadv(fd, [buf[:min(left, len(buf))]], at)
        if n <= 0:
            sys.exit("short read")
        f.write(buf[:n])
        at, left = at + n, left - n' "$dev" "$work/read" "$1" "$2" || guard "reading $dev at $1 failed"
}

# zeros OFFSET BYTES: the range reads as a new volume does.
zeros() {
    read_range "$1" "$2"
    sudo cmp -s -n "$2" "$work/read" /dev/zero || guard "$dev at $1 is not zeros"
}

# write_range OFFSET BLOCK COUNT SOURCE-OFFSET OFLAG CONV [COMMAND...]
write_range() {
    local at=$1 bs=$2 count=$3 from=$4 oflag=$5 conv=$6
    shift 6
    on_device "$@" dd if="$work/data" of="$dev" bs="$bs" count="$count" skip="$from" seek="$at" iflag=skip_bytes \
        oflag="$oflag,seek_bytes" conv="$conv" status=none || guard "writing $dev at $at failed"
}

set_trace() { printf '%s\n' "$2" | sudo tee "$instance/$1" >/dev/null || guard "cannot set the trace's $1"; }

run() {
    [[ ${RUN:-} =~ $run_id ]] || {
        log "RUN is not a run id"
        exit 2
    }
    local started pid args=() i path limit store event d counts out rc cpus=()
    started=$(date +%s)
    kernel=$(uname -r)
    virt=$(systemd-detect-virt || true)
    # Another run's directory, or trace instance below, is left as it is.
    sudo mkdir -m 700 "$work" || guard "$work exists, or cannot be made"
    trap cleanup EXIT
    trap 'exit 1' HUP INT TERM PIPE

    # 1. The node's settings, the store's device, and the limits.
    identity
    pid=$(systemctl show -p MainPID --value flaminio-node) || guard "no flaminio-node unit"
    [[ $pid =~ ^[1-9][0-9]*$ ]] || guard "flaminio-node has no main process"
    mapfile -d '' -t args < <(sudo cat "$proc/$pid/cmdline")
    ((${#args[@]} > 0)) || guard "cannot read flaminio-node's command line"
    mode=copy queues=1
    for ((i = 0; i < ${#args[@]}; i++)); do
        case ${args[i]} in
            --zero-copy) mode=zero-copy ;;
            --queues) queues=${args[i + 1]:-} ;;
            --device) backing=${args[i + 1]:-} ;;
        esac
    done
    [[ $queues =~ ^[1-9][0-9]?$ ]] || {
        queues=""
        guard "flaminio-node has no valid --queues"
    }
    [[ $backing == /dev/* ]] || guard "flaminio-node has no valid --device"
    for limit in "${limits[@]}"; do
        advertised[$limit]=$(cat "$sysfs/block/$name/queue/$limit") || guard "cannot read $limit"
    done
    # The first CPU of the first and of the last queue: the kernel gives each queue a group of CPUs.
    mapfile -t args < <(find "$sysfs/block/$name/mq" -mindepth 1 -maxdepth 1 | sort -V)
    mq=${#args[@]}
    ((mq > 0)) || guard "cannot count $name's queues"
    for path in "${args[0]}" "${args[mq - 1]}"; do
        i=$(cat "$path/cpu_list") || guard "cannot read $path/cpu_list"
        i=${i%%[,-]*}
        [[ $i =~ ^(0|[1-9][0-9]{0,4})$ ]] || guard "$path has no CPU"
        cpus+=("$i")
    done
    path=$(readlink -e "$backing") || guard "$backing does not resolve"
    path=$(readlink -e "$sysfs/class/block/${path##*/}") || guard "$backing is not a block device"
    store=$(cat "$path/dev") || guard "cannot read $backing's number"
    # The kernel reports a partition's bios as its whole disk's: another partition's flush would do.
    [[ ! -e $path/partition ]] || guard "$backing is a partition: its flushes cannot be told apart"
    backing_cache=$(cat "$path/queue/write_cache") || guard "cannot read $backing's write_cache"
    log "$RUN is $dev ($devno): $mode, $queues queues; store on $backing ($store, $backing_cache); CPUs ${cpus[*]}"

    # 2. The trace: the requests issued to the device, and the bios submitted to the store's own
    # device. Not the requests of the disks under a logical volume or an array: md and the other
    # volumes flush those too.
    deadline "the trace"
    for event in block_rq_issue block_bio_queue; do
        sudo test -d "$tracefs/events/block/$event" || end no-block-trace
    done
    for d in "$devno" "$store"; do
        [[ $d =~ ^(0|[1-9][0-9]*):(0|[1-9][0-9]*)$ ]] || guard "invalid device number $d"
    done
    sudo mkdir "$instance" || guard "cannot make $instance"
    trace_made=1
    for d in "block_rq_issue $devno" "block_bio_queue $store"; do
        event=${d% *} d=${d#* }
        set_trace "events/block/$event/filter" "dev == $(((${d%:*} << 20) | ${d#*:}))"
        set_trace "events/block/$event/enable" 1
    done
    set_trace tracing_on 1

    # 3. Eight 1 MiB writes, then an empty flush.
    deadline "the first write"
    sudo dd if=/dev/urandom of="$work/data" bs=1M count=17 iflag=fullblock status=none || guard "no random data"
    identity
    zeros 0 8388608
    write_range 0 1M 8 0 direct nocreat,fsync

    # 4. Two FUA writes from 256 KiB before the first chunk boundary: the first is in two chunks.
    deadline "the writes across chunks"
    identity
    zeros 268173312 1048576
    write_range 268173312 512K 2 8388608 direct,dsync nocreat

    # 5. 4 KiB FUA writes through the first and the last queue, one after the other.
    deadline "the 4 KiB writes"
    identity
    zeros 536870912 4194304
    zeros 805306368 4194304
    write_range 536870912 4K 1024 9437184 direct,dsync nocreat taskset -c "${cpus[0]}"
    write_range 805306368 4K 1024 13631488 direct,dsync nocreat taskset -c "${cpus[1]}"

    # 6. A discard, which the device refuses.
    deadline "the discard"
    identity
    rc=0
    out=$(on_device env LC_ALL=C blkdiscard -o 0 -l 1M "$dev" 2>&1) || rc=$?
    if ((rc == 0)); then
        ioctl=accepted
    elif [[ $out == *"Operation not supported"* ]]; then
        ioctl=EOPNOTSUPP
    else
        ioctl=${out##*: }
        guard "blkdiscard failed (exit $rc): $out"
    fi

    # 7. Every written range reads back.
    deadline "the read back"
    readback=equal
    for d in "0 8388608 0" "268173312 1048576 8388608" "536870912 4194304 9437184" "805306368 4194304 13631488"; do
        read -r -a args <<<"$d"
        read_range "${args[0]}" "${args[1]}"
        rc=0
        sudo cmp -s -n "${args[1]}" "$work/read" "$work/data" 0 "${args[2]}" || rc=$?
        ((rc <= 1)) || guard "cannot compare what $dev returned"
        ((rc == 0)) || readback=differs
    done

    # 8. What the kernel issued. " MAJ,MIN RWBS " follows the event's name; F is a flush before
    # or in the request, or FUA.
    set_trace tracing_on 0
    counts=$(sudo cat "$instance/trace" | awk -v ublk="${devno/:/,}" -v store="${store/:/,}" '
        match($0, / (block_rq_issue|block_bio_queue): /) {
            event = substr($0, RSTART + 1, RLENGTH - 3)
            split(substr($0, RSTART + RLENGTH), f, " ")
            if (event == "block_rq_issue" && f[1] == ublk) {
                if (f[2] ~ /W/) w++
                if (f[2] ~ /F/) fl++
                if (f[2] ~ /D/) d++
            } else if (event == "block_bio_queue" && f[1] == store && f[2] ~ /F/) b++
        }
        END { printf "%d %d %d %d\n", w, fl, d, b }') || guard "cannot read the trace"
    lost=$(sudo find "$instance/per_cpu" -name stats -exec cat {} + |
        awk '/^(overrun|commit overrun|dropped events):/ { n += $NF; seen = 1 } END { if (!seen) exit 1; printf "%d\n", n }') || {
        lost=""
        guard "cannot read the trace's lost events"
    }
    read -r writes flushes discards backing_flushes <<<"$counts"

    for limit in "${limits[@]}"; do
        [[ ${advertised[$limit]} == "${expected[$limit]}" ]] || {
            log "$limit is ${advertised[$limit]}, not ${expected[$limit]}"
            end advertisement
        }
    done
    ((mq == queues)) || end advertisement
    ((flushes == 0)) || end flush-or-fua-issued
    ((discards == 0)) || end discard-issued
    [[ $ioctl == EOPNOTSUPP ]] || end discard-accepted
    [[ $readback == equal ]] || end readback
    # 8 + 2 + 2 x 1024 write calls, one request each at least.
    ((lost == 0 && writes >= 2058)) || end trace-incomplete
    [[ $backing_cache != "write back" ]] || ((backing_flushes >= 1)) || end backing-not-flushed
    end
}

case "${1:-}" in
    state) state ;;
    run) run ;;
    *) die "usage: block-contracts.sh state|run" ;;
esac
