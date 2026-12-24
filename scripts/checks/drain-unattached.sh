#!/usr/bin/env bash
# Lab check for #17: a drain moves volumes that no client holds, through a maintenance target.
#   1. fl-b is drained into fl-c while it holds a volume written with verified data then detached,
#      and one never attached. Then, with fl-a and fl-b stopped, fl-c serves both from its copies
#      alone: the written data verifies, and the other volume takes writes.
#   2. The same with two new volumes, both written, and the data plane of the maintenance node killed
#      in the middle of the moves, and started again a minute later.
#   3. With the CSI driver installed: a pod started on the node that runs its volume's maintenance
#      target mounts it and verifies its data. Without the driver it says that this was skipped; a
#      cluster that does not answer stops the check before it changes anything.
#   4. make drain-test, on a volume of this check.
# It needs fl-c (make data-node-up) and nodes that can attach a volume, and refuses, with nothing
# changed, while any volume exists, a node of its three is draining, or another data node could take a
# replica. It formats no disk. However it ends, it undrains fl-b and fl-c, starts the nodes it
# stopped, and deletes the volumes it made, and only those.
#   SIZE=4G scripts/checks/drain-unattached.sh
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, formats its disk, or changes who asks
# the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE
export FORMAT=0
SIZE=${SIZE:-4G}
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

run=du17-$(date +%s)
logs="$LOCAL_STATE_DIR/drain-unattached/$run"
made=()      # this run's volumes, not yet deleted
drain_pid="" # the drain in the background: its ssh, its unit on fl-a until it has succeeded, its progress
drain_unit=""
drain_log=""
drain_limit="" # for a drain that moves this check's volumes
pod=0          # whether this run made the namespace flaminio-test
pod_volume=""  # that pod's volume, until it is gone
declare -A written=() # the volumes with known data, and its size

admin() { metactl "$VM_A" "$VM_A" "$@"; }
maintenance_on() { run_on_vm "$1" "$SCRIPTS/guest/node.sh" maintenance; }

# --- Before anything is changed ---

refuse_unless_free() {
    local out nodes
    out=$(admin volumes | jq -r '[.ids[]?] | join(" ")') || die "cannot list the volumes"
    [[ -z $out ]] || die "volumes exist ($out): the drains would move their replicas too. Delete them first (make vol-delete)"
    nodes=$(admin nodes) || die "cannot list the nodes"
    out=$(jq -r '[.nodes[]? | select(.draining and (.id | IN($ARGS.positional[]))) | .id] | join(" ")' \
        --args "$VM_A" "$VM_B" "$VM_C" <<<"$nodes") || die "cannot read the nodes"
    [[ -z $out ]] || die "draining already: $out. Undrain first"
    out=$(jq -r '[.nodes[]? | select(.alive and (.draining | not) and (.labels // {} | has("flaminio.io/witness") | not)
        and (.id | IN($ARGS.positional[]) | not)) | .id] | join(" ")' --args "$VM_A" "$VM_B" "$VM_C" <<<"$nodes") ||
        die "cannot read the nodes"
    [[ -z $out ]] || die "other data nodes would take replicas: $out. This check uses $VM_A, $VM_B and $VM_C alone"
}

# In STDOUT what kubectl finds, nothing if there is none; any other failure stops the check.
found() {
    kubectl_lab get "$@" --ignore-not-found -o name || die "cannot ask Kubernetes for $1: nothing changed"
}

# --- Restoring ---

no_maintenance() {
    local vm
    for vm in "$VM_A" "$VM_B" "$VM_C"; do [[ $(maintenance_on "$vm") =~ ^ok\ limit\ [0-9]+$ ]] || return 1; done
}

absent() { ! meta_try get "$1" && [[ $META_ERR == *"code = NotFound"* ]]; }

# fl-c has deleted what it released of VOL, or VOL was never made.
released() { no_releases_on_c || absent "$VOL"; }

# VOLUME is deleted, and so are its replicas everywhere.
gone() {
    absent "$1" && meta_try tombstones &&
        jq -e --arg v "$1" 'all(.tombstones[]?; .volume != $v)' <<<"$META_OUT" >/dev/null
}

