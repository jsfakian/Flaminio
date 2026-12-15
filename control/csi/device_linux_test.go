package csi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestHostDeviceFSOpenRefusesSymlink(t *testing.T) {
	fs := hostDeviceFS{}
	path := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(path, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := path + "-link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		path string
		mode os.FileMode
	}{{path, 0}, {link, os.ModeSymlink}} {
		st, err := fs.lstat(fixture.path)
		if err != nil || st.mode != fixture.mode {
			t.Fatalf("lstat %s: mode=%v err=%v", fixture.path, st.mode, err)
		}
	}
	opened, err := fs.open(link)
	if opened != nil {
		_ = opened.Close()
		t.Fatal("symlink open returned a handle")
	}
	if !errors.Is(err, unix.ELOOP) {
		t.Fatalf("symlink open: want ELOOP, got %v", err)
	}
	// The underlying opener permits a regular file; the higher-level pin performs the
	// block-device checks. This control distinguishes nofollow from an arbitrary refusal.
	opened, err = fs.open(path)
	if err != nil || opened == nil {
		t.Fatalf("regular open: handle=%v err=%v", opened, err)
	}
	defer opened.Close()
	st, err := opened.stat()
	if err != nil || st.mode != 0 {
		t.Fatalf("regular fstat: mode=%v err=%v", st.mode, err)
	}
}

