package rebuild_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/meta/domain"
)

func anyMove(*metav1.MoveReplicaRequest) bool         { return true }
func anyAttach(*metav1.AttachMaintenanceRequest) bool { return true }

// S9: only replicas on failed nodes are moved; without a failed node only the nodes are listed.
func TestRebuildAsksForFailedNodesOnly(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 2, "a", "b")
	l.volume("w", 1, "a", "c")
	l.attach("v", "a")
	l.attach("w", "a")
	l.miss("b")
	if rep := l.step(0); l.calls != 1 || len(rep.Nodes) != 0 {
		t.Fatalf("%d calls, %+v", l.calls, rep)
	}
	l.declare("b")
	rep := l.step(0, "v/0 b>d", "v/1 b>c")
	if n := rep.Nodes[0]; n.Node != "b" || n.LostReplicas != 2 || n.MovesPending != 2 || n.Reprotected || len(n.Blocked) != 0 ||
		!slices.Equal(n.LostByRedundancy, []rebuild.RedundancyCount{{Redundancy: 1, Replicas: 2}}) {
		t.Fatalf("%+v", n)
	}
	l.step(time.Hour) // the moves are pending: none is replaced
	l.complete("v")
	if n := l.step(time.Second).Nodes[0]; !n.Reprotected || n.LostReplicas != 0 || n.MovesPending != 0 {
		t.Fatalf("%+v", n)
	}
	if n := l.logged("rebuild requested a move"); n != 2 {
		t.Fatalf("%d moves logged", n)
	}
}

// S9: a drain mark on the failed node, left by a stopped drain or by its forgetting, changes nothing.
func TestRebuildOfADrainingNode(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "a", "b")
	l.volume("w", 1, "a", "c")
	l.attach("v", "a")
	l.attach("w", "a")
	l.mark("b", true)
	l.fail("b")
	l.fail("c")
	l.setState("c", metav1.NodeStateAction_NODE_STATE_ACTION_FORGET)
	l.step(0, "v/0 b>d", "w/0 c>d")
}

// S10: moves, then attaches, over all volumes by redundancy, then volume, chunk and source.
func TestRebuildOrder(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d", "e", "f")
	l.volume("v1", 3, "a", "b", "c")
	l.volume("v2", 2, "a", "b", "c")
	l.volume("v3", 1, "a", "b", "c")
	l.place("v1", 1, []string{"a", "b", "c"}, []string{"a", "b"}) // 1 left active
	l.place("v2", 1, []string{"a", "b", "c"}, []string{"c", "b"}) // 1
	l.place("v3", 0, []string{"a", "b", "c"}, []string{"b"})      // 0
	l.declare("b")                                                // alive, so that v3 is above its minimum
	l.kill("e")
	l.kill("f")
	rep := l.step(0, "v3/0 b>d", "v1/1 b>d", "v2/1 b>d", "v1/0 b>d", "v1/2 b>d", "v2/0 b>d", "v3 @a", "v1 @a", "v2 @a")
	if got, want := rep.Nodes[0].LostByRedundancy, []rebuild.RedundancyCount{{Redundancy: 0, Replicas: 1}, {Redundancy: 1, Replicas: 2}, {Redundancy: 2, Replicas: 3}}; !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}

	// Two sources of one chunk: the first by name moves, the other waits for that move. A missing
	// node is no redundancy, though it is in sync.
	l = newLab(t, "a", "b", "c", "d", "e")
	l.volume("v1", 1, "a", "c")
	l.volume("v2", 1, "b", "c", "d")
	l.attach("v1", "a")
	l.attach("v2", "d")
	l.declare("c")
	l.declare("b")
	l.miss("d")
	rep = l.step(0, "v2/0 b>e", "v1/0 c>e")
	if b, c := rep.Nodes[0], rep.Nodes[1]; b.MovesPending != 1 || c.MovesPending != 1 || c.LostReplicas != 2 {
		t.Fatalf("%+v", rep)
	}
	l.complete("v2")
	l.step(0, "v2/0 c>a")
}

