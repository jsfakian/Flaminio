// Package domain holds the metadata service's state transitions (docs/replication-protocol.md
// §2), with no storage or RPC. The Rust reference model is
// dataplane/crates/flaminio-repl/src/meta.rs; both replay the vectors in
// meta/testdata/isr-vectors.jsonl.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"

	"github.com/flaminio/flaminio/pkg/geometry"
)

// MaxChangesPerRequest bounds one ChangeIsr request, so that it fits one etcd transaction.
const MaxChangesPerRequest = 64

// Chunk is the placement and ISR of one chunk.
type Chunk struct {
	// Nodes that hold a replica, in placement order.
	Replicas []string `json:"replicas"`
	// In-sync replicas, sorted.
	ISR []string `json:"isr"`
	// Incremented on every ISR change, and on every change of Replicas.
	ISRVer uint64 `json:"isr_ver"`
	// A requested move, until the target completes it.
	Moving *Move `json:"moving,omitempty"`
}

// Move is a requested move of a chunk's replica (docs/replication-protocol.md §7, moves).
type Move struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// MaxCreateIdentityBytes bounds the canonical create-identity encoding (docs/issues/76).
const MaxCreateIdentityBytes = 1024

// MaxCreateRecordBytes bounds one root, header or plan/chunk JSON value at admission and reread.
const MaxCreateRecordBytes = 8192

// Header is everything about a volume except its chunks.
type Header struct {
	ID         string `json:"id"`
	SizeBytes  uint64 `json:"size_bytes"`
	ChunkBytes uint64 `json:"chunk_bytes"`
	Replicas   uint32 `json:"replicas"`
	MinISR     uint32 `json:"min_isr"`
	Epoch      uint64 `json:"epoch"`
	// The volume's first epoch: the store revision of the claim that created it, above every
	// epoch an earlier volume of its name reached (docs/issues/30). 0 for a volume created before
	// it was recorded.
	FirstEpoch uint64 `json:"first_epoch,omitempty"`
	Target     string `json:"target,omitempty"`
	// Hold is empty, HoldUnheld or HoldMaintenance (docs/issues/17). See Held.
	Hold string `json:"hold,omitempty"`
	// True until every chunk record is written.
	Creating bool `json:"creating,omitempty"`
	// True once a deletion has begun: the volume no longer exists for any other operation, and
	// its chunks' replicas can no longer change (docs/issues/8).
	Deleting bool `json:"deleting,omitempty"`
	// CreateOperation is the durable operation id that admitted this incarnation (docs/issues/76).
	// Retained after visibility.
	CreateOperation string `json:"create_operation,omitempty"`
	// CreateSpec is the normalized full create identity. Retained after visibility. Absent on
	// legacy headers (scalar matching only).
	CreateSpec *CreateSpec `json:"create_spec,omitempty"`
	// AdmissionGeneration is the placement-gate revision the winning create claim compared
	// (docs/issues/78). Unchanged through creation/recovery, finalization, attach and deletion.
	// Legacy absence is 0; new admissions never record 0.
	AdmissionGeneration int64 `json:"admission_generation,omitempty"`
	// Use is permanent authority for this incarnation. Legacy absence means Unknown.
	Use *UseAuthority `json:"use,omitempty"`
	// FailureDomain and FailureDomainPolicy are the level and policy the creation asked for, in
	// the request's words, defaults included (docs/issues/18). Placement reads them. Absent on a
	// volume created before they were recorded, though its CreateSpec may name them: its chunks
	// were placed before Place left out nodes without a label.
	FailureDomain       string `json:"failure_domain,omitempty"`
	FailureDomainPolicy string `json:"failure_domain_policy,omitempty"`
}

// Placement is the volume's recorded failure-domain level and policy: node and strict if absent.
func (h *Header) Placement() (FailureDomain, PlacementPolicy, error) {
	level, err := ParseFailureDomain(h.FailureDomain)
	if err != nil {
		return 0, 0, err
	}
	policy, err := ParsePlacementPolicy(h.FailureDomainPolicy)
	return level, policy, err
}

// ChunkCount is the number of chunks the volume is split into.
func (h *Header) ChunkCount() (int, error) {
	n, err := geometry.Admit(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR)
	if err != nil {
		return 0, fmt.Errorf("unsupported volume geometry: %w", err)
	}
	return int(n), nil // Admission bounds n to at most 65,536 on every platform.
}

