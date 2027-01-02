#!/usr/bin/env bash
# Checks the chaos run offline (docs/issues/49, S8 to S15): scripts/checks/chaos.sh. It runs whole, with lab.sh, chaos-heal.sh
# and run_detached, from a copy whose connection to the VMs is a fake: files hold what each VM would be in. Time is a fake
# too. One run has the real client, on a file, and the real checker. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "chaos-history-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in python3 jq pgrep; do
    command -v "$tool" >/dev/null || {
        echo "chaos-history-test: needs $tool"
        exit 1
    }
done
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(cd "$(mktemp -d)" && pwd -P)
pids=()
end_tree() {
    local pid
    kill -STOP "$1" 2>/dev/null || return 0
    for pid in $(pgrep -P "$1"); do end_tree "$pid"; done
    kill -KILL "$1" 2>/dev/null
}
# However it ends, nothing that it started goes on: what has lost its parent ends once its case is gone (`sleep`).
ended_here() {
    local p
    trap '' HUP INT TERM PIPE
    # Not `pids`: the number of a part that has ended may be another process's.
    for p in $(jobs -pr); do end_tree "$p"; done
    # A client of the real run that a failure left.
    for p in "$t"/*/real/pid; do [[ ! -e $p ]] || kill -KILL "$(<"$p")"; done
    rm -rf "${t:?}"
} 2>/dev/null
trap ended_here EXIT
trap 'exit 1' HUP INT TERM
unset RUN_DIR ROUNDS SEED VOL SIZE ENV_VARS DETACHED_UNIT LOCAL_STATE_DIR CARGO CARGO_TARGET_DIR MAKEFLAGS MAKELEVEL MFLAGS
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
umask 022
failed=0 n=0 part="" what="" s="" d="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

# --- The fakes ---

mkdir -p "$t/repo/dataplane" "$t/bin"
cp -R "$scripts" "$t/repo/"
# What would leave this machine or change it: never called.
for tool in ssh scp sudo systemctl systemd-run tc iptables ping virsh; do
    printf '#!/usr/bin/env bash\necho "%s $*" >>"%s/real"\nexit 99\n' "$tool" "$t" >"$t/bin/$tool"
done
# The run's own wait for a call, at a seventh. With `impatient`, not at all.
cat >"$t/bin/sleep" <<STUB
#!/bin/sh
[ ! -e "\$CASE/impatient" ] || exit 0
[ "\$1" != 0.1 ] || exec $(command -v sleep) 0.015
exec $(command -v sleep) "\$1"
STUB
# Both builds: a fake of what they would make, or the real thing from \$CASE/real.
cat >"$t/bin/go" <<'STUB'
#!/usr/bin/env bash
echo "go GOOS=${GOOS:-} $*" >>"$CASE/builds"
[[ ! -e $CASE/no-go ]] || exit 1
while [[ $1 != -o ]]; do shift; done
if [[ -e $CASE/real ]]; then cp "$CASE/real/flaminio-history" "$2"; exit; fi
cat >"$2" <<'SEAL'
#!/usr/bin/env bash
[[ "$1 $2" == "seal --run-dir" && ! -e $CASE/no-seal ]] || { echo $'no\e[31m seal' >&2; exit 1; }
ls "$3" | grep -c '^segment-' >"$3/manifest"
SEAL
chmod +x "$2"
STUB
cat >"$t/bin/cargo" <<'STUB'
#!/usr/bin/env bash
echo "cargo $*" >>"$CASE/builds"
[[ ! -e $CASE/no-cargo ]] || exit 1
mkdir -p "$CARGO_TARGET_DIR/release/examples"
if [[ -e $CASE/real ]]; then cp "$CASE/real/check_history" "$CARGO_TARGET_DIR/release/examples/"; exit; fi
cat >"$CARGO_TARGET_DIR/release/examples/check_history" <<'CHECK'
#!/usr/bin/env bash
exec python3 "$CASE/../check.py" "$2" "$CASE/verdict"
CHECK
chmod +x "$CARGO_TARGET_DIR/release/examples/check_history"
STUB
chmod +x "$t/bin/"*
# The fake checker: a pass on the segments that are there, as the case's `verdict` (Python) changes it: v, code, text.
cat >"$t/check.py" <<'PY'
import json, os, sys
where = os.path.dirname(sys.argv[1])
segments = []
for n in range(1, int(open(sys.argv[1]).read()) + 1):
    number, node, killed = open(f"{where}/segment-{n}").read().split()
    segments.append({"segment": int(number), "node": node, "boot_id": "0a1b2c3d-0000-4000-8000-00000000000" + node[-1].replace("w", "c"), "killed": killed == "killed",
        "operations": 100, "unanswered": 3, "in_flight_at_kill": 2 if killed == "killed" else 0, "live_target_errors": []})
v = {"version": 1, "verdict": "pass", "reason": None, "violation": None, "segments": segments}
code, text = 0, None
if os.path.exists(sys.argv[2]):
    exec(open(sys.argv[2]).read())
print(json.dumps(v) if text is None else text)
sys.exit(code)
PY

# The VMs. Files of the case: node.VM (its unit's state), cut.VM, qdisc.VM, etcd and meta (fl-w's units), record (VOL's), at (the
# VM it is attached on), device; unit.VM.NAME (its state), rc.VM.NAME; seg.N (its VM), killed.N, end.N; count.
# Knobs, each "PATTERN" of calls, or "PATTERN|TEXT":
#   lost       not done, and ssh fails      late      done, but ssh fails       fail     exits 1, not done, and shows TEXT
#   hollow     exits 0, but nothing is done or said (a full disk in the VM)     say      the same, and it says TEXT
#   hang       it never ends                do, then  shell code TEXT, before or after the call
#   later      the connection hangs, and the call is done 8 s later, whatever became of it here
#   once       a knob's name: that one goes after its first call
#   signal     the signals TEXT come during the first such call     unread    the terminal is closed then: its reader ends
# And: flooding (time stands still from fio's start until `sizes` is there), foreign ("VARIABLE PID": once fio runs, the waiter in VARIABLE is gone, and its number is another process's), faults (in each round, before fio ends; 1), ledger (it is written by the real tool), no-sync (python3's fsync fails), hurry (time runs ten times as fast), stalled (the client gets no answers).
cat >>"$t/repo/scripts/lib.sh" <<'FAKES'
# The first to source this is the script under test; `lab.sh node up` is another.
[[ -e $CASE/pid ]] || echo $$ >"$CASE/pid"
export TOKEN_OF_THE_FAKE=SECRET-TOKEN
matches() {
    local pattern
    [[ -e $CASE/$1 ]] || return 1
    pattern=$(<"$CASE/$1") text=""
    [[ $pattern != *"|"* ]] || text=${pattern#*|}
    [[ $2 =~ ${pattern%%|*} ]] || return 1
    [[ ! -e $CASE/once || $(<"$CASE/once") != "$1" ]] || rm "${CASE:?}/$1"
}
call() { # WORDS: the whole call
    local rc=0 text="" sig later=""
    # How often it polls is no matter.
    [[ $1 == *" poll "* ]] || echo "$1" >>"$CASE/calls"
    [[ -z ${SSH_IDENTITY:-} || -e $SSH_IDENTITY ]] || echo "no $SSH_IDENTITY in $PWD" >>"$CASE/unknown"
    if matches later "$1"; then
        rm "${CASE:?}/later"
        echo "$(($(paste -sd+ "$CASE/slept") + 8)) $1" >"$CASE/due"
        later=1
    fi
    if matches unread "$1"; then
        kill -KILL "$(<"$CASE/reader")"
        rm "${CASE:?}/unread"
    fi
    if matches signal "$1"; then
        rm "${CASE:?}/signal"
        for sig in $text; do kill "-$sig" "$(<"$CASE/pid")"; done
    fi
    while [[ -n $later && -e $CASE ]]; do command sleep 0.1; done
    if matches hang "$1"; then
        # Not the process that was started, but a child of it, as ssh is.
        (echo $BASHPID >>"$CASE/hung"; while [[ -e $CASE ]]; do command sleep 1; done)
    fi
    if matches do "$1"; then eval "$text"; fi
    if matches lost "$1"; then return 255; fi
    if matches fail "$1"; then printf 'no\e[31m %s\n' "$text" >&2; return 1; fi
    if matches hollow "$1"; then return 0; fi
    if matches say "$1"; then printf '%b\n' "$text"; return 0; fi
    effect "$1" || rc=$?
    if matches then "$1"; then eval "$text"; fi
    if matches late "$1"; then return 255; fi
    return "$rc"
}
boot() { echo "0a1b2c3d-0000-4000-8000-00000000000${1/w/c}"; }
# A fio job ends once its round has had its faults; the verification at once.
settle() { # VM UNIT
    local want=1
    [[ $2 == flaminio-fio-* && $(cat "$CASE/unit.$1.$2" 2>/dev/null) == active ]] || return 0
    [[ ! -e $CASE/faults ]] || want=$(<"$CASE/faults")
    if [[ $(<"$CASE/fio.$1") != *"VERIFY_ONLY=1"* ]]; then
        # The last one of many, only once the run no longer waits for it with another fault.
        ((want < 20)) || [[ $(tail -n 2 "$CASE/slept" | tr '\n' ' ') == "5 5 " ]] || return 0
        (($(sed "1,/intend fio $1 $2/d" "$CASE"/lab/chaos/run-*/heal-ledger | grep -cE '^healed (restart|partition|witness|delay)') >= want)) || return 0
    fi
    if [[ -e $CASE/fio-fails.$1 ]]; then echo 1; else echo 0; fi >"$CASE/rc.$1.$2"
    echo inactive >"$CASE/unit.$1.$2"
}
effect() {
    local vm=${1%% *} c=${1#* } unit seg n
    unit=${c##* } seg=${c##*/}
    case $c in
        "node.sh clock-check") echo '{"admitted": true}' ;;
        "node.sh down") echo inactive >"$CASE/node.$vm" ;;
        "node.sh up")
            [[ ! -e $CASE/open.$vm ]] || { echo "the dead device of $vm is open" >>"$CASE/unknown"; return 1; }
            echo active >"$CASE/node.$vm"; printf '%s\n' "$ENV_VARS" >>"$CASE/env" ;;
        "node.sh list")
            [[ $(<"$CASE/node.$vm") == active ]] || { echo "not running"; return 3; }
            if [[ $(<"$CASE/at") == "$vm" ]]; then echo "ok limit 8 vol1 running"; else echo "ok limit 8"; fi ;;
        "node.sh challenge") [[ $(<"$CASE/node.$vm") == active ]] && echo "challenge" ;;
        "node.sh detach") [[ $(<"$CASE/at") != "$vm" ]] || echo none >"$CASE/at"; echo detached ;;
        "node.sh attach")
            [[ $(<"$CASE/node.$vm") == active ]] || return 1
            echo "$vm" >"$CASE/at"; echo "/dev/ublkb$(($(wc -l <"$CASE/devices") + 3))" | tee -a "$CASE/devices" ;;
        "node.sh device") [[ $ENV_VARS == *VOLUME=vol1* && $(<"$CASE/at") == "$vm" && $(<"$CASE/node.$vm") == active ]] && tail -n 1 "$CASE/devices" ;;
        "partition.sh on") touch "$CASE/cut.$vm" ;;
        "partition.sh off") rm -f "${CASE:?}/cut.$vm" ;;
        "partition.sh status") if [[ -e $CASE/cut.$vm ]]; then echo partitioned; else echo connected; fi ;;
        "chaos.sh slow on 100ms 80") echo "qdisc netem 49: root refcnt 2 limit 1000 delay 100ms" >"$CASE/qdisc.$vm" ;;
        "chaos.sh slow off") echo "qdisc noqueue 0: root refcnt 2" >"$CASE/qdisc.$vm" ;;
        "chaos.sh kill-node chaos-"*)
            [[ $(cat "$CASE/unit.$vm.flaminio-history-"*"-$seg") == active ]] || return 1
            [[ ! -e $CASE/real ]] || python3 "$CASE/../freeze.py" "$CASE/real" "$seg" || return 1
            echo failed >"$CASE/node.$vm"; touch "$CASE/killed.$seg" ;;
        "chaos.sh stop-client chaos-"*)
            unit=$(echo "$CASE/unit.$vm.flaminio-history-"*"-$seg")
            [[ $(<"$unit") == active ]] || return 1
            if [[ -e $CASE/real ]]; then kill -TERM "$(<"$CASE/real/pid")"; return; fi
            rm -f "${CASE:?}/open.$vm"; echo inactive >"$unit"; echo "${client_rc:-0}" >"$CASE/rc.${unit#"$CASE/unit."}" ;;
        "history.sh prepare chaos-"*) (set -C; echo "$vm" >"$CASE/seg.$seg") && { [[ ! -e $CASE/real ]] || mkdir "$CASE/real/$seg"; } ;;
        "history.sh clock") if [[ -e $CASE/real ]]; then "$CASE/real/flaminio-history" clock; else echo "$(boot "${vm#fl-}") $(($(wc -l <"$CASE/calls") * 1000))"; fi ;;
        "history.sh status chaos-"*)
            [[ $(<"$CASE/seg.$seg") == "$vm" ]] || return 1
            if [[ -e $CASE/real ]]; then "$CASE/real/flaminio-history" status --history "$CASE/real/$seg/history"; return; fi
            [[ -e $CASE/stalled ]] || echo 5 >>"$CASE/count"
            echo $(($(wc -l <"$CASE/count") * 5)) ;;
        "history.sh end chaos-"*)
            [[ $(<"$CASE/seg.$seg") == "$vm" && $(<"$(echo "$CASE/unit.$vm.flaminio-history-"*"-$seg")") != active && ! -e $CASE/end.$seg ]] || return 1
            [[ ! -e $CASE/real ]] || "$CASE/real/flaminio-history" end --history "$CASE/real/$seg/history" || return 1
            touch "$CASE/end.$seg" ;;
        "history.sh collect chaos-"*)
            n=${c##* } seg=${c% *} seg=${seg##*/}
            [[ $(<"$CASE/seg.$seg") == "$vm" ]] || return 1
            if [[ -e $CASE/real ]]; then head -c $((n + 1)) "$CASE/real/$seg/history"; return; fi
            if [[ -e $CASE/killed.$seg ]]; then echo "$seg $vm killed"; else echo "$seg $vm alive"; fi ;;
        "history.sh unit-state "*) settle "$vm" "$unit"; cat "$CASE/unit.$vm.$unit" 2>/dev/null || echo inactive ;;
        "history.sh unit-kill "*)
            [[ $(cat "$CASE/unit.$vm.$unit" 2>/dev/null) == active ]] || return 0
            [[ $unit != *-history-* || ! -e $CASE/real/pid ]] || kill -KILL "$(<"$CASE/real/pid")" 2>/dev/null || true
            [[ $unit != *-history-* ]] || rm -f "${CASE:?}/open.$vm"
            echo failed >"$CASE/unit.$vm.$unit" ;;
        "install") cmp -s - "$CASE/lab/bin/flaminio-history" ;;
        "put "*) [[ ! -e $CASE/unit.$vm.$unit ]] && echo inactive >"$CASE/unit.$vm.$unit" ;;
        "start "*) start "$vm" "${c#start }" ;;
        "rc "*) settle "$vm" "$unit"; if [[ -e $CASE/rc.$vm.$unit ]]; then echo "rc=$(<"$CASE/rc.$vm.$unit")"; else echo none; fi ;;
        "poll "*)
            settle "$vm" "$unit"
            if [[ -e $CASE/rc.$vm.$unit ]]; then
                echo "RC=$(<"$CASE/rc.$vm.$unit")"
                [[ $unit != *-fio-* ]] || cat "$CASE/fio-says" 2>/dev/null || echo "  wrote 16 MiB, verified 16 MiB, errors 0; p99 write 12 ns, read 3 ns"
            elif [[ $(<"$CASE/unit.$vm.$unit") == active ]]; then echo "N=0"
            else echo GONE; fi ;;
        "systemctl is-active flaminio-node || true") cat "$CASE/node.$vm" ;;
        "systemctl is-active flaminio-etcd flaminio-meta || true") [[ $vm == fl-w ]] && cat "$CASE/etcd" "$CASE/meta" ;;
        "sudo systemctl stop flaminio-meta && sudo systemctl stop flaminio-etcd") [[ $vm == fl-w ]] && echo inactive | tee "$CASE/etcd" >"$CASE/meta" ;;
        "sudo systemctl start flaminio-etcd && sudo systemctl start flaminio-meta") [[ $vm == fl-w ]] && echo active | tee "$CASE/etcd" >"$CASE/meta" ;;
        "tc qdisc show dev wg0") cat "$CASE/qdisc.$vm" ;;
        ping) if [[ -e $CASE/cut.fl-a || -e $CASE/cut.fl-b ]]; then echo ping=1; else echo ping=0; fi ;;
        identity-mode) printf '{"kvs":[{"value":"%s","mod_revision":4}]}' "$(printf '{"mode":"ACTIVE"}' | base64)" ;;
        health) [[ $vm == fl-w && $(<"$CASE/etcd") == active ]] && echo healthy ;;
        "meta 10.77.0.3 nodes") [[ $(<"$CASE/meta") == active ]] && printf '{\n  "nodes":  [\n    {"id": "fl-a"}\n  ]\n}\n' ;;
        "meta 10.77.0.1 get vol1") cat "$CASE/record" ;;
        "meta 10.77.0.1 attach vol1 fl-"[ab]) echo '{"token":"SECRET-TOKEN","volume":{"epoch":"7"}}' ;;
        *) echo "no fake for $c" >>"$CASE/unknown"; return 9 ;;
    esac
}
start() { # VM "UNIT ENV"
    local unit=${2%% *} env=" ${2#* } " word dev=""
    # The process that waits for this unit.
    echo "$BASHPID" >>"$CASE/waiters"
    [[ $unit != *-fio-* ]] || echo "$env" >"$CASE/fio.$1"
    echo active >"$CASE/unit.$1.$unit"
    for word in $env; do [[ $word != DEV=* ]] || dev=${word#DEV=}; done
    # What S9 is about: only the running device of VOL is written.
    [[ $(<"$CASE/at") == "$1" && $dev == "$(tail -n 1 "$CASE/devices")" ]] || echo "$unit writes $dev, which is not vol1 on $1" >>"$CASE/unknown"
    [[ $unit != *-fio-* ]] || return 0
    touch "$CASE/open.$1"
    [[ -e $CASE/real ]] || return 0
    (
        # shellcheck disable=SC2086 # words
        declare -x $env
        "$CASE/real/flaminio-history" run --device "$CASE/real/disk" --segment "$SEGMENT" --history "$CASE/real/$SEGMENT/history" \
            --run-nonce "$RUN_NONCE" --node "$NODE" --blocks "$BLOCKS" --max-bytes "$MAX_BYTES" </dev/null >"$CASE/real/said" 2>&1 3>&- &
        echo $! >"$CASE/real/pid"
        rc=0
        wait $! || rc=$?
        # Its number may soon be another process's.
        rm -f "${CASE:?}/real/pid"
        # A SIGKILL ends the whole unit.
        ((rc == 137)) || { rm -f "$CASE/open.$1"; echo "$rc" >"$CASE/rc.$1.$unit"; echo inactive >"$CASE/unit.$1.$unit"; }
    ) </dev/null >/dev/null 2>&1 3>&- &
}
# A command for a shell in a VM, in fewer words. What it has as arguments, the shell there would have.
vssh() {
    local vm=$1 c=${*:2} unit
    local -a words
    case $c in
        "mkdir -p ~/.flaminio-lab && for f in sh log rc;"*"&& set -C && cat > ~/.flaminio-lab/"*) unit=${c##*/}; c="put ${unit%.sh}"; cat >/dev/null ;;
        "sudo systemd-run --quiet --unit="*)
            eval "words=($c)"
            unit=${words[3]#--unit=} c=${words[-1]}
            [[ $c =~ ^"cd ~; env "(.*)" bash ~/.flaminio-lab/$unit.sh"(\ history|\ run\ chaos-[0-9a-f]+/[0-9]+)?" > ~/.flaminio-lab/$unit.log 2>&1;" ]] || echo "the command is $c" >>"$CASE/unknown"
            eval "words=(${BASH_REMATCH[1]})"
            c="start $unit ${words[*]}" ;;
        "active=\$(systemctl is-active "*) unit=${c#*is-active }; c="poll ${unit%% *}" ;;
        "f=~/.flaminio-lab/"*) unit=${c#*lab/}; c="rc ${unit%%.rc*}" ;;
        "cat > ~/flaminio-history.tmp && chmod 0755 ~/flaminio-history.tmp && mv ~/flaminio-history.tmp ~/flaminio-history") c=install ;;
        "ping -n -c 3 -W 2 10.77.0."[12]" >/dev/null 2>&1; echo ping=\$?") c=ping ;;
        "sudo etcdctl "*"/identity-mode -w json") c=identity-mode ;;
        "sudo etcdctl "*"--endpoints=https://10.77.0.3:2379 --command-timeout=5s endpoint health >/dev/null 2>&1 && echo healthy") c=health ;;
        "sudo /usr/local/bin/flaminio-meta --server "*"/admin.crt "*"/ca.crt "*) unit=${c#*--server } c=${c##*/ca.crt }; c="meta ${unit%%:*} ${c% }" ;;
    esac
    call "$vm $c"
}
run_on_vm() { call "$1 ${2##*/}${3:+ ${*:3}}"; }
sleep() {
    # The test is over.
    [[ -e $CASE ]] || kill -KILL "$BASHPID"
    # As bash 5.2 ends the run when it cannot read a signal's handler.
    if [[ -e $CASE/dies && -n ${load_pid:-} ]] && ((BASH_SUBSHELL == 0)); then rm "${CASE:?}/dies"; exit 2; fi
    if [[ ${FUNCNAME[1]} == run_detached ]]; then
        command sleep 0.08
        # As its first look comes 10 s after the start: with faults=0, fio has long ended by then.
        while [[ -e $CASE/faults && $(<"$CASE/faults") == 0 ]] && ! grep -qE '^confirmed (restart|partition|witness|delay)' "$CASE"/lab/chaos/run-*/heal-ledger; do command sleep 0.05; done
        return
    fi
    if [[ -e $CASE/foreign && -n ${load_pid:-} ]] && ((BASH_SUBSHELL == 0)); then
        set -- "$1" $(<"$CASE/foreign")
        rm "${CASE:?}/foreign"
        end_tree "${!2}"
        printf -v "$2" %s "$3"
        return
    fi
    # The unit runs already, but the time of this case stands still until the errors are there.
    while [[ -e $CASE/flooding && -n ${load_pid:-} && ! -s $CASE/sizes ]]; do command sleep 0.01; done
    # A watch on a call, in a shell of its own.
    if ((BASH_SUBSHELL > 0 && ${1%.*} >= 20)); then command sleep "$1"; return; fi
    echo "$1" >>"$CASE/slept"
    SECONDS=$((SECONDS + $1))
    if [[ -e $CASE/due ]] && (($(paste -sd+ "$CASE/slept") >= $(cut -d ' ' -f 1 "$CASE/due"))); then
        set -- "$1" "$(cut -d ' ' -f 2- "$CASE/due")"
        rm "${CASE:?}/due"
        effect "$2"
    fi
    [[ ! -e $CASE/hurry ]] || SECONDS=$((SECONDS + 9 * $1))
    if [[ -e $CASE/real ]]; then command sleep 0.15; else command sleep 0.01; fi
    # It sees that fio has ended before it goes on to another fault.
    [[ $1 != 5 || -z ${load_pid:-} ]] || { settle fl-a "$fio-$round"; settle fl-b "$fio-$round"; }
    if [[ $1 == 5 && -n ${load_pid:-} ]] && ! grep -qx active "$CASE"/unit.*."$fio-$round"; then
        while [[ ! -e $CASE/faults || $(<"$CASE/faults") != 0 ]] && kill -0 "$load_pid" 2>/dev/null; do command sleep 0.01; done
    fi
}
python3() {
    # The start of python3 for each line of the ledger is a third of the time of a run: most cases go without.
    if [[ ! -e $CASE/ledger && ! -e $CASE/no-sync ]]; then
        case ${4:-} in
            check) return 0 ;;
            append) echo "${*:8}" >>"$5"; return ;;
        esac
    fi
    if [[ -e $CASE/no-sync ]]; then set -- "${@//os.fsync(fd)/os.fsync(999)}"; fi
    command python3 "$@"
}
FAKES
# In the kill phase: stops the client at a moment when a write is issued and not answered, and there ends it, with the
# times around that in kill-mark, as `kill-at` has them.
cat >"$t/freeze.py" <<'PY'
import os, signal, subprocess, sys, time
real, segment = sys.argv[1:]
where, pid = f"{real}/{segment}", int(open(f"{real}/pid").read())
os.kill(pid, signal.SIGUSR1)
until = time.time() + 20
while not os.path.exists(f"{where}/kill-ready"):
    if time.time() > until:
        sys.exit("no kill-ready")
    time.sleep(0.002)


