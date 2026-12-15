package captoken

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
)

// External FLCI ABI, independently written from the frozen contract. Signed credentials
// are generated in process, never stored in the repository.
const initializationBody = "464c43490100087076632d30623163000000000000000100000000000000070004666c2d6200112233445546778899aabbccddeeff02"
const initializationOperation = "00112233-4455-4677-8899-aabbccddeeff"

func initializationGoldenClaims() InitializationClaims {
	return InitializationClaims{"pvc-0b1c", 1, 7, "fl-b", initializationOperation, 2}
}

func initializationBodyForTest(c InitializationClaims) []byte {
	body := []byte{'F', 'L', 'C', 'I', 1}
	body = binary.BigEndian.AppendUint16(body, uint16(len(c.Volume)))
	body = append(body, c.Volume...)
	body = binary.BigEndian.AppendUint64(body, c.FirstEpoch)
	body = binary.BigEndian.AppendUint64(body, c.Epoch)
	body = binary.BigEndian.AppendUint16(body, uint16(len(c.Node)))
	body = append(body, c.Node...)
	op, err := hex.DecodeString(strings.ReplaceAll(c.Operation, "-", ""))
	if err != nil {
		panic("test operation must contain hex")
	}
	body = append(body, op...)
	return append(body, c.Profile)
}

func initializationSignedBody(key ed25519.PrivateKey, body []byte) []byte {
	return append(bytes.Clone(body), ed25519.Sign(key, body)...)
}

type initializationVector struct {
	name   string
	ticket []byte
	valid  bool
	claims InitializationClaims
}

func initializationMalformedBodies() []struct {
	name string
	body []byte
} {
	golden, _ := hex.DecodeString(initializationBody)
	var cases []struct {
		name string
		body []byte
	}
	add := func(name string, change func([]byte)) {
		body := bytes.Clone(golden)
		change(body)
		cases = append(cases, struct {
			name string
			body []byte
		}{name, body})
	}
	byteAt := func(name string, offset int, value byte) { add(name, func(b []byte) { b[offset] = value }) }
	byteAt("magic", 0, 'X')
	for _, v := range []byte{0, 2, 255} {
		byteAt(fmt.Sprintf("version_%d", v), 4, v)
	}
	for _, x := range []struct {
		name   string
		offset int
	}{{"volume", 5}, {"node", 31}} {
		for _, n := range []uint16{0, 129, 65535} {
			add(fmt.Sprintf("%s_len_%d", x.name, n), func(b []byte) { binary.BigEndian.PutUint16(b[x.offset:x.offset+2], n) })
		}
		add(x.name+"_len_le", func(b []byte) { b[x.offset], b[x.offset+1] = b[x.offset+1], b[x.offset] })
	}
	for _, x := range []struct {
		name   string
		offset int
		value  byte
	}{
		{"volume_leading_dash", 7, '-'}, {"volume_path", 8, '/'}, {"volume_non_ascii", 7, 255}, {"volume_nul", 8, 0},
		{"node_leading_dot", 33, '.'}, {"node_path", 34, '/'}, {"node_non_ascii", 33, 255}, {"node_newline", 34, '\n'},
	} {
		byteAt(x.name, x.offset, x.value)
	}
	for _, n := range []uint64{0, 7, 8, ^uint64(0)} {
		add(fmt.Sprintf("first_%d", n), func(b []byte) { binary.BigEndian.PutUint64(b[15:23], n) })
	}
	for _, n := range []uint64{0, 1} {
		add(fmt.Sprintf("epoch_%d", n), func(b []byte) { binary.BigEndian.PutUint64(b[23:31], n) })
	}
	for _, v := range []byte{0, 1, 5} {
		byteAt(fmt.Sprintf("uuid_version_%d", v), 43, v<<4|7)
	}
	for _, v := range []byte{0, 12, 15} {
		byteAt(fmt.Sprintf("uuid_variant_%d", v), 45, v<<4|8)
	}
	for _, v := range []byte{0, 1, 3, 255} {
		byteAt(fmt.Sprintf("profile_%d", v), 53, v)
	}
	cases = append(cases, struct {
		name string
		body []byte
	}{"trailing_body", append(bytes.Clone(golden), 0)})
	for _, field := range []string{"volume", "node"} {
		c := initializationGoldenClaims()
		if field == "volume" {
			c.Volume = strings.Repeat("v", 129)
		} else {
			c.Node = strings.Repeat("n", 129)
		}
		cases = append(cases, struct {
			name string
			body []byte
		}{field + "_129", initializationBodyForTest(c)})
	}
	return cases
}

