package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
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
	"github.com/flaminio/flaminio/pkg/captoken"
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
			if _, err := s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: id, StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Capacity: testCapacity()}); err != nil {
				t.Fatal(err)
			}
			next := altUUID(id)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: id, StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Capacity: testCapacity()})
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
	if tomb := listed.Tombstones[0]; tomb.GetChargedSlots() < 1 || tomb.GetChargedBytes() != (tomb.GetChargedSlots()-1)*mib {
		t.Fatalf("a fence holder keeps one slot and no bytes beside its chunks: %+v", tomb)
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

// helloV4 is a HelloIdentity frame's fields, encoded here apart from the data plane's codec
// (docs/issues/90/wire-contracts.md).
type helloV4 struct {
	version       uint16
	profile, mode byte
	first         uint64
	volume, node  string
	uuid          [16]byte
	size          uint64
	generation    uint64
	token         []byte
	chunks        []uint32
	count         uint32 // of chunks, when it is not their number
	tail          []byte
}

func ordinaryHelloV4() helloV4 {
	return helloV4{version: 4, first: 1, volume: "v", node: "n", uuid: [16]byte{15: 1}, size: 1 << 20, generation: 1, token: []byte{0}, chunks: []uint32{0}}
}

func (h helloV4) encode() []byte {
	le := binary.LittleEndian
	b := []byte{0, 0, 0, 0, 0x32}
	b = le.AppendUint16(b, h.version)
	b = append(b, h.profile, h.mode)
	for _, v := range []uint64{1, 2, 3, h.first} { // request, epoch, session
		b = le.AppendUint64(b, v)
	}
	for _, id := range []string{h.volume, h.node} {
		b = append(le.AppendUint16(b, uint16(len(id))), id...)
	}
	b = le.AppendUint64(append(b, h.uuid[:]...), h.generation)
	b = append(le.AppendUint16(b, uint16(len(h.token))), h.token...)
	b = le.AppendUint64(le.AppendUint64(b, h.size), 1<<20)
	count := h.count
	if count == 0 {
		count = uint32(len(h.chunks))
	}
	b = le.AppendUint32(b, count)
	for _, c := range h.chunks {
		b = le.AppendUint32(b, c)
	}
	b = append(b, h.tail...)
	le.PutUint32(b, uint32(len(b)-4))
	return b
}

type identityV4Fixture struct {
	Profile string            `json:"profile"`
	ALPN    string            `json:"alpn"`
	Hello   int               `json:"hello_identity_tag"`
	Fenced  int               `json:"fenced_identity_tag"`
	Vectors map[string]string `json:"vectors"`
	// Frames of the largest admitted size, by length and SHA-256.
	Maximal map[string]string `json:"maximal"`
	// Frames a version-4 decoder refuses.
	Refused   map[string]string `json:"refused"`
	PublicKey string            `json:"public_key"`
	// Tokens signed with a fixed test key.
	Tokens map[string]string `json:"tokens"`
}

func buildIdentityV4Fixture(t *testing.T) identityV4Fixture {
	t.Helper()
	hello := func(change func(*helloV4)) []byte {
		h := ordinaryHelloV4()
		change(&h)
		return h.encode()
	}
	chunks := func(n int) []uint32 {
		out := make([]uint32, n)
		for i := range out {
			out[i] = uint32(i)
		}
		return out
	}
	largest := func(profile, mode byte, first uint64, n int) []byte {
		return hello(func(h *helloV4) {
			h.profile, h.mode, h.first = profile, mode, first
			h.volume, h.node = strings.Repeat("v", 128), strings.Repeat("n", 128)
			h.token, h.chunks, h.size = bytes.Repeat([]byte{7}, 4096), chunks(n), 1<<36
		})
	}
	fenced := binary.LittleEndian.AppendUint64([]byte{0x3d, 0, 0, 0, 0x51}, 1)
	fenced = append(fenced, bytes.Repeat([]byte{0}, 15)...)
	fenced = append(fenced, 1)
	for _, v := range []uint64{1, 2, 3} { // generation, epoch, session
		fenced = binary.LittleEndian.AppendUint64(fenced, v)
	}
	for _, v := range []uint32{1, 0, 0} { // one row: chunk 0, no extents
		fenced = binary.LittleEndian.AppendUint32(fenced, v)
	}
	doc := identityV4Fixture{
		Profile: "identity-v4", ALPN: "flaminio-repl/4", Hello: 0x32, Fenced: 0x51,
		Vectors: map[string]string{"fenced_one_clean_chunk0": hex.EncodeToString(fenced)},
		Maximal: map[string]string{}, Refused: map[string]string{}, Tokens: map[string]string{},
	}
	for name, b := range map[string][]byte{
		"ordinary0_mode0":        hello(func(*helloV4) {}),
		"snapshot1_mode0":        hello(func(h *helloV4) { h.profile = 1 }),
		"roots2_mode1":           hello(func(h *helloV4) { h.profile, h.mode = 2, 1 }),
		"roots2_mode2":           hello(func(h *helloV4) { h.profile, h.mode = 2, 2 }),
		"roots2_mode3":           hello(func(h *helloV4) { h.profile, h.mode = 2, 3 }),
		"legacy_ordinary3_mode0": hello(func(h *helloV4) { h.profile, h.first = 3, 0 }),
		"legacy_snapshot4_mode0": hello(func(h *helloV4) { h.profile, h.first = 4, 0 }),
	} {
		doc.Vectors[name] = hex.EncodeToString(b)
	}
	for name, b := range map[string][]byte{
		"max_ordinary0":        largest(0, 0, 1, 1<<16),
		"max_snapshot1":        largest(1, 0, 1, 1<<16),
		"max_roots2":           largest(2, 3, 1, 4096),
		"max_legacy_ordinary3": largest(3, 0, 0, 1<<16),
		"max_legacy_snapshot4": largest(4, 0, 0, 1<<16),
	} {
		sum := sha256.Sum256(b)
		doc.Maximal[name] = fmt.Sprintf("%d:%x", len(b), sum)
	}
	for name, b := range map[string][]byte{
		"refused_version3":          hello(func(h *helloV4) { h.version = 3 }),
		"refused_profile5":          hello(func(h *helloV4) { h.profile = 5 }),
		"refused_ordinary_mode1":    hello(func(h *helloV4) { h.mode = 1 }),
		"refused_roots_mode0":       hello(func(h *helloV4) { h.profile = 2 }),
		"refused_ordinary_epoch0":   hello(func(h *helloV4) { h.first = 0 }),
		"refused_legacy_epoch1":     hello(func(h *helloV4) { h.profile = 3 }),
		"refused_zero_uuid":         hello(func(h *helloV4) { h.uuid = [16]byte{} }),
		"refused_zero_generation":   hello(func(h *helloV4) { h.generation = 0 }),
		"refused_empty_volume":      hello(func(h *helloV4) { h.volume = "" }),
		"refused_volume_129":        hello(func(h *helloV4) { h.volume = strings.Repeat("v", 129) }),
		"refused_node_grammar":      hello(func(h *helloV4) { h.node = "n/n" }),
		"refused_token_4097":        hello(func(h *helloV4) { h.token = make([]byte, 4097) }),
		"refused_duplicate_chunk":   hello(func(h *helloV4) { h.chunks, h.size = []uint32{0, 0}, 1<<36 }),
		"refused_unordered_chunks":  hello(func(h *helloV4) { h.chunks, h.size = []uint32{1, 0}, 1<<36 }),
		"refused_count_beyond_body": hello(func(h *helloV4) { h.count, h.size = 2, 1<<36 }),
		"refused_count_overflow":    hello(func(h *helloV4) { h.count, h.size = 1<<32-1, 1<<36 }),
		"refused_trailing_byte":     hello(func(h *helloV4) { h.tail = []byte{0} }),
		"refused_roots_4097_chunks": hello(func(h *helloV4) { h.profile, h.mode, h.chunks, h.size = 2, 1, chunks(4097), 1<<36 }),
	} {
		doc.Refused[name] = hex.EncodeToString(b)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))
	doc.PublicKey = hex.EncodeToString(key.Public().(ed25519.PublicKey))
	lid := bytes.Repeat([]byte{5}, 16)
	for name, c := range map[string]captoken.Claims{
		"token_v1":     {Volume: "v", Epoch: 2, Node: "n", IssuedAt: 1},
		"token_v2":     {Volume: "v", Epoch: 2, Node: "n", IssuedAt: 1, FirstEpoch: 1},
		"token_v3":     {Volume: "v", Epoch: 2, Node: "n", IssuedAt: 1, LegacyIncarnation: lid},
		"token_v3_max": {Volume: strings.Repeat("v", 255), Epoch: 1<<64 - 1, Node: strings.Repeat("n", 255), IssuedAt: 1<<63 - 1, LegacyIncarnation: lid},
	} {
		tok, err := captoken.Sign(key, c)
		if err != nil {
			t.Fatal(err)
		}
		doc.Tokens[name] = hex.EncodeToString(tok)
	}
	zero, err := hex.DecodeString(doc.Tokens["token_v3"])
	if err != nil {
		t.Fatal(err)
	}
	body := zero[:len(zero)-ed25519.SignatureSize]
	copy(body[len(body)-16:], make([]byte, 16))
	doc.Tokens["token_v3_zero_lid"] = hex.EncodeToString(append(slices.Clone(body), ed25519.Sign(key, body)...))
	return doc
}

