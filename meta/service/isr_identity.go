package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

func (s *Service) changeIdentityIsr(ctx context.Context, r *metav1.ChangeIsrRequest) (*metav1.ChangeIsrResponse, error) {
	if len(r.GetChanges()) > domain.MaxChangesPerRequest {
		return nil, errStatus(fmt.Errorf("%w: more than %d changes", domain.ErrInvalid, domain.MaxChangesPerRequest))
	}
	changes := make([]domain.IdentityIsrChange, len(r.GetChanges()))
	for i, c := range r.GetChanges() {
		if len(c.GetNewIsr()) > 0 || len(c.GetNewReplicas()) > 0 {
			return nil, errStatus(fmt.Errorf("%w: legacy node fields are refused", domain.ErrInvalid))
		}
		isr, err := refsFromPB(c.GetNewIsrRefs())
		if err != nil {
			return nil, errStatus(err)
		}
		ch := domain.IdentityIsrChange{Chunk: c.GetChunk(), ExpectedVer: c.GetExpectedVer(), NewISR: isr, ChangeReplicas: c.GetChangeReplicas()}
		if c.GetChangeReplicas() {
			reps, err := refsFromPB(c.GetNewReplicaRefs())
			if err != nil {
				return nil, errStatus(err)
			}
			ch.NewReplicas = reps
		}
		if len(c.GetExpectedMoveOperation()) != 0 {
			op, err := operationHex(c.GetExpectedMoveOperation())
			if err != nil {
				return nil, errStatus(err)
			}
			ch.ExpectedMoveOperation = op
		}
		changes[i] = ch
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, errStatus(err)
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return nil, err
		}
		keys := make([]string, len(changes)+1)
		keys[0] = volumeKey(r.GetVolume())
		for i, c := range changes {
			keys[i+1] = chunkKey(r.GetVolume(), c.Chunk)
		}
		snapshot, err := s.kv.ReadSet(ctx, keys)
		if err != nil {
			return nil, errStatus(err)
		}
		if !snapshot[0].Found {
			return nil, errStatus(fmt.Errorf("%w: volume %q", domain.ErrNotFound, r.GetVolume()))
		}
		ih, identity, err := decodeStoredHeader(r.GetVolume(), snapshot[0].Entry.Value)
		if err != nil {
			return nil, errStatus(err)
		}
		if !identity {
			return nil, status.Error(codes.FailedPrecondition, "legacy volume requires identity inventory")
		}
		if ih.Creating || ih.Deleting {
			return nil, errStatus(fmt.Errorf("%w: volume %q", domain.ErrNotFound, r.GetVolume()))
		}
		h, rev := ih, snapshot[0].Entry.Rev
		count, err := h.ChunkCount()
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", h.ID, err)
		}
		g, grev, ok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		gateRev, err := s.readPlacementGate(ctx)
		if err != nil {
			return nil, errStatus(err)
		}
		named := make([]domain.IdentityChunk, len(changes))
		chunkRevs := make([]int64, len(changes))
		for i, c := range changes {
			if uint64(c.Chunk) >= uint64(count) {
				return nil, errStatus(fmt.Errorf("%w: chunk %d out of range", domain.ErrInvalid, c.Chunk))
			}
			if !snapshot[i+1].Found {
				return nil, status.Errorf(codes.Internal, "volume %q: chunk %d missing", h.ID, c.Chunk)
			}
			named[i], err = domain.DecodeIdentityChunk(snapshot[i+1].Entry.Value, h.Replicas)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "volume %q: chunk %d: %v", h.ID, c.Chunk, err)
			}
			chunkRevs[i] = snapshot[i+1].Entry.Rev
		}
		reply := func(applied bool) *metav1.ChangeIsrResponse {
			out := &metav1.ChangeIsrResponse{Applied: applied, Epoch: h.Epoch}
			for _, c := range named {
				out.Chunks = append(out.Chunks, identityChunkPB(c))
			}
			return out
		}
		caller, authenticated := callerOf(ctx)
		if authenticated && caller.Node != h.Target {
			return reply(false), nil
		}
		if !domain.CheckIdentityIsrChange(&h, named, r.GetEpoch(), changes) {
			return reply(false), nil
		}
		domain.ApplyIdentityIsrChange(named, changes)
		if slices.ContainsFunc(changes, func(c domain.IdentityIsrChange) bool { return c.ChangeReplicas }) {
			// A drop releases no store of a forgotten node. Read after the placement gate, whose
			// compare covers the mark.
			forgotten, _, err := s.readForgotten(ctx)
			if err != nil {
				return nil, err
			}
			for i := range named {
				for _, node := range forgotten {
					domain.Forget(&named[i], node)
				}
			}
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return nil, errStatus(err)
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: rev},
			{Key: placementGateKey, Rev: gateRev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
		}
		ops := []kv.Op{gop}
		for i, c := range changes {
			b, err := domain.EncodeIdentityChunk(named[i])
			if err != nil {
				return nil, errStatus(err)
			}
			cmps = append(cmps, kv.Cmp{Key: chunkKey(h.ID, c.Chunk), Rev: chunkRevs[i]})
			ops = append(ops, kv.Op{Key: chunkKey(h.ID, c.Chunk), Value: b})
		}
		if err := kv.CheckTxnBudget(cmps, ops, kv.IdentityTxnMaxBytes); err != nil {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		ok, err = s.kv.Txn(ctx, cmps, ops)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			return reply(true), nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) moveIdentityReplica(ctx context.Context, r *metav1.MoveReplicaRequest, guard *txnGuard) (*metav1.MoveReplicaResponse, error) {
	from, err := refFromPB(r.GetFromRef())
	if err != nil {
		if r.GetFrom() != "" || r.GetTo() != "" {
			return nil, errStatus(fmt.Errorf("%w: legacy node fields are refused", domain.ErrInvalid))
		}
		return nil, errStatus(err)
	}
	to, err := refFromPB(r.GetToRef())
	if err != nil {
		return nil, errStatus(err)
	}
	if r.GetFrom() != "" || r.GetTo() != "" {
		return nil, errStatus(fmt.Errorf("%w: legacy node fields are refused", domain.ErrInvalid))
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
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
		gateRev, err := s.readPlacementGate(ctx)
		if err != nil {
			return nil, errStatus(err)
		}
		sourceCmps, err := guard.moveSource(ctx, from.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		life, _, lifeOK, err := s.readLifetime(ctx, to.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		if !lifeOK || life.LastUUID == nil || *life.LastUUID != to.DeviceUUID || life.Generation != r.GetExpectedStoreGeneration() {
			return nil, status.Error(codes.FailedPrecondition, domain.DestinationRefusal+"lifetime")
		}
		// Read after the placement gate, whose compare covers the mark.
		forgotten, _, err := s.readForgotten(ctx)
		if err != nil {
			return nil, err
		}
		if slices.Contains(forgotten, to.Node) {
			return nil, status.Errorf(codes.FailedPrecondition, domain.DestinationRefusal+"%q is forgotten", to.Node)
		}
		// The gate covers the state too.
		st, err := s.readNodeState(ctx, to.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		if st.err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, domain.DestinationRefusal+"%q has a state record that cannot be read", to.Node)
		}
		if st.State == domain.NodeFailed {
			return nil, status.Errorf(codes.FailedPrecondition, domain.DestinationRefusal+"%q has failed", to.Node)
		}
		draining, err := s.nodeIsDraining(ctx, to.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		if draining {
			return nil, status.Errorf(codes.FailedPrecondition, domain.DestinationRefusal+"%q is draining", to.Node)
		}
		h, hrev, err := s.readIdentityHeader(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		if r.GetFirstEpoch() != h.FirstEpoch || lid != h.LegacyIncarnation {
			return nil, status.Error(codes.Aborted, "incarnation changed")
		}
		count, err := h.ChunkCount()
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", h.ID, err)
		}
		if uint64(r.GetChunk()) >= uint64(count) {
			return nil, errStatus(fmt.Errorf("%w: chunk %d out of range", domain.ErrInvalid, r.GetChunk()))
		}
		e, ok, err := s.kv.GetBounded(ctx, chunkKey(h.ID, r.GetChunk()), domain.MaxIdentityChunkBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			return nil, errStatus(s.chunkMissing(ctx, h.ID, r.GetChunk()))
		}
		c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		reason := domain.IdentityMoveRefusal(&c, r.GetChunk(), from, to)
		if c.ISRVer != r.GetExpectedVer() {
			reason = "chunk version"
		}
		if reason != "" {
			return &metav1.MoveReplicaResponse{Applied: false, Chunk: identityChunkPB(c), Reason: reason}, nil
		}
		nodeCmps, err := s.checkMoveDomain(ctx, &h, &c, r.GetChunk(), from, to)
		if err != nil {
			return nil, errStatus(err)
		}
		if err := domain.ApplyIdentityMove(&c, from, to, op); err != nil {
			return &metav1.MoveReplicaResponse{Applied: false, Chunk: identityChunkPB(c), Reason: err.Error()}, nil
		}
		g, grev, gok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			return nil, errStatus(err)
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return nil, errStatus(err)
		}
		ledgerCmp, ledgerOp, err := s.chargeCopy(ctx, to.Node, life, h.ChunkBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		_, ok, err = guard.txnRev(ctx, s.kv,
			append([]kv.Cmp{
				ledgerCmp,
				{Key: placementGateKey, Rev: gateRev},
				{Key: e.Key, Rev: e.Rev},
				{Key: volumeKey(h.ID), Rev: hrev},
				{Key: replicaGateKey(h.ID), Rev: grev},
				{Key: identityModeKey(), Rev: modeRev},
			}, append(nodeCmps, sourceCmps...)...),
			[]kv.Op{{Key: e.Key, Value: b}, gop, ledgerOp},
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			return &metav1.MoveReplicaResponse{Applied: true, Chunk: identityChunkPB(c)}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

// checkMoveDomain refuses a move that the volume's failure domain does not allow (docs/issues/18,
// S5), on the current labels of the destination and of the replicas that stay. It returns the
// compares that keep the node records as read until the move is recorded: at most 5, none for a
// bestEffort volume or at node, where CheckIdentityMove suffices.
func (s *Service) checkMoveDomain(ctx context.Context, h *domain.IdentityHeader, c *domain.IdentityChunk, chunk uint32, from, to domain.ReplicaRef) ([]kv.Cmp, error) {
	level, policy, err := h.Placement()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "volume %q: recorded failure domain %q, policy %q", h.ID, h.FailureDomain, h.FailureDomainPolicy)
	}
	if policy == domain.PolicyBestEffort || level == domain.DomainNode || s.skipCollisionCheck {
		return nil, nil
	}
	ids := []string{to.Node}
	for _, r := range c.ReplicaRefs {
		if r != from {
			ids = append(ids, r.Node)
		}
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = nodeKey(id)
	}
	rows, err := s.kv.ReadSet(ctx, keys)
	if err != nil {
		return nil, err
	}
	if !rows[0].Found {
		return nil, fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, to.Node)
	}
	cmps := make([]kv.Cmp, len(ids))
	loads := make([]domain.NodeLoad, len(ids))
	for i, row := range rows {
		// Rev is 0 for a missing record: it must then still be absent. One that is missing or does
		// not parse gives no labels.
		cmps[i] = kv.Cmp{Key: keys[i], Rev: row.Entry.Rev}
		var rec nodeRecord
		if row.Found && json.Unmarshal(row.Entry.Value, &rec) != nil {
			rec = nodeRecord{}
		}
		loads[i] = domain.LoadFromLabels(ids[i], 0, rec.Labels)
	}
	staying := loads[1:]
	if s.skipStayingCheck {
		staying = slices.DeleteFunc(staying, func(n domain.NodeLoad) bool {
			return level == domain.DomainZone && n.Zone == "" || level == domain.DomainRack && n.Rack == ""
		})
	}
	if reason := domain.Strict(level, loads[0], staying); reason != "" {
		return nil, fmt.Errorf("%w: volume %q chunk %d: %s", domain.ErrCollision, h.ID, chunk, reason)
	}
	return cmps, nil
}

func (s *Service) ReplaceReplicaStore(ctx context.Context, r *metav1.ReplaceReplicaStoreRequest) (*metav1.ReplaceReplicaStoreResponse, error) {
	oldRef, err := refFromPB(r.GetOldRef())
	if err != nil {
		return nil, errStatus(err)
	}
	newRef, err := refFromPB(r.GetNewRef())
	if err != nil {
		return nil, errStatus(err)
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
	}
	if !domain.ValidID(r.GetVolume()) {
		return nil, errStatus(fmt.Errorf("%w: volume id", domain.ErrInvalid))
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
		gateRev, err := s.readPlacementGate(ctx)
		if err != nil {
			return nil, errStatus(err)
		}
		h, hrev, err := s.readIdentityHeader(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		if r.GetFirstEpoch() != h.FirstEpoch || r.GetEpoch() != h.Epoch || lid != h.LegacyIncarnation {
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Reason: "epoch or incarnation changed"}, nil
		}
		caller, authenticated := callerOf(ctx)
		if authenticated && caller.Node != h.Target {
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Reason: "not current target"}, nil
		}
		if h.SnapshotProfile != "" || h.RootProfile != "" || h.CapacityProfile != "" {
			return nil, status.Error(codes.FailedPrecondition, "unsupported replacement profile")
		}
		e, ok, err := s.kv.GetBounded(ctx, chunkKey(h.ID, r.GetChunk()), domain.MaxIdentityChunkBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			return nil, errStatus(s.chunkMissing(ctx, h.ID, r.GetChunk()))
		}
		c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		pending := c.MovingFromRef != nil || c.MovingToRef != nil || c.MoveOperation != "" || c.MoveKind != ""
		if pending && c.MoveOperation == op && c.MoveKind == domain.MoveKindReplacement &&
			c.MovingFromRef != nil && c.MovingToRef != nil && *c.MovingFromRef == oldRef && *c.MovingToRef == newRef {
			return &metav1.ReplaceReplicaStoreResponse{Applied: true, Chunk: identityChunkPB(c)}, nil
		}
		if pending {
			if c.MoveOperation == op {
				return nil, errStatus(fmt.Errorf("%w: replacement operation reused with different arguments", domain.ErrInvalid))
			}
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Chunk: identityChunkPB(c), Reason: "pending operation"}, nil
		}
		if c.ISRVer != r.GetExpectedVer() {
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Chunk: identityChunkPB(c), Reason: "chunk version"}, nil
		}
		// Read after the placement gate, whose compare covers the mark.
		forgotten, _, err := s.readForgotten(ctx)
		if err != nil {
			return nil, err
		}
		if slices.Contains(forgotten, newRef.Node) {
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Chunk: identityChunkPB(c), Reason: fmt.Sprintf("node %q is forgotten", newRef.Node)}, nil
		}
		life, _, lifeOK, err := s.readLifetime(ctx, newRef.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		observed := domain.ReplicaRef{}
		var gen uint64
		if lifeOK && life.LastUUID != nil {
			observed = domain.ReplicaRef{Node: newRef.Node, DeviceUUID: *life.LastUUID}
			gen = life.Generation
		}
		if err := domain.CheckReplace(&h, &c, oldRef, newRef, observed, gen, r.GetExpectedStoreGeneration()); err != nil {
			return &metav1.ReplaceReplicaStoreResponse{Applied: false, Chunk: identityChunkPB(c), Reason: err.Error()}, nil
		}
		if err := domain.ApplyReplace(&c, oldRef, newRef, op); err != nil {
			return nil, errStatus(err)
		}
		g, grev, gok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		ne, nok, err := s.kv.Get(ctx, nodeKey(newRef.Node))
		if err != nil {
			return nil, errStatus(err)
		}
		if !nok {
			return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, newRef.Node))
		}
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			return nil, errStatus(err)
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return nil, errStatus(err)
		}
		ledgerCmp, ledgerOp, err := s.chargeCopy(ctx, newRef.Node, life, h.ChunkBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		ok, err = s.kv.Txn(ctx,
			[]kv.Cmp{
				ledgerCmp,
				{Key: volumeKey(h.ID), Rev: hrev},
				{Key: e.Key, Rev: e.Rev},
				{Key: nodeKey(newRef.Node), Rev: ne.Rev},
				{Key: placementGateKey, Rev: gateRev},
				{Key: replicaGateKey(h.ID), Rev: grev},
				{Key: identityModeKey(), Rev: modeRev},
			},
			[]kv.Op{{Key: e.Key, Value: b}, gop, ledgerOp},
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			return &metav1.ReplaceReplicaStoreResponse{Applied: true, Chunk: identityChunkPB(c)}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

var _ = hex.EncodeToString
