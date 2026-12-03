package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func TestCreateUseAuthorityAtomic(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		for _, profile := range []metav1.UseProfile{0, 1, 2} {
			t.Run(fmt.Sprint(profile), func(t *testing.T) {
				store := &scheduledKV{KV: b}
				s := New(store, Options{TokenKey: initKey})
				addNodes(t, s, "a")
				id := fmt.Sprintf("create%d", profile)
				claims := 0
				var original domain.Header
				store.txnRev = func(ctx context.Context, c []kv.Cmp, o []kv.Op) (int64, bool, error) {
					rev, ok, e := b.TxnRev(ctx, c, o)
					if ok && e == nil {
						for _, op := range o {
							if op.Key == volumeKey(id) && !op.Delete {
								var h domain.Header
								if e := json.Unmarshal(op.Value, &h); e != nil {
									t.Fatal(e)
								}
								if h.Creating {
									claims++
									original = h
									if h.FirstEpoch != 0 || h.Use == nil || h.CreateSpec == nil || h.CreateSpec.UseProfile != domain.UseProfile(profile) || h.Use.Profile != domain.UseProfile(profile) || h.CreateOperation == "" || h.AdmissionGeneration == 0 {
										t.Fatalf("non-atomic hidden authority: %+v", h)
									}
									want := []domain.UseState{domain.UseUnknown, domain.UseSealedRaw, domain.UseFreshFs}[int(profile)]
									if h.Use.State != want || !bytes.Contains(op.Value, []byte(`"target_nonce":""`)) {
										t.Fatalf("hidden history: %s", op.Value)
									}
									if _, e := decodeHeaderBounded(op.Value); e != nil {
										t.Fatalf("hidden FE0 must decode: %v", e)
									}
									for _, call := range []func() error{func() error { _, e := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id}); return e }, func() error {
										_, e := s.Attach(ctx, &metav1.AttachRequest{Volume: id, Node: "a", UseProfile: profile})
										return e
									}} {
										if code(call()) != codes.NotFound {
											t.Fatal("hidden header exposed")
										}
									}
									list, e := s.ListVolumes(ctx, &metav1.ListVolumesRequest{})
									if e != nil {
										t.Fatal(e)
									}
									for _, v := range list.Ids {
										if v == id {
											t.Fatal("hidden header listed")
										}
									}
								}
							}
						}
					}
					return rev, ok, e
				}
				req := &metav1.CreateVolumeRequest{Id: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, UseProfile: profile}
				out, e := s.CreateVolume(context.Background(), req)
				if e != nil {
					t.Fatal(e)
				}
				h := header(t, b, id)
				if claims != 1 || h.FirstEpoch == 0 || h.Use == nil || !reflect.DeepEqual(h.Use, original.Use) || h.CreateOperation != original.CreateOperation || h.AdmissionGeneration != original.AdmissionGeneration || out.Volume.UseProfile != profile {
					t.Fatalf("finalized authority: claims%d %+v", claims, h)
				}
				for _, other := range []metav1.UseProfile{0, 1, 2} {
					x := proto.Clone(req).(*metav1.CreateVolumeRequest)
					x.UseProfile = other
					_, e := s.CreateVolume(context.Background(), x)
					_, ce := s.CheckCreateVolume(context.Background(), &metav1.CheckCreateVolumeRequest{Desired: x, RequiredBytes: mib})
					want := codes.AlreadyExists
					if other == profile {
						want = codes.OK
					}
					if code(e) != want || code(ce) != want {
						t.Fatalf("profile identity %d/%d: %v %v", profile, other, e, ce)
					}
				}
			})
		}
	})
}

func TestCreateUseAuthorityRecovery(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		ctx := context.Background()
		s := New(b, Options{})
		addNodes(t, s, "a")
		cs := domain.CreateSpec{SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1, UseProfile: 2}
		op := strings.Repeat("d", 32)
		u := domain.UseAuthority{Schema: 1, Profile: 2, State: domain.UseFreshFs}
		root := createRoot{Schema: createRootSchema, Volume: "recover-use", Spec: cs, State: rootCopying, ChunkCount: 1, Staged: 1}
		rb, _ := encodeRecord(root)
		cb, _ := encodeRecord(domain.Chunk{Replicas: []string{"a"}, ISR: []string{"a"}, ISRVer: 1})
		h := domain.Header{ID: root.Volume, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1, Creating: true, CreateOperation: op, CreateSpec: &cs, AdmissionGeneration: 1, Use: &u}
		hb, _ := encodeRecord(h)
		writeTestOps(t, b, kv.Op{Key: createRootKey(op), Value: rb}, kv.Op{Key: createBirthKey(h.ID), Value: []byte("1")}, kv.Op{Key: createPlanKey(op, 0), Value: cb}, kv.Op{Key: volumeKey(h.ID), Value: hb})
		if e := s.RunCreateRecovery(ctx); e != nil {
			t.Fatal(e)
		}
		got := header(t, b, h.ID)
		gotUse, _ := json.Marshal(got.Use)
		wantUse, _ := json.Marshal(u)
		if got.Creating || got.FirstEpoch == 0 || !bytes.Equal(gotUse, wantUse) || !got.CreateSpec.Equal(cs) || got.AdmissionGeneration != 1 {
			t.Fatalf("recovery changed authority: %+v", got)
		}
	})
}

