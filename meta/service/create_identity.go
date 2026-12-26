package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

func identityVolumeFrom(h domain.IdentityHeader, chunks []domain.IdentityChunk) *domain.Volume {
	v := &domain.Volume{Header: h.Header}
	for _, c := range chunks {
		nodes := make([]string, len(c.ReplicaRefs))
		isr := make([]string, len(c.ISRRefs))
		for i, r := range c.ReplicaRefs {
			nodes[i] = r.Node
		}
		for i, r := range c.ISRRefs {
			isr[i] = r.Node
		}
		v.Chunks = append(v.Chunks, domain.Chunk{Replicas: nodes, ISR: isr, ISRVer: c.ISRVer})
	}
	return v
}

func (s *Service) helpIdentityCreate(ctx context.Context, op string, claim int64, h domain.IdentityHeader) (*domain.Volume, error) {
	if h.CreateSpec == nil {
		return nil, status.Errorf(codes.DataLoss, "creating volume %q missing CreateSpec", h.ID)
	}
	e, ok, err := s.kv.GetBounded(ctx, createRootKey(op), domain.MaxCreateRecordBytes)
	if err != nil {
		return nil, err
	}
	if !ok {
		if h.Creating && !h.Deleting {
			return nil, status.Errorf(codes.DataLoss, "creating volume %q missing create root %s", h.ID, truncID(op))
		}
		return nil, status.Errorf(codes.Aborted, "create operation %s gone", truncID(op))
	}
	root, err := decodeRoot(e.Value)
	if err != nil {
		return nil, err
	}
	if root.Volume != h.ID || !root.Spec.Equal(*h.CreateSpec) {
		return nil, status.Errorf(codes.Aborted, "create operation %s identity mismatch", truncID(op))
	}
	if err := s.progressIdentityCreate(ctx, op, root, e.Rev, claim, h.Replicas); err != nil {
		return nil, err
	}
	ih, chunks, _, err := s.readIdentityVolume(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	return identityVolumeFrom(ih, chunks), nil
}

func (s *Service) createIdentityVolume(ctx context.Context, spec domain.Spec) (*domain.Volume, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	if _, err := domain.AdmitIdentity(spec.SizeBytes, spec.ChunkBytes, spec.Replicas, spec.MinISR); err != nil {
		return nil, err
	}
	cs := domain.CreateSpecFrom(spec)
	if v, err := s.resumeOrRefuse(ctx, spec.ID, cs); err != nil || v != nil {
		return v, err
	}
	if spec.QoS.Limited() && !s.opts.QoS {
		return nil, status.Error(codes.FailedPrecondition, "qos: limits are off on this metadata service")
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, err
			}
			if v, err := s.resumeOrRefuse(ctx, spec.ID, cs); err != nil || v != nil {
				return v, err
			}
		}
		v, err := s.createIdentityAttempt(ctx, spec, cs)
		if err == errGateConflict {
			continue
		}
		return v, err
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) planIdentityPlacement(ctx context.Context, spec domain.Spec) ([][]domain.ReplicaRef, int64, error) {
	gateRev, err := s.readPlacementGate(ctx)
	if err != nil {
		return nil, 0, err
	}
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, 0, err
	}
	load, err := s.replicaLoad(ctx)
	if err != nil {
		return nil, 0, err
	}
	h := domain.Header{ID: spec.ID, SizeBytes: spec.SizeBytes, ChunkBytes: spec.ChunkBytes, Replicas: spec.Replicas, MinISR: spec.MinISR}
	count, err := h.ChunkCount()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", domain.ErrInvalid, err)
	}
	placed, err := placeChunks(nodes, load, count, spec)
	if err != nil {
		return nil, 0, err
	}
	used := map[string]struct{}{}
	for _, refs := range placed {
		for _, r := range refs {
			used[r.Node] = struct{}{}
		}
	}
	if len(used) > domain.MaxPlacementNodes {
		return nil, 0, status.Errorf(codes.FailedPrecondition, "placement uses %d nodes, at most %d", len(used), domain.MaxPlacementNodes)
	}
	return placed, gateRev, nil
}

