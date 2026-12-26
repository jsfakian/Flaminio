#!/usr/bin/env bash
# Checks the scrub's lab commands and its check offline (docs/issues/46, S8 and S11): scripts/lab.sh,
# scripts/checks/scrub.sh, scripts/guest/scrub-check.sh and the scrub's part of scripts/guest/node.sh. They run whole,
# from a copy whose connection to the VMs is a fake that runs the guest scripts here. The nodes are a fake too: a
# server that keeps each node's lease and passes, with a file as its disk. A pass finds what differs in that file, so a
# case sees each write to it. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "scrub-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in python3 jq; do
    command -v "$tool" >/dev/null || {
        echo "scrub-test: needs $tool"
        exit 1
    }
done
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# A short path: a Unix socket's is limited to 104 bytes on macOS.
t=$(mktemp -d /tmp/fl46.XXXXXX)
trap 'rm -rf "${t:?}"' EXIT
unset TARGET RESTORE CONFIRM VOL LAB_TOOLS SCRUB_RATE_MIB SCRUB_PERIOD_HOURS LOCAL_STATE_DIR MAKEFLAGS MAKELEVEL MFLAGS
failed=0 n=0 part="" what="" s="" rc=0 server=""
fail() {
    echo "FAIL: $what: $*"
    failed=1
}
uuid=0a1b2c3d-0000-4000-8000-000000000001 volume=0a1b2c3d-0000-4000-8000-0000000000ff
offset=$((262144 + 65536))

# --- The fakes ---

mkdir -p "$t/repo" "$t/bin"
cp -R "$scripts" "$t/repo/"
stub() {
    printf '#!/usr/bin/env bash\n%s\n' "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
stub sudo 'exec "$@"'
stub systemctl 'case "$*" in
    "is-active --quiet flaminio-node") [[ -e $STATE/pid ]] ;;
    "show -p MainPID --value flaminio-node") cat "$STATE/pid" ;;
    *) echo "systemctl stub: $*" >&2; exit 1 ;;
esac'
stub lsblk 'echo "$STATE/disk flaminio-data"'
# As the real one on a disk in use: it prints the superblock, and then may fail.
stub flaminio-disk '[[ "$*" == "inspect $STATE/disk" ]] || exit 9
cat "$STATE/inspect"
exit 1'

# The nodes. A line of a node's file `rules`, "REGEX|N|ACTION", acts on the Nth request that matches:
#   change   the leased block was rewritten just before     restart  the process is another one
#   mute     it is done, but its answer is lost              stall    it waits until the file `go` exists
#   =TEXT    this answer, and nothing done
cat >"$t/nodes.py" <<'PY'
import json, os, re, socket, sys, threading, time
case, offset, uuid, volume = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
DEFAULT = "error: invalid command arguments"


class Node:
    def __init__(self, name):
        self.name, self.dir = name, f"{case}/{name}"
        self.instance, self.counter, self.lease, self.changed = 1, 0, None, False
        self.last, self.running, self.left, self.passes = None, None, 0, 0
        self.seen, self.good, self.lock = {}, self.block(), threading.Lock()
        if self.has("held"):
            self.answer("fixture pin")
        if self.has("busy"):
            self.answer("scrub start")

    def has(self, knob):
        return os.path.exists(f"{self.dir}/{knob}")

    def block(self):
        with open(f"{self.dir}/disk", "rb") as f:
            f.seek(offset)
            return f.read(4096)

    def restart(self):
        self.instance += 1
        self.lease = self.running = self.last = None
        self.passes = 0

    # A pass sees the disk as it is when it starts.
    def begin(self):
        self.passes += 1
        self.left = 3
        finding = {"volume": volume, "chunk": 0, "layer": 0, "block": 0, "kind": "mismatch"}
        found = [finding] if self.block() != self.good else []
        if self.has("findings"):
            found = json.load(open(f"{self.dir}/findings"))
        kinds = [f["kind"] for f in found]
        self.running = {"pass": self.passes, "start": 1000, "end": None, "result": None, "reason": None, "checked_blocks": 0,
            "skipped_blocks": 0, "estimated_remaining": 9, "mismatches": kinds.count("mismatch"), "unreadable": kinds.count("unreadable"),
            "omitted_findings": 0, "findings": found}

    def status(self):
        if self.has("buffered"):
            return "ok " + json.dumps({"generation": "1", "state": "unavailable", "reason": "buffered", "running": None, "last": None})
        if self.running and not self.has("stuck"):
            self.left -= 1
            self.running["checked_blocks"] += 1
            if self.left == 0:
                result = open(f"{self.dir}/result").read().strip() if self.has("result") else "complete"
                self.last, self.running = dict(self.running, end=1004, result=result), None
        return "ok " + json.dumps({"generation": f"{self.instance:016x}", "state": "running" if self.running else "idle",
            "running": self.running, "last": self.last})

    def answer(self, line):
        words = line.split()
        if words[0] == "list":
            return open(f"{self.dir}/list").read().strip() if self.has("list") else "ok limit 8"
        if words[0] == "scrub":
            if words[1] == "status":
                return self.status()
            if self.has("buffered"):
                return "error: scrub unavailable"
            if words[1] == "start":
                if self.running:
                    return f"ok already-running {self.passes}"
                self.begin()
                return f"ok started {self.passes}"
            return f"ok stopping {self.passes}" if self.running else "ok idle"
        if words[0] != "fixture" or self.has("default"):
            return DEFAULT
        name = self.lease and f"{self.instance:016x}-{self.lease}"
        if words[1] == "status":
            return f"ok {name}" if name else "ok none"
        if words[1] == "pin":
            if name:
                return "error: a lease is held"
            self.counter += 1
            self.lease, self.changed = self.counter, False
            return f"ok {self.instance:016x}-{self.lease} {uuid} {volume} {offset}"
        if words[2] != name:
            return "error: no such lease"
        if words[1] == "release":
            self.lease = None
        return "ok changed" if self.changed else "ok unchanged"

    def handle(self, conn):
        with conn, conn.makefile("rw") as f:
            line = f.readline().strip()
            with open(f"{case}/calls", "a") as log:
                log.write(f"{self.name}: {line}\n")
            action = ""
            for number, rule in enumerate(open(f"{self.dir}/rules").read().splitlines() if self.has("rules") else []):
                pattern, nth, act = rule.split("|")
                if re.search(pattern, line):
                    self.seen[number] = self.seen.get(number, 0) + 1
                    if self.seen[number] == int(nth):
                        action = act
            while action == "stall" and not self.has("go"):
                time.sleep(0.01)
            with self.lock:
                if action == "change":
                    self.changed = True
                if action == "restart":
                    self.restart()
                answer = action[1:] if action.startswith("=") else self.answer(line)
            if action != "mute":
                f.write(answer + "\n")
                f.flush()

    def serve(self):
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(f"{self.dir}/sock")
        listener.listen(8)
        while True:
            threading.Thread(target=self.handle, args=(listener.accept()[0],), daemon=True).start()


