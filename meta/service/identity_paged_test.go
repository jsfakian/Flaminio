package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"slices"
	"testing"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/kv/kvtest"
	"github.com/flaminio/flaminio/pkg/captoken"
)

const pagedChunks = 300

// pagedVolume stores a volume that enrollment converted from the old format: 300 chunks on a and
// b, of first epoch 0 with a legacy incarnation when legacy is set.
func pagedVolume(t *testing.T, s *Service, id string, legacy string) domain.IdentityHeader {
	t.Helper()
	ctx := context.Background()
	if _, err := create(s, id, pagedChunks, 2, 1); err != nil {
		t.Fatal(err)
	}
	h, rev, err := s.readIdentityHeader(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	h.PagedLegacy = true
	if legacy != "" {
		h.FirstEpoch, h.LegacyIncarnation = 0, legacy
	}
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.kv.Txn(ctx, []kv.Cmp{{Key: volumeKey(id), Rev: rev}}, []kv.Op{{Key: volumeKey(id), Value: b}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	return h
}

func attachPaged(t *testing.T, s *Service, id, node, legacy string) *metav1.AttachIdentityVolumeResponse {
	t.Helper()
	r, err := s.AttachIdentityVolume(identityIO(node), &metav1.AttachIdentityVolumeRequest{
		Volume: id, Node: node, AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(legacy),
		UseProfile: metav1.UseProfile_USE_PROFILE_RAW,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// S8: a volume over the reply bound is read in pages of one header and gate, both backends.
func TestPagedIdentityReadAndAttach(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, key := keyedService(t, store)
		addNodes(t, s, "a", "b")
		legacy := testStoreUUID("incarnation")
		pagedVolume(t, s, "p", legacy)
		ctx := identityIO("a")
		read := func(next, limit uint32, at *metav1.ReadIdentityVolumePageResponse) (*metav1.ReadIdentityVolumePageResponse, error) {
			r := &metav1.ReadIdentityVolumePageRequest{Volume: "p", NextChunk: next, Limit: limit, LegacyIncarnation: uuidBytes(legacy)}
			if at != nil {
				r.ExpectedHeaderRevision, r.ExpectedReplicaGateRevision = at.HeaderRevision, at.ReplicaGateRevision
			}
			return s.ReadIdentityVolumePage(ctx, r)
		}

		att := attachPaged(t, s, "p", "a", legacy)
		if att.Header.Target != "a" || len(att.Header.Chunks) != 0 {
			t.Fatalf("attach header: %+v", att.Header)
		}
		claims, err := captoken.Verify(key.Public().(ed25519.PublicKey), att.Token)
		if err != nil || claims.Volume != "p" || claims.Epoch != att.Header.Epoch || claims.FirstEpoch != 0 ||
			!bytes.Equal(claims.LegacyIncarnation, uuidBytes(legacy)) {
			t.Fatalf("token: %+v %v", claims, err)
		}
		if _, err := s.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{
			Volume: "p", Node: "a", AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(testStoreUUID("other")),
			UseProfile: metav1.UseProfile_USE_PROFILE_RAW,
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("attach of another incarnation: %v", err)
		}
		if _, err := s.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{Volume: "p", Node: "a"}); code(err) != codes.FailedPrecondition {
			t.Fatalf("attach without the identity profile: %v", err)
		}

		first, err := read(0, 128, nil)
		if err != nil || len(first.Chunks) != 128 || first.Complete || first.HeaderRevision != att.HeaderRevision ||
			first.ReplicaGateRevision != att.ReplicaGateRevision {
			t.Fatalf("first page: %d chunks, %v", len(first.GetChunks()), err)
		}
		seen := first.Chunks
		page := first
		for !page.Complete {
			if page, err = read(page.NextChunk, 128, first); err != nil {
				t.Fatal(err)
			}
			seen = append(seen, page.Chunks...)
		}
		for i, c := range seen {
			if c.Index != uint32(i) || len(c.Chunk.ReplicaRefs) != 2 {
				t.Fatalf("chunk %d: %+v", i, c)
			}
		}
		if len(seen) != pagedChunks {
			t.Fatalf("%d chunks", len(seen))
		}

		for name, bad := range map[string]func() error{
			"limit 0":       func() error { _, err := read(0, 0, nil); return err },
			"limit 129":     func() error { _, err := read(0, 129, nil); return err },
			"no predicates": func() error { _, err := read(128, 128, nil); return err },
			"past the end":  func() error { _, err := read(pagedChunks+1, 128, first); return err },
		} {
			if err := bad(); code(err) != codes.InvalidArgument {
				t.Errorf("%s: %v", name, err)
			}
		}

		// A membership change between two pages must not give a mixed volume.
		c := seen[0].Chunk
		changed, err := s.ChangeIsr(ctx, &metav1.ChangeIsrRequest{Volume: "p", Epoch: att.Header.Epoch, Changes: []*metav1.IsrChange{{
			Chunk: 0, ExpectedVer: c.IsrVer, NewIsrRefs: refsOfNodes("a"),
		}}})
		if err != nil || !changed.Applied {
			t.Fatalf("ISR change: %+v %v", changed, err)
		}
		if _, err := read(128, 128, first); code(err) != codes.Aborted {
			t.Fatalf("page after a membership change: %v", err)
		}
		if again, err := read(0, 1, nil); err != nil || len(again.Chunks[0].Chunk.IsrRefs) != 1 {
			t.Fatalf("restarted read: %+v %v", again, err)
		}

		if _, err := create(s, "small", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReadIdentityVolumePage(ctx, &metav1.ReadIdentityVolumePageRequest{Volume: "small", Limit: 1}); code(err) != codes.FailedPrecondition {
			t.Fatalf("paged read of an ordinary volume: %v", err)
		}
		if _, err := s.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{
			Volume: "small", Node: "a", AcceptedIdentityProfile: "identity-v4", UseProfile: metav1.UseProfile_USE_PROFILE_RAW,
		}); code(err) != codes.FailedPrecondition {
			t.Fatalf("paged attach of an ordinary volume: %v", err)
		}
	})
}

// A volume deleted while a page of it is read has changed: it has lost no data.
func TestPagedReadOfAVolumeDeletedMeanwhile(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b")
		pagedVolume(t, s, "p", testStoreUUID("incarnation"))
		deleted := false
		k := &observerKV{KV: store, bounded: func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
			if key == chunkKey("p", 5) && !deleted {
				deleted = true
				if _, err := s.DeleteVolume(bg, &metav1.DeleteVolumeRequest{Id: "p"}); err != nil {
					t.Error(err)
				}
			}
			return call()
		}}
		reader := New(k, Options{})
		if _, err := reader.ReadIdentityVolumePage(bg, &metav1.ReadIdentityVolumePageRequest{Volume: "p", Limit: 128}); !deleted || code(err) != codes.Aborted {
			t.Fatalf("deleted %v: %v", deleted, err)
		}
		if _, err := relocate.ReadVolume(bg, pagedReader{reader}, "p"); code(err) != codes.NotFound {
			t.Fatalf("read again: %v", err)
		}
	})
}

