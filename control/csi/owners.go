package csi

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// Durable CSI node state (design "Ownership and crash boundaries"; decisions.md,
// 79-U5b). Owner records are named by lowercase SHA-256(canonical path) directly in
// the private state directory, beside the lifetime "lock"; incarnation profiles are
// named by SHA-256(volume ":" decimal FirstEpoch) in its "profiles" subdirectory.
// Records are evidence for reconciliation with live kernel/daemon/metadata state.
// None of them is formatting, mount, unlink or detach authority by itself.
const (
	stateSchema           = 1
	maxOwnerRecordBytes   = 64 << 10
	maxProfileRecordBytes = 4 << 10
	maxStateRecords       = 16384
	maxStateTemporaries   = 16
	maxEvidenceBytes      = 4096
	stateLockName         = "lock"
	stateProfilesDir      = "profiles"
	readonlyDeviceKeyHex  = 32 // A readonly device key: a UUIDv4's 128 bits as lowercase hex.
)

var (
	errStateConflict  = errors.New("CSI state record differs from the expected record")
	errStateExists    = errors.New("CSI state record already exists")
	errStateClosed    = errors.New("CSI state store is closed")
	errStateUncertain = errors.New("CSI state durability is uncertain; recovery required")
	errNoLeafWitness  = errors.New("no continuous original witness for the created leaf; preserved")
)

type ownerPhase string

const (
	phaseReservedUnbound ownerPhase = "reserved_unbound"
	phaseBound           ownerPhase = "bound"
	phasePreparing       ownerPhase = "preparing"
	phaseReady           ownerPhase = "ready"
	phaseRemoving        ownerPhase = "removing"
)

type operationPurpose string

const (
	purposeNormal         operationPurpose = "normal"
	purposeInitialization operationPurpose = "initialization"
)

type initProgress string

const (
	progressNone          initProgress = "none"
	progressStarted       initProgress = "started"
	progressToolSucceeded initProgress = "tool_succeeded"
)

// stateNonce is the daemon process challenge, stored as canonical standard base64;
// empty is the JSON string "", never null.
type stateNonce []byte

func (n stateNonce) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.StdEncoding.EncodeToString(n))
}

