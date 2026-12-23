package csi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flaminio/flaminio/pkg/captoken"
)

const testBoundFields = "v running 12345678-1234-1234-1234-123456789abc 1 2 3 /dev/ublkb4 259:4 5"

func TestParseOperationStatusIsExact(t *testing.T) {
	want := DeviceIdentity{Volume: "v", State: "running", BootUUID: "12345678-1234-1234-1234-123456789abc", Instance: 1, Generation: 2,
		FirstEpoch: 3, Device: "/dev/ublkb4", Rdev: deviceNumber{259, 4}, Diskseq: 5}
	for answer, ok := range map[string]bool{
		"none":                             true,
		"starting " + testOperation + " 9": true,
		"bound " + testOperation + " 9 " + testBoundFields:                                            true,
		"bound " + testOperation + " 9 " + strings.Replace(testBoundFields, "running", "stopping", 1): true,
		"none ":                                                   false,
		"starting " + testOperation:                               false,
		"starting " + testOperation + " 0":                        false,
		"starting " + testOperation + " 9 x":                      false,
		"starting " + testOperation2 + " 9":                       false,
		"starting " + strings.ToUpper(testOperation) + " 9":       false,
		"bound " + testOperation + " 9":                           false,
		"bound " + testOperation + " 09 " + testBoundFields:       false,
		"bound " + testOperation + " 9 " + testBoundFields + " 6": false,
		"bound " + testOperation + " 9 w" + testBoundFields[1:]:   false,
		"bound " + testOperation + " 9 v starting 12345678-1234-1234-1234-123456789abc 1 2 3":             false,
		"bound " + testOperation + " 9 " + strings.Replace(testBoundFields, "/dev/ublkb4", "/dev/sda", 1): false,
		"ready " + testOperation + " 9": false,
	} {
		st, err := parseOperationStatus("v", testOperation, answer)
		if (err == nil) != ok {
			t.Fatalf("%q: err %v, want ok=%v", answer, err, ok)
		}
		if ok && st.State == "bound" {
			id := st.Identity
			id.State = want.State
			if id != want || st.Epoch != 9 {
				t.Fatalf("%q: parsed %+v", answer, st)
			}
		}
	}
}

func TestOperationCommandsAreExactAndValidatedBeforeSending(t *testing.T) {
	token, ticket := bytes.Repeat([]byte{1}, 40), bytes.Repeat([]byte{2}, 30)
	handoff := bytes.Repeat([]byte{3}, captoken.HandoffLen)
	b64 := base64.RawURLEncoding.EncodeToString
	ctx := context.Background()

	lines := make(chan string, 4)
	dp := ControlSocket{Path: controlServer(t, 0, "ok /dev/ublkb3", lines)}
	if dev, err := dp.AttachOperation(ctx, "v", testOperation, token, handoff); err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("attach-operation: %q %v", dev, err)
	}
	if got, want := <-lines, "attach-operation v "+testOperation+" "+b64(token)+" "+b64(handoff); got != want {
		t.Fatalf("sent %q, want %q", got, want)
	}
	if _, err := dp.AttachInitialization(ctx, "v", testOperation, ticket, token, handoff); err != nil {
		t.Fatal(err)
	}
	if got, want := <-lines, "attach-init v "+testOperation+" "+b64(ticket)+" "+b64(token)+" "+b64(handoff); got != want {
		t.Fatalf("sent %q, want %q", got, want)
	}

	statusLines := make(chan string, 4)
	sdp := ControlSocket{Path: controlServer(t, 0, "ok none", statusLines)}
	for purpose, command := range map[operationPurpose]string{purposeNormal: "attachment-status", purposeInitialization: "initialization-status"} {
		if st, err := sdp.OperationStatus(ctx, "v", testOperation, purpose); err != nil || st.State != "none" {
			t.Fatalf("%s: %+v %v", command, st, err)
		}
		if got := <-statusLines; got != command+" v "+testOperation {
			t.Fatalf("sent %q", got)
		}
	}

	// Invalid arguments never reach the socket.
	silent := ControlSocket{Path: controlServer(t, 0, "ok /dev/ublkb3", lines)}
	for name, err := range map[string]error{
		"volume": func() error { _, err := silent.AttachOperation(ctx, "-v", testOperation, token, handoff); return err }(),
		"operation": func() error {
			_, err := silent.AttachOperation(ctx, "v", strings.ToUpper(testOperation), token, handoff)
			return err
		}(),
		"handoff": func() error {
			_, err := silent.AttachOperation(ctx, "v", testOperation, token, handoff[1:])
			return err
		}(),
		"token": func() error {
			_, err := silent.AttachOperation(ctx, "v", testOperation, bytes.Repeat([]byte{1}, 3073), handoff)
			return err
		}(),
		"ticket": func() error {
			_, err := silent.AttachInitialization(ctx, "v", testOperation, nil, token, handoff)
			return err
		}(),
		"purpose":   func() error { _, err := silent.OperationStatus(ctx, "v", testOperation, ""); return err }(),
		"status id": func() error { _, err := silent.OperationStatus(ctx, "v w", testOperation, purposeNormal); return err }(),
	} {
		if err == nil {
			t.Fatalf("%s: invalid argument accepted", name)
		}
	}
	select {
	case line := <-lines:
		t.Fatalf("invalid command sent: %q", line)
	default:
	}
}

