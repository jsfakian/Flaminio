package csi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// Node is the CSI node service. It runs on each data node, beside flaminio-io node.
type Node struct {
	csi.UnimplementedNodeServer
	// NodeID is the node's name in the metadata service (and in Kubernetes).
	NodeID string
	// Meta authenticates as the node's agent (.../node/<node>/agent).
	Meta      *Meta
	Dataplane Dataplane
	Mounter   Mounter

	// Keep one node operation at a time; the daemon serializes attachment setup too.
	mu sync.Mutex
	// Retain an issued epoch across lost socket replies and kubelet retries. The daemon
	// revalidates the exact lifetime on every use; a new process challenge replaces it.
	attachments map[string]*targetCredentials

	// lifecycle is the ownership-checking stage/publish/unpublish/unstage lifecycle of
	// docs/issues/79 (S1–S8), with its qualified session and open state store. It gates
	// all four RPCs together. U7b's qualified startup sets it in the same change that
	// turns Controller.UseAuthority on and deletes the pre-#79 lifecycle below, so no
	// release has a separate switch (79-U6a-R1-1, 79-U6b-1). Until then it is nil and no
	// build of this branch may be deployed with filesystem volumes to keep.
	lifecycle *nodeLifecycle
}

type targetCredentials struct {
	volume                string
	nonce, token, handoff []byte
}

func (n *Node) NodeGetInfo(ctx context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	volumes, err := n.Dataplane.List(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if volumes.Limit < 1 || volumes.Limit > 16 {
		return nil, status.Error(codes.Unavailable, "data plane: invalid volume limit")
	}
	return &csi.NodeGetInfoResponse{
		NodeId:             n.NodeID,
		MaxVolumesPerNode:  int64(volumes.Limit),
		AccessibleTopology: &csi.Topology{Segments: map[string]string{TopologyKey: n.NodeID}},
	}, nil
}

func (n *Node) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	var caps []*csi.NodeServiceCapability
	for _, t := range []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
	} {
		caps = append(caps, &csi.NodeServiceCapability{Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{Type: t},
		}})
	}
	return &csi.NodeGetCapabilitiesResponse{Capabilities: caps}, nil
}