// The committed fixture holds exactly what the wire contract gives; the data plane's codec and
// token verifier check the same file. UPDATE_VECTORS=1 rewrites it.
func TestReplicaIdentityV4Fixture(t *testing.T) {
	doc := buildIdentityV4Fixture(t)
	if tok := doc.Tokens["token_v3_max"]; len(tok)/2 != captoken.MaxLen {
		t.Fatalf("largest token: %d bytes", len(tok)/2)
	}
	want, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	path := testdataPath("replica-identity-v4.json")
	if os.Getenv("UPDATE_VECTORS") != "" {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("replica-identity-v4.json differs from the wire contract")
	}
}

// enrollment is one operation over a seeded legacy database, observed on node a.
type enrollment struct {
	s      *Service
	store  kv.KV
	op     []byte
	status *metav1.EnrollmentStatus
	rev    uint64
	items  []*metav1.InventoryItem
	next   byte
}

func beginEnrollment(t *testing.T, seed func(*Service, kv.KV)) *enrollment {
	t.Helper()
	ctx := context.Background()
	store := kv.NewMem(nil)
	s := enrollService(t, store)
	if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
		t.Fatal(err)
	}
	seed(s, store)
	e := &enrollment{s: s, store: store, op: bytes16(21), next: 100}
	if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: e.op, EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: modeRevision(t, store, s),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
		Operation: e.op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{6}, 32),
	}); err != nil {
		t.Fatal(err)
	}
	e.status, e.rev, e.items = inventoryAll(t, s, e.op)
	return e
}

