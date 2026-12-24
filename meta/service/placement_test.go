package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/drain"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// Failure domains of volumes and their moves (docs/issues/18).

func zoneRack(zone, rack string) map[string]string {
	return map[string]string{domain.LabelZone: zone, domain.LabelRack: rack}
}

func labelOf(level string) string {
	if level == "rack" {
		return domain.LabelRack
	}
	return domain.LabelZone
}

// addLabelled registers a live node with a store and labels.
func addLabelled(t *testing.T, s *Service, id string, labels map[string]string) {
	t.Helper()
	if err := registerStore(context.Background(), s, id, id+":7410", labels); err != nil {
		t.Fatal(err)
	}
	heartbeatStore(t, s, id)
}

func relabel(s *Service, id string, labels map[string]string) error {
	_, err := s.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: id, Labels: labels}})
	return err
}

// writeNode replaces a node's record behind the service's back, which merges labels and cannot
// remove one: raw nil deletes it.
func writeNode(t *testing.T, s *Service, id string, raw []byte) {
	t.Helper()
	writeTestOps(t, s.kv, kv.Op{Key: nodeKey(id), Value: raw, Delete: raw == nil})
}

func createIn(t *testing.T, s *Service, id, level, policy string, chunks uint64, replicas uint32) *metav1.Volume {
	t.Helper()
	r, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{
		Id: id, SizeBytes: chunks * mib, ChunkBytes: mib, Replicas: replicas, MinIsr: 1,
		FailureDomain: level, FailureDomainPolicy: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	earnInitialChunks(t, s, id)
	return r.GetVolume()
}

func getVolume(t *testing.T, s *Service, id string) *metav1.Volume {
	t.Helper()
	g, err := s.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	return g.GetVolume()
}

// finishMove does what the target would: adds the destination, joins it, drops the source.
func finishMove(t *testing.T, s *Service, id string, chunk int) {
	t.Helper()
	v := getVolume(t, s, id)
	ch := v.GetChunks()[chunk]
	from, to := ch.GetMovingFromRef().GetNode(), ch.GetMovingToRef().GetNode()
	if from == "" {
		t.Fatalf("%s chunk %d: no move to finish", id, chunk)
	}
	without := func(nodes []string) []string {
		return slices.DeleteFunc(slices.Clone(nodes), func(n string) bool { return n == from })
	}
	added, joined := append(chunkNodes(ch), to), append(chunkISR(ch), to)
	add := isrChange(uint32(chunk), ch.GetIsrVer(), chunkISR(ch)...)
	add.ChangeReplicas, add.NewReplicaRefs = true, refsOfNodes(added...)
	drop := isrChange(uint32(chunk), ch.GetIsrVer()+2, without(joined)...)
	drop.ChangeReplicas, drop.NewReplicaRefs = true, refsOfNodes(without(added)...)
	for i, step := range []*metav1.IsrChange{add, isrChange(uint32(chunk), ch.GetIsrVer()+1, joined...), drop} {
		step.ExpectedMoveOperation = ch.GetMoveOperation()
		r, err := s.ChangeIsr(context.Background(), &metav1.ChangeIsrRequest{Volume: id, Epoch: v.GetEpoch(), Changes: []*metav1.IsrChange{step}})
		if err != nil || !r.GetApplied() {
			t.Fatalf("%s chunk %d step %d: %v %v", id, chunk, i, r, err)
		}
	}
}

// refusedMove checks that the move is refused with the message, and records nothing.
func refusedMove(t *testing.T, s *Service, volume, from, to, reason string) {
	t.Helper()
	_, err := moveChunk(context.Background(), s, volume, 0, from, to)
	want := fmt.Sprintf("failure domain collision: volume %q chunk 0: %s", volume, reason)
	if code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
		t.Fatalf("move %s to %s: %v\nwant %s", from, to, err, want)
	}
	if ch := getVolume(t, s, volume).GetChunks()[0]; ch.GetMovingToRef() != nil {
		t.Fatalf("a refused move is recorded: %v", ch)
	}
}

