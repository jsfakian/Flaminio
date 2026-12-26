#!/usr/bin/env bash
# Lab check for #75 (docs/issues/75, S4, S5): a volume with limits is served no faster than they allow and not much
# slower, and a request that waits longer than the kernel's timeout does not fail. On the two Nodes of CSI_TEST_NODES,
# physical nodes (the lab's VMs cannot attach a volume, #83); fio runs on the first:
#   1. a volume of 1 MiB with limits is created and deleted through each metadata instance: one that runs without --qos,
#      or is older, stops the check;
#   2. the first node gets fio's image, if it has none: made here, with the program from fl-a;
#   3. deploy/lab/qos-check.yaml: a raw block claim of 1 GiB with 200 requests/s and 1 MiB/s. fio reads 4 KiB blocks for
#      60 s, then writes 1 MiB blocks for 90 s, 64 at a time;
#   4. the volume's record has the limits; both jobs ran without an error at the rate of their limit; a write waited for
#      30 s or more; the device stayed the same, and the node's kernel reports no error or timeout of it.
# It refuses, with nothing changed, while anything of another run exists, unless both Nodes are Ready and take pods, and
# if the first would panic on a task that waits for long. However it ends, it deletes its probes, namespace and
# StorageClass, with the claim and the volume: only those, which carry the run's name. What it could not delete it names,
# with the command. fio's image stays on the node. It formats no disk. Its log is in .lab/qos-check/<run>/.
#   CSI_TEST_NODES="rhythm rhythm-backup" make qos-check
set -euo pipefail
# Nothing of the caller's environment changes who asks the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

LABEL=flaminio.io/qos-check       # of the namespace and the StorageClass
IOPS=200 BYTES_PER_SECOND=1048576 # as in the manifest
id=$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
run=qos-check-$id # the name of the namespace and of the StorageClass, too
logs="$LOCAL_STATE_DIR/qos-check/$run"
nodes=""  # the two of CSI_TEST_NODES
node=""   # the first
probes=() # volumes of step 1, not yet deleted
applied=0 # the namespace and the StorageClass may be there
volume="" # of the claim, once it is known
dev=""    # its device on the node
left=()   # what could not be undone, with its command

admin() { metactl "$VM_A" "$VM_A" "$@"; }
on_node() { phys_ssh "$node" "$1" </dev/null; }

# --- Before anything is changed ---

takes_pods() {
    kubectl_lab get node "$1" -o json | jq -e '(.spec.unschedulable | not) and any(.status.conditions[]?; .type == "Ready" and .status == "True")' >/dev/null
}

refuse_unless_ready() {
    local n out
    is_phys "$node" || die "the first of CSI_TEST_NODES, '$node', must be a physical node ($PHYS_A or $PHYS_B): the lab's VMs cannot attach a volume (#83)"
    # It becomes a part of shell commands and of the manifest.
    [[ $FIO_VERSION =~ ^fio-[0-9]+(\.[0-9]+)*$ ]] || die "FIO_VERSION must be a tag of fio, as fio-3.41, not '$FIO_VERSION'"
    for n in $nodes; do takes_pods "$n" || die "the Node $n must be Ready and not cordoned"; done
    out=$(kubectl_lab get namespaces,storageclasses -l "$LABEL" -o name) || die "cannot ask Kubernetes for what another run left"
    [[ -z $out ]] || die "another run of this check left, or still uses: ${out//$'\n'/ }. If none runs, delete each: make kubectl ARGS='delete <name>'"
    kubectl_lab get deployment -n flaminio-system flaminio-csi-controller -o json | jq -e '(.status.readyReplicas // 0) > 0' >/dev/null ||
        die "no CSI controller is ready: make csi-deploy"
    out=$(admin volumes | jq -r '[.ids[]? | select(startswith("qos-probe-"))] | join(" ")') || die "cannot list the volumes"
    [[ -z $out ]] || die "volumes of another run of this check exist: $out. If none runs, delete each: VOL=<volume> make vol-delete"
    # A process that waits for a slow volume looks hung.
    out=$(on_node "sysctl -n kernel.hung_task_panic") || die "cannot read kernel.hung_task_panic on $node"
    [[ $out == 0 ]] || die "$node may panic on a task that waits for a limited volume: its kernel.hung_task_panic is '$out', and must be 0"
    on_node "sudo journalctl -k -n 1" >/dev/null || die "cannot read the kernel's log on $node"
}

# --- Undoing ---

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

delete_namespace() { kubectl_lab delete namespace "$run" --ignore-not-found --wait=true --timeout=180s >/dev/null; }
delete_class() { kubectl_lab delete storageclass "$run" --ignore-not-found >/dev/null; }

# The claim's volume is deleted, and so are its copies.
gone() {
    ! meta_try get "$1" && [[ $META_ERR == *"code = NotFound"* ]] && meta_try tombstones &&
        jq -e --arg v "$1" 'all(.tombstones[]?; .volume != $v)' <<<"$META_OUT" >/dev/null
}

