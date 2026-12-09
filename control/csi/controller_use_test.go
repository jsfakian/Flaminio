package csi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"maps"
	"net"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
)

func createWith(t *testing.T, c *Controller, name string, caps ...*csi.VolumeCapability) error {
	t.Helper()
	_, err := c.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: name, CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 20},
		Parameters: map[string]string{"replicas": "1"}, VolumeCapabilities: caps,
	})
	return err
}

// docs/issues/79: new explicit profiles create FreshFs or SealedRaw; the profile is
// immutable create identity across retries; mixed requests create nothing.
func TestControllerCreateProfile(t *testing.T) {
	m := metaFixture(t)
	c := &Controller{Meta: m, UseAuthority: true}
	ctx := context.Background()
	for _, x := range []struct {
		name    string
		caps    []*csi.VolumeCapability
		profile metav1.UseProfile
		state   metav1.InitializationPhase
	}{
		{"pvc-fs", []*csi.VolumeCapability{mountCap("")}, metav1.UseProfile_USE_PROFILE_EXT4, metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS},
		{"pvc-raw", []*csi.VolumeCapability{blockCap()}, metav1.UseProfile_USE_PROFILE_RAW, metav1.InitializationPhase_INITIALIZATION_PHASE_SEALED_RAW},
	} {
		wantCode(t, x.name, createWith(t, c, x.name, x.caps...), codes.OK)
		v, err := m.GetVolume(ctx, x.name)
		if err != nil || v.GetUseProfile() != x.profile || v.GetInitialization().GetState() != x.state {
			t.Fatalf("%s: %v %v %v", x.name, v.GetUseProfile(), v.GetInitialization(), err)
		}
		wantCode(t, x.name+" retry", createWith(t, c, x.name, x.caps...), codes.OK)
	}
	// Normalized-equal capabilities are the same profile; a different profile is not.
	wantCode(t, "fs retry spelled ext4 with flags", createWith(t, c, "pvc-fs", mountCap("ext4"), modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER, false, "noexec")), codes.OK)
	wantCode(t, "fs volume retried as block", createWith(t, c, "pvc-fs", blockCap()), codes.AlreadyExists)
	wantCode(t, "raw volume retried as fs", createWith(t, c, "pvc-raw", mountCap("")), codes.AlreadyExists)

	wantCode(t, "mixed", createWith(t, c, "pvc-mixed", mountCap(""), blockCap()), codes.InvalidArgument)
	wantCode(t, "bad flag", createWith(t, c, "pvc-mixed", modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, false, "discard")), codes.InvalidArgument)
	_, err := m.GetVolume(ctx, "pvc-mixed")
	wantCode(t, "refused create left a volume", err, codes.NotFound)

	// A volume created without a profile is Unknown; an explicit retry cannot match it.
	off := &Controller{Meta: m}
	wantCode(t, "gate off", createWith(t, off, "pvc-legacy", mountCap("")), codes.OK)
	if v, _ := m.GetVolume(ctx, "pvc-legacy"); v.GetUseProfile() != metav1.UseProfile_USE_PROFILE_UNKNOWN ||
		v.GetInitialization().GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_UNKNOWN {
		t.Fatalf("gate off: %v %v", v.GetUseProfile(), v.GetInitialization())
	}
	wantCode(t, "explicit retry of an unknown volume", createWith(t, c, "pvc-legacy", mountCap("")), codes.AlreadyExists)
	wantCode(t, "unknown retry of an explicit volume", createWith(t, off, "pvc-fs", mountCap("")), codes.AlreadyExists)
}

func TestControllerCreateProfileReplyChecked(t *testing.T) {
	f := &geometryMetaFake{}
	c := &Controller{Meta: serveMeta(t, f), UseAuthority: true}
	// The fake echoes no profile: the reply is not the requested volume.
	wantCode(t, "reply without profile", createWith(t, c, "pvc", mountCap("")), codes.Internal)
	if f.created.GetUseProfile() != metav1.UseProfile_USE_PROFILE_EXT4 {
		t.Fatalf("sent profile %v", f.created.GetUseProfile())
	}
	f.createCode = codes.AlreadyExists
	wantCode(t, "check reply without profile", createWith(t, c, "pvc", blockCap()), codes.Internal)
	if f.checked.GetDesired().GetUseProfile() != metav1.UseProfile_USE_PROFILE_RAW {
		t.Fatalf("checked profile %v", f.checked.GetDesired().GetUseProfile())
	}
	// Off, nothing is sent, so an old reply stays compatible.
	f.createCode = codes.OK
	c.UseAuthority = false
	wantCode(t, "gate off", createWith(t, c, "pvc", mountCap("")), codes.OK)
	if f.created.GetUseProfile() != metav1.UseProfile_USE_PROFILE_UNKNOWN {
		t.Fatalf("gate off sent profile %v", f.created.GetUseProfile())
	}
}

