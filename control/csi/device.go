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
	stat(string) (deviceStat, error)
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

func (h HostMounter) blockDevice(path string) (deviceNumber, error) {
	st, err := h.deviceFS().stat(path)
	if err != nil {
		return deviceNumber{}, err
	}
	if !st.block() {
		return deviceNumber{}, errors.New("target is not a block device")
	}
	return st.rdev, nil
}
