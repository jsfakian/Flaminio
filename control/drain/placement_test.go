package drain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
)

// How a drain chooses destinations by a volume's failure domain, and what it does with a chunk
// that has none (docs/issues/18, S10-S14).

func zone(z string) map[string]string { return map[string]string{domain.LabelZone: z} }

func zoneRack(z, r string) map[string]string {
	return map[string]string{domain.LabelZone: z, domain.LabelRack: r}
}

// createOn creates a volume whose every chunk is on the given nodes, by draining the others.
func createOn(t *testing.T, c metav1.MetadataServiceClient, store kv.KV, id, level, policy string, chunks uint64, on ...string) {
	t.Helper()
	ctx := context.Background()
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	mark := func(draining bool) {
		for _, n := range nodes.GetNodes() {
			if !slices.Contains(on, n.GetId()) {
				if _, err := c.DrainNode(ctx, &metav1.DrainNodeRequest{Node: n.GetId(), Draining: draining}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	mark(true)
	if _, err := c.CreateVolume(ctx, &metav1.CreateVolumeRequest{
		Id: id, SizeBytes: chunks << 20, ChunkBytes: 1 << 20, Replicas: uint32(len(on)), MinIsr: 1,
		FailureDomain: level, FailureDomainPolicy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	mark(false)
	earnInitialChunks(t, store, id)
}

// moves is each chunk's pending destination, "" for none.
func moves(t *testing.T, c metav1.MetadataServiceClient, id string) []string {
	t.Helper()
	g, err := c.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ch := range g.GetVolume().GetChunks() {
		out = append(out, ch.GetMovingToRef().GetNode())
	}
	return out
}

func step(t *testing.T, c metav1.MetadataServiceClient, node string) Progress {
	t.Helper()
	p, err := Step(context.Background(), c, node)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// runBlocked runs the drain, which must end with a BlockedError at once, the node still marked.
func runBlocked(t *testing.T, c metav1.MetadataServiceClient, node string) *BlockedError {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var blocked *BlockedError
	if err := Run(ctx, c, node, time.Millisecond, func(Progress) {}); !errors.As(err, &blocked) {
		t.Fatalf("run: %v", err)
	}
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes.GetNodes() {
		if n.GetId() == node && !n.GetDraining() {
			t.Fatalf("%s is no longer draining", node)
		}
	}
	return blocked
}

// onMove is a server interceptor for MoveReplica requests: a nil error passes one on.
func onMove(f func(*metav1.MoveReplicaRequest) error) grpc.ServerOption {
	var mu sync.Mutex
	return grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		if r, ok := req.(*metav1.MoveReplicaRequest); ok {
			mu.Lock()
			err := f(r)
			mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
		return h(ctx, req)
	})
}

// S10: under strict, the least loaded node of those allowed, not the least loaded: neither one in a
// staying replica's zone nor one without a label.
func TestDrainStrictChoosesAnAllowedNode(t *testing.T) {
	c, _, store := client(t)
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	addNode(t, c, "far", zone("z3"))
	addNode(t, c, "far2", zone("z4"))
	createOn(t, c, store, "busy", "node", "strict", 2, "far")
	createOn(t, c, store, "busier", "node", "strict", 5, "far2")
	addNode(t, c, "same", zone("z1"))
	addNode(t, c, "bare", nil)
	addNode(t, c, "empty", zone(""))
	createOn(t, c, store, "v", "zone", "strict", 2, "a", "b")
	createOn(t, c, store, "any", "node", "strict", 1, "a", "b")
	// Listed in id order, any goes first, to an unloaded node; v then only to far.
	if p := step(t, c, "b"); p.Moving != 3 || p.Blocked != 0 {
		t.Fatalf("step: %s", p)
	}
	if got := moves(t, c, "v"); !slices.Equal(got, []string{"far", "far"}) {
		t.Fatalf("v moves to %v", got)
	}
	if got := moves(t, c, "any"); !slices.Equal(got, []string{"bare"}) {
		t.Fatalf("any moves to %v", got)
	}
}

// S10: bestEffort falls back from zone to rack to node, for each chunk, only as far as it must.
func TestDrainBestEffortFallsBackPerChunk(t *testing.T) {
	for _, x := range []struct {
		name  string
		nodes map[string]map[string]string
		want  string
	}{
		{"zone", map[string]map[string]string{"n1": zoneRack("z1", "r1"), "n2": zoneRack("z1", "r9"), "n3": zoneRack("z9", "r1")}, "n3"},
		{"rack", map[string]map[string]string{"n1": zoneRack("z1", "r1"), "n2": zoneRack("z1", "r9")}, "n2"},
		{"node", map[string]map[string]string{"n1": zoneRack("z1", "r1")}, "n1"},
	} {
		t.Run(x.name, func(t *testing.T) {
			c, _, store := client(t)
			addNode(t, c, "a", zoneRack("z1", "r1"))
			addNode(t, c, "b", zoneRack("z2", "r2"))
			createOn(t, c, store, "v", "zone", "bestEffort", 1, "a", "b")
			for id, labels := range x.nodes {
				addNode(t, c, id, labels)
			}
			if p := step(t, c, "b"); p.Moving != 1 {
				t.Fatalf("step: %s", p)
			}
			if got := moves(t, c, "v"); !slices.Equal(got, []string{x.want}) {
				t.Fatalf("moves to %v", got)
			}
		})
	}

	t.Run("two chunks of one volume", func(t *testing.T) {
		c, _, store := client(t)
		// b is drained. Chunk 0 is beside a, in x's zone but not its rack: rack. Chunk 1 is beside d,
		// in a zone of its own: zone.
		addNode(t, c, "a", zoneRack("z1", "r1"))
		addNode(t, c, "b", zoneRack("z2", "r2"))
		addNode(t, c, "d", zoneRack("z3", "r3"))
		createOn(t, c, store, "v", "zone", "bestEffort", 2, "a", "b")
		moveReplica(t, c, "v", 1, "a", "d")
		completeMoves(t, c, "v")
		// Only x may take either: a and d leave the choice.
		addNode(t, c, "x", zoneRack("z1", "r4"))
		for _, n := range []string{"a", "d"} {
			if _, err := c.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: n, Draining: true}); err != nil {
				t.Fatal(err)
			}
		}
		addNode(t, c, "y", zoneRack("z1", "r1")) // node level for chunk 0, zone level for chunk 1
		if p := step(t, c, "b"); p.Moving != 2 {
			t.Fatalf("step: %s", p)
		}
		if got := moves(t, c, "v"); !slices.Equal(got, []string{"x", "y"}) {
			t.Fatalf("moves to %v", got)
		}
	})
}

func moveReplica(t *testing.T, c metav1.MetadataServiceClient, id string, chunk uint32, from, to string) {
	t.Helper()
	ctx := context.Background()
	g, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.MoveReplica(ctx, &metav1.MoveReplicaRequest{
		Volume: id, Chunk: chunk, FirstEpoch: g.GetVolume().GetFirstEpoch(), ExpectedVer: g.GetVolume().GetChunks()[chunk].GetIsrVer(),
		FromRef: refsOf([]string{from})[0], ToRef: refsOf([]string{to})[0], ExpectedStoreGeneration: 1, Operation: []byte("0123456789abcdef"),
	})
	if err != nil || !r.GetApplied() {
		t.Fatalf("move %s %d from %s to %s: %v %v", id, chunk, from, to, r, err)
	}
}

// S11-S13: a blocked volume does not stop the others, which keep the drain going until only
// blocked replicas are left; it then fails, and says why.
func TestDrainMovesTheRestAndFails(t *testing.T) {
	c, _, store := client(t)
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	createOn(t, c, store, "v1", "zone", "strict", 4, "a", "b")
	createOn(t, c, store, "v2", "node", "strict", 2, "a", "b")
	addNode(t, c, "c", zone("z1"))

	p := step(t, c, "b")
	why := `destination "c" shares zone "z1" with replica "a"`
	if p.Remaining != 6 || p.Moving != 2 || p.Blocked != 4 || p.Refused != 0 ||
		!slices.Equal(p.BlockedVolumes, []BlockedVolume{{ID: "v1", Level: "zone", Policy: "strict", Why: why, Chunks: 4}}) {
		t.Fatalf("step: %+v", p)
	}
	if want := "6 chunk replicas left, 2 moving; 4 blocked (no destination): v1 (zone/strict, 4 chunks: " + why + "); v1: waiting: no destination (zone/strict); v2: waiting: node b is not draining"; p.String() != want {
		t.Fatalf("progress %q\nwant %q", p, want)
	}

	// v2's moves are pending, without a target: the drain goes on, then ends once they are done.
	steps := 0
	err := Run(context.Background(), c, "b", time.Millisecond, func(p Progress) {
		if steps++; steps == 3 {
			completeMoves(t, c, "v2")
		}
	})
	want := "drain of b cannot finish: 4 chunk replicas have no destination: v1 (zone/strict, 4 chunks: " + why + "); b stays draining (undrain clears it)"
	if err == nil || err.Error() != want || steps != 4 {
		t.Fatalf("run ended after %d steps: %v\nwant %s", steps, err, want)
	}
	runBlocked(t, c, "b")

	// Relabelled, c takes v1's replicas: a blocked chunk is tried again.
	if _, err := c.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "c", Labels: zone("z3")}}); err != nil {
		t.Fatal(err)
	}
	if p := step(t, c, "b"); p.Moving != 4 || p.Blocked != 0 {
		t.Fatalf("after a relabel: %s", p)
	}
}

// S11, S12: a volume whose words the drain does not know is blocked, and shown with them quoted.
func TestDrainBlocksUnknownWords(t *testing.T) {
	c, _, store := client(t, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		out, err := h(ctx, req)
		if g, ok := out.(*metav1.GetVolumeResponse); ok && err == nil && g.GetVolume().GetId() == "v1" {
			g.Volume.FailureDomain, g.Volume.FailureDomainPolicy = "x", "y"
		}
		return out, err
	}))
	for _, n := range []string{"a", "b"} {
		addNode(t, c, n, nil)
	}
	createOn(t, c, store, "v1", "", "", 2, "a", "b")
	createOn(t, c, store, "v2", "", "", 1, "a", "b")
	addNode(t, c, "c", nil)
	// Before the bound of releases: a deletion would not unblock it.
	release(t, store, "v1", 0, storeOf("d"), storeOf("e"))
	p := step(t, c, "b")
	const shown = `v1 ("x"/"y", 2 chunks: failure domain or policy not known to the drain)`
	if p.Moving != 1 || p.Blocked != 2 || len(p.Held) != 0 || !strings.Contains(p.String(), shown) {
		t.Fatalf("step: %s", p)
	}
	completeMoves(t, c, "v2")
	if err := runBlocked(t, c, "b"); !strings.Contains(err.Error(), shown) {
		t.Fatalf("run: %v", err)
	}
}

