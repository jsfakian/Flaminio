package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

const (
	grantTTL          = 30 * time.Second
	grantMaxRecords   = 128
	grantMaxBytes     = 64 << 20
	grantPageRows     = 256
	grantPageBytes    = 136 << 10
	grantOpenMaxBytes = 512 << 10
	// grantRangeRows bounds one range read of a page's chunks: 2 MiB of the largest records.
	grantRangeRows = 256
)

type grantRecord struct {
	// mu guards the page state: offset, rows, prevCursor, prevPage and finished. The rest is
	// fixed at Open. It is taken without the table's lock, so a page read holds up no other grant.
	mu         sync.Mutex
	id         []byte
	caller     string
	tokenHash  [32]byte
	node       string
	uuid       string
	generation uint64
	volume     string
	firstEpoch uint64
	lid        []byte
	epoch      uint64
	session    uint64
	profile    uint32
	chunks     []uint32
	snapshot   kv.Snapshot
	headerRev  int64
	sizeBytes  uint64 // of the header at headerRev, as chunkBytes
	chunkBytes uint64
	nodeRev    int64
	gateRev    int64
	modeRev    int64
	gateGen    uint64
	digest     [32]byte
	rows       []*metav1.SessionAssignment
	offset     uint32
	prevCursor uint32
	prevPage   *metav1.ReadReplicaGrantPageResponse
	finished   *metav1.ReplicaGrantProof
	deadline   time.Time
	bytes      int
}

type grantTable struct {
	mu      sync.Mutex
	records map[string]*grantRecord
	bytes   int
}

func (s *Service) grants() *grantTable {
	s.grantOnce.Do(func() {
		s.grantTable = &grantTable{records: map[string]*grantRecord{}}
	})
	return s.grantTable
}

func (s *Service) expireGrantsLocked(t *grantTable) {
	now := time.Now()
	for id, g := range t.records {
		if now.After(g.deadline) {
			s.kv.EndSnapshot(context.Background(), g.snapshot.Handle)
			t.bytes -= g.bytes
			delete(t.records, id)
		}
	}
}

func (s *Service) expireGrants() {
	t := s.grants()
	t.mu.Lock()
	defer t.mu.Unlock()
	s.expireGrantsLocked(t)
}

