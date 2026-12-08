package csi

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestClassifyBlkidDistinguishesEveryOutcome(t *testing.T) {
	ext4 := "DEVNAME=/proc/self/fd/3\nUUID=58ba3cc1-337f-45ef-8c63-b82cc1b9f07d\nBLOCK_SIZE=4096\nTYPE=ext4\nUSAGE=filesystem\n"
	for _, c := range []struct {
		name      string
		r         toolResult
		class     probeClass
		candidate bool
		err       bool
	}{
		{name: "ext4", r: toolResult{stdout: []byte(ext4)}, class: probeExt4},
		{name: "ext4-and-partition-table", r: toolResult{stdout: []byte(ext4 + "PTTYPE=gpt\n")}, class: probeForeign},
		{name: "ext3", r: toolResult{stdout: []byte("TYPE=ext3\n")}, class: probeForeign},
		{name: "xfs", r: toolResult{stdout: []byte("TYPE=xfs\nUSAGE=filesystem\n")}, class: probeForeign},
		{name: "partition-table", r: toolResult{stdout: []byte("PTUUID=x\nPTTYPE=dos\n")}, class: probeForeign},
		{name: "untyped-signature", r: toolResult{stdout: []byte("DEVNAME=/proc/self/fd/3\nUSAGE=raid\n")}, class: probeForeign},
		{name: "escaped-value", r: toolResult{stdout: []byte("LABEL=a\\ b\nTYPE=ext4\n")}, class: probeExt4},
		{name: "ok-with-diagnostics", r: toolResult{stdout: []byte(ext4), stderr: []byte("warning")}, err: true},
		{name: "ok-empty", r: toolResult{}, err: true},
		{name: "ok-no-newline", r: toolResult{stdout: []byte("TYPE=ext4")}, err: true},
		{name: "ok-malformed", r: toolResult{stdout: []byte("TYPE ext4\n")}, err: true},
		{name: "ok-lowercase-key", r: toolResult{stdout: []byte("type=ext4\n")}, err: true},
		{name: "ok-empty-line", r: toolResult{stdout: []byte("TYPE=ext4\n\n")}, err: true},
		{name: "ok-duplicate", r: toolResult{stdout: []byte("TYPE=ext4\nTYPE=xfs\n")}, err: true},
		{name: "nothing", r: toolResult{exit: 2}, candidate: true},
		{name: "nothing-with-open-error", r: toolResult{exit: 2, stderr: []byte("blkid: error: /proc/self/fd/3: No such file")}, err: true},
		{name: "nothing-with-output", r: toolResult{exit: 2, stdout: []byte("TYPE=ext4\n")}, err: true},
		{name: "ambivalent", r: toolResult{exit: 8, stderr: []byte("ambivalent result")}, class: probeAmbiguous},
		{name: "usage", r: toolResult{exit: 4}, err: true},
		{name: "other-exit", r: toolResult{exit: 1}, err: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			class, candidate, err := classifyBlkid(c.r)
			if c.err {
				if !errors.Is(err, errProbeUndetermined) || class != probeUnknown || candidate {
					t.Fatalf("want undetermined, got %v %v %v", class, candidate, err)
				}
				return
			}
			if err != nil || class != c.class || candidate != c.candidate {
				t.Fatalf("got %v %v %v, want %v %v", class, candidate, err, c.class, c.candidate)
			}
		})
	}
}

// sparseDevice is zero except at set bytes; it records the ranges read.
type sparseDevice struct {
	size  int64
	set   map[int64]byte
	fail  int64 // first offset whose read fails; -1 for none
	short bool
	reads [][2]int64
}