func acceptedMove(t *testing.T, s *Service, volume, from, to string) {
	t.Helper()
	if r, err := moveChunk(context.Background(), s, volume, 0, from, to); err != nil || !r.GetApplied() {
		t.Fatalf("move %s to %s: %v %v", from, to, r, err)
	}
}

// S1, S2: every answer with a volume says what its creation asked for, defaults included, not the
// level a bestEffort placement fell back to.
func TestVolumeReportsItsFailureDomain(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		// One zone, two racks: zone/bestEffort is placed at rack.
		addLabelled(t, s, "a", zoneRack("z", "r1"))
		addLabelled(t, s, "b", zoneRack("z", "r2"))
		for i, x := range [][4]string{
			{"", "", "node", "strict"}, {"rack", "strict", "rack", "strict"},
			{"zone", "bestEffort", "zone", "bestEffort"}, {"node", "bestEffort", "node", "bestEffort"},
		} {
			id := fmt.Sprintf("v%d", i)
			check := func(op string, v *metav1.Volume) {
				t.Helper()
				if v.GetFailureDomain() != x[2] || v.GetFailureDomainPolicy() != x[3] {
					t.Fatalf("%s of %q/%q: %q/%q", op, x[0], x[1], v.GetFailureDomain(), v.GetFailureDomainPolicy())
				}
			}
			check("create", createIn(t, s, id, x[0], x[1], 1, 2))
			check("get", getVolume(t, s, id))
			a, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: id, Node: "a"})
			if err != nil {
				t.Fatal(err)
			}
			check("attach", a.GetVolume())
			check("get after the attach", getVolume(t, s, id))
		}
	})
}

// S1: the claim, the header's first write, has the words already.
func TestClaimRecordsTheFailureDomain(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := newTestService(t, store, Options{})
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		store.txnKey = volumeKey("v")
		ran := false
		hook := func() {
			ran = true
			e, ok, err := store.Get(context.Background(), volumeKey("v"))
			if err != nil || !ok {
				t.Errorf("claim: %v %v", ok, err)
				return
			}
			h, err := domain.DecodeIdentityHeader(e.Value)
			if err != nil || !h.Creating || h.FailureDomain != "zone" || h.FailureDomainPolicy != "strict" {
				t.Errorf("claim %s: %v", e.Value, err)
			}
		}
		store.hook.Store(&hook)
		createIn(t, s, "v", "zone", "", 1, 2)
		if !ran {
			t.Fatal("no claim seen")
		}
	})
}

// rewriteHeader changes a stored header behind the service's back.
func rewriteHeader(t *testing.T, s *Service, id string, change func(*domain.IdentityHeader)) {
	t.Helper()
	h, _, err := s.readIdentityHeader(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	change(&h)
	b, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: volumeKey(id), Value: b})
}

// S3, S4: a header from before the record reads as node, strict, whatever its creation identity
// says, moves as before, and never gets the record.
func TestVolumeWithoutARecordedFailureDomain(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		createIn(t, s, "v", "zone", "strict", 1, 2)
		rewriteHeader(t, s, "v", func(h *domain.IdentityHeader) { h.FailureDomain, h.FailureDomainPolicy = "", "" })
		addLabelled(t, s, "c", zoneRack("z1", "r1"))
		bare := func(when string) {
			t.Helper()
			if v := getVolume(t, s, "v"); v.GetFailureDomain() != "node" || v.GetFailureDomainPolicy() != "strict" {
				t.Fatalf("%s: %q/%q", when, v.GetFailureDomain(), v.GetFailureDomainPolicy())
			}
			e, _, err := s.kv.Get(context.Background(), volumeKey("v"))
			var fields map[string]json.RawMessage
			if err != nil || json.Unmarshal(e.Value, &fields) != nil {
				t.Fatal(err)
			}
			if _, ok := fields["failure_domain"]; ok {
				t.Fatalf("%s: the record was added: %s", when, e.Value)
			}
		}
		bare("stored")
		acceptedMove(t, s, "v", "b", "c") // into a's zone
		finishMove(t, s, "v", 0)
		if _, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "v", Node: "a"}); err != nil {
			t.Fatal(err)
		}
		bare("after a move and an attach")
	})
}