func publishWith(c *Controller, volume, node string, vc *csi.VolumeCapability) (string, error) {
	r, err := c.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: volume, NodeId: node, VolumeCapability: vc})
	return r.GetPublishContext()["epoch"], err
}

// Target placement through PrepareVolumeUse: FreshFs moves under a new epoch with no token,
// same-target retries keep the epoch, Reserved work stays put, profiles never convert.
func TestControllerPublishPrepare(t *testing.T) {
	m := metaFixture(t)
	c := &Controller{Meta: m, UseAuthority: true}
	ctx := context.Background()
	wantCode(t, "create fs", createWith(t, c, "pvc-fs", mountCap("")), codes.OK)
	v0, _ := m.GetVolume(ctx, "pvc-fs")
	first := v0.GetInitialization().GetFirstEpoch()
	state := func(name string) *metav1.Volume {
		t.Helper()
		v, err := m.GetVolume(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	wantCode(t, "block capability on an fs volume", func() error { _, err := publishWith(c, "pvc-fs", "a", blockCap()); return err }(), codes.FailedPrecondition)
	if v := state("pvc-fs"); v.GetTarget() != "" || v.GetEpoch() != v0.GetEpoch() {
		t.Fatalf("refused publish changed the volume: %s %d", v.GetTarget(), v.GetEpoch())
	}
	e1, err := publishWith(c, "pvc-fs", "a", mountCap(""))
	if v := state("pvc-fs"); err != nil || v.GetTarget() != "a" || v.GetEpoch() != v0.GetEpoch()+1 || e1 == "" ||
		v.GetInitialization().GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS {
		t.Fatalf("first publish: %v %v %d", err, v.GetTarget(), v.GetEpoch())
	}
	e2, err := publishWith(c, "pvc-fs", "a", mountCap("ext4"))
	if err != nil || e2 != e1 || state("pvc-fs").GetEpoch() != v0.GetEpoch()+1 {
		t.Fatalf("same-target retry: %v %s %s", err, e1, e2)
	}
	if _, err := publishWith(c, "pvc-fs", "b", mountCap("")); err != nil || state("pvc-fs").GetTarget() != "b" {
		t.Fatalf("FreshFs placement elsewhere: %v", err)
	}
	if _, err := publishWith(c, "pvc-fs", "a", mountCap("")); err != nil {
		t.Fatal(err)
	}
	// Reserve on a; another target cannot take the reservation, the same one keeps it.
	v := state("pvc-fs")
	_, err = m.ReserveInitialization(ctx, &metav1.InitializationRequest{
		Volume: "pvc-fs", FirstEpoch: first, Operation: "123e4567-e89b-42d3-a456-426614174000", Node: "a",
		ExpectedEpoch: v.GetEpoch(), TargetNonce: bytes.Repeat([]byte{7}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	reserved := state("pvc-fs")
	wantCode(t, "move reserved work", func() error { _, err := publishWith(c, "pvc-fs", "b", mountCap("")); return err }(), codes.FailedPrecondition)
	if _, err := publishWith(c, "pvc-fs", "a", mountCap("")); err != nil || state("pvc-fs").GetEpoch() != reserved.GetEpoch() || state("pvc-fs").GetTarget() != "a" {
		t.Fatalf("same-target retry of reserved work: %v", err)
	}

	// SealedRaw refuses a filesystem; Unknown seals to the first admitted profile.
	wantCode(t, "create raw", createWith(t, c, "pvc-raw", blockCap()), codes.OK)
	wantCode(t, "fs on raw", func() error { _, err := publishWith(c, "pvc-raw", "a", mountCap("")); return err }(), codes.FailedPrecondition)
	if _, err := publishWith(c, "pvc-raw", "a", blockCap()); err != nil {
		t.Fatalf("raw publish: %v", err)
	}
	wantCode(t, "create unknown", createWith(t, &Controller{Meta: m}, "pvc-old", mountCap("")), codes.OK)
	if _, err := publishWith(c, "pvc-old", "a", mountCap("")); err != nil ||
		state("pvc-old").GetInitialization().GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
		t.Fatalf("unknown sealed by fs publish: %v %v", err, state("pvc-old").GetInitialization())
	}
	wantCode(t, "block on sealed fs", func() error { _, err := publishWith(c, "pvc-old", "a", blockCap()); return err }(), codes.FailedPrecondition)

	wantCode(t, "missing volume", func() error { _, err := publishWith(c, "nope", "a", mountCap("")); return err }(), codes.NotFound)
}

// prepareMetaFake serves GetVolume and PrepareVolumeUse from fixed replies, counting calls.
type prepareMetaFake struct {
	metav1.UnimplementedMetadataServiceServer
	volume         *metav1.Volume
	prepared       *metav1.Volume
	unimplemented  bool
	gets, prepares int
	attaches       int
	lastPrepare    *metav1.PrepareVolumeUseRequest
}

func (f *prepareMetaFake) GetVolume(context.Context, *metav1.GetVolumeRequest) (*metav1.GetVolumeResponse, error) {
	f.gets++
	return &metav1.GetVolumeResponse{Volume: f.volume}, nil
}

func (f *prepareMetaFake) PrepareVolumeUse(_ context.Context, r *metav1.PrepareVolumeUseRequest) (*metav1.VolumeResponse, error) {
	f.prepares++
	f.lastPrepare = r
	if f.unimplemented {
		return nil, status.Error(codes.Unimplemented, "old server")
	}
	return &metav1.VolumeResponse{Volume: f.prepared}, nil
}

func (f *prepareMetaFake) Attach(context.Context, *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	f.attaches++
	return &metav1.AttachResponse{Volume: f.volume}, nil
}

func TestControllerPublishPrepareChecks(t *testing.T) {
	good := func() *metav1.Volume {
		return &metav1.Volume{Id: "v", Epoch: 5, Target: "a", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4,
			Initialization: &metav1.InitializationState{FirstEpoch: 4}}
	}
	for _, x := range []struct {
		name     string
		volume   *metav1.Volume
		prepared *metav1.Volume
		unimpl   bool
		vc       *csi.VolumeCapability
		code     codes.Code
		prepares int
	}{
		{"ok", good(), good(), false, mountCap(""), codes.OK, 1},
		{"invalid capability", good(), good(), false, modeCap(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, false), codes.InvalidArgument, 0},
		{"no first epoch", &metav1.Volume{Id: "v", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4}, good(), false, mountCap(""), codes.FailedPrecondition, 0},
		{"contradicts create profile", good(), good(), false, blockCap(), codes.FailedPrecondition, 0},
		{"another volume read", &metav1.Volume{Id: "w", Initialization: &metav1.InitializationState{FirstEpoch: 4}}, good(), false, mountCap(""), codes.Internal, 0},
		{"old server", good(), good(), true, mountCap(""), codes.FailedPrecondition, 1},
		{"reply other target", good(), &metav1.Volume{Id: "v", Target: "b", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, Initialization: &metav1.InitializationState{FirstEpoch: 4}}, false, mountCap(""), codes.Internal, 1},
		{"reply other incarnation", good(), &metav1.Volume{Id: "v", Target: "a", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, Initialization: &metav1.InitializationState{FirstEpoch: 9}}, false, mountCap(""), codes.Internal, 1},
		{"reply other profile", good(), &metav1.Volume{Id: "v", Target: "a", Initialization: &metav1.InitializationState{FirstEpoch: 4}}, false, mountCap(""), codes.Internal, 1},
		{"reply other volume", good(), &metav1.Volume{Id: "w", Target: "a", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, Initialization: &metav1.InitializationState{FirstEpoch: 4}}, false, mountCap(""), codes.Internal, 1},
	} {
		f := &prepareMetaFake{volume: x.volume, prepared: x.prepared, unimplemented: x.unimpl}
		c := &Controller{Meta: serveMeta(t, f), UseAuthority: true}
		epoch, err := publishWith(c, "v", "a", x.vc)
		wantCode(t, x.name, err, x.code)
		if f.prepares != x.prepares || f.attaches != 0 {
			t.Fatalf("%s: %d prepares, %d attaches", x.name, f.prepares, f.attaches)
		}
		if x.code == codes.OK {
			r := f.lastPrepare
			if epoch != "5" || r.GetVolume() != "v" || r.GetNode() != "a" || r.GetFirstEpoch() != 4 || r.GetProfile() != metav1.UseProfile_USE_PROFILE_EXT4 {
				t.Fatalf("%s: epoch %s, request %v", x.name, epoch, r)
			}
		}
	}
	// Off, the ordinary Attach(UnlessTarget) path stays; invalid capabilities make no RPC.
	f := &prepareMetaFake{volume: good()}
	c := &Controller{Meta: serveMeta(t, f)}
	if _, err := publishWith(c, "v", "a", mountCap("")); err != nil || f.attaches != 1 || f.prepares != 0 || f.gets != 0 {
		t.Fatalf("gate off: %v attaches=%d prepares=%d gets=%d", err, f.attaches, f.prepares, f.gets)
	}
	_, err := publishWith(c, "v", "a", modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, false, "ro", "rw"))
	wantCode(t, "gate off, conflicting flags", err, codes.InvalidArgument)
	if f.attaches != 1 {
		t.Fatalf("refused publish attached")
	}
	r, err := c.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: "v", NodeId: "a", Readonly: true, VolumeCapability: modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, false, "rw"),
	})
	wantCode(t, "readonly publish with rw", err, codes.InvalidArgument)
	if r != nil || f.attaches != 1 {
		t.Fatalf("refused readonly publish attached")
	}
}

