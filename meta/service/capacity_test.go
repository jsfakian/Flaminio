package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// ledger is a node's stored ledger, or the text of its state.
func ledger(t *testing.T, s *Service, node string) string {
	t.Helper()
	e, ok, err := s.kv.Get(context.Background(), capacityKey(node))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return "none"
	}
	l, err := domain.DecodeLedger(e.Value)
	switch {
	case err != nil:
		return "unreadable"
	case l.Init && l.Prev == nil:
		return "marked"
	case l.Init:
		return fmt.Sprintf("marked, kept %d/%d", l.Prev.Bytes/mib, l.Prev.Slots)
	}
	return fmt.Sprintf("%d/%d", l.Bytes/mib, l.Slots)
}

func ledgers(t *testing.T, s *Service, nodes ...string) string {
	t.Helper()
	var out []string
	for _, n := range nodes {
		out = append(out, n+" "+ledger(t, s, n))
	}
	return strings.Join(out, ", ")
}

func wantLedgers(t *testing.T, s *Service, when, want string) {
	t.Helper()
	var nodes []string
	for _, x := range strings.Split(want, ", ") {
		if n, _, ok := strings.Cut(x, " "); ok && n != "kept" {
			nodes = append(nodes, n)
		}
	}
	if got := ledgers(t, s, nodes...); got != want {
		t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

// audit fails unless every ledger is exactly what the records say.
func audit(t *testing.T, s *Service, when string) {
	t.Helper()
	ctx := context.Background()
	rec, err := s.recordedCharges(ctx)
	if err != nil {
		t.Fatal(when, err)
	}
	entries, err := s.kv.List(ctx, capacityPrefix)
	if err != nil {
		t.Fatal(when, err)
	}
	for _, e := range entries {
		node := strings.TrimPrefix(e.Key, capacityPrefix)
		l, err := domain.DecodeLedger(e.Value)
		if err != nil || l.Init || l.Charge != rec.charges[node] {
			t.Errorf("%s: node %s has %s (%v), the records say %+v", when, node, e.Value, err, rec.charges[node])
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// report renews a node with a capacity, in chunks of 1 MiB.
func report(t *testing.T, s *Service, node string, c *metav1.CapacityReport) {
	t.Helper()
	if _, err := s.NodeHeartbeat(context.Background(), &metav1.NodeHeartbeatRequest{Node: node, Capacity: c}); err != nil {
		t.Fatal(err)
	}
}

// sized is a store whose budget is n chunks of 1 MiB at the soft watermark.
func sized(n uint64) *metav1.CapacityReport {
	return &metav1.CapacityReport{DataBytes: n * mib * 10 / 8, Slots: 1 << 20}
}

func dump(t *testing.T, store kv.KV) map[string]string {
	t.Helper()
	entries, err := store.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		out[e.Key] = string(e.Value)
	}
	return out
}

func nodeCapacity(t *testing.T, s *Service, node string) *metav1.NodeCapacity {
	t.Helper()
	r, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range r.Nodes {
		if n.Id == node {
			return n.Capacity
		}
	}
	t.Fatal("no node", node)
	return nil
}

// S1, S7.
func TestHeartbeatReport(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addNodes(t, s, "a")
		good := &metav1.CapacityReport{DataBytes: 100, UsedBytes: 60, QuarantinedBytes: 40, Slots: 7, SlotsUsed: 7}
		report(t, s, "a", good)
		c := nodeCapacity(t, s, "a")
		if !proto.Equal(c.GetReport(), good) || !c.GetLedger() || c.GetCommittedBytes() != 0 {
			t.Fatalf("%v", c)
		}
		logged := captureLog(t)
		for name, change := range map[string]func(*metav1.CapacityReport){
			"no capacity":          func(r *metav1.CapacityReport) { r.DataBytes, r.UsedBytes, r.QuarantinedBytes = 0, 0, 0 },
			"no slots":             func(r *metav1.CapacityReport) { r.Slots, r.SlotsUsed = 0, 0 },
			"more than the store":  func(r *metav1.CapacityReport) { r.UsedBytes = 61 },
			"a sum that overflows": func(r *metav1.CapacityReport) { r.QuarantinedBytes = math.MaxUint64 - 10 },
			"more slots used":      func(r *metav1.CapacityReport) { r.SlotsUsed = 8 },
		} {
			bad := proto.Clone(good).(*metav1.CapacityReport)
			change(bad)
			before := len(logged())
			report(t, s, "a", bad)
			report(t, s, "a", bad)
			if n := len(logged()) - before; n != 1 {
				t.Errorf("%s: %d warnings", name, n)
			}
			if c := nodeCapacity(t, s, "a"); c.GetReport() != nil {
				t.Errorf("%s: kept %v", name, c)
			}
			if r, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{}); err != nil || !r.Nodes[0].Alive {
				t.Errorf("%s: not alive, %v", name, err)
			}
			report(t, s, "a", good)
		}
		// A heartbeat without one leaves none.
		report(t, s, "a", nil)
		if c := nodeCapacity(t, s, "a"); c.GetReport() != nil {
			t.Fatalf("%v", c)
		}
	})
}

// The report is of one store, and goes with it, and with the node's liveness.
func TestReportGoesWithItsStore(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newTestService(t, kv.NewMem(func() time.Time { return now }), Options{TTL: 10 * time.Second})
	addNodes(t, s, "a")
	if nodeCapacity(t, s, "a").GetReport() == nil {
		t.Fatal("no report")
	}
	alive, _, err := s.kv.Get(context.Background(), aliveKey("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterNode(identityIO("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:7410", StoreUuid: altUUID("a")}}); err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: aliveKey("a"), Value: alive.Value})
	if c := nodeCapacity(t, s, "a"); c.GetReport() != nil {
		t.Fatalf("the earlier store's report stands: %v", c)
	}
	heartbeatStore(t, s, "a")
	if nodeCapacity(t, s, "a").GetReport() == nil {
		t.Fatal("no report of the new store")
	}
	now = now.Add(time.Minute)
	if c := nodeCapacity(t, s, "a"); c.GetReport() != nil {
		t.Fatalf("the report outlives the node: %v", c)
	}
}

// S2.
func TestRegisterNodeCreatesLedger(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		ctx := context.Background()
		addNodes(t, s, "a")
		wantLedgers(t, s, "a new node", "a 0/0")
		if err := registerStore(ctx, s, "a", "elsewhere:1", map[string]string{"x": "y"}); err != nil {
			t.Fatal(err)
		}
		e, _, _ := s.kv.Get(ctx, capacityKey("a"))
		if err := registerStore(ctx, s, "a", "elsewhere:2", nil); err != nil {
			t.Fatal(err)
		}
		if again, _, _ := s.kv.Get(ctx, capacityKey("a")); again.Rev != e.Rev {
			t.Fatal("a registration wrote the ledger again")
		}
		// One registered before there were ledgers: only InitCapacity knows what it holds.
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("a"), Delete: true})
		if err := registerStore(ctx, s, "a", "elsewhere:3", nil); err != nil {
			t.Fatal(err)
		}
		wantLedgers(t, s, "an older node", "a none")
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				if err := registerStore(ctx, s, "b", fmt.Sprintf("b:%d", i+1), nil); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		wantLedgers(t, s, "registered at the same time", "b 0/0")
	})
}

