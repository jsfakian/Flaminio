#!/usr/bin/env bash
# Lab check for #13: a node deletes the copies that a move or a deletion leaves on it. On a volume of its
# own (1 GiB in 4 chunks, RF 1, on fl-b), attached on fl-a and written there:
#   1. every chunk moves to fl-c. Then fl-b holds no copy of it (node.sh copies), no record names one to
#      delete, and the data verifies from fl-c;
#   2. every chunk moves back, and the data verifies from fl-b;
#   3. fl-b's data plane is stopped and the volume deleted: the deletion stays pending for fl-b, and the
#      name cannot be used. fl-b's data plane starts: it deletes its copies, and the deletion ends;
#   4. a volume created with the same name reads zeros.
# It refuses, with nothing changed, while any volume exists, and unless fl-a, fl-b and fl-c run the data
# plane, none draining; the lab's VMs cannot run it (#83). It formats no disk. However it ends, it starts
# fl-b's data plane if it is stopped (with the settings of make node-up) and deletes its volume, and only
# that; the deletion also starts the data plane of fl-a or fl-c if it has stopped by then. What it cannot undo it names, with the command. Its log is in .lab/releases/<run>/.
#   scripts/checks/releases.sh
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, formats its disk, or changes who asks the
# metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

client=$VM_A holder=$VM_B other=$VM_C
CHUNKS=4
BYTES=1073741824
run=releases-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
unit=flaminio-$run # of the writes and reads on fl-a
seed=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
logs="$LOCAL_STATE_DIR/releases/$run"
export VOL=$run
ours=""   # the volume, from its create on, until it is deleted
left=()   # what could not be undone, with its command
dev=""

admin() { metactl "$VM_A" "$VM_A" "$@"; }
node() { run_on_vm "$1" "$SCRIPTS/guest/node.sh" "${@:2}"; }

# --- Before anything is changed ---

