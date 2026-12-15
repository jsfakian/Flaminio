//go:build linux

package csi

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Readonly raw block (issue 79, docs/issues/79/readonly-block, unit RB4): the node
// lifecycle of a readonly block publication's own read-only ublk device, on the seam
// harness (node_ownership_test.go: the real durable store and leaf files, a simulated
// kernel, and a simulated daemon that keys read-only devices by (attachment identity,
// key) as the data plane does). Each test fails with its rule disabled.

const roVolume = "pvc-ro"

// newReadonlyBlockHarness stages a block volume of mode, with pod-1's target mapped.
func newReadonlyBlockHarness(t *testing.T, mode csi.VolumeCapability_AccessMode_Mode) (*seamHarness, testVolume, *csi.VolumeCapability) {
	t.Helper()
	s := newSeamHarness(t)
	vc := blockCap()
	vc.AccessMode.Mode = mode
	if _, err := s.ctrl.CreateVolume(s.ctx, &csi.CreateVolumeRequest{Name: roVolume, VolumeCapabilities: []*csi.VolumeCapability{vc}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: roVolume, NodeId: "a", VolumeCapability: vc}); err != nil {
		t.Fatal(err)
	}
	v := s.mapVolume(roVolume, true, "pod-1")
	_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: roVolume, StagingTargetPath: v.stage, VolumeCapability: vc})
	wantCode(t, "stage", err, codes.OK)
	return s, v, vc
}

const multiWriter = csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER

// readonlyEvents keeps the read-only device calls of a log.
func readonlyEvents(events []string) []string {
	var out []string
	for _, e := range events {
		switch strings.TrimSuffix(e, "!") {
		case "dp.attach-ro", "dp.ro-info", "dp.detach-ro", "ops.device-path":
			out = append(out, e)
		}
	}
	return out
}

// served reports whether the daemon serves a read-only device of the volume with d's
// number and disk sequence.
func (s *seamHarness) served(d *readonlyDevice) bool {
	return d != nil && slices.ContainsFunc(s.daemon.readonlyDevices(roVolume), func(id DeviceIdentity) bool {
		return id.Rdev.String() == d.Rdev && id.Diskseq == d.Diskseq
	})
}

// checkReadonlyBound: target's record is ready with its created read-only device, which
// the daemon serves over the stage's attachment and the kernel binds at target; the
// volume's writable device is never bound there.
func checkReadonlyBound(t *testing.T, s *seamHarness, v testVolume, target string) ownerRecord {
	t.Helper()
	rec, found := s.owner(target)
	stage, _ := s.owner(v.stage)
	d := rec.ReadonlyDevice
	if !found || rec.Phase != phaseReady || !rec.Readonly || d == nil || d.State != readonlyCreated {
		t.Fatalf("readonly publication record %+v %+v", rec, d)
	}
	ev, mounted := s.kernel.mounts[target]
	if !mounted || ev.Stat.Rdev.String() != d.Rdev || ev.Diskseq != d.Diskseq || d.Rdev == *stage.DeviceRdev {
		t.Fatalf("target binds %v (seq %d), record %s (seq %d), volume %s", ev.Stat.Rdev, ev.Diskseq, d.Rdev, d.Diskseq, *stage.DeviceRdev)
	}
	if !slices.Contains(ev.Entry.Options, "ro") || d.AttachGeneration != *stage.AttachGeneration || d.DaemonInstance != *stage.DaemonInstance || !s.served(d) {
		t.Fatalf("readonly device %+v not served over the stage's attachment, or bound writable: %v", d, ev.Entry.Options)
	}
	return rec
}

