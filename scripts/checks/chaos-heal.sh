#!/usr/bin/env bash
# The faults of a chaos run (docs/issues/49, S11 to S13), the ledger of what it did, and their healing. scripts/checks/chaos.sh
# sources this file, which then runs nothing. By itself it is `make chaos-heal RUN_DIR=.lab/chaos/run-<16 hex>`: it
# undoes what a run left, whatever became of the run.
#
# The ledger (docs/issues/49/contracts.md, "Heal ledger") is the only source of what is undone, and the only file that
# healing needs. A line is on the disk before its action begins. So the last line may be cut short by a crash, and then its
# action had not begun; any other line that the contract does not have refuses the whole ledger, before any call.
#   - A last line without its newline never says that something was healed. If it is a whole line, it still says that
#     something was to be done, and that is undone. If it is only the beginning of one, it is passed over, with a warning.
#   - The next line that is written completes such a whole line, or takes the place of such a beginning.
# A fault counts as healed only on an answer that says so. An `ssh` that fails is no answer, nor is a script's exit
# status alone: in a VM whose disk is full, run_on_vm runs an empty script, which succeeds.

# Nothing of the caller's environment changes how a node starts, or who asks the metadata service. The second to the last
# line are all that node_env reads but for lab.conf's: a node always starts with its defaults, also its directories.
unset ENV_VARS AS DEVICE RERUN
unset BENCH_HASH FLAMINIO_IO ZERO_COPY NO_VERIFY QUEUES POLL_US GATHER_US COMMIT_TARGET_MIB FLUSH_COALESCE SYNC_COMMITS
unset PIPELINED_COMMITS FIRST_FIT DEFER_TASKRUN CLOCK_CONTRACT STATE_DIR MAX_VOLUMES MAX_MAINTENANCE SCRUB_RATE_MIB
unset SCRUB_PERIOD_HOURS
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

# How long the run leaves each fault in effect, in s, between `inject` and `heal`: neither of them waits.
# shellcheck disable=SC2034 # the run's
declare -A hold=([restart]=10 [partition]=15 [witness]=20 [delay]=20)
ledger_file="" # set by ledger_new and heal_all, in the caller's shell
left=()        # what heal_all could not undo, with its command

# A message must not end the healing when nobody can read it.
note() { warn "$*" || true; }

# --- The ledger ---

# ledger_tool OP LEDGER "DATA VMS" WITNESS [WORD...]
#   new NONCE    makes it, whole or not at all
#   check KIND VM [UNIT]             whether the contract has this action for the run
#   append VERB KIND VM [UNIT]       adds the line, and returns once it is on the disk
#   open         prints the actions that are not healed
# shellcheck disable=SC2016 # Python
ledger_tool='import fcntl, os, re, stat, sys

op, path, data, witness, *args = sys.argv[1:]
data = data.split()
LINE, LINES = 200, 10000
LAST_INTEND = 9000  # the lines after it are for what is still to be confirmed and healed
VERBS = ("intend", "confirmed", "healed")
NAMES = {"client": "history", "fio": "fio"}


def refuse(why):
    sys.exit(f"{path}: {why}")


where = os.path.dirname(path)
name = re.fullmatch("run-([0-9a-f]{16})", os.path.basename(where))
if not name:
    refuse("not the ledger of a chaos run")
short = name[1]


def valid(words):
    if len(words) == 2:
        return words[0] in ("restart", "kill", "partition", "delay") and words[1] in data or words == ["witness", witness]
    if len(words) != 3 or words[0] not in NAMES or words[1] not in data:
        return False
    number = re.fullmatch(f"flaminio-{NAMES[words[0]]}-{short}-([1-9][0-9]{{0,3}})", words[2])
    return number is not None and int(number[1]) <= 1024


# The words of a line, or None if the contract does not have it.
def parse(line):
    if len(line) > LINE or not line.isascii():
        return None
    words = line.decode().split(" ")
    return words if words[0] in VERBS and valid(words[1:]) else None


