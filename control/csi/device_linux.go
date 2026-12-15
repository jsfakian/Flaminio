package csi

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

type hostDeviceFS struct{}

func deviceFileStat(st unix.Stat_t) deviceStat {
	var mode os.FileMode
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFBLK:
		mode = os.ModeDevice
	case unix.S_IFCHR:
		mode = os.ModeDevice | os.ModeCharDevice
	case unix.S_IFLNK:
		mode = os.ModeSymlink
	}
	rdev := uint64(st.Rdev)
	return deviceStat{mode: mode, rdev: deviceNumber{unix.Major(rdev), unix.Minor(rdev)}}
}

func (hostDeviceFS) lstat(path string) (deviceStat, error) {
	var st unix.Stat_t
	err := unix.Lstat(path, &st)
	if err != nil {
		return deviceStat{}, err
	}
	return deviceFileStat(st), nil
}

func (hostDeviceFS) readFile(path string) ([]byte, error) { return os.ReadFile(path) }

func (hostDeviceFS) open(path string) (openDevice, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return hostOpenDevice{os.NewFile(uintptr(fd), path)}, nil
}

type hostOpenDevice struct{ *os.File }

func (f hostOpenDevice) duplicateFile() (*os.File, error) { return duplicateFile(f.File) }

func (f hostOpenDevice) stat() (deviceStat, error) {
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	if err != nil {
		return deviceStat{}, err
	}
	return deviceFileStat(st), nil
}

func (f hostOpenDevice) diskseq() (uint64, error) {
	var seq uint64
	// SAFETY: BLKGETDISKSEQ writes exactly one u64 to seq during this synchronous
	// syscall; seq stays live and its pointer is not retained by the kernel.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), uintptr(unix.BLKGETDISKSEQ), uintptr(unsafe.Pointer(&seq)))
	if errno != 0 {
		return 0, errno
	}
	return seq, nil
}

// blockState reads the held device's read-only flag and geometry (R5) from this
// descriptor; the path is never reopened.
func (f hostOpenDevice) blockState() (blockState, error) {
	ro, err := intIoctl(f.File, unix.BLKROGET)
	if err != nil {
		return blockState{}, fmt.Errorf("BLKROGET: %w", err)
	}
	size, err := blockDeviceSize(f.File)
	if err != nil {
		return blockState{}, err
	}
	bs, err := intIoctl(f.File, unix.BLKSSZGET)
	if err != nil {
		return blockState{}, fmt.Errorf("BLKSSZGET: %w", err)
	}
	return newBlockState(ro, size, bs)
}

// newBlockState is the block state the ioctls answered; a logical block size that is
// not positive is refused.
func newBlockState(ro int32, size uint64, bs int32) (blockState, error) {
	if bs <= 0 {
		return blockState{}, errors.New("BLKSSZGET: invalid logical block size")
	}
	return blockState{readOnly: ro, size: size, logicalBlockSize: uint32(bs)}, nil
}

// intIoctl runs a block ioctl whose result is one C int (BLKROGET, BLKSSZGET).
func intIoctl(f *os.File, req uint) (int32, error) {
	var v int32
	// SAFETY: BLKROGET and BLKSSZGET write exactly one C int (32 bits on Linux) to v
	// during this synchronous syscall; v stays live and its pointer is not retained.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), uintptr(req), uintptr(unsafe.Pointer(&v)))
	if errno != 0 {
		return 0, errno
	}
	return v, nil
}
