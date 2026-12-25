// Package drain moves every chunk replica off a node, while its volumes serve I/O.
//
// The node is marked draining (no new volumes are placed on it), and a move is requested for
// each of its chunk replicas, to the least loaded node that may take it under its volume's failure
// domain and policy. A chunk without such a node is blocked: the drain moves the rest, and fails
// once only blocked chunks are left (docs/issues/18). Each volume's target
// carries the moves out under its epoch: it adds the destination, resyncs it, and drops the
// source once the destination is in sync (docs/replication-protocol.md §7, moves). For a volume
// that no client holds, the drain asks for a maintenance attach: a target without a device, on a
// node that has or is about to have a replica, that lasts as long as the moves (docs/issues/17).
package drain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WitnessLabel marks a node that holds no volume data (as in the metadata service).
const WitnessLabel = relocate.WitnessLabel

// Progress is the state of a drain after one step.
type Progress struct {
	// Chunk replicas still on the node, and how many of them have a move pending.
	Remaining, Moving int
	// Chunk replicas with no destination that their volume's rules allow, and how many of them the
	// service refused in this step (a failure domain collision): those are tried again.
	Blocked, Refused int
	// The volumes of the blocked replicas.
	BlockedVolumes []BlockedVolume
	// Why each chunk that waits for the deletion of a released copy waits, and why the service
	// refused each move that did not apply in this step.
	Held []string
	// Chunk records that hold a release of the node: copies it has yet to delete. The drain does not
	// wait for them.
	Released int
	// Every volume with replicas on the node, and who moves them.
	Volumes []VolumeState
	// Volumes whose membership the metadata service refuses to give, such as quarantined ones: this
	// drain moves none of their replicas. CheckDrain still counts them.
	Unavailable []string
	// PendingCreations and Incoming come from CheckDrain (docs/issues/78): earlier creating
	// reservations and recorded moves into the node. Printed when nonzero; Remaining==0 alone
	// never certifies completion.
	PendingCreations, Incoming uint64
}

// BlockedVolume is a volume with blocked chunk replicas on the node. Level and Policy are the
// stored words, Why the reason of its first blocked chunk.
type BlockedVolume struct {
	ID, Level, Policy, Why string
	Chunks                 int
}

func (b BlockedVolume) String() string {
	return fmt.Sprintf("%s (%s, %d chunks: %s)", b.ID, b.words(), b.Chunks, b.Why)
}

func (b BlockedVolume) words() string {
	if _, _, err := relocate.Placement(b.Level, b.Policy); err != nil {
		return fmt.Sprintf("%q/%q", b.Level, b.Policy)
	}
	return b.Level + "/" + b.Policy
}

// The states of a volume with replicas on the draining node (docs/issues/17, S18).
const (
	// InUse: a client holds the volume, and its target on Node makes the moves.
	InUse = "in use"
	// Maintenance: Node is the volume's maintenance target, or is about to be.
	Maintenance = "maintenance"
	// Waiting: nothing makes the moves, for the reason Why.
	Waiting = "waiting"
)

// VolumeState is who moves a volume's replicas off the node.
type VolumeState struct {
	ID, State, Node, Why string
	// When the volume's replicas on the node last went down, or the drain first saw them.
	Since time.Time
	// The time since then, once it reaches Drainer.Stall; 0 before.
	NoProgress time.Duration
}

func (v VolumeState) String() string {
	s := fmt.Sprintf("%s: %s on %s", v.ID, v.State, v.Node)
	if v.State == Waiting {
		s = fmt.Sprintf("%s: %s: %s", v.ID, v.State, v.Why)
	}
	if v.NoProgress > 0 {
		s += fmt.Sprintf(", no progress for %s", v.NoProgress.Truncate(time.Second))
	}
	return s
}

func joinBlocked(volumes []BlockedVolume) string {
	out := make([]string, len(volumes))
	for i, v := range volumes {
		out[i] = v.String()
	}
	return strings.Join(out, ", ")
}

