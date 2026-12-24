package relocate

import (
	"context"
	"slices"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Stall is how long a maintenance node may take no epoch, and a volume's replicas not go down,
// before another node is asked (docs/issues/17, S17).
const Stall = 5 * time.Minute

// Watch is what a drain or the rebuild remembers of a volume between steps. It serves progress
// only, never safety: a maintenance attach is safe at any moment.
type Watch struct {
	// The volume's replicas left to move, and when they last went down.
	left int
	down time.Time
	seen sighting
}

// sighting is the maintenance node last seen or asked: the record's epoch at that time, which stays
// as it is when the node takes a new one.
type sighting struct {
	node  string
	epoch uint64
	at    time.Time
	// The last record read was the node's maintenance record, with a move pending.
	working bool
}

// Count notes the replicas left to move, and returns when they last went down, or were first seen.
func (w *Watch) Count(left int, now time.Time) time.Time {
	if w.down.IsZero() || left < w.left {
		w.down = now
	}
	w.left = left
	return w.down
}

// TargetState is who carries a volume's moves out.
type TargetState int

const (
	// InUse: a client holds the volume, and its target is on Node.
	InUse TargetState = iota + 1
	// Maintenance: Node is the volume's maintenance target, or is about to be.
	Maintenance
	// NoWork: nobody, as no move is pending.
	NoWork
	// NotAsked: nobody, and the caller asks for no attach.
	NotAsked
	// NoNode: nobody, as no node may be asked.
	NoNode
	// Due: nobody, and Node is the one to ask.
	Due
	// Refused: the service refused the attach, for the reason Why.
	Refused
)

// Target is who carries a volume's moves out.
type Target struct {
	State     TargetState
	Node, Why string
}

// Plan finds the volume's target, or the node to ask for a maintenance attach (docs/issues/17, S15
// to S17), as of the record v just read. Without ask, no node is due.
func (w *Watch) Plan(v *metav1.Volume, now time.Time, stall time.Duration, ask bool, d *Destinations) Target {
	seen, target := &w.seen, v.GetTarget()
	if v.GetHeld() {
		*seen = sighting{}
		return Target{State: InUse, Node: target}
	}
	work := slices.ContainsFunc(v.GetChunks(), func(ch *metav1.ChunkMeta) bool { return ch.GetMovingFromRef() != nil })
	if v.GetMaintenance() {
		if seen.node != target {
			*seen = sighting{node: target, epoch: v.GetEpoch(), at: now}
		}
		seen.working = work
	}
	if !work {
		seen.working = false
		return Target{State: NoWork}
	}
	nodes := d.maintainers(v)
	stands := v.GetMaintenance() && slices.Contains(nodes, target)
	others := nodes
	if i := slices.Index(nodes, target); i >= 0 {
		// The next in rank comes first, so that nodes that fail in turn hide no other.
		others = slices.Concat(nodes[i+1:], nodes[:i])
	}
	// A standing attach needs no more than the above; a new one goes to no failed node.
	eligible := func(n string) bool { return d.eligible(d.nodes[n]) }
	nodes, others = filter(nodes, eligible), filter(others, eligible)
	if stands {
		// Whoever asked for it. A node that took an epoch is copying, for as long as that takes:
		// another attach would start the copy over.
		stalled := v.GetEpoch() == seen.epoch && now.Sub(seen.at) >= stall && now.Sub(w.down) >= stall
		if stalled && len(others) == 0 {
			seen.at = now
		}
		if !stalled || len(others) == 0 || !ask {
			return Target{State: Maintenance, Node: target}
		}
		nodes = others
	} else if seen.working && seen.node == target && len(others) > 0 {
		// The node ended its maintenance with a move pending: its start failed.
		nodes = others
	}
	if !ask {
		return Target{State: NotAsked}
	}
	if len(nodes) == 0 {
		return Target{State: NoNode}
	}
	return Target{State: Due, Node: nodes[0]}
}

// Ask asks for the volume's maintenance attach to node.
func (w *Watch) Ask(ctx context.Context, c Client, volume, node string, now time.Time) (Target, error) {
	r, err := c.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: volume, Node: node})
	switch status.Code(err) {
	case codes.OK:
	case codes.Unimplemented:
		return Target{State: Refused, Why: "the metadata service is older"}, nil
	case codes.NotFound, codes.FailedPrecondition:
		// The volume deleted or damaged, or the node refused: the next step sees which.
		return Target{State: Refused, Why: status.Convert(err).Message()}, nil
	default:
		return Target{}, err
	}
	if !r.GetApplied() { // a client took it since the read
		w.seen = sighting{}
		return Target{State: InUse, Node: r.GetVolume().GetTarget()}, nil
	}
	w.seen = sighting{node: node, epoch: r.GetVolume().GetEpoch(), at: now, working: true}
	return Target{State: Maintenance, Node: node}, nil
}