// S3, S4: the ledgers through a volume's life. Every step leaves them as the records say.
func TestLedgersFollowTheCopies(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		wantLedgers(t, s, "created", "a 1/1, b 1/1, c 0/0")
		audit(t, s, "created")
		if _, ok, _ := store.Get(ctx, domain.CapacityClaimKey("v")); ok {
			t.Fatal("a published volume has a claim")
		}
		if r, err := moveChunk(ctx, s, "v", 0, "b", "c"); err != nil || !r.Applied {
			t.Fatal(r, err)
		}
		wantLedgers(t, s, "a move requested", "a 1/1, b 1/1, c 1/1")
		audit(t, s, "a move requested")
		finishMove(t, s, "v", 0)
		wantLedgers(t, s, "the source still has its copy", "a 1/1, b 1/1, c 1/1")
		audit(t, s, "a move completed")
		if r, err := moveChunk(ctx, s, "v", 0, "c", "b"); err != nil || r.Applied {
			t.Fatal("a move to a node that releases the chunk", r, err)
		}
		wantLedgers(t, s, "a move refused", "b 1/1")
		released := releaseList(t, s, "b", "").Volumes[0]
		if err := confirmRelease(s, "b", released); err != nil {
			t.Fatal(err)
		}
		wantLedgers(t, s, "its copy deleted", "a 1/1, b 0/0, c 1/1")
		if err := confirmRelease(s, "b", released); code(err) != codes.Aborted {
			t.Fatal("a replay:", err)
		}
		wantLedgers(t, s, "a replay", "b 0/0")
		carryOut(t, s, "v", "c", "d")
		audit(t, s, "a second move")
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		wantLedgers(t, s, "deleted, not yet confirmed", "a 1/1, b 0/0, c 1/1, d 1/1")
		audit(t, s, "deleted")
		confirmListed(t, s, "a", "v")
		confirmListed(t, s, "c", "v")
		wantLedgers(t, s, "two of three confirmed", "a 0/0, c 0/0, d 1/1")
		audit(t, s, "two of three confirmed")
		confirmListed(t, s, "d", "v")
		wantLedgers(t, s, "gone", "a 0/0, b 0/0, c 0/0, d 0/0")
		audit(t, s, "gone")
	})
}

// A new store's copy is charged beside the lost one's, which only the volume's deletion, or
// forgetting the node, gives back.
func TestReplacementCharges(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		loseStore(t, s)
		r := requestReplacement(t, s)
		full := sized(1)
		full.DataBytes = mib * 2
		report(t, s, "b", full)
		if _, err := s.ReplaceReplicaStore(ctx, r); code(err) != codes.ResourceExhausted {
			t.Fatal("without room:", err)
		}
		wantLedgers(t, s, "refused", "b 1/1")
		report(t, s, "b", nil)
		if _, err := s.ReplaceReplicaStore(ctx, r); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "destination b has no current capacity report") {
			t.Fatal("without a report:", err)
		}
		report(t, s, "b", testCapacity())
		for range 2 { // the second is the same request again
			if got, err := s.ReplaceReplicaStore(ctx, r); err != nil || !got.Applied {
				t.Fatal(got, err)
			}
			wantLedgers(t, s, "replaced", "a 1/1, b 2/2")
			audit(t, s, "replaced")
		}
	})
}

// S5: refusals say why, and write nothing.
func TestCapacityRefusals(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		ctx := context.Background()
		addNodes(t, s, "a", "b", "c", "d")
		for _, n := range []string{"a", "b"} {
			report(t, s, n, sized(3))
		}
		report(t, s, "c", nil)
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("d"), Value: []byte("not json")})
		if _, err := create(s, "v", 2, 2, 1); err != nil {
			t.Fatal(err)
		}
		before := dump(t, s.kv)
		_, err := create(s, "w", 2, 2, 1)
		for _, part := range []string{
			"not enough capacity", "capacity: a: committed 2097152 B/2 slots, use 0 B/0 slots, budget 3145728 B/838860 slots at 800000 ppm, 1048576 B and 1 slot per copy",
			"; capacity: b: ", "; no capacity report: c; no readable capacity ledger (flaminio-meta capacity-init): d",
		} {
			if code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), part) {
				t.Fatalf("%q is not in: %v", part, err)
			}
		}
		if _, err := create(s, "w", 1, 3, 1); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "; no capacity report: c;") {
			t.Fatal("too few nodes:", err)
		}
		if after := dump(t, s.kv); !reflect.DeepEqual(before, after) {
			t.Fatal("a refused create wrote something")
		}
		// A preferred node without room for every chunk is ignored.
		if _, err := create(s, "last", 1, 2, 1); err != nil {
			t.Fatal("the last copy that fits:", err)
		}
		// Moves may use the space up to the hard watermark, and need a report and a ledger.
		if r, err := moveChunk(ctx, s, "v", 0, "a", "c"); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "destination c has no current capacity report") {
			t.Fatal(r, err)
		}
		if r, err := moveChunk(ctx, s, "v", 0, "a", "d"); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "destination d has no readable capacity ledger: run flaminio-meta capacity-init") {
			t.Fatal(r, err)
		}
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("d"), Delete: true})
		if r, err := moveChunk(ctx, s, "v", 0, "a", "d"); code(err) != codes.FailedPrecondition {
			t.Fatal(r, err)
		}
		wantLedgers(t, s, "refused moves", "a 3/3, b 3/3, c 0/0, d none")
		// 20 chunks: 16 to soft, 19 to hard.
		report(t, s, "c", &metav1.CapacityReport{DataBytes: 20 * mib, Slots: 100})
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("c"), Value: []byte(`{"schema":1,"bytes":18874368,"slots":18}`)})
		if r, err := moveChunk(ctx, s, "v", 0, "a", "c"); err != nil || !r.Applied {
			t.Fatal("between the watermarks:", r, err)
		}
		if r, err := moveChunk(ctx, s, "v", 1, "a", "c"); code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "at 950000 ppm") {
			t.Fatal("beyond hard:", r, err)
		}
		wantLedgers(t, s, "a move to the hard watermark", "c 19/19")
	})
}

