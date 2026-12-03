package csi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

func statMountFile(f *os.File) (MountStat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return MountStat{}, fmt.Errorf("fstat mount object: %w", err)
	}
	var sx unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &sx); err != nil {
		return MountStat{}, fmt.Errorf("statx mount identity: %w", err)
	}
	if sx.Mask&unix.STATX_MNT_ID == 0 || sx.Mnt_id == 0 {
		return MountStat{}, errors.New("kernel did not supply mount identity")
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		return MountStat{}, fmt.Errorf("fstatfs mount flags: %w", err)
	}
	mode := os.FileMode(st.Mode & 0777)
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= os.ModeDir
	case unix.S_IFBLK:
		mode |= os.ModeDevice
	case unix.S_IFCHR:
		mode |= os.ModeDevice | os.ModeCharDevice
	case unix.S_IFLNK:
		mode |= os.ModeSymlink
	case unix.S_IFIFO:
		mode |= os.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= os.ModeSocket
	case unix.S_IFREG:
	default:
		return MountStat{}, errors.New("unsupported inode type")
	}
	return MountStat{Device: deviceNumber{unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev))}, Rdev: deviceNumber{unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev))}, Inode: st.Ino, MountID: sx.Mnt_id, Mode: mode, Flags: uint64(fs.Flags)}, nil
}

func readMountTable(b *pathBootstrap) (MountTable, error) {
	if err := b.checkNamespaceLocked(); err != nil {
		return MountTable{}, err
	}
	f, err := os.Open("/proc/thread-self/mountinfo")
	if err != nil {
		return MountTable{}, fmt.Errorf("open mountinfo: %w", err)
	}
	t, err := parseMountTable(f)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return MountTable{}, errors.Join(err, closeErr)
	}
	if err := b.checkNamespaceLocked(); err != nil {
		return MountTable{}, err
	}
	t.Namespace = b.namespace
	return t, nil
}

