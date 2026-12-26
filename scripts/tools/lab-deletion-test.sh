#!/usr/bin/env bash
# Checks lab.sh's deletions (docs/issues/14, S5-S6; docs/issues/13, S13): delete_volume, the write
# campaign's start, write_volume and its restore, extracted from lab.sh, against fake VMs and a
# fake metadata service that record every call. Also what partition-test, domain-drain-test and
# chaos put back when they are cut short. Run by `make lint`.
#
# The stubs are called indirectly, which shellcheck 0.9 (CI) takes for unreachable.
# shellcheck disable=SC2317
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "lab-deletion-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
export LOCAL_STATE_DIR=$t/lab
# shellcheck source=../lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"
export chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
export chunk_isr_nodes='if ((.isrRefs // []) | length) > 0 then [.isrRefs[].node] else (.isr // []) end'
ensure_identity_active() { :; }
# The functions under test: lab.sh runs commands when sourced.
extract() { # FUNCTION [SCRIPT]
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/${2:-lab.sh}"
}
for f in valid_id transient cmd_vol data_vms lost meta_try meta_retry meta_failed release_lab_volume volume_nodes volume_detach detach_all delete_volume pending_for owed_by \
    delete_wbench write_volume write_start write_restore write_reset write_whole; do
    # shellcheck source=/dev/null
    source <(extract "$f")
    declare -F "$f" >/dev/null || {
        echo "FAIL: $f not found in lab.sh"
        exit 1
    }
done
# Above the real time a case takes, below a fake sleep (5 s): two polls, then the time-out.
export TOMBSTONE_WAIT=3 VOL=vol1
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0
n=0

# The fake lab, in the case's directory $w:
#   down/VM       VM's node is not running        lost/VM       ssh to VM loses its connection
#   attached/VM   the volume attached on VM       detach-fails/VM   node.sh detach fails
#   meta/ID       volume ID's record (get)        volumes       the ids ListVolumes gives, in order
#   polls         the tombstone listings, one a call, the last one repeated: gone, pending NODES...,
#                 fail RC, unknown
#   store         the UUID of fl-b's present store
#   owes          "ID NODE..." a line: also listed, the deletion of ID pending for the nodes, until a listing
#                 finds $w/owes-for used up (a count of listings; without it, for good)
# and knobs: delete-err, start-fails, alive-after, placement. Every call goes to $w/calls.
rec() { echo "$*" >>"$w/calls"; }

run_on_vm() {
    local vm=$1 script=${2##*/} vol
    shift 2
    vol=$(sed -n 's/.*VOLUME=\([^ ]*\).*/\1/p' <<<"${ENV_VARS:-}")
    rec "run_on_vm $vm $script $*"
    [[ ! -e $w/lost/$vm ]] || return 255
    case "$script $1" in
        "node.sh detach")
            [[ ! -e $w/detach-fails/$vm ]] || return 1
            [[ ! -e $w/down/$vm ]] || {
                echo "not running"
                return 3
            }
            if [[ $(cat "$w/attached/$vm" 2>/dev/null) == "$vol" ]]; then
                rm "$w/attached/$vm"
                echo detached
            else
                echo "not attached"
            fi
            ;;
    esac
}

vssh() {
    local vm=$1
    shift
    rec "vssh $vm $*"
    [[ ! -e $w/lost/$vm ]] || return 255
    case "$*" in
        *"is-active --quiet flaminio-node"*) [[ -e $w/c-active ]] || return 3 ;;
    esac
}

metactl() {
    shift 2
    rec "metactl $*"
    [[ ! -e $w/lost/$VM_A ]] || return 255
    case "$1" in
        delete)
            if [[ -e $w/delete-transient ]]; then
                rm "$w/delete-transient"
                echo "flaminio-meta: rpc error: code = DeadlineExceeded" >&2
                return 1
            fi
            if [[ -e $w/delete-err ]]; then
                cat "$w/delete-err" >&2
                return 1
            fi
            echo "$2" >"$w/deleted"
            [[ -e $w/meta/$2 ]] || {
                echo "flaminio-meta: rpc error: code = NotFound desc = not found: volume \"$2\"" >&2
                return 1
            }
            rm "$w/meta/$2"
            ;;
        get)
            [[ -e $w/meta/$2 ]] || {
                echo "flaminio-meta: rpc error: code = NotFound desc = not found: volume \"$2\"" >&2
                return 1
            }
            cat "$w/meta/$2"
            ;;
        unhold)
            [[ ! -e $w/unhold-err ]] || {
                cat "$w/unhold-err" >&2
                return 1
            }
            ;;
        volumes) jq -R . "$w/volumes" | jq -sc '{ids: .}' ;;
        tombstones)
            local a
            a=$(head -1 "$w/polls" 2>/dev/null || true)
            # Nothing is pending before a deletion.
            [[ $a != "pending "* || -e $w/deleted ]] || { echo "{}"; return 0; }
            if [[ -e $w/owes ]]; then
                a=$(cat "$w/owes-for" 2>/dev/null || echo 99)
                ((a > 0)) || { echo "{}"; return 0; }
                echo $((a - 1)) >"$w/owes-for"
                jq -Rc 'split(" ") | {volume: .[0], pending: .[1:]}' "$w/owes" | jq -sc '{tombstones: .}'
                return 0
            fi
            if (($(wc -l <"$w/polls" 2>/dev/null || echo 0) > 1)); then
                tail -n +2 "$w/polls" >"$w/polls.next" && mv "$w/polls.next" "$w/polls"
            fi
            case $a in
                "" | gone) echo "{}" ;;
                "pending "*)
                    # shellcheck disable=SC2086 # the nodes, one argument each
                    jq -cn --arg v "$(cat "$w/deleted")" '{tombstones: [{volume: $v, nodes: ["fl-a", "fl-b", "fl-c"], pending: $ARGS.positional}]}' \
                        --args ${a#pending }
                    ;;
                "fail "*)
                    echo "flaminio-meta: rpc error: code = Unavailable" >&2
                    return "${a#fail }"
                    ;;
                "error "*)
                    echo "flaminio-meta: rpc error: code = ${a#error }" >&2
                    return 1
                    ;;
                unknown)
                    echo 'flaminio-meta: unknown command "tombstones"' >&2
                    return 1
                    ;;
            esac
            ;;
        nodes)
            local polls e
            # $w/nodes-errs: an error code per poll, before any answer.
            e=$(head -1 "$w/nodes-errs" 2>/dev/null || true)
            if [[ -n $e ]]; then
                tail -n +2 "$w/nodes-errs" >"$w/nodes-errs.next" && mv "$w/nodes-errs.next" "$w/nodes-errs"
                [[ $e == bad-json ]] && { echo "not json"; return 0; }
                echo "flaminio-meta: rpc error: code = $e desc = x" >&2
                return 1
            fi
            polls=$(($(cat "$w/nodes-polls" 2>/dev/null || echo 0) + 1))
            echo "$polls" >"$w/nodes-polls"
            if ((polls > $(cat "$w/alive-after" 2>/dev/null || echo 0))); then
                rec "alive"
                echo '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true}]}'
            else
                echo '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b"}]}'
            fi | jq -c --arg s "$(cat "$w/store" 2>/dev/null || true)" 'if $s != "" then .nodes[1].storeUuid = $s else . end'
            ;;
        create) jq -c '{volume: {chunks: map({replicas: .})}}' <<<"$(cat "$w/placement" 2>/dev/null || echo '[["fl-b"]]')" ;;
    esac
}

