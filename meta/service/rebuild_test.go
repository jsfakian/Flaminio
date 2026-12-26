package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/kv"
)

// rebuilder is an instance that also runs the rebuild, on the raw store.
func (l *observerLab) rebuilder(name string) (*observer, *observerKV) {
	o, k := l.instance(name)
	o.step = o.rebuildStep
	return o, k
}

// lostReplica is a volume v on a and b, held by nobody, with b failed and c free.
func (l *observerLab) lostReplica() {
	l.t.Helper()
	if _, err := create(l.s, "v", 1, 2, 1); err != nil {
		l.t.Fatal(err)
	}
	addNodes(l.t, l.s, "c")
	setStateNow(l.t, l.s, "b", actFail)
}

func (l *observerLab) volume() *metav1.Volume {
	l.t.Helper()
	r, err := l.s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "v"})
	if err != nil {
		l.t.Fatal(err)
	}
	return r.Volume
}

func rebuildBackends(t *testing.T, f func(*testing.T, *observerLab)) {
	backends(t, func(t *testing.T, store kv.KV) {
		l := &observerLab{t: t}
		if _, mem := store.(*kv.Mem); mem {
			start := time.Now()
			store = kv.NewMem(func() time.Time { return start.Add(l.at) })
		}
		l.on(store, "a", "b")
		f(t, l)
	})
}

// S2 to S4, S9, S12: a node that stops becomes missing, failed once the wait was credited, and its
// replicas get moves and a target to carry them out, with no administrator's call but the policy. An
// outage of the service in between fails nothing.
func TestRebuildEndToEnd(t *testing.T) {
	rebuildBackends(t, func(t *testing.T, l *observerLab) {
		if _, err := create(l.s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, l.s, "c")
		l.policy(60, true)
		log := captureLog(t)
		o, _ := l.rebuilder("one")
		l.run(o, 10, nil, "a", "b", "c")
		endLiveness(t, l.s, "b")
		l.run(o, 40, nil, "a", "c")
		wantState(t, l.s, "within the wait", "b", stateMissing)
		// No heartbeat is recorded for ten minutes.
		endLiveness(t, l.s, "a")
		endLiveness(t, l.s, "c")
		l.run(o, 600, nil)
		for _, n := range []string{"a", "b", "c"} {
			wantState(t, l.s, "in the outage", n, stateMissing)
		}
		if l.volume().Chunks[0].MovingFromRef != nil {
			t.Fatal("a move for a missing node")
		}
		took := l.run(o, 100, func() bool { return nodeOf(t, l.s, "b").State == stateFailed }, "a", "c")
		if n := wantState(t, l.s, "after the wait", "b", stateFailed); took < 15 || n.StateActor != "rebuild/one" || n.StateReason != "missing longer than 60 s" {
			t.Fatalf("after %d s: %v", took, n)
		}
		v := l.volume()
		if ch := v.Chunks[0]; ch.MovingFromRef.GetNode() != "b" || ch.MovingToRef.GetNode() != "c" || !v.Maintenance || v.Target != "a" {
			t.Fatalf("not moved: %v", v)
		}
		attached := 0
		for _, r := range log() {
			if r["msg"] == "maintenance attach" {
				attached++
				if r["caller"] != "rebuild/one" {
					t.Fatalf("audited as %v", r)
				}
			}
		}
		l.run(o, 60, nil, "a", "c")
		if n := messages(log(), "rebuild progress"); attached != 1 || n != 1 {
			t.Fatalf("%d attaches, %d reports logged", attached, n)
		}
	})
}

// S17: with the policy off nothing is asked, even for a node declared failed.
func TestRebuildAsksNothingWithThePolicyOff(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	l.lostReplica()
	o, _ := l.rebuilder("one")
	l.run(o, 60, nil, "a", "c")
	if v := l.volume(); v.Chunks[0].MovingFromRef != nil || v.Maintenance {
		t.Fatalf("asked: %v", v)
	}
	l.policy(600, true)
	o.passed()
	if v := l.volume(); v.Chunks[0].MovingFromRef == nil || !v.Maintenance {
		t.Fatalf("not asked: %v", v)
	}
}

