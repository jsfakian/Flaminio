#!/usr/bin/env bash
# Checks scripts/checks/dirty-resync.sh and scripts/guest/dirty-resync.sh offline: what the check refuses
# before it changes anything, each failure it must see, what it restores after one, and its results. It
# runs the check and lab.sh as they are; only ssh is faked, and answers for the VMs. The guest script's
# writes, comparison and watch run for real, on a small file and a fake clock. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "dirty-resync-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in jq openssl; do
    command -v "$tool" >/dev/null || {
        echo "dirty-resync-test: needs $tool"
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

# --- The guest script, by itself ---

# In a VM: sudo and systemd-run run their command, and dd does without O_DIRECT, which not every file
# system has.
cat >"$t/vm/sudo" <<'STUB'
#!/bin/sh
exec "$@"
STUB
cat >"$t/vm/systemd-run" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$STATE/units"
while [[ $1 == --* ]]; do
    [[ $1 != --setenv=* ]] || export "${1#--setenv=}"
    shift
done
exec "$@"
STUB
cat >"$t/vm/dd" <<'STUB'
#!/usr/bin/env bash
for a; do
    shift
    [[ $a == [io]flag=direct ]] || set -- "$@" "$a"
done
PATH=${PATH#*:} exec dd "$@"
STUB
# The clock of the VM is a file, in ns. A poll takes POLL seconds; one that hangs is cut by its timeout.
cat >"$t/vm/date" <<'STUB'
#!/usr/bin/env bash
[[ $* == +%s%N ]] || exit 9
cat "$STATE/clock"
STUB
cat >"$t/vm/sleep" <<'STUB'
#!/usr/bin/env bash
[[ $1 == 0.5 ]] || exit 9
echo $(($(<"$STATE/clock") + 500000000)) >"$STATE/clock"
STUB
cat >"$t/vm/timeout" <<'STUB'
#!/usr/bin/env bash
[[ $1 == 10 ]] || exit 9
[[ ! -e $STATE/hang ]] || {
    echo $(($(<"$STATE/clock") + 10000000000)) >"$STATE/clock"
    exit 124
}
shift
exec "$@"
STUB
cat >"$t/vm/meta" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$STATE/polls"
now=$(($(<"$STATE/clock") + POLL * 1000000000))
echo "$now" >"$STATE/clock"
isr='"fl-b"'
((now < FULL_AT)) || isr='"fl-b","fl-a"'
printf '{"volume":{"chunks":['
for ((c = 1; c < ${CHUNKS:-64}; c++)); do printf '{"isr":["fl-a","fl-b"]},'; done
printf '{"isr":[%s]}]}}' "$isr"
STUB
chmod +x "$t/vm"/*
# As run_on_vm runs it. A regular file stands for the device.
{
    cat "$scripts/guest/common.sh"
    # shellcheck disable=SC2016 # for the guest script
    echo 'checked_ublk_device() { [[ -f $1 ]]; }
        control() { echo "$1" >>"$STATE/asked"; cat "$STATE/answer"; }'
    cat "$scripts/guest/dirty-resync.sh"
} >"$t/guest.sh"
timeout=$(command -v timeout) # not the VM's
ours="ok dirty-resync-1-ab-1 running $t/disk 259:1 77 5"
echo "$ours" >"$t/answer"
guest() {
    PATH=$t/vm:$PATH STATE=$t FLAMINIO_SCRIPT_TEST=1 MIB=4096 META_BIN=$t/vm/meta DEV=${dev-$t/disk} VOLUME=dirty-resync-1-ab-1 SEED=${seed-0123456789abcdef0123456789abcdef} \
        UNIT=flaminio-dirty-resync-1-ab POLL=${poll-1} FULL_AT=${full_at-0} "$timeout" 60 bash "$t/guest.sh" "$@" 2>"$t/err"
}
range() { dd if="$t/disk" bs=4096 skip="$1" count="$2" status=none; }

part_guest() {
    what="the layout"
    guest layout >"$t/layout"
    awk '{ if ($2 != at) bad = 1; at += $3; sum[$1] += $3 }
        ($1 == "first" || $1 == "second") && !(($2 % 256 == 8 || $2 % 256 == 128) && $3 == 2 && int($2 / 256 / 16) == ($1 == "second")) { bad = 1 }
        $1 == "base" && $2 % 256 + $3 > 64 { bad = 1 }
        END { exit bad || at != 16384 || sum["first"] != 64 || sum["second"] != 64 || sum["base"] != 4096 - 64 }' "$t/layout" ||
        fail "not 16 GiB in order, with 4 GiB of base and 64 MiB of each half of W where they belong"
    what="the writes and the comparison"
    truncate -s $((16384 * 4096)) "$t/disk"
    guest write base || fail "write base: $(cat "$t/err")"
    [[ $(range $((63 * 256)) 64 | tr -d '\0' | wc -c) -gt 255000 && $(range $((63 * 256 + 64)) 192 | tr -d '\0' | wc -c) == 0 ]] ||
        fail "the base is not 64 MiB at the start of the last chunk"
    ! cmp -s <(range 0 64) <(range 256 64) || fail "two chunks have the same data"
    range 8 2 >"$t/before"
    guest write first || fail "write first: $(cat "$t/err")"
    ! cmp -s "$t/before" <(range 8 2) || fail "the overwrite changed nothing"
    ! guest verify || fail "verify passed before the second half was written"
    guest write second || fail "write second: $(cat "$t/err")"
    guest verify || fail "verify: $(cat "$t/err")"
    grep -q -- "--wait .*--unit=flaminio-dirty-resync-1-ab " "$t/units" || fail "not run as the unit that the check stops"
    ! seed=ffffffffffffffffffffffffffffffff guest verify || fail "verify passed with another seed"
    ! seed='x;y' guest verify || fail "took a seed that is none"
    [[ $(sort -u "$t/asked") == "status dirty-resync-1-ab-1" && $(wc -l <"$t/asked") -gt 400 ]] || fail "did not ask the node before each range"
    # A device that is another volume's by now, or none.
    cp "$t/disk" "$t/good"
    for answer in "ok none" "${ours/ab-1/ab-2}" "${ours/disk/disk2}" "${ours/running/stopping}" "error: x" ""; do
        echo "$answer" >"$t/answer"
        ! guest write second || fail "wrote with the answer '$answer'"
        ! guest verify || fail "compared with the answer '$answer'"
    done
    echo "$ours" >"$t/answer"
    printf 'x' >"$t/disk"
    echo "ok none" >"$t/answer"
    ! guest write first || fail "wrote to a device that is not the volume's"
    [[ $(<"$t/disk") == x ]] || fail "changed a device that is not the volume's"
    echo "${ours/disk/gone}" >"$t/answer"
    ! dev=$t/gone guest unit-write first || fail "wrote to a device that is gone"
    grep -q "writing first at 8 MiB failed" "$t/err" || fail "failed otherwise: $(cat "$t/err")"
    [[ ! -e $t/gone ]] || fail "made a regular file where the device was"
    echo "$ours" >"$t/answer"
    mv "$t/good" "$t/disk"
    # One byte wrong in the base, in each part of W, and in what was never written.
    cp "$t/disk" "$t/good"
    for at in 5 9 129 4105 8200 16383; do
        printf 'x' | dd of="$t/disk" bs=1 seek=$((at * 4096 + 4095)) conv=notrunc status=none
        ! guest verify || fail "verify passed with a wrong byte at $at MiB"
        dd if="$t/good" of="$t/disk" bs=4096 skip="$at" seek="$at" count=1 conv=notrunc status=none
    done
    truncate -s $((16383 * 4096)) "$t/disk"
    ! guest verify || fail "verify passed on a short device"

    # watched WHAT RC POLL FULL_AT
    start=1790000000000000000
    watched() {
        what=$1
        echo "$start" >"$t/clock"
        rm -f "$t/polls"
        poll=$3 full_at=$((start + $4 * 1000000000)) guest watch v1 10.77.0.1:7000 fl-a fl-b >"$t/out"
        rc=$?
        [[ $rc == "$2" ]] || fail "exit $rc, want $2: $(tail -1 "$t/err")"
        [[ $(head -1 "$t/out") == "$start" && $(wc -l <"$t/out") == $((2 - $2)) ]] || fail "printed: $(tr '\n' ' ' <"$t/out")"
    }
    watched "a watch, full at 12 s" 0 1 12
    grep -q -- "--server 10.77.0.1:7000 .*admin.key .* get v1$" "$t/polls" || fail "asked: $(head -1 "$t/polls")"
    # Polls end at 1, 2.5, 4, ... 13 s.
    [[ $(wc -l <"$t/polls") == 9 && $(tail -1 "$t/out") == $((start + 13000000000)) ]] || fail "$(wc -l <"$t/polls") polls, until $(tail -1 "$t/out")"
    watched "a watch, full at 299 s" 0 299 299
    watched "a watch, full at 301 s" 1 301 301
    watched "a watch that never sees it" 1 30 9999
    CHUNKS=63 watched "a watch of a volume with a chunk missing" 1 30 0
    touch "$t/hang"
    watched "a watch whose polls hang" 1 0 0
}

# --- The check ---

# The fake lab, in the case's directory STATE. node/VM: its data plane runs; attached/VM: the volume
# there; vol/V: V's record, "EPOCH TARGET"; replicas/VM: V's replicas are on its disk; io/VM: the check's
# unit runs there. Knobs, files of the case:
#   lost.VM, clock.VM, stopped.VM   it cannot be reached; its clock is refused; its data plane is stopped
#   list.VM, maintenance.VM   its answer, whatever it has attached
#   mode, nodes         the identity mode, the nodes' listing
#   other               the record of any other volume                  placement   a replica there, not on fl-b
#   create              exists, lost or refused                          exists-already   its record is there before
#   dirty-checkout, not-deployed, old-binary                             what S13 needs is not so
#   other-binary=N, day=N   the binaries, the day change at their Nth reading
#   fail=PATTERN        the first call that matches fails; fail-all=PATTERN: each one
#   int=PATTERN         a Ctrl-C arrives during the first such call
#   int-again=PATTERN   and another, during the first such call
#   line=SED, lines=N   changes the summary, writes it N times; again: once more, later
#   rx=N, tx=N          what fl-b receives and sends, in bytes
#   watch               lost: no second line; clock: it goes back
#   stays-in-isr, back-in-isr, alive   fl-b does not leave; fl-a does not; its flaminio-io survives a stop
#   pending             a copy on that node, whose data plane does not run
#   then=PATTERN, and COMMAND on a second line   runs COMMAND at the first call that matches
#   not-full            fl-b is in no ISR; bump: the epoch is one more; stuck: it stays 3
#   stop-state          the unit's state after its stop          log-fails=N   the Nth reading of the log fails
#   piped               the check's output goes to a process that the Ctrl-C ends too
#   full                from the Ctrl-C on, restore.log cannot be written
cat >"$t/bin/ssh" <<'SSH'
#!/usr/bin/env bash
while [[ $1 != ubuntu@* ]]; do shift; done
case $1 in *.50) vm=fl-a ;; *.51) vm=fl-b ;; *.53) vm=fl-c ;; *) exit 9 ;; esac
shift
cmd=$*
cd "$STATE" || exit 9
knob() { [[ -e $1 ]]; }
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
    if knob int && [[ $* =~ $(<int) ]]; then rm int; ! knob reader || lose_output; ! knob full || ln -s /dev/full "$(echo lab/dirty-resync/*)/restore.log"; interrupt; exit 130; fi
    # The restore ignores it, and so do its commands.
    if knob int-again && [[ $* =~ $(<int-again) ]]; then rm int-again; interrupt; fi
    if knob fail && [[ $* =~ $(<fail) ]]; then rm fail; echo "failed: $*" >&2; exit 1; fi
    if knob fail-all && [[ $* =~ $(<fail-all) ]]; then echo "failed: $*" >&2; exit 1; fi
}
rpc() { echo "flaminio-meta: rpc error: code = $1 desc = $2" >&2; exit 1; }
nth() { echo x >>"count.$1"; (($(wc -l <"count.$1") >= $2)); }
# volume V: its record.
volume() {
    local epoch target isr='{"node":"fl-a"},{"node":"fl-b"}' last=fl-b c
    read -r epoch target <"vol/$1"
    knob node/fl-b || knob stays-in-isr || isr='{"node":"fl-a"}'
    ! knob not-full || isr='{"node":"fl-a"}'
    ! knob bump || epoch=$((epoch + 1))
    ! knob stuck || epoch=3
    knob node/fl-a || knob back-in-isr || isr='{"node":"fl-b"}'
    ! knob placement || last=$(<placement)
    printf '{"volume":{"id":"%s","chunkBytes":"268435456","epoch":"%s","target":"%s","chunks":[' "$1" "$epoch" "$target"
    for ((c = 1; c < 64; c++)); do printf '{"replicaRefs":[{"node":"fl-a"},{"node":"fl-b"}],"isrRefs":[%s]},' "$isr"; done
    printf '{"replicaRefs":[{"node":"fl-a"},{"node":"%s"}],"isrRefs":[%s]}]}}\n' "$last" "$isr"
}
meta() {
    case $1 in
        nodes) cat nodes ;;
        get)
            if knob "vol/$2"; then volume "$2"
            elif knob other && [[ $2 != dirty-resync-* ]]; then cat other
            elif knob exists-already; then echo '{"volume":{}}'
            else rpc NotFound "no volume"; fi
            ;;
        create)
            echo "$2" >last
            act "$*"
            case $(cat create 2>/dev/null) in
                exists) rpc AlreadyExists "volume" ;;
                refused) rpc FailedPrecondition "no" ;;
                lost) exit 255 ;;
            esac
            echo "1 " >"vol/$2"
            touch replicas/fl-a replicas/fl-b
            ;;
        attach)
            act "attach $3 $2"
            read -r epoch _ <"vol/$2"
            echo "$((epoch + 1)) $3" >"vol/$2"
            echo "{\"volume\":{\"epoch\":\"$((epoch + 1))\"}}"
            ;;
        unhold) act "unhold $3 $2" ;;
        delete)
            act "delete $2"
            ! knob io/fl-a || echo "IO GOES ON" >>calls
            rm "vol/$2" 2>/dev/null || rpc NotFound "no volume"
            ;;
        tombstones)
            # Of the volume deleted last. The nodes that run sweep it after this listing.
            pending=$(! knob pending || echo "\"$(<pending)\"")
            for f in replicas/*; do
                [[ -e $f ]] && ! knob "vol/$(<last)" || continue
                pending+="${pending:+,}\"${f#*/}\""
                ! knob "node/${f#*/}" || { echo "sweep ${f#*/}" >>calls; rm "$f"; }
            done
            echo "{\"tombstones\":[$([[ -z $pending ]] || echo "{\"volume\":\"$(<last)\",\"pending\":[$pending]}")]}"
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
    "! systemctl is-active --quiet flaminio-node && ! pgrep "*) if knob "node/$vm" || knob alive; then exit 1; else exit 0; fi ;;
    "sudo systemctl stop flaminio-dirty-resync-"*"; systemctl show -p ActiveState --value flaminio-dirty-resync-"*)
        act "stop-io $vm"
        if knob "stop-state.$vm"; then cat "stop-state.$vm"; else rm -f "io/$vm"; echo inactive; fi
        exit
        ;;
    *"sudo sha256sum "*)
        h=$(printf 'a%.0s' {1..64})
        ! knob other-binary || ! nth sha "$(<other-binary)" || h=${h//a/b}
        i=$h
        ! knob old-binary || i=${i//a/c}
        printf '%s\n' "$h" "$i" "${h//?/d}"
        exit
        ;;
    *"sha256sum --check "*) cat >/dev/null; if knob not-deployed; then exit 1; else exit 0; fi ;;
    *"--show-cursor"*) wc -l <log >cursor; echo "-- cursor: ${CURSOR-s=ab1;i=2;b=c;m=d;t=e;x=f}"; exit ;;
    *"--after-cursor 's=ab1;i=2;b=c;m=d;t=e;x=f'"*)
        ! knob log-fails || ! nth log "$(<log-fails)" || exit 1
        tail -n +$(($(<cursor) + 1)) log
        ! knob again || ! nth again 2 || tail -1 log
        exit
        ;;
    *"/net/wg0/statistics"*) cat counters; exit ;;
    *) echo "fake ssh: $cmd" >&2; exit 9 ;;
