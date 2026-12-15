package service

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"reflect"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

func useSnapshot(h domain.Header, revision int64, tombstoned bool) domain.UseSnapshot {
	profile := domain.UseProfileUnknown
	if h.CreateSpec != nil {
		profile = h.CreateSpec.UseProfile
	}
	return domain.UseSnapshot{
		Volume: h.ID, CreateProfile: profile, FirstEpoch: h.FirstEpoch, Epoch: h.Epoch,
		Target: h.Target, Revision: revision, Creating: h.Creating, Deleting: h.Deleting,
		Tombstoned: tombstoned, Use: h.Use,
	}
}

// readUseHeader retains lifecycle information for the planner. Every subsequent admission
// compares this exact header revision and tombstone absence, including unchanged replays.
func (s *Service) readUseHeader(ctx context.Context, id string) (domain.Header, domain.UseSnapshot, error) {
	e, found, err := s.kv.GetBounded(ctx, volumeKey(id), domain.MaxCreateRecordBytes)
	if err != nil {
		return domain.Header{}, domain.UseSnapshot{}, err
	}
	if !found {
		return domain.Header{}, domain.UseSnapshot{}, fmt.Errorf("%w: volume %q", domain.ErrNotFound, id)
	}
	h, err := decodeHeaderBounded(e.Value)
	if err != nil {
		return domain.Header{}, domain.UseSnapshot{}, err
	}
	if h.ID != id || !domain.ValidID(h.ID) || (h.CreateOperation == "") != (h.CreateSpec == nil) {
		return domain.Header{}, domain.UseSnapshot{}, status.Error(codes.DataLoss, "volume header identity is inconsistent")
	}
	if _, err := h.ChunkCount(); err != nil {
		return domain.Header{}, domain.UseSnapshot{}, status.Errorf(codes.FailedPrecondition, "unsupported volume geometry: %v", err)
	}
	_, tombstoned, err := s.kv.Get(ctx, tombstoneKey(id))
	if err != nil {
		return domain.Header{}, domain.UseSnapshot{}, err
	}
	return h, useSnapshot(h, e.Rev, tombstoned), nil
}

func useComparisons(p domain.UsePlan) []kv.Cmp {
	return []kv.Cmp{{Key: volumeKey(p.Before.Volume), Rev: p.Before.Revision}, {Key: tombstoneKey(p.Before.Volume), Rev: 0}}
}

func (s *Service) commitUsePlan(ctx context.Context, h domain.Header, p domain.UsePlan) (domain.Header, int64, error) {
	if err := ctx.Err(); err != nil {
		return h, 0, err
	}
	if !p.Changed {
		ok, err := s.kv.Txn(ctx, useComparisons(p), nil)
		if err != nil {
			return h, 0, err
		}
		if !ok {
			return h, 0, domain.ErrUseChanged
		}
		// A compare-only transaction assigns no new header revision.
		return h, p.Before.Revision, nil
	}
	h.Epoch, h.Target, h.Use = p.After.Epoch, p.After.Target, p.After.Use
	b, err := encodeRecord(h)
	if err != nil {
		return h, 0, err
	}
	revision, ok, err := s.kv.TxnRev(ctx, useComparisons(p), []kv.Op{{Key: volumeKey(h.ID), Value: b}})
	if err != nil {
		return h, 0, err
	}
	if !ok {
		return h, 0, domain.ErrUseChanged
	}
	return h, revision, nil
}

func useResponseError(h domain.Header, revision int64, changed bool, err error) error {
	if !changed {
		return errStatus(err)
	}
	mapped := status.Convert(errStatus(err))
	return status.Errorf(mapped.Code(), "use transition committed volume=%s epoch=%d revision=%d; response unavailable: %s",
		h.ID, h.Epoch, revision, mapped.Message())
}

