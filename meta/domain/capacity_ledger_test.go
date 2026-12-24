package domain

import (
	"errors"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
)

const gib = uint64(1) << 30

func TestBudget(t *testing.T) {
	for _, x := range []struct{ total, ppm, want uint64 }{
		{100 * gib, SoftPPM, 80 * gib},
		{3200, SoftPPM, 2560},
		{9, HardPPM, 8},
		{0, HardPPM, 0},
		{math.MaxUint64, 1_000_000, math.MaxUint64},
		{math.MaxUint64, SoftPPM, 14757395258967641292},
	} {
		if got := Budget(x.total, x.ppm); got != x.want {
			t.Errorf("Budget(%d, %d) = %d, want %d", x.total, x.ppm, got, x.want)
		}
	}
}

func TestRoom(t *testing.T) {
	const c = 256 << 20
	report := func(used, quarantined, slotsUsed uint64) AliveReport {
		return AliveReport{DataBytes: 100 * gib, UsedBytes: used, QuarantinedBytes: quarantined, Slots: 3200, SlotsUsed: slotsUsed}
	}
	ledger := func(bytes, slots uint64) Ledger { return Ledger{Charge: Charge{Bytes: bytes, Slots: slots}} }
	for _, x := range []struct {
		name   string
		ledger Ledger
		report AliveReport
		ppm    uint64
		want   uint64
	}{
		{"the spec's example", ledger(79*gib+gib/2, 318), report(20*gib, 0, 300), SoftPPM, 2},
		{"drained, not yet confirmed", ledger(60*gib, 240), report(60*gib, 0, 240), SoftPPM, 80},
		{"those 80 placed", ledger(80*gib, 320), report(60*gib, 0, 240), SoftPPM, 0},
		{"equality is admitted", ledger(80*gib-c, 0), report(0, 0, 0), SoftPPM, 1},
		{"one byte short", ledger(80*gib-c+1, 0), report(0, 0, 0), SoftPPM, 0},
		{"above soft, below hard", ledger(80*gib, 0), report(0, 0, 0), HardPPM, 60},
		{"above the budget", ledger(200*gib, 0), report(0, 0, 0), HardPPM, 0},
		{"the store's use binds", ledger(0, 0), report(79*gib, gib-c, 0), SoftPPM, 1},
		{"the ledger's slots bind", ledger(0, 2559), report(0, 0, 0), SoftPPM, 1},
		{"the store's slots bind", ledger(0, 0), report(0, 0, 2560), SoftPPM, 0},
		{"being initialized", Ledger{Init: true, Prev: &Charge{}}, report(0, 0, 0), SoftPPM, 0},
		{"no report", ledger(0, 0), AliveReport{}, SoftPPM, 0},
	} {
		if got := Room(x.ledger, x.report, x.ppm, c); got != x.want {
			t.Errorf("%s: %d, want %d", x.name, got, x.want)
		}
	}
	if Room(Ledger{}, report(0, 0, 0), SoftPPM, 0) != 0 {
		t.Error("room for chunks of no size")
	}
}

