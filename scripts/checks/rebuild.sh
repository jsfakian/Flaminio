#!/usr/bin/env bash
# Lab check for #45: the replicas of a failed node are replaced with no command. On two volumes of its own (16 GiB in
# 64 chunks, RF 2, minimum 1, on fl-a and fl-b), one attached on fl-a, the other written and then detached:
#   1. the rebuild policy is set to 5 s, on;
#   2. fl-b's data plane is stopped under verified writes: fl-b fails by itself, and within 600 s no chunk names it,
#      and both volumes are in sync on fl-a and fl-c;
#   3. fl-b's data plane starts: fl-b stays failed and deletes its copies. Admitted, it takes a new volume's replicas;
#   4. the replicas move back (fl-c drained), and fl-b is declared failed while it runs, under verified writes: as in
#      step 2. It is admitted again;
#   5. with the policy off, fl-c alone, then fl-a alone, serves every byte of both volumes.
# It refuses, with nothing changed, while any volume exists, and unless every data node is active and alive, and fl-a,
# fl-b and fl-c alone take replicas; the lab's VMs cannot run it (#83). It formats no disk. However it ends, it sets the
# policy back, starts the data planes that are stopped (with the settings of make node-up), admits the nodes that failed
# through it, undrains fl-c and deletes its volumes, and only those. It changes no policy or failure that somebody
# else made meanwhile. What it cannot undo it names, with the command. Its log is in .lab/rebuild/<run>/.
#   make rebuild-test
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, formats its disk, or changes who asks the
# metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

WAIT=5
SIZE=16G
CHUNKS=64
LIMIT=600
run=rebuild-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
v1=$run-1 v2=$run-2 v3=$run-3
logs="$LOCAL_STATE_DIR/rebuild/$run"
made=()         # this run's volumes, not yet deleted
left=()         # what could not be undone, with its command
saved_wait=""   # the policy before the run
saved_on=""
policy_touched=0
drained=0       # fl-c may be marked draining by this run
load_pid=""
dev=""          # of v1, on fl-a

admin() { metactl "$VM_A" "$VM_A" "$@"; }
node() { run_on_vm "$1" "$SCRIPTS/guest/node.sh" "${@:2}"; }

# --- The nodes and the policy ---

# From a listing of the nodes on stdin: the data nodes that are not active and alive.
not_ready() {
    jq -r '[.nodes[]? | select(.labels // {} | has("flaminio.io/witness") | not) | select(.state != "NODE_STATE_ACTIVE" or (.alive | not))
        | "\(.id) (\(.state // "no state" | ltrimstr("NODE_STATE_") | ascii_downcase), \(if .alive then "alive" else "not alive" end))"] | join(", ")'
}

all_ready() {
    local out
    out=$(admin nodes | not_ready) && [[ -z $out ]]
}

# is NODE STATE [REASON]: the node's record says so.
is() {
    [[ $(admin nodes | jq --arg n "$1" --arg s "NODE_STATE_$2" --arg r "${3:-}" \
        'any(.nodes[]?; .id == $n and .state == $s and ($r == "" or .stateReason == $r))') == true ]]
}

alive() { [[ $(admin nodes | jq --arg n "$1" 'any(.nodes[]?; .id == $n and .alive)') == true ]]; }

# "WAIT on" or "WAIT off", from a listing of the nodes on stdin.
policy_of() { jq -r '"\(.waitSeconds // 0) \(if .enabled then "on" else "off" end)"'; }

# set_policy WAIT on|off. The run sets three policies: its own, and the saved wait, on or off. It leaves any other alone.
set_policy() {
    local now
    now=$(admin nodes | policy_of) || return
    [[ $now != "$1 $2" ]] || return 0
    case $now in
        "$WAIT on" | "$saved_wait on" | "$saved_wait off") ;;
        *) warn "somebody else set the rebuild policy to '$now' meanwhile: left as it is"; return 1 ;;
    esac
    admin rebuild-policy "$1" "$2" >/dev/null
}