for name in sys.argv[5:]:
    threading.Thread(target=Node(name).serve).start()
PY

# The lab's side. Knobs, files of the case:
#   volumes, tombstones, nodes   what the metadata service lists       replicas, isr   of chunk 0 (fl-a fl-b)
#   clock.N, lost.N              N's clock; N cannot be reached        fail=PATTERN    the first call that matches fails
#   then=PATTERN, and COMMAND on a second line   runs COMMAND in the case's directory at the first call that matches
#   bad-end                      fio's data does not verify, at the end of the run
#   int=PATTERN                  a Ctrl-C arrives during the first such call
cat >>"$t/repo/scripts/lib.sh" <<'FAKES'
# The scripts source this: $$ is the check's own pid.
matches() { [[ -e $CASE/$1 && $2 =~ $(head -1 "$CASE/$1") ]]; }
act() {
    echo "$*" >>"$CASE/calls"
    if matches then "$*"; then
        mv "$CASE/then" "$CASE/then.done"
        (cd "$CASE" && eval "$(tail -1 then.done)")
    fi
    if matches int "$*"; then
        rm "$CASE/int"
        kill -INT $$
    fi
    ! matches fail "$*" || { rm "$CASE/fail"; echo "failed: $*" >&2; return 1; }
}
sleep() {
    command sleep 0.01
    SECONDS=$((SECONDS + $1 * 12))
}
guest_here() { # VM SCRIPT ARGS...
    local script=$2 d=$CASE/$1 copy=$CASE/$1/script.$BASHPID
    shift 2
    cat "$SCRIPTS/guest/common.sh" "$script" >"$copy"
    # Once, no file can be written past 100 KiB: the disk's block, but what is saved can.
    if [[ -e $d/no-write && $(<"$d/no-write") == "$1" ]]; then
        rm "$d/no-write"
        ulimit -S -f 100
    fi
    eval "env ${ENV_VARS:-} PATH=$BIN:\$PATH STATE=$d FLAMINIO_SCRIPT_TEST=1 CONTROL_SOCKET=$d/sock PROC_ROOT=$d/proc IO_BIN=$d/bin/flaminio-io \
        PHYS_IO_BIN=$d/bin/flaminio-io ROOT_UID=$(id -u) SAVED_DIR=$d/lib/saved WORK_DIR=$d/work DISK_TOOL=$BIN/flaminio-disk PATIENCE=1 KIND=$(cat "$d/kind" 2>/dev/null) \
        bash $copy $(guest_env "$@")"
}
run_on_vm() {
    local vm=$1 script=${2##*/}
    [[ ! -e $CASE/lost.$vm ]] || return 255
    case "$script ${3:-}" in
        "node.sh clock-check") [[ ! -e $CASE/clock.$vm ]] || { cat "$CASE/clock.$vm" >&2; return 1; } ;;
        "node.sh challenge" | "node.sh detach") ;;
        "node.sh attach") act "attach $vm $(sed 's/ .*//' <<<"$ENV_VARS")" ;;
        "node.sh device") echo /dev/ublkb3 ;;
        "node.sh logs") echo "flaminio-node: vol1: session to x failed: y"; cat "$CASE/$vm/log" 2>/dev/null || true ;;
        "scrub-check.sh corrupt" | "scrub-check.sh restore") act "$vm $3" && guest_here "$@" ;;
        *) guest_here "$@" ;;
    esac
}
run_on_phys() { guest_here "$@"; }
run_detached() {
    act "load $1 $ENV_VARS" || return
    command sleep 0.05
    if [[ -e $CASE/bad-end && $ENV_VARS == *SEED=7411* ]]; then
        # shellcheck disable=SC2154 # logs: the check's own
        until [[ -e $logs/enough ]]; do command sleep 0.01; done
        return 1
    fi
}
vssh() {
    local out
    case $2 in
        *flaminio-meta*) ;;
        # Not a bare return: in a trap that is the status from before the trap.
        *) act "$1 $2"; return $? ;;
    esac
    eval "set -- ${2##*ca.crt }"
    case $1 in
        volumes | tombstones) cat "$CASE/$1" 2>/dev/null || echo '{}' ;;
        nodes) cat "$CASE/nodes" ;;
        get)
            out=$(cat "$CASE/replicas" 2>/dev/null || echo "fl-a fl-b")
            jq -n --arg r "$out" --arg i "$(cat "$CASE/isr" 2>/dev/null || echo "$out")" --arg v "$(cat "$CASE/ver" 2>/dev/null || echo 1)" \
                --arg e "$(cat "$CASE/epoch" 2>/dev/null || echo 7)" 'def refs: split(" ") | map({node: .});
                {volume: {epoch: $e, target: "fl-a", chunks: [{isrVer: $v, replicaRefs: ($r | refs), isrRefs: ($i | refs)}]}}'
            ;;
        *) act "metactl $*" && echo '{"volume":{"epoch":"7"}}' ;;
    esac
}
FAKES

