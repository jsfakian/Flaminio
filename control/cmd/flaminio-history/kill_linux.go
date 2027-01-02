package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/flaminio/flaminio/pkg/blockhistory"
)

const (
	maxPID = 1<<22 - 1 // PID_MAX_LIMIT is 1 << 22
	// tailFrames is how far back the gate looks: many bursts, in under 64 KiB.
	tailFrames = 481
	gateTime   = 10 * time.Second
	gatePoll   = time.Millisecond
)

var (
	unitForm = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,127}\.service$`)
	// Below <home>/.flaminio-lab/.
	historyForm = regexp.MustCompile(`^chaos-[0-9a-f]{16}/.`)
)

// killer kills one process while the history shows a write in flight. Tests replace its parts.
type killer struct {
	proc    string // /proc
	sudoUID string // who ran sudo
	home    func(uid string) (string, error)
	owner   uint32 // the history's
	open    func(pid, flags int) (pidfd int, err error)
	clock   func() uint64
	signal  func(pidfd int) error
	now     func() time.Time
	sleep   func(time.Duration)
}

func newKiller() killer {
	return killer{
		proc:    "/proc",
		sudoUID: os.Getenv("SUDO_UID"),
		home: func(uid string) (string, error) {
			u, err := user.LookupId(uid)
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		},
		open:   unix.PidfdOpen,
		clock:  boottime,
		signal: func(pidfd int) error { return unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0) },
		now:    time.Now,
		sleep:  time.Sleep,
	}
}

func (k killer) run(args []string, stdout io.Writer) error {
	v, err := parseFlags(args, "pid", "exe", "unit", "history")
	if err != nil {
		return err
	}
	// 0 and 1 are never the node, and kill(2) gives 0 and the negative ones another meaning.
	n, err := decimal("pid", v["pid"], 2, maxPID)
	if err != nil {
		return err
	}
	pid := int(n)
	if !cleanPath(v["exe"]) {
		return usagef("--exe %q: not an absolute path without dots", v["exe"])
	}
	if !unitForm.MatchString(v["unit"]) {
		return usagef("--unit %q: not a service", v["unit"])
	}
	if err := k.checkHistoryPath(v["history"]); err != nil {
		return err
	}

	// From here on the process is the pidfd's. While it lives no other has its PID, so what /proc
	// says of the PID is about it; once it is gone the pidfd signals nothing.
	pidfd, err := k.open(pid, 0)
	if err != nil {
		return fmt.Errorf("nothing was signalled: process %d: %w", pid, err)
	}
	defer unix.Close(pidfd)
	boot, before, after, err := k.kill(pidfd, pid, v["exe"], v["unit"], v["history"])
	if err != nil {
		return fmt.Errorf("nothing was signalled: %w", err)
	}
	if _, err := fmt.Fprintln(stdout, boot, before, after); err != nil {
		return fmt.Errorf("process %d was killed, but its times are lost: %w", pid, err)
	}
	return nil
}

// kill checks the process, waits for a write in flight and sends SIGKILL, between two readings of
// the clock. An error means that nothing was signalled.
func (k killer) kill(pidfd, pid int, exe, unit, history string) (boot string, before, after uint64, err error) {
	fail := func(err error) (string, uint64, uint64, error) { return "", 0, 0, err }
	if err := k.checkProcess(pid, exe, unit); err != nil {
		return fail(err)
	}
	boot, bootID, err := readBootID(k.proc)
	if err != nil {
		return fail(err)
	}
	f, err := k.openHistory(history)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	h, start, err := blockhistory.ReadHeader(f)
	if err != nil {
		return fail(err)
	}
	if h.BootID != bootID {
		return fail(errors.New("the history is from another boot"))
	}
	if err := k.awaitWrite(f, start); err != nil {
		return fail(err)
	}
	// A process that ended by itself and is not reaped yet would still take the signal.
	if gone, err := exited(pidfd); err != nil {
		return fail(err)
	} else if gone {
		return fail(fmt.Errorf("process %d is gone", pid))
	}
	before = k.clock()
	err = k.signal(pidfd)
	after = k.clock()
	if err != nil {
		return fail(fmt.Errorf("process %d: %w", pid, err))
	}
	return boot, before, after, nil
}

// checkHistoryPath takes only a path in a chaos run's directory of the user who ran sudo, whose
// home root's $HOME does not say.
func (k killer) checkHistoryPath(path string) error {
	if _, err := decimal("", k.sudoUID, 1, 1<<32-2); err != nil {
		return errors.New("SUDO_UID is not a user's id: run it with sudo, as the lab's user")
	}
	home, err := k.home(k.sudoUID)
	if err != nil {
		return fmt.Errorf("the home of user %s: %w", k.sudoUID, err)
	}
	if !cleanPath(home) {
		return fmt.Errorf("the home of user %s is not an absolute path", k.sudoUID)
	}
	rest, ok := strings.CutPrefix(path, filepath.Join(home, ".flaminio-lab")+"/")
	if !ok || !cleanPath(path) || !historyForm.MatchString(rest) {
		return usagef("--history %q: not in a chaos run's directory of user %s", path, k.sudoUID)
	}
	return nil
}

// cleanPath reports whether path is absolute and has no dot, dotdot or empty component.
func cleanPath(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

func (k killer) checkProcess(pid int, exe, unit string) error {
	dir := filepath.Join(k.proc, fmt.Sprint(pid))
	got, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return err
	}
	if got != exe {
		return fmt.Errorf("process %d does not run %s", pid, exe)
	}
	groups, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Split(string(groups), "\n"), "0::/system.slice/"+unit) {
		return fmt.Errorf("process %d is not in the unit %s", pid, unit)
	}
	return nil
}

// openHistory opens the client's file: no link on its way, no wait for a FIFO's writer, and not a
// file that another user made.
func (k killer) openHistory(path string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != k.owner) {
		err = fmt.Errorf("%s: not a regular file of user %d", path, k.owner)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// awaitWrite returns once the end of the history, whose frames begin at start, shows a write in
// flight. It gives up after gateTime.
func (k killer) awaitWrite(f *os.File, start int64) error {
	buf := make([]byte, tailFrames*blockhistory.FrameSize)
	for deadline := k.now().Add(gateTime); k.now().Before(deadline); k.sleep(gatePoll) {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		frames := max(0, (info.Size()-start)/blockhistory.FrameSize)
		first := max(0, frames-tailFrames)
		tail := buf[:(frames-first)*blockhistory.FrameSize]
		if _, err := f.ReadAt(tail, start+first*blockhistory.FrameSize); err != nil {
			return err
		}
		if writeInFlight(tail) {
			return nil
		}
	}
	return fmt.Errorf("the history showed no write in flight for %s", gateTime)
}

// writeInFlight reports whether some write in these frames is issued and not answered. A frame that
// cannot be read may be the answer, and after an End nothing is in flight: neither shows one.
func writeInFlight(tail []byte) bool {
	issued := map[uint64]bool{}
	for ; len(tail) > 0; tail = tail[blockhistory.FrameSize:] {
		f, err := blockhistory.ParseFrame(tail[:blockhistory.FrameSize])
		switch {
		case err != nil || f.Type == blockhistory.End:
			return false
		case f.Type == blockhistory.Issued && f.Kind == blockhistory.Write:
			issued[f.OpID] = true
		case f.Type == blockhistory.Return:
			delete(issued, f.OpID)
		}
	}
	return len(issued) > 0
}

// exited reports whether the pidfd's process has ended, reaped or not.
func exited(pidfd int) (bool, error) {
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
		if err != unix.EINTR {
			return n > 0, err
		}
	}
}
