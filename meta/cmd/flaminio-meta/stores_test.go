package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

func pbRef(node, store string) *metav1.ReplicaRef {
	return &metav1.ReplicaRef{Node: node, DeviceUuid: testStoreUUID(store)}
}

func TestChunkReport(t *testing.T) {
	present, generations := map[string]domain.ReplicaRef{}, map[string]uint64{}
	for node, store := range map[string]string{"a": "a", "b": "b2", "c": "c"} {
		present[node] = domain.ReplicaRef{Node: node, DeviceUUID: testStoreUUID(store)}
		generations[node] = 1
	}
	a, lostB, newB, gone := pbRef("a", "a"), pbRef("b", "b"), pbRef("b", "b2"), pbRef("z", "z")
	refs := func(r ...*metav1.ReplicaRef) []*metav1.ReplicaRef { return r }
	for name, x := range map[string]struct {
		chunk *metav1.ChunkMeta
		want  string // blocked, or a field that must be set
		none  bool
	}{
		"healthy":       {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, newB), IsrRefs: refs(a, newB)}, none: true},
		"behind":        {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, newB), IsrRefs: refs(a)}, none: true},
		"lost member":   {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(a, lostB)}, want: `"lost_isr":[{"node":"b"`},
		"lost replica":  {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(a)}, want: `"lost":[{"node":"b"`},
		"unknown node":  {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, gone), IsrRefs: refs(a)}, want: `"lost":[{"node":"z"`},
		"no source":     {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(lostB)}, want: "every store with the current data is lost"},
		"pending":       {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, newB), IsrRefs: refs(a, newB), InitialPendingRefs: refs(a)}, want: "initial replicas are not created yet"},
		"replacing":     {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(a), MovingFromRef: lostB, MovingToRef: newB, MoveKind: metav1.MoveKind_MOVE_KIND_REPLACEMENT}, want: `"moving":"replacement"`},
		"lost again":    {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(a), MovingFromRef: a, MovingToRef: gone, MoveKind: metav1.MoveKind_MOVE_KIND_MOVE}, want: "the move's destination store is lost"},
		"releases full": {chunk: &metav1.ChunkMeta{ReplicaRefs: refs(a, lostB), IsrRefs: refs(a), ReleasedRefs: refs(pbRef("b", "x"), pbRef("b", "y"))}, want: "earlier stores have not deleted"},
	} {
		r := chunkReport(present, generations, x.chunk)
		if x.none {
			if r != nil {
				t.Errorf("%s: %+v", name, r)
			}
			continue
		}
		b, err := json.Marshal(r)
		if err != nil || r == nil || !strings.Contains(string(b), x.want) {
			t.Errorf("%s: %s %v, want %s", name, b, err, x.want)
		}
	}
}

