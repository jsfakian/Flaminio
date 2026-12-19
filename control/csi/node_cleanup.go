package csi

import (
	"context"
	"errors"
	"log/slog"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

// Unpublish and unstage (S6, S7): only a recorded owner's matching live mount is
// unmounted, only the continuous original witness removes a created leaf, and only the
// recorded complete lifetime is conditionally detached. Absence is success without
// removal; anything unexplained is FailedPrecondition without mutation.

// cleanupRequest validates an unpublish or unstage request before any effect (S1).
func (l *nodeLifecycle) cleanupRequest(volume, path string, kind volumePathKind) error {
	if !domain.ValidID(volume) {
		return status.Error(codes.InvalidArgument, "invalid volume id")
	}
	_, err := l.checkPath(path, volume, kind)
	return err
}

// absent handles a path without a record: nothing mounted there is an idempotent
// success that removes nothing; any mount is unexplained.
func (l *nodeLifecycle) absent(path string, kind volumePathKind) error {
	insp, err := l.ops.Inspect(l.bootstrap(), path)
	if err != nil {
		return pathStatus("inspect "+string(kind)+" path", err)
	}
	if mounted(insp) {
		return status.Errorf(codes.FailedPrecondition, "%s path has a mount no record owns", kind)
	}
	return nil
}

func (n *Node) unpublishOwned(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	l := n.lifecycle
	volume, path := req.GetVolumeId(), req.GetTargetPath()
	if err := l.cleanupRequest(volume, path, volumePublishPath); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := l.begin(); err != nil {
		return nil, err
	}
	if err := l.admit(ctx, volume, pathAdmission{path: path, kind: volumePublishPath}); err != nil {
		return nil, err
	}
	rec, found, err := l.state.owner(path)
	if err != nil {
		return nil, l.stateError(err)
	}
	if !found {
		if err := l.absent(path, volumePublishPath); err != nil {
			return nil, err
		}
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}
	if rec.Kind != volumePublishPath || rec.Volume != volume {
		return nil, status.Error(codes.FailedPrecondition, "target path is owned by another volume")
	}
	if err := l.removePath(ctx, rec); err != nil {
		return nil, err
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *Node) unstageOwned(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	l := n.lifecycle
	volume, path := req.GetVolumeId(), req.GetStagingTargetPath()
	if err := l.cleanupRequest(volume, path, volumeStagePath); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := l.begin(); err != nil {
		return nil, err
	}
	if err := l.admit(ctx, volume, pathAdmission{path: path, kind: volumeStagePath}); err != nil {
		return nil, err
	}
	rec, found, err := l.state.owner(path)
	if err != nil {
		return nil, l.stateError(err)
	}
	if !found {
		if err := l.absent(path, volumeStagePath); err != nil {
			return nil, err
		}
		return &csi.NodeUnstageVolumeResponse{}, nil
	}
	if rec.Kind != volumeStagePath || rec.Volume != volume {
		return nil, status.Error(codes.FailedPrecondition, "staging path is owned by another volume")
	}
	if err := l.removeStage(ctx, rec); err != nil {
		return nil, err
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// removeStage refuses while live publications depend on the stage, keeps an unfinished
// initialization's record for recovery, then unmounts, conditionally detaches the
// recorded lifetime after an all-clear device-use snapshot, and retires the record. A
// previous boot's stage is only retired, with nothing mounted (79-U6b-9).
func (l *nodeLifecycle) removeStage(ctx context.Context, rec ownerRecord) error {
	live, err := l.livePublications(ctx, rec.Path, "")
	if err != nil {
		return err
	}
	if len(live) != 0 {
		return status.Error(codes.FailedPrecondition, "publications still depend on this stage")
	}
	if err := l.initializationSettled(ctx, rec); err != nil {
		return err
	}
	current := rec.BootID == l.bootstrap().bootID
	var onlyStage func(ownerRecord, mountEvidence) error
	if current && !rec.block() {
		// Refuse any other use of the device before the stage is unmounted, so that a
		// refusal changes nothing (79-U6b-R1-B6); the detach checks again after.
		onlyStage = func(r ownerRecord, ev mountEvidence) error {
			_, _, err := l.recordedEntry(ctx, r, ev.Entry.ID)
			return err
		}
	}
	rec, err = l.unmountRecorded(ctx, rec, onlyStage)
	if err != nil {
		return err
	}
	if current {
		if err := l.detachRecorded(ctx, rec); err != nil {
			return err
		}
	}
	return l.retirePath(rec)
}

// livePublications returns the publications of a stage, except the one at path except,
// that may own a live object: something mounted at their path, or a mount this mount
// namespace cannot see (hiddenLive). The others own nothing (kubelet sends no
// NodeUnpublishVolume after a final NodePublishVolume error, and a previous boot's mounts
// are gone): each is retired as NodeUnpublishVolume would retire it, so it neither blocks
// its stage nor counts against a new publication (79-U6b-R1-A1, 79-U6b-R1-B1). That
// includes a sibling's resumable readonly block publication, whose own read-only device
// removePath tears down first (R11).
func (l *nodeLifecycle) livePublications(ctx context.Context, stagePath, except string) ([]ownerRecord, error) {
	records, err := l.state.ownerRecords()
	if err != nil {
		return nil, l.stateError(err)
	}
	var live []ownerRecord
	for _, r := range records {
		if r.Kind != volumePublishPath || r.Stage != stagePath || r.Path == except {
			continue
		}
		insp, err := l.ops.Inspect(l.bootstrap(), r.Path)
		if err != nil {
			return nil, pathStatus("inspect publish path", err)
		}
		keep := mounted(insp)
		if !keep {
			if keep, err = l.hiddenLive(ctx, r); err != nil {
				return nil, err
			}
		}
		if keep {
			live = append(live, r)
			continue
		}
		if err := l.removePath(ctx, r); err != nil {
			return nil, err
		}
	}
	return live, nil
}

// hiddenLive reports whether a record with nothing mounted at its path here may still
// own a mount in another mount namespace of this boot: it has mount evidence from that
// namespace and its recorded device lifetime is not shown ended (status none). Such a
// record is never retired on invisibility alone (79-U6b-R2-1); any other status error
// refuses.
func (l *nodeLifecycle) hiddenLive(ctx context.Context, rec ownerRecord) (bool, error) {
	b := l.bootstrap()
	if rec.MountID == 0 || rec.BootID != b.bootID || rec.MountNamespace == b.namespace {
		return false, nil
	}
	pin, _, err := l.liveDevice(ctx, rec)
	if errors.Is(err, errLifetimeGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = pin.Close()
	return true, nil
}

// initializationSettled lets a private initialization record go only once its volume
// incarnation finished (ReadyFs by this operation) or no longer exists: otherwise the
// record is the only local intent for quiesced manual recovery (79-U6b-5).
func (l *nodeLifecycle) initializationSettled(ctx context.Context, rec ownerRecord) error {
	if rec.Purpose != purposeInitialization {
		return nil
	}
	v, err := l.meta.GetVolume(ctx, rec.Volume)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return metaError(err)
	}
	if v.GetId() != rec.Volume {
		return status.Error(codes.Internal, "metadata returned another volume")
	}
	init := v.GetInitialization()
	if init.GetFirstEpoch() == rec.FirstEpoch &&
		(init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS || init.GetOperation() != rec.Operation) {
		return status.Error(codes.FailedPrecondition, "initialization is unfinished; its record is kept for quiesced manual recovery")
	}
	return nil
}

// removePath unmounts a record's matching mount and retires it (publications and
// previous-boot records; a stage also needs its device detached, removeStage). A readonly
// block publication's own read-only device is torn down in between (clearReadonlyDevice).
func (l *nodeLifecycle) removePath(ctx context.Context, rec ownerRecord) error {
	rec, err := l.unmountRecorded(ctx, rec, nil)
	if err != nil {
		return err
	}
	if rec, err = l.clearReadonlyDevice(ctx, rec); err != nil {
		return err
	}
	return l.retirePath(rec)
}

// unmountRecorded persists removing, then unmounts the recorded mount only while live
// evidence matches it and clears the evidence. Already absent is a completed unmount; an
// unbound record only needs nothing mounted at its path.
// A record from another mount namespace of this boot is relocated only after its device
// lifetime was verified, and only when something is mounted at its path. With nothing
// mounted here it may still own a mount in its own namespace: while its lifetime is not
// shown ended (hiddenLive) it is refused with nothing written, for quiesced
// reconciliation; once ended, nothing mounted is a completed unmount (79-U6b-R1-B5,
// 79-U6b-R3-1). Stages and publications alike. check, if set, runs on the live mount
// before any write or unmount.
func (l *nodeLifecycle) unmountRecorded(ctx context.Context, rec ownerRecord, check func(ownerRecord, mountEvidence) error) (ownerRecord, error) {
	if rec.Phase == phaseReservedUnbound {
		// No tuple, so no removing phase: an unbound intent never mounted anything and
		// is retired directly, with nothing mounted at its path (79-U6b-I4). A stage's
		// granted operation is detached first by its exact status (detachRecorded).
		if rec.MountID != 0 {
			return rec, status.Errorf(codes.FailedPrecondition, "unbound %s record has mount evidence", rec.Kind)
		}
		return rec, l.absent(rec.Path, rec.Kind)
	}
	b := l.bootstrap()
	insp, err := l.ops.Inspect(b, rec.Path)
	if err != nil {
		return rec, pathStatus("inspect "+string(rec.Kind)+" path", err)
	}
	isMounted := mounted(insp)
	var ev mountEvidence
	if isMounted {
		relocate := false
		if rec.MountID != 0 && rec.BootID == b.bootID && rec.MountNamespace != b.namespace {
			pin, _, err := l.liveDevice(ctx, rec)
			if errors.Is(err, errLifetimeGone) {
				return rec, status.Errorf(codes.FailedPrecondition, "%s record is from another mount namespace and its device lifetime ended; quiesced reconciliation is required", rec.Kind)
			}
			if err != nil {
				return rec, err
			}
			_ = pin.Close()
			relocate = true
		}
		rec, ev, err = l.currentMount(rec, relocate)
		if errors.Is(err, errNotMounted) {
			isMounted = false
		} else if err != nil {
			return rec, err
		}
	}
	if !isMounted {
		if hidden, err := l.hiddenLive(ctx, rec); err != nil {
			return rec, err
		} else if hidden {
			return rec, status.Errorf(codes.FailedPrecondition, "%s record's mount is in another mount namespace and its device lifetime is live; quiesced reconciliation is required", rec.Kind)
		}
	}
	if isMounted && check != nil {
		if err := check(rec, ev); err != nil {
			return rec, err
		}
	}
	if rec.Phase != phaseRemoving {
		next := rec
		next.Phase = phaseRemoving
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, l.stateError(err)
		}
		rec = next
	}
	if isMounted {
		if err := l.unmount(rec, ev); err != nil {
			return rec, err
		}
	}
	if rec.MountID != 0 {
		next := withoutMount(rec)
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, l.stateError(err)
		}
		rec = next
	}
	return rec, nil
}

// detachRecorded conditionally detaches the stage's own operation entry with its
// complete lifetime, after the same triple check and an all-clear device-use snapshot.
// A missing entry or a replacement is left alone: absence is success, a replacement is
// stale and untouched; nothing is ever detached by name (S7).
func (l *nodeLifecycle) detachRecorded(ctx context.Context, rec ownerRecord) error {
	id, present, err := l.recordedEntry(ctx, rec, 0)
	if err != nil || !present {
		return err
	}
	if err := l.dp.DetachDevice(ctx, id); err != nil && !errors.Is(err, errStaleDetach) {
		return status.Errorf(codes.Unavailable, "conditional detach: %v", err)
	}
	return nil
}

// recordedEntry finds the stage operation's daemon entry by its exact status and checks
// it against the record; a running entry passes the status/open/status check and a
// device-use snapshot with no use but the mount allowed (0: none). Absent or replaced is
// not present, and no error (79-U6b-13).
func (l *nodeLifecycle) recordedEntry(ctx context.Context, rec ownerRecord, allowed uint64) (DeviceIdentity, bool, error) {
	want, bound := recordedIdentity(rec)
	if !bound && rec.AuthorityEpoch == 0 {
		return DeviceIdentity{}, false, nil // no daemon attach was ever sent for this intent
	}
	st, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
	if errors.Is(err, errStaleOperation) {
		return DeviceIdentity{}, false, nil
	}
	if err != nil {
		return DeviceIdentity{}, false, statusError(err)
	}
	switch st.State {
	case "none":
		return DeviceIdentity{}, false, nil
	case "starting":
		return DeviceIdentity{}, false, status.Error(codes.Unavailable, "the operation's device is still starting; retry")
	}
	id := st.Identity
	if st.Epoch != rec.AuthorityEpoch || id.Volume != rec.Volume || id.FirstEpoch != rec.FirstEpoch || id.BootUUID != rec.BootID ||
		!id.validLifetime() || rec.LegacyIncarnation != nil && id.LID != *rec.LegacyIncarnation || rec.LegacyIncarnation == nil && id.LID != "" ||
		bound && !sameLifetime(id, want) {
		return DeviceIdentity{}, false, status.Error(codes.FailedPrecondition, "the operation's device lifetime does not match its record")
	}
	if id.State == "running" {
		pin, err := l.ops.pinDevice(id.Device, &id)
		if err != nil {
			return DeviceIdentity{}, false, status.Error(codes.Internal, err.Error())
		}
		again, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
		if err == nil && again != st {
			err = status.Error(codes.Unavailable, "data plane attachment changed while it was opened; retry")
		} else if err != nil {
			err = statusError(err)
		} else {
			err = l.allClear(pin, id, allowed)
		}
		_ = pin.Close()
		if err != nil {
			return DeviceIdentity{}, false, err
		}
	}
	return id, true, nil
}

// retirePath removes a plugin-created leaf only with its continuous original witness
// and a fresh pin, under a durable removing owner (79-U5b-5); otherwise, or if removal
// is refused, the leaf is kept as residue. Then the record is retired; profiles are
// history and stay.
func (l *nodeLifecycle) retirePath(rec ownerRecord) error {
	held := rec.Created && l.state.heldWitness(rec.Path)
	if held && rec.Phase == phaseRemoving {
		p, err := l.ops.pinPath(l.session, rec.Path, rec.Volume, rec.Kind, false)
		if err == nil {
			err = l.state.removeWitnessedLeaf(rec, p)
			_ = p.Close()
		}
		if err != nil && !l.state.heldWitness(rec.Path) {
			// The store gives the witness up only after the unlink.
			slog.Warn("leaf removal incomplete: the leaf was unlinked, closing its witness or syncing its parent failed", "path", rec.Path, "volume", rec.Volume, "error", err)
		} else if err != nil {
			slog.Warn("preserved a created leaf as cleanup residue", "path", rec.Path, "volume", rec.Volume, "error", err)
			if err := l.state.releaseWitness(rec.Path); err != nil {
				return l.stateError(err)
			}
		}
	} else if held {
		// An unbound record has no durable removing owner: never unlinked (79-U6b-I4).
		slog.Warn("preserved a created leaf of an unbound record as cleanup residue", "path", rec.Path, "volume", rec.Volume)
		if err := l.state.releaseWitness(rec.Path); err != nil {
			return l.stateError(err)
		}
	} else if rec.Created {
		slog.Warn("preserved a created leaf without its original witness as cleanup residue", "path", rec.Path, "volume", rec.Volume)
	}
	if err := l.state.retireOwner(rec); err != nil {
		return l.stateError(err)
	}
	return nil
}
