package service

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

const (
	actFail   = metav1.NodeStateAction_NODE_STATE_ACTION_FAIL
	actAdmit  = metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT
	actForget = metav1.NodeStateAction_NODE_STATE_ACTION_FORGET

	stateNone    = metav1.NodeState_NODE_STATE_UNSPECIFIED
	stateActive  = metav1.NodeState_NODE_STATE_ACTIVE
	stateMissing = metav1.NodeState_NODE_STATE_MISSING
	stateFailed  = metav1.NodeState_NODE_STATE_FAILED
)

func setState(s *Service, node string, action metav1.NodeStateAction, revision uint64) (*metav1.SetNodeStateResponse, error) {
	return s.SetNodeState(adminContext(), &metav1.SetNodeStateRequest{Node: node, Action: action, ExpectedStateRevision: revision, Reason: "by hand"})
}

// setStateNow makes the transition from the node's present state.
func setStateNow(t *testing.T, s *Service, node string, action metav1.NodeStateAction) *metav1.Node {
	t.Helper()
	r, err := setState(s, node, action, nodeOf(t, s, node).StateRevision)
	if err != nil {
		t.Fatal(err)
	}
	return r.Node
}

// recordMissing and recordTimeout are the transitions of the observer, which saw no liveness.
func recordMissing(t *testing.T, s *Service, node string) transitionResult {
	t.Helper()
	return observe(t, s, node, func(st domain.NodeStateRecord) (domain.NodeStateRecord, bool) { return st.Miss(2, 5, "rebuild/test") })
}

func recordTimeout(t *testing.T, s *Service, node string) transitionResult {
	t.Helper()
	p := domain.RebuildPolicy{Schema: domain.NodeStateSchema, WaitSeconds: 1, Enabled: true}
	return observe(t, s, node, func(st domain.NodeStateRecord) (domain.NodeStateRecord, bool) {
		return st.TimeOut(3, p, math.MaxUint64, "rebuild/test")
	})
}

