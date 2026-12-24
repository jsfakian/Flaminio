package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// The rebuild's observer (docs/issues/45, S2 to S5, S17). One instance at a time owns it, by the
// key rebuild-observer. The owner keeps the rebuild clock, which counts only time in which a missing
// node's heartbeat could have been recorded, since it saw other nodes' recorded; it records nodes
// missing and, by that clock, failed; and it runs the rebuild. Durations are of the monotonic clock:
// no wall clock decides anything.
const (
	observerTTL = 5 * time.Second
	// ownerBound is how long an ownership lasts after the last renewal that succeeded was sent. The
	// key outlives it by a second.
	ownerBound = 4 * time.Second
	tickEvery  = time.Second
	passEvery  = 5 * time.Second
	// A tick credits its own interval, up to creditCap; one after more than lateTick, nothing.
	creditCap = time.Second
	lateTick  = 2 * time.Second
	// riseAge is how long after the last heartbeat it saw a tick credits.
	riseAge = 5 * time.Second
	// tickTimeout bounds each call of an owner's tick; observerTimeout, the others.
	tickTimeout     = time.Second
	observerTimeout = 5 * time.Second

	maxObserverRecordBytes = 1024
	maxInstanceBytes       = 256
)

// observerRecord is the value of the key rebuild-observer.
type observerRecord struct {
	Schema   uint8  `json:"schema"`
	Nonce    string `json:"nonce"`
	Instance string `json:"instance"`
}

func (r observerRecord) Validate() error {
	if r.Schema != domain.NodeStateSchema || !domain.ValidOperationID(r.Nonce) || r.Instance == "" || len(r.Instance) > maxInstanceBytes {
		return errors.New("the rebuild observer's record is not valid")
	}
	return nil
}

func decodeObserver(b []byte) error {
	return domain.DecodeStateRecord(b, maxObserverRecordBytes, "rebuild observer", []string{"schema", "nonce", "instance"}, &observerRecord{})
}

type observer struct {
	s        *Service
	instance string
	// now is the monotonic clock.
	now func() time.Duration
	// step runs the rebuild for the ownership w, after a pass that found the policy on, at
	// revision policyRev.
	// ctx ends with the ownership.
	step func(ctx context.Context, w *ownership, policyRev int64) error
	// steps is the running steps: one, and those of former ownerships that have yet to end.
	steps sync.WaitGroup

	// clockMu guards what the goroutines share: own, the ownership's fields that say so, and the
	// two below. It is never held across a call.
	clockMu sync.Mutex
	own     *ownership
	ended   *ownership        // to be logged once clockMu is released
	said    map[string]string // the last error logged, by what it concerns
}

// ownership is one acquisition of the observer's key. Everything it earns and reads ends with it.
type ownership struct {
	rev    int64
	nonce  string
	ctx    context.Context
	cancel context.CancelFunc
	why    string // it ended

	// Under clockMu. It is held once a renewal succeeded: the acquisition may have used a lease that
	// was extended long before. sent is when the last one that succeeded was sent.
	held bool
	sent time.Duration
	// The credit is base, as stored when the ownership began, plus earned: each write sets their sum.
	based        bool
	base, earned uint64
	// As the last pass listed them: the active data nodes, and whether any node is missing.
	active  map[string]bool
	missing bool
	// The last tick; the newest revision under alive/ it read; when an active node's last rose.
	ticked, seen, risen bool
	tickAt, riseAt      time.Duration
	newest              int64

	// The pass's own: the clock as it last read it, and the nodes that others made missing.
	clock    domain.RebuildClock
	clockRev int64
	sights   map[string]sight

	stepping bool        // under clockMu: a step runs
	run      *rebuildRun // the step's own
}

// sight is the credit's whole sum when a pass first saw the state record of revision rev.
type sight struct {
	rev   int64
	total uint64
}

func newObserver(s *Service, instance string) *observer {
	start := time.Now()
	return &observer{s: s, instance: instance, now: func() time.Duration { return time.Since(start) }, said: map[string]string{}}
}

func (o *observer) actor() string { return "rebuild/" + o.instance }

// locked runs f under clockMu, then logs the ownership that f ended.
func (o *observer) locked(f func()) {
	o.clockMu.Lock()
	f()
	w := o.ended
	o.ended = nil
	o.clockMu.Unlock()
	if w != nil {
		slog.Warn("rebuild ownership lost", "instance", o.instance, "revision", w.rev, "reason", w.why)
	}
}

// end needs clockMu.
func (o *observer) end(w *ownership, why string) {
	if o.own != w {
		return
	}
	o.own, w.why = nil, why
	w.cancel()
	if w.held {
		o.ended = w
	}
}