// Volume is a header with its chunks.
type Volume struct {
	Header
	Chunks []Chunk
}

// IsrChange is one chunk's part of a ChangeIsr request.
type IsrChange struct {
	Chunk       uint32
	ExpectedVer uint64
	NewISR      []string
	// For a move's steps only: the new replica set (ChangeReplicas set).
	ChangeReplicas bool
	NewReplicas    []string
}

var (
	ErrInvalid  = errors.New("invalid argument")
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
	// ErrPlacement means there are not enough live nodes for the requested replicas.
	ErrPlacement = errors.New("not enough nodes for placement")
	// ErrCapacity means the nodes exist but have no room left.
	ErrCapacity = errors.New("not enough capacity")
	// ErrCollision starts the message of a move refused by its volume's failure domain, followed by
	// ": ". The drain tells that refusal from the other failed preconditions by it (docs/issues/18).
	ErrCollision = errors.New("failure domain collision")
	// ErrNotTarget: a call that requires the node to be the volume's target.
	ErrNotTarget = errors.New("not the volume's target")
)

// DestinationRefusal starts the message of a move's failed precondition that concerns its
// destination, whatever the volume. The drain tries that destination for no other chunk of a step;
// any other failed precondition concerns the volume alone (docs/issues/18, S14).
const DestinationRefusal = "destination "

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// ValidID reports whether s may name a volume or a node.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Topology label keys nodes register (ARCHITECTURE §4, docs/followups.md §4).
const (
	LabelZone = "topology.kubernetes.io/zone"
	LabelRack = "flaminio.io/rack"
)

// FailureDomain is the topology level that replicas of one chunk must be spread across.
type FailureDomain int

const (
	DomainNode FailureDomain = iota
	DomainRack
	DomainZone
)

// PlacementPolicy controls what happens when the topology is short of distinct domains.
type PlacementPolicy int

const (
	// PolicyStrict refuses placement if there are not enough distinct domains at the
	// requested level.
	PolicyStrict PlacementPolicy = iota
	// PolicyBestEffort falls back a level (zone→rack→node) until placement is possible.
	PolicyBestEffort
)

// ParseFailureDomain reads a StorageClass / API value (node|rack|zone). Empty means node.
func ParseFailureDomain(s string) (FailureDomain, error) {
	switch s {
	case "", "node":
		return DomainNode, nil
	case "rack":
		return DomainRack, nil
	case "zone":
		return DomainZone, nil
	default:
		return 0, fmt.Errorf("%w: failure domain %q", ErrInvalid, s)
	}
}

// ParsePlacementPolicy reads a StorageClass / API value (strict|bestEffort). Empty means strict.
func ParsePlacementPolicy(s string) (PlacementPolicy, error) {
	switch s {
	case "", "strict":
		return PolicyStrict, nil
	case "bestEffort":
		return PolicyBestEffort, nil
	default:
		return 0, fmt.Errorf("%w: failure domain policy %q", ErrInvalid, s)
	}
}

func (d FailureDomain) String() string {
	switch d {
	case DomainRack:
		return "rack"
	case DomainZone:
		return "zone"
	default:
		return "node"
	}
}

func (p PlacementPolicy) String() string {
	if p == PolicyBestEffort {
		return "bestEffort"
	}
	return "strict"
}

// Spec is what CreateVolume asks for.
type Spec struct {
	ID         string
	SizeBytes  uint64
	ChunkBytes uint64
	Replicas   uint32
	MinISR     uint32
	// Optional: a node to hold a replica of every chunk.
	PreferNode string
	Domain     FailureDomain
	Policy     PlacementPolicy
	UseProfile UseProfile
	QoS        QoS
}

// CreateSpec is the canonical create identity persisted with an operation (docs/issues/76).
// PreferNode is empty or a ValidID; Domain/Policy use their normalized defaults.
type CreateSpec struct {
	SizeBytes  uint64          `json:"size_bytes"`
	ChunkBytes uint64          `json:"chunk_bytes"`
	Replicas   uint32          `json:"replicas"`
	MinISR     uint32          `json:"min_isr"`
	PreferNode string          `json:"prefer_node,omitempty"`
	Domain     FailureDomain   `json:"failure_domain"`
	Policy     PlacementPolicy `json:"failure_domain_policy"`
	UseProfile UseProfile      `json:"use_profile"`
	// Absent when unlimited.
	QoS QoS `json:"qos,omitzero"`
}