// S3: a grant of more than a page, and what changes between its pages.
func TestReplicaGrantAcrossPages(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b")
		pagedVolume(t, s, "p", "")
		att := attachPaged(t, s, "p", "a", "")
		ctx := identityIO("b")
		all := make([]uint32, pagedChunks)
		for i := range all {
			all[i] = uint32(i)
		}
		open := openGrant(t, s, att.Token, att.Header, "b", all)
		read := func(o *metav1.OpenReplicaGrantResponse, cursor uint32) (*metav1.ReadReplicaGrantPageResponse, error) {
			return s.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: o.Grant, Cursor: cursor})
		}
		first, err := read(open, 0)
		if err != nil || first.Complete || len(first.Assignments) == 0 || proto.Size(first) > 136<<10 {
			t.Fatalf("first page: %d rows, %v", len(first.GetAssignments()), err)
		}
		// Chunk 299 changes: this grant still shows one state, and cannot finish.
		changed, err := s.ChangeIsr(identityIO("a"), &metav1.ChangeIsrRequest{Volume: "p", Epoch: att.Header.Epoch, Changes: []*metav1.IsrChange{{
			Chunk: pagedChunks - 1, ExpectedVer: 0, NewIsrRefs: refsOfNodes("a"),
		}}})
		if err != nil || !changed.Applied {
			t.Fatalf("ISR change: %+v %v", changed, err)
		}
		rows, page := first.Assignments, first
		for !page.Complete {
			if page, err = read(open, page.NextCursor); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, page.Assignments...)
		}
		if last := rows[len(rows)-1]; len(rows) != pagedChunks || last.Role != metav1.Role_ROLE_MEMBER || last.ChunkVersion != 0 {
			t.Fatalf("%d rows, last %+v", len(rows), last)
		}
		finish := func(o *metav1.OpenReplicaGrantResponse, digest []byte) error {
			_, err := s.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: o.Grant, RequestDigest: digest})
			return err
		}
		if err := finish(open, open.RequestDigest); code(err) != codes.Aborted {
			t.Fatalf("finish after a membership change: %v", err)
		}

		// A new grant reads the change. It finishes for its own chunk set only.
		again := openGrant(t, s, att.Token, att.Header, "b", all[pagedChunks-1:])
		row, err := read(again, 0)
		if err != nil || row.Assignments[0].Role != metav1.Role_ROLE_REJOIN || row.Assignments[0].ChunkVersion != 1 {
			t.Fatalf("new grant: %+v %v", row, err)
		}
		if err := finish(again, open.RequestDigest); code(err) != codes.Aborted {
			t.Fatalf("finish with another chunk set: %v", err)
		}
		if err := finish(again, again.RequestDigest); err != nil {
			t.Fatal(err)
		}
		n := nodeOf(t, s, "b")
		for name, chunks := range map[string][]uint32{"repeated": {1, 1}, "unsorted": {2, 1}, "out of range": {pagedChunks}} {
			if _, err := s.OpenReplicaGrant(ctx, &metav1.OpenReplicaGrantRequest{
				Node: "b", StoreUuid: n.StoreUuid, StoreGeneration: n.StoreGeneration, Volume: "p",
				FirstEpoch: att.Header.FirstEpoch, Epoch: att.Header.Epoch, Session: 1, Token: att.Token, Chunks: chunks,
			}); code(err) != codes.InvalidArgument {
				t.Errorf("%s chunks: %v", name, err)
			}
		}
	})
}