# Whether a valid line begins so.
def begins(tail):
    whole = [f"{kind} {vm}" for kind in ("restart", "kill", "partition", "delay") for vm in data] + [f"witness {witness}"]
    whole += [f"{kind} {vm} flaminio-{NAMES[kind]}-{short}-" for kind in NAMES for vm in data]
    return any(f"{verb} {rest}".encode().startswith(tail) for verb in VERBS for rest in whole)


# The lines, as words; the length of the file up to its last newline; and what comes after that: its words if it is a
# whole line, otherwise its bytes.
def read(fd):
    s = os.fstat(fd)
    if not stat.S_ISREG(s.st_mode) or s.st_uid != os.geteuid() or s.st_mode & 0o022:
        refuse("not a file that only you can write")
    raw = b""
    while len(raw) <= LINES * (LINE + 1) and (more := os.read(fd, 1 << 20)):
        raw += more
    *lines, tail = raw.split(b"\n")
    if len(lines) > LINES or len(raw) > LINES * (LINE + 1):
        refuse("too long")
    head = re.fullmatch(rb"flaminio-heal-ledger 1 ([0-9a-f]{64})", lines[0]) if lines else None
    if not head or head[1][:16].decode() != short:
        refuse("its first line is not that of this run")
    out = []
    for i, line in enumerate(lines[1:], 2):
        words = parse(line)
        if words is None:
            refuse(f"line {i} is not one of a chaos run: {ascii(line[:LINE])}")
        out.append(words)
    # A crash may leave the length of a write without its bytes.
    tail = tail.rstrip(b"\0") if len(tail) <= LINE else tail
    words = parse(tail)
    if words is None and tail and not begins(tail):
        refuse(f"its last line is not one of a chaos run, nor the beginning of one: {ascii(tail[:LINE])}")
    return out, len(raw) - len(raw.split(b"\n")[-1]), words or tail


def sync(directory):
    fd = os.open(directory, os.O_RDONLY)
    os.fsync(fd)
    os.close(fd)


def put(fd, line):
    if os.write(fd, line) != len(line):
        raise OSError("written only in part")
    os.fsync(fd)


def new(nonce):
    if not re.fullmatch("[0-9a-f]{64}", nonce) or nonce[:16] != short:
        refuse("not the nonce of this run")
    draft = f"{path}.{os.getpid()}"
    fd = os.open(draft, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        os.fchmod(fd, 0o600)
        put(fd, f"flaminio-heal-ledger 1 {nonce}\n".encode())
        os.link(draft, path)  # never over another one
    finally:
        os.unlink(draft)
    sync(where)
    sync(os.path.dirname(where))


def append(words):
    line = " ".join(words).encode(errors="replace")
    if parse(line) != words:
        refuse(f"not a line of a chaos run: {ascii(line[:LINE])}")
    fd = os.open(path, os.O_RDWR | os.O_APPEND | os.O_NOFOLLOW | os.O_NONBLOCK)
    fcntl.flock(fd, fcntl.LOCK_EX)
    lines, end, tail = read(fd)
    line += b"\n"
    if isinstance(tail, list) and tail[0] != "healed":
        # It stays where it is: without it, a crash here would lose an open action.
        end += len(" ".join(tail))
        line = b"\n" + line
        lines.append(tail)
    # With the first line and this one.
    if len(lines) + 2 > (LAST_INTEND if words[0] == "intend" else LINES):
        refuse("it is full")
    try:
        os.ftruncate(fd, end)
        put(fd, line)
    except OSError:
        # No part of the line stays. If that fails too, what stays is passed over.
        os.ftruncate(fd, end)
        raise


def still_open():
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    lines, _, tail = read(fd)
    if tail:
        whole = isinstance(tail, list) and tail[0] != "healed"
        print(f"{path}: its last line was cut short: " + ("it is taken as it is" if whole else "it is passed over"), file=sys.stderr)
        if whole:
            lines.append(tail)
    actions = {}
    for verb, *action in lines:
        if verb == "intend":
            actions[tuple(action)] = True
        elif verb == "healed":
            actions.pop(tuple(action), None)
    for action in actions:
        print(*action)


try:
    if op == "new" and len(args) == 1:
        new(args[0])
    elif op == "check":
        if not valid(args):
            refuse(f"not an action of this run: {ascii(args)}")
    elif op == "append":
        append(args)
    elif op == "open" and not args:
        still_open()
        sys.stdout.flush()
    else:
        refuse("no such operation")
except OSError as e:
    refuse(e.strerror or e)'
on_ledger() { python3 -I -c "$ledger_tool" "$1" "$ledger_file" "$(vms_of all)" "$VM_W" "${@:2}" </dev/null; }

# run_dir DIR: prints the path of a run's directory. It fails on any other.
run_dir() {
    local dir=${1%/} parent=.
    [[ $dir != */* ]] || parent=${dir%/*}
    [[ ${dir##*/} =~ ^run-[0-9a-f]{16}$ && -d $dir && ! -L $dir && ${parent:-/} -ef $LOCAL_STATE_DIR/chaos ]] || {
        note "not the directory of a chaos run ($LOCAL_STATE_DIR/chaos/run-<16 hex>): $(printf %q "$1")"
        return 1
    }
    printf '%s\n' "$LOCAL_STATE_DIR/chaos/${dir##*/}"
}

