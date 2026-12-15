package captoken

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

const (
	// InitializationProfileExt4 is the only initialization profile in FLCI version 1.
	InitializationProfileExt4 uint8 = 2
	// InitializationMaxLen includes two maximum-length IDs and the signature.
	InitializationMaxLen = 4 + 1 + 2 + 128 + 8 + 8 + 2 + 128 + 16 + 1 + ed25519.SignatureSize
	initializationMinLen = InitializationMaxLen - 2*127
)

// InitializationClaims name one private initialization operation. They have no expiry;
// the caller must compare them to the current metadata incarnation, epoch and use state.
// A ticket does not grant the one-shot permission to run a formatting tool.
type InitializationClaims struct {
	Volume     string
	FirstEpoch uint64
	Epoch      uint64
	Node       string
	Operation  string
	Profile    uint8
}

// ErrInvalidInitialization does not expose a credential or any signed bytes.
var ErrInvalidInitialization = errors.New("invalid initialization ticket")

// SignInitialization encodes the exact FLCI version 1 body and signs it with the metadata
// key. The caller may issue it only after committing the matching Reserved authority.
func SignInitialization(key ed25519.PrivateKey, c InitializationClaims) ([]byte, error) {
	operation, valid := initializationClaimsOperation(c)
	if len(key) != ed25519.PrivateKeySize || !valid {
		return nil, ErrInvalidInitialization
	}
	body := make([]byte, 0, InitializationMaxLen)
	body = append(body, 'F', 'L', 'C', 'I', 1)
	body = binary.BigEndian.AppendUint16(body, uint16(len(c.Volume)))
	body = append(body, c.Volume...)
	body = binary.BigEndian.AppendUint64(body, c.FirstEpoch)
	body = binary.BigEndian.AppendUint64(body, c.Epoch)
	body = binary.BigEndian.AppendUint16(body, uint16(len(c.Node)))
	body = append(body, c.Node...)
	body = append(body, operation[:]...)
	body = append(body, c.Profile)
	return append(body, ed25519.Sign(key, body)...), nil
}

// VerifyInitialization checks the signature and exact FLCI encoding. It deliberately
// accepts neither FLCT nor FLCH; the caller must separately verify its purpose-2 handoff
// and compare all claims to the current metadata and its authenticated local identity.
func VerifyInitialization(pub ed25519.PublicKey, ticket []byte) (InitializationClaims, error) {
	if len(pub) != ed25519.PublicKeySize || len(ticket) < initializationMinLen || len(ticket) > InitializationMaxLen {
		return InitializationClaims{}, ErrInvalidInitialization
	}
	body, sig := ticket[:len(ticket)-ed25519.SignatureSize], ticket[len(ticket)-ed25519.SignatureSize:]
	if !ed25519.Verify(pub, body, sig) {
		return InitializationClaims{}, ErrInvalidInitialization
	}
	r := reader{b: body}
	if string(r.take(4)) != "FLCI" || r.u8() != 1 {
		return InitializationClaims{}, ErrInvalidInitialization
	}
	c := InitializationClaims{}
	c.Volume = string(r.take(int(r.u16())))
	c.FirstEpoch = r.u64()
	c.Epoch = r.u64()
	c.Node = string(r.take(int(r.u16())))
	operation := r.take(16)
	if len(operation) != 16 {
		return InitializationClaims{}, ErrInvalidInitialization
	}
	encoded := hex.EncodeToString(operation)
	c.Operation = encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
	c.Profile = r.u8()
	if _, valid := initializationClaimsOperation(c); r.bad || len(r.b) != 0 || !valid {
		return InitializationClaims{}, ErrInvalidInitialization
	}
	return c, nil
}

func initializationClaimsOperation(c InitializationClaims) ([16]byte, bool) {
	if !validInitializationID(c.Volume) || !validInitializationID(c.Node) ||
		c.FirstEpoch == 0 || c.FirstEpoch >= c.Epoch || c.Profile != InitializationProfileExt4 {
		return [16]byte{}, false
	}
	return initializationOperationBytes(c.Operation)
}

// These bounded validators keep the credential package independent of the metadata
// domain package while matching its ID grammar and canonical UUIDv4 contract.
func validInitializationID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			continue
		}
		if i == 0 || (b != '.' && b != '_' && b != '-') {
			return false
		}
	}
	return true
}

func initializationOperationBytes(operation string) ([16]byte, bool) {
	var out [16]byte
	if len(operation) != 36 {
		return out, false
	}
	j := 0
	for i := 0; i < len(operation); i++ {
		b := operation[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b != '-' {
				return [16]byte{}, false
			}
			continue
		}
		var nibble byte
		switch {
		case b >= '0' && b <= '9':
			nibble = b - '0'
		case b >= 'a' && b <= 'f':
			nibble = b - 'a' + 10
		default:
			return [16]byte{}, false
		}
		out[j/2] |= nibble << (4 * (1 - j%2))
		j++
	}
	return out, out[6]>>4 == 4 && out[8]&0xc0 == 0x80
}
