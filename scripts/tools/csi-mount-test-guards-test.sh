#!/usr/bin/env bash
# Checks the refusal guards of scripts/dev/csi-mount-test.sh (issue #79, 79-U7b-7) without
# root and without running the harness: with stubbed tools it refuses a non-Linux host, a
# host running a kubelet (any kubelet-prefixed name or kubelite), k3s, k0s or flaminio-io, a
# host with /etc/flaminio, /var/lib/kubelet or /run/flaminio (in a private user and mount
# namespace, when available) and a host missing a tool, each before building anything; it
# needs sudo only when not already root; its internal entry point refuses a scratch
# directory it did not prepare and PID 1's mount namespace; the tests it requires exist and
# are selected by its run pattern; its leak check lists ublk char devices as well as disks,
# a failed reap at teardown fails the run, and the root tests' private-root check names its
# image root's tmpfs; and nothing runs it but its own make target. A stubbed `go`, `sudo`
# and `unshare` stop any run that gets past the guards, so a regressed guard fails this test
# instead of starting the harness.
# Run by `make lint`.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
HARNESS=$ROOT/scripts/dev/csi-mount-test.sh
failed=0
fail() {
    echo "FAIL: $*"
    failed=1
}
ok() { echo "ok: $*"; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

stub=$work/bin
mkdir "$stub"
# uname: FAKE_UNAME, else Linux. pgrep -x PATTERN: found only when the one running process
# name FAKE_PGREP matches the whole extended regex, as pgrep -x matches.
cat >"$stub/uname" <<'EOF'
#!/bin/sh
echo "${FAKE_UNAME:-Linux}"
EOF
cat >"$stub/pgrep" <<'EOF'
#!/bin/sh
[ "$1" = -x ] && [ "$#" -eq 2 ] && [ -n "${FAKE_PGREP:-}" ] && printf '%s\n' "$FAKE_PGREP" | grep -qxE -- "$2"
EOF
# Past the guards: the first real step is `go env`; sudo and unshare would be next.
for tool in go sudo unshare; do
    printf '#!/bin/sh\necho "REACHED-%s $*" >&2\nexit 97\n' "$tool" >"$stub/$tool"
done
for tool in python3 chroot tar losetup mountpoint modprobe cargo; do
    printf '#!/bin/sh\nexit 0\n' >"$stub/$tool"
done
chmod +x "$stub"/*

# expect NAME WANT_RC PATTERN [ENV...]: runs the harness with the stubs first in PATH.
expect() {
    local name=$1 want=$2 pattern=$3 out rc=0
    shift 3
    out=$(env PATH="$stub:$PATH" "$@" bash "$HARNESS" 2>&1) || rc=$?
    if [ "$rc" -eq "$want" ] && grep -qF -- "$pattern" <<<"$out" && { [ "$want" -eq 97 ] || ! grep -q REACHED <<<"$out"; }; then
        ok "$name"
    else
        fail "$name (exit $rc): $out"
    fi
}

expect "refuses a non-Linux host" 1 "needs Linux" FAKE_UNAME=Darwin
for p in kubelet k3s flaminio-io kubelite kubelet-v1.35 k3s-server k3s-agent k0s; do
    expect "refuses a host running $p" 1 "refused: a kubelet, k3s or Flaminio node runs here" FAKE_PGREP="$p"
done
if [ -e /etc/flaminio ] || [ -e /var/lib/kubelet ] || [ -e /run/flaminio ]; then
    echo "skip: this host has /etc/flaminio, /var/lib/kubelet or /run/flaminio; the clean-host control and the missing-tool cases need a host without them"
else
    expect "a clean host passes the guards (stubbed go stops it)" 97 "REACHED-go env GOHOSTARCH"
    for p in kubectl mykubelet flaminio-iox; do
        expect "a host running only $p passes the kubelet guard" 97 "REACHED-go env GOHOSTARCH" FAKE_PGREP="$p"
    done
    # Only the stubs and bash's own directory: losetup is missing.
    rm "$stub/losetup"
    bashdir=$(dirname "$(command -v bash)")
    mkdir "$work/min"
    for tool in readlink dirname cat; do ln -s "$(command -v "$tool")" "$work/min/$tool"; done
    out=$(env PATH="$stub:$work/min" "$bashdir/bash" "$HARNESS" 2>&1) && rc=0 || rc=$?
    if [ "$rc" -eq 1 ] && grep -qF "needs losetup" <<<"$out" && ! grep -q REACHED <<<"$out"; then
        ok "refuses a host without losetup"
    else
        fail "missing losetup (exit $rc): $out"
    fi
    printf '#!/bin/sh\nexit 0\n' >"$stub/losetup"
    chmod +x "$stub/losetup"
    # sudo is needed only when not already root (79-U7b-R1-6).
    mv "$stub/sudo" "$work/sudo.stub"
    out=$(env PATH="$stub:$work/min" "$bashdir/bash" "$HARNESS" 2>&1) && rc=0 || rc=$?
    if [ "$(id -u)" -ne 0 ]; then
        if [ "$rc" -eq 1 ] && grep -qF "needs sudo" <<<"$out" && ! grep -q REACHED <<<"$out"; then
            ok "refuses a non-root user without sudo"
        else
            fail "non-root without sudo (exit $rc): $out"
        fi
    fi
    if [ "$(id -u)" -eq 0 ]; then
        out=$(env PATH="$stub:$work/min" "$bashdir/bash" "$HARNESS" 2>&1) && rc=0 || rc=$?
    elif unshare -r true 2>/dev/null; then
        out=$(unshare -r env PATH="$stub:$work/min" "$bashdir/bash" "$HARNESS" 2>&1) && rc=0 || rc=$?
    else
        out="skip"
    fi
    if [ "$out" = skip ]; then
        echo "skip: no unprivileged user namespace; root without sudo not exercised"
    elif [ "$rc" -eq 97 ] && grep -qF "REACHED-go env GOHOSTARCH" <<<"$out"; then
        ok "root without sudo passes the guards (stubbed go stops it)"
    else
        fail "root without sudo (exit $rc): $out"
    fi
    mv "$work/sudo.stub" "$stub/sudo"
fi

# /etc/flaminio, /var/lib/kubelet and /run/flaminio, each seen through a private tmpfs on
# its parent in a user and mount namespace.
if unshare -rm true 2>/dev/null; then
    for node_path in /etc/flaminio /var/lib/kubelet /run/flaminio; do
        out=$(unshare -rm env PATH="$stub:$PATH" HARNESS="$HARNESS" P="$node_path" bash -c \
            'mount -t tmpfs csi-guard-test "${P%/*}" && mkdir "$P" && exec bash "$HARNESS"' 2>&1) && rc=0 || rc=$?
        if [ "$rc" -eq 1 ] && grep -qF "refused: $node_path exists" <<<"$out" && ! grep -q REACHED <<<"$out"; then
            ok "refuses a host with $node_path"
        else
            fail "$node_path (exit $rc): $out"
        fi
    done
else
    echo "skip: no unprivileged user namespace; /etc/flaminio, /var/lib/kubelet and /run/flaminio guards not exercised"
fi

# The internal entry point refuses a scratch directory without the image, its tarball and
# the test binary and the daemon: as any user, before any mount.
mkdir "$work/scratch"
out=$(bash "$HARNESS" __inside "$work/scratch" 2>&1) && rc=0 || rc=$?
if [ "$rc" -eq 1 ] && grep -qF "inside: bad scratch" <<<"$out" && [ -z "$(ls -A "$work/scratch")" ]; then
    ok "internal entry point refuses an unprepared scratch directory"
else
    fail "__inside with an unprepared scratch (exit $rc): $out"
fi

# The internal entry point refuses a prepared scratch outside a private mount namespace (in
# PID 1's), before any mount (79-U7b-12). Without root: a user namespace (root there)
# with its own PID and mount namespaces, whose PID 1 is a shell in that same mount
# namespace; one more mount namespace below it is the control, which gets past the check to
# its first mount (a stubbed mount stops it).
mkdir -p "$work/prepared/rootfs" "$work/mstub"
: >"$work/prepared/rootfs.tar"
printf '#!/bin/sh\nexit 0\n' >"$work/prepared/csi.test"
printf '#!/bin/sh\nexit 0\n' >"$work/prepared/flaminio-io"
for tool in mount umount; do
    printf '#!/bin/sh\necho "REACHED-%s $*" >&2\nexit 97\n' "$tool" >"$work/mstub/$tool"
done
chmod +x "$work/prepared/csi.test" "$work/prepared/flaminio-io" "$work/mstub"/*
if unshare -rpf --mount-proc true 2>/dev/null; then
    out=$(unshare -rpf --mount-proc env PATH="$work/mstub:$stub:$PATH" HARNESS="$HARNESS" W="$work/prepared" \
        bash -c 'bash "$HARNESS" __inside "$W"; exit $?' 2>&1) && rc=0 || rc=$?
    if [ "$rc" -eq 1 ] && grep -qF "inside: refused: not in a private mount namespace" <<<"$out" && ! grep -q REACHED <<<"$out"; then
        ok "internal entry point refuses PID 1's mount namespace"
    else
        fail "__inside in PID 1's mount namespace (exit $rc): $out"
    fi
    out=$(unshare -rpf --mount-proc env PATH="$work/mstub:$stub:$PATH" HARNESS="$HARNESS" W="$work/prepared" \
        U="$(command -v unshare)" bash -c '"$U" -m bash "$HARNESS" __inside "$W"; exit $?' 2>&1) && rc=0 || rc=$?
    if [ "$rc" -eq 97 ] && grep -qF "REACHED-mount -t tmpfs" <<<"$out" && ! grep -qF "inside: refused" <<<"$out"; then
        ok "internal entry point runs in a private mount namespace"
    else
        fail "__inside in a private mount namespace (exit $rc): $out"
    fi
else
    echo "skip: no unprivileged user and PID namespaces; the mount namespace guard not exercised"
fi

# Every required test exists in control/csi, is root-gated and is selected by RUN.
run=$(sed -n "s/^RUN='\(.*\)'$/\1/p" "$HARNESS")
required=$(sed -n '/^REQUIRED_TESTS=(/,/^)/p' "$HARNESS" | grep -E '^ +Test' | tr -d ' ')
if [ -z "$run" ] || [ "$(wc -l <<<"$required")" -lt 7 ]; then fail "cannot read RUN or REQUIRED_TESTS"; fi
for name in $required; do
    if ! grep -qE "^func $name\(t \*testing\.T\)" "$ROOT"/control/csi/*_test.go; then
        fail "required test $name does not exist"
    elif ! grep -qE -- "$run" <<<"$name"; then
        fail "required test $name is not selected by $run"
    else
        ok "required test $name exists and runs"
    fi
done

# The leak check's listing and the teardown, extracted from the harness and run against a
# fake /sys (find's /sys operands are redirected to it) and a stubbed reap and mounts (R5-L2).
extract() {
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$HARNESS"
}
mkdir -p "$work/fsys/sys/block/ublkb0" "$work/fsys/sys/block/sda" "$work/fsys/sys/class/ublk-char/ublkc0" \
    "$work/fsys/sys/class/ublk-char/ublkc1" "$work/fstub"
cat >"$work/fstub/find" <<STUB
#!/usr/bin/env bash
args=()
for a in "\$@"; do [[ \$a == /sys/* ]] && a=$work/fsys\$a; args+=("\$a"); done
exec $(command -v find) "\${args[@]}"
STUB
chmod +x "$work/fstub/find"
out=$(PATH="$work/fstub:$PATH" bash -c 'set -euo pipefail; eval "$1"; ublk_devices' sh "$(extract ublk_devices)" 2>&1) && rc=0 || rc=$?
if [ "$rc" -eq 0 ] && [ "$out" = $'ublkb0\nublkc0\nublkc1' ]; then
    ok "the leak check lists ublk disks and char devices"
else
    fail "ublk_devices (exit $rc): $out"
fi
for reap in 0 1; do
    # shellcheck disable=SC2016 # expanded by the inner shell
    out=$(REAP=$reap bash -c 'set -euo pipefail; eval "$1"
        ROOTFS=/nonexistent
        mountpoint() { [[ $2 == "$ROOTFS/proc" ]]; }
        reap_ublk() { return "$REAP"; }
        sweep_loops() { :; }
        umount() { :; }
        trap teardown EXIT
        exit 0' sh "$(extract teardown)" 2>&1) && rc=0 || rc=$?
    if [ "$rc" -eq "$reap" ] && { [ "$reap" -eq 0 ] || grep -qF "could not reap ublk devices" <<<"$out"; }; then
        ok "teardown exits $rc after a reap that returned $reap"
    else
        fail "teardown after a reap that returned $reap (exit $rc): $out"
    fi
done

# The root ublk tests refuse unless /run is on the tmpfs the harness mounts its image root on.
src=$(sed -n 's/^[[:space:]]*rootUblkRunSource *= *"\(.*\)"$/\1/p' "$ROOT/control/csi/readonly_block_root_linux_test.go")
if [ -n "$src" ] && grep -qxF "    mount -t tmpfs -o mode=0755,nosuid $src \"\$ROOTFS\"" "$HARNESS"; then
    ok "the root tests' private-root check names the harness's tmpfs ($src)"
else
    fail "rootUblkRunSource '$src' is not the source of the harness's image-root tmpfs"
fi

# Nothing but its make target runs the harness: not `make test`, CI, the lab or a script test.
callers=$(grep -rlF "csi-mount-test.sh" "$ROOT/Makefile" "$ROOT/scripts" "$ROOT/.github" 2>/dev/null | grep -v -e "/scripts/tools/csi-mount-test-guards-test.sh$" || true)
if [ "$callers" = "$ROOT/Makefile" ] && [ "$(grep -c 'scripts/dev/csi-mount-test.sh' "$ROOT/Makefile")" -eq 1 ] &&
    grep -qE '^csi-mount-test: ' "$ROOT/Makefile" && ! grep -qE '^(test|check|lint|race|hygiene|contracts):.*csi-mount-test' "$ROOT/Makefile"; then
    ok "only make csi-mount-test runs the harness"
else
    fail "harness callers: $callers"
fi

exit "$failed"