// CreateSpecFrom builds the normalized create identity from a validated Spec.
func CreateSpecFrom(s Spec) CreateSpec {
	return CreateSpec{
		SizeBytes: s.SizeBytes, ChunkBytes: s.ChunkBytes, Replicas: s.Replicas, MinISR: s.MinISR,
		PreferNode: s.PreferNode, Domain: s.Domain, Policy: s.Policy, UseProfile: s.UseProfile,
		QoS: s.QoS,
	}
}

// Equal reports whether two create identities match.
func (a CreateSpec) Equal(b CreateSpec) bool {
	return a == b
}

// ScalarEqual is the legacy visible-header comparison (size/chunk/replicas/minISR only).
func (a CreateSpec) ScalarEqual(b CreateSpec) bool {
	return a.SizeBytes == b.SizeBytes && a.ChunkBytes == b.ChunkBytes &&
		a.Replicas == b.Replicas && a.MinISR == b.MinISR
}

// Validate checks the persisted identity's grammar, including the pre-admission scalar rules.
// Supported geometry is checked separately so an older, well-formed identity can be refused
// without being mistaken for corruption.
func (c CreateSpec) Validate() error {
	if c.SizeBytes == 0 || c.SizeBytes%geometry.BlockBytes != 0 ||
		c.ChunkBytes < geometry.MinChunkBytes || c.ChunkBytes&(c.ChunkBytes-1) != 0 ||
		c.Replicas < 1 || c.Replicas > 5 || c.MinISR < 1 || c.MinISR > c.Replicas ||
		c.Domain < DomainNode || c.Domain > DomainZone ||
		(c.Policy != PolicyStrict && c.Policy != PolicyBestEffort) || c.UseProfile > UseProfileExt4 {
		return fmt.Errorf("%w: create identity parameters", ErrInvalid)
	}
	if c.PreferNode != "" && !ValidID(c.PreferNode) {
		return fmt.Errorf("%w: prefer node", ErrInvalid)
	}
	if err := c.QoS.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("%w: create identity", ErrInvalid)
	}
	if len(b) > MaxCreateIdentityBytes {
		return fmt.Errorf("%w: create identity exceeds %d bytes", ErrInvalid, MaxCreateIdentityBytes)
	}
	return nil
}

// DecodeCreateSpec strictly decodes a persisted create identity.
func DecodeCreateSpec(b []byte) (CreateSpec, error) {
	if len(b) > MaxCreateIdentityBytes {
		return CreateSpec{}, fmt.Errorf("create identity: data loss: exceeds %d bytes", MaxCreateIdentityBytes)
	}
	fields, err := strictObject(b, []string{"size_bytes", "chunk_bytes", "replicas", "min_isr", "prefer_node", "failure_domain", "failure_domain_policy", "use_profile", "qos"},
		[]string{"size_bytes", "chunk_bytes", "replicas", "min_isr", "failure_domain", "failure_domain_policy"})
	if err != nil {
		return CreateSpec{}, fmt.Errorf("create identity: data loss: %w", err)
	}
	qos, hasQoS := fields["qos"]
	if hasQoS {
		if _, err := strictObject(qos, []string{"iops", "bytes_per_second", "burst_iops", "burst_bytes"}, nil); err != nil {
			return CreateSpec{}, fmt.Errorf("create identity: data loss: qos: %w", err)
		}
	}
	var c CreateSpec
	if err := json.Unmarshal(b, &c); err != nil {
		return CreateSpec{}, fmt.Errorf("create identity: data loss: %w", err)
	}
	// A missing additive use_profile is the old immutable Unknown identity.
	if err := c.Validate(); err != nil {
		return CreateSpec{}, fmt.Errorf("create identity: data loss: %w", err)
	}
	if hasQoS && !c.QoS.Limited() {
		return CreateSpec{}, fmt.Errorf("create identity: data loss: qos without a limit")
	}
	return c, nil
}

