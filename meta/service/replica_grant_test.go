package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

func grantFixture(t *testing.T, store kv.KV) (*Service, []byte, *metav1.Volume, []byte) {
	t.Helper()
	s, key := keyedService(t, store)
	addNodes(t, s, "a", "b")
	if _, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "g", SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "g", Node: "a"}); err != nil {
		t.Fatal(err)
	}
	att, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "g", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(att.Token) == 0 {
		t.Fatal("attach issued no token")
	}
	return s, att.Token, att.Volume, key
}

func openGrant(t *testing.T, s *Service, token []byte, vol *metav1.Volume, node string, chunks []uint32) *metav1.OpenReplicaGrantResponse {
	t.Helper()
	n := nodeOf(t, s, node)
	r, err := s.OpenReplicaGrant(identityIO(node), &metav1.OpenReplicaGrantRequest{
		Node: node, StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Volume: vol.Id,
		FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: chunks, Profile: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func finishGrant(t *testing.T, s *Service, node string, open *metav1.OpenReplicaGrantResponse) *metav1.ReplicaGrantProof {
	t.Helper()
	ctx := identityIO(node)
	cursor := open.Cursor
	for {
		page, err := s.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if page.Complete {
			break
		}
		cursor = page.NextCursor
	}
	fin, err := s.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: open.Grant, RequestDigest: open.RequestDigest})
	if err != nil {
		t.Fatal(err)
	}
	return fin.Proof
}

// S2/S3 grant protocol on memory and real etcd.
func TestReplicaGrantProtocol(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, token, vol, key := grantFixture(t, store)
		ctxA := identityIO("a")

		insecure := newTestService(t, kv.NewMem(nil), Options{TokenKey: key})
		if _, err := insecure.OpenReplicaGrant(context.Background(), &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: []uint32{0},
		}); code(err) != codes.PermissionDenied {
			t.Fatalf("insecure grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(identityIO("b"), &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: []uint32{0},
		}); code(err) != codes.PermissionDenied {
			t.Fatalf("other io grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: altUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: []uint32{0},
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("wrong uuid grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch - 1, Session: 1, Token: token, Chunks: []uint32{0},
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("stale epoch grant: %v", err)
		}
		stale, err := captoken.Sign(key, captoken.Claims{Volume: "g", Node: vol.Target, Epoch: vol.Epoch - 1, FirstEpoch: vol.FirstEpoch})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: stale, Chunks: []uint32{0},
		}); code(err) != codes.FailedPrecondition && code(err) != codes.Unauthenticated && code(err) != codes.PermissionDenied {
			t.Fatalf("old token grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: []uint32{0}, Profile: 1,
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("snapshot profile grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: token, Chunks: []uint32{0}, Profile: 2,
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("root profile grant: %v", err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 1, Token: append(append([]byte{}, token...), make([]byte, 5000)...), Chunks: []uint32{0},
		}); code(err) != codes.InvalidArgument {
			t.Fatalf("token bound+1: %v", err)
		}

		open := openGrant(t, s, token, vol, "a", []uint32{0})
		if _, err := s.ReadReplicaGrantPage(identityIO("b"), &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: 0}); code(err) != codes.PermissionDenied {
			t.Fatalf("cross-peer page: %v", err)
		}
		if _, err := s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: 7}); code(err) != codes.Aborted {
			t.Fatalf("forged cursor: %v", err)
		}
		if _, err := s.FinishReplicaGrant(ctxA, &metav1.FinishReplicaGrantRequest{Grant: open.Grant, RequestDigest: open.RequestDigest}); code(err) != codes.Aborted {
			t.Fatalf("partial finish: %v", err)
		}
		page, err := s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: 0})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Assignments) != 1 || page.Assignments[0].Role != metav1.Role_ROLE_INITIAL {
			t.Fatalf("initial role: %+v", page.Assignments)
		}
		again, err := s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: 0})
		if err != nil || !proto.Equal(page, again) {
			t.Fatalf("retry page: %v %+v", err, again)
		}
		if _, err := s.FinishReplicaGrant(ctxA, &metav1.FinishReplicaGrantRequest{Grant: open.Grant, RequestDigest: bytes.Repeat([]byte{9}, 32)}); code(err) != codes.Aborted {
			t.Fatalf("mixed digest: %v", err)
		}

		proof := finishGrant(t, s, "a", open)
		lost, err := s.FinishReplicaGrant(ctxA, &metav1.FinishReplicaGrantRequest{Grant: open.Grant, RequestDigest: open.RequestDigest})
		if err != nil || !proto.Equal(lost.Proof, proof) {
			t.Fatalf("lost finish reply: %v", err)
		}

		chunk := vol.Chunks[0]
		uuid, err := domain.StoreUUIDBytes(testStoreUUID("a"))
		if err != nil {
			t.Fatal(err)
		}
		var op [16]byte
		copy(op[:], chunk.InitialOperation)
		ev := initialEvidence(uuid, vol.FirstEpoch, vol.Epoch, 1, op, 0, vol.Epoch)
		if _, err := s.CompleteInitialReplicas(identityIO("b"), &metav1.CompleteInitialReplicasRequest{
			Volume: "g", FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")},
			StoreGeneration: 1, Grant: open.Grant, InitialOperation: chunk.InitialOperation,
			Rows: []*metav1.InitialCompletion{{Chunk: 0, ExpectedVersion: chunk.IsrVer, DurableEvidence: ev[:]}},
		}); code(err) != codes.PermissionDenied && code(err) != codes.Aborted {
			t.Fatalf("other io complete: %v", err)
		}
		if _, err := s.CompleteInitialReplicas(ctxA, &metav1.CompleteInitialReplicasRequest{
			Volume: "g", FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")},
			StoreGeneration: 1, Grant: open.Grant, InitialOperation: chunk.InitialOperation,
			Rows: []*metav1.InitialCompletion{{Chunk: 0, ExpectedVersion: chunk.IsrVer, DurableEvidence: bytes.Repeat([]byte{1}, 32)}},
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("bad evidence: %v", err)
		}
		done, err := s.CompleteInitialReplicas(ctxA, &metav1.CompleteInitialReplicasRequest{
			Volume: "g", FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")},
			StoreGeneration: 1, Grant: open.Grant, InitialOperation: chunk.InitialOperation,
			Rows: []*metav1.InitialCompletion{{Chunk: 0, ExpectedVersion: chunk.IsrVer, DurableEvidence: ev[:]}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if done.Results[0].Result != metav1.InitialResultCode_INITIAL_RESULT_CODE_APPLIED {
			t.Fatalf("complete: %+v", done)
		}
		replay, err := s.CompleteInitialReplicas(ctxA, &metav1.CompleteInitialReplicasRequest{
			Volume: "g", FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")},
			StoreGeneration: 1, Grant: open.Grant, InitialOperation: chunk.InitialOperation,
			Rows: []*metav1.InitialCompletion{{Chunk: 0, ExpectedVersion: chunk.IsrVer, DurableEvidence: ev[:]}},
		})
		if err != nil || replay.Results[0].Result != metav1.InitialResultCode_INITIAL_RESULT_CODE_ALREADY_EARNED {
			t.Fatalf("consumed replay: %v %+v", err, replay)
		}

		got, err := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "g"})
		if err != nil {
			t.Fatal(err)
		}
		member := openGrant(t, s, token, got.Volume, "a", []uint32{0})
		page, err = s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: member.Grant, Cursor: 0})
		if err != nil {
			t.Fatal(err)
		}
		if page.Assignments[0].Role != metav1.Role_ROLE_MEMBER {
			t.Fatalf("consumed INITIAL reissued: %+v", page.Assignments[0])
		}

		pageOpen := openGrant(t, s, token, got.Volume, "a", []uint32{0})
		if _, err := s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: pageOpen.Grant, Cursor: 0}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "g", Node: "a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FinishReplicaGrant(ctxA, &metav1.FinishReplicaGrantRequest{Grant: pageOpen.Grant, RequestDigest: pageOpen.RequestDigest}); code(err) != codes.Aborted {
			t.Fatalf("finish after header change: %v", err)
		}

		if _, err := s.CancelReplicaGrant(ctxA, &metav1.CancelReplicaGrantRequest{Grant: open.Grant}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant, Cursor: 0}); code(err) != codes.Aborted {
			t.Fatalf("cancelled grant: %v", err)
		}

		restarted, _ := keyedService(t, store)
		if _, err := restarted.ReadReplicaGrantPage(ctxA, &metav1.ReadReplicaGrantPageRequest{Grant: member.Grant, Cursor: 0}); code(err) != codes.Aborted {
			t.Fatalf("grant survived service restart: %v", err)
		}

		if _, err := s.RegisterNode(ctxA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: altUUID("a")}}); err != nil {
			t.Fatal(err)
		}
		heartbeatStore(t, s, "a")
		cur, err := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "g"})
		if err != nil {
			t.Fatal(err)
		}
		att, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "g", Node: "a"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: testStoreUUID("a"), StoreGeneration: 1, Volume: "g",
			FirstEpoch: cur.Volume.FirstEpoch, Epoch: att.Volume.Epoch, Session: 2, Token: att.Token, Chunks: []uint32{0},
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("generation ABA grant: %v", err)
		}
	})
}