func TestControllerValidateProfile(t *testing.T) {
	m := metaFixture(t)
	c := &Controller{Meta: m, UseAuthority: true}
	validate := func(c *Controller, volume string, caps ...*csi.VolumeCapability) bool {
		t.Helper()
		r, err := c.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{VolumeId: volume, VolumeCapabilities: caps})
		if err != nil {
			t.Fatal(err)
		}
		if (r.GetConfirmed() == nil) == (r.GetMessage() == "") {
			t.Fatalf("validate %s: confirmed %v, message %q", volume, r.GetConfirmed(), r.GetMessage())
		}
		return r.GetConfirmed() != nil
	}
	wantCode(t, "create fs", createWith(t, c, "pvc-fs", mountCap("")), codes.OK)
	wantCode(t, "create raw", createWith(t, c, "pvc-raw", blockCap()), codes.OK)
	wantCode(t, "create unknown", createWith(t, &Controller{Meta: m}, "pvc-old", mountCap("")), codes.OK)
	for _, x := range []struct {
		c      *Controller
		volume string
		caps   []*csi.VolumeCapability
		want   bool
	}{
		{c, "pvc-fs", []*csi.VolumeCapability{mountCap(""), mountCap("ext4")}, true},
		{c, "pvc-fs", []*csi.VolumeCapability{blockCap()}, false},
		{c, "pvc-raw", []*csi.VolumeCapability{blockCap()}, true},
		{c, "pvc-raw", []*csi.VolumeCapability{mountCap("")}, false},
		{c, "pvc-old", []*csi.VolumeCapability{blockCap()}, true},
		{c, "pvc-old", []*csi.VolumeCapability{mountCap("")}, true},
		{c, "pvc-fs", []*csi.VolumeCapability{mountCap(""), blockCap()}, false},
		{c, "pvc-fs", []*csi.VolumeCapability{mountCap("xfs")}, false},
		{c, "pvc-fs", nil, false},
		// Off, profiles are not compared; capabilities are still normalized.
		{&Controller{Meta: m}, "pvc-fs", []*csi.VolumeCapability{blockCap()}, true},
		{&Controller{Meta: m}, "pvc-fs", []*csi.VolumeCapability{mountCap(""), blockCap()}, false},
	} {
		if got := validate(x.c, x.volume, x.caps...); got != x.want {
			t.Fatalf("validate %s %v (gate %v): %v, want %v", x.volume, x.caps, x.c.UseAuthority, got, x.want)
		}
	}
	// A sealed effective profile decides for an Unknown create profile.
	if _, err := publishWith(c, "pvc-old", "a", blockCap()); err != nil {
		t.Fatal(err)
	}
	if validate(c, "pvc-old", mountCap("")) || !validate(c, "pvc-old", blockCap()) {
		t.Fatal("sealed raw unknown-created volume")
	}
}

