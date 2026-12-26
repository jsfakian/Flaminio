#!/usr/bin/env bash
# Checks scripts/checks/csi-expand.sh offline (docs/issues/70, S9): what it refuses before it changes anything, its
# steps, what each failure says, and what it undoes and deletes then. The check and lab.sh run whole, with a fake ssh
# whose kubectl and flaminio-meta keep a small cluster in files. The commands for the pod run here, on files that
# stand for its device and its /data, at a 64th of their size. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "csi-expand-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v jq >/dev/null || {
    echo "csi-expand-test: needs jq"
    exit 1
}
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
unset CSI_TEST_NODES ENV_VARS AS SSH_IDENTITY VM_A VM_B VM_W
mkdir "$t/bin"
what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    touch "$t/failed"
}

# --- The fakes ---

# Time passes faster here. A namespace that comes late does so in the 15 s between the restore's two passes.
cat >"$t/env" <<'ENV'
sleep() {
    [[ $1 != 15 || ! -e ${STATE:-}/owner.new ]] || mv "$STATE/owner.new" "$STATE/owner"
    command sleep 0.01
    SECONDS=$((SECONDS + $1))
}
ENV
stub() {
    { echo '#!/usr/bin/env bash'; cat; } >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
stub ip <<<""
# shellcheck disable=SC2016 # expanded by the stub
stub ssh <<<'exec bash -c "${*: -1}"'
# shellcheck disable=SC2016
stub sudo <<<'cmd=${1##*/}; shift; exec "$cmd" "$@"'
# The knobs, files of the case. A growth, a pod's start and so on is counted where it says so.
#   owner, no-resizer, no-expansion, cordoned/NODE, volumes/ID    what there is before the run
#   taken                  somebody else makes the namespace just before the check does
#   flag-off, old, deaf    this metadata instance (fl-a, fl-b, fl-w) refuses expansions, does not know them, or
#                          deletes nothing; same-size: it answers and grows nothing
#   no-grow=MODE           the claim does not grow
#   old-size=MODE, fs=MODE the device, or the filesystem, keeps its size, though the node says that the claim has grown
#   no-node-grow=MODE      the node does not answer that the claim has grown
#   no-pod=MODE.N          the pod's Nth start of that mode fails
#   damage=MODE.N.NAME     that start finds the old or added data damaged
#   stays                  the pod starts on the cordoned node
#   attached               the volume is never detached
#   volume-stays           the volume outlives its claim
#   at=MODE.N COMMAND      COMMAND, in the case's directory, once the pod has started for the Nth time in that mode
#   no-sum                 the pod's sha256sum prints nothing
#   lost                   the metadata service does not answer for the claim's volume once the claim is gone
#   tombstone              a node still has a copy of the claim's volume after its deletion
#   not-ready              the node rhythm is not Ready; no-controller: no CSI controller is
#   int=PATTERN            a Ctrl-C comes during the first such call
#   late                   the namespace is made only after the call for it was cut off
cat >"$t/world.sh" <<'WORLD'
: "${STATE:?}"
cd "$STATE" || exit 9
rec() {
    echo "$*" >>calls
    if [[ -e int && $* =~ $(<int) ]]; then
        rm int
        kill -INT "$(<pid)" || touch unsent
    fi
}
knob() { [[ -e $1 && $(<"$1") == "$2" ]]; }
WORLD
stub flaminio-meta <<'META'
. "$BIN/../world.sh"
vm=fl-a
case $2 in 10.77.0.2:*) vm=fl-b ;; 10.77.0.3:*) vm=fl-w ;; esac
while [[ $1 == --* ]]; do shift 2; done
rec "meta $vm $*"
rpc() { echo "flaminio-meta: rpc error: code = $1 desc = $2" >&2; exit 1; }
show() { jq -n --arg v "$1" --arg s "$(<"volumes/$1")" --argjson c "$2" '{volume: {id: $v, sizeBytes: $s, chunks: [range($c) | {}]}}'; }
case $1 in
    volumes) ls volumes | jq -Rn '{ids: [inputs]}' ;;
    tombstones) if [[ -e tombstone ]]; then echo '{"tombstones": [{"volume": "pvc-1"}]}'; else echo '{}'; fi ;;
    get) [[ ! -e lost || -e claim ]] || rpc Unavailable "no leader"; [[ -e volumes/$2 ]] || rpc NotFound "no $2"; show "$2" 1 ;;
    create) [[ $3 == 1M && $4 == 1 && $6 == 1M ]] || exit 9; echo 1048576 >"volumes/$2"; show "$2" 1 ;;
    expand)
        ! knob flag-off "$vm" || rpc FailedPrecondition "volume expansion is off: run flaminio-meta serve with --volume-expansion"
        ! knob old "$vm" || rpc Unimplemented "unknown method ExpandVolume"
        [[ $3 == 2M ]] || exit 9
        knob same-size "$vm" || echo 2097152 >"volumes/$2"
        show "$2" 2 ;;
    delete) ! knob deaf "$vm" || rpc Unavailable "no leader"; [[ -e volumes/$2 ]] || rpc NotFound "no $2"; rm "volumes/$2" ;;
    *) exit 9 ;;
