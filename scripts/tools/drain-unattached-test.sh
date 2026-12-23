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
failed=0 n=0 what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

mkdir -p "$t/repo/scripts/checks"
cp "$scripts/checks/drain-unattached.sh" "$t/repo/scripts/checks/"
cp "$scripts/lab.conf" "$scripts/lib.sh" "$t/repo/scripts/"
ln -s "$scripts/guest" "$t/repo/scripts/guest"
# Knobs, files of the case: volumes and nodes (their listings), limit (the maintenance limit), csi
# (the driver is installed), namespace, fail-load, fail-drain.N (the Nth drain of fl-b), late (the pod
# holds its volume too late), old-epoch (no target after the crash).
cat >"$t/repo/scripts/lab.sh" <<'LAB'
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[[ $1 == help ]] || exit 9
echo "usage"
chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
rec() { echo "$*" >>"$STATE/calls"; }
valid_id() { [[ $1 =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]]; }
sleep() { command sleep 0.02; }
metactl() {
    shift 2
    [[ $1 == get || $1 == nodes || $1 == volumes ]] || rec "metactl $*"
    local c v epoch=7
    case $1 in
        volumes) cat "$STATE/volumes" ;;
        nodes) cat "$STATE/nodes" ;;
        get)
            # A target after the crash took a new epoch.
            [[ ! -e $STATE/killed || -e $STATE/old-epoch ]] || epoch=9
            jq -cn --arg v "$2" --argjson e "$epoch" '{volume: {id: $v, epoch: $e, chunks: [{replicaRefs: [{node: "fl-a"}, {node: $ARGS.positional[0]}]}]}}' \
                --args "$(cat "$STATE/other")"
            ;;
        create) echo fl-b >"$STATE/other" ;;
        drain)
            if [[ $2 == fl-c ]]; then echo fl-b >"$STATE/other"; return; fi
            c=$(($(cat "$STATE/drains" 2>/dev/null || echo 0) + 1))
            echo "$c" >"$STATE/drains"
            v=$(sed -n 's/^metactl create \([^ ]*\) .*/\1: maintenance on fl-a/p' "$STATE/calls" | tail -2 | paste -sd';' | sed 's/;/; /')
            [[ ! -e $STATE/scaled ]] || v="pvc-1: maintenance on fl-a"
            echo "   0s fl-b: 8 chunk replicas left, 8 moving; $v" >&2
            [[ ! -e $STATE/fail-drain.$c ]] || return 1
            # The second drain lasts until the crash, the pod's until the pod starts again.
            if ((c == 2)); then until [[ -e $STATE/killed ]]; do sleep 1; done; fi
            if [[ -e $STATE/scaled ]]; then
                until [[ $(cat "$STATE/scaled") == 1 ]]; do sleep 1; done
                [[ -e $STATE/late ]] || echo "   5s fl-b: 2 chunk replicas left, 2 moving; pvc-1: in use on fl-a" >&2
            fi
            echo fl-c >"$STATE/other"
            ;;
    esac
}
run_on_vm() {
    local c
    case "${2##*/} $3" in
        "node.sh maintenance")
            c=$(cat "$STATE/drains" 2>/dev/null || echo 0)
            if [[ $1 == fl-a && $c == 2 && ! -e $STATE/killed && ! -e $STATE/fail-drain.2 ]]; then
                echo "ok limit 2 $(sed -n 's/^metactl create \([^ ]*-3\) .*/\1/p' "$STATE/calls") running 8"
            else
                echo "ok limit $(cat "$STATE/limit")"
            fi
            ;;
        "chaos.sh kill-node") rec "kill $1"; touch "$STATE/killed" ;;
    esac
}
ensure_nodes() { rec "ensure_nodes FORMAT=$FORMAT"; }
ensure_node_c() { rec "ensure_node_c FORMAT=$FORMAT"; }
cmd_vol() { rec "vol $* $VOL"; }
node_device() { echo /dev/ublkb1; }
write_load() { rec "load $1 seed=$3 $4 verify=$6"; [[ ! -e $STATE/fail-load ]]; }
wait_isr_full() { :; }
meta_try() { META_OUT="" META_ERR=""; }
no_releases_on_c() { :; }
delete_volume() { rec "delete_volume $1"; }
cmd_drain_test() { rec "drain-test $VOL"; echo "   0s fl-b: 4 chunk replicas left, 4 moving; $VOL: in use on fl-a" >&2; }
csi_test_manifest() { echo "manifest $*"; }
kubectl_apply() { cat >/dev/null; rec "apply"; }
wait_data_pod() { :; }
data_pod_says() { if [[ -e $STATE/scaled ]]; then echo "verified on fl-a"; else echo "created on fl-a"; fi; }
kubectl_lab() {
    case "$1 $2" in
        "get daemonset") [[ -e $STATE/csi ]] ;;
        "get namespace") [[ -e $STATE/namespace ]] ;;
        "get pvc") echo pvc-1 ;;
        "scale statefulset") rec "scale ${*: -1}"; echo "${*: -1}" | sed 's/.*=//' >"$STATE/scaled" ;;
        "delete namespace") rec "delete namespace $3"; rm -f "$STATE/scaled" ;;
    esac
}
LAB