func TestHeldDeviceDuplicationUsesObjectNotReplacedPath(t *testing.T) {
	// A regular owned file safely exercises the exact host duplication operation;
	// this does not assert real block-device/ublk conformance.
	dir := t.TempDir()
	path := filepath.Join(dir, "diagnostic-device")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pin := &devicePin{path: path, fd: hostOpenDevice{f}}
	defer pin.Close()
	old, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+"-held"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	dup, err := pin.duplicateFile()
	if err != nil {
		t.Fatal(err)
	}
	defer dup.Close()
	st, err := dup.Stat()
	if err != nil || !os.SameFile(old, st) {
		t.Fatalf("duplicated replacement instead of held object: %v %v", st, err)
	}
	flags, err := unix.FcntlInt(dup.Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("duplicate lacks CLOEXEC: %d %v", flags, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	if n, err := dup.ReadAt(buf, 0); err != nil || n != 8 || string(buf) != "original" {
		t.Fatalf("duplicate did not retain original: %q %v", buf, err)
	}
	foreign, err := os.ReadFile(path)
	if err != nil || string(foreign) != "foreign" {
		t.Fatalf("replacement changed: %q %v", foreign, err)
	}
	if extra, err := pin.duplicateFile(); err == nil {
		_ = extra.Close()
		t.Fatal("closed original silently reopened its diagnostic path")
	}
	for _, p := range []*devicePin{nil, {}, {fd: &fixtureOpenDevice{fs: newFixtureDeviceFS()}}} {
		if f, err := p.duplicateFile(); err == nil {
			_ = f.Close()
			t.Fatal("missing/unsupported duplicator accepted")
		}
	}
}

// Diagnostic paths map to private aliases for lstat and to their own loop paths
// for open, because scratch /tmp may be nodev. All node/open/fstat/diskseq facts
// come from hostDeviceFS; this does not prove same-path ublk identity or pinning.
// The sysfs directory is the injection explicitly called for by #15's S9 tests.
type loopPathDeviceFS struct {
	hostDeviceFS
	paths, openPaths                        map[string]string
	openPath                                string
	active, opens, closes, fstats, diskseqs int
}

func (f *loopPathDeviceFS) path(path string) string {
	if mapped, ok := f.paths[path]; ok {
		return mapped
	}
	return path
}

func (f *loopPathDeviceFS) lstat(path string) (deviceStat, error) {
	return f.hostDeviceFS.lstat(f.path(path))
}

func (f *loopPathDeviceFS) open(path string) (openDevice, error) {
	actual := f.path(path)
	if mapped, ok := f.openPaths[path]; ok {
		actual = mapped
	}
	if f.openPath != "" {
		actual = f.openPath
	}
	fd, err := f.hostDeviceFS.open(actual)
	if err != nil {
		return nil, err
	}
	f.active++
	f.opens++
	return &countedLoopDevice{openDevice: fd, fs: f}, nil
}

type countedLoopDevice struct {
	openDevice
	fs     *loopPathDeviceFS
	closed bool
}

func (f *countedLoopDevice) stat() (deviceStat, error) {
	f.fs.fstats++
	return f.openDevice.stat()
}

func (f *countedLoopDevice) diskseq() (uint64, error) {
	f.fs.diskseqs++
	return f.openDevice.diskseq()
}

func (f *countedLoopDevice) Close() error {
	if f.closed {
		return errors.New("double close")
	}
	f.closed = true
	f.fs.active--
	f.fs.closes++
	return f.openDevice.Close()
}

type rootLoopDevice struct {
	path, backing, alias string
	rdev                 deviceNumber
	diskseq              uint64
}

func rootLoopDevices(t *testing.T) []rootLoopDevice {
	t.Helper()
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_ROOT_LOOP_TEST=1 on an authorized scratch host")
	}
	if os.Geteuid() != 0 {
		t.Fatal("root/loop test explicitly requested but not running as root")
	}
	dir, err := os.MkdirTemp("", "flaminio-csi-root-loop-")
	if err != nil {
		t.Fatal(err)
	}
	var loops []rootLoopDevice
	t.Cleanup(func() {
		clean := true
		for _, loop := range loops {
			// Never detach a loop if another owner has replaced its backing file.
			out, err := exec.Command("losetup", "--noheadings", "--raw", "--output", "BACK-FILE", loop.path).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != loop.backing {
				t.Errorf("keeping %s and %s: ownership check: %q, %v", loop.path, dir, out, err)
				clean = false
				continue
			}
			if out, err := exec.Command("losetup", "--detach", loop.path).CombinedOutput(); err != nil {
				t.Errorf("keeping backing in %s: detach %s: %s: %v", dir, loop.path, out, err)
				clean = false
				continue
			}
			// Detach is lazy even after the last close. Allow cleanup to complete,
			// but preserve backing on any error or a pin that keeps it associated.
			detached := false
			for attempt := 0; attempt < 100; attempt++ {
				out, err = exec.Command("losetup", "--associated", loop.backing, "--noheadings", "--output", "NAME").CombinedOutput()
				if err != nil {
					break
				}
				if len(strings.TrimSpace(string(out))) == 0 {
					detached = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !detached {
				t.Errorf("keeping backing in %s: still associated: %q, %v", dir, out, err)
				clean = false
				continue
			}
			t.Logf("cleanup detached own %s backing=%s", loop.path, loop.backing)
		}
		if clean {
			if err := os.RemoveAll(dir); err != nil {
				t.Errorf("remove own scratch %s: %v", dir, err)
			}
		}
	})
	for i := 0; i < 2; i++ {
		backing := filepath.Join(dir, fmt.Sprintf("backing-%d", i))
		f, err := os.OpenFile(backing, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Truncate(1 << 20)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("create backing: truncate=%v close=%v", err, closeErr)
		}
		out, err := exec.Command("losetup", "--find", "--show", "--read-only", backing).CombinedOutput()
		if err != nil {
			t.Fatalf("allocate own read-only loop: %s: %v", out, err)
		}
		loops = append(loops, rootLoopDevice{path: strings.TrimSpace(string(out)), backing: backing})
		loop := &loops[len(loops)-1]
		fd, err := (hostDeviceFS{}).open(loop.path)
		if err != nil {
			t.Fatal(err)
		}
		st, statErr := fd.stat()
		seq, seqErr := fd.diskseq()
		ro, roErr := unix.IoctlGetInt(int(fd.(hostOpenDevice).Fd()), unix.BLKROGET)
		closeErr = fd.Close()
		if statErr != nil || !st.block() || seqErr != nil || seq == 0 || roErr != nil || ro != 1 || closeErr != nil {
			t.Fatalf("loop facts: stat=%+v/%v seq=%d/%v ro=%d/%v close=%v", st, statErr, seq, seqErr, ro, roErr, closeErr)
		}
		loop.rdev, loop.diskseq = st.rdev, seq
		loop.alias = filepath.Join(dir, fmt.Sprintf("ublkb%d", 1048574+i))
		if err := unix.Mknod(loop.alias, unix.S_IFBLK|0o600, int(unix.Mkdev(st.rdev.Major, st.rdev.Minor))); err != nil {
			t.Fatal(err)
		}
		alias, err := (hostDeviceFS{}).lstat(loop.alias)
		if err != nil || !alias.block() || alias.rdev != loop.rdev {
			t.Fatalf("alias does not identify own loop: stat=%+v err=%v", alias, err)
		}
		t.Logf("own read-only loop=%s backing=%s alias=%s rdev=%s diskseq=%d", loop.path, backing, loop.alias, loop.rdev, loop.diskseq)
	}
	return loops
}

// These are real Linux comparisons of the device pin (79-U5a): the expected lifetime's
// path, rdev and diskseq against the opened node. They do not establish ublk ID pinning,
// raw-block restart safety or clock admission.
func TestHostMounterRootLoopIdentityComparisons(t *testing.T) {
	loops := rootLoopDevices(t)
	const pathA, pathB = "/dev/ublkb1048574", "/dev/ublkb1048575"
	for _, name := range []string{"match", "foreign-loop-path", "reply-node-versus-sysfs", "reply-sysfs-versus-node", "reply-rdev", "diskseq", "fstat-race"} {
		t.Run(name, func(t *testing.T) {
			expected := fixtureIdentity("v")
			expected.Device, expected.Rdev, expected.Diskseq = pathA, loops[0].rdev, loops[0].diskseq
			sysfsRdev := expected.Rdev
			fs := &loopPathDeviceFS{
				paths:     map[string]string{pathA: loops[0].alias, pathB: loops[1].alias},
				openPaths: map[string]string{pathA: loops[0].path, pathB: loops[1].path},
			}
			wantOpens, wantSeqs := 1, 1
			switch name {
			case "foreign-loop-path":
				expected.Device = loops[0].path
				wantOpens, wantSeqs = 0, 0
			case "reply-node-versus-sysfs":
				sysfsRdev = loops[1].rdev
				wantOpens, wantSeqs = 0, 0
			case "reply-sysfs-versus-node":
				expected.Rdev, sysfsRdev = loops[1].rdev, loops[1].rdev
				wantOpens, wantSeqs = 0, 0
			case "reply-rdev":
				expected.Rdev = loops[1].rdev
				wantSeqs = 0
			case "diskseq":
				expected.Diskseq++
			case "fstat-race":
				fs.openPath = loops[1].path
				wantSeqs = 0
			}
			sysfsRoot := t.TempDir()
			devDir := filepath.Join(sysfsRoot, filepath.Base(pathA))
			if err := os.Mkdir(devDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(devDir, "dev"), []byte(sysfsRdev.String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			pin, err := HostMounter{devices: fs, sysfsRoot: sysfsRoot}.pinDevice(expected.Device, &expected)
			if name == "match" {
				if err != nil {
					t.Fatal(err)
				}
				if err := pin.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				var invalid deviceError
				if !errors.As(err, &invalid) || pin != nil {
					t.Fatalf("pinned a mismatched device: %v", err)
				}
			}
			if fs.active != 0 || fs.opens != wantOpens || fs.closes != wantOpens || fs.fstats != wantOpens || fs.diskseqs != wantSeqs {
				t.Errorf("pins active=%d opens=%d closes=%d fstat=%d BLKGETDISKSEQ=%d, want opens %d diskseq %d", fs.active, fs.opens, fs.closes, fs.fstats, fs.diskseqs, wantOpens, wantSeqs)
			}
			t.Logf("err=%v pins closed=%d active=%d fstat=%d BLKGETDISKSEQ=%d", err, fs.closes, fs.active, fs.fstats, fs.diskseqs)
		})
	}
}

type rootUblkBridgeOutput struct {
	mu    sync.Mutex
	log   string
	ready chan string
	sent  bool
}

func (o *rootUblkBridgeOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.log)+len(p) > 128<<10 {
		return 0, errors.New("bridge output exceeded its bound")
	}
	o.log += string(p)
	if !o.sent && strings.Contains(o.log, "\nFLAMINIO_CSI_READY\n") {
		o.sent = true
		o.ready <- o.log
	}
	return len(p), nil
}

func (o *rootUblkBridgeOutput) output() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.log
}

func rootUblkBridgeIdentities(output string, pid int) ([]DeviceIdentity, error) {
	var identities []DeviceIdentity
	for line := range strings.Lines(output) {
		if !strings.HasPrefix(line, "FLAMINIO_CSI_DEVICE ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 6 || fields[1] != strconv.Itoa(pid) || fields[2] != strconv.Itoa(len(identities)) || len(identities) == 2 {
			return nil, fmt.Errorf("invalid bridge ownership record %q", line)
		}
		id := fixtureIdentity("v")
		id.Device = fields[3]
		var err error
		id.Rdev, err = parseDeviceNumber(fields[4])
		if err != nil || id.Device != "/dev/ublkb"+fields[2] || id.Rdev.Major == 0 {
			return nil, fmt.Errorf("invalid bridge device record %q", line)
		}
		id.Diskseq, err = strconv.ParseUint(fields[5], 10, 64)
		if err != nil || id.Diskseq == 0 || strconv.FormatUint(id.Diskseq, 10) != fields[5] {
			return nil, fmt.Errorf("invalid bridge diskseq %q", line)
		}
		identities = append(identities, id)
	}
	if len(identities) != 2 || identities[0].Rdev == identities[1].Rdev || identities[0].Diskseq == identities[1].Diskseq {
		return nil, fmt.Errorf("bridge did not announce two distinct owned devices: %+v", identities)
	}
	return identities, nil
}

func rootUblkMountNamespace(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Fatal("explicit ublk mount gate requires root")
	}
	current, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	initial, err := os.Readlink("/proc/1/ns/mnt")
	if err != nil || current == initial {
		t.Fatalf("ublk mount gate requires an isolated mount namespace: %v", err)
	}
	st, err := os.Lstat("/run/ublksrvd")
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 || st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatalf("ublk mount gate requires a root-owned mode 0700 /run/ublksrvd: %v", err)
	}
	if os.Getenv("FLAMINIO_UBLK_KERNEL_GATES") != "1" {
		t.Fatal("explicit Rust kernel gate opt-in is also required")
	}
	return current
}

func rootUblkKernelPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	for _, pattern := range []string{"/dev/ublkb*", "/dev/ublkc*", "/sys/class/block/ublkb*", "/sys/class/ublk-char/ublkc*"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, matches...)
	}
	slices.Sort(paths)
	return paths
}

