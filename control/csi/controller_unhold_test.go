package csi

import (
	"context"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
)

// The controller's unhold and its publish beside older metadata instances (docs/issues/17,
// S1, S2, S19).

func unpublishWith(c *Controller, volume, node string) error {
	_, err := c.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: volume, NodeId: node})
	return err
}

func TestControllerUnpublishUnholds(t *testing.T) {
	m := metaFixture(t)
	c := &Controller{Meta: m}
	wantCode(t, "create", createWith(t, c, "pvc", blockCap()), codes.OK)
	// want checks the record; it returns its epoch.
	want := func(what, target string, held bool) uint64 {
		t.Helper()
		v, err := m.GetVolume(context.Background(), "pvc")
		if err != nil || v.GetTarget() != target || v.GetHeld() != held {
			t.Fatalf("%s: target %q held %v %v, want %q %v", what, v.GetTarget(), v.GetHeld(), err, target, held)
		}
		return v.GetEpoch()
	}
	publish := func(node string) {
		t.Helper()
		if _, err := publishWith(c, "pvc", node, blockCap()); err != nil {
			t.Fatalf("publish to %s: %v", node, err)
		}
	}

	wantCode(t, "no node, never published", unpublishWith(c, "pvc", ""), codes.OK)
	want("never published", "", false)

	// No such volume can exist, so there is nothing to retry for.
	for _, node := range []string{"", "a"} {
		wantCode(t, "invalid volume id", unpublishWith(c, "a/b", node), codes.OK)
	}

	publish("a")
	e := want("published", "a", true)
	wantCode(t, "late, for another node", unpublishWith(c, "pvc", "b"), codes.OK)
	if got := want("late unpublish", "a", true); got != e {
		t.Fatalf("late unpublish: epoch %d, was %d", got, e)
	}
	for _, what := range []string{"unpublish", "repeated unpublish"} {
		wantCode(t, what, unpublishWith(c, "pvc", "a"), codes.OK)
		if got := want(what, "a", false); got != e {
			t.Fatalf("%s: epoch %d, was %d", what, got, e)
		}
	}

	// The same node again: a new epoch, and held.
	publish("a")
	if got := want("published again", "a", true); got != e+1 {
		t.Fatalf("publish after an unpublish: epoch %d, was %d", got, e)
	}
	// No node: the record's target.
	wantCode(t, "no node", unpublishWith(c, "pvc", ""), codes.OK)
	want("no node", "a", false)
	wantCode(t, "no node, repeated", unpublishWith(c, "pvc", ""), codes.OK)

	if _, err := c.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc"}); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"a", ""} {
		wantCode(t, "gone, node "+node, unpublishWith(c, "pvc", node), codes.OK)
		wantCode(t, "never existed, node "+node, unpublishWith(c, "nope", node), codes.OK)
	}
	wantCode(t, "no volume id", unpublishWith(c, "", "a"), codes.InvalidArgument)
}

// scriptedMeta is a metadata instance that answers from functions, counting calls.
type scriptedMeta struct {
	metav1.MetadataServiceClient
	get                     func() (*metav1.Volume, error)
	prepare                 func() (*metav1.Volume, error)
	unhold                  func() error
	gets, prepares, unholds int
}

func (s *scriptedMeta) GetVolume(context.Context, *metav1.GetVolumeRequest, ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	s.gets++
	v, err := s.get()
	if err != nil {
		return nil, err
	}
	return &metav1.GetVolumeResponse{Volume: v}, nil
}

func (s *scriptedMeta) PrepareVolumeUse(context.Context, *metav1.PrepareVolumeUseRequest, ...grpc.CallOption) (*metav1.VolumeResponse, error) {
	s.prepares++
	v, err := s.prepare()
	if err != nil {
		return nil, err
	}
	return &metav1.VolumeResponse{Volume: v}, nil
}

func (s *scriptedMeta) UnholdVolume(context.Context, *metav1.UnholdVolumeRequest, ...grpc.CallOption) (*metav1.UnholdVolumeResponse, error) {
	s.unholds++
	if err := s.unhold(); err != nil {
		return nil, err
	}
	return &metav1.UnholdVolumeResponse{}, nil
}

