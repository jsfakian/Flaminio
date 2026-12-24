package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

// leaveFailed leaves the node as one that failed and is away, which ForgetNode requires. It writes
// the records alone, not the placement gate: whatever the gate stops is then ForgetNode's doing.
func leaveFailed(t *testing.T, s *Service, node string) {
	t.Helper()
	st, _ := domain.AbsentNodeState().Fail(1, "gone", "test")
	b, err := domain.EncodeNodeState(st)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: nodeStateKey(node), Value: b}, kv.Op{Key: aliveKey(node), Delete: true})
}

func forget(t *testing.T, s *Service, node string) *metav1.ForgetNodeResponse {
	t.Helper()
	leaveFailed(t, s, node)
	r, err := s.ForgetNode(context.Background(), &metav1.ForgetNodeRequest{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// forgetAfter has the next read of a key by the call under test followed by a ForgetNode.
func forgetAfter(t *testing.T, s *Service, store *interleaveKV, key, node string) *metav1.ForgetNodeResponse {
	var r metav1.ForgetNodeResponse
	hook := func() {
		live, alive, err := s.kv.Get(context.Background(), aliveKey(node))
		if err != nil {
			t.Error(err)
		}
		leaveFailed(t, s, node)
		got, err := s.ForgetNode(context.Background(), &metav1.ForgetNodeRequest{Node: node})
		if err != nil {
			t.Error(err)
			return
		}
		r.Releases, r.FenceHolds, r.Tombstones = got.Releases, got.FenceHolds, got.Tombstones
		// The liveness as the call under test would find it, so that only the mark refuses.
		if alive {
			writeTestOps(t, s.kv, kv.Op{Key: aliveKey(node), Value: live.Value})
		}
	}
	store.key = key
	store.hook.Store(&hook)
	t.Cleanup(func() {
		if store.hook.Load() != nil {
			t.Error("the node was not forgotten during the call")
		}
	})
	return &r
}

func adminContext() context.Context {
	return context.WithValue(context.Background(), identityKey{}, pki.Identity{TrustDomain: "lab", Admin: "ops"})
}

func chunkOf(t *testing.T, s *Service, volume string, i uint32) domain.IdentityChunk {
	t.Helper()
	e, ok, err := s.kv.Get(context.Background(), chunkKey(volume, i))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	c, err := domain.DecodeIdentityChunk(e.Value, 5)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func editChunk(t *testing.T, s *Service, volume string, i uint32, edit func(*domain.IdentityChunk)) {
	t.Helper()
	c := chunkOf(t, s, volume, i)
	edit(&c)
	b, err := domain.EncodeIdentityChunk(c)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: chunkKey(volume, i), Value: b})
}

func headerOf(t *testing.T, s *Service, volume string) domain.IdentityHeader {
	t.Helper()
	h, _, err := s.readIdentityHeader(context.Background(), volume)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func fence(t *testing.T, s *Service, volume string, refs ...domain.ReplicaRef) {
	t.Helper()
	h := headerOf(t, s, volume)
	h.FencedRefs = domain.SortRefs(refs)
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: volumeKey(volume), Value: b})
}

// tombstoneState returns the volume's tombstone root, if there is one, and the nodes of its rows.
func tombstoneState(t *testing.T, s *Service, volume string) (*domain.TombstoneRoot, []string) {
	t.Helper()
	ctx := context.Background()
	e, ok, err := s.kv.Get(ctx, tombstoneKey(volume))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.kv.List(ctx, prefix+"tombstone-refs/"+volume+"/")
	if err != nil {
		t.Fatal(err)
	}
	index, err := s.kv.List(ctx, prefix+"tombstone-index/")
	if err != nil {
		t.Fatal(err)
	}
	var nodes, indexed []string
	for _, r := range rows {
		_, _, node, _, _ := parseTombstoneRefKey(r.Key)
		nodes = append(nodes, node)
	}
	for _, r := range index {
		if node, _, vol, _, _ := parseTombstoneIndexKeyParts(r.Key); vol == volume {
			indexed = append(indexed, node)
		}
	}
	if !slices.Equal(nodes, indexed) {
		t.Fatalf("rows of %v, index of %v", nodes, indexed)
	}
	if !ok {
		return nil, nodes
	}
	root := enrolledRoot(t, e.Value)
	return &root, nodes
}

func moveRequest(t *testing.T, s *Service, from, to string) *metav1.MoveReplicaRequest {
	t.Helper()
	h, c := headerOf(t, s, "v"), chunkOf(t, s, "v", 0)
	return &metav1.MoveReplicaRequest{
		Volume: "v", FirstEpoch: h.FirstEpoch, ExpectedVer: c.ISRVer, FromRef: refsOfNodes(from)[0], ToRef: refsOfNodes(to)[0],
		ExpectedStoreGeneration: nodeOf(t, s, to).StoreGeneration, Operation: bytes16(9),
	}
}

// moveStep is the target's next step of chunk 0's move or replacement: add, join, drop.
func moveStep(t *testing.T, s *Service) *metav1.ChangeIsrRequest {
	t.Helper()
	c := chunkOf(t, s, "v", 0)
	from, to := *c.MovingFromRef, *c.MovingToRef
	ch := &metav1.IsrChange{ExpectedVer: c.ISRVer, NewIsrRefs: refsPB(c.ISRRefs), ExpectedMoveOperation: mustHex(c.MoveOperation)}
	without := func(refs []domain.ReplicaRef) []*metav1.ReplicaRef {
		return refsPB(slices.DeleteFunc(refs, func(r domain.ReplicaRef) bool { return r == from }))
	}
	switch {
	case !slices.Contains(c.ReplicaRefs, to):
		ch.ChangeReplicas, ch.NewReplicaRefs = true, append(refsPB(c.ReplicaRefs), refPB(to))
	case !slices.Contains(c.ISRRefs, to):
		ch.NewIsrRefs = append(ch.NewIsrRefs, refPB(to))
	default:
		ch.ChangeReplicas, ch.NewReplicaRefs, ch.NewIsrRefs = true, without(c.ReplicaRefs), without(c.ISRRefs)
	}
	return &metav1.ChangeIsrRequest{Volume: "v", Epoch: headerOf(t, s, "v").Epoch, Changes: []*metav1.IsrChange{ch}}
}

func applyStep(t *testing.T, s *Service, r *metav1.ChangeIsrRequest) {
	t.Helper()
	if a, err := s.ChangeIsr(context.Background(), r); err != nil || !a.Applied {
		t.Fatalf("step: %v %v", a, err)
	}
}

func requestReplacement(t *testing.T, s *Service) *metav1.ReplaceReplicaStoreRequest {
	t.Helper()
	h, c := headerOf(t, s, "v"), chunkOf(t, s, "v", 0)
	return &metav1.ReplaceReplicaStoreRequest{
		Volume: "v", FirstEpoch: h.FirstEpoch, Epoch: h.Epoch, ExpectedVer: c.ISRVer, OldRef: refsOfNodes("b")[0],
		NewRef: &metav1.ReplicaRef{Node: "b", DeviceUuid: altUUID("b")}, ExpectedStoreGeneration: 2, Operation: bytes16(8),
	}
}

// loseStore leaves node b's store out of chunk 0's ISR, and registers b with another one.
func loseStore(t *testing.T, s *Service) {
	t.Helper()
	editChunk(t, s, "v", 0, func(c *domain.IdentityChunk) { c.ISRRefs = testIdentityRefs([]string{"a"}) })
	if _, err := s.RegisterNode(identityIO("b"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Address: "b:7410", StoreUuid: altUUID("b")}}); err != nil {
		t.Fatal(err)
	}
	heartbeatStore(t, s, "b")
}

