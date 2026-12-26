package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"

	"google.golang.org/grpc"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// txnGuard makes a request depend on something of its caller's. A nil one adds nothing.
type txnGuard struct {
	// before is asked just before each transaction, and returns what more it compares; refused, after
	// one that did not apply. An error ends the request.
	before  func(context.Context) ([]kv.Cmp, error)
	refused func(context.Context) error
}

func (g *txnGuard) txnRev(ctx context.Context, store kv.KV, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	if g == nil {
		return store.TxnRev(ctx, cmps, ops)
	}
	more, err := g.before(ctx)
	if err != nil {
		return 0, false, err
	}
	rev, ok, err := store.TxnRev(ctx, append(cmps, more...), ops)
	if err == nil && !ok {
		err = g.refused(ctx)
	}
	return rev, ok, err
}

// rebuildPort is the service as the rebuild calls it, in the process, for one ownership.
// The rebuild is no caller of the API: it has no identity, only a name for the log.
type rebuildPort struct {
	o *observer
	w *ownership
	// The policy's revision, as the pass read it, and why the step ended before its end.
	policyRev int64
	stale     error
}

// rebuildRun is the rebuild of one ownership.
type rebuildRun struct {
	port *rebuildPort
	r    *rebuild.Rebuilder
	last []nodeProgress
}

// rebuildStep is the observer's step: one step of the rebuild, which starts afresh with each
// ownership.
func (o *observer) rebuildStep(ctx context.Context, w *ownership, policyRev int64) error {
	if w.run == nil {
		p := &rebuildPort{o: o, w: w}
		w.run = &rebuildRun{port: p, r: rebuild.New(p)}
		w.run.r.Log = slog.With("actor", o.actor())
	}
	run, p := w.run, w.run.port
	p.policyRev, p.stale = policyRev, nil
	rep, err := run.r.Step(ctx)
	if errors.Is(err, rebuild.ErrStale) {
		run.r.Log.Info("rebuild step ended: the next pass reads again", "reason", cmp.Or(p.stale, err).Error())
		return nil
	}
	if err != nil {
		return err
	}
	if now := progressOf(rep); !reflect.DeepEqual(now, run.last) {
		run.r.Log.Info("rebuild progress", "nodes", now, "unavailable_volumes", len(rep.UnavailableVolumes))
		run.last = now
	}
	return nil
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

// ended is why the step may ask nothing more, nil while it may.
func (p *rebuildPort) ended() error {
	if !p.o.holds(p.w) {
		return rebuild.ErrOwnershipLost
	}
	return p.stale
}

// guard makes a request depend on the ownership, on the policy, and on one of nodes being failed.
func (p *rebuildPort) guard(nodes ...string) *txnGuard {
	return &txnGuard{
		before: func(ctx context.Context) ([]kv.Cmp, error) {
			if err := p.ended(); err != nil {
				return nil, err
			}
			for _, node := range nodes {
				st, err := p.o.s.readNodeState(ctx, node)
				if err != nil {
					return nil, err
				}
				if st.State == domain.NodeFailed {
					return []kv.Cmp{
						{Key: rebuildObserverKey, Rev: p.w.rev},
						{Key: rebuildPolicyKey, Rev: p.policyRev},
						{Key: nodeStateKey(node), Rev: st.rev},
					}, nil
				}
			}
			p.stale = fmt.Errorf("%w: none of the nodes %q is failed any more", rebuild.ErrStale, nodes)
			return nil, p.stale
		},
		refused: func(ctx context.Context) error {
			if !p.o.stillOwner(ctx, p.w) {
				return p.ended()
			}
			policy, err := p.o.s.readPolicy(ctx)
			if err == nil && policy.rev != p.policyRev {
				p.stale = fmt.Errorf("%w: the policy changed", rebuild.ErrStale)
				err = p.stale
			}
			return err
		},
	}
}

func ownedCall[Q, A any](ctx context.Context, p *rebuildPort, f func(context.Context, Q) (A, error), q Q) (A, error) {
	var none A
	if err := p.ended(); err != nil {
		return none, err
	}
	a, err := f(context.WithValue(ctx, actorKey{}, p.o.actor()), q)
	if err != nil {
		if end := p.ended(); end != nil {
			return none, end // without the status that the service made of it
		}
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

func (p *rebuildPort) ReadIdentityVolumePage(ctx context.Context, q *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	return ownedCall(ctx, p, p.o.s.ReadIdentityVolumePage, q)
}

func (p *rebuildPort) MoveReplica(ctx context.Context, q *metav1.MoveReplicaRequest, _ ...grpc.CallOption) (*metav1.MoveReplicaResponse, error) {
	return ownedCall(ctx, p, func(ctx context.Context, q *metav1.MoveReplicaRequest) (*metav1.MoveReplicaResponse, error) {
		return p.o.s.moveIdentityReplica(ctx, q, p.guard(q.GetFromRef().GetNode()))
	}, q)
}

func (p *rebuildPort) AttachMaintenance(ctx context.Context, q *metav1.AttachMaintenanceRequest, _ ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error) {
	return ownedCall(ctx, p, func(ctx context.Context, q *metav1.AttachMaintenanceRequest) (*metav1.AttachMaintenanceResponse, error) {
		return p.o.s.attachMaintenance(ctx, q, p.guard(rebuild.LostNodes(ctx)...))
	}, q)
}
