package csi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMountStatChecksEffectiveFlagsAndIdentity(t *testing.T) {
	for _, vfs := range []string{"ro", "rw"} {
		for _, super := range []string{"ro", "rw"} {
			e := MountEntry{ID: 12, Device: deviceNumber{240, 1}, Options: []string{vfs}, SuperOptions: []string{super}}
			st := MountStat{MountID: 12, Device: e.Device}
			if vfs == "ro" || super == "ro" {
				st.Flags = unix.ST_RDONLY
			}
			if err := checkMountStat(e, st); err != nil {
				t.Fatalf("valid %s/%s: %v", vfs, super, err)
			}
			st.Flags ^= unix.ST_RDONLY
			if checkMountStat(e, st) == nil {
				t.Fatalf("effective readonly mismatch %s/%s admitted", vfs, super)
			}
		}
	}
	for _, flag := range []struct {
		name string
		bit  uint64
	}{{"nosuid", unix.ST_NOSUID}, {"nodev", unix.ST_NODEV}, {"noexec", unix.ST_NOEXEC}, {"noatime", unix.ST_NOATIME}, {"nodiratime", unix.ST_NODIRATIME}, {"relatime", unix.ST_RELATIME}} {
		t.Run(flag.name, func(t *testing.T) {
			e := MountEntry{ID: 12, Device: deviceNumber{240, 1}, Options: []string{"rw", flag.name}, SuperOptions: []string{"rw"}}
			st := MountStat{MountID: 12, Device: e.Device, Flags: flag.bit}
			if err := checkMountStat(e, st); err != nil {
				t.Fatal(err)
			}
			st.Flags = 0
			if checkMountStat(e, st) == nil {
				t.Fatal("requested flag not enforced")
			}
			e.Options = []string{"rw"}
			st.Flags = flag.bit
			if checkMountStat(e, st) == nil {
				t.Fatal("unexplained kernel flag accepted")
			}
		})
	}
	e := MountEntry{ID: 12, Device: deviceNumber{240, 1}, Options: []string{"rw"}, SuperOptions: []string{"rw"}}
	// Strict-atime is the absence of noatime/relatime, not an echoed option.
	if err := checkMountStat(e, MountStat{MountID: 12, Device: e.Device}); err != nil {
		t.Fatal(err)
	}
	if checkMountStat(e, MountStat{MountID: 13, Device: e.Device}) == nil {
		t.Fatal("stat/mountinfo substitution accepted")
	}
	// 79-U5a-R1-5: btrfs reports a per-subvolume anonymous st_dev; the mount is
	// identified by STATX_MNT_ID, not by st_dev against mountinfo Device.
	if err := checkMountStat(e, MountStat{MountID: 12, Device: deviceNumber{0, 99}}); err != nil {
		t.Fatalf("anonymous subvolume st_dev refused: %v", err)
	}
}

func syntheticReadOnlyBootstrap(t *testing.T, root string) *pathBootstrap {
	t.Helper()
	f, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ns, identity, err := currentMountNamespace()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	b := &pathBootstrap{root: f, ns: ns, rootPath: root, namespace: identity}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	return b
}

func countOwnedInodeFDs(t *testing.T, path string) int {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if st, err := os.Stat(filepath.Join("/proc/self/fd", e.Name())); err == nil && os.SameFile(want, st) {
			n++
		}
	}
	return n
}