func (s *Service) OpenReplicaGrant(ctx context.Context, r *metav1.OpenReplicaGrantRequest) (*metav1.OpenReplicaGrantResponse, error) {
	s.expireGrants()
	if s.opts.TrustDomain == "" {
		return nil, status.Error(codes.PermissionDenied, "grant refuses insecure mode")
	}
	if proto.Size(r) > grantOpenMaxBytes || len(r.GetToken()) > 4096 {
		return nil, status.Error(codes.InvalidArgument, "grant request exceeds bound")
	}
	if !domain.ValidID(r.GetNode()) || !domain.ValidStoreUUID(r.GetStoreUuid()) || !domain.ValidID(r.GetVolume()) {
		return nil, errStatus(fmt.Errorf("%w: grant identity", domain.ErrInvalid))
	}
	if r.GetStoreGeneration() == 0 || r.GetEpoch() == 0 || r.GetSession() == 0 {
		return nil, errStatus(fmt.Errorf("%w: grant lifetime", domain.ErrInvalid))
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
	}
	chunks := slices.Clone(r.GetChunks())
	if !slices.IsSorted(chunks) {
		return nil, errStatus(fmt.Errorf("%w: chunks must be sorted unique", domain.ErrInvalid))
	}
	for i := 1; i < len(chunks); i++ {
		if chunks[i] == chunks[i-1] {
			return nil, errStatus(fmt.Errorf("%w: chunks must be sorted unique", domain.ErrInvalid))
		}
	}
	if r.GetProfile() > 4 {
		return nil, errStatus(fmt.Errorf("%w: profile", domain.ErrInvalid))
	}
	if r.GetProfile() == 1 || r.GetProfile() == 2 || r.GetProfile() == 4 {
		return nil, status.Error(codes.FailedPrecondition, "unsupported grant profile")
	}
	caller, authenticated := callerOf(ctx)
	callerID := "insecure"
	if authenticated {
		if caller.Component != "io" || caller.Node != r.GetNode() {
			return nil, status.Error(codes.PermissionDenied, "grant is own-node io only")
		}
		callerID = caller.String()
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, err
	}
	snap, err := s.kv.BeginSnapshot(ctx, grantTTL)
	if err != nil {
		return nil, errStatus(err)
	}
	he, hok, err := s.kv.GetAt(ctx, snap, volumeKey(r.GetVolume()))
	if err != nil || !hok {
		s.kv.EndSnapshot(ctx, snap.Handle)
		if err != nil {
			return nil, errStatus(err)
		}
		return nil, errStatus(fmt.Errorf("%w: volume %q", domain.ErrNotFound, r.GetVolume()))
	}
	h, err := domain.DecodeIdentityHeader(he.Value)
	if err != nil {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.DataLoss, err.Error())
	}
	if h.Creating || h.Deleting || h.IdentityState == domain.IdentityStateQuarantined {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "volume cannot grant")
	}
	if h.FirstEpoch != r.GetFirstEpoch() || h.Epoch != r.GetEpoch() || h.LegacyIncarnation != lid {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "grant incarnation or epoch")
	}
	if h.FirstEpoch == 0 && (r.GetProfile() != 3 || lid == "") {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "legacy grant profile")
	}
	if h.FirstEpoch != 0 && r.GetProfile() != 0 {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "ordinary grant profile")
	}
	if err := s.verifyReplicaToken(r.GetToken(), h.ID, h.FirstEpoch, h.Epoch, h.Target, r.GetLegacyIncarnation()); err != nil {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, err
	}
	ne, nok, err := s.kv.GetAt(ctx, snap, nodeKey(r.GetNode()))
	if err != nil || !nok {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, r.GetNode()))
	}
	le, lok, err := s.kv.GetAt(ctx, snap, storeLifetimeKey(r.GetNode()))
	if err != nil || !lok {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "store lifetime missing")
	}
	life, err := domain.DecodeStoreLifetime(le.Value)
	if err != nil || life.LastUUID == nil || *life.LastUUID != r.GetStoreUuid() || life.Generation != r.GetStoreGeneration() {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "store lifetime mismatch")
	}
	ge, gok, err := s.kv.GetAt(ctx, snap, replicaGateKey(h.ID))
	if err != nil || !gok {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
	}
	gate, err := domain.DecodeReplicaGate(ge.Value)
	if err != nil {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.DataLoss, err.Error())
	}
	count, err := h.ChunkCount()
	if err != nil {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, errStatus(err)
	}
	maxChunks := 65536
	if len(chunks) == 0 {
		held := false
		want := domain.ReplicaRef{Node: r.GetNode(), DeviceUUID: r.GetStoreUuid()}
		for _, f := range h.FencedRefs {
			if f == want {
				held = true
				break
			}
		}
		if !held {
			s.kv.EndSnapshot(ctx, snap.Handle)
			return nil, status.Error(codes.FailedPrecondition, "empty grant requires a retained fence holder")
		}
	}
	for _, c := range chunks {
		if int(c) >= count || int(c) >= maxChunks {
			s.kv.EndSnapshot(ctx, snap.Handle)
			return nil, errStatus(fmt.Errorf("%w: chunk %d out of range", domain.ErrInvalid, c))
		}
	}
	digest := grantDigest(callerID, r.GetNode(), r.GetStoreUuid(), r.GetVolume(), r.GetStoreGeneration(), r.GetFirstEpoch(), r.GetEpoch(), r.GetSession(), r.GetProfile(), r.GetLegacyIncarnation(), r.GetToken(), chunks)
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, errStatus(err)
	}
	rec := &grantRecord{
		id: id[:], caller: callerID, tokenHash: sha256.Sum256(r.GetToken()),
		node: r.GetNode(), uuid: r.GetStoreUuid(), generation: r.GetStoreGeneration(),
		volume: r.GetVolume(), firstEpoch: r.GetFirstEpoch(), lid: append([]byte(nil), r.GetLegacyIncarnation()...),
		epoch: r.GetEpoch(), session: r.GetSession(), profile: r.GetProfile(), chunks: chunks,
		snapshot: snap, headerRev: he.Rev, sizeBytes: h.SizeBytes, chunkBytes: h.ChunkBytes, nodeRev: ne.Rev, gateRev: ge.Rev, modeRev: modeRev,
		gateGen: gate.Generation, digest: digest, deadline: time.Now().Add(grantTTL),
		bytes: 1024 + len(chunks)*512,
	}
	t := s.grants()
	t.mu.Lock()
	if len(t.records) >= grantMaxRecords || t.bytes+rec.bytes > grantMaxBytes {
		t.mu.Unlock()
		s.kv.EndSnapshot(ctx, snap.Handle)
		return nil, status.Error(codes.ResourceExhausted, "grant capacity exhausted")
	}
	t.records[hex.EncodeToString(id[:])] = rec
	t.bytes += rec.bytes
	t.mu.Unlock()
	return &metav1.OpenReplicaGrantResponse{Grant: id[:], Cursor: 0, RequestDigest: digest[:], ExpiresInMs: uint32(grantTTL / time.Millisecond)}, nil
}

