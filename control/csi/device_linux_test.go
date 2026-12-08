package csi

import (
	"bytes"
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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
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

func (f *loopPathDeviceFS) stat(path string) (deviceStat, error) {
	return f.hostDeviceFS.stat(f.path(path))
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

// Record every requested volume, even when the embedded fake has no attachment.
type rootLoopDetachRecorder struct {
	Dataplane
	detachedVolumes []string
}

func (d *rootLoopDetachRecorder) Detach(ctx context.Context, volume string) error {
	d.detachedVolumes = append(d.detachedVolumes, volume)
	return d.Dataplane.Detach(ctx, volume)
}

func TestRootLoopDetachRecorderRecordsUnattachedVolumes(t *testing.T) {
	base := &identityDataplane{}
	dp := &rootLoopDetachRecorder{Dataplane: base}
	n := seededProofNode(dp, nil, "v")
	want := []string{"v", "w"}
	for _, volume := range want {
		if err := n.Dataplane.Detach(context.Background(), volume); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(dp.detachedVolumes, want) {
		t.Fatalf("detach calls=%v want=%v", dp.detachedVolumes, want)
	}
	// This fixture reproduces the old counter's blind spot for both volumes.
	if base.detaches != 0 {
		t.Fatalf("unattached fake counted %d detaches", base.detaches)
	}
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

// These are real Linux comparison tests with fake tool/mount effects. They do
// not establish ublk ID pinning, raw-block restart safety or clock admission.
func TestHostMounterRootLoopIdentityComparisons(t *testing.T) {
	loops := rootLoopDevices(t)
	const pathA, pathB = "/dev/ublkb1048574", "/dev/ublkb1048575"
	cases := []string{
		"foreign-loop-path", "reply-node-versus-sysfs", "reply-sysfs-versus-node", "reply-rdev", "diskseq", "fstat-race",
		"second-diskseq", "second-generation", "second-first-epoch", "second-boot", "second-instance", "second-rdev", "second-path",
		"second-volume-path-reused", "second-newer-same-volume", "second-none", "second-starting", "second-stopping", "foreign-filesystem-mount", "foreign-block-mount",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			first := fixtureIdentity("v")
			first.Device, first.Rdev, first.Diskseq = pathA, loops[0].rdev, loops[0].diskseq
			next := first
			sysfsRdev := first.Rdev
			fs := &loopPathDeviceFS{
				paths:     map[string]string{pathA: loops[0].alias, pathB: loops[1].alias},
				openPaths: map[string]string{pathA: loops[0].path, pathB: loops[1].path},
			}
			want, wantOpens, wantInfos := codes.Unavailable, 1, 2
			wantSeqs := 1
			switch name {
			case "foreign-loop-path":
				first.Device = loops[0].path
				want, wantOpens, wantInfos = codes.Internal, 0, 1
			case "reply-node-versus-sysfs":
				sysfsRdev = loops[1].rdev
				want, wantOpens, wantInfos = codes.Internal, 0, 1
			case "reply-sysfs-versus-node":
				first.Rdev, sysfsRdev = loops[1].rdev, loops[1].rdev
				want, wantOpens, wantInfos = codes.Internal, 0, 1
			case "reply-rdev":
				first.Rdev = loops[1].rdev
				want, wantInfos = codes.Internal, 1
				wantSeqs = 0
			case "diskseq":
				first.Diskseq++
				want, wantInfos = codes.Internal, 1
			case "fstat-race":
				fs.openPath = loops[1].path
				want, wantInfos = codes.Internal, 1
				wantSeqs = 0
			case "second-diskseq":
				next.Diskseq++
			case "second-generation":
				next.Generation++
			case "second-first-epoch":
				next.FirstEpoch++
			case "second-boot":
				next.BootUUID = "11234567-89ab-cdef-0123-456789abcdef"
			case "second-instance":
				next.Instance++
			case "second-rdev":
				next.Rdev = loops[1].rdev
			case "second-path":
				next.Device = pathB
			case "second-volume-path-reused":
				next.Volume = "w"
				next.Rdev, next.Diskseq = loops[1].rdev, loops[1].diskseq
			case "second-newer-same-volume":
				next.Generation++
				next.FirstEpoch++
			case "second-none":
				next = DeviceIdentity{}
			case "second-starting":
				next.State = "starting"
			case "second-stopping":
				next.State = "stopping"
				want = codes.FailedPrecondition
			case "foreign-filesystem-mount", "foreign-block-mount":
				want = codes.FailedPrecondition
			}
			sysfsRoot := t.TempDir()
			devDir := filepath.Join(sysfsRoot, filepath.Base(pathA))
			if err := os.Mkdir(devDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(devDir, "dev"), []byte(sysfsRdev.String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			mnt := newFakeMounter()
			mnt.HostMounter = HostMounter{devices: fs, sysfsRoot: sysfsRoot}
			stage, target := filepath.Join(t.TempDir(), "stage"), filepath.Join(t.TempDir(), "target")
			if name == "foreign-filesystem-mount" {
				mnt.mounts[stage] = pathB
			}
			if name == "foreign-block-mount" {
				mnt.mounts[target] = pathB
			}
			dp := &identityDataplane{identities: []DeviceIdentity{first, next}}
			detaches := &rootLoopDetachRecorder{Dataplane: dp}
			n := seededProofNode(detaches, mnt, "v")
			var err error
			if name == "foreign-block-mount" {
				_, err = n.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: stage, TargetPath: target, VolumeCapability: blockCap()})
			} else {
				_, err = n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: mountCap("ext4")})
			}
			wantCode(t, name, err, want)
			if fs.active != 0 || fs.opens != wantOpens || fs.closes != wantOpens || dp.infoCalls != wantInfos {
				t.Errorf("pins active=%d opens=%d closes=%d want=%d device-info=%d want=%d", fs.active, fs.opens, fs.closes, wantOpens, dp.infoCalls, wantInfos)
			}
			if wantOpens == 0 {
				wantSeqs = 0
			}
			if fs.fstats != wantOpens || fs.diskseqs != wantSeqs {
				t.Errorf("syscall reachability: fstat=%d want=%d BLKGETDISKSEQ=%d want=%d", fs.fstats, wantOpens, fs.diskseqs, wantSeqs)
			}
			if mnt.probes+mnt.formats+mnt.mountCalls+mnt.unmountCalls != 0 || len(mnt.fs) != 0 || len(detaches.detachedVolumes) != 0 {
				t.Errorf("unexpected effects: probe=%d format=%d mount/bind=%d unmount=%d detach volumes=%v", mnt.probes, mnt.formats, mnt.mountCalls, mnt.unmountCalls, detaches.detachedVolumes)
			}
			if name == "foreign-filesystem-mount" && (len(mnt.mounts) != 1 || mnt.mounts[stage] != pathB) || name == "foreign-block-mount" && (len(mnt.mounts) != 1 || mnt.mounts[target] != pathB) || !strings.HasPrefix(name, "foreign-") && len(mnt.mounts) != 0 {
				t.Errorf("mount context changed: %v", mnt.mounts)
			}
			t.Logf("code=%s zero probe/format/mount/bind/unmount/detach; pins closed=%d active=%d fstat=%d BLKGETDISKSEQ=%d device-info=%d", want, fs.closes, fs.active, fs.fstats, fs.diskseqs, dp.infoCalls)
		})
	}
}

