package domain

import (
	"fmt"
	"math"
	"math/bits"
)

// Charge is one exact ref's or one node's accounted bytes and slots.
type Charge struct {
	Bytes uint64 `json:"bytes"`
	Slots uint64 `json:"slots"`
}

// CapacityClaim is the schema2 creation claim: aggregate node charges plus exact-ref charges.
type CapacityClaim struct {
	Schema     uint8                        `json:"schema"`
	Charges    map[string]Charge            `json:"charges"`
	RefCharges map[string]map[string]Charge `json:"ref_charges"`
}

// AliveReport is the schema2 liveness value. store_uuid/store_generation bind the report to
// the committed lifetime. A missing report is stored as the historical value "1".
type AliveReport struct {
	Schema           uint8  `json:"schema"`
	DataBytes        uint64 `json:"data_bytes"`
	UsedBytes        uint64 `json:"used_bytes"`
	QuarantinedBytes uint64 `json:"quarantined_bytes"`
	Slots            uint64 `json:"slots"`
	SlotsUsed        uint64 `json:"slots_used"`
	StoreUUID        string `json:"store_uuid"`
	StoreGeneration  uint64 `json:"store_generation"`
}

func addCharge(a, b Charge) (Charge, error) {
	if a.Bytes > math.MaxUint64-b.Bytes || a.Slots > math.MaxUint64-b.Slots {
		return Charge{}, fmt.Errorf("%w: charge", ErrOverflow)
	}
	return Charge{Bytes: a.Bytes + b.Bytes, Slots: a.Slots + b.Slots}, nil
}

// ChunkCharge is (m*chunk_bytes, m slots). Snapshot profile m(j) stays 1 until that feature
// exists; the multiplier remains an argument so a later unit can supply it.
func ChunkCharge(chunkBytes, copies, multiplier uint64) (Charge, error) {
	if copies == 0 {
		return Charge{}, nil
	}
	if multiplier == 0 {
		multiplier = 1
	}
	if copies > math.MaxUint64/multiplier {
		return Charge{}, fmt.Errorf("%w: charge copies", ErrOverflow)
	}
	slots := copies * multiplier
	if chunkBytes != 0 && slots > math.MaxUint64/chunkBytes {
		return Charge{}, fmt.Errorf("%w: charge bytes", ErrOverflow)
	}
	return Charge{Bytes: slots * chunkBytes, Slots: slots}, nil
}

// CopyRefs is the exact-copy union charged on one chunk: placed refs, a pending destination
// not yet placed, released refs, and fence holders supplied by the caller.
func CopyRefs(ch IdentityChunk, fenceHolders []ReplicaRef) []ReplicaRef {
	var out []ReplicaRef
	out = append(out, ch.ReplicaRefs...)
	if ch.MovingToRef != nil && !containsRef(ch.ReplicaRefs, *ch.MovingToRef) {
		out = append(out, *ch.MovingToRef)
	}
	out = append(out, ch.ReleasedRefs...)
	for _, r := range fenceHolders {
		if !containsRef(out, r) {
			out = append(out, r)
		}
	}
	return SortRefs(out)
}

// AggregateRefCharges sums exact-ref charges by node. Two UUIDs on one node cost two copies.
func AggregateRefCharges(refCharges map[string]map[string]Charge) (map[string]Charge, error) {
	out := map[string]Charge{}
	for node, byUUID := range refCharges {
		if !ValidID(node) {
			return nil, fmt.Errorf("%w: charge node", ErrInvalid)
		}
		var sum Charge
		for uuid, c := range byUUID {
			if !ValidStoreUUID(uuid) {
				return nil, fmt.Errorf("%w: charge uuid", ErrInvalid)
			}
			var err error
			sum, err = addCharge(sum, c)
			if err != nil {
				return nil, err
			}
		}
		out[node] = sum
	}
	return out, nil
}

func chargesEqual(a, b map[string]Charge) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Validate checks schema2 claim shape and that ref sums equal node charges.
func (c CapacityClaim) Validate() error {
	if c.Schema != ClaimSchema {
		return fmt.Errorf("%w: claim schema", ErrInvalid)
	}
	sum, err := AggregateRefCharges(c.RefCharges)
	if err != nil {
		return err
	}
	if !chargesEqual(sum, c.Charges) {
		return fmt.Errorf("%w: claim ref charges", ErrInvalid)
	}
	return nil
}

