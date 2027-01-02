package blockhistory

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// goldenManifest seals the golden segment alone. The Rust checker's tests hold the same bytes.
const goldenManifest = "464c52554e303031000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f01000000010000000000000009007365676d656e742d3168090000000000005a6a55bd"

func segment(t *testing.T, n uint64, nonce Nonce, frames ...Frame) []byte {
	t.Helper()
	b, err := Header{RunNonce: nonce, Segment: n, Node: "fl-a", Blocks: []uint64{0, 9}}.Append(nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range frames {
		f.Sequence = uint64(i + 1)
		b = f.Append(b)
	}
	return b
}

func segmentPath(dir string, n int) string { return filepath.Join(dir, fmt.Sprintf("segment-%d", n)) }

func TestSealGolden(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, segmentPath(dir, 1), goldenSegment(t))
	writeFile(t, filepath.Join(dir, "heal-ledger"), nil)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest")
	got, err := os.ReadFile(path)
	if err != nil || hex.EncodeToString(got) != goldenManifest {
		t.Errorf("manifest %x, error %v", got, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, error %v", info.Mode(), err)
	}
	if err := Seal(dir); err == nil {
		t.Error("sealed twice")
	}
	if again, err := os.ReadFile(path); err != nil || !bytes.Equal(again, got) {
		t.Errorf("the refused seal changed the manifest: %x, error %v", again, err)
	}
}

// Ten segments: descriptors go by number, not by name.
func TestSealOrder(t *testing.T) {
	dir := t.TempDir()
	end := Frame{Type: End, Block: NoBlock}
	for n := 1; n <= 10; n++ {
		writeFile(t, segmentPath(dir, n), segment(t, uint64(n), Nonce{1}, end))
	}
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	m, err := os.ReadFile(filepath.Join(dir, "manifest"))
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 10; n++ {
		if i := bytes.Index(m, fmt.Appendf(nil, "segment-%d", n)); i != 44+(n-1)*27+10 {
			t.Errorf("segment %d at byte %d", n, i)
		}
	}
}

func TestSealRefuses(t *testing.T) {
	end := Frame{Type: End, Block: NoBlock}
	issued := Frame{Type: Issued, Kind: Read, OpID: op1}
	n := Nonce{1}
	write := func(t *testing.T, dir string, i int, b []byte) { writeFile(t, segmentPath(dir, i), b) }
	for name, c := range map[string]struct {
		says  string
		build func(t *testing.T, dir string)
	}{
		"no segment": {"0 segments", func(*testing.T, string) {}},
		"a gap": {"segment-2: no such file", func(t *testing.T, dir string) {
			write(t, dir, 1, segment(t, 1, n, end))
			write(t, dir, 3, segment(t, 3, n, end))
		}},
		"another name": {"segment-2: no such file", func(t *testing.T, dir string) {
			write(t, dir, 1, segment(t, 1, n, end))
			writeFile(t, filepath.Join(dir, "segment-02"), segment(t, 2, n, end))
		}},
		"too many": {"1025 segments", func(t *testing.T, dir string) {
			for i := 1; i <= 1025; i++ {
				write(t, dir, i, nil)
			}
		}},
		"two nonces": {"another run's", func(t *testing.T, dir string) {
			write(t, dir, 1, segment(t, 1, n, end))
			write(t, dir, 2, segment(t, 2, Nonce{2}, end))
		}},
		"another segment's file": {"holds segment 1", func(t *testing.T, dir string) {
			write(t, dir, 1, segment(t, 1, n, end))
			write(t, dir, 2, segment(t, 1, n, end))
		}},
		"other blocks": {"another run's", func(t *testing.T, dir string) {
			b, err := Header{RunNonce: n, Segment: 2, Blocks: []uint64{0, 8}}.Append(nil)
			if err != nil {
				t.Fatal(err)
			}
			end := end
			end.Sequence = 1
			write(t, dir, 1, segment(t, 1, n, end))
			write(t, dir, 2, end.Append(b))
		}},
		"no End":          {"does not end with an End", func(t *testing.T, dir string) { write(t, dir, 1, segment(t, 1, n, issued)) }},
		"no frame":        {"does not end with an End", func(t *testing.T, dir string) { write(t, dir, 1, segment(t, 1, n)) }},
		"bytes after End": {"does not end with an End", func(t *testing.T, dir string) { write(t, dir, 1, append(segment(t, 1, n, end), 0)) }},
		"a bad frame": {"wrong CRC", func(t *testing.T, dir string) {
			b := segment(t, 1, n, issued, end)
			b[len(b)-FrameSize-1]++
			write(t, dir, 1, b)
		}},
		"a file over the budget": {"more than", func(t *testing.T, dir string) {
			write(t, dir, 1, segment(t, 1, n, end))
			if err := os.Truncate(segmentPath(dir, 1), MaxBytes+1); err != nil {
				t.Fatal(err)
			}
		}},
		"a link": {"segment-1: too many levels", func(t *testing.T, dir string) {
			path := filepath.Join(t.TempDir(), "elsewhere")
			writeFile(t, path, segment(t, 1, n, end))
			if err := os.Symlink(path, segmentPath(dir, 1)); err != nil {
				t.Fatal(err)
			}
		}},
		"a FIFO": {"not a regular file", func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(segmentPath(dir, 1), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c.build(t, dir)
			done := make(chan error, 1)
			go func() { done <- Seal(dir) }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Errorf("error %v, not %q", err, c.says)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("still waiting")
			}
			if _, err := os.Lstat(filepath.Join(dir, "manifest")); !os.IsNotExist(err) {
				t.Errorf("a manifest is there: %v", err)
			}
		})
	}
}

func TestSealDoesNotWriteThroughALink(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, segmentPath(dir, 1), goldenSegment(t))
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Symlink(target, filepath.Join(dir, "manifest")); err != nil {
		t.Fatal(err)
	}
	if err := Seal(dir); err == nil {
		t.Error("sealed over a link")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("the link's target is there: %v", err)
	}
}

func TestSealBoundsTheSegmentsTogether(t *testing.T) {
	dir := t.TempDir()
	total := int64(0)
	for n := 1; n <= 2; n++ {
		b := segment(t, uint64(n), Nonce{1}, Frame{Type: End, Block: NoBlock})
		writeFile(t, segmentPath(dir, n), b)
		total += int64(len(b))
	}
	if err := seal(dir, total-1); err == nil || !strings.Contains(err.Error(), "segment-2: more than") {
		t.Errorf("a byte too many: error %v", err)
	}
	if err := seal(dir, total); err != nil {
		t.Errorf("the whole budget: error %v", err)
	}
}