// S19: after the mark, each call that would bring the node back, or that the node itself makes, is
// refused, and its store lifetime stays.
func TestForgetNodeRefusals(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		for node, want := range map[string]codes.Code{"": codes.InvalidArgument, "x/y": codes.InvalidArgument, "nobody": codes.NotFound} {
			if _, err := s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: node}); code(err) != want {
				t.Fatalf("forget %q: %v", node, err)
			}
		}
		if _, ok, _ := store.Get(ctx, forgottenKey); ok {
			t.Fatal("a refused call marked something")
		}
		// d first, so that the mark holds more than one.
		forget(t, s, "d")
		life, _, _ := store.Get(ctx, storeLifetimeKey("b"))
		records := captureLog(t)
		forget(t, s, "b")
		e, _, err := store.Get(ctx, forgottenKey)
		if err != nil || string(e.Value) != `{"nodes":["b","d"]}` {
			t.Fatalf("mark: %s %v", e.Value, err)
		}
		logged := 0
		for _, r := range records() {
			if r["msg"] == "node forgotten" && r["node"] == "b" && r["caller"] == "unauthenticated" {
				logged++
			}
		}
		if logged != 1 {
			t.Fatalf("log: %v", records())
		}

		io, ref := identityIO("b"), refsOfNodes("b")[0]
		node := &metav1.Node{Id: "b", Address: "b:7410", StoreUuid: ref.DeviceUuid}
		for name, call := range map[string]func() error{
			"register, nothing changed": func() error { _, err := s.RegisterNode(io, &metav1.RegisterNodeRequest{Node: node}); return err },
			"register, another address": func() error {
				_, err := s.RegisterNode(io, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Address: "new:1", StoreUuid: ref.DeviceUuid}})
				return err
			},
			"register, another store": func() error {
				_, err := s.RegisterNode(io, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Address: "b:7410", StoreUuid: altUUID("b")}})
				return err
			},
			"labels": func() error {
				_, err := s.RegisterNode(identityAgent("b"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Labels: map[string]string{"x": "y"}}})
				return err
			},
			"heartbeat": func() error {
				_, err := s.NodeHeartbeat(io, &metav1.NodeHeartbeatRequest{Node: "b", StoreUuid: ref.DeviceUuid, StoreGeneration: 1})
				return err
			},
			"undrain": func() error { _, err := s.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "b"}); return err },
			"list releases": func() error {
				_, err := s.ListReleases(io, &metav1.ListReleasesRequest{Ref: ref, ObservedStoreGeneration: 1})
				return err
			},
			"confirm a release": func() error {
				_, err := s.ConfirmRelease(io, &metav1.ConfirmReleaseRequest{Volume: "v", Ref: ref, ObservedStoreGeneration: 1,
					FirstEpoch: headerOf(t, s, "v").FirstEpoch, Chunks: []*metav1.ChunkRelease{{Revision: 1}}})
				return err
			},
			"list tombstones": func() error {
				_, err := s.ListTombstones(io, &metav1.ListTombstonesRequest{Ref: ref, ObservedStoreGeneration: 1})
				return err
			},
			"confirm a deletion": func() error {
				_, err := s.ConfirmDeletion(io, &metav1.ConfirmDeletionRequest{Volume: "w", Ref: ref, ObservedStoreGeneration: 1, DeletionOperation: bytes16(1)})
				return err
			},
			"list maintenance":  func() error { _, err := s.ListMaintenance(io, &metav1.ListMaintenanceRequest{Node: "b"}); return err },
			"start maintenance": func() error { _, err := startMaintenance(s, "v", "b"); return err },
			"end maintenance": func() error {
				_, err := s.EndMaintenance(io, &metav1.EndMaintenanceRequest{Volume: "v", Node: "b", Epoch: 1})
				return err
			},
			"maintenance attach": func() error {
				_, err := s.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: "v", Node: "b"})
				return err
			},
		} {
			if err := call(); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `"b" is forgotten`) {
				t.Errorf("%s: %v", name, err)
			}
		}
		// The drain passes over such a destination.
		_, err = s.MoveReplica(ctx, moveRequest(t, s, "a", "d"))
		if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), domain.DestinationRefusal+`"d" is forgotten`) {
			t.Errorf("move to it: %v", err)
		}
		if after, _, _ := store.Get(ctx, storeLifetimeKey("b")); after.Rev != life.Rev || life.Rev == 0 {
			t.Error("the store lifetime changed")
		}
		if v, err := create(s, "new", 3, 2, 1); err != nil {
			t.Error(err)
		} else {
			for _, c := range v.Chunks {
				if nodes := chunkNodes(c); slices.Contains(nodes, "b") || slices.Contains(nodes, "d") {
					t.Errorf("placed on %v", nodes)
				}
			}
		}
		// Administrators still read, and end a hold that the node left.
		admin := adminContext()
		if _, err := s.ListReleases(admin, &metav1.ListReleasesRequest{Ref: ref}); err != nil {
			t.Error(err)
		}
		if _, err := s.ListTombstones(admin, &metav1.ListTombstonesRequest{Ref: ref}); err != nil {
			t.Error(err)
		}
		if _, err := s.ListMaintenance(admin, &metav1.ListMaintenanceRequest{Node: "b"}); err != nil {
			t.Error(err)
		}
		if _, err := s.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: "v", Node: "b"}); err != nil {
			t.Error(err)
		}
		// Its replica is moved off, and leaves no release; any other source's is one.
		carryOut(t, s, "v", "b", "c")
		if got := chunkOf(t, s, "v", 0).ReleasedRefs; len(got) != 0 {
			t.Errorf("a drop released %v", got)
		}
		carryOut(t, s, "v", "c", "e")
		if got := chunkOf(t, s, "v", 0).ReleasedRefs; !slices.Equal(got, testIdentityRefs([]string{"c"})) {
			t.Errorf("a drop off a node not forgotten released %v", got)
		}
	})
}