func initializationVectors(t *testing.T) []initializationVector {
	t.Helper()
	key := ed25519.NewKeyFromSeed(seed)
	good := initializationGoldenClaims()
	valid := []struct {
		name   string
		claims InitializationClaims
	}{
		{"golden", good},
		{"minimum", InitializationClaims{"v", 1, 2, "n", "00000000-0000-4000-8000-000000000000", 2}},
		{"maximum", InitializationClaims{strings.Repeat("v", 128), ^uint64(0) - 1, ^uint64(0), strings.Repeat("n", 128), initializationOperation, 2}},
		{"punctuation", InitializationClaims{"A0._-9", 1, 7, "9._-a", initializationOperation, 2}},
	}
	for _, v := range []string{"9", "a", "b"} {
		c := good
		c.Operation = c.Operation[:19] + v + c.Operation[20:]
		valid = append(valid, struct {
			name   string
			claims InitializationClaims
		}{"uuid_variant_" + v, c})
	}
	var out []initializationVector
	for _, v := range valid {
		ticket, err := SignInitialization(key, v.claims)
		if err != nil {
			t.Fatalf("sign %s: %v", v.name, err)
		}
		out = append(out, initializationVector{v.name, ticket, true, v.claims})
	}
	for _, v := range initializationMalformedBodies() {
		out = append(out, initializationVector{v.name, initializationSignedBody(key, v.body), false, InitializationClaims{}})
	}
	golden, _ := hex.DecodeString(initializationBody)
	for n := 0; n < len(golden); n++ {
		out = append(out, initializationVector{fmt.Sprintf("prefix_%03d", n), initializationSignedBody(key, golden[:n]), false, InitializationClaims{}})
	}
	base := out[0].ticket
	flipped := bytes.Clone(base)
	flipped[len(flipped)-1] ^= 1
	bodyBit := bytes.Clone(base)
	bodyBit[8] ^= 1
	flct, err := Sign(key, Claims{Volume: good.Volume, FirstEpoch: good.FirstEpoch, Epoch: good.Epoch, Node: good.Node})
	if err != nil {
		t.Fatal(err)
	}
	flch, err := SignHandoff(key, HandoffInitialization, bytes.Repeat([]byte{83}, 32), flct)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct {
		name   string
		ticket []byte
	}{
		{"empty", nil}, {"signature_bit", flipped}, {"body_bit", bodyBit}, {"truncated_signature", base[:len(base)-1]},
		{"trailing_token", append(bytes.Clone(base), 0)}, {"oversized_363", make([]byte, 363)}, {"oversized_4096", make([]byte, 4096)},
		{"wrong_flct", flct}, {"wrong_flch", flch},
	} {
		out = append(out, initializationVector{v.name, v.ticket, false, InitializationClaims{}})
	}
	return out
}

func TestInitializationExactWireAndParser(t *testing.T) {
	key := ed25519.NewKeyFromSeed(seed)
	pub := key.Public().(ed25519.PublicKey)
	if InitializationMaxLen != 362 || InitializationProfileExt4 != 2 {
		t.Fatal("frozen FLCI bounds/profile changed")
	}
	vs := initializationVectors(t)
	if len(vs) != 109 {
		t.Fatalf("vector count %d, want109", len(vs))
	}
	for _, v := range vs {
		t.Run(v.name, func(t *testing.T) {
			got, err := VerifyInitialization(pub, v.ticket)
			if v.valid {
				if err != nil || got != v.claims {
					t.Fatalf("wrong verified claims/error: %v", err)
				}
				body := v.ticket[:len(v.ticket)-64]
				if !bytes.Equal(body, initializationBodyForTest(v.claims)) || !ed25519.Verify(pub, body, v.ticket[len(body):]) {
					t.Fatal("body/signature ABI differs")
				}
				if len(v.ticket) != 106+len(v.claims.Volume)+len(v.claims.Node) {
					t.Fatal("wrong envelope length")
				}
				if v.name == "golden" && (len(body) != 54 || hex.EncodeToString(body) != initializationBody) {
					t.Fatal("external golden differs")
				}
				if v.name == "maximum" && len(v.ticket) != 362 {
					t.Fatal("maximum rejected/truncated")
				}
				if v.name == "minimum" && len(v.ticket) != 108 {
					t.Fatal("minimum differs")
				}
			} else if err != ErrInvalidInitialization || got != (InitializationClaims{}) {
				t.Fatalf("invalid input returned claims or wrong error: %v", err)
			}
		})
	}
	for n := 0; n < len(vs[0].ticket); n++ {
		if _, err := VerifyInitialization(pub, vs[0].ticket[:n]); err != ErrInvalidInitialization {
			t.Fatalf("token prefix%d accepted", n)
		}
	}
}