// S5–S7 per level: what a strict volume's move is refused for, with the exact message, and that
// bestEffort, the source's own domain and level node are accepted.
func TestMoveKeepsTheFailureDomain(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		// a and b hold every replica: c and d come after, d in b's zone and rack.
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "b", zoneRack("z2\"\n", "r2\"\n"))
		for _, level := range []string{"node", "rack", "zone"} {
			for _, policy := range []string{"strict", "bestEffort"} {
				createIn(t, s, level+"-"+policy, level, policy, 1, 2)
			}
		}
		addLabelled(t, s, "d", zoneRack("z2\"\n", "r2\"\n"))
		addLabelled(t, s, "bare", nil)
		addLabelled(t, s, "empty", zoneRack("", ""))
		for _, level := range []string{"rack", "zone"} {
			strict := level + "-strict"
			refusedMove(t, s, strict, "a", "d", fmt.Sprintf(`destination "d" shares %s "%s2\"\n" with replica "b"`, level, level[:1]))
			for _, to := range []string{"bare", "empty"} {
				refusedMove(t, s, strict, "a", to, fmt.Sprintf(`destination %q has no %s label`, to, level))
			}
			acceptedMove(t, s, strict, "b", "d") // the source's own domain
			acceptedMove(t, s, level+"-bestEffort", "a", "d")
		}
		acceptedMove(t, s, "node-strict", "a", "d")
		acceptedMove(t, s, "node-bestEffort", "a", "bare")
	})
}

// S5: under strict, no replica joins a staying one whose node lost its label or its record, though
// that replica itself may leave.
func TestMoveBesideAnUnknownReplica(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		addLabelled(t, s, "c", zoneRack("z3", "r3"))
		record := func(labels map[string]string) []byte {
			b, err := json.Marshal(nodeRecord{Address: "b:7410", Labels: labels})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		for _, level := range []string{"rack", "zone"} {
			for i, lose := range []func(){
				func() {
					if err := relabel(s, "b", map[string]string{labelOf(level): ""}); err != nil {
						t.Fatal(err)
					}
				},
				func() { writeNode(t, s, "b", record(nil)) },
				func() { writeNode(t, s, "b", nil) },
				func() { writeNode(t, s, "b", []byte("{")) },
			} {
				id := fmt.Sprintf("%s%d", level, i)
				strict, loose := "s-"+id, "l-"+id
				// c is draining at creation: every replica goes to a and b.
				drainNode(t, s, "c", true)
				createIn(t, s, strict, level, "strict", 1, 2)
				createIn(t, s, loose, level, "bestEffort", 1, 2)
				createIn(t, s, "out-"+id, level, "strict", 1, 2)
				drainNode(t, s, "c", false)
				lose()
				// moveChunk lists the nodes, which an unparsable record fails: ask directly.
				move := func(volume, from string) (*metav1.MoveReplicaResponse, error) {
					v := getVolume(t, s, volume)
					return s.MoveReplica(context.Background(), &metav1.MoveReplicaRequest{
						Volume: volume, FirstEpoch: v.GetFirstEpoch(), ExpectedVer: v.GetChunks()[0].GetIsrVer(),
						FromRef: refsOfNodes(from)[0], ToRef: refsOfNodes("c")[0], ExpectedStoreGeneration: 1,
						Operation: []byte("0123456789abcdef"),
					})
				}
				want := fmt.Sprintf(`failure domain collision: volume %q chunk 0: replica "b" has no %s label`, strict, level)
				if _, err := move(strict, "a"); code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
					t.Fatalf("%s: %v\nwant %s", id, err, want)
				}
				for volume, from := range map[string]string{loose: "a", "out-" + id: "b"} {
					if r, err := move(volume, from); err != nil || !r.GetApplied() {
						t.Fatalf("%s from %s: %v %v", volume, from, r, err)
					}
				}
				writeNode(t, s, "b", record(zoneRack("z2", "r2")))
			}
		}
	})
}

func drainNode(t *testing.T, s *Service, node string, draining bool) {
	t.Helper()
	if _, err := s.DrainNode(context.Background(), &metav1.DrainNodeRequest{Node: node, Draining: draining}); err != nil {
		t.Fatal(err)
	}
}

