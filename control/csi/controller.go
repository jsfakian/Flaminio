package csi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/geometry"
)

// DriverName is the CSI driver's name, as StorageClasses and CSIDriver objects name it.
const DriverName = "csi.flaminio.io"

// Version is set at build time.
var Version = "dev"

// Identity is the CSI identity service.
type Identity struct {
	csi.UnimplementedIdentityServer
	Controller bool
}

func (Identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: DriverName, VendorVersion: Version}, nil
}

func (i Identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	// Topology tells the controller which node a new volume's first pod will run on
	// (WaitForFirstConsumer), so that node gets a replica of every chunk.
	caps := []*csi.PluginCapability{{Type: &csi.PluginCapability_Service_{
		Service: &csi.PluginCapability_Service{Type: csi.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS},
	}}, {
		// A device takes its volume's new size only when the volume is staged again. Advertised
		// also while the metadata service refuses growth: its refusal names the flag to set.
		Type: &csi.PluginCapability_VolumeExpansion_{
			VolumeExpansion: &csi.PluginCapability_VolumeExpansion{Type: csi.PluginCapability_VolumeExpansion_OFFLINE},
		},
	}}
	if i.Controller {
		caps = append(caps, &csi.PluginCapability{Type: &csi.PluginCapability_Service_{
			Service: &csi.PluginCapability_Service{Type: csi.PluginCapability_Service_CONTROLLER_SERVICE},
		}})
	}
	return &csi.GetPluginCapabilitiesResponse{Capabilities: caps}, nil
}

func (Identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}

// TopologyKey is the topology segment each node reports: its own name. Volumes are reachable
// from every node; the segment only says where a new volume's pod will run.
const TopologyKey = "flaminio.io/node"

// preferredNode is the node Kubernetes picked for the volume's first pod, if any.
func preferredNode(t *csi.TopologyRequirement) string {
	for _, list := range [][]*csi.Topology{t.GetPreferred(), t.GetRequisite()} {
		for _, top := range list {
			if n := top.GetSegments()[TopologyKey]; n != "" {
				return n
			}
		}
	}
	return ""
}

// StorageClass parameters, and their defaults.
const (
	ParamReplicas            = "replicas"            // default 2
	ParamMinISR              = "minIsr"              // default 1
	ParamChunkSize           = "chunkSize"           // default 256Mi; a power of two from 1Mi through 1Gi
	ParamFailureDomain       = "failureDomain"       // default node
	ParamFailureDomainPolicy = "failureDomainPolicy" // default strict

	// The volume's limits (docs/issues/75): decimal, without a suffix. Default 0: unlimited, and for a
	// burst one second of its rate.
	ParamQoSIOPS           = "qosIops"
	ParamQoSBytesPerSecond = "qosBytesPerSecond"
	ParamQoSBurstIOPS      = "qosBurstIops"
	ParamQoSBurstBytes     = "qosBurstBytes"
)

const (
	defaultSize = 1 << 30
)

// Controller is the CSI controller service: volumes are created, deleted and moved between
// nodes in the metadata service, as an administrator identity. Every new volume carries its
// immutable create profile (Raw for block, Ext4 for a filesystem; Ext4 creates FreshFs) and
// every target is placed with PrepareVolumeUse, never an ordinary Attach (docs/issues/79,
// initialization contract). There is no switch back: a filesystem volume published without
// its profile would be sealed Raw for good (79-U6a-R1-1, 79-U7b-2).
type Controller struct {
	csi.UnimplementedControllerServer
	Meta *Meta
}

