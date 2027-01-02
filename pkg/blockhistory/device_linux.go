package blockhistory

import (
	"errors"
	"fmt"
	"os"
	"regexp"

	"golang.org/x/sys/unix"
)

var ublkDevice = regexp.MustCompile(`^/dev/ublkb(0|[1-9][0-9]*)$`)

// OpenDevice opens the device at path for O_DIRECT I/O from aligned memory; the function closes it.
// It takes /dev/ublkb<N>, or, unless the process is root, a regular file.
func OpenDevice(path string) (Device, func() error, error) { return openDevice(path, os.Geteuid()) }

func openDevice(path string, uid int) (Device, func() error, error) {
	ublk := ublkDevice.MatchString(path)
	if !ublk && uid == 0 {
		return nil, nil, fmt.Errorf("%q is not /dev/ublkb<N>, and root could overwrite any file", path)
	}
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_DIRECT|unix.O_NOFOLLOW|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !taken(ublk, info.Mode()) {
		err = fmt.Errorf("%q is neither a ublk device nor a regular file", path)
	}
	if err != nil {
		return nil, nil, errors.Join(err, f.Close())
	}
	return f, f.Close, nil
}

// taken says whether what was opened is a block device under a ublk device's name, or a regular
// file under another.
func taken(ublk bool, mode os.FileMode) bool {
	if ublk {
		return mode.Type() == os.ModeDevice // a character device has another bit too
	}
	return mode.IsRegular()
}
