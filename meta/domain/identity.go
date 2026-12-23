package domain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/flaminio/flaminio/pkg/geometry"
)

// Identity metadata lives under the same /flaminio/v1/ prefix as the rest of the service.
const MetaPrefix = "/flaminio/v1/"

const (
	IdentitySchema     = 2
	LifetimeSchema     = 1
	GateSchema         = 1
	ModeSchema         = 1
	TombstoneSchema    = 3
	TombstoneRowSchema = 1
	ClaimSchema        = 2
	AliveSchema        = 2

	MaxStoreUUIDBytes      = 36
	MaxOperationHexBytes   = 32
	MaxReleasedRefs        = 2
	MaxFenceHolders        = 16
	MaxIdentityHeaderBytes = 16384
	MaxIdentityChunkBytes  = 8192
	MaxTombstoneRootBytes  = 4096
	MaxTombstoneRefBytes   = 512
	MaxTombstoneIndexBytes = 128
	MaxIdentityKeyBytes    = 512
	MaxClaimRecordBytes    = 65536
	MaxAliveRecordBytes    = 1024
	MaxLifetimeRecordBytes = 256
	MaxGateRecordBytes     = 128
	MaxModeRecordBytes     = 256

	IdentityTxnMaxBytes  = 512 << 10
	CleanupTxnMaxBytes   = 64 << 10
	LegacySourceMaxBytes = 1_572_864

	MaxIdentityChunks  = 65536
	IdentityReplyMax   = 4_194_304
	IdentityFixedBound = 32768
)

// Identity profiles. Snapshot, root and capacity profiles stay named so a later unit can
// refuse them; ordinary identity-only operation does not implement those features.
const (
	ProfileOrdinary       = "identity-ordinary-v4"
	ProfileSnapshot       = "identity-snapshot-v4"
	ProfileRoots          = "identity-roots-v4"
	ProfileLegacyOrdinary = "identity-legacy-ordinary-v4"
	ProfileLegacySnapshot = "identity-legacy-snapshot-v4"
	ProfileCapacity       = "capacity-v1"
)

const (
	IdentityStateQuarantined = "QUARANTINED"
	MoveKindMove             = "move"
	MoveKindReplacement      = "replacement"
	ModeLegacy               = "LEGACY"
	ModeEnrolling            = "ENROLLING"
	ModeActive               = "ACTIVE"
	TombstoneBuilding        = "BUILDING"
	TombstonePending         = "PENDING"
	TombstoneDrained         = "DRAINED"
	TombstoneReclaiming      = "RECLAIMING"
	RefPending               = "PENDING"
	RefConfirmed             = "CONFIRMED"
)

var (
	ErrPrecondition = errors.New("failed precondition")
	ErrConflict     = errors.New("conflict")
	ErrNoRoom       = errors.New("no room")
	ErrOverflow     = errors.New("overflow")
)

// ReplicaRef is the exact store that earned a replica: node name and disk UUID.
type ReplicaRef struct {
	Node       string `json:"node"`
	DeviceUUID string `json:"device_uuid"`
}

// ValidStoreUUID reports whether s is a canonical nonzero lowercase UUID.
func ValidStoreUUID(s string) bool {
	if len(s) != MaxStoreUUIDBytes {
		return false
	}
	for i, c := range []byte(s) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != "00000000-0000-0000-0000-000000000000"
}

// StoreUUIDBytes returns the 16 network-order bytes of a canonical UUID.
func StoreUUIDBytes(s string) ([16]byte, error) {
	var out [16]byte
	if !ValidStoreUUID(s) {
		return out, fmt.Errorf("%w: store uuid", ErrInvalid)
	}
	hexed := strings.ReplaceAll(s, "-", "")
	b, err := hex.DecodeString(hexed)
	if err != nil || len(b) != 16 {
		return out, fmt.Errorf("%w: store uuid", ErrInvalid)
	}
	copy(out[:], b)
	return out, nil
}

// ValidOperationID accepts a nonzero lowercase 32-hex operation id.
func ValidOperationID(s string) bool {
	if len(s) != MaxOperationHexBytes {
		return false
	}
	nonzero := false
	for _, c := range []byte(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
		if c != '0' {
			nonzero = true
		}
	}
	return nonzero
}

// Validate checks node grammar and canonical UUID.
func (r ReplicaRef) Validate() error {
	if !ValidID(r.Node) {
		return fmt.Errorf("%w: replica node %q", ErrInvalid, r.Node)
	}
	if !ValidStoreUUID(r.DeviceUUID) {
		return fmt.Errorf("%w: replica uuid", ErrInvalid)
	}
	return nil
}

// CompareRefs orders refs by (node bytes, UUID bytes).
func CompareRefs(a, b ReplicaRef) int {
	if a.Node != b.Node {
		return strings.Compare(a.Node, b.Node)
	}
	return strings.Compare(a.DeviceUUID, b.DeviceUUID)
}

