package kv_test

import (
	"context"
	"testing"
	"time"

	"github.com/flaminio/flaminio/meta/kv"
)

// Snapshot APIs used by replica grants (docs/issues/90/core-design.md).
func TestSnapshotSharedRevisionAndTTL(t *testing.T) {
	backends(t, func(t *testing.T, s kv.KV) {
		ctx := context.Background()
		if ok, err := s.Txn(ctx, nil, []kv.Op{{Key: "/snap/a", Value: []byte("1")}, {Key: "/snap/b", Value: []byte("2")}}); err != nil || !ok {
			t.Fatalf("seed: %v %v", ok, err)
		}
		snap, err := s.BeginSnapshot(ctx, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer s.EndSnapshot(ctx, snap.Handle)

		got, found, err := s.GetAt(ctx, snap, "/snap/a")
		if err != nil || !found || string(got.Value) != "1" {
			t.Fatalf("get at snapshot: %+v %v %v", got, found, err)
		}
		if _, found, err := s.GetAt(ctx, snap, "/snap/missing"); err != nil || found {
			t.Fatalf("absent key: found=%v err=%v", found, err)
		}
		if _, _, err := s.GetAt(ctx, kv.Snapshot{Revision: snap.Revision}, "/snap/a"); err == nil {
			t.Fatal("raw revision accepted")
		}
		if _, _, err := s.GetAt(ctx, kv.Snapshot{Handle: "00", Revision: snap.Revision}, "/snap/a"); err == nil {
			t.Fatal("unknown handle accepted")
		}

		page, next, complete, err := s.ListPage(ctx, snap, "/snap/", "", 1, 0)
		if err != nil || complete || next == "" || len(page) != 1 || page[0].Key != "/snap/a" {
			t.Fatalf("first page: %+v next=%q complete=%v err=%v", page, next, complete, err)
		}
		page, _, complete, err = s.ListPage(ctx, snap, "/snap/", next, 8, 0)
		if err != nil || !complete || len(page) != 1 || page[0].Key != "/snap/b" {
			t.Fatalf("second page: %+v complete=%v err=%v", page, complete, err)
		}

		if ok, err := s.Txn(ctx, nil, []kv.Op{{Key: "/snap/a", Value: []byte("changed")}}); err != nil || !ok {
			t.Fatalf("mutate: %v %v", ok, err)
		}
		got, found, err = s.GetAt(ctx, snap, "/snap/a")
		if err != nil || !found || string(got.Value) != "1" {
			t.Fatalf("snapshot changed under mutation: %+v %v %v", got, found, err)
		}

		ok, err := s.Check(ctx, []kv.Cmp{{Key: "/snap/a", Rev: got.Rev}})
		if err != nil || ok {
			t.Fatalf("stale check held: %v %v", ok, err)
		}
		cur, found, err := s.Get(ctx, "/snap/a")
		if err != nil || !found {
			t.Fatal(err)
		}
		ok, err = s.Check(ctx, []kv.Cmp{{Key: "/snap/a", Rev: cur.Rev}, {Key: "/snap/absent", Rev: 0}})
		if err != nil || !ok {
			t.Fatalf("current check: %v %v", ok, err)
		}

		s.EndSnapshot(ctx, snap.Handle)
		if _, _, err := s.GetAt(ctx, snap, "/snap/a"); err == nil {
			t.Fatal("released snapshot still readable")
		}
	})
}

func TestMemSnapshotExpiryCancelAndCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := kv.NewMem(func() time.Time { return now })
	ctx := context.Background()
	if ok, err := m.Txn(ctx, nil, []kv.Op{{Key: "/a", Value: []byte("1")}}); err != nil || !ok {
		t.Fatal(err)
	}
	snap, err := m.BeginSnapshot(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if _, _, err := m.GetAt(ctx, snap, "/a"); err == nil {
		t.Fatal("expired snapshot still readable")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.BeginSnapshot(cancelled, time.Second); err == nil {
		t.Fatal("cancelled BeginSnapshot succeeded")
	}

	handles := make([]string, 0, kv.MemSnapshotMaxHandles)
	for i := 0; i < kv.MemSnapshotMaxHandles; i++ {
		s, err := m.BeginSnapshot(ctx, kv.SnapshotMaxTTL)
		if err != nil {
			t.Fatalf("handle %d: %v", i, err)
		}
		handles = append(handles, s.Handle)
	}
	if _, err := m.BeginSnapshot(ctx, kv.SnapshotMaxTTL); err == nil {
		t.Fatal("handle cap +1 accepted")
	}
	for _, h := range handles {
		m.EndSnapshot(ctx, h)
	}

	big := kv.NewMem(nil)
	if ok, err := big.Txn(ctx, nil, []kv.Op{{Key: "/big", Value: make([]byte, kv.MemSnapshotMaxBytes)}}); err != nil || !ok {
		t.Fatalf("seed oversized snapshot: %v %v", ok, err)
	}
	if _, err := big.BeginSnapshot(ctx, time.Second); err == nil {
		t.Fatal("BeginSnapshot cloned past the 64MiB cap")
	}
}

// Grants at one revision share its image: two thirds of the cap serves every handle.
func TestMemSnapshotsOfARevisionShareItsImage(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := kv.NewMem(func() time.Time { return now })
	ctx := context.Background()
	big := make([]byte, kv.MemSnapshotMaxBytes*2/3)
	if ok, err := m.Txn(ctx, nil, []kv.Op{{Key: "/big", Value: big}, {Key: "/ttl", Value: []byte("1"), TTL: 10 * time.Second}}); err != nil || !ok {
		t.Fatalf("seed: %v %v", ok, err)
	}
	begin := func() kv.Snapshot {
		t.Helper()
		s, err := m.BeginSnapshot(ctx, kv.SnapshotMaxTTL)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	has := func(s kv.Snapshot, key string) bool {
		t.Helper()
		_, ok, err := m.GetAt(ctx, s, key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	first, second := begin(), begin()
	m.EndSnapshot(ctx, first.Handle)
	if !has(second, "/ttl") {
		t.Fatal("ending one handle changed another's image")
	}
	// The key's expiry is a change without a new revision, and a second image does not fit.
	now = now.Add(11 * time.Second)
	if _, err := m.BeginSnapshot(ctx, time.Second); err == nil {
		t.Fatal("an expired key's image was shared")
	}
	m.EndSnapshot(ctx, second.Handle)
	third := begin()
	if has(third, "/ttl") {
		t.Fatal("the new image holds an expired key")
	}
	if ok, err := m.Txn(ctx, nil, []kv.Op{{Key: "/other", Value: []byte("1")}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := m.BeginSnapshot(ctx, time.Second); err == nil {
		t.Fatal("two revisions fit under the cap, or an older image was shared")
	}
}
