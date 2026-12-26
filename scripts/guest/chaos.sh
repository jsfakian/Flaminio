#!/usr/bin/env bash
# Fault injection in a lab VM, for the chaos run and the gray-failure check. Usage:
#   chaos.sh slow on DELAY [SECONDS]     every packet that leaves on the overlay (wg0) delayed by DELAY. With SECONDS
#                                        (1 to 99999), a timer on this VM ends it by then, whatever becomes of the caller
#   chaos.sh slow off                    ends it, and then its timer. It fails, and leaves the timer, unless wg0 is shown to
#                                        have no fault any more
#   chaos.sh kill-node                   SIGKILL flaminio-node, like a crash (its device stays)
unslow=flaminio-chaos-unslow
stop_timer() {
    sudo systemctl stop "$unslow.timer" "$unslow.service" 2>/dev/null || true
    sudo systemctl reset-failed "$unslow.timer" "$unslow.service" 2>/dev/null || true
}
case "${1:-}" in
    slow)
        if [[ ${2:-off} == on ]] && (($# > 3)) && ! [[ $4 =~ ^[0-9]{1,5}$ && $4 =~ [1-9] ]]; then
            echo "chaos.sh: SECONDS must be 1 to 99999, not '$4'" >&2
            exit 2
        fi
        # An earlier run's timer would end this fault; one left as failed would refuse the next.
        [[ ${2:-off} != on ]] || stop_timer
        sudo tc qdisc del dev wg0 root 2>/dev/null || true
        if [[ ${2:-off} == on ]]; then
            if (($# > 3)); then
                # Before the fault, so that there is none without it. By default a timer may be a minute late.
                sudo systemd-run --quiet --unit="$unslow" --on-active="$((10#$4))" --timer-property=AccuracySec=1s \
                    bash -c 'tc qdisc del dev wg0 root 2>/dev/null || true' || {
                    echo "chaos.sh: the timer that ends the fault cannot be armed: no fault" >&2
                    exit 1
                }
            fi
            sudo tc qdisc add dev wg0 root netem delay "${3:?delay}"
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
        sudo systemctl kill --signal=KILL flaminio-node 2>/dev/null || true
        sleep 1
        sudo systemctl reset-failed flaminio-node 2>/dev/null || true
        ;;
    *) die "usage: chaos.sh slow on DELAY [SECONDS] | slow off | kill-node" ;;
esac