// S10, S12: beside a staying replica whose node lost its label, or is not listed, the drain asks
// for no move.
func TestDrainBesideAnUnknownReplica(t *testing.T) {
	for _, how := range []string{"label", "record"} {
		t.Run(how, func(t *testing.T) {
			requests := 0
			c, _, store := client(t, onMove(func(*metav1.MoveReplicaRequest) error { requests++; return nil }))
			addNode(t, c, "a", zone("z1"))
			addNode(t, c, "b", zone("z2"))
			createOn(t, c, store, "v", "zone", "strict", 2, "a", "b")
			addNode(t, c, "c", zone("z3"))
			ctx := context.Background()
			if how == "label" {
				if _, err := c.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Labels: zone("")}}); err != nil {
					t.Fatal(err)
				}
			} else if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: domain.NodeRecordKey("a"), Delete: true}}); err != nil || !ok {
				t.Fatal(err)
			}
			p := step(t, c, "b")
			if p.Blocked != 2 || p.Refused != 0 || p.BlockedVolumes[0].Why != `replica "a" has no zone label` {
				t.Fatalf("step: %+v", p)
			}
			if err := runBlocked(t, c, "b"); err.Volumes[0].Why != `replica "a" has no zone label` {
				t.Fatalf("run: %v", err)
			}
			if requests != 0 {
				t.Fatalf("%d moves requested", requests)
			}
		})
	}
}

