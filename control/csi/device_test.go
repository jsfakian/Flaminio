package csi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

type fixtureDeviceFS struct {
	node, opened             deviceStat
	nodes                    map[string]deviceStat
	sysfs                    []byte
	seq                      uint64
	openErr, statErr, seqErr error
	active, closes, opens    int
	readPaths                []string
	trace                    *[]string
}

func newFixtureDeviceFS() *fixtureDeviceFS {
	st := deviceStat{mode: os.ModeDevice, rdev: deviceNumber{240, 1}}
	return &fixtureDeviceFS{node: st, opened: st, sysfs: []byte("240:1\n"), seq: 11}
}

func (f *fixtureDeviceFS) lstat(path string) (deviceStat, error) {
	if st, ok := f.nodes[path]; ok {
		return st, nil
	}
	return f.node, nil
}
func (f *fixtureDeviceFS) stat(path string) (deviceStat, error) { return f.lstat(path) }
func (f *fixtureDeviceFS) readFile(path string) ([]byte, error) {
	f.readPaths = append(f.readPaths, path)
	return f.sysfs, nil
}
func (f *fixtureDeviceFS) open(string) (openDevice, error) {
	if f.trace != nil {
		*f.trace = append(*f.trace, "open")
	}
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.opens++
	f.active++
	return &fixtureOpenDevice{fs: f}, nil
}

type fixtureOpenDevice struct {
	fs     *fixtureDeviceFS
	closed bool
}

func (f *fixtureOpenDevice) Close() error {
	if f.closed {
		return errors.New("double close")
	}
	f.closed = true
	if f.fs.trace != nil {
		*f.fs.trace = append(*f.fs.trace, "close")
	}
	f.fs.active--
	f.fs.closes++
	return nil
}
func (f *fixtureOpenDevice) stat() (deviceStat, error) { return f.fs.opened, f.fs.statErr }
func (f *fixtureOpenDevice) diskseq() (uint64, error)  { return f.fs.seq, f.fs.seqErr }

func fixtureIdentity(volume string) DeviceIdentity {
	return DeviceIdentity{Volume: volume, State: "running", BootUUID: "01234567-89ab-cdef-0123-456789abcdef", Instance: 7, Generation: 1, FirstEpoch: 1, Device: "/dev/ublkb1", Rdev: deviceNumber{240, 1}, Diskseq: 11}
}

func TestHostMounterPinsExpectedIdentity(t *testing.T) {
	for _, name := range []string{"match", "foreign-path", "symlink", "regular", "char", "sysfs", "fstat", "fstat-regular", "expected-rdev", "diskseq", "unsupported-diskseq"} {
		t.Run(name, func(t *testing.T) {
			fs := newFixtureDeviceFS()
			expected := fixtureIdentity("v")
			switch name {
			case "foreign-path":
				expected.Device = "/dev/loop1"
			case "symlink":
				fs.node.mode = os.ModeSymlink
			case "regular":
				fs.node.mode = 0
			case "char":
				fs.node.mode = os.ModeDevice | os.ModeCharDevice
			case "sysfs":
				fs.sysfs = []byte("240:2\n")
			case "fstat":
				fs.opened.rdev.Minor++
			case "fstat-regular":
				fs.opened.mode = 0
			case "expected-rdev":
				expected.Rdev.Minor++
			case "diskseq":
				expected.Diskseq++
			case "unsupported-diskseq":
				fs.seqErr = errors.New("not supported")
			}
			h := HostMounter{devices: fs, sysfsRoot: "/fixture/sys/class/block"}
			pin, err := h.pinDevice(expected.Device, &expected)
			if name == "match" {
				if err != nil || fs.active != 1 || pin.rdev != expected.Rdev {
					t.Fatalf("pin=%v err=%v active=%d", pin, err, fs.active)
				}
				if len(fs.readPaths) != 1 || fs.readPaths[0] != "/fixture/sys/class/block/ublkb1/dev" {
					t.Fatalf("sysfs path %v", fs.readPaths)
				}
				_ = pin.Close()
			} else if err == nil || !strings.Contains(err.Error(), "data plane answered") {
				t.Fatalf("pin=%v err=%v", pin, err)
			}
			if fs.active != 0 || fs.opens != fs.closes {
				t.Fatalf("leaked device pin: %+v", fs)
			}
		})
	}
}

func TestHostMounterBasicCheckRefusesRegularAndSymlinkFixtures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "regular")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "symlink")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{path, filepath.Join(dir, "symlink"), "/dev/ublkb01", "/dev/ublkb1048576"} {
		if err := checkUblkDevice(path); err == nil {
			t.Fatalf("admitted %s", path)
		}
	}
}

func TestHostMounterMountDeviceEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mountinfo")
	data := "11 1 240:1 / /stage\\040one rw - ext4 /dev/ublkb1 rw\n12 1 240:2 / /stage-two rw - ext4 /dev/ublkb2 rw\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	h := HostMounter{mountinfoPath: path}
	rdev, mounted, err := h.mountDevice("/stage one")
	if err != nil || !mounted || rdev != (deviceNumber{240, 1}) {
		t.Fatalf("%v %v %v", rdev, mounted, err)
	}
	_, mounted, err = h.mountDevice("/stage")
	if err != nil || mounted {
		t.Fatalf("prefix matched: %v %v", mounted, err)
	}
}

type identityDataplane struct {
	fakeDataplane
	identities             []DeviceIdentity
	infoErr                error
	attachErr              error
	infoCalls, attachCalls int
	trace                  *[]string
}

func (d *identityDataplane) DeviceInfo(context.Context, string) (DeviceIdentity, error) {
	if d.trace != nil {
		*d.trace = append(*d.trace, "device-info")
	}
	d.infoCalls++
	if d.infoErr != nil {
		return DeviceIdentity{}, d.infoErr
	}
	if len(d.identities) == 0 {
		return DeviceIdentity{}, nil
	}
	i := min(d.infoCalls-1, len(d.identities)-1)
	return d.identities[i], nil
}
func (d *identityDataplane) Attach(context.Context, string, []byte, []byte) (string, error) {
	d.attachCalls++
	return "/dev/ublkb1", d.attachErr
}

func seededProofNode(dp Dataplane, mnt Mounter, volume string) *Node {
	// This is an already issued proof, avoiding metadata in tests of later host checks.
	// Production has no alternate proof/admission input.
	return &Node{NodeID: "a", Dataplane: dp, Mounter: mnt, attachments: map[string]*targetCredentials{volume: {volume: volume, nonce: bytes.Repeat([]byte{1}, 32), token: []byte("retained"), handoff: make([]byte, 134)}}}
}

func TestNodeIdentityChangeAndForeignMountHaveNoToolEffects(t *testing.T) {
	for _, name := range []string{"diskseq", "generation", "first-epoch", "boot", "instance", "rdev", "path", "volume", "none", "starting", "stopping", "foreign-mount"} {
		t.Run(name, func(t *testing.T) {
			first, next := fixtureIdentity("v"), fixtureIdentity("v")
			mnt := newFakeMounter()
			switch name {
			case "diskseq":
				first.Diskseq++
			case "generation":
				next.Generation++
			case "first-epoch":
				next.FirstEpoch++
			case "boot":
				next.BootUUID = "11234567-89ab-cdef-0123-456789abcdef"
			case "instance":
				next.Instance++
			case "rdev":
				next.Rdev.Minor++
			case "path":
				next.Device = "/dev/ublkb2"
			case "volume":
				next.Volume = "w"
			case "none":
				next = DeviceIdentity{}
			case "starting":
				next.State = "starting"
			case "stopping":
				next.State = "stopping"
			case "foreign-mount":
				mnt.mounts["/stage"] = "/dev/ublkb2"
				mnt.devices.(*fixtureDeviceFS).nodes = map[string]deviceStat{"/dev/ublkb2": {mode: os.ModeDevice, rdev: deviceNumber{240, 2}}}
			}
			dp := &identityDataplane{identities: []DeviceIdentity{first, next}}
			n := seededProofNode(dp, mnt, "v")
			_, err := n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: "/stage", VolumeCapability: mountCap("ext4")})
			code := codes.Unavailable
			if name == "diskseq" {
				code = codes.Internal
			}
			if name == "stopping" || name == "foreign-mount" {
				code = codes.FailedPrecondition
			}
			wantCode(t, name, err, code)
			if len(mnt.fs) != 0 || mnt.probes+mnt.formats+mnt.mountCalls+mnt.unmountCalls != 0 || name != "foreign-mount" && len(mnt.mounts) != 0 || name == "foreign-mount" && mnt.mounts["/stage"] != "/dev/ublkb2" {
				t.Fatalf("tool effects: %+v", mnt)
			}
			if mnt.devices.(*fixtureDeviceFS).active != 0 {
				t.Fatal("device fd leaked")
			}
		})
	}
}