// Compare inventories, node identities and metadata content/modes. Directory
// timestamps may change when the bridge creates and removes its own records.
func rootUblkFingerprint(t *testing.T) []string {
	t.Helper()
	paths := rootUblkKernelPaths(t)
	for _, root := range []string{"/run/ublksrvd", "/run/flaminio/ublk"} {
		err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) && path == root {
				return nil
			}
			if err == nil {
				paths = append(paths, path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var result []string
	for _, path := range paths {
		st, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		sys := st.Sys().(*syscall.Stat_t)
		var content []byte
		if st.Mode().IsRegular() {
			content, err = os.ReadFile(path)
		} else if st.Mode()&os.ModeSymlink != 0 {
			var link string
			link, err = os.Readlink(path)
			content = []byte(link)
		}
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, fmt.Sprintf("%s mode=%v uid=%d gid=%d rdev=%d content=%x", path, st.Mode(), sys.Uid, sys.Gid, sys.Rdev, sha256.Sum256(content)))
	}
	slices.Sort(result)
	return result
}

// Opt in only under a private outer namespace with an empty ublk inventory.
// The parent keeps the bridge outside the child's nested mount namespace: even
// a child panic/timeout destroys all bind references before bridge teardown.
func TestHostMounterRootUblkMountEvidence(t *testing.T) {
	if os.Getenv("FLAMINIO_CSI_UBLK_MOUNT_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_UBLK_MOUNT_TEST=1 with the explicit memory-target bridge on an authorized scratch host")
	}
	namespace := rootUblkMountNamespace(t)
	if os.Getenv("FLAMINIO_CSI_UBLK_MOUNT_CHILD") == "1" {
		if namespace == os.Getenv("FLAMINIO_CSI_UBLK_PARENT_NS") || os.Getenv("FLAMINIO_CSI_UBLK_PARENT_NS") == "" {
			t.Fatal("mount cases require a separate child mount namespace")
		}
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
			t.Fatal(err)
		}
		var identities []DeviceIdentity
		if err := json.Unmarshal([]byte(os.Getenv("FLAMINIO_CSI_UBLK_IDENTITIES")), &identities); err != nil || len(identities) != 2 {
			t.Fatalf("parent identities: %v", err)
		}
		rootUblkMountCases(t, identities)
		return
	}
	if paths := rootUblkKernelPaths(t); len(paths) != 0 {
		t.Fatalf("refusing pre-existing ublk devices: %v", paths)
	}
	entries, err := os.ReadDir("/run/ublksrvd")
	if err != nil || len(entries) != 0 {
		t.Fatalf("refusing pre-existing libublk metadata: %v %v", entries, err)
	}
	before := rootUblkFingerprint(t)
	bridge := os.Getenv("FLAMINIO_CSI_UBLK_BRIDGE")
	if !filepath.IsAbs(bridge) {
		t.Fatal("FLAMINIO_CSI_UBLK_BRIDGE must name the exact absolute Rust test executable")
	}
	out := &rootUblkBridgeOutput{ready: make(chan string, 1)}
	cmd := exec.Command(bridge, "--exact", "devices::kernel_tests::kernel_csi_mount_bridge", "--ignored", "--nocapture", "--test-threads=1")
	cmd.Env = append(os.Environ(), "FLAMINIO_CSI_UBLK_BRIDGE_CONTROL=1")
	cmd.Stdout, cmd.Stderr = out, out
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		_ = control.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_, _ = control.Write([]byte("STOP\n"))
		_ = control.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("bridge failed: %v", err)
			}
		case <-time.After(35 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("bridge cleanup exceeded its bounded deadline")
		}
		t.Logf("memory-target bridge:\n%s", out.output())
		if after := rootUblkFingerprint(t); !slices.Equal(before, after) {
			t.Errorf("kernel/metadata fingerprint changed: before=%v after=%v", before, after)
		} else {
			t.Logf("cleanup=confirmed kernel/metadata fingerprint=%v", before)
		}
	}()
	var announced string
	select {
	case announced = <-out.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("memory-target bridge did not announce identities before its deadline")
	}
	identities, err := rootUblkBridgeIdentities(announced, cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostMounterRootUblkMountEvidence$", "-test.v", "-test.timeout=12s")
	child.Env = append(os.Environ(), "FLAMINIO_CSI_UBLK_MOUNT_CHILD=1", "FLAMINIO_CSI_UBLK_PARENT_NS="+namespace, "FLAMINIO_CSI_UBLK_IDENTITIES="+string(encoded))
	child.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS, Pdeathsig: unix.SIGKILL}
	// Run reaps the child before the deferred STOP; it never shares its mount namespace with the bridge.
	childOutput, err := child.CombinedOutput()
	t.Logf("nested private mount cases:\n%s", childOutput)
	if err != nil {
		t.Fatalf("mount child failed: %v", err)
	}
}