// S11: a drain's choice, among the active nodes: under strict and bestEffort, neither a failed, a
// missing, an unreadable, a draining nor a releasing one, nor a witness; the least loaded first.
func TestRebuildDestination(t *testing.T) {
	l := newLab(t)
	for n, z := range map[string]string{"a": "1", "b": "2", "same": "1", "x": "3", "y": "4"} {
		l.node(n, zone(z))
	}
	l.volumeOf("strict", "zone", "strict", 1, 1, "a", "b")
	l.volumeOf("best", "zone", "bestEffort", 1, 1, "a", "b")
	l.volume("load", 3, "x")
	l.attach("strict", "a")
	l.attach("best", "a")
	l.fail("b")
	l.step(0, "best/0 b>y", "strict/0 b>y")

	for name, unfit := range map[string]func(*lab){
		"failed":     func(l *lab) { l.declare("0") },
		"unreadable": func(l *lab) { l.put(keys+"node-state/0", []byte("{")) },
		"draining":   func(l *lab) { l.mark("0", true) },
		"dead":       func(l *lab) { l.kill("0") },
		"releasing":  func(l *lab) { l.release("v", 0, "0") },
		"missing": func(l *lab) {
			l.miss("0")
			l.put(keys+"alive/0", []byte("1"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, "0", "a", "b", "d")
			l.volume("v", 1, "a", "b")
			l.attach("v", "a")
			unfit(l)
			l.declare("b")
			l.step(0, "v/0 b>d")
		})
	}
	// bestEffort falls back: only a's zone is left.
	l = newLab(t)
	l.node("a", zone("1"))
	l.node("b", zone("2"))
	l.volumeOf("v", "zone", "bestEffort", 1, 1, "a", "b")
	l.attach("v", "a")
	l.node("same", zone("1"))
	l.fail("b")
	l.step(0, "v/0 b>same")
}

// S15: each reason. The blocked volume is m; v, after it, still gets its move.
func TestRebuildBlocked(t *testing.T) {
	const minimum = "1 of 2 in-sync replicas on live nodes, the minimum is 2"
	for _, x := range []struct {
		name string
		do   func(l *lab)
		asks []string
		want string
	}{
		{"no eligible node", func(l *lab) { l.volume("m", 1, "a", "b", "c", "d"); l.attach("m", "a") },
			[]string{"v/0 b>c"}, "b no_destination m[0]: no eligible node"},
		{"strict", func(l *lab) {
			l.volumeOf("m", "zone", "strict", 1, 1, "a", "b")
			l.attach("m", "a")
			l.node("a", zone(""))
		},
			[]string{"v/0 b>c"}, `b no_destination m[0]: replica "a" has no zone label`},
		{"unknown words", func(l *lab) {
			l.volumeOf("m", "zone", "strict", 1, 1, "a", "b")
			l.attach("m", "a")
			l.header("m", `"zone"`, `"row"`)
		}, []string{"v/0 b>c"}, "b no_destination m[0]: failure domain or policy not known to the rebuild"},
		{"at the bound", func(l *lab) { l.volume("m", 1, "a", "b"); l.attach("m", "a"); l.release("m", 0, "c", "gone") },
			[]string{"v/0 b>c"}, "b releases m[0]: holding 2 releases of chunk 0"},
		{"only releasing nodes", func(l *lab) { l.volume("m", 1, "a", "b", "d"); l.attach("m", "a"); l.release("m", 0, "c") },
			[]string{"v/0 b>c"}, "b releases m[0]: only nodes releasing it are left"},
		{"target on the failed node", func(l *lab) { l.volume("m", 1, "a", "b"); l.attach("m", "b") },
			[]string{"m/0 b>c", "v/0 b>d"}, `b no_target m[0]: the target's node "b" is not alive`},
		{"destination missing", func(l *lab) { l.volume("m", 1, "a", "b"); l.attach("m", "a"); l.moveTo("m", 0, "b", "c"); l.miss("c") },
			[]string{"v/0 b>d"}, `b destination_lost m[0]: destination "c" is missing`},
		{"minimum, held", func(l *lab) { l.volumeOf("m", "node", "strict", 2, 1, "a", "b"); l.attach("m", "a") },
			[]string{"m/0 b>c", "v/0 b>d"}, "b isr_minimum m[0]: " + minimum},
		{"minimum, not held", func(l *lab) { l.volumeOf("m", "node", "strict", 2, 1, "a", "b") },
			[]string{"v/0 b>c"}, "b isr_minimum m[0]: " + minimum},
		{"minimum, not held, asked before", func(l *lab) { l.volumeOf("m", "node", "strict", 2, 1, "a", "b"); l.moveTo("m", 0, "b", "d") },
			[]string{"v/0 b>c"}, "b isr_minimum m[0]: " + minimum},
		{"one replica, not held", func(l *lab) { l.volume("m", 1, "b") },
			[]string{"v/0 b>c"}, "b isr_minimum m[0]: 0 of 1 in-sync replicas on live nodes, the minimum is 1"},
		{"no maintenance node", func(l *lab) {
			l.volume("m", 1, "a", "b")
			l.moveTo("m", 0, "b", "c")
			l.mark("a", true)
			l.mark("c", true)
		}, []string{"v/0 b>d"}, "b no_maintenance_node m[0]: no eligible node"},
	} {
		t.Run(x.name, func(t *testing.T) {
			l := newLab(t)
			for _, n := range []string{"a", "b", "c", "d"} {
				l.node(n, zone(n))
			}
			l.volume("v", 1, "a", "b")
			l.attach("v", "a")
			x.do(l)
			l.fail("b")
			for range 2 {
				l.wantBlocked(l.step(0, x.asks...), x.want)
				l.wantBlocked(l.status(), x.want)
				x.asks = nil
			}
			if n := l.logged("rebuild blocked"); n != 1 {
				t.Fatalf("logged %d times", n)
			}
		})
	}
	// Nothing asked yet: Status gives what the records show.
	l := newLab(t, "a", "b", "c")
	l.volume("v", 1, "a", "b")
	l.volume("w", 1, "a", "b", "c")
	l.fail("b")
	l.wantBlocked(l.status(), "b no_destination w[0]: no eligible node")
}

