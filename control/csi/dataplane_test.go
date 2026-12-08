package csi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/flaminio/flaminio/meta/domain"
	"google.golang.org/grpc/codes"
)

// controlServer listens on a Unix socket and, for each connection, reads the command, waits
// `delay`, then answers `answer`; with no answer it holds the connection until the test ends.
// The commands it read go to `lines`, if not nil. The socket lives in a short directory: macOS
// allows socket paths of only 104 bytes.
func controlServer(t *testing.T, delay time.Duration, answer string, lines chan<- string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fl")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "c.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			if lines != nil {
				lines <- strings.TrimSpace(line)
			}
			if answer == "" {
				<-done
			} else {
				time.Sleep(delay)
				_, _ = conn.Write([]byte(answer + "\n"))
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		close(done)
		_ = l.Close()
		<-served
		_ = os.RemoveAll(dir)
	})
	return path
}

func TestControlSocketGivesUpOnASilentDataPlane(t *testing.T) {
	path := controlServer(t, 0, "", nil)
	start := time.Now()
	_, err := ControlSocket{Path: path, Timeout: 50 * time.Millisecond}.Attach(context.Background(), "v", []byte("t"), make([]byte, 134))
	if err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("got %v, want no answer", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("gave up after %v", d)
	}
}

func TestConditionalDetachExactTupleAndStrictReplies(t *testing.T) {
	expected := fixtureIdentity("v")
	wire := "detach-device v 01234567-89ab-cdef-0123-456789abcdef 7 1 1 240:1 11"
	for _, answer := range []string{"ok detached", "ok absent", "ok", "ok detached extra", "ok absent ", "ok none", "ok /dev/ublkb1", "error: v: identity: stale attachment", "error: usage: detach VOLUME"} {
		t.Run(answer, func(t *testing.T) {
			lines := make(chan string, 3)
			dp := ControlSocket{Path: controlServer(t, 0, answer, lines)}
			err := dp.DetachDevice(context.Background(), expected)
			if (err == nil) != (answer == "ok detached" || answer == "ok absent") {
				t.Fatalf("answer=%q err=%v", answer, err)
			}
			if got := <-lines; got != wire {
				t.Fatalf("command=%q want=%q", got, wire)
			}
			if len(lines) != 0 {
				t.Fatal("unexpected legacy retry")
			}
		})
	}
	for _, field := range []string{"volume", "boot", "instance", "generation", "first-epoch", "rdev", "diskseq"} {
		t.Run(field, func(t *testing.T) {
			id := expected
			want := wire
			switch field {
			case "volume":
				id.Volume = "w"
				want = strings.Replace(wire, " v ", " w ", 1)
			case "boot":
				id.BootUUID = "11234567-89ab-cdef-0123-456789abcdef"
				want = strings.Replace(wire, "01234567", "11234567", 1)
			case "instance":
				id.Instance++
				want = strings.Replace(wire, " 7 1 1 ", " 8 1 1 ", 1)
			case "generation":
				id.Generation++
				want = strings.Replace(wire, " 7 1 1 ", " 7 2 1 ", 1)
			case "first-epoch":
				id.FirstEpoch++
				want = strings.Replace(wire, " 7 1 1 ", " 7 1 2 ", 1)
			case "rdev":
				id.Rdev.Minor++
				want = strings.Replace(wire, "240:1", "240:2", 1)
			case "diskseq":
				id.Diskseq++
				want = strings.TrimSuffix(wire, "11") + "12"
			}
			lines := make(chan string, 3)
			dp := ControlSocket{Path: controlServer(t, 0, "error: v: identity: stale attachment", lines)}
			for range 2 {
				if err := dp.DetachDevice(context.Background(), id); err == nil {
					t.Fatal("stale tuple accepted")
				}
				if got := <-lines; got != want {
					t.Fatalf("changed/reduced expected tuple %q want %q", got, want)
				}
			}
			if len(lines) != 0 {
				t.Fatal("stale reply caused name-only fallback")
			}
		})
	}
}