func (c *Controller) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	var caps []*csi.ControllerServiceCapability
	for _, t := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
	} {
		caps = append(caps, &csi.ControllerServiceCapability{Type: &csi.ControllerServiceCapability_Rpc{
			Rpc: &csi.ControllerServiceCapability_RPC{Type: t},
		}})
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

type volumeParams struct {
	replicas, minISR uint32
	chunk            uint64
	domain, policy   string
	qos              *metav1.QosPolicy // nil: unlimited
}

func parseParams(p map[string]string) (volumeParams, error) {
	out := volumeParams{replicas: 2, minISR: 1, chunk: 256 << 20}
	qos := &metav1.QosPolicy{}
	for k, v := range p {
		var err error
		switch k {
		case ParamReplicas:
			out.replicas, err = parseUint32(v)
		case ParamMinISR:
			out.minISR, err = parseUint32(v)
		case ParamChunkSize:
			out.chunk, err = parseQuantity(v)
		case ParamFailureDomain:
			_, err = parseFailureDomain(v)
			if err == nil {
				out.domain = v
			}
		case ParamFailureDomainPolicy:
			_, err = parseFailureDomainPolicy(v)
			if err == nil {
				out.policy = v
			}
		case ParamQoSIOPS:
			qos.Iops, err = strconv.ParseUint(v, 10, 64)
		case ParamQoSBytesPerSecond:
			qos.BytesPerSecond, err = strconv.ParseUint(v, 10, 64)
		case ParamQoSBurstIOPS:
			qos.BurstIops, err = strconv.ParseUint(v, 10, 64)
		case ParamQoSBurstBytes:
			qos.BurstBytes, err = strconv.ParseUint(v, 10, 64)
		default:
			// The provisioner's own keys are its business; anything else is a typo.
			if strings.HasPrefix(k, "csi.storage.k8s.io/") {
				continue
			}
			err = fmt.Errorf("unknown parameter")
		}
		if err != nil {
			return out, status.Errorf(codes.InvalidArgument, "parameter %s=%q: %v", k, v, err)
		}
	}
	if err := geometry.Parameters(out.chunk, out.replicas, out.minISR); err != nil {
		return out, status.Errorf(codes.InvalidArgument, "parameters: %v", err)
	}
	if !sameQoS(qos, nil) {
		out.qos = qos // the metadata service checks it
	}
	return out, nil
}

// sameQoS compares two policies; an unset one equals all zeros.
func sameQoS(a, b *metav1.QosPolicy) bool {
	return a.GetIops() == b.GetIops() && a.GetBytesPerSecond() == b.GetBytesPerSecond() &&
		a.GetBurstIops() == b.GetBurstIops() && a.GetBurstBytes() == b.GetBurstBytes()
}

func parseFailureDomain(s string) (string, error) {
	switch s {
	case "node", "rack", "zone":
		return s, nil
	default:
		return "", fmt.Errorf("want node, rack or zone")
	}
}

func parseFailureDomainPolicy(s string) (string, error) {
	switch s {
	case "strict", "bestEffort":
		return s, nil
	default:
		return "", fmt.Errorf("want strict or bestEffort")
	}
}

func parseUint32(s string) (uint32, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err
}

// parseQuantity reads sizes such as 256Mi, 1Gi or 1048576.
func parseQuantity(s string) (uint64, error) {
	units := []struct {
		suffix string
		mult   uint64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}}
	for _, u := range units {
		if n, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseUint(n, 10, 64)
			if err != nil {
				return 0, err
			}
			if v > math.MaxUint64/u.mult {
				return 0, fmt.Errorf("quantity overflows uint64")
			}
			return v * u.mult, nil
		}
	}
	return strconv.ParseUint(s, 10, 64)
}

// signedRange returns a capacity range's bounds, zero for one that is not set.
func signedRange(r *csi.CapacityRange) (required, limit int64, err error) {
	required, limit = r.GetRequiredBytes(), r.GetLimitBytes()
	if required < 0 || limit < 0 || limit > 0 && required > limit {
		return 0, 0, status.Error(codes.InvalidArgument, "invalid signed capacity range")
	}
	return required, limit, nil
}

// wholeChunks rounds required, which is not negative, up to whole chunks.
func wholeChunks(required int64, chunk uint64) (uint64, error) {
	n := uint64(required) / chunk
	if uint64(required)%chunk != 0 {
		n++
	}
	if n > math.MaxInt64/chunk {
		return 0, status.Error(codes.OutOfRange, "capacity rounded to chunks overflows int64")
	}
	return n * chunk, nil
}

