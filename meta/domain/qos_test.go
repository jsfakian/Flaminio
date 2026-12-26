package domain

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

// The rule of docs/issues/75/units.md; the data plane's check has the same table.
func TestQoSValidate(t *testing.T) {
	const mib = 1 << 20
	for _, x := range []struct {
		q       QoS
		limited bool
		rule    string
	}{
		{QoS{}, false, ""},
		{QoS{IOPS: 1}, true, ""},
		{QoS{IOPS: 1, BurstIOPS: 1}, true, ""},
		{QoS{BytesPerSecond: mib}, true, ""},
		{QoS{BytesPerSecond: mib, BurstBytes: mib}, true, ""},
		{QoS{math.MaxUint64, math.MaxUint64, math.MaxUint64, math.MaxUint64}, true, ""},
		{QoS{BurstIOPS: 1}, false, "burst_iops needs iops"},
		{QoS{BytesPerSecond: mib, BurstIOPS: 1}, true, "burst_iops needs iops"},
		{QoS{BurstBytes: mib}, false, "burst_bytes needs bytes_per_second"},
		{QoS{IOPS: 1, BurstBytes: mib}, true, "burst_bytes needs bytes_per_second"},
		{QoS{BytesPerSecond: 1}, true, "bytes_per_second must be 0 or at least 1048576"},
		{QoS{BytesPerSecond: mib - 1}, true, "bytes_per_second must be 0 or at least 1048576"},
		{QoS{BytesPerSecond: mib, BurstBytes: 1}, true, "burst_bytes must be 0 or at least 1048576"},
		{QoS{BytesPerSecond: mib, BurstBytes: mib - 1}, true, "burst_bytes must be 0 or at least 1048576"},
		// The first rule that fails is the text.
		{QoS{BurstIOPS: 1, BurstBytes: 1}, false, "burst_iops needs iops"},
		{QoS{BurstBytes: 1}, false, "burst_bytes needs bytes_per_second"},
		{QoS{BytesPerSecond: 1, BurstBytes: 1}, true, "bytes_per_second must be 0 or at least 1048576"},
	} {
		if x.q.Limited() != x.limited {
			t.Errorf("%+v: limited %v", x.q, !x.limited)
		}
		err := x.q.Validate()
		if x.rule == "" {
			if err != nil {
				t.Errorf("%+v: %v", x.q, err)
			}
		} else if !errors.Is(err, ErrInvalid) || !strings.HasSuffix(err.Error(), ": qos: "+x.rule) {
			t.Errorf("%+v: %v, want %q", x.q, err, x.rule)
		}
	}
}

func TestCreateSpecQoS(t *testing.T) {
	const mib = 1 << 20
	spec := Spec{ID: "v", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1}
	const unlimited = `{"size_bytes":1048576,"chunk_bytes":1048576,"replicas":1,"min_isr":1,"failure_domain":0,"failure_domain_policy":0,"use_profile":0}`
	plain := CreateSpecFrom(spec)
	if b, err := json.Marshal(plain); err != nil || string(b) != unlimited {
		t.Fatalf("an unlimited spec changed: %s %v", b, err)
	}

	spec.QoS = QoS{IOPS: 1, BytesPerSecond: 2 * mib, BurstIOPS: 3, BurstBytes: 4 * mib}
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	c := CreateSpecFrom(spec)
	if c.Equal(plain) || !c.ScalarEqual(plain) {
		t.Fatal("the policy must be in Equal, and not in ScalarEqual")
	}
	with := func(qos string) string { return strings.TrimSuffix(unlimited, "}") + `,"qos":` + qos + "}" }
	b, err := json.Marshal(c)
	if want := with(`{"iops":1,"bytes_per_second":2097152,"burst_iops":3,"burst_bytes":4194304}`); err != nil || string(b) != want {
		t.Fatalf("encoded %s %v, want %s", b, err, want)
	}
	if got, err := DecodeCreateSpec(b); err != nil || got != c {
		t.Fatalf("decoded %+v %v, want %+v", got, err, c)
	}

	spec.QoS = QoS{BurstIOPS: 1}
	if err := spec.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid policy: %v", err)
	}
	for _, qos := range []string{
		`{"iops":1,"weight":1}`, `{"IOPS":1}`, `{"iops":1,"iops":1}`, `{"iops":null}`, `{"iops":-1}`,
		`{"iops":1,"burst_bytes":1048576}`, `{"bytes_per_second":1}`,
		`{}`, `{"iops":0}`, `null`, `1`,
	} {
		if _, err := DecodeCreateSpec([]byte(with(qos))); err == nil {
			t.Errorf("accepted qos %s", qos)
		}
	}
}
