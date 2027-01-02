#!/usr/bin/env bash
# A phase-1 node in a lab VM: flaminio-io node as the systemd service "flaminio-node".
# Usage: node.sh clock-check | challenge | up | down | status | list | copies | attach | device | volume-status | maintenance |
#        scrub | default-build | logs | detach | delete
#   up      NODE, LISTEN, META, TRUST_DOMAIN; CLOCK_CONTRACT selects the operator file;
#           FORMAT=1 reformats the data disk; DEVICE overrides the disk the agent claimed;
#           ZERO_COPY=1 serves local reads
#           without copies (and without checksum verification); SCRUB_RATE_MIB (1 to 1024) and
#           SCRUB_PERIOD_HOURS (1 to 87600, or off) set the scrub's rate and period (docs/issues/46)
#   attach  VOLUME, NODE, META: obtain a process-bound handoff as this node's agent;
#           through its control socket (no restart); prints the allocated device path
#   list    prints the control socket's line of the volumes attached here
#   copies [VOLUME]  prints the control socket's line of the chunk copies on this node's store, or of
#           those of one volume: "ok HASH:INDEX:FENCE ...", HASH standing for the volume (docs/issues/13)
#   maintenance  prints the control socket's line of the maintenance targets here (docs/issues/17)
#   scrub start|stop|status  prints the control socket's line: "ok started N", "ok already-running N",
#           "ok stopping N", "ok idle", or "ok JSON" for the status
#   default-build  prints "default build" if the flaminio-io that runs is the installed one, without the
#           lab's corruption fixture; "not running" (exit 3)
#   detach  VOLUME; prints one line: "detached" or "not attached" (exit 0), "not running" (exit 3)
#   delete  VOLUME; prints one line: "deleted <n>" (exit 0), "not running" (exit 3)
# detach and delete stop with exit 1 on anything else; their log goes to stderr.
bin="$HOME/flaminio/dataplane/target/release/flaminio-io"
[[ -z ${FLAMINIO_IO:-} ]] || bin=$(bench_binary "$FLAMINIO_IO")
# On a physical node (lab.sh phys): the root-owned install of scripts/host/phys-node.sh.
[[ ${PHYS_NODE:-0} != 1 ]] || bin=$(phys_io_bin)
id=1
dev=/dev/ublkb$id
unit=flaminio-node
# #74 is not landed. Its second-to-land change must stop first and retain its helper del.
[[ ${PRIVSEP:-0} == 0 ]] || die "privilege separation is not available in this build"
records=/run/flaminio/ublk
[[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || records=${RECORDS_DIR:-$records}

# This run's log only: the journal keeps earlier runs of the unit too.
journal() {
    sudo journalctl -u "$unit" --no-pager -o cat \
        _SYSTEMD_INVOCATION_ID="$(systemctl show -p InvocationID --value "$unit")" 2>/dev/null
}

down() {
    # The kernel does not delete a block device that is mounted: deleting it would wait forever.
    local mounts path name names
    names=$(sudo find "$records" -mindepth 1 -maxdepth 1 -printf '%f\n' 2>/dev/null) || {
        ! sudo test -e "$records" || die "cannot list device records in $records"
        names=""
    }
    local paths=("$dev")
    while IFS= read -r name; do
        [[ $name =~ ^(0|[1-9][0-9]{0,6})$ ]] || continue
        ((name <= 1048575)) || continue
        paths+=("/dev/ublkb$name")
    done <<<"$names"
    for path in "${paths[@]}"; do
        mounts=$(findmnt -rn -S "$path" -o TARGET 2>/dev/null || true)
        [[ -z $mounts ]] || die "$path is mounted (${mounts//$'\n'/, }): unmount it first, or delete the pod that uses it (make csi-undeploy)"
    done
    sudo systemctl stop "$unit"
    # The runtime takes the records lock and validates ownership, no-follow files and
    # matching dead kernel devices. Never turn record contents into shell deletion ids.
    sudo "$bin" cleanup
    sudo systemctl reset-failed "$unit" 2>/dev/null || true
    log "flaminio-node stopped"
}

# up_to VALUE MAX: a whole number from 1 to MAX.
up_to() { [[ $1 =~ ^[1-9][0-9]{0,5}$ ]] && (($1 <= $2)); }

up() {
    : "${NODE:?}" "${LISTEN:?}" "${META:?}" "${TRUST_DOMAIN:?}"
    [[ -x $bin ]] || die "flaminio-io not built; run make deploy"
    [[ -z ${ATTACH:-} && -z ${TOKEN:-} ]] || die "legacy startup ATTACH/TOKEN refused; start unattached, then node.sh attach"
    # Before the node that runs is stopped.
    up_to "${SCRUB_RATE_MIB:-1}" 1024 ||
        die "SCRUB_RATE_MIB must be 1 to 1024, not '$SCRUB_RATE_MIB'"
    [[ ${SCRUB_PERIOD_HOURS:-off} == off ]] || up_to "$SCRUB_PERIOD_HOURS" 87600 ||
        die "SCRUB_PERIOD_HOURS must be 1 to 87600, or off, not '$SCRUB_PERIOD_HOURS'"
    clock_preflight >/dev/null
    sudo modprobe ublk_drv
    systemctl is-active --quiet "$unit" && down
    local args=(node --device "${DEVICE:-$(data_disk)}" --node "$NODE" --listen "$LISTEN" --meta "$META"
        --pki /etc/flaminio/pki --trust-domain "$TRUST_DOMAIN"
        --state-dir "${STATE_DIR:-/var/lib/flaminio}" --max-volumes "${MAX_VOLUMES:-8}"
        --clock-contract "${CLOCK_CONTRACT:-/etc/flaminio/clock-contract.json}")
    [[ -n ${MAX_MAINTENANCE:-} ]] && args+=(--max-maintenance "$MAX_MAINTENANCE")
    [[ -n ${SCRUB_RATE_MIB:-} ]] && args+=(--scrub-rate-mib "$SCRUB_RATE_MIB")
    [[ -n ${SCRUB_PERIOD_HOURS:-} ]] && args+=(--scrub-period-hours "$SCRUB_PERIOD_HOURS")
    [[ ${FORMAT:-0} == 1 ]] && args+=(--format --force)
    # Zero copy: local reads unverified, for measuring (docs/performance-plan.md).
    [[ ${ZERO_COPY:-0} == 1 ]] && args+=(--zero-copy)
    [[ ${NO_VERIFY:-0} == 1 ]] && args+=(--no-verify)
    [[ ${QUEUES:-1} != 1 ]] && args+=(--queues "$QUEUES")
    [[ ${POLL_US:-0} != 0 ]] && args+=(--poll-us "$POLL_US")
    [[ -n ${GATHER_US:-} ]] && args+=(--gather-us "$GATHER_US")
    [[ -n ${COMMIT_TARGET_MIB:-} ]] && args+=(--commit-target-mib "$COMMIT_TARGET_MIB")
    [[ -n ${FLUSH_COALESCE:-} ]] && args+=(--flush-coalesce "$FLUSH_COALESCE")
    [[ ${SYNC_COMMITS:-0} == 1 ]] && args+=(--sync-commits)
    [[ ${PIPELINED_COMMITS:-0} == 1 ]] && args+=(--pipelined-commits)
    [[ ${FIRST_FIT:-0} == 1 ]] && args+=(--first-fit)
    [[ ${DEFER_TASKRUN:-0} == 1 ]] && args+=(--defer-taskrun)
    # One that has crashed is still loaded, and would refuse the new one.
    sudo systemctl reset-failed "$unit" 2>/dev/null || true
    sudo systemd-run --quiet --unit="$unit" --property=Restart=no "$bin" "${args[@]}"
    local ready="serving replicas"
    for _ in $(seq 1 120); do
        journal | grep -E "$ready" >/dev/null && break
        systemctl is-active --quiet "$unit" || { journal | tail -20 >&2; die "flaminio-node exited"; }
        sleep 0.5
    done
    log "$(journal | grep -E 'store ready|target of|serving' | tail -3 | tr '\n' ' ')"
}

attach() {
    volume_id
    [[ -z ${TOKEN:-} && -z ${HANDOFF:-} ]] || die "standalone credentials refused; use NODE/META for an authorized challenge handoff"
    systemctl is-active --quiet "$unit" || die "flaminio-node is not running"
    local path
    path=$(attach_target) || return
    # udev creates the device node just after: until then, a write to the path would create a
    # regular file in /dev (in memory) and every later run would use it instead of the volume.
    local _
    for _ in $(seq 100); do
        [[ -b $path ]] && break
        [[ -e $path ]] && die "$path exists but is not a block device: remove it"
        sleep 0.1
    done
    [[ -b $path ]] || die "$path did not appear within 10 s"
    log "attached $VOLUME: $path"
    printf '%s\n' "$path"
}

# Explicit per-volume status only: the legacy plain status can name another volume.
device() {
    volume_id
    running
    local answer path ok row_volume state rdev instance generation extra
    answer=$(control "status $VOLUME") || return
    read -r ok row_volume state path rdev instance generation extra <<<"$answer"
    [[ $ok == ok && $row_volume == "$VOLUME" && $state == running && -z $extra &&
       $rdev =~ ^[0-9]+:[0-9]+$ && $instance =~ ^[1-9][0-9]*$ && $generation =~ ^[1-9][0-9]*$ && $answer != *$'\n'* ]] ||
        die "$VOLUME has no running device: $answer"
    ublk_device "$path" || return
    printf '%s\n' "$path"
}

# A node that is not running: says so, and exits 3.
running() {
    systemctl is-active --quiet "$unit" && return
    echo "not running"
    exit 3
}

# VOLUME goes into the control socket's line: ids only (domain.ValidID).
volume_id() {
    : "${VOLUME:?}"
    [[ $VOLUME =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]] || die "'$VOLUME' is not a volume id"
}

detach() {
    volume_id
    running
    local answer
    answer=$(control "detach $VOLUME")
    case $answer in
        ok*) echo detached ;;
        *"not attached"*) echo "not attached" ;;
        *) die "detach $VOLUME: $answer" ;;
    esac
}