func (n *stateNonce) UnmarshalJSON(b []byte) error {
	var s string
	if bytes.Equal(b, []byte("null")) || json.Unmarshal(b, &s) != nil {
		return errors.New("target nonce must be a base64 string")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(decoded) != s {
		return errors.New("target nonce is not canonical base64")
	}
	if len(decoded) == 0 {
		decoded = nil
	}
	*n = decoded
	return nil
}

// ownerCapability is the normalized request U6 derives; the store only validates it.
type ownerCapability struct {
	AccessType string   `json:"access_type"`
	AccessMode uint32   `json:"access_mode"`
	FSType     string   `json:"fs_type"`
	Flags      []string `json:"flags"`
}

type readonlyDeviceState string

const (
	readonlyIntent   readonlyDeviceState = "intent"   // The key is durable; no device identity yet.
	readonlyCreated  readonlyDeviceState = "created"  // The device's identity is durable and fixed.
	readonlyClearing readonlyDeviceState = "clearing" // The plugin's own teardown is recorded.
)

// readonlyDevice is a readonly block publication's read-only ublk device (issue 79,
// readonly raw block, R7): the publication's key, then the device's #15-shaped identity,
// served over the record's attachment. The identity is empty exactly in intent, so an
// intent encodes as its state and key only.
type readonlyDevice struct {
	State            readonlyDeviceState `json:"state"`
	Key              string              `json:"key"`
	Rdev             string              `json:"rdev,omitempty"`
	Diskseq          uint64              `json:"diskseq,omitempty"`
	Size             uint64              `json:"size,omitempty"`
	LogicalBlockSize uint32              `json:"logical_block_size,omitempty"`
	BootID           string              `json:"boot_id,omitempty"`
	DaemonInstance   uint64              `json:"daemon_instance,omitempty"`
	AttachGeneration uint64              `json:"attach_generation,omitempty"`
	FirstEpoch       uint64              `json:"first_epoch,omitempty"`
}

// ownerRecord is path schema 1: the initialization appendix's exact flat fields in
// order, then operation, authority_epoch, target_nonce and purpose. Only
// reserved_unbound has the null device tuple. Credentials are never persisted.
// readonly_device appears only on a readonly block publication; every other record
// encodes as it did before the field existed, and an older reader refuses it (R15).
type ownerRecord struct {
	Schema            uint32           `json:"schema"`
	Path              string           `json:"path"`
	Kind              volumePathKind   `json:"kind"`
	Volume            string           `json:"volume"`
	Stage             string           `json:"stage"`
	Capability        ownerCapability  `json:"capability"`
	Readonly          bool             `json:"readonly"`
	Phase             ownerPhase       `json:"phase"`
	Created           bool             `json:"created"`
	LeafDev           string           `json:"leaf_dev"`
	LeafIno           uint64           `json:"leaf_ino"`
	FirstEpoch        uint64           `json:"first_epoch"`
	DaemonInstance    *uint64          `json:"daemon_instance"`
	AttachGeneration  *uint64          `json:"attach_generation"`
	BootID            string           `json:"boot_id"`
	MountNamespace    mountNamespace   `json:"mount_namespace"`
	DevicePath        *string          `json:"device_path"`
	DeviceRdev        *string          `json:"device_rdev"`
	DeviceDiskseq     *uint64          `json:"device_diskseq"`
	MountID           uint64           `json:"mount_id"`
	MountRoot         string           `json:"mount_root"`
	MountFS           string           `json:"mount_fs"`
	MountOptions      []string         `json:"mount_options"`
	SuperOptions      []string         `json:"super_options"`
	SourceIno         uint64           `json:"source_ino"`
	Operation         string           `json:"operation"`
	AuthorityEpoch    uint64           `json:"authority_epoch"`
	TargetNonce       stateNonce       `json:"target_nonce"`
	Purpose           operationPurpose `json:"purpose"`
	IdentityProfile   string           `json:"identity_profile,omitempty"`
	LegacyIncarnation *string          `json:"legacy_incarnation,omitempty"`
	ReadonlyDevice    *readonlyDevice  `json:"readonly_device,omitempty"`
}

// incarnationProfile is a corroborating per-incarnation cache. Its progress only
// moves none -> started -> tool_succeeded; it never grants formatting.
type incarnationProfile struct {
	Schema                 uint32            `json:"schema"`
	Volume                 string            `json:"volume"`
	FirstEpoch             uint64            `json:"first_epoch"`
	Profile                domain.UseProfile `json:"profile"`
	Operation              string            `json:"operation"`
	AuthorityEpoch         uint64            `json:"authority_epoch"`
	TargetNonce            stateNonce        `json:"target_nonce"`
	Purpose                operationPurpose  `json:"purpose"`
	InitializationProgress initProgress      `json:"initialization_progress"`
	LegacyIncarnation      string            `json:"legacy_incarnation,omitempty"`
}

// stateStore is the private durable store. Production opens it only from a
// qualified session whose bootstrap holds the lifetime flock; every operation
// also holds the bootstrap mutex and refuses once the bootstrap is closed. Any
// mutation failure poisons it until recover() revalidates the inventory.
type stateStore struct {
	mu            sync.Mutex
	boot          *pathBootstrap
	dir, profiles *os.File
	uid           uint32
	bootID        string
	namespace     mountNamespace
	records       int
	failed        error
	closed        bool
	witnesses     map[string]*os.File // owner key -> original created-leaf witness
	random        io.Reader           // temporary-name entropy; nil is crypto/rand
}

func stateKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func ownerKey(path string) string { return stateKey(path) }

func profileKey(volume string, firstEpoch uint64, lid string) string {
	if firstEpoch == 0 {
		return stateKey(volume + ":0:" + lid)
	}
	return stateKey(volume + ":" + strconv.FormatUint(firstEpoch, 10))
}

func lowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func stateKeyName(name string) bool { return lowerHex(name, 64) }

// stateTemporaryName accepts exactly ".tmp-<64 lowercase hex key>-<32 lowercase hex>".
func stateTemporaryName(name string) bool {
	rest, ok := strings.CutPrefix(name, ".tmp-")
	return ok && len(rest) == 64+1+32 && rest[64] == '-' && lowerHex(rest[:64], 64) && lowerHex(rest[65:], 32)
}

func canonicalDeviceNumber(s string) (deviceNumber, error) {
	d, err := parseDeviceNumber(s)
	if err != nil || d.String() != s {
		return deviceNumber{}, errors.New("device number must be canonical major:minor")
	}
	return d, nil
}

func evidenceString(s string, empty bool) error {
	if s == "" && !empty || len(s) > maxEvidenceBytes || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return errors.New("evidence string must be bounded UTF-8 without NUL")
	}
	return nil
}

