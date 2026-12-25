package drain

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// How a drain has the volumes that no client holds moved (docs/issues/17, S15 to S18).

func states(p Progress) []string {
	var out []string
	for _, v := range p.Volumes {
		out = append(out, v.String())
	}
	return out
}

// lab is a metadata service, a drain of b, its clock, and the maintenance attaches asked for.
type lab struct {
	t     *testing.T
	c     metav1.MetadataServiceClient
	store kv.KV
	d     *Drainer
	now   time.Time
	asks  []string
	// Runs before each request, and may answer it with an error.
	before func(req any) error
}

func newLab(t *testing.T, nodes ...string) *lab {
	t.Helper()
	l := &lab{t: t, now: time.Unix(1000, 0), before: func(any) error { return nil }}
	l.c, _, l.store = client(t, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		if r, ok := req.(*metav1.AttachMaintenanceRequest); ok {
			l.asks = append(l.asks, r.GetVolume()+" "+r.GetNode())
		}
		if err := l.before(req); err != nil {
			return nil, err
		}
		return h(ctx, req)
	}))
	for _, n := range nodes {
		addNode(t, l.c, n, nil)
	}
	l.d = l.drainer("b")
	return l
}

func (l *lab) drainer(node string) *Drainer {
	d := NewDrainer(l.c, node)
	d.Now = func() time.Time { return l.now }
	return d
}

func (l *lab) volume(id string, chunks uint64, on ...string) {
	l.t.Helper()
	createOn(l.t, l.c, l.store, id, "node", "strict", chunks, on...)
}

func (l *lab) mark(node string, draining bool) {
	l.t.Helper()
	if _, err := l.c.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: node, Draining: draining}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) kill(node string) {
	l.t.Helper()
	if ok, err := l.store.Txn(context.Background(), nil, []kv.Op{{Key: "/flaminio/v1/alive/" + node, Delete: true}}); err != nil || !ok {
		l.t.Fatal(ok, err)
	}
}

