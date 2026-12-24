package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

var errStore = errors.New("the store does not answer")

// observerKV counts and intercepts the observer's calls. A hook gets the call to make; nil makes it.
type observerKV struct {
	kv.KV
	get     func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error)
	bounded func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error)
	scan    func() error
	renew   func(call func() error) error
	clock   func(call func() (int64, bool, error)) (int64, bool, error) // the clock's writes
	txn     func(ops []kv.Op, call func() (int64, bool, error)) (int64, bool, error)
	reads   map[string]int
	writes  int // of the clock
	takes   int // tries to take the ownership
}

func (k *observerKV) Get(ctx context.Context, key string) (kv.Entry, bool, error) {
	if k.reads != nil {
		k.reads[key]++
	}
	call := func() (kv.Entry, bool, error) { return k.KV.Get(ctx, key) }
	if k.get != nil {
		return k.get(key, call)
	}
	return call()
}

func (k *observerKV) GetBounded(ctx context.Context, key string, maxBytes int) (kv.Entry, bool, error) {
	call := func() (kv.Entry, bool, error) { return k.KV.GetBounded(ctx, key, maxBytes) }
	if k.bounded != nil {
		return k.bounded(key, call)
	}
	return call()
}

func (k *observerKV) ScanKeys(ctx context.Context, prefix, after string, limit int) (kv.ScanPage, error) {
	if k.scan != nil {
		if err := k.scan(); err != nil {
			return kv.ScanPage{}, err
		}
	}
	return k.KV.ScanKeys(ctx, prefix, after, limit)
}

func (k *observerKV) Renew(ctx context.Context, key string, rev int64) error {
	call := func() error { return k.KV.Renew(ctx, key, rev) }
	if k.renew != nil {
		return k.renew(call)
	}
	return call()
}

func (k *observerKV) Txn(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
	_, ok, err := k.TxnRev(ctx, cmps, ops)
	return ok, err
}

func (k *observerKV) TxnRev(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
	call := func() (int64, bool, error) { return k.KV.TxnRev(ctx, cmps, ops) }
	if ops[0].Key == rebuildObserverKey {
		k.takes++
	}
	if len(ops) == 1 && ops[0].Key == rebuildClockKey {
		k.writes++
		if k.clock != nil {
			return k.clock(call)
		}
	}
	if k.txn != nil {
		return k.txn(ops, call)
	}
	return call()
}

// observerLab is instances on one store and one hand-driven clock. mem's TTLs run on that clock; an
// etcd's on real time, of which a test takes little.
type observerLab struct {
	t     *testing.T
	at    time.Duration
	store kv.KV
	s     *Service // the nodes' and administrators' instance
}

func newObserverLab(t *testing.T, nodes ...string) *observerLab {
	t.Helper()
	l := &observerLab{t: t}
	start := time.Now()
	l.on(kv.NewMem(func() time.Time { return start.Add(l.at) }), nodes...)
	return l
}

func (l *observerLab) on(store kv.KV, nodes ...string) {
	l.t.Helper()
	l.store = store
	l.s = newTestService(l.t, store, Options{})
	addNodes(l.t, l.s, nodes...)
}

func (l *observerLab) instance(name string) (*observer, *observerKV) {
	k := &observerKV{KV: l.store, reads: map[string]int{}}
	o := newObserver(New(k, Options{}), name)
	o.now = func() time.Duration { return l.at }
	return o, k
}

// passed is a pass, and the step it started.
func (o *observer) passed() {
	o.pass()
	o.steps.Wait()
}

func (l *observerLab) beat(nodes ...string) {
	l.t.Helper()
	for _, n := range nodes {
		if err := beat(l.s, n); err != nil {
			l.t.Fatal(err)
		}
	}
}

// ticks makes n ticks of o, one a second, with a heartbeat of each node before each.
func (l *observerLab) ticks(o *observer, n int, nodes ...string) {
	l.t.Helper()
	for range n {
		l.at += time.Second
		l.beat(nodes...)
		o.tick(context.Background())
	}
}

// run lets seconds pass as they do: a heartbeat of each node every 3 s, a tick every second, a pass
// every 5 s. It stops once done says so, and returns the seconds passed.
func (l *observerLab) run(o *observer, seconds int, done func() bool, nodes ...string) int {
	l.t.Helper()
	for i := 1; i <= seconds; i++ {
		l.at += time.Second
		if i%3 == 0 {
			l.beat(nodes...)
		}
		o.tick(context.Background())
		if i%5 == 0 {
			o.passed()
		}
		if done != nil && done() {
			return i
		}
	}
	return seconds
}

// own makes o the owner, its credit running: b is missing, a heartbeats.
func (l *observerLab) own(o *observer) {
	l.t.Helper()
	o.tick(context.Background())
	if w := o.current(); w == nil || !w.held {
		l.t.Fatal("the ownership was not taken")
	}
	o.passed()
	endLiveness(l.t, l.s, "b")
	o.passed()
	wantState(l.t, l.s, "missing", "b", stateMissing)
	l.ticks(o, 1, "a") // the first read
}

func (l *observerLab) policy(wait uint32, on bool) {
	l.t.Helper()
	if _, err := l.s.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{ExpectedRevision: uint64(revOf(l.t, l.s, rebuildPolicyKey)), WaitSeconds: wait, Enabled: on}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *observerLab) stored(when string, want time.Duration) {
	l.t.Helper()
	if c, _, err := l.s.readClock(context.Background()); err != nil || c.CreditedUs != uint64(want.Microseconds()) {
		l.t.Fatalf("%s: %d us stored, want %v: %v", when, c.CreditedUs, want, err)
	}
}

func earned(o *observer) time.Duration {
	w := o.current()
	if w == nil {
		return -1
	}
	return time.Duration(w.earned) * time.Microsecond
}

func wantEarned(t *testing.T, when string, o *observer, want time.Duration) {
	t.Helper()
	if got := earned(o); got != want {
		t.Fatalf("%s: earned %v, want %v", when, got, want)
	}
}

func messages(log []map[string]any, msg string) (n int) {
	for _, r := range log {
		if r["msg"] == msg {
			n++
		}
	}
	return n
}

