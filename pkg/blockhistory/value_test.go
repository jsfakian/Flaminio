package blockhistory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// The golden bytes of this package's tests come from a separate Python encoder.
const (
	goldenValueStart = "464c4856414c3031000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f" +
		"00002000000000000100000001000000d4be174f3bc063e7c70da153620ee5bec4fb106eb57fb04c01c21fb4832fbc28"
	goldenValueSum = "5e56264e814e588d5e3bbcbb42fa742a1abc853ea0374a526e38b7ccdcf582bf"
)

func goldenNonce() (n Nonce) {
	for i := range n {
		n[i] = byte(i)
	}
	return n
}

func TestValueGolden(t *testing.T) {
	v := bytes.Repeat([]byte{0xff}, BlockSize+1)
	PutValue(v, goldenNonce(), 2097152, 1<<32|1)
	if v[BlockSize] != 0xff {
		t.Error("wrote past the block")
	}
	v = v[:BlockSize]
	if got := hex.EncodeToString(v[:88]); got != goldenValueStart {
		t.Errorf("starts with %s", got)
	}
	if sum := sha256.Sum256(v); hex.EncodeToString(sum[:]) != goldenValueSum {
		t.Errorf("SHA-256 %x", sum)
	}
	n, block, id, ok := ParseValue(v)
	if !ok || n != goldenNonce() || block != 2097152 || id != 1<<32|1 {
		t.Errorf("parsed %x %d %d %v", n, block, id, ok)
	}
}

func TestParseValueRefusesAnythingElse(t *testing.T) {
	v, other := make([]byte, BlockSize), make([]byte, BlockSize)
	PutValue(v, goldenNonce(), 7, 1<<32|1)
	refused := func(what string, b []byte) {
		t.Helper()
		if n, block, id, ok := ParseValue(b); ok || n != (Nonce{}) || block != 0 || id != 0 {
			t.Errorf("%s: taken as a value", what)
		}
	}
	for i := range v {
		v[i] ^= 1
		refused("a flipped byte", v)
		v[i] ^= 1
	}
	refused("no bytes", nil)
	refused("a short block", v[:BlockSize-1])
	refused("a long block", append(v[:BlockSize:BlockSize], 0))
	refused("zeros", make([]byte, BlockSize))
	PutValue(other, goldenNonce(), 7, 1<<32|2)
	for _, cut := range []int{512, 2048, BlockSize - 512} {
		refused("a torn block", append(v[:cut:cut], other[cut:]...))
	}
	PutValue(other, goldenNonce(), 7, 0)
	refused("id 0", other)
}

func TestValuesDiffer(t *testing.T) {
	seen := map[[32]byte]bool{}
	for _, n := range []Nonce{{}, goldenNonce()} {
		for block := range uint64(3) {
			for id := range uint64(5) {
				v := make([]byte, BlockSize)
				PutValue(v, n, block, 1<<32+id)
				seen[sha256.Sum256(v[valueHeader:])] = true
			}
		}
	}
	if len(seen) != 30 {
		t.Errorf("%d different contents of 30 values", len(seen))
	}
}