var capabilityFlags = map[string]bool{"ro": true, "rw": true, "nosuid": true, "nodev": true, "noexec": true, "noatime": true, "relatime": true, "strictatime": true, "nodiratime": true}

func (c ownerCapability) validate(readonly bool) error {
	switch csi.VolumeCapability_AccessMode_Mode(c.AccessMode) {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
	default:
		return errors.New("unsupported capability access mode")
	}
	if c.AccessMode == uint32(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY) && !readonly {
		return errors.New("reader-only access mode requires effective readonly")
	}
	if c.Flags == nil {
		return errors.New("capability flags must be a list")
	}
	has := map[string]bool{}
	atime := 0
	for i, f := range c.Flags {
		if !capabilityFlags[f] || i > 0 && c.Flags[i-1] >= f {
			return errors.New("capability flags must be sorted unique normalized flags")
		}
		has[f] = true
		if f == "noatime" || f == "relatime" || f == "strictatime" {
			atime++
		}
	}
	switch {
	case has["ro"] && has["rw"], atime > 1:
		return errors.New("conflicting capability flags")
	case has["ro"] && !readonly, has["rw"] && readonly:
		return errors.New("capability flags contradict effective readonly")
	}
	switch c.AccessType {
	case "mount":
		if c.FSType != "ext4" || !has["nosuid"] || !has["nodev"] {
			return errors.New("filesystem capability requires ext4, nosuid and nodev")
		}
	case "block":
		if c.FSType != "" || has["nodev"] {
			return errors.New("block capability has no filesystem type and never nodev")
		}
	default:
		return errors.New("unknown capability access type")
	}
	return nil
}

func (r ownerRecord) block() bool { return r.Capability.AccessType == "block" }

func sameLegacyIncarnationPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (r ownerRecord) bound() bool {
	return r.DaemonInstance != nil || r.AttachGeneration != nil || r.DevicePath != nil || r.DeviceRdev != nil || r.DeviceDiskseq != nil
}

// validAuthority applies the decided binding rules: before a grant, epoch 0 with an
// empty nonce or the persisted challenge; after issuance, epoch > FirstEpoch and a
// valid nonce. A challenge alone is not a grant.
func validAuthority(firstEpoch, epoch uint64, nonce stateNonce) bool {
	if epoch == 0 {
		return len(nonce) == 0 || captoken.ValidTargetNonce(nonce)
	}
	return epoch > firstEpoch && captoken.ValidTargetNonce(nonce)
}

