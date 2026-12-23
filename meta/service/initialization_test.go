package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
)

const initOp = "12345678-1234-4234-8234-123456789abc"

var initKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{79}, 32))

func deleteExistingInitialization(t *testing.T, b kv.KV) {
	t.Helper()
	_, found, err := b.Get(context.Background(), volumeKey("init"))
	if err != nil {
		t.Fatal(err)
	}
	if found {
		deleteAndConfirm(t, newTestService(t, b, Options{}), "init", "a", "b")
	}
}

func initializationFixture(t *testing.T, backend kv.KV) (*Service, *metav1.InitializationRequest) {
	t.Helper()
	s := newTestService(t, backend, Options{TokenKey: initKey})
	addNodes(t, s, "a", "b")
	c, err := s.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: "init", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, UseProfile: metav1.UseProfile_USE_PROFILE_EXT4})
	if err != nil {
		t.Fatal(err)
	}
	first := c.Volume.Initialization.FirstEpoch
	p, err := s.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: "init", Node: "a", FirstEpoch: first, Profile: metav1.UseProfile_USE_PROFILE_EXT4})
	if err != nil {
		t.Fatal(err)
	}
	return s, &metav1.InitializationRequest{Volume: "init", FirstEpoch: first, Node: "a", Operation: initOp, ExpectedEpoch: p.Volume.Epoch, TargetNonce: bytes.Repeat([]byte{7}, 32)}
}