// S17: one instance owns the rebuild, and another takes it only once the key is gone. The first
// owner creates the clock, a later one leaves it. Taking and losing are logged once each.
func TestRebuildOwnershipIsTakenOnce(t *testing.T) {
	l := newObserverLab(t, "a")
	log := captureLog(t)
	one, _ := l.instance("one")
	two, k := l.instance("two")
	one.tick(context.Background())
	l.stored("the first owner's clock", 0)
	clock, key := revOf(t, l.s, rebuildClockKey), revOf(t, l.s, rebuildObserverKey)
	for range 20 {
		l.ticks(one, 1)
		two.tick(context.Background())
	}
	// Not even tried: a try could renew the lease of two's own lost ownership.
	if k.takes != 0 || two.current() != nil || one.current() == nil || revOf(t, l.s, rebuildObserverKey) != key {
		t.Fatal("the ownership changed hands")
	}
	for i := range 10 { // one stops
		l.ticks(two, 1)
		if held := two.current() != nil; held != (i >= 4) {
			t.Fatalf("%d s after the last renewal: taken %v", i+1, held)
		}
	}
	one.tick(context.Background())
	if one.current() != nil || revOf(t, l.s, rebuildClockKey) != clock {
		t.Fatal("two owners, or another clock")
	}
	if taken, lost := messages(log(), "rebuild ownership taken"), messages(log(), "rebuild ownership lost"); taken != 2 || lost != 1 {
		t.Fatalf("logged %d taken, %d lost", taken, lost)
	}
}

// S2, S4: missing is recorded with the policy off, and never becomes failed; turned on, the policy
// fails at once a node missing for longer than the wait.
func TestTimeoutNeedsThePolicy(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	if err := registerStore(context.Background(), l.s, "new", "new:1", nil); err != nil {
		t.Fatal(err)
	}
	o, _ := l.instance("one")
	l.run(o, 200, nil, "a")
	n := wantState(t, l.s, "the policy off", "b", stateMissing)
	if n.StateActor != "rebuild/one" {
		t.Fatal(n)
	}
	l.policy(100, true)
	o.passed()
	wantState(t, l.s, "the policy on", "b", stateFailed)
	wantState(t, l.s, "alive", "a", stateActive)
	wantState(t, l.s, "never alive", "new", stateActive)
}

// S4, S5: the wait is counted from when the node was recorded missing, and no less than that long.
func TestTimeoutAfterTheWait(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	l.policy(60, true)
	o, _ := l.instance("one")
	// Credit earned for an earlier missing node and not stored yet is none of b's.
	l.own(o)
	l.ticks(o, 4, "a", "b")
	wantEarned(t, "earlier", o, 4*time.Second)
	endLiveness(t, l.s, "b")
	o.passed()
	st, err := l.s.readNodeState(context.Background(), "b")
	if err != nil || st.State != domain.NodeMissing || st.MissingCreditStartUs != 4_000_000 {
		t.Fatalf("missing from %d us: %v", st.MissingCreditStartUs, err)
	}
	took := l.run(o, 300, func() bool { return nodeOf(t, l.s, "b").State == stateFailed }, "a")
	if took < 60 || took > 70 {
		t.Fatalf("failed after %d s", took)
	}
}

// S5: an outage of any length credits at most 6 s, whatever its kind, and fails no node.
func TestOutageFailsNoNode(t *testing.T) {
	for _, x := range []struct {
		name string
		down func(*observerKV)
	}{
		// Quorum lost, every certificate expired, or a full etcd: no heartbeat is recorded.
		{"heartbeats refused", func(*observerKV) {}},
		{"writes refused", func(k *observerKV) {
			k.clock = func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, errStore }
		}},
		{"no service", func(k *observerKV) {
			k.get = func(string, func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
				return kv.Entry{}, false, errStore
			}
			k.scan = func() error { return errStore }
			k.renew = func(func() error) error { return errStore }
			k.clock = func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, errStore }
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			l := newObserverLab(t, "a", "b", "c")
			l.policy(30, true)
			o, k := l.instance("one")
			l.own(o)
			l.run(o, 10, nil, "a", "c")
			l.beat("a", "c") // the outage begins just after
			before, _, err := l.s.readClock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			unstored := uint64(earned(o).Microseconds()) - before.CreditedUs
			x.down(k)
			l.run(o, 600, nil)
			k.get, k.scan, k.renew, k.clock = nil, nil, nil, nil
			l.beat("a", "c")
			l.run(o, 6, nil)
			after, _, err := l.s.readClock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			// 5 s more for the beat after the outage.
			if got := after.CreditedUs - before.CreditedUs - unstored; got > 12_000_000 {
				t.Fatalf("the outage credited %d us", got)
			}
			for _, n := range []string{"a", "b", "c"} {
				if nodeOf(t, l.s, n).State == stateFailed {
					t.Fatalf("%s failed", n)
				}
			}
			l.run(o, 60, func() bool { return nodeOf(t, l.s, "b").State == stateFailed }, "a", "c")
			wantState(t, l.s, "after the outage", "b", stateFailed)
		})
	}
}

