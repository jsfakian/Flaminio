#!/usr/bin/env bash
# Checks the ledger, the faults and the healing of a chaos run offline (docs/issues/49, S11 to S13, S15):
# scripts/checks/chaos-heal.sh, sourced as the run does and by itself as `make chaos-heal`. It runs whole, from a copy
# whose connection to the VMs is a fake: files hold what each VM would be in. Time is a fake too. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "chaos-heal-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in python3 jq pgrep; do
    command -v "$tool" >/dev/null || {
        echo "chaos-heal-test: needs $tool"
        exit 1
    }
done
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "${t:?}"' EXIT
unset RUN_DIR SEED VOL ENV_VARS LOCAL_STATE_DIR MAKEFLAGS MAKELEVEL MFLAGS
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0 n=0 part="" what="" s="" d="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}
h=0123456789abcdef
nonce=$h$h$h$h
history=flaminio-history-$h fio=flaminio-fio-$h

# --- The fakes ---

mkdir -p "$t/repo" "$t/bin"
cp -R "$scripts" "$t/repo/"
# What would leave this machine or change it: never called.
for tool in ssh scp sudo systemctl systemd-run tc iptables ping virsh; do
    printf '#!/usr/bin/env bash\necho "%s $*" >>"%s/real"\nexit 99\n' "$tool" "$t" >"$t/bin/$tool"
    chmod +x "$t/bin/$tool"
done

# In a VM, for node.sh up, which runs whole: its unit's state is in STATE. Knob crashes: the node ends at once.
mkdir -p "$t/vm" "$t/home/flaminio/dataplane/target/release"
stub() {
    printf '#!/usr/bin/env bash\n%s\n' "$2" >"$t/vm/$1"
    chmod +x "$t/vm/$1"
}
stub sudo 'exec "$@"'
stub modprobe :
stub findmnt 'exit 1'
stub flaminio-io :
mv "$t/vm/flaminio-io" "$t/home/flaminio/dataplane/target/release/"
stub journalctl 'if [[ $(<"$STATE") == active ]]; then echo serving replicas; else echo JOURNAL-LINE; fi'
stub systemctl 'case "$*" in
    "is-active --quiet flaminio-node") [[ $(<"$STATE") == active ]] ;;
    "stop flaminio-node") echo inactive >"$STATE" ;;
    "reset-failed flaminio-node") [[ $(<"$STATE") == failed ]] && echo inactive >"$STATE" ;;
    *) exit 1 ;;
esac'
# As the real one: a unit that has failed is still loaded.
stub systemd-run '[[ $(<"$STATE") == inactive ]] || { echo "Unit flaminio-node.service was already loaded" >&2; exit 1; }
if [[ -e $CASE/crashes ]]; then echo failed; else echo active; fi >"$STATE"'

