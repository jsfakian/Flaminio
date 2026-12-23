package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
)

// UseProfile is both a canonical create identity and, separately, a permanent effective
// use. It never asserts that existing bytes are blank.
type UseProfile uint8

const (
	UseProfileUnknown UseProfile = iota
	UseProfileRaw
	UseProfileExt4
)

// UseState values match the additive initialization API's ordered states.
type UseState uint8

const (
	UseUnknown UseState = iota
	UseSealedRaw
	UseFreshFs
	UseReserved
	UseStarted
	UseReadyFs
)

const MaxUseAuthorityBytes = 1024

var (
	ErrUseConflict = errors.New("use authority precondition failed")
	ErrUseChanged  = errors.New("use authority snapshot changed")
	operationUUID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// ValidInitializationOperation accepts only the contract's canonical lowercase UUIDv4.
func ValidInitializationOperation(operation string) bool { return operationUUID.MatchString(operation) }

// UseAuthority is a bounded per-incarnation record, retained after cleanup and Finish.
// Every metadata admission path enforces it before issuing ordinary credentials.
type UseAuthority struct {
	Schema      uint8      `json:"schema"`
	Profile     UseProfile `json:"profile"`
	State       UseState   `json:"state"`
	Operation   string     `json:"op"`
	Node        string     `json:"node"`
	Epoch       uint64     `json:"epoch"`
	TargetNonce []byte     `json:"target_nonce"`
}

// UseOrigin identifies positive new-volume evidence. Import, restore, clone and legacy
// recovery must explicitly use an origin other than UseNewEmptyVolume.
type UseOrigin uint8

const (
	UseNewEmptyVolume UseOrigin = iota
	UseImportedVolume
	UseRestoredVolume
	UseClonedVolume
	UseLegacyVolume
)

// InitialUse is only for the initial hidden creating transaction. There is deliberately no
// transition that resets an existing authority to FreshFs. Nonfresh origins force Unknown.
func InitialUse(profile UseProfile, origin UseOrigin) (UseAuthority, error) {
	if profile > UseProfileExt4 || origin > UseLegacyVolume {
		return UseAuthority{}, fmt.Errorf("%w: use profile or origin", ErrInvalid)
	}
	u := UseAuthority{Schema: 1}
	if origin == UseNewEmptyVolume {
		u.Profile = profile
		switch profile {
		case UseProfileRaw:
			u.State = UseSealedRaw
		case UseProfileExt4:
			u.State = UseFreshFs
		}
	}
	return u, nil
}

// UseSnapshot contains all authority relevant to a conditional transaction. Revision is
// storage-internal and must be compared along with incarnation, epoch and lifecycle gates.
// A missing Use is legacy Unknown; it never becomes FreshFs.
type UseSnapshot struct {
	Volume        string
	CreateProfile UseProfile
	FirstEpoch    uint64
	Epoch         uint64
	Target        string
	Hold          string
	Revision      int64
	Creating      bool
	Deleting      bool
	Tombstoned    bool
	Use           *UseAuthority
}

func validUseNonce(nonce []byte) bool {
	return len(nonce) == 32 && !bytes.Equal(nonce, make([]byte, 32))
}

// Validate checks persisted state as well as bounds. Unknown and recognized legacy
// filesystems have no operation history; a formatted ReadyFs retains its exact history.
func (u UseAuthority) Validate(firstEpoch, currentEpoch uint64) error {
	if u.Schema != 1 || u.Profile > UseProfileExt4 || u.State > UseReadyFs {
		return fmt.Errorf("%w: unsupported use authority schema/profile/state", ErrInvalid)
	}
	history := u.Operation != "" || u.Node != "" || u.Epoch != 0 || len(u.TargetNonce) != 0
	switch u.State {
	case UseUnknown:
		if u.Profile != UseProfileUnknown || history {
			return fmt.Errorf("%w: unknown use history", ErrInvalid)
		}
	case UseSealedRaw:
		if u.Profile != UseProfileRaw || history {
			return fmt.Errorf("%w: raw use history", ErrInvalid)
		}
	case UseFreshFs:
		if u.Profile != UseProfileExt4 || history {
			return fmt.Errorf("%w: fresh filesystem history", ErrInvalid)
		}
	case UseReserved, UseStarted, UseReadyFs:
		if u.Profile != UseProfileExt4 {
			return fmt.Errorf("%w: filesystem profile", ErrInvalid)
		}
		if u.State == UseReadyFs && !history {
			break // Unknown sealed after recognized filesystem admission, never formatting.
		}
		if !ValidInitializationOperation(u.Operation) || !ValidID(u.Node) ||
			!validUseNonce(u.TargetNonce) || firstEpoch == 0 || u.Epoch <= firstEpoch || u.Epoch > currentEpoch {
			return fmt.Errorf("%w: incomplete initialization history", ErrInvalid)
		}
		if u.State != UseReadyFs && u.Epoch != currentEpoch {
			return fmt.Errorf("%w: initialization epoch changed", ErrUseConflict)
		}
	}
	encoded, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("encode use authority: %w", err)
	}
	if len(encoded) > MaxUseAuthorityBytes {
		return fmt.Errorf("%w: use authority exceeds byte bound", ErrInvalid)
	}
	return nil
}

