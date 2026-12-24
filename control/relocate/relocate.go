// Package relocate is what a drain and the rebuild share (docs/issues/45): the choice of a replica's
// destination, the request of its move with the meaning of each answer, and who carries a volume's
// moves out.
package relocate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"strings"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WitnessLabel marks a node that holds no volume data (as in the metadata service).
const WitnessLabel = "flaminio.io/witness"

// Client is the part of the metadata service that requests need.
type Client interface {
	GetVolume(context.Context, *metav1.GetVolumeRequest, ...grpc.CallOption) (*metav1.GetVolumeResponse, error)
	MoveReplica(context.Context, *metav1.MoveReplicaRequest, ...grpc.CallOption) (*metav1.MoveReplicaResponse, error)
	AttachMaintenance(context.Context, *metav1.AttachMaintenanceRequest, ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error)
}

// ErrVolumeGone reports a volume deleted since it was listed.
var ErrVolumeGone = errors.New("volume deleted")

// Active reports whether the node is listed as active. A service older than the states gives none,
// and no reason; a state that cannot be read is listed with a reason.
func Active(n *metav1.Node) bool {
	return n != nil && (n.GetState() == metav1.NodeState_NODE_STATE_ACTIVE ||
		n.GetState() == metav1.NodeState_NODE_STATE_UNSPECIFIED && n.GetStateReason() == "")
}

// Placeable reports whether the node's state lets it take new replicas and new maintenance attaches
// (docs/issues/45, S7): not failed, nor unreadable.
func Placeable(n *metav1.Node) bool {
	return Active(n) || n.GetState() == metav1.NodeState_NODE_STATE_MISSING
}

// Placement parses a volume's failure-domain level and policy.
func Placement(level, policy string) (domain.FailureDomain, domain.PlacementPolicy, error) {
	l, err := domain.ParseFailureDomain(level)
	if err != nil {
		return 0, 0, err
	}
	p, err := domain.ParsePlacementPolicy(policy)
	return l, p, err
}

// Destinations is what a step chooses nodes from.
type Destinations struct {
	// Nodes that may take replicas, by listing order.
	candidates []string
	load       map[string]int
	// Every listed node: a staying replica may be on one that is no candidate.
	nodes map[string]*metav1.Node
	// Whether a node's state lets it take new work.
	eligible func(*metav1.Node) bool
	// Candidates the service refused in this step for a cause of their own, with its message. No
	// later chunk of the step is proposed to them.
	out map[string]string
}

// NewDestinations returns the choice among nodes, loaded by vols, whose state eligible accepts.
func NewDestinations(nodes []*metav1.Node, vols []*metav1.Volume, eligible func(*metav1.Node) bool) *Destinations {
	d := &Destinations{load: map[string]int{}, nodes: map[string]*metav1.Node{}, eligible: eligible, out: map[string]string{}}
	for _, v := range vols {
		for _, ch := range v.GetChunks() {
			for _, n := range replicaNodes(ch) {
				d.load[n]++
			}
			if to := ch.GetMovingToRef().GetNode(); to != "" {
				d.load[to]++
			}
		}
	}
	for _, n := range nodes {
		d.nodes[n.GetId()] = n
		if allowed(n) && eligible(n) && n.GetStoreUuid() != "" && n.GetStoreGeneration() != 0 {
			d.candidates = append(d.candidates, n.GetId())
		}
	}
	return d
}

// allowed reports whether a node may take work, but for its state.
func allowed(n *metav1.Node) bool {
	_, witness := n.GetLabels()[WitnessLabel]
	return n.GetAlive() && !n.GetDraining() && !witness
}

// Node is a listed node, nil if there is none of that id.
func (d *Destinations) Node(id string) *metav1.Node { return d.nodes[id] }

// Unload takes back the weight of moves to the given nodes.
func (d *Destinations) Unload(to []string) {
	for _, n := range to {
		d.load[n]--
	}
}

// at is a node as the failure-domain rules see it: without labels if it is not listed.
func (d *Destinations) at(node string) domain.NodeLoad {
	return domain.LoadFromLabels(node, d.load[node], d.nodes[node].GetLabels())
}

func (d *Destinations) ref(node string) *metav1.ReplicaRef {
	return &metav1.ReplicaRef{Node: node, DeviceUuid: d.nodes[node].GetStoreUuid()}
}

