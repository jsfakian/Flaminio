package csi

import (
	"context"
	"errors"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/meta/domain"
)

// Node expansion (docs/issues/70, S7). Volumes grow offline: the device takes the grown size
// at an attach, so all that is left here is to grow the filesystem of a stage to its device.
// Only a ready stage of this lifecycle's records is grown, on its verified, pinned device.

func (n *Node) expandOwned(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	l := n.lifecycle
	volume, path, stage := req.GetVolumeId(), req.GetVolumePath(), req.GetStagingTargetPath()
	if !domain.ValidID(volume) {
		return nil, status.Error(codes.InvalidArgument, "invalid volume id")
	}
	if path == "" {
		return nil, status.Error(codes.InvalidArgument, "volume path is required")
	}
	c, readonly, err := normalizeCapability(req.GetVolumeCapability(), false)
	if err != nil {
		return nil, err
	}
	required, limit := req.GetCapacityRange().GetRequiredBytes(), req.GetCapacityRange().GetLimitBytes()
	if required < 0 || limit < 0 || limit > 0 && required > limit {
		return nil, status.Error(codes.InvalidArgument, "invalid signed capacity range")
	}
	if stage != "" {
		// For a block volume, kubelet's volume path is then the device's, which no kubelet
		// template or record names: the stage's record alone decides.
		if _, err := l.checkPath(stage, volume, volumeStagePath); err != nil {
			return nil, err
		}
	} else if err := canonicalCSIPath(path); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "volume path: %v", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := l.begin(); err != nil {
		return nil, err
	}
	if stage == "" {
		if stage, err = l.recordedStage(volume, path); err != nil {
			return nil, err
		}
	}
	if err := l.admit(ctx, volume, pathAdmission{path: stage, kind: volumeStagePath}); err != nil {
		return nil, err
	}
	q := lifecycleRequest{volume: volume, path: stage, stage: stage, kind: volumeStagePath, capability: c, readonly: readonly}
	size, err := l.expand(ctx, q, uint64(required))
	if err != nil {
		return nil, err
	}
	return &csi.NodeExpandVolumeResponse{CapacityBytes: int64(size)}, nil
}

func notStaged(volume string) error {
	return status.Errorf(codes.NotFound, "%s is not staged on this node", volume)
}

// recordedStage is the stage path of the volume's ready stage or publication at path.
func (l *nodeLifecycle) recordedStage(volume, path string) (string, error) {
	rec, found, err := l.state.owner(path)
	if err != nil {
		return "", l.stateError(err)
	}
	if !found || rec.Volume != volume || rec.Phase != phaseReady {
		return "", notStaged(volume)
	}
	return rec.Stage, nil
}

// expand grows the filesystem of q's ready stage to its device, and answers with the
// device's size. A block stage has nothing to grow.
func (l *nodeLifecycle) expand(ctx context.Context, q lifecycleRequest, required uint64) (uint64, error) {
	rec, found, err := l.state.owner(q.stage)
	if err != nil {
		return 0, l.stateError(err)
	}
	if !found || rec.Kind != volumeStagePath || rec.Volume != q.volume || rec.Purpose != purposeNormal || rec.Phase != phaseReady ||
		rec.BootID != l.bootstrap().bootID {
		return 0, notStaged(q.volume)
	}
	if !q.sameRequest(rec) {
		return 0, status.Error(codes.FailedPrecondition, "capability differs from the stage's")
	}
	pin, id, err := l.liveDevice(ctx, rec)
	if errors.Is(err, errLifetimeGone) {
		return 0, status.Error(codes.FailedPrecondition, "the stage's device lifetime changed or ended; unstage it first")
	}
	if err != nil {
		return 0, err
	}
	defer pin.Close()
	size, err := l.ops.heldDeviceSize(pin, id)
	if err != nil {
		return 0, status.Errorf(codes.Internal, "device size: %v", err)
	}
	if required > size {
		return 0, status.Errorf(codes.FailedPrecondition, "%s's device is %d bytes, %d needed: unstage and stage it again (offline expansion)", q.volume, size, required)
	}
	if rec.block() {
		return size, nil
	}
	if rec.Readonly {
		return 0, status.Error(codes.FailedPrecondition, "a readonly stage's filesystem cannot grow")
	}
	// The record's mount is the held device's ext4: another filesystem or device there is
	// refused as unexplained.
	if _, _, err := l.readyMount(rec); err != nil {
		return 0, err
	}
	if err := l.ops.growHeldExt4(ctx, l.session, pin, id); err != nil {
		if st := status.FromContextError(err); st.Code() != codes.Unknown {
			return 0, st.Err()
		}
		return 0, status.Errorf(codes.Internal, "grow filesystem: %v", err)
	}
	if size, err = l.ops.heldDeviceSize(pin, id); err != nil {
		return 0, status.Errorf(codes.Internal, "device size: %v", err)
	}
	return size, nil
}