func TestControllerUnpublishReturnsFailures(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.Aborted, codes.Internal, codes.PermissionDenied, codes.FailedPrecondition, codes.InvalidArgument, codes.DataLoss} {
		fail := status.Error(code, "refused")
		s := &scriptedMeta{
			get:    func() (*metav1.Volume, error) { return nil, fail },
			unhold: func() error { return fail },
		}
		c := &Controller{Meta: &Meta{clients: []metav1.MetadataServiceClient{s}}}
		wantCode(t, "unhold "+code.String(), unpublishWith(c, "v", "a"), code)
		if s.unholds != 1 {
			t.Fatalf("%v: %d unholds", code, s.unholds)
		}
		wantCode(t, "read "+code.String(), unpublishWith(c, "v", ""), code)
		if s.gets != 1 || s.unholds != 1 {
			t.Fatalf("%v, no node: %d reads, %d unholds", code, s.gets, s.unholds)
		}
	}
}

// olderMeta is an instance that predates the hold, over the same store as next: it lacks
// UnholdVolume, does not know Volume.held, and refuses a record with a mark as damage. With
// silent, it reads such a record, and its publish to the record's target writes nothing.
func olderMeta(next metav1.MetadataServiceClient, volume string, silent bool) *scriptedMeta {
	read := func() (*metav1.Volume, error) {
		r, err := next.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: volume})
		if err != nil {
			return nil, err
		}
		v := proto.Clone(r.GetVolume()).(*metav1.Volume)
		if v.GetTarget() != "" && !v.GetHeld() && !silent {
			return nil, status.Error(codes.DataLoss, `unknown field "hold"`)
		}
		v.Held = false
		return v, nil
	}
	return &scriptedMeta{get: read, prepare: read, unhold: func() error { return status.Error(codes.Unimplemented, "unknown method UnholdVolume") }}
}

func TestControllerMovesPastAnOlderInstance(t *testing.T) {
	ctx := context.Background()
	for _, silent := range []bool{false, true} {
		direct := metaFixture(t)
		wantCode(t, "create", createWith(t, &Controller{Meta: direct}, "pvc", blockCap()), codes.OK)
		if _, err := publishWith(&Controller{Meta: direct}, "pvc", "a", blockCap()); err != nil {
			t.Fatal(err)
		}
		current := direct.clients[1]
		older := olderMeta(current, "pvc", silent)
		m := &Meta{clients: []metav1.MetadataServiceClient{older, current}}
		c := &Controller{Meta: m}
		held := func() (bool, uint64) {
			v, err := direct.GetVolume(ctx, "pvc")
			if err != nil {
				t.Fatal(err)
			}
			return v.GetHeld(), v.GetEpoch()
		}
		_, before := held()

		for _, node := range []string{"a", ""} {
			m.preferred.Store(0)
			calls := older.unholds
			wantCode(t, "unpublish", unpublishWith(c, "pvc", node), codes.OK)
			if h, _ := held(); h || older.unholds != calls+1 || m.preferred.Load() != 1 {
				t.Fatalf("silent %v, unpublish node %q: held %v, %d older calls, preferred %d", silent, node, h, older.unholds-calls, m.preferred.Load())
			}

			m.preferred.Store(0)
			prepares := older.prepares
			epoch, err := publishWith(c, "pvc", "a", blockCap())
			if err != nil {
				t.Fatalf("silent %v, publish: %v", silent, err)
			}
			h, after := held()
			if !h || after != before+1 || epoch == "" || m.preferred.Load() != 1 {
				t.Fatalf("silent %v, publish: held %v, epoch %d after %d, preferred %d", silent, h, after, before, m.preferred.Load())
			}
			if silent && older.prepares != prepares+1 {
				t.Fatalf("the older instance was not asked to publish: %d", older.prepares-prepares)
			}
			before = after
		}
	}
}

