package csi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/pkg/geometry"
	"github.com/flaminio/flaminio/pkg/pki"
)

// attemptTimeout bounds one call on one endpoint: an instance cut off by a partition does not
// refuse, it just never answers.
const attemptTimeout = 10 * time.Second

// Meta is a client of the metadata service that tries each instance in turn, starting with
// the last one that answered.
type Meta struct {
	conns     []*grpc.ClientConn
	clients   []metav1.MetadataServiceClient
	preferred atomic.Int32
}

// DialMeta connects (lazily) to the given instances over mutual TLS, as the identity in files,
// which it watches for a renewed certificate until ctx ends. A server must have a metadata
// service's identity in the same trust domain.
func DialMeta(ctx context.Context, endpoints []string, files pki.Files) (*Meta, error) {
	pair, err := files.Watch(ctx, "csi")
	if err != nil {
		return nil, err
	}
	cfg := pair.ClientConfig()
	cfg.VerifyConnection = pki.VerifyMeta(pair.TrustDomain())
	return dialMeta(endpoints, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
}

func dialMeta(endpoints []string, opts ...grpc.DialOption) (*Meta, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("no metadata service endpoints")
	}
	m := &Meta{}
	opts = append(opts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(geometry.MetadataBytes)))
	for _, e := range endpoints {
		c, err := grpc.NewClient(e, opts...)
		if err != nil {
			m.Close()
			return nil, fmt.Errorf("%s: %w", e, err)
		}
		m.conns = append(m.conns, c)
		m.clients = append(m.clients, metav1.NewMetadataServiceClient(c))
	}
	return m, nil
}

func (m *Meta) Close() {
	for _, c := range m.conns {
		_ = c.Close()
	}
}

// metaCall makes one call, moving on to the next instance when one does not answer.
func metaCall[T any](ctx context.Context, m *Meta, f func(context.Context, metav1.MetadataServiceClient) (T, error)) (T, error) {
	return metaCallPast(ctx, m, func(T, error) bool { return false }, f)
}

// olderError reports whether err is an answer of an instance older than UnholdVolume: it lacks
// the call, or refuses the mark in the volume's record as damage (docs/issues/17, S19).
func olderError(err error) bool {
	c := status.Code(err)
	return c == codes.Unimplemented || c == codes.DataLoss
}

// metaCallPast is metaCall, except that it also moves on when older says that the answer is an
// older instance's, and never prefers that instance. The call must be safe to repeat. Damage
// that every instance reports is real, and returned as it is.
func metaCallPast[T any](ctx context.Context, m *Meta, older func(T, error) bool, f func(context.Context, metav1.MetadataServiceClient) (T, error)) (T, error) {
	var (
		v           T
		err, damage error
		old, lost   int
	)
	first := int(m.preferred.Load())
	for k := range m.clients {
		i := (first + k) % len(m.clients)
		actx, cancel := context.WithTimeout(ctx, attemptTimeout)
		v, err = f(actx, m.clients[i])
		cancel()
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
			if ctx.Err() != nil {
				return v, err
			}
			continue
		}
		if older(v, err) {
			old++
			if status.Code(err) == codes.DataLoss {
				lost++
				damage = err
			}
			continue
		}
		m.preferred.Store(int32(i))
		return v, err
	}
	if old == 0 {
		return v, err
	}
	var none T
	switch {
	case lost == len(m.clients):
		return none, damage
	case damage != nil:
		return none, status.Errorf(codes.Unavailable, "the volume's record is damaged, or the metadata service is older than this driver: %s", status.Convert(damage).Message())
	}
	return none, status.Error(codes.Unavailable, "the metadata service is older than this driver")
}

func (m *Meta) CreateVolume(ctx context.Context, r *metav1.CreateVolumeRequest) (*metav1.CreateVolumeResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.CreateVolumeResponse, error) {
		return c.CreateVolume(ctx, r)
	})
}