# fresh [NODE.]KNOB...: a new case. KNOB is a file of it, KNOB=TEXT one with that text.
fresh() {
    local knob node
    n=$((n + 1)) s=$t/$part$n
    for node in fl-a fl-b fl-c rhythm rhythm-backup; do
        mkdir -p "$s/$node"/{lib,bin,proc/4242,proc/77}
        head -c 1048576 /dev/zero | tr '\0' 'x' >"$s/$node/disk"
        echo "the build" >"$s/$node/bin/flaminio-io"
        chmod 755 "$s/$node" "$s/$node/bin" "$s/$node/bin/flaminio-io"
        ln -s "$s/$node/bin/flaminio-io" "$s/$node/proc/4242/exe"
        ln -s /usr/bin/other "$s/$node/proc/77/exe"
        printf '%s\0' flaminio-io node --device "$s/$node/disk" --node "$node" >"$s/$node/proc/4242/cmdline"
        echo 4242 >"$s/$node/pid"
        printf '  disk uuid       %s\n  cluster size    64 KiB\n  journal         offset %15d  size     1.00 GiB\n  data            offset %15d  size     0.00 GiB (8 clusters)\nerror: a page\n' \
            "$uuid" 4096 262144 >"$s/$node/inspect"
    done
    : >"$s/calls"
    echo '{"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-b","state":"NODE_STATE_ACTIVE","alive":true},
        {"id":"rhythm","state":"NODE_STATE_ACTIVE","draining":true},{"id":"fl-w","labels":{"flaminio.io/witness":""}}]}' >"$s/nodes"
    for knob; do
        node=${knob%%=*}
        # fl-b.rules is a file of fl-b; clock.fl-b one of the case.
        if [[ $node == fl-?.* || $node == rhythm*.* ]]; then node=${node%%.*}/${node#*.}; fi
        if [[ $knob == *=* ]]; then printf '%s\n' "${knob#*=}"; fi >"$s/$node"
    done
    python3 "$t/nodes.py" "$s" "$offset" "$uuid" "$volume" fl-a fl-b fl-c rhythm rhythm-backup &
    server=$!
    for knob in {1..500}; do
        [[ -S $s/fl-a/sock && -S $s/fl-b/sock && -S $s/fl-c/sock && -S $s/rhythm/sock && -S $s/rhythm-backup/sock ]] && break
        sleep 0.01
    done
}
over() { kill "$server"; wait "$server" 2>/dev/null; }

# lab [VAR=VALUE...] -- ARGS: scripts/lab.sh, on the case. Its output in out, its log in err.
lab() {
    local vars=()
    while [[ $1 != -- ]]; do vars+=("$1"); shift; done
    shift
    rc=0
    # timeout also undoes an ignored SIGINT, which bash could not trap.
    env "CASE=$s" "BIN=$t/bin" "LOCAL_STATE_DIR=$s/lab" ${vars[@]+"${vars[@]}"} timeout 60 bash "$t/repo/scripts/lab.sh" "$@" >"$s/out" 2>"$s/err" </dev/null || rc=$?
}
# guest VERB [RUN]: scrub-check.sh on fl-b, as run_on_vm runs it. Its output in out and err, or in ${to}out and ${to}err.
guest() {
    rc=0
    env "CASE=$s" "BIN=$t/bin" "LOCAL_STATE_DIR=$s/lab" ENV_VARS="RUN=${2:-$run}" bash -c 'source "$1/scripts/lib.sh"
        guest_here fl-b "$1/scripts/guest/scrub-check.sh" "$2"' _ "$t/repo" "$1" >"$s/${to-}out" 2>"$s/${to-}err" </dev/null || rc=$?
}
exits() { [[ $rc == "$1" ]] || fail "exit $rc, want $1: $(tail -3 "$s/err")"; }
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -4 "$s/err")"; }
unsaid() { ! grep -qF -- "$1" "$s/err" || fail "said '$1'"; }
printed() { [[ $(<"$s/out") == "$1" ]] || fail "printed '$(<"$s/out")', want '$1'"; }
called() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
# disk good|bad [NODE]: all of the disk is as at the start, or but for one bit of the block.
disk() {
    python3 -I -c 'import sys
data, at = bytearray(b"x" * 1048576), int(sys.argv[3])
if sys.argv[2] == "bad":
    data[at] ^= 1
sys.exit(open(sys.argv[1], "rb").read() != data)' "$s/${2:-fl-b}/disk" "$1" "$offset" || fail "the disk of ${2:-fl-b} is not $1"
}
saved() { [[ -e $s/fl-b/lib/saved/$run/lease ]]; }
run=scrub-1766620800-0123abcd

# --- The guest script ---

