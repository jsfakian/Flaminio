package csi

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
)

func TestFE0StageRefusesFreshFilesystemInitialization(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-fe0", false, "pod-1")
	lid := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x4a, 0xbb, 0x8c, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22, 0x33}
	h.node.lifecycle.meta = fe0Override{lifecycleMeta: h.meta, volume: &metav1.Volume{
		Id: v.id, Target: "a", IdentitySchema: 2, FirstEpoch: 0, LegacyIncarnation: lid,
		Initialization: &metav1.InitializationState{FirstEpoch: 0, State: metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS},
		UseProfile:     metav1.UseProfile_USE_PROFILE_EXT4,
	}}
	wantCode(t, "FE0 fresh filesystem", h.stage(v), codes.FailedPrecondition)
	if h.kernel.formats != 0 || h.meta.starts != 0 {
		t.Fatalf("FE0 initialization ran: formats %d starts %d", h.kernel.formats, h.meta.starts)
	}
}

func TestPagedAttachRetriesAfterPageConflict(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-page", true, "pod-1")
	meta := &pageConflictMeta{lifecycleMeta: h.meta, volume: v.id}
	h.node.lifecycle.meta = meta
	_, _, _, err := h.node.lifecycle.attachNormal(h.ctx, ownerRecord{Volume: v.id, FirstEpoch: 1, Capability: ownerCapability{AccessType: "block", AccessMode: 1}})
	if status.Code(err) != codes.Aborted {
		t.Fatalf("page conflict: %v", err)
	}
	if meta.attaches != 1 {
		t.Fatalf("attach epochs %d, want 1 discarded candidate", meta.attaches)
	}
}

type fe0Override struct {
	lifecycleMeta
	volume *metav1.Volume
}

func (m fe0Override) GetVolume(ctx context.Context, id string) (*metav1.Volume, error) {
	if id == m.volume.GetId() {
		return m.volume, nil
	}
	return m.lifecycleMeta.GetVolume(ctx, id)
}

type pageConflictMeta struct {
	lifecycleMeta
	volume   string
	attaches int
}

func (m *pageConflictMeta) GetVolume(ctx context.Context, id string) (*metav1.Volume, error) {
	v, err := m.lifecycleMeta.GetVolume(ctx, id)
	if err != nil {
		return nil, err
	}
	if id == m.volume {
		v.PagedLegacy = true
	}
	return v, nil
}

func (m *pageConflictMeta) AttachIdentityVolume(ctx context.Context, r *metav1.AttachIdentityVolumeRequest) (*metav1.AttachIdentityVolumeResponse, error) {
	m.attaches++
	return &metav1.AttachIdentityVolumeResponse{
		Header: &metav1.Volume{Id: r.GetVolume(), Target: r.GetNode(), FirstEpoch: r.GetExpectedFirstEpoch(), Epoch: 9, PagedLegacy: true,
			Initialization: &metav1.InitializationState{FirstEpoch: r.GetExpectedFirstEpoch()}},
		HeaderRevision: 4, ReplicaGateRevision: 2, Token: []byte("token"), TargetHandoff: make([]byte, 134),
	}, nil
}

func (m *pageConflictMeta) readPagedVolumePinned(context.Context, string, uint64, []byte, int64, int64) (*metav1.Volume, error) {
	return nil, status.Error(codes.Aborted, "paged volume page predicates changed")
}
