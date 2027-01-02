package blockhistory

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// goldenHeader and goldenFrames are one whole segment. The Rust checker's tests hold the same bytes.
const goldenHeader = "464c48535430303150000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0100000000000000a0a1a2a3a4a5a6a7a8a9aaabacadaeaf0400666c2d61020000000000000000000000200000000000142aaeea"

var goldenFrames = []string{
	"800000000102000000000000010000000000000001000000010000000000200000000000e9030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0000200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001206068c", // invoke write
	"800000000502000000000000020000000000000001000000010000000000200000000000ea03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000a92a578", // issued write
	"800000000202000000000000030000000000000001000000010000000000200000000000eb030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000ef7c15a0", // return write
	"800000000101000000000000040000000000000002000000010000000000200000000000ec0300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c76f2b97", // invoke read
	"800000000501000000000000050000000000000002000000010000000000200000000000ed03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004b0c28fd", // issued read
	"800000000201000000000000060000000000000002000000010000000000200000000000ee030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000b5cb3cb3", // return read
	"800000000301000000000000070000000000000002000000010000000000200000000000ef03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000006df40e1b", // checkpoint
	"800000000101000000000000080000000000000003000000010000000000000000000000f003000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000003872e1f3", // invoke read 3
	"800000000501000000000000090000000000000003000000010000000000000000000000f10300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000b411e299", // issued read 3
	"8000000002010100000000000a0000000000000003000000010000000000000000000000f203000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000ad7facb2586fc6e966c004d7d1d16b024f5805ff7cb47c7a85dabd8b48892ca700000000000000005c246d0f", // return read, foreign
	"8000000001010000000000000b0000000000000004000000010000000000000000000000f303000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004620ee78", // invoke read 4
	"8000000005010000000000000c0000000000000004000000010000000000000000000000f40300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000164eedac", // issued read 4
	"8000000002010000050000000d0000000000000004000000010000000000000000000000f503000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004e49fedd", // return read, error
	"8000000001020000000000000e0000000000000005000000010000000000200000000000f6030000000000000200000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000bcd59679", // invoke write 5
	"8000000005020000000000000f0000000000000005000000010000000000200000000000f703000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004a3aaf12", // issued write 5
	"800000000202000005000000100000000000000005000000010000000000200000000000f8030000000000000200000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0000200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001afc785e", // return write, error
	"80000000040000000000000011000000000000000000000000000000fffffffffffffffffb03000000000000f9030000000000000000000000000000000000000000000000000000000000000000000000000000fa03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000005a60b162", // end, killed
}

const op1 = 1<<32 | 1

