#!/usr/bin/env bash
# Checks scripts/checks/capacity.sh offline, against a fake lab.sh that keeps two ledgers: the check passes
# when they are right, fails for each way that they can be wrong, and names the volumes it leaves. Also
# lab.sh's capacity_init, by its exit codes. Run by `make lint`.
set -uo pipefail
command -v jq >/dev/null || { echo "capacity-test: needs jq"; exit 1; }
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
failed=0
mkdir -p "$t/scripts/checks"
cp "$scripts/checks/capacity.sh" "$t/scripts/checks/"

# State: a, b: chunks in each ledger. bug: how this lab is wrong. at.VOLUME: "NODE CHUNKS", and the node of a move.
cat >"$t/scripts/lab.sh" <<'LAB'
VM_A=fl-a VM_B=fl-b
chunk_replica_nodes='[.replicaRefs[].node]'
bug() { [[ $(<"$STATE/bug") == "$1" ]]; }
log() { echo "$*"; }
warn() { echo "$*" >&2; }
die() { warn "$*"; exit 1; }
wait_for() { shift 2; for _ in 1 2 3; do "$@" && return; done; die "timed out"; }
add() { echo $(($(<"$STATE/${1#fl-}") + $2)) >"$STATE/${1#fl-}"; }
meta() {
    local c n chunks to
    case $1 in
        nodes)
            for n in a b; do
                c=$(<"$STATE/$n")
                # 100 GiB: 320 chunks to soft, 380 to hard.
                jq -n --arg n "fl-$n" --argjson c "$c" --argjson more "$(bug unrecorded && echo 9 || echo 0)" --arg bug "$(<"$STATE/bug")" \
                    '{id: $n, alive: true, draining: ($bug == "draining"), capacity: ({ledger: true, committedBytes: ($c * 268435456 | tostring), committedSlots: ($c | tostring)}
                      + if $bug == "unreported" then {} else {report: {dataBytes: "107374182400", slots: "3200",
                        usedBytes: ($more * 268435456 | tostring), slotsUsed: ($more | tostring)}} end)}'
            done | jq -s '{nodes: .}' ;;
        tombstones) if bug pending; then echo '{"tombstones": [{"volume": "old"}]}'; else echo '{}'; fi ;;
        capacity-init) bug unfinished && return 2; echo '{}' ;;
        create)
            chunks=${3%M} chunks=$((chunks > 1000000 ? chunks / 268435456 : chunks / 256))
            if ((chunks > 320)) && ! bug overcommit; then
                bug leak && add fl-a 1
                echo "rpc error: code = ResourceExhausted desc = not enough capacity" >&2; return 1
            fi
            echo "$7 $chunks" >"$STATE/at.$2"
            bug undercharged && ((chunks > 1)) && chunks=$((chunks - 1))
            add "$7" "$chunks" ;;
        get)
            [[ -f $STATE/at.$2 ]] || { echo "code = NotFound" >&2; return 1; }
            read -r n chunks to <"$STATE/at.$2"
            jq -n --arg n "$n" --argjson c "$chunks" '{volume: {chunks: [range($c) | {replicaRefs: [{node: $n}]}]}}' ;;
        move)
            if bug soft-move; then echo '{"reason": "full"}'; return; fi
            echo "$(<"$STATE/at.$2") $5" >"$STATE/at.$2"
            bug move-free || add "$5" 1
            echo '{"applied": true}' ;;
    esac
}
metactl() { shift 2; meta "$@"; }
meta_try() { META_ERR=$(meta "$@" 2>&1 >/dev/null); }
cmd_vol() { echo "$VOL $*" >>"$STATE/calls"; }
delete_volume() {
    local n chunks to
    read -r n chunks to <"$STATE/at.$1"
    rm "$STATE/at.$1"
    bug kept || add "$n" "-$chunks"
    [[ -z $to ]] || add "$to" -1
}
LAB

# try BUG EXIT TEXT [LEFT]: LEFT is how many volumes the check says are left.
try() {
    local out rc=0 left
    rm -rf "$t/state"
    mkdir "$t/state"
    echo "$1" >"$t/state/bug"
    echo 7 >"$t/state/a"
    echo 3 >"$t/state/b"
    out=$(STATE=$t/state bash "$t/scripts/checks/capacity.sh" 2>&1) || rc=$?
    left=$(grep -c 'may be left: VOL=cap-' <<<"$out")
    if [[ $rc != "$2" || $out != *"$3"* || $left != "${4:-0}" ]]; then
        echo "FAIL: $1: exit $rc, $left left: $out"
        failed=1
    fi
}
try none 0 "OK: "
[[ $(<"$t/state/a") == 7 && $(<"$t/state/b") == 3 ]] || { echo "FAIL: ledgers after the check"; failed=1; }
try draining 1 "Undrain first"
try pending 1 "deletions wait for a node (old)"
try unfinished 1 "capacity-init did not finish (exit 2)"
try unreported 1 "no capacity ledger or report"
try unrecorded 1 "holds copies that no record names"
try overcommit 1 "was not refused for its size" 1
try leak 1 "fl-a's ledger"
try undercharged 1 "fl-a's ledger" 1
try soft-move 1 "was refused: full" 2
try move-free 1 "fl-a's ledger" 2
try kept 1 "timed out"

# capacity_init of lab.sh, with each answer of the command.
eval "$(sed -n '/^capacity_init() {/,/^}/p' "$scripts/lab.sh")"
# shellcheck disable=SC2317,SC2034 # called, and read, by capacity_init
{
    log() { echo "log: $*"; }
    warn() { echo "warn: $*"; }
    lost() { echo "lost"; exit 255; }
    meta_failed() { echo "failed: $2"; exit 1; }
    meta_retry() { META_OUT=$answer META_ERR=$errors; return "$code"; }
}
# shellcheck disable=SC2034 # by capacity_init
VM_A=fl-a
init() { # CODE ERRORS EXIT TEXT
    local out rc=0
    code=$1 errors=$2 answer='{"nodes": [{"node": "fl-a", "recordedBytes": "2147483648", "initialized": true}, {"node": "fl-b"}]}'
    out=$(capacity_init) || rc=$?
    [[ $rc == "$3" && $out == *"$4"* ]] || { echo "FAIL: capacity_init, exit $1: $rc, $out"; failed=1; }
}
init 0 "" 0 "fl-a 2 GiB (initialized), fl-b 0 GiB"
init 2 "capacity-init: fl-b still marked: run it again" 0 "warn: capacity-init: fl-b still marked"
init 1 "code = FailedPrecondition desc = identity mode is not active" 0 "not ACTIVE"
init 1 "code = Aborted" 1 "failed: code = Aborted"
init 255 "" 255 "lost"

((failed == 0)) && echo "capacity-test: ok"
exit "$failed"
