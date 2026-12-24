package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// IdentityChunk is the schema2 placement and ISR of one chunk.
type IdentityChunk struct {
	IdentitySchema     uint32       `json:"identity_schema"`
	ReplicaRefs        []ReplicaRef `json:"replica_refs"`
	ISRRefs            []ReplicaRef `json:"isr_refs"`
	ISRVer             uint64       `json:"isr_ver"`
	MovingFromRef      *ReplicaRef  `json:"moving_from_ref,omitempty"`
	MovingToRef        *ReplicaRef  `json:"moving_to_ref,omitempty"`
	ReleasedRefs       []ReplicaRef `json:"released_refs,omitempty"`
	MoveOperation      string       `json:"move_operation,omitempty"`
	MoveKind           string       `json:"move_kind,omitempty"`
	InitialPendingRefs []ReplicaRef `json:"initial_pending_refs,omitempty"`
	// InitialOperation stays once every initial replica is earned.
	InitialOperation string `json:"initial_operation,omitempty"`
	IdentityState    string `json:"identity_state,omitempty"`
	Quarantine       string `json:"quarantine,omitempty"`
}

// IdentityHeader is a schema2 volume header. Existing geometry, epoch, create and use
// fields keep their current JSON names.
type IdentityHeader struct {
	Header
	IdentitySchema    uint32       `json:"identity_schema"`
	FencedRefs        []ReplicaRef `json:"fenced_refs,omitempty"`
	PagedLegacy       bool         `json:"paged_legacy,omitempty"`
	LegacyIncarnation string       `json:"legacy_incarnation,omitempty"`
	IdentityState     string       `json:"identity_state,omitempty"`
	// Quarantine names the item whose own binding quarantined this header. QuarantinedChunks counts
	// its quarantined chunks: the volume is unavailable while either is set.
	Quarantine        string `json:"quarantine,omitempty"`
	QuarantinedChunks uint32 `json:"quarantined_chunks,omitempty"`
	SnapshotProfile   string `json:"snapshot_profile,omitempty"`
	RootProfile       string `json:"root_profile,omitempty"`
	CapacityProfile   string `json:"capacity_profile,omitempty"`
}

func (c IdentityChunk) quarantined() bool { return c.IdentityState == IdentityStateQuarantined }

func (h IdentityHeader) quarantined() bool { return h.IdentityState == IdentityStateQuarantined }

func (c IdentityChunk) moving() bool {
	return c.MovingFromRef != nil || c.MovingToRef != nil || c.MoveOperation != "" || c.MoveKind != ""
}