// S12, S17: a takeover in the middle asks for one maintenance attach, and the first owner, which
// takes the ownership back, acts again.
func TestRebuildAcrossATakeover(t *testing.T) {
	rebuildBackends(t, func(t *testing.T, l *observerLab) {
		l.lostReplica()
		l.policy(600, true)
		one, _ := l.rebuilder("one")
		two, _ := l.rebuilder("two")
		takeOver := func(o, from *observer) {
			t.Helper()
			w := from.current()
			writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Delete: true})
			o.tick(context.Background())
			o.passed()
			from.passed() // not knowing yet
			from.tick(context.Background())
			if err := from.step(context.Background(), w, revOf(t, l.s, rebuildPolicyKey)); !errors.Is(err, rebuild.ErrOwnershipLost) {
				t.Fatalf("a step without the ownership: %v", err)
			}
			if !o.holds(o.current()) || from.current() != nil {
				t.Fatal("not taken")
			}
		}
		one.tick(context.Background())
		one.passed()
		v := l.volume()
		if !v.Maintenance || v.Chunks[0].MovingFromRef == nil {
			t.Fatalf("not asked: %v", v)
		}
		takeOver(two, one)
		takeOver(one, two)
		if now := l.volume(); now.Epoch != v.Epoch || now.Chunks[0].IsrVer != v.Chunks[0].IsrVer {
			t.Fatalf("asked again: %v, was %v", now, v)
		}
		addNodes(t, l.s, "d")
		if _, err := create(l.s, "w", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		on := l.on1("w")
		setStateNow(t, l.s, on, actFail)
		one.passed()
		if r, err := l.s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "w"}); err != nil || r.Volume.Chunks[0].MovingFromRef.GetNode() != on {
			t.Fatalf("one acts no more: %v %v", r, err)
		}
	})
}

// on1 is the node of a volume's only replica.
func (l *observerLab) on1(volume string) string {
	l.t.Helper()
	r, err := l.s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: volume})
	if err != nil {
		l.t.Fatal(err)
	}
	return chunkNodes(r.Volume.Chunks[0])[0]
}