// S15, S16: a move to a failed node is reported under it too, and keeps it from being re-protected.
func TestRebuildReportsAMoveToAFailedNode(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "a", "b")
	l.moveTo("v", 0, "b", "c")
	l.fail("c")
	rep := l.step(0)
	l.wantBlocked(rep, `c destination_lost v[0]: destination "c" has failed`)
	if n := rep.Nodes[0]; n.Reprotected || n.LostReplicas != 0 || n.MovesToNode != 1 {
		t.Fatalf("%+v", n)
	}
	l.fail("b")
	l.wantBlocked(l.step(0), `b destination_lost v[0]: destination "c" has failed`, `c destination_lost v[0]: destination "c" has failed`)
}

// The copy that a move brought to a node, and that alone is in sync, is counted when the node fails: the
// guide has that count checked before the disk is formatted.
func TestRebuildReportsTheOnlyCopyOnADestination(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 1, "a", "b")
	l.moveTo("v", 0, "b", "c")
	l.place("v", 0, []string{"a", "b", "c"}, []string{"c"})
	l.fail("c")
	n := l.step(0).Nodes[0]
	if n.Reprotected || n.LostReplicas != 1 || n.MovesToNode != 1 || !slices.Equal(n.LostByRedundancy, []rebuild.RedundancyCount{{Redundancy: 0, Replicas: 1}}) {
		t.Fatalf("%+v", n)
	}
}

