#!/usr/bin/env bash
# The chaos run (docs/issues/49, S8 to S15): ROUNDS rounds of faults on VOL, under two loads. A client on the target writes
# and reads one block in each of four chunks, and records it (flaminio-history); fio writes SIZE bytes from 4096 on, and
# verifies them. Each round:
#   1. every ISR is full; fio starts on the target, and while it runs, faults of the seed's sequence hit the rest: the other
#      data node stops, is cut off or gets a slow link, or fl-w's etcd member and metadata service stop. Each is
#      confirmed in effect, and confirmed healed (chaos-heal.sh);
#   2. fio has verified, every ISR is full and the client still gets answers: the target's node is killed, with writes of
#      the client in flight. The client is ended, its history is marked and fetched;
#   3. the volume is attached on the other node, where a new client goes on, and fio verifies there. The killed node starts.
# Then the volume goes back to fl-a, the last client reads each block, and the checker decides on all histories: whether some
# order of the operations explains every answer. It covers these four blocks, not the volume.
# It refuses, with nothing changed: where the clock is not admitted (the lab's VMs, #83); while an earlier run is not healed;
# another volume than one of 2 replicas, a minimum of 1 and at least 8 chunks on fl-a and fl-b; a volume of another check
# or of the CSI driver; and while either node has another volume, which the kills would hit.
# However it ends, it undoes its faults and ends its clients and fio jobs, from its ledger; what is left it names.
# Kept in .lab/chaos/run-<16 hex>/: segment-<n>, manifest, verdict.json, report, faults.log, fio.log, seed, heal-ledger and,
# after a failure, restore.log. Nothing of a node's journal is among them.
#   make chaos [ROUNDS=4] [SEED=n] [VOL=vol1] [SIZE=4G]
set -euo pipefail
# lab.sh's functions, the faults and their healing, with nothing of the caller's environment that changes a node.
# shellcheck source=chaos-heal.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/chaos-heal.sh"

FAULTS=20               # at most, in a round: a longer load goes on without
# The ledger takes no action after its line 9,000. A round writes three lines for its client, each of its two fio jobs, its
# kill and each fault. Two more clients may follow the last round.
MOST=$(((8998 - 6) / (12 + 3 * FAULTS)))
HISTORIES=$((128 << 20)) # of all segments together: the checker's limit
KEPT=$((8 << 20))       # of all other kept files together
ANSWER=$((16 << 20))    # of one answer of a VM
OFFSET=4096             # fio's: block 0 is the client's

rounds=${ROUNDS:-4} size=${SIZE:-4G}
dir="" work=""
target=$VM_A other=$VM_B round=0
segment=0 where="" segdir="" unit=""    # of the client: its number, VM, directory and unit there
uncollected=""                          # its history is still on its VM alone
used=0                                  # bytes of the histories that are here
client_pid="" load_pid=""               # the processes here that wait for the client and for fio
dev="" count=0 healed_at=0
why="it was interrupted, or a command failed (above)"

# --- Calls ---

# runs_here PID: that child of this shell still runs. Not `kill -0`: bash reaps a child as soon as it ends, and its number
# may then be that of any other process.
runs_here() { [[ $'\n'$(jobs -pr)$'\n' == *$'\n'"$1"$'\n'* ]]; }

# end_tree PID: that child of this shell, if it still runs, and all that it started.
end_tree() {
    runs_here "$1" || return 0
    { end_call "$1"; wait "$1"; } 2>/dev/null || true
}

# for_at_most SECONDS CMD...: CMD, with this input. One that takes longer is ended here: 124. For what does not go through
# `limited`: an answer over 64 KiB or with zero bytes, as a history is, and a call with an input.
for_at_most() {
    local limit=$1 pid i rc=0
    shift
    "$@" <&0 &
    pid=$!
    for ((i = 0; i < limit * 10; i++)); do
        runs_here "$pid" || {
            wait "$pid" || rc=$?
            # Named: in a trap, a bare return gives the status from before it.
            return "$rc"
        }
        command sleep 0.1
    done
    end_tree "$pid"
    return 124
}

# ask CMD...: what a VM answers, within two minutes.
ask() { for_at_most 120 "$@" 2>/dev/null </dev/null | head -c "$ANSWER"; }

