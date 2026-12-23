package domain

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

const initOperation = "12345678-1234-4234-8234-123456789abc"

type initSnapshotDTO struct {
	Volume        string        `json:"volume"`
	CreateProfile UseProfile    `json:"create_profile"`
	FirstEpoch    uint64        `json:"first_epoch"`
	Epoch         uint64        `json:"epoch"`
	Target        string        `json:"target"`
	Unheld        bool          `json:"unheld"`
	Revision      int64         `json:"revision"`
	Creating      bool          `json:"creating"`
	Deleting      bool          `json:"deleting"`
	Tombstoned    bool          `json:"tombstoned"`
	Authority     *UseAuthority `json:"authority"`
}

// marked is the snapshot, with the given mark if no client holds the volume.
func (s initSnapshotDTO) marked(hold string) UseSnapshot {
	out := s.snapshot()
	if s.Unheld {
		out.Hold = hold
	}
	return out
}

func (s initSnapshotDTO) snapshot() UseSnapshot {
	return UseSnapshot{Volume: s.Volume, CreateProfile: s.CreateProfile, FirstEpoch: s.FirstEpoch, Epoch: s.Epoch, Target: s.Target, Revision: s.Revision, Creating: s.Creating, Deleting: s.Deleting, Tombstoned: s.Tombstoned, Use: s.Authority}
}

type initRequestDTO struct {
	Volume        string `json:"volume"`
	FirstEpoch    uint64 `json:"first_epoch"`
	Operation     string `json:"operation"`
	Node          string `json:"node"`
	ExpectedEpoch uint64 `json:"expected_epoch"`
	TargetNonce   []byte `json:"target_nonce"`
}

func (r initRequestDTO) input() InitializationInput {
	return InitializationInput(r)
}

type initVector struct {
	Name       string          `json:"name"`
	Family     string          `json:"family"`
	Op         string          `json:"op"`
	Before     initSnapshotDTO `json:"before"`
	Expected   initSnapshotDTO `json:"expected"`
	Node       string          `json:"node"`
	Profile    UseProfile      `json:"profile"`
	Request    initRequestDTO  `json:"request"`
	OK         bool            `json:"ok"`
	Changed    bool            `json:"changed"`
	Permission UsePermission   `json:"permission"`
	After      initSnapshotDTO `json:"after"`
}

