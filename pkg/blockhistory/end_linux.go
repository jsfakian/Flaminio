package blockhistory

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const maxKillMark = 200

// EndSegment appends the End to the history at path, once its client is gone. The kill's samples
// come from the file kill-mark beside it; without one there was no kill. boot is the id of this boot,
// clock its CLOCK_BOOTTIME.
func EndSegment(path string, clock func() uint64, boot [16]byte) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", path)
	}
	if err := lock(f); err != nil {
		return err
	}

	var last Frame
	var latest uint64
	h, size, err := scan(f, func(f Frame) { last, latest = f, max(latest, f.Time) })
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if last.Type == End {
		return fmt.Errorf("%s: it has its End", path)
	}
	if h.BootID != boot {
		return fmt.Errorf("%s: it is of another boot", path)
	}
	before, after, err := readKillMark(filepath.Join(filepath.Dir(path), "kill-mark"), boot)
	if err != nil {
		return err
	}
	end := Frame{
		Type: End, Sequence: last.Sequence + 1, Block: NoBlock, Time: clock(), ValueID: before, ValueBlock: after,
	}
	if end.Time < max(latest, after) {
		return fmt.Errorf("%s: it has times after now", path)
	}

	// The torn frame of a client that was killed.
	if err := f.Truncate(size); err != nil {
		return err
	}
	if _, err := f.WriteAt(end.Append(nil), size); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return syncParent(path)
}

// readKillMark returns the samples of kill-at's line, or zeros if there is no file. Anything else
// than that whole line, of this boot, is refused.
func readKillMark(path string, boot [16]byte) (before, after uint64, err error) {
	f, _, err := openHistory(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxKillMark+1))
	if err != nil {
		return 0, 0, err
	}
	id := fmt.Sprintf("%x-%x-%x-%x-%x", boot[:4], boot[4:6], boot[6:8], boot[8:10], boot[10:])
	// Its one form, so what is parsed must print as what was read. The newline shows that the last
	// number is whole.
	var got string
	_, err = fmt.Sscan(string(b), &got, &before, &after)
	if err != nil || string(b) != fmt.Sprintf("%s %d %d\n", id, before, after) || before == 0 || after < before {
		return 0, 0, fmt.Errorf("%s: not kill-at's line of this boot", path)
	}
	return before, after, nil
}