def clock():
    return subprocess.run([f"{real}/flaminio-history", "clock"], capture_output=True, text=True, check=True).stdout.split()


def stopped():
    return all(open(f"/proc/{pid}/task/{t}/stat").read().rpartition(")")[2].split()[0] == "T" for t in os.listdir(f"/proc/{pid}/task"))


while time.time() < until:
    os.kill(pid, signal.SIGSTOP)
    while not stopped():
        time.sleep(0.0005)
    with open(f"{where}/history", "rb") as f:
        raw = f.read()
    start = 16 + int.from_bytes(raw[8:12], "little")
    flying = set()
    for at in range(start, len(raw) - 135, 136):
        body = raw[at + 4:at + 132]
        if body[1] == 2 and body[0] == 5:
            flying.add(body[16:24])
        if body[1] == 2 and body[0] == 2:
            flying.discard(body[16:24])
    if flying:
        boot, before = clock()
        os.kill(pid, signal.SIGKILL)
        after = clock()[1]
        with open(f"{where}/kill-mark", "w") as f:
            f.write(f"{boot} {before} {after}\n")
        sys.exit(0)
    os.kill(pid, signal.SIGCONT)
    time.sleep(0.0007)
sys.exit("no write in flight")
PY
# The script's functions, with nothing but its check behind them.
{
    sed '/^# --- The run ---$/,$d' "$scripts/checks/chaos.sh"
    # shellcheck disable=SC2016 # that script's
    echo 'dir=$1 work=$(mktemp -d) checker=$CARGO_TARGET_DIR/release/examples/check_history rounds=1 segment=3
trap "rm -r $work" EXIT
check
echo "PASSED $operations $faults" >&2'
} >"$t/repo/scripts/checks/only-check.sh"
# The same functions, on processes of its own: in the script, in its traps and in a subshell. $1: one that is not.
{
    sed '/^# --- The run ---$/,$d' "$scripts/checks/chaos.sh"
    cat <<'ENDS'
foreign=$1 mine=""
bad() {
    echo "$*" >&2
    trap - EXIT
    # It may be stopped, and would stay.
    [[ -z $mine ]] || kill -KILL "$mine" $(cat "$CASE/child" 2>/dev/null)
    exit 1
}
# A child with a child.
begin() { (command sleep 300 & echo $! >"$CASE/child"; wait) & mine=$!; until [[ -s $CASE/child ]]; do command sleep 0.01; done; }
ends() {
    local child
    ! runs_here "$foreign" || bad "$1: another process is taken for a child"
    end_tree "$foreign"
    begin
    runs_here "$mine" || bad "$1: the child does not count"
    child=$(<"$CASE/child")
    kill -STOP "$mine"
    runs_here "$mine" || bad "$1: a stopped child does not count"
    end_tree "$mine"
    ! runs_here "$mine" || bad "$1: the child still runs"
    for ((i = 0; i < 500; i++)); do kill -0 "$child" 2>/dev/null || break; command sleep 0.01; done
    ((i < 500)) || bad "$1: what the child started still runs"
    rm "$CASE/child"
}
ends "the script"
(ends "a subshell") || exit 1
[[ $(for_at_most 9 echo out; for_at_most 9 false || echo "$?") == $'out\n1' ]] || bad "a call's status is lost"
trap 'ends "a trap of TERM"; printf "TERM "' TERM
trap 'ends "the trap of EXIT"; printf "EXIT "' EXIT
kill -TERM $$
ENDS
} >"$t/repo/scripts/checks/only-ends.sh"
jq -n '{volume: {id: "vol1", chunkBytes: "268435456", sizeBytes: "17179869184", replicas: 2, minIsr: 1,
    chunks: [range(64) | {index: ., replicas: (if . % 2 == 0 then ["fl-a", "fl-b"] else ["fl-b", "fl-a"] end), isr: ["fl-b", "fl-a"]}]}}' >"$t/record"

