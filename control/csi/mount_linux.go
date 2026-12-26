package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

func (h HostMounter) ops() nativeOps {
	var o nativeOps
	if h.native != nil {
		o = *h.native
	}
	if o.tools == nil {
		o.tools = hostToolRunner{}
	}
	if o.readTable == nil {
		o.readTable = readMountTable
	}
	if o.inspect == nil {
		read := o.readTable
		o.inspect = func(b *pathBootstrap, path string) (MountInspection, error) { return inspectMounts(b, path, read) }
	}
	if o.stat == nil {
		o.stat = statMountFile
	}
	if o.deviceSize == nil {
		o.deviceSize = blockDeviceSize
	}
	if o.sync == nil {
		o.sync = (*os.File).Sync
	}
	if o.openTree == nil {
		o.openTree = cloneDetachedTree
	}
	if o.setAttr == nil {
		o.setAttr = setDetachedAttr
	}
	if o.moveMount == nil {
		o.moveMount = attachDetachedTree
	}
	if o.unmount == nil {
		o.unmount = unmountBeneathParent
	}
	if o.openBound == nil {
		o.openBound = openBoundNode
	}
	return o
}

func blockDeviceSize(f *os.File) (uint64, error) {
	var size uint64
	// SAFETY: BLKGETSIZE64 writes exactly one u64 to size during this synchronous
	// syscall; size stays live and its pointer is not retained by the kernel.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), uintptr(unix.BLKGETSIZE64), uintptr(unsafe.Pointer(&size)))
	if errno != 0 {
		return 0, fmt.Errorf("BLKGETSIZE64: %w", errno)
	}
	return size, nil
}

// cloneDetachedTree clones exactly the mount of src (no submounts) as a detached
// mount: OPEN_TREE_CLONE|OPEN_TREE_CLOEXEC|AT_EMPTY_PATH on the pinned descriptor.
func cloneDetachedTree(src *os.File) (*os.File, error) {
	fd, err := unix.OpenTree(int(src.Fd()), "", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_EMPTY_PATH)
	if err != nil {
		return nil, fmt.Errorf("open_tree clone: %w", err)
	}
	return os.NewFile(uintptr(fd), "detached-mount"), nil
}

func setDetachedAttr(tree *os.File, a mountAttr) error {
	attr := unix.MountAttr{Attr_set: a.set, Attr_clr: a.clr}
	if err := unix.MountSetattr(int(tree.Fd()), "", unix.AT_EMPTY_PATH, &attr); err != nil {
		return fmt.Errorf("mount_setattr: %w", err)
	}
	return nil
}

// attachDetachedTree attaches onto the pinned leaf itself, by descriptor.
func attachDetachedTree(tree, target *os.File) error {
	if err := unix.MoveMount(int(tree.Fd()), "", int(target.Fd()), "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount: %w", err)
	}
	return nil
}

// unmountBeneathParent is Linux's ordinary path unmount through the retained
// trusted parent: umount2(/proc/self/fd/PARENT/BASENAME, UMOUNT_NOFOLLOW). No
// MNT_DETACH, MNT_FORCE or recursion, ever (design "Access and cleanup").
func unmountBeneathParent(parent *os.File, base string) error {
	if !safePathComponent(base) {
		return errors.New("unsafe unmount basename")
	}
	target := "/proc/self/fd/" + strconv.FormatUint(uint64(parent.Fd()), 10) + "/" + base
	if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
		return fmt.Errorf("umount2: %w", err)
	}
	return nil
}

// openBoundNode opens the bound block node no-follow beneath its pinned parent,
// briefly, for BLKGETDISKSEQ (like a snapshot's bound()); it is closed at once.
func openBoundNode(parent *os.File, base string) (MountStat, uint64, error) {
	f, err := openBeneath(parent, base, unix.O_RDONLY, 0)
	if err != nil {
		return MountStat{}, 0, err
	}
	st, err := statMountFile(f)
	var seq uint64
	if err == nil {
		seq, err = (hostOpenDevice{f}).diskseq()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return MountStat{}, 0, errors.Join(err, closeErr)
	}
	return st, seq, nil
}

