package csi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Readonly raw block (issue 79, docs/issues/79/readonly-block): a readonly block
// publication binds its own read-only ublk device, which the data plane serves over the
// stage's live writable attachment (R1–R4). The publication's key is durable before the
// daemon is asked (intent) and the device's identity before the bind (created); the live
// device is checked against both before the bind and again before success (R5); and a
// created device is torn down only by that identity, once the bind is gone (clearing,
// R11). A device the daemon made for an intent that never recorded its identity is not
// the plugin's to tear down: it is reaped when its attachment detaches (R9).

// readonlyChanged is the refusal of a recorded device that is not live as recorded (R8).
const readonlyChanged = "readonly device changed; refused, nothing repaired"

func readonlyRefused(err error) error {
	return status.Errorf(codes.FailedPrecondition, "readonly block publication refused before exposure: %v", err)
}

func readonlyChangedError(err error) error {
	return status.Errorf(codes.FailedPrecondition, "%s: %v", readonlyChanged, err)
}

// unobserved is the daemon's failure to answer for a read-only device: no observation,
// so neither a refusal of the device nor a change of it (R8).
type unobserved struct{ error }

func (u unobserved) Unwrap() error { return u.error }

// readonlyUnobservedError answers a recorded device the daemon could not report on: busy
// is a retryable precondition, anything else unavailable; nothing is repaired.
func readonlyUnobservedError(err error) error {
	if errors.Is(err, errReadonlyBusy) {
		return status.Errorf(codes.FailedPrecondition, "readonly device is starting or stopping; nothing repaired, retry: %v", err)
	}
	return status.Errorf(codes.Unavailable, "readonly device check: %v; nothing repaired", err)
}

// resumable: a publish retry resumes, rather than retires, a preparing readonly block
// publication of this boot and of the stage's operation that recorded its readonly device
// and has nothing mounted (R9): an intent by its key, a created device by its identity.
func (l *nodeLifecycle) resumable(q lifecycleRequest, stage, rec ownerRecord, insp MountInspection) bool {
	return rec.Phase == phasePreparing && rec.ReadonlyDevice != nil && rec.BootID == l.bootstrap().bootID &&
		rec.Operation == stage.Operation && q.sameRequest(rec) && !mounted(insp)
}

// readonlyKey chooses a publication's readonly device key: a UUIDv4 from the operation
// ids' crypto/rand path, as 32 lowercase hex (79-RB-6). A key already recorded by another
// publication of the volume is refused before the daemon is asked (R1): the daemon would
// alias the two.
func (l *nodeLifecycle) readonlyKey(rec ownerRecord) (string, error) {
	op, err := l.operationID()
	if err != nil {
		return "", err
	}
	key := strings.ReplaceAll(op, "-", "")
	if !validReadonlyKey(key) {
		return "", status.Error(codes.Internal, "cannot generate a readonly device key")
	}
	records, err := l.state.ownerRecords()
	if err != nil {
		return "", l.stateError(err)
	}
	for _, r := range records {
		if r.Volume == rec.Volume && r.Path != rec.Path && r.ReadonlyDevice != nil && r.ReadonlyDevice.Key == key {
			return "", status.Error(codes.Internal, "a new readonly device key is already live for another publication of this volume; retry")
		}
	}
	return key, nil
}

// readonlyDevice returns rec's read-only device, held, with the daemon's identity of it,
// once R5 passed against the record, the stage's live attachment and the volume device's
// geometry. A record without one first records a fresh key (intent). An intent asks the
// daemon by that key, idempotently (R4, R9), and records the identity (created) before
// returning. A created device is found only by its recorded number and checked against
// its recorded identity (R9, R10): it is never created again (R8).
func (l *nodeLifecycle) readonlyDevice(ctx context.Context, rec ownerRecord, attachment DeviceIdentity, volumePin *devicePin) (ownerRecord, *devicePin, DeviceIdentity, error) {
	volume, err := volumePin.blockState()
	if err != nil {
		return rec, nil, DeviceIdentity{}, readonlyRefused(fmt.Errorf("volume device geometry: %w", err))
	}
	if rec.ReadonlyDevice == nil {
		key, err := l.readonlyKey(rec)
		if err != nil {
			return rec, nil, DeviceIdentity{}, err
		}
		next := rec
		next.ReadonlyDevice = &readonlyDevice{State: readonlyIntent, Key: key}
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, nil, DeviceIdentity{}, l.stateError(err)
		}
		rec = next
	}
	d := *rec.ReadonlyDevice
	refuse := readonlyRefused
	var path string
	switch d.State {
	case readonlyIntent:
		if path, err = l.dp.AttachReadonly(ctx, attachment, d.Key); err != nil {
			return rec, nil, DeviceIdentity{}, refuse(err)
		}
	case readonlyCreated:
		refuse = readonlyChangedError
		rdev, err := canonicalDeviceNumber(d.Rdev)
		if err == nil {
			path, err = l.ops.blockDevicePath(rdev)
		}
		if err != nil {
			return rec, nil, DeviceIdentity{}, refuse(fmt.Errorf("recorded device node: %w", err))
		}
	default:
		return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "readonly device is being cleared; NodeUnpublishVolume must complete first")
	}
	pin, err := l.ops.pinDevice(path, nil)
	if err != nil {
		return rec, nil, DeviceIdentity{}, refuse(err)
	}
	live, err := l.observeReadonly(ctx, rec.Volume, pin)
	want := d
	if err == nil && d.State == readonlyIntent {
		want = readonlyDevice{State: readonlyCreated, Key: d.Key, Rdev: live.rdev.String(), Diskseq: live.diskseq,
			Size: live.state.size, LogicalBlockSize: live.state.logicalBlockSize, BootID: live.daemon.BootUUID,
			DaemonInstance: live.daemon.Instance, AttachGeneration: live.daemon.Generation, FirstEpoch: live.daemon.FirstEpoch}
	}
	if err == nil {
		err = checkReadonlyDevice(want, attachment, volume, live)
	}
	if err != nil {
		_ = pin.Close()
		if u := (unobserved{}); d.State == readonlyCreated && errors.As(err, &u) {
			return rec, nil, DeviceIdentity{}, readonlyUnobservedError(err)
		}
		return rec, nil, DeviceIdentity{}, refuse(err)
	}
	if d.State == readonlyIntent {
		next := rec
		next.ReadonlyDevice = &want
		if err := l.state.replaceOwner(rec, next); err != nil {
			_ = pin.Close()
			return rec, nil, DeviceIdentity{}, l.stateError(err)
		}
		rec = next
	}
	held := live.daemon
	held.Device = path // the bind verifies the held device against this identity
	return rec, pin, held, nil
}