func (d *sparseDevice) ReadAt(p []byte, off int64) (int, error) {
	d.reads = append(d.reads, [2]int64{off, off + int64(len(p))})
	if d.fail >= 0 && off <= d.fail && d.fail < off+int64(len(p)) {
		return 0, errors.New("EIO")
	}
	n := len(p)
	if d.short {
		n--
	}
	if off+int64(n) > d.size {
		n = int(max(d.size-off, 0))
	}
	for i := range p[:n] {
		p[i] = d.set[off+int64(i)]
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestZeroWindowsRequireCompleteZeroHeadAndTail(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		name  string
		size  int64
		set   map[int64]byte
		fail  int64
		short bool
		blank bool
		err   bool
	}{
		{name: "small-zero", size: 4096, fail: -1, blank: true},
		{name: "large-zero", size: 64 * mib, fail: -1, blank: true},
		{name: "between-windows", size: 3 * mib, fail: -1, blank: true},
		{name: "head-byte", size: 64 * mib, set: map[int64]byte{1080: 0x53}, fail: -1},
		{name: "last-byte", size: 64 * mib, set: map[int64]byte{64*mib - 1: 1}, fail: -1},
		{name: "tail-window-start", size: 64 * mib, set: map[int64]byte{63 * mib: 1}, fail: -1},
		{name: "overlap-small", size: mib + 512, set: map[int64]byte{mib + 100: 1}, fail: -1},
		{name: "head-read-error", size: 64 * mib, fail: 0, err: true},
		{name: "tail-read-error", size: 64 * mib, fail: 64*mib - 1, err: true},
		{name: "short-read", size: 64 * mib, fail: -1, short: true, err: true},
		{name: "empty", size: 0, fail: -1, err: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &sparseDevice{size: c.size, set: c.set, fail: c.fail, short: c.short}
			blank, err := zeroWindows(d, uint64(c.size))
			if c.err {
				if !errors.Is(err, errProbeUndetermined) || blank {
					t.Fatalf("want undetermined, got %v %v", blank, err)
				}
				return
			}
			if err != nil || blank != c.blank {
				t.Fatalf("got %v %v, want %v", blank, err, c.blank)
			}
			if c.blank {
				var covered int64
				for _, r := range d.reads {
					covered += r[1] - r[0]
				}
				if want := min(c.size, 2*mib); covered != want {
					t.Fatalf("read %d bytes, want both windows %d", covered, want)
				}
			}
		})
	}
}

func TestToolArgumentsUseInheritedDescriptorsAfterDoubleDash(t *testing.T) {
	for _, c := range []struct {
		got, want []string
		operands  int
	}{
		{blkidArgs(), []string{"-p", "-o", "export", "--", "/proc/self/fd/3"}, 1},
		{mkfsArgs(), []string{"-q", "-E", "lazy_itable_init=1,lazy_journal_init=1,nodiscard", "--", "/proc/self/fd/3"}, 1},
		{mountArgs("ro,nodev,nosuid"), []string{"--no-canonicalize", "--internal-only", "--no-mtab", "-t", "ext4", "-o", "ro,nodev,nosuid", "--", "/proc/self/fd/3", "/proc/self/fd/4"}, 2},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Fatalf("args %q, want %q", c.got, c.want)
		}
		if i := slices.Index(c.got, "--"); i != len(c.got)-1-c.operands {
			t.Fatalf("operands not after --: %q", c.got)
		}
		for _, a := range c.got {
			if a == "-F" || strings.HasPrefix(a, "/dev/") {
				t.Fatalf("forced or path operand in %q", c.got)
			}
		}
	}
	if _, err := (hostToolRunner{}).run(context.Background(), "/bin/sh", []string{"-c", "true"}, nil); err == nil {
		t.Fatal("runner accepted a tool outside the fixed set")
	}
}

func fsCapability(flags ...string) ownerCapability {
	return ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: append([]string{}, flags...)}
}

