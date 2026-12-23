#!/usr/bin/env bash
# Lab check for #17: a drain moves volumes that no client holds, through a maintenance target.
#   1. fl-b is drained into fl-c while it holds a volume written with verified data then detached,
#      and one never attached; each then attaches on fl-a and verifies.
#   2. The same with two new volumes, and the data plane of the maintenance node killed in the middle
#      of the moves, and started again a minute later.
#   3. With the CSI driver installed: a pod started on a volume under maintenance mounts it and
#      verifies its data. Else it says that this was skipped.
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
drain_pid="" # the drain in the background, and its progress
drain_log=""
pod=0 # whether this run made the namespace flaminio-test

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

# --- Restoring ---

no_maintenance() {
    local vm
    for vm in "$VM_A" "$VM_B" "$VM_C"; do [[ $(maintenance_on "$vm") =~ ^ok\ limit\ [0-9]+$ ]] || return 1; done
}

# fl-c has deleted what it released of VOL, or VOL was never made.
released() { no_releases_on_c || { ! meta_try get "$VOL" && [[ $META_ERR == *"code = NotFound"* ]]; }; }

# This run's volumes back on fl-a and fl-b: a deletion with replicas on fl-c waits for an operator
# (vol-confirm).
move_back() {
    admin undrain "$VM_B" >/dev/null
    admin drain "$VM_C" 15m >/dev/null
    admin undrain "$VM_C" >/dev/null
}

delete_made() {
    local v
    # A node deletes no replica of a volume whose target it still runs.
    wait_for "the maintenance targets to end" 120 no_maintenance
    for v in "${made[@]}"; do
        VOL=$v wait_for "$VM_C to delete its released copies of $v" 120 released
        delete_volume "$v"
    done
    made=()
}

