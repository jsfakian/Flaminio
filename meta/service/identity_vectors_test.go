package service

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

type identityVector struct {
	Op                 string    `json:"op"`
	Node               string    `json:"node"`
	Epoch              uint64    `json:"epoch"`
	MinISR             uint32    `json:"min_isr"`
	From               string    `json:"from"`
	To                 string    `json:"to"`
	Observed           string    `json:"observed"`
	Generation         uint64    `json:"generation"`
	ExpectedGeneration uint64    `json:"expected_generation"`
	Operation          int       `json:"operation"`
	ExpectedVer        uint64    `json:"expected_ver"`
	NewISR             []string  `json:"new_isr"`
	NewReplicas        *[]string `json:"new_replicas"`
	Applied            bool      `json:"applied"`
	Status             struct {
		State string `json:"state"`
		Alive bool   `json:"alive"`
	} `json:"status"` // the node's records after a row about its state
	After struct {
		Epoch    uint64   `json:"epoch"`
		Target   string   `json:"target"`
		Hold     string   `json:"hold"`
		Replicas []string `json:"replicas"`
		ISR      []string `json:"isr"`
		ISRVer   uint64   `json:"isr_ver"`
		Moving   *struct {
			From        string `json:"from"`
			To          string `json:"to"`
			Operation   int    `json:"operation"`
			Replacement bool   `json:"replacement"`
		} `json:"moving"`
		Released []string          `json:"released"`
		Pending  []string          `json:"pending"`
		Roles    map[string]string `json:"roles"`
	} `json:"after"`
}

func vectorRef(t *testing.T, name string) domain.ReplicaRef {
	node, number, ok := strings.Cut(name, "/")
	if !ok {
		t.Fatalf("store %q", name)
	}
	return domain.ReplicaRef{Node: node, DeviceUUID: "00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(number)) + number}
}

func vectorRefs(t *testing.T, names []string) []domain.ReplicaRef {
	refs := []domain.ReplicaRef{}
	for _, n := range names {
		refs = append(refs, vectorRef(t, n))
	}
	return domain.SortRefs(refs)
}

func vectorOperation(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%032x", n)
}

// stateReplay drives the service through a run's rows about the nodes' states.
type stateReplay struct {
	s *Service
	// Heartbeats that the service refused a forgotten node, which the model takes without effect.
	forgottenBeats *int
}

func newStateReplay(t *testing.T, forgottenBeats *int) stateReplay {
	r := stateReplay{newTestService(t, kv.NewMem(nil), Options{TTL: time.Hour}), forgottenBeats}
	for i := range 5 {
		id := fmt.Sprintf("n%d", i)
		if err := registerStore(context.Background(), r.s, id, id+":7410", nil); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r stateReplay) state(t *testing.T, node string) (string, bool) {
	t.Helper()
	st, err := r.s.readNodeState(context.Background(), node)
	if err != nil || st.err != nil {
		t.Fatal(err, st.err)
	}
	_, alive, err := r.s.kv.Get(context.Background(), aliveKey(node))
	if err != nil {
		t.Fatal(err)
	}
	return st.State, alive
}

// apply reports whether the row's transition was applied: not if it was refused, or the node was
// there already.
func (r stateReplay) apply(t *testing.T, op, node string, forgotten bool) bool {
	t.Helper()
	ctx := context.Background()
	switch op {
	case "node_heartbeat":
		_, err := r.s.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: node})
		if forgotten {
			if code(err) != codes.FailedPrecondition {
				t.Fatalf("heartbeat of a forgotten node: %v", err)
			}
			*r.forgottenBeats++
			writeTestOps(t, r.s.kv, kv.Op{Key: aliveKey(node), Value: []byte("1")})
		} else if err != nil {
			t.Fatal(err)
		}
		return true
	case "node_lapse":
		_, alive := r.state(t, node)
		writeTestOps(t, r.s.kv, kv.Op{Key: aliveKey(node), Delete: true})
		return alive
	case "node_missing":
		return recordMissing(t, r.s, node) == transitionCommitted
	case "node_timeout":
		return recordTimeout(t, r.s, node) == transitionCommitted
	case "node_fail", "node_admit":
		action := metav1.NodeStateAction_NODE_STATE_ACTION_FAIL
		if op == "node_admit" {
			action = metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT
		}
		before := nodeOf(t, r.s, node).StateRevision
		_, err := setState(r.s, node, action, before)
		if err != nil && (!forgotten || code(err) != codes.FailedPrecondition) {
			t.Fatalf("%s: %v", op, err)
		}
		return nodeOf(t, r.s, node).StateRevision != before
	case "forget", "forget_refused":
		_, err := r.s.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: node})
		if err != nil && code(err) != codes.FailedPrecondition {
			t.Fatal(err)
		}
		return err == nil
	}
	t.Fatalf("op %q", op)
	return false
}