# stopped WHAT MESSAGE KNOB...: a corrupt that ends with nothing written.
stopped() {
    what="corrupt: $1"
    fresh "${@:3}"
    guest corrupt
    exits 1
    said "$2"
    printed ""
    disk good
    over
}
part_corrupt() {
    what="corrupt and restore"
    fresh
    guest state && printed none
    guest corrupt
    exits 0
    printed "corrupted 0000000000000001-1 $uuid $volume $offset"
    disk bad
    saved || fail "nothing saved"
    [[ $(stat -c %a "$s/fl-b/lib/saved/$run" 2>/dev/null || stat -f %Lp "$s/fl-b/lib/saved/$run") == 700 ]] || fail "others may read what is saved"
    [[ $(wc -c <"$s/fl-b/lib/saved/$run/block") -eq 4096 ]] || fail "not one block saved"
    guest state && printed "0000000000000001-1 $run"
    # The lease is asked for right before the write, and again after it.
    [[ $(grep -c "fixture check" "$s/calls") == 2 ]] || fail "it did not ask before and after the write"
    guest corrupt
    exits 1
    said "a block is saved here already"
    disk bad
    guest restore
    exits 0
    printed restored
    disk good
    ! saved || fail "the saved block stays"
    called "fixture release"
    guest restore && printed restored
    guest state && printed none
    # The restore has been: what comes late damages nothing.
    guest corrupt
    exits 1
    said "the restore of $run has been here"
    disk good
    over
    what="a corrupt after a restore that found nothing"
    fresh
    guest restore && printed nothing
    guest corrupt
    exits 1
    disk good
    uncalled "fixture pin"
    over

    # Guard 1: what goes into a line or a path.
    for bad in "" vol1 scrub-1-0123ABCD "scrub-1-0123abcd/.." "scrub-1-0123abcd
x"; do
        for verb in corrupt restore; do
            what="$verb: the run '$bad'"
            fresh
            guest "$verb" "$(printf %q "$bad")"
            exits 1
            said "RUN is no run"
            uncalled .
            over
        done
    done
    for bad in "error: a lease is held" "ok x-1 $uuid $volume $offset" "ok 0000000000000001-1 $uuid $volume -4096" "ok 0000000000000001-1 $uuid $volume $offset 1" \
        "ok 0000000000000001-1 $uuid x $offset" "ok 0000000000000001-1 ../$uuid $volume $offset"; do
        stopped "the pin's answer '$bad'" "gave no lease" "fl-b.rules=pin|1|=$bad"
    done
    stopped "a pin whose answer is lost" "gave no lease: None" "fl-b.rules=pin|1|mute"
    # Guard 2: the node.
    stopped "a unit without a process" "is not the one flaminio-io that runs" "fl-b.pid=0"
    stopped "another main process" "is not the one flaminio-io that runs" "fl-b.pid=77"
    what="corrupt: a second flaminio-io"
    fresh
    mkdir "$s/fl-b/proc/88"
    ln -s /tmp/flaminio-io "$s/fl-b/proc/88/exe"
    guest corrupt
    exits 1
    said "is not the one flaminio-io that runs"
    disk good
    over
    what="corrupt: a binary replaced since the start is still the node"
    fresh
    ln -sfn "$s/gone/flaminio-io (deleted)" "$s/fl-b/proc/4242/exe"
    guest corrupt
    exits 0
    over
    for bad in "node --device /dev/null" "node" "node --device DISK --device DISK"; do
        what="corrupt: the node's arguments '$bad'"
        fresh
        # shellcheck disable=SC2086 # a word an argument
        printf '%s\0' flaminio-io ${bad//DISK/$s/fl-b/disk} >"$s/fl-b/proc/4242/cmdline"
        guest corrupt
        exits 1
        said "not on the data disk"
        disk good
        over
    done
    # Guard 3: the disk.
    stopped "another disk" "is the disk ${uuid/0a/ff}, not $uuid" "fl-b.inspect=  disk uuid       ${uuid/0a/ff}
  cluster size    64 KiB
  data            offset 262144  size 0.00 GiB (8 clusters)"
    stopped "no superblock" "cannot read the superblock" "fl-b.inspect=error: no superblock"
    # Guard 4: the offset.
    for bad in 1 262143 258048 $((262144 + 8 * 65536)) $((offset + 512)) 9223372036854775808; do
        stopped "offset $bad" "is no block of the data area" "fl-b.rules=pin|1|=ok 0000000000000001-1 $uuid $volume $bad"
    done
    for good in 262144 $((262144 + 8 * 65536 - 4096)); do
        what="corrupt: offset $good"
        fresh "fl-b.rules=pin|1|=ok 0000000000000001-1 $uuid $volume $good
check|1|=ok unchanged
check|2|=ok unchanged"
        guest corrupt
        exits 0
        over
    done
    stopped "what is no block device" "is no block device: nothing written" fl-b.kind=block
    # Guard 5: the lease.
    stopped "a block that changed" "the block is not as it was (ok changed): nothing written" "fl-b.rules=check|1|change"
    ! saved || fail "$what: a block is saved that needs no restore"
    stopped "a node that restarted" "the block is not as it was (error: no such lease): nothing written" "fl-b.rules=check|1|restart"
    stopped "a node that does not answer" "(None): nothing written" "fl-b.rules=check|1|mute"
    # What cannot be told apart after the write.
    for bad in change restart mute "=error: no answer within 10 s"; do
        what="corrupt: after the write, $bad"
        fresh "fl-b.rules=check|2|$bad"
        guest corrupt
        exits 1
        said "POSSIBLE STRAY WRITE: 4096 bytes at offset $offset of $s/fl-b/disk"
        printed ""
        over
    done
    unset bad good verb
}

# damaged KNOB...: a new case, after a corrupt.
damaged() {
    fresh "$@"
    guest corrupt
    [[ $rc == 0 ]] || fail "corrupt: $(<"$s/err")"
}
part_restore() {
    local word
    # Nothing is written once the block changed, or the node restarted.
    for word in change restart; do
        what="restore: $word"
        damaged "fl-b.rules=check|3|$word"
        guest restore
        exits 0
        printed not-restored
        said "nothing written"
        disk bad
        ! saved || fail "the saved block stays"
        guest state && printed none
        guest restore && printed not-restored
        disk bad
        over
        # Between its two questions before the write.
        what="restore: $word, late"
        damaged "fl-b.rules=check|4|$word"
        guest restore
        exits 0
        printed not-restored
        disk bad
        guest state && printed none
        over
    done
    what="restore: another build was started since"
    damaged
    touch "$s/fl-b/default"
    guest restore
    printed not-restored
    disk bad
    guest state && printed default
    over
    # No answer settles nothing: again.
    for word in 3 4; do
        what="restore: no answer to question $word"
        damaged "fl-b.rules=check|$word|mute"
        guest restore
        exits 1
        printed ""
        said "nothing written"
        disk bad
        saved || fail "the saved block is gone"
        guest restore && printed restored
        disk good
        over
    done
    # Its own guards, before the write.
    what="restore: another disk"
    damaged
    sed "s/$uuid/${uuid/0a/ff}/" "$s/fl-b/inspect" >"$s/inspect" && mv "$s/inspect" "$s/fl-b/inspect"
    guest restore
    exits 1
    said "is the disk"
    disk bad
    saved || fail "the saved block is gone"
    over
    for word in "x $uuid $volume $offset" "0000000000000001-1 $uuid $volume 1" "0000000000000001-1 $uuid $volume $offset
"; do
        what="restore: saved with '$word'"
        damaged
        printf '%s' "$word" >"$s/fl-b/lib/saved/$run/lease"
        guest restore
        exits 1
        said "nothing written"
        disk bad
        over
    done
    what="restore: half a block saved"
    damaged
    printf x >"$s/fl-b/lib/saved/$run/block"
    guest restore
    exits 1
    said "is damaged: nothing written"
    disk bad
    over
    # After the write.
    for word in change restart; do
        what="restore: $word after the write"
        damaged "fl-b.rules=release|1|$word"
        guest restore
        exits 0
        printed not-restored
        said "POSSIBLE STRAY WRITE: 4096 bytes at offset $offset of"
        over
    done
    what="restore: the release's answer is lost"
    damaged "fl-b.rules=release|1|mute"
    guest restore
    exits 1
    said "POSSIBLE STRAY WRITE"
    saved || fail "the saved block is gone"
    guest restore && printed not-restored
    over

    what="restore: a lease with nothing saved"
    fresh fl-b.held
    guest state && printed 0000000000000001-1
    mkdir -p "$s/fl-b/lib/saved/$run"
    guest restore
    exits 0
    printed nothing
    guest state && printed none
    disk good
    over
    what="restore: the block of another run"
    damaged
    guest restore scrub-1-00000000
    exits 1
    said "another run saved a block here"
    uncalled "fixture release"
    saved || fail "it is gone"
    over
    what="restore: no answer, and nothing saved"
    fresh "fl-b.rules=status|1|mute"
    guest restore
    exits 1
    over

    what="corrupt: the disk's write fails"
    fresh fl-b.no-write=corrupt
    guest corrupt
    exits 1
    printed ""
    said "the write of 4096 bytes at offset $offset of $s/fl-b/disk failed"
    saved || fail "the restore would not know that the block may be wrong"
    guest restore && printed restored
    disk good
    over
    what="restore: the disk's write fails"
    damaged fl-b.no-write=restore
    guest restore
    exits 1
    printed ""
    said "the write of 4096 bytes at offset $offset of $s/fl-b/disk failed"
    saved || fail "the saved block is gone"
    guest restore && printed restored
    disk good
    over
    what="corrupt: the disk's read fails"
    fresh
    truncate -s "$offset" "$s/fl-b/disk"
    guest corrupt
    exits 1
    said "cannot read the block at $offset: nothing written"
    ! saved || fail "a block that was not read is saved"
    [[ $(wc -c <"$s/fl-b/disk") -eq $offset ]] || fail "it wrote"
    guest restore && printed nothing
    guest state && printed none
    over

    # Cut off after its conclusion, with all or a part of what was saved still there: the same again.
    for word in all lease block; do
        what="restore: cut off while it cleans up, $word left"
        damaged
        cp -a "$s/fl-b/lib/saved/$run" "$s/kept"
        guest restore && printed restored
        mkdir -p "$s/fl-b/lib/saved/$run"
        if [[ $word == all ]]; then cp -a "$s/kept/." "$s/fl-b/lib/saved/$run"; else cp -a "$s/kept/$word" "$s/fl-b/lib/saved/$run"; fi
        : >"$s/calls"
        guest restore
        exits 0
        printed restored
        uncalled fixture
        disk good
        [[ ! -e $s/fl-b/lib/saved/$run ]] || fail "what was saved stays"
        over
    done

    # Cut off in the middle of the removal, and the machine starts anew: /run is empty, and "lease" is gone.
    what="restore: cut off in the removal, before a reboot"
    damaged
    mkdir "$s/fl-b/lib/saved/$run"/{1..50}
    touch "$s/fl-b/lib/saved/$run"/{1..50}/x
    chmod 500 "$s/fl-b/lib/saved/$run"/{1..50}
    guest restore
    if ((EUID != 0)); then # root removes them
        exits 1
        ! saved || fail "the lease did not go first"
        chmod 700 "$s/fl-b/lib/saved/$run"/{1..50} 2>/dev/null
    fi
    rm -r "$s/fl-b/work"
    guest restore
    exits 0
    printed nothing
    disk good
    [[ ! -e $s/fl-b/lib/saved/$run ]] || fail "what was saved stays"
    over

    # While a corrupt still runs, though what started it is gone: nothing is asked or written.
    what="restore during a corrupt that hangs"
    fresh "fl-b.rules=check|1|stall"
    # It writes its output late, so not to the restore's.
    to=hung. guest corrupt &
    word=$!
    for _ in {1..500}; do grep -q "fixture check" "$s/calls" && break; sleep 0.01; done
    saved || fail "it is about to write, and has not saved the block"
    pkill -KILL -f "^bash $s/fl-b/script" || fail "the corrupt does not run"
    wait "$word"
    guest restore
    exits 1
    said "another corrupt or restore still runs here after 1 s: nothing written"
    [[ $(wc -l <"$s/calls") == 2 ]] || fail "it asked the node: $(<"$s/calls")"
    disk good
    touch "$s/fl-b/go"
    for _ in {1..500}; do [[ $(grep -c "fixture check" "$s/calls") == 2 ]] && break; sleep 0.01; done
    guest restore
    printed restored
    disk good
    over
}

# --- lab.sh's commands ---

part_commands() {
    local word
    what="scrub-start"
    fresh
    lab -- scrub-start
    exits 0
    printed "started 1
started 1"
    called "^fl-a: scrub start$"
    called "^fl-b: scrub start$"
    lab -- scrub-start b
    printed "already-running 1"
    lab -- scrub-stop b
    printed "stopping 1"
    lab -- scrub-stop rhythm
    printed "idle"
    lab -- scrub-status b rhythm fl-b
    exits 0
    [[ $(jq -sc 'map(.state)' "$s/out") == '["running","idle"]' ]] || fail "status: $(<"$s/out")"
    lab -- scrub-start nowhere
    exits 1
    lab -- scrub-start ""
    exits 0
    over
    what="scrub commands on a buffered node, and on one that does not run"
    fresh fl-a.buffered
    rm "$s/fl-b/pid"
    lab -- scrub-start a b
    exits 1
    said "error: scrub unavailable"
    said "fl-b: scrub start failed: not running"
    lab -- scrub-status a
    exits 0
    [[ $(jq -r .reason "$s/out") == buffered ]] || fail "status: $(<"$s/out")"
    over
    what="a start whose answer is lost"
    fresh "fl-a.rules=start|1|mute"
    lab -- scrub-start a
    exits 1
    said "may still have happened"
    over

    for word in ok fixture installed stopped other silent; do
        what="scrub-build: $word"
        fresh fl-a.default fl-b.default rhythm.default
        mkdir -p "$s/lab/phys/rhythm"
        touch "$s/lab/phys/rhythm/member"
        case $word in
            fixture) rm "$s/fl-b/default" ;;
            # A fixture build that waits for a restart under a default process.
            installed) echo "the fixture build" >"$s/fl-b/new" && echo "the build" >"$s/fl-b/old" && mv "$s/fl-b/new" "$s/fl-b/bin/flaminio-io" &&
                ln -sfn "$s/fl-b/old" "$s/fl-b/proc/4242/exe" ;;
            stopped) rm "$s/fl-b/pid" ;;
            other) echo "fixture status|1|=error: no answer within 10 s" >"$s/fl-b/rules" ;;
            silent) echo "fixture status|1|mute" >"$s/fl-b/rules" ;;
        esac
        lab -- scrub-build
        if [[ $word == ok ]]; then
            exits 0
            printed "fl-a: default build
