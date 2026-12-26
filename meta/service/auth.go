package service

import (
	"context"
	"crypto/ed25519"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/pkg/pki"
)

// Options configure the service.
type Options struct {
	// Nodes stay alive this long after a heartbeat.
	TTL time.Duration
	// Callers must present a certificate with an identity in this trust domain. Empty turns
	// authentication off: for tests and explicitly insecure development servers only.
	TrustDomain string
	// Signs capability tokens. Nil: Attach issues none.
	TokenKey ed25519.PrivateKey
	// ExpandVolume grows volumes. Off, it refuses every request.
	VolumeExpansion bool
	// CreateVolume accepts new volumes with QoS limits. Existing ones do not depend on it.
	QoS bool
}

type identityKey struct{}

// callerOf returns the authenticated caller, if authentication is on.
func callerOf(ctx context.Context) (pki.Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(pki.Identity)
	return id, ok
}

// Authorize is the gRPC interceptor that authenticates the caller from its TLS certificate and
// applies each method's caller rule (see meta.proto). ChangeIsr's rule, that the caller is the
// volume's current target, needs the volume, so the method checks it itself; so does GetVolume, which
// refuses a limited volume to an io caller that does not enforce limits.
func (s *Service) Authorize(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if s.opts.TrustDomain == "" {
		return handler(ctx, req)
	}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no peer")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "not a TLS connection")
	}
	id, err := pki.PeerIdentity(tlsInfo.State, s.opts.TrustDomain)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	admin := id.Admin != ""
	isNode := func(node string) bool {
		return node != "" && id.Node == node && (id.Component == "agent" || id.Component == "io")
	}
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	var allowed bool
	switch method {
	case "CreateVolume", "CheckCreateVolume", "DeleteVolume", "MoveReplica", "DrainNode", "CheckDrain", "PrepareVolumeUse",
		"UnholdVolume", "AttachMaintenance", "ForgetNode", "SetNodeState", "SetRebuildPolicy", "InitCapacity", "ExpandVolume":
		allowed = admin
	case "ReserveInitialization", "StartInitialization", "FinishInitialization":
		r := req.(*metav1.InitializationRequest)
		allowed = id.Component == "agent" && id.Node != "" && id.Node == r.GetNode()
	case "GetInitialization":
		r := req.(*metav1.InitializationRequest)
		allowed = admin || (id.Component == "agent" && id.Node != "" && id.Node == r.GetNode())
	case "Attach":
		// A node's agent restarts its own target under a new epoch; the service checks that
		// it is the target.
		r := req.(*metav1.AttachRequest)
		allowed = admin || (r.GetOnlyIfTarget() && id.Node == r.GetNode() && id.Component == "agent")
	case "AttachIdentityVolume":
		r := req.(*metav1.AttachIdentityVolumeRequest)
		allowed = admin || (r.GetOnlyIfTarget() && id.Node == r.GetNode() && id.Component == "agent")
	case "StartMaintenance":
		allowed = id.Component == "io" && id.Node != "" && id.Node == req.(*metav1.StartMaintenanceRequest).GetNode()
	case "EndMaintenance":
		allowed = id.Component == "io" && id.Node != "" && id.Node == req.(*metav1.EndMaintenanceRequest).GetNode()
	case "ListMaintenance":
		allowed = admin || (id.Component == "io" && id.Node != "" && id.Node == req.(*metav1.ListMaintenanceRequest).GetNode())
	case "RegisterNode":
		allowed = admin || isNode(req.(*metav1.RegisterNodeRequest).GetNode().GetId())
	case "NodeHeartbeat":
		r := req.(*metav1.NodeHeartbeatRequest)
		allowed = admin && r.GetCapacity() == nil || (id.Component == "io" && id.Node != "" && id.Node == r.GetNode())
	case "ListTombstones":
		r := req.(*metav1.ListTombstonesRequest)
		node := r.GetNode()
		if r.GetRef() != nil {
			node = r.GetRef().GetNode()
		}
		allowed = admin || (id.Component == "io" && id.Node == node)
	case "ConfirmDeletion":
		r := req.(*metav1.ConfirmDeletionRequest)
		node := r.GetNode()
		if r.GetRef() != nil {
			node = r.GetRef().GetNode()
		}
		allowed = admin || (id.Component == "io" && id.Node == node)
	case "ListReleases":
		allowed = admin || (id.Node != "" && id.Component == "io" && id.Node == req.(*metav1.ListReleasesRequest).GetRef().GetNode())
	case "ConfirmRelease":
		allowed = id.Node != "" && id.Component == "io" && id.Node == req.(*metav1.ConfirmReleaseRequest).GetRef().GetNode()
	case "GetVolume", "ListNodes", "ListVolumes", "ReadIdentityVolumePage":
		allowed = true
	case "ChangeIsr", "ReplaceReplicaStore":
		allowed = id.Node != "" && id.Component == "io"
	case "CompleteInitialReplicas", "OpenReplicaGrant", "ReadReplicaGrantPage", "FinishReplicaGrant", "CancelReplicaGrant", "ObserveEnrollmentStore":
		allowed = id.Node != "" && id.Component == "io"
		if method == "OpenReplicaGrant" {
			allowed = allowed && id.Node == req.(*metav1.OpenReplicaGrantRequest).GetNode()
		}
		if method == "CompleteInitialReplicas" {
			ref := req.(*metav1.CompleteInitialReplicasRequest).GetRef()
			allowed = allowed && ref != nil && id.Node == ref.GetNode()
		}
		if method == "ObserveEnrollmentStore" {
			allowed = allowed && id.Node == req.(*metav1.ObserveEnrollmentStoreRequest).GetNode()
		}
	case "BeginStoreEnrollment", "InventoryStores", "EnrollStores", "GetEnrollmentItem", "CorrectStoreEnrollment", "VerifyStoreEnrollment", "ActivateStoreIdentity", "GetStoreEnrollment":
		allowed = admin
	}
	if !allowed {
		return nil, status.Errorf(codes.PermissionDenied, "%s may not call %s", id, method)
	}
	return handler(context.WithValue(ctx, identityKey{}, id), req)
}
