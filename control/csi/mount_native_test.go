package csi

import (
	"context"
	"errors"
	"fmt"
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
		{resizeArgs(), []string{"--", "/proc/self/fd/3"}, 1},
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

// 79-U5c-R1-2: each tool gets exactly this environment; mount alone also pins
// libmount's classic mount(2) path, whose /proc/self/fd/4 target this unit verified.
func TestToolEnvironmentIsExactPerTool(t *testing.T) {
	base := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	for tool, want := range map[string][]string{
		toolBlkid:    base,
		toolMkfsExt4: base,
		toolResize:   base,
		toolMount:    append(slices.Clone(base), "LIBMOUNT_FORCE_MOUNT2=always"),
	} {
		if got := toolEnv(tool); !slices.Equal(got, want) {
			t.Fatalf("%s env %q, want %q", tool, got, want)
		}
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
		// Readonly raw block (issue 79, R13): its bind is read-only like any other.
		{name: "block-readonly", c: ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{}}, readonly: true, block: true,
			attr: mountAttr{set: attrRdonly | attrRelatime, clr: attrAtime | attrNosymfollow | attrNosuid | attrNodev | attrNoexec | attrNodiratime}, vfs: []string{"relatime", "ro"}},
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
				if err == nil {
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

// 79-U5c-1, independent boundaries: only exactly `TYPE=ext4` without PTTYPE is
// ext4; every other exit-0 signature is foreign; only exit 2 with no output at
// all is a blank candidate; only exit 8 is ambiguous; any other exit or output
// shape is undetermined and never carries a class or a candidate.
func TestClassifyBlkidBoundaryOutcomes(t *testing.T) {
	const (
		foreign = iota
		ext4
		candidate
		ambiguous
		undetermined
	)
	cases := []struct {
		name string
		r    toolResult
		want int
	}{
		{"ext4dev", toolResult{stdout: []byte("TYPE=ext4dev\n")}, foreign},
		{"ext4-prefix", toolResult{stdout: []byte("TYPE=ext\n")}, foreign},
		{"uppercase-type", toolResult{stdout: []byte("TYPE=EXT4\n")}, foreign},
		{"trailing-space", toolResult{stdout: []byte("TYPE=ext4 \n")}, foreign},
		{"carriage-return", toolResult{stdout: []byte("TYPE=ext4\r\n")}, foreign},
		{"empty-type", toolResult{stdout: []byte("TYPE=\n")}, foreign},
		{"ext4-empty-pttype", toolResult{stdout: []byte("TYPE=ext4\nPTTYPE=\n")}, foreign},
		{"pttype-before-ext4", toolResult{stdout: []byte("PTTYPE=gpt\nTYPE=ext4\n")}, foreign},
		{"devname-only", toolResult{stdout: []byte("DEVNAME=/proc/self/fd/3\n")}, foreign},
		{"swap", toolResult{stdout: []byte("TYPE=swap\nUSAGE=other\n")}, foreign},
		{"lvm", toolResult{stdout: []byte("TYPE=LVM2_member\nUSAGE=raid\n")}, foreign},
		{"value-with-equals", toolResult{stdout: []byte("LABEL=a=b\nTYPE=ext4\n")}, ext4},
		{"ext4-minimal", toolResult{stdout: []byte("TYPE=ext4\n")}, ext4},
		{"exit2-empty", toolResult{exit: 2}, candidate},
		{"exit2-newline", toolResult{exit: 2, stdout: []byte("\n")}, undetermined},
		{"exit2-stderr-newline", toolResult{exit: 2, stderr: []byte("\n")}, undetermined},
		{"exit8-no-output", toolResult{exit: 8}, ambiguous},
		{"exit8-with-output", toolResult{exit: 8, stdout: []byte("TYPE=ext4\n")}, ambiguous},
		{"exit0-key-hyphen", toolResult{stdout: []byte("PART-ENTRY=1\n")}, undetermined},
		{"exit0-empty-key", toolResult{stdout: []byte("=ext4\n")}, undetermined},
		{"exit0-only-newline", toolResult{stdout: []byte("\n")}, undetermined},
		{"exit0-stderr-only", toolResult{stderr: []byte("x")}, undetermined},
		{"exit0-duplicate-pttype", toolResult{stdout: []byte("PTTYPE=dos\nPTTYPE=dos\n")}, undetermined},
		{"exit0-nul", toolResult{stdout: []byte("TYPE=ext4\x00\n")}, foreign},
	}
	for _, exit := range []int{-1, 1, 3, 4, 5, 6, 7, 9, 16, 32, 126, 127, 128, 255} {
		cases = append(cases, struct {
			name string
			r    toolResult
			want int
		}{fmt.Sprintf("exit-%d", exit), toolResult{exit: exit}, undetermined},
			struct {
				name string
				r    toolResult
				want int
			}{fmt.Sprintf("exit-%d-ext4-output", exit), toolResult{exit: exit, stdout: []byte("TYPE=ext4\n")}, undetermined})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			class, cand, err := classifyBlkid(c.r)
			if err != nil && (class != probeUnknown || cand || !errors.Is(err, errProbeUndetermined)) {
				t.Fatalf("an error carries an outcome: %v %v %v", class, cand, err)
			}
			if cand && class != probeUnknown {
				t.Fatalf("a blank candidate carries class %v", class)
			}
			var got int
			switch {
			case err != nil:
				got = undetermined
			case cand:
				got = candidate
			case class == probeExt4:
				got = ext4
			case class == probeForeign:
				got = foreign
			case class == probeAmbiguous:
				got = ambiguous
			default:
				t.Fatalf("classifier produced %v without an error", class)
			}
			if got != c.want {
				t.Fatalf("got %d (%v %v %v), want %d", got, class, cand, err, c.want)
			}
		})
	}
}

// 79-U5c-1: exactly the first and last MiB decide; bytes at the inner edge of each
// window count, bytes just outside both do not; tiny devices are read in full.
func TestZeroWindowsExactWindowEdgesAndTinyDevices(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		name  string
		size  int64
		at    int64 // -1: all zero
		blank bool
	}{
		{"head-last-byte", 64 * mib, mib - 1, false},
		{"after-head", 64 * mib, mib, true},
		{"before-tail", 64 * mib, 63*mib - 1, true},
		{"tail-first-byte", 64 * mib, 63 * mib, false},
		{"two-mib-tail-first", 2 * mib, mib, false},
		{"two-mib-plus-one-gap", 2*mib + 1, mib, true},
		{"two-mib-plus-one-tail", 2*mib + 1, mib + 1, false},
		{"one-byte-zero", 1, -1, true},
		{"one-byte-set", 1, 0, false},
		{"odd-tiny-last", 4095, 4094, false},
		{"just-over-mib-last", mib + 1, mib, false},
		{"unaligned-chunk-tail", 3*mib + 7, 3*mib + 6, false},
		{"unaligned-chunk-zero", 3*mib + 7, -1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := map[int64]byte{}
			if c.at >= 0 {
				set[c.at] = 0xff
			}
			d := &sparseDevice{size: c.size, set: set, fail: -1}
			blank, err := zeroWindows(d, uint64(c.size))
			if err != nil || blank != c.blank {
				t.Fatalf("got %v %v, want %v", blank, err, c.blank)
			}
			for _, r := range d.reads {
				if r[0] < 0 || r[1] > c.size || r[0] >= r[1] {
					t.Fatalf("read [%d,%d) outside the %d-byte device", r[0], r[1], c.size)
				}
			}
		})
	}
	// A device whose reported size exceeds what reads back is undetermined, in
	// either window, never blank.
	for _, size := range []int64{4096, 3 << 20} {
		d := &sparseDevice{size: size - 1, fail: -1}
		if blank, err := zeroWindows(d, uint64(size)); blank || !errors.Is(err, errProbeUndetermined) {
			t.Fatalf("size %d over a shorter device: %v %v", size, blank, err)
		}
	}
	// Short read only in the tail window.
	tailShort := &tailShortDevice{sparseDevice{size: 8 << 20, fail: -1}, 7 << 20}
	if blank, err := zeroWindows(tailShort, 8<<20); blank || !errors.Is(err, errProbeUndetermined) {
		t.Fatalf("tail short read: %v %v", blank, err)
	}
}

