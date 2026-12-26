package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"go.uber.org/goleak"

	"github.com/flaminio/flaminio/pkg/blockhistory"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// call runs a command, and fails the test unless it exits with code. It must print to stdout only
// when it succeeds, and one line of printable text to stderr only when it does not.
func call(t *testing.T, code int, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	got := run(args, &out, &errs)
	stdout, stderr = out.String(), errs.String()
	if got != code {
		t.Errorf("%q: exit code %d, not %d: %s", args, got, code, stderr)
	}
	if got == 0 && stderr != "" || got != 0 && stdout != "" {
		t.Errorf("%q: exit code %d, stdout %q, stderr %q", args, got, stdout, stderr)
	}
	if got != 0 {
		checkLine(t, stderr)
	}
	return stdout, stderr
}

func checkLine(t *testing.T, stderr string) {
	t.Helper()
	line, ok := strings.CutSuffix(stderr, "\n")
	if !ok || line == "" || strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
		t.Errorf("stderr is not one line of printable text: %q", stderr)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		{},
		{""},
		{"Seal"},
		{"se\nal"},
		{"--help"},
		{"seal"},
		{"seal", "--help"},
		{"seal", "--run-dir"},
		{"seal", "--run-dir", ""},
		{"seal", "--run-dir", "a", "b"},
		{"seal", "--run-dir", "a", "--run-dir", "b"},
		{"seal", "--run-dir", "a", "--history", "b"},
		{"seal", "--run-dir", "a", "--\x1b[2J\n", "b"},
	} {
		call(t, 2, args...)
	}
}

func TestOneLine(t *testing.T) {
	err := errors.Join(errors.New("a\x1b[2J\r"), errors.New("é\u202e"))
	if got := oneLine(err.Error()); got != "a?[2J?; é?" {
		t.Errorf("%q", got)
	}
}

func TestSeal(t *testing.T) {
	dir := t.TempDir()
	h := blockhistory.Header{Segment: 1, Node: "n", Blocks: []uint64{0}}
	b, err := h.Append(nil)
	if err != nil {
		t.Fatal(err)
	}
	b = blockhistory.Frame{Type: blockhistory.End, Sequence: 1, Block: blockhistory.NoBlock, Time: 1}.Append(b)
	if err := os.WriteFile(filepath.Join(dir, "segment-1"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := call(t, 0, "seal", "--run-dir", dir); out != "" {
		t.Errorf("it printed %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest")); err != nil {
		t.Error(err)
	}
	call(t, 1, "seal", "--run-dir", dir) // the manifest exists
	call(t, 1, "seal", "--run-dir", filepath.Join(dir, "none\n"))
}
