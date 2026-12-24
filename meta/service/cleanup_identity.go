package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

const tombstoneCursorMagic = "FLTSCP01"

func (s *Service) deleteIdentityVolume(ctx context.Context, r *metav1.DeleteVolumeRequest) (*metav1.DeleteVolumeResponse, error) {
	if !domain.ValidID(r.GetId()) {
		return nil, errStatus(fmt.Errorf("%w: volume id", domain.ErrInvalid))
	}
	var damaged int64 // the revision of the header that did not parse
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
		e, ok, err := s.kv.GetBounded(ctx, volumeKey(r.GetId()), domain.MaxIdentityHeaderBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !ok {
			if err := s.cleanupOrphanPublicChunks(ctx, r.GetId()); err != nil {
				return nil, errStatus(err)
			}
			if err := s.finishIdentityTombstone(ctx, r.GetId()); err != nil {
				return nil, errStatus(err)
			}
			return nil, errStatus(fmt.Errorf("%w: volume %q", domain.ErrNotFound, r.GetId()))
		}
		// Another deletion may have finished, and the name may have been taken again: not this one's.
		if damaged != 0 && e.Rev != damaged {
			return nil, status.Error(codes.Aborted, "the damaged volume changed")
		}
		h, identity, err := decodeStoredHeader(r.GetId(), e.Value)
		if err != nil {
			// A header that does not parse needs no mark: no move or ISR change can commit
			// against it, and the deletion must still be able to remove it.
			if _, err := s.settleClaim(ctx, r.GetId(), true); err != nil {
				return nil, errStatus(err)
			}
			if err := s.deleteDamagedIdentityVolume(ctx, r.GetId(), e.Rev); err != nil {
				if status.Code(err) == codes.Aborted {
					damaged = e.Rev
					continue
				}
				return nil, errStatus(err)
			}
			return &metav1.DeleteVolumeResponse{}, nil
		}
		if !identity {
			return nil, status.Error(codes.FailedPrecondition, "legacy volume requires identity inventory")
		}
		if isUnpublishedCreating(h.Header) {
			h.ID = r.GetId()
			if err := s.stepUnpublishedRollback(ctx, h.Header, e.Rev); err != nil {
				if status.Code(err) == codes.Aborted {
					continue
				}
				return nil, errStatus(err)
			}
			return &metav1.DeleteVolumeResponse{}, nil
		}
		g, grev, gok, err := s.readGate(ctx, r.GetId())
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			g, grev, err = s.ensureGate(ctx, r.GetId())
			if err != nil {
				return nil, errStatus(err)
			}
		}
		// Also if an older instance, which settles no claim, began this deletion.
		if _, err := s.settleClaim(ctx, r.GetId(), false); err != nil {
			return nil, errStatus(err)
		}
		if h.Deleting {
			if _, rok, rerr := s.kv.GetBounded(ctx, domain.TombstoneRootKey(r.GetId()), domain.MaxTombstoneRootBytes); rerr != nil {
				return nil, errStatus(rerr)
			} else if !rok {
				var opb [16]byte
				if _, err := rand.Read(opb[:]); err != nil {
					return nil, errStatus(err)
				}
				root, err := newIdentityTombstoneRoot(h, hex.EncodeToString(opb[:]), uint64(e.Rev))
				if err != nil {
					return nil, errStatus(err)
				}
				rb, err := domain.EncodeTombstoneRoot(root)
				if err != nil {
					return nil, errStatus(err)
				}
				if _, applied, err := s.kv.TxnRev(ctx,
					[]kv.Cmp{{Key: e.Key, Rev: e.Rev}, {Key: domain.TombstoneRootKey(r.GetId()), Rev: 0}, {Key: identityModeKey(), Rev: modeRev}},
					[]kv.Op{{Key: domain.TombstoneRootKey(r.GetId()), Value: rb}},
				); err != nil {
					return nil, errStatus(err)
				} else if !applied {
					continue
				}
			}
		}
		if !h.Deleting {
			h.Deleting = true
			b, err := domain.EncodeIdentityHeader(h)
			if err != nil {
				return nil, errStatus(err)
			}
			gop, err := bumpGateOp(r.GetId(), g)
			if err != nil {
				return nil, errStatus(err)
			}
			var opb [16]byte
			if _, err := rand.Read(opb[:]); err != nil {
				return nil, errStatus(err)
			}
			root, err := newIdentityTombstoneRoot(h, hex.EncodeToString(opb[:]), uint64(e.Rev))
			if err != nil {
				return nil, errStatus(err)
			}
			rb, err := domain.EncodeTombstoneRoot(root)
			if err != nil {
				return nil, errStatus(err)
			}
			marked, applied, err := s.kv.TxnRev(ctx,
				[]kv.Cmp{
					{Key: e.Key, Rev: e.Rev},
					{Key: domain.TombstoneRootKey(r.GetId()), Rev: 0},
					{Key: replicaGateKey(r.GetId()), Rev: grev},
					{Key: identityModeKey(), Rev: modeRev},
				},
				[]kv.Op{{Key: e.Key, Value: b}, {Key: domain.TombstoneRootKey(r.GetId()), Value: rb}, gop},
			)
			if err != nil {
				return nil, errStatus(err)
			}
			if !applied {
				continue
			}
			e.Rev = marked
			h.Deleting = true
		}
		// A build that lost a race, to a ForgetNode say, goes on from its cursor. It keeps to the header
		// it marked: this loop could find a new volume of the same name.
		err = s.buildIdentityTombstone(ctx, h, e.Rev)
		for attempt := 1; attempt < retries && status.Code(err) == codes.Aborted; attempt++ {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
			err = s.buildIdentityTombstone(ctx, h, e.Rev)
		}
		if err != nil {
			return nil, errStatus(err)
		}
		return &metav1.DeleteVolumeResponse{}, nil
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func newIdentityTombstoneRoot(h domain.IdentityHeader, operation string, headerRev uint64) (domain.TombstoneRoot, error) {
	root, err := domain.NewTombstoneRoot(h.ID, h.FirstEpoch, h.LegacyIncarnation, operation, headerRev)
	if err == nil {
		return root, nil
	}
	if h.FirstEpoch != 0 || h.LegacyIncarnation != "" {
		return domain.TombstoneRoot{}, err
	}
	root = domain.TombstoneRoot{
		Schema: domain.TombstoneSchema, Volume: h.ID, DeletionOperation: operation,
		Phase: domain.TombstoneBuilding, FrozenHeaderRevision: headerRev,
		IdentityState: domain.IdentityStateQuarantined,
	}
	if verr := root.Validate(); verr != nil {
		return domain.TombstoneRoot{}, verr
	}
	return root, nil
}

func (s *Service) buildIdentityTombstone(ctx context.Context, h domain.IdentityHeader, headerRev int64) error {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return err
	}
	rootKey := domain.TombstoneRootKey(h.ID)
	re, rok, err := s.kv.GetBounded(ctx, rootKey, domain.MaxTombstoneRootBytes)
	if err != nil {
		return err
	}
	var root domain.TombstoneRoot
	var rootRev int64
	if !rok {
		return status.Error(codes.Aborted, "tombstone root missing after freeze")
	} else {
		root, err = domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return status.Error(codes.DataLoss, err.Error())
		}
		rootRev = re.Rev
	}
	count, err := h.ChunkCount()
	if err != nil {
		return err
	}
	// The rows leave out forgotten nodes. Each transaction that writes some compares the mark: those
	// written before it are ForgetNode's to clear.
	forgotten, markRev, err := s.readForgotten(ctx)
	if err != nil {
		return err
	}
	for root.Phase == domain.TombstoneBuilding && int(root.SourceCursor) < count {
		i := uint32(root.SourceCursor)
		ce, cok, err := s.kv.GetBounded(ctx, chunkKey(h.ID, i), domain.MaxIdentityChunkBytes)
		if err != nil {
			return err
		}
		if !cok {
			if !h.Creating {
				return status.Errorf(codes.DataLoss, "volume %q: chunk %d missing during tombstone build", h.ID, i)
			}
			if err := domain.AdvanceTombstoneBuild(&root, 0); err != nil {
				return err
			}
			rb, err := domain.EncodeTombstoneRoot(root)
			if err != nil {
				return err
			}
			g, grev, _, err := s.readGate(ctx, h.ID)
			if err != nil {
				return err
			}
			gop, err := bumpGateOp(h.ID, g)
			if err != nil {
				return err
			}
			ok, err := s.kv.Txn(ctx, []kv.Cmp{{Key: volumeKey(h.ID), Rev: headerRev}, {Key: rootKey, Rev: rootRev}, {Key: chunkKey(h.ID, i), Rev: 0}, {Key: replicaGateKey(h.ID), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}}, []kv.Op{{Key: rootKey, Value: rb}, gop})
			if err != nil {
				return err
			}
			if !ok {
				return status.Error(codes.Aborted, "tombstone build conflict")
			}
			re, rok, err = s.kv.GetBounded(ctx, rootKey, domain.MaxTombstoneRootBytes)
			if err != nil || !rok {
				return status.Error(codes.Aborted, "tombstone root missing after freeze")
			}
			root, err = domain.DecodeTombstoneRoot(re.Value)
			if err != nil {
				return status.Error(codes.DataLoss, err.Error())
			}
			rootRev = re.Rev
			continue
		}
		c, err := domain.DecodeIdentityChunk(ce.Value, h.Replicas)
		if err != nil {
			return status.Error(codes.DataLoss, err.Error())
		}
		if unlocatedChunk(ce.Value) {
			root.Quarantine = domain.TombstoneQuarantineUnlocated
		}
		refs := withoutNodes(domain.CopyRefs(c, nil), forgotten)
		charge, err := domain.ChunkCharge(h.ChunkBytes, 1, 1)
		if err != nil {
			return err
		}
		g, grev, _, err := s.readGate(ctx, h.ID)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: headerRev},
			{Key: rootKey, Rev: rootRev},
			{Key: ce.Key, Rev: ce.Rev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
			{Key: forgottenKey, Rev: markRev},
		}
		ops := []kv.Op{gop}
		newRefs := uint64(0)
		for _, ref := range refs {
			rowKey := domain.TombstoneRefKey(h.ID, root.DeletionOperation, ref.Node, ref.DeviceUUID)
			idxKey := domain.TombstoneIndexKey(ref.Node, ref.DeviceUUID, h.ID, root.DeletionOperation)
			re, rok, err := s.kv.GetBounded(ctx, rowKey, domain.MaxTombstoneRefBytes)
			if err != nil {
				return err
			}
			var row domain.TombstoneRefRow
			rowRev := int64(0)
			if rok {
				row, err = domain.DecodeTombstoneRefRow(re.Value)
				if err != nil {
					return status.Error(codes.DataLoss, err.Error())
				}
				rowRev = re.Rev
			} else {
				newRefs++
			}
			if err := domain.AddTombstoneCharge(&row, ref, charge.Bytes, charge.Slots); err != nil {
				return err
			}
			rb, err := domain.EncodeTombstoneRefRow(row)
			if err != nil {
				return err
			}
			ib, err := domain.EncodeTombstoneIndex(domain.TombstoneIndex{Schema: domain.TombstoneRowSchema})
			if err != nil {
				return err
			}
			ie, iok, err := s.kv.GetBounded(ctx, idxKey, domain.MaxTombstoneIndexBytes)
			if err != nil {
				return err
			}
			if rok {
				if !iok {
					return status.Error(codes.DataLoss, "tombstone index missing for existing row")
				}
				cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: rowRev}, kv.Cmp{Key: idxKey, Rev: ie.Rev})
			} else {
				if iok {
					return status.Error(codes.DataLoss, "tombstone index exists without its row")
				}
				cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: 0}, kv.Cmp{Key: idxKey, Rev: 0})
			}
			ops = append(ops, kv.Op{Key: rowKey, Value: rb}, kv.Op{Key: idxKey, Value: ib})
		}
		if err := domain.AdvanceTombstoneBuild(&root, newRefs); err != nil {
			return err
		}
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return err
		}
		ops = append(ops, kv.Op{Key: rootKey, Value: rb})
		if err := kv.CheckTxnBudget(cmps, ops, kv.CleanupTxnMaxBytes); err != nil {
			return status.Error(codes.ResourceExhausted, err.Error())
		}
		rev, applied, err := s.kv.TxnRev(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if !applied {
			return status.Error(codes.Aborted, "tombstone build conflict")
		}
		rootRev = rev
	}
	count64 := uint64(count)
	for root.Phase == domain.TombstoneBuilding && root.SourceCursor >= count64 && int(root.SourceCursor-count64) < len(h.FencedRefs) {
		ref := h.FencedRefs[root.SourceCursor-count64]
		if slices.Contains(forgotten, ref.Node) {
			// No row: the next write of the root saves the cursor.
			if err := domain.AdvanceTombstoneBuild(&root, 0); err != nil {
				return err
			}
			continue
		}
		g, grev, _, err := s.readGate(ctx, h.ID)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(h.ID, g)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(h.ID), Rev: headerRev},
			{Key: rootKey, Rev: rootRev},
			{Key: replicaGateKey(h.ID), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
			{Key: forgottenKey, Rev: markRev},
		}
		ops := []kv.Op{gop}
		newRefs := uint64(0)
		rowKey := domain.TombstoneRefKey(h.ID, root.DeletionOperation, ref.Node, ref.DeviceUUID)
		idxKey := domain.TombstoneIndexKey(ref.Node, ref.DeviceUUID, h.ID, root.DeletionOperation)
		rowE, rok, err := s.kv.GetBounded(ctx, rowKey, domain.MaxTombstoneRefBytes)
		if err != nil {
			return err
		}
		var row domain.TombstoneRefRow
		rowRev := int64(0)
		if rok {
			row, err = domain.DecodeTombstoneRefRow(rowE.Value)
			if err != nil {
				return status.Error(codes.DataLoss, err.Error())
			}
			rowRev = rowE.Rev
		} else {
			newRefs++
		}
		// A fence holder keeps one slot and no bytes (docs/issues/72).
		if err := domain.AddTombstoneCharge(&row, ref, 0, 1); err != nil {
			return err
		}
		rb, err := domain.EncodeTombstoneRefRow(row)
		if err != nil {
			return err
		}
		ib, err := domain.EncodeTombstoneIndex(domain.TombstoneIndex{Schema: domain.TombstoneRowSchema})
		if err != nil {
			return err
		}
		ie, iok, err := s.kv.GetBounded(ctx, idxKey, domain.MaxTombstoneIndexBytes)
		if err != nil {
			return err
		}
		if rok {
			if !iok {
				return status.Error(codes.DataLoss, "tombstone index missing for existing row")
			}
			cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: rowRev}, kv.Cmp{Key: idxKey, Rev: ie.Rev})
		} else {
			if iok {
				return status.Error(codes.DataLoss, "tombstone index exists without its row")
			}
			cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: 0}, kv.Cmp{Key: idxKey, Rev: 0})
		}
		ops = append(ops, kv.Op{Key: rowKey, Value: rb}, kv.Op{Key: idxKey, Value: ib})
		if err := domain.AdvanceTombstoneBuild(&root, newRefs); err != nil {
			return err
		}
		rootB, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return err
		}
		ops = append(ops, kv.Op{Key: rootKey, Value: rootB})
		if err := kv.CheckTxnBudget(cmps, ops, kv.CleanupTxnMaxBytes); err != nil {
			return status.Error(codes.ResourceExhausted, err.Error())
		}
		rev, applied, err := s.kv.TxnRev(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if !applied {
			return status.Error(codes.Aborted, "tombstone build conflict")
		}
		rootRev = rev
	}
	return s.publishIdentityTombstone(ctx, h, headerRev, root, rootRev)
}