// wireLog records every metadata RPC that reaches the server, whatever its method, so a
// test can require zero calls or an exact sequence of requests.
type wireLog struct {
	mu    sync.Mutex
	calls []wireCall
}

type wireCall struct {
	method string
	req    proto.Message
}

func (l *wireLog) take() []wireCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.calls
	l.calls = nil
	return c
}

func methodsOf(calls []wireCall) []string {
	var out []string
	for _, c := range calls {
		out = append(out, path.Base(c.method))
	}
	return out
}

// serveRecorded serves svc behind an interceptor that records each call before dispatch.
func serveRecorded(t *testing.T, svc metav1.MetadataServiceServer) (*Meta, *wireLog) {
	t.Helper()
	log := &wireLog{}
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		log.mu.Lock()
		log.calls = append(log.calls, wireCall{info.FullMethod, proto.Clone(req.(proto.Message))})
		log.mu.Unlock()
		return h(ctx, req)
	}))
	metav1.RegisterMetadataServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	m, err := dialMeta([]string{lis.Addr().String()}, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, log
}

// recordedFixture is metaFixture's in-memory service behind the recorder: a refusal that
// slipped through would really create or move a volume.
func recordedFixture(t *testing.T) (*Meta, *wireLog) {
	t.Helper()
	svc := service.New(kv.NewMem(nil), service.Options{TokenKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))})
	ctx := context.Background()
	for _, n := range []string{"a", "b"} {
		if _, err := svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: n, Address: n + ":7411"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: n}); err != nil {
			t.Fatal(err)
		}
	}
	return serveRecorded(t, svc)
}

// refusedCapabilities are capabilities every controller RPC refuses before any metadata
// call. Each secret must stay out of the error.
func refusedCapabilities() []struct {
	name     string
	vc       *csi.VolumeCapability
	readonly bool
} {
	w, r := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	return []struct {
		name     string
		vc       *csi.VolumeCapability
		readonly bool
	}{
		{"nil", nil, false},
		{"no access type", &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: w}}, false},
		{"multi-node reader", modeCap(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY, false), false},
		{"multi-node single writer", modeCap(csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER, true), false},
		{"multi-node multi writer", modeCap(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, true), false},
		{"unknown mode", modeCap(0, true), false},
		{"mode 99", modeCap(99, false), false},
		{"xfs", mountCap("xfs"), false},
		{"mount group", &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: w},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{VolumeMountGroup: "SECRETgid"}}}, false},
		{"unlisted flag", modeCap(w, false, "password=SECRETpw"), false},
		{"comma flag", modeCap(w, false, "noexec,SECRETcomma"), false},
		{"control flag", modeCap(w, false, "noexec\nSECRETline"), false},
		{"ro and rw", modeCap(w, false, "ro", "rw"), false},
		{"two atime modes", modeCap(w, false, "noatime", "strictatime"), false},
		{"rw on reader-only", modeCap(r, false, "rw"), false},
		{"rw with readonly request", modeCap(w, false, "rw"), true},
	}
}

