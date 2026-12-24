package domain

import (
	"slices"
	"testing"
)

const forgetOp = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func forgetRef(node string, store byte) ReplicaRef {
	return ReplicaRef{Node: node, DeviceUUID: "00000000-0000-4000-8000-00000000000" + string(store)}
}

func TestForgetTakesEveryStoreOfTheNode(t *testing.T) {
	a, b1, b2, c := forgetRef("a", '1'), forgetRef("b", '2'), forgetRef("b", '3'), forgetRef("c", '4')
	for name, x := range map[string]struct {
		released, want []ReplicaRef
		took           bool
	}{
		"none":        {nil, nil, false},
		"another's":   {[]ReplicaRef{c}, []ReplicaRef{c}, false},
		"one of two":  {[]ReplicaRef{b1, c}, []ReplicaRef{c}, true},
		"both stores": {[]ReplicaRef{b1, b2}, nil, true},
	} {
		before := slices.Clone(x.released)
		// b is a replica too: forgetting it moves no replica.
		ch := IdentityChunk{IdentitySchema: IdentitySchema, ReplicaRefs: []ReplicaRef{a, b1}, ISRRefs: []ReplicaRef{a}, ISRVer: 3, ReleasedRefs: x.released}
		if took := Forget(&ch, "b"); took != x.took || !slices.Equal(ch.ReleasedRefs, x.want) {
			t.Errorf("%s: %v, %v", name, took, ch.ReleasedRefs)
		}
		if !slices.Equal(x.released, before) {
			t.Errorf("%s: changed its caller's list to %v", name, x.released)
		}
		if ch.ISRVer != 3 || len(ch.ReplicaRefs) != 2 || len(ch.ISRRefs) != 1 {
			t.Errorf("%s: changed the placement: %+v", name, ch)
		}
	}
	if Forget(nil, "b") {
		t.Error("forgot in no chunk")
	}
}

func TestForgetTombstoneRefCounts(t *testing.T) {
	for name, x := range map[string]struct {
		phase          string
		refs, pending  uint64
		row            string
		wantPhase      string
		wantRefs, left uint64
		fails          bool
	}{
		"one of two":         {TombstonePending, 2, 2, RefPending, TombstonePending, 1, 1, false},
		"the last pending":   {TombstonePending, 2, 1, RefPending, TombstoneDrained, 1, 0, false},
		"a confirmed one":    {TombstonePending, 2, 1, RefConfirmed, TombstonePending, 1, 1, false},
		"being built":        {TombstoneBuilding, 1, 1, RefPending, TombstoneBuilding, 0, 0, false},
		"none counted":       {TombstonePending, 0, 0, RefConfirmed, TombstonePending, 0, 0, true},
		"no pending counted": {TombstoneDrained, 1, 0, RefPending, TombstoneDrained, 1, 0, true},
	} {
		root := TombstoneRoot{Schema: TombstoneSchema, Volume: "v", FirstEpoch: 1, DeletionOperation: forgetOp, Phase: x.phase, RefCount: x.refs, PendingCount: x.pending}
		err := ForgetTombstoneRef(&root, TombstoneRefRow{Schema: TombstoneRowSchema, Ref: forgetRef("b", '2'), State: x.row})
		if (err != nil) != x.fails || root.Phase != x.wantPhase || root.RefCount != x.wantRefs || root.PendingCount != x.left {
			t.Errorf("%s: %v, %+v", name, err, root)
		}
	}
}
