package service

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

func TestInitializationAuthorization(t *testing.T) {
	dir := t.TempDir()
	ca, e := pki.NewCA("init-auth", time.Hour)
	if e != nil {
		t.Fatal(e)
	}
	files := writeIdentity(t, ca, dir, "server-init", pki.NodeID(td, "meta", "meta"), pki.Server)
	cfg, e := files.ServerConfig()
	if e != nil {
		t.Fatal(e)
	}
	b := kv.NewMem(nil)
	svc, r := initializationFixture(t, b)
	svc.opts.TrustDomain = td
	var handled atomic.Int32
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)), grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		return svc.Authorize(ctx, req, info, func(c context.Context, v any) (any, error) { handled.Add(1); return next(c, v) })
	}))
	metav1.RegisterMetadataServiceServer(srv, svc)
	lis, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	clients := map[string]metav1.MetadataServiceClient{}
	for name, id := range map[string]string{"admin": pki.AdminID(td, "ops"), "agent": pki.NodeID(td, "a", "agent"), "other-agent": pki.NodeID(td, "b", "agent"), "io": pki.NodeID(td, "a", "io"), "meta": pki.NodeID(td, "a", "meta"), "reader": pki.NodeID(td, "a", "reader"), "foreign": "spiffe://else/flaminio/admin/ops"} {
		f := writeIdentity(t, ca, dir, "init-"+name, id, pki.Client)
		c, e := f.ClientConfig()
		if e != nil {
			t.Fatal(e)
		}
		conn, e := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(c)))
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = conn.Close() })
		clients[name] = metav1.NewMetadataServiceClient(conn)
	}
	methods := []struct {
		name string
		call func(metav1.MetadataServiceClient) error
	}{{"PrepareVolumeUse", func(c metav1.MetadataServiceClient) error {
		_, e := c.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: r.Volume, Node: r.Node, FirstEpoch: r.FirstEpoch, Profile: 2})
		return e
	}}, {"ReserveInitialization", func(c metav1.MetadataServiceClient) error {
		_, e := c.ReserveInitialization(context.Background(), r)
		return e
	}}, {"GetInitialization", func(c metav1.MetadataServiceClient) error {
		_, e := c.GetInitialization(context.Background(), r)
		return e
	}}, {"StartInitialization", func(c metav1.MetadataServiceClient) error {
		_, e := c.StartInitialization(context.Background(), r)
		return e
	}}, {"FinishInitialization", func(c metav1.MetadataServiceClient) error {
		_, e := c.FinishInitialization(context.Background(), r)
		return e
	}}}
	for _, m := range methods {
		for name, c := range clients {
			allowed := name == "admin" && (m.name == "PrepareVolumeUse" || m.name == "GetInitialization") || name == "agent" && m.name != "PrepareVolumeUse"
			if allowed {
				continue
			}
			before := handled.Load()
			e := m.call(c)
			want := codes.PermissionDenied
			if name == "foreign" {
				want = codes.Unauthenticated
			}
			if code(e) != want || handled.Load() != before {
				t.Fatalf("%s %s: %v handler%d/%d", name, m.name, e, before, handled.Load())
			}
		}
		called := false
		var req any = r
		if m.name == "PrepareVolumeUse" {
			req = &metav1.PrepareVolumeUseRequest{}
		}
		_, e := svc.Authorize(context.Background(), req, &grpc.UnaryServerInfo{FullMethod: "/flaminio.meta.v1.MetadataService/" + m.name}, func(context.Context, any) (any, error) { called = true; return nil, nil })
		if code(e) != codes.Unauthenticated || called {
			t.Fatalf("anonymous %s: %v", m.name, e)
		}
	}
	admin, agent := clients["admin"], clients["agent"]
	if _, e := admin.PrepareVolumeUse(context.Background(), &metav1.PrepareVolumeUseRequest{Volume: r.Volume, Node: r.Node, FirstEpoch: r.FirstEpoch, Profile: 2}); e != nil {
		t.Fatal(e)
	}
	out, e := agent.ReserveInitialization(context.Background(), r)
	if e != nil {
		t.Fatal(e)
	}
	r.ExpectedEpoch = out.Epoch
	verifyInitCredentials(t, out, r)
	for _, name := range []string{"admin", "agent"} {
		got, e := clients[name].GetInitialization(context.Background(), r)
		if e != nil || got.Credentials != nil {
			t.Fatalf("%s read: %+v %v", name, got, e)
		}
	}
	// This caller owns request.node, but metadata targets another node.
	wrong := proto.Clone(r).(*metav1.InitializationRequest)
	wrong.Node = "b"
	if _, e := clients["other-agent"].StartInitialization(context.Background(), wrong); code(e) != codes.FailedPrecondition {
		t.Fatalf("non-target agent: %v", e)
	}
	for _, c := range []metav1.MetadataServiceClient{admin, agent} {
		out, e := c.Attach(context.Background(), &metav1.AttachRequest{Volume: r.Volume, Node: r.Node, OnlyIfTarget: true, UseProfile: 2, TargetNonce: r.TargetNonce})
		if out != nil || code(e) != codes.FailedPrecondition {
			t.Fatalf("authenticated private Attach: %+v %v", out, e)
		}
	}
	if out, e := agent.StartInitialization(context.Background(), r); e != nil || out.Credentials != nil {
		t.Fatalf("agent Start: %+v %v", out, e)
	}
	if _, e := agent.FinishInitialization(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	if got, e := clients["io"].GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: r.Volume}); e != nil || got.Volume.Initialization.State != 5 {
		t.Fatalf("io admission read: %+v %v", got, e)
	}
}
