#!/usr/bin/env bash
# Lab check for #16: certificates rotate, again and again, and nothing restarts.
#   1. Every pair is issued again for 30 days. Every process must pick its own up: one that does not
#      (an old binary, the old layout) stops the check before any life is shortened.
#   2. Every pair is issued with a life of CERT_LIFE, and `lab.sh pki renew` runs every EVERY for HOURS.
#      Meanwhile a pod on fl-b writes and verifies data on a PVC, and in each of the first four hours,
#      one at a time: node-fault, partition-test, csi-test, meta-smoke. node-fault and meta-smoke stop
#      the nodes of fl-a and fl-b, which a mounted volume prevents: the pod is stopped before, and
#      verifies its data when it starts again. For the rest of each hour no service's start time, no
#      pod's UID and no restart count may change.
#   3. At the end every process has picked up ten renewals or more, uses the pair in its files, and
#      every listener shows it; each is valid, and was issued less than CERT_LIFE ago.
#   4. With EXPIRE=c: the renewal leaves fl-c out until its pairs expire. Its open sessions go on. After
#      a partition of fl-c (HOLD seconds) its new sessions are refused for the expiry, and so is a new
#      connection from it to the metadata service. One renewal later it is in every ISR again, with no
#      restart.
# It needs VOL (make vol-create), fl-c (make data-node-up), and the CSI driver, all of this version; no
# demo. It formats no disk. However it ends, it stops the renewal, heals the partitions it made,
# deletes what it made, and issues 30-day certificates again. After a failure it does so by hand
# (pki issue), and restarts a process that does not pick its pair up.
#   HOURS=6 CERT_LIFE=30m EVERY=2m [EXPIRE=c] scripts/checks/rotation.sh
set -euo pipefail
HOURS=${HOURS:-6} EVERY=${EVERY:-2m} EXPIRE=${EXPIRE:-} HOLD=${HOLD:-30}
short=${CERT_LIFE:-30m} every=$EVERY
# Nothing of the caller's environment changes a node's binary, formats its disk, changes who asks the
# metadata service, or the lives of what this check issues.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE CERT_LIFE EVERY SIZE SEED OTHER KEEP CSI_TEST_NODES
export FORMAT=0 FORCE=0 HOLD
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

run=rot16-$(date +%s)
logs="$LOCAL_STATE_DIR/rotation/$run"
ns=flaminio-rotation
renew_pid=""   # the renewal in the background, its own process group
made_ns=0      # whether this run made the namespace
pod_volume=""  # that pod's volume, once it is known
volume=""      # the volume of the expiry step, not yet deleted
begun=""       # from when on the logs are read, in seconds: a minute early, for the VMs' clocks
members="$VM_A $VM_B $VM_W $VM_C"

admin() { metactl "$VM_A" "$VM_A" "$@"; }

# seconds DURATION: of <n>m or <n>h.
seconds() {
    [[ $1 =~ ^([1-9][0-9]{0,3})([mh])$ ]] || return 1
    if [[ ${BASH_REMATCH[2]} == h ]]; then echo $((BASH_REMATCH[1] * 3600)); else echo $((BASH_REMATCH[1] * 60)); fi
}

is_member() { local vm; for vm in $members; do [[ $1 != "$vm" ]] || return 0; done; return 1; }

# --- Who uses which pair ---

