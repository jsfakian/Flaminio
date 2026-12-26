package csi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMountAttrConstantsMatchLinux(t *testing.T) {
	for _, c := range [][2]uint64{
		{attrRdonly, unix.MOUNT_ATTR_RDONLY}, {attrNosuid, unix.MOUNT_ATTR_NOSUID}, {attrNodev, unix.MOUNT_ATTR_NODEV},
		{attrNoexec, unix.MOUNT_ATTR_NOEXEC}, {attrAtime, unix.MOUNT_ATTR__ATIME}, {attrRelatime, unix.MOUNT_ATTR_RELATIME},
		{attrNoatime, unix.MOUNT_ATTR_NOATIME}, {attrStrictatime, unix.MOUNT_ATTR_STRICTATIME},
		{attrNodiratime, unix.MOUNT_ATTR_NODIRATIME}, {attrNosymfollow, unix.MOUNT_ATTR_NOSYMFOLLOW},
	} {
		if c[0] != c[1] {
			t.Fatalf("attribute %#x differs from Linux %#x", c[0], c[1])
		}
	}
}

// heldFileDevice is a fixture block identity whose held object is an owned
// regular file, so tool runs inherit a real descriptor.
type heldFileDevice struct {
	*fixtureOpenDevice
	file *os.File
}

func (d heldFileDevice) duplicateFile() (*os.File, error) { return duplicateFile(d.file) }
func (d heldFileDevice) Close() error {
	return errors.Join(d.fixtureOpenDevice.Close(), d.file.Close())
}

func heldFixture(t *testing.T, content []byte, size int64) (*devicePin, *fixtureDeviceFS, string, DeviceIdentity) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "held-device")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFixtureDeviceFS()
	expected := fixtureIdentity("v")
	pin := &devicePin{path: expected.Device, rdev: expected.Rdev, fd: heldFileDevice{&fixtureOpenDevice{fs: fs}, f}}
	t.Cleanup(func() { _ = pin.Close() })
	return pin, fs, path, expected
}

type toolCall struct {
	tool  string
	args  []string
	files []*os.File
}

// fakeTools records each run; step returns the result for the n-th call.
type fakeTools struct {
	t     *testing.T
	calls []toolCall
	trace *[]string
	step  func(n int, c toolCall) (toolResult, error)
}

func (f *fakeTools) run(_ context.Context, tool string, args []string, files []*os.File) (toolResult, error) {
	c := toolCall{tool, slices.Clone(args), files}
	f.calls = append(f.calls, c)
	if f.trace != nil {
		*f.trace = append(*f.trace, "tool:"+filepath.Base(tool))
	}
	for _, file := range files {
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			f.t.Errorf("inherited descriptor is not a CLOEXEC duplicate: %d %v", flags, err)
		}
	}
	return f.step(len(f.calls)-1, c)
}

func sameInode(t *testing.T, f *os.File, path string) bool {
	t.Helper()
	var a, b unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &a); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(path, &b); err != nil {
		t.Fatal(err)
	}
	return a.Dev == b.Dev && a.Ino == b.Ino
}

func fileSize(f *os.File) (uint64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return uint64(st.Size()), nil
}

var blkidExt4 = toolResult{stdout: []byte("DEVNAME=/proc/self/fd/3\nTYPE=ext4\nUSAGE=filesystem\n")}

func TestProbeHeldDeviceClassifiesInheritedDescriptor(t *testing.T) {
	for _, c := range []struct {
		name    string
		content []byte
		result  toolResult
		runErr  error
		sizeErr error
		mutate  func(*fixtureDeviceFS)
		class   probeClass
		err     error
	}{
		{name: "blank", result: toolResult{exit: 2}, class: probeBlank},
		{name: "unrecognized", content: []byte{0, 0, 7}, result: toolResult{exit: 2}, class: probeUnrecognized},
		{name: "ext4", content: []byte{1}, result: blkidExt4, class: probeExt4},
		{name: "foreign", result: toolResult{stdout: []byte("TYPE=xfs\n")}, class: probeForeign},
		{name: "ambiguous", result: toolResult{exit: 8}, class: probeAmbiguous},
		{name: "tool-error", runErr: errors.New("signal: killed"), err: errProbeUndetermined},
		{name: "open-error-exit-2", result: toolResult{exit: 2, stderr: []byte("error")}, err: errProbeUndetermined},
		{name: "size-error", result: toolResult{exit: 2}, sizeErr: errors.New("ENOTTY"), err: errProbeUndetermined},
		{name: "lifetime-changed", result: blkidExt4, mutate: func(fs *fixtureDeviceFS) { fs.seq++ }, err: errProbeUndetermined},
	} {
		t.Run(c.name, func(t *testing.T) {
			pin, fs, path, expected := heldFixture(t, c.content, 4<<20)
			tools := &fakeTools{t: t, step: func(_ int, call toolCall) (toolResult, error) {
				if len(call.files) != 1 || !sameInode(t, call.files[0], path) || call.files[0].Fd() == pin.fd.(heldFileDevice).file.Fd() {
					t.Error("blkid did not inherit a duplicate of the held object")
				}
				if c.mutate != nil {
					c.mutate(fs)
				}
				return c.result, c.runErr
			}}
			sized := 0
			h := HostMounter{native: &nativeOps{tools: tools, deviceSize: func(f *os.File) (uint64, error) {
				sized++
				if c.sizeErr != nil {
					return 0, c.sizeErr
				}
				return fileSize(f)
			}}}
			class, err := h.probeHeldDevice(context.Background(), fixturePathSession("/k"), pin, expected)
			if c.err != nil {
				if !errors.Is(err, c.err) || class != probeUnknown {
					t.Fatalf("got %v %v, want %v", class, err, c.err)
				}
			} else if err != nil || class != c.class {
				t.Fatalf("got %v %v, want %v", class, err, c.class)
			}
			if len(tools.calls) != 1 || tools.calls[0].tool != toolBlkid || !slices.Equal(tools.calls[0].args, blkidArgs()) {
				t.Fatalf("calls %+v", tools.calls)
			}
			if wantSized := c.result.exit == 2 && len(c.result.stderr) == 0 && c.runErr == nil; (sized == 1) != wantSized {
				t.Fatalf("zero-window check ran %d times", sized)
			}
		})
	}
	pin, _, _, expected := heldFixture(t, nil, 4<<20)
	tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 2}, nil }}
	for _, s := range []*qualifiedSession{nil, {}, {bootstrap: &pathBootstrap{rootPath: "/k"}}} {
		if _, err := (HostMounter{native: &nativeOps{tools: tools}}).probeHeldDevice(context.Background(), s, pin, expected); !errors.Is(err, errUnqualifiedPaths) {
			t.Fatalf("unqualified probe: %v", err)
		}
	}
	other := expected
	other.Diskseq++
	if _, err := (HostMounter{native: &nativeOps{tools: tools}}).probeHeldDevice(context.Background(), fixturePathSession("/k"), pin, other); !errors.Is(err, errProbeUndetermined) || errors.Is(err, errUnqualifiedPaths) || len(tools.calls) != 0 {
		t.Fatalf("probe ran on a different lifetime: %v %d", err, len(tools.calls))
	}
	// A held descriptor that cannot be duplicated is undetermined too (79-U5c-1).
	noDup := &devicePin{path: expected.Device, rdev: expected.Rdev, fd: pin.fd.(heldFileDevice).fixtureOpenDevice}
	if _, err := (HostMounter{native: &nativeOps{tools: tools}}).probeHeldDevice(context.Background(), fixturePathSession("/k"), noDup, expected); !errors.Is(err, errProbeUndetermined) || len(tools.calls) != 0 {
		t.Fatalf("probe without a duplicable held descriptor: %v %d", err, len(tools.calls))
	}
}

func TestFormatHeldExt4OnlyAfterFreshBlankProbeAndProvesDurableExt4(t *testing.T) {
	blank, ext4 := toolResult{exit: 2}, blkidExt4
	for _, c := range []struct {
		name    string
		steps   []toolResult
		errs    []error
		syncErr error
		trace   []string
		err     error
	}{
		{name: "success", steps: []toolResult{blank, {}, ext4}, trace: []string{"tool:blkid", "tool:mkfs.ext4", "sync", "tool:blkid"}},
		{name: "not-blank", steps: []toolResult{ext4}, trace: []string{"tool:blkid"}, err: errFormatRefused},
		{name: "ambiguous", steps: []toolResult{{exit: 8}}, trace: []string{"tool:blkid"}, err: errFormatRefused},
		{name: "probe-error", steps: []toolResult{{exit: 4}}, trace: []string{"tool:blkid"}, err: errFormatRefused},
		{name: "mkfs-exit", steps: []toolResult{blank, {exit: 1}}, trace: []string{"tool:blkid", "tool:mkfs.ext4"}, err: errFormatUnverified},
		{name: "mkfs-killed", steps: []toolResult{blank, {}}, errs: []error{nil, errors.New("signal: killed")}, trace: []string{"tool:blkid", "tool:mkfs.ext4"}, err: errFormatUnverified},
		{name: "sync", steps: []toolResult{blank, {}}, syncErr: errors.New("EIO"), trace: []string{"tool:blkid", "tool:mkfs.ext4", "sync"}, err: errFormatUnverified},
		{name: "still-blank", steps: []toolResult{blank, {}, blank}, trace: []string{"tool:blkid", "tool:mkfs.ext4", "sync", "tool:blkid"}, err: errFormatUnverified},
		{name: "foreign-after", steps: []toolResult{blank, {}, {stdout: []byte("TYPE=xfs\n")}}, trace: []string{"tool:blkid", "tool:mkfs.ext4", "sync", "tool:blkid"}, err: errFormatUnverified},
	} {
		t.Run(c.name, func(t *testing.T) {
			pin, _, path, expected := heldFixture(t, nil, 4<<20)
			var trace []string
			tools := &fakeTools{t: t, trace: &trace, step: func(n int, call toolCall) (toolResult, error) {
				if call.tool == toolMkfsExt4 && (!slices.Equal(call.args, mkfsArgs()) || len(call.files) != 1 || !sameInode(t, call.files[0], path)) {
					t.Errorf("mkfs call %+v", call)
				}
				var err error
				if n < len(c.errs) {
					err = c.errs[n]
				}
				return c.steps[n], err
			}}
			h := HostMounter{native: &nativeOps{tools: tools, deviceSize: fileSize, sync: func(f *os.File) error {
				trace = append(trace, "sync")
				if !sameInode(t, f, path) {
					t.Error("fsync of another object")
				}
				return c.syncErr
			}}}
			err := h.formatHeldExt4(context.Background(), fixturePathSession("/k"), pin, expected)
			if c.err == nil && err != nil || c.err != nil && !errors.Is(err, c.err) {
				t.Fatalf("got %v, want %v", err, c.err)
			}
			if !slices.Equal(trace, c.trace) {
				t.Fatalf("trace %q, want %q", trace, c.trace)
			}
		})
	}
	pin, _, _, expected := heldFixture(t, nil, 4<<20)
	tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 2}, nil }}
	if err := (HostMounter{native: &nativeOps{tools: tools}}).formatHeldExt4(context.Background(), &qualifiedSession{}, pin, expected); !errors.Is(err, errUnqualifiedPaths) || len(tools.calls) != 0 {
		t.Fatalf("unqualified format: %v %d", err, len(tools.calls))
	}
}

// The workstation's util-linux/e2fsprogs at the image's fixed paths, on an owned
// regular file inherited as fd 3: operand shape only, not shipped-image or block
// conformance (U7b).
func TestHostToolsUseInheritedDescriptorOperands(t *testing.T) {
	for _, tool := range []string{toolBlkid, toolMkfsExt4} {
		if _, err := os.Stat(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	pin, _, path, expected := heldFixture(t, nil, 16<<20)
	h := HostMounter{native: &nativeOps{deviceSize: fileSize}}
	s := fixturePathSession("/k")
	if class, err := h.probeHeldDevice(context.Background(), s, pin, expected); err != nil || class != probeBlank {
		t.Fatalf("zero file: %v %v", class, err)
	}
	if err := h.formatHeldExt4(context.Background(), s, pin, expected); err != nil {
		t.Fatal(err)
	}
	if class, err := h.probeHeldDevice(context.Background(), s, pin, expected); err != nil || class != probeExt4 {
		t.Fatalf("after format: %v %v", class, err)
	}
	if err := h.formatHeldExt4(context.Background(), s, pin, expected); !errors.Is(err, errFormatRefused) {
		t.Fatalf("second format: %v", err)
	}
	// The diagnostic path is replaced: tools still reach only the held object.
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if class, err := h.probeHeldDevice(context.Background(), s, pin, expected); err != nil || class != probeExt4 {
		t.Fatalf("probe followed the path: %v %v", class, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (hostToolRunner{}).run(ctx, toolBlkid, blkidArgs(), nil); err == nil {
		t.Fatal("cancelled run reported a result")
	}
}

func TestGrowHeldExt4RunsResize2fsOnTheVerifiedDevice(t *testing.T) {
	version := []byte("resize2fs 1.47.2 (1-Jan-2025)\n")
	for _, c := range []struct {
		name   string
		result toolResult
		runErr error
		before func(*fixtureDeviceFS)
		during func(*fixtureDeviceFS)
		calls  int
		want   string // in the error; empty is success
	}{
		{name: "success", result: toolResult{stderr: version}, calls: 1},
		{name: "exit", result: toolResult{exit: 1, stdout: []byte("progress"), stderr: append(slices.Clone(version), "No space"...)}, calls: 1, want: "No space"},
		{name: "deadline", runErr: context.DeadlineExceeded, calls: 1, want: context.DeadlineExceeded.Error()},
		{name: "another device before", before: func(fs *fixtureDeviceFS) { fs.seq++ }, want: "verified lifetime"},
		{name: "another device after", during: func(fs *fixtureDeviceFS) { fs.seq++ }, calls: 1, want: "verified lifetime"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pin, fs, path, expected := heldFixture(t, nil, 4<<20)
			if c.before != nil {
				c.before(fs)
			}
			tools := &fakeTools{t: t, step: func(_ int, call toolCall) (toolResult, error) {
				if call.tool != toolResize || !slices.Equal(call.args, resizeArgs()) || len(call.files) != 1 || !sameInode(t, call.files[0], path) {
					t.Errorf("resize2fs call %+v", call)
				}
				if c.during != nil {
					c.during(fs)
				}
				return c.result, c.runErr
			}}
			err := (HostMounter{native: &nativeOps{tools: tools}}).growHeldExt4(context.Background(), fixturePathSession("/k"), pin, expected)
			if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) || c.runErr != nil && !errors.Is(err, c.runErr) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if len(tools.calls) != c.calls {
				t.Fatalf("%d tool runs, want %d", len(tools.calls), c.calls)
			}
		})
	}
	// The report keeps the end of the output, where the reason is, and no more than its bound.
	pin, _, _, expected := heldFixture(t, nil, 4<<20)
	tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) {
		return toolResult{exit: 1, stdout: bytes.Repeat([]byte("o"), 10<<10), stderr: append(bytes.Repeat([]byte("e"), 100), "reason"...)}, nil
	}}
	err := (HostMounter{native: &nativeOps{tools: tools}}).growHeldExt4(context.Background(), fixturePathSession("/k"), pin, expected)
	if err == nil || !strings.Contains(err.Error(), "ereason") || len(err.Error()) < maxResizeReport || len(err.Error()) > maxResizeReport+64 {
		t.Fatalf("report of %d bytes", len(fmt.Sprint(err)))
	}
}