// placeChunks places count new chunks of a volume with spec's parameters, for a creation or a growth
// step, on the nodes that may take a copy and have room for it. An error names the nodes left out.
func placeChunks(nodes []*metav1.Node, load map[string]int, count int, spec domain.Spec) ([][]domain.ReplicaRef, error) {
	var candidates []domain.ObservedStore
	var taking, failed, unreadable, unreported, unledgered []*metav1.Node
	for _, n := range nodes {
		if n.GetAlive() && !isWitness(n.GetLabels()) && !n.GetDraining() {
			switch {
			case n.GetState() == metav1.NodeState_NODE_STATE_FAILED:
				failed = append(failed, n)
				continue
			case n.GetState() == metav1.NodeState_NODE_STATE_UNSPECIFIED:
				unreadable = append(unreadable, n)
				continue
			case n.GetCapacity().GetReport() == nil:
				unreported = append(unreported, n)
				continue
			case !n.GetCapacity().GetLedger():
				unledgered = append(unledgered, n)
				continue
			}
			taking = append(taking, n)
			candidates = append(candidates, domain.ObservedStore{
				NodeLoad:   domain.LoadFromLabels(n.GetId(), load[n.GetId()], n.GetLabels()),
				UUID:       n.GetStoreUuid(),
				Generation: n.GetStoreGeneration(),
			})
		}
	}
	room, full, left := creationRoom(taking, unreported, unledgered, spec.ChunkBytes)
	if len(failed) > 0 {
		left += "; failed: " + nodeIDs(failed)
	}
	if len(unreadable) > 0 {
		left += "; state record cannot be read: " + nodeIDs(unreadable)
	}
	placed, err := domain.PlaceRefs(candidates, room, count, int(spec.Replicas), spec.PreferNode, spec.Domain, spec.Policy)
	switch {
	case errors.Is(err, domain.ErrCapacity):
		return nil, fmt.Errorf("%w%s%s", err, full, left)
	case errors.Is(err, domain.ErrPlacement):
		return nil, fmt.Errorf("%w%s", err, left)
	}
	return placed, err
}

func (s *Service) createIdentityAttempt(ctx context.Context, spec domain.Spec, cs domain.CreateSpec) (*domain.Volume, error) {
	placed, gateRev, err := s.planIdentityPlacement(ctx, spec)
	if err != nil {
		return nil, err
	}
	op, err := newOperationID()
	if err != nil {
		return nil, err
	}
	chunks := make([]domain.IdentityChunk, len(placed))
	for i, refs := range placed {
		c, err := domain.NewIdentityChunk(refs, op)
		if err != nil {
			return nil, err
		}
		chunks[i] = c
	}
	u, _ := domain.InitialUse(spec.UseProfile, domain.UseNewEmptyVolume)
	ih := domain.IdentityHeader{
		Header: domain.Header{
			ID: spec.ID, SizeBytes: spec.SizeBytes, ChunkBytes: spec.ChunkBytes,
			Replicas: spec.Replicas, MinISR: spec.MinISR, Use: &u, Creating: true,
			AdmissionGeneration: gateRev,
			FailureDomain:       spec.Domain.String(), FailureDomainPolicy: spec.Policy.String(),
		},
		IdentitySchema: domain.IdentitySchema,
	}
	root := createRoot{Schema: createRootSchema, Volume: spec.ID, Spec: cs, State: rootPreparing, ChunkCount: len(chunks)}
	rootRev, err := s.createInitialRoot(ctx, op, root)
	if err != nil {
		return nil, err
	}
	if rootRev == 0 {
		return nil, status.Errorf(codes.Aborted, "create operation %s was not admitted; retry", truncID(op))
	}
	root, rootRev, err = s.stageIdentityPlans(ctx, op, root, rootRev, chunks)
	if err != nil {
		return nil, err
	}
	root.State = rootSealed
	rb, err := encodeRecord(root)
	if err != nil {
		return nil, err
	}
	ok, err := s.kv.Txn(ctx, []kv.Cmp{{Key: createRootKey(op), Rev: rootRev}}, []kv.Op{{Key: createRootKey(op), Value: rb}})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.Aborted, "create operation %s seal conflict", truncID(op))
	}
	root, rootRev, err = s.rereadRoot(ctx, op)
	if err != nil {
		return nil, err
	}
	charged, err := domain.BuildCapacityClaim(chunks, spec.ChunkBytes)
	if err != nil {
		return nil, err
	}
	claim, err := s.admitIdentityCreate(ctx, op, root, rootRev, gateRev, ih, charged)
	if err != nil {
		return nil, err
	}
	root, rootRev, err = s.rereadRoot(ctx, op)
	if err != nil {
		return nil, err
	}
	if err := s.progressIdentityCreate(ctx, op, root, rootRev, claim, spec.Replicas); err != nil {
		return nil, err
	}
	h, out, _, err := s.readIdentityVolume(ctx, spec.ID)
	if err != nil {
		return nil, err
	}
	return identityVolumeFrom(h, out), nil
}

