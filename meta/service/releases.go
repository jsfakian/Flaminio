package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// maxReleaseBatch bounds one page of chunk records examined, and one confirmation.
const maxReleaseBatch = 64

const chunksPrefix = prefix + "chunks/"

// ListReleases examines one page of chunk records for copies released on the caller's store.
func (s *Service) ListReleases(ctx context.Context, r *metav1.ListReleasesRequest) (*metav1.ListReleasesResponse, error) {
	ref, err := refFromPB(r.GetRef())
	if err != nil {
		return nil, errStatus(err)
	}
	if c := r.GetCursor(); c != "" && (len(c) > 512 || !strings.HasPrefix(c, chunksPrefix)) {
		return nil, errStatus(fmt.Errorf("%w: cursor", domain.ErrInvalid))
	}
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	caller, ok := callerOf(ctx)
	admin := ok && caller.Admin != ""
	if !admin {
		if _, err := s.requireObserved(ctx, ref, r.GetObservedStoreGeneration()); err != nil {
			return nil, err
		}
	}
	page, err := s.kv.ScanKeys(ctx, chunksPrefix, r.GetCursor(), maxReleaseBatch)
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.ListReleasesResponse{}
	if len(page.Entries) == 0 {
		return out, nil
	}
	if !page.Done {
		out.NextCursor = page.Entries[len(page.Entries)-1].Key
	}
	keys := make([]string, len(page.Entries))
	for i, e := range page.Entries {
		keys[i] = e.Key
	}
	records, err := s.kv.ReadSet(ctx, keys)
	if err != nil {
		return nil, errStatus(err)
	}
	var volume string
	var header *domain.IdentityHeader // of volume, unless its releases are not to be deleted
	var listed *metav1.VolumeReleases
	leaveOut := func(id string) {
		if n := len(out.LeftOut); admin && (n == 0 || out.LeftOut[n-1] != id) {
			out.LeftOut = append(out.LeftOut, id)
		}
	}
	for _, rec := range records {
		id, index, ok := parseChunkKey(rec.Entry.Key)
		if !rec.Found || !ok {
			continue
		}
		// Any store may hold what a record without its replicas, or an unreadable one, is about.
		if admin {
			if _, err := domain.DecodeIdentityChunk(rec.Entry.Value, 5); err != nil || unlocatedChunk(rec.Entry.Value) {
				leaveOut(id)
				continue
			}
		}
		// Most chunks release nothing: look for the store before decoding.
		released := bytes.Contains(rec.Entry.Value, []byte(`"released_refs"`))
		if !released && !admin || !bytes.Contains(rec.Entry.Value, []byte(ref.DeviceUUID)) {
			continue
		}
		if id != volume {
			volume, header, listed = id, nil, nil
			h, _, err := s.readIdentityHeader(ctx, id)
			// One damaged header must not hold up the sweep of every other volume.
			var syntax *json.SyntaxError
			var typed *json.UnmarshalTypeError
			if errors.As(err, &syntax) || errors.As(err, &typed) {
				err = status.Error(codes.DataLoss, err.Error())
			}
			switch status.Code(errStatus(err)) {
			case codes.OK:
				// A volume being deleted has its copies deleted under its tombstone.
				if !h.Creating && !h.Deleting && h.IdentityState != domain.IdentityStateQuarantined {
					header = &h
				}
			case codes.DataLoss:
				slog.Warn("a damaged volume's released copies stay", "volume", id, "err", err)
			case codes.NotFound, codes.FailedPrecondition:
			default:
				return nil, errStatus(err)
			}
		}
		if header == nil {
			leaveOut(id)
			continue
		}
		c, err := domain.DecodeIdentityChunk(rec.Entry.Value, header.Replicas)
		if err != nil {
			leaveOut(id)
			continue
		}
		if !domain.ConfirmRelease(&c, ref) {
			continue
		}
		if listed == nil {
			listed = &metav1.VolumeReleases{
				Volume: id, FirstEpoch: header.FirstEpoch, Epoch: header.Epoch,
				LegacyIncarnation: uuidBytes(header.LegacyIncarnation),
			}
			out.Volumes = append(out.Volumes, listed)
		}
		listed.Chunks = append(listed.Chunks, &metav1.ChunkRelease{Chunk: index, Revision: rec.Entry.Rev})
	}
	return out, nil
}