func TestInspectReadOnlyLeavesNoOwnedRootReferences(t *testing.T) {
	// The descriptor fixture deliberately bypasses no production constructor:
	// this tests only the read-only bootstrap API, not root trust qualification.
	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	if err := os.Mkdir(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(leaf, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	b := syntheticReadOnlyBootstrap(t, root)
	h := HostMounter{}
	beforeRoot, beforeLeaf := countOwnedInodeFDs(t, root), countOwnedInodeFDs(t, leaf)
	for range 20 {
		got, err := h.Inspect(b, leaf)
		if err != nil || got.Stat == nil || !got.Stat.Mode.IsDir() || len(got.Matches) != 0 || len(got.Table.Entries) == 0 || got.Table.Namespace != b.namespace {
			t.Fatalf("inspection %+v %v", got, err)
		}
		missing, err := h.Inspect(b, filepath.Join(root, "absent"))
		if err != nil || missing.Stat != nil || len(missing.Matches) != 0 {
			t.Fatalf("missing %+v %v", missing, err)
		}
		if _, err := h.Inspect(b, filepath.Join(root, "link")); err == nil {
			t.Fatal("read-only inspection followed symlink")
		}
	}
	if countOwnedInodeFDs(t, root) != beforeRoot || countOwnedInodeFDs(t, leaf) != beforeLeaf {
		t.Fatal("inspection leaked owned-root descriptor")
	}
	for _, path := range []string{root + "-sibling", leaf + "/..", leaf + "\n"} {
		if _, err := h.Inspect(b, path); err == nil {
			t.Fatalf("unsafe inspect target %q", path)
		}
	}
	b.namespace.Inode++
	if _, err := h.MountTable(b); err == nil {
		t.Fatal("changed namespace accepted")
	}
	b.namespace.Inode--
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Inspect(b, leaf); err == nil {
		t.Fatal("closed bootstrap accepted")
	}
}

func TestSnapshotRejectsUnqualifiedOrChangedHeldDeviceBeforeInspection(t *testing.T) {
	h := HostMounter{}
	expected := fixtureIdentity("v")
	for _, s := range []*qualifiedSession{nil, {}, fixturePathSession("/synthetic")} {
		if _, err := h.SnapshotDeviceUses(s, nil, expected); err == nil {
			t.Fatal("snapshot without qualified held lifetime succeeded")
		}
	}
	for _, name := range []string{"rdev", "type", "diskseq", "stat-error", "diskseq-error"} {
		t.Run(name, func(t *testing.T) {
			fs := newFixtureDeviceFS()
			switch name {
			case "rdev":
				fs.opened.rdev.Minor++
			case "type":
				fs.opened.mode = 0
			case "diskseq":
				fs.seq++
			case "stat-error":
				fs.statErr = unix.EIO
			case "diskseq-error":
				fs.seqErr = unix.ENOTTY
			}
			pin := &devicePin{rdev: expected.Rdev, fd: &fixtureOpenDevice{fs: fs}}
			// No bootstrap descriptors: bad held evidence must refuse before namespace IO.
			if _, err := h.SnapshotDeviceUses(fixturePathSession("/synthetic"), pin, expected); err == nil {
				t.Fatal("bad held evidence accepted")
			}
		})
	}
}

// churnRead returns the real table, then on its second call the real mountinfo
// plus row, parsed again: a mount change between Inspect's two reads.
func churnRead(t *testing.T, row string, failSecond error) func(*pathBootstrap) (MountTable, error) {
	t.Helper()
	calls := 0
	return func(b *pathBootstrap) (MountTable, error) {
		calls++
		if calls == 1 {
			return readMountTable(b)
		}
		if failSecond != nil {
			return MountTable{}, failSecond
		}
		data, err := os.ReadFile("/proc/thread-self/mountinfo")
		if err != nil {
			return MountTable{}, err
		}
		changed, err := parseMountTable(strings.NewReader(string(data) + row))
		changed.Namespace = b.namespace
		return changed, err
	}
}

func TestInspectIgnoresUnrelatedMountChurn(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	if err := os.Mkdir(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	b := syntheticReadOnlyBootstrap(t, root)
	// 79-U5a-R1-2: an unrelated mount appearing elsewhere keeps the evidence.
	got, err := inspectMounts(b, leaf, churnRead(t, "999999999 1 0:999 / /flaminio-unrelated-churn rw - tmpfs none rw\n", nil))
	if err != nil || got.Stat == nil || !got.Stat.Mode.IsDir() {
		t.Fatalf("unrelated churn voided inspection: %+v %v", got, err)
	}
	for _, path := range []string{leaf, leaf + "/child"} {
		if _, err := inspectMounts(b, leaf, churnRead(t, "999999999 1 0:999 / "+path+" rw - tmpfs none rw\n", nil)); err == nil {
			t.Fatalf("relevant mount %s ignored", path)
		}
	}
	sentinel := errors.New("second read")
	if _, err := inspectMounts(b, leaf, churnRead(t, "", sentinel)); !errors.Is(err, sentinel) {
		t.Fatalf("failed recheck: %v", err)
	}
}

// 79-U5a-R3-1: exclusive reopens the held object through its descriptor, never
// the pin's file name. A regular file stands in for the device without root
// (O_EXCL without O_CREAT only claims block devices): after the name is moved
// and replaced, the probe must still reach the held inode.
func TestExclusiveProbeReopensHeldObjectNotPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	held, err := (hostDeviceFS{}).open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	want, err := held.(hostOpenDevice).Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	probe, err := (hostMountRoots{device: held}).exclusive()
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	got, err := probe.(hostOpenDevice).Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(want, got) {
		t.Fatal("exclusive probe reopened a path, not the held object")
	}
	if _, err := (hostMountRoots{device: &fixtureOpenDevice{fs: newFixtureDeviceFS()}}).exclusive(); err == nil {
		t.Fatal("probe without a held host device accepted")
	}
}

// The real Linux snapshot over an owned loop node bound onto an owned tmpfs file:
// statx/open/BLKGETDISKSEQ/identity checks with real descriptors (79-U5a-R1-8).
func TestRootSnapshotFindsLoopBlockBindAndRefusesDiskseqMismatch(t *testing.T) {
	loops := rootLoopDevices(t)
	loop := loops[0]
	dir := t.TempDir()
	mnt := filepath.Join(dir, "tmpfs")
	if err := os.Mkdir(mnt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("flaminio-test", mnt, "tmpfs", unix.MS_NOSUID, "mode=0700"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(mnt, unix.UMOUNT_NOFOLLOW); err != nil {
			t.Errorf("unmount own tmpfs %s: %v", mnt, err)
		}
	})
	target, cover := filepath.Join(mnt, "bound"), filepath.Join(mnt, "cover")
	for _, f := range []string{target, cover} {
		if err := os.WriteFile(f, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(loop.path, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
			t.Errorf("unmount own bind %s: %v", target, err)
		}
	})
	b := syntheticReadOnlyBootstrap(t, dir)
	s := &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: dir, namespace: b.namespace}}
	held, err := (hostDeviceFS{}).open(loop.path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	pin := &devicePin{path: loop.path, rdev: loop.rdev, fd: held}
	expected := fixtureIdentity("v")
	expected.Rdev, expected.Diskseq = loop.rdev, loop.diskseq
	before := countOwnedInodeFDs(t, loop.path)
	got, err := (HostMounter{}).SnapshotDeviceUses(s, pin, expected)
	if err != nil || len(got.Uses) != 1 || got.Uses[0].Mount.Path != target || !got.Uses[0].Block || got.Uses[0].Stat.Diskseq != loop.diskseq || got.Uses[0].Stat.Rdev != loop.rdev {
		t.Fatalf("block bind not found: %+v %v", got.Uses, err)
	}
	// 79-U5a-R2-1: with no filesystem use attributed the snapshot claimed the
	// device; another exclusive holder the table does not explain fails it closed.
	other, err := unix.Open(loop.path, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("snapshot kept its exclusive claim: %v", err)
	}
	got, err = (HostMounter{}).SnapshotDeviceUses(s, pin, expected)
	if closeErr := unix.Close(other); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, errUnattributedHolder) || len(got.Uses) != 0 {
		t.Fatalf("unattributed exclusive holder accepted: %+v %v", got.Uses, err)
	}
	// 79-U5a-R3-1: the probe reopens the held object, not a pathname. Pin through
	// an owned node, move it away and put the other loop's node at its path: a
	// reopen of the pin's path or file name would claim the wrong device.
	node := filepath.Join(mnt, "node")
	if err := unix.Mknod(node, unix.S_IFBLK|0600, int(unix.Mkdev(loop.rdev.Major, loop.rdev.Minor))); err != nil {
		t.Fatal(err)
	}
	moved, err := (hostDeviceFS{}).open(node)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	if err := os.Rename(node, node+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mknod(node, unix.S_IFBLK|0600, int(unix.Mkdev(loops[1].rdev.Major, loops[1].rdev.Minor))); err != nil {
		t.Fatal(err)
	}
	movedPin := &devicePin{path: node, rdev: loop.rdev, fd: moved}
	beforeMoved := countOwnedInodeFDs(t, node+".moved")
	got, err = (HostMounter{}).SnapshotDeviceUses(s, movedPin, expected)
	if err != nil || len(got.Uses) != 1 || got.Uses[0].Mount.Path != target || !got.Uses[0].Block {
		t.Fatalf("snapshot through moved pin: %+v %v", got.Uses, err)
	}
	other, err = unix.Open(loop.path, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("snapshot kept its exclusive claim: %v", err)
	}
	got, err = (HostMounter{}).SnapshotDeviceUses(s, movedPin, expected)
	if closeErr := unix.Close(other); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, errUnattributedHolder) || len(got.Uses) != 0 {
		t.Fatalf("moved pin: unattributed exclusive holder accepted: %+v %v", got.Uses, err)
	}
	if after := countOwnedInodeFDs(t, node+".moved"); after != beforeMoved {
		t.Fatalf("snapshot leaked moved-pin descriptors: %d -> %d", beforeMoved, after)
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	root := os.NewFile(uintptr(fd), "/")
	defer root.Close()
	read := func() (MountTable, error) { b.mu.Lock(); defer b.mu.Unlock(); return readMountTable(b) }
	wrong := expected
	wrong.Diskseq++
	if got, err := snapshotDeviceUses(read, wrong, hostMountRoots{root: root, device: held}); err == nil || len(got.Uses) != 0 {
		t.Fatalf("bound diskseq mismatch accepted: %+v", got.Uses)
	}
	// Hidden under a stacked bind, the block use cannot be verified: refuse.
	if err := unix.Mount(cover, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	_, err = snapshotDeviceUses(read, expected, hostMountRoots{root: root, device: held})
	if unmountErr := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); unmountErr != nil {
		t.Fatal(unmountErr)
	}
	if err == nil {
		t.Fatal("hidden block bind reported complete")
	}
	if after := countOwnedInodeFDs(t, loop.path); after != before {
		t.Fatalf("snapshot leaked device descriptors: %d -> %d", before, after)
	}
}