# The VMs. Files of the case: node.VM (its unit's state), cut.VM (cut off), qdisc.VM, etcd and meta (fl-w's units), unit.NAME.
# Knobs, each "PATTERN" of calls, or "PATTERN|TEXT":
#   lost       not done, and ssh fails      late      done, but ssh fails       fail     exits 1, not done
#   hollow     exits 0, but nothing is done or said (a full disk in the VM)     say      the same, and it says TEXT
#   once       a knob's name: that one goes after its first call
#   signal     the signals TEXT come during the first such call     unread    the terminal is closed then: its reader ends
#   hang       it never ends, nor by a Ctrl-C  flood    it prints without end, and does not mind that nobody reads it
# And: crash (this machine goes as it writes to the ledger), full (no file of this machine grows past 1 KiB by python3), no-sync (its fsync fails), sick (fl-w's member needs so
# many more `sleep`s).
printf 'VM_BIN=%q VM_HOME=%q\n' "$t/vm" "$t/home" >>"$t/repo/scripts/lib.sh"
cat >>"$t/repo/scripts/lib.sh" <<'FAKES'
# The first to source this is the script under test; `node up` is another.
[[ -e $CASE/pid ]] || echo $$ >"$CASE/pid"
matches() {
    local pattern
    [[ -e $CASE/$1 ]] || return 1
    pattern=$(<"$CASE/$1") text=""
    [[ $pattern != *"|"* ]] || text=${pattern#*|}
    [[ $2 =~ ${pattern%%|*} ]] || return 1
    [[ ! -e $CASE/once || $(<"$CASE/once") != "$1" ]] || rm "${CASE:?}/$1"
}
call() { # WORDS: the whole call
    local rc=0 text="" sig
    echo "$1" >>"$CASE/calls"
    cat "$CASE"/lab/chaos/run-*/heal-ledger 2>/dev/null | tail -n 1 >"$CASE/last-line"
    if matches unread "$1"; then
        kill -KILL "$(<"$CASE/reader")"
        rm "${CASE:?}/unread"
    fi
    if matches signal "$1"; then
        rm "${CASE:?}/signal"
        for sig in $text; do kill "-$sig" "$(<"$CASE/pid")"; done
    fi
    if matches hang "$1"; then bash -c 'trap "" INT; echo $$ >>"$CASE/hung"; exec sleep 98765'; return 0; fi
    if matches flood "$1"; then echo "$BASHPID" >>"$CASE/hung"; while :; do echo active; done 2>/dev/null; fi
    if matches lost "$1"; then return 255; fi
    if matches fail "$1"; then echo $'no\e[31m' >&2; return 1; fi
    if matches hollow "$1"; then return 0; fi
    if matches say "$1"; then printf '%b\n' "$text"; return 0; fi
    effect "$1" || rc=$?
    if matches late "$1"; then return 255; fi
    return "$rc"
}
effect() {
    local vm=${1%% *} c=${1#* } unit
    case $c in
        "node.sh down") echo inactive >"$CASE/node.$vm" ;;
        "node.sh up")
            printf '%s\n' "$ENV_VARS" >>"$CASE/env"
            cat "$SCRIPTS/guest/common.sh" "$SCRIPTS/guest/node.sh" >"$CASE/node-script.$vm"
            eval "env $ENV_VARS DEVICE=/dev/x HOME=\$VM_HOME PATH=\$VM_BIN:\$PATH STATE=\$CASE/node.$vm FLAMINIO_SCRIPT_TEST=1 RECORDS_DIR=\$CASE/none \
                bash \$CASE/node-script.$vm up" ;;
        "node.sh list") [[ $(<"$CASE/node.$vm") == active ]] && echo "ok limit 8 vol1 target" ;;
        "partition.sh on") touch "$CASE/cut.$vm" ;;
        "partition.sh off") rm -f "${CASE:?}/cut.$vm" ;;
        "partition.sh status") if [[ -e $CASE/cut.$vm ]]; then echo partitioned; else echo connected; fi ;;
        "chaos.sh slow on 100ms 80") echo "qdisc netem 49: root refcnt 2 limit 1000 delay 100ms" >"$CASE/qdisc.$vm" ;;
        "chaos.sh slow off") echo "qdisc noqueue 0: root refcnt 2" >"$CASE/qdisc.$vm" ;;
        "chaos.sh kill-node chaos-0123456789abcdef/3") echo failed >"$CASE/node.$vm" ;;
        "history.sh unit-state "*) cat "$CASE/unit.${c##* }" 2>/dev/null || echo inactive ;;
        "history.sh unit-kill "*) unit=$CASE/unit.${c##* }; [[ -e $unit ]] || return 1; echo inactive >"$unit" ;;
        "systemctl is-active flaminio-node || true") cat "$CASE/node.$vm" ;;
        "systemctl is-active flaminio-etcd flaminio-meta || true") [[ $vm == fl-w ]] && cat "$CASE/etcd" "$CASE/meta" ;;
        "sudo systemctl stop flaminio-meta && sudo systemctl stop flaminio-etcd") [[ $vm == fl-w ]] && echo inactive | tee "$CASE/etcd" >"$CASE/meta" ;;
        "sudo systemctl start flaminio-etcd && sudo systemctl start flaminio-meta") [[ $vm == fl-w ]] && echo active | tee "$CASE/etcd" >"$CASE/meta" ;;
        "tc qdisc show dev wg0") cat "$CASE/qdisc.$vm" ;;
        "ping -n -c 3 -W 2 10.77.0."[12]" >/dev/null 2>&1; echo ping=\$?")
            [[ $c == *"10.77.0.1 "* && $vm == fl-b || $c == *"10.77.0.2 "* && $vm == fl-a ]] || return 9
            if [[ -e $CASE/cut.fl-a || -e $CASE/cut.fl-b ]]; then echo ping=1; else echo ping=0; fi ;;
        "sudo etcdctl "*"/identity-mode -w json") printf '{"kvs":[{"value":"%s","mod_revision":4}]}' "$(printf '{"mode":"ACTIVE"}' | base64)" ;;
        "sudo etcdctl "*"--endpoints=https://10.77.0.3:2379 --command-timeout=5s endpoint health >/dev/null 2>&1 && echo healthy")
            [[ $vm == fl-w && $(<"$CASE/etcd") == active && ! -e $CASE/sick ]] && echo healthy ;;
        "sudo /usr/local/bin/flaminio-meta --server 10.77.0.3:"*"/admin.crt "*" nodes ")
            [[ $vm == fl-a && $(<"$CASE/meta") == active ]] && printf '{\n  "nodes":  [\n    {"id": "fl-a"}\n  ]\n}\n' ;;
        *) echo "no fake for $c" >>"$CASE/unknown"; return 9 ;;
    esac
}
# As ssh, it takes what its caller's input has.
vssh() { cat >/dev/null; call "$1 ${*:2}"; }
run_on_vm() {
    # The real one is given no input either.
    [[ ! -t 0 ]] || echo "a terminal is its input" >>"$CASE/unknown"
    call "$1 ${2##*/}${3:+ ${*:3}}"
}
sleep() {
    echo "$1" >>"$CASE/slept"
    SECONDS=$((SECONDS + $1))
    [[ ! -e $CASE/sick ]] || (($(wc -l <"$CASE/slept") < $(<"$CASE/sick"))) || rm "${CASE:?}/sick"
}
# The time limit of a call: a short one if something hangs, but for LONG.
read() {
    if [[ $* == *" -t "* ]]; then
        echo "$3 $(tail -n 1 "$CASE/calls")" >>"$CASE/limits"
        [[ ! -e $CASE/hang || -n ${LONG:-} ]] || set -- "$1" "$2" 0.7 "${@:4}"
    fi
    builtin read "$@"
}
python3() {
    if [[ -e $CASE/no-sync ]]; then
        set -- "${@//os.fsync(fd)/os.fsync(999)}"
    fi
    if [[ -e $CASE/crash ]]; then set -- "${@//os.write(fd, line)/os._exit(9)}"; fi
    if [[ -e $CASE/full ]]; then (ulimit -f 1; command python3 "$@"); else command python3 "$@"; fi
}
FAKES