// R1, R2, R13: every supported mode x readonly request. An effectively readonly block
// publication binds its own read-only device, served over the stage's attachment with no
// attach, detach or generation change; an exact retry rechecks it live and creates or
// binds nothing; the other readonly state at the same target is AlreadyExists; unpublish
// tears it down. A writable one binds the volume device and asks for no read-only device.
func TestReadonlyBlockPublishMatrix(t *testing.T) {
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, multiWriter,
	} {
		for _, readonly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/readonly=%v", mode, readonly), func(t *testing.T) {
				s, v, vc := newReadonlyBlockHarness(t, mode)
				reader := mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
				effective := readonly || reader
				entry, attaches, detaches, generation := *s.daemon.entries[v.id], s.daemon.attaches, s.daemon.detaches, s.daemon.generation
				wantCode(t, "publish", s.publishAt(v, v.target, vc, readonly), codes.OK)
				if effective {
					checkReadonlyBound(t, s, v, v.target)
				} else if rec, _ := s.owner(v.target); rec.ReadonlyDevice != nil || s.kernel.mounts[v.target].Stat.Rdev != entry.id.Rdev ||
					len(readonlyEvents(s.p.events)) != 0 || len(s.daemon.readonly) != 0 {
					t.Fatalf("writable block publication %+v events %v", rec, readonlyEvents(s.p.events))
				}
				if s.sops.readonly[len(s.sops.readonly)-1] != effective || s.daemon.roCreates != btoi(effective) {
					t.Fatalf("primitive readonly %v, %d devices created", s.sops.readonly, s.daemon.roCreates)
				}
				// R2: the volume attachment is left as it is.
				if *s.daemon.entries[v.id] != entry || s.daemon.attaches != attaches || s.daemon.detaches != detaches || s.daemon.generation != generation {
					t.Fatalf("serving a readonly device changed the attachment: %+v", s.daemon.entries[v.id])
				}
				m, binds := s.mark(), s.kernel.binds
				wantCode(t, "exact retry", s.publishAt(v, v.target, vc, readonly), codes.OK)
				ro := readonlyEvents(s.since(m))
				if s.kernel.binds != binds || s.daemon.roCreates != btoi(effective) || slices.Contains(ro, "dp.attach-ro") ||
					effective != slices.Contains(ro, "dp.ro-info") {
					t.Fatalf("retry events %v binds %d", s.since(m), s.kernel.binds-binds)
				}
				if !reader {
					wantCode(t, "other readonly state", s.publishAt(v, v.target, vc, !readonly), codes.AlreadyExists)
				}
				wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
				if _, found := s.owner(v.target); found || len(s.daemon.readonly) != 0 || len(s.kernel.blocks) != 0 {
					t.Fatalf("after unpublish: record %v devices %v", found, s.daemon.readonlyDevices(v.id))
				}
				wantCode(t, "unstage", s.unstage(v), codes.OK)
				s.checkNoLeakedPins()
			})
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// R1: two readonly publications sharing the stage operation (mode 7) get distinct keys
// and distinct devices from the daemon's (attachment, key) registry; a writable one keeps
// the volume device; unpublishing one leaves the other bound. A new key already live for
// another publication of the volume is refused before the daemon is asked.
func TestTwoReadonlyPublicationsTwoDevices(t *testing.T) {
	s, v, vc := newReadonlyBlockHarness(t, multiWriter)
	second, writer := s.target(v.id, "pod-2", true), s.target(v.id, "pod-3", true)
	wantCode(t, "writable", s.publishAt(v, writer, vc, false), codes.OK)
	wantCode(t, "first readonly", s.publishAt(v, v.target, vc, true), codes.OK)
	wantCode(t, "second readonly", s.publishAt(v, second, vc, true), codes.OK)
	stage, _ := s.owner(v.stage)
	a, b := checkReadonlyBound(t, s, v, v.target), checkReadonlyBound(t, s, v, second)
	if a.Operation != stage.Operation || b.Operation != stage.Operation {
		t.Fatal("readonly publications do not share the stage operation")
	}
	if a.ReadonlyDevice.Key == b.ReadonlyDevice.Key || a.ReadonlyDevice.Rdev == b.ReadonlyDevice.Rdev || s.daemon.roCreates != 2 ||
		len(s.daemon.readonlyDevices(v.id)) != 2 {
		t.Fatalf("two readonly publications share a key or device: %+v %+v", a.ReadonlyDevice, b.ReadonlyDevice)
	}
	if w, _ := s.owner(writer); w.ReadonlyDevice != nil || s.kernel.mounts[writer].Stat.Rdev.String() != *stage.DeviceRdev {
		t.Fatalf("writable publication %+v", w)
	}

	wantCode(t, "unpublish first", s.unpublish(v, v.target), codes.OK)
	if s.served(a.ReadonlyDevice) || !s.served(b.ReadonlyDevice) {
		t.Fatal("unpublishing one readonly publication did not tear down exactly its own device")
	}
	checkReadonlyBound(t, s, v, second)
	wantCode(t, "second retry", s.publishAt(v, second, vc, true), codes.OK)

	t.Run("live key refused", func(t *testing.T) {
		k := b.ReadonlyDevice.Key
		s.node.lifecycle.newOperation = func() (string, error) {
			return k[0:8] + "-" + k[8:12] + "-" + k[12:16] + "-" + k[16:20] + "-" + k[20:], nil
		}
		third := s.target(v.id, "pod-4", true)
		m := s.mark()
		wantCode(t, "colliding key", s.publishAt(v, third, vc, true), codes.Internal)
		if rec, _ := s.owner(third); rec.ReadonlyDevice != nil || len(readonlyEvents(s.since(m))) != 0 || s.daemon.roCreates != 2 {
			t.Fatalf("a live key was recorded or sent: %+v events %v", rec.ReadonlyDevice, s.since(m))
		}
	})
}