# This run's volumes back on fl-a and fl-b: a deletion with replicas on fl-c waits for an operator
# (vol-confirm).
move_back() {
    admin undrain "$VM_B" >/dev/null
    admin drain "$VM_C" "$drain_limit" >/dev/null
    admin undrain "$VM_C" >/dev/null
}

delete_made() {
    local v
    # A node deletes no replica of a volume whose target it still runs.
    wait_for "the maintenance targets to end" 120 no_maintenance
    for v in "${made[@]}"; do
        VOL=$v wait_for "$VM_C to delete its released copies of $v" 120 released
        delete_volume "$v"
        made=("${made[@]:1}")
    done
}

# The pod's volume, in pod_volume, once it is provisioned.
find_pod_volume() {
    local v
    v=$(kubectl_lab get pvc -n flaminio-test data-data-0 -o jsonpath='{.spec.volumeName}') && valid_id "$v" && pod_volume=$v
}

# The pod is Ready, and not one that is ending.
pod_ready() {
    kubectl_lab get pod -n flaminio-test data-0 -o json |
        jq -e '.metadata.deletionTimestamp == null and any(.status.conditions[]?; .type == "Ready" and .status == "True")'
}

# start_pod NODE...: the test pod runs, on one of these. Scaled up in the same change, so that no pod
# starts from the template before it.
start_pod() {
    local patch
    patch=$(jq -cn '{spec: {replicas: 1, template: {spec: {affinity: {nodeAffinity: {
        requiredDuringSchedulingIgnoredDuringExecution: {nodeSelectorTerms: [$ARGS.positional[] |
            {matchFields: [{key: "metadata.name", operator: "In", values: [.]}]}]}}}}}}}' --args "$@")
    kubectl_lab patch statefulset -n flaminio-test data --type=merge -p "$patch" >/dev/null
}

# The pod holds its volume. If it is not Ready it is started afresh, wherever it can run: a StatefulSet
# does not replace such a pod for a new template alone.
hold_pod_volume() {
    local rc=0
    pod_ready >/dev/null 2>&1 || rc=$?
    ((rc != 0)) || return 0
    start_pod "$VM_A" "$VM_B"
    kubectl_lab delete pod -n flaminio-test data-0 --ignore-not-found --wait=false >/dev/null
    wait_for "the pod to hold $pod_volume" 300 pod_ready
}

delete_namespace() { kubectl_lab delete namespace flaminio-test --ignore-not-found --wait=true --timeout=180s >/dev/null; }

# Ends the drain in the background, here and on fl-a. Only a job of this shell is killed: the number
# of one that has ended may be another process's by now.
stop_drain() {
    local p
    for p in $(jobs -rp); do [[ $p != "$drain_pid" ]] || kill "$p"; done
    [[ -z $drain_pid ]] || wait "$drain_pid" 2>/dev/null
    drain_pid=""
    [[ -z $drain_unit ]] ||
        vssh "$VM_A" "sudo systemctl stop $drain_unit.service 2>/dev/null; ! systemctl is-active --quiet $drain_unit.service"
}

# tell MESSAGE: to restore.log, and to the terminal if that is still there. A step may call it: no failed
# write ends it.
tell() {
    warn "$*" || true
    { warn "$*"; } 2>&3 || true
}

# try WARNING CMD...: CMD in a shell of its own, so that its failure stops nothing else, and WARNING
# then. Read its status after it: in a condition, bash would ignore errexit in CMD.
try() {
    local what=$1 rc
    shift
    (set -e; "$@")
    rc=$?
    ((rc == 0)) || tell "$what"
    return "$rc"
}

