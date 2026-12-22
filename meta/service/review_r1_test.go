package service

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

func TestHeartbeatComparedPutDoesNotRestoreAliveAfterUUIDChange(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		for i := 0; i < 24; i++ {
			s, _ := keyedService(t, store)
			s.opts.TTL = time.Second
			id := "hb" + string(rune('a'+i%26)) + string(rune('a'+i/26))
			ctx := identityIO(id)
			if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: id, Address: "a:1", StoreUuid: testStoreUUID(id)}}); err != nil {
				t.Fatal(err)
			}
			n := nodeOf(t, s, id)
			if _, err := s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: id, StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration}); err != nil {
				t.Fatal(err)
			}
			next := altUUID(id)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: id, StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration})
			}()
			go func() {
				defer wg.Done()
				_, _ = s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: id, Address: "a:1", StoreUuid: next}})
			}()
			wg.Wait()
			got := nodeOf(t, s, id)
			if got.GetStoreUuid() == next && got.GetAlive() {
				t.Fatal("heartbeat restored alive after the store UUID changed")
			}
		}
	})
}

func TestGrantConcurrentReadFinishCancel(t *testing.T) {
	s, token, vol, _ := grantFixture(t, kv.NewMem(nil))
	ctx := identityIO("a")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		open := openGrant(t, s, token, vol, "a", []uint32{0})
		wg.Add(3)
		go func(g []byte, digest []byte) {
			defer wg.Done()
			_, _ = s.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: g, Cursor: 0})
		}(open.Grant, open.RequestDigest)
		go func(g []byte, digest []byte) {
			defer wg.Done()
			_, _ = s.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: g, RequestDigest: digest})
		}(open.Grant, open.RequestDigest)
		go func(g []byte) {
			defer wg.Done()
			_, _ = s.CancelReplicaGrant(ctx, &metav1.CancelReplicaGrantRequest{Grant: g})
		}(open.Grant)
	}
	wg.Wait()
}

func TestChunkQuarantineCorrectionRecomputesRefs(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		seedLegacyVolume(t, store, "qc", "a", 1)
		op := bytes16(11)
		ev := bytes.Repeat([]byte{1}, 32)
		bin := bytes.Repeat([]byte{2}, 32)
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{6}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		status, jobRev, items := inventoryAll(t, s, op)
		for i, item := range items {
			known := item.Kind != uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK)
			reason := ""
			if !known {
				reason = "needs review"
			}
			r, err := s.EnrollStores(ctx, &metav1.EnrollStoresRequest{
				Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
				BatchId: bytes16(byte(i + 1)), Bindings: []*metav1.EnrollmentBinding{bindItem(item, "a", known, reason)},
			})
			if err != nil {
				t.Fatalf("enroll %d: %v", i, err)
			}
			status, jobRev = r.Status, r.Revision
		}
		if _, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "qc"}); err == nil {
			t.Fatal("quarantined chunk still readable")
		}
		if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "qc", Node: "a"}); err == nil {
			t.Fatal("Attach issued a token for a quarantined chunk")
		}
		var chunkItem *metav1.InventoryItem
		for _, item := range items {
			if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK) {
				chunkItem = item
			}
		}
		if chunkItem == nil {
			t.Fatal("chunk item missing")
		}
		got, err := s.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: op, ItemKey: chunkItem.Key})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetBinding() == nil || got.GetBinding().GetKnownOriginal() {
			t.Fatalf("stored quarantine binding: %+v", got.GetBinding())
		}
		if _, err := s.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			Correction: bytes16(90), Item: chunkItem, ExpectedCurrentRevision: got.CurrentRevision,
			ExpectedCurrentHash: got.CurrentHash, ExpectedConversionRevision: got.ConversionRevision,
			Binding: bindItem(chunkItem, "a", true, ""),
		}); err != nil {
			t.Fatal(err)
		}
		ce, ok, err := store.Get(ctx, chunkKey("qc", 0))
		if err != nil || !ok {
			t.Fatal(err)
		}
		c, err := domain.DecodeIdentityChunk(ce.Value, 1)
		if err != nil {
			t.Fatal(err)
		}
		if c.IdentityState == domain.IdentityStateQuarantined || len(c.ReplicaRefs) == 0 {
			t.Fatalf("corrected chunk still empty or quarantined: %+v", c)
		}
	})
}