func (c *Controller) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "no name")
	}
	if req.GetVolumeContentSource() != nil {
		return nil, status.Error(codes.InvalidArgument, "volumes from snapshots or clones are not supported yet")
	}
	profile, err := requestProfile(req.GetVolumeCapabilities())
	if err != nil {
		return nil, err
	}
	p, err := parseParams(req.GetParameters())
	if err != nil {
		return nil, err
	}
	required, limit, err := signedRange(req.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	var size uint64
	if required > 0 {
		if size, err = wholeChunks(required, p.chunk); err != nil {
			return nil, err
		}
	} else {
		size = defaultSize
		if limit > 0 && uint64(limit) < size {
			size = uint64(limit) / p.chunk * p.chunk
		}
	}
	if size < p.chunk || limit > 0 && size > uint64(limit) {
		return nil, status.Error(codes.OutOfRange, "capacity range contains no whole-chunk volume")
	}
	if _, err := geometry.Admit(size, p.chunk, p.replicas, p.minISR); err != nil {
		return nil, status.Errorf(codes.OutOfRange, "unsupported capacity: %v", err)
	}
	desired := &metav1.CreateVolumeRequest{
		Id: req.GetName(), SizeBytes: size, ChunkBytes: p.chunk, Replicas: p.replicas, MinIsr: p.minISR,
		PreferNode:          preferredNode(req.GetAccessibilityRequirements()),
		FailureDomain:       p.domain,
		FailureDomainPolicy: p.policy,
		UseProfile:          metav1.UseProfile(profile),
		Qos:                 p.qos,
	}
	created, err := c.Meta.CreateVolume(ctx, desired)
	v := created.GetVolume()
	switch status.Code(err) {
	case codes.OK:
	case codes.AlreadyExists:
		checked, err := c.Meta.CheckCreateVolume(ctx, &metav1.CheckCreateVolumeRequest{
			Desired: desired, RequiredBytes: required, LimitBytes: limit,
		})
		if status.Code(err) == codes.Unimplemented {
			return nil, status.Error(codes.FailedPrecondition, "metadata service lacks CheckCreateVolume; coordinated service upgrade is required")
		}
		if err != nil {
			return nil, err
		}
		v = checked.GetVolume()
		if checked.GetLegacyIdentity() {
			slog.WarnContext(ctx, "legacy volume retry has only scalar creation identity", "volume", req.GetName())
		}
	case codes.FailedPrecondition:
		return nil, status.Error(codes.ResourceExhausted, status.Convert(err).Message())
	default:
		return nil, err
	}
	if v.GetId() != req.GetName() || v.GetChunkBytes() != p.chunk || v.GetReplicas() != p.replicas || v.GetMinIsr() != p.minISR {
		return nil, status.Error(codes.Internal, "metadata returned incompatible volume geometry")
	}
	// The create profile is immutable identity: a reply with another one is not this volume.
	if v.GetUseProfile() != desired.GetUseProfile() {
		return nil, status.Error(codes.Internal, "metadata returned an incompatible create profile")
	}
	// An older metadata instance ignores the policy, in a create and in the check above. The volume is
	// not deleted: OK may answer a repeat too, and the volume may be in use by now.
	if !sameQoS(v.GetQos(), desired.GetQos()) {
		return nil, status.Errorf(codes.AlreadyExists, "volume %s exists with another QoS policy than the StorageClass asks for. If an older metadata instance created it: "+
			"upgrade every instance, then delete the volume by hand, but only if nothing uses it", req.GetName())
	}
	if _, err := geometry.Admit(v.GetSizeBytes(), v.GetChunkBytes(), v.GetReplicas(), v.GetMinIsr()); err != nil {
		return nil, status.Errorf(codes.Internal, "metadata returned unsupported geometry: %v", err)
	}
	if v.GetSizeBytes() > math.MaxInt64 || v.GetSizeBytes() < uint64(required) {
		return nil, status.Error(codes.Internal, "metadata returned capacity outside the signed range")
	}
	// A repeated creation finds the volume as it is now, and it may have grown.
	if limit > 0 && v.GetSizeBytes() > uint64(limit) {
		return nil, status.Errorf(codes.AlreadyExists, "volume %s exists with %d bytes, above the limit of %d", req.GetName(), v.GetSizeBytes(), limit)
	}
	// No accessible topology: the volume is reachable from every node, so its pods can move
	// anywhere (CSI: unset means equally accessible from all nodes).
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      req.GetName(),
		CapacityBytes: int64(v.GetSizeBytes()),
	}}, nil
}