fl-b: default build
rhythm: default build"
        else
            exits 1
            said "fl-b: "
            said "not every node runs a default build"
            printed "fl-a: default build
rhythm: default build"
            lab -- scrub-build a rhythm
            exits 0
        fi
        over
    done
    what="scrub-build: a physical node with the fixture"
    fresh fl-a.default fl-b.default
    mkdir -p "$s/lab/phys/rhythm" "$s/lab/fl-c"
    touch "$s/lab/phys/rhythm/member" "$s/lab/fl-c/created"
    lab -- scrub-build
    exits 1
    said "rhythm: not shown to run a default build"
    said "fl-c: not shown to run a default build"
    over

    what="the settings of a node's start"
    for word in "|SCRUB_RATE_MIB= SCRUB_PERIOD_HOURS=" "SCRUB_RATE_MIB=64 SCRUB_PERIOD_HOURS=off|SCRUB_RATE_MIB=64 SCRUB_PERIOD_HOURS=off"; do
        # shellcheck disable=SC2086 # words
        env LOCAL_STATE_DIR="$s/lab" ${word%%|*} bash -c 'source "$1/scripts/lab.sh" help >/dev/null; node_env fl-a' _ "$t/repo" >"$s/out" 2>"$s/err" </dev/null
        grep -qF -- "${word#*|}" "$s/out" || fail "node_env: $(<"$s/out")"
    done

    # What the Makefile hands on.
    what="make"
    printf '#!/usr/bin/env bash\necho "$* TARGET=$TARGET RESTORE=$RESTORE CONFIRM=$CONFIRM"\n' >"$t/fake-lab.$part"
    chmod +x "$t/fake-lab.$part"
    for word in "scrub-start VM=b|scrub-start b TARGET= RESTORE= CONFIRM=" "scrub-stop|scrub-stop all TARGET= RESTORE= CONFIRM=" \
        "scrub-status VM=c|scrub-status c TARGET= RESTORE= CONFIRM=" "scrub-build|scrub-build TARGET= RESTORE= CONFIRM=" "scrub-build VM=a|scrub-build a TARGET= RESTORE= CONFIRM=" \
        "scrub-check TARGET=b CONFIRM=yes|scrub-check TARGET=b RESTORE= CONFIRM=yes" "scrub-check RESTORE=$run CONFIRM=yes|scrub-check TARGET= RESTORE=$run CONFIRM=yes"; do
        # shellcheck disable=SC2086 # words
        TARGET="" RESTORE="" CONFIRM="" make -s --no-print-directory -C "$scripts/.." LAB="$t/fake-lab.$part" ${word%%|*} >"$t/make.$part" 2>&1
        [[ $(<"$t/make.$part") == "${word#*|}" ]] || fail "make ${word%%|*}: $(<"$t/make.$part")"
    done
}