func observe(t *testing.T, s *Service, node string, next func(domain.NodeStateRecord) (domain.NodeStateRecord, bool)) transitionResult {
	t.Helper()
	_, result, err := s.changeNodeState(context.Background(), node, func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
		n, changed := next(v.state.NodeStateRecord)
		return n, changed && !v.alive, []kv.Cmp{v.aliveCmp(), {Key: rebuildObserverKey}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func endLiveness(t *testing.T, s *Service, node string) {
	t.Helper()
	writeTestOps(t, s.kv, kv.Op{Key: aliveKey(node), Delete: true})
}

func beat(s *Service, node string) error {
	_, err := s.NodeHeartbeat(identityIO(node), &metav1.NodeHeartbeatRequest{Node: node, StoreUuid: testStoreUUID(node), StoreGeneration: 1, Capacity: testCapacity()})
	return err
}

func revOf(t *testing.T, s *Service, key string) int64 {
	t.Helper()
	e, _, err := s.kv.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return e.Rev
}

func putClock(t *testing.T, s *Service, creditUs uint64) {
	t.Helper()
	c := domain.NewRebuildClock(strings.Repeat("ab", 16))
	c.CreditedUs = creditUs
	b, err := domain.EncodeRebuildClock(c)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOps(t, s.kv, kv.Op{Key: rebuildClockKey, Value: b})
}

func wantState(t *testing.T, s *Service, when, node string, want metav1.NodeState) *metav1.Node {
	t.Helper()
	n := nodeOf(t, s, node)
	if n.State != want {
		t.Fatalf("%s: %v, want %v", when, n, want)
	}
	return n
}

// S1 to S6: a node through its states. The gate moves only into and out of failed, each transition
// is logged once, and no volume or chunk record is written.
func TestNodeStates(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		records := func() map[string]int64 {
			t.Helper()
			out := map[string]int64{}
			for _, p := range []string{prefix + "volumes/", prefix + "chunks/"} {
				entries, err := store.List(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					out[e.Key] = e.Rev
				}
			}
			return out
		}
		before := records()
		if len(before) != 2 {
			t.Fatalf("records: %v", before)
		}
		if err := registerStore(ctx, s, "new", "new:1", nil); err != nil {
			t.Fatal(err)
		}
		if n := wantState(t, s, "never alive", "new", stateActive); n.StateRevision != 0 || n.StateSinceUnixMs != 0 || n.StateReason != "" {
			t.Fatalf("a node without a record: %v", n)
		}
		if recordMissing(t, s, "new") != transitionUnchanged {
			t.Fatal("a node never alive is missing")
		}
		if n := wantState(t, s, "alive", "b", stateActive); n.StateReason != "first heartbeat" || n.StateSinceUnixMs == 0 || n.StateRevision == 0 {
			t.Fatalf("after its first heartbeat: %v", n)
		}
		putClock(t, s, 77)
		log := captureLog(t)
		admin := pki.AdminID("lab", "ops")
		for _, x := range []struct {
			name    string
			step    func()
			want    metav1.NodeState
			reason  string
			actor   string
			changed bool
			gate    bool
		}{
			{"a heartbeat of an active node", func() { heartbeatStore(t, s, "b") }, stateActive, "first heartbeat", "unauthenticated", false, false},
			{"admit an active node", func() { setStateNow(t, s, "b", actAdmit) }, stateActive, "first heartbeat", "unauthenticated", false, false},
			{"missing while alive", func() { recordMissing(t, s, "b") }, stateActive, "first heartbeat", "unauthenticated", false, false},
			{"missing", func() { endLiveness(t, s, "b"); recordMissing(t, s, "b") }, stateMissing, "liveness lapsed", "rebuild/test", true, false},
			{"missing again", func() { recordMissing(t, s, "b") }, stateMissing, "liveness lapsed", "rebuild/test", false, false},
			{"back", func() { heartbeatStore(t, s, "b") }, stateActive, "heartbeat resumed", "unauthenticated", true, false},
			{"missing once more", func() { endLiveness(t, s, "b"); recordMissing(t, s, "b") }, stateMissing, "liveness lapsed", "rebuild/test", true, false},
			{"timeout", func() { recordTimeout(t, s, "b") }, stateFailed, "missing longer than 1 s", "rebuild/test", true, true},
			{"fail a failed node", func() { setStateNow(t, s, "b", actFail) }, stateFailed, "missing longer than 1 s", "rebuild/test", false, false},
			{"a failed node's heartbeat", func() { heartbeatStore(t, s, "b") }, stateFailed, "missing longer than 1 s", "rebuild/test", false, false},
			{"admit, alive", func() { setStateNow(t, s, "b", actAdmit) }, stateActive, "by hand", admin, true, true},
			{"fail", func() { setStateNow(t, s, "b", actFail) }, stateFailed, "by hand", admin, true, true},
			{"admit, not alive", func() { endLiveness(t, s, "b"); setStateNow(t, s, "b", actAdmit) }, stateMissing, "by hand", admin, true, true},
			{"fail a missing node", func() { setStateNow(t, s, "b", actFail) }, stateFailed, "by hand", admin, true, true},
		} {
			rev, gate, logged := nodeOf(t, s, "b").StateRevision, revOf(t, s, placementGateKey), len(log())
			x.step()
			n := wantState(t, s, x.name, "b", x.want)
			if n.StateReason != x.reason || n.StateActor != x.actor || (n.StateRevision != rev) != x.changed {
				t.Fatalf("%s: %v, was at revision %d", x.name, n, rev)
			}
			if bumped := revOf(t, s, placementGateKey) != gate; bumped != x.gate {
				t.Fatalf("%s: placement gate bumped %v", x.name, bumped)
			}
			lines := slices.DeleteFunc(log()[logged:], func(r map[string]any) bool { return r["msg"] != "node state changed" })
			if x.changed != (len(lines) == 1) || len(lines) > 1 {
				t.Fatalf("%s: log %v", x.name, lines)
			}
			if x.changed && (lines[0]["caller"] != x.actor || lines[0]["node"] != "b" || lines[0]["reason"] != x.reason || lines[0]["peer"] == nil || lines[0]["serial"] == nil) {
				t.Fatalf("%s: log %v", x.name, lines[0])
			}
			if x.name == "admit, not alive" {
				if st, err := s.readNodeState(ctx, "b"); err != nil || st.MissingCreditStartUs != 77 {
					t.Fatalf("the wait starts at %d: %v", st.MissingCreditStartUs, err)
				}
			}
		}
		// An answer lost, committed: who asked for what is logged all the same.
		rev, logged := nodeOf(t, s, "b").StateRevision, len(log())
		lossy := New(&loseAnswerKV{KV: store, key: nodeStateKey("b")}, Options{TrustDomain: "lab"})
		if _, err := setState(lossy, "b", actAdmit, rev); code(err) != codes.Unavailable {
			t.Fatalf("a lost answer: %v", err)
		}
		if l := log()[logged:]; len(l) != 1 || l[0]["msg"] != "node state may have changed: the store did not confirm it" || l[0]["caller"] != admin ||
			l[0]["node"] != "b" || l[0]["to"] != string(domain.NodeMissing) || l[0]["reason"] != "by hand" || l[0]["expected_revision"] != float64(rev) || l[0]["peer"] == nil || l[0]["serial"] == nil {
			t.Fatalf("log: %v", l)
		}
		// A heartbeat's too: the node is missing now. The next one, active, changes nothing.
		for _, want := range []int{1, 0} {
			logged = len(log())
			if err := beat(lossy, "b"); (err != nil) != (want == 1) {
				t.Fatalf("a heartbeat whose answer is lost: %v", err)
			}
			if l := log()[logged:]; len(l) != want || want == 1 && (l[0]["msg"] != "node state may have changed: the store did not confirm it" || l[0]["to"] != string(domain.NodeActive)) {
				t.Fatalf("log: %v", l)
			}
		}
		after := records()
		for k, rev := range before {
			if after[k] != rev {
				t.Errorf("%s was written", k)
			}
		}
	})
}

func TestSetNodeStateRefusals(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := adminContext()
		s := releaseFixture(t, store)
		if err := label(adminContext(), s, "w", "w:1", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NodeHeartbeat(adminContext(), &metav1.NodeHeartbeatRequest{Node: "w"}); err != nil {
			t.Fatal(err)
		}
		if n := wantState(t, s, "a witness", "w", stateNone); n.StateRevision != 0 || n.StateReason != "" {
			t.Fatalf("a witness has a state: %v", n)
		}
		rev, gate := nodeOf(t, s, "b").StateRevision, revOf(t, s, placementGateKey)
		for _, x := range []struct {
			name string
			r    *metav1.SetNodeStateRequest
			want codes.Code
		}{
			{"no action", &metav1.SetNodeStateRequest{Node: "b", Reason: "x", ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"an unknown action", &metav1.SetNodeStateRequest{Node: "b", Action: 9, Reason: "x", ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"no node", &metav1.SetNodeStateRequest{Action: actFail, Reason: "x"}, codes.InvalidArgument},
			{"a bad id", &metav1.SetNodeStateRequest{Node: "x/y", Action: actFail, Reason: "x"}, codes.InvalidArgument},
			{"no reason", &metav1.SetNodeStateRequest{Node: "b", Action: actFail, ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"no reason to admit", &metav1.SetNodeStateRequest{Node: "b", Action: actAdmit, ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"no reason to forget", &metav1.SetNodeStateRequest{Node: "b", Action: actForget, ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"a long reason", &metav1.SetNodeStateRequest{Node: "b", Action: actFail, Reason: strings.Repeat("x", 257), ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"a reason of two lines", &metav1.SetNodeStateRequest{Node: "b", Action: actFail, Reason: "x\ny", ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"a reason that turns the text", &metav1.SetNodeStateRequest{Node: "b", Action: actForget, Reason: "x\u202ey", ExpectedStateRevision: rev}, codes.InvalidArgument},
			{"a witness failed", &metav1.SetNodeStateRequest{Node: "w", Action: actFail, Reason: "x"}, codes.InvalidArgument},
			{"a witness admitted", &metav1.SetNodeStateRequest{Node: "w", Action: actAdmit, Reason: "x"}, codes.InvalidArgument},
			{"a witness forgotten", &metav1.SetNodeStateRequest{Node: "w", Action: actForget, Reason: "x"}, codes.InvalidArgument},
			{"not registered", &metav1.SetNodeStateRequest{Node: "nobody", Action: actFail, Reason: "x"}, codes.NotFound},
			{"revision 0 with a record", &metav1.SetNodeStateRequest{Node: "b", Action: actFail, Reason: "x"}, codes.Aborted},
			{"a stale revision", &metav1.SetNodeStateRequest{Node: "b", Action: actAdmit, Reason: "x", ExpectedStateRevision: rev - 1}, codes.Aborted},
			{"a stale revision to forget", &metav1.SetNodeStateRequest{Node: "b", Action: actForget, Reason: "x", ExpectedStateRevision: rev + 1}, codes.Aborted},
			{"forget a node that has not failed", &metav1.SetNodeStateRequest{Node: "b", Action: actForget, Reason: "x", ExpectedStateRevision: rev}, codes.FailedPrecondition},
		} {
			if _, err := s.SetNodeState(ctx, x.r); code(err) != x.want {
				t.Errorf("%s: %v, want %v", x.name, err, x.want)
			}
		}
		if n := nodeOf(t, s, "b"); n.StateRevision != rev || revOf(t, s, placementGateKey) != gate || revOf(t, s, nodeStateKey("w")) != 0 {
			t.Fatalf("a refused call wrote something: %v", n)
		}

		// Outside the mode ACTIVE nothing is written.
		e, _, err := store.Get(ctx, identityModeKey())
		if err != nil {
			t.Fatal(err)
		}
		m, err := domain.DecodeIdentityMode(e.Value)
		if err != nil {
			t.Fatal(err)
		}
		m.Mode = domain.ModeLegacy
		b, err := domain.EncodeIdentityMode(m)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: e.Key, Value: b})
		if _, err := setState(s, "b", actFail, rev); code(err) != codes.FailedPrecondition {
			t.Errorf("fail in LEGACY: %v", err)
		}
		if _, err := s.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{WaitSeconds: 5}); code(err) != codes.FailedPrecondition {
			t.Errorf("policy in LEGACY: %v", err)
		}
	})
}

// A record that cannot be read: liveness goes on, nothing is placed on the node, and only Fail
// replaces it.
func TestUnreadableNodeState(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		for _, raw := range []string{"", "not json", `{"schema":2,"state":"active"}`, strings.Repeat("x", 2*domain.MaxNodeStateRecordBytes)} {
			writeTestOps(t, store, kv.Op{Key: nodeStateKey("c"), Value: []byte(raw)})
			rev := revOf(t, s, nodeStateKey("c"))
			if err := beat(s, "c"); err != nil {
				t.Fatal(err)
			}
			n := wantState(t, s, "unreadable", "c", stateNone)
			if !n.Alive || n.StateRevision != uint64(rev) || n.StateReason != "the state record cannot be read" {
				t.Fatalf("listed as %v", n)
			}
			for _, a := range []metav1.NodeStateAction{actAdmit, actForget} {
				if _, err := setState(s, "c", a, uint64(rev)); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "cannot be read") {
					t.Fatalf("%v: %v", a, err)
				}
			}
			_, err := moveChunk(context.Background(), s, "v", 0, "b", "c")
			if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), domain.DestinationRefusal+`"c" has a state record`) {
				t.Fatalf("move: %v", err)
			}
			if _, err := create(s, "five", 1, 5, 1); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "; state record cannot be read: c") {
				t.Fatalf("create: %v", err)
			}
			endLiveness(t, s, "c")
			if recordMissing(t, s, "c") != transitionUnchanged || recordTimeout(t, s, "c") != transitionUnchanged || revOf(t, s, nodeStateKey("c")) != rev {
				t.Fatal("the observer changed it")
			}
			gate := revOf(t, s, placementGateKey)
			if setStateNow(t, s, "c", actFail).State != stateFailed || revOf(t, s, placementGateKey) == gate {
				t.Fatal("not failed, or without the gate")
			}
		}
	})
}

