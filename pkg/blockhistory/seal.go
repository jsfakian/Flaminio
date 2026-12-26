package blockhistory

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	manifestMagic = "FLRUN001"
	segmentPrefix = "segment-"
)

// Seal writes dir/manifest, which must not exist, over the ended segments of one run: the files
// segment-1..n in dir. It refuses any other name that starts with "segment-".
func Seal(dir string) error { return seal(dir, MaxBytes) }

// seal refuses segments of more than left bytes together.
func seal(dir string, left int64) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	count := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), segmentPrefix) {
			count++
		}
	}
	if count < 1 || count > maxSegments {
		return fmt.Errorf("%s: %d segments, not 1..%d", dir, count, maxSegments)
	}

	le := binary.LittleEndian
	var first Header
	var descriptors []byte
	for n := uint64(1); n <= uint64(count); n++ {
		name := fmt.Sprintf("%s%d", segmentPrefix, n)
		h, size, err := readEnded(filepath.Join(dir, name), left)
		if err != nil {
			return err
		}
		if n == 1 {
			first = h
		}
		if h.Segment != n || h.RunNonce != first.RunNonce || !slices.Equal(h.Blocks, first.Blocks) {
			return fmt.Errorf("%s: holds segment %d, or another run's", name, h.Segment)
		}
		left -= size
		descriptors = le.AppendUint64(descriptors, n)
		descriptors = le.AppendUint16(descriptors, uint16(len(name)))
		descriptors = append(descriptors, name...)
		descriptors = le.AppendUint64(descriptors, uint64(size))
	}

	m := append([]byte(manifestMagic), first.RunNonce[:]...)
	m = le.AppendUint32(m, uint32(count))
	m = append(m, descriptors...)
	m = le.AppendUint32(m, crc32.Checksum(m, castagnoli))
	path := filepath.Join(dir, "manifest")
	if err := writeNew(path, m); err != nil {
		return err
	}
	return syncParent(path)
}

// readEnded returns the header and the size of a segment's file whose last frame is its End. It
// refuses a file of more than left bytes.
func readEnded(path string, left int64) (Header, int64, error) {
	f, info, err := openHistory(path)
	if err != nil {
		return Header{}, 0, err
	}
	defer f.Close()
	if info.Size() > left {
		return Header{}, 0, fmt.Errorf("%s: more than the %d bytes left of the run's", path, left)
	}
	var last Frame
	h, size, err := scan(f, func(f Frame) { last = f })
	if err == nil && (last.Type != End || size != info.Size()) {
		err = errors.New("does not end with an End")
	}
	if err != nil {
		return Header{}, 0, fmt.Errorf("%s: %w", path, err)
	}
	return h, size, nil
}

func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// syncParent makes the name of the file at path durable.
func syncParent(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
