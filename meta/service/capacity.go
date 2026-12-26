package service

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// A node's ledger (docs/issues/72) is at least the charge of the copies that the metadata names on
// it. A transaction that names a copy charges it there, comparing the ledger; one that records the
// deletion of a copy releases it.

const (
	capacityPrefix = prefix + "capacity/"
	claimPrefix    = prefix + "capacity-claims/"
	// Nodes named in a refusal, which travels in a header of bounded size.
	maxRefusalNodes = 8
)

func capacityKey(node string) string { return capacityPrefix + node }

// nodeLedger is a stored ledger. ok is false if there is none, or one that does not parse.
type nodeLedger struct {
	domain.Ledger
	key string
	rev int64
	ok  bool
}

func ledgerOf(node string, rec kv.ReadResult) nodeLedger {
	l := nodeLedger{key: capacityKey(node), rev: rec.Entry.Rev}
	if !rec.Found {
		return l
	}
	var err error
	if l.Ledger, err = domain.DecodeLedger(rec.Entry.Value); err != nil {
		slog.Error("capacity ledger does not parse: run flaminio-meta capacity-init", "node", node, "err", err)
		return l
	}
	l.ok = true
	return l
}

// readLedgers reads the ledgers of nodes, each compared by itself: no common read point is needed.
func (s *Service) readLedgers(ctx context.Context, nodes []string) (map[string]nodeLedger, error) {
	out := make(map[string]nodeLedger, len(nodes))
	for batch := range slices.Chunk(nodes, kv.MaxReadSetKeys) {
		keys := make([]string, len(batch))
		for i, n := range batch {
			keys[i] = capacityKey(n)
		}
		records, err := s.kv.ReadSet(ctx, keys)
		if err != nil {
			return nil, err
		}
		for i, n := range batch {
			out[n] = ledgerOf(n, records[i])
		}
	}
	return out, nil
}

// readReport returns the present report of a node's store; false if there is none.
func (s *Service) readReport(ctx context.Context, node string, life domain.StoreLifetime) (domain.AliveReport, bool, error) {
	e, ok, err := s.kv.GetBounded(ctx, aliveKey(node), domain.MaxAliveRecordBytes)
	if err != nil || !ok {
		return domain.AliveReport{}, false, err
	}
	r, ok := reportOf(e.Value, life)
	return r, ok, nil
}

func reportOf(alive []byte, life domain.StoreLifetime) (domain.AliveReport, bool) {
	r, err := domain.DecodeAliveReport(alive)
	return r, err == nil && r.Reports() && domain.ReportMatchesLifetime(r, life)
}

// aliveValue is the liveness value of a heartbeat: its report, or "1" without a valid one. It logs
// a node's report that turns invalid, once.
func (s *Service) aliveValue(node string, c *metav1.CapacityReport, life domain.StoreLifetime) ([]byte, error) {
	if c == nil {
		return []byte("1"), nil
	}
	r := domain.AliveReport{
		Schema: domain.AliveSchema, StoreGeneration: life.Generation,
		DataBytes: c.GetDataBytes(), UsedBytes: c.GetUsedBytes(), QuarantinedBytes: c.GetQuarantinedBytes(),
		Slots: c.GetSlots(), SlotsUsed: c.GetSlotsUsed(),
	}
	if life.LastUUID != nil {
		r.StoreUUID = *life.LastUUID
	}
	valid := r.Reports() && r.Validate() == nil
	s.badReportsMu.Lock()
	warn := !valid && !s.badReports[node]
	if s.badReports == nil {
		s.badReports = map[string]bool{}
	}
	s.badReports[node] = !valid
	s.badReportsMu.Unlock()
	if warn {
		slog.Warn("capacity report refused", "node", node, "data_bytes", r.DataBytes, "used_bytes", r.UsedBytes,
			"quarantined_bytes", r.QuarantinedBytes, "slots", r.Slots, "slots_used", r.SlotsUsed)
	}
	if !valid {
		return []byte("1"), nil
	}
	return domain.EncodeAliveReport(r)
}

