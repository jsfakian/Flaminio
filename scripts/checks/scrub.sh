#!/usr/bin/env bash
# Lab check for #46 (docs/issues/46, S11): a scrub pass finds a block that is damaged on a replica's disk, and
# nothing else. On a volume of its own (1 GiB, RF 2), attached on TARGET, with fio writing and verifying from
# 64 MiB on:
#   1. on the other replica of its chunk 0, one bit of the chunk's first block is flipped on the disk, under the
#      running node. The block is saved first (scripts/guest/scrub-check.sh);
#   2. a pass there ends complete, with that block as its one finding;
#   3. a pass on TARGET ends complete, with none;
#   4. no epoch or ISR changed, no session failed, and fio's data verifies;
#   5. the saved block is written back, and a pass there finds nothing. Nothing else repairs the block.
# It needs the lab's fixture build on every data node (LAB_TOOLS=1 make deploy, then a restart), and refuses, with
# nothing changed, without it, where the clock is not admitted (the lab's VMs, #83), while something is attached on
# TARGET, and after an earlier run that left something. However it ends after step 1, it puts the block back, if the
# node still holds it as it was; otherwise the block stays wrong until the volume is deleted. It stops, detaches,
# deletes and formats nothing, and names the command that deletes its volume. Logs: .lab/scrub/<run>/.
#   make scrub-check TARGET=a|b|c CONFIRM=yes
#   make scrub-check RESTORE=<run> CONFIRM=yes    only the restore, on every data node, after a run that was killed
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, or who asks the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

run_pattern='^scrub-[0-9]+-[0-9a-f]{8}$'
STALL=300       # a pass that reads nothing for so long is given up
run=scrub-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
target=""       # the node with the volume's target
corrupt=""      # the node of the damaged replica
dev="" load_pid=""
found=""        # the last pass that ended, as the status shows it
created=0
damaged=0       # the block may be damaged
interrupted=0

admin() { metactl "$VM_A" "$VM_A" "$@"; }
node() { run_on_vm "$1" "$SCRIPTS/guest/node.sh" "${@:2}" </dev/null; }
guest() { ENV_VARS=$(guest_env "RUN=$run") run_on_vm "$1" "$SCRIPTS/guest/scrub-check.sh" "$2" </dev/null; }

# --- Before anything is changed ---