// S7: nothing is placed on a failed node, alive as it is, until it is admitted.
func TestFailedNodeTakesNoReplica(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		ctx := context.Background()
		s := newTestService(t, store, Options{})
		addNodes(t, s, "a", "b")
		setStateNow(t, s, "b", actFail)
		if _, err := create(s, "v", 1, 2, 1); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "1 live nodes, 2 replicas; failed: b") {
			t.Fatalf("create: %v", err)
		}
		v, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "one", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "b"})
		if err != nil || !slices.Equal(chunkNodes(v.Volume.Chunks[0]), []string{"a"}) {
			t.Fatalf("one replica: %v %v", v, err)
		}
		earnInitialChunks(t, s, "one")
		move := func() error {
			r, err := moveChunk(ctx, s, "one", 0, "a", "b")
			if err == nil && !r.Applied {
				t.Fatal(r.Reason)
			}
			return err
		}
		if err := move(); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), domain.DestinationRefusal+`"b" has failed`) {
			t.Fatalf("move: %v", err)
		}
		setStateNow(t, s, "b", actAdmit)
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		if err := move(); err != nil {
			t.Fatal(err)
		}
		// The refusal comes before the answer to a move that is there already.
		setStateNow(t, s, "b", actFail)
		if err := move(); code(err) != codes.FailedPrecondition {
			t.Fatalf("the same move again: %v", err)
		}
	})
}

// A node's registration neither carries nor changes a state.
func TestRegistrationKeepsTheState(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := newTestService(t, store, Options{})
		register := func(address string) {
			t.Helper()
			if _, err := s.RegisterNode(context.Background(), &metav1.RegisterNodeRequest{Node: &metav1.Node{
				Id: "a", Address: address, StoreUuid: testStoreUUID("a"), State: stateMissing, StateReason: "x", StateActor: "x", StateRevision: 3, StateSinceUnixMs: 4,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		register("a:1")
		if n := wantState(t, s, "registered", "a", stateActive); n.StateRevision != 0 {
			t.Fatal(n)
		}
		failed := setStateNow(t, s, "a", actFail)
		register("a:2")
		if n := wantState(t, s, "registered again", "a", stateFailed); n.StateRevision != failed.StateRevision || n.Address != "a:2" {
			t.Fatal(n)
		}
	})
}

// during runs hook after the first read of key by the call under test.
func during(t *testing.T, store *interleaveKV, key string, hook func()) {
	t.Helper()
	store.key = key
	store.hook.Store(&hook)
}

func ran(t *testing.T, store *interleaveKV) {
	t.Helper()
	if store.hook.Load() != nil {
		t.Fatal("nothing raced")
	}
}

// S3, S4, S6: a heartbeat against the transitions, whichever commits first.
func TestHeartbeatRacesTransitions(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := newTestService(t, store, Options{})
		addNodes(t, s, "a")
		missing := func() {
			t.Helper()
			endLiveness(t, s, "a")
			if recordMissing(t, s, "a") != transitionCommitted {
				t.Fatal("not missing")
			}
		}
		// The transition commits under the heartbeat, which is refused: it leaves no liveness.
		missing()
		during(t, store, nodeStateKey("a"), func() { setStateNow(t, s, "a", actFail) })
		if err := beat(s, "a"); code(err) != codes.Aborted {
			t.Fatalf("heartbeat under a fail: %v", err)
		}
		ran(t, store)
		if n := wantState(t, s, "failed under a heartbeat", "a", stateFailed); n.Alive {
			t.Fatal("the refused heartbeat wrote the liveness")
		}
		during(t, store, nodeStateKey("a"), func() { setStateNow(t, s, "a", actAdmit) })
		if err := beat(s, "a"); code(err) != codes.Aborted {
			t.Fatalf("heartbeat under an admit: %v", err)
		}
		ran(t, store)
		wantState(t, s, "admitted under a heartbeat", "a", stateMissing)

		// The heartbeat commits under the transition. It makes the node active, so a Fail on the
		// revision read before is stale.
		rev := nodeOf(t, s, "a").StateRevision
		during(t, store, aliveKey("a"), func() {
			if err := beat(s, "a"); err != nil {
				t.Error(err)
			}
		})
		if _, err := setState(s, "a", actFail, rev); code(err) != codes.Aborted {
			t.Fatalf("fail under a heartbeat: %v", err)
		}
		ran(t, store)
		wantState(t, s, "a heartbeat under a fail", "a", stateActive)
		// A failed node's heartbeat changes no state: the admit is decided again, on its liveness.
		leaveFailed(t, s, "a")
		rev = nodeOf(t, s, "a").StateRevision
		during(t, store, aliveKey("a"), func() {
			if err := beat(s, "a"); err != nil {
				t.Error(err)
			}
		})
		if r, err := setState(s, "a", actAdmit, rev); err != nil || r.Node.State != stateActive {
			t.Fatalf("admit under a heartbeat: %v %v", r, err)
		}
		ran(t, store)

		// The observer saw no liveness, and a heartbeat committed since.
		endLiveness(t, s, "a")
		during(t, store, aliveKey("a"), func() {
			if err := beat(s, "a"); err != nil {
				t.Error(err)
			}
		})
		if recordMissing(t, s, "a") != transitionLost {
			t.Fatal("missing over a heartbeat")
		}
		ran(t, store)
		missing()
		during(t, store, aliveKey("a"), func() {
			if err := beat(s, "a"); err != nil {
				t.Error(err)
			}
		})
		if recordTimeout(t, s, "a") != transitionLost {
			t.Fatal("failed over a heartbeat")
		}
		ran(t, store)
		wantState(t, s, "back before the timeout", "a", stateActive)
	})
}

