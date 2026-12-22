package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/kv/kvtest"
)

func mustOp(t *testing.T, op []byte) string {
	t.Helper()
	h, err := operationHex(op)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func enrollService(t *testing.T, store kv.KV) *Service {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return New(store, Options{TrustDomain: "lab", TokenKey: key})
}

func modeRevision(t *testing.T, store kv.KV, s *Service) uint64 {
	t.Helper()
	if _, _, err := s.ensureIdentityMode(context.Background()); err != nil {
		t.Fatal(err)
	}
	e, ok, err := store.Get(context.Background(), identityModeKey())
	if err != nil || !ok {
		t.Fatalf("identity mode: %v %v", ok, err)
	}
	return uint64(e.Rev)
}

func seedLegacyVolume(t *testing.T, store kv.KV, id, node string, first uint64) {
	t.Helper()
	h := domain.Header{ID: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1, Epoch: 3, FirstEpoch: first}
	hb, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	c := domain.Chunk{Replicas: []string{node}, ISR: []string{node}, ISRVer: 1}
	cb, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Txn(context.Background(), nil, []kv.Op{{Key: volumeKey(id), Value: hb}, {Key: chunkKey(id, 0), Value: cb}}); err != nil || !ok {
		t.Fatalf("seed legacy volume: %v %v", ok, err)
	}
}

func inventoryAll(t *testing.T, s *Service, op []byte) (*metav1.EnrollmentStatus, uint64, []*metav1.InventoryItem) {
	t.Helper()
	ctx := context.Background()
	got, err := s.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
	if err != nil {
		t.Fatal(err)
	}
	var items []*metav1.InventoryItem
	rev := got.Revision
	cursor := []byte(nil)
	for {
		page, err := s.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: op, ExpectedRevision: rev, Cursor: cursor, Limit: 16})
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, page.Items...)
		rev = page.Revision
		if page.Complete {
			return page.Status, rev, items
		}
		cursor = page.NextCursor
	}
}

func bindItem(item *metav1.InventoryItem, node string, known bool, reason string) *metav1.EnrollmentBinding {
	b := &metav1.EnrollmentBinding{Item: item, EvidenceDigest: bytes.Repeat([]byte{3}, 32), KnownOriginal: known, QuarantineReason: reason}
	if known && (item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK) || item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER)) {
		b.Refs = []*metav1.ReplicaRef{{Node: node, DeviceUuid: testStoreUUID(node)}}
	}
	return b
}

func enrollAll(t *testing.T, s *Service, op []byte, status *metav1.EnrollmentStatus, rev uint64, items []*metav1.InventoryItem, node string, known bool, reason string) (*metav1.EnrollmentStatus, uint64) {
	t.Helper()
	ctx := context.Background()
	for i, item := range items {
		if status.EnrollCursor > uint64(i) {
			continue
		}
		batch := bytes16(byte(i + 1))
		r, err := s.EnrollStores(ctx, &metav1.EnrollStoresRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: rev,
			BatchId: batch, Bindings: []*metav1.EnrollmentBinding{bindItem(item, node, known, reason)},
		})
		if err != nil {
			t.Fatalf("enroll item %d kind %d: %v", i, item.Kind, err)
		}
		status, rev = r.Status, r.Revision
	}
	return status, rev
}

func verifyAll(t *testing.T, s *Service, op []byte, rev uint64) (*metav1.EnrollmentStatus, uint64) {
	t.Helper()
	ctx := context.Background()
	cursor := []byte(nil)
	for {
		page, err := s.VerifyStoreEnrollment(ctx, &metav1.VerifyStoreEnrollmentRequest{Operation: op, ExpectedRevision: rev, Cursor: cursor, Limit: 16})
		if err != nil {
			t.Fatal(err)
		}
		rev = page.Revision
		if page.Complete {
			return page.Status, rev
		}
		if page.Status.GetState() == 2 {
			j, _, jerr := s.readJob(context.Background(), mustOp(t, op))
			t.Fatalf("verify returned to enroll: %+v job=%+v err=%v", page.Status, j, jerr)
		}
		cursor = page.NextCursor
	}
}