# A line per pair a process uses: KIND WHERE NAME FILTER VM FILE. KIND unit: NAME runs on the VM WHERE;
# KIND pod: NAME is pod/container, WHERE its Node. FILTER is what its log lines of that pair have; FILE
# the pair, on VM, under /etc/flaminio. The physical nodes, which this renewal leaves alone, are left out.
# What Kubernetes answers goes into commands on other machines: only a valid name on a known Node does.
processes() {
    local vm pods app name node row
    for vm in "$VM_A" "$VM_B" "$VM_W"; do
        echo "unit $vm flaminio-meta use=meta $vm meta-pki/meta"
        echo "unit $vm flaminio-meta use=etcd-client $vm meta-pki/meta-etcd"
    done
    for vm in "$VM_A" "$VM_B" "$VM_C"; do echo "unit $vm flaminio-node identity= $vm pki/io"; done
    pods=$(kubectl_w get pods -n flaminio-system -o json </dev/null) || return
    pods=$(jq -r '.items[] | [.metadata.labels.app, .metadata.name, .spec.nodeName] | @tsv' <<<"$pods") || return
    : >"$logs/pods"
    while IFS=$'\t' read -r app name node; do
        case $app in flaminio-csi-node | flaminio-csi-controller | flaminio-failover) ;; *) continue ;; esac
        # One on no Node yet runs nothing: whether enough do is seen below.
        if [[ -z $node ]] || is_phys "$node"; then continue; fi
        if ! valid_id "$name" || ! is_member "$node"; then
            printf 'refused: the pod %q on the Node %q\n' "$name" "$node" >&2
            return 1
        fi
        case $app in
            flaminio-csi-node) echo "pod $node $name/flaminio-csi use=csi $node agent-pki/agent" ;;
            flaminio-csi-controller) echo "pod $node $name/flaminio-csi use=csi $VM_W pki/csi-controller" ;;
            flaminio-failover) echo "pod $node $name/failover use=csi $VM_W pki/csi-controller" ;;
        esac >>"$logs/pods"
    done <<<"$pods"
    # One node plugin on each data VM, and both controllers: else something is not checked.
    for row in "$VM_A [^ ]*/flaminio-csi use=csi $VM_A agent-pki/agent" "$VM_B [^ ]*/flaminio-csi use=csi $VM_B agent-pki/agent" \
        "[^ ]* [^ ]*/flaminio-csi use=csi $VM_W pki/csi-controller" "[^ ]* [^ ]*/failover use=csi $VM_W pki/csi-controller"; do
        grep -qx "pod $row" "$logs/pods" || { echo "pods missing in flaminio-system" >&2; return 1; }
    done
    cat "$logs/pods"
}

# pickups KIND WHERE NAME FILTER: that process's log lines of the pairs it picked up, since `begun`.
pickups() {
    local out
    if [[ $1 == unit ]]; then
        out=$(vssh "$2" "sudo journalctl -u $3 --since=@${begun:-0} --no-pager -o cat | grep -F 'certificate picked up' || true" </dev/null) || return
    else
        out=$(kubectl_w logs -n flaminio-system "${3%/*}" -c "${3#*/}" ${begun:+"--since=$(($(date +%s) - begun))s"} </dev/null) || return
    fi
    grep -F 'certificate picked up' <<<"$out" | grep -F -- "$4" || true
}

# serial_of: from openssl's "serial=0AB1" on stdin, as the logs have it (ab1).
serial_of() { sed -n 's/^serial=0*\([0-9A-Fa-f][0-9A-Fa-f]*\)$/\1/p' | tr 'A-F' 'a-f' | grep .; }
# certificate FILE: its path, quoted for a remote shell; only of a pair that `processes` can name.
certificate() {
    case $1 in
        meta-pki/meta | meta-pki/meta-etcd | agent-pki/agent | pki/io | pki/etcd | pki/csi-controller) printf %q "/etc/flaminio/$1.crt" ;;
        *) echo "no such pair" >&2; return 1 ;;
    esac
}
file_serial() {
    local crt
    crt=$(certificate "$2") || return
    vssh "$1" "sudo openssl x509 -in $crt -noout -serial" </dev/null | serial_of
}

# stale: prints the row of each process that does not use the pair now in its files.
stale() {
    local rows kind where name filter vm file serial last
    rows=$(processes) || return
    while read -r kind where name filter vm file; do
        serial=$(file_serial "$vm" "$file") || return
        last=$(pickups "$kind" "$where" "$name" "$filter") || return
        [[ "$(tail -1 <<<"$last") " =~ \ serial=0*$serial\  ]] || echo "$kind $where $name $filter $vm $file"
    done <<<"$rows"
}
all_current() { local out; out=$(stale) && echo "$out" >"$logs/stale" && [[ -z $out ]]; }
# Up to 15 s for a process, and about a minute more for the kubelet to project a Secret.
wait_current() { wait_for "every process to use the pair in its files" 240 all_current; }

# --- What may not restart ---