find_volume() {
    local name handle
    name=$(kubectl_lab get pvc -n "$run" data -o jsonpath='{.spec.volumeName}') && valid_id "$name" &&
        handle=$(kubectl_lab get pv "$name" -o jsonpath='{.spec.csi.volumeHandle}') && valid_id "$handle" && volume=$handle
}

# Undoes what the run did; what is left to do is in `left`. It can run again. Needs errexit off.
put_back() {
    local p
    left=()
    for p in "${probes[@]}"; do try "delete $p: VOL=$p make vol-delete" delete_probe "$p"; done
    ((applied == 1)) || return 0
    [[ -n $volume ]] || find_volume
    try "delete the namespace $run, with its claim: make kubectl ARGS='delete namespace $run'" delete_namespace
    [[ -z $volume ]] || try "the claim's volume $volume is not gone: make kubectl ARGS='get pv'; if no PV has it, VOL=$volume make vol-delete" \
        wait_for "$volume to be deleted" 180 gone "$volume"
    try "delete the StorageClass $run: make kubectl ARGS='delete storageclass $run'" delete_class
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
        tell "restored: no namespace, StorageClass or volume of this run is left"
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

# The id and the limits in a volume that metactl printed, as `create` takes them: ID,IOPS,BYTES_PER_SECOND,BURST_IOPS,BURST_BYTES.
limits() { jq -r '.volume | [.id] + (.qos | [.iops, .bytesPerSecond, .burstIops, .burstBytes] | map(. // "0")) | join(",")' <<<"$1"; }

probe_instances() {
    local vm p out want=1,1048576,0,0
    for vm in $(vms_of cluster); do
        p=qos-probe-$vm-$id
        valid_id "$p" || die "'$p' is not a volume id"
        probes+=("$p")
        # On the first node, whose sweep then confirms the deletion.
        out=$(metactl "$VM_A" "$vm" create "$p" 1M 1 1 1M "$node" "" "" "$want" 2>"$logs/create.err") ||
            die "the metadata service on $vm does not take limited volumes: $(<"$logs/create.err"). In the lab: make meta-up, then make meta-flags QOS=1"
        # An older client prints the volume that an older instance made, and does not fail.
        [[ $(limits "$out") == "$p,$want" ]] || die "the metadata service on $vm did not store the limits of $p: $out"
        metactl "$VM_A" "$vm" delete "$p" >/dev/null || die "the metadata service on $vm did not delete $p"
        probes=()
    done
}

# fio's image, on the first node. containerd takes every image that an archive names, in place of the node's own, and the
# CSI driver there is privileged: so the archive is made here, and a VM gives only the program, which runs in a pod
# without privileges. Not in a condition (phys_guarded).
image_on_node() {
    local images
    image=docker.io/flaminio/fio:$FIO_VERSION
    images=$(on_node "$PHYS_CTR -n k8s.io images ls -q") || die "cannot list the images on $node"
    ! grep -qxF -- "$image" <<<"$images" || return 0
    ENV_VARS="FIO_VERSION=$FIO_VERSION" run_on_vm "$VM_A" "$SCRIPTS/guest/fio-static.sh" >/dev/null || die "cannot build fio on $VM_A"
    # In this run's directory: no archive of another run or version is taken for it.
    vssh "$VM_A" "cat ~/fio-static/$FIO_VERSION/fio" >"$logs/fio" || die "cannot copy fio from $VM_A"
    "$SCRIPTS/dev/image.sh" "$logs/fio-image.tar" "$image" "$logs/fio" >&2 || die "cannot make fio's image"
    phys_guarded "$node" "the import of fio's image" phys_ssh "$node" "$PHYS_CTR -n k8s.io images import -" <"$logs/fio-image.tar" >/dev/null
    rm "$logs/fio" "$logs/fio-image.tar"
    log "$node: imported $image"
}

pod_phase() { kubectl_lab get pod -n "$run" fio -o jsonpath='{.status.phase}'; }
# shellcheck disable=SC2317 # through wait_for
pod_ended() { [[ $(pod_phase) =~ ^(Succeeded|Failed)$ ]]; }

run_fio() {
    applied=1
    RUN=$run NODE=$node FIO_IMAGE=$image render "$REPO_ROOT/deploy/lab/qos-check.yaml" | kubectl_apply >/dev/null
    # 154 s of I/O and more: the last 64 writes come after the 90 s.
    (wait_for "fio on $node" 900 pod_ended) || {
        kubectl_lab get events -n "$run" -o json | jq -r '.items | sort_by(.lastTimestamp // .eventTime // "") | .[-5:][].message' >&2 || true
        die "fio did not end on $node (the namespace's last events are above)"
    }
    find_volume || die "the claim's volume cannot be read"
    kubectl_lab logs -n "$run" fio >"$logs/fio.log" || die "fio's log cannot be read"
    [[ $(pod_phase) == Succeeded ]] || die "fio failed: $(tail -n 5 "$logs/fio.log")"
}

# result JOB read|write: ERROR REQUESTS BYTES MS LONGEST_NS of fio's JSON.
result() {
    awk -v job="$1" '$0 == "BEGIN " job {on = 1; next} $0 == "END " job {exit} on && /^\{/ {json = 1} on && json' "$logs/fio.log" |
        jq -r --arg d "$2" '.jobs[0] | [.error, (.[$d] | .total_ios, .io_bytes, .runtime, .clat_ns.max)] | map(tostring) | join(" ")'
}

# read_result JOB read|write SECONDS: into error, ios, bytes, ms and longest. Short of its time, the job shows no rate.
read_result() {
    local out
    out=$(result "$1" "$2") || out=""
    # Of at most 15 digits: the products below fit.
    [[ $out =~ ^([0-9]{1,15})\ ([0-9]{1,15})\ ([0-9]{1,15})\ ([0-9]{1,15})\ ([0-9]{1,15})$ ]] || die "$1: fio's result cannot be read: '$out'"
    read -r error ios bytes ms longest <<<"$out"
    ((error == 0)) || die "$1: fio reports the error $error"
    ((ms >= ($3 - 1) * 1000 && ms <= 600000)) || die "$1: fio ran for $ms ms, not for $3 s"
}

judge() {
    local out devices error ios bytes ms longest
    out=$(admin get "$volume") || die "cannot read $volume"
    [[ $(limits "$out") == "$volume,$IOPS,$BYTES_PER_SECOND,0,0" ]] || die "$volume does not have the limits of its StorageClass: $(limits "$out")"

    read_result randread-4k-qd32 read 60
    ((ios * 1000 <= IOPS * ms + IOPS * 1000)) || die "the reads were faster than their limit: $ios in $ms ms, at $IOPS/s"
    ((ios * 1000 >= IOPS * ms * 95 / 100)) || die "the reads were slower than 95% of their limit: $ios in $ms ms, at $IOPS/s"
    log "reads: $ios of 4 KiB in $ms ms (limit: $IOPS/s)"

    read_result write-1m-qd64 write 90
    ((bytes <= BYTES_PER_SECOND * ms / 1000 + BYTES_PER_SECOND)) || die "the writes were faster than their limit: $bytes bytes in $ms ms, at $BYTES_PER_SECOND/s"
    ((bytes >= BYTES_PER_SECOND * ms * 95 / 100000)) || die "the writes were slower than 95% of their limit: $bytes bytes in $ms ms, at $BYTES_PER_SECOND/s"
    ((longest >= 30000000000)) || die "no write waited for 30 s, so the kernel's timeout was not tried: the longest took $((longest / 1000000)) ms"
    log "writes: $((bytes >> 20)) MiB in $ms ms (limit: $((BYTES_PER_SECOND >> 20)) MiB/s); the longest took $((longest / 1000000000)) s"

    mapfile -t devices < <(sed -n 's/^DEVICE //p' "$logs/fio.log")
    [[ ${#devices[@]} == 2 && ${devices[0]} =~ ^(ublkb[0-9]+)\ [0-9]+$ ]] || die "the volume's device cannot be read: '${devices[*]}'"
    dev=${BASH_REMATCH[1]}
    [[ ${devices[0]} == "${devices[1]}" ]] || die "the device was replaced under fio: '${devices[0]}' before, '${devices[1]}' after"
    on_node "sudo journalctl --sync && sudo journalctl -k --since=@$since --no-pager -o short-iso" >"$logs/kernel.log" || die "cannot read the kernel's log on $node"
    out=$(grep -wF -- "$dev" "$logs/kernel.log" | grep -iE 'I/O error|timed out' || true)
    [[ -z $out ]] || die "the kernel of $node reports errors of $dev: $out"
}

(($# == 0)) || die "usage: CSI_TEST_NODES=\"rhythm rhythm-backup\" make qos-check"
nodes=$(csi_test_nodes)
[[ -n $nodes ]] || die "CSI_TEST_NODES must name two physical nodes, as in CSI_TEST_NODES=\"rhythm rhythm-backup\" make qos-check (the lab's VMs cannot attach a volume: #83)"
node=${nodes%% *}
exec 3>&2 </dev/null
refuse_unless_ready
facts=$(on_node "date +%s && uname -r") || die "cannot read the time and the kernel of $node"
[[ $facts =~ ^([0-9]{10,11})$'\n'([[:graph:]]+)$ ]] || die "the time and the kernel of $node cannot be read: '$facts'"
since=${BASH_REMATCH[1]} kernel=${BASH_REMATCH[2]}
mkdir -p "$logs"
trap interrupted HUP INT TERM PIPE
trap restore EXIT

log "$run: a limited volume through each metadata instance"
probe_instances
image_on_node
run_fio
judge
delete_namespace
wait_for "$volume to be deleted" 180 gone "$volume"
delete_class
trap - EXIT HUP INT TERM PIPE
log "OK: a volume with $IOPS requests/s and $((BYTES_PER_SECOND >> 20)) MiB/s kept to both on $node (Linux $kernel), and no request that waited failed"