// observeReadonly samples the held read-only device with the daemon's identity of the
// device at its number; the daemon holding none there is a refusal, its failure to answer
// is unobserved.
func (l *nodeLifecycle) observeReadonly(ctx context.Context, volume string, pin *devicePin) (readonlyObservation, error) {
	daemon, err := l.dp.ReadonlyDeviceInfo(ctx, volume, pin.rdev)
	if err != nil {
		return readonlyObservation{}, unobserved{err}
	}
	if daemon.State == "" {
		return readonlyObservation{}, errors.New("the data plane serves no readonly device at that number")
	}
	return pin.observeReadonly(daemon)
}

// publishReadonlyBlock binds the publication's own read-only device on its pinned leaf
// (R1), checks R5 again before success, and records ready. A failed check after the bind
// rolls the recorded bind back (finishEffect), so nothing is exposed.
func (l *nodeLifecycle) publishReadonlyBlock(ctx context.Context, q lifecycleRequest, rec ownerRecord, leaf *pinnedPath, pin *devicePin, id DeviceIdentity) error {
	rec, ro, roID, err := l.readonlyDevice(ctx, rec, id, pin)
	if err != nil {
		return err
	}
	defer ro.Close()
	ev, err := l.ops.bindBlockPublication(l.session, leaf, pin, id, ro, roID, q.capability, q.readonly)
	if err == nil {
		var live readonlyObservation
		volume, cerr := pin.blockState()
		if cerr == nil {
			live, cerr = l.observeReadonly(ctx, rec.Volume, ro)
		}
		if cerr == nil {
			cerr = checkReadonlyDevice(*rec.ReadonlyDevice, id, volume, live)
		}
		if cerr != nil {
			next, ferr := l.finishEffect(rec, ev, fmt.Errorf("%w: %w", errUnverifiedMount, cerr))
			if next.MountID == 0 && !l.poisoned {
				return status.Errorf(codes.FailedPrecondition, "readonly block publication refused; its bind was rolled back: %v", cerr)
			}
			return ferr
		}
	}
	_, err = l.finishEffect(rec, ev, err)
	return err
}

// clearReadonlyDevice is removePath's device step, after the bind is unmounted (S6) and
// before the record retires (R11). A previous boot's record, or an intent (no identity),
// names no device of this daemon: it retires with no daemon call (R7, R9); a device the
// daemon made for an intent is reaped when its attachment detaches. A created device is
// recorded clearing, torn down conditionally by its own identity (a device of another
// lifetime is left untouched) and verified gone; one still present (an opener holds it)
// keeps the record for a retry.
func (l *nodeLifecycle) clearReadonlyDevice(ctx context.Context, rec ownerRecord) (ownerRecord, error) {
	d := rec.ReadonlyDevice
	if d == nil || d.State == readonlyIntent || rec.BootID != l.bootstrap().bootID {
		return rec, nil
	}
	rdev, err := canonicalDeviceNumber(d.Rdev)
	if err != nil || rec.Phase != phaseRemoving {
		return rec, status.Error(codes.Internal, "readonly device teardown requires a removing record with a recorded device")
	}
	if d.State == readonlyCreated {
		next, clearing := rec, *d
		clearing.State = readonlyClearing
		next.ReadonlyDevice = &clearing
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, l.stateError(err)
		}
		rec = next
	}
	device := DeviceIdentity{Volume: rec.Volume, BootUUID: d.BootID, Instance: d.DaemonInstance, Generation: d.AttachGeneration,
		FirstEpoch: d.FirstEpoch, Diskseq: d.Diskseq, Rdev: rdev}
	derr := l.dp.DetachReadonly(ctx, device)
	if errors.Is(derr, errStaleDetach) {
		slog.Warn("left a readonly device of another lifetime untouched", "path", rec.Path, "volume", rec.Volume, "rdev", d.Rdev)
	}
	live, err := l.dp.ReadonlyDeviceInfo(ctx, rec.Volume, rdev)
	switch {
	case errors.Is(err, errReadonlyBusy) || err == nil && live.State != "" && sameLifetime(live, device):
		msg := "readonly device teardown deferred until its last opener closes; state retained"
		if derr != nil {
			msg += fmt.Sprintf(" (detach: %v)", derr)
		}
		return rec, status.Error(codes.FailedPrecondition, msg)
	case err != nil:
		return rec, status.Errorf(codes.Unavailable, "verify readonly device teardown: %v; state retained", errors.Join(derr, err))
	}
	return rec, nil
}
