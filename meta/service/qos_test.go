package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/testdata/geometry-interop/fixture"
)

const qosOff = "qos: limits are off on this metadata service"

var testQoS = domain.QoS{IOPS: 100, BytesPerSecond: 2 * mib, BurstIOPS: 7, BurstBytes: 3 * mib}

func testQoSPB() *metav1.QosPolicy {
	return &metav1.QosPolicy{Iops: 100, BytesPerSecond: 2 * mib, BurstIops: 7, BurstBytes: 3 * mib}
}

func qosRequest(id string, qos *metav1.QosPolicy) *metav1.CreateVolumeRequest {
	return &metav1.CreateVolumeRequest{Id: id, SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinIsr: 1, Qos: qos}
}

func createQoS(t *testing.T, s *Service, id string, qos *metav1.QosPolicy) *metav1.Volume {
	t.Helper()
	r, err := s.CreateVolume(bg, qosRequest(id, qos))
	if err != nil {
		t.Fatal(err)
	}
	return r.Volume
}

// refusedWith fails unless err is of code c and ends in text.
func refusedWith(t *testing.T, what string, err error, c codes.Code, text string) {
	t.Helper()
	if code(err) != c || !strings.HasSuffix(status.Convert(err).Message(), text) {
		t.Fatalf("%s: %v, want %v %q", what, err, c, text)
	}
}

func checkCreate(s *Service, r *metav1.CreateVolumeRequest) (*metav1.CheckCreateVolumeResponse, error) {
	return s.CheckCreateVolume(bg, &metav1.CheckCreateVolumeRequest{Desired: r})
}

func TestCreateVolumeStoresQoS(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := newTestService(t, store, Options{QoS: true})
		addNodes(t, s, "a")
		created := createQoS(t, s, "v", testQoSPB())
		checked, err := checkCreate(s, qosRequest("v", testQoSPB()))
		if err != nil {
			t.Fatal(err)
		}
		for what, v := range map[string]*metav1.Volume{"create": created, "get": getVolume(t, s, "v"), "check": checked.Volume, "repeat": createQoS(t, s, "v", testQoSPB())} {
			if !proto.Equal(v.Qos, testQoSPB()) {
				t.Errorf("%s: %v", what, v.Qos)
			}
		}
		if spec := header(t, store, "v").CreateSpec; spec.QoS != testQoS {
			t.Errorf("stored %+v", spec.QoS)
		}
		for i, none := range []*metav1.QosPolicy{nil, {}} {
			id := fmt.Sprintf("u%d", i)
			if v := createQoS(t, s, id, none); v.Qos != nil {
				t.Errorf("unlimited: %v", v.Qos)
			}
			if e, _, err := store.Get(bg, volumeKey(id)); err != nil || strings.Contains(string(e.Value), "qos") {
				t.Errorf("unlimited: stored %s, %v", e.Value, err)
			}
		}
		for i, other := range []*metav1.QosPolicy{nil, {Iops: 100}, {Iops: 101, BytesPerSecond: 2 * mib, BurstIops: 7, BurstBytes: 3 * mib}} {
			_, err := s.CreateVolume(bg, qosRequest("v", other))
			refusedWith(t, fmt.Sprint("create with other policy ", i), err, codes.AlreadyExists, `volume "v"`)
			_, err = checkCreate(s, qosRequest("v", other))
			refusedWith(t, fmt.Sprint("check with other policy ", i), err, codes.AlreadyExists, "existing volume creation parameters differ")
		}
		for rule, bad := range map[string]*metav1.QosPolicy{
			"burst_iops needs iops":                          {BurstIops: 1},
			"burst_bytes needs bytes_per_second":             {BurstBytes: mib},
			"bytes_per_second must be 0 or at least 1048576": {BytesPerSecond: mib - 1},
			"burst_bytes must be 0 or at least 1048576":      {BytesPerSecond: mib, BurstBytes: 1},
		} {
			_, err := s.CreateVolume(bg, qosRequest("bad", bad))
			refusedWith(t, "create", err, codes.InvalidArgument, "qos: "+rule)
			_, err = checkCreate(s, qosRequest("v", bad))
			refusedWith(t, "check", err, codes.InvalidArgument, "qos: "+rule)
		}
	})
}

