package domain

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// applyTransition applies a row of the table, by its name in the vectors.
func applyTransition(h *Header, op, node string, epoch uint64) (applied, known bool) {
	switch op {
	case "attach":
		h.Attach(node)
		return true, true
	case "publish":
		h.Publish(node)
		return true, true
	case "restart":
		return h.Restart(node), true
	case "unhold":
		return h.Unhold(node), true
	case "attach_maintenance":
		return h.AttachMaintenance(node), true
	case "start_maintenance":
		return h.StartMaintenance(node), true
	case "end_maintenance":
		return h.EndMaintenance(node, epoch), true
	}
	return false, false
}

// Every row of the table over every kind of record: when it applies, and the whole header after it
// (docs/issues/17, S1-S6, S11). A record without the mark and one with a mark this version does
// not know are held.
func TestTransitions(t *testing.T) {
	const e = 9
	type after struct {
		epoch  uint64
		target string
		hold   string
	}
	client := func(node string) *after { return &after{e + 1, node, ""} }
	unheld, maintained := &after{e, "a", HoldUnheld}, &after{e + 1, "a", HoldMaintenance}
	maintainedB := &after{e + 1, "b", HoldMaintenance}
	type rows map[string]*after // nil: refused
	heldBy := func(hold string) (onA, onB rows) {
		return rows{"attach": client("a"), "publish": {e, "a", hold}, "restart": client("a"), "unhold": unheld,
				"attach_maintenance": nil, "start_maintenance": nil, "end_maintenance": nil},
			rows{"attach": client("b"), "publish": client("b"), "restart": nil, "unhold": nil,
				"attach_maintenance": nil, "start_maintenance": nil, "end_maintenance": nil}
	}
	oldA, oldB := heldBy("")
	newerA, newerB := heldBy("a-later-mark")
	for _, x := range []struct {
		name         string
		target, hold string
		held         bool
		onA, onB     rows
	}{
		{"never attached", "", "", false,
			rows{"attach": client("a"), "publish": client("a"), "restart": nil, "unhold": nil,
				"attach_maintenance": maintained, "start_maintenance": nil, "end_maintenance": nil},
			rows{"attach": client("b"), "publish": client("b"), "restart": nil, "unhold": nil,
				"attach_maintenance": maintainedB, "start_maintenance": nil, "end_maintenance": nil}},
		{"no mark", "a", "", true, oldA, oldB},
		{"unknown mark", "a", "a-later-mark", true, newerA, newerB},
		{"unheld", "a", HoldUnheld, false,
			rows{"attach": client("a"), "publish": client("a"), "restart": client("a"), "unhold": nil,
				"attach_maintenance": maintained, "start_maintenance": nil, "end_maintenance": nil},
			rows{"attach": client("b"), "publish": client("b"), "restart": nil, "unhold": nil,
				"attach_maintenance": maintainedB, "start_maintenance": nil, "end_maintenance": nil}},
		{"maintenance", "a", HoldMaintenance, false,
			rows{"attach": client("a"), "publish": client("a"), "restart": client("a"), "unhold": nil,
				"attach_maintenance": maintained, "start_maintenance": maintained, "end_maintenance": unheld},
			rows{"attach": client("b"), "publish": client("b"), "restart": nil, "unhold": nil,
				"attach_maintenance": maintainedB, "start_maintenance": nil, "end_maintenance": nil}},
	} {
		start := NewVolume(Spec{ID: "v", MinISR: 1}, nil).Header
		start.Epoch, start.FirstEpoch, start.Target, start.Hold = e, 3, x.target, x.hold
		if start.Held() != x.held || start.Maintenance() != (x.hold == HoldMaintenance) {
			t.Errorf("%s: held %v, maintenance %v", x.name, start.Held(), start.Maintenance())
		}
		for node, rows := range map[string]rows{"a": x.onA, "b": x.onB} {
			for op, to := range rows {
				want := start
				if to != nil {
					want.Epoch, want.Target, want.Hold = to.epoch, to.target, to.hold
				}
				got := start
				ok, known := applyTransition(&got, op, node, e)
				if !known || ok != (to != nil) || !reflect.DeepEqual(got, want) {
					t.Errorf("%s, %s for %s: applied %v, %+v, want %+v", x.name, op, node, ok, got, want)
				}
			}
		}
		for _, epoch := range []uint64{0, e - 1, e + 1} {
			got := start
			if got.EndMaintenance("a", epoch) || !reflect.DeepEqual(got, start) {
				t.Errorf("%s: an end at epoch %d of %d changed %+v", x.name, epoch, e, got)
			}
		}
	}
}

// A volume under private initialization stays held: its authority is bound to its epoch.
func TestUnholdWaitsForInitialization(t *testing.T) {
	for state, want := range map[UseState]bool{UseUnknown: true, UseSealedRaw: true, UseFreshFs: true,
		UseReserved: false, UseStarted: false, UseReadyFs: true} {
		h := Header{ID: "v", Epoch: 12, FirstEpoch: 10, Target: "n1", Use: initializationSnapshot(state).Use}
		if got := h.Unhold("n1"); got != want || h.Held() == want {
			t.Errorf("state %d: unhold applied %v, held %v", state, got, h.Held())
		}
	}
}