func noSecret(t *testing.T, what string, msg string) {
	t.Helper()
	if strings.Contains(msg, "SECRET") || strings.ContainsFunc(msg, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		t.Fatalf("%s: refusal echoes input: %q", what, msg)
	}
}

// S1: every refusal of CreateVolume and ControllerPublishVolume, gate on or off, is
// InvalidArgument with zero metadata RPCs; ValidateVolumeCapabilities only reads.
func TestControllerRefusalsMakeNoMetadataRPC(t *testing.T) {
	m, log := recordedFixture(t)
	ctx := context.Background()
	for _, gate := range []bool{false, true} {
		c := &Controller{Meta: m, UseAuthority: gate}
		create := func(caps ...*csi.VolumeCapability) error {
			_, err := c.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-r", CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 20},
				Parameters: map[string]string{"replicas": "1"}, VolumeCapabilities: caps})
			return err
		}
		check := func(what string, err error) {
			t.Helper()
			what = fmt.Sprintf("gate %v, %s", gate, what)
			wantCode(t, what, err, codes.InvalidArgument)
			noSecret(t, what, status.Convert(err).Message())
			if calls := log.take(); len(calls) != 0 {
				t.Fatalf("%s: metadata RPCs %v", what, methodsOf(calls))
			}
		}
		check("create without capabilities", create())
		check("create with a nil capability", create(mountCap(""), nil))
		check("create mixed fs then block", create(mountCap(""), blockCap()))
		check("create mixed block then fs", create(blockCap(), modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER, false)))
		for _, x := range refusedCapabilities() {
			if !x.readonly {
				check("create "+x.name, create(x.vc))
				check("create valid then "+x.name, create(mountCap(""), x.vc))
			}
			_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "pvc-r", NodeId: "a", VolumeCapability: x.vc, Readonly: x.readonly})
			check("publish "+x.name, err)
		}
		_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{NodeId: "a", VolumeCapability: mountCap("")})
		check("publish without volume", err)
		_, err = c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "pvc-r", VolumeCapability: mountCap("")})
		check("publish without node", err)
	}
	if _, err := m.GetVolume(ctx, "pvc-r"); status.Code(err) != codes.NotFound {
		t.Fatalf("a refused create left a volume: %v", err)
	}
	log.take()

	// Validate reads the volume (NotFound first), then reports refusals unconfirmed.
	wantCode(t, "create", createWith(t, &Controller{Meta: m}, "pvc-v", mountCap("")), codes.OK)
	log.take()
	for _, gate := range []bool{false, true} {
		c := &Controller{Meta: m, UseAuthority: gate}
		for _, x := range refusedCapabilities() {
			if x.readonly {
				continue
			}
			r, err := c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{VolumeId: "pvc-v", VolumeCapabilities: []*csi.VolumeCapability{x.vc}})
			if err != nil || r.GetConfirmed() != nil || r.GetMessage() == "" {
				t.Fatalf("validate %s: %v %v", x.name, r, err)
			}
			noSecret(t, "validate "+x.name, r.GetMessage())
			if got := methodsOf(log.take()); !slices.Equal(got, []string{"GetVolume"}) {
				t.Fatalf("validate %s: RPCs %v", x.name, got)
			}
		}
	}
}

// legacyWireFake answers like an old metadata service: no profiles anywhere.
type legacyWireFake struct {
	metav1.UnimplementedMetadataServiceServer
}

func (legacyWireFake) CreateVolume(_ context.Context, r *metav1.CreateVolumeRequest) (*metav1.CreateVolumeResponse, error) {
	return &metav1.CreateVolumeResponse{Volume: &metav1.Volume{Id: r.Id, SizeBytes: r.SizeBytes, ChunkBytes: r.ChunkBytes, Replicas: r.Replicas, MinIsr: r.MinIsr}}, nil
}

func (legacyWireFake) GetVolume(_ context.Context, r *metav1.GetVolumeRequest) (*metav1.GetVolumeResponse, error) {
	return &metav1.GetVolumeResponse{Volume: &metav1.Volume{Id: r.Id, Epoch: 41, Target: "x"}}, nil
}

func (legacyWireFake) Attach(_ context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	return &metav1.AttachResponse{Volume: &metav1.Volume{Id: r.Volume, Epoch: 42, Target: r.Node}, Token: []byte("token")}, nil
}

