package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"math/big"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
	"github.com/flaminio/flaminio/pkg/pki"
)

var bg = context.Background()

func unhold(t *testing.T, s *Service, id, node string) *metav1.UnholdVolumeResponse {
	t.Helper()
	r, err := s.UnholdVolume(bg, &metav1.UnholdVolumeRequest{Volume: id, Node: node})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func maintain(t *testing.T, s *Service, id, node string) *metav1.AttachMaintenanceResponse {
	t.Helper()
	r, err := s.AttachMaintenance(bg, &metav1.AttachMaintenanceRequest{Volume: id, Node: node})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func startMaintenance(s *Service, id, node string) (*metav1.StartMaintenanceResponse, error) {
	return s.StartMaintenance(identityIO(node), &metav1.StartMaintenanceRequest{Volume: id, Node: node})
}

func endMaintenance(t *testing.T, s *Service, id, node string, epoch uint64) bool {
	t.Helper()
	r, err := s.EndMaintenance(identityIO(node), &metav1.EndMaintenanceRequest{Volume: id, Node: node, Epoch: epoch})
	if err != nil {
		t.Fatal(err)
	}
	return r.Applied
}

// holdRecord is what the five calls may change: the header, its revision and the gate's.
type holdRecord struct {
	epoch     uint64
	target    string
	hold      string
	rev, gate int64
}

func readHold(t *testing.T, s *Service, id string) holdRecord {
	t.Helper()
	h, rev, err := s.readIdentityHeader(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	_, gate, ok, err := s.readGate(bg, id)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	return holdRecord{h.Epoch, h.Target, h.Hold, rev, gate}
}

// checkHold compares the record with one of an epoch, target and mark. The gate has moved since
// before exactly if the epoch has.
func checkHold(t *testing.T, s *Service, id, what string, before holdRecord, epoch uint64, target, hold string) holdRecord {
	t.Helper()
	got := readHold(t, s, id)
	if got.epoch != epoch || got.target != target || got.hold != hold {
		t.Fatalf("%s: %+v, want epoch %d target %q hold %q", what, got, epoch, target, hold)
	}
	if (got.gate != before.gate) != (got.epoch != before.epoch) {
		t.Fatalf("%s: the gate went from %d to %d, the epoch from %d to %d", what, before.gate, got.gate, before.epoch, got.epoch)
	}
	return got
}

func checkUnchanged(t *testing.T, s *Service, id, what string, before holdRecord) {
	t.Helper()
	if got := readHold(t, s, id); got != before {
		t.Fatalf("%s: %+v became %+v", what, before, got)
	}
}

// holdVolume is a volume on nodes a and b, of one chunk or paged legacy, never attached; c is
// registered too. attach is its client attach.
func holdVolume(t *testing.T, s *Service, paged bool) (id string, attach func(node string, unless, only bool) (*metav1.Volume, error)) {
	t.Helper()
	addNodes(t, s, "a", "b")
	if !paged {
		if _, err := create(s, "v", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		addNodes(t, s, "c")
		return "v", func(node string, unless, only bool) (*metav1.Volume, error) {
			r, err := s.Attach(bg, &metav1.AttachRequest{Volume: "v", Node: node, UnlessTarget: unless, OnlyIfTarget: only})
			return r.GetVolume(), err
		}
	}
	legacy := testStoreUUID("incarnation")
	pagedVolume(t, s, "p", legacy)
	addNodes(t, s, "c")
	return "p", func(node string, unless, only bool) (*metav1.Volume, error) {
		r, err := s.AttachIdentityVolume(bg, &metav1.AttachIdentityVolumeRequest{
			Volume: "p", Node: node, AcceptedIdentityProfile: "identity-v4", LegacyIncarnation: uuidBytes(legacy),
			UnlessTarget: unless, OnlyIfTarget: only})
		return r.GetHeader(), err
	}
}

func bothKinds(t *testing.T, f func(t *testing.T, s *Service, key ed25519.PrivateKey, paged bool)) {
	for _, paged := range []bool{false, true} {
		t.Run(fmt.Sprintf("paged=%v", paged), func(t *testing.T) {
			backends(t, func(t *testing.T, store kv.KV) {
				s, key := keyedService(t, store)
				f(t, s, key, paged)
			})
		})
	}
}

// S1 to S6 and S11, each call applied and refused, through one life of a volume.
func TestMaintenanceCalls(t *testing.T) {
	bothKinds(t, func(t *testing.T, s *Service, _ ed25519.PrivateKey, paged bool) {
		id, attach := holdVolume(t, s, paged)
		answer := func(what string, v *metav1.Volume, at holdRecord, held, maintenance bool) {
			t.Helper()
			if v.GetId() != id || v.Epoch != at.epoch || v.Target != at.target || v.Held != held || v.Maintenance != maintenance || v.PagedLegacy != paged {
				t.Fatalf("%s answered %+v of %+v", what, v, at)
			}
		}

		// Never attached: not held.
		at := readHold(t, s, id)
		if r := unhold(t, s, id, "a"); r.Applied || r.Volume.Held {
			t.Fatalf("unhold of a volume never attached: %+v", r)
		}
		if _, err := startMaintenance(s, id, "a"); code(err) != codes.FailedPrecondition {
			t.Fatalf("start of a volume never attached: %v", err)
		}
		if endMaintenance(t, s, id, "a", at.epoch) {
			t.Fatal("end of a volume never attached applied")
		}
		checkUnchanged(t, s, id, "refusals before any attach", at)

		v, err := attach("a", false, false)
		if err != nil {
			t.Fatal(err)
		}
		at = checkHold(t, s, id, "client attach", at, at.epoch+1, "a", "")
		answer("a client attach", v, at, true, false)

		// Held: only an unhold naming the target applies.
		if r := unhold(t, s, id, "b"); r.Applied {
			t.Fatal("an unhold for another node applied")
		}
		r := maintain(t, s, id, "b")
		if r.Applied {
			t.Fatal("a maintenance attach took a held volume")
		}
		answer("a refused maintenance attach", r.Volume, at, true, false)
		if _, err := startMaintenance(s, id, "a"); code(err) != codes.FailedPrecondition {
			t.Fatalf("start of a held volume: %v", err)
		}
		if endMaintenance(t, s, id, "a", at.epoch) {
			t.Fatal("end of a held volume applied")
		}
		checkUnchanged(t, s, id, "refusals of a held volume", at)

		u := unhold(t, s, id, "a")
		at = checkHold(t, s, id, "unhold", at, at.epoch, "a", domain.HoldUnheld)
		if !u.Applied {
			t.Fatal("unhold not applied")
		}
		answer("unhold", u.Volume, at, false, false)
		if unhold(t, s, id, "a").Applied {
			t.Fatal("a repeated unhold applied")
		}
		if _, err := startMaintenance(s, id, "a"); code(err) != codes.FailedPrecondition {
			t.Fatalf("start of an unheld volume: %v", err)
		}
		checkUnchanged(t, s, id, "refusals of an unheld volume", at)

		r = maintain(t, s, id, "b")
		at = checkHold(t, s, id, "maintenance attach", at, at.epoch+1, "b", domain.HoldMaintenance)
		if !r.Applied {
			t.Fatal("maintenance attach not applied")
		}
		answer("maintenance attach", r.Volume, at, false, true)
		if _, err := startMaintenance(s, id, "a"); code(err) != codes.FailedPrecondition {
			t.Fatalf("start by another node: %v", err)
		}
		if unhold(t, s, id, "b").Applied || endMaintenance(t, s, id, "a", at.epoch) {
			t.Fatal("an unhold of a maintenance target, or an end by another node, applied")
		}
		checkUnchanged(t, s, id, "refusals under maintenance", at)

		st, err := startMaintenance(s, id, "b")
		if err != nil {
			t.Fatal(err)
		}
		at = checkHold(t, s, id, "start", at, at.epoch+1, "b", domain.HoldMaintenance)
		answer("start", st.Volume, at, false, true)
		if paged != (len(st.Volume.Chunks) == 0) {
			t.Fatalf("start answered %d chunks", len(st.Volume.Chunks))
		}

		for _, e := range []uint64{0, at.epoch - 1, at.epoch + 1} {
			if endMaintenance(t, s, id, "b", e) {
				t.Fatalf("end at epoch %d of %d applied", e, at.epoch)
			}
		}
		checkUnchanged(t, s, id, "ends at another epoch", at)
		if !endMaintenance(t, s, id, "b", at.epoch) {
			t.Fatal("end at its epoch not applied")
		}
		at = checkHold(t, s, id, "end", at, at.epoch, "b", domain.HoldUnheld)
		if endMaintenance(t, s, id, "b", at.epoch) {
			t.Fatal("a repeated end applied")
		}

		// Another maintenance attach replaces a standing one (S17).
		maintain(t, s, id, "b")
		maintain(t, s, id, "c")
		checkHold(t, s, id, "asked again elsewhere", at, at.epoch+2, "c", domain.HoldMaintenance)
	})
}

// S6: a record with a target and no mark is held. An unknown mark is too.
func TestMaintenanceRefusesUnmarkedAndUnknownRecords(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		id, attach := holdVolume(t, s, false)
		if _, err := attach("a", false, false); err != nil {
			t.Fatal(err)
		}
		for _, hold := range []string{"", "later"} {
			markHeader(t, s, id, hold)
			if r := maintain(t, s, id, "b"); r.Applied || !r.Volume.Held || r.Volume.Maintenance {
				t.Fatalf("hold %q: %+v", hold, r)
			}
			if v := getVolume(t, s, id); !v.Held || v.Maintenance {
				t.Fatalf("hold %q read as %+v", hold, v)
			}
		}
	})
}

// S5: a client attach in every mode takes a volume under maintenance, started or not, under a new
// epoch, and the maintenance target can then neither start nor end anything.
func TestClientAttachWinsOverMaintenance(t *testing.T) {
	bothKinds(t, func(t *testing.T, s *Service, _ ed25519.PrivateKey, paged bool) {
		id, attach := holdVolume(t, s, paged)
		prepare := func(node string, _, _ bool) (*metav1.Volume, error) {
			h, _, err := s.readIdentityHeader(bg, id)
			if err != nil {
				return nil, err
			}
			r, err := s.PrepareVolumeUse(bg, &metav1.PrepareVolumeUseRequest{Volume: id, Node: node, FirstEpoch: h.FirstEpoch})
			return r.GetVolume(), err
		}
		for _, x := range []struct {
			name, node   string
			unless, only bool
			attach       func(string, bool, bool) (*metav1.Volume, error)
		}{
			{"plain, same node", "b", false, false, attach},
			{"plain, another node", "a", false, false, attach},
			{"unless_target, same node", "b", true, false, attach},
			{"unless_target, another node", "a", true, false, attach},
			{"only_if_target", "b", false, true, attach},
			{"PrepareVolumeUse, same node", "b", false, false, prepare},
			{"PrepareVolumeUse, another node", "a", false, false, prepare},
		} {
			if paged && x.name[:5] == "Prepa" {
				continue // answers whole volumes only
			}
			for _, started := range []bool{false, true} {
				if !maintain(t, s, id, "b").Applied {
					t.Fatalf("%s: maintenance attach refused", x.name)
				}
				if started {
					if _, err := startMaintenance(s, id, "b"); err != nil {
						t.Fatal(err)
					}
				}
				at := readHold(t, s, id)
				v, err := x.attach(x.node, x.unless, x.only)
				if err != nil {
					t.Fatalf("%s: %v", x.name, err)
				}
				after := checkHold(t, s, id, x.name, at, at.epoch+1, x.node, "")
				if !v.Held || v.Maintenance || v.Epoch != after.epoch {
					t.Fatalf("%s answered %+v", x.name, v)
				}
				if _, err := startMaintenance(s, id, "b"); code(err) != codes.FailedPrecondition {
					t.Fatalf("%s: a start after it: %v", x.name, err)
				}
				if endMaintenance(t, s, id, "b", at.epoch) || endMaintenance(t, s, id, "b", after.epoch) {
					t.Fatalf("%s: an end after it applied", x.name)
				}
				checkUnchanged(t, s, id, x.name, after)
				if !unhold(t, s, id, x.node).Applied {
					t.Fatalf("%s: not unheld", x.name)
				}
			}
		}
		// The agent restarts only its own node's target.
		maintain(t, s, id, "b")
		at := readHold(t, s, id)
		if _, err := attach("a", false, true); code(err) != codes.FailedPrecondition {
			t.Fatalf("only_if_target of another node: %v", err)
		}
		checkUnchanged(t, s, id, "only_if_target of another node", at)
	})
}

// Lost races are decided on a new read: whichever of a maintenance attach and a publish commits
// first, the client holds the volume, and no other call applies to a record that moved on.
func TestMaintenanceRaces(t *testing.T) {
	for _, x := range []struct {
		name string
		// setup, then call with race between its read of the header and its write.
		setup, race, call func(t *testing.T, s *Service)
		epochs            uint64 // taken by race and call
		target            string
	}{
		{"publish during a maintenance attach", nil,
			func(t *testing.T, s *Service) { publish(t, s, "a") },
			func(t *testing.T, s *Service) {
				if r := maintain(t, s, "v", "b"); r.Applied || !r.Volume.Held || r.Volume.Target != "a" {
					t.Errorf("maintenance attach: %+v", r)
				}
			}, 1, "a"},
		{"maintenance attach during a publish", nil,
			func(t *testing.T, s *Service) {
				if !maintain(t, s, "v", "b").Applied {
					t.Error("maintenance attach refused")
				}
			},
			func(t *testing.T, s *Service) { publish(t, s, "a") }, 2, "a"},
		{"publish during a start",
			func(t *testing.T, s *Service) { maintain(t, s, "v", "b") },
			func(t *testing.T, s *Service) { publish(t, s, "b") },
			func(t *testing.T, s *Service) {
				if r, err := startMaintenance(s, "v", "b"); r != nil || code(err) != codes.FailedPrecondition {
					t.Errorf("start: %+v %v", r, err)
				}
			}, 1, "b"},
		{"publish during an end",
			func(t *testing.T, s *Service) { maintain(t, s, "v", "b") },
			func(t *testing.T, s *Service) { publish(t, s, "b") },
			func(t *testing.T, s *Service) {
				if endMaintenance(t, s, "v", "b", readHold(t, s, "v").epoch) {
					t.Error("end applied")
				}
			}, 1, "b"},
		{"publish elsewhere during an unhold",
			func(t *testing.T, s *Service) { publish(t, s, "b") },
			func(t *testing.T, s *Service) { publish(t, s, "a") },
			func(t *testing.T, s *Service) {
				if r := unhold(t, s, "v", "b"); r.Applied || !r.Volume.Held {
					t.Errorf("unhold: %+v", r)
				}
			}, 1, "a"},
	} {
		t.Run(x.name, func(t *testing.T) {
			interleaveStores(t, func(t *testing.T, store *interleaveKV) {
				s := newTestService(t, store, Options{})
				addNodes(t, s, "a", "b")
				if _, err := create(s, "v", 1, 2, 1); err != nil {
					t.Fatal(err)
				}
				if x.setup != nil {
					x.setup(t, s)
				}
				at := readHold(t, s, "v")
				raced := false
				hook := func() { raced = true; x.race(t, s) }
				// After the call has read the header, before it writes it.
				store.key = volumeKey("v")
				if x.name == "publish during an end" {
					// Its own argument reads the header first.
					first := func() { store.hook.Store(&hook) }
					store.hook.Store(&first)
				} else {
					store.hook.Store(&hook)
				}
				x.call(t, s)
				if !raced {
					t.Fatal("no race")
				}
				checkHold(t, s, "v", x.name, at, at.epoch+x.epochs, x.target, "")
			})
		})
	}
}

// publish is a CSI publish: PrepareVolumeUse aborts on a lost race, and Kubernetes repeats it.
func publish(t *testing.T, s *Service, node string) {
	t.Helper()
	h, _, err := s.readIdentityHeader(bg, "v")
	if err != nil {
		t.Error(err)
		return
	}
	for range 2 {
		var r *metav1.VolumeResponse
		r, err = s.PrepareVolumeUse(bg, &metav1.PrepareVolumeUseRequest{Volume: "v", Node: node, FirstEpoch: h.FirstEpoch})
		if err == nil && (!r.Volume.Held || r.Volume.Target != node) {
			t.Errorf("publish answered %+v", r.Volume)
		}
		if code(err) != codes.Aborted {
			break
		}
	}
	if err != nil {
		t.Error(err)
	}
}

// Every transition compares the header and the mode, and all but an unhold the mark of the forgotten
// nodes; one that takes an epoch, the gate and the
// tombstone's absence too, and only it writes the gate. A gate that moved meanwhile, as by an ISR
// change, is read again.
func TestMaintenanceConditions(t *testing.T) {
	backends(t, func(t *testing.T, backend kv.KV) {
		store := &scheduledKV{KV: backend}
		s, _ := keyedService(t, store)
		id, attach := holdVolume(t, s, false)
		if _, err := attach("a", false, false); err != nil {
			t.Fatal(err)
		}
		volume, gate, mode, tomb := volumeKey(id), replicaGateKey(id), identityModeKey(), tombstoneKey(id)
		for _, x := range []struct {
			name       string
			cmps, sets []string
			call       func() bool
		}{
			{"unhold", []string{volume, mode}, []string{volume}, func() bool { return unhold(t, s, id, "a").Applied }},
			{"attach", []string{volume, mode, forgottenKey, gate, tomb}, []string{volume, gate}, func() bool { return maintain(t, s, id, "b").Applied }},
			{"start", []string{volume, mode, forgottenKey, gate, tomb}, []string{volume, gate}, func() bool { _, err := startMaintenance(s, id, "b"); return err == nil }},
			{"end", []string{volume, mode, forgottenKey}, []string{volume}, func() bool { return endMaintenance(t, s, id, "b", readHold(t, s, id).epoch) }},
		} {
			before := readHold(t, s, id)
			tries := 0
			store.txnRev = func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
				tries++
				var compared, written []string
				for _, c := range cmps {
					compared = append(compared, c.Key)
					if (c.Rev == 0) != (c.Key == tomb || c.Key == forgottenKey) {
						t.Errorf("%s compares %s at %d", x.name, c.Key, c.Rev)
					}
				}
				for _, o := range ops {
					written = append(written, o.Key)
				}
				for _, l := range [][]string{compared, written, x.cmps, x.sets} {
					slices.Sort(l)
				}
				if !slices.Equal(compared, x.cmps) || !slices.Equal(written, x.sets) {
					t.Errorf("%s compares %v and writes %v", x.name, compared, written)
				}
				if tries == 1 && len(x.sets) == 2 {
					e, _, err := backend.Get(ctx, gate)
					if err != nil {
						return 0, false, err
					}
					writeTestOps(t, backend, kv.Op{Key: gate, Value: e.Value})
				}
				return backend.TxnRev(ctx, cmps, ops)
			}
			if !x.call() {
				t.Fatalf("%s did not apply", x.name)
			}
			store.txnRev = nil
			if want := len(x.sets); tries != want {
				t.Fatalf("%s: %d tries, want %d", x.name, tries, want)
			}
			if after := readHold(t, s, id); after.epoch != before.epoch+uint64(len(x.sets)-1) {
				t.Fatalf("%s: %+v became %+v", x.name, before, after)
			}
		}

		// A tombstone of the name refuses a new epoch, as for a client attach.
		at := readHold(t, s, id)
		writeTestOps(t, backend, kv.Op{Key: tomb, Value: []byte("{}")})
		if _, err := s.AttachMaintenance(bg, &metav1.AttachMaintenanceRequest{Volume: id, Node: "b"}); code(err) != codes.FailedPrecondition {
			t.Fatalf("over a tombstone: %v", err)
		}
		checkUnchanged(t, s, id, "over a tombstone", at)
	})
}

// The refusals that are errors, with nothing changed.
func TestMaintenanceErrors(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		id, attach := holdVolume(t, s, false)
		calls := map[string]func(volume, node string) error{
			"unhold": func(v, n string) error {
				_, err := s.UnholdVolume(bg, &metav1.UnholdVolumeRequest{Volume: v, Node: n})
				return err
			},
			"attach": func(v, n string) error {
				_, err := s.AttachMaintenance(bg, &metav1.AttachMaintenanceRequest{Volume: v, Node: n})
				return err
			},
			"start": func(v, n string) error { _, err := startMaintenance(s, v, n); return err },
			"end": func(v, n string) error {
				_, err := s.EndMaintenance(bg, &metav1.EndMaintenanceRequest{Volume: v, Node: n, Epoch: 1})
				return err
			},
		}
		all := func(what, volume, node string, want codes.Code) {
			t.Helper()
			for name, call := range calls {
				if err := call(volume, node); code(err) != want {
					t.Errorf("%s, %s: %v, want %v", name, what, err, want)
				}
			}
		}
		at := readHold(t, s, id)
		all("bad volume", "../v", "a", codes.InvalidArgument)
		all("bad node", id, "", codes.InvalidArgument)
		all("no volume", "none", "a", codes.NotFound)
		if err := calls["attach"](id, "ghost"); code(err) != codes.NotFound {
			t.Errorf("maintenance attach to an unregistered node: %v", err)
		}
		if _, err := s.ListMaintenance(bg, &metav1.ListMaintenanceRequest{}); code(err) != codes.InvalidArgument {
			t.Errorf("list of no node: %v", err)
		}
		for _, nonce := range [][]byte{make([]byte, 32), {1}} {
			if _, err := s.StartMaintenance(bg, &metav1.StartMaintenanceRequest{Volume: id, Node: "a", TargetNonce: nonce}); code(err) != codes.InvalidArgument {
				t.Errorf("nonce %x: %v", nonce, err)
			}
		}
		checkUnchanged(t, s, id, "errors", at)

		// The last epoch: no transition passes it; those that take none still apply.
		if _, err := attach("a", false, false); err != nil {
			t.Fatal(err)
		}
		rewriteHeader(t, s, id, func(h *domain.IdentityHeader) { h.Epoch = math.MaxUint64 })
		at = readHold(t, s, id)
		if maintain(t, s, id, "b").Applied {
			t.Error("a held volume at the last epoch was taken")
		}
		if !unhold(t, s, id, "a").Applied {
			t.Error("unhold at the last epoch refused")
		}
		if err := calls["attach"](id, "b"); code(err) != codes.FailedPrecondition {
			t.Errorf("maintenance attach at the last epoch: %v", err)
		}
		markHeader(t, s, id, domain.HoldMaintenance)
		if err := calls["start"](id, "a"); code(err) != codes.FailedPrecondition {
			t.Errorf("start at the last epoch: %v", err)
		}
		checkHold(t, s, id, "at the last epoch", at, math.MaxUint64, "a", domain.HoldMaintenance)
		if !endMaintenance(t, s, id, "a", math.MaxUint64) {
			t.Error("end at the last epoch refused")
		}

		for name, set := range map[string]func(*domain.IdentityHeader){
			"deleting": func(h *domain.IdentityHeader) { h.Hold, h.Deleting = domain.HoldMaintenance, true },
			"creating": func(h *domain.IdentityHeader) { h.Hold, h.Creating = domain.HoldMaintenance, true },
		} {
			if _, err := create(s, name, 1, 2, 1); err != nil {
				t.Fatal(err)
			}
			rewriteHeader(t, s, name, func(h *domain.IdentityHeader) { h.Target = "a"; set(h) })
			all(name, name, "a", codes.NotFound)
		}
		// What a client attach refuses to serve takes no maintenance epoch either. (A header without
		// its incarnation is not even read.)
		if _, err := create(s, "geometry", 1, 2, 1); err != nil {
			t.Fatal(err)
		}
		rewriteHeader(t, s, "geometry", func(h *domain.IdentityHeader) {
			h.Target, h.Hold, h.ChunkBytes = "a", domain.HoldMaintenance, 4097
		})
		before, _, err := s.readIdentityHeader(bg, "geometry")
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range []string{"attach", "start"} {
			if err := calls[call]("geometry", "a"); code(err) != codes.FailedPrecondition {
				t.Errorf("%s with an unsupported geometry: %v", call, err)
			}
		}
		if after, _, err := s.readIdentityHeader(bg, "geometry"); err != nil || !reflect.DeepEqual(after, before) {
			t.Errorf("unsupported geometry: %+v, was %+v, %v", after, before, err)
		}
		markHeader(t, s, "geometry", "")

		if l, err := s.ListMaintenance(bg, &metav1.ListMaintenanceRequest{Node: "a"}); err != nil || len(l.Entries) != 0 {
			t.Errorf("list with volumes being created and deleted: %v %v", l, err)
		}
	})
}