func (s *Service) publishIdentityTombstone(ctx context.Context, h domain.IdentityHeader, headerRev int64, root domain.TombstoneRoot, rootRev int64) error {
	if root.Phase != domain.TombstoneBuilding {
		return s.endPublishedDeletion(ctx, h.ID, root)
	}
	if err := domain.PublishTombstone(&root); err != nil {
		return err
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return err
	}
	g, grev, _, err := s.readGate(ctx, h.ID)
	if err != nil {
		return err
	}
	gop, err := bumpGateOp(h.ID, g)
	if err != nil {
		return err
	}
	rb, err := domain.EncodeTombstoneRoot(root)
	if err != nil {
		return err
	}
	ok, err := s.kv.Txn(ctx,
		[]kv.Cmp{{Key: volumeKey(h.ID), Rev: headerRev}, {Key: domain.TombstoneRootKey(h.ID), Rev: rootRev}, {Key: replicaGateKey(h.ID), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}},
		[]kv.Op{{Key: volumeKey(h.ID), Delete: true}, {Key: domain.TombstoneRootKey(h.ID), Value: rb}, gop},
	)
	if err != nil {
		return err
	}
	if !ok {
		return status.Error(codes.Aborted, "tombstone publish conflict")
	}
	return s.endPublishedDeletion(ctx, h.ID, root)
}

