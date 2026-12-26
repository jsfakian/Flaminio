#!/usr/bin/env bash
# Lab check for #47 (docs/issues/47, S15): with the link of one replica's node slow, a chunk's reads go to its other
# replica, and come back once. A slow link stands for a slow disk here. On a volume of its own (4 GiB in 16 chunks,
# RF 2), attached on TARGET, with every replica on the two nodes of REPLICAS:
#   1. set-up: the replicas moved onto REPLICAS, every ISR full, the volume written once, and attached again: a new
#      target has judged nobody yet;
#   2. healthy: random reads and writes, for four windows of the judgement (5 s each). The bytes that each replica's
#      node sends on the overlay show which of them serves the reads;
#   3. fault: 100 ms on every packet that this node sends on the overlay, for four windows;
#   4. recovery: the fault ends, four windows more;
#   5. verdict. In both modes: the latency of the reads and writes in each phase; no I/O error; the epoch, the ISRs and
#      their versions as before the fault; and no write that did not wait for the slow node. MODE=after also: the reads
#      go to the other node within two windows of the fault's start, and back within two windows of its end; the
#      target's log has two judgements, slow and then not slow, both of the slowed node; no session failed;
#   6. clean-up, however it ends: the fault ends, the load stops, and the check's volume is detached and deleted.
# MODE=before is for the lab with the build from before the change (make deploy in a checkout of it), and gives the
# latency to compare with. The check takes the lab over: it needs CONFIRM=yes. It refuses, with nothing changed, where a
# clock is not admitted (the lab's VMs, #83), while anything is attached on a data node, while the overlay's interface
# has a qdisc, and after an earlier run that left its volume. A timer on the slowed node ends the fault at most 30 s
# late even if the check is killed; its volume then stays, to be deleted once no fio runs on TARGET. What the check could
# not undo it names, with the command.
# Logs: .lab/gray-failure/<run>/.
#   make gray-failure-check TARGET=c REPLICAS="a b" MODE=before|after CONFIRM=yes
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, or who asks the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

run_pattern='^gray-[0-9]+-[0-9a-f]{8}$'
WINDOW=5 # the data plane's default, in s
PHASE=$((4 * WINDOW))
DELAY=100              # ms
FAULT=$((PHASE + 30))  # after which the node ends the fault by itself
LOAD=$((3 * PHASE + 90))
CHUNKS=16
run=gray-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
logs="$LOCAL_STATE_DIR/gray-failure/$run"
target="" one="" two="" # the nodes: the target's, and the replicas'
slowed="" other=""      # of the replicas': the one that served the reads, and the other
dev=""
load_pid=""
created=0 loaded=0 slowing=0
ended=0  # whether the fault was ended by this put_back
left=() # what could not be undone, with its command

admin() { metactl "$VM_A" "$VM_A" "$@"; }
node() { run_on_vm "$1" "$SCRIPTS/guest/node.sh" "${@:2}" </dev/null; }
guest() { ENV_VARS=$(guest_env "DEV=$dev" "LOG=/tmp/$run") run_detached "$target" "$SCRIPTS/guest/gray-failure.sh" "$@"; }

# --- Before anything is changed ---

# A data VM by its letter or its name, nothing else.
data_vm() {
    valid_id "$1" || die "invalid node: $usage"
    case $1 in
        a | "$VM_A") echo "$VM_A" ;;
        b | "$VM_B") echo "$VM_B" ;;
        c | "$VM_C") echo "$VM_C" ;;
        *) die "'$1' is no data VM: $usage" ;;
    esac
}

link() { vssh "$1" "tc qdisc show dev wg0" </dev/null; }

