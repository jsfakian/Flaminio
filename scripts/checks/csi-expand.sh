#!/usr/bin/env bash
# Lab check for #70 (docs/issues/70, S9): claims grow while no pod uses them, and keep their data. On the two Nodes of
# CSI_TEST_NODES, which must be able to attach a volume (the lab's VMs cannot, #83):
#   1. a volume of 1 MiB is created, grown to 2 MiB and deleted through each metadata instance: one that runs without
#      --volume-expansion, or is older, stops the check;
#   2. raw block (deploy/lab/csi-expand-block.yaml), a claim of 4 GiB: random data is written at its start; the pod
#      stops, the claim grows to 6 GiB, the pod starts. The device has 6 GiB, data is written past 4 GiB, and both
#      verify; then the pod moves to the other node (its node cordoned, the pod deleted), with the same checks;
#   3. ext4 (deploy/lab/csi-test.yaml), the same: the filesystem has grown too, and takes a file larger than all that
#      was free before.
# It refuses, with nothing changed, while the namespace flaminio-test or a volume csi-expand-probe-... exists, which it
# did not make, and unless both Nodes are Ready and take pods. However it ends, it uncordons the node that it
# cordoned, and deletes its namespace, with the claim and the volume, and its probes: only those. What it could not
# undo it names, with the command. It formats no disk. Its log is in .lab/csi-expand/<run>/.
#   CSI_TEST_NODES="rhythm rhythm-backup" make csi-expand
set -euo pipefail
# Nothing of the caller's environment changes who asks the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

NS=flaminio-test
OWNER=flaminio.io/csi-expand # the namespace's label: the run that made it
OLD=4 NEW=6                  # GiB
REGION=64                    # MiB of data at a time, on raw block
id=$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
run=csi-expand-$id
logs="$LOCAL_STATE_DIR/csi-expand/$run"
nodes=""        # the two of CSI_TEST_NODES
probes=()       # volumes of step 1, not yet deleted
spaced=0        # the namespace may be this run's
pv="" volume="" # of the claim, once they are known
node=""         # where the pod runs
cordoned=""     # the node that this run may have cordoned
declare -A sums=() # of the data written, by its name
left=()         # what could not be undone, with its command

admin() { metactl "$VM_A" "$VM_A" "$@"; }
in_pod() { kubectl_lab exec -n "$NS" data-0 -- sh -c "$1"; }

# --- Before anything is changed ---

takes_pods() {
    kubectl_lab get node "$1" -o json | jq -e '(.spec.unschedulable | not) and any(.status.conditions[]?; .type == "Ready" and .status == "True")' >/dev/null
}

refuse_unless_ready() {
    local n out
    for n in $nodes; do takes_pods "$n" || die "the Node $n must be Ready and not cordoned (after a run that was killed: make kubectl ARGS='uncordon $n')"; done
    out=$(kubectl_lab get namespace "$NS" --ignore-not-found -o name) || die "cannot ask Kubernetes for the namespace $NS"
    [[ -z $out ]] || die "the namespace $NS exists, and this run did not make it: if nobody uses it, make kubectl ARGS='delete namespace $NS'"
    kubectl_lab get deployment -n flaminio-system flaminio-csi-controller -o json |
        jq -e '(.status.readyReplicas // 0) > 0 and any(.spec.template.spec.containers[]; .name == "csi-resizer")' >/dev/null ||
        die "no CSI controller with a resizer is ready: make csi-deploy"
    out=$(kubectl_lab get storageclass flaminio -o jsonpath='{.allowVolumeExpansion}') || die "no StorageClass flaminio: make csi-deploy"
    [[ $out == true ]] || die "the StorageClass flaminio allows no expansion: make csi-deploy"
    out=$(admin volumes | jq -r '[.ids[]? | select(startswith("csi-expand-probe-"))] | join(" ")') || die "cannot list the volumes"
    [[ -z $out ]] || die "volumes of another run of this check exist: $out. If none runs, delete each: VOL=<volume> make vol-delete"
}

# --- Restoring ---

# try LEFT CMD...: CMD in a shell of its own, so that its failure stops nothing else; LEFT is then what
# is left to do. Never in a condition: bash would ignore errexit in CMD.
try() {
    local what=$1 rc
    shift
    (set -e; "$@")
    rc=$?
    ((rc == 0)) || left+=("$what")
    return "$rc"
}

