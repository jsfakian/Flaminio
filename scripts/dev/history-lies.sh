#!/usr/bin/env bash
# The check of a chaos run's block histories (docs/issues/49), with no lab: devices that lie are
# caught, each by its kind (pkg/blockhistory/lies_test.go), and the client and the checker run by
# themselves, on a file, with an empty environment. Usage: make history-lies
set -euo pipefail
# The client is Linux's, as CI is: on a Mac, `make contracts` goes on without this.
[[ $(uname -s) == Linux ]] || { echo "history-lies: SKIPPED, it needs Linux"; exit 0; }
cd "$(dirname "$0")/../.."
dir=$(mktemp -d)
pid=""
trap '[[ -z $pid ]] || kill -KILL "$pid" 2>/dev/null || true; rm -rf "$dir"' EXIT
die() { echo "history-lies: $*" >&2; exit 1; }

disk=$dir/disk
dd if=/dev/zero of="$disk" bs=4096 count=8 oflag=direct 2>"$dir/dd.log" ||
    die "no file with O_DIRECT in $dir (set TMPDIR to a directory on a disk): $(<"$dir/dd.log")"

(cd dataplane && "${CARGO:-cargo}" build -q -p flaminio-repl --example check_history)
checker=$(cd dataplane && realpath -m "${CARGO_TARGET_DIR:-target}")/debug/examples/check_history
[[ -x $checker ]] || die "no checker at $checker"
go build -o "$dir/flaminio-history" ./control/cmd/flaminio-history

TMPDIR=$dir FLAMINIO_CHECK_HISTORY=$checker go test -tags historylies -count=1 -run '^TestLies$' ./pkg/blockhistory |
    tee "$dir/test.log"
! grep -q 'no tests to run' "$dir/test.log" || die "TestLies is gone"

history() { env -i "$dir/flaminio-history" "$@"; }
nonce=$(printf '%064x' 49)
mkdir "$dir/run"
for segment in 1 2; do
    mkdir "$dir/$segment"
    file=$dir/$segment/history
    env -i "$dir/flaminio-history" run --device "$disk" --segment "$segment" --history "$file" \
        --run-nonce "$nonce" --node here --blocks 0,7 --max-bytes 1000000 &
    pid=$!
    # The opening 2, a burst's 8 and its checkpoint's 2.
    for ((i = 0; ; i++)); do
        answers=$(history status --history "$file" 2>/dev/null) || answers=0
        ((answers < 12)) || break
        kill -0 "$pid" 2>/dev/null || die "the client of segment $segment ended early"
        ((i < 600)) || die "the client of segment $segment gave $answers answers in 30 s"
        sleep 0.05
    done
    kill -TERM "$pid"
    wait "$pid" || die "the client of segment $segment failed"
    pid=""
    history end --history "$file"
    mv "$file" "$dir/run/segment-$segment"
done
history seal --run-dir "$dir/run"
env -i "$checker" --manifest "$dir/run/manifest" >"$dir/verdict" || die "not a pass: $(<"$dir/verdict")"
echo "OK: each lie is named by its kind; the client and the checker run with an empty environment"
