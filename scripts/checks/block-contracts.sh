#!/usr/bin/env bash
# Lab check for #84: the block durability contract the kernel sees. It creates one 1 GiB RF2
# volume of its own, attaches it on NODE and writes under 32 MiB to it; there, the kernel must
# advertise a cacheless device without discard, issue no flush, FUA or discard to it, and the
# store's flush must reach the data disk. It measures the buffer mode and queue count NODE's node
# already runs with. Procedure, result and reasons: docs/issues/84/kernel-check.md.
#   NODE=a|b|<physical node> CONFIRM=yes scripts/checks/block-contracts.sh
# Exit 0 pass, 1 fail, 2 refused (nothing was changed), 3 unsupported. It deletes, detaches and
# restarts nothing: it ends by printing the command that deletes its volume.
set -euo pipefail
# Nothing of the caller's environment reaches the node, or changes who asks the metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS PHYS_SSH_TIMEOUT
# shellcheck source=../lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib.sh"
# lab.sh runs commands when sourced: metactl alone.
# shellcheck source=/dev/null
source <(sed -n '/^metactl()/,/^}/p' "$SCRIPTS/lab.sh")

id_pattern='^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$'
run_pattern='^bc-[0-9]+-[0-9a-f]{8}$'
run=bc-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
[[ $run =~ $run_pattern ]] || die "cannot make a run id"
# Until a step says otherwise, whatever ends the script interrupted it.
result=fail reason=interrupted found="" node="" created=0 leftover=0 guest_json='{}'

# end RESULT REASON [FOUND]
end() {
    result=$1 reason=$2
    [[ ! ${3:-} =~ $id_pattern ]] || found=$3
    exit 1 # report sets the status
}

# However the script ends: the result, and what the operator runs. It only prints.
report() {
    set +e
    trap '' HUP INT TERM
    local restore="" json libublk dir="$LOCAL_STATE_DIR/block-contracts"
    ((created == 0)) || restore="VOL=$run make vol-delete"
    libublk=$(awk '$1 == "name" { on = ($3 == "\"libublk\"") } on && $1 == "version" { gsub(/"/, "", $3); print $3; exit }' \
        "$REPO_ROOT/dataplane/Cargo.lock")
    json=$(jq -nc --arg run "$run" --arg node "$node" --arg result "$result" --arg reason "$reason" --arg found "$found" \
        --arg restore "$restore" --arg libublk "$libublk" --argjson guest "$guest_json" '
        {schema: 1, run: $run, node: $node, result: $result, reason: $reason, found: $found, restore: $restore}
        + if $guest == {} then {} else $guest | {kernel, libublk: $libublk, virt, faults, mode, queues, advertised,
            issued, discard_ioctl, readback, backing} end')
    printf '%s\n' "$json"
    { mkdir -p "$dir" && printf '%s\n' "$json" >"$dir/$run.json"; } || warn "cannot write $dir/$run.json"
    [[ -z $restore ]] || echo "restore: $restore" >&2
    [[ $reason != leftover || -z $found ]] || echo "restore: VOL=$found make vol-delete" >&2
    if [[ $reason == interrupted ]] || ((leftover == 1)); then
        echo "by hand, on ${node:-NODE}:" >&2
        [[ $reason != interrupted ]] || echo "  wait until /run/flaminio-bc is gone; if it stays, an earlier run left it:" >&2
        cat >&2 <<'HAND'
  once neither of these prints anything:
    sudo grep -lsaz '^RUN=bc-' /proc/[0-9]*/environ
    pgrep -f /dev/ublkb
  remove what is left:
    sudo rmdir /sys/kernel/tracing/instances/flaminio-bc
    sudo rm -r /run/flaminio-bc
HAND
    fi
    case $result in
        pass) exit 0 ;;
        refused) exit 2 ;;
        unsupported) exit 3 ;;
        *) exit 1 ;;
    esac
}
trap report EXIT
trap 'exit 1' HUP INT TERM

# guest ENV SCRIPT ACTION, on NODE.
guest() { ENV_VARS=$1 run_on_member "$node" "$SCRIPTS/guest/$2" "$3" </dev/null; }
guest_state() { guest "" block-contracts.sh state; }