func TestStores(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	admin := f.as("admin", pki.AdminID(td, "ops"))
	for _, id := range []string{"v1", "v2"} {
		if _, err := f.svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: id, SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinIsr: 1, PreferNode: "fl-a"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "fl-a", Address: "fl-a:7411", StoreUuid: testStoreUUID("fl-a-new")}}); err != nil {
		t.Fatal(err)
	}
	e, _, err := f.store.Get(ctx, "/flaminio/v1/volumes/v2")
	if err != nil {
		t.Fatal(err)
	}
	h, err := domain.DecodeIdentityHeader(e.Value)
	if err != nil {
		t.Fatal(err)
	}
	h.IdentityState = domain.IdentityStateQuarantined
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.Txn(ctx, nil, []kv.Op{{Key: "/flaminio/v1/volumes/v2", Value: b}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	out, _, err := f.run(admin, "stores")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(lines) != 2 || !strings.Contains(lines[0], `"volume":"v1","chunk":0,"blocked":"every store with the current data is lost"`) ||
		lines[1] != `{"volume":"v2","unreadable":"volume is quarantined"}` {
		t.Fatalf("stores: %s %v", out, err)
	}
	if out, _, err := f.run(admin, "stores", "none"); status.Code(err) != codes.NotFound || out != "" {
		t.Fatalf("a missing volume: %q %v", out, err)
	}
}

// The documented enrollment, each step from what the one before it printed.
func TestEnrollStore(t *testing.T) {
	store := kv.NewMem(nil)
	f := serveFixture(t, store)
	ctx := context.Background()
	admin := f.as("admin", pki.AdminID(td, "ops"))
	ioA := f.as("io-a", pki.NodeID(td, "fl-a", "io"))
	if _, err := f.svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "fl-a", Address: "fl-a:7411"}}); err != nil {
		t.Fatal(err)
	}
	const chunks = 20 // More than one page of inventory.
	ops := []kv.Op{{Key: "/flaminio/v1/volumes/old", Value: fmt.Appendf(nil, `{"id":"old","size_bytes":%d,"chunk_bytes":1048576,"replicas":1,"min_isr":1,"epoch":3,"first_epoch":1}`, chunks<<20)}}
	for i := range chunks {
		ops = append(ops, kv.Op{Key: fmt.Sprintf("/flaminio/v1/chunks/old/%08d", i), Value: []byte(`{"replicas":["fl-a"],"isr":["fl-a"],"isr_ver":1}`)})
	}
	if ok, err := store.Txn(ctx, nil, ops); err != nil || !ok {
		t.Fatal(ok, err)
	}
	const op = "00112233-4455-4677-8899-aabbccddeeff"
	digest := strings.Repeat("ab", 32)
	type reply struct {
		Revision, ModeRevision string
		NextCursor             string
		Complete               bool
		Status, Enrollment     struct {
			EnrollCursor, InventoryGeneration, InventoryDigest, VerifyDigest, BinaryInventoryDigest string
		}
		Items []map[string]any
	}
	run := func(args ...string) reply {
		t.Helper()
		out, _, err := f.run(admin, append([]string{"enroll-store", args[0], "--operation", op}, args[1:]...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var r reply
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("%v: %s: %v", args, out, err)
		}
		return r
	}
	mode, ok, err := store.Get(ctx, domain.IdentityModeKey())
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	begin := []string{"--evidence-sha256", digest, "--binary-inventory-sha256", digest, "--expected-mode-revision", strconv.FormatInt(mode.Rev, 10)}
	if _, _, err := f.run(ioA, append([]string{"enroll-store", "begin", "--operation", op}, begin...)...); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a node began an enrollment: %v", err)
	}
	run(append([]string{"begin"}, begin...)...)
	tls, err := ioA.ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(f.addr, grpc.WithTransportCredentials(credentials.NewTLS(tls)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := metav1.NewMetadataServiceClient(conn).ObserveEnrollmentStore(ctx, &metav1.ObserveEnrollmentStoreRequest{
		Operation: []byte("\x00\x11\x22\x33\x44\x55\x46\x77\x88\x99\xaa\xbb\xcc\xdd\xee\xff"), Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), Challenge: []byte(strings.Repeat("c", 32)),
	}); err != nil {
		t.Fatal(err)
	}
	rev := run("status").Revision

	var items []map[string]any
	var page reply
	for args := []string{"inventory", "--expected-revision", rev}; ; {
		page = run(args...)
		items, rev = append(items, page.Items...), page.Revision
		if page.Complete {
			break
		}
		args = []string{"inventory", "--expected-revision", rev, "--cursor", page.NextCursor}
	}
	if len(items) < chunks+2 {
		t.Fatalf("%d items", len(items))
	}
	evidence := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
	generation := page.Status.InventoryGeneration
	for batch, next := 0, 0; next < len(items); batch++ {
		var bindings []map[string]any
		for _, item := range items[next:min(next+16, len(items))] {
			b := map[string]any{"item": item, "evidenceDigest": evidence, "knownOriginal": true}
			if kind := fmt.Sprint(item["kind"]); kind == strconv.Itoa(int(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK)) {
				b["refs"] = []map[string]any{{"node": "fl-a", "deviceUuid": testStoreUUID("fl-a")}}
			}
			bindings = append(bindings, b)
		}
		b, err := json.Marshal(bindings)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(f.dir, "bindings.json")
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"bind", "--expected-revision", rev, "--inventory-generation", generation, "--batch", fmt.Sprintf("00000000-0000-4000-8000-%012d", batch+1), "--file", file}
		done := run(args...)
		if again := run(args...).Revision; again != done.Revision {
			t.Fatalf("a repeated batch moved the enrollment from %s to %s", done.Revision, again)
		}
		cursor, err := strconv.Atoi(done.Status.EnrollCursor)
		if err != nil || cursor <= next {
			t.Fatalf("batch %d stopped at %q, from %d", batch, done.Status.EnrollCursor, next)
		}
		next, rev = cursor, done.Revision
	}
	for args := []string{"verify", "--expected-revision", rev}; ; {
		page = run(args...)
		if rev = page.Revision; page.Complete {
			break
		}
		args = []string{"verify", "--expected-revision", rev, "--cursor", page.NextCursor}
	}
	if err := f.create("early"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("create before activation: %v", err)
	}
	run("activate", "--expected-revision", rev, "--inventory-generation", generation, "--inventory-sha256", page.Status.InventoryDigest,
		"--verify-sha256", page.Status.VerifyDigest, "--binary-inventory-sha256", digest)
	v, err := f.svc.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "old"})
	if err != nil || len(v.Volume.Chunks) != chunks || v.Volume.Chunks[19].IsrRefs[0].GetDeviceUuid() != testStoreUUID("fl-a") {
		t.Fatalf("enrolled volume: %+v %v", v, err)
	}
	if out, _, err := f.run(admin, "stores"); err != nil || out != "" {
		t.Fatalf("stores of an enrolled volume: %s %v", out, err)
	}
}

// pagedClient serves one volume in pages of one chunk, and refuses the first reads of page
// refused, as when the volume changes meanwhile.
type pagedClient struct {
	metav1.MetadataServiceClient
	refused  uint32
	refusals int
}

func (c *pagedClient) GetVolume(context.Context, *metav1.GetVolumeRequest, ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	return nil, status.Error(codes.FailedPrecondition, "paged volume")
}

func (c *pagedClient) ReadIdentityVolumePage(_ context.Context, r *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	if r.NextChunk == c.refused && c.refusals > 0 {
		c.refusals--
		return nil, status.Error(codes.Aborted, "page predicates changed")
	}
	page := &metav1.ReadIdentityVolumePageResponse{Header: &metav1.Volume{FirstEpoch: 1}, NextChunk: r.NextChunk + 1, Complete: r.NextChunk == 2}
	page.Chunks = append(page.Chunks, &metav1.IndexedChunk{Index: r.NextChunk, Chunk: &metav1.ChunkMeta{IsrVer: uint64(r.NextChunk)}})
	return page, nil
}

func TestReadChunksStartsAgainWhenTheVolumeChanges(t *testing.T) {
	for refused := range uint32(3) {
		chunks, err := readChunks(context.Background(), &pagedClient{refused: refused, refusals: 2}, "v")
		if err != nil || len(chunks) != 3 || chunks[2].IsrVer != 2 {
			t.Fatalf("page %d: %v %v", refused, chunks, err)
		}
		if _, err := readChunks(context.Background(), &pagedClient{refused: refused, refusals: 100}, "v"); status.Code(err) != codes.Aborted {
			t.Fatalf("a volume that never settles: %v", err)
		}
	}
}