// S19: no replacement starts on the node, and one recorded before the mark releases no store of it.
func TestForgetNodeAndStoreReplacement(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		loseStore(t, s)
		editChunk(t, s, "v", 0, func(c *domain.IdentityChunk) {
			c.ReleasedRefs = []domain.ReplicaRef{{Node: "b", DeviceUUID: testStoreUUID("b-older")}}
		})
		if r, err := s.ReplaceReplicaStore(ctx, requestReplacement(t, s)); err != nil || !r.Applied {
			t.Fatalf("replacement: %v %v", r, err)
		}
		if r := forget(t, s, "b"); r.Releases != 1 {
			t.Fatalf("forgotten: %v", r)
		}
		for range 3 {
			applyStep(t, s, moveStep(t, s))
		}
		if c := chunkOf(t, s, "v", 0); len(c.ReleasedRefs) != 0 || c.MovingToRef != nil {
			t.Fatalf("after the replacement: %+v", c)
		}

		s = releaseFixture(t, kv.NewMem(nil))
		loseStore(t, s)
		forget(t, s, "b")
		r, err := s.ReplaceReplicaStore(ctx, requestReplacement(t, s))
		if err != nil || r.Applied || !strings.Contains(r.Reason, "is forgotten") {
			t.Fatalf("replacement on a forgotten node: %v %v", r, err)
		}
	})
}

// S19: forgetting a node whose drain runs leaves the drain's generation valid.
func TestForgetKeepsARunningDrain(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		d, err := s.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "b", Draining: true})
		if err != nil {
			t.Fatal(err)
		}
		forget(t, s, "b")
		if r, err := s.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "b", Generation: d.Generation}); err != nil || r.PlacementChunks != 1 {
			t.Fatalf("the running drain: %v %v", r, err)
		}
		if again, err := s.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "b", Draining: true}); err != nil || again.Generation != d.Generation {
			t.Fatalf("drain again: %v %v", again, err)
		}
	})
}

// S19: every release and fence hold of any store of the node goes, in batches, and nothing else.
func TestForgetNodeClearsReleasesAndFenceHolds(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		if _, err := create(s, "big", 70, 1, 1); err != nil {
			t.Fatal(err)
		}
		b := testIdentityRefs([]string{"b"})[0]
		older, c := domain.ReplicaRef{Node: "b", DeviceUUID: altUUID("b")}, testIdentityRefs([]string{"c"})[0]
		for i := range uint32(70) {
			editChunk(t, s, "big", i, func(ch *domain.IdentityChunk) { ch.ReleasedRefs = domain.SortRefs([]domain.ReplicaRef{b, older}) })
		}
		editChunk(t, s, "v", 0, func(ch *domain.IdentityChunk) {
			ch.ReplicaRefs, ch.ISRRefs = testIdentityRefs([]string{"a"}), testIdentityRefs([]string{"a"})
			ch.ReleasedRefs = domain.SortRefs([]domain.ReplicaRef{b, c})
		})
		fence(t, s, "big", b, older, c)
		version := chunkOf(t, s, "v", 0).ISRVer
		// Chunks being created or deleted are not touched, nor is the node bb.
		plantCreatingHeader(t, store, "making", 1, 1, []string{"b"})
		writeTestOps(t, store, kv.Op{Key: nodeKey("bb"), Value: []byte(`{"address":"bb:1"}`)})

		r := forget(t, s, "b")
		if r.Releases != 141 || r.FenceHolds != 2 || r.Tombstones != 0 || !slices.Equal(r.Pending, []string{"making"}) {
			t.Fatalf("cleared: %v", r)
		}
		for i := range uint32(70) {
			if got := chunkOf(t, s, "big", i).ReleasedRefs; len(got) != 0 {
				t.Fatalf("chunk %d still releases %v", i, got)
			}
		}
		if ch := chunkOf(t, s, "v", 0); !slices.Equal(ch.ReleasedRefs, []domain.ReplicaRef{c}) || ch.ISRVer != version {
			t.Fatalf("v's chunk: %+v", ch)
		}
		if got := headerOf(t, s, "big").FencedRefs; !slices.Equal(got, []domain.ReplicaRef{c}) {
			t.Fatalf("fence holders: %v", got)
		}
		if r := forget(t, s, "b"); r.Releases != 0 || r.FenceHolds != 0 || r.Tombstones != 0 || len(r.Pending) != 1 {
			t.Fatalf("a second run: %v", r)
		}
		// One admitted after the mark cannot name the node.
		ge, _, _ := store.Get(ctx, placementGateKey)
		plantCreatingHeader(t, store, "late", ge.Rev, 1, []string{"a"})
		if r := forget(t, s, "b"); !slices.Equal(r.Pending, []string{"making"}) {
			t.Fatalf("pending: %v", r.Pending)
		}
		// The release slot is free again: this move and the next are not at the bound.
		if r, err := moveChunk(ctx, s, "v", 0, "a", "e"); err != nil || !r.Applied {
			t.Fatalf("move with the slot freed: %v %v", r, err)
		}
	})
}

