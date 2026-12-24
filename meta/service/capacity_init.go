package service

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

const (
	// Marks of one transaction, beside the compare of the identity mode.
	capacityMarkBatch = kv.MaxTxnOps - 1
	capacityPage      = 512
)

// InitCapacity computes ledgers from the records (docs/issues/72, S6): it marks them, reads the
// records at one revision, and writes each ledger only if its mark is untouched. A marked node takes
// no copy, and every release rewrites the mark: so what the records said is still true when it is
// written, or the node stays marked for another call.
func (s *Service) InitCapacity(ctx context.Context, r *metav1.InitCapacityRequest) (*metav1.InitCapacityResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	entries, err := s.kv.List(ctx, prefix+"nodes/")
	if err != nil {
		return nil, errStatus(err)
	}
	nodes := make([]string, len(entries))
	for i, e := range entries {
		nodes[i] = strings.TrimPrefix(e.Key, prefix+"nodes/")
	}
	before, err := s.readLedgers(ctx, nodes)
	if err != nil {
		return nil, errStatus(err)
	}
	var targets []string
	for _, n := range nodes {
		if l := before[n]; r.GetAll() || !l.ok || l.Init {
			targets = append(targets, n)
		}
	}
	marks := map[string]nodeLedger{} // each target's mark, with the value it keeps
	for batch := range slices.Chunk(targets, capacityMarkBatch) {
		if err := s.markLedgers(ctx, batch, marks); err != nil {
			return nil, errStatus(err)
		}
	}
	rec, err := s.recordedCharges(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.InitCapacityResponse{Claims: rec.claims}
	for _, n := range nodes {
		charge := rec.charges[n]
		row := &metav1.NodeCharge{Node: n, RecordedBytes: charge.Bytes, RecordedSlots: charge.Slots}
		mark, target := marks[n]
		previous := mark.Prev
		if l := before[n]; !target {
			previous = &l.Charge
		}
		if previous != nil {
			row.HadLedger, row.PreviousBytes, row.PreviousSlots = true, previous.Bytes, previous.Slots
		}
		if target {
			row.BlockedBy = rec.blocked[n]
			write := &charge
			if row.BlockedBy != "" {
				write = mark.Prev
			}
			written := false
			if write != nil {
				if written, err = s.writeMarkedLedger(ctx, mark, *write); err != nil {
					return nil, errStatus(err)
				}
			}
			row.Marked, row.Initialized = !written, written && row.BlockedBy == ""
		}
		out.Nodes = append(out.Nodes, row)
	}
	caller, addr, serial := callerFields(ctx)
	slog.Info("capacity ledgers initialized", "caller", caller, "peer", addr, "serial", serial, "all", r.GetAll(), "nodes", len(targets))
	return out, nil
}

// markLedgers marks nodes as being initialized. A mark keeps the readable value that it replaces, or
// the one that the mark it replaces kept.
func (s *Service) markLedgers(ctx context.Context, nodes []string, marks map[string]nodeLedger) error {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return err
			}
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return err
		}
		ledgers, err := s.readLedgers(ctx, nodes)
		if err != nil {
			return err
		}
		cmps := []kv.Cmp{{Key: identityModeKey(), Rev: modeRev}}
		var ops []kv.Op
		for _, n := range nodes {
			l := ledgers[n]
			mark := domain.Ledger{Init: true, Prev: l.Prev}
			if l.ok && !l.Init {
				mark.Prev = &domain.Charge{Bytes: l.Bytes, Slots: l.Slots}
			}
			b, err := domain.EncodeLedger(mark)
			if err != nil {
				return err
			}
			cmps = append(cmps, kv.Cmp{Key: l.key, Rev: l.rev})
			ops = append(ops, kv.Op{Key: l.key, Value: b})
			l.Ledger = mark
			ledgers[n] = l
		}
		rev, ok, err := s.kv.TxnRev(ctx, cmps, ops)
		if err != nil {
			return err
		}
		if ok {
			for _, n := range nodes {
				l := ledgers[n]
				l.rev, l.ok = rev, true
				marks[n] = l
			}
			return nil
		}
	}
	return status.Error(codes.Aborted, "too much contention")
}

// writeMarkedLedger replaces this call's own mark by a value; false if anything rewrote the mark.
func (s *Service) writeMarkedLedger(ctx context.Context, mark nodeLedger, c domain.Charge) (bool, error) {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return false, err
	}
	b, err := domain.EncodeLedger(domain.Ledger{Charge: c})
	if err != nil {
		return false, err
	}
	return s.kv.Txn(ctx, []kv.Cmp{{Key: mark.key, Rev: mark.rev}, {Key: identityModeKey(), Rev: modeRev}},
		[]kv.Op{{Key: mark.key, Value: b}})
}

// recorded is what the records say at one revision.
type recorded struct {
	charges map[string]domain.Charge // by node
	blocked map[string]string        // nodes on which a damaged volume may have copies, with its id
	claims  []string                 // volumes with a claim
	largest map[string]largest       // by node
}

// largest is the largest single charge on a node: the one to blame if the sum overflows.
type largest struct {
	volume string
	size   uint64
}

func (r *recorded) block(node, volume string) {
	if r.blocked[node] == "" {
		r.blocked[node] = volume
	}
}

// add counts a volume's charge on a node; one too large to be true blocks the node.
func (r *recorded) add(node, volume string, c domain.Charge) {
	if size := max(c.Bytes, c.Slots); size > r.largest[node].size {
		r.largest[node] = largest{volume, size}
	}
	sum, err := r.charges[node].Add(c)
	if err != nil {
		r.block(node, r.largest[node].volume)
		return
	}
	r.charges[node] = sum
}