// endPublishedDeletion drops the chunk records of a published tombstone's volume, then the tombstone
// itself if no store has a copy to delete: every one that had is on a forgotten node, or
// reclaimIdentityTombstone keeps it.
func (s *Service) endPublishedDeletion(ctx context.Context, id string, root domain.TombstoneRoot) error {
	if err := s.dropDeletedChunks(ctx, id); err != nil {
		return err
	}
	if root.PendingCount != 0 || !domain.TombstoneCleanupAuthority(root) {
		return nil
	}
	return s.reclaimIdentityTombstone(ctx, id)
}

func (s *Service) dropDeletedChunks(ctx context.Context, id string) error {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return err
	}
	after := ""
	for {
		page, err := s.kv.ScanKeys(ctx, chunkPrefix(id), after, createBatchSize)
		if err != nil {
			return err
		}
		if len(page.Entries) == 0 {
			if page.Done {
				return nil
			}
			after = page.Next
			continue
		}
		g, grev, _, err := s.readGate(ctx, id)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(id, g)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{{Key: volumeKey(id), Rev: 0}, {Key: replicaGateKey(id), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}}
		ops := []kv.Op{gop}
		for _, kr := range page.Entries {
			cmps = append(cmps, kv.Cmp(kr))
			ops = append(ops, kv.Op{Key: kr.Key, Delete: true})
		}
		ok, err := s.kv.Txn(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if !ok {
			if _, present, gerr := s.kv.Get(ctx, volumeKey(id)); gerr != nil {
				return gerr
			} else if present {
				return status.Errorf(codes.Aborted, "volume %q reappeared with leftover chunks", id)
			}
			continue
		}
		after = page.Entries[len(page.Entries)-1].Key
		if page.Done && len(page.Entries) < createBatchSize {
			return nil
		}
	}
}