func reserveInitialization(t *testing.T, s *Service, r *metav1.InitializationRequest) *metav1.InitializationResponse {
	t.Helper()
	out, err := s.ReserveInitialization(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	r.ExpectedEpoch = out.Epoch
	return out
}

func verifyInitCredentials(t *testing.T, out *metav1.InitializationResponse, r *metav1.InitializationRequest) {
	t.Helper()
	c := out.GetCredentials()
	pub := initKey.Public().(ed25519.PublicKey)
	claims, err := captoken.Verify(pub, c.GetReplicaToken())
	if err != nil || claims.Volume != r.Volume || claims.FirstEpoch != r.FirstEpoch || claims.Epoch != out.Epoch || claims.Node != r.Node {
		t.Fatalf("FLCT: %+v %v", claims, err)
	}
	i, err := captoken.VerifyInitialization(pub, c.GetInitializerTicket())
	if err != nil || i.Volume != r.Volume || i.FirstEpoch != r.FirstEpoch || i.Epoch != out.Epoch || i.Node != r.Node || i.Operation != r.Operation || i.Profile != 2 {
		t.Fatalf("FLCI: %+v %v", i, err)
	}
	if _, err := captoken.VerifyHandoff(pub, captoken.HandoffInitialization, r.TargetNonce, c.ReplicaToken, c.TargetHandoff); err != nil {
		t.Fatal(err)
	}
	if _, err := captoken.VerifyHandoff(pub, captoken.HandoffNormal, r.TargetNonce, c.ReplicaToken, c.TargetHandoff); err == nil {
		t.Fatal("private handoff accepted as ordinary")
	}
}

func TestInitializationLifecycleRPC(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		ctx := context.Background()
		out := reserveInitialization(t, s, r)
		verifyInitCredentials(t, out, r)
		before := header(t, b, r.Volume)
		entry, _, _ := b.Get(ctx, volumeKey(r.Volume))
		recovery, err := s.ReserveInitialization(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		verifyInitCredentials(t, recovery, r)
		after, _, _ := b.Get(ctx, entry.Key)
		if !bytes.Equal(entry.Value, after.Value) || entry.Rev != after.Rev {
			t.Fatal("recovery changed header")
		}
		read := proto.Clone(r).(*metav1.InitializationRequest)
		read.ExpectedEpoch = 0
		read.TargetNonce = nil
		get, err := s.GetInitialization(ctx, read)
		if err != nil || get.Credentials != nil || get.Epoch != r.ExpectedEpoch {
			t.Fatalf("Get0: %+v %v", get, err)
		}
		for _, change := range []func(*metav1.InitializationRequest){func(x *metav1.InitializationRequest) { x.TargetNonce = bytes.Repeat([]byte{8}, 32) }, func(x *metav1.InitializationRequest) { x.ExpectedEpoch-- }, func(x *metav1.InitializationRequest) { x.FirstEpoch++ }, func(x *metav1.InitializationRequest) { x.Node = "b" }, func(x *metav1.InitializationRequest) { x.Operation = "22345678-1234-4234-8234-123456789abc" }} {
			x := proto.Clone(r).(*metav1.InitializationRequest)
			change(x)
			if v, e := s.ReserveInitialization(ctx, x); v != nil || code(e) != codes.FailedPrecondition {
				t.Fatalf("bad recovery: %+v %v", v, e)
			}
		}
		start, err := s.StartInitialization(ctx, r)
		if err != nil || start.Credentials != nil {
			t.Fatalf("Start: %+v %v", start, err)
		}
		if v, e := s.StartInitialization(ctx, r); v != nil || code(e) != codes.FailedPrecondition {
			t.Fatalf("duplicate Start: %+v %v", v, e)
		}
		if v, e := s.ReserveInitialization(ctx, r); v != nil || code(e) != codes.FailedPrecondition {
			t.Fatalf("Started credentials: %+v %v", v, e)
		}
		finish, err := s.FinishInitialization(ctx, r)
		if err != nil || finish.Volume.Initialization.State != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
			t.Fatalf("Finish: %+v %v", finish, err)
		}
		finished := header(t, b, r.Volume)
		if finished.Use.Operation != before.Use.Operation || finished.Use.Epoch != before.Use.Epoch || !bytes.Equal(finished.Use.TargetNonce, before.Use.TargetNonce) {
			t.Fatal("Finish erased history")
		}
		if _, err := s.FinishInitialization(ctx, r); err != nil {
			t.Fatal(err)
		}
		att, err := s.Attach(ctx, &metav1.AttachRequest{Volume: r.Volume, Node: r.Node, OnlyIfTarget: true, UseProfile: metav1.UseProfile_USE_PROFILE_EXT4, TargetNonce: r.TargetNonce})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := captoken.VerifyHandoff(initKey.Public().(ed25519.PublicKey), captoken.HandoffNormal, r.TargetNonce, att.Token, att.TargetHandoff); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FinishInitialization(ctx, r); code(err) != codes.FailedPrecondition {
			t.Fatalf("stale Finish: %v", err)
		}
		r.ExpectedEpoch = att.Volume.Epoch
		if _, err := s.FinishInitialization(ctx, r); err != nil {
			t.Fatal(err)
		}
		if h := header(t, b, r.Volume); h.Use.Epoch != before.Use.Epoch {
			t.Fatal("history epoch replaced")
		}
		att, err = s.Attach(ctx, &metav1.AttachRequest{Volume: r.Volume, Node: "b", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4})
		if err != nil {
			t.Fatal(err)
		}
		r.ExpectedEpoch = att.Volume.Epoch
		if _, err := s.FinishInitialization(ctx, r); code(err) != codes.FailedPrecondition {
			t.Fatalf("old node Finish: %v", err)
		}
		retry, err := s.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: r.Volume, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, UseProfile: 2})
		if err != nil || retry.Volume.Initialization.State != 5 || retry.Volume.Initialization.Epoch != before.Use.Epoch || retry.Volume.Epoch != att.Volume.Epoch {
			t.Fatalf("create retry reset history: %v", err)
		}
	})
}