# check WHAT RC [KNOB...]: a run with these knobs exits RC.
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$n
    shift 2
    mkdir -p "$s/lab/fl-c"
    touch "$s/lab/fl-c/created" "$s/calls"
    echo '{}' >"$s/volumes"
    echo '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"fl-c","alive":true},{"id":"fl-w","alive":true,"labels":{"flaminio.io/witness":""}}]}' >"$s/nodes"
    echo 2 >"$s/limit"
    for knob; do if [[ $knob == *=* ]]; then echo "${knob#*=}" >"$s/${knob%%=*}"; else touch "$s/$knob"; fi; done
    rc=0
    STATE=$s LOCAL_STATE_DIR=$s/lab FORMAT=1 SIZE="${size-1G}" timeout 60 "$t/repo/scripts/checks/drain-unattached.sh" \
        >"$s/out" 2>"$s/err" || rc=$?
    [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -2 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -2 "$s/err")"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
}
# Every volume made is deleted, once, and no other; both nodes end undrained.
restored() {
    local node
    [[ $(sed -n 's/^metactl create \([^ ]*\) .*/\1/p' "$s/calls" | sort) == $(sed -n 's/^delete_volume //p' "$s/calls" | sort) ]] ||
        fail "made and deleted differ: $(grep -E 'create|delete_volume' "$s/calls" | tr '\n' ';')"
    for node in fl-b fl-c; do
        [[ $(grep -E "^metactl (un)?drain $node" "$s/calls" | tail -1) == "metactl undrain $node" ]] || fail "$node is left draining"
    done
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

# The whole check.
check "without the CSI driver" 0
said "SKIPPED: the pod"
uncalled "apply|scale|namespace|FORMAT=1"
called "^kill fl-a$"
called "^drain-test du17-[0-9]+-5$"
called "^load fl-a seed=7410 1G verify=1$"
restored
check "with the CSI driver" 0 csi
called "^scale --replicas=0$"
called "^scale --replicas=1$"
called "^delete namespace flaminio-test$"
! grep -q SKIPPED "$s/err" || fail "said that it skipped the pod"
restored

# Failures.
check "a load that fails" 1 fail-load
said "restoring after a failure"
called "^vol detach fl-a du17-[0-9]+-1$"
uncalled "namespace"
restored
check "a drain that fails" 1 fail-drain.1
said "draining fl-b failed"
restored
check "a drain that ends before the crash" 1 fail-drain.2
uncalled "^kill"
restored
check "a crash after the last move" 1 old-epoch
said "nothing was shown: increase SIZE"
restored
check "a pod that holds its volume too late" 1 csi late
said "nothing was shown: run again"
called "^delete namespace flaminio-test$"
restored

((failed == 0)) || exit 1
echo "drain-unattached-test: ok"
