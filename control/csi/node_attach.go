package csi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// Operation-bound attachment and the one-shot initialization (initialization contract,
// "Local intent and lost reply"; design "Ownership and crash boundaries"). Credentials are
// never persisted: the intent keeps the operation, the granted epoch and the process
// nonce, and a lost reply is recovered through the exact operation's status.

// errLifetimeGone: the operation's daemon entry no longer exists (status none); nothing
// was adopted or detached. Only this ends a lifetime that a new operation may replace: an
// entry of another operation, or a changed lifetime under this one, is FailedPrecondition
// (79-U6b-6, 79-U6b-8, 79-U6b-R1-A4).
var errLifetimeGone = errors.New("operation's device lifetime ended")

func (l *nodeLifecycle) challenge(ctx context.Context) ([]byte, error) {
	nonce, err := l.dp.AttachChallenge(ctx)
	if err != nil || !captoken.ValidTargetNonce(nonce) {
		return nil, status.Error(codes.Unavailable, "healthy data plane attach challenge required")
	}
	return nonce, nil
}

// statusError maps a failed operation-status query.
func statusError(err error) error {
	if errors.Is(err, errStaleOperation) {
		return status.Error(codes.FailedPrecondition, "the volume's daemon entry belongs to another operation; it is never adopted or detached")
	}
	return deviceInfoError(err)
}

// verifiedStatus triple-checks the operation's bound entry: status, open of the reported
// node compared with it, the same status again (#15). want, when set, is the recorded
// lifetime; otherwise the entry must be this record's volume, incarnation and boot under
// its granted epoch. The verified pin is retained for every effect.
func (l *nodeLifecycle) verifiedStatus(ctx context.Context, rec ownerRecord, want *DeviceIdentity) (*devicePin, DeviceIdentity, error) {
	first, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
	if err != nil {
		return nil, DeviceIdentity{}, statusError(err)
	}
	switch first.State {
	case "none":
		return nil, DeviceIdentity{}, errLifetimeGone
	case "starting":
		return nil, DeviceIdentity{}, status.Error(codes.Unavailable, "the operation's device is still starting; retry")
	}
	id := first.Identity
	switch {
	case first.Epoch != rec.AuthorityEpoch || id.Volume != rec.Volume || id.FirstEpoch != rec.FirstEpoch || id.BootUUID != rec.BootID || !id.validLifetime() || rec.LegacyIncarnation != nil && id.LID != *rec.LegacyIncarnation || rec.LegacyIncarnation == nil && id.LID != "":
		return nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "the operation's device lifetime does not match its recorded authority")
	case want != nil && !sameLifetime(id, *want):
		return nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "the operation's device lifetime changed since it was recorded")
	case id.State == "stopping":
		return nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "data plane attachment is stopping")
	}
	pin, err := l.ops.pinDevice(id.Device, &id)
	if err != nil {
		return nil, DeviceIdentity{}, status.Error(codes.Internal, err.Error())
	}
	again, err := l.dp.OperationStatus(ctx, rec.Volume, rec.Operation, rec.Purpose)
	if err != nil || again != first {
		_ = pin.Close()
		if err != nil {
			return nil, DeviceIdentity{}, statusError(err)
		}
		return nil, DeviceIdentity{}, status.Error(codes.Unavailable, "data plane attachment changed while it was opened; retry")
	}
	return pin, id, nil
}

// liveDevice verifies a bound record's recorded lifetime.
func (l *nodeLifecycle) liveDevice(ctx context.Context, rec ownerRecord) (*devicePin, DeviceIdentity, error) {
	want, ok := recordedIdentity(rec)
	if !ok {
		return nil, DeviceIdentity{}, status.Error(codes.Internal, "record has no complete device lifetime")
	}
	return l.verifiedStatus(ctx, rec, &want)
}