func TestConditionalDetachValidatesBeforeSocketAndDoesNotReplayUncertainty(t *testing.T) {
	for _, name := range []string{"volume", "volume-line", "boot-case", "boot-zero", "instance", "generation", "first-epoch", "diskseq", "rdev"} {
		t.Run(name, func(t *testing.T) {
			id := fixtureIdentity("v")
			switch name {
			case "volume":
				id.Volume = "../v"
			case "volume-line":
				id.Volume = "v\ndetach w"
			case "boot-case":
				id.BootUUID = strings.ToUpper(id.BootUUID)
			case "boot-zero":
				id.BootUUID = "00000000-0000-0000-0000-000000000000"
			case "instance":
				id.Instance = 0
			case "generation":
				id.Generation = 0
			case "first-epoch":
				id.FirstEpoch = 0
			case "diskseq":
				id.Diskseq = 0
			case "rdev":
				id.Rdev = deviceNumber{}
			}
			err := (ControlSocket{Path: "/missing/not-contacted"}).DetachDevice(context.Background(), id)
			if err == nil || !strings.Contains(err.Error(), "complete valid device lifetime") {
				t.Fatalf("validation did not precede socket: %v", err)
			}
		})
	}
	lines := make(chan string, 3)
	dp := ControlSocket{Path: controlServer(t, 0, "", lines), Timeout: 30 * time.Millisecond}
	if err := dp.DetachDevice(context.Background(), fixtureIdentity("v")); err == nil {
		t.Fatal("uncertain detach reported success")
	}
	if got := <-lines; !strings.HasPrefix(got, "detach-device v ") {
		t.Fatalf("command %q", got)
	}
	if len(lines) != 0 {
		t.Fatal("transport uncertainty replayed a detach")
	}
}

func TestControlSocketKeepsTheCallersEarlierDeadline(t *testing.T) {
	path := controlServer(t, 0, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ControlSocket{Path: path, Timeout: 10 * time.Second}.Attach(ctx, "v", []byte("t"), make([]byte, 134))
	if err == nil {
		t.Fatal("attach succeeded")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("gave up after %v", d)
	}
}

func TestControlSocketDefaultWaitsForTheDataPlane(t *testing.T) {
	// main.go sets no Timeout; a negative one falls back too. That the default is above the
	// data plane's own limits is checked on the Rust side, which reads it (control.rs).
	for _, s := range []ControlSocket{{}, {Timeout: -time.Second}} {
		if got := s.timeout(); got != DefaultControlTimeout {
			t.Fatalf("timeout() with %v = %v, want %v", s.Timeout, got, DefaultControlTimeout)
		}
	}
	path := controlServer(t, 200*time.Millisecond, "ok /dev/ublkb3", nil)
	dev, err := ControlSocket{Path: path}.Attach(context.Background(), "v", []byte("t"), make([]byte, 134))
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("got %q, %v", dev, err)
	}
}

func TestControlSocketTellsTheDataPlaneItsTimeLeft(t *testing.T) {
	lines := make(chan string, 1)
	path := controlServer(t, 0, "ok /dev/ublkb3", lines)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := (ControlSocket{Path: path}).Attach(ctx, "v", []byte("t"), make([]byte, 134)); err != nil {
		t.Fatal(err)
	}
	// "attach v dA== HANDOFF MS": the caller's 3 s, less the answer's margin.
	fields := strings.Fields(<-lines)
	if len(fields) != 5 {
		t.Fatalf("command %q", fields)
	}
	ms, err := strconv.Atoi(fields[4])
	if err != nil || ms > 2000 || ms < 1500 {
		t.Fatalf("time left %q, want about 2000 ms", fields[4])
	}
}

// An older data plane cannot verify process freshness and must be refused.
func TestControlSocketRefusesAnOlderDataPlane(t *testing.T) {
	dir, err := os.MkdirTemp("", "fl")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "c.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			answer := "ok /dev/ublkb3"
			if len(strings.Fields(line)) != 3 {
				answer = "error: usage: attach VOLUME TOKEN-BASE64 | detach VOLUME | delete VOLUME | status"
			}
			_, _ = conn.Write([]byte(answer + "\n"))
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-served
		_ = os.RemoveAll(dir)
	})
	dev, err := ControlSocket{Path: path}.Attach(context.Background(), "v", []byte("t"), make([]byte, 134))
	if err == nil || dev != "" || !strings.Contains(err.Error(), "usage: attach") {
		t.Fatalf("got %q, %v; want old-server refusal", dev, err)
	}
}