// The switch refuses new limited volumes, and changes no answer for a volume or a deletion that is there.
func TestCreateVolumeQoSOff(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		on := newTestService(t, store, Options{QoS: true})
		addNodes(t, on, "a")
		limited := createQoS(t, on, "v", testQoSPB())
		createQoS(t, on, "gone", testQoSPB())
		if _, err := on.DeleteVolume(bg, &metav1.DeleteVolumeRequest{Id: "gone"}); err != nil {
			t.Fatal(err)
		}
		createQoS(t, on, "going", testQoSPB())
		h := headerOf(t, on, "going")
		h.Deleting = true
		b, err := domain.EncodeIdentityHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOps(t, store, kv.Op{Key: volumeKey("going"), Value: b})

		off := newTestService(t, store, Options{})
		before := dump(t, store)
		_, err = off.CreateVolume(bg, qosRequest("new", testQoSPB()))
		refusedWith(t, "a new volume", err, codes.FailedPrecondition, qosOff)
		if after := dump(t, store); len(after) != len(before) {
			t.Fatalf("the refusal left %d records, were %d", len(after), len(before))
		}
		if v := createQoS(t, off, "v", testQoSPB()); !proto.Equal(v, limited) {
			t.Fatalf("the same request: %v, was %v", v, limited)
		}
		if _, err := checkCreate(off, qosRequest("v", testQoSPB())); err != nil {
			t.Fatal(err)
		}
		_, err = off.CreateVolume(bg, qosRequest("v", &metav1.QosPolicy{Iops: 1}))
		refusedWith(t, "another policy", err, codes.AlreadyExists, `volume "v"`)
		_, err = off.CreateVolume(bg, qosRequest("gone", testQoSPB()))
		refusedWith(t, "a tombstone", err, codes.AlreadyExists, "still has a deletion tombstone")
		_, err = off.CreateVolume(bg, qosRequest("going", testQoSPB()))
		refusedWith(t, "a deletion", err, codes.Aborted, "is being deleted")
		_, err = off.CreateVolume(bg, qosRequest("new", &metav1.QosPolicy{BurstIops: 1}))
		refusedWith(t, "an invalid policy", err, codes.InvalidArgument, "burst_iops needs iops")
		createQoS(t, off, "new", nil)

		off.kv = &scheduledKV{KV: store, get: func(ctx context.Context, key string) (kv.Entry, bool, error) {
			if key == volumeKey("other") {
				return kv.Entry{}, false, errors.New("no etcd")
			}
			return store.Get(ctx, key)
		}}
		_, err = off.CreateVolume(bg, qosRequest("other", testQoSPB()))
		refusedWith(t, "a store error", err, codes.Unavailable, "no etcd")
	})
}

// A create that was admitted is finished whatever the switch, by a repeat or by the recovery.
func TestAdmittedCreateKeepsQoS(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		on := newTestService(t, store, Options{QoS: true})
		addNodes(t, on, "a")
		off := newTestService(t, store, Options{})
		for id, finish := range map[string]func() error{
			"repeated":  func() error { _, err := off.CreateVolume(bg, qosRequest("repeated", testQoSPB())); return err },
			"recovered": func() error { return off.RunCreateRecovery(bg) },
		} {
			admitted := false
			on.kv = &scheduledKV{KV: store,
				txnRev: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
					rev, ok, err := store.TxnRev(ctx, cmps, ops)
					admitted = admitted || ok && slices.ContainsFunc(ops, func(o kv.Op) bool { return o.Key == volumeKey(id) })
					return rev, ok, err
				},
				txn: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
					if admitted {
						return false, errors.New("cut")
					}
					return store.Txn(ctx, cmps, ops)
				}}
			if _, err := on.CreateVolume(bg, qosRequest(id, testQoSPB())); code(err) != codes.Unavailable || !header(t, store, id).Creating {
				t.Fatalf("%s: not cut: %v", id, err)
			}
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			if v := getVolume(t, off, id); !proto.Equal(v.Qos, testQoSPB()) {
				t.Fatalf("%s: %v", id, v.Qos)
			}
		}
	})
}