func TestInitializationSharedVectors(t *testing.T) {
	f, err := os.Open("../testdata/initialization-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var file struct {
		Version int `json:"version"`
		Initial []struct {
			Profile UseProfile   `json:"profile"`
			Origin  UseOrigin    `json:"origin"`
			After   UseAuthority `json:"after"`
		} `json:"initial"`
		Cases []initVector `json:"cases"`
	}
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err = d.Decode(&file); err != nil {
		t.Fatal(err)
	}
	if err = d.Decode(new(any)); err != io.EOF {
		t.Fatalf("trailing fixture data: %v", err)
	}
	if file.Version != 1 || len(file.Initial) != 15 {
		t.Fatalf("initial fixture coverage: version%d, cases%d", file.Version, len(file.Initial))
	}
	for _, c := range file.Initial {
		u, err := InitialUse(c.Profile, c.Origin)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(u, c.After) { // empty arrays and nil carry no history
			if u.Schema != c.After.Schema || u.Profile != c.After.Profile || u.State != c.After.State || u.Operation != c.After.Operation || u.Node != c.After.Node || u.Epoch != c.After.Epoch || len(c.After.TargetNonce) != 0 {
				t.Fatalf("origin%d/profile%d: %+v != %+v", c.Origin, c.Profile, u, c.After)
			}
		}
		wantProfile := UseProfileUnknown
		if c.Origin == UseNewEmptyVolume {
			wantProfile = c.Profile
		}
		wantState := UseUnknown
		if wantProfile == UseProfileRaw {
			wantState = UseSealedRaw
		}
		if wantProfile == UseProfileExt4 {
			wantState = UseFreshFs
		}
		if u.Profile != wantProfile || u.State != wantState {
			t.Fatalf("independent initial table: %+v", u)
		}
	}
	families := map[string]int{}
	type replay struct {
		initVector
		mark string
	}
	var replays []replay
	for _, c := range file.Cases {
		families[c.Family]++
		if !c.Before.Unheld {
			replays = append(replays, replay{c, ""})
			continue
		}
		// Neither mark is a client's hold, so each case holds for both.
		for _, mark := range []string{HoldUnheld, HoldMaintenance} {
			replays = append(replays, replay{c, mark})
		}
	}
	for _, r := range replays {
		c, mark := r.initVector, r.mark
		t.Run(c.Name+mark, func(t *testing.T) {
			assertHoldVector(t, c)
			assertNonfreshAndPrepareVector(t, c)
			if c.Family == "mode" {
				state := c.Before.Authority.State
				requested := c.Profile
				if requested == UseProfileUnknown {
					requested = UseProfileRaw
				}
				want := state == UseUnknown || (state == UseSealedRaw && requested == UseProfileRaw) || (state == UseReadyFs && requested == UseProfileExt4) || (c.Op == "prepare" && c.Profile == UseProfileExt4 && (state == UseFreshFs || state == UseReserved || state == UseStarted))
				if c.OK != want {
					t.Fatal("fixture disagrees with independent mode table")
				}
			}
			s, e, r := c.Before.marked(mark), c.Expected.marked(mark), c.Request.input()
			after := c.After.marked(mark)
			saved := cloneUseSnapshot(s)
			var p UsePlan
			var err error
			switch c.Op {
			case "ordinary":
				p, err = PlanOrdinaryUse(s, e, c.Node, c.Profile)
			case "restart":
				p, err = PlanRestartUse(s, e, c.Node, c.Profile)
			case "unhold", "attach_maintenance":
				// The header's own transitions, which have no plan.
				h := Header{Epoch: s.Epoch, Target: s.Target, Hold: s.Hold, Use: s.Use}
				change, want := h.Unhold, HoldUnheld
				if c.Op == "attach_maintenance" {
					change, want = h.AttachMaintenance, HoldMaintenance
				}
				if !change(c.Node) {
					err = ErrUseConflict
					break
				}
				p = UsePlan{Before: s, After: s, Changed: true}
				p.After.Epoch, p.After.Target, p.After.Hold = h.Epoch, h.Target, h.Hold
				after = c.After.marked(want)
			case "ordinary_admission":
				p, err = PlanOrdinaryAdmission(s, e, c.Node, c.Profile)
			case "prepare":
				p, err = PlanPrepareUse(s, e, c.Node, c.Profile)
			case "reserve":
				p, err = PlanReserveInitialization(s, e, r)
			case "get":
				p, err = PlanGetInitialization(s, e, r)
			case "start":
				p, err = PlanStartInitialization(s, e, r)
			case "finish":
				p, err = PlanFinishInitialization(s, e, r)
			default:
				t.Fatalf("unknown op %q", c.Op)
			}
			if !reflect.DeepEqual(s, saved) {
				t.Fatal("planner mutated its input")
			}
			if (err == nil) != c.OK {
				t.Fatalf("ok=%v want%v: %v", err == nil, c.OK, err)
			}
			if c.Family == "ordinary_admission" {
				state := s.Use.State
				mode := c.Profile
				if mode == UseProfileUnknown {
					mode = UseProfileRaw
				}
				want := c.Node == s.Target && (state == UseUnknown || state == UseSealedRaw && mode == UseProfileRaw || state == UseReadyFs && mode == UseProfileExt4)
				if c.OK != want || c.Permission != UseNoPermission || c.After.Epoch != c.Before.Epoch || c.After.Target != c.Before.Target || c.After.CreateProfile != c.Before.CreateProfile || c.Changed != (want && state == UseUnknown) {
					t.Fatalf("independent ordinary admission table: %+v", c)
				}
			}
			if err != nil {
				if p.Changed || p.Permission != UseNoPermission {
					t.Fatalf("refusal returned permission/change: %+v", p)
				}
				if !reflect.DeepEqual(s, after) {
					t.Fatal("refusal fixture mutated state")
				}
				return
			}
			if p.Changed != c.Changed || p.Permission != c.Permission || !equalUseSnapshot(p.After, after) {
				t.Fatalf("plan %+v after %+v; want changed%v permission%d after %+v", p, p.After, c.Changed, c.Permission, after)
			}
			if strings.HasPrefix(c.Name, "reject_") {
				t.Fatal("negative contract case accepted")
			}
			if c.Op == "prepare" || c.Op == "get" || c.Op == "finish" {
				if p.Permission != UseNoPermission {
					t.Fatal("credential-free RPC planned a permission")
				}
			}
			if c.Family == "mode" {
				state := c.Before.Authority.State
				requested := c.Profile
				if requested == UseProfileUnknown {
					requested = UseProfileRaw
				}
				want := state == UseUnknown || (state == UseSealedRaw && requested == UseProfileRaw) || (state == UseReadyFs && requested == UseProfileExt4) || (c.Op == "prepare" && c.Profile == UseProfileExt4 && (state == UseFreshFs || state == UseReserved || state == UseStarted))
				if !want {
					t.Fatal("independent mode table forbids admission")
				}
				if p.After.CreateProfile != s.CreateProfile {
					t.Fatal("mode admission changed create identity")
				}
			}
		})
	}
	for _, family := range []string{"mode", "missing", "sequence", "replay", "snapshot", "cas", "binding", "bounds", "target"} {
		if families[family] < 3 {
			t.Fatalf("missing family %s: %d", family, families[family])
		}
	}
	if families["nonfresh"] != 204 || families["prepare_retry"] != 108 {
		t.Fatalf("U3a fixture coverage: nonfresh%d prepare_retry%d", families["nonfresh"], families["prepare_retry"])
	}
	if families["ordinary_admission"] != 108 {
		t.Fatalf("ordinary admission vectors: %d", families["ordinary_admission"])
	}
	if families["hold"] != 70 {
		t.Fatalf("hold vectors: %d", families["hold"])
	}
	if len(file.Cases) < 468 {
		t.Fatalf("too few planner cases: %d", len(file.Cases))
	}
}