func TestReplicaGrantCapacityAndRows(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, token, vol, _ := grantFixture(t, store)
		ctxA := identityIO("a")
		var held []*metav1.OpenReplicaGrantResponse
		for i := 0; i < grantMaxRecords; i++ {
			n := nodeOf(t, s, "a")
			r, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
				Node: "a", StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Volume: vol.Id,
				FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: uint64(i + 1), Token: token, Chunks: []uint32{0},
			})
			if err != nil {
				t.Fatalf("grant %d: %v", i, err)
			}
			held = append(held, r)
		}
		n := nodeOf(t, s, "a")
		if _, err := s.OpenReplicaGrant(ctxA, &metav1.OpenReplicaGrantRequest{
			Node: "a", StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Volume: vol.Id,
			FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Session: 999, Token: token, Chunks: []uint32{0},
		}); err == nil {
			t.Fatal("grant cap+1 accepted")
		} else if code(err) != codes.ResourceExhausted && code(err) != codes.Unavailable {
			t.Fatalf("grant cap+1: %v", err)
		}
		for _, g := range held {
			_, _ = s.CancelReplicaGrant(ctxA, &metav1.CancelReplicaGrantRequest{Grant: g.Grant})
		}

		rows := make([]*metav1.InitialCompletion, 33)
		for i := range rows {
			rows[i] = &metav1.InitialCompletion{Chunk: uint32(i), DurableEvidence: bytes.Repeat([]byte{1}, 32)}
		}
		if _, err := s.CompleteInitialReplicas(ctxA, &metav1.CompleteInitialReplicasRequest{
			Volume: "g", FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, Ref: &metav1.ReplicaRef{Node: "a", DeviceUuid: testStoreUUID("a")},
			StoreGeneration: 1, Grant: bytes.Repeat([]byte{1}, 32), InitialOperation: bytes16(1), Rows: rows,
		}); code(err) != codes.InvalidArgument {
			t.Fatalf("33 completion rows: %v", err)
		}
	})
}