func (r ownerRecord) validate() error {
	if r.Schema != stateSchema && r.Schema != 2 {
		return errors.New("unsupported owner schema")
	}
	if err := canonicalCSIPath(r.Path); err != nil {
		return fmt.Errorf("owner path: %w", err)
	}
	if err := canonicalCSIPath(r.Stage); err != nil {
		return fmt.Errorf("owner stage: %w", err)
	}
	switch {
	case !utf8.ValidString(r.Path) || !utf8.ValidString(r.Stage):
		return errors.New("owner paths must be UTF-8")
	case r.Kind == volumeStagePath && r.Stage != r.Path, r.Kind == volumePublishPath && r.Stage == r.Path:
		return errors.New("stage owner links itself; publication links another stage")
	case r.Kind != volumeStagePath && r.Kind != volumePublishPath:
		return errors.New("unknown owner kind")
	case !domain.ValidID(r.Volume):
		return errors.New("invalid owner volume")
	}
	if err := r.Capability.validate(r.Readonly); err != nil {
		return err
	}
	switch r.Phase {
	case phaseReservedUnbound, phaseBound, phasePreparing, phaseReady, phaseRemoving:
	default:
		return errors.New("unknown owner phase")
	}
	leaf, err := canonicalDeviceNumber(r.LeafDev)
	if err != nil {
		return fmt.Errorf("leaf_dev: %w", err)
	}
	if (leaf == deviceNumber{}) != (r.LeafIno == 0) || r.Created && r.LeafIno == 0 {
		return errors.New("leaf evidence is partial, or a created leaf lacks it")
	}
	if r.Schema == 1 && (r.FirstEpoch == 0 || r.IdentityProfile != "" || r.LegacyIncarnation != nil) {
		return errors.New("schema1 owner requires a positive FirstEpoch and no legacy identity fields")
	}
	if r.Schema == 2 {
		if r.FirstEpoch != 0 || r.IdentityProfile != "legacy-lid-v1" || r.LegacyIncarnation == nil || !canonicalBootUUID(*r.LegacyIncarnation) || r.Purpose != purposeNormal {
			return errors.New("schema2 owner requires FirstEpoch 0, legacy-lid-v1, a nonzero LID and normal purpose")
		}
	}
	if !canonicalBootUUID(r.BootID) || r.MountNamespace.Device == 0 || r.MountNamespace.Inode == 0 {
		return errors.New("owner requires boot identity and mount namespace")
	}
	tuple := r.DaemonInstance != nil && r.AttachGeneration != nil && r.DevicePath != nil && r.DeviceRdev != nil && r.DeviceDiskseq != nil
	if r.bound() && !tuple || tuple != (r.Phase != phaseReservedUnbound) {
		return errors.New("device tuple is null together exactly in reserved_unbound")
	}
	if tuple {
		rdev, err := canonicalDeviceNumber(*r.DeviceRdev)
		if err != nil || rdev == (deviceNumber{}) || *r.DaemonInstance == 0 || *r.AttachGeneration == 0 || *r.DeviceDiskseq == 0 || !validUblkPath(*r.DevicePath) {
			return errors.New("incomplete device lifetime tuple")
		}
	}
	if err := r.validateReadonlyDevice(); err != nil {
		return err
	}
	if err := r.validateMount(); err != nil {
		return err
	}
	if !domain.ValidInitializationOperation(r.Operation) {
		return errors.New("owner operation must be a canonical UUIDv4")
	}
	switch r.Purpose {
	case purposeNormal:
	case purposeInitialization:
		if r.Kind != volumeStagePath || r.block() {
			return errors.New("initialization purpose is private to a filesystem stage")
		}
	default:
		return errors.New("unknown operation purpose")
	}
	if !validAuthority(r.FirstEpoch, r.AuthorityEpoch, r.TargetNonce) || r.Phase != phaseReservedUnbound && r.AuthorityEpoch == 0 {
		return errors.New("invalid operation authority binding")
	}
	return nil
}

// validateReadonlyDevice runs after the device tuple's check, so every phase a device
// state allows has the attachment's tuple. A readonly block publication records its key
// while preparing, is ready only with its created device, and moves to clearing only
// while removing; the device is never the attachment's writable device (R1, R7).
func (r ownerRecord) validateReadonlyDevice() error {
	d := r.ReadonlyDevice
	readonlyBlock := r.Kind == volumePublishPath && r.block() && r.Readonly
	if d == nil {
		if readonlyBlock && r.Phase == phaseReady {
			return errors.New("a ready readonly block publication requires its created readonly device")
		}
		return nil
	}
	if !readonlyBlock {
		return errors.New("readonly_device belongs only to a readonly block publication")
	}
	if !lowerHex(d.Key, readonlyDeviceKeyHex) {
		return errors.New("readonly device key must be lowercase hex of its fixed length")
	}
	var phases []ownerPhase
	switch d.State {
	case readonlyIntent:
		if *d != (readonlyDevice{State: readonlyIntent, Key: d.Key}) {
			return errors.New("readonly device intent has a key and no identity")
		}
		phases = []ownerPhase{phasePreparing, phaseRemoving}
	case readonlyCreated:
		phases = []ownerPhase{phasePreparing, phaseReady, phaseRemoving}
	case readonlyClearing:
		phases = []ownerPhase{phaseRemoving}
	default:
		return errors.New("unknown readonly device state")
	}
	if !slices.Contains(phases, r.Phase) {
		return fmt.Errorf("readonly device state %s is not possible in phase %s", d.State, r.Phase)
	}
	if d.State == readonlyIntent {
		return nil
	}
	rdev, err := canonicalDeviceNumber(d.Rdev)
	if err != nil || rdev == (deviceNumber{}) {
		return errors.New("readonly device requires a canonical device number")
	}
	block := uint64(d.LogicalBlockSize)
	switch {
	case d.Rdev == *r.DeviceRdev:
		return errors.New("readonly device is the attachment's writable device")
	case d.Diskseq == 0 || d.Size == 0:
		return errors.New("readonly device requires a disk sequence number and a size")
	case block < 512 || block > 65536 || block&(block-1) != 0 || d.Size%block != 0:
		return errors.New("readonly device size and logical block size do not match")
	case d.BootID != r.BootID || d.DaemonInstance != *r.DaemonInstance || d.AttachGeneration != *r.AttachGeneration || d.FirstEpoch != r.FirstEpoch:
		return errors.New("readonly device identity must name the record's boot and attachment lifetime")
	}
	return nil
}