// S12: one move no new target could end keeps the volume from a maintenance attach, and its other
// chunks wait for that reason; other volumes get theirs. A chunk without a move does not.
func TestRebuildAsksNoTargetThatCannotEnd(t *testing.T) {
	for name, want := range map[string]string{
		"minimum":     "b isr_minimum v[0 1]: 1 of 2 in-sync replicas on live nodes, the minimum is 2",
		"destination": `b destination_lost v[0 1]: destination "e" is missing`,
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, "a", "b", "c", "d", "e")
			l.volumeOf("v", "node", "strict", 2, 2, "a", "b", "c")
			l.volume("w", 1, "a", "b")
			if name == "minimum" {
				l.place("v", 0, []string{"a", "b", "c"}, []string{"a", "b"})
				l.moveTo("v", 0, "b", "d")
				l.kill("e")
			} else {
				l.moveTo("v", 0, "b", "e")
				l.miss("e")
			}
			l.fail("b")
			l.wantBlocked(l.step(0, "w/0 b>d", "v/1 b>d", "w @a"), want)
			l.wantBlocked(l.status(), want)
		})
	}
	l := newLab(t, "a", "b", "c", "d")
	l.volumeOf("v", "node", "strict", 2, 2, "a", "b", "c")
	l.place("v", 0, []string{"a", "b", "c"}, []string{"a", "b"})
	l.fail("b")
	l.wantBlocked(l.step(0, "v/1 b>d", "v @a"), "b isr_minimum v[0]: 1 of 2 in-sync replicas on live nodes, the minimum is 2")
}

// S11: a collision blocks the chunk alone, for the back-off; its destination stays.
func TestRebuildCollision(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	l.volume("v", 2, "a", "b")
	l.attach("v", "a")
	l.fail("b")
	l.before = on(func(q *metav1.MoveReplicaRequest) bool { return q.GetChunk() == 0 },
		status.Error(codes.FailedPrecondition, domain.ErrCollision.Error()+": faked"))
	want := "b no_destination v[0]: failure domain collision: faked"
	l.wantBlocked(l.step(0, "v/0 b>c", "v/1 b>c"), want)
	l.before = pass
	l.wantBlocked(l.step(l.r.Backoff-1), want)
	l.wantBlocked(l.step(1, "v/0 b>c"))
}

// S11, against the service: the destination's labels change after the listing.
func TestRebuildRefusedByTheService(t *testing.T) {
	l := newLab(t)
	for _, n := range []string{"a", "b", "c"} {
		l.node(n, zone(n))
	}
	l.volumeOf("v", "zone", "strict", 1, 1, "a", "b")
	l.attach("v", "a")
	l.fail("b")
	l.before = func(req any) error {
		if _, ok := req.(*metav1.MoveReplicaRequest); ok {
			l.node("c", zone("a"))
		}
		return nil
	}
	l.wantBlocked(l.step(0, "v/0 b>c"), `b no_destination v[0]: failure domain collision: volume "v" chunk 0: destination "c" shares zone "a" with replica "a"`)
}

// S11: a refusal that concerns the destination takes it out of the pass for every chunk, and the
// next one is chosen, with no back-off.
func TestRebuildSkipsARefusedDestination(t *testing.T) {
	refuse := func(l *lab, f func()) {
		done := false
		l.before = func(req any) error {
			if _, ok := req.(*metav1.MoveReplicaRequest); ok && !done {
				done = true
				f()
			}
			return nil
		}
	}
	for name, spoil := range map[string]func(*lab){
		"full":       func(l *lab) { l.room("c", 1) },
		"unreported": func(l *lab) { l.room("c", 0) },
		"failed":     func(l *lab) { refuse(l, func() { l.declare("c") }) },
		"draining":   func(l *lab) { refuse(l, func() { l.mark("c", true) }) },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, "a", "b", "c", "d")
			l.volume("v", 2, "a", "b")
			l.volume("w", 1, "a", "b")
			l.attach("v", "a")
			l.attach("w", "a")
			spoil(l)
			l.fail("b")
			l.wantBlocked(l.step(0, "v/0 b>c", "v/0 b>d", "v/1 b>d", "w/0 b>d"))
		})
	}
}

// S11, S15: with every candidate refused, the chunks are blocked with the last refusal and not
// asked again before the back-off ends.
func TestRebuildEveryDestinationRefused(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 2, "a", "b")
	l.attach("v", "a")
	l.fail("b")
	l.before = func(req any) error {
		if q, ok := req.(*metav1.MoveReplicaRequest); ok {
			return status.Error(codes.ResourceExhausted, "node "+q.GetToRef().GetNode()+" has no room")
		}
		return nil
	}
	want := "b no_destination v[0 1]: node d has no room"
	l.wantBlocked(l.step(0, "v/0 b>c", "v/0 b>d"), want)
	l.wantBlocked(l.step(l.r.Backoff-1), want)
	l.wantBlocked(l.step(1, "v/0 b>c", "v/0 b>d"), want)
	l.before = pass
	l.wantBlocked(l.step(l.r.Backoff, "v/0 b>c", "v/1 b>d"))
	if n := l.logged("rebuild blocked"); n != 2 {
		t.Fatalf("logged %d times", n)
	}
	// With no candidate from the start, there is no back-off: the first pass with one asks.
	l = newLab(t, "a", "b")
	l.volume("v", 1, "a", "b")
	l.attach("v", "a")
	l.fail("b")
	l.step(0)
	l.node("c", nil)
	l.step(0, "v/0 b>c")
}