// Nil and empty byte arrays both mean absent history in the neutral fixture DTO.
func equalUseSnapshot(a, b UseSnapshot) bool {
	a, b = cloneUseSnapshot(a), cloneUseSnapshot(b)
	if a.Use != nil && len(a.Use.TargetNonce) == 0 {
		a.Use.TargetNonce = nil
	}
	if b.Use != nil && len(b.Use.TargetNonce) == 0 {
		b.Use.TargetNonce = nil
	}
	return reflect.DeepEqual(a, b)
}

func cloneUseSnapshot(s UseSnapshot) UseSnapshot {
	if s.Use != nil {
		u := *s.Use
		u.TargetNonce = append([]byte(nil), u.TargetNonce...)
		if s.Use.TargetNonce != nil && len(s.Use.TargetNonce) == 0 {
			u.TargetNonce = []byte{}
		}
		s.Use = &u
	}
	return s
}
func initializationSnapshot(state UseState) UseSnapshot {
	profile := UseProfileExt4
	if state == UseUnknown {
		profile = UseProfileUnknown
	}
	if state == UseSealedRaw {
		profile = UseProfileRaw
	}
	u := &UseAuthority{Schema: 1, Profile: profile, State: state}
	if state == UseReserved || state == UseStarted || state == UseReadyFs {
		u.Operation = initOperation
		u.Node = "n1"
		u.Epoch = 12
		u.TargetNonce = make([]byte, 32)
		for i := range u.TargetNonce {
			u.TargetNonce[i] = 7
		}
	}
	return UseSnapshot{Volume: "v", CreateProfile: profile, FirstEpoch: 10, Epoch: 12, Target: "n1", Revision: 3, Use: u}
}
func initializationInput(s UseSnapshot) InitializationInput {
	return InitializationInput{Volume: s.Volume, FirstEpoch: s.FirstEpoch, Operation: initOperation, Node: "n1", ExpectedEpoch: s.Epoch, TargetNonce: append([]byte(nil), initializationSnapshot(UseReserved).Use.TargetNonce...)}
}