// S5: what a tick credits.
func TestTickCredit(t *testing.T) {
	setup := func(t *testing.T) (*observerLab, *observer, *observerKV) {
		l := newObserverLab(t, "a", "b", "f")
		setStateNow(t, l.s, "f", actFail)
		o, k := l.instance("one")
		l.own(o)
		wantEarned(t, "the first read of old keys", o, 0)
		return l, o, k
	}
	t.Run("6 s after the last heartbeat", func(t *testing.T) {
		l, o, _ := setup(t)
		l.ticks(o, 3)
		wantEarned(t, "no rise", o, 0)
		l.ticks(o, 1, "a")
		wantEarned(t, "a rise", o, time.Second)
		l.ticks(o, 20)
		wantEarned(t, "an outage", o, 6*time.Second)
	})
	t.Run("a failed node's heartbeat", func(t *testing.T) {
		l, o, _ := setup(t)
		l.ticks(o, 5, "f")
		wantEarned(t, "failed", o, 0)
	})
	t.Run("a key new to the active set", func(t *testing.T) {
		l, o, _ := setup(t)
		l.ticks(o, 1, "f")
		setStateNow(t, l.s, "f", actAdmit)
		o.passed()
		l.ticks(o, 1)
		wantEarned(t, "its old heartbeat", o, 0)
		l.ticks(o, 1, "f")
		wantEarned(t, "its next", o, time.Second)
	})
	t.Run("more than a page of nodes", func(t *testing.T) {
		l, o, _ := setup(t)
		for i := range 70 {
			writeTestOps(t, l.store, kv.Op{Key: aliveKey(fmt.Sprintf("0%02d", i)), Value: []byte("1")})
		}
		l.ticks(o, 1)
		l.ticks(o, 1, "a")
		wantEarned(t, "a on the second page", o, time.Second)
	})
	t.Run("the cap", func(t *testing.T) {
		l, o, _ := setup(t)
		l.ticks(o, 1, "a")
		l.at += time.Second
		l.ticks(o, 1, "a") // exactly 2 s: not late
		wantEarned(t, "a slow tick", o, 2*time.Second)
		l.at -= 500 * time.Millisecond
		l.ticks(o, 1, "a")
		wantEarned(t, "half a second", o, 2500*time.Millisecond)
	})
	t.Run("a late tick", func(t *testing.T) {
		l, o, _ := setup(t)
		l.ticks(o, 1, "a")
		l.at += time.Second + time.Millisecond
		l.ticks(o, 1, "a")
		wantEarned(t, "late", o, time.Second)
		l.ticks(o, 1)
		wantEarned(t, "after it, without a rise", o, time.Second)
		l.ticks(o, 1, "a")
		wantEarned(t, "after a rise", o, 2*time.Second)
	})
	t.Run("a failed read", func(t *testing.T) {
		l, o, k := setup(t)
		l.ticks(o, 1, "a")
		k.scan = func() error { return errStore }
		l.ticks(o, 1, "a")
		k.scan = nil
		l.ticks(o, 1)
		wantEarned(t, "failed, and after it", o, time.Second)
		l.ticks(o, 1, "a")
		wantEarned(t, "after a rise", o, 2*time.Second)
	})
	t.Run("nobody missing", func(t *testing.T) {
		l, o, k := setup(t)
		l.beat("b")
		o.passed()
		writes := k.writes
		l.ticks(o, 3, "a", "b")
		o.passed()
		if wantEarned(t, "nobody missing", o, 0); k.writes != writes {
			t.Fatal("the clock was written")
		}
	})
}