func TestRegisterNodeRefusedWhileEnrolling(t *testing.T) {
	store := kv.NewMem(nil)
	s := enrollService(t, store)
	ctx := context.Background()
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	rev := modeRevision(t, store, s)
	if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: bytes16(12), EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:2"}}); code(err) != codes.FailedPrecondition {
		t.Fatalf("RegisterNode while ENROLLING: %v", err)
	}
}

func TestAdminRegisterCannotInventStore(t *testing.T) {
	store := kv.NewMem(nil)
	s, _ := keyedService(t, store)
	if _, err := s.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Get(context.Background(), storeLifetimeKey("a")); err != nil || ok {
		t.Fatalf("admin invented a store: ok=%v err=%v", ok, err)
	}
}

func TestEnrollmentItemReturnsBindingAndLifetimeInventory(t *testing.T) {
	store := kv.NewMem(nil)
	s := enrollService(t, store)
	ctx := context.Background()
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	uuid := testStoreUUID("a")
	life, err := domain.EncodeStoreLifetime(domain.StoreLifetime{Schema: domain.LifetimeSchema, Generation: 1, LastUUID: &uuid})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: storeLifetimeKey("a"), Value: life}}); err != nil || !ok {
		t.Fatal(err)
	}
	op := bytes16(13)
	rev := modeRevision(t, store, s)
	if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: op, EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
	}); err != nil {
		t.Fatal(err)
	}
	_, _, items := inventoryAll(t, s, op)
	foundLife := false
	for _, item := range items {
		e, ok, err := store.Get(ctx, string(item.GetKey()))
		if err != nil || !ok {
			t.Fatal(err)
		}
		var stored storedInventoryItem
		if json.Unmarshal(e.Value, &stored) == nil && stored.SourceKey == storeLifetimeKey("a") {
			foundLife = true
		}
	}
	if !foundLife {
		t.Fatal("inventory omitted store-lifetime")
	}
	if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
		Operation: op, Node: "a", StoreUuid: uuid, Challenge: bytes.Repeat([]byte{6}, 32),
	}); err != nil {
		t.Fatal(err)
	}
	gotEnroll, err := s.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
	if err != nil {
		t.Fatal(err)
	}
	status, jobRev := gotEnroll.Status, gotEnroll.Revision
	binding := bindItem(items[0], "a", true, "")
	if _, err := s.EnrollStores(ctx, &metav1.EnrollStoresRequest{
		Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
		BatchId: bytes16(1), Bindings: []*metav1.EnrollmentBinding{binding},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: op, ItemKey: items[0].Key})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetBinding() == nil || !proto.Equal(got.GetBinding(), binding) {
		t.Fatalf("binding %+v want %+v", got.GetBinding(), binding)
	}
}

func TestObserveEnrollmentStoreInsecureAndOwnNode(t *testing.T) {
	store := kv.NewMem(nil)
	insecure := New(store, Options{})
	if _, err := insecure.ObserveEnrollmentStore(context.Background(), &metav1.ObserveEnrollmentStoreRequest{
		Operation: bytes16(14), Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{1}, 32),
	}); code(err) != codes.PermissionDenied {
		t.Fatalf("insecure observe: %v", err)
	}
	s := enrollService(t, store)
	ctx := context.Background()
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	rev := modeRevision(t, store, s)
	op := bytes16(14)
	if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: op, EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ObserveEnrollmentStore(identityIO("b"), &metav1.ObserveEnrollmentStoreRequest{
		Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{1}, 32),
	}); code(err) != codes.PermissionDenied {
		t.Fatalf("other-node observe: %v", err)
	}
}

