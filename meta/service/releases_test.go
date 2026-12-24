package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

func releaseList(t *testing.T, s *Service, node, cursor string) *metav1.ListReleasesResponse {
	t.Helper()
	r, err := s.ListReleases(identityIO(node), &metav1.ListReleasesRequest{Ref: refsOfNodes(node)[0], ObservedStoreGeneration: 1, Cursor: cursor})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func confirmRelease(s *Service, node string, v *metav1.VolumeReleases) error {
	_, err := s.ConfirmRelease(identityIO(node), &metav1.ConfirmReleaseRequest{
		Volume: v.Volume, Chunks: v.Chunks, Ref: refsOfNodes(node)[0], FirstEpoch: v.FirstEpoch,
		ObservedStoreGeneration: 1, LegacyIncarnation: v.LegacyIncarnation,
	})
	return err
}

// carryOut runs a requested move of chunk 0 as the volume's target does: add, join, drop.
func carryOut(t *testing.T, s *Service, volume, from, to string) {
	t.Helper()
	ctx := context.Background()
	r, err := moveChunk(ctx, s, volume, 0, from, to)
	if err != nil || !r.Applied {
		t.Fatalf("move %s to %s: %v %v", from, to, r, err)
	}
	for step := range 3 {
		g, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: volume})
		if err != nil {
			t.Fatal(err)
		}
		c := g.Volume.Chunks[0]
		change := &metav1.IsrChange{ExpectedVer: c.IsrVer, NewIsrRefs: c.IsrRefs, ExpectedMoveOperation: c.MoveOperation}
		switch step {
		case 0:
			change.ChangeReplicas, change.NewReplicaRefs = true, append(c.ReplicaRefs, refsOfNodes(to)...)
		case 1:
			change.NewIsrRefs = append(c.IsrRefs, refsOfNodes(to)...)
		case 2:
			change.ChangeReplicas, change.NewReplicaRefs = true, nil
			change.NewIsrRefs = nil
			for _, ref := range c.ReplicaRefs {
				if ref.Node != from {
					change.NewReplicaRefs = append(change.NewReplicaRefs, ref)
				}
			}
			for _, ref := range c.IsrRefs {
				if ref.Node != from {
					change.NewIsrRefs = append(change.NewIsrRefs, ref)
				}
			}
		}
		a, err := s.ChangeIsr(ctx, &metav1.ChangeIsrRequest{Volume: volume, Epoch: g.Volume.Epoch, Changes: []*metav1.IsrChange{change}})
		if err != nil || !a.Applied {
			t.Fatalf("step %d of the move %s to %s: %v %v", step, from, to, a, err)
		}
	}
}

func releaseFixture(t *testing.T, store kv.KV) *Service {
	t.Helper()
	s, _ := keyedService(t, store)
	addNodes(t, s, "a", "b")
	if _, err := create(s, "v", 1, 2, 1); err != nil {
		t.Fatal(err)
	}
	earnInitialChunks(t, s, "v")
	if _, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "v", Node: "a"}); err != nil {
		t.Fatal(err)
	}
	addNodes(t, s, "c", "d", "e")
	return s
}

// A chunk moves any number of times, as long as its earlier copies are deleted; while two are not,
// a move is refused when it is requested, not at its last step.
func TestReleasedCopiesMakeRoomOnceConfirmed(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		carryOut(t, s, "v", "b", "c")
		carryOut(t, s, "v", "c", "d")
		if r, err := moveChunk(ctx, s, "v", 0, "d", "e"); err != nil || r.Applied || r.Chunk.GetMovingToRef() != nil || r.Reason != "holding 2 releases of chunk 0" {
			t.Fatalf("a move beside two releases: %v %v", r, err)
		}
		if r := releaseList(t, s, "a", ""); len(r.Volumes) != 0 {
			t.Fatalf("a releases nothing: %v", r)
		}
		b := releaseList(t, s, "b", "")
		if len(b.Volumes) != 1 || b.Volumes[0].Volume != "v" || len(b.Volumes[0].Chunks) != 1 || b.Volumes[0].Epoch == 0 || b.NextCursor != "" {
			t.Fatalf("b's releases: %v", b)
		}
		if err := confirmRelease(s, "b", b.Volumes[0]); err != nil {
			t.Fatal(err)
		}
		if r := releaseList(t, s, "b", ""); len(r.Volumes) != 0 {
			t.Fatalf("confirmed, and still listed: %v", r)
		}
		// Neither a replay nor a listing older than another change confirms anything.
		if err := confirmRelease(s, "b", b.Volumes[0]); code(err) != codes.Aborted {
			t.Fatalf("replay: %v", err)
		}
		// b holds nothing any more: the chunk may come back.
		carryOut(t, s, "v", "d", "b")
		if err := confirmRelease(s, "b", b.Volumes[0]); code(err) != codes.Aborted {
			t.Fatalf("an old confirmation, after the chunk came back: %v", err)
		}
		for _, node := range []string{"c", "d"} {
			if err := confirmRelease(s, node, releaseList(t, s, node, "").Volumes[0]); err != nil {
				t.Fatal(node, err)
			}
		}
		carryOut(t, s, "v", "b", "e")
	})
}