// S3: etcd compacts the grant's revision away. The grant ends; it is never read at another one.
func TestReplicaGrantEndsAtCompaction(t *testing.T) {
	cl := kvtest.Start(t)
	defer cl.KV.Close()
	s, token, vol, _ := grantFixture(t, cl.KV)
	open := openGrant(t, s, token, vol, "a", []uint32{0})
	ctx := context.Background()
	put, err := cl.Client.Put(ctx, "/other", "1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Client.Compact(ctx, put.Header.Revision, clientv3.WithCompactPhysical()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadReplicaGrantPage(identityIO("a"), &metav1.ReadReplicaGrantPageRequest{Grant: open.Grant}); code(err) != codes.Aborted {
		t.Fatalf("page of a compacted revision: %v", err)
	}
	finishGrant(t, s, "a", openGrant(t, s, token, vol, "a", []uint32{0}))
}

// S4-S6: a member comes back with an empty store. Membership keeps naming the lost store, which
// the new one cannot stand for; the ISR shrinks; the last member's loss leaves the chunk waiting.
func TestLostStoreKeepsItsMembershipUntilReplaced(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b")
		v, err := create(s, "v", 1, 2, 1)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		var token []byte
		attach := func() {
			t.Helper()
			att, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "a"})
			if err != nil {
				t.Fatal(err)
			}
			v, token = att.Volume, att.Token
		}
		attach()
		lose := func(node, uuid string) *metav1.ReplicaRef {
			t.Helper()
			if _, err := s.RegisterNode(identityIO(node), &metav1.RegisterNodeRequest{Node: &metav1.Node{
				Id: node, Address: node + ":7410", StoreUuid: uuid,
			}}); err != nil {
				t.Fatal(err)
			}
			heartbeatStore(t, s, node)
			return &metav1.ReplicaRef{Node: node, DeviceUuid: uuid}
		}
		role := func(node string) (metav1.Role, error) {
			t.Helper()
			g := openGrant(t, s, token, v, node, []uint32{0})
			p, err := s.ReadReplicaGrantPage(identityIO(node), &metav1.ReadReplicaGrantPageRequest{Grant: g.Grant})
			if err != nil {
				return 0, err
			}
			return p.Assignments[0].Role, nil
		}
		chunk := func() *metav1.ChunkMeta {
			t.Helper()
			g, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "v"})
			if err != nil {
				t.Fatal(err)
			}
			return g.Volume.Chunks[0]
		}
		op := byte(0)
		replace := func(from, to *metav1.ReplicaRef) *metav1.ReplaceReplicaStoreResponse {
			t.Helper()
			op++
			r, err := s.ReplaceReplicaStore(identityIO("a"), &metav1.ReplaceReplicaStoreRequest{
				Volume: "v", FirstEpoch: v.FirstEpoch, Epoch: v.Epoch, ExpectedVer: chunk().IsrVer, OldRef: from, NewRef: to,
				ExpectedStoreGeneration: nodeOf(t, s, to.Node).StoreGeneration, Operation: bytes16(op),
			})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		isr := func(refs ...*metav1.ReplicaRef) *metav1.ChangeIsrResponse {
			t.Helper()
			r, err := s.ChangeIsr(identityIO("a"), &metav1.ChangeIsrRequest{Volume: "v", Epoch: v.Epoch, Changes: []*metav1.IsrChange{{
				ExpectedVer: chunk().IsrVer, NewIsrRefs: refs,
			}}})
			if err != nil && code(err) != codes.InvalidArgument {
				t.Fatal(err)
			}
			return r
		}

		oldA, oldB := refsOfNodes("a")[0], refsOfNodes("b")[0]
		newB := lose("b", altUUID("b"))
		if c := chunk(); !proto.Equal(c.IsrRefs[1], oldB) || !proto.Equal(c.ReplicaRefs[1], oldB) {
			t.Fatalf("registration rewrote membership: %+v", c)
		}
		if got, err := role("b"); err != nil || got != metav1.Role_ROLE_NOT_HELD {
			t.Fatalf("the new store stands for the lost one: %v %v", got, err)
		}
		if isr(oldA, newB).GetApplied() {
			t.Fatal("the new store joined the ISR in the lost one's place")
		}
		if r := replace(oldB, newB); r.Applied {
			t.Fatal("replaced a store that the ISR still names")
		}
		if !isr(oldA).GetApplied() {
			t.Fatal("the lost store did not leave the ISR")
		}

		// Its last member is lost too: nothing may be rebuilt from an empty store.
		newA := lose("a", altUUID("a"))
		attach()
		if isr().GetApplied() || isr(newA).GetApplied() || isr(newB).GetApplied() {
			t.Fatal("the ISR of a lost chunk moved to an empty store")
		}
		if r := replace(oldA, newA); r.Applied {
			t.Fatal("the only copy's store was replaced")
		}
		// The replacement of the other store may be recorded, but it cannot join without a source.
		if r := replace(oldB, newB); !r.Applied {
			t.Fatalf("replacement: %+v", r)
		}
		if got, err := role("b"); err != nil || got != metav1.Role_ROLE_REPLACEMENT_DEST {
			t.Fatalf("destination role: %v %v", got, err)
		}
		if got, err := role("a"); err != nil || got != metav1.Role_ROLE_NOT_HELD {
			t.Fatalf("an empty store was granted the lost chunk: %v %v", got, err)
		}
		c := chunk()
		if len(c.IsrRefs) != 1 || !proto.Equal(c.IsrRefs[0], oldA) {
			t.Fatalf("the lost chunk's ISR: %+v", c)
		}
		// The original disk returns with the data, and the chunk serves again.
		lose("a", oldA.DeviceUuid)
		if got, err := role("a"); err != nil || got != metav1.Role_ROLE_MEMBER {
			t.Fatalf("the returned store: %v %v", got, err)
		}
	})
}