func refEqual(a, b ReplicaRef) bool { return a.Node == b.Node && a.DeviceUUID == b.DeviceUUID }

// SortRefs returns a sorted unique copy. Duplicate exact refs are corruption at decode
// and invalid at admission; this helper compact after sort for constructors.
func SortRefs(in []ReplicaRef) []ReplicaRef {
	out := slices.Clone(in)
	slices.SortFunc(out, CompareRefs)
	return slices.CompactFunc(out, refEqual)
}

func refsSortedUnique(in []ReplicaRef) bool {
	for i, r := range in {
		if err := r.Validate(); err != nil {
			return false
		}
		if i > 0 && CompareRefs(in[i-1], r) >= 0 {
			return false
		}
	}
	return true
}

func containsRef(set []ReplicaRef, r ReplicaRef) bool {
	return slices.ContainsFunc(set, func(x ReplicaRef) bool { return refEqual(x, r) })
}

func nodeOfRefs(set []ReplicaRef, node string) bool {
	return slices.ContainsFunc(set, func(x ReplicaRef) bool { return x.Node == node })
}

// StoreLifetime is the never-deleted service-owned generation of a node's store.
type StoreLifetime struct {
	Schema     uint8   `json:"schema"`
	Generation uint64  `json:"generation"`
	LastUUID   *string `json:"last_uuid"`
}

func StoreLifetimeKey(node string) string { return MetaPrefix + "store-lifetime/" + node }

// ReplicaGate is the never-deleted per-volume authority counter.
type ReplicaGate struct {
	Schema     uint8  `json:"schema"`
	Generation uint64 `json:"generation"`
}

func ReplicaGateKey(volume string) string { return MetaPrefix + "replica-gate/" + volume }

// IdentityMode is the never-deleted cluster identity barrier.
type IdentityMode struct {
	Schema     uint8   `json:"schema"`
	Mode       string  `json:"mode"`
	Operation  *string `json:"operation"`
	Generation uint64  `json:"generation"`
}

func IdentityModeKey() string { return MetaPrefix + "identity-mode" }

func TombstoneRootKey(volume string) string { return MetaPrefix + "tombstones/" + volume }

func TombstoneRefKey(volume, operation, node, uuid string) string {
	return MetaPrefix + "tombstone-refs/" + volume + "/" + operation + "/" + node + "/" + uuid
}

func TombstoneRefPrefix(volume, operation string) string {
	return MetaPrefix + "tombstone-refs/" + volume + "/" + operation + "/"
}

func TombstoneIndexKey(node, uuid, volume, operation string) string {
	return MetaPrefix + "tombstone-index/" + node + "/" + uuid + "/" + volume + "/" + operation
}

func TombstoneIndexPrefix(node, uuid string) string {
	return MetaPrefix + "tombstone-index/" + node + "/" + uuid + "/"
}

func CapacityClaimKey(volume string) string { return MetaPrefix + "capacity-claims/" + volume }

func CapacityLedgerKey(node string) string { return MetaPrefix + "capacity/" + node }

func AliveKey(node string) string { return MetaPrefix + "alive/" + node }

func NodeRecordKey(node string) string { return MetaPrefix + "nodes/" + node }

func PlacementGateKey() string { return MetaPrefix + "placement-gate" }

// NextLifetime computes the committed lifetime after an observation. first is true when no
// record exists. enrollAdvance increments even when the UUID is unchanged.
func NextLifetime(prev *StoreLifetime, uuid string, enrollAdvance bool) (StoreLifetime, bool, error) {
	if !ValidStoreUUID(uuid) {
		return StoreLifetime{}, false, fmt.Errorf("%w: store uuid", ErrInvalid)
	}
	if prev == nil {
		u := uuid
		return StoreLifetime{Schema: LifetimeSchema, Generation: 1, LastUUID: &u}, true, nil
	}
	if err := prev.Validate(); err != nil {
		return StoreLifetime{}, false, err
	}
	same := prev.LastUUID != nil && *prev.LastUUID == uuid
	if same && !enrollAdvance {
		return *prev, false, nil
	}
	if prev.Generation == math.MaxUint64 {
		return StoreLifetime{}, false, fmt.Errorf("%w: store lifetime", ErrOverflow)
	}
	u := uuid
	next := StoreLifetime{Schema: LifetimeSchema, Generation: prev.Generation + 1, LastUUID: &u}
	if prev.Generation == 0 {
		next.Generation = 1
	}
	return next, true, nil
}

func (l StoreLifetime) Validate() error {
	if l.Schema != LifetimeSchema {
		return fmt.Errorf("store lifetime: data loss: schema")
	}
	if l.LastUUID == nil {
		if l.Generation != 0 {
			return fmt.Errorf("store lifetime: data loss: generation without uuid")
		}
		return nil
	}
	if l.Generation == 0 || !ValidStoreUUID(*l.LastUUID) {
		return fmt.Errorf("store lifetime: data loss: uuid or generation")
	}
	return nil
}