refuse_unless_ready() {
    local vm rc out id nodes
    for vm in "$target" "$one" "$two"; do
        [[ " $(data_vms) " == *" $vm "* ]] || die "no $vm: make data-node-up"
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") node "$vm" clock-check 2>&1) || rc=$?
        ((rc != 255)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: ${out##*$'\n'}"
    done
    out=$(etcd_meta /flaminio/v1/identity-mode | jq -r '.kvs[0].value | @base64d | fromjson | .mode') || out="unreadable"
    [[ $out == ACTIVE ]] || die "the store identity mode is not ACTIVE ($out): no volume can be made (docs/lab.md, \"Store identity\")"
    for out in volumes tombstones; do
        out=$(admin "$out" | jq -er 'if type == "object" then . else error("not an object") end
            | [(.ids // [])[], (.tombstones // [])[].volume] | join("\n")') || die "cannot list the volumes and tombstones"
        while IFS= read -r id; do
            [[ ! $id =~ $run_pattern ]] || die "an earlier run left the volume $id: once no fio runs on the node that was its TARGET, VOL=$id make vol-delete"
        done <<<"$out"
    done
    # What another volume does would be in the bytes sent, and the fault would slow it.
    for vm in "$target" "$one" "$two" $(phys_members); do
        rc=0
        out=$(node_ask "$vm" list) || rc=$?
        [[ $rc != 3 || " $target $one $two " == *" $vm "* ]] || continue
        ((rc == 0)) || die "$vm does not list its volumes: ${out:-exit $rc} (make node-up; $VM_C: make data-node-up)"
        [[ $out =~ ^ok\ limit\ [1-9][0-9]*$ ]] || die "$vm must have nothing attached: $out"
    done
    nodes=$(admin nodes) || die "cannot read the nodes"
    for vm in "$target" "$one" "$two"; do
        [[ $(jq --arg n "$vm" 'any(.nodes[]?; .id == $n and .state == "NODE_STATE_ACTIVE" and .alive and (.draining | not))' <<<"$nodes") == true ]] ||
            die "$vm must be active and alive, and not draining (metactl nodes)"
        # The fault replaces the interface's qdisc, and its end leaves none.
        out=$(link "$vm") || die "$vm: cannot read the qdisc of wg0"
        [[ $out == "qdisc noqueue "* && $out != *$'\n'* ]] ||
            die "$vm: wg0 has a qdisc already: ${out:-no answer}. The fault of an earlier run of this check ends by itself within $FAULT s; otherwise: scripts/lab.sh exec $vm sudo tc qdisc del dev wg0 root"
    done
}

# --- Restoring ---

# try LEFT CMD...: CMD in a shell of its own, so that its failure stops nothing else; LEFT is then what
# is left to do. Read its status after it: in a condition, bash would ignore errexit in CMD.
try() {
    local what=$1 rc
    shift
    (set -e; "$@")
    rc=$?
    ((rc == 0)) || left+=("$what")
    return "$rc"
}

# A process here, with the ssh that it waits for.
end_job() {
    local pids
    pids=$(pgrep -P "$1")
    # shellcheck disable=SC2086 # a word a process
    kill "$1" $pids 2>/dev/null
    wait "$1" 2>/dev/null
}

# A load whose ssh is gone goes on, to whatever volume gets the device's name next.
# shellcheck disable=SC2317 # through try
stop_load() { vssh "$target" "sudo systemctl stop 'flaminio-gray-failure-*'; ! pgrep -x fio >/dev/null" </dev/null; }

end_fault() { run_on_vm "$slowed" "$SCRIPTS/guest/chaos.sh" slow off </dev/null; }

# shellcheck disable=SC2317 # through try
link_clear() {
    local out
    out=$(link "$slowed") && [[ $out == "qdisc "* && $out != *netem* ]]
}

# shellcheck disable=SC2317 # through try
fault_over() { { ((ended == 1)) && link_clear; } || { end_fault && link_clear; }; }

# Ends the run. What is left to do is in `left`. While the load may still write, the volume is not deleted. Needs
# errexit off, and never in a condition: errexit would be off in its steps.
put_back() {
    local pid rc=0
    left=() ended=0
    # First, and looked at again in the end.
    if ((slowing == 1)) && (end_fault); then ended=1; fi
    # The load's and the readings', also one whose id a signal kept from being noted.
    for pid in $(jobs -p); do end_job "$pid"; done
    load_pid=""
    if ((loaded == 1)); then
        try "stop the run's load on $target: scripts/lab.sh exec $target sudo pkill -x fio" stop_load
        rc=$?
        ((rc != 0)) || loaded=0
    fi
    if ((created == 1 && rc != 0)); then
        left+=("only once the run's load has ended, delete $run: VOL=$run make vol-delete")
    elif ((created == 1)); then
        # It detaches the volume first.
        RERUN="VOL=$run make vol-delete" try "delete $run, with its copies on every node: VOL=$run make vol-delete" delete_volume "$run"
        rc=$?
        ((rc != 0)) || created=0
    fi
    if ((slowing == 1)); then
        try "wg0 of $slowed may still be slow. A timer there tries to end it $FAULT s after it began; to look: scripts/lab.sh exec $slowed tc qdisc show dev wg0; to end it: scripts/lab.sh exec $slowed sudo tc qdisc del dev wg0 root" fault_over
        rc=$?
        ((rc != 0)) || slowing=0
    fi
}

# tell MESSAGE: to restore.log, and to the terminal if that is still there.
tell() {
    warn "$*"
    { warn "$*"; } 2>&3 || true
}

# On a failure only.
restore() {
    local what
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    # Not the terminal, whose loss would make each step fail that logs something.
    # Nor a log that cannot be written, on a full disk.
    if { echo "restoring" >>"$logs/restore.log"; } 2>/dev/null; then exec >>"$logs/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    tell "restoring after a failure: this may take some minutes (its steps: $logs/restore.log)"
    # Again if something is left: a step that the failure cut off may still have been going on in its VM.
    put_back
    if ((${#left[@]} > 0)); then
        sleep 60
        put_back
    fi
    if ((${#left[@]} == 0)); then
        tell "restored: no fault, no load, and no volume of this run is left"
    else
        for what in "${left[@]}"; do tell "not undone: $what"; done
    fi
}

# A signal that comes just as the check fails, before `restore` ignores it, would otherwise end the
# restore with an `exit`.
interrupted() {
    trap '' HUP INT TERM PIPE
    restore
    trap - EXIT
    exit 1
}

# --- Clocks ---

# All times are of this machine's clock, in ms.
now() { python3 -I -c 'import time; print(time.time_ns() // 1000000)'; }

# offset NODE: what is added to a time of NODE's clock. Taken as its answer comes, not when its ssh ends.
offset() {
    vssh "$1" "date +%s%3N" </dev/null | {
        read -r there
        here=$(now)
        [[ $there =~ ^[1-9][0-9]{12}$ ]] && echo $((here - there))
    }
}

# --- Steps ---

# Every chunk is in sync on the two nodes of REPLICAS and on no other, with nothing pending.
placed() {
    [[ $(admin get "$run" | jq --arg a "$one" --arg b "$two" "([\$a, \$b] | sort) as \$want | (.volume.chunks | length) == $CHUNKS and all(.volume.chunks[];
        ($chunk_replica_nodes | sort) == \$want and ($chunk_isr_nodes | sort) == \$want
        and .movingToRef == null and (.releasedRefs // []) == [] and (.initialPendingRefs // []) == [])") == true ]]
}

# The volume's epoch, target, replicas and ISRs, with the count of each ISR's changes.
record() {
    admin get "$run" | jq -ceS ".volume | {epoch, target, chunks: [.chunks[] | {isrVer, replicas: ($chunk_replica_nodes | sort), isr: ($chunk_isr_nodes | sort)}]}"
}

attach() {
    VOL=$run cmd_vol attach "$target" >/dev/null
    dev=$(node_device "$target" "$run")
}

move_replicas() {
    local moves chunk from to out
    moves=$(admin get "$run" | jq -r --arg a "$one" --arg b "$two" "[\$a, \$b] as \$want | .volume.chunks | to_entries[] | .key as \$i
        | (.value | $chunk_replica_nodes) as \$have | (\$have - \$want) as \$from | (\$want - \$have) as \$to | range(\$from | length) | \"\(\$i) \(\$from[.]) \(\$to[.])\"") ||
        die "cannot read the replicas of $run"
    [[ -n $moves ]] || return 0
    while read -r chunk from to; do
        { [[ $chunk =~ ^[0-9]+$ ]] && valid_id "$from" && valid_id "$to"; } || die "cannot read the replicas of $run"
        out=$(admin move "$run" "$chunk" "$from" "$to" </dev/null) || die "moving chunk $chunk of $run from $from to $to failed"
        [[ $(jq '.applied == true' <<<"$out") == true ]] || die "the move of chunk $chunk of $run from $from to $to was refused: $(jq -r .reason <<<"$out")"
    done <<<"$moves"
}

# The lines of the volume in the target's log that tell a judgement, or a session that failed. The first `earlier` of them
# are those of the set-up.
journal() {
    local out
    out=$(node "$target" logs) || return
    awk -v a="flaminio-node: $run: latency of " -v b="flaminio-node: $run: session to " 'index($0, a) == 1 || index($0, b) == 1' <<<"$out"
}

# read_sent NODE: each second, the time there and the bytes that NODE has sent on the overlay. It ends by itself: its ssh
# may outlive this check.
read_sent() {
    vssh "$1" "for _ in \$(seq $((LOAD + 300))); do echo \"\$(date +%s%3N) \$(cat /sys/class/net/wg0/statistics/tx_bytes)\" || exit; sleep 1; done" \
        </dev/null >"$logs/sent.$1" 2>>"$logs/sent.log" &
}

loading() { kill -0 "$load_pid" 2>/dev/null || die "the load on $run ended early (an I/O error?): $logs/load.log"; }

end_load() {
    local rc=0 start=$SECONDS
    log "waiting for the load to end"
    while kill -0 "$load_pid" 2>/dev/null; do
        ((SECONDS - start < LOAD + 120)) || die "the load on $run does not end: $logs/load.log"
        sleep 5
    done
    wait "$load_pid" || rc=$?
    load_pid=""
    ((rc == 0)) || die "the load on $run failed (exit $rc): $logs/load.log"
    loaded=0
}

# What was measured. Its arguments are "KEY=VALUE"; `phase` says which question it answers:
#   healthy   prints the node that served the reads
#   all       prints the figures, and each condition that does not hold; it fails if there is one
# shellcheck disable=SC2016 # Python
evaluate='import re, statistics, sys

a = dict(arg.split("=", 1) for arg in sys.argv[1:])
logs, run, window, delay = a["logs"], a["run"], int(a["window"]) * 1000, int(a["delay"])
healthy, healthy_end, fault, off, recovery, end = (int(a.get(k, 0)) for k in ("healthy", "healthy_end", "fault", "off", "recovery", "end"))
wrong = []


def rows(name, node, width):
    with open(f"{logs}/{name}") as f:
        lines = [re.split("[, ]+", line.strip()) for line in f if line.endswith("\n")]
    out = [(int(row[0]) + int(a[f"offset.{node}"]), int(row[1])) for row in lines if len(row) >= width]
    return sorted(out)


# sent(NODE, FROM, TO): the bytes that NODE sent in each second of that time.
def sent(node, start, stop):
    r = rows(f"sent.{node}", node, 2)
    if not r or r[0][0] > start + 5000 or r[-1][0] < stop or any(b[0] - x[0] > 5000 and b[0] > start and x[0] < stop for x, b in zip(r, r[1:])):
        sys.exit(f"the readings of the bytes that {node} sent have a gap")
    if any(b[1] < x[1] for x, b in zip(r, r[1:])):
        sys.exit(f"the count of the bytes that {node} sent went back: did its interface restart?")

    def at(t):
        if t <= r[0][0]:
            return r[0][1]
        for x, b in zip(r, r[1:]):
            if t <= b[0]:
                return x[1] + (b[1] - x[1]) * (t - x[0]) / max(b[0] - x[0], 1)
        return r[-1][1]

    marks = [at(t) for t in range(start, stop + 1, 1000)]
    return [b - x for x, b in zip(marks, marks[1:])]


def rate(per_second):
    return sum(per_second) / max(len(per_second), 1) / 1048576


if a["phase"] == "healthy":
    x, y = a["one"], a["two"]
    # The last readings may still be on their way.
    rx, ry = (rate(sent(n, healthy, healthy_end - 3000)) for n in (x, y))
    if max(rx, ry) < 1 or max(rx, ry) < 4 * min(rx, ry):
        sys.exit(f"cannot tell which node serves the reads: {x} sent {rx:.1f} MiB/s, {y} {ry:.1f} MiB/s")
    print(x if rx > ry else y)
    sys.exit()

slowed, other, after = a["slowed"], a["other"], a["mode"] == "after"

# The latency, in ms, of each second that lies in the phase.
lat = {"read": rows("load_lat.1.log", a["target"], 2), "write": rows("load_lat.2.log", a["target"], 2)}
phases = [("healthy", healthy, healthy_end), ("fault, first 2 windows", fault, fault + 2 * window), ("fault, the rest", fault + 2 * window, off),
          ("recovery, first 2 windows", recovery, recovery + 2 * window), ("recovery, the rest", recovery + 2 * window, end)]
for name, start, stop in phases:
    line = f"{name}:"
    for kind in ("read", "write"):
        ms = [v / 1e6 for t, v in lat[kind] if start <= t - 1000 and t <= stop]
        if ms:
            line += f" {kind} {statistics.median(ms):.2f} ms (worst second {max(ms):.2f});"
        else:
            line += f" no {kind};"
            wrong.append(f"no {kind} completed in a whole second of: {name}")
    sends = ", ".join(f"{n} sent {rate(sent(n, start, stop)):.1f} MiB/s" for n in (slowed, other))
    print(line, sends)
for kind in ("read", "write"):
    if not lat[kind] or lat[kind][-1][0] < end - 2000:
        wrong.append(f"the {kind}s ended before the last phase did")
quick = [v / 1e6 for t, v in lat["write"] if fault + 1000 <= t - 1000 and t <= off and v < delay * 1e6]
if quick:
    wrong.append(f"a write did not wait for {slowed}: with {delay} ms on its link, a second of writes took {min(quick):.2f} ms on average")


# moved(TO, AWAY, FROM, UNTIL): how long after FROM the last second ended in which TO did not send more than AWAY, in s.
def moved(to, away, start, stop):
    behind = [i for i, (x, y) in enumerate(zip(sent(to, start, stop), sent(away, start, stop))) if x <= y]
    return behind[-1] + 1 if behind else 0


there, back = moved(other, slowed, fault, off), moved(slowed, other, recovery, end)
limit = 2 * window // 1000 + 1
with open(f"{logs}/journal") as f:
    lines = f.read().splitlines()
if after:
    print(f"the reads were on {other} {there} s after the start of the fault, and on {slowed} {back} s after its end")
    if there > limit:
        wrong.append(f"the reads did not move to {other} within {limit} s of the start of the fault, or did not stay there")
    if back > limit:
        wrong.append(f"the reads did not return to {slowed} within {limit} s of the end of the fault, or did not stay there")
    n = "([0-9]+|-)"
    form = re.compile(f"flaminio-node: {re.escape(run)}: latency of (.+) at epoch ([0-9]+): (slow for at least [0-9]+ windows?|not slow|not slow [(]unjudged_lapse[)]): "
                      f"samples {n}, behind {n}, late {n} us(, median [(]estimate[)] {n} us, others {n} us)?")
    got = []
    for line in (x for x in lines if ": latency of " in x):
        m = form.fullmatch(line)
        got.append((m[1], m[2], m[3].split(" for ")[0]) if m else line)
    want = [(slowed, a["epoch"], "slow"), (slowed, a["epoch"], "not slow")]
    if got != want:
        wrong.append(f"the log was to have two judgements, {slowed} slow and then not slow, and has {len(got)}: "
                     + ("; ".join(x for x in lines if ": latency of " in x) or "none"))
sessions = sum(": session to " in x for x in lines)
print(f"sessions of the volume that failed: {sessions}")
if after and sessions:
    wrong.append(f"{sessions} sessions of the volume failed")
for why in wrong:
    print(f"WRONG: {why}")
sys.exit(1 if wrong else 0)'

evaluated() {
    python3 -I -c "$evaluate" "logs=$logs" "run=$run" "window=$WINDOW" "delay=$DELAY" "one=$one" "two=$two" "target=$target" \
        "healthy=$healthy" "healthy_end=$healthy_end" "${offsets[@]}" "$@"
}

usage='usage: make gray-failure-check TARGET=a|b|c REPLICAS="a b" MODE=before|after CONFIRM=yes, with three different nodes'
[[ $# == 0 && ${MODE:-} =~ ^(before|after)$ ]] || die "$usage"
mode=$MODE
[[ ${REPLICAS:-} =~ ^([^[:space:]]+)\ +([^[:space:]]+)$ ]] || die "REPLICAS must be two nodes: $usage"
one=${BASH_REMATCH[1]} two=${BASH_REMATCH[2]}
target=$(data_vm "${TARGET:-}")
one=$(data_vm "$one")
two=$(data_vm "$two")
[[ $target != "$one" && $target != "$two" && $one != "$two" ]] || die "TARGET holds no replica, and REPLICAS are two nodes: $usage"
[[ ${CONFIRM:-} == yes ]] || die "this takes the lab over for some minutes, and slows the overlay of $one or $two: $usage"
exec 3>&2 </dev/null
refuse_unless_ready
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "1. $run: 4 GiB, RF 2, on $one and $two, attached on $target (MODE=$mode, logs: $logs)"
created=1
admin create "$run" 4G 2 1 256M "$one" >/dev/null || die "creating $run failed"
attach
move_replicas
wait_for "$run to be in sync on $one and $two alone" 300 placed
loaded=1
guest fill >>"$logs/load.log" 2>&1 || die "writing $run failed: $logs/load.log"
loaded=0
# The moves and the first write may have made a node slow.
VOL=$run cmd_vol detach "$target"
attach
wait_for "$run to be in sync on $one and $two alone" 300 placed
earlier=$(journal | wc -l) || die "cannot read $target's log"
offsets=()
for vm in "$target" "$one" "$two"; do
    out=$(offset "$vm") || die "cannot read $vm's clock"
    offsets+=("offset.$vm=$out")
done

log "2. healthy: reads and writes for $PHASE s"
read_sent "$one"
read_sent "$two"
# Before it is: a signal may come between.
loaded=1
guest load "$LOAD" >>"$logs/load.log" 2>&1 &
load_pid=$!
start=$SECONDS
until vssh "$target" "pgrep -x fio" </dev/null >/dev/null 2>&1; do
    loading
    ((SECONDS - start < 60)) || die "the load on $run does not start: $logs/load.log"
    sleep 2
done
healthy=$(now)
sleep "$PHASE"
loading
healthy_end=$(now)
slowed=$(evaluated phase=healthy) || die "no fault was made: $logs"
other=$one
[[ $slowed != "$one" ]] || other=$two
log "$slowed serves the reads"
out=$(journal) || die "cannot read $target's log"
out=$(tail -n "+$((earlier + 1))" <<<"$out")
[[ $mode == before || $out != *": latency of "* ]] || die "a node was judged before the fault: $(grep -F ': latency of ' <<<"$out")"
before=$(record) || die "cannot read $run"

log "3. fault: $DELAY ms on what $slowed sends, for $PHASE s"
# Before it is: the answer may be lost.
slowing=1
run_on_vm "$slowed" "$SCRIPTS/guest/chaos.sh" slow on "${DELAY}ms" "$FAULT" </dev/null || die "$slowed was not slowed"
fault=$(now)
sleep "$PHASE"
loading

log "4. recovery: $PHASE s"
off=$(now)
end_fault || die "the fault on $slowed did not end, or that cannot be shown"
recovery=$(now)
sleep "$PHASE"
end=$(now)
loading

log "5. the verdict"
end_load
for out in 1 2; do
    vssh "$target" "cat /tmp/${run}_lat.$out.log" </dev/null >"$logs/load_lat.$out.log" || die "cannot read the load's latency"
done
out=$(journal) || die "cannot read $target's log"
tail -n "+$((earlier + 1))" <<<"$out" >"$logs/journal"
after=$(record) || die "cannot read $run"
printf '%s\n' "$before" "$after" >"$logs/record"
rc=0
evaluated phase=all "mode=$mode" "slowed=$slowed" "other=$other" "fault=$fault" "off=$off" "recovery=$recovery" "end=$end" \
    "epoch=$(jq -r .epoch <<<"$before")" \
    >"$logs/figures" 2>&1 || rc=$?
cat "$logs/figures" >&2
[[ $after == "$before" ]] || die "$run changed: $before, now $after"
((rc == 0)) || die "the verdict: $(grep -F WRONG: "$logs/figures" || tail -1 "$logs/figures")"

log "6. clean-up"
set +e
put_back
set -e
((${#left[@]} == 0)) || die "the checks passed, but not all is as before"
trap - EXIT
if [[ $mode == after ]]; then
    log "OK: with the link of $slowed slow, the reads went to $other, and came back once; no ISR changed (figures: $logs/figures)"
else
    log "OK: MODE=before measured the load with the link of $slowed slow; no ISR changed (figures: $logs/figures)"
fi