// S5: a write sets the sum of what the ownership began with and earned, so each second counts once,
// whatever became of the writes before. The base is read once, renewals or not.
func TestClockCountsOnce(t *testing.T) {
	const s = time.Second
	setup := func(t *testing.T) (*observerLab, *observer, *observerKV) {
		l := newObserverLab(t, "a", "b")
		putClock(t, l.s, 100_000_000)
		o, k := l.instance("one")
		l.own(o)
		l.ticks(o, 3, "a")
		o.passed()
		l.stored("the first write", 103*s)
		l.ticks(o, 2, "a")
		return l, o, k
	}
	t.Run("across renewals", func(t *testing.T) {
		l, o, _ := setup(t)
		o.passed()
		l.stored("the second write", 105*s)
		c, _, err := l.s.readClock(context.Background())
		if err != nil || c.Nonce != o.current().nonce {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("the reply lost, committed", func(t *testing.T) {
		l, o, k := setup(t)
		k.clock = func(call func() (int64, bool, error)) (int64, bool, error) {
			_, _, _ = call()
			return 0, false, errStore
		}
		o.passed()
		k.clock = nil
		l.ticks(o, 2, "a")
		o.passed()
		l.stored("the next write", 107*s)
	})
	t.Run("the reply lost, not committed", func(t *testing.T) {
		l, o, k := setup(t)
		k.clock = func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, errStore }
		o.passed()
		l.stored("not committed", 103*s)
		k.clock = nil
		l.ticks(o, 2, "a")
		o.passed()
		l.stored("the next write", 107*s)
	})
	t.Run("committed late", func(t *testing.T) {
		l, o, k := setup(t)
		var late func() (int64, bool, error)
		k.clock = func(call func() (int64, bool, error)) (int64, bool, error) {
			late = call
			return 0, false, context.DeadlineExceeded
		}
		o.passed()
		if _, ok, err := late(); !ok || err != nil {
			t.Fatal(ok, err)
		}
		l.stored("the late commit", 105*s)
		k.clock = nil
		l.ticks(o, 2, "a")
		o.passed() // refused: another compare lost, not the ownership
		if o.current() == nil {
			t.Fatal("the ownership ended")
		}
		l.ticks(o, 1, "a")
		o.passed()
		l.stored("the write after", 108*s)
	})
}

// S5, S17: a new owner starts from what the one before stored, whose late write is refused; one that
// takes the ownership again reads the clock again.
func TestClockAcrossOwners(t *testing.T) {
	const s = time.Second
	l := newObserverLab(t, "a", "b")
	one, k := l.instance("one")
	two, _ := l.instance("two")
	l.own(one)
	l.ticks(one, 3, "a")
	one.passed()
	l.stored("one's", 3*s)
	l.ticks(one, 2, "a")
	var late func() (int64, bool, error)
	k.clock = func(call func() (int64, bool, error)) (int64, bool, error) { late = call; return 0, false, errStore }
	one.passed()
	k.clock = nil
	k.renew = func(func() error) error { return errStore }
	l.at += 5 * s
	l.beat("a")
	l.ticks(two, 1, "a")
	if two.current() == nil {
		t.Fatal("two does not own it")
	}
	if _, ok, err := late(); ok || err != nil {
		t.Fatalf("the old owner's write: %v %v", ok, err)
	}
	two.passed()
	l.ticks(two, 3, "a")
	two.passed()
	l.stored("two's first write", 5*s) // the first of the 3 ticks reads old keys
	if one.tick(context.Background()); one.current() != nil {
		t.Fatal("two owners")
	}
	// Back to one, which earned 5 s in its first ownership.
	k.renew = nil
	l.at += 5 * s
	l.ticks(one, 1, "a")
	wantEarned(t, "a new ownership", one, 0)
	one.passed()
	l.ticks(one, 2, "a")
	one.passed()
	l.stored("one's again", 6*s)
}

// S17: the base is read only while the ownership is held, and nothing is credited before.
func TestNothingBeforeTheBase(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	putClock(t, l.s, 50_000_000)
	first, _ := l.instance("first")
	l.own(first)
	l.at += 5 * time.Second
	l.beat("a")
	o, k := l.instance("one")
	o.tick(context.Background())
	k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
		if key == rebuildClockKey {
			return kv.Entry{}, false, errStore
		}
		return call()
	}
	o.passed()
	l.ticks(o, 3, "a")
	o.passed()
	if wantEarned(t, "without the base", o, 0); k.writes != 0 {
		t.Fatal("the clock was written")
	}
	k.get = nil
	o.passed()
	l.ticks(o, 1, "a")
	wantEarned(t, "with it", o, time.Second)
}

// S17: an acquisition alone is no ownership: until a renewal succeeds nothing is read as the base,
// credited or written. The ticks until then look for heartbeats already, and the first one after
// credits its own interval only.
func TestOwnershipStartsWithARenewal(t *testing.T) {
	for _, slow := range []time.Duration{0, time.Second} {
		l := newObserverLab(t, "a", "b")
		seed, _ := l.instance("seed")
		l.own(seed)
		l.at += 5 * time.Second
		l.beat("a")
		o, k := l.instance("one")
		// The key's lease was extended before: it does not expire meanwhile.
		k.renew = func(call func() error) error { _ = call(); return errStore }
		o.tick(context.Background())
		k.reads[rebuildClockKey] = 0
		clock := revOf(t, l.s, rebuildClockKey)
		o.passed()
		l.ticks(o, 3, "a")
		o.passed()
		if w := o.current(); w == nil || w.held || w.based || w.earned != 0 || !w.risen || k.writes != 0 || k.reads[rebuildClockKey] != 0 {
			t.Fatalf("before a renewal: %+v, %d writes", w, k.writes)
		}
		k.renew = func(call func() error) error { l.at += slow; return call() }
		l.ticks(o, 1, "a")
		wantEarned(t, "the tick of the renewal", o, 0)
		o.passed()
		l.at -= slow
		k.renew = nil
		l.ticks(o, 1, "a")
		wantEarned(t, "the next tick", o, time.Second)
		if revOf(t, l.s, rebuildClockKey) != clock {
			t.Fatal("the clock was written")
		}
	}
}

// S17: the ways an ownership ends. From then on nothing is credited or written.
func TestOwnershipEnds(t *testing.T) {
	other := func(t *testing.T, l *observerLab) {
		writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Value: []byte("another's"), TTL: observerTTL})
	}
	refuse := func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, nil }
	for _, x := range []struct {
		name string
		end  func(*testing.T, *observerLab, *observer, *observerKV)
		held bool
	}{
		{"a renewal finds the key another's", func(t *testing.T, l *observerLab, o *observer, _ *observerKV) {
			other(t, l)
			o.renew(context.Background(), o.current())
		}, false},
		{"a renewal fails", func(_ *testing.T, _ *observerLab, o *observer, k *observerKV) {
			k.renew = func(func() error) error { return errStore }
			o.renew(context.Background(), o.current())
		}, true},
		{"just under 4 s since a renewal", func(_ *testing.T, l *observerLab, o *observer, _ *observerKV) {
			l.at += 4*time.Second - time.Millisecond
		}, true},
		{"4 s since a renewal", func(_ *testing.T, l *observerLab, o *observer, _ *observerKV) {
			l.at += 4 * time.Second
		}, false},
		{"3 s since an answer that took 1 s", func(_ *testing.T, l *observerLab, o *observer, k *observerKV) {
			k.renew = func(call func() error) error { l.at += time.Second; return call() }
			o.renew(context.Background(), o.current())
			l.at += 3 * time.Second
		}, false},
		{"a renewal answered too late", func(_ *testing.T, l *observerLab, o *observer, k *observerKV) {
			k.renew = func(call func() error) error { l.at += 4 * time.Second; return call() }
			o.renew(context.Background(), o.current())
		}, false},
		{"a renewal sent within the bound, answered past it", func(_ *testing.T, l *observerLab, o *observer, k *observerKV) {
			l.at += 3500 * time.Millisecond
			k.renew = func(call func() error) error { l.at += 600 * time.Millisecond; return call() }
			o.renew(context.Background(), o.current())
		}, false},
		{"a write refused, the key unchanged", func(_ *testing.T, _ *observerLab, o *observer, k *observerKV) {
			k.clock = refuse
			o.passed()
		}, true},
		{"a write refused, the key another's", func(t *testing.T, l *observerLab, o *observer, _ *observerKV) {
			other(t, l)
			o.passed()
		}, false},
		{"a write refused, the key gone", func(t *testing.T, l *observerLab, o *observer, _ *observerKV) {
			writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Delete: true})
			o.passed()
		}, false},
		{"a write refused, the key unreadable", func(_ *testing.T, _ *observerLab, o *observer, k *observerKV) {
			k.clock = refuse
			k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
				if key == rebuildObserverKey {
					return kv.Entry{}, false, errStore
				}
				return call()
			}
			o.passed()
		}, false},
	} {
		t.Run(x.name, func(t *testing.T) {
			l := newObserverLab(t, "a", "b")
			o, k := l.instance("one")
			l.own(o)
			l.ticks(o, 2, "a")
			w := o.current()
			log := captureLog(t)
			x.end(t, l, o, k)
			if o.holds(w) != x.held || (w.ctx.Err() == nil) != x.held || w.earned != 2_000_000 {
				t.Fatalf("held %v, want %v; %+v", !x.held, x.held, w)
			}
			if x.held {
				return
			}
			k.get, k.clock, k.renew = nil, nil, nil
			writes, renewals := k.writes, 0
			k.renew = func(call func() error) error { renewals++; return call() }
			o.locked(func() { o.credit(w, l.at, nil, true) })
			o.passed()
			o.renew(context.Background(), w)
			if w.earned != 2_000_000 || k.writes != writes || renewals != 0 {
				t.Fatal("an ended ownership went on")
			}
			if n := messages(log(), "rebuild ownership lost"); n != 1 {
				t.Fatalf("logged %d times", n)
			}
		})
	}
}