// S14: a collision the service finds concerns that chunk alone: the destination stays, and the
// drain goes on.
func TestDrainGoesOnAfterACollision(t *testing.T) {
	refuse := true
	c, _, store := client(t, onMove(func(r *metav1.MoveReplicaRequest) error {
		if refuse && r.GetChunk() == 0 {
			return status.Error(codes.FailedPrecondition, domain.ErrCollision.Error()+": faked")
		}
		return nil
	}))
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	createOn(t, c, store, "v", "zone", "strict", 3, "a", "b")
	addNode(t, c, "c", zone("z3"))
	p := step(t, c, "b")
	if p.Moving != 2 || p.Blocked != 1 || p.Refused != 1 || p.BlockedVolumes[0].Why != "failure domain collision: faked" ||
		!strings.Contains(p.String(), "; 1 refused by the service, tried again") {
		t.Fatalf("step: %s", p)
	}
	if got := moves(t, c, "v"); !slices.Equal(got, []string{"", "c", "c"}) {
		t.Fatalf("moves %v", got)
	}
	completeMoves(t, c, "v")
	// Only the refused chunk is left: the drain does not end on it, and moves it at the next step.
	steps := 0
	err := Run(context.Background(), c, "b", time.Millisecond, func(p Progress) {
		switch steps++; steps {
		case 1:
			if p.Remaining != 1 || p.Refused != 1 {
				t.Errorf("first step: %s", p)
			}
			refuse = false
		case 2:
			completeMoves(t, c, "v")
		}
	})
	if err != nil || steps < 3 {
		t.Fatalf("run after %d steps: %v", steps, err)
	}
}

