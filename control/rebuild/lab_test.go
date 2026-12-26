package rebuild_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
)

const keys = "/flaminio/v1/"

// lab is the metadata service in memory, a rebuild that owns it, its clock and what it asked.
type lab struct {
	t     *testing.T
	svc   *service.Service
	store kv.KV
	r     *rebuild.Rebuilder
	now   time.Time
	log   bytes.Buffer
	// The instance that owns the rebuild: the calls of any other fail.
	owner string
	// Every call, and the requests among them ("v/0 b>d", "v @a").
	calls int
	asks  []string
	// By volume, the lost nodes that its attaches named.
	lost map[string][]string
	// Runs before a request, and may answer it with an error; after: once it was made.
	before, after func(req any) error
}

func pass(any) error { return nil }

func newLab(t *testing.T, nodes ...string) *lab {
	t.Helper()
	l := &lab{t: t, store: kv.NewMem(nil), now: time.Unix(1000, 0), owner: "one", before: pass, after: pass, lost: map[string][]string{}}
	mode, err := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	l.put(domain.IdentityModeKey(), mode)
	l.svc = service.New(l.store, service.Options{})
	for _, n := range nodes {
		l.node(n, nil)
	}
	l.r = l.rebuilder("one")
	return l
}

func (l *lab) rebuilder(name string) *rebuild.Rebuilder {
	r := rebuild.New(&port{l, name})
	r.Now = func() time.Time { return l.now }
	r.Log = slog.New(slog.NewTextHandler(&l.log, nil))
	return r
}

// port is the service in the process, as the rebuild of one instance calls it.
type port struct {
	l    *lab
	name string
}

func call[Q, A any](p *port, ctx context.Context, f func(context.Context, Q) (A, error), q Q) (A, error) {
	var none A
	p.l.calls++
	if err := p.l.before(q); err != nil {
		return none, err
	}
	if p.l.owner != p.name {
		// With a status inside, which is not to be taken for the service's answer.
		return none, fmt.Errorf("instance %s: %w: %w", p.name, rebuild.ErrOwnershipLost, status.Error(codes.FailedPrecondition, "destination compare"))
	}
	a, err := f(ctx, q)
	if err == nil {
		err = p.l.after(q)
	}
	if err != nil {
		return none, err
	}
	return a, nil
}

func (p *port) ListNodes(ctx context.Context, q *metav1.ListNodesRequest, _ ...grpc.CallOption) (*metav1.ListNodesResponse, error) {
	return call(p, ctx, p.l.svc.ListNodes, q)
}

func (p *port) ListVolumes(ctx context.Context, q *metav1.ListVolumesRequest, _ ...grpc.CallOption) (*metav1.ListVolumesResponse, error) {
	return call(p, ctx, p.l.svc.ListVolumes, q)
}

func (p *port) GetVolume(ctx context.Context, q *metav1.GetVolumeRequest, _ ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	return call(p, ctx, p.l.svc.GetVolume, q)
}

func (p *port) ReadIdentityVolumePage(ctx context.Context, q *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	return call(p, ctx, p.l.svc.ReadIdentityVolumePage, q)
}

func (p *port) MoveReplica(ctx context.Context, q *metav1.MoveReplicaRequest, _ ...grpc.CallOption) (*metav1.MoveReplicaResponse, error) {
	p.l.asks = append(p.l.asks, fmt.Sprintf("%s/%d %s>%s", q.GetVolume(), q.GetChunk(), q.GetFromRef().GetNode(), q.GetToRef().GetNode()))
	return call(p, ctx, p.l.svc.MoveReplica, q)
}

func (p *port) AttachMaintenance(ctx context.Context, q *metav1.AttachMaintenanceRequest, _ ...grpc.CallOption) (*metav1.AttachMaintenanceResponse, error) {
	p.l.asks = append(p.l.asks, q.GetVolume()+" @"+q.GetNode())
	p.l.lost[q.GetVolume()] = rebuild.LostNodes(ctx)
	return call(p, ctx, p.l.svc.AttachMaintenance, q)
}

func ok[A any](l *lab, a A, err error) A {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
	return a
}

func (l *lab) put(key string, value []byte) {
	l.t.Helper()
	if ok, err := l.store.Txn(context.Background(), nil, []kv.Op{{Key: key, Value: value, Delete: value == nil}}); err != nil || !ok {
		l.t.Fatal(ok, err)
	}
}

func ref(node string) domain.ReplicaRef {
	sum := sha256.Sum256([]byte("flaminio-test-store:" + node))
	h := hex.EncodeToString(sum[:16])
	return domain.ReplicaRef{Node: node, DeviceUUID: h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]}
}

func refs(nodes ...string) []domain.ReplicaRef {
	out := []domain.ReplicaRef{}
	for _, n := range nodes {
		out = append(out, ref(n))
	}
	return domain.SortRefs(out)
}