// R5, R6: no facility, no writable attachment, a stale attachment, a busy device, and
// every R5 field each refuse with FailedPrecondition and no bind; a check failing after
// the bind rolls it back. Nothing is exposed and no identity that failed is recorded.
func TestReadonlyBlockFailClosed(t *testing.T) {
	blocks := func(s *seamHarness, f func(*fakeBlock)) func() {
		return func() {
			for p, b := range s.kernel.blocks {
				f(&b)
				s.kernel.blocks[p] = b
			}
		}
	}
	daemon := func(s *seamHarness, f func(*DeviceIdentity)) func() {
		return func() {
			for _, r := range s.daemon.readonly {
				f(&r.id)
			}
		}
	}
	for name, c := range map[string]struct {
		arm         func(*seamHarness)
		afterBind   bool // the check fails only after the bind, which is rolled back
		wantCreated bool
	}{
		"no facility":      {arm: func(s *seamHarness) { s.daemon.roRefuse = controlError("unknown command") }},
		"no writable":      {arm: func(s *seamHarness) { s.daemon.roRefuse = errNoWritableAttachment }},
		"stale attachment": {arm: func(s *seamHarness) { s.daemon.roRefuse = errStaleAttachment }},
		"busy":             {arm: func(s *seamHarness) { s.daemon.roRefuse = errReadonlyBusy }},
		"daemon holds none": {arm: func(s *seamHarness) {
			s.p.hooks["dp.ro-info"] = func() { s.daemon.readonly = map[string]*fakeReadonly{} }
		}},
		"not read-only": {arm: func(s *seamHarness) {
			s.p.hooks["ops.pin-device"] = blocks(s, func(b *fakeBlock) { b.state.readOnly = 0 })
		}},
		"size": {arm: func(s *seamHarness) {
			s.p.hooks["ops.pin-device"] = blocks(s, func(b *fakeBlock) { b.state.size = 2 << 30 })
		}},
		"logical block size": {arm: func(s *seamHarness) {
			s.p.hooks["ops.pin-device"] = blocks(s, func(b *fakeBlock) { b.state.logicalBlockSize = 512 })
		}},
		"volume geometry": {arm: func(s *seamHarness) { s.p.hooks["dp.attach-ro"] = func() { s.kernel.volumeState.size = 2 << 30 } }},
		"disk sequence":   {arm: func(s *seamHarness) { s.p.hooks["ops.pin-device"] = blocks(s, func(b *fakeBlock) { b.seq = 7 }) }},
		"daemon boot": {arm: func(s *seamHarness) {
			s.p.hooks["dp.ro-info"] = daemon(s, func(id *DeviceIdentity) { id.BootUUID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" })
		}},
		"daemon instance": {arm: func(s *seamHarness) {
			s.p.hooks["dp.ro-info"] = daemon(s, func(id *DeviceIdentity) { id.Instance = 9 })
		}},
		"daemon generation": {arm: func(s *seamHarness) {
			s.p.hooks["dp.ro-info"] = daemon(s, func(id *DeviceIdentity) { id.Generation = 9 })
		}},
		"daemon first epoch": {arm: func(s *seamHarness) {
			s.p.hooks["dp.ro-info"] = daemon(s, func(id *DeviceIdentity) { id.FirstEpoch = 99 })
		}},
		"daemon disk sequence": {arm: func(s *seamHarness) { s.p.hooks["dp.ro-info"] = daemon(s, func(id *DeviceIdentity) { id.Diskseq = 7 }) }},
		"changed after the bind": {afterBind: true, wantCreated: true, arm: func(s *seamHarness) {
			n := 0
			s.p.hooks["dp.ro-info"] = func() {
				if n++; n == 2 {
					daemon(s, func(id *DeviceIdentity) { id.Generation = 9 })()
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, vc := newReadonlyBlockHarness(t, multiWriter)
			c.arm(s)
			err := s.publishAt(v, v.target, vc, true)
			wantCode(t, "publish", err, codes.FailedPrecondition)
			rec, _ := s.owner(v.target)
			if _, mounted := s.kernel.mounts[v.target]; mounted || s.kernel.binds != btoi(c.afterBind) || rec.Phase == phaseReady || rec.MountID != 0 {
				t.Fatalf("refusal exposed the device: binds %d record %+v: %v", s.kernel.binds, rec, err)
			}
			if d := rec.ReadonlyDevice; d == nil || (d.State == readonlyCreated) != c.wantCreated {
				t.Fatalf("recorded readonly device %+v", d)
			}
			if msg := status.Convert(err).Message(); c.afterBind != strings.Contains(msg, "its bind was rolled back") {
				t.Fatalf("message %q", msg)
			}
			s.checkNoLeakedPins()
		})
	}
}

// R7, R9, R10: a crash at every boundary, then a restart from the durable store. The
// retry re-creates idempotently by the recorded key (one device), finds a created device
// by its recorded identity only (never by key), and a ready device survives the restart.
// Another boot's record, or an intent, is retired with no daemon call.
func TestReadonlyBlockCrashWindows(t *testing.T) {
	for name, c := range map[string]struct {
		fault seamFault
		code  codes.Code
		state readonlyDeviceState // recorded at the crash ("" for none)
	}{
		"before the key is durable":      {seamFault{event: "state.readonly:intent", nth: 1}, codes.Internal, ""},
		"after the key, before the ask":  {seamFault{event: "dp.attach-ro", nth: 1}, codes.FailedPrecondition, readonlyIntent},
		"device made, reply lost":        {seamFault{event: "dp.attach-ro", nth: 1, after: true}, codes.FailedPrecondition, readonlyIntent},
		"before the identity is durable": {seamFault{event: "state.readonly:created", nth: 1}, codes.Internal, readonlyIntent},
		"identity durable, before bind":  {seamFault{event: "ops.bind", nth: 1}, codes.Internal, readonlyCreated},
		"bound, before ready":            {seamFault{event: "state.replace:ready", nth: 1}, codes.Internal, readonlyCreated},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, vc := newReadonlyBlockHarness(t, multiWriter)
			s.arm(c.fault)
			wantCode(t, "publish", s.publishAt(v, v.target, vc, true), c.code)
			rec, _ := s.owner(v.target)
			if d := rec.ReadonlyDevice; c.state == "" && d != nil || c.state != "" && (d == nil || d.State != c.state) {
				t.Fatalf("at the crash: %+v", d)
			}
			s.crash()
			m := s.mark()
			wantCode(t, "publish after restart", s.publishAt(v, v.target, vc, true), codes.OK)
			after := checkReadonlyBound(t, s, v, v.target)
			if c.state != "" && after.ReadonlyDevice.Key != rec.ReadonlyDevice.Key {
				t.Fatal("the recorded key was not resumed")
			}
			if s.daemon.roCreates != 1 || len(s.daemon.readonlyDevices(v.id)) != 1 {
				t.Fatalf("%d devices created, %d served", s.daemon.roCreates, len(s.daemon.readonlyDevices(v.id)))
			}
			if c.state == readonlyCreated && slices.Contains(s.since(m), "dp.attach-ro") {
				t.Fatalf("a created device was asked for again by key: %v", s.since(m))
			}
			// A ready device survives a restart: found by identity, nothing created or bound.
			s.crash()
			m, binds := s.mark(), s.kernel.binds
			wantCode(t, "ready after restart", s.publishAt(v, v.target, vc, true), codes.OK)
			if got := readonlyEvents(s.since(m)); s.kernel.binds != binds || !slices.Equal(got, []string{"ops.device-path", "dp.ro-info"}) {
				t.Fatalf("ready retry after restart: %v binds %d", got, s.kernel.binds-binds)
			}
			wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
			if len(s.daemon.readonly) != 0 {
				t.Fatal("device left after unpublish")
			}
			s.checkNoLeakedPins()
		})
	}
	t.Run("another boot's records retire with no daemon call", func(t *testing.T) {
		s, v, vc := newReadonlyBlockHarness(t, multiWriter)
		second := s.target(v.id, "pod-2", true)
		wantCode(t, "ready", s.publishAt(v, v.target, vc, true), codes.OK)
		s.arm(seamFault{event: "dp.attach-ro", nth: 1})
		wantCode(t, "intent", s.publishAt(v, second, vc, true), codes.FailedPrecondition)
		s.kernel.mounts = map[string]mountEvidence{} // a reboot takes every mount
		s.reboot()
		m := s.mark()
		wantCode(t, "unpublish ready", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unpublish intent", s.unpublish(v, second), codes.OK)
		if got := readonlyEvents(s.since(m)); len(got) != 0 {
			t.Fatalf("previous boot's readonly devices reached the daemon: %v", got)
		}
		for _, p := range []string{v.target, second} {
			if _, found := s.owner(p); found {
				t.Fatalf("%s not retired", p)
			}
		}
	})
	t.Run("an intent retires with no daemon call", func(t *testing.T) {
		s, v, vc := newReadonlyBlockHarness(t, multiWriter)
		s.arm(seamFault{event: "dp.attach-ro", nth: 1})
		wantCode(t, "intent", s.publishAt(v, v.target, vc, true), codes.FailedPrecondition)
		m := s.mark()
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		if _, found := s.owner(v.target); found || len(readonlyEvents(s.since(m))) != 0 {
			t.Fatalf("intent retirement: found %v events %v", found, s.since(m))
		}
	})
}

// R8, R10: an exact retry of a ready readonly publication passes R5 live; a changed or
// absent device is FailedPrecondition, with nothing repaired, created or rebound and the
// recorded identity unchanged; a daemon that cannot answer for it is not a change (busy
// is FailedPrecondition, a transport failure Unavailable); the other readonly state is
// AlreadyExists.
func TestReadonlyBlockRetries(t *testing.T) {
	type retry struct {
		change  func(*seamHarness)
		code    codes.Code
		changed bool // answered as a changed device (R8)
	}
	changed := func(f func(*seamHarness)) retry { return retry{f, codes.FailedPrecondition, true} }
	for name, c := range map[string]retry{
		"device gone": changed(func(s *seamHarness) {
			for k := range s.daemon.readonly {
				s.daemon.removeReadonly(k)
			}
		}),
		"another device at the number": changed(func(s *seamHarness) {
			for _, r := range s.daemon.readonly {
				r.id.Diskseq += 100
				b := s.kernel.blocks[r.id.Device]
				b.seq = r.id.Diskseq
				s.kernel.blocks[r.id.Device] = b
			}
		}),
		"writable at the kernel": changed(func(s *seamHarness) {
			for p, b := range s.kernel.blocks {
				b.state.readOnly = 0
				s.kernel.blocks[p] = b
			}
		}),
		"daemon busy": {change: func(s *seamHarness) { s.daemon.roInfoErr = errReadonlyBusy }, code: codes.FailedPrecondition},
		"daemon unreachable": {change: func(s *seamHarness) { s.daemon.roInfoErr = errors.New("data plane: no answer: EOF") },
			code: codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, vc := newReadonlyBlockHarness(t, multiWriter)
			wantCode(t, "publish", s.publishAt(v, v.target, vc, true), codes.OK)
			before := checkReadonlyBound(t, s, v, v.target)
			c.change(s)
			m, binds, mount := s.mark(), s.kernel.binds, s.kernel.mounts[v.target]
			err := s.publishAt(v, v.target, vc, true)
			wantCode(t, "changed retry", err, c.code)
			if strings.Contains(status.Convert(err).Message(), readonlyChanged) != c.changed {
				t.Fatalf("message %q", status.Convert(err).Message())
			}
			after, _ := s.owner(v.target)
			if s.kernel.binds != binds || s.kernel.mounts[v.target].Entry.ID != mount.Entry.ID || s.daemon.roCreates != 1 ||
				slices.Contains(s.since(m), "dp.attach-ro") || after.Phase != phaseReady || *after.ReadonlyDevice != *before.ReadonlyDevice {
				t.Fatalf("changed device repaired: events %v record %+v", s.since(m), after.ReadonlyDevice)
			}
			s.checkNoLeakedPins()
		})
	}
	t.Run("other readonly state", func(t *testing.T) {
		s, v, vc := newReadonlyBlockHarness(t, multiWriter)
		wantCode(t, "publish", s.publishAt(v, v.target, vc, true), codes.OK)
		wantCode(t, "writable at a readonly target", s.publishAt(v, v.target, vc, false), codes.AlreadyExists)
		checkReadonlyBound(t, s, v, v.target)
	})
	// 79-RB-13: a preparing readonly record retried with another request is not resumed
	// (which would answer AlreadyExists for good): it is retired, its own device torn
	// down, and the new request binds the volume device.
	t.Run("preparing record, other request", func(t *testing.T) {
		s, v, vc := newReadonlyBlockHarness(t, multiWriter)
		s.arm(seamFault{event: "ops.bind", nth: 1})
		wantCode(t, "readonly publish", s.publishAt(v, v.target, vc, true), codes.Internal)
		old, _ := s.owner(v.target)
		if old.Phase != phasePreparing || old.ReadonlyDevice == nil || !s.served(old.ReadonlyDevice) {
			t.Fatalf("preparing record %+v", old)
		}
		m := s.mark()
		wantCode(t, "writable publish", s.publishAt(v, v.target, vc, false), codes.OK)
		ev := s.since(m)
		if i, j := slices.Index(ev, "dp.detach-ro"), slices.Index(ev, "ops.bind"); i < 0 || j < i || s.served(old.ReadonlyDevice) {
			t.Fatalf("the old readonly device was not torn down before the bind: %v", ev)
		}
		rec, _ := s.owner(v.target)
		if rec.Phase != phaseReady || rec.Readonly || rec.ReadonlyDevice != nil || s.kernel.mounts[v.target].Stat.Rdev != s.daemon.entries[v.id].id.Rdev ||
			s.sops.readonly[len(s.sops.readonly)-1] {
			t.Fatalf("writable publication %+v", rec)
		}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		s.checkNoLeakedPins()
	})
}

// A sibling publication retires a resumable readonly record of the stage that owns
// nothing (kubelet sends no NodeUnpublishVolume after a final NodePublishVolume error),
// tearing down its own read-only device first (R11).
func TestSiblingPublicationRetiresResumableReadonly(t *testing.T) {
	for _, readonly := range []bool{false, true} {
		t.Run(fmt.Sprintf("sibling readonly=%v", readonly), func(t *testing.T) {
			s, v, vc := newReadonlyBlockHarness(t, multiWriter)
			sibling := s.target(v.id, "pod-2", true)
			s.arm(seamFault{event: "ops.bind", nth: 1})
			wantCode(t, "publish", s.publishAt(v, v.target, vc, true), codes.Internal)
			rec, _ := s.owner(v.target)
			if rec.Phase != phasePreparing || rec.ReadonlyDevice == nil || !s.served(rec.ReadonlyDevice) {
				t.Fatalf("resumable record %+v", rec)
			}
			m := s.mark()
			wantCode(t, "sibling", s.publishAt(v, sibling, vc, readonly), codes.OK)
			if _, found := s.owner(v.target); found || s.served(rec.ReadonlyDevice) {
				t.Fatal("the resumable sibling or its device was kept")
			}
			ev := s.since(m)
			if i, j := slices.Index(ev, "dp.detach-ro"), slices.Index(ev, "ops.bind"); i < 0 || j < i {
				t.Fatalf("the sibling's device was not detached before the new bind: %v", ev)
			}
			if readonly {
				checkReadonlyBound(t, s, v, sibling)
			}
		})
	}
}

// R11, R12: unpublish unmounts, records clearing, tears the device down by its own
// identity and verifies it gone before the record retires; a device an opener holds is
// deferred with state kept, a retry finishes it; a device of another lifetime at the
// number is left untouched; a busy unmount never reaches the device; every step can be
// interrupted and retried.
func TestReadonlyBlockUnpublish(t *testing.T) {
	publish := func(t *testing.T) (*seamHarness, testVolume, ownerRecord) {
		s, v, vc := newReadonlyBlockHarness(t, multiWriter)
		wantCode(t, "publish", s.publishAt(v, v.target, vc, true), codes.OK)
		return s, v, checkReadonlyBound(t, s, v, v.target)
	}
	t.Run("matching", func(t *testing.T) {
		s, v, rec := publish(t)
		m := s.mark()
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		var order []string
		for _, e := range s.since(m) {
			switch e {
			case "ops.unmount", "state.readonly:clearing", "dp.detach-ro", "dp.ro-info", "state.retire":
				order = append(order, e)
			}
		}
		if want := []string{"ops.unmount", "state.readonly:clearing", "dp.detach-ro", "dp.ro-info", "state.retire"}; !slices.Equal(order, want) {
			t.Fatalf("teardown order %v, want %v", order, want)
		}
		if _, found := s.owner(v.target); found || s.served(rec.ReadonlyDevice) || s.daemon.roDetaches != 1 {
			t.Fatal("device or record left")
		}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
	})
	t.Run("deferred", func(t *testing.T) {
		s, v, rec := publish(t)
		for _, r := range s.daemon.readonly {
			r.held = true
		}
		err := s.unpublish(v, v.target)
		wantCode(t, "unpublish held", err, codes.FailedPrecondition)
		kept, found := s.owner(v.target)
		if !strings.Contains(status.Convert(err).Message(), "deferred until its last opener closes") || !found || kept.Phase != phaseRemoving ||
			kept.ReadonlyDevice.State != readonlyClearing || !s.served(rec.ReadonlyDevice) {
			t.Fatalf("deferred teardown: %v record %+v", err, kept.ReadonlyDevice)
		}
		if _, mounted := s.kernel.mounts[v.target]; mounted {
			t.Fatal("bind kept while the device teardown is deferred")
		}
		wantCode(t, "unstage while deferred", s.unstage(v), codes.FailedPrecondition)
		for _, r := range s.daemon.readonly {
			r.held = false
		}
		wantCode(t, "unpublish retry", s.unpublish(v, v.target), codes.OK)
		if _, found := s.owner(v.target); found || s.served(rec.ReadonlyDevice) {
			t.Fatal("retry did not finish the teardown")
		}
	})
	// 79-RB-15: a busy reply to the verification is deferred too; a detach that failed
	// while the device stays is deferred with the detach's own error.
	for name, c := range map[string]struct {
		arm  func(*seamHarness)
		want string
	}{
		"deferred (busy)": {func(s *seamHarness) { s.daemon.roInfoErr = errReadonlyBusy }, ""},
		"deferred, detach reply lost": {func(s *seamHarness) {
			s.daemon.loseReadonlyDetachReply = true
			for _, r := range s.daemon.readonly {
				r.held = true
			}
		}, "(detach: data plane: no answer: EOF)"},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, rec := publish(t)
			c.arm(s)
			err := s.unpublish(v, v.target)
			wantCode(t, "unpublish", err, codes.FailedPrecondition)
			msg := status.Convert(err).Message()
			kept, found := s.owner(v.target)
			if !strings.Contains(msg, "deferred until its last opener closes") || !strings.Contains(msg, c.want) || !found ||
				kept.Phase != phaseRemoving || kept.ReadonlyDevice.State != readonlyClearing {
				t.Fatalf("deferred teardown: %q record %+v", msg, kept.ReadonlyDevice)
			}
			s.daemon.roInfoErr = nil
			for _, r := range s.daemon.readonly {
				r.held = false
			}
			wantCode(t, "unpublish retry", s.unpublish(v, v.target), codes.OK)
			if _, found := s.owner(v.target); found || s.served(rec.ReadonlyDevice) {
				t.Fatal("retry did not finish the teardown")
			}
		})
	}
	t.Run("another lifetime at the number", func(t *testing.T) {
		s, v, _ := publish(t)
		for _, r := range s.daemon.readonly {
			r.id.Generation += 5
		}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		if _, found := s.owner(v.target); found || len(s.daemon.readonly) != 1 || s.daemon.roDetaches != 0 {
			t.Fatalf("another lifetime's device was touched or the record kept: %d devices", len(s.daemon.readonly))
		}
	})
	t.Run("busy unmount", func(t *testing.T) {
		s, v, rec := publish(t)
		s.kernel.busy = true
		m := s.mark()
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		if got := readonlyEvents(s.since(m)); len(got) != 0 || !s.served(rec.ReadonlyDevice) {
			t.Fatalf("device torn down under a mounted bind: %v", got)
		}
		s.kernel.busy = false
		wantCode(t, "unpublish retry", s.unpublish(v, v.target), codes.OK)
	})
	for _, f := range []seamFault{
		{event: "state.readonly:clearing", nth: 1}, {event: "dp.detach-ro", nth: 1}, {event: "dp.detach-ro", nth: 1, after: true},
		{event: "dp.ro-info", nth: 1}, {event: "state.retire", nth: 1},
	} {
		t.Run("interrupted "+f.String(), func(t *testing.T) {
			s, v, rec := publish(t)
			s.arm(f)
			err := s.unpublish(v, v.target)
			kept, found := s.owner(v.target)
			if err == nil && (found || s.served(rec.ReadonlyDevice)) || err != nil && (!found || kept.Phase != phaseRemoving) {
				t.Fatalf("interrupted teardown %v: found %v %+v", err, found, kept.ReadonlyDevice)
			}
			if f.event == "dp.ro-info" { // 79-RB-15: an unverified teardown is Unavailable
				wantCode(t, "unverified", err, codes.Unavailable)
				if !found || kept.ReadonlyDevice.State != readonlyClearing {
					t.Fatalf("unverified teardown did not keep the record: %+v", kept.ReadonlyDevice)
				}
			}
			s.crash()
			wantCode(t, "unpublish after restart", s.unpublish(v, v.target), codes.OK)
			if _, found := s.owner(v.target); found || s.served(rec.ReadonlyDevice) {
				t.Fatal("teardown not finished")
			}
			wantCode(t, "unstage", s.unstage(v), codes.OK)
		})
	}
}