// S2: a chunk does not move back to a node that has yet to delete its copy, and the answer says why.
func TestNoMoveBackWhileReleased(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		carryOut(t, s, "v", "b", "c")
		if r, err := moveChunk(ctx, s, "v", 0, "c", "b"); err != nil || r.Applied || r.Reason != "node b releases chunk 0" {
			t.Fatalf("a move back: %v %v", r, err)
		}
		if err := confirmRelease(s, "b", releaseList(t, s, "b", "").Volumes[0]); err != nil {
			t.Fatal(err)
		}
		if r, err := moveChunk(ctx, s, "v", 0, "c", "b"); err != nil || !r.Applied || r.Reason != "" {
			t.Fatalf("a move back once confirmed: %v %v", r, err)
		}
		if r, err := moveChunk(ctx, s, "v", 0, "a", "d"); err != nil || r.Applied || r.Reason != "a move is pending" {
			t.Fatalf("a move beside another: %v %v", r, err)
		}
		uuid := refsOfNodes("a", "d")
		h := headerOf(t, s, "v")
		r, err := s.MoveReplica(ctx, &metav1.MoveReplicaRequest{
			Volume: "v", FirstEpoch: h.FirstEpoch, ExpectedVer: 99, FromRef: uuid[0], ToRef: uuid[1], ExpectedStoreGeneration: 1, Operation: bytes16(9),
		})
		if err != nil || r.Applied || r.Reason != "chunk version" {
			t.Fatalf("a move of another version: %v %v", r, err)
		}
	})
}

// S3: a confirmation logs one line once written, for audit, whatever the number of its chunks. A
// refused one logs none.
func TestConfirmReleaseLogsOnce(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		if _, err := create(s, "w", 2, 1, 1); err != nil {
			t.Fatal(err)
		}
		for i := range uint32(2) {
			editChunk(t, s, "w", i, func(c *domain.IdentityChunk) {
				c.ReplicaRefs, c.ISRRefs, c.InitialPendingRefs = testIdentityRefs([]string{"a"}), testIdentityRefs([]string{"a"}), nil
				c.ReleasedRefs = testIdentityRefs([]string{"b"})
			})
		}
		v := releaseList(t, s, "b", "").Volumes[0]
		if len(v.Chunks) != 2 {
			t.Fatalf("listed: %v", v)
		}
		logged := captureLog(t)
		ctx := peer.NewContext(identityIO("b"), &peer.Peer{
			Addr: &net.TCPAddr{IP: net.IPv4(10, 77, 0, 4), Port: 40000},
			AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{{SerialNumber: big.NewInt(0xbeef)}},
			}},
		})
		for i, want := range []codes.Code{codes.OK, codes.Aborted} {
			if _, err := s.ConfirmRelease(ctx, &metav1.ConfirmReleaseRequest{
				Volume: "w", Chunks: v.Chunks, Ref: refsOfNodes("b")[0], FirstEpoch: v.FirstEpoch, ObservedStoreGeneration: 1,
			}); code(err) != want {
				t.Fatalf("confirmation %d: %v", i, err)
			}
		}
		e, _, err := store.Get(ctx, chunkKey("w", 0))
		if err != nil {
			t.Fatal(err)
		}
		var lines []map[string]any
		for _, l := range logged() {
			if l["msg"] == "release confirmed" {
				lines = append(lines, l)
			}
		}
		if len(lines) != 1 {
			t.Fatalf("%d lines: %v", len(lines), lines)
		}
		l := lines[0]
		if l["caller"] != pki.NodeID("lab", "b", "io") || l["peer"] != "10.77.0.4:40000" || l["serial"] != "beef" ||
			l["volume"] != "w" || l["node"] != "b" || l["chunks"] != 2.0 || l["revision"] != float64(e.Rev) {
			t.Fatalf("log line %v, written at %d", l, e.Rev)
		}
	})
}

