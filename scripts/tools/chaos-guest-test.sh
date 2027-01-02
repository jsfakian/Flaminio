#!/usr/bin/env bash
# Checks the guest scripts of the chaos run offline (docs/issues/49, S9, S11, S13, S15): scripts/guest/chaos.sh,
# scripts/guest/history.sh, and run_detached of scripts/lib.sh with a unit's name. The scripts run whole, with sudo, tc,
# systemctl, systemd-run, stat, the client and the time faked. The Python that sends the signals runs with /proc and the
# pidfd faked, and once (Linux) for real, on processes of this test. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "chaos-guest-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v python3 >/dev/null || {
    echo "chaos-guest-test: needs python3"
    exit 1
}
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# With no link in it, as the scripts want their directories.
t=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "${t:?}"' EXIT
unset DEV SEGMENT RUN_NONCE NODE BLOCKS MAX_BYTES DETACHED_UNIT ENV_VARS LOCAL_STATE_DIR AS_ROOT
python=$(python3 -c 'import os, sys; print(os.path.realpath(sys.executable))')
failed=0 n=0 part="" what="" s="" dir="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

# --- The fakes ---

mkdir -p "$t/bin"
stub() {
    printf '#!/usr/bin/env bash\n: "${STATE:?}"\nnote() { echo "${AS_ROOT:-}$*" >>"$STATE/calls"; }\n%s\n' "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
stub sudo 'AS_ROOT="sudo " exec "$@"'
stub sleep 'echo "$1" >>"$STATE/slept"
# The client answers after so many of them.
[[ ! -e $STATE/ready-after ]] || (($(wc -l <"$STATE/slept") != $(<"$STATE/ready-after"))) || : >"$HOME/.flaminio-lab/$(<"$STATE/seg")/kill-ready"'
stub mkdir 'note "mkdir $*"; exec '"$(command -v mkdir)"' "$@"'
stub head 'note "head $*"; exec '"$(command -v head)"' "$@"'
stub realpath '[[ $1 == -e && $2 == -- ]] && exec '"$(printf %q "$python")"' -I -c "import os, sys
try: os.stat(sys.argv[1])
except OSError as e: sys.exit(str(e))
print(os.path.realpath(sys.argv[1]))" "$3"'
stub stat '[[ $1 == -c && $2 == %F:%u && $3 == -- && $# == 4 ]] || exit 9
if [[ -L $4 ]]; then kind="symbolic link"; elif [[ -p $4 ]]; then kind=fifo; elif [[ ! -f $4 ]]; then exit 1
elif [[ -s $4 ]]; then kind="regular file"; else kind="regular empty file"; fi
owner=0
[[ ! -e $STATE/owner.${4##*/} ]] || owner=$(<"$STATE/owner.${4##*/}")
echo "$kind:$owner"'
# A unit has a state for each time that it is asked, and keeps the last.
stub systemctl 'note "systemctl $*"
f=$STATE/unit.${*: -1}
case "$1 $2" in
    "show --property=MainPID") cat "$STATE/main-pid" ;;
    "is-active "*)
        [[ ! -e $STATE/no-bus ]] || exit 1
        # It ends just now, with its exit code.
        [[ ! -e $STATE/ends-now ]] || echo 0 >"$HOME/.flaminio-lab/$2.rc"
        [[ -e $f ]] || { echo inactive; exit 3; }
        read -r word <"$f"
        [[ $(wc -l <"$f") -lt 2 ]] || { tail -n +2 "$f" >"$f.new"; mv "$f.new" "$f"; }
        echo "$word"
        [[ $word == active ]] || exit 3 ;;
    "kill --signal=KILL") [[ -e $f ]] || exit 1; [[ -e $STATE/stubborn ]] || printf "%s\n" active deactivating failed >"$f" ;;
    "reset-failed "*) [[ $(<"$f") == failed ]] || exit 1; echo inactive >"$f" ;;
    "stop "*) exit 5 ;;
    *) exit 9 ;;
esac'
# As the real one (point 21 of the decisions): a handle that is not the root qdisc is refused.
stub tc 'note "tc $*"
now=$(<"$STATE/qdisc")
case "$*" in
    "qdisc del dev wg0 root handle 49:") [[ $now == *" 49: "* ]] || { echo "Error: Invalid handle." >&2; exit 2; }; echo "qdisc noqueue 0: root" >"$STATE/qdisc" ;;
    "qdisc del dev wg0 root") echo "qdisc noqueue 0: root" >"$STATE/qdisc" ;;
    "qdisc show dev wg0") echo "$now" ;;
    "qdisc add dev wg0 root handle 49: netem delay 100ms") [[ $now == "qdisc noqueue "* ]] || { echo "Error: Exclusivity flag on, cannot modify." >&2; exit 2; }; echo "qdisc netem 49: root" >"$STATE/qdisc" ;;
    *) exit 9 ;;