// The bound is checked at each use, not only when a renewal answers: a tick and a pass that find it
// passed do nothing.
func TestBoundIsCheckedAtEachUse(t *testing.T) {
	setup := func(t *testing.T) (*observerLab, *observer, *observerKV, *ownership) {
		l := newObserverLab(t, "a", "b")
		o, k := l.instance("one")
		l.own(o)
		k.renew = func(func() error) error { return errStore }
		l.ticks(o, 3, "a")
		wantEarned(t, "within the bound", o, 3*time.Second)
		return l, o, k, o.current()
	}
	t.Run("credit", func(t *testing.T) {
		l, o, k, w := setup(t)
		l.at += 900 * time.Millisecond
		l.beat("a")
		k.scan = func() error { l.at += 100 * time.Millisecond; return nil } // it passes during the read
		o.tick(context.Background())
		if w.earned != 3_000_000 || o.current() != nil {
			t.Fatalf("earned %d", w.earned)
		}
	})
	t.Run("write", func(t *testing.T) {
		l, o, k, _ := setup(t)
		writes := k.writes
		k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
			if key == identityModeKey() { // it passes as the pass begins
				l.at += time.Second
			}
			return call()
		}
		o.passed()
		if k.writes != writes {
			t.Fatal("written")
		}
	})
	t.Run("transition", func(t *testing.T) {
		l, o, k, _ := setup(t)
		endLiveness(t, l.s, "a")
		k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
			if key == aliveKey("a") {
				l.at += time.Second
			}
			return call()
		}
		o.passed()
		wantState(t, l.s, "past the bound", "a", stateActive)
	})
}

// S2 to S4, S17: what the observer's transitions compare, changed under them: nothing is recorded.
func TestObserverCompares(t *testing.T) {
	again := func(key string) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			e, _, err := s.kv.Get(context.Background(), key)
			if err != nil {
				t.Fatal(err)
			}
			writeTestOps(t, s.kv, kv.Op{Key: key, Value: e.Value})
		}
	}
	heartbeat := func(t *testing.T, s *Service) {
		if err := beat(s, "b"); err != nil {
			t.Fatal(err)
		}
	}
	policy := func(wait uint32, on bool) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			if _, err := s.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{ExpectedRevision: uint64(revOf(t, s, rebuildPolicyKey)), WaitSeconds: wait, Enabled: on}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, x := range []struct {
		name    string
		before  bool // the liveness is read
		timeout bool
		change  func(*testing.T, *Service)
		want    metav1.NodeState
	}{
		{"missing: nothing", false, false, func(*testing.T, *Service) {}, stateMissing},
		{"missing: a heartbeat", false, false, heartbeat, stateActive},
		{"missing: the clock", false, false, again(rebuildClockKey), stateActive},
		{"missing: the ownership", false, false, again(rebuildObserverKey), stateActive},
		{"missing: the policy does not matter", false, false, policy(5, false), stateMissing},
		{"missing: a heartbeat before the liveness is read", true, false, heartbeat, stateActive},
		{"timeout: a heartbeat before the liveness is read", true, true, heartbeat, stateActive},
		{"timeout: the liveness alone", true, true, func(t *testing.T, s *Service) {
			writeTestOps(t, s.kv, kv.Op{Key: aliveKey("b"), Value: []byte("1")})
		}, stateMissing},
		{"timeout: nothing", false, true, func(*testing.T, *Service) {}, stateFailed},
		{"timeout: a heartbeat", false, true, heartbeat, stateActive},
		{"timeout: the clock", false, true, again(rebuildClockKey), stateMissing},
		{"timeout: the ownership", false, true, again(rebuildObserverKey), stateMissing},
		{"timeout: a longer wait", false, true, policy(1000, true), stateMissing},
		{"timeout: the policy off", false, true, policy(1, false), stateMissing},
	} {
		t.Run(x.name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				l := &observerLab{t: t}
				l.on(store.KV, "a", "b")
				l.policy(1, true)
				o := newObserver(New(store, Options{}), "one")
				o.now = func() time.Duration { return l.at }
				o.tick(context.Background())
				if x.timeout {
					l.missFor2s(o)
				} else {
					endLiveness(t, l.s, "b")
				}
				ran := false
				last := aliveKey("b")
				if x.before {
					last = nodeKey("b") // the nodes were listed, this one's liveness is still to be read
				}
				during(t, store, last, func() { ran = true; x.change(t, l.s) })
				o.passed()
				if !ran {
					t.Fatal("nothing raced")
				}
				wantState(t, l.s, x.name, "b", x.want)
			})
		})
	}
	// The other order: the failure first. The heartbeat then changes nothing.
	l := newObserverLab(t, "a", "b")
	l.policy(1, true)
	o, _ := l.instance("one")
	l.own(o)
	l.ticks(o, 2, "a")
	o.passed()
	wantState(t, l.s, "timeout", "b", stateFailed)
	l.beat("b")
	wantState(t, l.s, "a heartbeat after it", "b", stateFailed)
}

// missFor2s leaves b missing for 2 s, as the next pass finds it, with the ownership taken already.
func (l *observerLab) missFor2s(o *observer) {
	l.t.Helper()
	endLiveness(l.t, l.s, "b")
	o.passed()
	wantState(l.t, l.s, "missing", "b", stateMissing)
	l.ticks(o, 1, "a")
	l.ticks(o, 2, "a")
	wantEarned(l.t, "before the timeout", o, 2*time.Second)
}

// S5: a failure is decided on the stored clock: credit that a refused write left out does not count.
func TestTimeoutUsesTheStoredClock(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	l.policy(2, true)
	o, k := l.instance("one")
	l.own(o)
	l.ticks(o, 5, "a")
	k.clock = func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, nil }
	o.passed()
	wantState(t, l.s, "the write refused", "b", stateMissing)
	k.clock = nil
	o.passed()
	wantState(t, l.s, "written", "b", stateFailed)
}