// S17: a request of an instance that lost the ownership changes nothing: known to be lost it is not
// made, else its transaction is refused. One that another change refused is made again.
func TestRebuildRequestsNeedTheOwnership(t *testing.T) {
	for _, attach := range []bool{false, true} {
		for _, x := range []struct {
			name    string
			change  func(*testing.T, *observerLab)
			applied bool
		}{
			{"held", func(*testing.T, *observerLab) {}, true},
			{"past the bound", func(_ *testing.T, l *observerLab) { l.at += 4 * time.Second }, false},
			{"taken by another", func(t *testing.T, l *observerLab) {
				writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Value: []byte("another's"), TTL: observerTTL})
			}, false},
			{"another compare lost", func(t *testing.T, l *observerLab) {
				e, _, err := l.store.Get(context.Background(), volumeKey("v"))
				if err != nil {
					t.Fatal(err)
				}
				writeTestOps(t, l.store, kv.Op{Key: e.Key, Value: e.Value})
			}, true},
		} {
			name := "move, " + x.name
			if attach {
				name = "attach, " + x.name
			}
			t.Run(name, func(t *testing.T) {
				rebuildBackends(t, func(t *testing.T, l *observerLab) {
					l.lostReplica()
					o, k := l.instance("one")
					o.tick(context.Background())
					p := &rebuildPort{o: o, w: o.current()}
					before := l.volume()
					raced := false
					k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
						e, ok, err := call()
						if !raced && key == replicaGateKey("v") { // the last read of both
							raced = true
							x.change(t, l)
						}
						return e, ok, err
					}
					k.bounded = k.get
					ctx := context.Background()
					var applied bool
					var err error
					if attach {
						var r *metav1.AttachMaintenanceResponse
						r, err = p.AttachMaintenance(rebuild.WithLostNodes(ctx, []string{"b"}), &metav1.AttachMaintenanceRequest{Volume: "v", Node: "a"})
						applied = r.GetApplied()
					} else {
						ch := before.Chunks[0]
						var r *metav1.MoveReplicaResponse
						r, err = p.MoveReplica(ctx, &metav1.MoveReplicaRequest{
							Volume: "v", FirstEpoch: before.FirstEpoch, ExpectedVer: ch.IsrVer,
							FromRef: &metav1.ReplicaRef{Node: "b", DeviceUuid: testStoreUUID("b")}, ToRef: &metav1.ReplicaRef{Node: "c", DeviceUuid: testStoreUUID("c")},
							ExpectedStoreGeneration: 1, Operation: bytes16(7),
						})
						applied = r.GetApplied()
					}
					if !raced || applied != x.applied || errors.Is(err, rebuild.ErrOwnershipLost) == x.applied || (err == nil) != x.applied {
						t.Fatalf("raced %v, applied %v, %v", raced, applied, err)
					}
					after := l.volume()
					if changed := after.Maintenance || after.Chunks[0].MovingFromRef != nil; changed != x.applied {
						t.Fatalf("changed %v: %v", changed, after)
					}
					if x.applied {
						return
					}
					k.reads = map[string]int{}
					if _, err := p.ListNodes(ctx, &metav1.ListNodesRequest{}); !errors.Is(err, rebuild.ErrOwnershipLost) || len(k.reads) != 0 {
						t.Fatalf("a call after it: %v, %v", err, k.reads)
					}
					if _, err := p.ReadIdentityVolumePage(ctx, &metav1.ReadIdentityVolumePageRequest{Volume: "v", Limit: 1}); !errors.Is(err, rebuild.ErrOwnershipLost) || len(k.reads) != 0 {
						t.Fatalf("a page after it: %v, %v", err, k.reads)
					}
				})
			})
		}
	}
}

// The service's own goroutines, from a node that stops to its replica's move.
func TestStartRebuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestService(t, kv.NewMem(nil), Options{})
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, s, "c")
		if _, err := s.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{WaitSeconds: 20, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		s.StartRebuild(context.Background(), "one")
		s.StartRebuild(context.Background(), "again")
		for range 20 {
			time.Sleep(3 * time.Second)
			for _, n := range []string{"a", "c"} {
				if err := beat(s, n); err != nil {
					t.Fatal(err)
				}
			}
		}
		s.StopRebuild()
		s.StopRebuild()
		if n := wantState(t, s, "after a minute", "b", stateFailed); n.StateActor != "rebuild/one" {
			t.Fatal(n)
		}
		r, err := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "v"})
		if err != nil || r.Volume.Chunks[0].MovingToRef.GetNode() != "c" {
			t.Fatalf("%v %v", r, err)
		}
		e, _, err := s.kv.Get(context.Background(), rebuildObserverKey)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		if now, ok, _ := s.kv.Get(context.Background(), rebuildObserverKey); ok {
			t.Fatalf("still an owner once stopped: %v, was %v", now, e)
		}
	})
}