// S5, S7: a chunk of one replica goes anywhere, a chunk that already collides moves where it adds
// none, a stored word the service does not know records nothing, and today's refusals come first.
func TestMoveRuleAsksNoMore(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		createIn(t, s, "one", "zone", "strict", 1, 1)
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		addLabelled(t, s, "c", zoneRack("z3", "r3"))
		createIn(t, s, "three", "zone", "strict", 1, 3)
		createIn(t, s, "odd", "zone", "strict", 1, 2)
		addLabelled(t, s, "bare", nil)
		addLabelled(t, s, "d", zoneRack("z4", "r4"))
		addLabelled(t, s, "e", zoneRack("z1", "r5"))
		acceptedMove(t, s, "one", "a", "bare")

		// b joins a's zone after placement: c may still leave, but not into z1.
		if err := relabel(s, "b", zoneRack("z1", "r2")); err != nil {
			t.Fatal(err)
		}
		refusedMove(t, s, "three", "c", "e", `destination "e" shares zone "z1" with replica "a"`)
		acceptedMove(t, s, "three", "c", "d")

		v := getVolume(t, s, "odd").GetChunks()[0]
		from := chunkNodes(v)[0]
		// Not applied, as before the rule: from holds no replica; the destination holds one.
		for _, x := range [][2]string{{"d", "e"}, {from, chunkNodes(v)[1]}} {
			if r, err := moveChunk(context.Background(), s, "odd", 0, x[0], x[1]); err != nil || r.GetApplied() {
				t.Fatalf("move %v: %v %v", x, r, err)
			}
		}
		drainNode(t, s, "e", true)
		if _, err := moveChunk(context.Background(), s, "odd", 0, from, "e"); code(err) != codes.FailedPrecondition ||
			status.Convert(err).Message() != `destination "e" is draining` {
			t.Fatalf("draining destination: %v", err)
		}
		// The drain tells a destination's own refusal by its first word.
		_, err := s.MoveReplica(context.Background(), &metav1.MoveReplicaRequest{
			Volume: "odd", FirstEpoch: getVolume(t, s, "odd").GetFirstEpoch(), ExpectedVer: v.GetIsrVer(),
			FromRef: refsOfNodes(from)[0], ToRef: refsOfNodes("d")[0], ExpectedStoreGeneration: 99, Operation: bytes16(1),
		})
		if code(err) != codes.FailedPrecondition || !strings.HasPrefix(status.Convert(err).Message(), domain.DestinationRefusal) {
			t.Fatalf("a destination whose store changed: %v", err)
		}
		for _, words := range [][2]string{{"region", "strict"}, {"zone", "loose"}} {
			rewriteHeader(t, s, "odd", func(h *domain.IdentityHeader) { h.FailureDomain, h.FailureDomainPolicy = words[0], words[1] })
			_, err := moveChunk(context.Background(), s, "odd", 0, from, "d")
			if want := fmt.Sprintf(`volume "odd": recorded failure domain %q, policy %q`, words[0], words[1]); code(err) != codes.Internal || status.Convert(err).Message() != want {
				t.Fatalf("%v: %v", words, err)
			}
			if v := getVolume(t, s, "odd"); v.GetFailureDomain() != words[0] || v.GetFailureDomainPolicy() != words[1] || v.GetChunks()[0].GetMovingToRef() != nil {
				t.Fatalf("%v reported as %v", words, v)
			}
			if _, err := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "odd", Node: "a"}); err != nil {
				t.Fatalf("attach with %v: %v", words, err)
			}
		}
	})
}