// device returns the volume's device on this node, starting its target if needed. Every start
// is under a new epoch, which only this node's agent may take, and only while the metadata
// service names this node the target (ControllerPublishVolume did). Scalar status never
// authorizes adoption: even an existing device is revalidated with its retained credentials.
func (n *Node) device(ctx context.Context, volume string) (*devicePin, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultControlTimeout)
	defer cancel()
	if !domain.ValidID(volume) {
		return nil, status.Error(codes.InvalidArgument, "invalid volume id")
	}
	expected, err := n.Dataplane.DeviceInfo(ctx, volume)
	legacy := errors.Is(err, errLegacyDeviceInfo)
	if err != nil && !legacy {
		return nil, deviceInfoError(err)
	}
	if !legacy && expected.State != "" && expected.State != "running" {
		return nil, deviceStateError(expected)
	}
	nonce, err := n.Dataplane.AttachChallenge(ctx)
	if err != nil || !captoken.ValidTargetNonce(nonce) {
		return nil, status.Error(codes.Unavailable, "healthy data plane attach challenge required")
	}
	if legacy {
		attached, _, err := n.Dataplane.Status(ctx)
		if err != nil {
			return nil, deviceInfoError(err)
		}
		if attached != "" && attached != volume {
			return nil, status.Errorf(codes.ResourceExhausted, "this data plane serves %s; one volume at a time", attached)
		}
	}
	a := n.attachments[volume]
	if a == nil || !bytes.Equal(a.nonce, nonce) {
		r, err := n.Meta.Attach(ctx, &metav1.AttachRequest{Volume: volume, Node: n.NodeID, OnlyIfTarget: true, TargetNonce: nonce})
		if err != nil {
			return nil, err
		}
		token, handoff := r.GetToken(), r.GetTargetHandoff()
		// Detect an old server or malformed result before sending any target-start command.
		// The daemon remains the signature/current-metadata authority.
		digest := sha256.Sum256(token)
		if len(token) == 0 || base64.StdEncoding.EncodedLen(len(token)) > 4096 || len(handoff) != captoken.HandoffLen || string(handoff[:6]) != "FLCH\x01\x01" ||
			!bytes.Equal(handoff[6:38], nonce) || !bytes.Equal(handoff[38:70], digest[:]) {
			return nil, status.Error(codes.FailedPrecondition, "metadata server did not return a process-bound target handoff")
		}
		a = &targetCredentials{volume: volume, nonce: bytes.Clone(nonce), token: bytes.Clone(token), handoff: bytes.Clone(handoff)}
		if n.attachments == nil {
			n.attachments = make(map[string]*targetCredentials)
		}
		n.attachments[volume] = a
	}
	dev, err := n.Dataplane.Attach(ctx, volume, a.token, a.handoff)
	if err != nil {
		// A definitive refusal ends this proof's usefulness. Transport/busy failures keep
		// it, including across a later kubelet retry, because the start may have succeeded.
		var reply controlError
		if errors.As(err, &reply) && !retryAttach(err) && string(reply) != volume+" is starting here" {
			delete(n.attachments, volume)
		}
		return nil, attachError(volume, err)
	}
	if legacy {
		pin, err := n.Mounter.pinDevice(dev, nil)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		return pin, nil
	}
	if expected.State == "" {
		expected, err = n.Dataplane.DeviceInfo(ctx, volume)
		if err != nil {
			return nil, deviceInfoError(err)
		}
	}
	if expected.State != "running" {
		return nil, deviceStateError(expected)
	}
	pin, err := n.Mounter.pinDevice(expected.Device, &expected)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	current, err := n.Dataplane.DeviceInfo(ctx, volume)
	if err != nil || current.State != "running" || current != expected {
		_ = pin.Close()
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		return nil, deviceStateError(current)
	}
	return pin, nil
}