// This counter delegates every device operation to the production host opener;
// unlike the loop comparison fixture, it has no path or sysfs substitutions.
type rootUblkDeviceFS struct {
	hostDeviceFS
	active, opens, closes, fstats, diskseqs int
}

func (f *rootUblkDeviceFS) open(path string) (openDevice, error) {
	fd, err := f.hostDeviceFS.open(path)
	if err != nil {
		return nil, err
	}
	f.active++
	f.opens++
	return &rootUblkOpenDevice{openDevice: fd, fs: f}, nil
}

type rootUblkOpenDevice struct {
	openDevice
	fs     *rootUblkDeviceFS
	closed bool
}

func (f *rootUblkOpenDevice) stat() (deviceStat, error) {
	f.fs.fstats++
	return f.openDevice.stat()
}

func (f *rootUblkOpenDevice) diskseq() (uint64, error) {
	f.fs.diskseqs++
	return f.openDevice.diskseq()
}

func (f *rootUblkOpenDevice) Close() error {
	if f.closed {
		return errors.New("double close")
	}
	f.closed = true
	f.fs.active--
	f.fs.closes++
	return f.openDevice.Close()
}

// Keep real HostMounter identity and mount-table collectors, but trap every
// lifecycle tool before it could probe, format, mount, bind or unmount anything.
type rootUblkMounter struct {
	HostMounter
	probes, formats, mounts, unmounts int
}

func (m *rootUblkMounter) FSType(context.Context, string) (string, error) {
	m.probes++
	return "", errors.New("unexpected filesystem probe")
}

func (m *rootUblkMounter) Format(context.Context, string, string) error {
	m.formats++
	return errors.New("unexpected format")
}

func (m *rootUblkMounter) Mount(context.Context, string, string, string, []string) error {
	m.mounts++
	return errors.New("unexpected mount/bind")
}