// 79-U6a-1: with the gate off, previously valid requests put exactly the pre-U6a requests
// on the wire and return the same replies: CreateVolume without a profile,
// ControllerPublish as one Attach(UnlessTarget) with only the epoch in its context, and
// ValidateVolumeCapabilities as one GetVolume echoing the request's capabilities.
// This test uses only pre-U6a API, so it also runs unchanged against c44c0a6.
func TestControllerGateOffWireUnchanged(t *testing.T) {
	m, log := serveRecorded(t, legacyWireFake{})
	c := &Controller{Meta: m}
	ctx := context.Background()
	var caps []*csi.VolumeCapability
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{1, 2, 6, 7} {
		access := &csi.VolumeCapability_AccessMode{Mode: mode}
		caps = append(caps,
			&csi.VolumeCapability{AccessMode: access, AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}},
			&csi.VolumeCapability{AccessMode: access, AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
			&csi.VolumeCapability{AccessMode: access, AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4", MountFlags: []string{"noatime", "noexec", "nosuid"}}}},
			&csi.VolumeCapability{AccessMode: access, AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"ro"}}}},
		)
	}
	for i, vc := range caps {
		for _, readonly := range []bool{false, true} {
			r, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "pvc-w", NodeId: "a", VolumeCapability: vc, Readonly: readonly})
			calls := log.take()
			if err != nil || len(calls) != 1 || path.Base(calls[0].method) != "Attach" ||
				!proto.Equal(calls[0].req, &metav1.AttachRequest{Volume: "pvc-w", Node: "a", UnlessTarget: true}) ||
				!maps.Equal(r.GetPublishContext(), map[string]string{"epoch": "42"}) {
				t.Fatalf("publish %d readonly=%v: %v %v %v", i, readonly, r, err, calls)
			}
		}
		r, err := c.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-w", CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 20},
			Parameters: map[string]string{"replicas": "1"}, VolumeCapabilities: []*csi.VolumeCapability{vc, vc}})
		calls := log.take()
		want := &metav1.CreateVolumeRequest{Id: "pvc-w", SizeBytes: 256 << 20, ChunkBytes: 256 << 20, Replicas: 1, MinIsr: 1}
		if err != nil || len(calls) != 1 || path.Base(calls[0].method) != "CreateVolume" || !proto.Equal(calls[0].req, want) ||
			!proto.Equal(r, &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: "pvc-w", CapacityBytes: 256 << 20}}) {
			t.Fatalf("create %d: %v %v %v", i, r, err, calls)
		}
		params := map[string]string{"k": "v"}
		vr, err := c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{VolumeId: "pvc-w", VolumeCapabilities: []*csi.VolumeCapability{vc}, Parameters: params})
		calls = log.take()
		if err != nil || len(calls) != 1 || path.Base(calls[0].method) != "GetVolume" ||
			!proto.Equal(vr, &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
				VolumeCapabilities: []*csi.VolumeCapability{vc}, Parameters: params}}) {
			t.Fatalf("validate %d: %v %v %v", i, vr, err, calls)
		}
	}
}

// prepareWireFake serves GetVolume and PrepareVolumeUse from fixed replies or errors.
type prepareWireFake struct {
	metav1.UnimplementedMetadataServiceServer
	volume, prepared   *metav1.Volume
	getErr, prepareErr error
}

func (f *prepareWireFake) GetVolume(context.Context, *metav1.GetVolumeRequest) (*metav1.GetVolumeResponse, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &metav1.GetVolumeResponse{Volume: f.volume}, nil
}

func (f *prepareWireFake) PrepareVolumeUse(context.Context, *metav1.PrepareVolumeUseRequest) (*metav1.VolumeResponse, error) {
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	return &metav1.VolumeResponse{Volume: f.prepared}, nil
}

