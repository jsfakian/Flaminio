package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// maxMaintenanceEntries bounds one ListMaintenance answer.
const maxMaintenanceEntries = 1024

// changeHold commits one transition of the mark (docs/issues/17), decided again on a new read
// after a lost race. It returns the header and its revision after the transition or, if the
// transition did not apply, as read. A transition that takes an epoch keeps a client attach's
// conditions: it bumps the replica gate, and compares the gate and the tombstone too. With
// refuseForgotten, a forgotten node gets none. guard may be nil.
func (s *Service) changeHold(ctx context.Context, volume, node string, refuseForgotten bool, guard *txnGuard, transition func(*domain.Header) bool) (domain.IdentityHeader, int64, bool, error) {
	fail := func(err error) (domain.IdentityHeader, int64, bool, error) {
		return domain.IdentityHeader{}, 0, false, errStatus(err)
	}
	if !domain.ValidID(volume) || !domain.ValidID(node) {
		return fail(fmt.Errorf("%w: volume or node id", domain.ErrInvalid))
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return fail(err)
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return fail(err)
		}
		cmps := []kv.Cmp{{Key: identityModeKey(), Rev: modeRev}}
		if refuseForgotten {
			markRev, err := s.refuseForgotten(ctx, node)
			if err != nil {
				return fail(err)
			}
			cmps = append(cmps, kv.Cmp{Key: forgottenKey, Rev: markRev})
		}
		before, rev, err := s.readIdentityHeader(ctx, volume)
		if err != nil {
			return fail(err)
		}
		h := before
		if !transition(&h.Header) {
			return before, rev, false, nil
		}
		cmps = append(cmps, kv.Cmp{Key: volumeKey(volume), Rev: rev})
		var ops []kv.Op
		if h.Epoch != before.Epoch {
			if before.Epoch == math.MaxUint64 {
				return fail(fmt.Errorf("%w: epoch exhausted", domain.ErrPrecondition))
			}
			if err := admitTarget(h); err != nil {
				return fail(err)
			}
			g, grev, ok, err := s.readGate(ctx, volume)
			if err != nil {
				return fail(err)
			}
			if !ok {
				return fail(status.Error(codes.FailedPrecondition, "replica gate missing"))
			}
			_, tombstoned, err := s.kv.Get(ctx, tombstoneKey(volume))
			if err != nil {
				return fail(err)
			}
			if tombstoned {
				return fail(fmt.Errorf("%w: volume %q has a tombstone", domain.ErrPrecondition, volume))
			}
			gop, err := bumpGateOp(volume, g)
			if err != nil {
				return fail(err)
			}
			cmps = append(cmps, kv.Cmp{Key: replicaGateKey(volume), Rev: grev}, kv.Cmp{Key: tombstoneKey(volume), Rev: 0})
			ops = append(ops, gop)
		}
		b, err := domain.EncodeIdentityHeader(h)
		if err != nil {
			return fail(err)
		}
		newRev, ok, err := guard.txnRev(ctx, s.kv, cmps, append(ops, kv.Op{Key: volumeKey(volume), Value: b}))
		if err != nil {
			return fail(err)
		}
		if ok {
			return h, newRev, true, nil
		}
	}
	return fail(status.Error(codes.Aborted, "too much contention"))
}

func logHold(ctx context.Context, msg, node string, h domain.IdentityHeader, rev int64) {
	caller, addr, serial := callerFields(ctx)
	slog.Info(msg, "caller", caller, "peer", addr, "serial", serial,
		"volume", h.ID, "node", node, "epoch", h.Epoch, "revision", rev)
}

func (s *Service) UnholdVolume(ctx context.Context, r *metav1.UnholdVolumeRequest) (*metav1.UnholdVolumeResponse, error) {
	h, rev, applied, err := s.changeHold(ctx, r.GetVolume(), r.GetNode(), false, nil, func(h *domain.Header) bool { return h.Unhold(r.GetNode()) })
	if err != nil {
		return nil, err
	}
	if applied {
		logHold(ctx, "volume unheld", r.GetNode(), h, rev)
	}
	return &metav1.UnholdVolumeResponse{Applied: applied, Volume: identityVolumePB(h, nil)}, nil
}

func (s *Service) AttachMaintenance(ctx context.Context, r *metav1.AttachMaintenanceRequest) (*metav1.AttachMaintenanceResponse, error) {
	return s.attachMaintenance(ctx, r, nil)
}