esac'
# The timer of a fault is only written down. A job runs at once, or is killed before it ends.
stub systemd-run 'for arg; do case $arg in --unit=*) unit=${arg#*=} ;; --on-active=*) timer=1 ;; esac; done
note "systemd-run $unit"
[[ ! -e $STATE/no-start ]] || exit 1
while [[ $1 == --* ]]; do shift; done
if [[ -n ${timer:-} ]]; then printf "%q " "$@" >"$STATE/timer"; exit; fi
if [[ -e $STATE/job-dies ]]; then printf "one\ntwo" >"$HOME/.flaminio-lab/$unit.log"; printf "%s\n" active failed >"$STATE/unit.$unit"
elif [[ -e $STATE/ends-now ]]; then : >"$HOME/.flaminio-lab/$unit.log"
else "$@"; fi'
cat >"$t/client" <<'STUB'
#!/usr/bin/env bash
echo "${AS_ROOT:-}$0 $*" >>"$STATE/calls"
case $1 in
    kill-at)
        [[ ! -e $STATE/no-kill ]] || { echo "kill-at: no write in flight" >&2; exit 1; }
        [[ -e $STATE/survives ]] || printf '%s\n' active deactivating failed >"$STATE/unit.flaminio-node"
        cat "$STATE/mark" ;;
    status) echo 12 ;;
    clock) echo "0a1b2c3d-0000-4000-8000-000000000001 5" ;;
esac
STUB
# The Python of chaos.sh, on a fake process: files of STATE say what /proc has. With `real`, only the files' owner is fake.
stub python3 '[[ $1 == -I && $2 == -c ]] || exit 9
note "python3 ${*:4}"
exec '"$(printf %q "$python")"' -I "'"$t"'/prelude.py" "${@:3}"'
cat >"$t/prelude.py" <<'PY'
import builtins, io, os, signal, sys
from types import SimpleNamespace
state = os.environ["STATE"]
code, sys.argv = sys.argv[1], ["-c"] + sys.argv[2:]
names, real_open, real_fstat, file = {}, os.open, os.fstat, builtins.open
def knob(name):
    try:
        with file(state + "/" + name) as f:
            return f.read().strip()
    except FileNotFoundError:
        return None
def note(text):
    with file(state + "/calls", "a") as f:
        f.write(text + "\n")
def fake_open(path, *rest):
    fd = real_open(path, *rest)
    names[fd] = os.path.basename(path)
    return fd
def fake_fstat(fd):
    s = real_fstat(fd)
    return SimpleNamespace(st_mode=s.st_mode, st_dev=s.st_dev, st_ino=s.st_ino, st_uid=int(knob("owner." + names[fd]) or 0))
def pidfd_open(pid):
    note(f"pidfd_open {pid}")
    if knob("dead") is not None:
        raise ProcessLookupError(3, "No such process")
    return pid + 9000000
def readlink(path):
    note(f"readlink {path}")
    return knob("exe")
def fake_file(path, *rest):
    if path != "/proc/locks":
        return file(path, *rest)
    note("read /proc/locks")
    s = os.stat(sys.argv[1] + "/history")
    return io.StringIO(knob("locks").replace("FILE", f"{os.major(s.st_dev):02x}:{os.minor(s.st_dev):02x}:{s.st_ino}") + "\n")
def send(fd, number):
    if knob("gone") is not None:
        raise ProcessLookupError(3, "No such process")
    note(f"signal {signal.Signals(number).name} {fd - 9000000}")
    ready = sys.argv[1] + "/kill-ready"
    if knob("ready") == "file":
        file(ready, "x").close()
    elif knob("ready") == "link":
        os.symlink(sys.argv[1] + "/history", ready)
os.open, os.fstat = fake_open, fake_fstat
if knob("real") is None:
    # A fake process id may be some real process of this machine: no way to signal it is left.
    os.kill = os.killpg = os.system = lambda *what: note(f"signal by id {what}")
    os.pidfd_open, os.readlink, builtins.open, signal.pidfd_send_signal = pidfd_open, readlink, fake_file, send
exec(code, {"__name__": "__main__"})
PY

