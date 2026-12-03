#!/usr/bin/env bash
# Build only an already-uploaded pinned archive, outside deploy's wipe.
: "${BENCH_HASH:?}"
[[ $BENCH_HASH =~ ^[0-9a-f]{40}$ ]] || die "invalid benchmark commit hash"
root=$(bench_root)
[[ -d $root && ! -L $root ]] || die "benchmark root must be a real directory"
archive="$root/$BENCH_HASH"
[[ $(realpath -e "$archive") == "$root/$BENCH_HASH" ]] || die "benchmark archive escaped its root"
[[ -f $archive/scripts/guest/node.sh && -f $archive/scripts/guest/common.sh ]] || die "archive has no node scripts"
(cd "$archive/dataplane" || exit; cargo build --release -p flaminio-io) >&2
bench_binary "$archive/dataplane/target/release/flaminio-io"