# ledger_new DIR NONCE: the ledger of a new run, which `ledger` and `heal` use from now on.
ledger_new() {
    local dir
    dir=$(run_dir "$1") || return
    ledger_file=$dir/heal-ledger
    on_ledger new "$2"
}

# ledger intend|confirmed|healed KIND VM [UNIT]. It fails unless the line is on the disk.
ledger() (
    set -f
    IFS=' '
    # shellcheck disable=SC2048,SC2086 # the line may come as one word
    on_ledger append $*
)

# ledger_open DIR: prints each action that is not healed, as "KIND VM [UNIT]".
ledger_open() {
    local dir
    dir=$(run_dir "$1") || return
    ledger_file=$dir/heal-ledger on_ledger open
}

# --- The seed ---

# seed_set SEED: 1 to 18 digits, with no leading zero.
seed_set() {
    [[ $1 =~ ^[1-9][0-9]{0,17}$ ]] || {
        note "SEED must be 1 to 18 digits, with no leading zero"
        return 1
    }
    seed_state=$1
}

# next_fault: the kind of the next fault, in `fault`. Not in a $(…), which would draw the same one each time. It is
# xorshift64*; >> is arithmetic here, so the bits that it brings in are masked.
next_fault() {
    local kinds=(restart partition witness delay) x=${seed_state:?no seed}
    ((x ^= (x >> 12) & 0xFFFFFFFFFFFFF, x ^= x << 25, x ^= (x >> 27) & 0x1FFFFFFFFF, 1))
    seed_state=$x
    # shellcheck disable=SC2034 # the run's
    fault=${kinds[(x * 0x2545F4914F6CDD1D) >> 62 & 3]}
}

# --- What a VM is told and asked ---

# How long a call may take, in s, with its connection: `patience=N act ...` for one that needs longer than `act` allows it.
patience=60

# end_call PID: ends a process that this shell has not waited for, and all that it started. Each one is stopped before its
# children are listed, so none of them can go, and leave its number to another process, before it is killed.
end_call() {
    local child
    kill -STOP "$1" 2>/dev/null
    for child in $(pgrep -P "$1"); do end_call "$child"; done
    kill -KILL "$1" 2>/dev/null
}