func TestRefusalNamesAFewNodes(t *testing.T) {
	var nodes []*metav1.Node
	for i := range 500 {
		nodes = append(nodes, &metav1.Node{Id: fmt.Sprintf("n%03d", i)})
	}
	_, full, left := creationRoom(nodes, nodes, nodes, mib)
	if len(full)+len(left) > 4096 || !strings.HasSuffix(full, "; and 492 more") || strings.Count(left, "and 492 more") != 2 {
		t.Fatalf("%d and %d bytes: %s%s", len(full), len(left), full, left)
	}
}

// S5's example: a drained node takes no more than its store will hold once it is undrained.
func TestDrainUndrainCreates(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addNodes(t, s, "a", "b")
		// Its store holds 6 copies that were moved off and are not deleted yet: of 8 to soft, 2 are left.
		full := sized(8)
		full.UsedBytes, full.SlotsUsed = 6*mib, 6
		report(t, s, "a", full)
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("a"), Value: []byte(`{"schema":1,"bytes":6291456,"slots":6}`)})
		report(t, s, "b", nil)
		if _, err := create(s, "v", 3, 1, 1); code(err) != codes.ResourceExhausted {
			t.Fatal(err)
		}
		if _, err := create(s, "v", 2, 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := create(s, "w", 1, 1, 1); code(err) != codes.ResourceExhausted {
			t.Fatal(err)
		}
	})
}

// interruptedCreate leaves a volume claimed, with none of its chunks written.
func interruptedCreate(t *testing.T, s *Service, id string, chunks uint64, rf uint32) {
	t.Helper()
	inner := s.kv
	s.kv = &scheduledKV{KV: inner, txn: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
		if slices.ContainsFunc(ops, func(o kv.Op) bool { return strings.HasPrefix(o.Key, chunkPrefix(id)) }) {
			return false, errors.New("the instance stops here")
		}
		return inner.Txn(ctx, cmps, ops)
	}}
	defer func() { s.kv = inner }()
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: id, SizeBytes: chunks * mib, ChunkBytes: mib, Replicas: rf, MinIsr: 1}); err == nil {
		t.Fatal("the create was not interrupted")
	}
	if h, _ := creatingHeader(t, s, id); !h.Creating {
		t.Fatalf("%+v", h)
	}
}

func creatingHeader(t *testing.T, s *Service, id string) (domain.IdentityHeader, int64) {
	t.Helper()
	e, ok, err := s.kv.Get(context.Background(), volumeKey(id))
	if err != nil || !ok {
		t.Fatal("no header", err)
	}
	h, err := domain.DecodeIdentityHeader(e.Value)
	if err != nil {
		t.Fatal(err)
	}
	return h, e.Rev
}

