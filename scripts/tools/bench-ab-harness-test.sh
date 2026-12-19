#!/usr/bin/env bash
# shellcheck disable=SC2218
# Fake backend campaign: verifies sequencing/bindings without build/archive/SSH/fio effects.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
# This fixture intentionally replaces sourced backends after checking the real build helper.
# shellcheck disable=SC2218
if [[ ${FL15_CHILD:-0} != 1 ]]; then
    t=$(mktemp -d /tmp/fl15-ab.XXXXXX)
    trap 'rm -rf "${t:?}"' EXIT
    FL15_CHILD=1 STATE=$t LOCAL_STATE_DIR="$t/lab" bash "$0"
    exit
fi
: "${STATE:?}"
# shellcheck source=../lib.sh
source "$root/scripts/lib.sh"
# shellcheck source=../lab-bench-ab.sh
source "$root/scripts/lab-bench-ab.sh"
extract() {
    awk -v f="$1() {" 'index($0,f)==1 {on=1} on {print; if ($0=="}" || (index($0,f)==1 && /}$/)) on=0}' "$root/scripts/lab.sh"
}
export chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
ensure_identity_active() { :; }
for f in valid_id node_device node_env meta_endpoints chunks_on write_metric steady_mean; do
    # shellcheck source=/dev/null
    source <(extract "$f")
done
# Keep the real single-run implementation for a separate helper fixture below.
declare -f bench_ab_write >"$STATE/real-write"
: >"$STATE/events"
record() { printf '%s\n' "$*" >>"$STATE/events"; }
vssh() {
    record "ssh $*"
    if [[ $2 == *'tar -xf'* ]]; then cat >/dev/null; fi
    [[ $2 != cat* ]] || echo '{"jobs":[]}'
}
run_on_vm() {
    local vm=$1 script=${2##*/} action=${3:-}
    record "run ${BENCH_HASH:-deployed} $vm $script $action"
    case "$script $action" in
        'bench-build.sh '*) printf '/fixture/.flaminio-bench/%s/dataplane/target/release/flaminio-io\n' "$FAKE_HASH" ;;
        'node.sh device') echo /dev/ublkb15 ;;
        'node.sh clock-check') [[ ${REFUSE_PROFILE:-0} == 0 ]] ;;
        'bench-reads.sh disk') echo /fixture/raw ;;
        'bench-reads.sh range') echo '0 1 1073741824 107374182400' ;;
        'bench-reads.sh job'|'bench-writes.sh job')
            printf '%s\t1000\t1000\t10\t20\t0\n' "${6}"
            ;;
        'bench-reads.sh verify') [[ ${REFUSE_VERIFY:-0} == 0 ]] || return 42 ;;
    esac
    return 0
}
# Pinned archive mechanics: every remote path uses only the full hash, the build root is
# outside deploy, and the binary returned by the fake guest is retained per node/hash.
git() { [[ $3 == archive ]] || return 1; printf 'fake archive'; }
FAKE_HASH=$(printf 'a%.0s' {1..40})
bench_build fl-a "$FAKE_HASH"
[[ ${BENCH_BIN[fl-a,$FAKE_HASH]} == /fixture/.flaminio-bench/"$FAKE_HASH"/dataplane/target/release/flaminio-io ]]
rg -q "tar -xf - -C ~/.flaminio-bench/$FAKE_HASH" "$STATE/events"
# The campaign runs the real ordering loops, with only work-producing backend operations fake.
unset -f git
bench_build() { record "build $1 $2"; BENCH_BIN[$1,$2]="/fixture/.flaminio-bench/$2/dataplane/target/release/flaminio-io"; }
cmd_vol() { record "volume $VOL $*"; }
host_drop_caches() { record "drop $*"; }
write_start() { record "write-start $*"; }
write_restore() { record "write-restore $*"; }
release_lab_volume() { record release; }
wait_isr_full() { record "wait-isr $VOL"; }
bench_ab_write() { record "write $*"; echo 900; }
metactl() {
    record "meta $*"
    echo '{"volume":{"sizeBytes":1073741824,"chunks":[{"replicas":["fl-b","fl-a"]}]}}'
}
export A=HEAD B=2ffc555be9dae2f99ce758d32af22cf50b5c9546 VOL=vol1
: >"$STATE/events"
cmd_bench_ab >"$STATE/out"
python3 - "$STATE/events" "$LOCAL_STATE_DIR" <<'PY'
import json,pathlib,sys
lines=pathlib.Path(sys.argv[1]).read_text().splitlines()
checks=[i for i,l in enumerate(lines) if l.endswith('node.sh clock-check')]
starts=[i for i,l in enumerate(lines) if l.endswith('node.sh up')]
assert len(checks)==6 and max(checks)<min(starts)
firstwrite=next(i for i,l in enumerate(lines) if l.startswith('write-start '))
reads=[i for i,l in enumerate(lines) if 'bench-reads.sh job' in l]
assert len(reads)==27 and max(reads)<firstwrite
assert all(l=='write-start fl-b' for l in lines if l.startswith('write-start '))
writes=[l.split() for l in lines if l.startswith('write ')]
assert len(writes)==24, writes
assert sum(w[1]=='raw' for w in writes)==6 # shared raw 4K run for RF1 + RF2
runs=list(pathlib.Path(sys.argv[2]).glob('bench/ab-*/runs.tsv'))
rows=[l.split('\t') for l in runs[0].read_text().splitlines()[1:]]
for job in {r[2] for r in rows}:
    for rep,order in [('1',['raw','A','B']),('2',['raw','B','A']),('3',['raw','A','B'])]:
        assert [r[1] for r in rows if r[0]==rep and r[2]==job]==order,(job,rep)