func TestReports(t *testing.T) {
	good := AliveReport{DataBytes: 10, UsedBytes: 6, QuarantinedBytes: 4, Slots: 2, SlotsUsed: 2}
	if !good.Reports() {
		t.Error("a full store is refused")
	}
	for name, change := range map[string]func(*AliveReport){
		"no capacity":           func(a *AliveReport) { *a = AliveReport{Slots: 2} },
		"no slots":              func(a *AliveReport) { a.Slots, a.SlotsUsed = 0, 0 },
		"more used":             func(a *AliveReport) { a.UsedBytes = 11 },
		"more with quarantined": func(a *AliveReport) { a.QuarantinedBytes = 5 },
		"a sum that overflows":  func(a *AliveReport) { a.QuarantinedBytes = math.MaxUint64 - 5 },
		"more slots used":       func(a *AliveReport) { a.SlotsUsed = 3 },
	} {
		bad := good
		change(&bad)
		if bad.Reports() {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLedgerRecord(t *testing.T) {
	for want, l := range map[string]Ledger{
		`{"schema":1,"bytes":0,"slots":0}`:                      {},
		`{"schema":1,"bytes":18446744073709551615,"slots":7}`:   {Charge: Charge{math.MaxUint64, 7}},
		`{"schema":1,"init":true}`:                              {Init: true},
		`{"schema":1,"init":true,"prev":{"bytes":5,"slots":1}}`: {Init: true, Prev: &Charge{5, 1}},
	} {
		b, err := EncodeLedger(l)
		if err != nil || string(b) != want {
			t.Fatalf("%s, %v, want %s", b, err, want)
		}
		got, err := DecodeLedger(b)
		if err != nil || got.Charge != l.Charge || got.Init != l.Init || (got.Prev == nil) != (l.Prev == nil) || got.Prev != nil && *got.Prev != *l.Prev {
			t.Fatalf("%s reads as %+v, %v", b, got, err)
		}
	}
	for _, b := range []string{
		"", "1", "{}", `{"schema":2,"bytes":1,"slots":1}`, `{"schema":1}`, `{"schema":1,"bytes":1}`, `{"schema":1,"bytes":-1,"slots":1}`,
		`{"schema":1,"bytes":1,"slots":1,"init":true}`, `{"schema":1,"bytes":1,"slots":1,"prev":{"bytes":1,"slots":1}}`,
		`{"schema":1,"bytes":1,"slots":1,"more":1}`,
	} {
		if l, err := DecodeLedger([]byte(b)); err == nil {
			t.Errorf("%q reads as %+v", b, l)
		}
	}
}

func TestChargeSub(t *testing.T) {
	c := Charge{Bytes: 5, Slots: 2}
	if d, ok := c.Sub(Charge{5, 1}); !ok || d != (Charge{0, 1}) {
		t.Error(d, ok)
	}
	for _, more := range []Charge{{6, 0}, {0, 3}} {
		if _, ok := c.Sub(more); ok {
			t.Errorf("%v taken from %v", more, c)
		}
	}
}

func TestVolumeCharges(t *testing.T) {
	ref := func(node string, store byte) ReplicaRef {
		return ReplicaRef{Node: node, DeviceUUID: "00000000-0000-4000-8000-0000000000" + strings.Repeat(string(store), 2)}
	}
	a, b, c, a2 := ref("a", '1'), ref("b", '2'), ref("c", '3'), ref("a", '4')
	charges := map[string]Charge{}
	for _, ch := range []IdentityChunk{
		{ReplicaRefs: []ReplicaRef{a, b}},
		// Its move to c is pending, and an earlier store of a still holds a copy.
		{ReplicaRefs: []ReplicaRef{a, b}, MovingFromRef: &b, MovingToRef: &c, ReleasedRefs: []ReplicaRef{a2}},
		// The destination is a replica already: one copy.
		{ReplicaRefs: []ReplicaRef{a, b, c}, MovingFromRef: &b, MovingToRef: &c},
	} {
		if err := AddVolumeCharges(charges, ch, 10); err != nil {
			t.Fatal(err)
		}
	}
	if err := AddFenceCharges(charges, []ReplicaRef{c}); err != nil {
		t.Fatal(err)
	}
	for node, want := range map[string]Charge{"a": {40, 4}, "b": {30, 3}, "c": {20, 3}} {
		if charges[node] != want {
			t.Errorf("%s: %v, want %v", node, charges[node], want)
		}
	}
	if err := AddVolumeCharges(map[string]Charge{"a": {Bytes: math.MaxUint64}}, IdentityChunk{ReplicaRefs: []ReplicaRef{a}}, 1); !errors.Is(err, ErrOverflow) {
		t.Error(err)
	}
}

func TestTombstoneRowCharge(t *testing.T) {
	for _, x := range []struct {
		row      TombstoneRefRow
		unpriced bool
		want     Charge
	}{
		{TombstoneRefRow{Bytes: 2 << 20, Slots: 3}, false, Charge{2 << 20, 3}},
		{TombstoneRefRow{Slots: 1}, false, Charge{0, 1}},
		{TombstoneRefRow{Bytes: 458878, Slots: 458878}, true, Charge{}},
	} {
		if x.row.Unpriced() != x.unpriced || x.row.Charge() != x.want {
			t.Errorf("%+v: unpriced %t, %v", x.row, x.row.Unpriced(), x.row.Charge())
		}
	}
}

func TestPlaceRoom(t *testing.T) {
	flat := []NodeLoad{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	count := func(p [][]string) map[string]uint64 {
		n := map[string]uint64{}
		for _, nodes := range p {
			for _, id := range nodes {
				n[id]++
			}
		}
		return n
	}
	room := map[string]uint64{"a": 4, "b": 3, "c": 1}
	p, err := Place(flat, room, 4, 2, "", DomainNode, PolicyStrict)
	if got := count(p); err != nil || got["a"] != 4 || got["b"] != 3 || got["c"] != 1 {
		t.Fatalf("%v, %v", p, err)
	}
	if room["a"] != 4 {
		t.Error("the caller's room is changed")
	}
	if _, err := Place(flat, room, 5, 2, "", DomainNode, PolicyStrict); !errors.Is(err, ErrCapacity) {
		t.Error("beyond the room:", err)
	}
	if _, err := Place(flat, nil, 1, 1, "", DomainNode, PolicyStrict); !errors.Is(err, ErrCapacity) {
		t.Error("no room map:", err)
	}
	if _, err := Place(flat[:1], nil, 1, 2, "", DomainNode, PolicyStrict); !errors.Is(err, ErrPlacement) {
		t.Error("too few nodes:", err)
	}
	// New, empty nodes with little room beside a loaded one with much: it takes a copy of every chunk.
	mixed := []NodeLoad{{ID: "a", Replicas: 100}, {ID: "b"}, {ID: "c"}}
	p, err = Place(mixed, map[string]uint64{"a": 10, "b": 5, "c": 5}, 10, 2, "", DomainNode, PolicyStrict)
	if got := count(p); err != nil || got["a"] != 10 || got["b"] != 5 || got["c"] != 5 {
		t.Errorf("%v, %v", p, err)
	}
	// Preferred only with room for every chunk.
	for chunks, want := range map[int]uint64{3: 3, 4: 2} {
		p, err := Place(flat, map[string]uint64{"a": 9, "b": 3, "c": 9}, chunks, 1, "b", DomainNode, PolicyStrict)
		if got := count(p)["b"]; err != nil || chunks == 3 && got != want || chunks == 4 && got > want {
			t.Errorf("%d chunks: %d on the preferred node, %v", chunks, got, err)
		}
	}
	zones := []NodeLoad{{ID: "a", Zone: "1"}, {ID: "b", Zone: "1"}, {ID: "c", Zone: "2"}}
	for _, policy := range []PlacementPolicy{PolicyStrict, PolicyBestEffort} {
		for _, zone2 := range []uint64{0, 1} {
			_, err := Place(zones, map[string]uint64{"a": 9, "b": 9, "c": zone2}, 2, 2, "", DomainZone, policy)
			if !errors.Is(err, ErrCapacity) {
				t.Errorf("room %d in zone 2, %v: %v", zone2, policy, err)
			}
		}
	}
}

// A build that began before the header was lost leaves rows with both kinds of bytes.
func TestUnpricedRows(t *testing.T) {
	const mib = 1 << 20
	for bytes, want := range map[uint64]bool{0: false, 1: true, 65536: true, mib: false, 3 * mib: false, 2*mib + 2: true} {
		r := TombstoneRefRow{Bytes: bytes, Slots: 4}
		if r.Unpriced() != want || (r.Charge() == Charge{}) != want && bytes > 0 {
			t.Errorf("%d bytes: unpriced %t, %+v", bytes, r.Unpriced(), r.Charge())
		}
	}
}

// Place finds a placement whenever there is one: each domain takes a chunk once, so n chunks fit if the
// domains' rooms, each counted up to n, add up to n times the replicas.
func TestPlaceFindsWhatFits(t *testing.T) {
	r := rand.New(rand.NewPCG(72, 1))
	for range 20_000 {
		var nodes []NodeLoad
		room, zones := map[string]uint64{}, map[string]uint64{}
		for i := range 2 + r.IntN(5) {
			x := NodeLoad{ID: string(rune('a' + i)), Zone: string(rune('1' + r.IntN(4))), Replicas: r.IntN(9)}
			nodes = append(nodes, x)
			room[x.ID] = r.Uint64N(6)
			zones[x.Zone] += room[x.ID]
		}
		n, replicas := 1+r.IntN(6), 1+r.IntN(3)
		if len(zones) < replicas {
			continue
		}
		var sum uint64
		for _, z := range zones {
			sum += min(z, uint64(n))
		}
		fits := sum >= uint64(n*replicas)
		p, err := Place(nodes, room, n, replicas, []string{"", "a"}[r.IntN(2)], DomainZone, PolicyStrict)
		if fits != (err == nil) || !fits && !errors.Is(err, ErrCapacity) {
			t.Fatalf("%d chunks, %d replicas, %+v, room %v: fits %t, %v %v", n, replicas, nodes, room, fits, p, err)
		}
		for _, chunk := range p {
			for _, id := range chunk {
				if room[id] == 0 {
					t.Fatalf("%s is overfull: %v", id, p)
				}
				room[id]--
			}
		}
	}
}