// probeHeldDevice is the private pinned probe (79-U5c-1): blkid low-level probing of
// the inherited held descriptor, with a blank candidate confirmed by reading the
// held descriptor's zero windows. Its result is one probeClass or an
// errProbeUndetermined error; it never reports blank on a failure.
func (h HostMounter) probeHeldDevice(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (probeClass, error) {
	if err := s.qualified(); err != nil {
		return probeUnknown, err
	}
	return h.ops().probe(ctx, pin, expected)
}

func (o nativeOps) probe(ctx context.Context, pin *devicePin, expected DeviceIdentity) (probeClass, error) {
	if err := verifyHeldDevice(pin, expected); err != nil {
		return probeUnknown, fmt.Errorf("%w: %w", errProbeUndetermined, err)
	}
	dup, err := pin.duplicateFile()
	if err != nil {
		return probeUnknown, fmt.Errorf("%w: %w", errProbeUndetermined, err)
	}
	defer dup.Close()
	res, err := o.tools.run(ctx, toolBlkid, blkidArgs(), []*os.File{dup})
	if err != nil {
		return probeUnknown, fmt.Errorf("%w: %w", errProbeUndetermined, err)
	}
	class, candidate, err := classifyBlkid(res)
	if err != nil {
		return probeUnknown, err
	}
	if candidate {
		size, err := o.deviceSize(dup)
		if err != nil {
			return probeUnknown, fmt.Errorf("%w: %w", errProbeUndetermined, err)
		}
		zero, err := zeroWindows(dup, size)
		if err != nil {
			return probeUnknown, err
		}
		class = probeUnrecognized
		if zero {
			class = probeBlank
		}
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return probeUnknown, fmt.Errorf("%w: %w", errProbeUndetermined, err)
	}
	return class, nil
}

// formatHeldExt4 runs mkfs.ext4 on the inherited held descriptor only if a fresh
// probe right before it is blank. Success also needs fsync of the held device and a
// re-probe that finds ext4 (decisions.md: durability beyond a zero exit). The
// caller owns the metadata one-shot Start and the durable started marker:
// errFormatRefused means the tool never ran; errFormatUnverified means it may have.
func (h HostMounter) formatHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error {
	if err := s.qualified(); err != nil {
		return err
	}
	o := h.ops()
	class, err := o.probe(ctx, pin, expected)
	if err != nil {
		return fmt.Errorf("%w: %w", errFormatRefused, err)
	}
	if class != probeBlank {
		return fmt.Errorf("%w: probe found %s", errFormatRefused, class)
	}
	dup, err := pin.duplicateFile()
	if err != nil {
		return fmt.Errorf("%w: %w", errFormatRefused, err)
	}
	defer dup.Close()
	res, err := o.tools.run(ctx, toolMkfsExt4, mkfsArgs(), []*os.File{dup})
	if err != nil {
		return fmt.Errorf("%w: %w", errFormatUnverified, err)
	}
	if res.exit != 0 {
		return fmt.Errorf("%w: mkfs.ext4 exit %d: %q", errFormatUnverified, res.exit, res.stderr)
	}
	if err := o.sync(dup); err != nil {
		return fmt.Errorf("%w: fsync held device: %w", errFormatUnverified, err)
	}
	class, err = o.probe(ctx, pin, expected)
	if err != nil {
		return fmt.Errorf("%w: %w", errFormatUnverified, err)
	}
	if class != probeExt4 {
		return fmt.Errorf("%w: probe after format found %s", errFormatUnverified, class)
	}
	return nil
}

// growHeldExt4 grows the mounted ext4 filesystem of the held device to the device's size
// with resize2fs, whose only inherited descriptor is the device. The kernel journals an
// online growth, so a retry after any failure is safe. An exit status of 0 is success
// whatever stderr holds: resize2fs always writes its version there.
func (h HostMounter) growHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error {
	if err := s.qualified(); err != nil {
		return err
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return err
	}
	dup, err := pin.duplicateFile()
	if err != nil {
		return err
	}
	defer dup.Close()
	res, err := h.ops().tools.run(ctx, toolResize, resizeArgs(), []*os.File{dup})
	if err != nil {
		return err
	}
	if res.exit != 0 {
		// The reason comes last, after the version and the progress.
		out := slices.Concat(res.stdout, res.stderr)
		return fmt.Errorf("resize2fs exit %d: %q", res.exit, out[max(0, len(out)-maxResizeReport):])
	}
	return verifyHeldDevice(pin, expected)
}

// unmountedLeaf (b.mu held) re-checks a pinned leaf before a new mount on it: the
// pinned namespace, no mount at or below its path, the same inode as pinned and
// on its trusted parent's mount, so the leaf is not itself a mountpoint.
func (o nativeOps) unmountedLeaf(b *pathBootstrap, p *pinnedPath) (MountTable, error) {
	if err := b.checkNamespaceLocked(); err != nil {
		return MountTable{}, err
	}
	t, err := o.readTable(b)
	if err != nil {
		return MountTable{}, err
	}
	if len(t.at(p.path)) != 0 || len(t.below(p.path)) != 0 {
		return MountTable{}, errors.New("target path already has a mount")
	}
	if err := t.validateVolumePath(p.path, b.rootPath); err != nil {
		return MountTable{}, err
	}
	leaf, err := o.stat(p.leaf)
	if err != nil {
		return MountTable{}, err
	}
	parent, err := o.stat(p.parent)
	if err != nil {
		return MountTable{}, err
	}
	if !sameMountedObject(leaf, p.identity) || leaf.MountID != parent.MountID || parent.MountID != b.rootMountID {
		return MountTable{}, errors.New("pinned leaf changed, is a mountpoint or left its trusted parent mount")
	}
	return t, nil
}

// mountStage mounts the held device's ext4 filesystem on the pinned stage leaf
// with util-linux mount, both as inherited descriptors (design: util-linux keeps
// stage mounting). On success it returns the inspected stage mount; an error
// wrapping errUnverifiedMount means a mount may exist at the path, and comes with
// the evidence inspection observed there (79-U5c-7). readonly, here and in the
// publication primitives, is the effective one U6 derives: the request's or a
// reader-only access mode's (design "Access and cleanup").
func (h HostMounter) mountStage(ctx context.Context, s *qualifiedSession, stage *pinnedPath, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	if err := s.qualified(); err != nil {
		return mountEvidence{}, err
	}
	options, err := stageMountOptions(c, readonly)
	if err != nil {
		return mountEvidence{}, err
	}
	if m, err := checkPinnedPath(s, stage, expected.Volume, volumeStagePath); err != nil || m.block {
		return mountEvidence{}, errors.Join(err, errors.New("stage mount requires the volume's filesystem stage path"))
	}
	if !stage.identity.Mode.IsDir() {
		return mountEvidence{}, errors.New("stage leaf is not a directory")
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return mountEvidence{}, err
	}
	o, b := h.ops(), s.bootstrap
	err = func() error {
		b.mu.Lock()
		defer b.mu.Unlock()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if _, err := o.unmountedLeaf(b, stage); err != nil {
			return err
		}
		dev, err := pin.duplicateFile()
		if err != nil {
			return err
		}
		defer dev.Close()
		leaf, err := duplicateFile(stage.leaf)
		if err != nil {
			return err
		}
		defer leaf.Close()
		res, err := o.tools.run(ctx, toolMount, mountArgs(options), []*os.File{dev, leaf})
		if err == nil && res.exit == 0 {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("mount exit %d: %q", res.exit, res.stderr)
		}
		// A failed tool can still leave a mount: only absence proves no effect.
		t, readErr := o.readTable(b)
		if readErr != nil || len(t.at(stage.path)) != 0 {
			return fmt.Errorf("%w: %w", errUnverifiedMount, errors.Join(err, readErr))
		}
		return err
	}()
	if err != nil && !errors.Is(err, errUnverifiedMount) {
		return mountEvidence{}, err
	}
	ev, verifyErr := o.verifyMounted(b, stage, pin, expected, nil, expectedVFSOptions(c, readonly, false), readonly)
	return ev, errors.Join(err, verifyErr)
}

// verifyMounted inspects a new mount on p after its effect: the only mount at the
// path, attached to the pinned leaf's mount, no children, exact options, and the
// expected device; src (a publication's source object) must be what is visible.
// Any mismatch wraps errUnverifiedMount and returns the evidence observed.
func (o nativeOps) verifyMounted(b *pathBootstrap, p *pinnedPath, pin *devicePin, expected DeviceIdentity, src *MountStat, options []string, readonly bool) (mountEvidence, error) {
	bad := func(ev mountEvidence, err error) (mountEvidence, error) {
		return ev, fmt.Errorf("%w: %w", errUnverifiedMount, err)
	}
	insp, err := o.inspect(b, p.path)
	if err != nil {
		return bad(mountEvidence{}, err)
	}
	if len(insp.Matches) != 1 || insp.Stat == nil {
		return bad(mountEvidence{}, errors.New("no unique mount at the path"))
	}
	ev := mountEvidence{Entry: insp.Matches[0], Stat: *insp.Stat}
	e, st := ev.Entry, ev.Stat
	switch {
	case len(insp.Children) != 0:
		return bad(ev, errors.New("new mount has child mounts"))
	case e.ParentID != p.identity.MountID || st.MountID != e.ID:
		return bad(ev, errors.New("new mount is not attached to the pinned leaf"))
	// The pin's open block descriptor keeps the device inode, so its dev_t cannot
	// be reused while held: Device == expected.Rdev plus the held diskseq check
	// below names this lifetime (79-U5c-6).
	case src == nil && (e.FSType != "ext4" || e.Root != "/" || e.Device != expected.Rdev || !st.Mode.IsDir()):
		return bad(ev, errors.New("stage mount is not the held device's ext4 root"))
	case src == nil && hasMountOption(e.SuperOptions, "ro") != readonly:
		return bad(ev, errors.New("stage superblock readonly state differs from the request"))
	case src != nil && (st.Inode != src.Inode || st.Device != src.Device || st.Rdev != src.Rdev || st.Mode.Type() != src.Mode.Type()):
		return bad(ev, errors.New("published object differs from the verified source"))
	case src != nil && !st.block() && (e.FSType != "ext4" || e.Root != "/" || e.Device != expected.Rdev):
		return bad(ev, errors.New("filesystem publication is not the stage root"))
	case src != nil && st.block() && st.Rdev != expected.Rdev:
		return bad(ev, errors.New("block publication is not the held device"))
	}
	if err := checkVFSOptions(e, options, readonly); err != nil {
		return bad(ev, err)
	}
	if st.block() {
		bound, seq, err := o.openBound(p.parent, p.base)
		if err != nil {
			return bad(ev, err)
		}
		if !sameMountedObject(bound, st) || seq != expected.Diskseq {
			return bad(ev, errors.New("bound block lifetime differs from the held device"))
		}
		ev.Diskseq = seq
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return bad(ev, err)
	}
	return ev, nil
}

// attachClone clones src's mount, sets every attribute on the detached clone and
// attaches it onto the pinned target leaf: no visible interval with other flags
// (design: open_tree/mount_setattr/move_mount). The clone descriptor references
// the attached mount root and is closed before returning; after attachment any
// error wraps errUnverifiedMount, and the caller still inspects the path for
// evidence. No other pre-effect step returns errUnverifiedMount.
func (o nativeOps) attachClone(src *os.File, srcStat MountStat, target *os.File, attr mountAttr) (err error) {
	tree, err := o.openTree(src)
	if err != nil {
		return err
	}
	attached := false
	defer func() {
		if closeErr := tree.Close(); closeErr != nil && attached {
			err = fmt.Errorf("%w: close attached clone: %w", errUnverifiedMount, closeErr)
		} else if closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	ts, err := o.stat(tree)
	if err != nil {
		return err
	}
	if ts.Inode != srcStat.Inode || ts.Device != srcStat.Device || ts.Rdev != srcStat.Rdev || ts.Mode.Type() != srcStat.Mode.Type() || ts.MountID == srcStat.MountID {
		return errors.New("detached clone differs from its verified source")
	}
	if err := o.setAttr(tree, attr); err != nil {
		return err
	}
	if err := o.moveMount(tree, target); err != nil {
		return err
	}
	attached = true
	return nil
}

// bindFilesystemPublication clones the verified stage mount root (the recorded
// stage mount, on the held device) onto the pinned publication directory.
func (h HostMounter) bindFilesystemPublication(s *qualifiedSession, target, stage *pinnedPath, stageMount mountEvidence, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	if err := s.qualified(); err != nil {
		return mountEvidence{}, err
	}
	attr, err := publicationAttr(c, readonly, false)
	if err != nil {
		return mountEvidence{}, err
	}
	if m, err := checkPinnedPath(s, target, expected.Volume, volumePublishPath); err != nil || m.block || !target.identity.Mode.IsDir() {
		return mountEvidence{}, errors.Join(err, errors.New("filesystem publication requires the volume's publication directory"))
	}
	if m, err := checkPinnedPath(s, stage, expected.Volume, volumeStagePath); err != nil || m.block {
		return mountEvidence{}, errors.Join(err, errors.New("filesystem publication requires the volume's filesystem stage"))
	}
	se := stageMount.Entry
	if se.ID == 0 || se.Device != expected.Rdev || se.FSType != "ext4" || se.Root != "/" || stageMount.Stat.MountID != se.ID || !stageMount.Stat.Mode.IsDir() {
		return mountEvidence{}, errors.New("recorded stage mount is not the held device's ext4 root")
	}
	if !readonly && hasMountOption(se.SuperOptions, "ro") {
		return mountEvidence{}, errors.New("recorded stage superblock is readonly under a writable request")
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return mountEvidence{}, err
	}
	o, b := h.ops(), s.bootstrap
	var src MountStat
	err = func() error {
		b.mu.Lock()
		defer b.mu.Unlock()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		t, err := o.unmountedLeaf(b, target)
		if err != nil {
			return err
		}
		if at := t.at(stage.path); len(at) != 1 || !sameMountEntry(at[0], se) || len(t.below(stage.path)) != 0 {
			return errors.New("stage mount differs from its record or has child mounts")
		}
		if src, err = o.stat(stage.leaf); err != nil {
			return err
		}
		if !sameMountedObject(src, stageMount.Stat) {
			return errors.New("pinned stage leaf is not the recorded stage mount root")
		}
		return o.attachClone(stage.leaf, src, target.leaf, attr)
	}()
	if err != nil && !errors.Is(err, errUnverifiedMount) {
		return mountEvidence{}, err
	}
	ev, verifyErr := o.verifyMounted(b, target, pin, expected, &src, expectedVFSOptions(c, readonly, false), readonly)
	return ev, errors.Join(err, verifyErr)
}

// bindBlockPublication clones a held device node itself (never a path) onto the
// pinned regular-file publication leaf: the volume device for a writable publication,
// and for a readonly one only the publication's own read-only device, never the volume
// device's descriptor (issue 79, readonly raw block, R1). A VFS flag does not prevent
// device writes, so readonly without a read-only device, or a read-only device without
// readonly, is refused before any effect.
func (h HostMounter) bindBlockPublication(s *qualifiedSession, target *pinnedPath, pin *devicePin, expected DeviceIdentity, roPin *devicePin, roExpected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	if err := s.qualified(); err != nil {
		return mountEvidence{}, err
	}
	if readonly != (roPin != nil) {
		return mountEvidence{}, errReadonlyBlockNeedsDevice
	}
	attr, err := publicationAttr(c, readonly, true)
	if err != nil {
		return mountEvidence{}, err
	}
	if m, err := checkPinnedPath(s, target, expected.Volume, volumePublishPath); err != nil || !m.block || !target.identity.Mode.IsRegular() {
		return mountEvidence{}, errors.Join(err, errors.New("block publication requires the volume's regular-file publication leaf"))
	}
	if err := verifyHeldDevice(pin, expected); err != nil {
		return mountEvidence{}, err
	}
	src, want := pin, expected
	if readonly {
		if roExpected.Volume != expected.Volume || roExpected.Rdev == expected.Rdev {
			return mountEvidence{}, errReadonlyBlockNeedsDevice
		}
		if err := verifyHeldDevice(roPin, roExpected); err != nil {
			return mountEvidence{}, err
		}
		src, want = roPin, roExpected
	}
	o, b := h.ops(), s.bootstrap
	dev, err := src.duplicateFile()
	if err != nil {
		return mountEvidence{}, err
	}
	defer dev.Close()
	node, err := o.stat(dev)
	if err != nil {
		return mountEvidence{}, err
	}
	if !node.block() || node.Rdev != want.Rdev {
		return mountEvidence{}, errors.New("held descriptor is not the expected block node")
	}
	err = func() error {
		b.mu.Lock()
		defer b.mu.Unlock()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if _, err := o.unmountedLeaf(b, target); err != nil {
			return err
		}
		return o.attachClone(dev, node, target.leaf, attr)
	}()
	if err != nil && !errors.Is(err, errUnverifiedMount) {
		return mountEvidence{}, err
	}
	ev, verifyErr := o.verifyMounted(b, target, src, want, &node, expectedVFSOptions(c, readonly, true), readonly)
	return ev, errors.Join(err, verifyErr)
}

// unmountOwned is normal cleanup of one recorded mount at a freshly pinned path
// (create=false): under the bootstrap mutex and pinned namespace it requires the
// exact unique recorded mount, no children, its parent on the trusted root mount and
// the pin's leaf being that mounted root. It then closes the pin's mount-root
// reference and unmounts parent-relative with UMOUNT_NOFOLLOW; absence is
// re-inspected. Callers close every other mount-root reference first (inspection
// FDs are never retained; publication sources and clones are closed by the
// primitives). EBUSY returns errMountBusy and state is retained; there is no lazy,
// forced or recursive unmount. Once the checks pass, the pin's leaf is consumed
// (closed and cleared before umount2) whatever follows, so a retry needs a fresh
// pin. umount2 acts on whatever is mounted on top of the path at that moment: sole
// ownership of mount mutation under the kubelet root (design) is what makes that
// the recorded mount (79-U5c-8).
func (h HostMounter) unmountOwned(s *qualifiedSession, p *pinnedPath, volume string, kind volumePathKind, want mountEvidence) error {
	if err := s.qualified(); err != nil {
		return err
	}
	if _, err := checkPinnedPath(s, p, volume, kind); err != nil {
		return err
	}
	if p.created != nil || want.Entry.ID == 0 || want.Stat.MountID != want.Entry.ID {
		return errors.New("unmount requires a fresh pin and a recorded mount")
	}
	o, b := h.ops(), s.bootstrap
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := b.checkNamespaceLocked(); err != nil {
		return err
	}
	t, err := o.readTable(b)
	if err != nil {
		return err
	}
	at := t.at(p.path)
	if len(at) != 1 || !sameMountEntry(at[0], want.Entry) || len(t.below(p.path)) != 0 {
		return errors.New("mount at the path is not the unique recorded mount without children")
	}
	parent, err := o.stat(p.parent)
	if err != nil {
		return err
	}
	leaf, err := o.stat(p.leaf)
	if err != nil {
		return err
	}
	if parent.MountID != at[0].ParentID || parent.MountID != b.rootMountID || !sameMountedObject(leaf, want.Stat) {
		return errors.New("pinned parent or mounted root differs from the recorded mount")
	}
	if err := p.closeRoot(); err != nil {
		return err
	}
	if err := o.unmount(p.parent, p.base); err != nil {
		if errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("%w: %w", errMountBusy, err)
		}
		return err
	}
	if err := b.checkNamespaceLocked(); err != nil {
		return err
	}
	after, err := o.readTable(b)
	if err != nil {
		return err
	}
	if len(after.at(p.path)) != 0 || len(after.below(p.path)) != 0 {
		return errors.New("path still has a mount after unmount")
	}
	for _, e := range after.Entries {
		if e.ID == want.Entry.ID {
			return errors.New("recorded mount still present after unmount")
		}
	}
	return nil
}
