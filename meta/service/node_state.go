package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// The keys of the node states and of the rebuild (docs/issues/45). No admission compares a node's
// state: the placement gate, bumped by every write into or out of failed, covers them all.
const (
	nodeStatePrefix    = prefix + "node-state/"
	rebuildPolicyKey   = prefix + "rebuild-policy"
	rebuildClockKey    = prefix + "rebuild-clock"
	rebuildObserverKey = prefix + "rebuild-observer"
)

func nodeStateKey(node string) string { return nodeStatePrefix + node }

func isWitness(labels map[string]string) bool {
	_, ok := labels[WitnessLabel]
	return ok
}

// hasState reports whether a node has a state: all but a witness, which is labelled one and has no
// store. The label alone does not do: one put on a data node before the store identity was activated
// is still there.
func hasState(labels map[string]string, store bool) bool { return store || !isWitness(labels) }

// nodeHasState reads whether a labelled node has a store. No compare is needed for one that has: the
// record of a store is never removed.
func (s *Service) nodeHasState(ctx context.Context, node string, labels map[string]string) (bool, error) {
	if !isWitness(labels) {
		return true, nil
	}
	_, store, err := s.kv.Get(ctx, storeLifetimeKey(node))
	return hasState(labels, store), err
}

// storedState is a node's state as read, with its record's revision, 0 without one. If the record
// cannot be read, err says why and the state is none: no transition but Fail applies to it.
type storedState struct {
	domain.NodeStateRecord
	rev int64
	err error
}

func stateOf(e kv.Entry, ok bool) storedState {
	if !ok {
		return storedState{NodeStateRecord: domain.AbsentNodeState()}
	}
	r, err := domain.DecodeNodeState(e.Value)
	return storedState{NodeStateRecord: r, rev: e.Rev, err: err}
}

func (s *Service) readNodeState(ctx context.Context, node string) (storedState, error) {
	e, ok, err := s.kv.Get(ctx, nodeStateKey(node))
	if err != nil {
		return storedState{}, err
	}
	return stateOf(e, ok), nil
}

// fill sets the state fields of a data node.
func (st storedState) fill(n *metav1.Node) {
	n.StateRevision = uint64(st.rev)
	if st.err != nil {
		n.State, n.StateReason = metav1.NodeState_NODE_STATE_UNSPECIFIED, "the state record cannot be read"
		return
	}
	n.State = map[string]metav1.NodeState{
		domain.NodeActive:  metav1.NodeState_NODE_STATE_ACTIVE,
		domain.NodeMissing: metav1.NodeState_NODE_STATE_MISSING,
		domain.NodeFailed:  metav1.NodeState_NODE_STATE_FAILED,
	}[st.State]
	n.StateSinceUnixMs, n.StateReason, n.StateActor = st.SinceUnixMs, st.Reason, st.Actor
}

// storedPolicy is the rebuild policy as read. One that cannot be read is the zero policy: off.
type storedPolicy struct {
	domain.RebuildPolicy
	rev int64
	err error
}

func (s *Service) readPolicy(ctx context.Context) (storedPolicy, error) {
	e, ok, err := s.kv.Get(ctx, rebuildPolicyKey)
	if err != nil {
		return storedPolicy{}, err
	}
	if !ok {
		return storedPolicy{RebuildPolicy: domain.DefaultRebuildPolicy()}, nil
	}
	p, err := domain.DecodeRebuildPolicy(e.Value)
	return storedPolicy{RebuildPolicy: p, rev: e.Rev, err: err}, nil
}

// readCredit returns the stored credit of the rebuild clock, and the clock's revision: 0 and 0
// before its first write.
func (s *Service) readCredit(ctx context.Context) (uint64, int64, error) {
	c, rev, err := s.readClock(ctx)
	return c.CreditedUs, rev, err
}

// readClock returns the zero clock and revision before the first write.
func (s *Service) readClock(ctx context.Context) (domain.RebuildClock, int64, error) {
	e, ok, err := s.kv.Get(ctx, rebuildClockKey)
	if err != nil || !ok {
		return domain.RebuildClock{}, 0, err
	}
	c, err := domain.DecodeRebuildClock(e.Value)
	if err != nil {
		return domain.RebuildClock{}, 0, status.Error(codes.DataLoss, err.Error())
	}
	return c, e.Rev, nil
}

// nodeView is what a transition is decided on. Its transaction compares all of it but the
// liveness: a transition that depends on that adds aliveCmp.
type nodeView struct {
	id        string
	state     storedState
	forgotten bool
	alive     bool
	aliveRev  int64
}

func (v nodeView) aliveCmp() kv.Cmp { return kv.Cmp{Key: aliveKey(v.id), Rev: v.aliveRev} }

// transition returns the next state, whether it differs from the present one, and what the write
// compares besides the view.
type transition func(v nodeView) (next domain.NodeStateRecord, changed bool, extra []kv.Cmp, err error)

type transitionResult int

const (
	transitionUnchanged transitionResult = iota
	transitionCommitted
	transitionLost // something it compared changed: nothing written
)

