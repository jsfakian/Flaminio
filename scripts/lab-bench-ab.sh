# shellcheck shell=bash
# S12: operator-invoked A/B campaign. No work occurs when this file is sourced.
declare -A BENCH_BIN=()
# lab.sh assigns these before any campaign runs; keep a default for shellcheck -x.
: "${chunk_replica_nodes:=if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end}"

bench_revision() {
    local hash
    hash=$(git -C "$REPO_ROOT" rev-parse --verify --end-of-options "$1^{commit}") || die "unresolved benchmark revision: $1"
    [[ $hash =~ ^[0-9a-f]{40}$ ]] || die "benchmark revision did not resolve to a full commit"
    printf '%s\n' "$hash"
}

bench_build() {
    local vm=$1 hash=$2 path
    [[ $hash =~ ^[0-9a-f]{40}$ ]] || die "invalid benchmark commit"
    # All interpolated path components are validated hashes. Never unpack into deploy's tree.
    vssh "$vm" "set -e; test ! -L ~/.flaminio-bench; mkdir -p ~/.flaminio-bench/$hash;
        test ! -L ~/.flaminio-bench/$hash" || return
    git -C "$REPO_ROOT" archive "$hash" | vssh "$vm" "tar -xf - -C ~/.flaminio-bench/$hash" || return
    path=$(ENV_VARS=$(guest_env "BENCH_HASH=$hash") run_on_vm "$vm" "$SCRIPTS/guest/bench-build.sh") || return
    [[ $path == /*/.flaminio-bench/"$hash"/dataplane/target/release/flaminio-io && $path != *$'\n'* ]] || die "invalid archived binary path"
    BENCH_BIN[$vm,$hash]=$path
}

bench_switch() {
    local next=$1 vm env
    # Stop with the scripts of the build currently running, before selecting the next one.
    for vm in "$VM_B" "$VM_A" "$VM_C"; do
        run_on_vm "$vm" "$SCRIPTS/guest/node.sh" down >/dev/null || return
    done
    BENCH_HASH=$next
    ensure_identity_active
    for vm in "$VM_A" "$VM_C" "$VM_B"; do
        env=$(node_env "$vm") || return
        ENV_VARS=$env run_on_vm "$vm" "$SCRIPTS/guest/node.sh" up >/dev/null || return
    done
}

bench_ab_read() {
    local hash=$1 name=$2 rw=$3 bs=$4 qd=$5 rep=$6 dir=$7 dev row
    # These helpers also run inside command substitutions, where errexit is disabled.
    bench_switch "$hash" || return
    cmd_vol attach b >/dev/null || return
    wait_isr_full || return
    dev=$(node_device "$VM_B" "$VOL") || return
    run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" warm "$dev" "$AB_SPAN" >/dev/null || return
    host_drop_caches "$VM_B" || return
    row=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" job "$dev" 0 "$AB_SPAN" "$name" "$rw" "$bs" "$qd" \
        "${RUNTIME:-30}" "/tmp/ab-read-$name-$rep.json" 1) || return
    run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" verify "$dev" "$AB_SPAN" >>"$dir/integrity.txt" || return
    vssh "$VM_B" "cat /tmp/ab-read-$name-$rep.json" >"$dir/$name-$rep-$hash.json" || return
    printf '%s\n' "$row"
}

bench_ab_topology() {
    local rf=$1 out=$2
    VOL=wbench wait_isr_full || return
    metactl "$VM_A" "$VM_A" get wbench >"$out" || return
    jq -e --arg b "$VM_B" --arg a "$VM_A" --arg c "$VM_C" --argjson rf "$rf" \
        "all(.volume.chunks[]; ($chunk_replica_nodes | length) == \$rf and ($chunk_replica_nodes | index(\$b)) != null and
            (\$rf == 1 or any(($chunk_replica_nodes)[]; . == \$a or . == \$c)))" "$out" >/dev/null || die "unexpected benchmark placement"
}

# One standard W1/W2 run, preserving empty-state guards, whole-disk write and steady window.
bench_ab_write() {
    local side=$1 rf=$2 name=$3 rw=$4 bs=$5 qd=$6 rep=$7 dir=$8 dev row fresh mean="" k
    local max=${MAX_ROUNDS:-12} round=${ROUND:-60}
    write_reset "$VM_B" "$side" "$rf" >/dev/null || return
    if [[ $side != raw ]]; then
        bench_ab_topology "$rf" "$dir/topology-$rep-$side-$rf-$BENCH_HASH-fresh.json" || return
    fi
    if [[ $side == raw ]]; then dev=$AB_RAW; else dev=$(node_device "$VM_B" wbench) || return; fi
    row=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-writes.sh" job "$dev" 16G "$name" "$rw" "$bs" "$qd" "$round" /tmp/ab-write.json) || return
    fresh=$(write_metric "$bs" "$row") || return
    write_whole "$VM_B" "$side" "$rf" >/dev/null || return
    if [[ $side != raw ]]; then
        bench_ab_topology "$rf" "$dir/topology-$rep-$side-$rf-$BENCH_HASH-steady.json" || return
        dev=$(node_device "$VM_B" wbench) || return
    fi
    run_on_vm "$VM_B" "$SCRIPTS/guest/bench-writes.sh" precondition "$dev" 16G >/dev/null || return
    sleep "${SETTLE:-300}" || return
    : >"$dir/window" || return
    for k in $(seq 1 "$max"); do
        row=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-writes.sh" job "$dev" 16G "$name" "$rw" "$bs" "$qd" "$round" /tmp/ab-write.json) || return
        write_metric "$bs" "$row" >>"$dir/window" || return
        printf '%s\t%s\t%s\t%s\t%s\n' "$rep" "$side-rf$rf-$BENCH_HASH" "$name" "$k" "$row" >>"$dir/rounds.tsv" || return
        vssh "$VM_B" 'cat /tmp/ab-write.json' >"$dir/write-$name-rf$rf-$rep-$side-$BENCH_HASH-$k.json" || return
        mean=$(steady_mean <"$dir/window") || return
        [[ -n $mean ]] && break
    done
    [[ -n $mean ]] || die "$name: steady state not reached; measurement incomplete"
    if [[ $side == flaminio ]]; then write_integrity "$VM_B" >>"$dir/integrity.txt" || return; fi
    log "$name RF$rf $side: fresh $fresh, steady $mean after $k rounds"
    printf '%s\n' "$mean"
}

bench_ab_needs_extra() {
    python3 "$SCRIPTS/tools/bench-ab-report.py" "$1" --job "$2" --needs-extra
}

cmd_bench_ab() {
    : "${A:?set A to the baseline revision}" "${B:?set B to the candidate revision}"
    local ah bh hash vm dir rep side name rw bs qd row value rf order need rc chunks env
    # Dynamically scoped settings consumed by node_env and the existing write helpers.
    # shellcheck disable=SC2034
    local BENCH_HASH="" ZERO_COPY=1 NO_VERIFY=0 QUEUES=1 POLL_US=0 NUMJOBS=1 FORMAT=0
    local AB_RAW AB_SPAN AB_OFF AB_LEN size range first end total disk_bytes reference
    ah=$(bench_revision "$A") || return
    bh=$(bench_revision "$B") || return
    if ! valid_id "$VOL" || [[ $VOL != vol1 ]]; then die "bench-ab reads vol1 before the write campaign"; fi
    [[ ${PRIVSEP:-0} == 0 ]] || die "bench-ab requires direct mode"
    dir="$LOCAL_STATE_DIR/bench/ab-$ah-$bh-$(date +%Y%m%dT%H%M%S)"
    mkdir -p "$dir" || return
    # Build and qualify both binaries on all peers before startup or any implicit format.
    for hash in "$ah" "$bh"; do
        for vm in "$VM_A" "$VM_B" "$VM_C"; do
            bench_build "$vm" "$hash" || return
            env=$(node_env "$vm") || return
            ENV_VARS="$env $(guest_env "FLAMINIO_IO=${BENCH_BIN[$vm,$hash]}")" \
                run_on_vm "$vm" "$SCRIPTS/guest/node.sh" clock-check >/dev/null || return
        done
    done
    printf '%s\n%s\n' "$ah" "$bh" >"$dir/revisions" || return
    printf 'rep\tside\tjob\tvalue\n' >"$dir/runs.tsv" || return
    release_lab_volume || return
    bench_switch "$ah" || return
    cmd_vol attach b >/dev/null || return
    wait_isr_full || return
    chunks=$(chunks_on "$VM_B") || return
    total=$(metactl "$VM_A" "$VM_A" get "$VOL" | jq '.volume.chunks | length') || return
    [[ $chunks == "$total" ]] || die "vol1 needs local replicas on fl-b"
    size=$(metactl "$VM_A" "$VM_A" get "$VOL" | jq -r '.volume.sizeBytes') || return
    if ! [[ $size =~ ^[1-9][0-9]*$ ]] || ((size % (1 << 30))); then die "vol1 size is not whole GiB"; fi
    AB_SPAN=$((size >> 30))G
    vm=$(node_device "$VM_B" "$VOL") || return
    AB_RAW=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" disk) || return
    run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" fill "$vm" "$AB_SPAN" || return
    range=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" range "$vm" "$AB_SPAN" "$AB_RAW") || return
    read -r first end total disk_bytes <<<"$range"
    reference=$(bench_reference "$AB_SPAN" "$first" "$end" "$total" "$disk_bytes") || return
    read -r AB_OFF AB_LEN <<<"$reference"
    for row in 'read-4k-qd1 randread 4k 1' 'read-4k-qd32 randread 4k 32' 'read-1m-qd8 read 1m 8'; do
        read -r name rw bs qd <<<"$row"
        for rep in 1 2 3 4; do
            if ((rep == 4)); then
                rc=0
                bench_ab_needs_extra "$dir/runs.tsv" "$name" || rc=$?
                case $rc in 0) ;; 1) break ;; *) return "$rc" ;; esac
            fi
            host_drop_caches "$VM_B" || return
            row=$(run_on_vm "$VM_B" "$SCRIPTS/guest/bench-reads.sh" job "$AB_RAW" "${AB_OFF}G" "${AB_LEN}G" "$name" "$rw" "$bs" "$qd" "${RUNTIME:-30}" /tmp/ab-raw-read.json 1) || return
            vssh "$VM_B" 'cat /tmp/ab-raw-read.json' >"$dir/raw-$name-$rep.json" || return
            if [[ $bs == 1m ]]; then value=$(cut -f3 <<<"$row") || return; else value=$(cut -f2 <<<"$row") || return; fi
            printf '%s\traw\t%s\t%s\n' "$rep" "$name" "$value" >>"$dir/runs.tsv" || return
            order='A B'; ((rep % 2)) || order='B A'
            for side in $order; do
                if [[ $side == A ]]; then hash=$ah; else hash=$bh; fi
                row=$(bench_ab_read "$hash" "$name" "$rw" "$bs" "$qd" "$rep" "$dir") || return
                # bench_ab_read runs in a substitution; retain which archived build is live.
                BENCH_HASH=$hash
                if [[ $bs == 1m ]]; then value=$(cut -f3 <<<"$row" | tail -1) || return; else value=$(cut -f2 <<<"$row" | tail -1) || return; fi
                printf '%s\t%s\t%s\t%s\n' "$rep" "$side" "$name" "$value" >>"$dir/runs.tsv" || return
            done
        done
    done
    # Reads are complete before write_start deletes vol1 and any reset of fl-b.
    write_start "$VM_B" || return
    for row in '4k randwrite 4k 1' '1m write 1m 8'; do
        read -r name rw bs qd <<<"$row"
        for rep in 1 2 3 4; do
            if ((rep == 4)); then
                need=0
                for rf in 1 2; do
                    [[ $rf == 1 || $name == 4k ]] || continue
                    rc=0
                    bench_ab_needs_extra "$dir/runs.tsv" "write-$name-rf$rf" || rc=$?
                    case $rc in 0) need=1 ;; 1) ;; *) return "$rc" ;; esac
                done
                ((need)) || break
            fi
            bench_switch "$ah" || return
            value=$(bench_ab_write raw 1 "$name" "$rw" "$bs" "$qd" "$rep" "$dir") || return
            printf '%s\traw\twrite-%s-rf1\t%s\n' "$rep" "$name" "$value" >>"$dir/runs.tsv" || return
            if [[ $name == 4k ]]; then printf '%s\traw\twrite-4k-rf2\t%s\n' "$rep" "$value" >>"$dir/runs.tsv" || return; fi
            order='A B'; ((rep % 2)) || order='B A'
            for rf in 1 2; do
                [[ $rf == 1 || $name == 4k ]] || continue
                for side in $order; do
                    if [[ $side == A ]]; then hash=$ah; else hash=$bh; fi
                    bench_switch "$hash" || return
                    value=$(bench_ab_write flaminio "$rf" "$name" "$rw" "$bs" "$qd" "$rep" "$dir") || return
                    # No revision switch occurs inside the write measurement.
                    printf '%s\t%s\twrite-%s-rf%s\t%s\n' "$rep" "$side" "$name" "$rf" "$value" >>"$dir/runs.tsv" || return
                done
            done
        done
    done
    write_restore "$VM_B" || return
    log "A/B results: $dir"
    python3 "$SCRIPTS/tools/bench-ab-report.py" "$dir/runs.tsv" | tee "$dir/summary.json"
}
