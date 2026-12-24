package domain

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

type vectorChunk struct {
	Replicas []string `json:"replicas"`
	ISR      []string `json:"isr"`
	ISRVer   uint64   `json:"isr_ver"`
	Moving   []string `json:"moving"`
}

type vector struct {
	Op         string     `json:"op"`
	FirstEpoch uint64     `json:"first_epoch"`
	MinISR     uint32     `json:"min_isr"`
	Placement  [][]string `json:"placement"`
	Node       string     `json:"node"`
	Epoch      uint64     `json:"epoch"`
	Chunk      uint32     `json:"chunk"`
	From       string     `json:"from"`
	To         string     `json:"to"`
	Changes    []struct {
		Chunk       uint32   `json:"chunk"`
		ExpectedVer uint64   `json:"expected_ver"`
		NewISR      []string `json:"new_isr"`
		NewReplicas []string `json:"new_replicas"`
	} `json:"changes"`
	Applied bool `json:"applied"`
	After   struct {
		Epoch  uint64        `json:"epoch"`
		Target string        `json:"target"`
		Hold   string        `json:"hold"`
		Chunks []vectorChunk `json:"chunks"`
	} `json:"after"`
}

// TestVectors replays the transitions recorded from the Rust reference model.
func TestVectors(t *testing.T) {
	f, err := os.Open("../testdata/isr-vectors.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var v *Volume
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	line, applied, rejected := 0, 0, 0
	attaches := map[string][2]int{} // op: applied, refused
	for sc.Scan() {
		line++
		var x vector
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		switch x.Op {
		case "create":
			v = NewVolume(Spec{ID: "v", MinISR: x.MinISR}, x.Placement)
			v.Start(x.FirstEpoch)
			continue
		case "move":
			ok := CheckMove(&v.Chunks[x.Chunk], x.From, x.To)
			if ok != x.Applied {
				t.Fatalf("line %d: move applied %v, Rust model says %v", line, ok, x.Applied)
			}
			if ok {
				ApplyMove(&v.Chunks[x.Chunk], x.From, x.To)
			}
		case "change_isr":
			changes := make([]IsrChange, len(x.Changes))
			named := make([]Chunk, len(x.Changes))
			for i, c := range x.Changes {
				changes[i] = IsrChange{Chunk: c.Chunk, ExpectedVer: c.ExpectedVer, NewISR: c.NewISR,
					ChangeReplicas: c.NewReplicas != nil, NewReplicas: c.NewReplicas}
				named[i] = v.Chunks[c.Chunk]
			}
			ok := CheckIsrChange(&v.Header, named, x.Epoch, changes)
			if ok != x.Applied {
				t.Fatalf("line %d: applied %v, Rust model says %v", line, ok, x.Applied)
			}
			if ok {
				ApplyIsrChange(named, changes)
				for i, c := range changes {
					v.Chunks[c.Chunk] = named[i]
				}
			}
		default:
			ok, known := applyTransition(&v.Header, x.Op, x.Node, x.Epoch)
			if !known {
				t.Fatalf("line %d: op %q", line, x.Op)
			}
			if ok != x.Applied {
				t.Fatalf("line %d: %s applied %v, Rust model says %v", line, x.Op, ok, x.Applied)
			}
			n := attaches[x.Op]
			if ok {
				n[0]++
			} else {
				n[1]++
			}
			attaches[x.Op] = n
		}
		if x.Applied {
			applied++
		} else {
			rejected++
		}
		if v.Epoch != x.After.Epoch || v.Target != x.After.Target || v.Hold != x.After.Hold {
			t.Fatalf("line %d: epoch %d target %q hold %q, want %d %q %q", line, v.Epoch, v.Target, v.Hold,
				x.After.Epoch, x.After.Target, x.After.Hold)
		}
		for i, c := range x.After.Chunks {
			got := v.Chunks[i]
			var moving []string
			if got.Moving != nil {
				moving = []string{got.Moving.From, got.Moving.To}
			}
			if !slices.Equal(got.ISR, c.ISR) || got.ISRVer != c.ISRVer || !slices.Equal(got.Replicas, c.Replicas) ||
				!slices.Equal(moving, c.Moving) {
				t.Fatalf("line %d chunk %d: %+v, want %+v", line, i, got, c)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if applied < 1000 || rejected < 500 {
		t.Fatalf("too few vectors: %d applied, %d rejected", applied, rejected)
	}
	for _, op := range []string{"attach", "publish", "restart", "unhold", "attach_maintenance", "start_maintenance", "end_maintenance"} {
		refusable := op != "attach" && op != "publish"
		if n := attaches[op]; n[0] < 20 || refusable && n[1] < 20 {
			t.Errorf("too few %s vectors: %d applied, %d refused", op, n[0], n[1])
		}
	}
	t.Logf("%d transitions match the Rust model (%d applied, %d rejected)", applied+rejected, applied, rejected)
}

func TestSpecValidate(t *testing.T) {
	good := Spec{ID: "pvc-1", SizeBytes: 10 << 30, ChunkBytes: 256 << 20, Replicas: 3, MinISR: 2}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Spec){
		"bad id":          func(s *Spec) { s.ID = "../etc" },
		"chunk not pow2":  func(s *Spec) { s.ChunkBytes = 3 << 20 },
		"chunk too small": func(s *Spec) { s.ChunkBytes = 4096 },
		"size unaligned":  func(s *Spec) { s.SizeBytes = 1000 },
		"no replicas":     func(s *Spec) { s.Replicas = 0 },
		"six replicas":    func(s *Spec) { s.Replicas = 6 },
		"min above rf":    func(s *Spec) { s.MinISR = 4 },
		"min zero":        func(s *Spec) { s.MinISR = 0 },
		"bad prefer":      func(s *Spec) { s.PreferNode = "../x" },
		"prefer too long": func(s *Spec) { s.PreferNode = strings.Repeat("a", 129) },
	} {
		s := good
		mutate(&s)
		if s.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	prefer128 := good
	prefer128.PreferNode = strings.Repeat("n", 128)
	if err := prefer128.Validate(); err != nil {
		t.Fatalf("128-char prefer node: %v", err)
	}
}

// CreateSpec normalizes defaults and bounds PreferNode / encoded identity (docs/issues/76 S1).
func TestCreateSpecIdentity(t *testing.T) {
	const mib = 1 << 20
	a := CreateSpecFrom(Spec{SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinISR: 1})
	b := CreateSpecFrom(Spec{SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinISR: 1, Domain: DomainNode, Policy: PolicyStrict})
	if !a.Equal(b) {
		t.Fatalf("empty domain/policy must equal defaults: %+v vs %+v", a, b)
	}
	if a.ScalarEqual(CreateSpec{SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinISR: 1, Domain: DomainZone}) != true {
		t.Fatal("scalar equal ignores domain")
	}
	if a.Equal(CreateSpec{SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinISR: 1, Domain: DomainZone}) {
		t.Fatal("full equal must include domain")
	}
	bad := a
	bad.PreferNode = strings.Repeat("x", 300)
	if bad.Validate() == nil {
		t.Fatal("oversized prefer accepted")
	}
	raw, _ := json.Marshal(a)
	got, err := DecodeCreateSpec(raw)
	if err != nil || !got.Equal(a) {
		t.Fatalf("decode: %+v %v", got, err)
	}
	if _, err := DecodeCreateSpec([]byte(strings.Repeat("x", MaxCreateIdentityBytes+1))); err == nil {
		t.Fatal("oversized decode accepted")
	}
}

func TestPlaceSpreadsLoad(t *testing.T) {
	nodes := []NodeLoad{{ID: "a"}, {ID: "b"}, {ID: "c", Replicas: 5}, {ID: "d"}}
	p, err := Place(nodes, Unlimited(nodes), 6, 2, "", DomainNode, PolicyStrict)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, c := range p {
		if c[0] == c[1] {
			t.Fatalf("chunk on one node twice: %v", c)
		}
		for _, n := range c {
			count[n]++
		}
	}
	// 12 replicas: a, b and d take 4 each before the loaded c gets any.
	if count["a"] != 4 || count["b"] != 4 || count["d"] != 4 || count["c"] != 0 {
		t.Fatalf("unbalanced: %v", count)
	}
	if _, err := Place(nodes[:1], Unlimited(nodes[:1]), 1, 2, "", DomainNode, PolicyStrict); err == nil {
		t.Fatal("placed 2 replicas on 1 node")
	}
}

func TestPlacePreferredNode(t *testing.T) {
	nodes := []NodeLoad{{ID: "a", Replicas: 10}, {ID: "b"}, {ID: "c"}}
	p, err := Place(nodes, Unlimited(nodes), 4, 2, "a", DomainNode, PolicyStrict)
	if err != nil {
		t.Fatal(err)
	}
	load := map[string]int{}
	for _, r := range p {
		if r[0] != "a" {
			t.Fatalf("chunk without a replica on the preferred node: %v", p)
		}
		load[r[1]]++
	}
	if load["b"] != 2 || load["c"] != 2 {
		t.Fatalf("the other replicas do not spread: %v", p)
	}
	// An ineligible preference (not among the nodes) is ignored.
	if p, err := Place(nodes, Unlimited(nodes), 1, 2, "w", DomainNode, PolicyStrict); err != nil || p[0][0] == "w" {
		t.Fatalf("%v %v", p, err)
	}
}

func TestPlaceStrictZoneRefusesShortTopology(t *testing.T) {
	// Two zones, three replicas: strict must refuse.
	nodes := []NodeLoad{
		{ID: "a1", Zone: "z1", Rack: "r1"},
		{ID: "a2", Zone: "z1", Rack: "r2"},
		{ID: "b1", Zone: "z2", Rack: "r3"},
		{ID: "b2", Zone: "z2", Rack: "r4"},
	}
	if _, err := Place(nodes, Unlimited(nodes), 1, 3, "", DomainZone, PolicyStrict); err == nil {
		t.Fatal("strict zone placement accepted a 2-zone topology for 3 replicas")
	}
}

func TestPlaceBestEffortFallsBack(t *testing.T) {
	// One zone, two racks: zone+bestEffort falls back to rack.
	nodes := []NodeLoad{
		{ID: "a", Zone: "z", Rack: "r1"},
		{ID: "b", Zone: "z", Rack: "r2"},
		{ID: "c", Zone: "z", Rack: "r1"},
	}
	p, err := Place(nodes, Unlimited(nodes), 4, 2, "", DomainZone, PolicyBestEffort)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range p {
		ra, rb := rackOf(nodes, c[0]), rackOf(nodes, c[1])
		if ra == rb {
			t.Fatalf("replicas share a rack after zone→rack fallback: %v", c)
		}
	}
	// One rack only: falls back further to node.
	sameRack := []NodeLoad{
		{ID: "a", Zone: "z", Rack: "r"},
		{ID: "b", Zone: "z", Rack: "r"},
	}
	p, err = Place(sameRack, Unlimited(sameRack), 2, 2, "", DomainZone, PolicyBestEffort)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range p {
		if c[0] == c[1] {
			t.Fatalf("replicas share a node: %v", c)
		}
	}
}

func TestPlaceNoSharedDomain(t *testing.T) {
	nodes := []NodeLoad{
		{ID: "a1", Zone: "z1", Rack: "r1"},
		{ID: "a2", Zone: "z1", Rack: "r2"},
		{ID: "b1", Zone: "z2", Rack: "r3"},
		{ID: "b2", Zone: "z2", Rack: "r4"},
		{ID: "c1", Zone: "z3", Rack: "r5"},
		{ID: "c2", Zone: "z3", Rack: "r6"},
	}
	for _, level := range []FailureDomain{DomainZone, DomainRack, DomainNode} {
		p, err := Place(nodes, Unlimited(nodes), 12, 3, "", level, PolicyStrict)
		if err != nil {
			t.Fatalf("%s: %v", level, err)
		}
		for _, c := range p {
			seen := map[string]bool{}
			for _, id := range c {
				n := nodes[indexOf(nodes, id)]
				d := n.domainKey(level)
				if seen[d] {
					t.Fatalf("%s: shared domain in %v", level, c)
				}
				seen[d] = true
			}
		}
	}
}

func TestPlaceDomainSpreadsLoad(t *testing.T) {
	// Three zones, two nodes each; 2 replicas at zone: load should spread across zones and
	// within a zone across its nodes.
	nodes := []NodeLoad{
		{ID: "a1", Zone: "z1"}, {ID: "a2", Zone: "z1"},
		{ID: "b1", Zone: "z2"}, {ID: "b2", Zone: "z2"},
		{ID: "c1", Zone: "z3"}, {ID: "c2", Zone: "z3"},
	}
	p, err := Place(nodes, Unlimited(nodes), 6, 2, "", DomainZone, PolicyStrict)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	zoneCount := map[string]int{}
	for _, c := range p {
		za, zb := zoneOf(nodes, c[0]), zoneOf(nodes, c[1])
		if za == zb {
			t.Fatalf("replicas share a zone: %v", c)
		}
		for _, id := range c {
			count[id]++
			zoneCount[zoneOf(nodes, id)]++
		}
	}
	for _, z := range []string{"z1", "z2", "z3"} {
		if zoneCount[z] != 4 {
			t.Fatalf("zone load %v (want 4 each)", zoneCount)
		}
	}
	for _, id := range []string{"a1", "a2", "b1", "b2", "c1", "c2"} {
		if count[id] != 2 {
			t.Fatalf("node load %v (want 2 each)", count)
		}
	}
}

func TestPlacePreferredRespectsDomain(t *testing.T) {
	nodes := []NodeLoad{
		{ID: "a", Zone: "z1", Replicas: 10},
		{ID: "b", Zone: "z2"},
		{ID: "c", Zone: "z3"},
	}
	p, err := Place(nodes, Unlimited(nodes), 3, 2, "a", DomainZone, PolicyStrict)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range p {
		if c[0] != "a" {
			t.Fatalf("preferred not first: %v", c)
		}
		if zoneOf(nodes, c[1]) == "z1" {
			t.Fatalf("second replica in preferred zone: %v", c)
		}
	}
}

func rackOf(nodes []NodeLoad, id string) string { return nodes[indexOf(nodes, id)].Rack }
func zoneOf(nodes []NodeLoad, id string) string { return nodes[indexOf(nodes, id)].Zone }
func indexOf(nodes []NodeLoad, id string) int {
	for i, n := range nodes {
		if n.ID == id {
			return i
		}
	}
	panic(id)
}

// S1/S4: checked persisted counts reject unsupported legacy geometry before division or allocation.
func TestCheckedGeometry(t *testing.T) {
	for _, x := range []struct {
		name string
		v, c uint64
		r, i uint32
		ok   bool
		n    int
	}{
		{"minimum", 1 << 20, 1 << 20, 1, 1, true, 1},
		{"partial", (1 << 20) + 4096, 1 << 20, 1, 1, false, 0},
		{"zero-chunk", 1 << 20, 0, 1, 1, false, 0},
		{"zero-volume", 0, 1 << 20, 1, 1, false, 0},
		{"small", 4096, 4096, 1, 1, false, 0},
		{"huge-chunk", 2 << 30, 2 << 30, 1, 1, false, 0},
		{"u64", ^uint64(0), 1 << 20, 1, 1, false, 0},
		{"i64", uint64(1<<63) - 1, 1 << 20, 1, 1, false, 0},
		{"wire-cap", 65536 << 20, 1 << 20, 1, 1, false, 0},
		{"wire-next", 65537 << 20, 1 << 20, 1, 1, false, 0},
	} {
		t.Run(x.name, func(t *testing.T) {
			s := Spec{ID: "v", SizeBytes: x.v, ChunkBytes: x.c, Replicas: x.r, MinISR: x.i}
			if e := s.Validate(); (e == nil) != x.ok {
				t.Fatalf("Spec %v", e)
			}
			h := Header{ID: s.ID, SizeBytes: s.SizeBytes, ChunkBytes: s.ChunkBytes, Replicas: s.Replicas, MinISR: s.MinISR}
			n, e := h.ChunkCount()
			if (e == nil) != x.ok || n != x.n {
				t.Fatalf("ChunkCount %d,%v", n, e)
			}
		})
	}
	for r, n := range []uint64{5136, 3880, 3118, 2606, 2238} {
		s := Spec{ID: "v", SizeBytes: n << 20, ChunkBytes: 1 << 20, Replicas: uint32(r + 1), MinISR: 1}
		if e := s.Validate(); e != nil {
			t.Fatal(e)
		}
		s.SizeBytes += 1 << 20
		if e := s.Validate(); e == nil {
			t.Fatalf("RF%d over budget accepted", r+1)
		}
	}
}

// NewVolume records the level and policy asked for, defaults included; a header without them, or
// with words of a later version, is told apart (docs/issues/18, S1, S3, S4).
func TestHeaderPlacement(t *testing.T) {
	for _, level := range []FailureDomain{DomainNode, DomainRack, DomainZone} {
		for _, policy := range []PlacementPolicy{PolicyStrict, PolicyBestEffort} {
			h := NewVolume(Spec{ID: "v", Domain: level, Policy: policy}, nil).Header
			if h.FailureDomain != level.String() || h.FailureDomainPolicy != policy.String() {
				t.Fatalf("%s/%s recorded as %q/%q", level, policy, h.FailureDomain, h.FailureDomainPolicy)
			}
			if l, p, err := h.Placement(); err != nil || l != level || p != policy {
				t.Fatalf("%s/%s reads as %s/%s, %v", level, policy, l, p, err)
			}
		}
	}
	if h := NewVolume(Spec{ID: "v"}, nil).Header; h.FailureDomain != "node" || h.FailureDomainPolicy != "strict" {
		t.Fatalf("defaults recorded as %q/%q", h.FailureDomain, h.FailureDomainPolicy)
	}

	old := IdentityHeader{IdentitySchema: IdentitySchema, Header: Header{
		ID: "v", SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 2, MinISR: 1, Epoch: 7, FirstEpoch: 7,
		CreateOperation: strings.Repeat("a", 32),
		// Asked for zone, before the header recorded it.
		CreateSpec: &CreateSpec{SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 2, MinISR: 1, Domain: DomainZone},
	}}
	b, err := EncodeIdentityHeader(old)
	if err != nil || strings.Contains(string(b), `"failure_domain":"`) {
		t.Fatalf("old header: %s, %v", b, err)
	}
	h, err := DecodeIdentityHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	if l, p, err := h.Placement(); err != nil || l != DomainNode || p != PolicyStrict {
		t.Fatalf("old header reads as %s/%s, %v", l, p, err)
	}
	if again, err := EncodeIdentityHeader(h); err != nil || string(again) != string(b) {
		t.Fatalf("old header written back as %s, %v", again, err)
	}
	h.FailureDomain, h.FailureDomainPolicy = "zone", "strict"
	if b, err = EncodeIdentityHeader(h); err != nil {
		t.Fatal(err)
	}
	if h, err = DecodeIdentityHeader(b); err != nil || h.FailureDomain != "zone" || h.FailureDomainPolicy != "strict" {
		t.Fatalf("recorded header: %+v, %v", h, err)
	}
	for _, words := range [][2]string{{"region", "strict"}, {"zone", "loose"}} {
		h := Header{FailureDomain: words[0], FailureDomainPolicy: words[1]}
		if _, _, err := h.Placement(); err == nil {
			t.Fatalf("%v read as known", words)
		}
	}
}

func TestCollision(t *testing.T) {
	a := NodeLoad{ID: "a", Zone: "z1", Rack: "r1"}
	b := NodeLoad{ID: "b", Zone: "z2", Rack: "r2"}
	bare, bare2 := NodeLoad{ID: "u"}, NodeLoad{ID: "w"}
	for _, x := range []struct {
		level       FailureDomain
		to          NodeLoad
		staying     []NodeLoad
		with, value string
		ok          bool
	}{
		{DomainZone, NodeLoad{ID: "c", Zone: "z2", Rack: "r1"}, []NodeLoad{a, b}, "b", "z2", true},
		{DomainRack, NodeLoad{ID: "c", Zone: "z2", Rack: "r1"}, []NodeLoad{a, b}, "a", "r1", true},
		{DomainNode, NodeLoad{ID: "c", Zone: "z2", Rack: "r1"}, []NodeLoad{a, b}, "", "", false},
		{DomainNode, NodeLoad{ID: "b"}, []NodeLoad{a, b}, "b", "b", true},
		{DomainZone, NodeLoad{ID: "c", Zone: "z3"}, []NodeLoad{a, b}, "", "", false},
		// The first staying replica in order is named.
		{DomainZone, NodeLoad{ID: "c", Zone: "z1"}, []NodeLoad{{ID: "x", Zone: "z1"}, a}, "x", "z1", true},
		// Nodes without the label share one domain.
		{DomainZone, bare, []NodeLoad{a, bare2}, "w", "", true},
		{DomainRack, bare, []NodeLoad{bare2}, "w", "", true},
		{DomainZone, bare, []NodeLoad{a}, "", "", false},
		{DomainZone, a, nil, "", "", false},
	} {
		if with, value, ok := Collision(x.level, x.to, x.staying); with != x.with || value != x.value || ok != x.ok {
			t.Errorf("%s: %v beside %v: %q %q %v", x.level, x.to, x.staying, with, value, ok)
		}
	}
}

func TestStrict(t *testing.T) {
	a := NodeLoad{ID: "a", Zone: "z1", Rack: "r1"}
	b := NodeLoad{ID: "b", Zone: "z2", Rack: "r2"}
	bare := NodeLoad{ID: "u"}
	for _, x := range []struct {
		level   FailureDomain
		to      NodeLoad
		staying []NodeLoad
		want    string
	}{
		{DomainZone, NodeLoad{ID: "c", Zone: "z1"}, []NodeLoad{b, a}, `destination "c" shares zone "z1" with replica "a"`},
		{DomainRack, NodeLoad{ID: "c", Rack: "r2"}, []NodeLoad{a, b}, `destination "c" shares rack "r2" with replica "b"`},
		{DomainNode, NodeLoad{ID: "a"}, []NodeLoad{a}, `destination "a" shares node "a" with replica "a"`},
		{DomainNode, bare, []NodeLoad{a, {ID: "w"}}, ""},
		{DomainZone, NodeLoad{ID: "c", Zone: "z3"}, []NodeLoad{a, b}, ""},
		{DomainRack, NodeLoad{ID: "c", Zone: "z1", Rack: "r3"}, []NodeLoad{a, b}, ""},
		{DomainZone, NodeLoad{ID: "c", Rack: "r3"}, []NodeLoad{a}, `destination "c" has no zone label`},
		{DomainRack, NodeLoad{ID: "c", Zone: "z3"}, []NodeLoad{a}, `destination "c" has no rack label`},
		{DomainZone, a, []NodeLoad{b, bare}, `replica "u" has no zone label`},
		{DomainRack, a, []NodeLoad{bare}, `replica "u" has no rack label`},
		// An unknown staying replica refuses every destination: it is named first.
		{DomainZone, NodeLoad{ID: "c"}, []NodeLoad{a, bare}, `replica "u" has no zone label`},
		{DomainZone, NodeLoad{ID: "c", Zone: "z2"}, []NodeLoad{b, bare}, `replica "u" has no zone label`},
		{DomainZone, bare, nil, ""},
		{DomainZone, NodeLoad{ID: "c", Zone: "q\"\n"}, []NodeLoad{{ID: "a", Zone: "q\"\n"}}, `destination "c" shares zone "q\"\n" with replica "a"`},
	} {
		if got := Strict(x.level, x.to, x.staying); got != x.want {
			t.Errorf("%s: %v beside %v: %q, want %q", x.level, x.to, x.staying, got, x.want)
		}
	}
}

// Under strict at rack or zone, two replicas or more never go to a node without the label, though
// it is the least loaded (docs/issues/18, S5).
func TestPlaceStrictLeavesOutUnlabelled(t *testing.T) {
	for _, level := range []FailureDomain{DomainZone, DomainRack} {
		t.Run(level.String(), func(t *testing.T) {
			label := LabelZone
			if level == DomainRack {
				label = LabelRack
			}
			node := func(id string, replicas int, domain string) NodeLoad {
				return LoadFromLabels(id, replicas, map[string]string{label: domain})
			}
			bare := []NodeLoad{LoadFromLabels("absent", 0, nil), node("empty", 0, "")}
			nodes := append(slices.Clone(bare), node("a", 50, "d1"), node("b", 50, "d2"))
			for _, prefer := range []string{"", "empty"} {
				p, err := Place(nodes, Unlimited(nodes), 8, 2, prefer, level, PolicyStrict)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range p {
					if slices.Contains(c, "absent") || slices.Contains(c, "empty") {
						t.Fatalf("prefer %q: replicas on %v", prefer, c)
					}
				}
			}
			if s := LeftOut(nodes, 2, level, PolicyStrict); s != "" {
				t.Fatalf("labelled domains suffice: %q", s)
			}

			short := append(slices.Clone(bare), node("a", 50, "d1"))
			if _, err := Place(short, Unlimited(short), 1, 2, "", level, PolicyStrict); !errors.Is(err, ErrPlacement) {
				t.Fatalf("one labelled domain for two replicas: %v", err)
			}
			if s, want := LeftOut(short, 2, level, PolicyStrict), "; 2 nodes without a "+level.String()+" label left out"; s != want {
				t.Fatalf("suffix %q, want %q", s, want)
			}
			for name, s := range map[string]string{
				"none left out":  LeftOut([]NodeLoad{node("a", 0, "d1"), node("b", 0, "d1")}, 2, level, PolicyStrict),
				"too few nodes":  LeftOut(short, 4, level, PolicyStrict),
				"bestEffort":     LeftOut(short, 2, level, PolicyBestEffort),
				"level node":     LeftOut(short, 2, DomainNode, PolicyStrict),
				"single replica": LeftOut(short, 1, level, PolicyStrict),
			} {
				if s != "" {
					t.Errorf("%s: %q", name, s)
				}
			}
			for _, x := range []struct {
				replicas int
				policy   PlacementPolicy
			}{{1, PolicyStrict}, {2, PolicyBestEffort}} {
				p, err := Place(short, Unlimited(short), 1, x.replicas, "", level, x.policy)
				if err != nil || !slices.Contains(p[0], "absent") {
					t.Fatalf("%d replicas, %s: %v, %v", x.replicas, x.policy, p, err)
				}
			}
			// PlaceRefs, which creation calls, ends the refusal with the count.
			var stores []ObservedStore
			for i, n := range short {
				stores = append(stores, ObservedStore{NodeLoad: n, UUID: fmt.Sprintf("%08d-0000-4000-8000-000000000001", i), Generation: 1})
			}
			_, err := PlaceRefs(stores, nil, 1, 2, "", level, PolicyStrict)
			if !errors.Is(err, ErrPlacement) || !strings.HasSuffix(err.Error(), LeftOut(short, 2, level, PolicyStrict)) {
				t.Fatalf("PlaceRefs: %v", err)
			}
		})
	}
}

// Place and LeftOut agree on every small topology, by the one predicate (docs/issues/18, S5).
func TestLeftOutPredicate(t *testing.T) {
	label := map[FailureDomain]string{DomainRack: LabelRack, DomainZone: LabelZone, DomainNode: "other"}
	topologies := [][]string{ // each node's label: "-" for none
		{"d1", "d2", "d3"}, {"d1", "d2", "-"}, {"d1", "d1", "", "-"}, {"d1", "-", "", ""}, {"-", ""}, {"d1"}, {"-"}, {"d1", "d2", "d2", ""},
	}
	for _, level := range []FailureDomain{DomainNode, DomainRack, DomainZone} {
		for _, policy := range []PlacementPolicy{PolicyStrict, PolicyBestEffort} {
			for _, replicas := range []int{1, 2, 3} {
				for _, topology := range topologies {
					name := fmt.Sprintf("%s/%s/%d/%q", level, policy, replicas, topology)
					var nodes []NodeLoad
					out, kept := 0, map[string]bool{}
					for i, l := range topology {
						labels := map[string]string{}
						if l != "-" {
							labels[label[level]] = l
						}
						n := LoadFromLabels(fmt.Sprintf("n%d", i), 0, labels)
						nodes = append(nodes, n)
						want := level != DomainNode && policy == PolicyStrict && replicas >= 2 && (l == "" || l == "-")
						if leftOut(n, replicas, level, policy) != want {
							t.Errorf("%s: node %d left out: %v", name, i, !want)
						}
						if want {
							out++
						} else {
							kept[n.domainKey(level)] = true
						}
					}
					_, err := Place(nodes, Unlimited(nodes), 2, replicas, "", level, policy)
					caused := errors.Is(err, ErrPlacement) && out > 0 && len(nodes) >= replicas && len(kept) < replicas
					want := ""
					if caused {
						want = fmt.Sprintf("; %d nodes without a %s label left out", out, level)
					}
					if got := LeftOut(nodes, replicas, level, policy); got != want {
						t.Errorf("%s: %q, want %q (%v)", name, got, want, err)
					}
					if out > 0 && len(nodes) >= replicas && len(kept) < replicas && err == nil {
						t.Errorf("%s: placed with too few labelled domains", name)
					}
				}
			}
		}
	}
}