func TestOperationRepliesMapStaleAndMalformed(t *testing.T) {
	ctx := context.Background()
	stale := ControlSocket{Path: controlServer(t, 0, "error: v: stale attachment operation or purpose", nil)}
	if _, err := stale.OperationStatus(ctx, "v", testOperation, purposeNormal); !errors.Is(err, errStaleOperation) {
		t.Fatalf("stale status: %v", err)
	}
	other := ControlSocket{Path: controlServer(t, 0, "error: w: stale attachment operation or purpose", nil)}
	if _, err := other.OperationStatus(ctx, "v", testOperation, purposeNormal); err == nil || errors.Is(err, errStaleOperation) {
		t.Fatalf("another volume's stale reply: %v", err)
	}
	bad := ControlSocket{Path: controlServer(t, 0, "ok /dev/sda", nil)}
	if _, err := bad.AttachOperation(ctx, "v", testOperation, []byte{1}, bytes.Repeat([]byte{3}, captoken.HandoffLen)); err == nil {
		t.Fatal("non-ublk device accepted")
	}
	id := DeviceIdentity{Volume: "v", BootUUID: "12345678-1234-1234-1234-123456789abc", Instance: 1, Generation: 2, FirstEpoch: 3, Rdev: deviceNumber{259, 4}, Diskseq: 5}
	detach := ControlSocket{Path: controlServer(t, 0, "error: v: identity: stale attachment", nil)}
	if err := detach.DetachDevice(ctx, id); !errors.Is(err, errStaleDetach) {
		t.Fatalf("stale detach: %v", err)
	}
}

