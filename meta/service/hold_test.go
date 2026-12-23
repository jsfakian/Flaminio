package service

import (
	"context"
	"reflect"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// markHeader rewrites a stored volume as one whose mark is hold.
func markHeader(t *testing.T, s *Service, id, hold string) domain.IdentityHeader {
	t.Helper()
	ctx := context.Background()
	h, rev, err := s.readIdentityHeader(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	h.Hold = hold
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.kv.Txn(ctx, []kv.Cmp{{Key: volumeKey(id), Rev: rev}}, []kv.Op{{Key: volumeKey(id), Value: b}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	return h
}

// Every call that takes an epoch for a client clears the mark, on the target's own node too
// (docs/issues/17, S1, S5). A call that changes the epoch or the target belongs in this list.
func TestClientAttachesClearTheMark(t *testing.T) {
	ctx := context.Background()
	attach := func(r *metav1.AttachRequest) func(*Service, domain.IdentityHeader) error {
		return func(s *Service, _ domain.IdentityHeader) error {
			_, err := s.Attach(ctx, r)
			return err
		}
	}
	paged := func(unless, only bool) func(*Service, domain.IdentityHeader) error {
		return func(s *Service, h domain.IdentityHeader) error {
			_, err := s.AttachIdentityVolume(identityIO("a"), &metav1.AttachIdentityVolumeRequest{
				Volume: "p", Node: "a", AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(h.LegacyIncarnation),
				UseProfile: metav1.UseProfile_USE_PROFILE_RAW, UnlessTarget: unless, OnlyIfTarget: only})
			return err
		}
	}
	for _, x := range []struct {
		name, volume string
		call         func(*Service, domain.IdentityHeader) error
	}{
		{"Attach", "v", attach(&metav1.AttachRequest{Volume: "v", Node: "a"})},
		{"Attach unless_target", "v", attach(&metav1.AttachRequest{Volume: "v", Node: "a", UnlessTarget: true})},
		{"Attach only_if_target", "v", attach(&metav1.AttachRequest{Volume: "v", Node: "a", OnlyIfTarget: true})},
		{"AttachIdentityVolume", "p", paged(false, false)},
		{"AttachIdentityVolume unless_target", "p", paged(true, false)},
		{"AttachIdentityVolume only_if_target", "p", paged(false, true)},
		{"PrepareVolumeUse", "v", func(s *Service, h domain.IdentityHeader) error {
			_, err := s.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "a", FirstEpoch: h.FirstEpoch})
			return err
		}},
	} {
		for _, hold := range []string{domain.HoldUnheld, domain.HoldMaintenance} {
			t.Run(x.name+" over "+hold, func(t *testing.T) {
				backends(t, func(t *testing.T, store kv.KV) {
					s, _ := keyedService(t, store)
					addNodes(t, s, "a", "b")
					if x.volume == "p" {
						legacy := testStoreUUID("incarnation")
						pagedVolume(t, s, "p", legacy)
						attachPaged(t, s, "p", "a", legacy)
					} else {
						if _, err := create(s, "v", 1, 2, 1); err != nil {
							t.Fatal(err)
						}
						if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "a"}); err != nil {
							t.Fatal(err)
						}
					}
					checkClears(t, s, markHeader(t, s, x.volume, hold), x.call)
				})
			})
		}
	}
}

// What a client attach settles for good, only a held volume lets the target's own node settle: a
// drain makes nodes the target of volumes that no client gave them.
func TestUnheldTargetSettlesNoUse(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, s *Service, before domain.IdentityHeader, err error) {
		t.Helper()
		after, _, rerr := s.readIdentityHeader(ctx, before.ID)
		if rerr != nil || status.Code(err) != codes.FailedPrecondition || !reflect.DeepEqual(after, before) {
			t.Fatalf("%v; %+v, was %+v, %v", err, after, before, rerr)
		}
	}
	for _, hold := range []string{domain.HoldUnheld, domain.HoldMaintenance} {
		t.Run(hold, func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				s, r := initializationFixture(t, store)
				before := markHeader(t, s, r.Volume, hold)
				_, err := s.ReserveInitialization(ctx, r)
				refused(t, s, before, err)
				// The publish holds the volume again, and its reservation goes through.
				p, err := s.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: r.Volume, Node: r.Node,
					FirstEpoch: r.FirstEpoch, Profile: metav1.UseProfile_USE_PROFILE_EXT4})
				if err != nil {
					t.Fatal(err)
				}
				r.ExpectedEpoch = p.GetVolume().GetEpoch()
				if _, err := s.ReserveInitialization(ctx, r); err != nil {
					t.Fatal(err)
				}
			})
			backends(t, func(t *testing.T, store kv.KV) {
				s, _ := keyedService(t, store)
				addNodes(t, s, "a", "b")
				if _, err := create(s, "v", 1, 2, 1); err != nil {
					t.Fatal(err)
				}
				// Maintained before any client attach: its use is still unknown.
				if _, err := s.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: "v", Node: "a"}); err != nil {
					t.Fatal(err)
				}
				before := markHeader(t, s, "v", hold)
				restart := &metav1.AttachRequest{Volume: "v", Node: "a", OnlyIfTarget: true, UseProfile: metav1.UseProfile_USE_PROFILE_EXT4}
				_, err := s.Attach(ctx, restart)
				refused(t, s, before, err)
				// A client attach by an administrator settles it.
				if _, err := s.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "a"}); err != nil {
					t.Fatal(err)
				}
			})
			backends(t, func(t *testing.T, store kv.KV) {
				s, _ := keyedService(t, store)
				addNodes(t, s, "a", "b")
				legacy := testStoreUUID("incarnation")
				pagedVolume(t, s, "p", legacy)
				if _, err := s.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: "p", Node: "a"}); err != nil {
					t.Fatal(err)
				}
				before := markHeader(t, s, "p", hold)
				_, err := s.AttachIdentityVolume(identityIO("a"), &metav1.AttachIdentityVolumeRequest{
					Volume: "p", Node: "a", AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(legacy),
					UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, OnlyIfTarget: true})
				refused(t, s, before, err)
			})
		})
	}
}

func checkClears(t *testing.T, s *Service, before domain.IdentityHeader, call func(*Service, domain.IdentityHeader) error) {
	t.Helper()
	if err := call(s, before); err != nil {
		t.Fatal(err)
	}
	after, _, err := s.readIdentityHeader(context.Background(), before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Epoch != before.Epoch+1 || after.Target != before.Target || after.Hold != "" || !after.Held() {
		t.Fatalf("epoch %d target %q hold %q, after epoch %d", after.Epoch, after.Target, after.Hold, before.Epoch)
	}
}