// enroll enrolls every item, up to 16 a batch, quarantining the kinds given.
func (e *enrollment) enroll(t *testing.T, reason string, quarantined ...metav1.InventoryItemKind) {
	t.Helper()
	for e.status.EnrollCursor < uint64(len(e.items)) {
		var bindings []*metav1.EnrollmentBinding
		for _, item := range e.items[e.status.EnrollCursor:min(uint64(len(e.items)), e.status.EnrollCursor+16)] {
			known := !slices.Contains(quarantined, metav1.InventoryItemKind(item.Kind))
			b := bindItem(item, "a", known, "")
			if !known {
				b.QuarantineReason = reason
			}
			bindings = append(bindings, b)
		}
		e.next++
		r, err := e.s.EnrollStores(context.Background(), &metav1.EnrollStoresRequest{
			Operation: e.op, InventoryGeneration: e.status.InventoryGeneration, ExpectedRevision: e.rev,
			BatchId: bytes16(e.next), Bindings: bindings,
		})
		if err != nil {
			t.Fatalf("enroll from %d: %v", e.status.EnrollCursor, err)
		}
		e.status, e.rev = r.Status, r.Revision
	}
}

func (e *enrollment) correct(t *testing.T, kind metav1.InventoryItemKind, known bool, reason string) {
	t.Helper()
	ctx := context.Background()
	for _, item := range e.items {
		if item.Kind != uint32(kind) {
			continue
		}
		got, err := e.s.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: e.op, ItemKey: item.Key})
		if err != nil {
			t.Fatal(err)
		}
		e.next++
		r, err := e.s.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: e.op, InventoryGeneration: e.status.InventoryGeneration, ExpectedRevision: e.rev,
			Correction: bytes16(e.next), Item: item, ExpectedCurrentRevision: got.CurrentRevision,
			ExpectedCurrentHash: got.CurrentHash, ExpectedConversionRevision: got.ConversionRevision,
			Binding: bindItem(item, "a", known, reason),
		})
		if err != nil {
			t.Fatalf("correct %v: %v", kind, err)
		}
		e.status, e.rev = r.Status, r.Revision
		return
	}
	t.Fatalf("no item of kind %v", kind)
}

