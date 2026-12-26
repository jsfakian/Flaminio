package blockhistory

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Device is what the workload reads and writes, a block at a time, from memory aligned to
// BlockSize. An operation's error is a syscall.Errno; any other is recorded as EIO.
type Device interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
}

// Config describes one segment's client.
type Config struct {
	Dev      Device
	History  string
	Header   Header
	MaxBytes int64
	// Pause is the time between bursts.
	Pause time.Duration
	// Bursts ends the workload after so many, as Stop does; 0 waits for Stop.
	Bursts int
	// Kill starts the bursts back to back before a kill (SIGUSR1). Stop ends the client (SIGTERM).
	Kill, Stop <-chan struct{}
	// Clock is CLOCK_BOOTTIME in nanoseconds.
	Clock func() uint64
}

const (
	// maxInFlight is one burst: two writes and two reads of each of the four blocks.
	maxInFlight = 16
	burstBlocks = 4
)

// Run runs a segment's client. It returns nil only after Stop, every answer and the final reads.
//
// Its files are History, and client-pid and kill-ready beside it. From kill-ready on, it returns
// before Stop only if the recorder failed. If it returns with operations still in the device, their
// answers are not recorded, and History stays locked until they end or the process does.
func Run(c Config) error { return newClient(c).run() }

type client struct {
	Config
	patience   time.Duration // for the last answers, once the client ends
	killBursts int           // back to back, before it gives the kill up
	create     func(path string) (historyFile, error)

	rec         *recorder
	buf         []byte
	ops, writes uint32 // ids given
	inFlight    int
	failed      error            // the first failure of an operation, or of kill-ready
	expired     <-chan time.Time // the end of patience
	stopped     bool             // Stop came
	killing     bool             // Kill came
	ready       bool             // kill-ready is made
}

func newClient(c Config) *client {
	return &client{Config: c, patience: 30 * time.Second, killBursts: 1000, create: createHistory}
}

func (c *client) run() (err error) {
	header, err := c.Header.Append(nil)
	if err != nil {
		return err
	}
	if n := len(c.Header.Blocks); n > burstBlocks {
		return fmt.Errorf("%d blocks, not 1..%d", n, burstBlocks)
	}
	if c.MaxBytes > MaxBytes {
		return fmt.Errorf("a budget of %d bytes, more than the run's %d", c.MaxBytes, MaxBytes)
	}
	c.buf, err = unix.Mmap(-1, 0, maxInFlight*BlockSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return os.NewSyscallError("mmap", err)
	}
	file, err := c.create(c.History)
	if err != nil {
		return errors.Join(err, unix.Munmap(c.buf))
	}
	c.rec = &recorder{file: file}
	defer func() {
		c.rec.stop()
		// An operation in the device may still use the buffers, and take effect: until it ends, no
		// one may mark the segment's end.
		if c.inFlight == 0 {
			err = errors.Join(err, file.Close(), unix.Munmap(c.buf))
		}
	}()

	if err := c.rec.start(header); err != nil {
		return err
	}
	if err := c.rec.sync(); err != nil {
		return err
	}
	if err := syncParent(c.History); err != nil {
		return err
	}
	if err := writeNew(c.beside("client-pid"), fmt.Appendln(nil, os.Getpid())); err != nil {
		return err
	}
	err = c.work()
	if c.ready && c.rec.failure() == nil {
		// The kill is on its way: an exit now would drop the lock, and look like a client that quit.
		if !c.stopped {
			<-c.Stop
		}
		if err == nil {
			err = errors.New("stopped after kill-ready, without a kill")
		}
	}
	return err
}

func (c *client) beside(name string) string { return filepath.Join(filepath.Dir(c.History), name) }

// work returns nil once it was stopped, with every operation answered with success.
func (c *client) work() error {
	// The run's first segment gives each block its first value. A later one reads what the last
	// one left before it writes.
	opening := Write
	if c.Header.Segment > 1 {
		opening = Read
	}
	if _, err := c.batch(false, opening); err != nil {
		return err
	}
	backToBack := 0
	for n := 1; !c.stopped; n++ {
		if c.killing {
			if backToBack == c.killBursts {
				return fmt.Errorf("no kill came in %d bursts", backToBack)
			}
			backToBack++
		}
		if err := c.burst(); err != nil {
			return err
		}
		switch {
		case c.killing || c.stopped:
		case n == c.Bursts:
			c.stop()
		default:
			c.pause()
		}
	}
	if c.ready {
		return nil
	}
	return c.checkpoint()
}

func (c *client) burst() error {
	_, err := c.batch(c.killing && !c.ready, Write, Read, Write, Read)
	if err != nil || c.stopped {
		return err
	}
	return c.checkpoint()
}

// checkpoint reads each block with nothing else in flight. A read that found no value of its block
// is no checkpoint: the checker names what it found.
func (c *client) checkpoint() error {
	reads, err := c.batch(false, Read)
	if err != nil {
		return err
	}
	var frames []Frame
	now := c.Clock()
	for _, op := range reads {
		if r := op.answer; !r.Foreign && r.ValueNonce == c.Header.RunNonce && r.ValueBlock == r.Block {
			frames = append(frames, Frame{Type: Checkpoint, Kind: Read, OpID: r.OpID, Block: r.Block, Time: now})
		}
	}
	if len(frames) == 0 {
		return nil
	}
	return c.rec.append(frames...)
}