// txnOf is a TxnRev that puts value at key and compares its revision. The store sends a transaction again
// whose answer it lost: if that one had committed, the second is refused. A refusal is then taken for
// a commit if key holds just this value.
func (s *Service) txnOf(ctx context.Context, key string, value []byte, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	rev, applied, err := s.kv.TxnRev(ctx, cmps, ops)
	if err != nil || applied {
		return rev, applied, err
	}
	e, ok, err := s.kv.Get(ctx, key)
	if err != nil || !ok || !bytes.Equal(e.Value, value) || slices.Contains(cmps, kv.Cmp{Key: key, Rev: e.Rev}) {
		return 0, false, err
	}
	return e.Rev, true, nil
}

// changeNodeState tries a transition of a data node's state once. The view returned has the state
// after it.
func (s *Service) changeNodeState(ctx context.Context, node string, decide transition) (nodeView, transitionResult, error) {
	v := nodeView{id: node}
	fail := func(err error) (nodeView, transitionResult, error) { return v, transitionUnchanged, err }
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return fail(err)
	}
	gateRev, err := s.readPlacementGate(ctx)
	if err != nil {
		return fail(err)
	}
	ne, ok, err := s.kv.Get(ctx, nodeKey(node))
	if err != nil {
		return fail(err)
	}
	if err := s.checkDataNode(ctx, node, ne, ok); err != nil {
		return fail(err)
	}
	forgotten, markRev, err := s.readForgotten(ctx)
	if err != nil {
		return fail(err)
	}
	v.forgotten = slices.Contains(forgotten, node)
	if v.state, err = s.readNodeState(ctx, node); err != nil {
		return fail(err)
	}
	ae, alive, err := s.kv.Get(ctx, aliveKey(node))
	if err != nil {
		return fail(err)
	}
	v.alive, v.aliveRev = alive, ae.Rev

	next, changed, extra, err := decide(v)
	if err != nil || !changed {
		return fail(err)
	}
	b, err := domain.EncodeNodeState(next)
	if err != nil {
		return fail(err)
	}
	cmps := append([]kv.Cmp{
		{Key: identityModeKey(), Rev: modeRev},
		{Key: nodeKey(node), Rev: ne.Rev},
		{Key: nodeStateKey(node), Rev: v.state.rev},
		{Key: forgottenKey, Rev: markRev},
	}, extra...)
	ops := []kv.Op{{Key: nodeStateKey(node), Value: b}}
	if (v.state.State == domain.NodeFailed) != (next.State == domain.NodeFailed) {
		cmps = append(cmps, kv.Cmp{Key: placementGateKey, Rev: gateRev})
		ops = append(ops, bumpPlacementGateOp())
	}
	rev, applied, err := s.txnOf(ctx, nodeStateKey(node), b, cmps, ops)
	attrs := nodeStateAttrs(ctx, node, v.state, next)
	if err != nil {
		warnNodeState(attrs, v.state.rev, err)
		return fail(err)
	}
	if !applied {
		return v, transitionLost, nil
	}
	logNodeState(attrs, rev)
	v.state = storedState{NodeStateRecord: next, rev: rev}
	return v, transitionCommitted, nil
}

// checkDataNode refuses a node that is not registered, and a witness, which has no state.
func (s *Service) checkDataNode(ctx context.Context, node string, e kv.Entry, ok bool) error {
	if !ok {
		return fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, node)
	}
	var rec nodeRecord
	if err := json.Unmarshal(e.Value, &rec); err != nil {
		return status.Errorf(codes.DataLoss, "node %q: %v", node, err)
	}
	if state, err := s.nodeHasState(ctx, node, rec.Labels); err != nil {
		return err
	} else if !state {
		return fmt.Errorf("%w: node %q is a witness: it has no state", domain.ErrInvalid, node)
	}
	return nil
}

func logNodeState(attrs []any, rev int64) {
	slog.Info("node state changed", append(attrs, "revision", rev)...)
}

func warnNodeState(attrs []any, expected int64, err error) {
	slog.Warn("node state may have changed: the store did not confirm it", append(attrs, "expected_revision", expected, "err", err)...)
}

func nodeStateAttrs(ctx context.Context, node string, from storedState, to domain.NodeStateRecord) []any {
	_, addr, serial := callerFields(ctx)
	before := from.State
	if from.err != nil {
		before = "unreadable"
	}
	return []any{"caller", to.Actor, "peer", addr, "serial", serial, "node", node, "from", before, "to", to.State, "reason", to.Reason}
}

// checkStateRevision refuses a request made on a state that is not the present one.
func checkStateRevision(node string, st storedState, expected uint64) error {
	if uint64(st.rev) != expected {
		return status.Errorf(codes.Aborted, "node %q: the state is at revision %d, not %d", node, st.rev, expected)
	}
	return nil
}

func unreadableState(node string) error {
	return status.Errorf(codes.FailedPrecondition, "node %q: the state record cannot be read: declare the node failed first", node)
}