func (g ReplicaGate) Validate() error {
	if g.Schema != GateSchema || g.Generation == 0 {
		return fmt.Errorf("replica gate: data loss")
	}
	return nil
}

// NextGate increments a compared gate. Overflow refuses.
func NextGate(g ReplicaGate) (ReplicaGate, error) {
	if err := g.Validate(); err != nil {
		return ReplicaGate{}, err
	}
	if g.Generation == math.MaxUint64 {
		return ReplicaGate{}, fmt.Errorf("%w: replica gate", ErrOverflow)
	}
	return ReplicaGate{Schema: GateSchema, Generation: g.Generation + 1}, nil
}

func InitialGate() ReplicaGate { return ReplicaGate{Schema: GateSchema, Generation: 1} }

func (m IdentityMode) Validate() error {
	if m.Schema != ModeSchema || m.Generation == 0 {
		return fmt.Errorf("identity mode: data loss: schema or generation")
	}
	switch m.Mode {
	case ModeLegacy, ModeActive:
		if m.Operation != nil {
			return fmt.Errorf("identity mode: data loss: operation")
		}
	case ModeEnrolling:
		if m.Operation == nil || !ValidOperationID(*m.Operation) {
			return fmt.Errorf("identity mode: data loss: enrollment operation")
		}
	default:
		return fmt.Errorf("identity mode: data loss: mode")
	}
	return nil
}

// NextMode advances the barrier. ACTIVE has no downgrade.
func NextMode(cur IdentityMode, nextMode string, operation *string) (IdentityMode, error) {
	if err := cur.Validate(); err != nil {
		return IdentityMode{}, err
	}
	if cur.Generation == math.MaxUint64 {
		return IdentityMode{}, fmt.Errorf("%w: identity mode", ErrOverflow)
	}
	if cur.Mode == ModeActive && nextMode != ModeActive {
		return IdentityMode{}, fmt.Errorf("%w: identity mode is active", ErrPrecondition)
	}
	out := IdentityMode{Schema: ModeSchema, Mode: nextMode, Operation: operation, Generation: cur.Generation + 1}
	if err := out.Validate(); err != nil {
		return IdentityMode{}, fmt.Errorf("%w: identity mode transition", ErrInvalid)
	}
	return out, nil
}

func InitialMode() IdentityMode {
	return IdentityMode{Schema: ModeSchema, Mode: ModeLegacy, Generation: 1}
}

// IdentityBound is B90(N,R): the identity-enabled full-volume envelope.
func IdentityBound(chunks uint64, replicas uint32) (uint64, error) {
	if chunks == 0 || chunks > MaxIdentityChunks {
		return 0, fmt.Errorf("%w: chunk count", ErrInvalid)
	}
	if replicas < 1 || replicas > 5 {
		return 0, fmt.Errorf("%w: replicas", ErrInvalid)
	}
	term := 704 + 352*(uint64(replicas)+1)
	if term != 0 && chunks > (math.MaxUint64-IdentityFixedBound)/term {
		return 0, fmt.Errorf("%w: identity bound", ErrOverflow)
	}
	return IdentityFixedBound + chunks*term, nil
}

// AdmitIdentity validates new create/growth geometry against B90.
func AdmitIdentity(sizeBytes, chunkBytes uint64, replicas, minISR uint32) (uint64, error) {
	if err := geometry.Parameters(chunkBytes, replicas, minISR); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	n, err := geometry.Scalar(sizeBytes, chunkBytes)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	b, err := IdentityBound(n, replicas)
	if err != nil {
		return 0, err
	}
	if b > IdentityReplyMax {
		return 0, fmt.Errorf("%w: identity geometry exceeds %d bytes", ErrInvalid, IdentityReplyMax)
	}
	return n, nil
}

// AdmitPagedLegacy accepts previously supported scalar geometry that may exceed B90.
func AdmitPagedLegacy(sizeBytes, chunkBytes uint64, replicas, minISR uint32) (uint64, error) {
	if err := geometry.Parameters(chunkBytes, replicas, minISR); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	n, err := geometry.Scalar(sizeBytes, chunkBytes)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return n, nil
}

// ProfileKnown reports whether name is a composed identity or retained future profile.
func ProfileKnown(name string) bool {
	switch name {
	case ProfileOrdinary, ProfileSnapshot, ProfileRoots, ProfileLegacyOrdinary, ProfileLegacySnapshot, ProfileCapacity, "":
		return true
	default:
		return false
	}
}

// ProfileImplemented is ordinary identity-only operation. Future profiles remain named.
func ProfileImplemented(name string) bool {
	return name == "" || name == ProfileOrdinary
}