func (s *Service) stageIdentityPlans(ctx context.Context, op string, root createRoot, rootRev int64, chunks []domain.IdentityChunk) (createRoot, int64, error) {
	for root.Staged < uint32(len(chunks)) {
		start := root.Staged
		end := min(start+createBatchSize, uint32(len(chunks)))
		ops := make([]kv.Op, 0, int(end-start)+1)
		for i := start; i < end; i++ {
			b, err := domain.EncodeIdentityChunk(chunks[i])
			if err != nil {
				return root, 0, err
			}
			ops = append(ops, kv.Op{Key: createPlanKey(op, i), Value: b})
		}
		next := root
		next.Staged = end
		rb, err := encodeRecord(next)
		if err != nil {
			return root, 0, err
		}
		ops = append(ops, kv.Op{Key: createRootKey(op), Value: rb})
		ok, err := s.kv.Txn(ctx, []kv.Cmp{{Key: createRootKey(op), Rev: rootRev}}, ops)
		if err != nil {
			return root, 0, err
		}
		if !ok {
			return root, 0, status.Errorf(codes.Aborted, "create operation %s staging conflict", truncID(op))
		}
		root = next
		e, found, err := s.kv.GetBounded(ctx, createRootKey(op), domain.MaxCreateRecordBytes)
		if err != nil || !found {
			if err != nil {
				return root, 0, err
			}
			return root, 0, status.Errorf(codes.Aborted, "create operation %s missing after staging", truncID(op))
		}
		root, err = decodeRoot(e.Value)
		if err != nil {
			return root, 0, err
		}
		rootRev = e.Rev
	}
	return root, rootRev, nil
}

// admitIdentityCreate claims the volume's id and the room of its copies. The plan was stored in many
// steps, so ledgers have often moved since: as long as the nodes still have the room, it is charged to
// them as they are now, without a new plan.
func (s *Service) admitIdentityCreate(ctx context.Context, op string, root createRoot, rootRev, gateRev int64, ih domain.IdentityHeader, charged domain.CapacityClaim) (int64, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return 0, err
			}
		}
		claim, ledgerMoved, err := s.tryAdmitIdentityCreate(ctx, op, root, rootRev, gateRev, ih, charged)
		if err != nil || !ledgerMoved {
			return claim, err
		}
	}
	return 0, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) tryAdmitIdentityCreate(ctx context.Context, op string, root createRoot, rootRev, gateRev int64, ih domain.IdentityHeader, charged domain.CapacityClaim) (claim int64, ledgerMoved bool, err error) {
	if _, err := s.settleClaim(ctx, root.Volume, false); err != nil {
		return 0, false, err
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return 0, false, err
	}
	g, grev, err := s.ensureGate(ctx, root.Volume)
	if err != nil {
		return 0, false, err
	}
	ih.CreateOperation = op
	spec := root.Spec
	ih.CreateSpec = &spec
	ih.Creating = true
	ih.Epoch = 0
	ih.Target = ""
	ih.FirstEpoch = 0
	ih.AdmissionGeneration = gateRev
	hb, err := domain.EncodeIdentityHeader(ih)
	if err != nil {
		return 0, false, err
	}
	next := root
	next.State = rootCleaning
	rb, err := encodeRecord(next)
	if err != nil {
		return 0, false, err
	}
	gop, err := bumpGateOp(root.Volume, g)
	if err != nil {
		return 0, false, errStatus(err)
	}
	cmps := []kv.Cmp{
		{Key: createRootKey(op), Rev: rootRev},
		{Key: volumeKey(root.Volume), Rev: 0},
		{Key: tombstoneKey(root.Volume), Rev: 0},
		{Key: placementGateKey, Rev: gateRev},
		{Key: replicaGateKey(root.Volume), Rev: grev},
		{Key: identityModeKey(), Rev: modeRev},
	}
	ops := []kv.Op{
		{Key: volumeKey(root.Volume), Value: hb},
		{Key: createRootKey(op), Value: rb},
		gop,
	}
	ledgerCmps, ledgerOps, room, err := s.chargeCreation(ctx, root.Volume, charged, root.Spec.ChunkBytes)
	if err != nil {
		return 0, false, err
	}
	if !room {
		return 0, false, errGateConflict
	}
	placed := cmps
	cmps, ops = slices.Concat(cmps, ledgerCmps), append(ops, ledgerOps...)
	if err := kv.CheckTxnBudget(cmps, ops, kv.IdentityTxnMaxBytes); err != nil {
		return 0, false, status.Error(codes.ResourceExhausted, err.Error())
	}
	claim, ok, err := s.kv.TxnRev(ctx, cmps, ops)
	if err != nil {
		return 0, false, err
	}
	if ok {
		return claim, false, nil
	}
	if same, err := s.kv.Check(ctx, placed); err != nil || same {
		return 0, same, err
	}
	return 0, false, errGateConflict
}