// allowed returns the nodes the volume's policy lets the chunk move to: under strict those that
// Strict does not refuse, under bestEffort those that collide with no staying replica at the
// highest level, from the volume's down, at which there is any.
func (d *Destinations) allowed(nodes []string, staying []domain.NodeLoad, level domain.FailureDomain, policy domain.PlacementPolicy) []string {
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
func (d *Destinations) choose(ch *metav1.ChunkMeta, node string, level domain.FailureDomain, policy domain.PlacementPolicy) (to string, releasing []string) {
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
func (d *Destinations) left(ch *metav1.ChunkMeta) []string {
	return filter(d.without(ch), func(n string) bool { _, out := d.out[n]; return !out })
}

// without is the candidates without a replica of the chunk.
func (d *Destinations) without(ch *metav1.ChunkMeta) []string {
	holds := replicaNodes(ch)
	return filter(d.candidates, func(n string) bool { return !slices.Contains(holds, n) })
}

// staying is the chunk's replicas other than node's.
func (d *Destinations) staying(ch *metav1.ChunkMeta, node string) []domain.NodeLoad {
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
func (d *Destinations) why(ch *metav1.ChunkMeta, node, refusal, collided string, level domain.FailureDomain, policy domain.PlacementPolicy) string {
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
	return "every candidate refused earlier in this step: " + strings.Join(d.refusals(ch), "; ")
}

// refusals is the chunk's candidates that this step's refusals took out, each with its message.
func (d *Destinations) refusals(ch *metav1.ChunkMeta) []string {
	var out []string
	for _, n := range d.without(ch) {
		if why, refused := d.out[n]; refused {
			out = append(out, n+": "+why)
		}
	}
	slices.Sort(out)
	return out
}

// maintainers is the nodes that may be the volume's maintenance target (docs/issues/17, S16), the
// one with the most of its chunks first, the lowest id among equals.
func (d *Destinations) maintainers(v *metav1.Volume) []string {
	chunks := map[string]int{}
	for _, ch := range v.GetChunks() {
		on := replicaNodes(ch)
		if to := ch.GetMovingToRef().GetNode(); !slices.Contains(on, to) {
			on = append(on, to)
		}
		for _, id := range on {
			if allowed(d.nodes[id]) {
				chunks[id]++
			}
		}
	}
	return slices.SortedFunc(maps.Keys(chunks), func(a, b string) int {
		return cmp.Or(cmp.Compare(chunks[b], chunks[a]), strings.Compare(a, b))
	})
}

// Verdict is what became of a chunk's move.
type Verdict int

const (
	// Chosen: To is the destination, nothing asked yet. Only Pick gives it.
	Chosen Verdict = iota
	// Applied: the move to To is recorded.
	Applied
	// AtBound: the chunk holds as many releases as it may.
	AtBound
	// Releasing: only Nodes are left, which have yet to delete a copy of the chunk.
	Releasing
	// NoDestination: no node is left for the chunk, for the reason Why.
	NoDestination
	// Collided: To breaks the volume's failure domain by its current labels. It stays a candidate.
	Collided
	// VolumeRefused: the refusal Why concerns the volume, and no other destination would do.
	VolumeRefused
	// NotApplied: the chunk as the service has it, Chunk, takes no such move, for the reason Why.
	NotApplied
)

// Outcome is the answer to one chunk's move.
type Outcome struct {
	Verdict Verdict
	To, Why string
	Nodes   []string
	Chunk   *metav1.ChunkMeta
	// With NoDestination and Releasing: the service refused one of the chunk's candidates in this
	// step. With Releasing, Why names them.
	Refused bool
}

// Pick chooses the destination of the chunk's replica on node, and asks nothing.
func (d *Destinations) Pick(ch *metav1.ChunkMeta, node string, level domain.FailureDomain, policy domain.PlacementPolicy) Outcome {
	return d.pick(ch, node, "", level, policy)
}

func (d *Destinations) pick(ch *metav1.ChunkMeta, node, refusal string, level domain.FailureDomain, policy domain.PlacementPolicy) Outcome {
	if len(ch.GetReleasedRefs()) >= domain.MaxReleasedRefs {
		return Outcome{Verdict: AtBound}
	}
	to, releasing := d.choose(ch, node, level, policy)
	refused := d.refusals(ch)
	switch {
	case to != "":
		return Outcome{Verdict: Chosen, To: to}
	case len(releasing) > 0:
		return Outcome{Verdict: Releasing, Nodes: releasing, Why: strings.Join(refused, "; "), Refused: len(refused) > 0}
	}
	return Outcome{Verdict: NoDestination, Why: d.why(ch, node, refusal, "", level, policy), Refused: len(refused) > 0}
}

// Propose requests the move of the replica from of chunk i, to the next destination as long as the
// service refuses one for a cause of its own. It returns ErrVolumeGone for a deleted volume.
func (d *Destinations) Propose(ctx context.Context, c Client, v *metav1.Volume, i int, from *metav1.ReplicaRef,
	level domain.FailureDomain, policy domain.PlacementPolicy) (Outcome, error) {
	ch, refusal := v.GetChunks()[i], ""
	for {
		o := d.pick(ch, from.GetNode(), refusal, level, policy)
		if o.Verdict != Chosen {
			return o, nil
		}
		to, ref := o.To, d.ref(o.To)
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
				return Outcome{}, ErrVolumeGone
			case codes.OK:
			default:
				return Outcome{}, gerr
			}
		case codes.FailedPrecondition, codes.ResourceExhausted:
			refusal = status.Convert(err).Message()
			if status.Code(err) == codes.FailedPrecondition && strings.HasPrefix(refusal, domain.ErrCollision.Error()+": ") {
				// The labels changed since the step listed them. It concerns this chunk only.
				return Outcome{Verdict: Collided, To: to, Why: d.why(ch, from.GetNode(), refusal, to, level, policy)}, nil
			}
			if status.Code(err) == codes.FailedPrecondition && !strings.HasPrefix(refusal, domain.DestinationRefusal) {
				// It concerns the volume: no other destination would do, and this one is not at fault.
				return Outcome{Verdict: VolumeRefused, To: to, Why: refusal}, nil
			}
			// It concerns the destination: choose another.
			d.out[to] = refusal
			continue
		}
		if err != nil {
			return Outcome{}, err
		}
		if !r.GetApplied() {
			return Outcome{Verdict: NotApplied, To: to, Why: r.GetReason(), Chunk: r.GetChunk()}, nil
		}
		d.load[to]++
		return Outcome{Verdict: Applied, To: to}, nil
	}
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

func replicaNodes(ch *metav1.ChunkMeta) []string {
	out := make([]string, 0, len(ch.GetReplicaRefs()))
	for _, r := range ch.GetReplicaRefs() {
		out = append(out, r.GetNode())
	}
	return out
}

// ReplicaOn is the chunk's replica on node, nil if it has none.
func ReplicaOn(ch *metav1.ChunkMeta, node string) *metav1.ReplicaRef {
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
