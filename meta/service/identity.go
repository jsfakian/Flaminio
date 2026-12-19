package service

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

func storeLifetimeKey(node string) string { return domain.StoreLifetimeKey(node) }
func replicaGateKey(volume string) string { return domain.ReplicaGateKey(volume) }
func identityModeKey() string             { return domain.IdentityModeKey() }

func (s *Service) ensureIdentityMode(ctx context.Context) (domain.IdentityMode, int64, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return domain.IdentityMode{}, 0, err
			}
		}
		e, ok, err := s.kv.Get(ctx, identityModeKey())
		if err != nil {
			return domain.IdentityMode{}, 0, err
		}
		if ok {
			m, err := domain.DecodeIdentityMode(e.Value)
			if err != nil {
				return domain.IdentityMode{}, 0, status.Error(codes.DataLoss, err.Error())
			}
			return m, e.Rev, nil
		}
		b, err := domain.EncodeIdentityMode(domain.InitialMode())
		if err != nil {
			return domain.IdentityMode{}, 0, err
		}
		rev, applied, err := s.kv.TxnRev(ctx, []kv.Cmp{{Key: identityModeKey(), Rev: 0}}, []kv.Op{{Key: identityModeKey(), Value: b}})
		if err != nil {
			return domain.IdentityMode{}, 0, err
		}
		if applied {
			return domain.InitialMode(), rev, nil
		}
	}
	return domain.IdentityMode{}, 0, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) requireActiveReadOnly(ctx context.Context) error {
	e, ok, err := s.kv.Get(ctx, identityModeKey())
	if err != nil {
		return errStatus(err)
	}
	if !ok {
		return status.Error(codes.FailedPrecondition, "identity mode is not active")
	}
	m, err := domain.DecodeIdentityMode(e.Value)
	if err != nil {
		return status.Error(codes.DataLoss, err.Error())
	}
	if m.Mode != domain.ModeActive {
		return status.Error(codes.FailedPrecondition, "identity mode is not active")
	}
	return nil
}

func (s *Service) requireActive(ctx context.Context) (domain.IdentityMode, int64, error) {
	m, rev, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return m, 0, err
	}
	if m.Mode != domain.ModeActive {
		return m, rev, status.Error(codes.FailedPrecondition, "identity mode is not active")
	}
	return m, rev, nil
}

func (s *Service) requireEnrolling(ctx context.Context, operation string) (domain.IdentityMode, int64, error) {
	m, rev, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return m, 0, err
	}
	if m.Mode != domain.ModeEnrolling || m.Operation == nil || *m.Operation != operation {
		return m, rev, status.Error(codes.FailedPrecondition, "identity mode is not enrolling this operation")
	}
	return m, rev, nil
}

func (s *Service) readLifetime(ctx context.Context, node string) (domain.StoreLifetime, int64, bool, error) {
	e, ok, err := s.kv.GetBounded(ctx, storeLifetimeKey(node), domain.MaxLifetimeRecordBytes)
	if err != nil || !ok {
		return domain.StoreLifetime{}, 0, ok, err
	}
	l, err := domain.DecodeStoreLifetime(e.Value)
	if err != nil {
		return domain.StoreLifetime{}, 0, true, status.Error(codes.DataLoss, err.Error())
	}
	return l, e.Rev, true, nil
}

func (s *Service) readGate(ctx context.Context, volume string) (domain.ReplicaGate, int64, bool, error) {
	e, ok, err := s.kv.GetBounded(ctx, replicaGateKey(volume), domain.MaxGateRecordBytes)
	if err != nil || !ok {
		return domain.ReplicaGate{}, 0, ok, err
	}
	g, err := domain.DecodeReplicaGate(e.Value)
	if err != nil {
		return domain.ReplicaGate{}, 0, true, status.Error(codes.DataLoss, err.Error())
	}
	return g, e.Rev, true, nil
}

