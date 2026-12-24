package drain

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/relocate"
)

// How a drain treats nodes by their state (docs/issues/45, S7).

var replicaOn = relocate.ReplicaOn

// listed is a server interceptor that lists nodes with the states and reasons set in it.
type listed map[string]*metav1.Node

func (s listed) option() grpc.ServerOption {
	return grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		r, err := h(ctx, req)
		if nodes, ok := r.(*metav1.ListNodesResponse); ok && err == nil {
			for _, n := range nodes.GetNodes() {
				if as := s[n.GetId()]; as != nil {
					n.State, n.StateReason = as.State, as.StateReason
				}
			}
		}
		return r, err
	})
}

var (
	failed     = &metav1.Node{State: metav1.NodeState_NODE_STATE_FAILED, StateReason: "test"}
	unreadable = &metav1.Node{StateReason: "the state record cannot be read"}
	// As listed by a service older than the states.
	older = &metav1.Node{}
)

// S7: a failed node, or one whose state cannot be read, is no destination, though alive and the
// least loaded. One without a state is.
func TestDrainPassesOverAFailedDestination(t *testing.T) {
	for _, x := range []struct {
		name string
		as   *metav1.Node
		want string
	}{{"failed", failed, "d"}, {"unreadable", unreadable, "d"}, {"older service", older, "c"}} {
		t.Run(x.name, func(t *testing.T) {
			states := listed{}
			c, _, store := client(t, states.option())
			for _, n := range []string{"a", "b", "c", "d"} {
				addNode(t, c, n, nil)
			}
			createOn(t, c, store, "v", "node", "strict", 1, "a", "b")
			states["c"] = x.as
			if p := step(t, c, "b"); p.Moving != 1 {
				t.Fatalf("step: %s", p)
			}
			if got := moves(t, c, "v"); !slices.Equal(got, []string{x.want}) {
				t.Fatalf("moves to %v", got)
			}
		})
	}
	states := listed{}
	c, _, store := client(t, states.option())
	for _, n := range []string{"a", "b", "c"} {
		addNode(t, c, n, nil)
	}
	createOn(t, c, store, "v", "node", "strict", 1, "a", "b")
	states["c"] = failed
	if err := runBlocked(t, c, "b"); err.Volumes[0].Why != "no eligible node" {
		t.Fatalf("run: %v", err)
	}
}

// S7: nor does it get a new maintenance attach, though it holds the most chunks. One that stands on
// it stands, however long its copy takes.
func TestDrainMaintenanceOnAFailedNode(t *testing.T) {
	for name, as := range map[string]*metav1.Node{"failed": failed, "unreadable": unreadable} {
		t.Run(name, func(t *testing.T) {
			states := listed{}
			l := newLab(t)
			l.c, _, l.store = client(t, grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
				if r, ok := req.(*metav1.AttachMaintenanceRequest); ok {
					l.asks = append(l.asks, r.GetVolume()+" "+r.GetNode())
				}
				return h(ctx, req)
			}), states.option())
			for _, n := range []string{"a", "b", "c", "d"} {
				addNode(t, l.c, n, nil)
			}
			l.d = l.drainer("b")
			l.volume("v", 2, "a", "b", "c")
			l.volume("w", 1, "a", "b")
			if r, err := l.c.AttachMaintenance(context.Background(), &metav1.AttachMaintenanceRequest{Volume: "w", Node: "a"}); err != nil || !r.GetApplied() {
				t.Fatal(r, err)
			}
			l.mark("b", true)
			states["a"] = as
			l.step(0, []string{"v c"}, "v: maintenance on c", "w: maintenance on a")
			l.start("v", "c")
			l.start("w", "a")
			l.step(time.Hour, nil, "v: maintenance on c, no progress for 1h0m0s", "w: maintenance on a, no progress for 1h0m0s")
		})
	}
}