// S8: the move is recorded only if the labels it was decided on are still current.
func TestMoveRacesALabelChange(t *testing.T) {
	for _, x := range []struct {
		name   string
		change func(s *Service) error
		reason string // empty: the move applies
	}{
		{"the staying replica takes the destination's zone", func(s *Service) error { return relabel(s, "b", zoneRack("z3", "r2")) },
			`destination "c" shares zone "z3" with replica "b"`},
		{"the destination takes the staying replica's zone", func(s *Service) error { return relabel(s, "c", zoneRack("z2", "r3")) },
			`destination "c" shares zone "z2" with replica "b"`},
		{"the destination loses its zone", func(s *Service) error { return relabel(s, "c", zoneRack("", "r3")) },
			`destination "c" has no zone label`},
		{"an address only", func(s *Service) error { return register(context.Background(), s, "b", "b:9999", nil) }, ""},
		// No placement gate advance: the compare of the record itself must catch it.
		{"the staying replica's record alone", func(s *Service) error {
			b, _ := json.Marshal(nodeRecord{Address: "b:7410", Labels: zoneRack("z3", "r2")})
			_, err := s.kv.Txn(context.Background(), nil, []kv.Op{{Key: nodeKey("b"), Value: b}})
			return err
		}, `destination "c" shares zone "z3" with replica "b"`},
		{"the destination's record alone", func(s *Service) error {
			b, _ := json.Marshal(nodeRecord{Address: "c:7410", Labels: zoneRack("z2", "r3")})
			_, err := s.kv.Txn(context.Background(), nil, []kv.Op{{Key: nodeKey("c"), Value: b}})
			return err
		}, `destination "c" shares zone "z2" with replica "b"`},
	} {
		t.Run(x.name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				s := newTestService(t, store, Options{})
				addLabelled(t, s, "a", zoneRack("z1", "r1"))
				addLabelled(t, s, "b", zoneRack("z2", "r2"))
				createIn(t, s, "v", "zone", "strict", 1, 2)
				addLabelled(t, s, "c", zoneRack("z3", "r3"))
				store.key = nodeKey("b")
				ran := false
				hook := func() {
					ran = true
					if err := x.change(s); err != nil {
						t.Error(err)
					}
				}
				store.hook.Store(&hook)
				if x.reason == "" {
					acceptedMove(t, s, "v", "a", "c")
				} else {
					refusedMove(t, s, "v", "a", "c", x.reason)
				}
				if !ran {
					t.Fatal("the move did not read the staying replica's record")
				}
			})
		})
	}
}

// The widest move, of a 5-replica volume, stays within a transaction's limits, and compares every
// node record it read.
func TestMoveCompares(t *testing.T) {
	store := &scheduledKV{KV: kv.NewMem(nil)}
	s := newTestService(t, store, Options{})
	for i := range 6 {
		addLabelled(t, s, fmt.Sprintf("n%d", i), zoneRack(fmt.Sprintf("z%d", i), "r"))
		if i == 4 {
			createIn(t, s, "v", "zone", "strict", 1, 5)
		}
	}
	var cmps []kv.Cmp
	var ops []kv.Op
	store.txnRev = func(ctx context.Context, c []kv.Cmp, o []kv.Op) (int64, bool, error) {
		cmps, ops = c, o
		return store.KV.TxnRev(ctx, c, o)
	}
	acceptedMove(t, s, "v", "n0", "n5")
	if len(cmps) != 11 || len(ops) != 3 || len(cmps) > kv.MaxTxnOps {
		t.Fatalf("%d compares, %d operations", len(cmps), len(ops))
	}
	for i := 1; i <= 5; i++ {
		if key := nodeKey(fmt.Sprintf("n%d", i)); !slices.ContainsFunc(cmps, func(c kv.Cmp) bool { return c.Key == key && c.Rev != 0 }) {
			t.Fatalf("%s is not compared", key)
		}
	}
}

// S9: a recorded move completes though its destination joined a staying replica's zone since.
func TestRecordedMoveCompletesAfterARelabel(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		createIn(t, s, "v", "zone", "strict", 1, 2)
		addLabelled(t, s, "c", zoneRack("z3", "r3"))
		acceptedMove(t, s, "v", "b", "c")
		if err := relabel(s, "c", zoneRack("z1", "r3")); err != nil {
			t.Fatal(err)
		}
		finishMove(t, s, "v", 0)
		if got := chunkNodes(getVolume(t, s, "v").GetChunks()[0]); !slices.Equal(got, []string{"a", "c"}) {
			t.Fatalf("replicas %v", got)
		}
	})
}

