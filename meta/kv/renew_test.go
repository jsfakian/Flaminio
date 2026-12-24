package kv_test

import (
	"context"
	"errors"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/kv/kvtest"
)

const (
	ttlKey  = "/owner"
	testTTL = 3 * time.Second
	// etcd deletes an expired lease's keys some time after its TTL.
	pastTTL = testTTL + 3*time.Second
)

// ttlBackends runs f on both stores, with what makes time pass on each.
func ttlBackends(t *testing.T, f func(t *testing.T, s kv.KV, wait func(time.Duration))) {
	t.Parallel()
	t.Run("mem", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		f(t, kv.NewMem(func() time.Time { return now }), func(d time.Duration) { now = now.Add(d) })
	})
	t.Run("etcd", func(t *testing.T) {
		e := kvtest.Etcd(t)
		defer e.Close()
		f(t, e, time.Sleep)
	})
}

// putAt writes key with a TTL, comparing its revision.
func putAt(t *testing.T, s kv.KV, key string, at int64, value string) int64 {
	t.Helper()
	rev, ok, err := s.TxnRev(context.Background(), []kv.Cmp{{Key: key, Rev: at}}, []kv.Op{{Key: key, Value: []byte(value), TTL: testTTL}})
	if err != nil || !ok {
		t.Fatalf("put %s at %d: %v %v", key, at, ok, err)
	}
	return rev
}

func renewed(t *testing.T, s kv.KV, key string, rev int64) {
	t.Helper()
	if err := s.Renew(context.Background(), key, rev); err != nil {
		t.Fatalf("renew %s at %d: %v", key, rev, err)
	}
}

func lost(t *testing.T, s kv.KV, key string, rev int64) {
	t.Helper()
	if err := s.Renew(context.Background(), key, rev); !errors.Is(err, kv.ErrLost) {
		t.Fatalf("renew %s at %d: %v, want ErrLost", key, rev, err)
	}
}

func absent(t *testing.T, s kv.KV, key string) {
	t.Helper()
	if e, ok, err := s.Get(context.Background(), key); ok || err != nil {
		t.Fatalf("%s is there: %+v %v", key, e, err)
	}
}

// A renewal extends the key past its TTL and leaves it as written; an expired key stays gone.
func TestRenewKeepsTheKey(t *testing.T) {
	ttlBackends(t, func(t *testing.T, s kv.KV, wait func(time.Duration)) {
		ctx := context.Background()
		rev := putAt(t, s, ttlKey, 0, "a") // no PutTTL before it: the transaction registered it
		if err := s.PutTTL(ctx, "/put", []byte("p"), testTTL); err != nil {
			t.Fatal(err)
		}
		put, _, err := s.Get(ctx, "/put")
		if err != nil {
			t.Fatal(err)
		}
		for range 8 {
			wait(time.Second)
			renewed(t, s, ttlKey, rev)
			renewed(t, s, "/put", put.Rev)
		}
		if e, ok, err := s.Get(ctx, ttlKey); err != nil || !ok || e.Rev != rev || string(e.Value) != "a" {
			t.Fatalf("renewed key: %+v %v %v, want revision %d", e, ok, err, rev)
		}
		wait(pastTTL)
		lost(t, s, ttlKey, rev)
		absent(t, s, ttlKey)
		// The expired registration does not stop the next put.
		renewed(t, s, ttlKey, putAt(t, s, ttlKey, 0, "b"))
	})
}

// A renewal at a revision that was replaced is lost, and does not prolong the new entry.
func TestRenewAtAnOldRevision(t *testing.T) {
	ttlBackends(t, func(t *testing.T, s kv.KV, wait func(time.Duration)) {
		old := putAt(t, s, ttlKey, 0, "a")
		cur := putAt(t, s, ttlKey, old, "b")
		renewed(t, s, ttlKey, cur)
		for range 6 {
			lost(t, s, ttlKey, old)
			wait(time.Second)
		}
		absent(t, s, ttlKey)
	})
}

