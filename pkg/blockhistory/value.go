// Package blockhistory writes and reads the block histories of a chaos run: the value of each
// write, a segment's file of records, and the manifest that seals a run
// (docs/issues/49/contracts.md).
package blockhistory

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
)

// BlockSize is the size of a value: one block of the volume's device.
const BlockSize = 4096

const (
	valueMagic  = "FLHVAL01"
	valueHeader = 56
)

// Nonce identifies one chaos run.
type Nonce [32]byte

// PutValue fills the first BlockSize bytes of dst, which must be that long, with the value of
// write id of block in run n.
func PutValue(dst []byte, n Nonce, block, id uint64) {
	dst = dst[:BlockSize]
	copy(dst, valueMagic)
	copy(dst[8:], n[:])
	binary.LittleEndian.PutUint64(dst[40:], block)
	binary.LittleEndian.PutUint64(dst[48:], id)
	var seed [valueHeader + 4]byte
	copy(seed[:], dst)
	for i, off := uint32(0), valueHeader; off < BlockSize; i++ {
		binary.LittleEndian.PutUint32(seed[valueHeader:], i)
		sum := sha256.Sum256(seed[:])
		off += copy(dst[off:], sum[:])
	}
}

// ParseValue returns what the value in b names. ok is false unless every byte of b is that
// value's. No write has the id 0.
func ParseValue(b []byte) (n Nonce, block, id uint64, ok bool) {
	if len(b) != BlockSize || string(b[:8]) != valueMagic {
		return Nonce{}, 0, 0, false
	}
	n = Nonce(b[8:40])
	block = binary.LittleEndian.Uint64(b[40:])
	id = binary.LittleEndian.Uint64(b[48:])
	var want [BlockSize]byte
	PutValue(want[:], n, block, id)
	if id == 0 || !bytes.Equal(b, want[:]) {
		return Nonce{}, 0, 0, false
	}
	return n, block, id, true
}