// 79-U6a-4/5, on the wire: exactly GetVolume then PrepareVolumeUse with the read FirstEpoch
// and the requested (not the stored) profile; the epoch comes from Prepare's reply; the
// context holds nothing else; no Attach and no credential-issuing call.
func TestControllerPublishPrepareWire(t *testing.T) {
	ctx := context.Background()
	profiles := []metav1.UseProfile{metav1.UseProfile_USE_PROFILE_UNKNOWN, metav1.UseProfile_USE_PROFILE_RAW, metav1.UseProfile_USE_PROFILE_EXT4}
	for _, created := range profiles {
		for _, block := range []bool{false, true} {
			requested, vc := metav1.UseProfile_USE_PROFILE_EXT4, mountCap("")
			if block {
				requested, vc = metav1.UseProfile_USE_PROFILE_RAW, blockCap()
			}
			name := fmt.Sprintf("created %v, block=%v", created, block)
			read := &metav1.Volume{Id: "v", Epoch: 3, Target: "old", UseProfile: created, Initialization: &metav1.InitializationState{FirstEpoch: 2}}
			placed := &metav1.Volume{Id: "v", Epoch: 9, Target: "n", UseProfile: created, Initialization: &metav1.InitializationState{FirstEpoch: 2}}
			m, log := serveRecorded(t, &prepareWireFake{volume: read, prepared: placed})
			c := &Controller{Meta: m, UseAuthority: true}
			r, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "n", VolumeCapability: vc})
			calls := log.take()
			if created != metav1.UseProfile_USE_PROFILE_UNKNOWN && created != requested {
				wantCode(t, name, err, codes.FailedPrecondition)
				if !slices.Equal(methodsOf(calls), []string{"GetVolume"}) {
					t.Fatalf("%s: contradiction reached %v", name, methodsOf(calls))
				}
				continue
			}
			if err != nil || !slices.Equal(methodsOf(calls), []string{"GetVolume", "PrepareVolumeUse"}) ||
				!proto.Equal(calls[0].req, &metav1.GetVolumeRequest{Id: "v"}) ||
				!proto.Equal(calls[1].req, &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "n", FirstEpoch: 2, Profile: requested}) ||
				!maps.Equal(r.GetPublishContext(), map[string]string{"epoch": "9"}) {
				t.Fatalf("%s: %v %v %v", name, r, err, calls)
			}
		}
	}

	// Volume.use_profile is create identity: a Prepare reply that reports the requested
	// profile for an Unknown-created volume is not that volume.
	read := &metav1.Volume{Id: "v", Epoch: 3, Initialization: &metav1.InitializationState{FirstEpoch: 2}}
	sealed := &metav1.Volume{Id: "v", Epoch: 4, Target: "n", UseProfile: metav1.UseProfile_USE_PROFILE_RAW, Initialization: &metav1.InitializationState{FirstEpoch: 2}}
	m, _ := serveRecorded(t, &prepareWireFake{volume: read, prepared: sealed})
	_, err := (&Controller{Meta: m, UseAuthority: true}).ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "n", VolumeCapability: blockCap()})
	wantCode(t, "reply rewrites an unknown create profile", err, codes.Internal)
	// An empty reply is not a placement.
	m, _ = serveRecorded(t, &prepareWireFake{volume: read})
	_, err = (&Controller{Meta: m, UseAuthority: true}).ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "n", VolumeCapability: blockCap()})
	wantCode(t, "empty prepare reply", err, codes.Internal)
}

// 79-U6a-5: GetVolume and Prepare errors pass through unchanged (Unimplemented Prepare
// excepted); a failed read sends no Prepare; nothing falls back to Attach.
func TestControllerPublishPrepareErrors(t *testing.T) {
	ctx := context.Background()
	read := &metav1.Volume{Id: "v", Epoch: 3, UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, Initialization: &metav1.InitializationState{FirstEpoch: 2}}
	for _, code := range []codes.Code{codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition, codes.Aborted, codes.Internal, codes.Unavailable} {
		m, log := serveRecorded(t, &prepareWireFake{volume: read, getErr: status.Error(code, "read")})
		c := &Controller{Meta: m, UseAuthority: true}
		_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "n", VolumeCapability: mountCap("")})
		wantCode(t, "get "+code.String(), err, code)
		if got := methodsOf(log.take()); !slices.Equal(got, []string{"GetVolume"}) {
			t.Fatalf("get %v: RPCs %v", code, got)
		}
	}
	for _, x := range []struct{ code, want codes.Code }{
		{codes.FailedPrecondition, codes.FailedPrecondition}, {codes.Aborted, codes.Aborted}, {codes.NotFound, codes.NotFound},
		{codes.PermissionDenied, codes.PermissionDenied}, {codes.InvalidArgument, codes.InvalidArgument},
		{codes.Unavailable, codes.Unavailable}, {codes.Unimplemented, codes.FailedPrecondition},
	} {
		m, log := serveRecorded(t, &prepareWireFake{volume: read, prepareErr: status.Error(x.code, "prepare")})
		c := &Controller{Meta: m, UseAuthority: true}
		r, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "n", VolumeCapability: mountCap("")})
		wantCode(t, "prepare "+x.code.String(), err, x.want)
		if r != nil || !slices.Equal(methodsOf(log.take()), []string{"GetVolume", "PrepareVolumeUse"}) {
			t.Fatalf("prepare %v: reply %v or extra RPCs", x.code, r)
		}
	}
}

// profileWireFake replies to Create and CheckCreate with a chosen create profile.
type profileWireFake struct {
	metav1.UnimplementedMetadataServiceServer
	exists bool
	reply  metav1.UseProfile
}