// bind persists the verified lifetime as the bound tuple before any probe, tool or
// mount (S2).
func (l *nodeLifecycle) bind(ctx context.Context, rec ownerRecord) (ownerRecord, *devicePin, DeviceIdentity, error) {
	pin, id, err := l.verifiedStatus(ctx, rec, nil)
	if err != nil {
		return rec, nil, DeviceIdentity{}, err
	}
	next := withTuple(rec, id)
	next.Phase = phaseBound
	if err := l.state.replaceOwner(rec, next); err != nil {
		_ = pin.Close()
		return rec, nil, DeviceIdentity{}, l.stateError(err)
	}
	return next, pin, id, nil
}

// attach takes a reserved_unbound record to bound. A granted epoch means a daemon
// attach may have been sent: its exact status is queried first, and only an absent
// entry leads to a new attach (79-U6b-4).
func (l *nodeLifecycle) attach(ctx context.Context, rec ownerRecord, v *metav1.Volume) (ownerRecord, *devicePin, DeviceIdentity, error) {
	if rec.AuthorityEpoch != 0 {
		next, pin, id, err := l.bind(ctx, rec)
		if !errors.Is(err, errLifetimeGone) {
			return next, pin, id, err
		}
	}
	if rec.Purpose == purposeInitialization {
		if rec.FirstEpoch == 0 {
			return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "FirstEpoch 0 cannot start a fresh filesystem initialization")
		}
		return l.attachInitialization(ctx, rec, v)
	}
	return l.attachNormal(ctx, rec)
}

// grant persists the granted epoch and nonce before the daemon attach that uses them.
func (l *nodeLifecycle) grant(rec ownerRecord, epoch uint64, nonce []byte) (ownerRecord, error) {
	next := rec
	next.AuthorityEpoch, next.TargetNonce = epoch, bytes.Clone(nonce)
	if err := l.state.replaceOwner(rec, next); err != nil {
		return rec, l.stateError(err)
	}
	return next, nil
}

func sameLegacyIncarnation(v *metav1.Volume, rec ownerRecord) bool {
	if rec.FirstEpoch == 0 {
		return rec.Schema == 2 && rec.IdentityProfile == "legacy-lid-v1" && rec.LegacyIncarnation != nil &&
			hex.EncodeToString(v.GetLegacyIncarnation()) != "" && canonicalBootUUID(*rec.LegacyIncarnation) &&
			bytes.Equal(v.GetLegacyIncarnation(), mustUUIDBytes(*rec.LegacyIncarnation))
	}
	return rec.Schema == 1 && len(v.GetLegacyIncarnation()) == 0
}

func mustUUIDBytes(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		return nil
	}
	return b
}