func (s UseSnapshot) authority() UseAuthority {
	if s.Use == nil {
		return UseAuthority{Schema: 1}
	}
	u := *s.Use
	u.TargetNonce = bytes.Clone(u.TargetNonce)
	return u
}

// held is Header.Held.
func (s UseSnapshot) held() bool { return held(s.Target, s.Hold) }

// initializing reports a private initialization, which is bound to its epoch and node.
func (u *UseAuthority) initializing() bool {
	return u != nil && (u.State == UseReserved || u.State == UseStarted)
}

func (s UseSnapshot) validate() error {
	if !ValidID(s.Volume) || (s.Target != "" && !ValidID(s.Target)) || s.CreateProfile > UseProfileExt4 {
		return fmt.Errorf("%w: use snapshot identity", ErrInvalid)
	}
	if s.Epoch < s.FirstEpoch || s.Revision <= 0 || s.Creating || s.Deleting || s.Tombstoned {
		return fmt.Errorf("%w: unavailable use incarnation", ErrUseConflict)
	}
	u := s.authority()
	if err := u.Validate(s.FirstEpoch, s.Epoch); err != nil {
		return err
	}
	if u.initializing() && !s.held() {
		return fmt.Errorf("%w: initialization of a volume that is not held", ErrUseConflict)
	}
	return u.ValidateIdentity(s.CreateProfile, s.Target)
}

// ValidateIdentity checks effective history against immutable desired identity and target.
// It also applies to the hidden initial header, before FirstEpoch is assigned.
func (u UseAuthority) ValidateIdentity(createProfile UseProfile, target string) error {
	// Nonfresh origins retain their desired create profile while effective use starts
	// Unknown. Only positive initialization state/history requires an explicit Ext4 create.
	initialization := u.State == UseFreshFs || u.State == UseReserved || u.State == UseStarted ||
		(u.State == UseReadyFs && u.Operation != "")
	if createProfile > UseProfileExt4 || (initialization && createProfile != UseProfileExt4) ||
		((u.State == UseReserved || u.State == UseStarted) && target != u.Node) {
		return fmt.Errorf("%w: inconsistent use/create/target identity", ErrUseConflict)
	}
	return nil
}

// PlanOrdinaryAdmission admits the ordinary target of a held volume without advancing its epoch
// or granting credentials. Unlike Prepare, private initialization states always refuse.
// Unknown may still require a sealing CAS, including at the maximum epoch.
func PlanOrdinaryAdmission(current, expected UseSnapshot, node string, profile UseProfile) (UsePlan, error) {
	if !ValidID(node) || profile > UseProfileExt4 {
		return UsePlan{}, fmt.Errorf("%w: requested use", ErrInvalid)
	}
	p, err := usePlan(current, expected)
	if err != nil {
		return UsePlan{}, err
	}
	if p.After.Target != node || !p.After.held() {
		return UsePlan{}, fmt.Errorf("%w: ordinary target changed", ErrUseConflict)
	}
	if err := p.admitOrdinary(profile); err != nil {
		return UsePlan{}, err
	}
	return p, nil
}

// UsePermission is a planned result, usable only after the caller's full snapshot CAS
// succeeds. It is not a token, signature, device grant or substitute for authorization.
type UsePermission uint8

const (
	UseNoPermission UsePermission = iota
	UseOrdinaryCredentials
	UseReservedCredentials
	UseStartPermission
)

// UsePlan is immutable input/output for a future conditional service transaction. Before
// must still equal the actual current snapshot at commit; After.Revision is assigned by storage.
type UsePlan struct {
	Before     UseSnapshot
	After      UseSnapshot
	Permission UsePermission
	Changed    bool
}

func usePlan(current, expected UseSnapshot) (UsePlan, error) {
	if !reflect.DeepEqual(current, expected) {
		return UsePlan{}, ErrUseChanged
	}
	if err := current.validate(); err != nil {
		return UsePlan{}, err
	}
	before, after := current, current
	u := current.authority()
	before.Use = nil
	if current.Use != nil {
		copyUse := current.authority()
		before.Use = &copyUse
	}
	after.Use = &u
	return UsePlan{Before: before, After: after}, nil
}

