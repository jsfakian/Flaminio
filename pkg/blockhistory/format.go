package blockhistory

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"
	"syscall"
	"unicode/utf8"
)

const (
	// FrameSize is the size of every record in a segment's file.
	FrameSize = 136
	// MaxHeader bounds a segment header: magic, length, payload and CRC.
	MaxHeader = headerPrefix + maxPayload + 4
	// MaxBytes bounds the segment files of one run together.
	MaxBytes = 128 << 20

	headerMagic  = "FLHST001"
	headerPrefix = len(headerMagic) + 4
	maxPayload   = 4096
	minPayload   = 32 + 8 + 16 + 2 + 2
	maxSegments  = 1024
	maxNode      = 128
	maxBlocks    = 16
	frameBody    = FrameSize - 8
)

// The types of a Frame.
const (
	Invoke uint8 = iota + 1
	Return
	Checkpoint
	End
	Issued
)

// The kinds of a Frame's operation; an End has kind 0.
const (
	Read uint8 = iota + 1
	Write
)

// NoBlock is the block of an End.
const NoBlock = math.MaxUint64

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Header starts a segment's file.
type Header struct {
	RunNonce Nonce
	Segment  uint64
	BootID   [16]byte
	Node     string
	Blocks   []uint64
}

func (h Header) check() error {
	if h.Segment < 1 || h.Segment > maxSegments {
		return fmt.Errorf("segment %d is not in 1..%d", h.Segment, maxSegments)
	}
	if len(h.Node) > maxNode || !utf8.ValidString(h.Node) {
		return fmt.Errorf("the node's name is not UTF-8 of at most %d bytes", maxNode)
	}
	if len(h.Blocks) < 1 || len(h.Blocks) > maxBlocks {
		return fmt.Errorf("%d blocks, not 1..%d", len(h.Blocks), maxBlocks)
	}
	for i, b := range h.Blocks {
		if b >= math.MaxInt64/BlockSize {
			return fmt.Errorf("block %d has no byte offset", b)
		}
		if slices.Contains(h.Blocks[:i], b) {
			return fmt.Errorf("block %d is named twice", b)
		}
	}
	return nil
}

// Append appends the encoded header to dst.
func (h Header) Append(dst []byte) ([]byte, error) {
	if err := h.check(); err != nil {
		return nil, fmt.Errorf("segment header: %w", err)
	}
	le, start := binary.LittleEndian, len(dst)
	dst = append(dst, headerMagic...)
	dst = le.AppendUint32(dst, uint32(minPayload+len(h.Node)+8*len(h.Blocks)))
	dst = append(dst, h.RunNonce[:]...)
	dst = le.AppendUint64(dst, h.Segment)
	dst = append(dst, h.BootID[:]...)
	dst = le.AppendUint16(dst, uint16(len(h.Node)))
	dst = append(dst, h.Node...)
	dst = le.AppendUint16(dst, uint16(len(h.Blocks)))
	for _, b := range h.Blocks {
		dst = le.AppendUint64(dst, b)
	}
	return le.AppendUint32(dst, crc32.Checksum(dst[start:], castagnoli)), nil
}

// ReadHeader reads the header from r, no byte more, and returns its size too.
func ReadHeader(r io.Reader) (h Header, size int64, err error) {
	defer func() {
		if err != nil {
			h, size, err = Header{}, 0, fmt.Errorf("segment header: %w", err)
		}
	}()
	le := binary.LittleEndian
	buf := make([]byte, headerPrefix, MaxHeader)
	if _, err := io.ReadFull(r, buf); err != nil {
		return h, 0, err
	}
	n := le.Uint32(buf[len(headerMagic):])
	if string(buf[:len(headerMagic)]) != headerMagic || n < minPayload || n > maxPayload {
		return h, 0, errors.New("not a version 1 history")
	}
	buf = buf[:headerPrefix+int(n)+4]
	if _, err := io.ReadFull(r, buf[headerPrefix:]); err != nil {
		return h, 0, err
	}
	sum := len(buf) - 4
	if crc32.Checksum(buf[:sum], castagnoli) != le.Uint32(buf[sum:]) {
		return h, 0, errors.New("wrong CRC")
	}
	p := buf[headerPrefix:sum]
	h.RunNonce = Nonce(p[:32])
	h.Segment = le.Uint64(p[32:])
	h.BootID = [16]byte(p[40:56])
	node := int(le.Uint16(p[56:]))
	p = p[58:]
	if len(p) < node+2 {
		return h, 0, errors.New("the node's name is cut")
	}
	h.Node = string(p[:node])
	blocks := int(le.Uint16(p[node:]))
	p = p[node+2:]
	if len(p) != 8*blocks {
		return h, 0, errors.New("the blocks do not fill the payload")
	}
	for ; len(p) > 0; p = p[8:] {
		h.Blocks = append(h.Blocks, le.Uint64(p))
	}
	return h, int64(len(buf)), h.check()
}

// Frame is one record of a segment's file. The contract gives the fields of each type; in an End,
// ValueID and ValueBlock are the kill's two samples.
type Frame struct {
	Type, Kind uint8
	Foreign    bool
	Result     int32
	Sequence   uint64
	OpID       uint64
	Block      uint64
	Time       uint64
	ValueID    uint64
	ValueNonce Nonce
	ValueBlock uint64
	ForeignSum [32]byte
}

