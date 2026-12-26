//go:build historylies

// The proof that the check of a run's history can fail (docs/issues/49, S16): devices that lie in
// one way each, under the real client, and what check_history says of it. `make history-lies` builds
// the checker and runs this, on Linux.

package blockhistory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// The device lies about lieBlock only. Both are of testBlocks.
const lieBlock, otherBlock = 3, 5

// The calls on one block, counted over the run. A batch begins after the last one's answers, so
// each number is always the same step, though the four calls of a burst come in any order.
const (
	firstBurst = 2  // to 5; 1 is the opening write
	quietRead  = 6  // the first burst's checkpoint
	lastBurst  = 7  // to 10: the segment's last; a kill comes in it
	nextRead   = 11 // the last burst's checkpoint or, after a kill, the next segment's first read
	laterRead  = 16 // after a kill: the checkpoint of the next segment's burst
)

// lie is what the device does. Both writes of a burst are lost: they overlap, so the loss of one
// alone is no violation.
type lie int

const (
	lostWrites   lie = iota // lastBurst's writes are acknowledged and dropped
	staleRead               // nextRead gives what quietRead gave, and the read after it the truth
	lateWrite               // a write that the kill left unanswered takes effect before laterRead
	foreignBlock            // nextRead gives otherBlock's value
	tornBlock               // nextRead gives half of the new value and half of the old one
)

// oneByOne serializes the calls: no file system promises that overlapping ones are atomic.
type oneByOne struct {
	mu  sync.Mutex
	dev Device
}

func (o *oneByOne) ReadAt(p []byte, off int64) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dev.ReadAt(p, off)
}

func (o *oneByOne) WriteAt(p []byte, off int64) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dev.WriteAt(p, off)
}

// liar passes everything on to dev, but for its lie. Without lying it takes the same path.
type liar struct {
	dev   Device
	lie   lie
	lying bool
	// kill asks the client for the burst of a kill, which closes killed. Both are nil without one.
	kill, killed chan struct{}

	calls  atomic.Int32
	told   atomic.Bool
	before []byte // what quietRead gave
	once   sync.Once
	late   []byte // the first write that the kill left unanswered
}

func (d *liar) next() int32 {
	n := d.calls.Add(1)
	if n == firstBurst && d.kill != nil {
		d.kill <- struct{}{} // taken during this burst, so the next one is the kill's
	}
	return n
}

func (d *liar) dies() (int, error) {
	<-d.killed
	return 0, syscall.EIO // what a ublk device answers once its target is gone
}

func (d *liar) WriteAt(p []byte, off int64) (int, error) {
	if off != lieBlock*BlockSize {
		return d.dev.WriteAt(p, off)
	}
	if n := d.next(); n >= lastBurst && n < nextRead {
		switch {
		case d.lie == lateWrite:
			d.once.Do(func() { d.late = slices.Clone(p) })
			return d.dies()
		case d.lie == lostWrites && d.lying:
			d.told.Store(true)
			return len(p), nil
		}
	}
	return d.dev.WriteAt(p, off)
}

func (d *liar) ReadAt(p []byte, off int64) (int, error) {
	if off != lieBlock*BlockSize {
		return d.dev.ReadAt(p, off)
	}
	n := d.next()
	if d.lie == lostWrites && d.killed != nil && n >= lastBurst && n < nextRead {
		return d.dies() // so that the kill leaves something open, but no write
	}
	// Without lying the late write takes effect too, but before the next segment's first answer.
	if d.lie == lateWrite && (d.lying && n == laterRead || !d.lying && n == nextRead) {
		copy(p, d.late)
		if size, err := d.dev.WriteAt(p, off); err != nil {
			return size, err
		}
		d.told.Store(d.lying)
	}
	size, err := d.dev.ReadAt(p, off)
	if err != nil {
		return size, err
	}
	if n == quietRead {
		d.before = slices.Clone(p)
	}
	if n == nextRead && d.lying {
		switch d.lie {
		case staleRead:
			copy(p, d.before)
			d.told.Store(true)
		case tornBlock:
			copy(p[BlockSize/2:], d.before[BlockSize/2:])
			d.told.Store(true)
		case foreignBlock:
			size, err = d.dev.ReadAt(p, otherBlock*BlockSize)
			d.told.Store(true)
		}
	}
	return size, err
}

// runKilled runs a segment's client whose device dies in the last burst.
func runKilled(t *testing.T, c Config, d *liar) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan error, 1)
	c.Bursts, c.Kill, c.Stop = 0, d.kill, stop
	go func() { done <- Run(c) }()
	dir := filepath.Dir(c.History)
	waitFor(t, "kill-ready", func() bool {
		_, err := os.Stat(filepath.Join(dir, "kill-ready"))
		return err == nil
	})
	b, before, after := testBoot, boottime(), boottime()
	writeFile(t, filepath.Join(dir, "kill-mark"),
		fmt.Appendf(nil, "%x-%x-%x-%x-%x %d %d\n", b[:4], b[4:6], b[6:8], b[8:10], b[10:], before, after))
	close(d.killed)
	close(stop)
	if err := <-done; !errors.Is(err, syscall.EIO) {
		t.Fatalf("the killed segment's client: %v", err)
	}
}