// The operation commands U6b sends are the daemon's grammar (flaminio-io text.rs
// decode_control and control.rs dispatch): the shared corpus's status commands are sent
// byte for byte, its refused volume/operation operands are never sent, and the
// conditional detach orders its lifetime exactly as Identity::parse reads it.
func TestOperationClientMatchesDaemonGrammar(t *testing.T) {
	data, err := os.ReadFile("testdata/control-text-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Lifetimes []struct {
			Words []string
			Valid bool
		} `json:"lifetimes"`
		OperationCommands []struct {
			Value string
			Valid bool
		} `json:"operation_commands"`
		OperationBoundFields []struct {
			Value string
			Valid bool
		} `json:"operation_bound_fields"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	lines := make(chan string, 64)
	dp := ControlSocket{Path: controlServer(t, 0, "ok none", lines)}
	purposes := map[string]operationPurpose{"attachment-status": purposeNormal, "initialization-status": purposeInitialization}
	for _, v := range vectors.OperationCommands {
		f := strings.Fields(v.Value)
		purpose, status := purposes[f[0]]
		if !status || len(f) != 3 {
			continue // the client has no way to send extra operands
		}
		_, err := dp.OperationStatus(ctx, f[1], f[2], purpose)
		if v.Valid {
			if err != nil {
				t.Fatalf("%q: %v", v.Value, err)
			}
			if got := <-lines; got+"\n" != v.Value {
				t.Fatalf("sent %q, daemon vector %q", got, v.Value)
			}
		} else if err == nil {
			t.Fatalf("%q: a command the daemon refuses was sent", v.Value)
		}
	}
	// The attach commands' volume and operation operands follow the same validation.
	for _, v := range vectors.OperationCommands {
		f := strings.Fields(v.Value)
		handoff := bytes.Repeat([]byte{3}, captoken.HandoffLen)
		switch f[0] {
		case "attach-operation":
			_, err = dp.AttachOperation(ctx, f[1], f[2], []byte{1}, handoff)
		case "attach-init":
			_, err = dp.AttachInitialization(ctx, f[1], f[2], []byte{1}, []byte{1}, handoff)
		default:
			continue
		}
		if !validOperationArgs(f[1], f[2]) {
			if err == nil {
				t.Fatalf("%q: invalid operands sent", v.Value)
			}
			continue
		}
		got := <-lines
		g := strings.Fields(got)
		if len(g) != map[string]int{"attach-operation": 5, "attach-init": 6}[f[0]] || g[0] != f[0] || g[1] != f[1] || g[2] != f[2] || got != strings.Join(g, " ") {
			t.Fatalf("sent %q for vector %q", got, v.Value)
		}
		for _, operand := range g[3:] {
			if _, err := base64.RawURLEncoding.Strict().DecodeString(operand); err != nil || len(operand) > 4096 || strings.ContainsAny(operand, "=+/") {
				t.Fatalf("operand %q is not the daemon's unpadded base64url", operand)
			}
		}
	}
	for _, v := range vectors.Lifetimes {
		if !v.Valid {
			continue
		}
		w := v.Words
		id, err := parseDeviceInfo("v", "v running "+strings.Join(w[:4], " ")+" /dev/ublkb1 "+strings.Join(w[4:], " "))
		if err != nil {
			t.Fatalf("lifetime %v: %v", w, err)
		}
		detach := ControlSocket{Path: controlServer(t, 0, "ok detached", lines)}
		if err := detach.DetachDevice(ctx, id); err != nil {
			t.Fatalf("lifetime %v: %v", w, err)
		}
		if got, want := <-lines, "detach-device v "+strings.Join(w, " "); got != want {
			t.Fatalf("sent %q, daemon reads %q", got, want)
		}
	}
	// Each bound suffix vector is accepted after an operation prefix exactly when the
	// daemon's corpus says it is a valid identity.
	for _, v := range vectors.OperationBoundFields {
		_, err := parseOperationStatus("v", testOperation, "bound "+testOperation+" 9 "+v.Value)
		if (err == nil) != v.Valid {
			t.Fatalf("bound %q: %v", v.Value, err)
		}
	}
}

// The epoch of an operation status is canonical nonzero u64 decimal (79-U6b-13); the
// daemon's own error for an invalid operation is never the stale sentinel; a stale
// reply names this volume exactly.
func TestOperationStatusEpochAndSentinels(t *testing.T) {
	for answer, ok := range map[string]bool{
		"starting " + testOperation + " 18446744073709551615":                                      true,
		"starting " + testOperation + " 18446744073709551616":                                      false,
		"starting " + testOperation + " +9":                                                        false,
		"starting " + testOperation + " 9 ":                                                        false,
		"starting  " + testOperation + " 9":                                                        false,
		"starting " + testOperation + "  9":                                                        false,
		"Starting " + testOperation + " 9":                                                         false,
		"bound " + testOperation + " 1 " + testBoundFields:                                         true,
		"bound " + testOperation + " 1  " + testBoundFields:                                        false,
		"bound " + testOperation + " 1 " + strings.Replace(testBoundFields, "259:4", "259:04x", 1): false,
	} {
		if _, err := parseOperationStatus("v", testOperation, answer); (err == nil) != ok {
			t.Fatalf("%q: err %v, want ok=%v", answer, err, ok)
		}
	}
	ctx := context.Background()
	for reply, stale := range map[string]bool{
		"error: v: stale attachment operation or purpose":  true,
		"error: invalid attachment operation":              false,
		"error: v: stale attachment operation or purpose ": false,
		"error: v: identity: stale attachment":             false,
		"error: v: device identity unavailable":            false,
	} {
		dp := ControlSocket{Path: controlServer(t, 0, reply, nil)}
		_, err := dp.OperationStatus(ctx, "v", testOperation, purposeInitialization)
		if err == nil || errors.Is(err, errStaleOperation) != stale {
			t.Fatalf("%q: %v", reply, err)
		}
	}
	id := DeviceIdentity{Volume: "v", BootUUID: "12345678-1234-1234-1234-123456789abc", Instance: 1, Generation: 2, FirstEpoch: 3, Rdev: deviceNumber{259, 4}, Diskseq: 5}
	for reply, want := range map[string]error{
		"ok detached":                          nil,
		"ok absent":                            nil,
		"ok":                                   errors.New("invalid"),
		"ok stopped":                           errors.New("invalid"),
		"error: v: identity: stale attachment": errStaleDetach,
		"error: w: identity: stale attachment": errors.New("other volume"),
		"error: v: identity: invalid attachment identity": errors.New("invalid"),
		"error: v is attaching":                           errors.New("busy"),
	} {
		dp := ControlSocket{Path: controlServer(t, 0, reply, nil)}
		err := dp.DetachDevice(ctx, id)
		switch {
		case want == nil && err != nil, want != nil && err == nil:
			t.Fatalf("%q: %v", reply, err)
		case errors.Is(want, errStaleDetach) != errors.Is(err, errStaleDetach):
			t.Fatalf("%q: stale sentinel %v", reply, err)
		}
	}
	// A conditional detach never goes out with an incomplete lifetime.
	lines := make(chan string, 1)
	silent := ControlSocket{Path: controlServer(t, 0, "ok detached", lines)}
	for _, bad := range []DeviceIdentity{{}, {Volume: "v"}, func() DeviceIdentity { b := id; b.Diskseq = 0; return b }(),
		func() DeviceIdentity { b := id; b.BootUUID = "00000000-0000-0000-0000-000000000000"; return b }(),
		func() DeviceIdentity { b := id; b.Volume = "v w"; return b }()} {
		if err := silent.DetachDevice(ctx, bad); err == nil {
			t.Fatalf("incomplete lifetime %+v accepted", bad)
		}
	}
	select {
	case line := <-lines:
		t.Fatalf("sent %q", line)
	default:
	}
}

// An operation attach is sent once: a lost reply is an error for the caller, which
// recovers through the exact operation status, never a resend (79-U6b-13).
func TestOperationAttachIsNeverResent(t *testing.T) {
	lines := make(chan string, 8)
	dp := ControlSocket{Path: controlServer(t, 0, "", lines), Timeout: 50 * time.Millisecond}
	handoff := bytes.Repeat([]byte{3}, captoken.HandoffLen)
	if _, err := dp.AttachOperation(context.Background(), "v", testOperation, []byte{1}, handoff); err == nil {
		t.Fatal("lost reply reported success")
	}
	busy := ControlSocket{Path: controlServer(t, 0, "error: v: has an existing device lifetime; retry this handoff only after that device stops", lines)}
	if _, err := busy.AttachInitialization(context.Background(), "v", testOperation, []byte{1}, []byte{1}, handoff); err == nil {
		t.Fatal("refusal reported success")
	}
	if len(lines) != 2 {
		t.Fatalf("operation attach sent %d times", len(lines))
	}
	for reply, ok := range map[string]bool{"ok /dev/ublkb0": true, "ok": false, "ok /dev/ublkb1 extra": false, "ok /dev/ublkb01": false} {
		dp := ControlSocket{Path: controlServer(t, 0, reply, nil)}
		if _, err := dp.AttachOperation(context.Background(), "v", testOperation, []byte{1}, handoff); (err == nil) != ok {
			t.Fatalf("%q: %v", reply, err)
		}
	}
	// The credential operands' upper bound is the daemon's 4096 characters.
	edge := bytes.Repeat([]byte{1}, 3072)
	if base64.RawURLEncoding.EncodedLen(len(edge)) != 4096 {
		t.Fatal("edge length")
	}
	ok := ControlSocket{Path: controlServer(t, 0, "ok /dev/ublkb0", nil)}
	if _, err := ok.AttachInitialization(context.Background(), "v", testOperation, edge, edge, handoff); err != nil {
		t.Fatalf("4096-character operands refused: %v", err)
	}
	if _, err := ok.AttachInitialization(context.Background(), "v", testOperation, append(edge, 1), edge, handoff); err == nil {
		t.Fatal("4097-character ticket accepted")
	}
}

// The daemon's side of this exchange is runtime.rs's
// first_epoch_zero_exchange_matches_the_csi_driver, over the same file.
func TestFirstEpochZeroExchange(t *testing.T) {
	type step struct{ Command, Answer string }
	var x struct {
		Volume, Operation string
		LID               string `json:"legacy_incarnation"`
		Epoch             uint64
		StatusV1          step `json:"status_v1"`
		StatusStarting    step `json:"status_starting"`
		StatusBound       step `json:"status_bound"`
		DetachStale       step `json:"detach_stale"`
		Detach            step
	}
	data, err := os.ReadFile("testdata/first-epoch-zero-control.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &x); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(call func(ControlSocket) error, steps ...step) error {
		t.Helper()
		lines := make(chan string, len(steps)+1)
		answers := make(map[string]string)
		for _, s := range steps {
			answers[s.Command] = s.Answer
		}
		err := call(ControlSocket{Path: controlServerFunc(t, 0, func(line string) string { return answers[line] }, lines)})
		// The server passes on each command before it answers, so all are here by now.
		close(lines)
		var sent, want []string
		for line := range lines {
			sent = append(sent, line)
		}
		for _, s := range steps {
			want = append(want, s.Command)
		}
		if !slices.Equal(sent, want) {
			t.Fatalf("sent %q, want %q: %v", sent, want, err)
		}
		return err
	}
	var got operationStatus
	status := func(s ControlSocket) (err error) {
		got, err = s.OperationStatus(ctx, x.Volume, x.Operation, purposeNormal)
		return err
	}
	if err := run(status, x.StatusV1, x.StatusStarting); err != nil || got != (operationStatus{State: "starting", Epoch: x.Epoch}) {
		t.Fatalf("starting: %+v %v", got, err)
	}
	if err := run(status, x.StatusV1, x.StatusBound); err != nil {
		t.Fatal(err)
	}
	if got.State != "bound" || got.Epoch != x.Epoch || got.Identity.FirstEpoch != 0 || got.Identity.LID != x.LID || !got.Identity.validLifetime() {
		t.Fatalf("bound: %+v", got)
	}
	id := got.Identity
	// A refusal of the versioned command is not retried, and a stale operation stays one.
	stale := step{x.StatusBound.Command, "error: v: stale attachment operation or purpose"}
	if err := run(status, x.StatusV1, stale); !errors.Is(err, errStaleOperation) {
		t.Fatalf("stale: %v", err)
	}
	detach := func(s ControlSocket) error { return s.DetachDevice(ctx, id) }
	if err := run(detach, x.Detach); err != nil {
		t.Fatal(err)
	}
	id.LID = strings.Replace(id.LID, "01", "02", 1)
	if err := run(detach, x.DetachStale); !errors.Is(err, errStaleDetach) {
		t.Fatalf("another incarnation: %v", err)
	}
	id.LID = ""
	if err := run(detach); err == nil {
		t.Fatal("detached a volume of first epoch 0 without its incarnation")
	}
}
