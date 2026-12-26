package blockhistory

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// historyFile is a segment's file. Its client holds the lock on it until it closes it, or its
// process is gone.
type historyFile interface {
	io.WriteCloser
	datasync() error
}

type lockedFile struct{ *os.File }

// createHistory makes the file at path, which must not exist, and locks it.
func createHistory(path string) (historyFile, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lock(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return lockedFile{f}, nil
}

func lock(f *os.File) error {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("%s: its client may still run: lock: %w", f.Name(), err)
	}
	return nil
}

func (f lockedFile) datasync() error {
	for {
		if err := unix.Fdatasync(int(f.Fd())); err != unix.EINTR {
			return os.NewSyscallError("fdatasync", err)
		}
	}
}

// syncParent makes the name of the file at path durable.
func syncParent(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

var errStopped = errors.New("the recorder is stopped")

// recorder appends to a segment's file. It buffers nothing, and its first failure is its last
// append: nothing can follow a frame that may be torn.
type recorder struct {
	mu       sync.Mutex
	file     historyFile
	size     int64
	sequence uint64
	err      error
	// unissued counts the batch's operations without an Issued; issued is closed at the last one.
	unissued int
	issued   chan struct{}
}

func (r *recorder) start(header []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.write(header)
}

// expect returns a channel that is closed once n more operations have their Issued.
func (r *recorder) expect(n int) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unissued, r.issued = n, make(chan struct{})
	return r.issued
}

// append numbers the frames and writes them with one write(2).
func (r *recorder) append(frames ...Frame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := make([]byte, 0, len(frames)*FrameSize)
	for _, f := range frames {
		r.sequence++
		f.Sequence = r.sequence
		b = f.Append(b)
	}
	if err := r.write(b); err != nil {
		return err
	}
	for _, f := range frames {
		if f.Type != Issued {
			continue
		}
		if r.unissued--; r.unissued == 0 {
			close(r.issued)
		}
	}
	return nil
}

func (r *recorder) write(b []byte) error {
	if r.err != nil {
		return r.err
	}
	n, err := r.file.Write(b)
	r.size += int64(n)
	if err != nil {
		r.err = fmt.Errorf("recorder: %w", err)
	}
	return r.err
}

func (r *recorder) sync() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	if err := r.file.datasync(); err != nil {
		r.err = fmt.Errorf("recorder: %w", err)
	}
	return r.err
}

// failure is what ended the recorder, if anything did.
func (r *recorder) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// stop refuses every later frame, and with it the operations that are not issued yet.
func (r *recorder) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = errStopped
	}
}