func (s *Service) deleteDamagedIdentityVolume(ctx context.Context, id string, headerRev int64) error {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return err
	}
	g, grev, gok, err := s.readGate(ctx, id)
	if err != nil {
		return err
	}
	if !gok {
		g, grev, err = s.ensureGate(ctx, id)
		if err != nil {
			return err
		}
	}
	rootKey := domain.TombstoneRootKey(id)
	re, rok, err := s.kv.GetBounded(ctx, rootKey, domain.MaxTombstoneRootBytes)
	if err != nil {
		return err
	}
	var root domain.TombstoneRoot
	var rootRev int64
	if !rok {
		var opb [16]byte
		if _, err := rand.Read(opb[:]); err != nil {
			return err
		}
		root, err = newIdentityTombstoneRoot(domain.IdentityHeader{Header: domain.Header{ID: id}}, hex.EncodeToString(opb[:]), uint64(headerRev))
		if err != nil {
			return err
		}
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(id, g)
		if err != nil {
			return err
		}
		marked, applied, err := s.kv.TxnRev(ctx,
			[]kv.Cmp{{Key: volumeKey(id), Rev: headerRev}, {Key: rootKey, Rev: 0}, {Key: replicaGateKey(id), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}},
			[]kv.Op{{Key: rootKey, Value: rb}, gop},
		)
		if err != nil {
			return err
		}
		if !applied {
			return status.Error(codes.Aborted, "damaged header tombstone freeze")
		}
		rootRev = marked
	} else {
		root, err = domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return status.Error(codes.DataLoss, err.Error())
		}
		rootRev = re.Rev
	}
	entries, err := s.kv.List(ctx, chunkPrefix(id))
	if err != nil {
		return err
	}
	charge, err := domain.ChunkCharge(1, 1, 1)
	if err != nil {
		return err
	}
	forgotten, markRev, err := s.readForgotten(ctx)
	if err != nil {
		return err
	}
	// The header's chunk count is lost: that no record is missing shows only up to the last one found.
	if len(entries) == 0 {
		root.Quarantine = domain.TombstoneQuarantineUnlocated
	}
	for i, ce := range entries {
		if ce.Key != chunkKey(id, uint32(i)) || unlocatedChunk(ce.Value) {
			root.Quarantine = domain.TombstoneQuarantineUnlocated
		}
	}
	for i, ce := range entries {
		if uint64(i) < root.SourceCursor {
			continue
		}
		c, err := domain.DecodeIdentityChunk(ce.Value, 5)
		if err != nil {
			return status.Error(codes.DataLoss, err.Error())
		}
		refs := withoutNodes(domain.CopyRefs(c, nil), forgotten)
		g, grev, _, err = s.readGate(ctx, id)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(id, g)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{
			{Key: volumeKey(id), Rev: headerRev},
			{Key: rootKey, Rev: rootRev},
			{Key: ce.Key, Rev: ce.Rev},
			{Key: replicaGateKey(id), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
			{Key: forgottenKey, Rev: markRev},
		}
		ops := []kv.Op{gop}
		newRefs := uint64(0)
		for _, ref := range refs {
			rowKey := domain.TombstoneRefKey(id, root.DeletionOperation, ref.Node, ref.DeviceUUID)
			idxKey := domain.TombstoneIndexKey(ref.Node, ref.DeviceUUID, id, root.DeletionOperation)
			rowE, rowOK, err := s.kv.GetBounded(ctx, rowKey, domain.MaxTombstoneRefBytes)
			if err != nil {
				return err
			}
			var row domain.TombstoneRefRow
			rowRev := int64(0)
			if rowOK {
				row, err = domain.DecodeTombstoneRefRow(rowE.Value)
				if err != nil {
					return status.Error(codes.DataLoss, err.Error())
				}
				rowRev = rowE.Rev
			} else {
				newRefs++
			}
			if err := domain.AddTombstoneCharge(&row, ref, charge.Bytes, charge.Slots); err != nil {
				return err
			}
			rb, err := domain.EncodeTombstoneRefRow(row)
			if err != nil {
				return err
			}
			ib, err := domain.EncodeTombstoneIndex(domain.TombstoneIndex{Schema: domain.TombstoneRowSchema})
			if err != nil {
				return err
			}
			ie, iok, err := s.kv.GetBounded(ctx, idxKey, domain.MaxTombstoneIndexBytes)
			if err != nil {
				return err
			}
			if rowOK {
				if !iok {
					return status.Error(codes.DataLoss, "tombstone index missing for existing row")
				}
				cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: rowRev}, kv.Cmp{Key: idxKey, Rev: ie.Rev})
			} else {
				if iok {
					return status.Error(codes.DataLoss, "tombstone index exists without its row")
				}
				cmps = append(cmps, kv.Cmp{Key: rowKey, Rev: 0}, kv.Cmp{Key: idxKey, Rev: 0})
			}
			ops = append(ops, kv.Op{Key: rowKey, Value: rb}, kv.Op{Key: idxKey, Value: ib})
		}
		if err := domain.AdvanceTombstoneBuild(&root, newRefs); err != nil {
			return err
		}
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return err
		}
		ops = append(ops, kv.Op{Key: rootKey, Value: rb})
		rev, applied, err := s.kv.TxnRev(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if !applied {
			return status.Error(codes.Aborted, "tombstone build conflict")
		}
		rootRev = rev
	}
	if err := domain.PublishTombstone(&root); err != nil {
		return err
	}
	g, grev, _, err = s.readGate(ctx, id)
	if err != nil {
		return err
	}
	gop, err := bumpGateOp(id, g)
	if err != nil {
		return err
	}
	rb, err := domain.EncodeTombstoneRoot(root)
	if err != nil {
		return err
	}
	ok, err := s.kv.Txn(ctx,
		[]kv.Cmp{{Key: volumeKey(id), Rev: headerRev}, {Key: rootKey, Rev: rootRev}, {Key: replicaGateKey(id), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}},
		[]kv.Op{{Key: volumeKey(id), Delete: true}, {Key: rootKey, Value: rb}, gop},
	)
	if err != nil {
		return err
	}
	if !ok {
		return status.Error(codes.Aborted, "tombstone publish conflict")
	}
	return s.endPublishedDeletion(ctx, id, root)
}

