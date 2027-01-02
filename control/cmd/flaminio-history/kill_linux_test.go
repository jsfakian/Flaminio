package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/flaminio/flaminio/pkg/blockhistory"
)

const (
	testBoot  = "01234567-89ab-cdef-0123-456789abcdef"
	testExe   = "/opt/flaminio-io"
	testUnit  = "flaminio-node.service"
	testGroup = "0::/system.slice/" + testUnit + "\n"
)

var testBootID = [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}

// child is a process of this test's own, the only kind that a test may signal.
type child struct {
	t    *testing.T
	cmd  *exec.Cmd
	done bool
}

func startChild(t *testing.T) *child {
	t.Helper()
	c := &child{t: t, cmd: exec.Command("sleep", "600")}
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !c.done {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
		}
	})
	return c
}

func (c *child) pid() int { return c.cmd.Process.Pid }

// reap waits for the child, and returns the signal that ended it.
func (c *child) reap() syscall.Signal {
	c.t.Helper()
	c.done = true
	_ = c.cmd.Wait()
	return c.cmd.ProcessState.Sys().(syscall.WaitStatus).Signal()
}

// killAt is a call of kill-at on a child: the /proc is a directory, the pidfd and the signal are
// real, the time is not.
type killAt struct {
	t       *testing.T
	k       killer
	child   *child
	args    map[string]string
	history string
	header  []byte
	frames  []byte
	events  []string
	time    time.Time
	polls   int
	onPoll  func(n int)
}