func (l *lab) attach(volume, node string) {
	l.t.Helper()
	if _, err := l.c.Attach(context.Background(), &metav1.AttachRequest{Volume: volume, Node: node}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) unhold(volume, node string) {
	l.t.Helper()
	r, err := l.c.UnholdVolume(context.Background(), &metav1.UnholdVolumeRequest{Volume: volume, Node: node})
	if err != nil || !r.GetApplied() {
		l.t.Fatalf("unhold: %v %v", r, err)
	}
}

func (l *lab) get(volume string) *metav1.Volume {
	l.t.Helper()
	v, err := relocate.ReadVolume(context.Background(), l.c, volume)
	if err != nil {
		l.t.Fatal(err)
	}
	return v
}

// start is the maintenance node taking its epoch.
func (l *lab) start(volume, node string) {
	l.t.Helper()
	if _, err := l.c.StartMaintenance(context.Background(), &metav1.StartMaintenanceRequest{Volume: volume, Node: node}); err != nil {
		l.t.Fatal(err)
	}
}

// end is the maintenance node ending the record's maintenance.
func (l *lab) end(volume, node string) {
	l.t.Helper()
	r, err := l.c.EndMaintenance(context.Background(), &metav1.EndMaintenanceRequest{Volume: volume, Node: node, Epoch: l.get(volume).GetEpoch()})
	if err != nil || !r.GetApplied() {
		l.t.Fatalf("end: %v %v", r, err)
	}
}

// step makes one step of the drain, `after` the last one. It must ask for the attaches in asks,
// and report the volumes as in want.
func (l *lab) step(after time.Duration, asks []string, want ...string) Progress {
	l.t.Helper()
	return l.stepOf(l.d, after, asks, want...)
}

func (l *lab) stepOf(d *Drainer, after time.Duration, asks []string, want ...string) Progress {
	l.t.Helper()
	l.now = l.now.Add(after)
	l.asks = nil
	p, err := d.Step(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	if !slices.Equal(l.asks, asks) || !slices.Equal(states(p), want) {
		l.t.Fatalf("asked %q, want %q\nstates %q\nwant   %q", l.asks, asks, states(p), want)
	}
	return p
}

// S15: a held volume is left to its client's target; one never attached or no longer held gets one
// maintenance attach. Every one has its moves requested.
func TestDrainAsksOnlyForVolumesNotHeld(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	for _, v := range []string{"held", "never", "unheld"} {
		l.volume(v, 2, "a", "b")
	}
	l.attach("held", "a")
	l.attach("unheld", "b")
	l.unhold("unheld", "b")
	l.mark("b", true)
	epoch := l.get("held").GetEpoch()
	want := []string{"held: in use on a", "never: maintenance on a", "unheld: maintenance on a"}
	if p := l.step(0, []string{"never a", "unheld a"}, want...); p.Remaining != 6 || p.Moving != 6 {
		t.Fatalf("step: %s", p)
	}
	for _, v := range []string{"never", "unheld"} {
		if v := l.get(v); !v.GetMaintenance() || v.GetTarget() != "a" {
			t.Fatalf("record: %v", v)
		}
	}
	// The next step finds the attaches standing, not started yet.
	l.step(time.Second, nil, want...)
	if got := l.get("held").GetEpoch(); got != epoch {
		t.Fatalf("held at epoch %d, was %d", got, epoch)
	}
}

// S16: among nodes with a replica or a move's destination, the one with the most chunks, then the
// lowest id; never one that is dead, draining or a witness.
func TestDrainRanksMaintenanceNodes(t *testing.T) {
	for _, x := range []struct {
		name string
		do   func(l *lab)
		want string
	}{
		{"lowest id", func(*lab) {}, "a"},
		{"dead", func(l *lab) { l.kill("a") }, "c"},
		{"draining", func(l *lab) { l.mark("a", true) }, "c"},
		{"witness", func(l *lab) {
			// Labelled before the service refused the label on a node with a store.
			n := kv.Op{Key: domain.NodeRecordKey("a"), Value: []byte(`{"address":"a:7411","labels":{"` + WitnessLabel + `":""}}`)}
			if ok, err := l.store.Txn(context.Background(), nil, []kv.Op{n}); err != nil || !ok {
				l.t.Fatal(ok, err)
			}
		}, "c"},
		{"destination", func(l *lab) { l.kill("a"); l.kill("c") }, "d"},
	} {
		t.Run(x.name, func(t *testing.T) {
			l := newLab(t, "0", "a", "b", "c", "d")
			l.volume("v", 2, "a", "b", "c")
			l.mark("0", true) // so that d is the destination
			l.mark("b", true)
			x.do(l)
			l.step(0, []string{"v " + x.want}, "v: maintenance on "+x.want)
		})
	}
	t.Run("most chunks", func(t *testing.T) {
		l := newLab(t, "a", "b", "c")
		l.volume("v", 2, "a", "b")
		moveReplica(t, l.c, "v", 1, "a", "c")
		completeMovesOf(l, "v", "a")
		addNode(t, l.c, "d", nil)
		l.mark("b", true)
		// d takes chunk 0; c holds chunk 1 and a chunk 0.
		moveReplica(t, l.c, "v", 0, "b", "d")
		moveReplica(t, l.c, "v", 1, "b", "d")
		l.step(0, []string{"v d"}, "v: maintenance on d")
	})
	t.Run("one replica", func(t *testing.T) {
		l := newLab(t, "a", "b")
		l.volume("v", 1, "b")
		l.mark("b", true)
		l.step(0, []string{"v a"}, "v: maintenance on a")
	})
}

// completeMovesOf completes the volume's moves under a client's epoch that then ends.
func completeMovesOf(l *lab, volume, node string) {
	l.t.Helper()
	l.attach(volume, node)
	completeMoves(l.t, l.c, volume)
	l.unhold(volume, node)
}

// S16: with no node for a volume, it is reported, the others go on, and the drain does not complete.
func TestDrainWithoutAnEligibleNode(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("v1", 1, "b")
	l.volume("v2", 1, "a", "b")
	moveReplica(t, l.c, "v1", 0, "b", "d")
	l.kill("d")
	addNode(t, l.c, "e", nil)
	l.mark("b", true)
	want := []string{"v1: waiting: no eligible node", "v2: maintenance on a"}
	l.step(0, []string{"v2 a"}, want...)
	l.start("v2", "a")
	completeMoves(t, l.c, "v2")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	steps := 0
	err := Run(ctx, l.c, "b", time.Millisecond, func(p Progress) {
		if !slices.Equal(states(p), want[:1]) {
			t.Errorf("states %q", states(p))
		}
		if steps++; steps == 3 {
			cancel()
		}
	})
	if steps != 3 || status.Code(err) != codes.Canceled && !errors.Is(err, context.Canceled) {
		t.Fatalf("run ended after %d steps: %v", steps, err)
	}
	if _, err := l.c.NodeHeartbeat(context.Background(), &metav1.NodeHeartbeatRequest{Node: "d", Capacity: &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}}); err != nil {
		t.Fatal(err)
	}
	l.step(0, []string{"v1 d"}, "v1: maintenance on d")
}

// S15: a volume whose chunks on the node all wait for released copies has no work: nothing is
// asked, and the reason is given.
func TestDrainAsksNothingWithoutWork(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("v", 1, "a", "b")
	release(t, l.store, "v", 0, storeOf("d"))
	l.mark("b", true)
	p := l.step(0, nil, "v: waiting: no move pending")
	if want := "volume v: chunk 0: only nodes releasing it are left (d)"; !slices.Equal(p.Held, []string{want}) || !strings.Contains(p.String(), want) {
		t.Fatalf("step: %s", p)
	}
}

// #18's S12 and S13 (its decisions, R1-C4): blocked chunks have no work. A volume that is not held
// waits for their reason, and once only such chunks are left the drain ends with BlockedError.
func TestDrainBlockedVolumeNotHeld(t *testing.T) {
	l := newLab(t)
	addNode(t, l.c, "a", zone("z1"))
	addNode(t, l.c, "b", zone("z2"))
	addNode(t, l.c, "c", zone("z3"))
	createOn(t, l.c, l.store, "all", "zone", "strict", 2, "a", "b")
	createOn(t, l.c, l.store, "some", "zone", "strict", 2, "a", "b")
	// Chunk 1 of some may move to e, in a's zone, as its other replica is on c.
	moveReplica(t, l.c, "some", 1, "a", "c")
	completeMovesOf(l, "some", "a")
	addNode(t, l.c, "e", zone("z1"))
	l.mark("c", true)
	l.mark("b", true)
	const blocked = "all: waiting: no destination (zone/strict)"
	if p := l.step(0, []string{"some a"}, blocked, "some: maintenance on a"); p.Blocked != 3 || p.Moving != 1 {
		t.Fatalf("step: %s", p)
	}
	steps := 0
	l.asks = nil
	err := Run(context.Background(), l.c, "b", time.Millisecond, func(p Progress) {
		if steps++; steps == 2 {
			l.start("some", "a")
			completeMoves(t, l.c, "some")
			l.end("some", "a")
		} else if steps == 3 && !slices.Equal(states(p), []string{blocked, "some: waiting: no destination (zone/strict)"}) {
			t.Errorf("last states %q", states(p))
		}
	})
	var e *BlockedError
	if !errors.As(err, &e) || len(e.Volumes) != 2 || steps != 3 || len(l.asks) != 0 {
		t.Fatalf("run after %d steps, asks %q: %v", steps, l.asks, err)
	}
}

// S15: a client that takes the volume between the drain's read and its ask keeps it.
func TestDrainVolumeHeldMeanwhile(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("v", 1, "a", "b")
	l.mark("b", true)
	l.before = func(req any) error {
		if _, ok := req.(*metav1.AttachMaintenanceRequest); ok {
			l.attach("v", "d")
		}
		return nil
	}
	l.step(0, []string{"v a"}, "v: in use on d")
	l.step(time.Second, nil, "v: in use on d")
	if v := l.get("v"); !v.GetHeld() || v.GetTarget() != "d" {
		t.Fatalf("record: %v", v)
	}
}

// What the service answers instead of an attach concerns that volume alone.
func TestDrainAskRefused(t *testing.T) {
	for _, x := range []struct {
		err  error
		want string
	}{
		{status.Error(codes.Unimplemented, "unknown method"), "the metadata service is older"},
		{status.Error(codes.FailedPrecondition, "replica gate missing"), "replica gate missing"},
		{status.Error(codes.NotFound, `node "a" is not registered`), `node "a" is not registered`},
	} {
		t.Run(status.Code(x.err).String(), func(t *testing.T) {
			l := newLab(t, "a", "b", "d")
			l.volume("v1", 1, "a", "b")
			l.volume("v2", 1, "a", "b")
			l.mark("b", true)
			refuse := true
			l.before = func(req any) error {
				if r, ok := req.(*metav1.AttachMaintenanceRequest); ok && r.GetVolume() == "v1" && refuse {
					return x.err
				}
				return nil
			}
			l.step(0, []string{"v1 a", "v2 a"}, "v1: waiting: "+x.want, "v2: maintenance on a")
			refuse = false
			l.step(0, []string{"v1 a"}, "v1: maintenance on a", "v2: maintenance on a")
		})
	}
	t.Run("another error ends the step", func(t *testing.T) {
		l := newLab(t, "a", "b", "d")
		l.volume("v", 1, "a", "b")
		l.mark("b", true)
		l.before = func(req any) error {
			if _, ok := req.(*metav1.AttachMaintenanceRequest); ok {
				return status.Error(codes.PermissionDenied, "not an administrator")
			}
			return nil
		}
		if _, err := l.d.Step(context.Background()); status.Code(err) != codes.PermissionDenied {
			t.Fatal(err)
		}
	})
}

// A volume deleted or quarantined between its moves and the second read is not counted.
func TestDrainVolumeGoneAfterItsMoves(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.FailedPrecondition} {
		t.Run(code.String(), func(t *testing.T) {
			l := newLab(t, "a", "b", "d")
			l.volume("v1", 1, "a", "b")
			l.volume("v2", 1, "a", "b")
			l.mark("b", true)
			reads := 0
			l.before = func(req any) error {
				if r, ok := req.(*metav1.GetVolumeRequest); ok && r.GetId() == "v1" {
					if reads++; reads == 2 {
						return status.Error(code, "volume v1")
					}
				}
				return nil
			}
			p := l.step(0, []string{"v2 a"}, "v2: maintenance on a")
			if p.Remaining != 1 || p.Moving != 1 || (len(p.Unavailable) == 1) != (code == codes.FailedPrecondition) {
				t.Fatalf("step: %+v", p)
			}
		})
	}
}