// S14, against the real service: the destination joins the staying replica's zone just before the
// request. It fails if the drain and the service disagree on how a collision is told.
func TestDrainRefusedByTheService(t *testing.T) {
	var svc *service.Service
	done := false
	c, s, store := client(t, onMove(func(*metav1.MoveReplicaRequest) error {
		if done {
			return nil
		}
		done = true
		_, err := svc.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "c", Labels: zone("z1")}})
		return err
	}))
	svc = s
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	addNode(t, c, "d", zone("z4"))
	createOn(t, c, store, "v1", "zone", "strict", 2, "a", "b")
	createOn(t, c, store, "v2", "zone", "strict", 2, "d", "b")
	addNode(t, c, "c", zone("z3"))
	p := step(t, c, "b")
	want := `failure domain collision: volume "v1" chunk 0: destination "c" shares zone "z1" with replica "a"`
	if p.Moving != 2 || p.Blocked != 2 || p.Refused != 2 || len(p.BlockedVolumes) != 1 || p.BlockedVolumes[0].Why != want {
		t.Fatalf("step: %+v", p)
	}
	if got := moves(t, c, "v2"); !slices.Equal(got, []string{"c", "c"}) {
		t.Fatalf("v2 moves to %v", got)
	}
}

// S12: S5's reason for another candidate comes before the chunk's own refusal.
func TestDrainNamesTheRuleBeforeTheRefusal(t *testing.T) {
	c, _, store := client(t, onMove(func(*metav1.MoveReplicaRequest) error {
		return status.Error(codes.FailedPrecondition, domain.ErrCollision.Error()+": faked")
	}))
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	createOn(t, c, store, "v", "zone", "strict", 1, "a", "b")
	addNode(t, c, "c", zone("z3"))
	addNode(t, c, "d", zone("z1"))
	p := step(t, c, "b")
	if p.Refused != 1 || p.BlockedVolumes[0].Why != `destination "d" shares zone "z1" with replica "a"` {
		t.Fatalf("step: %s", p)
	}
}

// S14, S12: a refusal for a cause of the destination's own takes it out of the step, for every
// chunk; with no node left a chunk is blocked, not refused, and the step does not fail.
func TestDrainTakesARefusedDestinationOut(t *testing.T) {
	// A failed precondition needs the word; no room is always the destination's.
	for code, text := range map[codes.Code]string{
		codes.FailedPrecondition: "destination %s has no current capacity report",
		codes.ResourceExhausted:  "node %s has no room",
	} {
		t.Run(code.String(), func(t *testing.T) {
			why := func(node string) string { return fmt.Sprintf(text, node) }
			asked := map[string]int{}
			refused := []string{"c"}
			c, _, store := client(t, onMove(func(r *metav1.MoveReplicaRequest) error {
				to := r.GetToRef().GetNode()
				asked[to]++
				if slices.Contains(refused, to) {
					return status.Error(code, why(to))
				}
				return nil
			}))
			addNode(t, c, "a", nil)
			addNode(t, c, "b", nil)
			createOn(t, c, store, "v1", "node", "strict", 2, "a", "b")
			createOn(t, c, store, "v2", "node", "strict", 1, "a", "b")
			addNode(t, c, "c", nil)
			addNode(t, c, "d", nil)
			refused = []string{"c", "d"}
			p := step(t, c, "b")
			// The first chunk was refused itself; the later ones name their own candidates.
			later := "every candidate refused earlier in this step: c: " + why("c") + "; d: " + why("d")
			if p.Remaining != 3 || p.Blocked != 3 || p.Refused != 0 || len(p.BlockedVolumes) != 2 ||
				p.BlockedVolumes[0].Why != why("d") || p.BlockedVolumes[1].Why != later {
				t.Fatalf("step: %+v", p)
			}
			if asked["c"] != 1 || asked["d"] != 1 {
				t.Fatalf("asked %v", asked)
			}
			err := runBlocked(t, c, "b")
			for _, why := range []string{"2 chunks: " + why("d") + ")", "1 chunks: " + later + ")"} {
				if !strings.Contains(err.Error(), why) || !strings.Contains(p.String(), why) {
					t.Fatalf("%q is not in %q and %q", why, err, p)
				}
			}
			refused = []string{"c"}
			asked = map[string]int{}
			if p := step(t, c, "b"); p.Moving != 3 || asked["c"] != 1 || asked["d"] != 3 {
				t.Fatalf("with d: %s, asked %v", p, asked)
			}
		})
	}
}

