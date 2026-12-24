package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
		if state, err := o.s.nodeHasState(ctx, id, rec.Labels); err != nil {
			return nil, err
		} else if !state {
			continue
		}
		st, ok := stored[id]
		out = append(out, listedNode{id: id, alive: live[id], state: stateOf(st, ok)})
	}
	return out, nil
}

// observeTries bounds how often a pass tries a node's transition that other writes make it lose, as
// admissions do through the placement gate.
const observeTries = 4

// pass records what became of the nodes, then starts a step of the rebuild. What fails, or is lost observeTries
// times, is left to the next pass, and does not stop the others.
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
	o.see(w, nodes)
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
		o.startStep(w, policy.rev)
	}
}

// startStep runs a step beside the passes, which a long one must not hold up, unless this ownership
// has one running. One of a former ownership may be: all that it still asks is refused.
func (o *observer) startStep(w *ownership, policyRev int64) {
	running := false
	o.locked(func() { running, w.stepping = w.stepping, true })
	if running {
		return
	}
	o.steps.Go(func() {
		err := o.step(w.ctx, w, policyRev)
		if w.ctx.Err() == nil {
			o.complain("rebuild", err)
		}
		o.locked(func() { w.stepping = false })
	})
}

// see notes the credit's sum for each node that another than this owner made missing: an admission
// takes the stored credit as its origin, behind that sum. After a takeover it is not known which
// were: a node admitted just before may then fail early, by what the former owner had yet to store,
// one pass's credit.
func (o *observer) see(w *ownership, nodes []listedNode) {
	var total uint64
	o.locked(func() { total = w.base + w.earned })
	sights := map[string]sight{}
	for _, n := range nodes {
		if n.state.State != domain.NodeMissing || n.state.rev < w.rev || n.state.Actor == o.actor() {
			continue
		}
		s, ok := w.sights[n.id]
		if !ok || s.rev != n.state.rev {
			s = sight{rev: n.state.rev, total: total}
		}
		sights[n.id] = s
	}
	w.sights = sights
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
			st.MissingCreditStartUs = max(st.MissingCreditStartUs, at.w.sights[n.id].total)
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
	decide := func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
		var held bool
		var total uint64
		o.locked(func() { held, total = o.holding(at.w), at.w.base+at.w.earned })
		// A record written since the nodes were listed waits for the next pass.
		if !held || v.alive || v.state.err != nil || v.state.rev != n.state.rev {
			return domain.NodeStateRecord{}, false, nil, nil
		}
		r, changed := next(v.state.NodeStateRecord, total)
		return r, changed, append(slices.Clone(cmps), v.aliveCmp()), nil
	}
	var v nodeView
	var result transitionResult
	var err error
	for try := range observeTries {
		if try > 0 {
			if err = backoff(nctx, try); err != nil {
				break
			}
		}
		v, result, err = o.s.changeNodeState(nctx, n.id, decide)
		if err != nil || result != transitionLost || !o.stillOwner(ctx, at.w) {
			break
		}
	}
	o.complain("node "+n.id, err)
	if err == nil && result == transitionCommitted && v.state.State == domain.NodeMissing {
		o.locked(func() { at.w.missing = true })
	}
}
