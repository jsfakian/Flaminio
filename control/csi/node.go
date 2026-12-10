package csi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/control/failover"
)

// Node is the CSI node service. It runs on each data node, beside flaminio-io node.
type Node struct {
	csi.UnimplementedNodeServer
	// NodeID is the node's name in the metadata service and in Kubernetes.
	NodeID string
	// Dataplane answers NodeGetInfo's volume limit.
	Dataplane Dataplane

	// Keep one node operation at a time; the daemon serializes attachment setup too.
	mu sync.Mutex

	// lifecycle is the ownership-checking stage/publish/unpublish/unstage lifecycle of
	// docs/issues/79 (S1–S8), with its qualified session and open state store. NewNode,
	// the only production constructor, always sets it; there is no other lifecycle, and a
	// Node without one refuses all four RPCs (79-U6a-R1-1, 79-U7b-1).
	lifecycle *nodeLifecycle
}

// NodeConfig is the node plugin's startup input (docs/issues/79, "Inputs and pinned paths";
// kubelet-cleanup-contract.md). NodeID is also the kubelet inventory's and the Kubernetes
// Node's name.
type NodeConfig struct {
	NodeID                           string
	KubeletRoot, NodeStateDir        string
	KubeletProfile, KubeletInventory string
	// Meta authenticates as the node's agent (.../node/<node>/agent).
	Meta      *Meta
	Dataplane ControlSocket
	// Kube is the in-cluster API client: the profile's live checks and path mappings.
	Kube *failover.APIClient
}

// NewNode is the node plugin's only production constructor. Before any listener exists it
// acquires the path bootstrap (the pinned kubelet root, the private state directory and its
// lifetime flock), qualifies the kubelet profile against the inventory and the live API,
// opens the durable owner state store and builds the lifecycle. Any refusal releases what it
// acquired and is an error: there is no legacy lifecycle to fall back to. The bootstrap and
// the store stay open for the life of the process.
func NewNode(ctx context.Context, cfg NodeConfig) (*Node, error) {
	if cfg.Meta == nil || cfg.Kube == nil {
		return nil, errors.New("node plugin requires the metadata service and the Kubernetes API")
	}
	return newNode(ctx, cfg, cfg.Kube)
}

func newNode(ctx context.Context, cfg NodeConfig, api kubeAPI) (*Node, error) {
	b, err := acquirePathBootstrap(cfg.KubeletRoot, cfg.NodeStateDir)
	if err != nil {
		return nil, fmt.Errorf("node paths: %w", err)
	}
	// qualifyKubeletProfile closes the bootstrap on any refusal.
	s, err := qualifyKubeletProfile(ctx, b, kubeletProfileConfig{Profile: cfg.KubeletProfile, Node: cfg.NodeID, Inventory: cfg.KubeletInventory}, api)
	if err != nil {
		return nil, err
	}
	st, err := openLifecycleState(s)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("node state: %w", err), b.Close())
	}
	return &Node{NodeID: cfg.NodeID, Dataplane: cfg.Dataplane, lifecycle: &nodeLifecycle{
		node: cfg.NodeID, session: s, state: st, ops: hostLifecycleOps{}, dp: cfg.Dataplane, meta: cfg.Meta,
	}}, nil
}

// errNoLifecycle: a Node not built by NewNode has no qualified lifecycle and serves no
// volume RPC.
var errNoLifecycle = status.Error(codes.FailedPrecondition, "node plugin has no qualified lifecycle")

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

func deviceInfoError(err error) error {
	var invalid deviceError
	if errors.As(err, &invalid) {
		return status.Error(codes.Internal, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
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
	if n.lifecycle == nil {
		return nil, errNoLifecycle
	}
	return n.stageOwned(ctx, req)
}

func (n *Node) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if n.lifecycle == nil {
		return nil, errNoLifecycle
	}
	return n.unstageOwned(ctx, req)
}

func (n *Node) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if n.lifecycle == nil {
		return nil, errNoLifecycle
	}
	return n.publishOwned(ctx, req)
}

func (n *Node) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if n.lifecycle == nil {
		return nil, errNoLifecycle
	}
	return n.unpublishOwned(ctx, req)
}