// holding needs clockMu. It ends an ownership whose last renewal is too old.
func (o *observer) holding(w *ownership) bool {
	if w == nil || o.own != w || !w.held {
		return false
	}
	if o.now()-w.sent >= ownerBound {
		o.end(w, "not renewed in time")
		return false
	}
	return true
}

// holds is asked before every credit, write and request.
func (o *observer) holds(w *ownership) (ok bool) {
	o.locked(func() { ok = o.holding(w) })
	return ok
}

// current is the ownership, held or not yet; nil without one.
func (o *observer) current() (w *ownership) {
	o.locked(func() {
		if o.own != nil && o.own.held {
			o.holding(o.own)
		}
		w = o.own
	})
	return w
}

// stillOwner reads the key again after a refused transaction that compared it: if it is not as this
// ownership wrote it, or cannot be read, the ownership ends.
func (o *observer) stillOwner(ctx context.Context, w *ownership) (ok bool) {
	ctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	e, found, err := o.s.kv.Get(ctx, rebuildObserverKey)
	o.locked(func() {
		if err != nil {
			o.end(w, "its key could not be read: "+err.Error())
		} else if !found || e.Rev != w.rev {
			o.end(w, "its key is gone or another's")
		}
		ok = o.holding(w)
	})
	return ok
}

// complain logs an error once, until it changes; nil clears it.
func (o *observer) complain(what string, err error) {
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return
	}
	news := false
	o.locked(func() {
		if err == nil {
			delete(o.said, what)
		} else if o.said[what] != err.Error() {
			o.said[what], news = err.Error(), true
		}
	})
	if news {
		slog.Warn("rebuild observer", "instance", o.instance, "about", what, "err", err)
	}
}

// tick renews the ownership and credits the time since the last tick, or tries to take the ownership.
func (o *observer) tick(ctx context.Context) {
	w := o.current()
	if w == nil {
		w, err := o.acquire(ctx)
		o.complain("ownership", err)
		if w != nil {
			o.renew(ctx, w)
		}
		return
	}
	at := o.now()
	keys, err := o.probe(ctx)
	o.locked(func() { o.credit(w, at, keys, err == nil) })
	o.renew(ctx, w)
}

// acquire takes the ownership if nobody has it, and creates the clock if there is none. It never
// tries while the key is there, not even this instance's own of a lost ownership: that would renew
// its lease.
func (o *observer) acquire(ctx context.Context) (*ownership, error) {
	run := ctx
	ctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	e, ok, err := o.s.kv.Get(ctx, rebuildObserverKey)
	if err != nil {
		return nil, err
	}
	if ok {
		return nil, decodeObserver(e.Value)
	}
	_, modeRev, err := o.s.requireActive(ctx)
	if status.Code(err) == codes.FailedPrecondition {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	nonce, err := newOperationID()
	if err != nil {
		return nil, err
	}
	r := observerRecord{Schema: domain.NodeStateSchema, Nonce: nonce, Instance: o.instance}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	cmps := []kv.Cmp{{Key: rebuildObserverKey}, {Key: identityModeKey(), Rev: modeRev}}
	ops := []kv.Op{{Key: rebuildObserverKey, Value: b, TTL: observerTTL}}
	if _, ok, err := o.s.kv.Get(ctx, rebuildClockKey); err != nil {
		return nil, err
	} else if !ok {
		c, err := domain.EncodeRebuildClock(domain.NewRebuildClock(nonce))
		if err != nil {
			return nil, err
		}
		cmps = append(cmps, kv.Cmp{Key: rebuildClockKey})
		ops = append(ops, kv.Op{Key: rebuildClockKey, Value: c})
	}
	rev, applied, err := o.s.kv.TxnRev(ctx, cmps, ops)
	if err != nil || !applied {
		return nil, err
	}
	w := &ownership{rev: rev, nonce: nonce}
	w.ctx, w.cancel = context.WithCancel(run)
	o.locked(func() { o.own = w })
	return w, nil
}

func (o *observer) renew(ctx context.Context, w *ownership) {
	mine := false
	o.locked(func() { mine = o.own == w })
	if !mine {
		return // renewing would keep its key from the next owner
	}
	sent := o.now()
	ctx, cancel := context.WithTimeout(ctx, tickTimeout)
	defer cancel()
	err := o.s.kv.Renew(ctx, rebuildObserverKey, w.rev)
	taken := false
	o.locked(func() {
		switch {
		case o.own != w:
		case errors.Is(err, kv.ErrLost):
			o.end(w, "its key is gone or another's")
		case w.held && !o.holding(w): // the answer came too late
		case err == nil:
			taken = !w.held
			w.held, w.sent = true, sent
		}
	})
	if taken {
		slog.Info("rebuild ownership taken", "instance", o.instance, "revision", w.rev)
	}
}

// probe reads the keys and revisions under alive/. The pages are not one snapshot, and need not be.
func (o *observer) probe(ctx context.Context) ([]kv.KeyRev, error) {
	ctx, cancel := context.WithTimeout(ctx, tickTimeout)
	defer cancel()
	var out []kv.KeyRev
	for after := ""; ; {
		page, err := o.s.kv.ScanKeys(ctx, prefix+"alive/", after, kv.ScanKeysMaxLimit)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Entries...)
		if page.Done {
			return out, nil
		}
		after = page.Next
	}
}

