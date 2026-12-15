package csi

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/flaminio/flaminio/meta/domain"
	"golang.org/x/sys/unix"
)

const beneathNoLinks = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS

func openBeneath(parent *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW), Mode: uint64(mode), Resolve: beneathNoLinks})
	if err != nil {
		return nil, fmt.Errorf("open pinned child %q: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func duplicateFile(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, errors.New("missing held descriptor")
	}
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate held descriptor: %w", err)
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

func trustedDirectory(f *os.File, private bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fmt.Errorf("stat trusted directory: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 || st.Mode&0022 != 0 || (private && st.Mode&0777 != 0700) {
		return errors.New("directory must be root-owned and non-writable by group/others; private state must be 0700")
	}
	return nil
}

// openTrustedDirectory never creates ancestors. Only the private final state
// directory may be created during bootstrap, through an already trusted parent.
func openTrustedDirectory(path string, createPrivate bool) (*os.File, error) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	current := os.NewFile(uintptr(fd), "/")
	if err = trustedDirectory(current, false); err != nil {
		_ = current.Close()
		return nil, err
	}
	if path == "/" {
		return current, nil
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, name := range components {
		private := createPrivate && i == len(components)-1
		next, openErr := openBeneath(current, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if private && errors.Is(openErr, unix.ENOENT) {
			if err = unix.Mkdirat(int(current.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = current.Close()
				return nil, fmt.Errorf("create private state directory: %w", err)
			}
			next, openErr = openBeneath(current, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if openErr == nil {
				openErr = current.Sync()
			}
		}
		_ = current.Close()
		if openErr != nil {
			if next != nil {
				_ = next.Close()
			}
			return nil, openErr
		}
		current = next
		if err = trustedDirectory(current, private); err != nil {
			_ = current.Close()
			return nil, fmt.Errorf("trusted ancestor %q: %w", name, err)
		}
	}
	return current, nil
}

func currentMountNamespace() (*os.File, mountNamespace, error) {
	// This proc magic link is the kernel namespace handle itself, not a CSI path.
	f, err := os.Open("/proc/thread-self/ns/mnt")
	if err != nil {
		return nil, mountNamespace{}, fmt.Errorf("open current mount namespace: %w", err)
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, mountNamespace{}, err
	}
	return f, mountNamespace{Device: uint64(st.Dev), Inode: st.Ino}, nil
}

func (b *pathBootstrap) checkNamespaceLocked() error {
	if b == nil || b.closed || b.root == nil || b.ns == nil {
		return errors.New("closed or missing path bootstrap")
	}
	f, ns, err := currentMountNamespace()
	if err != nil {
		return err
	}
	_ = f.Close()
	if ns != b.namespace {
		return errors.New("mount namespace differs from pinned bootstrap")
	}
	return nil
}

func acquirePathBootstrap(root, state string) (_ *pathBootstrap, err error) {
	if err = canonicalCSIPath(root); err != nil {
		return nil, err
	}
	if err = canonicalCSIPath(state); err != nil {
		return nil, err
	}
	if stateOverlapsVolumes(root, state) {
		return nil, errors.New("private state overlaps kubelet root or a volume path subtree")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	b := &pathBootstrap{rootPath: root, statePath: state}
	defer func() {
		if err != nil {
			_ = b.Close()
		}
	}()
	if b.root, err = openTrustedDirectory(root, false); err != nil {
		return nil, fmt.Errorf("pin kubelet root: %w", err)
	}
	if b.ns, b.namespace, err = currentMountNamespace(); err != nil {
		return nil, err
	}
	st, err := statMountFile(b.root)
	if err != nil {
		return nil, fmt.Errorf("inspect kubelet root: %w", err)
	}
	b.rootMountID = st.MountID
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("read boot identity: %w", err)
	}
	b.bootID = strings.TrimSuffix(string(boot), "\n")
	if !canonicalBootUUID(b.bootID) {
		return nil, errors.New("invalid kernel boot identity")
	}
	if b.state, err = openTrustedDirectory(state, true); err != nil {
		return nil, fmt.Errorf("pin private state: %w", err)
	}
	b.lock, err = openBeneath(b.state, "lock", unix.O_RDWR|unix.O_CREAT, 0600)
	if err != nil {
		return nil, fmt.Errorf("open private lifetime lock: %w", err)
	}
	var lockStat unix.Stat_t
	if err = unix.Fstat(int(b.lock.Fd()), &lockStat); err != nil {
		return nil, err
	}
	if lockStat.Mode&unix.S_IFMT != unix.S_IFREG || lockStat.Mode&0777 != 0600 || lockStat.Uid != 0 || lockStat.Nlink != 1 {
		return nil, errors.New("lifetime lock must be a private root-owned regular file")
	}
	if err = unix.Flock(int(b.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("acquire CSI lifetime lock: %w", err)
	}
	if err = b.lock.Sync(); err != nil {
		return nil, fmt.Errorf("sync lifetime lock: %w", err)
	}
	if err = b.state.Sync(); err != nil {
		return nil, fmt.Errorf("sync state directory: %w", err)
	}
	if err = b.checkNamespaceLocked(); err != nil {
		return nil, err
	}
	return b, nil
}

// readKubeletInventory reads the administrator's kubelet inventory without following
// links, beneath trusted root-owned ancestors: a root-owned single-link regular file that
// group and others cannot write, of at most maxKubeletInventory bytes (79-U7a-1).
func readKubeletInventory(path string) ([]byte, error) {
	if err := canonicalCSIPath(path); err != nil || path == "/" {
		return nil, errors.New("kubelet inventory path must be a canonical absolute file path")
	}
	dir, err := openTrustedDirectory(filepath.Dir(path), false)
	if err != nil {
		return nil, fmt.Errorf("kubelet inventory directory: %w", err)
	}
	defer dir.Close()
	f, err := openBeneath(dir, filepath.Base(path), unix.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("kubelet inventory: %w", err)
	}
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, fmt.Errorf("stat kubelet inventory: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Mode&0022 != 0 || st.Nlink != 1 || st.Size > maxKubeletInventory {
		return nil, errors.New("kubelet inventory must be a small root-owned single-link file that only root can write")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxKubeletInventory+1))
	if err != nil {
		return nil, fmt.Errorf("read kubelet inventory: %w", err)
	}
	if len(b) > maxKubeletInventory {
		return nil, errors.New("kubelet inventory exceeds its bound")
	}
	return b, nil
}

// checkProfileResources re-checks what the bootstrap pinned before a profile is issued:
// the lifetime flock is still held (the bootstrap is open), the mount namespace is the
// pinned one, the kubelet root is still a trusted directory on its pinned mount, and that
// mount is in a shared peer group, so mounts made here propagate to the kubelet's
// namespace (Bidirectional propagation; 79-U7a-5).
func (b *pathBootstrap) checkProfileResources() error {
	return b.checkProfileResourcesWith(readMountTable)
}

func (b *pathBootstrap) checkProfileResourcesWith(read func(*pathBootstrap) (MountTable, error)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if b.closed || b.lock == nil || b.state == nil {
		return errors.New("bootstrap no longer holds its lifetime lock")
	}
	if err := b.checkNamespaceLocked(); err != nil {
		return err
	}
	if err := trustedDirectory(b.root, false); err != nil {
		return fmt.Errorf("kubelet root: %w", err)
	}
	st, err := statMountFile(b.root)
	if err != nil {
		return fmt.Errorf("inspect kubelet root: %w", err)
	}
	if st.MountID != b.rootMountID {
		return errors.New("kubelet root moved to another mount")
	}
	table, err := read(b)
	if err != nil {
		return err
	}
	for _, e := range table.Entries {
		if e.ID != b.rootMountID {
			continue
		}
		for _, o := range e.Optional {
			if strings.HasPrefix(o, "shared:") {
				return nil
			}
		}
		return errors.New("kubelet root mount does not propagate to the kubelet (no shared peer group)")
	}
	return errors.New("kubelet root mount is missing from the mount table")
}

// checkSocketDir refuses the CSI socket's directory unless it is disjoint from the private
// state (79-U7b-F-1): the registrar and liveness-probe sidecars mount it, and must not reach
// the state through it. Paths alone cannot show that (the directory is a separate mount, at
// another path in this namespace), so beyond socketPathConflict the opened directory must be
// trusted (root-owned, not writable by group or others, reached without links) and
// socketDirDisjoint must hold.
func (b *pathBootstrap) checkSocketDir(socket string) error {
	if err := socketPathConflict(b.rootPath, b.statePath, socket); err != nil {
		return err
	}
	b.mu.Lock() // Against a concurrent Close; a closed bootstrap's state fails its stat.
	defer b.mu.Unlock()
	dir, err := openTrustedDirectory(filepath.Dir(socket), false)
	if err != nil {
		return fmt.Errorf("socket directory: %w", err)
	}
	defer dir.Close()
	return socketDirDisjoint(dir, b.state, filepath.Base(socket))
}

// socketDirDisjoint requires dir to be neither the state directory nor below or above it.
// It is not the state nor its profiles directory (by device and inode; the store admits no
// other directory below the state, scanState), and it holds nothing but at most the socket
// itself, a socket left by a previous start: every directory above the state holds an entry
// on the way to it.
func socketDirDisjoint(dir, state *os.File, socket string) error {
	var d unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &d); err != nil {
		return fmt.Errorf("stat socket directory: %w", err)
	}
	same := func(f *os.File) error {
		var s unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &s); err != nil {
			return fmt.Errorf("stat state directory: %w", err)
		}
		if s.Dev == d.Dev && s.Ino == d.Ino {
			return errors.New("socket directory is the private state or inside it")
		}
		return nil
	}
	if err := same(state); err != nil {
		return err
	}
	profiles, err := openBeneath(state, stateProfilesDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	switch {
	case err == nil:
		err = same(profiles)
		if closeErr := profiles.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	case !errors.Is(err, unix.ENOENT):
		return err
	}
	list, err := openBeneath(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer list.Close()
	names, err := list.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("list socket directory: %w", err)
	}
	if len(names) > 1 || (len(names) == 1 && names[0] != socket) {
		return fmt.Errorf("socket directory holds %q: it may hold only its socket %q", names, socket)
	}
	if len(names) == 1 {
		var s unix.Stat_t
		if err := unix.Fstatat(int(dir.Fd()), socket, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("stat socket: %w", err)
		}
		if s.Mode&unix.S_IFMT != unix.S_IFSOCK {
			return fmt.Errorf("socket directory's %q is not a socket", socket)
		}
	}
	return nil
}

func (s *qualifiedSession) pinVolumePath(path, volume string, kind volumePathKind, create bool) (*pinnedPath, error) {
	return s.pinVolumePathWith(path, volume, kind, create, readMountTable)
}

// removeCreatedLeaf undoes this call's exclusive creation while its continuous
// witness is held: the name must still be that inode on the parent's mount, so a
// mount on the leaf or a substituted name is never removed (79-U5a-R1-6).
func (p *pinnedPath) removeCreatedLeaf() error {
	const need = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_MNT_ID
	var witness, named unix.Statx_t
	if err := unix.Statx(int(p.created.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, need, &witness); err != nil {
		return fmt.Errorf("stat created leaf witness: %w", err)
	}
	if err := unix.Statx(int(p.parent.Fd()), p.base, unix.AT_SYMLINK_NOFOLLOW, need, &named); err != nil {
		return fmt.Errorf("stat created leaf: %w", err)
	}
	if witness.Mask&need != need || named.Mask&need != need || witness.Mnt_id != named.Mnt_id || witness.Ino != named.Ino ||
		witness.Dev_major != named.Dev_major || witness.Dev_minor != named.Dev_minor || witness.Mode&unix.S_IFMT != named.Mode&unix.S_IFMT {
		return errors.New("created leaf no longer matches its witness; preserved")
	}
	flags := 0
	if named.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(p.parent.Fd()), p.base, flags); err != nil {
		return fmt.Errorf("remove created leaf: %w", err)
	}
	return nil
}

// createLeafDir creates name beneath parent and opens its witness. No syscall
// creates and opens a directory at once, so if the open fails the just-created
// directory is removed best effort; the kernel refuses a non-empty directory or a
// mountpoint (79-U5a-R2-3). It shares the R2-4 same-type residual: an empty
// directory a root writer of the trusted parent swaps in could be removed.
func createLeafDir(parent *os.File, name string, open func(*os.File, string, int, uint32) (*os.File, error)) (*os.File, error) {
	if err := unix.Mkdirat(int(parent.Fd()), name, 0750); err != nil {
		return nil, fmt.Errorf("create pinned leaf: %w", err)
	}
	f, err := open(parent, name, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		if rmErr := unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove unwitnessed leaf: %w", rmErr))
		}
		return nil, err
	}
	return f, nil
}

func (s *qualifiedSession) pinVolumePathWith(path, volume string, kind volumePathKind, create bool, read func(*pathBootstrap) (MountTable, error)) (_ *pinnedPath, err error) {
	if !domain.ValidID(volume) {
		return nil, errors.New("invalid volume ID")
	}
	m, err := s.mapping(path, volume, kind)
	if err != nil {
		return nil, err
	}
	b := s.bootstrap
	b.mu.Lock()
	defer b.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err = b.checkNamespaceLocked(); err != nil {
		return nil, err
	}
	table, err := read(b)
	if err != nil {
		return nil, err
	}
	if err = table.validateVolumePath(path, b.rootPath); err != nil {
		return nil, err
	}
	rel := strings.TrimPrefix(path, b.rootPath+"/")
	parts := strings.Split(rel, "/")
	parent, err := duplicateFile(b.root)
	if err != nil {
		return nil, err
	}
	p := &pinnedPath{path: path, base: parts[len(parts)-1], parent: parent}
	defer func() {
		if err != nil {
			if p.created != nil {
				err = errors.Join(err, p.removeCreatedLeaf())
			}
			_ = p.Close()
		}
	}()
	for _, name := range parts[:len(parts)-1] {
		next, openErr := openBeneath(p.parent, name, unix.O_PATH|unix.O_DIRECTORY, 0)
		if create && errors.Is(openErr, unix.ENOENT) {
			if err = unix.Mkdirat(int(p.parent.Fd()), name, 0750); err != nil && !errors.Is(err, unix.EEXIST) {
				return nil, fmt.Errorf("create pinned parent: %w", err)
			}
			next, openErr = openBeneath(p.parent, name, unix.O_PATH|unix.O_DIRECTORY, 0)
		}
		if openErr != nil {
			return nil, openErr
		}
		if err = trustedDirectory(next, false); err != nil {
			_ = next.Close()
			return nil, err
		}
		st, statErr := statMountFile(next)
		if statErr != nil || st.MountID != b.rootMountID {
			_ = next.Close()
			return nil, errors.Join(statErr, errors.New("pinned parent crosses an unqualified mount"))
		}
		_ = p.parent.Close()
		p.parent = next
	}
	p.leaf, err = openBeneath(p.parent, p.base, unix.O_PATH, 0)
	fileLeaf := kind == volumePublishPath && m.block
	if create && errors.Is(err, unix.ENOENT) {
		if fileLeaf {
			p.created, err = openBeneath(p.parent, p.base, unix.O_CREAT|unix.O_EXCL|unix.O_RDONLY, 0600)
		} else {
			p.created, err = createLeafDir(p.parent, p.base, openBeneath)
		}
		if err == nil {
			p.leaf, err = duplicateFile(p.created)
		}
	}
	if err != nil {
		return nil, err
	}
	p.identity, err = statMountFile(p.leaf)
	if err != nil {
		return nil, err
	}
	if fileLeaf {
		if !p.identity.Mode.IsRegular() && !(p.identity.Mode&os.ModeDevice != 0 && p.identity.Mode&os.ModeCharDevice == 0 && !create) {
			return nil, errors.New("block publication leaf has the wrong type")
		}
	} else if !p.identity.Mode.IsDir() {
		return nil, errors.New("volume path is not a directory")
	}
	if create && len(table.at(path)) != 0 {
		return nil, errors.New("volume path already has a mount")
	}
	if err = b.checkNamespaceLocked(); err != nil {
		return nil, err
	}
	after, err := read(b)
	if err != nil {
		return nil, err
	}
	if err = unchangedFor(table, after, path); err != nil {
		return nil, err
	}
	return p, nil
}