func rootUblkMountCases(t *testing.T, identities []DeviceIdentity) {
	t.Helper()
	var expectedPaths []string
	for i, identity := range identities {
		if identity.Device != fmt.Sprintf("/dev/ublkb%d", i) {
			t.Fatal("child refuses an identity outside its bridge's exact owned ledger")
		}
		pin, err := (HostMounter{}).pinDevice(identity.Device, &identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := pin.Close(); err != nil {
			t.Fatal(err)
		}
		expectedPaths = append(expectedPaths, identity.Device, fmt.Sprintf("/dev/ublkc%d", i), fmt.Sprintf("/sys/class/block/ublkb%d", i), fmt.Sprintf("/sys/class/ublk-char/ublkc%d", i))
		t.Logf("real owned device=%s sysfs=/sys/class/block/ublkb%d/dev rdev=%s diskseq=%d", identity.Device, i, identity.Rdev, identity.Diskseq)
	}
	slices.Sort(expectedPaths)
	if paths := rootUblkKernelPaths(t); !slices.Equal(paths, expectedPaths) {
		t.Fatalf("kernel inventory differs from the bridge ownership ledger: got=%v want=%v", paths, expectedPaths)
	}
	// The pin refuses the real device under a changed diskseq, before any effect.
	for i, identity := range identities {
		wrong := identity
		wrong.Diskseq++
		if pin, err := (HostMounter{}).pinDevice(wrong.Device, &wrong); err == nil {
			_ = pin.Close()
			t.Fatalf("device %d pinned under a wrong diskseq", i)
		}
	}
}

// The held device's logical block size must be positive (R5); the ioctls themselves are
// covered by the root tests.
func TestNewBlockStateRefusesNonPositiveBlockSize(t *testing.T) {
	got, err := newBlockState(1, 1<<30, 4096)
	if err != nil || got != (blockState{readOnly: 1, size: 1 << 30, logicalBlockSize: 4096}) {
		t.Fatalf("block state %+v %v", got, err)
	}
	for _, bs := range []int32{0, -1} {
		if _, err := newBlockState(1, 1<<30, bs); err == nil {
			t.Fatalf("logical block size %d accepted", bs)
		}
	}
}