func TestAttachChallengeRejectsOldMalformedAndZeroReplies(t *testing.T) {
	for _, answer := range []string{"ok none", "ok " + strings.Repeat("0", 64), "ok " + strings.Repeat("A", 64), "ok " + strings.Repeat("1", 63), "error: unknown command"} {
		t.Run(answer, func(t *testing.T) {
			path := controlServer(t, 0, answer, nil)
			if _, err := (ControlSocket{Path: path}).AttachChallenge(context.Background()); err == nil {
				t.Fatal("invalid challenge admitted")
			}
		})
	}
}
func TestControlSocketRetriesExactEncodedProofWithoutLegacyFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	lines := make(chan string, 3)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3; i++ {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			lines <- strings.TrimSpace(line)
			answer := "error: v has an existing device lifetime; retry this handoff only after that device stops"
			if i == 1 {
				answer = "error: v: the node dropped the attach without an answer (see its log)"
			}
			if i == 2 {
				answer = "ok /dev/ublkb83"
			}
			_, _ = conn.Write([]byte(answer + "\n"))
			_ = conn.Close()
		}
	}()
	token := []byte{0xfb, 0xff, 0x01}
	handoff := bytes.Repeat([]byte{0xfb}, 134)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	dev, err := (ControlSocket{Path: path}).Attach(ctx, "v", token, handoff)
	if err != nil || dev != "/dev/ublkb83" {
		t.Fatalf("%q %v", dev, err)
	}
	<-done
	for i := 0; i < 3; i++ {
		fields := strings.Fields(<-lines)
		if len(fields) != 5 || fields[0] != "attach" || fields[2] != base64.StdEncoding.EncodeToString(token) || fields[3] != base64.RawURLEncoding.EncodeToString(handoff) || len(fields[3]) != 179 {
			t.Fatalf("changed/legacy encoding: %q", fields)
		}
	}
}

func TestControlSocketRejectsIDsBeforeSendingCommands(t *testing.T) {
	s := ControlSocket{Path: "/missing/not-contacted"}
	for _, volume := range []string{"", "-v", "_v", ".v", "v\nstatus", "v w", "v/../w", strings.Repeat("v", 129), "é", "v\x00"} {
		for _, call := range []func() error{
			func() error { _, e := s.Attach(context.Background(), volume, []byte("t"), make([]byte, 134)); return e },
			func() error { return s.Detach(context.Background(), volume) },
			func() error { return s.Delete(context.Background(), volume) },
			func() error { _, e := s.DeviceInfo(context.Background(), volume); return e },
			func() error { _, e := s.VolumeStatus(context.Background(), volume); return e },
		} {
			if err := call(); err == nil || !strings.Contains(err.Error(), "volume") || strings.Contains(err.Error(), "connect") {
				t.Fatalf("%q reached the socket: %v", volume, err)
			}
		}
	}
}

func TestControlSocketListAndExactLegacyFallback(t *testing.T) {
	const oldUsage = "error: usage: attach VOLUME TOKEN HANDOFF [MS] | detach VOLUME | delete VOLUME | status | clock-status | attach-challenge"
	for _, tc := range []struct {
		answer string
		limit  int
	}{
		{"ok limit 8 a running b stopping c starting", 8}, {"ok limit 16", 16}, {oldUsage, 1},
		{"ok limit 0", 0}, {"ok limit 17", 0}, {"ok limit 8 v running suffix", 0},
		{"ok limit 1 v running w starting", 0}, {"ok limit 8 v running v starting", 0},
		{"ok limit 8 -v running", 0}, {"ok limit 8 v started", 0}, {"ok limit 8 ", 0},
		{"error: usage: truncated", 0}, {oldUsage + " suffix", 0}, {"error: clock quarantined; operator restart required", 0},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			s := ControlSocket{Path: controlServer(t, 0, tc.answer, nil)}
			n := &Node{NodeID: "a", Dataplane: s}
			r, err := n.NodeGetInfo(context.Background(), nil)
			if tc.limit == 0 {
				if err == nil {
					t.Fatalf("accepted %q: %+v", tc.answer, r)
				}
			} else if err != nil || r.MaxVolumesPerNode != int64(tc.limit) {
				t.Fatalf("got %v %v, want %d", r, err, tc.limit)
			}
		})
	}
}