// S17: turning the policy off, or admitting the node, stops the step that is running: no more moves
// and no attach. The ownership stays.
func TestRebuildStopsWithinAStep(t *testing.T) {
	off := func(_ *testing.T, l *observerLab) { l.policy(600, false) }
	admit := func(t *testing.T, l *observerLab) { setStateNow(t, l.s, "b", actAdmit) }
	state := func(t *testing.T, l *observerLab) { // the record alone, which no other compare sees
		writeTestOps(t, l.store, kv.Op{Key: nodeStateKey("b"), Delete: true})
	}
	attach := volumeKey("v") // no move writes the header
	for _, x := range []struct {
		name   string
		chunks uint64
		under  string // the change comes under the first transaction on such a key, else after the first move
		change func(*testing.T, *observerLab)
		moves  int
	}{
		{"the policy off after the first move", 20, "", off, 1},
		{"admitted after the first move", 20, "", admit, 1},
		{"the policy off after the only move", 1, "", off, 1},
		{"admitted after the only move", 1, "", admit, 1},
		{"the policy off under the first move", 20, chunksPrefix, off, 0},
		{"admitted under the first move", 20, chunksPrefix, admit, 0},
		{"the state alone under the first move", 20, chunksPrefix, state, 0},
		{"the policy off under the attach", 1, attach, off, 1},
		{"admitted under the attach", 1, attach, admit, 1},
	} {
		t.Run(x.name, func(t *testing.T) {
			rebuildBackends(t, func(t *testing.T, l *observerLab) {
				if _, err := create(l.s, "v", x.chunks, 2, 1); err != nil {
					t.Fatal(err)
				}
				addNodes(t, l.s, "c")
				setStateNow(t, l.s, "b", actFail)
				l.policy(600, true)
				log := captureLog(t)
				o, k := l.rebuilder("one")
				o.tick(context.Background())
				changed := false
				k.txn = func(ops []kv.Op, call func() (int64, bool, error)) (int64, bool, error) {
					if changed || !slices.ContainsFunc(ops, func(op kv.Op) bool { return strings.HasPrefix(op.Key, cmp.Or(x.under, chunksPrefix)) }) {
						return call()
					}
					changed = true
					if x.under != "" {
						x.change(t, l)
						return call()
					}
					rev, ok, err := call()
					if err != nil || !ok {
						t.Fatalf("the first move: %v %v", ok, err)
					}
					x.change(t, l)
					return rev, ok, err
				}
				asked := func() (moves int, attached bool) {
					v := l.volume()
					for _, ch := range v.Chunks {
						if ch.MovingFromRef != nil {
							moves++
						}
					}
					return moves, v.Maintenance
				}
				w := o.current()
				for range 2 { // the pass that is stopped, and one that finds it so
					o.passed()
					if moves, attached := asked(); !changed || moves != x.moves || attached {
						t.Fatalf("%d moves, attached %v", moves, attached)
					}
				}
				if !o.holds(w) || messages(log(), "rebuild observer") != 0 || messages(log(), "rebuild step ended: the next pass reads again") != 1 {
					t.Fatalf("held %v, log %v", o.holds(w), log())
				}
				if nodeOf(t, l.s, "b").State != stateFailed {
					setStateNow(t, l.s, "b", actFail)
				}
				l.policy(600, true)
				o.passed()
				if moves, attached := asked(); moves != int(x.chunks) || !attached {
					t.Fatalf("on again: %d moves, attached %v", moves, attached)
				}
			})
		})
	}
}

// S12: one of the volume's nodes still failed is enough for its attach, which compares that one.
func TestRebuildAttachWhileANodeIsFailed(t *testing.T) {
	for _, admitted := range []string{"b", "c"} {
		rebuildBackends(t, func(t *testing.T, l *observerLab) {
			addNodes(t, l.s, "c")
			if _, err := create(l.s, "v", 1, 3, 1); err != nil {
				t.Fatal(err)
			}
			addNodes(t, l.s, "d")
			setStateNow(t, l.s, "b", actFail)
			setStateNow(t, l.s, "c", actFail)
			l.policy(600, true)
			o, k := l.rebuilder("one")
			o.tick(context.Background())
			k.txn = func(ops []kv.Op, call func() (int64, bool, error)) (int64, bool, error) {
				if slices.ContainsFunc(ops, func(op kv.Op) bool { return op.Key == volumeKey("v") }) {
					k.txn = nil
					setStateNow(t, l.s, admitted, actAdmit)
				}
				return call()
			}
			o.passed()
			if v := l.volume(); k.txn != nil || !v.Maintenance || v.Chunks[0].MovingFromRef.GetNode() != "b" {
				t.Fatalf("%s admitted: %v", admitted, v)
			}
		})
	}
}

