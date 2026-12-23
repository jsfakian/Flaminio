#!/usr/bin/env bash
# Actual A/B and nested lab helpers, with inert operation callbacks. No SSH/fio/device I/O.
# Dynamically sourced production helpers consume the fixture settings and metadata output.
# shellcheck disable=SC2034
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
t=$(mktemp -d /tmp/fl15-ab-failures.XXXXXX)
trap 'rm -rf "${t:?}"' EXIT
export LOCAL_STATE_DIR="$t/lab"
# shellcheck source=../lib.sh
source "$root/scripts/lib.sh"
# Test-only source selection permits controls against isolated copies of the old helpers.
lab_source=${FL15_LAB_SOURCE:-$root/scripts/lab.sh}
# shellcheck source=/dev/null
source "${FL15_AB_SOURCE:-$root/scripts/lab-bench-ab.sh}"
extract() {
    awk -v f="$1() {" 'index($0,f)==1 {on=1} on {print; if ($0=="}" || (index($0,f)==1 && /}$/)) on=0}' "$lab_source"
}
export chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
ensure_identity_active() { :; }
for f in valid_id node_device cmd_node cmd_vol wait_isr_full delete_volume write_reset write_whole write_volume attach_wbench write_integrity write_restore; do
    # shellcheck source=/dev/null
    source <(extract "$f")
done
event() {
    printf '%s\n' "$1" >>"$t/events"
    if [[ $1 == "$FAIL_EVENT" ]] &&
        [[ $(awk -v e="$1" '$0==e {n++} END {print n+0}' "$t/events") == "$FAIL_AT" ]]; then
        return "$FAIL_RC"
    fi
}
node_env() { event env; }
log() { :; }
sleep() { :; }
delete_wbench() { event delete; }
host_drop_caches() { event caches; }
vol_degraded() { event isr || return; echo 0; }
meta_try() { event meta-nodes || return; META_OUT='{"nodes":[{"id":"fl-b","alive":true}]}'; }
metactl() {
    event "meta-$3" || return
    echo '{"volume":{"epoch":1,"chunks":[{"replicas":["fl-b"]}]}}'
}
run_on_vm() {
    local script=${2##*/} action=${3:-}
    if [[ $script == bench-reads.sh && $action == job ]]; then action=read-job; fi
    if [[ $script == bench-writes.sh && $action == job ]]; then action=write-job; fi
    event "$action" || return
    case $action in
        device) echo /dev/ublkb15 ;;
        read-job|write-job) printf 'job\t1000\t1000\t0\t0\t0\n' ;;
    esac
}
vssh() {
    case $2 in
        *pkill*) event fio-stop ;;
        date*) event date || return; echo '2026-01-01 00:00:00' ;;
        *journalctl*) event journal || return; echo 0 ;;
        *) event collect || return; echo '{}' ;;
    esac
}
run_on_host() { event host-reset; }
write_metric() { event metric || return; echo 1000; }
steady_mean() { cat >/dev/null; event steady || return; echo 1000; }
bench_ab_topology() { event topology; }
VOL=vol1 BENCH_HASH=fixture AB_RAW=/fixture/raw AB_SPAN=1G MAX_ROUNDS=1
mkdir -p "$t/results"
cases=0

check_failure() {
    local label=$1 expected=$2 rc=0 value
    shift 2
    [[ -z ${FL15_FAILURE_CASE:-} || $label == "$FL15_FAILURE_CASE" ]] || return 0
    cases=$((cases + 1))
    : >"$t/events"
    # This is deliberately both a substitution and a tested status: errexit cannot help
    # any level of the real helper stack, including cmd_node's loop and write_reset.
    value=$("$@") || rc=$?
    if [[ $rc != "$expected" || -n $value || $(tail -1 "$t/events") != "$FAIL_EVENT" ]]; then
        printf '%s: expected exit %s and no later work/metric; got exit %s, output %q\n' "$label" "$expected" "$rc" "$value" >&2
        cat "$t/events" >&2
        exit 1
    fi
}
read_run() { bench_ab_read fixture job randread 4k 1 1 "$t/results"; }
write_run() { bench_ab_write "${SIDE:-raw}" 1 job randwrite 4k 1 1 "$t/results"; }
# Fresh reset-time admission and every subsequent destructive boundary, with exact SSH255.
for FAIL_RC in 42 255; do
    FAIL_AT=1
    for FAIL_EVENT in env clock-check fio-stop delete down discard host-reset caches write-job whole precondition metric steady collect; do
        check_failure "write/$FAIL_EVENT" "$FAIL_RC" write_run
    done
    # Fail the second job/metric (the steady round), and whole's fresh clock/stop checks.
    FAIL_AT=2
    for FAIL_EVENT in write-job metric; do check_failure "steady/$FAIL_EVENT" "$FAIL_RC" write_run; done
    for FAIL_EVENT in clock-check down; do
        SIDE=flaminio check_failure "whole/$FAIL_EVENT" "$FAIL_RC" write_run
    done
    FAIL_AT=1
    for FAIL_EVENT in down up challenge meta-attach isr device warm caches read-job verify collect; do
        check_failure "read/$FAIL_EVENT" "$FAIL_RC" read_run
    done
    # Shared helper controls catch swallowed failures even when a later loop member succeeds.
    FAIL_EVENT=down check_failure cmd-node "$FAIL_RC" cmd_node down all
    FAIL_EVENT=up check_failure write-volume "$FAIL_RC" write_volume fl-b 1
    FAIL_EVENT=meta-create check_failure volume-create "$FAIL_RC" write_volume fl-b 1
    FAIL_EVENT=down check_failure restore "$FAIL_RC" write_restore fl-b
done
# The existing integrity helper's documented incomplete-check status is 2, not SSH255.
SIDE=flaminio FAIL_AT=1 FAIL_RC=255 FAIL_EVENT=integrity-read check_failure integrity 2 write_run
# volume_nodes and detach_all run in their own substitutions: their failure must stop metadata
# deletion too.
volume_nodes() { event volume-nodes; }
detach_all() { event detach-all; }
for FAIL_EVENT in volume-nodes detach-all; do
    FAIL_AT=1 FAIL_RC=255 check_failure "delete/$FAIL_EVENT" 255 delete_volume wbench fl-b
done
((cases > 0))
printf 'bench-ab-failures-test: %s nested clock/stop/reset/fio/checksum/collection refusals stop without a metric; SSH255 preserved\n' "$cases"