func deviceInfoError(err error) error {
	var invalid deviceError
	if errors.As(err, &invalid) {
		return status.Error(codes.Internal, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

func deviceStateError(info DeviceIdentity) error {
	if info.State == "stopping" {
		return status.Error(codes.FailedPrecondition, "data plane attachment is stopping")
	}
	return status.Error(codes.Unavailable, "data plane attachment is absent, starting or changed; retry device-info")
}

func attachError(volume string, err error) error {
	var reply controlError
	if errors.As(err, &reply) {
		s := string(reply)
		switch {
		case strings.HasPrefix(s, volume+": limit: ") || strings.Contains(s, "one volume at a time"):
			return status.Error(codes.ResourceExhausted, err.Error())
		case strings.HasPrefix(s, volume+": epoch: ") || s == volume+" is stopping here":
			return status.Error(codes.FailedPrecondition, err.Error())
		case strings.HasPrefix(s, volume+": no answer within ") || strings.HasPrefix(s, "no answer within ") ||
			s == volume+": its caller's time ran out before it could begin" ||
			s == volume+": no answer from the metadata service before the attach deadline":
			return status.Error(codes.DeadlineExceeded, err.Error())
		}
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	var invalid deviceError
	if errors.As(err, &invalid) {
		return status.Error(codes.Internal, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

func (n *Node) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if n.lifecycle != nil {
		return n.stageOwned(ctx, req)
	}
	volume, staging, vc := req.GetVolumeId(), req.GetStagingTargetPath(), req.GetVolumeCapability()
	if !domain.ValidID(volume) || staging == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging path are required")
	}
	if err := checkCapabilities([]*csi.VolumeCapability{vc}); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	dev, err := n.device(ctx, volume)
	if err != nil {
		return nil, err
	}
	defer dev.Close()
	if vc.GetBlock() != nil {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	if mounted, err := n.Mounter.IsMountPoint(staging); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	} else if mounted {
		if err := n.checkMounted(staging, dev, false, true); err != nil {
			return nil, err
		}
		return &csi.NodeStageVolumeResponse{}, nil
	}
	fsType := vc.GetMount().GetFsType()
	if fsType == "" {
		fsType = "ext4"
	}
	// Format only a device without any signature; never a device that holds something else.
	found, err := n.Mounter.FSType(ctx, dev.path)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	switch found {
	case "":
		if err := n.Mounter.Format(ctx, dev.path, fsType); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	case fsType:
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "%s holds %s, not %s: not formatting it", volume, found, fsType)
	}
	if err := os.MkdirAll(staging, 0o750); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := n.Mounter.Mount(ctx, dev.path, staging, fsType, vc.GetMount().GetMountFlags()); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := n.checkMounted(staging, dev, false, false); err != nil {
		return nil, err
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (n *Node) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if n.lifecycle != nil {
		return n.unstageOwned(ctx, req)
	}
	volume, staging := req.GetVolumeId(), req.GetStagingTargetPath()
	if !domain.ValidID(volume) || staging == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging path are required")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.unmount(ctx, staging); err != nil {
		return nil, err
	}
	if err := n.Dataplane.Detach(ctx, volume); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	delete(n.attachments, volume)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (n *Node) unmount(ctx context.Context, target string) error {
	mounted, err := n.Mounter.IsMountPoint(target)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if mounted {
		if err := n.Mounter.Unmount(ctx, target); err != nil {
			return status.Error(codes.Internal, err.Error())
		}
	}
	return nil
}

func (n *Node) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if n.lifecycle != nil {
		return n.publishOwned(ctx, req)
	}
	volume, staging, target, vc := req.GetVolumeId(), req.GetStagingTargetPath(), req.GetTargetPath(), req.GetVolumeCapability()
	if !domain.ValidID(volume) || staging == "" || target == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id, staging and target paths are required")
	}
	if err := checkCapabilities([]*csi.VolumeCapability{vc}); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	dev, err := n.device(ctx, volume)
	if err != nil {
		return nil, err
	}
	defer dev.Close()
	if mounted, err := n.Mounter.IsMountPoint(target); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	} else if mounted {
		if err := n.checkMounted(target, dev, vc.GetBlock() != nil, true); err != nil {
			return nil, err
		}
		return &csi.NodePublishVolumeResponse{}, nil
	}
	options := []string{"bind"}
	if req.GetReadonly() {
		options = append(options, "ro")
	}
	source := staging
	if vc.GetBlock() != nil {
		source = dev.path
		// A raw block volume is a device node bind-mounted on a file.
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		f, err := os.OpenFile(target, os.O_CREATE, 0o600)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		_ = f.Close()
	} else {
		if err := n.checkMounted(staging, dev, false, true); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(target, 0o750); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	if err := n.Mounter.Mount(ctx, source, target, "", options); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := n.checkMounted(target, dev, vc.GetBlock() != nil, false); err != nil {
		return nil, err
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *Node) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if n.lifecycle != nil {
		return n.unpublishOwned(ctx, req)
	}
	if !domain.ValidID(req.GetVolumeId()) || req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and target path are required")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.unmount(ctx, req.GetTargetPath()); err != nil {
		return nil, err
	}
	if err := os.Remove(req.GetTargetPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *Node) checkMounted(target string, pin *devicePin, raw, existing bool) error {
	var rdev deviceNumber
	var err error
	mounted := true
	if raw {
		rdev, err = n.Mounter.blockDevice(target)
	} else {
		rdev, mounted, err = n.Mounter.mountDevice(target)
	}
	if err == nil && mounted && rdev == pin.rdev {
		return nil
	}
	if existing {
		return status.Errorf(codes.FailedPrecondition, "%s is not mounted from the requested volume's device", target)
	}
	return status.Errorf(codes.Internal, "data plane answered %q: mount at %s does not match the pinned block device", pin.path, target)
}
