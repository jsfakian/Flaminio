package csi

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// Dataplane is what the node plugin's Node and tombstone sweep need from the node's data
// plane (flaminio-io node). The volume lifecycle uses only the operation-bound commands
// (lifecycleDataplane); there is no name-only attach, detach or status.
type Dataplane interface {
	// List reports the configured limit and every entry, including starting and stopping.
	List(ctx context.Context) (NodeVolumes, error)
	// Delete removes this node's chunk replicas of a volume deleted from the metadata service.
	// Nothing to delete is not an error.
	Delete(ctx context.Context, volume string) error
}

// ControlSocket talks to flaminio-io node over its control socket: one command per
// connection, one line each way (dataplane/crates/flaminio-io/src/control.rs).
type ControlSocket struct {
	Path string
	// Timeout bounds one command; zero or less means DefaultControlTimeout. A caller's earlier
	// deadline wins.
	Timeout time.Duration
}

// DefaultControlTimeout bounds a control command when the caller's deadline does not come
// first (docs/issues/6). Kubelet's calls have a deadline of their own (2 minutes), so this is a
// backstop for a data plane that never answers, and the limit for callers without one, such
// as the tombstone sweep. It must stay above the data plane's own limits on a command
// (ATTACH_LIMIT and DELETE_LIMIT, 50 s, and READONLY_LIMIT, 20 s, in control.rs, whose
// tests read this line; detach-readonly's 30 s wait for the device to stop, in
// runtime.rs), so that the data plane's answer, which names the cause, comes first.
const DefaultControlTimeout = 60 * time.Second

func (s ControlSocket) timeout() time.Duration {
	if s.Timeout <= 0 {
		return DefaultControlTimeout
	}
	return s.Timeout
}

// deadline is when a command gives up: after its timeout, or at the caller's deadline if that
// comes first.
func (s ControlSocket) deadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(s.timeout())
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	return deadline
}