// A volume the service refuses to move for a fault of its own is blocked alone, with that reason:
// its chunk's candidates stay, and the volumes listed after it move.
func TestDrainPassesADamagedVolume(t *testing.T) {
	c, _, store := client(t)
	addNode(t, c, "a", nil)
	addNode(t, c, "b", nil)
	createOn(t, c, store, "v1", "node", "strict", 1, "a", "b")
	createOn(t, c, store, "v2", "node", "strict", 2, "a", "b")
	addNode(t, c, "c", nil)
	if ok, err := store.Txn(context.Background(), nil, []kv.Op{{Key: "/flaminio/v1/replica-gate/v1", Delete: true}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p := step(t, c, "b")
	if p.Moving != 2 || p.Blocked != 1 || p.Refused != 0 || len(p.BlockedVolumes) != 1 ||
		p.BlockedVolumes[0].ID != "v1" || p.BlockedVolumes[0].Why != "replica gate missing" {
		t.Fatalf("step: %+v", p)
	}
}

// release records copies of a chunk that nodes have yet to delete.
func release(t *testing.T, store kv.KV, id string, chunk int, refs ...domain.ReplicaRef) {
	t.Helper()
	ctx := context.Background()
	key := fmt.Sprintf("/flaminio/v1/chunks/%s/%08d", id, chunk)
	e, ok, err := store.Get(ctx, key)
	if err != nil || !ok {
		t.Fatalf("chunk: %v %v", ok, err)
	}
	ch, err := domain.DecodeIdentityChunk(e.Value, 5)
	if err != nil {
		t.Fatal(err)
	}
	ch.ReleasedRefs = domain.SortRefs(refs)
	b, err := domain.EncodeIdentityChunk(ch)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: key, Value: b}}); err != nil || !ok {
		t.Fatal(err)
	}
}

func storeOf(node string) domain.ReplicaRef {
	return domain.ReplicaRef{Node: node, DeviceUUID: testStoreUUID(node)}
}

// With released copies (docs/issues/13): a store that has yet to delete its copy of the chunk is
// skipped; a chunk that only such stores may take waits; one that S5 keeps off them is blocked.
func TestDrainAndReleasedCopies(t *testing.T) {
	requests := 0
	c, _, store := client(t, onMove(func(*metav1.MoveReplicaRequest) error { requests++; return nil }))
	addNode(t, c, "a", zone("z1"))
	addNode(t, c, "b", zone("z2"))
	addNode(t, c, "busy", zone("z4"))
	createOn(t, c, store, "load", "node", "strict", 3, "busy")
	createOn(t, c, store, "v", "zone", "strict", 1, "a", "b")
	addNode(t, c, "c", zone("z3"))
	mark := func(node string, draining bool) {
		t.Helper()
		if _, err := c.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: node, Draining: draining}); err != nil {
			t.Fatal(err)
		}
	}
	waits := func(want string) {
		t.Helper()
		requests = 0
		p := step(t, c, "b")
		if requests != 0 || p.Remaining != 1 || p.Blocked != 0 || !slices.Equal(p.Held, []string{want}) || !strings.Contains(p.String(), want) {
			t.Fatalf("%d requests, step: %+v\nwant %s", requests, p, want)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		steps := 0
		if err := Run(ctx, c, "b", time.Millisecond, func(Progress) {
			if steps++; steps == 3 {
				cancel()
			}
		}); steps != 3 || status.Code(err) != codes.Canceled && !errors.Is(err, context.Canceled) {
			t.Fatalf("run ended after %d steps: %v", steps, err)
		}
		mark("b", false)
	}

	release(t, store, "v", 0, storeOf("c"))
	mark("busy", true)
	waits("volume v: chunk 0: only nodes releasing it are left (c)")

	// At the bound, no move is possible, wherever the copies are.
	release(t, store, "v", 0, storeOf("c"), storeOf("gone"))
	mark("busy", false)
	waits("volume v: holding 2 releases of chunk 0 (nodes c, gone)")

	// c in a's zone: it could not take the chunk once its copy is gone either.
	release(t, store, "v", 0, storeOf("c"))
	mark("busy", true)
	if _, err := c.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "c", Labels: zone("z1")}}); err != nil {
		t.Fatal(err)
	}
	if err := runBlocked(t, c, "b"); err.Volumes[0].Why != `destination "c" shares zone "z1" with replica "a"` {
		t.Fatalf("run: %v", err)
	}
	mark("b", false)

	// c is the least loaded, but releases the chunk: busy takes it.
	if _, err := c.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "c", Labels: zone("z3")}}); err != nil {
		t.Fatal(err)
	}
	mark("busy", false)
	if p := step(t, c, "b"); p.Moving != 1 {
		t.Fatalf("step: %s", p)
	}
	if got := moves(t, c, "v"); !slices.Equal(got, []string{"busy"}) {
		t.Fatalf("moves to %v", got)
	}
}

