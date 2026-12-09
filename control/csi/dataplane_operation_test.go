package csi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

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