// S5, creation: under strict at rack or zone, a node registered with an address only gets no
// replica until it is labelled; only a refusal that labels would cure counts such nodes.
func TestCreateLeavesOutUnlabelledNodes(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		addLabelled(t, s, "a", zoneRack("z1", "r1"))
		addLabelled(t, s, "bare", nil)
		for i, level := range []string{"zone", "rack"} {
			req := &metav1.CreateVolumeRequest{Id: fmt.Sprintf("short%d", i), SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1, FailureDomain: level}
			_, err := s.CreateVolume(context.Background(), req)
			if code(err) != codes.FailedPrecondition || !strings.HasSuffix(err.Error(), "; 1 nodes without a "+level+" label left out") {
				t.Fatalf("one labelled %s: %v", level, err)
			}
			req.Replicas = 3
			if _, err := s.CreateVolume(context.Background(), req); code(err) != codes.FailedPrecondition || strings.Contains(err.Error(), "left out") {
				t.Fatalf("3 replicas on 2 nodes at %s: %v", level, err)
			}
		}
		addLabelled(t, s, "b", zoneRack("z2", "r2"))
		on := func(v *metav1.Volume, node string) (n int) {
			for _, c := range v.GetChunks() {
				if slices.Contains(chunkNodes(c), node) {
					n++
				}
			}
			return n
		}
		if v := createIn(t, s, "v1", "zone", "strict", 4, 2); on(v, "bare") != 0 {
			t.Fatalf("replicas on the unlabelled node: %v", v.GetChunks())
		}
		if v := createIn(t, s, "one", "zone", "strict", 1, 1); on(v, "bare") != 1 {
			t.Fatalf("one replica is not on the least loaded node: %v", v.GetChunks())
		}
		if v := createIn(t, s, "loose", "zone", "bestEffort", 1, 2); on(v, "bare") != 1 {
			t.Fatalf("bestEffort left the unlabelled node out: %v", v.GetChunks())
		}
		if err := relabel(s, "bare", zoneRack("z3", "r3")); err != nil {
			t.Fatal(err)
		}
		if v := createIn(t, s, "v2", "zone", "strict", 4, 2); on(v, "bare") == 0 {
			t.Fatalf("no replica on the node once labelled: %v", v.GetChunks())
		}
	})
}

// world is a service with labelled nodes and strict volumes, for the invariant's test.
type world struct {
	t       *testing.T
	s       *Service
	c       metav1.MetadataServiceClient
	rng     *rand.Rand
	nodes   []string
	labels  map[string]map[string]string // node, label key: current value
	cleared map[[2]string]string         // node, label key: former value
	volumes []string
	level   map[string]string // volume: rack or zone
}

func newWorld(t *testing.T, seed uint64) *world {
	s := newTestService(t, kv.NewMem(nil), Options{TTL: time.Hour})
	srv := grpc.NewServer()
	metav1.RegisterMetadataServiceServer(srv, s)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	w := &world{t: t, s: s, c: metav1.NewMetadataServiceClient(conn), rng: rand.New(rand.NewPCG(seed, 18)),
		labels: map[string]map[string]string{}, cleared: map[[2]string]string{}, level: map[string]string{}}
	// Three nodes in distinct zones and racks: the first volume always has replicas + 1 domains.
	for i := range 4 + w.rng.IntN(5) {
		zone, rack := i, i
		if i >= 3 {
			zone, rack = w.rng.IntN(6)-1, w.rng.IntN(7)-1
		}
		l := map[string]string{}
		if zone >= 0 {
			l[domain.LabelZone] = fmt.Sprintf("z%d", zone)
		}
		if rack >= 0 {
			l[domain.LabelRack] = fmt.Sprintf("r%d", rack)
		}
		id := fmt.Sprintf("n%d", i)
		w.nodes, w.labels[id] = append(w.nodes, id), l
		addLabelled(t, s, id, l)
	}
	w.create(2)
	for range w.rng.IntN(4) {
		w.create(uint32(2 + w.rng.IntN(2)))
	}
	if len(w.volumes) == 0 {
		t.Fatal("the topology admitted no volume")
	}
	for _, id := range w.volumes {
		for i, c := range getVolume(t, s, id).GetChunks() {
			for _, n := range chunkNodes(c) {
				if w.labels[n][labelOf(w.level[id])] == "" {
					t.Fatalf("%s chunk %d placed on %s, without a %s", id, i, n, w.level[id])
				}
			}
		}
	}
	return w
}

