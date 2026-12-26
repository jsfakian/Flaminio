#!/usr/bin/env bash
# Shipped-image mount conformance of the CSI node plugin (issue #79, design "Tests" and the
# cleanup appendix's "Required checks"). Usage: make csi-mount-test
#
# It covers the root-only primitives of S3-S7 (inspect, format, stage, publish, access and
# native cleanup on real loops), with the root path and state-store checks they build on, and
# readonly raw block on real read-only ublk devices (docs/issues/79/readonly-block, spec
# "Tests"): a local flaminio-io serves a volume with a writable and two readonly block
# publications. S1's socket grammar and S2's and S8's ownership, crash and restart state
# machine stay with the unit tests, which need no root.
#
# Opt-in and local: needs Linux, root (sudo unless already root) and the network for the
# image's pinned base. It is not part of `make test` or CI, and it refuses to run on a Flaminio
# or Kubernetes node (the lab VMs included: /etc/flaminio, /var/lib/kubelet or /run/flaminio,
# or a running kubelet, k3s, k0s or flaminio-io): it attaches loop devices and ublk devices,
# which are host-wide, and loads ublk_drv if it is not loaded.
#
# 1. As whoever invokes make (root too, when root runs it): builds the CSI image exactly as `make csi-deploy` does
#    (scripts/dev/csi-image.sh, into a scratch tarball; never imported or pushed), exports its
#    root filesystem, builds the control/csi tests as one static binary, and builds the
#    data-plane daemon flaminio-io (release).
# 2. As root, in a private mount namespace (its internal entry point refuses to run in PID
#    1's): unpacks the image onto its own tmpfs, binds /dev, binds /sys read-only, mounts
#    /proc, and chroots there, so every tool the plugin runs is the image's own
#    /usr/sbin/blkid, /usr/sbin/mkfs.ext4, /usr/sbin/resize2fs and /usr/bin/mount (79-U5c-2).
#    /dev and /proc in the chroot are the host's: its loop devices (losetup,
#    /dev/loop-control) and its processes, with a writable /proc/sys. The tests need them for
#    loop devices and mount operations; none touches a host device node other than the loops
#    it attaches, nor a sysctl (79-U7b-13). There it
#    - logs the image digest, the kernel and the tools' versions;
#    - mounts a tmpfs through an inherited fd 4 with LIBMOUNT_FORCE_MOUNT2=always, the
#      operands the plugin passes, and checks that it lands on the directory fd 4 names;
#    - runs the root-gated control/csi tests (FLAMINIO_CSI_ROOT_LOOP_TEST=1,
#      FLAMINIO_CSI_PATH_ROOT_TEST=1) on disposable ext4 and raw loops: probe and mkfs through
#      inherited descriptors, growth of one of two mounted ext4 stages, stage and publish,
#      writable and readonly writes, raw-block writes, busy, stacked and child mounts refused,
#      injected tool failures, and native umount2 unpublish/unstage after the mount-root
#      descriptors close. With
#      FLAMINIO_CSI_ROOT_UBLK_TEST naming the image's copy of flaminio-io, the readonly
#      raw-block tests start it on an owned loop (a physical host's clock contract, its own
#      control socket, /run records in the private tmpfs) against an in-process metadata
#      service. Each listed test must pass; a skip fails the run.
#    - checks that no mount, no loop device and no ublk device (disk or char device) of its
#      own remains: it detaches any leaked loop of its own (backed inside its private tmpfs)
#      and reaps the daemon's own recorded ublk devices (flaminio-io cleanup); either leak,
#      or a failed reap at the end, fails the run.
# It owns only its scratch directory, its tmpfs, the loops backed there, the ublk devices its
# daemon recorded there and the mounts below it; the namespace ends with the run.
set -euo pipefail