func TestCheckDrainReadableBeforeActivation(t *testing.T) {
	store := kv.NewMem(nil)
	s := enrollService(t, store)
	ctx := context.Background()
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: drainKey("a"), Value: []byte("1")}}); err != nil || !ok {
		t.Fatal(err)
	}
	e, ok, err := store.Get(ctx, drainKey("a"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := s.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "a", Generation: uint64(e.Rev)}); err != nil {
		t.Fatalf("CheckDrain in LEGACY: %v", err)
	}
	rev := modeRevision(t, store, s)
	if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: bytes16(15), EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "a", Generation: uint64(e.Rev)}); err != nil {
		t.Fatalf("CheckDrain in ENROLLING: %v", err)
	}
}

func TestTombstoneFenceHoldersChargedOnceAndDropIsGated(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a", "b", "c")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "tf", SizeBytes: 2 * mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	earnInitialChunks(t, s, "tf")
	he, ok, err := s.kv.Get(context.Background(), volumeKey("tf"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	h, err := domain.DecodeIdentityHeader(he.Value)
	if err != nil {
		t.Fatal(err)
	}
	h.FencedRefs = domain.SortRefs(append(h.FencedRefs, domain.ReplicaRef{Node: "c", DeviceUUID: testStoreUUID("c")}))
	hb, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.kv.Txn(context.Background(), []kv.Cmp{{Key: volumeKey("tf"), Rev: he.Rev}}, []kv.Op{{Key: volumeKey("tf"), Value: hb}}); err != nil || !ok {
		t.Fatal(err)
	}
	gateBefore, _, _, err := s.readGate(context.Background(), "tf")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "tf"}); err != nil {
		t.Fatal(err)
	}
	listed, err := s.ListTombstones(context.Background(), &metav1.ListTombstonesRequest{
		Node: "c", Ref: &metav1.ReplicaRef{Node: "c", DeviceUuid: testStoreUUID("c")}, ObservedStoreGeneration: 1, Limit: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tombstones) != 1 {
		t.Fatalf("fence holder tombstone: %+v", listed)
	}
	if listed.Tombstones[0].GetChargedSlots() > 2 {
		t.Fatalf("fence holder charged per chunk: slots=%d", listed.Tombstones[0].GetChargedSlots())
	}
	left, err := s.kv.List(context.Background(), chunkPrefix("tf"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("chunks remain after delete: %d", len(left))
	}
	gateAfter, _, gok, err := s.readGate(context.Background(), "tf")
	if err != nil || !gok || gateAfter.Generation <= gateBefore.Generation {
		t.Fatalf("drop did not bump the replica gate: %+v %+v %v", gateBefore, gateAfter, err)
	}
}

func TestCreatingMissingChunkTombstoneBumpsGate(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "cm", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	he, ok, err := s.kv.Get(context.Background(), volumeKey("cm"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	h, err := domain.DecodeIdentityHeader(he.Value)
	if err != nil {
		t.Fatal(err)
	}
	h.Creating = true
	hb, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.kv.Txn(context.Background(), []kv.Cmp{{Key: volumeKey("cm"), Rev: he.Rev}}, []kv.Op{{Key: volumeKey("cm"), Value: hb}, {Key: chunkKey("cm", 0), Delete: true}}); err != nil || !ok {
		t.Fatal(err)
	}
	before, _, _, err := s.readGate(context.Background(), "cm")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "cm"}); err != nil {
		t.Fatal(err)
	}
	after, _, gok, err := s.readGate(context.Background(), "cm")
	if err != nil || !gok || after.Generation <= before.Generation {
		t.Fatalf("missing-chunk creating delete did not bump gate: %+v %+v %v", before, after, err)
	}
}

func TestListTombstonesCursorDoesNotSkip(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a")
	want := map[string]bool{}
	for i := 0; i < 12; i++ {
		id := "tv" + string(rune('a'+i))
		if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); err != nil {
			t.Fatal(err)
		}
		earnInitialChunks(t, s, id)
		if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: id}); err != nil {
			t.Fatal(err)
		}
		want[id] = true
	}
	got := map[string]bool{}
	var cursor []byte
	for {
		page, err := s.ListTombstones(context.Background(), &metav1.ListTombstonesRequest{
			Node: "a", Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")}, ObservedStoreGeneration: 1, Limit: 3, Cursor: cursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if proto.Size(page) > 32<<10 {
			t.Fatalf("page exceeds 32KiB: %d", proto.Size(page))
		}
		for _, tb := range page.Tombstones {
			got[tb.Volume] = true
		}
		if page.Complete {
			break
		}
		if len(page.NextCursor) == 0 {
			t.Fatal("incomplete page has no cursor")
		}
		cursor = page.NextCursor
	}
	if len(got) != len(want) {
		t.Fatalf("listed %d tombstones, want %d", len(got), len(want))
	}
}