func TestInitializationGrammarAndUnsupportedHistory(t *testing.T) {
	for _, id := range []string{"a", strings.Repeat("a", 128), "A.b_c-0"} {
		if !ValidID(id) {
			t.Fatalf("valid ID %q", id)
		}
	}
	for _, id := range []string{"", strings.Repeat("a", 129), ".a", "../v", "v\n", "é", "v n"} {
		if ValidID(id) {
			t.Fatalf("invalid ID %q", id)
		}
	}
	for _, variant := range []string{"8", "9", "a", "b"} {
		if !ValidInitializationOperation(strings.Replace(initOperation, "8234", variant+"234", 1)) {
			t.Fatal("valid UUID variant")
		}
	}
	for _, op := range []string{strings.ToUpper(initOperation), strings.Replace(initOperation, "4234", "5234", 1), strings.Replace(initOperation, "8234", "c234", 1), initOperation + "x"} {
		if ValidInitializationOperation(op) {
			t.Fatalf("invalid operation %q", op)
		}
	}
	s := initializationSnapshot(UseReserved)
	r := initializationInput(s)
	r.ExpectedEpoch = 0
	r.TargetNonce = nil
	if r.Validate(true) != nil || r.Validate(false) == nil {
		t.Fatal("Get-only epoch0/no-nonce")
	}
	for _, bad := range []string{"volume", "node", "first_epoch"} {
		r := initializationInput(s)
		switch bad {
		case "volume":
			r.Volume = "v\n"
		case "node":
			r.Node = strings.Repeat("n", 129)
		case "first_epoch":
			r.FirstEpoch = 0
		}
		if r.Validate(false) == nil || r.Validate(true) == nil {
			t.Fatalf("malformed request %s accepted", bad)
		}
	}
	for _, nonce := range [][]byte{nil, make([]byte, 32), make([]byte, 31), make([]byte, 33)} {
		r := initializationInput(s)
		r.TargetNonce = nonce
		if r.Validate(false) == nil {
			t.Fatalf("invalid nonce length%d", len(nonce))
		}
	}
	r = initializationInput(s)
	r.TargetNonce = make([]byte, 32)
	r.TargetNonce[31] = 1
	if err := r.Validate(false); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*UseAuthority){"schema": func(u *UseAuthority) { u.Schema = 0 }, "profile": func(u *UseAuthority) { u.Profile = 255 }, "state": func(u *UseAuthority) { u.State = 255 }, "partial_history": func(u *UseAuthority) { u.Node = "" }, "future_epoch": func(u *UseAuthority) { u.Epoch = 13 }, "old_epoch": func(u *UseAuthority) { u.Epoch = 11 }} {
		t.Run(name, func(t *testing.T) {
			copy := cloneUseSnapshot(s)
			mutate(copy.Use)
			if copy.Use.Validate(10, 12) == nil {
				t.Fatal("unsupported history accepted")
			}
		})
	}
	for _, state := range []UseState{UseUnknown, UseSealedRaw, UseFreshFs} {
		s := initializationSnapshot(state)
		s.Use.Operation = initOperation
		if s.Use.Validate(10, 12) == nil {
			t.Fatal("empty-history state accepted operation")
		}
	}
	if _, err := InitialUse(255, UseNewEmptyVolume); err == nil {
		t.Fatal("unknown profile accepted")
	}
	if _, err := InitialUse(UseProfileExt4, 255); err == nil {
		t.Fatal("unknown origin accepted")
	}
	u := s.Use
	u.Node = strings.Repeat("n", 128)
	u.Epoch = ^uint64(0)
	for i := range u.TargetNonce {
		u.TargetNonce[i] = 255
	}
	if err := u.Validate(1, ^uint64(0)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(u)
	if err != nil || len(raw) > MaxUseAuthorityBytes {
		t.Fatalf("maximum authority bytes %d: %v", len(raw), err)
	}
}