# fail WHY: ends the run. WHY goes to the report: never a VM's words.
fail() {
    why=$*
    die "$why"
}

# quote FILE: the end of what a job said, on the terminal.
quote() { note "it said: $(tail -c 500 "$1" 2>/dev/null | tr -d '\0' | { IFS= read -r -d '' said || true; printf %q "$said"; })"; }

# --- Before anything is changed ---

number() { [[ $1 =~ ^[1-9][0-9]*$ ]]; }

refuse_arguments() {
    local ours='^((pvc|bench|bc|cap|csi-expand|dirty-resync|du17|gray|qos|rebuild|releases|resync|rot16|scrub|smoke)-|wbench$|dz18)'
    [[ $rounds =~ ^[1-9][0-9]{0,2}$ ]] || die "ROUNDS must be 1 to 999"
    ((rounds <= MOST)) || die "ROUNDS can be $MOST at most: the ledger of a run holds no more, with up to $FAULTS faults in each"
    [[ -n ${SEED:-} ]] || SEED=$((16#$(od -An -v -N7 -tx1 /dev/urandom | tr -d ' \n') % 999999999999999999 + 1))
    seed_set "$SEED" || exit 1
    valid_id "$VOL" || die "VOL is not a volume id"
    [[ ! $VOL =~ $ours ]] || die "VOL=$VOL is named as a volume of the CSI driver or of another check: this run would overwrite it"
    [[ $size =~ ^([1-9][0-9]{0,8})([KMG]?)$ ]] || die "SIZE must be a size such as 4G"
    bytes=${BASH_REMATCH[1]}
    case ${BASH_REMATCH[2]} in K) ((bytes <<= 10)) ;; M) ((bytes <<= 20)) ;; G) ((bytes <<= 30)) ;; esac
    ((bytes % 1048576 == 0)) || die "SIZE must be whole MiB"
}

refuse_unhealed() {
    local run open
    for run in "$LOCAL_STATE_DIR"/chaos/run-*; do
        # One that ended before it had a ledger had done nothing.
        [[ -e $run/heal-ledger || -L $run/heal-ledger ]] || continue
        open=$(ledger_open "$run") || die "the ledger of an earlier run cannot be read: $(printf %q "$run"): look there, and move it away once nothing of that run is left"
        [[ -z $open ]] || die "an earlier run is not healed, or still goes on: make chaos-heal RUN_DIR=$(printf %q "$run")"
    done
}

