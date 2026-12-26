#!/usr/bin/env bash
# Checks scripts/checks/qos-check.sh offline (docs/issues/75, S4, S5): what it refuses before it changes anything, its
# steps, what each failure says, and what it undoes and deletes then. The check and lab.sh run whole, with a fake ssh
# whose kubectl and flaminio-meta keep a small cluster in files. The script of deploy/lab/qos-check.yaml's pod runs
# here, with a fake fio, whose results a case sets: no case measures time. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "qos-check-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v jq >/dev/null || {
    echo "qos-check-test: needs jq"
    exit 1
}
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
unset CSI_TEST_NODES ENV_VARS AS SSH_IDENTITY VM_A VM_B VM_W PHYS_A PHYS_B PHYS_A_GUARD FIO_VERSION
mkdir -p "$t/bin/pod"
what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    touch "$t/failed"
}

# --- The fakes ---

# Time passes faster here. What comes late does so in the 15 s between the restore's two passes.
cat >"$t/env" <<'ENV'
sleep() {
    [[ $1 != 15 || ! -e ${STATE:-}/late ]] || { rm "$STATE/late"; touch "$STATE/namespace" "$STATE/class"; }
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
stub ssh <<<'export AT=${*: -2:1} HOME=$STATE/home; [[ $* != *"cat ~/fio-static/"* || ! -e $STATE/no-copy ]] || exit 1; exec bash -c "${*: -1}"'
# shellcheck disable=SC2016
stub sudo <<<'cmd=${1##*/}; shift; exec "$cmd" "$@"'
# The knobs, files of the case:
#   leftover, volumes/ID     what there is before the run
#   not-ready=NODE, cordoned=NODE, no-controller; no-list, no-volumes: they cannot be listed
#   panic=N, no-panic, no-journal, no-facts, bad-facts   what the node says of kernel.hung_task_panic, its log, time and kernel
#   off, old, forgets, deaf  this metadata instance (fl-a, fl-b, fl-w) refuses limits; drops them, which metactl reports,
#                            or an older one does not; or deletes nothing
#   image                    the node has fio's image; no-images, no-import: containerd fails
#   no-build, no-copy, no-crane   fio is not built on fl-a, or not copied; or its image is not made
#   other-limits, no-get     the claim's volume has other limits, or cannot be read
#   read, write              ERROR REQUESTS BYTES MS LONGEST_NS of fio's job; empty: no JSON
#   fio-fails, pending       fio, or the pod's start, fails; no-logs, no-volume: they cannot be read
#   replaced, no-device      another disk under the device's name after fio; or no name
#   kernel=LINE              in the node's log; journal-lost: it cannot be read after fio
#   stuck=KIND               a namespace or storageclass that is not deleted
#   volume-stays, tombstone  the volume, or a copy of it, outlives its claim
#   int=PATTERN              a Ctrl-C comes during the first such call
#   gone=PATTERN             the terminal goes away during it: who writes to it then gets a SIGPIPE
#   no-log                   restore.log cannot be written
#   late                     the namespace and the StorageClass are made only after the call for them was cut off
cat >"$t/world.sh" <<'WORLD'
: "${STATE:?}"
cd "$STATE" || exit 9
rec() {
    echo "$*" >>calls
    if [[ -e int && $* =~ $(<int) ]]; then
        rm int
        kill -INT "$(<pid)" || touch unsent
    fi
    if [[ -e gone && $* =~ $(<gone) ]]; then
        rm gone
        kill -KILL "$(<reader)"
        # Its end of the pipe is closed once it is a zombie, or no more.
        while [[ $(ps -o stat= -p "$(<reader)") == [!Z]* ]]; do command sleep 0.01; done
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
# A volume is a file with its limits. As protojson: no zeros, and 64-bit numbers as strings.
show() {
    jq -n --arg v "$1" --arg q "$(<"volumes/$1")" '($q | split(",")) as $n | {volume: ({id: $v} + if $q == "" then {} else
        {qos: ({iops: $n[0], bytesPerSecond: $n[1], burstIops: $n[2], burstBytes: $n[3]} | with_entries(select(.value != "0")))} end)}'
}
case $1 in
    volumes) [[ ! -e no-volumes ]] || rpc Unavailable "no leader"; ls volumes | jq -Rn '{ids: [inputs]}' ;;
    tombstones) if [[ -e tombstone ]]; then echo '{"tombstones": [{"volume": "pvc-1"}]}'; else echo '{}'; fi ;;
    get) [[ -e volumes/$2 ]] || rpc NotFound "no $2"; [[ ! -e no-get ]] || rpc Unavailable "no leader"; show "$2" ;;
    create)
        [[ $# == 10 && "$3 $4 $5 $6 $7 $8 $9" == "1M 1 1 1M rhythm  " && ${10} == 1,1048576,0,0 ]] || exit 9
        echo "qos-check-${2#qos-probe-"$vm"-}" >run # the run's name, for the other fakes
        ! knob off "$vm" || rpc FailedPrecondition "qos: limits are off on this metadata service"
        echo "${10}" >"volumes/$2"
        if knob old "$vm" || knob forgets "$vm"; then echo >"volumes/$2"; fi
        show "$2"
        ! knob old "$vm" || { echo "flaminio-meta: volume $2 exists with another QoS policy than asked for. If an older metadata instance created it just now: upgrade every instance, then delete it, but only if nothing uses it" >&2; exit 1; } ;;
    delete) ! { knob deaf "$vm" || knob deaf all; } || rpc Unavailable "no leader"; [[ -e volumes/$2 ]] || rpc NotFound "no $2"; rm "volumes/$2" ;;
    *) exit 9 ;;