// A chunk left with releasing nodes once another was refused waits, is asked again at each step, and
// its message names the releasing nodes only.
func TestDrainRefusedThenReleasing(t *testing.T) {
	requests := 0
	c, _, store := client(t, onMove(func(*metav1.MoveReplicaRequest) error {
		requests++
		return status.Error(codes.ResourceExhausted, "node c has no room")
	}))
	addNode(t, c, "a", nil)
	addNode(t, c, "b", nil)
	createOn(t, c, store, "v", "node", "strict", 1, "a", "b")
	addNode(t, c, "c", nil)
	addNode(t, c, "d", nil)
	release(t, store, "v", 0, storeOf("d"))
	for i := range 2 {
		p := step(t, c, "b")
		if want := "volume v: chunk 0: only nodes releasing it are left (d)"; requests != i+1 || p.Blocked != 0 || p.Refused != 0 || !slices.Equal(p.Held, []string{want}) {
			t.Fatalf("%d requests, step: %+v", requests, p)
		}
	}
}

// A copy on an earlier store of a node does not keep the chunk off its present store.
func TestDrainToANodeReleasingFromAnotherStore(t *testing.T) {
	c, _, store := client(t)
	addNode(t, c, "a", nil)
	addNode(t, c, "b", nil)
	createOn(t, c, store, "v", "node", "strict", 1, "a", "b")
	addNode(t, c, "c", nil)
	release(t, store, "v", 0, domain.ReplicaRef{Node: "c", DeviceUUID: testStoreUUID("c-before")})
	if p := step(t, c, "b"); p.Moving != 1 {
		t.Fatalf("step: %s", p)
	}
}

// A move that the service refused, for a release made since the step read the chunk, shows why.
func TestRefusedMoveReasonShown(t *testing.T) {
	var store kv.KV
	c, _, st := client(t, onMove(func(*metav1.MoveReplicaRequest) error { release(t, store, "v", 0, storeOf("c")); return nil }))
	store = st
	addNode(t, c, "a", nil)
	addNode(t, c, "b", nil)
	createOn(t, c, store, "v", "node", "strict", 1, "a", "b")
	addNode(t, c, "c", nil)
	p := step(t, c, "b")
	want := "volume v: move of chunk 0 to c refused: node c releases chunk 0"
	if p.Moving != 0 || p.Remaining != 1 || p.Blocked != 0 || !slices.Equal(p.Held, []string{want}) || !strings.Contains(p.String(), want) {
		t.Fatalf("step: %+v", p)
	}
}

// S16: the chunk records that hold a release of the drained node are counted, whichever of its
// stores it is of, once a record, and the drain ends with them.
func TestProgressCountsReleases(t *testing.T) {
	c, _, store := client(t)
	addNode(t, c, "a", nil)
	createOn(t, c, store, "v", "node", "strict", 4, "a")
	addNode(t, c, "b", nil)
	addNode(t, c, "c", nil)
	before := domain.ReplicaRef{Node: "b", DeviceUUID: testStoreUUID("b-before")}
	release(t, store, "v", 0, storeOf("b"), before)
	release(t, store, "v", 1, before)
	release(t, store, "v", 2, storeOf("c"))
	var last Progress
	if err := Run(context.Background(), c, "b", time.Millisecond, func(p Progress) { last = p }); err != nil {
		t.Fatal(err)
	}
	if last.Released != 2 || last.Remaining != 0 || !strings.Contains(last.String(), "; 2 releases on the node not yet deleted") {
		t.Fatalf("progress: %+v, %s", last, last)
	}
}