esac
script=$(</dev/stdin)
args=${cmd##* _}
args=${args# }
volume=""
[[ ! $cmd =~ VOLUME=([^ ]+) ]] || volume=${BASH_REMATCH[1]}
if [[ $script == *"The parts of scripts/checks/dirty-resync.sh"* ]]; then
    case $args in
        watch*)
            [[ $vm == fl-a ]] || exit 9
            rm -f resynced
            act "watch"
            echo 1790000000000000000
            [[ $(cat watch 2>/dev/null) != lost ]] || exit 255
            for ((i = 0; i < 400; i++)); do ! knob resynced || break; command sleep 0.02; done
            knob resynced || exit 1
            if knob watch; then echo 1780000000000000000; else echo 1790000004200000000; fi
            ;;
        *)
            touch "io/$vm"
            act "data $vm $args"
            [[ $(cat "attached/$vm" 2>/dev/null) == dirty-resync-* && $cmd == *"DEV=/dev/ublkb3 "* && $cmd == *"VOLUME=$(cat "attached/$vm") "* ]] || exit 1
            [[ $args != verify || $vm != fl-b ]] || ! knob node/fl-a || exit 1
            rm "io/$vm"
            ;;
    esac
    exit
fi
[[ $script == *"A phase-1 node in a lab VM"* ]] || exit 9
running() { knob "node/$vm" || { echo "not running"; exit 3; }; }
case $args in
    clock-check)
        [[ $cmd == *" CLOCK_CONTRACT=${CLOCK_CONTRACT-/etc/flaminio/clock-contract.json} "* ]] || { echo "asked for another clock contract" >&2; exit 1; }
        ! knob "clock.$vm" || { cat "clock.$vm" >&2; exit 1; }
        ;;
    list | maintenance)
        running
        if knob "$args.$vm"; then cat "$args.$vm"; exit; fi
        echo "ok limit 8$([[ $args != list || ! -e attached/$vm ]] || echo " $(<"attached/$vm") running")"
        ;;
    up)
        [[ $cmd == *" FORMAT=0 "* ]] || act "FORMAT"
        act "up $vm"
        touch "node/$vm"
        [[ $vm == fl-b && -e attached/fl-a && -e stopped-at ]] || exit 0
        read -r epoch _ <"vol/$(<attached/fl-a)"
        figures="planned_blocks=32768 compared_blocks=32768 copied_blocks=32768 discarded_blocks=0 joined_chunks=64 dirty_chunks=64" more=0
        [[ $epoch == "$(<stopped-at)" ]] || {
            figures="planned_blocks=4194304 compared_blocks=1064960 copied_blocks=32768 discarded_blocks=3129344 joined_chunks=64 dirty_chunks=0"
            more=4000000
        }
        for ((i = 0; i < $(cat lines 2>/dev/null || echo 1); i++)); do
            echo "flaminio-node: resync_summary volume=$(<attached/fl-a) member=fl-b epoch=$epoch $figures aborted_rounds=0 elapsed_us=$((2000000 + more))" |
                sed -E "$(cat line 2>/dev/null)" >>log
        done
        echo "$((5000 + $(cat rx 2>/dev/null || echo 145000000))) $((7000 + more + $(cat tx 2>/dev/null || echo 1000000)))" >counters
        touch resynced
        ;;
    down)
        act "down $vm"
        [[ $vm != fl-b || ! -e attached/fl-a ]] || cut -d' ' -f1 "vol/$(<attached/fl-a)" >stopped-at
        rm -f "node/$vm" "attached/$vm"
        echo "5000 7000" >counters
        ;;
    challenge) running ;;
    attach)
        running
        act "serve $vm $volume"
        read -r epoch target <"vol/$volume"
        [[ $target == "$vm" ]] || exit 1
        echo "$((epoch + 1)) $vm" >"vol/$volume"
        echo "$volume" >"attached/$vm"
        echo /dev/ublkb3
        ;;
    device) echo "${DEVICE_ANSWER-/dev/ublkb3}" ;;
    detach)
        running
        act "detach $vm $volume"
        ! knob "io/$vm" || echo "IO GOES ON" >>calls
        if [[ $(cat "attached/$vm" 2>/dev/null) == "$volume" ]]; then rm "attached/$vm"; echo detached; else echo "not attached"; fi
        ;;
    *) exit 9 ;;