h=0123456789abcdef seg=chaos-0123456789abcdef/3
mark="0a1b2c3d-0000-4000-8000-000000000001 123456 123789"
# fresh KNOB...: a new VM, with the client of a segment and a node. KNOB is a file of the state, KNOB=TEXT one with that text.
fresh() {
    local knob
    n=$((n + 1)) s=$t/$part$n
    dir=$s/home/.flaminio-lab/$seg
    mkdir -p "$dir" "$s/home/flaminio/dataplane/target/release"
    touch "$s/calls" "$s/slept" "$s/home/flaminio/dataplane/target/release/flaminio-io"
    cp "$t/client" "$s/home/flaminio-history"
    chmod +x "$s/home/flaminio-history"
    echo "a history" >"$dir/history"
    echo 4321 >"$dir/client-pid"
    echo "$seg" >"$s/seg"
    echo "$s/home/flaminio-history" >"$s/exe"
    printf '%s\n' "1: POSIX  ADVISORY  WRITE 77 08:02:5 0 EOF" "2: FLOCK  ADVISORY  WRITE 4321 FILE 0 EOF" >"$s/locks"
    echo file >"$s/ready"
    echo 888 >"$s/main-pid"
    echo active >"$s/unit.flaminio-node"
    echo "$mark" >"$s/mark"
    echo "qdisc noqueue 0: root" >"$s/qdisc"
    for knob; do if [[ $knob == *=* ]]; then printf '%s\n' "${knob#*=}"; fi >"$s/${knob%%=*}"; done
}
# guest WANT-RC SCRIPT ARGS...: the script as run_on_vm runs it. More environment is in `with`.
with=()
guest() {
    local want=$1 script=$2
    shift 2
    what="$script $(printf '%q ' "$@")${with[*]+with ${with[*]}}"
    rc=0
    cat "$scripts/guest/common.sh" "$scripts/guest/$script" >"$s/script"
    env "STATE=$s" "HOME=$s/home" "PATH=$t/bin:$PATH" ${with[@]+"${with[@]}"} timeout 60 bash "$s/script" "$@" >"$s/out" 2>"$s/err" </dev/null || rc=$?
    [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -3 "$s/err")"
}
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -3 "$s/err")"; }
# calls TEXT: just these, in that order, one a line; ~ is the home directory.
calls() {
    local got
    got=$(sed "s|$s/home|~|g" "$s/calls")
    [[ $got == "$1" ]] || fail "it called: $got"
}
printed() { [[ $(<"$s/out") == "$1" ]] || fail "it printed: $(<"$s/out")"; }
unkilled() { ! grep -qE "kill-at|systemctl (kill|reset)" "$s/calls" || fail "it went on to the kill"; }
unhurt() {
    ! grep -q "^signal" "$s/calls" || fail "it sent: $(grep -m1 "^signal" "$s/calls")"
    unkilled
}
unmarked() { [[ ! -e $dir/kill-mark ]] || fail "a kill-mark without a kill: $(<"$dir/kill-mark")"; }

bad_segments=("" / . .. "chaos-$h" "chaos-$h/" "chaos-$h/0" "chaos-$h/03" "chaos-$h/12345" "chaos-$h/3/" "chaos-$h/3/.." "chaos-$h/../3" "../chaos-$h/3"
    "/chaos-$h/3" "chaos-$h/3 " " chaos-$h/3" "chaos-$h/3;id" "chaos-$h/\$(id)" "chaos-$h/3"$'\n' $'x\n'"chaos-$h/3" "chaos-${h%f}F/3" "chaos-${h}0/3"
    "chaos-${h%f}/3" "chaos-$h//3" "chaos-$h/*" "run-$h/3")
nonce=$h$h$h$h
run_env=(DEV=/dev/ublkb7 SEGMENT=3 "RUN_NONCE=$nonce" NODE=fl-a "BLOCKS=0,2097152,3145728,4128768" MAX_BYTES=134217728)

# --- chaos.sh: the kill helper and stop-client ---

