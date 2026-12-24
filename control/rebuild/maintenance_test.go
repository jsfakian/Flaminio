package rebuild_test

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
)

// Who carries out the moves of the volumes no client holds (docs/issues/45, S12).

// lost is a volume of `chunks` chunks on a, b and c, not held, b failed, a's attach just asked.
func lost(t *testing.T, chunks uint64) *lab {
	t.Helper()
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", chunks, "a", "b", "c")
	l.fail("b")
	asks := []string{"v/0 b>d", "v/1 b>d", "v/2 b>d"}[:chunks]
	l.step(0, append(asks, "v @a")...)
	return l
}

func TestRebuildMaintenanceStands(t *testing.T) {
	l := lost(t, 1)
	if v := l.get("v"); !v.GetMaintenance() || v.GetTarget() != "a" {
		t.Fatalf("%v", v)
	}
	l.step(relocate.Stall - 1)
	l.start("v", "a")
	l.step(time.Hour) // however long its copy takes

	// Whoever asked for it, another node than the rebuild's choice included.
	l = newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "a", "b", "c")
	l.fail("b")
	l.maintain("v", "c")
	l.step(0, "v/0 b>d")
	l.start("v", "c")
	l.step(time.Hour)
}

// A node that takes no epoch is replaced after Stall, counted from the ask and from the last
// replica that went down.
func TestRebuildReplacesAStalledNode(t *testing.T) {
	l := lost(t, 1)
	l.step(relocate.Stall - 1)
	l.step(1, "v @c")
	l.step(relocate.Stall - 1) // the ask started the sighting again
	l.step(1, "v @d")

	l = lost(t, 2)
	l.now = l.now.Add(relocate.Stall - 1)
	l.place("v", 0, []string{"a", "c", "d"}, []string{"a", "c", "d"})
	l.edit("v", 0, clearMove)
	l.step(0)
	l.step(relocate.Stall - 1)
	l.step(1, "v @c")
}

// At once: a node dead or draining, though started, and one whose start failed.
func TestRebuildReplacesALostNode(t *testing.T) {
	for name, lose := range map[string]func(*lab){
		"dead":         func(l *lab) { l.kill("a") },
		"draining":     func(l *lab) { l.mark("a", true) },
		"failed start": func(l *lab) { l.end("v", "a") },
	} {
		t.Run(name, func(t *testing.T) {
			l := lost(t, 1)
			l.start("v", "a")
			lose(l)
			l.step(0, "v @c")
			l.step(0)
		})
	}
}

// No attach without a pending move: every lost replica waits for a release.
func TestRebuildAsksNoAttachWithoutWork(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	l.volume("v", 1, "a", "b")
	l.release("v", 0, "c")
	l.fail("b")
	l.step(0)
	// An ended maintenance leaves the node named, but not held: a new move needs a new attach.
	l.maintain("v", "a")
	l.start("v", "a")
	l.end("v", "a")
	l.release("v", 0)
	l.step(0, "v/0 b>c", "v @a")
}

// S7: a failed node that is alive gets no new attach, though it has the most chunks; one that stands
// on it stands. As the only node, it leaves the volume without one.
func TestRebuildMaintenanceOnAFailedNode(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 2, "b", "c")
	l.place("v", 1, []string{"a", "b"}, []string{"a", "b"})
	l.declare("b")
	l.step(0, "v/0 b>d", "v/1 b>c", "v @c") // two chunks each on b and c

	l = newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "b", "c")
	l.maintain("v", "b")
	l.declare("b")
	l.step(0, "v/0 b>a")
	l.start("v", "b")
	l.step(time.Hour)

	l = newLab(t, "b", "c")
	l.volume("v", 1, "b")
	l.moveTo("v", 0, "b", "c")
	l.mark("c", true)
	l.declare("b")
	l.wantBlocked(l.step(0), "b no_maintenance_node v[0]: no eligible node")
}

// Each answer to the ask concerns its volume alone.
func TestRebuildAttachAnswers(t *testing.T) {
	for _, x := range []struct {
		err  error
		want string
	}{
		{status.Error(codes.Unimplemented, "unknown method"), "the metadata service is older"},
		{status.Error(codes.FailedPrecondition, `node "a" is forgotten`), `node "a" is forgotten`},
		{status.Error(codes.NotFound, `node "a" is not registered`), `node "a" is not registered`},
	} {
		l := newLab(t, "a", "b", "c")
		l.volume("v", 1, "a", "b")
		l.volume("w", 1, "a", "b")
		l.fail("b")
		l.before = on(func(q *metav1.AttachMaintenanceRequest) bool { return q.GetVolume() == "v" }, x.err)
		l.wantBlocked(l.step(0, "v/0 b>c", "w/0 b>c", "v @a", "w @a"), "b no_maintenance_node v[0]: "+x.want)
		l.before = pass
		l.wantBlocked(l.step(0, "v @a"))
	}
	// A client that takes the volume between the read and the ask keeps it.
	l := newLab(t, "a", "b", "c")
	l.volume("v", 1, "a", "b")
	l.fail("b")
	l.before = func(req any) error {
		if _, ok := req.(*metav1.AttachMaintenanceRequest); ok {
			l.attach("v", "c")
		}
		return nil
	}
	l.wantBlocked(l.step(0, "v/0 b>c", "v @a"))
	if v := l.get("v"); !v.GetHeld() || v.GetTarget() != "c" {
		t.Fatalf("%v", v)
	}
	l.step(time.Hour)
}

// An attach refused for the volume's own records leaves the volume unavailable, and the later ones get
// their target.
func TestRebuildAttachOfADamagedVolume(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	for _, v := range []string{"v", "w"} {
		l.volume(v, 1, "a", "b")
		l.moveTo(v, 0, "b", "c")
	}
	l.fail("b")
	l.put(keys+"replica-gate/v", []byte("damaged"))
	for range 2 {
		l.asks = nil
		rep, err := l.r.Step(t.Context())
		if err != nil || !slices.Equal(rep.UnavailableVolumes, []string{"v"}) {
			t.Fatalf("%v: %+v", err, rep)
		}
		if v := l.get("w"); !v.GetMaintenance() || v.GetTarget() != "a" {
			t.Fatalf("asked %q: %v", l.asks, v)
		}
	}
	// Any other error ends the step.
	l.before = on(anyAttach, status.Error(codes.Unavailable, "etcd"))
	if _, err := l.r.Step(t.Context()); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
}

// S17: two rebuilds with a takeover between them, at each moment: one maintenance epoch for one
// need, and the old owner asks nothing.
func TestRebuildTakeover(t *testing.T) {
	l := lost(t, 1)
	two := l.rebuilder("two")
	l.owner = "two"
	l.stepOf(two, time.Second) // asked, not started
	l.start("v", "a")
	epoch := l.get("v").GetEpoch()
	l.stepOf(two, time.Hour) // started
	if _, err := l.r.Step(t.Context()); err == nil || len(l.asks) != 0 {
		t.Fatalf("the old owner: %v, asked %q", err, l.asks)
	}
	l.owner = "one"
	l.r.Reset()
	l.step(time.Hour)
	if e := l.get("v").GetEpoch(); e != epoch {
		t.Fatalf("epoch %d, was %d", e, epoch)
	}
	l.complete("v")
	l.end("v", "a")
	if !l.step(0).Nodes[0].Reprotected {
		t.Fatal("not re-protected")
	}
}