refuse_unless_ready() {
    local vm rc out
    [[ -f $LOCAL_STATE_DIR/$other/created ]] || die "no $other: make data-node-up"
    for vm in "$client" "$holder" "$other"; do
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") node "$vm" clock-check 2>&1) || rc=$?
        ((rc != 255)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: ${out##*$'\n'}"
    done
    out=$(etcd_meta /flaminio/v1/identity-mode | jq -r '.kvs[0].value | @base64d | fromjson | .mode') || out="unreadable"
    [[ $out == ACTIVE ]] || die "the store identity mode is not ACTIVE ($out): no node would delete copies (docs/lab.md, \"Store identity\")"
    out=$(admin volumes | jq -r '[.ids[]?] | join(" ")') || die "cannot list the volumes"
    [[ -z $out ]] || die "volumes exist ($out): this check stops the data plane of $holder. Delete them first (make vol-delete)"
    out=$(admin nodes | jq -r '[.nodes[]? | select(.alive and (.draining | not)) | .id | select(IN($ARGS.positional[]))] | sort | join(" ")' \
        --args "$client" "$holder" "$other") || die "cannot read the nodes"
    [[ $out == "$(printf '%s\n' "$client" "$holder" "$other" | sort | paste -sd' ' -)" ]] ||
        die "of $client, $holder and $other only '$out' are alive and not draining: start the others (make node-up, make data-node-up), or undrain them"
    for vm in "$holder" "$other"; do
        out=$(copies_on "$vm") || die "$vm: its data plane does not list its copies (make deploy, then make node-up, and make data-node-up)"
        [[ $out == 0 ]] || die "$vm has copies of $VOL already"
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

# A write whose ssh is gone would go on, to whatever volume gets the device's name next. Only the unit's
# state tells that none does: the stop also fails for a unit that is not there, whose state is inactive.
# shellcheck disable=SC2317 # through try
stop_io() {
    local state
    state=$(vssh "$client" "sudo systemctl stop $unit.service 2>/dev/null; systemctl show -p ActiveState --value $unit.service")
    [[ $state == inactive || $state == failed ]]
}

# A node that runs is left alone.
# shellcheck disable=SC2317 # through try
start_holder() {
    local rc=0
    vssh "$holder" "systemctl is-active --quiet flaminio-node" || rc=$?
    ((rc != 255)) || lost "$holder"
    ((rc == 0)) || cmd_node up "$holder"
}

# With lab.sh's own deletion, on the VMs alone.
# shellcheck disable=SC2317 # through try; phys_members from delete_volume
delete_ours() {
    phys_members() { :; }
    RERUN="VOL=$ours make vol-delete" delete_volume "$ours"
}

# Ends the run: fl-b's data plane runs, and the volume is deleted with its copies. What is left to do is in
# `left`. While the run may still write on fl-a, the volume stays attached there, and is not deleted. Needs
# errexit off, and never in a condition: errexit would be off in its steps.
put_back() {
    local rc
    left=()
    try "start the data plane of $holder: scripts/lab.sh node up $holder" start_holder
    try "stop the run's reads and writes on $client: scripts/lab.sh exec $client sudo systemctl stop $unit" stop_io
    rc=$?
    if ((rc != 0)); then
        left+=("only once its reads and writes have ended, delete $ours: VOL=$ours make vol-delete")
        return
    fi
    try "delete $ours, with its copies on every node: VOL=$ours make vol-delete" delete_ours
    ((${#left[@]} > 0)) || ours=""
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
    [[ -n $ours ]] || return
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
        tell "restored: the data plane of $holder runs, and the run's volume is deleted"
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

# How many chunks of the volume NODE has a copy of.
copies_on() {
    local out words
    out=$(node "$1" copies "$VOL") || return
    read -r -a words <<<"$out"
    [[ ${words[0]} == ok ]] && echo $((${#words[@]} - 1))
}

# only_on NODE OTHER: every chunk is on NODE alone, by the record and by the nodes' own lists, and no copy
# waits for its deletion. Not by jq's status: for an empty answer, some versions give 0.
only_on() {
    [[ $(admin get "$VOL" | jq --arg n "$1" "(.volume.chunks | length) == $CHUNKS and all(.volume.chunks[];
        ($chunk_replica_nodes) == [\$n] and .movingToRef == null and ((.releasedRefs // []) == []))") == true ]] &&
        [[ $(copies_on "$1") == "$CHUNKS" && $(copies_on "$2") == 0 ]]
}

make_volume() {
    # Its name is this run's alone: a create whose answer is lost made it, or nothing did.
    ours=$VOL
    admin create "$VOL" "$BYTES" 1 1 256M "$holder" >/dev/null || die "creating $VOL failed"
    [[ $(admin get "$VOL" | jq --arg n "$holder" "(.volume.chunks | length) == $CHUNKS and all(.volume.chunks[]; ($chunk_replica_nodes) == [\$n])") == true ]] ||
        die "$VOL is not $CHUNKS chunks on $holder alone"
}

attach_it() {
    cmd_vol attach "$client" >/dev/null
    dev=$(node_device "$client" "$VOL")
}

# data write|verify|zeros: writes the whole volume with a key stream of `seed`, no two blocks of which are
# equal; reads it all and compares it with that, or with zeros. As the unit that stop_io stops.
data() {
    local want="head -c $BYTES /dev/zero" cmd
    [[ $1 == zeros ]] || want+=" | openssl enc -aes-256-ctr -K $seed -iv $(printf '%032d' 0)"
    if [[ $1 == write ]]; then
        cmd="$want | dd of=$dev bs=1M iflag=fullblock oflag=direct conv=notrunc,nocreat,fsync status=none"
    else
        cmd="cmp <(dd if=$dev bs=1M count=$((BYTES >> 20)) iflag=direct status=none) <($want) >&2"
    fi
    vssh "$client" "sudo systemd-run --quiet --pipe --wait --collect --unit=$unit --property=TimeoutStopSec=10 bash -c $(printf %q "set -euo pipefail; $cmd")"
}

# move_all FROM TO: every chunk, and FROM's copies are gone. FROM's data plane looks for them every 30 s.
move_all() {
    local c out
    for ((c = 0; c < CHUNKS; c++)); do
        out=$(admin move "$VOL" "$c" "$1" "$2") || die "moving chunk $c from $1 to $2 failed"
        [[ $(jq '.applied == true' <<<"$out") == true ]] || die "the move of chunk $c from $1 to $2 was refused"
    done
    wait_for "$VOL to be on $2 alone, and $1 to have deleted its copies" 300 only_on "$2" "$1"
}

pending() {
    meta_try tombstones && pending_for "$VOL"
}

gone() {
    local out
    out=$(pending) && [[ -z $out ]]
}

holder_alive() { admin nodes | jq -e --arg n "$holder" 'any(.nodes[]?; .id == $n and .alive)'; }

(($# == 0)) || die "usage: scripts/checks/releases.sh"
exec 3>&2 </dev/null
refuse_unless_ready
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "$VOL on $holder, attached on $client (logs: $logs)"
make_volume
attach_it
data write || die "writing $VOL failed"
only_on "$holder" "$other" || die "$holder does not list the $CHUNKS copies of $VOL, so an empty list would show nothing"

move_all "$holder" "$other"
data verify || die "$VOL does not verify from $other"
log "moved to $other: $holder has deleted its copies, and no release is left"
move_all "$other" "$holder"
data verify || die "$VOL does not verify from $holder after the moves back"
log "moved back to $holder: $other has deleted its copies, and no release is left"

cmd_vol detach "$client"
out=$(admin volumes | jq -r '[.ids[]?] | join(" ")') || die "cannot list the volumes"
[[ $out == "$VOL" ]] || die "other volumes exist by now ($out): the data plane of $holder is not stopped"
cmd_node down "$holder"
admin delete "$VOL" >/dev/null || die "deleting $VOL failed"
# Longer than two sweeps of the nodes that run.
for _ in 1 2 3; do
    out=$(pending) || die "cannot list the pending deletions"
    [[ $out == "$holder" ]] || die "$VOL is pending for '$out', not for $holder, whose data plane is stopped"
    rc=0
    meta_try create "$VOL" "$BYTES" 1 1 256M "$holder" || rc=$?
    ((rc != 0)) || die "$VOL could be created while $holder still has its old copies"
    [[ $META_ERR == *"code = AlreadyExists"*"deletion tombstone"* ]] || die "creating $VOL again failed otherwise than for its deletion: $META_ERR"
    sleep 5
done
log "$VOL is deleted, pending for $holder alone, and its name cannot be used"
cmd_node up "$holder"
wait_for "$holder to delete its copies of $VOL" 60 gone
[[ $(copies_on "$holder") == 0 ]] || die "$holder confirmed the deletion of $VOL, but still has copies"
wait_for "$holder to be alive" 60 holder_alive

make_volume
attach_it
data zeros || die "$VOL, created again, does not read zeros"

set +e
put_back
set -e
((${#left[@]} == 0)) || die "the checks passed, but $VOL is not gone"
trap - EXIT
log "OK: moves and a deletion left no copy, and a volume created again with the name reads zeros"