# The start of every service, and the UID and restart counts of every pod.
state() {
    local vm out
    for vm in $members; do
        out=$(vssh "$vm" "systemctl show -p Id -p ActiveEnterTimestamp flaminio-etcd flaminio-meta flaminio-node" </dev/null) || return
        [[ -n $out ]] || return 1
        # shellcheck disable=SC2001 # each line
        sed "s/^/$vm /" <<<"$out"
    done
    for vm in flaminio-system "$ns"; do
        out=$(kubectl_w get pods -n "$vm" -o json </dev/null) || return
        jq -r '.items[] | "\(.metadata.namespace)/\(.metadata.name) \(.metadata.uid) \([.status.containerStatuses[]?.restartCount])"' <<<"$out" | sort
    done
}

# same_since BEFORE WHAT: nothing restarted since that state.
same_since() {
    local now
    now=$(state) || die "cannot read what runs, $2"
    [[ $now == "$1" ]] || die "something restarted $2: $(diff <(echo "$1") <(echo "$now") | grep '^[<>]' | tr '\n' ';')"
}

# --- The renewal and the pod ---

# issue_vm VM [LIFE]: VM's pairs again, by hand (default: 30 days). On fl-w, the controllers' too.
issue_vm() {
    export CERT_LIFE=${2:-}
    cmd_pki issue "$1" </dev/null
    if [[ $1 == "$VM_W" ]]; then
        issue_identity "$1" csi-controller </dev/null
        csi_controller_secret </dev/null
    fi
    CERT_LIFE=""
}
issue_all() { local vm; for vm in $members; do issue_vm "$vm" "$@"; done; }

# start_renewing [VM...]: the command under test, as an operator runs it, in a process group of its own.
start_renewing() {
    set -m
    CERT_LIFE=$short EVERY=$every "$SCRIPTS/lab.sh" pki renew "$@" >>"$logs/renew.log" 2>&1 </dev/null &
    renew_pid=$!
    set +m
}

# Only a job of this shell is killed: the number of one that has ended may be another process's by now.
stop_renewing() {
    local p
    for p in $(jobs -rp); do [[ $p != "$renew_pid" ]] || kill -TERM -- "-$p" 2>/dev/null || true; done
    [[ -z $renew_pid ]] || wait "$renew_pid" 2>/dev/null || true
    renew_pid=""
}
renewing() { [[ " $(jobs -rp | tr '\n' ' ') " == *" $renew_pid "* ]] || die "the renewal ended by itself: $(tail -2 "$logs/renew.log")"; }

# A pod on fl-b that writes and verifies files without end. It ends on an I/O error or a wrong sum, and
# is then restarted, which is noticed. On fl-b, for partition-test cuts fl-a off.
manifest() {
    cat <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
  labels: {pod-security.kubernetes.io/enforce: restricted}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: load, namespace: $ns}
spec:
  serviceName: load
  replicas: 1
  selector:
    matchLabels: {app: load}
  template:
    metadata:
      labels: {app: load}
    spec:
      terminationGracePeriodSeconds: 5
      nodeSelector: {kubernetes.io/hostname: $VM_B}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65534
        fsGroup: 65534
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: load
          image: busybox:1.37
          command:
            - sh
            - -c
            - |
              set -e
              cd /data
              sum() { dd if="\$1" bs=1M iflag=direct 2>/tmp/dd | sha256sum | cut -d' ' -f1; }
              check() { [ "\$(sum "\$1")" = "\$(cat "\$1.sum")" ] || { echo "CORRUPT \$1"; exit 1; }; }
              for s in *.sum; do [ ! -e "\$s" ] || check "\${s%.sum}"; done
              echo "verified at start"
              touch /tmp/ready
              while :; do
                for f in 0 1 2 3; do
                  rm -f \$f.sum
                  head -c 1048576 /dev/urandom >/tmp/new
                  cat /tmp/new >\$f
                  sync
                  sha256sum /tmp/new | cut -d' ' -f1 >\$f.tmp
                  mv \$f.tmp \$f.sum
                  sync
                  check \$f
                done
                sleep 5
              done
          readinessProbe:
            exec: {command: [test, -f, /tmp/ready]}
            periodSeconds: 2
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
          volumeMounts:
            - {name: data, mountPath: /data}
            - {name: tmp, mountPath: /tmp}
      volumes:
        - name: tmp
          emptyDir: {}
  volumeClaimTemplates:
    - metadata: {name: data}
      spec:
        accessModes: [ReadWriteOncePod]
        storageClassName: flaminio
        resources:
          requests: {storage: 1Gi}
