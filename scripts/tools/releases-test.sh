#!/usr/bin/env bash
# Checks scripts/checks/releases.sh offline: what it refuses before it changes anything, each failure it
# must see, and what it restores after one. It runs the check and lab.sh as they are; only ssh is faked,
# and answers for the VMs. The writes and comparisons run for real, on a small file. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "releases-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in jq openssl; do
    command -v "$tool" >/dev/null || {
        echo "releases-test: needs $tool"
        exit 1
    }
done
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
mkdir -p "$t/repo" "$t/bin" "$t/vm"
ln -s "$scripts" "$t/repo/scripts"

# In a VM: sudo and systemd-run run their command.
cat >"$t/vm/sudo" <<'STUB'
#!/bin/sh
exec "$@"
STUB
cat >"$t/vm/systemd-run" <<'STUB'
#!/usr/bin/env bash
while [[ $1 == --* ]]; do shift; done
exec "$@"
STUB
chmod +x "$t/vm"/*

# The fake lab, in the case's directory STATE. node/VM: its data plane runs; attached: the volume, on fl-a;
# vol: the volume's id; at.C: chunk C's node; release.C: the node that must delete its copy of it;
# copies/VM.C: that copy; pending.VM: the volume's deletion waits for it; disk: what the volume holds;
# io: the check's unit runs. A node that runs sweeps after each reading of the record or of the
# tombstones. Knobs, files of the case:
#   lost.VM, clock.VM, stopped.VM, old.VM   it cannot be reached; its clock is refused; its data plane is
#                       stopped, or lists no copies
#   mode, volumes, nodes   the identity mode, the listings      placement   the node that a volume gets
#   create              lost: made, but the answer is lost; taken: refused
#   no-sweep=VM         it deletes nothing         lies=VM     it confirms, and deletes nothing
#   unconfirmed         a released copy is deleted, and never confirmed
#   refuse-move=N       the move to that node      corrupt=N   a move there changes a byte
#   fewer               one chunk's copy is not listed
#   old-data            the volume created again holds what the first did
#   early               the name can be used while the deletion is pending; other-error: refused otherwise
#   also-pending=VM     the deletion waits for it too
#   fail=PATTERN        the first call that matches fails; fail-all=PATTERN: each one
#   int=PATTERN         a Ctrl-C arrives during the first such call
#   int-again=PATTERN   and another, during the first such call
#   then=PATTERN, and COMMAND on a second line   runs COMMAND at the first call that matches
#   stop-state          the unit's state after its stop
#   piped               the check's output goes to a process that the Ctrl-C ends too
#   full                from the Ctrl-C on, restore.log cannot be written
cat >"$t/bin/ssh" <<'SSH'
#!/usr/bin/env bash
while [[ $1 != ubuntu@* ]]; do shift; done
case $1 in *.50) vm=fl-a ;; *.51) vm=fl-b ;; *.53) vm=fl-c ;; *) exit 9 ;; esac
shift
cmd=$*
cd "$STATE" || exit 9
shopt -s nullglob
knob() { [[ -e $1 ]]; }
is() { [[ $(cat "$1" 2>/dev/null) == "$2" ]]; }
interrupt() { kill -INT "$(<pid)" || touch unsent; }
# The end of what reads the check's output. Not by PIPE, which some callers (CI) have all ignore.
lose_output() {
    kill -KILL "$(<reader)"
    for _ in {1..500}; do kill -0 "$(<reader)" 2>/dev/null || return 0; command sleep 0.01; done
    touch unsent
}
# act CALL: records it, and fails as the case says.
act() {
    echo "$*" >>calls
    if knob then && [[ $* =~ $(head -1 then) ]]; then mv then then.done; eval "$(tail -1 then.done)"; fi
    if knob int && [[ $* =~ $(<int) ]]; then rm int; ! knob reader || lose_output; ! knob full || ln -s /dev/full "$(echo lab/releases/*)/restore.log"; interrupt; exit 130; fi
    # The restore ignores it, and so do its commands.
    if knob int-again && [[ $* =~ $(<int-again) ]]; then rm int-again; interrupt; fi
    if knob fail && [[ $* =~ $(<fail) ]]; then rm fail; echo "failed: $*" >&2; exit 1; fi
    if knob fail-all && [[ $* =~ $(<fail-all) ]]; then echo "failed: $*" >&2; exit 1; fi
}
rpc() { echo "flaminio-meta: rpc error: code = $1 desc = $2" >&2; exit 1; }
sweep() {
    local f v c swept=""
    for f in release.*; do
        v=$(<"$f") c=${f#*.}
        knob "node/$v" && ! is no-sweep "$v" || continue
        is lies "$v" || rm -f "copies/$v.$c"
        ! knob unconfirmed || continue
        rm "$f"
        swept=$v
    done
    for f in pending.*; do
        v=${f#*.}
        knob "node/$v" && ! is no-sweep "$v" && ! knob attached || continue
        is lies "$v" || rm -f "copies/$v".*
        rm "$f"
        swept=$v
    done
    [[ -z $swept ]] || act "sweep $swept"
}
record() {
    local c sep=""
    printf '{"volume":{"id":"%s","epoch":"5","target":"fl-a","chunks":[' "$(<vol)"
    for c in 0 1 2 3; do
        printf '%s{"replicaRefs":[{"node":"%s"}]%s}' "$sep" "$(<"at.$c")" "$(! knob "release.$c" || echo ",\"releasedRefs\":[{\"node\":\"$(<"release.$c")\"}]")"
        sep=,
    done
    echo ']}}'
}
meta() {
    local c f
    case $1 in
        volumes) if knob volumes; then cat volumes; elif knob vol; then echo "{\"ids\":[\"$(<vol)\"]}"; else echo '{}'; fi ;;
        nodes) cat nodes ;;
        get) is vol "$2" || rpc NotFound "no volume"; record; sweep ;;
        create)
            [[ $3 == 1073741824 && $4 == 1 && $6 == 256M && $7 == fl-b ]] || exit 9
            act "create $2"
            is create taken && rpc FailedPrecondition "no"
            f=$(echo pending.*)
            [[ -z $f ]] || knob early || { ! knob other-error || rpc Unavailable "x"; rpc AlreadyExists "volume has a deletion tombstone"; }
            echo "$2" >vol
            for c in 0 1 2 3; do cat placement 2>/dev/null >"at.$c" || echo fl-b >"at.$c"; done
            knob old-data && knob disk || head -c 1048576 /dev/zero >disk
            ! is create lost || exit 255
            echo '{"volume":{}}'
            ;;
        attach) act "attach $3"; echo '{"volume":{"epoch":"5"}}' ;;
        unhold) ;;
        move)
            act "move $3 $4 $5"
            c=$3
            is "at.$c" "$4" || exit 9
            # As the service: not while it still has to delete its old copy.
            ! is refuse-move "$5" && ! is "release.$c" "$5" || { echo '{}'; exit; }
            echo "$5" >"at.$c"
            echo "$4" >"release.$c"
            touch "copies/$5.$c"
            ! is corrupt "$5" || printf 'x' | dd of=disk bs=1 seek=700000 conv=notrunc status=none
            echo '{"applied":true}'
            ;;
        delete)
            act "delete $2"
            ! knob io || echo "IO GOES ON" >>calls
            is vol "$2" || rpc NotFound "no volume"
            for f in copies/*; do f=${f#*/}; touch "pending.${f%.*}"; done
            ! knob also-pending || touch "pending.$(<also-pending)"
            mv vol last
            rm -f release.*
            echo '{}'
            ;;
        tombstones)
            f=$(echo pending.*)
            [[ -z $f ]] || jq -cn --arg v "$(<last)" '{tombstones: [{volume: $v, pending: ($ARGS.positional | map(ltrimstr("pending.")))}]}' --args pending.*
            [[ -n $f ]] || echo '{}'
            sweep
            ;;
        *) exit 9 ;;
    esac
}
! knob "lost.$vm" || exit 255
case $cmd in
    "env "*" bash -c "*) ;;
    "sudo /usr/local/bin/flaminio-meta "*"/admin.key "*) eval "set -- ${cmd#*/ca.crt }"; meta "$@"; exit ;;
    "sudo etcdctl "*identity-mode*)
        printf '{"kvs":[{"mod_revision":5,"value":"%s"}]}' "$(printf '{"mode":"%s"}' "$(cat mode 2>/dev/null || echo ACTIVE)" | base64)"
        exit
        ;;
    "systemctl is-active --quiet flaminio-node") if knob "node/$vm"; then exit 0; else exit 3; fi ;;
    "sudo systemctl stop flaminio-releases-"*"; systemctl show -p ActiveState --value flaminio-releases-"*)
        act "stop-io $vm"
        if knob stop-state; then cat stop-state; else rm -f io; echo inactive; fi
        exit
        ;;
    "sudo systemd-run "*"--unit=flaminio-releases-"*)
        [[ $vm == fl-a && $cmd == *"/dev/ublkb3"* ]] && knob attached || exit 9
        kind=verify
        [[ $cmd != *of=* ]] || kind=write
        [[ $cmd == *openssl* ]] || kind=zeros
        touch io
        act "data $kind"
        # A smaller volume, in a file, which not every file system writes with O_DIRECT.
        cmd=${cmd//1073741824/1048576} cmd=${cmd//count=1024/count=1}
        cmd=${cmd//iflag=direct/} cmd=${cmd//\\ oflag=direct/} cmd=${cmd//\/dev\/ublkb3/$PWD/disk}
        PATH=$VM_BIN:$PATH bash -c "$cmd" || { rm io; exit 1; }
        rm io
        [[ $kind != write ]] || for c in 0 1 2 $(knob fewer || echo 3); do touch "copies/$(<"at.$c").$c"; done
        exit
        ;;
    *) echo "fake ssh: $cmd" >&2; exit 9 ;;
esac
script=$(</dev/stdin)
args=${cmd##* _}
args=${args# }
volume=""
[[ ! $cmd =~ VOLUME=([^ ]+) ]] || volume=${BASH_REMATCH[1]}
[[ $script == *"A phase-1 node in a lab VM"* ]] || exit 9
running() { knob "node/$vm" || { echo "not running"; exit 3; }; }
case $args in
    clock-check) ! knob "clock.$vm" || { cat "clock.$vm" >&2; exit 1; } ;;
    copies\ releases-*)
        running
        ! knob "old.$vm" || exit 1
        # Another volume's are not listed.
        out=ok
        for f in "copies/$vm".*; do out+=" 0a1b2c3d-0000-4000-8000-000000000001:${f##*.}:5"; done
        echo "$out"
        ;;
    up)
        [[ $cmd == *" FORMAT=0 "* ]] || act "FORMAT"
        act "up $vm"
        touch "node/$vm"
        ;;
    down) act "down $vm"; rm -f "node/$vm" ;;
    challenge) running ;;
    attach) running; act "serve $vm"; echo "$volume" >attached; echo /dev/ublkb3 ;;
    device) echo /dev/ublkb3 ;;
    detach)
        running
        ! knob io || echo "IO GOES ON" >>calls
        if [[ $vm == fl-a ]] && is attached "$volume"; then act "detach $vm"; rm attached; echo detached; else echo "not attached"; fi
        ;;
    *) echo "fake node.sh: $args" >&2; exit 9 ;;