func TestInitializationPermanentHistoryAndSettledReplays(t *testing.T) {
	s := initializationSnapshot(UseFreshFs)
	s.Epoch = 11
	r := initializationInput(s)
	p, err := PlanReserveInitialization(s, s, r)
	if err != nil {
		t.Fatal(err)
	}
	if p.After.Epoch != 12 || p.Permission != UseReservedCredentials {
		t.Fatalf("reserve %+v", p)
	}
	current := p.After
	if p, err := PlanReserveInitialization(current, current, r); err == nil || p.Permission != UseNoPermission {
		t.Fatal("lost Reserve stale epoch recovered credentials")
	}
	r.ExpectedEpoch = 0
	r.TargetNonce = nil
	p, err = PlanGetInitialization(current, current, r)
	if err != nil || p.Permission != UseNoPermission || p.Changed {
		t.Fatalf("Get0 %+v %v", p, err)
	}
	r = initializationInput(current)
	p, err = PlanReserveInitialization(current, current, r)
	if err != nil || p.Changed || p.Permission != UseReservedCredentials {
		t.Fatalf("observed Reserve %+v %v", p, err)
	}
	p, err = PlanStartInitialization(current, current, r)
	if err != nil {
		t.Fatal(err)
	}
	current = p.After
	if p, err := PlanStartInitialization(current, current, r); err == nil || p.Permission != UseNoPermission {
		t.Fatal("Start replay regained permission")
	}
	p, err = PlanFinishInitialization(current, current, r)
	if err != nil {
		t.Fatal(err)
	}
	current = p.After
	history := cloneUseSnapshot(current).Use
	for _, epoch := range []uint64{12, 13} {
		current.Epoch = epoch
		r.ExpectedEpoch = epoch
		p, err = PlanFinishInitialization(current, current, r)
		if err != nil || p.Changed || p.Permission != UseNoPermission || !reflect.DeepEqual(p.After.Use, history) {
			t.Fatalf("Finish ACK epoch%d %+v %v", epoch, p, err)
		}
	}
	r.ExpectedEpoch = 12
	if _, err = PlanFinishInitialization(current, current, r); err == nil {
		t.Fatal("stale Finish after Header movement")
	}
	current.Target = "n2"
	r.ExpectedEpoch = 13
	if _, err = PlanFinishInitialization(current, current, r); err == nil {
		t.Fatal("old target Finish ACK")
	}
	unknown := initializationSnapshot(UseUnknown)
	unknown.Use = nil
	p, err = PlanOrdinaryUse(unknown, unknown, "n1", UseProfileExt4)
	if err != nil {
		t.Fatal(err)
	}
	if p.After.CreateProfile != UseProfileUnknown || p.After.Use.State != UseReadyFs || p.After.Use.Epoch != 0 {
		t.Fatalf("Unknown seal changed create identity or invented history: %+v", p.After)
	}
	if _, err = PlanReserveInitialization(p.After, p.After, initializationInput(p.After)); err == nil {
		t.Fatal("recognized existing filesystem acquired format authority")
	}
}