cmd_node() {
    rec "cmd_node $1 $2 FORMAT=${FORMAT:-unset}"
    [[ ! -e $w/start-fails ]] || return 1
    case "$1" in
        up) rm -f "$w/down/$2" ;;
        down) touch "$w/down/$2" ;;
    esac
}
ensure_node_c() {
    rec "ensure_node_c FORMAT=${FORMAT:-unset}"
    rm -f "$w/down/$VM_C"
}
attach_wbench() { rec "attach_wbench $1"; }
# ensure_node_c's own (the real one, in its cases), and write_reset's.
cmd_agent() {
    [[ ! -e $w/claim-lost ]] || return 255
    cat "$w/claim" 2>/dev/null || echo /dev/vdb
}
node_env() { echo "NODE=$1"; }
run_on_host() { rec "run_on_host $*"; }
host_drop_caches() { :; }
sleep() { SECONDS=$((SECONDS + ${1%.*})); }

# run WHAT RC CODE: runs CODE in a new fake lab where fl-c exists, every node runs, and the
# tombstone goes at the first listing; with errexit, as lab.sh runs; it must exit RC.
run() {
    n=$((n + 1))
    w=$t/case.$n
    mkdir -p "$w/down" "$w/lost" "$w/attached" "$w/meta" "$w/detach-fails" \
        "$LOCAL_STATE_DIR/$VM_C"
    touch "$LOCAL_STATE_DIR/$VM_C/created" "$w/calls" "$w/volumes"
    what=$1
    (
        set -e
        eval "$3"
    ) >"$w/out" 2>"$w/err"
    rc=$?
    if [[ $rc != "$2" ]]; then
        echo "FAIL: $what: exit $rc, want $2 ($(tail -2 "$w/err" | tr '\n' ' '))"
        failed=1
    fi
}

# called PATTERN [no]: the last case made a call matching PATTERN (or none, with "no").
called() {
    local found=0
    grep -qE -- "$1" "$w/calls" && found=1
    if [[ ${2:-} == no ]] && ((found)); then
        echo "FAIL: $what: a call matches '$1': $(grep -E -- "$1" "$w/calls" | head -1)"
        failed=1
    elif [[ ${2:-} != no ]] && ((!found)); then
        echo "FAIL: $what: no call matches '$1'"
        failed=1
    fi
}

# said PATTERN [no]: the last case's errors match PATTERN (or do not, with "no").
said() {
    local found=0
    grep -qE -- "$1" "$w/err" && found=1
    if [[ ${2:-} == no ]] && ((found)); then
        echo "FAIL: $what: it said '$1'"
        failed=1
    elif [[ ${2:-} != no ]] && ((!found)); then
        echo "FAIL: $what: it did not say '$1' ($(tail -2 "$w/err" | tr '\n' ' '))"
        failed=1
    fi
}

fail() {
    echo "FAIL: $what: $*"
    failed=1
}

# A volume's record, its chunks' replicas as JSON arrays: record ID '["fl-a","fl-b"]' ...
record() {
    local id=$1
    shift
    printf '%s\n' "$@" | jq -sc '{volume: {chunks: map({replicas: .})}}' >"$w/meta/$id"
}

# --- delete_volume (S5; docs/issues/13, S13) ---

run "delete" 0 'record vol1 "[\"fl-a\",\"fl-b\"]"; echo vol1 >"$w/attached/fl-b"; printf "pending fl-a fl-b\npending fl-b\ngone\n" >"$w/polls"; TOMBSTONE_WAIT=9 delete_volume vol1'
called "run_on_vm fl-c node.sh detach"
called "metactl delete vol1"
said "they list only the stores that the nodes have now"
[[ $(tail -3 "$w/calls" | sort -u) == "metactl tombstones" ]] || fail "it did not wait for every sweep"
called "cmd_node|ensure_node_c" no