func TestInitializationSigningValidationAndRedaction(t *testing.T) {
	key := ed25519.NewKeyFromSeed(seed)
	good := initializationGoldenClaims()
	var bad []InitializationClaims
	for _, id := range []string{"", strings.Repeat("v", 129), "é", "v/other", "v\n", "v\x00", "-v", ".v", "_v"} {
		c := good
		c.Volume = id
		bad = append(bad, c)
		c = good
		c.Node = id
		bad = append(bad, c)
	}
	for _, op := range []string{"", strings.ToUpper(initializationOperation), initializationOperation + "0", initializationOperation[:35], "00112233_4455-4677-8899-aabbccddeeff", "00112233-4455-1677-8899-aabbccddeeff", "00112233-4455-4677-c899-aabbccddeeff", "00112233-4455-4677-8899-aabbccddeefg"} {
		c := good
		c.Operation = op
		bad = append(bad, c)
	}
	for _, first := range []uint64{0, 7, 8, ^uint64(0)} {
		c := good
		c.FirstEpoch = first
		bad = append(bad, c)
	}
	for _, epoch := range []uint64{0, 1} {
		c := good
		c.Epoch = epoch
		bad = append(bad, c)
	}
	for _, profile := range []uint8{0, 1, 3, 255} {
		c := good
		c.Profile = profile
		bad = append(bad, c)
	}
	for i, c := range bad {
		if b, err := SignInitialization(key, c); err != ErrInvalidInitialization || b != nil {
			t.Fatalf("bad signing case%d: %v", i, err)
		}
	}
	for _, n := range []int{0, 31, 32, 63, 65} {
		if b, err := SignInitialization(make([]byte, n), good); err != ErrInvalidInitialization || b != nil {
			t.Fatalf("private key len%d: %v", n, err)
		}
	}
	ticket, err := SignInitialization(key, good)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 31, 33, 64} {
		if _, err := VerifyInitialization(make([]byte, n), ticket); err != ErrInvalidInitialization {
			t.Fatalf("public key len%d: %v", n, err)
		}
	}
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, 32)).Public().(ed25519.PublicKey)
	if _, err := VerifyInitialization(other, ticket); err != ErrInvalidInitialization {
		t.Fatal("other signing authority accepted")
	}
	if ErrInvalidInitialization.Error() != "invalid initialization ticket" {
		t.Fatal("error includes input-specific details")
	}
	pub := key.Public().(ed25519.PublicKey)
	if _, err := Verify(pub, ticket); err != ErrInvalid {
		t.Fatal("FLCI became ordinary capability")
	}
	if _, err := SignHandoff(key, HandoffInitialization, bytes.Repeat([]byte{83}, 32), ticket); err != ErrInvalidHandoff {
		t.Fatal("FLCI became FLCT handoff operand")
	}
}

type initializationHandoffVector struct {
	name                  string
	valid                 bool
	token, handoff, nonce []byte
	purpose               HandoffPurpose
}