// S19: the node leaves each tombstone; one with no store pending goes, and its id is free.
func TestForgetNodeClearsTombstones(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		deleted := func(id string) {
			t.Helper()
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id}); err != nil {
				t.Fatal(id, err)
			}
		}
		on := func(id string, nodes ...string) {
			t.Helper()
			if _, err := create(s, id, 2, 1, 1); err != nil {
				t.Fatal(err)
			}
			for i := range uint32(2) {
				editChunk(t, s, id, i, func(c *domain.IdentityChunk) {
					c.ReplicaRefs, c.ISRRefs = testIdentityRefs(nodes[:1]), testIdentityRefs(nodes[:1])
					c.ReleasedRefs = testIdentityRefs(nodes[1:])
				})
			}
		}
		on("only", "b")
		on("both", "c", "b")
		on("confirmed", "c", "b")
		on("after", "b")
		on("fenced", "c")
		fence(t, s, "fenced", testIdentityRefs([]string{"b", "d"})...)
		deleted("only")
		deleted("both")
		deleted("confirmed")
		confirmListed(t, s, "c", "confirmed")

		if r := forget(t, s, "b"); r.Tombstones != 3 || r.Releases != 0 {
			t.Fatalf("cleared: %v", r)
		}
		for _, id := range []string{"only", "confirmed"} {
			if root, rows := tombstoneState(t, s, id); root != nil || rows != nil {
				t.Fatalf("%s: %+v, rows of %v", id, root, rows)
			}
		}
		root, rows := tombstoneState(t, s, "both")
		if root == nil || root.RefCount != 1 || root.PendingCount != 1 || root.Phase != domain.TombstonePending || !slices.Equal(rows, []string{"c"}) {
			t.Fatalf("both: %+v, rows of %v", root, rows)
		}
		confirmListed(t, s, "c", "both")
		if root, _ := tombstoneState(t, s, "both"); root != nil {
			t.Fatalf("both, confirmed: %+v", root)
		}
		// Deleted after the mark.
		deleted("after")
		if root, rows := tombstoneState(t, s, "after"); root != nil || rows != nil {
			t.Fatalf("after: %+v, rows of %v", root, rows)
		}
		deleted("fenced")
		if root, rows := tombstoneState(t, s, "fenced"); root == nil || root.PendingCount != 2 || !slices.Equal(rows, []string{"c", "d"}) {
			t.Fatalf("fenced: %+v, rows of %v", root, rows)
		}
		for _, id := range []string{"only", "both", "confirmed", "after"} {
			if _, err := create(s, id, 1, 1, 1); err != nil {
				t.Fatalf("%s created again: %v", id, err)
			}
		}
	})
}

// A run that stopped before the last step leaves a tombstone that no store is pending on: the next
// run removes it, and so does a deletion asked again.
func TestForgetNodeFinishesAnInterruptedRun(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		for id, finish := range map[string]func(){
			"x": func() { forget(t, s, "b") },
			"y": func() {
				if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "y"}); code(err) != codes.NotFound {
					t.Fatal(err)
				}
			},
		} {
			if _, err := create(s, id, 1, 1, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id}); err != nil {
				t.Fatal(err)
			}
			root, _ := tombstoneState(t, s, id)
			root.Phase, root.RefCount, root.PendingCount = domain.TombstoneDrained, 0, 0
			b, err := domain.EncodeTombstoneRoot(*root)
			if err != nil {
				t.Fatal(err)
			}
			ops := []kv.Op{{Key: tombstoneKey(id), Value: b}}
			for _, p := range []string{prefix + "tombstone-refs/", prefix + "tombstone-index/"} {
				entries, err := store.List(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					ops = append(ops, kv.Op{Key: e.Key, Delete: true})
				}
			}
			writeTestOps(t, store, ops...)
			finish()
			if root, _ := tombstoneState(t, s, id); root != nil {
				t.Fatalf("%s: %+v", id, root)
			}
		}
	})
}

// A root that enrollment quarantined does not say what it deletes: forgetting leaves it, and its id
// stays taken.
func TestForgetNodeLeavesAQuarantinedTombstone(t *testing.T) {
	ctx := context.Background()
	e := beginEnrollment(t, func(_ *Service, store kv.KV) {
		writeTestOps(t, store, kv.Op{Key: tombstoneKey("gone"), Value: []byte(`{"nodes":["a"]}`)})
	})
	e.enroll(t, "")
	activateIdentityStore(t, e.store)
	s, _ := keyedService(t, e.store)
	addNodes(t, s, "a")
	before, _, err := e.store.Get(ctx, tombstoneKey("gone"))
	if err != nil {
		t.Fatal(err)
	}
	if r := forget(t, s, "a"); r.Tombstones != 0 {
		t.Fatalf("cleared: %v", r)
	}
	after, ok, err := e.store.Get(ctx, tombstoneKey("gone"))
	if _, rows := tombstoneState(t, s, "gone"); err != nil || !ok || after.Rev != before.Rev || len(rows) != 1 {
		t.Fatalf("the quarantined tombstone changed: %v %v %v", ok, rows, err)
	}
}

// unlocate rewrites a chunk as enrollment leaves one whose stores it could not tell.
func unlocate(t *testing.T, s *Service, volume string, i uint32) {
	t.Helper()
	editChunk(t, s, volume, i, func(c *domain.IdentityChunk) {
		*c = domain.IdentityChunk{IdentitySchema: domain.IdentitySchema, IdentityState: domain.IdentityStateQuarantined,
			ReplicaRefs: []domain.ReplicaRef{}, ISRRefs: []domain.ReplicaRef{}, ISRVer: c.ISRVer}
	})
}

// keptTombstone fails unless the volume's tombstone is there with no store pending, and its id stays
// taken: after a deletion asked again and a node forgotten too.
func keptTombstone(t *testing.T, s *Service, volume, node string) {
	t.Helper()
	ctx := context.Background()
	for _, after := range []string{"the deletion", "a deletion asked again", "a node forgotten"} {
		switch after {
		case "a deletion asked again":
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: volume}); code(err) != codes.NotFound {
				t.Fatalf("%s: deleted again: %v", volume, err)
			}
		case "a node forgotten":
			forget(t, s, node)
		}
		if root, _ := tombstoneState(t, s, volume); root == nil || root.PendingCount != 0 || root.Phase != domain.TombstoneDrained {
			t.Fatalf("%s, after %s: %+v", volume, after, root)
		}
		if _, err := create(s, volume, 1, 1, 1); err == nil {
			t.Fatalf("%s, after %s: its id is free", volume, after)
		}
	}
}

