package csi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

const (
	roKey      = "0123456789abcdef0123456789abcdef"
	roIdentity = "01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12"
)

// roWire is the writable attachment's identity of the shared vectors (v, 259:83, 12).
func roWire() DeviceIdentity {
	id := fixtureIdentity("v")
	id.Rdev, id.Diskseq = deviceNumber{259, 83}, 12
	return id
}

// wordsIdentity builds an identity from a vector's operands without validating them,
// so the client's own validation is what refuses a malformed one.
func wordsIdentity(volume string, w []string) DeviceIdentity {
	n := func(s string) uint64 { v, _ := strconv.ParseUint(s, 10, 64); return v }
	rdev, _ := parseDeviceNumber(w[4])
	return DeviceIdentity{Volume: volume, State: "running", BootUUID: w[0], Instance: n(w[1]), Generation: n(w[2]), FirstEpoch: n(w[3]), Rdev: rdev, Diskseq: n(w[5])}
}

// The client sends the daemon's read-only grammar byte for byte (control.rs, text.rs):
// every valid shared vector is sent as written, every refused one it can express is
// refused before the socket, and so is every refused key and volume.
func TestReadonlyClientMatchesDaemonGrammar(t *testing.T) {
	data, err := os.ReadFile("testdata/control-text-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	type vector struct {
		Value string
		Valid bool
	}
	var vectors struct {
		IDs      []vector `json:"ids"`
		Keys     []vector `json:"readonly_keys"`
		Commands []vector `json:"readonly_commands"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Keys) == 0 || len(vectors.Commands) == 0 {
		t.Fatal("shared read-only vectors missing")
	}
	ctx := context.Background()
	lines := make(chan string, 256)
	attach := ControlSocket{Path: controlServer(t, 0, "ok /dev/ublkb5", lines)}
	info := ControlSocket{Path: controlServer(t, 0, "ok none", lines)}
	detach := ControlSocket{Path: controlServer(t, 0, "ok absent", lines)}
	expect := func(what string, err error, valid bool, want string) {
		t.Helper()
		if valid {
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if got := <-lines; got != want {
				t.Fatalf("%s: sent %q, want %q", what, got, want)
			}
		} else if err == nil {
			t.Fatalf("%s: a command the daemon refuses was sent", what)
		}
		if len(lines) != 0 {
			t.Fatalf("%s: unexpected command %q", what, <-lines)
		}
	}
	valid := 0
	for _, v := range vectors.Commands {
		f := strings.Fields(v.Value)
		want := strings.TrimSuffix(v.Value, "\n")
		switch {
		case f[0] == "attach-readonly" && (len(f) == 8 || len(f) == 9):
			key := ""
			if len(f) == 9 {
				key = f[8]
			}
			_, err = attach.AttachReadonly(ctx, wordsIdentity(f[1], f[2:8]), key)
		case f[0] == "readonly-device-info" && len(f) == 3:
			rdev, perr := parseDeviceNumber(f[2])
			if perr != nil {
				continue // the client takes a parsed device number
			}
			_, err = info.ReadonlyDeviceInfo(ctx, f[1], rdev)
		case f[0] == "detach-readonly" && len(f) == 8:
			err = detach.DetachReadonly(ctx, wordsIdentity(f[1], f[2:8]))
		default:
			continue // the client has no way to send a missing or extra operand
		}
		if v.Valid {
			valid++
		}
		expect(want, err, v.Valid, want)
	}
	if valid != 3 {
		t.Fatalf("exercised %d valid read-only commands, want 3", valid)
	}
	for _, v := range vectors.Keys {
		_, err := attach.AttachReadonly(ctx, roWire(), v.Value)
		expect("key "+strconv.Quote(v.Value), err, v.Valid, "attach-readonly v "+roIdentity+" "+v.Value)
	}
	for _, v := range vectors.IDs {
		id := roWire()
		id.Volume = v.Value
		valid := v.Valid
		_, err := attach.AttachReadonly(ctx, id, roKey)
		expect("attach id "+strconv.Quote(v.Value), err, valid, "attach-readonly "+v.Value+" "+roIdentity+" "+roKey)
		_, err = info.ReadonlyDeviceInfo(ctx, v.Value, deviceNumber{259, 83})
		expect("info id "+strconv.Quote(v.Value), err, valid, "readonly-device-info "+v.Value+" 259:83")
		err = detach.DetachReadonly(ctx, id)
		expect("detach id "+strconv.Quote(v.Value), err, valid, "detach-readonly "+v.Value+" "+roIdentity)
	}
	// Each lifetime operand is validated before sending, like detach-device.
	for _, field := range []string{"boot", "instance", "generation", "first-epoch", "rdev", "diskseq"} {
		id := roWire()
		switch field {
		case "boot":
			id.BootUUID = strings.ToUpper(id.BootUUID)
		case "instance":
			id.Instance = 0
		case "generation":
			id.Generation = 0
		case "first-epoch":
			id.FirstEpoch = 0
		case "rdev":
			id.Rdev = deviceNumber{}
		case "diskseq":
			id.Diskseq = 0
		}
		_, err := attach.AttachReadonly(ctx, id, roKey)
		expect("attach "+field, err, false, "")
		err = detach.DetachReadonly(ctx, id)
		expect("detach "+field, err, false, "")
	}
	_, err = info.ReadonlyDeviceInfo(ctx, "v", deviceNumber{})
	expect("info zero rdev", err, false, "")
}

// Replies are parsed exactly: anything but the contract's replies is refused, a stale
// reply maps to its sentinel only when it names this volume, every command is sent
// once, and no error carries the key.
func TestReadonlyRepliesAreExact(t *testing.T) {
	ctx := context.Background()
	generic := errors.New("any error")
	run := func(t *testing.T, answer string, call func(ControlSocket) error, want error) {
		t.Helper()
		lines := make(chan string, 4)
		err := call(ControlSocket{Path: controlServer(t, 0, answer, lines)})
		switch {
		case want == nil && err != nil:
			t.Fatalf("%q refused: %v", answer, err)
		case want == generic && (err == nil || errors.Is(err, errStaleAttachment) || errors.Is(err, errStaleDetach) || errors.Is(err, errNoWritableAttachment) || errors.Is(err, errReadonlyBusy)):
			t.Fatalf("%q: got %v, want a plain refusal", answer, err)
		case want != nil && want != generic && !errors.Is(err, want):
			t.Fatalf("%q: got %v, want %v", answer, err, want)
		}
		if err != nil && strings.Contains(err.Error(), roKey) {
			t.Fatalf("%q: the key was echoed: %v", answer, err)
		}
		<-lines
		if len(lines) != 0 {
			t.Fatalf("%q: command resent", answer)
		}
	}
	t.Run("attach-readonly", func(t *testing.T) {
		for answer, want := range map[string]error{
			"ok /dev/ublkb5":                       nil,
			"ok":                                   generic,
			"ok none":                              generic,
			"ok detached":                          generic,
			"ok /dev/ublkb05":                      generic,
			"ok /dev/ublkb5 extra":                 generic,
			"ok /dev/ublkb5 " + roKey:              generic,
			"ok /dev/loop0":                        generic,
			"ok /dev/ublkb5\r":                     generic,
			"error: v: identity: stale attachment": errStaleAttachment,
			"error: w: identity: stale attachment": generic,
			"error: v: identity: invalid attachment identity":          generic,
			"error: v: no writable attachment to serve read-only":      errNoWritableAttachment,
			"error: w: no writable attachment to serve read-only":      generic,
			"error: v: read-only device is starting":                   errReadonlyBusy,
			"error: v: read-only device is stopping":                   errReadonlyBusy,
			"error: v: read-only device is running":                    generic,
			"error: v: limit: 64 read-only devices on this attachment": generic,
			"error: v: invalid attach-readonly arguments " + roKey:     generic,
			"nonsense " + roKey: generic,
		} {
			run(t, answer, func(s ControlSocket) error {
				dev, err := s.AttachReadonly(ctx, roWire(), roKey)
				if err == nil && dev != "/dev/ublkb5" {
					t.Fatalf("device %q", dev)
				}
				return err
			}, want)
		}
	})
	t.Run("readonly-device-info", func(t *testing.T) {
		const running = "ok v running 01234567-89ab-cdef-0123-456789abcdef 7 1 1 259:83 12"
		for answer, want := range map[string]error{
			running:         nil,
			"ok none":       nil,
			"ok":            generic,
			"ok none extra": generic,
			strings.Replace(running, " v ", " w ", 1):                                                                   generic,
			strings.Replace(running, "running", "starting", 1):                                                          generic,
			strings.Replace(running, "running", "stopping", 1):                                                          generic,
			strings.Replace(running, "259:83", "259:84", 1):                                                             generic,
			strings.Replace(running, "259:83", "259:083", 1):                                                            generic,
			strings.Replace(running, "259:83", "/dev/ublkb5 259:83", 1):                                                 generic,
			strings.Replace(running, " 7 1 1 ", " 07 1 1 ", 1):                                                          generic,
			strings.Replace(running, " 7 1 1 ", " 7 0 1 ", 1):                                                           generic,
			strings.Replace(running, " 7 1 1 ", " 7 1 0 ", 1):                                                           generic,
			strings.Replace(running, " 12", " 0", 1):                                                                    generic,
			strings.Replace(running, " 12", " 18446744073709551616", 1):                                                 generic,
			strings.Replace(running, "01234567-89ab", "01234567-89AB", 1):                                               generic,
			strings.Replace(running, "01234567-89ab-cdef-0123-456789abcdef", "00000000-0000-0000-0000-000000000000", 1): generic,
			running + " extra":                                 generic,
			running + " ":                                      generic,
			"error: v: read-only device is starting":           errReadonlyBusy,
			"error: v: read-only device is stopping":           errReadonlyBusy,
			"error: w: read-only device is starting":           generic,
			"error: v: invalid readonly-device-info arguments": generic,
		} {
			run(t, answer, func(s ControlSocket) error {
				id, err := s.ReadonlyDeviceInfo(ctx, "v", deviceNumber{259, 83})
				if err != nil {
					return err
				}
				if answer == "ok none" {
					if id != (DeviceIdentity{}) {
						t.Fatalf("absent reported as %+v", id)
					}
					return nil
				}
				want := roWire()
				want.Device = ""
				if id != want {
					t.Fatalf("identity %+v, want %+v", id, want)
				}
				return nil
			}, want)
		}
	})
	t.Run("detach-readonly", func(t *testing.T) {
		for answer, want := range map[string]error{
			"ok detached":                          nil,
			"ok absent":                            nil,
			"ok":                                   generic,
			"ok none":                              generic,
			"ok /dev/ublkb5":                       generic,
			"ok detached extra":                    generic,
			"ok absent ":                           generic,
			"error: v: identity: stale attachment": errStaleDetach,
			"error: w: identity: stale attachment": generic,
			"error: v: the device did not stop within 30 s": generic,
		} {
			run(t, answer, func(s ControlSocket) error { return s.DetachReadonly(ctx, roWire()) }, want)
		}
	})
}

func roRecord() readonlyDevice {
	return readonlyDevice{State: readonlyCreated, Key: roKey, Rdev: "259:84", Diskseq: 41, Size: 1 << 30, LogicalBlockSize: 4096,
		BootID: "01234567-89ab-cdef-0123-456789abcdef", DaemonInstance: 7, AttachGeneration: 1, FirstEpoch: 1}
}

func roObservation() readonlyObservation {
	return readonlyObservation{
		rdev: deviceNumber{259, 84}, diskseq: 41,
		state: blockState{readOnly: 1, size: 1 << 30, logicalBlockSize: 4096},
		daemon: DeviceIdentity{Volume: "v", State: "running", BootUUID: "01234567-89ab-cdef-0123-456789abcdef",
			Instance: 7, Generation: 1, FirstEpoch: 1, Rdev: deviceNumber{259, 84}, Diskseq: 41},
	}
}

// R5: each field the check compares fails it alone. Each case changes the one input
// only its own comparison reads, so removing that comparison makes the case pass.
func TestCheckReadonlyDevice(t *testing.T) {
	volume := blockState{size: 1 << 30, logicalBlockSize: 4096}
	if err := checkReadonlyDevice(roRecord(), roWire(), volume, roObservation()); err != nil {
		t.Fatalf("matching device refused: %v", err)
	}
	for name, change := range map[string]func(*readonlyDevice, *DeviceIdentity, *blockState, *readonlyObservation){
		"record intent": func(r *readonlyDevice, _ *DeviceIdentity, _ *blockState, _ *readonlyObservation) {
			r.State = readonlyIntent
		},
		"record clearing": func(r *readonlyDevice, _ *DeviceIdentity, _ *blockState, _ *readonlyObservation) {
			r.State = readonlyClearing
		},
		"attachment incomplete": func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) { a.Diskseq = 0 },
		"attachment stopping": func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) {
			a.State = "stopping"
		},
		// A non-canonical record number reads as the zero number; the observation and the
		// daemon report zero too, so only the record-number guard refuses it.
		"record rdev invalid": func(r *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			r.Rdev, o.rdev, o.daemon.Rdev = "0259:84", deviceNumber{}, deviceNumber{}
		},
		"record rdev zero": func(r *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			r.Rdev, o.rdev, o.daemon.Rdev = "0:0", deviceNumber{}, deviceNumber{}
		},
		"record is the writable": func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) {
			a.Rdev = deviceNumber{259, 84}
		},
		"attachment boot": func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) {
			a.BootUUID = "11234567-89ab-cdef-0123-456789abcdef"
		},
		"attachment instance":    func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) { a.Instance++ },
		"attachment generation":  func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) { a.Generation++ },
		"attachment first epoch": func(_ *readonlyDevice, a *DeviceIdentity, _ *blockState, _ *readonlyObservation) { a.FirstEpoch++ },
		"live rdev":              func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) { o.rdev.Minor++ },
		"live diskseq":           func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) { o.diskseq++ },
		"no diskseq": func(r *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			r.Diskseq, o.diskseq, o.daemon.Diskseq = 0, 0, 0
		},
		"writable at the kernel": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.state.readOnly = 0
		},
		"read-only flag not 1": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.state.readOnly = 2
		},
		"size against record": func(_ *readonlyDevice, _ *DeviceIdentity, v *blockState, o *readonlyObservation) {
			o.state.size, v.size = 1<<29, 1<<29
		},
		"size against volume": func(_ *readonlyDevice, _ *DeviceIdentity, v *blockState, _ *readonlyObservation) { v.size = 1 << 29 },
		"no size": func(r *readonlyDevice, _ *DeviceIdentity, v *blockState, o *readonlyObservation) {
			r.Size, v.size, o.state.size = 0, 0, 0
		},
		"block size against record": func(_ *readonlyDevice, _ *DeviceIdentity, v *blockState, o *readonlyObservation) {
			o.state.logicalBlockSize, v.logicalBlockSize = 512, 512
		},
		"block size against volume": func(_ *readonlyDevice, _ *DeviceIdentity, v *blockState, _ *readonlyObservation) {
			v.logicalBlockSize = 512
		},
		"no block size": func(r *readonlyDevice, _ *DeviceIdentity, v *blockState, o *readonlyObservation) {
			r.LogicalBlockSize, v.logicalBlockSize, o.state.logicalBlockSize = 0, 0, 0
		},
		"daemon volume": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.Volume = "w"
		},
		"daemon absent": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon = DeviceIdentity{}
		},
		"daemon state": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.State = "stopping"
		},
		"daemon boot": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.BootUUID = "11234567-89ab-cdef-0123-456789abcdef"
		},
		"daemon instance": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) { o.daemon.Instance++ },
		"daemon generation": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.Generation++
		},
		"daemon first epoch": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.FirstEpoch++
		},
		"daemon rdev": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) {
			o.daemon.Rdev.Minor++
		},
		"daemon diskseq": func(_ *readonlyDevice, _ *DeviceIdentity, _ *blockState, o *readonlyObservation) { o.daemon.Diskseq++ },
	} {
		t.Run(name, func(t *testing.T) {
			r, a, v, o := roRecord(), roWire(), volume, roObservation()
			change(&r, &a, &v, &o)
			if err := checkReadonlyDevice(r, a, v, o); err == nil {
				t.Fatal("mismatch accepted")
			}
		})
	}
}

type roOpenDevice struct {
	fixtureOpenDevice
	state blockState
	err   error
}

func (d *roOpenDevice) blockState() (blockState, error) { return d.state, d.err }

// The pin sampler reads the held descriptor only, and refuses a descriptor that no
// longer is the pinned block device or cannot report its state. Each refusal fails its
// one guard: the descriptor otherwise reports the pinned device.
func TestObserveReadonlySamplesTheHeldDevice(t *testing.T) {
	fs := newFixtureDeviceFS()
	fs.opened = deviceStat{mode: os.ModeDevice, rdev: deviceNumber{259, 84}}
	fs.seq = 41
	state := blockState{readOnly: 1, size: 1 << 30, logicalBlockSize: 4096}
	daemon := roObservation().daemon
	pin := &devicePin{path: "/dev/ublkb5", rdev: deviceNumber{259, 84}, fd: &roOpenDevice{fixtureOpenDevice: fixtureOpenDevice{fs: fs}, state: state}}
	got, err := pin.observeReadonly(daemon)
	if err != nil || got != roObservation() {
		t.Fatalf("observation %+v %v", got, err)
	}
	if err := checkReadonlyDevice(roRecord(), roWire(), blockState{size: 1 << 30, logicalBlockSize: 4096}, got); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*fixtureDeviceFS, **devicePin){
		"other device": func(_ *fixtureDeviceFS, p **devicePin) { (*p).rdev = deviceNumber{259, 85} },
		"no state": func(fs *fixtureDeviceFS, p **devicePin) {
			(*p).fd = &fixtureOpenDevice{fs: fs}
		},
		"state error": func(_ *fixtureDeviceFS, p **devicePin) { (*p).fd.(*roOpenDevice).err = errors.New("ioctl") },
		"not a block device": func(fs *fixtureDeviceFS, _ **devicePin) {
			fs.opened.mode = os.ModeDevice | os.ModeCharDevice
		},
		"fstat error":   func(fs *fixtureDeviceFS, _ **devicePin) { fs.statErr = errors.New("fstat") },
		"diskseq error": func(fs *fixtureDeviceFS, _ **devicePin) { fs.seqErr = errors.New("ioctl") },
		"no pin":        func(_ *fixtureDeviceFS, p **devicePin) { *p = nil },
	} {
		t.Run(name, func(t *testing.T) {
			fs := newFixtureDeviceFS()
			fs.opened = deviceStat{mode: os.ModeDevice, rdev: deviceNumber{259, 84}}
			fs.seq = 41
			p := &devicePin{path: "/dev/ublkb5", rdev: deviceNumber{259, 84}, fd: &roOpenDevice{fixtureOpenDevice: fixtureOpenDevice{fs: fs}, state: state}}
			change(fs, &p)
			if _, err := p.observeReadonly(daemon); err == nil {
				t.Fatal("observed")
			}
		})
	}
}