// Each thing that a transition compares, changed under it, alone: the first try is lost.
func TestNodeStateCompares(t *testing.T) {
	rewrite := func(key func() string) func(*testing.T, *Service, kv.KV) {
		return func(t *testing.T, s *Service, store kv.KV) {
			e, ok, err := store.Get(context.Background(), key())
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			writeTestOps(t, store, kv.Op{Key: e.Key, Value: e.Value})
		}
	}
	key := func(k string) func() string { return func() string { return k } }
	forgetOther := func(t *testing.T, _ *Service, store kv.KV) {
		writeTestOps(t, store, kv.Op{Key: forgottenKey, Value: []byte(`{"nodes":["z"]}`)})
	}
	clock := func(t *testing.T, s *Service, _ kv.KV) { putClock(t, s, 99) }
	fail := func(s *Service) (transitionResult, error) {
		_, r, err := s.changeNodeState(context.Background(), "a", func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
			n, changed := v.state.Fail(1, "x", "x")
			return n, changed, nil, nil
		})
		return r, err
	}
	admit := func(s *Service) (transitionResult, error) {
		_, r, err := s.changeNodeState(context.Background(), "a", func(v nodeView) (domain.NodeStateRecord, bool, []kv.Cmp, error) {
			return s.admit(context.Background(), v, 1, "x", "x")
		})
		return r, err
	}
	for _, x := range []struct {
		name   string
		failed bool
		alive  bool
		run    func(*Service) (transitionResult, error)
		change func(*testing.T, *Service, kv.KV)
		want   transitionResult
	}{
		{"fail: the mode", false, true, fail, rewrite(identityModeKey), transitionLost},
		{"fail: the registration", false, true, fail, rewrite(key(nodeKey("a"))), transitionLost},
		{"fail: the state", false, true, fail, rewrite(key(nodeStateKey("a"))), transitionLost},
		{"fail: the mark", false, true, fail, forgetOther, transitionLost},
		{"fail: the gate", false, true, fail, rewrite(key(placementGateKey)), transitionLost},
		{"fail: the liveness does not matter", false, true, fail, rewrite(key(aliveKey("a"))), transitionCommitted},
		{"admit: the liveness", true, true, admit, rewrite(key(aliveKey("a"))), transitionLost},
		{"admit: the state", true, true, admit, rewrite(key(nodeStateKey("a"))), transitionLost},
		{"admit: the mark", true, true, admit, forgetOther, transitionLost},
		{"admit: the gate", true, true, admit, rewrite(key(placementGateKey)), transitionLost},
		{"admit, alive: the clock does not matter", true, true, admit, clock, transitionCommitted},
		{"admit, not alive: the clock's first write", true, false, admit, clock, transitionLost},
	} {
		t.Run(x.name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				s := newTestService(t, store, Options{})
				addNodes(t, s, "a")
				if x.failed {
					setStateNow(t, s, "a", actFail)
				}
				if !x.alive {
					endLiveness(t, s, "a")
				}
				// The liveness is read last, the clock after it.
				last := aliveKey("a")
				if !x.alive {
					last = rebuildClockKey
				}
				during(t, store, last, func() { x.change(t, s, store.KV) })
				got, err := x.run(s)
				if err != nil || got != x.want {
					t.Fatalf("%v %v, want %v", got, err, x.want)
				}
				ran(t, store)
			})
		})
	}
}

// S7: a node that fails under a creation or a move takes no replica: the gate refuses the old plan.
func TestNodeFailsUnderAnAdmission(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		ctx := context.Background()
		s := releaseFixture(t, store)
		r := moveRequest(t, s, "b", "c")
		// Both hooks run once the attempt has read every state.
		during(t, store, volumeKey("v"), func() { setStateNow(t, s, "c", actFail) })
		if _, err := s.MoveReplica(ctx, r); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `"c" has failed`) {
			t.Fatalf("move: %v", err)
		}
		ran(t, store)
		during(t, store, "", func() { setStateNow(t, s, "d", actFail) })
		store.prefix = prefix + "drain/"
		v, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "w", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, PreferNode: "d"})
		if err != nil || slices.Contains(chunkNodes(v.Volume.Chunks[0]), "d") {
			t.Fatalf("create: %v %v", v, err)
		}
		ran(t, store)
	})
}