esac
SSH
cat >"$t/bin/git" <<'GIT'
#!/usr/bin/env bash
case "$*" in
    *"rev-parse HEAD") printf '1%.0s' {1..40} ;;
    *"status --porcelain -- dataplane") [[ ! -e $STATE/dirty-checkout ]] || echo " M dataplane/x" ;;
    "ls-files -z dataplane") printf 'scripts/lib.sh\0' ;;
    *) exit 9 ;;
esac
GIT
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
date() {
    [[ $* == "-u +%F" ]] || { command date "$@"; return; }
    echo x >>"$STATE/days"
    if [[ -e $STATE/day && $(wc -l <"$STATE/days") -ge $(<"$STATE/day") ]]; then echo 2027-01-02; else echo 2027-01-01; fi
}
# The first bash to read this is the check's own ($0 is not its name yet).
[[ -e $STATE/pid ]] || echo $$ >"$STATE/pid"
ENV

nodes='{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"fl-c"},{"id":"rhythm","alive":true,"draining":true},{"id":"fl-w","alive":true,"labels":{"flaminio.io/witness":""}}]}'
# check WHAT RC [KNOB...]: the check with these knobs exits RC (a pattern). FL_C=1: fl-c exists.
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$part.$n
    shift 2
    mkdir -p "$s"/{node,attached,vol,replicas,io,lab/fl-c}
    touch "$s/calls" "$s/node/fl-a" "$s/node/fl-b"
    [[ -z ${FL_C:-} ]] || touch "$s/lab/fl-c/created"
    echo "flaminio-node: resync_summary volume=earlier member=fl-b" >"$s/log"
    echo "$nodes" >"$s/nodes"
    for knob; do
        case $knob in
            stopped.*) rm "$s/node/${knob#stopped.}" ;;
            *=*) echo "${knob#*=}" >"$s/${knob%%=*}" ;;
            *) touch "$s/$knob" ;;
        esac
    done
    rc=0
    # With a caller's environment that must not reach the nodes.
    # And with SIGPIPE not ignored, as CI may have it.
    local run=(env ${unpipe[@]+"${unpipe[@]}"} "BASH_ENV=$t/env" "PATH=$t/bin:$PATH" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" FORMAT=1 VOL=vol1 AS=io
        timeout 90 "$t/repo/scripts/checks/dirty-resync.sh")
    if [[ -e $s/piped ]]; then
        # Without bash's notice that the reader was killed.
        { "${run[@]}" 2>&1 | (echo "$BASHPID" >"$s/reader"; exec cat >"$s/err"); rc=${PIPESTATUS[0]}; } 2>/dev/null
    else
        "${run[@]}" >"$s/out" 2>"$s/err" || rc=$?
    fi
    [[ ! -e $s/unsent && ! -e $s/int && ! -e $s/int-again ]] || fail "a Ctrl-C did not arrive"
    # Not to be read: it has no end.
    [[ ! -e $s/full ]] || rm "$s"/lab/dirty-resync/*/restore.log
    [[ $rc =~ ^($want)$ ]] || fail "exit $rc, want $want: $(tail -3 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
refused() { # MESSAGE: said, with nothing changed
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
}
created_only() { [[ $(wc -l <"$s/calls") == 1 && $(<"$s/calls") == "create "* ]] || fail "did more: $(tr '\n' ';' <"$s/calls")"; }
# Both data planes run, nothing is left of what was created, and nothing else was touched.
restored() {
    local left
    left=$(find "$s/attached" "$s/vol" "$s/replicas" "$s/io" -type f)
    [[ -z $left && -e $s/node/fl-a && -e $s/node/fl-b ]] || fail "left: ${left//$'\n'/ } (nodes: $(find "$s/node" -type f | tr '\n' ' '))"
    [[ $(sed -n 's/^create \([^ ]*\) .*/\1/p' "$s/calls" | sort -u) == $(sed -n 's/^delete //p' "$s/calls" | sort -u) ]] ||
        fail "created and deleted differ"
    uncalled "FORMAT|fl-c|vol1|confirm|IO GOES ON"
    unsaid "not undone"
}

