package csi

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type deviceNumber struct{ Major, Minor uint32 }

func (d deviceNumber) String() string { return fmt.Sprintf("%d:%d", d.Major, d.Minor) }

func parseDeviceNumber(s string) (deviceNumber, error) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return deviceNumber{}, errors.New("invalid major:minor")
	}
	major, err := decimal(a, 32)
	if err != nil {
		return deviceNumber{}, err
	}
	minor, err := decimal(b, 32)
	if err != nil {
		return deviceNumber{}, err
	}
	return deviceNumber{uint32(major), uint32(minor)}, nil
}

var ublkPath = regexp.MustCompile(`^/dev/ublkb(0|[1-9][0-9]{0,6})$`)

func validUblkPath(path string) bool {
	if !ublkPath.MatchString(path) {
		return false
	}
	id, err := decimal(strings.TrimPrefix(path, "/dev/ublkb"), 32)
	return err == nil && id <= 1048575
}

type deviceError struct{ path, reason string }

func (e deviceError) Error() string {
	return fmt.Sprintf("data plane answered %q: %s", e.path, e.reason)
}

// Device operations are private seams so tests exercise HostMounter's actual checking
// path without creating block devices or providing a caller-controlled admission bypass.
type deviceStat struct {
	mode os.FileMode
	rdev deviceNumber
}

func (s deviceStat) block() bool { return s.mode&os.ModeDevice != 0 && s.mode&os.ModeCharDevice == 0 }

type openDevice interface {
	io.Closer
	stat() (deviceStat, error)
	diskseq() (uint64, error)
}

type deviceFS interface {
	lstat(string) (deviceStat, error)
	readFile(string) ([]byte, error)
	open(string) (openDevice, error)
}

type devicePin struct {
	path string
	rdev deviceNumber
	fd   openDevice
}

func (p *devicePin) Close() error { return p.fd.Close() }

// duplicateFile inherits the already checked object for native/tool operations.
// It must never reopen the caller's device pathname. Private fake devices may
// implement this optional interface when testing consumers of held descriptors.
func (p *devicePin) duplicateFile() (*os.File, error) {
	if p == nil || p.fd == nil {
		return nil, errors.New("missing verified device pin")
	}
	fd, ok := p.fd.(interface{ duplicateFile() (*os.File, error) })
	if !ok {
		return nil, errors.New("verified device does not support held-file duplication")
	}
	return fd.duplicateFile()
}

func (h HostMounter) deviceFS() deviceFS {
	if h.devices != nil {
		return h.devices
	}
	return hostDeviceFS{}
}

func (h HostMounter) sysfs() string {
	if h.sysfsRoot != "" {
		return h.sysfsRoot
	}
	return "/sys/class/block"
}

// checkUblkDevice is #74's basic path, block-node and sysfs check. The strict
// profile adds expected-rdev/diskseq comparisons separately, after opening.
func checkUblkDevice(path string) error {
	_, err := checkUblkDeviceWith(path, "/sys/class/block", hostDeviceFS{})
	return err
}

func checkUblkDeviceWith(path, sysfsRoot string, fs deviceFS) (deviceNumber, error) {
	if !validUblkPath(path) {
		return deviceNumber{}, errors.New("not a canonical ublk device path")
	}
	st, err := fs.lstat(path)
	if err != nil {
		return deviceNumber{}, fmt.Errorf("lstat: %w", err)
	}
	if !st.block() {
		return deviceNumber{}, errors.New("not a block device (symlinks are refused)")
	}
	data, err := fs.readFile(filepath.Join(sysfsRoot, filepath.Base(path), "dev"))
	if err != nil {
		return deviceNumber{}, fmt.Errorf("read sysfs device number: %w", err)
	}
	rdev, err := parseDeviceNumber(strings.TrimSuffix(string(data), "\n"))
	if err != nil || rdev != st.rdev {
		return deviceNumber{}, errors.New("block device number does not match sysfs")
	}
	return rdev, nil
}