YAML
}

# The pod is Ready, is not ending, and has never restarted.
pod_ready() {
    kubectl_w get pod -n "$ns" load-0 -o json </dev/null |
        jq -e '.metadata.deletionTimestamp == null and any(.status.conditions[]?; .type == "Ready" and .status == "True")
            and all(.status.containerStatuses[]?; .restartCount == 0)' >/dev/null
}
check_pod() { pod_ready || die "the pod $ns/load-0 failed $1: $(kubectl_w logs -n "$ns" load-0 --previous --tail=2 </dev/null 2>&1 | tr '\n' ' ')"; }
start_pod() {
    kubectl_w scale statefulset -n "$ns" load --replicas=1 </dev/null >/dev/null
    wait_for "the pod to verify its data and be Ready" 300 pod_ready
}
find_pod_volume() {
    local v
    v=$(kubectl_w get pvc -n "$ns" data-load-0 -o 'jsonpath={.spec.volumeName}' </dev/null) && valid_id "$v" && pod_volume=$v
}
unheld() { admin get "$1" </dev/null | jq -e '.volume.held | not' >/dev/null; }
# Until its volume is unmounted and detached: a node whose device is mounted does not stop.
stop_pod() {
    kubectl_w scale statefulset -n "$ns" load --replicas=0 </dev/null >/dev/null
    wait_for "the pod's volume to be detached" 300 unheld "$pod_volume"
}
gone() { admin tombstones </dev/null | jq -e --arg v "$1" 'all(.tombstones[]?; .volume != $v)' >/dev/null; }
# Its volume may have a replica on fl-c, whose deletion may have to be confirmed by hand.
delete_namespace() {
    kubectl_w delete namespace "$ns" --ignore-not-found --wait=true --timeout=300s </dev/null >/dev/null || return
    [[ -z $pod_volume ]] || (wait_for "$pod_volume to be deleted everywhere" 180 gone "$pod_volume") ||
        "$SCRIPTS/lab.sh" vol-confirm "$pod_volume" "$VM_C" </dev/null
}

# --- Restoring ---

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

heal() { run_on_vm "$1" "$SCRIPTS/guest/partition.sh" off </dev/null >/dev/null; }

# The volume of the expiry step. It has a replica on fl-c, whose deletion may have to be confirmed.
delete_expiry_volume() {
    local rc=0
    # Not in a condition: bash would ignore errexit in it.
    set +e
    (set -e; delete_volume "$volume") </dev/null
    rc=$?
    set -e
    ((rc == 0)) || "$SCRIPTS/lab.sh" vol-confirm "$volume" "$VM_C" </dev/null
}

# restart KIND WHERE NAME ...: a process that did not pick up its pair.
restart() {
    warn "$2: $3 does not use its new pair: restarting it"
    case "$1 $3" in
        "unit flaminio-meta") vssh "$2" "sudo systemctl restart flaminio-meta" </dev/null ;;
        "unit flaminio-node")
            run_on_vm "$2" "$SCRIPTS/guest/node.sh" down </dev/null
            if [[ $2 == "$VM_C" ]]; then ensure_node_c </dev/null; else cmd_node up "$2" </dev/null; fi
            ;;
        "pod "*) kubectl_w delete pod -n flaminio-system "${3%/*}" --wait=false </dev/null >/dev/null ;;
    esac
}