func newKillAt(t *testing.T) *killAt {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &killAt{t: t, child: startChild(t), history: filepath.Join(home, ".flaminio-lab/chaos-0123456789abcdef/1/history")}
	pid := fmt.Sprint(r.child.pid())
	r.args = map[string]string{"pid": pid, "exe": testExe, "unit": testUnit, "history": r.history}
	r.header, err = blockhistory.Header{Segment: 1, BootID: testBootID, Node: "fl-a", Blocks: []uint64{0, 7}}.Append(nil)
	if err != nil {
		t.Fatal(err)
	}
	r.add(blockhistory.Issued, blockhistory.Write, 1)

	proc := t.TempDir()
	var ns uint64 = 1000
	real := newKiller()
	r.k = killer{
		proc:    proc,
		sudoUID: "1234",
		home: func(uid string) (string, error) {
			if uid != "1234" {
				return "", errors.New("no such user")
			}
			return home, nil
		},
		owner: uint32(os.Getuid()),
		open: func(pid, flags int) (int, error) {
			r.events = append(r.events, "open")
			return real.open(pid, flags)
		},
		clock: func() uint64 {
			r.events = append(r.events, "clock")
			ns += 5
			return ns
		},
		signal: func(pidfd int) error {
			r.events = append(r.events, "signal")
			return real.signal(pidfd)
		},
		now: func() time.Time { return r.time },
		sleep: func(d time.Duration) {
			if d <= 0 {
				t.Fatal("it polls without a pause")
			}
			r.time = r.time.Add(d)
			r.polls++
			if r.onPoll != nil {
				r.onPoll(r.polls)
			}
		},
	}
	r.procFile("sys/kernel/random/boot_id", testBoot+"\n")
	r.procFile(pid+"/cgroup", testGroup)
	if err := os.Symlink(testExe, filepath.Join(proc, pid, "exe")); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *killAt) procFile(name, content string) {
	r.t.Helper()
	writeFile(r.t, filepath.Join(r.k.proc, name), []byte(content))
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// add appends a frame of the operation op to the history that the call will find.
func (r *killAt) add(kind, operation uint8, op uint64) {
	f := blockhistory.Frame{
		Type: kind, Kind: operation, Sequence: uint64(len(r.frames)/blockhistory.FrameSize) + 1, OpID: 1<<32 | op, Block: 7, Time: 1,
	}
	switch {
	case kind == blockhistory.End:
		f = blockhistory.Frame{Type: kind, Sequence: f.Sequence, Block: blockhistory.NoBlock, Time: 1}
	case kind == blockhistory.Issued:
	case operation == blockhistory.Write:
		f.ValueID, f.ValueBlock = f.OpID, f.Block
	case kind == blockhistory.Return:
		f.Result = int32(unix.EIO)
	}
	r.frames = f.Append(r.frames)
	if _, err := blockhistory.ParseFrame(r.frames[len(r.frames)-blockhistory.FrameSize:]); err != nil {
		r.t.Fatal(err)
	}
}

func (r *killAt) write() {
	r.t.Helper()
	writeFile(r.t, r.history, slices.Concat(r.header, r.frames))
}

func (r *killAt) call(stdout io.Writer) error {
	var args []string
	for name, value := range r.args {
		args = append(args, "--"+name, value)
	}
	return r.k.run(args, stdout)
}

// kills expects the child to be killed, between two readings of the clock.
func (r *killAt) kills() {
	r.t.Helper()
	var out bytes.Buffer
	if err := r.call(&out); err != nil {
		r.t.Fatal(err)
	}
	if want := testBoot + " 1005 1010\n"; out.String() != want {
		r.t.Errorf("it printed %q, not %q", out.String(), want)
	}
	if want := []string{"open", "clock", "signal", "clock"}; !slices.Equal(r.events, want) {
		r.t.Errorf("%q, not %q", r.events, want)
	}
	if got := r.child.reap(); got != syscall.SIGKILL {
		r.t.Errorf("the child ended by %v", got)
	}
}

// refuses expects an error with this text, and no signal.
func (r *killAt) refuses(text string) {
	r.t.Helper()
	var out bytes.Buffer
	err := r.call(&out)
	if err == nil || !strings.Contains(err.Error(), text) {
		r.t.Errorf("%v, not %q", err, text)
	}
	if out.Len() != 0 || slices.Contains(r.events, "signal") {
		r.t.Errorf("refused, but it printed %q and did %q", out.String(), r.events)
	}
	if !r.child.done {
		if err := r.child.cmd.Process.Signal(syscall.Signal(0)); err != nil {
			r.t.Errorf("the child is gone: %v", err)
		}
	}
}

func TestKillAt(t *testing.T) {
	r := newKillAt(t)
	r.write()
	r.kills()
}

// The pidfd comes before anything that /proc says of the PID.
func TestKillAtOpensFirst(t *testing.T) {
	r := newKillAt(t)
	r.write()
	proc := r.k.proc
	r.k.proc = filepath.Join(t.TempDir(), "later")
	open := r.k.open
	r.k.open = func(pid, flags int) (int, error) {
		if err := os.Symlink(proc, r.k.proc); err != nil {
			t.Error(err)
		}
		return open(pid, flags)
	}
	r.kills()
}

func TestKillAtArguments(t *testing.T) {
	home := func(r *killAt) string {
		return strings.TrimSuffix(r.history, "/.flaminio-lab/chaos-0123456789abcdef/1/history")
	}
	for name, values := range map[string][]string{
		"pid":  {"", "0", "-1", "1", "+5", "05", " 5", "5 ", "5x", "0x5", "1_0", "x", "4194304", "18446744073709551617"},
		"exe":  {"", "flaminio-io", "./x", "/opt/../flaminio-io", "/opt//flaminio-io", "/opt/./flaminio-io", "/opt/"},
		"unit": {"", "flaminio-node", ".service", "../x.service", "a/b.service", "a b.service", "a.service\n", "-a.service", "a.serviceX"},
		"history": {
			"", "history", "~/.flaminio-lab/chaos-0123456789abcdef/1/history", "/etc/passwd",
			"HOME/history", "HOME/.flaminio-lab/x/1/history", "HOME/.flaminio-lab/chaos-0123456789abcdef",
			"HOME/.flaminio-lab/chaos-0123456789abcdef/", "HOME/.flaminio-lab/chaos-0123456789abcde/1/history",
			"HOME/.flaminio-lab/chaos-0123456789abcdeF/1/history", "HOME/.flaminio-lab/chaos-0123456789abcdef0/1/history",
			"HOME/.flaminio-lab/chaos-0123456789abcdef/../../x", "HOME/.flaminio-lab/chaos-0123456789abcdef/1/../1/history",
			"HOME/.flaminio-lab/chaos-0123456789abcdef/./1/history", "HOME/.flaminio-lab/chaos-0123456789abcdef//1/history",
			"HOME/.flaminio-lab-x/chaos-0123456789abcdef/1/history", "HOMEx/.flaminio-lab/chaos-0123456789abcdef/1/history",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKillAt(t)
			r.write()
			for _, value := range values {
				r.args[name] = strings.Replace(value, "HOME", home(r), 1)
				r.refuses("--" + name)
				if err := r.call(io.Discard); !errors.As(err, new(usageError)) {
					t.Errorf("%q is not bad usage: %v", value, err)
				}
			}
			if len(r.events) != 0 {
				t.Errorf("it did %q", r.events)
			}
		})
	}
}