# --- The cases ---

# fresh [KNOB[=TEXT]...]: a new case.
fresh() {
    local vm knob
    n=$((n + 1)) s=$t/$part$n
    mkdir -p "$s/lab"
    for vm in fl-a fl-b; do
        echo active >"$s/node.$vm"
        echo "qdisc noqueue 0: root refcnt 2" >"$s/qdisc.$vm"
    done
    echo active | tee "$s/etcd" >"$s/meta"
    echo none >"$s/at"
    cp "$t/record" "$s/record"
    : >"$s/calls"
    : >"$s/devices"
    : >"$s/slept"
    for knob; do if [[ $knob == *=* ]]; then printf '%s\n' "${knob#*=}"; fi >"$s/${knob%%=*}"; done
}
world() {
    env ${unpipe[@]+"${unpipe[@]}"} "PATH=$t/bin:$PATH" "CASE=$s" "LOCAL_STATE_DIR=$s/lab" "CARGO_TARGET_DIR=$s/target" "TMPDIR=$s" SEED=1 SIZE=16M \
        ROUNDS=1 FORMAT=1 AS=io BENCH_HASH=x FLAMINIO_IO=/x timeout -k 5 90 env "$@"
}
# chaos [VAR=VALUE...]: make chaos. Its directory is then in `d`.
chaos() {
    rc=0
    world "$@" bash "${repo:-$t/repo}/scripts/checks/chaos.sh" >"$s/out" 2>"$s/err" </dev/null || rc=$?
    found
}
found() {
    local f
    d=""
    for f in "$s"/lab/chaos/run-*; do [[ ! -d $f || $f == *-00000000000000[0-9]* ]] || d=$f; done
}
heal() {
    rc=0
    rm -f "${s:?}/pid"
    world "RUN_DIR=$d" bash "$t/repo/scripts/checks/chaos-heal.sh" >"$s/out" 2>"$s/err" </dev/null || rc=$?
}
exits() { [[ $rc == "$1" ]] || fail "exit $rc, want $1: $(tail -4 "$s/err")"; }
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -4 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "did not call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "called $(grep -m1 -E -- "$1" "$s/calls")"; }
# gone PID: soon, as whoever has to reap it may be slow.
gone() {
    local i
    for ((i = 0; i < 100; i++)); do kill -0 "$1" 2>/dev/null || return 0; sleep 0.05; done
    return 1
}
# In every case: no call without a fake, no escape sequence of a VM, no secret or journal excerpt in what is kept, and no
# process that still waits for a unit.
sane() {
    local pid
    [[ ! -e $s/waiters ]] || while read -r pid; do gone "$pid" || fail "a process here still waits for a unit"; done <"$s/waiters"
    [[ ! -e $s/unknown ]] || fail "$(head -2 "$s/unknown")"
    ! grep -q $'\e\[31m \|no\e' "$s/err" || fail "it shows an escape sequence of a VM"
    [[ -z $d ]] || ! grep -rqE 'SECRET-TOKEN|JOURNAL-MARK' "$d" || fail "it keeps a secret or a journal: $(grep -rlE 'SECRET-TOKEN|JOURNAL-MARK' "$d")"
    [[ -z $(compgen -G "$s/tmp.*") ]] || fail "it left its temporary directory"
}
# Every VM is as before the run, and nothing of it runs.
healthy() {
    local f
    for f in node.fl-a node.fl-b etcd meta; do [[ $(<"$s/$f") == active ]] || fail "$f is $(<"$s/$f")"; done
    for f in "$s"/cut.*; do [[ ! -e $f ]] || fail "${f##*/} is left"; done
    for f in fl-a fl-b; do [[ $(<"$s/qdisc.$f") == "qdisc noqueue "* ]] || fail "$f is slow"; done
    for f in "$s"/unit.*; do [[ ! -e $f || $(<"$f") != active ]] || fail "${f##*/} runs"; done
}
open_actions() { awk '$1 == "intend" {a[$2 " " $3 " " $4] = 1} $1 == "healed" {delete a[$2 " " $3 " " $4]} END {for (x in a) print x}' "$d/heal-ledger"; }
# ok: the run passed, and left nothing.
ok() {
    exits 0
    sane
    healthy
    said "OK: "
    [[ -z $(open_actions) ]] || fail "open: $(open_actions)"
    [[ ! -e $d/restore.log ]] || fail "it restored"
}
# broken WHAT WHY [KNOB...]: such a run of one round fails for WHY, says no OK, and undoes everything.
broken() {
    what=$1
    fresh "${@:3}"
    chaos ${vars[@]+"${vars[@]}"}
    undone "$2"
}
vars=()
undone() {
    exits 1
    sane
    said "$1"
    unsaid "OK: "
    healthy
    [[ -n $d ]] || { fail "no directory"; return; }
    [[ -z $(open_actions) ]] || fail "open: $(open_actions)"
    unsaid "not undone"
    tail -n 1 "$d/report" | grep -q '^FAILED: ' || fail "the report ends with: $(tail -n 1 "$d/report")"
    ! grep -q '^OK' "$d/report" || fail "the report says OK"
}

