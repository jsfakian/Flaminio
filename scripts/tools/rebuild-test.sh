#!/usr/bin/env bash
# Checks scripts/checks/rebuild.sh offline: what it refuses before it changes anything, its steps, each failure
# it must see, and what it restores after one. It runs from a copy of the scripts whose lab.sh is a fake that keeps
# the nodes' states, the rebuild policy and the volumes, and records every call. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "rebuild-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v jq >/dev/null || {
    echo "rebuild-test: needs jq"
    exit 1
}
set -uo pipefail
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0 n=0 part="" what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

mkdir -p "$t/repo/scripts/checks"
cp "$scripts/checks/rebuild.sh" "$t/repo/scripts/checks/"
cp "$scripts/lab.conf" "$scripts/lib.sh" "$t/repo/scripts/"
ln -s "$scripts/guest" "$t/repo/scripts/guest"
# The fakes keep, in the case's directory STATE: up/N, N's data plane runs; state/N, its state and reason; draining/N;
# policy; at/V, the nodes with a replica of V besides fl-a; copies/N.V, N's copy of it; held/V, where it is attached;
# written/V, the seed of its data. Time and the service go on at each question to it. Knobs, files of the case:
#   volumes, extra      a listing of volumes; one more node        lost.N, clock.N   it cannot be reached; its clock
#   mode, limit         the identity mode, the maintenance limit   old-meta=N        N's metadata service has no states
#   late=LINES          fl-b fails that many looks later
#   stuck               the rebuild moves nothing                  half              it says it is done, with a volume left
#   self-admit          fl-b is active again by itself             no-sweep=N        N deletes no copy
#   bad-copy=N          what N has of the second volume is wrong   writing=N         the load on N cannot be stopped
#   never-up=N          N's data plane cannot be started
#   fail=PATTERN        the first call that matches fails; fail-all=PATTERN: each one
#   no-answer=PATTERN   the first such call is done, but its answer is lost
#   int=PATTERN         a Ctrl-C arrives during the first such call; int-again=PATTERN: and another, during the first
#                       such call after it
#   then=PATTERN, and COMMAND on a second line   runs COMMAND at the first call that matches
#   piped               the check's output goes to a process that the Ctrl-C ends too
#   full                from the Ctrl-C on, restore.log cannot be written
cat >"$t/repo/scripts/lab.sh" <<'LAB'
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[[ $1 == help ]] || exit 9
echo "usage"
chunk_replica_nodes='[.replicaRefs[].node]'
chunk_isr_nodes='[.isrRefs[].node]'
# The check sources this: $$ is the check's own pid.
echo $$ >"$STATE/pid"
knob() { [[ -e $STATE/$1 ]]; }
has() { [[ $(cat "$STATE/$1" 2>/dev/null) == "$2" ]]; }
interrupt() { kill -INT "$(<"$STATE/pid")" || touch "$STATE/unsent"; }
# The end of what reads the check's output. Not by PIPE, which some callers (CI) have all ignore.
lose_output() {
    kill -KILL "$(<"$STATE/reader")"
    for _ in {1..500}; do kill -0 "$(<"$STATE/reader")" 2>/dev/null || return 0; command sleep 0.01; done
    touch "$STATE/unsent"
}
matches() { knob "$1" && [[ $2 =~ $(head -1 "$STATE/$1") ]]; }
# act CALL: records it, and fails as the case says.
act() {
    echo "$*" >>"$STATE/calls"
    if matches then "$*"; then
        mv "$STATE/then" "$STATE/then.done"
        (cd "$STATE" && eval "$(tail -1 then.done)")
    fi
    if matches int "$*"; then
        rm "$STATE/int"
        ! knob reader || lose_output
        # shellcheck disable=SC2154 # logs: the check's own
        ! knob full || ln -s /dev/full "$logs/restore.log"
        interrupt
    elif ! knob int && matches int-again "$*"; then
        rm "$STATE/int-again"
        interrupt
    fi
    if matches fail "$*"; then rm "$STATE/fail"; echo "failed: $*" >&2; return 1; fi
    ! matches fail-all "$*" || { echo "failed: $*" >&2; return 1; }
}
answered() { ! matches no-answer "$*" || { rm "$STATE/no-answer"; return 255; }; }
valid_id() { [[ $1 =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]]; }
# Time passes faster here.
sleep() {
    ! has state/fl-b MISSING || echo "$1" >>"$STATE/slept"
    command sleep 0.01
    SECONDS=$((SECONDS + $1 * 4))
}
# A line of the case's `late` is one more look at the nodes before a missing one fails.
late() { [[ -s $STATE/late ]] && tail -n +2 "$STATE/late" >"$STATE/late.new" && mv "$STATE/late.new" "$STATE/late"; }
place() { # VOLUME NODE...: its replicas besides fl-a's
    local v=$1 n
    shift
    echo "$*" >"$STATE/at/$v"
    for n; do touch "$STATE/copies/$n.$v"; done
}
# What the service and the nodes do meanwhile.
settle() {
    local n wait on f v
    read -r wait on <"$STATE/policy"
    for n in fl-a fl-b fl-c; do
        case "$(cat "$STATE/state/$n") $(ls "$STATE/up/$n" 2>/dev/null)" in
            "ACTIVE ") echo MISSING >"$STATE/state/$n" ;;
            "MISSING "?*) echo ACTIVE >"$STATE/state/$n" ;;
            FAILED*" "?*) ! knob self-admit || echo ACTIVE >"$STATE/state/$n" ;;
        esac
        ! has "state/$n" MISSING || [[ $on == off ]] || late || echo "FAILED missing longer than $wait s" >"$STATE/state/$n"
    done
    if [[ $on == on && $(<"$STATE/state/fl-b") == FAILED* ]] && ! knob stuck; then
        for f in "$STATE"/at/*; do
            [[ -e $f && $(<"$f") == fl-b ]] || continue
            v=${f##*/}
            [[ $v == *-2 ]] && knob half || place "$v" fl-c
        done
    fi
    for f in "$STATE"/copies/*; do
        v=${f##*/} n=${v%%.*} v=${v#*.}
        [[ -e $f && -e $STATE/up/$n ]] && ! has no-sweep "$n" || continue
        [[ " $(cat "$STATE/at/$v" 2>/dev/null) " == *" $n "* ]] || rm "$f"
    done
}
refs() { printf '%s\n' "$@" | jq -R '{node: .}' | jq -sc .; }
metactl() {
    local server=$2 n v f state reason refs
    shift 2
    case $1 in volumes | nodes | get | releases | rebuild-status) settle ;; *) act "metactl $*" || return ;; esac
    case $1 in
        volumes) if knob volumes; then cat "$STATE/volumes"; else echo '{}'; fi ;;
        nodes)
            read -r state reason <"$STATE/policy"
            {
                for n in fl-a fl-b fl-c; do
                    jq -n --arg n "$n" --argjson up "$([[ -e $STATE/up/$n ]] && echo true || echo false)" \
                        --argjson d "$([[ -e $STATE/draining/$n ]] && echo true || echo false)" --arg s "$(<"$STATE/state/$n")" \
                        '{id: $n, state: ("NODE_STATE_" + ($s | split(" ")[0])), stateReason: ($s | sub("^[A-Z]+ ?"; ""))} + if $up then {alive: true} else {} end + if $d then {draining: true} else {} end'
                done
                echo '{"id":"fl-w","alive":true,"labels":{"flaminio.io/witness":""}}'
                cat "$STATE/extra" 2>/dev/null
            } | jq -s --argjson w "$state" --arg on "$reason" '{nodes: ., waitSeconds: $w} + if $on == "on" then {enabled: true} else {} end' |
                if has old-meta "$server"; then jq 'del(.nodes[].state, .waitSeconds)'; else cat; fi
            ;;
        get)
            [[ -e $STATE/at/$2 ]] || { echo "code = NotFound" >&2; return 1; }
            # shellcheck disable=SC2046 # a word a node
            refs=$(refs fl-a $(<"$STATE/at/$2"))
            jq -cn --argjson r "$refs" --argjson h "$([[ -e $STATE/held/$2 ]] && echo true || echo false)" \
                '{volume: ({chunks: [range(64) | {replicaRefs: $r, isrRefs: $r}]} + if $h then {held: true} else {} end)}'
            ;;
        create)
            [[ $6 == 256M ]] || return 9
            if [[ $4 == 3 ]]; then
                has state/fl-b ACTIVE || { echo "code = FailedPrecondition" >&2; return 1; }
                place "$2" fl-b fl-c
            elif [[ -e $STATE/draining/fl-c ]]; then
                place "$2" fl-b
            else
                place "$2" fl-c
            fi
            ;;
        drain) touch "$STATE/draining/$2"; for f in "$STATE"/at/*; do [[ ! -e $f || $2 != fl-c ]] || place "${f##*/}" fl-b; done ;;
        undrain) rm -f "$STATE/draining/$2" ;;
        rebuild-policy) echo "$2 $3" >"$STATE/policy" ;;
        fail-node) echo "FAILED $3" >"$STATE/state/$2" ;;
        admit-node) if [[ -e $STATE/up/$2 ]]; then echo ACTIVE; else echo MISSING; fi >"$STATE/state/$2" ;;
        releases) if compgen -G "$STATE/copies/$2.*" >/dev/null; then echo '{"volumes":[{}]}'; else echo '{}'; fi ;;
        rebuild-status)
            [[ $(<"$STATE/state/$2") == FAILED* ]] || { echo "$2 is not failed" >&2; return 1; }
            v=$(cd "$STATE/at" && grep -lx fl-b -- * | wc -l)
            ! knob half || v=0
            jq -n --arg n "$2" --argjson v "$v" '{nodes: [{node: $n, reprotected: ($v == 0), lost_replicas: ($v * 64), lost_by_redundancy: [],
                moves_pending: 0, moves_to_node: 0, blocked: []}], unavailable_volumes: []}'
            ;;
        *) return 9 ;;
    esac
    answered "metactl $*"
}
meta_try() { local rc=0; META_OUT=$(metactl fl-a fl-a "$@" 2>"$STATE/meta-err") || rc=$?; META_ERR=$(<"$STATE/meta-err"); return "$rc"; }
etcd_meta() { [[ $1 == /flaminio/v1/identity-mode ]] && printf '{"kvs":[{"value":"%s"}]}' "$(printf '{"mode":"%s"}' "$(cat "$STATE/mode")" | base64)"; }
node_env() { echo "NODE=$1"; }
run_on_vm() {
    [[ ${2##*/} == node.sh ]] || return 9
    ! knob "lost.$1" || return 255
    case $3 in
        clock-check) ! knob "clock.$1" || { cat "$STATE/clock.$1" >&2; return 1; } ;;
        maintenance) [[ -e $STATE/up/$1 ]] || { echo "not running"; return 3; }; echo "ok limit $(<"$STATE/limit")" ;;
        copies) settle; if [[ -e $STATE/copies/$1.$4 ]]; then echo "ok h:0:1"; else echo ok; fi ;;
        *) return 9 ;;
    esac
}
start() { ! has never-up "$1" || return 1; [[ $FORMAT == 0 ]] || act "FORMAT"; touch "$STATE/up/$1"; }
ensure_nodes() { act "ensure_nodes" && start fl-a && start fl-b; }
ensure_node_c() { act "ensure_node_c" && start fl-c; }
cmd_node() {
    local vm=fl-${2#fl-}
    act "node $1 $vm" || return
    if [[ $1 == up ]]; then start "$vm"; else rm "$STATE/up/$vm"; fi
}
cmd_vol() {
    local vm=fl-${2#fl-}
    act "vol $1 $vm $VOL" || return
    if [[ $1 == attach ]]; then [[ -e $STATE/at/$VOL && -e $STATE/up/$vm ]] && echo "$vm" >"$STATE/held/$VOL"; else rm -f "$STATE/held/$VOL"; fi
}
node_device() { [[ -e $STATE/held/$2 ]] && echo "/dev/ublkb${2##*-}"; }
write_load() {
    local v
    v=$(cd "$STATE/at" && echo ./*-"${2#/dev/ublkb}") v=${v#./}
    echo "$BASHPID" >"$STATE/loader"
    act "load $1 $v seed=$3 $4 verify=${6:-0}" || return
    has "held/$v" "$1" || return 1
    command sleep 0.05
    if [[ ${6:-0} == 0 ]]; then echo "$3 $4" >"$STATE/written/$v"; return; fi
    # Alone: no other data plane may answer.
    [[ $(ls "$STATE/up") == "$1" ]] || act "NOT ALONE"
    has "written/$v" "$3 $4" && [[ $v != *-2 ]] || ! has bad-copy "$1"
}
vssh() {
    case $2 in
        "sudo systemctl stop 'flaminio-write-load-*'; ! pgrep -x fio >/dev/null") act "stop-load $1" && ! has writing "$1" ;;
        "cat /sys/class/net/wg0/statistics/rx_bytes") act "received $1" && echo $((1000000000 * ($(cat "$STATE/reads" 2>/dev/null | wc -l) + 1))); echo >>"$STATE/reads" ;;
        *) return 9 ;;
    esac
}
wait_isr_full() { :; }
delete_volume() {
    act "delete $1" || die "deleting $1 failed"
    rm -f "$STATE/at/$1" "$STATE/held/$1" "$STATE"/copies/*."$1"
}
LAB

# check WHAT RC [KNOB...]: the check with these knobs exits RC (a pattern).
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$part.$n
    shift 2
    mkdir -p "$s"/{up,state,draining,at,copies,held,written,lab/fl-c}
    touch "$s/calls" "$s"/up/fl-{a,b,c} "$s/lab/fl-c/created"
    for knob in fl-a fl-b fl-c; do echo ACTIVE >"$s/state/$knob"; done
    echo "600 off" >"$s/policy"
    echo ACTIVE >"$s/mode"
    echo 2 >"$s/limit"
    for knob; do
        case $knob in
            stopped.*) rm "$s/up/${knob#stopped.}" ;;
            no-fl-c) rm "$s/lab/fl-c/created" ;;
            *=*) echo "${knob#*=}" >"$s/${knob%%=*}" ;;
            *) touch "$s/$knob" ;;
        esac
    done
    policy=$(<"$s/policy")
    rc=0
    # With a caller's environment that must not reach the nodes. timeout also undoes an ignored SIGINT, which bash
    # could not trap.
    local run=(env ${unpipe[@]+"${unpipe[@]}"} "STATE=$s" "LOCAL_STATE_DIR=$s/lab" FORMAT=1 VOL=vol1 AS=io
        timeout 120 "$t/repo/scripts/checks/rebuild.sh")
    if [[ -e $s/piped ]]; then
        # Without bash's notice that the reader was killed.
        { "${run[@]}" 2>&1 | (echo "$BASHPID" >"$s/reader"; exec cat >"$s/err"); rc=${PIPESTATUS[0]}; } 2>/dev/null
    else
        "${run[@]}" >"$s/out" 2>"$s/err" || rc=$?
    fi
    [[ ! -e $s/unsent && ! -e $s/int && ! -e $s/int-again ]] || fail "a Ctrl-C did not arrive"
    [[ ! -e $s/fail && ! -e $s/then && ! -e $s/no-answer ]] || fail "a call that was to fail never came"
    # Not to be read: it has no end.
    [[ ! -e $s/full ]] || rm "$s"/lab/rebuild/*/restore.log
    [[ $rc =~ ^($want)$ ]] || fail "exit $rc, want $want: $(tail -3 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
logged() { grep -qF -- "$1" "$s"/lab/rebuild/*/restore.log || fail "restore.log does not say '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
once() { [[ $(grep -c "restoring after a failure" "$s"/lab/rebuild/*/restore.log) == 1 ]] || fail "the restore began more than once"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
    [[ ! -e $s/lab/rebuild ]] || fail "refused, but made its log's directory"
}
# All is as before, and nothing else was touched.
restored() {
    local left
    left=$(find "$s"/{at,held,draining} -type f)
    [[ -z $left ]] || fail "left: ${left//$'\n'/ }"
    [[ $(cd "$s/up" && echo ./*) == "./fl-a ./fl-b ./fl-c" ]] || fail "data planes that run: $(cd "$s/up" && echo ./*)"
    [[ $(sort -u "$s"/state/*) == ACTIVE ]] || fail "states: $(cat "$s"/state/* | tr '\n' ';')"
    [[ $(<"$s/policy") == "$policy" ]] || fail "the policy is $(<"$s/policy"), and was $policy"
    [[ ! -e $s/loader ]] || ! kill -0 "$(<"$s/loader")" 2>/dev/null || fail "the load still runs"
    uncalled "FORMAT|vol1|NOT ALONE|forget"
    unsaid "not undone"
}
failure() { # WHAT MESSAGE KNOB...: a failure, after which all is as before
    check "$1" 1 "${@:3}"
    said "$2"
    said "restored: every data node is active and alive, the rebuild policy is '$policy'"
    unsaid "OK:"
    restored
}
ctrl_c() { # WHAT KNOB...
    check "$1" 1 "${@:2}"
    said "restored: every data node is active and alive"
    unsaid "OK:"
    once
    restored
}

part_refusals() {
    what="an argument"
    "$t/repo/scripts/checks/rebuild.sh" x >"$t/usage" 2>&1 && fail "it took an argument"
    # The command and the target reach the check: with an argument it changes nothing.
    what="scripts/lab.sh rebuild-test x"
    LOCAL_STATE_DIR=$t/usage.d "$scripts/lab.sh" rebuild-test x >"$t/usage" 2>&1 && fail "it passed"
    grep -qF "usage: make rebuild-test" "$t/usage" || fail "it said: $(<"$t/usage")"
    check "no fl-c" 1 no-fl-c
    refused "no fl-c: make data-node-up"
    check "a clock that is not admitted" 1 'clock.fl-c=error: clock profile refused; qualified physical host required'
    refused "fl-c: its clock is not admitted, so it cannot run the data plane (#83"
    check "no build" 1 "clock.fl-b=flaminio-io not built; run make deploy"
    refused "fl-b: its clock cannot be checked: flaminio-io not built"
    check "a VM that cannot be reached" 1 lost.fl-b
    refused "fl-b cannot be reached"
    check "a store identity that is not active" 1 mode=LEGACY
    refused "the store identity mode is not ACTIVE (LEGACY)"
    check "a volume" 1 'volumes={"ids":["vol1"]}'
    refused "volumes exist (vol1)"
    check "an older metadata instance" 1 old-meta=fl-w
    refused "the metadata service on fl-w shows no node states: make meta-up"
    check "a node that is missing" 1 stopped.fl-c
    refused "not every data node is active and alive: fl-c (missing, not alive)"
    check "a node that has failed" 1 "state/fl-b=FAILED disk"
    refused "not every data node is active and alive: fl-b (failed, alive)"
    check "another node that has failed" 1 'extra={"id":"rhythm","state":"NODE_STATE_FAILED","draining":true}'
    refused "not every data node is active and alive: rhythm (failed, not alive)"
    check "another node that takes replicas" 1 'extra={"id":"rhythm","state":"NODE_STATE_ACTIVE","alive":true}'
    refused "the data nodes that take replicas are 'fl-a fl-b fl-c rhythm'"
    check "a node draining" 1 draining/fl-c
    refused "the data nodes that take replicas are 'fl-a fl-b'"
    check "a policy that cannot be read" 1 "policy=0 off"
    refused "the rebuild policy cannot be read"
    check "a node that starts no maintenance target" 1 limit=0
    refused "fl-a: its data plane starts no maintenance target"
}

part_passing() {
    local want got
    check "the check" 0
    said "OK: fl-b's replicas were replaced"
    said "fl-b stopped: from seen failed to seen re-protected in"
    [[ $(grep -c "seconds=[0-9]* received_bytes=1000000000$" "$s"/lab/rebuild/*/figures) == 2 ]] || fail "figures: $(cat "$s"/lab/rebuild/*/figures)"
    restored
    want="metactl drain fl-c 2m;metactl create V-1 16G 2 1 256M fl-a;metactl create V-2 16G 2 1 256M fl-a;metactl undrain fl-c;"
    want+="vol attach fl-a V-2;vol attach fl-a V-1;vol detach fl-a V-2;metactl rebuild-policy 5 on;received fl-c;node down fl-b;received fl-c;node up fl-b;metactl admit-node fl-b V;"
    want+="metactl create V-3 1G 3 1 256M;delete V-3;metactl drain fl-c;metactl undrain fl-c;received fl-c;metactl fail-node fl-b V;received fl-c;metactl admit-node fl-b V;"
    want+="metactl rebuild-policy 600 off;vol detach fl-a V-1;"
    want+="node down fl-a;node down fl-b;vol attach fl-c V-1;vol detach fl-c V-1;vol attach fl-c V-2;vol detach fl-c V-2;ensure_nodes;ensure_node_c;"
    want+="vol attach fl-a V-1;vol detach fl-a V-1;vol attach fl-a V-2;vol detach fl-a V-2;"
    want+="node down fl-c;node down fl-b;vol attach fl-a V-1;vol detach fl-a V-1;vol attach fl-a V-2;vol detach fl-a V-2;ensure_nodes;ensure_node_c;"
    want+="vol attach fl-a V-1;vol detach fl-a V-1;vol attach fl-a V-2;vol detach fl-a V-2;"
    want+="stop-load fl-a;stop-load fl-c;ensure_nodes;ensure_node_c;delete V-1;delete V-2;"
    got=$(grep -v "^load" "$s/calls" | sed -E 's/rebuild-[0-9]+-[0-9a-f]+/V/' | tr '\n' ';')
    [[ $got == "$want" ]] || fail "it did: $got"
    [[ $(grep -cE "^load fl-[ac] .*-[12] seed=[0-9]+ 16G verify=1$" "$s/calls") == 4 ]] || fail "not four verifications: $(grep "verify=1" "$s/calls" | tr '\n' ';')"
    # No two passes of the load have the same data.
    [[ -z $(grep -E "^load .*verify=0$" "$s/calls" | sort | uniq -d) ]] || fail "two passes of the load with one seed"
    # A failure is seen within a second.
    check "a failure after some looks" 0 $'late=1\n2\n3'
    [[ $(sort -u "$s/slept") == 1 ]] || fail "while fl-b was missing it slept: $(tr '\n' ' ' <"$s/slept")"
    restored
    check "with the policy on before" 0 "policy=900 on"
    called "^metactl rebuild-policy 900 off$"
    [[ $(tail -1 "$s/calls") == "metactl rebuild-policy 900 on" ]] || fail "the policy was not set back last"
    restored
    check "with another node draining" 0 'extra={"id":"rhythm","state":"NODE_STATE_ACTIVE","alive":true,"draining":true}'
    restored
}

part_failures() {
    failure "a volume that is not created" "creating rebuild-" "fail=^metactl create .*-2 "
    uncalled "rebuild-policy"
    failure "a first write that fails" "writing rebuild-" "fail=^load fl-a .*-2 "
    failure "a policy that cannot be set" "the rebuild policy cannot be set" "fail=^metactl rebuild-policy 5 on"
    uncalled "node down"
    failure "a write that fails while fl-b is down" "failed or did not verify" "fail=seed=741[2-9]"
    failure "a load that ends at once" "failed or did not verify" "fail-all=seed=7411"
    uncalled "node down"
    failure "a node that does not fail" "timed out after 60s waiting for fl-b to be failed" "late=$(seq 100)"
    failure "a rebuild that moves nothing" "fl-b is not re-protected after 600 s" stuck
    said '"lost_replicas":128'
    failure "a rebuild that leaves a volume" "the volumes are not in sync on fl-a and fl-c alone" half
    failure "a failed node that is active by itself" "no longer failed, though nobody admitted it" self-admit
    failure "copies that stay on fl-b" "timed out after 60s waiting for fl-b to delete its copies" no-sweep=fl-b
    failure "an admission that is refused" "admitting fl-b failed" "fail=^metactl admit-node"
    failure "a volume that fl-b does not take" "which needs fl-b, failed" "fail=^metactl create .*-3 "
    failure "a drain that fails" "draining fl-c failed" "fail=^metactl drain fl-c$"
    failure "copies that stay on fl-c" "timed out after 60s waiting for fl-c to delete its copies" no-sweep=fl-c
    failure "a declaration that fails" "failed: metactl fail-node" "fail=^metactl fail-node"
    check "a declaration whose answer is lost" 255 "no-answer=^metactl fail-node"
    called "^metactl admit-node"
    restored
    failure "a policy that stays on" "so no data plane is stopped" "fail=^metactl rebuild-policy 600 off"
    [[ $(grep -c "^node down" "$s/calls") == 1 ]] || fail "it stopped a data plane with the policy on"
    failure "wrong data on fl-c" "does not verify from fl-c alone" bad-copy=fl-c
    failure "wrong data on fl-a" "does not verify from fl-a alone" bad-copy=fl-a
    failure "a policy whose answer is lost" "the rebuild policy cannot be set" "no-answer=^metactl rebuild-policy 5 on"
    called "^metactl rebuild-policy 600 off$"
}

part_restoring() {
    local step
    for step in "metactl create .*-1 " "load fl-a .*-2 " "metactl rebuild-policy 5" "node down fl-b" "node up fl-b" "metactl admit-node" \
        "delete .*-3$" "metactl drain fl-c$" "metactl fail-node" "node down fl-a" "load fl-c .*-1 "; do
        ctrl_c "a Ctrl-C in '$step'" "int=^$step"
    done
    # A second Ctrl-C, during the restore, changes nothing.
    for step in "stop-load fl-a" "metactl rebuild-policy 600 off" "metactl admit-node" "delete"; do
        ctrl_c "a second Ctrl-C in the restore's '$step'" "int=^metactl admit-node" "int-again=^$step"
    done
}

part_leftovers() {
    local v vm
    # More than one node failed through the run.
    failure "two failed nodes" "failed: vol attach fl-c" "fail=^vol attach fl-c" $'then=^node down fl-a\necho "5 on" >policy'
    [[ $(grep -c "^metactl admit-node" "$s/calls") -ge 4 ]] || fail "it did not admit both: $(grep "admit-node" "$s/calls" | tr '\n' ';')"
    check "two failed nodes that cannot be admitted" 1 $'then=^metactl fail-node\necho "FAILED missing longer than 5 s" >state/fl-c; echo "^metactl admit-node" >fail-all'
    for vm in fl-b fl-c; do said "not undone: $vm may still be failed, and then takes no replica (metactl nodes says since when and why): metactl admit-node $vm REASON"; done
    said "not undone: not every data node is active and alive"
    unsaid "restored: "
    # What somebody else did meanwhile stays, and is told.
    check "a failure that somebody else declared" 1 "fail=^metactl fail-node" $'then=^metactl fail-node\necho "FAILED disk smokes" >state/fl-c'
    said "not undone: fl-c may still be failed"
    logged "fl-c failed otherwise than through this run (disk smokes): left as it is"
    uncalled "admit-node fl-c"
    [[ $(<"$s/state/fl-c") == "FAILED disk smokes" ]] || fail "fl-c's state was changed"
    check "a policy that somebody else set" 1 "fail=^metactl admit-node" $'then=^metactl admit-node\necho "120 on" >policy'
    said "not undone: set the rebuild policy back, unless somebody else changed it: metactl rebuild-policy 600 off"
    logged "somebody else set the rebuild policy to '120 on' meanwhile"
    [[ $(<"$s/policy") == "120 on" ]] || fail "it changed somebody else's policy"
    # A step of the restore that fails once is done again.
    ctrl_c "a deletion that fails once" "int=^node down fl-b" "fail=^delete"
    # What cannot be undone is named, and the rest is still done.
    check "a load that goes on" 1 "int=^node down fl-b" writing=fl-a
    v=$(cd "$s/at" && echo ./*-1) v=${v#./}
    said "not undone: stop the run's writes and reads on fl-a: scripts/lab.sh exec fl-a sudo pkill -x fio"
    said "not undone: only once the run's writes and reads have ended, delete $v: VOL=$v make vol-delete"
    uncalled "^delete"
    [[ $(sort -u "$s"/state/*) == ACTIVE && $(<"$s/policy") == "600 off" ]] || fail "it did not restore the rest"
    check "a data plane that does not start" 1 "int=^node up fl-b" never-up=fl-b
    said "not undone: start the data planes of fl-a and fl-b: make node-up"
    said "not undone: not every data node is active and alive"
    unsaid "restored: "
    called "^delete .*-2$"
    [[ $(<"$s/policy") == "600 off" ]] || fail "the policy stays on"
    check "volumes that cannot be deleted" 1 "int=^node down fl-b" "fail-all=^delete .*-1$"
    said "not undone: delete $(cd "$s/at" && ls), with its copies on every node: VOL="
    [[ $(grep -c "^delete .*-2$" "$s/calls") == 1 ]] || fail "the other volume was not deleted once"
    check "fl-c left draining" 1 $'then=^metactl drain fl-c$\necho "^metactl undrain" >fail-all'
    said "not undone: undrain fl-c: metactl undrain fl-c"
    check "the checks passed, and a volume stays" 1 "fail-all=^delete .*-2$"
    said "the checks passed, but not all is as before"
    said "not undone: delete rebuild-"
    unsaid "OK:"
    # A Ctrl-C ends the `tee` that the check writes to as well.
    check "a Ctrl-C with the output lost" 1 piped "int=^node down fl-b"
    restored
    once
    logged "restored: every data node is active and alive"
    check "a Ctrl-C with the output lost, and a deletion that fails" 1 piped "int=^node down fl-b" "fail-all=^delete"
    logged "not undone: delete rebuild-"
    check "a Ctrl-C, and a log that cannot be written" 1 full "int=^node down fl-b"
    said "restored: every data node is active and alive"
    restored
}

# At the same time, each with cases of its own.
pids=()
for part in refusals passing failures restoring leftovers; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "rebuild-test: ok"