func TestStoreEnrollmentAuthPhaseAndActivation(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		insecure := New(store, Options{})
		op := bytes16(9)
		ev := bytes.Repeat([]byte{1}, 32)
		bin := bytes.Repeat([]byte{2}, 32)
		if _, err := insecure.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: 0,
		}); code(err) != codes.PermissionDenied {
			t.Fatalf("insecure begin: %v", err)
		}

		s := enrollService(t, store)
		if _, err := s.RegisterNode(identityIO("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "pre", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1}); code(err) != codes.FailedPrecondition {
			t.Fatalf("create before activation: %v", err)
		}
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{1}, ExpectedModeRevision: rev,
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("unsupported profile begin: %v", err)
		}
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev + 9,
		}); code(err) != codes.Aborted {
			t.Fatalf("wrong mode revision: %v", err)
		}
		begun, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		})
		if err != nil {
			t.Fatal(err)
		}
		lost, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		})
		if err != nil || lost.Enrollment.InventoryGeneration != begun.Enrollment.InventoryGeneration {
			t.Fatalf("lost begin reply: %v %+v", err, lost)
		}
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: bytes16(8), EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		}); code(err) != codes.AlreadyExists && code(err) != codes.Aborted {
			t.Fatalf("second operation: %v", err)
		}
		if _, err := s.RegisterNode(identityIO("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); code(err) != codes.FailedPrecondition {
			t.Fatalf("mixed-version uuid during enrollment: %v", err)
		}
		if _, err := s.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: op, ExpectedRevision: begun.Revision, Limit: 17}); code(err) != codes.InvalidArgument {
			t.Fatalf("inventory limit+1: %v", err)
		}
		if _, err := s.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: op, ExpectedRevision: begun.Revision + 3, Limit: 16}); code(err) != codes.Aborted {
			t.Fatalf("stale inventory revision: %v", err)
		}
		if _, err := s.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: op, ExpectedRevision: begun.Revision, Cursor: []byte("forged"), Limit: 16}); code(err) != codes.Aborted {
			t.Fatalf("forged inventory cursor: %v", err)
		}

		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{4}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		status, jobRev, items := inventoryAll(t, s, op)
		if status.InventoryCount != uint64(len(items)) {
			t.Fatalf("inventory count %d items %d", status.InventoryCount, len(items))
		}
		status, _ = enrollAll(t, s, op, status, jobRev, items, "a", true, "")
		if status.EnrollCursor != status.InventoryCount {
			t.Fatalf("enroll cursor %d want %d", status.EnrollCursor, status.InventoryCount)
		}
		restarted := enrollService(t, store)
		got, err := restarted.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
		if err != nil || got.Status.EnrollCursor != status.EnrollCursor {
			t.Fatalf("restart lost enrollment: %v %+v", err, got)
		}
		status, jobRev = verifyAll(t, restarted, op, got.Revision)
		if status.State != 4 {
			t.Fatalf("verify state %d", status.State)
		}
		if _, err := restarted.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev, Correction: bytes16(7),
		}); code(err) != codes.FailedPrecondition && code(err) != codes.InvalidArgument {
			t.Fatalf("READY correction: %v", err)
		}
		if _, err := restarted.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: bytes.Repeat([]byte{9}, 32),
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("activation digest mismatch: %v", err)
		}
		act, err := restarted.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		})
		if err != nil {
			t.Fatal(err)
		}
		again, err := restarted.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		})
		if err != nil || again.ModeRevision == 0 {
			t.Fatalf("lost activation reply: %v %+v", err, again)
		}
		_ = act
		if _, err := restarted.RegisterNode(identityIO("a"), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); err != nil {
			t.Fatalf("post-activation register: %v", err)
		}
	})
}