// S7: deleted volumes name each store once, whatever chunks it held, on exact confirmations.
func TestTombstoneNamesEveryStoreOfAReplacedChunk(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b", "c")
		if _, err := create(s, "v", 2, 2, 1); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		h, chunks, _, err := s.readIdentityVolume(ctx, "v")
		if err != nil {
			t.Fatal(err)
		}
		// Chunk 0 released an earlier store of b that has not confirmed.
		released := domain.ReplicaRef{Node: "b", DeviceUUID: altUUID("b")}
		chunks[0].ReleasedRefs = []domain.ReplicaRef{released}
		b, err := domain.EncodeIdentityChunk(chunks[0])
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: chunkKey(h.ID, 0), Value: b}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		want := []domain.ReplicaRef{released}
		for _, c := range chunks {
			want = append(want, c.ReplicaRefs...)
		}
		want = domain.SortRefs(want)
		if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		e, ok, err := store.Get(ctx, domain.TombstoneRootKey("v"))
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		root, err := domain.DecodeTombstoneRoot(e.Value)
		if err != nil || root.Phase != domain.TombstonePending || root.PendingCount != uint64(len(want)) {
			t.Fatalf("root: %+v %v, want %d stores", root, err, len(want))
		}
		rows, err := store.List(ctx, domain.TombstoneRefPrefix("v", root.DeletionOperation))
		if err != nil {
			t.Fatal(err)
		}
		var got []domain.ReplicaRef
		for _, e := range rows {
			row, err := domain.DecodeTombstoneRefRow(e.Value)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, row.Ref)
		}
		if !slices.Equal(domain.SortRefs(got), want) {
			t.Fatalf("stores %v, want %v", got, want)
		}
	})
}