# changing WHAT CMD...: a step that changes something on NODE; its output in out, its status in
# rc. On a physical node it runs between two snapshots of the server's containers
# (phys_guarded): guarded is not 0 if that guard refused the step (rc is then empty) or found a
# container changed after it.
recorded() {
    local status=0
    "$@" || status=$?
    printf '\nrc=%s\n' "$status"
}
changing() {
    local what=$1 raw
    shift
    # Not in a condition: phys_guarded needs errexit.
    set +e
    raw=$(
        set -e
        member_guarded "$node" "$what" recorded "$@"
    )
    guarded=$?
    set -e
    out="" rc=""
    [[ $raw != *$'\n'rc=* ]] || out=${raw%$'\n'rc=*} rc=${raw##*$'\n'rc=}
}

# --- Before anything is changed ---

[[ ${CONFIRM:-} == yes ]] || end refused confirm
(($# == 0)) || end refused arguments
NODE=${NODE:-a}
case $NODE in
    a | "$VM_A") node=$VM_A ;;
    b | "$VM_B") node=$VM_B ;;
    *) ! is_phys "$NODE" || node=$NODE ;;
esac
[[ $node =~ $id_pattern ]] || end refused node

listed=""
for list in volumes tombstones; do
    listed+=$'\n'$(metactl "$VM_A" "$VM_A" "$list" | jq -er 'if type == "object" then . else error("not an object") end
        | [(.ids // [])[], (.tombstones // [])[].volume] | join("\n")') || end refused metadata
done
while IFS= read -r id; do
    [[ ! $id =~ $run_pattern ]] || end refused leftover "$id"
done <<<"$listed"

# RF2 on NODE and another data node: both take new replicas.
start=$(date +%s)
while true; do
    ready=$(metactl "$VM_A" "$VM_A" nodes | jq -er --arg node "$node" 'if type == "object" then . else error("not an object") end
        | [(.nodes // [])[] | select(.alive and (.draining | not)) | .id]
        | if index($node) and length >= 2 then "yes" else "no" end') || end refused metadata
    [[ $ready != yes ]] || break
    (($(date +%s) - start < 60)) || end refused nodes-not-alive
    sleep 2
done

state=$(guest_state) || state=""
case $state in
    none) ;;
    leftover)
        leftover=1
        end refused leftover
        ;;
    invalid) end refused attached ;;
    "") end refused nodes-not-alive ;;
    *) end refused attached "$state" ;;
esac

# node.sh attaches with this client on a physical node (scripts/lab.sh phys up installs it).
if is_phys "$node"; then
    rc=0
    member_ssh "$node" "test -x /opt/flaminio/bin/flaminio-meta" </dev/null || rc=$?
    ((rc != 255)) || end refused nodes-not-alive
    ((rc == 0)) || end refused no-meta-client
fi

# --- The run: each step once ---

log "$node: creating $run (1 GiB, RF2)"
created=1
rc=0
out=$(metactl "$VM_A" "$VM_A" create "$run" 1G 2 1 256M "$node" 2>&1) || rc=$?
if ! [[ $rc == 0 && $out =~ \"id\":[[:space:]]*\"$run\" ]]; then
    warn "create $run failed (exit $rc): $out"
    # That volume is not the run's.
    [[ $rc == 0 || $out != *"code = AlreadyExists"* ]] || created=0
    end fail setup
fi
# The administrator's placement; node.sh then gets its own credentials for it. This answer holds a
# token: it is not kept.
metactl "$VM_A" "$VM_A" attach "$run" "$node" >/dev/null || end fail setup

env=$(guest_env "VOLUME=$run" "NODE=$node" "META=$(vmvar "$VM_A" WG):$META_PORT")
! is_phys "$node" || env+=$(guest_env PHYS_NODE=1)
changing "the attach of $run" guest "$env" node.sh attach
((guarded == 0)) || end fail guard
if [[ $rc != 0 ]]; then
    state=$(guest_state) || state=""
    case $state in
        none) end unsupported node-refused ;;
        leftover) leftover=1 ;;
        invalid | "" | "$run") ;;
        *) end fail guard "$state" ;;
    esac
    end fail guard
fi

log "$node: measuring $run"
changing "the check of $run" guest "$(guest_env "RUN=$run")" block-contracts.sh run
[[ -n $rc ]] || end fail guard
# The guest's line, with a reason that goes with its exit.
json=$(jq -ces --argjson rc "$rc" 'if length == 1 and (.[0] | type) == "object" then .[0] else error("not one object") end
    | if (.reason | type) == "string" and (.reason as $r | {
            "0": [""],
            "1": ["guard", "advertisement", "flush-or-fua-issued", "discard-issued", "discard-accepted", "readback",
                "trace-incomplete", "backing-not-flushed"],
            "3": ["no-block-trace"]}[$rc | tostring] // [] | index([$r])) != null
      then . else error("no such result") end' <<<"$out" 2>/dev/null) || end fail interrupted
guest_json=$json
((guarded == 0)) || end fail guard
case $rc in
    0) end pass "" ;;
    1) end fail "$(jq -r .reason <<<"$json")" ;;
    3) end unsupported no-block-trace ;;
esac