type verdict struct {
	Verdict, Reason string
	Violation       *struct {
		Kind       string
		Block      uint64
		Operations []struct {
			OpID uint64 `json:"op_id"`
		}
	}
	Segments []struct {
		Killed           bool
		InFlightAtKill   int   `json:"in_flight_at_kill"`
		LiveTargetErrors []any `json:"live_target_errors"`
	}
}

// check runs the checker on the sealed run in dir.
func check(t *testing.T, checker, dir string) (v verdict, code int, out []byte) {
	t.Helper()
	cmd := exec.Command(checker, "--manifest", filepath.Join(dir, "manifest"))
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil && !errors.As(err, new(*exec.ExitError)) {
		t.Fatalf("the checker: %v", err)
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("the checker, %v, printed %q: %v", cmd.ProcessState, out, err)
	}
	return v, cmd.ProcessState.ExitCode(), out
}

func TestLies(t *testing.T) {
	checker := os.Getenv("FLAMINIO_CHECK_HISTORY")
	if info, err := os.Stat(checker); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("FLAMINIO_CHECK_HISTORY=%q is not the built check_history (make history-lies): %v", checker, err)
	}
	// The operations of a segment are numbered: 4 of the opening, 16 of a burst, 4 of its checkpoint.
	// lieBlock is the second block.
	const first, checkpoint = 2, 4 + 16 + 2
	for _, test := range []struct {
		name     string
		lie      lie
		killed   bool // and a second segment
		inFlight int  // writes at the kill
		kind     string
		read     uint64 // the operation that shows it
	}{
		{"a lost write", lostWrites, false, 0, "lost_write", 1<<32 | 20 + checkpoint},
		{"a lost write at a change of segment", lostWrites, true, 0, "lost_write", 2<<32 | first},
		{"a stale read", staleRead, false, 0, "stale_read", 1<<32 | 20 + checkpoint},
		{"a write that resurfaced", lateWrite, true, 2, "resurfaced_write", 2<<32 | checkpoint},
		{"another block's value", foreignBlock, false, 0, "foreign_content", 1<<32 | 20 + checkpoint},
		{"a torn block", tornBlock, false, 0, "foreign_content", 1<<32 | 20 + checkpoint},
	} {
		for _, lying := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", test.name, lying), func(t *testing.T) {
				disk, run := diskFile(t), t.TempDir()
				dev, closeDevice, err := OpenDevice(disk)
				if err != nil {
					t.Fatalf("this needs a file system with O_DIRECT, and a user who is not root: %v", err)
				}
				defer closeDevice()
				d := &liar{dev: &oneByOne{dev: dev}, lie: test.lie, lying: lying}
				segments := 1
				if test.killed {
					d.kill, d.killed = make(chan struct{}), make(chan struct{})
					segments = 2
				}
				for segment := 1; segment <= segments; segment++ {
					c := config(t, uint64(segment), d)
					if segment == 1 && test.killed {
						runKilled(t, c, d)
					} else {
						c.Bursts = 3 - segments
						if err := Run(c); err != nil {
							t.Fatal(err)
						}
					}
					if err := EndSegment(c.History, boottime, testBoot); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(c.History, segmentPath(run, segment)); err != nil {
						t.Fatal(err)
					}
				}
				if err := Seal(run); err != nil {
					t.Fatal(err)
				}
				if d.told.Load() != lying {
					t.Fatalf("the device lied: %v", !lying)
				}

				v, code, out := check(t, checker, run)
				if len(v.Segments) != segments || v.Segments[0].Killed != test.killed ||
					v.Segments[0].InFlightAtKill != test.inFlight || len(v.Segments[0].LiveTargetErrors) != 0 {
					t.Errorf("the segments: %s", out)
				}
				if !lying {
					if code != 0 || v.Verdict != "pass" || v.Violation != nil {
						t.Errorf("no lie, but exit code %d: %s", code, out)
					}
					return
				}
				if code != 1 || v.Verdict != "violation" || v.Violation == nil ||
					v.Violation.Kind != test.kind || v.Violation.Block != lieBlock {
					t.Fatalf("not a %s on block %d, but exit code %d: %s", test.kind, lieBlock, code, out)
				}
				// It rests on the first read that the lie made wrong.
				ops := v.Violation.Operations
				if n := len(ops); n == 0 || ops[n-1].OpID != test.read {
					t.Errorf("its last operation is not %d: %s", test.read, out)
				}
			})
		}
	}
}
