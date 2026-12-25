// Package rebuild requests new replicas for the ones on failed nodes (docs/issues/45, S9 to S17).
//
// Each step reads the records, and requests a move off the failed node for every chunk replica
// lost there, those of the least redundancy first, each to the destination a drain would choose
// among the active nodes. The volumes' targets carry the moves out; for a volume that no client
// holds, the rebuild asks for a maintenance attach, as a drain does. Nothing is kept but the
// records: what a Rebuilder remembers serves progress only.
package rebuild

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/domain"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DefaultBackoff is how long a chunk the service refused is not asked again.
	DefaultBackoff = 30 * time.Second
	callTimeout    = 5 * time.Second
)

// Reader is what the report needs of the metadata service. A MetadataServiceClient is one.
type Reader interface {
	ListNodes(context.Context, *metav1.ListNodesRequest, ...grpc.CallOption) (*metav1.ListNodesResponse, error)
	ListVolumes(context.Context, *metav1.ListVolumesRequest, ...grpc.CallOption) (*metav1.ListVolumesResponse, error)
	relocate.VolumeReader
}

// Port is what the rebuild needs of the metadata service. A MetadataServiceClient is one. Any call
// may return an error that wraps ErrOwnershipLost or ErrStale.
type Port interface {
	Reader
	MoveReplica(context.Context, *metav1.MoveReplicaRequest, ...grpc.CallOption) (*metav1.MoveReplicaResponse, error)
	AttachMaintenance(context.Context, *metav1.AttachMaintenanceRequest, ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error)
}

type lostNodesKey struct{}

// WithLostNodes is the context of an AttachMaintenance for a volume that lost replicas on nodes.
func WithLostNodes(ctx context.Context, nodes []string) context.Context {
	return context.WithValue(ctx, lostNodesKey{}, nodes)
}

// LostNodes is, in the context of an AttachMaintenance, the nodes with the volume's lost replicas. A
// Port that finds none of them failed any more answers ErrStale.
func LostNodes(ctx context.Context) []string {
	nodes, _ := ctx.Value(lostNodesKey{}).([]string)
	return nodes
}

// ErrOwnershipLost is a Port's answer once this instance no longer owns the rebuild.
var ErrOwnershipLost = errors.New("the ownership of the rebuild was lost")

// ErrStale ends a step that acts on what is no longer so: the policy changed, or a node it took for
// failed was admitted. The next step reads again.
var ErrStale = errors.New("changed since the step read it")

// Rebuilder runs the rebuild, step by step, for the instance that owns it. It is not safe for
// concurrent use.
type Rebuilder struct {
	// How long a maintenance node may take no epoch, and a volume's lost replicas not go down, before
	// another node is asked.
	Stall time.Duration
	// How long a chunk the service refused is not asked again.
	Backoff time.Duration
	Now     func() time.Time
	Log     *slog.Logger

	port Port
	lost bool
	// By volume, those with lost replicas.
	watches map[string]*relocate.Watch
	refused map[chunkID]refusal
	// The blocked replicas already logged.
	known map[blockedReplica]bool
}

type chunkID struct {
	volume string
	chunk  int
}

type refusal struct {
	at time.Time
	block
}

type blockedReplica struct {
	node string
	chunkID
	reason Reason
}

// New returns a Rebuilder. Its caller steps it only while it owns the rebuild and the policy is on.
func New(p Port) *Rebuilder {
	r := &Rebuilder{Stall: relocate.Stall, Backoff: DefaultBackoff, Now: time.Now, Log: slog.Default(), port: p}
	r.Reset()
	return r
}

// Reset forgets everything, for a new acquisition of the ownership.
func (r *Rebuilder) Reset() {
	r.lost = false
	r.watches = map[string]*relocate.Watch{}
	r.refused = map[chunkID]refusal{}
	r.known = map[blockedReplica]bool{}
}

// Step requests the moves and maintenance attaches that the lost replicas need, and reports what is
// left. Once a call says that the ownership was lost it asks nothing more and returns
// ErrOwnershipLost, as does every step until Reset. Once one says ErrStale, only this step ends so.
func (r *Rebuilder) Step(ctx context.Context) (Report, error) {
	if r.lost {
		return Report{}, ErrOwnershipLost
	}
	g := &guard{Port: r.port, log: r.Log}
	rep, err := r.step(ctx, g)
	r.lost = errors.Is(g.ended, ErrOwnershipLost)
	return rep, err
}

