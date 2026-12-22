package csi

import (
	"bytes"
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

func TestParseDeviceInfoV2NamedFixtures(t *testing.T) {
	lid := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	boot := "01234567-89ab-cdef-0123-456789abcdef"
	ok := []struct {
		answer string
		first  uint64
		lid    string
		state  string
	}{
		{"none", 0, "", ""},
		{"v starting " + boot + " 7 1 0 " + lid, 0, lid, "starting"},
		{"v running " + boot + " 7 1 0 " + lid + " /dev/ublkb1 240:1 11", 0, lid, "running"},
		{"v running " + boot + " 7 1 3 - /dev/ublkb1 240:1 11", 3, "", "running"},
	}
	for _, c := range ok {
		got, err := parseDeviceInfoV2("v", c.answer)
		if err != nil {
			t.Fatalf("%s: %v", c.answer, err)
		}
		if c.answer != "none" && (got.FirstEpoch != c.first || got.LID != c.lid || got.State != c.state) {
			t.Fatalf("%s: %+v", c.answer, got)
		}
	}
	bad := []string{
		"v starting " + boot + " 7 1 0 -",
		"v starting " + boot + " 7 1 0 00000000-0000-0000-0000-000000000000",
		"v running " + boot + " 7 1 3 " + lid + " /dev/ublkb1 240:1 11",
		"v running " + boot + " 7 1 0 " + lid + " /dev/ublkb1 240:1 11 extra",
		"v starting " + boot + " 7 1 00 " + lid,
	}
	for _, answer := range bad {
		if _, err := parseDeviceInfoV2("v", answer); err == nil {
			t.Errorf("accepted %q", answer)
		}
	}
}

func TestFE0ProfileCacheAndInitRefusal(t *testing.T) {
	lid := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if profileKey("vol-1", 0, lid) == profileKey("vol-1", 0, "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
		t.Fatal("FE0 profile key ignored LID")
	}
	p := incarnationProfile{Schema: stateSchema, Volume: "vol-1", FirstEpoch: 0, Profile: domain.UseProfileRaw, InitializationProgress: progressNone, LegacyIncarnation: lid}
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	p.InitializationProgress = progressStarted
	p.Operation, p.AuthorityEpoch, p.TargetNonce, p.Purpose = testOperation, 8, testNonce(0x53), purposeInitialization
	p.Profile = domain.UseProfileExt4
	if err := p.validate(); err == nil {
		t.Fatal("FE0 initialization progress accepted")
	}
}

func TestPagedVolumeAssemblyBoundsAndLID(t *testing.T) {
	lid := bytes.Repeat([]byte{0xaa}, 16)
	lid[6] = 0x4a
	lid[8] = 0x8a
	header := &metav1.Volume{Id: "pv", FirstEpoch: 0, Epoch: 4, LegacyIncarnation: lid, IdentitySchema: 2, PagedLegacy: true}
	client := &pagedFake{header: header, headerRev: 9, gateRev: 3, chunks: 2}
	m := &Meta{clients: []metav1.MetadataServiceClient{client}}
	got, err := m.readPagedVolumePinned(context.Background(), "pv", 0, lid, 9, 3)
	if err != nil || len(got.GetChunks()) != 2 {
		t.Fatalf("pinned assemble: %v %+v", err, got)
	}
	client.conflict = true
	if _, err := m.readPagedVolumePinned(context.Background(), "pv", 0, lid, 9, 3); status.Code(err) != codes.Aborted {
		t.Fatalf("page conflict: %v", err)
	}
	client.conflict, client.stall = false, true
	if _, err := m.readPagedVolume(context.Background(), "pv", 0, lid); err == nil {
		t.Fatal("stalled NextChunk accepted")
	}
	if _, err := m.readPagedVolume(context.Background(), "pv", 0, make([]byte, 16)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("zero LID: %v", err)
	}
}

type pagedFake struct {
	metav1.MetadataServiceClient
	header             *metav1.Volume
	headerRev, gateRev int64
	chunks             int
	conflict, stall    bool
	calls              int
}

func (f *pagedFake) ReadIdentityVolumePage(_ context.Context, r *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	return f.page(r)
}

func (f *pagedFake) page(r *metav1.ReadIdentityVolumePageRequest) (*metav1.ReadIdentityVolumePageResponse, error) {
	f.calls++
	rev := f.headerRev
	if f.conflict && f.calls > 1 {
		rev++
	}
	out := &metav1.ReadIdentityVolumePageResponse{Header: f.header, HeaderRevision: rev, ReplicaGateRevision: f.gateRev}
	if f.stall {
		out.NextChunk = r.GetNextChunk()
		return out, nil
	}
	start := int(r.GetNextChunk())
	if start < f.chunks {
		out.Chunks = []*metav1.IndexedChunk{{Index: uint32(start), Chunk: &metav1.ChunkMeta{IsrVer: 1}}}
	}
	out.NextChunk = uint32(start + len(out.Chunks))
	out.Complete = int(out.NextChunk) == f.chunks
	return out, nil
}