func TestNonfreshDesiredIdentitySurvivesEffectiveSeal(t *testing.T) {
	for _, origin := range []UseOrigin{UseImportedVolume, UseRestoredVolume, UseClonedVolume, UseLegacyVolume} {
		for _, desired := range []UseProfile{UseProfileUnknown, UseProfileRaw, UseProfileExt4} {
			for _, missing := range []bool{false, true} {
				t.Run(fmt.Sprintf("origin%d/desired%d/missing%t", origin, desired, missing), func(t *testing.T) {
					u, err := InitialUse(desired, origin)
					if err != nil {
						t.Fatal(err)
					}
					s := initializationSnapshot(UseUnknown)
					s.CreateProfile, s.Use = desired, &u
					if missing {
						s.Use = nil
					}
					if err := s.validate(); err != nil {
						t.Fatalf("nonfresh desired identity rejected: %v", err)
					}
					if a := s.authority(); a.Profile != UseProfileUnknown || a.State != UseUnknown || a.Operation != "" || a.Node != "" || a.Epoch != 0 || len(a.TargetNonce) != 0 {
						t.Fatalf("nonfresh history: %+v", a)
					}
					assertNoInitializationPlan(t, s)
					for _, requested := range []UseProfile{UseProfileUnknown, UseProfileRaw, UseProfileExt4} {
						wantProfile, wantState := UseProfileRaw, UseSealedRaw
						if requested == UseProfileExt4 {
							wantProfile, wantState = UseProfileExt4, UseReadyFs
						}
						for _, prepare := range []bool{false, true} {
							before := cloneUseSnapshot(s)
							var p UsePlan
							if prepare {
								p, err = PlanPrepareUse(s, s, "n1", requested)
							} else {
								p, err = PlanOrdinaryUse(s, s, "n1", requested)
							}
							if err != nil {
								t.Fatalf("request%d prepare%t: %v", requested, prepare, err)
							}
							wantEpoch, wantPermission := s.Epoch+1, UseOrdinaryCredentials
							if prepare {
								wantEpoch, wantPermission = s.Epoch, UseNoPermission
							}
							a := p.After.Use
							if !p.Changed || p.Permission != wantPermission || p.After.Epoch != wantEpoch || p.After.Target != "n1" || p.After.CreateProfile != desired || a.Profile != wantProfile || a.State != wantState || a.Epoch != 0 || a.Operation != "" || a.Node != "" || len(a.TargetNonce) != 0 {
								t.Fatalf("seal request%d prepare%t: %+v authority %+v", requested, prepare, p, a)
							}
							if err := p.After.validate(); err != nil {
								t.Fatalf("seal not a valid subsequent snapshot: %v", err)
							}
							if !equalUseSnapshot(s, before) {
								t.Fatal("seal mutated input")
							}
							assertNoInitializationPlan(t, p.After)
							retry, err := PlanPrepareUse(p.After, p.After, "n1", requested)
							if err != nil || retry.Changed || retry.Permission != UseNoPermission || !equalUseSnapshot(retry.After, p.After) {
								t.Fatalf("Prepare retry %+v %v", retry, err)
							}
							conflict := UseProfileExt4
							if wantProfile == UseProfileExt4 {
								conflict = UseProfileRaw
							}
							if q, err := PlanPrepareUse(p.After, p.After, "n1", conflict); err == nil || q.Changed || q.Permission != UseNoPermission {
								t.Fatal("Prepare changed permanent seal")
							}
							if q, err := PlanOrdinaryUse(p.After, p.After, "n2", conflict); err == nil || q.Changed || q.Permission != UseNoPermission {
								t.Fatal("new node changed permanent seal")
							}
						}
					}
				})
			}
		}
	}
	for _, desired := range []UseProfile{UseProfileUnknown, UseProfileRaw} {
		for _, state := range []UseState{UseFreshFs, UseReserved, UseStarted, UseReadyFs} {
			s := initializationSnapshot(state)
			s.CreateProfile = desired
			if s.validate() == nil {
				t.Fatalf("desired%d accepted positive initialization state%d", desired, state)
			}
		}
	}
}

func assertNoInitializationPlan(t *testing.T, s UseSnapshot) {
	t.Helper()
	r := initializationInput(s)
	r.Node = s.Target
	before := cloneUseSnapshot(s)
	for name, fn := range map[string]func(UseSnapshot, UseSnapshot, InitializationInput) (UsePlan, error){"reserve": PlanReserveInitialization, "start": PlanStartInitialization, "finish": PlanFinishInitialization} {
		p, err := fn(s, s, r)
		if err == nil || p.Permission != UseNoPermission || p.Changed {
			t.Fatalf("nonfresh %s granted %+v %v", name, p, err)
		}
		if !equalUseSnapshot(s, before) {
			t.Fatalf("%s mutated input", name)
		}
	}
}