// Status is the report as the records give it, and asks nothing. The service's refusals, which only
// the instance that asked knows, are not in it.
func Status(ctx context.Context, c Reader) (Report, error) {
	p, err := read(ctx, c)
	if err != nil {
		return Report{}, err
	}
	for _, l := range p.lost() {
		if level, policy, ok := p.askable(l); ok {
			o := p.d.Pick(l.v.GetChunks()[l.chunk], l.node, level, policy)
			l.v.settle(l.chunk, o)
		}
	}
	for _, v := range p.vols {
		v.target = p.plan(&relocate.Watch{}, v, time.Now(), relocate.Stall)
	}
	return p.report(), nil
}

func (r *Rebuilder) step(ctx context.Context, g *guard) (Report, error) {
	p, err := read(ctx, g)
	if err != nil {
		return Report{}, err
	}
	if len(p.failed) == 0 {
		r.Reset()
		return p.report(), nil
	}
	lost := p.lost()
	for _, l := range lost {
		if err := r.move(ctx, g, p, l); err != nil {
			return Report{}, err
		}
	}
	asked := map[*volume]bool{}
	for _, l := range lost {
		if !asked[l.v] {
			asked[l.v] = true
			if err := r.maintain(ctx, g, p, l.v); err != nil {
				return Report{}, err
			}
		}
	}
	for id := range r.watches {
		if v := p.volume(id); (v == nil || p.count(v) == 0) && !slices.Contains(p.unavailable, id) {
			delete(r.watches, id)
		}
	}
	for id, f := range r.refused {
		if r.Now().Sub(f.at) >= r.Backoff {
			delete(r.refused, id)
		}
	}
	r.logBlocked(p)
	return p.report(), nil
}

// move requests the move of a lost replica, unless its chunk has one pending.
func (r *Rebuilder) move(ctx context.Context, g *guard, p *pass, l lostReplica) error {
	v, id := l.v, chunkID{l.v.GetId(), l.chunk}
	if v.skip {
		return nil
	}
	level, policy, ok := p.askable(l)
	if !ok {
		return nil
	}
	if f, ok := r.refused[id]; ok && r.Now().Sub(f.at) < r.Backoff {
		v.blocks[l.chunk] = f.block
		return nil
	}
	ch := v.GetChunks()[l.chunk]
	o, err := p.d.Propose(ctx, g, v.Volume, l.chunk, relocate.ReplicaOn(ch, l.node), level, policy)
	switch {
	case errors.Is(err, relocate.ErrVolumeGone):
		p.drop(v)
		return nil
	case unreadable(err):
		p.setUnavailable(v)
		return nil
	case status.Code(err) == codes.NotFound: // the destination: the next pass lists it no more
		v.skip = true
		return nil
	case err != nil:
		return fmt.Errorf("move of chunk %d of volume %s off %s: %w", l.chunk, v.GetId(), l.node, err)
	}
	if v.settle(l.chunk, o) {
		r.refused[id] = refusal{at: r.Now(), block: v.blocks[l.chunk]}
	}
	return nil
}

// maintain asks for the volume's maintenance attach, if one is due.
func (r *Rebuilder) maintain(ctx context.Context, g *guard, p *pass, v *volume) error {
	if v.gone {
		return nil
	}
	// Read again: with the moves just requested, and what others did meanwhile.
	a, err := relocate.ReadVolume(ctx, g, v.GetId())
	switch {
	case status.Code(err) == codes.NotFound:
		p.drop(v)
		return nil
	case unreadable(err):
		p.setUnavailable(v)
		return nil
	case err != nil:
		return fmt.Errorf("volume %s: %w", v.GetId(), err)
	}
	v.Volume = a
	left := p.count(v)
	if left == 0 {
		return nil
	}
	w, now := r.watches[v.GetId()], r.Now()
	if w == nil {
		w = &relocate.Watch{}
		r.watches[v.GetId()] = w
	}
	w.Count(left, now)
	v.target = p.plan(w, v, now, r.Stall)
	if v.target.State == relocate.Due {
		v.target, err = w.Ask(WithLostNodes(ctx, p.lostOn(v)), g, v.GetId(), v.target.Node, now)
		switch {
		case unreadable(err):
			p.setUnavailable(v)
		case err != nil:
			return fmt.Errorf("maintenance attach of volume %s: %w", v.GetId(), err)
		}
	}
	return nil
}