// A create that stops half way keeps its charge until it ends, or is deleted.
func TestInterruptedCreateKeepsItsCharge(t *testing.T) {
	ctx := context.Background()
	setUp := func(t *testing.T, store kv.KV) *Service {
		s := newTestService(t, store, Options{})
		addNodes(t, s, "a", "b")
		interruptedCreate(t, s, "v", 2, 2)
		wantLedgers(t, s, "interrupted", "a 2/2, b 2/2")
		audit(t, s, "interrupted")
		return s
	}
	recover := func(t *testing.T, s *Service) {
		t.Helper()
		for range 2 * int(srcCount) {
			if err := s.RunCreateRecovery(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	gone := func(t *testing.T, s *Service, when string) {
		t.Helper()
		wantLedgers(t, s, when, "a 0/0, b 0/0")
		audit(t, s, when)
		if _, ok, _ := s.kv.Get(ctx, domain.CapacityClaimKey("v")); ok {
			t.Fatal(when, "the claim is left")
		}
	}
	backends(t, func(t *testing.T, store kv.KV) {
		t.Run("finished", func(t *testing.T) {
			s := setUp(t, store)
			recover(t, s)
			if v, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "v"}); err != nil || len(v.Volume.Chunks) != 2 {
				t.Fatal(v, err)
			}
			wantLedgers(t, s, "finished", "a 2/2, b 2/2")
			audit(t, s, "finished")
		})
	})
	t.Run("deleted", func(t *testing.T) {
		s := setUp(t, kv.NewMem(nil))
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		gone(t, s, "deleted")
	})
	// When etcd takes only deletions, the volume goes and its claim stays, for later.
	noSpace := func(t *testing.T) *Service {
		s := setUp(t, kv.NewMem(nil))
		inner := s.kv
		s.kv = &deleteOnlyKV{KV: inner}
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		s.kv = inner
		wantLedgers(t, s, "deleted without space", "a 2/2, b 2/2")
		audit(t, s, "deleted without space")
		return s
	}
	t.Run("without space, then recovery", func(t *testing.T) {
		s := noSpace(t)
		recover(t, s)
		gone(t, s, "recovered")
	})
	t.Run("without space, then the same name", func(t *testing.T) {
		s := noSpace(t)
		if _, err := create(s, "v", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		wantLedgers(t, s, "created again", "a 1/1, b 0/0")
		audit(t, s, "created again")
	})
	// An older instance ends the create, and knows no claim: the chunks hold the charge.
	older := func(t *testing.T) *Service {
		t.Helper()
		s := setUp(t, kv.NewMem(nil))
		claim, _, err := s.kv.Get(ctx, domain.CapacityClaimKey("v"))
		if err != nil {
			t.Fatal(err)
		}
		inner := s.kv
		s.kv = &scheduledKV{KV: inner, txn: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
			none := func(key string) bool { return key == domain.CapacityClaimKey("v") }
			return inner.Txn(ctx, slices.DeleteFunc(cmps, func(c kv.Cmp) bool { return none(c.Key) }), slices.DeleteFunc(ops, func(o kv.Op) bool { return none(o.Key) }))
		}}
		h, rev := creatingHeader(t, s, "v")
		if _, err := s.helpIdentityCreate(ctx, h.CreateOperation, rev, h); err != nil {
			t.Fatal(err)
		}
		s.kv = inner
		if e, ok, _ := s.kv.Get(ctx, domain.CapacityClaimKey("v")); !ok || e.Rev != claim.Rev {
			t.Fatal("the claim went")
		}
		return s
	}
	t.Run("finished by an older instance", func(t *testing.T) {
		s := older(t)
		audit(t, s, "with a claim of the past")
		recover(t, s)
		wantLedgers(t, s, "its claim removed", "a 2/2, b 2/2")
		audit(t, s, "its claim removed")
	})
	// Deleted before the recovery pass sees the claim, its copies are released once.
	t.Run("finished by an older instance, then deleted", func(t *testing.T) {
		s := older(t)
		initCapacity(t, s, true)
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		recover(t, s)
		wantLedgers(t, s, "nothing confirmed", "a 2/2, b 2/2")
		confirmListed(t, s, "a", "v")
		confirmListed(t, s, "b", "v")
		gone(t, s, "confirmed")
	})
	// The older instance also began the deletion, and stopped.
	t.Run("finished and marked by an older instance", func(t *testing.T) {
		s := older(t)
		e, _, _ := s.kv.Get(ctx, volumeKey("v"))
		h, err := domain.DecodeIdentityHeader(e.Value)
		if err != nil {
			t.Fatal(err)
		}
		h.Deleting = true
		b, err := domain.EncodeIdentityHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, s.kv, kv.Op{Key: e.Key, Value: b})
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		recover(t, s)
		wantLedgers(t, s, "nothing confirmed", "a 2/2, b 2/2")
		confirmListed(t, s, "a", "v")
		confirmListed(t, s, "b", "v")
		gone(t, s, "confirmed")
	})
	t.Run("finished by an older instance, then damaged", func(t *testing.T) {
		s := older(t)
		writeTestOps(t, s.kv, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
		recover(t, s)
		if r := initCapacity(t, s, true); rowOf(t, r, "a").BlockedBy != "v" {
			t.Fatalf("%v", r)
		}
		wantLedgers(t, s, "damaged", "a 2/2, b 2/2")
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		recover(t, s)
		wantLedgers(t, s, "deleted", "a 2/2, b 2/2")
		confirmListed(t, s, "a", "v")
		confirmListed(t, s, "b", "v")
		initCapacity(t, s, true)
		gone(t, s, "computed again")
	})
	t.Run("a claim that does not parse", func(t *testing.T) {
		s := noSpace(t)
		writeTestOps(t, s.kv, kv.Op{Key: domain.CapacityClaimKey("v"), Value: []byte("not json")})
		if _, err := create(s, "v", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		initCapacity(t, s, true)
		wantLedgers(t, s, "computed again", "a 1/1, b 0/0")
	})
}

// S5: admission is by the ledgers as they are when it commits.
func TestInterleavedAdmissions(t *testing.T) {
	ctx := context.Background()
	for name, race := range map[string]struct {
		other func(t *testing.T, s *Service)
		want  codes.Code
		after string
	}{
		"a create takes the room": {func(t *testing.T, s *Service) {
			if _, err := create(s, "other", 1, 1, 1); err != nil {
				t.Error(err)
			}
		}, codes.ResourceExhausted, "a 2/2"},
		"a move takes the room": {func(t *testing.T, s *Service) {
			if r, err := moveChunk(ctx, s, "there", 0, "b", "a"); err != nil || !r.Applied {
				t.Error(r, err)
			}
		}, codes.ResourceExhausted, "a 2/2"},
		"a release, with room before and after": {func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: capacityKey("a"), Value: []byte(`{"schema":1,"bytes":0,"slots":0}`)})
		}, codes.OK, "a 1/1"},
		"the report goes": {func(t *testing.T, s *Service) { report(t, s, "a", nil) }, codes.FailedPrecondition, "a 1/1"},
	} {
		t.Run(name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				s := newTestService(t, store, Options{})
				addNodes(t, s, "b")
				if _, err := create(s, "there", 1, 1, 1); err != nil {
					t.Fatal(err)
				}
				report(t, s, "b", nil)
				addNodes(t, s, "a")
				report(t, s, "a", sized(2))
				if _, err := create(s, "first", 1, 1, 1); err != nil {
					t.Fatal(err)
				}
				store.key = capacityKey("a")
				hook := func() { race.other(t, s) }
				if name == "the report goes" {
					store.key = placementGateKey // before the plan's list of the nodes
				}
				store.hook.Store(&hook)
				_, err := create(s, "v", 1, 1, 1)
				if store.hook.Load() != nil {
					t.Fatal("nothing raced")
				}
				if code(err) != race.want {
					t.Fatalf("%v, want %v", err, race.want)
				}
				wantLedgers(t, s, "after the race", race.after)
			})
		})
	}
}