// Validate checks a volume specification.
func (s *Spec) Validate() error {
	switch {
	case !ValidID(s.ID):
		return fmt.Errorf("%w: volume id %q", ErrInvalid, s.ID)
	case s.Domain < DomainNode || s.Domain > DomainZone:
		return fmt.Errorf("%w: failure domain", ErrInvalid)
	case s.Policy != PolicyStrict && s.Policy != PolicyBestEffort:
		return fmt.Errorf("%w: failure domain policy", ErrInvalid)
	case s.PreferNode != "" && !ValidID(s.PreferNode):
		return fmt.Errorf("%w: prefer node", ErrInvalid)
	}
	if _, err := geometry.Admit(s.SizeBytes, s.ChunkBytes, s.Replicas, s.MinISR); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := CreateSpecFrom(*s).Validate(); err != nil {
		return err
	}
	return nil
}

// NewVolume builds an unattached volume with every replica in the ISR.
func NewVolume(s Spec, placement [][]string) *Volume {
	// Only this new-empty constructor establishes fresh authority. Recovery never calls
	// it to replace a retained header's authority.
	u, _ := InitialUse(s.UseProfile, UseNewEmptyVolume) // Spec is validated by admission.
	v := &Volume{Header: Header{
		ID: s.ID, SizeBytes: s.SizeBytes, ChunkBytes: s.ChunkBytes,
		Replicas: s.Replicas, MinISR: s.MinISR, Use: &u,
		FailureDomain: s.Domain.String(), FailureDomainPolicy: s.Policy.String(),
	}}
	for _, p := range placement {
		v.Chunks = append(v.Chunks, Chunk{Replicas: slices.Clone(p), ISR: sortedSet(p)})
	}
	return v
}

// Start sets the volume's epoch and first epoch to first, before its first attach.
func (h *Header) Start(first uint64) {
	h.Epoch = first
	h.FirstEpoch = first
}

// The marks of a volume with a target that no client holds (docs/issues/17). A held volume has
// none: an instance that does not know the field refuses a header with one.
const (
	// HoldUnheld: the client's attach on the target has ended.
	HoldUnheld = "unheld"
	// HoldMaintenance: the target is a maintenance target.
	HoldMaintenance = "maintenance"
)

// held also counts a mark this version does not know.
func held(target, hold string) bool {
	return target != "" && hold != HoldUnheld && hold != HoldMaintenance
}

// Held reports whether a client's attach stands. It does on a record with a target that predates
// the marks.
func (h *Header) Held() bool { return held(h.Target, h.Hold) }

// Maintenance reports whether the target is a maintenance target.
func (h *Header) Maintenance() bool { return h.Hold == HoldMaintenance }

// Attach makes node the volume's target for a client, under a new epoch. UsePlan.advance is the
// same row for the calls that also admit a use.
func (h *Header) Attach(node string) {
	h.Epoch++
	h.Target, h.Hold = node, ""
}

// Publish is Attach, except that it changes nothing if a client already holds the volume on node.
func (h *Header) Publish(node string) {
	if !h.Held() || h.Target != node {
		h.Attach(node)
	}
}

// Restart is Attach by the target's own node. Like the transitions below, it reports whether it
// applied, and changes nothing if not.
func (h *Header) Restart(node string) bool {
	if h.Target != node {
		return false
	}
	h.Attach(node)
	return true
}

// Unhold records that the client's attach on node has ended. A private initialization belongs to
// its epoch, which the next attach would change: its volume stays held until it finishes.
func (h *Header) Unhold(node string) bool {
	if !h.Held() || h.Target != node || h.Use.initializing() {
		return false
	}
	h.Hold = HoldUnheld
	return true
}

// AttachMaintenance makes node the maintenance target of a volume no client holds.
func (h *Header) AttachMaintenance(node string) bool {
	if h.Held() {
		return false
	}
	h.Attach(node)
	h.Hold = HoldMaintenance
	return true
}

// StartMaintenance takes a new epoch for the maintenance target.
func (h *Header) StartMaintenance(node string) bool {
	if !h.Maintenance() || h.Target != node {
		return false
	}
	h.Epoch++
	return true
}