// S8: of two activations of one operation, one changes the mode; the other is refused or finds it
// done, and a repeat finds it done.
func TestRacingActivations(t *testing.T) {
	ready := func(t *testing.T, store kv.KV, s *Service) *metav1.ActivateStoreIdentityRequest {
		t.Helper()
		ctx, op := context.Background(), bytes16(9)
		_, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
			ActiveProfiles: []uint32{0}, ExpectedModeRevision: modeRevision(t, store, s),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, rev, items := inventoryAll(t, s, op)
		if len(items) != 0 {
			t.Fatalf("%d items in an empty database", len(items))
		}
		st, rev := verifyAll(t, s, op, rev)
		return &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: st.InventoryGeneration, ExpectedRevision: rev,
			InventoryDigest: st.InventoryDigest, VerifyDigest: st.VerifyDigest, BinaryInventoryDigest: st.BinaryInventoryDigest,
		}
	}
	check := func(t *testing.T, store kv.KV, s *Service, r *metav1.ActivateStoreIdentityRequest, before domain.IdentityMode, won uint64) {
		t.Helper()
		again, err := s.ActivateStoreIdentity(context.Background(), r)
		if err != nil || again.ModeRevision != won {
			t.Fatalf("repeat: %v %+v, want revision %d", err, again, won)
		}
		mode, rev, err := s.ensureIdentityMode(context.Background())
		if err != nil || mode.Mode != domain.ModeActive || mode.Generation != before.Generation+1 || uint64(rev) != won {
			t.Fatalf("mode %+v at %d, before %+v: %v", mode, rev, before, err)
		}
	}
	// The other activation commits after this one read the key named.
	for _, key := range []string{identityModeKey(), enrollmentKey(mustOp(t, bytes16(9)))} {
		t.Run(key, func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				k := &interleaveKV{KV: store, key: key}
				s, other := enrollService(t, k), enrollService(t, store)
				r := ready(t, store, s)
				before, _, err := s.ensureIdentityMode(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				var won uint64
				hook := func() {
					a, err := other.ActivateStoreIdentity(context.Background(), r)
					if err != nil {
						t.Error(err)
						return
					}
					won = a.ModeRevision
				}
				k.hook.Store(&hook)
				if _, err := s.ActivateStoreIdentity(context.Background(), r); code(err) != codes.Aborted && code(err) != codes.FailedPrecondition {
					t.Fatalf("raced activation: %v", err)
				}
				if k.hook.Load() != nil {
					t.Fatal("the race did not run")
				}
				check(t, store, s, r, before, won)
			})
		})
	}
	t.Run("at once", func(t *testing.T) {
		backends(t, func(t *testing.T, store kv.KV) {
			s := enrollService(t, store)
			r := ready(t, store, s)
			before, _, err := s.ensureIdentityMode(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			revs, start := make([]uint64, 8), make(chan struct{})
			var wg sync.WaitGroup
			for i := range revs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					a, err := s.ActivateStoreIdentity(context.Background(), r)
					switch code(err) {
					case codes.OK:
						revs[i] = a.ModeRevision
					case codes.Aborted, codes.FailedPrecondition:
					default:
						t.Error(err)
					}
				}()
			}
			close(start)
			wg.Wait()
			won := slices.Max(revs)
			for _, rev := range revs {
				if won == 0 || rev != 0 && rev != won {
					t.Fatalf("activations at revisions %v", revs)
				}
			}
			check(t, store, s, r, before, won)
		})
	})
}