func TestInitializationLostReplies(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		for _, method := range []string{"reserve", "start", "finish"} {
			t.Run(method, func(t *testing.T) {
				deleteExistingInitialization(t, b)
				store := &scheduledKV{KV: b}
				s, r := initializationFixture(t, store)
				if method != "reserve" {
					reserveInitialization(t, s, r)
				}
				if method == "finish" {
					if _, e := s.StartInitialization(context.Background(), r); e != nil {
						t.Fatal(e)
					}
				}
				prior := r.ExpectedEpoch
				applied := false
				store.txnRev = func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
					store.txnRev = nil
					rev, ok, e := b.TxnRev(ctx, cmps, ops)
					if e != nil || !ok {
						t.Fatalf("expected applied CAS: %v %v", ok, e)
					}
					applied = true
					return rev, false, status.Error(codes.Unavailable, "lost reply")
				}
				var err error
				switch method {
				case "reserve":
					v, e := s.ReserveInitialization(context.Background(), r)
					err = e
					if v != nil {
						t.Fatal("ambiguous Reserve credential")
					}
				case "start":
					v, e := s.StartInitialization(context.Background(), r)
					err = e
					if v != nil {
						t.Fatal("ambiguous Start permission")
					}
				case "finish":
					v, e := s.FinishInitialization(context.Background(), r)
					err = e
					if v != nil {
						t.Fatal("ambiguous Finish reply")
					}
				}
				if !applied || code(err) != codes.Unavailable {
					t.Fatalf("injection: %v %v", applied, err)
				}
				read := proto.Clone(r).(*metav1.InitializationRequest)
				read.ExpectedEpoch = 0
				get, e := s.GetInitialization(context.Background(), read)
				if e != nil || get.Credentials != nil {
					t.Fatalf("readback: %+v %v", get, e)
				}
				switch method {
				case "reserve":
					if v, e := s.ReserveInitialization(context.Background(), r); v != nil || code(e) != codes.FailedPrecondition {
						t.Fatalf("stale Reserve: %+v %v", v, e)
					}
					r.ExpectedEpoch = get.Epoch
					verifyInitCredentials(t, reserveInitialization(t, s, r), r)
					if r.ExpectedEpoch != prior+1 {
						t.Fatal("second reservation")
					}
				case "start":
					if v, e := s.StartInitialization(context.Background(), r); v != nil || code(e) != codes.FailedPrecondition {
						t.Fatalf("reissued Start: %+v %v", v, e)
					}
				case "finish":
					if _, e := s.FinishInitialization(context.Background(), r); e != nil {
						t.Fatal(e)
					}
				}
			})
		}
	})
}

func TestInitializationConcurrentCAS(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		reserveInitialization(t, s, r)
		// Both callers receive the same real header revision before either may commit.
		arrived := make(chan struct{}, 2)
		release := make(chan struct{})
		store := &scheduledKV{KV: b}
		store.txnRev = func(ctx context.Context, c []kv.Cmp, o []kv.Op) (int64, bool, error) {
			arrived <- struct{}{}
			<-release
			return b.TxnRev(ctx, c, o)
		}
		s.kv = store
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.StartInitialization(context.Background(), proto.Clone(r).(*metav1.InitializationRequest))
				results <- err
			}()
		}
		<-arrived
		<-arrived
		close(release)
		wg.Wait()
		close(results)
		wins, aborts := 0, 0
		for e := range results {
			switch code(e) {
			case codes.OK:
				wins++
			case codes.Aborted:
				aborts++
			default:
				t.Fatal(e)
			}
		}
		if wins != 1 || aborts != 1 || header(t, b, r.Volume).Use.State != domain.UseStarted {
			t.Fatalf("winners%d aborts%d", wins, aborts)
		}
	})
}

