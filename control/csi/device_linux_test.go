package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