// credit needs clockMu. It notes the tick made at at, which read keys if ok, and adds its interval
// if the time counts: an active node's heartbeat was recorded at most riseAge ago.
func (o *observer) credit(w *ownership, at time.Duration, keys []kv.KeyRev, ok bool) {
	if o.own != w {
		return
	}
	first, interval := !w.ticked, at-w.tickAt
	late := !first && interval > lateTick
	w.ticked, w.tickAt = true, at
	if !ok || late {
		w.seen, w.risen = false, false
	}
	if !ok {
		return
	}
	// A key counts only if it was written since the last tick read all of them: one that is new to the
	// active set, or to this owner, may be as old as its TTL.
	newest := int64(0)
	if w.seen {
		newest = w.newest
	}
	for _, k := range keys {
		if w.seen && k.Rev > w.newest && w.active[strings.TrimPrefix(k.Key, prefix+"alive/")] {
			w.risen, w.riseAt = true, at
		}
		newest = max(newest, k.Rev)
	}
	w.seen, w.newest = true, newest
	if first || !w.risen || at-w.riseAt > riseAge || !w.based || !w.missing || !o.holding(w) {
		return
	}
	w.earned += uint64(min(interval, creditCap).Microseconds())
}

// keepClock writes the credit, if a node is missing, and returns the clock as stored after that.
func (o *observer) keepClock(ctx context.Context, w *ownership, modeRev int64) (domain.RebuildClock, int64, error) {
	fail := func(err error) (domain.RebuildClock, int64, error) { return domain.RebuildClock{}, 0, err }
	var write, held bool
	var base, earned uint64
	o.locked(func() {
		held = o.holding(w)
		write, base, earned = w.based && w.missing, w.base, w.earned
	})
	if !held {
		return fail(context.Canceled)
	}
	if write {
		next, err := w.clock.Next(base, earned, w.nonce)
		if err != nil {
			return fail(err)
		}
		b, err := domain.EncodeRebuildClock(next)
		if err != nil {
			return fail(err)
		}
		wctx, cancel := context.WithTimeout(ctx, observerTimeout)
		applied, err := o.s.kv.Txn(wctx, []kv.Cmp{
			{Key: rebuildObserverKey, Rev: w.rev},
			{Key: rebuildClockKey, Rev: w.clockRev},
			{Key: identityModeKey(), Rev: modeRev},
		}, []kv.Op{{Key: rebuildClockKey, Value: b}})
		cancel()
		if err == nil && !applied && !o.stillOwner(ctx, w) {
			return fail(context.Canceled)
		}
		// What was earned stays, for the next write.
		if err != nil || applied {
			o.complain("clock write", err)
		}
	}
	// Read it whatever became of the write, which may even commit after this: the next one then finds
	// another revision, and the one after that sets the whole sum again.
	rctx, cancel := context.WithTimeout(ctx, observerTimeout)
	defer cancel()
	c, rev, err := o.s.readClock(rctx)
	if err != nil {
		return fail(err)
	}
	if rev == 0 {
		return fail(errors.New("the rebuild clock is gone"))
	}
	w.clock, w.clockRev = c, rev
	o.locked(func() {
		if held = o.holding(w); held && !w.based {
			w.based, w.base = true, c.CreditedUs
		}
	})
	if !held {
		return fail(context.Canceled)
	}
	return c, rev, nil
}

// StartRebuild runs the observer and the rebuild as the given instance until StopRebuild. The ticks
// have their own goroutine: a slow pass must not delay a renewal.
func (s *Service) StartRebuild(parent context.Context, instance string) {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	if s.rebuildStop != nil {
		return
	}
	o := newObserver(s, instance)
	o.step = o.rebuildStep
	s.rebuildStop = o.start(parent)
}

// start runs the ticks and the passes. stop returns once both, and the steps, have ended.
func (o *observer) start(parent context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Go(func() { every(ctx, tickEvery, func() { o.tick(ctx) }) })
	wg.Go(func() { every(ctx, passEvery, o.pass) })
	return func() {
		cancel()
		wg.Wait()
		o.steps.Wait() // after the passes, which start them
	}
}

// StopRebuild returns once the goroutines have ended, so that the store may then close.
func (s *Service) StopRebuild() {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	if s.rebuildStop != nil {
		s.rebuildStop()
		s.rebuildStop = nil
	}
}

func every(ctx context.Context, d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		f()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