func (s *Service) ensureGate(ctx context.Context, volume string) (domain.ReplicaGate, int64, error) {
	g, rev, ok, err := s.readGate(ctx, volume)
	if err != nil {
		return g, 0, err
	}
	if ok {
		return g, rev, nil
	}
	b, err := domain.EncodeReplicaGate(domain.InitialGate())
	if err != nil {
		return domain.ReplicaGate{}, 0, err
	}
	rev, applied, err := s.kv.TxnRev(ctx, []kv.Cmp{{Key: replicaGateKey(volume), Rev: 0}}, []kv.Op{{Key: replicaGateKey(volume), Value: b}})
	if err != nil {
		return domain.ReplicaGate{}, 0, err
	}
	if applied {
		return domain.InitialGate(), rev, nil
	}
	g, rev, ok, err = s.readGate(ctx, volume)
	if err != nil {
		return g, 0, err
	}
	if !ok {
		return domain.ReplicaGate{}, 0, status.Error(codes.Aborted, "replica gate missing")
	}
	return g, rev, nil
}

func bumpGateOp(volume string, g domain.ReplicaGate) (kv.Op, error) {
	next, err := domain.NextGate(g)
	if err != nil {
		return kv.Op{}, err
	}
	b, err := domain.EncodeReplicaGate(next)
	if err != nil {
		return kv.Op{}, err
	}
	return kv.Op{Key: replicaGateKey(volume), Value: b}, nil
}

func (s *Service) identityActive(ctx context.Context) bool {
	m, _, err := s.ensureIdentityMode(ctx)
	return err == nil && m.Mode == domain.ModeActive
}

func decodeStoredHeader(id string, b []byte) (domain.IdentityHeader, bool, error) {
	var probe struct {
		IdentitySchema uint32 `json:"identity_schema"`
	}
	_ = json.Unmarshal(b, &probe)
	if probe.IdentitySchema == domain.IdentitySchema {
		h, err := domain.DecodeIdentityHeader(b)
		if err != nil {
			return domain.IdentityHeader{}, true, status.Error(codes.DataLoss, err.Error())
		}
		if h.ID == "" {
			h.ID = id
		}
		return h, true, nil
	}
	h, err := decodeHeaderBounded(b)
	if err != nil {
		if len(b) <= domain.MaxCreateRecordBytes {
			var parsed domain.Header
			parseErr := json.Unmarshal(b, &parsed)
			var syntaxErr *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			if errors.As(parseErr, &syntaxErr) || errors.As(parseErr, &typeErr) {
				return domain.IdentityHeader{}, false, parseErr
			}
		}
		return domain.IdentityHeader{}, false, err
	}
	return domain.IdentityHeader{Header: h}, false, nil
}

func (s *Service) readIdentityHeader(ctx context.Context, id string) (domain.IdentityHeader, int64, error) {
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(id), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return domain.IdentityHeader{}, 0, err
	}
	if !ok {
		return domain.IdentityHeader{}, 0, fmt.Errorf("%w: volume %q", domain.ErrNotFound, id)
	}
	h, identity, err := decodeStoredHeader(id, e.Value)
	if err != nil {
		return domain.IdentityHeader{}, 0, err
	}
	if h.Creating || h.Deleting {
		return h, 0, fmt.Errorf("%w: volume %q", domain.ErrNotFound, id)
	}
	if s.identityActive(ctx) && !identity {
		return h, e.Rev, status.Error(codes.FailedPrecondition, "legacy volume requires identity inventory")
	}
	if h.IdentityState == domain.IdentityStateQuarantined {
		return h, e.Rev, status.Error(codes.FailedPrecondition, "volume is quarantined")
	}
	return h, e.Rev, nil
}

func decodeStoredChunk(b []byte, replicas uint32, identity bool) (domain.IdentityChunk, error) {
	if identity {
		c, err := domain.DecodeIdentityChunk(b, replicas)
		if err != nil {
			return domain.IdentityChunk{}, status.Error(codes.DataLoss, err.Error())
		}
		return c, nil
	}
	var c domain.Chunk
	if err := json.Unmarshal(b, &c); err != nil {
		return domain.IdentityChunk{}, status.Errorf(codes.DataLoss, "chunk record: %v", err)
	}
	return domain.IdentityChunk{}, nil
}