# The pidfd before the checks, and the signal after them.
signalled() { # SIGNAL
    echo "sudo python3 ~/.flaminio-lab/$seg ~/flaminio-history $1
pidfd_open 4321
readlink /proc/4321/exe
read /proc/locks
signal $1 4321"
}
part_kill() {
    local knob
    # Today's form: today's calls, whatever the client is.
    fresh
    guest 0 chaos.sh kill-node
    calls "sudo systemctl kill --signal=KILL flaminio-node
sudo systemctl reset-failed flaminio-node"
    [[ $(<"$s/slept") == 1 ]] || fail "it slept: $(<"$s/slept")"
    fresh
    rm "${s:?}/unit.flaminio-node"
    guest 0 chaos.sh kill-node

    fresh
    guest 0 chaos.sh kill-node "$seg"
    calls "$(signalled SIGUSR1)
systemctl show --property=MainPID --value flaminio-node
sudo ~/flaminio-history kill-at --pid 888 --exe ~/flaminio/dataplane/target/release/flaminio-io --unit flaminio-node.service --history ~/.flaminio-lab/$seg/history
systemctl is-active flaminio-node
systemctl is-active flaminio-node
systemctl is-active flaminio-node
sudo systemctl reset-failed flaminio-node"
    [[ $(<"$dir/kill-mark") == "$mark" ]] || fail "kill-mark has: $(<"$dir/kill-mark")"
    printed ""
    # A home directory and a build behind links: /proc has the real paths, and kill-at wants the history below the home.
    fresh
    ln -s home "$s/linked"
    mv "$s/home/flaminio/dataplane/target" "$s/target"
    ln -s "$s/target" "$s/home/flaminio/dataplane/target"
    with=("HOME=$s/linked")
    guest 0 chaos.sh kill-node "$seg"
    with=()
    grep -qxF "sudo $s/linked/flaminio-history kill-at --pid 888 --exe $s/target/release/flaminio-io --unit flaminio-node.service --history $s/linked/.flaminio-lab/$seg/history" "$s/calls" ||
        fail "not the real path: $(<"$s/calls")"
    fresh
    mv "$s/home/flaminio" "$s/elsewhere"
    guest 1 chaos.sh kill-node "$seg"
    said "no flaminio-io here"
    unhurt
    # The client is not the one: no kill, even if its kill-ready comes.
    fresh dead ready-after=1
    guest 1 chaos.sh kill-node "$seg"
    said "No such process"
    unhurt
    # A client that takes its time, up to 10 s.
    fresh ready= ready-after=100
    guest 0 chaos.sh kill-node "$seg"
    fresh ready=
    guest 1 chaos.sh kill-node "$seg"
    said "not there after 10 s"
    unkilled
    [[ $(wc -l <"$s/slept") -eq 100 && $(sort -u "$s/slept") == 0.1 ]] || fail "it did not wait 10 s"
    # What is no kill-ready of the client.
    for knob in owner.kill-ready=1000 ready=link; do
        fresh "$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "is not a file of root"
        unkilled
    done
    # Planted before.
    for knob in kill-ready kill-mark; do
        fresh
        touch "$dir/$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "$knob is there already"
        unhurt
        fresh
        ln -s /nowhere "$dir/$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "$knob is there already"
        unhurt
    done
    for knob in 0 "" -5 1x 0888 12345678 "88 8" "\$(id)"; do
        fresh "main-pid=$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "no main process"
        unkilled
    done
    fresh no-kill
    guest 1 chaos.sh kill-node "$seg"
    said "kill-at refused"
    unmarked
    for knob in "" "$mark 1" "${mark% *}" "x$mark" "${mark/a/g}" "$mark"$'\n'"$mark" "${mark% *} -1"; do
        fresh "mark=$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "did not answer with"
        unmarked
    done
    # A node that is still there, or of which nothing is known.
    for knob in survives no-bus; do
        fresh "$knob"
        guest 1 chaos.sh kill-node "$seg"
        said "not down 30 s after"
        ! grep -q reset-failed "$s/calls" || fail "it reset a unit that may run"
    done
}
# The process is not the client: each check in turn, for both signals.
part_client() {
    local command knob
    fresh
    guest 0 chaos.sh stop-client "$seg"
    calls "$(signalled SIGTERM)"
    for command in kill-node stop-client; do
        for knob in "" 0 1 -1 +4321 04321 12345678 4321x "4321 1" $'4321\n1' "\$(id)"; do
            fresh
            printf '%s\n' "$knob" >"$dir/client-pid"
            guest 1 chaos.sh $command "$seg"
            said "client-pid holds no process id"
            unhurt
            ! grep -q pidfd_open "$s/calls" || fail "it opened '$knob'"
        done
        for knob in x " (deleted)"; do
            fresh
            echo "$s/home/flaminio-history$knob" >"$s/exe"
            guest 1 chaos.sh $command "$seg"
            said "process 4321 is not"
            unhurt
        done
        for knob in "dead:No such process" "gone:No such process" "exe=/usr/bin/sleep:process 4321 is not" \
            "owner.client-pid=1000:client-pid is not a regular file of root" "owner.history=1000:history is not a regular file of root" \
            "locks=:does not hold" "locks=1: FLOCK  ADVISORY  WRITE 4322 FILE 0 EOF:does not hold" "locks=1: FLOCK  ADVISORY  WRITE 43210 FILE 0 EOF:does not hold" \
            "locks=1: POSIX  ADVISORY  WRITE 4321 FILE 0 EOF:does not hold" "locks=1: FLOCK  ADVISORY  READ 4321 FILE 0 EOF:does not hold" \
            "locks=1: -> FLOCK  ADVISORY  WRITE 4321 FILE 0 EOF:does not hold" "locks=1: FLOCK  ADVISORY  WRITE 4321 FILE1 0 EOF:does not hold"; do
            fresh "${knob%:*}"
            guest 1 chaos.sh $command "$seg"
            said "${knob##*:}"
            unhurt
        done
        # A link, or no regular file, in the place of a file of the client. It waits for none of them.
        for knob in client-pid history; do
            fresh
            mv "$dir/$knob" "$dir/other"
            ln -s other "$dir/$knob"
            guest 1 chaos.sh $command "$seg"
            said "Too many levels of symbolic links"
            unhurt
            fresh
            mv "$dir/$knob" "$dir/other"
            guest 1 chaos.sh $command "$seg"
            said "No such file"
            unhurt
            mkfifo "$dir/$knob"
            guest 1 chaos.sh $command "$seg"
            said "$knob is not a regular file of root"
            unhurt
        done
    done
}
part_segments() {
    local command word
    fresh
    for command in "chaos.sh kill-node" "chaos.sh stop-client" "history.sh prepare" "history.sh run" "history.sh end" "history.sh status" "history.sh collect"; do
        for word in "${bad_segments[@]}"; do
            # shellcheck disable=SC2086 # words
            if [[ $command == *collect ]]; then guest 2 $command "$word" 5; else guest 2 $command "$word"; fi
            said "not a segment's directory"
        done
    done
    guest 2 chaos.sh kill-node "$seg" "$seg"
    guest 2 chaos.sh stop-client
    guest 1 chaos.sh stop
    said "usage: "
    calls ""
}
# A link on the way to the segment, or none there.
part_links() {
    local command word
    with=("${run_env[@]}")
    for word in "$seg" "${seg%/*}"; do
        for command in "chaos.sh kill-node" "chaos.sh stop-client" "history.sh end" "history.sh status" "history.sh collect" "history.sh run"; do
            fresh
            mv "$s/home/.flaminio-lab/$word" "$s/elsewhere"
            [[ $command == *status ]] || ln -s "$s/elsewhere" "$s/home/.flaminio-lab/$word"
            # shellcheck disable=SC2086 # words
            if [[ $command == *collect ]]; then guest 1 $command "$seg" 5; else guest 1 $command "$seg"; fi
            said "is missing, or is reached through a link"
            calls ""
        done
    done
}
# The real thing: this kernel's pidfd and locks, on two processes of this test that run the client's binary.
part_real() {
    local client other who
    what="real processes"
    [[ $(uname -s) == Linux ]] || return 0
    fresh real
    # A copy: /proc/PID/exe names it.
    cp "$python" "$s/home/flaminio-history"
    cat >"$s/client.py" <<'PY'
import fcntl, os, signal, sys
directory, name = sys.argv[1:]
signal.pthread_sigmask(signal.SIG_BLOCK, [signal.SIGTERM])
if name == "client":
    f = open(directory + "/history", "a")
    fcntl.flock(f, fcntl.LOCK_EX)
with open(directory + "/" + name + ".new", "w") as pid:
    pid.write(f"{os.getpid()}\n")
os.rename(directory + "/" + name + ".new", directory + "/" + name)
signal.sigwait([signal.SIGTERM])
open(directory + "/" + name + ".told", "w").close()
PY
    PYTHONHOME=$(python3 -c 'import sys; print(sys.base_prefix)')
    for who in client other; do
        PYTHONHOME=$PYTHONHOME "$s/home/flaminio-history" "$s/client.py" "$dir" $who >"$s/$who.log" 2>&1 </dev/null &
        if [[ $who == client ]]; then client=$!; else other=$!; fi
    done
    # shellcheck disable=SC2064 # these two
    trap "kill -KILL $client $other 2>/dev/null" EXIT
    until [[ -e $dir/client && -e $dir/other ]]; do
        if ! kill -0 "$client" || ! kill -0 "$other"; then
            fail "the client does not run: $(cat "$s"/*.log)"
            return
        fi
        sleep 0.05
    done
    # Of the same binary, but it does not hold the lock.
    cp "$dir/other" "$dir/client-pid"
    guest 1 chaos.sh stop-client "$seg"
    said "does not hold the lock"
    # Another binary.
    echo "$BASHPID" >"$dir/client-pid"
    guest 1 chaos.sh stop-client "$seg"
    said "is not $s/home/flaminio-history"
    [[ ! -e $dir/client.told && ! -e $dir/other.told ]] || fail "a refusal signalled somebody"
    cp "$dir/client" "$dir/client-pid"
    guest 0 chaos.sh stop-client "$seg"
    ((rc == 0)) || return
    wait "$client" || fail "the client did not end well"
    [[ -e $dir/client.told ]] || fail "the client was not told"
    kill -0 "$other" || fail "it ended another process"
    [[ ! -e $dir/other.told ]] || fail "it signalled another process"
    guest 1 chaos.sh stop-client "$seg"
    said "No such process"
}

