#!/usr/bin/env bash
# The node's side of scripts/checks/scrub.sh (docs/issues/46, S11): one stored block of the check's own volume is
# damaged on the disk under the running node, and put back. It needs a node of the lab's fixture build.
# Usage: scrub-check.sh state | corrupt | restore
#   state    read-only: "default" (a build without the fixture), "none" or the lease held, and then the runs
#            whose saved block is here
#   corrupt  RUN: leases block 0 of its chunk 0, saves the block, flips one bit of it on the disk. Prints
#            "corrupted LEASE DISK-UUID VOLUME-ID OFFSET"
#   restore  RUN: writes the saved block back if the node's lease says that the block is as it was. Prints "restored",
#            "not-restored" (nothing was written, or it was in vain; why is on stderr), or "nothing" (there is
#            nothing of RUN to put back here). The same again if it is run again. RUN's corrupt does nothing afterwards
# Any other end is exit 1: then nothing is settled, what was saved is kept, and restore can be run again.
# corrupt and restore hold one lock from before their first question to the node: a killed ssh ends neither.
saved=/var/lib/flaminio/scrub-check work=/run/flaminio-scrub-check proc=/proc kind=block patience=60
sock=/run/flaminio/node.sock disktool=$HOME/flaminio/dataplane/target/release/flaminio-disk
if [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then
    saved=$SAVED_DIR work=$WORK_DIR proc=$PROC_ROOT kind=${KIND:-file} patience=${PATIENCE:-$patience}
    sock=$CONTROL_SOCKET disktool=$DISK_TOOL
fi

# As root, which holds the lock itself: sudo closes a lock that it is handed.
# shellcheck disable=SC2016 # Python
program='import fcntl, mmap, os, re, shutil, socket, stat, subprocess, sys, time

verb, run, disk, kind, saved, work, proc, sock, disktool, patience = sys.argv[1:]
BLOCK = 4096
LEASE, OFFSET = "[0-9a-f]{16}-[0-9]+", "0|[1-9][0-9]{0,18}"
UUID = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
TARGET = f"({LEASE}) ({UUID}) ({UUID}) ({OFFSET})"
RUN = "scrub-[0-9]+-[0-9a-f]{8}"
DEFAULT, GONE = "error: invalid command arguments", "error: no such lease"
mine, ended = f"{saved}/{run}", f"{work}/{run}"


def say(text):
    try:
        print(text, file=sys.stderr, flush=True)
    except OSError:
        pass


def stop(why):
    say(f"scrub-check {verb}: {why}")
    sys.exit(1)


# The answer to a line, or None.
def ask(line):
    try:
        with socket.socket(socket.AF_UNIX) as s:
            s.settimeout(30)
            s.connect(sock)
            s.sendall(f"{line}\n".encode())
            answer = s.makefile().readline()
        return answer[:-1] if answer.endswith("\n") else None
    except (OSError, UnicodeDecodeError):
        return None


def lock():
    os.makedirs(work, 0o700, exist_ok=True)
    held = open(f"{work}/lock", "w")
    end = time.monotonic() + float(patience)
    while True:
        try:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return held
        except BlockingIOError:
            if time.monotonic() >= end:
                stop(f"another corrupt or restore still runs here after {patience} s: nothing written")
            time.sleep(0.1)


def executable(pid):
    try:
        return os.path.basename(os.readlink(f"{proc}/{pid}/exe").removesuffix(" (deleted)"))
    except OSError:
        return ""


# What must hold before the device is opened: this disk is the one that the running node stores on, and the
# block is in its data area.
def guards(uuid, offset):
    shown = subprocess.run(["systemctl", "show", "-p", "MainPID", "--value", "flaminio-node"], stdout=subprocess.PIPE, text=True)
    pid = shown.stdout.strip()
    running = [p for p in os.listdir(proc) if p.isdigit() and executable(p) == "flaminio-io"]
    if running != [pid]:
        stop(f"flaminio-node ({pid}) is not the one flaminio-io that runs ({running}): nothing written")
    with open(f"{proc}/{pid}/cmdline", "rb") as f:
        args = f.read().decode().split("\0")
    devices = [value for flag, value in zip(args, args[1:]) if flag == "--device"]
    if len(devices) != 1 or os.path.realpath(devices[0]) != os.path.realpath(disk):
        stop(f"the node stores on {devices}, not on the data disk {disk}: nothing written")
    # Its status does not count: it goes on to the metadata, which the node changes meanwhile. The superblock comes first.
    text = subprocess.run([disktool, "inspect", disk], stdout=subprocess.PIPE, text=True).stdout
    found = [re.search(p, text, re.M) for p in (
        rf"^  disk uuid +({UUID})$", r"^  cluster size +([0-9]+) KiB$", r"^  data +offset +([0-9]+) .*\(([0-9]+) clusters\)$")]
    if None in found:
        stop(f"cannot read the superblock of {disk}: nothing written")
    if found[0][1] != uuid:
        stop(f"{disk} is the disk {found[0][1]}, not {uuid}: nothing written")
    first = int(found[2][1])
    end = first + int(found[2][2]) * int(found[1][1]) * 1024
    if offset % BLOCK or not first <= offset <= end - BLOCK:
        stop(f"offset {offset} is no block of the data area ({first} to {end}): nothing written")


def device():
    fd = os.open(disk, os.O_RDWR | getattr(os, "O_DIRECT", 0))
    if kind == "block" and not stat.S_ISBLK(os.fstat(fd).st_mode):
        stop(f"{disk} is no block device: nothing written")
    return fd


# The raw write, right between two questions about the lease. Returns whether it was made, and the last answer.
def put(fd, data, offset, lease, then):
    buf = mmap.mmap(-1, BLOCK)
    buf[:] = data
    answer = ask(f"fixture check {lease}")
    if answer != "ok unchanged":
        return False, answer
    try:
        if os.pwritev(fd, [buf], offset) != BLOCK:
            raise OSError("a short write")
        os.fsync(fd)
    except OSError as e:
        stop(f"the write of {BLOCK} bytes at offset {offset} of {disk} failed: {e}")
    return True, ask(f"fixture {then} {lease}")


# The pin ends with the process: after a restart just then, the cluster may have been another volume at the write.
def stray(offset, answer):
    say(f"POSSIBLE STRAY WRITE: {BLOCK} bytes at offset {offset} of {disk}, and then the node said {answer!r}, not that the block is unchanged")


def sync(path):
    fd = os.open(path, os.O_RDONLY)
    os.fsync(fd)
    os.close(fd)


# The file "lease" comes last: without it, nothing was written to the disk.
def save(data, target):
    os.makedirs(saved, 0o700, exist_ok=True)
    os.mkdir(mine, 0o700)
    for name, content in ("block", data), ("lease.new", target.encode()):
        with open(f"{mine}/{name}", "wb") as f:
            f.write(content)
            f.flush()
            os.fsync(f.fileno())
    os.rename(f"{mine}/lease.new", f"{mine}/lease")
    for path in mine, saved, os.path.dirname(saved):
        sync(path)


# "lease" goes first: without it, there is nothing to put back.
def discard():
    if os.path.exists(f"{mine}/lease"):
        os.unlink(f"{mine}/lease")
    shutil.rmtree(mine)


def runs():
    return sorted(os.listdir(saved)) if os.path.isdir(saved) else []


def corrupt():
    if os.path.exists(ended):
        stop(f"the restore of {run} has been here: nothing written")
    if runs():
        stop(f"a block is saved here already ({runs()}): nothing written")
    answer = ask(f"fixture pin {run} 0 0")
    given = re.fullmatch(f"ok {TARGET}", answer or "")
    if not given:
        stop(f"the node gave no lease: {answer}")
    lease, uuid, volume, offset = given[1], given[2], given[3], int(given[4])
    guards(uuid, offset)
    fd = device()
    buf = mmap.mmap(-1, BLOCK)
    if os.preadv(fd, [buf], offset) != BLOCK:
        stop(f"cannot read the block at {offset}: nothing written")
    data = buf[:]
    save(data, answer.removeprefix("ok "))
    written, answer = put(fd, bytes([data[0] ^ 1]) + data[1:], offset, lease, "check")
    if not written:
        discard()
        stop(f"the block is not as it was ({answer}): nothing written")
    if answer != "ok unchanged":
        stray(offset, answer)
        stop("so there may be no damage to find")
    print("corrupted", given[0].removeprefix("ok "))


# The conclusion stands before anything saved goes: one that is cut off here is only repeated.
def conclude(word):
    with open(f"{ended}.new", "w") as f:
        f.write(word)
    os.rename(f"{ended}.new", ended)
    if os.path.isdir(mine):
        discard()
    print(word)
    sys.exit(0)


# Ends the restore if the lease does not say that the block is unchanged: nothing is written then.
def settle(lease, answer):
    if answer == "ok unchanged":
        return
    if answer == "ok changed":
        answer = ask(f"fixture release {lease}")
        if answer not in ("ok changed", GONE):
            stop(f"the block changed, and its lease was not released: {answer}")
        say("the block changed since it was saved: nothing written")
    elif answer in (GONE, DEFAULT):
        say("the node restarted since the block was saved, and may have given its place to other data: nothing written")
    else:
        stop(f"the node does not say whether the block changed ({answer}): nothing written")
    conclude("not-restored")


def restore():
    if os.path.exists(ended):
        with open(ended) as f:
            conclude(f.read())
    if not os.path.exists(f"{mine}/lease"):
        others = [r for r in runs() if r != run]
        if others:
            stop(f"another run saved a block here: {others}")
        answer = ask("fixture status")
        leased = re.fullmatch(f"ok ({LEASE})", answer or "")
        if leased:
            answer = ask(f"fixture release {leased[1]}")
        if answer not in ("ok none", "ok unchanged", "ok changed", GONE, DEFAULT):
            stop(f"the node does not say that it holds no lease: {answer}")
        conclude("nothing")
    with open(f"{mine}/lease") as f:
        target = re.fullmatch(TARGET, f.read())
    with open(f"{mine}/block", "rb") as f:
        data = f.read()
    if not target or len(data) != BLOCK:
        stop(f"{mine} is damaged: nothing written")
    lease, uuid, offset = target[1], target[2], int(target[4])
    settle(lease, ask(f"fixture check {lease}"))
    guards(uuid, offset)
    written, answer = put(device(), data, offset, lease, "release")
    if not written:
        settle(lease, answer)
    if answer == "ok unchanged":
        conclude("restored")
    stray(offset, answer)
    if answer in ("ok changed", GONE, DEFAULT):
        conclude("not-restored")
    stop("so it is not known whether the block is back")


if verb == "state":
    answer = ask("fixture status")
    known = re.fullmatch(f"ok (none|{LEASE})", answer or "")
    if not known and answer != DEFAULT:
        stop(f"the node does not answer: {answer}")
    print(known[1] if known else "default", *(r if re.fullmatch(RUN, r) else "invalid" for r in runs()))
    sys.exit(0)
if not re.fullmatch(RUN, run):
    stop("RUN is no run of the scrub check")
held = lock()
{"corrupt": corrupt, "restore": restore}[verb]()'

main() {
    local disk
    case ${1:-} in
        state | corrupt | restore) ;;
        *) die "usage: scrub-check.sh state|corrupt|restore" ;;
    esac
    disk=$(data_disk) || exit 1
    sudo python3 -I -c "$program" "$1" "${RUN:-}" "$disk" "$kind" "$saved" "$work" "$proc" "$sock" "$disktool" "$patience"
}
# Last: of a script that was cut off on its way here, nothing runs.
main "$@"