// EndMaintenance ends the maintenance that node has at epoch.
func (h *Header) EndMaintenance(node string, epoch uint64) bool {
	if !h.Maintenance() || h.Target != node || h.Epoch != epoch {
		return false
	}
	h.Hold = HoldUnheld
	return true
}

// CheckIsrChange reports whether a ChangeIsr request is valid against the volume: the epoch is
// current, each chunk appears once and has the expected version, and each new ISR is a set of
// the chunk's replicas no smaller than the minimum. chunks holds the named chunks only, in
// request order.
func CheckIsrChange(h *Header, chunks []Chunk, epoch uint64, changes []IsrChange) bool {
	if epoch != h.Epoch {
		return false
	}
	seen := map[uint32]bool{}
	for i, c := range changes {
		if seen[c.Chunk] {
			return false
		}
		seen[c.Chunk] = true
		ch := chunks[i]
		isr := sortedSet(c.NewISR)
		if ch.ISRVer != c.ExpectedVer || uint32(len(isr)) < h.MinISR {
			return false
		}
		replicas := ch.Replicas
		if c.ChangeReplicas {
			replicas = c.NewReplicas
			if !validMove(&ch, c.NewReplicas, isr) {
				return false
			}
		}
		for _, n := range isr {
			if !slices.Contains(replicas, n) {
				return false
			}
		}
	}
	return true
}

// validMove reports whether a replica-set change carries out the chunk's requested move: it
// adds the destination, or removes the source once the destination is in the new ISR.
func validMove(ch *Chunk, replicas, isr []string) bool {
	if ch.Moving == nil {
		return false
	}
	from, to := ch.Moving.From, ch.Moving.To
	add := append(slices.Clone(ch.Replicas), to)
	remove := slices.DeleteFunc(slices.Clone(ch.Replicas), func(n string) bool { return n == from })
	return (!slices.Contains(ch.Replicas, to) && slices.Equal(replicas, add)) ||
		(slices.Contains(ch.Replicas, from) && slices.Contains(isr, to) && slices.Equal(replicas, remove))
}

// ApplyIsrChange applies a change that CheckIsrChange accepted, to the named chunks. A change
// that drops a move's source completes the move.
func ApplyIsrChange(chunks []Chunk, changes []IsrChange) {
	for i, c := range changes {
		chunks[i].ISR = sortedSet(c.NewISR)
		chunks[i].ISRVer++
		if c.ChangeReplicas {
			if m := chunks[i].Moving; m != nil && !slices.Contains(c.NewReplicas, m.From) {
				chunks[i].Moving = nil
			}
			chunks[i].Replicas = slices.Clone(c.NewReplicas)
		}
	}
}

// CheckMove reports whether a move of the chunk's replica on from to to may be requested:
// from holds a replica, to does not, and no move is pending.
func CheckMove(ch *Chunk, from, to string) bool {
	return slices.Contains(ch.Replicas, from) && !slices.Contains(ch.Replicas, to) && ch.Moving == nil
}

// ApplyMove records a move that CheckMove accepted. Only the target carries it out.
func ApplyMove(ch *Chunk, from, to string) {
	ch.Moving = &Move{From: from, To: to}
}

func sortedSet(s []string) []string {
	out := slices.Clone(s)
	sort.Strings(out)
	return slices.Compact(out)
}

// NodeLoad is a candidate node for placement with the number of replicas it already holds.
type NodeLoad struct {
	ID       string
	Replicas int
	Zone     string
	Rack     string
}

// LoadFromLabels builds a NodeLoad from a node's id, current replica count and registered labels.
func LoadFromLabels(id string, replicas int, labels map[string]string) NodeLoad {
	n := NodeLoad{ID: id, Replicas: replicas}
	if labels != nil {
		n.Zone = labels[LabelZone]
		n.Rack = labels[LabelRack]
	}
	return n
}

// domainKey is the failure-domain identity of n at level. Missing rack/zone labels share one
// empty domain at that level, so a short topology is visible to placement.
func (n NodeLoad) domainKey(level FailureDomain) string {
	switch level {
	case DomainZone:
		return "z:" + n.Zone
	case DomainRack:
		return "r:" + n.Rack
	default:
		return "n:" + n.ID
	}
}

