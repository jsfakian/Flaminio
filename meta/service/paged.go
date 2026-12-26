package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

func (s *Service) ReadIdentityVolumePage(ctx context.Context, r *metav1.ReadIdentityVolumePageRequest) (*metav1.ReadIdentityVolumePageResponse, error) {
	if !domain.ValidID(r.GetVolume()) {
		return nil, errStatus(fmt.Errorf("%w: volume id", domain.ErrInvalid))
	}
	if r.GetLimit() < 1 || r.GetLimit() > 128 {
		return nil, errStatus(fmt.Errorf("%w: page limit", domain.ErrInvalid))
	}
	if err := refuseUnsupportedProfiles(r.GetAcceptedEncryptionProfile(), r.GetAcceptedSnapshotProfile(), r.GetAcceptedDrProfile()); err != nil {
		return nil, errStatus(err)
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, err
	}
	h, hrev, err := s.readIdentityHeader(ctx, r.GetVolume())
	if err != nil {
		return nil, errStatus(err)
	}
	if !h.PagedLegacy {
		return nil, status.Error(codes.FailedPrecondition, "volume is not paged_legacy")
	}
	g, grev, ok, err := s.readGate(ctx, h.ID)
	if err != nil {
		return nil, errStatus(err)
	}
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
	}
	first := r.GetNextChunk() == 0 && r.GetExpectedHeaderRevision() == 0 && r.GetExpectedReplicaGateRevision() == 0
	if first {
		if r.GetFirstEpoch() != 0 && r.GetFirstEpoch() != h.FirstEpoch {
			return nil, status.Error(codes.Aborted, "incarnation changed")
		}
	} else {
		if r.GetExpectedHeaderRevision() == 0 || r.GetExpectedReplicaGateRevision() == 0 || r.GetFirstEpoch() == 0 && lid == "" && h.FirstEpoch == 0 {
			return nil, errStatus(fmt.Errorf("%w: page predicates", domain.ErrInvalid))
		}
		if r.GetFirstEpoch() != h.FirstEpoch || lid != h.LegacyIncarnation || r.GetExpectedHeaderRevision() != hrev || r.GetExpectedReplicaGateRevision() != grev {
			return nil, status.Error(codes.Aborted, "page predicates changed")
		}
	}
	count, err := h.ChunkCount()
	if err != nil {
		return nil, errStatus(err)
	}
	if int(r.GetNextChunk()) > count {
		return nil, errStatus(fmt.Errorf("%w: next chunk", domain.ErrInvalid))
	}
	out := &metav1.ReadIdentityVolumePageResponse{
		Header: identityVolumePB(h, nil), HeaderRevision: hrev, ReplicaGateRevision: grev,
	}
	unchanged := func() error {
		ok, err := s.kv.Check(ctx, []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: hrev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
		})
		if err != nil {
			return errStatus(err)
		}
		if !ok {
			return status.Error(codes.Aborted, "page predicates changed")
		}
		return nil
	}
	end := min(int(r.GetNextChunk())+int(r.GetLimit()), count)
	for i := int(r.GetNextChunk()); i < end; i++ {
		e, found, err := s.kv.GetBounded(ctx, chunkKey(h.ID, uint32(i)), domain.MaxIdentityChunkBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !found {
			if err := unchanged(); err != nil {
				return nil, err // deleted meanwhile
			}
			return nil, status.Errorf(codes.DataLoss, "volume %q: chunk %d missing", h.ID, i)
		}
		c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if c.IdentityState == domain.IdentityStateQuarantined {
			return nil, status.Error(codes.FailedPrecondition, "chunk is quarantined")
		}
		out.Chunks = append(out.Chunks, &metav1.IndexedChunk{Index: uint32(i), Chunk: identityChunkPB(c)})
	}
	out.NextChunk = uint32(end)
	out.Complete = end == count
	if err := unchanged(); err != nil {
		return nil, err
	}
	_ = g
	if err := checkIdentityReply(out, identityPageBound()); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) AttachIdentityVolume(ctx context.Context, r *metav1.AttachIdentityVolumeRequest) (*metav1.AttachIdentityVolumeResponse, error) {
	if r.GetAcceptedIdentityProfile() != "identity-v4" {
		return nil, status.Error(codes.FailedPrecondition, "accepted identity profile")
	}
	if err := refuseUnsupportedProfiles(r.GetAcceptedEncryptionProfile(), r.GetAcceptedSnapshotProfile(), r.GetAcceptedDrProfile()); err != nil {
		return nil, errStatus(err)
	}
	profile, err := requestedUseProfile(r.GetUseProfile())
	if err != nil {
		return nil, errStatus(err)
	}
	if !domain.ValidID(r.GetVolume()) || !domain.ValidID(r.GetNode()) {
		return nil, errStatus(fmt.Errorf("%w: volume or node id", domain.ErrInvalid))
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
	}
	if nonce := r.GetTargetNonce(); len(nonce) != 0 {
		if !captoken.ValidTargetNonce(nonce) {
			return nil, errStatus(fmt.Errorf("%w: target_nonce must be 32 bytes and not all zero", domain.ErrInvalid))
		}
		if r.GetUnlessTarget() {
			return nil, errStatus(fmt.Errorf("%w: target_nonce and unless_target together", domain.ErrInvalid))
		}
	}
	if r.GetUnlessTarget() && r.GetOnlyIfTarget() {
		return nil, errStatus(fmt.Errorf("%w: unless_target and only_if_target together", domain.ErrInvalid))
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
		h, rev, err := s.readIdentityHeader(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		if !h.PagedLegacy {
			return nil, status.Error(codes.FailedPrecondition, "volume is not paged_legacy")
		}
		if _, err := domain.AdmitPagedLegacy(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR); err != nil {
			return nil, errStatus(err)
		}
		if r.GetExpectedFirstEpoch() != 0 && r.GetExpectedFirstEpoch() != h.FirstEpoch {
			return nil, status.Error(codes.Aborted, "incarnation changed")
		}
		if h.FirstEpoch == 0 && lid != h.LegacyIncarnation {
			return nil, status.Error(codes.FailedPrecondition, "legacy incarnation")
		}
		g, grev, ok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		_, tombstoned, err := s.kv.Get(ctx, tombstoneKey(h.ID))
		if err != nil {
			return nil, errStatus(err)
		}
		snapshot := useSnapshot(h.Header, rev, tombstoned)
		if r.GetOnlyIfTarget() && h.Target != r.GetNode() {
			return nil, errStatus(fmt.Errorf("%w: %s's target is %q, not %s", domain.ErrNotTarget, h.ID, h.Target, r.GetNode()))
		}
		if r.GetUnlessTarget() && h.Held() && h.Target == r.GetNode() {
			p, err := domain.PlanOrdinaryAdmission(snapshot, snapshot, r.GetNode(), profile)
			if err != nil {
				return nil, errStatus(err)
			}
			committed, revision, err := s.commitUsePlan(ctx, h.Header, p)
			if errors.Is(err, domain.ErrUseChanged) {
				continue
			}
			if err != nil {
				return nil, errStatus(err)
			}
			ih, _, err := s.readIdentityHeader(ctx, committed.ID)
			if err != nil {
				return nil, useResponseError(committed, revision, p.Changed, err)
			}
			_, newGateRev, _, err := s.readGate(ctx, committed.ID)
			if err != nil {
				return nil, useResponseError(committed, revision, p.Changed, err)
			}
			return &metav1.AttachIdentityVolumeResponse{Header: identityVolumePB(ih, nil), HeaderRevision: revision, ReplicaGateRevision: newGateRev}, nil
		}
		plan := domain.PlanOrdinaryUse
		if r.GetOnlyIfTarget() {
			plan = domain.PlanRestartUse
		}
		p, err := plan(snapshot, snapshot, r.GetNode(), profile)
		if err != nil {
			return nil, errStatus(err)
		}
		h.Epoch, h.Target, h.Hold, h.Use = p.After.Epoch, p.After.Target, p.After.Hold, p.After.Use
		hb, err := domain.EncodeIdentityHeader(h)
		if err != nil {
			return nil, errStatus(err)
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return nil, errStatus(err)
		}
		cmps := append(useComparisons(p), kv.Cmp{Key: replicaGateKey(h.ID), Rev: grev}, kv.Cmp{Key: identityModeKey(), Rev: modeRev})
		attachRev, applied, err := s.kv.TxnRev(ctx, cmps, []kv.Op{{Key: volumeKey(h.ID), Value: hb}, gop})
		if err != nil {
			return nil, errStatus(err)
		}
		if !applied {
			continue
		}
		_, newGateRev, _, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		out := &metav1.AttachIdentityVolumeResponse{Header: identityVolumePB(h, nil), HeaderRevision: attachRev, ReplicaGateRevision: newGateRev}
		if s.opts.TokenKey != nil {
			claims := captoken.Claims{Volume: h.ID, Epoch: h.Epoch, FirstEpoch: h.FirstEpoch, Node: h.Target, IssuedAt: time.Now().Unix()}
			if h.FirstEpoch == 0 {
				claims.LegacyIncarnation = uuidBytes(h.LegacyIncarnation)
			}
			out.Token, err = captoken.Sign(s.opts.TokenKey, claims)
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
			if len(r.GetTargetNonce()) != 0 {
				out.TargetHandoff, err = captoken.SignHandoff(s.opts.TokenKey, captoken.HandoffNormal, r.GetTargetNonce(), out.Token)
				if err != nil {
					return nil, status.Error(codes.Internal, err.Error())
				}
			}
		}
		return out, nil
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}
