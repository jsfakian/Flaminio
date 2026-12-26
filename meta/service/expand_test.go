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

func expandable(t *testing.T, store kv.KV) *Service {
	t.Helper()
	// No node lapses during a test, which would change what a refusal leaves in the store.
	return newTestService(t, store, Options{VolumeExpansion: true, TTL: time.Minute})
}

func expandTo(s *Service, id string, chunks uint64) (*metav1.Volume, error) {
	r, err := s.ExpandVolume(context.Background(), &metav1.ExpandVolumeRequest{Id: id, SizeBytes: chunks * mib})
	return r.GetVolume(), err
}

// stepsOf is a store that calls commit in place of each transaction that is a growth step of id, the
// lost ones too, numbered from 1.
func stepsOf(store kv.KV, id string, commit func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error)) *scheduledKV {
	n := 0
	return &scheduledKV{KV: store, txn: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
		header := slices.ContainsFunc(ops, func(o kv.Op) bool { return o.Key == volumeKey(id) })
		chunk := slices.ContainsFunc(ops, func(o kv.Op) bool { return strings.HasPrefix(o.Key, chunkPrefix(id)) })
		if !header || !chunk {
			return store.Txn(ctx, cmps, ops)
		}
		n++
		return commit(n, cmps, ops)
	}}
}

// wiped is one store for the cases of a test, emptied for each: an etcd takes long to start.
func wiped(t *testing.T, store kv.KV) kv.KV {
	t.Helper()
	entries, err := store.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	for batch := range slices.Chunk(entries, kv.MaxTxnOps) {
		ops := make([]kv.Op, len(batch))
		for i, e := range batch {
			ops[i] = kv.Op{Key: e.Key, Delete: true}
		}
		writeTestOps(t, store, ops...)
	}
	return store
}

// complete fails unless v is whole at chunks chunks, and every ledger is what the records say.
func complete(t *testing.T, s *Service, chunks int) *metav1.Volume {
	t.Helper()
	v := getVolume(t, s, "v") // it refuses a record too many or too few
	if v.SizeBytes != uint64(chunks)*mib || len(v.Chunks) != chunks {
		t.Fatalf("%d bytes, %d chunks, want %d chunks", v.SizeBytes, len(v.Chunks), chunks)
	}
	audit(t, s, "after the growth")
	return v
}

// operations counts the chunks of each run of one initial operation, from chunk first on.
func operations(t *testing.T, v *metav1.Volume, first int) []int {
	t.Helper()
	var runs []int
	seen, last := map[string]bool{}, ""
	for _, c := range v.Chunks[first:] {
		op := string(c.InitialOperation)
		if op != last {
			if seen[op] {
				t.Fatal("an operation comes back")
			}
			seen[op], last, runs = true, op, append(runs, 0)
		}
		runs[len(runs)-1]++
	}
	return runs
}

func gateOf(t *testing.T, s *Service, id string) uint64 {
	t.Helper()
	g, _, ok, err := s.readGate(context.Background(), id)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	return g.Generation
}