func (f *profileWireFake) CreateVolume(_ context.Context, r *metav1.CreateVolumeRequest) (*metav1.CreateVolumeResponse, error) {
	if f.exists {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	return &metav1.CreateVolumeResponse{Volume: &metav1.Volume{Id: r.Id, SizeBytes: r.SizeBytes, ChunkBytes: r.ChunkBytes, Replicas: r.Replicas, MinIsr: r.MinIsr, UseProfile: f.reply}}, nil
}

func (f *profileWireFake) CheckCreateVolume(_ context.Context, r *metav1.CheckCreateVolumeRequest) (*metav1.CheckCreateVolumeResponse, error) {
	d := r.Desired
	return &metav1.CheckCreateVolumeResponse{Volume: &metav1.Volume{Id: d.Id, SizeBytes: d.SizeBytes, ChunkBytes: d.ChunkBytes, Replicas: d.Replicas, MinIsr: d.MinIsr, UseProfile: f.reply}}, nil
}

// 79-U6a-4: the profile sent is Raw for every block mode and Ext4 for every filesystem
// mode (gate on), Unknown with the gate off; a reply (Create or CheckCreate) with any other
// create profile is Internal, gate on or off.
func TestControllerCreateProfileWire(t *testing.T) {
	profiles := []metav1.UseProfile{metav1.UseProfile_USE_PROFILE_UNKNOWN, metav1.UseProfile_USE_PROFILE_RAW, metav1.UseProfile_USE_PROFILE_EXT4}
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{1, 2, 6, 7} {
		for _, block := range []bool{false, true} {
			for _, gate := range []bool{false, true} {
				want := metav1.UseProfile_USE_PROFILE_UNKNOWN
				if gate && block {
					want = metav1.UseProfile_USE_PROFILE_RAW
				} else if gate {
					want = metav1.UseProfile_USE_PROFILE_EXT4
				}
				for _, exists := range []bool{false, true} {
					for _, reply := range profiles {
						f := &profileWireFake{exists: exists, reply: reply}
						m, log := serveRecorded(t, f)
						c := &Controller{Meta: m, UseAuthority: gate}
						err := createWith(t, c, "pvc", modeCap(mode, block))
						name := fmt.Sprintf("mode %v block=%v gate=%v exists=%v reply %v", mode, block, gate, exists, reply)
						if reply == want {
							wantCode(t, name, err, codes.OK)
						} else {
							wantCode(t, name, err, codes.Internal)
						}
						calls := log.take()
						sent := calls[0].req.(*metav1.CreateVolumeRequest).GetUseProfile()
						if exists {
							if len(calls) != 2 || calls[1].req.(*metav1.CheckCreateVolumeRequest).GetDesired().GetUseProfile() != want {
								t.Fatalf("%s: check request %v", name, calls)
							}
						} else if len(calls) != 1 {
							t.Fatalf("%s: RPCs %v", name, methodsOf(calls))
						}
						if sent != want {
							t.Fatalf("%s: sent %v, want %v", name, sent, want)
						}
					}
				}
			}
		}
	}
}

// Profile identity across retries against the in-memory service: equal normalized
// profiles in other modes or spellings match; any change of profile, including Unknown
// to explicit and back, is AlreadyExists and leaves the volume as it was.
func TestControllerCreateProfileRetryMatrix(t *testing.T) {
	m := metaFixture(t)
	ctx := context.Background()
	on, off := &Controller{Meta: m, UseAuthority: true}, &Controller{Meta: m}
	multi, reader := csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	wantCode(t, "fs", createWith(t, on, "pvc-fs", mountCap("")), codes.OK)
	wantCode(t, "raw", createWith(t, on, "pvc-raw", blockCap()), codes.OK)
	wantCode(t, "unknown", createWith(t, off, "pvc-old", blockCap()), codes.OK)
	before := map[string]*metav1.Volume{}
	for _, n := range []string{"pvc-fs", "pvc-raw", "pvc-old"} {
		before[n], _ = m.GetVolume(ctx, n)
	}
	for _, x := range []struct {
		c    *Controller
		name string
		caps []*csi.VolumeCapability
		want codes.Code
	}{
		{on, "pvc-fs", []*csi.VolumeCapability{modeCap(reader, false, "ro"), modeCap(multi, false)}, codes.OK},
		{on, "pvc-raw", []*csi.VolumeCapability{modeCap(multi, true), modeCap(reader, true)}, codes.OK},
		{off, "pvc-old", []*csi.VolumeCapability{mountCap("")}, codes.OK}, // Unknown is not compared to the capability
		{off, "pvc-raw", []*csi.VolumeCapability{blockCap()}, codes.AlreadyExists},
		{off, "pvc-fs", []*csi.VolumeCapability{mountCap("ext4")}, codes.AlreadyExists},
		{on, "pvc-old", []*csi.VolumeCapability{blockCap()}, codes.AlreadyExists},
		{on, "pvc-old", []*csi.VolumeCapability{mountCap("")}, codes.AlreadyExists},
		{on, "pvc-raw", []*csi.VolumeCapability{mountCap("")}, codes.AlreadyExists},
		{on, "pvc-fs", []*csi.VolumeCapability{blockCap()}, codes.AlreadyExists},
		{on, "pvc-fs", []*csi.VolumeCapability{mountCap(""), blockCap()}, codes.InvalidArgument},
	} {
		wantCode(t, fmt.Sprintf("%s gate %v %v", x.name, x.c.UseAuthority, x.caps), createWith(t, x.c, x.name, x.caps...), x.want)
	}
	for n, v := range before {
		if after, err := m.GetVolume(ctx, n); err != nil || !proto.Equal(after, v) {
			t.Fatalf("%s changed by retries: %v -> %v %v", n, v, after, err)
		}
	}
}