# Deletes this node's replicas of VOLUME (already deleted from the metadata service).
delete() {
    volume_id
    running
    local answer
    answer=$(control "delete $VOLUME")
    [[ $answer =~ ^ok\ ([0-9]+)\ replicas\ deleted$ ]] || die "delete $VOLUME: $answer"
    log "$VOLUME: ${answer#ok }"
    echo "deleted ${BASH_REMATCH[1]}"
}

# The chunk copies here; it only reads.
copies() {
    [[ -z ${1:-} ]] || VOLUME=$1 volume_id
    running
    local answer
    answer=$(control "copies${1:+ $1}")
    [[ $answer == ok || $answer == "ok "* ]] || die "copies: $answer"
    printf '%s\n' "$answer"
}

# The pass that checks this disk's stored blocks (docs/issues/46).
scrub() {
    [[ ${1:-} =~ ^(start|stop|status)$ ]] || die "usage: node.sh scrub start|stop|status"
    running
    local answer
    answer=$(control "scrub $1") || answer=""
    case $answer in
        "ok "*) printf '%s\n' "$answer" ;;
        "" | "error: no answer"*) die "scrub $1: no answer: a start or a stop may still have happened" ;;
        *) die "scrub $1: $answer" ;;
    esac
}

# For a measurement: what runs here is the installed flaminio-io, and it has no fixture. A fixture build
# that is installed runs only from the node's next start, so the answer alone would not show it.
default_build() {
    running
    local pid answer proc=/proc
    [[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || proc=${PROC_ROOT:-$proc} bin=${IO_BIN:-$bin}
    pid=$(systemctl show -p MainPID --value "$unit")
    [[ $pid =~ ^[1-9][0-9]*$ ]] || die "$unit has no main process"
    sudo cmp -s "$proc/$pid/exe" "$bin" || die "what runs is not the installed $bin: start the node again (another build was installed since, or it runs an archived one)"
    answer=$(control "fixture status") || die "the node does not answer"
    [[ $answer == "error: invalid command arguments" ]] || die "no default build: fixture status says '$answer' (make deploy without LAB_TOOLS, then start the node again)"
    echo "default build"
}

status() {
    echo "  flaminio-node: $(systemctl is-active "$unit" 2>/dev/null)"
    if systemctl is-active --quiet "$unit"; then control list; fi
    journal | tail -4 | sed 's/^/  /'
}

case "${1:-status}" in
    clock-check) clock_preflight ;;
    challenge) attach_challenge ;;
    up) up ;;
    down) down ;;
    status) status ;;
    logs) journal ;;
    attach) attach ;;
    device) device ;;
    volume-status) volume_id; running; control "status $VOLUME" ;;
    list) running; control list ;;
    copies) copies "${2:-}" ;;
    maintenance) running; control maintenance ;;
    scrub) scrub "${2:-}" ;;
    default-build) default_build ;;
    detach) detach ;;
    delete) delete ;;
    *) die "usage: node.sh clock-check|challenge|up|down|status|list|copies|attach|device|volume-status|maintenance|scrub|default-build|logs|detach|delete" ;;
esac