// The workstation's resize2fs on an owned regular file inherited as fd 3: the operand's
// shape and that no size means the whole device. TestRootGrowsMountedExt4OnLoops grows online.
func TestHostResize2fsGrowsTheInheritedFile(t *testing.T) {
	for _, tool := range []string{toolMkfsExt4, toolResize} {
		if _, err := os.Stat(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	ctx, s := context.Background(), fixturePathSession("/k")
	pin, _, path, expected := heldFixture(t, nil, 16<<20)
	h := HostMounter{native: &nativeOps{deviceSize: fileSize}}
	if err := h.formatHeldExt4(ctx, s, pin, expected); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 32<<20); err != nil {
		t.Fatal(err)
	}
	size := func() uint64 {
		t.Helper()
		sb := make([]byte, 1024)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.ReadAt(sb, 1024); err != nil {
			t.Fatal(err)
		}
		return uint64(binary.LittleEndian.Uint32(sb[4:])) << (10 + binary.LittleEndian.Uint32(sb[24:]))
	}
	if got := size(); got != 16<<20 {
		t.Fatalf("filesystem of %d bytes before", got)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.growHeldExt4(cancelled, s, pin, expected); !errors.Is(err, context.Canceled) || size() != 16<<20 {
		t.Fatalf("cancelled growth: %v, %d bytes", err, size())
	}
	for range 2 { // the second finds nothing to grow
		if err := h.growHeldExt4(ctx, s, pin, expected); err != nil || size() != 32<<20 {
			t.Fatalf("growth: %v, %d bytes", err, size())
		}
	}
}

func TestBoundedOutputDrainsAndFlagsOverflow(t *testing.T) {
	var b boundedOutput
	chunk := make([]byte, maxToolOutput-1)
	for i := 0; i < 2; i++ {
		if n, err := b.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("write %d %v", n, err)
		}
	}
	if !b.overflow || b.buf.Len() != maxToolOutput {
		t.Fatalf("overflow=%v len=%d", b.overflow, b.buf.Len())
	}
}

// mountFixture is a synthetic qualified session over owned directories with a
// fake OS seam: stats by descriptor name, scripted tables and inspections.
type mountFixture struct {
	t                      *testing.T
	s                      *qualifiedSession
	stagePath, pubPath     string
	blockPath              string
	stats                  map[string]MountStat
	statErr                map[string]error
	table, after           MountTable
	reads                  int
	insp                   MountInspection
	inspErr                error
	trace                  []string
	tree                   *os.File
	treeStat               MountStat
	openTreeErr, attrErr   error
	moveErr, unmountErr    error
	attr                   mountAttr
	bound                  MountStat
	boundSeq               uint64
	unmountParent, unmBase string
}

const fixtureRootMount = 1

func newMountFixture(t *testing.T) *mountFixture {
	root := t.TempDir()
	b := syntheticReadOnlyBootstrap(t, root)
	b.rootMountID = fixtureRootMount
	f := &mountFixture{t: t, stats: map[string]MountStat{}, statErr: map[string]error{}}
	f.stagePath = filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("v"))), "globalmount")
	f.pubPath = filepath.Join(root, "pods/pod/volumes/kubernetes.io~csi/pv/mount")
	f.blockPath = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish/pv/pod")
	f.s = &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: root, namespace: b.namespace, mappings: map[string]volumePathMapping{
		f.stagePath: {volume: "v", kind: volumeStagePath},
		f.pubPath:   {volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath},
		f.blockPath: {volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath, block: true},
	}}}
	for _, p := range []string{f.stagePath, f.pubPath, filepath.Dir(f.blockPath)} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.blockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root1 := MountEntry{ID: fixtureRootMount, ParentID: fixtureRootMount, Device: deviceNumber{8, 1}, Root: "/", Path: "/", FSType: "ext4", Options: []string{"rw"}, SuperOptions: []string{"rw"}}
	f.table = MountTable{Namespace: b.namespace, Entries: []MountEntry{root1}}
	f.after = f.table
	tree, err := unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.tree = os.NewFile(uintptr(tree), "detached-tree")
	t.Cleanup(func() { _ = f.tree.Close() })
	return f
}

// pin opens path's parent and leaf (O_PATH) and records their fake identities.
func (f *mountFixture) pin(path string, leaf MountStat) *pinnedPath {
	f.t.Helper()
	parent, err := os.OpenFile(filepath.Dir(path), unix.O_PATH, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	l, err := os.OpenFile(path, unix.O_PATH, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	p := &pinnedPath{path: path, base: filepath.Base(path), parent: parent, leaf: l, identity: leaf}
	f.t.Cleanup(func() { _ = p.Close() })
	f.stats[parent.Name()] = MountStat{MountID: fixtureRootMount, Mode: os.ModeDir}
	f.stats[l.Name()] = leaf
	return p
}

func (f *mountFixture) mounter() HostMounter {
	return HostMounter{native: &nativeOps{
		readTable: func(*pathBootstrap) (MountTable, error) {
			f.reads++
			f.trace = append(f.trace, "table")
			if f.reads > 1 && slices.Contains(f.trace, "unmount") {
				return f.after, nil
			}
			return f.table, nil
		},
		inspect: func(_ *pathBootstrap, path string) (MountInspection, error) {
			f.trace = append(f.trace, "inspect")
			if f.tree.Fd() != ^uintptr(0) && slices.Contains(f.trace, "openTree") {
				f.t.Error("clone still open (a mount-root reference) at inspection")
			}
			return f.insp, f.inspErr
		},
		stat: func(file *os.File) (MountStat, error) {
			if file.Fd() == ^uintptr(0) {
				f.t.Errorf("stat of closed %s", file.Name())
			}
			if err := f.statErr[file.Name()]; err != nil {
				return MountStat{}, err
			}
			st, ok := f.stats[file.Name()]
			if !ok {
				f.t.Fatalf("no fixture stat for %s", file.Name())
			}
			return st, nil
		},
		openTree: func(src *os.File) (*os.File, error) {
			f.trace = append(f.trace, "openTree:"+filepath.Base(src.Name()))
			if f.openTreeErr != nil {
				return nil, f.openTreeErr
			}
			f.stats[f.tree.Name()] = f.treeStat
			return f.tree, nil
		},
		setAttr: func(_ *os.File, a mountAttr) error {
			f.trace = append(f.trace, "setAttr")
			f.attr = a
			return f.attrErr
		},
		moveMount: func(tree, target *os.File) error {
			f.trace = append(f.trace, "moveMount:"+filepath.Base(target.Name()))
			return f.moveErr
		},
		unmount: func(parent *os.File, base string) error {
			f.trace = append(f.trace, "unmount")
			f.unmountParent, f.unmBase = parent.Name(), base
			return f.unmountErr
		},
		openBound: func(parent *os.File, base string) (MountStat, uint64, error) {
			f.trace = append(f.trace, "openBound:"+base)
			return f.bound, f.boundSeq, nil
		},
	}}
}

var (
	stageRoot   = MountStat{MountID: 50, Inode: 2, Device: deviceNumber{240, 1}, Mode: os.ModeDir}
	stageEntry  = MountEntry{ID: 50, ParentID: fixtureRootMount, Device: deviceNumber{240, 1}, Root: "/", FSType: "ext4", Options: []string{"rw", "nosuid", "nodev", "relatime"}, SuperOptions: []string{"rw"}}
	pubLeaf     = MountStat{MountID: fixtureRootMount, Inode: 10, Device: deviceNumber{8, 1}, Mode: os.ModeDir}
	publication = MountEntry{ID: 60, ParentID: fixtureRootMount, Device: deviceNumber{240, 1}, Root: "/", FSType: "ext4", Options: []string{"rw", "nosuid", "nodev", "relatime"}, SuperOptions: []string{"rw"}}
)

func (f *mountFixture) filesystemPublication() (*pinnedPath, *pinnedPath, mountEvidence) {
	stageEv := mountEvidence{Entry: stageEntry, Stat: stageRoot}
	stageEv.Entry.Path = f.stagePath
	f.table.Entries = append(f.table.Entries, stageEv.Entry)
	stage := f.pin(f.stagePath, stageRoot)
	target := f.pin(f.pubPath, pubLeaf)
	f.treeStat = MountStat{MountID: 99, Inode: 2, Device: deviceNumber{240, 1}, Mode: os.ModeDir}
	e := publication
	e.Path = f.pubPath
	f.insp = MountInspection{Matches: []MountEntry{e}, Stat: &MountStat{MountID: 60, Inode: 2, Device: deviceNumber{240, 1}, Mode: os.ModeDir}}
	return stage, target, stageEv
}

func TestBindFilesystemPublicationClonesVerifiedStageThenAttaches(t *testing.T) {
	f := newMountFixture(t)
	pin, _, _, expected := heldFixture(t, nil, 4096)
	stage, target, stageEv := f.filesystemPublication()
	ev, err := f.mounter().bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, fsCapability("nodev", "nosuid"), false)
	if err != nil || ev.Entry.ID != 60 || ev.Stat.MountID != 60 {
		t.Fatalf("publication %+v %v", ev, err)
	}
	want := []string{"table", "openTree:globalmount", "setAttr", "moveMount:mount", "inspect"}
	if !slices.Equal(f.trace, want) {
		t.Fatalf("trace %q, want %q", f.trace, want)
	}
	if want, _ := publicationAttr(fsCapability("nodev", "nosuid"), false, false); f.attr != want {
		t.Fatalf("attr %+v want %+v", f.attr, want)
	}
	if f.tree.Fd() != ^uintptr(0) {
		t.Fatal("attached clone descriptor left open")
	}
}

func TestBindFilesystemPublicationRefusesBeforeAnyEffect(t *testing.T) {
	for name, mutate := range map[string]func(*mountFixture, *pinnedPath, *pinnedPath, *mountEvidence, *fixtureDeviceFS, *DeviceIdentity) bool{
		"stage-entry-replaced": func(f *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			f.table.Entries[1].ID = 51
			return true
		},
		"stage-stacked": func(f *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			e := f.table.Entries[1]
			e.ID, e.ParentID = 52, 50
			f.table.Entries = append(f.table.Entries, e)
			return true
		},
		"stage-child": func(f *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			e := f.table.Entries[1]
			e.ID, e.ParentID, e.Path = 53, 50, f.stagePath+"/x"
			f.table.Entries = append(f.table.Entries, e)
			return true
		},
		"stage-root-differs": func(f *mountFixture, stage, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			st := f.stats[stage.leaf.Name()]
			st.Inode = 3
			f.stats[stage.leaf.Name()] = st
			return true
		},
		"target-mounted": func(f *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			e := publication
			e.Path = f.pubPath
			f.table.Entries = append(f.table.Entries, e)
			return true
		},
		"target-leaf-replaced": func(f *mountFixture, _, target *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			st := f.stats[target.leaf.Name()]
			st.Inode = 11
			f.stats[target.leaf.Name()] = st
			return true
		},
		"target-is-mountpoint": func(f *mountFixture, _, target *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			st := f.stats[target.leaf.Name()]
			st.MountID = 70
			f.stats[target.leaf.Name()] = st
			target.identity.MountID = 70
			return true
		},
		"record-other-device": func(_ *mountFixture, _, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			ev.Entry.Device = deviceNumber{240, 2}
			return true
		},
		"held-lifetime-changed": func(_ *mountFixture, _, _ *pinnedPath, _ *mountEvidence, fs *fixtureDeviceFS, _ *DeviceIdentity) bool {
			fs.seq++
			return true
		},
		"other-volume": func(_ *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, e *DeviceIdentity) bool {
			e.Volume = "w"
			return true
		},
		"unqualified": func(f *mountFixture, _, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *DeviceIdentity) bool {
			f.s.profile = nil
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, fs, _, expected := heldFixture(t, nil, 4096)
			stage, target, stageEv := f.filesystemPublication()
			mutate(f, stage, target, &stageEv, fs, &expected)
			if _, err := f.mounter().bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, fsCapability("nodev", "nosuid"), false); err == nil || errors.Is(err, errUnverifiedMount) {
				t.Fatalf("got %v", err)
			}
			for _, step := range f.trace {
				if step != "table" {
					t.Fatalf("effect after refusal: %q", f.trace)
				}
			}
		})
	}
}

func TestBindFilesystemPublicationEffectFailures(t *testing.T) {
	for _, c := range []struct {
		name       string
		mutate     func(*mountFixture)
		readonly   bool
		trace      []string
		unverified bool
		ok         bool
	}{
		{name: "clone-is-source", mutate: func(f *mountFixture) { f.treeStat.MountID = 50 }, trace: []string{"table", "openTree:globalmount"}},
		{name: "clone-other-inode", mutate: func(f *mountFixture) { f.treeStat.Inode = 3 }, trace: []string{"table", "openTree:globalmount"}},
		{name: "open-tree", mutate: func(f *mountFixture) { f.openTreeErr = unix.ENOSYS }, trace: []string{"table", "openTree:globalmount"}},
		{name: "setattr", mutate: func(f *mountFixture) { f.attrErr = unix.EINVAL }, trace: []string{"table", "openTree:globalmount", "setAttr"}},
		{name: "move", mutate: func(f *mountFixture) { f.moveErr = unix.ENOENT }, trace: []string{"table", "openTree:globalmount", "setAttr", "moveMount:mount"}},
		{name: "inspect-error", mutate: func(f *mountFixture) { f.inspErr = errors.New("stacked") }, unverified: true},
		{name: "wrong-options", mutate: func(f *mountFixture) { f.insp.Matches[0].Options = []string{"rw", "nosuid", "relatime"} }, unverified: true},
		{name: "readonly-not-applied", readonly: true, unverified: true},
		{name: "readonly", readonly: true, mutate: func(f *mountFixture) { f.insp.Matches[0].Options = []string{"ro", "nosuid", "nodev", "relatime"} }, ok: true},
		{name: "wrong-parent", mutate: func(f *mountFixture) { f.insp.Matches[0].ParentID = 2 }, unverified: true},
		{name: "child", mutate: func(f *mountFixture) { f.insp.Children = []MountEntry{{ID: 61}} }, unverified: true},
		{name: "other-object", mutate: func(f *mountFixture) { f.insp.Stat.Inode = 12 }, unverified: true},
		{name: "other-device", mutate: func(f *mountFixture) { f.insp.Matches[0].Device = deviceNumber{240, 2} }, unverified: true},
		{name: "not-unique", mutate: func(f *mountFixture) { f.insp.Matches = append(f.insp.Matches, f.insp.Matches[0]) }, unverified: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, _, _, expected := heldFixture(t, nil, 4096)
			stage, target, stageEv := f.filesystemPublication()
			if c.mutate != nil {
				c.mutate(f)
			}
			capability := fsCapability("nodev", "nosuid")
			if c.readonly {
				capability.AccessMode = 2
			}
			_, err := f.mounter().bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, capability, c.readonly)
			switch {
			case c.ok && err != nil, !c.ok && err == nil, errors.Is(err, errUnverifiedMount) != c.unverified:
				t.Fatalf("got %v, unverified=%v ok=%v", err, c.unverified, c.ok)
			}
			if c.trace != nil && !slices.Equal(f.trace, c.trace) {
				t.Fatalf("trace %q, want %q", f.trace, c.trace)
			}
			if f.tree.Fd() != ^uintptr(0) && c.name != "open-tree" {
				t.Fatal("clone descriptor left open")
			}
		})
	}
}

func (f *mountFixture) blockPublication(pin *devicePin) *pinnedPath {
	node := MountStat{MountID: 20, Inode: 5, Device: deviceNumber{0, 6}, Rdev: deviceNumber{240, 1}, Mode: os.ModeDevice}
	f.stats[pin.fd.(heldFileDevice).file.Name()] = node
	f.treeStat = node
	f.treeStat.MountID = 98
	target := f.pin(f.blockPath, MountStat{MountID: fixtureRootMount, Inode: 11, Device: deviceNumber{8, 1}})
	bound := node
	bound.MountID = 61
	f.insp = MountInspection{Matches: []MountEntry{{ID: 61, ParentID: fixtureRootMount, Device: deviceNumber{0, 6}, Root: "/ublkb1", Path: f.blockPath, FSType: "devtmpfs", Options: []string{"rw", "relatime"}, SuperOptions: []string{"rw"}}}, Stat: &bound}
	f.bound, f.boundSeq = bound, 11
	return target
}