func (s *Service) readIdentityVolume(ctx context.Context, id string) (domain.IdentityHeader, []domain.IdentityChunk, int64, error) {
	return s.readIdentityVolumeView(ctx, id, 0)
}

func (s *Service) readIdentityVolumeView(ctx context.Context, id string, expectedRevision int64) (domain.IdentityHeader, []domain.IdentityChunk, int64, error) {
	read := func() (domain.IdentityHeader, int64, error) {
		if err := ctx.Err(); err != nil {
			return domain.IdentityHeader{}, 0, err
		}
		h, rev, err := s.readIdentityHeader(ctx, id)
		if expectedRevision > 0 && (errors.Is(err, domain.ErrNotFound) || err == nil && rev != expectedRevision) {
			return domain.IdentityHeader{}, 0, status.Errorf(codes.Aborted, "volume %q: committed attach revision %d superseded", id, expectedRevision)
		}
		return h, rev, err
	}
	for attempt := range retries {
		if expectedRevision > 0 && attempt > 0 {
			break
		}
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return domain.IdentityHeader{}, nil, 0, err
			}
		}
		if err := ctx.Err(); err != nil {
			return domain.IdentityHeader{}, nil, 0, err
		}
		h, rev, err := read()
		if err != nil {
			return h, nil, 0, err
		}
		if h.PagedLegacy {
			return h, nil, rev, status.Error(codes.FailedPrecondition, "paged volume requires ReadIdentityVolumePage and AttachIdentityVolume")
		}
		entries, err := s.kv.List(ctx, chunkPrefix(id))
		if err != nil {
			return h, nil, 0, err
		}
		_, finalRev, err := read()
		if err != nil {
			return h, nil, 0, err
		}
		if err := ctx.Err(); err != nil {
			return h, nil, 0, err
		}
		if finalRev != rev {
			if expectedRevision > 0 {
				return h, nil, 0, status.Errorf(codes.Aborted, "volume %q: committed attach revision %d superseded", id, expectedRevision)
			}
			continue
		}
		// Classify chunks only after the unchanged header proves they coexisted with this snapshot.
		if _, err := domain.AdmitIdentity(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR); err != nil {
			return h, nil, 0, status.Errorf(codes.FailedPrecondition, "volume %q: unsupported volume geometry: %v; operator action is required", id, err)
		}
		count, err := h.ChunkCount()
		if err != nil {
			return h, nil, 0, status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", id, err)
		}
		if len(entries) != count {
			return h, nil, 0, status.Errorf(codes.Internal, "volume %q: %d chunk records, want %d", id, len(entries), count)
		}
		chunks := make([]domain.IdentityChunk, count)
		identity := h.IdentitySchema == domain.IdentitySchema
		for i, e := range entries {
			if e.Key != chunkKey(id, uint32(i)) {
				return h, nil, 0, status.Errorf(codes.Internal, "volume %q: chunk key %q, want %q", id, e.Key, chunkKey(id, uint32(i)))
			}
			if identity {
				c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
				if err != nil {
					return h, nil, 0, status.Error(codes.DataLoss, err.Error())
				}
				chunks[i] = c
				continue
			}
			var c domain.Chunk
			if err := json.Unmarshal(e.Value, &c); err != nil {
				return h, nil, 0, status.Errorf(codes.Internal, "volume %q: chunk %d: %v", id, i, err)
			}
		}
		return h, chunks, rev, nil
	}
	return domain.IdentityHeader{}, nil, 0, status.Error(codes.Aborted, "too much contention")
}

func refPB(r domain.ReplicaRef) *metav1.ReplicaRef {
	return &metav1.ReplicaRef{Node: r.Node, DeviceUuid: r.DeviceUUID}
}