func (c *client) pause() {
	t := time.NewTimer(c.Pause)
	defer t.Stop()
	select {
	case <-t.C:
	case <-c.Kill:
		c.kill()
	case <-c.Stop:
		c.stop()
	}
}

func (c *client) kill() { c.killing, c.Kill = true, nil }

func (c *client) stop() {
	c.stopped, c.Stop = true, nil
	c.expire()
}

func (c *client) expire() {
	if c.expired == nil {
		c.expired = time.After(c.patience)
	}
}

// fail keeps the first failure. Nothing is issued after the batch that has it.
func (c *client) fail(err error) {
	if c.failed != nil {
		return
	}
	c.failed = err
	if !c.ready {
		c.expire()
	}
}

type operation struct {
	invoke, answer Frame
	buf            []byte
	err            error // the recorder's: the operation was not issued, or has no Return
}

// batch invokes the operations of kinds on every block, durably, then issues them together and
// waits for their answers. With announce it makes kill-ready once each has its Issued. Its error
// is the recorder's, or the failure after which nothing may be issued.
func (c *client) batch(announce bool, kinds ...uint8) ([]*operation, error) {
	blocks := c.Header.Blocks
	n := len(kinds) * len(blocks)
	// Invoke, Issued and Return of each; a Checkpoint of each block; the End.
	if c.rec.size+int64(3*n+len(blocks)+1)*FrameSize > c.MaxBytes {
		return nil, fmt.Errorf("the history's %d bytes are used up", c.MaxBytes)
	}
	ops := make([]*operation, 0, n)
	invokes := make([]Frame, 0, n)
	for _, block := range blocks {
		for _, kind := range kinds {
			c.ops++
			f := Frame{Type: Invoke, Kind: kind, OpID: c.id(c.ops), Block: block}
			buf := c.buf[len(ops)*BlockSize:][:BlockSize:BlockSize]
			if kind == Write {
				c.writes++
				f.ValueID, f.ValueNonce, f.ValueBlock = c.id(c.writes), c.Header.RunNonce, block
				PutValue(buf, f.ValueNonce, block, f.ValueID)
			}
			f.Time = c.Clock()
			ops, invokes = append(ops, &operation{invoke: f, buf: buf}), append(invokes, f)
		}
	}
	if err := c.rec.append(invokes...); err != nil {
		return nil, err
	}
	if err := c.rec.sync(); err != nil {
		return nil, err
	}

	issued := c.rec.expect(n)
	answers := make(chan *operation, n) // so that a late answer blocks no one
	c.inFlight = n
	for _, op := range ops {
		go func() {
			op.err = c.do(op)
			answers <- op
		}()
	}
	for allIssued := false; ; {
		// The answers that are here come first: one may be a failure.
		if announce && allIssued && len(answers) == 0 {
			announce = false
			if c.failed == nil && !c.stopped {
				if err := writeNew(c.beside("kill-ready"), nil); err != nil {
					c.fail(err)
				} else {
					c.ready = true
				}
			}
		}
		if c.inFlight == 0 && !announce {
			return ops, c.failed
		}
		select {
		case <-issued:
			allIssued, issued = true, nil
		case op := <-answers:
			c.inFlight--
			if op.err != nil {
				return nil, op.err
			}
			if r := op.answer; r.Result != 0 {
				c.fail(fmt.Errorf("operation %d on block %d: %w", r.OpID, r.Block, syscall.Errno(r.Result)))
			}
		case <-c.Kill:
			c.kill()
		case <-c.Stop:
			c.stop()
		case <-c.expired:
			if c.failed != nil {
				return nil, c.failed
			}
			return nil, fmt.Errorf("%d operations have no answer", c.inFlight)
		}
	}
}

// id carries the segment, so that no two clients of a run give the same.
func (c *client) id(n uint32) uint64 { return c.Header.Segment<<32 | uint64(n) }

// do issues one operation. Nothing may come between its Issued and the system call, nor between
// that and the time of its Return.
func (c *client) do(op *operation) error {
	f := op.invoke
	off, call := int64(f.Block)*BlockSize, c.Dev.ReadAt
	if f.Kind == Write {
		call = c.Dev.WriteAt
	}
	issued := Frame{Type: Issued, Kind: f.Kind, OpID: f.OpID, Block: f.Block, Time: c.Clock()}
	if err := c.rec.append(issued); err != nil {
		return err
	}
	n, err := call(op.buf, off)
	f.Time = c.Clock()

	f.Type, f.Result = Return, result(n, err)
	if f.Kind == Read && f.Result == 0 {
		var ok bool
		if f.ValueNonce, f.ValueBlock, f.ValueID, ok = ParseValue(op.buf); !ok {
			f.Foreign, f.ForeignSum = true, sha256.Sum256(op.buf)
		}
	}
	op.answer = f
	return c.rec.append(f)
}

// result is 0 only for a whole block.
func result(n int, err error) int32 {
	if err == nil && n == BlockSize {
		return 0
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno > 0 && errno < 4096 {
		return int32(errno)
	}
	return int32(syscall.EIO)
}