func TestKillAtUser(t *testing.T) {
	r := newKillAt(t)
	r.write()
	for _, uid := range []string{"", "0", "1000x", "-1", "+1234", "01234", "4294967295"} {
		r.k.sudoUID = uid
		r.refuses("SUDO_UID is not a user's id")
	}
	r.k.sudoUID = "1235"
	r.refuses("no such user")
	r.k.sudoUID = "1234"
	for _, home := range []string{"", "home", "/home/../x"} {
		r.k.home = func(string) (string, error) { return home, nil }
		r.refuses("not an absolute path")
	}
	if len(r.events) != 0 {
		t.Errorf("it did %q", r.events)
	}
}

// What the real command takes: root's file, and the user of sudo rather than $HOME.
func TestNewKiller(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUDO_UID", "77")
	k := newKiller()
	if k.owner != 0 || k.proc != "/proc" || k.sudoUID != "77" {
		t.Errorf("owner %d, %q, user %q", k.owner, k.proc, k.sudoUID)
	}
	if home, err := k.home(me.Uid); err != nil || home != me.HomeDir {
		t.Errorf("home %q, %v", home, err)
	}
	if home, err := k.home("4294967294"); err == nil {
		t.Errorf("a user that does not exist has the home %q", home)
	}
}

func TestKillAtProcess(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(r *killAt, dir string)
		refusal string
	}{
		"another binary": {func(r *killAt, _ string) { r.args["exe"] = testExe + "2" }, "does not run"},
		"a replaced binary": {func(r *killAt, dir string) {
			_ = os.Remove(dir + "/exe")
			_ = os.Symlink(testExe+" (deleted)", dir+"/exe")
		}, "does not run"},
		"no binary":     {func(r *killAt, dir string) { _ = os.Remove(dir + "/exe") }, "no such file"},
		"no cgroup":     {func(r *killAt, dir string) { _ = os.Remove(dir + "/cgroup") }, "no such file"},
		"a longer unit": {func(r *killAt, dir string) { writeFile(r.t, dir+"/cgroup", []byte(strings.TrimSpace(testGroup)+"x\n")) }, "not in the unit"},
		"a child cgroup": {func(r *killAt, dir string) {
			writeFile(r.t, dir+"/cgroup", []byte(strings.TrimSpace(testGroup)+"/a\n"))
		}, "not in the unit"},
		"another slice": {func(r *killAt, dir string) {
			writeFile(r.t, dir+"/cgroup", []byte("0::/user.slice/system.slice/"+testUnit+"\n"))
		}, "not in the unit"},
		"a v1 hierarchy": {func(r *killAt, dir string) {
			writeFile(r.t, dir+"/cgroup", []byte("1:name=systemd:/system.slice/"+testUnit+"\n"))
		}, "not in the unit"},
		"a bad boot id":  {func(r *killAt, _ string) { r.procFile("sys/kernel/random/boot_id", "\x1b[2J\n") }, "is not a UUID"},
		"the real /proc": {func(r *killAt, _ string) { r.k.proc = "/proc" }, "does not run"},
		"another boot id": {func(r *killAt, _ string) {
			r.procFile("sys/kernel/random/boot_id", strings.Replace(testBoot, "0", "1", 1))
		}, "another boot"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKillAt(t)
			r.write()
			c.change(r, filepath.Join(r.k.proc, r.args["pid"]))
			r.refuses(c.refusal)
		})
	}

	t.Run("the real /proc, another unit", func(t *testing.T) {
		r := newKillAt(t)
		r.write()
		exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", r.child.pid()))
		if err != nil {
			t.Fatal(err)
		}
		r.k.proc, r.args["exe"] = "/proc", exe
		r.refuses("not in the unit")
	})
}

