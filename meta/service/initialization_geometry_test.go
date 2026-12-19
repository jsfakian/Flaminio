package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/testdata/geometry-interop/fixture"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// B90 maxima from docs/issues/90/budgets.md. fixture.Caps are the retired #80 scalar maxima.
var identityCaps = [...]int{2955, 2364, 1970, 1688, 1477}

func TestInitializationMaximumMetadataReplies(t *testing.T) {
	for rf, n := range identityCaps {
		t.Run(fmt.Sprintf("rf%d", rf+1), func(t *testing.T) {
			ctx := context.Background()
			b := kv.NewMem(nil)
			s := newTestService(t, b, Options{TokenKey: initKey})
			v := identityInitializationVolume(rf+1, n)
			writeTestHeader(t, b, v.Header)
			for i, c := range v.Chunks {
				writeTestChunk(t, b, v.ID, uint32(i), c)
			}
			bound, e := domain.IdentityBound(uint64(n), uint32(rf+1))
			if e != nil {
				t.Fatal(e)
			}
			checkSize := func(name string, m proto.Message) {
				t.Helper()
				raw, e := proto.Marshal(m)
				if e != nil || len(raw) != proto.Size(m) || uint64(len(raw)) > bound || len(raw) > 4<<20 {
					t.Fatalf("%s encoded=%d B=%d err%v", name, len(raw), bound, e)
				}
				t.Logf("%s RF%d N%d encoded%d B%d", name, rf+1, n, len(raw), bound)
			}
			assertView := func(p *metav1.Volume) {
				t.Helper()
				if p == nil || len(p.Id) != 128 || len(p.Target) != 128 || len(p.Chunks) != n || p.UseProfile != 2 || p.Initialization == nil || p.Initialization.FirstEpoch != ^uint64(0)-3 || p.Initialization.EffectiveProfile != 2 {
					t.Fatalf("incomplete authority view: %+v", p.GetInitialization())
				}
				for _, c := range p.Chunks {
					if len(c.ReplicaRefs) != rf+2 || len(c.IsrRefs) != rf+2 || c.IsrVer != ^uint64(0) || c.MovingFromRef == nil || c.MovingToRef == nil || len(c.MovingFromRef.Node) != 128 || len(c.MovingToRef.Node) != 128 {
						t.Fatal("incomplete chunk shape")
					}
					for _, ref := range c.ReplicaRefs {
						if len(ref.Node) != 128 || len(ref.DeviceUuid) != 36 {
							t.Fatal("short member")
						}
					}
				}
			}
			request := &metav1.CreateVolumeRequest{Id: v.ID, SizeBytes: v.SizeBytes, ChunkBytes: v.ChunkBytes, Replicas: v.Replicas, MinIsr: v.MinISR, PreferNode: fixture.NodeID(0), FailureDomain: "zone", FailureDomainPolicy: "bestEffort", UseProfile: 2}
			created, e := s.CreateVolume(ctx, request)
			if e != nil {
				t.Fatal(e)
			}
			assertView(created.Volume)
			checkSize("Create", created)
			checked, e := s.CheckCreateVolume(ctx, &metav1.CheckCreateVolumeRequest{Desired: request, RequiredBytes: int64(v.SizeBytes), LimitBytes: int64(v.SizeBytes)})
			if e != nil {
				t.Fatal(e)
			}
			assertView(checked.Volume)
			checkSize("Check", checked)
			prepared, e := s.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: v.ID, Node: v.Target, FirstEpoch: v.FirstEpoch, Profile: 2})
			if e != nil {
				t.Fatal(e)
			}
			checkSize("Prepare", prepared)
			r := &metav1.InitializationRequest{Volume: v.ID, Node: v.Target, FirstEpoch: v.FirstEpoch, ExpectedEpoch: v.Epoch, Operation: fixture.InitializationOperation, TargetNonce: make([]byte, 32)}
			r.TargetNonce[31] = 255
			reserved := reserveInitialization(t, s, r)
			verifyInitCredentials(t, reserved, r)
			assertView(reserved.Volume)
			checkSize("Reserve", reserved)
			if len(reserved.Credentials.ReplicaToken) != 353 || len(reserved.Credentials.InitializerTicket) != 362 || len(reserved.Credentials.TargetHandoff) != 134 {
				t.Fatalf("incomplete actual credentials: %d/%d/%d", len(reserved.Credentials.ReplicaToken), len(reserved.Credentials.InitializerTicket), len(reserved.Credentials.TargetHandoff))
			}
			if reserved.Epoch != ^uint64(0)-1 || reserved.Volume.Initialization.Epoch != reserved.Epoch || len(reserved.Volume.Initialization.Operation) != 36 || len(reserved.Volume.Initialization.Node) != 128 {
				t.Fatal("short history")
			}
			get, e := s.GetInitialization(ctx, r)
			if e != nil || get.Credentials != nil {
				t.Fatalf("Get: %+v %v", get, e)
			}
			checkSize("GetInitialization", get)
			start, e := s.StartInitialization(ctx, r)
			if e != nil || start.Credentials != nil {
				t.Fatalf("Start: %+v %v", start, e)
			}
			checkSize("Start", start)
			finish, e := s.FinishInitialization(ctx, r)
			if e != nil {
				t.Fatal(e)
			}
			checkSize("Finish", finish)
			h := header(t, b, v.ID)
			he, _, _ := b.Get(ctx, volumeKey(v.ID))
			ub, _ := json.Marshal(h.Use)
			ib, _ := json.Marshal(h.CreateSpec)
			if len(he.Value) > domain.MaxIdentityHeaderBytes || len(ub) > 1024 || len(ib) > 1024 || h.AdmissionGeneration != 1<<63-1 || len(h.CreateSpec.PreferNode) != 128 || len(h.Use.TargetNonce) != 32 || len(h.CreateOperation) != 32 || h.Use.State != domain.UseReadyFs {
				t.Fatal("incomplete/big stored fixture")
			}
			if _, e := domain.DecodeIdentityHeader(he.Value); e != nil {
				t.Fatal(e)
			}
			att, e := s.Attach(ctx, &metav1.AttachRequest{Volume: v.ID, Node: v.Target, UseProfile: 2, TargetNonce: r.TargetNonce})
			if e != nil {
				t.Fatal(e)
			}
			assertView(att.Volume)
			checkSize("Attach", att)
			if att.Volume.Epoch != ^uint64(0) || att.Volume.Initialization.Epoch != ^uint64(0)-1 || len(att.Token) != 353 || len(att.TargetHandoff) != 134 {
				t.Fatal("normal max reply incomplete")
			}
			full, e := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: v.ID})
			if e != nil {
				t.Fatal(e)
			}
			checkSize("GetVolume", full)
			list, e := s.ListVolumes(ctx, &metav1.ListVolumesRequest{})
			if e != nil || len(list.Ids) != 1 || len(list.Ids[0]) != 128 {
				t.Fatalf("actual IDs-only List: %+v %v", list, e)
			}
		})
	}
}