// grantOf returns the caller's live grant. The caller locks its page state.
func (s *Service) grantOf(ctx context.Context, grant []byte) (*grantRecord, error) {
	t := s.grants()
	t.mu.Lock()
	defer t.mu.Unlock()
	s.expireGrantsLocked(t)
	return s.lookupGrantLocked(t, grant, grantCaller(ctx))
}

func (s *Service) lookupGrantLocked(t *grantTable, grant []byte, caller string) (*grantRecord, error) {
	if len(grant) != 32 {
		return nil, status.Error(codes.InvalidArgument, "grant id")
	}
	g, ok := t.records[hex.EncodeToString(grant)]
	if !ok || time.Now().After(g.deadline) {
		return nil, status.Error(codes.Aborted, "unknown or expired grant")
	}
	if g.caller != caller {
		return nil, status.Error(codes.PermissionDenied, "grant caller")
	}
	return g, nil
}

func grantCaller(ctx context.Context) string {
	if id, ok := callerOf(ctx); ok {
		return id.String()
	}
	return "insecure"
}

func (s *Service) ReadReplicaGrantPage(ctx context.Context, r *metav1.ReadReplicaGrantPageRequest) (*metav1.ReadReplicaGrantPageResponse, error) {
	g, err := s.grantOf(ctx, r.GetGrant())
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.GetCursor() == g.prevCursor && g.prevPage != nil && r.GetCursor() != g.offset {
		return proto.Clone(g.prevPage).(*metav1.ReadReplicaGrantPageResponse), nil
	}
	if r.GetCursor() != g.offset {
		return nil, status.Error(codes.Aborted, "grant cursor")
	}
	hEntry, ok, err := s.kv.GetAt(ctx, g.snapshot, volumeKey(g.volume))
	if err != nil || !ok {
		return nil, status.Error(codes.Aborted, "grant snapshot lost")
	}
	h, err := domain.DecodeIdentityHeader(hEntry.Value)
	if err != nil {
		return nil, status.Error(codes.DataLoss, err.Error())
	}
	ref := domain.ReplicaRef{Node: g.node, DeviceUUID: g.uuid}
	page := &metav1.ReadReplicaGrantPageResponse{RequestDigest: g.digest[:]}
	want := g.chunks[g.offset:]
	want = want[:min(len(want), grantPageRows)]
	entries, err := s.grantChunks(ctx, g.snapshot, g.volume, want)
	if err != nil {
		return nil, status.Error(codes.Aborted, "grant snapshot lost")
	}
	// The page's state changes only once it is whole: a retry after an error starts it again.
	used := 0
	for _, idx := range want {
		ce, cok := entries[chunkKey(g.volume, idx)]
		if !cok {
			return nil, status.Error(codes.FailedPrecondition, "grant chunk missing")
		}
		c, err := domain.DecodeIdentityChunk(ce.Value, h.Replicas)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if c.IdentityState == domain.IdentityStateQuarantined {
			return nil, status.Error(codes.FailedPrecondition, "chunk is quarantined")
		}
		row, err := assignmentFor(h, c, idx, ref)
		if err != nil {
			return nil, err
		}
		if proto.Size(row) > 512 {
			return nil, status.Error(codes.ResourceExhausted, "grant row exceeds bound")
		}
		if used+proto.Size(row) > grantPageBytes && len(page.Assignments) > 0 {
			break
		}
		page.Assignments = append(page.Assignments, row)
		used += proto.Size(row)
	}
	g.rows = append(g.rows, page.Assignments...)
	g.offset += uint32(len(page.Assignments))
	page.NextCursor = g.offset
	page.Complete = int(g.offset) == len(g.chunks)
	g.prevCursor = r.GetCursor()
	g.prevPage = proto.Clone(page).(*metav1.ReadReplicaGrantPageResponse)
	return page, nil
}