// The PID goes from a process that ends to another one between any two steps: neither is
// signalled. Here the other one has the PID all along, and the pidfd is of the one that ends.
func TestKillAtReusedPID(t *testing.T) {
	for _, reaped := range []bool{true, false} {
		t.Run(fmt.Sprintf("reaped=%v", reaped), func(t *testing.T) {
			r := newKillAt(t)
			r.write()
			gone := startChild(t)
			r.k.open = func(int, int) (int, error) { return unix.PidfdOpen(gone.pid(), 0) }
			// It ends while kill-at waits for a write.
			answered := r.frames
			r.frames = nil
			r.write()
			r.onPoll = func(int) {
				if gone.done {
					return
				}
				if err := gone.cmd.Process.Kill(); err != nil {
					t.Error(err)
				}
				if reaped {
					gone.reap()
				} else {
					waitZombie(t, gone)
				}
				r.frames = answered
				r.write()
			}
			r.refuses("is gone")
		})
	}

	t.Run("after the last check", func(t *testing.T) {
		r := newKillAt(t)
		r.write()
		gone := startChild(t)
		r.k.open = func(int, int) (int, error) { return unix.PidfdOpen(gone.pid(), 0) }
		signal := r.k.signal
		r.k.signal = func(pidfd int) error {
			_ = gone.cmd.Process.Kill()
			gone.reap()
			return signal(pidfd)
		}
		var out bytes.Buffer
		if err := r.call(&out); !errors.Is(err, unix.ESRCH) || !strings.Contains(err.Error(), "nothing was signalled") {
			t.Errorf("%v", err)
		}
		if out.Len() != 0 {
			t.Errorf("it printed %q", out.String())
		}
		if err := r.child.cmd.Process.Signal(syscall.Signal(0)); err != nil {
			t.Errorf("the other process is gone: %v", err)
		}
	})

	t.Run("before the pidfd", func(t *testing.T) {
		r := newKillAt(t)
		r.write()
		_ = r.child.cmd.Process.Kill()
		r.child.reap()
		r.refuses("no such process")
	})
}

// waitZombie waits until the child has ended, and leaves it unreaped.
func waitZombie(t *testing.T, c *child) {
	t.Helper()
	for {
		err := unix.Waitid(unix.P_PID, c.pid(), nil, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			return
		}
		if err != unix.EINTR {
			t.Fatal(err)
		}
	}
}

func TestKillAtHistoryFile(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(r *killAt) error
		refusal string
	}{
		"none": {func(r *killAt) error { return os.Remove(r.history) }, "no such file"},
		"a link": {func(r *killAt) error {
			return errors.Join(os.Rename(r.history, r.history+"2"), os.Symlink(r.history+"2", r.history))
		}, "symbolic links"},
		"a link on the way": {func(r *killAt) error {
			dir := filepath.Dir(r.history)
			return errors.Join(os.Rename(dir, dir+"2"), os.Symlink(dir+"2", dir))
		}, "symbolic links"},
		"a FIFO": {func(r *killAt) error {
			return errors.Join(os.Remove(r.history), unix.Mkfifo(r.history, 0o600))
		}, "not a regular file"},
		"a directory": {func(r *killAt) error {
			return errors.Join(os.Remove(r.history), os.Mkdir(r.history, 0o700))
		}, "not a regular file"},
		"another user's": {func(r *killAt) error { r.k.owner++; return nil }, "not a regular file of user"},
		"empty":          {func(r *killAt) error { return os.Truncate(r.history, 0) }, "segment header"},
		"a bad header": {func(r *killAt) error {
			r.header[30] ^= 1
			r.write()
			return nil
		}, "wrong CRC"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKillAt(t)
			r.write()
			if err := c.change(r); err != nil {
				t.Fatal(err)
			}
			r.refuses(c.refusal)
		})
	}
}