// A charge that lands between an operation's read of a ledger and its commit is neither lost nor hidden.
func TestLedgerChangesUnderAnOperation(t *testing.T) {
	ctx := context.Background()
	for _, x := range []struct {
		name, node string
		prepare    func(t *testing.T, s *Service) (run func() error)
		want       string
		skip       int // reads of the ledger before the one that counts
	}{
		{"move", "c", func(t *testing.T, s *Service) func() error {
			return func() error {
				r, err := moveChunk(ctx, s, "v", 0, "b", "c")
				if err == nil && !r.Applied {
					err = errors.New(r.Reason)
				}
				return err
			}
		}, "2/2", 0},
		{"replacement", "b", func(t *testing.T, s *Service) func() error {
			loseStore(t, s)
			r := requestReplacement(t, s)
			return func() error {
				got, err := s.ReplaceReplicaStore(ctx, r)
				if err == nil && !got.Applied {
					err = errors.New(got.Reason)
				}
				return err
			}
		}, "3/3", 0},
		{"release", "b", func(t *testing.T, s *Service) func() error {
			carryOut(t, s, "v", "b", "c")
			v := releaseList(t, s, "b", "").Volumes[0]
			return func() error { return confirmRelease(s, "b", v) }
		}, "1/1", 0},
		{"deletion", "b", func(t *testing.T, s *Service) func() error {
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
				t.Fatal(err)
			}
			return func() error { confirmListed(t, s, "b", "v"); return nil }
		}, "1/1", 0},
		{"settlement of a claim", "c", func(t *testing.T, s *Service) func() error {
			interruptedCreate(t, s, "w", 1, 1)
			inner := s.kv
			s.kv = &deleteOnlyKV{KV: inner}
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "w"}); err != nil {
				t.Fatal(err)
			}
			s.kv = inner
			wantLedgers(t, s, "a claim left over", "c 1/1")
			return func() error { _, err := s.settleClaim(ctx, "w", false); return err }
		}, "1/1", 0},
		// Its volume damaged, the node gets back what the mark kept.
		{"mark", "b", func(t *testing.T, s *Service) func() error {
			writeTestOps(t, s.kv, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
			return func() error { initCapacity(t, s, true); return nil }
		}, "2/2", 1},
	} {
		t.Run(x.name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				s := releaseFixture(t, store)
				run := x.prepare(t, s)
				store.key = capacityKey(x.node)
				raced, skip := false, x.skip
				var hook func()
				hook = func() {
					if skip > 0 {
						skip--
						store.hook.Store(&hook)
						return
					}
					raced = true
					e, _, _ := store.KV.Get(ctx, capacityKey(x.node))
					l, err := domain.DecodeLedger(e.Value)
					if err != nil {
						t.Fatal(err)
					}
					l.Bytes, l.Slots = l.Bytes+mib, l.Slots+1
					b, err := domain.EncodeLedger(l)
					if err != nil {
						t.Fatal(err)
					}
					writeTestOps(t, store.KV, kv.Op{Key: e.Key, Value: b})
				}
				store.hook.Store(&hook)
				err := run()
				store.hook.Store(nil)
				if !raced {
					t.Fatal("nothing raced")
				}
				if err != nil { // it may leave the retry to its caller
					if code(err) != codes.Aborted {
						t.Fatal(err)
					}
					if err := run(); err != nil {
						t.Fatal(err)
					}
				}
				wantLedgers(t, s, "both charges", x.node+" "+x.want)
			})
		})
	}
}

// A ledger that moves does not make a create plan its chunks again, and one that never stops ends it.
func TestCreateContention(t *testing.T) {
	inner := kv.NewMem(nil)
	store := &scheduledKV{KV: inner}
	s := newTestService(t, store, Options{})
	addNodes(t, s, "a")
	plans, left := 0, 0
	store.txn = func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
		if slices.ContainsFunc(ops, func(o kv.Op) bool { return strings.HasPrefix(o.Key, createPlanPrefix) }) {
			plans++
		}
		return inner.Txn(ctx, cmps, ops)
	}
	store.txnRev = func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
		if left > 0 && slices.ContainsFunc(ops, func(o kv.Op) bool { return strings.HasPrefix(o.Key, claimPrefix) }) {
			left--
			e, _, _ := inner.Get(ctx, capacityKey("a"))
			writeTestOps(t, inner, kv.Op{Key: e.Key, Value: e.Value})
		}
		return inner.TxnRev(ctx, cmps, ops)
	}
	left = 3
	if _, err := create(s, "v", 40, 1, 1); err != nil || left != 0 || plans != 2 {
		t.Fatalf("%v, %d conflicts left, %d batches of plans", err, left, plans)
	}
	left = math.MaxInt
	if _, err := create(s, "w", 1, 1, 1); code(err) != codes.Aborted || math.MaxInt-left != retries {
		t.Fatalf("%v after %d", err, math.MaxInt-left)
	}
	wantLedgers(t, s, "after both", "a 40/40")
}

// No order of creates and deletions promises more than there is, or loses a byte.
func TestConcurrentLedgers(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		ctx := context.Background()
		nodes := []string{"a", "b", "c"}
		addNodes(t, s, nodes...)
		for _, n := range nodes {
			report(t, s, n, sized(4))
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		created := map[string]bool{}
		for i := range 10 {
			wg.Go(func() {
				id := fmt.Sprintf("v%d", i)
				_, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1})
				switch code(err) {
				case codes.OK:
					mu.Lock()
					created[id] = true
					mu.Unlock()
				case codes.ResourceExhausted, codes.Aborted:
				default:
					t.Error(id, err)
				}
			})
		}
		wg.Wait()
		audit(t, s, "created together")
		for _, n := range nodes {
			if c := nodeCapacity(t, s, n); c.CommittedSlots > 4 {
				t.Fatalf("%s promised %d of 4", n, c.CommittedSlots)
			}
		}
		if len(created) == 0 {
			t.Fatal("nothing was created")
		}
		for id := range created {
			wg.Go(func() {
				if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id}); err != nil {
					t.Error(id, err)
				}
			})
		}
		wg.Wait()
		audit(t, s, "deleted together")
		for _, n := range nodes {
			for id := range created {
				if tombstoned(t, s, n, id) {
					confirmListed(t, s, n, id)
				}
			}
		}
		wantLedgers(t, s, "all confirmed", "a 0/0, b 0/0, c 0/0")
	})
}

// S5: the largest create is one transaction on etcd.
func TestCreateAtTheNodeLimit(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		s.opts.TTL = time.Minute // the first node must not lapse before the last is there
		for i := range domain.MaxPlacementNodes + 1 {
			addNodes(t, s, fmt.Sprintf("a-node-with-a-rather-long-name-%03d", i))
		}
		if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "more", SizeBytes: (domain.MaxPlacementNodes + 1) * mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "placement uses 111 nodes, at most 110") {
			t.Fatal(err)
		}
		if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "most", SizeBytes: domain.MaxPlacementNodes * mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); err != nil {
			t.Fatal(err)
		}
		audit(t, s, "110 nodes")
	})
}

