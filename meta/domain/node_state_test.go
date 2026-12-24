package domain

import (
	"errors"
	"math"
	"strings"
	"testing"
)

const clockNonce = "0123456789abcdef0123456789abcdef"

func TestNodeStateTransitions(t *testing.T) {
	const now, credit = 2000, 700_000_000
	on := RebuildPolicy{Schema: 1, WaitSeconds: 600, Enabled: true}
	off := on
	off.Enabled = false
	never := AbsentNodeState()
	active := NodeStateRecord{Schema: 1, State: NodeActive, SinceUnixMs: 1, Reason: "r", Actor: "a", EverHeartbeat: true}
	missing := NodeStateRecord{Schema: 1, State: NodeMissing, SinceUnixMs: 1, Reason: "r", Actor: "a", EverHeartbeat: true, MissingCreditStartUs: 100_000_000}
	failed := NodeStateRecord{Schema: 1, State: NodeFailed, SinceUnixMs: 1, Reason: "r", Actor: "a", EverHeartbeat: true}
	neverFailed := failed
	neverFailed.EverHeartbeat = false
	to := func(state, reason string, ever bool, start uint64) NodeStateRecord {
		return NodeStateRecord{Schema: 1, State: state, SinceUnixMs: now, Reason: reason, Actor: "me", EverHeartbeat: ever, MissingCreditStartUs: start}
	}

	heartbeat := func(r NodeStateRecord) (NodeStateRecord, bool) { return r.Heartbeat(now, "me") }
	miss := func(r NodeStateRecord) (NodeStateRecord, bool) { return r.Miss(now, credit, "me") }
	timeOut := func(p RebuildPolicy, credit uint64) func(NodeStateRecord) (NodeStateRecord, bool) {
		return func(r NodeStateRecord) (NodeStateRecord, bool) { return r.TimeOut(now, p, credit, "me") }
	}
	fail := func(r NodeStateRecord) (NodeStateRecord, bool) { return r.Fail(now, "why", "me") }
	admit := func(alive bool) func(NodeStateRecord) (NodeStateRecord, bool) {
		return func(r NodeStateRecord) (NodeStateRecord, bool) { return r.Admit(now, alive, credit, "why", "me") }
	}
	same := NodeStateRecord{}
	for name, x := range map[string]struct {
		from NodeStateRecord
		do   func(NodeStateRecord) (NodeStateRecord, bool)
		want NodeStateRecord // same: unchanged
	}{
		"first heartbeat":              {never, heartbeat, to(NodeActive, "first heartbeat", true, 0)},
		"heartbeat, active":            {active, heartbeat, same},
		"heartbeat, missing":           {missing, heartbeat, to(NodeActive, "heartbeat resumed", true, 0)},
		"heartbeat, failed":            {failed, heartbeat, same},
		"heartbeat, failed unseen":     {neverFailed, heartbeat, same},
		"miss, active":                 {active, miss, to(NodeMissing, "liveness lapsed", true, credit)},
		"miss, never alive":            {never, miss, same},
		"miss, missing":                {missing, miss, same},
		"miss, failed":                 {failed, miss, same},
		"time out at the wait":         {missing, timeOut(on, credit), to(NodeFailed, "missing longer than 600 s", true, 0)},
		"time out just before":         {missing, timeOut(on, credit-1), same},
		"time out, policy off":         {missing, timeOut(off, credit), same},
		"time out, credit below start": {missing, timeOut(on, 0), same},
		"time out, active":             {active, timeOut(on, math.MaxUint64), same},
		"time out, failed":             {failed, timeOut(on, math.MaxUint64), same},
		"fail, never alive":            {never, fail, to(NodeFailed, "why", false, 0)},
		"fail, active":                 {active, fail, to(NodeFailed, "why", true, 0)},
		"fail, missing":                {missing, fail, to(NodeFailed, "why", true, 0)},
		"fail, failed":                 {failed, fail, same},
		"admit, alive":                 {failed, admit(true), to(NodeActive, "why", true, 0)},
		"admit, not alive":             {failed, admit(false), to(NodeMissing, "why", true, credit)},
		"admit, unseen but alive":      {neverFailed, admit(true), to(NodeActive, "why", true, 0)},
		"admit, unseen, not alive":     {neverFailed, admit(false), to(NodeMissing, "why", false, credit)},
		"admit, active":                {active, admit(false), same},
		"admit, missing":               {missing, admit(false), same},
	} {
		want, changes := x.want, x.want != same
		if !changes {
			want = x.from
		}
		got, changed := x.do(x.from)
		if got != want || changed != changes {
			t.Errorf("%s: %+v, %v, want %+v, %v", name, got, changed, want, changes)
		}
		b, err := EncodeNodeState(got)
		if err != nil {
			t.Errorf("%s: encode: %v", name, err)
			continue
		}
		if back, err := DecodeNodeState(b); err != nil || back != got {
			t.Errorf("%s: decoded %+v, %v", name, back, err)
		}
	}
}