// grantChunks returns the records of the sorted chunks in want at the snapshot, by key; a chunk
// without one is absent. It reads windows of neighbouring chunks, of which a node holds only
// some: a request for each chunk would keep a session of a large volume from opening before its
// request timeout.
func (s *Service) grantChunks(ctx context.Context, snap kv.Snapshot, volume string, want []uint32) (map[string]kv.Entry, error) {
	out := make(map[string]kv.Entry, len(want))
	for len(want) > 0 {
		first := want[0]
		after := ""
		if first > 0 {
			after = chunkKey(volume, first-1)
		}
		limit := min(int(want[len(want)-1]-first)+1, grantRangeRows)
		page, _, complete, err := s.kv.ListPage(ctx, snap, chunkPrefix(volume), after, limit, 0)
		if err != nil {
			return nil, err
		}
		read := make(map[string]kv.Entry, len(page))
		for _, e := range page {
			read[e.Key] = e
		}
		left := len(want)
		// Every chunk up to the last record read is settled: read, or absent.
		for len(want) > 0 && (complete || len(page) > 0 && chunkKey(volume, want[0]) <= page[len(page)-1].Key) {
			if e, ok := read[chunkKey(volume, want[0])]; ok {
				out[e.Key] = e
			}
			want = want[1:]
		}
		if len(want) == left {
			return nil, fmt.Errorf("volume %q has a key that names no chunk", volume)
		}
	}
	return out, nil
}

func assignmentFor(h domain.IdentityHeader, c domain.IdentityChunk, chunk uint32, ref domain.ReplicaRef) (*metav1.SessionAssignment, error) {
	row := &metav1.SessionAssignment{Chunk: chunk, Ref: refPB(ref), ChunkVersion: c.ISRVer, PendingInitialCount: uint32(len(c.InitialPendingRefs))}
	placed := false
	for _, r := range c.ReplicaRefs {
		if r == ref {
			placed = true
			break
		}
	}
	inISR := false
	for _, r := range c.ISRRefs {
		if r == ref {
			inISR = true
			break
		}
	}
	pending := false
	for _, r := range c.InitialPendingRefs {
		if r == ref {
			pending = true
			break
		}
	}
	// A move adds its destination to the replica set before the first Hello, so a placed one may
	// have no copy yet. Its target copies the whole chunk to it whenever it is out of the ISR. A
	// replacement places the new store only as it joins: placed, it has a copy.
	destination := c.MovingToRef != nil && *c.MovingToRef == ref
	switch {
	case pending && c.InitialOperation != "":
		if h.FirstEpoch == 0 {
			return nil, status.Error(codes.FailedPrecondition, "legacy chunks are already earned")
		}
		row.Role = metav1.Role_ROLE_INITIAL
		row.Operation = mustHex(c.InitialOperation)
	case inISR:
		row.Role = metav1.Role_ROLE_MEMBER
	case placed && !(destination && c.MoveKind == domain.MoveKindMove):
		row.Role = metav1.Role_ROLE_REJOIN
	case destination:
		if c.MoveKind == domain.MoveKindReplacement {
			row.Role = metav1.Role_ROLE_REPLACEMENT_DEST
		} else {
			row.Role = metav1.Role_ROLE_MOVE_DEST
		}
		row.Operation = mustHex(c.MoveOperation)
	default:
		// The grant's other chunks still open: only this one gives the store nothing.
		return &metav1.SessionAssignment{Chunk: chunk, Role: metav1.Role_ROLE_NOT_HELD, Ref: row.Ref, ChunkVersion: c.ISRVer}, nil
	}
	return row, nil
}

