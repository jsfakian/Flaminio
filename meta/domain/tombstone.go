package domain

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/flaminio/flaminio/pkg/geometry"
)

// TombstoneRoot is the bounded schema3 deletion root. It never holds a volume-wide ref array.
type TombstoneRoot struct {
	Schema               uint8  `json:"schema"`
	Volume               string `json:"volume"`
	FirstEpoch           uint64 `json:"first_epoch"`
	LegacyIncarnation    string `json:"legacy_incarnation,omitempty"`
	DeletionOperation    string `json:"deletion_operation"`
	Phase                string `json:"phase"`
	FrozenHeaderRevision uint64 `json:"frozen_header_revision"`
	SourceCursor         uint64 `json:"source_cursor"`
	RefCount             uint64 `json:"ref_count"`
	PendingCount         uint64 `json:"pending_count"`
	ReclaimCursor        uint64 `json:"reclaim_cursor"`
	IdentityState        string `json:"identity_state,omitempty"`
	Quarantine           string `json:"quarantine,omitempty"`
}

// TombstoneQuarantineEnrollment marks a root that enrollment converted without knowing which
// volume incarnation it deletes.
const TombstoneQuarantineEnrollment = "enrollment"

// TombstoneQuarantineUnlocated marks a root whose volume has copies on stores that no record names.
// The rows it has are exact and their stores delete their copies, but it is never reclaimed: its
// volume's id stays taken.
const TombstoneQuarantineUnlocated = "unlocated"

// TombstoneRefRow is one exact ref's aggregated deletion charge.
type TombstoneRefRow struct {
	Schema uint8      `json:"schema"`
	Ref    ReplicaRef `json:"ref"`
	Bytes  uint64     `json:"bytes"`
	Slots  uint64     `json:"slots"`
	State  string     `json:"state"`
}

// Unpriced reports whether the row is of a volume whose chunk size was lost with its header: it holds
// one byte for each copy counted after that. A chunk size is a multiple of the smallest, and a volume
// has fewer chunks than that has bytes, so the odd bytes show.
func (r TombstoneRefRow) Unpriced() bool { return r.Bytes%geometry.MinChunkBytes != 0 }

// Charge is what the store's confirmation releases.
func (r TombstoneRefRow) Charge() Charge {
	if r.Unpriced() {
		return Charge{}
	}
	return Charge{Bytes: r.Bytes, Slots: r.Slots}
}

// TombstoneIndex is the per-ref listing pointer. Keys carry the identity; the value is schema1.
type TombstoneIndex struct {
	Schema uint8 `json:"schema"`
}

func (r TombstoneRoot) Validate() error {
	if r.Schema != TombstoneSchema || !ValidID(r.Volume) || !ValidOperationID(r.DeletionOperation) {
		return fmt.Errorf("%w: tombstone root", ErrInvalid)
	}
	if r.LegacyIncarnation != "" && !ValidStoreUUID(r.LegacyIncarnation) {
		return fmt.Errorf("%w: tombstone incarnation", ErrInvalid)
	}
	if r.FirstEpoch == 0 && r.LegacyIncarnation == "" && r.IdentityState != IdentityStateQuarantined {
		return fmt.Errorf("%w: tombstone first epoch 0", ErrInvalid)
	}
	switch r.Phase {
	case TombstoneBuilding, TombstonePending, TombstoneDrained, TombstoneReclaiming:
	default:
		return fmt.Errorf("%w: tombstone phase", ErrInvalid)
	}
	if r.PendingCount > r.RefCount {
		return fmt.Errorf("%w: tombstone counts", ErrInvalid)
	}
	if r.IdentityState != "" && r.IdentityState != IdentityStateQuarantined {
		return fmt.Errorf("%w: tombstone identity state", ErrInvalid)
	}
	return nil
}

func (r TombstoneRefRow) Validate() error {
	if r.Schema != TombstoneRowSchema {
		return fmt.Errorf("%w: tombstone row schema", ErrInvalid)
	}
	if err := r.Ref.Validate(); err != nil {
		return err
	}
	if r.State != RefPending && r.State != RefConfirmed {
		return fmt.Errorf("%w: tombstone row state", ErrInvalid)
	}
	return nil
}