func TestControlSocketStrictIdentityAndStatus(t *testing.T) {
	valid := "v running 01234567-89ab-cdef-0123-456789abcdef 7 3 2 /dev/ublkb1048575 240:1 11"
	for _, answer := range []string{valid, "none", "v starting 01234567-89ab-cdef-0123-456789abcdef 7 3 2"} {
		if _, err := parseDeviceInfo("v", answer); err != nil {
			t.Fatalf("%q: %v", answer, err)
		}
	}
	for _, answer := range []string{
		valid + " suffix", " " + valid, valid + " ", strings.Replace(valid, "v running", "w running", 1),
		strings.Replace(valid, "89ab", "89AB", 1), strings.Replace(valid, "01234567-89ab-cdef-0123-456789abcdef", "00000000-0000-0000-0000-000000000000", 1),
		strings.Replace(valid, " 7 ", " 0 ", 1), strings.Replace(valid, " 3 ", " 0 ", 1), strings.Replace(valid, " 2 ", " 0 ", 1),
		strings.Replace(valid, " 7 ", " 18446744073709551616 ", 1), strings.Replace(valid, " 7 ", " +7 ", 1),
		strings.Replace(valid, "240:1", "4294967296:1", 1), strings.Replace(valid, "240:1", "240:1:2", 1),
		strings.Replace(valid, " 11", " 0", 1), strings.Replace(valid, "/dev/ublkb1048575", "/dev/ublkb1048576", 1),
		strings.Replace(valid, "/dev/ublkb1048575", "/dev/ublkb01", 1), strings.Replace(valid, "/dev/ublkb1048575", "/dev/loop1", 1),
		"v running 01234567-89ab-cdef-0123-456789abcdef 7 3 2",
	} {
		if _, err := parseDeviceInfo("v", answer); err == nil {
			t.Fatalf("accepted %q", answer)
		}
	}
	for _, tc := range []struct {
		answer string
		valid  bool
	}{
		{"ok v running /dev/ublkb3 240:1 7 3", true}, {"ok v starting", true}, {"ok none", true},
		{"ok v running /dev/ublkb3 240:1 7 3 suffix", false}, {"ok v running /dev/ublkb3 240:1 0 3", false}, {"ok v running", false},
	} {
		s := ControlSocket{Path: controlServer(t, 0, tc.answer, nil)}
		_, err := s.VolumeStatus(context.Background(), "v")
		if (err == nil) != tc.valid {
			t.Fatalf("%q: %v", tc.answer, err)
		}
	}
}

func TestAttachErrorMappingUsesRequestedVolumePrefix(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{controlError("v: limit: 8 volumes attached or attaching"), codes.ResourceExhausted},
		{controlError("v: limit: no ublk id left in this run; restart the node"), codes.ResourceExhausted},
		{controlError("w: limit: 8 volumes attached or attaching"), codes.Unavailable},
		{controlError("v: epoch: at or below the volume's durable run mark"), codes.FailedPrecondition},
		{controlError("v: epoch: at or below a local replica's durable fence"), codes.FailedPrecondition},
		{controlError("v: epoch: stale metadata epoch"), codes.FailedPrecondition},
		{controlError("w: epoch: stale metadata epoch"), codes.Unavailable},
		{controlError("prefix v: epoch: stale metadata epoch"), codes.Unavailable},
		{controlError("v: no answer within 50 s"), codes.DeadlineExceeded},
		{controlError("v: its caller's time ran out before it could begin"), codes.DeadlineExceeded},
		{controlError("v: no answer from the metadata service before the attach deadline"), codes.DeadlineExceeded},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{controlError("v is starting here"), codes.Unavailable}, {controlError("v is stopping here"), codes.FailedPrecondition},
		{controlError("one volume at a time"), codes.ResourceExhausted},
	} {
		wantCode(t, tc.err.Error(), attachError("v", tc.err), tc.code)
	}
}

func TestControlSocketAnswerBoundAndPrintableASCII(t *testing.T) {
	for _, answer := range []string{"ok " + strings.Repeat("x", 4093), "ok v\x00x", "ok v\tx", "ok v\rx", "ok é"} {
		s := ControlSocket{Path: controlServer(t, 0, answer, nil)}
		if _, err := s.command(context.Background(), "list"); err == nil {
			t.Fatalf("accepted invalid answer of %d bytes", len(answer))
		}
	}
}

func TestLegacyUsageDoesNotAuthorizePreProofDaemon(t *testing.T) {
	const oldUsage = "error: usage: attach VOLUME TOKEN-BASE64 [MS] | detach VOLUME | delete VOLUME | status"
	lines := make(chan string, 3)
	dp := ControlSocket{Path: controlServer(t, 0, oldUsage, lines)}
	mnt := newFakeMounter()
	n := &Node{NodeID: "a", Dataplane: dp, Mounter: mnt}
	_, err := n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: t.TempDir(), VolumeCapability: mountCap("ext4")})
	wantCode(t, "pre-proof daemon", err, codes.Unavailable)
	if <-lines != "device-info v" || <-lines != "attach-challenge" || len(lines) != 0 || mnt.probes+mnt.formats+mnt.mountCalls != 0 {
		t.Fatal("legacy usage authorized effects")
	}
	if _, err := dp.DeviceInfo(context.Background(), "v"); !errors.Is(err, errLegacyDeviceInfo) {
		t.Fatalf("legacy grammar not recognized: %v", err)
	}
}