# What meta-smoke, which stops etcd on fl-w, then fl-b, leaves stopped when it dies: without two members
# the metadata service answers nothing, and no node starts.
start_etcd() {
    local rc=0
    vssh "$1" "systemctl is-active --quiet flaminio-etcd" </dev/null || rc=$?
    ((rc != 255)) || die "$1 cannot be reached"
    # As meta-smoke starts it; one that runs is not restarted.
    ((rc == 0)) || cmd_etcd up "$1" </dev/null
}
# A service whose starts failed without a quorum may have been given up by systemd.
start_meta() { vssh "$1" "sudo systemctl reset-failed flaminio-meta 2>/dev/null; sudo systemctl start flaminio-meta" </dev/null; }
meta_answers() { wait_for "the metadata service to answer" 120 admin nodes </dev/null; }

# What csi-test, when it fails, leaves for its cause to be looked at.
csi_leftovers() {
    local name out
    for name in flaminio-test flaminio-test-block; do
        out=$(kubectl_w get namespace "$name" --ignore-not-found -o name </dev/null) || return
        [[ -z $out ]] || tell "csi-test left the namespace $name: delete it before the next rotation-test, which refuses to start with it (scripts/lab.sh kubectl delete namespace $name)"
    done
}

# On a failure only. It does not count on what this check tests: the pairs are issued by hand, not
# renewed, and a process that does not take them is restarted, or it would soon be refused everywhere.
restore() {
    local vm rc rows row
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    # Not the terminal, whose loss would make each step fail that logs something; nor the output of the
    # command that a signal met, which wait_for discards.
    # Nor a log that cannot be written, on a full disk.
    if { echo "restoring" >>"$logs/restore.log"; } 2>/dev/null; then exec >>"$logs/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    tell "restoring after a failure: this may take some minutes (its steps: $logs/restore.log)"
    stop_renewing
    for vm in "$VM_A" "$VM_C"; do try "$vm may still be cut off the overlay: scripts/guest/partition.sh off" heal "$vm"; done
    for vm in $members; do try "not every certificate of $vm is issued again: run FORCE=1 make pki-renew VM=$vm" issue_vm "$vm"; done
    for vm in "$VM_B" "$VM_W"; do try "start etcd on $vm by hand (scripts/lab.sh etcd up $vm)" start_etcd "$vm"; done
    for vm in "$VM_A" "$VM_B" "$VM_W"; do try "start the metadata service on $vm by hand (scripts/lab.sh meta up $vm)" start_meta "$vm"; done
    try "the metadata service does not answer: see make etcd-status and make meta-status" meta_answers
    try "start the nodes of $VM_A and $VM_B by hand (make node-up)" ensure_nodes </dev/null
    try "start $VM_C's node by hand (scripts/lab.sh data-node-up)" ensure_node_c </dev/null
    ((made_ns == 0)) || try "delete the namespace $ns by hand" delete_namespace
    try "cannot tell whether csi-test left its namespaces flaminio-test and flaminio-test-block: delete them before the next rotation-test" csi_leftovers
    try "some process does not use its new pair" wait_current
    rc=$?
    if ((rc != 0)); then
        rows=$(stale)
        rc=$?
        ((rc == 0)) || tell "cannot tell for every process whether it uses its new pair. If one does not, restart it (make meta-up, make node-up, make csi-deploy) before its old one expires, $short after its issue"
        # Once each: the metadata service has two pairs.
        while read -r -a row; do
            [[ -z ${row[*]} ]] || try "restart ${row[2]} on ${row[1]} by hand" restart "${row[@]}"
        done < <(sort -u -k1,3 <<<"$rows")
        try "some process still does not use its new pair ($logs/stale): restart it by hand" wait_current
    fi
    [[ -z $volume ]] || try "delete $volume by hand: VOL=$volume make vol-delete, then scripts/lab.sh vol-confirm $volume $VM_C" delete_expiry_volume
}

# It restores by itself: a signal that comes just as the check fails, before `restore` ignores it, would
# otherwise end the restore with an `exit`.
interrupted() {
    trap '' HUP INT TERM PIPE
    restore
    trap - EXIT
    exit 1
}

# --- Steps ---

# event N: what hour N begins with.
event() {
    local name=${1:-} stopped=0
    case $name in node-fault | meta-smoke) stopped=1 ;; esac
    log "$name (its log: $logs/$name.log)"
    ((stopped == 0)) || stop_pod
    "$SCRIPTS/lab.sh" "${@:2}" >"$logs/$name.log" 2>&1 </dev/null || die "$name failed: $(tail -2 "$logs/$name.log")"
    ensure_nodes </dev/null
    ensure_node_c </dev/null
    if ((stopped == 1)); then start_pod; else check_pod "during $name"; fi
}