func TestConfirmReleaseRefusals(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		carryOut(t, s, "v", "b", "c")
		v := releaseList(t, s, "b", "").Volumes[0]
		c := v.Chunks[0]
		base := func() *metav1.ConfirmReleaseRequest {
			return &metav1.ConfirmReleaseRequest{Volume: "v", Chunks: []*metav1.ChunkRelease{c}, Ref: refsOfNodes("b")[0], FirstEpoch: v.FirstEpoch, ObservedStoreGeneration: 1}
		}
		for name, tc := range map[string]struct {
			edit func(*metav1.ConfirmReleaseRequest)
			want codes.Code
		}{
			"no chunks":        {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = nil }, codes.InvalidArgument},
			"a chunk twice":    {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = append(r.Chunks, c) }, codes.InvalidArgument},
			"no revision":      {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = []*metav1.ChunkRelease{{}} }, codes.InvalidArgument},
			"over the batch":   {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = manyReleases(65) }, codes.InvalidArgument},
			"a full batch":     {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = manyReleases(64) }, codes.Aborted},
			"another revision": {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = []*metav1.ChunkRelease{{Revision: c.Revision + 1}} }, codes.Aborted},
			"a missing chunk":  {func(r *metav1.ConfirmReleaseRequest) { r.Chunks = []*metav1.ChunkRelease{{Chunk: 9, Revision: 1}} }, codes.Aborted},
			"another volume":   {func(r *metav1.ConfirmReleaseRequest) { r.Volume = "w" }, codes.NotFound},
			"first epoch":      {func(r *metav1.ConfirmReleaseRequest) { r.FirstEpoch++ }, codes.Aborted},
			"generation":       {func(r *metav1.ConfirmReleaseRequest) { r.ObservedStoreGeneration = 2 }, codes.FailedPrecondition},
			"another store":    {func(r *metav1.ConfirmReleaseRequest) { r.Ref.DeviceUuid = altUUID("b") }, codes.FailedPrecondition},
			"a member":         {func(r *metav1.ConfirmReleaseRequest) { r.Ref = refsOfNodes("a")[0] }, codes.InvalidArgument},
		} {
			r := base()
			tc.edit(r)
			if _, err := s.ConfirmRelease(identityIO(r.Ref.Node), r); code(err) != tc.want {
				t.Errorf("%s: %v, want %v", name, err, tc.want)
			}
		}
		if got := releaseList(t, s, "b", ""); len(got.Volumes) != 1 {
			t.Fatalf("a refused confirmation removed the release: %v", got)
		}
		wantLedgers(t, s, "refused confirmations", "b 1/1")
		if _, err := s.ListReleases(identityIO("b"), &metav1.ListReleasesRequest{Ref: refsOfNodes("b")[0], ObservedStoreGeneration: 2}); code(err) != codes.FailedPrecondition {
			t.Errorf("list with another generation: %v", err)
		}
		if _, err := s.ListReleases(identityIO("b"), &metav1.ListReleasesRequest{Ref: refsOfNodes("b")[0], ObservedStoreGeneration: 1, Cursor: "/other"}); code(err) != codes.InvalidArgument {
			t.Errorf("list with a foreign cursor: %v", err)
		}
	})
}

func manyReleases(n uint32) []*metav1.ChunkRelease {
	out := make([]*metav1.ChunkRelease, n)
	for i := range out {
		out[i] = &metav1.ChunkRelease{Chunk: uint32(i) + 100, Revision: 1}
	}
	return out
}

