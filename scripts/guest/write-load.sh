#!/usr/bin/env bash
# A finite random permutation of SIZE (from OFFSET on), followed by verification of every written block.
# Repeating with VERIFY_ONLY=1 requires the same SEED and SIZE. LOG is a unique output
# prefix: fio JSON, one-second completion logs and measured start/end times sit beside it.
dev=${DEV:-/dev/ublkb0}
checked_ublk_device "$dev"
seed=${SEED:-7410}
size=${SIZE:-4G}
[[ $seed =~ ^[1-9][0-9]{0,8}$ ]] || die "SEED must be a positive decimal integer"
[[ $size =~ ^[1-9][0-9]*[KMG]?$ ]] || die "SIZE must be a positive size such as 4G"
bytes=$(numfmt --from=iec "$size") || die "SIZE is too large"
offset=${OFFSET:-0}
[[ $offset =~ ^(0|[1-9][0-9]*[KMG]?)$ ]] || die "OFFSET must be 0 or a size such as 64M"
((bytes >= 65536 && bytes % 65536 == 0)) || die "SIZE must contain whole 64 KiB blocks"
log_prefix=${LOG:-/tmp/write-verify-${dev##*/}-$(date +%s%N)-$$}
[[ $log_prefix == /* && $log_prefix != *$'\n'* ]] || die "LOG must be an absolute output prefix"
extra=()
[[ ${VERIFY_ONLY:-0} == 1 ]] && extra=(--verify_only)
start=$(date +%s%3N)
printf '%s\n' "$start" >"$log_prefix.started"
rc=0
# No runtime/time_based/io_size cutoff: fio's random map visits the entire size once.
sudo fio --name=write-verify --filename="$dev" --rw=randwrite --bs=64k --offset="$offset" --size="$size" \
    --ioengine=io_uring --direct=1 --iodepth=16 --verify=crc32c --do_verify=1 --verify_fatal=1 \
    --randseed="$seed" "${extra[@]}" --write_iops_log="$log_prefix" --log_avg_msec=1000 \
    --log_unix_epoch=1 --output-format=json --output="$log_prefix.json" >/dev/null || rc=$?
end=$(date +%s%3N)
printf '%s %s\n' "$start" "$end" >"$log_prefix.times"
jq -r '.jobs[0] | "  wrote \(.write.io_bytes/1048576|floor) MiB, verified \(.read.io_bytes/1048576|floor) MiB, errors \(.error); p99 write \(.write.clat_ns.percentile["99.000000"] // 0) ns, read \(.read.clat_ns.percentile["99.000000"] // 0) ns"' "$log_prefix.json"
exit "$rc"