# On a failure only. Each step in a shell of its own: one that fails stops none of the others. Its
# status is read after it: in a condition, bash would ignore errexit in it.
restore() {
    local v vm rc
    trap '' HUP INT TERM
    set +e
    warn "restoring after a failure: this may take some minutes (logs: $logs)"
    [[ -z $drain_pid ]] || kill "$drain_pid" 2>/dev/null
    (set -e; ensure_nodes)
    rc=$?
    ((rc == 0)) || warn "start the nodes of $VM_A and $VM_B by hand (make node-up)"
    (set -e; ensure_node_c)
    rc=$?
    ((rc == 0)) || warn "start $VM_C's node by hand"
    if ((pod == 1)); then
        kubectl_lab delete namespace flaminio-test --ignore-not-found --wait=true >/dev/null ||
            warn "delete the namespace flaminio-test by hand"
    fi
    for v in "${made[@]}"; do
        for vm in "$VM_A" "$VM_C"; do (VOL=$v cmd_vol detach "$vm") >/dev/null 2>&1; done
    done
    rc=0
    if ((${#made[@]} > 0)); then
        (set -e; move_back; delete_made)
        rc=$?
    fi
    for vm in "$VM_B" "$VM_C"; do admin undrain "$vm" >/dev/null || warn "undrain $vm by hand"; done
    ((rc == 0)) || warn "delete by hand those that are left of: ${made[*]} (VOL=<volume> make vol-delete)"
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

# load VOLUME SIZE VERIFY-ONLY, where it is attached: on fl-a.
load() {
    local dev
    dev=$(node_device "$VM_A" "$1")
    write_load "$VM_A" "$dev" 7410 "$2" "/tmp/drain-unattached-$1" "$3"
}

# pair WRITTEN UNUSED: two volumes that no client holds, one with SIZE of verified data and one never
# attached.
pair() {
    admin drain "$VM_C" >/dev/null
    make_volume "$1" "$SIZE"
    make_volume "$2" 1G
    admin undrain "$VM_C" >/dev/null
    VOL=$1 cmd_vol attach a >/dev/null
    load "$1" "$SIZE" 0
    VOL=$1 wait_isr_full
    VOL=$1 cmd_vol detach a
    unheld "$1" || die "$1 is still held after vol detach"
    unheld "$2" || die "$2 was never attached, but is held"
}

start_drain() { # NAME
    drain_log="$logs/$1.log"
    log "draining $VM_B: $drain_log"
    metactl "$VM_A" "$VM_A" drain "$VM_B" >/dev/null 2>"$drain_log" &
    drain_pid=$!
}

# drain_until WHAT CMD...: waits for CMD while the drain runs.
drain_until() {
    local what=$1 start=$SECONDS
    shift
    until "$@"; do
        kill -0 "$drain_pid" 2>/dev/null || die "the drain ended before $what: $(tail -1 "$drain_log")"
        ((SECONDS - start < 120)) || die "no $what within 120 s: $(tail -1 "$drain_log")"
        sleep 1
    done
}

end_drain() { # VOLUME...: none of them may name fl-b
    local rc=0 v
    wait "$drain_pid" || rc=$?
    drain_pid=""
    ((rc == 0)) || die "draining $VM_B failed (exit $rc): $(tail -1 "$drain_log")"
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

# verify WRITTEN UNUSED: each attached on fl-a, then let go.
verify() {
    local v
    for v; do
        VOL=$v cmd_vol attach a >/dev/null
        VOL=$v wait_isr_full
        if [[ $v == "$1" ]]; then load "$v" "$SIZE" 1; else load "$v" 1G 0; fi || die "$v does not verify after its move"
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
    log "a written and a never attached volume moved off $VM_B without a client, and verify"
}

drain_through_crash() {
    local v1=$run-3 v2=$run-4 busy="" epoch=0 now
    pair "$v1" "$v2"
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
    log "the drain completed through the crash of $busy, and both volumes verify"
}

csi_installed() { kubectl_lab get daemonset -n flaminio-system flaminio-csi-node >/dev/null 2>&1; }
no_volumes() { [[ $(admin volumes | jq '.ids // [] | length') == 0 ]]; }

pod_under_maintenance() {
    local v
    admin drain "$VM_C" >/dev/null
    pod=1
    csi_test_manifest "$VM_A" "$VM_B" | kubectl_apply >/dev/null
    wait_data_pod 300
    [[ $(data_pod_says) == "created on "* ]] || die "unexpected first start of the pod: $(data_pod_says)"
    # More to move than the pod checks, so that it starts before the moves end.
    kubectl_lab exec -n flaminio-test data-0 -- sh -c 'head -c 3221225472 /dev/urandom >/data/fill && sync'
    v=$(kubectl_lab get pvc -n flaminio-test data-data-0 -o jsonpath='{.spec.volumeName}')
    valid_id "$v" || die "'$v' is not a volume id"
    admin undrain "$VM_C" >/dev/null
    kubectl_lab scale statefulset -n flaminio-test data --replicas=0 >/dev/null
    wait_for "the unpublish to unhold $v" 180 unheld "$v"
    start_drain drain-pod
    drain_until "$v was under maintenance" says "$v" "maintenance on "
    kubectl_lab scale statefulset -n flaminio-test data --replicas=1 >/dev/null
    wait_data_pod 300
    [[ $(data_pod_says) == "verified on "* ]] || die "the pod on a volume under maintenance: $(data_pod_says)"
    end_drain "$v"
    says "$v" "in use on " || die "the moves ended before the pod held $v, so nothing was shown: run again"
    move_back
    VOL=$v wait_for "$VM_C to delete its released copies of $v" 120 no_releases_on_c
    kubectl_lab delete namespace flaminio-test --wait=true >/dev/null
    pod=0
    wait_for "the pod's volume to be deleted" 180 no_volumes
    log "a pod started on a volume under maintenance mounted it, and its data verifies"
}

drain_attached() {
    local v=$run-5
    drain_log="$logs/drain-test.log"
    admin drain "$VM_C" >/dev/null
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
[[ -f $LOCAL_STATE_DIR/$VM_C/created ]] || die "no $VM_C: make data-node-up"
refuse_unless_free
csi=0
if csi_installed; then
    csi=1
    ! kubectl_lab get namespace flaminio-test >/dev/null 2>&1 || die "the namespace flaminio-test exists: delete it first"
else
    log "no CSI driver found: the pod step will be skipped"
fi
mkdir -p "$logs"

trap 'exit 1' HUP INT TERM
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
trap - EXIT
skipped=""
((csi == 1)) || skipped=". SKIPPED: the pod on a volume under maintenance (no CSI driver)"
log "OK: drains moved volumes that no client holds, through a crash, and drain-test passed$skipped"
