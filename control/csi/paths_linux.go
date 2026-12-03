package csi

import (
	"errors"
	"fmt"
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
	if root == "/" || beneath(root, state) || beneath(state, filepath.Join(root, "pods")) || beneath(state, filepath.Join(root, "plugins/kubernetes.io/csi")) {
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

func (s *qualifiedSession) pinVolumePath(path, volume string, kind volumePathKind, create bool) (_ *pinnedPath, err error) {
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
	table, err := readMountTable(b)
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
			var f *os.File
			f, err = openBeneath(p.parent, p.base, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0600)
			if err == nil {
				p.created, err = openBeneath(p.parent, p.base, unix.O_PATH, 0)
				_ = f.Close()
			}
		} else {
			err = unix.Mkdirat(int(p.parent.Fd()), p.base, 0750)
			if err == nil {
				p.created, err = openBeneath(p.parent, p.base, unix.O_PATH|unix.O_DIRECTORY, 0)
			}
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
	after, err := readMountTable(b)
	if err != nil {
		return nil, err
	}
	if after.digest != table.digest {
		return nil, errors.New("mount topology changed while pinning volume path")
	}
	return p, nil
}