esac
META
stub kubectl <<'KUBECTL'
. "$BIN/../world.sh"
shift # --kubeconfig
rec "kubectl $*"
named() { [[ -e namespace && " $* " == *" -n $(<run) "* ]] || { echo "not in the run's namespace: $*" >&2; exit 1; }; }
# there FILE CMD...: as kubectl, an error if there is no such object, unless told to ignore that.
there() { [[ ! -e $1 ]] || return 0; [[ " $* " == *" --ignore-not-found "* ]] && return 1; echo "Error from server (NotFound)" >&2; exit 1; }
field() { sed -n "s/^ *$1: \"\{0,1\}\([^\"]*\)\"\{0,1\}\$/\1/p" manifest; }
case "$1 $2" in
    "get node") jq -n --argjson c "$(knob cordoned "$3" && echo true || echo false)" --arg r "$(knob not-ready "$3" && echo Unknown || echo True)" \
        '{spec: {unschedulable: $c}, status: {conditions: [{type: "Ready", status: $r}]}}' ;;
    "get namespaces,storageclasses") [[ "$3 $4" == "-l flaminio.io/qos-check" ]] || exit 9; [[ ! -e no-list ]] || exit 1; [[ ! -e leftover ]] || cat leftover ;;
    "get deployment") jq -n --argjson r "$([[ -e no-controller ]] && echo 0 || echo 1)" '{status: {readyReplicas: $r}}' ;;
    "apply -f")
        cat >manifest
        [[ ! -e no-log ]] || mkdir "lab/qos-check/$(<run)/restore.log"
        [[ ! -e late ]] || exit 1
        ! grep '{{' manifest >&2 || exit 9
        # Both are of the run, by name and label.
        [[ $(grep -cxE "  name: $(<run)" manifest) == 2 && $(grep -cxF "    flaminio.io/qos-check: $(<run)" manifest) == 2 ]] || exit 9
        grep -qF "nodeSelector: {kubernetes.io/hostname: rhythm}" manifest || exit 9
        touch namespace class
        if [[ -e other-limits ]]; then cat other-limits; else echo "$(field qosIops),$(field qosBytesPerSecond),0,0"; fi >volumes/pvc-1
        echo Pending >phase
        [[ ! -e pending ]] || exit 0
        awk '/^        - \|$/ {on = 1; next} on && !/^          / {exit} on' manifest | sed "s#/sys/dev/block#$STATE/sys#" >pod.sh
        if PATH="$BIN/pod:$PATH" sh -c "$(<pod.sh)" >log 2>&1; then echo Succeeded; else echo Failed; fi >phase ;;
    "get pod") named "$@"; cat phase ;;
    "get events") named "$@"; jq -n '{items: [{message: "no image", lastTimestamp: "2"}, {message: "waiting", lastTimestamp: "1"}]}' ;;
    "logs -n") named "$@"; [[ ! -e no-logs ]] || exit 1; cat log ;;
    "get pvc") named "$@"; [[ ! -e no-volume ]] || exit 1; echo pvc-1 ;;
    "get pv") [[ $3 == pvc-1 ]] && echo pvc-1 ;;
    "delete namespace") [[ $3 == "$(<run)" ]] || exit 9; there namespace "$@" || exit 0; ! knob stuck namespace || exit 1; [[ -e volume-stays ]] || rm -f volumes/pvc-1; rm -f namespace ;;
    "delete storageclass") [[ $3 == "$(<run)" ]] || exit 9; there class "$@" || exit 0; ! knob stuck storageclass || exit 1; rm -f class ;;
    *) echo "kubectl stub: $*" >&2; exit 9 ;;
