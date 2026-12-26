package blockhistory

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// spyFile sees each write and sync before the history does, and may fail it.
type spyFile struct {
	historyFile
	onWrite func(b []byte) error
	onSync  func() error
}

func (s spyFile) Write(b []byte) (int, error) {
	if s.onWrite != nil {
		if err := s.onWrite(b); err != nil {
			return 0, err
		}
	}
	return s.historyFile.Write(b)
}

func (s spyFile) datasync() error {
	if s.onSync != nil {
		if err := s.onSync(); err != nil {
			return err
		}
	}
	return s.historyFile.datasync()
}

func (c *client) spy(onWrite func(b []byte) error, onSync func() error) {
	c.create = func(path string) (historyFile, error) {
		f, err := createHistory(path)
		return spyFile{f, onWrite, onSync}, err
	}
}

func start(c *client) <-chan error {
	done := make(chan error, 1)
	go func() { done <- c.run() }()
	return done
}

// stopRunning sends Stop, which only a client that still runs receives, and returns its error.
func stopRunning(t *testing.T, stop chan<- struct{}, done <-chan error) error {
	t.Helper()
	select {
	case stop <- struct{}{}:
	case err := <-done:
		t.Fatalf("the client ended by itself: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the client does not take Stop")
	}
	return ended(t, done)
}

func ended(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the client does not end")
		return nil
	}
}