# A failure of a run, after which all is as before.
failure() { # WHAT MESSAGE KNOB...
    check "$1" "1|130|141" "${@:3}"
    said "$2"
    unsaid "OK:"
    restored
}

# The same for a Ctrl-C, which the check itself ends on: 130 would be bash's own end.
ctrl_c() { # WHAT KNOB...
    check "$1" 1 "${@:2}"
    said "restored: both data planes run"
    unsaid "OK:"
    restored
}

# It is not begun again by another signal.
once() { [[ $(grep -c "restoring after a failure" "$s/err") == 1 ]] || fail "the restore began more than once"; }

part_refusals() {
    # Refusals, S12.
    check "a clock that is not admitted" 1 'clock.fl-a={"admitted":false}
    [fl-a] error: clock profile refused; qualified physical host and operator clock contract required'
    refused "fl-a: its clock is not admitted, so it cannot run the data plane (#83"
    check "no build" 1 "clock.fl-b=flaminio-io not built; run make deploy"
    refused "fl-b: its clock cannot be checked: flaminio-io not built"
    check "a VM that cannot be reached" 1 lost.fl-b
    refused "fl-b cannot be reached"
    check "a store identity that is not active" 1 mode=LEGACY
    refused "the store identity mode is not ACTIVE (LEGACY)"
    check "a data plane that does not run" 1 stopped.fl-b
    refused "fl-b: its data plane does not run"
    check "fl-b with volumes" 1 "list.fl-b=ok limit 8 v1 stopping v2 running"
    refused "fl-b has volumes attached (v1 v2)"
    check "fl-a with a maintenance target" 1 "maintenance.fl-a=ok limit 2 v9 running 7"
    refused "fl-a has volumes attached (v9)"
    for answer in "ok none" "error: x" "ok limit 8 v1" "ok limit 8 v1;id running" ""; do
        check "fl-a answering '$answer'" 1 "list.fl-a=$answer"
        refused "fl-a: cannot read what its data plane has attached"
    done
    check "a third node that takes replicas" 1 'nodes={"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"fl-c","alive":true}]}'
    refused "the nodes that would take replicas are 'fl-a fl-b fl-c'"
    check "fl-b draining" 1 'nodes={"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true,"draining":true}]}'
    refused "the nodes that would take replicas are 'fl-a'"
    FL_C=1 check "fl-c answering nonsense" 1 node/fl-c "list.fl-c=ok v1 /dev/ublkb1"
    refused "fl-c: cannot tell which volumes it has attached"
    FL_C=1 check "fl-c with a volume that cannot be looked up" 1 node/fl-c "list.fl-c=ok limit 8 v1 running"
    refused "fl-c has v1 attached, which cannot be looked up"
    FL_C=1 check "fl-c with a volume whose record cannot be read" 1 node/fl-c "list.fl-c=ok limit 8 v1 running" 'other={}'
    refused "fl-c has v1 attached, whose replicas cannot be read"
    for refs in '"replicas":["fl-c","fl-b"]' '"replicaRefs":[{"node":"fl-c"},{"node":"fl-a"}]'; do
        FL_C=1 check "fl-c with a volume on $refs" 1 node/fl-c "list.fl-c=ok limit 8 v1 running" "other={\"volume\":{\"chunks\":[{$refs}]}}"
        refused "v1, attached on fl-c, has replicas on"
    done
    check "its volume exists" 1 exists-already
    refused "exists already"
    check "another binary on disk" 1 old-binary
    refused "runs another flaminio-io than the one it would start"
    check "a checkout with changes" 1 dirty-checkout
    refused "dataplane/ has changes that no commit has"
    check "another commit in the VMs" 1 not-deployed
    refused "fl-a: the data plane's sources there are not those of this checkout's commit"
    CURSOR="x' ; id" check "a cursor that is none" 1
    refused "cannot read the journal's cursor"

    # The create.
    check "a create that finds the volume" 1 create=exists
    created_only
    unsaid "make vol-delete"
    for how in create=lost create=refused "int=^create"; do
        check "a create that ends with $how" 1 "$how"
        created_only
        said "VOL=$(cat "$s/last") make vol-delete"
    done
    check "a replica elsewhere" 1 placement=fl-c
    said "is not 64 chunks of 256 MiB, each with a replica on fl-a and on fl-b"
    restored
}