// S1, S2: a step appends pending chunks on exact stores, by the recorded failure domain, and changes
// nothing else but the size and the replica gate.
func TestExpandAppendsChunks(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := expandable(t, store)
		zones := map[string]string{"a": "z1", "b": "z2", "c": "z1", "d": "z2", "none": ""}
		for _, n := range slices.Sorted(maps.Keys(zones)) {
			addLabelled(t, s, n, zoneRack(zones[n], ""))
		}
		createIn(t, s, "v", "zone", "strict", 2, 2)
		if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "c"}); err != nil {
			t.Fatal(err)
		}
		before, gate, header := dump(t, store), gateOf(t, s, "v"), headerOf(t, s, "v")
		v, err := expandTo(s, "v", 5)
		if err != nil {
			t.Fatal(err)
		}
		if got := complete(t, s, 5); !proto.Equal(got, v) {
			t.Fatalf("answered %v, stored %v", v, got)
		}
		after := dump(t, store)
		for k, b := range before {
			switch {
			case k == volumeKey("v"), k == replicaGateKey("v"), strings.HasPrefix(k, capacityPrefix):
			case after[k] != b:
				t.Errorf("%s changed to %s", k, after[k])
			}
		}
		if len(after) != len(before)+3 {
			t.Errorf("%d new keys, want the 3 chunks", len(after)-len(before))
		}
		var was, is map[string]json.RawMessage
		if err := errors.Join(json.Unmarshal([]byte(before[volumeKey("v")]), &was), json.Unmarshal([]byte(after[volumeKey("v")]), &is)); err != nil {
			t.Fatal(err)
		}
		was["size_bytes"] = json.RawMessage(fmt.Sprint(5 * mib))
		if !reflect.DeepEqual(was, is) {
			t.Errorf("header %s, was %s", after[volumeKey("v")], before[volumeKey("v")])
		}
		if g := gateOf(t, s, "v"); g != gate+1 {
			t.Errorf("replica gate %d, was %d", g, gate)
		}
		for i := uint32(2); i < 5; i++ {
			c := chunkOf(t, s, "v", i)
			want, err := domain.NewIdentityChunk(c.ReplicaRefs, chunkOf(t, s, "v", 2).InitialOperation)
			if err != nil || !reflect.DeepEqual(c, want) || len(c.ReplicaRefs) != 2 {
				t.Fatalf("chunk %d: %+v, want %+v (%v)", i, c, want, err)
			}
			x, y := c.ReplicaRefs[0], c.ReplicaRefs[1]
			if x.DeviceUUID != testStoreUUID(x.Node) || y.DeviceUUID != testStoreUUID(y.Node) || zones[x.Node]+zones[y.Node] != "z1z2" && zones[x.Node]+zones[y.Node] != "z2z1" {
				t.Errorf("chunk %d on %+v", i, c.ReplicaRefs)
			}
			if x.Node != "c" && y.Node != "c" {
				t.Errorf("chunk %d is not on the last target: %+v", i, c.ReplicaRefs)
			}
		}

		// Large enough: the volume, and no write.
		for _, size := range []uint64{5 * mib, 3 * mib, 1} {
			again, err := s.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: "v", SizeBytes: size})
			if err != nil || !proto.Equal(again.Volume, v) {
				t.Fatalf("%d: %v, %v", size, again, err)
			}
		}
		// The size of the creation stays, so the same create finds its volume, grown.
		if spec := headerOf(t, s, "v").CreateSpec; spec.SizeBytes != 2*mib || !spec.Equal(*header.CreateSpec) {
			t.Fatalf("CreateSpec %+v", spec)
		}
		same := &metav1.CreateVolumeRequest{Id: "v", SizeBytes: 2 * mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1, FailureDomain: "zone", FailureDomainPolicy: "strict"}
		if r, err := s.CreateVolume(ctx, same); err != nil || r.Volume.SizeBytes != 5*mib {
			t.Fatal(r, err)
		}
		for limit, want := range map[int64]codes.Code{0: codes.OK, 5 * mib: codes.OK, 4 * mib: codes.AlreadyExists} {
			if _, err := s.CheckCreateVolume(ctx, &metav1.CheckCreateVolumeRequest{Desired: same, RequiredBytes: 2 * mib, LimitBytes: limit}); code(err) != want {
				t.Fatalf("limit %d: %v", limit, err)
			}
		}
		if !reflect.DeepEqual(after, dump(t, store)) {
			t.Fatal("a repeated request wrote something")
		}
	})
}

// S2, S3, S8: each step is one transaction of its own operation; a request that fails leaves the steps
// it committed, and the next one goes on from there.
func TestExpandSteps(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := expandable(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		gate, commits := gateOf(t, s, "v"), 0
		drain := true
		s.kv = stepsOf(store, "v", func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
			if n == 2 && drain {
				inner := New(store, s.opts)
				complete(t, inner, 65)
				drainNode(t, inner, "a", true)
				drainNode(t, inner, "b", true)
			}
			ok, err := store.Txn(context.Background(), cmps, ops)
			if ok {
				commits++
			}
			return ok, err
		})
		if _, err := expandTo(s, "v", 151); code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "0 live nodes") {
			t.Fatal(err)
		}
		if complete(t, s, 65); commits != 1 {
			t.Fatalf("%d steps", commits)
		}
		drain = false
		drainNode(t, s, "a", false)
		drainNode(t, s, "b", false)
		if _, err := expandTo(s, "v", 151); err != nil {
			t.Fatal(err)
		}
		if runs := operations(t, complete(t, s, 151), 1); !slices.Equal(runs, []int{64, 64, 22}) || commits != 3 {
			t.Fatalf("chunks by operation %v, %d steps", runs, commits)
		}
		if g := gateOf(t, s, "v"); g != gate+3 {
			t.Fatalf("replica gate %d, was %d", g, gate)
		}
	})
}