func (c *Controller) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume id")
	}
	if err := c.Meta.DeleteVolume(ctx, req.GetVolumeId()); err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerExpandVolume grows a volume to at least the required size, by whole chunks, whether
// or not it is attached: a running target keeps the size it attached with. A repeated call goes
// on from the size that is committed (docs/issues/70, S1, S4, S8).
func (c *Controller) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	id := req.GetVolumeId()
	if id == "" || req.GetCapacityRange() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume id and capacity range are required")
	}
	required, limit, err := signedRange(req.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	if vc := req.GetVolumeCapability(); vc != nil { // optional
		if _, _, err := normalizeCapability(vc, false); err != nil {
			return nil, err
		}
	}
	v, err := c.Meta.GetVolumePastOlder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := geometry.Parameters(v.GetChunkBytes(), v.GetReplicas(), v.GetMinIsr()); err != nil || v.GetId() != id {
		return nil, status.Error(codes.Internal, "metadata returned another volume or unsupported geometry")
	}
	if v.GetSizeBytes() < uint64(required) {
		size, err := wholeChunks(required, v.GetChunkBytes())
		if err != nil {
			return nil, err
		}
		if limit > 0 && size > uint64(limit) {
			return nil, status.Error(codes.OutOfRange, "capacity range contains no whole-chunk volume")
		}
		if _, err := domain.AdmitIdentity(size, v.GetChunkBytes(), v.GetReplicas(), v.GetMinIsr()); err != nil {
			return nil, status.Errorf(codes.OutOfRange, "unsupported capacity: %v", err)
		}
		v, err = c.Meta.ExpandVolume(ctx, id, size)
		if status.Code(err) == codes.Unimplemented {
			return nil, status.Error(codes.FailedPrecondition, "the metadata service has no ExpandVolume: upgrade it")
		}
		if err != nil {
			return nil, err
		}
		if v.GetId() != id || v.GetSizeBytes() < size {
			return nil, status.Error(codes.Internal, "metadata returned another volume or a smaller size")
		}
	}
	// Another request may have grown the volume further, so this holds after a growth too.
	if limit > 0 && v.GetSizeBytes() > uint64(limit) {
		return nil, status.Errorf(codes.OutOfRange, "volume %s is %d bytes, above the limit %d: volumes do not shrink", id, v.GetSizeBytes(), limit)
	}
	if v.GetSizeBytes() > math.MaxInt64 {
		return nil, status.Error(codes.Internal, "metadata returned a capacity above int64")
	}
	return &csi.ControllerExpandVolumeResponse{CapacityBytes: int64(v.GetSizeBytes()), NodeExpansionRequired: true}, nil
}

// ControllerPublishVolume makes the node the volume's target in the metadata service, which
// then holds the volume. A repeated publish of a held volume to its target changes nothing. The
// node plugin then starts the target under an epoch of its own (NodeStageVolume).
func (c *Controller) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume and node ids are required")
	}
	vc, _, err := normalizeCapability(req.GetVolumeCapability(), req.GetReadonly())
	if err != nil {
		return nil, err
	}
	v, err := c.prepare(ctx, req.GetVolumeId(), req.GetNodeId(), vc.profile())
	if err != nil {
		return nil, err
	}
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{"epoch": strconv.FormatUint(v.GetEpoch(), 10)},
	}, nil
}