// paused waits until the client is in the pause after its first burst.
func paused(t *testing.T, c *client) {
	t.Helper()
	waitFor(t, "the pause", func() bool {
		return exists(c.beside("client-pid")) && count(frames(t, c.History), 0, Checkpoint) == 4
	})
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

// The device and the disk see each step: Invokes synced, then Issued, then the call, then the Return
// in the file, unbuffered, before the next sync.
func TestOrderOfTheRecord(t *testing.T) {
	var mu sync.Mutex
	entered := map[string]int{}
	synced := 0
	dev := &memory{}
	c := newClient(config(t, 1, dev))
	c.Bursts = 3
	dev.enter = func(kind uint8, block uint64) error {
		mu.Lock()
		defer mu.Unlock()
		key := fmt.Sprint(kind, block)
		entered[key]++
		all := frames(t, c.History)
		issued := map[uint64]bool{}
		n := 0
		for _, f := range all {
			if f.Type == Issued && fmt.Sprint(f.Kind, f.Block) == key {
				n++
				issued[f.OpID] = true
			}
		}
		if n < entered[key] {
			t.Errorf("call %d of kind and block %s, with %d Issued", entered[key], key, n)
		}
		for i, f := range all {
			if f.Type == Invoke && issued[f.OpID] && i >= synced {
				t.Errorf("%+v: issued before it was synced", f)
			}
		}
		return nil
	}
	c.spy(func(b []byte) error {
		if len(b)%FrameSize != 0 {
			return nil // the header
		}
		f, err := ParseFrame(b[:FrameSize])
		if err != nil || len(b) > FrameSize && f.Type != Invoke && f.Type != Checkpoint {
			t.Errorf("one write of %d bytes: %+v, error %v", len(b), f, err)
		}
		return nil
	}, func() error {
		if exists(c.beside("client-pid")) {
			all := frames(t, c.History)
			if a, b := count(all, 0, Issued), count(all, 0, Return); a != b {
				t.Errorf("%d Issued and %d Returns at the sync of a batch", a, b)
			}
			mu.Lock()
			synced = len(all)
			mu.Unlock()
		}
		return nil
	})
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	verify(t, 1, frames(t, c.History))
}

// With a clock that counts, nothing samples it between Issued and the call, nor between the call
// and the Return.
func TestStampsEncloseTheCall(t *testing.T) {
	var now atomic.Uint64
	var in, out []uint64
	clock := func() uint64 { return now.Add(1) }
	dev := &memory{enter: func(uint8, uint64) error { in = append(in, clock()); return nil }}
	dev.leave = func([]byte) { out = append(out, clock()) }
	c := config(t, 2, dev)
	c.Header.Blocks, c.Clock = []uint64{0}, clock
	r := newClient(c)
	file, err := createHistory(c.History)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	r.rec, r.buf = &recorder{file: file}, make([]byte, maxInFlight*BlockSize)
	ops, err := r.batch(false, Read)
	if err != nil {
		t.Fatal(err)
	}
	var issued uint64
	b, err := os.ReadFile(c.History)
	if err != nil {
		t.Fatal(err)
	}
	for ; len(b) > 0; b = b[FrameSize:] {
		if f, err := ParseFrame(b[:FrameSize]); err != nil {
			t.Fatal(err)
		} else if f.Type == Issued {
			issued = f.Time
		}
	}
	if issued <= ops[0].invoke.Time || issued != in[0]-1 || ops[0].answer.Time != out[0]+1 {
		t.Errorf("issued at %d, in the device from %d to %d, answered at %d", issued, in[0], out[0], ops[0].answer.Time)
	}
}

func TestAnAnswerIsRecordedWhileOthersWait(t *testing.T) {
	var calls atomic.Int32
	hold := make(chan struct{})
	dev := &memory{enter: func(uint8, uint64) error {
		if calls.Add(1) > 5 { // after the opening, one call of the burst ends
			<-hold
		}
		return nil
	}}
	c := newClient(config(t, 1, dev))
	done := start(c)
	waitFor(t, "the one Return, with 15 calls in the device", func() bool {
		return calls.Load() == 4+16 && count(frames(t, c.History), 0, Return) == 5
	})
	close(hold)
	if err := ended(t, done); err != nil {
		t.Error(err)
	}
}

// Stop in the middle of a burst: its answers are kept, then each block is read once, and no more.
func TestStopReadsEveryBlock(t *testing.T) {
	for _, bursting := range []bool{true, false} {
		var calls atomic.Int32
		hold, stop := make(chan struct{}), make(chan struct{})
		dev := &memory{enter: func(uint8, uint64) error {
			if calls.Add(1) > 4 && bursting {
				<-hold
			}
			return nil
		}}
		c := newClient(config(t, 1, dev))
		c.Bursts, c.Pause, c.Stop = 0, time.Hour, stop
		done := start(c)
		want := 4 + 16 + 4
		if bursting {
			waitFor(t, "the burst in the device", func() bool { return calls.Load() == 20 })
		} else {
			want += 4 // the burst's own checkpoint
			paused(t, c)
		}
		stop <- struct{}{}
		close(hold)
		if err := ended(t, done); err != nil {
			t.Error(err)
		}
		all := frames(t, c.History)
		endsWithReads(t, all)
		if n := count(all, 0, Return); n != want || verify(t, 1, all) != 0 {
			t.Errorf("%d answers, not %d", n, want)
		}
	}
}

// An operation that never answers: the client gives up, keeps the lock, and records nothing more.
func TestStopWithoutAnAnswer(t *testing.T) {
	var calls atomic.Int32
	hold, stop, left := make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
	dev := &memory{enter: func(uint8, uint64) error {
		if calls.Add(1) == 7 {
			<-hold
			defer close(left)
		}
		return nil
	}}
	c := newClient(config(t, 1, dev))
	c.Bursts, c.Stop, c.patience = 0, stop, 50*time.Millisecond
	done := start(c)
	waitFor(t, "the call that hangs", func() bool { return calls.Load() == 20 })
	stop <- struct{}{}
	if err := ended(t, done); err == nil || !strings.Contains(err.Error(), "1 operations have no answer") {
		t.Errorf("error %v", err)
	}
	if err := EndSegment(c.History, boottime, testBoot); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Errorf("a segment ended with a call in the device: %v", err)
	}
	before := frames(t, c.History)
	close(hold)
	<-left
	// The late operation has met the recorder once another append is through.
	if err := c.rec.append(Frame{}); err == nil {
		t.Error("the recorder still appends")
	}
	if after := frames(t, c.History); !slices.Equal(before, after) || verify(t, 1, after) != 1 {
		t.Errorf("%d frames, then %d", len(before), len(after))
	}
}