func TestPrepareSameTargetAdmissionAndEpochBoundaries(t *testing.T) {
	for _, state := range []UseState{UseUnknown, UseSealedRaw, UseFreshFs, UseReserved, UseStarted, UseReadyFs} {
		for _, maximum := range []bool{false, true} {
			for _, profile := range []UseProfile{UseProfileUnknown, UseProfileRaw, UseProfileExt4} {
				for _, node := range []string{"n1", "n2"} {
					t.Run(fmt.Sprintf("state%d/max%t/profile%d/%s", state, maximum, profile, node), func(t *testing.T) {
						s := initializationSnapshot(state)
						if state == UseUnknown {
							s.CreateProfile = UseProfileExt4
						}
						if maximum {
							s.Epoch = ^uint64(0)
							if state == UseReserved || state == UseStarted {
								s.Use.Epoch = s.Epoch
							}
						}
						saved := cloneUseSnapshot(s)
						wantProfile := profile
						if wantProfile == UseProfileUnknown {
							wantProfile = UseProfileRaw
						}
						compatible := state == UseUnknown || s.Use.Profile == wantProfile
						if state == UseReserved || state == UseStarted {
							compatible = compatible && node == s.Target
						}
						wantOK := compatible && (!maximum || node == s.Target)
						p, err := PlanPrepareUse(s, s, node, profile)
						if (err == nil) != wantOK {
							t.Fatalf("accepted%t want%t: %+v %v", err == nil, wantOK, p, err)
						}
						if !equalUseSnapshot(s, saved) {
							t.Fatal("Prepare mutated input")
						}
						if !wantOK {
							if p.Changed || p.Permission != UseNoPermission {
								t.Fatal("refusal has effects")
							}
							return
						}
						wantEpoch := s.Epoch
						if node != s.Target {
							wantEpoch++
						}
						if p.Permission != UseNoPermission || p.After.Epoch != wantEpoch || p.After.Target != node || p.After.CreateProfile != s.CreateProfile || p.Changed != (state == UseUnknown || node != s.Target) {
							t.Fatalf("Prepare result %+v", p)
						}
						if state != UseUnknown && !reflect.DeepEqual(p.After.Use, s.Use) {
							t.Fatal("Prepare rewrote retained authority/history")
						}
						if err := p.After.validate(); err != nil {
							t.Fatalf("invalid prepared snapshot: %v", err)
						}
						if node == s.Target && state != UseUnknown && !equalUseSnapshot(s, p.After) {
							t.Fatal("same-target Prepare was not a complete no-op")
						}
						if state == UseUnknown || state == UseSealedRaw || state == UseReadyFs {
							q, err := PlanOrdinaryUse(s, s, node, profile)
							if maximum {
								if err == nil || q.Changed || q.Permission != UseNoPermission {
									t.Fatal("ordinary Attach reused exhausted epoch")
								}
							} else if err != nil || q.After.Epoch != s.Epoch+1 || q.Permission != UseOrdinaryCredentials {
								t.Fatalf("ordinary Attach no longer advances: %+v %v", q, err)
							}
						}
					})
				}
			}
		}
	}
}

func TestNonfreshSealUsesCompleteExpectedSnapshot(t *testing.T) {
	s := initializationSnapshot(UseUnknown)
	s.CreateProfile = UseProfileExt4
	for name, mutate := range map[string]func(*UseSnapshot){
		"desired":     func(e *UseSnapshot) { e.CreateProfile = UseProfileRaw },
		"revision":    func(e *UseSnapshot) { e.Revision++ },
		"incarnation": func(e *UseSnapshot) { e.FirstEpoch-- },
		"epoch":       func(e *UseSnapshot) { e.Epoch++ },
		"target":      func(e *UseSnapshot) { e.Target = "n2" },
		"hold":        func(e *UseSnapshot) { e.Hold = HoldUnheld },
		"creating":    func(e *UseSnapshot) { e.Creating = true },
		"deleting":    func(e *UseSnapshot) { e.Deleting = true },
		"tombstone":   func(e *UseSnapshot) { e.Tombstoned = true },
		"effective":   func(e *UseSnapshot) { e.Use.Profile = UseProfileRaw; e.Use.State = UseSealedRaw },
		"history":     func(e *UseSnapshot) { e.Use.Operation = initOperation },
	} {
		t.Run(name, func(t *testing.T) {
			e := cloneUseSnapshot(s)
			mutate(&e)
			before := cloneUseSnapshot(s)
			for _, fn := range []func(UseSnapshot, UseSnapshot, string, UseProfile) (UsePlan, error){PlanOrdinaryUse, PlanPrepareUse} {
				p, err := fn(s, e, "n1", UseProfileExt4)
				if err == nil || p.Changed || p.Permission != UseNoPermission || !equalUseSnapshot(s, before) {
					t.Fatalf("stale full snapshot changed/granted: %+v %v", p, err)
				}
			}
		})
	}
}

