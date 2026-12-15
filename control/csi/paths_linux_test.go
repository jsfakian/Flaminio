package csi

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// 79-U5a-R2-3: a created leaf directory whose witness cannot be opened is
// removed, not orphaned as foreign for the retry; a filled one is preserved.
func TestCreateLeafDirRemovesUnwitnessedDirectory(t *testing.T) {
	dir := t.TempDir()
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	injected := errors.New("injected witness open failure")
	fail := func(*os.File, string, int, uint32) (*os.File, error) { return nil, injected }
	if f, err := createLeafDir(parent, "leaf", fail); f != nil || !errors.Is(err, injected) {
		t.Fatalf("witness failure: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "leaf")); !os.IsNotExist(err) {
		t.Fatalf("unwitnessed leaf orphaned: %v", err)
	}
	fill := func(_ *os.File, name string, _ int, _ uint32) (*os.File, error) {
		if err := os.WriteFile(filepath.Join(dir, name, "foreign"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		return nil, injected
	}
	if _, err := createLeafDir(parent, "filled", fill); !errors.Is(err, injected) || !errors.Is(err, unix.ENOTEMPTY) {
		t.Fatalf("filled leaf: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "filled", "foreign")); err != nil {
		t.Fatalf("filled leaf removed: %v", err)
	}
	f, err := createLeafDir(parent, "ok", openBeneath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if st, err := statMountFile(f); err != nil || !st.Mode.IsDir() {
		t.Fatalf("witness %+v %v", st, err)
	}
}

func TestPinnedOpenRejectsLinksEscapesAndParentSubstitution(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "parent")
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(original, "leaf"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := os.Rename(original, original+"-held"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(original, "leaf"), []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := openBeneath(parent, "leaf", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 20)
	n, err := f.Read(data)
	_ = f.Close()
	if err != nil || string(data[:n]) != "original" {
		t.Fatalf("reopened substituted pathname: %q %v", data[:n], err)
	}
	if err := os.Symlink(filepath.Join(original, "leaf"), filepath.Join(original+"-held", "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "../parent/leaf", filepath.Join(original, "leaf")} {
		f, err := openBeneath(parent, name, unix.O_RDONLY, 0)
		if f != nil {
			_ = f.Close()
		}
		if err == nil {
			t.Fatalf("followed/escaped pinned parent %q", name)
		}
	}
	// O_PATH|NOFOLLOW is allowed to return the link itself, never its target.
	link, err := openBeneath(parent, "link", unix.O_PATH, 0)
	if err == nil {
		defer link.Close()
		st, err := statMountFile(link)
		if err != nil || st.Mode&os.ModeSymlink == 0 {
			t.Fatalf("O_PATH followed link: %+v %v", st, err)
		}
	}
	proc, err := os.Open("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Close()
	magic, err := openBeneath(proc, strconv.Itoa(int(parent.Fd())), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if magic != nil {
		_ = magic.Close()
	}
	if err == nil {
		t.Fatal("followed proc magic link")
	}
}

func TestUnqualifiedPathMutationAndBootstrapRefusal(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "pods/x/volumes/kubernetes.io~csi/pv/mount")
	for _, s := range []*qualifiedSession{nil, {}, {bootstrap: &pathBootstrap{rootPath: dir}}} {
		if p, err := s.pinVolumePath(target, "v", volumePublishPath, true); err == nil {
			if p != nil {
				_ = p.Close()
			}
			t.Fatal("unqualified creation succeeded")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "pods")); !os.IsNotExist(err) {
		t.Fatalf("unqualified effect: %v", err)
	}
	for _, tc := range []struct{ root, state string }{
		{"/", dir + "/state"}, {dir + "/.", dir + "/state"}, {dir, dir + "/pods/state"}, {dir, dir + "/plugins/kubernetes.io/csi/state"}, {dir, dir}, {dir, dir + "/state/.."},
	} {
		if b, err := acquirePathBootstrap(tc.root, tc.state); err == nil {
			_ = b.Close()
			t.Fatalf("unsafe bootstrap %+v", tc)
		}
	}
	if os.Geteuid() != 0 {
		if b, err := acquirePathBootstrap(dir, dir+"/state"); err == nil {
			_ = b.Close()
			t.Fatal("untrusted temporary ancestors admitted")
		}
		if _, err := os.Stat(dir + "/state"); !os.IsNotExist(err) {
			t.Fatalf("state created before trust: %v", err)
		}
	}
}

// 79-U7b-F-1: the socket directory the sidecars share is neither the state nor below or
// above it: not the state or its profiles directory (by identity: an empty profiles
// directory passes the contents rule), and holding nothing but a socket left by a previous
// start, so no directory above the state (which holds the way to it) passes.
func TestSocketDirDisjoint(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "csi.flaminio.io")
	state := filepath.Join(plugin, "node-state")
	sockets := filepath.Join(plugin, "socket")
	for _, d := range []string{filepath.Join(state, stateProfilesDir), sockets} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	open := func(path string) *os.File {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	st := open(state)
	check := func(path string) error {
		t.Helper()
		return socketDirDisjoint(open(path), st, "csi.sock")
	}
	if err := check(sockets); err != nil {
		t.Fatalf("empty socket directory refused: %v", err)
	}
	if err := unix.Mknod(filepath.Join(sockets, "csi.sock"), unix.S_IFSOCK|0o600, 0); err != nil {
		t.Fatal(err)
	}
	if err := check(sockets); err != nil {
		t.Fatalf("socket directory with a previous start's socket refused: %v", err)
	}
	for name, path := range map[string]string{
		"the state": state, "the empty profiles directory": filepath.Join(state, stateProfilesDir),
		"the plugin directory (the state's parent)": plugin, "the state's grandparent": dir,
	} {
		if err := check(path); err == nil {
			t.Errorf("%s accepted as the socket directory", name)
		}
	}
	other := filepath.Join(dir, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, setup := range map[string]func(string) error{
		"a regular file named csi.sock": func(p string) error { return os.WriteFile(filepath.Join(p, "csi.sock"), nil, 0o600) },
		"a directory named csi.sock":    func(p string) error { return os.Mkdir(filepath.Join(p, "csi.sock"), 0o700) },
		"another entry":                 func(p string) error { return os.WriteFile(filepath.Join(p, "lock"), nil, 0o600) },
		"the socket and another entry": func(p string) error {
			return errors.Join(unix.Mknod(filepath.Join(p, "csi.sock"), unix.S_IFSOCK|0o600, 0), os.Mkdir(filepath.Join(p, "node-state"), 0o700))
		},
	} {
		if err := errors.Join(os.RemoveAll(other), os.Mkdir(other, 0o700), setup(other)); err != nil {
			t.Fatal(err)
		}
		if err := check(other); err == nil {
			t.Errorf("socket directory holding %s accepted", name)
		}
	}
}

// These root-only components use ordinary files/FDs/flock, never mounts, loops or
// existing kubelet paths. Qualification is synthetic; bootstrap trust checks run.
func rootPathFixture(t *testing.T) (string, string, string) {
	t.Helper()
	if os.Getenv("FLAMINIO_CSI_PATH_ROOT_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_PATH_ROOT_TEST=1 for authorized own /run file/FD/flock component checks")
	}
	if os.Geteuid() != 0 {
		t.Fatal("root path component explicitly requested without root")
	}
	dir, err := os.MkdirTemp("/run", "flaminio-csi-test.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var st unix.Stat_t
		if filepath.Dir(dir) != "/run" || !strings.HasPrefix(filepath.Base(dir), "flaminio-csi-test.") || unix.Lstat(dir, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 || st.Mode&0777 != 0700 {
			t.Errorf("preserving scratch after ownership change: %s", dir)
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	root := filepath.Join(dir, "kubelet")
	state := filepath.Join(root, "plugins/csi.flaminio.io/node-state")
	if err := os.MkdirAll(filepath.Dir(state), 0700); err != nil {
		t.Fatal(err)
	}
	return dir, root, state
}

func rootPathSession(t *testing.T, root, state string) *qualifiedSession {
	t.Helper()
	b, err := acquirePathBootstrap(root, state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := (HostMounter{}).MountTable(b); err != nil {
		t.Fatalf("root path component table prerequisite: %v", err)
	}
	return &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: root, namespace: b.namespace, mappings: map[string]volumePathMapping{}}}
}

func TestRootPathsCreatePinAndOriginalWitness(t *testing.T) {
	_, root, state := rootPathFixture(t)
	s := rootPathSession(t, root, state)
	for _, raw := range []bool{false, true} {
		path := filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("v"))), "globalmount")
		m := volumePathMapping{volume: "v", kind: volumeStagePath}
		if raw {
			path = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging/pv")
			m.pv, m.block = "pv", true
		}
		s.profile.mappings[path] = m
		p, err := s.pinVolumePath(path, "v", volumeStagePath, true)
		if err != nil {
			t.Fatal(err)
		}
		if !p.identity.Mode.IsDir() || p.created == nil {
			t.Fatal("stage did not reserve a witnessed directory")
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []bool{false, true} {
		path := filepath.Join(root, "pods/pod/volumes/kubernetes.io~csi/pv/mount")
		m := volumePathMapping{volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath}
		if raw {
			path = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish/pv/pod")
			m.block = true
		}
		s.profile.mappings[path] = m
		p, err := s.pinVolumePath(path, "v", volumePublishPath, true)
		if err != nil {
			t.Fatal(err)
		}
		witness := p.takeCreatedWitness()
		if witness == nil {
			t.Fatal("exclusive creation lost original witness")
		}
		if p.takeCreatedWitness() != nil {
			t.Fatal("witness transferred twice")
		}
		st, err := statMountFile(witness)
		if err != nil || st.Inode != p.identity.Inode || st.Device != p.identity.Device || raw != st.Mode.IsRegular() {
			t.Fatalf("wrong original witness %+v %v", st, err)
		}
		if err := p.closeRoot(); err != nil {
			t.Fatal(err)
		}
		if _, err := witness.Stat(); err != nil {
			t.Fatalf("closeRoot closed original witness: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := witness.Stat(); err != nil {
			t.Fatalf("Close closed transferred witness: %v", err)
		}
		_ = witness.Close()
		retry, err := s.pinVolumePath(path, "v", volumePublishPath, true)
		if err != nil {
			t.Fatal(err)
		}
		if retry.takeCreatedWitness() != nil {
			t.Fatal("preexisting object gained witness")
		}
		_ = retry.Close()
	}
	if err := s.bootstrap.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging/closed")
	s.profile.mappings[path] = volumePathMapping{volume: "v", pv: "closed", kind: volumeStagePath, block: true}
	if p, err := s.pinVolumePath(path, "v", volumeStagePath, true); err == nil {
		_ = p.Close()
		t.Fatal("closed bootstrap created leaf")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("closed session effect %v", err)
	}
}

func TestRootPathsBootstrapRejectsUnsafeStateAndLockObjects(t *testing.T) {
	for _, name := range []string{"private-mode", "state-link", "lock-link", "lock-hardlink", "lock-mode", "untrusted-root", "state-slash", "state-plugins"} {
		t.Run(name, func(t *testing.T) {
			dir, root, state := rootPathFixture(t)
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(state, "lock")
			if err := os.WriteFile(lock, []byte("preserve"), 0600); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(dir, "foreign")
			if err := os.WriteFile(foreign, []byte("foreign"), 0600); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "private-mode":
				if err := os.Chmod(state, 0750); err != nil {
					t.Fatal(err)
				}
			case "state-link":
				if err := os.Rename(state, state+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(state+"-original", state); err != nil {
					t.Fatal(err)
				}
			case "lock-link":
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, lock); err != nil {
					t.Fatal(err)
				}
			case "lock-hardlink":
				if err := os.Link(lock, lock+"-alias"); err != nil {
					t.Fatal(err)
				}
			case "lock-mode":
				if err := os.Chmod(lock, 0644); err != nil {
					t.Fatal(err)
				}
			case "untrusted-root":
				if err := os.Chmod(root, 0770); err != nil {
					t.Fatal(err)
				}
			case "state-slash": // 79-U5a-R1-7: would skip the 0700 check and lock /lock.
				state = "/"
			case "state-plugins": // An ancestor of the CSI volume subtree.
				state = filepath.Join(root, "plugins")
			}
			_, slashLockErr := os.Lstat("/lock")
			before := countOwnedInodeFDs(t, root)
			if b, err := acquirePathBootstrap(root, state); err == nil {
				_ = b.Close()
				t.Fatal("unsafe bootstrap accepted")
			}
			if after := countOwnedInodeFDs(t, root); after != before {
				t.Fatalf("failed bootstrap leaked root descriptors: %d -> %d", before, after)
			}
			if data, err := os.ReadFile(foreign); err != nil || string(data) != "foreign" {
				t.Fatalf("foreign object changed %q %v", data, err)
			}
			if _, err := os.Lstat("/lock"); os.IsNotExist(slashLockErr) && !os.IsNotExist(err) {
				t.Fatalf("refused bootstrap created /lock: %v", err)
			}
		})
	}
}

// 79-U5a-R1-2/R1-6: unrelated churn between the two reads keeps the pin; a
// failure after exclusive creation removes only the still-witnessed leaf.
func TestRootPathsPinChurnAndCreatedLeafCleanup(t *testing.T) {
	for _, name := range []string{"unrelated", "relevant", "read-error", "replaced"} {
		for _, raw := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-raw=%v", name, raw), func(t *testing.T) {
				_, root, state := rootPathFixture(t)
				s := rootPathSession(t, root, state)
				path := filepath.Join(root, "pods/pod/volumes/kubernetes.io~csi/pv/mount")
				m := volumePathMapping{volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath}
				if raw {
					path, m.block = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish/pv/pod"), true
				}
				s.profile.mappings[path] = m
				calls := 0
				read := func(b *pathBootstrap) (MountTable, error) {
					calls++
					table, err := readMountTable(b)
					if calls == 1 || err != nil {
						return table, err
					}
					row := "999999999 1 0:999 / /flaminio-unrelated-churn rw - tmpfs none rw\n"
					switch name {
					case "relevant":
						row = "999999999 1 0:999 / " + path + "/child rw - tmpfs none rw\n"
					case "read-error":
						return MountTable{}, errors.New("injected second read failure")
					case "replaced":
						if err := os.Rename(path, path+"-moved"); err != nil {
							return MountTable{}, err
						}
						if err := os.Mkdir(path, 0700); err != nil {
							return MountTable{}, err
						}
						return MountTable{}, errors.New("injected failure after substitution")
					}
					data, err := os.ReadFile("/proc/thread-self/mountinfo")
					if err != nil {
						return MountTable{}, err
					}
					changed, err := parseMountTable(strings.NewReader(string(data) + row))
					changed.Namespace = b.namespace
					return changed, err
				}
				p, err := s.pinVolumePathWith(path, "v", volumePublishPath, true, read)
				if name == "unrelated" {
					if err != nil || p.takeCreatedWitness() == nil {
						t.Fatalf("unrelated churn voided pin: %v", err)
					}
					_ = p.Close()
					return
				}
				if err == nil {
					_ = p.Close()
					t.Fatal("failed pin succeeded")
				}
				if name == "replaced" {
					if st, err := os.Lstat(path); err != nil || !st.IsDir() {
						t.Fatalf("substituted name removed: %v", err)
					}
					return
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("created leaf left behind: %v", err)
				}
				retry, err := s.pinVolumePath(path, "v", volumePublishPath, true)
				if err != nil {
					t.Fatal(err)
				}
				defer retry.Close()
				if retry.takeCreatedWitness() == nil {
					t.Fatal("retry saw its own earlier leaf as foreign")
				}
			})
		}
	}
}

func TestRootPathsRefuseSymlinksTypesAndWritableAncestors(t *testing.T) {
	for _, name := range []string{"ancestor-link", "leaf-link", "wrong-type", "writable-parent"} {
		t.Run(name, func(t *testing.T) {
			dir, root, state := rootPathFixture(t)
			s := rootPathSession(t, root, state)
			path := filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish/pv/pod")
			s.profile.mappings[path] = volumePathMapping{volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath, block: true}
			parent := filepath.Dir(path)
			if err := os.MkdirAll(parent, 0700); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(dir, "foreign")
			if err := os.Mkdir(foreign, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(foreign, "sentinel"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "ancestor-link":
				if err := os.Remove(parent); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, parent); err != nil {
					t.Fatal(err)
				}
			case "leaf-link":
				if err := os.Symlink(filepath.Join(foreign, "sentinel"), path); err != nil {
					t.Fatal(err)
				}
			case "wrong-type":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "writable-parent":
				if err := os.Chmod(parent, 0770); err != nil {
					t.Fatal(err)
				}
			}
			if p, err := s.pinVolumePath(path, "v", volumePublishPath, true); err == nil {
				_ = p.Close()
				t.Fatal("unsafe path admitted")
			}
			data, err := os.ReadFile(filepath.Join(foreign, "sentinel"))
			if err != nil || string(data) != "keep" {
				t.Fatalf("foreign content changed %q %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(foreign, "pod")); !os.IsNotExist(err) {
				t.Fatalf("effect followed ancestor link %v", err)
			}
		})
	}
}

// 79-U7b-F-1: checkSocketDir pins a trusted socket directory beside the state: the plugin
// directory (the pre-F-1 layout), a directory writable by group or others, one reached
// through a link and a closed bootstrap are refused; with FLAMINIO_CSI_ROOT_LOOP_TEST=1 also
// the empty profiles directory bound elsewhere, which only its identity gives away.
func TestRootPathsSocketDirTrustAndPlace(t *testing.T) {
	dir, root, state := rootPathFixture(t)
	b, err := acquirePathBootstrap(root, state)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sockets := filepath.Join(dir, "socket")
	writable := filepath.Join(dir, "writable")
	for _, d := range []string{sockets, writable, filepath.Join(state, stateProfilesDir)} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(writable, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sockets, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := b.checkSocketDir(filepath.Join(sockets, "csi.sock")); err != nil {
		t.Fatalf("trusted socket directory refused: %v", err)
	}
	for name, socket := range map[string]string{
		"the plugin directory":   filepath.Join(filepath.Dir(state), "csi.sock"),
		"a writable directory":   filepath.Join(writable, "csi.sock"),
		"a link to a directory":  filepath.Join(dir, "link", "csi.sock"),
		"the profiles directory": filepath.Join(state, stateProfilesDir, "csi.sock"),
	} {
		if err := b.checkSocketDir(socket); err == nil {
			t.Errorf("%s accepted as the socket directory", name)
		}
	}
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") == "1" {
		bound := filepath.Join(dir, "bound")
		if err := os.Mkdir(bound, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mount(filepath.Join(state, stateProfilesDir), bound, "", unix.MS_BIND, ""); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := unix.Unmount(bound, unix.UMOUNT_NOFOLLOW); err != nil {
				t.Errorf("unmount own bind %s: %v", bound, err)
			}
		})
		if err := b.checkSocketDir(filepath.Join(bound, "csi.sock")); err == nil {
			t.Error("the empty profiles directory bound elsewhere accepted as the socket directory")
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.checkSocketDir(filepath.Join(sockets, "csi.sock")); err == nil {
		t.Error("closed bootstrap checked a socket directory")
	}
}

func TestRootPathsBootstrapLockAndModes(t *testing.T) {
	_, root, state := rootPathFixture(t)
	b, err := acquirePathBootstrap(root, state)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for path, want := range map[string]uint32{state: 0700, filepath.Join(state, "lock"): 0600} {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil || st.Uid != 0 || st.Mode&0777 != want {
			t.Fatalf("private setup %s: %+v %v", path, st, err)
		}
	}
	child := func(blocked bool) {
		t.Helper()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestRootPathsLockChild$", "-test.v")
		cmd.Env = append(os.Environ(), "FLAMINIO_CSI_LOCK_CHILD="+strconv.FormatBool(blocked), "FLAMINIO_CSI_LOCK_ROOT="+root, "FLAMINIO_CSI_LOCK_STATE="+state)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("second-process lock: %s %v", out, err)
		}
	}
	child(true)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	child(false) // Process exit, without Close, releases its acquired flock too.
	reopened, err := acquirePathBootstrap(root, state)
	if err != nil {
		t.Fatalf("child exit retained lock: %v", err)
	}
	_ = reopened.Close()
	if err := os.Chmod(filepath.Join(state, "lock"), 0644); err != nil {
		t.Fatal(err)
	}
	if bad, err := acquirePathBootstrap(root, state); err == nil {
		_ = bad.Close()
		t.Fatal("nonprivate lock accepted")
	}
}

func TestRootPathsLockChild(t *testing.T) {
	mode := os.Getenv("FLAMINIO_CSI_LOCK_CHILD")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	if os.Getenv("FLAMINIO_CSI_PATH_ROOT_TEST") != "1" || os.Geteuid() != 0 {
		t.Fatal("root fixture helper requires explicit component mode")
	}
	root, state := os.Getenv("FLAMINIO_CSI_LOCK_ROOT"), os.Getenv("FLAMINIO_CSI_LOCK_STATE")
	if !strings.HasPrefix(root, "/run/flaminio-csi-test.") || !beneath(state, root) {
		t.Fatal("helper received non-owned paths")
	}
	b, err := acquirePathBootstrap(root, state)
	if mode == "true" {
		if !errors.Is(err, unix.EWOULDBLOCK) {
			if b != nil {
				_ = b.Close()
			}
			t.Fatalf("held process flock not refused: %v", err)
		}
		return
	}
	if mode != "false" || err != nil {
		t.Fatalf("unexpected helper result %q: %v", mode, err)
	}
	// Deliberately leave this sole lock to process exit, proving kernel release.
	fmt.Printf("acquired owned process lock\n")
}