func (s *Service) checkIdentityHelperHeader(ctx context.Context, volume, op string, claim int64) error {
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(volume), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return err
	}
	if !ok || e.Rev != claim {
		return status.Errorf(codes.Aborted, "volume %q changed while being created", volume)
	}
	h, identity, err := decodeStoredHeader(volume, e.Value)
	if err != nil {
		return err
	}
	if !identity || h.Deleting || !h.Creating || h.CreateOperation != op {
		return status.Errorf(codes.Aborted, "volume %q changed while being created", volume)
	}
	return nil
}

func (s *Service) progressIdentityCreate(ctx context.Context, op string, root createRoot, rootRev, claim int64, replicas uint32) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch root.State {
		case rootCleaning:
			next, rev, err := s.stepIdentityCleaning(ctx, op, root, rootRev, claim)
			if err != nil {
				return err
			}
			root, rootRev = next, rev
		case rootCopying:
			next, rev, err := s.stepIdentityCopying(ctx, op, root, rootRev, claim, replicas)
			if err != nil {
				return err
			}
			root, rootRev = next, rev
		case rootComplete:
			return nil
		default:
			return status.Errorf(codes.Aborted, "create operation %s state %s", truncID(op), root.State)
		}
	}
}

func (s *Service) identityHelperCmps(ctx context.Context, op string, rootRev, claim int64, volume string) ([]kv.Cmp, domain.ReplicaGate, int64, error) {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, domain.ReplicaGate{}, 0, err
	}
	g, grev, ok, err := s.readGate(ctx, volume)
	if err != nil {
		return nil, g, 0, err
	}
	if !ok {
		return nil, g, 0, status.Error(codes.FailedPrecondition, "replica gate missing")
	}
	return []kv.Cmp{
		{Key: volumeKey(volume), Rev: claim},
		{Key: createRootKey(op), Rev: rootRev},
		{Key: replicaGateKey(volume), Rev: grev},
		{Key: identityModeKey(), Rev: modeRev},
	}, g, grev, nil
}

func (s *Service) stepIdentityCleaning(ctx context.Context, op string, root createRoot, rootRev, claim int64) (createRoot, int64, error) {
	if err := s.checkIdentityHelperHeader(ctx, root.Volume, op, claim); err != nil {
		return root, rootRev, err
	}
	page, err := s.kv.ScanKeys(ctx, chunkPrefix(root.Volume), "", createBatchSize)
	if err != nil {
		return root, rootRev, err
	}
	cmps, g, _, err := s.identityHelperCmps(ctx, op, rootRev, claim, root.Volume)
	if err != nil {
		return root, rootRev, err
	}
	gop, err := bumpGateOp(root.Volume, g)
	if err != nil {
		return root, rootRev, err
	}
	if len(page.Entries) == 0 {
		next := root
		next.State = rootCopying
		rb, err := encodeRecord(next)
		if err != nil {
			return root, rootRev, err
		}
		ok, err := s.kv.Txn(ctx, cmps, []kv.Op{{Key: createRootKey(op), Value: rb}, gop})
		if err != nil {
			return root, rootRev, err
		}
		if !ok {
			return s.rereadRoot(ctx, op)
		}
		return s.rereadRoot(ctx, op)
	}
	ops := make([]kv.Op, 0, len(page.Entries)+2)
	for _, kr := range page.Entries {
		ops = append(ops, kv.Op{Key: kr.Key, Delete: true})
	}
	rb, err := encodeRecord(root)
	if err != nil {
		return root, rootRev, err
	}
	ops = append(ops, kv.Op{Key: createRootKey(op), Value: rb}, gop)
	ok, err := s.kv.Txn(ctx, cmps, ops)
	if err != nil {
		return root, rootRev, err
	}
	if !ok {
		return s.rereadRoot(ctx, op)
	}
	return s.rereadRoot(ctx, op)
}