part_six_runs() {
    # Six runs. fl-c, whose data plane is stopped, is left so.
    FL_C=1 check "six runs" 0
    said "OK: six runs passed"
    restored
    want="create V 16G 2 1 256M fl-a;detach fl-b V;attach fl-a V;serve fl-a V;data fl-a write base;down fl-b;data fl-a write first;REPLACE"
    want+="data fl-a write second;watch;up fl-b;data fl-a verify;detach fl-a V;unhold fl-a V;down fl-a;attach fl-b V;serve fl-b V;data fl-b verify;"
    want+="stop-io fl-a;stop-io fl-b;up fl-a;detach fl-a V;unhold fl-a V;detach fl-b V;unhold fl-b V;detach fl-a V;detach fl-b V;delete V;sweep fl-a;sweep fl-b;"
    v=$(cat "$s/last") v=${v%-6}
    for i in 1 2 3 4 5 6; do
        got=$(awk -v from="create $v-$i " '/^create / { on = index($0, from) == 1 } on' "$s/calls" | sed "s/$v-$i/V/g" | tr '\n' ';')
        steps=${want/REPLACE/}
        # The fake fl-b is stopped here, so its best-effort detach records nothing.
        ((i % 2)) || steps=${want/REPLACE/detach fl-a V;unhold fl-a V;attach fl-a V;serve fl-a V;}
        [[ $got == "$steps" ]] || fail "run $i did: $got"
    done
    [[ $(jq -rs 'map(.mode) | join(" ")' "$s"/lab/dirty-resync/*/passed.jsonl) == "same replaced same replaced same replaced" ]] || fail "not alternating"
    for row in '| same | resync time (µs) | 2000000 | 0% | stable | 2000000, 2000000, 2000000 |' \
        '| replaced | sent by the member (bytes) | 5000000 | 0% | stable | 5000000, 5000000, 5000000 |' \
        '| sent by the member (bytes) | 4000000 | 1000000 | stable |' '| resync time (µs) | 4000000 | 1000000 | stable |' \
        '| same | wall time, with the start and polling (ms) | 4200 | 0% | stable | 4200, 4200, 4200 |' \
        '| same | aborted (rounds) | 0 | 0% | stable | 0, 0, 0 |' '| received by the member (bytes) | 0 | 0 | stable |'; do
        grep -qF -- "$row" "$s/out" || fail "no row '$row'"
    done
    grep -q 'sources deployed in the VMs were those of commit `1\{40\}`' "$s/out" || fail "the results do not name the commit"
    grep -q "built from those sources was not checked" "$s/out" || fail "the results claim more of the binaries than is known"
    grep -q "resolution is the polling's, 0.5 s" "$s/out" || fail "the results do not give the wall time's resolution"
    grep -q "digests' cost is the difference in bytes sent" "$s/out" || fail "the results do not say where the digests' cost is"
    [[ $(grep -c "wall time, " "$s/out") == 2 ]] || fail "the wall times are subtracted"

    # The figures by themselves: median, spread, and what is unstable.
    what="the summary's arithmetic"
    figures() { # MODE ELAPSED DISCARDED
        echo "{\"mode\":\"$1\",\"rx\":100,\"tx\":$2,\"elapsed_us\":$2,\"wall_ms\":1,\"planned\":1,\"compared\":1,\"copied\":1,\"discarded\":$3,\"joined\":64,\"dirty\":0,\"aborted\":0}"
    }
    {
        figures same 110 0
        figures replaced 330 0
        figures same 100 7
        figures replaced 300 0
        figures same 104 0
        figures replaced 310 0
    } >"$t/six"
    sed -n '/^summarize()/,/^}/p' "$scripts/checks/dirty-resync.sh" >"$t/summarize.sh"
    # shellcheck source=/dev/null
    source "$t/summarize.sh"
    summarize "$t/six" >"$t/table" || fail "it does not run"
    for row in '| same | resync time (µs) | 104 | 9.62% | stable | 100, 104, 110 |' '| replaced | resync time (µs) | 310 | 9.68% | stable | 300, 310, 330 |' \
        '| same | discarded (blocks) | 0 | - | **unstable** | 0, 0, 7 |' '| resync time (µs) | 206 | 51.5 | stable |'; do
        grep -qF -- "$row" "$t/table" || fail "no row '$row'"
    done
    sed 's/110/111/g' "$t/six" >"$t/wide"
    summarize "$t/wide" >"$t/table"
    for row in '| same | resync time (µs) | 104 | 10.58% | **unstable** | 100, 104, 111 |' '| resync time (µs) | 206 | 51.5 | **unstable** |'; do
        grep -qF -- "$row" "$t/table" || fail "no row '$row'"
    done
    ! summarize <(head -5 "$t/six") >/dev/null 2>&1 || fail "it took five runs"
}

part_failures() {
    # Failures of the first run, a same-target one, S11.
    failure "no summary" "logged no summary" lines=0
    failure "two summaries" "logged more than one summary" lines=2
    failure "a summary more, later" "was resynced again" again
    failure "a summary of another epoch" "the summary is of epoch 2, not" 'line=s/epoch=[0-9]+/epoch=2/'
    failure "a summary of another member" "cannot be read" 'line=s/member=fl-b/member=fl-c/'
    failure "a summary with a field more" "cannot be read" 'line=s/$/ x=1/'
    failure "a summary with a number that is none" "cannot be read" 'line=s/copied_blocks=[0-9]+/copied_blocks=99999999999999999999/'
    failure "a round that was aborted" "1 rounds were aborted" 'line=s/aborted_rounds=0/aborted_rounds=1/'
    failure "a chunk that did not join" "63 chunks joined" 'line=s/joined_chunks=64/joined_chunks=63/'
    failure "more copied than W" "32769 blocks were copied" 'line=s/copied_blocks=[0-9]+/copied_blocks=32769/'
    failure "nothing copied" "0 blocks were copied" 'line=s/copied_blocks=[0-9]+/copied_blocks=0/'
    failure "a whole plan of the same target" "only 63 of 64 chunks" 'line=s/dirty_chunks=64/dirty_chunks=63/'
    failure "more planned than W" "32769 blocks were planned" 'line=s/planned_blocks=32768/planned_blocks=32769/'
    failure "too much received" "over the limit of 167772160" rx=167772161
    failure "too little received" "do not show the resync" rx=134217727
    failure "a counter that went back" "the counters of fl-b went back" tx=-6999
    failure "a watch that is lost" "invalid run: the watch of the ISRs ended before" watch=lost
    failure "a clock that goes back" "invalid run: the clock of fl-a gave" watch=clock
    log=$(cat "$s"/lab/dirty-resync/*/run-1.counters)
    [[ $log == "clock_start_ns 1790000000000000000"$'\n'"before_rx_tx 5000 7000"$'\n'"after_rx_tx 145005000 1007000"$'\n'"clock_end_ns 1780000000000000000" ]] ||
        fail "the raw counters are not kept: $log"
    failure "a log that cannot be read later" "cannot read the log of fl-a" log-fails=2
    unsaid "was resynced again"
    failure "fl-b in no ISR after the first writes" "waiting for every ISR to be full" $'then=^data fl-a write base\ntouch not-full'
    failure "fl-b back in the ISRs before its start" "fl-b is in an ISR, though its data plane was stopped" $'then=^data fl-a write second\ntouch stays-in-isr'
    failure "another target during the comparison" "has another target than the one measured" $'then=^data fl-a verify\ntouch bump'
    failure "fl-a back in the ISRs while fl-b's copy is read" "fl-a came back into an ISR while" $'then=^data fl-b verify\ntouch back-in-isr'
    failure "fl-a's data plane back while fl-b's copy is read" "the data plane of fl-a ran while" $'then=^data fl-b verify\ntouch alive'
    failure "an epoch that does not grow" "has epoch '3' after its attach, not one above 3" stuck
    failure "another volume attached before the stop" "fl-b has other volumes attached (v1)" \
        $'then=^data fl-a write base\necho ok limit 8 v1 running >list.fl-b'
    uncalled "^down fl-b"
    failure "fl-b that does not leave the ISRs" "waiting for every ISR to be fl-a alone" stays-in-isr
    failure "fl-a that does not leave the ISRs" "waiting for every ISR to be fl-b alone" back-in-isr
    failure "a data plane that survives its stop" "own copy could not be checked" alive
    failure "wrong data through fl-a" "failed: data fl-a verify" "fail=^data fl-a verify"
    failure "wrong data on fl-b" "failed: data fl-b verify" "fail=^data fl-b verify"
    # With the caller's clock contract, which every check of the clock must use.
    CLOCK_CONTRACT=/etc/flaminio/other.json DEVICE_ANSWER='/dev/ublkb3;id' failure "a device that is none" "invalid device from fl-a"
    # And of the second, with its target replaced.
    failure "a dirty plan of a replaced target" "64 chunks were resynced from a dirty set" 'line=s/ dirty_chunks=0/ dirty_chunks=64/'
    [[ $(grep -c "^create" "$s/calls") == 2 ]] || fail "not in the second run"
    failure "another binary in the second run" "the binaries changed" other-binary=3
    [[ $(grep -c "^create" "$s/calls") == 1 ]] || fail "not before the second run"
    failure "another day in the second run" "the day (UTC) changed" day=3
    failure "another binary by the end" "the binaries changed" other-binary=13
    [[ $(grep -c "^create" "$s/calls") == 6 ]] || fail "not after the sixth run"
}

part_restoring() {
    # A step that fails, and a Ctrl-C in it: all is put back.
    for step in "attach fl-a" "data fl-a write base" "down fl-b" "up fl-b" "down fl-a" "serve fl-b"; do
        failure "a failed '$step'" "restored: both data planes run" "fail=^$step"
        ctrl_c "a Ctrl-C in '$step'" "int=^$step"
    done
    failure "a deletion that fails once" "restored: both data planes run" "fail=^delete"
    failure "a deletion that fails once, after a failure" "restored: both data planes run" rx=1 "fail=^delete"
    ctrl_c "a Ctrl-C, and a log that cannot be written" full "int=^data fl-a write base"
    # A second Ctrl-C, during the restore, changes nothing: after a failure, and after a first one.
    for step in "stop-io fl-a" "up fl-b" "delete"; do
        failure "a failure, then a Ctrl-C in the restore's '$step'" "restored: both data planes run" "fail=^data fl-a write first" "int-again=^$step"
        once
        ctrl_c "a second Ctrl-C in the restore's '$step'" "int=^data fl-a write first" "int-again=^$step"
        once
    done
    # Its writes go on in fl-a: nothing is detached, started or deleted there before they are known to have ended.
    ctrl_c "a write that does not stop at once" "int=^data fl-a write base" "fail=^stop-io fl-a"
    [[ $(grep -c "^stop-io fl-a" "$s/calls") == 2 ]] || fail "did not ask twice"
    for state in deactivating active ""; do
        check "a write whose unit stays '$state'" 1 "int=^data fl-a write base" "stop-state.fl-a=$state"
        v=$(cat "$s/last")
        said "not undone: stop the run's reads and writes on fl-a: scripts/lab.sh exec fl-a sudo systemctl stop flaminio-${v%-1}"
        said "not undone: only once its reads and writes have ended, detach $v, start the data planes and delete it, which is one command: VOL=$v make vol-delete"
        unsaid "restored: "
        uncalled "^delete|^detach fl-a|^up fl-a|IO GOES ON"
        [[ -e $s/attached/fl-a && -e $s/vol/$v ]] || fail "the volume is not left as it was"
    done
    # A Ctrl-C ends the \`tee\` that the check writes to as well, and so does a reader that has seen enough.
    for step in "data fl-a write base" "down fl-b"; do
        check "a Ctrl-C in '$step', with the output lost" 1 piped "int=^$step"
        restored
        [[ $(grep -c "restoring after a failure" "$s"/lab/dirty-resync/*/restore.log) == 1 ]] || fail "the restore began more than once"
        grep -qF "restored: both data planes run" "$s"/lab/dirty-resync/*/restore.log || fail "restore.log does not say so"
    done
    check "a Ctrl-C with the output lost, and a deletion that fails" 1 piped "int=^down fl-b" "fail-all=^delete"
    grep -qF "not undone: delete $(cat "$s/last"), with its copies on every node: VOL=$(cat "$s/last") make vol-delete" "$s"/lab/dirty-resync/*/restore.log || fail "restore.log does not name what is left"
    [[ -e $s/node/fl-b ]] || fail "fl-b's data plane is left stopped"
    what="a step of the restore that fails halfway"
    {
        sed -n '/^try()/,/^}/p;/^put_back()/,/^}/p;/^tell()/,/^}/p;/^restore()/,/^}/p' "$scripts/checks/dirty-resync.sh"
        cat <<'STUBS'
warn() { echo "$*" >&2; }
sleep() { :; }
stop_io() { :; }
cmd_vol() { :; }
start_node() { :; }
delete_ours() { false; echo "WENT ON"; }
ours=v creating="" target=fl-a member=fl-b unit=u left=() logs=$1
exec 3>&2
trap restore EXIT
exit 1
STUBS
    } >"$t/restore.sh"
    mkdir "$t/steps"
    bash "$t/restore.sh" "$t/steps" 2>"$t/steps/err"
    grep -q "not undone: delete v" "$t/steps/err" || fail "it was taken for done"
    ! grep -q "WENT ON" "$t/steps/restore.log" || fail "it went on after a failed command"
    # What cannot be undone is named, and the rest is still done.
    check "a data plane that does not start" 1 "fail-all=^up fl-b"
    said "not undone: start the data plane of fl-b: scripts/lab.sh node up fl-b"
    said "not undone: delete $(cat "$s/last"), with its copies on every node: VOL=$(cat "$s/last") make vol-delete"
    unsaid "restored: "
    called "^detach fl-a"
    check "a volume that cannot be deleted" 1 rx=1 "fail-all=^delete"
    said "not undone: delete $(cat "$s/last"), with its copies on every node: VOL=$(cat "$s/last") make vol-delete"
    [[ -e $s/node/fl-a && -e $s/node/fl-b && ! -e $s/attached/fl-a && ! -e $s/attached/fl-b ]] || fail "the rest was not done"
    FL_C=1 check "a deletion that waits for fl-c" 1 rx=1 pending=fl-c
    v=$(cat "$s/last")
    said "not undone: delete $v, with its copies on every node: VOL=$v make vol-delete"
    grep -qF "$v still pending for fl-c after" "$s"/lab/dirty-resync/*/restore.log || fail "restore.log does not name fl-c"
    uncalled "fl-c"
}

# At the same time, each with cases of its own.
pids=()
for part in guest refusals six_runs failures restoring; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "dirty-resync-test: ok"