func (r ownerRecord) validateMount() error {
	if r.MountOptions == nil || r.SuperOptions == nil {
		return errors.New("mount options must be lists")
	}
	if r.MountID == 0 {
		if r.MountRoot != "" || r.MountFS != "" || len(r.MountOptions) != 0 || len(r.SuperOptions) != 0 || r.SourceIno != 0 {
			return errors.New("absent mount evidence must be empty")
		}
		return nil
	}
	if evidenceString(r.MountRoot, false) != nil || evidenceString(r.MountFS, false) != nil {
		return errors.New("invalid mount root or filesystem evidence")
	}
	for _, o := range slices.Concat(r.MountOptions, r.SuperOptions) {
		if evidenceString(o, false) != nil {
			return errors.New("invalid mount option evidence")
		}
	}
	return nil
}

func (p incarnationProfile) validate() error {
	switch {
	case p.Schema != stateSchema:
		return errors.New("unsupported profile schema")
	case !domain.ValidID(p.Volume):
		return errors.New("profile requires a volume and FirstEpoch")
	case p.FirstEpoch == 0 && !canonicalBootUUID(p.LegacyIncarnation):
		return errors.New("FE0 profile requires a canonical nonzero legacy incarnation")
	case p.FirstEpoch != 0 && p.LegacyIncarnation != "":
		return errors.New("positive FirstEpoch profile cannot carry a legacy incarnation")
	case p.Profile != domain.UseProfileRaw && p.Profile != domain.UseProfileExt4:
		return errors.New("profile mode must be Raw or Ext4")
	}
	switch p.InitializationProgress {
	case progressNone:
		if p.Operation != "" || p.AuthorityEpoch != 0 || len(p.TargetNonce) != 0 || p.Purpose != "" {
			return errors.New("profile without progress has no initialization binding")
		}
	case progressStarted, progressToolSucceeded:
		if p.FirstEpoch == 0 {
			return errors.New("FE0 profile cannot record filesystem initialization")
		}
		if p.Profile != domain.UseProfileExt4 || !domain.ValidInitializationOperation(p.Operation) || p.Purpose != purposeInitialization ||
			p.AuthorityEpoch == 0 || !validAuthority(p.FirstEpoch, p.AuthorityEpoch, p.TargetNonce) {
			return errors.New("initialization progress requires Ext4 and its exact initialization binding")
		}
	default:
		return errors.New("unknown initialization progress")
	}
	return nil
}

func (r ownerRecord) normalized() ownerRecord {
	if r.Capability.Flags == nil {
		r.Capability.Flags = []string{}
	}
	if r.MountOptions == nil {
		r.MountOptions = []string{}
	}
	if r.SuperOptions == nil {
		r.SuperOptions = []string{}
	}
	return r
}

func encodeOwner(r ownerRecord) ([]byte, error) {
	r = r.normalized()
	if err := r.validate(); err != nil {
		return nil, err
	}
	return encodeState(r, maxOwnerRecordBytes)
}

func encodeProfile(p incarnationProfile) ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	return encodeState(p, maxProfileRecordBytes)
}

func encodeState(v any, limit int) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("state record exceeds %d bytes", limit)
	}
	return b, nil
}

// decodeState accepts only the exact canonical encoding this store writes: unknown,
// duplicate, case-variant, missing, null or wrong-type fields, whitespace and
// trailing bytes all fail the strict decode or the canonical re-encoding comparison.
func decodeState(b []byte, limit int, v any, encode func() ([]byte, error)) error {
	if len(b) == 0 || len(b) > limit || !utf8.Valid(b) {
		return fmt.Errorf("state record is empty, exceeds %d bytes or is not UTF-8", limit)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("state record: %w", err)
	}
	canonical, err := encode()
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, b) {
		return errors.New("state record is not in canonical form")
	}
	return nil
}

func decodeOwner(key string, b []byte) (ownerRecord, error) {
	var r ownerRecord
	if err := decodeState(b, maxOwnerRecordBytes, &r, func() ([]byte, error) { return encodeOwner(r) }); err != nil {
		return ownerRecord{}, err
	}
	if ownerKey(r.Path) != key {
		return ownerRecord{}, errors.New("owner record path does not match its key")
	}
	return r, nil
}