rotate() {
    local hour end before start
    start=$(date +%s)
    for ((hour = 1; hour <= HOURS; hour++)); do
        end=$((start + hour * 3600))
        case $hour in
            1) event node-fault node-fault ;;
            2) event partition-test partition ;;
            3) event csi-test csi test ;;
            4) event meta-smoke meta-smoke ;;
        esac
        before=$(state) || die "cannot read what runs"
        while (($(date +%s) < end)); do
            sleep 60
            renewing
            check_pod "in hour $hour"
        done
        same_since "$before" "in hour $hour, with nothing but renewals"
        log "hour $hour of $HOURS: nothing restarted"
    done
}

# young VM COMMAND: the serial of the certificate that COMMAND prints there, if it is valid now and was
# issued less than a life ago: a life from now (and a minute, for the clocks) it is not valid any more.
young() {
    local out
    out=$(vssh "$1" "c=\$($2) && echo \"\$c\" | openssl x509 -noout -serial && echo \"\$c\" | openssl x509 -noout -checkend 0 >/dev/null &&
        ! echo \"\$c\" | openssl x509 -noout -checkend $((short_s + 60)) >/dev/null && echo young" </dev/null) || return
    [[ $out == *young ]] && serial_of <<<"$out"
}

check_rotated() {
    local rows kind where name filter vm file crt out n serial shown port tries
    wait_current
    rows=$(processes) || die "cannot list the processes"
    while read -r kind where name filter vm file; do
        out=$(pickups "$kind" "$where" "$name" "$filter") || die "cannot read the log of $name on $where"
        # A process also logs its pair when it starts: each is counted once. Two are not renewals: the
        # first short pair, and the 30-day one before it, if the log is read from early enough.
        n=$(sed -n 's/.* serial=0*\([0-9a-f]*\)\( .*\)\{0,1\}$/\1/p' <<<"$out" | sort -u | grep -c . || true)
        ((n >= 12)) || die "$name on $where picked up $n pairs ($filter) in $HOURS hours, not the 12 of ten renewals"
        crt=$(certificate "$file") || die "no pair $file"
        young "$vm" "sudo cat $crt" >/dev/null || die "$vm: $file.crt is not younger than $short"
    done <<<"$rows"
    # etcd logs no pick-up: what its listeners show covers it.
    while read -r vm port file; do
        # Different ones may be read around a renewal, and a process takes 15 s to pick its pair up.
        for ((tries = 6; ; tries--)); do
            shown=$(young "$vm" "timeout 20 openssl s_client -connect $(vmvar "$vm" WG):$port </dev/null 2>/dev/null | openssl x509") ||
                die "$vm:$port does not show a valid certificate younger than $short"
            serial=$(file_serial "$vm" "$file") || die "cannot read $vm's $file.crt"
            [[ $shown != "$serial" ]] || break
            ((tries > 1)) || die "$vm:$port still shows the certificate $shown: its files have $serial"
            sleep 10
        done
    done < <(
        for vm in "$VM_A" "$VM_B" "$VM_W"; do printf '%s\n' "$vm $META_PORT meta-pki/meta" "$vm 2379 pki/etcd" "$vm 2380 pki/etcd"; done
        for vm in "$VM_A" "$VM_B" "$VM_C"; do echo "$vm $NODE_PORT pki/io"; done
    )
}

expired_on_c() { vssh "$VM_C" "sudo journalctl -u flaminio-node --since=@$begun --no-pager -o cat | grep 'certificate' | tail -1 | grep -F 'certificate expired: '" </dev/null >/dev/null; }

