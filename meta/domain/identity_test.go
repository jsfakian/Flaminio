package domain

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
)

func storeRef(node string, n int) ReplicaRef {
	return ReplicaRef{Node: node, DeviceUUID: fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n)}
}

func operation(n int) string { return fmt.Sprintf("%032x", n) }

func TestStoreIdentityNames(t *testing.T) {
	for s, want := range map[string]bool{
		"00000001-0000-4000-8000-000000000001":  true,
		"00000000-0000-0000-0000-000000000000":  false,
		"0000000A-0000-4000-8000-00000000000A":  false,
		"00000001-0000-4000-8000-00000000001":   false,
		"000000010000400080000000000000000001":  false,
		"00000001-0000-4000-8000-00000000000g":  false,
		"":                                      false,
		"00000001-0000-4000-8000-000000000001 ": false,
	} {
		if ValidStoreUUID(s) != want {
			t.Errorf("store uuid %q: valid is %v", s, !want)
		}
	}
	for s, want := range map[string]bool{operation(1): true, operation(0): false, operation(1)[1:]: false, strings.ToUpper(operation(0xab)): false} {
		if ValidOperationID(s) != want {
			t.Errorf("operation %q: valid is %v", s, !want)
		}
	}
	a, b := storeRef("a", 2), storeRef("a", 1)
	if got := SortRefs([]ReplicaRef{storeRef("b", 1), a, b, a}); !slices.Equal(got, []ReplicaRef{b, a, storeRef("b", 1)}) {
		t.Errorf("sorted refs: %v", got)
	}
}

func TestLifetimeGateAndModeOnlyAdvance(t *testing.T) {
	a, b := storeRef("n", 1).DeviceUUID, storeRef("n", 2).DeviceUUID
	first, changed, err := NextLifetime(nil, a, false)
	if err != nil || !changed || first.Generation != 1 {
		t.Fatalf("first: %+v %v %v", first, changed, err)
	}
	if same, changed, err := NextLifetime(&first, a, false); err != nil || changed || same.Generation != 1 {
		t.Fatalf("same store: %+v %v %v", same, changed, err)
	}
	second, _, err := NextLifetime(&first, b, false)
	if err != nil || second.Generation != 2 {
		t.Fatalf("new store: %+v %v", second, err)
	}
	if third, _, err := NextLifetime(&second, a, false); err != nil || third.Generation != 3 {
		t.Fatalf("a store that returns must get a new lifetime: %+v %v", third, err)
	}
	full := StoreLifetime{Schema: LifetimeSchema, Generation: math.MaxUint64, LastUUID: &a}
	if _, _, err := NextLifetime(&full, b, false); !errors.Is(err, ErrOverflow) {
		t.Fatalf("lifetime overflow: %v", err)
	}

	if g, err := NextGate(InitialGate()); err != nil || g.Generation != 2 {
		t.Fatalf("gate: %+v %v", g, err)
	}
	if _, err := NextGate(ReplicaGate{Schema: GateSchema, Generation: math.MaxUint64}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("gate overflow: %v", err)
	}
	op := operation(1)
	enrolling, err := NextMode(InitialMode(), ModeEnrolling, &op)
	if err != nil {
		t.Fatal(err)
	}
	active, err := NextMode(enrolling, ModeActive, nil)
	if err != nil || active.Generation != 3 {
		t.Fatalf("active: %+v %v", active, err)
	}
	for _, back := range []string{ModeLegacy, ModeEnrolling} {
		if _, err := NextMode(active, back, nil); !errors.Is(err, ErrPrecondition) {
			t.Fatalf("active to %s: %v", back, err)
		}
	}
}