// Every new method, including compare-only recovery, must reject a stale snapshot.
func TestInitializationLifecycleFences(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		for _, method := range []string{"prepare", "reserve", "recover", "get", "start", "finish"} {
			for _, change := range []string{"revision", "tombstone", "deleting", "creating", "incarnation", "target"} {
				t.Run(method+"/"+change, func(t *testing.T) {
					deleteExistingInitialization(t, b)
					store := &scheduledKV{KV: b}
					s, r := initializationFixture(t, store)
					if method != "prepare" && method != "reserve" {
						reserveInitialization(t, s, r)
					}
					if method == "finish" {
						if _, e := s.StartInitialization(context.Background(), r); e != nil {
							t.Fatal(e)
						}
					}
					before := header(t, b, r.Volume)
					injected := false
					hook := func() {
						if injected {
							return
						}
						injected = true
						h := before
						switch change {
						case "tombstone":
							writeTestOps(t, b, kv.Op{Key: tombstoneKey(r.Volume), Value: []byte(`{"nodes":["a"]}`)})
							return
						case "deleting":
							h.Deleting = true
						case "creating":
							h.Creating = true
						case "incarnation":
							h.FirstEpoch++
						case "target":
							h.Target = "b"
						}
						writeTestHeader(t, b, h)
					}
					store.txnRev = func(ctx context.Context, c []kv.Cmp, o []kv.Op) (int64, bool, error) {
						hook()
						return b.TxnRev(ctx, c, o)
					}
					store.txn = func(ctx context.Context, c []kv.Cmp, o []kv.Op) (bool, error) { hook(); return b.Txn(ctx, c, o) }
					var out any
					var err error
					switch method {
					case "prepare":
						out, err = s.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: r.Volume, Node: r.Node, FirstEpoch: r.FirstEpoch, Profile: 2})
					case "reserve", "recover":
						out, err = s.ReserveInitialization(context.Background(), r)
					case "get":
						out, err = s.GetInitialization(context.Background(), r)
					case "start":
						out, err = s.StartInitialization(context.Background(), r)
					case "finish":
						out, err = s.FinishInitialization(context.Background(), r)
					}
					if !injected || code(err) != codes.Aborted || !reflect.ValueOf(out).IsNil() {
						t.Fatalf("fence: injected%v out%v err%v", injected, out, err)
					}
					writeTestOps(t, b, kv.Op{Key: tombstoneKey(r.Volume), Delete: true})
					writeTestHeader(t, b, before)
				})
			}
		}
	})
}

func TestPrepareAfterInitializationRace(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		ctx := context.Background()
		fresh, e := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: r.Volume})
		if e != nil {
			t.Fatal(e)
		}
		reserveInitialization(t, s, r)
		if _, e = s.StartInitialization(ctx, r); e != nil {
			t.Fatal(e)
		}
		if _, e = s.FinishInitialization(ctx, r); e != nil {
			t.Fatal(e)
		}
		att, e := s.Attach(ctx, &metav1.AttachRequest{Volume: r.Volume, Node: r.Node, UseProfile: 2, TargetNonce: r.TargetNonce})
		if e != nil {
			t.Fatal(e)
		}
		entry, _, _ := b.Get(ctx, volumeKey(r.Volume))
		prepared, e := s.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: r.Volume, Node: r.Node, FirstEpoch: fresh.Volume.Initialization.FirstEpoch, Profile: 2})
		after, _, _ := b.Get(ctx, entry.Key)
		if e != nil || prepared.Volume.Epoch != att.Volume.Epoch || entry.Rev != after.Rev || !bytes.Equal(entry.Value, after.Value) {
			t.Fatalf("late Prepare deposed target: %+v %v", prepared, e)
		}
	})
}

func TestInitializationDeleteRecreateAndStoppedContext(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, old := initializationFixture(t, b)
		reserveInitialization(t, s, old)
		deleteAndConfirm(t, s, old.Volume, "a", "b")
		s, current := initializationFixture(t, b)
		if old.FirstEpoch == current.FirstEpoch {
			t.Fatal("recreated incarnation reused")
		}
		for _, call := range []func(context.Context, *metav1.InitializationRequest) error{
			func(c context.Context, r *metav1.InitializationRequest) error {
				v, e := s.ReserveInitialization(c, r)
				if v != nil {
					t.Fatal("stale Reserve returned authority")
				}
				return e
			},
			func(c context.Context, r *metav1.InitializationRequest) error {
				v, e := s.GetInitialization(c, r)
				if v != nil {
					t.Fatal("stale Get returned view")
				}
				return e
			},
			func(c context.Context, r *metav1.InitializationRequest) error {
				v, e := s.StartInitialization(c, r)
				if v != nil {
					t.Fatal("stale Start returned permission")
				}
				return e
			},
			func(c context.Context, r *metav1.InitializationRequest) error {
				v, e := s.FinishInitialization(c, r)
				if v != nil {
					t.Fatal("stale Finish returned view")
				}
				return e
			},
		} {
			if e := call(context.Background(), old); code(e) != codes.FailedPrecondition {
				t.Fatal(e)
			}
		}
		if _, e := s.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: old.Volume, Node: old.Node, FirstEpoch: old.FirstEpoch, Profile: 2}); code(e) != codes.FailedPrecondition {
			t.Fatal(e)
		}
		before, _, _ := b.Get(context.Background(), volumeKey(current.Volume))
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		deadline, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer stop()
		for _, ctx := range []context.Context{canceled, deadline} {
			out, e := s.ReserveInitialization(ctx, current)
			if out != nil || code(e) != status.Code(status.FromContextError(ctx.Err()).Err()) {
				t.Fatalf("stopped Reserve: %+v %v", out, e)
			}
		}
		after, _, _ := b.Get(context.Background(), before.Key)
		if before.Rev != after.Rev || !bytes.Equal(before.Value, after.Value) {
			t.Fatal("stale/stopped request changed replacement")
		}
	})
}