// R13: a reader-only block stage proceeds and attaches the writable device as today,
// exposing nothing; its publications are readonly, each with its own read-only device.
func TestReaderOnlyBlockStage(t *testing.T) {
	s, v, vc := newReadonlyBlockHarness(t, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY)
	stage, _ := s.owner(v.stage)
	if e := s.daemon.entries[v.id]; stage.Phase != phaseReady || !stage.Readonly || stage.ReadonlyDevice != nil || e == nil ||
		e.purpose != purposeNormal || len(s.daemon.readonly) != 0 || s.kernel.binds != 0 {
		t.Fatalf("reader-only block stage %+v entry %+v", stage, e)
	}
	wantCode(t, "publish", s.publishAt(v, v.target, vc, false), codes.OK)
	checkReadonlyBound(t, s, v, v.target)
	wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	if len(s.daemon.entries) != 0 || len(s.daemon.readonly) != 0 {
		t.Fatal("left an attachment or device")
	}
}

// R13, R9: unstage is unchanged: its device-use check scans only the volume device (no
// stacked scan) and makes no read-only device call; a device the daemon made for an
// intent that crashed is reaped by the attachment's own detach.
func TestUnstageNoStackedScan(t *testing.T) {
	s, v, vc := newReadonlyBlockHarness(t, multiWriter)
	wantCode(t, "publish", s.publishAt(v, v.target, vc, true), codes.OK)
	wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
	orphan := s.target(v.id, "pod-2", true)
	s.arm(seamFault{event: "dp.attach-ro", nth: 1, after: true})
	wantCode(t, "intent, device made", s.publishAt(v, orphan, vc, true), codes.FailedPrecondition)
	wantCode(t, "unpublish intent", s.unpublish(v, orphan), codes.OK)
	if len(s.daemon.readonly) != 1 {
		t.Fatalf("want one unrecorded device before unstage, got %d", len(s.daemon.readonly))
	}
	m := s.mark()
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	ev := s.since(m)
	snapshots := 0
	for _, e := range ev {
		if strings.TrimSuffix(e, "!") == "ops.snapshot" {
			snapshots++
		}
	}
	if got := readonlyEvents(ev); len(got) != 0 || snapshots != 1 {
		t.Fatalf("unstage scanned or asked for readonly devices: %v", ev)
	}
	if len(s.daemon.readonly) != 0 || len(s.kernel.blocks) != 0 || len(s.daemon.entries) != 0 {
		t.Fatal("the attachment's detach did not reap its read-only device")
	}
}

// blockDevicePath reads the device's name from sysfs's /sys/dev/block uevent and names
// only a canonical ublk node.
func TestBlockDevicePathNamesUblkNodeFromSysfs(t *testing.T) {
	for name, c := range map[string]struct {
		uevent, want string
	}{
		"ublk":    {"MAJOR=259\nMINOR=4\nDEVNAME=ublkb7\nDEVTYPE=disk\nDISKSEQ=41\n", "/dev/ublkb7"},
		"loop":    {"MAJOR=7\nMINOR=0\nDEVNAME=loop0\n", ""},
		"dotted":  {"DEVNAME=ublkb7/../sda\n", ""},
		"no name": {"MAJOR=259\nMINOR=4\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fs := newFixtureDeviceFS()
			fs.sysfs = []byte(c.uevent)
			path, err := HostMounter{devices: fs, sysfsRoot: "/fixture/sys/class/block"}.blockDevicePath(deviceNumber{259, 4})
			if path != c.want || (err == nil) != (c.want != "") || !slices.Equal(fs.readPaths, []string{"/fixture/sys/dev/block/259:4/uevent"}) {
				t.Fatalf("path %q err %v reads %v", path, err, fs.readPaths)
			}
		})
	}
}