// killClient starts a client whose first burst after Kill stays in the device until hold is
// closed. fail gives the calls after that an error.
func killClient(t *testing.T, fail error) (c *client, kill, stop, hold chan struct{}, calls *atomic.Int32) {
	kill, stop, hold, calls = make(chan struct{}), make(chan struct{}), make(chan struct{}), &atomic.Int32{}
	c = newClient(config(t, 1, &memory{enter: func(uint8, uint64) error {
		if calls.Add(1) > 24 { // the opening and one paced burst
			<-hold
			return fail
		}
		return nil
	}}))
	c.Bursts, c.Pause, c.Kill, c.Stop = 0, time.Hour, kill, stop
	return c, kill, stop, hold, calls
}

func TestKillReady(t *testing.T) {
	c, kill, stop, hold, _ := killClient(t, nil)
	c.killBursts = 3
	killed := false
	c.spy(func(b []byte) error {
		if killed && issuedByKill(b) && exists(c.beside("kill-ready")) {
			t.Error("kill-ready before the burst's last Issued")
		}
		return nil
	}, nil)
	done := start(c)
	paused(t, c)
	if exists(c.beside("kill-ready")) {
		t.Error("kill-ready before the kill")
	}
	killed = true // seen by the client after its receive
	close(kill)
	waitFor(t, "kill-ready", func() bool { return exists(c.beside("kill-ready")) })
	if all := frames(t, c.History); count(all, 0, Issued) != 40 || count(all, 0, Return) != 24 {
		t.Errorf("kill-ready with %d Issued and %d Returns", count(all, 0, Issued), count(all, 0, Return))
	}
	if info, err := os.Lstat(c.beside("kill-ready")); err != nil || info.Mode() != 0o600 {
		t.Errorf("%v, error %v", info, err)
	}
	close(hold)

	// Without a kill, the client stops after its bursts, and waits.
	waitFor(t, "the last burst", func() bool { return count(frames(t, c.History), 0, Checkpoint) == 4+3*4 })
	if err := stopRunning(t, stop, done); err == nil || !strings.Contains(err.Error(), "no kill came in 3 bursts") {
		t.Errorf("error %v", err)
	}
	all := frames(t, c.History)
	if n := count(all, 0, Invoke); n != 24+3*20 || verify(t, 1, all) != 0 {
		t.Errorf("%d operations", n)
	}
	if c.Kill != nil {
		t.Error("the client still selects on Kill, which is closed: it would spin")
	}
}

// issuedByKill says whether b is an Issued of the first burst after Kill, or of what came before it.
func issuedByKill(b []byte) bool {
	f, err := ParseFrame(b[:min(len(b), FrameSize)])
	return err == nil && f.Type == Issued && uint32(f.OpID) <= 40
}

// After kill-ready: a failure ends the issuing, not the client; Stop ends it with an error and no
// final read.
func TestAfterKillReady(t *testing.T) {
	for _, fail := range []error{syscall.EIO, nil} {
		c, kill, stop, hold, _ := killClient(t, fail)
		done := start(c)
		paused(t, c)
		close(kill)
		waitFor(t, "kill-ready", func() bool { return exists(c.beside("kill-ready")) })
		if fail == nil {
			stop <- struct{}{} // while the burst is in the device
		}
		close(hold)
		waitFor(t, "every answer", func() bool { return count(frames(t, c.History), 0, Return) == 40 })
		if fail == nil {
			if err := ended(t, done); err == nil {
				t.Error("a client stopped after kill-ready passes")
			}
		} else {
			if err := EndSegment(c.History, boottime, testBoot); !errors.Is(err, unix.EWOULDBLOCK) {
				t.Errorf("the lock is not held: %v", err)
			}
			if err := stopRunning(t, stop, done); !errors.Is(err, fail) {
				t.Errorf("error %v", err)
			}
		}
		if all := frames(t, c.History); count(all, 0, Invoke) != 40 {
			t.Errorf("%d operations", count(all, 0, Invoke))
		}
	}
}