// node registers a node that is alive, with room.
func (l *lab) node(id string, labels map[string]string) {
	l.t.Helper()
	ctx := context.Background()
	r, err := l.svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: id, Address: id + ":7411", Labels: labels, StoreUuid: ref(id).DeviceUUID}})
	ok(l, r, err)
	l.room(id, 1<<20)
}

// room is the node's heartbeat, with a capacity of so many chunks, or none reported.
func (l *lab) room(node string, chunks uint64) {
	l.t.Helper()
	q := &metav1.NodeHeartbeatRequest{Node: node}
	if chunks > 0 {
		q.Capacity = &metav1.CapacityReport{DataBytes: chunks << 20, Slots: 1 << 20}
	}
	r, err := l.svc.NodeHeartbeat(context.Background(), q)
	ok(l, r, err)
}

func (l *lab) mark(node string, draining bool) {
	l.t.Helper()
	r, err := l.svc.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: node, Draining: draining})
	ok(l, r, err)
}

func (l *lab) kill(node string) { l.t.Helper(); l.put(keys+"alive/"+node, nil) }

func (l *lab) setState(node string, action metav1.NodeStateAction) {
	l.t.Helper()
	a, err := l.svc.ListNodes(context.Background(), &metav1.ListNodesRequest{})
	for _, n := range ok(l, a, err).GetNodes() {
		if n.GetId() == node {
			r, err := l.svc.SetNodeState(context.Background(), &metav1.SetNodeStateRequest{Node: node, Action: action, ExpectedStateRevision: n.GetStateRevision(), Reason: "test"})
			ok(l, r, err)
		}
	}
}

// declare makes a node failed that is still alive.
func (l *lab) declare(node string) {
	l.t.Helper()
	l.setState(node, metav1.NodeStateAction_NODE_STATE_ACTION_FAIL)
}

// fail makes a node dead and failed.
func (l *lab) fail(node string) { l.t.Helper(); l.declare(node); l.kill(node) }

// miss makes a node dead and missing.
func (l *lab) miss(node string) {
	l.t.Helper()
	l.kill(node)
	b, err := domain.EncodeNodeState(domain.NodeStateRecord{Schema: domain.NodeStateSchema, State: domain.NodeMissing, EverHeartbeat: true})
	l.put(keys+"node-state/"+node, ok(l, b, err))
}

// volume is one of node/strict, each chunk on the given nodes and in sync, with minimum 1.
func (l *lab) volume(id string, chunks uint64, on ...string) {
	l.t.Helper()
	l.volumeOf(id, "node", "strict", 1, chunks, on...)
}

func (l *lab) volumeOf(id, level, policy string, min uint32, chunks uint64, on ...string) {
	l.t.Helper()
	ctx := context.Background()
	a, err := l.svc.ListNodes(ctx, &metav1.ListNodesRequest{})
	nodes := ok(l, a, err).GetNodes()
	for _, n := range nodes {
		if !n.GetDraining() && !slices.Contains(on, n.GetId()) {
			l.mark(n.GetId(), true)
			defer l.mark(n.GetId(), false)
		}
	}
	r, err := l.svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{
		Id: id, SizeBytes: chunks << 20, ChunkBytes: 1 << 20, Replicas: uint32(len(on)), MinIsr: min, FailureDomain: level, FailureDomainPolicy: policy,
	})
	ok(l, r, err)
	for i := range int(chunks) {
		l.edit(id, i, func(c *domain.IdentityChunk) { c.InitialPendingRefs = nil })
	}
}

// edit changes a chunk's record, as its target would.
func (l *lab) edit(volume string, chunk int, f func(*domain.IdentityChunk)) {
	l.t.Helper()
	key := fmt.Sprintf("%schunks/%s/%08d", keys, volume, chunk)
	e, found, err := l.store.Get(context.Background(), key)
	if err != nil || !found {
		l.t.Fatal(found, err)
	}
	c, err := domain.DecodeIdentityChunk(e.Value, 5)
	c = ok(l, c, err)
	f(&c)
	b, err := domain.EncodeIdentityChunk(c)
	l.put(key, ok(l, b, err))
}

// header changes a word of the volume's record.
func (l *lab) header(volume, from, to string) {
	l.t.Helper()
	e, found, err := l.store.Get(context.Background(), keys+"volumes/"+volume)
	if err != nil || !found || !bytes.Contains(e.Value, []byte(from)) {
		l.t.Fatal(found, err)
	}
	l.put(keys+"volumes/"+volume, bytes.Replace(e.Value, []byte(from), []byte(to), 1))
}

// place puts a chunk on nodes, all or the given ones in sync.
func (l *lab) place(volume string, chunk int, on, isr []string) {
	l.t.Helper()
	l.edit(volume, chunk, func(c *domain.IdentityChunk) {
		c.ReplicaRefs, c.ISRRefs = refs(on...), refs(isr...)
		c.ISRVer++
	})
}

func (l *lab) release(volume string, chunk int, nodes ...string) {
	l.t.Helper()
	l.edit(volume, chunk, func(c *domain.IdentityChunk) { c.ReleasedRefs = refs(nodes...) })
}