esac
KUBECTL
# On the first node.
stub sysctl <<'SYSCTL'
. "$BIN/../world.sh"
[[ $AT == rhythm && ! -e no-panic ]] || exit 1
if [[ -e panic ]]; then cat panic; else echo 0; fi
SYSCTL
stub date <<'DATE'
[[ ${AT:-} == rhythm && $* == +%s ]] || PATH=/usr/bin:/bin exec date "$@"
. "$BIN/../world.sh"
if [[ -e bad-facts ]]; then echo soon; else echo 1766700000; fi
DATE
stub uname <<'UNAME'
[[ ${AT:-} == rhythm && $* == -r ]] || PATH=/usr/bin:/bin exec uname "$@"
. "$BIN/../world.sh"
[[ ! -e no-facts ]] && echo 6.8.0-fake
UNAME
stub journalctl <<'JOURNAL'
. "$BIN/../world.sh"
rec "journalctl $*"
[[ $AT == rhythm ]] || exit 9
case "$*" in
    --sync) ;;
    "-k -n 1") [[ ! -e no-journal ]] || exit 1 ;;
    "-k --since=@1766700000 "*) [[ ! -e journal-lost ]] || exit 1; echo "something else"; [[ ! -e kernel ]] || cat kernel ;;
    *) exit 9 ;;
esac
JOURNAL
stub docker <<'DOCKER'
case $1-${2:-} in
    ps--q) echo id1 ;;
    ps-*) echo "app Up" ;;
    inspect-*) echo "/app id1 running then 0" ;;
esac
DOCKER
stub ctr <<'CTR'
. "$BIN/../world.sh"
rec "ctr $AT $*"
[[ $1 != --address ]] || shift 2
tag=docker.io/flaminio/fio:fio-3.41
case "$AT $3 $4" in
    "rhythm images ls") [[ ! -e no-images ]] || exit 1; echo "$tag-other"; [[ ! -e image ]] || echo "$tag" ;;
    "rhythm images import") cat >imported; [[ ! -e no-import ]] || exit 1; touch image ;;
    *" images ls") echo "$tag" ;;
    *" images export") echo "an archive of a VM" ;;
    *) exit 9 ;;
esac
CTR
# In fl-a, where fio is there once it was built.
stub git <<<'exit 1'
stub file <<<'echo "ELF, static"'
# On the workstation: crane, which makes the image of a layer, and names it.
stub go <<'GO'
. "$BIN/../world.sh"
rec "go $*"
[[ -z ${AT:-} && "$1 $3" == "run append" && ! -e no-crane ]] || exit 1
while (($# > 1)); do
    case $1 in -f) layer=$2 ;; -t) tag=$2 ;; -o) out=$2 ;; esac
    shift