func TestBindBlockPublicationClonesHeldNodeAndChecksDiskseq(t *testing.T) {
	block := ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
	for _, c := range []struct {
		name       string
		mutate     func(*mountFixture, *pinnedPath)
		readonly   bool
		trace      []string
		err        error
		unverified bool
	}{
		{name: "success", trace: []string{"table", "openTree:held-device", "setAttr", "moveMount:pod", "inspect", "openBound:pod"}},
		{name: "readonly", readonly: true, err: errReadonlyBlockNeedsDevice},
		{name: "directory-leaf", mutate: func(f *mountFixture, p *pinnedPath) { p.identity.Mode = os.ModeDir }, err: errors.New("leaf")},
		{name: "held-not-block", mutate: func(f *mountFixture, _ *pinnedPath) {
			for k, v := range f.stats {
				if v.MountID == 20 {
					v.Mode = 0
					f.stats[k] = v
				}
			}
		}, err: errors.New("node")},
		{name: "bound-diskseq", mutate: func(f *mountFixture, _ *pinnedPath) { f.boundSeq = 12 }, unverified: true},
		{name: "bound-other-node", mutate: func(f *mountFixture, _ *pinnedPath) {
			f.insp.Stat.Rdev = deviceNumber{240, 2}
			f.bound.Rdev = deviceNumber{240, 2}
		}, unverified: true},
		{name: "nodev-left", mutate: func(f *mountFixture, _ *pinnedPath) {
			f.insp.Matches[0].Options = append(f.insp.Matches[0].Options, "nodev")
		}, unverified: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, _, _, expected := heldFixture(t, nil, 4096)
			target := f.blockPublication(pin)
			if c.mutate != nil {
				c.mutate(f, target)
			}
			capability := block
			if c.readonly {
				capability.AccessMode = 2
			}
			ev, err := f.mounter().bindBlockPublication(f.s, target, pin, expected, nil, DeviceIdentity{}, capability, c.readonly)
			switch {
			case c.err == nil && !c.unverified:
				if err != nil || ev.Diskseq != 11 || ev.Stat.Rdev != expected.Rdev {
					t.Fatalf("%+v %v", ev, err)
				}
				if want, _ := publicationAttr(block, false, true); f.attr != want || f.attr.clr&attrNodev == 0 {
					t.Fatalf("attr %+v", f.attr)
				}
			case c.unverified:
				if !errors.Is(err, errUnverifiedMount) {
					t.Fatalf("got %v", err)
				}
			default:
				if err == nil || errors.Is(c.err, errReadonlyBlockNeedsDevice) && !errors.Is(err, c.err) || slices.ContainsFunc(f.trace, func(s string) bool { return s != "table" }) {
					t.Fatalf("got %v trace %q", err, f.trace)
				}
			}
			if c.trace != nil && !slices.Equal(f.trace, c.trace) {
				t.Fatalf("trace %q, want %q", f.trace, c.trace)
			}
		})
	}
}

// readonlyHeldFixture is a readonly block publication's own held read-only device:
// another number and disk sequence (240:2, 21) than heldFixture's volume device.
func readonlyHeldFixture(t *testing.T) (*devicePin, *fixtureDeviceFS, DeviceIdentity) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "readonly-device")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFixtureDeviceFS()
	fs.opened.rdev, fs.seq = deviceNumber{240, 2}, 21
	fs.node = fs.opened
	id := fixtureIdentity("v")
	id.Device, id.Rdev, id.Diskseq = "/dev/ublkb2", deviceNumber{240, 2}, 21
	pin := &devicePin{path: id.Device, rdev: id.Rdev, fd: heldFileDevice{&fixtureOpenDevice{fs: fs}, f}}
	t.Cleanup(func() { _ = pin.Close() })
	return pin, fs, id
}

// A readonly block publication clones its own held read-only device's descriptor, never
// the volume device's, and verifies that device's number and disk sequence at the target
// (issue 79, readonly raw block, R1, R5). Readonly without that device, a device without
// readonly, or the volume device itself is refused before any effect.
func TestBindBlockPublicationBindsReadonlyDevice(t *testing.T) {
	readonly := ownerCapability{AccessType: "block", AccessMode: 7, Flags: []string{}}
	for _, c := range []struct {
		name        string
		mutate      func(*mountFixture, *fixtureDeviceFS, *DeviceIdentity)
		noDevice    bool
		notReadonly bool
		err         error
		unverified  bool
	}{
		{name: "success"},
		{name: "readonly-without-device", noDevice: true, err: errReadonlyBlockNeedsDevice},
		{name: "device-without-readonly", notReadonly: true, err: errReadonlyBlockNeedsDevice},
		{name: "device-is-the-volume-device", mutate: func(_ *mountFixture, _ *fixtureDeviceFS, ro *DeviceIdentity) { ro.Rdev = deviceNumber{240, 1} }, err: errReadonlyBlockNeedsDevice},
		{name: "device-of-another-volume", mutate: func(_ *mountFixture, _ *fixtureDeviceFS, ro *DeviceIdentity) { ro.Volume = "w" }, err: errReadonlyBlockNeedsDevice},
		{name: "held-device-lifetime-changed", mutate: func(_ *mountFixture, fs *fixtureDeviceFS, _ *DeviceIdentity) { fs.seq = 22 }, err: errors.New("lifetime")},
		{name: "volume-device-bound", unverified: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS, _ *DeviceIdentity) {
			f.insp.Stat.Rdev, f.bound.Rdev = deviceNumber{240, 1}, deviceNumber{240, 1}
		}},
		{name: "bound-other-diskseq", unverified: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS, _ *DeviceIdentity) { f.boundSeq = 11 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, _, _, expected := heldFixture(t, nil, 4096)
			ro, roFS, roID := readonlyHeldFixture(t)
			target := f.blockPublication(pin)
			node := MountStat{MountID: 21, Inode: 6, Device: deviceNumber{0, 6}, Rdev: deviceNumber{240, 2}, Mode: os.ModeDevice}
			f.stats[ro.fd.(heldFileDevice).file.Name()] = node
			f.treeStat = node
			f.treeStat.MountID = 98
			bound := node
			bound.MountID = 61
			f.insp.Stat = &bound
			f.insp.Matches[0].Root, f.insp.Matches[0].Options = "/ublkb2", []string{"ro", "relatime"}
			f.bound, f.boundSeq = bound, 21
			if c.mutate != nil {
				c.mutate(f, roFS, &roID)
			}
			roPin, isReadonly := ro, !c.notReadonly
			if c.noDevice {
				roPin = nil
			}
			capability := readonly
			ev, err := f.mounter().bindBlockPublication(f.s, target, pin, expected, roPin, roID, capability, isReadonly)
			switch {
			case c.err == nil && !c.unverified:
				want := []string{"table", "openTree:readonly-device", "setAttr", "moveMount:pod", "inspect", "openBound:pod"}
				if err != nil || ev.Diskseq != 21 || ev.Stat.Rdev != roID.Rdev || !slices.Equal(f.trace, want) {
					t.Fatalf("%+v %v trace %q", ev, err, f.trace)
				}
				if attr, _ := publicationAttr(readonly, true, true); f.attr != attr || f.attr.set&attrRdonly == 0 {
					t.Fatalf("attr %+v", f.attr)
				}
			case c.unverified:
				if !errors.Is(err, errUnverifiedMount) {
					t.Fatalf("got %v", err)
				}
			default:
				if err == nil || errors.Is(c.err, errReadonlyBlockNeedsDevice) && !errors.Is(err, c.err) ||
					slices.ContainsFunc(f.trace, func(s string) bool { return s != "table" }) {
					t.Fatalf("got %v trace %q", err, f.trace)
				}
			}
		})
	}
}

func TestMountStageRunsToolOnInheritedDeviceAndLeaf(t *testing.T) {
	for _, c := range []struct {
		name       string
		mutate     func(*mountFixture)
		result     toolResult
		runErr     error
		mounted    bool
		calls      int
		err        bool
		unverified bool
	}{
		{name: "success", calls: 1},
		{name: "exit-no-mount", result: toolResult{exit: 32}, calls: 1, err: true},
		{name: "killed-no-mount", runErr: errors.New("signal: killed"), calls: 1, err: true},
		{name: "exit-with-mount", result: toolResult{exit: 32}, mounted: true, calls: 1, unverified: true},
		{name: "readonly-superblock", mutate: func(f *mountFixture) { f.insp.Matches[0].SuperOptions = []string{"ro"} }, calls: 1, unverified: true},
		{name: "other-device", mutate: func(f *mountFixture) { f.insp.Matches[0].Device = deviceNumber{240, 2} }, calls: 1, unverified: true},
		{name: "not-ext4", mutate: func(f *mountFixture) { f.insp.Matches[0].FSType = "xfs" }, calls: 1, unverified: true},
		{name: "already-mounted", mutate: func(f *mountFixture) {
			e := stageEntry
			e.Path = f.stagePath
			f.table.Entries = append(f.table.Entries, e)
		}, err: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, _, devPath, expected := heldFixture(t, nil, 4096)
			stage := f.pin(f.stagePath, MountStat{MountID: fixtureRootMount, Inode: 9, Device: deviceNumber{8, 1}, Mode: os.ModeDir})
			e := stageEntry
			e.Path = f.stagePath
			f.insp = MountInspection{Matches: []MountEntry{e}, Stat: &stageRoot}
			if c.mutate != nil {
				c.mutate(f)
			}
			tools := &fakeTools{t: t, step: func(_ int, call toolCall) (toolResult, error) {
				if call.tool != toolMount || !slices.Equal(call.args, mountArgs("rw,nodev,nosuid")) || len(call.files) != 2 ||
					!sameInode(t, call.files[0], devPath) || !sameInode(t, call.files[1], f.stagePath) || call.files[1].Fd() == stage.leaf.Fd() {
					t.Errorf("mount call %+v", call)
				}
				if c.mounted {
					f.table.Entries = append(f.table.Entries, e)
				}
				return c.result, c.runErr
			}}
			h := f.mounter()
			h.native.tools = tools
			ev, err := h.mountStage(context.Background(), f.s, stage, pin, expected, fsCapability("nodev", "nosuid"), false)
			if len(tools.calls) != c.calls {
				t.Fatalf("%d mount calls", len(tools.calls))
			}
			switch {
			case c.unverified && !errors.Is(err, errUnverifiedMount), !c.unverified && errors.Is(err, errUnverifiedMount):
				t.Fatalf("got %v", err)
			case (c.err || c.unverified) != (err != nil):
				t.Fatalf("got %v", err)
			case (err == nil || c.unverified) && (ev.Entry.ID != 50 || ev.Stat != stageRoot):
				t.Fatalf("evidence %+v with %v", ev, err) // 79-U5c-7: unverified carries what was observed
			case err != nil && !c.unverified && ev.Entry.ID != 0:
				t.Fatalf("evidence %+v without an effect", ev)
			}
		})
	}
	f := newMountFixture(t)
	pin, _, _, expected := heldFixture(t, nil, 4096)
	tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{}, nil }}
	h := f.mounter()
	h.native.tools = tools
	block := f.pin(f.blockPath, MountStat{MountID: fixtureRootMount, Inode: 11})
	for name, p := range map[string]*pinnedPath{"publication": f.pin(f.pubPath, pubLeaf), "block": block} {
		if _, err := h.mountStage(context.Background(), f.s, p, pin, expected, fsCapability("nodev", "nosuid"), false); err == nil || len(tools.calls) != 0 {
			t.Fatalf("stage mount on %s path: %v", name, err)
		}
	}
}

func (f *mountFixture) mountedPublication() (*pinnedPath, mountEvidence) {
	e := publication
	e.Path = f.pubPath
	root := MountStat{MountID: 60, Inode: 2, Device: deviceNumber{240, 1}, Mode: os.ModeDir}
	f.table.Entries = append(f.table.Entries, e)
	return f.pin(f.pubPath, root), mountEvidence{Entry: e, Stat: root}
}

func TestUnmountOwnedClosesMountRootThenUnmountsParentRelative(t *testing.T) {
	f := newMountFixture(t)
	p, want := f.mountedPublication()
	leaf := p.leaf
	h := f.mounter()
	unmount := h.native.unmount
	h.native.unmount = func(parent *os.File, base string) error {
		if leaf.Fd() != ^uintptr(0) || p.leaf != nil {
			t.Error("mount-root reference still open at umount2")
		}
		return unmount(parent, base)
	}
	if err := h.unmountOwned(f.s, p, "v", volumePublishPath, want); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.trace, []string{"table", "unmount", "table"}) || f.unmountParent != filepath.Dir(f.pubPath) || f.unmBase != "mount" {
		t.Fatalf("trace %q parent %s base %s", f.trace, f.unmountParent, f.unmBase)
	}
	if p.parent == nil {
		t.Fatal("trusted parent released")
	}
}

func TestUnmountOwnedRefusesOrRetainsState(t *testing.T) {
	for _, c := range []struct {
		name    string
		mutate  func(*mountFixture, *pinnedPath, *mountEvidence)
		effect  bool
		errWant error
	}{
		{name: "busy", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) {
			f.unmountErr = fmt.Errorf("umount2: %w", unix.EBUSY)
		}, effect: true, errWant: errMountBusy},
		{name: "einval", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) { f.unmountErr = unix.EINVAL }, effect: true},
		{name: "still-present", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) { f.after = f.table }, effect: true},
		{name: "revealed-mount", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) {
			e := publication
			e.ID, e.Path = 64, f.pubPath
			f.after.Entries = append(slices.Clone(f.after.Entries), e)
		}, effect: true},
		{name: "other-mount-id", mutate: func(f *mountFixture, _ *pinnedPath, w *mountEvidence) { w.Entry.ID, w.Stat.MountID = 62, 62 }},
		{name: "other-root", mutate: func(f *mountFixture, _ *pinnedPath, w *mountEvidence) { w.Entry.Root = "/sub" }},
		{name: "stacked", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) {
			e := publication
			e.ID, e.ParentID, e.Path = 63, 60, f.pubPath
			f.table.Entries = append(f.table.Entries, e)
		}},
		{name: "child", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) {
			e := publication
			e.ID, e.ParentID, e.Path = 63, 60, f.pubPath+"/x"
			f.table.Entries = append(f.table.Entries, e)
		}},
		{name: "absent", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) { f.table.Entries = f.table.Entries[:1] }},
		{name: "leaf-not-mounted-root", mutate: func(f *mountFixture, p *pinnedPath, _ *mountEvidence) {
			st := f.stats[p.leaf.Name()]
			st.MountID = fixtureRootMount
			f.stats[p.leaf.Name()] = st
		}},
		{name: "parent-other-mount", mutate: func(f *mountFixture, p *pinnedPath, _ *mountEvidence) {
			f.stats[p.parent.Name()] = MountStat{MountID: 7, Mode: os.ModeDir}
		}},
		{name: "entry-on-other-parent", mutate: func(f *mountFixture, _ *pinnedPath, w *mountEvidence) {
			f.table.Entries[len(f.table.Entries)-1].ParentID = 9
			w.Entry.ParentID = 9
		}},
		{name: "creating-pin", mutate: func(f *mountFixture, p *pinnedPath, _ *mountEvidence) { p.created = p.leaf }},
		{name: "incomplete-record", mutate: func(f *mountFixture, _ *pinnedPath, w *mountEvidence) { w.Stat.MountID = 0 }},
		{name: "other-volume-path", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) {
			f.s.profile.mappings[f.pubPath] = volumePathMapping{volume: "w", pv: "pv", pod: "pod", kind: volumePublishPath}
		}},
		{name: "unqualified", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence) { f.s.profile.name = "other" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			p, want := f.mountedPublication()
			c.mutate(f, p, &want)
			err := f.mounter().unmountOwned(f.s, p, "v", volumePublishPath, want)
			if err == nil || c.errWant != nil && !errors.Is(err, c.errWant) {
				t.Fatalf("got %v", err)
			}
			if got := slices.Contains(f.trace, "unmount"); got != c.effect {
				t.Fatalf("unmount called=%v trace %q", got, f.trace)
			}
			if p.created == p.leaf {
				p.created = nil
			}
		})
	}
}