func goldenFields() (Header, []Frame) {
	n, far := goldenNonce(), uint64(2097152)
	h := Header{RunNonce: n, Segment: 1, Node: "fl-a", Blocks: []uint64{0, far}}
	for i := range h.BootID {
		h.BootID[i] = 0xa0 + byte(i)
	}
	frames := []Frame{
		{Type: Invoke, Kind: Write, OpID: op1, Block: far, ValueID: op1, ValueNonce: n, ValueBlock: far},
		{Type: Issued, Kind: Write, OpID: op1, Block: far},
		{Type: Return, Kind: Write, OpID: op1, Block: far, ValueID: op1, ValueNonce: n, ValueBlock: far},
		{Type: Invoke, Kind: Read, OpID: op1 + 1, Block: far},
		{Type: Issued, Kind: Read, OpID: op1 + 1, Block: far},
		{Type: Return, Kind: Read, OpID: op1 + 1, Block: far, ValueID: op1, ValueNonce: n, ValueBlock: far},
		{Type: Checkpoint, Kind: Read, OpID: op1 + 1, Block: far},
		{Type: Invoke, Kind: Read, OpID: op1 + 2},
		{Type: Issued, Kind: Read, OpID: op1 + 2},
		{Type: Return, Kind: Read, OpID: op1 + 2, Foreign: true, ForeignSum: sha256.Sum256(make([]byte, BlockSize))},
		{Type: Invoke, Kind: Read, OpID: op1 + 3},
		{Type: Issued, Kind: Read, OpID: op1 + 3},
		{Type: Return, Kind: Read, OpID: op1 + 3, Result: 5},
		{Type: Invoke, Kind: Write, OpID: op1 + 4, Block: far, ValueID: op1 + 1, ValueNonce: n, ValueBlock: far},
		{Type: Issued, Kind: Write, OpID: op1 + 4, Block: far},
		{Type: Return, Kind: Write, OpID: op1 + 4, Block: far, Result: 5, ValueID: op1 + 1, ValueNonce: n, ValueBlock: far},
		{Type: End, Block: NoBlock, ValueID: 1017, ValueBlock: 1018},
	}
	for i := range frames {
		frames[i].Sequence = uint64(i + 1)
		frames[i].Time = uint64(1001 + i)
	}
	frames[len(frames)-1].Time = 1019
	return h, frames
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func goldenSegment(t testing.TB) []byte {
	return unhex(t, goldenHeader+strings.Join(goldenFrames, ""))
}

// fixCRC makes b's last four bytes the CRC32C of the others.
func fixCRC(b []byte) []byte {
	n := len(b) - 4
	binary.LittleEndian.PutUint32(b[n:], crc32.Checksum(b[:n], castagnoli))
	return b
}

func TestGoldenSegment(t *testing.T) {
	h, frames := goldenFields()
	want := goldenSegment(t)
	got, err := h.Append([]byte("before"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		got = f.Append(got)
	}
	if !bytes.Equal(got, append([]byte("before"), want...)) {
		t.Errorf("encoded %x", got)
	}

	r := bytes.NewReader(want)
	gotHeader, size, err := ReadHeader(r)
	if err != nil || !reflect.DeepEqual(gotHeader, h) || size != int64(len(goldenHeader)/2) {
		t.Fatalf("header %+v, size %d, error %v", gotHeader, size, err)
	}
	if r.Len() != len(frames)*FrameSize {
		t.Fatalf("%d bytes left after the header", r.Len())
	}
	for i, f := range frames {
		if got, err := ParseFrame(unhex(t, goldenFrames[i])); err != nil || got != f {
			t.Errorf("frame %d: %+v, error %v", i+1, got, err)
		}
	}
}

// Whatever a decoder takes, it encodes to the same bytes: nothing in them is ignored.
func TestDecodersRefuseOrKeepEveryByte(t *testing.T) {
	header := unhex(t, goldenHeader)
	readHeader := func(b []byte) ([]byte, error) {
		h, _, err := ReadHeader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		return h.Append(nil)
	}
	parseFrame := func(b []byte) ([]byte, error) {
		f, err := ParseFrame(b)
		return f.Append(nil), err
	}
	check := func(b []byte, decode func([]byte) ([]byte, error)) {
		for i := range b {
			for _, x := range []byte{1, 0x80, 0xff} {
				bad := bytes.Clone(b)
				bad[i] ^= x
				if _, err := decode(bad); err == nil {
					t.Fatalf("byte %d changed: taken", i)
				}
				fixCRC(bad)
				if again, err := decode(bad); err == nil && !bytes.Equal(again, bad) {
					t.Fatalf("byte %d changed, with a CRC: %x read as %x", i, bad, again)
				}
			}
			if _, err := decode(b[:i]); err == nil {
				t.Fatalf("cut to %d bytes: taken", i)
			}
		}
	}
	check(header, readHeader)
	for _, f := range goldenFrames {
		check(unhex(t, f), parseFrame)
		if _, err := ParseFrame(append(unhex(t, f), 0)); err == nil {
			t.Fatal("a frame with a byte more: taken")
		}
	}
}

func TestHeaderLimits(t *testing.T) {
	blocks := func(n int) (b []uint64) {
		for i := range n {
			b = append(b, uint64(i))
		}
		return b
	}
	for name, c := range map[string]struct {
		change func(*Header)
		ok     bool
	}{
		"the largest":     {func(h *Header) { h.Segment, h.Node, h.Blocks = 1024, strings.Repeat("n", 128), blocks(16) }, true},
		"segment 0":       {func(h *Header) { h.Segment = 0 }, false},
		"segment 1025":    {func(h *Header) { h.Segment = 1025 }, false},
		"a long name":     {func(h *Header) { h.Node = strings.Repeat("n", 129) }, false},
		"not UTF-8":       {func(h *Header) { h.Node = "\xff" }, false},
		"no block":        {func(h *Header) { h.Blocks = nil }, false},
		"17 blocks":       {func(h *Header) { h.Blocks = blocks(17) }, false},
		"a block twice":   {func(h *Header) { h.Blocks = []uint64{5, 6, 5} }, false},
		"the last block":  {func(h *Header) { h.Blocks = []uint64{1<<51 - 2} }, true},
		"past the offset": {func(h *Header) { h.Blocks = []uint64{1<<51 - 1} }, false},
	} {
		h, _ := goldenFields()
		c.change(&h)
		b, err := h.Append(nil)
		if (err == nil) != c.ok {
			t.Errorf("%s: written with error %v", name, err)
		}
		if err == nil {
			if _, _, err := ReadHeader(iotest.OneByteReader(bytes.NewReader(b))); err != nil {
				t.Errorf("%s: read with error %v", name, err)
			}
		}
	}
}

// ReadHeader refuses, with a right CRC, what Append never writes.
func TestReadHeaderBounds(t *testing.T) {
	le := binary.LittleEndian
	const nodeLen, blockCount = headerPrefix + 56, headerPrefix + 58 + 4
	for name, change := range map[string]func([]byte) []byte{
		"another version":     func(b []byte) []byte { b[7]++; return b },
		"segment 0":           func(b []byte) []byte { b[headerPrefix+32] = 0; return b },
		"a name past the end": func(b []byte) []byte { le.PutUint16(b[nodeLen:], 0xffff); return b },
		"a block too many":    func(b []byte) []byte { b[blockCount]++; return b },
		"a block too few":     func(b []byte) []byte { b[blockCount]--; return b },
		"no payload":          func(b []byte) []byte { b = b[:headerPrefix+4]; le.PutUint32(b[8:], 0); return b },
		"bytes after the blocks": func(b []byte) []byte {
			b = append(b, 0)
			le.PutUint32(b[8:], uint32(len(b)-headerPrefix-4))
			return b
		},
		"too long": func(b []byte) []byte {
			b = append(b, make([]byte, MaxHeader)...)
			le.PutUint32(b[8:], uint32(len(b)-headerPrefix-4))
			return b
		},
		"a length of 4 GiB": func(b []byte) []byte { le.PutUint32(b[8:], 1<<32-1); return b },
	} {
		b := fixCRC(change(unhex(t, goldenHeader)))
		if h, size, err := ReadHeader(bytes.NewReader(b)); err == nil || size != 0 || h.Blocks != nil {
			t.Errorf("%s: %+v, size %d, error %v", name, h, size, err)
		}
	}
}

func TestParseFrameRefusesMalformedFields(t *testing.T) {
	_, golden := goldenFields()
	const (
		invokeWrite, issued, returnWrite, invokeRead = 0, 1, 2, 3
		returnRead, checkpoint, foreign              = 5, 6, 9
		errorRead, errorWrite, end                   = 12, 15, 16
	)
	refused := func(what string, i int, change func(*Frame)) {
		t.Helper()
		f := golden[i]
		change(&f)
		if f == golden[i] {
			t.Fatalf("frame %d, %s: nothing changed", i+1, what)
		}
		if _, err := ParseFrame(f.Append(nil)); err == nil {
			t.Errorf("frame %d, %s: taken", i+1, what)
		}
	}
	all := []int{invokeWrite, issued, returnWrite, invokeRead, returnRead, checkpoint, foreign, errorRead, errorWrite, end}
	for _, i := range all {
		refused("sequence 0", i, func(f *Frame) { f.Sequence = 0 })
		refused("type 0", i, func(f *Frame) { f.Type = 0 })
		refused("type 6", i, func(f *Frame) { f.Type = 6 })
		refused("kind 3", i, func(f *Frame) { f.Kind = 3 })
		refused("a negative result", i, func(f *Frame) { f.Result = -5 })
		if i != foreign {
			refused("a digest", i, func(f *Frame) { f.ForeignSum[31] = 1 })
			refused("the foreign flag", i, func(f *Frame) { f.Foreign = true })
		}
		if i != returnWrite && i != errorWrite && i != returnRead && i != foreign && i != errorRead {
			refused("a result", i, func(f *Frame) { f.Result = 5 })
		}
		if i != end {
			refused("kind 0", i, func(f *Frame) { f.Kind = 0 })
			refused("op id 0", i, func(f *Frame) { f.OpID = 0 })
			refused("an op of no segment", i, func(f *Frame) { f.OpID = 1 })
			refused("an op of segment 1025", i, func(f *Frame) { f.OpID = 1025<<32 | 1 })
			refused("op counter 0", i, func(f *Frame) { f.OpID = 1 << 32 })
			refused("no block", i, func(f *Frame) { f.Block, f.ValueBlock = NoBlock, NoBlock })
		}
	}
	for _, i := range []int{issued, invokeRead, checkpoint, foreign, errorRead} {
		refused("a value's id", i, func(f *Frame) { f.ValueID = op1 })
		refused("a value's nonce", i, func(f *Frame) { f.ValueNonce[0] = 1 })
		refused("a value's block", i, func(f *Frame) { f.ValueBlock = 1 })
	}
	for _, i := range []int{invokeWrite, returnWrite, errorWrite} {
		refused("another segment's value", i, func(f *Frame) { f.ValueID = 2<<32 | 1 })
		refused("value counter 0", i, func(f *Frame) { f.ValueID = 1 << 32 })
		refused("another block's value", i, func(f *Frame) { f.ValueBlock++ })
	}
	refused("a write's", checkpoint, func(f *Frame) { f.Kind = Write })
	refused("an error", foreign, func(f *Frame) { f.Result = 5 })
	refused("an error", returnRead, func(f *Frame) { f.Result = 5 })
	refused("no value", returnRead, func(f *Frame) { f.ValueID, f.ValueNonce, f.ValueBlock = 0, Nonce{}, 0 })
	refused("a kind", end, func(f *Frame) { f.Kind = Read })
	refused("an op", end, func(f *Frame) { f.OpID = op1 })
	refused("a block", end, func(f *Frame) { f.Block = 0 })
	refused("a nonce", end, func(f *Frame) { f.ValueNonce[31] = 1 })
	refused("the first sample only", end, func(f *Frame) { f.ValueBlock = 0 })
	refused("the second sample only", end, func(f *Frame) { f.ValueID = 0 })
	refused("samples in reverse", end, func(f *Frame) { f.ValueBlock = f.ValueID - 1 })

	for i := range golden {
		for _, at := range []int{4 + 2, 4 + 3, 4 + 120, 4 + 127} { // flags and reserved
			b := unhex(t, goldenFrames[i])
			b[at] |= 2
			if _, err := ParseFrame(fixCRC(b)); err == nil {
				t.Errorf("frame %d, byte %d set: taken", i+1, at)
			}
		}
	}

	for name, f := range map[string]Frame{
		"an end without a kill": {Type: End, Sequence: 1, Block: NoBlock},
		"another run's value":   {Type: Return, Kind: Read, Sequence: 1, OpID: op1, ValueID: 9<<32 | 3, ValueNonce: Nonce{7}, ValueBlock: 4},
	} {
		if got, err := ParseFrame(f.Append(nil)); err != nil || got != f {
			t.Errorf("%s: %+v, error %v", name, got, err)
		}
	}
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnswers(t *testing.T) {
	whole := goldenSegment(t)
	head := len(goldenHeader) / 2
	path := filepath.Join(t.TempDir(), "history")
	for _, c := range []struct {
		size int
		want uint64
	}{
		{head, 0},
		{head + 2*FrameSize, 0},
		{head + 3*FrameSize - 1, 0}, // the first Return is torn
		{head + 3*FrameSize, 1},
		{head + 3*FrameSize + 1, 1},
		{head + 6*FrameSize, 2},
		{len(whole), 3},
	} {
		writeFile(t, path, whole[:c.size])
		if got, err := Answers(path); err != nil || got != c.want {
			t.Errorf("%d bytes: %d answers, error %v; want %d", c.size, got, err, c.want)
		}
	}

	at := func(i int) int { return head + i*FrameSize }
	for name, b := range map[string][]byte{
		"a torn header":       whole[:head-1],
		"a bad last frame":    append(whole[:at(5):at(5)], make([]byte, FrameSize)...),
		"a missing frame":     append(whole[:at(1):at(1)], whole[at(2):]...),
		"a frame after End":   Frame{Type: Issued, Kind: Read, Sequence: 18, OpID: op1}.Append(whole[:len(whole):len(whole)]),
		"a sequence from two": append(whole[:at(0):at(0)], whole[at(1):]...),
	} {
		writeFile(t, path, b)
		if n, err := Answers(path); err == nil || n != 0 {
			t.Errorf("%s: %d answers, error %v", name, n, err)
		}
	}
	if _, err := Answers(t.TempDir()); err == nil {
		t.Error("a directory was read")
	}
}

// A read that fails is not the end of the file.
func TestScanReportsAReadError(t *testing.T) {
	broken := errors.New("broken")
	r := io.MultiReader(bytes.NewReader(goldenSegment(t)), iotest.ErrReader(broken))
	if _, _, err := scan(r, func(Frame) {}); !errors.Is(err, broken) {
		t.Errorf("error %v", err)
	}
}