run "a detach that fails: no metadata delete" 1 'record vol1 "[\"fl-a\"]"; touch "$w/detach-fails/fl-b"; delete_volume vol1'
called "metactl delete" no
run "a lost connection at the detach: 255" 255 'record vol1 "[\"fl-a\"]"; touch "$w/lost/fl-c"; delete_volume vol1'
called "metactl delete" no
said "fl-c: its VM may be off"
run "a volume the metadata service does not know: NotFound goes on" 0 'delete_volume vol1'
run "the metadata delete fails" 1 'record vol1 "[\"fl-a\"]"; echo "flaminio-meta: rpc error: code = Unavailable" >"$w/delete-err"; delete_volume vol1'
called "metactl tombstones" no
said "code = Unavailable"

run "the campaign's node stopped with a raw disk, wbench deleted before: formatted" 0 'touch "$w/down/fl-b"; delete_wbench fl-b'
called "cmd_node up fl-b FORMAT=1"
# A formatted store is another one, and could never confirm.
run "the campaign's node stopped with copies of wbench: started as it is, to sweep them" 0 \
    'record wbench "[\"fl-b\"]"; touch "$w/down/fl-b"; printf "pending fl-b\npending fl-b\ngone\n" >"$w/polls"; delete_wbench fl-b'
called "cmd_node up fl-b FORMAT=0"
called "FORMAT=1" no
run "the campaign's node stopped (the \$VOL removal): as it is, the campaign goes on" 0 \
    'record vol1 "[\"fl-b\",\"fl-a\"]"; echo vol1 >"$w/volumes"; touch "$w/down/fl-b"; printf "pending fl-a fl-b\ngone\n" >"$w/polls"; write_start fl-b'
called "cmd_node up fl-b FORMAT=0"
called "FORMAT=1" no
run "a stopped node, and a listing that fails: it is not started" 1 \
    'record wbench "[\"fl-b\"]"; touch "$w/down/fl-b"; echo "error Internal" >"$w/polls"; delete_wbench fl-b'
called "cmd_node" no
run "the campaign's node stopped, with another volume's copies to delete: not formatted" 1 \
    'touch "$w/down/fl-b" "$w/start-fails"; echo "v9 fl-b" >"$w/owes"; delete_wbench fl-b'
called "cmd_node up fl-b FORMAT=0"
called "FORMAT=1" no
said "its store still has copies to delete: v9 \(deleted\)"
said "If its disk is raw, that store is gone and can never confirm"
run "a listing that fails after a start: no node is named" 1 \
    'record wbench "[\"fl-b\"]"; touch "$w/down/fl-b"; printf "pending fl-b\nfail 1\n" >"$w/polls"; delete_wbench fl-b'
said "wbench still pending for \(unknown: the last listing failed\)"
run "fl-c as the campaign's node, stopped: formatted, by the serial disk" 0 \
    'touch "$w/down/fl-c"; delete_wbench fl-c'
called "cmd_node up fl-c FORMAT=1"
called "ensure_node_c" no
run "another node stopped during a campaign: started as it is" 0 \
    'record wbench "[\"fl-b\"]"; touch "$w/down/fl-a"; delete_wbench fl-b'
called "cmd_node up fl-a FORMAT=0"
called "FORMAT=1" no
run "fl-c stopped during vol delete: started as it is" 0 'record vol1 "[\"fl-c\"]"; touch "$w/down/fl-c"; delete_volume vol1'
called "ensure_node_c FORMAT=0"
called "FORMAT=1" no
run "a failed start" 1 'record vol1 "[\"fl-a\"]"; touch "$w/down/fl-a" "$w/start-fails"; RERUN="make vol-delete" delete_volume vol1'
said "starting fl-a's node failed \(exit 1\): fix it, then run again: make vol-delete"
run "fl-c's start, a lost connection: 255" 255 \
    'source <(extract ensure_node_c); touch "$w/lost/fl-c"; ensure_node_c'
called "node.sh up" no
run "fl-c stopped, lost during its claim: 255" 255 \
    'source <(extract ensure_node_c); record vol1 "[\"fl-c\"]"; touch "$w/down/fl-c" "$w/claim-lost"; delete_volume vol1'
said "lost the connection to fl-c"
called "node.sh up" no
run "fl-c's start, no disk claimed" 1 'source <(extract ensure_node_c); echo "error" >"$w/claim"; ensure_node_c'
said "claimed no disk"
called "node.sh up" no
run "fl-c's start" 0 'source <(extract ensure_node_c); ensure_node_c'
called "run_on_vm fl-c node.sh up"
run "fl-c's node running" 0 'source <(extract ensure_node_c); touch "$w/c-active"; ensure_node_c'
called "node.sh up" no
run "pending for fl-c: waited for as any node" 0 \
    'record vol1 "[\"fl-c\"]"; printf "pending fl-c fl-a\npending fl-c\ngone\n" >"$w/polls"; TOMBSTONE_WAIT=9 delete_volume vol1'
[[ $(grep -c "metactl tombstones" "$w/calls") == 3 ]] || fail "it did not wait for fl-c"
run "a failed listing, then gone" 0 'record vol1 "[\"fl-a\"]"; printf "fail 1\ngone\n" >"$w/polls"; delete_volume vol1'
run "a lost connection at a listing, then gone" 0 'record vol1 "[\"fl-a\"]"; printf "fail 255\ngone\n" >"$w/polls"; delete_volume vol1'
run "the sweeps never confirm: time-out" 1 'record vol1 "[\"fl-a\"]"; echo "pending fl-a" >"$w/polls"; delete_volume vol1'
said "pending for fl-a after 3 s"
said "make node-up"
said "gone for good, .*: flaminio-meta fail-node NODE REASON, then forget NODE REASON"
run "fl-c never confirms: time-out, named, with what to run again" 1 \
    'record wbench "[\"fl-c\",\"fl-a\"]"; printf "pending fl-a fl-c\npending fl-c\n" >"$w/polls"; RERUN="RESUME=/x make bench-writes" delete_wbench fl-b'
