package blockhistory

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var (
	testBoot   = [16]byte{0xb0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	testNonce  = goldenNonce()
	testBlocks = []uint64{0, 3, 5, 6}
)

func boottime() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		panic(err)
	}
	return uint64(ts.Nano())
}

// waitFor polls until ok; a state that never comes fails the test.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

// memory is a device that keeps its blocks in a map. enter runs as a call begins, and may hold or
// fail it; leave runs on a block that was read.
type memory struct {
	mu     sync.Mutex
	blocks map[int64][]byte
	enter  func(kind uint8, block uint64) error
	leave  func(p []byte)
}

func (m *memory) call(kind uint8, p []byte, off int64) (int, error) {
	if m.enter != nil {
		if err := m.enter(kind, uint64(off/BlockSize)); err != nil {
			return 0, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks == nil {
		m.blocks = map[int64][]byte{}
	}
	if kind == Write {
		m.blocks[off] = slices.Clone(p)
		return len(p), nil
	}
	clear(p)
	copy(p, m.blocks[off])
	if m.leave != nil {
		m.leave(p)
	}
	return len(p), nil
}

func (m *memory) ReadAt(p []byte, off int64) (int, error)  { return m.call(Read, p, off) }
func (m *memory) WriteAt(p []byte, off int64) (int, error) { return m.call(Write, p, off) }

// config is a client of one burst in a new directory.
func config(t *testing.T, segment uint64, dev Device) Config {
	return Config{
		Dev: dev, History: filepath.Join(t.TempDir(), "history"), MaxBytes: MaxBytes, Bursts: 1, Clock: boottime,
		Header: Header{RunNonce: testNonce, Segment: segment, BootID: testBoot, Node: "fl-a", Blocks: testBlocks},
	}
}

func frames(t *testing.T, path string) []Frame {
	t.Helper()
	b, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var all []Frame
	if _, _, err := scan(b, func(f Frame) { all = append(all, f) }); err != nil {
		t.Fatal(err)
	}
	return all
}

func count(all []Frame, kind uint8, types ...uint8) (n int) {
	for _, f := range all {
		if slices.Contains(types, f.Type) && (kind == 0 || f.Kind == kind) {
			n++
		}
	}
	return n
}

// verify checks what every history must hold, however its client ended: the order of each
// operation's frames, and the opening of the segment. It returns the operations without a Return.
func verify(t *testing.T, segment uint64, all []Frame) (unanswered int) {
	t.Helper()
	invoked, issued, answered := map[uint64]Frame{}, map[uint64]Frame{}, map[uint64]Frame{}
	opened := map[uint64]uint8{} // by block: the type of its first operation's last frame
	first := map[uint64]uint64{}
	values := map[uint64]bool{}
	want := Write
	if segment > 1 {
		want = Read
	}
	for _, f := range all {
		in, is := invoked[f.OpID], issued[f.OpID]
		switch f.Type {
		case Invoke:
			if in.Type != 0 || f.OpID>>32 != segment {
				t.Errorf("%+v: its id was used, or is of another segment", f)
			}
			if _, ok := first[f.Block]; !ok {
				first[f.Block] = f.OpID
				if f.Kind != want {
					t.Errorf("%+v: opens its block", f)
				}
			} else if opened[f.Block] != Return {
				t.Errorf("%+v: before the answer of the block's opening", f)
			}
			if f.Kind == Write && (values[f.ValueID] || f.ValueNonce != testNonce) {
				t.Errorf("%+v: a value again, or of another run", f)
			}
			values[f.ValueID] = true
			invoked[f.OpID] = f
		case Issued:
			if in.Type == 0 || is.Type != 0 || f.Time < in.Time || f.Kind != in.Kind || f.Block != in.Block {
				t.Errorf("%+v: issued after %+v, %+v", f, in, is)
			}
			issued[f.OpID] = f
		case Return:
			if is.Type == 0 || answered[f.OpID].Type != 0 || f.Time < is.Time {
				t.Errorf("%+v: answers %+v", f, is)
			}
			if f.Kind == Write && f.ValueID != in.ValueID {
				t.Errorf("%+v: answers %+v", f, in)
			}
			answered[f.OpID] = f
			if first[f.Block] == f.OpID && f.Result == 0 {
				opened[f.Block] = Return
			}
		case Checkpoint:
			if r := answered[f.OpID]; r.Kind != Read || r.Result != 0 || r.Block != f.Block || f.Time < r.Time {
				t.Errorf("%+v: after %+v", f, r)
			}
			if len(answered) != len(invoked) {
				t.Errorf("%+v: with operations in flight", f)
			}
		}
	}
	return len(invoked) - len(answered)
}

// endsWithReads checks the final reads: of each block, once, with a Checkpoint.
func endsWithReads(t *testing.T, all []Frame) {
	t.Helper()
	n := len(testBlocks)
	if len(all) < 4*n {
		t.Fatalf("%d frames", len(all))
	}
	tail := all[len(all)-4*n:]
	if count(tail, Read, Invoke) != n || count(tail, Read, Return) != n || count(tail, Read, Checkpoint) != n {
		t.Errorf("the history ends with %+v", tail)
	}
}

func diskFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk")
	writeFile(t, path, make([]byte, 8*BlockSize))
	return path
}

// Two segments on one file, through O_DIRECT, end and seal.
func TestTwoSegmentsOnAFile(t *testing.T) {
	disk, run := diskFile(t), t.TempDir()
	for segment := uint64(1); segment <= 2; segment++ {
		dev, closeDevice, err := OpenDevice(disk)
		if err != nil {
			t.Fatalf("O_DIRECT on %s: %v", disk, err)
		}
		c := config(t, segment, dev)
		c.Bursts = 3
		if err := errors.Join(Run(c), closeDevice()); err != nil {
			t.Fatal(err)
		}
		all := frames(t, c.History)
		if n := verify(t, segment, all); n != 0 {
			t.Errorf("%d operations without an answer", n)
		}
		endsWithReads(t, all)
		if n := count(all, 0, Invoke); n != 4+3*(16+4)+4 {
			t.Errorf("%d operations", n)
		}
		for _, f := range all {
			if f.Foreign || f.Result != 0 || f.Type == Return && f.ValueNonce != testNonce {
				t.Errorf("%+v", f)
			}
		}
		dir := filepath.Dir(c.History)
		if pid, err := os.ReadFile(filepath.Join(dir, "client-pid")); string(pid) != fmt.Sprintln(os.Getpid()) {
			t.Errorf("client-pid %q, error %v", pid, err)
		}
		for _, name := range []string{"history", "client-pid"} {
			if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%s: %v, error %v", name, info, err)
			}
		}
		if err := EndSegment(c.History, boottime, testBoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(c.History, segmentPath(run, int(segment))); err != nil {
			t.Fatal(err)
		}
	}
	if err := Seal(run); err != nil {
		t.Error(err)
	}
}

// Each batch is in the device at once: the calls of a batch wait for one another.
func TestBatchesOverlap(t *testing.T) {
	for segment := uint64(1); segment <= 2; segment++ {
		var mu sync.Mutex
		here := map[string]int{}
		full := make(chan struct{})
		batches := []map[string]int{{}, {}, {}, {}} // opening, burst, checkpoint, final reads
		for _, b := range testBlocks {
			batches[0][fmt.Sprint([]uint8{Write, Read}[segment-1], b)] = 1
			batches[1][fmt.Sprint(Write, b)], batches[1][fmt.Sprint(Read, b)] = 2, 2
			batches[2][fmt.Sprint(Read, b)], batches[3][fmt.Sprint(Read, b)] = 1, 1
		}
		dev := &memory{enter: func(kind uint8, block uint64) error {
			mu.Lock()
			if len(batches) == 0 {
				mu.Unlock()
				return errors.New("a call after the final reads")
			}
			here[fmt.Sprint(kind, block)]++
			mine := full
			if fmt.Sprint(here) == fmt.Sprint(batches[0]) {
				close(full)
				batches, here, full = batches[1:], map[string]int{}, make(chan struct{})
			}
			mu.Unlock()
			select {
			case <-mine:
				return nil
			case <-time.After(20 * time.Second):
				return errors.New("its batch did not come")
			}
		}}
		if err := Run(config(t, segment, dev)); err != nil {
			t.Error(err)
		}
		if len(batches) != 0 {
			t.Errorf("batches left: %v", batches)
		}
	}
}

func TestAFailedOperationEndsTheClient(t *testing.T) {
	for name, test := range map[string]struct {
		segment uint64
		kind    uint8
		err     error
		result  int32
		invoked int // operations in the history: none after the batch that failed
	}{
		"a write of the burst":  {1, Write, syscall.ENOSPC, int32(syscall.ENOSPC), 4 + 16},
		"a read of the burst":   {1, Read, &os.PathError{Err: syscall.EROFS}, int32(syscall.EROFS), 4 + 16},
		"another kind of error": {1, Read, io.EOF, int32(syscall.EIO), 4 + 16},
		"no error's number":     {1, Read, syscall.Errno(0), int32(syscall.EIO), 4 + 16},
		"an opening read":       {2, Read, syscall.EIO, int32(syscall.EIO), 4},
	} {
		t.Run(name, func(t *testing.T) {
			var once sync.Once
			var writes sync.Map
			dev := &memory{enter: func(kind uint8, block uint64) (err error) {
				_, again := writes.LoadOrStore(block, true)
				if kind == test.kind && block == 3 && (again || kind == Read) {
					once.Do(func() { err = test.err })
				}
				return err
			}}
			c := config(t, test.segment, dev)
			c.Bursts = 0
			if err := Run(c); !errors.Is(err, syscall.Errno(test.result)) {
				t.Errorf("error %v", err)
			}
			all := frames(t, c.History)
			failed := 0
			for _, f := range all {
				if f.Result != 0 {
					failed++
					if f.Result != test.result || f.Kind != test.kind || f.Block != 3 {
						t.Errorf("%+v", f)
					}
				}
			}
			if n := count(all, 0, Invoke); failed != 1 || n != test.invoked || count(all, 0, Return) != n {
				t.Errorf("%d failures, %d operations, %d answers", failed, n, count(all, 0, Return))
			}
		})
	}
}

// short gives half of a block, without an error.
type short struct{ memory }

func (s *short) WriteAt(p []byte, off int64) (int, error) {
	return s.memory.WriteAt(p[:BlockSize/2], off)
}

func TestAShortWriteIsNoAnswer(t *testing.T) {
	if err := Run(config(t, 1, &short{})); !errors.Is(err, syscall.EIO) {
		t.Errorf("error %v", err)
	}
}

// What a read finds is recorded as it is, and only a value of the run and block is a checkpoint.
func TestForeignContent(t *testing.T) {
	other := testNonce
	other[0]++
	torn := func(p []byte) { p[BlockSize-1]++ }
	for name, test := range map[string]struct {
		change  func(p []byte)
		foreign bool
		value   Frame
	}{
		"torn":          {torn, true, Frame{}},
		"another block": {func(p []byte) { PutValue(p, testNonce, 9, 7) }, false, Frame{ValueNonce: testNonce, ValueBlock: 9, ValueID: 7}},
		"another run":   {func(p []byte) { PutValue(p, other, 0, 7) }, false, Frame{ValueNonce: other, ValueID: 7}},
	} {
		t.Run(name, func(t *testing.T) {
			var sum [32]byte
			c := config(t, 1, &memory{leave: func(p []byte) {
				test.change(p)
				sum = sha256.Sum256(p)
			}})
			c.Header.Blocks = []uint64{0}
			// The burst's writes and reads overlap, so only the last read's content is known.
			if err := Run(c); err != nil {
				t.Fatal(err)
			}
			all := frames(t, c.History)
			r := all[len(all)-1]
			if !test.foreign {
				sum = [32]byte{}
			}
			if r.Type != Return || r.Result != 0 || r.Foreign != test.foreign || r.ForeignSum != sum ||
				r.ValueNonce != test.value.ValueNonce || r.ValueBlock != test.value.ValueBlock || r.ValueID != test.value.ValueID {
				t.Errorf("%+v", r)
			}
			if n := count(all, 0, Checkpoint); n != 0 {
				t.Errorf("%d checkpoints", n)
			}
		})
	}
}

// The history with its End takes the budget to the last byte, and never one more.
func TestBudget(t *testing.T) {
	c := config(t, 1, &memory{})
	c.Header.Blocks = []uint64{5}
	header, err := c.Header.Append(nil)
	if err != nil {
		t.Fatal(err)
	}
	// One block: the opening 3, the burst 12, its checkpoint 4, the final read 4, the End.
	c.MaxBytes = int64(len(header)) + 24*FrameSize
	for _, less := range []int64{0, 1} {
		c.Dev, c.History = &memory{}, filepath.Join(t.TempDir(), "history")
		c.MaxBytes -= less
		if err := Run(c); (err != nil) != (less > 0) {
			t.Errorf("%d bytes less: error %v", less, err)
		}
		if err := EndSegment(c.History, boottime, testBoot); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(c.History)
		if want := c.MaxBytes - less*(4*FrameSize-1); err != nil || info.Size() != want {
			t.Errorf("%d bytes less: size %d, want %d, error %v", less, info.Size(), want, err)
		}
	}
}

func TestOpenDevice(t *testing.T) {
	dir, file := t.TempDir(), diskFile(t)
	link, fifo := filepath.Join(dir, "link"), filepath.Join(dir, "fifo")
	if err := errors.Join(os.Symlink(file, link), unix.Mkfifo(fifo, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		uid  int
	}{
		{file, 0}, {"/dev/sda", 0}, {"/dev/ublkb01", 0}, {"/dev/ublkb", 0}, {"/dev/ublkb1p1", 0}, {"/dev/../dev/ublkb1", 0},
		{"/dev/ublkb1\n", 0}, {link, 1}, {fifo, 1}, {dir, 1}, {"/dev/null", 1}, {filepath.Join(dir, "none"), 1},
	} {
		_, closeDevice, err := openDevice(test.path, test.uid)
		if err == nil {
			_ = closeDevice()
			t.Errorf("%q opened for uid %d", test.path, test.uid)
		} else if test.uid == 0 && !strings.Contains(err.Error(), "root") {
			t.Errorf("%q: opened before it was refused: %v", test.path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "none")); err == nil {
		t.Error("a missing device was made")
	}

	for _, mode := range []os.FileMode{0, os.ModeDevice, os.ModeDevice | os.ModeCharDevice, os.ModeDir, os.ModeNamedPipe} {
		if taken(true, mode|0o600) != (mode == os.ModeDevice) || taken(false, mode|0o600) != (mode == 0) {
			t.Errorf("%v: taken as a ublk device %v, as a file %v", mode, taken(true, mode), taken(false, mode))
		}
	}

	dev, closeDevice, err := openDevice(file, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDevice()
	flags, err := unix.FcntlInt(dev.(*os.File).Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_DIRECT == 0 {
		t.Errorf("flags %#x, error %v", flags, err)
	}
}

const childEnv = "FLAMINIO_HISTORY_CHILD" // disk, history and segment, one a line

// TestChild is the client that TestKilledClients kills: this binary, started again.
func TestChild(t *testing.T) {
	args := strings.Split(os.Getenv(childEnv), "\n")
	if len(args) != 3 {
		t.Skip("started by TestKilledClients")
	}
	segment, err := strconv.ParseUint(args[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := OpenDevice(args[0])
	if err != nil {
		t.Fatal(err)
	}
	c := config(t, segment, dev)
	c.History, c.Bursts = args[1], 0
	// If the parent is gone, its pipe ends, and so does this client.
	stop := make(chan struct{})
	c.Stop = stop
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stop)
	}()
	if err := Run(c); err != nil {
		t.Fatal(err)
	}
}

// Clients killed at random moments, one segment after the other on one file, and a last one that is
// stopped: each value on the file has its record, and each history ends and seals.
func TestKilledClients(t *testing.T) {
	disk, run := diskFile(t), t.TempDir()
	recorded := map[uint64]uint64{} // the block of each write's value
	const segments = 6
	for segment := uint64(1); segment <= segments; segment++ {
		history := filepath.Join(t.TempDir(), "history")
		child := exec.Command(os.Args[0], "-test.run=^TestChild$", "-test.v")
		child.Env = append(os.Environ(), fmt.Sprintf("%s=%s\n%s\n%d", childEnv, disk, history, segment))
		stdin, err := child.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		child.Stdout, child.Stderr = &out, &out
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		answers, spin := uint64(4+rand.IntN(120)), rand.IntN(2000)
		ended := time.Now().Add(30 * time.Second)
		for n := uint64(0); n < answers && time.Now().Before(ended); {
			n, _ = Answers(history) // not there yet, or its header is not
		}
		for range spin {
			_ = boottime()
		}
		if segment == segments {
			_ = stdin.Close()
			if err := child.Wait(); err != nil {
				t.Fatalf("the last client, which is stopped: %v\n%s", err, &out)
			}
		} else {
			errKill := child.Process.Kill()
			_ = child.Wait()
			_ = stdin.Close()
			if errKill != nil || child.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("the client was not killed: %v, %v\n%s", errKill, child.ProcessState, &out)
			}
		}

		all := frames(t, history)
		if n := count(all, 0, Return); uint64(n) < answers {
			t.Fatalf("%d answers, not %d\n%s", n, answers, &out)
		}
		verify(t, segment, all)
		for _, f := range all {
			if f.Type == Invoke && f.Kind == Write {
				recorded[f.ValueID] = f.Block
			}
		}
		content, err := os.ReadFile(disk)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range testBlocks {
			nonce, of, id, ok := ParseValue(content[block*BlockSize:][:BlockSize])
			if at, known := recorded[id]; !ok || nonce != testNonce || of != block || !known || at != block {
				t.Errorf("segment %d: block %d holds write %#x of block %d, without a record", segment, block, id, of)
			}
		}
		if err := EndSegment(history, boottime, testBoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(history, segmentPath(run, int(segment))); err != nil {
			t.Fatal(err)
		}
	}
	if err := Seal(run); err != nil {
		t.Error(err)
	}
}
