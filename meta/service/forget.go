package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// forgottenKey is the mark of the nodes gone for good (docs/issues/13, S19): one key, so that one
// compare covers every node a call touches. ForgetNode alone writes it, bumping the placement gate
// with it: a transaction that compares the gate, read before the mark, needs no compare of the mark.
const forgottenKey = prefix + "forgotten"

type forgottenRecord struct {
	Nodes []string `json:"nodes"` // sorted; never shrinks
}

// readForgotten returns the forgotten nodes and the mark's revision, 0 before the first.
func (s *Service) readForgotten(ctx context.Context) ([]string, int64, error) {
	e, ok, err := s.kv.Get(ctx, forgottenKey)
	if err != nil || !ok {
		return nil, 0, errStatus(err)
	}
	var rec forgottenRecord
	if err := json.Unmarshal(e.Value, &rec); err != nil {
		return nil, 0, status.Errorf(codes.DataLoss, "forgotten nodes: %v", err)
	}
	return rec.Nodes, e.Rev, nil
}

// refuseForgotten refuses a call for a forgotten node, and returns the mark's revision.
func (s *Service) refuseForgotten(ctx context.Context, node string) (int64, error) {
	forgotten, rev, err := s.readForgotten(ctx)
	if err != nil {
		return 0, err
	}
	if slices.Contains(forgotten, node) {
		return 0, status.Errorf(codes.FailedPrecondition, "node %q is forgotten", node)
	}
	return rev, nil
}

func withoutNodes(refs []domain.ReplicaRef, nodes []string) []domain.ReplicaRef {
	return slices.DeleteFunc(refs, func(r domain.ReplicaRef) bool { return slices.Contains(nodes, r.Node) })
}

// ForgetNode marks a failed node that is not alive as gone for good, then clears what waits for it.
// Nothing that names it is written after the mark, so each step works from what it lists, and a run
// that fails halfway is finished by the next. A volume being deleted is left to its tombstone.
func (s *Service) ForgetNode(ctx context.Context, r *metav1.ForgetNodeRequest) (*metav1.ForgetNodeResponse, error) {
	node := r.GetNode()
	if !domain.ValidID(node) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, node))
	}
	return s.forgetNode(ctx, node, "", nil)
}

func (s *Service) forgetNode(ctx context.Context, node, reason string, expectedState *uint64) (*metav1.ForgetNodeResponse, error) {
	drained, err := s.markForgotten(ctx, node, reason, expectedState)
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.ForgetNodeResponse{}
	if out.Releases, err = s.clearReleases(ctx, node); err != nil {
		return nil, errStatus(err)
	}
	if out.FenceHolds, out.Pending, err = s.clearFenceHolds(ctx, node, drained); err != nil {
		return nil, errStatus(err)
	}
	if out.Tombstones, err = s.clearTombstones(ctx, node); err != nil {
		return nil, errStatus(err)
	}
	caller, addr, serial := callerFields(ctx)
	slog.Info("node forgotten", "caller", caller, "peer", addr, "serial", serial, "node", node, "reason", reason,
		"releases", out.Releases, "fence_holds", out.FenceHolds, "tombstones", out.Tombstones, "pending", out.Pending)
	return out, nil
}