said "wbench still pending for fl-c after 3 s"
said "fl-c: make data-node-up"
said "then run again: RESUME=/x make bench-writes"
for code in DeadlineExceeded Canceled; do
    run "a listing that fails with $code, then gone" 0 'record vol1 "[\"fl-a\"]"; printf "error '"$code"'\ngone\n" >"$w/polls"; delete_volume vol1'
    run "an alive poll that fails with $code, then alive" 0 'echo '"$code"' >"$w/nodes-errs"; write_volume fl-b 1'
    called "attach_wbench fl-b"
done
run "an alive poll that fails with Internal: stops" 1 'echo Internal >"$w/nodes-errs"; write_volume fl-b 1'
said "code = Internal"
called "metactl create" no
run "a listing that fails otherwise: stops at once" 1 'record vol1 "[\"fl-a\"]"; printf "error Internal\ngone\n" >"$w/polls"; delete_volume vol1'
said "code = Internal"
[[ $(grep -c "metactl tombstones" "$w/calls") == 1 ]] || {
    echo "FAIL: $what: it listed again after the error"
    failed=1
}
run "time-out after a failed listing: its error" 1 'record vol1 "[\"fl-a\"]"; printf "pending fl-a\nfail 1\n" >"$w/polls"; delete_volume vol1'
said "the last listing of the tombstones failed: .*code = Unavailable"
run "time-out after a lost connection: 255" 255 'record vol1 "[\"fl-a\"]"; printf "pending fl-a\nfail 255\n" >"$w/polls"; delete_volume vol1'
run "an older flaminio-meta" 1 'record vol1 "[\"fl-a\"]"; echo unknown >"$w/polls"; delete_volume vol1'
said "make meta-up"
# Volumes on the physical nodes (#84): run_on_phys is the fake VMs' run_on_vm.
# $w/phys-lost: the connection to the server goes at the first step, for good.
# $w/phys-late: that step still succeeds.
run_on_phys() {
    if [[ $3 != status && (-e $w/phys-lost || -e $w/phys-late) ]]; then
        echo >"$w/phys-lost.now"
        [[ -e $w/phys-late ]] || return 255
    fi
    run_on_vm "$@"
}
phys_snapshot() {
    rec "snapshot $1"
    [[ ! -e $w/phys-lost.now ]] || return 255
    # gymreel: scripts/lab.conf's guard on rhythm-backup. $w/restarts: a container restarts at that call.
    echo "/gymreel-api 1 $(cat "$w/container" 2>/dev/null || echo running) t $([[ ! -e $w/restarts ]] || grep -c "node.sh $(cat "$w/restarts")" "$w/calls") 0"
}
mkdir -p "$LOCAL_STATE_DIR/phys/rhythm" "$LOCAL_STATE_DIR/phys/rhythm-backup"
touch "$LOCAL_STATE_DIR/phys/rhythm/member" "$LOCAL_STATE_DIR/phys/rhythm-backup/member"
run "on the physical nodes alone: no VM is asked" 0 \
    'touch "$w/down/fl-a" "$w/down/fl-b"; echo vol1 >"$w/attached/rhythm"
     record vol1 "[\"rhythm\",\"rhythm-backup\"]"; printf "pending rhythm\ngone\n" >"$w/polls"; delete_volume vol1'
called "run_on_vm fl-" no
for node in rhythm rhythm-backup; do
    called "run_on_vm $node node.sh detach"
done
run "deleted already, pending on a physical node: finished there" 0 \
    'touch "$w/down/fl-a"; echo vol1 >"$w/deleted"; printf "pending rhythm\ngone\n" >"$w/polls"; delete_volume vol1'
called "run_on_vm rhythm node.sh detach"
called "run_on_vm fl-" no
run "on a VM and a physical node: both kinds" 0 \
    'record vol1 "[\"fl-a\",\"rhythm\"]"; echo gone >"$w/polls"; delete_volume vol1'
called "run_on_vm fl-a node.sh detach"
called "run_on_vm rhythm node.sh detach"
run "on VMs, with physical members: the VMs only" 0 'record vol1 "[\"fl-a\"]"; echo gone >"$w/polls"; delete_volume vol1'
called "run_on_vm rhythm" no
run "a stopped physical node that holds nothing of it" 0 \
    'touch "$w/down/rhythm-backup"; record vol1 "[\"rhythm\"]"; echo gone >"$w/polls"; delete_volume vol1'
called "rhythm-backup" no
run "no record and no tombstone: no VM's node is asked or started" 0 \
    'touch "$w/down/fl-a"; echo gone >"$w/polls"; delete_volume vol1'
called "run_on_vm fl-|cmd_node" no
run "a physical node that is not running: nothing deleted" 1 \
    'touch "$w/down/rhythm-backup"; record vol1 "[\"rhythm\",\"rhythm-backup\"]"; delete_volume vol1'
said "scripts/lab.sh phys node-up rhythm-backup"
called "metactl delete" no
called "cmd_node" no
run "a record that cannot be read: nothing deleted" 1 'echo "not json" >"$w/meta/vol1"; delete_volume vol1'
called "metactl delete|node.sh" no
target() { jq -c --arg t "$2" '.volume.target = $t' "$w/meta/$1" >"$w/x" && mv "$w/x" "$w/meta/$1"; }
run "attached on a physical node, replicas on VMs: detached there" 0 \
    'record vol1 "[\"fl-a\"]"; target vol1 rhythm; echo gone >"$w/polls"; delete_volume vol1'
called "run_on_vm rhythm node.sh detach"
run "attached on a VM, replicas on physical nodes: detached there" 0 \
    'record vol1 "[\"rhythm\"]"; target vol1 fl-a; echo gone >"$w/polls"; delete_volume vol1'