func (e *enrollment) header(t *testing.T, id string) domain.IdentityHeader {
	t.Helper()
	raw, ok, err := e.store.Get(context.Background(), volumeKey(id))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	h, _, err := decodeStoredHeader(id, raw.Value)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

const (
	kindHeader = metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER
	kindChunk  = metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK
)

// seedFencedVolume is a first-epoch-0 legacy volume on node a, which also holds its fence.
func seedFencedVolume(t *testing.T) func(*Service, kv.KV) {
	return func(_ *Service, store kv.KV) {
		seedLegacyVolume(t, store, "v", "a", 0)
		ctx := context.Background()
		e, _, err := store.Get(ctx, volumeKey("v"))
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(e.Value, &raw); err != nil {
			t.Fatal(err)
		}
		raw["fenced"] = []string{"a"}
		b, _ := json.Marshal(raw)
		if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: volumeKey("v"), Value: b}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
}

func TestChunkQuarantineKeepsTheHeaderAndLiftsWithItsCorrection(t *testing.T) {
	e := beginEnrollment(t, seedFencedVolume(t))
	e.enroll(t, "needs review", kindChunk)
	h := e.header(t, "v")
	if h.IdentityState != domain.IdentityStateQuarantined || h.QuarantinedChunks != 1 || len(h.FencedRefs) != 1 || h.LegacyIncarnation == "" {
		t.Fatalf("header after a chunk quarantine: %+v", h)
	}
	// Quarantined again, with new evidence: the saved source still allows the correction.
	e.correct(t, kindChunk, false, "still uncertain")
	if again := e.header(t, "v"); again.QuarantinedChunks != 1 {
		t.Fatalf("counted twice: %+v", again)
	}
	e.correct(t, kindChunk, true, "")
	got := e.header(t, "v")
	if got.IdentityState != "" || got.QuarantinedChunks != 0 || len(got.FencedRefs) != 1 || got.LegacyIncarnation != h.LegacyIncarnation {
		t.Fatalf("header after the correction: %+v", got)
	}
	if _, err := e.s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "v"}); err != nil {
		t.Fatalf("corrected volume: %v", err)
	}
	if status, _ := verifyAll(t, e.s, e.op, e.rev); status.QuarantinedCount != 0 {
		t.Fatalf("quarantined after correction: %+v", status)
	}
}

func TestHeaderQuarantineIsIndependentOfItsChunks(t *testing.T) {
	e := beginEnrollment(t, seedFencedVolume(t))
	e.enroll(t, "needs review", kindHeader, kindChunk)
	e.correct(t, kindChunk, true, "")
	if h := e.header(t, "v"); h.IdentityState != domain.IdentityStateQuarantined || h.QuarantinedChunks != 0 {
		t.Fatalf("a chunk's correction lifted the header's own quarantine: %+v", h)
	}
	e.correct(t, kindChunk, false, "again")
	e.correct(t, kindHeader, true, "")
	if h := e.header(t, "v"); h.IdentityState != domain.IdentityStateQuarantined || h.QuarantinedChunks != 1 || len(h.FencedRefs) != 1 {
		t.Fatalf("a header's correction lifted its chunk's quarantine: %+v", h)
	}
	e.correct(t, kindChunk, true, "")
	if h := e.header(t, "v"); h.IdentityState != "" || len(h.FencedRefs) != 1 || h.LegacyIncarnation == "" {
		t.Fatalf("corrected header: %+v", h)
	}
}