// markForgotten writes the mark, and the drain marker unless the node has one: that keeps its
// generation, so a running drain goes on. It returns the drain marker's revision. A node that has the
// mark needs no state: that finishes a run begun before there were states, too.
func (s *Service) markForgotten(ctx context.Context, node, reason string, expectedState *uint64) (int64, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return 0, err
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return 0, err
		}
		gateRev, err := s.readPlacementGate(ctx)
		if err != nil {
			return 0, err
		}
		// The gate covers it: a registration that changes something bumps that.
		ne, registered, err := s.kv.Get(ctx, nodeKey(node))
		if err != nil {
			return 0, err
		}
		if !registered {
			return 0, fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, node)
		}
		forgotten, markRev, err := s.readForgotten(ctx)
		if err != nil {
			return 0, err
		}
		draining, drainRev, err := s.drainMarkerPresent(ctx, node)
		if err != nil {
			return 0, err
		}
		st, err := s.readNodeState(ctx, node)
		if err != nil {
			return 0, err
		}
		if expectedState != nil {
			if err := checkStateRevision(node, st, *expectedState); err != nil {
				return 0, err
			}
		}
		marked := slices.Contains(forgotten, node)
		if marked && draining {
			return drainRev, nil
		}
		cmps := []kv.Cmp{
			{Key: forgottenKey, Rev: markRev},
			{Key: drainKey(node), Rev: drainRev},
			{Key: placementGateKey, Rev: gateRev},
			{Key: identityModeKey(), Rev: modeRev},
		}
		ops := []kv.Op{bumpPlacementGateOp()}
		key, value := drainKey(node), []byte("1")
		if !draining {
			ops = append(ops, kv.Op{Key: key, Value: value})
		}
		if !marked {
			if err := s.checkForgettable(ctx, node, ne, st); err != nil {
				return 0, err
			}
			cmps = append(cmps, kv.Cmp{Key: nodeStateKey(node), Rev: st.rev}, kv.Cmp{Key: aliveKey(node)})
			nodes := append(slices.Clone(forgotten), node)
			slices.Sort(nodes)
			b, err := json.Marshal(forgottenRecord{Nodes: nodes})
			if err != nil {
				return 0, err
			}
			key, value = forgottenKey, b
			ops = append(ops, kv.Op{Key: key, Value: value})
		}
		rev, ok, err := s.txnOf(ctx, key, value, cmps, ops)
		// The mark is for good: it is logged here, whatever becomes of the rest of the run.
		if !marked && (ok || err != nil) {
			caller, addr, serial := callerFields(ctx)
			attrs := []any{"caller", caller, "peer", addr, "serial", serial, "node", node, "reason", reason, "state_revision", st.rev}
			if err != nil {
				slog.Warn("node may be marked forgotten: the store did not confirm it", append(attrs, "err", err)...)
			} else {
				slog.Info("node marked forgotten", append(attrs, "revision", rev)...)
			}
		}
		if err != nil {
			return 0, err
		}
		if ok && draining {
			return drainRev, nil
		}
		if ok {
			// Not rev: another run may have written the same mark, after a drain wrote the marker.
			_, drainRev, err = s.drainMarkerPresent(ctx, node)
			return drainRev, err
		}
	}
	return 0, status.Error(codes.Aborted, "too much contention")
}

// checkForgettable refuses a node that has not failed, or that is alive (docs/issues/45, S4).
func (s *Service) checkForgettable(ctx context.Context, node string, record kv.Entry, st storedState) error {
	if err := s.checkDataNode(ctx, node, record, true); err != nil {
		return err
	}
	if st.err != nil {
		return unreadableState(node)
	}
	if st.State != domain.NodeFailed {
		return status.Errorf(codes.FailedPrecondition, "node %q is not failed", node)
	}
	if _, alive, err := s.kv.Get(ctx, aliveKey(node)); err != nil {
		return err
	} else if alive {
		return status.Errorf(codes.FailedPrecondition, "node %q is alive", node)
	}
	return nil
}

// clearReleases takes the node's stores out of every chunk's releases.
func (s *Service) clearReleases(ctx context.Context, node string) (uint32, error) {
	var cleared uint32
	for after := ""; ; {
		page, err := s.kv.ScanKeys(ctx, chunksPrefix, after, maxReleaseBatch)
		if err != nil {
			return 0, err
		}
		if len(page.Entries) == 0 {
			return cleared, nil
		}
		after = page.Entries[len(page.Entries)-1].Key
		keys := make([]string, len(page.Entries))
		for i, e := range page.Entries {
			keys[i] = e.Key
		}
		records, err := s.kv.ReadSet(ctx, keys)
		if err != nil {
			return 0, err
		}
		// A page's chunks are sorted by volume: one transaction for each volume.
		var volume string
		var batch []string
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			n, err := s.clearVolumeReleases(ctx, node, volume, batch)
			cleared += n
			batch = nil
			return err
		}
		for _, rec := range records {
			id, _, ok := parseChunkKey(rec.Entry.Key)
			if !ok || !rec.Found {
				continue
			}
			c, err := domain.DecodeIdentityChunk(rec.Entry.Value, 5)
			if err != nil {
				slog.Warn("forgetting a node: chunk record does not parse, skipped", "node", node, "key", rec.Entry.Key, "err", err)
				continue
			}
			if !domain.Forget(&c, node) {
				continue
			}
			if id != volume {
				if err := flush(); err != nil {
					return 0, err
				}
				volume = id
			}
			batch = append(batch, rec.Entry.Key)
		}
		if err := flush(); err != nil {
			return 0, err
		}
		if page.Done {
			return cleared, nil
		}
	}
}

