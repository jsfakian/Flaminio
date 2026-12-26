package rebuild_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

// paged makes the volume one that enrollment converted, too large for one reply.
func (l *lab) paged(volume string) {
	l.t.Helper()
	key := keys + "volumes/" + volume
	e, _, err := l.store.Get(context.Background(), key)
	h, err := domain.DecodeIdentityHeader(ok(l, e, err).Value)
	h = ok(l, h, err)
	h.PagedLegacy, h.FirstEpoch, h.LegacyIncarnation = true, 0, ref("incarnation").DeviceUUID
	b, err := domain.EncodeIdentityHeader(h)
	l.put(key, ok(l, b, err))
	if _, err := l.svc.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: volume}); status.Code(err) != codes.FailedPrecondition {
		l.t.Fatalf("a paged volume read whole: %v", err)
	}
}

// A volume that is read by pages is rebuilt like any other, its maintenance attach included.
func TestRebuildOfAPagedVolume(t *testing.T) {
	const chunks = 300
	l := newLab(t, "a", "b", "c")
	l.volume("p", chunks, "a", "b")
	l.paged("p")
	l.fail("b")
	if n := l.status().Nodes[0]; n.LostReplicas != chunks || n.Reprotected {
		t.Fatalf("%+v", n)
	}
	var asks []string
	for i := range chunks {
		asks = append(asks, fmt.Sprintf("p/%d b>c", i))
	}
	rep := l.step(0, append(asks, "p @a")...)
	if n := rep.Nodes[0]; n.MovesPending != chunks || len(rep.UnavailableVolumes) != 0 {
		t.Fatalf("%+v", rep)
	}
	l.complete("p")
	if rep = l.step(0); !rep.Nodes[0].Reprotected || len(rep.UnavailableVolumes) != 0 {
		t.Fatalf("%+v", rep)
	}
}

// One that changes too fast for its pages is unavailable for this step, and holds up no other.
func TestRebuildPassesOverAPagedVolumeThatChanges(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	l.volume("p", 1, "a", "b")
	l.volume("v", 1, "a", "b")
	l.paged("p")
	l.fail("b")
	l.before = on(func(*metav1.ReadIdentityVolumePageRequest) bool { return true }, status.Error(codes.Aborted, "page predicates changed"))
	if rep := l.step(0, "v/0 b>c", "v @a"); !slices.Equal(rep.UnavailableVolumes, []string{"p"}) || rep.Nodes[0].Reprotected {
		t.Fatalf("%+v", rep)
	}
	l.before = pass
	if rep := l.step(0, "p/0 b>c", "p @a"); len(rep.UnavailableVolumes) != 0 {
		t.Fatalf("%+v", rep)
	}
}

// A destination that is gone when the move is asked is no fault of the volume's.
func TestRebuildOfAPagedVolumeWithoutItsDestination(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	l.volume("p", 1, "a", "b")
	l.paged("p")
	l.fail("b")
	l.before = on(func(*metav1.MoveReplicaRequest) bool { return true }, status.Error(codes.NotFound, "node c"))
	if rep := l.step(0, "p/0 b>c"); len(rep.UnavailableVolumes) != 0 || rep.Nodes[0].LostReplicas != 1 {
		t.Fatalf("%+v", rep)
	}
}