// The sweep reads the chunk records in pages: a release past the first page is found, and a
// volume being deleted lists none (its tombstone names the copy).
func TestListReleasesPages(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		if _, err := create(s, "big", 70, 2, 1); err != nil {
			t.Fatal(err)
		}
		carryOut(t, s, "v", "b", "c")
		first := releaseList(t, s, "b", "")
		if len(first.Volumes) != 0 || first.NextCursor == "" {
			t.Fatalf("first page: %v", first)
		}
		second := releaseList(t, s, "b", first.NextCursor)
		if len(second.Volumes) != 1 || second.NextCursor != "" {
			t.Fatalf("second page: %v", second)
		}
		if _, err := s.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
			t.Fatal(err)
		}
		if r := releaseList(t, s, "b", first.NextCursor); len(r.Volumes) != 0 {
			t.Fatalf("a deleted volume lists releases: %v", r)
		}
		if !tombstoned(t, s, "b", "v") {
			t.Fatal("the released copy is not on the tombstone")
		}
	})
}

// An administrator is told which volumes with a copy on the store the listing cannot speak for; a
// node's sweep is not.
func TestListReleasesNamesWhatItLeavesOut(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		refsD := testIdentityRefs([]string{"d"})
		list := func(ctx context.Context, node string) *metav1.ListReleasesResponse {
			t.Helper()
			r, err := s.ListReleases(ctx, &metav1.ListReleasesRequest{Ref: refsOfNodes(node)[0], ObservedStoreGeneration: 1})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		admin := context.WithValue(context.Background(), identityKey{}, pki.Identity{TrustDomain: "lab", Admin: "ops"})
		carryOut(t, s, "v", "b", "c")
		if r := list(admin, "b"); len(r.Volumes) != 1 || len(r.LeftOut) != 0 {
			t.Fatalf("healthy: %v", r)
		}
		key := volumeKey("v")
		e, _, err := store.Get(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		change := func(f func(*domain.IdentityHeader)) []byte {
			h := headerOf(t, s, "v")
			f(&h)
			b, err := domain.EncodeIdentityHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		for what, header := range map[string][]byte{
			"being deleted": change(func(h *domain.IdentityHeader) { h.Deleting = true }),
			"damaged":       []byte("not json"),
		} {
			writeTestOps(t, store, kv.Op{Key: key, Value: header})
			// c holds a placed copy, b a released one.
			for _, node := range []string{"b", "c"} {
				if r := list(admin, node); len(r.Volumes) != 0 || !slices.Equal(r.LeftOut, []string{"v"}) {
					t.Fatalf("%s, on %s: %v", what, node, r)
				}
			}
			logged := captureLog(t)
			if r := releaseList(t, s, "b", ""); len(r.Volumes) != 0 || len(r.LeftOut) != 0 {
				t.Fatalf("%s, for the node: %v", what, r)
			}
			if n := len(logged()); (n == 1) != (what == "damaged") {
				t.Fatalf("%s: %d log lines", what, n)
			}
			if r := list(admin, "e"); len(r.LeftOut) != 0 {
				t.Fatalf("%s, on a node without a copy: %v", what, r)
			}
			writeTestOps(t, store, kv.Op{Key: key, Value: e.Value})
		}
		chunk, _, err := store.Get(context.Background(), chunkKey("v", 0))
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: chunkKey("v", 0), Value: chunk.Value[:len(chunk.Value)-1]})
		if r := list(admin, "b"); len(r.Volumes) != 0 || !slices.Equal(r.LeftOut, []string{"v"}) {
			t.Fatalf("a damaged chunk record: %v", r)
		}
		writeTestOps(t, store, kv.Op{Key: chunkKey("v", 0), Value: chunk.Value})

		// A volume that never moved: its copies are placed ones only.
		if _, err := create(s, "p", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		earnInitialChunks(t, s, "p")
		editChunk(t, s, "p", 0, func(c *domain.IdentityChunk) { c.ReplicaRefs, c.ISRRefs = refsD, refsD })
		if r := list(admin, "d"); len(r.LeftOut) != 0 {
			t.Fatalf("a placed copy: %v", r)
		}
		placed, _, err := store.Get(context.Background(), chunkKey("p", 0))
		if err != nil {
			t.Fatal(err)
		}
		header, _, err := store.Get(context.Background(), volumeKey("p"))
		if err != nil {
			t.Fatal(err)
		}
		for what, damage := range map[string]kv.Op{
			"header":          {Key: volumeKey("p"), Value: []byte("not json")},
			"chunk cut short": {Key: chunkKey("p", 0), Value: placed.Value[:10]},
			"chunk emptied":   {Key: chunkKey("p", 0), Value: []byte("{}")},
			"chunk":           {Key: chunkKey("p", 0), Value: bytes.Replace(placed.Value, []byte(`"isr_refs"`), []byte(`"isr_refz"`), 1)},
		} {
			writeTestOps(t, store, damage)
			if r := list(admin, "d"); !slices.Equal(r.LeftOut, []string{"p"}) {
				t.Fatalf("a placed copy, damaged %s: %v", what, r)
			}
			writeTestOps(t, store, kv.Op{Key: volumeKey("p"), Value: header.Value}, kv.Op{Key: chunkKey("p", 0), Value: placed.Value})
		}
		// Enrollment could not tell its stores: any may hold a copy.
		unlocate(t, s, "p", 0)
		if r := list(admin, "e"); !slices.Equal(r.LeftOut, []string{"p"}) {
			t.Fatalf("copies not located: %v", r)
		}
		if r := releaseList(t, s, "e", ""); len(r.LeftOut) != 0 {
			t.Fatalf("copies not located, for the node: %v", r)
		}
	})
}