esac
META
stub kubectl <<'KUBECTL'
. "$BIN/../world.sh"
shift # --kubeconfig
rec "kubectl $*"
mode=$(cat mode 2>/dev/null)
gib=$((1 << 30))
named() { [[ " $* " == *" -n flaminio-test "* ]] || { echo "no namespace given: $*" >&2; exit 9; }; }
# The pod starts, where it may: its volume is attached with the size that is committed.
start() {
    local node start size
    start=$(($(cat "starts.$mode" 2>/dev/null || echo 0) + 1))
    echo "$start" >"starts.$mode"
    for node in $(<nodes); do [[ -e cordoned/$node && ! -e stays ]] || break; done
    echo "$node" >pod
    echo "$node" >>"ran.$mode"
    size=$(<volumes/pvc-1)
    ! knob old-size "$mode" || size=$((4 * gib))
    echo "$size" >device-size
    echo "$((size / 512))" >sys/259:7/size
    if ((start == 1)); then
        if [[ $mode == ext4 ]]; then head -c 4194304 /dev/urandom >data/blob; fi
        echo $((4 * gib)) >fs-size
    fi
    knob fs "$mode" || echo "$size" >fs-size
    if knob damage "$mode.$start.old"; then printf XXXX | dd of="$([[ $mode == ext4 ]] && echo data/blob || echo device)" bs=1 seek=70000 conv=notrunc 2>/dev/null; fi
    if knob damage "$mode.$start.added"; then printf XXXX | dd of="$([[ $mode == ext4 ]] && echo data/added || echo device)" bs=1 seek="$([[ $mode == ext4 ]] && echo 70000 || echo $((64 * 1048576 + 70000)))" conv=notrunc 2>/dev/null; fi
    if [[ $(<claim) == 6 ]] && ! knob no-node-grow "$mode"; then echo 6 >claim-status; fi
    ! knob no-pod "$mode.$start" || touch crash
    touch attached.now
    if [[ -e at && $(<at) == "$mode.$start "* ]]; then eval "$(cut -d' ' -f2- at)"; fi
}
stop() { rm -f pod crash; [[ -e attached ]] || rm -f attached.now; }
drop() { # everything in the namespace
    stop
    rm -f owner claim claim-status mode attached.now data/* device
    [[ -e volume-stays ]] || rm -f volumes/pvc-1
}
case "$1 $2" in
    "get node") jq -n --argjson c "$([[ -e cordoned/$3 ]] && echo true || echo false)" --arg r "$([[ -e not-ready && $3 == rhythm ]] && echo Unknown || echo True)" \
        '{spec: {unschedulable: $c}, status: {conditions: [{type: "Ready", status: $r}]}}' ;;
    "get namespace")
        [[ $3 == flaminio-test && $4 == --ignore-not-found ]] || exit 9
        [[ -e owner ]] || exit 0
        if [[ $6 == name ]]; then echo namespace/flaminio-test; else jq -n --arg o "$(<owner)" '{metadata: {labels: {"flaminio.io/csi-expand": $o}}}'; fi ;;
    "get deployment") jq -n --arg c "$([[ -e no-resizer ]] && echo csi-attacher || echo csi-resizer)" --argjson r "$([[ -e no-controller ]] && echo 0 || echo 1)" '{status: {readyReplicas: $r}, spec: {template: {spec: {containers: [{name: $c}]}}}}' ;;
    "get storageclass") [[ -e no-expansion ]] || echo true ;;
    "create -f")
        json=$(cat)
        [[ ! -e taken ]] || echo >owner
        [[ $(jq -r '.kind + .metadata.name' <<<"$json") == Namespaceflaminio-test && ! -e owner ]] || exit 1
        jq -r '.metadata.labels["flaminio.io/csi-expand"]' <<<"$json" >owner.new
        [[ ! -e late ]] || exit 1
        mv owner.new owner ;;
    "apply -f")
        yaml=$(cat)
        grep -q "volumeMode: Block" <<<"$yaml" && echo block >mode || echo ext4 >mode
        mode=$(<mode)
        grep -oE 'values: \[[^]]*\]' <<<"$yaml" | sed 's/.*\[\(.*\)\]/\1/' >nodes
        grep -q "storage: 4Gi" <<<"$yaml" || exit 9
        echo $((4 * gib)) >volumes/pvc-1
        echo 4 | tee claim >claim-status
        echo 4 >pv
        start ;;
    "get pod")
        named "$@"
        [[ -e pod ]] || { echo NotFound >&2; exit 1; }
        if [[ $* == *nodeName* ]]; then cat pod; else jq -n --arg r "$([[ -e crash ]] && echo False || echo True)" '{metadata: {}, status: {conditions: [{type: "Ready", status: $r}]}}'; fi ;;
    "describe pod") echo "Back-off restarting failed container" ;;
    "logs -n") echo "CORRUPT on somewhere" ;;
    "get pvc") named "$@"; [[ -e claim ]] || exit 1; if [[ $* == *volumeName* ]]; then echo pvc-1; else echo "$(<claim-status)Gi"; fi ;;
    "get pv") [[ $3 == pvc-1 ]] || exit 1; if [[ $* == *volumeHandle* ]]; then echo pvc-1; else echo "$(<pv)Gi"; fi ;;
    "get volumeattachments") if [[ -e attached.now ]]; then echo '{"items": [{"spec": {"source": {"persistentVolumeName": "pvc-1"}}}]}'; else echo '{"items": []}'; fi ;;
    "get events") jq -n '{items: [{message: "resizing failed", lastTimestamp: "2"}, {message: "waiting", lastTimestamp: "1"}]}' ;;
    "scale statefulset") named "$@"; if [[ ${*: -1} == --replicas=0 ]]; then stop; else start; fi ;;
    "patch pvc")
        named "$@"
        [[ ! -e attached.now ]] || { echo "grown while it was attached" >>wrong; exit 1; }
        jq -r .spec.resources.requests.storage <<<"${*: -1}" | sed 's/Gi$//' >claim
        knob no-grow "$mode" || { cat claim >pv; echo $(($(<claim) * gib)) >volumes/pvc-1; } ;;
    "cordon "*) touch "cordoned/$2" ;;
    "uncordon "*) rm -f "cordoned/$2" ;;
    "delete pod") named "$@"; stop; start ;;
    "delete namespace") [[ $3 == flaminio-test ]] || exit 9; drop ;;
    "exec -n")
        named "$@"
        [[ -e pod && ! -e crash && "$5 $6 $7" == "-- sh -c" ]] || exit 1
        # At a 64th: a MiB is 16 KiB.
        script=$(sed "s#/tmp/#$STATE/tmp/#g; s#/data/#$STATE/data/#g; s#/dev/flaminio#$STATE/device#g; s#/proc/self/mountinfo#$STATE/mountinfo#g; s#/sys/dev/block#$STATE/sys#g" <<<"$8")
        PATH="$BIN/pod:$PATH" sh -c "$script" ;;
    *) echo "kubectl stub: $*" >&2; exit 9 ;;
esac
KUBECTL
# In the pod.
mkdir "$t/bin/pod"
stub pod/blockdev <<<'cat "$STATE/device-size"'
stub pod/head <<<'[[ $1 == -c ]] || exit 9; exec /usr/bin/env -i PATH=/usr/bin:/bin head -c $(($2 / 64)) "$3"'
stub pod/df <<<'echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
size=$(($(cat "$STATE/fs-size") / 1024 * 98 / 100)) used=262144
echo "/dev/ublkb7 $size $used $((size - used)) 7% /data"'
stub pod/sync <<<''
stub pod/sha256sum <<<'[[ -e $STATE/no-sum ]] || PATH=/usr/bin:/bin exec sha256sum "$@"'
stub pod/dd <<'DD'
args=()
for a; do
    case $a in bs=1M) a=bs=16384 ;; iflag=direct | oflag=direct) continue ;; conv=*) a=conv=notrunc ;; esac
    args+=("$a")
done
PATH=/usr/bin:/bin exec dd "${args[@]}"
DD

# check WHAT RC [KNOB[=VALUE]...]: a run with these knobs exits RC.
check() {
    local knob want=$2
    what=$1 s=$(mktemp -d "$t/case.XXXXXX")
    shift 2
    mkdir -p "$s/volumes" "$s/cordoned" "$s/data" "$s/tmp" "$s/sys/259:7"
    echo "36 25 0:29 / /tmp rw - tmpfs tmpfs rw
37 25 259:7 / /data rw - ext4 /proc/self/fd/3 rw" >"$s/mountinfo"
    touch "$s/calls" "$s/volumes/other"
    for knob; do if [[ $knob == *=* ]]; then echo "${knob#*=}" >"$s/${knob%%=*}"; else echo x >"$s/$knob"; fi; done
    rc=0
    # timeout also undoes an ignored SIGINT, which bash could not trap.
    env "PATH=$t/bin:$PATH" "BIN=$t/bin" "BASH_ENV=$t/env" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" "CSI_TEST_NODES=${nodes-rhythm rhythm-backup}" \
        timeout 60 bash -c 'echo $$ >"$STATE/pid"; exec "$0"' "$scripts/checks/csi-expand.sh" >"$s/out" 2>"$s/err" || rc=$?
    [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -2 "$s/err")"
    [[ ! -e $s/int && ! -e $s/unsent ]] || fail "the Ctrl-C did not arrive"
    [[ ! -e $s/wrong ]] || fail "$(<"$s/wrong")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    unsaid "restoring"
    uncalled "^kubectl (create|apply|delete|cordon|uncordon|scale|patch|exec)|^meta fl-. (create|expand|delete)"
}
# No cordon, no namespace, and of the volumes only the one that was there.
clean() {
    [[ -z $(ls "$s/cordoned") ]] || fail "still cordoned: $(ls "$s/cordoned")"
    [[ ! -e $s/owner ]] || fail "the namespace is left"
    [[ $(ls "$s/volumes") == other ]] || fail "volumes: $(ls -m "$s/volumes")"
    unsaid "not undone"
}
restored() {
    said "restored: no cordon"
    clean
}

# The groups run at the same time: each run takes a second or two.

# --- Refusals, and the whole check ---

(
for nodes in "" "rhythm" "rhythm rhythm" 'rhythm a;id'; do
    check "CSI_TEST_NODES='$nodes'" 1
    refused CSI_TEST_NODES
done
unset nodes
check "a node that somebody cordoned" 1 cordoned/rhythm-backup
refused "rhythm-backup must be Ready and not cordoned"
[[ -e $s/cordoned/rhythm-backup ]] || fail "it was uncordoned"
check "a node that is not Ready" 1 not-ready
refused "rhythm must be Ready and not cordoned"
check "no CSI controller that runs" 1 no-controller
refused "no CSI controller with a resizer is ready"
check "a namespace that is not its own" 1 owner=
refused "this run did not make it"
[[ -e $s/owner ]] || fail "it was deleted"
check "a probe of an earlier run" 1 volumes/csi-expand-probe-fl-a-1-2
refused "volumes of another run of this check exist: csi-expand-probe-fl-a-1-2"
check "no resizer" 1 no-resizer
refused "no CSI controller with a resizer"
check "a StorageClass without expansion" 1 no-expansion
refused "allows no expansion"

check "all is well" 0
said "OK: a block and an ext4 claim grew"
unsaid restoring
clean
[[ $(<"$s/ran.block") == $'rhythm\nrhythm\nrhythm-backup' && $(<"$s/ran.ext4") == "$(<"$s/ran.block")" ]] || fail "the pods ran on: $(paste -sd" " "$s/ran.block" "$s/ran.ext4")"
# Through each instance, each with an id of its own.
for vm in fl-a fl-b fl-w; do
    ids=$(grep -E "^meta $vm (create|expand|delete) " "$s/calls" | cut -d' ' -f3,4 | paste -sd' ' -)
    id=$(cut -d' ' -f2 <<<"$ids")
    [[ $id =~ ^csi-expand-probe-$vm-[0-9]+-[0-9a-f]{8}$ && $ids == "create $id expand $id delete $id" ]] || fail "the probe through $vm: $ids"
done
# Past the page cache.
[[ $(grep -c "dd if=/dev/flaminio .*iflag=direct" "$s/calls") == 5 && $(grep -c "of=/dev/flaminio .*oflag=direct" "$s/calls") == 2 ]] || fail "the device's reads and writes"
called "^kubectl patch pvc -n flaminio-test data-data-0 .*\"storage\":\"6Gi\""
called "head -c $(((4194304 * 98 / 100 - 262144 + 65536) * 1024)) /dev/urandom >/data/added"
) &

# --- The probes ---

(
check "the flag is off on one instance" 1 flag-off=fl-w
said "the metadata service on fl-w grew no volume: "
said "volume expansion is off"
said "make meta-flags VOLUME_EXPANSION=1"
called "^meta fl-. delete csi-expand-probe-fl-w-"
uncalled "^kubectl create"
restored
check "an older instance" 1 old=fl-b
said "the metadata service on fl-b grew no volume: "
uncalled "^meta fl-w create"
restored
check "an instance that grows nothing" 1 same-size=fl-a
said "the metadata service on fl-a did not grow"
restored
check "an instance that deletes nothing" 1 deaf=fl-a
said "the metadata service on fl-a did not delete csi-expand-probe-fl-a-"
called "^meta fl-b delete csi-expand-probe-fl-a-"
restored
) &

# --- Failures ---

for mode in block ext4; do (
    check "$mode: the claim does not grow" 1 no-grow=$mode
    said "the claim did not grow ($mode): resizing failed"
    restored
    check "$mode: the device keeps its size" 1 old-size=$mode
    said "the device has 4294967296 bytes after the growth, not 6442450944 ($mode)"
    restored
    check "$mode: the node does not grow the claim" 1 no-node-grow=$mode
    said "the node did not grow the claim ($mode)"
    restored
    for start in 1 2 3; do
        check "$mode: start $start of the pod fails" 1 no-pod=$mode.$start
        said "the pod did not start ($mode"
        said "Its log ends: CORRUPT"
        [[ $(grep -c "Back-off restarting" "$s/err") == 1 ]] || fail "the pod's description is not there once"
        restored
    done
    check "$mode: old data damaged by the growth" 1 damage=$mode.2.old
    said "the old data is DAMAGED after the growth ($mode)"
    restored
    for name in old added; do
        check "$mode: $name data damaged on the other node" 1 damage=$mode.3.$name
        said "the $name data is DAMAGED after the move ($mode)"
        restored
    done
) & done
(
check "the filesystem keeps its size" 1 fs=ext4
said "the filesystem did not grow with its device"
restored
) &
(
check "the filesystem shrinks in the move" 1 "at=ext4.3 echo 5368709120 >fs-size"
said "the filesystem has another size after the move"
restored
check "the device shrinks in the move" 1 "at=block.3 echo 4294967296 >device-size"
said "the device has 4294967296 bytes after the move"
restored
check "the volume's record keeps its size" 1 "at=block.2 echo 4294967296 >volumes/pvc-1"
said "pvc-1 has 4294967296 bytes in its record after the growth"
restored
check "a pod on a third node" 1 "at=block.1 echo fl-a >pod"
said "the pod runs on 'fl-a', not on one of CSI_TEST_NODES"
restored
check "a node that somebody cordons before the move" 1 "at=block.2 touch cordoned/rhythm"
said "rhythm was cordoned meanwhile"
said "restored: no cordon"
uncalled "^kubectl (un)?cordon"
[[ -e $s/cordoned/rhythm ]] || fail "it was uncordoned"
check "a copy that outlives the claim's volume" 1 tombstone
said "not undone: the claim's volume pvc-1 is not gone"
check "a volume of which nothing is known" 1 lost
said "not undone: the claim's volume pvc-1 is not gone"
check "a claim that has another size from the start" 1 "at=block.1 echo 5368709120 >device-size"
said "the device has 5368709120 bytes before the growth"
restored
check "data without a sum" 1 no-sum
said "the old data was not written (block)"
restored
check "data that cannot be read" 1 "at=block.2 touch no-sum"
said "the old data cannot be read after the growth (block)"
restored
) &
(
check "a volume that is never detached" 1 attached
said "waiting for pvc-1 to be detached"
uncalled "^kubectl patch"
restored
check "a pod that does not move" 1 stays
said "the pod did not move off rhythm"
restored
check "a namespace that somebody makes meanwhile" 1 taken
said "cannot create the namespace"
said "restored: no cordon"
uncalled "^kubectl (apply|delete namespace|get pvc)"
[[ -e $s/owner ]] || fail "it was deleted"
check "a volume that outlives its claim" 1 volume-stays
said "not undone: the claim's volume pvc-1 is not gone"
[[ -z $(ls "$s/cordoned") && ! -e $s/owner ]] || fail "the rest was not undone"
) &

# --- A Ctrl-C ---

(
for at in "^meta fl-b create" "^kubectl create" "^kubectl apply" "^kubectl patch" "^kubectl cordon" "^kubectl delete pod" "^kubectl uncordon" "^kubectl exec" "^kubectl delete namespace"; do
    check "a Ctrl-C at '$at'" 1 "int=$at"
    restored
    [[ $(grep -c "restoring after a failure" "$s/err") == 1 ]] || fail "not one restore"
done
check "a Ctrl-C before the claim's volume is known, which outlives the claim" 1 "int=^kubectl apply" volume-stays
said "not undone: the claim's volume pvc-1 is not gone"
check "a Ctrl-C, and the namespace is made after it" 1 "int=^kubectl create" late
[[ ! -e $s/owner.new ]] || fail "the namespace was never made"
restored
) &
wait
[[ ! -e $t/failed ]] || exit 1
echo "csi-expand-test: ok"