// EncodeCapacityClaim writes a schema2 claim.
func EncodeCapacityClaim(c CapacityClaim) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(c, MaxClaimRecordBytes, "capacity claim")
}

// DecodeCapacityClaim strictly reads a schema2 claim. Schema1 aggregate-only claims are not
// rewritten here; missing exact legacy claims stay unresolved for enrollment.
func DecodeCapacityClaim(b []byte) (CapacityClaim, error) {
	var c CapacityClaim
	if _, err := decodeStrict(b, MaxClaimRecordBytes, "capacity claim",
		[]string{"schema", "charges", "ref_charges"},
		[]string{"schema", "charges", "ref_charges"}, &c); err != nil {
		return CapacityClaim{}, err
	}
	if err := c.Validate(); err != nil {
		return CapacityClaim{}, fmt.Errorf("capacity claim: data loss: %w", err)
	}
	return c, nil
}

// BuildCapacityClaim charges each exact ref once per chunk copy.
func BuildCapacityClaim(chunks []IdentityChunk, chunkBytes uint64) (CapacityClaim, error) {
	claim := CapacityClaim{Schema: ClaimSchema, Charges: map[string]Charge{}, RefCharges: map[string]map[string]Charge{}}
	one, err := ChunkCharge(chunkBytes, 1, 1)
	if err != nil {
		return CapacityClaim{}, err
	}
	for _, ch := range chunks {
		for _, ref := range CopyRefs(ch, nil) {
			if claim.RefCharges[ref.Node] == nil {
				claim.RefCharges[ref.Node] = map[string]Charge{}
			}
			prev := claim.RefCharges[ref.Node][ref.DeviceUUID]
			next, err := addCharge(prev, one)
			if err != nil {
				return CapacityClaim{}, err
			}
			claim.RefCharges[ref.Node][ref.DeviceUUID] = next
		}
	}
	claim.Charges, err = AggregateRefCharges(claim.RefCharges)
	if err != nil {
		return CapacityClaim{}, err
	}
	return claim, nil
}

// Watermarks in parts per million (ARCHITECTURE §11.6): creations stop at soft, moves at hard.
const (
	SoftPPM = 800_000
	HardPPM = 950_000
	// MaxPlacementNodes keeps a creation's admission, with its tenancy, in one transaction.
	MaxPlacementNodes = 110
	ledgerSchema      = 1
	maxLedgerBytes    = 256
)

// Ledger is a node's committed charge. While Init is set the node takes no copy, and Prev, if any,
// is the value the initialization found.
type Ledger struct {
	Charge
	Init bool
	Prev *Charge
}

type ledgerRecord struct {
	Schema uint8   `json:"schema"`
	Bytes  *uint64 `json:"bytes,omitempty"`
	Slots  *uint64 `json:"slots,omitempty"`
	Init   bool    `json:"init,omitempty"`
	Prev   *Charge `json:"prev,omitempty"`
}

// EncodeLedger writes a ledger's record.
func EncodeLedger(l Ledger) ([]byte, error) {
	rec := ledgerRecord{Schema: ledgerSchema, Init: l.Init, Prev: l.Prev}
	if !l.Init {
		rec.Bytes, rec.Slots, rec.Prev = &l.Bytes, &l.Slots, nil
	}
	return marshalBound(rec, maxLedgerBytes, "capacity ledger")
}

// DecodeLedger strictly reads a ledger's record.
func DecodeLedger(b []byte) (Ledger, error) {
	var rec ledgerRecord
	if _, err := decodeStrict(b, maxLedgerBytes, "capacity ledger",
		[]string{"schema", "bytes", "slots", "init", "prev"}, []string{"schema"}, &rec); err != nil {
		return Ledger{}, err
	}
	switch {
	case rec.Schema != ledgerSchema:
	case rec.Init && rec.Bytes == nil && rec.Slots == nil:
		return Ledger{Init: true, Prev: rec.Prev}, nil
	case !rec.Init && rec.Prev == nil && rec.Bytes != nil && rec.Slots != nil:
		return Ledger{Charge: Charge{Bytes: *rec.Bytes, Slots: *rec.Slots}}, nil
	}
	return Ledger{}, fmt.Errorf("%w: capacity ledger", ErrInvalid)
}