// A held record is written byte for byte as before the marks. A marked one, known or not,
// survives a round trip, and an unknown mark is held rather than damage.
func TestIdentityHeaderHold(t *testing.T) {
	const old = `{"id":"v","size_bytes":1048576,"chunk_bytes":1048576,"replicas":2,"min_isr":1,"epoch":7,` +
		`"first_epoch":7,"target":"a","identity_schema":2}`
	h, err := DecodeIdentityHeader([]byte(old))
	if err != nil || !h.Held() {
		t.Fatalf("old header: %+v, %v", h, err)
	}
	if b, err := EncodeIdentityHeader(h); err != nil || string(b) != old {
		t.Fatalf("old header written back as %s, %v", b, err)
	}
	// Every client attach over a marked record writes such a record again.
	attached := strings.Replace(old, `"epoch":7`, `"epoch":8`, 1)
	for _, op := range []string{"attach", "publish", "restart"} {
		x := h
		x.Hold = HoldMaintenance
		applyTransition(&x.Header, op, "a", 0)
		if b, err := EncodeIdentityHeader(x); err != nil || string(b) != attached {
			t.Fatalf("%s wrote %s, %v", op, b, err)
		}
	}
	for hold, held := range map[string]bool{HoldUnheld: false, HoldMaintenance: false, "a-later-mark": true} {
		marked := strings.Replace(old, `"target":"a"`, `"target":"a","hold":"`+hold+`"`, 1)
		h, err := DecodeIdentityHeader([]byte(marked))
		if err != nil || h.Hold != hold || h.Held() != held {
			t.Fatalf("%s: %+v, %v", hold, h, err)
		}
		if b, err := EncodeIdentityHeader(h); err != nil || string(b) != marked {
			t.Fatalf("%s written back as %s, %v", hold, b, err)
		}
	}
}

// The use plans that attach follow the table's client rows. PlanReserveInitialization is Attach by
// the target, PlanPrepareUse is Publish, PlanOrdinaryUse is Attach and PlanRestartUse is Restart by
// the target. What cannot be undone, a reservation or the sealing of a use, needs a held volume.
func TestUsePlansFollowTheTable(t *testing.T) {
	reserve := func(a, b UseSnapshot, node string, _ UseProfile) (UsePlan, error) {
		r := initializationInput(a)
		r.Node = node
		return PlanReserveInitialization(a, b, r)
	}
	for _, x := range []struct {
		name, op string
		states   []UseState
		plan     func(a, b UseSnapshot, node string, profile UseProfile) (UsePlan, error)
		// Refused in this state unless held.
		held map[UseState]bool
	}{
		{"ordinary", "attach", []UseState{UseUnknown, UseSealedRaw, UseReadyFs}, PlanOrdinaryUse, nil},
		{"restart", "attach", []UseState{UseUnknown, UseSealedRaw, UseReadyFs}, PlanRestartUse, map[UseState]bool{UseUnknown: true}},
		{"prepare", "publish", []UseState{UseUnknown, UseSealedRaw, UseFreshFs, UseReadyFs}, PlanPrepareUse, nil},
		{"reserve", "restart", []UseState{UseFreshFs}, reserve, map[UseState]bool{UseFreshFs: true}},
	} {
		for _, state := range x.states {
			for _, hold := range []string{"", HoldUnheld, HoldMaintenance, "a-later-mark"} {
				for _, node := range []string{"n1", "n2"} {
					s := initializationSnapshot(state)
					s.Hold = hold
					want := Header{Epoch: s.Epoch, Target: s.Target, Hold: hold}
					ok, _ := applyTransition(&want, x.op, node, 0)
					ok = ok && (s.held() || !x.held[state])
					p, err := x.plan(s, s, node, s.CreateProfile)
					if (err == nil) != ok {
						t.Errorf("%s, state %d, hold %q, %s: %v, want applied %v", x.name, state, hold, node, err, ok)
						continue
					}
					if ok && (p.After.Epoch != want.Epoch || p.After.Target != want.Target || p.After.Hold != want.Hold ||
						p.Before.Hold != hold || p.After.Epoch != s.Epoch && !p.Changed) {
						t.Errorf("%s, state %d, hold %q, %s: %+v, want %+v", x.name, state, hold, node, p, want)
					}
				}
			}
		}
	}
}

// Nothing is admitted without a new epoch on a volume that is not held.
func TestUsePlansRefuseUnheldShortcuts(t *testing.T) {
	for _, hold := range []string{HoldUnheld, HoldMaintenance} {
		s := initializationSnapshot(UseSealedRaw)
		if _, err := PlanOrdinaryAdmission(s, s, "n1", UseProfileRaw); err != nil {
			t.Fatal(err)
		}
		s.Hold = hold
		if p, err := PlanOrdinaryAdmission(s, s, "n1", UseProfileRaw); !errors.Is(err, ErrUseConflict) {
			t.Errorf("%s: admitted %+v, %v", hold, p, err)
		}
		// Unhold never leaves such a record; one is refused rather than resumed.
		for _, state := range []UseState{UseReserved, UseStarted} {
			s := initializationSnapshot(state)
			s.Hold = hold
			if p, err := PlanPrepareUse(s, s, "n1", UseProfileExt4); !errors.Is(err, ErrUseConflict) {
				t.Errorf("%s, state %d: prepared %+v, %v", hold, state, p, err)
			}
			if p, err := PlanReserveInitialization(s, s, initializationInput(s)); !errors.Is(err, ErrUseConflict) {
				t.Errorf("%s, state %d: reserved %+v, %v", hold, state, p, err)
			}
		}
		e := initializationSnapshot(UseSealedRaw)
		if _, err := PlanOrdinaryUse(s, e, "n1", UseProfileRaw); !errors.Is(err, ErrUseChanged) {
			t.Errorf("%s: a mark that changed since the read: %v", hold, err)
		}
	}
}
