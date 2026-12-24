#!/usr/bin/env bash
# Checks scripts/checks/drain-unattached.sh offline: what it refuses before it changes anything, its
# steps, and what it restores and deletes when one fails. It runs from a copy of the scripts whose
# lab.sh is a fake that records every call. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "drain-unattached-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v jq >/dev/null || {
    echo "drain-unattached-test: needs jq"
    exit 1
}
set -uo pipefail
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0 n=0 what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

mkdir -p "$t/repo/scripts/checks" "$t/bin"
cp "$scripts/checks/drain-unattached.sh" "$t/repo/scripts/checks/"
cp "$scripts/lab.conf" "$scripts/lib.sh" "$t/repo/scripts/"
ln -s "$scripts/guest" "$t/repo/scripts/guest"
# The fakes keep, of each volume, at/V (its second replica's node, the first being fl-a), held/V (the
# client's node) and written/V; down/N is a stopped node, running a maintenance target that runs.
# Knobs, files of the case (N counts the drains of fl-b, -N ends a volume's id):
#   volumes, nodes      their listings            limit         the maintenance limit
#   csi, csi-error      the driver is installed, or the cluster does not answer
#   namespace           flaminio-test exists; late-namespace: someone makes it during the run
#   fail-load, fail-kill, fail-fill               the load, the crash or the pod's fill fails
#   fail-drain.N        it fails after its first volume moved; with stall, no maintenance target
#                       starts after that, so that only volumes with a client move
#   asked-only.N        its maintenance is asked for, and stays starting
#   bad-copy=N          what fl-c gets of volume -N is wrong
#   fail-delete=N       volume -N cannot be deleted
#   stay                fl-c never gives the pod's volume back
#   late                the pod holds its volume too late
#   no-pvc              the pod's volume is never provisioned
#   no-restart          the pod, once stopped, does not become Ready again
#   no-pinned           the pod does not become Ready on one given node
#   fail-namespace      the first deletion of the namespace times out
#   old-epoch           no target after the crash
#   int=PATTERN         a Ctrl-C (SIGINT, to the check itself) arrives during the first such call, which
#                       does not fail: only the signal can end the check
#   int-again=PATTERN   and another, during the first such call of the restore
#   piped               the check's output goes to a process that the first Ctrl-C ends too
#   gone=PATTERN        with piped: that process ends during the first such call
#   full                from that Ctrl-C on, restore.log cannot be written
cat >"$t/repo/scripts/lab.sh" <<'LAB'
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[[ $1 == help ]] || exit 9
echo "usage"
chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
# The check sources this: $$ is the check's own pid.
echo $$ >"$STATE/pid"
interrupt() { kill -INT "$(<"$STATE/pid")" || touch "$STATE/unsent"; }
# The end of what reads the check's output. Not by PIPE, which some callers (CI) have all ignore.
lose_output() {
    kill -KILL "$(<"$STATE/reader")"
    # Until its end of the pipe is closed.
    for _ in {1..500}; do kill -0 "$(<"$STATE/reader")" 2>/dev/null || return 0; command sleep 0.01; done
    touch "$STATE/unsent"
}
rec() {
    echo "$*" >>"$STATE/calls"
    if [[ -e $STATE/int && $* =~ $(<"$STATE/int") ]]; then
        rm "$STATE/int"
        [[ ! -e $STATE/reader ]] || lose_output
        # shellcheck disable=SC2154 # logs: the check's own
        [[ ! -e $STATE/full ]] || ln -s /dev/full "$logs/restore.log"
        interrupt
    elif [[ -e $STATE/gone && $* =~ $(<"$STATE/gone") ]]; then
        rm "$STATE/gone"
        lose_output
    elif [[ -e $STATE/int-again && ! -e $STATE/int && $* =~ $(<"$STATE/int-again") ]]; then
        rm "$STATE/int-again"
        interrupt
    fi
}
valid_id() { [[ $1 =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]]; }
# Time passes faster here.
sleep() { command sleep 0.02; SECONDS=$((SECONDS + $1)); }
vssh() { ssh "$@"; }
not_found() { echo "rpc error: code = NotFound" >&2; return 1; }
metactl() {
    shift 2
    local v epoch=7
    case $1 in
        get | nodes | volumes | tombstones) ;;
        drain) ssh fl-a "flaminio-meta $*"; return ;;
        *)
            rec "metactl $*"
            [[ ! -e $STATE/remote ]] || rec "asked while a drain runs: $*"
            ;;
    esac
    case $1 in
        volumes) cat "$STATE/volumes" ;;
        nodes) cat "$STATE/nodes" ;;
        tombstones) (cd "$STATE/tombstone" && for v in *; do [[ ! -e $v ]] || echo "$v"; done) | jq -Rn '{tombstones: [inputs | {volume: ., pending: ["fl-c"]}]}' ;;
        get)
            [[ -e $STATE/at/$2 ]] || { not_found; return; }
            # A target after the crash took a new epoch.
            [[ ! -e $STATE/killed || -e $STATE/old-epoch ]] || epoch=9
            jq -cn --arg v "$2" --argjson e "$epoch" --arg o "$(cat "$STATE/at/$2")" --argjson h "$([[ -e $STATE/held/$2 ]] && echo true || echo false)" \
                '{volume: {id: $v, epoch: $e, held: $h, chunks: [{replicaRefs: [{node: "fl-a"}, {node: $o}]}]}}'
            ;;
        create) echo fl-b >"$STATE/at/$2" ;;
    esac
}
run_on_vm() {
    case "${2##*/} $3" in
        "node.sh maintenance") echo "ok limit $(cat "$STATE/limit")$([[ $1 != fl-a || ! -e $STATE/running ]] || cat "$STATE/running")" ;;
        "chaos.sh kill-node")
            rec "kill $1"
            [[ ! -e $STATE/fail-kill ]] || return 1
            touch "$STATE/killed"
            ;;
    esac
}
ensure_nodes() { rec "ensure_nodes FORMAT=$FORMAT"; rm -f "$STATE/down/"*; }
ensure_node_c() { rec "ensure_node_c FORMAT=$FORMAT"; }
cmd_node() { rec "node $* FORMAT=$FORMAT"; [[ $1 != down ]] || touch "$STATE/down/fl-$2"; }
cmd_vol() {
    local vm=fl-${2#fl-}
    rec "vol $1 $vm $VOL"
    # It names no use profile, which means raw: refused on the pod's filesystem.
    [[ $1 != attach || $VOL != pvc-* ]] || { echo "incompatible permanent use" >&2; return 1; }
    case $1 in
        attach) [[ -e $STATE/at/$VOL && ! -e $STATE/down/$vm ]] && echo "$vm" >"$STATE/held/$VOL" ;;
        detach) [[ ! -e $STATE/held/$VOL || $(cat "$STATE/held/$VOL") != "$vm" ]] || rm "$STATE/held/$VOL" ;;
    esac
}
node_device() { echo "$2" >"$STATE/device"; echo /dev/ublkb1; }
write_load() {
    local v
    v=$(cat "$STATE/device")
    rec "load $1 seed=$3 $4 verify=$6 $v"
    [[ ! -e $STATE/fail-load && $(cat "$STATE/held/$v") == "$1" ]] || return 1
    if [[ $6 != 1 ]]; then echo "$3 $4" >"$STATE/written/$v"; return; fi
    [[ $(cat "$STATE/written/$v") == "$3 $4" ]] || return 1
    # A good copy elsewhere hides a wrong one.
    [[ $1 != fl-c || ! -e $STATE/bad-copy || $v != *-$(cat "$STATE/bad-copy") || ! -e $STATE/down/fl-a || ! -e $STATE/down/fl-b ]]
}
wait_isr_full() { :; }
vol_degraded() { echo 0; }
meta_try() { local rc=0; META_OUT=$(metactl fl-a fl-a "$@" 2>"$STATE/meta-err") || rc=$?; META_ERR=$(<"$STATE/meta-err"); return "$rc"; }
no_releases_on_c() { rec "released $VOL"; }
delete_volume() {
    rec "delete_volume $1"
    [[ $(cat "$STATE/at/$1" 2>/dev/null) != fl-c ]] || die "$1 is pending for fl-c, which has no sweep"
    [[ ! -e $STATE/fail-delete || $1 != *-$(cat "$STATE/fail-delete") ]] || die "deleting $1 failed"
    rm -f "$STATE/at/$1"
}
cmd_drain_test() { rec "drain-test $VOL"; echo fl-a >"$STATE/held/$VOL"; echo "   0s fl-b: 4 chunk replicas left, 4 moving; $VOL: in use on fl-a" >&2; }
csi_test_manifest() { echo "manifest $*"; }
kubectl_apply() { cat >/dev/null; rec "apply"; [[ ! -e $STATE/no-pvc ]] || return 0; echo fl-b >"$STATE/at/pvc-1"; echo fl-a >"$STATE/held/pvc-1"; touch "$STATE/pod"; }
data_pod_says() { if [[ -e $STATE/scaled ]]; then echo "verified on fl-a"; else echo "created on fl-a"; fi; }
scaled() {
    echo "$1" >"$STATE/scaled"
    if [[ $1 == 0 ]]; then
        rm -f "$STATE/pod" "$STATE/held/pvc-1"
    else
        touch "$STATE/pod"
        [[ -e $STATE/no-restart || (-e $STATE/no-pinned && $2 == 1) ]] || echo fl-a >"$STATE/held/pvc-1"
    fi
}
# found_or_not NAME ARGS...: kubectl's answer for NAME, if there is one (empty: none).
found_or_not() { if [[ -n $1 ]]; then echo "$1"; else [[ " $* " == *" --ignore-not-found "* ]]; fi; }
kubectl_lab() {
    [[ ! -e $STATE/csi-error ]] || { echo "ssh: connect to host fl-w: timed out" >&2; return 255; }
    case "$1 $2" in
        "get daemonset") found_or_not "$([[ ! -e $STATE/csi ]] || echo daemonset/flaminio-csi-node)" "$@" ;;
        "get namespace") found_or_not "$([[ ! -e $STATE/namespace ]] || echo namespace/flaminio-test)" "$@" ;;
        "create namespace") rec "create namespace $3"; [[ ! -e $STATE/namespace && ! -e $STATE/late-namespace ]] && touch "$STATE/namespace" ;;
        "get pod")
            [[ -e $STATE/pod ]] && jq -cn --arg r "$([[ -e $STATE/held/pvc-1 ]] && echo True || echo False)" \
                '{metadata: {name: "data-0"}, status: {conditions: [{type: "Ready", status: $r}]}}'
            ;;
        "get pvc") [[ -e $STATE/at/pvc-1 ]] && echo pvc-1 ;;
        "exec -n") [[ ! -e $STATE/fail-fill ]] ;;
        "scale statefulset") rec "scale ${*: -1}"; scaled "$(sed 's/.*=//' <<<"${*: -1}")" ;;
        "patch statefulset") rec "patch ${*: -1}"; scaled $(jq '.spec | .replicas, (.. | .nodeSelectorTerms? // empty | length)' <<<"${*: -1}") ;;
        "delete pod") rec "delete pod" ;;
        "delete namespace")
            rec "delete namespace $3 ${*:4}"
            if [[ -e $STATE/fail-namespace ]]; then rm "$STATE/fail-namespace"; return 1; fi
            # fl-c never confirms by itself.
            [[ $(cat "$STATE/at/pvc-1" 2>/dev/null) != fl-c ]] || touch "$STATE/tombstone/pvc-1"
            rm -f "$STATE/scaled" "$STATE/pod" "$STATE/at/pvc-1" "$STATE/held/pvc-1" "$STATE/namespace"
            ;;
    esac
}
LAB
# ssh to fl-a: a drain, from metactl or as a unit, or the stop of that unit. A drain records the pid
# of its ssh, and remote, the drain on fl-a, which outlives ssh.
cat >"$t/bin/ssh" <<'SSH'
#!/usr/bin/env bash
rec() { echo "$*" >>"$STATE/calls"; }
if [[ $2 == *"systemctl stop "* ]]; then
    unit=$(sed 's/.*systemctl stop \([^ ]*\)\.service .*/\1/' <<<"$2")
    rec "stop $unit"
    [[ $(cat "$STATE/remote" 2>/dev/null) != "$unit" ]] || rm "$STATE/remote"
    exit 0