// Whole verification returns the job to enrollment when a header's availability disagrees with
// what enrollment recorded, either way.
func TestVerifyRefusesQuarantineItsConversionsDoNotExplain(t *testing.T) {
	for name, c := range map[string]struct {
		quarantined []metav1.InventoryItemKind
		tamper      func(*domain.IdentityHeader)
	}{
		"unexplained header quarantine": {nil, func(h *domain.IdentityHeader) {
			h.IdentityState = domain.IdentityStateQuarantined
		}},
		"available volume with a quarantined chunk": {[]metav1.InventoryItemKind{kindChunk}, func(h *domain.IdentityHeader) {
			h.IdentityState, h.QuarantinedChunks = "", 0
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := beginEnrollment(t, seedFencedVolume(t))
			e.enroll(t, "needs review", c.quarantined...)
			ctx := context.Background()
			h := e.header(t, "v")
			c.tamper(&h)
			b, err := domain.EncodeIdentityHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := e.store.Txn(ctx, nil, []kv.Op{{Key: volumeKey("v"), Value: b}}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			var cursor []byte
			for range 64 {
				page, err := e.s.VerifyStoreEnrollment(ctx, &metav1.VerifyStoreEnrollmentRequest{Operation: e.op, ExpectedRevision: e.rev, Cursor: cursor, Limit: 16})
				if err != nil {
					t.Fatal(err)
				}
				if page.Complete {
					t.Fatal("verification accepted it")
				}
				if page.Status.GetState() == 2 { // back to enrolling
					return
				}
				e.rev, cursor = page.Revision, page.NextCursor
			}
			t.Fatal("verification never ended")
		})
	}
}

func TestVerifyReadsTheLargestConversionRecord(t *testing.T) {
	e := beginEnrollment(t, func(_ *Service, store kv.KV) { seedLegacyVolume(t, store, "v", "a", 1) })
	e.enroll(t, strings.Repeat("r", 1500), kindHeader)
	if status, _ := verifyAll(t, e.s, e.op, e.rev); status.QuarantinedCount != 1 {
		t.Fatalf("verify: %+v", status)
	}
	if got := verifyBound(0, prefix+"store-conversion/"); got != maxConversionRecordBytes {
		t.Fatalf("verify bound %d", got)
	}
}

func TestEnrollmentWithAnExistingStoreLifetimeCompletes(t *testing.T) {
	uuid := testStoreUUID("a")
	e := beginEnrollment(t, func(_ *Service, store kv.KV) {
		life, err := domain.EncodeStoreLifetime(domain.StoreLifetime{Schema: domain.LifetimeSchema, Generation: 1, LastUUID: &uuid})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := store.Txn(context.Background(), nil, []kv.Op{{Key: storeLifetimeKey("a"), Value: life}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		seedLegacyVolume(t, store, "v", "a", 1)
	})
	// One item a batch, so the node's conversion is stored before the lifetime's turn.
	e.status, e.rev = enrollAll(t, e.s, e.op, e.status, e.rev, e.items, "a", true, "")
	verifyAll(t, e.s, e.op, e.rev)
}

func TestDrainCountsAQuarantinedChunkWithUnknownReplicas(t *testing.T) {
	e := beginEnrollment(t, func(_ *Service, store kv.KV) { seedLegacyVolume(t, store, "v", "a", 1) })
	e.enroll(t, "needs review", kindChunk)
	if n, _, err := e.s.countDrainChunks(context.Background(), "a", true); err != nil || n != 1 {
		t.Fatalf("replicas that may be on a: %d %v", n, err)
	}
}