# The TLS error of the expired pair, at either end of a session to or from fl-c since the time in
# `since`, by each VM's clock. rustls 0.23.49: the side that verifies says the first text, the other the second. A
# partition alone gives neither.
declare -A since=()
refused_sessions() {
    local vm peer to tls='(invalid peer certificate: certificate expired|received fatal alert: CertificateExpired)'
    for vm in "$VM_A" "$VM_B" "$VM_C"; do
        peer="${VM_C_WG//./\\.}:" to=$VM_C
        [[ $vm != "$VM_C" ]] || { peer="" to="[^ ]+"; }
        ! vssh "$vm" "sudo journalctl -u flaminio-node --since=@${since[$vm]} --no-pager -o cat" </dev/null |
            grep -E "(flaminio-net: session from $peer.*|flaminio-node: .*: session to $to (lost|failed): .*)$tls" >>"$logs/refused-sessions" || return 0
    done
    return 1
}
ask_from_c() { AS=io metactl "$VM_C" "$VM_A" tombstones "$VM_C" </dev/null 2>&1; }

expire() {
    local before out rc=0 dev vm
    volume=$run-c
    log "$volume: a volume with a replica on $VM_C, for its sessions"
    admin create "$volume" 1G 3 1 256M "$VM_A" </dev/null >/dev/null
    admin get "$volume" </dev/null | jq -e --arg c "$VM_C" "all(.volume.chunks[]; $chunk_replica_nodes | index(\$c) != null)" >/dev/null ||
        die "$volume has no replica on $VM_C"
    export VOL=$volume
    cmd_vol attach a </dev/null >/dev/null
    dev=$(node_device "$VM_A" "$volume" </dev/null)
    write_load "$VM_A" "$dev" 7410 1G "/tmp/rotation-$volume" </dev/null || die "the load on $volume failed"
    wait_isr_full
    # The client as it is now, so that a refusal later is not an old binary's.
    meta_build
    vssh "$VM_C" 'f=$(mktemp) && cat >"$f" && sudo install -m 755 "$f" /usr/local/bin/flaminio-meta; rc=$?; rm -f "$f"; exit $rc' <"$LOCAL_STATE_DIR/bin/flaminio-meta"
    out=$(ask_from_c) || die "$VM_C cannot ask the metadata service even before its pair expires: $out"
    before=$(state) || die "cannot read what runs"

    stop_renewing
    start_renewing a b w
    log "the renewal leaves $VM_C out: waiting for its pairs to expire"
    wait_for "$VM_C's node to say that its pair expired" $((short_s + 900)) expired_on_c
    sleep 60
    write_load "$VM_A" "$dev" 7411 1G "/tmp/rotation-$volume-expired" </dev/null || die "the load on $volume failed once $VM_C's pair expired"
    [[ $(vol_degraded </dev/null) == 0 ]] || die "$VM_C left an ISR of $volume when its pair expired, before any new session"
    log "$VM_C's pair expired: its open sessions go on"

    for vm in "$VM_A" "$VM_B" "$VM_C"; do
        since[$vm]=$(vssh "$vm" date +%s </dev/null)
        [[ ${since[$vm]} =~ ^[0-9]+$ ]] || die "$vm does not tell its time"
    done
    run_on_vm "$VM_C" "$SCRIPTS/guest/partition.sh" on </dev/null >/dev/null
    sleep "$HOLD"
    heal "$VM_C"
    wait_for "a session of $VM_C to be refused for its expired certificate" 300 refused_sessions
    log "refused: $(tail -1 "$logs/refused-sessions")"
    out=$(ask_from_c) || rc=$?
    [[ $rc != 0 && $out == *"expired certificate"* ]] || die "$VM_C's expired pair was not refused by the metadata service for its expiry (exit $rc): $out"
    log "refused by the metadata service: expired certificate"

    CERT_LIFE=$short "$SCRIPTS/lab.sh" pki renew c >>"$logs/renew.log" 2>&1 </dev/null || die "renewing $VM_C failed: $(tail -2 "$logs/renew.log")"
    wait_isr_full 900
    out=$(ask_from_c) || die "$VM_C cannot ask the metadata service once it is renewed: $out"
    same_since "$before" "while $VM_C's pairs expired and were renewed"
    log "one renewal later $VM_C is in every ISR of $volume, with no restart"
    stop_renewing
    start_renewing
    delete_expiry_volume
    volume=""
}

# --- Before anything is changed ---