summary=json.loads(runs[0].with_name('summary.json').read_text())
assert len(summary)==6 and all(x['status']=='PASS' for x in summary)
PY
# The actual W1/W2 helper calls every reset/whole/check on fl-b, and reacquires the path
# after write_whole instead of reusing the device that reset just ended.
# shellcheck source=/dev/null
source "$STATE/real-write"
# shellcheck disable=SC2317  # bench_ab_write calls it
write_reset() { record "reset $*"; }
write_whole() { record "whole $*"; }
write_integrity() { record "integrity $*"; }
sleep() { :; }
mkdir -p "$STATE/single"
BENCH_HASH=$FAKE_HASH AB_RAW=/fixture/raw bench_ab_write flaminio 2 4k randwrite 4k 1 1 "$STATE/single" >"$STATE/value"
[[ $(cat "$STATE/value") == 1000 ]]
rg -qx 'reset fl-b flaminio 2' "$STATE/events"
rg -qx 'whole fl-b flaminio 2' "$STATE/events"
rg -qx 'integrity fl-b' "$STATE/events"
# Exercise the campaign caller's tested-status context too: a helper refusal must not
# become a TSV value or a summary, and no later campaign phase may start.
: >"$STATE/events"
rc=0
LOCAL_STATE_DIR="$STATE/refused-read" REFUSE_VERIFY=1 cmd_bench_ab >"$STATE/refused-out" || rc=$?
[[ $rc == 42 ]]
if rg -q '^write-start ' "$STATE/events"; then echo 'write phase followed a read checksum refusal' >&2; exit 1; fi
[[ -z $(find "$STATE/refused-read" -name summary.json -print) ]]
write_reset() { record 'reset-refused'; return 255; }
: >"$STATE/events"
rc=0
LOCAL_STATE_DIR="$STATE/refused-write" cmd_bench_ab >"$STATE/refused-out" || rc=$?
[[ $rc == 255 && $(tail -1 "$STATE/events") == reset-refused ]]
[[ -z $(find "$STATE/refused-write" -name summary.json -print) ]]
if rg -q $'\twrite-' "$STATE/refused-write"/bench/*/runs.tsv; then echo 'accepted refused write metric' >&2; exit 1; fi
echo 'bench-ab-harness-test: pinned archives, all-profile admission before startup, reads before resets, alternating sides, shared raw, RF2 placement and W1/W2 bindings pass'
bash "$root/scripts/tools/bench-node-test.sh"
bash "$root/scripts/tools/bench-ab-failures-test.sh"
