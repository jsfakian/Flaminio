package csi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func fileMode(raw uint32) (os.FileMode, error) {
	mode := os.FileMode(raw & 0777)
	switch raw & unix.S_IFMT {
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
		return 0, errors.New("unsupported inode type")
	}
	return mode, nil
}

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
	mode, err := fileMode(st.Mode)
	if err != nil {
		return MountStat{}, err
	}
	return MountStat{Device: deviceNumber{unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev))}, Rdev: deviceNumber{unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev))}, Inode: st.Ino, MountID: sx.Mnt_id, Mode: mode, Flags: uint64(fs.Flags)}, nil
}

// cachedMountStat asks the filesystem for nothing it has not cached
// (AT_STATX_DONT_SYNC), so a dead network mount does not block it (79-U5a-R1-4).
func cachedMountStat(f *os.File) (MountStat, error) {
	const need = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_MNT_ID
	var sx unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, need, &sx); err != nil {
		return MountStat{}, fmt.Errorf("statx cached mount identity: %w", err)
	}
	if sx.Mask&need != need || sx.Mnt_id == 0 {
		return MountStat{}, errors.New("kernel did not supply cached mount identity")
	}
	mode, err := fileMode(uint32(sx.Mode))
	if err != nil {
		return MountStat{}, err
	}
	return MountStat{Device: deviceNumber{sx.Dev_major, sx.Dev_minor}, Rdev: deviceNumber{sx.Rdev_major, sx.Rdev_minor}, Inode: sx.Ino, MountID: sx.Mnt_id, Mode: mode}, nil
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

// checkMountStat identifies the mount by STATX_MNT_ID, never st_dev: btrfs
// reports per-subvolume anonymous st_dev (79-U5a-R1-5).
func checkMountStat(e MountEntry, st MountStat) error {
	if e.ID != st.MountID {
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
	return inspectMounts(b, target, readMountTable)
}

func inspectMounts(b *pathBootstrap, target string, read func(*pathBootstrap) (MountTable, error)) (MountInspection, error) {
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
	t, err := read(b)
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
			// ELOOP, as a no-follow traversal reports a symlink: the caller's
			// InvalidArgument (79-U6b-6, 79-U6b-I3).
			return i, fmt.Errorf("symlink inspection target: %w", unix.ELOOP)
		}
		i.Stat = &st
		if len(i.Matches) == 1 {
			if err := checkMountStat(i.Matches[0], st); err != nil {
				return i, err
			}
		}
	}
	after, err := read(b)
	if err != nil {
		return i, err
	}
	if err := unchangedFor(t, after, target); err != nil {
		return i, err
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

// hostMountRoots opens kernel mountpoints beneath the process root, no-follow,
// and claims the held device for the snapshot's holder probe.
type hostMountRoots struct {
	root   *os.File
	device openDevice
}

func (h hostMountRoots) stat(e MountEntry, flags int, stat func(*os.File) (MountStat, error)) (MountStat, error) {
	f, err := openKernelMountRoot(h.root, e.Path, flags)
	if err != nil {
		return MountStat{}, err
	}
	st, err := stat(f)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return MountStat{}, errors.Join(err, closeErr)
	}
	return st, nil
}

func (h hostMountRoots) cached(e MountEntry) (MountStat, error) {
	return h.stat(e, unix.O_PATH, cachedMountStat)
}

func (h hostMountRoots) full(e MountEntry) (MountStat, error) {
	st, err := h.stat(e, unix.O_PATH, statMountFile)
	if err != nil {
		return MountStat{}, err
	}
	return st, checkMountStat(e, st)
}

// bound opens the kernel mountpoint again, O_RDONLY, to allow BLKGETDISKSEQ;
// the caller compares its identity with the inspected bound node.
func (h hostMountRoots) bound(e MountEntry) (MountStat, uint64, error) {
	var seq uint64
	st, err := h.stat(e, unix.O_RDONLY, func(f *os.File) (MountStat, error) {
		st, err := statMountFile(f)
		if err != nil {
			return MountStat{}, err
		}
		seq, err = (hostOpenDevice{f}).diskseq()
		return st, err
	})
	if err != nil {
		return MountStat{}, 0, err
	}
	return st, seq, checkMountStat(e, st)
}

// exclusive reopens the pin's own descriptor through its /proc magic link, which
// resolves to the held object, not a replaceable path. O_EXCL without O_CREAT
// claims a block device until close; EBUSY means another exclusive holder. The
// caller re-verifies rdev and diskseq of what was opened (79-U5a-R2-1). The held
// pin must stay open for the whole call: after a concurrent Close its fd number
// could be reused by another file; the rdev/diskseq re-check bounds that.
func (h hostMountRoots) exclusive() (openDevice, error) {
	held, ok := h.device.(hostOpenDevice)
	if !ok || held.File == nil {
		return nil, errors.New("snapshot requires a held host device")
	}
	fd, err := unix.Open("/proc/self/fd/"+strconv.FormatUint(uint64(held.Fd()), 10), unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.EBUSY) {
		return nil, errUnattributedHolder
	}
	if err != nil {
		return nil, fmt.Errorf("reopen held device exclusively: %w", err)
	}
	return hostOpenDevice{os.NewFile(uintptr(fd), held.Name())}, nil
}

// SnapshotDeviceUses classifies every mount in the qualified namespace, including
// block file binds on devtmpfs/tmpfs/other source filesystems, and opens only the
// roots that may be uses; with no filesystem use attributed it briefly claims the
// held device exclusively (79-U5a-R2-1). It never authorizes identity from source strings or
// assumes access to other namespaces. b.mu is held only for the table reads: a
// root's path walk can still wait on a parent network filesystem's dentry
// revalidation, but then only this call waits (79-U5a-R1-4).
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
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	root := os.NewFile(uintptr(fd), "/")
	defer root.Close()
	read := func() (MountTable, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		return readMountTable(b)
	}
	return snapshotDeviceUses(read, expected, hostMountRoots{root: root, device: pin.fd})
}