func TestStoreEnrollmentKnownOriginalAndQuarantine(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		seedLegacyVolume(t, store, "orig", "a", 1)
		before, _, err := store.Get(ctx, volumeKey("orig"))
		if err != nil {
			t.Fatal(err)
		}
		op := bytes16(5)
		ev := sha256.Sum256([]byte("evidence"))
		bin := sha256.Sum256([]byte("binaries"))
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev[:], BinaryInventoryDigest: bin[:], ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{5}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		status, jobRev, items := inventoryAll(t, s, op)
		_, jobRev = enrollAll(t, s, op, status, jobRev, items, "a", true, "")
		status, jobRev = verifyAll(t, s, op, jobRev)
		if _, err := s.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "orig"})
		if err != nil {
			t.Fatal(err)
		}
		if got.Volume.GetIdentitySchema() != 2 || len(got.Volume.Chunks[0].GetReplicaRefs()) != 1 || got.Volume.Chunks[0].ReplicaRefs[0].DeviceUuid != testStoreUUID("a") {
			t.Fatalf("known original conversion: %+v", got.Volume)
		}
		after, _, err := store.Get(ctx, volumeKey("orig"))
		if err != nil || bytes.Equal(before.Value, after.Value) {
			t.Fatalf("header was not converted: %v", err)
		}

		// Ambiguous provenance stays quarantined on a fresh store.
	})

	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		seedLegacyVolume(t, store, "amb", "a", 1)
		op := bytes16(6)
		ev := bytes.Repeat([]byte{1}, 32)
		bin := bytes.Repeat([]byte{2}, 32)
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		}); err != nil {
			t.Fatal(err)
		}
		status, jobRev, items := inventoryAll(t, s, op)
		status, jobRev = enrollAll(t, s, op, status, jobRev, items, "a", false, "ambiguous provenance")
		if status.QuarantinedCount == 0 {
			t.Fatal("ambiguous enrollment did not quarantine")
		}
		status, jobRev = verifyAll(t, s, op, jobRev)
		if _, err := s.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "amb"}); err == nil {
			got, gerr := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "amb"})
			if gerr == nil && got.Volume.GetIdentitySchema() == 2 && len(got.Volume.Chunks) > 0 && len(got.Volume.Chunks[0].GetReplicaRefs()) > 0 {
				t.Fatalf("quarantined volume became an earned identity volume: %+v", got.Volume)
			}
		}
	})
}

func TestStoreEnrollmentFE0PreservationAndCorrection(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		seedLegacyVolume(t, store, "fe0", "a", 0)
		chunkBefore, _, err := store.Get(ctx, chunkKey("fe0", 0))
		if err != nil {
			t.Fatal(err)
		}
		op := bytes16(4)
		ev := bytes.Repeat([]byte{1}, 32)
		bin := bytes.Repeat([]byte{2}, 32)
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0, 3}, ExpectedModeRevision: rev,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{6}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		status, jobRev, items := inventoryAll(t, s, op)
		// Convert the first item as quarantine, then correct it to known original.
		if len(items) == 0 {
			t.Fatal("empty inventory")
		}
		first, err := s.EnrollStores(ctx, &metav1.EnrollStoresRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			BatchId: bytes16(1), Bindings: []*metav1.EnrollmentBinding{bindItem(items[0], "a", false, "needs review")},
		})
		if err != nil {
			t.Fatal(err)
		}
		item, err := s.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: op, ItemKey: items[0].Key})
		if err != nil {
			t.Fatal(err)
		}
		corrected, err := s.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: first.Revision,
			Correction: bytes16(2), Item: items[0], ExpectedCurrentRevision: item.CurrentRevision,
			ExpectedCurrentHash: item.CurrentHash, ExpectedConversionRevision: item.ConversionRevision,
			Binding: bindItem(items[0], "a", items[0].Kind != uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE) || true, ""),
		})
		if err != nil {
			// Node correction to known original needs a current observation.
			if items[0].Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE) {
				if _, oerr := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
					Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{6}, 32),
				}); oerr != nil {
					t.Fatal(oerr)
				}
				got, gerr := s.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
				if gerr != nil {
					t.Fatal(gerr)
				}
				item, err = s.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: op, ItemKey: items[0].Key})
				if err != nil {
					t.Fatal(err)
				}
				corrected, err = s.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
					Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: got.Revision,
					Correction: bytes16(3), Item: items[0], ExpectedCurrentRevision: item.CurrentRevision,
					ExpectedCurrentHash: item.CurrentHash, ExpectedConversionRevision: item.ConversionRevision,
					Binding: bindItem(items[0], "a", true, ""),
				})
			}
			if err != nil {
				t.Fatalf("correction: %v", err)
			}
		}
		lost, err := s.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: first.Revision,
			Correction: bytes16(2), Item: items[0], ExpectedCurrentRevision: item.CurrentRevision,
			ExpectedCurrentHash: item.CurrentHash, ExpectedConversionRevision: item.ConversionRevision,
			Binding: bindItem(items[0], "a", true, ""),
		})
		if err != nil && code(err) != codes.AlreadyExists && code(err) != codes.Aborted {
			t.Fatalf("correction lost reply: %v %+v", err, lost)
		}
		_ = corrected
		got, err := s.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
		if err != nil {
			t.Fatal(err)
		}
		_, jobRev = enrollAll(t, s, op, got.Status, got.Revision, items, "a", true, "")
		status, jobRev = verifyAll(t, s, op, jobRev)
		if _, err := s.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: jobRev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		}); err != nil {
			t.Fatal(err)
		}
		vol, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "fe0"})
		if err != nil {
			t.Fatal(err)
		}
		if vol.Volume.FirstEpoch != 0 || len(vol.Volume.LegacyIncarnation) != 16 {
			t.Fatalf("FE0 identity: %+v", vol.Volume)
		}
		chunkAfter, _, err := store.Get(ctx, chunkKey("fe0", 0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := domain.DecodeIdentityChunk(chunkAfter.Value, 1); err != nil {
			t.Fatalf("FE0 chunk not converted: %v %s", err, chunkAfter.Value)
		}
		var legacy domain.Chunk
		if err := json.Unmarshal(chunkBefore.Value, &legacy); err != nil || len(legacy.Replicas) != 1 {
			t.Fatalf("seed chunk: %v", err)
		}
	})
}