// label is n's failure-domain label at level, or its id at node. Empty at rack or zone: unknown.
func (n NodeLoad) label(level FailureDomain) string {
	switch level {
	case DomainZone:
		return n.Zone
	case DomainRack:
		return n.Rack
	default:
		return n.ID
	}
}

// Collision reports the first of staying, a chunk's replicas that a move leaves in place, that
// shares to's failure domain at level, and that domain's label. Nodes without the label share one
// domain, as in Place.
func Collision(level FailureDomain, to NodeLoad, staying []NodeLoad) (with, value string, ok bool) {
	for _, n := range staying {
		if n.domainKey(level) == to.domainKey(level) {
			return n.ID, n.label(level), true
		}
	}
	return "", "", false
}

// Strict says why a strict volume at level refuses a move to to beside staying; empty if it does
// not. At rack and zone, a node without the label is in no known domain: it joins no staying
// replica, and none joins it (docs/issues/18, S5).
func Strict(level FailureDomain, to NodeLoad, staying []NodeLoad) string {
	if len(staying) == 0 {
		return ""
	}
	for _, n := range staying {
		if n.label(level) == "" {
			return fmt.Sprintf("replica %q has no %s label", n.ID, level)
		}
	}
	if to.label(level) == "" {
		return fmt.Sprintf("destination %q has no %s label", to.ID, level)
	}
	if with, value, ok := Collision(level, to, staying); ok {
		return fmt.Sprintf("destination %q shares %s %q with replica %q", to.ID, level, value, with)
	}
	return ""
}

// leftOut reports whether Place puts no replica on n: under strict at rack or zone, with two
// replicas or more, a node without that label.
func leftOut(n NodeLoad, replicas int, level FailureDomain, policy PlacementPolicy) bool {
	return policy == PolicyStrict && replicas >= 2 && n.label(level) == ""
}

// LeftOut is the end of the message of a placement that Place refused because too few nodes have
// the level's label: how many it left out. Empty for every other outcome.
func LeftOut(nodes []NodeLoad, replicas int, level FailureDomain, policy PlacementPolicy) string {
	kept := slices.DeleteFunc(slices.Clone(nodes), func(n NodeLoad) bool { return leftOut(n, replicas, level, policy) })
	out := len(nodes) - len(kept)
	if out == 0 || len(nodes) < replicas || distinctDomains(kept, level) >= replicas {
		return ""
	}
	return fmt.Sprintf("; %d nodes without a %s label left out", out, level)
}

func distinctDomains(nodes []NodeLoad, level FailureDomain) int {
	seen := map[string]struct{}{}
	for _, n := range nodes {
		seen[n.domainKey(level)] = struct{}{}
	}
	return len(seen)
}

// resolveDomain picks the level to place at: the requested one, or the next lower under
// bestEffort when there are not enough distinct domains.
func resolveDomain(nodes []NodeLoad, replicas int, want FailureDomain, policy PlacementPolicy) (FailureDomain, error) {
	for level := want; ; level-- {
		if distinctDomains(nodes, level) >= replicas {
			return level, nil
		}
		if policy == PolicyStrict || level == DomainNode {
			return 0, fmt.Errorf("%w: %d distinct %s domains, %d replicas", ErrPlacement, distinctDomains(nodes, level), level, replicas)
		}
	}
}