func (r *Rebuilder) logBlocked(p *pass) {
	known := map[blockedReplica]bool{}
	for k := range r.known {
		if slices.Contains(p.unavailable, k.volume) {
			known[k] = true
		}
	}
	p.eachNamed(func(node string, v *volume, chunk int) {
		b := p.blockOf(v, chunk)
		if b.reason == "" {
			return
		}
		k := blockedReplica{node, chunkID{v.GetId(), chunk}, b.reason}
		if !r.known[k] {
			r.Log.Warn("rebuild blocked", "node", node, "volume", k.volume, "chunk", chunk, "reason", string(b.reason), "detail", b.detail)
		}
		known[k] = true
	})
	r.known = known
}

// guard is the Port as a step uses it: each call bounded in time, each request logged, and no call
// made once one has ended the step.
type guard struct {
	Port
	log   *slog.Logger
	ended error // ErrOwnershipLost or ErrStale
}

func call[Q, A any](ctx context.Context, g *guard, f func(context.Context, Q, ...grpc.CallOption) (A, error), q Q, opts []grpc.CallOption) (A, error) {
	var none A
	if g.ended != nil {
		return none, g.ended
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	a, err := f(ctx, q, opts...)
	for _, end := range []error{ErrOwnershipLost, ErrStale} {
		if errors.Is(err, end) {
			// Bare, so that no status it may wrap is taken for the service's answer.
			g.ended = end
			return none, end
		}
	}
	return a, err
}

func (g *guard) ListNodes(ctx context.Context, q *metav1.ListNodesRequest, opts ...grpc.CallOption) (*metav1.ListNodesResponse, error) {
	return call(ctx, g, g.Port.ListNodes, q, opts)
}

func (g *guard) ListVolumes(ctx context.Context, q *metav1.ListVolumesRequest, opts ...grpc.CallOption) (*metav1.ListVolumesResponse, error) {
	return call(ctx, g, g.Port.ListVolumes, q, opts)
}

func (g *guard) GetVolume(ctx context.Context, q *metav1.GetVolumeRequest, opts ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	return call(ctx, g, g.Port.GetVolume, q, opts)
}

func (g *guard) ReadIdentityVolumePage(ctx context.Context, q *metav1.ReadIdentityVolumePageRequest, opts ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	return call(ctx, g, g.Port.ReadIdentityVolumePage, q, opts)
}

func (g *guard) MoveReplica(ctx context.Context, q *metav1.MoveReplicaRequest, opts ...grpc.CallOption) (*metav1.MoveReplicaResponse, error) {
	a, err := call(ctx, g, g.Port.MoveReplica, q, opts)
	g.log.Info("rebuild requested a move", "volume", q.GetVolume(), "chunk", q.GetChunk(), "from", q.GetFromRef().GetNode(), "to", q.GetToRef().GetNode(),
		"applied", a.GetApplied(), "refusal", refusalText(a.GetReason(), err))
	return a, err
}

func (g *guard) AttachMaintenance(ctx context.Context, q *metav1.AttachMaintenanceRequest, opts ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error) {
	a, err := call(ctx, g, g.Port.AttachMaintenance, q, opts)
	g.log.Info("rebuild requested a maintenance attach", "volume", q.GetVolume(), "node", q.GetNode(),
		"applied", a.GetApplied(), "refusal", refusalText("", err))
	return a, err
}

func refusalText(reason string, err error) string {
	if err != nil {
		return err.Error()
	}
	return reason
}

// unreadable reports an answer that concerns one volume, whose records the service cannot give.
func unreadable(err error) bool {
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.DataLoss, codes.Internal:
		return true
	}
	return false
}

// pass is what one step read, and what became of it.
type pass struct {
	nodes  map[string]*metav1.Node
	failed []string // sorted
	vols   []*volume
	// Volumes whose membership the service refuses to give.
	unavailable []string
	d           *relocate.Destinations
}

type volume struct {
	*metav1.Volume
	// Why each chunk without a move pending has none.
	blocks map[int]block
	target relocate.Target
	// The destinations of the moves the step requested.
	moved []string
	// Ask no more moves in this pass; gone: nor anything else.
	skip, gone bool
}