func (s ControlSocket) command(ctx context.Context, line string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", s.Path)
	if err != nil {
		return "", fmt.Errorf("data plane: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(s.deadline(ctx))
	if _, err := fmt.Fprintf(conn, "%s\n", line); err != nil {
		return "", fmt.Errorf("data plane: %w", err)
	}
	answer, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil {
		if len(answer) == 4096 {
			return "", errors.New("data plane: answer too long")
		}
		return "", fmt.Errorf("data plane: no answer: %w", err)
	}
	answer = strings.TrimSuffix(answer, "\n")
	for _, b := range []byte(answer) {
		if b < 0x20 || b > 0x7e {
			return "", errors.New("data plane: answer not printable")
		}
	}
	if answer == "ok" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(answer, "ok "); ok {
		return rest, nil
	}
	if rest, ok := strings.CutPrefix(answer, "error: "); ok {
		return "", controlError(rest)
	}
	return "", fmt.Errorf("data plane: invalid answer %q", answer)
}

type controlError string

func (e controlError) Error() string { return "data plane: " + string(e) }

func (s ControlSocket) AttachChallenge(ctx context.Context) ([]byte, error) {
	answer, err := s.command(ctx, "attach-challenge")
	if err != nil {
		return nil, err
	}
	nonce, err := hex.DecodeString(answer)
	if err != nil || len(answer) != 64 || answer != strings.ToLower(answer) || !captoken.ValidTargetNonce(nonce) {
		return nil, errors.New("data plane: invalid attach challenge; a healthy handoff-capable daemon is required")
	}
	return nonce, nil
}

// NodeVolumes is the configured capacity and the entries currently occupying it.
type NodeVolumes struct {
	Limit   int
	Entries []VolumeState
}

type VolumeState struct {
	Volume, State string
}

// DeviceIdentity is sampled under one daemon entry lock. Empty State means absent.
// The path is never used to learn an expected identity in the strict profile.
type DeviceIdentity struct {
	Volume, State, BootUUID, Device, LID      string
	Instance, Generation, FirstEpoch, Diskseq uint64
	Rdev                                      deviceNumber
}

func (d DeviceIdentity) validLifetime() bool {
	if !domain.ValidID(d.Volume) || !canonicalBootUUID(d.BootUUID) || d.Instance == 0 || d.Generation == 0 || d.Diskseq == 0 || d.Rdev == (deviceNumber{}) {
		return false
	}
	if d.FirstEpoch == 0 {
		return canonicalBootUUID(d.LID)
	}
	return d.LID == ""
}

// ConditionalDetacher is the strict cleanup seam. The complete node lifecycle
// consumes it; the control socket client has no name-only detach.
type ConditionalDetacher interface {
	DetachDevice(context.Context, DeviceIdentity) error
}

// DetachDevice implements #15 revision 5, with no legacy fallback. The daemon
// atomically compares this complete lifetime before routing a captured generation.
func (s ControlSocket) DetachDevice(ctx context.Context, expected DeviceIdentity) error {
	if !expected.validLifetime() {
		return errors.New("data plane: complete valid device lifetime required for conditional detach")
	}
	line := fmt.Sprintf("detach-device %s %s %d %d %d %s %d", expected.Volume, expected.BootUUID, expected.Instance, expected.Generation, expected.FirstEpoch, expected.Rdev, expected.Diskseq)
	if expected.FirstEpoch == 0 {
		line = fmt.Sprintf("detach-device-v2 %s %s %d %d %d %s %s %d", expected.Volume, expected.BootUUID, expected.Instance, expected.Generation, expected.FirstEpoch, expected.LID, expected.Rdev, expected.Diskseq)
	}
	answer, err := s.command(ctx, line)
	var reply controlError
	if errors.As(err, &reply) && string(reply) == expected.Volume+": identity: stale attachment" {
		return errStaleDetach
	}
	if err != nil {
		return err
	}
	if answer != "detached" && answer != "absent" {
		return errors.New("data plane: invalid conditional-detach reply")
	}
	return nil
}

// errStaleDetach is the daemon's refusal to detach a lifetime other than the expected
// one: the volume's current entry is a replacement, left untouched (#15); for
// DetachReadonly, the read-only device at that number has another identity and is
// left untouched (R11).
var errStaleDetach = errors.New("data plane: conditional detach found another lifetime")

// The read-only device verbs (issue 79, readonly raw block; control.rs): a second,
// read-only ublk device per readonly block publication, served over the volume's live
// writable attachment and named by the publication's key. Every operand is validated
// before anything is sent, every reply is parsed exactly, and no error carries the key
// (an invalid reply is never quoted).
var (
	// errStaleAttachment: attach-readonly named a writable attachment identity the
	// daemon no longer holds; nothing was served.
	errStaleAttachment = errors.New("data plane: read-only device request names a stale attachment")
	// errNoWritableAttachment: the volume has no running normal attachment to serve.
	errNoWritableAttachment = errors.New("data plane: no writable attachment to serve read-only")
	// errReadonlyBusy: the key's or number's read-only device is starting or stopping
	// (79-RB-7); it may still exist, so the caller fails closed and retries.
	errReadonlyBusy = errors.New("data plane: read-only device is starting or stopping")
)

// validReadonlyKey is the readonly device key's one form (79-RB-6).
func validReadonlyKey(key string) bool { return lowerHex(key, readonlyDeviceKeyHex) }

func lifetimeWords(id DeviceIdentity) string {
	return fmt.Sprintf("%s %s %d %d %d %s %d", id.Volume, id.BootUUID, id.Instance, id.Generation, id.FirstEpoch, id.Rdev, id.Diskseq)
}

// readonlyReply maps the daemon's named refusals of the read-only verbs for this volume:
// attach-readonly sends "no writable attachment to serve read-only"
// (errNoWritableAttachment) and "read-only device is starting" or "is stopping"
// (errReadonlyBusy); readonly-device-info sends the starting and stopping replies only;
// detach-readonly sends neither (its stale reply is errStaleDetach, mapped before this).
func readonlyReply(err error, volume, key string) error {
	var reply controlError
	if errors.As(err, &reply) {
		switch string(reply) {
		case volume + ": no writable attachment to serve read-only":
			return errNoWritableAttachment
		case volume + ": read-only device is starting", volume + ": read-only device is stopping":
			return errReadonlyBusy
		}
	}
	if key != "" && strings.Contains(err.Error(), key) {
		return errors.New("data plane: read-only device request refused")
	}
	return err
}

// AttachReadonly asks the daemon to serve a read-only device over the live writable
// attachment the identity names (R4): idempotent per key, it reserves, attaches and
// marks nothing. The device path is not identity authority: the caller pins it and
// checks it against ReadonlyDeviceInfo (R5).
func (s ControlSocket) AttachReadonly(ctx context.Context, attachment DeviceIdentity, key string) (string, error) {
	if !attachment.validLifetime() || !validReadonlyKey(key) {
		return "", errors.New("data plane: complete valid attachment lifetime and readonly device key required")
	}
	volume := attachment.Volume
	answer, err := s.command(ctx, "attach-readonly "+lifetimeWords(attachment)+" "+key)
	var reply controlError
	if errors.As(err, &reply) && string(reply) == volume+": identity: stale attachment" {
		return "", errStaleAttachment
	}
	if err != nil {
		return "", readonlyReply(err, volume, key)
	}
	if !validUblkPath(answer) {
		return "", errors.New("data plane: invalid attach-readonly reply")
	}
	return answer, nil
}

// ReadonlyDeviceInfo reports the daemon's identity of the volume's read-only device of
// this number: running with its attachment's boot, instance, generation and
// FirstEpoch, or absent (empty State). A reply naming another volume or device is
// refused. The identity carries no device path.
func (s ControlSocket) ReadonlyDeviceInfo(ctx context.Context, volume string, rdev deviceNumber) (DeviceIdentity, error) {
	if !domain.ValidID(volume) || rdev == (deviceNumber{}) {
		return DeviceIdentity{}, errors.New("data plane: valid volume and device number required")
	}
	answer, err := s.command(ctx, "readonly-device-info "+volume+" "+rdev.String())
	if err != nil {
		return DeviceIdentity{}, readonlyReply(err, volume, "")
	}
	return parseReadonlyDeviceInfo(volume, rdev, answer)
}

func parseReadonlyDeviceInfo(volume string, rdev deviceNumber, answer string) (DeviceIdentity, error) {
	if answer == "none" {
		return DeviceIdentity{}, nil
	}
	bad := errors.New("data plane: invalid readonly-device-info reply")
	f := strings.Split(answer, " ")
	if len(f) != 8 || f[0] != volume || f[1] != "running" || !canonicalBootUUID(f[2]) || f[6] != rdev.String() {
		return DeviceIdentity{}, bad
	}
	r := DeviceIdentity{Volume: volume, State: "running", BootUUID: f[2], Rdev: rdev}
	for _, n := range []struct {
		p    *uint64
		word string
	}{{&r.Instance, f[3]}, {&r.Generation, f[4]}, {&r.FirstEpoch, f[5]}, {&r.Diskseq, f[7]}} {
		v, err := decimal(n.word, 64)
		if err != nil || v == 0 || strconv.FormatUint(v, 10) != n.word {
			return DeviceIdentity{}, bad
		}
		*n.p = v
	}
	if !r.validLifetime() {
		return DeviceIdentity{}, bad
	}
	return r, nil
}

// DetachReadonly is the conditional teardown of one read-only device by its own
// identity (R11): it never ends the writable attachment. Detached and absent both
// succeed; the caller verifies the device gone. A device of another identity at that
// number is left untouched (errStaleDetach).
func (s ControlSocket) DetachReadonly(ctx context.Context, device DeviceIdentity) error {
	if !device.validLifetime() {
		return errors.New("data plane: complete valid device lifetime required for conditional detach")
	}
	answer, err := s.command(ctx, "detach-readonly "+lifetimeWords(device))
	var reply controlError
	if errors.As(err, &reply) && string(reply) == device.Volume+": identity: stale attachment" {
		return errStaleDetach
	}
	if err != nil {
		return readonlyReply(err, device.Volume, "")
	}
	if answer != "detached" && answer != "absent" {
		return errors.New("data plane: invalid detach-readonly reply")
	}
	return nil
}

// errStaleOperation: the volume's daemon entry belongs to another operation or
// purpose. It is never adopted or detached by name (initialization contract).
var errStaleOperation = errors.New("data plane: entry belongs to another attachment operation")

// operationStatus is the reply of attachment-status or initialization-status: none,
// starting, or bound with the entry's verified token epoch and complete #15 lifetime.
type operationStatus struct {
	State    string // "none", "starting" or "bound"
	Epoch    uint64
	Identity DeviceIdentity // bound only: state running or stopping
}

func validOperationArgs(volume, operation string) bool {
	return domain.ValidID(volume) && domain.ValidInitializationOperation(operation)
}

// validOperand bounds one unpadded base64url credential operand (attach-operation and
// attach-init accept at most 4096 bytes each).
func validOperand(b []byte) bool {
	return len(b) != 0 && base64.RawURLEncoding.EncodedLen(len(b)) <= 4096
}

// AttachOperation sends the operation-bound normal attach. Its device path reply is not
// identity authority: callers query the exact operation status before any effect.
func (s ControlSocket) AttachOperation(ctx context.Context, volume, operation string, token, handoff []byte) (string, error) {
	if !validOperationArgs(volume, operation) || !validOperand(token) || len(handoff) != captoken.HandoffLen {
		return "", errors.New("data plane: valid volume, operation, bounded token and 134-byte handoff are required")
	}
	line := "attach-operation " + volume + " " + operation + " " + base64.RawURLEncoding.EncodeToString(token) + " " + base64.RawURLEncoding.EncodeToString(handoff)
	return s.operationAttach(ctx, line)
}

// AttachInitialization sends the private initialization attach (attach-init).
func (s ControlSocket) AttachInitialization(ctx context.Context, volume, operation string, ticket, token, handoff []byte) (string, error) {
	if !validOperationArgs(volume, operation) || !validOperand(ticket) || !validOperand(token) || len(handoff) != captoken.HandoffLen {
		return "", errors.New("data plane: valid volume, operation, bounded ticket and token and 134-byte handoff are required")
	}
	line := "attach-init " + volume + " " + operation + " " + base64.RawURLEncoding.EncodeToString(ticket) + " " +
		base64.RawURLEncoding.EncodeToString(token) + " " + base64.RawURLEncoding.EncodeToString(handoff)
	return s.operationAttach(ctx, line)
}

// operationAttach sends one command and never replays it: a lost reply is recovered
// by the exact operation status, not by resending credentials blindly.
func (s ControlSocket) operationAttach(ctx context.Context, line string) (string, error) {
	dev, err := s.command(ctx, line)
	if err == nil && !validUblkPath(dev) {
		return "", deviceError{dev, "not a canonical ublk device path"}
	}
	return dev, err
}

// OperationStatus queries the exact operation's entry: attachment-status for a normal
// operation, initialization-status for a private initialization one.
func (s ControlSocket) OperationStatus(ctx context.Context, volume, operation string, purpose operationPurpose) (operationStatus, error) {
	if !validOperationArgs(volume, operation) {
		return operationStatus{}, errors.New("data plane: invalid volume or operation")
	}
	command := "attachment-status"
	switch purpose {
	case purposeNormal:
	case purposeInitialization:
		command = "initialization-status"
	default:
		return operationStatus{}, errors.New("data plane: unknown operation purpose")
	}
	answer, err := s.command(ctx, command+" "+volume+" "+operation)
	var reply controlError
	if purpose == purposeNormal && errors.As(err, &reply) && strings.Contains(string(reply), "attachment-status-v2") {
		answer, err = s.command(ctx, "attachment-status-v2 "+volume+" "+operation)
	}
	if errors.As(err, &reply) && string(reply) == volume+": stale attachment operation or purpose" {
		return operationStatus{}, errStaleOperation
	}
	if err != nil {
		return operationStatus{}, err
	}
	return parseOperationStatus(volume, operation, answer)
}

func parseOperationStatus(volume, operation, answer string) (operationStatus, error) {
	if len(answer) > 4095 || !validOperationArgs(volume, operation) {
		return operationStatus{}, errors.New("data plane: invalid operation status")
	}
	if answer == "none" {
		return operationStatus{State: "none"}, nil
	}
	bad := func() (operationStatus, error) {
		return operationStatus{}, fmt.Errorf("data plane: invalid operation status %q", answer)
	}
	f := strings.SplitN(answer, " ", 4)
	if len(f) < 3 || f[1] != operation || (f[0] == "starting") != (len(f) == 3) {
		return bad()
	}
	epoch, err := decimal(f[2], 64)
	if err != nil || epoch == 0 || strconv.FormatUint(epoch, 10) != f[2] {
		return bad()
	}
	switch f[0] {
	case "starting":
		return operationStatus{State: "starting", Epoch: epoch}, nil
	case "bound":
		id, err := parseDeviceInfo(volume, f[3])
		if err != nil {
			id, err = parseDeviceInfoV2(volume, f[3])
		}
		if err != nil || id.State == "starting" || id.Device == "" {
			return bad()
		}
		return operationStatus{State: "bound", Epoch: epoch, Identity: id}, nil
	}
	return bad()
}

// Only exact historical dispatcher usage answers identify the older protocol. In
// particular, clock quarantine, arbitrary errors and malformed identities do not.
func legacyUsage(err error) bool {
	var reply controlError
	if !errors.As(err, &reply) {
		return false
	}
	switch string(reply) {
	case "usage: attach VOLUME TOKEN HANDOFF [MS] | detach VOLUME | delete VOLUME | status | clock-status | attach-challenge",
		"usage: attach VOLUME TOKEN-BASE64 [MS] | detach VOLUME | delete VOLUME | status",
		"usage: attach VOLUME TOKEN-BASE64 | detach VOLUME | delete VOLUME | status":
		return true
	}
	return false
}

func validState(s string) bool { return s == "starting" || s == "running" || s == "stopping" }

func (s ControlSocket) List(ctx context.Context) (NodeVolumes, error) {
	answer, err := s.command(ctx, "list")
	if legacyUsage(err) {
		return NodeVolumes{Limit: 1}, nil
	}
	if err != nil {
		return NodeVolumes{}, err
	}
	return parseList(answer)
}

func parseList(answer string) (NodeVolumes, error) {
	if len(answer) > 4095 {
		return NodeVolumes{}, errors.New("data plane: oversized list")
	}
	f := strings.Split(answer, " ")
	if len(f) < 2 || f[0] != "limit" || (len(f)-2)%2 != 0 {
		return NodeVolumes{}, fmt.Errorf("data plane: invalid list %q", answer)
	}
	limit, err := decimal(f[1], 64)
	if err != nil || limit < 1 || limit > 16 || (len(f)-2)/2 > int(limit) {
		return NodeVolumes{}, fmt.Errorf("data plane: invalid list %q", answer)
	}
	r := NodeVolumes{Limit: int(limit)}
	seen := make(map[string]bool)
	for i := 2; i < len(f); i += 2 {
		if !domain.ValidID(f[i]) || !validState(f[i+1]) || seen[f[i]] {
			return NodeVolumes{}, fmt.Errorf("data plane: invalid list %q", answer)
		}
		seen[f[i]] = true
		r.Entries = append(r.Entries, VolumeState{Volume: f[i], State: f[i+1]})
	}
	return r, nil
}

func parseDeviceInfo(volume, answer string) (DeviceIdentity, error) {
	if len(answer) > 4095 {
		return DeviceIdentity{}, errors.New("data plane: oversized device-info")
	}
	if answer == "none" {
		return DeviceIdentity{}, nil
	}
	f := strings.Split(answer, " ")
	bad := func() (DeviceIdentity, error) {
		return DeviceIdentity{}, fmt.Errorf("data plane: invalid device-info %q", answer)
	}
	if len(f) != 6 && len(f) != 9 || f[0] != volume || !domain.ValidID(f[0]) || !validState(f[1]) || !canonicalBootUUID(f[2]) {
		return bad()
	}
	if (f[1] == "starting") != (len(f) == 6) {
		return bad()
	}
	r := DeviceIdentity{Volume: f[0], State: f[1], BootUUID: f[2]}
	for i, p := range []*uint64{&r.Instance, &r.Generation, &r.FirstEpoch} {
		n, err := decimal(f[i+3], 64)
		if err != nil || n == 0 {
			return bad()
		}
		*p = n
	}
	if len(f) == 9 {
		r.Device = f[6]
		if !validUblkPath(r.Device) {
			return DeviceIdentity{}, deviceError{r.Device, "not a canonical ublk device path"}
		}
		var err error
		r.Rdev, err = parseDeviceNumber(f[7])
		if err != nil {
			return bad()
		}
		r.Diskseq, err = decimal(f[8], 64)
		if err != nil || r.Diskseq == 0 {
			return bad()
		}
	}
	return r, nil
}

func parseDeviceInfoV2(volume, answer string) (DeviceIdentity, error) {
	if len(answer) > 1023 {
		return DeviceIdentity{}, errors.New("data plane: oversized device-info-v2")
	}
	if answer == "none" {
		return DeviceIdentity{}, nil
	}
	f := strings.Split(answer, " ")
	bad := func() (DeviceIdentity, error) {
		return DeviceIdentity{}, fmt.Errorf("data plane: invalid device-info-v2 %q", answer)
	}
	if len(f) != 7 && len(f) != 10 || f[0] != volume || !domain.ValidID(f[0]) || !validState(f[1]) || !canonicalBootUUID(f[2]) {
		return bad()
	}
	if (f[1] == "starting") != (len(f) == 7) {
		return bad()
	}
	r := DeviceIdentity{Volume: f[0], State: f[1], BootUUID: f[2]}
	for i, p := range []*uint64{&r.Instance, &r.Generation} {
		n, err := decimal(f[i+3], 64)
		if err != nil || n == 0 {
			return bad()
		}
		*p = n
	}
	first, err := decimal(f[5], 64)
	if err != nil || strconv.FormatUint(first, 10) != f[5] {
		return bad()
	}
	r.FirstEpoch = first
	if first == 0 {
		if !canonicalBootUUID(f[6]) {
			return bad()
		}
		r.LID = f[6]
	} else if f[6] != "-" {
		return bad()
	}
	if len(f) == 10 {
		r.Device = f[7]
		if !validUblkPath(r.Device) {
			return DeviceIdentity{}, deviceError{r.Device, "not a canonical ublk device path"}
		}
		r.Rdev, err = parseDeviceNumber(f[8])
		if err != nil {
			return bad()
		}
		r.Diskseq, err = decimal(f[9], 64)
		if err != nil || r.Diskseq == 0 {
			return bad()
		}
	}
	return r, nil
}

func decimal(s string, bits int) (uint64, error) {
	if s == "" {
		return 0, errors.New("empty decimal")
	}
	for _, b := range []byte(s) {
		if b < '0' || b > '9' {
			return 0, errors.New("invalid decimal")
		}
	}
	return strconv.ParseUint(s, 10, bits)
}

func canonicalBootUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range []byte(s) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != "00000000-0000-0000-0000-000000000000"
}

func (s ControlSocket) Delete(ctx context.Context, volume string) error {
	if !domain.ValidID(volume) {
		return errors.New("data plane: invalid volume id")
	}
	_, err := s.command(ctx, "delete "+volume)
	return err
}
