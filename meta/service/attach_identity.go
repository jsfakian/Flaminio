package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// admitTarget refuses a target of a volume whose incarnation or geometry is not supported.
func admitTarget(h domain.IdentityHeader) error {
	if h.FirstEpoch == 0 && (h.LegacyIncarnation == "" || !domain.ValidStoreUUID(h.LegacyIncarnation)) {
		return status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires the enrolled legacy incarnation")
	}
	if h.PagedLegacy {
		_, err := domain.AdmitPagedLegacy(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR)
		return errStatus(err)
	}
	if _, err := h.ChunkCount(); err != nil {
		return status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", h.ID, err)
	}
	if _, err := domain.AdmitIdentity(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR); err != nil {
		return status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", h.ID, err)
	}
	return nil
}

func (s *Service) attachIdentity(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	profile, err := requestedUseProfile(r.GetUseProfile())
	if err != nil {
		return nil, errStatus(err)
	}
	if !domain.ValidID(r.GetVolume()) || !domain.ValidID(r.GetNode()) {
		return nil, errStatus(fmt.Errorf("%w: volume or node id", domain.ErrInvalid))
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
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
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
		if h.PagedLegacy {
			return nil, status.Error(codes.FailedPrecondition, "paged volume requires AttachIdentityVolume")
		}
		if err := admitTarget(h); err != nil {
			return nil, err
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
			// The ordinary-only model gate runs even on this credential-free shortcut.
			// It can seal Unknown without deposing an admitted target at maximum epoch.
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
			ih, chunks, rev, err := s.readIdentityVolumeView(ctx, committed.ID, revision)
			if err != nil {
				return nil, useResponseError(committed, revision, p.Changed, err)
			}
			if rev != revision {
				return nil, useResponseError(committed, revision, p.Changed, status.Errorf(codes.Aborted, "volume %q: committed attach revision %d superseded", committed.ID, revision))
			}
			return &metav1.AttachResponse{Volume: identityVolumePB(ih, chunks)}, nil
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
		attachRev, ok, err := s.kv.TxnRev(ctx, cmps, []kv.Op{{Key: volumeKey(h.ID), Value: hb}, gop})
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			continue
		}
		committedError := func(err error) error {
			mapped := status.Convert(errStatus(err))
			code := mapped.Code()
			if code == codes.DataLoss && strings.Contains(mapped.Message(), "identity chunk") {
				code = codes.Internal
			}
			return status.Errorf(code, "attach committed volume=%s epoch=%d revision=%d; response unavailable: %s",
				h.ID, h.Epoch, attachRev, mapped.Message())
		}
		committed, chunks, rev, err := s.readIdentityVolumeView(ctx, h.ID, attachRev)
		if err != nil {
			return nil, committedError(err)
		}
		if rev != attachRev {
			return nil, committedError(status.Errorf(codes.Aborted, "volume %q: committed attach revision %d superseded", h.ID, attachRev))
		}
		if err := ctx.Err(); err != nil {
			return nil, committedError(err)
		}
		out := &metav1.AttachResponse{Volume: identityVolumePB(committed, chunks)}
		if s.opts.TokenKey != nil {
			claims := captoken.Claims{Volume: committed.ID, Epoch: committed.Epoch, FirstEpoch: committed.FirstEpoch, Node: committed.Target, IssuedAt: time.Now().Unix()}
			if committed.FirstEpoch == 0 {
				claims.LegacyIncarnation = uuidBytes(committed.LegacyIncarnation)
			}
			out.Token, err = captoken.Sign(s.opts.TokenKey, claims)
			if err != nil {
				return nil, committedError(status.Error(codes.Internal, err.Error()))
			}
			if len(r.GetTargetNonce()) != 0 {
				out.TargetHandoff, err = captoken.SignHandoff(s.opts.TokenKey, captoken.HandoffNormal, r.GetTargetNonce(), out.Token)
				if err != nil {
					return nil, committedError(status.Error(codes.Internal, err.Error()))
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, committedError(err)
		}
		return out, nil
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}