func decodeProfile(key string, b []byte) (incarnationProfile, error) {
	var p incarnationProfile
	if err := decodeState(b, maxProfileRecordBytes, &p, func() ([]byte, error) { return encodeProfile(p) }); err != nil {
		return incarnationProfile{}, err
	}
	if profileKey(p.Volume, p.FirstEpoch, p.LegacyIncarnation) != key {
		return incarnationProfile{}, errors.New("profile record does not match its key")
	}
	return p, nil
}

func sameTuple(a, b ownerRecord) bool {
	eq := func(x, y *uint64) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	eqs := func(x, y *string) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return eq(a.DaemonInstance, b.DaemonInstance) && eq(a.AttachGeneration, b.AttachGeneration) && eq(a.DeviceDiskseq, b.DeviceDiskseq) &&
		eqs(a.DevicePath, b.DevicePath) && eqs(a.DeviceRdev, b.DeviceRdev)
}

func sameMount(a, b ownerRecord) bool {
	return a.MountID == b.MountID && a.MountRoot == b.MountRoot && a.MountFS == b.MountFS && a.SourceIno == b.SourceIno &&
		slices.Equal(a.MountOptions, b.MountOptions) && slices.Equal(a.SuperOptions, b.SuperOptions)
}

// livePhases orders an operation's phases; removing is outside the order.
var livePhases = []ownerPhase{phaseReservedUnbound, phaseBound, phasePreparing, phaseReady}

// checkOwnerSuccessor allows only evidence-preserving replacements (79-U5b). The
// owner identity never changes; observed leaf evidence (and whether it was
// created) is immutable; removing is terminal; an operation's phase only moves
// forward; a bound operation keeps its lifetime and authority; a different
// operation starts unbound; initialization never follows a normal operation; and
// namespace or new mount evidence is recorded only in the current namespace of
// the same, current boot, since mount IDs are comparable only within their
// namespace (79-U5b-R1-1). Clearing mount evidence stays allowed. The readonly
// device follows checkReadonlyDeviceSuccessor, across operations too.
func checkOwnerSuccessor(prev, next ownerRecord, bootID string, ns mountNamespace) error {
	switch {
	case prev.Schema != next.Schema, prev.Path != next.Path, prev.Kind != next.Kind, prev.Volume != next.Volume, prev.Stage != next.Stage,
		prev.Readonly != next.Readonly, prev.FirstEpoch != next.FirstEpoch, prev.BootID != next.BootID,
		prev.IdentityProfile != next.IdentityProfile, !sameLegacyIncarnationPtr(prev.LegacyIncarnation, next.LegacyIncarnation),
		prev.Capability.AccessType != next.Capability.AccessType, prev.Capability.AccessMode != next.Capability.AccessMode,
		prev.Capability.FSType != next.Capability.FSType, !slices.Equal(prev.Capability.Flags, next.Capability.Flags):
		return errors.New("owner identity is immutable")
	case prev.LeafIno != 0 && (prev.Created != next.Created || prev.LeafIno != next.LeafIno || prev.LeafDev != next.LeafDev):
		return errors.New("observed leaf evidence is immutable")
	case prev.Phase == phaseRemoving && next.Phase != phaseRemoving:
		return errors.New("removing owner cannot resume")
	case (prev.MountNamespace != next.MountNamespace || !sameMount(prev, next) && next.MountID != 0) && (next.MountNamespace != ns || next.BootID != bootID):
		return errors.New("namespace and mount evidence may move only to the current namespace of the same boot")
	case prev.Purpose == purposeNormal && next.Purpose == purposeInitialization:
		return errors.New("initialization cannot follow a normal operation")
	}
	if err := checkReadonlyDeviceSuccessor(prev, next); err != nil {
		return err
	}
	if prev.Operation != next.Operation {
		if next.Phase != phaseReservedUnbound {
			return errors.New("a new operation starts unbound")
		}
		return nil
	}
	if prev.Purpose != next.Purpose {
		return errors.New("operation purpose is immutable")
	}
	if next.Phase != phaseRemoving && slices.Index(livePhases, next.Phase) < slices.Index(livePhases, prev.Phase) {
		return errors.New("an operation's phase only moves forward")
	}
	if prev.Phase != phaseReservedUnbound {
		if !sameTuple(prev, next) || prev.AuthorityEpoch != next.AuthorityEpoch || !bytes.Equal(prev.TargetNonce, next.TargetNonce) {
			return errors.New("a bound operation keeps its lifetime and authority")
		}
		return nil
	}
	if next.AuthorityEpoch < prev.AuthorityEpoch {
		return errors.New("operation authority epoch cannot decrease")
	}
	return nil
}