# shellcheck disable=SC2317 # through try
uncordon() { kubectl_lab uncordon "$1" >/dev/null; }

# Through the first instance that answers.
# shellcheck disable=SC2317 # through try
delete_probe() {
    local vm out=""
    for vm in $(vms_of cluster); do
        if out=$(metactl "$VM_A" "$vm" delete "$1" 2>&1) || [[ $out == *"code = NotFound"* ]]; then return 0; fi
    done
    warn "deleting $1: $out"
    return 1
}

# Whose the namespace is: a run, or nothing if there is none, or it is of no run.
owner() { kubectl_lab get namespace "$NS" --ignore-not-found -o json | jq -r --arg l "$OWNER" '.metadata.labels[$l] // ""'; }

delete_namespace() {
    local out
    out=$(owner) || return
    [[ $out == "$run" ]] || return 0
    kubectl_lab delete namespace "$NS" --ignore-not-found --wait=true --timeout=180s >/dev/null
}

# The claim's volume is deleted, and so are its copies.
gone() {
    ! meta_try get "$1" && [[ $META_ERR == *"code = NotFound"* ]] && meta_try tombstones &&
        jq -e --arg v "$1" 'all(.tombstones[]?; .volume != $v)' <<<"$META_OUT" >/dev/null
}

find_volume() {
    local name handle
    name=$(kubectl_lab get pvc -n "$NS" data-data-0 -o jsonpath='{.spec.volumeName}') && valid_id "$name" &&
        handle=$(kubectl_lab get pv "$name" -o jsonpath='{.spec.csi.volumeHandle}') && valid_id "$handle" && pv=$name volume=$handle
}