// A volume with a chunk whose stores are not known keeps its id once deleted, whatever is confirmed
// or forgotten: a copy may be left. The stores that are known still delete theirs.
func TestDeleteVolumeWithCopiesNotLocated(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		damage := func(id string) {
			writeTestOps(t, store, kv.Op{Key: volumeKey(id), Value: []byte("not json")})
		}
		drop := func(id string, i uint32) {
			writeTestOps(t, store, kv.Op{Key: chunkKey(id, i), Delete: true})
		}
		for _, x := range []struct {
			id      string
			prepare func(id string)
			rows    []string
			finish  func(id string)
		}{
			{"none", func(id string) { unlocate(t, s, id, 0); unlocate(t, s, id, 1) }, nil, nil},
			{"mixed", func(id string) { unlocate(t, s, id, 0) }, []string{"c"}, func(id string) { confirmListed(t, s, "c", id) }},
			{"damaged", func(id string) { unlocate(t, s, id, 1); damage(id) }, []string{"c"}, func(id string) { confirmListed(t, s, "c", id) }},
			{"damaged-gap", func(id string) { drop(id, 0); damage(id) }, []string{"c"}, func(id string) { confirmListed(t, s, "c", id) }},
			{"damaged-empty", func(id string) { drop(id, 0); drop(id, 1); damage(id) }, nil, nil},
			// The last known store is on a node forgotten.
			{"mixed-forgotten", func(id string) { unlocate(t, s, id, 0) }, []string{"c"}, func(string) { forget(t, s, "c") }},
		} {
			if _, err := create(s, x.id, 2, 1, 1); err != nil {
				t.Fatal(err)
			}
			for i := range uint32(2) {
				editChunk(t, s, x.id, i, func(c *domain.IdentityChunk) {
					c.ReplicaRefs, c.ISRRefs = testIdentityRefs([]string{"c"}), testIdentityRefs([]string{"c"})
				})
			}
			x.prepare(x.id)
			if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: x.id}); err != nil {
				t.Fatal(x.id, err)
			}
			root, rows := tombstoneState(t, s, x.id)
			if root == nil || root.Quarantine != domain.TombstoneQuarantineUnlocated || !slices.Equal(rows, x.rows) {
				t.Fatalf("%s: %+v, rows of %v", x.id, root, rows)
			}
			if x.finish != nil {
				x.finish(x.id)
			}
			keptTombstone(t, s, x.id, "e")
		}
	})
}