func TestUnmountBeneathParentRefusesUnsafeNames(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, base := range []string{"", ".", "..", "a/b", "a\nb"} {
		if err := unmountBeneathParent(dir, base); err == nil || !strings.Contains(err.Error(), "unsafe") {
			t.Fatalf("%q: %v", base, err)
		}
	}
}

// rootWritableLoop attaches an owned writable loop over a sparse backing file in
// the owned scratch directory; cleanup detaches it only while it still maps that
// backing file.
func rootWritableLoop(t *testing.T, dir, name string, size int64) rootLoopDevice {
	t.Helper()
	backing := filepath.Join(dir, "backing-"+name)
	f, err := os.OpenFile(backing, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = f.Truncate(size)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatalf("create backing: %v %v", err, closeErr)
	}
	out, err := exec.Command("losetup", "--find", "--show", backing).CombinedOutput()
	if err != nil {
		t.Fatalf("allocate own loop: %s: %v", out, err)
	}
	loop := rootLoopDevice{path: strings.TrimSpace(string(out)), backing: backing}
	t.Cleanup(func() {
		out, err := exec.Command("losetup", "--noheadings", "--raw", "--output", "BACK-FILE", loop.path).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != loop.backing {
			t.Errorf("keeping %s: ownership check: %q, %v", loop.path, out, err)
			return
		}
		if out, err := exec.Command("losetup", "--detach", loop.path).CombinedOutput(); err != nil {
			t.Errorf("detach own %s: %s: %v", loop.path, out, err)
		}
	})
	held, err := (hostDeviceFS{}).open(loop.path)
	if err != nil {
		t.Fatal(err)
	}
	st, statErr := held.stat()
	seq, seqErr := held.diskseq()
	closeErr := held.Close()
	if statErr != nil || !st.block() || seqErr != nil || seq == 0 || closeErr != nil {
		t.Fatalf("loop facts: %+v %v %d %v %v", st, statErr, seq, seqErr, closeErr)
	}
	loop.rdev, loop.diskseq = st.rdev, seq
	t.Logf("own writable loop=%s backing=%s rdev=%s diskseq=%d", loop.path, backing, loop.rdev, loop.diskseq)
	return loop
}

func rootHeldLoop(t *testing.T, loop rootLoopDevice, volume string) (*devicePin, DeviceIdentity) {
	t.Helper()
	held, err := (hostDeviceFS{}).open(loop.path)
	if err != nil {
		t.Fatal(err)
	}
	pin := &devicePin{path: loop.path, rdev: loop.rdev, fd: held}
	t.Cleanup(func() { _ = pin.Close() })
	expected := fixtureIdentity(volume)
	expected.Device, expected.Rdev, expected.Diskseq = loop.path, loop.rdev, loop.diskseq
	return pin, expected
}

// The real Linux primitives on owned loops below an owned /run kubelet root:
// probe/mkfs/mount through inherited descriptors (the workstation's tools at the
// image's paths, not the shipped image), native clone/attribute/attach, real
// readonly/writable writes, busy and successful UMOUNT_NOFOLLOW unmount. Needs
// FLAMINIO_CSI_ROOT_LOOP_TEST=1 and FLAMINIO_CSI_PATH_ROOT_TEST=1.
func TestRootNativeMountLifecycleOnLoops(t *testing.T) {
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_ROOT_LOOP_TEST=1 and FLAMINIO_CSI_PATH_ROOT_TEST=1 on an authorized scratch host")
	}
	dir, root, state := rootPathFixture(t)
	s := rootPathSession(t, root, state)
	fsLoop, rawLoop := rootWritableLoop(t, dir, "ext4", 32<<20), rootWritableLoop(t, dir, "raw", 8<<20)
	stagePath := filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("v"))), "globalmount")
	pubPath := filepath.Join(root, "pods/pod/volumes/kubernetes.io~csi/pv/mount")
	blockPath := filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish/pv-r/pod")
	s.profile.mappings[stagePath] = volumePathMapping{volume: "v", kind: volumeStagePath}
	s.profile.mappings[pubPath] = volumePathMapping{volume: "v", pv: "pv", pod: "pod", kind: volumePublishPath}
	s.profile.mappings[blockPath] = volumePathMapping{volume: "r", pv: "pv-r", pod: "pod", kind: volumePublishPath, block: true}
	t.Cleanup(func() {
		// Registered last, so it runs before loop detach and scratch removal: a
		// failed test must not leave its own mounts. Normal unmount only.
		for _, p := range []string{pubPath, blockPath, stagePath} {
			for i := 0; i < 4 && unix.Unmount(p, unix.UMOUNT_NOFOLLOW) == nil; i++ {
				t.Logf("cleanup unmounted own %s", p)
			}
		}
	})
	ctx, h := context.Background(), HostMounter{}
	pinPath := func(path, volume string, kind volumePathKind, create bool) *pinnedPath {
		t.Helper()
		p, err := s.pinVolumePath(path, volume, kind, create)
		if err != nil {
			t.Fatalf("pin %s: %v", path, err)
		}
		return p
	}

	pin, expected := rootHeldLoop(t, fsLoop, "v")
	if class, err := h.probeHeldDevice(ctx, s, pin, expected); err != nil || class != probeBlank {
		t.Fatalf("fresh loop probe: %v %v", class, err)
	}
	if err := h.formatHeldExt4(ctx, s, pin, expected); err != nil {
		t.Fatal(err)
	}
	if class, err := h.probeHeldDevice(ctx, s, pin, expected); err != nil || class != probeExt4 {
		t.Fatalf("formatted loop probe: %v %v", class, err)
	}
	rw := fsCapability("nodev", "nosuid")
	stage := pinPath(stagePath, "v", volumeStagePath, true)
	stageEv, err := h.mountStage(ctx, s, stage, pin, expected, rw, false)
	if closeErr := stage.Close(); err != nil || closeErr != nil {
		t.Fatalf("stage: %+v %v %v", stageEv, err, closeErr)
	}
	if err := os.WriteFile(filepath.Join(stagePath, "data"), []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}

	ro := ownerCapability{AccessType: "mount", AccessMode: 2, FSType: "ext4", Flags: []string{"nodev", "nosuid", "ro"}}
	target, src := pinPath(pubPath, "v", volumePublishPath, true), pinPath(stagePath, "v", volumeStagePath, false)
	pubEv, err := h.bindFilesystemPublication(s, target, src, stageEv, pin, expected, ro, true)
	if closeErr := errors.Join(target.Close(), src.Close()); err != nil || closeErr != nil {
		t.Fatalf("publish: %+v %v %v", pubEv, err, closeErr)
	}
	if data, err := os.ReadFile(filepath.Join(pubPath, "data")); err != nil || string(data) != "staged" {
		t.Fatalf("publication does not expose the stage root: %q %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(pubPath, "new"), nil, 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("readonly publication write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stagePath, "still-writable"), nil, 0o600); err != nil {
		t.Fatalf("readonly publication changed the stage: %v", err)
	}

	busy, err := os.Open(filepath.Join(pubPath, "data"))
	if err != nil {
		t.Fatal(err)
	}
	p := pinPath(pubPath, "v", volumePublishPath, false)
	err = h.unmountOwned(s, p, "v", volumePublishPath, pubEv)
	if closeErr := errors.Join(p.Close(), busy.Close()); !errors.Is(err, errMountBusy) || closeErr != nil {
		t.Fatalf("busy unmount: %v %v", err, closeErr)
	}
	p = pinPath(pubPath, "v", volumePublishPath, false)
	if err := errors.Join(h.unmountOwned(s, p, "v", volumePublishPath, pubEv), p.Close()); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if i, err := h.Inspect(s.bootstrap, pubPath); err != nil || len(i.Matches) != 0 {
		t.Fatalf("publication still mounted: %+v %v", i.Matches, err)
	}
	p = pinPath(stagePath, "v", volumeStagePath, false)
	if err := errors.Join(h.unmountOwned(s, p, "v", volumeStagePath, stageEv), p.Close()); err != nil {
		t.Fatalf("unstage: %v", err)
	}

	rawPin, rawExpected := rootHeldLoop(t, rawLoop, "r")
	block := ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
	bt := pinPath(blockPath, "r", volumePublishPath, true)
	if _, err := h.bindBlockPublication(s, bt, rawPin, rawExpected, nil, DeviceIdentity{}, ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{}}, true); !errors.Is(err, errReadonlyBlockNeedsDevice) {
		t.Fatalf("readonly block: %v", err)
	}
	bev, err := h.bindBlockPublication(s, bt, rawPin, rawExpected, nil, DeviceIdentity{}, block, false)
	if closeErr := bt.Close(); err != nil || closeErr != nil || bev.Diskseq != rawLoop.diskseq {
		t.Fatalf("block publish: %+v %v %v", bev, err, closeErr)
	}
	w, err := os.OpenFile(blockPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.WriteAt([]byte("flaminio"), 4096)
	if err = errors.Join(err, w.Sync(), w.Close()); err != nil {
		t.Fatalf("write through block publication: %v", err)
	}
	dup, err := rawPin.duplicateFile()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8)
	_, err = dup.ReadAt(got, 4096)
	if err = errors.Join(err, dup.Close()); err != nil || string(got) != "flaminio" {
		t.Fatalf("held device did not see the write: %q %v", got, err)
	}
	p = pinPath(blockPath, "r", volumePublishPath, false)
	if err := errors.Join(h.unmountOwned(s, p, "r", volumePublishPath, bev), p.Close()); err != nil {
		t.Fatalf("block unpublish: %v", err)
	}
}