// prepare places the target with PrepareVolumeUse: a FreshFs volume gets a target
// reservation under a new epoch but no token; other states take the ordinary admission,
// sealing Unknown to the requested profile. The same target keeps its epoch while held;
// Reserved and Started work never moves (initialization contract; 79-U3-I2). It issues no
// credential and has no local effect to clean up. The read-only GetVolume supplies the
// incarnation, which Prepare compares, and the immutable create profile, which a capability
// cannot contradict.
func (c *Controller) prepare(ctx context.Context, volume, node string, profile domain.UseProfile) (*metav1.Volume, error) {
	v, err := c.Meta.GetVolumePastOlder(ctx, volume)
	if err != nil {
		return nil, err
	}
	if v.GetId() != volume {
		return nil, status.Error(codes.Internal, "metadata returned another volume")
	}
	first := v.GetInitialization().GetFirstEpoch()
	if first == 0 {
		if v.GetIdentitySchema() != 2 || len(v.GetLegacyIncarnation()) != 16 || bytes.Equal(v.GetLegacyIncarnation(), make([]byte, 16)) {
			return nil, status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires the enrolled legacy incarnation profile")
		}
	} else if len(v.GetLegacyIncarnation()) != 0 {
		return nil, status.Error(codes.FailedPrecondition, "positive FirstEpoch cannot carry a legacy incarnation")
	}
	if created := domain.UseProfile(v.GetUseProfile()); created != domain.UseProfileUnknown && created != profile {
		return nil, status.Error(codes.FailedPrecondition, "capability contradicts the volume's immutable create profile")
	}
	r, err := c.Meta.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{
		Volume: volume, Node: node, FirstEpoch: first, Profile: metav1.UseProfile(profile),
	})
	if err != nil {
		return nil, err
	}
	p := r.GetVolume()
	if p.GetId() != volume || p.GetTarget() != node || p.GetInitialization().GetFirstEpoch() != first || p.GetUseProfile() != v.GetUseProfile() {
		return nil, status.Error(codes.Internal, "metadata returned an incompatible target placement")
	}
	return p, nil
}

// ControllerUnpublishVolume unholds the volume, so that it can be drained while no client uses
// it (docs/issues/17). It stops no target. On a live node, NodeUnstageVolume has already done so.
// On a lost one, nothing can reach it, and nothing needs to: the next attach issues a new epoch,
// which fences the old target on every replica, and its lease runs out
// (docs/replication-protocol.md). A volume that is gone, or that another node holds, needs no
// unhold; after any other failure Kubernetes retries, or the volume would stay held.
func (c *Controller) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume id")
	}
	if !domain.ValidID(req.GetVolumeId()) { // no such volume can exist
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	node := req.GetNodeId()
	if node == "" { // unpublish from whichever node it is
		v, err := c.Meta.GetVolumePastOlder(ctx, req.GetVolumeId())
		if err != nil && status.Code(err) != codes.NotFound {
			return nil, err
		}
		if node = v.GetTarget(); node == "" {
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
	}
	if err := c.Meta.UnholdVolume(ctx, req.GetVolumeId(), node); err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (c *Controller) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume id")
	}
	v, err := c.Meta.GetVolume(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	profile, err := requestProfile(req.GetVolumeCapabilities())
	if err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: status.Convert(err).Message()}, nil
	}
	// The immutable create profile decides; a legacy Unknown one defers to a sealed
	// effective profile. A volume with neither may still take either (79-U6a-4).
	known := domain.UseProfile(v.GetUseProfile())
	if known == domain.UseProfileUnknown {
		known = domain.UseProfile(v.GetInitialization().GetEffectiveProfile())
	}
	if known != domain.UseProfileUnknown && known != profile {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: "capabilities contradict the volume's use profile"}, nil
	}
	return &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
		VolumeCapabilities: req.GetVolumeCapabilities(),
		Parameters:         req.GetParameters(),
	}}, nil
}