func (s *Service) FinishReplicaGrant(ctx context.Context, r *metav1.FinishReplicaGrantRequest) (*metav1.FinishReplicaGrantResponse, error) {
	g, err := s.grantOf(ctx, r.GetGrant())
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(r.GetRequestDigest()) != 32 || string(r.GetRequestDigest()) != string(g.digest[:]) {
		return nil, status.Error(codes.Aborted, "grant digest")
	}
	if g.finished != nil {
		return &metav1.FinishReplicaGrantResponse{Proof: proto.Clone(g.finished).(*metav1.ReplicaGrantProof)}, nil
	}
	if int(g.offset) != len(g.chunks) {
		return nil, status.Error(codes.Aborted, "grant pages incomplete")
	}
	ok, err := s.kv.Check(ctx, []kv.Cmp{
		{Key: volumeKey(g.volume), Rev: g.headerRev},
		{Key: nodeKey(g.node), Rev: g.nodeRev},
		{Key: replicaGateKey(g.volume), Rev: g.gateRev},
		{Key: identityModeKey(), Rev: g.modeRev},
	})
	if err != nil {
		return nil, errStatus(err)
	}
	if !ok {
		return nil, status.Error(codes.Aborted, "grant authority changed")
	}
	proof := &metav1.ReplicaGrantProof{
		Grant: g.id, RequestDigest: g.digest[:], FloorEpoch: g.epoch, StoreGeneration: g.generation,
		SnapshotRevision: uint64(g.snapshot.Revision), ReplicaGate: g.gateGen, Profile: g.profile,
		LegacyIncarnation: append([]byte(nil), g.lid...), SizeBytes: g.sizeBytes, ChunkBytes: g.chunkBytes,
	}
	g.finished = proof
	return &metav1.FinishReplicaGrantResponse{Proof: proto.Clone(proof).(*metav1.ReplicaGrantProof)}, nil
}

func (s *Service) CancelReplicaGrant(ctx context.Context, r *metav1.CancelReplicaGrantRequest) (*metav1.CancelReplicaGrantResponse, error) {
	if len(r.GetGrant()) != 32 {
		return nil, status.Error(codes.InvalidArgument, "grant id")
	}
	t := s.grants()
	t.mu.Lock()
	defer t.mu.Unlock()
	id := hex.EncodeToString(r.GetGrant())
	if g, ok := t.records[id]; ok {
		if g.caller != grantCaller(ctx) {
			return nil, status.Error(codes.PermissionDenied, "grant caller")
		}
		s.kv.EndSnapshot(ctx, g.snapshot.Handle)
		t.bytes -= g.bytes
		delete(t.records, id)
	}
	return &metav1.CancelReplicaGrantResponse{}, nil
}