func TestRenewNeedsATTLPut(t *testing.T) {
	backends(t, func(t *testing.T, s kv.KV) {
		ctx := context.Background()
		lost(t, s, "/none", 0)
		rev, ok, err := s.TxnRev(ctx, nil, []kv.Op{{Key: "/plain", Value: []byte("1")}})
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		lost(t, s, "/plain", rev)
		rev = putAt(t, s, ttlKey, 0, "a")
		if ok, err := s.Txn(ctx, nil, []kv.Op{{Key: ttlKey, Value: []byte("kept")}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		lost(t, s, ttlKey, rev)
	})
}

// A refused TTL put leaves the entry before it renewable.
func TestRefusedTTLPutKeepsTheRegistration(t *testing.T) {
	backends(t, func(t *testing.T, s kv.KV) {
		rev := putAt(t, s, ttlKey, 0, "a")
		if ok, err := s.Txn(context.Background(), []kv.Cmp{{Key: ttlKey, Rev: 0}}, []kv.Op{{Key: ttlKey, Value: []byte("b"), TTL: testTTL}}); err != nil || ok {
			t.Fatalf("stale put: %v %v", ok, err)
		}
		renewed(t, s, ttlKey, rev)
	})
}

func TestTxnTakesOneTTLPut(t *testing.T) {
	backends(t, func(t *testing.T, s kv.KV) {
		ctx := context.Background()
		two := []kv.Op{{Key: "/t1", Value: []byte("1"), TTL: testTTL}, {Key: "/t2", Value: []byte("2"), TTL: testTTL}}
		if ok, err := s.Txn(ctx, nil, two); err == nil || ok {
			t.Fatalf("two TTL puts: %v %v", ok, err)
		}
		absent(t, s, "/t1")
		absent(t, s, "/t2")
		one := []kv.Op{{Key: "/t3", Delete: true, TTL: testTTL}, {Key: "/t2", Value: []byte("2")}, two[0]}
		if ok, err := s.Txn(ctx, nil, one); err != nil || !ok {
			t.Fatalf("one TTL put, a plain put and a delete: %v %v", ok, err)
		}
	})
}

// hooks intercept a real etcd client's calls. A hook gets the call to make; nil makes it.
type hooks struct {
	clientv3.KV
	clientv3.Lease
	get       func(func() (*clientv3.GetResponse, error)) (*clientv3.GetResponse, error)
	put       func(func() (*clientv3.PutResponse, error)) (*clientv3.PutResponse, error)
	commit    func(func() (*clientv3.TxnResponse, error)) (*clientv3.TxnResponse, error)
	keepAlive func(func() (*clientv3.LeaseKeepAliveResponse, error)) (*clientv3.LeaseKeepAliveResponse, error)
	granted   []clientv3.LeaseID
	revokes   int
}

func (h *hooks) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	call := func() (*clientv3.GetResponse, error) { return h.KV.Get(ctx, key, opts...) }
	if h.get != nil {
		return h.get(call)
	}
	return call()
}

func (h *hooks) Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	call := func() (*clientv3.PutResponse, error) { return h.KV.Put(ctx, key, val, opts...) }
	if h.put != nil {
		return h.put(call)
	}
	return call()
}

func (h *hooks) Txn(ctx context.Context) clientv3.Txn { return hookTxn{h.KV.Txn(ctx), h} }

type hookTxn struct {
	clientv3.Txn
	h *hooks
}

func (x hookTxn) If(cs ...clientv3.Cmp) clientv3.Txn   { return hookTxn{x.Txn.If(cs...), x.h} }
func (x hookTxn) Then(ops ...clientv3.Op) clientv3.Txn { return hookTxn{x.Txn.Then(ops...), x.h} }

func (x hookTxn) Commit() (*clientv3.TxnResponse, error) {
	if x.h.commit != nil {
		return x.h.commit(x.Txn.Commit)
	}
	return x.Txn.Commit()
}

func (h *hooks) KeepAliveOnce(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	call := func() (*clientv3.LeaseKeepAliveResponse, error) { return h.Lease.KeepAliveOnce(ctx, id) }
	if h.keepAlive != nil {
		return h.keepAlive(call)
	}
	return call()
}

func (h *hooks) Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	r, err := h.Lease.Grant(ctx, ttl)
	if err == nil {
		h.granted = append(h.granted, r.ID)
	}
	return r, err
}

func (h *hooks) Revoke(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	h.revokes++
	return h.Lease.Revoke(ctx, id)
}