func identityInitializationVolume(r, n int) *domain.Volume {
	members := make([]string, r+1)
	for i := range members {
		members[i] = fixture.NodeID(i)
	}
	spec := domain.Spec{ID: fixture.InitializationVolumeID(r), SizeBytes: uint64(n) << 30, ChunkBytes: 1 << 30, Replicas: uint32(r), MinISR: uint32(r)}
	identity := domain.CreateSpecFrom(spec)
	identity.UseProfile = domain.UseProfileExt4
	identity.PreferNode = fixture.NodeID(0)
	identity.Domain, identity.Policy = domain.DomainZone, domain.PolicyBestEffort
	v := &domain.Volume{Header: domain.Header{
		ID: spec.ID, SizeBytes: spec.SizeBytes, ChunkBytes: spec.ChunkBytes, Replicas: spec.Replicas, MinISR: spec.MinISR,
		Epoch: ^uint64(0) - 2, FirstEpoch: ^uint64(0) - 3, Target: members[0],
		CreateOperation: fmt.Sprintf("%032x", r), CreateSpec: &identity, AdmissionGeneration: 1<<63 - 1,
		Use: &domain.UseAuthority{Schema: 1, Profile: domain.UseProfileExt4, State: domain.UseFreshFs},
	}, Chunks: make([]domain.Chunk, n)}
	for i := range v.Chunks {
		v.Chunks[i] = domain.Chunk{Replicas: members, ISR: members, ISRVer: ^uint64(0), Moving: &domain.Move{From: members[0], To: members[r]}}
	}
	return v
}

func TestInitializationOversizedStoredReply(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		bad := domain.Chunk{Replicas: []string{strings.Repeat("a", 5000)}, ISR: []string{strings.Repeat("a", 5000)}, ISRVer: 1}
		raw, _ := json.Marshal(bad)
		writeTestOps(t, b, kv.Op{Key: chunkKey(r.Volume, 0), Value: raw})
		before, _, _ := b.Get(context.Background(), volumeKey(r.Volume))
		if v, e := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: r.Volume}); v != nil || code(e) != codes.DataLoss {
			t.Fatalf("oversized Get: present%v %v", v != nil, e)
		}
		after, _, _ := b.Get(context.Background(), before.Key)
		if before.Rev != after.Rev {
			t.Fatal("Get repaired unsupported shape")
		}
		if v, e := s.ReserveInitialization(context.Background(), r); v != nil || code(e) != codes.DataLoss {
			t.Fatalf("oversized Reserve: present%v %v", v != nil, e)
		}
		h := header(t, b, r.Volume)
		if h.Use.State != domain.UseReserved || h.Epoch != r.ExpectedEpoch+1 {
			t.Fatal("committed oversized reply rolled back reservation")
		}
	})
}