// Each refusal, by the contract's table, writes nothing.
func TestExpandRefusals(t *testing.T) {
	ctx := context.Background()
	mode := func(m domain.IdentityMode) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			b, err := domain.EncodeIdentityMode(m)
			if err != nil {
				t.Fatal(err)
			}
			writeTestOps(t, s.kv, kv.Op{Key: identityModeKey(), Value: b})
		}
	}
	operation := strings.Repeat("ab", 16)
	legacy := func(chunks uint64, paged bool) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			rewriteHeader(t, s, "v", func(h *domain.IdentityHeader) {
				h.SizeBytes, h.PagedLegacy = chunks*mib, paged
				h.FirstEpoch, h.LegacyIncarnation = 0, testStoreUUID("incarnation")
				h.CreateSpec, h.CreateOperation = nil, ""
			})
		}
	}
	paged := func(t *testing.T, s *Service) {
		rewriteHeader(t, s, "v", func(h *domain.IdentityHeader) { h.SizeBytes, h.PagedLegacy = 2400*mib, true })
	}
	cases := []struct {
		name    string
		prepare func(*testing.T, *Service)
		id      string
		size    uint64
		code    codes.Code
		text    string
	}{
		{"off", func(_ *testing.T, s *Service) { s.opts.VolumeExpansion = false }, "not/an id", 0, codes.FailedPrecondition,
			"volume expansion is off: run flaminio-meta serve with --volume-expansion"},
		{"a bad id", mode(domain.InitialMode()), "../v", 4 * mib, codes.InvalidArgument, "volume id"},
		{"no id", nil, "", 4 * mib, codes.InvalidArgument, "volume id"},
		{"no size", mode(domain.InitialMode()), "v", 0, codes.InvalidArgument, "size"},
		{"legacy mode", mode(domain.InitialMode()), "none", 4 * mib, codes.FailedPrecondition, "identity mode is not active"},
		{"enrolling", mode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeEnrolling, Generation: 2, Operation: &operation}), "v", 4 * mib,
			codes.FailedPrecondition, "identity mode is not active"},
		{"no volume", nil, "none", 4 * mib, codes.NotFound, ""},
		{"being created", func(t *testing.T, s *Service) { interruptedCreate(t, s, "new", 1, 1) }, "new", 4 * mib, codes.NotFound, ""},
		{"being deleted", func(t *testing.T, s *Service) {
			rewriteHeader(t, s, "v", func(h *domain.IdentityHeader) { h.Deleting = true })
		}, "v", 4 * mib, codes.NotFound, ""},
		{"no first epoch", legacy(2, false), "v", 4 * mib, codes.FailedPrecondition, "volume v has no recorded first epoch: it cannot grow yet"},
		{"no first epoch, and a size refused", legacy(2, false), "v", 4*mib + 1, codes.FailedPrecondition, "no recorded first epoch"},
		{"paged, no first epoch", legacy(2400, true), "v", 2401 * mib, codes.FailedPrecondition, "no recorded first epoch"},
		{"paged", paged, "v", 2401 * mib, codes.InvalidArgument, "identity geometry exceeds"},
		{"no whole chunks", nil, "v", 2*mib + 1, codes.InvalidArgument, "whole number of chunks"},
		{"over the bound", nil, "v", 2365 * mib, codes.InvalidArgument, "identity geometry exceeds"},
		{"the largest size", nil, "v", math.MaxUint64, codes.InvalidArgument, ""},
		{"no gate", func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: replicaGateKey("v"), Delete: true})
		}, "v", 4 * mib, codes.FailedPrecondition, "replica gate missing"},
		{"no placement", func(t *testing.T, s *Service) { drainNode(t, s, "b", true) }, "v", 4 * mib, codes.ResourceExhausted, "1 live nodes, 2 replicas"},
		{"a failed node", func(t *testing.T, s *Service) {
			setStateNow(t, s, "b", metav1.NodeStateAction_NODE_STATE_ACTION_FAIL)
		}, "v", 4 * mib, codes.ResourceExhausted, "; failed: b"},
		{"no report", func(t *testing.T, s *Service) { report(t, s, "b", nil) }, "v", 4 * mib, codes.ResourceExhausted, "; no capacity report: b"},
		{"no ledger", func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: capacityKey("b"), Delete: true})
		}, "v", 4 * mib, codes.ResourceExhausted, "; no readable capacity ledger (flaminio-meta capacity-init): b"},
		{"a ledger being initialized", func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: capacityKey("b"), Value: []byte(`{"schema":1,"init":true}`)})
		}, "v", 4 * mib, codes.ResourceExhausted, "; no readable capacity ledger (flaminio-meta capacity-init): b"},
		{"no bytes", func(t *testing.T, s *Service) { report(t, s, "b", sized(3)) }, "v", 4 * mib, codes.ResourceExhausted, "not enough capacity"},
		{"no slots", func(t *testing.T, s *Service) {
			report(t, s, "b", &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 4})
		}, "v", 4 * mib, codes.ResourceExhausted, "not enough capacity"},
	}
	backends(t, func(t *testing.T, store kv.KV) {
		for _, x := range cases {
			t.Run(x.name, func(t *testing.T) {
				s := expandable(t, wiped(t, store))
				addNodes(t, s, "a", "b")
				if _, err := create(s, "v", 2, 2, 1); err != nil {
					t.Fatal(err)
				}
				if x.prepare != nil {
					x.prepare(t, s)
				}
				before := dump(t, store)
				r, err := s.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: x.id, SizeBytes: x.size})
				if code(err) != x.code || !strings.Contains(err.Error(), x.text) {
					t.Fatalf("%v, %v", r, err)
				}
				if !reflect.DeepEqual(before, dump(t, store)) {
					t.Fatal("a refused growth wrote something")
				}
			})
		}
	})
	// They are volumes like any other while they are large enough.
	for name, prepare := range map[string]func(*testing.T, *Service){"no first epoch": legacy(2, false), "paged": paged} {
		t.Run("large enough, "+name, func(t *testing.T) {
			s := expandable(t, kv.NewMem(nil))
			addNodes(t, s, "a", "b")
			if _, err := create(s, "v", 2, 2, 1); err != nil {
				t.Fatal(err)
			}
			prepare(t, s)
			before := dump(t, s.kv)
			if v, err := expandTo(s, "v", 2); err != nil || v.Id != "v" || v.PagedLegacy != (name == "paged") {
				t.Fatal(v, err)
			}
			if !reflect.DeepEqual(before, dump(t, s.kv)) {
				t.Fatal("it wrote something")
			}
		})
	}
}