func TestIdentityReplyBound(t *testing.T) {
	for replicas := uint32(1); replicas <= 5; replicas++ {
		row := 704 + 352*(uint64(replicas)+1)
		most := (uint64(IdentityReplyMax) - IdentityFixedBound) / row
		if b, err := IdentityBound(most, replicas); err != nil || b > IdentityReplyMax {
			t.Fatalf("RF %d, %d chunks: %d %v", replicas, most, b, err)
		}
		const chunk = 1 << 20
		if n, err := AdmitIdentity(most*chunk, chunk, replicas, 1); err != nil || n != most {
			t.Fatalf("RF %d at the bound: %d %v", replicas, n, err)
		}
		if _, err := AdmitIdentity((most+1)*chunk, chunk, replicas, 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("RF %d over the bound: %v", replicas, err)
		}
		if n, err := AdmitPagedLegacy((most+1)*chunk, chunk, replicas, 1); err != nil || n != most+1 {
			t.Fatalf("RF %d paged: %d %v", replicas, n, err)
		}
	}
}

// Every rule of a replacement: what may start, what may join, what the drop releases.
func TestReplaceStoreTransitions(t *testing.T) {
	keep, old, fresh := storeRef("a", 1), storeRef("b", 1), storeRef("b", 2)
	h := &IdentityHeader{Header: Header{ID: "v", Epoch: 5, Replicas: 2, MinISR: 1}, IdentitySchema: IdentitySchema}
	start := func() IdentityChunk {
		return IdentityChunk{IdentitySchema: IdentitySchema, ReplicaRefs: []ReplicaRef{keep, old}, ISRRefs: []ReplicaRef{keep}, ISRVer: 3, InitialOperation: operation(7)}
	}
	replace := func(c IdentityChunk) error { return CheckReplace(h, &c, old, fresh, fresh, 2, 2) }
	if err := replace(start()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(c *IdentityChunk){
		"old in ISR":      func(c *IdentityChunk) { c.ISRRefs = []ReplicaRef{keep, old} },
		"no ISR":          func(c *IdentityChunk) { c.ISRRefs = nil },
		"pending":         func(c *IdentityChunk) { c.InitialPendingRefs, c.InitialOperation = []ReplicaRef{old}, operation(9) },
		"moving":          func(c *IdentityChunk) { _ = ApplyReplace(c, old, fresh, operation(8)) },
		"new released":    func(c *IdentityChunk) { c.ReleasedRefs = []ReplicaRef{fresh} },
		"release is full": func(c *IdentityChunk) { c.ReleasedRefs = []ReplicaRef{storeRef("b", 3), storeRef("b", 4)} },
		"quarantined":     func(c *IdentityChunk) { c.IdentityState = IdentityStateQuarantined },
		"old not placed":  func(c *IdentityChunk) { c.ReplicaRefs = []ReplicaRef{keep, storeRef("c", 1)} },
	} {
		c := start()
		change(&c)
		if replace(c) == nil {
			t.Errorf("%s: replacement started", name)
		}
	}
	c := start()
	if CheckReplace(h, &c, old, fresh, old, 2, 2) == nil || CheckReplace(h, &c, old, fresh, fresh, 3, 2) == nil {
		t.Error("replacement by a store that is not the node's present one")
	}

	if err := ApplyReplace(&c, old, fresh, operation(1)); err != nil {
		t.Fatal(err)
	}
	apply := func(change IdentityIsrChange) bool {
		t.Helper()
		chunks := []IdentityChunk{c}
		if !CheckIdentityIsrChange(h, chunks, 5, []IdentityIsrChange{change}) {
			return false
		}
		ApplyIdentityIsrChange(chunks, []IdentityIsrChange{change})
		c = chunks[0]
		if err := c.Validate(2); err != nil {
			t.Fatal(err)
		}
		return true
	}
	join := IdentityIsrChange{ExpectedVer: 3, NewISR: []ReplicaRef{keep, fresh}, ChangeReplicas: true,
		NewReplicas: []ReplicaRef{keep, old, fresh}, ExpectedMoveOperation: operation(1)}
	for name, change := range map[string]func(c *IdentityIsrChange){
		"stale version":     func(c *IdentityIsrChange) { c.ExpectedVer = 2 },
		"other operation":   func(c *IdentityIsrChange) { c.ExpectedMoveOperation = operation(2) },
		"no operation":      func(c *IdentityIsrChange) { c.ExpectedMoveOperation = "" },
		"not placed":        func(c *IdentityIsrChange) { c.ChangeReplicas = false },
		"drop before join":  func(c *IdentityIsrChange) { c.NewISR, c.NewReplicas = []ReplicaRef{keep}, []ReplicaRef{keep} },
		"unrelated replica": func(c *IdentityIsrChange) { c.NewReplicas = []ReplicaRef{keep, old, storeRef("c", 1)} },
	} {
		bad := join
		change(&bad)
		if apply(bad) {
			t.Errorf("%s: joined", name)
		}
	}
	if CheckIdentityIsrChange(h, []IdentityChunk{c}, 4, []IdentityIsrChange{join}) {
		t.Error("joined at an old epoch")
	}
	if !apply(join) || c.ISRVer != 4 || !c.moving() {
		t.Fatalf("join: %+v", c)
	}
	drop := IdentityIsrChange{ExpectedVer: 4, NewISR: []ReplicaRef{keep, fresh}, ChangeReplicas: true,
		NewReplicas: []ReplicaRef{keep, fresh}, ExpectedMoveOperation: operation(1)}
	if !apply(drop) || c.moving() || !slices.Equal(c.ReleasedRefs, []ReplicaRef{old}) {
		t.Fatalf("drop: %+v", c)
	}

	if CheckIdentityMove(&c, keep, storeRef("b", 3)) || CheckIdentityMove(&c, keep, storeRef("a", 9)) || CheckIdentityMove(&c, fresh, old) {
		t.Error("moved onto a node that holds the chunk, or to a store whose copy is being deleted")
	}
	if ConfirmRelease(&c, fresh) || !ConfirmRelease(&c, old) || len(c.ReleasedRefs) != 0 || ConfirmRelease(&c, old) {
		t.Errorf("release: %+v", c)
	}
	if !CheckIdentityMove(&c, fresh, storeRef("c", 1)) {
		t.Error("move refused")
	}
}

func TestInitialAuthorityIsConsumedOnce(t *testing.T) {
	a, b := storeRef("a", 1), storeRef("b", 1)
	c, err := NewIdentityChunk([]ReplicaRef{b, a}, operation(1))
	if err != nil {
		t.Fatal(err)
	}
	if ConsumeInitial(&c, a, operation(2)) == nil || ConsumeInitial(&c, storeRef("a", 2), operation(1)) == nil {
		t.Fatal("consumed by another operation or store")
	}
	if err := ConsumeInitial(&c, a, operation(1)); err != nil || !slices.Equal(c.InitialPendingRefs, []ReplicaRef{b}) {
		t.Fatal(c.InitialPendingRefs, err)
	}
	if ConsumeInitial(&c, a, operation(1)) == nil {
		t.Fatal("consumed twice")
	}
}

func TestTombstoneCountsEachStoreOnce(t *testing.T) {
	root, err := NewTombstoneRoot("v", 7, "", operation(1), 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTombstoneRoot("v", 0, "", operation(1), 3); err == nil {
		t.Fatal("a deletion of no incarnation")
	}
	first, second := storeRef("a", 1), storeRef("a", 2)
	var row TombstoneRefRow
	if AddTombstoneCharge(&row, first, 10, 1) != nil || AddTombstoneCharge(&row, first, 5, 1) != nil || row.Bytes != 15 || row.Slots != 2 {
		t.Fatalf("charge: %+v", row)
	}
	if AddTombstoneCharge(&row, second, 1, 1) == nil {
		t.Fatal("two stores of one node share a row")
	}
	if err := AddTombstoneCharge(&row, first, math.MaxUint64, 0); !errors.Is(err, ErrOverflow) {
		t.Fatalf("overflow: %v", err)
	}
	if TombstoneCleanupAuthority(root) {
		t.Fatal("cleanup while building")
	}
	if _, err := ConfirmTombstoneRef(&root, &row); err == nil {
		t.Fatal("confirmed while building")
	}
	if err := AdvanceTombstoneBuild(&root, 2); err != nil || root.SourceCursor != 1 {
		t.Fatalf("build: %+v %v", root, err)
	}
	if err := PublishTombstone(&root); err != nil || root.Phase != TombstonePending || !TombstoneCleanupAuthority(root) {
		t.Fatalf("publish: %+v %v", root, err)
	}
	if PublishTombstone(&root) == nil || AdvanceTombstoneBuild(&root, 1) == nil {
		t.Fatal("a published root was built again")
	}
	if again, err := ConfirmTombstoneRef(&root, &row); err != nil || again || root.PendingCount != 1 {
		t.Fatalf("confirm: %+v %v", root, err)
	}
	if again, err := ConfirmTombstoneRef(&root, &row); err != nil || !again || root.PendingCount != 1 {
		t.Fatalf("a repeated confirmation counted: %+v %v", root, err)
	}
	other := TombstoneRefRow{Schema: TombstoneRowSchema, Ref: second, State: RefPending}
	if _, err := ConfirmTombstoneRef(&root, &other); err != nil || root.Phase != TombstoneDrained {
		t.Fatalf("drained: %+v %v", root, err)
	}
	root.Quarantine = TombstoneQuarantineEnrollment
	if TombstoneCleanupAuthority(root) {
		t.Fatal("a quarantined root authorizes cleanup")
	}
	b, err := EncodeTombstoneRefRow(row)
	if err != nil || len(b) > MaxTombstoneRefBytes {
		t.Fatal(len(b), err)
	}
	if got, err := DecodeTombstoneRefRow(b); err != nil || got != row {
		t.Fatalf("row: %+v %v", got, err)
	}
	if _, err := DecodeTombstoneRefRow([]byte(strings.Replace(string(b), `"slots"`, `"slotz"`, 1))); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestCapacityChargesEveryExactCopy(t *testing.T) {
	a, old, fresh, gone := storeRef("a", 1), storeRef("b", 1), storeRef("b", 2), storeRef("b", 3)
	c := IdentityChunk{IdentitySchema: IdentitySchema, ReplicaRefs: []ReplicaRef{a, old}, ISRRefs: []ReplicaRef{a}, ReleasedRefs: []ReplicaRef{gone}}
	if err := ApplyReplace(&c, old, fresh, operation(1)); err != nil {
		t.Fatal(err)
	}
	claim, err := BuildCapacityClaim([]IdentityChunk{c, c}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Charges["a"] != (Charge{Bytes: 200, Slots: 2}) || claim.Charges["b"] != (Charge{Bytes: 600, Slots: 6}) || len(claim.RefCharges["b"]) != 3 {
		t.Fatalf("claim: %+v", claim)
	}
	b, err := EncodeCapacityClaim(claim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeCapacityClaim(b); err != nil {
		t.Fatal(err)
	}
	claim.Charges["b"] = Charge{Bytes: 1, Slots: 1}
	if claim.Validate() == nil {
		t.Fatal("node charges that are not the sum of the stores'")
	}
	if _, err := ChunkCharge(math.MaxUint64, 2, 1); !errors.Is(err, ErrOverflow) {
		t.Fatalf("overflow: %v", err)
	}
}

// The largest legal tombstone records encode within their caps, and a reader refuses one byte
// more than a cap before it decodes anything.
func TestTombstoneRecordCaps(t *testing.T) {
	root := TombstoneRoot{
		Schema: TombstoneSchema, Volume: strings.Repeat("v", 128), LegacyIncarnation: storeRef("a", 1).DeviceUUID,
		DeletionOperation: operation(1), Phase: TombstoneReclaiming, FrozenHeaderRevision: math.MaxUint64,
		SourceCursor: math.MaxUint64, RefCount: math.MaxUint64, PendingCount: math.MaxUint64,
		ReclaimCursor: math.MaxUint64, IdentityState: IdentityStateQuarantined, Quarantine: TombstoneQuarantineEnrollment,
	}
	b, err := EncodeTombstoneRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	index, err := EncodeTombstoneIndex(TombstoneIndex{Schema: TombstoneRowSchema})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		record []byte
		max    int
		decode func([]byte) error
	}{
		{"root", b, MaxTombstoneRootBytes, func(b []byte) error { _, err := DecodeTombstoneRoot(b); return err }},
		{"index", index, MaxTombstoneIndexBytes, func(b []byte) error { _, err := DecodeTombstoneIndex(b); return err }},
	} {
		if len(c.record) > c.max {
			t.Fatalf("%s: %d bytes, cap %d", c.name, len(c.record), c.max)
		}
		full := append(c.record, bytes.Repeat([]byte(" "), c.max-len(c.record))...)
		if err := c.decode(full); err != nil {
			t.Fatalf("%s at its cap: %v", c.name, err)
		}
		if err := c.decode(append(full, ' ')); err == nil {
			t.Fatalf("%s over its cap was decoded", c.name)
		}
	}
}

// TestForgetVectors replays the nodes that the Rust model forgets: each leaves the chunk's releases
// at once, and no later drop releases a store of it again (docs/issues/13, S19).
func TestForgetVectors(t *testing.T) {
	f, err := os.Open("../testdata/isr-identity-vectors.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type vector struct {
		Op      string `json:"op"`
		Node    string `json:"node"`
		Applied bool   `json:"applied"`
		After   struct {
			Released []string `json:"released"`
		} `json:"after"`
	}
	released := func(x vector) []ReplicaRef {
		var refs []ReplicaRef
		for _, name := range x.After.Released {
			node, store, _ := strings.Cut(name, "/")
			refs = append(refs, ReplicaRef{Node: node, DeviceUUID: store})
		}
		return refs
	}
	var before []ReplicaRef
	var forgotten []string
	took, none, later := 0, 0, 0
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for line := 1; sc.Scan(); line++ {
		var x vector
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		after := released(x)
		switch x.Op {
		case "create":
			forgotten = nil
		case "forget":
			c := IdentityChunk{IdentitySchema: IdentitySchema, ReleasedRefs: before}
			if Forget(&c, x.Node) != x.Applied || !slices.Equal(c.ReleasedRefs, after) {
				t.Fatalf("line %d: forgetting %s leaves %v of %v, the Rust model says %v", line, x.Node, c.ReleasedRefs, before, after)
			}
			forgotten = append(forgotten, x.Node)
			if x.Applied {
				took++
			} else {
				none++
			}
		}
		if len(forgotten) > 0 {
			later++
		}
		for _, r := range after {
			if slices.Contains(forgotten, r.Node) {
				t.Fatalf("line %d: %v of a forgotten node is released", line, r)
			}
		}
		before = after
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if took < 20 || none < 5 || later < 500 {
		t.Errorf("too few forgotten nodes: %d released, %d not, %d lines after one", took, none, later)
	}
}

// S2 of docs/issues/13: each cause that refuses a move has its reason, in terms of nodes.
func TestIdentityMoveRefusal(t *testing.T) {
	a, b, c, d := storeRef("a", 1), storeRef("b", 1), storeRef("c", 1), storeRef("d", 1)
	for want, edit := range map[string]func(*IdentityChunk){
		"":                                   func(*IdentityChunk) {},
		"chunk quarantined":                  func(ch *IdentityChunk) { ch.IdentityState = IdentityStateQuarantined },
		"a move is pending":                  func(ch *IdentityChunk) { ch.MovingFromRef, ch.MovingToRef, ch.MoveKind = &a, &d, MoveKindMove },
		"initial replicas are not complete":  func(ch *IdentityChunk) { ch.InitialPendingRefs = []ReplicaRef{b} },
		"node a holds no replica of chunk 7": func(ch *IdentityChunk) { ch.ReplicaRefs = []ReplicaRef{b} },
		"node c holds a replica of chunk 7":  func(ch *IdentityChunk) { ch.ReplicaRefs = []ReplicaRef{a, b, storeRef("c", 2)} },
		"node c releases chunk 7":            func(ch *IdentityChunk) { ch.ReleasedRefs = []ReplicaRef{c, d} },
		"holding 2 releases of chunk 7":      func(ch *IdentityChunk) { ch.ReleasedRefs = []ReplicaRef{storeRef("c", 2), d} },
	} {
		ch := IdentityChunk{IdentitySchema: IdentitySchema, ReplicaRefs: []ReplicaRef{a, b}, ISRRefs: []ReplicaRef{a, b}}
		edit(&ch)
		if got := IdentityMoveRefusal(&ch, 7, a, c); got != want || CheckIdentityMove(&ch, a, c) != (want == "") {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