func TestLegacyUseProfileCompatibility(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		ctx := context.Background()
		h := header(t, b, r.Volume)
		h.CreateSpec.UseProfile = 0
		h.Use = nil
		raw, _ := json.Marshal(h)
		raw = bytes.Replace(raw, []byte(`,"use_profile":0`), nil, 1)
		writeTestOps(t, b, kv.Op{Key: volumeKey(h.ID), Value: raw})
		for _, legacy := range []bool{false, true} {
			if legacy {
				h.CreateOperation = ""
				h.CreateSpec = nil
				writeTestHeader(t, b, h)
			}
			for _, profile := range []metav1.UseProfile{0, 1, 2} {
				req := &metav1.CreateVolumeRequest{Id: h.ID, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, UseProfile: profile}
				out, e := s.CreateVolume(ctx, req)
				_, ce := s.CheckCreateVolume(ctx, &metav1.CheckCreateVolumeRequest{Desired: req, RequiredBytes: mib})
				want := codes.AlreadyExists
				if profile == 0 {
					want = codes.OK
				}
				if code(e) != want || code(ce) != want {
					t.Fatalf("legacy%v p%d: %v %v", legacy, profile, e, ce)
				}
				if out != nil && (out.Volume.UseProfile != 0 || out.Volume.Initialization.State != 0) {
					t.Fatal("legacy gained authority")
				}
			}
		}
	})
}

func TestNonfreshUseRPCSealing(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		base := header(t, b, r.Volume)
		for _, desired := range []domain.UseProfile{0, 1, 2} {
			for _, mode := range []metav1.UseProfile{1, 2} {
				for _, missing := range []bool{false, true} {
					t.Run(fmt.Sprintf("desired%d/mode%d/missing%v", desired, mode, missing), func(t *testing.T) {
						h := base
						identity := *base.CreateSpec
						identity.UseProfile = desired
						h.CreateSpec = &identity
						h.Use = &domain.UseAuthority{Schema: 1}
						if missing {
							h.Use = nil
						}
						writeTestHeader(t, b, h)
						p, e := s.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: h.ID, Node: "a", FirstEpoch: h.FirstEpoch, Profile: mode})
						if e != nil || p.Volume.Epoch != h.Epoch || p.Volume.UseProfile != metav1.UseProfile(desired) {
							t.Fatalf("nonfresh Prepare: %+v %v", p, e)
						}
						att, e := New(b, Options{TokenKey: initKey}).Attach(context.Background(), &metav1.AttachRequest{Volume: h.ID, Node: "b", UseProfile: mode})
						if e != nil || att.Volume.UseProfile != metav1.UseProfile(desired) {
							t.Fatalf("fresh service Attach: %+v %v", att, e)
						}
						conflict := metav1.UseProfile(3 - int(mode))
						if _, e := s.Attach(context.Background(), &metav1.AttachRequest{Volume: h.ID, Node: "b", UseProfile: conflict}); code(e) != codes.FailedPrecondition {
							t.Fatalf("conversion: %v", e)
						}
						x := proto.Clone(r).(*metav1.InitializationRequest)
						x.Node = "b"
						x.ExpectedEpoch = att.Volume.Epoch
						if out, e := s.ReserveInitialization(context.Background(), x); out != nil || code(e) != codes.FailedPrecondition {
							t.Fatalf("nonfresh reserve: %+v %v", out, e)
						}
						if out, e := s.StartInitialization(context.Background(), x); out != nil || code(e) != codes.FailedPrecondition {
							t.Fatalf("nonfresh start: %+v %v", out, e)
						}
					})
				}
			}
		}
	})
}