called "run_on_vm fl-a node.sh detach"
run "a container already down: nothing deleted" 1 \
    'echo exited >"$w/container"; record vol1 "[\"rhythm\"]"; delete_volume vol1'
called "metactl delete|node.sh" no
run "a container restarts at the detach: nothing deleted" 1 \
    'echo detach >"$w/restarts"; record vol1 "[\"rhythm\"]"; delete_volume vol1'
said "stopped or restarted"
called "metactl delete" no
run "the server is lost at the detach: no 255, on which a campaign resumes" 1 \
    'touch "$w/phys-lost"; record vol1 "[\"rhythm\"]"; delete_volume vol1'
said "the connection was lost.*check them now"
called "metactl delete" no
run "the server is lost after a detach that succeeded: not a success" 1 \
    'touch "$w/phys-late"; record vol1 "[\"rhythm\"]"; delete_volume vol1'
said "check them now"
called "metactl delete" no
rm "$LOCAL_STATE_DIR/phys/rhythm-backup/member"
run "attached on a physical node that is no member here: nothing deleted" 1 \
    'record vol1 "[\"rhythm\"]"; target vol1 rhythm-backup; delete_volume vol1'
said "rhythm-backup, which is no member"
called "metactl delete|node.sh" no
rm -r "$LOCAL_STATE_DIR/phys"
run "on physical nodes, with no member here: nothing deleted" 1 'record vol1 "[\"rhythm\"]"; delete_volume vol1'
called "metactl delete|node.sh" no
# --- The campaign's start, the restore, write_volume (S6) ---

run "another volume on the campaign's node: stops before anything" 1 \
    'record vol1 "[\"fl-b\"]"; record x "[\"fl-a\"]" "[\"fl-b\"]"; record y "[\"fl-a\"]"
     jq -c ".volume.chunks[0].movingTo = \"fl-b\"" "$w/meta/y" >"$w/y" && mv "$w/y" "$w/meta/y"
     record z "[\"fl-a\"]"; record wbench "[\"fl-b\"]"
     printf "vol1\nx\ny\nz\nwbench\n" >"$w/volumes"; touch "$w/down/fl-b"; write_start fl-b'
said "fl-b holds replicas of x y,"
called "FORMAT=1" no
called "metactl delete" no
called "node.sh" no
run "only \$VOL on the campaign's node: removed" 0 'record vol1 "[\"fl-b\"]"; echo vol1 >"$w/volumes"; write_start fl-b'
called "metactl delete vol1"
# released ID NODE [STORE]: a move left a copy of ID's first chunk on NODE, in its store s1.
released() { jq -c --arg n "$2" --arg s "${3:-s1}" '.volume.chunks[0].releasedRefs += [{node: $n, deviceUuid: $s}]' "$w/meta/$1" >"$w/x" && mv "$w/x" "$w/meta/$1"; }
run "copies of other volumes to delete on the campaign's node: stops before anything" 1 \
    'record vol1 "[\"fl-b\"]"; record z "[\"fl-a\"]"; record y "[\"fl-a\"]"; released z fl-b; released y fl-c
     printf "vol1\nz\ny\n" >"$w/volumes"; printf "v9 fl-a fl-b\nv8 fl-a\n" >"$w/owes"; write_start fl-b'
said "fl-b still has copies to delete: v9 \(deleted\), z \(moved away\);"
called "metactl delete|node.sh|cmd_node" no
for store in s1 ""; do
    run "copies to delete in the present store '$store'" 1 'echo "'"$store"'" >"$w/store"; record z "[\"fl-a\"]"; released z fl-b; echo z >"$w/volumes"; write_start fl-b'
    said "fl-b still has copies to delete: z \(moved away\);"
    said "an earlier store" no
done
run "copies in an earlier store: told, and the campaign goes on" 0 'echo s2 >"$w/store"; record z "[\"fl-a\"]"; released z fl-b; echo z >"$w/volumes"; write_start fl-b'
said "copies of z wait for an earlier store of fl-b, which is gone: not counted"
said "deleting the volume leaves its id taken"
run "the listing of the tombstones raced a confirmation" 0 'printf "error Aborted\ngone\n" >"$w/polls"; write_start fl-b'
run "copies in an earlier store, while a reset waits: told once" 0 'echo s2 >"$w/store"; record z "[\"fl-a\"]"; released z fl-b; echo z >"$w/volumes"; echo "v9 fl-b" >"$w/owes"; echo 3 >"$w/owes-for"; TOMBSTONE_WAIT=20; delete_wbench fl-b'
[[ $(grep -c "wait for an earlier store" "$w/err") == 1 ]] || fail "told $(grep -c "wait for an earlier store" "$w/err") times"
run "copies in an earlier store and in the present one" 1 'echo s2 >"$w/store"; record z "[\"fl-a\"]"; released z fl-b; released z fl-b s2; echo z >"$w/volumes"; write_start fl-b'
run "a listing of the nodes that fails" 1 'echo Internal >"$w/nodes-errs"; record z "[\"fl-a\"]"; echo z >"$w/volumes"; write_start fl-b'
said "nodes: .*code = Internal"
run "copies of wbench and \$VOL to delete: the campaign waits for those itself" 0 \
    'record vol1 "[\"fl-a\"]"; record wbench "[\"fl-a\"]"; released vol1 fl-b; released wbench fl-b
     printf "vol1\nwbench\n" >"$w/volumes"; printf "wbench fl-b\n" >"$w/owes"; write_start fl-b'