func (m *rootUblkMounter) Unmount(context.Context, string) error {
	m.unmounts++
	return errors.New("unexpected unmount")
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
	for _, name := range []string{"wrong-diskseq", "second-generation", "second-foreign-volume", "second-newer-same-volume", "second-stopping", "foreign-filesystem-mount", "foreign-block-mount", "own-block-mount-control"} {
		t.Run(name, func(t *testing.T) {
			first, next := identities[0], identities[0]
			want, wantInfos := codes.Unavailable, 2
			stage, target := filepath.Join(t.TempDir(), "stage"), filepath.Join(t.TempDir(), "target")
			if err := os.Mkdir(stage, 0o700); err != nil {
				t.Fatal(err)
			}
			mounted := ""
			switch name {
			case "wrong-diskseq":
				first.Diskseq++
				want, wantInfos = codes.Internal, 1
			case "second-generation":
				next.Generation++
			case "second-foreign-volume":
				next.Volume, next.Generation = "w", next.Generation+1
			case "second-newer-same-volume":
				next.Generation++
				next.FirstEpoch++
			case "second-stopping":
				next.State, want = "stopping", codes.FailedPrecondition
			case "foreign-filesystem-mount":
				if err := unix.Mount("flaminio-csi-foreign", stage, "tmpfs", unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, "size=64k,mode=0700"); err != nil {
					t.Fatal(err)
				}
				mounted, want = stage, codes.FailedPrecondition
			case "foreign-block-mount", "own-block-mount-control":
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				source := identities[1].Device
				want = codes.FailedPrecondition
				if name == "own-block-mount-control" {
					source, want = identities[0].Device, codes.OK
				}
				if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
					t.Fatal(err)
				}
				mounted = target
			}
			if mounted != "" {
				t.Cleanup(func() {
					if err := unix.Unmount(mounted, 0); err != nil {
						t.Errorf("unmount own test fixture: %v", err)
					}
				})
				if found, err := (HostMounter{}).IsMountPoint(mounted); err != nil || !found {
					t.Fatalf("real mount fixture missing: mounted=%v err=%v", found, err)
				}
			}
			sentinel := filepath.Join(stage, "foreign-sentinel")
			if name == "foreign-filesystem-mount" {
				if err := os.WriteFile(sentinel, []byte("foreign mount remains\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil {
				t.Fatal(err)
			}
			fs := &rootUblkDeviceFS{}
			mnt := &rootUblkMounter{HostMounter: HostMounter{devices: fs}}
			dp := &identityDataplane{identities: []DeviceIdentity{first, next}}
			detaches := &rootLoopDetachRecorder{Dataplane: dp}
			n := seededProofNode(detaches, mnt, "v")
			if strings.Contains(name, "block-mount") {
				_, err = n.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: stage, TargetPath: target, VolumeCapability: blockCap()})
			} else {
				_, err = n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: mountCap("ext4")})
			}
			wantCode(t, name, err, want)
			if fs.active != 0 || fs.opens != 1 || fs.closes != 1 || fs.fstats != 1 || fs.diskseqs != 1 || dp.infoCalls != wantInfos || dp.attachCalls != 1 {
				t.Errorf("pins active=%d opens=%d closes=%d fstat=%d BLKGETDISKSEQ=%d device-info=%d want=%d attach=%d", fs.active, fs.opens, fs.closes, fs.fstats, fs.diskseqs, dp.infoCalls, wantInfos, dp.attachCalls)
			}
			if mnt.probes+mnt.formats+mnt.mounts+mnt.unmounts != 0 || len(detaches.detachedVolumes) != 0 {
				t.Errorf("unexpected effects probe=%d format=%d mount/bind=%d unmount=%d detach=%v", mnt.probes, mnt.formats, mnt.mounts, mnt.unmounts, detaches.detachedVolumes)
			}
			after, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("real mount table changed: err=%v", err)
			}
			if name == "foreign-filesystem-mount" {
				if data, err := os.ReadFile(sentinel); err != nil || string(data) != "foreign mount remains\n" {
					t.Errorf("foreign filesystem changed: %q %v", data, err)
				}
			}
			if mounted != "" {
				rdev, found, err := (HostMounter{}).mountDevice(mounted)
				if err != nil || !found {
					t.Errorf("existing real mount lost: %v", err)
				}
				if mounted == target {
					block, err := (HostMounter{}).blockDevice(target)
					wantBlock := identities[1].Rdev
					if want == codes.OK {
						wantBlock = identities[0].Rdev
					}
					if err != nil || block != wantBlock {
						t.Errorf("existing raw-block bind changed: got=%s want=%s err=%v", block, wantBlock, err)
					}
					t.Logf("real preserved raw bind target=%s mountinfo_device=%s stat_rdev=%s", target, rdev, block)
				} else {
					if rdev == identities[0].Rdev {
						t.Error("foreign tmpfs fixture unexpectedly matches the owned device")
					}
					t.Logf("real preserved tmpfs target=%s mountinfo_device=%s", stage, rdev)
				}
			}
			t.Logf("code=%s zero probe/format/mount/bind/unmount/detach; pins closed=%d active=%d fstat=%d BLKGETDISKSEQ=%d device-info=%d real_mountinfo_unchanged=true", want, fs.closes, fs.active, fs.fstats, fs.diskseqs, dp.infoCalls)
		})
	}
}