func uuidText(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// validHandoff checks a returned FLCH structurally before any daemon command: purpose,
// this process's nonce and the exact token digest. The daemon verifies signatures.
func validHandoff(token, handoff, nonce []byte, purpose captoken.HandoffPurpose) bool {
	digest := sha256.Sum256(token)
	return validOperand(token) && len(handoff) == captoken.HandoffLen && string(handoff[:5]) == "FLCH\x01" && handoff[5] == byte(purpose) &&
		bytes.Equal(handoff[6:38], nonce) && bytes.Equal(handoff[38:70], digest[:])
}

// attachNormal reads the current daemon challenge, takes a fresh OnlyIfTarget epoch
// bound to it, fsyncs epoch and nonce, then sends attach-operation. A lost metadata
// reply sent nothing to the daemon; a retry takes yet another epoch.
func (l *nodeLifecycle) attachNormal(ctx context.Context, rec ownerRecord) (ownerRecord, *devicePin, DeviceIdentity, error) {
	nonce, err := l.challenge(ctx)
	if err != nil {
		return rec, nil, DeviceIdentity{}, err
	}
	current, err := l.meta.GetVolume(ctx, rec.Volume)
	if err != nil {
		return rec, nil, DeviceIdentity{}, metaError(err)
	}
	var (
		v       *metav1.Volume
		token   []byte
		handoff []byte
	)
	if current.GetPagedLegacy() {
		r, err := l.meta.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{
			Volume: rec.Volume, Node: l.node, OnlyIfTarget: true,
			UseProfile: metav1.UseProfile(rec.Capability.profile()), ExpectedFirstEpoch: rec.FirstEpoch,
			AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: current.GetLegacyIncarnation(), TargetNonce: nonce,
		})
		if err != nil {
			return rec, nil, DeviceIdentity{}, metaError(err)
		}
		v, token, handoff = r.GetHeader(), r.GetToken(), r.GetTargetHandoff()
		if rec.FirstEpoch == 0 && !validLegacyIncarnation(v.GetLegacyIncarnation()) {
			return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "paged attach requires a canonical nonzero legacy incarnation")
		}
		assembled, err := l.meta.readPagedVolumePinned(ctx, rec.Volume, v.GetFirstEpoch(), v.GetLegacyIncarnation(), r.GetHeaderRevision(), r.GetReplicaGateRevision())
		if err != nil {
			if status.Code(err) == codes.Aborted {
				return rec, nil, DeviceIdentity{}, status.Error(codes.Aborted, "paged attach page conflict; retry with a fresh attach epoch")
			}
			return rec, nil, DeviceIdentity{}, metaError(err)
		}
		if assembled.GetEpoch() != v.GetEpoch() || assembled.GetFirstEpoch() != rec.FirstEpoch ||
			!bytes.Equal(assembled.GetLegacyIncarnation(), v.GetLegacyIncarnation()) {
			return rec, nil, DeviceIdentity{}, status.Error(codes.Aborted, "paged attach candidate changed before target start")
		}
		v.Chunks = assembled.GetChunks()
	} else {
		r, err := l.meta.Attach(ctx, &metav1.AttachRequest{Volume: rec.Volume, Node: l.node, OnlyIfTarget: true,
			UseProfile: metav1.UseProfile(rec.Capability.profile()), TargetNonce: nonce})
		if err != nil {
			return rec, nil, DeviceIdentity{}, metaError(err)
		}
		v, token, handoff = r.GetVolume(), r.GetToken(), r.GetTargetHandoff()
	}
	if v.GetId() != rec.Volume || v.GetTarget() != l.node || v.GetInitialization().GetFirstEpoch() != rec.FirstEpoch ||
		v.GetEpoch() <= rec.FirstEpoch || rec.AuthorityEpoch != 0 && v.GetEpoch() <= rec.AuthorityEpoch || !validHandoff(token, handoff, nonce, captoken.HandoffNormal) ||
		!sameLegacyIncarnation(v, rec) {
		return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "metadata server did not return a process-bound target handoff for this incarnation")
	}
	if rec, err = l.grant(rec, v.GetEpoch(), nonce); err != nil {
		return rec, nil, DeviceIdentity{}, err
	}
	_, aerr := l.dp.AttachOperation(ctx, rec.Volume, rec.Operation, token, handoff)
	next, pin, id, err := l.bind(ctx, rec)
	if aerr != nil && errors.Is(err, errLifetimeGone) {
		return rec, nil, DeviceIdentity{}, attachError(rec.Volume, aerr)
	}
	if errors.Is(err, errLifetimeGone) {
		return rec, nil, DeviceIdentity{}, status.Error(codes.Unavailable, "data plane reported an attachment it does not hold; retry")
	}
	return next, pin, id, withAttachRefusal(err, aerr)
}

// withAttachRefusal adds a daemon attach refusal to the status check's error, which
// decides the code.
func withAttachRefusal(err, aerr error) error {
	if err == nil || aerr == nil {
		return err
	}
	return status.Errorf(status.Code(err), "%s (daemon attach: %v)", status.Convert(err).Message(), aerr)
}