func TestKillReadyIsThere(t *testing.T) {
	for _, link := range []bool{false, true} {
		c, kill, _, hold, _ := killClient(t, nil)
		target := filepath.Join(t.TempDir(), "target")
		if link {
			if err := os.Symlink(target, c.beside("kill-ready")); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFile(t, c.beside("kill-ready"), []byte("mine"))
		}
		done := start(c)
		paused(t, c)
		close(kill)
		close(hold)
		if err := ended(t, done); !errors.Is(err, os.ErrExist) {
			t.Errorf("error %v", err)
		}
		if exists(target) {
			t.Error("kill-ready was made through a link")
		}
		if b, err := os.ReadFile(c.beside("kill-ready")); !link && string(b) != "mine" {
			t.Errorf("kill-ready is %q, error %v", b, err)
		}
		if all := frames(t, c.History); verify(t, 1, all) != 0 || count(all, 0, Invoke) != 40 {
			t.Errorf("%d operations", count(all, 0, Invoke))
		}
	}
}

// A failure of an operation before the burst is all issued: no kill-ready.
func TestAFailureBeforeKillReady(t *testing.T) {
	c, kill, _, hold, _ := killClient(t, syscall.EIO)
	close(hold)
	returned := make(chan struct{})
	var once sync.Once
	c.spy(func(b []byte) error {
		f, err := ParseFrame(b[:min(len(b), FrameSize)])
		if err == nil && f.Result != 0 {
			once.Do(func() { close(returned) })
		}
		return nil
	}, nil)
	// The burst's last operation gets its Issued only after a failure is recorded.
	clock, samples := c.Clock, atomic.Int32{}
	c.Clock = func() uint64 {
		if uint32(c.ops) == 40 && samples.Add(1) == 2 { // the first is the last Invoke's
			<-returned
			waitFor(t, "the client saw the failure", func() bool { return count(frames(t, c.History), 0, Return) == 39 })
		}
		return clock()
	}
	done := start(c)
	paused(t, c)
	close(kill)
	if err := ended(t, done); !errors.Is(err, syscall.EIO) {
		t.Errorf("error %v", err)
	}
	if exists(c.beside("kill-ready")) {
		t.Error("kill-ready after a failure")
	}
}

// The recorder's first failure ends the client at once, whatever is in the device, and nothing is
// issued or recorded after it.
func TestRecorderFailure(t *testing.T) {
	broken := errors.New("broken")
	for name, test := range map[string]struct {
		at    uint8 // the type of the frame, 0 for the header
		nth   int32
		calls int32 // that reach the device, at most
	}{
		"header": {0, 1, 0}, "first Invokes": {Invoke, 1, 0}, "a burst's Invokes": {Invoke, 2, 4},
		"an Issued": {Issued, 4 + 1, 4}, "a later Issued": {Issued, 4 + 9, 4 + 8}, "a Return": {Return, 4 + 3, 20},
		"a Checkpoint": {Checkpoint, 1, 24},
	} {
		t.Run(name, func(t *testing.T) {
			var calls, seen atomic.Int32
			c := newClient(config(t, 1, &memory{enter: func(uint8, uint64) error { calls.Add(1); return nil }}))
			failed := false
			c.spy(func(b []byte) error {
				if failed {
					t.Error("a write after the failure")
				}
				f, _ := ParseFrame(b[:min(len(b), FrameSize)])
				if f.Type == test.at && seen.Add(1) == test.nth {
					failed = true
					return broken
				}
				return nil
			}, nil)
			if err := c.run(); !errors.Is(err, broken) {
				t.Errorf("error %v", err)
			}
			if n := calls.Load(); n > test.calls {
				t.Errorf("%d calls, not %d", n, test.calls)
			}
		})
	}
	for nth, calls := range map[int32]int32{1: 0, 2: 0, 3: 4} { // the header, the opening, the burst
		var seen, got atomic.Int32
		c := newClient(config(t, 1, &memory{enter: func(uint8, uint64) error { got.Add(1); return nil }}))
		c.spy(nil, func() error {
			if seen.Add(1) == nth {
				return broken
			}
			return nil
		})
		if err := c.run(); !errors.Is(err, broken) || got.Load() != calls {
			t.Errorf("sync %d: %d calls, error %v", nth, got.Load(), err)
		}
	}
}