// blockDevicePath names the /dev node of a ublk block device number from sysfs's
// /sys/dev/block/MAJ:MIN/uevent (DEVNAME). The name is no authority: pinDevice checks
// the node's number against sysfs, and the caller checks the held device against its
// record (issue 79, readonly raw block, R5, R9).
func (h HostMounter) blockDevicePath(rdev deviceNumber) (string, error) {
	sys := filepath.Dir(filepath.Dir(h.sysfs())) // /sys/class/block -> /sys
	data, err := h.deviceFS().readFile(filepath.Join(sys, "dev", "block", rdev.String(), "uevent"))
	if err != nil {
		return "", fmt.Errorf("read sysfs uevent: %w", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if name, ok := strings.CutPrefix(line, "DEVNAME="); ok {
			path := "/dev/" + name
			if !validUblkPath(path) {
				return "", errors.New("device number names no ublk block device")
			}
			return path, nil
		}
	}
	return "", errors.New("device number has no device name")
}

func (h HostMounter) pinDevice(path string, expected *DeviceIdentity) (*devicePin, error) {
	fs := h.deviceFS()
	bad := func(err error) (*devicePin, error) { return nil, deviceError{path, err.Error()} }
	rdev, err := checkUblkDeviceWith(path, h.sysfs(), fs)
	if err != nil {
		return bad(err)
	}
	fd, err := fs.open(path) // O_RDONLY | O_NOFOLLOW | O_CLOEXEC in hostDeviceFS.
	if err != nil {
		return bad(fmt.Errorf("open device: %w", err))
	}
	keep := false
	defer func() {
		if !keep {
			_ = fd.Close()
		}
	}()
	st, err := fd.stat()
	if err != nil {
		return bad(fmt.Errorf("fstat device: %w", err))
	}
	if !st.block() || st.rdev != rdev {
		return bad(errors.New("opened block device number does not match sysfs"))
	}
	if expected != nil {
		if expected.Device != path || expected.Rdev != rdev || expected.Rdev != st.rdev {
			return bad(errors.New("opened block device number does not match device-info"))
		}
		seq, err := fd.diskseq()
		if err != nil {
			return bad(fmt.Errorf("BLKGETDISKSEQ: %w", err))
		}
		if seq == 0 || seq != expected.Diskseq {
			return bad(errors.New("opened block device diskseq does not match device-info"))
		}
	}
	keep = true
	return &devicePin{path: path, rdev: st.rdev, fd: fd}, nil
}

// blockState is a block device's read-only flag (BLKROGET) and geometry (BLKGETSIZE64,
// BLKSSZGET), read on a held descriptor (issue 79, readonly raw block, R5).
type blockState struct {
	readOnly         int32
	size             uint64
	logicalBlockSize uint32
}

// blockState reads the pinned device's state without reopening its path. Like
// duplicateFile, it is an optional interface of the held descriptor.
func (p *devicePin) blockState() (blockState, error) {
	if p == nil || p.fd == nil {
		return blockState{}, errors.New("missing verified device pin")
	}
	fd, ok := p.fd.(interface{ blockState() (blockState, error) })
	if !ok {
		return blockState{}, errors.New("verified device does not report its read-only state and geometry")
	}
	return fd.blockState()
}

// readonlyObservation is what R5 compares against the record: the opened read-only
// device's number, disk sequence and block state, and the daemon's identity of it
// (readonly-device-info).
type readonlyObservation struct {
	rdev    deviceNumber
	diskseq uint64
	state   blockState
	daemon  DeviceIdentity
}

// observeReadonly samples a pinned read-only device on its held descriptor, with the
// daemon's identity of it, for checkReadonlyDevice.
func (p *devicePin) observeReadonly(daemon DeviceIdentity) (readonlyObservation, error) {
	if p == nil || p.fd == nil {
		return readonlyObservation{}, errors.New("missing verified device pin")
	}
	st, err := p.fd.stat()
	if err != nil {
		return readonlyObservation{}, fmt.Errorf("fstat device: %w", err)
	}
	if !st.block() || st.rdev != p.rdev {
		return readonlyObservation{}, errors.New("held device is no longer the pinned block device")
	}
	seq, err := p.fd.diskseq()
	if err != nil {
		return readonlyObservation{}, fmt.Errorf("BLKGETDISKSEQ: %w", err)
	}
	state, err := p.blockState()
	if err != nil {
		return readonlyObservation{}, err
	}
	return readonlyObservation{rdev: st.rdev, diskseq: seq, state: state, daemon: daemon}, nil
}

// checkReadonlyDevice is R5, pure: the live read-only device is the recorded one
// (number, disk sequence), read-only at the kernel (BLKROGET 1), of the volume's size
// and logical block size, and the daemon holds it with the recorded identity, served
// over the volume's current attachment. attachment is the stage's live writable
// identity, running; volume is that device's block state. Any mismatch is an error
// naming it.
func checkReadonlyDevice(rec readonlyDevice, attachment DeviceIdentity, volume blockState, live readonlyObservation) error {
	rdev, err := canonicalDeviceNumber(rec.Rdev)
	d := live.daemon
	switch {
	case rec.State != readonlyCreated:
		return errors.New("readonly device is not recorded as created")
	case !attachment.validLifetime() || attachment.State != "running":
		return errors.New("no complete running attachment identity for the readonly device")
	case err != nil || rdev == (deviceNumber{}) || rdev == attachment.Rdev:
		return errors.New("readonly device record has no valid device number of its own")
	case rec.BootID != attachment.BootUUID || rec.DaemonInstance != attachment.Instance ||
		rec.AttachGeneration != attachment.Generation || rec.FirstEpoch != attachment.FirstEpoch:
		return errors.New("readonly device was not served over the volume's current attachment")
	case live.rdev != rdev:
		return errors.New("readonly device number differs from the record")
	case live.diskseq == 0 || live.diskseq != rec.Diskseq:
		return errors.New("readonly device disk sequence differs from the record")
	case live.state.readOnly != 1:
		return errors.New("readonly device is not read-only at the kernel")
	case live.state.size == 0 || live.state.size != rec.Size || live.state.size != volume.size:
		return errors.New("readonly device size differs from the volume's")
	case live.state.logicalBlockSize == 0 || live.state.logicalBlockSize != rec.LogicalBlockSize ||
		live.state.logicalBlockSize != volume.logicalBlockSize:
		return errors.New("readonly device logical block size differs from the volume's")
	case d.Volume != attachment.Volume || d.State != "running" || d.BootUUID != rec.BootID ||
		d.Instance != rec.DaemonInstance || d.Generation != rec.AttachGeneration ||
		d.FirstEpoch != rec.FirstEpoch || d.Rdev != rdev || d.Diskseq != rec.Diskseq:
		return errors.New("the data plane's readonly device identity differs from the record")
	}
	return nil
}