// BlockedError ends a drain whose every replica left on the node is blocked.
type BlockedError struct {
	Node    string
	Volumes []BlockedVolume
}

func (e *BlockedError) Error() string {
	n := 0
	for _, v := range e.Volumes {
		n += v.Chunks
	}
	return fmt.Sprintf("drain of %s cannot finish: %d chunk replicas have no destination: %s; %s stays draining (undrain clears it)",
		e.Node, n, joinBlocked(e.Volumes), e.Node)
}

func (p Progress) String() string {
	s := fmt.Sprintf("%d chunk replicas left, %d moving", p.Remaining, p.Moving)
	if p.Blocked > 0 {
		s += fmt.Sprintf("; %d blocked (no destination): %s", p.Blocked, joinBlocked(p.BlockedVolumes))
	}
	if p.Refused > 0 {
		s += fmt.Sprintf("; %d refused by the service, tried again", p.Refused)
	}
	if len(p.Held) > 0 {
		s += fmt.Sprintf("; %d waiting, first: %s", len(p.Held), p.Held[0])
	}
	if p.Released > 0 {
		s += fmt.Sprintf("; %d releases on the node not yet deleted", p.Released)
	}
	if p.PendingCreations > 0 {
		s += fmt.Sprintf("; %d pending creations", p.PendingCreations)
	}
	if p.Incoming > 0 {
		s += fmt.Sprintf("; %d incoming moves", p.Incoming)
	}
	for _, v := range p.Volumes {
		s += "; " + v.String()
	}
	if len(p.Unavailable) > 0 {
		s += fmt.Sprintf("; unavailable volumes: %v", p.Unavailable)
	}
	return s
}

// Drainer drains one node, step by step. What it remembers between steps serves progress only,
// never safety: a maintenance attach is safe at any moment.
type Drainer struct {
	// How long a maintenance node may take no epoch, and a volume's replicas not go down, before
	// the drain asks another node; also when a volume is reported to make no progress.
	Stall time.Duration
	Now   func() time.Time

	c       metav1.MetadataServiceClient
	node    string
	volumes map[string]*relocate.Watch
}

// NewDrainer returns a Drainer of the node, which must be marked draining (DrainNode) for it to
// ask for maintenance attaches.
func NewDrainer(c metav1.MetadataServiceClient, node string) *Drainer {
	return &Drainer{Stall: relocate.Stall, Now: time.Now, c: c, node: node}
}

// Step is one step of a new Drainer.
func Step(ctx context.Context, c metav1.MetadataServiceClient, node string) (Progress, error) {
	return NewDrainer(c, node).Step(ctx)
}

