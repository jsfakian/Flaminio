#!/usr/bin/env bash
# Fault injection in a lab VM, for the chaos run and the gray-failure check. Usage:
#   chaos.sh slow on DELAY [SECONDS]     every packet that leaves on the overlay (wg0) delayed by DELAY. With SECONDS
#                                        (1 to 99999), a timer on this VM ends it by then, whatever becomes of the caller
#   chaos.sh slow off                    ends it, and then its timer. It fails, and leaves the timer, unless wg0 is shown to
#                                        have no fault any more. The fault is the root qdisc with the handle 49:. Any other
#                                        stays as it is, and "slow on" fails on it
#   chaos.sh kill-node                   SIGKILL flaminio-node, like a crash (its device stays)
#   chaos.sh kill-node SEGDIR            the same, once the history client of ~/.flaminio-lab/SEGDIR (chaos-<16 hex>/<n>) has a
#                                        write in flight, with the times around the kill in SEGDIR/kill-mark
#   chaos.sh stop-client SEGDIR          SIGTERM to that client
unslow=flaminio-chaos-unslow
# tc deletes the root qdisc only if it has this handle, and adds one only over the kernel's default.
fault="dev wg0 root handle 49:"
stop_timer() {
    sudo systemctl stop "$unslow.timer" "$unslow.service" 2>/dev/null || true
    sudo systemctl reset-failed "$unslow.timer" "$unslow.service" 2>/dev/null || true
}