// MountTable is read-only and available during profile bootstrap. It does not
// confer permission to create paths or mutate any mount/device.
func (h HostMounter) MountTable(b *pathBootstrap) (MountTable, error) {
	if b == nil {
		return MountTable{}, errors.New("missing path bootstrap")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return readMountTable(b)
}

func checkMountStat(e MountEntry, st MountStat) error {
	if e.ID != st.MountID || e.Device != st.Device {
		return errors.New("mounted object differs from mountinfo identity")
	}
	if e.ReadOnly() != (st.Flags&unix.ST_RDONLY != 0) {
		return errors.New("effective readonly flags differ from mountinfo")
	}
	for _, flag := range []struct {
		name string
		bit  uint64
	}{
		{"nosuid", unix.ST_NOSUID}, {"nodev", unix.ST_NODEV}, {"noexec", unix.ST_NOEXEC},
		{"noatime", unix.ST_NOATIME}, {"nodiratime", unix.ST_NODIRATIME}, {"relatime", unix.ST_RELATIME},
	} {
		if hasMountOption(e.Options, flag.name) != (st.Flags&flag.bit != 0) {
			return fmt.Errorf("effective %s flag differs from mountinfo", flag.name)
		}
	}
	return nil
}

// Inspect returns the complete table as well as exact matches/children. All
// inspection descriptors are closed before returning, including on errors.
func (h HostMounter) Inspect(b *pathBootstrap, target string) (MountInspection, error) {
	if b == nil {
		return MountInspection{}, errors.New("missing path bootstrap")
	}
	if err := canonicalCSIPath(target); err != nil {
		return MountInspection{}, err
	}
	if !beneath(target, b.rootPath) {
		return MountInspection{}, errors.New("inspection target lies outside pinned kubelet root")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t, err := readMountTable(b)
	if err != nil {
		return MountInspection{}, err
	}
	i := MountInspection{Table: t, Matches: t.at(target), Children: t.below(target)}
	if len(i.Matches) > 1 {
		return i, errors.New("stacked mounts at inspection target")
	}
	rel := "."
	if target != b.rootPath {
		rel = strings.TrimPrefix(target, b.rootPath+"/")
	}
	f, err := openBeneath(b.root, rel, unix.O_PATH, 0)
	if errors.Is(err, unix.ENOENT) {
		if len(i.Matches) != 0 || len(i.Children) != 0 {
			return i, errors.New("mountinfo target is inaccessible")
		}
	} else if err != nil {
		return i, err
	} else {
		st, statErr := statMountFile(f)
		closeErr := f.Close()
		if statErr != nil || closeErr != nil {
			return i, errors.Join(statErr, closeErr)
		}
		if st.Mode&os.ModeSymlink != 0 {
			return i, errors.New("symlink inspection target")
		}
		i.Stat = &st
		if len(i.Matches) == 1 {
			if err := checkMountStat(i.Matches[0], st); err != nil {
				return i, err
			}
		}
	}
	after, err := readMountTable(b)
	if err != nil {
		return i, err
	}
	if after.digest != t.digest {
		return i, errors.New("mount topology changed during inspection")
	}
	return i, nil
}

func openKernelMountRoot(root *os.File, path string, flags int) (*os.File, error) {
	// Kernel mountinfo names may contain escaped tabs/newlines. These are not CSI
	// request paths; preserve them rather than cleaning or applying request grammar.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("invalid kernel mount path")
	}
	rel := strings.TrimPrefix(path, "/")
	if rel == "" {
		rel = "."
	}
	return openBeneath(root, rel, flags, 0)
}

// SnapshotDeviceUses inspects every mounted root in the qualified namespace,
// including block file binds on devtmpfs/tmpfs/other source filesystems. It never
// authorizes identity from source strings or assumes access to other namespaces.
func (h HostMounter) SnapshotDeviceUses(s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (DeviceUseSnapshot, error) {
	if s == nil || s.bootstrap == nil || s.profile == nil || s.profile.name != kubeletProfile135 || s.profile.root != s.bootstrap.rootPath || s.profile.namespace != s.bootstrap.namespace {
		return DeviceUseSnapshot{}, errUnqualifiedPaths
	}
	if !expected.validLifetime() || pin == nil || pin.fd == nil || pin.rdev != expected.Rdev {
		return DeviceUseSnapshot{}, errors.New("snapshot requires a verified device lifetime")
	}
	st, err := pin.fd.stat()
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	seq, err := pin.fd.diskseq()
	if err != nil || !st.block() || st.rdev != expected.Rdev || seq != expected.Diskseq {
		return DeviceUseSnapshot{}, errors.Join(err, errors.New("held device differs from snapshot lifetime"))
	}
	b := s.bootstrap
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t, err := readMountTable(b)
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	root := os.NewFile(uintptr(fd), "/")
	defer root.Close()
	snapshot, err := collectDeviceUses(t, expected, func(e MountEntry) (MountStat, error) {
		f, err := openKernelMountRoot(root, e.Path, unix.O_PATH)
		if err != nil {
			return MountStat{}, err
		}
		actual, err := statMountFile(f)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return MountStat{}, errors.Join(err, closeErr)
		}
		if err := checkMountStat(e, actual); err != nil {
			return MountStat{}, err
		}
		block := actual.Mode&os.ModeDevice != 0 && actual.Mode&os.ModeCharDevice == 0
		if block && actual.Rdev == expected.Rdev {
			// Opening the pinned kernel target again allows BLKGETDISKSEQ; fstat
			// and mount ID must still match the inspected bound node exactly.
			bound, err := openKernelMountRoot(root, e.Path, unix.O_RDONLY)
			if err != nil {
				return MountStat{}, fmt.Errorf("open bound block node: %w", err)
			}
			boundStat, statErr := statMountFile(bound)
			seq, seqErr := (hostOpenDevice{bound}).diskseq()
			closeErr := bound.Close()
			if err := errors.Join(statErr, seqErr, closeErr); err != nil {
				return MountStat{}, fmt.Errorf("inspect bound block node: %w", err)
			}
			if boundStat != actual || seq != expected.Diskseq {
				return MountStat{}, errors.New("bound block lifetime changed or is ambiguous")
			}
			actual.Diskseq = seq
		}
		return actual, nil
	})
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	after, err := readMountTable(b)
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	if after.digest != t.digest {
		return DeviceUseSnapshot{}, errors.New("mount topology changed during device-use snapshot")
	}
	return snapshot, nil
}