func (s *Service) clearVolumeReleases(ctx context.Context, node, volume string, keys []string) (uint32, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return 0, err
			}
		}
		h, cmps, ops, err := s.forgetIn(ctx, node, volume)
		if err != nil || h == nil {
			return 0, err
		}
		records, err := s.kv.ReadSet(ctx, keys)
		if err != nil {
			return 0, err
		}
		var cleared uint32
		for _, rec := range records {
			if !rec.Found {
				continue
			}
			c, err := domain.DecodeIdentityChunk(rec.Entry.Value, 5)
			if err != nil {
				return 0, status.Error(codes.DataLoss, err.Error())
			}
			before := len(c.ReleasedRefs)
			if !domain.Forget(&c, node) {
				continue
			}
			cleared += uint32(before - len(c.ReleasedRefs))
			b, err := domain.EncodeIdentityChunk(c)
			if err != nil {
				return 0, err
			}
			cmps = append(cmps, kv.Cmp{Key: rec.Entry.Key, Rev: rec.Entry.Rev})
			ops = append(ops, kv.Op{Key: rec.Entry.Key, Value: b})
		}
		if cleared == 0 {
			return 0, nil
		}
		if err := kv.CheckTxnBudget(cmps, ops, kv.IdentityTxnMaxBytes); err != nil {
			return 0, status.Error(codes.ResourceExhausted, err.Error())
		}
		ok, err := s.kv.Txn(ctx, cmps, ops)
		if err != nil {
			return 0, err
		}
		if ok {
			return cleared, nil
		}
	}
	return 0, status.Error(codes.Aborted, "too much contention")
}

// forgetIn reads what a clearing of the volume's records compares and bumps. The header is nil if
// there is nothing to clear: no volume, one being created, one being deleted (its tombstone leaves
// the node out), or a header that does not parse, which only a deletion can end.
func (s *Service) forgetIn(ctx context.Context, node, volume string) (*domain.IdentityHeader, []kv.Cmp, []kv.Op, error) {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(volume), domain.MaxIdentityHeaderBytes)
	if err != nil || !ok {
		return nil, nil, nil, err
	}
	h, identity, err := decodeStoredHeader(volume, e.Value)
	if err != nil {
		slog.Warn("forgetting a node: volume header does not parse, skipped", "node", node, "volume", volume, "err", err)
		return nil, nil, nil, nil
	}
	if !identity || h.Creating || h.Deleting {
		return nil, nil, nil, nil
	}
	g, grev, ok, err := s.readGate(ctx, volume)
	if err != nil {
		return nil, nil, nil, err
	}
	if !ok {
		return nil, nil, nil, status.Errorf(codes.FailedPrecondition, "volume %q: replica gate missing", volume)
	}
	gop, err := bumpGateOp(volume, g)
	if err != nil {
		return nil, nil, nil, err
	}
	return &h, []kv.Cmp{
		{Key: e.Key, Rev: e.Rev},
		{Key: replicaGateKey(volume), Rev: grev},
		{Key: identityModeKey(), Rev: modeRev},
	}, []kv.Op{gop}, nil
}

// clearFenceHolds takes the node's stores out of every volume's fence holders. It also returns the
// volumes being created that were admitted before the drain marker, as CheckDrain counts them:
// their placement may name the node.
func (s *Service) clearFenceHolds(ctx context.Context, node string, drained int64) (uint32, []string, error) {
	entries, err := s.kv.List(ctx, prefix+"volumes/")
	if err != nil {
		return 0, nil, err
	}
	var cleared uint32
	var pending []string
	for _, e := range entries {
		id := strings.TrimPrefix(e.Key, prefix+"volumes/")
		h, _, err := decodeStoredHeader(id, e.Value)
		if err != nil {
			slog.Warn("forgetting a node: volume header does not parse, skipped", "node", node, "volume", id, "err", err)
			continue
		}
		if h.Creating && !h.Deleting && h.AdmissionGeneration < drained {
			pending = append(pending, id)
		}
		if len(withoutNodes(slices.Clone(h.FencedRefs), []string{node})) == len(h.FencedRefs) {
			continue
		}
		n, err := s.clearVolumeFenceHolds(ctx, node, id)
		if err != nil {
			return 0, nil, err
		}
		cleared += n
	}
	return cleared, pending, nil
}

func (s *Service) clearVolumeFenceHolds(ctx context.Context, node, volume string) (uint32, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return 0, err
			}
		}
		h, cmps, ops, err := s.forgetIn(ctx, node, volume)
		if err != nil || h == nil {
			return 0, err
		}
		before := len(h.FencedRefs)
		h.FencedRefs = withoutNodes(h.FencedRefs, []string{node})
		if len(h.FencedRefs) == before {
			return 0, nil
		}
		b, err := domain.EncodeIdentityHeader(*h)
		if err != nil {
			return 0, err
		}
		ok, err := s.kv.Txn(ctx, cmps, append(ops, kv.Op{Key: volumeKey(volume), Value: b}))
		if err != nil {
			return 0, err
		}
		if ok {
			return uint32(before - len(h.FencedRefs)), nil
		}
	}
	return 0, status.Error(codes.Aborted, "too much contention")
}

