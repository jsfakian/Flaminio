#!/usr/bin/env bash
# The load of scripts/checks/gray-failure.sh (docs/issues/47), on the target's node. DEV is the volume's device, LOG a
# unique output prefix.
# Usage: gray-failure.sh fill | load SECONDS
#   fill  writes the whole device once
#   load  random reads and random writes for SECONDS, 16 KiB, 4 in flight each: so few that what waits for the lab's
#         1 GbE link does not make a healthy node late. Per second, the mean latency of the reads is in LOG_lat.1.log
#         and of the writes in LOG_lat.2.log, in ns, by this VM's clock
# It fails on any I/O error.
checked_ublk_device "${DEV:?}"
[[ ${LOG:-} =~ ^/tmp/[a-zA-Z0-9._-]+$ ]] || die "LOG must be a name in /tmp"
common=(--filename="$DEV" --ioengine=io_uring --direct=1 --output-format=json --output="$LOG.json")
case "${1:-}" in
    fill) args=(--name=fill --rw=write --bs=1m --iodepth=8) ;;
    load)
        [[ ${2:-} =~ ^[1-9][0-9]{0,3}$ ]] || die "SECONDS must be 1 to 9999"
        args=(--time_based --runtime="$2" --randrepeat=0 --bs=16k --iodepth=4 --write_lat_log="$LOG" --log_avg_msec=1000 --log_unix_epoch=1
            --name=reads --rw=randread --name=writes --rw=randwrite)
        ;;
    *) die "usage: gray-failure.sh fill | load SECONDS" ;;
esac
rc=0
sudo fio "${common[@]}" "${args[@]}" >/dev/null || rc=$?
errors=$(jq -r '[.jobs[] | "\(.jobname): error \(.error)"] | join(", ")' "$LOG.json") || die "fio left no result (exit $rc)"
echo "  $errors"
[[ $rc == 0 && $(jq '(.jobs | length) > 0 and all(.jobs[]; .error == 0)' "$LOG.json") == true ]] || die "an I/O error (fio's exit $rc)"