// Step requests a move for every chunk replica on the node that has none pending, asks for the
// maintenance attaches the moves need, and reports what is left.
func (dr *Drainer) Step(ctx context.Context) (Progress, error) {
	c, node := dr.c, dr.node
	var p Progress
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return p, err
	}
	ids, err := c.ListVolumes(ctx, &metav1.ListVolumesRequest{})
	if err != nil {
		return p, err
	}
	var vols []*metav1.Volume
	records := map[string]*relocate.Watch{}
	for _, id := range ids.GetIds() {
		v, err := relocate.ReadVolume(ctx, c, id)
		if status.Code(err) == codes.NotFound {
			continue // deleted since it was listed
		}
		// Damaged records are no such refusal: CheckDrain counts the records that exist, so nothing else
		// would tell that a missing one may name the node.
		if status.Code(err) == codes.FailedPrecondition {
			p.Unavailable = append(p.Unavailable, id)
			if rec := dr.volumes[id]; rec != nil {
				records[id] = rec
			}
			continue
		}
		if err != nil {
			return p, err
		}
		if v.GetIdentitySchema() != 2 {
			return p, status.Error(codes.FailedPrecondition, "drain requires identity membership")
		}
		vols = append(vols, v)
	}
	d := relocate.NewDestinations(nodes.GetNodes(), vols, relocate.Placeable)
	for _, v := range vols {
		vp, moved, err := stepVolume(ctx, c, node, v, d)
		if err == nil && vp.Remaining > 0 {
			rec := dr.volumes[v.GetId()]
			if rec == nil {
				rec = &relocate.Watch{}
			}
			vp.Volumes, err = dr.maintain(ctx, v.GetId(), rec, vp.BlockedVolumes, d)
			unavailable := status.Code(err) == codes.FailedPrecondition
			if len(vp.Volumes) > 0 || unavailable {
				records[v.GetId()] = rec
			}
			if unavailable { // since the step listed it
				p.Unavailable = append(p.Unavailable, v.GetId())
				continue
			}
		}
		if errors.Is(err, relocate.ErrVolumeGone) {
			// Deleted since it was listed: its replicas go with its tombstone (docs/issues/8), and the
			// moves it was given no longer weigh on their destinations.
			d.Unload(moved)
			continue
		}
		if err != nil {
			return p, err
		}
		p.Remaining += vp.Remaining
		p.Moving += vp.Moving
		p.Blocked += vp.Blocked
		p.Refused += vp.Refused
		p.Released += vp.Released
		p.BlockedVolumes = append(p.BlockedVolumes, vp.BlockedVolumes...)
		p.Held = append(p.Held, vp.Held...)
		p.Volumes = append(p.Volumes, vp.Volumes...)
	}
	dr.volumes = records
	return p, nil
}

// maintain reports who moves the volume's replicas off the node, after a maintenance attach if one
// is due (docs/issues/17, S15 to S17). It reports nothing once no replica is left there.
func (dr *Drainer) maintain(ctx context.Context, id string, rec *relocate.Watch, blocked []BlockedVolume, d *relocate.Destinations) ([]VolumeState, error) {
	// Read again: with the moves just requested, and what others did meanwhile.
	v, err := relocate.ReadVolume(ctx, dr.c, id)
	if status.Code(err) == codes.NotFound {
		return nil, relocate.ErrVolumeGone
	}
	if err != nil {
		return nil, err
	}
	now := dr.Now()
	left := 0
	for _, ch := range v.GetChunks() {
		if relocate.ReplicaOn(ch, dr.node) != nil {
			left++
		}
	}
	if left == 0 {
		return nil, nil
	}
	down := rec.Count(left, now)
	out, err := dr.target(ctx, v, now, rec, blocked, d)
	if err != nil {
		return nil, err
	}
	out.ID, out.Since = id, down
	if quiet := now.Sub(down); quiet >= dr.Stall {
		out.NoProgress = quiet
	}
	return []VolumeState{out}, nil
}

// target finds the volume's target, or asks for a maintenance attach.
func (dr *Drainer) target(ctx context.Context, v *metav1.Volume, now time.Time, rec *relocate.Watch, blocked []BlockedVolume, d *relocate.Destinations) (VolumeState, error) {
	waiting := func(why string) (VolumeState, error) { return VolumeState{State: Waiting, Why: why}, nil }
	t := rec.Plan(v, now, dr.Stall, d.Node(dr.node).GetDraining(), d)
	if t.State == relocate.Due {
		var err error
		if t, err = rec.Ask(ctx, dr.c, v.GetId(), t.Node, now); err != nil {
			return VolumeState{}, err
		}
	}
	switch t.State {
	case relocate.InUse:
		return VolumeState{State: InUse, Node: t.Node}, nil
	case relocate.Maintenance:
		return VolumeState{State: Maintenance, Node: t.Node}, nil
	case relocate.NoWork:
		if len(blocked) > 0 {
			return waiting(fmt.Sprintf("no destination (%s)", blocked[0].words()))
		}
		return waiting("no move pending")
	case relocate.NotAsked:
		return waiting(fmt.Sprintf("node %s is not draining", dr.node))
	case relocate.NoNode:
		return waiting("no eligible node")
	}
	return waiting(t.Why)
}