// After kill-ready only the recorder ends the client without a signal: with calls still in the
// device, and on an answer after the first failed operation.
func TestRecorderFailureAfterKillReady(t *testing.T) {
	broken := errors.New("broken")
	for _, answers := range []int32{1, 2} {
		one := make(chan struct{})
		c, kill, _, hold, calls := killClient(t, syscall.EIO)
		inner := c.Dev.(*memory).enter
		c.Dev.(*memory).enter = func(kind uint8, block uint64) error {
			if n := calls.Load(); n >= 24 && calls.Add(1) <= 24+answers {
				<-one
				return syscall.EIO
			} else if n >= 24 {
				<-hold
				return nil
			}
			return inner(kind, block)
		}
		var returns atomic.Int32
		c.spy(func(b []byte) error {
			f, err := ParseFrame(b[:min(len(b), FrameSize)])
			if err == nil && f.Type == Return && returns.Add(1) == 24+answers {
				return broken
			}
			return nil
		}, nil)
		done := start(c)
		paused(t, c)
		close(kill)
		waitFor(t, "kill-ready", func() bool { return exists(c.beside("kill-ready")) })
		close(one)
		if err := ended(t, done); !errors.Is(err, broken) {
			t.Errorf("error %v", err)
		}
		close(hold)
	}
}