// checkReadonlyDeviceSuccessor moves a readonly device record only forward: absent, then
// intent (its key, recorded while preparing), then created (the identity, recorded once
// while preparing), then clearing (the plugin's own teardown, while removing). The key
// never changes and the identity is fixed once durable (R9, R10); the field is never
// dropped, and the record retires only whole, with its owner. That the device is gone
// first (R11) is the node lifecycle's rule (clearReadonlyDevice), not the store's.
func checkReadonlyDeviceSuccessor(prev, next ownerRecord) error {
	a, b := prev.ReadonlyDevice, next.ReadonlyDevice
	switch {
	case a == nil && b == nil:
		return nil
	case b == nil:
		return errors.New("a recorded readonly device is never dropped")
	case a == nil:
		if b.State != readonlyIntent || next.Phase != phasePreparing {
			return errors.New("a readonly device is first recorded as its key's intent, while preparing")
		}
		return nil
	case a.Key != b.Key:
		return errors.New("a readonly device key is immutable")
	case *a == *b:
		return nil
	case a.State == readonlyIntent && b.State == readonlyCreated:
		if prev.Phase != phasePreparing || next.Phase != phasePreparing {
			return errors.New("a readonly device identity is recorded only while preparing")
		}
		return nil
	case a.State == readonlyCreated && b.State == readonlyClearing && next.Phase == phaseRemoving:
		same := *b
		same.State = a.State
		if same != *a {
			return errors.New("a readonly device identity is fixed once durable")
		}
		return nil
	}
	return fmt.Errorf("readonly device cannot move from %s (%s) to %s (%s)", a.State, prev.Phase, b.State, next.Phase)
}

// checkPublicationStage applies the live link rules when a publication is
// created or becomes bound (79-U5b-R1-4): it inherits its owned stage's normal
// daemon operation, so the stage must be bound and not removing, of the same
// access type and operation, and a bound publication has the stage's tuple.
// Recovery keeps only the structural checkOwnerLinks: stages move on legitimately.
func checkPublicationStage(pub, stage ownerRecord) error {
	switch {
	case stage.Purpose != purposeNormal:
		return errors.New("private initialization cannot publish")
	case slices.Index(livePhases, stage.Phase) < 1:
		return errors.New("publication requires a bound stage that is not removing")
	case pub.Capability.AccessType != stage.Capability.AccessType:
		return errors.New("publication access type differs from its stage")
	case pub.Operation != stage.Operation:
		return errors.New("publication must inherit its stage's operation")
	case pub.Phase != phaseReservedUnbound && !sameTuple(pub, stage):
		return errors.New("bound publication must use its stage's device lifetime")
	}
	return nil
}

// checkProfileSuccessor reports whether next must be written. Progress is
// monotonic: none -> started -> tool_succeeded, without skip, back, reset or a
// changed positive binding (decisions.md). Absence counts as none.
func checkProfileSuccessor(prev *incarnationProfile, next incarnationProfile) (bool, error) {
	if prev == nil {
		if next.InitializationProgress == progressToolSucceeded {
			return false, errors.New("initialization progress cannot skip started")
		}
		return true, nil
	}
	if prev.Volume != next.Volume || prev.FirstEpoch != next.FirstEpoch || prev.Profile != next.Profile {
		return false, errors.New("incarnation profile identity and mode are immutable")
	}
	binding := prev.Operation == next.Operation && prev.AuthorityEpoch == next.AuthorityEpoch && bytes.Equal(prev.TargetNonce, next.TargetNonce) && prev.Purpose == next.Purpose
	switch {
	case prev.InitializationProgress == next.InitializationProgress && binding:
		return false, nil
	case prev.InitializationProgress == progressNone && next.InitializationProgress == progressStarted,
		prev.InitializationProgress == progressStarted && next.InitializationProgress == progressToolSucceeded && binding:
		return true, nil
	}
	return false, errors.New("initialization progress is monotonic with an unchanged binding")
}