// S4: a start's token is the one an attach signs: the new epoch, the first epoch or the legacy
// incarnation, the node, and the data plane's nonce.
func TestStartMaintenanceToken(t *testing.T) {
	bothKinds(t, func(t *testing.T, s *Service, key ed25519.PrivateKey, paged bool) {
		id, _ := holdVolume(t, s, paged)
		maintain(t, s, id, "b")
		pub := key.Public().(ed25519.PublicKey)
		var last uint64
		for _, nonce := range [][]byte{nil, bytes.Repeat([]byte{7}, 32)} {
			r, err := s.StartMaintenance(identityIO("b"), &metav1.StartMaintenanceRequest{Volume: id, Node: "b", TargetNonce: nonce})
			if err != nil {
				t.Fatal(err)
			}
			h, _, err := s.readIdentityHeader(bg, id)
			if err != nil {
				t.Fatal(err)
			}
			c, err := captoken.Verify(pub, r.Token)
			if err != nil || c.Volume != id || c.Node != "b" || c.Epoch != h.Epoch || c.Epoch != r.Volume.Epoch || c.Epoch <= last ||
				c.FirstEpoch != h.FirstEpoch || !bytes.Equal(c.LegacyIncarnation, uuidBytes(h.LegacyIncarnation)) ||
				paged != (len(c.LegacyIncarnation) != 0) || time.Since(time.Unix(c.IssuedAt, 0)) > time.Minute {
				t.Fatalf("claims %+v of %+v: %v", c, h.Header, err)
			}
			last = c.Epoch
			if nonce == nil {
				if len(r.TargetHandoff) != 0 {
					t.Fatal("a handoff without a nonce")
				}
				continue
			}
			if _, err := captoken.VerifyHandoff(pub, captoken.HandoffNormal, nonce, r.Token, r.TargetHandoff); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// S15: a volume still to be formatted, or of unknown use, is maintained with its use left as it
// is, and is then formatted as if it had not been. A private initialization stays held.
func TestMaintenanceLeavesTheUse(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, r := initializationFixture(t, store)
		if _, err := create(s, "v", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		if !unhold(t, s, "init", "a").Applied {
			t.Fatal("a FreshFs volume was not unheld")
		}
		for id, want := range map[string]metav1.InitializationPhase{"init": 2, "v": 0} {
			state := func(when string) {
				t.Helper()
				if got := getVolume(t, s, id).Initialization; got.State != want {
					t.Fatalf("%s: %s is %v, want %v", when, id, got, want)
				}
			}
			state("before")
			if !maintain(t, s, id, "b").Applied {
				t.Fatalf("%s: maintenance attach refused", id)
			}
			state("attached")
			st, err := startMaintenance(s, id, "b")
			if err != nil {
				t.Fatal(err)
			}
			state("started")
			if !endMaintenance(t, s, id, "b", st.Volume.Epoch) {
				t.Fatalf("%s: end refused", id)
			}
			state("ended")
		}
		p, err := s.PrepareVolumeUse(bg, &metav1.PrepareVolumeUseRequest{Volume: "init", Node: "a", FirstEpoch: r.FirstEpoch, Profile: metav1.UseProfile_USE_PROFILE_EXT4})
		if err != nil {
			t.Fatal(err)
		}
		r.ExpectedEpoch = p.Volume.Epoch
		reserveInitialization(t, s, r)
		at := readHold(t, s, "init")
		if unhold(t, s, "init", "a").Applied || maintain(t, s, "init", "b").Applied {
			t.Fatal("a private initialization was unheld or taken")
		}
		checkUnchanged(t, s, "init", "private initialization", at)
	})
}

// held and maintenance are in every answer that has a volume, a page's header included.
func TestHeldInAnswers(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		id, attach := holdVolume(t, s, false)
		legacy := testStoreUUID("incarnation")
		pagedVolume(t, s, "p", legacy)
		attachPaged(t, s, "p", "a", legacy)
		if _, err := attach("a", false, false); err != nil {
			t.Fatal(err)
		}
		for _, x := range []struct {
			hold              string
			held, maintenance bool
		}{{"", true, false}, {domain.HoldUnheld, false, false}, {domain.HoldMaintenance, false, true}} {
			markHeader(t, s, id, x.hold)
			markHeader(t, s, "p", x.hold)
			page, err := s.ReadIdentityVolumePage(bg, &metav1.ReadIdentityVolumePageRequest{Volume: "p", Limit: 1, LegacyIncarnation: uuidBytes(legacy)})
			if err != nil {
				t.Fatal(err)
			}
			check, err := s.CheckCreateVolume(bg, &metav1.CheckCreateVolumeRequest{RequiredBytes: mib,
				Desired: &metav1.CreateVolumeRequest{Id: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}})
			if err != nil {
				t.Fatal(err)
			}
			for name, v := range map[string]*metav1.Volume{"page": page.Header, "get": getVolume(t, s, id), "check": check.Volume} {
				if v.Held != x.held || v.Maintenance != x.maintenance {
					t.Errorf("%s of hold %q: held %v, maintenance %v", name, x.hold, v.Held, v.Maintenance)
				}
			}
		}
	})
}

// ListMaintenance: the node's maintenance records and no other, by name, at most 1024.
func TestListMaintenance(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		addNodes(t, s, "a", "b")
		if _, err := create(s, "v", 1, 1, 1); err != nil {
			t.Fatal(err)
		}
		h, _, err := s.readIdentityHeader(bg, "v")
		if err != nil {
			t.Fatal(err)
		}
		put := func(id, target, hold string) {
			h.ID, h.Target, h.Hold = id, target, hold
			b, err := domain.EncodeIdentityHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			writeTestOps(t, store, kv.Op{Key: volumeKey(id), Value: b})
		}
		list := func(node string) []*metav1.MaintenanceEntry {
			t.Helper()
			r, err := s.ListMaintenance(bg, &metav1.ListMaintenanceRequest{Node: node})
			if err != nil {
				t.Fatal(err)
			}
			return r.Entries
		}
		put("m2", "a", domain.HoldMaintenance)
		put("m1", "a", domain.HoldMaintenance)
		put("m0", "b", domain.HoldMaintenance)
		put("held", "a", "")
		put("unheld", "a", domain.HoldUnheld)
		writeTestOps(t, store, kv.Op{Key: volumeKey("broken"), Value: []byte("{")})
		got := list("a")
		if len(got) != 2 || got[0].Volume != "m1" || got[1].Volume != "m2" || got[0].Epoch != h.Epoch {
			t.Fatalf("listed %v", got)
		}
		for i := range maxMaintenanceEntries + 1 {
			put(fmt.Sprintf("w%05d", i), "b", domain.HoldMaintenance)
		}
		got = list("b")
		if len(got) != 1024 || got[0].Volume != "m0" || got[1023].Volume != "w01022" {
			t.Fatalf("%d entries, from %v to %v", len(got), got[0], got[len(got)-1])
		}
	})
}