// maintained is a volume of `chunks` chunks on a, b and c, moving from b to d, with the
// maintenance attach just asked of a.
func maintained(t *testing.T, chunks uint64) *lab {
	t.Helper()
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", chunks, "a", "b", "c")
	l.mark("b", true)
	l.step(0, []string{"v a"}, "v: maintenance on a")
	return l
}

// S17: a node that died, or that S16 no longer allows, is replaced at once, though it started.
func TestDrainReplacesALostMaintenanceNode(t *testing.T) {
	for name, lose := range map[string]func(*lab, string){
		"dead":     (*lab).kill,
		"draining": func(l *lab, node string) { l.mark(node, true) },
	} {
		t.Run(name, func(t *testing.T) {
			l := maintained(t, 1)
			l.start("v", "a")
			lose(l, "a")
			l.step(time.Second, []string{"v c"}, "v: maintenance on c")
			lose(l, "c")
			lose(l, "d")
			l.step(time.Second, nil, "v: waiting: no eligible node")
		})
	}
}

// S17: a node that takes no epoch is replaced once Stall has passed both since it was asked and
// since a replica last went down, and not before.
func TestDrainReplacesANodeThatNeverStarts(t *testing.T) {
	l := maintained(t, 1)
	l.step(l.d.Stall-1, nil, "v: maintenance on a")
	l.step(1, []string{"v c"}, "v: maintenance on c, no progress for 5m0s")
	// Both clocks are long past Stall, but c was only just asked.
	l.step(time.Second, nil, "v: maintenance on c, no progress for 5m1s")
	l.step(l.d.Stall-time.Second, []string{"v d"}, "v: maintenance on d, no progress for 10m0s")

	t.Run("a replica went down since", func(t *testing.T) {
		l := maintained(t, 2)
		completeChunk(l, "v", 0)
		l.step(4*time.Minute, nil, "v: maintenance on a")
		l.step(4*time.Minute, nil, "v: maintenance on a")
		l.step(time.Minute, []string{"v c"}, "v: maintenance on c, no progress for 5m0s")
	})
	t.Run("no other node", func(t *testing.T) {
		l := maintained(t, 1)
		l.kill("c")
		l.kill("d")
		l.step(l.d.Stall, nil, "v: maintenance on a, no progress for 5m0s")
		// Its time starts again.
		if _, err := l.c.NodeHeartbeat(context.Background(), &metav1.NodeHeartbeatRequest{Node: "c", Capacity: &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}}); err != nil {
			t.Fatal(err)
		}
		l.step(l.d.Stall-1, nil, "v: maintenance on a, no progress for 9m59s")
		l.step(1, []string{"v c"}, "v: maintenance on c, no progress for 10m0s")
	})
}

