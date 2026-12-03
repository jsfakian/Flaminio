# shellcheck shell=bash
# Sourced by lab.sh; all execution remains behind an explicit operator command.
cmd_multi_vol() {
    local second=${VOL2:-vol2} size=${SIZE:-4G} duration=${MULTI_SECONDS:-660}
    local dir tag dev1 dev2 dev seed prefix p1 p2 rc=0 prefix1 prefix2 state start
    if ! valid_id "$VOL" || ! valid_id "$second" || [[ $VOL == "$second" ]]; then die "invalid VOL/VOL2"; fi
    if ! [[ $duration =~ ^[1-9][0-9]{2,5}$ ]] || ((duration < 600)); then die "MULTI_SECONDS must be at least 600"; fi
    tag=$(date +%Y%m%dT%H%M%S)-$$
    dir="$LOCAL_STATE_DIR/multi-vol-$tag"
    mkdir -p "$dir/one" "$dir/two"
    ensure_nodes
    VOL=$second cmd_vol create
    cmd_vol attach a
    VOL=$second cmd_vol attach a
    dev1=$(node_device "$VM_A" "$VOL")
    dev2=$(node_device "$VM_A" "$second")
    [[ $dev1 != "$dev2" ]] || die "two volumes named the same device"
    prefix1="/tmp/flaminio-multi-$tag-one"
    prefix2="/tmp/flaminio-multi-$tag-two"
    for state in one two; do
        if [[ $state == one ]]; then dev=$dev1 seed=7410 prefix=$prefix1; else dev=$dev2 seed=7411 prefix=$prefix2; fi
        ENV_VARS=$(guest_env "DEV=$dev" "SEED=$seed" "SIZE=$size" "LOG=$prefix" "MULTI_SECONDS=$duration") \
            run_detached "$VM_A" "$SCRIPTS/guest/multi-load.sh" run >"$dir/$state.log" 2>&1 &
        if [[ $state == one ]]; then p1=$!; else p2=$!; fi
    done
    wait "$p1" || rc=$?
    wait "$p2" || rc=$?
    ((rc == 0)) || die "multi-volume verification failed: $dir"
    for state in one two; do
        if [[ $state == one ]]; then dev=$dev1 seed=7410 prefix=$prefix1; else dev=$dev2 seed=7411 prefix=$prefix2; fi
        ENV_VARS=$(guest_env "DEV=$dev" "SEED=$seed" "SIZE=$size" "LOG=$prefix") \
            run_on_vm "$VM_A" "$SCRIPTS/guest/multi-load.sh" collect | tar -xzf - -C "$dir/$state"
    done
    python3 "$SCRIPTS/tools/multi-volume-report.py" "$dir/one" "$dir/two" | tee "$dir/measurement.json"
    run_on_vm "$VM_A" "$SCRIPTS/guest/node.sh" logs >"$dir/node.log"
    grep 'engine max lock wait .*max heartbeat lateness' "$dir/node.log" >"$dir/engine-maxima.txt" || die "missing engine maxima"
    python3 - "$dir/engine-maxima.txt" <<'PY'
import re,sys
pairs=[tuple(map(float,m)) for m in re.findall(r'engine max lock wait ([0-9.]+) ms; max heartbeat lateness ([0-9.]+) ms',open(sys.argv[1]).read())]
if not pairs or max(max(p) for p in pairs)>=100: sys.exit('engine lock/heartbeat maximum is not under 100ms')
PY
    # A separate finite load checks isolation. Wait until it has entered its fio invocation,
    # and reject a size that finishes before deposition rather than claiming coverage.
    prefix="/tmp/flaminio-multi-$tag-depose"
    write_load "$VM_A" "$dev2" 7411 "$size" "$prefix" >"$dir/depose-load.log" 2>&1 &
    p2=$!
    start=$SECONDS
    until vssh "$VM_A" "test -e $(printf %q "$prefix.started")"; do
        ((SECONDS - start < 60)) || { wait "$p2" || true; die "isolation load did not start"; }
        sleep 1
    done
    run_on_vm "$VM_B" "$SCRIPTS/guest/node.sh" challenge >/dev/null
    metactl "$VM_A" "$VM_A" attach "$VOL" "$VM_B" >/dev/null
    start=$SECONDS
    while true; do
        state=$(ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$VM_A" "$SCRIPTS/guest/node.sh" volume-status)
        [[ $state == "ok $VOL stopping "* ]] && break
        ((SECONDS - start < 60)) || { wait "$p2" || true; die "$VOL did not enter stopping"; }
        sleep 1
    done
    if vssh "$VM_A" "test -e $(printf %q "$prefix.times")"; then
        wait "$p2" || true
        die "isolation load ended before deposition; increase SIZE"
    fi
    # Explicit detach on fl-a; cmd_vol attach would first detach it elsewhere.
    ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$VM_A" "$SCRIPTS/guest/node.sh" detach
    wait "$p2" || die "other volume failed during deposition/detach"
    log "multi-volume measurements and isolation result: $dir"
}