// create adds a strict volume at a random level, if its level has a labelled domain to spare.
func (w *world) create(replicas uint32) {
	level := []string{"rack", "zone"}[w.rng.IntN(2)]
	domains := map[string]bool{}
	for _, n := range w.nodes {
		if l := w.labels[n][labelOf(level)]; l != "" {
			domains[l] = true
		}
	}
	if len(domains) < int(replicas)+1 {
		return
	}
	id := fmt.Sprintf("v%d", len(w.volumes))
	createIn(w.t, w.s, id, level, "strict", uint64(1+w.rng.IntN(3)), replicas)
	w.volumes, w.level[id] = append(w.volumes, id), level
}

func (w *world) setLabel(node, key, value string) {
	w.t.Helper()
	if err := relabel(w.s, node, map[string]string{key: value}); err != nil {
		w.t.Fatal(err)
	}
	w.labels[node][key] = value
}

// clear empties a node's label at the volume's level.
func (w *world) clear(volume, node string) {
	w.t.Helper()
	key := labelOf(w.level[volume])
	if v := w.labels[node][key]; v != "" {
		w.cleared[[2]string{node, key}] = v
		w.setLabel(node, key, "")
	}
}

// beside says how a move breaks the invariant, on the current labels: a node unknown at the
// volume's level, or a shared domain. Written apart from domain.Strict on purpose.
func (w *world) beside(volume string, staying []string, to string) string {
	if len(staying) == 0 {
		return ""
	}
	key := labelOf(w.level[volume])
	seen := map[string]string{}
	for _, n := range append(slices.Clone(staying), to) {
		if w.labels[n][key] == "" {
			return "to, or beside, " + n + ", without a label"
		}
	}
	for _, n := range staying {
		seen[w.labels[n][key]] = n
	}
	if n := seen[w.labels[to][key]]; n != "" {
		return "into the domain of " + n
	}
	return ""
}

// check returns what breaks the invariant: a recorded move, or two labelled replicas of a chunk in
// one domain. It then finishes the moves.
func (w *world) check() string {
	w.t.Helper()
	for _, id := range w.volumes {
		for i, c := range getVolume(w.t, w.s, id).GetChunks() {
			if from, to := c.GetMovingFromRef().GetNode(), c.GetMovingToRef().GetNode(); to != "" {
				staying := slices.DeleteFunc(chunkNodes(c), func(n string) bool { return n == from })
				if why := w.beside(id, staying, to); why != "" {
					return fmt.Sprintf("%s chunk %d moves from %s to %s: %s", id, i, from, to, why)
				}
				finishMove(w.t, w.s, id, i)
			}
			// The nodes' sweeps: without them a chunk stops moving after two moves.
			if w.rng.IntN(4) != 0 {
				w.sweep(id, i)
			}
		}
		for i, c := range getVolume(w.t, w.s, id).GetChunks() {
			seen := map[string]string{}
			for _, n := range chunkNodes(c) {
				l := w.labels[n][labelOf(w.level[id])]
				if l != "" && seen[l] != "" {
					return fmt.Sprintf("%s chunk %d: %s and %s are both in %s", id, i, seen[l], n, l)
				}
				seen[l] = n
			}
		}
	}
	return ""
}

func (w *world) sweep(volume string, chunk int) {
	w.t.Helper()
	key := chunkKey(volume, uint32(chunk))
	e, ok, err := w.s.kv.Get(context.Background(), key)
	if err != nil || !ok {
		w.t.Fatalf("chunk: %v %v", ok, err)
	}
	c, err := domain.DecodeIdentityChunk(e.Value, 5)
	if err != nil {
		w.t.Fatal(err)
	}
	if len(c.ReleasedRefs) == 0 {
		return
	}
	c.ReleasedRefs = nil
	b, err := domain.EncodeIdentityChunk(c)
	if err != nil {
		w.t.Fatal(err)
	}
	writeTestOps(w.t, w.s.kv, kv.Op{Key: key, Value: b})
}

