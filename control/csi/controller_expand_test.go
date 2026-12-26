package csi

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/pkg/geometry"
)

// The controller's expansion (docs/issues/70, S1, S4, S8, S9).

// expandMeta holds one volume and grows it as the contract of ExpandVolume says. Every other
// call but GetVolume is Unimplemented, so an expansion that attaches, places or unholds fails.
type expandMeta struct {
	metav1.UnimplementedMetadataServiceServer
	volume *metav1.Volume
	asked  []uint64 // the sizes ExpandVolume was called with
	// expand answers in place of the growth, when set.
	expand func(v *metav1.Volume, size uint64) error
}

func (f *expandMeta) GetVolume(_ context.Context, r *metav1.GetVolumeRequest) (*metav1.GetVolumeResponse, error) {
	if r.GetId() != f.volume.GetId() {
		return nil, status.Error(codes.NotFound, "no such volume")
	}
	return &metav1.GetVolumeResponse{Volume: f.volume}, nil
}

func (f *expandMeta) ExpandVolume(_ context.Context, r *metav1.ExpandVolumeRequest) (*metav1.ExpandVolumeResponse, error) {
	f.asked = append(f.asked, r.GetSizeBytes())
	if f.expand != nil {
		if err := f.expand(f.volume, r.GetSizeBytes()); err != nil {
			return nil, err
		}
	} else {
		f.volume.SizeBytes = max(f.volume.SizeBytes, r.GetSizeBytes())
	}
	return &metav1.ExpandVolumeResponse{Volume: f.volume}, nil
}

const mib = 1 << 20

// expandFixture is a volume of 4 chunks of 1 MiB with 2 replicas, held on node a.
func expandFixture(t *testing.T) (*expandMeta, *Controller) {
	t.Helper()
	f := &expandMeta{volume: &metav1.Volume{Id: "v", SizeBytes: 4 * mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1, Epoch: 7, Target: "a", Held: true}}
	return f, &Controller{Meta: serveMeta(t, f)}
}

func expandWith(c *Controller, id string, required, limit int64, vc *csi.VolumeCapability) (*csi.ControllerExpandVolumeResponse, error) {
	return c.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
		VolumeId: id, CapacityRange: &csi.CapacityRange{RequiredBytes: required, LimitBytes: limit}, VolumeCapability: vc,
	})
}

func TestControllerExpandSizes(t *testing.T) {
	// The bounds of docs/issues/90 and docs/issues/80, in chunks at 2 replicas.
	const identityMax, geometryMax = 2364, 3880
	if _, err := domain.AdmitIdentity((identityMax+1)*mib, mib, 2, 1); err == nil {
		t.Fatal("identityMax is not the bound of AdmitIdentity")
	}
	if _, err := geometry.Admit(geometryMax*mib, mib, 2, 1); err != nil {
		t.Fatalf("no size between the two bounds: %v", err)
	}
	for _, x := range []struct {
		name            string
		required, limit int64
		asked           uint64 // 0: no ExpandVolume
		want            int64
		code            codes.Code
	}{
		{"aligned", 6 * mib, 0, 6 * mib, 6 * mib, codes.OK},
		{"rounded up", 5*mib + 1, 0, 6 * mib, 6 * mib, codes.OK},
		{"rounded up to the limit", 5*mib + 1, 6 * mib, 6 * mib, 6 * mib, codes.OK},
		{"rounded past the limit", 5*mib + 1, 6*mib - 1, 0, 0, codes.OutOfRange},
		{"same size", 4 * mib, 0, 0, 4 * mib, codes.OK},
		{"smaller", 1, 4 * mib, 0, 4 * mib, codes.OK},
		{"limit alone", 0, 9 * mib, 0, 4 * mib, codes.OK},
		{"above the limit", mib, 4*mib - 1, 0, 0, codes.OutOfRange},
		{"negative required", -1, 0, 0, 0, codes.InvalidArgument},
		{"negative limit", 6 * mib, -1, 0, 0, codes.InvalidArgument},
		{"contradictory", 7 * mib, 6 * mib, 0, 0, codes.InvalidArgument},
		{"largest", identityMax * mib, 0, identityMax * mib, identityMax * mib, codes.OK},
		{"between the two bounds", identityMax*mib + 1, 0, 0, 0, codes.OutOfRange},
		{"past both bounds", (geometryMax + 1) * mib, 0, 0, 0, codes.OutOfRange},
		{"rounding overflows", math.MaxInt64, 0, 0, 0, codes.OutOfRange},
	} {
		t.Run(x.name, func(t *testing.T) {
			f, c := expandFixture(t)
			before := proto.Clone(f.volume).(*metav1.Volume)
			r, err := expandWith(c, "v", x.required, x.limit, nil)
			wantCode(t, x.name, err, x.code)
			var asked []uint64
			if x.asked != 0 {
				asked = []uint64{x.asked}
			}
			if !slices.Equal(f.asked, asked) {
				t.Fatalf("asked for %v, want %v", f.asked, asked)
			}
			if err == nil && (r.GetCapacityBytes() != x.want || !r.GetNodeExpansionRequired()) {
				t.Fatalf("answer %v, want %d and a node expansion", r, x.want)
			}
			// The attachment stays as it was.
			before.SizeBytes = f.volume.SizeBytes
			if !proto.Equal(f.volume, before) {
				t.Fatalf("volume %v, was %v", f.volume, before)
			}
		})
	}
}