// Outside the mode ACTIVE the observer writes nothing, and an owner stops.
func TestObserverNeedsTheActiveMode(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	e, _, err := l.store.Get(context.Background(), identityModeKey())
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := domain.EncodeIdentityMode(domain.InitialMode())
	if err != nil {
		t.Fatal(err)
	}
	stepped := 0
	o, k := l.instance("one")
	o.step = func(context.Context, *ownership, int64) error { stepped++; return nil }
	log := captureLog(t)
	writeTestOps(t, l.store, kv.Op{Key: e.Key, Value: legacy})
	l.ticks(o, 3)
	o.passed()
	if o.current() != nil || revOf(t, l.s, rebuildObserverKey) != 0 || revOf(t, l.s, rebuildClockKey) != 0 || len(log()) != 0 {
		t.Fatalf("an ownership in LEGACY; log %v", log())
	}
	writeTestOps(t, l.store, kv.Op{Key: e.Key, Value: e.Value})
	l.policy(1, true)
	l.own(o)
	l.ticks(o, 3, "a")
	writeTestOps(t, l.store, kv.Op{Key: e.Key, Value: legacy})
	writes, before := k.writes, stepped
	if o.passed(); k.writes != writes || stepped != before {
		t.Fatal("a pass in LEGACY")
	}
	st, err := l.s.readNodeState(context.Background(), "b")
	if err != nil || st.State != domain.NodeMissing {
		t.Fatalf("%+v %v", st, err)
	}
}

// One pass takes every node that is due, each tried once; one that fails stops no other, and is
// logged once.
func TestPassTakesEveryNode(t *testing.T) {
	var nodes []string
	for i := range 40 {
		nodes = append(nodes, fmt.Sprintf("n%02d", i))
	}
	l := newObserverLab(t, append(nodes, "a")...)
	o, k := l.instance("one")
	o.tick(context.Background())
	for _, n := range nodes {
		endLiveness(t, l.s, n)
	}
	k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
		if key == nodeStateKey("n05") {
			return kv.Entry{}, false, errStore
		}
		return call()
	}
	log := captureLog(t)
	writeTestOps(t, l.store, kv.Op{Key: nodeKey("n07"), Value: []byte("not json")})
	clear(k.reads)
	o.passed()
	o.passed()
	reads := 0
	for _, n := range k.reads {
		reads += n
	}
	if reads > 7*len(nodes)+20 {
		t.Fatalf("%d reads", reads)
	}
	for _, n := range nodes {
		st, err := l.s.readNodeState(context.Background(), n)
		if err != nil || (st.State == domain.NodeMissing) != (n != "n05" && n != "n07") {
			t.Fatalf("%s: %+v %v", n, st, err)
		}
	}
	if n := messages(log(), "rebuild observer"); n != 2 {
		t.Fatalf("%d complaints: %v", n, log())
	}
}

// A clock or an ownership that cannot be read stops what depends on it, and is neither replaced nor
// logged twice. Repaired, it is used again.
func TestUnreadableClockAndObserver(t *testing.T) {
	for _, raw := range []string{"", `{"schema":2}`, "absent"} {
		l := newObserverLab(t, "a", "b")
		l.policy(1, true)
		stepped := 0
		o, _ := l.instance("one")
		o.step = func(context.Context, *ownership, int64) error { stepped++; return nil }
		l.own(o)
		good, _, err := l.store.Get(context.Background(), rebuildClockKey)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, l.store, kv.Op{Key: rebuildClockKey, Value: []byte(raw), Delete: raw == "absent"})
		rev := revOf(t, l.s, rebuildClockKey)
		log := captureLog(t)
		before := stepped
		l.run(o, 60, nil, "a")
		wantState(t, l.s, "without a clock", "b", stateMissing)
		if n := messages(log(), "rebuild observer"); n != 1 || revOf(t, l.s, rebuildClockKey) != rev || stepped == before {
			t.Fatalf("%q: %d complaints, clock at %d, was %d; %d steps", raw, n, revOf(t, l.s, rebuildClockKey), rev, stepped-before)
		}
		writeTestOps(t, l.store, kv.Op{Key: rebuildClockKey, Value: good.Value})
		l.run(o, 10, nil, "a")
		wantState(t, l.s, "repaired", "b", stateFailed)
	}
	l := newObserverLab(t, "a")
	writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Value: []byte("not json")})
	rev := revOf(t, l.s, rebuildObserverKey)
	o, _ := l.instance("one")
	log := captureLog(t)
	l.ticks(o, 20)
	if n := messages(log(), "rebuild observer"); n != 1 || o.current() != nil || revOf(t, l.s, rebuildObserverKey) != rev {
		t.Fatalf("%d complaints, owner %v", n, o.current())
	}
	writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Delete: true})
	if l.ticks(o, 1); o.current() == nil {
		t.Fatal("not taken once deleted")
	}
	// A credit at its end fails nothing.
	l = newObserverLab(t, "a", "b")
	l.policy(1, true)
	putClock(t, l.s, math.MaxUint64-1_000_000)
	o, _ = l.instance("one")
	l.own(o)
	l.run(o, 60, nil, "a")
	wantState(t, l.s, "overflow", "b", stateMissing)
}

// The step runs only for the owner, with the policy on, and with the ownership's revision.
func TestStepNeedsOwnershipAndPolicy(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	o, k := l.instance("one")
	var revs []int64
	o.step = func(_ context.Context, w *ownership, _ int64) error { revs = append(revs, w.rev); return nil }
	o.passed()
	o.tick(context.Background())
	rev := revOf(t, l.s, rebuildObserverKey)
	o.passed()
	l.policy(600, true)
	o.passed()
	l.policy(600, false)
	o.passed()
	l.policy(600, true)
	// The bound passes as the policy is read, after a clock that cannot be.
	writeTestOps(t, l.store, kv.Op{Key: rebuildClockKey, Value: []byte("not json")})
	k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
		if key == rebuildPolicyKey {
			l.at += 4 * time.Second
		}
		return call()
	}
	o.passed()
	if len(revs) != 1 || revs[0] != rev {
		t.Fatalf("steps %v", revs)
	}
}