called "metactl delete vol1"
run "\$VOL's deletion cut short: gone on with" 0 'echo "vol1 fl-b" >"$w/owes"; echo 3 >"$w/owes-for"; TOMBSTONE_WAIT=9 write_start fl-b'
called "metactl delete vol1"
[[ $(tail -1 "$w/calls") == "metactl tombstones" && $(cat "$w/owes-for") == 0 ]] || fail "it did not wait for vol1's copies"
run "\$VOL elsewhere: removed too" 0 'record vol1 "[\"fl-a\"]"; echo vol1 >"$w/volumes"; write_start fl-b'
called "metactl delete vol1"
run "a volume gone since the listing: skipped" 0 'record vol1 "[\"fl-a\"]"; printf "ghost\nvol1\n" >"$w/volumes"; write_start fl-b'
called "metactl delete vol1"
run "no \$VOL: nothing removed" 0 'record z "[\"fl-a\"]"; echo z >"$w/volumes"; write_start fl-b'
called "metactl delete" no
run "the restore" 0 'record wbench "[\"fl-b\"]"; write_restore fl-b'
called "drain" no
called "cmd_node up fl-b FORMAT=1"
run "wbench created once the campaign's node is alive" 0 'echo 2 >"$w/alive-after"; write_volume fl-b 1'
[[ $(grep -A1 "^alive$" "$w/calls" | tail -1) == "metactl create wbench 16G 1 1 256M fl-b" ]] || {
    echo "FAIL: $what: create before the node was alive: $(tr '\n' ';' <"$w/calls")"
    failed=1
}
called "attach_wbench fl-b"
run "a lost connection at the alive poll: 255" 255 'touch "$w/lost/fl-a"; write_volume fl-b 1'
called "metactl create" no
run "an Unavailable alive poll, then alive" 0 'printf "Unavailable\nUnavailable\n" >"$w/nodes-errs"; write_volume fl-b 1'
called "attach_wbench fl-b"
run "another error at the alive poll: stops at once" 1 'echo PermissionDenied >"$w/nodes-errs"; write_volume fl-b 1'
said "code = PermissionDenied"
[[ $(grep -c "metactl nodes" "$w/calls") == 1 ]] || {
    echo "FAIL: $what: polled again after the error"
    failed=1
}
run "an unreadable alive poll: stops" 1 'echo bad-json >"$w/nodes-errs"; write_volume fl-b 1'
said "reading the nodes failed"
called "metactl create" no
run "the campaign's node never alive" 1 'echo 1000 >"$w/alive-after"; write_volume fl-b 1'
called "metactl create" no
run "a chunk without a replica on the campaign's node" 1 \
    'echo "[[\"fl-b\",\"fl-a\"],[\"fl-a\",\"fl-c\"]]" >"$w/placement"; write_volume fl-b 2'
called "attach_wbench" no

run "a record jq cannot read: stops" 1 'echo "not json" >"$w/meta/x"; echo x >"$w/volumes"; write_start fl-b'
said "reading x's record failed"
# Before each format, the node's store has nothing left to delete.
for step in "write_reset fl-b raw 1" "write_whole fl-b flaminio 1" "write_restore fl-b"; do
    run "$step: another volume's copies to delete, gone in time" 0 'echo "v9 fl-b" >"$w/owes"; echo 3 >"$w/owes-for"; TOMBSTONE_WAIT=20; '"$step"
    [[ $(cat "$w/owes-for") == 0 ]] || fail "it did not wait for them"
    run "$step: another volume's copies to delete, that stay" 1 'record z "[\"fl-a\"]"; released z fl-b; echo z >"$w/volumes"; '"$step"
    said "fl-b still has copies to delete after 3 s: z \(moved away\)"
    called "cmd_node|bench-writes.sh" no
done
# The resets delete wbench as the campaign's: a stopped campaign node that holds none starts formatted.
for step in "write_reset fl-b raw 1" "write_whole fl-b flaminio 1" "write_restore fl-b"; do
    run "$step: the campaign's node, stopped" 0 'touch "$w/down/fl-b"; '"$step"
    [[ $(grep -m1 "cmd_node up fl-b" "$w/calls") == "cmd_node up fl-b FORMAT=1" ]] || {
        echo "FAIL: $what: the first start of fl-b is not formatted: $(grep -m1 "cmd_node up fl-b" "$w/calls")"
        failed=1
    }
    # wbench is deleted before the campaign's node stops.
    (($(grep -n "metactl delete wbench" "$w/calls" | cut -d: -f1) < $(grep -n "cmd_node down fl-b" "$w/calls" | cut -d: -f1))) || {
        echo "FAIL: $what: the node stopped before wbench was deleted"
        failed=1
    }
done
run "a metadata delete that fails with DeadlineExceeded once" 0 'record vol1 "[\"fl-a\"]"; touch "$w/delete-transient"; delete_volume vol1'
[[ $(grep -c "metactl delete vol1" "$w/calls") == 2 ]] || {
    echo "FAIL: $what: not retried"
    failed=1
}
# Ids that are not ids go nowhere, in any deletion.
for vol in "v x" "v;id" "v
id" ""; do
    run "delete_volume '$vol': refused" 1 'delete_volume "'"$vol"'"'
    run "vol delete '$vol': refused" 1 'VOL="'"$vol"'" cmd_vol delete'
    [[ ! -s $w/calls ]] || {
        echo "FAIL: $what: $(head -1 "$w/calls")"
        failed=1
    }