func hooked(t *testing.T) (*kv.Etcd, *hooks) {
	t.Helper()
	cl := kvtest.Start(t)
	t.Cleanup(func() { cl.KV.Close() })
	h := &hooks{KV: cl.Client.KV, Lease: cl.Client.Lease}
	cl.Client.KV, cl.Client.Lease = h, h
	return cl.KV, h
}

func registeredAt(t *testing.T, e *kv.Etcd, want int64) {
	t.Helper()
	if rev, ok := e.Registered(ttlKey); ok != (want != 0) || rev != want {
		t.Fatalf("registered at revision %d (%v), want %d", rev, ok, want)
	}
}

// The first owner's lease outlives its key, replaced by another instance or deleted: its renewal is
// lost, and does not prolong the new key.
func TestEtcdRenewByADisplacedOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cl := kvtest.Start(t)
	defer cl.KV.Close()
	h := &hooks{KV: cl.Client.KV, Lease: cl.Client.Lease}
	cl.Client.KV, cl.Client.Lease = h, h
	first, second := cl.KV, kv.NewEtcd(cl.Client)
	leaseLives := func() {
		t.Helper()
		if r, err := cl.Client.TimeToLive(ctx, h.granted[0]); err != nil || r.TTL <= 0 {
			t.Fatalf("the first owner's lease is gone: %+v %v", r, err)
		}
	}

	old := putAt(t, first, ttlKey, 0, "first")
	if ok, err := second.Txn(ctx, nil, []kv.Op{{Key: ttlKey, Delete: true}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	leaseLives()
	lost(t, first, ttlKey, old)
	registeredAt(t, first, 0)

	old = putAt(t, first, ttlKey, 0, "first")
	h.granted = h.granted[len(h.granted)-1:]
	cur := putAt(t, second, ttlKey, old, "second")
	leaseLives()
	lost(t, first, ttlKey, cur) // another instance's entry
	registeredAt(t, first, old)
	lost(t, first, ttlKey, old)
	registeredAt(t, first, 0)
	registeredAt(t, second, cur)
	renewed(t, second, ttlKey, cur)
	for range 6 {
		lost(t, first, ttlKey, old)
		time.Sleep(time.Second)
	}
	absent(t, second, ttlKey)
}

// An error that does not say the lease is gone is not a loss, and keeps the registration.
func TestEtcdRenewReturnsOtherErrors(t *testing.T) {
	ctx := context.Background()
	e, h := hooked(t)
	rev := putAt(t, e, ttlKey, 0, "a")
	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied} {
		fail := status.Error(code, "injected")
		h.get = func(func() (*clientv3.GetResponse, error)) (*clientv3.GetResponse, error) { return nil, fail }
		if err := e.Renew(ctx, ttlKey, rev); !errors.Is(err, fail) {
			t.Fatalf("read failed with %v: renew says %v", fail, err)
		}
		h.get = nil
		h.keepAlive = func(func() (*clientv3.LeaseKeepAliveResponse, error)) (*clientv3.LeaseKeepAliveResponse, error) {
			return nil, fail
		}
		if err := e.Renew(ctx, ttlKey, rev); !errors.Is(err, fail) {
			t.Fatalf("keepalive failed with %v: renew says %v", fail, err)
		}
		h.keepAlive = nil
		registeredAt(t, e, rev)
	}
	renewed(t, e, ttlKey, rev)
}

// The lease can be gone when the read before the keepalive still saw the key.
func TestEtcdRenewWithoutItsLease(t *testing.T) {
	e, h := hooked(t)
	rev := putAt(t, e, ttlKey, 0, "a")
	h.keepAlive = func(call func() (*clientv3.LeaseKeepAliveResponse, error)) (*clientv3.LeaseKeepAliveResponse, error) {
		if _, err := h.Lease.Revoke(context.Background(), h.granted[0]); err != nil {
			t.Error(err)
		}
		return call()
	}
	lost(t, e, ttlKey, rev)
	registeredAt(t, e, 0)
	absent(t, e, ttlKey)
	if len(h.granted) != 1 {
		t.Fatalf("renew granted a lease: %v", h.granted)
	}
}