func TestInitializationKnownCommitResponseFailure(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		for _, method := range []string{"reserve", "start", "finish"} {
			t.Run(method, func(t *testing.T) {
				deleteExistingInitialization(t, b)
				store := &scheduledKV{KV: b}
				s, r := initializationFixture(t, store)
				if method != "reserve" {
					reserveInitialization(t, s, r)
				}
				if method == "finish" {
					if _, e := s.StartInitialization(context.Background(), r); e != nil {
						t.Fatal(e)
					}
				}
				applied := false
				store.txnRev = func(c context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
					rev, ok, e := b.TxnRev(c, cmps, ops)
					if ok && e == nil {
						applied = true
					}
					return rev, ok, e
				}
				store.list = func(c context.Context, key string) ([]kv.Entry, error) {
					if applied {
						return nil, status.Error(codes.Unavailable, "postcommit prefix unavailable")
					}
					return b.List(c, key)
				}
				var e error
				switch method {
				case "reserve":
					v, err := s.ReserveInitialization(context.Background(), r)
					e = err
					if v != nil {
						t.Fatal("partial Reserve")
					}
				case "start":
					v, err := s.StartInitialization(context.Background(), r)
					e = err
					if v != nil {
						t.Fatal("partial Start")
					}
				case "finish":
					v, err := s.FinishInitialization(context.Background(), r)
					e = err
					if v != nil {
						t.Fatal("partial Finish")
					}
				}
				if !applied || code(e) != codes.Unavailable || !strings.Contains(e.Error(), "committed") {
					t.Fatalf("committed error: %v", e)
				}
				store.list = nil
				h := header(t, b, r.Volume)
				want := domain.UseReserved
				if method == "start" {
					want = domain.UseStarted
				}
				if method == "finish" {
					want = domain.UseReadyFs
				}
				if h.Use.State != want {
					t.Fatal("rolled back authority")
				}
				if method == "start" {
					if v, e := s.StartInitialization(context.Background(), r); v != nil || code(e) != codes.FailedPrecondition {
						t.Fatalf("read failure regranted Start: %+v %v", v, e)
					}
				}
			})
		}
	})
}

func TestOrdinaryUnlessTargetUseAdmission(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		for _, state := range []domain.UseState{domain.UseUnknown, domain.UseSealedRaw, domain.UseFreshFs, domain.UseReserved, domain.UseStarted, domain.UseReadyFs} {
			for _, profile := range []metav1.UseProfile{0, 1, 2} {
				t.Run(fmt.Sprintf("s%d/p%d", state, profile), func(t *testing.T) {
					h := header(t, b, r.Volume)
					h.Epoch = ^uint64(0)
					h.Use = &domain.UseAuthority{Schema: 1, State: state}
					switch state {
					case domain.UseSealedRaw:
						h.Use.Profile = 1
					case domain.UseFreshFs, domain.UseReserved, domain.UseStarted, domain.UseReadyFs:
						h.Use.Profile = 2
					}
					if state == domain.UseReserved || state == domain.UseStarted {
						h.Use.Operation = initOp
						h.Use.Node = "a"
						h.Use.Epoch = h.Epoch
						h.Use.TargetNonce = bytes.Clone(r.TargetNonce)
					}
					writeTestHeader(t, b, h)
					before, _, _ := b.Get(context.Background(), volumeKey(r.Volume))
					out, e := s.Attach(context.Background(), &metav1.AttachRequest{Volume: r.Volume, Node: "a", UnlessTarget: true, UseProfile: profile})
					mode := profile
					if mode == 0 {
						mode = 1
					}
					want := state == domain.UseUnknown || state == domain.UseSealedRaw && mode == 1 || state == domain.UseReadyFs && mode == 2
					if (e == nil) != want {
						t.Fatalf("admission: %+v %v", out, e)
					}
					after, _, _ := b.Get(context.Background(), before.Key)
					if !want {
						if out != nil || code(e) != codes.FailedPrecondition || !bytes.Equal(before.Value, after.Value) || before.Rev != after.Rev {
							t.Fatalf("private shortcut: %+v %v", out, e)
						}
					} else {
						if len(out.Token) != 0 || len(out.TargetHandoff) != 0 || out.Volume.Epoch != ^uint64(0) {
							t.Fatal("shortcut issued/advanced")
						}
						if state != domain.UseUnknown && (before.Rev != after.Rev || !bytes.Equal(before.Value, after.Value)) {
							t.Fatal("normal no-op wrote")
						}
						if state == domain.UseUnknown && header(t, b, r.Volume).Use.Profile != domain.UseProfile(mode) {
							t.Fatal("Unknown not sealed")
						}
					}
				})
			}
		}
	})
}