func refsPB(in []domain.ReplicaRef) []*metav1.ReplicaRef {
	out := make([]*metav1.ReplicaRef, len(in))
	for i, r := range in {
		out[i] = refPB(r)
	}
	return out
}

func refFromPB(r *metav1.ReplicaRef) (domain.ReplicaRef, error) {
	if r == nil {
		return domain.ReplicaRef{}, fmt.Errorf("%w: replica ref", domain.ErrInvalid)
	}
	out := domain.ReplicaRef{Node: r.GetNode(), DeviceUUID: r.GetDeviceUuid()}
	return out, out.Validate()
}

func refsFromPB(in []*metav1.ReplicaRef) ([]domain.ReplicaRef, error) {
	out := make([]domain.ReplicaRef, len(in))
	for i, r := range in {
		ref, err := refFromPB(r)
		if err != nil {
			return nil, err
		}
		out[i] = ref
	}
	return out, nil
}

func identityChunkPB(c domain.IdentityChunk) *metav1.ChunkMeta {
	out := &metav1.ChunkMeta{
		IsrVer:             c.ISRVer,
		ReplicaRefs:        refsPB(c.ReplicaRefs),
		IsrRefs:            refsPB(c.ISRRefs),
		ReleasedRefs:       refsPB(c.ReleasedRefs),
		IdentitySchema:     c.IdentitySchema,
		InitialPendingRefs: refsPB(c.InitialPendingRefs),
	}
	if c.MovingFromRef != nil {
		out.MovingFromRef = refPB(*c.MovingFromRef)
	}
	if c.MovingToRef != nil {
		out.MovingToRef = refPB(*c.MovingToRef)
	}
	if c.MoveOperation != "" {
		b, _ := hex.DecodeString(c.MoveOperation)
		out.MoveOperation = b
	}
	switch c.MoveKind {
	case domain.MoveKindMove:
		out.MoveKind = metav1.MoveKind_MOVE_KIND_MOVE
	case domain.MoveKindReplacement:
		out.MoveKind = metav1.MoveKind_MOVE_KIND_REPLACEMENT
	}
	if c.InitialOperation != "" {
		b, _ := hex.DecodeString(c.InitialOperation)
		out.InitialOperation = b
	}
	return out
}

func identityVolumePB(h domain.IdentityHeader, chunks []domain.IdentityChunk) *metav1.Volume {
	v := &domain.Volume{Header: h.Header}
	out := volumePB(v)
	out.Chunks = nil
	out.IdentitySchema = h.IdentitySchema
	out.FencedRefs = refsPB(h.FencedRefs)
	out.PagedLegacy = h.PagedLegacy
	out.FirstEpoch = h.FirstEpoch
	if h.LegacyIncarnation != "" {
		b, _ := domain.StoreUUIDBytes(h.LegacyIncarnation)
		out.LegacyIncarnation = b[:]
	}
	for _, c := range chunks {
		out.Chunks = append(out.Chunks, identityChunkPB(c))
	}
	return out
}

func (s *Service) volumeResponse(ctx context.Context, v *domain.Volume) *metav1.Volume {
	if v == nil {
		return nil
	}
	if s.identityActive(ctx) {
		h, chunks, _, err := s.readIdentityVolume(ctx, v.ID)
		if err == nil {
			return identityVolumePB(h, chunks)
		}
	}
	return volumePB(v)
}

func operationHex(b []byte) (string, error) {
	if len(b) != 16 {
		return "", fmt.Errorf("%w: operation", domain.ErrInvalid)
	}
	s := hex.EncodeToString(b)
	if !domain.ValidOperationID(s) {
		return "", fmt.Errorf("%w: operation", domain.ErrInvalid)
	}
	return s, nil
}

func uuidBytes(s string) []byte {
	if s == "" {
		return nil
	}
	b, err := domain.StoreUUIDBytes(s)
	if err != nil {
		return nil
	}
	return b[:]
}