// stepVolume requests the moves of one volume's chunk replicas on the node, and reports what is
// left of it, and the destinations of the moves it was given.
func stepVolume(ctx context.Context, c metav1.MetadataServiceClient, node string, v *metav1.Volume,
	d *relocate.Destinations) (p Progress, moved []string, err error) {
	level, policy, unknown := relocate.Placement(v.GetFailureDomain(), v.GetFailureDomainPolicy())
	blocked := BlockedVolume{ID: v.GetId(), Level: level.String(), Policy: policy.String()}
	if unknown != nil {
		blocked.Level, blocked.Policy = v.GetFailureDomain(), v.GetFailureDomainPolicy()
	}
	block := func(why string) {
		if blocked.Chunks == 0 {
			blocked.Why = why
		}
		blocked.Chunks++
		p.Blocked++
	}
	for i, ch := range v.GetChunks() {
		if slices.ContainsFunc(ch.GetReleasedRefs(), func(r *metav1.ReplicaRef) bool { return r.GetNode() == node }) {
			p.Released++
		}
		from := relocate.ReplicaOn(ch, node)
		if from == nil {
			continue
		}
		p.Remaining++
		if ch.GetMovingFromRef() != nil {
			p.Moving++
			continue
		}
		if unknown != nil {
			block("failure domain or policy not known to the drain")
			continue
		}
		o, err := d.Propose(ctx, c, v, i, from, level, policy)
		if err != nil {
			return p, moved, err
		}
		switch o.Verdict {
		case relocate.Applied:
			moved = append(moved, o.To)
			p.Moving++
		case relocate.AtBound:
			var names []string
			for _, r := range ch.GetReleasedRefs() {
				names = append(names, r.GetNode())
			}
			p.Held = append(p.Held, fmt.Sprintf("volume %s: holding %d releases of chunk %d (nodes %s)", v.GetId(), len(names), i, strings.Join(names, ", ")))
		case relocate.Releasing:
			p.Held = append(p.Held, fmt.Sprintf("volume %s: chunk %d: only nodes releasing it are left (%s)", v.GetId(), i, strings.Join(o.Nodes, ", ")))
		case relocate.Collided:
			p.Refused++
			block(o.Why)
		case relocate.NoDestination, relocate.VolumeRefused:
			block(o.Why)
		case relocate.NotApplied:
			if o.Why != "" { // an older service gives none
				p.Held = append(p.Held, fmt.Sprintf("volume %s: move of chunk %d to %s refused: %s", v.GetId(), i, o.To, o.Why))
			}
		}
	}
	if blocked.Chunks > 0 {
		p.BlockedVolumes = append(p.BlockedVolumes, blocked)
	}
	return p, moved, nil
}

// Run marks the node draining and steps until CheckDrain reports complete for that generation,
// reporting progress after each step. Remaining==0 alone never succeeds (docs/issues/78). It returns
// a *BlockedError once every replica left is blocked.
func Run(ctx context.Context, c metav1.MetadataServiceClient, node string, interval time.Duration, report func(Progress)) error {
	mark, err := c.DrainNode(ctx, &metav1.DrainNodeRequest{Node: node, Draining: true})
	if err != nil {
		return err
	}
	generation := mark.GetGeneration()
	if generation == 0 {
		return status.Error(codes.FailedPrecondition, "drain generation is 0; CheckDrain is required")
	}
	d := NewDrainer(c, node)
	for {
		p, err := d.Step(ctx)
		if err != nil {
			return err
		}
		// Refused proposals are tried again: the next listing sees the labels that refused them.
		if p.Remaining > 0 && p.Remaining == p.Blocked-p.Refused {
			report(p)
			return &BlockedError{Node: node, Volumes: p.BlockedVolumes}
		}
		check, err := c.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: node, Generation: generation})
		if err != nil {
			return err
		}
		p.PendingCreations = check.GetPendingCreations()
		p.Incoming = check.GetIncomingMoves()
		report(p)
		if check.GetComplete() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