# --- Before anything is changed ---

refuse_unless_ready() {
    local vm rc out nodes
    [[ -f $LOCAL_STATE_DIR/$VM_C/created ]] || die "no $VM_C: make data-node-up"
    for vm in "$VM_A" "$VM_B" "$VM_C"; do
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") node "$vm" clock-check 2>&1) || rc=$?
        ((rc != 255)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: ${out##*$'\n'}"
    done
    out=$(etcd_meta /flaminio/v1/identity-mode | jq -r '.kvs[0].value | @base64d | fromjson | .mode') || out="unreadable"
    [[ $out == ACTIVE ]] || die "the store identity mode is not ACTIVE ($out): no node would be failed or rebuilt (docs/lab.md, \"Store identity\")"
    out=$(admin volumes | jq -r '[.ids[]?] | join(" ")') || die "cannot list the volumes"
    [[ -z $out ]] || die "volumes exist ($out): this check fails $VM_B, so their replicas would move too. Delete them first (make vol-delete)"
    # An older instance shows no state, and may place replicas on a failed node.
    for vm in $(vms_of cluster); do
        nodes=$(metactl "$VM_A" "$vm" nodes) || die "the metadata service on $vm does not answer: every instance must run, and be new, before the policy is on"
        [[ $(jq 'any(.nodes[]?; .state)' <<<"$nodes") == true ]] || die "the metadata service on $vm shows no node states: make meta-up"
    done
    out=$(not_ready <<<"$nodes") || die "cannot read the nodes"
    [[ -z $out ]] || die "not every data node is active and alive: $out. With a wait of $WAIT s, one that is missing would fail at once. Start it, or admit it (metactl admit-node NODE REASON)"
    out=$(jq -r '[.nodes[]? | select((.labels // {} | has("flaminio.io/witness") | not) and (.draining | not)) | .id] | sort | join(" ")' <<<"$nodes") ||
        die "cannot read the nodes"
    [[ $out == "$(printf '%s\n' "$VM_A" "$VM_B" "$VM_C" | sort | paste -sd' ' -)" ]] ||
        die "the data nodes that take replicas are '$out', not $VM_A, $VM_B and $VM_C alone: undrain these, and drain any other"
    read -r saved_wait saved_on <<<"$(policy_of <<<"$nodes")"
    [[ $saved_wait =~ ^[1-9][0-9]*$ && $saved_on =~ ^(on|off)$ ]] || die "the rebuild policy cannot be read: set it first (metactl rebuild-policy 600 off)"
    for vm in "$VM_A" "$VM_B" "$VM_C"; do
        out=$(node "$vm" maintenance) || die "$vm: its data plane does not answer (make node-up; $VM_C: make data-node-up)"
        [[ $out =~ ^ok\ limit\ [1-9] ]] || die "$vm: its data plane starts no maintenance target: $out"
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

# A load whose ssh is gone goes on, to whatever volume gets the device's name next.
# shellcheck disable=SC2317 # through try
stop_load() { vssh "$1" "sudo systemctl stop 'flaminio-write-load-*'; ! pgrep -x fio >/dev/null"; }

# Only a failure of this run's: declared by it, or by its wait.
# shellcheck disable=SC2317 # through try
admit_ours() {
    local out state reason
    out=$(admin nodes | jq -r --arg n "$1" '.nodes[]? | select(.id == $n) | "\(.state // "unreadable") \(.stateReason // "")"') || return
    read -r state reason <<<"$out"
    case $state in
        NODE_STATE_ACTIVE | NODE_STATE_MISSING) return 0 ;;
        NODE_STATE_FAILED) ;;
        *) return 1 ;;
    esac
    if [[ $reason != "$run" && $reason != "missing longer than $WAIT s" ]]; then
        warn "$1 failed otherwise than through this run ($reason): left as it is"
        return 1
    fi
    admin admit-node "$1" "$run" >/dev/null
}