func TestInitializationRPCValidationBeforeKV(t *testing.T) {
	// nil storage makes ANY accidental backend access a test failure, not a counted subset.
	s := New(nil, Options{TokenKey: initKey})
	good := &metav1.InitializationRequest{Volume: "v", Node: "a", FirstEpoch: 1, ExpectedEpoch: 2, Operation: initOp, TargetNonce: bytes.Repeat([]byte{7}, 32)}
	methods := []struct {
		name string
		call func(context.Context, *metav1.InitializationRequest) error
		read bool
	}{{"reserve", func(c context.Context, r *metav1.InitializationRequest) error {
		_, e := s.ReserveInitialization(c, r)
		return e
	}, false}, {"get", func(c context.Context, r *metav1.InitializationRequest) error {
		_, e := s.GetInitialization(c, r)
		return e
	}, true}, {"start", func(c context.Context, r *metav1.InitializationRequest) error {
		_, e := s.StartInitialization(c, r)
		return e
	}, false}, {"finish", func(c context.Context, r *metav1.InitializationRequest) error {
		_, e := s.FinishInitialization(c, r)
		return e
	}, false}}
	for _, m := range methods {
		for name, mut := range map[string]func(*metav1.InitializationRequest){"volume": func(r *metav1.InitializationRequest) { r.Volume = "v\nattach x" }, "node": func(r *metav1.InitializationRequest) { r.Node = strings.Repeat("n", 129) }, "incarnation": func(r *metav1.InitializationRequest) { r.FirstEpoch = 0 }, "uuid": func(r *metav1.InitializationRequest) { r.Operation = strings.ToUpper(initOp) }, "nonce-short": func(r *metav1.InitializationRequest) { r.TargetNonce = []byte{1} }, "nonce-zero": func(r *metav1.InitializationRequest) { r.TargetNonce = make([]byte, 32) }, "nonce-long": func(r *metav1.InitializationRequest) { r.TargetNonce = make([]byte, 33) }, "epoch": func(r *metav1.InitializationRequest) { r.ExpectedEpoch = 0 }} {
			if name == "epoch" && m.read {
				continue
			}
			t.Run(m.name+"/"+name, func(t *testing.T) {
				r := proto.Clone(good).(*metav1.InitializationRequest)
				mut(r)
				if e := m.call(context.Background(), r); code(e) != codes.InvalidArgument {
					t.Fatal(e)
				}
			})
		}
	}
	for _, p := range []metav1.UseProfile{-1, 256, 2147483647} {
		if _, e := s.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "a", FirstEpoch: 1, Profile: p}); code(e) != codes.InvalidArgument {
			t.Fatal(e)
		}
		if _, e := s.Attach(context.Background(), &metav1.AttachRequest{Volume: "v", Node: "a", UseProfile: p}); code(e) != codes.InvalidArgument {
			t.Fatal(e)
		}
		req := &metav1.CreateVolumeRequest{Id: "v", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, UseProfile: p}
		if _, e := s.CreateVolume(context.Background(), req); code(e) != codes.InvalidArgument {
			t.Fatal(e)
		}
		if _, e := s.CheckCreateVolume(context.Background(), &metav1.CheckCreateVolumeRequest{Desired: req}); code(e) != codes.InvalidArgument {
			t.Fatal(e)
		}
	}
}

func TestStoredUseAuthorityCorruption(t *testing.T) {
	backends(t, func(t *testing.T, b kv.KV) {
		s, r := initializationFixture(t, b)
		ctx := context.Background()
		h := header(t, b, r.Volume)
		raw, _ := json.Marshal(h)
		for _, bad := range []string{`null`, `{}`, `{"schema":1,"profile":2,"state":2,"op":"","node":"","epoch":0,"target_nonce":null}`, `{"schema":1,"profile":2,"state":2,"op":"","node":"","epoch":0,"target_nonce":"","State":2}`} {
			t.Run(bad, func(t *testing.T) {
				var m map[string]json.RawMessage
				_ = json.Unmarshal(raw, &m)
				m["use"] = json.RawMessage(bad)
				damaged, _ := json.Marshal(m)
				writeTestOps(t, b, kv.Op{Key: volumeKey(h.ID), Value: damaged})
				before, _, _ := b.Get(ctx, volumeKey(h.ID))
				calls := []func() error{func() error { _, e := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: h.ID}); return e }, func() error { _, e := s.Attach(ctx, &metav1.AttachRequest{Volume: h.ID, Node: "a"}); return e }, func() error {
					_, e := s.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: h.ID, Node: "a", FirstEpoch: r.FirstEpoch, Profile: 2})
					return e
				}, func() error { _, e := s.ReserveInitialization(ctx, r); return e }, func() error { _, e := s.GetInitialization(ctx, r); return e }, func() error { _, e := s.StartInitialization(ctx, r); return e }, func() error { _, e := s.FinishInitialization(ctx, r); return e }}
				for i, call := range calls {
					if e := call(); code(e) != codes.DataLoss {
						t.Fatalf("method%d: %v", i, e)
					}
				}
				after, _, _ := b.Get(ctx, before.Key)
				if before.Rev != after.Rev || !bytes.Equal(before.Value, after.Value) {
					t.Fatal("corruption normalized")
				}
			})
		}
		writeTestHeader(t, b, h)
	})
}

func TestStoredCreateProfileRootCompatibility(t *testing.T) {
	root := createRoot{Schema: createRootSchema, Volume: "legacy-root", Spec: domain.CreateSpec{SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1}, State: rootPreparing, ChunkCount: 1}
	raw, e := encodeRecord(root)
	if e != nil {
		t.Fatal(e)
	}
	old := bytes.Replace(raw, []byte(`,"use_profile":0`), nil, 1)
	if got, e := decodeRoot(old); e != nil || got.Spec.UseProfile != 0 {
		t.Fatalf("old root: %+v %v", got, e)
	}
	for _, replacement := range []string{`"use_profile":null`, `"use_profile":256`, `"use_profile":-1`, `"Use_Profile":0`, `"use_profile":0,"use_profile":0`} {
		bad := bytes.Replace(raw, []byte(`"use_profile":0`), []byte(replacement), 1)
		if _, e := decodeRoot(bad); code(e) != codes.DataLoss {
			t.Fatalf("bad root profile %s: %v", replacement, e)
		}
	}
}