// Nodes that may take no copy get nothing, and the others take the growth.
func TestExpandLeavesNodesOut(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		s.opts.VolumeExpansion, s.opts.TTL = true, time.Minute
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, s, "failed", "unreported", "unledgered", "drained", "dead", "full")
		if _, err := s.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{
			Id: "witness", Address: "witness:7410", Labels: map[string]string{WitnessLabel: "true"},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NodeHeartbeat(context.Background(), &metav1.NodeHeartbeatRequest{Node: "witness"}); err != nil {
			t.Fatal(err)
		}
		setStateNow(t, s, "failed", metav1.NodeStateAction_NODE_STATE_ACTION_FAIL)
		report(t, s, "unreported", nil)
		writeTestOps(t, s.kv, kv.Op{Key: capacityKey("unledgered"), Delete: true})
		drainNode(t, s, "drained", true)
		endLiveness(t, s, "dead")
		report(t, s, "full", &metav1.CapacityReport{DataBytes: mib, Slots: 1 << 20})
		if _, err := expandTo(s, "v", 20); err != nil {
			t.Fatal(err)
		}
		for i, c := range getVolume(t, s, "v").Chunks {
			if got := chunkNodes(c); !slices.Equal(got, []string{"a", "b"}) {
				t.Fatalf("chunk %d on %v", i, got)
			}
		}
		wantLedgers(t, s, "grown", "a 20/20, b 20/20, failed 0/0, unreported 0/0, unledgered none, drained 0/0, dead 0/0, full 0/0")
	})
}

// S2: each step charges its copies; one without room writes nothing, and the volume's deletion gives
// everything back.
func TestExpandChargesLedger(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		s.opts.VolumeExpansion, s.opts.TTL = true, time.Minute
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		for name, full := range map[string]*metav1.CapacityReport{
			"bytes": sized(70), "slots": {DataBytes: 1 << 40, Slots: 88}, // 70 to the soft watermark
		} {
			report(t, s, "b", full)
			if _, err := expandTo(s, "v", 71); code(err) != codes.ResourceExhausted {
				t.Fatal(name, err)
			}
			complete(t, s, 65)
			wantLedgers(t, s, name, "a 65/65, b 65/65")
		}
		if _, err := expandTo(s, "v", 70); err != nil {
			t.Fatal("the last that fits:", err)
		}
		wantLedgers(t, s, "full", "a 70/70, b 70/70")
		if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		confirmListed(t, s, "a", "v")
		confirmListed(t, s, "b", "v")
		wantLedgers(t, s, "deleted", "a 0/0, b 0/0")
	})
}