// The goroutines as they run: renewals go on while a step is blocked, the end of the ownership ends
// the step, and stop waits for it.
func TestObserverGoroutines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := kv.NewMem(nil)
		s := newTestService(t, store, Options{})
		if _, err := s.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{WaitSeconds: 1, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		o := newObserver(s, "one")
		began, ended := make(chan int64, 9), make(chan error, 9)
		o.step = func(ctx context.Context, w *ownership, _ int64) error {
			began <- w.rev
			<-ctx.Done()
			time.Sleep(time.Second)
			ended <- ctx.Err()
			return ctx.Err()
		}
		stop := o.start(context.Background())
		rev := <-began
		time.Sleep(time.Minute)
		if revOf(t, s, rebuildObserverKey) != rev || len(ended) != 0 {
			t.Fatal("the ownership was lost under a blocked step")
		}
		writeTestOps(t, store, kv.Op{Key: rebuildObserverKey, Delete: true})
		time.Sleep(2*time.Second + time.Millisecond)
		if len(ended) != 1 {
			t.Fatal("the step goes on without the ownership")
		}
		if next := <-began; next == rev {
			t.Fatal("not a new ownership")
		}
		stop()
		if len(ended) != 2 {
			t.Fatal("stopped with a step running")
		}
	})
}

// S4: a transition that other writes make a pass lose is tried again in the same pass, a few times,
// while the ownership holds.
func TestObserverTriesALostTransitionAgain(t *testing.T) {
	for _, x := range []struct {
		name        string
		lost, tries int
		want        metav1.NodeState
		takenBy     bool
	}{
		{"an admission under each try but the last", 3, 4, stateFailed, false},
		{"under every try", 1000, 4, stateMissing, false},
		{"the ownership lost", 1000, 1, stateMissing, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			rebuildBackends(t, func(t *testing.T, l *observerLab) {
				l.policy(1, true)
				o, k := l.instance("one")
				o.tick(context.Background())
				l.missFor2s(o)
				tries := 0
				k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
					e, ok, err := call()
					if key == aliveKey("b") { // the last read of a try
						if tries++; tries <= x.lost {
							writeTestOps(t, l.store, bumpPlacementGateOp())
						}
						if x.takenBy {
							writeTestOps(t, l.store, kv.Op{Key: rebuildObserverKey, Value: []byte("another's"), TTL: observerTTL})
						}
					}
					return e, ok, err
				}
				o.passed()
				if wantState(t, l.s, x.name, "b", x.want); tries != x.tries {
					t.Fatalf("%d tries, want %d", tries, x.tries)
				}
			})
		})
	}
}

// Every node lost at every try costs a pass its few tries of each, and no more.
func TestObserverTriesAreBounded(t *testing.T) {
	var nodes []string
	for i := range 40 {
		nodes = append(nodes, fmt.Sprintf("n%02d", i))
	}
	l := newObserverLab(t, nodes...)
	o, k := l.instance("one")
	o.tick(context.Background())
	for _, n := range nodes {
		endLiveness(t, l.s, n)
	}
	k.get = func(key string, call func() (kv.Entry, bool, error)) (kv.Entry, bool, error) {
		e, ok, err := call()
		if n, found := strings.CutPrefix(key, prefix+"alive/"); found {
			r, _, _ := l.store.Get(context.Background(), nodeKey(n))
			writeTestOps(t, l.store, kv.Op{Key: r.Key, Value: r.Value})
		}
		return e, ok, err
	}
	clear(k.reads)
	o.passed()
	for _, n := range nodes {
		if got := k.reads[aliveKey(n)]; got != observeTries {
			t.Fatalf("%s: %d tries", n, got)
		}
		wantState(t, l.s, "lost", n, stateActive)
	}
	k.get = nil
	o.passed()
	wantState(t, l.s, "the next pass", nodes[39], stateMissing)
}

// S5: a node admitted while not alive waits the policy's wait from its admission, though the credit
// that the owner had yet to store ran ahead, whichever instance admitted it.
func TestAdmittedNodeWaitsFromItsAdmission(t *testing.T) {
	for _, own := range []bool{true, false} {
		rebuildBackends(t, func(t *testing.T, l *observerLab) {
			l.policy(4, true)
			o, k := l.instance("one")
			l.own(o)
			by := l.s
			if own {
				by = o.s
			}
			admit := func() {
				t.Helper()
				setStateNow(t, by, "b", actFail)
				setStateNow(t, by, "b", actAdmit)
			}
			pass := func(when string, want metav1.NodeState) {
				t.Helper()
				o.passed()
				wantState(t, l.s, when, "b", want)
			}
			l.ticks(o, 4, "a")
			admit()
			pass("admitted, 4 s earned before", stateMissing)
			l.ticks(o, 3, "a")
			admit()
			pass("admitted again, 3 s earned before", stateMissing)
			l.ticks(o, 3, "a")
			pass("3 s after it", stateMissing)
			l.ticks(o, 4, "a")
			// Once more, as the pass that would fail it stores the credit.
			k.clock = func(call func() (int64, bool, error)) (int64, bool, error) {
				k.clock = nil
				admit()
				return call()
			}
			pass("admitted within the pass", stateMissing)
			l.ticks(o, 3, "a")
			pass("3 s after the pass", stateMissing)
			l.ticks(o, 1, "a")
			pass("4 s after a pass saw it", stateMissing)
			l.ticks(o, 3, "a")
			pass("4 s after the last", stateFailed)
		})
	}
}