// forced clears the label of a replica of the first volume's chunk 0, and asks for its other
// replica to move to a labelled node outside the chunk.
func (w *world) forced() (lost string, applied bool, err error) {
	id := w.volumes[0]
	nodes := chunkNodes(getVolume(w.t, w.s, id).GetChunks()[0])
	if len(nodes) != 2 {
		w.t.Fatalf("chunk 0 of %s is on %v", id, nodes)
	}
	i := slices.IndexFunc(w.nodes[:3], func(n string) bool { return !slices.Contains(nodes, n) })
	w.clear(id, nodes[0])
	r, err := moveChunk(context.Background(), w.s, id, 0, nodes[1], w.nodes[i])
	return nodes[0], r.GetApplied(), err
}

func (w *world) step() {
	id := w.volumes[w.rng.IntN(len(w.volumes))]
	chunks := getVolume(w.t, w.s, id).GetChunks()
	chunk := w.rng.IntN(len(chunks))
	replicas := chunkNodes(chunks[chunk])
	switch w.rng.IntN(4) {
	case 0: // a move by hand
		from, to := replicas[w.rng.IntN(len(replicas))], w.nodes[w.rng.IntN(len(w.nodes))]
		staying := slices.DeleteFunc(slices.Clone(replicas), func(n string) bool { return n == from })
		_, err := moveChunk(context.Background(), w.s, id, uint32(chunk), from, to)
		if err != nil && (!strings.HasPrefix(status.Convert(err).Message(), domain.ErrCollision.Error()+": ") || w.beside(id, staying, to) == "") {
			w.t.Fatalf("%s chunk %d on %v, %s to %s: %v", id, chunk, replicas, from, to, err)
		}
	case 1:
		node := w.nodes[w.rng.IntN(len(w.nodes))]
		drainNode(w.t, w.s, node, true)
		p, err := drain.Step(context.Background(), w.c, node)
		if err != nil {
			w.t.Fatal(err)
		}
		// Nothing changes the labels meanwhile: the drain proposes only what the service allows.
		if p.Refused != 0 {
			w.t.Fatalf("drain of %s: %s", node, p)
		}
		drainNode(w.t, w.s, node, false)
	case 2:
		w.clear(id, replicas[w.rng.IntN(len(replicas))])
	case 3:
		if len(w.cleared) == 0 {
			return
		}
		keys := slices.SortedFunc(maps.Keys(w.cleared), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
		k := keys[w.rng.IntN(len(keys))]
		w.setLabel(k[0], k[1], w.cleared[k])
		delete(w.cleared, k)
	}
}

// The invariant: no move of a strict volume puts two of a chunk's replicas in one domain, or a
// replica beside or on a node without a label. Without the check, or with one that forgets the
// staying replicas, it fails on every seed.
func TestStrictInvariant(t *testing.T) {
	for seed := uint64(1); seed <= 64; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			w := newWorld(t, seed)
			lost, _, err := w.forced()
			if msg := status.Convert(err).Message(); code(err) != codes.FailedPrecondition ||
				!strings.HasPrefix(msg, domain.ErrCollision.Error()+": ") || !strings.Contains(msg, fmt.Sprintf("replica %q", lost)) {
				t.Fatalf("a move beside %s, without a label: %v", lost, err)
			}
			for i := range 40 {
				if broken := w.check(); broken != "" {
					t.Fatalf("before step %d: %s", i, broken)
				}
				w.step()
			}
			if broken := w.check(); broken != "" {
				t.Fatal(broken)
			}

			for name, inject := range map[string]func(*Service){
				"skipCollisionCheck": func(s *Service) { s.skipCollisionCheck = true },
				"skipStayingCheck":   func(s *Service) { s.skipStayingCheck = true },
			} {
				w := newWorld(t, seed)
				inject(w.s)
				lost, applied, err := w.forced()
				if err != nil || !applied {
					t.Fatalf("%s: %v %v", name, applied, err)
				}
				if broken := w.check(); !strings.Contains(broken, "beside, "+lost) {
					t.Fatalf("%s is not caught: %q", name, broken)
				}
			}
		})
	}
}