# limited CMD...: CMD, and its output once it has ended. After `patience` s, or 64 KiB, it is ended here instead, with
# everything that it started here, and that is a failure.
limited() (
    out="" rc=0
    # It waits for its input's end after CMD, so its number is its own until then.
    coproc call {
        ("$@") </dev/null
        rc=$?
        exec >&-
        read -r _
        exit "$rc"
    }
    # shellcheck disable=SC2154 # coproc sets it
    pid=$call_PID
    # Such a job may ignore a Ctrl-C. While this shell ignores one as well, it goes on.
    for sig in INT TERM; do
        # shellcheck disable=SC2064 # now
        [[ $(trap -p "$sig") == "trap -- '' "* ]] || trap "end_call $pid; exit 1" "$sig"
    done
    read -r -t "$patience" -N 65536 -u "${call[0]}" out || rc=$?
    if ((rc == 1)); then
        to=${call[1]}
        exec {to}>&-
        rc=0
        wait "$pid" || rc=$?
    else
        # wait would tell that it was killed.
        { end_call "$pid"; wait "$pid"; } 2>/dev/null
        if ((rc == 0)); then note "ended: it prints without end"; else note "ended: no answer within $patience s"; fi
        rc=124
    fi
    printf '%s' "$out"
    exit "$rc"
)
merged() { "$@" 2>&1; }
quiet() { "$@" 2>/dev/null; }

# act CMD...: if it fails, its output is shown, quoted: it is a VM's. Not that of a node's start or stop, which has lines
# of the node's journal: they do not belong in a file that a run keeps (S14).
act() {
    local out rc=0 patience=$patience
    # A command of lab.sh makes several calls, and a node may take 90 s to stop and 60 s to start.
    [[ $patience != 60 || $1 == guest || $1 == vssh ]] || patience=180
    out=$(limited merged "$@") || rc=$?
    ((rc == 0)) && return
    if [[ $1 == node ]]; then
        note "node $2 $3 failed (exit $rc). Its log: scripts/lab.sh exec $3 sudo journalctl -n 50 -u flaminio-node"
        return "$rc"
    fi
    ((${#out} <= 500)) || out=${out: -500}
    note "failed (exit $rc): $(printf %q "$out")"
    return "$rc"
}

# says PATTERN CMD...: CMD succeeds, and the whole of what it prints, in `answer`, matches.
says() {
    local pattern=$1 rc=0
    shift
    answer=$(limited quiet "$@") || rc=$?
    ((rc != 0)) || [[ ! $answer =~ $pattern ]] || return 0
    note "not confirmed (exit $rc): $(printf %q "${answer:0:500}")"
    return 1
}

# within SECONDS CMD...: until CMD succeeds.
within() {
    local limit=$1 start=$SECONDS
    shift
    until "$@"; do
        ((SECONDS - start < limit)) || return 1
        sleep 2 || return
    done
}

guest() { run_on_vm "$1" "$SCRIPTS/guest/$2" "${@:3}"; }
# lab.sh's cmd_node relies on errexit, which bash ignores in a function that is called in a condition: a shell of its own.
node() { bash "$SCRIPTS/lab.sh" node "$1" "$2"; }
# systemd's word for each unit. is-active itself fails for each word but one.
states() { vssh "$1" "systemctl is-active ${*:2} || true"; }
# ping's own exit status, told apart from that of ssh.
ping_from() { vssh "$1" "ping -n -c 3 -W 2 $(printf %q "$(vmvar "$2" WG)") >/dev/null 2>&1; echo ping=\$?"; }
link() { vssh "$1" "tc qdisc show dev wg0"; }
etcd_health() {
    vssh "$VM_W" "sudo etcdctl --cacert /etc/flaminio/pki/etcd-ca.crt --cert /etc/flaminio/pki/etcd.crt --key /etc/flaminio/pki/etcd.key \
        --endpoints=https://$(vmvar "$VM_W" WG):2379 --command-timeout=5s endpoint health >/dev/null 2>&1 && echo healthy"
}

joined() { says '^connected$' guest "$1" partition.sh status && says '^ping=0$' ping_from "$2" "$1"; }
ready() { says '^active$' states "$1" flaminio-node && says '^ok limit [1-9]' guest "$1" node.sh list; }
undelayed() { says '^qdisc ' link "$1" && [[ $answer != *netem* ]]; }
# The member answers through the quorum, and the instance of fl-w itself answers a client.
witness_up() {
    says $'^active\nactive$' states "$VM_W" flaminio-etcd flaminio-meta && says '^healthy$' etcd_health &&
        says '^\{.*"nodes":[[:space:]]*\[' metactl "$VM_A" "$VM_W" nodes
}

# The other data VM, whose ping shows whether VM is cut off.
other_than() {
    local vm
    for vm in $(vms_of all); do [[ $vm == "$1" ]] || echo "$vm"; done
}

# --- The faults ---

do_fault() {
    local vm=$2 peer=$3
    case $1 in
        restart) act node down "$vm" && says '^inactive$' states "$vm" flaminio-node ;;
        partition)
            act guest "$vm" partition.sh on && says '^partitioned$' guest "$vm" partition.sh status &&
                says '^ping=1$' ping_from "$peer" "$vm"
            ;;
        witness)
            # systemd gives each of them 90 s to stop.
            patience=240 act vssh "$vm" "sudo systemctl stop flaminio-meta && sudo systemctl stop flaminio-etcd" &&
                says $'^inactive\ninactive$' states "$vm" flaminio-etcd flaminio-meta
            ;;
        # A timer on the VM ends it after 80 s, whatever becomes of this machine.
        delay) act guest "$vm" chaos.sh slow on 100ms 80 && says $'^qdisc netem 49: root( [^\n]*)?$' link "$vm" ;;
        kill) patience=120 act guest "$vm" chaos.sh kill-node "$peer" && says '^(inactive|failed)$' states "$vm" flaminio-node ;;
    esac
}