// attachInitialization reserves the one-shot initialization for this operation (or
// recovers its exact Reserved credentials in the same daemon process) and sends
// attach-init. A new daemon nonce never recovers credentials or reuses the epoch: that
// needs quiesced manual recovery (initialization contract, #83).
func (l *nodeLifecycle) attachInitialization(ctx context.Context, rec ownerRecord, v *metav1.Volume) (ownerRecord, *devicePin, DeviceIdentity, error) {
	nonce, err := l.challenge(ctx)
	if err != nil {
		return rec, nil, DeviceIdentity{}, err
	}
	init := v.GetInitialization()
	ours := init.GetOperation() == rec.Operation && init.GetNode() == l.node
	expected := v.GetEpoch()
	switch {
	case init.GetState() == metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS && rec.AuthorityEpoch == 0:
		if !bytes.Equal(rec.TargetNonce, nonce) {
			next := rec
			next.TargetNonce = bytes.Clone(nonce)
			if err := l.state.replaceOwner(rec, next); err != nil {
				return rec, nil, DeviceIdentity{}, l.stateError(err)
			}
			rec = next
		}
	case init.GetState() == metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED && ours &&
		init.GetEpoch() == v.GetEpoch() && (rec.AuthorityEpoch == 0 || rec.AuthorityEpoch == v.GetEpoch()):
		// A lost Reserve reply (epoch 0 here) or a lost attach-init reply: same-process
		// replay of the exact Reserved operation only.
		if !bytes.Equal(rec.TargetNonce, nonce) {
			return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "the data plane restarted during initialization; quiesced manual recovery is required")
		}
		if rec.AuthorityEpoch == 0 {
			if rec, err = l.grant(rec, init.GetEpoch(), nonce); err != nil {
				return rec, nil, DeviceIdentity{}, err
			}
		}
	default:
		return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "initialization is not reservable by this operation; quiesced manual recovery is required")
	}
	r, err := l.meta.ReserveInitialization(ctx, &metav1.InitializationRequest{Volume: rec.Volume, FirstEpoch: rec.FirstEpoch,
		Operation: rec.Operation, Node: l.node, ExpectedEpoch: expected, TargetNonce: nonce})
	if err != nil {
		return rec, nil, DeviceIdentity{}, metaError(err)
	}
	c := r.GetCredentials()
	if r.GetOperation() != rec.Operation || r.GetEpoch() <= rec.FirstEpoch || rec.AuthorityEpoch != 0 && r.GetEpoch() != rec.AuthorityEpoch ||
		r.GetVolume().GetId() != rec.Volume || r.GetVolume().GetInitialization().GetFirstEpoch() != rec.FirstEpoch ||
		!validOperand(c.GetInitializerTicket()) || !validHandoff(c.GetReplicaToken(), c.GetTargetHandoff(), nonce, captoken.HandoffInitialization) {
		return rec, nil, DeviceIdentity{}, status.Error(codes.FailedPrecondition, "metadata server did not return this operation's initialization credentials")
	}
	if rec.AuthorityEpoch == 0 {
		if rec, err = l.grant(rec, r.GetEpoch(), nonce); err != nil {
			return rec, nil, DeviceIdentity{}, err
		}
	}
	_, aerr := l.dp.AttachInitialization(ctx, rec.Volume, rec.Operation, c.GetInitializerTicket(), c.GetReplicaToken(), c.GetTargetHandoff())
	next, pin, id, err := l.bind(ctx, rec)
	if aerr != nil && errors.Is(err, errLifetimeGone) {
		return rec, nil, DeviceIdentity{}, attachError(rec.Volume, aerr)
	}
	if errors.Is(err, errLifetimeGone) {
		return rec, nil, DeviceIdentity{}, status.Error(codes.Unavailable, "data plane reported an attachment it does not hold; retry")
	}
	return next, pin, id, withAttachRefusal(err, aerr)
}