// The daemon and CSI consume one corpus so ASCII IDs and lifetime bounds cannot drift.
func TestSharedControlTextVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/control-text-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		IDs []struct {
			Value string
			Valid bool
		} `json:"ids"`
		UblkIDs []struct {
			Value string
			Valid bool
		} `json:"ublk_ids"`
		Lifetimes []struct {
			Words []string
			Valid bool
		} `json:"lifetimes"`
		Operations []struct {
			Value string
			Valid bool
		} `json:"operations"`
		Credentials []struct {
			Value string
			Valid bool
		} `json:"credentials"`
		OperationBoundFields []struct {
			Value string
			Valid bool
		} `json:"operation_bound_fields"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.IDs {
		if got := domain.ValidID(v.Value); got != v.Valid {
			t.Errorf("ID %q: %v", v.Value, got)
		}
	}
	for _, v := range vectors.UblkIDs {
		if got := validUblkPath("/dev/ublkb" + v.Value); got != v.Valid {
			t.Errorf("ublk %q: %v", v.Value, got)
		}
	}
	for _, v := range vectors.Lifetimes {
		w := v.Words
		answer := "v running " + strings.Join(w[:4], " ") + " /dev/ublkb1 " + strings.Join(w[4:], " ")
		_, err := parseDeviceInfo("v", answer)
		if (err == nil) != v.Valid {
			t.Errorf("lifetime %q: %v", w, err)
		}
	}
	for _, v := range vectors.Operations {
		if got := domain.ValidInitializationOperation(v.Value); got != v.Valid {
			t.Errorf("operation %q: %v", v.Value, got)
		}
	}
	for _, v := range vectors.Credentials {
		_, err := base64.RawURLEncoding.Strict().DecodeString(v.Value)
		got := err == nil && len(v.Value) > 0 && len(v.Value) <= 4096
		if got != v.Valid {
			t.Errorf("credential length %d: %v", len(v.Value), got)
		}
	}
	// Operation prefixes are consumed by U6; their bound suffix already uses #15's parser.
	for _, v := range vectors.OperationBoundFields {
		_, err := parseDeviceInfo("v", v.Value)
		if (err == nil) != v.Valid {
			t.Errorf("bound suffix %q: %v", v.Value, err)
		}
	}
}

func FuzzControlReplies(f *testing.F) {
	for _, seed := range []string{"none", "v starting 12345678-1234-1234-1234-123456789abc 1 2 3", "v running 12345678-1234-1234-1234-123456789abc 1 2 3 /dev/ublkb1 259:1 4", "limit 8 v running w starting", "limit 1 v running v stopping", "v starting", "v running /dev/ublkb1 259:1 2 3", strings.Repeat("x", 4097)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, answer string) {
		if list, err := parseList(answer); err == nil {
			if list.Limit < 1 || list.Limit > 16 || len(list.Entries) > list.Limit {
				t.Fatal("invalid list admitted")
			}
			seen := make(map[string]bool)
			for _, entry := range list.Entries {
				if !domain.ValidID(entry.Volume) || !validState(entry.State) || seen[entry.Volume] {
					t.Fatal("invalid or duplicate list entry")
				}
				seen[entry.Volume] = true
			}
		}
		if status, err := parseVolumeStatus("v", answer); err == nil && status.State != "" {
			if status.Volume != "v" || !validState(status.State) {
				t.Fatal("invalid status admitted")
			}
			if status.Device != "" && (!validUblkPath(status.Device) || status.Instance == 0 || status.Generation == 0) {
				t.Fatal("invalid status lifetime")
			}
		}
		id, err := parseDeviceInfo("v", answer)
		if err != nil || id.State == "" {
			return
		}
		if id.Volume != "v" || id.Instance == 0 || id.Generation == 0 || id.FirstEpoch == 0 {
			t.Fatal("invalid identity admitted")
		}
		if id.State != "starting" && (!validUblkPath(id.Device) || id.Diskseq == 0) {
			t.Fatal("invalid device admitted")
		}
	})
}