undo() {
    local vm=$2 peer=$3
    case $1 in
        restart | kill) act node up "$vm" && within 30 ready "$vm" ;;
        # Its rules go even if the peer cannot tell.
        partition) act guest "$vm" partition.sh off && within 30 joined "$vm" "$peer" ;;
        # Not `meta up`, which would install another build on this instance alone.
        witness)
            act vssh "$vm" "sudo systemctl start flaminio-etcd && sudo systemctl start flaminio-meta" && within 60 witness_up
            ;;
        delay) act guest "$vm" chaos.sh slow off && undelayed "$vm" ;;
        # One that has ended by itself is no failure: its state decides.
        client | fio)
            patience=90 act guest "$vm" history.sh unit-kill "$peer" || true
            says '^(inactive|failed)$' guest "$vm" history.sh unit-state "$peer"
            ;;
    esac
}

# inject KIND VM PEER: PEER is the other data VM; for a kill, the client's directory chaos-<16 hex>/<segment>. When it fails,
# the fault may be there all the same: the ledger has it, unless nothing was done.
inject() {
    local kind=${1:-} vm=${2:-} peer=${3:-} short
    short=${ledger_file%/heal-ledger}
    short=${short##*/run-}
    {
        on_ledger check "$kind" "$vm" &&
            case $kind in
                kill) [[ $peer =~ ^chaos-$short/([1-9][0-9]{0,3})$ ]] && ((BASH_REMATCH[1] <= 1024)) ;;
                partition) [[ $peer == "$(other_than "$vm")" ]] ;;
            esac
    } || {
        note "not a fault of this run, nothing was done: $(printf '%q ' "$@")"
        return 1
    }
    ledger intend "$kind" "$vm" || {
        note "$kind on $vm: the ledger cannot be written: nothing was done"
        return 1
    }
    do_fault "$kind" "$vm" "$peer" || {
        note "$kind on $vm: not confirmed in effect"
        return 1
    }
    ledger confirmed "$kind" "$vm" || {
        note "$kind on $vm: in effect, but the ledger cannot be written"
        return 1
    }
}