// addCopies counts a chunk's copies.
func (r *recorded) addCopies(volume string, c domain.IdentityChunk, chunkBytes uint64) {
	for _, ref := range domain.CopyRefs(c, nil) {
		r.add(ref.Node, volume, domain.Charge{Bytes: chunkBytes, Slots: 1})
	}
}

func (s *Service) recordedCharges(ctx context.Context) (*recorded, error) {
	snap, err := s.kv.BeginSnapshot(ctx, kv.SnapshotMaxTTL)
	if err != nil {
		return nil, err
	}
	defer s.kv.EndSnapshot(ctx, snap.Handle)
	each := func(prefix string, f func(e kv.Entry) error) error {
		for after := ""; ; {
			page, next, done, err := s.kv.ListPage(ctx, snap, prefix, after, capacityPage, 0)
			if err != nil {
				return err
			}
			for _, e := range page {
				if err := f(e); err != nil {
					return err
				}
			}
			if done {
				return nil
			}
			after = next
		}
	}
	r := &recorded{charges: map[string]domain.Charge{}, blocked: map[string]string{}, largest: map[string]largest{}}
	var nodes []string
	if err := each(prefix+"nodes/", func(e kv.Entry) error {
		nodes = append(nodes, strings.TrimPrefix(e.Key, prefix+"nodes/"))
		return nil
	}); err != nil {
		return nil, err
	}
	// The nodes that a record which does not parse still names.
	blockNamed := func(volume string, value []byte) {
		slog.Warn("capacity: a record does not parse: the nodes it names keep their earlier ledgers", "volume", volume)
		for _, n := range nodes {
			if bytes.Contains(value, []byte(`"`+n+`"`)) {
				r.block(n, volume)
			}
		}
	}

	headers := map[string]kv.Entry{}
	volumes := map[string]*domain.IdentityHeader{} // nil: does not parse
	if err := each(prefix+"volumes/", func(e kv.Entry) error {
		id := strings.TrimPrefix(e.Key, prefix+"volumes/")
		headers[id] = e
		volumes[id] = nil
		if h, identity, err := decodeStoredHeader(id, e.Value); err == nil && identity {
			volumes[id] = &h
			for _, ref := range h.FencedRefs {
				r.add(ref.Node, id, domain.Charge{Slots: 1})
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// A left-over claim counts too: its settlement will release its charge.
	claimed := map[string]bool{}
	if err := each(claimPrefix, func(e kv.Entry) error {
		id := strings.TrimPrefix(e.Key, claimPrefix)
		r.claims = append(r.claims, id)
		header, found := headers[id]
		state := stateOfClaim(e.Rev, kv.ReadResult{Entry: header, Found: found})
		if state == claimFinished {
			return nil
		}
		claim, err := domain.DecodeCapacityClaim(e.Value)
		if err != nil {
			slog.Warn("capacity: a claim does not parse", "volume", id, "err", err)
			return nil
		}
		claimed[id] = state == claimLive
		for node, c := range claim.Charges {
			if state == claimUnknown {
				r.block(node, id)
				continue
			}
			r.add(node, id, c)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if err := each(chunksPrefix, func(e kv.Entry) error {
		id, _, ok := parseChunkKey(e.Key)
		h, found := volumes[id]
		if !ok || !found || h != nil && h.Creating {
			return nil // no volume: its tombstone counts them; one being created: its claim or plan does
		}
		replicas := uint32(5)
		if h != nil {
			replicas = h.Replicas
		}
		c, err := domain.DecodeIdentityChunk(e.Value, replicas)
		if err != nil {
			blockNamed(id, e.Value)
			return nil
		}
		if h == nil {
			for _, ref := range domain.CopyRefs(c, nil) {
				r.block(ref.Node, id)
			}
			return nil
		}
		r.addCopies(id, c, h.ChunkBytes)
		return nil
	}); err != nil {
		return nil, err
	}

	// An older instance creates without a claim: what it will place is in its plan.
	for id, h := range volumes {
		if h == nil || !h.Creating || claimed[id] || h.CreateOperation == "" {
			continue
		}
		if err := each(createPlanOpPrefix(h.CreateOperation), func(e kv.Entry) error {
			c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
			if err != nil {
				blockNamed(id, e.Value)
				return nil
			}
			r.addCopies(id, c, h.ChunkBytes)
			return nil
		}); err != nil {
			return nil, err
		}
	}

	// While a tombstone is being built, its volume's records are still there, and count.
	building := map[string]bool{}
	if err := each(prefix+"tombstones/", func(e kv.Entry) error {
		id := strings.TrimPrefix(e.Key, prefix+"tombstones/")
		root, err := domain.DecodeTombstoneRoot(e.Value)
		building[id] = err == nil && root.Phase == domain.TombstoneBuilding
		return nil
	}); err != nil {
		return nil, err
	}
	if err := each(prefix+"tombstone-refs/", func(e kv.Entry) error {
		id, _, _ := strings.Cut(strings.TrimPrefix(e.Key, prefix+"tombstone-refs/"), "/")
		if building[id] {
			return nil
		}
		row, err := domain.DecodeTombstoneRefRow(e.Value)
		switch {
		case err != nil:
			blockNamed(id, e.Value)
			return nil
		case row.State == domain.RefConfirmed:
			return nil
		case row.Unpriced():
			r.block(row.Ref.Node, id)
			return nil
		}
		r.add(row.Ref.Node, id, row.Charge())
		return nil
	}); err != nil {
		return nil, err
	}
	return r, nil
}