func TestControllerExpandRequests(t *testing.T) {
	readOnly := blockCap()
	readOnly.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	multi := blockCap()
	multi.AccessMode.Mode = csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	for _, x := range []struct {
		name, id string
		vc       *csi.VolumeCapability
		code     codes.Code
	}{
		{"block", "v", blockCap(), codes.OK},
		{"ext4", "v", mountCap("ext4"), codes.OK},
		{"default filesystem", "v", mountCap(""), codes.OK},
		{"read-only", "v", readOnly, codes.OK},
		{"xfs", "v", mountCap("xfs"), codes.InvalidArgument},
		{"multi-node", "v", multi, codes.InvalidArgument},
		{"no id", "", nil, codes.InvalidArgument},
		{"missing", "gone", nil, codes.NotFound},
	} {
		t.Run(x.name, func(t *testing.T) {
			f, c := expandFixture(t)
			r, err := expandWith(c, x.id, 6*mib, 0, x.vc)
			wantCode(t, x.name, err, x.code)
			if err == nil && !r.GetNodeExpansionRequired() {
				t.Fatal("no node expansion asked for")
			}
			if (err == nil) != (len(f.asked) == 1) {
				t.Fatalf("asked for %v", f.asked)
			}
		})
	}
	_, c := expandFixture(t)
	_, err := c.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{VolumeId: "v"})
	wantCode(t, "no capacity range", err, codes.InvalidArgument)
}

// Each refusal of the metadata service reaches the resizer with its own code and text.
func TestControllerExpandRefusals(t *testing.T) {
	for code, want := range map[codes.Code]codes.Code{
		codes.FailedPrecondition: codes.FailedPrecondition,
		codes.InvalidArgument:    codes.InvalidArgument,
		codes.NotFound:           codes.NotFound,
		codes.ResourceExhausted:  codes.ResourceExhausted,
		codes.Aborted:            codes.Aborted,
		codes.PermissionDenied:   codes.PermissionDenied,
		codes.Unimplemented:      codes.FailedPrecondition, // an older service
	} {
		t.Run(code.String(), func(t *testing.T) {
			f, c := expandFixture(t)
			f.expand = func(*metav1.Volume, uint64) error { return status.Error(code, "the service's reason") }
			_, err := expandWith(c, "v", 6*mib, 0, nil)
			wantCode(t, "refused", err, want)
			text := "the service's reason"
			if code == codes.Unimplemented {
				text = "the metadata service has no ExpandVolume: upgrade it"
			}
			if !strings.Contains(err.Error(), text) {
				t.Fatalf("got %v, want %q", err, text)
			}
		})
	}
}