// Add is the sum of two charges.
func (c Charge) Add(d Charge) (Charge, error) { return addCharge(c, d) }

// Sub is c less d; false if d is more.
func (c Charge) Sub(d Charge) (Charge, bool) {
	if d.Bytes > c.Bytes || d.Slots > c.Slots {
		return Charge{}, false
	}
	return Charge{Bytes: c.Bytes - d.Bytes, Slots: c.Slots - d.Slots}, true
}

// Budget is floor(total * ppm / 1,000,000), for ppm up to a million.
func Budget(total, ppm uint64) uint64 {
	hi, lo := bits.Mul64(total, ppm)
	q, _ := bits.Div64(hi, lo, 1_000_000)
	return q
}

// Room is how many more copies of a chunk size a node may take at a watermark: by its ledger and by
// its store's use, in bytes and in slots (docs/issues/72, S5).
func Room(l Ledger, r AliveReport, ppm, chunkBytes uint64) uint64 {
	if l.Init || chunkBytes == 0 || !r.Reports() {
		return 0
	}
	left := func(budget, taken uint64) uint64 { return budget - min(budget, taken) }
	bytes, slots := Budget(r.DataBytes, ppm), Budget(r.Slots, ppm)
	return min(
		left(bytes, max(l.Bytes, r.UsedBytes+r.QuarantinedBytes))/chunkBytes,
		left(slots, max(l.Slots, r.SlotsUsed)),
	)
}

// Reports reports whether the figures are a store's: a capacity, and no more use than that.
func (a AliveReport) Reports() bool {
	return a.DataBytes > 0 && a.Slots > 0 && a.SlotsUsed <= a.Slots &&
		a.UsedBytes <= a.DataBytes && a.QuarantinedBytes <= a.DataBytes-a.UsedBytes
}

// AddVolumeCharges adds a chunk's copies to each node's charge.
func AddVolumeCharges(charges map[string]Charge, ch IdentityChunk, chunkBytes uint64) error {
	for _, ref := range CopyRefs(ch, nil) {
		sum, err := addCharge(charges[ref.Node], Charge{Bytes: chunkBytes, Slots: 1})
		if err != nil {
			return err
		}
		charges[ref.Node] = sum
	}
	return nil
}

// AddFenceCharges adds a slot for each of a volume's fence holders.
func AddFenceCharges(charges map[string]Charge, holders []ReplicaRef) error {
	for _, ref := range holders {
		sum, err := addCharge(charges[ref.Node], Charge{Slots: 1})
		if err != nil {
			return err
		}
		charges[ref.Node] = sum
	}
	return nil
}

func (a AliveReport) Validate() error {
	if a.Schema != AliveSchema || !ValidStoreUUID(a.StoreUUID) || a.StoreGeneration == 0 {
		return fmt.Errorf("%w: alive report identity", ErrInvalid)
	}
	return nil
}

// EncodeAliveReport writes a schema2 alive value.
func EncodeAliveReport(a AliveReport) ([]byte, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(a, MaxAliveRecordBytes, "alive report")
}

// DecodeAliveReport reads a schema2 report. The historical no-report value "1" is not a report.
func DecodeAliveReport(b []byte) (AliveReport, error) {
	if string(b) == "1" {
		return AliveReport{}, fmt.Errorf("%w: no capacity report", ErrPrecondition)
	}
	var a AliveReport
	if _, err := decodeStrict(b, MaxAliveRecordBytes, "alive report",
		[]string{"schema", "data_bytes", "used_bytes", "quarantined_bytes", "slots", "slots_used", "store_uuid", "store_generation"},
		[]string{"schema", "store_uuid", "store_generation"}, &a); err != nil {
		return AliveReport{}, err
	}
	if err := a.Validate(); err != nil {
		return AliveReport{}, fmt.Errorf("alive report: data loss: %w", err)
	}
	return a, nil
}

// ReportMatchesLifetime reports whether a stored report still names the committed store.
func ReportMatchesLifetime(a AliveReport, lifetime StoreLifetime) bool {
	return lifetime.LastUUID != nil && a.StoreUUID == *lifetime.LastUUID && a.StoreGeneration == lifetime.Generation
}
