package csi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Native mount, held-descriptor tool and unmount primitives (design "Inspect, stage
// and publish" and "Access and cleanup"; decisions.md 79-U5c-*). They require a
// qualified session, a verified device pin and pinned paths; nothing here is wired
// into the Node lifecycle (U6) or production startup (U7).

var (
	// errProbeUndetermined: the probe could not prove any outcome (tool failure,
	// I/O error, inconsistent or unknown output). Never treat it as blank.
	errProbeUndetermined = errors.New("device probe undetermined")
	// errFormatRefused: the held device was not provably blank right before the tool.
	errFormatRefused = errors.New("format refused: held device is not provably blank")
	// errFormatUnverified: the tool may have run but durable ext4 success is not
	// proven. Completion is uncertain; never format again (initialization contract).
	errFormatUnverified = errors.New("format outcome unverified")
	// errUnverifiedMount: a mount effect may exist but does not match the request.
	// Callers retain state and report it; rollback needs evidence of the new mount.
	errUnverifiedMount = errors.New("mount effect present but unverified")
	// errMountBusy: normal unmount found the mount busy; state is retained.
	errMountBusy = errors.New("mount is busy")
	// errReadonlyBlockNeedsDevice: a readonly block publication binds only its own
	// read-only device, a writable one only the volume device (issue 79, readonly raw
	// block, R1); a VFS flag does not prevent device writes.
	errReadonlyBlockNeedsDevice = errors.New("a readonly raw-block publication binds exactly its own read-only device")
)

// probeClass is the complete outcome set of a successful probe. Any other result is
// errProbeUndetermined. Only probeBlank may precede a one-shot format.
type probeClass int

const (
	probeUnknown      probeClass = iota // never returned with a nil error
	probeBlank                          // no signature and zero probe windows
	probeExt4                           // exactly one ext4 filesystem signature
	probeForeign                        // another filesystem, partition table or signature
	probeAmbiguous                      // several signatures (blkid -p exit 8)
	probeUnrecognized                   // no signature found, yet nonzero bytes
)

func (c probeClass) String() string {
	switch c {
	case probeBlank:
		return "blank"
	case probeExt4:
		return "ext4"
	case probeForeign:
		return "foreign"
	case probeAmbiguous:
		return "ambiguous"
	case probeUnrecognized:
		return "unrecognized"
	}
	return "unknown"
}

// The shipped image's tools, by absolute path: no PATH lookup or caller choice
// (79-U5c-2). Operands are inherited descriptors, never device or volume paths.
const (
	toolBlkid    = "/usr/sbin/blkid"
	toolMkfsExt4 = "/usr/sbin/mkfs.ext4"
	toolMount    = "/usr/bin/mount"
	toolResize   = "/usr/sbin/resize2fs"

	maxToolOutput   = 64 << 10
	maxResizeReport = 4 << 10
	toolWaitDelay   = 5 * time.Second
	probeZeroWindow = 1 << 20

	blkidNotFound  = 2
	blkidAmbiguous = 8
)

// toolEnv replaces the plugin's environment: no inherited LIBMOUNT_*, BLKID_* or
// MKE2FS_* variable can redirect a tool's configuration or behaviour. mount alone
// also gets LIBMOUNT_FORCE_MOUNT2=always: libmount 2.39+ would otherwise attach
// with fsmount/move_mount, which does not follow the /proc/self/fd/4 target; it
// pins the classic mount(2) path verified here, and older libmount never reads it
// (79-U5c-2).
func toolEnv(tool string) []string {
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	if tool == toolMount {
		env = append(env, "LIBMOUNT_FORCE_MOUNT2=always")
	}
	return env
}

// heldFD names the n-th inherited descriptor in the child (ExtraFiles start at 3).
func heldFD(n int) string { return fmt.Sprintf("/proc/self/fd/%d", 3+n) }

func blkidArgs() []string { return []string{"-p", "-o", "export", "--", heldFD(0)} }

// mkfsArgs never forces (-F): mke2fs keeps its own mounted/in-use refusals.
func mkfsArgs() []string {
	return []string{"-q", "-E", "lazy_itable_init=1,lazy_journal_init=1,nodiscard", "--", heldFD(0)}
}

// resizeArgs: no size, so the filesystem grows to its device. The operand must be fd 3's
// name: every ext4 stage was mounted from it, so each has it as its source in /proc/mounts,
// where resize2fs looks for the operand's mount and then checks the mount's device.
func resizeArgs() []string { return []string{"--", heldFD(0)} }

// mountArgs: no canonicalization, helpers or mtab; explicit type; the device and
// the pinned leaf are inherited descriptors 3 and 4.
func mountArgs(options string) []string {
	return []string{"--no-canonicalize", "--internal-only", "--no-mtab", "-t", "ext4", "-o", options, "--", heldFD(0), heldFD(1)}
}

type toolResult struct {
	exit           int
	stdout, stderr []byte
}

// toolRunner runs one fixed tool with descriptors inherited as fds 3, 4, ... An
// error means no exit status was observed (start failure, signal, cancellation,
// output overflow); a nonzero exit is a result, not an error.
type toolRunner interface {
	run(ctx context.Context, tool string, args []string, files []*os.File) (toolResult, error)
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

// Write keeps draining past the bound, so a chatty tool never blocks on its pipe;
// the overflow fails the run.
func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxToolOutput - b.buf.Len(); n > room {
		b.overflow = true
		p = p[:max(room, 0)]
	}
	b.buf.Write(p)
	return n, nil
}

type hostToolRunner struct{}

func (hostToolRunner) run(ctx context.Context, tool string, args []string, files []*os.File) (toolResult, error) {
	if tool != toolBlkid && tool != toolMkfsExt4 && tool != toolMount && tool != toolResize {
		return toolResult{}, fmt.Errorf("tool %q is not a fixed CSI tool", tool)
	}
	var stdout, stderr boundedOutput
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Env, cmd.Dir, cmd.ExtraFiles = toolEnv(tool), "/", files
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, &stderr, toolWaitDelay
	err := cmd.Run()
	res := toolResult{stdout: stdout.buf.Bytes(), stderr: stderr.buf.Bytes()}
	var exit *exec.ExitError
	// An exit status the process reached on its own is reported even if ctx
	// expired since: a mount that exited 0 is not a failure. A process the
	// deadline interrupted makes Run return ctx's error or a signal, never a
	// clean status.
	switch {
	case stdout.overflow || stderr.overflow:
		return res, fmt.Errorf("%s: output exceeds %d bytes", tool, maxToolOutput)
	case err == nil:
		return res, nil
	case errors.As(err, &exit) && exit.Exited():
		res.exit = exit.ExitCode()
		return res, nil
	case ctx.Err() != nil:
		return res, fmt.Errorf("%s: %w", tool, ctx.Err())
	}
	return res, fmt.Errorf("%s: %w", tool, err)
}

// blkidExport strictly parses `blkid -o export` KEY=value lines.
func blkidExport(out []byte) (map[string]string, error) {
	values := map[string]string{}
	if len(out) == 0 || out[len(out)-1] != '\n' {
		return nil, errors.New("incomplete blkid output")
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
			return nil, fmt.Errorf("malformed blkid line %q", line)
		}
		if _, dup := values[key]; dup {
			return nil, fmt.Errorf("duplicate blkid key %q", key)
		}
		values[key] = value
	}
	return values, nil
}