// completeChunk completes the move of one chunk under the record's epoch.
func completeChunk(l *lab, volume string, chunk int) {
	l.t.Helper()
	ctx := context.Background()
	v := l.get(volume)
	ch := v.GetChunks()[chunk]
	from, to := ch.GetMovingFromRef().GetNode(), ch.GetMovingToRef().GetNode()
	added := append(nodeNames(ch.GetReplicaRefs()), to)
	final := slices.DeleteFunc(slices.Clone(added), func(n string) bool { return n == from })
	for i, c := range []*metav1.IsrChange{
		{NewIsrRefs: ch.GetIsrRefs(), ChangeReplicas: true, NewReplicaRefs: refsOf(added)},
		{NewIsrRefs: refsOf(added)},
		{NewIsrRefs: refsOf(final), ChangeReplicas: true, NewReplicaRefs: refsOf(final)},
	} {
		c.Chunk, c.ExpectedVer, c.ExpectedMoveOperation = uint32(chunk), ch.GetIsrVer()+uint64(i), ch.GetMoveOperation()
		r, err := l.c.ChangeIsr(ctx, &metav1.ChangeIsrRequest{Volume: volume, Epoch: v.GetEpoch(), Changes: []*metav1.IsrChange{c}})
		if err != nil || !r.GetApplied() {
			l.t.Fatalf("change %d: %v %v", i, r, err)
		}
	}
}

