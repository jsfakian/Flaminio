#!/usr/bin/env bash
# Checks the gray-failure check offline (docs/issues/47, S15): scripts/checks/gray-failure.sh, scripts/guest/chaos.sh
# and scripts/guest/gray-failure.sh. They run whole, from a copy whose connection to the VMs is a fake that runs the guest
# scripts here, with tc, systemctl, systemd-run and fio faked. Time is a fake too: a file with the clock, which each
# `sleep` of the check moves on. For every second of it the fake adds what the nodes send, the load's latency and
# the target's judgements. Each node's clock is another one. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "gray-failure-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in python3 jq pgrep; do
    command -v "$tool" >/dev/null || {
        echo "gray-failure-test: needs $tool"
        exit 1
    }
done
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
unset TARGET REPLICAS MODE CONFIRM VOL LOCAL_STATE_DIR MAKEFLAGS MAKELEVEL MFLAGS
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0 n=0 part="" what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

# --- The fakes ---

mkdir -p "$t/repo" "$t/bin"
cp -R "$scripts" "$t/repo/"
stub() {
    printf '#!/usr/bin/env bash\n: "${STATE:?}" "${CASE:?}"\n%s\n' "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
# In a VM, whose files are in STATE. The calls that change the VM go to `guest-calls`.
# `dies`: the script dies after its next call.
stub sudo '[[ -e $STATE/dies ]] || exec "$@"
rm "${STATE:?}/dies"
"$@"
kill -KILL "$PPID"'
stub tc 'echo "tc $*" >>"$STATE/guest-calls"
case "$*" in
    "qdisc del dev wg0 root handle 49:")
        [[ ! -e $STATE/stuck && $(<"$STATE/qdisc") == "qdisc "*" 49: "* ]] || { echo "Error: Invalid handle." >&2; exit 2; }
        echo "qdisc noqueue 0: root refcnt 2" >"$STATE/qdisc" ;;
    "qdisc show dev wg0") [[ ! -e $STATE/no-show ]] || exit 1; cat "$STATE/qdisc" ;;
    "qdisc add dev wg0 root handle 49: netem delay "?*)
        [[ $(<"$STATE/qdisc") == "qdisc noqueue "* ]] || { echo "Error: Exclusivity flag on, cannot modify." >&2; exit 2; }
        echo "qdisc netem 49: root refcnt 2 limit 1000 delay ${*##* }" >"$STATE/qdisc" ;;
    *) exit 1 ;;
esac'
stub systemctl 'echo "systemctl $*" >>"$STATE/guest-calls"
case "$*" in
    "stop flaminio-chaos-unslow.timer flaminio-chaos-unslow.service") [[ -e $STATE/timer ]] || exit 5; rm "${STATE:?}/timer" ;;
    "reset-failed flaminio-chaos-unslow.timer flaminio-chaos-unslow.service") rm "${STATE:?}/unit-failed" ;;
    *) exit 1 ;;
esac'
# As the real one: an earlier unit of the name refuses it, and by default it may fire a minute late.
stub systemd-run 'echo "systemd-run $*" >>"$STATE/guest-calls"
[[ ! -e $STATE/no-timer && ! -e $STATE/timer && ! -e $STATE/unit-failed ]] || { echo "Failed to start transient timer unit" >&2; exit 1; }
late=60
while [[ $1 == --* ]]; do
    case $1 in
        --quiet | --unit=flaminio-chaos-unslow) ;;
        --on-active=*) after=${1#*=} ;;
        --timer-property=AccuracySec=1s) late=1 ;;
        *) exit 9 ;;
    esac
    shift