// S3: another operation commits between a step's reads and its commit. v has 2 chunks on a and b, in
// zones of their own, is held at a, and grows by 10; c, in a third zone, holds nothing.
func TestExpandRaces(t *testing.T) {
	ctx := context.Background()
	charge := func(node string) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			if _, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "w", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: node}); err != nil {
				t.Fatal(err)
			}
			if got := chunkOf(t, s, "w", 0).ReplicaRefs[0].Node; got != node {
				t.Fatalf("w is on %s, not %s", got, node)
			}
		}
	}
	notOn := func(nodes ...string) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			for i, c := range complete(t, s, 12).Chunks[2:] {
				got := chunkNodes(c)
				if !slices.ContainsFunc(nodes, func(n string) bool { return !slices.Contains(got, n) }) {
					t.Fatalf("chunk %d on %v", i+2, got)
				}
			}
		}
	}
	whole := func(t *testing.T, s *Service) { complete(t, s, 12) }
	cases := []struct {
		name  string
		race  func(*testing.T, *Service)
		code  codes.Code
		gates uint64 // by which the replica gate moved, 0 if that does not matter
		check func(*testing.T, *Service)
	}{
		// Only the header changes.
		{"an unhold", func(t *testing.T, s *Service) {
			if r, err := s.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: "v", Node: "a"}); err != nil || !r.Applied {
				t.Fatal(r, err)
			}
		}, codes.OK, 1, func(t *testing.T, s *Service) {
			if v := complete(t, s, 12); v.Held {
				t.Fatal("the unhold is lost")
			}
		}},
		// Only the placement gate and its records change.
		{"a drain mark", func(t *testing.T, s *Service) { drainNode(t, s, "b", true) }, codes.OK, 1, notOn("b")},
		{"a label", func(t *testing.T, s *Service) {
			if err := relabel(s, "c", zoneRack("z1", "")); err != nil {
				t.Fatal(err)
			}
		}, codes.OK, 1, notOn("a", "c")},
		// Only the replica gate and a prefix chunk change.
		{"an ISR change", func(t *testing.T, s *Service) {
			v := getVolume(t, s, "v")
			r, err := s.ChangeIsr(ctx, &metav1.ChangeIsrRequest{Volume: "v", Epoch: v.Epoch, Changes: []*metav1.IsrChange{isrChange(0, v.Chunks[0].IsrVer, "a")}})
			if err != nil || !r.Applied {
				t.Fatal(r, err)
			}
		}, codes.OK, 2, func(t *testing.T, s *Service) {
			if isr := chunkISR(complete(t, s, 12).Chunks[0]); !slices.Equal(isr, []string{"a"}) {
				t.Fatal("chunk 0 has the ISR", isr)
			}
		}},
		{"a move", func(t *testing.T, s *Service) {
			if r, err := moveChunk(ctx, s, "v", 0, "b", "c"); err != nil || !r.Applied {
				t.Fatal(r, err)
			}
		}, codes.OK, 2, func(t *testing.T, s *Service) {
			if to := complete(t, s, 12).Chunks[0].MovingToRef.GetNode(); to != "c" {
				t.Fatal("chunk 0 moves to", to)
			}
		}},
		{"an attach", func(t *testing.T, s *Service) {
			if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "c"}); err != nil {
				t.Fatal(err)
			}
		}, codes.OK, 2, func(t *testing.T, s *Service) {
			if v := complete(t, s, 12); v.Target != "c" || v.Epoch != v.FirstEpoch+2 {
				t.Fatal("the attach is lost:", v.Target, v.Epoch, v.FirstEpoch)
			}
		}},
		// Only the mode changes.
		{"the identity mode", func(t *testing.T, s *Service) {
			b, err := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeLegacy, Generation: 2})
			if err != nil {
				t.Fatal(err)
			}
			writeTestOps(t, s.kv, kv.Op{Key: identityModeKey(), Value: b})
		}, codes.FailedPrecondition, 0, func(t *testing.T, s *Service) {
			activateIdentityStore(t, s.kv)
			complete(t, s, 2)
		}},
		// Only one node's ledger changes: the audit finds a charge that is lost.
		{"a charge on a", charge("a"), codes.OK, 1, whole},
		{"a charge on b", charge("b"), codes.OK, 1, whole},
		{"a charge on c", charge("c"), codes.OK, 1, whole},
		{"a deletion", func(t *testing.T, s *Service) {
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
				t.Fatal(err)
			}
		}, codes.NotFound, 0, func(t *testing.T, s *Service) {
			if left, err := s.kv.List(ctx, chunkPrefix("v")); err != nil || len(left) != 0 {
				t.Fatal("chunks of a deleted volume:", left, err)
			}
			audit(t, s, "deleted")
		}},
		{"a larger growth", func(t *testing.T, s *Service) {
			if _, err := expandTo(s, "v", 20); err != nil {
				t.Fatal(err)
			}
		}, codes.OK, 1, func(t *testing.T, s *Service) {
			if runs := operations(t, complete(t, s, 20), 2); !slices.Equal(runs, []int{18}) {
				t.Fatal("chunks by operation:", runs)
			}
		}},
		{"a smaller growth", func(t *testing.T, s *Service) {
			if _, err := expandTo(s, "v", 5); err != nil {
				t.Fatal(err)
			}
		}, codes.OK, 2, func(t *testing.T, s *Service) {
			if runs := operations(t, complete(t, s, 12), 2); !slices.Equal(runs, []int{3, 7}) {
				t.Fatal("chunks by operation:", runs)
			}
		}},
	}
	backends(t, func(t *testing.T, store kv.KV) {
		for _, x := range cases {
			t.Run(x.name, func(t *testing.T) {
				s := expandable(t, wiped(t, store))
				addLabelled(t, s, "a", zoneRack("z1", ""))
				addLabelled(t, s, "b", zoneRack("z2", ""))
				createIn(t, s, "v", "zone", "strict", 2, 2)
				addLabelled(t, s, "c", zoneRack("z3", ""))
				if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "a"}); err != nil {
					t.Fatal(err)
				}
				gate, attempts := gateOf(t, s, "v"), 0
				s.kv = stepsOf(store, "v", func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
					attempts = n
					if n == 1 {
						for _, node := range []string{"a", "b", "c"} {
							if !slices.ContainsFunc(ops, func(o kv.Op) bool { return o.Key == capacityKey(node) }) {
								t.Errorf("the step uses no %s: the race shows nothing", node)
							}
						}
						x.race(t, New(store, s.opts))
					}
					ok, err := store.Txn(ctx, cmps, ops)
					if n == 1 && ok {
						t.Error("a step committed over the race")
					}
					return ok, err
				})
				_, err := expandTo(s, "v", 12)
				if attempts == 0 || code(err) != x.code {
					t.Fatalf("%d attempts: %v", attempts, err)
				}
				x.check(t, s)
				if x.gates > 0 {
					if g := gateOf(t, s, "v"); g != gate+x.gates {
						t.Fatalf("replica gate %d, was %d, want %d more", g, gate, x.gates)
					}
				}
			})
		}
	})
}