# Undoes what the run did; what is left to do is in `left`. It can run again. Needs errexit off.
put_back() {
    local p
    left=()
    # First: it is what others notice.
    [[ -z $cordoned ]] || try "uncordon $cordoned: make kubectl ARGS='uncordon $cordoned'" uncordon "$cordoned"
    for p in "${probes[@]}"; do try "delete $p: VOL=$p make vol-delete" delete_probe "$p"; done
    if ((spaced == 1)); then
        [[ -n $volume || $(owner) != "$run" ]] || find_volume
        try "delete the namespace $NS, with its claim: make kubectl ARGS='delete namespace $NS'" delete_namespace
    fi
    [[ -z $volume ]] || try "the claim's volume $volume is not gone: make kubectl ARGS='get pv'; if no PV has it, VOL=$volume make vol-delete" \
        wait_for "$volume to be deleted" 180 gone "$volume"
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
    put_back
    # Again: a call that the failure cut off here may have gone on there, and been done after its undoing.
    sleep 15
    put_back
    if ((${#left[@]} == 0)); then
        tell "restored: no cordon, namespace or volume of this run is left"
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

probe_instances() {
    local vm p out
    for vm in $(vms_of cluster); do
        p=csi-expand-probe-$vm-$id
        valid_id "$p" || die "'$p' is not a volume id"
        probes+=("$p")
        metactl "$VM_A" "$vm" create "$p" 1M 1 1 1M >/dev/null || die "the metadata service on $vm created no volume"
        out=$(metactl "$VM_A" "$vm" expand "$p" 2M 2>&1) ||
            die "the metadata service on $vm grew no volume: $out. In the lab: make meta-up, then make meta-flags VOLUME_EXPANSION=1"
        jq -e --arg p "$p" '.volume | .id == $p and .sizeBytes == "2097152" and (.chunks | length) == 2' <<<"$out" >/dev/null ||
            die "the metadata service on $vm did not grow $p to 2 MiB: $out"
        metactl "$VM_A" "$vm" delete "$p" >/dev/null || die "the metadata service on $vm did not delete $p"
        probes=()
    done
}

manifest() {
    local a b
    read -r a b <<<"$nodes"
    if [[ $mode == block ]]; then
        sed "s/__NODE_A__/$a/; s/__NODE_B__/$b/" "$REPO_ROOT/deploy/lab/csi-expand-block.yaml"
    else
        csi_test_manifest "$a" "$b"
    fi
}

# Not one that is ending.
# shellcheck disable=SC2317 # through wait_for
pod_ready() {
    kubectl_lab get pod -n "$NS" data-0 -o json |
        jq -e '.metadata.deletionTimestamp == null and any(.status.conditions[]?; .type == "Ready" and .status == "True")'
}

# pod_up WHEN: the pod runs, on `node`.
pod_up() {
    (wait_for "the pod ($mode, $1)" 300 pod_ready) || {
        kubectl_lab describe pod -n "$NS" data-0 | tail -15 >&2 || true
        die "the pod did not start ($mode, $1). Its log ends: $(data_pod_says 2>&1 || true)"
    }
    node=$(data_pod_node)
    [[ " $nodes " == *" $node "* ]] || die "the pod runs on '$node', not on one of CSI_TEST_NODES ($nodes)"
    log "$mode, $1: the pod runs on $node"
}

# shellcheck disable=SC2317 # through wait_for
detached() { kubectl_lab get volumeattachments -o json | jq -e --arg pv "$pv" 'all(.items[]; .spec.source.persistentVolumeName != $pv)'; }
# shellcheck disable=SC2317 # through wait_for
pv_grown() { [[ $(kubectl_lab get pv "$pv" -o jsonpath='{.spec.capacity.storage}') == "${NEW}Gi" ]]; }
# Once the node plugin has answered, too.
# shellcheck disable=SC2317 # through wait_for
claim_grown() { [[ $(kubectl_lab get pvc -n "$NS" data-data-0 -o jsonpath='{.status.capacity.storage}') == "${NEW}Gi" ]]; }

claim_events() { kubectl_lab get events -n "$NS" --field-selector involvedObject.name=data-data-0 -o json | jq -r '[.items | sort_by(.lastTimestamp // .eventTime // "") | .[].message] | last // "no event"'; }

grow() {
    kubectl_lab scale statefulset -n "$NS" data --replicas=0 >/dev/null
    wait_for "$pv to be detached" 180 detached
    kubectl_lab patch pvc -n "$NS" data-data-0 --type=merge -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"${NEW}Gi\"}}}}" >/dev/null
    (wait_for "$pv to grow to $NEW GiB" 180 pv_grown) || die "the claim did not grow ($mode): $(claim_events)"
    kubectl_lab scale statefulset -n "$NS" data --replicas=1 >/dev/null
    pod_up "after the growth"
    (wait_for "the claim to have $NEW GiB" 120 claim_grown) || die "the node did not grow the claim ($mode): $(claim_events)"
}

# number WHAT TEXT: TEXT, if it is a number.
number() {
    [[ $2 =~ ^(0|[1-9][0-9]{0,17})$ ]] || die "$1 cannot be read ($mode): '$2'"
    echo "$2"
}

# The bytes of the device under /data, which the pod cannot open.
# shellcheck disable=SC2016 # for the pod's shell
mounted='d=$(awk '\''$5 == "/data" {print $3}'\'' /proc/self/mountinfo) && s=$(cat "/sys/dev/block/$d/size") && echo $((s * 512))'

# check_size GIB WHEN: of the volume's record and its device.
check_size() {
    local bytes want=$(($1 << 30))
    bytes=$(admin get "$volume" | jq -r .volume.sizeBytes) || die "cannot read $volume"
    [[ $bytes == "$want" ]] || die "$volume has $bytes bytes in its record $2, not $want"
    if [[ $mode == block ]]; then bytes=$(in_pod "blockdev --getsize64 /dev/flaminio"); else bytes=$(in_pod "$mounted"); fi || die "the device cannot be read ($mode, $2)"
    [[ $bytes == "$want" ]] || die "the device has $bytes bytes $2, not $want ($mode)"
}

# filesystem size|free: in KiB.
filesystem() {
    local out
    out=$(in_pod "df -Pk /data | awk 'NR == 2 {print \$$([[ $1 == size ]] && echo 2 || echo 4)}'") || die "df failed in the pod"
    number "the filesystem's $1" "$out"
}

# write_region OFFSET: random data at OFFSET MiB of the device, and its sum, taken before the device had it.
write_region() {
    in_pod "set -e; head -c $((REGION << 20)) /dev/urandom >/tmp/region; sha256sum /tmp/region | cut -d' ' -f1
        dd if=/tmp/region of=/dev/flaminio bs=1M seek=$1 oflag=direct conv=notrunc,fsync 2>/dev/null; rm /tmp/region"
}

# sum_of NAME: of the data as it is read now.
sum_of() {
    case $mode-$1 in
        block-old) in_pod "dd if=/dev/flaminio bs=1M count=$REGION iflag=direct 2>/dev/null | sha256sum | cut -d' ' -f1" ;;
        block-added) in_pod "dd if=/dev/flaminio bs=1M skip=$((OLD << 10)) count=$REGION iflag=direct 2>/dev/null | sha256sum | cut -d' ' -f1" ;;
        ext4-old) in_pod "sha256sum /data/blob | cut -d' ' -f1" ;;
        ext4-added) in_pod "sha256sum /data/added | cut -d' ' -f1" ;;
    esac
}