refuse_unless_ready() {
    local vm rc out n chunk bytes_each volume reach
    for vm in $(vms_of all); do
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") for_at_most 120 guest "$vm" node.sh clock-check 2>&1 </dev/null | head -c 65536) || rc=$?
        ((rc != 255 && rc != 124)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: $(printf %q "${out##*$'\n'}")"
    done
    # Otherwise the start of a node might activate it.
    out=$(ask etcd_meta /flaminio/v1/identity-mode | jq -r '.kvs[0].value | @base64d | fromjson | .mode' 2>/dev/null) || out=""
    [[ $out == ACTIVE ]] || die "the store identity mode is not shown to be ACTIVE (docs/lab.md, \"Store identity\"): this run changed nothing"
    witness_up || die "the etcd member and the metadata service of $VM_W do not both answer: make etcd-up, make meta-up"
    for vm in $(vms_of all); do
        { undelayed "$vm" && joined "$vm" "$(other_than "$vm")"; } ||
            die "$vm: its overlay link is cut or slow already, or cannot be read: end that first"
        rc=0
        out=$(ask guest "$vm" node.sh list) || rc=$?
        # 3: its node does not run, and has nothing.
        ((rc != 3)) || continue
        [[ $rc == 0 && $out =~ ^ok\ limit\ [1-9][0-9]*(\ "$VOL"\ [a-z]+)?$ ]] ||
            die "$vm must have no volume but $VOL, as this run kills its node: $(printf %q "${out:0:500}")"
    done
    out=$(ask metactl "$VM_A" "$VM_A" get "$VOL" | jq -r '.volume | "\(.id) \(.chunks | length) \(.chunkBytes) \(.replicas) \(.minIsr)"' 2>/dev/null) || out=""
    [[ $out =~ ^("$VOL")\ ([1-9][0-9]{0,6})\ ([1-9][0-9]{0,11})\ ([0-9]+)\ ([0-9]+)$ ]] || die "the record of $VOL cannot be read: make vol-create?"
    volume=("${BASH_REMATCH[@]:2}")
    n=${volume[0]} bytes_each=${volume[1]}
    [[ ${volume[2]} == 2 && ${volume[3]} == 1 ]] || die "$VOL must have 2 replicas and a minimum of 1: it has ${volume[2]} and ${volume[3]}"
    ((n >= 8 && bytes_each % 4096 == 0)) || die "$VOL must have at least 8 chunks, of whole blocks: it has $n of $bytes_each bytes"
    reach=$((n / 2))
    reach=$((reach * bytes_each))
    ((OFFSET + bytes <= reach)) || die "SIZE=$size reaches the checked block of chunk $((n / 2)) of $VOL: it must be less than $reach bytes"
    checked=$(printf '%s,' 0 $((n / 2)) $((3 * n / 4)) $((n - 1)))
    checked=${checked%,}
    blocks=""
    for chunk in ${checked//,/ }; do blocks+=,$((chunk * (bytes_each / 4096))); done
    blocks=${blocks#,}
    volume_shows "$on_both" || die "$VOL must have its chunks $checked on $VM_A and $VM_B, where the faults are"
}

# The client for the VMs, the same for this machine, which seals, and the checker.
build() {
    local bin
    log "building flaminio-history and the checker"
    mkdir -p "$LOCAL_STATE_DIR/bin"
    # In a shell of its own: the caller's LOCAL_STATE_DIR and SSH_IDENTITY may be relative to where this one is.
    # CARGO_TARGET_DIR is cargo's, so relative to where cargo runs.
    { bin=$(cd "$LOCAL_STATE_DIR/bin" && pwd) && checker=$(
        {
            cd "$REPO_ROOT" &&
                GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o "$bin/flaminio-history" ./control/cmd/flaminio-history &&
                env -u GOOS -u GOARCH go build -trimpath -o "$bin/flaminio-history-here" ./control/cmd/flaminio-history &&
                cd dataplane && "${CARGO:-cargo}" build -q --release -p flaminio-repl --example check_history &&
                cd "${CARGO_TARGET_DIR:-target}"
        } >&2 && pwd
    )/release/examples/check_history && [[ -x $checker ]]; } ||
        die "flaminio-history or its checker cannot be built (above): this run changed nothing"
}

# --- Undoing ---

# On a failure only.
restore() {
    local what
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    # Not the terminal, whose loss would make each step fail that logs something.
    # Nor a log that cannot be written, on a full disk.
    if { echo "restoring" >>"$dir/restore.log"; } 2>/dev/null; then exec >>"$dir/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    tell "the run failed, or was interrupted: undoing what it did. This may take some minutes (its steps: $dir/restore.log)"
    # First, so that they start nothing any more.
    [[ -z $client_pid ]] || end_tree "$client_pid"
    [[ -z $load_pid ]] || end_tree "$load_pid"
    # A call that was cut off here may still be going on in its VM: a unit that is starting, a fault.
    sleep 10
    heal_all "$dir" || {
        sleep 15
        heal_all "$dir"
    }
    for what in ${left[@]+"${left[@]}"}; do tell "not undone: $what"; done
    ((${#left[@]} > 0)) || tell "undone, each step confirmed: no fault, client or fio job of this run is left"
    if [[ -n $uncollected ]]; then
        # It has its End already, or cannot get one: it is evidence all the same.
        # In a shell of its own: in a trap, act's bare return would give the status from before it.
        (patience=120 act guest "$where" history.sh end "$segdir")
        collect || tell "the history of segment $segment is not here: $where has it in ~/.flaminio-lab/$segdir"
    fi
    { echo "FAILED: $why" >>"$dir/report"; } 2>/dev/null || tell "the report cannot be written"
    kept_is_bounded
    tell "FAILED: $why. Kept: $dir"
    rm -rf "${work:?}"
}

# A signal that comes just as the run fails, before `restore` ignores it, would otherwise end the
# restore with an `exit`.
interrupted() {
    trap '' HUP INT TERM PIPE
    restore
    trap - EXIT
    exit 1
}

# kept_is_bounded: all but the histories, together.
kept_is_bounded() {
    local file sum=0 n
    for file in "$dir"/*; do
        [[ -f $file && ${file##*/} != segment-* ]] || continue
        n=$(wc -c <"$file") || return 1
        ((sum += n, 1))
    done
    ((sum > KEPT)) || return 0
    echo "FAILED: the kept files, without the histories, are more than $KEPT bytes" >>"$dir/report"
    return 1
}

# --- The volume ---

# shellcheck disable=SC2016 # jq's
on_both='([$a, $b] | sort) as $both | [.volume.chunks[$checked[]] | '$chunk_replica_nodes' | sort == $both] == [true, true, true, true]'
# shellcheck disable=SC2016 # jq's
full='(.volume.chunks | length > 0) and all(.volume.chunks[]; ('$chunk_replica_nodes' | sort) as $r | ($r | length) == 2 and ('$chunk_isr_nodes' | sort) == $r)'

# volume_shows JQ: its record makes that true.
volume_shows() {
    [[ $(ask metactl "$VM_A" "$VM_A" get "$VOL" |
        jq --arg v "$VOL" --arg a "$VM_A" --arg b "$VM_B" --argjson checked "[$checked]" ".volume.id == \$v and ($1)" 2>/dev/null) == true ]]
}
isr_full() { volume_shows "$full"; }
wait_full() { within 900 isr_full || fail "round $round: not every ISR of $VOL is full after 900 s"; }

attach() { act env "VOL=$VOL" bash "$SCRIPTS/lab.sh" vol attach "$1" || fail "round $round: $VOL cannot be attached on $1"; }

# serving VM: its node says that it serves VOL; `dev` is where. Just before anything is started that writes there.
serving() {
    { dev=$(ask node_device "$1" "$VOL") && valid_device "$dev"; } || fail "$1 does not say that it serves $VOL: nothing more is written there"
}

# --- The client and fio ---

# exit_code VM UNIT: of a unit that has ended by itself; otherwise "none".
exit_code() { vssh "$1" "f=~/.flaminio-lab/$2.rc; if [ -e \$f ] || [ -L \$f ]; then echo \"rc=\$(head -c 9 \$f)\"; else echo none; fi"; }
began() { [[ $(ask guest "$1" history.sh unit-state "$2") == active || $(ask exit_code "$1" "$2") =~ ^rc=[0-9]+$ ]]; }
ended() { [[ $(ask exit_code "$where" "$unit") =~ ^rc=[0-9]+$ ]]; }

# answers MORE_THAN: the client's operations that were answered with success, in `count`.
answers() {
    local n
    n=$(ask guest "$where" history.sh status "$segdir") && [[ $n =~ ^(0|[1-9][0-9]{0,11})$ ]] || return 1
    count=$n
    ((count > $1))
}

client_runs() {
    runs_here "$client_pid" && return
    quote "$work/client"
    fail "round $round: the client on $where ended by itself"
}

# start_client VM: the next segment.
start_client() {
    local most=$((HISTORIES - used)) env
    ((most > 0)) || fail "round $round: the histories have no room for another segment"
    segment=$((segment + 1)) where=$1
    segdir=chaos-$h/$segment unit=flaminio-history-$h-$segment
    act guest "$where" history.sh prepare "$segdir" || fail "$where: no directory for segment $segment"
    ledger intend client "$where" "$unit" || fail "the ledger cannot be written: no client was started"
    serving "$where"
    uncollected=1
    env=$(guest_env "DEV=$dev" "SEGMENT=$segment" "RUN_NONCE=$nonce" "NODE=$where" "BLOCKS=$blocks" "MAX_BYTES=$most")
    # Its errors are bounded, too: they have what ssh shows of the VM's.
    (DETACHED_UNIT=$unit ENV_VARS=$env run_detached "$where" "$SCRIPTS/guest/history.sh" run "$segdir" 2>&1 | head -c 65536) >"$work/client" &
    client_pid=$!
    { within 60 began "$where" "$unit" && ledger confirmed client "$where" "$unit"; } || fail "$where: the client of segment $segment is not shown to run"
    # The first operation on each block.
    within 60 answers 3 || {
        quote "$work/client"
        fail "$where: the client of segment $segment gets no answers"
    }
}

# collect: the history of this segment. Never more than its client was allowed, and never shown.
collect() {
    local most=$((HISTORIES - used)) part=$dir/part-$segment n=0 rc=0
    for_at_most 900 guest "$where" history.sh collect "$segdir" "$most" 2>/dev/null </dev/null | head -c $((most + 1)) >"$part" || rc=$?
    # What could not be written is not read.
    [[ $rc != 0 || ! -f $part ]] || n=$(wc -c <"$part") || n=0
    if ((n == 0 || n > most)) || ! mv "$part" "$dir/segment-$segment"; then
        rm -f "$part"
        note "segment $segment: no history of 1 to $most bytes (exit $rc)"
        return 1
    fi
    used=$((used + n)) uncollected=""
}

# end_segment: once its client is gone.
end_segment() {
    patience=120 act guest "$where" history.sh end "$segdir" || fail "$where: segment $segment cannot be ended"
    collect || fail "$where: the history of segment $segment cannot be fetched"
}

# stop_client: it reads each block a last time, and ends by itself.
stop_client() {
    client_runs
    act guest "$where" chaos.sh stop-client "$segdir" || fail "$where: the client of segment $segment cannot be told to stop"
    within 45 ended || fail "$where: the client $unit did not end within 45 s"
    says '^rc=0$' exit_code "$where" "$unit" || {
        quote "$work/client"
        fail "$where: the client of segment $segment failed"
    }
    heal client "$where" "$unit" || fail "$where: the client of segment $segment is not shown to have ended"
    end_tree "$client_pid"
    client_pid=""
}

# start_fio VM VERIFY_ONLY
start_fio() {
    local env
    ledger intend fio "$1" "$fio-$round" || fail "the ledger cannot be written: no fio was started"
    serving "$1"
    env=$(guest_env "DEV=$dev" SEED=7410 "SIZE=$size" "OFFSET=$OFFSET" "LOG=/tmp/chaos-$h-$round" "VERIFY_ONLY=$2")
    (DETACHED_UNIT=$fio-$round ENV_VARS=$env run_detached "$1" "$SCRIPTS/guest/write-load.sh" 2>&1 | head -c 65536) >"$work/fio" &
    load_pid=$!
    load_since=$SECONDS
    { within 60 began "$1" "$fio-$round" && ledger confirmed fio "$1" "$fio-$round"; } || fail "round $round: fio is not shown to run on $1"
}

# end_fio VM load|verify: it has ended, with no error, and verified every byte.
end_fio() {
    local rc=0 line mib=$((bytes >> 20)) limit=$((1800 + (bytes >> 22)))
    while runs_here "$load_pid"; do
        client_runs
        ((SECONDS - load_since < limit)) || fail "round $round: fio on $1 has not ended after $limit s"
        sleep 5
    done
    wait "$load_pid" || rc=$?
    load_pid=""
    line=$(grep -a '^  wrote ' "$work/fio") || line=""
    { [[ $rc == 0 && $line =~ ^\ \ (wrote\ ([0-9]{1,12})\ MiB,\ verified\ ([0-9]{1,12})\ MiB,\ errors\ 0\;\ p99\ write\ [0-9]+\ ns,\ read\ [0-9]+\ ns)$ ]] &&
        ((10#${BASH_REMATCH[3]} >= mib)) && { [[ $2 == verify ]] || ((10#${BASH_REMATCH[2]} >= mib)); }; } || {
        quote "$work/fio"
        fail "round $round: fio on $1 ($2) failed, or did not verify $size (exit $rc)"
    }
    echo "$round $1 $2 ${BASH_REMATCH[1]}" >>"$dir/fio.log" || fail "fio.log cannot be written"
    log "  fio on $1 ($2): ${BASH_REMATCH[1]}"
    heal fio "$1" "$fio-$round" || fail "round $round: fio on $1 is not shown to have ended"
}

# --- The faults ---

# mark KIND VM injected|healed: with the time on the target's clock. For the report only.
mark() {
    says '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12} [1-9][0-9]{0,18}$' guest "$target" history.sh clock || fail "$target does not tell its time"
    echo "$round $1 $2 $3 $answer" >>"$dir/faults.log" || fail "faults.log cannot be written"
}

too_short="fio ended before the first fault: a larger SIZE is needed"

# one_fault: after `done_here` others in this round.
one_fault() {
    local vm=$other
    next_fault
    [[ $fault != witness ]] || vm=$VM_W
    log "  fault: $fault on $vm, for ${hold[$fault]} s"
    inject "$fault" "$vm" "$target" || fail "round $round: $fault on $vm is not confirmed in effect"
    # A short job ends on its VM long before the process here that waits for it sees that.
    ((done_here > 0)) || says '^none$' exit_code "$target" "$fio-$round" || {
        [[ $answer =~ ^rc=[0-9]+$ ]] || fail "round $round: fio is not shown to run during its first fault"
        # It may have failed under the fault: that is no matter of SIZE.
        end_fio "$target" load
        fail "round $round: $too_short"
    }
    mark "$fault" "$vm" injected
    sleep "${hold[$fault]}"
    heal "$fault" "$vm" "$target" || fail "round $round: $fault on $vm is not confirmed healed"
    mark "$fault" "$vm" healed
    within 30 answers 0 || fail "$where: the client's answers cannot be counted"
    healed_at=$count
}

fail_over() {
    local since=$SECONDS killed=$target
    log "  killing the node of $target, with writes in flight; $VOL goes to $other"
    inject kill "$target" "$segdir" || fail "round $round: the kill of $target is not confirmed, or had no write in flight"
    heal client "$where" "$unit" || fail "$where: the client $unit still runs after its SIGKILL"
    # A client that ended before that may have lost an answer.
    says '^none$' exit_code "$where" "$unit" || fail "round $round: the client on $where ended by itself, before its SIGKILL"
    end_tree "$client_pid"
    client_pid=""
    mark kill "$target" injected
    end_segment
    attach "$other"
    start_client "$other"
    log "  the client goes on on $other, $((SECONDS - since)) s after the kill began"
    start_fio "$other" 1
    end_fio "$other" verify
    # Last: this start deletes the dead device, which nothing may still have open.
    heal kill "$target" "$segdir" || fail "round $round: the node of $target is not confirmed to run again"
    mark kill "$target" healed
    target=$other other=$killed
}

# --- The verdict ---

# judge DIR ROUNDS A B W EXIT: what is kept shows every round, fault, kill and fio job, and the checker's verdict, which
# ended with EXIT, is a pass on just the segments of such a run. Prints the report; the last line of a good one is
# "passed: OPERATIONS FAULTS".
# shellcheck disable=SC2016 # Python
judge='import json, re, sys

where, rounds, a, b, w, code = sys.argv[1:]
rounds = int(rounds)
bad = []
BOOT = "[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
KINDS = ("lost_write", "stale_read", "resurfaced_write", "foreign_content")


def rows(name, pattern):
    try:
        with open(f"{where}/{name}", encoding="ascii") as f:
            found = [re.fullmatch(pattern, line) for line in f.read().split("\n")[:-1]]
    except (OSError, ValueError):
        found = [None]
    if None in found:
        bad.append(f"{name} cannot be read")
    return [m.groups() for m in found if m]


def number(x):
    return type(x) is int and x >= 0


def pair(r):
    return (a, b) if r % 2 else (b, a)


# The faults: (boot, from, to, what).
marks = rows("faults.log", rf"(\d+) ([a-z]+) (\S+) (injected|healed) ({BOOT}) (\d+)")
fios = rows("fio.log", r"(\d+) (\S+) (load|verify) wrote \d+ MiB, verified \d+ MiB, errors 0; .*")
faults, spans = 0, []
for r in range(1, rounds + 1):
    target, other = pair(r)
    mine = [m[1:] for m in marks if m[0] == str(r)]
    pairs = list(zip(mine[::2], mine[1::2]))
    whole = len(mine) % 2 == 0 and all(i[:2] == h[:2] and (i[2], h[2]) == ("injected", "healed") for i, h in pairs)
    kinds = [i[:2] for i, _ in pairs]
    known = [(k, other) for k in ("restart", "partition", "delay")] + [("witness", w)]
    if not (whole and len(kinds) > 1 and kinds[-1] == ("kill", target) and all(k in known for k in kinds[:-1])):
        bad.append(f"round {r}: not every fault and its kill are logged, confirmed and healed")
    faults += len(kinds) - 1 if kinds else 0
    spans += [(i[3], int(i[4]), int(h[4]), r, f"round {r}: {i[0]} on {i[1]}") for i, h in pairs]
    if [f[1:] for f in fios if f[0] == str(r)] != [(target, "load"), (other, "verify")]:
        bad.append(f"round {r}: fio is not logged as verified on both nodes")

want = [(pair(r)[0], r <= rounds) for r in range(1, rounds + 2)]
if want[-1][0] != a:
    want.append((a, False))

try:
    with open(f"{where}/verdict.json", encoding="ascii") as f:
        v = json.load(f)
    verdict, segments = v["verdict"], v["segments"]
    if v["version"] != 1 or code != {"pass": "0", "violation": "1", "undecided": "2"}[verdict]:
        raise ValueError
    if (v["violation"] is None) != (verdict != "violation") or (v["reason"] is None) != (verdict != "undecided"):
        raise ValueError
    print(f"verdict: {verdict}")
    operations = 0
    for s in segments:
        numbers = [s[k] for k in ("segment", "operations", "unanswered", "in_flight_at_kill")]
        if not all(map(number, numbers)) or type(s["killed"]) is not bool or type(s["live_target_errors"]) is not list \
                or not re.fullmatch(BOOT, s["boot_id"]):
            raise ValueError
        operations += numbers[1]
        n, errors = numbers[0], len(s["live_target_errors"])
        node = s["node"] if s["node"] in (a, b) else "another node"
        print(f"segment {n} on {node}: {numbers[1]} operations, {numbers[2]} without an answer; " +
              (f"killed with {numbers[3]} writes in flight" if s["killed"] else "not killed") + f"; {errors} errors of a live target")
        if s["killed"] and numbers[3] < 1:
            bad.append(f"segment {n}: no write was in flight at the kill")
        if errors:
            bad.append(f"segment {n}: {errors} operations failed while the target was alive")
        if numbers[1] == 0:
            bad.append(f"segment {n}: no operation")
    if verdict == "undecided":
        reason = "".join(c if " " <= c <= "~" else "?" for c in str(v["reason"]))[:300]
        bad.append(f"undecided: {reason}")
    elif [(s["segment"], s["node"], s["killed"]) for s in segments] != [(i, *x) for i, x in enumerate(want, 1)]:
        bad.append(f"the segments are not the {len(want)} of this run, each on its node, and killed or not as it was")
    if verdict == "violation":
        kind, block, ops = (v["violation"][k] for k in ("kind", "block", "operations"))
        if kind not in KINDS or not number(block):
            raise ValueError
        bad.append(f"violation: {kind} in block {block}")
        boots = {s["segment"]: s["boot_id"] for s in segments}
        for o in ops[:50]:
            start, end, result = o["invoke"], o["return"], o["result"]
            if not all(map(number, (o["segment"], o["op_id"], o["value_id"], start))) or o["kind"] not in ("read", "write") \
                    or not all(x is None or number(x) for x in (end, result)):
                raise ValueError
            # Without an answer, it was open until the kill that ended its segment.
            around = [what for boot, since, until, r, what in spans if boot == boots.get(o["segment"]) and start <= until
                      and (since <= end if end is not None else r <= o["segment"])]
            answered = "no answer" if end is None else f"answered at {end} with {result}"
            print("  segment {segment}: {kind} {op_id}, value {value_id}, invoked at {invoke}, ".format(**o) + answered + "".join(f"; during {x}" for x in around))
except (OSError, ValueError, KeyError, TypeError, AttributeError, RecursionError):
    bad.append(f"no verdict: the checker ended with {code}, and what it printed does not agree with that")
for why in bad:
    print(f"FAILED: {why}")
if bad:
    sys.exit(1)
print(f"passed: {operations} {faults}")'


check() {
    local code=0 line rc=0
    log "checking the histories of $segment segments"
    "$LOCAL_STATE_DIR/bin/flaminio-history-here" seal --run-dir "$dir" 2>"$work/seal" || {
        quote "$work/seal"
        fail "undecided: the histories cannot be sealed"
    }
    "$checker" --manifest "$dir/manifest" >"$dir/verdict.json" 2>/dev/null </dev/null || code=$?
    python3 -I -c "$judge" "$dir" "$rounds" "$VM_A" "$VM_B" "$VM_W" "$code" >>"$dir/report" || rc=$?
    cat "$dir/report" >&2 || true
    line=$(tail -n 1 "$dir/report") || line=""
    [[ $rc == 0 && $line =~ ^passed:\ ([1-9][0-9]*)\ ([1-9][0-9]*)$ ]] || fail "the check did not pass (above, and in $dir/report)"
    operations=${BASH_REMATCH[1]} faults=${BASH_REMATCH[2]}
}

# --- The run ---

(($# == 0)) || die "usage: make chaos [ROUNDS=4] [SEED=n] [VOL=vol1] [SIZE=4G]"
# 3: the terminal, during a restore.
exec 3>&2 </dev/null
refuse_arguments
refuse_unhealed
refuse_unless_ready
build

nonce=$(od -An -v -N32 -tx1 /dev/urandom | tr -d ' \n')
h=${nonce:0:16} fio=flaminio-fio-${nonce:0:16}
dir=$LOCAL_STATE_DIR/chaos/run-$h
work=$(mktemp -d)
mkdir -p "$LOCAL_STATE_DIR/chaos"
mkdir -m 0700 "$dir"
ledger_new "$dir" "$nonce"
trap interrupted HUP INT TERM PIPE
# With its status: bash 5.2 fails to read the handler of a signal that comes while it reads a $(…), and ends with 2.
trap 'restore; exit 1' EXIT
echo "$SEED" >"$dir/seed"
echo "run $h: $rounds rounds, seed $SEED, volume $VOL, SIZE=$size; the checked blocks: $blocks" >"$dir/report"
log "$rounds rounds on $VOL with the seed $SEED; the checked blocks: $blocks (kept in $dir)"

for vm in $(vms_of all); do
    for_at_most 300 vssh "$vm" "cat > ~/flaminio-history.tmp && chmod 0755 ~/flaminio-history.tmp && mv ~/flaminio-history.tmp ~/flaminio-history" \
        <"$LOCAL_STATE_DIR/bin/flaminio-history" >/dev/null 2>&1 || fail "$vm: flaminio-history cannot be copied there"
    # One that runs is left alone: a restart would cost a reconciliation.
    [[ $(ask states "$vm" flaminio-node) == active ]] || act node up "$vm" || fail "$vm: its node does not start"
    within 30 ready "$vm" || fail "$vm: its node is not ready"
done
attach "$target"
start_client "$target"

for ((round = 1; round <= rounds; round++)); do
    log "round $round of $rounds: the target is $target, the other node $other"
    wait_full
    volume_shows "$on_both" || fail "round $round: the chunks $checked of $VOL are not on $target and $other, where the faults are"
    start_fio "$target" 0
    done_here=0
    sleep 5
    while runs_here "$load_pid"; do
        client_runs
        if ((done_here == FAULTS)); then
            log "  $FAULTS faults in this round: fio goes on without more"
            break
        fi
        one_fault
        done_here=$((done_here + 1))
        sleep 5
    done
    end_fio "$target" load
    ((done_here > 0)) || fail "round $round: $too_short"
    wait_full
    client_runs
    within 30 answers "$healed_at" || fail "round $round: a stalled device: the client got no answer since the last fault was healed"
    fail_over
done
round=$rounds

if [[ $target != "$VM_A" ]]; then
    log "$VOL goes back to $VM_A"
    wait_full
    stop_client
    end_segment
    attach "$VM_A"
    start_client "$VM_A"
fi
wait_full
stop_client
end_segment
check
{ open=$(ledger_open "$dir") && [[ -z $open ]]; } || fail "the ledger shows something that is not healed"
kept_is_bounded || fail "the kept files are too large, or cannot be read"
echo "OK" >>"$dir/report" || fail "the report cannot be written"
trap '' HUP INT TERM PIPE
trap - EXIT
rm -rf "${work:?}"
log "OK: $rounds rounds, $faults faults confirmed and healed; $operations operations on 4 blocks are linearizable (seed $SEED, $dir)"