// advance is Header.Attach.
func (p *UsePlan) advance(node string) error {
	if p.After.Epoch == ^uint64(0) {
		return fmt.Errorf("%w: use epoch exhausted", ErrUseConflict)
	}
	p.After.Epoch++
	p.After.Target, p.After.Hold = node, ""
	p.Changed = true
	return nil
}

func (p *UsePlan) admitOrdinary(profile UseProfile) error {
	if profile == UseProfileUnknown {
		profile = UseProfileRaw
	}
	u := p.After.Use
	switch u.State {
	case UseUnknown:
		u.Profile = profile
		u.State = UseSealedRaw
		if profile == UseProfileExt4 {
			u.State = UseReadyFs
		}
		p.Changed = true
	case UseSealedRaw, UseReadyFs:
		if u.Profile != profile {
			return fmt.Errorf("%w: incompatible permanent use", ErrUseConflict)
		}
	default:
		return fmt.Errorf("%w: initialization is private", ErrUseConflict)
	}
	return nil
}

// PlanOrdinaryUse permanently seals Unknown before ordinary credentials may be issued.
// Unknown/omitted requested mode means Raw. Ext4 means recognized existing filesystem,
// never blank bytes or formatting permission. Fresh/Reserved/Started are always refused.
func PlanOrdinaryUse(current, expected UseSnapshot, node string, profile UseProfile) (UsePlan, error) {
	if !ValidID(node) || profile > UseProfileExt4 {
		return UsePlan{}, fmt.Errorf("%w: requested use", ErrInvalid)
	}
	p, err := usePlan(current, expected)
	if err != nil {
		return UsePlan{}, err
	}
	if err := p.admitOrdinary(profile); err != nil {
		return UsePlan{}, err
	}
	if err := p.advance(node); err != nil {
		return UsePlan{}, err
	}
	p.Permission = UseOrdinaryCredentials
	return p, nil
}

// PlanRestartUse is PlanOrdinaryUse for the target's own node. It does not seal Unknown, which is
// for good, unless a client holds the volume (docs/issues/17).
func PlanRestartUse(current, expected UseSnapshot, node string, profile UseProfile) (UsePlan, error) {
	if !current.held() && current.authority().State == UseUnknown {
		return UsePlan{}, fmt.Errorf("%w: no client holds the volume, and its use is not settled", ErrUseConflict)
	}
	return PlanOrdinaryUse(current, expected, node, profile)
}

// PlanPrepareUse reserves a FreshFs target under a new epoch without a public token.
// Every admitted same-target retry on a held volume preserves its epoch, including ordinary modes; Unknown
// may still need a sealing CAS. Another target cannot transfer Reserved or Started work.
func PlanPrepareUse(current, expected UseSnapshot, node string, profile UseProfile) (UsePlan, error) {
	if !ValidID(node) || profile > UseProfileExt4 {
		return UsePlan{}, fmt.Errorf("%w: requested use", ErrInvalid)
	}
	p, err := usePlan(current, expected)
	if err != nil {
		return UsePlan{}, err
	}
	switch p.After.Use.State {
	case UseFreshFs, UseReserved, UseStarted:
		if profile != UseProfileExt4 {
			return UsePlan{}, fmt.Errorf("%w: initialization profile", ErrUseConflict)
		}
		if p.After.Target == node && p.After.held() {
			return p, nil
		}
		if p.After.Use.State != UseFreshFs {
			return UsePlan{}, fmt.Errorf("%w: initialization target is fixed", ErrUseConflict)
		}
		if err := p.advance(node); err != nil {
			return UsePlan{}, err
		}
		return p, nil
	default:
		if err := p.admitOrdinary(profile); err != nil {
			return UsePlan{}, err
		}
		if p.After.Target != node || !p.After.held() {
			if err := p.advance(node); err != nil {
				return UsePlan{}, err
			}
		}
		return p, nil // Prepare has no nonce or credential-bearing response.
	}
}

// InitializationInput is validated before reads by RPC wrappers. Only Get allows epoch0
// and an omitted nonce; all mutations require an observed nonzero epoch and process nonce.
type InitializationInput struct {
	Volume        string
	FirstEpoch    uint64
	Operation     string
	Node          string
	ExpectedEpoch uint64
	TargetNonce   []byte
}