# keep NAME SUM: the data NAME has SUM from here on.
keep() {
    valid_sha256 "$2" || die "the $1 data was not written ($mode): '$2'"
    sums[$1]=$2
}

verify() { # WHEN
    local name sum
    for name in "${!sums[@]}"; do
        { sum=$(sum_of "$name") && valid_sha256 "$sum"; } || die "the $name data cannot be read $1 ($mode)"
        [[ $sum == "${sums[$name]}" ]] || die "the $name data is DAMAGED $1 ($mode): its sum is $sum, not ${sums[$name]}"
    done
}

move_pod() {
    local from=$node
    # Somebody else's cordon would be undone with this run's.
    takes_pods "$from" || die "$from was cordoned meanwhile, or is not Ready"
    cordoned=$from
    kubectl_lab cordon "$from" >/dev/null
    kubectl_lab delete pod -n "$NS" data-0 --wait=true --timeout=180s >/dev/null
    pod_up "after the move"
    kubectl_lab uncordon "$from" >/dev/null
    cordoned=""
    [[ $node != "$from" ]] || die "the pod did not move off $from"
}

# In `mode`: a claim is made, grown, moved and deleted.
expand() {
    local size=0 free=0 now sum out
    sums=()
    # Created with its label, in one call, so that no other run takes it for its own, and it is known for this run's.
    out=$(jq -n --arg n "$NS" --arg l "$OWNER" --arg r "$run" '{apiVersion: "v1", kind: "Namespace", metadata: {name: $n, labels: {($l): $r}}}')
    spaced=1
    kubectl_lab create -f - <<<"$out" >/dev/null || die "cannot create the namespace $NS"
    manifest | kubectl_apply >/dev/null
    pod_up "at $OLD GiB"
    find_volume || die "the claim's volume cannot be read"
    check_size "$OLD" "before the growth"
    if [[ $mode == block ]]; then
        sum=$(write_region 0) || die "the old data was not written"
    else
        # The pod wrote it when it started.
        sum=$(sum_of old) || die "the pod's data cannot be read"
        size=$(filesystem size)
        free=$(filesystem free)
    fi
    keep old "$sum"

    grow
    check_size "$NEW" "after the growth"
    verify "after the growth"
    if [[ $mode == block ]]; then
        sum=$(write_region $((OLD << 10))) || die "no data was written past the old size"
    else
        now=$(filesystem size)
        # The new block groups' own tables take some.
        ((now - size >= (NEW - OLD) * 1048576 * 9 / 10)) || die "the filesystem did not grow with its device: $size KiB before, $now after"
        sum=$(in_pod "head -c $(((free + 65536) * 1024)) /dev/urandom >/data/added && sync && sha256sum /data/added | cut -d' ' -f1") ||
            die "a file larger than what was free before the growth was not written"
    fi
    keep added "$sum"
    verify "with the added data"

    move_pod
    check_size "$NEW" "after the move"
    [[ $mode == block || $(filesystem size) == "$now" ]] || die "the filesystem has another size after the move"
    verify "after the move"

    delete_namespace
    spaced=0
    wait_for "$volume to be deleted" 180 gone "$volume"
    pv="" volume=""
    log "$mode: grown from $OLD to $NEW GiB, with its data on both nodes; deleted"
}

(($# == 0)) || die "usage: CSI_TEST_NODES=\"rhythm rhythm-backup\" make csi-expand"
nodes=$(csi_test_nodes)
[[ -n $nodes ]] || die "CSI_TEST_NODES must name two Nodes that can attach a volume, as in CSI_TEST_NODES=\"rhythm rhythm-backup\" make csi-expand (the lab's VMs cannot: #83)"
exec 3>&2 </dev/null
refuse_unless_ready
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "$run: growing a volume through each metadata instance"
probe_instances
for mode in block ext4; do expand; done
trap - EXIT HUP INT TERM PIPE
log "OK: a block and an ext4 claim grew from $OLD to $NEW GiB, and kept their old and added data on both nodes"