// S4: only a failed node that is not alive is forgotten, by either call, and then never admitted. A
// node that has the mark is forgotten again in any state.
func TestForgetNeedsAFailedNode(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		ctx := adminContext()
		s := releaseFixture(t, store)
		refused := func(when, want string) {
			t.Helper()
			_, byState := setState(s, "b", actForget, nodeOf(t, s, "b").StateRevision)
			_, byRPC := s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "b"})
			for _, err := range []error{byState, byRPC} {
				if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `node "b" `+want) {
					t.Fatalf("%s: %v", when, err)
				}
			}
		}
		refused("active", "is not failed")
		endLiveness(t, s, "b")
		refused("not alive", "is not failed")
		recordMissing(t, s, "b")
		refused("missing", "is not failed")
		setStateNow(t, s, "b", actFail)
		if err := beat(s, "b"); err != nil {
			t.Fatal(err)
		}
		refused("alive", "is alive")
		endLiveness(t, s, "b")

		// A heartbeat, and an admit, under each call.
		heartbeat := func() {
			if err := beat(s, "b"); err != nil {
				t.Error(err)
			}
		}
		rev := nodeOf(t, s, "b").StateRevision
		during(t, store, aliveKey("b"), heartbeat)
		if _, err := s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "b"}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is alive") {
			t.Fatalf("a heartbeat under ForgetNode: %v", err)
		}
		ran(t, store)
		endLiveness(t, s, "b")
		during(t, store, aliveKey("b"), heartbeat)
		if _, err := setState(s, "b", actForget, rev); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is alive") {
			t.Fatalf("a heartbeat under FORGET: %v", err)
		}
		ran(t, store)
		endLiveness(t, s, "b")
		// The state alone changes: neither the gate nor the liveness stops the mark.
		st, _ := domain.AbsentNodeState().Miss(1, 0, "x")
		st.State = domain.NodeMissing
		b, err := domain.EncodeNodeState(st)
		if err != nil {
			t.Fatal(err)
		}
		admitted := func() { writeTestOps(t, store.KV, kv.Op{Key: nodeStateKey("b"), Value: b}) }
		during(t, store, aliveKey("b"), admitted)
		if _, err := setState(s, "b", actForget, rev); code(err) != codes.Aborted {
			t.Fatalf("an admit under FORGET: %v", err)
		}
		ran(t, store)
		setStateNow(t, s, "b", actFail)
		during(t, store, aliveKey("b"), admitted)
		if _, err := s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "b"}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is not failed") {
			t.Fatalf("an admit under ForgetNode: %v", err)
		}
		ran(t, store)
		if revOf(t, s, forgottenKey) != 0 {
			t.Fatal("a refused call marked the node")
		}

		failed := setStateNow(t, s, "b", actFail)
		logged := captureLog(t)
		r, err := setState(s, "b", actForget, failed.StateRevision)
		if err != nil || r.Forgotten == nil || r.Node.State != stateFailed || r.Node.StateRevision != failed.StateRevision || !r.Node.Draining {
			t.Fatalf("forget: %v %v", r, err)
		}
		l := logged()
		if len(l) != 2 || l[0]["msg"] != "node marked forgotten" || l[1]["msg"] != "node forgotten" {
			t.Fatalf("log: %v", l)
		}
		for _, r := range l {
			if r["reason"] != "by hand" || r["caller"] != pki.AdminID("lab", "ops") || r["node"] != "b" {
				t.Fatalf("log: %v", r)
			}
		}
		if _, err := setState(s, "b", actAdmit, failed.StateRevision); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is forgotten") {
			t.Fatalf("admit of a forgotten node: %v", err)
		}
		if _, err := setState(s, "b", actForget, failed.StateRevision+1); code(err) != codes.Aborted {
			t.Fatalf("a stale forget again: %v", err)
		}
		// As a node forgotten before there were states, whose run stopped before the drain marker.
		writeTestOps(t, store, kv.Op{Key: nodeStateKey("b"), Delete: true}, kv.Op{Key: drainKey("b"), Delete: true})
		if _, err := s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "b"}); err != nil || !nodeOf(t, s, "b").Draining {
			t.Fatalf("forget again: %v", err)
		}
		if _, err := setState(s, "b", actForget, 0); err != nil {
			t.Fatalf("FORGET again: %v", err)
		}
		if setStateNow(t, s, "b", actFail).State != stateFailed {
			t.Fatal("a forgotten node cannot be failed")
		}
	})
}

func TestRebuildPolicy(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		ctx := adminContext()
		s := newTestService(t, store, Options{})
		listed := func(wait uint32, on bool, rev uint64) {
			t.Helper()
			l, err := s.ListNodes(ctx, &metav1.ListNodesRequest{})
			if err != nil || l.WaitSeconds != wait || l.Enabled != on || l.PolicyRevision != rev {
				t.Fatalf("listed %v %v, want %d %v at %d", l, err, wait, on, rev)
			}
		}
		set := func(rev uint64, wait uint32, on bool) (uint64, error) {
			r, err := s.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{ExpectedRevision: rev, WaitSeconds: wait, Enabled: on})
			if err == nil && (r.WaitSeconds != wait || r.Enabled != on) {
				t.Fatalf("answer %v", r)
			}
			return r.GetRevision(), err
		}
		listed(600, false, 0)
		for _, wait := range []uint32{0, 86401} {
			if _, err := set(0, wait, true); code(err) != codes.InvalidArgument {
				t.Fatalf("a wait of %d: %v", wait, err)
			}
		}
		if _, err := set(1, 60, true); code(err) != codes.Aborted {
			t.Fatalf("revision 1 of none: %v", err)
		}
		log := captureLog(t)
		first, err := set(0, 60, true)
		if err != nil {
			t.Fatal(err)
		}
		listed(60, true, first)
		if l := log(); len(l) != 1 || l[0]["msg"] != "rebuild policy changed" || l[0]["caller"] != pki.AdminID("lab", "ops") || l[0]["wait_seconds"] != 60.0 || l[0]["enabled"] != true {
			t.Fatalf("log: %v", l)
		}
		if _, err := set(0, 70, true); code(err) != codes.Aborted {
			t.Fatalf("a stale revision: %v", err)
		}
		// An answer lost, committed: who set what is logged all the same.
		lossy := New(&loseAnswerKV{KV: store, key: rebuildPolicyKey}, Options{TrustDomain: "lab"})
		if _, err := lossy.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{ExpectedRevision: first, WaitSeconds: 75, Enabled: false}); code(err) != codes.Unavailable {
			t.Fatalf("a lost answer: %v", err)
		}
		if l := log(); len(l) != 2 || l[1]["msg"] != "rebuild policy may have changed: the store did not confirm it" || l[1]["caller"] != pki.AdminID("lab", "ops") ||
			l[1]["wait_seconds"] != 75.0 || l[1]["enabled"] != false || l[1]["expected_revision"] != float64(first) || l[1]["peer"] == nil || l[1]["serial"] == nil {
			t.Fatalf("log: %v", l)
		}
		first = uint64(revOf(t, s, rebuildPolicyKey))
		listed(75, false, first)
		// Each compare: another policy, and another mode record, under the call.
		var second uint64
		during(t, store, rebuildPolicyKey, func() {
			if second, err = set(first, 80, false); err != nil {
				t.Error(err)
			}
		})
		if _, err := set(first, 90, true); code(err) != codes.Aborted {
			t.Fatalf("a policy under the call: %v", err)
		}
		ran(t, store)
		listed(80, false, second)
		during(t, store, rebuildPolicyKey, func() {
			e, _, _ := store.KV.Get(ctx, identityModeKey())
			writeTestOps(t, store.KV, kv.Op{Key: e.Key, Value: e.Value})
		})
		if _, err := set(second, 90, true); code(err) != codes.Aborted {
			t.Fatalf("a mode under the call: %v", err)
		}
		ran(t, store)
		listed(80, false, second)
		// One that cannot be read is off, listed without a wait, and can be replaced.
		writeTestOps(t, store, kv.Op{Key: rebuildPolicyKey, Value: []byte(`{"schema":2,"wait_seconds":5,"enabled":true}`)})
		broken := uint64(revOf(t, s, rebuildPolicyKey))
		listed(0, false, broken)
		if _, err := set(broken, 5, true); err != nil {
			t.Fatal(err)
		}
	})
}