// S17: a node that started is never asked again while it is alive, however long its copy takes,
// and however many epochs its start took.
func TestDrainLeavesAStartedNode(t *testing.T) {
	for name, starts := range map[string]int{"started": 1, "retried after a lost answer": 2} {
		t.Run(name, func(t *testing.T) {
			l := maintained(t, 1)
			for range starts {
				l.start("v", "a")
			}
			epoch := l.get("v").GetEpoch()
			l.step(time.Minute, nil, "v: maintenance on a")
			l.step(3*time.Hour, nil, "v: maintenance on a, no progress for 3h1m0s")
			l.step(3*time.Hour, nil, "v: maintenance on a, no progress for 6h1m0s")
			if got := l.get("v").GetEpoch(); got != epoch {
				t.Fatalf("epoch %d, was %d", got, epoch)
			}
		})
	}
}

// S17: a node that ended for want of work is asked again when a move comes: that is no failed
// start. The ask starts its time again, and once started it is left alone.
func TestDrainAsksAgainAfterAnEndWithoutWork(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 2, "a", "b", "c")
	release(t, l.store, "v", 1, storeOf("d"))
	l.mark("b", true)
	l.step(0, []string{"v a"}, "v: maintenance on a")
	l.start("v", "a")
	completeChunk(l, "v", 0)
	l.end("v", "a")
	l.step(time.Second, nil, "v: waiting: no move pending")
	release(t, l.store, "v", 1)
	l.step(time.Hour, []string{"v a"}, "v: maintenance on a, no progress for 1h0m0s")
	// Not started yet, with both clocks past Stall but for the ask.
	l.step(l.d.Stall-1, nil, "v: maintenance on a, no progress for 1h4m59s")
	l.start("v", "a")
	l.step(time.Hour, nil, "v: maintenance on a, no progress for 2h4m59s")
}