// initialize drives a bound private initialization: all-clear snapshot and blank probe,
// durable started marker, the one-shot Start, the format on the held device, durable tool
// success, Finish, then the conditional detach of the private entry and a new normal
// operation for the stage (initialization contract). Uncertainty never formats again.
func (l *nodeLifecycle) initialize(ctx context.Context, q lifecycleRequest, rec ownerRecord) (ownerRecord, error) {
	// Read the use state afresh: this RPC's own Reserve may have changed it.
	v, err := l.meta.GetVolume(ctx, rec.Volume)
	if err != nil {
		return rec, metaError(err)
	}
	if v.GetId() != rec.Volume || v.GetInitialization().GetFirstEpoch() != rec.FirstEpoch {
		return rec, status.Error(codes.FailedPrecondition, "volume incarnation changed during initialization; quiesced manual recovery is required")
	}
	lid := ""
	if rec.LegacyIncarnation != nil {
		lid = *rec.LegacyIncarnation
	}
	profile, found, err := l.state.profile(rec.Volume, rec.FirstEpoch, lid)
	if err != nil {
		return rec, l.stateError(err)
	}
	progress := progressNone
	if found {
		progress = profile.InitializationProgress
		if progress != progressNone && (profile.Operation != rec.Operation || profile.AuthorityEpoch != rec.AuthorityEpoch) {
			return rec, status.Error(codes.FailedPrecondition, "initialization history belongs to another operation; quiesced manual recovery is required")
		}
	}
	init := v.GetInitialization()
	if init.GetOperation() != rec.Operation || init.GetNode() != l.node {
		return rec, status.Error(codes.FailedPrecondition, "initialization belongs to another operation; quiesced manual recovery is required")
	}
	switch progress {
	case progressNone:
		if init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED || init.GetEpoch() != rec.AuthorityEpoch {
			return rec, status.Error(codes.FailedPrecondition, "initialization is no longer reserved for this operation; quiesced manual recovery is required")
		}
		if rec, err = l.format(ctx, q, rec); err != nil {
			return rec, err
		}
		fallthrough
	case progressToolSucceeded:
		if err := l.finish(ctx, rec, v); err != nil {
			return rec, err
		}
	default:
		return rec, status.Error(codes.FailedPrecondition, "initialization start outcome is uncertain; quiesced manual recovery is required, never another format")
	}
	// Only a normal attachment under a fresh epoch may mount or publish: detach the
	// private entry with its complete lifetime, then persist its absence as a new op.
	id, ok := recordedIdentity(rec)
	if !ok {
		return rec, status.Error(codes.Internal, "initialization record has no complete device lifetime")
	}
	if err := l.dp.DetachDevice(ctx, id); err != nil && !errors.Is(err, errStaleDetach) {
		return rec, status.Errorf(codes.Unavailable, "detach the initialization attachment: %v", err)
	}
	return l.renewOperation(rec)
}

// format runs the one-shot format for a bound initialization with no progress yet.
func (l *nodeLifecycle) format(ctx context.Context, q lifecycleRequest, rec ownerRecord) (ownerRecord, error) {
	pin, id, err := l.liveDevice(ctx, rec)
	if errors.Is(err, errLifetimeGone) {
		return rec, status.Error(codes.FailedPrecondition, "the initialization attachment ended before formatting; quiesced manual recovery is required")
	}
	if err != nil {
		return rec, err
	}
	defer pin.Close()
	lid := ""
	if rec.LegacyIncarnation != nil {
		lid = *rec.LegacyIncarnation
	}
	if err := l.preflightLID(q, rec.FirstEpoch, lid, &rec); err != nil {
		return rec, err
	}
	insp, err := l.inspect(rec.Path, rec.Kind, false)
	if err != nil {
		return rec, err
	}
	if mounted(insp) {
		return rec, status.Error(codes.FailedPrecondition, "stage path has a mount its record does not explain")
	}
	if err := l.allClear(pin, id, 0); err != nil {
		return rec, err
	}
	class, err := l.ops.probeHeldDevice(ctx, l.session, pin, id)
	if err != nil {
		return rec, status.Errorf(codes.Internal, "probe: %v", err)
	}
	if class != probeBlank {
		return rec, status.Errorf(codes.FailedPrecondition, "a fresh filesystem volume holds %s; refusing without starting initialization", class)
	}
	if rec.Phase == phaseBound {
		next := rec
		next.Phase = phasePreparing
		if err := l.state.replaceOwner(rec, next); err != nil {
			return rec, l.stateError(err)
		}
		rec = next
	}
	marker := incarnationProfile{Schema: stateSchema, Volume: rec.Volume, FirstEpoch: rec.FirstEpoch, Profile: domain.UseProfileExt4,
		Operation: rec.Operation, AuthorityEpoch: rec.AuthorityEpoch, TargetNonce: rec.TargetNonce, Purpose: purposeInitialization,
		InitializationProgress: progressStarted}
	if err := l.state.putProfile(marker); err != nil {
		return rec, l.stateError(err)
	}
	r, err := l.meta.StartInitialization(ctx, &metav1.InitializationRequest{Volume: rec.Volume, FirstEpoch: rec.FirstEpoch,
		Operation: rec.Operation, Node: l.node, ExpectedEpoch: rec.AuthorityEpoch, TargetNonce: rec.TargetNonce})
	if err != nil {
		return rec, status.Errorf(status.Code(metaError(err)), "start initialization (outcome now needs quiesced manual recovery): %v", status.Convert(err).Message())
	}
	if r.GetOperation() != rec.Operation || r.GetEpoch() != rec.AuthorityEpoch {
		return rec, status.Error(codes.Internal, "start initialization returned another operation; quiesced manual recovery is required")
	}
	if err := l.ops.formatHeldExt4(ctx, l.session, pin, id); err != nil {
		return rec, status.Errorf(codes.Internal, "format (outcome needs quiesced manual recovery, never another format): %v", err)
	}
	marker.InitializationProgress = progressToolSucceeded
	if err := l.state.putProfile(marker); err != nil {
		return rec, l.stateError(err)
	}
	return rec, nil
}