func EncodeTombstoneRoot(r TombstoneRoot) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := keyBound(TombstoneRootKey(r.Volume), "tombstone root"); err != nil {
		return nil, err
	}
	return marshalBound(r, MaxTombstoneRootBytes, "tombstone root")
}

func DecodeTombstoneRoot(b []byte) (TombstoneRoot, error) {
	var r TombstoneRoot
	if _, err := decodeStrict(b, MaxTombstoneRootBytes, "tombstone root",
		[]string{"schema", "volume", "first_epoch", "legacy_incarnation", "deletion_operation",
			"phase", "frozen_header_revision", "source_cursor", "ref_count", "pending_count",
			"reclaim_cursor", "identity_state", "quarantine"},
		[]string{"schema", "volume", "first_epoch", "deletion_operation", "phase",
			"frozen_header_revision", "source_cursor", "ref_count", "pending_count", "reclaim_cursor"},
		&r); err != nil {
		return TombstoneRoot{}, err
	}
	if err := r.Validate(); err != nil {
		return TombstoneRoot{}, fmt.Errorf("tombstone root: data loss: %w", err)
	}
	return r, nil
}

func EncodeTombstoneRefRow(row TombstoneRefRow) ([]byte, error) {
	if err := row.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(row, MaxTombstoneRefBytes, "tombstone row")
}

func DecodeTombstoneRefRow(b []byte) (TombstoneRefRow, error) {
	var row TombstoneRefRow
	fields, err := decodeStrict(b, MaxTombstoneRefBytes, "tombstone row",
		[]string{"schema", "ref", "bytes", "slots", "state"},
		[]string{"schema", "ref", "bytes", "slots", "state"}, &row)
	if err != nil {
		return TombstoneRefRow{}, err
	}
	var ref ReplicaRef
	if err := json.Unmarshal(fields["ref"], &ref); err != nil {
		return TombstoneRefRow{}, fmt.Errorf("tombstone row: data loss: ref")
	}
	row.Ref = ref
	if err := row.Validate(); err != nil {
		return TombstoneRefRow{}, fmt.Errorf("tombstone row: data loss: %w", err)
	}
	return row, nil
}

func EncodeTombstoneIndex(idx TombstoneIndex) ([]byte, error) {
	if idx.Schema != TombstoneRowSchema {
		return nil, fmt.Errorf("%w: tombstone index schema", ErrInvalid)
	}
	return marshalBound(idx, MaxTombstoneIndexBytes, "tombstone index")
}

func DecodeTombstoneIndex(b []byte) (TombstoneIndex, error) {
	var idx TombstoneIndex
	if _, err := decodeStrict(b, MaxTombstoneIndexBytes, "tombstone index",
		[]string{"schema"}, []string{"schema"}, &idx); err != nil {
		return TombstoneIndex{}, err
	}
	if idx.Schema != TombstoneRowSchema {
		return TombstoneIndex{}, fmt.Errorf("tombstone index: data loss: schema")
	}
	return idx, nil
}

// NewTombstoneRoot starts a BUILDING root. The deletion operation is never reused.
func NewTombstoneRoot(volume string, firstEpoch uint64, legacy, operation string, headerRev uint64) (TombstoneRoot, error) {
	r := TombstoneRoot{
		Schema: TombstoneSchema, Volume: volume, FirstEpoch: firstEpoch,
		LegacyIncarnation: legacy, DeletionOperation: operation, Phase: TombstoneBuilding,
		FrozenHeaderRevision: headerRev,
	}
	if err := r.Validate(); err != nil {
		return TombstoneRoot{}, err
	}
	return r, nil
}