# --- Whole runs ---

# The calls that change something, with H for the run, and without what only asks.
steps() {
    sed -E 's/[0-9a-f]{16}([-/][0-9])/H\1/g; s/^(fl-[abw]) start (flaminio-[a-z]+-H-[0-9]+) .*/\1 start \2/' "$s/calls" |
        grep -vE ' (node.sh (list|challenge|device|clock-check)|partition.sh status|history.sh (status|clock|unit-state)|rc|put|poll|ping|identity-mode|health|meta 10.77.0.[0-9] (get|nodes)|systemctl is-active|tc qdisc) ?'
}
part_order() {
    local want
    what="one round"
    fresh "faults=2" ledger
    chaos
    ok
    said "OK: 1 rounds, 2 faults confirmed and healed; 300 operations on 4 blocks are linearizable (seed 1, $d)"
    want="fl-a install
fl-b install
fl-b node.sh detach
fl-a meta 10.77.0.1 attach vol1 fl-a
fl-a node.sh attach
fl-a history.sh prepare chaos-H/1
fl-a start flaminio-history-H-1
fl-a start flaminio-fio-H-1
fl-b partition.sh on
fl-b partition.sh off
fl-w sudo systemctl stop flaminio-meta && sudo systemctl stop flaminio-etcd
fl-w sudo systemctl start flaminio-etcd && sudo systemctl start flaminio-meta
fl-a history.sh unit-kill flaminio-fio-H-1
fl-a chaos.sh kill-node chaos-H/1
fl-a history.sh unit-kill flaminio-history-H-1
fl-a history.sh end chaos-H/1
fl-a history.sh collect chaos-H/1 134217728
fl-a node.sh detach
fl-a meta 10.77.0.1 attach vol1 fl-b
fl-b node.sh attach
fl-b history.sh prepare chaos-H/2
fl-b start flaminio-history-H-2
fl-b start flaminio-fio-H-1
fl-b history.sh unit-kill flaminio-fio-H-1
fl-a node.sh up
fl-b chaos.sh stop-client chaos-H/2
fl-b history.sh unit-kill flaminio-history-H-2
fl-b history.sh end chaos-H/2
fl-b history.sh collect chaos-H/2 134217714
fl-b node.sh detach
fl-a meta 10.77.0.1 attach vol1 fl-a
fl-a node.sh attach
fl-a history.sh prepare chaos-H/3
fl-a start flaminio-history-H-3
fl-a chaos.sh stop-client chaos-H/3
fl-a history.sh unit-kill flaminio-history-H-3
fl-a history.sh end chaos-H/3
fl-a history.sh collect chaos-H/3 134217701"
    [[ $(steps) == "$want" ]] || fail "in another order: $(diff <(echo "$want") <(steps) | head -8)"
    # What each job is given.
    called "^fl-a start flaminio-history-[0-9a-f]{16}-1 DEV=/dev/ublkb3 SEGMENT=1 RUN_NONCE=[0-9a-f]{64} NODE=fl-a BLOCKS=0,2097152,3145728,4128768 MAX_BYTES=134217728$"
    called "^fl-b start flaminio-history-[0-9a-f]{16}-2 DEV=/dev/ublkb4 SEGMENT=2 RUN_NONCE=[0-9a-f]{64} NODE=fl-b BLOCKS=0,2097152,3145728,4128768 MAX_BYTES=134217714$"
    called "^fl-a start flaminio-fio-[0-9a-f]{16}-1 DEV=/dev/ublkb3 SEED=7410 SIZE=16M OFFSET=4096 LOG=/tmp/chaos-[0-9a-f]{16}-1 VERIFY_ONLY=0$"
    called "^fl-b start flaminio-fio-[0-9a-f]{16}-1 DEV=/dev/ublkb4 SEED=7410 SIZE=16M OFFSET=4096 LOG=/tmp/chaos-[0-9a-f]{16}-1 VERIFY_ONLY=1$"
    # The device is asked for as the last thing before each.
    [[ $(grep -vE ' (put|rc|history.sh unit-state) ' "$s/calls" | grep -B1 ' start ' | grep -c 'node.sh device$') == 5 ]] || fail "the device is not asked for just before each start"
    # The caller's FORMAT=1 and binary reach no node.
    { [[ -s $s/env ]] && ! grep -qE 'FORMAT=1|FLAMINIO_IO=/x' "$s/env"; } || fail "the node was started with $(<"$s/env")"
    # Between the last healing and the kill, every ISR is asked for, and answers are counted twice.
    sed -n '/systemctl start flaminio-etcd/,/kill-node/p' "$s/calls" >"$s/between"
    { grep -q ' get vol1' "$s/between" && (($(grep -c 'history.sh status' "$s/between") >= 2)); } || fail "between the last healing and the kill: $(<"$s/between")"

    # A client that ends by itself reads each block a last time: only with every ISR full.
    (($(awk '/node.sh (up|attach)$/ {full = 0} / get vol1$/ {full = 1} /stop-client/ && full {n++} END {print n + 0}' "$s/calls") == 2)) || fail "a last read without a look at the ISRs"

    what="what is kept"
    [[ $(cd "$d" && echo .[!.]* * | sed 's/^\.\[!\.\]\* //') == "faults.log fio.log heal-ledger manifest report seed segment-1 segment-2 segment-3 verdict.json" ]] || fail "$(ls -A "$d")"
    [[ $(python3 -c 'import os, sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "$d") == 0o700 ]] || fail "others can read it"
    [[ $(<"$d/seed") == 1 ]] || fail "the seed"
    [[ $(sed -E 's/ [0-9a-f-]{36} [0-9]+$//' "$d/faults.log" | tr '\n' ';') == "1 partition fl-b injected;1 partition fl-b healed;1 witness fl-w injected;1 witness fl-w healed;1 kill fl-a injected;1 kill fl-a healed;" ]] || fail "$(<"$d/faults.log")"
    [[ $(cut -d' ' -f1-5 "$d/fio.log" | tr '\n' ';') == "1 fl-a load wrote 16;1 fl-b verify wrote 16;" ]] || fail "$(<"$d/fio.log")"
    [[ $(tail -n 1 "$d/report") == OK ]] || fail "the report ends with $(tail -n 1 "$d/report")"
    grep -q "^segment 1 on fl-a: 100 operations, 3 without an answer; killed with 2 writes in flight; 0 errors of a live target$" "$d/report" || fail "$(<"$d/report")"
    ! ls "$s/lab/pki" 2>/dev/null || fail "it made identities"

    what="paths relative to where it is called"
    fresh
    : >"$s/key"
    cd "$s" || exit 1
    chaos LOCAL_STATE_DIR=lab SSH_IDENTITY=key CARGO_TARGET_DIR=relative
    ok
    cd "$t" || exit 1

    what="the builds"
    [[ $(<"$s/builds") == "go GOOS=linux build -trimpath -o $s/lab/bin/flaminio-history ./control/cmd/flaminio-history
go GOOS= build -trimpath -o $s/lab/bin/flaminio-history-here ./control/cmd/flaminio-history
cargo build -q --release -p flaminio-repl --example check_history" ]] || fail "$(<"$s/builds")"
}
part_two() {
    what="two rounds, with a node that is down at first"
    fresh "faults=1"
    echo inactive >"$s/node.fl-b"
    chaos ROUNDS=2 SEED=49
    ok
    [[ $(sed -E 's/ [0-9a-f-]{36} [0-9]+$//' "$d/faults.log" | tr '\n' ';') == "1 witness fl-w injected;1 witness fl-w healed;1 kill fl-a injected;1 kill fl-a healed;2 restart fl-a injected;2 restart fl-a healed;2 kill fl-b injected;2 kill fl-b healed;" ]] ||
        fail "$(<"$d/faults.log")"
    # It ends on fl-a: nothing goes back.
    [[ $(grep -c "attach vol1" "$s/calls") == 3 && $(<"$s/at") == fl-a ]] || fail "attached $(grep -c "attach vol1" "$s/calls") times, at the end on $(<"$s/at")"
    { grep -qx 20 "$s/slept" && grep -qx 10 "$s/slept"; } || fail "it left the faults for $(tr '\n' ' ' <"$s/slept")"
}
part_cap() {
    what="more time than faults"
    # The load ends only by itself, after the last.
    fresh "faults=20" ledger
    chaos
    ok
    said "20 faults in this round: fio goes on without more"
    [[ $(grep -c "^confirmed [rpwd]" "$d/heal-ledger") == 20 ]] || fail "$(grep -c "^confirmed [rpwd]" "$d/heal-ledger") faults"
    # Lines of a round, on which the limit of rounds rests, with the last client's.
    (($(tail -n +2 "$d/heal-ledger" | wc -l) == 72 + 6)) || fail "$(tail -n +2 "$d/heal-ledger" | wc -l) lines in the ledger"
}
part_seed() {
    what="a seed of its own"
    fresh
    chaos SEED=
    ok
    [[ $(<"$d/seed") =~ ^[1-9][0-9]{0,17}$ ]] || fail "the seed $(<"$d/seed")"
    said "(seed $(<"$d/seed"), "
}
# The real client on a file, and the real checker.
part_real() {
    local root=$scripts/..
    what="the real client and checker"
    [[ $(uname -s) == Linux ]] || { echo "chaos-history-test: the real client needs Linux: that run is SKIPPED"; return; }
    fresh ledger
    mkdir "$s/real"
    truncate -s 16G "$s/real/disk"
    dd if=/dev/zero of="$s/real/disk" bs=4096 count=1 oflag=direct conv=notrunc 2>/dev/null ||
        { echo "chaos-history-test: no file with O_DIRECT in $t (set TMPDIR): the run with the real client is SKIPPED"; return; }
    { (cd "$root" && go build -o "$s/real/flaminio-history" ./control/cmd/flaminio-history) &&
        (cd "$root/dataplane" && cargo build -q -p flaminio-repl --example check_history &&
            cp "target/debug/examples/check_history" "$s/real/"); } || { fail "it cannot be built"; return; }
    chaos
    ok
    cat "$s/real/said" 2>/dev/null
    [[ ! -e $s/real/pid ]] || fail "the number of a client that has ended is kept, to be killed"
    [[ $(jq -r '.verdict, (.segments[] | "\(.node) \(.killed) \(.in_flight_at_kill > 0)")' "$d/verdict.json" | tr '\n' ';') == "pass;fl-a true true;fl-b false false;fl-a false false;" ]] ||
        fail "$(head -c 600 "$d/verdict.json")"
}

# --- Refusals ---

# refused WHAT WHY [VAR=VALUE...]: the case, as it is, is refused, and nothing has changed.
refused() {
    local before
    what=$1
    before=$(ls -A "$s/lab/chaos" 2>/dev/null)
    chaos "${@:3}"
    exits 1
    sane
    said "$2"
    [[ -z $(steps) ]] || fail "it changed something: $(steps | head -1)"
    [[ $(ls -A "$s/lab/chaos" 2>/dev/null) == "$before" ]] || fail "it made a directory"
}
part_arguments() {
    local v
    fresh
    for v in 0 1000 01 -1 4x 'a[$(id)]'; do refused "ROUNDS=$v" "ROUNDS must be 1 to 999" "ROUNDS=$v"; done
    for v in 125 999; do refused "ROUNDS=$v" "ROUNDS can be 124 at most" "ROUNDS=$v"; done
    for v in 0 01 1x 1234567890123456789 '1;id'; do refused "SEED=$v" "SEED must be 1 to 18 digits" "SEED=$v"; done
    for v in 'vol1;id' '../x' $'vol1\nx' -x; do refused "VOL=$v" "VOL is not a volume id" "VOL=$v"; done
    for v in pvc- bench- bc- cap- csi-expand- dirty-resync- du17- gray- qos- rebuild- releases- resync- rot16- scrub- smoke- dz18s-; do refused "VOL=${v}1" "is named as a volume of" "VOL=${v}1"; done
    refused "VOL=wbench" "is named as a volume of" VOL=wbench
    for v in 0 4T 4g 1.5G 64K 1048577 '4G x'; do refused "SIZE=$v" "SIZE must be" "SIZE=$v"; done
    [[ ! -s $s/calls ]] || fail "it called $(head -1 "$s/calls")"
    what="an argument"
    rc=0
    world bash "$t/repo/scripts/lab.sh" chaos x >"$s/out" 2>"$s/err" </dev/null || rc=$?
    exits 1
    said "usage: make chaos"
    refused "SIZE=8G" "SIZE=8G reaches the checked block of chunk 32" SIZE=8G
    what="the longest run"
    fresh "do=clock-check|touch \$CASE/began; exit 1"
    chaos ROUNDS=124
    [[ -e $s/began ]] || fail "ROUNDS=124 is refused: $(tail -1 "$s/err")"
}
part_unhealed() {
    local old=run-0000000000000001 nonce
    nonce=$(printf '%064x' 1)
    nonce=0000000000000001${nonce:16}
    fresh
    mkdir -p "$s/lab/chaos/$old"
    echo "flaminio-heal-ledger 1 $nonce" >"$s/lab/chaos/$old/heal-ledger"
    echo "intend delay fl-b" >>"$s/lab/chaos/$old/heal-ledger"
    refused "an open ledger" "make chaos-heal RUN_DIR=$s/lab/chaos/$old"
    [[ ! -s $s/calls ]] || fail "it called $(head -1 "$s/calls")"
    echo "intend reboot fl-b" >>"$s/lab/chaos/$old/heal-ledger"
    refused "a ledger that cannot be read" "the ledger of an earlier run cannot be read: $s/lab/chaos/$old"
    rm "$s/lab/chaos/$old/heal-ledger"
    ln -s /nowhere "$s/lab/chaos/$old/heal-ledger"
    refused "a ledger that is a link" "the ledger of an earlier run cannot be read"
    rm "$s/lab/chaos/$old/heal-ledger"
    printf 'flaminio-heal-ledger 1 %s\nintend delay fl-b\nhealed delay fl-b\n' "$nonce" >"$s/lab/chaos/$old/heal-ledger"
    mkdir "$s/lab/chaos/run-0000000000000002"
    what="an earlier run that is healed, and one without a ledger"
    chaos
    ok
}
# record JQ: the volume's record, changed.
record() { jq "$1" "$t/record" >"$s/record"; }
part_refusals() {
    local vm
    for vm in fl-a fl-b; do
        fresh "fail=$vm node.sh clock-check|clock profile refused"
        refused "a clock that is not admitted" "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        uncalled "node.sh (up|list)"
        fresh "lost=$vm node.sh clock-check"
        refused "a VM that cannot be reached" "$vm cannot be reached: this run changed nothing"
        fresh "say=$vm node.sh list|ok limit 8 vol1 running other running"
        refused "another volume" "$vm must have no volume but vol1"
        fresh "say=$vm node.sh list|ok limit 8 vol1x running"
        refused "a volume whose name begins as it" "$vm must have no volume but vol1"
        fresh "hollow=$vm node.sh list"
        refused "a node that says nothing" "$vm must have no volume but vol1"
    done
    fresh "fail=clock-check|other"
    refused "a clock that cannot be checked" "its clock cannot be checked"
    fresh "say=identity-mode|{\"kvs\":[]}"
    refused "no identity mode" "the store identity mode is not shown to be ACTIVE"
    fresh
    echo inactive >"$s/meta"
    refused "a metadata service that is down" "of fl-w do not both answer"
    fresh cut.fl-b
    refused "a cut that is there" "its overlay link is cut or slow already"
    fresh "qdisc.fl-b=qdisc netem 8001: root"
    refused "a slow link that is there" "its overlay link is cut or slow already"
}
part_volume() {
    local change
    fresh "fail=get vol1"
    refused "no volume" "the record of vol1 cannot be read"
    while IFS='#' read -r change why; do
        fresh
        record "$change"
        refused "$change" "$why"
    done <<'RECORDS'
.volume.id = "vol2"#the record of vol1 cannot be read
.volume.chunkBytes = "1\u001b[31m "#the record of vol1 cannot be read
.volume.chunks |= .[:7]#at least 8 chunks
.volume.chunkBytes = "1048577"#at least 8 chunks
.volume.replicas = 3#must have 2 replicas and a minimum of 1
.volume.minIsr = 2#must have 2 replicas and a minimum of 1
.volume.chunks[0].replicas = ["fl-a", "fl-c"]#its chunks 0,32,48,63 on fl-a and fl-b
.volume.chunks[32].replicas = ["fl-a"]#its chunks 0,32,48,63 on fl-a and fl-b
.volume.chunks[48].replicas = ["fl-c", "fl-b"]#its chunks 0,32,48,63 on fl-a and fl-b
.volume.chunks[63].replicaRefs = [{node: "fl-a"}, {node: "fl-c"}]#its chunks 0,32,48,63 on fl-a and fl-b
RECORDS
    fresh no-go
    refused "no client" "cannot be built"
    fresh no-cargo
    refused "no checker" "cannot be built"
    what="8 chunks"
    fresh
    record '.volume.chunks |= .[:8] | .volume.chunkBytes = "8388608"'
    refused "8 small chunks" "SIZE=32M reaches" SIZE=32M
    fresh
    record '.volume.chunks |= .[:8] | .volume.chunkBytes = "8388608"'
    chaos
    ok
    called "BLOCKS=0,8192,12288,14336 "
}

# --- Failures ---

part_faults() {
    local kind vm seed call heal
    # Seeds whose first fault is that.
    while IFS='|' read -r kind vm seed call heal; do
        vars=("SEED=$seed")
        broken "$kind cannot be made" "$kind on $vm is not confirmed in effect" "fail=$call|x" "once=fail"
        broken "$kind does not heal at first" "$kind on $vm is not confirmed healed" "hollow=$heal" "once=hollow"
    done <<'KINDS'
partition|fl-b|1|partition.sh on|partition.sh off
witness|fl-w|49|systemctl stop|systemctl start flaminio-etcd
delay|fl-b|999999999999999999|slow on|slow off
restart|fl-b|16|node.sh down|fl-b node.sh up
KINDS
    vars=()
    broken "a healing that succeeds the second time" "partition on fl-b is not confirmed in effect" \
        "do=partition.sh on|touch \$CASE/cut.fl-b; echo 'partition.sh off' >\$CASE/hollow; echo hollow >\$CASE/once; return 1"
}
part_kill() {
    broken "a kill that is refused" "the kill of fl-a is not confirmed, or had no write in flight" "fail=kill-node"
    broken "a kill that does nothing" "the kill of fl-a is not confirmed" "hollow=kill-node"
    broken "a client that ends before its SIGKILL" "ended by itself, before its SIGKILL" "then=kill-node|for f in \$CASE/unit.fl-a.flaminio-history-*; do echo 1 >\"\$CASE/rc.\${f#\$CASE/unit.}\"; done"
    broken "a client that outlives its SIGKILL" "still runs after its SIGKILL" "hollow=unit-kill flaminio-history" "once=hollow"
    broken "a stalled device" "a stalled device" hurry "do=unit-kill flaminio-fio|touch \$CASE/stalled"
    uncalled "kill-node"
    broken "an ISR that is not full" "not every ISR of vol1 is full after 900 s" hurry "do=unit-kill flaminio-fio|jq '.volume.chunks[5].isr = [\"fl-a\"]' \$CASE/../record >\$CASE/record"
    uncalled "kill-node"
    broken "a node that does not come back at first" "the node of fl-a is not confirmed to run again" "hollow=fl-a node.sh up" "once=hollow"
}
part_client() {
    broken "a shell that ends with another status" "undone, each step confirmed" dies
    broken "no directory" "no directory for segment 1" "fail=prepare"
    broken "a client that never answers" "the client of segment 1 gets no answers" stalled hurry
    broken "a client that is not started" "is not shown to run" hurry "lost=start flaminio-history"
    broken "a client whose start loses its answer" "" "late=start flaminio-history" "once=late"
    broken "a client that ends in the load" "the client on fl-a ended by itself" "do=partition.sh off|for f in \$CASE/unit.fl-a.flaminio-history-*; do echo inactive >\$f; echo 1 >\"\$CASE/rc.\${f#\$CASE/unit.}\"; done; command sleep 0.5"
    broken "a client that fails at its end" "the client of segment 2 failed" "do=stop-client|client_rc=1"
    broken "a client that does not end" "did not end within 45 s" hurry "hollow=stop-client"
    called "unit-kill flaminio-history-[0-9a-f]{16}-2"
    broken "a client that cannot be told to stop" "cannot be told to stop" "fail=stop-client"
    broken "a segment that cannot be ended" "segment 1 cannot be ended" "fail=history.sh end|x" "once=fail"
    [[ -s $d/segment-1 && -e $s/end.1 ]] || fail "its history is not kept, with its End"
}
part_collect() {
    local f
    broken "a history of nothing" "the history of segment 1 cannot be fetched" "hollow=collect"
    said "fl-a has it in ~/.flaminio-lab/chaos-${d##*run-}/1"
    broken "a history whose connection is lost" "the history of segment 1 cannot be fetched" "late=collect" "once=late"
    # Fetched again, once all is undone.
    [[ $(<"$d/segment-1") == "1 fl-a killed" ]] || fail "it is not kept"
    broken "a history one byte too long" "the history of segment 1 cannot be fetched" "say=collect|\$(x)" "do=collect|head -c 134217729 /dev/zero; return 0"
    for f in "$d"/segment-* "$d"/part-*; do [[ ! -e $f ]] || fail "it keeps ${f##*/}"; done
    what="a history of just what is allowed"
    fresh "do=collect chaos-[0-9a-f]+/1 |printf '1 fl-a killed'; head -c 134217715 /dev/zero; return 0"
    chaos
    exits 1
    said "the histories have no room for another segment"
    healthy
}
part_fio() {
    broken "fio fails" "fio on fl-a (load) failed" fio-fails.fl-a
    broken "fio has errors" "fio on fl-a (load) failed" "fio-says=  wrote 16 MiB, verified 16 MiB, errors 5; p99 write 12 ns, read 3 ns"
    broken "fio verifies less" "fio on fl-a (load) failed" "fio-says=  wrote 16 MiB, verified 15 MiB, errors 0; p99 write 12 ns, read 3 ns"
    broken "fio writes less" "fio on fl-a (load) failed" "fio-says=  wrote 15 MiB, verified 16 MiB, errors 0; p99 write 12 ns, read 3 ns"
    broken "fio's line with more in it" "fio on fl-a (load) failed" $'fio-says=  wrote 16 MiB, verified 16 MiB, errors 0; p99 write 12 ns, read 3 ns\e[31m '
    broken "fio says nothing" "fio on fl-a (load) failed" "fio-says= "
    broken "the verification fails" "fio on fl-b (verify) failed" fio-fails.fl-b
    broken "fio is not started" "fio is not shown to run on fl-a" hurry "lost=start flaminio-fio"
    broken "fio is killed" "fio on fl-a (load) failed" "do=partition.sh off|for f in \$CASE/unit.fl-a.flaminio-fio-*; do echo failed >\$f; done"
    broken "fio without a fault" "fio ended before the first fault" "faults=0"
    called "partition.sh on"
    broken "fio that fails under the first fault" "fio on fl-a (load) failed" "faults=0" fio-fails.fl-a
    broken "fio of which nobody knows whether it has ended" "fio is not shown to run during its first fault" "lost=rc flaminio-fio"
    what="a verification that writes nothing"
    fresh "do=^fl-b poll flaminio-fio|echo '  wrote 0 MiB, verified 16 MiB, errors 0; p99 write 0 ns, read 3 ns' >\$CASE/fio-says"
    chaos
    ok
}
part_device() {
    broken "another device before the first client" "fl-a does not say that it serves vol1" "say=node.sh device|/dev/sda"
    uncalled " start "
    broken "a device with more behind it" "fl-a does not say that it serves vol1" "say=node.sh device|/dev/ublkb3\n/dev/ublkb4"
    broken "no device before fio" "fl-a does not say that it serves vol1" "do=node.sh device|[[ ! -e \$CASE/seen ]] || return 1; touch \$CASE/seen"
    uncalled " start flaminio-fio"
    broken "no device before the next client" "fl-b does not say that it serves vol1" "fail=^fl-b node.sh device"
    uncalled "^fl-b start "
    broken "a chunk that moves" "are not on fl-a and fl-b, where the faults are" "do=start flaminio-history|jq '.volume.chunks[48].replicas = [\"fl-a\", \"fl-c\"] | .volume.chunks[48].isr = [\"fl-a\", \"fl-c\"]' \$CASE/../record >\$CASE/record"
    uncalled "start flaminio-fio"
    broken "an attach that fails" "vol1 cannot be attached on fl-a" "fail=node.sh attach|JOURNAL-MARK"
    broken "a tool that cannot be copied" "flaminio-history cannot be copied there" "fail=fl-b install"
    broken "a clock that is no clock" "fl-a does not tell its time" "say=history.sh clock|now\e[31m "
}

# What the checker says, and what the run makes of it.
# judged WHAT WHY PYTHON [FILE...]: the script's own `check`, on what a run that passed has kept. It fails for WHY.
judged() {
    what=$1
    rm -rf "${s:?}/lab" "${s:?}/err"
    cp -R "$s.kept" "$s/lab"
    rm "$d/manifest" "$d/verdict.json" "$d/report"
    printf '%s\n' "$3" >"$s/verdict"
    rc=0
    world bash "$t/repo/scripts/checks/only-check.sh" "$d" >"$s/out" 2>"$s/err" </dev/null || rc=$?
    exits 1
    said "$2"
    ! grep -q $'\e\[31m ' "$s/err" || fail "it shows an escape sequence"
    unsaid "PASSED"
    [[ -s $d/verdict.json && -s $d/segment-3 && -s $d/manifest ]] || fail "it does not keep the evidence"
}
# The run that `judged` works on, which passes there unless something is changed.
kept_run() {
    what="a run that passes"
    fresh
    chaos
    ok
    cp -R "$s/lab" "$s.kept"
    rm "$d/manifest" "$d/verdict.json" "$d/report"
    rc=0
    world bash "$t/repo/scripts/checks/only-check.sh" "$d" >"$s/out" 2>"$s/err" </dev/null || rc=$?
    exits 0
    said "PASSED 300 1"
}
part_verdict() {
    kept_run
    judged "undecided" "undecided: too?long" 'v["verdict"], v["reason"], code = "undecided", "too\nlong", 2'
    judged "a pass that exits 1" "no verdict: the checker ended with 1" 'code = 1'
    judged "a violation that exits 0" "no verdict: the checker ended with 0" 'v["verdict"], v["violation"] = "violation", {"kind": "lost_write", "block": 0, "operations": []}'
    judged "a checker that crashes" "no verdict: the checker ended with 101" 'code = 101'
    judged "no JSON" "no verdict: the checker ended with 0" 'text = "pass"'
    judged "another version" "no verdict" 'v["version"] = 2'
    judged "a pass with a reason" "no verdict" 'v["reason"] = "x"'
    judged "a pass with a violation" "no verdict" 'v["violation"] = {}'
}
part_verdict2() {
    kept_run
    judged "no write in flight" "segment 1: no write was in flight at the kill" 'segments[0]["in_flight_at_kill"] = 0'
    judged "an error of a live target" "segment 2: 1 operations failed while the target was alive" 'segments[1]["live_target_errors"] = [{}]'
    judged "a kill that is not in the history" "the segments are not the 3 of this run" 'segments[0]["killed"], segments[0]["in_flight_at_kill"] = False, 0'
    judged "a kill too many" "the segments are not the 3 of this run" 'segments[1]["killed"], segments[1]["in_flight_at_kill"] = True, 1'
    judged "a last segment that was killed" "the segments are not the 3 of this run" 'segments[2]["killed"], segments[2]["in_flight_at_kill"] = True, 1'
    judged "a segment that is missing" "the segments are not the 3 of this run" 'del segments[2]'
    judged "a segment of another node" "the segments are not the 3 of this run" 'segments[1]["node"] = "fl-a"'
    judged "a segment without operations" "segment 3: no operation" 'segments[2]["operations"] = 0'
    # Such a run fails as any other.
    broken "a run that is undecided" "undecided: x" 'verdict=v["verdict"], v["reason"], code = "undecided", "x", 2'
    [[ -s $d/verdict.json && -s $d/segment-3 && -s $d/manifest ]] || fail "it does not keep the evidence"
    broken "a seal that fails" "undecided: the histories cannot be sealed" no-seal
    [[ ! -e $d/verdict.json ]] || fail "it checked"
    broken "too much that is kept" "the kept files are too large" 'verdict=v["x"] = "x" * (8 << 20)'
    grep -q "^FAILED: the kept files, without the histories, are more than 8388608 bytes" "$d/report" || fail "the report does not say so"
    [[ -s $d/verdict.json ]] || fail "it is not kept"
}
part_violation() {
    broken "a violation" "violation: lost_write in block 2097152" 'verdict=
marks = [l.split() for l in open(where + "/faults.log")]
cut = [int(m[5]) for m in marks if m[1] == "partition"]
op = {"segment": 1, "op_id": 7, "kind": "write", "value_id": 9, "invoke": cut[0] + 1, "return": None, "result": None}
v["verdict"], code = "violation", 1
v["violation"] = {"kind": "lost_write", "block": 2097152, "operations": [op, dict(op, op_id=8, kind="read", invoke=1, **{"return": 2, "result": 0}), dict(op, segment=2, op_id=10)]}'
    said "  segment 1: write 7, value 9, invoked at "
    grep -qE "^  segment 1: write 7, .*, no answer; during round 1: partition on fl-b; during round 1: kill on fl-a$" "$d/report" || fail "$(<"$d/report")"
    grep -qE "^  segment 1: read 8, value 9, invoked at 1, answered at 2 with 0$" "$d/report" || fail "$(<"$d/report")"
    grep -qE "^  segment 2: write 10, .*, no answer$" "$d/report" || fail "$(<"$d/report")"
    [[ -s $d/verdict.json && -s $d/segment-3 && -s $d/manifest ]] || fail "it does not keep the evidence"
    kept_run
    judged "a violation of no kind" "no verdict" 'v["verdict"], code, v["violation"] = "violation", 1, {"kind": "\u001b[31m x", "block": 1, "operations": []}'
    # The logs are evidence, too.
    judged "a fault that is not logged" "not every fault and its kill are logged" 'open(where + "/faults.log", "w").write("")'
    judged "a healing that is not logged" "not every fault and its kill are logged" 'p = where + "/faults.log"; l = open(p).readlines(); l.remove([x for x in l if "healed" in x][0]); open(p, "w").writelines(l)'
    judged "a healing that is logged as a fault" "not every fault and its kill are logged" 'p = where + "/faults.log"; l = open(p).read(); open(p, "w").write(l.replace("healed", "injected", 1))'
    judged "a fio job that is not logged" "fio is not logged as verified on both nodes" 'open(where + "/fio.log", "w").write("")'
    judged "a log with another line" "faults.log cannot be read" 'open(where + "/faults.log", "a").write("x\n")'
    broken "an action that is still open" "the ledger shows something that is not healed" 'verdict=open(where + "/heal-ledger", "a").write("intend delay fl-b\n")'
}

# --- However it ends ---

part_kept() {
    what="a node whose start fails, with its journal"
    fresh "fail=^fl-a node.sh up|JOURNAL-MARK"
    chaos
    exits 1
    sane
    said "not undone: kill on fl-a: make chaos-heal RUN_DIR=$d"
    unsaid "OK: "
    unsaid "undone, each step"
    unsaid "JOURNAL-MARK"
    grep -q "journalctl" "$d/restore.log" || fail "restore.log does not say where the log is"
    rm "${s:?}/fail"
    heal
    exits 0
    healthy
    what="no VM can be reached any more"
    fresh "do=partition.sh on|echo . >\$CASE/lost"
    chaos
    exits 1
    sane
    said "not undone: partition on fl-b: make chaos-heal RUN_DIR=$d"
    said "not undone: client on fl-a: make chaos-heal RUN_DIR=$d"
    said "not undone: fio on fl-a: make chaos-heal RUN_DIR=$d"
    said "the history of segment 1 is not here"
}
# ended WHAT KNOB...: a run that is cut short there undoes everything.
ended() {
    what=$1
    fresh "${@:2}"
    chaos
    undone "undone, each step confirmed"
    [[ ! -e $s/signal ]] || fail "the case: no signal came"
}
part_signals() {
    ended "HUP while the tool is copied" "signal=install|HUP"
    ended "TERM at the first attach" "signal=attach vol1|TERM"
    ended "INT as the client starts" "signal=start flaminio-history|INT"
    ended "TERM as fio starts" "signal=start flaminio-fio|TERM"
    ended "TERM as fio starts, which its VM does 8 s later" "signal=start flaminio-fio|TERM" "later=start flaminio-fio"
    [[ ! -e $s/due ]] || fail "the undoing was over before fio started"
    called "unit-kill flaminio-fio"
}
part_signals2() {
    ended "INT in a fault" "signal=partition.sh on|INT"
    ended "HUP in a healing" "signal=partition.sh off|HUP"
    ended "TERM at the kill" ledger "signal=kill-node|TERM"
    [[ $(<"$d/segment-1") == "1 fl-a killed" ]] || fail "the history is not fetched"
    ended "INT as the history is ended" "signal=history.sh end|INT"
}
part_signals3() {
    ended "TERM as the history is fetched" "signal=collect|TERM"
    ended "HUP at the failover" "signal=attach vol1 fl-b|HUP"
    ended "INT as the killed node starts" "signal=fl-a node.sh up|INT"
    ended "TERM as the last client stops" "signal=stop-client chaos-[0-9a-f]+/3|TERM"
    ended "more signals during the undoing" "fail=kill-node" "signal=fl-a node.sh up|INT TERM HUP PIPE"
    (($(grep -c "undoing what it did" "$s/err") == 1)) || fail "it began again"
}
part_terminal() {
    what="a full disk"
    fresh "do=partition.sh on|touch \$CASE/no-sync; ln -s /dev/full \$CASE/lab/chaos/run-*/restore.log 2>/dev/null || ln -s /dev/full \$(echo \$CASE/lab/chaos/run-*)/restore.log"
    [[ -e /dev/full ]] || return
    chaos
    exits 1
    sane
    healthy
    said "not undone: partition on fl-b"
    rm "${s:?}/no-sync" "${s:?}/do" "${d:?}/restore.log"
    heal
    exits 0
    [[ -z $(open_actions) ]] || fail "open: $(open_actions)"

    what="a log of the undoing that cannot be opened"
    fresh "do=partition.sh on|mkdir \$(echo \$CASE/lab/chaos/run-*)/restore.log; return 1"
    chaos
    exits 1
    sane
    healthy
    ! grep -q "Is a directory" "$s/err" || fail "it says what the shell says"
    [[ -d $d/restore.log && -z $(open_actions) ]] || fail "open: $(open_actions)"

    what="a closed terminal"
    fresh "unread=kill-node" "signal=kill-node|HUP PIPE"
    mkfifo "$s/terminal"
    cat "$s/terminal" >/dev/null &
    echo $! >"$s/reader"
    rc=0
    # In a shell of its own: this one's notice of the killed reader would go to the closed terminal, too, and end it.
    { (world bash "$t/repo/scripts/checks/chaos.sh" >"$s/terminal" 2>&1 </dev/null) || rc=$?; } 2>/dev/null
    : >"$s/err"
    found
    exits 1
    sane
    [[ ! -e $s/unread && ! -e $s/signal ]] || fail "the case: the terminal was not closed"
    healthy
    [[ -z $(open_actions) ]] || fail "open: $(open_actions)"
    [[ -s $d/segment-1 ]] || fail "the history is not fetched"
}
# A VM that never answers.
part_hang() {
    local repo=$t/repo2 pid
    cp -R "$t/repo" "$repo"
    # Its longest wait, for a history, at a hundredth.
    sed 's/for_at_most 900 /for_at_most 9 /' "$t/repo/scripts/checks/chaos.sh" >"$repo/scripts/checks/chaos.sh"
    broken "the device is never told" "fl-a does not say that it serves vol1" "hang=node.sh device" "once=hang" impatient
    broken "a history that never comes" "the history of segment 1 cannot be fetched" "hang=collect" "once=hang" "do=collect|:"
    while read -r pid; do ! kill -0 "$pid" 2>/dev/null || fail "the call goes on here"; done <"$s/hung"
    fresh "hang=fl-b node.sh clock-check" impatient
    refused "a VM that never answers" "fl-b cannot be reached: this run changed nothing"
}

# A VM that answers the start of a unit with errors, more than any run needs. The connection then stays open.
flood() { # UNIT
    fresh "${@:2}" "then=start flaminio-$1|head -c 20000000 /dev/zero | tr '\\0' x >&2; cat \$TMPDIR/tmp.*/${1/history/client}* | wc -c >>\$CASE/sizes; while [[ -e \$CASE ]]; do command sleep 0.2; done"
    # Should the run not bound it: this test's own.
    (ulimit -f 40000; chaos; echo "$rc" >"$s/rc")
    rc=$(<"$s/rc")
    found
    [[ -s $s/sizes ]] || fail "the case: no errors were shown"
    while read -r size; do ((size <= 65536)) || fail "$size bytes of the VM are in a file here"; done <"$s/sizes"
}
part_flood() {
    local size
    what="a client's start that shows errors without end"
    flood history
    ok
    # Nor does fio itself end.
    what="fio's start that shows errors without end"
    flood fio hurry flooding "faults=99"
    undone "fio on fl-a has not ended after 1804 s"
    what="a warning of ssh before fio's result"
    fresh "do=start flaminio-|echo \"Warning: Permanently added 'fl' (ED25519) to the list of known hosts.\" >&2"
    chaos
    ok
    broken "a failure while a client's start goes on" "the kill of fl-a is not confirmed" "fail=kill-node" \
        "then=start flaminio-history|while [[ -e \$CASE ]]; do command sleep 0.2; done"
    broken "a client's start that never ends" "the client of segment 1 is not shown to run" hurry "hang=start flaminio-history"
    broken "fio's start that never ends" "fio is not shown to run on fl-a" hurry "hang=start flaminio-fio"
}
# A process that waited here has ended, and another one, not of this run, has its number.
part_foreign() {
    local other
    command sleep 600 &
    other=$!
    broken "the client's waiter is gone" "the client on fl-a ended by itself" "foreign=client_pid $other"
    kill -0 "$other" 2>/dev/null || fail "another process was ended"
    broken "fio's waiter is gone" "fio on fl-a (load) failed" "foreign=load_pid $other"
    kill -0 "$other" 2>/dev/null || fail "another process was ended"

    what="end_tree"
    fresh
    world bash "$t/repo/scripts/checks/only-ends.sh" "$other" >"$s/out" 2>"$s/err" </dev/null || fail "$(tail -n 3 "$s/err")"
    kill -0 "$other" 2>/dev/null || fail "another process was ended"
    [[ $(<"$s/out") == "TERM EXIT " ]] || fail "it ended early: $(<"$s/out") $(tail -n 3 "$s/err")"
    kill "$other"
}

# At the same time, each with cases of its own. PARTS: only these.
for part in ${PARTS:-real order two cap seed arguments unhealed refusals volume faults kill client collect fio device verdict verdict2 violation kept signals signals2 signals3 terminal hang flood foreign}; do
    (trap - EXIT HUP INT TERM; "part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do
    wait "$pid" || {
        rc=$? failed=1
        ((rc == 1)) || echo "FAIL: a part ended with $rc"
    }
done
pids=()
[[ ! -e $t/real ]] || { echo "FAIL: a real command was called: $(head -1 "$t/real")"; failed=1; }
((failed == 0)) || exit 1
echo "chaos-history-test: ok"
