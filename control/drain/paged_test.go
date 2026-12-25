package drain

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// paged makes the volume one that enrollment converted, too large for one reply.
func (l *lab) paged(volume string) {
	l.t.Helper()
	key := "/flaminio/v1/volumes/" + volume
	e, _, err := l.store.Get(context.Background(), key)
	if err != nil {
		l.t.Fatal(err)
	}
	h, err := domain.DecodeIdentityHeader(e.Value)
	if err != nil {
		l.t.Fatal(err)
	}
	h.PagedLegacy, h.FirstEpoch, h.LegacyIncarnation = true, 0, testStoreUUID("incarnation")
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		l.t.Fatal(err)
	}
	if ok, err := l.store.Txn(context.Background(), nil, []kv.Op{{Key: key, Value: b}}); err != nil || !ok {
		l.t.Fatal(ok, err)
	}
	if _, err := l.c.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: volume}); status.Code(err) != codes.FailedPrecondition {
		l.t.Fatalf("a paged volume read whole: %v", err)
	}
}

// A volume that is read by pages leaves the node like any other, its maintenance attach included.
func TestDrainMovesAPagedVolume(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("p", 300, "a", "b")
	l.paged("p")
	l.mark("b", true)
	p := l.step(0, []string{"p a"}, "p: maintenance on a")
	if p.Remaining != 300 || p.Moving != 300 || len(p.Unavailable) != 0 {
		t.Fatalf("%+v", p)
	}
	l.start("p", "a")
	completeMoves(t, l.c, "p")
	if p = l.step(0, nil); p.Remaining != 0 || p.Moving != 0 || len(p.Unavailable) != 0 {
		t.Fatalf("%+v", p)
	}
	for i, ch := range l.get("p").GetChunks() {
		if on := nodeNames(ch.GetReplicaRefs()); !slices.Equal(on, []string{"a", "d"}) {
			t.Fatalf("chunk %d on %v", i, on)
		}
	}
}

// One that changes too fast for its pages is unavailable for this step, and holds up no other.
func TestDrainPassesOverAPagedVolumeThatChanges(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("p", 2, "a", "b")
	l.volume("v", 1, "a", "b")
	l.paged("p")
	l.mark("b", true)
	l.before = func(req any) error {
		if _, ok := req.(*metav1.ReadIdentityVolumePageRequest); ok {
			return status.Error(codes.Aborted, "page predicates changed")
		}
		return nil
	}
	p, err := l.d.Step(t.Context())
	if err != nil || !slices.Equal(p.Unavailable, []string{"p"}) || p.Moving != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	l.before = func(any) error { return nil }
	if p, err = l.d.Step(t.Context()); err != nil || len(p.Unavailable) != 0 || p.Moving != 3 {
		t.Fatalf("%+v %v", p, err)
	}
}

// A volume that lacks a chunk's record ends the drain with an error: the node may hold that chunk, and
// CheckDrain cannot count it.
func TestDrainFailsOnAMissingChunkRecord(t *testing.T) {
	for _, paged := range []bool{false, true} {
		l := newLab(t, "a", "b", "d")
		l.volume("p", 1, "a", "b")
		if paged {
			l.paged("p")
		}
		if ok, err := l.store.Txn(t.Context(), nil, []kv.Op{{Key: "/flaminio/v1/chunks/p/00000000", Delete: true}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if err := Run(t.Context(), l.c, "b", time.Millisecond, func(Progress) {}); status.Code(err) != codes.DataLoss && status.Code(err) != codes.Internal {
			t.Fatalf("paged %v: the drain ended with %v", paged, err)
		}
	}
}