// A volume from before create identities is unlimited: a request with a policy is for another volume.
func TestVolumeWithoutCreateSpecMatchesNoQoS(t *testing.T) {
	limited := qosRequest("old", testQoSPB())
	h := domain.Header{ID: "old", SizeBytes: mib, ChunkBytes: mib, Replicas: 1, MinISR: 1, Epoch: 1, FirstEpoch: 1}
	chunk := domain.Chunk{Replicas: []string{"a"}, ISR: []string{"a"}, ISRVer: 1}
	creating := h
	creating.Creating, creating.Epoch, creating.FirstEpoch = true, 0, 0
	backends(t, func(t *testing.T, store kv.KV) {
		// Before the activation.
		s := New(store, Options{QoS: true})
		spec, err := requestedCreateSpec(limited)
		if err != nil {
			t.Fatal(err)
		}
		with, without := domain.CreateSpecFrom(spec), domain.CreateSpecFrom(spec)
		without.QoS = domain.QoS{}
		writeTestHeader(t, store, h)
		writeTestChunk(t, store, "old", 0, chunk)
		if _, err := s.resumeOrRefuse(bg, "old", with); !errors.Is(err, domain.ErrExists) {
			t.Fatalf("before the activation: %v", err)
		}
		if v, err := s.resumeOrRefuse(bg, "old", without); err != nil || v == nil {
			t.Fatalf("before the activation, unlimited: %v %v", v, err)
		}

		activateIdentityStore(t, store)
		addNodes(t, s, "a")
		writeTestHeader(t, store, h)
		writeTestChunk(t, store, "old", 0, chunk)
		_, err = s.CreateVolume(bg, limited)
		refusedWith(t, "create", err, codes.AlreadyExists, "existing legacy volume parameters differ")
		_, err = checkCreate(s, limited)
		refusedWith(t, "check", err, codes.AlreadyExists, "existing legacy volume parameters differ")
		createQoS(t, s, "old", nil)
		if r, err := checkCreate(s, qosRequest("old", nil)); err != nil || !r.LegacyIdentity {
			t.Fatalf("unlimited: %v %v", r, err)
		}

		// A matching request would roll this one back, and create it again.
		writeTestHeader(t, store, creating)
		_, err = s.CreateVolume(bg, limited)
		refusedWith(t, "create over a creation", err, codes.AlreadyExists, `volume "old"`)
	})
}

func getAs(ctx context.Context, s *Service, id string, enforces bool) (*metav1.Volume, error) {
	r, err := s.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id, EnforcesQos: enforces})
	return r.GetVolume(), err
}

func TestGetVolumeQoSNeedsAnEnforcingDataPlane(t *testing.T) {
	const refusal = "volume q has a QoS policy and this data plane does not enforce it"
	backends(t, func(t *testing.T, store kv.KV) {
		s := newTestService(t, store, Options{QoS: true})
		addNodes(t, s, "a")
		createQoS(t, s, "q", testQoSPB())
		createQoS(t, s, "u", nil)
		check := func(what string) {
			t.Helper()
			_, err := getAs(identityIO("a"), s, "q", false)
			refusedWith(t, what, err, codes.FailedPrecondition, refusal)
			if v, err := getAs(identityIO("a"), s, "q", true); err != nil || !proto.Equal(v.Qos, testQoSPB()) {
				t.Fatalf("%s, enforcing: %v %v", what, v, err)
			}
		}
		check("io")
		if v, err := getAs(identityIO("a"), s, "u", false); err != nil || v.Qos != nil {
			t.Fatalf("unlimited: %v %v", v, err)
		}
		for who, ctx := range map[string]context.Context{"agent": identityAgent("a"), "admin": adminContext(), "the service": bg} {
			if v, err := getAs(ctx, s, "q", false); err != nil || !proto.Equal(v.Qos, testQoSPB()) {
				t.Fatalf("%s: %v %v", who, v, err)
			}
		}
		// GetVolume takes its other read if it cannot read the mode.
		s.kv = &scheduledKV{KV: store, get: func(ctx context.Context, key string) (kv.Entry, bool, error) {
			if key == identityModeKey() {
				return kv.Entry{}, false, errors.New("no etcd")
			}
			return store.Get(ctx, key)
		}}
		check("io, by the other read")
	})
}