// S4, S11: the one rule of a release, for each state of the ledger.
func TestReleaseRuleByLedgerState(t *testing.T) {
	for _, x := range []struct{ name, stored, want string }{
		{"readable", `{"schema":1,"bytes":3145728,"slots":3}`, "2/2"},
		{"below the charge", `{"schema":1,"bytes":1048575,"slots":3}`, "none"},
		{"marked", `{"schema":1,"init":true,"prev":{"bytes":3145728,"slots":3}}`, "marked, kept 2/2"},
		{"marked, below the charge", `{"schema":1,"init":true,"prev":{"bytes":0,"slots":3}}`, "marked"},
		{"marked, nothing kept", `{"schema":1,"init":true}`, "marked"},
		{"unreadable", `not json`, "unreadable"},
		{"none", "", "none"},
	} {
		for _, call := range []string{"release", "deletion"} {
			t.Run(x.name+", "+call, func(t *testing.T) {
				backends(t, func(t *testing.T, store kv.KV) {
					ctx := context.Background()
					s := releaseFixture(t, store)
					if call == "release" {
						carryOut(t, s, "v", "b", "c")
					} else if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
						t.Fatal(err)
					}
					op := kv.Op{Key: capacityKey("b"), Value: []byte(x.stored)}
					if x.stored == "" {
						op = kv.Op{Key: op.Key, Delete: true}
					}
					writeTestOps(t, store, op)
					before, _, _ := store.Get(ctx, op.Key)
					if call == "release" {
						if err := confirmRelease(s, "b", releaseList(t, s, "b", "").Volumes[0]); err != nil {
							t.Fatal(err)
						}
					} else {
						confirmListed(t, s, "b", "v")
					}
					wantLedgers(t, s, "released", "b "+x.want)
					after, _, _ := store.Get(ctx, op.Key)
					if marked := strings.HasPrefix(x.name, "marked"); marked && after.Rev == before.Rev {
						t.Fatal("the mark is as it was: an initialization would not see the release")
					}
				})
			})
		}
	}
}

// Each confirmation releases once, a whole batch at a time, and forgetting a node releases nothing.
func TestConfirmationsReleaseOnce(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store) // v: a, b
		if _, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "big", SizeBytes: 64 * mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "a"}); err != nil {
			t.Fatal(err)
		}
		earnInitialChunks(t, s, "big")
		for i := range uint32(64) {
			editChunk(t, s, "big", i, func(c *domain.IdentityChunk) { c.ReleasedRefs = testIdentityRefs([]string{"b"}) })
		}
		initCapacity(t, s, true)
		wantLedgers(t, s, "64 copies left on b", "a 65/65, b 65/65")
		v := releaseList(t, s, "b", "").Volumes[0]
		if len(v.Chunks) != 64 {
			t.Fatalf("%d chunks", len(v.Chunks))
		}
		if err := confirmRelease(s, "b", v); err != nil {
			t.Fatal(err)
		}
		wantLedgers(t, s, "a full batch", "a 65/65, b 1/1")
		audit(t, s, "a full batch")

		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		tb := tombstoneList(t, s, "b").Tombstones[0]
		r := &metav1.ConfirmDeletionRequest{Volume: "v", Node: "b", Ref: tb.Ref, FirstEpoch: tb.FirstEpoch, ObservedStoreGeneration: 1,
			ExpectedRootRevision: tb.RootRevision, ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation}
		if _, err := s.ConfirmDeletion(ctx, r); err != nil {
			t.Fatal(err)
		}
		_, _ = s.ConfirmDeletion(ctx, r) // its answer was lost
		wantLedgers(t, s, "a deletion confirmed twice", "a 65/65, b 0/0")

		forget(t, s, "a")
		wantLedgers(t, s, "forgotten", "a 65/65")
	})
}

// The slot of a fence holder goes with its volume's deletion.
func TestDeletionReleasesAFenceHolder(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := everything(t, store)
		e, _, _ := store.Get(context.Background(), capacityKey("e"))
		before, err := domain.DecodeLedger(e.Value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "fenced"}); err != nil {
			t.Fatal(err)
		}
		audit(t, s, "deleted")
		confirmListed(t, s, "e", "fenced")
		audit(t, s, "confirmed")
		e, _, _ = store.Get(context.Background(), capacityKey("e"))
		after, err := domain.DecodeLedger(e.Value)
		if err != nil || after.Slots >= before.Slots {
			t.Fatalf("%+v, then %+v (%v)", before, after, err)
		}
	})
}

// A release that read no ledger, beside a mark written meanwhile, still leaves its trace on the mark.
func TestReleaseBesideANewMark(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := releaseFixture(t, store)
		carryOut(t, s, "v", "b", "c")
		v := releaseList(t, s, "b", "").Volumes[0]
		writeTestOps(t, store.KV, kv.Op{Key: capacityKey("b"), Delete: true})
		var mark kv.Entry
		hook := func() {
			writeTestOps(t, store.KV, kv.Op{Key: capacityKey("b"), Value: []byte(`{"schema":1,"init":true}`)})
			mark, _, _ = store.KV.Get(context.Background(), capacityKey("b"))
		}
		store.key = capacityKey("b")
		store.hook.Store(&hook)
		if err := confirmRelease(s, "b", v); err != nil && code(err) != codes.Aborted {
			t.Fatal(err)
		} else if err != nil {
			if err := confirmRelease(s, "b", v); err != nil {
				t.Fatal(err)
			}
		}
		if e, _, _ := store.KV.Get(context.Background(), capacityKey("b")); mark.Rev == 0 || e.Rev == mark.Rev {
			t.Fatalf("the mark is untouched: %+v, %+v", mark, e)
		}
	})
}

// A blocked node's earlier ledger is not restored over a release.
func TestBlockedInitRacingRelease(t *testing.T) {
	inner := kv.NewMem(nil)
	s := releaseFixture(t, inner)
	carryOut(t, s, "v", "b", "c")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "bad", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "b"}); err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, inner, kv.Op{Key: volumeKey("bad"), Value: []byte("not json")})
	s.kv = &snapshotHookKV{KV: inner, hook: func() {
		other, _ := keyedService(t, inner)
		if err := confirmRelease(other, "b", releaseList(t, other, "b", "").Volumes[0]); err != nil {
			t.Error(err)
		}
	}}
	r := rowOf(t, initCapacity(t, s, true), "b")
	s.kv = inner
	if !r.Marked || r.BlockedBy != "bad" || !r.HadLedger || r.Initialized {
		t.Fatalf("%v", r)
	}
	wantLedgers(t, s, "raced", "b marked, kept 1/1")
	if r := rowOf(t, initCapacity(t, s, false), "b"); r.Marked || r.BlockedBy != "bad" {
		t.Fatalf("again: %v", r)
	}
	wantLedgers(t, s, "again", "b 1/1")
}

func rowOf(t *testing.T, r *metav1.InitCapacityResponse, node string) *metav1.NodeCharge {
	t.Helper()
	for _, n := range r.Nodes {
		if n.Node == node {
			return n
		}
	}
	t.Fatal("no row of", node)
	return nil
}

