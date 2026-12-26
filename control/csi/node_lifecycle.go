package csi

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"syscall"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

// The ownership-checking node lifecycle (docs/issues/79, S1–S8). Every RPC holds Node.mu,
// which is also the per-volume exclusion across a device-use snapshot and the action it
// authorizes (79-U5a-R2-5). Records are evidence, never authority: each effect is checked
// against live kernel and daemon evidence first, and every refusal fails closed.

// lifecycleState is the durable owner/profile store (owners.go, 79-U5b-*).
type lifecycleState interface {
	owner(path string) (ownerRecord, bool, error)
	ownerRecords() ([]ownerRecord, error)
	createOwner(r ownerRecord) error
	replaceOwner(prev, next ownerRecord) error
	retireOwner(prev ownerRecord) error
	profile(volume string, firstEpoch uint64, lid string) (incarnationProfile, bool, error)
	putProfile(next incarnationProfile) error
	holdWitness(r ownerRecord, p *pinnedPath) error
	heldWitness(path string) bool
	releaseWitness(path string) error
	removeWitnessedLeaf(r ownerRecord, p *pinnedPath) error
	recover() error
}

// lifecycleOps are the pinned path, device, inspection and native mount primitives
// (79-U5a-*, 79-U5c-*).
type lifecycleOps interface {
	pinPath(s *qualifiedSession, path, volume string, kind volumePathKind, create bool) (*pinnedPath, error)
	pinDevice(path string, expected *DeviceIdentity) (*devicePin, error)
	Inspect(b *pathBootstrap, target string) (MountInspection, error)
	SnapshotDeviceUses(s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (DeviceUseSnapshot, error)
	probeHeldDevice(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (probeClass, error)
	formatHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error
	heldDeviceSize(pin *devicePin, expected DeviceIdentity) (uint64, error)
	growHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error
	mountStage(ctx context.Context, s *qualifiedSession, stage *pinnedPath, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error)
	bindFilesystemPublication(s *qualifiedSession, target, stage *pinnedPath, stageMount mountEvidence, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error)
	// bindBlockPublication binds the held volume device or, for a readonly publication
	// (readonly == (roPin != nil)), the publication's held read-only device (R1).
	bindBlockPublication(s *qualifiedSession, target *pinnedPath, pin *devicePin, expected DeviceIdentity, roPin *devicePin, roExpected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error)
	// blockDevicePath names the /dev node of a block device number; the name is no
	// authority (the caller pins the node and checks it).
	blockDevicePath(rdev deviceNumber) (string, error)
	unmountOwned(s *qualifiedSession, p *pinnedPath, volume string, kind volumePathKind, want mountEvidence) error
}

// hostLifecycleOps runs the host primitives; NewNode constructs it.
type hostLifecycleOps struct{ HostMounter }

var _ lifecycleOps = hostLifecycleOps{}

func (hostLifecycleOps) pinPath(s *qualifiedSession, path, volume string, kind volumePathKind, create bool) (*pinnedPath, error) {
	return s.pinVolumePath(path, volume, kind, create)
}

// lifecycleDataplane is the daemon's operation-bound attachment and conditional
// detach (#15 revision 5; initialization contract), and the read-only devices it serves
// over a live attachment (issue 79, readonly raw block). There is no name-only fallback.
type lifecycleDataplane interface {
	AttachChallenge(ctx context.Context) ([]byte, error)
	AttachOperation(ctx context.Context, volume, operation string, token, handoff []byte) (string, error)
	AttachInitialization(ctx context.Context, volume, operation string, ticket, token, handoff []byte) (string, error)
	OperationStatus(ctx context.Context, volume, operation string, purpose operationPurpose) (operationStatus, error)
	DetachDevice(ctx context.Context, expected DeviceIdentity) error
	AttachReadonly(ctx context.Context, attachment DeviceIdentity, key string) (string, error)
	ReadonlyDeviceInfo(ctx context.Context, volume string, rdev deviceNumber) (DeviceIdentity, error)
	DetachReadonly(ctx context.Context, device DeviceIdentity) error
}

// lifecycleMeta is what the node's agent identity calls in the metadata service.
type lifecycleMeta interface {
	GetVolume(ctx context.Context, id string) (*metav1.Volume, error)
	Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error)
	AttachIdentityVolume(ctx context.Context, r *metav1.AttachIdentityVolumeRequest) (*metav1.AttachIdentityVolumeResponse, error)
	readPagedVolumePinned(ctx context.Context, id string, firstEpoch uint64, lid []byte, headerRev, gateRev int64) (*metav1.Volume, error)
	ReserveInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error)
	StartInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error)
	FinishInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.VolumeResponse, error)
}

// nodeLifecycle holds the qualified session, the open state store and its seams. NewNode
// constructs it from the production qualification (79-U6b-1, 79-U7b-1).
type nodeLifecycle struct {
	node    string
	session *qualifiedSession
	state   lifecycleState
	ops     lifecycleOps
	dp      lifecycleDataplane
	meta    lifecycleMeta
	// newOperation returns a canonical lowercase UUIDv4; nil uses crypto/rand.
	newOperation func() (string, error)
	// poisoned: a state call failed, so the next RPC revalidates the store first.
	poisoned bool
}

// lifecycleRequest is one validated, normalized stage or publish request.
type lifecycleRequest struct {
	volume, path, stage string
	kind                volumePathKind
	capability          ownerCapability
	readonly            bool
}

func (q lifecycleRequest) block() bool { return q.capability.AccessType == "block" }

func newOperationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func (l *nodeLifecycle) operationID() (string, error) {
	gen := l.newOperation
	if gen == nil {
		gen = newOperationID
	}
	op, err := gen()
	if err != nil || !domain.ValidInitializationOperation(op) {
		return "", status.Error(codes.Internal, "cannot generate an operation id")
	}
	return op, nil
}