func capacityPB(l nodeLedger, r domain.AliveReport, reported bool) *metav1.NodeCapacity {
	out := &metav1.NodeCapacity{Ledger: l.ok && !l.Init}
	if out.Ledger {
		out.CommittedBytes, out.CommittedSlots = l.Bytes, l.Slots
	}
	if reported {
		out.Report = &metav1.CapacityReport{
			DataBytes: r.DataBytes, UsedBytes: r.UsedBytes, QuarantinedBytes: r.QuarantinedBytes,
			Slots: r.Slots, SlotsUsed: r.SlotsUsed,
		}
	}
	return out
}

func capacityFromPB(c *metav1.NodeCapacity) (domain.Ledger, domain.AliveReport) {
	r := c.GetReport()
	return domain.Ledger{Charge: domain.Charge{Bytes: c.GetCommittedBytes(), Slots: c.GetCommittedSlots()}, Init: !c.GetLedger()},
		domain.AliveReport{
			DataBytes: r.GetDataBytes(), UsedBytes: r.GetUsedBytes(), QuarantinedBytes: r.GetQuarantinedBytes(),
			Slots: r.GetSlots(), SlotsUsed: r.GetSlotsUsed(),
		}
}

// roomRefusal tells why a node takes no more copies at a watermark.
func roomRefusal(node string, l domain.Ledger, r domain.AliveReport, ppm, chunkBytes uint64) string {
	return fmt.Sprintf("capacity: %s: committed %d B/%d slots, use %d B/%d slots, budget %d B/%d slots at %d ppm, %d B and 1 slot per copy",
		node, l.Bytes, l.Slots, r.UsedBytes+r.QuarantinedBytes, r.SlotsUsed,
		domain.Budget(r.DataBytes, ppm), domain.Budget(r.Slots, ppm), ppm, chunkBytes)
}

// someOf joins the first few of a refusal's nodes, and counts the others.
func someOf(items []string, sep string) string {
	if more := len(items) - maxRefusalNodes; more > 0 {
		return fmt.Sprintf("%s%sand %d more", strings.Join(items[:maxRefusalNodes], sep), sep, more)
	}
	return strings.Join(items, sep)
}

func nodeIDs(nodes []*metav1.Node) string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.GetId())
	}
	return someOf(out, ", ")
}

// creationRoom is the candidates' room at the soft watermark, and what to add to an error of the
// placement: the fullest nodes if it is for room, and the nodes left out.
func creationRoom(candidates, unreported, unledgered []*metav1.Node, chunkBytes uint64) (room map[string]uint64, full, left string) {
	room = map[string]uint64{}
	for _, n := range candidates {
		l, r := capacityFromPB(n.GetCapacity())
		room[n.GetId()] = domain.Room(l, r, domain.SoftPPM, chunkBytes)
	}
	byRoom := slices.SortedStableFunc(slices.Values(candidates), func(a, b *metav1.Node) int {
		return cmp.Compare(room[a.GetId()], room[b.GetId()])
	})
	var why []string
	for _, n := range byRoom {
		l, r := capacityFromPB(n.GetCapacity())
		why = append(why, roomRefusal(n.GetId(), l, r, domain.SoftPPM, chunkBytes))
	}
	if len(unreported) > 0 {
		left += "; no capacity report: " + nodeIDs(unreported)
	}
	if len(unledgered) > 0 {
		left += "; no readable capacity ledger (flaminio-meta capacity-init): " + nodeIDs(unledgered)
	}
	return room, "; " + someOf(why, "; "), left
}