func TestNodeKeepsPinThroughFilesystemAndBlockEffects(t *testing.T) {
	for _, raw := range []bool{false, true} {
		mnt := newFakeMounter()
		fs := mnt.devices.(*fixtureDeviceFS)
		var trace []string
		fs.trace = &trace
		mnt.toolCheck = func() {
			trace = append(trace, "tool")
			if fs.active != 1 {
				t.Fatalf("tool without held fd: active=%d", fs.active)
			}
		}
		dp := &identityDataplane{identities: []DeviceIdentity{fixtureIdentity("v")}, trace: &trace}
		n := seededProofNode(dp, mnt, "v")
		dir := t.TempDir()
		stage, target := filepath.Join(dir, "stage"), filepath.Join(dir, "target")
		vc := mountCap("ext4")
		if raw {
			vc = blockCap()
		}
		_, err := n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: vc})
		wantCode(t, "stage", err, codes.OK)
		for i := 0; i < 2; i++ {
			_, err = n.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: stage, TargetPath: target, VolumeCapability: vc})
			wantCode(t, "publish", err, codes.OK)
		}
		if fs.active != 0 || fs.opens != fs.closes {
			t.Fatal("device fd leaked")
		}
		// Each effect uses two independent authoritative replies around the open, and
		// every tool/check runs before Close. A later path never supplies expected identity.
		var infos int
		var opened bool
		for _, event := range trace {
			switch event {
			case "device-info":
				infos++
			case "open":
				if infos != 1 || opened {
					t.Fatalf("open order: %v", trace)
				}
				opened = true
			case "tool":
				if infos != 2 || !opened {
					t.Fatalf("tool before repeated identity: %v", trace)
				}
			case "close":
				if infos != 2 || !opened {
					t.Fatalf("close order: %v", trace)
				}
				infos, opened = 0, false
			}
		}
		if infos != 0 || opened {
			t.Fatalf("incomplete pin sequence: %v", trace)
		}
		// A foreign target is preserved on an idempotent retry, including raw block.
		mnt.mounts[target] = "/dev/ublkb2"
		fs.nodes = map[string]deviceStat{"/dev/ublkb2": {mode: os.ModeDevice, rdev: deviceNumber{240, 2}}}
		_, err = n.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: stage, TargetPath: target, VolumeCapability: vc})
		wantCode(t, "foreign target", err, codes.FailedPrecondition)
		if mnt.mounts[target] != "/dev/ublkb2" || mnt.unmountCalls != 0 {
			t.Fatal("foreign target was changed")
		}
	}
}

func TestNodeRetainsProofForPrefixedAmbiguousReplies(t *testing.T) {
	for _, reply := range []string{"v: no answer within 50 s", "v: the node dropped the attach without an answer (see its log)", "v is starting here"} {
		mnt := newFakeMounter()
		dp := &identityDataplane{identities: []DeviceIdentity{fixtureIdentity("v")}, attachErr: controlError(reply)}
		n := seededProofNode(dp, mnt, "v")
		proof := n.attachments["v"]
		if _, err := n.device(context.Background(), "v"); err == nil {
			t.Fatal("ambiguous attach succeeded")
		}
		if n.attachments["v"] != proof || mnt.probes+mnt.formats+mnt.mountCalls != 0 {
			t.Fatal("lost proof or authorized effects")
		}
	}
}

type wrongMountMounter struct{ *fakeMounter }

func (m wrongMountMounter) Mount(ctx context.Context, source, target, fsType string, options []string) error {
	if err := m.fakeMounter.Mount(ctx, source, target, fsType, options); err != nil {
		return err
	}
	m.mounts[target] = "/dev/ublkb2"
	return nil
}

func TestNodeNewMountWrongDeviceIsInternal(t *testing.T) {
	mnt := newFakeMounter()
	fs := mnt.devices.(*fixtureDeviceFS)
	fs.nodes = map[string]deviceStat{"/dev/ublkb2": {mode: os.ModeDevice, rdev: deviceNumber{240, 2}}}
	mnt.toolCheck = func() {
		if fs.active != 1 {
			t.Fatal("fd closed before post-mount verification")
		}
	}
	dp := &identityDataplane{identities: []DeviceIdentity{fixtureIdentity("v")}}
	n := seededProofNode(dp, wrongMountMounter{mnt}, "v")
	_, err := n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: filepath.Join(t.TempDir(), "stage"), VolumeCapability: mountCap("ext4")})
	wantCode(t, "new mount differs", err, codes.Internal)
	if fs.active != 0 || fs.opens != fs.closes || mnt.unmountCalls != 0 {
		t.Fatal("fd leak or unexpected unmount")
	}
}

func FuzzDeviceTextScalars(f *testing.F) {
	for _, seed := range []string{"/dev/ublkb0", "/dev/ublkb1048575", "/dev/ublkb1048576", "/dev/ublkb01", "259:42", "4294967296:1", "1:2:3", "-1:0"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if validUblkPath(text) && !ublkPath.MatchString(text) {
			t.Fatal("invalid path admitted")
		}
		if number, err := parseDeviceNumber(text); err == nil {
			again, err := parseDeviceNumber(number.String())
			if err != nil || number != again {
				t.Fatal("device number round-trip changed value")
			}
		}
	})
}