# --- chaos.sh: the delay ---

timer() { STATE=$s PATH=$t/bin:$PATH bash -c "$(<"$s/timer")" 2>/dev/null || fail "the timer failed"; }
link() { [[ $(<"$s/qdisc") == "$1" ]] || fail "$2: '$1' became: $(<"$s/qdisc")"; }
part_delay() {
    local foreign
    for foreign in "qdisc fq_codel 8001: root" "qdisc tbf 1: root" "qdisc netem 8001: root" "qdisc prio 490: root"; do
        fresh "qdisc=$foreign"
        guest 2 chaos.sh slow on 100ms 80
        said "Exclusivity flag on"
        link "$foreign" "slow on"
        timer
        link "$foreign" "the timer"
        guest "$([[ $foreign != *netem* ]]; echo $?)" chaos.sh slow off
        link "$foreign" "slow off"
    done
    fresh
    guest 0 chaos.sh slow on 100ms 80
    link "qdisc netem 49: root" "slow on"
    timer
    link "qdisc noqueue 0: root" "the timer"
}

# --- history.sh ---

part_history() {
    local knob want at="--history ~/.flaminio-lab/$seg/history"
    fresh
    mv "${dir%/*}" "$s/elsewhere"
    guest 0 history.sh prepare "$seg"
    calls "mkdir -p -- ~/.flaminio-lab/chaos-$h
mkdir -m 0700 -- ~/.flaminio-lab/$seg"
    [[ $(find "$dir" -perm 0700) == "$dir" ]] || fail "its mode is not 0700"
    guest 1 history.sh prepare "$seg"
    said "File exists"
    guest 0 history.sh prepare "chaos-$h/4"
    fresh
    mv "${dir%/*}" "$s/elsewhere"
    ln -s "$s/elsewhere" "${dir%/*}"
    guest 1 history.sh prepare "chaos-$h/4"
    said "is reached through a link"
    [[ ! -e $s/elsewhere/4 ]] || fail "it made a directory elsewhere"

    fresh
    with=("${run_env[@]}")
    guest 0 history.sh run "$seg"
    calls "sudo ~/flaminio-history run --device /dev/ublkb7 --segment 3 $at --run-nonce $nonce --node fl-a --blocks 0,2097152,3145728,4128768 --max-bytes 134217728"
    for knob in DEV=/dev/sda DEV=/dev/ublkb01 DEV=/dev/ublkb7p1 "DEV=/dev/ublkb7 x" SEGMENT=4 SEGMENT=0 SEGMENT=03 SEGMENT=x "RUN_NONCE=${nonce}0" "RUN_NONCE=${nonce%f}F" RUN_NONCE=x \
        NODE=-a "NODE=a b" "NODE=a;id" "BLOCKS=," "BLOCKS=1," "BLOCKS=,1" BLOCKS=01 "BLOCKS=1 2" BLOCKS=-1 MAX_BYTES=0 MAX_BYTES=134217729 MAX_BYTES=99999999999999999999 MAX_BYTES=08 \
        "MAX_BYTES=a[\$(id)]" DEV= SEGMENT= RUN_NONCE= NODE= BLOCKS= MAX_BYTES=; do
        fresh
        with=("${run_env[@]}" "$knob")
        want=2
        [[ $knob != DEV=?* && $knob != *= ]] || want=1
        guest $want history.sh run "$seg"
        calls ""
    done
    fresh
    mv "$dir" "${dir%/*}/1025"
    with=("${run_env[@]}" SEGMENT=1025)
    guest 2 history.sh run "chaos-$h/1025"
    with=()

    fresh
    ln -s home "$s/linked"
    with=("HOME=$s/linked")
    guest 0 history.sh status "$seg"
    guest 0 history.sh prepare "chaos-$h/4"
    with=()
    fresh
    guest 0 history.sh end "$seg"
    calls "sudo ~/flaminio-history end $at"
    fresh
    guest 0 history.sh status "$seg"
    calls "sudo ~/flaminio-history status $at"
    printed 12
    fresh
    guest 0 history.sh clock
    # shellcheck disable=SC2088 # as calls writes it
    calls "~/flaminio-history clock"
    printed "0a1b2c3d-0000-4000-8000-000000000001 5"

    # "a history" and its newline are 10 bytes.
    fresh
    guest 0 history.sh collect "$seg" 10
    cmp -s "$s/out" "$dir/history" || fail "not the history"
    calls "sudo head -c 11 -- ~/.flaminio-lab/$seg/history"
    guest 0 history.sh collect "$seg" 5
    printed "a hist"
    for knob in 0 -1 "" 05 134217729 1x "a[\$(id)]"; do
        fresh
        guest 2 history.sh collect "$seg" "$knob"
        calls ""
    done
    fresh owner.history=1000
    guest 1 history.sh collect "$seg" 5
    said "not a file of root"
    printed ""
    fresh
    mv "$dir/history" "$s/secret"
    ln -s "$s/secret" "$dir/history"
    guest 1 history.sh collect "$seg" 100
    said "not a file of root"
    printed ""

    fresh
    for knob in "" "$seg" "x $seg" end "end $seg x" "clock x" "collect $seg" unit-state; do
        # shellcheck disable=SC2086 # words
        guest 2 history.sh $knob
        said "usage: "
    done
    calls ""
}
part_units() {
    local word command u=flaminio-history-$h-2
    fresh
    for command in unit-state unit-kill; do
        for word in "" flaminio-node flaminio-etcd "$u.service" "flaminio-gray-$h-1" "flaminio-history-$h" "flaminio-history-$h-0" "flaminio-fio-$h-12345" "flaminio-history-${h}0-1" "$u $u" \
            "$u;id" "flaminio-history-*-1" "flaminio-fio-$h-1"$'\n' "-$u" "x$u"; do
            guest 2 history.sh $command "$word"
            said "not a unit of a chaos run"
        done
    done
    calls ""
    for word in active inactive failed deactivating; do
        fresh "unit.$u=$word"
        guest 0 history.sh unit-state "$u"
        printed "$word"
        calls "systemctl is-active $u"
    done
    fresh no-bus
    guest 1 history.sh unit-state "$u"
    said "does not say"
    printed ""

    for u in "$u" "flaminio-fio-$h-9999"; do
        fresh "unit.$u=active"
        guest 0 history.sh unit-kill "$u"
        calls "sudo systemctl kill --signal=KILL $u
systemctl is-active $u
systemctl is-active $u
systemctl is-active $u
sudo systemctl reset-failed $u"
    done
    # Again, or one that never was.
    fresh
    guest 0 history.sh unit-kill "$u"
    for word in stubborn no-bus; do
        fresh "unit.$u=active" $word
        guest 1 history.sh unit-kill "$u"
        said "still runs 30 s after"
        [[ $(wc -l <"$s/slept") -eq 300 ]] || fail "it did not wait 30 s"
        ! grep -q reset-failed "$s/calls" || fail "it reset a unit that may run"
    done
}

