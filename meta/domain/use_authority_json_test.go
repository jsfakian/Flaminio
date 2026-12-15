package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func authorityJSONFixtures() []UseAuthority {
	return []UseAuthority{
		{Schema: 1}, {Schema: 1, Profile: UseProfileRaw, State: UseSealedRaw},
		{Schema: 1, Profile: UseProfileExt4, State: UseFreshFs},
		{Schema: 1, Profile: UseProfileExt4, State: UseReadyFs},
		{Schema: 1, Profile: UseProfileExt4, State: UseReserved, Operation: initOperation, Node: strings.Repeat("n", 128), Epoch: ^uint64(0), TargetNonce: bytes.Repeat([]byte{255}, 32)},
		{Schema: 1, Profile: UseProfileExt4, State: UseStarted, Operation: initOperation, Node: "n", Epoch: ^uint64(0), TargetNonce: bytes.Repeat([]byte{7}, 32)},
		{Schema: 1, Profile: UseProfileExt4, State: UseReadyFs, Operation: initOperation, Node: "n", Epoch: ^uint64(0) - 1, TargetNonce: bytes.Repeat([]byte{7}, 32)},
	}
}

func TestDecodeUseAuthorityStrict(t *testing.T) {
	for i, u := range authorityJSONFixtures() {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			b, err := json.Marshal(u)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeUseAuthority(b, 10, ^uint64(0))
			if err != nil || !reflect.DeepEqual(got, u) {
				t.Fatalf("roundtrip: %+v %v", got, err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(b, &fields); err != nil || len(fields) != 7 {
				t.Fatalf("fields: %s %v", b, err)
			}
			if len(u.TargetNonce) == 0 && string(fields["target_nonce"]) != `""` {
				t.Fatalf("empty nonce: %s", b)
			}
			for name := range fields {
				copy := make(map[string]json.RawMessage)
				for k, v := range fields {
					copy[k] = v
				}
				delete(copy, name)
				missing, _ := json.Marshal(copy)
				if _, err := DecodeUseAuthority(missing, 10, ^uint64(0)); err == nil {
					t.Fatalf("missing %s accepted", name)
				}
			}
		})
	}
	base := []byte(`{"schema":1,"profile":0,"state":0,"op":"","node":"","epoch":0,"target_nonce":""}`)
	for _, bad := range []string{"", "null", "[]", "{}", string(base) + "{}", strings.Replace(string(base), `"schema":1`, `"Schema":1`, 1), strings.Replace(string(base), `"state":0`, `"state":0,"state":0`, 1), strings.Replace(string(base), `"state":0`, `"ſtate":0`, 1)} {
		if _, err := DecodeUseAuthority([]byte(bad), 10, 20); err == nil {
			t.Fatalf("malformed accepted: %s", bad)
		}
	}
	for _, field := range []string{"schema", "profile", "state", "op", "node", "epoch", "target_nonce"} {
		for _, value := range []string{"null", "[]", "{}", "true", "-1", "256", "2147483647", "1.5", `"invalid"`} {
			var m map[string]json.RawMessage
			_ = json.Unmarshal(base, &m)
			m[field] = json.RawMessage(value)
			bad, _ := json.Marshal(m)
			if _, err := DecodeUseAuthority(bad, 10, 20); err == nil {
				t.Fatalf("%s=%s accepted", field, value)
			}
		}
	}
	for _, bad := range []UseAuthority{
		{Schema: 2}, {Schema: 1, State: UseFreshFs}, {Schema: 1, Profile: UseProfileRaw, State: UseReadyFs},
		{Schema: 1, Operation: initOperation}, {Schema: 1, Profile: UseProfileExt4, State: UseReserved},
		{Schema: 1, Profile: UseProfileExt4, State: UseReadyFs, Operation: initOperation},
	} {
		b, _ := json.Marshal(bad)
		if _, err := DecodeUseAuthority(b, 10, 20); err == nil {
			t.Fatalf("history accepted: %s", b)
		}
	}
	for _, n := range []int{1024, 1025} {
		b := append(bytes.Clone(base), bytes.Repeat([]byte(" "), n-len(base))...)
		_, err := DecodeUseAuthority(b, 10, 20)
		if (err == nil) != (n == 1024) {
			t.Fatalf("bound %d: %v", n, err)
		}
	}
}

func TestCreateProfileDecodeCompatibility(t *testing.T) {
	old := `{"size_bytes":1048576,"chunk_bytes":1048576,"replicas":1,"min_isr":1,"failure_domain":0,"failure_domain_policy":0}`
	c, err := DecodeCreateSpec([]byte(old))
	if err != nil || c.UseProfile != UseProfileUnknown {
		t.Fatalf("old: %+v %v", c, err)
	}
	b, _ := json.Marshal(c)
	if !bytes.Contains(b, []byte(`"use_profile":0`)) {
		t.Fatalf("zero omitted: %s", b)
	}
	for _, extra := range []string{`"use_profile":null`, `"use_profile":256`, `"use_profile":-1`, `"use_profile":3`, `"use_profile":"2"`, `"Use_Profile":0`, `"use_profile":0,"use_profile":0`} {
		if _, err := DecodeCreateSpec([]byte(strings.TrimSuffix(old, "}") + "," + extra + "}")); err == nil {
			t.Fatalf("bad profile accepted: %s", extra)
		}
	}
}

func FuzzDecodeUseAuthority(f *testing.F) {
	for _, u := range authorityJSONFixtures() {
		b, _ := json.Marshal(u)
		f.Add(b)
	}
	for _, b := range [][]byte{nil, []byte("null"), []byte("{"), bytes.Repeat([]byte(" "), 1025), []byte(`{"schema":1,"schema":1}`)} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		u, err := DecodeUseAuthority(b, 10, ^uint64(0))
		if err != nil {
			return
		}
		if len(b) > 1024 || u.Validate(10, ^uint64(0)) != nil {
			t.Fatal("accepted invalid authority")
		}
		canonical, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		v, err := DecodeUseAuthority(canonical, 10, ^uint64(0))
		if err != nil || !reflect.DeepEqual(u, v) {
			t.Fatalf("unstable: %+v %+v %v", u, v, err)
		}
	})
}
