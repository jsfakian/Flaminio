package blockhistory

import (
	"errors"
	"time"
)

var errNotBuilt = errors.New("not implemented yet")

// Device is what the workload reads and writes. An operation's error is a syscall.Errno; any
// other is recorded as EIO.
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

// Run runs a segment's client. It returns nil only after Stop, every answer and the final reads.
func Run(Config) error { return errNotBuilt }

// OpenDevice opens the device at path for aligned O_DIRECT I/O; the function closes it.
func OpenDevice(string) (Device, func() error, error) { return nil, nil, errNotBuilt }

// EndSegment appends the End to the history at path, once its client is gone. The kill's samples
// come from the file kill-mark beside it.
func EndSegment(string, func() uint64, [16]byte) error { return errNotBuilt }