// complete ends the volume's pending moves, as its target would.
func (l *lab) complete(volume string) {
	l.t.Helper()
	for i := range l.get(volume).GetChunks() {
		l.edit(volume, i, func(c *domain.IdentityChunk) {
			if c.MovingFromRef == nil {
				return
			}
			swap := func(in []domain.ReplicaRef) []domain.ReplicaRef {
				in = slices.DeleteFunc(slices.Clone(in), func(r domain.ReplicaRef) bool { return r == *c.MovingFromRef })
				return domain.SortRefs(append(in, *c.MovingToRef))
			}
			c.ReplicaRefs, c.ISRRefs = swap(c.ReplicaRefs), swap(c.ISRRefs)
			clearMove(c)
			c.ISRVer++
		})
	}
}

func clearMove(c *domain.IdentityChunk) {
	c.MovingFromRef, c.MovingToRef, c.MoveOperation, c.MoveKind = nil, nil, "", ""
}

func (l *lab) get(volume string) *metav1.Volume {
	l.t.Helper()
	v, err := relocate.ReadVolume(context.Background(), &port{l, l.owner}, volume)
	return ok(l, v, err)
}

func (l *lab) attach(volume, node string) {
	l.t.Helper()
	r, err := l.svc.Attach(context.Background(), &metav1.AttachRequest{Volume: volume, Node: node})
	ok(l, r, err)
}

// maintain is a maintenance attach that someone else asks for.
func (l *lab) maintain(volume, node string) {
	l.t.Helper()
	r, err := l.svc.AttachMaintenance(context.Background(), &metav1.AttachMaintenanceRequest{Volume: volume, Node: node})
	if !ok(l, r, err).GetApplied() {
		l.t.Fatal("maintenance attach refused")
	}
}

func (l *lab) start(volume, node string) {
	l.t.Helper()
	r, err := l.svc.StartMaintenance(context.Background(), &metav1.StartMaintenanceRequest{Volume: volume, Node: node})
	ok(l, r, err)
}

func (l *lab) end(volume, node string) {
	l.t.Helper()
	r, err := l.svc.EndMaintenance(context.Background(), &metav1.EndMaintenanceRequest{Volume: volume, Node: node, Epoch: l.get(volume).GetEpoch()})
	if !ok(l, r, err).GetApplied() {
		l.t.Fatal("end refused")
	}
}

// moveTo records a move that someone else asks for.
func (l *lab) moveTo(volume string, chunk int, from, to string) {
	l.t.Helper()
	l.edit(volume, chunk, func(c *domain.IdentityChunk) {
		f, d := ref(from), ref(to)
		c.MovingFromRef, c.MovingToRef, c.MoveKind, c.MoveOperation = &f, &d, domain.MoveKindMove, strings.Repeat("ab", 16)
	})
}

// step makes one step, `after` the last one, which must ask for exactly asks.
func (l *lab) step(after time.Duration, asks ...string) rebuild.Report {
	l.t.Helper()
	return l.stepOf(l.r, after, asks...)
}

func (l *lab) stepOf(r *rebuild.Rebuilder, after time.Duration, asks ...string) rebuild.Report {
	l.t.Helper()
	l.now, l.asks = l.now.Add(after), nil
	rep, err := r.Step(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	if !slices.Equal(l.asks, asks) {
		l.t.Fatalf("asked %q, want %q\nreport %+v", l.asks, asks, rep)
	}
	return rep
}

// blocked is a report's blocked chunks: "node reason volume[chunks]: detail".
func blocked(rep rebuild.Report) []string {
	var out []string
	for _, n := range rep.Nodes {
		for _, b := range n.Blocked {
			for _, v := range b.Volumes {
				out = append(out, fmt.Sprintf("%s %s %s%v: %s", n.Node, b.Reason, v.Volume, v.Chunks, v.Detail))
			}
		}
	}
	return out
}

func (l *lab) wantBlocked(rep rebuild.Report, want ...string) {
	l.t.Helper()
	if got := blocked(rep); !slices.Equal(got, want) {
		l.t.Fatalf("blocked %q\nwant    %q", got, want)
	}
}

// status is the report that asks nothing.
func (l *lab) status() rebuild.Report {
	l.t.Helper()
	l.asks = nil
	rep, err := rebuild.Status(context.Background(), &port{l, l.owner})
	if err != nil || len(l.asks) != 0 {
		l.t.Fatalf("status: %v, asked %q", err, l.asks)
	}
	return rep
}

func (l *lab) logged(text string) int { return strings.Count(l.log.String(), text) }

// on answers the requests that match with err.
func on[Q any](match func(Q) bool, err error) func(any) error {
	return func(req any) error {
		if q, ok := req.(Q); ok && match(q) {
			return err
		}
		return nil
	}
}

func zone(z string) map[string]string { return map[string]string{domain.LabelZone: z} }

var _ rebuild.Port = metav1.MetadataServiceClient(nil)