// everything has a volume in every state that a ledger counts.
func everything(t *testing.T, store kv.KV) *Service {
	t.Helper()
	ctx := context.Background()
	s := releaseFixture(t, store) // v: a, b
	carryOut(t, s, "v", "b", "c") // v: a, c; b releases it
	must := func(v *metav1.Volume, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(create(s, "moving", 2, 2, 1))
	from := chunkOf(t, s, "moving", 0).ReplicaRefs[0].Node
	for _, to := range []string{"a", "b", "c", "d", "e"} {
		if r, err := moveChunk(ctx, s, "moving", 0, from, to); err == nil && r.Applied {
			break
		}
	}
	must(create(s, "fenced", 1, 1, 1))
	h, _, err := s.readIdentityHeader(ctx, "fenced")
	if err != nil {
		t.Fatal(err)
	}
	h.FencedRefs = testIdentityRefs([]string{"e"})
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	e, _, _ := store.Get(ctx, capacityKey("e"))
	l, err := domain.DecodeLedger(e.Value)
	if err != nil {
		t.Fatal(err)
	}
	l.Slots++
	lb, err := domain.EncodeLedger(l)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, store, kv.Op{Key: volumeKey("fenced"), Value: b}, kv.Op{Key: capacityKey("e"), Value: lb})
	must(create(s, "deleted", 2, 2, 1))
	if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "deleted"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		if tombstoned(t, s, n, "deleted") {
			confirmListed(t, s, n, "deleted")
			break
		}
	}
	interruptedCreate(t, s, "creating", 2, 2)
	return s
}

// S6: the records of every state give the ledgers that the operations had written.
func TestInitCapacity(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := everything(t, store)
		audit(t, s, "before")
		nodes := []string{"a", "b", "c", "d", "e"}
		want := ledgers(t, s, nodes...)
		r := initCapacity(t, s, false)
		if len(r.Nodes) != 5 || !slices.Equal(r.Claims, []string{"creating"}) {
			t.Fatalf("%v", r)
		}
		for _, n := range r.Nodes {
			if n.Initialized || n.Marked || n.BlockedBy != "" || !n.HadLedger || n.PreviousBytes != n.RecordedBytes || n.PreviousSlots != n.RecordedSlots {
				t.Fatalf("nothing to do: %v", n)
			}
		}
		// None, unreadable, left marked by another call, and wrong.
		writeTestOps(t, store,
			kv.Op{Key: capacityKey("a"), Delete: true},
			kv.Op{Key: capacityKey("b"), Value: []byte("not json")},
			kv.Op{Key: capacityKey("c"), Value: []byte(`{"schema":1,"init":true,"prev":{"bytes":5,"slots":4}}`)},
			kv.Op{Key: capacityKey("d"), Value: []byte(`{"schema":1,"bytes":0,"slots":0}`)})
		r = initCapacity(t, s, false)
		if a, b, c, d := rowOf(t, r, "a"), rowOf(t, r, "b"), rowOf(t, r, "c"), rowOf(t, r, "d"); !a.Initialized || a.HadLedger || !b.Initialized || b.HadLedger ||
			!c.Initialized || !c.HadLedger || c.PreviousBytes != 5 || c.PreviousSlots != 4 || d.Initialized || d.PreviousBytes != 0 || d.RecordedBytes == 0 {
			t.Fatalf("%v", r)
		}
		wantLedgers(t, s, "a readable ledger is left as it is", "d 0/0")
		r = initCapacity(t, s, true)
		if got := ledgers(t, s, nodes...); got != want {
			t.Fatalf("%s, want %s", got, want)
		}
		if again := initCapacity(t, s, true); rowOf(t, again, "d").PreviousSlots != rowOf(t, r, "d").RecordedSlots {
			t.Fatalf("%v", again)
		}
		audit(t, s, "after")
		// An older instance's create has a plan and no claim.
		writeTestOps(t, store, kv.Op{Key: domain.CapacityClaimKey("creating"), Delete: true})
		initCapacity(t, s, true)
		if got := ledgers(t, s, nodes...); got != want {
			t.Fatalf("by the plan: %s, want %s", got, want)
		}
	})
}

// S6: a release while the ledgers are computed is never lost.
func TestInitRacingRelease(t *testing.T) {
	ctx := context.Background()
	release := map[string]func(t *testing.T, s *Service){
		"release": func(t *testing.T, s *Service) {
			if err := confirmRelease(s, "b", releaseList(t, s, "b", "").Volumes[0]); err != nil {
				t.Error(err)
			}
		},
		"deletion": func(t *testing.T, s *Service) { confirmListed(t, s, "b", "w") },
	}
	for call, confirm := range release {
		for _, when := range []string{"before the snapshot", "after the snapshot"} {
			for _, had := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s, had a ledger %t", call, when, had), func(t *testing.T) {
					inner := kv.NewMem(nil)
					s := releaseFixture(t, inner)
					carryOut(t, s, "v", "b", "c")
					if _, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "w", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "b"}); err != nil {
						t.Fatal(err)
					}
					if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "w"}); err != nil {
						t.Fatal(err)
					}
					wantLedgers(t, s, "before", "b 2/2")
					if !had {
						writeTestOps(t, inner, kv.Op{Key: capacityKey("b"), Delete: true})
					}
					s.kv = &snapshotHookKV{KV: inner, before: when == "before the snapshot", hook: func() {
						// The confirming instance is another one.
						other, _ := keyedService(t, inner)
						confirm(t, other)
					}}
					r := rowOf(t, initCapacity(t, s, true), "b")
					s.kv = inner
					if !r.Marked || r.Initialized || r.BlockedBy != "" || r.HadLedger != had {
						t.Fatalf("%v", r)
					}
					want := "b marked"
					if had {
						want = "b marked, kept 1/1"
					}
					if got := ledgers(t, s, "b"); got != want {
						t.Fatal(got)
					}
					if r := rowOf(t, initCapacity(t, s, false), "b"); r.Marked || !r.Initialized {
						t.Fatalf("again: %v", r)
					}
					wantLedgers(t, s, "again", "b 1/1")
					audit(t, s, "again")
				})
			}
		}
	}
}

// snapshotHookKV runs a hook once, just before a snapshot is taken or just after it.
type snapshotHookKV struct {
	kv.KV
	before bool
	hook   func()
}

func (k *snapshotHookKV) BeginSnapshot(ctx context.Context, ttl time.Duration) (kv.Snapshot, error) {
	hook := k.hook
	k.hook = nil
	if hook != nil && k.before {
		hook()
	}
	snap, err := k.KV.BeginSnapshot(ctx, ttl)
	if hook != nil && !k.before {
		hook()
	}
	return snap, err
}