func initializationHandoffVectors(t *testing.T) []initializationHandoffVector {
	t.Helper()
	key := ed25519.NewKeyFromSeed(seed)
	nonce := bytes.Repeat([]byte{83}, 32)
	token, err := Sign(key, Claims{Volume: "pvc-0b1c", Node: "fl-b", FirstEpoch: 1, Epoch: 7})
	if err != nil {
		t.Fatal(err)
	}
	handoff, err := SignHandoff(key, HandoffInitialization, nonce, token)
	if err != nil {
		t.Fatal(err)
	}
	signedEnvelope := func(tok []byte, purpose byte) []byte {
		b := append([]byte("FLCH\x01"), purpose)
		b = append(b, nonce...)
		d := sha256.Sum256(tok)
		b = append(b, d[:]...)
		return initializationSignedBody(key, b)
	}
	out := []initializationHandoffVector{{"init", true, token, handoff, nonce, HandoffInitialization}}
	add := func(name string, tok, hand, n []byte, p HandoffPurpose) {
		out = append(out, initializationHandoffVector{name, false, tok, hand, n, p})
	}
	for _, p := range []byte{0, 1, 3, 255} {
		add(fmt.Sprintf("purpose_%d", p), token, signedEnvelope(token, p), nonce, HandoffInitialization)
	}
	add("expected_normal", token, handoff, nonce, HandoffNormal)
	n := bytes.Clone(nonce)
	n[0] ^= 1
	add("other_process", token, handoff, n, HandoffInitialization)
	add("zero_nonce", token, handoff, make([]byte, 32), HandoffInitialization)
	b := bytes.Clone(handoff)
	b[38] ^= 1
	b = initializationSignedBody(key, b[:70])
	add("signed_digest", token, b, nonce, HandoffInitialization)
	b = bytes.Clone(handoff)
	b[70] ^= 1
	add("signature", token, b, nonce, HandoffInitialization)
	for _, x := range []struct {
		name   string
		offset int
		value  byte
	}{{"magic", 0, 'X'}, {"version", 4, 2}} {
		b = bytes.Clone(handoff)
		b[x.offset] = x.value
		b = initializationSignedBody(key, b[:70])
		add(x.name, token, b, nonce, HandoffInitialization)
	}
	add("short", token, handoff[:133], nonce, HandoffInitialization)
	add("trailing", token, append(bytes.Clone(handoff), 0), nonce, HandoffInitialization)
	legacy, err := Sign(key, Claims{Volume: "pvc-0b1c", Node: "fl-b", Epoch: 7})
	if err != nil {
		t.Fatal(err)
	}
	add("legacy", legacy, signedEnvelope(legacy, 2), nonce, HandoffInitialization)
	broken := bytes.Clone(token)
	broken[len(broken)-1] ^= 1
	add("invalid_flct", broken, signedEnvelope(broken, 2), nonce, HandoffInitialization)
	changed, err := Sign(key, Claims{Volume: "pvc-0b1c", Node: "fl-b", FirstEpoch: 1, Epoch: 7, IssuedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	add("exact_capability", changed, handoff, nonce, HandoffInitialization)
	ticket, err := SignInitialization(key, initializationGoldenClaims())
	if err != nil {
		t.Fatal(err)
	}
	add("flci_operand", ticket, signedEnvelope(ticket, 2), nonce, HandoffInitialization)
	return out
}

// A test-only transient export lets Rust verify credentials issued by actual Go code.
// Expected results/claims are written by the test, never inferred from Verify's result.
func TestInitializationInteropVectors(t *testing.T) {
	key := ed25519.NewKeyFromSeed(seed)
	pub := key.Public().(ed25519.PublicKey)
	var out strings.Builder
	fmt.Fprintf(&out, "FLCI_TEST_V1\t%x\n", pub)
	for _, v := range initializationVectors(t) {
		got, err := VerifyInitialization(pub, v.ticket)
		if (err == nil) != v.valid || (v.valid && got != v.claims) {
			t.Fatalf("ticket vector %s: %v", v.name, err)
		}
		if v.valid {
			fmt.Fprintf(&out, "ticket\t%s\t1\t%x\t%s\t%d\t%d\t%s\t%s\t%d\n", v.name, v.ticket, v.claims.Volume, v.claims.FirstEpoch, v.claims.Epoch, v.claims.Node, v.claims.Operation, v.claims.Profile)
		} else {
			fmt.Fprintf(&out, "ticket\t%s\t0\t%x\t-\t0\t0\t-\t-\t0\n", v.name, v.ticket)
		}
	}
	for _, v := range initializationHandoffVectors(t) {
		c, err := VerifyHandoff(pub, v.purpose, v.nonce, v.token, v.handoff)
		if (err == nil) != v.valid {
			t.Fatalf("handoff vector %s: %v", v.name, err)
		}
		if v.valid && (c.Volume != "pvc-0b1c" || c.FirstEpoch != 1 || c.Epoch != 7 || c.Node != "fl-b") {
			t.Fatal("wrong purpose2 claims")
		}
		fmt.Fprintf(&out, "handoff\t%s\t%t\t%x\t%x\t%x\t%d\n", v.name, v.valid, v.token, v.handoff, v.nonce, v.purpose)
	}
	if path := os.Getenv("FLAMINIO_INITIALIZATION_VECTORS"); path != "" {
		if err := os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
