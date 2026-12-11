package domain

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
)

// MarshalJSON stores all authority fields, with a canonical string nonce even when empty.
// Credentials are never part of this durable record.
func (u UseAuthority) MarshalJSON() ([]byte, error) {
	type authority UseAuthority
	return json.Marshal(struct {
		authority
		Nonce string `json:"target_nonce"`
	}{authority(u), base64.StdEncoding.EncodeToString(u.TargetNonce)})
}

// DecodeUseAuthority rejects ambiguous, partial or oversized persisted authority. Missing
// entire authority is handled by the header decoder, never by this present-record boundary.
func DecodeUseAuthority(b []byte, firstEpoch, currentEpoch uint64) (UseAuthority, error) {
	if len(b) > MaxUseAuthorityBytes {
		return UseAuthority{}, fmt.Errorf("use authority exceeds %d bytes", MaxUseAuthorityBytes)
	}
	names := []string{"schema", "profile", "state", "op", "node", "epoch", "target_nonce"}
	fields, err := strictObject(b, names, names)
	if err != nil {
		return UseAuthority{}, fmt.Errorf("use authority: %w", err)
	}
	var u UseAuthority
	if err := json.Unmarshal(b, &u); err != nil {
		return UseAuthority{}, fmt.Errorf("use authority: %w", err)
	}
	var nonce string
	if err := json.Unmarshal(fields["target_nonce"], &nonce); err != nil {
		return UseAuthority{}, fmt.Errorf("use authority nonce: %w", err)
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(nonce)
	if err != nil || base64.StdEncoding.EncodeToString(decoded) != nonce {
		return UseAuthority{}, fmt.Errorf("use authority nonce is not canonical base64")
	}
	if len(decoded) == 0 {
		decoded = nil
	}
	u.TargetNonce = decoded
	if err := u.Validate(firstEpoch, currentEpoch); err != nil {
		return UseAuthority{}, err
	}
	return u, nil
}

// strictObject reads canonical field names exactly once, refusing nulls and trailing JSON.
// Optional additive fields can be absent, but their present representation is always strict.
func strictObject(b []byte, allowed, required []string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("expected object")
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("object field: %w", err)
		}
		name, ok := token.(string)
		if !ok || !slices.Contains(allowed, name) {
			return nil, fmt.Errorf("unknown field %q", name)
		}
		if _, present := fields[name]; present {
			return nil, fmt.Errorf("duplicate field %q", name)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, fmt.Errorf("field %s: %w", name, err)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, fmt.Errorf("null field %s", name)
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, fmt.Errorf("object end: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("trailing JSON")
	}
	for _, name := range required {
		if _, present := fields[name]; !present {
			return nil, fmt.Errorf("missing field %s", name)
		}
	}
	return fields, nil
}
