package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
)

func checkRecordBound(b []byte, max int, what string) error {
	if len(b) > max {
		return fmt.Errorf("%s: data loss: exceeds %d bytes", what, max)
	}
	return nil
}

func decodeStrict(b []byte, max int, what string, allowed, required []string, dst any) (map[string]json.RawMessage, error) {
	if err := checkRecordBound(b, max, what); err != nil {
		return nil, err
	}
	fields, err := strictObject(b, allowed, required)
	if err != nil {
		return nil, fmt.Errorf("%s: data loss: %w", what, err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return nil, fmt.Errorf("%s: data loss: %w", what, err)
	}
	return fields, nil
}

func marshalBound(v any, max int, what string) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, what)
	}
	if len(b) > max {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalid, what, max)
	}
	return b, nil
}

func keyBound(key, what string) error {
	if key == "" || len(key) > MaxIdentityKeyBytes {
		return fmt.Errorf("%w: %s key", ErrInvalid, what)
	}
	return nil
}

// EncodeStoreLifetime writes the schema1 lifetime record.
func EncodeStoreLifetime(l StoreLifetime) ([]byte, error) {
	if err := l.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return marshalBound(l, MaxLifetimeRecordBytes, "store lifetime")
}

// DecodeStoreLifetime strictly reads a persisted lifetime.
func DecodeStoreLifetime(b []byte) (StoreLifetime, error) {
	var l StoreLifetime
	if _, err := decodeStrict(b, MaxLifetimeRecordBytes, "store lifetime",
		[]string{"schema", "generation", "last_uuid"},
		[]string{"schema", "generation", "last_uuid"}, &l); err != nil {
		return StoreLifetime{}, err
	}
	if err := l.Validate(); err != nil {
		return StoreLifetime{}, err
	}
	return l, nil
}

// EncodeReplicaGate writes the schema1 gate counter.
func EncodeReplicaGate(g ReplicaGate) ([]byte, error) {
	if err := g.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return marshalBound(g, MaxGateRecordBytes, "replica gate")
}

// DecodeReplicaGate strictly reads a persisted gate.
func DecodeReplicaGate(b []byte) (ReplicaGate, error) {
	var g ReplicaGate
	if _, err := decodeStrict(b, MaxGateRecordBytes, "replica gate",
		[]string{"schema", "generation"},
		[]string{"schema", "generation"}, &g); err != nil {
		return ReplicaGate{}, err
	}
	if err := g.Validate(); err != nil {
		return ReplicaGate{}, err
	}
	return g, nil
}

// EncodeIdentityMode writes the schema1 identity barrier.
func EncodeIdentityMode(m IdentityMode) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return marshalBound(m, MaxModeRecordBytes, "identity mode")
}

// DecodeIdentityMode strictly reads the identity barrier. operation may be JSON null
// in LEGACY and ACTIVE, as migration.md requires.
func DecodeIdentityMode(b []byte) (IdentityMode, error) {
	if err := checkRecordBound(b, MaxModeRecordBytes, "identity mode"); err != nil {
		return IdentityMode{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return IdentityMode{}, fmt.Errorf("identity mode: data loss: %w", err)
	}
	for _, name := range []string{"schema", "mode", "operation", "generation"} {
		if _, ok := raw[name]; !ok {
			return IdentityMode{}, fmt.Errorf("identity mode: data loss: missing field %s", name)
		}
	}
	if len(raw) != 4 {
		return IdentityMode{}, fmt.Errorf("identity mode: data loss: unknown field")
	}
	var m IdentityMode
	if err := json.Unmarshal(b, &m); err != nil {
		return IdentityMode{}, fmt.Errorf("identity mode: data loss: %w", err)
	}
	if err := m.Validate(); err != nil {
		return IdentityMode{}, err
	}
	return m, nil
}

func nonemptyRaw(fields map[string]json.RawMessage, name string) bool {
	raw, ok := fields[name]
	if !ok {
		return false
	}
	trim := bytes.TrimSpace(raw)
	return !bytes.Equal(trim, []byte("null")) && !bytes.Equal(trim, []byte(`""`)) &&
		!bytes.Equal(trim, []byte("[]")) && !bytes.Equal(trim, []byte("{}"))
}
