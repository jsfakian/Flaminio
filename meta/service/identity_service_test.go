package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

func identityIO(node string) context.Context {
	return context.WithValue(context.Background(), identityKey{}, pki.Identity{TrustDomain: "lab", Node: node, Component: "io"})
}

func identityAgent(node string) context.Context {
	return context.WithValue(context.Background(), identityKey{}, pki.Identity{TrustDomain: "lab", Node: node, Component: "agent"})
}

func keyedService(t *testing.T, store kv.KV) (*Service, ed25519.PrivateKey) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return newTestService(t, store, Options{TrustDomain: "lab", TokenKey: key}), key
}

func nodeOf(t *testing.T, s *Service, id string) *metav1.Node {
	t.Helper()
	listed, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range listed.Nodes {
		if n.Id == id {
			return n
		}
	}
	t.Fatalf("node %s missing", id)
	return nil
}

func altUUID(id string) string { return testStoreUUID(id + "-alt") }

func bytes16(b byte) []byte {
	out := make([]byte, 16)
	out[0] = b
	out[15] = 1
	return out
}

// S1/S7: registration, lifetime, delayed reports, placement refs, cleanup identity.
func TestIdentityRegistrationLifetimeAndCleanup(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		ioA := identityIO("a")

		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a"), StoreGeneration: 1}}); code(err) != codes.InvalidArgument {
			t.Fatalf("caller-supplied generation: %v", err)
		}
		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: "NOT-A-UUID"}}); code(err) != codes.InvalidArgument {
			t.Fatalf("malformed uuid: %v", err)
		}
		if _, err := s.RegisterNode(identityAgent("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); code(err) != codes.PermissionDenied {
			t.Fatalf("agent store report: %v", err)
		}
		if _, err := s.RegisterNode(identityIO("b"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); code(err) != codes.PermissionDenied {
			t.Fatalf("other io store report: %v", err)
		}

		if err := registerStore(ioA, s, "a", "a:1", map[string]string{"rack": "r1"}); err != nil {
			t.Fatal(err)
		}
		if err := registerStore(identityIO("b"), s, "b", "b:1", nil); err != nil {
			t.Fatal(err)
		}
		heartbeatStore(t, s, "a")
		heartbeatStore(t, s, "b")
		first := nodeOf(t, s, "a")
		if first.StoreUuid != testStoreUUID("a") || first.StoreGeneration != 1 {
			t.Fatalf("first lifetime: %+v", first)
		}

		if err := registerStore(ioA, s, "a", "a:1", map[string]string{"rack": "r1"}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 1 {
			t.Fatalf("same-uuid retry incremented: %d", got.StoreGeneration)
		}
		if _, err := s.RegisterNode(identityAgent("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Labels: map[string]string{"zone": "z"}}}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 1 || got.StoreUuid != testStoreUUID("a") || got.Labels["zone"] != "z" {
			t.Fatalf("label CAS changed lifetime: %+v", got)
		}

		if _, err := s.NodeHeartbeat(ioA, &metav1.NodeHeartbeatRequest{Node: "a", StoreUuid: altUUID("a"), StoreGeneration: 1}); code(err) != codes.FailedPrecondition {
			t.Fatalf("wrong uuid heartbeat: %v", err)
		}

		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: altUUID("a")}}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 2 || got.Alive {
			t.Fatalf("uuid change: %+v", got)
		}
		if _, err := s.NodeHeartbeat(ioA, &metav1.NodeHeartbeatRequest{Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1}); code(err) != codes.FailedPrecondition {
			t.Fatalf("delayed old heartbeat: %v", err)
		}
		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 3 || got.StoreUuid != testStoreUUID("a") {
			t.Fatalf("A→B→A lifetime: %+v", got)
		}
		heartbeatStore(t, s, "a")
		heartbeatStore(t, s, "b")

		created, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "idv", SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1})
		if err != nil {
			t.Fatal(err)
		}
		if created.Volume.GetIdentitySchema() != 2 || len(created.Volume.Chunks[0].GetReplicaRefs()) != 2 {
			t.Fatalf("placement refs: %+v", created.Volume.Chunks[0])
		}
		if len(created.Volume.Chunks[0].GetReplicas()) != 0 {
			t.Fatal("identity response kept legacy replica names")
		}
		for _, ref := range created.Volume.Chunks[0].GetReplicaRefs() {
			if ref.DeviceUuid != nodeOf(t, s, ref.Node).StoreUuid {
				t.Fatalf("placement captured stale uuid: %+v", ref)
			}
		}

		if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "idv"}); err != nil {
			t.Fatal(err)
		}
		wrong := &metav1.ReplicaRef{Node: "a", DeviceUuid: altUUID("a")}
		if _, err := s.ListTombstones(ioA, &metav1.ListTombstonesRequest{Node: "a", Ref: wrong, ObservedStoreGeneration: 3, Limit: 32}); code(err) != codes.FailedPrecondition {
			t.Fatalf("wrong uuid list: %v", err)
		}
		if _, err := s.ListTombstones(ioA, &metav1.ListTombstonesRequest{Node: "a", Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")}, ObservedStoreGeneration: 3, Limit: 33}); code(err) != codes.InvalidArgument {
			t.Fatalf("list limit+1: %v", err)
		}
		listed, err := s.ListTombstones(ioA, &metav1.ListTombstonesRequest{Node: "a", Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")}, ObservedStoreGeneration: 3, Limit: 32})
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Tombstones) == 0 {
			t.Fatal("expected tombstone for exact ref")
		}
		tb := listed.Tombstones[0]
		if _, err := s.ConfirmDeletion(ioA, &metav1.ConfirmDeletionRequest{
			Volume: tb.Volume, Node: "a", Ref: wrong, FirstEpoch: tb.FirstEpoch, ObservedStoreGeneration: 3,
			ExpectedRootRevision: tb.RootRevision, ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
		}); err == nil {
			t.Fatal("wrong uuid confirmed deletion")
		}
		if _, err := s.ConfirmDeletion(ioA, &metav1.ConfirmDeletionRequest{
			Volume: tb.Volume, Node: "a", Ref: tb.Ref, FirstEpoch: tb.FirstEpoch, ObservedStoreGeneration: 3,
			ExpectedRootRevision: tb.RootRevision, ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
			LegacyIncarnation: tb.LegacyIncarnation,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ConfirmDeletion(ioA, &metav1.ConfirmDeletionRequest{
			Volume: tb.Volume, Node: "a", Ref: tb.Ref, FirstEpoch: tb.FirstEpoch, ObservedStoreGeneration: 3,
			ExpectedRootRevision: tb.RootRevision, ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
			LegacyIncarnation: tb.LegacyIncarnation,
		}); code(err) != codes.Aborted {
			t.Fatalf("stale root revision replay: %v", err)
		}
		relisted, err := s.ListTombstones(ioA, &metav1.ListTombstonesRequest{Node: "a", Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")}, ObservedStoreGeneration: 3, Limit: 32})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range relisted.Tombstones {
			if row.Volume != tb.Volume {
				continue
			}
			if _, err := s.ConfirmDeletion(ioA, &metav1.ConfirmDeletionRequest{
				Volume: row.Volume, Node: "a", Ref: row.Ref, FirstEpoch: row.FirstEpoch, ObservedStoreGeneration: 3,
				ExpectedRootRevision: row.RootRevision, ExpectedRefRevision: row.RefRevision, DeletionOperation: row.DeletionOperation,
				LegacyIncarnation: row.LegacyIncarnation,
			}); err != nil {
				t.Fatalf("relisted confirm: %v", err)
			}
		}
	})
}

func TestIdentityReplacementAndPendingBarrier(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		ctx := context.Background()
		addNodes(t, s, "a", "b", "c")
		created, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "rep", SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(created.Volume.Chunks[0].GetInitialPendingRefs()) == 0 {
			t.Fatal("new volume missing pending initial refs")
		}
		att, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "rep", Node: "a"})
		if err != nil {
			t.Fatal(err)
		}
		chunk := created.Volume.Chunks[0]
		old := chunk.ReplicaRefs[0]
		if old.Node == att.Volume.Target && len(chunk.ReplicaRefs) > 1 {
			old = chunk.ReplicaRefs[1]
		}
		req := &metav1.ReplaceReplicaStoreRequest{
			Volume: "rep", FirstEpoch: att.Volume.FirstEpoch, Epoch: att.Volume.Epoch, Chunk: 0,
			ExpectedVer: chunk.IsrVer, OldRef: old, NewRef: &metav1.ReplicaRef{Node: old.Node, DeviceUuid: altUUID(old.Node)},
			ExpectedStoreGeneration: 1, Operation: bytes16(4),
		}
		r, err := s.ReplaceReplicaStore(identityIO(att.Volume.Target), req)
		if err != nil {
			t.Fatal(err)
		}
		if r.Applied {
			t.Fatal("replacement started while pending initial or old ref still in ISR")
		}

		earnInitialChunks(t, s, "rep")
		got, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "rep"})
		if err != nil {
			t.Fatal(err)
		}
		chunk = got.Volume.Chunks[0]
		req.ExpectedVer = chunk.IsrVer
		req.Epoch = got.Volume.Epoch
		req.FirstEpoch = got.Volume.FirstEpoch
		req.OldRef = chunk.ReplicaRefs[0]
		if req.OldRef.Node == got.Volume.Target && len(chunk.ReplicaRefs) > 1 {
			req.OldRef = chunk.ReplicaRefs[1]
		}
		req.NewRef = &metav1.ReplicaRef{Node: req.OldRef.Node, DeviceUuid: altUUID(req.OldRef.Node)}
		r, err = s.ReplaceReplicaStore(identityIO(got.Volume.Target), req)
		if err != nil {
			t.Fatal(err)
		}
		if r.Applied {
			t.Fatal("replacement applied before ISR shrink")
		}

		stale := proto.Clone(req).(*metav1.ReplaceReplicaStoreRequest)
		stale.Epoch = req.Epoch - 1
		r, err = s.ReplaceReplicaStore(identityIO(got.Volume.Target), stale)
		if err != nil {
			t.Fatal(err)
		}
		if r.Applied {
			t.Fatal("stale epoch replacement applied")
		}

		wrongCaller, err := s.ReplaceReplicaStore(identityIO(req.OldRef.Node), req)
		if err != nil && code(err) != codes.PermissionDenied {
			t.Fatal(err)
		}
		if err == nil && wrongCaller.Applied {
			t.Fatal("non-target replacement applied")
		}
	})
}

func TestMixedVersionRegistrationRefusedBeforeActivation(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		s := New(store, Options{TrustDomain: "lab", TokenKey: key})
		ctx := identityIO("a")
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); code(err) != codes.FailedPrecondition {
			t.Fatalf("pre-activation store report: %v", err)
		}
		if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "v", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); code(err) != codes.FailedPrecondition {
			t.Fatalf("create before activation: %v", err)
		}
	})
}
