package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/flaminio/flaminio/pkg/blockhistory"
)

var commands = map[string]func(args []string, stdout io.Writer) error{
	"run":     runClient,
	"end":     end,
	"status":  status,
	"clock":   clock,
	"kill-at": func(args []string, stdout io.Writer) error { return newKiller().run(args, stdout) },
	"seal":    seal,
}

// Tests replace these.
var (
	openDevice = blockhistory.OpenDevice
	runSegment = blockhistory.Run
	endSegment = blockhistory.EndSegment
	geteuid    = os.Geteuid
)

const maxUblk = 1<<20 - 1

var (
	nonceForm = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nodeForm  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	bootForm  = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

func runClient(args []string, _ io.Writer) (err error) {
	v, err := parseFlags(args, "device", "segment", "history", "run-nonce", "node", "blocks", "max-bytes")
	if err != nil {
		return err
	}
	if err := checkDevice(v["device"], geteuid()); err != nil {
		return err
	}
	var h blockhistory.Header
	if h.Segment, err = decimal("segment", v["segment"], 1, 1024); err != nil {
		return err
	}
	if !nonceForm.MatchString(v["run-nonce"]) {
		return usagef("--run-nonce: not 64 lowercase hex digits")
	}
	if _, err := hex.Decode(h.RunNonce[:], []byte(v["run-nonce"])); err != nil {
		return err
	}
	if h.Node = v["node"]; !nodeForm.MatchString(h.Node) {
		return usagef("--node %q: not a valid name", h.Node)
	}
	for _, s := range strings.Split(v["blocks"], ",") {
		b, err := decimal("blocks", s, 0, 1<<63-1)
		if err != nil {
			return err
		}
		h.Blocks = append(h.Blocks, b)
	}
	maxBytes, err := decimal("max-bytes", v["max-bytes"], 1, blockhistory.MaxBytes)
	if err != nil {
		return err
	}
	if _, err := h.Append(nil); err != nil {
		return usageError{err}
	}
	// The client makes its files, never a directory.
	if dir := filepath.Dir(v["history"]); !isDir(dir) {
		return fmt.Errorf("--history: %s is not a directory", dir)
	}
	if _, h.BootID, err = readBootID("/proc"); err != nil {
		return err
	}

	// Before the client writes its PID, which is when a signal can come.
	kill, stopKill := signal.NotifyContext(context.Background(), unix.SIGUSR1)
	defer stopKill()
	stop, stopStop := signal.NotifyContext(context.Background(), unix.SIGTERM)
	defer stopStop()
	dev, closeDevice, err := openDevice(v["device"])
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeDevice()) }()
	return runSegment(blockhistory.Config{
		Dev: dev, History: v["history"], Header: h, MaxBytes: int64(maxBytes),
		Pause: time.Second, Kill: kill.Done(), Stop: stop.Done(), Clock: boottime,
	})
}

// checkDevice takes a ublk device or, from a user who is not root, a regular file: root could
// overwrite any file.
func checkDevice(path string, euid int) error {
	if n, ok := strings.CutPrefix(path, "/dev/ublkb"); ok {
		if _, err := decimal("device", n, 0, maxUblk); err == nil {
			return nil
		}
	}
	if info, err := os.Lstat(path); euid != 0 && err == nil && info.Mode().IsRegular() {
		return nil
	}
	return usagef("--device %q: not /dev/ublkb<N> nor, for a user who is not root, a regular file", path)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func end(args []string, _ io.Writer) error {
	v, err := parseFlags(args, "history")
	if err != nil {
		return err
	}
	_, boot, err := readBootID("/proc")
	if err != nil {
		return err
	}
	return endSegment(v["history"], boottime, boot)
}

func status(args []string, stdout io.Writer) error {
	v, err := parseFlags(args, "history")
	if err != nil {
		return err
	}
	n, err := blockhistory.Answers(v["history"])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, n)
	return err
}

func clock(args []string, stdout io.Writer) error {
	if _, err := parseFlags(args); err != nil {
		return err
	}
	boot, _, err := readBootID("/proc")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, boot, boottime())
	return err
}

// decimal parses a flag's number in its one form: no sign, no leading zero, no space.
func decimal(name, s string, low, high uint64) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != s || n < low || n > high {
		return 0, usagef("--%s %q: not a number from %d to %d", name, s, low, high)
	}
	return n, nil
}

// boottime is CLOCK_BOOTTIME in nanoseconds.
func boottime() uint64 {
	var t unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &t); err != nil {
		panic(err) // Linux has had this clock since 2.6.39
	}
	return uint64(t.Nano())
}

// readBootID returns the id of this boot, as text and as bytes.
func readBootID(proc string) (string, [16]byte, error) {
	var id [16]byte
	b, err := os.ReadFile(filepath.Join(proc, "sys/kernel/random/boot_id"))
	if err != nil {
		return "", id, err
	}
	text := strings.TrimSuffix(string(b), "\n")
	if !bootForm.MatchString(text) {
		return "", id, errors.New("the kernel's boot id is not a UUID")
	}
	_, err = hex.Decode(id[:], []byte(strings.ReplaceAll(text, "-", "")))
	return text, id, err
}