func TestConfirmDeletionConfirmedRetrySucceeds(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a", "b")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "cr", SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	earnInitialChunks(t, s, "cr")
	if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "cr"}); err != nil {
		t.Fatal(err)
	}
	listed, err := s.ListTombstones(identityIO("a"), &metav1.ListTombstonesRequest{
		Node: "a", Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")}, ObservedStoreGeneration: 1, Limit: 32,
	})
	if err != nil || len(listed.Tombstones) == 0 {
		t.Fatalf("list: %v %+v", err, listed)
	}
	tb := listed.Tombstones[0]
	req := &metav1.ConfirmDeletionRequest{
		Volume: tb.Volume, Node: "a", Ref: tb.Ref, FirstEpoch: tb.FirstEpoch, ObservedStoreGeneration: 1,
		ExpectedRootRevision: tb.RootRevision, ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
		LegacyIncarnation: tb.LegacyIncarnation,
	}
	if _, err := s.ConfirmDeletion(identityIO("a"), req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmDeletion(identityIO("a"), req); err != nil {
		t.Fatalf("lost-reply retry: %v", err)
	}
}

func TestIdentityVolumeResponseDoesNotFallBack(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a")
	created, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "fb", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.kv.Txn(context.Background(), nil, []kv.Op{{Key: chunkKey("fb", 0), Value: []byte(`{"replicas":["a"]}`)}}); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "fb", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); err == nil {
		t.Fatal("ACTIVE volumeResponse fell back to legacy protobuf")
	}
	_ = created
}

func TestPostPublishChunkDropIsBounded(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	addNodes(t, s, "a")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "bd", SizeBytes: 40 * mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	earnInitialChunks(t, s, "bd")
	if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "bd"}); err != nil {
		t.Fatal(err)
	}
	left, err := s.kv.List(context.Background(), chunkPrefix("bd"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("%d chunks remain", len(left))
	}
}

func TestReplicaIdentityV4Fixture(t *testing.T) {
	raw, err := testdataFile("replica-identity-v4.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Profile string            `json:"profile"`
		ALPN    string            `json:"alpn"`
		Hello   int               `json:"hello_identity_tag"`
		Fenced  int               `json:"fenced_identity_tag"`
		Vectors map[string]string `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Profile != "identity-v4" || doc.ALPN != "flaminio-repl/4" || doc.Hello != 50 || doc.Fenced != 81 {
		t.Fatalf("fixture header %+v", doc)
	}
	want := map[string]byte{
		"ordinary0_mode0":         0x32,
		"snapshot1_mode0":         0x32,
		"roots2_mode3":            0x32,
		"fenced_one_clean_chunk0": 0x51,
	}
	if len(doc.Vectors) != len(want) {
		t.Fatalf("metadata-owned subset has %d vectors", len(doc.Vectors))
	}
	for name, tag := range want {
		hex := doc.Vectors[name]
		frame, err := decodeHex(hex)
		if err != nil || len(frame) < 5 {
			t.Fatalf("%s: %v", name, err)
		}
		n := int(frame[0]) | int(frame[1])<<8 | int(frame[2])<<16 | int(frame[3])<<24
		if n != len(frame)-4 || frame[4] != tag {
			t.Fatalf("%s length/tag: n=%d len=%d tag=%d", name, n, len(frame), frame[4])
		}
	}
}