// The oracle consumes actual applied raw header values, never a service planner or response view.
func authorityHistory(t *testing.T, h *headerHistory, after int64) []domain.Header {
	t.Helper()
	revs := h.appliedAfter(t, after)
	keys := make([]int64, 0, len(revs))
	for r := range revs {
		keys = append(keys, r)
	}
	slices.Sort(keys)
	var out []domain.Header
	for _, r := range keys {
		var raw []byte
		if h.client == nil {
			h.mu.Lock()
			raw = bytes.Clone(h.values[r])
			h.mu.Unlock()
		} else {
			got, e := h.client.Get(context.Background(), h.key, clientv3.WithRev(r))
			if e != nil || len(got.Kvs) != 1 {
				t.Fatalf("history %d: %+v %v", r, got, e)
			}
			raw = got.Kvs[0].Value
		}
		var v domain.Header
		if e := json.Unmarshal(raw, &v); e != nil {
			t.Fatal(e)
		}
		out = append(out, v)
	}
	return out
}

func ordinaryIssuanceViolation(pub ed25519.PublicKey, history []domain.Header, token, handoff, nonce []byte) error {
	if len(token) == 0 && len(handoff) == 0 {
		return nil
	}
	c, e := captoken.Verify(pub, token)
	if e != nil {
		return e
	}
	if _, e = captoken.VerifyHandoff(pub, captoken.HandoffNormal, nonce, token, handoff); e != nil {
		return e
	}
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if h.ID == c.Volume && h.FirstEpoch == c.FirstEpoch && h.Epoch == c.Epoch && h.Target == c.Node {
			if h.Use != nil && (h.Use.State == 2 || h.Use.State == 3 || h.Use.State == 4) {
				return fmt.Errorf("NoPublicInitAdmission: state%d", h.Use.State)
			}
			return nil
		}
	}
	return fmt.Errorf("credential has no applied authority")
}