# On a failure only. The moves back run while a client holds each volume: maintenance targets, which
# this check is about, may be what failed. For the volumes in made that is an attach on fl-a. For the
# pod's it is the pod: the service refuses vol attach, which is for raw volumes, on its filesystem.
# Whatever fails, each deletion is still tried.
restore() {
    local v vm rc attach=() left=()
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    # Not the terminal, whose loss would make each step fail that logs something.
    # Nor a log that cannot be written, on a full disk.
    if { echo "restoring" >>"$logs/restore.log"; } 2>/dev/null; then exec >>"$logs/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    tell "restoring after a failure: this may take some minutes (its steps: $logs/restore.log)"
    stop_drain
    rc=$?
    ((rc == 0)) || tell "a drain of $VM_B may still run on $VM_A, for at most $drain_limit: sudo systemctl stop $drain_unit"
    try "start the nodes of $VM_A and $VM_B by hand (make node-up)" ensure_nodes
    try "start $VM_C's node by hand" ensure_node_c
    try "not every node is alive" wait_for "the three nodes to be alive" 60 all_alive
    if ((pod == 1)); then # at 2, its replicas have moved back already
        [[ -n $pod_volume ]] || find_pod_volume 2>/dev/null
        if [[ -n $pod_volume ]]; then
            try "the pod does not hold $pod_volume: its replicas may stay on $VM_C" hold_pod_volume
            rc=$?
            # Then only a maintenance target can move it, if they still work. No other volume is left
            # to move: the steps before the pod's deleted theirs.
            ((rc == 0)) || drain_limit=2m
        fi
    fi
    for v in "${made[@]}"; do absent "$v" || attach+=("$v"); done
    for v in "${attach[@]}"; do
        (VOL=$v cmd_vol detach c) >/dev/null 2>&1
        VOL=$v try "$v is not attached on $VM_A: its replicas may stay on $VM_C" cmd_vol attach a >/dev/null
    done
    try "not every replica moved off $VM_C" move_back
    [[ -z $pod_volume ]] ||
        VOL=$pod_volume try "$VM_C still has released copies of $pod_volume" wait_for "$VM_C to delete its released copies of $pod_volume" 120 released
    for v in "${attach[@]}"; do
        VOL=$v try "$VM_C still has released copies of $v" wait_for "$VM_C to delete its released copies of $v" 120 released
        (VOL=$v cmd_vol detach a) >/dev/null 2>&1
    done
    ((pod == 0)) || try "delete the namespace flaminio-test by hand" delete_namespace
    if [[ -n $pod_volume ]]; then
        try "the pod's volume $pod_volume is not gone. Once it is deleted (kubectl get pv), and if only $VM_C is pending for it: scripts/lab.sh vol-confirm $pod_volume $VM_C" \
            wait_for "the pod's volume $pod_volume to be deleted" 180 gone "$pod_volume"
    elif ((pod == 1)); then
        tell "the pod's volume, if it had one, is not known. Volumes now: $(admin volumes | jq -r '[.ids[]?] | join(" ")')"
    fi
    if ((${#made[@]} > 0)); then
        try "a maintenance target still runs" wait_for "the maintenance targets to end" 120 no_maintenance
    fi
    for v in "${made[@]}"; do
        RERUN="VOL=$v make vol-delete" try "$v is not deleted. If only $VM_C is pending for it (metactl tombstones): scripts/lab.sh vol-confirm $v $VM_C" delete_volume "$v"
        rc=$?
        ((rc == 0)) || left+=("$v")
    done
    for vm in "$VM_B" "$VM_C"; do try "undrain $vm by hand" admin undrain "$vm" >/dev/null; done
    ((${#left[@]} == 0)) || tell "delete by hand: ${left[*]} (VOL=<volume> make vol-delete)"
}

# A signal that comes just as the check fails, before `restore` ignores it, would otherwise end the
# restore with an `exit`. No test hits that moment.
interrupted() {
    trap '' HUP INT TERM PIPE
    restore
    trap - EXIT
    exit 1
}

# --- Steps ---

# make_volume VOLUME SIZE: RF 2, on fl-a and fl-b alone, while fl-c is marked draining.
make_volume() {
    valid_id "$1" || die "'$1' is not a volume id"
    made+=("$1")
    admin create "$1" "$2" 2 1 256M "$VM_A" >/dev/null
    admin get "$1" | jq -e --arg a "$VM_A" --arg b "$VM_B" \
        "all(.volume.chunks[]; ($chunk_replica_nodes | sort) == ([\$a, \$b] | sort))" >/dev/null ||
        die "$1 is not on $VM_A and $VM_B alone"
}

unheld() { admin get "$1" | jq -e '.volume.held | not' >/dev/null; }

# load VM VOLUME SIZE, where it is attached: verifies the known data of a volume that has some, else
# writes it and verifies that.
load() {
    local dev verify=0
    [[ -z ${written[$2]:-} ]] || verify=1
    dev=$(node_device "$1" "$2") || return
    write_load "$1" "$dev" 7410 "$3" "/tmp/drain-unattached-$2" "$verify" || return
    written[$2]=$3
}

# pair WRITTEN SECOND [written]: two volumes that no client holds: one with SIZE of known data, and
# one of 1G, never attached, or with known data too.
pair() {
    local v
    admin drain "$VM_C" 2m >/dev/null
    make_volume "$1" "$SIZE"
    make_volume "$2" 1G
    admin undrain "$VM_C" >/dev/null
    for v in "$1" ${3:+"$2"}; do
        VOL=$v cmd_vol attach a >/dev/null
        if [[ $v == "$1" ]]; then load "$VM_A" "$v" "$SIZE"; else load "$VM_A" "$v" 1G; fi || die "the load on $v failed"
        VOL=$v wait_isr_full
        VOL=$v cmd_vol detach a
    done
    unheld "$1" || die "$1 is still held after vol detach"
    unheld "$2" || die "$2 is held, though no client has it"
}

start_drain() { # NAME
    drain_log="$logs/$1.log"
    drain_unit="flaminio-$run-$1"
    log "draining $VM_B: $drain_log"
    # As metactl does it, but as a unit on fl-a, which can be stopped by its name when ssh is gone, and
    # with the job being ssh itself, so that killing it leaves no child.
    (
        # shellcheck disable=SC2317 # vssh calls it
        ssh() { exec ssh "$@"; }
        p=/etc/flaminio/pki
        vssh "$VM_A" "sudo systemd-run --quiet --pipe --wait --collect --unit=$drain_unit /usr/local/bin/flaminio-meta \
            --server $(vmvar "$VM_A" WG):$META_PORT --cert $p/admin.crt --key $p/admin.key --ca $p/ca.crt drain $VM_B $drain_limit"
    ) >/dev/null 2>"$drain_log" &
    drain_pid=$!
}

# drain_until WHAT CMD...: waits for CMD while the drain runs.
drain_until() {
    local what=$1 start=$SECONDS
    shift
    until "$@"; do
        kill -0 "$drain_pid" 2>/dev/null || die "the drain ended before $what: $(tail -1 "$drain_log")"
        ((SECONDS - start < 120)) || die "waited 120 s, before $what: $(tail -1 "$drain_log")"
        sleep 1
    done
}

end_drain() { # VOLUME...: none of them may name fl-b
    local rc=0 v
    wait "$drain_pid" || rc=$?
    drain_pid=""
    ((rc == 0)) || die "draining $VM_B failed (exit $rc): $(tail -1 "$drain_log")"
    drain_unit=""
    for v; do
        admin get "$v" | jq -e --arg n "$VM_B" \
            '[.volume.chunks[] | .replicaRefs[]?, .movingFromRef, .movingToRef | .node? // empty] | index($n) == null' >/dev/null ||
            die "a chunk of $v still names $VM_B after its drain"
    done
}

# says VOLUME STATE: the drain's progress had this line for VOLUME.
says() { grep -qF -- "; $1: $2" "$drain_log"; }

all_moving() {
    [[ $(tail -1 "$drain_log") =~ :\ ([1-9][0-9]*)\ chunk\ replicas\ left,\ ([0-9]+)\ moving ]] &&
        ((BASH_REMATCH[1] == BASH_REMATCH[2]))
}

# maintainer VOLUME: the node that runs VOLUME's maintenance target, in busy, and its epoch.
maintainer() {
    local vm
    for vm in "$VM_A" "$VM_C"; do
        [[ "$(maintenance_on "$vm") " =~ \ "$1"\ running\ ([0-9]+)\  ]] || continue
        busy=$vm epoch=${BASH_REMATCH[1]}
        return 0
    done
    return 1
}

# verify VOLUME...: fl-c alone serves each, with fl-a and fl-b stopped: fl-a had every replica before
# the drain, and would answer for a wrong copy on fl-c. A volume with known data verifies it. One
# never attached had nothing to copy: its write here shows only that its moved replicas are usable, so
# that they take writes and give them back.
verify() {
    local v
    for v; do
        # A crash may have left fl-c out of an ISR, and then it cannot serve alone.
        [[ $(VOL=$v vol_degraded) != 0 ]] || continue
        VOL=$v cmd_vol attach a >/dev/null
        VOL=$v wait_isr_full
        VOL=$v cmd_vol detach a
    done
    log "stopping $VM_B and $VM_A: $VM_C alone must serve $*"
    cmd_node down b
    cmd_node down a
    for v; do
        VOL=$v cmd_vol attach c >/dev/null
        load "$VM_C" "$v" "${written[$v]:-1G}" || die "$v does not verify from the copies of $VM_C alone"
        VOL=$v cmd_vol detach c
    done
    ensure_nodes
    wait_for "the three nodes to be alive" 60 all_alive
    for v; do
        VOL=$v cmd_vol attach a >/dev/null
        VOL=$v wait_isr_full
        VOL=$v cmd_vol detach a
    done
}

drain_pair() {
    local v1=$run-1 v2=$run-2 v
    pair "$v1" "$v2"
    start_drain drain-1
    end_drain "$v1" "$v2"
    for v in "$v1" "$v2"; do says "$v" "maintenance on " || die "the drain reported no maintenance of $v ($drain_log)"; done
    verify "$v1" "$v2"
    move_back
    delete_made
    log "a written and a never attached volume moved off $VM_B without a client, and $VM_C alone serves them"
}

drain_through_crash() {
    local v1=$run-3 v2=$run-4 busy="" epoch=0 now
    pair "$v1" "$v2" written
    start_drain drain-2
    drain_until "every replica on $VM_B had its move requested" all_moving
    drain_until "a maintenance target of $v1 ran" maintainer "$v1"
    log "killing the data plane of $busy, which moves $v1 at epoch $epoch; it starts again in 60 s"
    run_on_vm "$busy" "$SCRIPTS/guest/chaos.sh" kill-node
    sleep 60
    ensure_nodes
    ensure_node_c
    end_drain "$v1" "$v2"
    # Whichever node went on, it did so under a new epoch.
    now=$(admin get "$v1" | jq -r '.volume.epoch')
    [[ $now =~ ^[0-9]+$ ]] || die "cannot read $v1's epoch"
    ((now > epoch)) || die "$busy was killed after the last move of $v1, so nothing was shown: increase SIZE"
    log "asked for $v1: $(grep -oE "; $v1: maintenance on [^;,]+" "$drain_log" | sed 's/.* on //' | uniq | tr '\n' ' ')"
    verify "$v1" "$v2"
    move_back
    delete_made
    log "the drain completed through the crash of $busy, and both volumes verify from $VM_C alone"
}

pod_under_maintenance() {
    local v busy="" epoch
    # It fails if someone made the namespace since the check began, which is then left alone.
    kubectl_lab create namespace flaminio-test >/dev/null ||
        die "cannot create the namespace flaminio-test, so this run leaves it alone (if the connection was lost, look for an empty one)"
    pod=1
    admin drain "$VM_C" 2m >/dev/null
    csi_test_manifest "$VM_A" "$VM_B" | kubectl_apply >/dev/null
    wait_for "the pod's volume" 300 find_pod_volume
    v=$pod_volume
    log "the pod's volume is $v"
    wait_for "the pod to be Ready" 300 pod_ready
    [[ $(data_pod_says) == "created on "* ]] || die "unexpected first start of the pod: $(data_pod_says)"
    # More to move than the pod checks, so that it starts before the moves end.
    kubectl_lab exec -n flaminio-test data-0 -- sh -c 'head -c 3221225472 /dev/urandom >/data/fill && sync'
    admin undrain "$VM_C" >/dev/null
    kubectl_lab scale statefulset -n flaminio-test data --replicas=0 >/dev/null
    wait_for "the unpublish to unhold $v" 180 unheld "$v"
    start_drain drain-pod
    # Its progress says "maintenance on" once a target is asked for: the node's socket, once it runs.
    drain_until "a maintenance target of $v ran" maintainer "$v"
    [[ $busy != "$VM_C" ]] || die "$v is maintained on $VM_C, where this pod cannot run, so nothing was shown: run again"
    log "$busy runs the maintenance target of $v: starting the pod there"
    start_pod "$busy"
    wait_for "the pod to be Ready" 300 pod_ready
    [[ $(data_pod_says) == "verified on $busy" ]] || die "the pod on a volume under maintenance on $busy: $(data_pod_says)"
    end_drain "$v"
    says "$v" "in use on $busy" || die "the moves ended before the pod held $v, so nothing was shown: run again"
    move_back
    VOL=$v wait_for "$VM_C to delete its released copies of $v" 120 released
    pod=2
    delete_namespace
    pod=0
    wait_for "the pod's volume to be deleted" 180 gone "$v"
    pod_volume=""
    log "a pod started where its volume was under maintenance mounted it, and its data verifies"
}

drain_attached() {
    local v=$run-5
    drain_log="$logs/drain-test.log"
    admin drain "$VM_C" 2m >/dev/null
    make_volume "$v" "$SIZE"
    admin undrain "$VM_C" >/dev/null
    VOL=$v cmd_drain_test 2>&1 | tee "$drain_log" >&2
    says "$v" "in use on $VM_A" || die "the drain did not report $v in use on $VM_A ($drain_log)"
    VOL=$v cmd_vol detach a
    delete_made
}

all_alive() {
    admin nodes | jq -e '[.nodes[]? | select(.alive) | .id] as $up | all($ARGS.positional[]; IN($up[]))' --args "$VM_A" "$VM_B" "$VM_C"
}

(($# == 0)) || die "usage: SIZE=4G drain-unattached.sh"
[[ $SIZE =~ ^[1-9][0-9]?G$ ]] || die "SIZE must be 1G to 99G, not '$SIZE'"
# 13 s for each GiB (the lab's link takes about 10), and 8 minutes for the crash and the rest: always
# less than the 30 minutes that the drain would take by itself.
drain_limit=$((480 + 13 * (${SIZE%G} + 1)))s
[[ -f $LOCAL_STATE_DIR/$VM_C/created ]] || die "no $VM_C: make data-node-up"
refuse_unless_free
csi=0
out=$(found daemonset -n flaminio-system flaminio-csi-node)
if [[ -n $out ]]; then
    csi=1
    out=$(found namespace flaminio-test)
    [[ -z $out ]] || die "the namespace flaminio-test exists: delete it first"
else
    log "no CSI driver found: the pod step will be skipped"
fi
mkdir -p "$logs"

exec 3>&2
trap interrupted HUP INT TERM PIPE
trap restore EXIT
ensure_nodes
ensure_node_c
for vm in "$VM_A" "$VM_B" "$VM_C"; do
    out=$(maintenance_on "$vm") || die "$vm: its node does not answer"
    [[ $out =~ ^ok\ limit\ [1-9] ]] || die "$vm: its node starts no maintenance target (make deploy, then make node-up): $out"
done
wait_for "the three nodes to be alive" 60 all_alive

drain_pair
drain_through_crash
((csi == 0)) || pod_under_maintenance
drain_attached
trap - EXIT HUP INT TERM PIPE
skipped=""
((csi == 1)) || skipped=". SKIPPED: the pod on a volume under maintenance (no CSI driver)"
log "OK: drains moved volumes that no client holds, through a crash, and drain-test passed$skipped"