// TestIdentityVectors replays the exact-store transitions of the Rust model that the simulator
// runs the data plane against, and the role each store is granted after them.
func TestIdentityVectors(t *testing.T) {
	f, err := os.Open("../testdata/isr-identity-vectors.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var h domain.IdentityHeader
	var c domain.IdentityChunk
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	var forgotten []string
	var states stateReplay
	forgottenBeats, failedMoves := 0, 0
	applied, refused, roles := map[string]int{}, map[string]int{}, map[string]int{}
	for line := 1; sc.Scan(); line++ {
		var x identityVector
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		ok := true
		switch x.Op {
		case "create":
			forgotten = nil
			states = newStateReplay(t, &forgottenBeats)
			h = domain.IdentityHeader{IdentitySchema: domain.IdentitySchema}
			h.MinISR, h.Epoch, h.FirstEpoch = x.MinISR, 1, 1
			c = domain.IdentityChunk{
				IdentitySchema:     domain.IdentitySchema,
				ReplicaRefs:        vectorRefs(t, x.After.Replicas),
				ISRRefs:            vectorRefs(t, x.After.ISR),
				ISRVer:             x.After.ISRVer,
				InitialPendingRefs: vectorRefs(t, x.After.Pending),
				InitialOperation:   vectorOperation(7),
			}
			x.Applied = true
		case "lose":
		case "move":
			from, to := vectorRef(t, x.From), vectorRef(t, x.To)
			state, _ := states.state(t, to.Node)
			failed := state == domain.NodeFailed
			ok = !slices.Contains(forgotten, to.Node) && domain.CheckIdentityMove(&c, from, to)
			if ok && failed {
				failedMoves++
			}
			if ok = ok && !failed; ok {
				err = domain.ApplyIdentityMove(&c, from, to, vectorOperation(x.Operation))
			}
		case "replace":
			from, to := vectorRef(t, x.From), vectorRef(t, x.To)
			ok = !slices.Contains(forgotten, to.Node) && domain.CheckReplace(&h, &c, from, to, vectorRef(t, x.Observed), x.Generation, x.ExpectedGeneration) == nil
			if ok {
				err = domain.ApplyReplace(&c, from, to, vectorOperation(x.Operation))
			}
		case "confirm":
			ok = domain.ConfirmRelease(&c, vectorRef(t, x.From))
		case "forget":
			if !states.apply(t, x.Op, x.Node, false) {
				t.Fatalf("line %d: the service refused to forget %s", line, x.Node)
			}
			forgotten = append(forgotten, x.Node)
			ok = domain.Forget(&c, x.Node)
		case "node_heartbeat", "node_lapse", "node_missing", "node_timeout", "node_fail", "node_admit", "forget_refused":
			ok = states.apply(t, x.Op, x.Node, slices.Contains(forgotten, x.Node))
			if state, alive := states.state(t, x.Node); state != x.Status.State || alive != x.Status.Alive {
				t.Fatalf("line %d: after %s: %s, alive %v; the Rust model says %+v", line, x.Op, state, alive, x.Status)
			}
		case "change_isr":
			change := domain.IdentityIsrChange{
				ExpectedVer:           x.ExpectedVer,
				NewISR:                vectorRefs(t, x.NewISR),
				ExpectedMoveOperation: vectorOperation(x.Operation),
			}
			if x.NewReplicas != nil {
				change.ChangeReplicas, change.NewReplicas = true, vectorRefs(t, *x.NewReplicas)
			}
			chunks, changes := []domain.IdentityChunk{c}, []domain.IdentityIsrChange{change}
			if ok = domain.CheckIdentityIsrChange(&h, chunks, h.Epoch, changes); ok {
				domain.ApplyIdentityIsrChange(chunks, changes)
				c = chunks[0]
				// As the service does: a drop releases no store of a forgotten node.
				for _, node := range forgotten {
					domain.Forget(&c, node)
				}
			}
		case "attach":
			h.Attach(x.Node)
		case "publish":
			h.Publish(x.Node)
		case "restart":
			ok = h.Restart(x.Node)
		case "unhold":
			ok = h.Unhold(x.Node)
		case "attach_maintenance":
			ok = h.AttachMaintenance(x.Node)
		case "start_maintenance":
			ok = h.StartMaintenance(x.Node)
		case "end_maintenance":
			ok = h.EndMaintenance(x.Node, x.Epoch)
		default:
			t.Fatalf("line %d: op %q", line, x.Op)
		}
		if err == nil {
			err = c.Validate(uint32(len(c.ReplicaRefs)))
		}
		if err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		if ok != x.Applied {
			t.Fatalf("line %d: %s applied %v, the Rust model says %v", line, x.Op, ok, x.Applied)
		}
		if ok {
			applied[x.Op]++
		} else {
			refused[x.Op]++
		}
		if h.Epoch != x.After.Epoch || h.Target != x.After.Target || h.Hold != x.After.Hold {
			t.Fatalf("line %d: after %s: epoch %d target %q hold %q, want %d %q %q", line, x.Op,
				h.Epoch, h.Target, h.Hold, x.After.Epoch, x.After.Target, x.After.Hold)
		}
		want := c
		want.ReplicaRefs, want.ISRRefs = vectorRefs(t, x.After.Replicas), vectorRefs(t, x.After.ISR)
		want.ReleasedRefs, want.InitialPendingRefs = vectorRefs(t, x.After.Released), vectorRefs(t, x.After.Pending)
		want.ISRVer = x.After.ISRVer
		want.MovingFromRef, want.MovingToRef, want.MoveOperation, want.MoveKind = nil, nil, "", ""
		if m := x.After.Moving; m != nil {
			from, to := vectorRef(t, m.From), vectorRef(t, m.To)
			want.MovingFromRef, want.MovingToRef, want.MoveOperation = &from, &to, vectorOperation(m.Operation)
			want.MoveKind = domain.MoveKindMove
			if m.Replacement {
				want.MoveKind = domain.MoveKindReplacement
			}
		}
		got := c
		got.ReleasedRefs = append([]domain.ReplicaRef{}, c.ReleasedRefs...)
		got.InitialPendingRefs = append([]domain.ReplicaRef{}, c.InitialPendingRefs...)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("line %d: after %s:\n%+v\nwant\n%+v", line, x.Op, got, want)
		}
		for name, want := range x.After.Roles {
			role := ""
			if row, err := assignmentFor(h, c, 0, vectorRef(t, name)); err == nil {
				role = strings.TrimPrefix(row.Role.String(), "ROLE_")
			}
			if role != want {
				t.Fatalf("line %d: %s is granted %q, the Rust model says %q", line, name, role, want)
			}
			roles[role]++
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	for op, least := range map[string]int{"move": 100, "replace": 50, "confirm": 100, "change_isr": 500,
		"restart": 20, "unhold": 20, "attach_maintenance": 20, "start_maintenance": 20, "end_maintenance": 20} {
		if applied[op] < least || refused[op] < least {
			t.Errorf("too few %s vectors: %d applied, %d refused", op, applied[op], refused[op])
		}
	}
	// A lapse, a timeout and an admit are also refused; a heartbeat never is.
	for op, least := range map[string][2]int{"node_heartbeat": {200, 0}, "node_lapse": {100, 200}, "node_missing": {40, 500},
		"node_timeout": {25, 200}, "node_fail": {100, 20}, "node_admit": {25, 100}, "forget_refused": {0, 40}} {
		if applied[op] < least[0] || refused[op] < least[1] {
			t.Errorf("too few %s vectors: %d applied, %d refused", op, applied[op], refused[op])
		}
	}
	if failedMoves < 5 || forgottenBeats < 1 {
		t.Errorf("too few moves that only the destination's failure refuses: %d; heartbeats of a forgotten node: %d", failedMoves, forgottenBeats)
	}
	for _, role := range []string{"INITIAL", "MEMBER", "REJOIN", "MOVE_DEST", "REPLACEMENT_DEST", "NOT_HELD"} {
		if roles[role] < 20 {
			t.Errorf("too few grants of role %q: %d", role, roles[role])
		}
	}
	t.Logf("%d moves refused for a failed destination alone, %d heartbeats of a forgotten node", failedMoves, forgottenBeats)
	t.Logf("applied %v, refused %v, roles %v", applied, refused, roles)
}