// chargeCreation returns the compares and writes that charge a creation's claim: each node's ledger
// and the claim's key. ok is false if a node no longer has the room it was planned with.
func (s *Service) chargeCreation(ctx context.Context, volume string, claim domain.CapacityClaim, chunkBytes uint64) (cmps []kv.Cmp, ops []kv.Op, ok bool, err error) {
	cmps, ops, ok, err = s.chargeNodes(ctx, claim.Charges, chunkBytes)
	if err != nil || !ok {
		return nil, nil, false, err
	}
	b, err := domain.EncodeCapacityClaim(claim)
	if err != nil {
		return nil, nil, false, err
	}
	key := domain.CapacityClaimKey(volume)
	return append(cmps, kv.Cmp{Key: key}), append(ops, kv.Op{Key: key, Value: b}), true, nil
}

// chargeNodes returns the compares and writes that charge new chunks at the soft watermark, one of
// each for a node. ok is false if a node no longer has the room it was planned with.
func (s *Service) chargeNodes(ctx context.Context, charges map[string]domain.Charge, chunkBytes uint64) (cmps []kv.Cmp, ops []kv.Op, ok bool, err error) {
	nodes := slices.Sorted(maps.Keys(charges))
	ledgers, err := s.readLedgers(ctx, nodes)
	if err != nil {
		return nil, nil, false, err
	}
	for _, n := range nodes {
		life, _, found, err := s.readLifetime(ctx, n)
		if err != nil {
			return nil, nil, false, err
		}
		report, reported, err := s.readReport(ctx, n, life)
		if err != nil {
			return nil, nil, false, err
		}
		l := ledgers[n]
		if !found || !reported || !l.ok || domain.Room(l.Ledger, report, domain.SoftPPM, chunkBytes) < charges[n].Slots {
			return nil, nil, false, nil
		}
		op, err := chargeOp(l, charges[n])
		if err != nil {
			return nil, nil, false, err
		}
		cmps = append(cmps, kv.Cmp{Key: l.key, Rev: l.rev})
		ops = append(ops, op)
	}
	return cmps, ops, true, nil
}

func chargeOp(l nodeLedger, c domain.Charge) (kv.Op, error) {
	sum, err := l.Add(c)
	if err != nil {
		return kv.Op{}, err
	}
	b, err := domain.EncodeLedger(domain.Ledger{Charge: sum})
	return kv.Op{Key: l.key, Value: b}, err
}

// chargeCopy returns the compare and the write that charge one more copy on a node at the hard
// watermark, for a move or a replacement, or why the node may not take it.
func (s *Service) chargeCopy(ctx context.Context, node string, life domain.StoreLifetime, chunkBytes uint64) (kv.Cmp, kv.Op, error) {
	report, reported, err := s.readReport(ctx, node, life)
	if err != nil {
		return kv.Cmp{}, kv.Op{}, err
	}
	if !reported {
		return kv.Cmp{}, kv.Op{}, status.Errorf(codes.FailedPrecondition, domain.DestinationRefusal+"%s has no current capacity report", node)
	}
	ledgers, err := s.readLedgers(ctx, []string{node})
	if err != nil {
		return kv.Cmp{}, kv.Op{}, err
	}
	l := ledgers[node]
	if !l.ok || l.Init {
		return kv.Cmp{}, kv.Op{}, status.Errorf(codes.FailedPrecondition,
			domain.DestinationRefusal+"%s has no readable capacity ledger: run flaminio-meta capacity-init", node)
	}
	if domain.Room(l.Ledger, report, domain.HardPPM, chunkBytes) < 1 {
		return kv.Cmp{}, kv.Op{}, status.Error(codes.ResourceExhausted, roomRefusal(node, l.Ledger, report, domain.HardPPM, chunkBytes))
	}
	op, err := chargeOp(l, domain.Charge{Bytes: chunkBytes, Slots: 1})
	return kv.Cmp{Key: l.key, Rev: l.rev}, op, err
}