// The gate: nothing is sent until a write is issued and not answered.
func TestKillAtGate(t *testing.T) {
	const (
		issued, returned = blockhistory.Issued, blockhistory.Return
		read, write      = blockhistory.Read, blockhistory.Write
	)
	for name, build := range map[string]func(r *killAt){
		"nothing issued":     func(r *killAt) {},
		"invoked only":       func(r *killAt) { r.add(blockhistory.Invoke, write, 1) },
		"a read":             func(r *killAt) { r.add(issued, read, 1) },
		"answered":           func(r *killAt) { r.add(issued, write, 1); r.add(returned, write, 1) },
		"a read is answered": func(r *killAt) { r.add(issued, write, 1); r.add(returned, write, 1); r.add(issued, read, 2) },
		"ended":              func(r *killAt) { r.add(issued, write, 1); r.add(blockhistory.End, 0, 0) },
		"torn":               func(r *killAt) { r.add(issued, write, 1); r.frames = r.frames[:len(r.frames)-1] },
		"a bad CRC":          func(r *killAt) { r.add(issued, write, 1); r.frames[len(r.frames)-1] ^= 1 },
		"an answer with a bad CRC": func(r *killAt) {
			r.add(issued, write, 1)
			r.add(returned, write, 1)
			r.frames[len(r.frames)-1] ^= 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKillAt(t)
			r.frames = nil
			build(r)
			r.write()
			start := r.time
			r.refuses("no write in flight for 10s")
			if waited := r.time.Sub(start); waited != 10*time.Second {
				t.Errorf("it gave up after %s", waited)
			}
		})
	}

	t.Run("one of several", func(t *testing.T) {
		r := newKillAt(t)
		r.add(issued, write, 2)
		r.add(returned, write, 1)
		r.write()
		r.kills()
	})
	t.Run("a torn frame after it", func(t *testing.T) {
		r := newKillAt(t)
		r.add(returned, write, 1)
		r.add(issued, write, 2)
		r.add(returned, write, 2)
		r.frames = r.frames[:len(r.frames)-1]
		r.write()
		r.kills()
	})
	t.Run("at the end of a long history", func(t *testing.T) {
		r := newKillAt(t)
		for op := uint64(2); op < 700; op++ {
			r.add(issued, write, op)
			r.add(returned, write, op)
		}
		// The first write is too far back to count.
		r.write()
		r.onPoll = func(n int) {
			if n == 3 {
				r.add(issued, write, 700)
				r.write()
			}
		}
		r.kills()
		if r.polls != 3 {
			t.Errorf("killed after %d polls, not 3", r.polls)
		}
	})
}