// Tombstones written before the builders marked them. Enrollment's records tell which volume had a
// chunk whose stores were not known; a damaged volume's with no row is kept too.
func TestOldTombstonesWithCopiesNotLocated(t *testing.T) {
	ctx := context.Background()
	setUp := func(t *testing.T, correct int) (*Service, func(id string)) {
		e := beginEnrollment(t, func(_ *Service, store kv.KV) {
			seedLegacyVolume(t, store, "v", "a", 1)
			h, _, err := store.Get(ctx, volumeKey("v"))
			if err != nil {
				t.Fatal(err)
			}
			c, _, err := store.Get(ctx, chunkKey("v", 0))
			if err != nil {
				t.Fatal(err)
			}
			var raw map[string]any
			if err := json.Unmarshal(h.Value, &raw); err != nil {
				t.Fatal(err)
			}
			raw["size_bytes"] = 2 * mib
			b, _ := json.Marshal(raw)
			writeTestOps(t, store, kv.Op{Key: volumeKey("v"), Value: b}, kv.Op{Key: chunkKey("v", 1), Value: c.Value})
		})
		e.enroll(t, "needs review", kindChunk)
		items := e.items
		for i := range correct {
			e.items = items[slices.IndexFunc(items, func(it *metav1.InventoryItem) bool { return it.Kind == uint32(kindChunk) })+i:]
			e.correct(t, kindChunk, true, "")
		}
		activateIdentityStore(t, e.store)
		s, _ := keyedService(t, e.store)
		addNodes(t, s, "a", "b")
		initCapacity(t, s, true)
		return s, func(id string) {
			root, _ := tombstoneState(t, s, id)
			root.Quarantine = ""
			b, err := domain.EncodeTombstoneRoot(*root)
			if err != nil {
				t.Fatal(err)
			}
			writeTestOps(t, e.store, kv.Op{Key: tombstoneKey(id), Value: b})
		}
	}
	remove := func(t *testing.T, s *Service, id string) {
		t.Helper()
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id}); err != nil {
			t.Fatal(err)
		}
	}
	free := func(t *testing.T, s *Service, id string) {
		t.Helper()
		remove(t, s, id)
		for _, n := range []string{"a", "b"} {
			if tombstoned(t, s, n, id) {
				confirmListed(t, s, n, id)
			}
		}
		if root, _ := tombstoneState(t, s, id); root != nil {
			t.Fatalf("kept: %+v", root)
		}
	}
	t.Run("none located", func(t *testing.T) {
		s, unmark := setUp(t, 0)
		// The records before the volume's fill a page.
		for i := range kv.ScanKeysMaxLimit + 1 {
			writeTestOps(t, s.kv, kv.Op{Key: quarantineKey("00", fmt.Sprintf("%04d", i)), Value: []byte(`{"source_key":"` + volumeKey("x") + `"}`)})
		}
		remove(t, s, "v")
		unmark("v")
		logged := captureLog(t)
		keptTombstone(t, s, "v", "b")
		if !slices.ContainsFunc(logged(), func(r map[string]any) bool {
			return r["volume"] == "v" && strings.HasPrefix(r["msg"].(string), "tombstone kept")
		}) {
			t.Fatal("not logged")
		}
	})
	t.Run("one located, confirmed", func(t *testing.T) {
		s, unmark := setUp(t, 1)
		remove(t, s, "v")
		unmark("v")
		confirmListed(t, s, "a", "v")
		keptTombstone(t, s, "v", "b")
	})
	t.Run("one located, forgotten", func(t *testing.T) {
		s, unmark := setUp(t, 1)
		remove(t, s, "v")
		unmark("v")
		forget(t, s, "a")
		keptTombstone(t, s, "v", "b")
	})
	t.Run("another volume's chunk", func(t *testing.T) {
		s, _ := setUp(t, 0)
		writeTestOps(t, s.kv, kv.Op{Key: quarantineKey("0f", "0e"), Value: []byte(`{"source_key":"` + chunkKey("w2", 0) + `","source_revision":18446744073709551615}`)})
		if _, err := create(s, "w", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		remove(t, s, "w")
		forget(t, s, "a")
		forget(t, s, "b")
		if root, _ := tombstoneState(t, s, "w"); root != nil {
			t.Fatalf("kept: %+v", root)
		}
	})
	t.Run("all corrected", func(t *testing.T) {
		s, _ := setUp(t, 2)
		remove(t, s, "v")
		if root, rows := tombstoneState(t, s, "v"); root == nil || root.Quarantine != "" || len(rows) != 1 {
			t.Fatalf("%+v, rows of %v", root, rows)
		}
		forget(t, s, "a")
		if root, _ := tombstoneState(t, s, "v"); root != nil {
			t.Fatalf("kept: %+v", root)
		}
	})
	t.Run("damaged", func(t *testing.T) {
		s, unmark := setUp(t, 2)
		if _, err := create(s, "w", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, s.kv, kv.Op{Key: volumeKey("w"), Value: []byte("not json")}, kv.Op{Key: chunkKey("w", 0), Delete: true})
		remove(t, s, "w")
		unmark("w")
		keptTombstone(t, s, "w", "b")
	})
	t.Run("quarantined with its stores known", func(t *testing.T) {
		s, _ := setUp(t, 2)
		if _, err := create(s, "w", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		src, _, err := s.kv.Get(ctx, chunkKey("w", 0))
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, s.kv,
			kv.Op{Key: quarantineKey("0f", "0e"), Value: []byte(`{"source_key":"` + chunkKey("w", 0) + `","source_revision":18446744073709551615}`)},
			kv.Op{Key: quarantineSrcKey("0f", "0e"), Value: src.Value})
		free(t, s, "w")
	})
	// The records of a chunk stay when its volume is gone: they say nothing of a later volume of its
	// name.
	t.Run("an orphan chunk's name", func(t *testing.T) {
		e := beginEnrollment(t, func(_ *Service, store kv.KV) {
			writeTestOps(t, store, kv.Op{Key: chunkKey("o", 0), Value: []byte(`{"replicas":["a"],"isr":["a"],"isr_ver":1}`)})
		})
		e.enroll(t, "needs review", kindChunk)
		if q, err := e.store.List(ctx, prefix+"store-quarantine/"); err != nil || len(q) != 1 {
			t.Fatalf("%d quarantine records: %v", len(q), err)
		}
		activateIdentityStore(t, e.store)
		s, _ := keyedService(t, e.store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "o", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		free(t, s, "o")
	})
	t.Run("freed before, and created again", func(t *testing.T) {
		s, _ := setUp(t, 0)
		remove(t, s, "v")
		writeTestOps(t, s.kv, kv.Op{Key: tombstoneKey("v"), Delete: true})
		if _, err := create(s, "v", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		free(t, s, "v")
	})
	t.Run("a record without a revision", func(t *testing.T) {
		s, _ := setUp(t, 0)
		if _, err := create(s, "w", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, s.kv, kv.Op{Key: quarantineKey("0f", "0e"), Value: []byte(`{"source_key":"` + chunkKey("w", 0) + `"}`)})
		remove(t, s, "w")
		forget(t, s, "a")
		keptTombstone(t, s, "w", "b")
	})
}

// A deletion whose volume another one finished deleting, and whose name was taken again since, does
// not go on to the new volume.
func TestDeleteVolumeLeavesANewVolumeOfItsName(t *testing.T) {
	t.Run("whole", func(t *testing.T) { testDeleteVolumeLeavesANewVolumeOfItsName(t, false) })
	t.Run("damaged", func(t *testing.T) { testDeleteVolumeLeavesANewVolumeOfItsName(t, true) })
}

func testDeleteVolumeLeavesANewVolumeOfItsName(t *testing.T, damaged bool) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		if damaged {
			writeTestOps(t, store, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
		}
		keys := []string{volumeKey("v"), chunkKey("v", 0)}
		var created []kv.ReadResult
		hook := func() {
			deleteOnlyFrom(t, s, "a", "b")
			if _, err := create(s, "v", 1, 1, 1); err != nil {
				t.Error(err)
			}
			var err error
			if created, err = store.ReadSet(ctx, keys); err != nil {
				t.Error(err)
			}
		}
		store.txnKey = tombstoneKey("v") // written with the header's mark, before the build
		store.hook.Store(&hook)
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); code(err) != codes.Aborted || created == nil {
			t.Fatalf("deletion: %v", err)
		}
		now, err := store.ReadSet(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		for i := range keys {
			if !created[i].Found || !now[i].Found || now[i].Entry.Rev != created[i].Entry.Rev {
				t.Fatalf("%s of the new volume changed", keys[i])
			}
		}
		if root, _ := tombstoneState(t, s, "v"); root != nil {
			t.Fatalf("tombstone of the new volume: %+v", root)
		}
	})
}

// A volume being deleted keeps its header and chunks as they are: its tombstone leaves the node out.
func TestForgetNodeLeavesADeletingVolume(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		refs := testIdentityRefs([]string{"d"})
		editChunk(t, s, "v", 0, func(c *domain.IdentityChunk) { c.ReleasedRefs = refs })
		h := headerOf(t, s, "v")
		h.FencedRefs, h.Deleting = refs, true
		b, err := domain.EncodeIdentityHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: volumeKey("v"), Value: b})
		keys := []string{volumeKey("v"), chunkKey("v", 0)}
		before, err := store.ReadSet(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		if r := forget(t, s, "d"); r.Releases != 0 || r.FenceHolds != 0 {
			t.Fatalf("cleared: %v", r)
		}
		after, err := store.ReadSet(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		for i := range keys {
			if !after[i].Found || after[i].Entry.Rev != before[i].Entry.Rev {
				t.Fatalf("%s was written", keys[i])
			}
		}
	})
}