# --- The check ---

id() { sed -n 's/^metactl create \(scrub-[^ ]*\) .*/\1/p' "$s/calls"; }
# refused WHAT MESSAGE KNOB...: with nothing changed.
refused() {
    what="the check: $1"
    fresh "${@:3}"
    lab TARGET="${target-a}" CONFIRM=yes -- scrub-check
    exits 1
    said "$2"
    # What it asked was only read.
    ! grep -vE '^[a-z-]*: (list|scrub status|fixture status)$' "$s/calls" || fail "refused, but after the calls above"
    [[ ! -e $s/lab/scrub ]] || fail "refused, but made its log's directory"
    over
}
part_refusals() {
    local word
    for word in "" CONFIRM=no "CONFIRM=yes TARGET=rhythm" "CONFIRM=yes TARGET=all" "CONFIRM=yes RESTORE=vol1" "CONFIRM=yes RESTORE=$run/.." \
        "CONFIRM=yes RESTORE=$run TARGET=a" "RESTORE=$run"; do
        what="the check with '$word'"
        fresh
        # shellcheck disable=SC2086 # words
        lab $word -- scrub-check
        exits 1
        said "usage: make scrub-check"
        uncalled .
        over
    done
    refused "a clock that is not admitted" "fl-b: its clock is not admitted, so it cannot run the data plane (#83" \
        'clock.fl-b=error: clock profile refused; qualified physical host required'
    uncalled .
    refused "no build" "its clock cannot be checked: flaminio-io not built" "clock.fl-a=flaminio-io not built"
    refused "a VM that cannot be reached" "fl-b cannot be reached" lost.fl-b
    refused "a default build" "fl-b runs a build without the lab's fixture: LAB_TOOLS=1 make deploy VM=fl-b" fl-b.default
    refused "another error" "fl-b: its node does not answer" "fl-b.rules=fixture status|1|=error: invalid command"
    target=c refused "no fl-c" "no fl-c: make data-node-up"
    refused "a buffered node" "fl-a runs no scrub" fl-a.buffered
    refused "something attached" "fl-a must have nothing attached: ok limit 8 vol1 running" "fl-a.list=ok limit 8 vol1 running"
    refused "a volume of an earlier run" "an earlier run left the volume $run: make scrub-check RESTORE=$run CONFIRM=yes, then VOL=$run make vol-delete" \
        "volumes={\"ids\":[\"vol1\",\"$run\"]}"
    refused "a tombstone of an earlier run" "an earlier run left the volume $run" "tombstones={\"tombstones\":[{\"volume\":\"$run\"}]}"
    refused "volumes that cannot be listed" "cannot list the volumes" "volumes=null"
    refused "a lease" "an earlier run left a lease on fl-b, with nothing saved" fl-b.held
    refused "a physical node that takes replicas" "a node that is no data VM takes replicas" \
        'nodes={"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"rhythm","state":"NODE_STATE_ACTIVE","alive":true}]}'
    refused "a node that is not alive" "a node is not active and alive" \
        'nodes={"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-b","state":"NODE_STATE_MISSING"}]}'
    refused "a node that failed, and is alive" "a node is not active and alive" \
        'nodes={"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-b","state":"NODE_STATE_FAILED","alive":true}]}'
    refused "one node only" "fl-a and another data node must take replicas" \
        'nodes={"nodes":[{"id":"fl-a","state":"NODE_STATE_ACTIVE","alive":true},{"id":"fl-b","state":"NODE_STATE_ACTIVE","alive":true,"draining":true}]}'
    what="the check: a block saved by an earlier run, and something else"
    fresh
    mkdir -p "$s/fl-b/lib/saved/$run" "$s/fl-b/lib/saved/x;y"
    lab CONFIRM=yes -- scrub-check
    exits 1
    said "a saved block on fl-b: make scrub-check RESTORE=$run CONFIRM=yes"
    said "something unknown on fl-b"
    unsaid "x;y"
    uncalled metactl
    over
}