// S7: one store's pending deletions are listed 32 at a time, and each ends on exact confirmations.
func TestTombstoneListingPagesAndConfirmations(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b")
		ctx := context.Background()
		const volumes = 33
		for i := range volumes {
			id := fmt.Sprintf("v%02d", i)
			if _, err := create(s, id, 1, 2, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: id}); err != nil {
				t.Fatal(err)
			}
		}
		list := func(node string, limit uint32, cursor []byte) (*metav1.ListTombstonesResponse, error) {
			n := nodeOf(t, s, node)
			return s.ListTombstones(identityIO(node), &metav1.ListTombstonesRequest{
				Node: node, Ref: refsOfNodes(node)[0], ObservedStoreGeneration: n.StoreGeneration, Limit: limit, Cursor: cursor,
			})
		}
		if _, err := list("a", 33, nil); code(err) != codes.InvalidArgument {
			t.Fatalf("33 summaries: %v", err)
		}
		if _, err := list("a", 32, bytes.Repeat([]byte{'x'}, 1025)); code(err) != codes.InvalidArgument {
			t.Fatalf("a cursor of 1025 bytes: %v", err)
		}
		all := func(node string) map[string]*metav1.Tombstone {
			t.Helper()
			out := map[string]*metav1.Tombstone{}
			var cursor []byte
			for {
				page, err := list(node, 32, cursor)
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Tombstones) > 32 || proto.Size(page) > 32<<10 {
					t.Fatalf("page of %d, %d bytes", len(page.Tombstones), proto.Size(page))
				}
				for _, x := range page.Tombstones {
					out[x.Volume] = x
				}
				if page.Complete {
					return out
				}
				cursor = page.NextCursor
			}
		}
		pending := all("a")
		if len(pending) != volumes || len(all("b")) != volumes {
			t.Fatalf("%d volumes", len(pending))
		}
		confirm := func(x *metav1.Tombstone, change func(*metav1.ConfirmDeletionRequest)) error {
			r := &metav1.ConfirmDeletionRequest{
				Volume: x.Volume, Node: "a", Ref: x.Ref, FirstEpoch: x.FirstEpoch, ObservedStoreGeneration: nodeOf(t, s, "a").StoreGeneration,
				ExpectedRootRevision: x.RootRevision, ExpectedRefRevision: x.RefRevision, DeletionOperation: x.DeletionOperation,
			}
			if change != nil {
				change(r)
			}
			_, err := s.ConfirmDeletion(identityIO("a"), r)
			return err
		}
		x := pending["v07"]
		for name, change := range map[string]func(*metav1.ConfirmDeletionRequest){
			"another store": func(r *metav1.ConfirmDeletionRequest) {
				r.Ref = &metav1.ReplicaRef{Node: "a", DeviceUuid: altUUID("a")}
			},
			"another operation": func(r *metav1.ConfirmDeletionRequest) { r.DeletionOperation = bytes16(9) },
			"another volume":    func(r *metav1.ConfirmDeletionRequest) { r.FirstEpoch++ },
			"another lifetime":  func(r *metav1.ConfirmDeletionRequest) { r.ObservedStoreGeneration++ },
		} {
			if confirm(x, change) == nil {
				t.Errorf("%s confirmed the deletion", name)
			}
		}
		if err := confirm(x, nil); err != nil {
			t.Fatal(err)
		}
		if err := confirm(x, nil); err != nil {
			t.Fatalf("a repeated confirmation: %v", err)
		}
		if left := all("a"); len(left) != volumes-1 || left["v07"] != nil || len(all("b")) != volumes {
			t.Fatalf("%d left for a", len(left))
		}
	})
}

