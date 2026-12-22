#!/usr/bin/env bash
# Checks lab.sh empty-cluster identity activation, resume, and refusal when nodes or
# volumes exist. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "identity-activation-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
# shellcheck source=../lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"
extract() {
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh"
}
for f in valid_uuid valid_sha256 sha256 hex_operation_uuid b64_to_hex identity_inventory_empty ensure_identity_active store_registered; do
    # shellcheck source=/dev/null
    source <(extract "$f")
    declare -F "$f" >/dev/null || {
        echo "FAIL: $f not found in lab.sh"
        exit 1
    }
done

failed=0
n=0
VM_A=fl-a
calls=$t/calls
: >"$calls"

die() { echo "die: $*" >&2; exit 1; }
log() { :; }

mode_file=$t/mode
rev_file=$t/rev
state_file=$t/state
revision_file=$t/revision
count_file=$t/count
inventory_file=$t/inventory

reset_case() {
    : >"$calls"
    rm -f "$mode_file" "$inventory_file"
    echo 1 >"$rev_file"
    echo 0 >"$state_file"
    echo 1 >"$revision_file"
    echo 0 >"$count_file"
}

etcd_meta() {
    if [[ ! -s $mode_file ]]; then
        echo '{"kvs":[]}'
        return 0
    fi
    local b64
    b64=$(python3 -c 'import base64, json, sys; print(base64.b64encode(json.dumps({"mode": sys.argv[1], "operation": "11" * 16}).encode()).decode())' "$(cat "$mode_file")")
    printf '{"kvs":[{"value":"%s","mod_revision":%s}]}\n' "$b64" "$(cat "$rev_file")"
}

etcd_meta_prefix() {
    local prefix=$1 inventory
    inventory=$(cat "$inventory_file" 2>/dev/null || true)
    if [[ -n $inventory && $prefix == *"$inventory"* ]]; then
        echo "/flaminio/v1/${inventory}x"
    fi
}

metactl() {
    echo "$*" >>"$calls"
    local cmd=${3:-} sub=${4:-}
    if [[ $cmd == enroll-store && $sub == begin ]]; then
        echo ENROLLING >"$mode_file"
        echo 2 >"$rev_file"
        echo 1 >"$state_file"
        echo 2 >"$revision_file"
        echo '{"revision":2}'
        return 0
    fi
    if [[ $cmd == enroll-store && $sub == status ]]; then
        printf '{"revision":%s,"status":{"state":%s,"inventoryCount":%s,"inventoryGeneration":1,"inventoryDigest":"%s","verifyDigest":"%s"}}\n' \
            "$(cat "$revision_file")" "$(cat "$state_file")" "$(cat "$count_file")" \
            "$(python3 -c 'import base64; print(base64.b64encode(bytes.fromhex("11"*32)).decode())')" \
            "$(python3 -c 'import base64; print(base64.b64encode(bytes.fromhex("22"*32)).decode())')"
        return 0
    fi
    if [[ $cmd == enroll-store && $sub == inventory ]]; then
        echo 2 >"$state_file"
        echo $(( $(cat "$revision_file") + 1 )) >"$revision_file"
        echo "{\"revision\":$(cat "$revision_file")}"
        return 0
    fi
    if [[ $cmd == enroll-store && $sub == verify ]]; then
        if [[ $(cat "$state_file") == 2 ]]; then echo 3 >"$state_file"; else echo 4 >"$state_file"; fi
        echo $(( $(cat "$revision_file") + 1 )) >"$revision_file"
        echo "{\"revision\":$(cat "$revision_file")}"
        return 0
    fi
    if [[ $cmd == enroll-store && $sub == activate ]]; then
        echo ACTIVE >"$mode_file"
        echo 5 >"$state_file"
        echo '{"revision":9}'
        return 0
    fi
    return 1
}

run() {
    local name=$1 want=$2 cmd=$3
    n=$((n + 1))
    if (eval "$cmd"); then rc=0; else rc=$?; fi
    if [[ $rc != "$want" ]]; then
        echo "FAIL: $name: exit $rc, want $want"
        failed=1
    fi
}

# Empty cluster activates.
reset_case
run "empty cluster activates" 0 'ensure_identity_active; [[ $(cat "$mode_file") == ACTIVE ]]'

# Resume an ENROLLING empty job.
reset_case
echo ENROLLING >"$mode_file"
echo 2 >"$rev_file"
echo 1 >"$state_file"
echo 2 >"$revision_file"
run "resume empty enrollment" 0 'ensure_identity_active; [[ $(cat "$mode_file") == ACTIVE ]]'

# Already ACTIVE is a no-op.
reset_case
echo ACTIVE >"$mode_file"
run "already active" 0 'ensure_identity_active'

# Nodes or volumes refuse activation.
reset_case
echo LEGACY >"$mode_file"
echo nodes/ >"$inventory_file"
run "nodes exist" 1 'ensure_identity_active'
echo volumes/ >"$inventory_file"
run "volumes exist" 1 'ensure_identity_active'
echo store-lifetime/ >"$inventory_file"
run "store-lifetime exists" 1 'ensure_identity_active'
echo replica-gate/ >"$inventory_file"
run "replica-gate exists" 1 'ensure_identity_active'
echo tombstone-index/ >"$inventory_file"
run "tombstone-index exists" 1 'ensure_identity_active'
echo create-roots/ >"$inventory_file"
run "create-roots exists" 1 'ensure_identity_active'

# Empty inventory check itself.
reset_case
run "empty inventory" 0 'identity_inventory_empty'
echo nodes/ >"$inventory_file"
run "inventory sees nodes" 1 'identity_inventory_empty'

# meta-smoke waits for each node's opened store, in this shell as wait_for calls it.
nodes_file=$t/nodes
registered_metactl() { cat "$nodes_file"; }
run_registered() {
    local name=$1 want=$2 json=$3
    printf '%s' "$json" >"$nodes_file"
    run "$name" "$want" 'metactl() { registered_metactl; }; wait_for "a store" 0 store_registered fl-a'
}
run_registered "store registered" 0 '{"nodes":[{"id":"fl-b"},{"id":"fl-a","storeUuid":"u"}]}'
run_registered "node without a store" 1 '{"nodes":[{"id":"fl-a"},{"id":"fl-b","storeUuid":"u"}]}'
run_registered "no answer" 1 ''

if ((failed)); then
    echo "identity-activation-test: $failed failure(s) in $n cases"
    exit 1
fi
echo "identity-activation-test: $n cases ok"