// ConfirmRelease forgets releases whose copies the caller's store has deleted. A chunk record
// changed since it was listed confirms nothing: the copy may be a newer one.
func (s *Service) ConfirmRelease(ctx context.Context, r *metav1.ConfirmReleaseRequest) (*metav1.ConfirmReleaseResponse, error) {
	ref, err := refFromPB(r.GetRef())
	if err != nil {
		return nil, errStatus(err)
	}
	lid, err := legacyFromPB(r.GetLegacyIncarnation())
	if err != nil {
		return nil, errStatus(err)
	}
	seen := map[uint32]bool{}
	for _, c := range r.GetChunks() {
		if seen[c.GetChunk()] || c.GetRevision() <= 0 {
			return nil, errStatus(fmt.Errorf("%w: released chunk %d", domain.ErrInvalid, c.GetChunk()))
		}
		seen[c.GetChunk()] = true
	}
	if len(seen) == 0 || len(seen) > maxReleaseBatch {
		return nil, errStatus(fmt.Errorf("%w: 1 to %d released chunks", domain.ErrInvalid, maxReleaseBatch))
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
		lifeRev, err := s.requireObserved(ctx, ref, r.GetObservedStoreGeneration())
		if err != nil {
			return nil, err
		}
		h, hrev, err := s.readIdentityHeader(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		if h.Creating || h.Deleting {
			return nil, errStatus(fmt.Errorf("%w: volume %q", domain.ErrNotFound, r.GetVolume()))
		}
		if h.FirstEpoch != r.GetFirstEpoch() || h.LegacyIncarnation != lid {
			return nil, status.Error(codes.Aborted, "incarnation changed")
		}
		g, grev, gok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			return nil, status.Error(codes.FailedPrecondition, "replica gate missing")
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return nil, errStatus(err)
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: hrev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
			{Key: storeLifetimeKey(ref.Node), Rev: lifeRev},
		}
		ops := []kv.Op{gop}
		keys := make([]string, len(r.GetChunks()))
		for i, c := range r.GetChunks() {
			keys[i] = chunkKey(h.ID, c.GetChunk())
		}
		records, err := s.kv.ReadSet(ctx, keys)
		if err != nil {
			return nil, errStatus(err)
		}
		for i, c := range r.GetChunks() {
			rec := records[i]
			if !rec.Found || rec.Entry.Rev != c.GetRevision() {
				return nil, status.Errorf(codes.Aborted, "chunk %d changed since it was listed", c.GetChunk())
			}
			chunk, err := domain.DecodeIdentityChunk(rec.Entry.Value, h.Replicas)
			if err != nil {
				return nil, status.Error(codes.DataLoss, err.Error())
			}
			if !domain.ConfirmRelease(&chunk, ref) {
				return nil, errStatus(fmt.Errorf("%w: chunk %d does not release this store", domain.ErrInvalid, c.GetChunk()))
			}
			b, err := domain.EncodeIdentityChunk(chunk)
			if err != nil {
				return nil, errStatus(err)
			}
			cmps = append(cmps, kv.Cmp{Key: keys[i], Rev: rec.Entry.Rev})
			ops = append(ops, kv.Op{Key: keys[i], Value: b})
		}
		n := uint64(len(r.GetChunks()))
		ledgerCmp, ledgerOp, err := s.releaseCharge(ctx, ref.Node, domain.Charge{Bytes: n * h.ChunkBytes, Slots: n})
		if err != nil {
			return nil, errStatus(err)
		}
		cmps, ops = append(cmps, ledgerCmp...), append(ops, ledgerOp...)
		if err := kv.CheckTxnBudget(cmps, ops, kv.IdentityTxnMaxBytes); err != nil {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		rev, ok, err := s.kv.TxnRev(ctx, cmps, ops)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			caller, addr, serial := callerFields(ctx)
			slog.Info("release confirmed", "caller", caller, "peer", addr, "serial", serial,
				"volume", h.ID, "node", ref.Node, "chunks", len(r.GetChunks()), "revision", rev)
			return &metav1.ConfirmReleaseResponse{}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

// requireObserved refuses a caller whose store is not the one its node last registered, or whose
// node is forgotten.
func (s *Service) requireObserved(ctx context.Context, ref domain.ReplicaRef, generation uint64) (int64, error) {
	if _, err := s.refuseForgotten(ctx, ref.Node); err != nil {
		return 0, err
	}
	life, rev, ok, err := s.readLifetime(ctx, ref.Node)
	if err != nil {
		return 0, errStatus(err)
	}
	if !ok || life.LastUUID == nil || *life.LastUUID != ref.DeviceUUID || life.Generation != generation {
		return 0, status.Error(codes.FailedPrecondition, "observed store does not match")
	}
	return rev, nil
}

func parseChunkKey(key string) (volume string, chunk uint32, ok bool) {
	rest, found := strings.CutPrefix(key, chunksPrefix)
	volume, index, split := strings.Cut(rest, "/")
	n, err := strconv.ParseUint(index, 10, 32)
	return volume, uint32(n), found && split && err == nil && domain.ValidID(volume)
}
