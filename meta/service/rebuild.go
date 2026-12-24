package service

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/meta/kv"
)

// txnGuard makes a request depend on something of its caller's: its transactions compare cmp too.
// A nil one adds nothing.
type txnGuard struct {
	cmp kv.Cmp
	// before is asked just before each transaction, refused after one that did not apply. An error
	// ends the request.
	before  func() error
	refused func(context.Context) error
}

func (g *txnGuard) txnRev(ctx context.Context, store kv.KV, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	if g == nil {
		return store.TxnRev(ctx, cmps, ops)
	}
	if err := g.before(); err != nil {
		return 0, false, err
	}
	rev, ok, err := store.TxnRev(ctx, append(cmps, g.cmp), ops)
	if err == nil && !ok {
		err = g.refused(ctx)
	}
	return rev, ok, err
}

// rebuildPort is the service as the rebuild calls it, in the process, for one ownership at a time.
// The rebuild is no caller of the API: it has no identity, only a name for the log.
type rebuildPort struct {
	o *observer
	w *ownership
}

// newRebuildStep returns the observer's step: one step of the rebuild, which starts afresh with each
// ownership.
func newRebuildStep(o *observer) func(context.Context, int64) error {
	p := &rebuildPort{o: o}
	r := rebuild.New(p)
	r.Log = slog.With("actor", o.actor())
	var last []nodeProgress
	return func(ctx context.Context, ownerRev int64) error {
		if p.w == nil || p.w.rev != ownerRev {
			w := o.current()
			if w == nil || w.rev != ownerRev {
				return rebuild.ErrOwnershipLost
			}
			p.w, last = w, nil
			r.Reset()
		}
		rep, err := r.Step(ctx)
		if err != nil {
			return err
		}
		if now := progressOf(rep); !reflect.DeepEqual(now, last) {
			r.Log.Info("rebuild progress", "nodes", now, "unavailable_volumes", len(rep.UnavailableVolumes))
			last = now
		}
		return nil
	}
}

// nodeProgress is the counts of a failed node's report, logged when they change.
type nodeProgress struct {
	Node         string                 `json:"node"`
	Reprotected  bool                   `json:"reprotected"`
	LostReplicas int                    `json:"lost_replicas"`
	MovesPending int                    `json:"moves_pending"`
	MovesToNode  int                    `json:"moves_to_node"`
	Blocked      map[rebuild.Reason]int `json:"blocked,omitempty"`
}

func progressOf(rep rebuild.Report) []nodeProgress {
	var out []nodeProgress
	for _, n := range rep.Nodes {
		p := nodeProgress{Node: n.Node, Reprotected: n.Reprotected, LostReplicas: n.LostReplicas, MovesPending: n.MovesPending, MovesToNode: n.MovesToNode}
		for _, b := range n.Blocked {
			if p.Blocked == nil {
				p.Blocked = map[rebuild.Reason]int{}
			}
			p.Blocked[b.Reason] = b.Chunks
		}
		out = append(out, p)
	}
	return out
}

func (p *rebuildPort) owned() error {
	if !p.o.holds(p.w) {
		return status.Error(codes.Aborted, rebuild.ErrOwnershipLost.Error())
	}
	return nil
}

func (p *rebuildPort) guard() *txnGuard {
	return &txnGuard{
		cmp:    kv.Cmp{Key: rebuildObserverKey, Rev: p.w.rev},
		before: p.owned,
		refused: func(ctx context.Context) error {
			p.o.stillOwner(ctx, p.w)
			return p.owned()
		},
	}
}

func ownedCall[Q, A any](ctx context.Context, p *rebuildPort, f func(context.Context, Q) (A, error), q Q) (A, error) {
	var none A
	if err := p.owned(); err != nil {
		return none, rebuild.ErrOwnershipLost
	}
	a, err := f(context.WithValue(ctx, actorKey{}, p.o.actor()), q)
	if err != nil && p.owned() != nil {
		return none, fmt.Errorf("%w: %v", rebuild.ErrOwnershipLost, err)
	}
	return a, err
}

func (p *rebuildPort) ListNodes(ctx context.Context, q *metav1.ListNodesRequest, _ ...grpc.CallOption) (*metav1.ListNodesResponse, error) {
	return ownedCall(ctx, p, p.o.s.ListNodes, q)
}

func (p *rebuildPort) ListVolumes(ctx context.Context, q *metav1.ListVolumesRequest, _ ...grpc.CallOption) (*metav1.ListVolumesResponse, error) {
	return ownedCall(ctx, p, p.o.s.ListVolumes, q)
}

func (p *rebuildPort) GetVolume(ctx context.Context, q *metav1.GetVolumeRequest, _ ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	return ownedCall(ctx, p, p.o.s.GetVolume, q)
}

func (p *rebuildPort) MoveReplica(ctx context.Context, q *metav1.MoveReplicaRequest, _ ...grpc.CallOption) (*metav1.MoveReplicaResponse, error) {
	return ownedCall(ctx, p, func(ctx context.Context, q *metav1.MoveReplicaRequest) (*metav1.MoveReplicaResponse, error) {
		return p.o.s.moveIdentityReplica(ctx, q, p.guard())
	}, q)
}

func (p *rebuildPort) AttachMaintenance(ctx context.Context, q *metav1.AttachMaintenanceRequest, _ ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error) {
	return ownedCall(ctx, p, func(ctx context.Context, q *metav1.AttachMaintenanceRequest) (*metav1.AttachMaintenanceResponse, error) {
		return p.o.s.attachMaintenance(ctx, q, p.guard())
	}, q)
}
