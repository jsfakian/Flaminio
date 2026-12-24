package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// listedNode is a data node as a pass listed it.
type listedNode struct {
	id    string
	alive bool
	state storedState
}

// dataNodes lists the data nodes. One whose record cannot be read is left out: it may be a witness.
func (o *observer) dataNodes(ctx context.Context) ([]listedNode, error) {
	ctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	nodes, err := o.s.kv.List(ctx, prefix+"nodes/")
	if err != nil {
		return nil, err
	}
	alive, err := o.s.kv.List(ctx, prefix+"alive/")
	if err != nil {
		return nil, err
	}
	states, err := o.s.kv.List(ctx, nodeStatePrefix)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, e := range alive {
		live[strings.TrimPrefix(e.Key, prefix+"alive/")] = true
	}
	stored := map[string]kv.Entry{}
	for _, e := range states {
		stored[strings.TrimPrefix(e.Key, nodeStatePrefix)] = e
	}
	var out []listedNode
	for _, e := range nodes {
		id := strings.TrimPrefix(e.Key, prefix+"nodes/")
		var rec nodeRecord
		if err := json.Unmarshal(e.Value, &rec); err != nil {
			o.complain("node "+id, fmt.Errorf("its record cannot be read: %w", err))
			continue
		}
		if isWitness(rec.Labels) {
			continue
		}
		st, ok := stored[id]
		out = append(out, listedNode{id: id, alive: live[id], state: stateOf(st, ok)})
	}
	return out, nil
}

// pass records what became of the nodes, then runs the rebuild. It tries each node once: what is
// refused or fails is left to the next pass, and does not stop the others.
func (o *observer) pass() {
	w := o.current()
	if w == nil {
		return
	}
	ctx := w.ctx
	mctx, cancel := context.WithTimeout(ctx, observerTimeout)
	_, modeRev, err := o.s.requireActive(mctx)
	cancel()
	if status.Code(err) == codes.FailedPrecondition {
		return
	}
	if err != nil {
		o.complain("pass", err)
		return
	}
	nodes, err := o.dataNodes(ctx)
	o.complain("pass", err)
	if err != nil {
		return
	}
	active, missing := map[string]bool{}, false
	for _, n := range nodes {
		active[n.id] = n.state.State == domain.NodeActive
		missing = missing || n.state.State == domain.NodeMissing
	}
	// Also before the ownership is held: its ticks look for heartbeats already.
	o.locked(func() { w.active, w.missing = active, missing })
	if !o.holds(w) {
		return
	}
	clock, clockRev, clockErr := o.keepClock(ctx, w, modeRev)
	o.complain("clock", clockErr)
	policy := o.policy(ctx)
	if clockErr == nil {
		at := observation{w: w, clock: clock, clockRev: clockRev, policy: policy}
		for _, n := range nodes {
			if !o.holds(w) {
				return
			}
			o.observe(ctx, at, n)
		}
	}
	if policy.Enabled && o.step != nil && o.holds(w) {
		err := o.step(ctx, w.rev)
		if ctx.Err() == nil {
			o.complain("rebuild", err)
		}
	}
}

// policy is the stored policy, off if it cannot be read.
func (o *observer) policy(ctx context.Context) storedPolicy {
	ctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	p, err := o.s.readPolicy(ctx)
	if err != nil {
		p = storedPolicy{}
	}
	o.complain("policy", errors.Join(err, p.err))
	return p
}

// observation is what a pass decides on, and each of its writes compares.
type observation struct {
	w        *ownership
	clock    domain.RebuildClock
	clockRev int64
	policy   storedPolicy
}

// observe records a node missing or failed, if it is.
func (o *observer) observe(ctx context.Context, at observation, n listedNode) {
	if n.alive {
		return
	}
	cmps := []kv.Cmp{{Key: rebuildObserverKey, Rev: at.w.rev}, {Key: rebuildClockKey, Rev: at.clockRev}}
	var next func(st domain.NodeStateRecord, total uint64) (domain.NodeStateRecord, bool)
	switch n.state.State {
	case domain.NodeActive:
		// The wait starts at the whole sum, not at the stored credit: what the clock has yet to store was
		// earned before this node was missing.
		next = func(st domain.NodeStateRecord, total uint64) (domain.NodeStateRecord, bool) {
			return st.Miss(time.Now().UnixMilli(), total, o.actor())
		}
	case domain.NodeMissing:
		cmps = append(cmps, kv.Cmp{Key: rebuildPolicyKey, Rev: at.policy.rev})
		next = func(st domain.NodeStateRecord, _ uint64) (domain.NodeStateRecord, bool) {
			return st.TimeOut(time.Now().UnixMilli(), at.policy.RebuildPolicy, at.clock.CreditedUs, o.actor())
		}
	default:
		return
	}
	if _, due := next(n.state.NodeStateRecord, 0); !due {
		return
	}
	nctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	v, result, err := o.s.changeNodeState(nctx, n.id, func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
		var held bool
		var total uint64
		o.locked(func() { held, total = o.holding(at.w), at.w.base+at.w.earned })
		if !held || v.alive || v.state.err != nil {
			return domain.NodeStateRecord{}, false, nil, nil
		}
		r, changed := next(v.state.NodeStateRecord, total)
		return r, changed, append(cmps, v.aliveCmp()), nil
	})
	o.complain("node "+n.id, err)
	switch {
	case err != nil:
	case result == transitionLost:
		o.stillOwner(ctx, at.w)
	case result == transitionCommitted && v.state.State == domain.NodeMissing:
		o.locked(func() { at.w.missing = true })
	}
}