func (s *Service) pinnedUseVolume(ctx context.Context, h domain.Header, revision int64) (*domain.Volume, error) {
	v, _, err := s.readVolumeView(ctx, h.ID, revision)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(v.Header, h) {
		return nil, status.Error(codes.Internal, "pinned header does not match use transition")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return v, nil
}

// PrepareVolumeUse places a compatible target without issuing any credentials. Same-target
// admission is idempotent even if initialization completed after the controller's last read.
func (s *Service) PrepareVolumeUse(ctx context.Context, r *metav1.PrepareVolumeUseRequest) (*metav1.VolumeResponse, error) {
	profile, err := requestedUseProfile(r.GetProfile())
	if err != nil {
		return nil, errStatus(err)
	}
	if !domain.ValidID(r.GetVolume()) || !domain.ValidID(r.GetNode()) || r.GetFirstEpoch() == 0 {
		return nil, errStatus(fmt.Errorf("%w: prepare identity", domain.ErrInvalid))
	}
	h, snapshot, err := s.readUseHeader(ctx, r.GetVolume())
	if err != nil {
		return nil, errStatus(err)
	}
	if h.FirstEpoch != r.GetFirstEpoch() {
		return nil, errStatus(domain.ErrUseConflict)
	}
	p, err := domain.PlanPrepareUse(snapshot, snapshot, r.GetNode(), profile)
	if err != nil {
		return nil, errStatus(err)
	}
	h, revision, err := s.commitUsePlan(ctx, h, p)
	if err != nil {
		return nil, errStatus(err)
	}
	v, err := s.pinnedUseVolume(ctx, h, revision)
	if err != nil {
		return nil, useResponseError(h, revision, p.Changed, err)
	}
	return &metav1.VolumeResponse{Volume: volumePB(v)}, nil
}

func initializationInput(r *metav1.InitializationRequest) domain.InitializationInput {
	return domain.InitializationInput{
		Volume: r.GetVolume(), FirstEpoch: r.GetFirstEpoch(), Operation: r.GetOperation(),
		Node: r.GetNode(), ExpectedEpoch: r.GetExpectedEpoch(), TargetNonce: r.GetTargetNonce(),
	}
}

type initializationPlanner func(domain.UseSnapshot, domain.UseSnapshot, domain.InitializationInput) (domain.UsePlan, error)

func (s *Service) initializationTransition(ctx context.Context, r domain.InitializationInput, planner initializationPlanner) (*domain.Volume, domain.UsePlan, int64, error) {
	h, snapshot, err := s.readUseHeader(ctx, r.Volume)
	if err != nil {
		return nil, domain.UsePlan{}, 0, errStatus(err)
	}
	p, err := planner(snapshot, snapshot, r)
	if err != nil {
		return nil, domain.UsePlan{}, 0, errStatus(err)
	}
	h, revision, err := s.commitUsePlan(ctx, h, p)
	if err != nil {
		return nil, domain.UsePlan{}, 0, errStatus(err)
	}
	v, err := s.pinnedUseVolume(ctx, h, revision)
	if err != nil {
		return nil, p, revision, useResponseError(h, revision, p.Changed, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, p, revision, useResponseError(h, revision, p.Changed, err)
	}
	return v, p, revision, nil
}

func initializationResponse(v *domain.Volume) *metav1.InitializationResponse {
	return &metav1.InitializationResponse{Volume: volumePB(v), Operation: v.Use.Operation, Epoch: v.Epoch}
}

func (s *Service) ReserveInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	input := initializationInput(r)
	if err := input.Validate(false); err != nil {
		return nil, errStatus(err)
	}
	if len(s.opts.TokenKey) != ed25519.PrivateKeySize {
		return nil, status.Error(codes.FailedPrecondition, "initialization signing key is unavailable")
	}
	v, p, revision, err := s.initializationTransition(ctx, input, domain.PlanReserveInitialization)
	if err != nil {
		return nil, err
	}
	// This is the only initialization credential issuer. Both the new reservation and
	// unchanged recovery have passed the full conditional comparison and pinned read.
	if p.Permission != domain.UseReservedCredentials {
		return nil, status.Error(codes.Internal, "reservation has no credential permission")
	}
	token, err := captoken.Sign(s.opts.TokenKey, captoken.Claims{
		Volume: v.ID, FirstEpoch: v.FirstEpoch, Epoch: v.Epoch, Node: v.Target, IssuedAt: time.Now().Unix(),
	})
	if err != nil {
		return nil, useResponseError(v.Header, revision, p.Changed, status.Error(codes.Internal, "sign replica credential"))
	}
	ticket, err := captoken.SignInitialization(s.opts.TokenKey, captoken.InitializationClaims{
		Volume: v.ID, FirstEpoch: v.FirstEpoch, Epoch: v.Epoch, Node: v.Target,
		Operation: v.Use.Operation, Profile: captoken.InitializationProfileExt4,
	})
	if err != nil {
		return nil, useResponseError(v.Header, revision, p.Changed, status.Error(codes.Internal, "sign initialization credential"))
	}
	handoff, err := captoken.SignHandoff(s.opts.TokenKey, captoken.HandoffInitialization, v.Use.TargetNonce, token)
	if err != nil {
		return nil, useResponseError(v.Header, revision, p.Changed, status.Error(codes.Internal, "sign initialization handoff"))
	}
	if err := ctx.Err(); err != nil {
		return nil, useResponseError(v.Header, revision, p.Changed, err)
	}
	out := initializationResponse(v)
	out.Credentials = &metav1.InitializationCredentials{ReplicaToken: token, InitializerTicket: ticket, TargetHandoff: handoff}
	return out, nil
}

func (s *Service) GetInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	input := initializationInput(r)
	if err := input.Validate(true); err != nil {
		return nil, errStatus(err)
	}
	v, _, _, err := s.initializationTransition(ctx, input, domain.PlanGetInitialization)
	if err != nil {
		return nil, err
	}
	return initializationResponse(v), nil
}

func (s *Service) StartInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	input := initializationInput(r)
	if err := input.Validate(false); err != nil {
		return nil, errStatus(err)
	}
	v, _, _, err := s.initializationTransition(ctx, input, domain.PlanStartInitialization)
	if err != nil {
		return nil, err
	}
	return initializationResponse(v), nil // Only the winning CAS returns Start permission.
}

func (s *Service) FinishInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.VolumeResponse, error) {
	input := initializationInput(r)
	if err := input.Validate(false); err != nil {
		return nil, errStatus(err)
	}
	v, _, _, err := s.initializationTransition(ctx, input, domain.PlanFinishInitialization)
	if err != nil {
		return nil, err
	}
	return &metav1.VolumeResponse{Volume: volumePB(v)}, nil
}