// Validate checks schema2 chunk authority. Quarantined records keep diagnostic provenance
// and do not invent empty refs.
func (c IdentityChunk) Validate(replicas uint32) error {
	if c.IdentitySchema != IdentitySchema {
		return fmt.Errorf("%w: chunk identity schema", ErrInvalid)
	}
	if c.IdentityState != "" && c.IdentityState != IdentityStateQuarantined {
		return fmt.Errorf("%w: chunk identity state", ErrInvalid)
	}
	if c.quarantined() {
		return nil
	}
	if replicas < 1 || replicas > 5 {
		return fmt.Errorf("%w: replicas", ErrInvalid)
	}
	if !refsSortedUnique(c.ReplicaRefs) || len(c.ReplicaRefs) == 0 || len(c.ReplicaRefs) > int(replicas)+1 {
		return fmt.Errorf("%w: replica refs", ErrInvalid)
	}
	if !refsSortedUnique(c.ISRRefs) {
		return fmt.Errorf("%w: isr refs", ErrInvalid)
	}
	for _, r := range c.ISRRefs {
		if !containsRef(c.ReplicaRefs, r) {
			return fmt.Errorf("%w: isr ref not placed", ErrInvalid)
		}
	}
	if len(c.ReleasedRefs) > MaxReleasedRefs || (len(c.ReleasedRefs) > 0 && !refsSortedUnique(c.ReleasedRefs)) {
		return fmt.Errorf("%w: released refs", ErrInvalid)
	}
	if c.moving() {
		if c.MovingFromRef == nil || c.MovingToRef == nil || !ValidOperationID(c.MoveOperation) {
			return fmt.Errorf("%w: incomplete move", ErrInvalid)
		}
		if err := c.MovingFromRef.Validate(); err != nil {
			return err
		}
		if err := c.MovingToRef.Validate(); err != nil {
			return err
		}
		switch c.MoveKind {
		case MoveKindMove:
			if c.MovingFromRef.Node == c.MovingToRef.Node {
				return fmt.Errorf("%w: move stays on one node", ErrInvalid)
			}
		case MoveKindReplacement:
			if c.MovingFromRef.Node != c.MovingToRef.Node || c.MovingFromRef.DeviceUUID == c.MovingToRef.DeviceUUID {
				return fmt.Errorf("%w: replacement refs", ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: move kind", ErrInvalid)
		}
		if len(c.InitialPendingRefs) > 0 {
			return fmt.Errorf("%w: pending initial refs with move", ErrInvalid)
		}
	} else if c.MoveKind != "" || c.MoveOperation != "" || c.MovingFromRef != nil || c.MovingToRef != nil {
		return fmt.Errorf("%w: absent move has endpoints", ErrInvalid)
	}
	if len(c.ReleasedRefs) > 0 && len(c.InitialPendingRefs) > 0 {
		return fmt.Errorf("%w: pending initial refs with release", ErrInvalid)
	}
	if c.InitialOperation != "" {
		if !ValidOperationID(c.InitialOperation) || !refsSortedUnique(c.InitialPendingRefs) ||
			len(c.InitialPendingRefs) > int(replicas) {
			return fmt.Errorf("%w: initial pending refs", ErrInvalid)
		}
		for _, r := range c.InitialPendingRefs {
			if !containsRef(c.ReplicaRefs, r) {
				return fmt.Errorf("%w: initial pending ref not placed", ErrInvalid)
			}
		}
	} else if len(c.InitialPendingRefs) > 0 {
		return fmt.Errorf("%w: initial pending refs without operation", ErrInvalid)
	}
	return nil
}

// Validate checks a schema2 header. Future snapshot/root/capacity profile names stay
// representable; they are not treated as implemented.
func (h IdentityHeader) Validate() error {
	if h.IdentitySchema != IdentitySchema {
		return fmt.Errorf("%w: header identity schema", ErrInvalid)
	}
	if !ValidID(h.ID) {
		return fmt.Errorf("%w: volume id", ErrInvalid)
	}
	if h.IdentityState != "" && h.IdentityState != IdentityStateQuarantined {
		return fmt.Errorf("%w: header identity state", ErrInvalid)
	}
	if h.LegacyIncarnation != "" && !ValidStoreUUID(h.LegacyIncarnation) {
		return fmt.Errorf("%w: legacy incarnation", ErrInvalid)
	}
	if h.FirstEpoch == 0 && h.LegacyIncarnation == "" && !h.quarantined() && !h.Creating {
		return fmt.Errorf("%w: first epoch 0 needs a legacy incarnation", ErrPrecondition)
	}
	if h.FirstEpoch != 0 && h.LegacyIncarnation != "" {
		return fmt.Errorf("%w: legacy incarnation with positive first epoch", ErrInvalid)
	}
	if len(h.FencedRefs) > MaxFenceHolders || (len(h.FencedRefs) > 0 && !refsSortedUnique(h.FencedRefs)) {
		return fmt.Errorf("%w: fenced refs", ErrInvalid)
	}
	for _, p := range []string{h.SnapshotProfile, h.RootProfile, h.CapacityProfile} {
		if p != "" && !ProfileKnown(p) {
			return fmt.Errorf("%w: unknown profile %q", ErrInvalid, p)
		}
	}
	if h.quarantined() {
		return nil
	}
	if h.Replicas < 1 || h.Replicas > 5 {
		return fmt.Errorf("%w: replicas", ErrInvalid)
	}
	return nil
}

var identityChunkFields = []string{
	"identity_schema", "replica_refs", "isr_refs", "isr_ver",
	"moving_from_ref", "moving_to_ref", "released_refs", "move_operation", "move_kind",
	"initial_pending_refs", "initial_operation", "identity_state", "quarantine",
}

var identityHeaderFields = []string{
	"id", "size_bytes", "chunk_bytes", "replicas", "min_isr", "epoch", "first_epoch",
	"target", "hold", "creating", "deleting", "create_operation", "create_spec",
	"admission_generation", "use", "identity_schema", "fenced_refs", "paged_legacy",
	"legacy_incarnation", "identity_state", "quarantine", "quarantined_chunks",
	"snapshot_profile", "root_profile", "capacity_profile",
	"failure_domain", "failure_domain_policy",
}

var legacyChunkFields = []string{"replicas", "isr", "moving"}
var legacyHeaderFields = []string{"fenced"}

// EncodeIdentityChunk writes a schema2 chunk with no legacy membership fields.
func EncodeIdentityChunk(c IdentityChunk) ([]byte, error) {
	if err := c.Validate(5); err != nil {
		return nil, err
	}
	return marshalBound(c, MaxIdentityChunkBytes, "identity chunk")
}

// DecodeIdentityChunk strictly reads a schema2 chunk. Nonempty legacy membership is corruption.
func DecodeIdentityChunk(b []byte, replicas uint32) (IdentityChunk, error) {
	if err := checkRecordBound(b, MaxIdentityChunkBytes, "identity chunk"); err != nil {
		return IdentityChunk{}, err
	}
	allowed := append(slices.Clone(identityChunkFields), legacyChunkFields...)
	fields, err := strictObject(b, allowed, []string{"identity_schema"})
	if err != nil {
		return IdentityChunk{}, fmt.Errorf("identity chunk: data loss: %w", err)
	}
	for _, name := range legacyChunkFields {
		if nonemptyRaw(fields, name) {
			return IdentityChunk{}, fmt.Errorf("identity chunk: data loss: legacy field %s", name)
		}
	}
	var c IdentityChunk
	if err := json.Unmarshal(b, &c); err != nil {
		return IdentityChunk{}, fmt.Errorf("identity chunk: data loss: %w", err)
	}
	if err := c.Validate(replicas); err != nil {
		return IdentityChunk{}, fmt.Errorf("identity chunk: data loss: %w", err)
	}
	return c, nil
}

// EncodeIdentityHeader writes a schema2 header with no legacy fenced names.
func EncodeIdentityHeader(h IdentityHeader) ([]byte, error) {
	if h.IdentitySchema != IdentitySchema {
		return nil, fmt.Errorf("%w: header identity schema", ErrInvalid)
	}
	if err := h.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(h, MaxIdentityHeaderBytes, "identity header")
}

// DecodeIdentityHeader strictly reads a schema2 header.
func DecodeIdentityHeader(b []byte) (IdentityHeader, error) {
	if err := checkRecordBound(b, MaxIdentityHeaderBytes, "identity header"); err != nil {
		return IdentityHeader{}, err
	}
	allowed := append(slices.Clone(identityHeaderFields), legacyHeaderFields...)
	fields, err := strictObject(b, allowed, []string{"id", "size_bytes", "chunk_bytes", "replicas", "min_isr", "epoch", "identity_schema"})
	if err != nil {
		return IdentityHeader{}, fmt.Errorf("identity header: data loss: %w", err)
	}
	if nonemptyRaw(fields, "fenced") {
		return IdentityHeader{}, fmt.Errorf("identity header: data loss: legacy field fenced")
	}
	var h IdentityHeader
	if err := json.Unmarshal(b, &h); err != nil {
		return IdentityHeader{}, fmt.Errorf("identity header: data loss: %w", err)
	}
	if raw, ok := fields["create_spec"]; ok {
		spec, err := DecodeCreateSpec(raw)
		if err != nil {
			return IdentityHeader{}, fmt.Errorf("identity header: data loss: %w", err)
		}
		h.CreateSpec = &spec
	}
	if raw, ok := fields["use"]; ok {
		u, err := DecodeUseAuthority(raw, h.FirstEpoch, h.Epoch)
		if err != nil {
			return IdentityHeader{}, fmt.Errorf("identity header: data loss: %w", err)
		}
		h.Use = &u
	}
	if err := h.Validate(); err != nil {
		return IdentityHeader{}, fmt.Errorf("identity header: data loss: %w", err)
	}
	return h, nil
}

// ObservedStore is a node's currently registered identity used for placement.
type ObservedStore struct {
	NodeLoad
	UUID       string
	Generation uint64
}

// PlaceRefs picks replica refs so that no two replicas of a chunk share a failure domain.
// Distinct UUIDs on one node are never independent members. A node without a verified store
// is not eligible.
func PlaceRefs(nodes []ObservedStore, room map[string]uint64, n int, replicas int, prefer string, domain FailureDomain, policy PlacementPolicy) ([][]ReplicaRef, error) {
	loads := make([]NodeLoad, 0, len(nodes))
	byID := map[string]ObservedStore{}
	for _, s := range nodes {
		if s.UUID == "" || s.Generation == 0 {
			continue
		}
		if err := (ReplicaRef{Node: s.ID, DeviceUUID: s.UUID}).Validate(); err != nil {
			return nil, err
		}
		loads = append(loads, s.NodeLoad)
		byID[s.ID] = s
	}
	placed, err := Place(loads, room, n, replicas, prefer, domain, policy)
	if errors.Is(err, ErrPlacement) {
		err = fmt.Errorf("%w%s", err, LeftOut(loads, replicas, domain, policy))
	}
	if err != nil {
		return nil, err
	}
	out := make([][]ReplicaRef, len(placed))
	for i, nodes := range placed {
		refs := make([]ReplicaRef, len(nodes))
		for j, id := range nodes {
			s := byID[id]
			refs[j] = ReplicaRef{Node: s.ID, DeviceUUID: s.UUID}
		}
		out[i] = refs
	}
	return out, nil
}

// NewIdentityChunk builds a published initial chunk: every replica is in the ISR and pending.
func NewIdentityChunk(refs []ReplicaRef, operation string) (IdentityChunk, error) {
	if !ValidOperationID(operation) {
		return IdentityChunk{}, fmt.Errorf("%w: initial operation", ErrInvalid)
	}
	sorted := SortRefs(refs)
	c := IdentityChunk{
		IdentitySchema:     IdentitySchema,
		ReplicaRefs:        sorted,
		ISRRefs:            slices.Clone(sorted),
		InitialPendingRefs: slices.Clone(sorted),
		InitialOperation:   operation,
	}
	if err := c.Validate(uint32(len(sorted))); err != nil {
		return IdentityChunk{}, err
	}
	return c, nil
}

// CheckIdentityIsrChange is the schema2 form of CheckIsrChange.
func CheckIdentityIsrChange(h *IdentityHeader, chunks []IdentityChunk, epoch uint64, changes []IdentityIsrChange) bool {
	if h == nil || epoch != h.Epoch || h.quarantined() {
		return false
	}
	seen := map[uint32]bool{}
	for i, c := range changes {
		if seen[c.Chunk] || i >= len(chunks) {
			return false
		}
		seen[c.Chunk] = true
		ch := chunks[i]
		if ch.quarantined() || len(ch.InitialPendingRefs) > 0 {
			return false
		}
		isr := SortRefs(c.NewISR)
		if ch.ISRVer != c.ExpectedVer || uint32(len(isr)) < h.MinISR {
			return false
		}
		if c.ExpectedMoveOperation != "" || ch.moving() {
			if !ch.moving() || c.ExpectedMoveOperation != ch.MoveOperation {
				return false
			}
		} else if c.ExpectedMoveOperation != "" {
			return false
		}
		replicas := ch.ReplicaRefs
		if c.ChangeReplicas {
			replicas = SortRefs(c.NewReplicas)
			if !validIdentityMove(&ch, replicas, isr) {
				return false
			}
		}
		for _, r := range isr {
			if !containsRef(replicas, r) {
				return false
			}
		}
	}
	return true
}

// IdentityIsrChange is one chunk's schema2 ChangeIsr step.
type IdentityIsrChange struct {
	Chunk                 uint32
	ExpectedVer           uint64
	NewISR                []ReplicaRef
	ChangeReplicas        bool
	NewReplicas           []ReplicaRef
	ExpectedMoveOperation string
}

func validIdentityMove(ch *IdentityChunk, replicas, isr []ReplicaRef) bool {
	if !ch.moving() || ch.MovingFromRef == nil || ch.MovingToRef == nil {
		return false
	}
	from, to := *ch.MovingFromRef, *ch.MovingToRef
	add := SortRefs(append(slices.Clone(ch.ReplicaRefs), to))
	remove := slices.DeleteFunc(slices.Clone(ch.ReplicaRefs), func(r ReplicaRef) bool { return refEqual(r, from) })
	remove = SortRefs(remove)
	return (!containsRef(ch.ReplicaRefs, to) && refsEqual(replicas, add)) ||
		(containsRef(ch.ReplicaRefs, from) && containsRef(isr, to) && refsEqual(replicas, remove))
}

func refsEqual(a, b []ReplicaRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !refEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// ApplyIdentityIsrChange applies a change CheckIdentityIsrChange accepted.
func ApplyIdentityIsrChange(chunks []IdentityChunk, changes []IdentityIsrChange) {
	for i, c := range changes {
		chunks[i].ISRRefs = SortRefs(c.NewISR)
		chunks[i].ISRVer++
		if c.ChangeReplicas {
			if chunks[i].moving() && chunks[i].MovingFromRef != nil &&
				!containsRef(c.NewReplicas, *chunks[i].MovingFromRef) {
				from := *chunks[i].MovingFromRef
				chunks[i].MovingFromRef = nil
				chunks[i].MovingToRef = nil
				chunks[i].MoveOperation = ""
				chunks[i].MoveKind = ""
				if !containsRef(chunks[i].ReleasedRefs, from) {
					chunks[i].ReleasedRefs = SortRefs(append(chunks[i].ReleasedRefs, from))
				}
			}
			chunks[i].ReplicaRefs = SortRefs(c.NewReplicas)
		}
	}
}

// CheckIdentityMove reports whether an ordinary move of from to to may be requested.
func CheckIdentityMove(ch *IdentityChunk, from, to ReplicaRef) bool {
	return ch != nil && IdentityMoveRefusal(ch, 0, from, to) == ""
}

// IdentityMoveRefusal is why a move of the chunk of the index given may not be requested, or ""
// (docs/issues/13, S2).
func IdentityMoveRefusal(ch *IdentityChunk, chunk uint32, from, to ReplicaRef) string {
	switch {
	case ch.quarantined():
		return "chunk quarantined"
	case ch.moving():
		return "a move is pending"
	case len(ch.InitialPendingRefs) > 0:
		return "initial replicas are not complete"
	case from.Validate() != nil || to.Validate() != nil || from.Node == to.Node:
		return "the source and the destination are not two valid stores of two nodes"
	case !containsRef(ch.ReplicaRefs, from):
		return fmt.Sprintf("node %s holds no replica of chunk %d", from.Node, chunk)
	case nodeOfRefs(ch.ReplicaRefs, to.Node):
		return fmt.Sprintf("node %s holds a replica of chunk %d", to.Node, chunk)
	case containsRef(ch.ReleasedRefs, to):
		return fmt.Sprintf("node %s releases chunk %d", to.Node, chunk)
	case len(ch.ReleasedRefs) >= MaxReleasedRefs:
		// The drop that ends the move releases its source, so there must be room for it.
		return fmt.Sprintf("holding %d releases of chunk %d", len(ch.ReleasedRefs), chunk)
	}
	return ""
}

// ConfirmRelease removes a release whose copy its store has deleted. It reports whether the chunk
// named one.
func ConfirmRelease(ch *IdentityChunk, ref ReplicaRef) bool {
	if ch == nil || ch.quarantined() || !containsRef(ch.ReleasedRefs, ref) {
		return false
	}
	ch.ReleasedRefs = slices.DeleteFunc(slices.Clone(ch.ReleasedRefs), func(r ReplicaRef) bool { return refEqual(r, ref) })
	return true
}

// ApplyIdentityMove records a move CheckIdentityMove accepted.
func ApplyIdentityMove(ch *IdentityChunk, from, to ReplicaRef, operation string) error {
	if !CheckIdentityMove(ch, from, to) || !ValidOperationID(operation) {
		return fmt.Errorf("%w: move", ErrInvalid)
	}
	ch.MovingFromRef = &from
	ch.MovingToRef = &to
	ch.MoveOperation = operation
	ch.MoveKind = MoveKindMove
	return nil
}

// CheckReplace reports whether a same-node store replacement may start.
func CheckReplace(h *IdentityHeader, ch *IdentityChunk, oldRef, newRef ReplicaRef, observed ReplicaRef, generation, expectedGeneration uint64) error {
	if h == nil || ch == nil || h.quarantined() || ch.quarantined() {
		return fmt.Errorf("%w: quarantined", ErrPrecondition)
	}
	if err := oldRef.Validate(); err != nil {
		return err
	}
	if err := newRef.Validate(); err != nil {
		return err
	}
	if oldRef.Node != newRef.Node || oldRef.DeviceUUID == newRef.DeviceUUID {
		return fmt.Errorf("%w: replacement refs", ErrInvalid)
	}
	if !refEqual(observed, newRef) || generation == 0 || generation != expectedGeneration {
		return fmt.Errorf("%w: destination lifetime", ErrPrecondition)
	}
	if ch.moving() || len(ch.InitialPendingRefs) > 0 {
		return fmt.Errorf("%w: conflicting operation", ErrPrecondition)
	}
	if !containsRef(ch.ReplicaRefs, oldRef) || containsRef(ch.ISRRefs, oldRef) {
		return fmt.Errorf("%w: old ref not excluded", ErrPrecondition)
	}
	if containsRef(ch.ReplicaRefs, newRef) || containsRef(ch.ReleasedRefs, newRef) {
		return fmt.Errorf("%w: conflicting new ref", ErrPrecondition)
	}
	if len(ch.ReleasedRefs) >= MaxReleasedRefs {
		return fmt.Errorf("%w: %d earlier copies not yet deleted", ErrPrecondition, len(ch.ReleasedRefs))
	}
	if uint32(len(ch.ISRRefs)) < h.MinISR {
		return fmt.Errorf("%w: no surviving ISR", ErrPrecondition)
	}
	return nil
}

// ApplyReplace records a replacement CheckReplace accepted. Old charges stay until exact cleanup.
func ApplyReplace(ch *IdentityChunk, oldRef, newRef ReplicaRef, operation string) error {
	if ch == nil || !ValidOperationID(operation) {
		return fmt.Errorf("%w: replacement", ErrInvalid)
	}
	ch.MovingFromRef = &oldRef
	ch.MovingToRef = &newRef
	ch.MoveOperation = operation
	ch.MoveKind = MoveKindReplacement
	return nil
}

// ConsumeInitial removes one exact pending ref after durable create/fence. It never refills.
func ConsumeInitial(ch *IdentityChunk, ref ReplicaRef, operation string) error {
	if ch == nil || ch.InitialOperation != operation || !containsRef(ch.InitialPendingRefs, ref) {
		return fmt.Errorf("%w: initial authority", ErrPrecondition)
	}
	ch.InitialPendingRefs = slices.DeleteFunc(slices.Clone(ch.InitialPendingRefs), func(r ReplicaRef) bool {
		return refEqual(r, ref)
	})
	if len(ch.InitialPendingRefs) == 0 {
		ch.InitialPendingRefs = nil
	}
	return nil
}

// ObservedLost reports that a placed ref is not the node's current store. Membership stays.
func ObservedLost(placed ReplicaRef, observed ReplicaRef, observedGeneration uint64) bool {
	return placed.Node == observed.Node && (placed.DeviceUUID != observed.DeviceUUID || observedGeneration == 0)
}