// label registers the node with the witness label.
func label(ctx context.Context, s *Service, node, address, uuid string) error {
	_, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{
		Id: node, Address: address, StoreUuid: uuid, Labels: map[string]string{WitnessLabel: "true"},
	}})
	return err
}

func wantNoWitness(t *testing.T, when string, err error) {
	t.Helper()
	if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "cannot become a witness") {
		t.Fatalf("%s: %v", when, err)
	}
}

// S1: nobody makes a witness, which has no state, of a node with a store or a state. A witness
// registers as before.
func TestNodeWithAStateBecomesNoWitness(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		admin := adminContext()
		failed := setStateNow(t, s, "b", actFail)
		if err := registerStore(identityIO("store"), s, "store", "s:1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RegisterNode(admin, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "state", Address: "s:2"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NodeHeartbeat(admin, &metav1.NodeHeartbeatRequest{Node: "state"}); err != nil {
			t.Fatal(err)
		}
		gate := revOf(t, s, placementGateKey)
		for _, x := range []struct {
			name                string
			ctx                 context.Context
			node, address, uuid string
		}{
			{"the agent", identityAgent("b"), "b", "", ""},
			{"the agent, with an address", identityAgent("b"), "b", "b:9", ""},
			{"the data plane", identityIO("b"), "b", "b:7410", testStoreUUID("b")},
			{"the data plane, a new store", identityIO("b"), "b", "b:7410", testStoreUUID("b2")},
			{"an administrator", admin, "b", "b:7410", ""},
			{"a store alone", admin, "store", "s:1", ""},
			{"a state alone", admin, "state", "s:2", ""},
			{"a first registration with a store", identityIO("n"), "n", "n:1", testStoreUUID("n")},
		} {
			wantNoWitness(t, x.name, label(x.ctx, s, x.node, x.address, x.uuid))
		}
		if n := wantState(t, s, "after the refusals", "b", stateFailed); len(n.Labels) != 0 || n.StateRevision != failed.StateRevision {
			t.Fatal(n)
		}
		if revOf(t, s, placementGateKey) != gate || revOf(t, s, nodeKey("n")) != 0 {
			t.Fatal("a refused registration wrote something")
		}

		for _, address := range []string{"w:1", "w:1", "w:2", ""} {
			if err := label(admin, s, "w", address, ""); err != nil {
				t.Fatalf("a witness at %q: %v", address, err)
			}
			if _, err := s.NodeHeartbeat(admin, &metav1.NodeHeartbeatRequest{Node: "w"}); err != nil {
				t.Fatal(err)
			}
		}
		if n := wantState(t, s, "a witness", "w", stateNone); !n.Alive || n.Address != "w:2" || n.StateRevision != 0 {
			t.Fatal(n)
		}
	})
}

// A witness with a state record all the same: the record gives no state but has a revision, with which
// each action says why it is refused. It registers as before.
func TestWitnessWithAStateRecord(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		rev := setStateNow(t, s, "b", actFail).StateRevision
		endLiveness(t, s, "b")
		b, err := json.Marshal(nodeRecord{Address: "b:7410", Labels: map[string]string{WitnessLabel: "true"}})
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: nodeKey("b"), Value: b}, kv.Op{Key: storeLifetimeKey("b"), Delete: true})
		if err := label(identityAgent("b"), s, "b", "b:9", ""); err != nil {
			t.Fatal(err)
		}
		if n := wantState(t, s, "labelled", "b", stateNone); n.StateRevision != rev || n.StateReason != "" || n.Address != "b:9" {
			t.Fatal(n)
		}
		for _, a := range []metav1.NodeStateAction{actFail, actAdmit, actForget} {
			if _, err := setState(s, "b", a, rev); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "is a witness") {
				t.Fatalf("%v: %v", a, err)
			}
		}
	})
}

// S1: the label against a store and a first heartbeat, whichever commits first.
func TestWitnessLabelRaces(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := newTestService(t, store, Options{})
		admin := adminContext()
		register := func(id string) {
			t.Helper()
			if _, err := s.RegisterNode(admin, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: id, Address: id + ":1"}}); err != nil {
				t.Fatal(err)
			}
		}
		heartbeat := func(id string) error {
			_, err := s.NodeHeartbeat(admin, &metav1.NodeHeartbeatRequest{Node: id})
			return err
		}
		register("a")
		during(t, store, nodeStateKey("a"), func() {
			if err := heartbeat("a"); err != nil {
				t.Error(err)
			}
		})
		wantNoWitness(t, "a heartbeat under the label", label(admin, s, "a", "", ""))
		ran(t, store)
		wantState(t, s, "a heartbeat under the label", "a", stateActive)

		register("b")
		life, _, err := domain.NextLifetime(nil, testStoreUUID("b"), false)
		if err != nil {
			t.Fatal(err)
		}
		lb, err := domain.EncodeStoreLifetime(life)
		if err != nil {
			t.Fatal(err)
		}
		// The store alone: no other compare sees it.
		during(t, store, nodeStateKey("b"), func() { writeTestOps(t, store.KV, kv.Op{Key: storeLifetimeKey("b"), Value: lb}) })
		wantNoWitness(t, "a store under the label", label(admin, s, "b", "", ""))
		ran(t, store)

		register("c")
		during(t, store, nodeStateKey("c"), func() {
			if err := label(admin, s, "c", "", ""); err != nil {
				t.Error(err)
			}
		})
		if err := heartbeat("c"); code(err) != codes.Aborted {
			t.Fatalf("the label under a heartbeat: %v", err)
		}
		ran(t, store)
		if revOf(t, s, nodeStateKey("c")) != 0 {
			t.Fatal("a witness got a state")
		}
	})
}