// failingHeader fails the reads of one volume's header.
type failingHeader struct {
	kv.KV
	id string
}

func (f failingHeader) GetBounded(ctx context.Context, key string, maxBytes int) (kv.Entry, bool, error) {
	if key == volumeKey(f.id) {
		return kv.Entry{}, false, errors.New("no leader")
	}
	return f.KV.GetBounded(ctx, key, maxBytes)
}

// A store that does not answer is no damaged volume: the page fails, and the node asks again.
func TestListReleasesFailsWithTheStore(t *testing.T) {
	s := releaseFixture(t, kv.NewMem(time.Now))
	carryOut(t, s, "v", "b", "c")
	s.kv = failingHeader{s.kv, "v"}
	_, err := s.ListReleases(identityIO("b"), &metav1.ListReleasesRequest{Ref: refsOfNodes("b")[0], ObservedStoreGeneration: 1})
	if code(err) != codes.Unavailable {
		t.Fatal(err)
	}
}

// A deletion pending from before enrollment, whose volume incarnation nothing records, is
// quarantined: no node is told to delete by it, and none can confirm it.
func TestEnrolledTombstoneOfUnknownIncarnationIsNotCleanupAuthority(t *testing.T) {
	ctx := context.Background()
	e := beginEnrollment(t, func(_ *Service, store kv.KV) {
		writeTestOps(t, store, kv.Op{Key: tombstoneKey("gone"), Value: []byte(`{"nodes":["a"]}`)})
	})
	e.enroll(t, "")
	raw, ok, err := e.store.Get(ctx, tombstoneKey("gone"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	root := enrolledRoot(t, raw.Value)
	if root.Quarantine == "" || root.PendingCount != 1 {
		t.Fatalf("converted root: %+v", root)
	}
	activateIdentityStore(t, e.store)
	s, _ := keyedService(t, e.store)
	addNodes(t, s, "a")
	n := nodeOf(t, s, "a")
	ref := &metav1.ReplicaRef{Node: "a", DeviceUuid: n.StoreUuid}
	listed, err := s.ListTombstones(identityIO("a"), &metav1.ListTombstonesRequest{Node: "a", Ref: ref, ObservedStoreGeneration: n.StoreGeneration, Limit: 32})
	if err != nil || len(listed.Tombstones) != 0 {
		t.Fatalf("listed: %v %v", listed, err)
	}
	_, err = s.ConfirmDeletion(identityIO("a"), &metav1.ConfirmDeletionRequest{
		Volume: "gone", Node: "a", Ref: ref, ObservedStoreGeneration: n.StoreGeneration, DeletionOperation: mustHex(root.DeletionOperation),
	})
	if code(err) != codes.FailedPrecondition {
		t.Fatalf("confirm: %v", err)
	}
	after, _, err := e.store.Get(ctx, tombstoneKey("gone"))
	if err != nil || after.Rev != raw.Rev {
		t.Fatalf("the quarantined root changed: %v", err)
	}
}

func enrolledRoot(t *testing.T, b []byte) domain.TombstoneRoot {
	t.Helper()
	root, err := domain.DecodeTombstoneRoot(b)
	if err != nil {
		t.Fatal(err)
	}
	return root
}