func TestMountAttributesAndOptionsFollowTheNormalizedRequest(t *testing.T) {
	for _, c := range []struct {
		name     string
		c        ownerCapability
		readonly bool
		block    bool
		attr     mountAttr
		options  string // stage -o value; "" for block
		vfs      []string
		err      error
	}{
		{name: "fs-rw", c: fsCapability("nodev", "nosuid"), attr: mountAttr{set: attrNosuid | attrNodev | attrRelatime, clr: attrAtime | attrNosymfollow | attrRdonly | attrNoexec | attrNodiratime},
			options: "rw,nodev,nosuid", vfs: []string{"nodev", "nosuid", "relatime", "rw"}},
		{name: "fs-ro-noexec-noatime", c: fsCapability("noatime", "nodev", "nodiratime", "noexec", "nosuid", "ro"), readonly: true,
			attr:    mountAttr{set: attrRdonly | attrNosuid | attrNodev | attrNoexec | attrNodiratime | attrNoatime, clr: attrAtime | attrNosymfollow},
			options: "ro,noatime,nodev,nodiratime,noexec,nosuid", vfs: []string{"noatime", "nodev", "nodiratime", "noexec", "nosuid", "ro"}},
		{name: "fs-strictatime", c: fsCapability("nodev", "nosuid", "strictatime"), attr: mountAttr{set: attrNosuid | attrNodev | attrStrictatime, clr: attrAtime | attrNosymfollow | attrRdonly | attrNoexec | attrNodiratime},
			options: "rw,nodev,nosuid,strictatime", vfs: []string{"nodev", "nosuid", "rw"}},
		{name: "fs-relatime-rw", c: fsCapability("nodev", "nosuid", "relatime", "rw"), attr: mountAttr{set: attrNosuid | attrNodev | attrRelatime, clr: attrAtime | attrNosymfollow | attrRdonly | attrNoexec | attrNodiratime},
			options: "rw,nodev,nosuid,relatime", vfs: []string{"nodev", "nosuid", "relatime", "rw"}},
		{name: "block-rw", c: ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}, block: true,
			attr: mountAttr{set: attrRelatime, clr: attrAtime | attrNosymfollow | attrRdonly | attrNosuid | attrNodev | attrNoexec | attrNodiratime}, vfs: []string{"relatime", "rw"}},
		{name: "block-nosuid", c: ownerCapability{AccessType: "block", AccessMode: 7, Flags: []string{"nosuid", "rw"}}, block: true,
			attr: mountAttr{set: attrNosuid | attrRelatime, clr: attrAtime | attrNosymfollow | attrRdonly | attrNodev | attrNoexec | attrNodiratime}, vfs: []string{"nosuid", "relatime", "rw"}},
		{name: "block-readonly", c: ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{}}, readonly: true, block: true, err: errReadonlyBlockUnsupported},
		{name: "fs-as-block", c: fsCapability("nodev", "nosuid"), block: true, err: errors.New("type")},
		{name: "block-as-fs", c: ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}, err: errors.New("type")},
		{name: "fs-without-nodev", c: fsCapability("nosuid"), err: errors.New("invalid")},
		{name: "fs-unsorted", c: fsCapability("nosuid", "nodev"), err: errors.New("invalid")},
		{name: "fs-unknown-flag", c: fsCapability("nodev", "nosuid", "sync"), err: errors.New("invalid")},
		{name: "fs-ro-not-readonly", c: fsCapability("nodev", "nosuid", "ro"), err: errors.New("invalid")},
		{name: "reader-only-writable", c: ownerCapability{AccessType: "mount", AccessMode: 2, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}, err: errors.New("invalid")},
	} {
		t.Run(c.name, func(t *testing.T) {
			attr, err := publicationAttr(c.c, c.readonly, c.block)
			if c.err != nil {
				if err == nil || errors.Is(c.err, errReadonlyBlockUnsupported) && !errors.Is(err, errReadonlyBlockUnsupported) {
					t.Fatalf("want %v, got %+v %v", c.err, attr, err)
				}
				if !c.block {
					if o, err := stageMountOptions(c.c, c.readonly); err == nil {
						t.Fatalf("stage options accepted invalid request: %q", o)
					}
				}
				return
			}
			if err != nil || attr != c.attr {
				t.Fatalf("attr %+v %v, want %+v", attr, err, c.attr)
			}
			if attr.set&attr.clr&^uint64(attrAtime) != 0 {
				t.Fatalf("attribute both set and cleared: %+v", attr)
			}
			if got := expectedVFSOptions(c.c, c.readonly, c.block); !slices.Equal(got, c.vfs) {
				t.Fatalf("vfs %q, want %q", got, c.vfs)
			}
			if !c.block {
				if o, err := stageMountOptions(c.c, c.readonly); err != nil || o != c.options {
					t.Fatalf("stage options %q %v, want %q", o, err, c.options)
				}
			} else if _, err := stageMountOptions(c.c, c.readonly); err == nil {
				t.Fatal("block capability produced stage mount options")
			}
		})
	}
}