// A renewal that learns late that its revision is lost leaves the registration made meanwhile.
func TestEtcdLateLossKeepsTheNewRegistration(t *testing.T) {
	ctx := context.Background()
	e, h := hooked(t)
	old := putAt(t, e, ttlKey, 0, "a")
	if ok, err := e.Txn(ctx, nil, []kv.Op{{Key: ttlKey, Delete: true}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var cur int64
	h.get = func(call func() (*clientv3.GetResponse, error)) (*clientv3.GetResponse, error) {
		h.get = nil
		r, err := call()
		cur = putAt(t, e, ttlKey, 0, "b")
		return r, err
	}
	lost(t, e, ttlKey, old)
	registeredAt(t, e, cur)
	renewed(t, e, ttlKey, cur)
}

// A refused transaction that granted a lease neither registers it nor revokes it.
func TestEtcdRefusedTTLPutLeavesItsLease(t *testing.T) {
	e, h := hooked(t)
	rev := putAt(t, e, ttlKey, 0, "a")
	h.keepAlive = func(func() (*clientv3.LeaseKeepAliveResponse, error)) (*clientv3.LeaseKeepAliveResponse, error) {
		return nil, status.Error(codes.PermissionDenied, "injected")
	}
	if ok, err := e.Txn(context.Background(), []kv.Cmp{{Key: ttlKey, Rev: 0}}, []kv.Op{{Key: ttlKey, Value: []byte("b"), TTL: testTTL}}); err != nil || ok {
		t.Fatalf("stale put: %v %v", ok, err)
	}
	h.keepAlive = nil
	if len(h.granted) != 2 || h.revokes != 0 {
		t.Fatalf("%d leases granted, %d revoked, want 2 and 0", len(h.granted), h.revokes)
	}
	registeredAt(t, e, rev)
	renewed(t, e, ttlKey, rev)
}

// A put whose answer was lost is not registered: it cannot be renewed, and the key expires.
func TestEtcdLostAnswerIsNotRenewable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, h := hooked(t)
	h.commit = func(call func() (*clientv3.TxnResponse, error)) (*clientv3.TxnResponse, error) {
		h.commit = nil
		if _, err := call(); err != nil {
			t.Error(err)
		}
		return nil, status.Error(codes.Unavailable, "answer lost")
	}
	if ok, err := e.Txn(ctx, []kv.Cmp{{Key: ttlKey, Rev: 0}}, []kv.Op{{Key: ttlKey, Value: []byte("a"), TTL: testTTL}}); err != nil || ok {
		t.Fatalf("put with its answer lost: %v %v", ok, err)
	}
	got, ok, err := e.Get(ctx, ttlKey)
	if err != nil || !ok {
		t.Fatalf("the put did not commit: %v %v", ok, err)
	}
	for range 6 {
		lost(t, e, ttlKey, got.Rev)
		time.Sleep(time.Second)
	}
	absent(t, e, ttlKey)
}

// Of two overlapping puts, the later commit stays registered though its answer came first.
func TestEtcdLaterCommitStaysRegistered(t *testing.T) {
	ctx := context.Background()
	put := func(e *kv.Etcd) error { return e.PutTTL(ctx, ttlKey, []byte("put"), testTTL) }
	txn := func(e *kv.Etcd) error {
		ok, err := e.Txn(ctx, nil, []kv.Op{{Key: ttlKey, Value: []byte("txn"), TTL: testTTL}})
		if err == nil && !ok {
			err = errors.New("not applied")
		}
		return err
	}
	for name, x := range map[string]struct{ first, second func(*kv.Etcd) error }{
		"put, put": {put, put}, "put, txn": {put, txn}, "txn, put": {txn, put}, "txn, txn": {txn, txn},
	} {
		t.Run(name, func(t *testing.T) {
			e, h := hooked(t)
			overlap := func() {
				h.put, h.commit = nil, nil
				if err := x.second(e); err != nil {
					t.Error(err)
				}
			}
			h.put = func(call func() (*clientv3.PutResponse, error)) (*clientv3.PutResponse, error) {
				r, err := call()
				overlap()
				return r, err
			}
			h.commit = func(call func() (*clientv3.TxnResponse, error)) (*clientv3.TxnResponse, error) {
				r, err := call()
				overlap()
				return r, err
			}
			if err := x.first(e); err != nil {
				t.Fatal(err)
			}
			got, ok, err := e.Get(ctx, ttlKey)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			registeredAt(t, e, got.Rev)
			renewed(t, e, ttlKey, got.Rev)
		})
	}
}
