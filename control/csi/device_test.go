package csi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