// completable creates volume "g" of n chunks on a and b, attached to a, and returns a finished
// grant of node a with the completion of every row.
func completable(t *testing.T, s *Service, n int) (*metav1.Volume, *metav1.CompleteInitialReplicasRequest) {
	t.Helper()
	ctx := context.Background()
	addNodes(t, s, "a", "b")
	if _, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "g", SizeBytes: uint64(n) * mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	att, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "g", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	return att.Volume, completion(t, s, "a", att.Volume, att.Token)
}

// completion returns the completion of every chunk of vol by node, under a finished grant.
func completion(t *testing.T, s *Service, node string, vol *metav1.Volume, token []byte) *metav1.CompleteInitialReplicasRequest {
	t.Helper()
	uuid, err := domain.StoreUUIDBytes(testStoreUUID(node))
	if err != nil {
		t.Fatal(err)
	}
	r := &metav1.CompleteInitialReplicasRequest{
		Volume: vol.Id, FirstEpoch: vol.FirstEpoch, Epoch: vol.Epoch, StoreGeneration: 1,
		Ref:              &metav1.ReplicaRef{Node: node, DeviceUuid: testStoreUUID(node)},
		InitialOperation: vol.Chunks[0].InitialOperation,
	}
	var chunks []uint32
	for i, c := range vol.Chunks {
		var op [16]byte
		copy(op[:], c.InitialOperation)
		ev := initialEvidence(uuid, vol.FirstEpoch, vol.Epoch, 1, op, uint32(i), vol.Epoch)
		chunks = append(chunks, uint32(i))
		r.Rows = append(r.Rows, &metav1.InitialCompletion{Chunk: uint32(i), ExpectedVersion: c.IsrVer, DurableEvidence: ev[:]})
	}
	open := openGrant(t, s, token, vol, node, chunks)
	finishGrant(t, s, node, open)
	r.Grant = open.Grant
	return r
}