func (m *Meta) CheckCreateVolume(ctx context.Context, r *metav1.CheckCreateVolumeRequest) (*metav1.CheckCreateVolumeResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.CheckCreateVolumeResponse, error) {
		return c.CheckCreateVolume(ctx, r)
	})
}

func (m *Meta) GetVolume(ctx context.Context, id string) (*metav1.Volume, error) {
	return m.getVolume(ctx, id, func(*metav1.GetVolumeResponse, error) bool { return false })
}

// GetVolumePastOlder is GetVolume for a volume that may be unheld, which an older instance
// cannot read.
func (m *Meta) GetVolumePastOlder(ctx context.Context, id string) (*metav1.Volume, error) {
	return m.getVolume(ctx, id, func(_ *metav1.GetVolumeResponse, err error) bool { return olderError(err) })
}

func (m *Meta) getVolume(ctx context.Context, id string, older func(*metav1.GetVolumeResponse, error) bool) (*metav1.Volume, error) {
	r, err := metaCallPast(ctx, m, older, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.GetVolumeResponse, error) {
		return c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	})
	if err != nil && status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "paged") {
		return m.readPagedVolume(ctx, id, 0, nil)
	}
	return r.GetVolume(), err
}

func (m *Meta) readPagedVolume(ctx context.Context, id string, firstEpoch uint64, lid []byte) (*metav1.Volume, error) {
	return m.readPagedVolumePinned(ctx, id, firstEpoch, lid, 0, 0)
}

func validLegacyIncarnation(lid []byte) bool {
	return len(lid) == 16 && canonicalBootUUID(uuidText(lid))
}

func (m *Meta) readPagedVolumePinned(ctx context.Context, id string, firstEpoch uint64, lid []byte, headerRev, gateRev int64) (*metav1.Volume, error) {
	var (
		header      *metav1.Volume
		chunks      []*metav1.ChunkMeta
		next        uint32
		discovered  = firstEpoch
		incarnation = lid
		pages       int
	)
	if firstEpoch == 0 && len(lid) != 0 && !validLegacyIncarnation(lid) {
		return nil, status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires a canonical nonzero legacy incarnation")
	}
	for {
		pages++
		if pages > 65536 {
			return nil, status.Error(codes.ResourceExhausted, "paged volume assembly exceeded its page bound")
		}
		page, err := m.ReadIdentityVolumePage(ctx, &metav1.ReadIdentityVolumePageRequest{
			Volume: id, FirstEpoch: discovered, NextChunk: next, Limit: 128,
			ExpectedHeaderRevision: headerRev, ExpectedReplicaGateRevision: gateRev,
			LegacyIncarnation: incarnation,
		})
		if err != nil {
			return nil, err
		}
		if page.GetHeader() == nil || page.GetHeaderRevision() == 0 || page.GetReplicaGateRevision() == 0 {
			return nil, status.Error(codes.FailedPrecondition, "paged volume page has no committed header")
		}
		if header == nil {
			header = page.GetHeader()
			if headerRev == 0 {
				headerRev, gateRev = page.GetHeaderRevision(), page.GetReplicaGateRevision()
			} else if page.GetHeaderRevision() != headerRev || page.GetReplicaGateRevision() != gateRev {
				return nil, status.Error(codes.Aborted, "paged volume page predicates changed")
			}
			discovered, incarnation = header.GetFirstEpoch(), header.GetLegacyIncarnation()
			if discovered == 0 && !validLegacyIncarnation(incarnation) {
				return nil, status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires a canonical nonzero legacy incarnation")
			}
		} else if page.GetHeaderRevision() != headerRev || page.GetReplicaGateRevision() != gateRev ||
			page.GetHeader().GetFirstEpoch() != discovered || !bytes.Equal(page.GetHeader().GetLegacyIncarnation(), incarnation) {
			return nil, status.Error(codes.Aborted, "paged volume page predicates changed")
		}
		for _, row := range page.GetChunks() {
			if row.GetIndex() != uint32(len(chunks)) || row.GetChunk() == nil {
				return nil, status.Error(codes.FailedPrecondition, "paged volume page is not contiguous")
			}
			chunks = append(chunks, row.GetChunk())
			if len(chunks) > 65536 {
				return nil, status.Error(codes.ResourceExhausted, "paged volume exceeds 65536 chunks")
			}
		}
		if page.GetComplete() {
			header.Chunks = chunks
			header.PagedLegacy = true
			return header, nil
		}
		if page.GetNextChunk() <= next || page.GetNextChunk() != uint32(len(chunks)) {
			return nil, status.Error(codes.FailedPrecondition, "paged volume next chunk does not advance")
		}
		next = page.GetNextChunk()
	}
}