done
# vol detach says what it found.
run "vol detach" 0 'echo vol1 >"$w/attached/fl-b"; cmd_vol detach b'
[[ $(tail -1 "$w/calls") == "metactl unhold vol1 fl-b" ]] || { echo "FAIL: $what: no unhold after the detach"; failed=1; }
run "vol detach, not attached" 0 'cmd_vol detach b'
called "metactl unhold vol1 fl-b"
run "vol detach, a failed unhold" 1 'echo "rpc error: code = Unimplemented desc = x" >"$w/unhold-err"; cmd_vol detach b'
said "still held"
run "vol detach, the volume is deleted" 0 'echo "rpc error: code = NotFound desc = x" >"$w/unhold-err"; cmd_vol detach b'
run "vol detach, node not running" 1 'touch "$w/down/fl-b"; cmd_vol detach b'
said "fl-b: not running"
called "metactl unhold" no
run "vol detach, an error" 1 'touch "$w/detach-fails/fl-b"; cmd_vol detach b'
said "fl-b: exit 1"
called "metactl unhold" no
run "vol detach, lost" 255 'touch "$w/lost/fl-b"; cmd_vol detach b'
# The test volume lets go before a CSI test or a benchmark: unheld where its node answered.
run "release_lab_volume" 0 'touch "$w/down/fl-b"; release_lab_volume'
called "metactl unhold vol1 fl-a"
called "metactl unhold vol1 fl-b" no
run "release_lab_volume, a failed unhold" 0 'echo x >"$w/unhold-err"; release_lab_volume'

# --- drain-test and resync.sh: the node that the chunks left deletes its copies (docs/issues/13) ---
for f in copies_on_disk no_releases left_nothing_on cmd_drain_test chunks_on; do
    # shellcheck source=/dev/null
    source <(extract "$f")
done
# $w/copies/VM: what node.sh copies prints there, one line a call, the last one repeated.
# $w/leaves NODE: a drain leaves a release on NODE; it goes when NODE's copies are listed empty, unless
# $w/unconfirmed; with $w/lies, at any listing.
eval "deletion_$(declare -f run_on_vm)"
run_on_vm() {
    local f=$w/copies/$1
    [[ ${2##*/} == node.sh && $3 == copies ]] || { deletion_run_on_vm "$@"; return; }
    [[ $4 == "$VOL" ]] || return 9
    [[ -s $f ]] || return 3
    rec "copies $1 $(head -1 "$f")"
    head -1 "$f"
    [[ ($(head -1 "$f") != ok && ! -e $w/lies) || -e $w/unconfirmed ]] || jq -c 'del(.volume.chunks[].releasedRefs)' "$w/meta/$VOL" >"$w/x"
    [[ ! -s $w/x ]] || mv "$w/x" "$w/meta/$VOL"
    (($(wc -l <"$f") == 1)) || { tail -n +2 "$f" >"$f.next" && mv "$f.next" "$f"; }
}
eval "deletion_$(declare -f metactl)"
metactl() {
    deletion_metactl "$@" || return
    case "$3 ${4:-}" in
        "drain fl-b") record vol1 '["fl-a","fl-c"]'; released vol1 fl-b ;;
        "drain fl-c") record vol1 '["fl-a","fl-b"]'; released vol1 fl-c ;;
        "move "*) record vol1 '["fl-b"]'; released vol1 fl-a ;;
    esac
}
ensure_nodes() { :; }
wait_isr_full() { :; }
node_device() { echo /dev/ublkb1; }
write_load() { rec "write_load $1"; }
lab_of_drains() { # FL-B'S LISTS FL-C'S LISTS
    mkdir "$w/copies"
    printf "%b\n" "$1" >"$w/copies/fl-b"
    printf "%b\n" "$2" >"$w/copies/fl-c"
    record vol1 '["fl-a","fl-b"]'
    eval 'cmd_vol() { rec "cmd_vol $*"; }'
}
export held="ok h:0:5"
run "drain-test" 0 'lab_of_drains "$held\n$held\nok" "$held\nok"; cmd_drain_test'
[[ $(grep -nE "^copies fl-b ok$" "$w/calls" | cut -d: -f1) -lt $(grep -n "^cmd_node down" "$w/calls" | head -1 | cut -d: -f1) ]] ||
    fail "fl-b was stopped before it had deleted its copies"
called "^copies fl-c ok$"
run "drain-test, fl-b keeps its copies" 1 'lab_of_drains "$held" "ok"; cmd_drain_test'
said "timed out after 120s waiting for fl-b to delete its copies of vol1"
called "cmd_node down" no
run "drain-test, fl-b deletes and never confirms" 1 'touch "$w/unconfirmed"; lab_of_drains "$held\nok" "ok"; cmd_drain_test'
said "timed out after 120s waiting for fl-b to delete its copies of vol1"
run "drain-test, fl-b confirms and keeps its copies" 1 'touch "$w/lies"; lab_of_drains "$held" "ok"; cmd_drain_test'
said "timed out after 120s waiting for fl-b to delete its copies of vol1"
run "drain-test, fl-c keeps its copies" 1 'lab_of_drains "$held\nok" "$held"; cmd_drain_test'
said "timed out after 120s waiting for fl-c to delete its copies of vol1"
run "drain-test, fl-b's copies are not listed" 1 'lab_of_drains "ok" "ok"; cmd_drain_test'
said "fl-b lists no copy of vol1"
called "metactl drain" no
run "drain-test, fl-b cannot list its copies" 1 'lab_of_drains "$held" "ok"; : >"$w/copies/fl-b"; cmd_drain_test'
said "fl-b cannot list its copies of vol1"
called "metactl drain" no
run "drain-test, a copy of an earlier move" 1 'lab_of_drains "$held" "ok"; released vol1 fl-c; cmd_drain_test'
said "timed out after 120s waiting for earlier moves' copies of vol1"
called "metactl drain" no
moves=$(sed -n '/^have=$(copies_on_disk/,/^log "reading back/p' "$SCRIPTS/checks/resync.sh")
[[ $moves == *"metactl"*" move "* ]] || { what="resync.sh" && fail "its moves are not found"; }
rx() { echo 0; }
lab_of_moves() { # FL-A'S LISTS
    mkdir "$w/copies"
    printf "%b\n" "$1" >"$w/copies/fl-a"
    record vol1 '["fl-a"]'
}
export TO=fl-b CHUNKS=1
run "resync.sh" 0 'FROM=fl-a; lab_of_moves "$held\n$held\nok"; eval "$moves"'
called "^copies fl-a ok$"
run "resync.sh, the source keeps its copies" 1 'FROM=fl-a; lab_of_moves "$held"; eval "$moves"'
said "timed out after 120s waiting for fl-a to delete its copies of vol1"
run "resync.sh, the source's copies are not listed" 1 'FROM=fl-a; lab_of_moves ok; eval "$moves"'
said "fl-a lists no copy of vol1"
called "metactl move" no
run "resync.sh, the source cannot list its copies" 1 'FROM=fl-a; lab_of_moves ok; : >"$w/copies/fl-a"; eval "$moves"'
said "fl-a cannot list its copies of vol1"
called "metactl move" no