func pendingRefs(t *testing.T, s *Service) (pending []int, versions []uint64) {
	t.Helper()
	got, err := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "g"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got.Volume.Chunks {
		pending, versions = append(pending, len(c.InitialPendingRefs)), append(versions, c.IsrVer)
	}
	return pending, versions
}

// S3: the largest completion is one transaction of b+4 compares and b+1 writes.
func TestCompleteInitialReplicasOf32Rows(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		const rows = 32
		bounds := &txnBoundsKV{KV: store}
		s, _ := keyedService(t, bounds)
		vol, r := completable(t, s, rows)
		done, err := s.CompleteInitialReplicas(identityIO("a"), r)
		if err != nil || len(done.Results) != rows {
			t.Fatalf("%d results: %v", len(done.GetResults()), err)
		}
		if cmps, ops := bounds.lastCmps.Load(), bounds.lastOps.Load(); cmps != rows+4 || ops != rows+1 {
			t.Fatalf("%d compares, %d writes", cmps, ops)
		}
		pending, versions := pendingRefs(t, s)
		for i := range rows {
			if done.Results[i].Result != metav1.InitialResultCode_INITIAL_RESULT_CODE_APPLIED || pending[i] != 1 || versions[i] != vol.Chunks[i].IsrVer+1 {
				t.Fatalf("chunk %d: %v, %d pending, version %d", i, done.Results[i], pending[i], versions[i])
			}
		}
	})
}

// S3: an epoch or a chunk version that changes between a completion's reads and its transaction
// refuses the whole batch.
func TestCompleteInitialReplicasRaces(t *testing.T) {
	for race, want := range map[string]string{"epoch": "completion epoch", "version": "chunk version"} {
		t.Run(race, func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				ctx := context.Background()
				k := &interleaveKV{KV: store, key: chunkKey("g", 1)}
				s, _ := keyedService(t, k)
				_, r := completable(t, s, 2)
				after := []int{2, 2}
				hook := func() {
					if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "g", Node: "a"}); err != nil {
						t.Error(err)
					}
				}
				if race == "version" {
					// b earns its own copy of chunk 1 meanwhile.
					att, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "g", Node: "a"})
					if err != nil {
						t.Fatal(err)
					}
					r = completion(t, s, "a", att.Volume, att.Token)
					other := completion(t, s, "b", att.Volume, att.Token)
					other.Rows = other.Rows[1:]
					after = []int{2, 1}
					hook = func() {
						if _, err := s.CompleteInitialReplicas(identityIO("b"), other); err != nil {
							t.Error(err)
						}
					}
				}
				k.hook.Store(&hook)
				_, err := s.CompleteInitialReplicas(identityIO("a"), r)
				if code(err) != codes.Aborted || !strings.Contains(err.Error(), want) {
					t.Fatalf("raced completion: %v", err)
				}
				if k.hook.Load() != nil {
					t.Fatal("the race did not run")
				}
				if pending, _ := pendingRefs(t, s); !slices.Equal(pending, after) {
					t.Fatalf("a refused batch changed rows: %v", pending)
				}
			})
		})
	}
}

// S3: a grant past its lifetime is gone for every call that names it.
func TestExpiredReplicaGrant(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		_, r := completable(t, s, 2)
		ctx := identityIO("a")
		table := s.grants()
		table.mu.Lock()
		g := table.records[hex.EncodeToString(r.Grant)]
		g.deadline = time.Now().Add(-time.Millisecond)
		digest := bytes.Clone(g.digest[:])
		table.mu.Unlock()

		if _, err := s.CompleteInitialReplicas(ctx, r); code(err) != codes.Aborted {
			t.Fatalf("completion: %v", err)
		}
		if _, err := s.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: r.Grant}); code(err) != codes.Aborted {
			t.Fatalf("page: %v", err)
		}
		if _, err := s.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: r.Grant, RequestDigest: digest}); code(err) != codes.Aborted {
			t.Fatalf("finish: %v", err)
		}
		if pending, _ := pendingRefs(t, s); !slices.Equal(pending, []int{2, 2}) {
			t.Fatalf("an expired grant completed rows: %v", pending)
		}
		table.mu.Lock()
		defer table.mu.Unlock()
		if len(table.records) != 0 || table.bytes != 0 {
			t.Fatalf("the expired grant is still charged: %d records, %d bytes", len(table.records), table.bytes)
		}
	})
}