// S11, S15: a chunk left with nodes that release it once the service refused another candidate backs
// off as well, whichever chunk that candidate was refused for.
func TestRebuildRefusedThenReleasing(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d")
	l.volume("v", 2, "a", "b")
	l.attach("v", "a")
	for i := range 2 {
		l.release("v", i, "d")
	}
	l.fail("b")
	l.before = on(anyMove, status.Error(codes.ResourceExhausted, "node c has no room"))
	want := "b releases v[0 1]: only nodes releasing it are left; refused: c: node c has no room"
	l.wantBlocked(l.step(0, "v/0 b>c"), want)
	l.wantBlocked(l.step(l.r.Backoff-1), want)
	l.before = pass
	l.wantBlocked(l.step(1, "v/0 b>c", "v/1 b>c"))
}

// Settled 8: another failed precondition concerns the volume: its chunk is blocked with the message,
// and the destination stays.
func TestRebuildVolumeRefused(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	for _, v := range []string{"v", "w"} {
		l.volume(v, 1, "a", "b")
		l.attach(v, "a")
	}
	l.fail("b")
	gate := keys + "replica-gate/v"
	e, _, err := l.store.Get(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	l.put(gate, nil)
	l.wantBlocked(l.step(0, "v/0 b>c", "w/0 b>c"), "b no_destination v[0]: replica gate missing")
	l.put(gate, e.Value)
	l.step(l.r.Backoff - 1)
	l.wantBlocked(l.step(1, "v/0 b>c"))
}

// S11: a chunk that changed since the pass read it. A release waits for the back-off; a move
// recorded meanwhile, or a new version, only for the next pass.
func TestRebuildChunkChangedMeanwhile(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(l *lab)
		want  []string
		again []string
	}{
		{"released", func(l *lab) { l.release("v", 0, "c") }, []string{"b releases v[0]: node c releases chunk 0"}, nil},
		{"bound", func(l *lab) { l.release("v", 0, "x", "y") }, []string{"b releases v[0]: holding 2 releases of chunk 0"}, nil},
		{"moving", func(l *lab) { l.moveTo("v", 0, "b", "d") }, nil, nil},
		{"version", func(l *lab) { l.place("v", 0, []string{"a", "b"}, []string{"a"}) }, nil, []string{"v/0 b>c"}},
	} {
		t.Run(x.name, func(t *testing.T) {
			l := newLab(t, "a", "b", "c", "d")
			l.volume("v", 1, "a", "b")
			l.attach("v", "a")
			l.fail("b")
			l.before = func(req any) error {
				if _, ok := req.(*metav1.MoveReplicaRequest); ok {
					x.do(l)
				}
				return nil
			}
			l.wantBlocked(l.step(0, "v/0 b>c"), x.want...)
			l.before = pass
			l.wantBlocked(l.step(time.Second, x.again...), x.want...)
		})
	}
	// An older service gives no reason.
	l := newLab(t, "a", "b", "c")
	l.volume("v", 1, "a", "b")
	l.attach("v", "a")
	l.fail("b")
	r := rebuild.New(silent{&port{l, "one"}})
	l.wantBlocked(l.stepOf(r, 0))
	l.wantBlocked(l.step(0, "v/0 b>c"))
}

type silent struct{ *port }

func (silent) MoveReplica(context.Context, *metav1.MoveReplicaRequest, ...grpc.CallOption) (*metav1.MoveReplicaResponse, error) {
	return &metav1.MoveReplicaResponse{}, nil
}