// S3: the tombstone names the nodes that hold only copies of committed steps.
func TestExpandRacesADeletionBetweenSteps(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := expandable(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 2, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, s, "c")
		s.kv = stepsOf(store, "v", func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
			if n == 2 {
				if _, err := New(store, s.opts).DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
					t.Fatal(err)
				}
			}
			return store.Txn(context.Background(), cmps, ops)
		})
		if _, err := expandTo(s, "v", 100); code(err) != codes.NotFound {
			t.Fatal(err)
		}
		if root, nodes := tombstoneState(t, s, "v"); root == nil || !slices.Equal(nodes, []string{"a", "b", "c"}) {
			t.Fatal(root, nodes)
		}
		audit(t, s, "deleted")
		for _, n := range []string{"a", "b", "c"} {
			confirmListed(t, s, n, "v")
		}
		wantLedgers(t, s, "confirmed", "a 0/0, b 0/0, c 0/0")
	})
}

// Point 34: a volume of the name that is created during a request is not the one it grows.
func TestExpandRacesARecreation(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		for _, x := range []struct {
			name string
			want uint64
			at   int  // the step that the recreation races
			late bool // it comes after that step's commit
		}{
			{"before the first commit", 100, 1, false},
			{"between two steps", 100, 1, true},
			{"before the second commit", 100, 2, false},
			{"after the last step", 60, 1, true},
		} {
			t.Run(x.name, func(t *testing.T) {
				s := expandable(t, wiped(t, store))
				addNodes(t, s, "a", "b")
				if _, err := create(s, "v", 2, 2, 1); err != nil {
					t.Fatal(err)
				}
				var before map[string]string
				recreate := func() {
					o := New(store, s.opts)
					if _, err := o.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
						t.Fatal(err)
					}
					confirmListed(t, o, "a", "v")
					confirmListed(t, o, "b", "v")
					if _, err := create(o, "v", 2, 2, 1); err != nil {
						t.Fatal(err)
					}
					before = dump(t, store)
				}
				s.kv = stepsOf(store, "v", func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
					if n == x.at && !x.late {
						recreate()
					}
					ok, err := store.Txn(context.Background(), cmps, ops)
					if n == x.at && x.late {
						recreate()
					}
					return ok, err
				})
				if _, err := expandTo(s, "v", x.want); code(err) != codes.Aborted || !strings.Contains(err.Error(), "created again") {
					t.Fatal(err)
				}
				if before == nil || !reflect.DeepEqual(before, dump(t, store)) {
					t.Fatal("the request changed the later volume")
				}
				complete(t, s, 2)
			})
		}
	})
}

