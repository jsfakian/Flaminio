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

// removeStage refuses while publications depend on the stage, keeps an unfinished
// initialization's record for recovery, then unmounts, conditionally detaches the
// recorded lifetime after an all-clear device-use snapshot, and retires the record.
func (l *nodeLifecycle) removeStage(ctx context.Context, rec ownerRecord) error {
	records, err := l.state.ownerRecords()
	if err != nil {
		return l.stateError(err)
	}
	for _, r := range records {
		if r.Kind == volumePublishPath && r.Stage == rec.Path {
			return status.Error(codes.FailedPrecondition, "publications still depend on this stage")
		}
	}
	if err := l.initializationSettled(ctx, rec); err != nil {
		return err
	}
	rec, err = l.unmountRecorded(ctx, rec)
	if err != nil {
		return err
	}
	if rec.BootID == l.bootstrap().bootID {
		if err := l.detachRecorded(ctx, rec); err != nil {
			return err
		}
	}
	return l.retirePath(rec)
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
	init := v.GetInitialization()
	if v.GetId() == rec.Volume && init.GetFirstEpoch() == rec.FirstEpoch &&
		(init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS || init.GetOperation() != rec.Operation) {
		return status.Error(codes.FailedPrecondition, "initialization is unfinished; its record is kept for quiesced manual recovery")
	}
	return nil
}

// retireStaleStage clears a previous boot's stage and its publications, none of which
// can own a live object now: each must have nothing mounted (design: old-boot records).
func (l *nodeLifecycle) retireStaleStage(ctx context.Context, rec ownerRecord) error {
	if err := l.initializationSettled(ctx, rec); err != nil {
		return err
	}
	records, err := l.state.ownerRecords()
	if err != nil {
		return l.stateError(err)
	}
	for _, r := range records {
		if r.Kind != volumePublishPath || r.Stage != rec.Path {
			continue
		}
		if r.BootID == l.bootstrap().bootID {
			return status.Error(codes.FailedPrecondition, "a current publication depends on a previous boot's stage")
		}
		if err := l.removePath(ctx, r); err != nil {
			return err
		}
	}
	return l.removePath(ctx, rec)
}

// removePath unmounts a record's matching mount and retires it (publications and
// previous-boot records; a stage also needs its device detached, removeStage).
func (l *nodeLifecycle) removePath(ctx context.Context, rec ownerRecord) error {
	rec, err := l.unmountRecorded(ctx, rec)
	if err != nil {
		return err
	}
	return l.retirePath(rec)
}

// unmountRecorded persists removing, then unmounts the recorded mount only while live
// evidence matches it and clears the evidence. Already absent is a completed unmount; an
// unbound record only needs nothing mounted at its path.
// A record from another mount namespace of this boot is relocated only after its device
// lifetime was verified.
func (l *nodeLifecycle) unmountRecorded(ctx context.Context, rec ownerRecord) (ownerRecord, error) {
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
	rec, ev, err := l.currentMount(rec, relocate)
	isMounted := err == nil
	if err != nil && !errors.Is(err, errNotMounted) {
		return rec, err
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
	want, bound := recordedIdentity(rec)
	if !bound && rec.AuthorityEpoch == 0 {
		return nil // no daemon attach was ever sent for this intent
	}
	st, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
	if errors.Is(err, errStaleOperation) {
		return nil
	}
	if err != nil {
		return statusError(err)
	}
	switch st.State {
	case "none":
		return nil
	case "starting":
		return status.Error(codes.Unavailable, "the operation's device is still starting; retry")
	}
	id := st.Identity
	if st.Epoch != rec.AuthorityEpoch || id.Volume != rec.Volume || id.FirstEpoch != rec.FirstEpoch || id.BootUUID != rec.BootID ||
		!id.validLifetime() || bound && !sameLifetime(id, want) {
		return status.Error(codes.FailedPrecondition, "the operation's device lifetime does not match its record")
	}
	if id.State == "running" {
		pin, err := l.ops.pinDevice(id.Device, &id)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		again, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
		if err == nil && again != st {
			err = status.Error(codes.Unavailable, "data plane attachment changed while it was opened; retry")
		} else if err != nil {
			err = statusError(err)
		} else {
			err = l.allClear(pin, id)
		}
		_ = pin.Close()
		if err != nil {
			return err
		}
	}
	if err := l.dp.DetachDevice(ctx, id); err != nil && !errors.Is(err, errStaleDetach) {
		return status.Errorf(codes.Unavailable, "conditional detach: %v", err)
	}
	return nil
}

// retirePath removes a plugin-created leaf only with its continuous original witness
// and a fresh pin (79-U5b-5); otherwise, or if removal is refused, the leaf is kept as
// residue. Then the record is retired; profiles are history and stay.
func (l *nodeLifecycle) retirePath(rec ownerRecord) error {
	if rec.Created && l.state.heldWitness(rec.Path) {
		p, err := l.ops.pinPath(l.session, rec.Path, rec.Volume, rec.Kind, false)
		if err == nil {
			err = l.state.removeWitnessedLeaf(rec, p)
			_ = p.Close()
		}
		if err != nil {
			slog.Warn("preserved a created leaf as cleanup residue", "path", rec.Path, "volume", rec.Volume, "error", err)
			if err := l.state.releaseWitness(rec.Path); err != nil {
				return l.stateError(err)
			}
		}
	} else if rec.Created {
		slog.Warn("preserved a created leaf without its original witness as cleanup residue", "path", rec.Path, "volume", rec.Volume)
	}
	if err := l.state.retireOwner(rec); err != nil {
		return l.stateError(err)
	}
	return nil
}