func TestMetaOnlyOlderInstances(t *testing.T) {
	ctx := context.Background()
	const message = "the metadata service is older than this driver"
	const damaged = "the volume's record is damaged, or " + message + ": volume header: bad"
	lacks := status.Error(codes.Unimplemented, "unknown method")
	damage := status.Error(codes.DataLoss, "volume header: bad")
	down := status.Error(codes.Unavailable, "refused")
	unheld := (error)(nil) // a publish answered without held; for an unhold, a success
	for _, x := range []struct {
		name       string
		errs       [2]error
		publish    codes.Code
		message    string // the publish's, and the unhold's unless it succeeds
		unholdable bool
	}{
		{"both lack the call", [2]error{lacks, lacks}, codes.Unavailable, message, false},
		{"both answer without held", [2]error{unheld, unheld}, codes.Unavailable, message, true},
		{"one lacks the call, one is down", [2]error{lacks, down}, codes.Unavailable, message, false},
		{"both report damage", [2]error{damage, damage}, codes.DataLoss, "volume header: bad", false},
		{"one reports damage, one lacks the call", [2]error{damage, lacks}, codes.Unavailable, damaged, false},
		{"one reports damage, one is down", [2]error{damage, down}, codes.Unavailable, damaged, false},
		{"both down", [2]error{down, down}, codes.Unavailable, "refused", false},
	} {
		m := &Meta{}
		var instances []*scriptedMeta
		for _, err := range x.errs {
			s := &scriptedMeta{
				get:     func() (*metav1.Volume, error) { return &metav1.Volume{Id: "v"}, err },
				prepare: func() (*metav1.Volume, error) { return &metav1.Volume{Id: "v", Target: "a"}, err },
				unhold:  func() error { return err },
			}
			instances = append(instances, s)
			m.clients = append(m.clients, s)
		}
		// Asked from the second on, so that preferring either old instance would show.
		m.preferred.Store(1)
		r, err := m.PrepareVolumeUse(ctx, &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "a"})
		if r != nil || status.Code(err) != x.publish || status.Convert(err).Message() != x.message || m.preferred.Load() != 1 {
			t.Fatalf("%s: publish %v %v, preferred %d", x.name, r, err, m.preferred.Load())
		}
		if instances[0].prepares != 1 || instances[1].prepares != 1 {
			t.Fatalf("%s: publishes %d and %d", x.name, instances[0].prepares, instances[1].prepares)
		}
		err = m.UnholdVolume(ctx, "v", "a")
		if x.unholdable {
			wantCode(t, x.name, err, codes.OK)
			continue
		}
		if status.Code(err) != x.publish || status.Convert(err).Message() != x.message || m.preferred.Load() != 1 {
			t.Fatalf("%s: unhold %v, preferred %d", x.name, err, m.preferred.Load())
		}
	}
}

// Other calls take an older instance's answer as they always did.
func TestMetaOtherCallsKeepAnyAnswer(t *testing.T) {
	damaged := &scriptedMeta{get: func() (*metav1.Volume, error) { return nil, status.Error(codes.DataLoss, "bad") }}
	good := &scriptedMeta{get: func() (*metav1.Volume, error) { return &metav1.Volume{Id: "v"}, nil }}
	m := &Meta{clients: []metav1.MetadataServiceClient{damaged, good}}
	_, err := m.GetVolume(context.Background(), "v")
	wantCode(t, "plain read", err, codes.DataLoss)
	if good.gets != 0 || m.preferred.Load() != 0 {
		t.Fatalf("a plain read moved on: %d reads, preferred %d", good.gets, m.preferred.Load())
	}
	v, err := m.GetVolumePastOlder(context.Background(), "v")
	if err != nil || v.GetId() != "v" || m.preferred.Load() != 1 {
		t.Fatalf("read past an older instance: %v %v, preferred %d", v, err, m.preferred.Load())
	}
}

// S12: the data plane's two answers to a client attach that waited for the node's maintenance
// target, through the real control socket.
func TestAttachWaitingForMaintenanceThroughTheSocket(t *testing.T) {
	for _, x := range []struct {
		answer string
		code   codes.Code
	}{
		{"error: v: the maintenance target did not end within 30 s", codes.Unavailable},
		{"error: v: the attach's time ran out waiting for the maintenance target to end", codes.DeadlineExceeded},
		{"error: w: the attach's time ran out waiting for the maintenance target to end", codes.Unavailable},
	} {
		dp := ControlSocket{Path: controlServer(t, 0, x.answer, nil)}
		_, err := dp.AttachOperation(context.Background(), "v", testOperation, []byte("t"), make([]byte, 134))
		if err == nil || err.Error() != "data plane: "+strings.TrimPrefix(x.answer, "error: ") {
			t.Fatalf("%q reached the plugin as %v", x.answer, err)
		}
		wantCode(t, x.answer, attachError("v", err), x.code)
	}
}