// Point 34: nor is it answered as the volume that was large enough.
func TestExpandAnswersNoLaterVolume(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := expandable(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 4, 2, 1); err != nil {
			t.Fatal(err)
		}
		during(t, store, volumeKey("v"), func() {
			if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
				t.Fatal(err)
			}
			confirmListed(t, s, "a", "v")
			confirmListed(t, s, "b", "v")
			if _, err := create(s, "v", 2, 2, 1); err != nil {
				t.Fatal(err)
			}
		})
		if v, err := expandTo(s, "v", 4); code(err) != codes.Aborted {
			t.Fatal(v.GetSizeBytes(), err)
		}
		ran(t, store)
	})
}

// A node that fills up after the placement is not charged over its room: the step places again.
func TestExpandRoomGoneBeforeTheCharge(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := expandable(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		store.prefix = prefix + "drain/" // the last list of the nodes
		before := map[string]string{}
		hook := func() {
			report(t, s, "b", sized(2))
			before = dump(t, store.KV)
		}
		store.hook.Store(&hook)
		if _, err := expandTo(s, "v", 4); code(err) != codes.ResourceExhausted {
			t.Fatal(err)
		}
		if ran(t, store); !reflect.DeepEqual(before, dump(t, store)) {
			t.Fatal("a refused growth wrote something")
		}
	})
}

// A drain mark that lands after the nodes were read is not missed: the gate is read before them.
func TestExpandMarkAfterTheNodesAreRead(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := expandable(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, s, "c")
		store.prefix = prefix + "drain/" // the last list of the nodes
		hook := func() { drainNode(t, New(store.KV, s.opts), "c", true) }
		store.hook.Store(&hook)
		if _, err := expandTo(s, "v", 6); err != nil {
			t.Fatal(err)
		}
		ran(t, store)
		for i, c := range getVolume(t, s, "v").Chunks {
			if slices.Contains(chunkNodes(c), "c") {
				t.Fatalf("chunk %d on the draining node: %v", i, chunkNodes(c))
			}
		}
	})
}

// S3: requests at the same time converge on the largest size.
func TestExpandConcurrently(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		s.opts.VolumeExpansion, s.opts.TTL = true, time.Minute
		addNodes(t, s, "a", "b", "c")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, chunks := range []uint64{40, 90, 130, 130} {
			wg.Go(func() {
				if v, err := expandTo(s, "v", chunks); err != nil || v.SizeBytes < chunks*mib {
					t.Errorf("%d: %d, %v", chunks, v.GetSizeBytes(), err)
				}
			})
		}
		wg.Wait()
		complete(t, s, 130)
	})
}

// Points 3, 32: a grant that is being read when a step commits does not finish over it. A proof states
// the size that its grant was read at.
func TestExpandEndsAnOpenGrant(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, token, vol, _ := grantFixture(t, store)
		s.opts.VolumeExpansion = true
		if p := finishGrant(t, s, "a", openGrant(t, s, token, vol, "a", []uint32{0})); p.SizeBytes != mib || p.ChunkBytes != mib {
			t.Fatalf("%d bytes in chunks of %d before the growth", p.SizeBytes, p.ChunkBytes)
		}
		open := openGrant(t, s, token, vol, "a", []uint32{0})
		ctx := identityIO("a")
		if _, err := s.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant}); err != nil {
			t.Fatal(err)
		}
		if _, err := expandTo(s, "g", 3); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: open.Grant, RequestDigest: open.RequestDigest}); code(err) != codes.Aborted || !strings.Contains(err.Error(), "grant authority changed") {
			t.Fatal(err)
		}
		if p := finishGrant(t, s, "a", openGrant(t, s, token, getVolume(t, s, "g"), "a", []uint32{0})); p.SizeBytes != 3*mib || p.ChunkBytes != mib {
			t.Fatalf("%d bytes in chunks of %d after the growth", p.SizeBytes, p.ChunkBytes)
		}
	})
}

// S3, S8: whatever ends a request, the step committed before it stays, and the next request goes on.
func TestExpandFaults(t *testing.T) {
	for name, want := range map[string]codes.Code{"lost races": codes.Aborted, "an error": codes.Unavailable, "a cancelled call": codes.Canceled} {
		t.Run(name, func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				s := expandable(t, store)
				addNodes(t, s, "a", "b")
				if _, err := create(s, "v", 1, 2, 1); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				attempts := 0
				s.kv = stepsOf(store, "v", func(n int, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
					attempts = n
					switch {
					case n == 1:
						ok, err := store.Txn(context.Background(), cmps, ops)
						if name == "a cancelled call" {
							cancel()
						}
						return ok, err
					case name == "an error":
						return false, errors.New("no etcd")
					}
					return false, nil
				})
				_, err := s.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: "v", SizeBytes: 100 * mib})
				if code(err) != want {
					t.Fatal(err)
				}
				if name == "lost races" && attempts != 1+retries {
					t.Fatalf("%d attempts", attempts)
				}
				s.kv = store
				complete(t, s, 65)
				if _, err := expandTo(s, "v", 100); err != nil {
					t.Fatal(err)
				}
				complete(t, s, 100)
			})
		})
	}
}