// S7: who may make each call. The volume is a's maintenance target.
func TestMaintenanceAuthorization(t *testing.T) {
	s, _ := keyedService(t, kv.NewMem(nil))
	ca, err := pki.NewCA("test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const admin, agentA, ioA, agentB, ioB, metaA = "admin", "agent a", "io a", "agent b", "io b", "meta a"
	ids := map[string]string{admin: pki.AdminID("lab", "ops"), agentA: pki.NodeID("lab", "a", "agent"), ioA: pki.NodeID("lab", "a", "io"),
		agentB: pki.NodeID("lab", "b", "agent"), ioB: pki.NodeID("lab", "b", "io"), metaA: pki.NodeID("lab", "a", "meta")}
	callers := map[string]context.Context{"anonymous": bg}
	for name, id := range ids {
		f := writeIdentity(t, ca, dir, name, id, pki.Client)
		cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		callers[name] = peer.NewContext(bg, &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}}})
	}
	for _, x := range []struct {
		method  string
		req     any
		allowed []string
	}{
		{"UnholdVolume", &metav1.UnholdVolumeRequest{Volume: "v", Node: "a"}, []string{admin}},
		{"AttachMaintenance", &metav1.AttachMaintenanceRequest{Volume: "v", Node: "a"}, []string{admin}},
		{"StartMaintenance", &metav1.StartMaintenanceRequest{Volume: "v", Node: "a"}, []string{ioA}},
		{"EndMaintenance", &metav1.EndMaintenanceRequest{Volume: "v", Node: "a", Epoch: 1}, []string{ioA}},
		{"ListMaintenance", &metav1.ListMaintenanceRequest{Node: "a"}, []string{admin, ioA}},
		{"StartMaintenance", &metav1.StartMaintenanceRequest{Volume: "v"}, nil},
		{"EndMaintenance", &metav1.EndMaintenanceRequest{Volume: "v"}, nil},
		{"ListMaintenance", &metav1.ListMaintenanceRequest{}, []string{admin}},
	} {
		for name, ctx := range callers {
			called := false
			_, err := s.Authorize(ctx, x.req, &grpc.UnaryServerInfo{FullMethod: "/flaminio.meta.v1.MetadataService/" + x.method},
				func(context.Context, any) (any, error) { called = true; return nil, nil })
			want := codes.PermissionDenied
			if name == "anonymous" {
				want = codes.Unauthenticated
			} else if slices.Contains(x.allowed, name) {
				want = codes.OK
			}
			if code(err) != want || called != (want == codes.OK) {
				t.Errorf("%s %v by %s: %v, want %v", x.method, x.req, name, err, want)
			}
		}
	}
}