// clearTombstones takes the node's stores off every tombstone, one being built too, then removes
// those that no store is pending on, also those that an earlier run left so, with the chunk records
// that an interrupted deletion left. It returns the number of tombstones that named the node.
func (s *Service) clearTombstones(ctx context.Context, node string) (uint32, error) {
	cleared := map[string]bool{}
	for after := ""; ; {
		page, err := s.kv.ScanKeys(ctx, prefix+"tombstone-index/"+node+"/", after, kv.ScanKeysMaxLimit)
		if err != nil {
			return 0, err
		}
		for _, kr := range page.Entries {
			after = kr.Key
			_, uuid, volume, op, ok := parseTombstoneIndexKeyParts(kr.Key)
			if !ok {
				continue
			}
			done, err := s.clearTombstoneRef(ctx, domain.ReplicaRef{Node: node, DeviceUUID: uuid}, volume, op)
			if err != nil {
				return 0, err
			}
			if done {
				cleared[volume] = true
			}
		}
		if page.Done || len(page.Entries) == 0 {
			break
		}
	}
	roots, err := s.kv.List(ctx, prefix+"tombstones/")
	if err != nil {
		return 0, err
	}
	for _, e := range roots {
		root, err := domain.DecodeTombstoneRoot(e.Value)
		if err != nil || root.PendingCount != 0 || !domain.TombstoneCleanupAuthority(root) {
			continue
		}
		if err := s.endPublishedDeletion(ctx, root.Volume, root); err != nil {
			return 0, err
		}
	}
	return uint32(len(cleared)), nil
}

// clearTombstoneRef removes one store's row and its index entry, and counts the row out of the
// root. A deletion that is still building the tombstone finds the root changed, and starts from
// its cursor again. A root that enrollment quarantined stays as it is: what it deletes is not
// known, so neither is that nothing of it is left.
func (s *Service) clearTombstoneRef(ctx context.Context, ref domain.ReplicaRef, volume, op string) (bool, error) {
	rowKey := domain.TombstoneRefKey(volume, op, ref.Node, ref.DeviceUUID)
	idxKey := domain.TombstoneIndexKey(ref.Node, ref.DeviceUUID, volume, op)
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return false, err
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return false, err
		}
		records, err := s.kv.ReadSet(ctx, []string{domain.TombstoneRootKey(volume), rowKey, idxKey})
		if err != nil {
			return false, err
		}
		if !records[0].Found || !records[1].Found || !records[2].Found {
			return false, nil // reclaimed meanwhile
		}
		root, err := domain.DecodeTombstoneRoot(records[0].Entry.Value)
		if err != nil {
			return false, status.Error(codes.DataLoss, err.Error())
		}
		row, err := domain.DecodeTombstoneRefRow(records[1].Entry.Value)
		if err != nil {
			return false, status.Error(codes.DataLoss, err.Error())
		}
		if root.Quarantine == domain.TombstoneQuarantineEnrollment {
			slog.Warn("forgetting a node: tombstone quarantined at enrollment, left", "node", ref.Node, "volume", volume)
			return false, nil
		}
		if root.DeletionOperation != op || root.Phase == domain.TombstoneReclaiming {
			return false, nil
		}
		if err := domain.ForgetTombstoneRef(&root, row); err != nil {
			return false, err
		}
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return false, err
		}
		g, grev, _, err := s.readGate(ctx, volume)
		if err != nil {
			return false, err
		}
		gop, err := bumpGateOp(volume, g)
		if err != nil {
			return false, err
		}
		ok, err := s.kv.Txn(ctx, []kv.Cmp{
			{Key: records[0].Entry.Key, Rev: records[0].Entry.Rev},
			{Key: rowKey, Rev: records[1].Entry.Rev},
			{Key: idxKey, Rev: records[2].Entry.Rev},
			{Key: replicaGateKey(volume), Rev: grev},
			{Key: identityModeKey(), Rev: modeRev},
		}, []kv.Op{{Key: records[0].Entry.Key, Value: rb}, {Key: rowKey, Delete: true}, {Key: idxKey, Delete: true}, gop})
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, status.Error(codes.Aborted, "too much contention")
}