func TestGetVolumeQoSSwitchOff(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		on := newTestService(t, store, Options{QoS: true})
		addNodes(t, on, "a")
		createQoS(t, on, "q", testQoSPB())
		off := newTestService(t, store, Options{})
		if v := getVolume(t, off, "q"); !proto.Equal(v.Qos, testQoSPB()) {
			t.Fatal(v.Qos)
		}
		_, err := getAs(identityIO("a"), off, "q", false)
		refusedWith(t, "io", err, codes.FailedPrecondition, "this data plane does not enforce it")
		if _, err := getAs(identityIO("a"), off, "q", true); err != nil {
			t.Fatal(err)
		}
	})
}

// Every call that writes the header of a limited volume keeps its policy. A new writer belongs here.
func TestHeaderWritersKeepQoS(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s := newTestService(t, store, Options{QoS: true, VolumeExpansion: true, TTL: time.Minute, TokenKey: initKey})
		addNodes(t, s, "a", "b")
		writes := 0
		observe := func(ops []kv.Op, ok bool) {
			for _, o := range ops {
				if !ok || o.Key != volumeKey("v") || o.Delete {
					continue
				}
				writes++
				h, err := domain.DecodeIdentityHeader(o.Value)
				if err != nil || h.CreateSpec == nil || h.CreateSpec.QoS != testQoS {
					t.Errorf("wrote %s, %v", o.Value, err)
				}
			}
		}
		s.kv = &scheduledKV{KV: store,
			txn: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (bool, error) {
				ok, err := store.Txn(ctx, cmps, ops)
				observe(ops, ok)
				return ok, err
			},
			txnRev: func(ctx context.Context, cmps []kv.Cmp, ops []kv.Op) (int64, bool, error) {
				rev, ok, err := store.TxnRev(ctx, cmps, ops)
				observe(ops, ok)
				return rev, ok, err
			}}
		init := &metav1.InitializationRequest{Volume: "v", Node: "a", Operation: initOp, TargetNonce: slices.Repeat([]byte{7}, 32)}
		for _, x := range []struct {
			name   string
			writes int
			call   func() error
		}{
			{"CreateVolume", 2, func() error { // the admission and the end
				r := qosRequest("v", testQoSPB())
				r.UseProfile = metav1.UseProfile_USE_PROFILE_EXT4
				_, err := s.CreateVolume(bg, r)
				return err
			}},
			{"PrepareVolumeUse", 1, func() error {
				init.FirstEpoch = headerOf(t, s, "v").FirstEpoch
				r, err := s.PrepareVolumeUse(bg, &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "a", FirstEpoch: init.FirstEpoch, Profile: metav1.UseProfile_USE_PROFILE_EXT4})
				init.ExpectedEpoch = r.GetVolume().GetEpoch()
				return err
			}},
			{"ReserveInitialization", 1, func() error {
				r, err := s.ReserveInitialization(bg, init)
				init.ExpectedEpoch = r.GetEpoch()
				return err
			}},
			{"StartInitialization", 1, func() error { _, err := s.StartInitialization(bg, init); return err }},
			{"FinishInitialization", 1, func() error { _, err := s.FinishInitialization(bg, init); return err }},
			{"Attach", 1, func() error {
				_, err := s.Attach(bg, &metav1.AttachRequest{Volume: "v", Node: "a", UseProfile: metav1.UseProfile_USE_PROFILE_EXT4})
				return err
			}},
			{"ExpandVolume", 1, func() error { _, err := expandTo(s, "v", 2); return err }},
			{"UnholdVolume", 1, func() error { unhold(t, s, "v", "a"); return nil }},
			{"AttachMaintenance", 1, func() error { maintain(t, s, "v", "a"); return nil }},
			{"StartMaintenance", 1, func() error { _, err := startMaintenance(s, "v", "a"); return err }},
			{"EndMaintenance", 1, func() error { endMaintenance(t, s, "v", "a", headerOf(t, s, "v").Epoch); return nil }},
			{"ForgetNode", 2, func() error { // the fence of the test, and its end
				addNodes(t, s, "d")
				fence(t, s, "v", testIdentityRefs([]string{"d"})...)
				forget(t, s, "d")
				return nil
			}},
			{"DeleteVolume", 1, func() error { _, err := s.DeleteVolume(bg, &metav1.DeleteVolumeRequest{Id: "v"}); return err }},
		} {
			writes = 0
			if err := x.call(); err != nil || writes != x.writes {
				t.Fatalf("%s: %d writes of the header, want %d; %v", x.name, writes, x.writes, err)
			}
			if x.name == "DeleteVolume" {
				break
			}
			if v := getVolume(t, s, "v"); !proto.Equal(v.Qos, testQoSPB()) {
				t.Fatalf("%s: %v", x.name, v.Qos)
			}
		}
	})
}