refuse_unless_ready() {
    local vm rc out id build artifacts vms left=()
    vms=$(data_vms)
    [[ " $vms " == *" $target "* ]] || die "no $target: make data-node-up"
    for vm in $vms; do
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") node "$vm" clock-check 2>&1) || rc=$?
        ((rc != 255)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: ${out##*$'\n'}"
    done
    for out in volumes tombstones; do
        out=$(admin "$out" | jq -er 'if type == "object" then . else error("not an object") end
            | [(.ids // [])[], (.tombstones // [])[].volume] | join("\n")') || die "cannot list the volumes and tombstones"
        while IFS= read -r id; do
            [[ ! $id =~ $run_pattern ]] || left+=("the volume $id: make scrub-check RESTORE=$id CONFIRM=yes, then VOL=$id make vol-delete")
        done <<<"$out"
    done
    for vm in $vms; do
        out=$(guest "$vm" state) || die "$vm: its node does not answer: start it (make node-up VM=$vm)"
        read -r build artifacts <<<"$out"
        [[ $build != default ]] ||
            die "$vm runs a build without the lab's fixture: LAB_TOOLS=1 make deploy VM=$vm, then make node-down VM=$vm and make node-up VM=$vm"
        for id in $artifacts; do
            if [[ $id =~ $run_pattern ]]; then
                left+=("a saved block on $vm: make scrub-check RESTORE=$id CONFIRM=yes")
            else
                left+=("something unknown on $vm in /var/lib/flaminio/scrub-check: look there")
            fi
        done
        [[ $build == none || -n $artifacts ]] ||
            left+=("a lease on $vm, with nothing saved: make scrub-check RESTORE=<its run, in $LOCAL_STATE_DIR/scrub> CONFIRM=yes")
        out=$(node "$vm" scrub status) || die "$vm: no scrub status"
        [[ $(jq -r .state <<<"${out#ok }") =~ ^(idle|running)$ ]] || die "$vm runs no scrub: ${out:0:200}"
    done
    if ((${#left[@]} > 0)); then
        for out in "${left[@]}"; do warn "an earlier run left $out"; done
        die "an earlier run left something (above): this run changed nothing"
    fi
    out=$(node "$target" list) || die "$target does not list its volumes"
    [[ $out =~ ^ok\ limit\ [1-9][0-9]*$ ]] || die "$target must have nothing attached: $out"
    # The volume's replicas go to any of these: each must have the fixture, and be in sync at once.
    out=$(admin nodes | jq -r --arg vms "$vms" --arg target "$target" '[.nodes[]? | select((.labels // {} | has("flaminio.io/witness") | not) and (.draining | not))] as $n
        | if any($n[]; .id as $id | $vms | split(" ") | index($id) == null) then "a node that is no data VM takes replicas: drain it"
          elif any($n[]; .state != "NODE_STATE_ACTIVE" or (.alive | not)) then "a node is not active and alive"
          elif ($n | length) < 2 or all($n[]; .id != $target) then "\($target) and another data node must take replicas"
          else "" end') || die "cannot read the nodes"
    [[ -z $out ]] || die "$out (metactl nodes)"
}

# --- Restoring ---

# put_back NODE: what the node concluded: restored, not-restored or nothing. It fails if the node concluded nothing.
# Again if it did: one that was cut off may still have had to end.
put_back() {
    local try out
    for try in 1 2 3; do
        ((try == 1)) || sleep 10
        out=$(guest "$1" restore) || continue
        [[ ! $out =~ ^(restored|not-restored|nothing)$ ]] || { echo "$out"; return; }
    done
    return 1
}

# told NODE OUTCOME: says what it means; it fails if the block may be wrong.
told() {
    case $2 in
        restored) tell "$1: the saved block is back. Nothing else repaired it" ;;
        nothing) tell "$1: there is nothing of $run to put back here" ;;
        not-restored) tell "$1: the block was NOT put back (why: ${why:-$logs/restore.log}). It stays wrong until $run is deleted" ;;
        *) tell "$1: NOT KNOWN whether the block is back. Run: make scrub-check RESTORE=$run CONFIRM=yes" ;;
    esac
    [[ $2 == restored || $2 == nothing ]]
}

# tell MESSAGE: to restore.log during a restore, and to the terminal if that is still there.
tell() {
    warn "$*"
    { warn "$*"; } 2>&3 || true
}

# On a failure only.
restore() {
    local outcome="" why="" # what this restore says goes to restore.log
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    # Not the terminal, whose loss would make each step fail that logs something.
    exec 3>&2
    if { echo "restoring" >>"$logs/restore.log"; } 2>/dev/null; then exec >>"$logs/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    if [[ -n $load_pid ]]; then
        kill "$load_pid" 2>/dev/null
        wait "$load_pid" 2>/dev/null
        vssh "$target" "sudo systemctl stop 'flaminio-write-load-*'" || tell "fio may still write to $run on $target"
    fi
    # First: a Ctrl-C during the pass below ends this script.
    ((created == 0)) || tell "delete the check's volume in the end: VOL=$run make vol-delete"
    if ((damaged == 1)); then
        tell "putting the block back on $corrupt"
        outcome=$(put_back "$corrupt")
        told "$corrupt" "$outcome"
        if [[ $outcome == restored && $interrupted == 1 ]]; then
            tell "no pass checked it: scripts/lab.sh scrub-start $corrupt"
        elif [[ $outcome == restored ]]; then
            tell "a pass on $corrupt must now find nothing (Ctrl-C ends the wait)"
            trap - HUP INT TERM
            if (clean "$corrupt"); then tell "a pass on $corrupt found nothing"; else tell "a pass on $corrupt did not show that: $logs/restore.log"; fi
        fi
    fi
}

interrupted() {
    trap '' HUP INT TERM PIPE
    interrupted=1
    restore
    trap - EXIT
    exit 1
}

# --- Passes ---

# wait_pass NODE GENERATION PASS: until the pass has ended; it is then in `found`. Times of two answers are not
# compared: each is by the wall clock of its answer.
wait_pass() {
    local out now seen="" since=$SECONDS
    while true; do
        # An answer may fail to come: the pass goes on.
        if out=$(node "$1" scrub status); then
            out=${out#ok }
            [[ $(jq -r .generation <<<"$out") == "$2" ]] || die "$1: its node restarted during pass $3"
            found=$(jq -c --argjson n "$3" '.last | select(.pass == $n)' <<<"$out") || die "$1: no scrub status: ${out:0:200}"
            [[ -z $found ]] || return 0
            now=$(jq -c --argjson n "$3" '.running | select(.pass == $n) | [.checked_blocks, .skipped_blocks, .mismatches, .unreadable, .estimated_remaining]' <<<"$out")
            [[ -n $now ]] || die "$1: pass $3 neither runs nor is the last one"
            [[ $now == "$seen" ]] || seen=$now since=$SECONDS
        fi
        ((SECONDS - since < STALL)) || die "$1: pass $3 went no further for $STALL s"
        sleep 5
    done
}

# pass NODE: a whole pass that starts from now on, in `found`.
pass() {
    local out generation how=""
    out=$(node "$1" scrub status) || die "$1: no scrub status"
    generation=$(jq -er .generation <<<"${out#ok }") || die "$1: no scrub status: ${out:0:200}"
    while [[ $how != started ]]; do
        out=$(node "$1" scrub start) || die "$1: no pass started"
        [[ $out =~ ^ok\ (started|already-running)\ ([1-9][0-9]*)$ ]] || die "$1: no pass started: $out"
        how=${BASH_REMATCH[1]}
        [[ $how == started ]] || log "$1: pass ${BASH_REMATCH[2]} ran already, and may be past the block: another follows"
        log "$1: waiting for pass ${BASH_REMATCH[2]}, over the whole disk"
        wait_pass "$1" "$generation" "${BASH_REMATCH[2]}"
    done
    echo "$1 $found" >>"$logs/passes"
    log "$1: $(jq -r '"\(.result), \(.checked_blocks) blocks checked in \(.end - .start) s, \(.skipped_blocks) skipped, \(.mismatches) mismatches, \(.unreadable) unreadable"' <<<"$found")"
}

# clean NODE: a pass that finds nothing.
clean() {
    pass "$1"
    [[ $(jq '.result == "complete" and .mismatches == 0 and .unreadable == 0' <<<"$found") == true ]] ||
        die "$1: the pass was to end complete, with no finding: $(jq -c '.findings |= .[:3]' <<<"$found")"
}

# --- Steps ---

# load SEED OFFSET SIZE: fio writes that range of the volume, then verifies it.
load() {
    ENV_VARS=$(guest_env "DEV=$dev" "SEED=$1" "OFFSET=$2" "SIZE=$3" "LOG=/tmp/$run") run_detached "$target" "$SCRIPTS/guest/write-load.sh"
}

# Again and again until end_load, each time with other data.
start_load() {
    (
        seed=7410
        until [[ -e $logs/enough ]]; do
            seed=$((seed + 1))
            load "$seed" 64M 960M || exit 1
        done
    ) >>"$logs/load.log" 2>&1 &
    load_pid=$!
}

loading() { kill -0 "$load_pid" 2>/dev/null || die "a write on $run failed or did not verify: $logs/load.log"; }

end_load() {
    local rc=0
    touch "$logs/enough"
    log "waiting for fio to end and verify"
    wait "$load_pid" || rc=$?
    load_pid=""
    ((rc == 0)) || die "a write on $run failed or did not verify (exit $rc): $logs/load.log"
}

# The volume's epoch, target, replicas and ISRs, with the count of each ISR's changes.
record() {
    admin get "$run" | jq -ceS ".volume | {epoch, target, chunks: [.chunks[] | {isrVer, replicas: ($chunk_replica_nodes | sort), isr: ($chunk_isr_nodes | sort)}]}"
}

# Sessions of the volume that failed, in the target's log.
sessions() { node "$target" logs | awk -v what=": $run: session to " 'index($0, what) {n++} END {print n + 0}'; }

usage="usage: make scrub-check TARGET=a|b|c CONFIRM=yes, or RESTORE=<run> CONFIRM=yes"
[[ $# == 0 && (-z ${TARGET:-} || -z ${RESTORE:-}) ]] || die "$usage"
[[ -z ${RESTORE:-} || $RESTORE =~ $run_pattern ]] || die "RESTORE is no run of this check: $usage"
[[ ${TARGET:-a} =~ ^(a|b|c|"$VM_A"|"$VM_B"|"$VM_C")$ ]] || die "$usage"
[[ ${CONFIRM:-} == yes ]] || die "this damages a block on a replica's disk, of a volume of its own, and puts it back: $usage"
# 3: the terminal, during a restore.
exec 3>/dev/null </dev/null

if [[ -n ${RESTORE:-} ]]; then
    run=$RESTORE logs="$LOCAL_STATE_DIR/scrub/$RESTORE" rc=0 why=above
    mkdir -p "$logs"
    vms=$(data_vms)
    for vm in $vms; do
        outcome=$(put_back "$vm") || outcome=""
        told "$vm" "$outcome" || rc=1
        [[ $outcome != restored ]] || (clean "$vm") || rc=1
    done
    log "delete the check's volume, if it is still there: VOL=$run make vol-delete"
    exit "$rc"
fi

target=$(vms_of "${TARGET:-a}")
refuse_unless_ready
logs="$LOCAL_STATE_DIR/scrub/$run"
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "$run: 1 GiB, RF 2, attached on $target (logs: $logs)"
created=1
admin create "$run" 1G 2 1 256M "$target" >/dev/null || die "creating $run failed"
VOL=$run cmd_vol attach "$target" >/dev/null
dev=$(node_device "$target" "$run")
load 7409 0 1M >>"$logs/load.log" 2>&1 || die "writing the first MiB of $run failed: $logs/load.log"
VOL=$run wait_isr_full 300
before=$(record) || die "cannot read $run"
nodes=$(jq -r '.chunks[0].replicas | join(" ")' <<<"$before")
read -r one two more <<<"$nodes"
case $target in "$one") corrupt=$two ;; "$two") corrupt=$one ;; esac
[[ -n $corrupt && -z $more && " $(data_vms) " == *" $corrupt "* && $(jq 'all(.chunks[]; .isr == .replicas)' <<<"$before") == true ]] ||
    die "chunk 0 of $run must be in sync on $target and one other data VM: $before"
failed=$(sessions) || die "cannot read $target's log"
start_load

log "1. a bit of $run's first block is flipped on $corrupt's disk"
# Before it is: the answer may be lost.
damaged=1
out=$(guest "$corrupt" corrupt 2>"$logs/corrupt.log") || {
    cat "$logs/corrupt.log" >&2
    die "the block was not damaged as it was to be"
}
[[ $out =~ ^corrupted\ [0-9a-f-]+\ [0-9a-f-]{36}\ ([0-9a-f-]{36})\ ([0-9]+)$ ]] || die "unexpected answer from $corrupt: $out"
volume=${BASH_REMATCH[1]}
log "chunk 0, block 0 of $run ($volume), at offset ${BASH_REMATCH[2]} of $corrupt's data disk"

log "2. a pass on $corrupt finds that block"
pass "$corrupt"
[[ $(jq --arg v "$volume" '.result == "complete" and .mismatches == 1 and .unreadable == 0
    and (.findings | map({volume, chunk, block, kind})) == [{volume: $v, chunk: 0, block: 0, kind: "mismatch"}]' <<<"$found") == true ]] ||
    die "$corrupt: the pass was to find that block, and nothing else: $(jq -c '.findings |= .[:3]' <<<"$found")"
loading

log "3. a pass on $target finds nothing"
clean "$target"
loading

log "4. the volume is as before"
end_load
after=$(record) || die "cannot read $run"
[[ $after == "$before" ]] || die "$run changed: $before, now $after"
out=$(sessions) || die "cannot read $target's log"
[[ $out == "$failed" ]] || die "a session of $run failed: $target's log"

log "5. the saved block goes back"
outcome=$(put_back "$corrupt") || outcome=""
[[ -z $outcome ]] || damaged=0
why=above
told "$corrupt" "$outcome" || die "the block may still be wrong on $corrupt"
[[ $outcome == restored ]] || die "$corrupt had nothing to put back"
clean "$corrupt"

trap - EXIT
log "OK: a pass on $corrupt found the damaged block, and nothing else did; nothing repaired it: the check put it back
    delete the check's volume: VOL=$run make vol-delete"
