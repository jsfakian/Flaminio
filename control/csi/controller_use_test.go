package csi

import (
	"bytes"
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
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