// The refusals and injected failures of the real primitives on owned loops, for
// `make csi-mount-test` in the shipped image (design "Tests" S1-S8): a cancelled
// format and a failed mount tool leave no effect, a partition table or an existing
// ext4 is never formatted, a writable publication writes through to the stage, and
// a stacked mount or a child mount refuses the normal unmount until this test
// removes its own extra mount. Needs FLAMINIO_CSI_ROOT_LOOP_TEST=1 and
// FLAMINIO_CSI_PATH_ROOT_TEST=1.
func TestRootNativeMountRefusalsAndInjectedFailuresOnLoops(t *testing.T) {
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_ROOT_LOOP_TEST=1 and FLAMINIO_CSI_PATH_ROOT_TEST=1 on an authorized scratch host")
	}
	dir, root, state := rootPathFixture(t)
	s := rootPathSession(t, root, state)
	blankLoop, foreignLoop, fsLoop := rootWritableLoop(t, dir, "blank", 32<<20), rootWritableLoop(t, dir, "foreign", 8<<20), rootWritableLoop(t, dir, "ext4", 32<<20)
	stageOf := func(volume string) string {
		return filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(volume))), "globalmount")
	}
	blankStage, stagePath := stageOf("u"), stageOf("w")
	pubPath := filepath.Join(root, "pods/pod-w/volumes/kubernetes.io~csi/pv-w/mount")
	child := filepath.Join(stagePath, "child")
	s.profile.mappings[blankStage] = volumePathMapping{volume: "u", kind: volumeStagePath}
	s.profile.mappings[stagePath] = volumePathMapping{volume: "w", kind: volumeStagePath}
	s.profile.mappings[pubPath] = volumePathMapping{volume: "w", pv: "pv-w", pod: "pod-w", kind: volumePublishPath}
	t.Cleanup(func() {
		// Registered last, so it runs before loop detach and scratch removal: a
		// failed test must not leave its own mounts. Normal unmount only.
		for _, p := range []string{child, pubPath, stagePath, blankStage} {
			for i := 0; i < 4 && unix.Unmount(p, unix.UMOUNT_NOFOLLOW) == nil; i++ {
				t.Logf("cleanup unmounted own %s", p)
			}
		}
	})
	ctx, h := context.Background(), HostMounter{}
	pinPath := func(path, volume string, kind volumePathKind, create bool) *pinnedPath {
		t.Helper()
		p, err := s.pinVolumePath(path, volume, kind, create)
		if err != nil {
			t.Fatalf("pin %s: %v", path, err)
		}
		return p
	}
	mountsAt := func(path string) []MountEntry {
		t.Helper()
		table, err := h.MountTable(s.bootstrap)
		if err != nil {
			t.Fatal(err)
		}
		return table.at(path)
	}
	rw := fsCapability("nodev", "nosuid")

	// Injected tool failures on a blank device: a cancelled format never runs mkfs,
	// and a failed mount tool (no ext4 to mount) leaves nothing mounted. The mount
	// failure must be the tool's own exit, not a refusal before it ran.
	pin, expected := rootHeldLoop(t, blankLoop, "u")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.formatHeldExt4(cancelled, s, pin, expected); !errors.Is(err, errFormatRefused) || errors.Is(err, errFormatUnverified) {
		t.Fatalf("cancelled format: %v", err)
	}
	if class, err := h.probeHeldDevice(ctx, s, pin, expected); err != nil || class != probeBlank {
		t.Fatalf("blank after a cancelled format: %v %v", class, err)
	}
	stage := pinPath(blankStage, "u", volumeStagePath, true)
	ev, err := h.mountStage(ctx, s, stage, pin, expected, rw, false)
	if closeErr := stage.Close(); err == nil || errors.Is(err, errUnverifiedMount) || !strings.Contains(err.Error(), "mount exit ") || closeErr != nil {
		t.Fatalf("mount of a blank device: %+v %v %v", ev, err, closeErr)
	}
	if m := mountsAt(blankStage); len(m) != 0 {
		t.Fatalf("failed mount tool left mounts: %+v", m)
	}

	// A partition table is not blank: the format is refused before mkfs runs.
	dev, err := os.OpenFile(foreignLoop.path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	mbr := make([]byte, 512)
	mbr[446+4] = 0x83                      // Linux partition
	copy(mbr[446+8:], []byte{0, 8, 0, 0})  // starting at sector 2048
	copy(mbr[446+12:], []byte{0, 8, 0, 0}) // for 2048 sectors
	mbr[510], mbr[511] = 0x55, 0xaa
	_, err = dev.WriteAt(mbr, 0)
	if err = errors.Join(err, dev.Sync(), dev.Close()); err != nil {
		t.Fatal(err)
	}
	fpin, fexpected := rootHeldLoop(t, foreignLoop, "f")
	if class, err := h.probeHeldDevice(ctx, s, fpin, fexpected); err == nil && (class == probeBlank || class == probeExt4) {
		t.Fatalf("partition table probed as %v", class)
	}
	if err := h.formatHeldExt4(ctx, s, fpin, fexpected); !errors.Is(err, errFormatRefused) || errors.Is(err, errFormatUnverified) {
		t.Fatalf("format over a partition table: %v", err)
	}

	// An existing ext4 is never formatted again.
	pin, expected = rootHeldLoop(t, fsLoop, "w")
	if err := h.formatHeldExt4(ctx, s, pin, expected); err != nil {
		t.Fatal(err)
	}
	if err := h.formatHeldExt4(ctx, s, pin, expected); !errors.Is(err, errFormatRefused) || errors.Is(err, errFormatUnverified) {
		t.Fatalf("second format: %v", err)
	}
	if class, err := h.probeHeldDevice(ctx, s, pin, expected); err != nil || class != probeExt4 {
		t.Fatalf("ext4 after a refused format: %v %v", class, err)
	}

	// A writable publication writes through to the stage.
	stage = pinPath(stagePath, "w", volumeStagePath, true)
	stageEv, err := h.mountStage(ctx, s, stage, pin, expected, rw, false)
	if closeErr := stage.Close(); err != nil || closeErr != nil {
		t.Fatalf("stage: %+v %v %v", stageEv, err, closeErr)
	}
	target, src := pinPath(pubPath, "w", volumePublishPath, true), pinPath(stagePath, "w", volumeStagePath, false)
	pubEv, err := h.bindFilesystemPublication(s, target, src, stageEv, pin, expected, rw, false)
	if closeErr := errors.Join(target.Close(), src.Close()); err != nil || closeErr != nil {
		t.Fatalf("writable publish: %+v %v %v", pubEv, err, closeErr)
	}
	if err := os.WriteFile(filepath.Join(pubPath, "written"), []byte("through"), 0o600); err != nil {
		t.Fatalf("writable publication write: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(stagePath, "written")); err != nil || string(data) != "through" {
		t.Fatalf("stage does not see the publication's write: %q %v", data, err)
	}

	// A mount stacked on the publication refuses its normal unmount; removing this
	// test's own top mount leaves the recorded publication, which then unmounts. The
	// path pins (mounts at the path itself are not children); the refusal is the
	// plugin's own (two mounts at the path), before umount2, never the kernel's EBUSY.
	if err := unix.Mount("flaminio-stack", pubPath, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0700"); err != nil {
		t.Fatal(err)
	}
	p := pinPath(pubPath, "w", volumePublishPath, false)
	err = h.unmountOwned(s, p, "w", volumePublishPath, pubEv)
	if closeErr := p.Close(); err == nil || errors.Is(err, errMountBusy) ||
		!strings.Contains(err.Error(), "not the unique recorded mount without children") || closeErr != nil {
		t.Fatalf("stacked unmount: %v %v", err, closeErr)
	}
	if m := mountsAt(pubPath); len(m) != 2 {
		t.Fatalf("a refused stacked unmount changed the mounts: %+v", m)
	}
	if err := unix.Unmount(pubPath, unix.UMOUNT_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	if m := mountsAt(pubPath); len(m) != 1 || m[0].ID != pubEv.Entry.ID {
		t.Fatalf("after removing the stacked mount: %+v", m)
	}
	p = pinPath(pubPath, "w", volumePublishPath, false)
	if err := errors.Join(h.unmountOwned(s, p, "w", volumePublishPath, pubEv), p.Close()); err != nil {
		t.Fatalf("unpublish: %v", err)
	}

	// A child mount below the stage refuses the unstage until it is gone. Both
	// refusals are the plugin's own, before umount2 (whose EBUSY, errMountBusy, would
	// mean the checks let a busy mount through): a pin taken before the child appeared
	// is refused by unmountOwned, and a fresh pin is refused outright.
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	p = pinPath(stagePath, "w", volumeStagePath, false)
	if err := unix.Mount("flaminio-child", child, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0700"); err != nil {
		_ = p.Close()
		t.Fatal(err)
	}
	err = h.unmountOwned(s, p, "w", volumeStagePath, stageEv)
	if closeErr := p.Close(); err == nil || errors.Is(err, errMountBusy) ||
		!strings.Contains(err.Error(), "not the unique recorded mount without children") || closeErr != nil {
		t.Fatalf("unstage with a child mount: %v %v", err, closeErr)
	}
	if p, err := s.pinVolumePath(stagePath, "w", volumeStagePath, false); err == nil || !strings.Contains(err.Error(), "volume path has a child mount") {
		if p != nil {
			_ = p.Close()
		}
		t.Fatalf("pin of a stage with a child mount: %v", err)
	}
	if m := mountsAt(stagePath); len(m) != 1 || m[0].ID != stageEv.Entry.ID || len(mountsAt(child)) != 1 {
		t.Fatalf("a refused unstage changed the mounts: %+v", m)
	}
	if err := errors.Join(unix.Unmount(child, unix.UMOUNT_NOFOLLOW), os.Remove(child)); err != nil {
		t.Fatal(err)
	}
	p = pinPath(stagePath, "w", volumeStagePath, false)
	if err := errors.Join(h.unmountOwned(s, p, "w", volumeStagePath, stageEv), p.Close()); err != nil {
		t.Fatalf("unstage: %v", err)
	}
	for _, path := range []string{pubPath, stagePath, blankStage} {
		if m := mountsAt(path); len(m) != 0 {
			t.Fatalf("%s still mounted: %+v", path, m)
		}
	}
}

// writeAt sets bytes of the held fixture through its path (the same inode).
// Two mounted ext4 stages whose devices both grew, for `make csi-mount-test`: both have
// /proc/self/fd/3 as their source in /proc/mounts, and only the one whose device resize2fs
// gets may grow (docs/issues/70, S7). Needs FLAMINIO_CSI_ROOT_LOOP_TEST=1 and
// FLAMINIO_CSI_PATH_ROOT_TEST=1.
func TestRootGrowsMountedExt4OnLoops(t *testing.T) {
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("set FLAMINIO_CSI_ROOT_LOOP_TEST=1 and FLAMINIO_CSI_PATH_ROOT_TEST=1 on an authorized scratch host")
	}
	const before, after = 32 << 20, 64 << 20
	dir, root, state := rootPathFixture(t)
	s := rootPathSession(t, root, state)
	ctx, h, rw := context.Background(), HostMounter{}, fsCapability("nodev", "nosuid")
	type stage struct {
		volume, path string
		pin          *devicePin
		expected     DeviceIdentity
		ev           mountEvidence
		data         []byte
	}
	// The other stage is mounted first, so a lookup by name alone would find it.
	other, grown := &stage{volume: "other"}, &stage{volume: "grown"}
	stages := []*stage{other, grown}
	loops := map[string]rootLoopDevice{}
	for _, st := range stages {
		st.path = filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(st.volume))), "globalmount")
		s.profile.mappings[st.path] = volumePathMapping{volume: st.volume, kind: volumeStagePath}
		loops[st.volume] = rootWritableLoop(t, dir, st.volume, before)
	}
	t.Cleanup(func() {
		// Registered last, so it runs before loop detach and scratch removal: a
		// failed test must not leave its own mounts. Normal unmount only.
		for _, st := range stages {
			for i := 0; i < 4 && unix.Unmount(st.path, unix.UMOUNT_NOFOLLOW) == nil; i++ {
				t.Logf("cleanup unmounted own %s", st.path)
			}
		}
	})
	mount := func(st *stage) {
		t.Helper()
		p, err := s.pinVolumePath(st.path, st.volume, volumeStagePath, true)
		if err != nil {
			t.Fatal(err)
		}
		st.ev, err = h.mountStage(ctx, s, p, st.pin, st.expected, rw, false)
		if err = errors.Join(err, p.Close()); err != nil {
			t.Fatalf("stage %s: %v", st.volume, err)
		}
	}
	unmount := func(st *stage) {
		t.Helper()
		p, err := s.pinVolumePath(st.path, st.volume, volumeStagePath, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(h.unmountOwned(s, p, st.volume, volumeStagePath, st.ev), p.Close()); err != nil {
			t.Fatalf("unstage %s: %v", st.volume, err)
		}
	}
	blocks := func(st *stage) uint64 {
		t.Helper()
		var fs unix.Statfs_t
		if err := unix.Statfs(st.path, &fs); err != nil {
			t.Fatal(err)
		}
		return fs.Blocks * uint64(fs.Bsize)
	}
	intact := func(st *stage) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(st.path, "data")); err != nil || !bytes.Equal(got, st.data) {
			t.Fatalf("%s: data changed: %d bytes, %v", st.volume, len(got), err)
		}
	}
	for i, st := range stages {
		loop := loops[st.volume]
		st.pin, st.expected = rootHeldLoop(t, loop, st.volume)
		if err := h.formatHeldExt4(ctx, s, st.pin, st.expected); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(loop.backing, after); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("losetup", "--set-capacity", loop.path).CombinedOutput(); err != nil {
			t.Fatalf("grow own %s: %s: %v", loop.path, out, err)
		}
		if size, err := h.heldDeviceSize(st.pin, st.expected); err != nil || size != after {
			t.Fatalf("%s: device of %d bytes, %v", st.volume, size, err)
		}
		mount(st)
		st.data = bytes.Repeat([]byte{byte(i + 1), 0xa5, byte(i), 0x5a}, 1<<20)
		if err := os.WriteFile(filepath.Join(st.path, "data"), st.data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	grownBefore, otherBefore := blocks(grown), blocks(other)
	if grownBefore > before || otherBefore > before {
		t.Fatalf("filesystems of %d and %d bytes before the growth", grownBefore, otherBefore)
	}
	for range 2 { // the second finds nothing to grow
		if err := h.growHeldExt4(ctx, s, grown.pin, grown.expected); err != nil {
			t.Fatal(err)
		}
		if got := blocks(grown); got <= before || got > after {
			t.Fatalf("grown filesystem has %d bytes, had %d", got, grownBefore)
		}
		if got := blocks(other); got != otherBefore {
			t.Fatalf("the other filesystem changed from %d to %d bytes", otherBefore, got)
		}
	}
	// More than fitted before.
	if err := os.WriteFile(filepath.Join(grown.path, "more"), make([]byte, before), 0o600); err != nil {
		t.Fatalf("the added space is not usable: %v", err)
	}
	for _, st := range stages {
		intact(st)
		// Later RPCs compare the stage's mount with its record, options included.
		insp, err := h.Inspect(s.bootstrap, st.path)
		if err != nil || len(insp.Matches) != 1 || !sameMountEntry(insp.Matches[0], st.ev.Entry) ||
			!slices.Equal(insp.Matches[0].Options, st.ev.Entry.Options) || !slices.Equal(insp.Matches[0].SuperOptions, st.ev.Entry.SuperOptions) {
			t.Fatalf("%s: mount changed: %+v, was %+v, %v", st.volume, insp.Matches, st.ev.Entry, err)
		}
		unmount(st)
		if out, err := exec.Command("e2fsck", "-f", "-n", loops[st.volume].path).CombinedOutput(); err != nil {
			t.Fatalf("e2fsck of %s: %s: %v", st.volume, out, err)
		}
		mount(st)
		intact(st)
		unmount(st)
	}
}

func writeAt(t *testing.T, path string, off int64, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt(b, off)
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}

// 79-U5c-1 through the pinned probe: a blank candidate is blank only when both
// windows of the held descriptor read back fully as zeros; size 0 or a size the
// descriptor cannot back is undetermined, never blank.
func TestProbeHeldDeviceBlankNeedsCompleteZeroWindows(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		name  string
		size  int64
		set   int64 // -1: all zero
		lie   func(uint64) uint64
		class probeClass
	}{
		{name: "zero-size", size: 4 * mib, set: -1, lie: func(uint64) uint64 { return 0 }},
		{name: "size-beyond-descriptor", size: 4 * mib, set: -1, lie: func(n uint64) uint64 { return n + mib }},
		{name: "one-byte-beyond-tiny", size: 4096, set: -1, lie: func(n uint64) uint64 { return n + 1 }},
		{name: "tiny-blank", size: 4096, set: -1, class: probeBlank},
		{name: "tiny-last-byte", size: 4096, set: 4095, class: probeUnrecognized},
		{name: "under-two-mib-overlap", size: mib + mib/2, set: mib + 10, class: probeUnrecognized},
		{name: "last-byte", size: 4 * mib, set: 4*mib - 1, class: probeUnrecognized},
		{name: "between-windows", size: 4 * mib, set: 2 * mib, class: probeBlank},
	} {
		t.Run(c.name, func(t *testing.T) {
			pin, _, path, expected := heldFixture(t, nil, c.size)
			if c.set >= 0 {
				writeAt(t, path, c.set, []byte{0x5a})
			}
			tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 2}, nil }}
			h := HostMounter{native: &nativeOps{tools: tools, deviceSize: func(f *os.File) (uint64, error) {
				n, err := fileSize(f)
				if c.lie != nil {
					n = c.lie(n)
				}
				return n, err
			}}}
			class, err := h.probeHeldDevice(context.Background(), fixturePathSession("/k"), pin, expected)
			if c.lie != nil {
				if !errors.Is(err, errProbeUndetermined) || class != probeUnknown {
					t.Fatalf("got %v %v, want undetermined", class, err)
				}
				return
			}
			if err != nil || class != c.class {
				t.Fatalf("got %v %v, want %v", class, err, c.class)
			}
		})
	}
	// Without a held-file duplicate, or with an invalid expected lifetime, no tool runs.
	expected := fixtureIdentity("v")
	tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 2}, nil }}
	h := HostMounter{native: &nativeOps{tools: tools, deviceSize: fileSize}}
	noDup := &devicePin{path: expected.Device, rdev: expected.Rdev, fd: &fixtureOpenDevice{fs: newFixtureDeviceFS()}}
	if _, err := h.probeHeldDevice(context.Background(), fixturePathSession("/k"), noDup, expected); err == nil || len(tools.calls) != 0 {
		t.Fatalf("probe without a held duplicate: %v %d", err, len(tools.calls))
	}
	pin, _, _, _ := heldFixture(t, nil, 4096)
	bad := expected
	bad.Instance = 0
	if _, err := h.probeHeldDevice(context.Background(), fixturePathSession("/k"), pin, bad); err == nil || len(tools.calls) != 0 {
		t.Fatalf("probe with an invalid lifetime: %v %d", err, len(tools.calls))
	}
}

// 79-U5c-3: every non-blank or undetermined pre-format probe is errFormatRefused
// (and never errFormatUnverified) with no mkfs and no fsync; once mkfs may have
// run, every failure is errFormatUnverified (and never errFormatRefused).
func TestFormatHeldExt4RefusedAndUnverifiedAreExclusive(t *testing.T) {
	blank := toolResult{exit: 2}
	for _, c := range []struct {
		name    string
		steps   []toolResult
		errs    []error
		content bool // nonzero byte in the head window before the run
		during  func(n int, fs *fixtureDeviceFS, path string)
		mutate  func(*DeviceIdentity)
		syncErr error
		want    error
		mkfs    int
	}{
		{name: "ext4", steps: []toolResult{blkidExt4}, want: errFormatRefused},
		{name: "foreign", steps: []toolResult{{stdout: []byte("TYPE=xfs\n")}}, want: errFormatRefused},
		{name: "partition-table", steps: []toolResult{{stdout: []byte("PTTYPE=gpt\n")}}, want: errFormatRefused},
		{name: "ambiguous", steps: []toolResult{{exit: 8}}, want: errFormatRefused},
		{name: "unrecognized", steps: []toolResult{blank}, content: true, want: errFormatRefused},
		{name: "probe-open-error", steps: []toolResult{{exit: 2, stderr: []byte("error")}}, want: errFormatRefused},
		{name: "probe-killed", steps: []toolResult{{}}, errs: []error{context.Canceled}, want: errFormatRefused},
		{name: "probe-malformed", steps: []toolResult{{stdout: []byte("TYPE")}}, want: errFormatRefused},
		{name: "lifetime-before", steps: []toolResult{blank}, mutate: func(e *DeviceIdentity) { e.Diskseq++ }, want: errFormatRefused},
		{name: "lifetime-during-probe", steps: []toolResult{blank}, during: func(n int, fs *fixtureDeviceFS, _ string) { fs.seq++ }, want: errFormatRefused},
		{name: "mkfs-exit", steps: []toolResult{blank, {exit: 1}}, want: errFormatUnverified, mkfs: 1},
		{name: "mkfs-cancelled", steps: []toolResult{blank, {}}, errs: []error{nil, context.Canceled}, want: errFormatUnverified, mkfs: 1},
		{name: "sync", steps: []toolResult{blank, {}}, syncErr: errors.New("EIO"), want: errFormatUnverified, mkfs: 1},
		{name: "reprobe-ambiguous", steps: []toolResult{blank, {}, {exit: 8}}, want: errFormatUnverified, mkfs: 1},
		{name: "reprobe-exit-4", steps: []toolResult{blank, {}, {exit: 4}}, want: errFormatUnverified, mkfs: 1},
		{name: "reprobe-killed", steps: []toolResult{blank, {}, {}}, errs: []error{nil, nil, errors.New("signal: killed")}, want: errFormatUnverified, mkfs: 1},
		{name: "reprobe-ext4-with-pttype", steps: []toolResult{blank, {}, {stdout: []byte("TYPE=ext4\nPTTYPE=dos\n")}}, want: errFormatUnverified, mkfs: 1},
		{name: "reprobe-unrecognized", steps: []toolResult{blank, {}, blank}, during: func(n int, _ *fixtureDeviceFS, path string) {
			if n == 1 {
				writeAt(t, path, 1024, []byte{0x53, 0xef})
			}
		}, want: errFormatUnverified, mkfs: 1},
		{name: "lifetime-during-mkfs", steps: []toolResult{blank, {}, blkidExt4}, during: func(n int, fs *fixtureDeviceFS, _ string) {
			if n == 1 {
				fs.seq++
			}
		}, want: errFormatUnverified, mkfs: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			pin, fs, path, expected := heldFixture(t, nil, 4<<20)
			if c.content {
				writeAt(t, path, 0, []byte{1})
			}
			if c.mutate != nil {
				c.mutate(&expected)
			}
			mkfs, syncs := 0, 0
			tools := &fakeTools{t: t, step: func(n int, call toolCall) (toolResult, error) {
				if call.tool == toolMkfsExt4 {
					mkfs++
					if slices.Contains(call.args, "-F") || !slices.Equal(call.args, mkfsArgs()) {
						t.Errorf("mkfs args %q", call.args)
					}
				}
				if c.during != nil {
					c.during(n, fs, path)
				}
				if n >= len(c.steps) {
					t.Fatalf("unexpected tool call %d: %+v", n, call)
				}
				var err error
				if n < len(c.errs) {
					err = c.errs[n]
				}
				return c.steps[n], err
			}}
			h := HostMounter{native: &nativeOps{tools: tools, deviceSize: fileSize, sync: func(*os.File) error {
				syncs++
				return c.syncErr
			}}}
			err := h.formatHeldExt4(context.Background(), fixturePathSession("/k"), pin, expected)
			other := errFormatUnverified
			if c.want == errFormatUnverified {
				other = errFormatRefused
			}
			if !errors.Is(err, c.want) || errors.Is(err, other) {
				t.Fatalf("got %v, want only %v", err, c.want)
			}
			if mkfs != c.mkfs || c.mkfs == 0 && syncs != 0 {
				t.Fatalf("mkfs ran %d times, fsync %d times", mkfs, syncs)
			}
		})
	}
}