// The longest create identity fits its own bound, and the records and answers that carry it fit theirs.
func TestLargestQoSRecordsFit(t *testing.T) {
	const most = math.MaxUint64
	id, node := fixture.VolumeID(1), fixture.NodeID(0)
	spec := domain.CreateSpec{
		SizeBytes: most - 4095, ChunkBytes: 1 << 63, Replicas: 5, MinISR: 5, PreferNode: node,
		Domain: domain.DomainZone, Policy: domain.PolicyBestEffort, UseProfile: domain.UseProfileExt4,
		QoS: domain.QoS{IOPS: most, BytesPerSecond: most, BurstIOPS: most, BurstBytes: most},
	}
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	sb, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	operation := strings.Repeat("a", 32)
	rb, err := encodeRecord(createRoot{Schema: createRootSchema, Volume: id, Spec: spec, State: rootPreparing,
		ChunkCount: math.MaxInt64, Staged: math.MaxUint32, Next: math.MaxUint32})
	if err != nil {
		t.Fatal(err)
	}
	if root, err := decodeRoot(rb); err != nil || root.Spec != spec {
		t.Fatalf("root: %+v %v", root, err)
	}
	fenced := make([]string, domain.MaxFenceHolders)
	for i := range fenced {
		fenced[i] = fixture.NodeID(i)
	}
	hb, err := domain.EncodeIdentityHeader(domain.IdentityHeader{
		Header: domain.Header{
			ID: id, SizeBytes: most, ChunkBytes: most, Replicas: 5, MinISR: 5, Epoch: most, FirstEpoch: most - 2, Target: node,
			Hold: domain.HoldMaintenance, CreateOperation: operation, CreateSpec: &spec, AdmissionGeneration: math.MaxInt64,
			Use: &domain.UseAuthority{Schema: 1, Profile: domain.UseProfileExt4, State: domain.UseReadyFs, Operation: initOp,
				Node: node, Epoch: most - 1, TargetNonce: slices.Repeat([]byte{7}, 32)},
			FailureDomain: "zone", FailureDomainPolicy: "best-effort",
		},
		IdentitySchema: domain.IdentitySchema, FencedRefs: testIdentityRefs(fenced),
	})
	if err != nil {
		t.Fatal(err)
	}
	if h, err := domain.DecodeIdentityHeader(hb); err != nil || *h.CreateSpec != spec {
		t.Fatalf("header: %+v %v", h, err)
	}
	t.Logf("identity %d of %d bytes, root %d of %d, header %d of %d", len(sb), domain.MaxCreateIdentityBytes,
		len(rb), domain.MaxCreateRecordBytes, len(hb), domain.MaxIdentityHeaderBytes)
	for r := 1; r <= 5; r++ {
		v := fixture.InitializationVolume(r)
		v.CreateSpec.QoS = spec.QoS
		if err := fullVolumeBounds(v); err != nil {
			t.Errorf("RF %d: %v", r, err)
		}
		v.Chunks = v.Chunks[:1]
		if err := fullVolumeBounds(v); err != nil {
			t.Errorf("RF %d, one chunk: %v", r, err)
		}
	}
}