// Two calls at the same time: the marks of the second stop every write of the first.
func TestConcurrentInit(t *testing.T) {
	inner := kv.NewMem(nil)
	s := releaseFixture(t, inner)
	s.kv = &snapshotHookKV{KV: inner, hook: func() {
		other, _ := keyedService(t, inner)
		other.kv = &snapshotHookKV{KV: inner, hook: func() { panic(errStop) }}
		defer func() { _ = recover() }()
		initCapacity(t, other, true)
	}}
	r := initCapacity(t, s, true)
	s.kv = inner
	for _, n := range r.Nodes {
		if !n.Marked || n.Initialized {
			t.Fatalf("%v", n)
		}
	}
	wantLedgers(t, s, "both stopped", "a marked, kept 1/1, b marked, kept 1/1")
	if _, err := create(s, "w", 1, 1, 1); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no readable capacity ledger") {
		t.Fatal("a marked node takes a copy:", err)
	}
	initCapacity(t, s, false)
	audit(t, s, "a third call")
}

var errStop = errors.New("stop")

// S6: a damaged volume's nodes keep what they had, or wait.
func TestInitBlocked(t *testing.T) {
	ctx := context.Background()
	damage := map[string]func(t *testing.T, s *Service){
		"its header": func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
		},
		"a chunk": func(t *testing.T, s *Service) {
			e, _, _ := s.kv.Get(ctx, chunkKey("v", 0))
			writeTestOps(t, s.kv, kv.Op{Key: e.Key, Value: bytes.Replace(e.Value, []byte(`"isr_refs"`), []byte(`"isr_refz"`), 1)})
		},
		"deleted without its header": func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, break_ := range damage {
		t.Run(name, func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				s := releaseFixture(t, store) // v: a, b
				break_(t, s)
				writeTestOps(t, store, kv.Op{Key: capacityKey("b"), Delete: true})
				r := initCapacity(t, s, false)
				if a := rowOf(t, r, "a"); a.BlockedBy != "" || a.Marked {
					t.Fatalf("not a target: %v", a)
				}
				if b := rowOf(t, r, "b"); b.BlockedBy != "v" || !b.Marked || b.HadLedger || b.Initialized {
					t.Fatalf("no value to keep: %v", b)
				}
				r = initCapacity(t, s, true)
				if a := rowOf(t, r, "a"); a.BlockedBy != "v" || a.Marked || !a.HadLedger || a.Initialized {
					t.Fatalf("restored: %v", a)
				}
				if c := rowOf(t, r, "c"); c.BlockedBy != "" || !c.Initialized {
					t.Fatalf("not named: %v", c)
				}
				wantLedgers(t, s, "blocked", "a 1/1, b marked, c 0/0")
				if name != "deleted without its header" {
					return
				}
				// Its confirmation releases nothing, as its size is lost; the next run is exact.
				confirmListed(t, s, "a", "v")
				wantLedgers(t, s, "confirmed", "a 1/1")
				confirmListed(t, s, "b", "v")
				for _, n := range initCapacity(t, s, true).Nodes {
					if !n.Initialized || n.RecordedSlots != 0 {
						t.Fatalf("%v", n)
					}
				}
				wantLedgers(t, s, "gone", "a 0/0, b 0/0, c 0/0")
			})
		})
	}
}

// A record with an absurd charge blocks its node, and no other.
func TestInitAbsurdCharge(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store) // v: a, b
		huge := domain.Charge{Bytes: math.MaxUint64, Slots: 1}
		b, err := domain.EncodeCapacityClaim(domain.CapacityClaim{Schema: domain.ClaimSchema, Charges: map[string]domain.Charge{"a": huge},
			RefCharges: map[string]map[string]domain.Charge{"a": {testStoreUUID("a"): huge}}})
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: domain.CapacityClaimKey("x"), Value: b})
		r := initCapacity(t, s, true)
		if a, b := rowOf(t, r, "a"), rowOf(t, r, "b"); a.BlockedBy != "x" || a.Initialized || !b.Initialized {
			t.Fatalf("%v", r)
		}
		wantLedgers(t, s, "a keeps its own", "a 1/1, b 1/1")
	})
}

// S6: more nodes than one transaction marks, and marks that never commit.
func TestInitManyNodes(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := newTestService(t, store, Options{})
		var ops []kv.Op
		for i := range capacityMarkBatch + 2 {
			id := fmt.Sprintf("n%03d", i)
			ops = append(ops, kv.Op{Key: nodeKey(id), Value: []byte(`{"address":"x:1"}`)})
		}
		for batch := range slices.Chunk(ops, 100) {
			writeTestOps(t, store, batch...)
		}
		r := initCapacity(t, s, false)
		if len(r.Nodes) != capacityMarkBatch+2 || slices.ContainsFunc(r.Nodes, func(n *metav1.NodeCharge) bool { return !n.Initialized }) {
			t.Fatalf("%d rows", len(r.Nodes))
		}
	})
	inner := kv.NewMem(nil)
	s := newTestService(t, inner, Options{})
	addNodes(t, s, "a")
	tries := 0
	s.kv = &scheduledKV{KV: inner, txnRev: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
		tries++
		return 0, false, nil
	}}
	if _, err := s.InitCapacity(context.Background(), &metav1.InitCapacityRequest{All: true}); code(err) != codes.Aborted || tries != retries {
		t.Fatal(err, tries)
	}
	s.kv = inner
	wantLedgers(t, s, "aborted", "a 0/0")
}

// What a claim holds is what its volume's chunks will.
func TestClaimIsTheVolumesCharge(t *testing.T) {
	s := newTestService(t, kv.NewMem(nil), Options{})
	addNodes(t, s, "a", "b", "c")
	interruptedCreate(t, s, "v", 5, 2)
	e, _, err := s.kv.Get(context.Background(), domain.CapacityClaimKey("v"))
	if err != nil {
		t.Fatal(err)
	}
	var claim domain.CapacityClaim
	if err := json.Unmarshal(e.Value, &claim); err != nil {
		t.Fatal(err)
	}
	var slots uint64
	for n := range maps.Keys(claim.Charges) {
		slots += claim.Charges[n].Slots
	}
	if slots != 10 {
		t.Fatalf("%s", e.Value)
	}
}