func TestNoPublicInitializationCredentialIssuance(t *testing.T) {
	headerHistoryBackends(t, volumeKey("init"), func(t *testing.T, b *headerHistory) {
		s, r := initializationFixture(t, b)
		initial := b.revision(t)
		history := []domain.Header{header(t, b, r.Volume)}
		pub := initKey.Public().(ed25519.PublicKey)
		for _, state := range []domain.UseState{domain.UseFreshFs, domain.UseReserved, domain.UseStarted} {
			if state == domain.UseReserved {
				verifyInitCredentials(t, reserveInitialization(t, s, r), r)
			}
			if state == domain.UseStarted {
				if _, e := s.StartInitialization(context.Background(), r); e != nil {
					t.Fatal(e)
				}
			}
			for _, req := range []*metav1.AttachRequest{{Volume: r.Volume, Node: r.Node, UseProfile: 2, TargetNonce: r.TargetNonce}, {Volume: r.Volume, Node: r.Node, UseProfile: 2, OnlyIfTarget: true, TargetNonce: r.TargetNonce}, {Volume: r.Volume, Node: r.Node, UnlessTarget: true}, {Volume: r.Volume, Node: r.Node}} {
				out, e := s.Attach(context.Background(), req)
				history = append(history[:1], authorityHistory(t, b, initial)...)
				if out != nil {
					if violation := ordinaryIssuanceViolation(pub, history, out.Token, out.TargetHandoff, r.TargetNonce); violation != nil {
						t.Fatal(violation)
					}
				}
				if out != nil || code(e) != codes.FailedPrecondition {
					t.Fatalf("private ordinary path: %+v %v", out, e)
				}
			}
			// Prove the oracle catches real signed forbidden issuance without a production bypass.
			h := header(t, b, r.Volume)
			tok, e := captoken.Sign(initKey, captoken.Claims{Volume: h.ID, FirstEpoch: h.FirstEpoch, Epoch: h.Epoch, Node: h.Target})
			if e != nil {
				t.Fatal(e)
			}
			handoff, e := captoken.SignHandoff(initKey, captoken.HandoffNormal, r.TargetNonce, tok)
			if e != nil {
				t.Fatal(e)
			}
			if e := ordinaryIssuanceViolation(pub, history, tok, handoff, r.TargetNonce); e == nil || !strings.Contains(e.Error(), "NoPublicInitAdmission") {
				t.Fatalf("oracle missed state%d: %v", state, e)
			}
		}
		if _, e := s.FinishInitialization(context.Background(), r); e != nil {
			t.Fatal(e)
		}
		out, e := s.Attach(context.Background(), &metav1.AttachRequest{Volume: r.Volume, Node: r.Node, UseProfile: 2, TargetNonce: r.TargetNonce})
		if e != nil {
			t.Fatal(e)
		}
		history = append(history[:1], authorityHistory(t, b, initial)...)
		if e := ordinaryIssuanceViolation(pub, history, out.Token, out.TargetHandoff, r.TargetNonce); e != nil {
			t.Fatal(e)
		}
	})
}

func TestInitializationIssuanceHistoryIncludesLostCommit(t *testing.T) {
	headerHistoryBackends(t, volumeKey("init"), func(t *testing.T, b *headerHistory) {
		s, r := initializationFixture(t, b)
		initial := b.revision(t)
		store := &scheduledKV{KV: b}
		s.kv = store
		store.txnRev = func(c context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
			store.txnRev = nil
			rev, ok, e := b.TxnRev(c, cmps, ops)
			if !ok || e != nil {
				t.Fatalf("commit: %v %v", ok, e)
			}
			return rev, false, status.Error(codes.Unavailable, "lost applied reply")
		}
		if v, e := s.ReserveInitialization(context.Background(), r); v != nil || code(e) != codes.Unavailable {
			t.Fatalf("ambiguous issuance: %+v %v", v, e)
		}
		history := authorityHistory(t, b, initial)
		if len(history) != 1 || history[0].Use.State != domain.UseReserved || history[0].Use.Operation != r.Operation || history[0].Epoch != r.ExpectedEpoch+1 {
			t.Fatalf("lost application missing: %+v", history)
		}
		read := proto.Clone(r).(*metav1.InitializationRequest)
		read.ExpectedEpoch = 0
		get, e := s.GetInitialization(context.Background(), read)
		if e != nil || get.Credentials != nil {
			t.Fatalf("readback: %+v %v", get, e)
		}
		r.ExpectedEpoch = get.Epoch
		verifyInitCredentials(t, reserveInitialization(t, s, r), r)
		after := authorityHistory(t, b, initial)
		if len(after) != 1 {
			t.Fatalf("recovery fabricated authority revisions: %d", len(after))
		}
		if v, e := s.Attach(context.Background(), &metav1.AttachRequest{Volume: r.Volume, Node: r.Node, OnlyIfTarget: true, UseProfile: 2, TargetNonce: r.TargetNonce}); v != nil || code(e) != codes.FailedPrecondition {
			t.Fatalf("lost reply leaked ordinary issuance: %+v %v", v, e)
		}
	})
}
