package service

import (
	"context"
	"errors"
	"fmt"
	"math"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// growStep is the most chunks that one growth step appends.
const growStep = 64

// ExpandVolume appends whole chunks to a volume in steps (docs/issues/70), each one transaction: at
// every moment the volume is complete at its committed size. An error leaves the steps committed before
// it, and a repeated request goes on from there.
func (s *Service) ExpandVolume(ctx context.Context, r *metav1.ExpandVolumeRequest) (*metav1.ExpandVolumeResponse, error) {
	if !s.opts.VolumeExpansion {
		return nil, status.Error(codes.FailedPrecondition, "volume expansion is off: run flaminio-meta serve with --volume-expansion")
	}
	if !domain.ValidID(r.GetId()) || r.GetSizeBytes() == 0 {
		return nil, errStatus(fmt.Errorf("%w: a volume id and a size are needed", domain.ErrInvalid))
	}
	// Only a hint of the placement: read once, then kept up with this call's own steps.
	var load map[string]int
	var firstEpoch uint64 // of the volume this call grows, once read
	for {
		v, err := s.growOnce(ctx, r.GetId(), r.GetSizeBytes(), &load, &firstEpoch)
		if err != nil {
			return nil, errStatus(err)
		}
		if v != nil {
			return &metav1.ExpandVolumeResponse{Volume: v}, nil
		}
	}
}

// growOnce commits one step towards size. It returns the volume, without a write, once it is large
// enough. A volume with another first epoch than *firstEpoch is a later one of the name: not the
// caller's to grow.
func (s *Service) growOnce(ctx context.Context, id string, size uint64, load *map[string]int, firstEpoch *uint64) (*metav1.Volume, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return nil, err
		}
		h, rev, err := s.readIdentityHeader(ctx, id)
		if err != nil {
			return nil, err
		}
		if *firstEpoch == 0 {
			*firstEpoch = h.FirstEpoch
		}
		if h.FirstEpoch != *firstEpoch {
			return nil, errRecreated(id)
		}
		if h.SizeBytes >= size {
			if h.PagedLegacy { // its chunks do not fit in one answer
				return identityVolumePB(h, nil), nil
			}
			h, chunks, _, err := s.readIdentityVolume(ctx, id)
			if err != nil {
				return nil, err
			}
			if h.FirstEpoch != *firstEpoch {
				return nil, errRecreated(id)
			}
			return identityVolumePB(h, chunks), nil
		}
		// A replica could not tell a copy that an earlier volume of the name left from its own.
		if h.FirstEpoch == 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %s has no recorded first epoch: it cannot grow yet", id)
		}
		// Refuses every growth of a paged volume too: it is paged because its size is over this bound.
		want, err := domain.AdmitIdentity(size, h.ChunkBytes, h.Replicas, h.MinISR)
		if err != nil {
			return nil, err
		}
		first, err := h.ChunkCount()
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", id, err)
		}
		level, policy, err := h.Placement()
		if err != nil {
			return nil, status.Errorf(codes.Internal, "volume %q: recorded failure domain %q, policy %q", id, h.FailureDomain, h.FailureDomainPolicy)
		}
		if *load == nil {
			if *load, err = s.replicaLoad(ctx); err != nil {
				return nil, err
			}
		}
		g, grev, ok, err := s.readGate(ctx, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		// Before the nodes: its compare then covers their drain marks, states and labels as read.
		gateRev, err := s.readPlacementGate(ctx)
		if err != nil {
			return nil, err
		}
		nodes, err := s.nodes(ctx)
		if err != nil {
			return nil, err
		}
		placed, err := placeChunks(nodes, *load, min(int(want)-first, growStep), domain.Spec{
			ChunkBytes: h.ChunkBytes, Replicas: h.Replicas, PreferNode: h.Target, Domain: level, Policy: policy,
		})
		if errors.Is(err, domain.ErrPlacement) {
			// The CSI resizer takes FailedPrecondition for "in use", and does not ask again while a pod
			// uses the claim, even once the nodes are back.
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		if err != nil {
			return nil, err
		}
		operation, err := newOperationID()
		if err != nil {
			return nil, err
		}
		gop, err := bumpGateOp(id, g)
		if err != nil {
			return nil, err
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(id), Rev: rev},
			{Key: placementGateKey, Rev: gateRev},
			{Key: replicaGateKey(id), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
		}
		grown := func(chunks int) (kv.Op, error) {
			next := h
			next.SizeBytes += uint64(chunks) * h.ChunkBytes
			b, err := domain.EncodeIdentityHeader(next)
			return kv.Op{Key: volumeKey(id), Value: b}, err
		}
		largest, err := grown(len(placed))
		if err != nil {
			return nil, err
		}
		chunks, writes, err := stepThatFits(id, first, placed, operation, cmps, []kv.Op{largest, gop}, kv.IdentityTxnMaxBytes)
		if err != nil {
			return nil, err
		}
		hop, err := grown(len(chunks))
		if err != nil {
			return nil, err
		}
		charged, err := domain.BuildCapacityClaim(chunks, h.ChunkBytes)
		if err != nil {
			return nil, err
		}
		// The chunks hold the charge as soon as it is made: no claim is recorded.
		ledgerCmps, ledgerOps, room, err := s.chargeNodes(ctx, charged.Charges, h.ChunkBytes)
		if err != nil {
			return nil, err
		}
		if !room {
			continue
		}
		ok, err = s.kv.Txn(ctx, append(cmps, ledgerCmps...), append(append(writes, hop, gop), ledgerOps...))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, c := range chunks {
			for _, ref := range c.ReplicaRefs {
				(*load)[ref.Node]++
			}
		}
		return nil, nil
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func errRecreated(id string) error {
	return status.Errorf(codes.Aborted, "volume %s was deleted and created again during the request", id)
}

// stepThatFits returns the longest prefix of a placement that fits in one transaction, as the chunks
// from first on, all of one operation, and their writes. Beside them the transaction has cmps, ops, and
// the ledger of each node that the prefix uses.
func stepThatFits(id string, first int, placed [][]domain.ReplicaRef, operation string, cmps []kv.Cmp, ops []kv.Op, maxBytes int) ([]domain.IdentityChunk, []kv.Op, error) {
	widest, err := domain.EncodeLedger(domain.Ledger{Charge: domain.Charge{Bytes: math.MaxUint64, Slots: math.MaxUint64}})
	if err != nil {
		return nil, nil, err
	}
	var chunks []domain.IdentityChunk
	var writes []kv.Op
	used := map[string]bool{}
	for i, refs := range placed {
		c, err := domain.NewIdentityChunk(refs, operation)
		if err != nil {
			return nil, nil, err
		}
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			return nil, nil, err
		}
		write := kv.Op{Key: chunkKey(id, uint32(first+i)), Value: b}
		ops = append(ops, write)
		for _, r := range refs {
			if !used[r.Node] {
				used[r.Node] = true
				cmps = append(cmps, kv.Cmp{Key: capacityKey(r.Node)})
				ops = append(ops, kv.Op{Key: capacityKey(r.Node), Value: widest})
			}
		}
		if err := kv.CheckTxnBudget(cmps, ops, maxBytes); err != nil {
			if i == 0 {
				return nil, nil, status.Error(codes.Internal, err.Error())
			}
			break
		}
		chunks, writes = append(chunks, c), append(writes, write)
	}
	return chunks, writes, nil
}