// releaseCharge is the one rule of a release: it returns the compare of the node's ledger, absent
// or not, and what to write. A ledger being initialized is always written again, so that no value
// computed before this release can replace it.
func (s *Service) releaseCharge(ctx context.Context, node string, c domain.Charge) ([]kv.Cmp, []kv.Op, error) {
	ledgers, err := s.readLedgers(ctx, []string{node})
	if err != nil {
		return nil, nil, err
	}
	l := ledgers[node]
	cmps := []kv.Cmp{{Key: l.key, Rev: l.rev}}
	if !l.ok {
		return cmps, nil, nil
	}
	next, below := l.Ledger, false
	switch {
	case !l.Init:
		left, ok := l.Sub(c)
		next.Charge, below = left, !ok
	case l.Prev != nil:
		left, ok := l.Prev.Sub(c)
		next.Prev, below = &left, !ok
		if below {
			next.Prev = nil
		}
	}
	if below {
		slog.Error("capacity ledger below a released charge: removed", "node", node, "bytes", c.Bytes, "slots", c.Slots)
		if !l.Init {
			return cmps, []kv.Op{{Key: l.key, Delete: true}}, nil
		}
	}
	b, err := domain.EncodeLedger(next)
	return cmps, []kv.Op{{Key: l.key, Value: b}}, err
}

type claimState int

const (
	claimLive     claimState = iota // its volume is being created
	claimFinished                   // its volume is published: the chunks hold the charge
	claimLeftOver                   // its creation was rolled back
	claimUnknown                    // its volume's header does not parse: published or not
)

// stateOfClaim tells a claim's state from the volume's header, if there is one. One transaction
// wrote both, and nothing but the end of the creation, or its rollback, changes the header after it.
func stateOfClaim(claimRev int64, header kv.ReadResult) claimState {
	if !header.Found {
		return claimLeftOver
	}
	if header.Entry.Rev == claimRev {
		return claimLive
	}
	// An older instance publishes a volume without removing its claim.
	h, err := domain.DecodeIdentityHeader(header.Entry.Value)
	switch {
	case err != nil:
		return claimUnknown
	case !h.Creating && h.FirstEpoch == uint64(claimRev):
		return claimFinished
	}
	return claimLeftOver
}

// settleClaim ends a claim that no creation holds any more. A left-over one gives its charge back:
// no store has a copy of a volume that was never published, so no node has to confirm anything. The
// rollback cannot do it itself, as it must work when etcd takes deletions only.
//
// The deletion of a volume settles its claim first: without the header, a finished one would look left
// over, and be released beside the copies. Of a volume whose header does not parse, only its deletion
// (damaged) ends the claim, and gives nothing back.
func (s *Service) settleClaim(ctx context.Context, volume string, damaged bool) (settled bool, err error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return false, err
			}
		}
		key := domain.CapacityClaimKey(volume)
		records, err := s.kv.ReadSet(ctx, []string{key, volumeKey(volume)})
		if err != nil {
			return false, err
		}
		if !records[0].Found {
			return false, nil
		}
		state := stateOfClaim(records[0].Entry.Rev, records[1])
		if state == claimLive || state == claimUnknown && !damaged {
			return false, nil
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return false, err
		}
		cmps := []kv.Cmp{
			{Key: key, Rev: records[0].Entry.Rev},
			{Key: volumeKey(volume), Rev: records[1].Entry.Rev},
			{Key: identityModeKey(), Rev: modeRev},
		}
		ops := []kv.Op{{Key: key, Delete: true}}
		if state == claimLeftOver {
			claim, err := domain.DecodeCapacityClaim(records[0].Entry.Value)
			if err != nil {
				slog.Error("capacity claim does not parse: removed, its charge stays until flaminio-meta capacity-init --all",
					"volume", volume, "err", err)
			}
			for _, node := range slices.Sorted(maps.Keys(claim.Charges)) {
				c, o, err := s.releaseCharge(ctx, node, claim.Charges[node])
				if err != nil {
					return false, err
				}
				cmps, ops = append(cmps, c...), append(ops, o...)
			}
		}
		ok, err := s.kv.Txn(ctx, cmps, ops)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, status.Error(codes.Aborted, "too much contention")
}