# segment SEGDIR: its whole path in `dir`, with no link in it but the home directory, whose real path is in `home`.
segment() {
    export LC_ALL=C # stat's words, and the ranges of the patterns
    if (($# != 1)) || ! [[ $1 =~ ^chaos-[0-9a-f]{16}/[1-9][0-9]{0,3}$ ]]; then
        echo "chaos.sh: not a segment's directory: $(printf '%q ' "$@")" >&2
        exit 2
    fi
    dir=$HOME/.flaminio-lab/$1
    home=$(realpath -e -- "$HOME") || die "no home directory"
    [[ -d $dir && $(realpath -e -- "$dir") == "$home/.flaminio-lab/$1" ]] || die "$dir is missing, or is reached through a link"
}

# signal_client SIGNAL: to the history client of `dir`, and to no other process. The pidfd comes before the checks: what
# they find is then the process that gets the signal, or that process is gone and nobody gets it.
signal_client() {
    sudo python3 -I -c 'import os, re, signal, stat, sys

def opened(name):
    fd = os.open(directory + "/" + name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_NOCTTY)
    s = os.fstat(fd)
    if not stat.S_ISREG(s.st_mode) or s.st_uid != 0:
        raise ValueError(name + " is not a regular file of root")
    return fd, s

directory, exe, name = sys.argv[1:]
try:
    text = os.read(opened("client-pid")[0], 32)
    if not re.fullmatch(rb"[1-9][0-9]{0,6}\n?", text) or int(text) == 1:
        raise ValueError("client-pid holds no process id")
    pid = int(text)
    process = os.pidfd_open(pid)
    if os.readlink(f"/proc/{pid}/exe") != exe:
        raise ValueError(f"process {pid} is not {exe}")
    s = opened("history")[1]
    lock = ["FLOCK", "ADVISORY", "WRITE", str(pid), f"{os.major(s.st_dev):02x}:{os.minor(s.st_dev):02x}:{s.st_ino}"]
    with open("/proc/locks") as locks:
        if not any(line.split()[1:6] == lock for line in locks):
            raise ValueError(f"process {pid} does not hold the lock of the history")
    signal.pidfd_send_signal(process, getattr(signal, name))
except (OSError, ValueError) as e:
    sys.exit(f"chaos.sh: no {name} sent: {e}")' "$dir" "$home/flaminio-history" "$1"
}

there() { sudo test -e "$1" || sudo test -L "$1"; }

kill_under_load() {
    local i pid mark exe state=""
    # /proc names the node's binary by its real path. One replaced since the node started is refused.
    exe=$(realpath -e -- "$HOME/flaminio/dataplane/target/release/flaminio-io") || die "no flaminio-io here: nothing was killed"
    # One that is there already would be taken for the client's, or could not be written after the kill.
    for i in kill-ready kill-mark; do
        ! there "$dir/$i" || die "$dir/$i is there already: nothing was killed"
    done
    signal_client SIGUSR1 || exit 1
    for ((i = 0; i < 100; i++)); do
        ! there "$dir/kill-ready" || break
        sleep 0.1
    done
    # Of the link itself, if it is one.
    state=$(sudo stat -c '%F:%u' -- "$dir/kill-ready" 2>/dev/null) || state="not there after 10 s"
    [[ $state == "regular empty file:0" || $state == "regular file:0" ]] ||
        die "the client's kill-ready is not a file of root ($state): nothing was killed"
    pid=$(systemctl show --property=MainPID --value flaminio-node) || pid=""
    [[ $pid =~ ^[1-9][0-9]{0,6}$ ]] || die "flaminio-node has no main process: nothing was killed"
    mark=$(sudo "$HOME/flaminio-history" kill-at --pid "$pid" --exe "$exe" \
        --unit flaminio-node.service --history "$dir/history") || die "kill-at refused (above)"
    [[ $mark =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\ [1-9][0-9]{0,18}\ [1-9][0-9]{0,18}$ ]] ||
        die "kill-at did not answer with a boot id and two times"
    (set -C && printf '%s\n' "$mark" >"$dir/kill-mark") || die "$dir/kill-mark cannot be written"
    for ((i = 0; i < 300; i++)); do
        state=$(systemctl is-active flaminio-node) || true
        [[ $state != inactive && $state != failed ]] || break
        sleep 0.1
    done
    [[ $state == inactive || $state == failed ]] || die "flaminio-node is not down 30 s after its SIGKILL"
    sudo systemctl reset-failed flaminio-node 2>/dev/null || true
}

case "${1:-}" in
    slow)
        if [[ ${2:-off} == on ]] && (($# > 3)) && ! [[ $4 =~ ^[0-9]{1,5}$ && $4 =~ [1-9] ]]; then
            echo "chaos.sh: SECONDS must be 1 to 99999, not '$4'" >&2
            exit 2
        fi
        # An earlier run's timer would end this fault; one left as failed would refuse the next.
        [[ ${2:-off} != on ]] || stop_timer
        # shellcheck disable=SC2086 # words
        sudo tc qdisc del $fault 2>/dev/null || true
        if [[ ${2:-off} == on ]]; then
            if (($# > 3)); then
                # Before the fault, so that there is none without it. By default a timer may be a minute late.
                sudo systemd-run --quiet --unit="$unslow" --on-active="$((10#$4))" --timer-property=AccuracySec=1s \
                    bash -c "tc qdisc del $fault 2>/dev/null || true" || {
                    echo "chaos.sh: the timer that ends the fault cannot be armed: no fault" >&2
                    exit 1
                }
            fi
            # shellcheck disable=SC2086 # words
            sudo tc qdisc add $fault netem delay "${3:?delay}"
        else
            # The timer goes last: until then it ends what this did not.
            link=$(sudo tc qdisc show dev wg0) || link=""
            if [[ $link != "qdisc "* || $link == *netem* ]]; then
                echo "chaos.sh: the fault is not shown to be over, so its timer, if it has one, stays: wg0 has '$link'" >&2
                exit 1
            fi
            stop_timer
        fi
        ;;
    kill-node)
        if (($# > 1)); then
            segment "${@:2}"
            kill_under_load
            exit
        fi
        sudo systemctl kill --signal=KILL flaminio-node 2>/dev/null || true
        sleep 1
        sudo systemctl reset-failed flaminio-node 2>/dev/null || true
        ;;
    stop-client)
        segment "${@:2}"
        signal_client SIGTERM
        ;;
    *) die "usage: chaos.sh slow on DELAY [SECONDS] | slow off | kill-node [SEGDIR] | stop-client SEGDIR" ;;
esac