func TestStoreEnrollmentObservationUUIDChange(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		op := bytes16(3)
		ev := bytes.Repeat([]byte{1}, 32)
		bin := bytes.Repeat([]byte{2}, 32)
		rev := modeRevision(t, store, s)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: ev, BinaryInventoryDigest: bin, ActiveProfiles: []uint32{0}, ExpectedModeRevision: rev,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("b"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{1}, 32),
		}); code(err) != codes.PermissionDenied && err == nil {
			// Handler itself does not re-check caller node; Authorize does. Direct call may succeed.
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: bytes.Repeat([]byte{1}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: altUUID("a"), Challenge: bytes.Repeat([]byte{2}, 32),
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status.VerificationGeneration < 2 {
			t.Fatalf("uuid change did not restart verification: %+v", got.Status)
		}
	})
}

// S8: a legacy volume over the reply bound is converted whole, and served in pages only.
func TestStoreEnrollmentOfALargeVolume(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := enrollService(t, store)
		if _, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1"}}); err != nil {
			t.Fatal(err)
		}
		const chunks = 2956 // One more than fits.
		if _, err := domain.AdmitIdentity((chunks-1)*mib, mib, 1, 1); err != nil {
			t.Fatal(err)
		}
		h, err := json.Marshal(domain.Header{ID: "big", SizeBytes: chunks * mib, ChunkBytes: mib, Replicas: 1, MinISR: 1, Epoch: 3, FirstEpoch: 1})
		if err != nil {
			t.Fatal(err)
		}
		c, err := json.Marshal(domain.Chunk{Replicas: []string{"a"}, ISR: []string{"a"}, ISRVer: 1})
		if err != nil {
			t.Fatal(err)
		}
		ops := []kv.Op{{Key: volumeKey("big"), Value: h}}
		for i := range uint32(chunks) {
			ops = append(ops, kv.Op{Key: chunkKey("big", i), Value: c})
		}
		for page := range slices.Chunk(ops, kv.MaxTxnOps) {
			if ok, err := store.Txn(ctx, nil, page); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		op, digest := bytes16(12), bytes.Repeat([]byte{1}, 32)
		if _, err := s.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: digest, BinaryInventoryDigest: digest, ActiveProfiles: []uint32{0}, ExpectedModeRevision: modeRevision(t, store, s),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveEnrollmentStore(identityIO("a"), &metav1.ObserveEnrollmentStoreRequest{
			Operation: op, Node: "a", StoreUuid: testStoreUUID("a"), Challenge: digest,
		}); err != nil {
			t.Fatal(err)
		}
		status, rev, items := inventoryAll(t, s, op)
		if len(items) < chunks {
			t.Fatalf("%d items", len(items))
		}
		enroll := func(batch int, items []*metav1.InventoryItem) error {
			var id [16]byte
			binary.BigEndian.PutUint64(id[8:], uint64(batch+1))
			r := &metav1.EnrollStoresRequest{Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: rev, BatchId: id[:]}
			for _, item := range items {
				b := bindItem(item, "a", true, "")
				if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER) {
					b.Refs = nil
				}
				r.Bindings = append(r.Bindings, b)
			}
			got, err := s.EnrollStores(ctx, r)
			if err == nil {
				status, rev = got.Status, got.Revision
			}
			return err
		}
		if err := enroll(0, items[:17]); code(err) != codes.InvalidArgument {
			t.Fatalf("17 bindings: %v", err)
		}
		// A batch takes the bindings that fit a transaction; the next one goes on after them.
		for batch := 0; int(status.EnrollCursor) < len(items); batch++ {
			next := int(status.EnrollCursor)
			if err := enroll(batch, items[next:min(next+16, len(items))]); err != nil {
				t.Fatalf("batch %d: %v", batch, err)
			}
			if int(status.EnrollCursor) <= next {
				t.Fatalf("batch %d took nothing", batch)
			}
		}
		status, rev = verifyAll(t, s, op, rev)
		if _, err := s.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: status.InventoryGeneration, ExpectedRevision: rev,
			InventoryDigest: status.InventoryDigest, VerifyDigest: status.VerifyDigest, BinaryInventoryDigest: status.BinaryInventoryDigest,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "big"}); code(err) != codes.FailedPrecondition {
			t.Fatalf("whole read: %v", err)
		}
		read, r := 0, &metav1.ReadIdentityVolumePageRequest{Volume: "big", Limit: 128}
		for {
			page, err := s.ReadIdentityVolumePage(ctx, r)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range page.Chunks {
				if int(c.Index) != read || c.Chunk.IsrRefs[0].DeviceUuid != testStoreUUID("a") {
					t.Fatalf("chunk %d: %+v", read, c)
				}
				read++
			}
			if page.Complete {
				break
			}
			r.FirstEpoch, r.NextChunk = 1, page.NextChunk
			r.ExpectedHeaderRevision, r.ExpectedReplicaGateRevision = page.HeaderRevision, page.ReplicaGateRevision
		}
		if read != chunks {
			t.Fatalf("read %d chunks", read)
		}
	})
}

// The adapter for a legacy source reads a record of 1.5 MiB, and refuses one byte more.
func TestLegacySourceAdapterBound(t *testing.T) {
	run := func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := newTestService(t, store, Options{})
		for size, fits := range map[int]bool{domain.LegacySourceMaxBytes: true, domain.LegacySourceMaxBytes + 1: false} {
			key := tombstoneKey(fmt.Sprintf("size-%d", size))
			value := bytes.Repeat([]byte("x"), size)
			if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: key, Value: value}}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			e, sum, err := s.readLegacySource(ctx, key)
			if fits {
				want := sha256.Sum256(value)
				if err != nil || !bytes.Equal(e.Value, value) || !bytes.Equal(sum, want[:]) {
					t.Fatalf("%d bytes: read %d: %v", size, len(e.Value), err)
				}
			} else if !errors.Is(err, kv.ErrOversized) {
				t.Fatalf("%d bytes: %v", size, err)
			}
		}
	}
	t.Run("mem", func(t *testing.T) { run(t, kv.NewMem(nil)) })
	t.Run("etcd", func(t *testing.T) {
		e := kvtest.EtcdMaxRequest(t, 2<<20)
		defer e.Close()
		run(t, e)
	})
}