// classifyBlkid maps `blkid -p -o export` to a probe class (79-U5c-1). blank
// reports exit 2 with no output: libblkid also returns 2 for open and read
// errors, so it is only a candidate that the zero-window check must confirm.
func classifyBlkid(r toolResult) (class probeClass, candidateBlank bool, err error) {
	switch r.exit {
	case 0:
		if len(r.stderr) != 0 {
			return probeUnknown, false, fmt.Errorf("%w: blkid diagnostics: %q", errProbeUndetermined, bytes.TrimSpace(r.stderr))
		}
		values, err := blkidExport(r.stdout)
		if err != nil {
			return probeUnknown, false, fmt.Errorf("%w: %v", errProbeUndetermined, err)
		}
		fsType, hasType := values["TYPE"]
		_, hasPT := values["PTTYPE"]
		if hasType && fsType == "ext4" && !hasPT {
			return probeExt4, false, nil
		}
		return probeForeign, false, nil // other type, partition table or unknown signature
	case blkidNotFound:
		if len(r.stdout) != 0 || len(r.stderr) != 0 {
			return probeUnknown, false, fmt.Errorf("%w: blkid reported nothing with output %q %q", errProbeUndetermined, bytes.TrimSpace(r.stdout), bytes.TrimSpace(r.stderr))
		}
		return probeUnknown, true, nil
	case blkidAmbiguous:
		return probeAmbiguous, false, nil
	}
	return probeUnknown, false, fmt.Errorf("%w: blkid exit %d: %q", errProbeUndetermined, r.exit, bytes.TrimSpace(r.stderr))
}