// Volumes that vanish or cannot be read, at each point of a pass, do not stop the others.
func TestRebuildVolumeGoneOrUnreadable(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.FailedPrecondition, codes.DataLoss} {
		for at, asks := range map[string][]string{
			"listed":   {"w/0 b>c", "w @a"},
			"moving":   {"v/0 b>c", "w/0 b>c", "w @a"},
			"attached": {"v/0 b>c", "w/0 b>c", "w @a"},
		} {
			t.Run(code.String()+" "+at, func(t *testing.T) {
				l := newLab(t, "a", "b", "c")
				l.volume("v", 1, "a", "b")
				l.volume("w", 1, "a", "b")
				l.fail("b")
				reads, moved := 0, false
				l.before = func(req any) error {
					switch q := req.(type) {
					case *metav1.GetVolumeRequest:
						if q.GetId() != "v" {
							return nil
						}
						if reads++; at == "listed" || at == "moving" && moved || at == "attached" && reads == 2 {
							return status.Error(code, "volume v")
						}
					case *metav1.MoveReplicaRequest:
						if at == "moving" && q.GetVolume() == "v" {
							moved = true
							return status.Error(codes.NotFound, "volume v")
						}
					}
					return nil
				}
				rep := l.step(0, asks...)
				if (len(rep.UnavailableVolumes) == 1) != (code != codes.NotFound) || rep.Nodes[0].LostReplicas != 1 {
					t.Fatalf("%+v", rep)
				}
				l.complete("w")
				if at == "listed" {
					if n := l.step(0).Nodes[0]; n.Reprotected != (code == codes.NotFound) {
						t.Fatalf("%+v", n)
					}
				}
			})
		}
	}
	// The destination is gone, not the volume: the next volume goes on.
	l := newLab(t, "a", "b", "c")
	for _, v := range []string{"v", "w"} {
		l.volume(v, 2, "a", "b")
		l.attach(v, "a")
	}
	l.fail("b")
	l.before = on(func(q *metav1.MoveReplicaRequest) bool { return q.GetVolume() == "v" }, status.Error(codes.NotFound, "node c"))
	l.step(0, "v/0 b>c", "w/0 b>c", "w/1 b>c")
	// Any other error ends the step.
	l.before = on(anyMove, status.Error(codes.Unavailable, "etcd"))
	l.asks = nil
	if _, err := l.r.Step(context.Background()); status.Code(err) != codes.Unavailable || !slices.Equal(l.asks, []string{"v/0 b>c"}) {
		t.Fatal(err, l.asks)
	}
}

// S17: an ownership lost, at each call of a step: nothing more is asked, then or later, until a new
// acquisition.
func TestRebuildOwnershipLost(t *testing.T) {
	for n := 1; ; n++ {
		l := newLab(t, "a", "b", "c")
		for _, v := range []string{"v", "w"} {
			l.volume(v, 1, "a", "b")
		}
		l.paged("w")
		l.fail("b")
		l.calls = 0
		l.before = func(any) error {
			if l.calls == n {
				l.owner = "two"
			}
			return nil
		}
		_, err := l.r.Step(context.Background())
		if l.calls < n {
			if err != nil || n < 9 {
				t.Fatalf("%d calls: %v", l.calls, err)
			}
			return
		}
		if !errors.Is(err, rebuild.ErrOwnershipLost) || l.calls != n {
			t.Fatalf("lost at call %d: %v after %d", n, err, l.calls)
		}
		l.owner, l.before = "one", pass
		if _, err := l.r.Step(context.Background()); !errors.Is(err, rebuild.ErrOwnershipLost) || l.calls != n {
			t.Fatalf("a step without the ownership: %v, %d calls", err, l.calls-n)
		}
		l.r.Reset()
		if _, err := l.r.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{"v", "w"} {
			if v := l.get(v); !v.GetMaintenance() || v.GetChunks()[0].GetMovingFromRef() == nil {
				t.Fatalf("not asked after the new acquisition: %v", v)
			}
		}
	}
}