func (s *Service) finishIdentityTombstone(ctx context.Context, id string) error {
	e, ok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(id), domain.MaxTombstoneRootBytes)
	if err != nil || !ok {
		return err
	}
	root, err := domain.DecodeTombstoneRoot(e.Value)
	if err != nil {
		return err
	}
	if root.Phase != domain.TombstoneBuilding {
		return s.endPublishedDeletion(ctx, id, root)
	}
	he, hok, err := s.kv.GetBounded(ctx, volumeKey(id), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return err
	}
	if !hok {
		return nil
	}
	h, err := domain.DecodeIdentityHeader(he.Value)
	if err != nil {
		return err
	}
	return s.buildIdentityTombstone(ctx, h, he.Rev)
}

func (s *Service) listIdentityTombstones(ctx context.Context, r *metav1.ListTombstonesRequest) (*metav1.ListTombstonesResponse, error) {
	ref, err := refFromPB(r.GetRef())
	if err != nil {
		if r.GetNode() != "" {
			return nil, status.Error(codes.FailedPrecondition, "legacy node-only tombstone list is refused")
		}
		return nil, errStatus(err)
	}
	if r.GetNode() != "" && r.GetNode() != ref.Node {
		return nil, errStatus(fmt.Errorf("%w: node must equal ref.node", domain.ErrInvalid))
	}
	limit := r.GetLimit()
	if limit == 0 {
		limit = 32
	}
	if limit < 1 || limit > 32 {
		return nil, errStatus(fmt.Errorf("%w: tombstone list limit", domain.ErrInvalid))
	}
	if len(r.GetCursor()) > 1024 {
		return nil, errStatus(fmt.Errorf("%w: cursor", domain.ErrInvalid))
	}
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, err
	}
	caller, authenticated := callerOf(ctx)
	admin := authenticated && caller.Admin != ""
	life, _, lifeOK, err := s.readLifetime(ctx, ref.Node)
	if err != nil {
		return nil, errStatus(err)
	}
	gen := r.GetObservedStoreGeneration()
	if !admin {
		if !lifeOK || life.LastUUID == nil || *life.LastUUID != ref.DeviceUUID || life.Generation != gen {
			return nil, status.Error(codes.FailedPrecondition, "observed store does not match")
		}
		if _, err := s.refuseForgotten(ctx, ref.Node); err != nil {
			return nil, err
		}
	}
	after := ""
	if len(r.GetCursor()) > 0 {
		after, err = s.verifyTombstoneCursor(r.GetCursor(), caller, ref, gen)
		if err != nil {
			return nil, errStatus(err)
		}
	}
	page, err := s.kv.ScanKeys(ctx, domain.TombstoneIndexPrefix(ref.Node, ref.DeviceUUID), after, int(limit))
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.ListTombstonesResponse{}
	var last string
	stopped := false
	cmps := []kv.Cmp{{Key: identityModeKey(), Rev: modeRev}}
	ne, nok, err := s.kv.Get(ctx, nodeKey(ref.Node))
	if err != nil {
		return nil, errStatus(err)
	}
	if nok {
		cmps = append(cmps, kv.Cmp{Key: nodeKey(ref.Node), Rev: ne.Rev})
	}
	for _, kr := range page.Entries {
		volume, op, ok := parseTombstoneIndexKey(kr.Key, ref)
		if !ok {
			last = kr.Key
			continue
		}
		re, rok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(volume), domain.MaxTombstoneRootBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !rok {
			last = kr.Key
			continue
		}
		root, err := domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if !domain.TombstoneCleanupAuthority(root) || root.DeletionOperation != op {
			last = kr.Key
			continue
		}
		rowE, rowOK, err := s.kv.GetBounded(ctx, domain.TombstoneRefKey(volume, op, ref.Node, ref.DeviceUUID), domain.MaxTombstoneRefBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !rowOK {
			last = kr.Key
			continue
		}
		row, err := domain.DecodeTombstoneRefRow(rowE.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if row.State != domain.RefPending {
			last = kr.Key
			continue
		}
		item := &metav1.Tombstone{
			Volume:            volume,
			Ref:               refPB(ref),
			ChargedBytes:      row.Bytes,
			ChargedSlots:      row.Slots,
			FirstEpoch:        root.FirstEpoch,
			RootRevision:      re.Rev,
			RefRevision:       rowE.Rev,
			PendingRef:        true,
			DeletionOperation: mustHex(op),
			LegacyIncarnation: uuidBytes(root.LegacyIncarnation),
		}
		out.Tombstones = append(out.Tombstones, item)
		if proto.Size(out)+1024 > 32<<10 {
			out.Tombstones = out.Tombstones[:len(out.Tombstones)-1]
			stopped = true
			break
		}
		cmps = append(cmps, kv.Cmp{Key: re.Key, Rev: re.Rev}, kv.Cmp{Key: rowE.Key, Rev: rowE.Rev})
		last = kr.Key
	}
	ok, err := s.kv.Check(ctx, cmps)
	if err != nil {
		return nil, errStatus(err)
	}
	if !ok {
		return nil, status.Error(codes.Aborted, "tombstone list raced a mutation")
	}
	if last != "" && (!page.Done || stopped) {
		cur, err := s.signTombstoneCursor(caller, ref, gen, last)
		if err != nil {
			return nil, errStatus(err)
		}
		out.NextCursor = cur
		out.Complete = false
	} else if stopped {
		out.Complete = false
	} else {
		out.Complete = page.Done
	}
	if proto.Size(out) > 32<<10 {
		return nil, status.Error(codes.ResourceExhausted, "tombstone list exceeds bound")
	}
	return out, nil
}

func parseTombstoneIndexKey(key string, ref domain.ReplicaRef) (volume, op string, ok bool) {
	prefix := domain.TombstoneIndexPrefix(ref.Node, ref.DeviceUUID)
	if len(key) <= len(prefix) {
		return "", "", false
	}
	rest := key[len(prefix):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' {
			return rest[:i], rest[i+1:], true
		}
	}
	return "", "", false
}

