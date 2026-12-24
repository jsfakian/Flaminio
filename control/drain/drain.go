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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WitnessLabel marks a node that holds no volume data (as in the metadata service).
const WitnessLabel = "flaminio.io/witness"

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
	if _, _, err := placement(b.Level, b.Policy); err != nil {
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
	volumes map[string]*record
}

// record is what the drain remembers of a volume with replicas on the node.
type record struct {
	// Its replicas on the node, and when they last went down.
	left int
	down time.Time
	seen sighting
}

// sighting is the maintenance node the drain last saw or asked: the record's epoch at that time,
// which stays as it is when the node takes a new one.
type sighting struct {
	node  string
	epoch uint64
	at    time.Time
	// The last record read was the node's maintenance record, with a move pending.
	working bool
}

// NewDrainer returns a Drainer of the node, which must be marked draining (DrainNode) for it to
// ask for maintenance attaches.
func NewDrainer(c metav1.MetadataServiceClient, node string) *Drainer {
	return &Drainer{Stall: 5 * time.Minute, Now: time.Now, c: c, node: node}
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
	records := map[string]*record{}
	load := map[string]int{}
	for _, id := range ids.GetIds() {
		g, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
		if status.Code(err) == codes.NotFound {
			continue // deleted since it was listed
		}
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
		v := g.GetVolume()
		if v.GetIdentitySchema() != 2 {
			return p, status.Error(codes.FailedPrecondition, "drain requires identity membership")
		}
		vols = append(vols, v)
		for _, ch := range v.GetChunks() {
			for _, n := range replicaNodes(ch) {
				load[n]++
			}
			if to := ch.GetMovingToRef().GetNode(); to != "" {
				load[to]++
			}
		}
	}
	byID := map[string]*metav1.Node{}
	var candidates []string
	for _, n := range nodes.GetNodes() {
		byID[n.GetId()] = n
		if _, witness := n.GetLabels()[WitnessLabel]; n.GetId() != node && n.GetAlive() && !witness && !n.GetDraining() && n.GetStoreUuid() != "" && n.GetStoreGeneration() != 0 {
			candidates = append(candidates, n.GetId())
		}
	}
	d := &destinations{candidates: candidates, load: load, nodes: byID, out: map[string]string{}}
	for _, v := range vols {
		vp, moved, err := stepVolume(ctx, c, node, v, d)
		if err == nil && vp.Remaining > 0 {
			rec := dr.volumes[v.GetId()]
			if rec == nil {
				rec = &record{}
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
		if errors.Is(err, errVolumeGone) {
			// Deleted since it was listed: its replicas go with its tombstone (docs/issues/8), and the
			// moves it was given no longer weigh on their destinations.
			for _, to := range moved {
				load[to]--
			}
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
func (dr *Drainer) maintain(ctx context.Context, id string, rec *record, blocked []BlockedVolume, d *destinations) ([]VolumeState, error) {
	// Read again: with the moves just requested, and what others did meanwhile.
	g, err := dr.c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	if status.Code(err) == codes.NotFound {
		return nil, errVolumeGone
	}
	if err != nil {
		return nil, err
	}
	v, now := g.GetVolume(), dr.Now()
	left := 0
	for _, ch := range v.GetChunks() {
		if replicaOn(ch, dr.node) != nil {
			left++
		}
	}
	if left == 0 {
		return nil, nil
	}
	if rec.down.IsZero() || left < rec.left {
		rec.down = now
	}
	rec.left = left
	out, err := dr.target(ctx, v, now, rec, blocked, d)
	if err != nil {
		return nil, err
	}
	out.ID, out.Since = id, rec.down
	if quiet := now.Sub(rec.down); quiet >= dr.Stall {
		out.NoProgress = quiet
	}
	return []VolumeState{out}, nil
}

// target finds the volume's target, or asks for a maintenance attach.
func (dr *Drainer) target(ctx context.Context, v *metav1.Volume, now time.Time, rec *record, blocked []BlockedVolume, d *destinations) (VolumeState, error) {
	waiting := func(why string) (VolumeState, error) { return VolumeState{State: Waiting, Why: why}, nil }
	seen, target := &rec.seen, v.GetTarget()
	if v.GetHeld() {
		*seen = sighting{}
		return VolumeState{State: InUse, Node: target}, nil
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
		if len(blocked) > 0 {
			return waiting(fmt.Sprintf("no destination (%s)", blocked[0].words()))
		}
		return waiting("no move pending")
	}
	draining := d.nodes[dr.node].GetDraining()
	nodes := d.maintainers(v)
	others := nodes
	if i := slices.Index(nodes, target); i >= 0 {
		// The next in rank comes first, so that nodes that fail in turn hide no other.
		others = slices.Concat(nodes[i+1:], nodes[:i])
	}
	if v.GetMaintenance() && slices.Contains(nodes, target) {
		// It stands, whoever asked for it. A node that took an epoch is copying, for as long as that
		// takes: another attach would start the copy over.
		stalled := v.GetEpoch() == seen.epoch && now.Sub(seen.at) >= dr.Stall && now.Sub(rec.down) >= dr.Stall
		if stalled && len(others) == 0 {
			seen.at = now
		}
		if !stalled || len(others) == 0 || !draining {
			return VolumeState{State: Maintenance, Node: target}, nil
		}
		nodes = others
	} else if seen.working && seen.node == target && len(others) > 0 {
		// The node ended its maintenance with a move pending: its start failed.
		nodes = others
	}
	if !draining {
		return waiting(fmt.Sprintf("node %s is not draining", dr.node))
	}
	if len(nodes) == 0 {
		return waiting("no eligible node")
	}
	r, err := dr.c.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: v.GetId(), Node: nodes[0]})
	switch status.Code(err) {
	case codes.OK:
	case codes.Unimplemented:
		return waiting("the metadata service is older")
	case codes.NotFound, codes.FailedPrecondition:
		// The volume deleted or damaged, or the node refused: the next step sees which.
		return waiting(status.Convert(err).Message())
	default:
		return VolumeState{}, err
	}
	if !r.GetApplied() { // a client took it since the read
		*seen = sighting{}
		return VolumeState{State: InUse, Node: r.GetVolume().GetTarget()}, nil
	}
	*seen = sighting{node: nodes[0], epoch: r.GetVolume().GetEpoch(), at: now, working: true}
	return VolumeState{State: Maintenance, Node: nodes[0]}, nil
}

// errVolumeGone reports a volume deleted since the step listed it.
var errVolumeGone = errors.New("volume deleted")

// placement parses a volume's failure-domain level and policy.
func placement(level, policy string) (domain.FailureDomain, domain.PlacementPolicy, error) {
	l, err := domain.ParseFailureDomain(level)
	if err != nil {
		return 0, 0, err
	}
	p, err := domain.ParsePlacementPolicy(policy)
	return l, p, err
}

// destinations is what a step chooses destinations from.
type destinations struct {
	// Nodes that may take replicas, by listing order.
	candidates []string
	load       map[string]int
	// Every listed node: a staying replica may be on one that is no candidate.
	nodes map[string]*metav1.Node
	// Candidates the service refused in this step for a cause of their own, with its message. No
	// later chunk of the step is proposed to them.
	out map[string]string
}

// at is a node as the failure-domain rules see it: without labels if it is not listed.
func (d *destinations) at(node string) domain.NodeLoad {
	return domain.LoadFromLabels(node, d.load[node], d.nodes[node].GetLabels())
}

func (d *destinations) ref(node string) *metav1.ReplicaRef {
	return &metav1.ReplicaRef{Node: node, DeviceUuid: d.nodes[node].GetStoreUuid()}
}

// allowed returns the nodes the volume's policy lets the chunk move to: under strict those that
// Strict does not refuse, under bestEffort those that collide with no staying replica at the
// highest level, from the volume's down, at which there is any.
func (d *destinations) allowed(nodes []string, staying []domain.NodeLoad, level domain.FailureDomain, policy domain.PlacementPolicy) []string {
	if policy == domain.PolicyStrict {
		return filter(nodes, func(n string) bool { return domain.Strict(level, d.at(n), staying) == "" })
	}
	for ; ; level-- {
		ok := filter(nodes, func(n string) bool {
			_, _, collides := domain.Collision(level, d.at(n), staying)
			return !collides
		})
		if len(ok) > 0 || level == domain.DomainNode {
			return ok
		}
	}
}

// choose returns the destination of the chunk's replica on node. Without one, it returns the
// nodes the rules allow but for a copy of the chunk they have yet to delete: the chunk waits for
// them, and is blocked if there are none.
func (d *destinations) choose(ch *metav1.ChunkMeta, node string, level domain.FailureDomain, policy domain.PlacementPolicy) (to string, releasing []string) {
	left, staying := d.left(ch), d.staying(ch, node)
	releases := func(n string) bool {
		return slices.ContainsFunc(ch.GetReleasedRefs(), func(r *metav1.ReplicaRef) bool {
			return r.GetNode() == n && r.GetDeviceUuid() == d.nodes[n].GetStoreUuid()
		})
	}
	free := filter(left, func(n string) bool { return !releases(n) })
	if to = leastLoaded(d.allowed(free, staying, level, policy), d.load); to != "" {
		return to, nil
	}
	return "", d.allowed(filter(left, releases), staying, level, policy)
}

// left is the candidates without a replica of the chunk that this step's refusals did not take out.
func (d *destinations) left(ch *metav1.ChunkMeta) []string {
	return filter(d.without(ch), func(n string) bool { _, out := d.out[n]; return !out })
}

// without is the candidates without a replica of the chunk.
func (d *destinations) without(ch *metav1.ChunkMeta) []string {
	holds := replicaNodes(ch)
	return filter(d.candidates, func(n string) bool { return !slices.Contains(holds, n) })
}

// staying is the chunk's replicas other than node's.
func (d *destinations) staying(ch *metav1.ChunkMeta, node string) []domain.NodeLoad {
	var out []domain.NodeLoad
	for _, n := range replicaNodes(ch) {
		if n != node {
			out = append(out, d.at(n))
		}
	}
	return out
}

// why is the reason a chunk is blocked, the first that applies (docs/issues/18, S12). refusal is the
// service's last refusal of the chunk in this step, of collided if that was a collision.
func (d *destinations) why(ch *metav1.ChunkMeta, node, refusal, collided string, level domain.FailureDomain, policy domain.PlacementPolicy) string {
	all := d.without(ch)
	left := filter(d.left(ch), func(n string) bool { return n != collided })
	refused := ""
	if policy == domain.PolicyStrict {
		staying := d.staying(ch, node)
		if n := leastLoaded(filter(left, func(n string) bool { return domain.Strict(level, d.at(n), staying) != "" }), d.load); n != "" {
			refused = domain.Strict(level, d.at(n), staying)
		}
	}
	switch {
	case refused != "":
		return refused
	case refusal != "":
		return refusal
	case len(all) == 0:
		return "no eligible node"
	}
	slices.Sort(all)
	for i, n := range all {
		all[i] = n + ": " + d.out[n]
	}
	return "every candidate refused earlier in this step: " + strings.Join(all, "; ")
}

// maintainers is the nodes that may be the volume's maintenance target (docs/issues/17, S16), the
// one with the most of its chunks first, the lowest id among equals.
func (d *destinations) maintainers(v *metav1.Volume) []string {
	chunks := map[string]int{}
	for _, ch := range v.GetChunks() {
		on := replicaNodes(ch)
		if to := ch.GetMovingToRef().GetNode(); !slices.Contains(on, to) {
			on = append(on, to)
		}
		for _, id := range on {
			n := d.nodes[id]
			if _, witness := n.GetLabels()[WitnessLabel]; n.GetAlive() && !n.GetDraining() && !witness {
				chunks[id]++
			}
		}
	}
	return slices.SortedFunc(maps.Keys(chunks), func(a, b string) int {
		return cmp.Or(cmp.Compare(chunks[b], chunks[a]), strings.Compare(a, b))
	})
}

func filter(nodes []string, keep func(string) bool) []string {
	var out []string
	for _, n := range nodes {
		if keep(n) {
			out = append(out, n)
		}
	}
	return out
}

// stepVolume requests the moves of one volume's chunk replicas on the node, and reports what is
// left of it, and the destinations of the moves it was given.
func stepVolume(ctx context.Context, c metav1.MetadataServiceClient, node string, v *metav1.Volume,
	d *destinations) (p Progress, moved []string, err error) {
	level, policy, unknown := placement(v.GetFailureDomain(), v.GetFailureDomainPolicy())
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
chunks:
	for i, ch := range v.GetChunks() {
		if slices.ContainsFunc(ch.GetReleasedRefs(), func(r *metav1.ReplicaRef) bool { return r.GetNode() == node }) {
			p.Released++
		}
		from := replicaOn(ch, node)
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
		if released := ch.GetReleasedRefs(); len(released) >= domain.MaxReleasedRefs {
			names := make([]string, len(released))
			for j, r := range released {
				names[j] = r.GetNode()
			}
			p.Held = append(p.Held, fmt.Sprintf("volume %s: holding %d releases of chunk %d (nodes %s)", v.GetId(), len(released), i, strings.Join(names, ", ")))
			continue
		}
		refusal := ""
		for {
			to, releasing := d.choose(ch, node, level, policy)
			if to == "" {
				if len(releasing) > 0 {
					p.Held = append(p.Held, fmt.Sprintf("volume %s: chunk %d: only nodes releasing it are left (%s)", v.GetId(), i, strings.Join(releasing, ", ")))
				} else {
					block(d.why(ch, node, refusal, "", level, policy))
				}
				continue chunks
			}
			ref := d.ref(to)
			r, err := c.MoveReplica(ctx, &metav1.MoveReplicaRequest{
				Volume: v.GetId(), Chunk: uint32(i), FirstEpoch: v.GetFirstEpoch(), ExpectedVer: ch.GetIsrVer(),
				FromRef: from, ToRef: ref,
				ExpectedStoreGeneration: d.nodes[to].GetStoreGeneration(), Operation: moveOperation(v.GetId(), uint32(i), from, to, ref.GetDeviceUuid()),
				LegacyIncarnation: v.GetLegacyIncarnation(),
			})
			switch status.Code(err) {
			case codes.NotFound:
				// The volume deleted since it was listed, or the destination gone: tell which.
				switch _, gerr := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: v.GetId()}); status.Code(gerr) {
				case codes.NotFound:
					return p, moved, errVolumeGone
				case codes.OK:
				default:
					return p, moved, gerr
				}
			case codes.FailedPrecondition, codes.ResourceExhausted:
				refusal = status.Convert(err).Message()
				if status.Code(err) == codes.FailedPrecondition && strings.HasPrefix(refusal, domain.ErrCollision.Error()+": ") {
					// The labels changed since the step listed them. It concerns this chunk only.
					p.Refused++
					block(d.why(ch, node, refusal, to, level, policy))
					continue chunks
				}
				if status.Code(err) == codes.FailedPrecondition && !strings.HasPrefix(refusal, domain.DestinationRefusal) {
					// It concerns the volume: no other destination would do, and this one is not at fault.
					block(refusal)
					continue chunks
				}
				// It concerns the destination: choose another.
				d.out[to] = refusal
				continue
			}
			if err != nil {
				return p, moved, err
			}
			if r.GetApplied() {
				d.load[to]++
				moved = append(moved, to)
				p.Moving++
			} else if r.GetReason() != "" { // an older service gives none
				p.Held = append(p.Held, fmt.Sprintf("volume %s: move of chunk %d to %s refused: %s", v.GetId(), i, to, r.GetReason()))
			}
			continue chunks
		}
	}
	if blocked.Chunks > 0 {
		p.BlockedVolumes = append(p.BlockedVolumes, blocked)
	}
	return p, moved, nil
}

func replicaNodes(ch *metav1.ChunkMeta) []string {
	out := make([]string, 0, len(ch.GetReplicaRefs()))
	for _, r := range ch.GetReplicaRefs() {
		out = append(out, r.GetNode())
	}
	return out
}

func replicaOn(ch *metav1.ChunkMeta, node string) *metav1.ReplicaRef {
	for _, r := range ch.GetReplicaRefs() {
		if r.GetNode() == node {
			return r
		}
	}
	return nil
}

func moveOperation(volume string, chunk uint32, from *metav1.ReplicaRef, to, toUUID string) []byte {
	h := sha256.New()
	h.Write([]byte("FLDRAIN-MOVE-1"))
	h.Write([]byte(volume))
	var idx [4]byte
	binary.BigEndian.PutUint32(idx[:], chunk)
	h.Write(idx[:])
	h.Write([]byte(from.GetNode()))
	h.Write([]byte(from.GetDeviceUuid()))
	h.Write([]byte(to))
	h.Write([]byte(toUUID))
	sum := h.Sum(nil)
	return sum[:16]
}

// leastLoaded returns the least loaded of nodes, the lowest id among equals; "" if there is none.
func leastLoaded(nodes []string, load map[string]int) string {
	if len(nodes) == 0 {
		return ""
	}
	return slices.MinFunc(nodes, func(a, b string) int {
		return cmp.Or(cmp.Compare(load[a], load[b]), strings.Compare(a, b))
	})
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