type lostReplica struct {
	v          *volume
	chunk      int
	node       string
	redundancy int
}

// read reads the nodes, and the volumes if a node has failed.
func read(ctx context.Context, c Reader) (*pass, error) {
	p := &pass{nodes: map[string]*metav1.Node{}}
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range nodes.GetNodes() {
		p.nodes[n.GetId()] = n
		if n.GetState() == metav1.NodeState_NODE_STATE_FAILED {
			p.failed = append(p.failed, n.GetId())
		}
	}
	slices.Sort(p.failed)
	if len(p.failed) == 0 {
		return p, nil
	}
	ids, err := c.ListVolumes(ctx, &metav1.ListVolumesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var vols []*metav1.Volume
	for _, id := range slices.Sorted(slices.Values(ids.GetIds())) {
		v, err := relocate.ReadVolume(ctx, c, id)
		switch {
		case status.Code(err) == codes.NotFound: // deleted since it was listed
		case unreadable(err):
			p.unavailable = append(p.unavailable, id)
		case err != nil:
			return nil, fmt.Errorf("volume %s: %w", id, err)
		case v.GetIdentitySchema() != 2:
			return nil, status.Error(codes.FailedPrecondition, "the rebuild requires identity membership")
		default:
			vols = append(vols, v)
			p.vols = append(p.vols, &volume{Volume: v, blocks: map[int]block{}})
		}
	}
	p.d = relocate.NewDestinations(nodes.GetNodes(), vols, relocate.Active)
	return p, nil
}

func (p *pass) volume(id string) *volume {
	for _, v := range p.vols {
		if v.GetId() == id {
			return v
		}
	}
	return nil
}

func (p *pass) drop(v *volume) {
	v.skip, v.gone = true, true
	p.d.Unload(v.moved)
	p.vols = slices.DeleteFunc(p.vols, func(o *volume) bool { return o == v })
}

func (p *pass) setUnavailable(v *volume) {
	v.skip, v.gone = true, true
	p.unavailable = append(p.unavailable, v.GetId())
	p.vols = slices.DeleteFunc(p.vols, func(o *volume) bool { return o == v })
}

// redundancy is the chunk's ISR members on active nodes.
func (p *pass) redundancy(ch *metav1.ChunkMeta) int { return p.members(ch, relocate.Active) }

func (p *pass) members(ch *metav1.ChunkMeta, on func(*metav1.Node) bool) int {
	n := 0
	for _, r := range ch.GetIsrRefs() {
		if on(p.nodes[r.GetNode()]) {
			n++
		}
	}
	return n
}

// lost is the replicas on failed nodes, in the order in which moves are asked.
func (p *pass) lost() []lostReplica {
	var out []lostReplica
	for _, v := range p.vols {
		for i, ch := range v.GetChunks() {
			for _, node := range p.failed {
				if relocate.ReplicaOn(ch, node) != nil {
					out = append(out, lostReplica{v, i, node, p.redundancy(ch)})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b lostReplica) int {
		return cmp.Or(cmp.Compare(a.redundancy, b.redundancy), cmp.Compare(a.v.GetId(), b.v.GetId()),
			cmp.Compare(a.chunk, b.chunk), cmp.Compare(a.node, b.node))
	})
	return out
}

// count is the volume's lost replicas.
func (p *pass) count(v *volume) int {
	n := 0
	for _, ch := range v.GetChunks() {
		for _, node := range p.failed {
			if relocate.ReplicaOn(ch, node) != nil {
				n++
			}
		}
	}
	return n
}

// lostOn is the failed nodes that hold a replica of the volume.
func (p *pass) lostOn(v *volume) []string {
	var out []string
	for _, node := range p.failed {
		if slices.ContainsFunc(v.GetChunks(), func(ch *metav1.ChunkMeta) bool { return relocate.ReplicaOn(ch, node) != nil }) {
			out = append(out, node)
		}
	}
	return out
}

// askable reports whether a move of the lost replica may be asked, under the volume's failure
// domain. If not, the chunk has a move pending, or is blocked.
func (p *pass) askable(l lostReplica) (level domain.FailureDomain, policy domain.PlacementPolicy, ok bool) {
	ch := l.v.GetChunks()[l.chunk]
	if relocate.ReplicaOn(ch, l.node) == nil || ch.GetMovingFromRef() != nil {
		return
	}
	if !l.v.GetHeld() && p.belowMinimum(l.v, ch) {
		return // no new target could carry it out: blockOf says so
	}
	level, policy, err := relocate.Placement(l.v.GetFailureDomain(), l.v.GetFailureDomainPolicy())
	if err != nil {
		l.v.blocks[l.chunk] = block{NoDestination, "failure domain or policy not known to the rebuild"}
	}
	return level, policy, err == nil
}

// belowMinimum: too few ISR members answer for a new target to get past fencing.
func (p *pass) belowMinimum(v *volume, ch *metav1.ChunkMeta) bool {
	return p.members(ch, (*metav1.Node).GetAlive) < int(v.GetMinIsr())
}

// destinationLost is why the chunk's pending move cannot end, "" if it may.
func (p *pass) destinationLost(ch *metav1.ChunkMeta) string {
	to := ch.GetMovingToRef().GetNode()
	switch p.nodes[to].GetState() {
	case metav1.NodeState_NODE_STATE_MISSING:
		return fmt.Sprintf("destination %q is missing", to)
	case metav1.NodeState_NODE_STATE_FAILED:
		return fmt.Sprintf("destination %q has failed", to)
	}
	return ""
}

// plan finds who carries the volume's moves out. No attach is due while a pending move is one that
// a new target could never end (S12).
func (p *pass) plan(w *relocate.Watch, v *volume, now time.Time, stall time.Duration) relocate.Target {
	ask := !slices.ContainsFunc(v.GetChunks(), func(ch *metav1.ChunkMeta) bool { return p.stuck(v, ch).reason != "" })
	return w.Plan(v.Volume, now, stall, ask, p.d)
}

// stuck is why no target could carry the chunk's pending move out.
func (p *pass) stuck(v *volume, ch *metav1.ChunkMeta) block {
	if ch.GetMovingFromRef() == nil {
		return block{}
	}
	if p.belowMinimum(v, ch) {
		return p.atMinimum(v, ch)
	}
	if why := p.destinationLost(ch); why != "" {
		return block{DestinationLost, why}
	}
	return block{}
}

func (p *pass) atMinimum(v *volume, ch *metav1.ChunkMeta) block {
	return block{ISRMinimum, fmt.Sprintf("%d of %d in-sync replicas on live nodes, the minimum is %d",
		p.members(ch, (*metav1.Node).GetAlive), len(ch.GetIsrRefs()), v.GetMinIsr())}
}

// settle notes what became of the chunk's move, and reports whether the service refused the chunk:
// it is then not asked again before the back-off ends.
func (v *volume) settle(chunk int, o relocate.Outcome) (refused bool) {
	set := func(reason Reason, detail string) { v.blocks[chunk] = block{reason, detail} }
	switch o.Verdict {
	case relocate.Applied:
		v.moved = append(v.moved, o.To)
		// The chunk's other lost replicas wait for this move. The record is read again before the
		// report.
		v.GetChunks()[chunk].MovingFromRef = &metav1.ReplicaRef{}
	case relocate.AtBound:
		set(Releases, fmt.Sprintf("holding %d releases of chunk %d", len(v.GetChunks()[chunk].GetReleasedRefs()), chunk))
	case relocate.Releasing:
		why := "only nodes releasing it are left"
		if o.Refused {
			why += "; refused: " + o.Why
		}
		set(Releases, why)
		return o.Refused
	case relocate.NoDestination:
		set(NoDestination, o.Why)
		return o.Refused
	case relocate.Collided, relocate.VolumeRefused:
		set(NoDestination, o.Why)
		return true
	case relocate.NotApplied:
		was, is := v.GetChunks()[chunk], o.Chunk
		if o.Why == "" || is != nil && (is.GetMovingFromRef() != nil || is.GetIsrVer() != was.GetIsrVer()) {
			return false // changed since it was read: the next pass reads it again
		}
		reason := NoDestination
		if releases(is, o.To) {
			reason = Releases
		}
		set(reason, o.Why)
		return true
	}
	return false
}

func releases(ch *metav1.ChunkMeta, node string) bool {
	return len(ch.GetReleasedRefs()) >= domain.MaxReleasedRefs ||
		slices.ContainsFunc(ch.GetReleasedRefs(), func(r *metav1.ReplicaRef) bool { return r.GetNode() == node })
}
