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

// DialMeta connects (lazily) to the given instances over mutual TLS, as the identity in files.
func DialMeta(endpoints []string, files pki.Files) (*Meta, error) {
	cfg, err := files.ClientConfig()
	if err != nil {
		return nil, err
	}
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
	var (
		v   T
		err error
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
		m.preferred.Store(int32(i))
		return v, err
	}
	return v, err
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
	r, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.GetVolumeResponse, error) {
		return c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	})
	if err != nil && status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "paged") {
		return m.readPagedVolume(ctx, id, 0, nil)
	}
	return r.GetVolume(), err
}

func (m *Meta) readPagedVolume(ctx context.Context, id string, firstEpoch uint64, lid []byte) (*metav1.Volume, error) {
	var (
		header      *metav1.Volume
		chunks      []*metav1.ChunkMeta
		headerRev   int64
		gateRev     int64
		next        uint32
		discovered  = firstEpoch
		incarnation = lid
	)
	for {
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
			headerRev, gateRev = page.GetHeaderRevision(), page.GetReplicaGateRevision()
			discovered, incarnation = header.GetFirstEpoch(), header.GetLegacyIncarnation()
			if discovered == 0 && len(incarnation) != 16 {
				return nil, status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires the enrolled legacy incarnation")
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
		}
		if page.GetComplete() {
			header.Chunks = chunks
			header.PagedLegacy = true
			return header, nil
		}
		if page.GetNextChunk() != uint32(len(chunks)) {
			return nil, status.Error(codes.FailedPrecondition, "paged volume next chunk does not follow the assembled rows")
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

func (m *Meta) DeleteVolume(ctx context.Context, id string) error {
	_, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.DeleteVolumeResponse, error) {
		return c.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id})
	})
	return err
}

func (m *Meta) nodeStore(ctx context.Context, node string) (string, uint64, error) {
	nodes, err := m.ListNodes(ctx)
	if err != nil {
		return "", 0, err
	}
	for _, n := range nodes {
		if n.GetId() != node {
			continue
		}
		if n.GetStoreUuid() == "" || n.GetStoreGeneration() == 0 {
			return "", 0, status.Error(codes.FailedPrecondition, "node has no observed store identity")
		}
		return n.GetStoreUuid(), n.GetStoreGeneration(), nil
	}
	return "", 0, status.Error(codes.NotFound, "node is not registered")
}

func (m *Meta) ListTombstones(ctx context.Context, node string) ([]*metav1.Tombstone, error) {
	uuid, gen, err := m.nodeStore(ctx, node)
	if err != nil {
		return nil, err
	}
	var (
		out    []*metav1.Tombstone
		cursor []byte
	)
	for range 1024 {
		r, err := metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.ListTombstonesResponse, error) {
			return c.ListTombstones(ctx, &metav1.ListTombstonesRequest{
				Node: node, Ref: &metav1.ReplicaRef{Node: node, DeviceUuid: uuid},
				ObservedStoreGeneration: gen, Limit: 32, Cursor: cursor,
			})
		})
		if err != nil {
			return nil, err
		}
		out = append(out, r.GetTombstones()...)
		if r.GetComplete() {
			return out, nil
		}
		if len(r.GetNextCursor()) == 0 || bytes.Equal(r.GetNextCursor(), cursor) {
			return nil, status.Error(codes.FailedPrecondition, "tombstone list cursor did not advance")
		}
		cursor = r.GetNextCursor()
	}
	return nil, status.Error(codes.ResourceExhausted, "tombstone list exceeded its page bound")
}

func (m *Meta) ConfirmDeletion(ctx context.Context, t *metav1.Tombstone, node string) error {
	_, gen, err := m.nodeStore(ctx, node)
	if err != nil {
		return err
	}
	if t.GetRef() == nil || t.GetRef().GetNode() != node {
		return status.Error(codes.FailedPrecondition, "tombstone confirmation requires the listed exact ref")
	}
	_, err = metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.ConfirmDeletionResponse, error) {
		return c.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{
			Volume: t.GetVolume(), Node: node, Ref: t.GetRef(), FirstEpoch: t.GetFirstEpoch(),
			ObservedStoreGeneration: gen, ExpectedRootRevision: t.GetRootRevision(),
			ExpectedRefRevision: t.GetRefRevision(), DeletionOperation: t.GetDeletionOperation(),
			LegacyIncarnation: t.GetLegacyIncarnation(),
		})
	})
	return err
}

func (m *Meta) Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.AttachResponse, error) {
		return c.Attach(ctx, r)
	})
}

func (m *Meta) PrepareVolumeUse(ctx context.Context, r *metav1.PrepareVolumeUseRequest) (*metav1.VolumeResponse, error) {
	return metaCall(ctx, m, func(ctx context.Context, c metav1.MetadataServiceClient) (*metav1.VolumeResponse, error) {
		return c.PrepareVolumeUse(ctx, r)
	})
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