// assertHoldVector says which calls apply to a held volume and to one that is not, and what they
// leave, independently of both implementations.
func assertHoldVector(t *testing.T, c initVector) {
	t.Helper()
	if c.Family != "hold" {
		return
	}
	state, held := c.Before.Authority.State, !c.Before.Unheld
	public := state == UseUnknown || state == UseSealedRaw || state == UseReadyFs
	private := state == UseReserved || state == UseStarted
	want, ok := map[string]bool{
		"ordinary":           public,
		"restart":            public && (held || state != UseUnknown),
		"prepare":            true,
		"ordinary_admission": public && held,
		"reserve":            (state == UseFreshFs || state == UseReserved) && held,
		"unhold":             held && !private,
		"attach_maintenance": !held,
	}[c.Op]
	if !ok || c.OK != want {
		t.Fatalf("independent hold table: %+v", c)
	}
	if want && c.After.Unheld != (c.Op == "unhold" || c.Op == "attach_maintenance") {
		t.Fatalf("hold after the call: %+v", c)
	}
}

func assertNonfreshAndPrepareVector(t *testing.T, c initVector) {
	t.Helper()
	if c.Family != "nonfresh" && c.Family != "prepare_retry" {
		return
	}
	u := c.Before.Authority
	requested := c.Profile
	if requested == UseProfileUnknown {
		requested = UseProfileRaw
	}
	compatible := u.State == UseUnknown || u.Profile == requested
	if (u.State == UseReserved || u.State == UseStarted) && c.Node != c.Before.Target {
		compatible = false
	}
	wantOK := compatible
	if c.Op != "ordinary" && c.Op != "prepare" {
		wantOK = false
	}
	if c.Op == "prepare" && c.Before.Epoch == ^uint64(0) && c.Node != c.Before.Target {
		wantOK = false
	}
	if c.OK != wantOK {
		t.Fatalf("independent U3a admission expectation: %+v", c)
	}
	if !wantOK {
		return
	}
	wantEpoch, wantPermission := c.Before.Epoch, UseNoPermission
	if c.Op == "ordinary" {
		wantEpoch++
		wantPermission = UseOrdinaryCredentials
	} else if c.Node != c.Before.Target {
		wantEpoch++
	}
	wantChanged := c.Op == "ordinary" || c.Node != c.Before.Target || u.State == UseUnknown
	if c.Permission != wantPermission || c.Changed != wantChanged || c.After.Epoch != wantEpoch || c.After.Target != c.Node || c.After.CreateProfile != c.Before.CreateProfile {
		t.Fatalf("independent U3a effect expectation: %+v", c)
	}
	if u.State == UseUnknown {
		wantState := UseSealedRaw
		if requested == UseProfileExt4 {
			wantState = UseReadyFs
		}
		a := c.After.Authority
		if a.Profile != requested || a.State != wantState || a.Epoch != 0 || a.Operation != "" || a.Node != "" || len(a.TargetNonce) != 0 {
			t.Fatal("independent seal/history expectation")
		}
	} else if !reflect.DeepEqual(c.After.Authority, u) {
		t.Fatal("Prepare rewrote permanent history")
	}
}