done
{ echo $(($(<"$CASE/clock") + (after + late) * 1000)); printf "%q " "$@"; echo; } >"$STATE/timer"'
# The load runs until the clock says that it is over, or until it is stopped.
stub fio 'echo "$*" >>"$CASE/fio-calls"
for arg; do
    case $arg in --output=*) out=${arg#*=} ;; --write_lat_log=*) lat=${arg#*=} ;; --runtime=*) runtime=${arg#*=} ;; esac
done
status=0 errors="0 0"
if [[ -z ${runtime:-} ]]; then
    [[ ! -e $CASE/bad-fill ]] || status=1 errors="5"
    # The first write makes a node slow, and the attach that follows ends its target.
    echo "flaminio-node: $(<"$CASE/volume"): latency of fl-b at epoch 6: slow for at least 1 windows: samples 9, behind 9, late 9 us, median (estimate) 9 us, others 9 us
flaminio-node: $(<"$CASE/volume"): session to fl-b lost: detached" >>"$CASE/fl-c/log"
else
    [[ ! -e $CASE/stopped ]] || exit 143
    start=$(<"$CASE/clock") now=0
    [[ ! -e $CASE/bad-io ]] || status=1 runtime=$(<"$CASE/bad-io")
    [[ ! -e $CASE/quiet-error ]] || errors="5 0"
    [[ ! -e $CASE/short-load ]] || runtime=$(<"$CASE/short-load")
    echo $((start + runtime * 1000)) >"$CASE/fio.new"
    mv "$CASE/fio.new" "$CASE/fio"
    until [[ -n $now ]] && ((now >= start + runtime * 1000)); do
        [[ -e $CASE/fio ]] || exit 143
        sleep 0.02
        read -r now <"$CASE/clock"
    done
    for i in 1 2; do cp "$CASE/lat.$i" "${lat}_lat.$i.log"; done
fi
for e in $errors; do echo "{\"jobname\":\"j\",\"error\":$e}"; done | jq -s "{jobs: .}" >"$out"
rm -f "${CASE:?}/fio"
exit "$status"'

# The world: `tick N` lets N seconds pass. Knobs, files of the case:
#   move, back     the reads move at that second of the fault, and return at that one after its end (7, 8); "never"
#   old            the build from before the change: no reads move, and nothing is judged
#   silent         the judgements are not logged
#   healthy, during, after    "SECOND COMMAND": COMMAND at that second of the phase, in the case's directory
#   mute           "NODE FIRST LAST": its readings of those seconds of the fault do not come
#   write-ms       the writes' latency during the fault, in ms (101)
#   no-read        no read completes during the fault
#   sends          "A B": what the node that serves the reads and the other send in each second before the fault, in bytes
#   reads-until    no read completes after that second of the recovery
cat >"$t/world.sh" <<'WORLD'
: "${CASE:?}"
judge() { # NODE TEXT [EPOCH]
    local figures="samples 400, behind 399, late 4800000 us" medians=", median (estimate) 114687 us, others 895 us"
    [[ $2 != *lapse* ]] || medians=", median (estimate) - us, others - us" figures="samples 0, behind 0, late 0 us"
    echo "flaminio-node: $(<"$CASE/volume"): latency of $1 at epoch ${3:-7}: $2: $figures$medians" >>"$CASE/fl-c/log"
}
# Its first line in `value`. Without a process, as all that each second does.
knob() { [[ -e $CASE/$1 ]] && { read -r value <"$CASE/$1" || true; }; }
at() { # KNOB SECOND
    local second command
    [[ -e $CASE/$1 ]] && read -r second command <"$CASE/$1" && [[ $second == "$2" ]] || return 0
    cd "$CASE" && eval "$command"
    cd - >/dev/null || return
}
tick() {
    local i clock node value command slow serving other move=7 back=8 bytes total healthy fault recovery
    read -r clock <"$CASE/clock"
    ! knob move || move=$value
    ! knob back || back=$value
    for ((i = 0; i < $1; i++)); do
        clock=$((clock + 1000)) slow=""
        echo "$clock" >"$CASE/clock"
        for node in fl-a fl-b; do
            if [[ -e $CASE/$node/timer ]] && { read -r value; read -r command; } <"$CASE/$node/timer" && ((clock >= value)); then
                rm "${CASE:?}/$node/timer"
                echo "the timer fires" >>"$CASE/$node/guest-calls"
                (export STATE="$CASE/$node" CASE PATH="$BIN:$PATH"; eval "$command")
            fi
            read -r value <"$CASE/$node/qdisc"
            [[ $value != *netem* ]] || slow=$node
        done
        # Seconds of the load before the fault, of the fault, and since its end.
        read -r healthy fault recovery <"$CASE/seconds"
        read -r serving <"$CASE/serving"
        other=fl-a
        [[ $serving != fl-a ]] || other=fl-b
        if [[ -n $slow ]]; then
            fault=$((fault + 1))
            if [[ $fault == "$move" && ! -e $CASE/old ]]; then
                [[ -e $CASE/silent ]] || judge "$slow" "slow for at least 1 windows"
                serving=$other
            fi
            at during "$fault"
        elif ((fault > 0)); then
            recovery=$((recovery + 1))
            if [[ $recovery == "$back" && ! -e $CASE/old ]]; then
                [[ -e $CASE/silent ]] || judge "$other" "not slow"
                serving=$other
            fi
            at after "$recovery"
        elif [[ -e $CASE/fio ]]; then
            healthy=$((healthy + 1))
            at healthy "$healthy"
        fi
        ! knob serving-now || { serving=$value; rm "${CASE:?}/serving-now"; }
        echo "$serving" >"$CASE/serving"
        echo "$healthy $fault $recovery" >"$CASE/seconds"
        for node in fl-a fl-b; do
            bytes=200000
            if [[ $node == "$serving" ]]; then bytes=50000000; [[ $node != "$slow" ]] || bytes=5000000; fi
            if ((fault == 0)) && knob sends; then if [[ $node == "$serving" ]]; then bytes=${value% *}; else bytes=${value#* }; fi; fi
            read -r total <"$CASE/$node/sent"
            total=$((total + bytes))
            echo "$total" >"$CASE/$node/sent"
            if knob mute && [[ $value == "$node "* ]] && read -r _ value command <<<"$value" && ((fault >= value && fault <= command && recovery == 0)); then continue; fi
            # shellcheck disable=SC2154 # logs: the check's own
            [[ ! -e $CASE/$node/reading ]] || { read -r value <"$CASE/$node/skew"; echo "$((clock + value)) $total" >>"$logs/sent.$node"; }
        done
        if [[ -e $CASE/fio ]]; then
            total=900000
            [[ -z $slow || $serving != "$slow" ]] || total=101000000
            [[ -n $slow && -e $CASE/no-read ]] || { knob reads-until && ((recovery > value)); } || echo "$((clock + 3600000)), $total, 0, 0, 0" >>"$CASE/lat.1"
            total=1500000
            if [[ -n $slow ]]; then total=101000000; ! knob write-ms || total=${value}000000; fi
            echo "$((clock + 3600000)), $total, 1, 0, 0" >>"$CASE/lat.2"
        fi
    done
}
WORLD

# The lab's side. More knobs:
#   volumes, tombstones, nodes, mode     what the metadata service has   lists.N    what N has attached
#   clock.N, lost.N                      N's clock; N cannot be reached  link.N     the qdisc of its wg0
#   no-move                              a move is refused               half       an ISR never fills
#   fail=PATTERN, fail-all=PATTERN       the first call that matches fails; each one
#   no-answer=PATTERN                    the first such call is done, but its answer is lost
#   int=PATTERN, int-again=PATTERN       a Ctrl-C arrives during the first such call; and another, during the first after it
#   int-load                             a Ctrl-C arrives as soon as the load runs, before the check has its process id
#   busy                                 the load cannot be stopped
#   late-fault                           a cut-off slow on adds its fault only while the volume is deleted
cat >>"$t/repo/scripts/lib.sh" <<'FAKES'
# The scripts source this: $$ is the check's own pid.
source "$WORLD"
matches() { [[ -e $CASE/$1 && $2 =~ $(<"$CASE/$1") ]]; }
act() {
    echo "$*" >>"$CASE/calls"
    if matches int "$*"; then
        rm "${CASE:?}/int"
        kill -INT $$
    elif [[ ! -e $CASE/int ]] && matches int-again "$*"; then
        rm "${CASE:?}/int-again"
        kill -INT $$
    fi
    ! matches fail "$*" || { rm "${CASE:?}/fail"; echo "failed: $*" >&2; return 1; }
    ! matches fail-all "$*" || { echo "failed: $*" >&2; return 1; }
}
int_load() {
    [[ $BASH_COMMAND == 'load_pid=$!' ]] || return 0
    spin test -e "$CASE/fio"
    rm "${CASE:?}/int-load"
    trap - DEBUG
    kill -INT $$
}
[[ ! -e $CASE/int-load ]] || trap int_load DEBUG
answered() { ! matches no-answer "$*" || { rm "${CASE:?}/no-answer"; return 255; }; }
# spin CMD...: until CMD, for at most 20 s of the real time.
spin() {
    local _
    for _ in {1..1000}; do ! "$@" || return 0; command sleep 0.02; done
    echo "the fake waited in vain: $*" >&2
    return 1
}
ended() { ! kill -0 "$load_pid" 2>/dev/null; }
begun() { [[ -e $CASE/fio && -e $CASE/fl-a/reading && -e $CASE/fl-b/reading ]]; }
begun_or_ended() { begun || ended; }
sleep() {
    local due=""
    [[ ! -e $CASE/fio ]] || read -r due <"$CASE/fio"
    tick "$1"
    SECONDS=$((SECONDS + $1))
    # The load sees that its time is over.
    [[ -z ${load_pid:-} || -z $due ]] || ((due > $(<"$CASE/clock"))) || spin ended
}
python3() { if [[ $* == *time_ns* ]]; then cat "$CASE/clock"; else command python3 "$@"; fi; }
away() { [[ -e $CASE/lost.$1 ]]; }
guest_here() { # VM SCRIPT ARGS...
    local script=$2 d=$CASE/$1 copy=$CASE/$1/script.$BASHPID env=${ENV_VARS:-}
    shift 2
    # No device here, and no file in the real /tmp.
    { cat "$SCRIPTS/guest/common.sh"; echo 'checked_ublk_device() { ublk_device "$1"; }'; sed "s|/tmp/|$d/tmp/|" "$script"; } >"$copy"
    eval "env ${env//\/tmp\//$d/tmp/} PATH=$BIN:\$PATH STATE=$d CASE=$CASE bash $copy $(guest_env "$@")"
}
run_on_vm() {
    local vm=$1 script=${2##*/}
    ! away "$vm" || return 255
    case "$script ${3:-}" in
        "node.sh clock-check") [[ ! -e $CASE/clock.$vm ]] || { cat "$CASE/clock.$vm" >&2; return 1; } ;;
        "node.sh challenge") ;;
        "node.sh list") if [[ -e $CASE/lists.$vm ]]; then cat "$CASE/lists.$vm"; [[ $(<"$CASE/lists.$vm") != "not running" ]] || return 3; else echo "ok limit 8"; fi ;;
        "node.sh attach") act "attach $vm" && touch "$CASE/$vm/attached" ;;
        "node.sh detach") if [[ -e $CASE/$vm/attached ]]; then act "detach $vm" && rm "${CASE:?}/$vm/attached" && echo detached; else echo "not attached"; fi ;;
        "node.sh device") echo /dev/ublkb3 ;;
        "node.sh logs") act "logs $vm" && cat "$CASE/$vm/log" ;;
        "chaos.sh slow") act "$vm $script ${*:3}" && guest_here "$@" && answered "$vm $script ${*:3}" ;;
        *) echo "no fake for $script ${*:3}" >&2; return 9 ;;
    esac
}
run_on_phys() { run_on_vm "$@"; }
run_detached() {
    local rc=0
    echo "$BASHPID" >"$CASE/loader"
    { act "$1 ${2##*/} ${*:3} $ENV_VARS" && guest_here "$@"; } || rc=$?
    [[ $3 != load ]] || touch "$CASE/load-returned"
    return "$rc"
}
vssh() {
    local vm=$1 command=$2
    ! away "$vm" || return 255
    case $command in
        *flaminio-meta*) eval "set -- ${command##*ca.crt }"; meta "$@" ;;
        *etcdctl*identity-mode*) printf '{"kvs":[{"value":"%s"}]}' "$(printf '{"mode":"%s"}' "$(<"$CASE/mode")" | base64)" ;;
        "tc qdisc show dev wg0") cat "$CASE/$vm/qdisc" ;;
        "date +%s%3N") echo $(($(<"$CASE/clock") + $(<"$CASE/$vm/skew"))) ;;
        *"/sys/class/net/wg0/statistics/tx_bytes"*) echo "$(($(<"$CASE/clock") + $(<"$CASE/$vm/skew"))) $(<"$CASE/$vm/sent")"; touch "$CASE/$vm/reading"; while [[ -e $CASE ]] && kill -0 $$ 2>/dev/null; do command sleep 0.1; done ;;
        "pgrep -x fio") spin begun_or_ended && begun ;;
        "sudo systemctl stop 'flaminio-gray-failure-*'; ! pgrep -x fio >/dev/null") act "$vm stop-load" && [[ ! -e $CASE/busy ]] && touch "$CASE/stopped" && rm -f "${CASE:?}/fio" ;;
        "cat /tmp/"*) act "$vm $command" && cat "$CASE/$vm/${command#cat /}" ;;
        *) echo "no fake for $command" >&2; return 9 ;;
    esac
}
meta() {
    local c='"code = NotFound"'
    case $1 in
        volumes | tombstones) cat "$CASE/$1" 2>/dev/null || echo '{}' ;;
        nodes) cat "$CASE/nodes" ;;
        get)
            [[ -e $CASE/chunks && $2 == "$(<"$CASE/volume")" ]] || { echo "$c" >&2; return 1; }
            jq -c --arg e "$(<"$CASE/epoch")" --arg v "$(<"$CASE/version")" '{volume: {epoch: $e, target: "fl-c", chunks: map({isrVer: $v, replicaRefs: map({node: .}), isrRefs: map({node: .})})}}' "$CASE/chunks" |
                if [[ -e $CASE/half ]]; then jq -c '.volume.chunks[3].isrRefs |= .[:1]'; else cat; fi
            ;;
        create)
            act "metactl $*" || return
            echo "$2" >"$CASE/volume"
            # Every other chunk has its second replica on the target's node.
            jq -nc --arg a "$7" '[range(16) | [$a, if . % 2 == 0 then (if $a == "fl-a" then "fl-b" else "fl-a" end) else "fl-c" end]]' >"$CASE/chunks"
            answered "metactl $*" && echo '{}'
            ;;
        move)
            act "metactl $*" || return
            if [[ -e $CASE/no-move ]]; then echo '{"reason":"no room"}'; return; fi
            jq -c --argjson i "$3" --arg f "$4" --arg to "$5" '.[$i] |= map(if . == $f then $to else . end)' "$CASE/chunks" >"$CASE/chunks.new"
            mv "$CASE/chunks.new" "$CASE/chunks"
            echo '{"applied":true}'
            ;;
        delete)
            [[ -e $CASE/chunks ]] || { echo "$c" >&2; return 1; }
            act "metactl $*" || return
            rm "${CASE:?}/chunks"
            [[ ! -e $CASE/late-fault ]] || { rm "${CASE:?}/late-fault"; echo "qdisc netem 49: root" >"$CASE/fl-a/qdisc"; }
            ;;
        *) act "metactl $*" && echo '{"volume":{"epoch":"7"}}' ;;
    esac
}
FAKES