func mustHex(op string) []byte {
	b, _ := hex.DecodeString(op)
	return b
}

func (s *Service) signTombstoneCursor(caller interface{ String() string }, ref domain.ReplicaRef, gen uint64, after string) ([]byte, error) {
	if len(s.opts.TokenKey) == 0 {
		return nil, fmt.Errorf("%w: cursor signer unavailable", domain.ErrPrecondition)
	}
	sum := sha256.Sum256([]byte(caller.String()))
	buf := append([]byte(tombstoneCursorMagic), sum[:]...)
	buf = append(buf, byte(len(ref.Node)))
	buf = append(buf, ref.Node...)
	uuid, err := domain.StoreUUIDBytes(ref.DeviceUUID)
	if err != nil {
		return nil, err
	}
	buf = append(buf, uuid[:]...)
	var u64 [8]byte
	binary.LittleEndian.PutUint64(u64[:], gen)
	buf = append(buf, u64[:]...)
	binary.LittleEndian.PutUint16(u64[:2], uint16(len(after)))
	buf = append(buf, u64[:2]...)
	buf = append(buf, after...)
	sig := ed25519.Sign(s.opts.TokenKey, buf)
	return append(buf, sig...), nil
}

func (s *Service) verifyTombstoneCursor(cur []byte, caller interface{ String() string }, ref domain.ReplicaRef, gen uint64) (string, error) {
	if len(s.opts.TokenKey) == 0 || len(cur) < 8+32+1+16+8+2+64 || string(cur[:8]) != tombstoneCursorMagic {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	body, sig := cur[:len(cur)-64], cur[len(cur)-64:]
	if !ed25519.Verify(s.tokenPublic(), body, sig) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	sum := sha256.Sum256([]byte(caller.String()))
	if string(body[8:40]) != string(sum[:]) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	off := 40
	if off >= len(body) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	nlen := int(body[off])
	off++
	if off+nlen+16+8+2 > len(body) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	if string(body[off:off+nlen]) != ref.Node {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	off += nlen
	uuid, err := domain.StoreUUIDBytes(ref.DeviceUUID)
	if err != nil || string(body[off:off+16]) != string(uuid[:]) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	off += 16
	if binary.LittleEndian.Uint64(body[off:off+8]) != gen {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	off += 8
	alen := int(binary.LittleEndian.Uint16(body[off : off+2]))
	off += 2
	if off+alen != len(body) {
		return "", fmt.Errorf("%w: cursor", domain.ErrInvalid)
	}
	return string(body[off:]), nil
}

func (s *Service) confirmIdentityDeletion(ctx context.Context, r *metav1.ConfirmDeletionRequest) (*metav1.ConfirmDeletionResponse, error) {
	ref, err := refFromPB(r.GetRef())
	if err != nil {
		if r.GetNode() != "" {
			return nil, status.Error(codes.FailedPrecondition, "legacy node-only deletion confirmation is refused")
		}
		return nil, errStatus(err)
	}
	if r.GetNode() != "" && r.GetNode() != ref.Node {
		return nil, errStatus(fmt.Errorf("%w: node must equal ref.node", domain.ErrInvalid))
	}
	op, err := operationHex(r.GetDeletionOperation())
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
		life, lifeRev, lifeOK, err := s.readLifetime(ctx, ref.Node)
		if err != nil {
			return nil, errStatus(err)
		}
		if !lifeOK || life.LastUUID == nil || *life.LastUUID != ref.DeviceUUID || life.Generation != r.GetObservedStoreGeneration() {
			return nil, status.Error(codes.FailedPrecondition, "observed store does not match")
		}
		if caller, ok := callerOf(ctx); !ok || caller.Admin == "" {
			if _, err := s.refuseForgotten(ctx, ref.Node); err != nil {
				return nil, err
			}
		}
		re, rok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(r.GetVolume()), domain.MaxTombstoneRootBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !rok {
			return &metav1.ConfirmDeletionResponse{}, nil
		}
		root, err := domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if !domain.TombstoneCleanupAuthority(root) {
			return nil, status.Error(codes.FailedPrecondition, "tombstone authorizes no cleanup")
		}
		if root.DeletionOperation != op || root.FirstEpoch != r.GetFirstEpoch() || root.LegacyIncarnation != lid {
			return nil, status.Error(codes.Aborted, "tombstone incarnation")
		}
		rowKey := domain.TombstoneRefKey(r.GetVolume(), op, ref.Node, ref.DeviceUUID)
		rowE, rowOK, err := s.kv.GetBounded(ctx, rowKey, domain.MaxTombstoneRefBytes)
		if err != nil {
			return nil, errStatus(err)
		}
		if !rowOK {
			return nil, status.Error(codes.Aborted, "tombstone row missing")
		}
		row, err := domain.DecodeTombstoneRefRow(rowE.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, err.Error())
		}
		if row.State == domain.RefConfirmed {
			return &metav1.ConfirmDeletionResponse{}, nil
		}
		if re.Rev != r.GetExpectedRootRevision() {
			return nil, status.Error(codes.Aborted, "tombstone root revision")
		}
		if rowE.Rev != r.GetExpectedRefRevision() {
			return nil, status.Error(codes.Aborted, "tombstone row revision")
		}
		already, err := domain.ConfirmTombstoneRef(&root, &row)
		if err != nil {
			return nil, errStatus(err)
		}
		if already {
			return &metav1.ConfirmDeletionResponse{}, nil
		}
		g, grev, _, err := s.readGate(ctx, r.GetVolume())
		if err != nil {
			return nil, errStatus(err)
		}
		gop, err := bumpGateOp(r.GetVolume(), g)
		if err != nil {
			return nil, errStatus(err)
		}
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return nil, errStatus(err)
		}
		rowB, err := domain.EncodeTombstoneRefRow(row)
		if err != nil {
			return nil, errStatus(err)
		}
		ne, nok, err := s.kv.Get(ctx, nodeKey(ref.Node))
		if err != nil {
			return nil, errStatus(err)
		}
		if !nok {
			return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, ref.Node))
		}
		var ledgerCmp []kv.Cmp
		var ledgerOp []kv.Op
		if c := row.Charge(); c != (domain.Charge{}) {
			if ledgerCmp, ledgerOp, err = s.releaseCharge(ctx, ref.Node, c); err != nil {
				return nil, errStatus(err)
			}
		}
		ok, err := s.kv.Txn(ctx,
			append([]kv.Cmp{
				{Key: re.Key, Rev: re.Rev},
				{Key: rowKey, Rev: rowE.Rev},
				{Key: nodeKey(ref.Node), Rev: ne.Rev},
				{Key: storeLifetimeKey(ref.Node), Rev: lifeRev},
				{Key: replicaGateKey(r.GetVolume()), Rev: grev},
				{Key: identityModeKey(), Rev: modeRev},
			}, ledgerCmp...),
			append([]kv.Op{{Key: re.Key, Value: rb}, {Key: rowKey, Value: rowB}, gop}, ledgerOp...),
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok {
			logConfirmation(ctx, r.GetVolume(), ref.Node, nil, re.Rev)
			if root.PendingCount == 0 {
				if err := s.reclaimIdentityTombstone(ctx, r.GetVolume()); err != nil {
					return nil, errStatus(err)
				}
			}
			return &metav1.ConfirmDeletionResponse{}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

// unlocatedCopies reports whether copies of a tombstone's volume may be on stores it does not name.
// The builders mark such a root. One written before they did is known by what enrollment recorded of
// the volume's chunks, or, for a damaged volume, by having no row: whether it had any is not known.
func (s *Service) unlocatedCopies(ctx context.Context, root domain.TombstoneRoot) (bool, error) {
	if root.Quarantine != "" || root.IdentityState == domain.IdentityStateQuarantined && root.RefCount == 0 {
		return true, nil
	}
	for after := ""; ; {
		page, err := s.kv.ScanKeys(ctx, prefix+"store-quarantine/", after, kv.ScanKeysMaxLimit)
		if err != nil {
			return false, err
		}
		var keys []string
		for _, kr := range page.Entries {
			keys = append(keys, kr.Key)
		}
		if len(keys) > 0 {
			records, err := s.kv.ReadSet(ctx, keys)
			if err != nil {
				return false, err
			}
			for _, rec := range records {
				if !rec.Found {
					continue
				}
				if unlocated, err := s.unlocatedByRecord(ctx, root, rec.Entry); err != nil || unlocated {
					return unlocated, err
				}
			}
		}
		if page.Done || len(keys) == 0 {
			return false, nil
		}
		after = keys[len(keys)-1]
	}
}

// unlocatedByRecord reports whether a quarantine record of enrollment says that a chunk of the
// tombstone's volume has copies on stores not known.
func (s *Service) unlocatedByRecord(ctx context.Context, root domain.TombstoneRoot, e kv.Entry) (bool, error) {
	var q struct {
		SourceKey      string `json:"source_key"`
		SourceRevision uint64 `json:"source_revision"`
	}
	if err := json.Unmarshal(e.Value, &q); err != nil {
		return false, status.Error(codes.DataLoss, "quarantine record")
	}
	if !strings.HasPrefix(q.SourceKey, chunkPrefix(root.Volume)) {
		return false, nil
	}
	// A first epoch is the revision of the claim that created the volume, and its chunks are written
	// after it: this chunk was an earlier volume's of the same name. A record without a revision counts.
	if q.SourceRevision != 0 && root.FirstEpoch > q.SourceRevision {
		return false, nil
	}
	op, hash, _ := strings.Cut(strings.TrimPrefix(e.Key, prefix+"store-quarantine/"), "/")
	ce, ok, err := s.kv.GetBounded(ctx, conversionKey(op, hash), maxConversionRecordBytes)
	if err != nil {
		return false, err
	}
	var conv conversionRecord
	if ok && json.Unmarshal(ce.Value, &conv) == nil && conv.Resolution == "EXACT" {
		return false, nil // corrected since
	}
	src, ok, err := s.kv.GetBounded(ctx, quarantineSrcKey(op, hash), domain.MaxIdentityChunkBytes)
	if err != nil {
		return false, err
	}
	c, err := domain.DecodeIdentityChunk(src.Value, 5)
	return !ok || err != nil || len(c.ReplicaRefs) == 0, nil // else quarantined with its stores known
}

// reclaimIdentityTombstone removes a drained tombstone, which frees its volume's id, unless copies
// of the volume may be left on stores that it does not name.
func (s *Service) reclaimIdentityTombstone(ctx context.Context, id string) error {
	for step := 0; step < 4096; step++ {
		if step > 0 {
			if err := backoff(ctx, min(step, retries-1)); err != nil {
				return err
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return err
		}
		re, rok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(id), domain.MaxTombstoneRootBytes)
		if err != nil || !rok {
			return err
		}
		root, err := domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return status.Error(codes.DataLoss, err.Error())
		}
		if root.Phase != domain.TombstoneDrained && root.Phase != domain.TombstoneReclaiming {
			return nil
		}
		if root.Phase == domain.TombstoneDrained {
			unlocated, err := s.unlocatedCopies(ctx, root)
			if err != nil {
				return err
			}
			if unlocated {
				slog.Warn("tombstone kept, and its volume's id: stores that it does not name may have copies", "volume", id)
				return nil
			}
		}
		root.Phase = domain.TombstoneReclaiming
		page, err := s.kv.ScanKeys(ctx, prefix+"tombstone-refs/"+id+"/"+root.DeletionOperation+"/", "", 32)
		if err != nil {
			return err
		}
		g, grev, _, err := s.readGate(ctx, id)
		if err != nil {
			return err
		}
		gop, err := bumpGateOp(id, g)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{{Key: re.Key, Rev: re.Rev}, {Key: replicaGateKey(id), Rev: grev}, {Key: identityModeKey(), Rev: modeRev}}
		ops := []kv.Op{gop}
		for _, kr := range page.Entries {
			rowE, rowOK, err := s.kv.GetBounded(ctx, kr.Key, domain.MaxTombstoneRefBytes)
			if err != nil {
				return err
			}
			if !rowOK {
				continue
			}
			row, err := domain.DecodeTombstoneRefRow(rowE.Value)
			if err != nil {
				return status.Error(codes.DataLoss, err.Error())
			}
			idxKey := domain.TombstoneIndexKey(row.Ref.Node, row.Ref.DeviceUUID, id, root.DeletionOperation)
			ie, iok, err := s.kv.GetBounded(ctx, idxKey, domain.MaxTombstoneIndexBytes)
			if err != nil {
				return err
			}
			cmps = append(cmps, kv.Cmp{Key: rowE.Key, Rev: rowE.Rev})
			ops = append(ops, kv.Op{Key: rowE.Key, Delete: true})
			if iok {
				cmps = append(cmps, kv.Cmp{Key: idxKey, Rev: ie.Rev})
				ops = append(ops, kv.Op{Key: idxKey, Delete: true})
			}
		}
		if page.Done && len(page.Entries) == 0 {
			ops = append(ops, kv.Op{Key: re.Key, Delete: true})
		} else {
			rb, err := domain.EncodeTombstoneRoot(root)
			if err != nil {
				return err
			}
			ops = append(ops, kv.Op{Key: re.Key, Value: rb})
		}
		ok, err := s.kv.Txn(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if page.Done && len(page.Entries) == 0 {
			return nil
		}
	}
	return status.Error(codes.Aborted, "too much contention")
}