// S5, S17: what the acquisition and the clock's write compare, changed after it was read.
func TestObserverWriteCompares(t *testing.T) {
	legacy := func(t *testing.T, l *observerLab) {
		b, err := domain.EncodeIdentityMode(domain.InitialMode())
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, l.store, kv.Op{Key: identityModeKey(), Value: b})
	}
	interleaved := func(t *testing.T, f func(*testing.T, *observerLab, *interleaveKV, *observer)) {
		interleaveStores(t, func(t *testing.T, store *interleaveKV) {
			l := &observerLab{t: t}
			l.on(store.KV, "a", "b")
			o := newObserver(New(store, Options{}), "one")
			o.now = func() time.Duration { return l.at }
			f(t, l, store, o)
		})
	}
	t.Run("acquisition: the mode", func(t *testing.T) {
		interleaved(t, func(t *testing.T, l *observerLab, store *interleaveKV, o *observer) {
			during(t, store, identityModeKey(), func() { legacy(t, l) })
			o.tick(context.Background())
			ran(t, store)
			if o.current() != nil || revOf(t, l.s, rebuildObserverKey) != 0 {
				t.Fatal("taken in LEGACY")
			}
		})
	})
	t.Run("acquisition: another's", func(t *testing.T) {
		interleaved(t, func(t *testing.T, l *observerLab, store *interleaveKV, o *observer) {
			putClock(t, l.s, 7) // else the clock's compare refuses it too
			two, _ := l.instance("two")
			during(t, store, rebuildObserverKey, func() { two.tick(context.Background()) })
			o.tick(context.Background())
			ran(t, store)
			if w := two.current(); o.current() != nil || w == nil || revOf(t, l.s, rebuildObserverKey) != w.rev {
				t.Fatalf("one %v, two %v", o.current(), w)
			}
		})
	})
	t.Run("acquisition: the clock", func(t *testing.T) {
		interleaved(t, func(t *testing.T, l *observerLab, store *interleaveKV, o *observer) {
			during(t, store, rebuildClockKey, func() { putClock(t, l.s, 7_000_000) })
			o.tick(context.Background())
			ran(t, store)
			l.stored("created meanwhile", 7*time.Second)
			if o.current() != nil {
				t.Fatal("taken")
			}
			if o.tick(context.Background()); o.current() == nil {
				t.Fatal("not taken by the next tick")
			}
			l.stored("taken", 7*time.Second)
		})
	})
	t.Run("clock write: the mode", func(t *testing.T) {
		interleaved(t, func(t *testing.T, l *observerLab, store *interleaveKV, o *observer) {
			o.tick(context.Background())
			l.missFor2s(o)
			rev := revOf(t, l.s, rebuildClockKey)
			during(t, store, identityModeKey(), func() { legacy(t, l) })
			o.passed()
			ran(t, store)
			if revOf(t, l.s, rebuildClockKey) != rev {
				t.Fatal("written in LEGACY")
			}
		})
	})
}

// S5: writes of the clock that fail are logged once, and lose no credit.
func TestClockWritesFail(t *testing.T) {
	l := newObserverLab(t, "a", "b")
	o, k := l.instance("one")
	l.own(o)
	log := captureLog(t)
	stored := time.Duration(0)
	for i := range 2 {
		k.clock = func(func() (int64, bool, error)) (int64, bool, error) { return 0, false, errStore }
		l.run(o, 60, nil, "a")
		if n := messages(log(), "rebuild observer"); n != i+1 || log()[len(log())-1]["about"] != "clock write" {
			t.Fatalf("%d complaints, want %d: %v", n, i+1, log())
		}
		l.stored("failing", stored)
		k.clock = nil
		o.passed()
		if earned(o)-stored < 50*time.Second {
			t.Fatalf("earned %v, %v before", earned(o), stored)
		}
		stored = earned(o)
		l.stored("once they work", stored)
	}
}

// S17: a step that hangs holds up neither the passes nor the next ownership's step, and only one runs
// for each. stop waits for all of them.
func TestStepRunsBesideThePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestService(t, kv.NewMem(nil), Options{})
		addNodes(t, s, "a", "b")
		if _, err := s.SetRebuildPolicy(adminContext(), &metav1.SetRebuildPolicyRequest{WaitSeconds: 600, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		o := newObserver(s, "one")
		began, release := make(chan int64, 99), make(chan struct{})
		o.step = func(_ context.Context, w *ownership, _ int64) error {
			began <- w.rev
			<-release // whatever becomes of its context
			return nil
		}
		live := func(d time.Duration) {
			t.Helper()
			for range d / (3 * time.Second) {
				time.Sleep(3 * time.Second)
				if err := beat(s, "a"); err != nil {
					t.Fatal(err)
				}
			}
		}
		stop := o.start(context.Background())
		live(3 * time.Minute)
		wantState(t, s, "under a step", "b", stateMissing)
		c, _, err := s.readClock(context.Background())
		if err != nil || c.CreditedUs < 150_000_000 || len(began) != 1 {
			t.Fatalf("%d us stored, %d steps: %v", c.CreditedUs, len(began), err)
		}
		first := <-began
		release <- struct{}{}
		live(9 * time.Second)
		if len(began) != 1 || <-began != first {
			t.Fatal("no step after the one that ended")
		}
		writeTestOps(t, s.kv, kv.Op{Key: rebuildObserverKey, Delete: true})
		live(15 * time.Second)
		if len(began) != 1 || <-began == first {
			t.Fatal("no step of the next ownership")
		}
		stopped := make(chan struct{})
		go func() { stop(); close(stopped) }()
		for range 2 {
			time.Sleep(time.Minute)
			select {
			case <-stopped:
				t.Fatal("stopped with a step running")
			default:
			}
			release <- struct{}{}
		}
		<-stopped
		if len(began) != 0 {
			t.Fatal("a step begun while stopping")
		}
	})
}

func TestObserverRecordIsStrict(t *testing.T) {
	const good = `{"schema":1,"nonce":"abababababababababababababababab","instance":"one"}`
	if err := decodeObserver([]byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"trailing data": good + `{}`,
		"a duplicate":   strings.Replace(good, `"schema":1`, `"schema":1,"schema":1`, 1),
		"unknown field": strings.Replace(good, `"schema":1`, `"schema":1,"x":1`, 1),
		"missing field": strings.Replace(good, `"schema":1,`, ``, 1),
		"no instance":   strings.Replace(good, `"one"`, `""`, 1),
		"oversized":     good + strings.Repeat(" ", maxObserverRecordBytes),
	} {
		if decodeObserver([]byte(bad)) == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}