func TestKillAtPrintFails(t *testing.T) {
	r := newKillAt(t)
	r.write()
	if err := r.call(failingWriter{}); err == nil || !strings.Contains(err.Error(), "was killed") {
		t.Errorf("%v", err)
	}
	if got := r.child.reap(); got != syscall.SIGKILL {
		t.Errorf("the child ended by %v", got)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestClock(t *testing.T) {
	before := boottime()
	out, _ := call(t, 0, "clock")
	after := boottime()
	var boot string
	var ns uint64
	if _, err := fmt.Sscanf(out, "%s %d\n", &boot, &ns); err != nil || ns < before || ns > after {
		t.Errorf("%q, %v: not between %d and %d", out, err, before, after)
	}
	want, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || boot+"\n" != string(want) || !regexp.MustCompile(`^[0-9a-f-]{36} [0-9]+\n$`).MatchString(out) {
		t.Errorf("%q, boot id %q, %v", out, want, err)
	}
	call(t, 2, "clock", "x")
}

func TestStatus(t *testing.T) {
	r := newKillAt(t)
	r.add(blockhistory.Return, blockhistory.Write, 1)
	r.write()
	if out, _ := call(t, 0, "status", "--history", r.history); out != "1\n" {
		t.Errorf("%q", out)
	}
	call(t, 1, "status", "--history", r.history+"\n")
	call(t, 2, "status")
}

func TestEnd(t *testing.T) {
	defer func(f func(string, func() uint64, [16]byte) error) { endSegment = f }(endSegment)
	var result error
	endSegment = func(path string, clock func() uint64, boot [16]byte) error {
		if _, want, err := readBootID("/proc"); path != "/a/history" || clock() == 0 || boot != want || err != nil {
			t.Errorf("%q, %x, %v", path, boot, err)
		}
		return result
	}
	call(t, 0, "end", "--history", "/a/history")
	result = errors.New("it still runs")
	if _, errs := call(t, 1, "end", "--history", "/a/history"); !strings.Contains(errs, "it still runs") {
		t.Errorf("%q", errs)
	}
	call(t, 2, "end")
}

func runArgs(t *testing.T, changes ...string) []string {
	t.Helper()
	dir := t.TempDir()
	device := filepath.Join(dir, "device")
	writeFile(t, device, nil)
	v := map[string]string{
		"device": device, "segment": "2", "history": filepath.Join(dir, "history"),
		"run-nonce": strings.Repeat("0f", 32), "node": "fl-a", "blocks": "0,7", "max-bytes": "134217728",
	}
	for i := 0; i < len(changes); i += 2 {
		v[changes[i]] = changes[i+1]
	}
	args := []string{"run"}
	for name, value := range v {
		args = append(args, "--"+name, value)
	}
	return args
}

type fakeDevice struct{ blockhistory.Device }

// fakeRun replaces the client; the tests do not run as root for it.
func fakeRun(t *testing.T, client func(blockhistory.Config) error) (opened, closed *int) {
	t.Helper()
	open, segment, euid := openDevice, runSegment, geteuid
	t.Cleanup(func() { openDevice, runSegment, geteuid = open, segment, euid })
	opened, closed = new(int), new(int)
	openDevice = func(string) (blockhistory.Device, func() error, error) {
		*opened++
		return fakeDevice{}, func() error { *closed++; return nil }, nil
	}
	runSegment = client
	geteuid = func() int { return 1000 }
	return opened, closed
}

func TestRun(t *testing.T) {
	var got blockhistory.Config
	_, closed := fakeRun(t, func(c blockhistory.Config) error {
		got = c
		// The signals come to this process, each to its own channel.
		for _, s := range []struct {
			signal syscall.Signal
			c      <-chan struct{}
		}{{unix.SIGUSR1, c.Kill}, {unix.SIGTERM, c.Stop}} {
			select {
			case <-s.c:
				t.Errorf("%v before it is sent", s.signal)
			default:
			}
			if err := unix.Kill(os.Getpid(), s.signal); err != nil {
				return err
			}
			<-s.c
		}
		return nil
	})
	args := runArgs(t)
	if out, _ := call(t, 0, args...); out != "" {
		t.Errorf("it printed %q", out)
	}
	_, boot, err := readBootID("/proc")
	if err != nil {
		t.Fatal(err)
	}
	h := got.Header
	if h.Segment != 2 || h.Node != "fl-a" || !slices.Equal(h.Blocks, []uint64{0, 7}) || h.BootID != boot ||
		h.RunNonce != blockhistory.Nonce(bytes.Repeat([]byte{0x0f}, 32)) {
		t.Errorf("header %+v", h)
	}
	if got.Dev != (fakeDevice{}) || got.History != args[slices.Index(args, "--history")+1] || got.MaxBytes != blockhistory.MaxBytes ||
		got.Pause != time.Second || got.Bursts != 0 || got.Clock() == 0 || *closed != 1 {
		t.Errorf("config %+v, closed %d times", got, *closed)
	}
	runSegment = func(blockhistory.Config) error { return errors.New("the recorder failed") }
	if _, errs := call(t, 1, runArgs(t)...); !strings.Contains(errs, "the recorder failed") || *closed != 2 {
		t.Errorf("%q, closed %d times", errs, *closed)
	}
	openDevice = func(string) (blockhistory.Device, func() error, error) { return nil, nil, errors.New("busy") }
	call(t, 1, runArgs(t)...)
}

func TestRunArguments(t *testing.T) {
	opened, _ := fakeRun(t, func(blockhistory.Config) error { return nil })
	for name, values := range map[string][]string{
		"device":    {"", "/dev/sda", "/dev/ublkb", "/dev/ublkb01", "/dev/ublkb1048576", "/dev/ublkb1p1", "/dev/ublkc1", "/dev/null", "/dev/ublkb1/../sda", "/"},
		"segment":   {"", "0", "1025", "01", "+1", "x"},
		"history":   {""},
		"run-nonce": {"", strings.Repeat("0", 63), strings.Repeat("0", 65), strings.Repeat("0F", 32), strings.Repeat("0", 64) + "\n"},
		"node":      {"", "-a", "a b", "a\n", "a\x1b", strings.Repeat("a", 129)},
		"blocks": {"", ",", "1,", "1,1", "01", "-1", "1, 2", "2251799813685247", "18446744073709551616",
			"0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16"},
		"max-bytes": {"", "0", "134217729", "-1", "1M"},
	} {
		for _, value := range values {
			call(t, 2, runArgs(t, name, value)...)
		}
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "file"), nil)
	for _, parent := range []string{"none", "file"} {
		if _, errs := call(t, 1, runArgs(t, "history", filepath.Join(dir, parent, "history"))...); !strings.Contains(errs, "not a directory") {
			t.Errorf("%q", errs)
		}
	}
	if *opened != 0 {
		t.Error("it opened the device")
	}

	call(t, 0, runArgs(t, "device", "/dev/ublkb0")...)
	link := filepath.Join(dir, "link")
	if err := os.Symlink("file", link); err != nil {
		t.Fatal(err)
	}
	call(t, 2, runArgs(t, "device", link)...)
	// Root writes no file.
	geteuid = func() int { return 0 }
	call(t, 2, runArgs(t)...)
	call(t, 0, runArgs(t, "device", "/dev/ublkb1048575")...)
}