# fresh KNOB...: a new case. KNOB is a file of it, KNOB=TEXT one with that text.
fresh() {
    local node knob
    n=$((n + 1)) s=$t/$part$n
    for node in fl-a fl-b fl-c; do
        mkdir -p "$s/$node/tmp"
        echo "qdisc noqueue 0: root refcnt 2" >"$s/$node/qdisc"
        echo 1000000 >"$s/$node/sent"
        # Of another volume.
        echo "flaminio-node: vol1: latency of fl-b at epoch 3: slow for at least 1 windows: samples 9, behind 9, late 9 us, median (estimate) 9 us, others 9 us
flaminio-node: vol1: session to fl-b failed: timeout" >"$s/$node/log"
    done
    mkdir -p "$s/lab/fl-c"
    touch "$s/lab/fl-c/created" "$s/calls"
    echo 111000 >"$s/fl-a/skew"
    echo -222000 >"$s/fl-b/skew"
    echo 3600000 >"$s/fl-c/skew"
    echo 1766700000000 >"$s/clock"
    echo "0 0 0" >"$s/seconds"
    echo fl-a >"$s/serving"
    echo ACTIVE >"$s/mode"
    echo 7 >"$s/epoch"
    echo 1 >"$s/version"
    echo '{"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-b","state":"NODE_STATE_ACTIVE","alive":true},
        {"id":"fl-c","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-w","labels":{"flaminio.io/witness":""}}]}' >"$s/nodes"
    for knob; do
        node=${knob%%=*}
        [[ $node != link.* ]] || node=${node#*.}/qdisc
        [[ $node != fl-?.* ]] || node=${node%%.*}/${node#*.}
        if [[ $knob == *=* ]]; then printf '%s\n' "${knob#*=}"; fi >"$s/$node"
    done
}
# run [VAR=VALUE...]: the check, on the case. Its log is in err.
run() {
    rc=0
    # timeout also undoes an ignored SIGINT, which bash could not trap. Without bash's notice of a check that was killed.
    { env ${unpipe[@]+"${unpipe[@]}"} "CASE=$s" "BIN=$t/bin" "WORLD=$t/world.sh" "LOCAL_STATE_DIR=$s/lab" VOL=vol1 AS=io FORMAT=1 TARGET=c "REPLICAS=a b" MODE=after CONFIRM=yes "$@" \
        timeout 100 bash "$t/repo/scripts/checks/gray-failure.sh" >"$s/out" 2>"$s/err" </dev/null || rc=$?; } 2>/dev/null
}
exits() { [[ $rc == "$1" ]] || fail "exit $rc, want $1: $(tail -4 "$s/err")"; }
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -4 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
untouched() { [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"; }
# Nothing of the run is left.
restored() {
    local node
    for node in fl-a fl-b fl-c; do
        [[ $(<"$s/$node/qdisc") == "qdisc noqueue "* ]] || fail "$node is still slow"
        [[ ! -e $s/$node/timer ]] || fail "$node still has a timer"
        [[ ! -e $s/$node/attached ]] || fail "the volume is still attached on $node"
    done
    [[ ! -e $s/fio ]] || fail "the load still runs"
    [[ ! -e $s/loader ]] || ! kill -0 "$(<"$s/loader")" 2>/dev/null || fail "the check still waits for the load"
    [[ ! -e $s/chunks ]] || fail "the volume is still there"
    ! grep -E "^metactl " "$s/calls" | grep -qvE "^metactl [a-z]+ $(cat "$s/volume" 2>/dev/null || echo gray-)" || fail "it touched another volume"
    unsaid "not undone"
}
# world N: N seconds pass, with no check.
# shellcheck source=/dev/null
world() { (export CASE=$s BIN=$t/bin logs=$s; source "$t/world.sh"; tick "$1"); }

# --- chaos.sh, as run_on_vm runs it ---

stop="systemctl stop flaminio-chaos-unslow.timer flaminio-chaos-unslow.service;"
stop+="systemctl reset-failed flaminio-chaos-unslow.timer flaminio-chaos-unslow.service;"
del="tc qdisc del dev wg0 root handle 49:;" add="tc qdisc add dev wg0 root handle 49: netem delay 100ms;" show="tc qdisc show dev wg0;"
# slow WANT-RC CALLS ARGS...: `chaos.sh slow ARGS` exits with that and calls just that, in that order.
slow() {
    local want=$1 calls=$2 got=""
    shift 2
    what="chaos.sh slow $*"
    rc=0
    env "CASE=$s" "BIN=$t/bin" "WORLD=$t/world.sh" "LOCAL_STATE_DIR=$s/lab" bash -c 'source "$1/scripts/lib.sh"; guest_here fl-b "$1/scripts/guest/chaos.sh" slow "${@:2}"' _ "$t/repo" "$@" \
        >"$s/out" 2>"$s/err" </dev/null || rc=$?
    exits "$want"
    [[ ! -e $s/fl-b/guest-calls ]] || got=$(tr '\n' ';' <"$s/fl-b/guest-calls")
    [[ $got == "$calls" ]] || fail "it called: $got"
}
link() { [[ $(<"$s/fl-b/qdisc") == "qdisc $1 "* ]] || fail "wg0 has: $(<"$s/fl-b/qdisc")"; }
part_chaos() {
    local word arm='systemd-run --quiet --unit=flaminio-chaos-unslow --on-active=N --timer-property=AccuracySec=1s bash -c tc qdisc del dev wg0 root handle 49: 2>/dev/null || true;'
    for word in "" 0 00000 123456 -5 5s 1.5 "5 5" "5;id" 0x10 $'5\n5'; do
        fresh link.fl-b="qdisc netem 49: root" fl-b.timer=x
        slow 2 "" on 100ms "$word"
        said "SECONDS must be 1 to 99999"
        link netem
    done
    for word in 50 1 99999 00050; do
        fresh fl-b.timer=x fl-b.unit-failed link.fl-b="qdisc netem 49: root"
        slow 0 "$stop$del${arm/N/$((10#$word))}$add" on 100ms "$word"
        link netem
        [[ -s $s/fl-b/timer ]] || fail "no timer"
    done
    # A fault without its timer: none, and no earlier one either.
    fresh fl-b.no-timer link.fl-b="qdisc netem 49: root"
    slow 1 "$stop$del${arm/N/50}" on 100ms 50
    said "no fault"
    link noqueue
    # As make chaos calls it, after a killed run.
    fresh fl-b.timer=x
    slow 0 "$stop$del$add" on 100ms
    link netem
    [[ ! -e $s/fl-b/timer ]] || fail "an earlier timer would end the fault"
    fresh fl-b.timer=x link.fl-b="qdisc netem 49: root"
    slow 0 "$del$show$stop" off
    link noqueue
    [[ ! -e $s/fl-b/timer ]] || fail "the timer is left"
    fresh
    slow 0 "$del$show$stop" off
    fresh link.fl-b="qdisc netem 49: root"
    slow 0 "$del$show$stop"
    link noqueue
    # A fault that is not shown to be over keeps its timer.
    for word in stuck no-show qdisc=; do
        fresh fl-b.timer=x link.fl-b="qdisc netem 49: root" "fl-b.$word"
        [[ $word != qdisc= ]] || touch "$s/fl-b/stuck"
        slow 1 "$del$show" off
        said "the fault is not shown to be over"
        [[ -e $s/fl-b/timer ]] || fail "($word) it stopped the timer"
    done
    fresh fl-b.timer=x link.fl-b="qdisc netem 49: root" fl-b.dies
    slow 137 "$del" off
    link noqueue
    [[ -e $s/fl-b/timer ]] || fail "it stopped the timer first"
    # The timer ends the fault by itself.
    fresh old
    slow 0 "$stop$del${arm/N/50}$add" on 100ms 50
    world 49
    link netem
    world 2
    link noqueue
}

# --- The load, as run_detached runs it ---

fill="--filename=/dev/ublkb3 --ioengine=io_uring --direct=1 --output-format=json --output=/tmp/V.json --name=fill --rw=write --bs=1m --iodepth=8"
load="--filename=/dev/ublkb3 --ioengine=io_uring --direct=1 --output-format=json --output=/tmp/V.json --time_based --runtime=150 --randrepeat=0 --bs=16k --iodepth=4"
load+=" --write_lat_log=/tmp/V --log_avg_msec=1000 --log_unix_epoch=1 --name=reads --rw=randread --name=writes --rw=randwrite"
# no_load MESSAGE LOG ARGS...: it refuses, and no fio runs.
no_load() {
    what="gray-failure.sh ${*:3} with LOG='$2'"
    fresh
    rc=0
    env "CASE=$s" "BIN=$t/bin" "WORLD=$t/world.sh" "LOCAL_STATE_DIR=$s/lab" bash -c 'cd "$CASE" || exit 9; source "$1/scripts/lib.sh"; ENV_VARS=$(guest_env DEV=/dev/ublkb3 "LOG=$2")
        guest_here fl-c "$1/scripts/guest/gray-failure.sh" "${@:3}"' _ "$t/repo" "${@:2}" >"$s/out" 2>"$s/err" </dev/null || rc=$?
    exits 1
    said "$1"
    [[ ! -e $s/fio-calls ]] || fail "fio ran: $(<"$s/fio-calls")"
}
part_load() {
    local word
    for word in "" V /etc/V /tmp/ /tmp/a/../b "/tmp/a b" "/tmp/a;id"; do no_load "LOG must be a name in /tmp" "$word" fill; done
    for word in "" 0 05 5s 10000 "5 5"; do no_load "SECONDS must be 1 to 9999" /tmp/V load "$word"; done
    no_load "usage: gray-failure.sh" /tmp/V x
}

# --- The check ---

# refused WHAT MESSAGE KNOB... [-- VAR=VALUE...]: with nothing changed.
refused() {
    local knobs=() message=$2
    what="refusal: $1"
    shift 2
    while (($# > 0)) && [[ $1 != -- ]]; do knobs+=("$1"); shift; done
    fresh ${knobs[@]+"${knobs[@]}"}
    run "${@:2}"
    exits 1
    said "$message"
    untouched
    ! compgen -G "$s/fl-?/guest-calls" >/dev/null || fail "refused, but after a call in a VM"
    [[ ! -e $s/lab/gray-failure ]] || fail "refused, but made its log's directory"
}
part_usage() {
    local word
    # shellcheck disable=SC2016 # as it is
    for word in MODE= MODE=both CONFIRM= CONFIRM=no TARGET= TARGET=all "TARGET=c;id" 'TARGET=$(id)' TARGET=fl-w TARGET=rhythm REPLICAS= REPLICAS=a "REPLICAS=a b c" "REPLICAS=a a" "REPLICAS=a fl-a" \
        "REPLICAS=a c" "REPLICAS=c b" "REPLICAS=a -b" "REPLICAS=a w" $'REPLICAS=a b\nc' TARGET=a; do
        refused "$word" "usage: make gray-failure-check" -- "$word"
    done
    what="an argument"
    LOCAL_STATE_DIR=$t/usage.d TARGET=c REPLICAS="a b" MODE=after CONFIRM=yes CASE=$s WORLD=$t/world.sh bash "$t/repo/scripts/checks/gray-failure.sh" x >"$t/usage" 2>&1 && fail "it took one"
    grep -qF "usage: make gray-failure-check" "$t/usage" || fail "it said: $(<"$t/usage")"
    # What the Makefile hands on.
    what="make"
    mkdir -p "$t/make/scripts/checks"
    # shellcheck disable=SC2016 # for the script
    printf '#!/usr/bin/env bash\necho "$* TARGET=$TARGET REPLICAS=$REPLICAS MODE=$MODE CONFIRM=$CONFIRM"\n' >"$t/make/scripts/checks/gray-failure.sh"
    chmod +x "$t/make/scripts/checks/gray-failure.sh"
    make -s --no-print-directory -C "$t/make" -f "$scripts/../Makefile" gray-failure-check TARGET=c REPLICAS="a b" MODE=after CONFIRM=yes >"$t/made" 2>&1
    [[ $(<"$t/made") == " TARGET=c REPLICAS=a b MODE=after CONFIRM=yes" ]] || fail "it ran: $(<"$t/made")"
}
part_refusals() {
    local old=gray-1766620800-0123abcd vm
    refused "a clock that is not admitted" "fl-b: its clock is not admitted, so it cannot run the data plane (#83" \
        "clock.fl-b=error: clock profile refused; qualified physical host required"
    refused "no build" "fl-c: its clock cannot be checked: flaminio-io not built" "clock.fl-c=flaminio-io not built"
    refused "a VM that cannot be reached" "fl-b cannot be reached" lost.fl-b
    what="refusal: no fl-c"
    fresh
    rm "${s:?}/lab/fl-c/created"
    run
    exits 1
    said "no fl-c: make data-node-up"
    untouched
    refused "a store identity that is not active" "the store identity mode is not ACTIVE (LEGACY)" mode=LEGACY
    refused "a volume of an earlier run" "an earlier run left the volume $old" "volumes={\"ids\":[\"vol1\",\"$old\"]}"
    said "VOL=$old make vol-delete"
    refused "a tombstone of an earlier run" "an earlier run left the volume $old" "tombstones={\"tombstones\":[{\"volume\":\"$old\"}]}"
    refused "volumes that cannot be listed" "cannot list the volumes" volumes=null
    refused "another qdisc" "fl-a: wg0 has a qdisc already" "link.fl-a=qdisc fq_codel 0: root"
    refused "no answer about the qdisc" "fl-a: wg0 has a qdisc already: no answer" "link.fl-a="
    refused "a data plane that does not run" "fl-a does not list its volumes: not running" "lists.fl-a=not running"
    refused "nodes that cannot be read" "fl-c must be active and alive" "nodes={}"
    # A physical node: what is attached there may have replicas here.
    what="refusal: a volume on a physical node"
    fresh "lists.rhythm=ok limit 8 vol1 running"
    mkdir -p "$s/lab/phys/rhythm"
    touch "$s/lab/phys/rhythm/member"
    run
    exits 1
    said "rhythm must have nothing attached"
    untouched
}
part_refusals2() {
    local vm word
    for vm in fl-a fl-b fl-c; do
        refused "something attached on $vm" "$vm must have nothing attached: ok limit 8 vol1 running" "lists.$vm=ok limit 8 vol1 running"
        refused "a qdisc on $vm" "$vm: wg0 has a qdisc already: qdisc netem 8001: root" "link.$vm=qdisc netem 8001: root"
        said "scripts/lab.sh exec $vm sudo tc qdisc del dev wg0 root"
        for word in '.state = "NODE_STATE_FAILED"' '.alive = false' '.draining = true'; do
            what="refusal: $vm with $word"
            fresh
            jq --arg n "$vm" "(.nodes[] | select(.id == \$n)) |= ($word)" "$s/nodes" >"$s/nodes.new" && mv "$s/nodes.new" "$s/nodes"
            run
            exits 1
            said "$vm must be active and alive, and not draining"
            untouched
        done
    done
}

# check WHAT KNOB... [-- VAR=VALUE...]
check() {
    local knobs=()
    what="the check: $1"
    shift
    while (($# > 0)) && [[ $1 != -- ]]; do knobs+=("$1"); shift; done
    fresh ${knobs[@]+"${knobs[@]}"}
    run "${@:2}"
    [[ ! -e $s/fail && ! -e $s/no-answer && ! -e $s/int && ! -e $s/int-again && ! -e $s/int-load ]] || fail "a call that was to come never came"
}
# broken WHAT MESSAGE KNOB... [-- VAR=VALUE...]: it fails, and leaves nothing.
broken() {
    check "$1" "${@:3}"
    exits 1
    said "$2"
    said "restored: no fault, no load, and no volume of this run is left"
    unsaid "OK:"
    restored
}
part_passes() {
    local got want i
    check "it passes"
    exits 0
    said "OK: with the link of fl-a slow, the reads went to fl-b, and came back once"
    said "the reads were on fl-b 6 s after the start of the fault, and on fl-a 7 s after its end"
    said "healthy: read 0.90 ms (worst second 0.90); write 1.50 ms (worst second 1.50); fl-a sent 47.7 MiB/s, fl-b sent 0.2 MiB/s"
    said "fault, the rest: read 0.90 ms (worst second 0.90); write 101.00 ms (worst second 101.00); fl-a sent 0.2 MiB/s, fl-b sent 47.7 MiB/s"
    restored
    want="metactl create V 4G 2 1 256M fl-a;metactl attach V fl-c;attach fl-c;"
    for ((i = 1; i < 16; i += 2)); do want+="metactl move V $i fl-c fl-b;"; done
    want+="fl-c gray-failure.sh fill DEV=/dev/ublkb3 LOG=/tmp/V ;detach fl-c;metactl unhold V fl-c;metactl attach V fl-c;attach fl-c;logs fl-c;fl-c gray-failure.sh load 150 DEV=/dev/ublkb3 LOG=/tmp/V ;logs fl-c;"
    want+="fl-a chaos.sh slow on 100ms 50;fl-a chaos.sh slow off;fl-c cat /tmp/V_lat.1.log;fl-c cat /tmp/V_lat.2.log;logs fl-c;"
    want+="fl-a chaos.sh slow off;detach fl-c;metactl delete V;"
    got=$(sed "s/$(<"$s/volume")/V/g" "$s/calls" | tr '\n' ';')
    [[ $got == "$want" ]] || fail "it did: $got"
    got=$(sed "s/$(<"$s/volume")/V/g; s|$s/fl-c||g" "$s/fio-calls")
    [[ $got == "$fill"$'\n'"$load" ]] || fail "fio ran with: $got"
    # The other way round, by names, with the reads on the second, at the limit.
    check "with other nodes named" serving=fl-b move=12 back=12 "during=9 cat other-volume >>fl-c/log" \
        "other-volume=flaminio-node: vol1: latency of fl-a at epoch 7: not slow: samples 9, behind 9, late 9 us, median (estimate) 9 us, others 9 us
flaminio-node: vol1: session to fl-a failed: timeout" -- "REPLICAS=fl-a fl-b" TARGET=fl-c
    exits 0
    said "OK: with the link of fl-b slow, the reads went to fl-a"
    restored
    check "before the change" old -- MODE=before
    exits 0
    said "OK: MODE=before measured the load with the link of fl-a slow; no ISR changed"
    said "fault, the rest: read 101.00 ms (worst second 101.00); write 101.00 ms"
    restored
}
part_verdict_reads() {
    broken "reads that do not move" "the reads did not move to fl-b within 11 s" move=never
    broken "reads that move late" "the reads did not move to fl-b within 11 s" move=13
    broken "reads that move back during the fault" "the reads did not move to fl-b within 11 s of the start of the fault, or did not stay there" "during=16 echo fl-a >serving-now"
    broken "reads that do not return" "the reads did not return to fl-a within 11 s" back=never
    broken "reads that return late" "the reads did not return to fl-a within 11 s" back=13
}
part_verdict_reads2() {
    broken "reads that leave again after the fault" "the reads did not return to fl-a within 11 s of the end of the fault, or did not stay there" "after=16 echo fl-b >serving-now"
    broken "the build from before, taken for the new one" "the reads did not move" old
    broken "readings with a gap" "the readings of the bytes that fl-b sent have a gap" "mute=fl-b 9 16"
    broken "a node whose count starts again" "the count of the bytes that fl-b sent went back" "during=12 echo 0 >fl-b/sent"
}
part_thresholds() {
    broken "reads from both nodes, 2 to 1" "cannot tell which node serves the reads" "sends=50000000 25000000"
    uncalled "chaos.sh slow on"
    broken "too little sent, 9 to 1" "cannot tell which node serves the reads" "sends=900000 100000"
    uncalled "chaos.sh slow on"
    broken "a load whose log ends before the last phase" "the reads ended before the last phase did" reads-until=15
}
part_between() {
    broken "a Ctrl-C between the load's start and its process id" "restoring after a failure" int-load
    called "^fl-c stop-load"
    # The real one would ask for the end of a stopped load for ever.
    [[ ! -e $s/load-returned ]] || fail "it did not end its own wait for the load"
    broken "a fault that comes late" "fl-a was not slowed" "fail=chaos.sh slow on" late-fault
    # The link is clear, but the timer is left.
    broken "an end of the fault that is cut off" "restoring after a failure" "during=10 touch fl-a/dies; kill -INT \$\$"
    [[ $(grep -c "^fl-a chaos.sh slow off" "$s/calls") == 2 ]] || fail "it did not end the timer"
}
part_verdict_log() {
    broken "a third judgement" "has 3: " "after=15 judge fl-a 'slow for at least 2 windows'"
    broken "a judgement of another node" "has 3: " "during=15 judge fl-b 'slow for at least 1 windows'"
    broken "both of another node" "two judgements, fl-a slow and then not slow, and has 2" silent "during=9 judge fl-b 'slow for at least 1 windows'; judge fl-b 'not slow'"
    broken "a judgement that lapses" "two judgements, fl-a slow and then not slow, and has 2" silent "during=9 judge fl-a 'slow for at least 1 windows'; judge fl-a 'not slow (unjudged_lapse)'"
    broken "judgements the wrong way round" "two judgements, fl-a slow and then not slow, and has 2" silent "during=9 judge fl-a 'not slow'; judge fl-a 'slow for at least 1 windows'"
    broken "a judgement at another epoch" "two judgements, fl-a slow and then not slow, and has 2" silent "during=9 judge fl-a 'slow for at least 1 windows'; judge fl-a 'not slow' 8"
}
part_verdict_log2() {
    broken "a line of another form" "two judgements, fl-a slow and then not slow, and has 2" silent "during=9 judge fl-a 'slow for at least 1 windows'; judge fl-a 'fine'"
    broken "one judgement" "has 1: " silent "during=9 judge fl-a 'slow for at least 1 windows'"
    broken "no judgement" "has 0: none" silent
    broken "a judgement before the fault" "a node was judged before the fault: flaminio-node: gray-" "healthy=9 judge fl-b 'slow for at least 1 windows'"
    uncalled "chaos.sh slow on"
    broken "a session that failed" "1 sessions of the volume failed" "during=9 echo \"flaminio-node: \$(<volume): session to fl-a failed: timeout\" >>fl-c/log"
    broken "a session that was lost" "1 sessions of the volume failed" "after=9 echo \"flaminio-node: \$(<volume): session to fl-b lost: reset\" >>fl-c/log"
}
part_verdict_volume() {
    local mode
    for mode in before after; do
        broken "an ISR that changed and is full again (MODE=$mode)" " changed: " "during=9 echo 3 >version" -- "MODE=$mode"
    done
    broken "an ISR that shrank" " changed: " "after=9 touch half"
    broken "an epoch that changed" " changed: " "during=9 echo 8 >epoch"
    broken "writes that do not wait for the slow node" "a write did not wait for fl-a: with 100 ms on its link, a second of writes took 3.00 ms" write-ms=3 -- MODE=before
    broken "no read during the fault" "no read completed in a whole second of: fault, the rest" no-read -- MODE=before
}
part_verdict_io() {
    broken "an I/O error during the fault" "ended early (an I/O error?)" bad-io=25
    broken "an I/O error (MODE=before)" "ended early (an I/O error?)" old bad-io=45 -- MODE=before
    broken "an I/O error after the last phase" "failed (exit 1)" bad-io=70
    grep -q "an I/O error (fio's exit 1)" "$s"/lab/gray-failure/*/load.log || fail "the load's log does not say so"
    broken "an I/O error that fio's exit does not show" "failed (exit 1)" quiet-error
    grep -q "j: error 5" "$s"/lab/gray-failure/*/load.log || fail "the load's log does not say so"
    broken "a load that ends before the last phase" "ended early" short-load=50
    broken "a first write that fails" "writing gray-" bad-fill
    uncalled "gray-failure.sh load"
}
part_failures() {
    broken "a volume that is not created" "creating gray-" "fail=^metactl create"
    uncalled "metactl (attach|move)|chaos"
    broken "a creation whose answer is lost" "creating gray-" "no-answer=^metactl create"
    called "^metactl delete"
    broken "an attach that fails" "restoring after a failure" "fail=^attach"
    broken "a move that fails" "moving chunk 3 of gray-" "fail=^metactl move [^ ]* 3 "
    broken "a move that is refused" "was refused: no room" no-move
    broken "an ISR that does not fill" "timed out after 300s waiting for gray-" half
    uncalled "gray-failure.sh fill"
    broken "a load that does not start" "ended early" "fail=gray-failure.sh load"
}
part_failures2() {
    broken "a fault that cannot be made" "fl-a was not slowed" "fail=chaos.sh slow on"
    broken "a fault whose answer is lost" "fl-a was not slowed" "no-answer=chaos.sh slow on"
    broken "a fault whose timer cannot be armed" "fl-a was not slowed" fl-a.no-timer
    said "no fault"
    broken "a fault that does not end at first" "the fault on fl-a did not end" "fail=chaos.sh slow off"
    broken "latencies that cannot be read" "cannot read the load's latency" "fail=cat /tmp/.*_lat.2"
    broken "a log that cannot be read" "cannot read fl-c's log" "fail=^logs"
    broken "a deletion that fails once" "the checks passed, but not all is as before" "fail=^metactl delete"
}
once() { [[ $(grep -c "restoring after a failure" "$s"/lab/gray-failure/*/restore.log) == 1 ]] || fail "the restore began more than once"; }
ctrl_c() {
    broken "a Ctrl-C in '$1'" "restoring after a failure" "int=^$1"
    once
}
part_ctrl_c() {
    local step
    for step in "metactl create" "metactl move .* 5 " "fl-c gray-failure.sh load" "fl-a chaos.sh slow on" "fl-a chaos.sh slow off" "metactl delete"; do ctrl_c "$step"; done
}
part_ctrl_c2() {
    broken "a Ctrl-C during the fault" "restoring after a failure" "during=10 kill -INT \$\$"
    called "^fl-a chaos.sh slow off"
    broken "a second Ctrl-C, in the restore" "restoring after a failure" "int=^fl-a chaos.sh slow on" "int-again=^fl-a chaos.sh slow off"
    broken "a Ctrl-C in the restore after a failure" "fl-a was not slowed" "fail=chaos.sh slow on" "int-again=^fl-a chaos.sh slow off"
    once
    broken "a Ctrl-C, and a deletion that fails once" "restoring after a failure" "during=10 kill -INT \$\$" "fail=^metactl delete"
    what="the check: its output is lost"
    fresh
    mkfifo "$s/pipe"
    head -1 "$s/pipe" >/dev/null &
    env ${unpipe[@]+"${unpipe[@]}"} "CASE=$s" "BIN=$t/bin" "WORLD=$t/world.sh" "LOCAL_STATE_DIR=$s/lab" TARGET=c REPLICAS="a b" MODE=after CONFIRM=yes \
        timeout 100 bash "$t/repo/scripts/checks/gray-failure.sh" >"$s/pipe" 2>&1 </dev/null
    cat "$s"/lab/gray-failure/*/restore.log >"$s/err"
    said "restored: no fault, no load, and no volume of this run is left"
    restored
}
part_killed() {
    local v
    # Nothing runs any more that would end the fault, but the timer on the node.
    check "killed during the fault" "during=10 kill -KILL \$\$"
    exits 137
    uncalled "chaos.sh slow off"
    # Its $$ would be this test.
    rm "${s:?}/during"
    world 30
    [[ $(<"$s/fl-a/qdisc") == *netem* ]] || fail "the fault was over too soon"
    world 11
    [[ $(<"$s/fl-a/qdisc") == "qdisc noqueue "* ]] || fail "fl-a is still slow after the margin"
    # The next run says what is left.
    v=$(<"$s/volume")
    echo "{\"ids\":[\"$v\"]}" >"$s/volumes"
    : >"$s/calls"
    rm -f "${s:?}/fio"
    run
    exits 1
    said "an earlier run left the volume $v"
    untouched
}
part_left() {
    local v
    # What cannot be undone is named, and the rest is still done.
    check "a node that is gone, with the fault on it" "during=10 touch lost.fl-a; kill -INT \$\$"
    exits 1
    said "not undone: wg0 of fl-a may still be slow. A timer there tries to end it 50 s after it began"
    said "scripts/lab.sh exec fl-a sudo tc qdisc del dev wg0 root"
    v=$(<"$s/volume")
    said "not undone: delete $v, with its copies on every node: VOL=$v make vol-delete"
    unsaid "restored:"
    [[ ! -e $s/fio ]] || fail "the load still runs"
    check "a fault that never ends" "during=10 touch fl-a/stuck; kill -INT \$\$"
    exits 1
    said "not undone: wg0 of fl-a may still be slow"
    # The first slow off left it.
    grep -q "^the timer fires" "$s/fl-a/guest-calls" || fail "it stopped the timer of a fault that goes on"
    unsaid "not undone: delete"
    unsaid "restored:"
    [[ ! -e $s/chunks ]] || fail "the volume is still there"
    check "a load that cannot be stopped" busy "during=10 kill -INT \$\$"
    exits 1
    v=$(<"$s/volume")
    said "not undone: stop the run's load on fl-c: scripts/lab.sh exec fl-c sudo pkill -x fio"
    said "not undone: only once the run's load has ended, delete $v: VOL=$v make vol-delete"
    uncalled "metactl delete"
    [[ -e $s/fl-c/attached ]] || fail "it detached the volume under the load"
    [[ $(<"$s/fl-a/qdisc") == "qdisc noqueue "* ]] || fail "the fault goes on"
    rm -f "${s:?}/fio"
    check "a volume that cannot be deleted" "fail-all=^metactl delete"
    exits 1
    v=$(<"$s/volume")
    said "the checks passed, but not all is as before"
    said "not undone: delete $v"
    unsaid "OK:"
}

# At the same time, each with cases of its own. PARTS: only these.
pids=()
for part in ${PARTS:-chaos load thresholds between usage refusals refusals2 passes verdict_reads verdict_reads2 verdict_log verdict_log2 verdict_volume verdict_io failures failures2 ctrl_c ctrl_c2 killed left}; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "gray-failure-test: ok"