func (s *Service) attachMaintenance(ctx context.Context, r *metav1.AttachMaintenanceRequest, guard *txnGuard) (*metav1.AttachMaintenanceResponse, error) {
	node := r.GetNode()
	if !domain.ValidID(node) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, node))
	}
	// Not compared at the commit: a node's registration is never removed.
	if _, ok, err := s.kv.Get(ctx, nodeKey(node)); err != nil {
		return nil, errStatus(err)
	} else if !ok {
		return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, node))
	}
	h, rev, applied, err := s.changeHold(ctx, r.GetVolume(), node, true, guard, func(h *domain.Header) bool { return h.AttachMaintenance(node) })
	if err != nil {
		return nil, err
	}
	msg := "maintenance attach"
	if !applied {
		msg = "maintenance attach refused"
	}
	logHold(ctx, msg, node, h, rev)
	return &metav1.AttachMaintenanceResponse{Applied: applied, Volume: identityVolumePB(h, nil)}, nil
}

// StartMaintenance neither checks nor changes the volume's use: a maintenance target has no
// device, and the next client attach takes a new epoch before any formatting.
func (s *Service) StartMaintenance(ctx context.Context, r *metav1.StartMaintenanceRequest) (*metav1.StartMaintenanceResponse, error) {
	node, nonce := r.GetNode(), r.GetTargetNonce()
	if len(nonce) != 0 && !captoken.ValidTargetNonce(nonce) {
		return nil, errStatus(fmt.Errorf("%w: target_nonce must be 32 bytes and not all zero", domain.ErrInvalid))
	}
	h, rev, applied, err := s.changeHold(ctx, r.GetVolume(), node, true, nil, func(h *domain.Header) bool { return h.StartMaintenance(node) })
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errStatus(fmt.Errorf("%w: %s is not the maintenance target of %s", domain.ErrNotTarget, node, h.ID))
	}
	var chunks []domain.IdentityChunk
	if !h.PagedLegacy {
		// Pinned to the new epoch's revision, as Attach's answer.
		if _, chunks, _, err = s.readIdentityVolumeView(ctx, h.ID, rev); err != nil {
			return nil, useResponseError(h.Header, rev, true, err)
		}
	}
	out := &metav1.StartMaintenanceResponse{Volume: identityVolumePB(h, chunks)}
	if s.opts.TokenKey == nil {
		return out, nil
	}
	claims := captoken.Claims{Volume: h.ID, Epoch: h.Epoch, FirstEpoch: h.FirstEpoch, Node: h.Target, IssuedAt: time.Now().Unix()}
	if h.FirstEpoch == 0 {
		claims.LegacyIncarnation = uuidBytes(h.LegacyIncarnation)
	}
	if out.Token, err = captoken.Sign(s.opts.TokenKey, claims); err != nil {
		return nil, useResponseError(h.Header, rev, true, status.Error(codes.Internal, err.Error()))
	}
	if len(nonce) != 0 {
		if out.TargetHandoff, err = captoken.SignHandoff(s.opts.TokenKey, captoken.HandoffNormal, nonce, out.Token); err != nil {
			return nil, useResponseError(h.Header, rev, true, status.Error(codes.Internal, err.Error()))
		}
	}
	return out, nil
}

func (s *Service) EndMaintenance(ctx context.Context, r *metav1.EndMaintenanceRequest) (*metav1.EndMaintenanceResponse, error) {
	h, rev, applied, err := s.changeHold(ctx, r.GetVolume(), r.GetNode(), true, nil, func(h *domain.Header) bool { return h.EndMaintenance(r.GetNode(), r.GetEpoch()) })
	if err != nil {
		return nil, err
	}
	if applied {
		logHold(ctx, "maintenance ended", r.GetNode(), h, rev)
	}
	return &metav1.EndMaintenanceResponse{Applied: applied}, nil
}

func (s *Service) ListMaintenance(ctx context.Context, r *metav1.ListMaintenanceRequest) (*metav1.ListMaintenanceResponse, error) {
	if !domain.ValidID(r.GetNode()) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, r.GetNode()))
	}
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	if caller, ok := callerOf(ctx); !ok || caller.Admin == "" {
		if _, err := s.refuseForgotten(ctx, r.GetNode()); err != nil {
			return nil, err
		}
	}
	entries, err := s.kv.List(ctx, prefix+"volumes/") // sorted by name
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.ListMaintenanceResponse{}
	for _, e := range entries {
		// As ListVolumes: a record that does not parse hides no other.
		var h domain.Header
		if json.Unmarshal(e.Value, &h) != nil || h.Creating || h.Deleting || !h.Maintenance() || h.Target != r.GetNode() {
			continue
		}
		if len(out.Entries) == maxMaintenanceEntries {
			break
		}
		out.Entries = append(out.Entries, &metav1.MaintenanceEntry{Volume: h.ID, Epoch: h.Epoch})
	}
	return out, nil
}