// A deletion that stopped once its tombstone was published leaves the chunk records: the run that
// removes the tombstone removes them too.
func TestForgetNodeDropsTheChunksOfAPublishedDeletion(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		chunk, _, err := store.Get(ctx, chunkKey("v", 0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: chunk.Key, Value: chunk.Value})
		confirmListed(t, s, "a", "v")
		forget(t, s, "b")
		if root, _ := tombstoneState(t, s, "v"); root != nil {
			t.Fatalf("tombstone: %+v", root)
		}
		if left, err := store.List(ctx, chunkPrefix("v")); err != nil || len(left) != 0 {
			t.Fatalf("chunk records left: %d %v", len(left), err)
		}
	})
}

// Each call that read the mark before it was written, and commits after: refused, or without effect
// for the node.
func TestForgetRaces(t *testing.T) {
	refused := func(t *testing.T, err error) {
		t.Helper()
		if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is forgotten") {
			t.Fatalf("not refused: %v", err)
		}
	}
	for name, run := range map[string]func(t *testing.T, s *Service, store *interleaveKV){
		// The clearing frees the chunk for a move back to the copy it left. The hook runs after the
		// checks of the destination, so only the placement gate's compare stops it.
		"a move back": func(t *testing.T, s *Service, store *interleaveKV) {
			carryOut(t, s, "v", "b", "c")
			r := moveRequest(t, s, "c", "b")
			got := forgetAfter(t, s, store, volumeKey("v"), "b")
			_, err := s.MoveReplica(context.Background(), r)
			refused(t, err)
			if c := chunkOf(t, s, "v", 0); got.Releases != 1 || c.MovingToRef != nil || len(c.ReleasedRefs) != 0 {
				t.Fatalf("%v, %+v", got, c)
			}
		},
		"a drop": func(t *testing.T, s *Service, store *interleaveKV) {
			if r, err := s.MoveReplica(context.Background(), moveRequest(t, s, "b", "c")); err != nil || !r.Applied {
				t.Fatal(r, err)
			}
			applyStep(t, s, moveStep(t, s))
			applyStep(t, s, moveStep(t, s))
			r := moveStep(t, s)
			forgetAfter(t, s, store, forgottenKey, "b")
			applyStep(t, s, r)
			if c := chunkOf(t, s, "v", 0); len(c.ReleasedRefs) != 0 || !slices.Equal(c.ReplicaRefs, testIdentityRefs([]string{"a", "c"})) {
				t.Fatalf("after the drop: %+v", c)
			}
		},
		"a replacement": func(t *testing.T, s *Service, store *interleaveKV) {
			loseStore(t, s)
			r := requestReplacement(t, s)
			forgetAfter(t, s, store, forgottenKey, "b")
			got, err := s.ReplaceReplicaStore(context.Background(), r)
			if err != nil || got.Applied || !strings.Contains(got.Reason, "is forgotten") {
				t.Fatal(got, err)
			}
		},
		"a placement": func(t *testing.T, s *Service, store *interleaveKV) {
			// The last read of the nodes: this attempt places on b.
			forgetAfter(t, s, store, storeLifetimeKey("e"), "b")
			v, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "w", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "b"})
			if err != nil || slices.Contains(chunkNodes(v.Volume.Chunks[0]), "b") {
				t.Fatal(v, err)
			}
		},
		"a registration": func(t *testing.T, s *Service, store *interleaveKV) {
			forgetAfter(t, s, store, forgottenKey, "b")
			_, err := s.RegisterNode(identityIO("b"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Address: "new:1", StoreUuid: altUUID("b")}})
			refused(t, err)
		},
		"a registration of labels": func(t *testing.T, s *Service, store *interleaveKV) {
			forgetAfter(t, s, store, forgottenKey, "b")
			_, err := s.RegisterNode(identityAgent("b"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "b", Labels: map[string]string{"x": "y"}}})
			refused(t, err)
		},
		"a heartbeat": func(t *testing.T, s *Service, store *interleaveKV) {
			// The state is left as the heartbeat finds it: only the mark's compare stops it.
			leaveFailed(t, s, "b")
			mark := func() {
				if _, err := s.ForgetNode(context.Background(), &metav1.ForgetNodeRequest{Node: "b"}); err != nil {
					t.Error(err)
				}
			}
			store.key = forgottenKey
			store.hook.Store(&mark)
			_, err := s.NodeHeartbeat(identityIO("b"), &metav1.NodeHeartbeatRequest{Node: "b", StoreUuid: testStoreUUID("b"), StoreGeneration: 1})
			if code(err) != codes.Aborted || store.hook.Load() != nil {
				t.Fatal(err)
			}
		},
		// The node was drained before, so that forgetting it does not change its drain marker.
		"an undrain": func(t *testing.T, s *Service, store *interleaveKV) {
			if _, err := s.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: "b", Draining: true}); err != nil {
				t.Fatal(err)
			}
			forgetAfter(t, s, store, forgottenKey, "b")
			_, err := s.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: "b"})
			refused(t, err)
		},
		"a maintenance attach": func(t *testing.T, s *Service, store *interleaveKV) {
			if r, err := s.UnholdVolume(context.Background(), &metav1.UnholdVolumeRequest{Volume: "v", Node: "a"}); err != nil || !r.Applied {
				t.Fatal(r, err)
			}
			forgetAfter(t, s, store, forgottenKey, "b")
			_, err := s.AttachMaintenance(context.Background(), &metav1.AttachMaintenanceRequest{Volume: "v", Node: "b"})
			refused(t, err)
			if h := headerOf(t, s, "v"); h.Target != "a" {
				t.Fatalf("target %s", h.Target)
			}
		},
		"a confirmation": func(t *testing.T, s *Service, store *interleaveKV) {
			carryOut(t, s, "v", "b", "c")
			listed := releaseList(t, s, "b", "").Volumes[0]
			forgetAfter(t, s, store, forgottenKey, "b")
			if err := confirmRelease(s, "b", listed); code(err) != codes.Aborted {
				t.Fatal(err)
			}
		},
		// The node holds a replica only, so forgetting it writes nothing of the volume.
		"a deletion": func(t *testing.T, s *Service, store *interleaveKV) {
			forgetAfter(t, s, store, forgottenKey, "b")
			deleteOnlyFrom(t, s, "a")
		},
		"a deletion, at a fence holder": func(t *testing.T, s *Service, store *interleaveKV) {
			fence(t, s, "v", testIdentityRefs([]string{"d"})...)
			// Once the volume's one chunk is accounted, after the header's mark.
			store.txnKey = tombstoneKey("v")
			forgetAfter(t, s, store, "", "d")
			forgetD := store.hook.Load()
			marked := func() { store.hook.Store(forgetD) }
			store.hook.Store(&marked)
			deleteOnlyFrom(t, s, "a", "b")
		},
		// The deletion counts the holders by its cursor: taking out one that it passed would have it
		// skip the next.
		"a deletion, past a fence holder": func(t *testing.T, s *Service, store *interleaveKV) {
			fence(t, s, "v", testIdentityRefs([]string{"c", "d", "e"})...)
			// The root is written with the header's mark, with the chunk, then with c.
			store.txnKey = tombstoneKey("v")
			got := forgetAfter(t, s, store, "", "c")
			next := store.hook.Load()
			for range 2 {
				after := next
				skip := func() { store.hook.Store(after) }
				next = &skip
			}
			store.hook.Store(next)
			deleteOnlyFrom(t, s, "a", "b", "d", "e")
			if got.Tombstones != 1 || got.FenceHolds != 0 {
				t.Fatalf("cleared: %v", got)
			}
		},
		// An unhold writes the header, not the gate.
		"an unhold": func(t *testing.T, s *Service, store *interleaveKV) {
			ctx := context.Background()
			fence(t, s, "v", testIdentityRefs([]string{"d"})...)
			before, _, _, err := s.readGate(ctx, "v")
			if err != nil {
				t.Fatal(err)
			}
			unhold := func() {
				if r, err := s.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: "v", Node: "a"}); err != nil || !r.Applied {
					t.Error(r, err)
				}
			}
			store.key = volumeKey("v")
			store.hook.Store(&unhold)
			if r := forget(t, s, "d"); r.FenceHolds != 1 || store.hook.Load() != nil {
				t.Fatalf("cleared: %v", r)
			}
			if h := headerOf(t, s, "v"); len(h.FencedRefs) != 0 {
				t.Fatalf("fence holders: %v", h.FencedRefs)
			}
			if after, _, _, err := s.readGate(ctx, "v"); err != nil || after.Generation <= before.Generation {
				t.Fatalf("gate: %+v, was %+v: %v", after, before, err)
			}
			if r, err := s.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: "v", Node: "a"}); err != nil || r.Applied {
				t.Fatalf("the unhold was undone: %v %v", r, err)
			}
		},
		"a deletion with a damaged header": func(t *testing.T, s *Service, store *interleaveKV) {
			writeTestOps(t, s.kv, kv.Op{Key: volumeKey("v"), Value: []byte("not json")})
			forgetAfter(t, s, store, forgottenKey, "b")
			if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
				t.Fatal(err)
			}
			if _, rows := tombstoneState(t, s, "v"); !slices.Equal(rows, []string{"a"}) {
				t.Fatalf("rows of %v", rows)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				run(t, releaseFixture(t, store), store)
			})
		})
	}
}