func (s *Service) CompleteInitialReplicas(ctx context.Context, r *metav1.CompleteInitialReplicasRequest) (*metav1.CompleteInitialReplicasResponse, error) {
	if s.opts.TrustDomain == "" {
		return nil, status.Error(codes.PermissionDenied, "completion refuses insecure mode")
	}
	if len(r.GetRows()) < 1 || len(r.GetRows()) > 32 || proto.Size(r) > 8192 {
		return nil, errStatus(fmt.Errorf("%w: completion rows", domain.ErrInvalid))
	}
	ref, err := refFromPB(r.GetRef())
	if err != nil {
		return nil, errStatus(err)
	}
	op, err := operationHex(r.GetInitialOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	g, err := s.grantOf(ctx, r.GetGrant())
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.finished == nil || g.volume != r.GetVolume() || g.firstEpoch != r.GetFirstEpoch() || g.epoch != r.GetEpoch() ||
		g.node != ref.Node || g.uuid != ref.DeviceUUID || g.generation != r.GetStoreGeneration() {
		g.mu.Unlock()
		return nil, status.Error(codes.Aborted, "completion grant mismatch")
	}
	grantRows := append([]*metav1.SessionAssignment(nil), g.rows...)
	g.mu.Unlock()
	uuid, err := domain.StoreUUIDBytes(ref.DeviceUUID)
	if err != nil {
		return nil, errStatus(err)
	}
	var opb [16]byte
	copy(opb[:], r.GetInitialOperation())
	seen := map[uint32]bool{}
	for _, row := range r.GetRows() {
		if seen[row.GetChunk()] || len(row.GetDurableEvidence()) != 32 {
			return nil, errStatus(fmt.Errorf("%w: completion row", domain.ErrInvalid))
		}
		seen[row.GetChunk()] = true
		want := initialEvidence(uuid, r.GetFirstEpoch(), r.GetEpoch(), r.GetStoreGeneration(), opb, row.GetChunk(), r.GetEpoch())
		if string(row.GetDurableEvidence()) != string(want[:]) {
			return nil, status.Error(codes.FailedPrecondition, "durable evidence")
		}
		found := false
		for _, a := range grantRows {
			if a.GetChunk() == row.GetChunk() && a.GetRole() == metav1.Role_ROLE_INITIAL {
				found = true
				break
			}
		}
		if !found {
			return nil, status.Error(codes.FailedPrecondition, "row was not INITIAL")
		}
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return nil, err
		}
		h, hrev, err := s.readIdentityHeader(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		if h.FirstEpoch != r.GetFirstEpoch() || h.Epoch != r.GetEpoch() {
			return nil, status.Error(codes.Aborted, "completion epoch")
		}
		life, _, lifeOK, err := s.readLifetime(ctx, ref.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		if !lifeOK || life.LastUUID == nil || *life.LastUUID != ref.DeviceUUID || life.Generation != r.GetStoreGeneration() {
			return nil, status.Error(codes.FailedPrecondition, "completion lifetime")
		}
		gate, grev, gok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		ne, nok, err := s.kv.Get(ctx, nodeKey(ref.Node))
		if err != nil {
			return nil, errStatus(err)
		}
		if !nok {
			return nil, errStatus(fmt.Errorf("%w: node", domain.ErrNotFound))
		}
		out := &metav1.CompleteInitialReplicasResponse{}
		cmps := []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: hrev},
			{Key: nodeKey(ref.Node), Rev: ne.Rev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
		}
		ops := []kv.Op{}
		for _, row := range r.GetRows() {
			e, ok, err := s.kv.GetBounded(ctx, chunkKey(h.ID, row.GetChunk()), domain.MaxIdentityChunkBytes)
			if err != nil {
				return nil, errStatus(err)
			}
			if !ok {
				return nil, status.Error(codes.FailedPrecondition, "chunk missing")
			}
			c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
			if err != nil {
				return nil, status.Error(codes.DataLoss, err.Error())
			}
			if c.ISRVer != row.GetExpectedVersion() && c.InitialOperation == op {
				placed := false
				for _, p := range c.ReplicaRefs {
					if p == ref {
						placed = true
					}
				}
				stillPending := false
				for _, p := range c.InitialPendingRefs {
					if p == ref {
						stillPending = true
					}
				}
				if placed && !stillPending {
					out.Results = append(out.Results, &metav1.InitialResult{Chunk: row.GetChunk(), Result: metav1.InitialResultCode_INITIAL_RESULT_CODE_ALREADY_EARNED, Version: c.ISRVer})
					continue
				}
			}
			if c.ISRVer != row.GetExpectedVersion() {
				return nil, status.Error(codes.Aborted, "chunk version")
			}
			if err := domain.ConsumeInitial(&c, ref, op); err != nil {
				return nil, errStatus(err)
			}
			c.ISRVer++
			b, err := domain.EncodeIdentityChunk(c)
			if err != nil {
				return nil, errStatus(err)
			}
			cmps = append(cmps, kv.Cmp{Key: e.Key, Rev: e.Rev})
			ops = append(ops, kv.Op{Key: e.Key, Value: b})
			out.Results = append(out.Results, &metav1.InitialResult{Chunk: row.GetChunk(), Result: metav1.InitialResultCode_INITIAL_RESULT_CODE_APPLIED, Version: c.ISRVer})
		}
		if len(ops) == 0 {
			return out, nil
		}
		gop, err := bumpGateOp(h.ID, gate)
		if err != nil {
			return nil, errStatus(err)
		}
		ops = append(ops, gop)
		ok, err := s.kv.Txn(ctx, cmps, ops)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			return out, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}