// 79-U5c-2 on the workstation's tools at the image's fixed paths: the runner
// replaces the environment (debug variables in the plugin's environment do not
// reach libblkid), runs in /, numbers inherited descriptors 3 and 4 in order,
// bounds output, reports a nonzero exit as a result and refuses any other path
// before executing it. Not shipped-image conformance (U7b).
func TestHostToolRunnerEnvironmentCwdDescriptorsAndBounds(t *testing.T) {
	for _, tool := range []string{toolBlkid, toolMkfsExt4} {
		if _, err := os.Stat(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	if wd, err := os.Getwd(); err != nil || wd == "/" {
		t.Skipf("test cwd %q cannot distinguish the tool cwd", wd)
	}
	ctx, run := context.Background(), hostToolRunner{}
	file := func(name string, size int64) *os.File {
		path := filepath.Join(t.TempDir(), name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_CLOEXEC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		return f
	}
	zero, img := file("zero", 1<<20), file("img", 16<<20)
	if res, err := run.run(ctx, toolMkfsExt4, mkfsArgs(), []*os.File{img}); err != nil || res.exit != 0 {
		t.Fatalf("mkfs on inherited fd 3: %+v %v", res, err)
	}

	t.Setenv("LIBBLKID_DEBUG", "all")
	t.Setenv("BLKID_CONF", filepath.Join(t.TempDir(), "missing.conf"))
	res, err := run.run(ctx, toolBlkid, blkidArgs(), []*os.File{zero})
	if err != nil || res.exit != blkidNotFound || len(res.stdout) != 0 || len(res.stderr) != 0 {
		t.Fatalf("zero file with debug env in the plugin: exit %d err %v stdout %q stderr %.200q", res.exit, err, res.stdout, res.stderr)
	}

	probe := func(operand string, files ...*os.File) toolResult {
		t.Helper()
		res, err := run.run(ctx, toolBlkid, []string{"-p", "-o", "export", "--", operand}, files)
		if err != nil {
			t.Fatalf("%s: %v", operand, err)
		}
		return res
	}
	if r := probe("/proc/self/fd/4", zero, img); r.exit != 0 || !strings.Contains(string(r.stdout), "\nTYPE=ext4\n") {
		t.Fatalf("second inherited file is not fd 4: %+v", r)
	}
	if r := probe("/proc/self/fd/3", zero, img); r.exit != blkidNotFound {
		t.Fatalf("first inherited file is not fd 3: %+v", r)
	}
	// Relative to the tool's cwd: only from / does proc/self/fd/3 name the held file.
	if r := probe("proc/self/fd/3", img); r.exit != 0 || !strings.Contains(string(r.stdout), "TYPE=ext4") {
		t.Fatalf("tool cwd is not /: %+v", r)
	}

	many := []string{"-p", "-o", "export", "--"}
	for range 1000 {
		many = append(many, heldFD(0))
	}
	res, err = run.run(ctx, toolBlkid, many, []*os.File{img})
	if err == nil || !strings.Contains(err.Error(), "exceeds") || len(res.stdout) > maxToolOutput {
		t.Fatalf("unbounded output accepted: %d bytes, %v", len(res.stdout), err)
	}

	victim := file("victim", 16<<20)
	for _, tool := range []string{"mkfs.ext4", "/sbin/mkfs.ext4", "/usr/sbin/../sbin/mkfs.ext4", "/usr/sbin/mke2fs", toolMkfsExt4 + " ", "./usr/sbin/mkfs.ext4"} {
		if _, err := run.run(ctx, tool, mkfsArgs(), []*os.File{victim}); err == nil {
			t.Fatalf("runner accepted %q", tool)
		}
	}
	if r := probe("/proc/self/fd/3", victim); r.exit != blkidNotFound {
		t.Fatalf("a refused tool ran: %+v", r)
	}
}

// expiredAfterExit is how a context whose deadline passed after the tool exited on
// its own looks to the runner: Err reports the deadline, but it never fired while
// the process ran (Done is nil, so exec never interrupts it).
type expiredAfterExit struct{ context.Context }

func (expiredAfterExit) Done() <-chan struct{} { return nil }
func (expiredAfterExit) Err() error            { return context.DeadlineExceeded }

// 79-U5c-R1-1: an exit status the process reached on its own wins over a deadline
// that expired since; a mount that exited 0 must not take the failure path.
func TestHostToolRunnerReportsOwnExitAfterDeadline(t *testing.T) {
	for _, tool := range []string{toolBlkid, toolMkfsExt4} {
		if _, err := os.Stat(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	run := hostToolRunner{}
	file := func(size int64) *os.File {
		f, err := os.OpenFile(filepath.Join(t.TempDir(), "img"), os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_CLOEXEC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		return f
	}
	zero, img := file(1<<20), file(16<<20)
	if res, err := run.run(context.Background(), toolMkfsExt4, mkfsArgs(), []*os.File{img}); err != nil || res.exit != 0 {
		t.Fatalf("mkfs: %+v %v", res, err)
	}
	ctx := expiredAfterExit{context.Background()}
	if res, err := run.run(ctx, toolBlkid, blkidArgs(), []*os.File{img}); err != nil || res.exit != 0 || !strings.Contains(string(res.stdout), "TYPE=ext4") {
		t.Fatalf("exit 0 after the deadline: %+v %v", res, err)
	}
	if res, err := run.run(ctx, toolBlkid, blkidArgs(), []*os.File{zero}); err != nil || res.exit != blkidNotFound {
		t.Fatalf("exit 2 after the deadline: %+v %v", res, err)
	}
}

// Design "Access and cleanup": the only umount2 in the package's production code is
// the parent-relative UMOUNT_NOFOLLOW one; MNT_DETACH, MNT_FORCE and MNT_EXPIRE
// appear nowhere. The flags are not observable without root, so they are pinned
// statically here and behaviourally below.
func TestNativeUnmountFlagsAreNeverLazyOrForced(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				switch n.Name {
				case "MNT_DETACH", "MNT_FORCE", "MNT_EXPIRE", "SYS_UMOUNT2", "SYS_UMOUNT":
					t.Errorf("%s: %s in production code", fset.Position(n.Pos()), n.Name)
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Unmount" {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "unix" && pkg.Name != "syscall" {
					return true // the legacy Mounter interface method
				}
				calls++
				var flag *ast.SelectorExpr
				if len(n.Args) == 2 {
					flag, _ = n.Args[1].(*ast.SelectorExpr)
				}
				if flag == nil || flag.Sel.Name != "UMOUNT_NOFOLLOW" {
					t.Errorf("%s: umount2 flags are not exactly unix.UMOUNT_NOFOLLOW", fset.Position(n.Pos()))
				} else if pkg, ok := flag.X.(*ast.Ident); !ok || pkg.Name != "unix" {
					t.Errorf("%s: umount2 flag is not unix.UMOUNT_NOFOLLOW", fset.Position(n.Pos()))
				}
			}
			return true
		})
	}
	if calls != 1 {
		t.Fatalf("%d native umount2 calls, want exactly the parent-relative one", calls)
	}
	if reflect.ValueOf(HostMounter{}.ops().unmount).Pointer() != reflect.ValueOf(unmountBeneathParent).Pointer() {
		t.Fatal("default unmount is not unmountBeneathParent")
	}
}

// umount2 resolves BASE beneath the retained parent descriptor and does not follow
// a final symlink: the kernel resolves the path before its permission or
// mountpoint check, so EPERM/EINVAL means "resolved", ENOENT "not found".
func TestUnmountBeneathParentResolvesBeneathParentWithoutFollowing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "present"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing-target"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	parent, err := os.OpenFile(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if _, err := os.Lstat("present"); err == nil {
		t.Skip("test cwd has a file named present")
	}
	resolved := func(err error) bool { return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) }
	if err := unmountBeneathParent(parent, "present"); !resolved(err) {
		t.Fatalf("present beneath parent: %v", err)
	}
	if err := unmountBeneathParent(parent, "dangling"); !resolved(err) {
		t.Fatalf("final symlink followed (UMOUNT_NOFOLLOW missing?): %v", err)
	}
	if err := unmountBeneathParent(parent, "absent"); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("absent beneath parent: %v", err)
	}
}

// Defaults: every nil seam is the host implementation, and a set seam is kept.
func TestHostMounterOpsDefaultsAndOverrides(t *testing.T) {
	fn := func(f any) uintptr { return reflect.ValueOf(f).Pointer() }
	o := HostMounter{}.ops()
	for name, pair := range map[string][2]any{
		"openTree":  {o.openTree, cloneDetachedTree},
		"setAttr":   {o.setAttr, setDetachedAttr},
		"moveMount": {o.moveMount, attachDetachedTree},
		"unmount":   {o.unmount, unmountBeneathParent},
		"openBound": {o.openBound, openBoundNode},
	} {
		if fn(pair[0]) != fn(pair[1]) {
			t.Fatalf("default %s is not the host implementation", name)
		}
	}
	if _, ok := o.tools.(hostToolRunner); !ok {
		t.Fatalf("default tools %T", o.tools)
	}
	called := false
	o = HostMounter{native: &nativeOps{unmount: func(*os.File, string) error { called = true; return nil }}}.ops()
	if err := o.unmount(nil, "x"); err != nil || !called || o.moveMount == nil {
		t.Fatal("override not kept or defaults not filled")
	}
}

// mutexHeld reports whether the bootstrap mutex is held by someone (the caller).
func mutexHeld(b *pathBootstrap) bool {
	if b.mu.TryLock() {
		b.mu.Unlock()
		return false
	}
	return true
}

// 79-U5c-9: mount-namespace effects and their pre-checks run under the bootstrap
// mutex; the post-effect inspection runs without it (Inspect takes it itself);
// probe and format take no path lock.
func TestNativeEffectsHoldBootstrapMutexOnlyAcrossChecksAndEffect(t *testing.T) {
	guard := func(f *mountFixture, h HostMounter, held *int) {
		b := f.s.bootstrap
		want := func(what string, locked bool) {
			if mutexHeld(b) != locked {
				t.Errorf("%s: bootstrap mutex held=%v, want %v", what, !locked, locked)
			}
			*held++
		}
		readTable, openTree, setAttr, moveMount, unmount, inspect := h.native.readTable, h.native.openTree, h.native.setAttr, h.native.moveMount, h.native.unmount, h.native.inspect
		h.native.readTable = func(b *pathBootstrap) (MountTable, error) { want("readTable", true); return readTable(b) }
		h.native.openTree = func(src *os.File) (*os.File, error) { want("open_tree", true); return openTree(src) }
		h.native.setAttr = func(tree *os.File, a mountAttr) error { want("mount_setattr", true); return setAttr(tree, a) }
		h.native.moveMount = func(tree, target *os.File) error { want("move_mount", true); return moveMount(tree, target) }
		h.native.unmount = func(parent *os.File, base string) error { want("umount2", true); return unmount(parent, base) }
		h.native.inspect = func(b *pathBootstrap, path string) (MountInspection, error) {
			want("inspect", false)
			return inspect(b, path)
		}
	}
	t.Run("stage", func(t *testing.T) {
		f := newMountFixture(t)
		pin, _, _, expected := heldFixture(t, nil, 4096)
		stage := f.pin(f.stagePath, MountStat{MountID: fixtureRootMount, Inode: 9, Device: deviceNumber{8, 1}, Mode: os.ModeDir})
		e := stageEntry
		e.Path = f.stagePath
		root := stageRoot
		f.insp = MountInspection{Matches: []MountEntry{e}, Stat: &root}
		h, n := f.mounter(), 0
		h.native.tools = &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) {
			if !mutexHeld(f.s.bootstrap) {
				t.Error("mount tool ran without the bootstrap mutex")
			}
			return toolResult{}, nil
		}}
		guard(f, h, &n)
		if _, err := h.mountStage(context.Background(), f.s, stage, pin, expected, fsCapability("nodev", "nosuid"), false); err != nil || n < 2 {
			t.Fatalf("%v (%d checks)", err, n)
		}
	})
	t.Run("filesystem-publication", func(t *testing.T) {
		f := newMountFixture(t)
		pin, _, _, expected := heldFixture(t, nil, 4096)
		stage, target, stageEv := f.filesystemPublication()
		h, n := f.mounter(), 0
		guard(f, h, &n)
		if _, err := h.bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, fsCapability("nodev", "nosuid"), false); err != nil || n != 5 {
			t.Fatalf("%v (%d checks)", err, n)
		}
	})
	t.Run("block-publication", func(t *testing.T) {
		f := newMountFixture(t)
		pin, _, _, expected := heldFixture(t, nil, 4096)
		target := f.blockPublication(pin)
		h, n := f.mounter(), 0
		guard(f, h, &n)
		if _, err := h.bindBlockPublication(f.s, target, pin, expected, nil, DeviceIdentity{}, ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}, false); err != nil || n != 5 {
			t.Fatalf("%v (%d checks)", err, n)
		}
	})
	t.Run("unmount", func(t *testing.T) {
		f := newMountFixture(t)
		p, want := f.mountedPublication()
		h, n := f.mounter(), 0
		guard(f, h, &n)
		if err := h.unmountOwned(f.s, p, "v", volumePublishPath, want); err != nil || n != 3 {
			t.Fatalf("%v (%d checks)", err, n)
		}
		if mutexHeld(f.s.bootstrap) {
			t.Fatal("unmount returned holding the bootstrap mutex")
		}
	})
	t.Run("probe-and-format", func(t *testing.T) {
		pin, _, _, expected := heldFixture(t, nil, 4<<20)
		s := fixturePathSession("/k")
		s.bootstrap.mu.Lock() // a path lock would deadlock; tools must still run
		defer s.bootstrap.mu.Unlock()
		tools := &fakeTools{t: t, step: func(n int, _ toolCall) (toolResult, error) {
			return []toolResult{{exit: 2}, {}, blkidExt4}[n], nil
		}}
		h := HostMounter{native: &nativeOps{tools: tools, deviceSize: fileSize, sync: func(*os.File) error { return nil }}}
		if err := h.formatHeldExt4(context.Background(), s, pin, expected); err != nil || len(tools.calls) != 3 {
			t.Fatalf("%v %d", err, len(tools.calls))
		}
	})
}