type tailShortDevice struct {
	sparseDevice
	from int64
}

func (d *tailShortDevice) ReadAt(p []byte, off int64) (int, error) {
	n, err := d.sparseDevice.ReadAt(p, off)
	if off >= d.from && n > 0 {
		return n - 1, nil // a short count without an error must still fail
	}
	return n, err
}

// Independent oracle for 79-U5c-4 and the stage mount: every capability shape
// (filesystem and block, every access mode including unsupported ones, optional
// flags, atime choice, explicit ro/rw, readonly) must be accepted or refused as
// the CSI table says, and when accepted the publication attributes, the stage -o
// string and the expected mountinfo VFS set must each describe the request and
// agree with each other through a model of how the kernel reports them.
func TestNativeAccessMatrixAgreesWithAnIndependentKernelModel(t *testing.T) {
	const (
		rdonly, nosuid, nodev, noexec = 0x1, 0x2, 0x4, 0x8
		atimeMask, noatime, strict    = 0x70, 0x10, 0x20
		nodiratime, nosymfollow       = 0x80, 0x200000
	)
	// kernelView is how mountinfo reports a clone after mount_setattr; every
	// reported attribute is explicitly set or cleared, so the source state is moot.
	kernelView := func(a mountAttr) []string {
		v := []string{"rw"}
		if a.set&rdonly != 0 {
			v[0] = "ro"
		}
		for _, f := range []struct {
			bit  uint64
			name string
		}{{nosuid, "nosuid"}, {nodev, "nodev"}, {noexec, "noexec"}, {nodiratime, "nodiratime"}} {
			if a.set&f.bit != 0 {
				v = append(v, f.name)
			}
		}
		switch a.set & atimeMask {
		case noatime:
			v = append(v, "noatime")
		case 0:
			v = append(v, "relatime")
		}
		slices.Sort(v)
		return v
	}
	// mountView is how mountinfo reports a fresh util-linux mount with -o opts.
	mountView := func(opts string) []string {
		v, atime := []string{}, false
		for _, o := range strings.Split(opts, ",") {
			switch o {
			case "strictatime":
				atime = true
			case "noatime", "relatime":
				atime = true
				v = append(v, o)
			default:
				v = append(v, o)
			}
		}
		if !atime {
			v = append(v, "relatime")
		}
		slices.Sort(v)
		return v
	}
	checked := 0
	for _, block := range []bool{false, true} {
		toggles := []string{"noexec", "nodiratime"}
		if block {
			toggles = append(toggles, "nosuid")
		}
		for mode := uint32(0); mode <= 8; mode++ {
			for mask := 0; mask < 1<<len(toggles); mask++ {
				for _, atime := range []string{"", "noatime", "relatime", "strictatime"} {
					for _, rw := range []string{"", "ro", "rw"} {
						for _, readonly := range []bool{false, true} {
							flags := []string{}
							if !block {
								flags = append(flags, "nodev", "nosuid")
							}
							for i, f := range toggles {
								if mask&(1<<i) != 0 {
									flags = append(flags, f)
								}
							}
							for _, f := range []string{atime, rw} {
								if f != "" {
									flags = append(flags, f)
								}
							}
							slices.Sort(flags)
							c := ownerCapability{AccessType: "mount", AccessMode: mode, FSType: "ext4", Flags: flags}
							if block {
								c.AccessType, c.FSType = "block", ""
							}
							name := fmt.Sprintf("block=%v/mode=%d/%v/ro=%v", block, mode, flags, readonly)
							supported := mode == 1 || mode == 2 || mode == 6 || mode == 7
							valid := supported && (mode != 2 || readonly) && (rw != "ro" || readonly) && (rw != "rw" || !readonly)
							attr, err := publicationAttr(c, readonly, block)
							opts, optErr := stageMountOptions(c, readonly)
							switch {
							case !valid:
								if err == nil || optErr == nil {
									t.Fatalf("%s: invalid request accepted: %+v %v %q %v", name, attr, err, opts, optErr)
								}
								continue
							case err != nil:
								t.Fatalf("%s: valid request refused: %v", name, err)
							case block != (optErr != nil):
								t.Fatalf("%s: stage options %q %v", name, opts, optErr)
							}
							has := func(f string) bool { return slices.Contains(flags, f) }
							// Each reported bit is set iff requested, and cleared otherwise.
							for _, b := range []struct {
								bit uint64
								on  bool
							}{{rdonly, readonly}, {nosuid, has("nosuid")}, {nodev, !block}, {noexec, has("noexec")}, {nodiratime, has("nodiratime")}, {nosymfollow, false}} {
								if (attr.set&b.bit != 0) != b.on || (attr.clr&b.bit != 0) == b.on {
									t.Fatalf("%s: attribute %#x set=%v clr=%v, want on=%v", name, b.bit, attr.set&b.bit != 0, attr.clr&b.bit != 0, b.on)
								}
							}
							wantAtime := uint64(0)
							if has("noatime") {
								wantAtime = noatime
							} else if has("strictatime") {
								wantAtime = strict
							}
							if attr.clr&atimeMask != atimeMask || attr.set&atimeMask != wantAtime || attr.set&^uint64(rdonly|nosuid|nodev|noexec|nodiratime|atimeMask) != 0 {
								t.Fatalf("%s: atime or unexpected bits in %+v", name, attr)
							}
							// The expected set derived straight from the request.
							want := []string{"rw"}
							if readonly {
								want[0] = "ro"
							}
							if !block {
								want = append(want, "nodev")
							}
							for _, f := range []string{"nosuid", "noexec", "nodiratime", "noatime", "relatime"} {
								if has(f) {
									want = append(want, f)
								}
							}
							if !has("noatime") && !has("relatime") && !has("strictatime") {
								want = append(want, "relatime")
							}
							slices.Sort(want)
							want = slices.Compact(want)
							got := expectedVFSOptions(c, readonly, block)
							if !slices.Equal(got, want) || !slices.Equal(kernelView(attr), want) {
								t.Fatalf("%s: expected %q, attr shows %q, request means %q", name, got, kernelView(attr), want)
							}
							if !block {
								if first := strings.SplitN(opts, ",", 2)[0]; first != want[slices.IndexFunc(want, func(s string) bool { return s == "ro" || s == "rw" })] {
									t.Fatalf("%s: stage options %q do not lead with the readonly state", name, opts)
								}
								if v := mountView(opts); !slices.Equal(v, want) {
									t.Fatalf("%s: stage mount -o %q shows %q, want %q", name, opts, v, want)
								}
								if rest := strings.Split(opts, ",")[1:]; slices.Contains(rest, "ro") || slices.Contains(rest, "rw") {
									t.Fatalf("%s: stage options %q repeat the readonly state", name, opts)
								}
							}
							checked++
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("matrix accepted nothing")
	}
}

// The device's size comes from the held descriptor, and only while that is the expected
// device; a device without a size has no answer.
func TestHeldDeviceSizeReadsTheVerifiedDescriptor(t *testing.T) {
	expected := fixtureIdentity("v")
	pinOf := func(fs *fixtureDeviceFS, size uint64) *devicePin {
		return &devicePin{path: expected.Device, rdev: expected.Rdev, fd: sizedDevice{&fixtureOpenDevice{fs: fs}, size}}
	}
	if size, err := (HostMounter{}).heldDeviceSize(pinOf(newFixtureDeviceFS(), 7<<20), expected); err != nil || size != 7<<20 {
		t.Fatalf("size %d %v", size, err)
	}
	other := newFixtureDeviceFS()
	other.seq++
	for name, pin := range map[string]*devicePin{"nil": nil, "another lifetime": pinOf(other, 7<<20), "no size": pinOf(newFixtureDeviceFS(), 0)} {
		if size, err := (HostMounter{}).heldDeviceSize(pin, expected); err == nil || size != 0 {
			t.Fatalf("%s: size %d %v", name, size, err)
		}
	}
}

type sizedDevice struct {
	*fixtureOpenDevice
	size uint64
}

func (d sizedDevice) blockState() (blockState, error) {
	return blockState{size: d.size, logicalBlockSize: 4096}, nil
}