// zeroWindows positively confirms a blank candidate: the first and last
// probeZeroWindow bytes of the held device (where filesystem, RAID, LVM and
// partition signatures live) read back completely and are all zero. A read error
// is undetermined, never blank (79-U5c-1).
func zeroWindows(r io.ReaderAt, size uint64) (bool, error) {
	if size == 0 {
		return false, fmt.Errorf("%w: zero-sized device", errProbeUndetermined)
	}
	head := min(size, probeZeroWindow)
	tail := size - min(size, probeZeroWindow)
	buf := make([]byte, 64<<10)
	for _, w := range [][2]uint64{{0, head}, {max(tail, head), size}} {
		for off := w[0]; off < w[1]; {
			n := min(uint64(len(buf)), w[1]-off)
			got, err := r.ReadAt(buf[:n], int64(off))
			if uint64(got) != n {
				return false, fmt.Errorf("%w: read device at %d: %d/%d bytes: %v", errProbeUndetermined, off, got, n, err)
			}
			if slices.ContainsFunc(buf[:n], func(b byte) bool { return b != 0 }) {
				return false, nil
			}
			off += n
		}
	}
	return true, nil
}

// mountAttr is a portable mount_setattr(2) request (attr_set, attr_clr).
type mountAttr struct{ set, clr uint64 }

// Linux MOUNT_ATTR_* values (include/uapi/linux/mount.h), kept portable so the
// expected request is testable everywhere.
const (
	attrRdonly      = 0x1
	attrNosuid      = 0x2
	attrNodev       = 0x4
	attrNoexec      = 0x8
	attrAtime       = 0x70 // MOUNT_ATTR__ATIME: clear mask of the atime enum
	attrRelatime    = 0x0
	attrNoatime     = 0x10
	attrStrictatime = 0x20
	attrNodiratime  = 0x80
	attrNosymfollow = 0x200000
)

// accessRequest validates the normalized capability the store records (79-U5b) for
// a filesystem or block effect; it is the only source of options.
func accessRequest(c ownerCapability, readonly, block bool) error {
	if err := c.validate(readonly); err != nil {
		return err
	}
	if block != (c.AccessType == "block") {
		return errors.New("capability access type does not match the effect")
	}
	return nil
}

// publicationAttr sets every VFS attribute explicitly on the detached clone, so
// the attached mount never shows another state (79-U5c-4). Filesystems are always
// nosuid,nodev; block binds never nodev. Without an atime flag the kernel's
// default for new mounts, relatime, is set.
func publicationAttr(c ownerCapability, readonly, block bool) (mountAttr, error) {
	if err := accessRequest(c, readonly, block); err != nil {
		return mountAttr{}, err
	}
	a := mountAttr{clr: attrAtime | attrNosymfollow}
	for _, f := range []struct {
		on  bool
		bit uint64
	}{
		{readonly, attrRdonly}, {slices.Contains(c.Flags, "nosuid"), attrNosuid},
		{!block, attrNodev}, {slices.Contains(c.Flags, "noexec"), attrNoexec},
		{slices.Contains(c.Flags, "nodiratime"), attrNodiratime},
	} {
		if f.on {
			a.set |= f.bit
		} else {
			a.clr |= f.bit
		}
	}
	switch {
	case slices.Contains(c.Flags, "noatime"):
		a.set |= attrNoatime
	case slices.Contains(c.Flags, "strictatime"):
		a.set |= attrStrictatime
	default:
		a.set |= attrRelatime
	}
	return a, nil
}

// stageMountOptions is the -o value for the stage mount: ro or rw first, then the
// normalized flags (which include nosuid,nodev for filesystems).
func stageMountOptions(c ownerCapability, readonly bool) (string, error) {
	if err := accessRequest(c, readonly, false); err != nil {
		return "", err
	}
	opts := []string{"rw"}
	if readonly {
		opts[0] = "ro"
	}
	for _, f := range c.Flags {
		if f != "ro" && f != "rw" {
			opts = append(opts, f)
		}
	}
	return strings.Join(opts, ","), nil
}