// Every primitive refuses each kind of unqualified session before any seam,
// stat, tool or device access.
func TestEveryNativePrimitiveRefusesAnUnqualifiedSession(t *testing.T) {
	type env struct {
		f        *mountFixture
		h        HostMounter
		pin      *devicePin
		expected DeviceIdentity
		stage    *pinnedPath
		target   *pinnedPath
		block    *pinnedPath
		stageEv  mountEvidence
	}
	fs, blk := fsCapability("nodev", "nosuid"), ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
	primitives := map[string]func(env, *qualifiedSession) error{
		"probe": func(e env, s *qualifiedSession) error {
			_, err := e.h.probeHeldDevice(context.Background(), s, e.pin, e.expected)
			return err
		},
		"format": func(e env, s *qualifiedSession) error {
			return e.h.formatHeldExt4(context.Background(), s, e.pin, e.expected)
		},
		"grow": func(e env, s *qualifiedSession) error {
			return e.h.growHeldExt4(context.Background(), s, e.pin, e.expected)
		},
		"stage": func(e env, s *qualifiedSession) error {
			_, err := e.h.mountStage(context.Background(), s, e.stage, e.pin, e.expected, fs, false)
			return err
		},
		"filesystem-publication": func(e env, s *qualifiedSession) error {
			_, err := e.h.bindFilesystemPublication(s, e.target, e.stage, e.stageEv, e.pin, e.expected, fs, false)
			return err
		},
		"block-publication": func(e env, s *qualifiedSession) error {
			_, err := e.h.bindBlockPublication(s, e.block, e.pin, e.expected, nil, DeviceIdentity{}, blk, false)
			return err
		},
		"readonly-block-publication": func(e env, s *qualifiedSession) error {
			_, err := e.h.bindBlockPublication(s, e.block, e.pin, e.expected, nil, DeviceIdentity{}, ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{}}, true)
			return err
		},
		"unmount": func(e env, s *qualifiedSession) error {
			return e.h.unmountOwned(s, e.target, "v", volumePublishPath, e.stageEv)
		},
	}
	sessions := map[string]func(*qualifiedSession) *qualifiedSession{
		"nil":               func(*qualifiedSession) *qualifiedSession { return nil },
		"empty":             func(*qualifiedSession) *qualifiedSession { return &qualifiedSession{} },
		"no-profile":        func(s *qualifiedSession) *qualifiedSession { return &qualifiedSession{bootstrap: s.bootstrap} },
		"no-bootstrap":      func(s *qualifiedSession) *qualifiedSession { return &qualifiedSession{profile: s.profile} },
		"other-profile":     func(s *qualifiedSession) *qualifiedSession { s.profile.name = "kubelet-v1.34"; return s },
		"other-root":        func(s *qualifiedSession) *qualifiedSession { s.profile.root += "-other"; return s },
		"other-namespace":   func(s *qualifiedSession) *qualifiedSession { s.profile.namespace.Inode++; return s },
		"bootstrap-ns-only": func(s *qualifiedSession) *qualifiedSession { s.bootstrap.namespace.Device++; return s },
	}
	for pname, call := range primitives {
		for sname, session := range sessions {
			t.Run(pname+"/"+sname, func(t *testing.T) {
				f := newMountFixture(t)
				pin, _, _, expected := heldFixture(t, nil, 4096)
				stage, target, stageEv := f.filesystemPublication()
				block := f.pin(f.blockPath, MountStat{MountID: fixtureRootMount, Inode: 11, Device: deviceNumber{8, 1}})
				h := f.mounter()
				tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 2}, nil }}
				stats, sized := 0, 0
				stat := h.native.stat
				h.native.tools = tools
				h.native.stat = func(file *os.File) (MountStat, error) { stats++; return stat(file) }
				h.native.deviceSize = func(*os.File) (uint64, error) { sized++; return 4096, nil }
				err := call(env{f, h, pin, expected, stage, target, block, stageEv}, session(f.s))
				if !errors.Is(err, errUnqualifiedPaths) {
					t.Fatalf("got %v", err)
				}
				if len(f.trace) != 0 || len(tools.calls) != 0 || stats != 0 || sized != 0 {
					t.Fatalf("work before refusal: trace %q tools %d stats %d sized %d", f.trace, len(tools.calls), stats, sized)
				}
			})
		}
	}
}

// stageLeaf pins an unmounted stage leaf and scripts a matching new stage mount
// (a private copy of stageRoot, so cases may mutate it).
func (f *mountFixture) stageLeaf() *pinnedPath {
	stage := f.pin(f.stagePath, MountStat{MountID: fixtureRootMount, Inode: 9, Device: deviceNumber{8, 1}, Mode: os.ModeDir})
	e := stageEntry
	e.Path = f.stagePath
	root := stageRoot
	f.insp = MountInspection{Matches: []MountEntry{e}, Stat: &root}
	return stage
}

type stageCase struct {
	f        *mountFixture
	stage    *pinnedPath
	pin      *devicePin
	fs       *fixtureDeviceFS
	expected *DeviceIdentity
	c        *ownerCapability
	readonly *bool
}

// 79-U5c-6: before the tool the stage leaf must be its pinned directory inode on
// the kubelet root mount, nothing at, below or crossing it, the namespace pinned,
// the held lifetime verified and the capability valid for a filesystem stage.
func TestMountStageRefusesBeforeTheTool(t *testing.T) {
	for name, mutate := range map[string]func(stageCase){
		"leaf-replaced": func(c stageCase) {
			st := c.f.stats[c.stage.leaf.Name()]
			st.Inode = 99
			c.f.stats[c.stage.leaf.Name()] = st
		},
		"leaf-is-mountpoint": func(c stageCase) {
			st := c.f.stats[c.stage.leaf.Name()]
			st.MountID = 70
			c.f.stats[c.stage.leaf.Name()] = st
			c.stage.identity.MountID = 70
		},
		"leaf-and-parent-off-root": func(c stageCase) {
			for _, n := range []string{c.stage.leaf.Name(), c.stage.parent.Name()} {
				st := c.f.stats[n]
				st.MountID = 7
				c.f.stats[n] = st
			}
			c.stage.identity.MountID = 7
		},
		"child-below": func(c stageCase) {
			e := stageEntry
			e.ID, e.Path = 55, c.f.stagePath+"/x"
			c.f.table.Entries = append(c.f.table.Entries, e)
		},
		"ancestor-mount": func(c stageCase) {
			e := stageEntry
			e.ID, e.Path = 56, filepath.Dir(c.f.stagePath)
			c.f.table.Entries = append(c.f.table.Entries, e)
		},
		"namespace-changed": func(c stageCase) {
			c.f.s.bootstrap.namespace.Inode++
			c.f.s.profile.namespace = c.f.s.bootstrap.namespace
		},
		// The leaf stat agrees with the pin, so only the explicit type check refuses.
		"leaf-not-directory": func(c stageCase) {
			c.stage.identity.Mode = 0
			st := c.f.stats[c.stage.leaf.Name()]
			st.Mode = 0
			c.f.stats[c.stage.leaf.Name()] = st
		},
		"held-diskseq-before": func(c stageCase) { c.fs.seq++ },
		"expected-rdev":       func(c stageCase) { c.expected.Rdev = deviceNumber{240, 9} },
		"pin-path":            func(c stageCase) { c.pin.path = "/dev/ublkb9" },
		"other-volume":        func(c stageCase) { c.expected.Volume = "w" },
		"block-capability": func(c stageCase) {
			*c.c = ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
		},
		"reader-only-writable": func(c stageCase) { c.c.AccessMode = 2 },
		"ro-flag-writable":     func(c stageCase) { c.c.Flags = []string{"nodev", "nosuid", "ro"} },
		"rw-flag-readonly": func(c stageCase) {
			c.c.Flags = []string{"nodev", "nosuid", "rw"}
			*c.readonly = true
		},
		"no-parent": func(c stageCase) { c.stage.parent = nil },
		"base-mismatch": func(c stageCase) {
			c.stage.base = "other"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, fs, _, expected := heldFixture(t, nil, 4096)
			stage := f.stageLeaf()
			parent := stage.parent
			c, readonly := fsCapability("nodev", "nosuid"), false
			mutate(stageCase{f, stage, pin, fs, &expected, &c, &readonly})
			h := f.mounter()
			tools := &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{}, nil }}
			h.native.tools = tools
			_, err := h.mountStage(context.Background(), f.s, stage, pin, expected, c, readonly)
			stage.parent = parent
			if err == nil || errors.Is(err, errUnverifiedMount) || len(tools.calls) != 0 {
				t.Fatalf("got %v with %d tool calls", err, len(tools.calls))
			}
			if slices.ContainsFunc(f.trace, func(s string) bool { return s != "table" }) {
				t.Fatalf("effect after refusal: %q", f.trace)
			}
		})
	}
	// A failing tool whose aftermath cannot be read is unverified, not clean.
	f := newMountFixture(t)
	pin, _, _, expected := heldFixture(t, nil, 4096)
	stage := f.stageLeaf()
	h := f.mounter()
	reads := 0
	h.native.readTable = func(*pathBootstrap) (MountTable, error) {
		if reads++; reads > 1 {
			return MountTable{}, errors.New("mountinfo EIO")
		}
		return f.table, nil
	}
	h.native.tools = &fakeTools{t: t, step: func(int, toolCall) (toolResult, error) { return toolResult{exit: 32}, nil }}
	if _, err := h.mountStage(context.Background(), f.s, stage, pin, expected, fsCapability("nodev", "nosuid"), false); !errors.Is(err, errUnverifiedMount) {
		t.Fatalf("failed tool with unreadable table: %v", err)
	}
}

// 79-U5c-6/7: after the tool, every mismatch in the new stage mount is
// errUnverifiedMount and returns the evidence observed; a readonly stage passes
// ro first and must show a readonly superblock.
func TestMountStageVerifiesTheNewMount(t *testing.T) {
	for _, c := range []struct {
		name     string
		mutate   func(*mountFixture, *fixtureDeviceFS)
		readonly bool
		ok       bool
		observed bool // evidence of a unique match is returned
	}{
		{name: "readonly", readonly: true, ok: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches[0].Options = []string{"ro", "nosuid", "nodev", "relatime"}
			f.insp.Matches[0].SuperOptions = []string{"ro"}
		}},
		{name: "readonly-rw-superblock", readonly: true, observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches[0].Options = []string{"ro", "nosuid", "nodev", "relatime"}
		}},
		{name: "readonly-rw-mount", readonly: true, observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches[0].SuperOptions = []string{"ro"}
		}},
		{name: "subdirectory-root", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Matches[0].Root = "/sub" }},
		{name: "root-not-directory", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Stat.Mode = 0 }},
		{name: "other-parent", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Matches[0].ParentID = 2 }},
		{name: "stat-other-mount", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Stat.MountID = 51 }},
		{name: "children", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Children = []MountEntry{{ID: 52}} }},
		{name: "missing-nodev", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches[0].Options = []string{"rw", "nosuid", "relatime"}
		}},
		{name: "extra-nosymfollow", observed: true, mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches[0].Options = append(slices.Clone(f.insp.Matches[0].Options), "nosymfollow")
		}},
		{name: "held-lifetime-after", observed: true, mutate: func(_ *mountFixture, fs *fixtureDeviceFS) { fs.seq++ }},
		{name: "two-matches", mutate: func(f *mountFixture, _ *fixtureDeviceFS) {
			f.insp.Matches = append(f.insp.Matches, f.insp.Matches[0])
		}},
		{name: "no-match", mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Matches = nil }},
		{name: "no-stat", mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.insp.Stat = nil }},
		{name: "inspect-error", mutate: func(f *mountFixture, _ *fixtureDeviceFS) { f.inspErr = errors.New("stacked") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, fs, _, expected := heldFixture(t, nil, 4096)
			stage := f.stageLeaf()
			capability, options := fsCapability("nodev", "nosuid"), "rw,nodev,nosuid"
			if c.readonly {
				capability, options = ownerCapability{AccessType: "mount", AccessMode: 2, FSType: "ext4", Flags: []string{"nodev", "nosuid", "ro"}}, "ro,nodev,nosuid"
			}
			h := f.mounter()
			tools := &fakeTools{t: t, step: func(_ int, call toolCall) (toolResult, error) {
				if !slices.Equal(call.args, mountArgs(options)) {
					t.Errorf("mount args %q, want options %q", call.args, options)
				}
				if c.mutate != nil {
					c.mutate(f, fs)
				}
				return toolResult{}, nil
			}}
			h.native.tools = tools
			ev, err := h.mountStage(context.Background(), f.s, stage, pin, expected, capability, c.readonly)
			if len(tools.calls) != 1 {
				t.Fatalf("%d tool calls", len(tools.calls))
			}
			if c.ok {
				if err != nil || ev.Entry.ID != 50 {
					t.Fatalf("%+v %v", ev, err)
				}
				return
			}
			if !errors.Is(err, errUnverifiedMount) {
				t.Fatalf("got %v", err)
			}
			if c.observed && ev.Entry.ID != 50 {
				t.Fatalf("observed evidence not returned: %+v", ev)
			}
		})
	}
}

// 79-U5c-4/6: the filesystem clone is taken from the pinned stage leaf descriptor
// itself (not a reopened path), attributes go on the clone, and the clone is moved
// onto the pinned target leaf descriptor.
func TestBindFilesystemPublicationUsesPinnedDescriptors(t *testing.T) {
	for _, readonly := range []bool{false, true} {
		f := newMountFixture(t)
		pin, _, _, expected := heldFixture(t, nil, 4096)
		stage, target, stageEv := f.filesystemPublication()
		capability := fsCapability("nodev", "nosuid")
		if readonly {
			capability = ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "noexec", "nosuid", "ro"}}
			f.insp.Matches[0].Options = []string{"ro", "nosuid", "nodev", "noexec", "relatime"}
		}
		stageFD, targetFD := stage.leaf.Fd(), target.leaf.Fd()
		h := f.mounter()
		openTree, setAttr, moveMount := h.native.openTree, h.native.setAttr, h.native.moveMount
		h.native.openTree = func(src *os.File) (*os.File, error) {
			if src.Fd() != stageFD {
				t.Error("clone source is not the pinned stage leaf descriptor")
			}
			return openTree(src)
		}
		h.native.setAttr = func(tree *os.File, a mountAttr) error {
			if tree != f.tree {
				t.Error("attributes not set on the detached clone")
			}
			return setAttr(tree, a)
		}
		h.native.moveMount = func(tree, dst *os.File) error {
			if tree != f.tree || dst.Fd() != targetFD {
				t.Error("move_mount is not clone -> pinned target leaf")
			}
			return moveMount(tree, dst)
		}
		if _, err := h.bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, capability, readonly); err != nil {
			t.Fatalf("readonly=%v: %v", readonly, err)
		}
		if want, _ := publicationAttr(capability, readonly, false); f.attr != want || (f.attr.set&attrRdonly != 0) != readonly {
			t.Fatalf("readonly=%v: attr %+v", readonly, f.attr)
		}
	}
}