func TestRunRefuses(t *testing.T) {
	calls := func(t *testing.T) Device {
		return &memory{enter: func(uint8, uint64) error { t.Error("an operation"); return syscall.EIO }}
	}
	for _, name := range []string{"history", "client-pid"} {
		for _, link := range []bool{false, true} {
			c := config(t, 1, calls(t))
			path, target := filepath.Join(filepath.Dir(c.History), name), filepath.Join(t.TempDir(), "target")
			writeFile(t, target, []byte("mine"))
			if link {
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile(t, path, []byte("mine"))
			}
			if err := Run(c); !errors.Is(err, os.ErrExist) {
				t.Errorf("%s: error %v", name, err)
			}
			for _, p := range []string{path, target} {
				if b, err := os.ReadFile(p); string(b) != "mine" {
					t.Errorf("%s: %q, error %v", name, b, err)
				}
			}
			if name == "history" && exists(filepath.Join(filepath.Dir(path), "client-pid")) {
				t.Error("client-pid without the lock")
			}
		}
	}
	for name, change := range map[string]func(c *Config){
		"no directory": func(c *Config) { c.History = filepath.Join(filepath.Dir(c.History), "none", "history") },
		"no segment":   func(c *Config) { c.Header.Segment = 0 },
		"five blocks":  func(c *Config) { c.Header.Blocks = []uint64{1, 2, 3, 4, 5} },
		"the budget":   func(c *Config) { c.MaxBytes = MaxBytes + 1 },
	} {
		c := config(t, 1, calls(t))
		change(&c)
		if err := Run(c); err == nil || exists(c.History) {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestEndSegment(t *testing.T) {
	op := uint64(1)<<32 | 1
	read := Frame{Kind: Read, OpID: op, Block: 9}
	history := func() []byte {
		invoke, issued := read, read
		invoke.Type, invoke.Time = Invoke, 5
		issued.Type, issued.Time = Issued, 20
		b := segment(t, 1, testNonce, invoke, issued)
		h, _, err := ReadHeader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		h.BootID = testBoot
		header, err := h.Append(nil)
		if err != nil {
			t.Fatal(err)
		}
		return append(header, b[len(header):]...)
	}()
	const boot = "b0010203-0405-0607-0809-0a0b0c0d0e0f"
	torn := func(n int) []byte { return append(slices.Clone(history), bytes.Repeat([]byte{7}, n)...) }
	flipped := slices.Clone(history)
	flipped[len(flipped)-1]++
	ended := Frame{Type: End, Block: NoBlock, Sequence: 3, Time: 30}.Append(slices.Clone(history))
	for name, test := range map[string]struct {
		history       []byte
		mark          string // "" for no file
		now           uint64
		ok            bool
		before, after uint64
	}{
		"no kill":                   {history, "", 20, true, 0, 0},
		"a kill":                    {history, boot + " 21 25\n", 30, true, 21, 25},
		"a kill in one instant":     {history, boot + " 21 21\n", 30, true, 21, 21},
		"a torn byte":               {torn(1), "", 30, true, 0, 0},
		"a torn frame":              {torn(FrameSize - 1), "", 30, true, 0, 0},
		"more than a torn frame":    {torn(FrameSize), "", 30, false, 0, 0},
		"a wrong CRC":               {flipped, "", 30, false, 0, 0},
		"an End":                    {ended, "", 40, false, 0, 0},
		"an End and a torn byte":    {append(slices.Clone(ended), 7), "", 40, false, 0, 0},
		"no header":                 {history[:20], "", 30, false, 0, 0},
		"a clock before the frames": {history, "", 19, false, 0, 0},
		"a clock before the kill":   {history, boot + " 21 25\n", 24, false, 0, 0},
		"an empty mark":             {history, "\n", 30, false, 0, 0},
		"a mark of another boot":    {history, "c" + boot[1:] + " 21 25\n", 30, false, 0, 0},
		"a mark that is cut":        {history, boot + " 21 2", 30, false, 0, 0},
		"a mark and more":           {history, boot + " 21 25\n\n", 30, false, 0, 0},
		"a mark of 201 bytes":       {history, boot + " 21 25\n" + strings.Repeat(" ", 200), 30, false, 0, 0},
		"a mark with one sample":    {history, boot + " 0 25\n", 30, false, 0, 0},
		"a mark that goes back":     {history, boot + " 25 21\n", 30, false, 0, 0},
		"a mark in another form":    {history, boot + " 021 25\n", 30, false, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "history")
			writeFile(t, path, test.history)
			if test.mark != "" {
				writeFile(t, filepath.Join(dir, "kill-mark"), []byte(test.mark))
			}
			err := EndSegment(path, func() uint64 { return test.now }, testBoot)
			want := test.history
			if test.ok {
				end := Frame{Type: End, Sequence: 3, Block: NoBlock, Time: test.now, ValueID: test.before, ValueBlock: test.after}
				want = end.Append(slices.Clone(history))
			}
			if got, _ := os.ReadFile(path); (err == nil) != test.ok || !bytes.Equal(got, want) {
				t.Errorf("error %v, %d bytes, want %d", err, len(got), len(want))
			}
		})
	}

	dir := t.TempDir()
	path, mark := filepath.Join(dir, "history"), filepath.Join(dir, "kill-mark")
	writeFile(t, path, history)
	clock := func() uint64 { return 30 }
	refused := func(what, path string, boot [16]byte) {
		t.Helper()
		if err := EndSegment(path, clock, boot); err == nil {
			t.Errorf("%s: it ended", what)
		}
	}
	refused("another boot", path, [16]byte{1})
	link, target, fifo := filepath.Join(dir, "link"), filepath.Join(dir, "target"), filepath.Join(dir, "fifo")
	writeFile(t, target, []byte(boot+" 21 25\n"))
	if err := errors.Join(os.Symlink(path, link), unix.Mkfifo(fifo, 0o600)); err != nil {
		t.Fatal(err)
	}
	refused("a link", link, testBoot)
	refused("a FIFO", fifo, testBoot)
	refused("no file", filepath.Join(dir, "none"), testBoot)
	if err := os.Symlink(target, mark); err != nil {
		t.Fatal(err)
	}
	refused("a mark that is a link", path, testBoot)
	if err := errors.Join(os.Remove(mark), unix.Mkfifo(mark, 0o600)); err != nil {
		t.Fatal(err)
	}
	refused("a mark that is a FIFO", path, testBoot)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, history) {
		t.Errorf("a refused end changed the history, error %v", err)
	}
}