func (r InitializationInput) Validate(readOnly bool) error {
	if !ValidID(r.Volume) || !ValidID(r.Node) || !ValidInitializationOperation(r.Operation) || r.FirstEpoch == 0 {
		return fmt.Errorf("%w: initialization identity", ErrInvalid)
	}
	if (!readOnly && r.ExpectedEpoch == 0) ||
		(!readOnly && !validUseNonce(r.TargetNonce)) ||
		(readOnly && len(r.TargetNonce) != 0 && !validUseNonce(r.TargetNonce)) {
		return fmt.Errorf("%w: initialization epoch or nonce", ErrInvalid)
	}
	return nil
}

func initializationPlan(current, expected UseSnapshot, r InitializationInput, readOnly bool) (UsePlan, error) {
	if err := r.Validate(readOnly); err != nil {
		return UsePlan{}, err
	}
	p, err := usePlan(current, expected)
	if err != nil {
		return UsePlan{}, err
	}
	if current.Volume != r.Volume || current.FirstEpoch != r.FirstEpoch || current.Target != r.Node ||
		(r.ExpectedEpoch != 0 && current.Epoch != r.ExpectedEpoch) {
		return UsePlan{}, fmt.Errorf("%w: initialization incarnation/target/epoch", ErrUseConflict)
	}
	return p, nil
}

func matchingInitialization(u *UseAuthority, r InitializationInput) bool {
	return u.Operation == r.Operation && u.Node == r.Node &&
		(len(r.TargetNonce) == 0 || bytes.Equal(u.TargetNonce, r.TargetNonce))
}

// PlanReserveInitialization grants credentials only while Reserved in this same daemon.
func PlanReserveInitialization(current, expected UseSnapshot, r InitializationInput) (UsePlan, error) {
	p, err := initializationPlan(current, expected, r, false)
	if err != nil {
		return UsePlan{}, err
	}
	u := p.After.Use
	if u.State == UseReserved && matchingInitialization(u, r) {
		p.Permission = UseReservedCredentials
		return p, nil
	}
	if u.State != UseFreshFs {
		return UsePlan{}, fmt.Errorf("%w: initialization already reserved or unavailable", ErrUseConflict)
	}
	// A reservation is for good. A node that is the target without a client, for maintenance or
	// after one, takes none (docs/issues/17): Prepare holds the volume first.
	if !p.After.held() {
		return UsePlan{}, fmt.Errorf("%w: no client holds the volume", ErrUseConflict)
	}
	if err := p.advance(r.Node); err != nil {
		return UsePlan{}, err
	}
	u.State, u.Operation, u.Node, u.Epoch = UseReserved, r.Operation, r.Node, p.After.Epoch
	u.TargetNonce = bytes.Clone(r.TargetNonce)
	p.Permission = UseReservedCredentials
	return p, nil
}

// PlanGetInitialization is read-only and never returns credentials, including Reserved.
func PlanGetInitialization(current, expected UseSnapshot, r InitializationInput) (UsePlan, error) {
	p, err := initializationPlan(current, expected, r, true)
	if err != nil {
		return UsePlan{}, err
	}
	if !matchingInitialization(p.After.Use, r) {
		return UsePlan{}, fmt.Errorf("%w: initialization operation", ErrUseConflict)
	}
	return p, nil
}

// PlanStartInitialization permits exactly the winning Reserved -> Started transition.
func PlanStartInitialization(current, expected UseSnapshot, r InitializationInput) (UsePlan, error) {
	p, err := initializationPlan(current, expected, r, false)
	if err != nil {
		return UsePlan{}, err
	}
	if p.After.Use.State != UseReserved || !matchingInitialization(p.After.Use, r) {
		return UsePlan{}, fmt.Errorf("%w: initialization unavailable or already started", ErrUseConflict)
	}
	p.After.Use.State = UseStarted
	p.Changed, p.Permission = true, UseStartPermission
	return p, nil
}

// PlanFinishInitialization requires the caller's durable successful tool result. It keeps
// operation history forever; an exact ReadyFs retry succeeds without another permission.
func PlanFinishInitialization(current, expected UseSnapshot, r InitializationInput) (UsePlan, error) {
	p, err := initializationPlan(current, expected, r, false)
	if err != nil {
		return UsePlan{}, err
	}
	if !matchingInitialization(p.After.Use, r) ||
		(p.After.Use.State != UseStarted && p.After.Use.State != UseReadyFs) {
		return UsePlan{}, fmt.Errorf("%w: initialization finish operation/state", ErrUseConflict)
	}
	if p.After.Use.State == UseStarted {
		p.After.Use.State = UseReadyFs
		p.Changed = true
	}
	return p, nil
}