// expectedVFSOptions is the exact set of mountinfo VFS options the request yields.
// strictatime shows as the absence of noatime/relatime.
func expectedVFSOptions(c ownerCapability, readonly, block bool) []string {
	want := []string{"rw"}
	if readonly {
		want[0] = "ro"
	}
	atime := false
	for _, f := range c.Flags {
		switch f {
		case "ro", "rw":
		case "nodev":
			if !block {
				want = append(want, f)
			}
		case "strictatime":
			atime = true
		case "noatime", "relatime":
			atime = true
			want = append(want, f)
		default:
			want = append(want, f)
		}
	}
	if !atime {
		want = append(want, "relatime")
	}
	slices.Sort(want)
	return slices.Compact(want)
}

// checkVFSOptions requires exactly the expected options: an inherited nosymfollow,
// idmapped or other attribute is a mismatch, as is a readonly superblock under a
// writable request.
func checkVFSOptions(e MountEntry, want []string, readonly bool) error {
	got := slices.Clone(e.Options)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return fmt.Errorf("mount options %v differ from requested %v", e.Options, want)
	}
	if e.ReadOnly() != readonly {
		return errors.New("effective readonly state differs from the request")
	}
	return nil
}

// mountEvidence is what a primitive observed after its effect: values only,
// never a descriptor on the mounted root.
type mountEvidence struct {
	Entry   MountEntry
	Stat    MountStat
	Diskseq uint64 // bound block node only
}

// nativeOps is the OS seam of the native primitives; nil fields use the host
// implementation. Tests replace single operations to check sequencing.
type nativeOps struct {
	tools      toolRunner
	readTable  func(*pathBootstrap) (MountTable, error)
	inspect    func(*pathBootstrap, string) (MountInspection, error)
	stat       func(*os.File) (MountStat, error)
	deviceSize func(*os.File) (uint64, error)
	sync       func(*os.File) error
	openTree   func(*os.File) (*os.File, error)
	setAttr    func(*os.File, mountAttr) error
	moveMount  func(tree, target *os.File) error
	unmount    func(parent *os.File, base string) error
	openBound  func(parent *os.File, base string) (MountStat, uint64, error)
}

// verifyHeldDevice re-reads the pin's own descriptor: still the expected block
// device rdev and diskseq. It never opens a path.
func verifyHeldDevice(pin *devicePin, expected DeviceIdentity) error {
	if !expected.validLifetime() || pin == nil || pin.fd == nil || pin.rdev != expected.Rdev || pin.path != expected.Device {
		return errors.New("effect requires a verified device lifetime")
	}
	st, err := pin.fd.stat()
	if err != nil {
		return fmt.Errorf("stat held device: %w", err)
	}
	seq, err := pin.fd.diskseq()
	if err != nil {
		return fmt.Errorf("held device diskseq: %w", err)
	}
	if !st.block() || st.rdev != expected.Rdev || seq != expected.Diskseq {
		return errors.New("held device differs from the verified lifetime")
	}
	return nil
}

// heldDeviceSize is the size of the held device, read on the pin's own descriptor.
func (HostMounter) heldDeviceSize(pin *devicePin, expected DeviceIdentity) (uint64, error) {
	if err := verifyHeldDevice(pin, expected); err != nil {
		return 0, err
	}
	state, err := pin.blockState()
	if err != nil {
		return 0, err
	}
	if state.size == 0 {
		return 0, errors.New("held device has no size")
	}
	return state.size, nil
}

// checkPinnedPath requires a pinned path whose exact qualified mapping is this
// volume's path of the given kind.
func checkPinnedPath(s *qualifiedSession, p *pinnedPath, volume string, kind volumePathKind) (volumePathMapping, error) {
	if p == nil || p.parent == nil || p.leaf == nil || p.path == "" || p.base != p.path[strings.LastIndexByte(p.path, '/')+1:] {
		return volumePathMapping{}, errors.New("effect requires a pinned path with its parent and leaf")
	}
	return s.mapping(p.path, volume, kind)
}

// sameMountEntry compares the identity and topology of a recorded mount, not its
// diagnostic source string or options.
func sameMountEntry(a, b MountEntry) bool {
	return a.ID == b.ID && a.ParentID == b.ParentID && a.Device == b.Device && a.Root == b.Root && a.FSType == b.FSType
}
