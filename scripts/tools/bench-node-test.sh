#!/usr/bin/env bash
# Real archive adapter with stub revision scripts/binary: no live service, socket or sudo.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
t=$(mktemp -d /tmp/fl15-adapter.XXXXXX)
trap 'rm -rf "${t:?}"' EXIT
export FLAMINIO_SCRIPT_TEST=1 BENCH_ROOT="$t/bench" BENCH_HASH STATE="$t" VOLUME=v
BENCH_HASH=$(printf 'a%.0s' {1..40})
archive="$BENCH_ROOT/$BENCH_HASH"
mkdir -p "$archive/scripts/guest" "$archive/dataplane/target/release"
cat >"$archive/scripts/guest/common.sh" <<'STUB'
sudo() { "$@"; }
control() {
    echo "$1" >>"$STATE/control"
    if [[ $1 == 'status v' ]]; then
        if [[ ${LEGACY:-0} == 1 ]]; then echo 'error: usage: attach VOLUME TOKEN HANDOFF [MS] | detach VOLUME | delete VOLUME | status | clock-status | attach-challenge';
        else echo "${STATUS_REPLY:-ok v running /dev/ublkb17 259:17 1 2}"; fi
    elif [[ $1 == status ]]; then echo "${LEGACY_REPLY:-ok v /dev/ublkb3}"; else exit 1; fi
}
clock_preflight() { echo forbidden-deployed-clock >>"$STATE/events"; }
STUB
cat >"$archive/scripts/guest/node.sh" <<'STUB'
bin=/forbidden/deployed/binary
up() { printf 'own-up %s\n' "$bin" >>"$STATE/events"; clock_preflight; }
down() { printf 'own-down %s\n' "$bin" >>"$STATE/events"; }
attach() { echo own-authorized-attach >>"$STATE/events"; }
detach() { :; }
delete() { :; }
status() { :; }
volume_id() { [[ $VOLUME == v ]]; }
case "${1:-status}" in
    *) echo forbidden-dispatch-before-binding >>"$STATE/events"; exit 1 ;;
esac
STUB
cat >"$archive/dataplane/target/release/flaminio-io" <<'STUB'
#!/usr/bin/env bash
printf 'archive-io %s\n' "$*" >>"$STATE/events"
[[ $1 == clock-check && $2 == --clock-contract && $4 == --json ]] || exit 1
exit "${PROFILE_RC:-0}"
STUB
chmod +x "$archive/dataplane/target/release/flaminio-io"
cat "$root/scripts/guest/common.sh" "$root/scripts/guest/bench-node.sh" >"$t/wrapper"
: >"$t/events"
bash "$t/wrapper" up >"$t/out"
rg -qx "own-up $archive/dataplane/target/release/flaminio-io" "$t/events"
[[ $(head -1 "$t/events") == 'archive-io clock-check --clock-contract /etc/flaminio/clock-contract.json --json' ]]
if rg -q forbidden "$t/events"; then echo "deployed binary/early dispatcher used" >&2; exit 1; fi
: >"$t/events"
if PROFILE_RC=1 bash "$t/wrapper" up >"$t/out" 2>"$t/err"; then echo 'unqualified archive admitted' >&2; exit 1; fi
[[ $(wc -l <"$t/events") == 1 ]]
: >"$t/control"
[[ $(bash "$t/wrapper" device) == /dev/ublkb17 ]]
[[ $(cat "$t/control") == 'status v' ]]
: >"$t/control"
[[ $(LEGACY=1 bash "$t/wrapper" device) == /dev/ublkb3 ]]
[[ $(wc -l <"$t/control") == 2 ]]
for reply in 'ok none' 'ok v stopping /dev/ublkb17 259:17 1 2' 'ok foreign running /dev/ublkb17 259:17 1 2'; do
    : >"$t/control"
    if STATUS_REPLY=$reply bash "$t/wrapper" device >"$t/out" 2>"$t/err"; then echo 'bad status admitted' >&2; exit 1; fi
    [[ $(wc -l <"$t/control") == 1 ]] # current non-running state never falls back to legacy
done
if LEGACY=1 LEGACY_REPLY='ok other /dev/ublkb3' bash "$t/wrapper" device >"$t/out" 2>"$t/err"; then echo 'foreign legacy volume adopted' >&2; exit 1; fi
# Unsupported source layout is rejected before its own dispatcher executes.
sed -i 's/^case "${1:-status}" in/case "${1:-up}" in/' "$archive/scripts/guest/node.sh"
: >"$t/events"
if bash "$t/wrapper" up >"$t/out" 2>"$t/err"; then echo 'unsupported dispatcher admitted' >&2; exit 1; fi
[[ ! -s $t/events ]]
echo 'bench-node-test: own archive binary/functions, required clock admission, strict status and exact legacy-volume compatibility pass'