fi
read -r node limit <<<"${2##* drain }"
rec "metactl drain $node $limit"
shopt -s nullglob
maintained() { [[ ! -e $STATE/stalled ]]; }
if [[ $node == fl-c ]]; then
    for f in "$STATE"/at/*; do
        [[ $(cat "$f") == fl-c ]] || continue
        [[ ! -e $STATE/stay || $f != */pvc-1 ]] || exit 1
        [[ -e $STATE/held/${f##*/} ]] || maintained || exit 1
        echo fl-b >"$f"
    done
    exit 0
fi
c=$(($(cat "$STATE/drains" 2>/dev/null || echo 0) + 1))
echo "$c" >"$STATE/drains"
echo $$ >"$STATE/ssh.$c"
[[ $2 =~ --unit=([^ ]+) ]]
echo "${BASH_REMATCH[1]:-metactl}" >"$STATE/remote"
line="" vols=()
for f in "$STATE"/at/*; do
    [[ $(cat "$f") == fl-b ]] || continue
    vols+=("${f##*/}")
    line+="; ${f##*/}: maintenance on fl-a"
done
echo "   0s fl-b: 8 chunk replicas left, 8 moving$line" >&2
phase=running
[[ ! -e $STATE/asked-only.$c ]] || phase=starting
echo " ${vols[0]} $phase 8" >"$STATE/running"
end() { rm -f "$STATE/running" "$STATE/remote"; exit "$1"; }
move() { echo fl-c >"$STATE/at/$1"; }
if [[ -e $STATE/fail-drain.$c ]]; then
    move "${vols[0]}"
    [[ ! -e $STATE/stall ]] || touch "$STATE/stalled"
    end 1
fi
# until_there FILE: at most 20 s, so that no fake outlives its test for long.
until_there() { for _ in {1..1000}; do [[ ! -e $1 ]] || return 0; sleep 0.02; done; exit 1; }
# The second drain lasts until the crash, the pod's until the pod starts again.
[[ $c != 2 ]] || until_there "$STATE/killed"
if [[ ${vols[0]} == pvc-1 ]]; then
    move pvc-1 # some chunks of it are on fl-c from here on
    until_there "$STATE/held/pvc-1"
    [[ -e $STATE/late ]] || echo "   5s fl-b: 2 chunk replicas left, 2 moving; pvc-1: in use on fl-a" >&2
fi
for v in "${vols[@]}"; do move "$v"; done
end 0
SSH
chmod +x "$t/bin/ssh"

# check WHAT RC [KNOB...]: a run with these knobs exits RC.
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$n
    shift 2
    mkdir -p "$s/lab/fl-c" "$s/at" "$s/held" "$s/written" "$s/down" "$s/tombstone"
    touch "$s/lab/fl-c/created" "$s/calls"
    echo '{}' >"$s/volumes"
    echo '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"fl-c","alive":true},{"id":"fl-w","alive":true,"labels":{"flaminio.io/witness":""}}]}' >"$s/nodes"
    echo 2 >"$s/limit"
    for knob; do if [[ $knob == *=* ]]; then echo "${knob#*=}" >"$s/${knob%%=*}"; else touch "$s/$knob"; fi; done
    rc=0
    # timeout also undoes an ignored SIGINT, which bash could not trap.
    # So does env an ignored SIGPIPE, as CI may have it.
    local run=(env ${unpipe[@]+"${unpipe[@]}"} "PATH=$t/bin:$PATH" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" FORMAT=1 "SIZE=${size-1G}"
        timeout 60 "$t/repo/scripts/checks/drain-unattached.sh")
    if [[ -e $s/piped ]]; then
        # Without bash's notice that the reader was killed.
        { "${run[@]}" 2>&1 | (echo "$BASHPID" >"$s/reader"; exec cat >"$s/err"); rc=${PIPESTATUS[0]}; } 2>/dev/null
    else
        "${run[@]}" >"$s/out" 2>"$s/err" || rc=$?
    fi
    [[ ! -e $s/unsent && ! -e $s/int && ! -e $s/int-again && ! -e $s/gone ]] || fail "a Ctrl-C did not arrive"
    # Not to be read: it has no end.
    [[ ! -e $s/full ]] || rm "$s"/lab/*/*/restore.log
    [[ $rc =~ ^($want)$ ]] || fail "exit $rc, want $want: $(tail -2 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -2 "$s/err")"; }
unsaid() { ! grep -qsF -- "$1" "$s/err" "$s"/lab/*/*/restore.log || fail "said '$1': $(grep -hsm1 -F -- "$1" "$s/err" "$s"/lab/*/*/restore.log)"; }
logged() { grep -qF -- "$1" "$s"/lab/*/*/restore.log || fail "restore.log does not say '$1'"; }
# The restore ran, and was not begun again by another signal.
once() { [[ $(grep -c "restoring after a failure" "$s"/lab/*/*/restore.log) == 1 ]] || fail "not one restore"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
# in_order CALL...: the last call of the first, then one of each other after it.
in_order() {
    local from=0 at c
    at=$(grep -nE -- "$1" "$s/calls" | tail -1 | cut -d: -f1)
    for c; do
        [[ $c == "$1" ]] || at=$(grep -nE -- "$c" "$s/calls" | awk -F: -v from="$from" '$1 > from { print $1; exit }')
        [[ -n $at ]] || {
            fail "no call '$c' after line $from of the calls"
            return
        }
        from=$at
    done
}
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
}
# Every volume made is deleted, once, and no other; both nodes end undrained; no ssh, no drain on fl-a
# and no volume is left, and nothing was asked for by hand.
restored() {
    local node left
    [[ $(sed -n 's/^metactl create \([^ ]*\) .*/\1/p' "$s/calls" | sort) == $(sed -n 's/^delete_volume //p' "$s/calls" | sort) ]] ||
        fail "made and deleted differ: $(grep -E 'create|delete_volume' "$s/calls" | tr '\n' ';')"
    for node in fl-b fl-c; do
        [[ $(grep -E "^metactl (un)?drain $node" "$s/calls" | tail -1) == "metactl undrain $node" ]] || fail "$node is left draining"
    done
    for node in "$s"/ssh.*; do
        [[ ! -e $node ]] || ! kill -0 "$(cat "$node")" 2>/dev/null || fail "the ssh of drain ${node##*.} still runs"
    done
    [[ ! -e $s/remote ]] || fail "a drain still runs on fl-a"
    uncalled "asked while a drain runs"
    left=$(find "$s/at" "$s/held" "$s/down" "$s/tombstone" -type f)
    [[ -z $left ]] || fail "left: ${left//$'\n'/ }"
    unsaid "by hand"
    unsaid "vol-confirm"
}

# Refusals.
check "a volume exists" 1 'volumes={"ids":["vol1"]}'
refused "volumes exist (vol1)"
check "a node draining already" 1 'nodes={"nodes":[{"id":"fl-b","alive":true,"draining":true}]}'
refused "draining already: fl-b"
check "a physical node" 1 'nodes={"nodes":[{"id":"fl-a","alive":true},{"id":"rhythm","alive":true}]}'
refused "other data nodes would take replicas: rhythm"
check "the test namespace exists" 1 csi namespace
refused "flaminio-test exists"
size='1G;id' check "a SIZE that is none" 1
refused "SIZE must be"
check "nodes that start no maintenance target" 1 limit=0
said "starts no maintenance target"
uncalled "create|delete"

check "a cluster that does not answer" 1 csi-error
refused "cannot ask Kubernetes for daemonset"
unsaid "no CSI driver"

# The whole check.
check "without the CSI driver" 0
said "SKIPPED: the pod"
uncalled "apply|scale|namespace|FORMAT=1"
called "^kill fl-a$"
called "^drain-test du17-[0-9]+-5$"
# Written on fl-a before the drain, or never; then served by fl-c alone.
for v in 1 3 4; do
    in_order "^load fl-a seed=7410 1G verify=0 du17-[0-9]+-$v$" "^metactl drain fl-b" "^node down a " "^load fl-c seed=7410 1G verify=1 du17-[0-9]+-$v$" "^ensure_nodes"
done
in_order "^metactl create du17-[0-9]+-2 " "^metactl drain fl-b" "^node down a " "^load fl-c seed=7410 1G verify=0 du17-[0-9]+-2$"
[[ $(grep -m1 -E "^vol attach .*-2$|^metactl drain fl-b" "$s/calls") == "metactl drain fl-b"* ]] || fail "the volume never attached was, before the drain"
[[ $(grep "^metactl drain" "$s/calls" | grep -cvE " (2m|506s)$") == 0 ]] || fail "a drain without its limit: $(grep "^metactl drain" "$s/calls" | tr '\n' ';')"
restored
size=99G check "the largest SIZE" 0
called "^metactl drain fl-b 1780s$"
check "with the CSI driver" 0 csi
called "^scale --replicas=0$"
in_order "^create namespace" "^apply$" "^scale --replicas=0$" "^metactl drain fl-b" '^patch .*"values":\["fl-a"\]'
called "^delete namespace flaminio-test .*--timeout=[0-9]+s"
unsaid SKIPPED
restored

# Failures.
check "a load that fails" 1 fail-load
said "restoring after a failure"
called "^vol detach fl-a du17-[0-9]+-1$"
uncalled "namespace"
restored
check "a wrong copy on fl-c" 1 bad-copy=1
said "does not verify from the copies of fl-c alone"
restored
check "a wrong copy on fl-c after the crash" 1 bad-copy=4
said "does not verify from the copies of fl-c alone"
called "^kill"
restored
check "a drain that fails" 1 fail-drain.1
said "draining fl-b failed"
restored
check "maintenance targets that start no more" 1 fail-drain.1 stall
in_order "^metactl drain fl-b" "^vol attach fl-a du17-[0-9]+-1$" "^vol attach fl-a du17-[0-9]+-2$" "^metactl drain fl-c"
restored
check "maintenance targets that never start" 1 asked-only.2
said "waited 120 s, before a maintenance target of du17-"
uncalled "^kill"
restored
check "a volume that cannot be deleted" 1 fail-drain.1 fail-delete=1
called "^delete_volume du17-[0-9]+-2$"
grep -qE "delete by hand: du17-[0-9]+-1 \(" "$s/err" || fail "did not name the one volume left"
grep -qE "scripts/lab.sh vol-confirm du17-[0-9]+-1 fl-c" "$s/err" || fail "did not say how to confirm it"
check "a drain that ends before the crash" 1 fail-drain.2
uncalled "^kill"
restored
check "a failure while the drain runs" 1 fail-kill
in_order "^kill" "^stop flaminio-du17-[0-9]+-drain-2$" "^ensure_nodes" "^metactl undrain"
restored
check "a crash after the last move" 1 old-epoch
said "nothing was shown: increase SIZE"
restored
check "a namespace made meanwhile" 1 csi late-namespace
said "cannot create the namespace"
uncalled "apply|delete namespace"
restored
check "a pod step that fails before its drain" 1 csi fail-fill
in_order "^apply$" "^metactl drain fl-c" "^released pvc-1$" "^delete namespace"
uncalled "^scale|^patch|^delete pod|^vol .* pvc-1$"
restored
check "a pod whose volume is never provisioned" 1 csi no-pvc
said "waiting for the pod's volume"
uncalled "^scale"
called "^delete namespace"
restored
check "a pod step that fails, and maintenance targets that start no more" 1 csi fail-drain.3 stall
in_order "^scale --replicas=0$" "^ensure_nodes" "^patch .*fl-a.*fl-b" "^delete pod$" "^metactl drain fl-c" "^released pvc-1$" "^delete namespace"
uncalled "^vol .* pvc-1$"
restored
check "the same, and a pod that does not start again" 1 csi fail-drain.3 stall no-restart
said "the pod does not hold pvc-1"
logged "timed out after 300s waiting for the pod to hold pvc-1"
in_order "^patch .*fl-a.*fl-b" "^metactl drain fl-c 2m$" "^metactl undrain fl-c$"
in_order "^patch .*fl-a.*fl-b" "^metactl drain fl-c 2m$" "^delete namespace"
said "scripts/lab.sh vol-confirm pvc-1 fl-c"
uncalled "^vol .* pvc-1$"
check "a pod that does not start where its volume is maintained" 1 csi no-pinned
said "waiting for the pod to be Ready"
in_order "^scale --replicas=0$" '^patch .*"values":\["fl-a"\]' "^ensure_nodes" "^patch .*fl-a.*fl-b" "^delete pod$" "^metactl drain fl-c [^2]" "^released pvc-1$" "^delete namespace"
restored
check "a namespace whose deletion times out" 1 csi fail-namespace
in_order '^patch .*"values":\["fl-a"\]' "^delete namespace" "^ensure_nodes" "^delete namespace"
uncalled "^patch .*fl-a.*fl-b|^delete pod$"
restored
check "a pod whose maintenance target never starts" 1 csi asked-only.3
said "waited 120 s, before a maintenance target of pvc-1 ran"
uncalled '^patch .*"values":\["fl-a"\]}\]}\]}'
restored
check "a pod that holds its volume too late" 1 csi late
said "nothing was shown: run again"
in_order "^patch" "^metactl drain fl-c" "^delete namespace"
uncalled "^vol .* pvc-1$"
restored
check "a pod step that fails, its volume staying on fl-c" 1 csi stay
said "scripts/lab.sh vol-confirm pvc-1 fl-c"
called "^delete namespace"

# A Ctrl-C: it restores once, whatever the check was doing, also when another comes during the restore.
check "a Ctrl-C in what wait_for runs, whose output it discards" 1 "int=^released"
said "restoring after a failure"
once
restored
check "a Ctrl-C while a drain runs, then another in the restore" 1 "int=^kill" "int-again=^ensure_nodes"
in_order "^kill" "^stop flaminio-du17-[0-9]+-drain-2$" "^ensure_nodes" "^metactl undrain"
once
restored
check "a failure, then a Ctrl-C in the restore" 1 fail-load "int-again=^delete_volume"
once
restored
# It also ends the `tee` that the check writes to.
check "a Ctrl-C with the output lost" 1 piped "int=^kill"
once
restored
check "a Ctrl-C with the output lost, and a volume that cannot be deleted" 1 piped "int=^load fl-a" fail-delete=1
logged "delete by hand: du17-"
called "^delete_volume du17-[0-9]+-2$"
[[ $(grep -E "^metactl (un)?drain fl-c" "$s/calls" | tail -1) == "metactl undrain fl-c" ]] || fail "fl-c is left draining"

check "a Ctrl-C, and a log that cannot be written" 1 full "int=^kill"
said "restoring after a failure"
unsaid "not every node is alive"
restored
# Bash's own end: by PIPE, or by the failed write where the caller ignores that.
check "a run that passes, with its output lost at the last line" "141|1" piped "gone=^delete_volume du17-[0-9]+-5$"
[[ -z $(find "$s/lab" -name restore.log) ]] || fail "it restored after it had passed"

((failed == 0)) || exit 1
echo "drain-unattached-test: ok"
