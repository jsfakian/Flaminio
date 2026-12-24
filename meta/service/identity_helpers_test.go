package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

func testStoreUUID(id string) string {
	sum := sha256.Sum256([]byte("flaminio-test-store:" + id))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func activateIdentityStore(t *testing.T, store kv.KV) {
	t.Helper()
	if store == nil {
		return
	}
	ctx := context.Background()
	e, ok, err := store.Get(ctx, identityModeKey())
	if err != nil {
		t.Fatal(err)
	}
	mode := domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1}
	if ok {
		cur, err := domain.DecodeIdentityMode(e.Value)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Mode == domain.ModeActive {
			return
		}
		mode.Generation = cur.Generation + 1
	}
	b, err := domain.EncodeIdentityMode(mode)
	if err != nil {
		t.Fatal(err)
	}
	rev := int64(0)
	if ok {
		rev = e.Rev
	}
	applied, err := store.Txn(ctx, []kv.Cmp{{Key: identityModeKey(), Rev: rev}}, []kv.Op{{Key: identityModeKey(), Value: b}})
	if err != nil || !applied {
		t.Fatalf("activate identity: %v %v", applied, err)
	}
}

func newTestService(t *testing.T, store kv.KV, opts Options) *Service {
	t.Helper()
	activateIdentityStore(t, store)
	return New(store, opts)
}

func registerStore(ctx context.Context, s *Service, id, addr string, labels map[string]string) error {
	_, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{
		Id: id, Address: addr, Labels: labels, StoreUuid: testStoreUUID(id),
	}})
	return err
}

// testCapacity is a store with room for every test's volumes.
func testCapacity() *metav1.CapacityReport {
	return &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}
}

// initCapacity gives the nodes of an older cluster their ledgers.
func initCapacity(t *testing.T, s *Service, all bool) *metav1.InitCapacityResponse {
	t.Helper()
	r, err := s.InitCapacity(context.Background(), &metav1.InitCapacityRequest{All: all})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func heartbeatStore(t *testing.T, s *Service, id string) {
	t.Helper()
	ctx := context.Background()
	nodes, err := s.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var uuid string
	var gen uint64
	for _, n := range nodes.Nodes {
		if n.Id == id {
			uuid, gen = n.StoreUuid, n.StoreGeneration
			break
		}
	}
	if uuid == "" {
		uuid = testStoreUUID(id)
		gen = 1
	}
	if _, err := s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: id, StoreUuid: uuid, StoreGeneration: gen, Capacity: testCapacity()}); err != nil {
		t.Fatal(err)
	}
}

func replicaNodesOf(c *metav1.ChunkMeta) []string {
	var out []string
	for _, r := range c.GetReplicaRefs() {
		out = append(out, r.GetNode())
	}
	return out
}

func isrNodesOf(c *metav1.ChunkMeta) []string {
	var out []string
	for _, r := range c.GetIsrRefs() {
		out = append(out, r.GetNode())
	}
	return out
}

func refsOfNodes(nodes ...string) []*metav1.ReplicaRef {
	out := make([]*metav1.ReplicaRef, len(nodes))
	for i, n := range nodes {
		out[i] = &metav1.ReplicaRef{Node: n, DeviceUuid: testStoreUUID(n)}
	}
	return out
}

func earnInitialChunksErr(s *Service, id string) error {
	ctx := context.Background()
	_, chunks, _, err := s.readIdentityVolume(ctx, id)
	if err != nil {
		return err
	}
	for i, c := range chunks {
		if len(c.InitialPendingRefs) == 0 {
			continue
		}
		c.InitialPendingRefs = nil
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			return err
		}
		ok, err := s.kv.Txn(ctx, nil, []kv.Op{{Key: chunkKey(id, uint32(i)), Value: b}})
		if err != nil || !ok {
			return err
		}
	}
	return nil
}

func earnInitialChunks(t *testing.T, s *Service, id string) {
	t.Helper()
	if err := earnInitialChunksErr(s, id); err != nil {
		t.Fatal(err)
	}
}

func chunkNodes(c *metav1.ChunkMeta) []string {
	if refs := replicaNodesOf(c); len(refs) > 0 {
		return refs
	}
	return c.GetReplicas()
}

func chunkISR(c *metav1.ChunkMeta) []string {
	if refs := isrNodesOf(c); len(refs) > 0 {
		return refs
	}
	return c.GetIsr()
}

func isrChange(chunk uint32, ver uint64, nodes ...string) *metav1.IsrChange {
	return &metav1.IsrChange{Chunk: chunk, ExpectedVer: ver, NewIsrRefs: refsOfNodes(nodes...)}
}