# --- resync.sh's cleanup: a volume that stays is told ---
for f in swept cleanup; do
    # shellcheck source=/dev/null
    source <(extract "$f" checks/resync.sh)
done
control() { rec "control $*"; }
export FROM=fl-a
run "resync.sh's cleanup" 0 'record vol1 "[\"fl-b\"]"; printf "pending fl-a\ngone\n" >"$w/polls"; cleanup'
[[ $(grep -c "metactl tombstones" "$w/calls") == 2 ]] || fail "it did not wait for the sweeps"
said "warning" no
run "resync.sh's cleanup, the volume never made" 0 cleanup
said "warning" no
run "resync.sh's cleanup, a deletion that fails" 0 'record vol1 "[\"fl-b\"]"; echo "rpc error: code = Internal" >"$w/delete-err"; cleanup'
said "vol1 is not deleted: .*code = Internal.*VOL=vol1 make vol-delete"
run "a volume that exists is not swept" 1 'record vol1 "[\"fl-b\"]"; swept'
run "a volume that cannot be read is not swept" 1 'touch "$w/lost/fl-a"; swept'

# What an EXIT trap puts back: every step, though nothing reads the output any more (a Ctrl-C also ends a
# `tee`), a Ctrl-C comes during its first step, and every step fails.
cat >"$t/trap-stubs" <<'STUBS'
set -euo pipefail
source "$SCRIPTS/lib.sh"
rec() {
    echo "$*" >>"$calls"
    [[ $(wc -l <"$calls") != 1 ]] || kill -INT $$
    return 1
}
run_on_vm() { rec "$1 ${2##*/} ${*:3}"; }
probe() { rec "probe $*"; }
metactl() { rec "metactl ${*:3}"; }
zone_of_c() { rec "zone '$1'"; }
STUBS
lost='exec > >(exec true) 2>&1; wait $!' # nothing reads the output from there on
puts_back() { # FUNCTION END RC CALLS: ended by END, it exits RC
    local rc=0 did
    rm -f "$t/$1.calls"
    {
        cat "$t/trap-stubs"
        echo "$lost"
        extract "$1" | awk "/^    (exec 3|trap ')/ { on = 1 } on { print } on && /' EXIT\$/ { exit }"
        echo "$2"
    } >"$t/$1.sh"
    # timeout also undoes an ignored SIGINT, which would end nothing.
    SCRIPTS=$SCRIPTS calls=$t/$1.calls timeout 20 env ${unpipe[@]+"${unpipe[@]}"} bash "$t/$1.sh" 2>"$t/$1.err" || rc=$?
    did=$(tr '\n' ';' <"$t/$1.calls")
    [[ $rc == "$3" && $did == "$4" ]] || {
        echo "FAIL: $1, ended by $2: exit $rc, want $3; put back: $did"
        failed=1
    }
}
# After a failure, and after a Ctrl-C: bash handles the next signal differently in the two.
for end in "exit 1:1" 'kill -INT $$:130'; do
    puts_back cmd_partition "${end%:*}" "${end#*:}" "fl-a partition.sh off;probe fl-a stop reader;probe fl-a stop writer;"
    puts_back cmd_domain_drain_test "${end%:*}" "${end#*:}" "metactl undrain fl-b;metactl undrain fl-c;zone '';"
    puts_back cmd_chaos "${end%:*}" "${end#*:}" "fl-a partition.sh off;fl-a chaos.sh slow off;fl-b partition.sh off;fl-b chaos.sh slow off;"
done
# Where a fault does not end, the trap goes on to the rest.
puts_back cmd_chaos 'run_on_vm() { rec "$1 ${2##*/} ${*:3}"; return 1; }; exit 1' 1 "fl-a partition.sh off;fl-a chaos.sh slow off;fl-b partition.sh off;fl-b chaos.sh slow off;"
# A Ctrl-C during a command whose output is discarded: what is left to do by hand is still said.
lost="" puts_back cmd_domain_drain_test 'quiet() { kill -INT $$; sleep 1; }; quiet >/dev/null 2>&1' 130 "metactl undrain fl-b;metactl undrain fl-c;zone '';"
for what in "undrain fl-b by hand" "undrain fl-c by hand" "clear the zone of fl-c by hand"; do
    grep -q "$what" "$t/cmd_domain_drain_test.err" || {
        echo "FAIL: cmd_domain_drain_test does not say '$what'"
        failed=1
    }
done

# The harness leaves the copies, and their confirmation, to the nodes' sweeps.
for c in $(seq 1 "$n"); do
    ! grep -qE "confirm|node.sh delete" "$t/case.$c/calls" || {
        echo "FAIL: case $c: $(grep -m1 -E "confirm|node.sh delete" "$t/case.$c/calls")"
        failed=1
    }
done

((failed == 0)) || exit 1
echo "lab-deletion-test: ok"
