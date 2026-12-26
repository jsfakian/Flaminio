#!/usr/bin/env bash
# Hermetic operator-script coverage: fake commands and files only, no VM/root/block access.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
t=$(mktemp -d /tmp/fl15-scripts.XXXXXX)
trap 'rm -rf "${t:?}"' EXIT
export FLAMINIO_SCRIPT_TEST=1 STATE="$t" RECORDS_DIR="$t/records" BENCH_ROOT="$t/bench"
export LOCAL_STATE_DIR="$t/lab"
# shellcheck source=../lib.sh
source "$root/scripts/lib.sh"
# shellcheck source=../lab-multi.sh
source "$root/scripts/lab-multi.sh"
# shellcheck source=../lab-bench-ab.sh
source "$root/scripts/lab-bench-ab.sh"
ensure_identity_active() { :; }
extract() {
    awk -v f="$1() {" 'index($0,f)==1 {on=1} on {print; if ($0=="}" || (index($0,f)==1 && /}$/)) on=0}' "$root/scripts/lab.sh"
}
for f in valid_id node_device write_load cmd_node_fault cmd_node_fault_both node_env; do
    # shellcheck source=/dev/null
    source <(extract "$f")
done
: >"$t/remote"
run_on_vm() { printf '%s\n' "$*" >>"$t/remote"; printf '%s\n' "${DEVICE_ANSWER:-/dev/ublkb1048575}"; }
run_detached() { printf '%s\n' "$*" >>"$t/remote"; }
vssh() { echo forbidden-remote >>"$t/remote"; return 1; }
ensure_nodes() { echo forbidden-start >>"$t/remote"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
refused() { if ("$@") >"$t/reject.out" 2>"$t/reject.err"; then fail "admitted $*"; fi; }
for id in 'v v' 'v;id' 'v$(id)' '_v' '-v'; do
    VOL=v VOL2=$id refused cmd_multi_vol
    VOL=v OTHER=$id refused cmd_node_fault
    [[ ! -s $t/remote ]] || fail "invalid ids reached remote"
done
# Empty VOL2/OTHER select the documented defaults; exercise explicit invalid inputs separately.
for dev in /dev/ublkb01 /dev/ublkb1048576 /dev/ublkb0000000 '/dev/ublkb2;id' '/dev/ublkb$(id)' '/dev/sda'; do
    refused write_load fl-a "$dev" 7410 4G /tmp/x
    DEVICE_ANSWER=$dev refused node_device fl-a v
    : >"$t/remote"
done
[[ $(node_device fl-a v) == /dev/ublkb1048575 ]] || fail "canonical path refused"
# Real revision resolution is read-only and has no archive/build/remote side effects.
[[ $(bench_revision HEAD) == "$(git -C "$root" rev-parse HEAD)" ]] || fail "revision is not pinned"
for rev in 'missing-fl15-revision' 'HEAD;touch /tmp/fl15-injected' '$(id)' '--help'; do
    refused bench_revision "$rev"
done
# Values become one env argument after remote shell parsing, including apostrophes/newlines.
quoted=$(guest_env 'DEV=/dev/ublkb17' "LOG=/tmp/quote' test" $'X=a\nb' 'Y=$(id);echo bad')
bash -c "env $quoted python3 -c 'import os; assert os.environ[\"LOG\"] == \"/tmp/quote\x27 test\"; assert os.environ[\"Y\"] == \"\x24(id);echo bad\"; assert os.environ[\"X\"] == \"a\\nb\"'"
# Production guest definitions, with fake commands installed after loading them.
cat "$root/scripts/guest/common.sh" >"$t/functions"
sed '/^case "${1:-status}" in/,$d' "$root/scripts/guest/node.sh" >>"$t/functions"
cat >>"$t/functions" <<'STUB'
bin=$STATE/io
sudo() { "$@"; }
systemctl() { printf 'systemctl %s\n' "$*" >>"$STATE/events"; [[ $1 != is-active ]] || return 0; }
findmnt() { [[ $3 != "${MOUNTED:-}" ]] || echo /mounted; }
control() { printf '%s\n' "$ANSWER"; }
STUB
cat >"$t/io" <<'STUB'
#!/usr/bin/env bash
printf 'io %s\n' "$*" >>"$STATE/events"
exit "${CLEANUP_RC:-0}"
STUB
chmod +x "$t/io"
run_guest() { cat "$t/functions" >"$t/run"; printf '%s\n' "$1" >>"$t/run"; bash "$t/run" >"$t/out" 2>"$t/err" || { cat "$t/err" >&2; return 1; }; }
mkdir -p "$RECORDS_DIR" "$BENCH_ROOT"
touch "$RECORDS_DIR/2" "$RECORDS_DIR/1048575" "$RECORDS_DIR/01" "$RECORDS_DIR/1048576"
ln -s /never-read-record-contents "$RECORDS_DIR/9"
for dev in /dev/ublkb1 /dev/ublkb2 /dev/ublkb9 /dev/ublkb1048575; do
    : >"$t/events"
    MOUNTED=$dev refused run_guest down
    [[ ! -s $t/events ]] || fail "mounted device reached stop or cleanup"
    rg -q 'is mounted .*unmount it first' "$t/err" || fail "mount guard message lost"
done
: >"$t/events"
MOUNTED=/dev/ublkb01 run_guest down
[[ $(head -1 "$t/events") == 'systemctl stop flaminio-node' ]] || fail "unit was not stopped first"
[[ $(sed -n '2p' "$t/events") == 'io cleanup' ]] || fail "cleanup was not second"
! rg -q ' del ' "$t/events" || fail "unconditional delete used"
CLEANUP_RC=1 refused run_guest down
PRIVSEP=1 refused run_guest down # the helper mode is absent, not a tested variant
for answer in 'ok v running /dev/ublkb17 259:17 1 2' 'ok v.1 running /dev/ublkb0 1:0 12 3'; do
    ANSWER=$answer VOLUME=$(cut -d' ' -f2 <<<"$answer") run_guest device
    [[ $(cat "$t/out") == "$(cut -d' ' -f4 <<<"$answer")" ]] || fail "device parsing"
done
for answer in 'ok vx1 running /dev/ublkb2 1:2 1 2' 'ok v.1 stopping /dev/ublkb2 1:2 1 2' \
    'ok v.1 running /dev/ublkb01 1:2 1 2' 'ok v.1 running /dev/ublkb1048576 1:2 1 2' \
    'ok v.1 running /dev/ublkb2 1:2 1 2 extra' $'ok v.1 running /dev/ublkb2 1:2 1 2\nextra'; do
    ANSWER=$answer VOLUME=v.1 refused run_guest device
done
# The realpath boundary rejects direct outside paths and links that escape the benchmark root.
printf '#!/usr/bin/env bash\nexit 0\n' >"$t/outside"
chmod +x "$t/outside"
ln -s "$t/outside" "$BENCH_ROOT/escape"
refused run_guest "bench_binary '$t/outside'"
refused run_guest "bench_binary '$BENCH_ROOT/escape'"
cp "$t/outside" "$BENCH_ROOT/inside"
run_guest "bench_binary '$BENCH_ROOT/inside'"
[[ $(cat "$t/out") == "$BENCH_ROOT/inside" ]] || fail "inside binary refused"
FLAMINIO_SCRIPT_TEST=0 refused run_guest "bench_binary '$BENCH_ROOT/inside'"
FLAMINIO_SCRIPT_TEST=0 run_guest 'printf "%s\n" "$records"'
[[ $(cat "$t/out") == /run/flaminio/ublk ]] || fail "production record root was overridden"
# write-load uses all SIZE and retains seed/size for verify. Replace the single device check
# with a fixture function; fio itself only writes its argument vector and a golden report.
cat "$root/scripts/guest/common.sh" >"$t/load"
cat >>"$t/load" <<'STUB'
sudo() { "$@"; }
checked_ublk_device() { [[ $FLAMINIO_SCRIPT_TEST == 1 ]]; ublk_device "$1"; }
fio() {
    printf '%s\n' "$@" >"$STATE/fio.args"
    local a out
    for a; do [[ $a != --output=* ]] || out=${a#--output=}; done
    cp "$STATE/golden.json" "$out"
}
STUB
cat "$root/scripts/guest/write-load.sh" >>"$t/load"
printf '%s\n' '{"jobs":[{"error":0,"write":{"io_bytes":4194304,"clat_ns":{"percentile":{"99.000000":20}}},"read":{"io_bytes":4194304,"clat_ns":{"percentile":{"99.000000":30}}}}]}' >"$t/golden.json"
DEV=/dev/ublkb17 SEED=7411 SIZE=4M LOG="$t/fio-one" bash "$t/load" >/dev/null
cp "$t/fio.args" "$t/write.args"
DEV=/dev/ublkb17 SEED=7411 SIZE=4M LOG="$t/fio-two" VERIFY_ONLY=1 bash "$t/load" >/dev/null
for arg in --randseed=7411 --size=4M --log_avg_msec=1000 --log_unix_epoch=1; do
    if ! rg -qx -- "$arg" "$t/write.args" || ! rg -qx -- "$arg" "$t/fio.args"; then fail "load changed $arg"; fi
done
rg -qx -- --verify_only "$t/fio.args" || fail "verify-only was not retained"
rg -qx -- --offset=0 "$t/fio.args" || fail "the whole range does not start at 0"
DEV=/dev/ublkb17 SIZE=4M OFFSET=64M LOG="$t/fio-three" bash "$t/load" >/dev/null
rg -qx -- --offset=64M "$t/fio.args" || fail "OFFSET does not reach fio"
for bad in x -1 '1;id' 064M; do
    if DEV=/dev/ublkb17 SIZE=4M OFFSET=$bad LOG="$t/fio-bad" bash "$t/load" >/dev/null 2>&1; then fail "OFFSET $bad"; fi
done
! rg -q -- '--runtime|--time_based|--io_size' "$t/fio.args" || fail "finite size was cut off"
[[ -f $t/fio-one.json && -f $t/fio-two.json && -f $t/fio-one.times ]] || fail "outputs collide"
echo 'multi-volume-test: ids, device paths, quoted env, recorded mount guards, cleanup order, archive boundary and finite verification pass'

bash "$root/scripts/tools/multi-volume-harness-test.sh"
