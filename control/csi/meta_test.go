package csi

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type initializationMetaClient struct {
	metav1.MetadataServiceClient
	call func(context.Context, string, proto.Message) (proto.Message, error)
}

func (c initializationMetaClient) PrepareVolumeUse(x context.Context, r *metav1.PrepareVolumeUseRequest, _ ...grpc.CallOption) (*metav1.VolumeResponse, error) {
	v, e := c.call(x, "prepare", r)
	if v == nil {
		return nil, e
	}
	return v.(*metav1.VolumeResponse), e
}
func (c initializationMetaClient) ReserveInitialization(x context.Context, r *metav1.InitializationRequest, _ ...grpc.CallOption) (*metav1.InitializationResponse, error) {
	v, e := c.call(x, "reserve", r)
	if v == nil {
		return nil, e
	}
	return v.(*metav1.InitializationResponse), e
}
func (c initializationMetaClient) GetInitialization(x context.Context, r *metav1.InitializationRequest, _ ...grpc.CallOption) (*metav1.InitializationResponse, error) {
	v, e := c.call(x, "get", r)
	if v == nil {
		return nil, e
	}
	return v.(*metav1.InitializationResponse), e
}
func (c initializationMetaClient) StartInitialization(x context.Context, r *metav1.InitializationRequest, _ ...grpc.CallOption) (*metav1.InitializationResponse, error) {
	v, e := c.call(x, "start", r)
	if v == nil {
		return nil, e
	}
	return v.(*metav1.InitializationResponse), e
}
func (c initializationMetaClient) FinishInitialization(x context.Context, r *metav1.InitializationRequest, _ ...grpc.CallOption) (*metav1.VolumeResponse, error) {
	v, e := c.call(x, "finish", r)
	if v == nil {
		return nil, e
	}
	return v.(*metav1.VolumeResponse), e
}

func TestMetaInitializationStartDispatchesOnce(t *testing.T) {
	for _, failure := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.Canceled} {
		t.Run(failure.String(), func(t *testing.T) {
			var calls [2]atomic.Int32
			r := &metav1.InitializationRequest{Volume: "v", Node: "a", FirstEpoch: 10, ExpectedEpoch: 12, Operation: "12345678-1234-4234-8234-123456789abc", TargetNonce: make([]byte, 32)}
			m := &Meta{}
			for i := range 2 {
				m.clients = append(m.clients, initializationMetaClient{call: func(ctx context.Context, method string, got proto.Message) (proto.Message, error) {
					calls[i].Add(1)
					if method != "start" || !proto.Equal(got, r) {
						t.Fatal("Start request changed")
					}
					if d, ok := ctx.Deadline(); !ok || time.Until(d) > attemptTimeout {
						t.Fatal("unbounded Start")
					}
					return nil, status.Error(failure, "committed; reply lost")
				}})
			}
			m.preferred.Store(1)
			out, e := m.StartInitialization(context.Background(), r)
			if out != nil || status.Code(e) != failure || calls[0].Load() != 0 || calls[1].Load() != 1 || m.preferred.Load() != 1 {
				t.Fatalf("Start replayed: %+v %v calls%d/%d", out, e, calls[0].Load(), calls[1].Load())
			}
		})
	}
}

func TestMetaInitializationSafeFailover(t *testing.T) {
	for _, method := range []string{"prepare", "reserve", "get", "finish"} {
		t.Run(method, func(t *testing.T) {
			var calls [2]int
			expected := &metav1.InitializationRequest{Volume: "v", Node: "a", FirstEpoch: 10, ExpectedEpoch: 12, Operation: "12345678-1234-4234-8234-123456789abc", TargetNonce: []byte{7}}
			prepare := &metav1.PrepareVolumeUseRequest{Volume: "v", Node: "a", FirstEpoch: 10, Profile: 2}
			volume := &metav1.Volume{Id: "v", Held: true, Epoch: 12, UseProfile: 2, Initialization: &metav1.InitializationState{State: 3, Operation: expected.Operation, Node: "a", Epoch: 12, FirstEpoch: 10, EffectiveProfile: 2}}
			m := &Meta{}
			for i := range 2 {
				m.clients = append(m.clients, initializationMetaClient{call: func(ctx context.Context, name string, r proto.Message) (proto.Message, error) {
					calls[i]++
					want := proto.Message(expected)
					if method == "prepare" {
						want = prepare
					}
					if name != method || !proto.Equal(r, want) {
						t.Fatalf("request changed %s %+v", name, r)
					}
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("no deadline")
					}
					if i == 0 {
						return nil, status.Error(codes.Unavailable, "partition")
					}
					if method == "prepare" || method == "finish" {
						return &metav1.VolumeResponse{Volume: volume}, nil
					}
					return &metav1.InitializationResponse{Volume: volume, Operation: expected.Operation, Epoch: 12}, nil
				}})
			}
			var out proto.Message
			var e error
			switch method {
			case "prepare":
				out, e = m.PrepareVolumeUse(context.Background(), prepare)
			case "reserve":
				out, e = m.ReserveInitialization(context.Background(), expected)
			case "get":
				out, e = m.GetInitialization(context.Background(), expected)
			case "finish":
				out, e = m.FinishInitialization(context.Background(), expected)
			}
			if e != nil || out == nil || calls != [2]int{1, 1} || m.preferred.Load() != 1 {
				t.Fatalf("failover: %+v %v calls%v", out, e, calls)
			}
		})
	}
}