// S17: a node that ends the record's maintenance with the move pending failed to start: another is
// asked at once, even if no step read the record in between; with no other, the same one.
func TestDrainReplacesAFailedStart(t *testing.T) {
	for _, read := range []bool{false, true} {
		l := maintained(t, 1)
		l.start("v", "a")
		if read {
			l.step(time.Second, nil, "v: maintenance on a")
		}
		l.end("v", "a")
		// An ask that is refused does not forget the failure.
		l.before = func(req any) error {
			if _, ok := req.(*metav1.AttachMaintenanceRequest); ok {
				return status.Error(codes.FailedPrecondition, "refused")
			}
			return nil
		}
		l.step(time.Second, []string{"v c"}, "v: waiting: refused")
		l.before = func(any) error { return nil }
		l.step(time.Second, []string{"v c"}, "v: maintenance on c")
		l.step(time.Second, nil, "v: maintenance on c")
	}
	// Nodes that all fail are asked in turn, none left out.
	l := maintained(t, 1)
	at := "a"
	for _, next := range []string{"c", "d", "a", "c"} {
		l.start("v", at)
		l.end("v", at)
		l.step(time.Second, []string{"v " + next}, "v: maintenance on "+next)
		at = next
	}
	l = maintained(t, 1)
	l.kill("c")
	l.kill("d")
	l.start("v", "a")
	l.end("v", "a")
	l.step(time.Second, []string{"v a"}, "v: maintenance on a")
}

// S17: a client's attach ends what the drain knew of the maintenance: its later unhold on the same
// node is no failed start.
func TestDrainForgetsMaintenanceOnceHeld(t *testing.T) {
	l := maintained(t, 1)
	l.attach("v", "a")
	l.step(time.Second, nil, "v: in use on a")
	l.unhold("v", "a")
	l.step(time.Second, []string{"v a"}, "v: maintenance on a")
}

// S17: a drain started over a standing maintenance attach, whoever asked for it, leaves it, and
// counts Stall from its own first sight.
func TestDrainOverAStandingMaintenance(t *testing.T) {
	l := maintained(t, 1)
	l.now = l.now.Add(time.Hour)
	l.d = l.drainer("b")
	l.step(0, nil, "v: maintenance on a")
	l.step(l.d.Stall-1, nil, "v: maintenance on a")
	l.step(1, []string{"v c"}, "v: maintenance on c, no progress for 5m0s")

	// One asked for by hand, not of the drain's first choice.
	l = newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "a", "b", "c")
	if r, err := l.c.AttachMaintenance(context.Background(), &metav1.AttachMaintenanceRequest{Volume: "v", Node: "c"}); err != nil || !r.GetApplied() {
		t.Fatal(r, err)
	}
	l.mark("b", true)
	l.step(0, nil, "v: maintenance on c")
}

// S17: two drains that share a volume do not take it from each other: one ask, and at most one per
// Stall while no node starts.
func TestTwoDrainsShareAVolume(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d", "e")
	l.volume("v", 2, "a", "b", "c")
	l.mark("b", true)
	l.mark("c", true)
	other := l.drainer("c")
	run := func(d time.Duration) (asks int) {
		t.Helper()
		for end := l.now.Add(d); l.now.Before(end); l.now = l.now.Add(10 * time.Second) {
			for _, d := range []*Drainer{l.d, other} {
				l.asks = nil
				if _, err := d.Step(context.Background()); err != nil {
					t.Fatal(err)
				}
				asks += len(l.asks)
			}
		}
		return asks
	}
	if n := run(l.d.Stall); n != 1 {
		t.Fatalf("%d asks before Stall", n)
	}
	if n := run(3 * l.d.Stall); n < 1 || n > 3 {
		t.Fatalf("%d asks in three times Stall", n)
	}
	l.start("v", l.get("v").GetTarget())
	if n := run(3 * l.d.Stall); n != 0 {
		t.Fatalf("%d asks once started", n)
	}
}

// S17: a drain whose node is no longer draining asks nothing, whatever stands, and Run ends.
func TestDrainAsksNothingOnceUndrained(t *testing.T) {
	l := maintained(t, 1)
	l.mark("b", false)
	l.step(l.d.Stall, nil, "v: maintenance on a, no progress for 5m0s")
	l.kill("a")
	l.step(0, nil, "v: waiting: node b is not draining, no progress for 5m0s")
	l.asks = nil
	reports := 0
	err := Run(context.Background(), l.c, "b", time.Millisecond, func(Progress) {
		reports++
		l.asks = nil
		l.mark("b", false)
	})
	if status.Code(err) != codes.FailedPrecondition || reports != 1 || len(l.asks) != 0 {
		t.Fatalf("run after %d reports, asks %q: %v", reports, l.asks, err)
	}
}