(($# == 0)) || die "usage: HOURS=6 CERT_LIFE=30m EVERY=2m [EXPIRE=c] rotation.sh"
[[ $HOURS =~ ^[1-9][0-9]{0,2}$ ]] || die "HOURS must be 1 to 999, not '$HOURS'"
[[ $HOLD =~ ^[1-9][0-9]{0,2}$ ]] || die "HOLD must be 1 to 999 seconds, not '$HOLD'"
[[ -z $EXPIRE || $EXPIRE == c ]] || die "EXPIRE must be c or empty, not '$EXPIRE'"
short_s=$(seconds "$short") || die "CERT_LIFE must be <n>m or <n>h, not '$short'"
every_s=$(seconds "$every") || die "EVERY must be <n>m or <n>h, not '$every'"
((short_s >= 600)) || die "CERT_LIFE must be 10m or more, not '$short'"
((HOURS >= 5)) || die "HOURS must be 5 or more: four hours begin with a fault"
# A pair is renewed by half its life, at the first pass after that; and before it expires.
((every_s * 4 <= short_s)) || die "EVERY=$every is too rare for a life of $short: a quarter of it at most"
((HOURS * 3600 >= 12 * (short_s / 2 + every_s))) || die "$HOURS hours are too few for ten renewals of a life of $short"
[[ -f $LOCAL_STATE_DIR/$VM_C/created ]] || die "no $VM_C: make data-node-up"
! demo_active || die "the demo is active: its controller's Secret is not renewed"
admin get "$VOL" </dev/null >/dev/null || die "no volume $VOL for node-fault and partition-test (make vol-create)"
for vm in "$VM_A" "$VM_B" "$VM_W"; do
    vssh "$vm" "systemctl cat flaminio-meta | grep -qF -- '--tls-cert /etc/flaminio/meta-pki/meta.crt'" </dev/null ||
        die "$vm: flaminio-meta does not read its pair from /etc/flaminio/meta-pki: make pki-issue, then make meta-up"
done
out=$(kubectl_w get daemonset -n flaminio-system flaminio-csi-node --ignore-not-found -o json </dev/null) || die "cannot ask Kubernetes for the CSI driver"
[[ $out == *'"/etc/flaminio/agent-pki"'* ]] || die "no CSI driver that reads /etc/flaminio/agent-pki: make csi-deploy"
for name in "$ns" flaminio-test flaminio-test-block; do
    out=$(kubectl_w get namespace "$name" --ignore-not-found -o name </dev/null) || die "cannot ask Kubernetes for its namespaces"
    [[ -z $out ]] || die "the namespace $name exists: delete it first"
done
mkdir -p "$logs"

exec 3>&2
trap interrupted HUP INT TERM PIPE
trap restore EXIT
ensure_nodes </dev/null
ensure_node_c </dev/null

log "issuing every pair again, for $CERT_DAYS days: every process must pick its own up"
begun=$(($(date +%s) - 60))
issue_all
wait_current

log "$HOURS hours with a life of $short, renewed every $every (logs: $logs)"
begun=$(($(date +%s) - 60))
issue_all "$short"
start_renewing
made_ns=1
manifest | vssh "$VM_W" "$KUBECTL_W apply -f -" >/dev/null
wait_for "the pod's volume" 300 find_pod_volume
start_pod

rotate
check_rotated
log "every process picked up ten renewals or more, and every listener shows a certificate younger than $short"
[[ -z $EXPIRE ]] || expire
check_pod "by the end"

# 30 days again, with the renewal itself, and no restart for that either.
stop_renewing
before=$(state) || die "cannot read what runs"
CERT_LIFE="" EVERY="" FORCE=1 "$SCRIPTS/lab.sh" pki renew >>"$logs/renew.log" 2>&1 </dev/null || die "renewing for $CERT_DAYS days failed: $(tail -2 "$logs/renew.log")"
wait_current
same_since "$before" "while every pair went back to $CERT_DAYS days"
delete_namespace
made_ns=0
trap - EXIT HUP INT TERM PIPE
log "OK: certificates of $short rotated for $HOURS hours with no restart${EXPIRE:+, and $VM_C came back from an expired one}; they last $CERT_DAYS days again"