// begin revalidates a store whose earlier call failed (79-U5b-4); live reconciliation
// follows in the RPC itself, which re-reads every record it acts on.
func (l *nodeLifecycle) begin() error {
	if !l.poisoned {
		return nil
	}
	if err := l.state.recover(); err != nil {
		return status.Errorf(codes.Internal, "node state recovery: %v", err)
	}
	l.poisoned = false
	return nil
}

// stateError turns any store failure into Internal; no new effect follows it.
func (l *nodeLifecycle) stateError(err error) error {
	l.poisoned = true
	return status.Errorf(codes.Internal, "node state: %v", err)
}

func (l *nodeLifecycle) bootstrap() *pathBootstrap { return l.session.bootstrap }

// checkPath validates a canonical request path against the pinned kubelet templates for
// this volume and kind (S1), before Node.mu; admit then makes it the session's exact
// mapping.
func (l *nodeLifecycle) checkPath(path, volume string, kind volumePathKind) (volumePathMapping, error) {
	if err := canonicalCSIPath(path); err != nil {
		return volumePathMapping{}, status.Errorf(codes.InvalidArgument, "%s path: %v", kind, err)
	}
	m, err := l.session.template(path, volume, kind)
	return m, mappingStatus(kind, err)
}

func mappingStatus(kind volumePathKind, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errUnqualifiedPaths):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Errorf(codes.InvalidArgument, "%s path: %v", kind, err)
	}
}

// admit, under Node.mu after begin, makes the request's paths the session's exact
// mappings (a live API read for a path to adopt, 79-U7a-3) and requires each of them: a
// path without one is InvalidArgument in every volume RPC (79-U6b-6); an API failure is
// Unavailable.
func (l *nodeLifecycle) admit(ctx context.Context, volume string, paths ...pathAdmission) error {
	if l.session.qualified() == nil && l.session.profile.mapper != nil {
		records, err := l.state.ownerRecords()
		if err != nil {
			return l.stateError(err)
		}
		err = l.session.admit(ctx, records, volume, paths...)
		if errors.Is(err, errUnmapped) {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		if err != nil {
			return status.Errorf(codes.Unavailable, "kubelet path mapping: %v", err)
		}
	}
	for _, p := range paths {
		if _, err := l.session.mapping(p.path, volume, p.kind); err != nil {
			return mappingStatus(p.kind, err)
		}
	}
	return nil
}

// request validates everything before any state, device or metadata effect (S1). The
// effective readonly is the request OR reader-only access (S5); a readonly block
// publication gets its own read-only device (node_readonly.go; R13 ends the interim
// refusal, 79-RB-2). It checks the paths' templates only: admit, under Node.mu, supplies
// their exact mappings (79-U7a-3).
func (l *nodeLifecycle) request(volume, path, stage string, kind volumePathKind, vc *csi.VolumeCapability, readonly bool) (lifecycleRequest, error) {
	if !domain.ValidID(volume) {
		return lifecycleRequest{}, status.Error(codes.InvalidArgument, "invalid volume id")
	}
	c, ro, err := normalizeCapability(vc, readonly)
	if err != nil {
		return lifecycleRequest{}, err
	}
	m, err := l.checkPath(path, volume, kind)
	if err != nil {
		return lifecycleRequest{}, err
	}
	q := lifecycleRequest{volume: volume, path: path, stage: path, kind: kind, capability: c, readonly: ro}
	if m.block != q.block() {
		return lifecycleRequest{}, status.Error(codes.InvalidArgument, "path template does not match the access type")
	}
	if kind == volumePublishPath {
		sm, err := l.checkPath(stage, volume, volumeStagePath)
		if err != nil {
			return lifecycleRequest{}, err
		}
		if sm.block != q.block() {
			return lifecycleRequest{}, status.Error(codes.InvalidArgument, "staging path template does not match the access type")
		}
		q.stage = stage
	}
	return q, nil
}

// sameRequest: a compatible retry has the same normalized capability and readonly.
func (q lifecycleRequest) sameRequest(r ownerRecord) bool {
	c := r.Capability
	return c.AccessType == q.capability.AccessType && c.AccessMode == q.capability.AccessMode && c.FSType == q.capability.FSType &&
		slices.Equal(c.Flags, q.capability.Flags) && r.Readonly == q.readonly && r.Stage == q.stage
}

func (l *nodeLifecycle) newOwner(q lifecycleRequest, firstEpoch uint64, operation string, purpose operationPurpose, nonce []byte) ownerRecord {
	b := l.bootstrap()
	rec := ownerRecord{
		Schema: stateSchema, Path: q.path, Kind: q.kind, Volume: q.volume, Stage: q.stage, Capability: q.capability,
		Readonly: q.readonly, Phase: phaseReservedUnbound, LeafDev: deviceNumber{}.String(), FirstEpoch: firstEpoch,
		BootID: b.bootID, MountNamespace: b.namespace, MountOptions: []string{}, SuperOptions: []string{},
		Operation: operation, TargetNonce: nonce, Purpose: purpose,
	}
	if firstEpoch == 0 {
		rec.Schema = 2
		rec.IdentityProfile = "legacy-lid-v1"
	}
	return rec
}

// pathStatus maps a path inspection or pin failure: traversal of a symlink or another
// mount, or a non-directory component, is the caller's InvalidArgument (S1); anything
// else is an inspection failure.
func pathStatus(what string, err error) error {
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOTDIR) {
		return status.Errorf(codes.InvalidArgument, "%s: %v", what, err)
	}
	return status.Errorf(codes.Internal, "%s: %v", what, err)
}

// inspect reads the mounts at and below path with the leaf's type, and checks the leaf
// type a kubelet path of this kind must have: a directory, or a regular file for a block
// publication (S1). An absent leaf is fine.
func (l *nodeLifecycle) inspect(path string, kind volumePathKind, block bool) (MountInspection, error) {
	insp, err := l.ops.Inspect(l.bootstrap(), path)
	if err != nil {
		return insp, pathStatus("inspect "+string(kind)+" path", err)
	}
	if insp.Stat != nil && len(insp.Matches) == 0 {
		file := kind == volumePublishPath && block
		if file && !insp.Stat.Mode.IsRegular() || !file && !insp.Stat.Mode.IsDir() {
			return insp, status.Errorf(codes.InvalidArgument, "%s path has the wrong file type", kind)
		}
	}
	return insp, nil
}