// S18: a volume in use has the same clock as one under maintenance, which a replica going down
// starts again.
func TestDrainReportsNoProgress(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("used", 2, "a", "b")
	l.volume("v", 2, "a", "b")
	l.attach("used", "a")
	l.mark("b", true)
	began := l.now
	p := l.step(0, []string{"v a"}, "used: in use on a", "v: maintenance on a")
	if v := p.Volumes[0]; v.ID != "used" || v.State != InUse || v.Node != "a" || !v.Since.Equal(began) || v.NoProgress != 0 {
		t.Fatalf("state: %+v", v)
	}
	l.start("v", "a")
	l.step(l.d.Stall-1, nil, "used: in use on a", "v: maintenance on a")
	l.step(1, nil, "used: in use on a, no progress for 5m0s", "v: maintenance on a, no progress for 5m0s")
	completeChunk(l, "used", 0)
	p = l.step(90*time.Second, nil, "used: in use on a", "v: maintenance on a, no progress for 6m30s")
	if !p.Volumes[0].Since.Equal(l.now) || !p.Volumes[1].Since.Equal(began) {
		t.Fatalf("since: %+v", p.Volumes)
	}
	// A volume created again under the same name is another one.
	if _, err := l.c.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v"}); err != nil {
		t.Fatal(err)
	}
	l.step(time.Second, nil, "used: in use on a")
	if _, ok := l.d.volumes["v"]; ok {
		t.Fatal("a deleted volume is remembered")
	}
}

// The drain's line: the counts and reasons of #18, #13 and #78 first, as they were, then each volume.
func TestProgressLine(t *testing.T) {
	p := Progress{
		Remaining: 9, Moving: 2, Blocked: 1, Refused: 1,
		BlockedVolumes:   []BlockedVolume{{ID: "v3", Level: "zone", Policy: "strict", Why: "no eligible node", Chunks: 1}},
		Held:             []string{"volume v4: why"},
		Released:         5,
		PendingCreations: 3, Incoming: 4,
		Volumes: []VolumeState{
			{ID: "v1", State: InUse, Node: "a"},
			{ID: "v2", State: Maintenance, Node: "c", NoProgress: 6*time.Minute + 1500*time.Millisecond},
			{ID: "v3", State: Waiting, Why: "no destination (zone/strict)"},
		},
		Unavailable: []string{"v5"},
	}
	want := "9 chunk replicas left, 2 moving; 1 blocked (no destination): v3 (zone/strict, 1 chunks: no eligible node)" +
		"; 1 refused by the service, tried again; 1 waiting, first: volume v4: why; 5 releases on the node not yet deleted" +
		"; 3 pending creations; 4 incoming moves" +
		"; v1: in use on a; v2: maintenance on c, no progress for 6m1s; v3: waiting: no destination (zone/strict)" +
		"; unavailable volumes: [v5]"
	if p.String() != want {
		t.Fatalf("line %q\nwant %q", p, want)
	}
}

// S18: the drain completes, as CheckDrain says, once the client's target and the maintenance target
// have moved every replica.
func TestDrainCompletesWithVolumesNotHeld(t *testing.T) {
	l := newLab(t, "a", "b", "d")
	l.volume("used", 2, "a", "b")
	l.volume("v", 2, "a", "b")
	l.attach("used", "a")
	steps := 0
	err := Run(context.Background(), l.c, "b", time.Millisecond, func(p Progress) {
		switch steps++; steps {
		case 1:
			if want := []string{"used: in use on a", "v: maintenance on a"}; !slices.Equal(states(p), want) {
				t.Errorf("states %q", states(p))
			}
			completeMoves(t, l.c, "used")
			l.start("v", "a")
			completeMoves(t, l.c, "v")
			l.end("v", "a")
		case 2:
			if p.Remaining != 0 || len(p.Volumes) != 0 {
				t.Errorf("last step: %s", p)
			}
		}
	})
	if err != nil || steps != 2 || !slices.Equal(l.asks, []string{"v a"}) {
		t.Fatalf("run after %d steps, asks %q: %v", steps, l.asks, err)
	}
	for _, ch := range l.get("v").GetChunks() {
		if got := nodeNames(ch.GetReplicaRefs()); !slices.Equal(got, []string{"a", "d"}) {
			t.Fatalf("v is on %v", got)
		}
	}
	if l.get("v").GetMaintenance() {
		t.Fatal("the record is still a maintenance record")
	}
}