// Point 4: the largest step is one transaction that etcd takes; with more nodes, fewer chunks.
func TestExpandStepBounds(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		s.opts.VolumeExpansion, s.opts.TTL = true, time.Minute
		name := func(i int) string { return fmt.Sprintf("a-node-with-a-rather-long-name-%03d", i) }
		for i := range 54 {
			addNodes(t, s, name(i))
		}
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		bounds := &txnBoundsKV{KV: s.kv}
		s.kv = bounds
		if _, err := expandTo(s, "v", 65); err != nil {
			t.Fatal(err)
		}
		// 64 chunks, the header, the gate and 54 ledgers.
		if ops := bounds.maxOps.Load(); ops != kv.MaxTxnOps {
			t.Fatalf("%d writes", ops)
		}
		if runs := operations(t, complete(t, s, 65), 1); !slices.Equal(runs, []int{64}) {
			t.Fatal("chunks by operation:", runs)
		}
		// These hold nothing, so the first chunks go to two new nodes each.
		for i := range 80 {
			addNodes(t, s, name(54+i))
		}
		if _, err := expandTo(s, "v", 129); err != nil {
			t.Fatal(err)
		}
		if runs := operations(t, complete(t, s, 129), 65); len(runs) < 2 || runs[0] != 39 {
			t.Fatal("chunks by operation:", runs)
		}
		if ops := bounds.maxOps.Load(); ops > kv.MaxTxnOps {
			t.Fatalf("%d writes", ops)
		}
	})
}

// Point 4: the step is the longest prefix that fits in bytes too.
func TestStepThatFits(t *testing.T) {
	operation := strings.Repeat("ab", 16)
	node := func(i int) string { return fmt.Sprintf("%s%03d", strings.Repeat("n", 125), i) }
	placed := make([][]domain.ReplicaRef, growStep)
	for i := range placed {
		for j := range 5 {
			placed[i] = append(placed[i], domain.ReplicaRef{Node: node((5*i + j) % 54), DeviceUUID: testStoreUUID("x")})
		}
	}
	volume := strings.Repeat("v", 128)
	cmps := make([]kv.Cmp, 4)
	ops := []kv.Op{{Key: volumeKey(volume), Value: bytes.Repeat([]byte("h"), domain.MaxIdentityHeaderBytes)}, {Key: replicaGateKey(volume)}}
	fits := func(maxBytes int) (int, error) {
		chunks, writes, err := stepThatFits(volume, 7, placed, operation, cmps, ops, maxBytes)
		if len(chunks) != len(writes) || len(writes) > 0 && writes[len(writes)-1].Key != chunkKey(volume, uint32(6+len(writes))) {
			t.Fatalf("%d chunks, %d writes", len(chunks), len(writes))
		}
		return len(chunks), err
	}
	// The longest ids, the largest header and 5 replicas: the count is the bound, not the bytes.
	if n, err := fits(kv.IdentityTxnMaxBytes); err != nil || n != growStep {
		t.Fatal(n, err)
	}
	_, writes, err := stepThatFits(volume, 7, placed[:2], operation, cmps, ops, 0)
	if err != nil {
		t.Fatal(err)
	}
	two := kv.TxnBytes(cmps, append(slices.Clone(ops), writes...))
	for i := range 10 {
		b, err := domain.EncodeLedger(domain.Ledger{Charge: domain.Charge{Bytes: math.MaxUint64, Slots: math.MaxUint64}})
		if err != nil {
			t.Fatal(err)
		}
		two += kv.TxnBytes([]kv.Cmp{{Key: capacityKey(node(i))}}, []kv.Op{{Key: capacityKey(node(i)), Value: b}})
	}
	for maxBytes, want := range map[int]int{two: 2, two - 1: 1} {
		if n, err := fits(maxBytes); err != nil || n != want {
			t.Fatalf("%d bytes: %d chunks, %v", maxBytes, n, err)
		}
	}
	if n, err := fits(1); code(err) != codes.Internal || n != 0 {
		t.Fatal(n, err)
	}
}