// The node's challenge is signed into the handoff of a paged attach, as in an ordinary one.
func TestPagedAttachSignsTheTargetNonce(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, key := keyedService(t, store)
		addNodes(t, s, "a", "b")
		legacy := testStoreUUID("incarnation")
		before := pagedVolume(t, s, "p", legacy)
		nonce := bytes.Repeat([]byte{7}, captoken.TargetNonceLen)
		attach := func(nonce []byte, unless bool) (*metav1.AttachIdentityVolumeResponse, error) {
			return s.AttachIdentityVolume(identityIO("a"), &metav1.AttachIdentityVolumeRequest{
				Volume: "p", Node: "a", AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(legacy),
				UseProfile: metav1.UseProfile_USE_PROFILE_RAW, TargetNonce: nonce, UnlessTarget: unless,
			})
		}
		for name, bad := range map[string][]byte{"short": nonce[1:], "long": append(nonce[:len(nonce):len(nonce)], 7), "zero": make([]byte, len(nonce))} {
			if _, err := attach(bad, false); code(err) != codes.InvalidArgument {
				t.Fatalf("%s nonce: %v", name, err)
			}
		}
		if _, err := attach(nonce, true); code(err) != codes.InvalidArgument {
			t.Fatalf("nonce with unless_target: %v", err)
		}
		if h, _, err := s.readIdentityHeader(context.Background(), "p"); err != nil || h.Epoch != before.Epoch {
			t.Fatalf("a refused attach moved the epoch: %d %v", h.Epoch, err)
		}
		r, err := attach(nonce, false)
		if err != nil {
			t.Fatal(err)
		}
		pub := key.Public().(ed25519.PublicKey)
		if _, err := captoken.VerifyHandoff(pub, captoken.HandoffNormal, nonce, r.Token, r.TargetHandoff); err != nil {
			t.Fatal(err)
		}
		if _, err := captoken.VerifyHandoff(pub, captoken.HandoffNormal, bytes.Repeat([]byte{8}, len(nonce)), r.Token, r.TargetHandoff); err == nil {
			t.Fatal("the handoff verifies for another challenge")
		}
	})
}