# The tests that must run and pass inside the image (no skip).
REQUIRED_TESTS=(
    TestRootNativeMountLifecycleOnLoops
    TestRootNativeMountRefusalsAndInjectedFailuresOnLoops
    TestRootGrowsMountedExt4OnLoops
    TestRootSnapshotFindsLoopBlockBindAndRefusesDiskseqMismatch
    TestHostMounterRootLoopIdentityComparisons
    TestRootPathsCreatePinAndOriginalWitness
    TestRootPathsRefuseSymlinksTypesAndWritableAncestors
    TestRootPathsSocketDirTrustAndPlace
    TestRootStateStoreUsesBootstrapLockAndRefusesAfterClose
    TestRootReadonlyBlockWritesRefused
    TestRootReadonlyBlockTwoDevicesAndCoherence
    TestRootReadonlyBlockCrashAndCleanup
)
RUN='^(TestRoot|TestHostMounterRoot)'
# The plugin's fixed tool paths in the image (79-U5c-2).
TOOLS=(/usr/sbin/blkid /usr/sbin/mkfs.ext4 /usr/sbin/resize2fs /usr/bin/mount)

die() {
    echo "csi-mount-test: $*" >&2
    exit 1
}
log() { echo "csi-mount-test: $*"; }

# Phase 2, as root in its own mount namespace, in WORK (global: the EXIT trap needs ROOTFS).
# sweep_loops detaches every loop backed by a file in this run's private tmpfs (only this run
# can see it) and prints each one; the run's own tests should have left none.
sweep_loops() {
    local loop backing
    while read -r loop backing; do
        [[ $backing == "$ROOTFS/"* ]] || continue
        echo "$loop $backing"
        losetup --detach "$loop" || echo "csi-mount-test: could not detach $loop" >&2
    done < <(losetup --list --noheadings --raw --output NAME,BACK-FILE)
}
# ublk_devices lists the host's ublk disks and ublk char devices (a dead device that lost
# its disk keeps its char device); the run's own are those not listed before it.
ublk_devices() {
    find /sys/block /sys/class/ublk-char -mindepth 1 -maxdepth 1 \( -name 'ublkb*' -o -name 'ublkc*' \) -printf '%f\n' | sort
}
# reap_ublk deletes only the dead ublk devices the run's daemons recorded in the private
# tmpfs (/run/flaminio/ublk in the image root).
reap_ublk() { [[ ! -x $ROOTFS/usr/local/bin/flaminio-io ]] || in_image /usr/local/bin/flaminio-io cleanup </dev/null; }
# A failed reap fails the run, whatever its status was.
teardown() {
    local m reap_failed=0
    if mountpoint -q "$ROOTFS/proc" && ! reap_ublk >/dev/null 2>&1; then
        echo "csi-mount-test: FAIL: could not reap ublk devices" >&2
        reap_failed=1
    fi
    sweep_loops >/dev/null
    for m in dev sys proc; do
        if mountpoint -q "$ROOTFS/$m"; then umount "$ROOTFS/$m" || echo "csi-mount-test: keeping $ROOTFS/$m" >&2; fi
    done
    if mountpoint -q "$ROOTFS"; then umount "$ROOTFS" || echo "csi-mount-test: keeping $ROOTFS" >&2; fi
    [[ $reap_failed -eq 0 ]] || exit 1
}
in_image() { chroot "$ROOTFS" /usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C "$@"; }