func legacyFromPB(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	if len(b) != 16 {
		return "", fmt.Errorf("%w: legacy incarnation", domain.ErrInvalid)
	}
	s := fmt.Sprintf("%x", b)
	uuid := s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
	if !domain.ValidStoreUUID(uuid) {
		return "", fmt.Errorf("%w: legacy incarnation", domain.ErrInvalid)
	}
	return uuid, nil
}

func (s *Service) tokenPublic() ed25519.PublicKey {
	if len(s.opts.TokenKey) == 0 {
		return nil
	}
	return s.opts.TokenKey.Public().(ed25519.PublicKey)
}

func (s *Service) verifyReplicaToken(token []byte, volume string, firstEpoch, epoch uint64, target string, lid []byte) error {
	pub := s.tokenPublic()
	if pub == nil {
		return status.Error(codes.FailedPrecondition, "token key is unavailable")
	}
	claims, err := captoken.Verify(pub, token)
	if err != nil {
		return status.Error(codes.FailedPrecondition, "invalid capability token")
	}
	if claims.Volume != volume || claims.Epoch != epoch || claims.Node != target || claims.FirstEpoch != firstEpoch {
		return status.Error(codes.FailedPrecondition, "token does not match current authority")
	}
	if firstEpoch == 0 {
		if len(lid) != 16 || !slices.Equal(claims.LegacyIncarnation, lid) {
			return status.Error(codes.FailedPrecondition, "legacy token incarnation")
		}
	} else if len(claims.LegacyIncarnation) != 0 {
		return status.Error(codes.FailedPrecondition, "legacy token on positive incarnation")
	}
	return nil
}

func grantDigest(caller, node, uuid, volume string, generation, firstEpoch, epoch, session uint64, profile uint32, lid, token []byte, chunks []uint32) [32]byte {
	h := sha256.New()
	h.Write([]byte("FLRSG1"))
	writeLP := func(s string) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	writeLP(caller)
	writeLP(node)
	writeLP(uuid)
	writeLP(volume)
	var u64 [8]byte
	for _, v := range []uint64{generation, firstEpoch, epoch, session} {
		binary.BigEndian.PutUint64(u64[:], v)
		h.Write(u64[:])
	}
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], profile)
	h.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(lid)))
	h.Write(u32[:])
	h.Write(lid)
	sum := sha256.Sum256(token)
	h.Write(sum[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(chunks)))
	h.Write(u32[:])
	for _, c := range chunks {
		binary.BigEndian.PutUint32(u32[:], c)
		h.Write(u32[:])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func initialEvidence(uuid [16]byte, firstEpoch, epoch, generation uint64, operation [16]byte, chunk uint32, fence uint64) [32]byte {
	h := sha256.New()
	h.Write([]byte("FLINITIAL1"))
	h.Write(uuid[:])
	var u64 [8]byte
	var u32 [4]byte
	binary.BigEndian.PutUint64(u64[:], firstEpoch)
	h.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], epoch)
	h.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], generation)
	h.Write(u64[:])
	h.Write(operation[:])
	binary.BigEndian.PutUint32(u32[:], chunk)
	h.Write(u32[:])
	binary.BigEndian.PutUint64(u64[:], fence)
	h.Write(u64[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func refuseUnsupportedProfiles(encryption, snapshot, dr string) error {
	for _, p := range []string{encryption, snapshot, dr} {
		if p == "" {
			continue
		}
		if !domain.ProfileKnown(p) {
			return fmt.Errorf("%w: unknown profile %q", domain.ErrInvalid, p)
		}
		if !domain.ProfileImplemented(p) {
			return status.Errorf(codes.FailedPrecondition, "unsupported profile %q", p)
		}
	}
	return nil
}

func identityPageBound() int { return 393216 }

func checkIdentityReply(msg proto.Message, max int) error {
	if proto.Size(msg) > max {
		return status.Error(codes.ResourceExhausted, "identity reply exceeds bound")
	}
	return nil
}