func TestNodeStateRecordIsStrict(t *testing.T) {
	const good = `{"schema":1,"state":"missing","since_unix_ms":5,"reason":"r","actor":"a","ever_heartbeat":true,"missing_credit_start_us":7}`
	want := NodeStateRecord{Schema: 1, State: NodeMissing, SinceUnixMs: 5, Reason: "r", Actor: "a", EverHeartbeat: true, MissingCreditStartUs: 7}
	if r, err := DecodeNodeState([]byte(good)); err != nil || r != want {
		t.Fatalf("%+v %v", r, err)
	}
	if b, err := EncodeNodeState(want); err != nil || string(b) != good {
		t.Fatalf("stored as %s, %v", b, err)
	}
	for name, x := range map[string][2]string{
		"unknown version":        {`"schema":1`, `"schema":2`},
		"no version":             {`"schema":1,`, ``},
		"unknown state":          {`"missing"`, `"gone"`},
		"empty state":            {`"missing"`, `""`},
		"upper case":             {`"missing"`, `"Missing"`},
		"unknown field":          {`"schema":1`, `"schema":1,"x":1`},
		"duplicate field":        {`"schema":1`, `"schema":1,"schema":1`},
		"missing field":          {`"ever_heartbeat":true,`, ``},
		"null field":             {`"reason":"r"`, `"reason":null`},
		"negative time":          {`"since_unix_ms":5`, `"since_unix_ms":-5`},
		"negative credit":        {`_us":7`, `_us":-7`},
		"credit overflow":        {`_us":7`, `_us":18446744073709551616`},
		"a wait without missing": {`"missing"`, `"failed"`},
		"long reason":            {`"r"`, `"` + strings.Repeat("r", 257) + `"`},
		"invalid UTF-8":          {`"r"`, "\"\xff\""},
		"trailing data":          {`_us":7}`, `_us":7}{}`},
		"oversized":              {`{`, `{` + strings.Repeat(" ", MaxNodeStateRecordBytes)},
	} {
		bad := strings.Replace(good, x[0], x[1], 1)
		if bad == good {
			t.Fatalf("%s: nothing replaced", name)
		}
		if r, err := DecodeNodeState([]byte(bad)); err == nil || r != (NodeStateRecord{}) {
			t.Errorf("%s: %+v, %v", name, r, err)
		}
	}
	for _, b := range []string{"", "1", "null", "{}"} {
		if _, err := DecodeNodeState([]byte(b)); err == nil {
			t.Errorf("decoded %q", b)
		}
	}
}

func TestNodeStateTextBounds(t *testing.T) {
	for name, x := range map[string]struct {
		reason string
		ok     bool
	}{
		"empty":            {"", true},
		"at the bound":     {strings.Repeat("r", 256), true},
		"over":             {strings.Repeat("r", 257), false},
		"over in bytes":    {strings.Repeat("é", 129), false},
		"a cut character":  {"\xc3", false},
		"escaped in JSON":  {strings.Repeat("<", 256), true},
		"printable":        {"disk 3: é 漢 “✓”", true},
		"a new line":       {"a\nb", false},
		"a tab":            {"a\tb", false},
		"an escape":        {"\x1b[31m", false},
		"C1 control":       {"a\u009b31m", false},
		"text direction":   {"a\u202eb", false},
		"line separator":   {"a\u2028b", false},
		"another space":    {"a\u00a0b", false},
		"not a UTF-8 byte": {"a\xffb", false},
	} {
		if err := CheckStateReason(x.reason); (err == nil) != x.ok || err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
		r, _ := AbsentNodeState().Fail(1, x.reason, strings.Repeat("<", MaxStateActorBytes))
		b, err := EncodeNodeState(r)
		if (err == nil) != x.ok {
			t.Errorf("%s: encode: %v", name, err)
		}
		if err == nil {
			if back, err := DecodeNodeState(b); err != nil || back != r {
				t.Errorf("%s: decode: %v", name, err)
			}
		}
	}
	r, _ := AbsentNodeState().Fail(1, "", strings.Repeat("a", MaxStateActorBytes+1))
	if _, err := EncodeNodeState(r); !errors.Is(err, ErrInvalid) {
		t.Errorf("long actor: %v", err)
	}
	r, _ = AbsentNodeState().Fail(1, "", "rebuild/a\u202eb")
	if _, err := EncodeNodeState(r); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "actor has a character that is not printable, U+202E") {
		t.Errorf("actor: %v", err)
	}
	// One that is stored already stays readable.
	const stored = `{"schema":1,"state":"failed","since_unix_ms":5,"reason":"x\u009b\n","actor":"a\u202e","ever_heartbeat":true,"missing_credit_start_us":0}`
	if r, err := DecodeNodeState([]byte(stored)); err != nil || r.Reason != "x\u009b\n" || r.Actor != "a\u202e" {
		t.Errorf("stored: %+v, %v", r, err)
	}
}