// deleteOnlyFrom finishes v's deletion: its tombstone names the nodes given, whose confirmations
// free the id.
func deleteOnlyFrom(t *testing.T, s *Service, nodes ...string) {
	t.Helper()
	if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
		t.Fatal(err)
	}
	root, rows := tombstoneState(t, s, "v")
	if root == nil || int(root.RefCount) != len(nodes) || int(root.PendingCount) != len(nodes) || !slices.Equal(rows, nodes) {
		t.Fatalf("tombstone: %+v, rows of %v", root, rows)
	}
	for _, n := range nodes {
		confirmListed(t, s, n, "v")
	}
	if root, _ := tombstoneState(t, s, "v"); root != nil {
		t.Fatalf("confirmed: %+v", root)
	}
}

// A tombstone half built when the node is forgotten: the row already written goes, counted out of
// the root, and the deletion goes on from its cursor.
func TestForgetNodeDuringATombstonesBuilding(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := moveFixture(t, store)
		got := forgetAfter(t, s, store, chunkKey("v", 1), "b")
		deleteOnlyFrom(t, s, "a")
		if got.Tombstones != 1 {
			t.Fatalf("cleared: %v", got)
		}
	})
}

// A clearing that races another change of the chunk, or of the tombstone, keeps that change.
func TestForgetNodeRetriesItsClearing(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		carryOut(t, s, "v", "b", "c")
		hook := func() {
			c := chunkOf(t, s, "v", 0)
			applyStep(t, s, &metav1.ChangeIsrRequest{Volume: "v", Epoch: headerOf(t, s, "v").Epoch, Changes: []*metav1.IsrChange{{ExpectedVer: c.ISRVer, NewIsrRefs: refsOfNodes("a")}}})
		}
		store.key = chunkKey("v", 0)
		scanned := false
		after := func() { // the first read of the chunk only finds it: the second is the one written
			scanned = true
			store.hook.Store(&hook)
		}
		store.hook.Store(&after)
		if r := forget(t, s, "b"); r.Releases != 1 || !scanned || store.hook.Load() != nil {
			t.Fatalf("forgotten: %v", r)
		}
		if c := chunkOf(t, s, "v", 0); len(c.ReleasedRefs) != 0 || len(c.ISRRefs) != 1 {
			t.Fatalf("chunk: %+v", c)
		}

		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		confirm := func() { confirmListed(t, s, "a", "v") }
		store.key = tombstoneKey("v")
		store.hook.Store(&confirm)
		if r := forget(t, s, "c"); r.Tombstones != 1 || store.hook.Load() != nil {
			t.Fatalf("forgotten: %v", r)
		}
		if root, rows := tombstoneState(t, s, "v"); root != nil || rows != nil {
			t.Fatalf("tombstone: %+v, rows of %v", root, rows)
		}
	})
}

// Two nodes forgotten at once are both marked.
func TestForgetNodeMarksAreNotLost(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := releaseFixture(t, store)
		forgetAfter(t, s, store, forgottenKey, "c")
		forget(t, s, "b")
		e, _, err := store.Get(context.Background(), forgottenKey)
		var rec forgottenRecord
		if err != nil || json.Unmarshal(e.Value, &rec) != nil || !slices.Equal(rec.Nodes, []string{"b", "c"}) {
			t.Fatalf("mark: %s %v", e.Value, err)
		}
	})
}