# heal KIND VM PEER: PEER as for `inject`, and for a client or fio its unit. With a ledger that cannot be written it heals
# all the same, and fails.
heal() {
    local kind=${1:-} vm=${2:-} peer=${3:-} action
    action=("$kind" "$vm")
    [[ $kind != client && $kind != fio ]] || action+=("$peer")
    { on_ledger check "${action[@]}" && [[ $kind != partition || $peer == "$(other_than "$vm")" ]]; } || {
        note "not an action of this run, nothing was done: $(printf '%q ' "$@")"
        return 1
    }
    undo "$kind" "$vm" "$peer" || {
        note "$kind on $vm: not confirmed healed"
        return 1
    }
    ledger healed "${action[@]}" || {
        note "$kind on $vm: healed, but the ledger cannot be written"
        return 1
    }
}

# heal_all DIR: everything that DIR's ledger has open. It goes on after a step that fails, and fails if anything is left.
# The clients go first: one that holds a dead node's device would hold up that node's start. The overlay and the
# metadata service come before the nodes, whose start needs them.
heal_all() {
    local dir list actions=() action kind vm unit order
    left=()
    if dir=$(run_dir "$1"); then
        ledger_file=$dir/heal-ledger
        list=$(ledger_open "$dir") || dir=""
    fi
    [[ -n $dir ]] || {
        left+=("what the ledger of $(printf %q "$1") has open: it is refused, and nothing was called")
        return 1
    }
    # No here-string: bash may need a disk for it.
    mapfile -t actions < <(printf '%s' "$list")
    for order in client fio partition delay witness restart kill; do
        for action in ${actions[@]+"${actions[@]}"}; do
            kind=${action%% *} vm=${action#* } unit=""
            [[ $kind == "$order" ]] || continue
            [[ $vm != *" "* ]] || unit=${vm#* } vm=${vm%% *}
            [[ $kind != partition ]] || unit=$(other_than "$vm")
            (heal "$kind" "$vm" "$unit") || left+=("$kind on $vm: make chaos-heal RUN_DIR=$(printf %q "$dir")")
        done
    done
    ((${#left[@]} == 0))
}

# --- make chaos-heal ---

# tell MESSAGE: to restore.log, and to the terminal if that is still there.
tell() {
    note "$*"
    { warn "$*"; } 2>&3 || true
}

heal_run() {
    local dir list what
    [[ -n ${RUN_DIR:-} ]] || die "usage: make chaos-heal RUN_DIR=.lab/chaos/run-<16 hex>"
    set +e
    exec 3>&2
    # A closed terminal does not end it. A Ctrl-C does; what it had not confirmed is still open in the ledger.
    trap '' HUP PIPE
    trap 'trap "" INT TERM; tell "interrupted: what is not healed yet stays in the ledger; run it again"; exit 1' INT TERM
    dir=$(run_dir "$RUN_DIR") || exit 1
    list=$(ledger_open "$dir") || exit 1
    if [[ -z $list ]]; then
        log "$dir: nothing is left to undo" || true
        exit 0
    fi
    note "undoing what $dir has open: this may take some minutes (its steps: $dir/restore.log)"
    if { echo "healing" >>"$dir/restore.log"; } 2>/dev/null; then exec >>"$dir/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    # Again if something is left: a call that the run's end cut off may still have been going on in its VM.
    heal_all "$dir" || {
        sleep 15
        heal_all "$dir"
    }
    for what in ${left[@]+"${left[@]}"}; do tell "not undone: $what"; done
    ((${#left[@]} == 0)) || exit 1
    { log "undone, each step confirmed: no fault, client or fio job of $dir is left"; } 2>&3 || true
    exit 0
}

[[ ${BASH_SOURCE[0]} != "$0" ]] || heal_run
