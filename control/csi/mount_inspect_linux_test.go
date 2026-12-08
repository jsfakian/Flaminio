package csi

import (
	"os"
	"path/filepath"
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
	for _, st := range []MountStat{{MountID: 13, Device: e.Device}, {MountID: 12, Device: deviceNumber{240, 2}}} {
		if checkMountStat(e, st) == nil {
			t.Fatal("stat/mountinfo substitution accepted")
		}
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