// S7: one line for each maintenance attach, refused or not, each unhold and each end, with the
// caller, volume, node, epoch and revision; none for a start, or for a call that changes nothing.
func TestMaintenanceLog(t *testing.T) {
	stores(t, func(t *testing.T, s *Service) {
		id, attach := holdVolume(t, s, false)
		if _, err := attach("a", false, false); err != nil {
			t.Fatal(err)
		}
		logged := captureLog(t)
		as := func(id pki.Identity) context.Context {
			return context.WithValue(peer.NewContext(bg, &peer.Peer{
				Addr:     &net.TCPAddr{IP: net.IPv4(10, 77, 0, 4), Port: 40000},
				AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{{SerialNumber: big.NewInt(0xbeef)}}}},
			}), identityKey{}, id)
		}
		admin, io := as(pki.Identity{TrustDomain: td, Admin: "ops"}), as(pki.Identity{TrustDomain: td, Node: "b", Component: "io"})
		seen := 0
		step := func(msg, caller, node string, call func() error) {
			t.Helper()
			if err := call(); err != nil {
				t.Fatal(err)
			}
			lines := logged()[seen:]
			seen += len(lines)
			if msg == "" {
				if len(lines) != 0 {
					t.Fatalf("logged %v", lines)
				}
				return
			}
			at := readHold(t, s, id)
			if len(lines) != 1 {
				t.Fatalf("%s: %d lines", msg, len(lines))
			}
			for k, want := range map[string]any{"msg": msg, "caller": caller, "peer": "10.77.0.4:40000", "serial": "beef",
				"volume": id, "node": node, "epoch": float64(at.epoch), "revision": float64(at.rev)} {
				if lines[0][k] != want {
					t.Fatalf("%s: %s is %v, want %v", msg, k, lines[0][k], want)
				}
			}
		}
		attachM := func() error {
			_, err := s.AttachMaintenance(admin, &metav1.AttachMaintenanceRequest{Volume: id, Node: "b"})
			return err
		}
		unholdA := func() error {
			_, err := s.UnholdVolume(admin, &metav1.UnholdVolumeRequest{Volume: id, Node: "a"})
			return err
		}
		end := func() error {
			_, err := s.EndMaintenance(io, &metav1.EndMaintenanceRequest{Volume: id, Node: "b", Epoch: readHold(t, s, id).epoch})
			return err
		}
		ops, ioB := pki.AdminID(td, "ops"), pki.NodeID(td, "b", "io")
		step("maintenance attach refused", ops, "b", attachM)
		step("volume unheld", ops, "a", unholdA)
		step("", "", "", unholdA)
		step("maintenance attach", ops, "b", attachM)
		step("", "", "", func() error {
			_, err := s.StartMaintenance(io, &metav1.StartMaintenanceRequest{Volume: id, Node: "b"})
			return err
		})
		step("maintenance ended", ioB, "b", end)
		step("", "", "", end)
	})
}