func TestCheckVFSOptionsRequiresExactSetAndEffectiveReadonly(t *testing.T) {
	want := []string{"nodev", "nosuid", "relatime", "rw"}
	e := MountEntry{Options: []string{"rw", "nosuid", "nodev", "relatime"}, SuperOptions: []string{"rw"}}
	if err := checkVFSOptions(e, want, false); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*MountEntry){
		"nosymfollow": func(e *MountEntry) { e.Options = append(e.Options, "nosymfollow") },
		"idmapped":    func(e *MountEntry) { e.Options = append(e.Options, "idmapped") },
		"missing":     func(e *MountEntry) { e.Options = e.Options[:3] },
		"noexec":      func(e *MountEntry) { e.Options = append(e.Options, "noexec") },
		"ro-super":    func(e *MountEntry) { e.SuperOptions = []string{"ro"} },
	} {
		bad := e
		bad.Options = slices.Clone(e.Options)
		mutate(&bad)
		if err := checkVFSOptions(bad, want, false); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	ro := MountEntry{Options: []string{"ro", "nosuid", "nodev", "relatime"}, SuperOptions: []string{"rw"}}
	if err := checkVFSOptions(ro, []string{"nodev", "nosuid", "relatime", "ro"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyHeldDeviceComparesTheHeldDescriptorOnly(t *testing.T) {
	expected := fixtureIdentity("v")
	pin := func(fs *fixtureDeviceFS) *devicePin {
		return &devicePin{path: expected.Device, rdev: expected.Rdev, fd: &fixtureOpenDevice{fs: fs}}
	}
	if err := verifyHeldDevice(pin(newFixtureDeviceFS()), expected); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*fixtureDeviceFS, *devicePin, *DeviceIdentity){
		"diskseq":   func(fs *fixtureDeviceFS, _ *devicePin, _ *DeviceIdentity) { fs.seq = 12 },
		"rdev":      func(fs *fixtureDeviceFS, _ *devicePin, _ *DeviceIdentity) { fs.opened.rdev = deviceNumber{240, 2} },
		"char":      func(fs *fixtureDeviceFS, _ *devicePin, _ *DeviceIdentity) { fs.opened.mode |= os.ModeCharDevice },
		"stat":      func(fs *fixtureDeviceFS, _ *devicePin, _ *DeviceIdentity) { fs.statErr = errors.New("EIO") },
		"seq-err":   func(fs *fixtureDeviceFS, _ *devicePin, _ *DeviceIdentity) { fs.seqErr = errors.New("ENOTTY") },
		"pin-rdev":  func(_ *fixtureDeviceFS, p *devicePin, _ *DeviceIdentity) { p.rdev = deviceNumber{240, 2} },
		"pin-path":  func(_ *fixtureDeviceFS, p *devicePin, _ *DeviceIdentity) { p.path = "/dev/ublkb2" },
		"lifetime":  func(_ *fixtureDeviceFS, _ *devicePin, e *DeviceIdentity) { e.Generation = 0 },
		"no-pin-fd": func(_ *fixtureDeviceFS, p *devicePin, _ *DeviceIdentity) { p.fd = nil },
	} {
		fs, e := newFixtureDeviceFS(), expected
		p := pin(fs)
		mutate(fs, p, &e)
		if err := verifyHeldDevice(p, e); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if err := verifyHeldDevice(nil, expected); err == nil {
		t.Fatal("nil pin accepted")
	}
}