inside() {
    local status=0 fd4=/run/flaminio-csi-fd4 out tool name
    [[ $EUID -eq 0 && -d $ROOTFS && -f $WORK/rootfs.tar && -x $WORK/csi.test && -x $WORK/flaminio-io ]] || die "inside: bad scratch $WORK"
    # Every mount below must stay in a private mount namespace, never PID 1's (79-U7b-12).
    local ns init_ns
    ns=$(readlink /proc/self/ns/mnt) || die "inside: cannot read this mount namespace"
    init_ns=$(readlink /proc/1/ns/mnt) || die "inside: cannot read PID 1's mount namespace"
    [[ -n $ns && $ns != "$init_ns" ]] || die "inside: refused: not in a private mount namespace (run make csi-mount-test)"
    trap teardown EXIT
    mount -t tmpfs -o mode=0755,nosuid flaminio-csi-mount-test "$ROOTFS"
    tar -xpf "$WORK/rootfs.tar" -C "$ROOTFS" --numeric-owner
    install -m 0755 -o root -g root "$WORK/csi.test" "$ROOTFS/usr/local/bin/flaminio-csi.test"
    install -m 0755 -o root -g root "$WORK/flaminio-io" "$ROOTFS/usr/local/bin/flaminio-io"
    mount -t proc proc "$ROOTFS/proc"
    mount --bind /sys "$ROOTFS/sys"
    mount -o remount,bind,ro "$ROOTFS/sys"
    mount --bind /dev "$ROOTFS/dev"

    for tool in "${TOOLS[@]}"; do
        [[ -x $ROOTFS$tool ]] || die "the image has no executable $tool"
    done
    log "image: $(cat "$WORK/image.ref")"
    log "kernel: $(uname -srvm)"
    log "image os: $(sed -n 's/^PRETTY_NAME=//p' "$ROOTFS/etc/os-release")"
    log "blkid: $(in_image /usr/sbin/blkid -V 2>&1 | head -1)"
    log "mkfs.ext4: $(in_image /usr/sbin/mkfs.ext4 -V 2>&1 | head -1)"
    log "resize2fs: $(in_image /usr/sbin/resize2fs 2>&1 | head -1)" # no version option: its usage starts with it
    log "mount: $(in_image /usr/bin/mount -V 2>&1 | head -1)"
    log "losetup: $(in_image losetup -V 2>&1 | head -1)"
    log "image packages: $(awk '/^Package: (mount|util-linux|libmount1|libblkid1|e2fsprogs)$/ { p = $2 }
        p && /^Version:/ { printf "%s %s; ", p, $2; p = "" }' "$ROOTFS/var/lib/dpkg/status")"
    log "test binary: $(cat "$WORK/test.version")"
    log "flaminio-io: $(cat "$WORK/io.version")"
    # The readonly raw-block tests serve real ublk devices (ADR 0003: ublk_drv is required).
    if [[ ! -c /dev/ublk-control ]]; then
        modprobe ublk_drv || die "cannot load ublk_drv"
        log "loaded ublk_drv"
    fi
    [[ -c /dev/ublk-control ]] || die "no /dev/ublk-control after loading ublk_drv"
    local ublk_before
    ublk_before=$(ublk_devices)

    # The stage mount's operands with the image's mount: a target named only by inherited fd 4
    # and LIBMOUNT_FORCE_MOUNT2=always (79-U5c-2, R1-2); the mount must land on that directory.
    mkdir -m 0700 "$ROOTFS$fd4"
    in_image LIBMOUNT_FORCE_MOUNT2=always /bin/sh -c \
        'exec 4<"$1" && exec /usr/bin/mount --no-canonicalize --internal-only --no-mtab -t tmpfs -- flaminio-csi-fd4 /proc/self/fd/4' \
        sh "$fd4" </dev/null || die "the image's mount refused the inherited fd 4 target"
    out=$(awk -v t="$ROOTFS$fd4" '$5 == t { sub(/.* - /, ""); print }' /proc/self/mountinfo)
    if [[ $out == "tmpfs flaminio-csi-fd4 "* && $(wc -l <<<"$out") -eq 1 ]]; then
        log "ok: the LIBMOUNT_FORCE_MOUNT2=always mount landed on the directory fd 4 names"
    else
        echo "csi-mount-test: FAIL: no single fd 4 mount on $fd4: ${out:-nothing}" >&2
        status=1
    fi
    while mountpoint -q "$ROOTFS$fd4"; do umount "$ROOTFS$fd4"; done
    rmdir "$ROOTFS$fd4"

    log "running the root-gated control/csi tests in the image"
    in_image FLAMINIO_CSI_ROOT_LOOP_TEST=1 FLAMINIO_CSI_PATH_ROOT_TEST=1 FLAMINIO_CSI_ROOT_UBLK_TEST=/usr/local/bin/flaminio-io \
        /usr/local/bin/flaminio-csi.test -test.run "$RUN" -test.v -test.count=1 -test.timeout=10m \
        </dev/null 2>&1 | tee "$WORK/test.log" || status=1
    for name in "${REQUIRED_TESTS[@]}"; do
        if ! grep -qE "^--- PASS: $name \(" "$WORK/test.log"; then
            echo "csi-mount-test: FAIL: $name did not pass (failed, skipped or did not run)" >&2
            status=1
        fi
    done

    # Nothing of the run may remain: no mount below the image root but this script's three,
    # and no loop backed by a file in its private tmpfs.
    out=$(awk -v r="$ROOTFS" 'index($5, r "/") == 1 && $5 != r "/proc" && $5 != r "/sys" && $5 != r "/dev" { print $5 }' /proc/self/mountinfo)
    if [[ -n $out ]]; then
        echo "csi-mount-test: FAIL: leaked mounts: ${out//$'\n'/ }" >&2
        status=1
    fi
    out=$(sweep_loops)
    if [[ -n $out ]]; then
        echo "csi-mount-test: FAIL: leaked loops (now detached): ${out//$'\n'/, }" >&2
        status=1
    fi
    out=$(comm -13 <(printf '%s\n' "$ublk_before") <(ublk_devices) | tr '\n' ' ')
    if [[ -n ${out// /} ]]; then
        reap_ublk || true
        echo "csi-mount-test: FAIL: leaked ublk devices (reaped if recorded and dead): $out" >&2
        status=1
    fi
    if [[ $status -eq 0 ]]; then
        log "ok: no mount, loop device or ublk device of the run remains"
        log "pass: ${#REQUIRED_TESTS[@]} required tests in $(cat "$WORK/image.ref")"
    fi
    return "$status"
}

if [[ ${1:-} == __inside ]]; then
    WORK=$2 ROOTFS=$2/rootfs
    inside
    exit
fi

[[ $(uname -s) == Linux ]] || die "needs Linux (loop devices, mount namespaces)"
for node_path in /etc/flaminio /var/lib/kubelet /run/flaminio; do
    [[ ! -e $node_path ]] || die "refused: $node_path exists, this looks like a Flaminio or Kubernetes node (never run on lab VMs)"
done
# Any kubelet build (kubelet-prefixed names, MicroK8s' kubelite), k3s's or k0s's processes, or
# the Flaminio daemon (79-U7b-12). pgrep -x anchors the pattern to the whole process name.
if pgrep -x 'kubelet.*|kubelite|k3s.*|k0s.*|flaminio-io' >/dev/null; then
    die "refused: a kubelet, k3s or Flaminio node runs here (never run on lab VMs)"
fi
cargo=${CARGO:-cargo}
needs=(go python3 unshare chroot tar losetup mountpoint modprobe "$cargo")
[[ $EUID -eq 0 ]] || needs+=(sudo)
for cmd in "${needs[@]}"; do
    command -v "$cmd" >/dev/null || die "needs $cmd"
done
self=$(readlink -f "$0")
cd "$(dirname "$self")/../.."
arch=$(go env GOHOSTARCH)
[[ $arch == amd64 || $arch == arm64 ]] || die "unsupported architecture $arch"
crane() { (unset GOARCH GOOS GOARM && go run github.com/google/go-containerregistry/cmd/crane@v0.22.0 "$@"); }

work=$(mktemp -d /tmp/flaminio-csi-mount-test.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/rootfs"
tag="flaminio/csi:mount-test-$(date +%Y%m%d%H%M%S)"
GOARCH=$arch scripts/dev/csi-image.sh "$work/image.tar" "$tag"
printf '%s@%s (linux/%s)\n' "$tag" "$(crane digest --tarball "$work/image.tar")" "$arch" >"$work/image.ref"
crane export - "$work/rootfs.tar" <"$work/image.tar"
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -trimpath -o "$work/csi.test" ./control/csi
go version "$work/csi.test" | sed 's/^[^:]*: //' >"$work/test.version"
(cd dataplane && "$cargo" build --release -p flaminio-io && cp "${CARGO_TARGET_DIR:-target}/release/flaminio-io" "$work/flaminio-io")
printf 'release build of %s, sha256 %s\n' "$(git describe --always --dirty 2>/dev/null || echo unknown)" \
    "$(sha256sum "$work/flaminio-io" | cut -d' ' -f1)" >"$work/io.version"

if [[ $EUID -eq 0 ]]; then
    unshare --mount --propagation private -- bash "$self" __inside "$work"
else
    log "root needed for loops and mounts: sudo"
    sudo unshare --mount --propagation private -- bash "$self" __inside "$work"
fi