// SetNodeState is an administrator's transition of a node's state (docs/issues/45, S4 to S8). One
// that the node has already made answers with the node, and writes nothing.
func (s *Service) SetNodeState(ctx context.Context, r *metav1.SetNodeStateRequest) (*metav1.SetNodeStateResponse, error) {
	node, reason, expected := r.GetNode(), r.GetReason(), r.GetExpectedStateRevision()
	if !domain.ValidID(node) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, node))
	}
	actor, _, _ := callerFields(ctx)
	now := time.Now().UnixMilli()
	var decide transition
	switch r.GetAction() {
	case metav1.NodeStateAction_NODE_STATE_ACTION_FAIL:
		decide = func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
			next, changed := v.state.Fail(now, reason, actor)
			return next, changed, nil, nil
		}
	case metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT:
		decide = func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
			return s.admit(ctx, v, now, reason, actor)
		}
	case metav1.NodeStateAction_NODE_STATE_ACTION_FORGET:
	default:
		return nil, errStatus(fmt.Errorf("%w: node state action %d", domain.ErrInvalid, r.GetAction()))
	}
	if strings.TrimSpace(reason) == "" {
		return nil, errStatus(fmt.Errorf("%w: a reason is required", domain.ErrInvalid))
	}
	if err := domain.CheckStateReason(reason); err != nil {
		return nil, errStatus(err)
	}
	if decide == nil {
		forgotten, err := s.forgetNode(ctx, node, reason, &expected)
		if err != nil {
			return nil, err
		}
		n, err := s.nodeNow(ctx, node)
		return &metav1.SetNodeStateResponse{Node: n, Forgotten: forgotten}, errStatus(err)
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		v, result, err := s.changeNodeState(ctx, node, func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
			if err := checkStateRevision(node, v.state, expected); err != nil {
				return domain.NodeStateRecord{}, false, nil, err
			}
			return decide(v)
		})
		if err != nil {
			return nil, errStatus(err)
		}
		if result == transitionLost {
			continue
		}
		n, err := s.nodeNow(ctx, node)
		if err != nil {
			return nil, errStatus(err)
		}
		v.state.fill(n) // as this call left it, whatever came since
		return &metav1.SetNodeStateResponse{Node: n}, nil
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) admit(ctx context.Context, v nodeView, now int64, reason, actor string) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
	fail := func(err error) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
		return domain.NodeStateRecord{}, false, nil, err
	}
	if v.forgotten {
		return fail(status.Errorf(codes.FailedPrecondition, "node %q is forgotten", v.id))
	}
	if v.state.err != nil {
		return fail(unreadableState(v.id))
	}
	cmps := []kv.Cmp{v.aliveCmp()}
	var credit uint64
	if !v.alive { // only a node that is missing next waits
		var rev int64
		var err error
		if credit, rev, err = s.readCredit(ctx); err != nil {
			return fail(err)
		}
		cmps = append(cmps, kv.Cmp{Key: rebuildClockKey, Rev: rev})
	}
	next, changed := v.state.Admit(now, v.alive, credit, reason, actor)
	return next, changed, cmps, nil
}

func (s *Service) nodeNow(ctx context.Context, node string) (*metav1.Node, error) {
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(nodes, func(n *metav1.Node) bool { return n.GetId() == node })
	if i < 0 {
		return nil, fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, node)
	}
	return nodes[i], nil
}

// SetRebuildPolicy replaces the cluster's rebuild policy, also one that cannot be read.
func (s *Service) SetRebuildPolicy(ctx context.Context, r *metav1.SetRebuildPolicyRequest) (*metav1.SetRebuildPolicyResponse, error) {
	b, err := domain.EncodeRebuildPolicy(domain.RebuildPolicy{Schema: domain.NodeStateSchema, WaitSeconds: r.GetWaitSeconds(), Enabled: r.GetEnabled()})
	if err != nil {
		return nil, errStatus(err)
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	if uint64(p.rev) != r.GetExpectedRevision() {
		return nil, status.Errorf(codes.Aborted, "the rebuild policy is at revision %d, not %d", p.rev, r.GetExpectedRevision())
	}
	rev, applied, err := s.txnOf(ctx, rebuildPolicyKey, b,
		[]kv.Cmp{{Key: identityModeKey(), Rev: modeRev}, {Key: rebuildPolicyKey, Rev: p.rev}},
		[]kv.Op{{Key: rebuildPolicyKey, Value: b}})
	caller, addr, serial := callerFields(ctx)
	if err != nil {
		slog.Warn("rebuild policy may have changed: the store did not confirm it", "caller", caller, "peer", addr, "serial", serial,
			"wait_seconds", r.GetWaitSeconds(), "enabled", r.GetEnabled(), "expected_revision", p.rev, "err", err)
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "the rebuild policy changed meanwhile")
	}
	slog.Info("rebuild policy changed", "caller", caller, "peer", addr, "serial", serial,
		"wait_seconds", r.GetWaitSeconds(), "enabled", r.GetEnabled(), "revision", rev)
	return &metav1.SetRebuildPolicyResponse{Revision: uint64(rev), WaitSeconds: r.GetWaitSeconds(), Enabled: r.GetEnabled()}, nil
}