func (s *Service) stepIdentityCopying(ctx context.Context, op string, root createRoot, rootRev, claim int64, replicas uint32) (createRoot, int64, error) {
	if err := s.checkIdentityHelperHeader(ctx, root.Volume, op, claim); err != nil {
		return root, rootRev, err
	}
	if int(root.Next) >= root.ChunkCount {
		return s.finalizeIdentityCreate(ctx, op, root, rootRev, claim)
	}
	start := root.Next
	end := min(start+createBatchSize, uint32(root.ChunkCount))
	ops := make([]kv.Op, 0, int(end-start)+2)
	for i := start; i < end; i++ {
		pe, ok, err := s.kv.GetBounded(ctx, createPlanKey(op, i), domain.MaxIdentityChunkBytes)
		if err != nil {
			return root, rootRev, err
		}
		if !ok {
			return root, rootRev, status.Errorf(codes.DataLoss, "create operation %s missing plan chunk %d", truncID(op), i)
		}
		if _, err := domain.DecodeIdentityChunk(pe.Value, replicas); err != nil {
			return root, rootRev, status.Error(codes.DataLoss, err.Error())
		}
		ops = append(ops, kv.Op{Key: chunkKey(root.Volume, i), Value: pe.Value})
	}
	next := root
	next.Next = end
	rb, err := encodeRecord(next)
	if err != nil {
		return root, rootRev, err
	}
	cmps, g, _, err := s.identityHelperCmps(ctx, op, rootRev, claim, root.Volume)
	if err != nil {
		return root, rootRev, err
	}
	gop, err := bumpGateOp(root.Volume, g)
	if err != nil {
		return root, rootRev, err
	}
	ops = append(ops, kv.Op{Key: createRootKey(op), Value: rb}, gop)
	ok, err := s.kv.Txn(ctx, cmps, ops)
	if err != nil {
		return root, rootRev, err
	}
	if !ok {
		return s.rereadRoot(ctx, op)
	}
	return s.rereadRoot(ctx, op)
}

func (s *Service) finalizeIdentityCreate(ctx context.Context, op string, root createRoot, rootRev, claim int64) (createRoot, int64, error) {
	if err := s.checkIdentityHelperHeader(ctx, root.Volume, op, claim); err != nil {
		return root, rootRev, err
	}
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(root.Volume), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return root, rootRev, err
	}
	if !ok || e.Rev != claim {
		return root, rootRev, status.Errorf(codes.Aborted, "volume %q changed while being created", root.Volume)
	}
	h, err := domain.DecodeIdentityHeader(e.Value)
	if err != nil {
		return root, rootRev, err
	}
	h.Start(uint64(claim))
	h.Creating = false
	hb, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		return root, rootRev, err
	}
	next := root
	next.State = rootComplete
	rb, err := encodeRecord(next)
	if err != nil {
		return root, rootRev, err
	}
	cmps, g, _, err := s.identityHelperCmps(ctx, op, rootRev, claim, root.Volume)
	if err != nil {
		return root, rootRev, err
	}
	gop, err := bumpGateOp(root.Volume, g)
	if err != nil {
		return root, rootRev, err
	}
	ops := []kv.Op{{Key: volumeKey(root.Volume), Value: hb}, {Key: createRootKey(op), Value: rb}, gop}
	// The chunks hold the charge from here on. An older instance's claim has no such key.
	key := domain.CapacityClaimKey(root.Volume)
	records, err := s.kv.ReadSet(ctx, []string{key})
	if err != nil {
		return root, rootRev, err
	}
	if records[0].Found && records[0].Entry.Rev == claim {
		cmps, ops = append(cmps, kv.Cmp{Key: key, Rev: claim}), append(ops, kv.Op{Key: key, Delete: true})
	}
	ok, err = s.kv.Txn(ctx, cmps, ops)
	if err != nil {
		return root, rootRev, err
	}
	if !ok {
		return s.rereadRoot(ctx, op)
	}
	return s.rereadRoot(ctx, op)
}