func mounted(insp MountInspection) bool { return len(insp.Matches) != 0 || len(insp.Children) != 0 }

// --- Stage (S2, S3) ---

func (n *Node) stageOwned(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	l := n.lifecycle
	q, err := l.request(req.GetVolumeId(), req.GetStagingTargetPath(), "", volumeStagePath, req.GetVolumeCapability(), false)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := l.begin(); err != nil {
		return nil, err
	}
	if err := l.admit(ctx, q.volume, pathAdmission{path: q.path, kind: q.kind, live: true}); err != nil {
		return nil, err
	}
	if err := l.stage(ctx, q); err != nil {
		return nil, err
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (l *nodeLifecycle) stage(ctx context.Context, q lifecycleRequest) error {
	rec, found, err := l.state.owner(q.path)
	if err != nil {
		return l.stateError(err)
	}
	if found {
		if rec.Kind != volumeStagePath || rec.Volume != q.volume {
			return status.Error(codes.AlreadyExists, "stage path is owned by another volume")
		}
		// kubelet sends no NodeUnstageVolume after a final NodeStageVolume error, so the
		// stage's own retry retires what cannot own a live object, as unstage would: a
		// previous boot's record (79-U6b-9, 79-U6b-R1-A5) and a ready filesystem record
		// whose mount is gone (79-U6b-I1, 79-U6b-R1-A3). Then the path is unrecorded.
		retire := rec.BootID != l.bootstrap().bootID
		if !retire && rec.Phase == phaseReady && !rec.block() {
			insp, err := l.ops.Inspect(l.bootstrap(), rec.Path)
			if err != nil {
				return pathStatus("inspect stage path", err)
			}
			retire = !mounted(insp)
		}
		if retire {
			if err := l.removeStage(ctx, rec); err != nil {
				return err
			}
			found = false
		} else if !q.sameRequest(rec) {
			return status.Error(codes.AlreadyExists, "stage path is owned with an incompatible capability")
		} else if rec.Phase == phaseRemoving {
			return status.Error(codes.FailedPrecondition, "stage is being removed; NodeUnstageVolume must complete first")
		}
	}
	if found && rec.Phase == phaseReady {
		return l.checkReadyStage(ctx, rec)
	}
	if !found {
		// Local records first: another stage or publication of this volume is
		// AlreadyExists before any metadata read or effect (raw A, then filesystem B).
		if err := l.preflight(q, 0, nil); err != nil {
			return err
		}
		// Then the path's live state, before any intent, grant or attach (S1;
		// 79-U6b-I2): a wrong leaf type or any mount there is refused now, and
		// prepareStage checks again once the device is held.
		insp, err := l.inspect(q.path, q.kind, q.block())
		if err != nil {
			return err
		}
		if mounted(insp) {
			return status.Error(codes.FailedPrecondition, "stage path has a mount no record owns")
		}
	}
	v, first, err := l.volume(ctx, q.volume)
	if err != nil {
		return err
	}
	var current *ownerRecord
	if found {
		if rec.FirstEpoch != first {
			return status.Error(codes.FailedPrecondition, "stage record belongs to another incarnation of this volume; unstage it first")
		}
		current = &rec
	}
	if !found {
		lid := ""
		if first == 0 {
			lid = uuidText(v.GetLegacyIncarnation())
		}
		if err := l.preflightLID(q, first, lid, nil); err != nil {
			return err
		}
	}
	init, err := useAdmits(v, q.capability.profile(), l.node, current)
	if err != nil {
		return err
	}
	if first == 0 && init {
		return status.Error(codes.FailedPrecondition, "FirstEpoch 0 cannot start a fresh filesystem initialization")
	}
	if !found {
		rec, err = l.reserve(ctx, q, v, first, init)
		if err != nil {
			return err
		}
	}
	return l.driveStage(ctx, q, rec, v)
}

// volume is the read-only incarnation preflight: this node must be the target and the
// volume must have a verified FirstEpoch (legacy volumes need the quiesced upgrade).
func (l *nodeLifecycle) volume(ctx context.Context, id string) (*metav1.Volume, uint64, error) {
	v, err := l.meta.GetVolume(ctx, id)
	if err != nil {
		return nil, 0, metaError(err)
	}
	if v.GetId() != id {
		return nil, 0, status.Error(codes.Internal, "metadata returned another volume")
	}
	first := v.GetInitialization().GetFirstEpoch()
	if first == 0 {
		if v.GetIdentitySchema() != 2 || len(v.GetLegacyIncarnation()) != 16 || bytes.Equal(v.GetLegacyIncarnation(), make([]byte, 16)) {
			return nil, 0, status.Error(codes.FailedPrecondition, "FirstEpoch 0 requires the enrolled legacy incarnation profile")
		}
	} else if len(v.GetLegacyIncarnation()) != 0 {
		return nil, 0, status.Error(codes.FailedPrecondition, "positive FirstEpoch cannot carry a legacy incarnation")
	}
	if v.GetTarget() != l.node {
		return nil, 0, status.Error(codes.FailedPrecondition, "volume is not published to this node")
	}
	return v, first, nil
}

// metaError keeps metadata statuses, except that an old service without the
// initialization methods is a coordinated-upgrade precondition.
func metaError(err error) error {
	if status.Code(err) == codes.Unimplemented {
		return status.Error(codes.FailedPrecondition, "metadata service lacks the initialization authority; coordinated service upgrade is required")
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unavailable, err.Error())
}

// useAdmits applies the permanent use state to a stage request: true means the private
// initialization path (FreshFs, or this record's own Reserved/Started operation).
// Unknown, SealedRaw and ReadyFs admit normal staging; nothing else does, and a profile
// contradicting the create or effective profile is refused (initialization contract).
func useAdmits(v *metav1.Volume, profile domain.UseProfile, node string, rec *ownerRecord) (bool, error) {
	created, effective := domain.UseProfile(v.GetUseProfile()), domain.UseProfile(v.GetInitialization().GetEffectiveProfile())
	if created != domain.UseProfileUnknown && created != profile || effective != domain.UseProfileUnknown && effective != profile {
		return false, status.Error(codes.FailedPrecondition, "capability contradicts the volume's permanent use profile")
	}
	init := v.GetInitialization()
	own := rec != nil && rec.Purpose == purposeInitialization && init.GetOperation() == rec.Operation && init.GetNode() == node
	switch init.GetState() {
	case metav1.InitializationPhase_INITIALIZATION_PHASE_UNKNOWN, metav1.InitializationPhase_INITIALIZATION_PHASE_SEALED_RAW,
		metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS:
		if rec != nil && rec.Purpose == purposeInitialization && !own {
			return false, status.Error(codes.FailedPrecondition, "initialization record does not match the volume's use history; quiesced manual recovery is required")
		}
		return rec != nil && rec.Purpose == purposeInitialization, nil
	case metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS:
		if profile != domain.UseProfileExt4 {
			return false, status.Error(codes.FailedPrecondition, "a fresh filesystem volume can only be initialized as ext4")
		}
		if rec != nil && rec.Purpose != purposeInitialization {
			return false, status.Error(codes.FailedPrecondition, "a fresh filesystem volume's record is not its initialization operation")
		}
		return true, nil
	case metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED, metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED:
		if own {
			return true, nil
		}
		return false, status.Error(codes.FailedPrecondition, "initialization belongs to another operation; quiesced manual recovery is required")
	}
	return false, status.Error(codes.FailedPrecondition, "unsupported volume use state")
}

// preflight scans every path record and the incarnation profile before an intent and
// again after the device pin (S3): no other stage or publication of this volume, and no
// incompatible or uncertain incarnation history. Records of other volumes are ignored.
// first 0 checks the FE0 profile cache keyed by the enrolled LID.
func (l *nodeLifecycle) preflight(q lifecycleRequest, first uint64, rec *ownerRecord) error {
	return l.preflightLID(q, first, "", rec)
}

func (l *nodeLifecycle) preflightLID(q lifecycleRequest, first uint64, lid string, rec *ownerRecord) error {
	records, err := l.state.ownerRecords()
	if err != nil {
		return l.stateError(err)
	}
	for _, r := range records {
		if r.Volume != q.volume {
			continue
		}
		if r.Kind == volumeStagePath && r.Path != q.path || r.Kind == volumePublishPath && r.Stage != q.path {
			return status.Error(codes.AlreadyExists, "volume is staged or published at another path")
		}
		if r.Kind == volumePublishPath {
			return status.Error(codes.FailedPrecondition, "a publication of this volume depends on an unprepared stage")
		}
	}
	if first != 0 || lid != "" {
		p, found, err := l.state.profile(q.volume, first, lid)
		if err != nil {
			return l.stateError(err)
		}
		if found && p.Profile != q.capability.profile() {
			return status.Error(codes.AlreadyExists, "this volume incarnation was used with another access type")
		}
		if found && p.InitializationProgress == progressStarted && (rec == nil || rec.Operation != p.Operation) {
			return status.Error(codes.FailedPrecondition, "an earlier initialization outcome is uncertain; quiesced manual recovery is required")
		}
	}
	return nil
}

// reserve fsyncs the unbound intent, with the current daemon challenge, before any
// metadata grant or daemon attach (S2), and records the incarnation's profile cache.
func (l *nodeLifecycle) reserve(ctx context.Context, q lifecycleRequest, v *metav1.Volume, first uint64, init bool) (ownerRecord, error) {
	op, err := l.operationID()
	if err != nil {
		return ownerRecord{}, err
	}
	nonce, err := l.challenge(ctx)
	if err != nil {
		return ownerRecord{}, err
	}
	purpose := purposeNormal
	if init {
		purpose = purposeInitialization
	}
	lid := ""
	if first == 0 {
		lid = uuidText(v.GetLegacyIncarnation())
	}
	if _, found, err := l.state.profile(q.volume, first, lid); err != nil {
		return ownerRecord{}, l.stateError(err)
	} else if !found {
		p := incarnationProfile{Schema: stateSchema, Volume: q.volume, FirstEpoch: first, Profile: q.capability.profile(),
			TargetNonce: stateNonce{}, InitializationProgress: progressNone, LegacyIncarnation: lid}
		if err := l.state.putProfile(p); err != nil {
			return ownerRecord{}, l.stateError(err)
		}
	}
	rec := l.newOwner(q, first, op, purpose, nonce)
	if first == 0 {
		lid := uuidText(v.GetLegacyIncarnation())
		rec.LegacyIncarnation = &lid
	}
	if err := l.state.createOwner(rec); err != nil {
		return ownerRecord{}, l.stateError(err)
	}
	return rec, nil
}

// driveStage moves a stage record forward through its phases. Each step persists
// before the effect that needs it; a crash resumes from the durable phase.
func (l *nodeLifecycle) driveStage(ctx context.Context, q lifecycleRequest, rec ownerRecord, v *metav1.Volume) error {
	var pin *devicePin
	var id DeviceIdentity
	defer func() {
		if pin != nil {
			_ = pin.Close()
		}
	}()
	for range 8 {
		var err error
		switch {
		case rec.Phase == phaseReservedUnbound:
			rec, pin, id, err = l.attach(ctx, rec, v)
		case rec.Purpose == purposeInitialization:
			if pin != nil {
				_ = pin.Close()
				pin = nil
			}
			rec, err = l.initialize(ctx, q, rec)
		case rec.Phase == phaseBound || rec.Phase == phasePreparing:
			if pin == nil {
				pin, id, err = l.liveDevice(ctx, rec)
				if errors.Is(err, errLifetimeGone) {
					if rec, err = l.restartStage(rec); err != nil {
						return err
					}
					continue
				}
			}
			if err == nil {
				rec, err = l.prepareStage(ctx, q, rec, pin, id)
			}
		case rec.Phase == phaseReady:
			return nil
		default:
			return status.Error(codes.FailedPrecondition, "stage is being removed")
		}
		if err != nil {
			return err
		}
	}
	return status.Error(codes.Internal, "stage did not converge")
}

// restartStage gives a stage whose daemon lifetime ended before any mount effect a new
// operation, which starts unbound (79-U5b-R1-2). Any mount or recorded mount evidence
// is an unexplained live change instead.
func (l *nodeLifecycle) restartStage(rec ownerRecord) (ownerRecord, error) {
	if rec.MountID != 0 || rec.Phase != phaseBound && rec.Phase != phasePreparing {
		return rec, status.Error(codes.FailedPrecondition, "the stage's device lifetime ended after mount effects; unstage it first")
	}
	insp, err := l.inspect(rec.Path, rec.Kind, rec.block())
	if err != nil {
		return rec, err
	}
	if mounted(insp) {
		return rec, status.Error(codes.FailedPrecondition, "stage path has a mount its record does not explain")
	}
	return l.renewOperation(rec)
}

// renewOperation moves rec to a fresh unbound normal operation: no tuple, no grant.
func (l *nodeLifecycle) renewOperation(rec ownerRecord) (ownerRecord, error) {
	op, err := l.operationID()
	if err != nil {
		return rec, err
	}
	next := rec
	next.Operation, next.Purpose, next.Phase = op, purposeNormal, phaseReservedUnbound
	next.AuthorityEpoch, next.TargetNonce = 0, stateNonce{}
	next.DaemonInstance, next.AttachGeneration, next.DevicePath, next.DeviceRdev, next.DeviceDiskseq = nil, nil, nil, nil, nil
	if err := l.state.replaceOwner(rec, next); err != nil {
		return rec, l.stateError(err)
	}
	return next, nil
}

// prepareStage takes a bound normal stage to ready: a block stage records its leaf; a
// filesystem stage, after an all-clear device-use snapshot and an ext4 probe, mounts the
// held device on its pinned leaf. Existing or Unknown volumes are never formatted (S3).
func (l *nodeLifecycle) prepareStage(ctx context.Context, q lifecycleRequest, rec ownerRecord, pin *devicePin, id DeviceIdentity) (ownerRecord, error) {
	rec, err := l.rollbackRecorded(rec)
	if err != nil {
		return rec, err
	}
	insp, err := l.inspect(rec.Path, rec.Kind, rec.block())
	if err != nil {
		return rec, err
	}
	if mounted(insp) {
		return rec, status.Error(codes.FailedPrecondition, "stage path has a mount its record does not explain")
	}
	lid := ""
	if rec.LegacyIncarnation != nil {
		lid = *rec.LegacyIncarnation
	}
	if err := l.preflightLID(q, rec.FirstEpoch, lid, &rec); err != nil {
		return rec, err
	}
	if !rec.block() {
		if err := l.allClear(pin, id, 0); err != nil {
			return rec, err
		}
		class, err := l.ops.probeHeldDevice(ctx, l.session, pin, id)
		if err != nil {
			return rec, status.Errorf(codes.Internal, "probe: %v", err)
		}
		if class != probeExt4 {
			return rec, status.Errorf(codes.FailedPrecondition, "device holds %s, not ext4; only a fresh filesystem volume's one-shot initialization formats", class)
		}
	}
	leaf, rec, err := l.pinLeaf(rec)
	if err != nil {
		return rec, err
	}
	defer leaf.Close()
	if rec.block() {
		next := rec
		next.Phase = phaseReady
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, l.stateError(err)
		}
		return next, nil
	}
	ev, err := l.ops.mountStage(ctx, l.session, leaf, pin, id, q.capability, q.readonly)
	return l.finishEffect(rec, ev, err)
}

// checkReadyStage is the exact-retry check of a ready stage: its daemon lifetime and, for
// a filesystem, its recorded mount must match live evidence. Nothing is remounted.
func (l *nodeLifecycle) checkReadyStage(ctx context.Context, rec ownerRecord) error {
	pin, _, err := l.liveDevice(ctx, rec)
	if errors.Is(err, errLifetimeGone) {
		return status.Error(codes.FailedPrecondition, "the stage's device lifetime changed or ended; unstage it first")
	}
	if err != nil {
		return err
	}
	defer pin.Close()
	if rec.block() {
		return nil
	}
	_, _, err = l.readyMount(rec)
	return err
}

// --- Publish (S4, S5) ---

func (n *Node) publishOwned(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	l := n.lifecycle
	q, err := l.request(req.GetVolumeId(), req.GetTargetPath(), req.GetStagingTargetPath(), volumePublishPath, req.GetVolumeCapability(), req.GetReadonly())
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := l.begin(); err != nil {
		return nil, err
	}
	if err := l.admit(ctx, q.volume, pathAdmission{path: q.path, kind: q.kind, live: true}, pathAdmission{path: q.stage, kind: volumeStagePath}); err != nil {
		return nil, err
	}
	if err := l.publish(ctx, q); err != nil {
		return nil, err
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (l *nodeLifecycle) publish(ctx context.Context, q lifecycleRequest) error {
	stage, found, err := l.state.owner(q.stage)
	if err != nil {
		return l.stateError(err)
	}
	if !found || stage.Kind != volumeStagePath || stage.Volume != q.volume || stage.Purpose != purposeNormal || stage.Phase != phaseReady ||
		stage.BootID != l.bootstrap().bootID || stage.Capability.AccessType != q.capability.AccessType {
		return status.Error(codes.FailedPrecondition, "staging path has no owned, ready stage of this volume")
	}
	rec, found, err := l.state.owner(q.path)
	if err != nil {
		return l.stateError(err)
	}
	// The target's leaf type and mounts are checked before any write (S1, 79-U6b-R1-A2).
	insp, err := l.inspect(q.path, q.kind, q.block())
	if err != nil {
		return err
	}
	if found {
		if rec.Kind != volumePublishPath || rec.Volume != q.volume {
			return status.Error(codes.AlreadyExists, "target path is owned by another volume")
		}
		// A mount this namespace cannot see, under a live lifetime, is never retired on
		// invisibility alone (79-U6b-R2-1).
		if !mounted(insp) {
			if hidden, err := l.hiddenLive(ctx, rec); err != nil {
				return err
			} else if hidden {
				return status.Error(codes.FailedPrecondition, "publication's recorded mount is in another mount namespace and its device lifetime is live; quiesced reconciliation is required")
			}
		}
		if !l.resumable(q, stage, rec, insp) && (!mounted(insp) || rec.BootID != l.bootstrap().bootID) {
			// kubelet sends no NodeUnpublishVolume after a final NodePublishVolume
			// error: a record with nothing mounted at its path, or a previous boot's
			// (refused if anything is mounted), is retired as unpublish would, and the
			// path is unrecorded (79-U6b-9, 79-U6b-R1-A1, 79-U6b-R1-A5). A resumable
			// readonly block publication is resumed instead (node_readonly.go).
			if err := l.removePath(ctx, rec); err != nil {
				return err
			}
			found = false
		} else if !q.sameRequest(rec) {
			return status.Error(codes.AlreadyExists, "target path is owned with another source, capability or readonly request")
		} else if rec.Phase == phaseRemoving {
			return status.Error(codes.FailedPrecondition, "publication is being removed; NodeUnpublishVolume must complete first")
		} else if rec.Operation != stage.Operation {
			return status.Error(codes.FailedPrecondition, "publication belongs to an earlier stage lifetime; unpublish it first")
		}
	}
	if !found {
		if mounted(insp) {
			return status.Error(codes.FailedPrecondition, "target path has a mount no record owns")
		}
		others, err := l.livePublications(ctx, q.stage, q.path)
		if err != nil {
			return err
		}
		caps := make([]ownerCapability, 0, len(others))
		for _, r := range others {
			caps = append(caps, r.Capability)
		}
		if err := checkPublication(stage.Capability, caps, q.capability); err != nil {
			return err
		}
	}
	// The stage's lifetime and, for a filesystem, its mount are verified before a new
	// record is written (79-U6b-R1-A1) and on every retry.
	pin, id, err := l.liveDevice(ctx, stage)
	if errors.Is(err, errLifetimeGone) {
		return status.Error(codes.FailedPrecondition, "the stage's device lifetime changed or ended; unstage it first")
	}
	if err != nil {
		return err
	}
	defer pin.Close()
	var stageEv mountEvidence
	if !q.block() {
		if stage, stageEv, err = l.readyMount(stage); err != nil {
			return err
		}
	}
	if !found {
		rec = l.newOwner(q, stage.FirstEpoch, stage.Operation, purposeNormal, stateNonce{})
		rec.Schema, rec.IdentityProfile, rec.LegacyIncarnation = stage.Schema, stage.IdentityProfile, stage.LegacyIncarnation
		if err := l.state.createOwner(rec); err != nil {
			return l.stateError(err)
		}
	}
	switch rec.Phase {
	case phaseReady:
		if !sameTuple(rec, stage) {
			return status.Error(codes.FailedPrecondition, "publication's device lifetime differs from its stage's")
		}
		if rec, _, err = l.readyMount(rec); err != nil || rec.ReadonlyDevice == nil {
			return err
		}
		// R8: the ready read-only device passes R5 live again; nothing is repaired.
		_, ro, _, rerr := l.readonlyDevice(ctx, rec, id, pin)
		if rerr == nil {
			_ = ro.Close()
		}
		return rerr
	case phaseReservedUnbound:
		next := withTuple(rec, id)
		next.Phase, next.AuthorityEpoch, next.TargetNonce = phaseBound, stage.AuthorityEpoch, stage.TargetNonce
		if err := l.state.replaceOwner(rec, next); err != nil {
			return l.stateError(err)
		}
		rec = next
	}
	if !sameTuple(rec, stage) {
		return status.Error(codes.FailedPrecondition, "publication's device lifetime differs from its stage's")
	}
	rec, err = l.rollbackRecorded(rec)
	if err != nil {
		return err
	}
	insp, err = l.inspect(rec.Path, rec.Kind, rec.block())
	if err != nil {
		return err
	}
	if mounted(insp) {
		return status.Error(codes.FailedPrecondition, "target path has a mount its record does not explain")
	}
	leaf, rec, err := l.pinLeaf(rec)
	if err != nil {
		return err
	}
	defer leaf.Close()
	var ev mountEvidence
	if q.block() && q.readonly {
		return l.publishReadonlyBlock(ctx, q, rec, leaf, pin, id)
	} else if q.block() {
		ev, err = l.ops.bindBlockPublication(l.session, leaf, pin, id, nil, DeviceIdentity{}, q.capability, q.readonly)
	} else {
		src, serr := l.ops.pinPath(l.session, stage.Path, stage.Volume, volumeStagePath, false)
		if serr != nil {
			return pathStatus("pin stage", serr)
		}
		ev, err = l.ops.bindFilesystemPublication(l.session, leaf, src, stageEv, pin, id, q.capability, q.readonly)
		// The stage pin is a mount-root reference: close it before anything else.
		_ = src.Close()
	}
	_, err = l.finishEffect(rec, ev, err)
	return err
}

// pinLeaf pins rec's path and records its leaf evidence durably before any mount on it:
// a leaf this call created is recorded as created, and only then is its original witness
// held (79-U5b-5). A recorded leaf is re-pinned without creation and must be unchanged.
func (l *nodeLifecycle) pinLeaf(rec ownerRecord) (*pinnedPath, ownerRecord, error) {
	create := rec.LeafIno == 0
	p, err := l.ops.pinPath(l.session, rec.Path, rec.Volume, rec.Kind, create)
	if err != nil {
		return nil, rec, pathStatus("pin "+string(rec.Kind)+" path", err)
	}
	if !create {
		if p.identity.Device.String() != rec.LeafDev || p.identity.Inode != rec.LeafIno {
			_ = p.Close()
			return nil, rec, status.Error(codes.FailedPrecondition, "path leaf was replaced since it was recorded")
		}
		if rec.Phase != phasePreparing {
			next := rec
			next.Phase = phasePreparing
			if err := l.state.replaceOwner(rec, next); err != nil {
				_ = p.Close()
				return nil, rec, l.stateError(err)
			}
			rec = next
		}
		return p, rec, nil
	}
	next := rec
	next.Phase, next.Created = phasePreparing, p.created != nil
	next.LeafDev, next.LeafIno = p.identity.Device.String(), p.identity.Inode
	if err := l.state.replaceOwner(rec, next); err != nil {
		// The unrecorded leaf stays as residue; a retry observes it as preexisting.
		_ = p.Close()
		return nil, rec, l.stateError(err)
	}
	if next.Created {
		if err := l.state.holdWitness(next, p); err != nil {
			_ = p.Close()
			return nil, next, l.stateError(err)
		}
	}
	return p, next, nil
}

// finishEffect records a verified mount as ready. An unverified effect with evidence is
// recorded first, then rolled back only through unmountOwned's comparison with that
// recorded evidence (79-U5c-7, S5); otherwise state is retained and reported.
func (l *nodeLifecycle) finishEffect(rec ownerRecord, ev mountEvidence, err error) (ownerRecord, error) {
	if err == nil {
		next := l.withMount(rec, ev)
		next.Phase = phaseReady
		if serr := l.state.replaceOwner(rec, next); serr != nil {
			// The verified new mount is unrecorded: undo it from this evidence.
			if uerr := l.unmount(rec, ev); uerr != nil {
				serr = errors.Join(serr, fmt.Errorf("rollback: %s", status.Convert(uerr).Message()))
			}
			return rec, l.stateError(serr)
		}
		return next, nil
	}
	if !errors.Is(err, errUnverifiedMount) {
		return rec, status.Errorf(codes.Internal, "%s effect: %v", rec.Kind, err)
	}
	if ev.Entry.ID == 0 {
		return rec, status.Errorf(codes.Internal, "%s effect unverified and its mount evidence unreadable; state retained: %v", rec.Kind, err)
	}
	next := l.withMount(rec, ev)
	if serr := l.state.replaceOwner(rec, next); serr != nil {
		return rec, l.stateError(serr)
	}
	rec, rerr := l.rollbackRecorded(next)
	if rerr != nil {
		return rec, status.Errorf(codes.Internal, "%s effect failed verification (%v); rollback: %v", rec.Kind, err, status.Convert(rerr).Message())
	}
	return rec, status.Errorf(codes.Internal, "%s effect failed verification and was rolled back: %v", rec.Kind, err)
}

// rollbackRecorded removes a recorded but never-ready mount of a preparing record, only
// while live evidence still matches the record, then clears the evidence.
func (l *nodeLifecycle) rollbackRecorded(rec ownerRecord) (ownerRecord, error) {
	if rec.MountID == 0 || rec.Phase != phasePreparing {
		return rec, nil
	}
	_, ev, err := l.currentMount(rec, false)
	if err != nil && !errors.Is(err, errNotMounted) {
		return rec, err
	}
	if err == nil {
		if err := l.unmount(rec, ev); err != nil {
			return rec, err
		}
	}
	next := withoutMount(rec)
	if err := l.state.replaceOwner(rec, next); err != nil {
		return rec, l.stateError(err)
	}
	return next, nil
}

func (l *nodeLifecycle) withMount(r ownerRecord, ev mountEvidence) ownerRecord {
	r.MountID, r.MountRoot, r.MountFS = ev.Entry.ID, ev.Entry.Root, ev.Entry.FSType
	r.MountOptions, r.SuperOptions = slices.Clone(ev.Entry.Options), slices.Clone(ev.Entry.SuperOptions)
	r.SourceIno = ev.Stat.Inode
	r.MountNamespace = l.bootstrap().namespace // mount IDs are comparable only here (79-U5b-R1-1)
	return r.normalized()
}

func withoutMount(r ownerRecord) ownerRecord {
	r.MountID, r.MountRoot, r.MountFS, r.MountOptions, r.SuperOptions, r.SourceIno = 0, "", "", []string{}, []string{}, 0
	return r
}

func withTuple(r ownerRecord, id DeviceIdentity) ownerRecord {
	instance, generation, diskseq, path, rdev := id.Instance, id.Generation, id.Diskseq, id.Device, id.Rdev.String()
	r.DaemonInstance, r.AttachGeneration, r.DevicePath, r.DeviceRdev, r.DeviceDiskseq = &instance, &generation, &path, &rdev, &diskseq
	return r
}

// recordedIdentity is a bound record's complete #15 lifetime.
func recordedIdentity(r ownerRecord) (DeviceIdentity, bool) {
	if r.DaemonInstance == nil || r.AttachGeneration == nil || r.DevicePath == nil || r.DeviceRdev == nil || r.DeviceDiskseq == nil {
		return DeviceIdentity{}, false
	}
	rdev, err := canonicalDeviceNumber(*r.DeviceRdev)
	if err != nil {
		return DeviceIdentity{}, false
	}
	id := DeviceIdentity{Volume: r.Volume, BootUUID: r.BootID, Device: *r.DevicePath, Instance: *r.DaemonInstance,
		Generation: *r.AttachGeneration, FirstEpoch: r.FirstEpoch, Diskseq: *r.DeviceDiskseq, Rdev: rdev}
	if r.LegacyIncarnation != nil {
		id.LID = *r.LegacyIncarnation
	}
	return id, id.validLifetime()
}

// sameLifetime compares the complete lifetime, not its running/stopping state.
func sameLifetime(a, b DeviceIdentity) bool {
	a.State, b.State = "", ""
	return a == b
}

var errNotMounted = errors.New("nothing is mounted at the path")

// currentMount returns the live evidence of rec's recorded mount: the unique childless
// mount at its path, on the kubelet root mount, matching every recorded field and the
// recorded device. A record from another mount namespace of this boot is relocated only
// from that complete evidence, after its device lifetime was verified (relocate=true;
// design: namespace restart), and the new mount ID is persisted. Nothing mounted is
// errNotMounted; anything else is FailedPrecondition.
func (l *nodeLifecycle) currentMount(rec ownerRecord, relocate bool) (ownerRecord, mountEvidence, error) {
	b := l.bootstrap()
	insp, err := l.ops.Inspect(b, rec.Path)
	if err != nil {
		return rec, mountEvidence{}, pathStatus("inspect "+string(rec.Kind)+" path", err)
	}
	if !mounted(insp) {
		return rec, mountEvidence{}, errNotMounted
	}
	unexplained := status.Errorf(codes.FailedPrecondition, "%s path has a mount its record does not explain", rec.Kind)
	if rec.MountID == 0 || rec.BootID != b.bootID || len(insp.Matches) != 1 || len(insp.Children) != 0 || insp.Stat == nil {
		return rec, mountEvidence{}, unexplained
	}
	id, ok := recordedIdentity(rec)
	e, st := insp.Matches[0], *insp.Stat
	device := e.Device == id.Rdev && st.Device == id.Rdev && st.Mode.IsDir()
	if rec.Kind == volumePublishPath && rec.block() {
		// A readonly block publication binds its own read-only device (R1).
		want, wantOK := id.Rdev, true
		if d := rec.ReadonlyDevice; d != nil {
			rdev, err := canonicalDeviceNumber(d.Rdev)
			want, wantOK = rdev, err == nil && d.State != readonlyIntent
		}
		device = wantOK && st.block() && st.Rdev == want
	}
	if !ok || !device || e.ParentID != b.rootMountID || st.MountID != e.ID || e.Root != rec.MountRoot || e.FSType != rec.MountFS ||
		!slices.Equal(e.Options, rec.MountOptions) || !slices.Equal(e.SuperOptions, rec.SuperOptions) || st.Inode != rec.SourceIno {
		return rec, mountEvidence{}, unexplained
	}
	ev := mountEvidence{Entry: e, Stat: st}
	if rec.MountNamespace == b.namespace {
		if e.ID != rec.MountID {
			return rec, mountEvidence{}, unexplained
		}
		return rec, ev, nil
	}
	if !relocate {
		return rec, mountEvidence{}, status.Errorf(codes.FailedPrecondition, "%s record is from another mount namespace and its device lifetime is unverified", rec.Kind)
	}
	next := l.withMount(rec, ev)
	if err := l.state.replaceOwner(rec, next); err != nil {
		return rec, mountEvidence{}, l.stateError(err)
	}
	slog.Info("relocated mount evidence to the current mount namespace", "path", rec.Path, "volume", rec.Volume)
	return next, ev, nil
}

// readyMount is currentMount for a ready record, whose mount must be there: its
// absence (a rolled-back mount whose ready record still became durable, or one removed
// behind the plugin) is refused, never remounted; the record's own retry, cleanup RPC or
// stage cleanup retires it (79-U6b-11, 79-U6b-I1 as amended by 79-U6b-R1-A3).
func (l *nodeLifecycle) readyMount(rec ownerRecord) (ownerRecord, mountEvidence, error) {
	rec, ev, err := l.currentMount(rec, true)
	if errors.Is(err, errNotMounted) {
		return rec, ev, status.Errorf(codes.FailedPrecondition, "%s path lost its recorded mount; its record must be cleaned up first", rec.Kind)
	}
	return rec, ev, err
}

// unmount removes rec's mount through a fresh pin and unmountOwned's comparison with
// the evidence; a busy mount fails safely and keeps state (S6).
func (l *nodeLifecycle) unmount(rec ownerRecord, ev mountEvidence) error {
	p, err := l.ops.pinPath(l.session, rec.Path, rec.Volume, rec.Kind, false)
	if err != nil {
		return pathStatus("pin "+string(rec.Kind)+" path", err)
	}
	defer p.Close()
	if err := l.ops.unmountOwned(l.session, p, rec.Volume, rec.Kind, ev); err != nil {
		if errors.Is(err, errMountBusy) {
			return status.Errorf(codes.FailedPrecondition, "%s mount is busy; state retained", rec.Kind)
		}
		return status.Errorf(codes.Internal, "unmount %s: %v", rec.Kind, err)
	}
	return nil
}

// allClear requires a complete device-use snapshot with no use at all, except the one
// mount whose ID is allowed (0 allows none). An exclusive holder no filesystem use
// explains is "in use", a refusal (79-U5a-R3-2).
func (l *nodeLifecycle) allClear(pin *devicePin, id DeviceIdentity, allowed uint64) error {
	snap, err := l.ops.SnapshotDeviceUses(l.session, pin, id)
	if errors.Is(err, errUnattributedHolder) {
		return status.Error(codes.FailedPrecondition, "device is in use by a holder no recorded mount explains")
	}
	if err != nil {
		return status.Errorf(codes.Internal, "device-use snapshot: %v", err)
	}
	for _, u := range snap.Uses {
		if allowed == 0 || u.Mount.ID != allowed {
			return status.Error(codes.FailedPrecondition, "device is in use by a mount or bind")
		}
	}
	return nil
}