# shellcheck disable=SC2317 # through wait_for
no_maintenance() {
    local vm
    for vm in "$VM_A" "$VM_B" "$VM_C"; do [[ $(node "$vm" maintenance) =~ ^ok\ limit\ [0-9]+$ ]] || return 1; done
}

# Ends the run. What is left to do is in `left`. The policy is off first, so that no node fails meanwhile. While a load
# may still write, no volume is deleted. Needs errexit off, and never in a condition: errexit would be off in its steps.
put_back() {
    local vm v rc writing=0 still=()
    left=()
    if [[ -n $load_pid ]]; then
        kill "$load_pid" 2>/dev/null
        wait "$load_pid" 2>/dev/null
        load_pid=""
    fi
    for vm in "$VM_A" "$VM_C"; do
        try "stop the run's writes and reads on $vm: scripts/lab.sh exec $vm sudo pkill -x fio" stop_load "$vm"
        rc=$?
        ((rc == 0)) || writing=1
    done
    # What is left is told by the last step, which sets the saved policy.
    ((policy_touched == 0)) || (set -e; set_policy "$saved_wait" off)
    try "start the data planes of $VM_A and $VM_B: make node-up" ensure_nodes
    try "start the data plane of $VM_C: make data-node-up" ensure_node_c
    ((drained == 0)) || try "undrain $VM_C: metactl undrain $VM_C" admin undrain "$VM_C" >/dev/null
    # Each of them: more than one may have failed.
    for vm in "$VM_A" "$VM_B" "$VM_C"; do
        try "$vm may still be failed, and then takes no replica (metactl nodes says since when and why): metactl admit-node $vm REASON" admit_ours "$vm"
    done
    try "not every data node is active and alive: metactl nodes says which; start its data plane, or admit it" \
        wait_for "every data node to be active and alive" 60 all_ready
    if ((writing == 1)); then
        for v in "${made[@]}"; do left+=("only once the run's writes and reads have ended, delete $v: VOL=$v make vol-delete"); done
    elif ((${#made[@]} > 0)); then
        # A node deletes no replica of a volume whose target it still runs. If one stays, the deletion says so.
        (wait_for "the maintenance targets to end" 120 no_maintenance)
        for v in "${made[@]}"; do
            RERUN="VOL=$v make vol-delete" try "delete $v, with its copies on every node: VOL=$v make vol-delete" delete_volume "$v"
            rc=$?
            ((rc == 0)) || still+=("$v")
        done
        made=("${still[@]}")
    fi
    ((policy_touched == 0)) ||
        try "set the rebuild policy back, unless somebody else changed it: metactl rebuild-policy $saved_wait $saved_on" set_policy "$saved_wait" "$saved_on"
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
        tell "restored: every data node is active and alive, the rebuild policy is '$saved_wait $saved_on', and the run's volumes are deleted"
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

# --- Steps ---

# on_two VOLUME NODE: every chunk is in sync on fl-a and NODE, and on no other, with no move pending.
on_two() {
    [[ $(admin get "$1" | jq --arg a "$VM_A" --arg b "$2" "([\$a, \$b] | sort) as \$want | (.volume.chunks | length) == $CHUNKS and all(.volume.chunks[];
        ($chunk_replica_nodes | sort) == \$want and ($chunk_isr_nodes | sort) == \$want and .movingToRef == null)") == true ]]
}

both_on() { on_two "$v1" "$1" && on_two "$v2" "$1"; }

unheld() { [[ $(admin get "$1" | jq '.volume.held != true') == true ]]; }

# NODE has deleted its copies of both volumes, and waits for no release.
nothing_left_on() {
    local out v
    out=$(admin releases "$1" | jq -c '. == {}') && [[ $out == true ]] || return 1
    for v in "$v1" "$v2"; do
        out=$(node "$1" copies "$v") && [[ $out == ok ]] || return 1
    done
}

received() { vssh "$1" "cat /sys/class/net/wg0/statistics/rx_bytes"; }

# load VM VOLUME SEED [VERIFY_ONLY]
load() {
    local path
    path=$(node_device "$1" "$2") || return
    write_load "$1" "$path" "$3" "$SIZE" "/tmp/$2" "${4:-0}"
}

make_volumes() {
    local v
    drained=1
    admin drain "$VM_C" 2m >/dev/null
    for v in "$v1" "$v2"; do
        made+=("$v")
        admin create "$v" "$SIZE" 2 1 256M "$VM_A" >/dev/null || die "creating $v failed"
    done
    admin undrain "$VM_C" >/dev/null
    drained=0
    VOL=$v2 cmd_vol attach a >/dev/null
    load "$VM_A" "$v2" 7409 || die "writing $v2 failed"
    VOL=$v1 cmd_vol attach a >/dev/null
    dev=$(node_device "$VM_A" "$v1")
    echo 7410 >"$logs/seed"
    wait_for "$v1 and $v2 to be in sync on $VM_A and $VM_B" 300 both_on "$VM_B"
    VOL=$v2 cmd_vol detach a
    unheld "$v2" || die "$v2 is still held after its detach"
}

# Verified writes of the whole of v1, again and again until end_load. Each pass has a seed of its own, so that an old block does
# not pass for a new one; the last is in $logs/seed.
start_load() {
    rm -f "$logs/enough"
    (
        seed=$(<"$logs/seed")
        until [[ -e $logs/enough ]]; do
            seed=$((seed + 1))
            echo "$seed" >"$logs/seed"
            write_load "$VM_A" "$dev" "$seed" "$SIZE" "/tmp/$v1" || exit 1
        done
    ) >>"$logs/load.log" 2>&1 &
    load_pid=$!
    sleep 10
    loading
}

loading() { kill -0 "$load_pid" 2>/dev/null || die "a write on $v1 failed or did not verify: $logs/load.log"; }

end_load() {
    local rc=0
    touch "$logs/enough"
    log "waiting for the load's last pass to end and verify"
    wait "$load_pid" || rc=$?
    load_pid=""
    ((rc == 0)) || die "a write on $v1 failed or did not verify (exit $rc): $logs/load.log"
}

reprotected() {
    meta_try rebuild-status "$VM_B" || return
    printf '%s\n' "$META_OUT" >"$logs/rebuild-status.json"
    [[ $(jq --arg n "$VM_B" 'any(.nodes[]?; .node == $n and .reprotected)' <<<"$META_OUT") == true ]]
}

# rebuilt WHAT REASON CMD...: CMD, under the load, makes fl-b failed for REASON; then no chunk names it any more, both
# volumes are in sync on fl-a and fl-c, and no write failed.
rebuilt() {
    local what=$1 reason=$2 start before bytes secs
    shift 2
    start_load
    # Before the failure, so that no copy is missed.
    before=$(received "$VM_C")
    "$@"
    log "waiting for $VM_B to be failed"
    start=$SECONDS
    # Every second, since the time counts from here. The state's own time is by the clock of whichever metadata instance
    # recorded it.
    until is "$VM_B" FAILED "$reason" 2>/dev/null; do
        ((SECONDS - start < 60)) || die "timed out after 60s waiting for $VM_B to be failed"
        sleep 1
    done
    start=$SECONDS
    until reprotected; do
        loading
        ((SECONDS - start < LIMIT)) || die "$VM_B is not re-protected after $LIMIT s ($logs/rebuild-status.json): ${META_ERR:-$(jq -c '.nodes' <<<"$META_OUT")}"
        sleep 2
    done
    secs=$((SECONDS - start))
    bytes=$(received "$VM_C")
    bytes=$((bytes - before))
    loading
    both_on "$VM_C" || die "$VM_B is re-protected, but the volumes are not in sync on $VM_A and $VM_C alone"
    end_load
    log "$what: from seen failed to seen re-protected in $secs s (polled every 1 and 2 s); $VM_C received $((bytes >> 20)) MiB since just before that step, the load's writes included, $(((bytes >> 20) / (secs > 0 ? secs : 1))) MiB for each of these seconds"
    echo "$what: seconds=$secs received_bytes=$bytes" >>"$logs/figures"
}

admit_b() {
    is "$VM_B" FAILED || die "$VM_B is back, and no longer failed, though nobody admitted it"
    wait_for "$VM_B to delete its copies" 60 nothing_left_on "$VM_B"
    admin admit-node "$VM_B" "$run" >/dev/null || die "admitting $VM_B failed"
    is "$VM_B" ACTIVE || die "$VM_B is not active after its admission"
}

# serves_alone VM OTHER: VM serves both volumes with every other data plane stopped. Then all run, in sync again.
serves_alone() {
    local v seed
    log "$1 alone must serve $v1 and $v2"
    cmd_node down "$2"
    cmd_node down "$VM_B"
    for v in "$v1" "$v2"; do
        seed=7409
        [[ $v == "$v2" ]] || seed=$(<"$logs/seed")
        VOL=$v cmd_vol attach "$1" >/dev/null
        load "$1" "$v" "$seed" 1 || die "$v does not verify from $1 alone"
        VOL=$v cmd_vol detach "$1"
    done
    ensure_nodes
    ensure_node_c
    wait_for "every data node to be active and alive" 60 all_ready
    for v in "$v1" "$v2"; do
        VOL=$v cmd_vol attach a >/dev/null
        VOL=$v wait_isr_full
        VOL=$v cmd_vol detach a
    done
}

(($# == 0)) || die "usage: make rebuild-test"
exec 3>&2 </dev/null
refuse_unless_ready
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "1. $v1 and $v2 on $VM_A and $VM_B (logs: $logs; the policy was '$saved_wait $saved_on')"
make_volumes
policy_touched=1
set_policy "$WAIT" on || die "the rebuild policy cannot be set"

log "2. the data plane of $VM_B stops under verified writes"
rebuilt "$VM_B stopped" "missing longer than $WAIT s" cmd_node down b

log "3. $VM_B comes back"
cmd_node up b
wait_for "$VM_B to be alive" 60 alive "$VM_B"
admit_b
made+=("$v3")
admin create "$v3" 1G 3 1 256M >/dev/null || die "creating $v3, which needs $VM_B, failed"
RERUN="VOL=$v3 make vol-delete" delete_volume "$v3"
made=("$v1" "$v2")

log "4. the replicas move back, and $VM_B is declared failed while it runs"
drained=1
admin drain "$VM_C" >/dev/null || die "draining $VM_C failed"
admin undrain "$VM_C" >/dev/null
drained=0
wait_for "$v1 and $v2 to be in sync on $VM_A and $VM_B" 300 both_on "$VM_B"
wait_for "$VM_C to delete its copies" 60 nothing_left_on "$VM_C"
rebuilt "$VM_B declared failed" "$run" admin fail-node "$VM_B" "$run"
alive "$VM_B" || die "$VM_B is not alive: it was to be failed while it runs"
admit_b

log "5. each node alone"
set_policy "$saved_wait" off || die "the rebuild policy cannot be set off, so no data plane is stopped"
VOL=$v1 cmd_vol detach a
serves_alone "$VM_C" "$VM_A"
serves_alone "$VM_A" "$VM_C"

set +e
put_back
set -e
((${#left[@]} == 0)) || die "the checks passed, but not all is as before"
trap - EXIT
log "OK: $VM_B's replicas were replaced after its stop and after its declaration, under verified writes, and $VM_A and $VM_C each serve every byte alone (figures: $logs/figures)"