// A stored reason that an administrator could not give now stays readable, and the node goes on.
func TestStoredReasonNotPrintable(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		writeTestOps(t, store, kv.Op{Key: nodeStateKey("b"), Value: []byte(
			`{"schema":1,"state":"failed","since_unix_ms":5,"reason":"x\u202e\ny","actor":"a\u009b","ever_heartbeat":true,"missing_credit_start_us":0}`)})
		if n := wantState(t, s, "stored", "b", stateFailed); n.StateReason != "x\u202e\ny" || n.StateActor != "a\u009b" {
			t.Fatal(n)
		}
		if err := beat(s, "b"); err != nil {
			t.Fatal(err)
		}
		if n := setStateNow(t, s, "b", actAdmit); n.State != stateActive {
			t.Fatal(n)
		}
	})
}

// forgetKV fails once a node is marked forgotten: the calls after it, or the mark's own answer.
type forgetKV struct {
	kv.KV
	loseAnswer, marked bool
}

func (k *forgetKV) TxnRev(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	rev, ok, err := k.KV.TxnRev(ctx, cmps, ops)
	if ok && slices.ContainsFunc(ops, func(op kv.Op) bool { return op.Key == forgottenKey }) {
		k.marked = true
		if k.loseAnswer {
			return 0, false, errStore
		}
	}
	return rev, ok, err
}

func (k *forgetKV) ScanKeys(ctx context.Context, prefix, after string, limit int) (kv.ScanPage, error) {
	if k.marked {
		return kv.ScanPage{}, errStore
	}
	return k.KV.ScanKeys(ctx, prefix, after, limit)
}

// S4: who marked a node, and why, is logged though the run stops right after the mark.
func TestForgetLogsTheMark(t *testing.T) {
	for _, loseAnswer := range []bool{false, true} {
		backends(t, func(t *testing.T, store kv.KV) {
			s := releaseFixture(t, store)
			rev := setStateNow(t, s, "b", actFail).StateRevision
			endLiveness(t, s, "b")
			log := captureLog(t)
			stopped := New(&forgetKV{KV: store, loseAnswer: loseAnswer}, Options{TrustDomain: "lab"})
			if _, err := setState(stopped, "b", actForget, rev); code(err) != codes.Unavailable {
				t.Fatal(err)
			}
			mark := revOf(t, s, forgottenKey)
			l := log()
			if mark == 0 || len(l) != 1 {
				t.Fatalf("mark at %d, log %v", mark, l)
			}
			r := l[0]
			if r["node"] != "b" || r["reason"] != "by hand" || r["caller"] != pki.AdminID("lab", "ops") || r["state_revision"] != float64(rev) {
				t.Fatalf("log: %v", r)
			}
			if loseAnswer != (r["msg"] == "node may be marked forgotten: the store did not confirm it") || !loseAnswer && (r["msg"] != "node marked forgotten" || r["revision"] != float64(mark)) {
				t.Fatalf("log: %v, the mark at %d", r, mark)
			}
			// The next run finishes it, and marks nothing, also if it has the drain marker to write.
			writeTestOps(t, store, kv.Op{Key: drainKey("b"), Delete: true})
			if _, err := setState(s, "b", actForget, rev); err != nil {
				t.Fatal(err)
			}
			if l := log(); len(l) != 2 || l[1]["msg"] != "node forgotten" {
				t.Fatalf("log: %v", l)
			}
		})
	}
}

// loseAnswerKV commits the writes of key and says that they failed.
type loseAnswerKV struct {
	kv.KV
	key string
}

func (k *loseAnswerKV) TxnRev(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	rev, ok, err := k.KV.TxnRev(ctx, cmps, ops)
	if slices.ContainsFunc(ops, func(op kv.Op) bool { return op.Key == k.key }) {
		return 0, false, errStore
	}
	return rev, ok, err
}

// resendKV sends each write twice and gives the second answer, as the store does if it loses the first.
// between runs between the two.
type resendKV struct {
	kv.KV
	between func()
}

func (k *resendKV) TxnRev(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	if _, _, err := k.KV.TxnRev(ctx, cmps, ops); err != nil {
		return 0, false, err
	}
	if k.between != nil {
		k.between()
	}
	return k.KV.TxnRev(ctx, cmps, ops)
}

// A write that committed is answered and logged as one, though its resend was refused.
func TestResentWrites(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := releaseFixture(t, store)
		resend := &resendKV{KV: store}
		again := New(resend, Options{TrustDomain: "lab"})
		log := captureLog(t)
		logged := func(msg string, rev int64) {
			t.Helper()
			l := slices.DeleteFunc(log(), func(r map[string]any) bool { return r["msg"] != msg })
			if len(l) != 1 || l[0]["revision"] != float64(rev) || l[0]["caller"] != pki.AdminID("lab", "ops") {
				t.Fatalf("%s at %d: log %v", msg, rev, l)
			}
		}
		p, err := again.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{WaitSeconds: 60})
		if err != nil || p.Revision != uint64(revOf(t, s, rebuildPolicyKey)) {
			t.Fatalf("policy: %v %v", p, err)
		}
		logged("rebuild policy changed", int64(p.Revision))
		// Another's policy came after it: not known to have been written.
		resend.between = func() {
			writeTestOps(t, store, kv.Op{Key: rebuildPolicyKey, Value: []byte(`{"schema":1,"wait_seconds":7,"enabled":false}`)})
		}
		if _, err := again.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{ExpectedRevision: p.Revision, WaitSeconds: 61}); code(err) != codes.Aborted {
			t.Fatalf("another's policy: %v", err)
		}
		resend.between = nil

		r, err := setState(again, "b", actFail, nodeOf(t, s, "b").StateRevision)
		if err != nil || r.Node.State != stateFailed || r.Node.StateRevision != uint64(revOf(t, s, nodeStateKey("b"))) {
			t.Fatalf("fail: %v %v", r, err)
		}
		logged("node state changed", int64(r.Node.StateRevision))
		endLiveness(t, s, "b")
		if _, err := setState(again, "b", actForget, r.Node.StateRevision); err != nil {
			t.Fatalf("forget: %v", err)
		}
		logged("node marked forgotten", revOf(t, s, forgottenKey))

		endLiveness(t, s, "c")
		recordMissing(t, s, "c")
		n := len(log())
		if err := beat(again, "c"); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
		if l := log()[n:]; len(l) != 1 || l[0]["msg"] != "node state changed" || l[0]["to"] != string(domain.NodeActive) {
			t.Fatalf("heartbeat: log %v", l)
		}

		// Refused for something else while the key holds the same value since before: not written.
		e, _, err := store.Get(t.Context(), rebuildPolicyKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.txnOf(t.Context(), e.Key, e.Value, []kv.Cmp{{Key: e.Key, Rev: e.Rev}, {Key: "/other", Rev: 1}},
			[]kv.Op{{Key: e.Key, Value: e.Value}}); ok || err != nil {
			t.Fatalf("a write that another compare refused: %v %v", ok, err)
		}
	})
}