# --- run_detached ---

# detached WANT-RC [UNIT]: a job that prints its arguments and exits with 7, under that name. Its remote commands go to
# `remote`. Of the Nth, `lost.N` loses the connection, `says.N` is the answer, `hangs.N` gives none and goes on, and
# `floods.N` gives one without an end.
detached() {
    local want=$1
    shift
    what="run_detached ${1-without a name}"
    rc=0
    printf 'printf "%%s\\n" "$@"\nexit "$CODE"\n' >"$s/job.sh"
    mkdir -p "$s/tmp"
    env "STATE=$s" "HOME=$s/home" "PATH=$t/bin:$PATH" "LOCAL_STATE_DIR=$s/lab" "TMPDIR=$s/tmp" "REAL_SLEEP=$real_sleep" ENV_VARS=CODE=7 ${1+"DETACHED_UNIT=$1"} timeout 60 bash -c 'set -euo pipefail
        source "$1/lib.sh"
        [[ ! -e $STATE/limit ]] || POLL_LIMIT=$(<"$STATE/limit")
        vssh() {
            local count
            printf "%s\n--\n" "$2" >>"$STATE/remote"
            count=$(grep -cx -e -- "$STATE/remote")
            [[ ! -e $STATE/lost.$count ]] || return 255
            [[ ! -e $STATE/says.$count ]] || { cat "$STATE/says.$count"; return; }
            [[ ! -e $STATE/floods.$count ]] || { yes RC=0; return; }
            [[ ! -e $STATE/hangs.$count ]] || { bash -c "echo \$\$ >\"\$STATE/hung\"; echo RC=0; exec \"\$REAL_SLEEP\" 1000"; return; }
            bash -c "$2"
        }
        if [[ -e $STATE/in-condition ]]; then run_detached fl-a "$2" one "two  2" || exit; else run_detached fl-a "$2" one "two  2"; fi' _ "$scripts" "$s/job.sh" \
        >"$s/out" 2>"$s/err" </dev/null || rc=$?
    [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -3 "$s/err")"
}
remotes() { [[ $(grep -cx -e -- "$s/remote") == "$1" ]] || fail "not $1 round trips: $(<"$s/remote")"; }
part_detached() {
    local word lab other hung real_sleep u=flaminio-fio-$h-3
    real_sleep=$(command -v sleep)
    # Without a name, the remote commands of before, to the byte.
    fresh
    detached 7
    printed $'one\ntwo  2'
    # shellcheck disable=SC2016,SC2088 # text of the remote shell
    word='mkdir -p ~/.flaminio-lab && cat > ~/.flaminio-lab/U.sh
--
sudo systemd-run --quiet --unit=U --uid=ubuntu --setenv=HOME=/home/ubuntu         bash -c $'\''cd ~; env CODE=7 bash ~/.flaminio-lab/U.sh one two\\ \\ 2 > ~/.flaminio-lab/U.log 2>&1;\n                 echo $? > ~/.flaminio-lab/U.rc'\''
--
rc=$(cat ~/.flaminio-lab/U.rc 2>/dev/null); n=$(wc -l < ~/.flaminio-lab/U.log);
                if [ -n "$rc" ]; then echo "RC=$rc"; tail -n +1 ~/.flaminio-lab/U.log;
                else echo "N=$n"; tail -n +1 ~/.flaminio-lab/U.log | head -n $((n - 0)); fi
--'
    [[ $(sed -E 's/flaminio-job-[0-9]+-[0-9]+-[0-9]+/U/g' "$s/remote") == "$word" ]] || fail "other remote commands: $(<"$s/remote")"
    # And its output as it comes.
    fresh
    printf 'RC=0\n\033[1mone\033[0m\n' >"$s/says.3"
    detached 0
    printed $'\033[1mone\033[0m'
    # A step that fails ends the caller, as before.
    for word in 1 2; do
        fresh "lost.$word"
        detached 255
        remotes "$word"
    done

    fresh
    detached 7 "$u"
    printed $'one\ntwo  2'
    grep -v "^head -c" "$s/calls" >"$s/calls.new"
    mv "$s/calls.new" "$s/calls"
    calls "$(printf '%s\n' "mkdir -p $s/lab" "mkdir -p ~/.flaminio-lab" "sudo systemd-run $u" "systemctl is-active $u")"
    remotes 3
    fresh
    for word in "" flaminio-node "$u.service" "flaminio-job-$h-3" "flaminio-fio-$h-0" "$u;id" "$u"$'\n' "../$u" "flaminio-fio-$h"; do
        detached 1 "$word"
        said "not the name of a chaos run's unit"
    done
    [[ ! -e $s/remote ]] || fail "a bad name reached the VM"
    # An earlier job's files, a link that leads nowhere too. Also where errexit is ignored.
    for word in rc log sh; do
        fresh in-condition
        lab=$s/home/.flaminio-lab
        echo 0 >"$lab/$u.$word"
        detached 1 "$u"
        said "$u.$word is there already"
        remotes 1
        [[ $(<"$lab/$u.$word") == 0 ]] || fail "it wrote over $u.$word"
        fresh in-condition
        ln -s /nowhere "$s/home/.flaminio-lab/$u.$word"
        detached 1 "$u"
        said "$u.$word is there already"
        remotes 1
    done
    for word in lost.2 no-start; do
        fresh in-condition "$word"
        detached 1 "$u"
        said "was not started"
        remotes 2
    done
    # Killed: the wait ends, with the last of its output.
    fresh job-dies
    detached 1 "$u"
    said "$u has ended without an exit status"
    printed $'one\ntwo'
    remotes 4
    # It ends between the two questions: its exit status counts.
    fresh ends-now
    detached 0 "$u"
    # A connection that is lost, and words that are none.
    fresh lost.3
    detached 7 "$u"
    said "unreachable"
    for word in "" "N=x[\$(touch $t/evil)]" N=08 RC= "RC=0 1" RC=x RC=256 RC=300 RC=999 RC=007 GONE1 $'x\nRC=0'; do
        fresh "says.3=$word"
        detached 7 "$u"
        said "still waiting"
        printed $'one\ntwo  2'
    done
    [[ ! -e $t/evil ]] || fail "it ran a VM's answer"
    for word in 0 9 10 99 100 199 249 255; do
        fresh "says.3=RC=$word"
        detached "$word" "$u"
    done
    # What a terminal would obey is not shown. An ordinary line is as it was.
    fresh
    printf 'RC=0\n  wrote 4096 MiB, p99\t1.5%% ~\n\033]0;x\007\033[2J\r\000\302\233\177\n\nend\n' >"$s/says.3"
    detached 0 "$u"
    printed $'  wrote 4096 MiB, p99\t1.5% ~\n?]0;x??[2J?????\n\nend'
    # An answer of the largest size, and one of a byte more, which gives neither a status nor a count.
    for word in 0 1; do
        fresh
        { echo RC=0; head -c $((1048576 - 5 + word)) /dev/zero | tr '\0' '\n'; } >"$s/says.3"
        detached $((word * 7)) "$u"
    done
    fresh floods.3
    detached 7 "$u"
    said "unreachable"
    printed $'one\ntwo  2'
    # A VM that does not end its answer: only that connection is ended.
    fresh hangs.3 limit=1
    "$real_sleep" 1000 &
    other=$!
    detached 7 "$u"
    said "unreachable"
    hung=$(<"$s/hung")
    until ! kill -0 "$hung" 2>/dev/null; do
        ((SECONDS < 60)) || { fail "the connection is left"; kill "$hung"; break; }
        "$real_sleep" 0.05
    done
    kill "$other" || fail "it ended another process"
    [[ -z $(find "$s/tmp" -mindepth 1) ]] || fail "it left files"
}

pids=()
for part in ${PARTS:-kill client segments links real delay history units detached}; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "chaos-guest-test: ok"