// Place picks replica nodes for each of n chunks so that no two replicas of a chunk share a
// failure domain at the resolved level (ARCHITECTURE §8.2, §9). It prefers the least loaded
// eligible nodes, so a volume's chunks spread. If prefer is one of the nodes, every chunk has
// its first replica there. Under PolicyBestEffort, a short topology falls back rack→node or
// zone→rack→node. Under PolicyStrict at rack or zone, two replicas or more never use a node
// without that label (docs/issues/18, S5).
//
// room is how many copies each node may take; a node not in it takes none. One without room still
// counts as a domain, so a full zone refuses the volume and bestEffort does not fall back. prefer is
// ignored unless it has room for every chunk (docs/issues/72, S5).
func Place(nodes []NodeLoad, room map[string]uint64, n int, replicas int, prefer string, domain FailureDomain, policy PlacementPolicy) ([][]string, error) {
	if len(nodes) < replicas {
		return nil, fmt.Errorf("%w: %d live nodes, %d replicas", ErrPlacement, len(nodes), replicas)
	}
	nodes = slices.DeleteFunc(slices.Clone(nodes), func(n NodeLoad) bool { return leftOut(n, replicas, domain, policy) })
	level, err := resolveDomain(nodes, replicas, domain, policy)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(nodes, func(x NodeLoad) bool { return x.ID == prefer }) || room[prefer] < uint64(n) {
		prefer = ""
	}
	// n chunks fit exactly if the domains' rooms, each of use for one replica of a chunk, are enough.
	domains := map[string]uint64{}
	for _, x := range nodes {
		d := x.domainKey(level)
		domains[d] = min(uint64(n), domains[d]+min(uint64(n), room[x.ID]))
	}
	var fit uint64
	for _, d := range domains {
		fit += d
	}
	if fit < uint64(n)*uint64(replicas) {
		return nil, noRoom(replicas, level)
	}
	out, err := placeChunks(nodes, room, n, replicas, prefer, level, false)
	if errors.Is(err, ErrCapacity) {
		// By load, the nodes that others need as partners may fill first. By room, whatever fits is found.
		return placeChunks(nodes, room, n, replicas, prefer, level, true)
	}
	return out, err
}

func placeChunks(nodes []NodeLoad, room map[string]uint64, n, replicas int, prefer string, level FailureDomain, byRoom bool) ([][]string, error) {
	byID, domains := map[string]int{}, make([]string, len(nodes))
	for i, x := range nodes {
		byID[x.ID] = i
		domains[i] = x.domainKey(level)
	}
	load := slices.Clone(nodes)
	left := map[string]uint64{}
	for _, x := range nodes {
		left[x.ID] = room[x.ID]
	}
	var domainLeft map[string]uint64
	if byRoom {
		domainLeft = map[string]uint64{}
		for i, x := range nodes {
			domainLeft[domains[i]] += min(room[x.ID], uint64(n)) // no node takes more
		}
	}
	out := make([][]string, 0, n)
	for range n {
		p, err := placeChunk(load, domains, left, domainLeft, replicas, prefer, level)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
		for _, id := range p {
			load[byID[id]].Replicas++
			left[id]--
			if byRoom {
				domainLeft[domains[byID[id]]]--
			}
		}
	}
	return out, nil
}

func noRoom(replicas int, level FailureDomain) error {
	return fmt.Errorf("%w: %d replicas across %s domains", ErrCapacity, replicas, level)
}

// Unlimited gives every node room without end.
func Unlimited(nodes []NodeLoad) map[string]uint64 {
	room := map[string]uint64{}
	for _, n := range nodes {
		room[n.ID] = math.MaxUint64
	}
	return room
}

// placeChunk chooses replicas distinct nodes with room left whose domains at level do not collide: the
// least loaded, or, given domainLeft, those of the domains with the most room left. domains is each
// node's.
func placeChunk(nodes []NodeLoad, domains []string, left, domainLeft map[string]uint64, replicas int, prefer string, level FailureDomain) ([]string, error) {
	roomOf := make([]uint64, len(nodes))
	if domainLeft != nil {
		for i, d := range domains {
			roomOf[i] = domainLeft[d]
		}
	}
	order := make([]int, len(nodes))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		i, j := order[a], order[b]
		if (nodes[i].ID == prefer) != (nodes[j].ID == prefer) {
			return nodes[i].ID == prefer
		}
		if roomOf[i] != roomOf[j] {
			return roomOf[i] > roomOf[j]
		}
		if nodes[i].Replicas != nodes[j].Replicas {
			return nodes[i].Replicas < nodes[j].Replicas
		}
		return nodes[i].ID < nodes[j].ID
	})
	used := map[string]struct{}{}
	full := false
	p := make([]string, 0, replicas)
	for _, i := range order {
		if len(p) == replicas {
			break
		}
		d := domains[i]
		if _, ok := used[d]; ok {
			continue
		}
		if left[nodes[i].ID] == 0 {
			full = true
			continue
		}
		used[d] = struct{}{}
		p = append(p, nodes[i].ID)
	}
	if len(p) < replicas && full {
		return nil, noRoom(replicas, level)
	}
	if len(p) < replicas {
		return nil, fmt.Errorf("%w: could not spread %d replicas across %s domains", ErrPlacement, replicas, level)
	}
	return p, nil
}