func TestRebuildPolicyRecord(t *testing.T) {
	if p := DefaultRebuildPolicy(); p.WaitSeconds != 600 || p.Enabled {
		t.Fatalf("default %+v", p)
	}
	for wait, ok := range map[uint32]bool{0: false, 1: true, 600: true, 86400: true, 86401: false, math.MaxUint32: false} {
		p := RebuildPolicy{Schema: 1, WaitSeconds: wait, Enabled: true}
		b, err := EncodeRebuildPolicy(p)
		if (err == nil) != ok || err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("wait %d: %v", wait, err)
		}
		if ok {
			if back, err := DecodeRebuildPolicy(b); err != nil || back != p {
				t.Errorf("wait %d: decoded %+v, %v", wait, back, err)
			}
		}
	}
	for _, b := range []string{
		``, `{}`, `{"schema":1,"wait_seconds":600}`, `{"schema":2,"wait_seconds":600,"enabled":true}`,
		`{"schema":1,"wait_seconds":0,"enabled":true}`, `{"schema":1,"wait_seconds":86401,"enabled":false}`,
		`{"schema":1,"wait_seconds":600,"enabled":true,"x":1}`,
	} {
		if p, err := DecodeRebuildPolicy([]byte(b)); err == nil {
			t.Errorf("decoded %s as %+v", b, p)
		}
	}
}

func TestRebuildClockRecord(t *testing.T) {
	first := NewRebuildClock(clockNonce)
	if first.CreditedUs != 0 || first.Sequence != 0 {
		t.Fatalf("first clock %+v", first)
	}
	other := strings.Repeat("a", 32)
	stored := RebuildClock{Schema: 1, CreditedUs: 100, Sequence: 4, Nonce: clockNonce}
	for name, x := range map[string]struct {
		from         RebuildClock
		base, earned uint64
		nonce        string
		want         uint64
		err          error
	}{
		"first write":       {first, 0, 5, clockNonce, 5, nil},
		"sets, never adds":  {stored, 90, 20, clockNonce, 110, nil},
		"another owner":     {stored, 100, 0, other, 100, nil},
		"at the limit":      {stored, math.MaxUint64 - 1, 1, clockNonce, math.MaxUint64, nil},
		"credit overflow":   {stored, math.MaxUint64, 1, clockNonce, 0, ErrOverflow},
		"sequence overflow": {RebuildClock{Schema: 1, Sequence: math.MaxUint64, Nonce: clockNonce}, 0, 1, clockNonce, 0, ErrOverflow},
		"backwards":         {stored, 90, 9, clockNonce, 0, ErrInvalid},
		"bad nonce":         {stored, 100, 1, "x", 0, ErrInvalid},
	} {
		got, err := x.from.Next(x.base, x.earned, x.nonce)
		if !errors.Is(err, x.err) {
			t.Errorf("%s: %v, want %v", name, err, x.err)
		}
		if x.err != nil {
			continue
		}
		if want := (RebuildClock{Schema: 1, CreditedUs: x.want, Sequence: x.from.Sequence + 1, Nonce: x.nonce}); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
		b, err := EncodeRebuildClock(got)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := DecodeRebuildClock(b); err != nil || back != got {
			t.Errorf("%s: decoded %+v, %v", name, back, err)
		}
	}
	const good = `{"schema":1,"credited_us":1,"sequence":2,"nonce":"` + clockNonce + `"}`
	if _, err := DecodeRebuildClock([]byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string][2]string{
		"unknown version": {`"schema":1`, `"schema":2`},
		"overflow":        {`_us":1`, `_us":18446744073709551616`},
		"nonce":           {clockNonce, "0"},
		"missing field":   {`"sequence":2,`, ``},
	} {
		if c, err := DecodeRebuildClock([]byte(strings.Replace(good, x[0], x[1], 1))); err == nil {
			t.Errorf("%s: %+v", name, c)
		}
	}
}