# check WHAT KNOB...: a run of the check, with the target $target (fl-a).
check() {
    what="the check: $1"
    fresh "${@:2}"
    lab TARGET="${target-}" CONFIRM=yes -- scrub-check
    [[ ! -e $s/fail && ! -e $s/then && ! -e $s/int ]] || fail "a call that was to come never came"
    [[ -z $(id) ]] || said "VOL=$(id) make vol-delete"
    uncalled "metactl (delete|unhold)|node.sh (down|up)"
    over
}
# broken WHAT MESSAGE KNOB...: it fails after the damage, and puts the block back.
broken() {
    check "$1" "${@:3}"
    exits 1
    said "$2"
    said "fl-b: the saved block is back"
    unsaid "OK:"
    disk good
}
part_check() {
    local got want
    check "it passes"
    exits 0
    said "OK: a pass on fl-b found the damaged block"
    said "Nothing else repaired it"
    disk good
    disk good fl-a
    # Its steps, but for what it only reads, and the loads after the second.
    want="metactl create R 1G 2 1 256M fl-a;metactl attach R fl-a;attach fl-a VOLUME=R;load 7409 0 1M;"
    want+="fl-b corrupt;fl-b: scrub start;fl-a: scrub start;fl-b restore;fl-b: scrub start;"
    got=$(grep -vE "load .*SEED=74[1-9]|fixture|scrub status|: list" "$s/calls" | sed -E "s/$(id)/R/g; s/^load fl-a DEV=[^ ]* SEED=([0-9]+) OFFSET=([^ ]+) SIZE=([^ ]+) .*/load \1 \2 \3/" | tr '\n' ';')
    [[ $got == "$want" ]] || fail "it did: $got"
    called "^load fl-a DEV=/dev/ublkb3 SEED=7411 OFFSET=64M SIZE=960M LOG=/tmp/$(id) $"
    # Fio goes on over the damage and the passes.
    [[ $(grep -nE "SEED=7411" "$s/calls" | head -1 | cut -d: -f1) -lt $(grep -n "scrub start" "$s/calls" | tail -1 | cut -d: -f1) ]] || fail "no load during the passes"
    [[ $(wc -l <"$s/lab/scrub/$(id)/passes") == 3 ]] || fail "not three passes logged"
    target=b check "with the target on fl-b"
    exits 0
    called "^attach fl-b "
    called "^fl-a corrupt$"
    disk good fl-a
    # A pass that ran already may be past the block.
    check "a pass that ran already" fl-b.busy
    exits 0
    said "pass 1 ran already"
    said "waiting for pass 2"
    check "answers that fail to come" "fl-b.rules=scrub status|3|mute
scrub status|5|=error: no answer within 10 s"
    exits 0

    check "a volume that is not created" "fail=^metactl create"
    exits 1
    said "creating scrub-"
    uncalled "corrupt|restore|load"
    check "a first write that fails" "fail=^load.*SEED=7409"
    exits 1
    uncalled "corrupt|restore"
    check "replicas elsewhere" "replicas=fl-a rhythm"
    exits 1
    said "must be in sync on fl-a and one other data VM"
    uncalled "corrupt|restore"
    check "ISRs that are not full" "isr=fl-a"
    exits 1
    said "ISR not full after 300 s"
    uncalled "corrupt|restore"
    check "an ISR that is not the replicas" "isr=fl-a rhythm"
    exits 1
    said "must be in sync on fl-a and one other data VM"
    uncalled "corrupt|restore"
}
part_failures() {
    broken "a pass that is not complete" "to find that block, and nothing else" "fl-b.result=failed"
    called "^fl-a sudo systemctl stop 'flaminio-write-load-\*'"
    unsaid "fio may still write"
    awk '/make vol-delete/ {told = 1} /must now find nothing/ {exit !told}' "$s/err" || fail "a Ctrl-C in the last pass would hide how the volume is deleted"
    broken "a pass that finds nothing" "to find that block, and nothing else" "fl-b.findings=[]"
    broken "a pass that finds another block" "to find that block, and nothing else" \
        "fl-b.findings=[{\"volume\":\"$volume\",\"chunk\":0,\"layer\":0,\"block\":1,\"kind\":\"mismatch\"}]"
    broken "a pass that finds another volume's" "to find that block, and nothing else" \
        "fl-b.findings=[{\"volume\":\"$uuid\",\"chunk\":0,\"layer\":0,\"block\":0,\"kind\":\"mismatch\"}]"
    said "did not show that"
    broken "a pass that finds one more" "to find that block, and nothing else" \
        "fl-b.findings=[{\"volume\":\"$volume\",\"chunk\":0,\"layer\":0,\"block\":0,\"kind\":\"mismatch\"},{\"volume\":\"$volume\",\"chunk\":0,\"layer\":0,\"block\":9,\"kind\":\"unreadable\"}]"
    broken "a pass that goes no further" "went no further for 300 s" $'then=^fl-b corrupt\ntouch fl-b/stuck'
    broken "a pass that cannot be started" "no pass started" "fl-b.rules=scrub start|1|=error: scrub unavailable"
    said "a pass on fl-b found nothing"
    broken "a pass on the target that was stopped" "fl-a: the pass was to end complete, with no finding" fl-a.result=stopped
    broken "a finding on the target" "fl-a: the pass was to end complete, with no finding" \
        "fl-a.findings=[{\"volume\":\"$uuid\",\"chunk\":3,\"layer\":0,\"block\":0,\"kind\":\"unreadable\"}]"
}
part_unchanged() {
    # After the damage, seen at the end.
    broken "an epoch that changed" "changed: " $'then=^fl-b corrupt\necho 8 >epoch'
    broken "an ISR that changed and is full again" "changed: " $'then=^fl-b corrupt\necho 3 >ver'
    broken "an ISR that shrank" "changed: " $'then=^fl-b corrupt\necho fl-a >isr'
    check "a session that failed"  $'then=^fl-b corrupt\necho "flaminio-node: $(sed -n "s/^metactl create \\([^ ]*\\) .*/\\1/p" calls): session to fl-b failed: timeout" >fl-a/log'
    exits 1
    said "a session of scrub-"
    disk good
    broken "data that does not verify at the end" "failed or did not verify (exit 1)" bad-end
    broken "a write that fails" "failed or did not verify" $'then=^fl-b corrupt\necho "^load" >fail'
}
part_undone() {
    # The damage is made, but not known to be.
    check "a stray write" "fl-b.rules=check|2|restart"
    exits 1
    said "POSSIBLE STRAY WRITE: 4096 bytes at offset $offset"
    said "the block was NOT put back"
    grep -q "POSSIBLE STRAY WRITE" "$s"/lab/scrub/*/corrupt.log || fail "the stray write is not in the log"
    uncalled "scrub start"
    check "a node that restarted during a pass" "fl-b.rules=scrub status|4|restart"
    exits 1
    said "fl-b: its node restarted during pass 1"
    said "the block was NOT put back"
    disk bad
    check "a block that changed before the restore" "fl-b.rules=check|3|change"
    exits 1
    said "the block was NOT put back"
    unsaid "OK:"
    disk bad
    [[ $(grep -c "^fl-b restore" "$s/calls") == 1 ]] || fail "it tried again after the node had concluded"
    check "a block that changed before the damage" "fl-b.rules=check|1|change"
    exits 1
    said "nothing written"
    said "there is nothing of $(id) to put back here"
    unsaid "NOT put back"
    disk good
    check "a restore that finds nothing" $'then=^fl-b restore\nrm -r fl-b/lib/saved/*'
    exits 1
    said "fl-b had nothing to put back"
    unsaid "OK:"
    check "a disk that takes no write" fl-b.no-write=corrupt
    exits 1
    said "the block was not damaged as it was to be"
    said "the saved block is back"
    disk good
    check "a restore whose first write fails" fl-b.no-write=restore
    exits 0
    disk good
    check "a restore that settles nothing at first" "fl-b.rules=check|3|mute"
    exits 0
    disk good
    check "a restore that never settles" "fl-b.rules=$(printf 'check|%s|=error: x\n' 3 4 5 6 7 8)"
    exits 1
    said "NOT KNOWN whether the block is back. Run: make scrub-check RESTORE=$(id) CONFIRM=yes"
    disk bad
    [[ $(grep -c "scrub start" "$s/calls") == 2 ]] || fail "a pass, though the block is not back"
    check "a restore that settles only after the check gave up" "fl-b.rules=$(printf 'check|%s|=error: x\n' 3 4 5; echo 'check|6|change')"
    exits 1
    said "NOT put back (why: $s/lab/scrub/$(id)/restore.log)"
    # The restore by hand, again and again.
    what="the restore by hand"
    run=$(id)
    fresh
    guest corrupt && disk bad
    lab CONFIRM=yes RESTORE="$run" -- scrub-check
    exits 0
    said "fl-a: there is nothing of $run to put back here"
    said "fl-b: the saved block is back"
    said "VOL=$run make vol-delete"
    called "^fl-b: scrub start"
    uncalled "^fl-a: scrub start"
    disk good
    over
    what="the restore by hand, with the block changed"
    fresh "fl-b.rules=check|3|change"
    guest corrupt
    lab CONFIRM=yes RESTORE="$run" -- scrub-check
    exits 1
    said "the block was NOT put back"
    disk bad
    over
    what="the restore by hand, with a VM away"
    fresh lost.fl-a
    guest corrupt
    lab CONFIRM=yes RESTORE="$run" -- scrub-check
    exits 1
    said "fl-a: NOT KNOWN"
    said "fl-b: the saved block is back"
    disk good
    over
}
part_ctrl_c() {
    local step
    for step in "fl-b corrupt" "load.*SEED=7411" "fl-b restore"; do
        check "a Ctrl-C in '$step'" "int=^$step"
        exits 1
        disk good
        unsaid "OK:"
        if [[ $step != load* ]]; then
            said "the saved block is back"
            said "no pass checked it"
        fi
        [[ $(grep -c "^restoring" "$s"/lab/scrub/*/restore.log) == 1 ]] || fail "the restore began more than once"
    done
}

# At the same time, each with cases of its own.
pids=()
for part in corrupt restore commands refusals check failures unchanged undone ctrl_c; do
    ("part_$part"; exit "$failed") &
    pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
((failed == 0)) || exit 1
echo "scrub-test: ok"