func moveChunk(ctx context.Context, s *Service, volume string, chunk uint32, from, to string) (*metav1.MoveReplicaResponse, error) {
	got, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: volume})
	if err != nil {
		return nil, err
	}
	h := got.GetVolume()
	if int(chunk) >= len(h.GetChunks()) {
		return nil, s.chunkMissing(ctx, volume, chunk)
	}
	nodes, err := s.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return nil, err
	}
	gen := uint64(1)
	for _, n := range nodes.Nodes {
		if n.Id == to {
			gen = n.StoreGeneration
		}
	}
	c := h.GetChunks()[chunk]
	sum := sha256.Sum256([]byte("move:" + volume + ":" + from + ":" + to))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return s.MoveReplica(ctx, &metav1.MoveReplicaRequest{
		Volume: volume, Chunk: chunk, FirstEpoch: h.GetFirstEpoch(), ExpectedVer: c.GetIsrVer(),
		FromRef:                 &metav1.ReplicaRef{Node: from, DeviceUuid: testStoreUUID(from)},
		ToRef:                   &metav1.ReplicaRef{Node: to, DeviceUuid: testStoreUUID(to)},
		ExpectedStoreGeneration: gen, Operation: sum[:16],
	})
}

func listNodeTombstones(t *testing.T, s *Service, node string) *metav1.ListTombstonesResponse {
	t.Helper()
	return tombstoneList(t, s, node)
}

func confirmListedCtx(ctx context.Context, t *testing.T, s *Service, node, volume string) error {
	t.Helper()
	list := tombstoneList(t, s, node)
	for _, tb := range list.Tombstones {
		if tb.GetVolume() != volume {
			continue
		}
		nodes, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
		if err != nil {
			return err
		}
		gen := uint64(1)
		for _, n := range nodes.Nodes {
			if n.Id == node {
				gen = n.StoreGeneration
			}
		}
		_, err = s.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{
			Volume: volume, Node: node, Ref: tb.Ref, FirstEpoch: tb.FirstEpoch,
			ObservedStoreGeneration: gen, ExpectedRootRevision: tb.RootRevision,
			ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
			LegacyIncarnation: tb.LegacyIncarnation,
		})
		return err
	}
	return confirmNodeTombstone(t, s, node, volume)
}

func confirmNodeTombstone(t *testing.T, s *Service, node, volume string) error {
	t.Helper()
	nodes, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
	if err != nil {
		return err
	}
	uuid, gen := testStoreUUID(node), uint64(1)
	for _, n := range nodes.Nodes {
		if n.Id == node {
			uuid, gen = n.StoreUuid, n.StoreGeneration
			break
		}
	}
	list, err := s.ListTombstones(context.Background(), &metav1.ListTombstonesRequest{
		Node: node, Ref: &metav1.ReplicaRef{Node: node, DeviceUuid: uuid}, ObservedStoreGeneration: gen, Limit: 32,
	})
	if err != nil {
		return err
	}
	for _, tb := range list.Tombstones {
		if tb.GetVolume() != volume {
			continue
		}
		_, err = s.ConfirmDeletion(context.Background(), &metav1.ConfirmDeletionRequest{
			Volume: volume, Node: node, Ref: tb.Ref, FirstEpoch: tb.FirstEpoch,
			ObservedStoreGeneration: gen, ExpectedRootRevision: tb.RootRevision,
			ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
			LegacyIncarnation: tb.LegacyIncarnation,
		})
		return err
	}
	return nil
}