// A growth cut after a step goes on when it is repeated, and then changes nothing more.
func TestControllerExpandResumes(t *testing.T) {
	f, c := expandFixture(t)
	f.expand = func(v *metav1.Volume, _ uint64) error {
		v.SizeBytes = 5 * mib
		return status.Error(codes.Aborted, "lost too many races")
	}
	_, err := expandWith(c, "v", 8*mib, 0, nil)
	wantCode(t, "cut", err, codes.Aborted)
	f.expand = nil
	for _, what := range []string{"resumed", "repeated"} {
		r, err := expandWith(c, "v", 8*mib, 0, nil)
		if err != nil || r.GetCapacityBytes() != 8*mib || !r.GetNodeExpansionRequired() {
			t.Fatalf("%s: %v %v", what, r, err)
		}
	}
	if !slices.Equal(f.asked, []uint64{8 * mib, 8 * mib}) {
		t.Fatalf("asked for %v", f.asked)
	}
}

// The answer is checked: the committed size, also where another request grew the volume further.
func TestControllerExpandAnswers(t *testing.T) {
	for _, x := range []struct {
		name  string
		limit int64
		reply func(v *metav1.Volume)
		want  int64
		code  codes.Code
	}{
		{"grown further", 0, func(v *metav1.Volume) { v.SizeBytes = 9 * mib }, 9 * mib, codes.OK},
		{"grown past the limit", 8 * mib, func(v *metav1.Volume) { v.SizeBytes = 9 * mib }, 0, codes.OutOfRange},
		{"not grown", 0, func(*metav1.Volume) {}, 0, codes.Internal},
		{"another volume", 0, func(v *metav1.Volume) { v.Id, v.SizeBytes = "w", 6*mib }, 0, codes.Internal},
		{"above int64", 0, func(v *metav1.Volume) { v.SizeBytes = 1 << 63 }, 0, codes.Internal},
	} {
		t.Run(x.name, func(t *testing.T) {
			f, c := expandFixture(t)
			f.expand = func(v *metav1.Volume, _ uint64) error { x.reply(v); return nil }
			r, err := expandWith(c, "v", 6*mib, x.limit, nil)
			wantCode(t, x.name, err, x.code)
			if r.GetCapacityBytes() != x.want {
				t.Fatalf("answer %v, want %d", r, x.want)
			}
		})
	}
	f, c := expandFixture(t)
	f.volume.ChunkBytes = 0
	_, err := expandWith(c, "v", 6*mib, 0, nil)
	wantCode(t, "a record without a chunk size", err, codes.Internal)
}

// A volume grows offline, so it is mostly unheld: an older instance cannot read its record
// (docs/issues/17, S19), and the next one grows it.
func TestControllerExpandPastOlderInstance(t *testing.T) {
	older := &scriptedMeta{get: func() (*metav1.Volume, error) { return nil, status.Error(codes.DataLoss, "unknown field") }}
	f, c := expandFixture(t)
	f.volume.Held = false
	c.Meta.clients[0] = older
	r, err := expandWith(c, "v", 6*mib, 0, nil)
	if err != nil || r.GetCapacityBytes() != 6*mib || older.gets != 1 {
		t.Fatalf("%v %v, %d reads of the older instance", r, err, older.gets)
	}
}

func TestExpansionCapabilities(t *testing.T) {
	for _, controller := range []bool{false, true} {
		r, err := Identity{Controller: controller}.GetPluginCapabilities(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []csi.PluginCapability_VolumeExpansion_Type
		for _, p := range r.GetCapabilities() {
			if e := p.GetVolumeExpansion(); e != nil {
				got = append(got, e.GetType())
			}
		}
		if !slices.Equal(got, []csi.PluginCapability_VolumeExpansion_Type{csi.PluginCapability_VolumeExpansion_OFFLINE}) {
			t.Fatalf("controller %t: volume expansion %v, want OFFLINE alone", controller, got)
		}
	}
	r, err := (&Controller{}).ControllerGetCapabilities(context.Background(), nil)
	if err != nil || !slices.ContainsFunc(r.GetCapabilities(), func(p *csi.ControllerServiceCapability) bool {
		return p.GetRpc().GetType() == csi.ControllerServiceCapability_RPC_EXPAND_VOLUME
	}) {
		t.Fatalf("no EXPAND_VOLUME: %v %v", r, err)
	}
}