# fresh [KNOB[=TEXT]...]: a new case, with a run whose ledger has only its first line.
fresh() {
    local vm knob
    n=$((n + 1)) s=$t/$part$n
    d=$s/lab/chaos/run-$h
    mkdir -p "$d"
    for vm in fl-a fl-b; do
        echo active >"$s/node.$vm"
        echo "qdisc noqueue 0: root refcnt 2" >"$s/qdisc.$vm"
    done
    echo active | tee "$s/etcd" >"$s/meta"
    : >"$s/calls"
    (umask 077; echo "flaminio-heal-ledger 1 $nonce" >"$d/heal-ledger")
    for knob; do if [[ $knob == *=* ]]; then printf '%s\n' "${knob#*=}"; fi >"$s/${knob%%=*}"; done
}
has() { printf '%s\n' "$@" >>"$d/heal-ledger"; } # LINE...: in the ledger
extra=() # of the caller's environment
world() { env ${extra[@]+"${extra[@]}"} ${unpipe[@]+"${unpipe[@]}"} "PATH=$t/bin:$PATH" "CASE=$s" "LOCAL_STATE_DIR=$s/lab" FORMAT=1 AS=io BENCH_HASH=x FLAMINIO_IO=/x timeout 60 "$@"; }
# run COMMANDS: in a shell that has sourced the script, as the run does.
run() {
    rc=0
    # shellcheck disable=SC2016 # the shell's
    world bash -c 'source "$1/scripts/checks/chaos-heal.sh"; ledger_file=$2/heal-ledger; d=$2; eval "$3"' _ "$t/repo" "$d" "$1" >"$s/out" 2>"$s/err" </dev/null || rc=$?
}
# again [DIR]: make chaos-heal.
again() {
    rc=0
    rm -f "${s:?}/pid"
    { world env "RUN_DIR=${1-$d}" bash "$t/repo/scripts/checks/chaos-heal.sh" >"$s/out" 2>"$s/err" </dev/null || rc=$?; } 2>/dev/null
}
exits() { [[ $rc == "$1" ]] || fail "exit $rc, want $1: $(tail -4 "$s/err")"; }
fails() { ((rc != 0)) || fail "it succeeded"; }
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -4 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
untouched() { [[ ! -s $s/calls ]] || fail "it called: $(head -1 "$s/calls")"; }
# ledger_is LINE...: all of it after the first line.
ledger_is() {
    local got want=""
    (($# == 0)) || want=$(printf '%s\n' "$@")
    got=$(tail -n +2 "$d/heal-ledger")
    [[ $got == "$want" ]] || fail "the ledger has: ${got//$'\n'/; }"
}
# No process of a call that was given up is left.
gone() {
    local pid
    [[ -s $s/hung ]] || fail "the case: nothing hung"
    while read -r pid; do
        ! kill -0 "$pid" 2>/dev/null || {
            fail "process $pid is left"
            # Only if it is that one.
            [[ $(ps -o args= -p "$pid") != *"sleep 98765"* && $(ps -o args= -p "$pid") != *"$t/repo/"* ]] || kill -KILL "$pid"
        }
    done <"$s/hung"
}
# Every VM is as before the run.
healthy() {
    local f
    for f in node.fl-a node.fl-b etcd meta; do [[ $(<"$s/$f") == active ]] || fail "$f is $(<"$s/$f")"; done
    for f in "$s"/cut.*; do [[ ! -e $f ]] || fail "${f##*/} is left"; done
    for f in fl-a fl-b; do [[ $(<"$s/qdisc.$f") == "qdisc noqueue "* ]] || fail "$f is slow"; done
    for f in "$s"/unit.*; do [[ ! -e $f || $(<"$f") == inactive ]] || fail "${f##*/} runs"; done
}

# --- The seed ---

part_seed() {
    local seed want
    fresh
    while read -r seed want; do
        what="seed $seed"
        run "seed_set $seed; for i in {1..12}; do next_fault; echo \$fault; done"
        exits 0
        [[ $(sed 's/restart/0/; s/partition/1/; s/witness/2/; s/delay/3/' "$s/out" | tr '\n' ' ') == "$want " ]] || fail "it drew $(tr '\n' ' ' <"$s/out")"
    done <<'SEEDS'
1 1 2 2 1 0 3 3 2 1 2 1 0
49 2 0 1 2 3 1 0 0 2 1 3 1
999999999999999999 3 3 3 2 0 3 3 3 2 0 1 2
SEEDS
    for seed in "" 0 01 -1 1x 1.5 "1 2" 1234567890123456789 'a[$(id)]'; do
        what="seed '$seed'"
        run "seed_set $(printf %q "$seed") || exit 3"
        exits 3
    done
    what="how long each fault lasts"
    # shellcheck disable=SC2016 # the shell's
    run 'echo ${hold[restart]} ${hold[partition]} ${hold[witness]} ${hold[delay]}'
    [[ $(<"$s/out") == "10 15 20 20" ]] || fail "$(<"$s/out")"
}

# --- The ledger ---

part_ledger() {
    local i mode
    what="a new ledger"
    fresh
    rm "${d:?}/heal-ledger"
    run "umask 0; ledger_new \$d $nonce && ledger intend partition fl-b && ledger 'confirmed partition fl-b'"
    exits 0
    [[ $(head -1 "$d/heal-ledger") == "flaminio-heal-ledger 1 $nonce" ]] || fail "its first line"
    ledger_is "intend partition fl-b" "confirmed partition fl-b"
    mode=$(python3 -c 'import os, sys; print(oct(os.stat(sys.argv[1]).st_mode))' "$d/heal-ledger")
    [[ $mode == 0o100600 ]] || fail "its mode is $mode"
    [[ $(ls -A "$d") == heal-ledger ]] || fail "it left $(ls -A "$d")"
    what="a second new ledger"
    run "ledger_new \$d $nonce"
    fails
    ledger_is "intend partition fl-b" "confirmed partition fl-b"
    [[ $(ls -A "$d") == heal-ledger ]] || fail "it left $(ls -A "$d")"
    what="another run's nonce, or none"
    rm "${d:?}/heal-ledger"
    for i in "f${nonce#?}" "$h" "${nonce}0" "'$nonce '" "''"; do
        run "ledger_new \$d $i"
        fails
        [[ -z $(ls -A "$d") ]] || fail "a ledger with $i"
    done
    what="a new ledger that is not on the disk"
    touch "$s/no-sync"
    run "ledger_new \$d $nonce"
    fails
    [[ -z $(ls -A "$d") ]] || fail "it left $(ls -A "$d")"

    what="a line that is not the contract's"
    fresh
    run "for l in 'intend reboot fl-a' 'intend restart fl-w' 'intend witness fl-a' 'begin restart fl-a' 'intend restart fl-a x' 'intend fio fl-a' \
        'intend fio fl-a $history-1' 'intend client fl-a $history-1025' 'intend restart *' \$'intend restart fl-a\nhealed' ''; do ! ledger \"\$l\" || echo \"\$l\"; done
        ! ledger intend restart \$'fl-a\nhealed restart fl-a' || echo two lines"
    # The words of one with a newline in them are never joined to a line.
    [[ ! -s $s/out ]] || fail "it took: $(<"$s/out")"
    ledger_is

    what="a line that is not on the disk"
    fresh
    has "intend delay fl-b"
    touch "$s/no-sync"
    run "ledger intend restart fl-b"
    fails
    ledger_is "intend delay fl-b"
    what="a line that is written in part"
    fresh
    for ((i = 0; i < 40; i++)); do has "intend partition fl-b"; done
    has "confirmed restart fl-b" "healed restart fl-b"
    # 1 KiB ends within the next line.
    (($(wc -c <"$d/heal-ledger") < 1024 && $(wc -c <"$d/heal-ledger") + 22 > 1024)) || fail "the case: $(wc -c <"$d/heal-ledger") bytes"
    cp "$d/heal-ledger" "$s/before"
    touch "$s/full"
    run "ledger intend partition fl-b"
    fails
    cmp -s "$d/heal-ledger" "$s/before" || fail "a part of it stays"
    what="a full ledger"
    fresh
    python3 -c 'print("intend restart fl-b\n" * 8999, end="")' >>"$d/heal-ledger"
    run "ledger intend restart fl-b"
    fails
    run "ledger healed restart fl-b"
    exits 0
    python3 -c 'print("healed restart fl-b\n" * 999, end="")' >>"$d/heal-ledger"
    run "ledger healed restart fl-b"
    fails
    run "ledger_open \$d"
    exits 0
    has "healed restart fl-b"
    run "ledger_open \$d"
    fails

    what="a full ledger, whose last line has no newline"
    fresh
    { python3 -c 'print("healed restart fl-b\n" * 9998, end="")'; printf 'intend restart fl-b'; } >>"$d/heal-ledger"
    run "ledger healed restart fl-b"
    fails
    said "it is full"

    what="what is open"
    fresh
    has "intend partition fl-b" "confirmed partition fl-b" "intend client fl-a $history-1" "intend client fl-a $history-2" \
        "healed partition fl-b" "intend partition fl-b" "intend partition fl-b" "healed client fl-a $history-1" "intend witness fl-w" "healed witness fl-w" \
        "intend fio fl-b $fio-1024" "healed restart fl-a"
    run "ledger_open \$d"
    exits 0
    [[ $(sort "$s/out") == "$(printf '%s\n' "client fl-a $history-2" "fio fl-b $fio-1024" "partition fl-b")" ]] || fail "it says: $(<"$s/out")"
}

# refused WHAT TEXT: the ledger, as TEXT leaves it (printf's), is refused before any call.
refused() {
    what="a ledger with $1"
    fresh
    # shellcheck disable=SC2059 # it is a format
    printf "$2" >>"$d/heal-ledger"
    again
    exits 1
    untouched
    said "$d/heal-ledger: "
    ! grep -q $'\e' "$s/err" || fail "it shows an escape sequence"
    [[ ! -e $d/restore.log ]] || fail "it began"
}
part_refused() {
    local open="intend partition fl-b\n" long
    long=$(printf 'x%.0s' {1..200})
    refused "another kind" "${open}intend reboot fl-b\n"
    refused "another verb" "${open}undo restart fl-b\n"
    refused "another VM" "${open}intend restart fl-c\n"
    refused "a client on the witness" "${open}intend client fl-w $history-1\n"
    refused "a selector for a VM" "${open}intend restart b\n"
    refused "a fault of the witness on a data VM" "${open}intend witness fl-b\n"
    refused "a data VM's fault on the witness" "${open}intend delay fl-w\n"
    refused "a unit where none belongs" "${open}intend kill fl-b $fio-1\n"
    refused "no unit" "${open}intend client fl-b\n"
    refused "a client's unit for fio" "${open}intend fio fl-b $history-1\n"
    refused "another run's unit" "${open}intend client fl-b flaminio-history-f${h#?}-1\n"
    refused "another unit" "${open}intend client fl-b flaminio-node\n"
    refused "a unit's number that is too high" "${open}intend client fl-b $history-1025\n"
    refused "a unit's number 0" "${open}intend client fl-b $history-0\n"
    refused "a unit with more behind it" "${open}intend client fl-b $history-1;id\n"
    refused "two spaces" "${open}intend  restart fl-b\n"
    refused "a space at the end" "${open}intend restart fl-b \n"
    refused "an empty line" "${open}\nintend restart fl-b\n"
    refused "a carriage return" "${open}intend restart fl-b\r\n"
    refused "a zero byte" "${open}intend restart fl-b\\000\nintend restart fl-b\n"
    refused "an escape sequence" "${open}intend restart fl-b\e[2J\n"
    refused "a second first line" "${open}flaminio-heal-ledger 1 $nonce\n"
    refused "a long line" "${open}$long$long\n"
    refused "a cut line in the middle" "${open}intend part\n${open}"
    refused "a last line that is no beginning of one" "${open}intend restart fl-c"
    refused "a long last line" "${open}$long$long"
    refused "a last line of another run" "${open}intend client fl-b flaminio-history-f"
    refused "too many lines" "$(for ((i = 0; i < 10000; i++)); do echo -n "$open"; done)"
}
part_refused2() {
    local first
    for first in "" "flaminio-heal-ledger 2 $nonce\n" "flaminio-heal-ledger 1 f${nonce#?}\n" "flaminio-heal-ledger 1 $h\n" "flaminio-heal-ledger 1 $nonce" "intend restart fl-b\n" "\n"; do
        what="the first line '$first'"
        fresh
        # shellcheck disable=SC2059 # it is a format
        { printf "$first"; [[ -z $first || $first != *'\n' ]] || echo "intend restart fl-b"; } >"$d/heal-ledger"
        again
        exits 1
        untouched
        said "its first line is not that of this run"
    done
    what="a ledger that others can write"
    fresh
    has "intend restart fl-b"
    chmod 0620 "$d/heal-ledger"
    again
    exits 1
    untouched
    what="a ledger that is a link"
    fresh
    has "intend restart fl-b"
    mv "$d/heal-ledger" "$s/elsewhere"
    ln -s "$s/elsewhere" "$d/heal-ledger"
    again
    exits 1
    untouched
    what="a ledger that is a pipe"
    rm "${d:?}/heal-ledger"
    mkfifo -m 0600 "$d/heal-ledger"
    again
    exits 1
    untouched
    what="no ledger"
    rm "${d:?}/heal-ledger"
    again
    exits 1
    untouched
    what="another directory"
    fresh
    has "intend restart fl-b"
    mkdir -p "$s/lab/chaos/deep" "$s/chaos" "$s/lab/chaos/run-$h.old"
    cp -R "$d" "$s/lab/chaos/deep/"
    cp -R "$d" "$s/chaos/"
    cp "$d/heal-ledger" "$s/lab/chaos/run-$h.old/"
    ln -s "$d" "$s/lab/chaos/run-f${h#?}"
    for first in "" / "$s/lab/chaos" "$s/lab/chaos/deep/run-$h" "$s/chaos/run-$h" "$s/lab/chaos/run-$h.old" "$s/lab/chaos/run-f${h#?}" "$d/." "$d/heal-ledger" "run-$h" "$s/lab/chaos/run-0"; do
        what="the directory '$first'"
        again "$first"
        exits 1
        untouched
    done
    what="a run's directory that is a link"
    mv "$d" "$s/moved"
    ln -s "$s/moved" "$d"
    again
    exits 1
    untouched
    rm "${d:?}"
    mv "$s/moved" "$d"
    what="the directory with a slash behind it"
    again "$d/"
    exits 0
    ledger_is "intend restart fl-b" "healed restart fl-b"
    what="sourced with a RUN_DIR"
    fresh
    has "intend restart fl-b"
    export RUN_DIR=$d
    run true
    unset RUN_DIR
    exits 0
    untouched
}
# After a crash.
part_torn() {
    local tail
    for tail in i "intend" "intend " "intend kill f" "healed partition fl-" "confirmed partition fl-b" "intend client fl-a flaminio-his" "intend fio fl-a $fio-" '\000\000' 'intend par\000\000'; do
        what="the last line '$tail'"
        fresh cut.fl-b
        has "intend partition fl-b"
        # shellcheck disable=SC2059 # it is a format
        printf "$tail" >>"$d/heal-ledger"
        again
        exits 0
        [[ $tail == *000 && $tail != intend* ]] || said "its last line was cut short"
        healthy
        ! grep -qE "node.sh (up|down)|kill" "$s/calls" || fail "it touched something else"
        if [[ $tail == confirmed* ]]; then ledger_is "intend partition fl-b" "$tail" "healed partition fl-b"; else ledger_is "intend partition fl-b" "healed partition fl-b"; fi
    done
    what="a whole last line without its newline: it was to be done"
    fresh cut.fl-b
    has "intend delay fl-a" "healed delay fl-a"
    printf 'intend partition fl-b' >>"$d/heal-ledger"
    again
    exits 0
    healthy
    ledger_is "intend delay fl-a" "healed delay fl-a" "intend partition fl-b" "healed partition fl-b"
    what="the same, and then a crash at the next write"
    fresh
    printf 'intend partition fl-b' >>"$d/heal-ledger"
    touch "$s/crash"
    run "ledger intend delay fl-b"
    exits 9
    opened "partition fl-b"
    fresh
    printf 'intend partition fl-b\000\000' >>"$d/heal-ledger"
    run "ledger intend delay fl-b"
    exits 0
    ledger_is "intend partition fl-b" "intend delay fl-b"
    what="the same, and then a write that fails"
    fresh
    printf 'intend partition fl-b' >>"$d/heal-ledger"
    touch "$s/no-sync"
    run "ledger intend delay fl-b"
    fails
    ledger_is "intend partition fl-b"
    what="a whole last line without its newline: it says that something was healed"
    fresh cut.fl-b
    has "intend partition fl-b"
    printf 'healed partition fl-b' >>"$d/heal-ledger"
    again
    exits 0
    healthy
    ledger_is "intend partition fl-b" "healed partition fl-b"
}

# --- One fault, and its healing ---

# The arguments of each kind.
args() {
    case $1 in
        restart | delay) echo "$1 fl-b fl-a" ;;
        partition) echo "partition fl-b fl-a" ;;
        witness) echo "witness fl-w fl-a" ;;
        kill) echo "kill fl-a chaos-$h/3" ;;
        client) echo "client fl-a $history-3" ;;
        fio) echo "fio fl-b $fio-3" ;;
    esac
}
# The faults, as they are when healing begins.
broken() {
    case $1 in
        restart) echo inactive >"$s/node.fl-b" ;;
        kill) echo failed >"$s/node.fl-a" ;;
        partition) touch "$s/cut.fl-b" ;;
        delay) echo "qdisc netem 49: root refcnt 2 limit 1000 delay 100ms" >"$s/qdisc.fl-b" ;;
        witness) echo inactive | tee "$s/etcd" >"$s/meta" ;;
        client) echo active >"$s/unit.$history-3" ;;
        fio) echo active >"$s/unit.$fio-3" ;;
    esac
}
# A call as a pattern.
exactly() { printf '^%s$' "${1//[^a-zA-Z0-9 ]/.}"; }
# What confirms each kind, and nothing less: patterns of the calls.
asked() {
    case $1 in
        "inject restart" | "inject kill") echo "is-active flaminio-node" ;;
        "inject partition") printf '%s\n' "^fl-b partition.sh status" "^fl-a ping .*10.77.0.2 " ;;
        "inject witness") echo "^fl-w systemctl is-active flaminio-etcd flaminio-meta" ;;
        "inject delay" | "heal delay") echo "^fl-b tc qdisc show dev wg0" ;;
        "heal restart") printf '%s\n' "^fl-b systemctl is-active flaminio-node" "^fl-b node.sh list" ;;
        "heal partition") printf '%s\n' "^fl-b partition.sh status" "^fl-a ping .*10.77.0.2 " ;;
        "heal witness") printf '%s\n' "^fl-w systemctl is-active flaminio-etcd flaminio-meta" "endpoint health" "^fl-a .*flaminio-meta --server 10.77.0.3:.* nodes" ;;
        *) echo "history.sh unit-state" ;;
    esac
}
# steps inject|heal KIND: with each of its calls, failing in each way, it fails, and says nothing of a success.
steps() {
    local do=$1 kind=$2 action intend c mode calls=()
    action=$(args "$kind")
    intend="intend ${action% *}"
    [[ $kind != client && $kind != fio ]] || intend="intend $action"
    what="$do $kind"
    fresh
    if [[ $do == heal ]]; then has "$intend"; broken "$kind"; fi
    run "$do $action"
    exits 0
    if [[ $do == inject ]]; then
        ledger_is "$intend" "confirmed ${intend#* }"
    else
        ledger_is "$intend" "healed ${intend#* }"
        healthy
    fi
    [[ ! -e $s/unknown ]] || fail "$(<"$s/unknown")"
    mapfile -t calls < <(sort -u "$s/calls")
    while IFS= read -r c; do grep -qE -- "$c" "$s/calls" || fail "it did not ask '$c'"; done < <(asked "$do $kind")
    for c in "${calls[@]}"; do
        for mode in lost late fail hollow 'say=|\e[31mok' 'say=|ok active connected ping=0 ping=1 inactive qdisc netem 49: root'; do
            # A unit that is not active is all that it takes.
            [[ $mode != late || $c != *unit-kill* ]] || continue
            what="$do $kind: ${mode%=*} at '$c'"
            fresh
            if [[ $do == heal ]]; then has "$intend"; broken "$kind"; fi
            echo "$(exactly "$c")${mode#"${mode%%|*}"}" >"$s/${mode%%=*}"
            run "$do $action"
            fails
            ledger_is "$intend"
            said "$kind on $(cut -d' ' -f2 <<<"$action"): "
            ! grep -q $'\e\[31mok\|no\e' "$s/err" || fail "it shows an escape sequence of a VM"
        done
    done
}
part_inject_restart() { steps inject restart; }
part_inject_partition() { steps inject partition; }
part_inject_witness() { steps inject witness; }
part_inject_delay() { steps inject delay; }
part_inject_kill() { steps inject kill; }
part_heal_restart() { steps heal restart; }
part_heal_partition() { steps heal partition; }
part_heal_witness() { steps heal witness; }
part_heal_delay() { steps heal delay; }
part_heal_client() { steps heal client; }
part_heal_fio() { steps heal fio; }
part_kinds() {
    local a answer
    what="heal kill"
    fresh
    has "intend kill fl-a"
    broken kill
    run "heal kill fl-a chaos-$h/3"
    exits 0
    healthy
    ledger_is "intend kill fl-a" "healed kill fl-a"
    ! grep -q "kill-node" "$s/calls" || fail "it killed again"
    # Nothing of the caller's environment, and never a format.
    grep -q "FORMAT=0" "$s/env" || fail "the node was started with $(<"$s/env")"
    ! grep -q "FLAMINIO_IO=/x" "$s/env" || fail "the node was started with another binary"

    what="the caller's environment"
    # Every variable that node_env reads, but for those of lab.conf.
    # shellcheck disable=SC2016 # the shell's
    run 'declare -f node_env | grep -oE "[$][{]?[A-Z][A-Z0-9_]*" | tr -d "\${" | sort -u; node_env fl-b >"$CASE/plain"'
    mapfile -t names < <(grep -vxF "$(sed -nE 's/^: "\$\{([A-Z0-9_]+):=.*/\1/p' "$scripts/lab.conf")" "$s/out")
    { ((${#names[@]} >= 20)) && [[ " ${names[*]} " == *" STATE_DIR "* ]]; } || fail "it found only: ${names[*]}"
    extra=("${names[@]/%/=77}")
    # shellcheck disable=SC2016 # the shell's
    run 'node_env fl-b >"$CASE/set"; diff "$CASE/plain" "$CASE/set" >&2'
    extra=()
    exits 0

    what="a node that crashes as it starts"
    fresh crashes
    has "intend restart fl-b"
    broken restart
    again
    exits 1
    [[ $(<"$s/node.fl-b") == failed ]] || fail "the case: it is $(<"$s/node.fl-b")"
    ! grep -rl JOURNAL-LINE "$d" "$s/out" "$s/err" || fail "a line of the journal is kept"
    grep -qF "node up fl-b failed (exit 1). Its log: scripts/lab.sh exec fl-b sudo journalctl -n 50 -u flaminio-node" "$d/restore.log" || fail "it does not name the log"
    rm "${s:?}/crashes"
    again
    exits 0
    healthy
    what="a node whose stop fails"
    fresh "fail=node.sh down"
    run "inject restart fl-b fl-a"
    fails
    said "node down fl-b failed (exit 1)"
    unsaid "31m"

    what="the line is in the ledger before the first call"
    fresh lost=.
    run "inject delay fl-b fl-a"
    fails
    [[ $(<"$s/last-line") == "intend delay fl-b" ]] || fail "it was: $(<"$s/last-line")"
    what="arguments that are no fault of the run"
    for a in "" "reboot fl-b fl-a" "restart fl-w fl-a" "restart b fl-a" "restart fl-c fl-a" "witness fl-a fl-b" "partition fl-b fl-b" "partition fl-b fl-w" "partition fl-b" \
        "kill fl-a fl-b" "kill fl-a chaos-f${h#?}/3" "kill fl-a chaos-$h/1025" "kill fl-a 'chaos-$h/3;id'" "kill fl-a chaos-$h/../3" "client fl-a $history-3" "fio fl-b $fio-3"; do
        what="inject $a"
        fresh
        run "inject $a"
        fails
        untouched
        ledger_is
    done
    for a in "" "reboot fl-b fl-a" "restart fl-w fl-a" "restart fl-c fl-a" "partition fl-b fl-w" "partition fl-b" "client fl-a flaminio-node" "client fl-a $fio-3" "client fl-a flaminio-history-f${h#?}-3" "fio fl-b '$fio-3 x'" "fio fl-b"; do
        what="heal $a"
        fresh
        run "heal $a"
        fails
        untouched
        ledger_is
    done
    what="no ledger yet"
    fresh
    run "ledger_file=; inject delay fl-b fl-a"
    fails
    untouched

    for a in restart partition witness delay kill; do
        what="inject $a, and the ledger cannot be written"
        fresh no-sync
        run "inject $(args "$a")"
        fails
        said "nothing was done"
        untouched
        ledger_is
    done
    what="a fault in effect that the ledger cannot confirm"
    fresh
    # shellcheck disable=SC2016 # the shell's
    run 'do_fault() { touch "$CASE/no-sync"; }; inject delay fl-b fl-a'
    fails
    said "in effect, but the ledger cannot be written"
    for a in restart partition witness delay kill client fio; do
        what="heal $a, and the ledger cannot be written"
        fresh no-sync
        broken "$a"
        run "heal $(args "$a")"
        fails
        said "healed, but the ledger cannot be written"
        healthy
    done
    what="another delay on the overlay"
    for answer in "qdisc netem 8001: root refcnt 2 limit 1000 delay 100ms" "qdisc noqueue 0: root refcnt 2" "qdisc netem 49: parent 1:1" "qdisc netem 490: root"; do
        fresh "say=qdisc show|$answer"
        run "inject delay fl-b fl-a"
        fails
        ledger_is "intend delay fl-b"
    done
    what="a delay that is not over, though slow off succeeds"
    fresh "say=qdisc show|qdisc netem 8001: root refcnt 2 limit 1000 delay 100ms"
    run "heal delay fl-b fl-a"
    fails
    ledger_is
    what="a unit that runs on after its SIGKILL"
    fresh "say=unit-state|deactivating"
    run "heal client fl-a $history-3"
    fails
    ledger_is
    what="a unit that has failed is not active"
    fresh "say=unit-state|failed"
    run "heal client fl-a $history-3"
    exits 0
    what="fl-w's member takes a while"
    fresh sick=20
    broken witness
    run "heal witness fl-w"
    exits 0
    healthy
    fresh sick=60
    broken witness
    run "heal witness fl-w"
    fails
    # Never longer than a minute.
    (($(wc -l <"$s/slept") <= 30)) || fail "it waited for $(wc -l <"$s/slept") times 2 s"
    what="the caller's input is not touched"
    fresh
    # shellcheck disable=SC2016 # the shell's
    run 'printf "%s\n" one two | { inject delay fl-b fl-a && heal delay fl-b fl-a && inject witness fl-w && heal witness fl-w && read -r line && echo "$line"; }'
    exits 0
    [[ $(<"$s/out") == one ]] || fail "it read some of it"
    what="a message that nobody can read"
    run 'set -e; exec 2>&-; note x; echo after'
    [[ $(<"$s/out") == after ]] || fail "it ended the shell"
    what="a VM that prints without end"
    # shellcheck disable=SC2016 # the shell's
    fresh
    run "! says '^y' yes && ! act yes"
    exits 0
    (($(wc -c <"$s/err") < 5000)) || fail "it shows $(wc -c <"$s/err") bytes"
}

# --- Everything ---

everything() {
    local kind
    fresh "$@"
    for kind in restart partition witness delay kill; do has "intend $(args "$kind" | cut -d' ' -f1,2)" "confirmed $(args "$kind" | cut -d' ' -f1,2)"; broken "$kind"; done
    for kind in client fio; do has "intend $(args "$kind")"; broken "$kind"; done
}
opened() { run "ledger_open \$d"; [[ $(<"$s/out") == "$1" ]] || fail "open: $(<"$s/out")"; }
part_all() {
    local order
    what="everything is open"
    everything
    again
    exits 0
    healthy
    said "undone, each step confirmed"
    unsaid "not undone"
    opened ""
    order=$(grep -nE 'unit-kill|partition.sh off|slow off|systemctl start|node.sh up' "$s/calls" | sed -E 's/.*(history-|fio-|partition|slow|start|up).*/\1/' | tr '\n' ' ')
    [[ $order == "history- fio- partition slow start up up " ]] || fail "in the order $order"
    what="a second time"
    : >"$s/calls"
    again
    exits 0
    untouched
    said "nothing is left to undo"

    what="only what the ledger names"
    fresh "unit.$history-9=active" cut.fl-a
    has "intend delay fl-b"
    broken delay
    again
    exits 0
    [[ -e $s/cut.fl-a && $(<"$s/unit.$history-9") == active ]] || fail "it healed more"
    ! grep -qv "^fl-b " "$s/calls" || fail "it touched $(grep -v "^fl-b " "$s/calls" | head -1)"

    what="a call that the run's end cut off"
    everything lost=. once=lost
    again
    exits 0
    healthy
    grep -qx 15 "$s/slept" || fail "it did not wait before it tried again"
    opened ""
    what="heal_all in the run's shell, with its errexit"
    everything
    # shellcheck disable=SC2016 # the shell's
    run 'heal_all $d; echo "${#left[@]}"; heal_all $d; ledger intend delay fl-b; echo after'
    exits 0
    [[ $(tr '\n' ' ' <"$s/out") == "0 after " ]] || fail "it says: $(<"$s/out")"
    healthy
    what="heal_all with a ledger that is refused"
    fresh
    has "intend reboot fl-b"
    # shellcheck disable=SC2016 # the shell's
    run 'set +e; heal_all $d; echo "$? ${left[*]}"'
    [[ $(<"$s/out") == "1 what the ledger of $d has open"* ]] || fail "it says: $(<"$s/out")"
    untouched
}
# Each step in turn cannot be done: it is named, and the rest is done.
part_left() {
    local kind call vm
    while IFS='|' read -r kind call; do
        what="all, but $kind fails"
        everything "fail=$call"
        again
        exits 1
        vm=$(args "$kind" | cut -d' ' -f2)
        said "not undone: $kind on $vm: make chaos-heal RUN_DIR=$d"
        (($(grep -c "not undone:" "$s/err") == 1)) || fail "it names more: $(grep "not undone" "$s/err")"
        unsaid "undone, each step"
        run "ledger_open \$d"
        [[ $(<"$s/out") == "$kind $vm"* && $(wc -l <"$s/out") -eq 1 ]] || fail "open: $(<"$s/out")"
        rm "${s:?}/fail"
        again
        exits 0
        healthy
    done <<'CALLS'
client|history.sh unit-[a-z]+ flaminio-history
fio|history.sh unit-[a-z]+ flaminio-fio
partition|partition.sh off
delay|slow off
witness|endpoint health
restart|^fl-b node.sh up
kill|^fl-a node.sh up
CALLS
    what="no VM can be reached"
    everything lost=.
    again
    exits 1
    (($(grep -c "not undone:" "$s/err") == 7)) || fail "it names $(grep -c "not undone:" "$s/err") of 7"
    opened "$(printf '%s\n' "restart fl-b" "partition fl-b" "witness fl-w" "delay fl-b" "kill fl-a" "client fl-a $history-3" "fio fl-b $fio-3")"
}
# A VM that never answers, or that never ends its answer.
part_silent() {
    local a mode pattern
    for a in restart partition witness delay kill client fio; do
        what="the limits of $a"
        fresh
        [[ $a == client || $a == fio ]] || run "inject $(args "$a")"
        broken "$a"
        run "heal $(args "$a")"
        exits 0
        # What the scripts themselves wait for, and the connection. The call may not have begun when the limit is noted, so
        # each has its own number of them.
        case $a in
            restart) pattern="180 180 " ;;
            witness) pattern="240 " ;;
            kill) pattern="120 180 " ;;
            client | fio) pattern="90 " ;;
            *) pattern="" ;;
        esac
        [[ $(cut -d' ' -f1 "$s/limits" | grep -vx 60 | tr '\n' ' ') == "$pattern" ]] || fail "$(<"$s/limits")"
    done
    for mode in hang flood; do
        what="$mode: one VM, and the others are healed"
        everything "$mode=^fl-b "
        again
        exits 1
        grep -q "ended: " "$d/restore.log" || fail "it does not say why"
        said "not undone: partition on fl-b"
        [[ $(<"$s/unit.$history-3") == inactive && $(<"$s/node.fl-a") == active && $(<"$s/meta") == active ]] || fail "it healed no other"
        opened "$(printf '%s\n' "restart fl-b" "partition fl-b" "delay fl-b" "fio fl-b $fio-3")"
        gone
        rm "${s:?}/$mode"
        again
        exits 0
        healthy
    done
    what="a Ctrl-C during a call that never ends"
    fresh "hang=slow off"
    has "intend delay fl-b"
    broken delay
    rm -f "${s:?}/pid"
    # In a group of its own, as a terminal has it. The limit is far away.
    # shellcheck disable=SC2016 # Python
    python3 -I -c 'import os, signal, subprocess, sys, time
p = subprocess.Popen(sys.argv[2:], stdin=subprocess.DEVNULL, start_new_session=True)
for _ in range(1000):
    if os.path.exists(sys.argv[1] + "/hung"):
        break
    time.sleep(0.02)
os.killpg(p.pid, signal.SIGINT)
try:
    sys.exit(p.wait(20))
except subprocess.TimeoutExpired:
    os.killpg(p.pid, signal.SIGKILL)
    sys.exit(99)' "$s" env "PATH=$t/bin:$PATH" "CASE=$s" "LOCAL_STATE_DIR=$s/lab" "RUN_DIR=$d" LONG=1 bash "$t/repo/scripts/checks/chaos-heal.sh" >"$s/out" 2>"$s/err"
    rc=$?
    exits 1
    said "interrupted: what is not healed yet stays in the ledger"
    gone
    opened "delay fl-b"
}
part_ends() {
    local sig
    what="a full disk"
    everything no-sync
    [[ ! -e /dev/full ]] || ln -s /dev/full "$d/restore.log"
    again
    exits 1
    healthy
    said "not undone: partition on fl-b"
    unsaid "undone, each step"
    rm "${s:?}/no-sync"
    again
    exits 0
    opened ""
    what="a restore.log that cannot be written"
    everything
    mkdir "$d/restore.log"
    again
    exits 0
    healthy
    what="a closed terminal"
    everything "unread=." "signal=.|HUP PIPE"
    mkfifo "$s/terminal"
    cat "$s/terminal" >/dev/null &
    echo $! >"$s/reader"
    rc=0
    # In a shell of its own: this one's notice of the killed reader would go to the closed terminal, too, and end it.
    { (world env "RUN_DIR=$d" bash "$t/repo/scripts/checks/chaos-heal.sh" >"$s/terminal" 2>&1 </dev/null) || rc=$?; } 2>/dev/null
    : >"$s/err"
    exits 0
    [[ ! -e $s/unread && ! -e $s/signal ]] || fail "the case: the terminal was not closed"
    healthy
    opened ""
    for sig in INT TERM; do
        what="SIG$sig"
        everything "signal=partition.sh off|$sig"
        again
        exits 1
        said "interrupted: what is not healed yet stays in the ledger"
        unsaid "undone, each step"
        grep -qx "healed fio fl-b $fio-3" "$d/heal-ledger" || fail "what was healed before is not in the ledger"
        ! grep -q "node.sh up" "$s/calls" || fail "it went on"
        again
        exits 0
        healthy
        opened ""
    done
}

# At the same time, each with cases of its own. PARTS: only these.
pids=()
for part in ${PARTS:-seed ledger refused refused2 torn inject_restart inject_partition inject_witness inject_delay inject_kill \
    heal_restart heal_partition heal_witness heal_delay heal_client heal_fio kinds all left silent ends}; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do
    wait "$pid" || {
        rc=$? failed=1
        ((rc == 1)) || echo "FAIL: a part ended with $rc"
    }
done
[[ ! -e $t/real ]] || { echo "FAIL: a real command was called: $(head -1 "$t/real")"; failed=1; }
((failed == 0)) || exit 1
echo "chaos-heal-test: ok"