// Further filesystem publication refusals: before the effect (recorded stage
// evidence, target leaf off the root mount, target children) with no effect; after
// it (root, type, stat identity, readonly superblock under a writable request,
// lifetime change, failed close of the attached clone) as errUnverifiedMount; a
// failed move_mount attached nothing and is not unverified.
func TestBindFilesystemPublicationMoreRefusals(t *testing.T) {
	for _, c := range []struct {
		name       string
		mutate     func(*mountFixture, *pinnedPath, *mountEvidence, *fixtureDeviceFS, *HostMounter)
		effect     bool
		unverified bool
	}{
		{name: "record-subdirectory-root", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			ev.Entry.Root = "/sub"
		}},
		{name: "record-not-ext4", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			ev.Entry.FSType = "xfs"
		}},
		{name: "record-stat-other-mount", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			ev.Stat.MountID = 51
		}},
		{name: "record-not-directory", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			ev.Stat.Mode = 0
		}},
		{name: "record-empty", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			*ev = mountEvidence{}
		}},
		{name: "record-ro-superblock-under-writable", mutate: func(_ *mountFixture, _ *pinnedPath, ev *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			ev.Entry.SuperOptions = []string{"ro"}
		}},
		{name: "target-and-parent-off-root", mutate: func(f *mountFixture, target *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			for _, n := range []string{target.leaf.Name(), target.parent.Name()} {
				st := f.stats[n]
				st.MountID = 7
				f.stats[n] = st
			}
			target.identity.MountID = 7
		}},
		{name: "target-child", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			e := publication
			e.ID, e.Path = 65, f.pubPath+"/x"
			f.table.Entries = append(f.table.Entries, e)
		}},
		{name: "target-not-directory", mutate: func(f *mountFixture, target *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			target.identity.Mode = 0
			st := f.stats[target.leaf.Name()]
			st.Mode = 0
			f.stats[target.leaf.Name()] = st
		}},
		{name: "stage-leaf-stat-error", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, h *HostMounter) {
			stat := h.native.stat
			h.native.stat = func(file *os.File) (MountStat, error) {
				if filepath.Base(file.Name()) == "globalmount" {
					return MountStat{}, errors.New("EIO")
				}
				return stat(file)
			}
		}},
		{name: "subdirectory-root", effect: true, unverified: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.insp.Matches[0].Root = "/sub"
		}},
		{name: "not-ext4", effect: true, unverified: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.insp.Matches[0].FSType = "xfs"
		}},
		{name: "stat-other-mount", effect: true, unverified: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.insp.Stat.MountID = 66
		}},
		{name: "ro-superblock-under-writable", effect: true, unverified: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.insp.Matches[0].SuperOptions = []string{"ro"}
		}},
		{name: "idmapped", effect: true, unverified: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.insp.Matches[0].Options = append(slices.Clone(f.insp.Matches[0].Options), "idmapped")
		}},
		{name: "lifetime-after-attach", effect: true, unverified: true, mutate: func(_ *mountFixture, _ *pinnedPath, _ *mountEvidence, fs *fixtureDeviceFS, h *HostMounter) {
			move := h.native.moveMount
			h.native.moveMount = func(tree, target *os.File) error { fs.seq++; return move(tree, target) }
		}},
		{name: "attached-clone-close-fails", effect: true, unverified: true, mutate: func(_ *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, h *HostMounter) {
			move := h.native.moveMount
			h.native.moveMount = func(tree, target *os.File) error {
				err := move(tree, target)
				_ = tree.Close() // the deferred close of the attached clone now fails
				return err
			}
		}},
		{name: "move-fails", effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *fixtureDeviceFS, _ *HostMounter) {
			f.moveErr = unix.EXDEV
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, fs, _, expected := heldFixture(t, nil, 4096)
			stage, target, stageEv := f.filesystemPublication()
			h := f.mounter()
			c.mutate(f, target, &stageEv, fs, &h)
			ev, err := h.bindFilesystemPublication(f.s, target, stage, stageEv, pin, expected, fsCapability("nodev", "nosuid"), false)
			if err == nil || errors.Is(err, errUnverifiedMount) != c.unverified {
				t.Fatalf("got %v, unverified=%v", err, c.unverified)
			}
			// 79-U5c-7: an unverified effect returns the evidence inspection observed.
			if c.unverified && (ev.Entry.ID != 60 || ev.Stat != *f.insp.Stat) || !c.unverified && ev.Entry.ID != 0 {
				t.Fatalf("evidence %+v with %v", ev, err)
			}
			moved := slices.ContainsFunc(f.trace, func(s string) bool { return strings.HasPrefix(s, "moveMount") })
			if moved != c.effect || !c.effect && slices.ContainsFunc(f.trace, func(s string) bool { return s != "table" }) {
				t.Fatalf("effect=%v trace %q", c.effect, f.trace)
			}
			if !c.unverified && slices.Contains(f.trace, "inspect") {
				t.Fatalf("inspected after a refusal or failed move: %q", f.trace)
			}
		})
	}
}

// 79-U5c-5/6: the block clone source is a duplicate of the held device descriptor
// (never a path); readonly or reader-only block is refused before any work; after
// the bind, the bound node's identity, diskseq and the held lifetime are checked.
func TestBindBlockPublicationHeldSourceAndChecks(t *testing.T) {
	block := ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
	t.Run("source", func(t *testing.T) {
		f := newMountFixture(t)
		pin, _, devPath, expected := heldFixture(t, nil, 4096)
		target := f.blockPublication(pin)
		heldFD, targetFD := pin.fd.(heldFileDevice).file.Fd(), target.leaf.Fd()
		h := f.mounter()
		openTree, moveMount := h.native.openTree, h.native.moveMount
		h.native.openTree = func(src *os.File) (*os.File, error) {
			if !sameInode(t, src, devPath) || src.Fd() == heldFD {
				t.Error("block clone source is not a duplicate of the held device")
			}
			return openTree(src)
		}
		h.native.moveMount = func(tree, dst *os.File) error {
			if dst.Fd() != targetFD {
				t.Error("block bind target is not the pinned leaf")
			}
			return moveMount(tree, dst)
		}
		if _, err := h.bindBlockPublication(f.s, target, pin, expected, nil, DeviceIdentity{}, block, false); err != nil {
			t.Fatal(err)
		}
	})
	for _, c := range []struct {
		name       string
		capability ownerCapability
		readonly   bool
		mutate     func(*mountFixture, *pinnedPath, *fixtureDeviceFS, *DeviceIdentity, *HostMounter)
		gate       bool // errReadonlyBlockNeedsDevice: readonly without its read-only device
		effect     bool
	}{
		{name: "readonly", capability: ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}, readonly: true, gate: true},
		{name: "reader-only-readonly", capability: ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{"ro"}}, readonly: true, gate: true},
		{name: "reader-only-writable", capability: ownerCapability{AccessType: "block", AccessMode: 2, Flags: []string{}}},
		{name: "filesystem-capability", capability: fsCapability("nodev", "nosuid")},
		{name: "lifetime-before", capability: block, mutate: func(_ *mountFixture, _ *pinnedPath, fs *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) { fs.seq++ }},
		{name: "other-volume", capability: block, mutate: func(_ *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, e *DeviceIdentity, _ *HostMounter) {
			e.Volume = "w"
		}},
		{name: "directory-leaf", capability: block, mutate: func(f *mountFixture, target *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			target.identity.Mode = os.ModeDir
			st := f.stats[target.leaf.Name()]
			st.Mode = os.ModeDir
			f.stats[target.leaf.Name()] = st
		}},
		{name: "target-mounted", capability: block, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			f.table.Entries = append(f.table.Entries, MountEntry{ID: 61, ParentID: fixtureRootMount, Path: f.blockPath})
		}},
		{name: "target-leaf-replaced", capability: block, mutate: func(f *mountFixture, target *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			st := f.stats[target.leaf.Name()]
			st.Inode = 12
			f.stats[target.leaf.Name()] = st
		}},
		{name: "held-node-other-rdev", capability: block, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			for k, v := range f.stats {
				if v.MountID == 20 {
					v.Rdev = deviceNumber{240, 2}
					f.stats[k] = v
				}
			}
		}},
		{name: "open-bound-fails", capability: block, effect: true, mutate: func(_ *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, h *HostMounter) {
			h.native.openBound = func(*os.File, string) (MountStat, uint64, error) { return MountStat{}, 0, unix.ENOENT }
		}},
		{name: "bound-other-inode", capability: block, effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			f.bound.Inode = 6
		}},
		{name: "lifetime-after-attach", capability: block, effect: true, mutate: func(_ *mountFixture, _ *pinnedPath, fs *fixtureDeviceFS, _ *DeviceIdentity, h *HostMounter) {
			move := h.native.moveMount
			h.native.moveMount = func(tree, target *os.File) error { fs.seq++; return move(tree, target) }
		}},
		{name: "stat-other-mount", capability: block, effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			f.insp.Stat.MountID = 62
		}},
		{name: "children", capability: block, effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			f.insp.Children = []MountEntry{{ID: 63}}
		}},
		{name: "nosuid-not-requested", capability: block, effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, _ *HostMounter) {
			f.insp.Matches[0].Options = []string{"rw", "nosuid", "relatime"}
		}},
		{name: "attached-clone-close-fails", capability: block, effect: true, mutate: func(_ *mountFixture, _ *pinnedPath, _ *fixtureDeviceFS, _ *DeviceIdentity, h *HostMounter) {
			move := h.native.moveMount
			h.native.moveMount = func(tree, target *os.File) error {
				err := move(tree, target)
				_ = tree.Close() // the deferred close of the attached clone now fails
				return err
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			pin, fs, _, expected := heldFixture(t, nil, 4096)
			target := f.blockPublication(pin)
			h := f.mounter()
			stats := 0
			stat := h.native.stat
			h.native.stat = func(file *os.File) (MountStat, error) { stats++; return stat(file) }
			if c.mutate != nil {
				c.mutate(f, target, fs, &expected, &h)
			}
			ev, err := h.bindBlockPublication(f.s, target, pin, expected, nil, DeviceIdentity{}, c.capability, c.readonly)
			switch {
			case err == nil:
				t.Fatal("accepted")
			case c.gate != errors.Is(err, errReadonlyBlockNeedsDevice):
				t.Fatalf("gate=%v got %v", c.gate, err)
			case c.effect != errors.Is(err, errUnverifiedMount):
				t.Fatalf("effect=%v got %v", c.effect, err)
			case c.effect && (ev.Entry.ID == 0 || ev.Entry.ID != f.insp.Matches[0].ID), !c.effect && ev.Entry.ID != 0:
				t.Fatalf("evidence %+v with %v", ev, err) // 79-U5c-7
			}
			moved := slices.ContainsFunc(f.trace, func(s string) bool { return strings.HasPrefix(s, "moveMount") })
			if moved != c.effect || !c.effect && slices.ContainsFunc(f.trace, func(s string) bool { return s != "table" }) {
				t.Fatalf("effect=%v trace %q", c.effect, f.trace)
			}
			if c.gate && (len(f.trace) != 0 || stats != 0) {
				t.Fatalf("readonly block did work before the gate: trace %q stats %d", f.trace, stats)
			}
		})
	}
}

// 79-U5c-8 additions: the parent must be the kubelet root mount even when the
// entry and parent agree; namespace and table failures stop before umount2; the
// call gets the pinned parent descriptor and base; after umount2 the recorded mount
// ID must be gone everywhere and nothing may remain below the path; a non-EBUSY
// failure is not errMountBusy.
func TestUnmountOwnedMoreRefusals(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(*mountFixture, *pinnedPath, *mountEvidence, *HostMounter)
		effect bool
	}{
		{name: "parent-and-entry-off-root", mutate: func(f *mountFixture, p *pinnedPath, w *mountEvidence, _ *HostMounter) {
			f.table.Entries[len(f.table.Entries)-1].ParentID = 9
			w.Entry.ParentID = 9
			f.stats[p.parent.Name()] = MountStat{MountID: 9, Mode: os.ModeDir}
		}},
		{name: "namespace-changed", mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			f.s.bootstrap.namespace.Inode++
			f.s.profile.namespace = f.s.bootstrap.namespace
		}},
		{name: "table-error-before", mutate: func(_ *mountFixture, _ *pinnedPath, _ *mountEvidence, h *HostMounter) {
			h.native.readTable = func(*pathBootstrap) (MountTable, error) { return MountTable{}, errors.New("EIO") }
		}},
		{name: "recorded-other-device", mutate: func(_ *mountFixture, _ *pinnedPath, w *mountEvidence, _ *HostMounter) {
			w.Entry.Device = deviceNumber{240, 2}
		}},
		{name: "recorded-other-fstype", mutate: func(_ *mountFixture, _ *pinnedPath, w *mountEvidence, _ *HostMounter) { w.Entry.FSType = "xfs" }},
		{name: "recorded-root-inode", mutate: func(_ *mountFixture, _ *pinnedPath, w *mountEvidence, _ *HostMounter) { w.Stat.Inode = 3 }},
		{name: "parent-stat-error", mutate: func(f *mountFixture, p *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			f.statErr[p.parent.Name()] = errors.New("EIO")
		}},
		{name: "leaf-already-closed", mutate: func(_ *mountFixture, p *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			_ = p.leaf.Close()
			p.leaf = nil
		}},
		{name: "moved-elsewhere-after", effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			e := publication
			e.Path = f.pubPath + "-elsewhere"
			f.after.Entries = append(slices.Clone(f.after.Entries), e)
		}},
		{name: "child-after", effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			e := publication
			e.ID, e.Path = 67, f.pubPath+"/x"
			f.after.Entries = append(slices.Clone(f.after.Entries), e)
		}},
		{name: "table-error-after", effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, h *HostMounter) {
			read := h.native.readTable
			h.native.readTable = func(b *pathBootstrap) (MountTable, error) {
				if slices.Contains(f.trace, "unmount") {
					return MountTable{}, errors.New("EIO")
				}
				return read(b)
			}
		}},
		{name: "eperm-not-busy", effect: true, mutate: func(f *mountFixture, _ *pinnedPath, _ *mountEvidence, _ *HostMounter) {
			f.unmountErr = fmt.Errorf("umount2: %w", unix.EPERM)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMountFixture(t)
			p, want := f.mountedPublication()
			h := f.mounter()
			c.mutate(f, p, &want, &h)
			parentFD := p.parent.Fd()
			unmount := h.native.unmount
			h.native.unmount = func(parent *os.File, base string) error {
				if parent.Fd() != parentFD || base != p.base {
					t.Errorf("umount2 beneath %d/%q, want pinned parent %d/%q", parent.Fd(), base, parentFD, p.base)
				}
				return unmount(parent, base)
			}
			err := h.unmountOwned(f.s, p, "v", volumePublishPath, want)
			if err == nil || errors.Is(err, errMountBusy) {
				t.Fatalf("got %v", err)
			}
			if got := slices.Contains(f.trace, "unmount"); got != c.effect {
				t.Fatalf("unmount called=%v trace %q", got, f.trace)
			}
		})
	}
	// A block publication (regular-file leaf) unmounts the same way.
	f := newMountFixture(t)
	node := MountStat{MountID: 61, Inode: 5, Device: deviceNumber{0, 6}, Rdev: deviceNumber{240, 1}, Mode: os.ModeDevice}
	e := MountEntry{ID: 61, ParentID: fixtureRootMount, Device: deviceNumber{0, 6}, Root: "/ublkb1", Path: f.blockPath, FSType: "devtmpfs"}
	f.table.Entries = append(f.table.Entries, e)
	p := f.pin(f.blockPath, node)
	if err := f.mounter().unmountOwned(f.s, p, "v", volumePublishPath, mountEvidence{Entry: e, Stat: node, Diskseq: 11}); err != nil || p.leaf != nil {
		t.Fatalf("block unpublish: %v", err)
	}
	if f.unmBase != "pod" {
		t.Fatalf("unmounted %q", f.unmBase)
	}
}
