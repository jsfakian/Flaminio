package csi

import (
	"context"
	"crypto/ed25519"
	"maps"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
)

// The volume limits of a StorageClass (docs/issues/75, S1, S5).

// qosMeta is a metadata service that can turn into an instance from before the limits, which does
// not see the field.
type qosMeta struct {
	metav1.MetadataServiceServer
	older            bool
	lose             bool // the answer of the next create
	creates, deletes int
}

func (m *qosMeta) CreateVolume(ctx context.Context, r *metav1.CreateVolumeRequest) (*metav1.CreateVolumeResponse, error) {
	m.creates++
	if m.older {
		r.Qos = nil
	}
	resp, err := m.MetadataServiceServer.CreateVolume(ctx, r)
	if m.lose {
		m.lose = false
		return nil, status.Error(codes.Unavailable, "answer lost")
	}
	return resp, err
}

func (m *qosMeta) CheckCreateVolume(ctx context.Context, r *metav1.CheckCreateVolumeRequest) (*metav1.CheckCreateVolumeResponse, error) {
	if m.older {
		r.Desired.Qos = nil
	}
	return m.MetadataServiceServer.CheckCreateVolume(ctx, r)
}

func (m *qosMeta) DeleteVolume(ctx context.Context, r *metav1.DeleteVolumeRequest) (*metav1.DeleteVolumeResponse, error) {
	m.deletes++
	return m.MetadataServiceServer.DeleteVolume(ctx, r)
}

func qosFixture(t *testing.T, on bool) (*qosMeta, *Controller) {
	t.Helper()
	store := kv.NewMem(nil)
	activateIdentity(t, store)
	svc := service.New(store, service.Options{TokenKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), QoS: on})
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:7411", StoreUuid: testStoreUUID("a")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "a", Capacity: &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}}); err != nil {
		t.Fatal(err)
	}
	m := &qosMeta{MetadataServiceServer: svc}
	return m, &Controller{Meta: serveMeta(t, m)}
}

func createWithQoS(c *Controller, id string, qos map[string]string) error {
	params := map[string]string{ParamReplicas: "1", ParamChunkSize: "1Mi"}
	maps.Copy(params, qos)
	_, err := c.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: id, CapacityRange: &csi.CapacityRange{RequiredBytes: mib}, Parameters: params,
		VolumeCapabilities: []*csi.VolumeCapability{blockCap()},
	})
	return err
}

func wantRefusal(t *testing.T, what string, err error, code codes.Code, text string) {
	t.Helper()
	if status.Code(err) != code || !strings.Contains(status.Convert(err).Message(), text) {
		t.Fatalf("%s: got %v, want %v %q", what, err, code, text)
	}
}

func wantStoredQoS(t *testing.T, c *Controller, id string, want *metav1.QosPolicy) {
	t.Helper()
	v, err := c.Meta.GetVolume(context.Background(), id)
	if err != nil || !proto.Equal(v.Qos, want) {
		t.Fatalf("%s: stored %v, %v, want %v", id, v.GetQos(), err, want)
	}
}

func TestControllerQoS(t *testing.T) {
	m, c := qosFixture(t, true)
	limits := map[string]string{"qosIops": "100", "qosBytesPerSecond": "2097152", "qosBurstIops": "7", "qosBurstBytes": "3145728"}
	stored := &metav1.QosPolicy{Iops: 100, BytesPerSecond: 2 * mib, BurstIops: 7, BurstBytes: 3 * mib}
	for _, what := range []string{"create", "retry"} {
		wantCode(t, what, createWithQoS(c, "v", limits), codes.OK)
		wantStoredQoS(t, c, "v", stored)
	}
	for name := range limits {
		other := maps.Clone(limits)
		other[name] = "4194304"
		wantCode(t, "another "+name, createWithQoS(c, "v", other), codes.AlreadyExists)
	}
	wantCode(t, "no policy", createWithQoS(c, "v", nil), codes.AlreadyExists)
	wantStoredQoS(t, c, "v", stored)

	wantCode(t, "zeros", createWithQoS(c, "u", map[string]string{"qosIops": "0", "qosBurstBytes": "0"}), codes.OK)
	wantCode(t, "unlimited retry", createWithQoS(c, "u", nil), codes.OK)
	wantStoredQoS(t, c, "u", nil)

	wantRefusal(t, "invalid policy", createWithQoS(c, "bad", map[string]string{"qosBurstIops": "1"}), codes.InvalidArgument, "qos: burst_iops needs iops")
	creates := m.creates
	for name := range limits {
		for _, value := range []string{"16Mi", "-1", "1e6", "", "18446744073709551616"} {
			err := createWithQoS(c, "bad", map[string]string{name: value})
			wantRefusal(t, name, err, codes.InvalidArgument, "parameter "+name+`="`+value+`": `)
		}
	}
	wantCode(t, "misspelt", createWithQoS(c, "bad", map[string]string{"qosIOPS": "1"}), codes.InvalidArgument)
	if m.creates != creates || m.deletes != 0 {
		t.Fatalf("%d creates of bad parameters, %d deletions", m.creates-creates, m.deletes)
	}
}

func TestControllerQoSMixedInstances(t *testing.T) {
	limits := map[string]string{"qosIops": "100"}
	const other = "exists with another QoS policy"

	_, c := qosFixture(t, false)
	wantRefusal(t, "switch off", createWithQoS(c, "v", limits), codes.ResourceExhausted, "qos: limits are off on this metadata service")
	_, err := c.Meta.GetVolume(context.Background(), "v")
	wantCode(t, "switch off: the volume", err, codes.NotFound)

	// An older instance drops the policy of a create. No call takes the volume for the one asked
	// for, and none deletes it: neither the retry on either instance, nor one after an attach.
	for _, lost := range []bool{false, true} {
		m, c := qosFixture(t, true)
		m.older, m.lose = true, lost
		if err := createWithQoS(c, "v", limits); lost {
			wantCode(t, "lost answer", err, codes.Unavailable)
		} else {
			wantRefusal(t, "create", err, codes.AlreadyExists, other)
		}
		wantRefusal(t, "retry on the older instance", createWithQoS(c, "v", limits), codes.AlreadyExists, other)
		m.older = false
		wantCode(t, "retry on a current instance", createWithQoS(c, "v", limits), codes.AlreadyExists)
		if _, err := c.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: "v", NodeId: "a", VolumeCapability: blockCap()}); err != nil {
			t.Fatal(err)
		}
		m.older = true
		wantRefusal(t, "retry after an attach", createWithQoS(c, "v", limits), codes.AlreadyExists, other)
		wantStoredQoS(t, c, "v", nil)
		if m.deletes != 0 {
			t.Fatalf("%d deletions", m.deletes)
		}
	}
}

// CheckCreateVolume of an older instance ignores the policy asked for, and returns none.
func TestControllerQoSOlderCheck(t *testing.T) {
	f := &geometryMetaFake{createCode: codes.AlreadyExists, actual: mib}
	m := &qosMeta{MetadataServiceServer: f, older: true}
	c := &Controller{Meta: serveMeta(t, m)}
	for _, name := range []string{"qosIops", "qosBytesPerSecond", "qosBurstIops", "qosBurstBytes"} { // each alone is a difference
		wantRefusal(t, name, createWithQoS(c, "v", map[string]string{name: "100"}), codes.AlreadyExists, "volume v exists with another QoS policy")
	}
	if f.checks != 4 || m.deletes != 0 {
		t.Fatalf("%d checks, %d deletions", f.checks, m.deletes)
	}
}