done
echo "made here: $tag with $(tar -xOf "$layer" usr/local/bin/fio)" >"$out"
GO
# In the pod. The device is 259:10, which stat prints in hexadecimal.
# shellcheck disable=SC2016
stub pod/stat <<<'[[ $1 == -c && $3 == /dev/flaminio ]] || exit 9; case $2 in %t) echo 103 ;; %T) echo a ;; *) exit 9 ;; esac'
stub pod/fio <<'FIO'
. "$BIN/../world.sh"
rec "fio $*"
for a; do case $a in --rw=*) rw=${a#--rw=} ;; esac; done
rw=${rw#rand}
[[ ! -e fio-fails ]] || { echo "fio: it failed"; exit 1; }
[[ $rw != write || ! -e replaced ]] || echo 43 >sys/259:10/diskseq
echo "fio: a note"
[[ -n $(<"$rw") ]] || exit 0
jq -n --arg d "$rw" --arg r "$(<"$rw")" '($r | split(" ") | map(tonumber? // null)) as $n | {total_ios: 0, io_bytes: 0, runtime: 0, clat_ns: {max: 0}} as $none |
    {jobs: [{error: $n[0], read: $none, write: $none} + {($d): {total_ios: $n[1], io_bytes: $n[2], runtime: $n[3], clat_ns: {max: $n[4]}}}]}'
FIO

# check WHAT RC [KNOB[=VALUE]...]: a run with these knobs exits RC.
check() {
    local knob want=$2
    what=$1 s=$(mktemp -d "$t/case.XXXXXX")
    shift 2
    mkdir -p "$s/lab" "$s/home/fio-static/fio-3.41" "$s/volumes" "$s/disk/ublkb7" "$s/sys"
    ln -s ../disk/ublkb7 "$s/sys/259:10"
    echo 42 >"$s/disk/ublkb7/diskseq"
    echo "0 12050 49356800 60160 900000000" >"$s/read"
    echo "0 154 161480704 154000 64000000000" >"$s/write"
    touch "$s/calls" "$s/volumes/other"
    echo "fio of fl-a" >"$s/home/fio-static/fio-3.41/fio"
    chmod +x "$s/home/fio-static/fio-3.41/fio"
    echo 1 >"$s/home/fio-static/fio-3.41/commit"
    for knob; do if [[ $knob == *=* ]]; then echo "${knob#*=}" >"$s/${knob%%=*}"; else echo x >"$s/$knob"; fi; done
    if [[ -e $s/no-device ]]; then rm "$s/sys/259:10"; fi
    if [[ -e $s/no-build ]]; then rm "$s/home/fio-static/fio-3.41/fio"; fi
    # What is written goes on to a reader, which `gone` ends.
    : >"$s/err"
    mkfifo "$s/pipe"
    cat "$s/pipe" >"$s/err" &
    echo $! >"$s/reader"
    rc=0
    # timeout also undoes an ignored SIGINT, which bash could not trap. Without bash's notice that the reader was killed.
    { env "PATH=$t/bin:$PATH" "BIN=$t/bin" "BASH_ENV=$t/env" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" "CSI_TEST_NODES=${nodes-rhythm rhythm-backup}" \
        timeout 60 bash -c 'echo $$ >"$STATE/pid"; exec "$0" "$@"' "$scripts/checks/qos-check.sh" ${ARG:+"$ARG"} >"$s/out" 2>"$s/pipe" || rc=$?
    wait "$(<"$s/reader")"; } 2>/dev/null
    [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -2 "$s/err")"
    [[ ! -e $s/int && ! -e $s/unsent && ! -e $s/gone ]] || fail "the Ctrl-C, or the loss of the terminal, did not come"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    unsaid "restoring"
    uncalled "^kubectl (apply|delete)|^meta fl-. (create|delete)|^ctr"
}
# Nothing of the run, and of the volumes only the one that was there.
clean() {
    [[ ! -e $s/namespace && ! -e $s/class ]] || fail "the namespace or the StorageClass is left"
    [[ $(ls "$s/volumes") == other ]] || fail "volumes: $(ls -m "$s/volumes")"
    unsaid "not undone"
}
restored() {
    said "restored: no namespace, StorageClass or volume"
    clean
}
fails() { # WHAT MESSAGE [KNOB[=VALUE]...]: the run fails with MESSAGE, and leaves nothing
    check "$1" 1 "${@:3}"
    said "$2"
    unsaid "OK:"
    restored
}

# The groups run at the same time: each run takes a second or two.

# --- Refusals, and the whole check ---

(
nodes=""
check "no CSI_TEST_NODES" 1
refused "CSI_TEST_NODES must name two physical nodes"
for nodes in "rhythm" "rhythm rhythm" 'rhythm a;id'; do
    check "CSI_TEST_NODES='$nodes'" 1
    refused CSI_TEST_NODES
done
nodes="fl-a rhythm"
check "a VM" 1
refused "'fl-a', must be a physical node"
unset nodes
ARG=fl-a check "an argument" 1
refused "usage: CSI_TEST_NODES="
FIO_VERSION='fio-3;id' check "a version of fio that is none" 1
refused "FIO_VERSION must be a tag of fio"
VM_A=fl/a check "a VM's name that no volume can have" 1
said "is not a volume id"
uncalled "^meta .* create"
for node in rhythm rhythm-backup; do
    check "$node is cordoned" 1 cordoned=$node
    refused "the Node $node must be Ready and not cordoned"
    check "$node is not Ready" 1 not-ready=$node
    refused "the Node $node must be Ready and not cordoned"
done
) &
(
check "what another run left" 1 $'leftover=namespace/qos-check-1-2\nstorageclass.storage.k8s.io/qos-check-1-2'
refused "another run of this check left, or still uses: namespace/qos-check-1-2 storageclass.storage.k8s.io/qos-check-1-2"
check "a probe of an earlier run" 1 volumes/qos-probe-fl-a-1-2
refused "volumes of another run of this check exist: qos-probe-fl-a-1-2"
check "Kubernetes does not list what another run left" 1 no-list
refused "cannot ask Kubernetes for what another run left"
check "the metadata service does not list the volumes" 1 no-volumes
refused "cannot list the volumes"
check "no CSI controller that runs" 1 no-controller
refused "no CSI controller is ready"
check "a node that would panic" 1 panic=1
refused "its kernel.hung_task_panic is '1', and must be 0"
check "a node that does not say whether it would panic" 1 no-panic
refused "cannot read kernel.hung_task_panic on rhythm"
check "a kernel's log that cannot be read" 1 no-journal
refused "cannot read the kernel's log on rhythm"
check "a node that does not answer" 1 no-facts
refused "cannot read the time and the kernel of rhythm"
check "a node without the time" 1 bad-facts
refused "the time and the kernel of rhythm cannot be read: 'soon"
) &
(
check "all is well" 0 "lab/fio-image.tar=an old archive"
said "OK: a volume with 200 requests/s and 1 MiB/s kept to both on rhythm (Linux 6.8.0-fake)"
unsaid restoring
clean
# Through each instance, each with an id of its own.
for vm in fl-a fl-b fl-w; do
    ids=$(grep -E "^meta $vm (create|delete) " "$s/calls" | cut -d' ' -f3,4 | paste -sd' ' -)
    id=$(cut -d' ' -f2 <<<"$ids")
    [[ $id =~ ^qos-probe-$vm-[0-9]+-[0-9a-f]{8}$ && $ids == "create $id delete $id" ]] || fail "the probe through $vm: $ids"
done
called "^fio .*--filename=/dev/flaminio --rw=randread --bs=4k --numjobs=32 --time_based --runtime=60 .*--group_reporting .*--ioengine=psync --direct=1"
called "^fio .*--filename=/dev/flaminio --rw=write --bs=1m --numjobs=64 --time_based --runtime=90 .*--group_reporting .*--ioengine=psync --direct=1"
called "^ctr rhythm .* images import -"
# The node takes an archive made here, whatever a VM or an earlier run has.
[[ $(<"$s/imported") == "made here: docker.io/flaminio/fio:fio-3.41 with fio of fl-a" ]] || fail "the node imported '$(<"$s/imported")'"
uncalled "^ctr [^r]"
[[ -z $(find "$s/lab/qos-check" -name 'fio-image.tar' -o -name fio) ]] || fail "the archive or the program is left"
check "a node that has the image" 0 image
uncalled "^ctr .*(export|import)|^go"
check "both jobs at the least that passes, and lines of another device" 0 "read=0 11400 46694400 60000 900000000" \
    "write=0 86 89653248 90000 30000000000" $'kernel=I/O error, dev ublkb70, sector 0\nublkb7: a line of no error'
said "OK:"
check "both jobs at the most that passes" 0 "read=0 12200 49971200 60000 900000000" "write=0 91 95420416 90000 64000000000"
said "OK:"
) &

# --- The probes and the image ---

(
fails "the limits are off on one instance" "the metadata service on fl-w does not take limited volumes: flaminio-meta: rpc error: code = FailedPrecondition" off=fl-w
said "make meta-flags QOS=1"
uncalled "^kubectl apply"
fails "an older instance" "the metadata service on fl-b does not take limited volumes: flaminio-meta: volume qos-probe-fl-b-" old=fl-b
called "^meta fl-. delete qos-probe-fl-b-"
uncalled "^meta fl-w create"
fails "an older instance and an older client" "the metadata service on fl-a did not store the limits of qos-probe-fl-a-" forgets=fl-a
fails "an instance that deletes nothing" "the metadata service on fl-a did not delete qos-probe-fl-a-" deaf=fl-a
called "^meta fl-b delete qos-probe-fl-a-"
check "no instance that deletes" 1 deaf=all
said "not undone: delete qos-probe-fl-a-"
called "^meta fl-w delete qos-probe-fl-a-"
uncalled "^kubectl apply"
unsaid "restored: no namespace"
) &
(
fails "a node whose images cannot be read" "cannot list the images on rhythm" no-images
fails "fio that is not built" "cannot build fio on fl-a" no-build
fails "fio that is not copied" "cannot copy fio from fl-a" no-copy
uncalled "^go"
fails "an image that is not made" "cannot make fio's image" no-crane
uncalled "^ctr rhythm .*import"
fails "an image that is not imported" "rhythm: the import of fio's image failed" no-import
uncalled "^kubectl apply"
) &

# --- Failures ---

(
fails "a pod that does not start" "fio did not end on rhythm" pending
said "no image"
fails "fio fails" "fio failed: DEVICE ublkb7 42" fio-fails
said "fio: it failed"
fails "a pod's log that cannot be read" "fio's log cannot be read" no-logs
check "a volume that is not known" 1 no-volume
said "the claim's volume cannot be read"
clean
) &
(
fails "a volume with other limits" "pvc-1 does not have the limits of its StorageClass: pvc-1,100,1048576,0,0" other-limits=100,1048576,0,0
fails "a volume with a burst" "pvc-1 does not have the limits of its StorageClass" other-limits=200,1048576,0,2097152
fails "a volume without limits" "pvc-1 does not have the limits of its StorageClass: pvc-1,0,0,0,0" other-limits=
fails "a volume that cannot be read" "cannot read pvc-1" no-get
) &
(
fails "reads above the limit" "the reads were faster than their limit: 12201 in 60000 ms" "read=0 12201 49975296 60000 900000000"
fails "reads far below it" "the reads were slower than 95% of their limit: 11399 in 60000 ms" "read=0 11399 46690304 60000 900000000"
fails "reads with an error" "randread-4k-qd32: fio reports the error 5" "read=5 12050 49356800 60160 900000000"
fails "reads that ended early" "randread-4k-qd32: fio ran for 58999 ms, not for 60 s" "read=0 11800 48332800 58999 900000000"
) &
(
fails "writes above the limit" "the writes were faster than their limit: 95420417 bytes" "write=0 92 95420417 90000 64000000000"
fails "writes far below it" "the writes were slower than 95% of their limit: 89653247 bytes" "write=0 85 89653247 90000 64000000000"
fails "writes with an error" "write-1m-qd64: fio reports the error 5" "write=5 154 161480704 154000 64000000000"
fails "writes that ended early" "write-1m-qd64: fio ran for 88999 ms, not for 90 s" "write=0 89 93323264 88999 64000000000"
fails "writes that took too long" "write-1m-qd64: fio ran for 600001 ms, not for 90 s" "write=0 600 629145600 600001 64000000000"
) &
(
fails "no write that waited" "no write waited for 30 s, so the kernel's timeout was not tried: the longest took 29999 ms" "write=0 154 161480704 154000 29999999999"
fails "a job without a result" "write-1m-qd64: fio's result cannot be read: ''" write=
fails "a result without a number" "randread-4k-qd32: fio's result cannot be read: '0 null" "read=0 x 49356800 60160 900000000"
) &
(
fails "a device that was replaced" "the device was replaced under fio: 'ublkb7 42' before, 'ublkb7 43' after" replaced
fails "a device without a name" "the volume's device cannot be read" no-device
fails "an I/O error in the kernel's log" "the kernel of rhythm reports errors of ublkb7: I/O error, dev ublkb7, sector 0" "kernel=I/O error, dev ublkb7, sector 0"
fails "a timeout in the kernel's log" "the kernel of rhythm reports errors of ublkb7" "kernel=ublkb7: request timed out"
fails "a kernel's log that is lost" "cannot read the kernel's log on rhythm" journal-lost
) &

# --- What cannot be undone ---

(
check "a namespace that stays" 1 stuck=namespace
said "not undone: delete the namespace qos-check-"
said "not undone: the claim's volume pvc-1 is not gone"
[[ ! -e $s/class ]] || fail "the StorageClass was not deleted"
check "a StorageClass that stays" 1 stuck=storageclass
said "not undone: delete the StorageClass qos-check-"
[[ ! -e $s/namespace ]] || fail "the namespace was not deleted"
) &
(
check "a volume that outlives its claim" 1 volume-stays
said "not undone: the claim's volume pvc-1 is not gone"
[[ ! -e $s/namespace && ! -e $s/class ]] || fail "the rest was not undone"
check "a copy that outlives the claim's volume" 1 tombstone
said "not undone: the claim's volume pvc-1 is not gone"
) &

# --- A Ctrl-C ---

for ats in "^meta fl-b create|^meta fl-w delete|^ctr rhythm .*import" "^kubectl apply|^fio .*randread|^kubectl get pod" \
    "^kubectl logs|^meta fl-a get|^journalctl --sync" "^kubectl delete namespace|^kubectl delete storageclass"; do (
    IFS='|' read -ra list <<<"$ats"
    for at in "${list[@]}"; do
        fails "a Ctrl-C at '$at'" "restoring after a failure" "int=$at"
        [[ $(grep -c "restoring after a failure" "$s/err") == 1 ]] || fail "not one restore"
    done
) & done
(
fails "a Ctrl-C, and the namespace is made after it" "restoring after a failure" "int=^kubectl apply" late
[[ ! -e $s/late ]] || fail "the namespace was never made"
# The check meets the loss when it says that fio did not end; or, after a call that fails, first in the restore.
for knob in pending late; do
    check "a terminal that goes away ($knob)" 1 "gone=^kubectl apply" $knob
    [[ $(grep -c "restoring after a failure" "$s"/lab/qos-check/*/restore.log) == 1 ]] || fail "not one restore"
    [[ $(grep -c "restored: no namespace" "$s"/lab/qos-check/*/restore.log) == 1 ]] || fail "the restore did not end once"
    clean
done
check "a terminal that goes away, and no log" 1 "gone=^kubectl apply" no-log
clean
called "^meta fl-a get pvc-1" # the step after one that writes
fails "a log that cannot be written" "restoring after a failure" fio-fails no-log
check "a Ctrl-C before the claim's volume is known, which outlives the claim" 1 "int=^kubectl apply" volume-stays
said "not undone: the claim's volume pvc-1 is not gone"
) &
wait
[[ ! -e $t/failed ]] || exit 1
echo "qos-check-test: ok"