// Two runs mark a node, the other just before this one's write, and after a drain of the node, which
// may have been draining before: the revision returned is the drain marker's.
func TestForgetReturnsTheDrainRevision(t *testing.T) {
	for _, before := range []bool{false, true} {
		interleaveStores(t, func(t *testing.T, store *interleaveKV) {
			s := releaseFixture(t, store)
			setStateNow(t, s, "b", actFail)
			endLiveness(t, s, "b")
			drain := func(on bool) {
				if _, err := s.DrainNode(adminContext(), &metav1.DrainNodeRequest{Node: "b", Draining: on}); err != nil {
					t.Error(err)
				}
			}
			if before {
				drain(true)
			}
			// The state is read after the mark and the drain marker.
			during(t, store, nodeStateKey("b"), func() {
				if before {
					drain(false)
				}
				drain(true)
				if _, err := s.markForgotten(adminContext(), "b", "first", nil); err != nil {
					t.Error(err)
				}
			})
			got, err := s.markForgotten(adminContext(), "b", "second", nil)
			ran(t, store)
			if marker := revOf(t, s, drainKey("b")); err != nil || got != marker || marker == revOf(t, s, forgottenKey) {
				t.Fatalf("draining before: %v: returned %d %v, the drain marker is at %d", before, got, err, marker)
			}
		})
	}
}

// A data node labelled a witness in LEGACY, where nothing refuses the label, has states once it has a
// store: it fails, is rebuilt and is forgotten as any other. A witness labelled then has none.
func TestLabelledDataNodeFromLegacy(t *testing.T) {
	admin := adminContext()
	e := beginEnrollment(t, func(s *Service, store kv.KV) {
		if err := label(identityAgent("a"), s, "a", "", ""); err != nil {
			t.Fatal(err)
		}
		if err := label(admin, s, "w", "w:1", ""); err != nil {
			t.Fatal(err)
		}
		seedLegacyVolume(t, store, "v", "a", 1)
	})
	for _, item := range e.items {
		b := bindItem(item, "a", true, "")
		if item.SourceRevision == uint64(revOf(t, e.s, nodeKey("w"))) { // it has no store to observe
			b = bindItem(item, "w", false, "a witness")
		}
		e.next++
		r, err := e.s.EnrollStores(context.Background(), &metav1.EnrollStoresRequest{
			Operation: e.op, InventoryGeneration: e.status.InventoryGeneration, ExpectedRevision: e.rev,
			BatchId: bytes16(e.next), Bindings: []*metav1.EnrollmentBinding{b},
		})
		if err != nil {
			t.Fatal(err)
		}
		e.rev = r.Revision
	}
	st, rev := verifyAll(t, e.s, e.op, e.rev)
	if _, err := e.s.ActivateStoreIdentity(context.Background(), &metav1.ActivateStoreIdentityRequest{
		Operation: e.op, InventoryGeneration: st.InventoryGeneration, ExpectedRevision: rev,
		InventoryDigest: st.InventoryDigest, VerifyDigest: st.VerifyDigest, BinaryInventoryDigest: st.BinaryInventoryDigest,
	}); err != nil {
		t.Fatal(err)
	}
	s := e.s
	if err := registerStore(identityIO("a"), s, "a", "a:1", nil); err != nil {
		t.Fatal(err)
	}
	addNodes(t, s, "c")
	initCapacity(t, s, true)
	l := &observerLab{t: t, store: e.store, s: s}
	l.policy(5, true)
	o, _ := l.rebuilder("one")
	witness := func(when string) {
		t.Helper()
		if _, err := s.NodeHeartbeat(admin, &metav1.NodeHeartbeatRequest{Node: "w"}); err != nil {
			t.Fatal(err)
		}
		if n := wantState(t, s, when, "w", stateNone); n.StateRevision != 0 || !n.Alive {
			t.Fatal(n)
		}
	}
	l.run(o, 10, nil, "a", "c")
	witness("alive")
	if n := wantState(t, s, "alive", "a", stateActive); n.Labels[WitnessLabel] == "" || n.StateReason != "first heartbeat" {
		t.Fatal(n)
	}
	endLiveness(t, s, "a")
	endLiveness(t, s, "w")
	o.passed()
	wantState(t, s, "away", "a", stateMissing)
	l.run(o, 60, func() bool { return nodeOf(t, s, "a").State == stateFailed }, "c")
	wantState(t, s, "away for longer than the wait", "a", stateFailed)
	setStateNow(t, s, "a", actAdmit)
	setStateNow(t, s, "a", actFail)
	// Its only copy is there: it is moved once the node answers.
	l.run(o, 10, nil, "a", "c")
	v := l.volume()
	if ch := v.Chunks[0]; ch.MovingFromRef.GetNode() != "a" || ch.MovingToRef.GetNode() != "c" || !v.Maintenance {
		t.Fatalf("not moved: %v", v)
	}
	for range 3 {
		applyStep(t, s, moveStep(t, s))
	}
	if got := chunkNodes(l.volume().Chunks[0]); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("on %v", got)
	}
	endLiveness(t, s, "a")
	if _, err := setState(s, "a", actForget, nodeOf(t, s, "a").StateRevision); err != nil {
		t.Fatal(err)
	}
	witness("at the end")
	if revOf(t, s, nodeStateKey("w")) != 0 {
		t.Fatal("the witness got a state")
	}
}

// A labelled node gets its first store under a heartbeat that takes it for a witness: the heartbeat is
// refused, and the next one records its state.
func TestWitnessGetsAStoreUnderAHeartbeat(t *testing.T) {
	interleaveStores(t, func(t *testing.T, store *interleaveKV) {
		s := newTestService(t, store, Options{})
		if err := label(adminContext(), s, "a", "a:1", ""); err != nil {
			t.Fatal(err)
		}
		life, _, err := domain.NextLifetime(nil, testStoreUUID("a"), false)
		if err != nil {
			t.Fatal(err)
		}
		b, err := domain.EncodeStoreLifetime(life)
		if err != nil {
			t.Fatal(err)
		}
		// The store alone: no other compare sees it.
		during(t, store, nodeStateKey("a"), func() { writeTestOps(t, store.KV, kv.Op{Key: storeLifetimeKey("a"), Value: b}) })
		if _, err := s.NodeHeartbeat(adminContext(), &metav1.NodeHeartbeatRequest{Node: "a"}); code(err) != codes.Aborted {
			t.Fatalf("a store under a heartbeat: %v", err)
		}
		ran(t, store)
		if err := beat(s, "a"); err != nil {
			t.Fatal(err)
		}
		if n := wantState(t, s, "with a store", "a", stateActive); n.StateReason != "first heartbeat" {
			t.Fatal(n)
		}
	})
}