// finish completes Started with durable local tool success; a lost reply is read back.
func (l *nodeLifecycle) finish(ctx context.Context, rec ownerRecord, v *metav1.Volume) error {
	init := v.GetInitialization()
	if init.GetState() == metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS && init.GetOperation() == rec.Operation {
		return nil
	}
	expected := v.GetEpoch()
	if init.GetState() == metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED {
		expected = rec.AuthorityEpoch // this call's own Start just moved it to Started
	} else if init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED {
		return status.Error(codes.FailedPrecondition, "initialization is neither started nor finished for this operation")
	}
	r, err := l.meta.FinishInitialization(ctx, &metav1.InitializationRequest{Volume: rec.Volume, FirstEpoch: rec.FirstEpoch,
		Operation: rec.Operation, Node: l.node, ExpectedEpoch: expected, TargetNonce: rec.TargetNonce})
	if err != nil {
		return metaError(err)
	}
	done := r.GetVolume().GetInitialization()
	if done.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS || done.GetOperation() != rec.Operation {
		return status.Error(codes.Internal, "finish initialization did not record this operation's filesystem")
	}
	return nil
}

func deviceInfoError(err error) error {
	var invalid deviceError
	if errors.As(err, &invalid) {
		return status.Error(codes.Internal, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

// attachError maps a failed daemon attach. A refusal it does not name is Unavailable, so kubelet
// retries: ": the maintenance target did not end within 30 s" is one (docs/issues/17, S12).
func attachError(volume string, err error) error {
	var reply controlError
	if errors.As(err, &reply) {
		s := string(reply)
		switch {
		case strings.HasPrefix(s, volume+": limit: ") || strings.Contains(s, "one volume at a time"):
			return status.Error(codes.ResourceExhausted, err.Error())
		case strings.HasPrefix(s, volume+": epoch: ") || s == volume+" is stopping here":
			return status.Error(codes.FailedPrecondition, err.Error())
		case strings.HasPrefix(s, volume+": no answer within ") || strings.HasPrefix(s, "no answer within ") ||
			s == volume+": its caller's time ran out before it could begin" ||
			s == volume+": no answer from the metadata service before the attach deadline" ||
			strings.HasPrefix(s, volume+": the attach's time ran out waiting for the maintenance target to end"):
			return status.Error(codes.DeadlineExceeded, err.Error())
		}
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	var invalid deviceError
	if errors.As(err, &invalid) {
		return status.Error(codes.Internal, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}