func tombstoneList(t *testing.T, s *Service, node string) *metav1.ListTombstonesResponse {
	t.Helper()
	nodes, err := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var uuid string
	var gen uint64
	for _, n := range nodes.Nodes {
		if n.Id == node {
			uuid, gen = n.StoreUuid, n.StoreGeneration
			break
		}
	}
	if uuid == "" {
		uuid, gen = testStoreUUID(node), 1
	}
	r, err := s.ListTombstones(context.Background(), &metav1.ListTombstonesRequest{
		Node: node, Ref: &metav1.ReplicaRef{Node: node, DeviceUuid: uuid}, ObservedStoreGeneration: gen, Limit: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func identityStoreActive(store kv.KV) bool {
	if store == nil {
		return false
	}
	e, ok, err := store.Get(context.Background(), identityModeKey())
	if err != nil || !ok {
		return false
	}
	mode, err := domain.DecodeIdentityMode(e.Value)
	return err == nil && mode.Mode == domain.ModeActive
}

func testIdentityRefs(nodes []string) []domain.ReplicaRef {
	refs := make([]domain.ReplicaRef, len(nodes))
	for i, n := range nodes {
		refs[i] = domain.ReplicaRef{Node: n, DeviceUUID: testStoreUUID(n)}
	}
	return domain.SortRefs(refs)
}

func testIdentityChunkBytes(t *testing.T, c domain.Chunk) []byte {
	t.Helper()
	ic := domain.IdentityChunk{
		IdentitySchema: domain.IdentitySchema,
		ReplicaRefs:    testIdentityRefs(c.Replicas),
		ISRRefs:        testIdentityRefs(c.ISR),
		ISRVer:         c.ISRVer,
	}
	if c.Moving != nil {
		from := domain.ReplicaRef{Node: c.Moving.From, DeviceUUID: testStoreUUID(c.Moving.From)}
		to := domain.ReplicaRef{Node: c.Moving.To, DeviceUUID: testStoreUUID(c.Moving.To)}
		ic.MovingFromRef, ic.MovingToRef = &from, &to
		ic.MoveKind = domain.MoveKindMove
		ic.MoveOperation = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		if !containsTestRef(ic.ReplicaRefs, to) {
			ic.ReplicaRefs = domain.SortRefs(append(ic.ReplicaRefs, to))
		}
	}
	b, err := domain.EncodeIdentityChunk(ic)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func containsTestRef(refs []domain.ReplicaRef, want domain.ReplicaRef) bool {
	for _, r := range refs {
		if r == want {
			return true
		}
	}
	return false
}

func writeTestChunk(t *testing.T, backend kv.KV, volume string, i uint32, c domain.Chunk) {
	t.Helper()
	if identityStoreActive(backend) {
		writeTestOps(t, backend, kv.Op{Key: chunkKey(volume, i), Value: testIdentityChunkBytes(t, c)})
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, backend, kv.Op{Key: chunkKey(volume, i), Value: b})
}

func convertLegacyTestChunks(t *testing.T, backend kv.KV, volume string) {
	t.Helper()
	if !identityStoreActive(backend) {
		return
	}
	entries, err := backend.List(context.Background(), chunkPrefix(volume))
	if err != nil {
		t.Fatal(err)
	}
	he, ok, err := backend.Get(context.Background(), volumeKey(volume))
	if err != nil {
		t.Fatal(err)
	}
	replicas := uint32(1)
	if ok {
		if h, identity, derr := decodeStoredHeader(volume, he.Value); derr == nil && identity {
			replicas = h.Replicas
		}
	}
	for _, e := range entries {
		if _, err := domain.DecodeIdentityChunk(e.Value, replicas); err == nil {
			continue
		}
		var c domain.Chunk
		if err := json.Unmarshal(e.Value, &c); err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, backend, kv.Op{Key: e.Key, Value: testIdentityChunkBytes(t, c)})
	}
}

func writeCreatingHeader(t *testing.T, backend kv.KV, h domain.Header) {
	t.Helper()
	writeTestHeader(t, backend, h)
}

func writePlanChunk(t *testing.T, backend kv.KV, op string, i uint32, c domain.Chunk) {
	t.Helper()
	if identityStoreActive(backend) {
		writeTestOps(t, backend, kv.Op{Key: createPlanKey(op, i), Value: testIdentityChunkBytes(t, c)})
		return
	}
	b, err := encodeRecord(c)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, backend, kv.Op{Key: createPlanKey(op, i), Value: b})
}

func confirmListed(t *testing.T, s *Service, node, volume string) {
	t.Helper()
	list := tombstoneList(t, s, node)
	for _, tb := range list.Tombstones {
		if tb.GetVolume() != volume {
			continue
		}
		if _, err := s.ConfirmDeletion(context.Background(), &metav1.ConfirmDeletionRequest{
			Volume: volume, Node: node, Ref: tb.Ref, FirstEpoch: tb.FirstEpoch,
			ObservedStoreGeneration: 1, ExpectedRootRevision: tb.RootRevision,
			ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
			LegacyIncarnation: tb.LegacyIncarnation,
		}); err != nil {
			// generation may not be 1 after UUID changes; retry with listed node generation
			nodes, lerr := s.ListNodes(context.Background(), &metav1.ListNodesRequest{})
			if lerr != nil {
				t.Fatal(err)
			}
			gen := uint64(1)
			for _, n := range nodes.Nodes {
				if n.Id == node {
					gen = n.StoreGeneration
				}
			}
			if _, err := s.ConfirmDeletion(context.Background(), &metav1.ConfirmDeletionRequest{
				Volume: volume, Node: node, Ref: tb.Ref, FirstEpoch: tb.FirstEpoch,
				ObservedStoreGeneration: gen, ExpectedRootRevision: tb.RootRevision,
				ExpectedRefRevision: tb.RefRevision, DeletionOperation: tb.DeletionOperation,
				LegacyIncarnation: tb.LegacyIncarnation,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
}