// Append appends the encoded frame to dst.
func (f Frame) Append(dst []byte) []byte {
	le, start := binary.LittleEndian, len(dst)
	var flags uint16
	if f.Foreign {
		flags = 1
	}
	dst = le.AppendUint32(dst, frameBody)
	dst = append(dst, f.Type, f.Kind)
	dst = le.AppendUint16(dst, flags)
	dst = le.AppendUint32(dst, uint32(f.Result))
	for _, v := range [...]uint64{f.Sequence, f.OpID, f.Block, f.Time, f.ValueID} {
		dst = le.AppendUint64(dst, v)
	}
	dst = append(dst, f.ValueNonce[:]...)
	dst = le.AppendUint64(dst, f.ValueBlock)
	dst = append(dst, f.ForeignSum[:]...)
	dst = le.AppendUint64(dst, 0)
	return le.AppendUint32(dst, crc32.Checksum(dst[start:], castagnoli))
}

// ParseFrame decodes the frame that is the whole of b. It refuses what the frame alone shows to
// be malformed; the checker compares it with the header and the other frames.
func ParseFrame(b []byte) (Frame, error) {
	le := binary.LittleEndian
	if len(b) != FrameSize || le.Uint32(b) != frameBody {
		return Frame{}, errors.New("frame: wrong length")
	}
	if crc32.Checksum(b[:FrameSize-4], castagnoli) != le.Uint32(b[FrameSize-4:]) {
		return Frame{}, errors.New("frame: wrong CRC")
	}
	b = b[4:]
	flags := le.Uint16(b[2:])
	f := Frame{
		Type: b[0], Kind: b[1], Foreign: flags == 1, Result: int32(le.Uint32(b[4:])),
		Sequence: le.Uint64(b[8:]), OpID: le.Uint64(b[16:]), Block: le.Uint64(b[24:]),
		Time: le.Uint64(b[32:]), ValueID: le.Uint64(b[40:]), ValueNonce: Nonce(b[48:80]),
		ValueBlock: le.Uint64(b[80:]), ForeignSum: [32]byte(b[88:120]),
	}
	if flags > 1 || le.Uint64(b[120:]) != 0 || !f.wellFormed() {
		return Frame{}, fmt.Errorf("frame %d: malformed fields", f.Sequence)
	}
	return f, nil
}

// wellFormed copies the fields that f's type and kind may set, and compares: any other must be
// zero.
func (f Frame) wellFormed() bool {
	want := Frame{Type: f.Type, Kind: f.Kind, Sequence: f.Sequence, OpID: f.OpID, Block: f.Block, Time: f.Time}
	if f.Sequence == 0 {
		return false
	}
	if f.Type == End {
		before, after := f.ValueID, f.ValueBlock
		want.ValueID, want.ValueBlock = before, after
		return f == want && f.Kind == 0 && f.OpID == 0 && f.Block == NoBlock &&
			(before == 0) == (after == 0) && before <= after
	}
	segment := f.OpID >> 32
	if segment < 1 || segment > maxSegments || uint32(f.OpID) == 0 || f.Block == NoBlock ||
		f.Kind != Read && f.Kind != Write {
		return false
	}
	switch f.Type {
	case Issued:
	case Checkpoint:
		if f.Kind != Read {
			return false
		}
	case Invoke, Return:
		if f.Type == Return {
			want.Result = max(f.Result, 0)
		}
		switch {
		case f.Kind == Write:
			if f.ValueID>>32 != segment || uint32(f.ValueID) == 0 || f.ValueBlock != f.Block {
				return false
			}
			want.ValueID, want.ValueNonce, want.ValueBlock = f.ValueID, f.ValueNonce, f.ValueBlock
		case f.Type == Invoke || f.Result != 0:
		case f.Foreign:
			want.Foreign, want.ForeignSum = true, f.ForeignSum
		default:
			if f.ValueID == 0 {
				return false
			}
			want.ValueID, want.ValueNonce, want.ValueBlock = f.ValueID, f.ValueNonce, f.ValueBlock
		}
	default:
		return false
	}
	return f == want
}

// scan reads a segment's file and calls visit with each frame, in order. size is what the header
// and the whole frames take: a torn frame after them is not an error, anything else is.
func scan(r io.Reader, visit func(Frame)) (h Header, size int64, err error) {
	br := bufio.NewReaderSize(r, 1<<16)
	h, size, err = ReadHeader(br)
	if err != nil {
		return h, size, err
	}
	var last Frame
	for {
		var b [FrameSize]byte
		if _, err := io.ReadFull(br, b[:]); err == io.EOF || err == io.ErrUnexpectedEOF {
			return h, size, nil
		} else if err != nil {
			return h, size, err
		}
		f, err := ParseFrame(b[:])
		if err != nil {
			return h, size, fmt.Errorf("at byte %d: %w", size, err)
		}
		if f.Sequence != last.Sequence+1 || last.Type == End {
			return h, size, fmt.Errorf("at byte %d: frame %d follows frame %d", size, f.Sequence, last.Sequence)
		}
		visit(f)
		last = f
		size += FrameSize
	}
}

// openHistory opens a regular file, and neither follows a link nor waits for a FIFO's writer.
func openHistory(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Answers counts the successful Returns in the history at path, whose client may still run.
func Answers(path string) (uint64, error) {
	f, _, err := openHistory(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var n uint64
	if _, _, err := scan(f, func(f Frame) {
		if f.Type == Return && f.Result == 0 {
			n++
		}
	}); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return n, nil
}