// AddTombstoneCharge aggregates one exact ref's charge onto a row. Different UUIDs on one
// node stay distinct. A lost build step must reread the durable cursor before calling this.
func AddTombstoneCharge(row *TombstoneRefRow, ref ReplicaRef, bytes, slots uint64) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	if row.Schema == 0 {
		*row = TombstoneRefRow{Schema: TombstoneRowSchema, Ref: ref, State: RefPending}
	}
	if !refEqual(row.Ref, ref) {
		return fmt.Errorf("%w: tombstone row ref", ErrInvalid)
	}
	if row.State != RefPending {
		return fmt.Errorf("%w: confirmed tombstone row", ErrPrecondition)
	}
	if row.Bytes > math.MaxUint64-bytes || row.Slots > math.MaxUint64-slots {
		return fmt.Errorf("%w: tombstone charge", ErrOverflow)
	}
	row.Bytes += bytes
	row.Slots += slots
	return nil
}

// AdvanceTombstoneBuild records one accounted source unit on the root cursor.
func AdvanceTombstoneBuild(root *TombstoneRoot, newRefs uint64) error {
	if root == nil || root.Phase != TombstoneBuilding {
		return fmt.Errorf("%w: tombstone build", ErrPrecondition)
	}
	if root.SourceCursor == math.MaxUint64 || root.RefCount > math.MaxUint64-newRefs ||
		root.PendingCount > math.MaxUint64-newRefs {
		return fmt.Errorf("%w: tombstone cursor", ErrOverflow)
	}
	root.SourceCursor++
	root.RefCount += newRefs
	root.PendingCount += newRefs
	return nil
}

// PublishTombstone moves a completed BUILDING root to PENDING, or DRAINED when empty.
func PublishTombstone(root *TombstoneRoot) error {
	if root == nil || root.Phase != TombstoneBuilding {
		return fmt.Errorf("%w: tombstone publish", ErrPrecondition)
	}
	if root.PendingCount == 0 {
		root.Phase = TombstoneDrained
	} else {
		root.Phase = TombstonePending
	}
	return nil
}

// ConfirmTombstoneRef marks one pending row confirmed and decrements the root. Replay of an
// already confirmed row is success without a second decrement.
func ConfirmTombstoneRef(root *TombstoneRoot, row *TombstoneRefRow) (already bool, err error) {
	if root == nil || row == nil {
		return false, fmt.Errorf("%w: tombstone confirm", ErrInvalid)
	}
	if root.Phase != TombstonePending && root.Phase != TombstoneDrained {
		return false, fmt.Errorf("%w: tombstone phase", ErrPrecondition)
	}
	if row.State == RefConfirmed {
		return true, nil
	}
	if row.State != RefPending || root.PendingCount == 0 {
		return false, fmt.Errorf("%w: tombstone row", ErrPrecondition)
	}
	row.State = RefConfirmed
	root.PendingCount--
	if root.PendingCount == 0 {
		root.Phase = TombstoneDrained
	}
	return false, nil
}

// ForgetTombstoneRef counts a row out of its root, whose store is on a node gone for good: the
// caller deletes the row (docs/issues/13, S19). A root still being built stays so.
func ForgetTombstoneRef(root *TombstoneRoot, row TombstoneRefRow) error {
	if root == nil || root.RefCount == 0 || row.State == RefPending && root.PendingCount == 0 {
		return fmt.Errorf("%w: tombstone counts", ErrPrecondition)
	}
	root.RefCount--
	if row.State == RefPending {
		root.PendingCount--
	}
	if root.Phase == TombstonePending && root.PendingCount == 0 {
		root.Phase = TombstoneDrained
	}
	return nil
}

// TombstoneCleanupAuthority reports whether a root may authorize cleanup. BUILDING rows are
// never cleanup authority, nor is a root that enrollment quarantined: which volume its copies
// belonged to is not known. A root of a damaged volume that an administrator deleted once
// identities were active is quarantined too, but it names exact stores: Quarantine is empty, or says
// that not every store is named.
func TombstoneCleanupAuthority(root TombstoneRoot) bool {
	if root.Quarantine != "" && root.Quarantine != TombstoneQuarantineUnlocated {
		return false
	}
	return root.Phase == TombstonePending || root.Phase == TombstoneDrained || root.Phase == TombstoneReclaiming
}
