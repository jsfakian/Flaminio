package csi

import (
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

func (hostDeviceFS) stat(path string) (deviceStat, error) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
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