// countKV counts the reads.
type countKV struct {
	kv.KV
	reads int
}

func (k *countKV) Get(ctx context.Context, key string) (kv.Entry, bool, error) {
	k.reads++
	return k.KV.Get(ctx, key)
}

func (k *countKV) GetBounded(ctx context.Context, key string, maxBytes int) (kv.Entry, bool, error) {
	k.reads++
	return k.KV.GetBounded(ctx, key, maxBytes)
}

func (k *countKV) List(ctx context.Context, prefix string) ([]kv.Entry, error) {
	k.reads++
	return k.KV.List(ctx, prefix)
}

func (k *countKV) ReadSet(ctx context.Context, keys []string) ([]kv.ReadResult, error) {
	k.reads++
	return k.KV.ReadSet(ctx, keys)
}

// The reads that each further volume costs a pass do not depend on the number of nodes.
func TestRebuildReadsPerVolume(t *testing.T) {
	reads := func(nodes, volumes int) int {
		l := newObserverLab(t, "a", "b")
		for i := range volumes {
			if _, err := create(l.s, fmt.Sprintf("v%02d", i), 1, 2, 1); err != nil {
				t.Fatal(err)
			}
		}
		for i := range nodes {
			addNodes(t, l.s, fmt.Sprintf("n%02d", i))
		}
		setStateNow(t, l.s, "b", actFail)
		l.policy(600, true)
		k := &countKV{KV: l.store}
		o := newObserver(New(k, Options{}), "one")
		o.now, o.step = func() time.Duration { return l.at }, o.rebuildStep
		o.tick(context.Background())
		k.reads = 0
		o.passed()
		for i := range volumes {
			r, err := l.s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: fmt.Sprintf("v%02d", i)})
			if err != nil || !r.Volume.Maintenance {
				t.Fatalf("not attached: %v %v", r, err)
			}
		}
		return k.reads
	}
	few, many := reads(2, 12)-reads(2, 2), reads(40, 12)-reads(40, 2)
	if few != many {
		t.Fatalf("10 more volumes cost %d reads with 4 nodes, %d with 42", few, many)
	}
}

// A volume that is read by pages is rebuilt too, by the service that owns the rebuild.
func TestRebuildOfAPagedVolume(t *testing.T) {
	rebuildBackends(t, func(t *testing.T, l *observerLab) {
		legacy := testStoreUUID("incarnation")
		pagedVolume(t, l.s, "p", legacy)
		addNodes(t, l.s, "c")
		setStateNow(t, l.s, "b", actFail)
		l.policy(60, true)
		o, _ := l.rebuilder("one")
		moved := func() bool {
			h, _, err := l.s.readIdentityHeader(bg, "p")
			if err != nil {
				t.Fatal(err)
			}
			return h.Maintenance() && h.Target == "a"
		}
		l.run(o, 30, moved, "a", "c")
		if !moved() {
			t.Fatal("no maintenance attach")
		}
		v, err := relocate.ReadVolume(bg, pagedReader{l.s}, "p")
		if err != nil || len(v.Chunks) != pagedChunks {
			t.Fatalf("%d chunks, %v", len(v.GetChunks()), err)
		}
		for i, ch := range v.Chunks {
			if ch.MovingFromRef.GetNode() != "b" || ch.MovingToRef.GetNode() != "c" {
				t.Fatalf("chunk %d: %v", i, ch)
			}
		}
	})
}

// pagedReader is the service as a client reads it.
type pagedReader struct{ s *Service }

func (r pagedReader) GetVolume(ctx context.Context, q *metav1.GetVolumeRequest, _ ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	return r.s.GetVolume(ctx, q)
}

func (r pagedReader) ReadIdentityVolumePage(ctx context.Context, q *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	return r.s.ReadIdentityVolumePage(ctx, q)
}