esac
SSH
# Not the hosts' addresses: the VMs are behind them.
printf '#!/bin/sh\n' >"$t/bin/ip"
# BSD's paste, which needs a file operand.
cat >"$t/bin/paste" <<'PASTE'
#!/usr/bin/env bash
[[ $# != 0 && (${!#} == - || ${!#} != -*) ]] || { echo "usage: paste file ..." >&2; exit 1; }
PATH=${PATH#*:} exec paste "$@"
PASTE
chmod +x "$t/bin"/*
# Time passes faster in the check: bash reads this before the script.
cat >"$t/env" <<'ENV'
sleep() { command sleep 0.01; SECONDS=$((SECONDS + $1)); }
# The first bash to read this is the check's own ($0 is not its name yet).
[[ -e $STATE/pid ]] || echo $$ >"$STATE/pid"
ENV

nodes='{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"fl-c","alive":true},{"id":"rhythm","draining":true}]}'
# check WHAT RC [KNOB...]: the check with these knobs exits RC (a pattern).
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$part.$n
    shift 2
    mkdir -p "$s"/{node,copies,lab/fl-c}
    touch "$s/calls" "$s"/node/fl-{a,b,c} "$s/lab/fl-c/created"
    echo "$nodes" >"$s/nodes"
    for knob; do
        case $knob in
            stopped.*) rm "$s/node/${knob#stopped.}" ;;
            no-fl-c) rm "$s/lab/fl-c/created" ;;
            *=*) echo "${knob#*=}" >"$s/${knob%%=*}" ;;
            *) touch "$s/$knob" ;;
        esac
    done
    rc=0
    # With a caller's environment that must not reach the nodes.
    # And with SIGPIPE not ignored, as CI may have it.
    local run=(env ${unpipe[@]+"${unpipe[@]}"} "BASH_ENV=$t/env" "PATH=$t/bin:$PATH" "VM_BIN=$t/vm" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" FORMAT=1 VOL=vol1 AS=io
        timeout 60 "$t/repo/scripts/checks/releases.sh")
    if [[ -e $s/piped ]]; then
        # Without bash's notice that the reader was killed.
        { "${run[@]}" 2>&1 | (echo "$BASHPID" >"$s/reader"; exec cat >"$s/err"); rc=${PIPESTATUS[0]}; } 2>/dev/null
    else
        "${run[@]}" >"$s/out" 2>"$s/err" || rc=$?
    fi
    [[ ! -e $s/unsent && ! -e $s/int && ! -e $s/int-again ]] || fail "a Ctrl-C did not arrive"
    # Not to be read: it has no end.
    [[ ! -e $s/full ]] || rm "$s"/lab/releases/*/restore.log
    [[ $rc =~ ^($want)$ ]] || fail "exit $rc, want $want: $(tail -3 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
    [[ ! -e $s/lab/releases ]] || fail "refused, but made its log's directory"
}
# Every data plane runs, nothing is left of the volume, and nothing else was touched.
restored() {
    local left
    left=$(find "$s" -maxdepth 1 \( -name 'vol' -o -name attached -o -name io -o -name 'pending.*' -o -name 'release.*' \))
    left+=$(find "$s/copies" -type f)
    [[ -z $left && $(find "$s/node" -type f | wc -l) == 3 ]] || fail "left: ${left//$'\n'/ } (nodes: $(find "$s/node" -type f | tr '\n' ' '))"
    uncalled "FORMAT|vol1|confirm|IO GOES ON"
    unsaid "not undone"
}
once() { [[ $(grep -c "restoring after a failure" "$s"/lab/releases/*/restore.log) == 1 ]] || fail "the restore began more than once"; }
# A failure, after which all is as before.
failure() { # WHAT MESSAGE KNOB...
    check "$1" "1|130|141" "${@:3}"
    said "$2"
    said "restored: the data plane of fl-b runs"
    unsaid "OK:"
    restored
}
# The same for a Ctrl-C, which the check itself ends on: 130 would be bash's own end.
ctrl_c() { # WHAT KNOB...
    check "$1" 1 "${@:2}"
    said "restored: the data plane of fl-b runs"
    unsaid "OK:"
    restored
}

part_refusals() {
    check "no fl-c" 1 no-fl-c
    refused "no fl-c: make data-node-up"
    check "a clock that is not admitted" 1 'clock.fl-c={"admitted":false}
    [fl-c] error: clock profile refused; qualified physical host and operator clock contract required'
    refused "fl-c: its clock is not admitted, so it cannot run the data plane (#83"
    check "no build" 1 "clock.fl-b=flaminio-io not built; run make deploy"
    refused "fl-b: its clock cannot be checked: flaminio-io not built"
    check "a VM that cannot be reached" 1 lost.fl-b
    refused "fl-b cannot be reached"
    check "a store identity that is not active" 1 mode=LEGACY
    refused "the store identity mode is not ACTIVE (LEGACY)"
    check "a volume" 1 'volumes={"ids":["vol1"]}'
    refused "volumes exist (vol1)"
    check "a node draining" 1 "nodes=${nodes/'"fl-c","alive":true'/'"fl-c","alive":true,"draining":true'}"
    refused "only 'fl-a fl-b' are alive and not draining"
    check "a node that is not alive" 1 "nodes=${nodes/'"fl-b","alive":true'/'"fl-b"'}"
    refused "only 'fl-a fl-c' are alive and not draining"
    check "a data plane that does not run" 1 stopped.fl-c
    refused "fl-c: its data plane does not list its copies"
    check "a data plane without the listing" 1 old.fl-b
    refused "fl-b: its data plane does not list its copies"
}

part_passing() {
    check "the check" 0
    said "OK: moves and a deletion left no copy"
    restored
    want="create V;attach fl-a;serve fl-a;data write;move 0 fl-b fl-c;move 1 fl-b fl-c;move 2 fl-b fl-c;move 3 fl-b fl-c;sweep fl-b;data verify;"
    want+="move 0 fl-c fl-b;move 1 fl-c fl-b;move 2 fl-c fl-b;move 3 fl-c fl-b;sweep fl-c;data verify;detach fl-a;down fl-b;delete V;create V;create V;create V;up fl-b;sweep fl-b;"
    want+="create V;attach fl-a;serve fl-a;data zeros;stop-io fl-a;detach fl-a;delete V;"
    got=$(sed 's/releases-[0-9a-f-]*/V/' "$s/calls" | tr '\n' ';')
    [[ $got == "$want" ]] || fail "it did: $got"
}

part_failures() {
    failure "a replica elsewhere" "is not 4 chunks on fl-b alone" placement=fl-c
    failure "a create that is refused" "creating releases-" create=taken
    failure "a create whose answer is lost" "creating releases-" create=lost
    failure "a write that fails" "writing releases-" "fail=^data write"
    failure "copies that are not listed" "an empty list would show nothing" fewer
    failure "a move that is refused" "the move of chunk 0 from fl-b to fl-c was refused" refuse-move=fl-c
    failure "a move that fails" "moving chunk 2 from fl-b to fl-c failed" "fail=^move 2 fl-b"
    failure "a release that stays" "timed out after 300s waiting for" no-sweep=fl-b $'then=^stop-io\nrm no-sweep'
    failure "a copy that stays, its release confirmed" "timed out after 300s waiting for" lies=fl-b $'then=^stop-io\nrm lies'
    failure "a release that stays, its copy deleted" "timed out after 300s waiting for" unconfirmed
    failure "wrong data after the move" "does not verify from fl-c" corrupt=fl-c
    failure "wrong data after the move back" "does not verify from fl-b after the moves back" corrupt=fl-b
    failure "another volume before the stop" "other volumes exist by now (v9)" $'then=^detach fl-a\necho \'{"ids":["v9"]}\' >volumes'
    uncalled "^down"
    check "a deletion pending for another node too" 1 also-pending=fl-c $'then=^down fl-b\necho fl-c >no-sweep'
    said "is pending for 'fl-b fl-c'"
    said "not undone: delete $(<"$s/last"), with its copies on every node"
    grep -qF "$(<"$s/last") still pending for fl-c after 120 s" "$s"/lab/releases/*/restore.log || fail "restore.log does not name fl-c"
    failure "a name that can be used too early" "could be created while fl-b still has its old copies" early
    failure "a create refused for another reason" "failed otherwise than for its deletion" other-error
    check "a deletion that ends without its copies" 1 $'then=^down fl-b\necho fl-b >lies'
    said "fl-b confirmed the deletion of releases-"
    failure "old data in the new volume" "created again, does not read zeros" old-data
}

part_restoring() {
    # A step that fails, and a Ctrl-C in it: all is put back.
    for step in "attach fl-a" "data write" "move 1 fl-b" "data verify" "move 3 fl-c" "down fl-b" "delete" "up fl-b" "data zeros"; do
        failure "a failed '$step'" "failed" "fail=^$step"
        ctrl_c "a Ctrl-C in '$step'" "int=^$step"
    done
    ctrl_c "a Ctrl-C in what wait_for runs, whose output it discards" "int=^sweep fl-b"
    ctrl_c "a Ctrl-C, and a log that cannot be written" full "int=^data write"
    # A second Ctrl-C, during the restore, changes nothing.
    for step in "stop-io fl-a" "up fl-b" "delete"; do
        failure "a failure, then a Ctrl-C in the restore's '$step'" "failed: down" "fail=^down fl-b" "int-again=^$step" $'then=^down fl-b\nrm node/fl-b'
        once
        ctrl_c "a second Ctrl-C in the restore's '$step'" "int=^down fl-b" "int-again=^$step" $'then=^down fl-b\nrm node/fl-b'
        once
    done
    # Its writes go on in fl-a: nothing is detached or deleted before they are known to have ended.
    for state in active ""; do
        check "a write whose unit stays '$state'" 1 "int=^data write" "stop-state=$state"
        v=$(<"$s/vol")
        said "not undone: stop the run's reads and writes on fl-a: scripts/lab.sh exec fl-a sudo systemctl stop flaminio-$v"
        said "not undone: only once its reads and writes have ended, delete $v: VOL=$v make vol-delete"
        unsaid "restored: "
        uncalled "^delete|^detach|IO GOES ON"
    done
    # A step of the restore that fails once is done again.
    ctrl_c "a deletion that fails once" "int=^data write" "fail=^delete"
    # What cannot be undone is named, and the rest is still done.
    check "a data plane that does not start" 1 "fail-all=^up fl-b"
    said "not undone: start the data plane of fl-b: scripts/lab.sh node up fl-b"
    said "with its copies on every node: VOL=releases-"
    unsaid "restored: "
    check "a volume that cannot be deleted" 1 "fail=^data write" "fail-all=^delete"
    said "not undone: delete $(<"$s/vol"), with its copies on every node: VOL=$(<"$s/vol") make vol-delete"
    # A Ctrl-C ends the `tee` that the check writes to as well.
    for step in "data write" "down fl-b"; do
        check "a Ctrl-C in '$step', with the output lost" 1 piped "int=^$step"
        restored
        once
        grep -qF "restored: the data plane of fl-b runs" "$s"/lab/releases/*/restore.log || fail "restore.log does not say so"
    done
    check "a Ctrl-C with the output lost, and a deletion that fails" 1 piped "int=^data write" "fail-all=^delete"
    grep -qF "not undone: delete $(<"$s/vol")" "$s"/lab/releases/*/restore.log || fail "restore.log does not name what is left"
}

# At the same time, each with cases of its own.
pids=()
for part in refusals passing failures restoring; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "releases-test: ok"