func (m *Meta) ReadIdentityVolumePage(ctx context.Context, r *metav1.ReadIdentityVolumePageRequest) (*metav1.ReadIdentityVolumePageResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.ReadIdentityVolumePageResponse, error) {
		return c.ReadIdentityVolumePage(ctx, r)
	})
}

func (m *Meta) AttachIdentityVolume(ctx context.Context, r *metav1.AttachIdentityVolumeRequest) (*metav1.AttachIdentityVolumeResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.AttachIdentityVolumeResponse, error) {
		return c.AttachIdentityVolume(ctx, r)
	})
}

// ExpandVolume grows a volume to at least size. An instance that takes over a call cut short goes
// on from the steps already committed.
func (m *Meta) ExpandVolume(ctx context.Context, id string, size uint64) (*metav1.Volume, error) {
	r, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.ExpandVolumeResponse, error) {
		return c.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: id, SizeBytes: size})
	})
	return r.GetVolume(), err
}

func (m *Meta) DeleteVolume(ctx context.Context, id string) error {
	_, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.DeleteVolumeResponse, error) {
		return c.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id})
	})
	return err
}

func (m *Meta) Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.AttachResponse, error) {
		return c.Attach(ctx, r)
	})
}

// PrepareVolumeUse publishes a volume. The answer's volume is held, or it is an older instance's,
// which changes nothing when an unheld record names the node already.
func (m *Meta) PrepareVolumeUse(ctx context.Context, r *metav1.PrepareVolumeUseRequest) (*metav1.VolumeResponse, error) {
	older := func(r *metav1.VolumeResponse, err error) bool {
		return olderError(err) || err == nil && !r.GetVolume().GetHeld()
	}
	return metaCallPast(ctx, m, older, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.VolumeResponse, error) {
		return c.PrepareVolumeUse(ctx, r)
	})
}

// UnholdVolume records that the client's attach on node has ended. It changes nothing, without
// an error, when node does not hold the volume.
func (m *Meta) UnholdVolume(ctx context.Context, volume, node string) error {
	older := func(_ *metav1.UnholdVolumeResponse, err error) bool { return olderError(err) }
	_, err := metaCallPast(ctx, m, older, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.UnholdVolumeResponse, error) {
		return c.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: volume, Node: node})
	})
	return err
}

func (m *Meta) ReserveInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.InitializationResponse, error) {
		return c.ReserveInitialization(ctx, r)
	})
}

func (m *Meta) GetInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.InitializationResponse, error) {
		return c.GetInitialization(ctx, r)
	})
}

func (m *Meta) StartInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	// An unknown Start outcome consumes automatic recovery. Dispatch once to the last
	// preferred endpoint; replaying it elsewhere must never recover formatting permission.
	actx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	return m.clients[int(m.preferred.Load())].StartInitialization(actx, r)
}

func (m *Meta) FinishInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.VolumeResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.VolumeResponse, error) {
		return c.FinishInitialization(ctx, r)
	})
}

func (m *Meta) ListNodes(ctx context.Context) ([]*metav1.Node, error) {
	r, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.ListNodesResponse, error) {
		return c.ListNodes(ctx, &metav1.ListNodesRequest{})
	})
	return r.GetNodes(), err
}

func (m *Meta) RegisterNode(ctx context.Context, n *metav1.Node) error {
	_, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.RegisterNodeResponse, error) {
		return c.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: n})
	})
	return err
}
