#!/usr/bin/env bash
# shellcheck disable=SC2218
# Real campaign/fault ordering with an entirely fake VM, fio, metadata and archive backend.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
t=$(mktemp -d /tmp/fl15-flow.XXXXXX)
trap 'rm -rf "${t:?}"' EXIT
export LOCAL_STATE_DIR="$t/lab"
# shellcheck source=../lib.sh
source "$root/scripts/lib.sh"
# shellcheck source=../lab-multi.sh
source "$root/scripts/lab-multi.sh"
extract() {
    awk -v f="$1() {" 'index($0,f)==1 {on=1} on {print; if ($0=="}" || (index($0,f)==1 && /}$/)) on=0}' "$root/scripts/lab.sh"
}
for f in valid_id node_device cmd_node_fault cmd_node_fault_both load_covers; do
    # shellcheck source=/dev/null
    source <(extract "$f")
done
record() { printf '%s\n' "$*" >>"$t/events"; }
env_value() {
    local word
    for word in ${ENV_VARS:-}; do [[ $word != "$1="* ]] || { printf '%s\n' "${word#*=}"; return; }; done
}
ensure_nodes() { record ensure; }
cmd_vol() { record "vol $VOL $*"; }
wait_isr_full() { record "isr $VOL"; }
cmd_node() { record "node $*"; [[ $* != 'up b' ]] || touch "$t/restarted"; }
sleep() { :; }
metactl() { record "meta $*"; touch "$t/deposed"; }
run_on_vm() {
    local vm=$1 action=$3 volume prefix
    volume=$(env_value VOLUME)
    record "guest $vm $action $volume"
    case $action in
        device)
            if [[ $vm == "$VM_B" ]]; then echo /dev/ublkb18
            elif [[ $volume == vol1 ]]; then echo /dev/ublkb15; else echo /dev/ublkb16; fi
            ;;
        collect) prefix=$(env_value LOG); tar -C "$t/${prefix##*/}" -czf - . ;;
        logs) echo 'flaminio-io: engine max lock wait 1.0 ms; max heartbeat lateness 2.0 ms' ;;
        volume-status) echo "ok $volume stopping /dev/ublkb15 1:15 2 3" ;;
        detach) touch "$t/detached"; echo detached ;;
    esac
}
run_detached() {
    local prefix dev seed size
    prefix=$(env_value LOG); dev=$(env_value DEV); seed=$(env_value SEED); size=$(env_value SIZE)
    mkdir -p "$t/${prefix##*/}"
    record "campaign $dev $seed $size"
    python3 - "$t/${prefix##*/}" "$dev" "$seed" <<'PY'
import json,pathlib,sys
p=pathlib.Path(sys.argv[1]);(p/'settings').write_text(f'{sys.argv[2]} {sys.argv[3]} 4G\n')
(p/'start.monotonic').write_text('0');(p/'end.monotonic').write_text('610000000000')
(p/'round-1.times').write_text('1000000 1610000\n')
s={'io_bytes':4*1024**3,'clat_ns':{'percentile':{'99.000000':100}}}
(p/'round-1.json').write_text(json.dumps({'jobs':[{'error':0,'read':s,'write':s}]}))
(p/'round-1_iops.1.log').write_text(''.join(f'{t}, 100, 1, 0\n' for t in range(1000000,1610001,1000)))
PY
}
vssh() {
    case "$2" in
        date)
            if [[ -e $t/cut ]]; then echo 150; else touch "$t/cut"; echo 110; fi
            ;;
        cat\ *) echo '100 200' ;;
        test\ -e\ *.started) return 0 ;;
        test\ -e\ *.times) return 1 ;;
        *) record "unexpected ssh $*"; return 1 ;;
    esac
}
write_load() {
    record "load $1 $2 $3 $4 $5 ${6:-0}"
    if [[ ${6:-0} == 1 ]]; then record "verified $2"; return; fi
    local gate=restarted
    [[ $5 != *-depose ]] || gate=detached
    # A bounded fake wait lets the real controller function reach the required fault/detach.
    for _ in {1..100}; do
        if [[ -e $t/$gate ]]; then record "finished $2"; return; fi
        command sleep .02
    done
    return 1
}
: >"$t/events"
VOL=vol1 VOL2=vol2 SIZE=4G MULTI_SECONDS=660 cmd_multi_vol >"$t/out"
python3 - "$t/events" "$LOCAL_STATE_DIR" <<'PY'
import pathlib,sys
lines=pathlib.Path(sys.argv[1]).read_text().splitlines()
assert 'campaign /dev/ublkb15 7410 4G' in lines and 'campaign /dev/ublkb16 7411 4G' in lines
assert 'vol vol1 attach a' in lines and 'vol vol2 attach a' in lines
m=next(i for i,l in enumerate(lines) if l.startswith('meta ') and 'attach vol1 fl-b' in l)
s=lines.index('guest fl-a volume-status vol1');d=lines.index('guest fl-a detach vol1');f=lines.index('finished /dev/ublkb16')
assert m<s<d<f
assert not any('vol vol1 attach b' in l for l in lines)
assert list(pathlib.Path(sys.argv[2]).glob('multi-vol-*/measurement.json'))
PY
rm -f "$t/restarted" "$t/cut"
: >"$t/events"
VOL=vol1 OTHER=vol2 SIZE=4G SEED=7411 cmd_node_fault >"$t/out"
python3 - "$t/events" <<'PY'
import pathlib,sys
lines=pathlib.Path(sys.argv[1]).read_text().splitlines()
assert lines.index('node down b')<lines.index('node up b')<lines.index('node down a')
assert lines.index('verified /dev/ublkb16')<lines.index('node down a')
loads=[l.split() for l in lines if l.startswith('load ')]
assert any(l[2]=='/dev/ublkb16' and l[3]=='7412' for l in loads)
assert any(l[2]=='/dev/ublkb15' and l[3]=='7411' for l in loads)
assert any(l[1]=='fl-b' and l[2]=='/dev/ublkb18' and l[3]=='7411' and l[-1]=='1' for l in loads)
PY
cmd_node_fault() { record "fault $VOL $OTHER"; }
VOL=vol1 VOL2=vol2 cmd_node_fault_both
rg -qx 'fault vol1 vol2' "$t/events"
rg -qx 'fault vol2 vol1' "$t/events"
echo 'multi-volume-harness-test: measured campaigns, distinct data, stop-entry/direct detach isolation, OTHER verified before failover and swapped roles pass'