// S17: an answer lost after the request was carried out ends the step; the next pass finds the move
// or the attach in the records, and asks it no more.
func TestRebuildLostAnswers(t *testing.T) {
	for name, after := range map[string]func(any) error{
		"move":   on(anyMove, status.Error(codes.Unavailable, "lost")),
		"attach": on(anyAttach, status.Error(codes.Unavailable, "lost")),
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, "a", "b", "c")
			l.volume("v", 1, "a", "b")
			l.fail("b")
			l.after = after
			if _, err := l.r.Step(context.Background()); status.Code(err) != codes.Unavailable {
				t.Fatal(err)
			}
			l.after = pass
			l.r = l.rebuilder("one") // a restart
			if name == "move" {
				l.step(0, "v @a")
			} else {
				l.step(0)
			}
		})
	}
}

// S16: the report's names are the command's output.
func TestReportJSON(t *testing.T) {
	l := newLab(t, "a", "b")
	l.volume("v", 1, "a", "b")
	l.fail("b")
	b, err := json.Marshal(l.status())
	want := `{"nodes":[{"node":"b","reprotected":false,"lost_replicas":1,"lost_by_redundancy":[{"redundancy":1,"replicas":1}],` +
		`"moves_pending":0,"moves_to_node":0,"blocked":[{"reason":"no_destination","chunks":1,"volumes":[{"volume":"v","detail":"no eligible node","chunks":[0]}]}]}],"unavailable_volumes":[]}`
	if err != nil || string(b) != want {
		t.Fatalf("%s %v\nwant %s", b, err, want)
	}
	l.setState("b", metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT)
	if b, err := json.Marshal(l.status()); err != nil || string(b) != `{"nodes":[],"unavailable_volumes":[]}` {
		t.Fatalf("%s %v", b, err)
	}
}

// S17: a call that says the step is out of date ends it there; the next step goes on.
func TestRebuildStale(t *testing.T) {
	for n := 1; ; n++ {
		l := newLab(t, "a", "b", "c")
		l.volume("v", 2, "a", "b")
		l.fail("b")
		l.calls = 0
		l.before = func(any) error {
			if l.calls == n {
				return fmt.Errorf("%w: %w", rebuild.ErrStale, status.Error(codes.FailedPrecondition, "destination compare"))
			}
			return nil
		}
		_, err := l.r.Step(context.Background())
		if l.calls < n {
			if err != nil || n < 7 {
				t.Fatalf("%d calls: %v", l.calls, err)
			}
			return
		}
		if !errors.Is(err, rebuild.ErrStale) || l.calls != n {
			t.Fatalf("stale at call %d: %v after %d", n, err, l.calls)
		}
		l.before = pass
		if _, err := l.r.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		if v := l.get("v"); !v.GetMaintenance() || v.GetChunks()[0].GetMovingFromRef() == nil || v.GetChunks()[1].GetMovingFromRef() == nil {
			t.Fatalf("not asked by the next step: %v", v)
		}
	}
}

// An attach names the failed nodes that its volume lost replicas on: the service refuses it once none
// of them is failed.
func TestRebuildAttachNamesTheLostNodes(t *testing.T) {
	l := newLab(t, "a", "b", "c", "d", "e")
	l.volume("v", 2, "a", "b", "c")
	l.volume("w", 1, "a", "b")
	l.volume("x", 1, "a", "d")
	for _, n := range []string{"b", "c", "e"} {
		l.declare(n)
	}
	l.step(0, "v/0 b>d", "v/1 b>d", "w/0 b>d", "v @a", "w @a")
	if want := map[string][]string{"v": {"b", "c"}, "w": {"b"}}; !reflect.DeepEqual(l.lost, want) {
		t.Fatalf("%v, want %v", l.lost, want)
	}
}

// A failed node is rebuilt by its state, whatever its labels say.
func TestRebuildOfALabelledNode(t *testing.T) {
	l := newLab(t, "a", "b", "c")
	l.volume("v", 1, "a", "b")
	l.put(domain.NodeRecordKey("b"), []byte(`{"address":"b:1","labels":{"flaminio.io/witness":"true"}}`))
	l.fail("b")
	if rep := l.step(0, "v/0 b>c", "v @a"); len(rep.Nodes) != 1 || rep.Nodes[0].LostReplicas != 1 {
		t.Fatalf("%+v", rep)
	}
}
