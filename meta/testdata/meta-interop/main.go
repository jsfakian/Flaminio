// Test-only mTLS metadata fixture for make meta-interop. The production service
// refuses create, attach and replica sessions until identity mode is ACTIVE.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
	"github.com/flaminio/flaminio/pkg/pki"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func testStoreUUID(id string) string {
	sum := sha256.Sum256([]byte("flaminio-test-store:" + id))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func activateIdentity(store kv.KV) error {
	b, err := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1})
	if err != nil {
		return err
	}
	applied, err := store.Txn(context.Background(), []kv.Cmp{{Key: domain.IdentityModeKey(), Rev: 0}}, []kv.Op{{Key: domain.IdentityModeKey(), Value: b}})
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("activate identity")
	}
	return nil
}

func earnInitialChunks(store kv.KV, id string) error {
	ctx := context.Background()
	he, ok, err := store.Get(ctx, "/flaminio/v1/volumes/"+id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("volume %s missing", id)
	}
	h, err := domain.DecodeIdentityHeader(he.Value)
	if err != nil {
		return err
	}
	count, err := h.ChunkCount()
	if err != nil {
		return err
	}
	for i := 0; i < count; i++ {
		key := fmt.Sprintf("/flaminio/v1/chunks/%s/%08d", id, i)
		e, ok, err := store.Get(ctx, key)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("chunk %s missing", key)
		}
		c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
		if err != nil {
			return err
		}
		if len(c.InitialPendingRefs) == 0 {
			continue
		}
		c.InitialPendingRefs = nil
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			return err
		}
		applied, err := store.Txn(ctx, nil, []kv.Op{{Key: key, Value: b}})
		if err != nil {
			return err
		}
		if !applied {
			return fmt.Errorf("earn %s", key)
		}
	}
	return nil
}

// serveEnrolling serves a second, empty database that is enrolling, for the daemon's
// --enroll-operation. It writes each store UUID it records to observed.
func serveEnrolling(cfg *tls.Config, key ed25519.PrivateKey, listen, observed string) (*grpc.Server, error) {
	store := kv.NewMem(nil)
	svc := service.New(store, service.Options{TrustDomain: "lab", TokenKey: key})
	ctx := context.Background()
	op := bytes.Repeat([]byte{5}, 16)
	// A refused call writes the first mode record, which begin compares.
	if _, err := svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "v", SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinIsr: 1}); err == nil {
		return nil, fmt.Errorf("a volume was created before activation")
	}
	mode, ok, err := store.Get(ctx, domain.IdentityModeKey())
	if err != nil || !ok {
		return nil, fmt.Errorf("identity mode: %v %v", ok, err)
	}
	if _, err := svc.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
		Operation: op, EvidenceDigest: bytes.Repeat([]byte{1}, 32), BinaryInventoryDigest: bytes.Repeat([]byte{2}, 32),
		ActiveProfiles: []uint32{0}, ExpectedModeRevision: uint64(mode.Rev),
	}); err != nil {
		return nil, err
	}
	record := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		out, err := svc.Authorize(ctx, req, info, next)
		if r, ok := req.(*metav1.ObserveEnrollmentStoreRequest); ok && err == nil {
			err = os.WriteFile(observed, []byte(r.StoreUuid), 0o600)
		}
		return out, err
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)), grpc.UnaryInterceptor(record))
	metav1.RegisterMetadataServiceServer(server, svc)
	lis, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	go func() { _ = server.Serve(lis) }()
	return server, nil
}

func run() error {
	dir := flag.String("dir", "", "interop certificate directory")
	listen := flag.String("listen", "", "listen address")
	enrolling := flag.String("enroll-listen", "", "listen address of the database that is enrolling")
	flag.Parse()
	if *dir == "" || *listen == "" || *enrolling == "" {
		return fmt.Errorf("dir, listen and enroll-listen required")
	}
	files := pki.Files{Cert: *dir + "/server.crt", Key: *dir + "/server.key", CA: *dir + "/ca/ca.crt"}
	cfg, err := files.ServerConfig()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*dir + "/token.key")
	if err != nil {
		return err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return fmt.Errorf("invalid token key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return fmt.Errorf("token key is not Ed25519")
	}
	second, err := serveEnrolling(cfg, key, *enrolling, *dir+"/observed.uuid")
	if err != nil {
		return err
	}
	defer second.Stop()
	store := kv.NewMem(nil)
	defer store.Close()
	if err := activateIdentity(store); err != nil {
		return err
	}
	svc := service.New(store, service.Options{TrustDomain: "lab", TokenKey: key, QoS: true})
	ctx := context.Background()
	for _, n := range []string{"fl-a", "fl-b"} {
		if _, err := svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: n, Address: n + ":7410", StoreUuid: testStoreUUID(n)}}); err != nil {
			return err
		}
		if _, err := svc.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: n, Capacity: &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}}); err != nil {
			return err
		}
	}
	for _, v := range []struct {
		id   string
		size uint64
	}{{"v", 2 << 20}, {"bounded-isr", 129 << 20}} {
		if _, err := svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: v.id, SizeBytes: v.size, ChunkBytes: 1 << 20, Replicas: 2, MinIsr: 1}); err != nil {
			return err
		}
		if err := earnInitialChunks(store, v.id); err != nil {
			return err
		}
		if _, err := svc.Attach(ctx, &metav1.AttachRequest{Volume: v.id, Node: "fl-a"}); err != nil {
			return err
		}
	}
	// "replaced" keeps its pending initial replicas: the test earns them. "deleted" leaves
	// tombstones.
	if _, err := svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "replaced", SizeBytes: 2 << 20, ChunkBytes: 1 << 20, Replicas: 2, MinIsr: 1}); err != nil {
		return err
	}
	attached, err := svc.Attach(ctx, &metav1.AttachRequest{Volume: "replaced", Node: "fl-a"})
	if err != nil {
		return err
	}
	if err := os.WriteFile(*dir+"/replaced.token", attached.Token, 0o600); err != nil {
		return err
	}
	if _, err := svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "deleted", SizeBytes: 2 << 20, ChunkBytes: 1 << 20, Replicas: 2, MinIsr: 1}); err != nil {
		return err
	}
	if _, err := svc.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "deleted"}); err != nil {
		return err
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)), grpc.UnaryInterceptor(svc.Authorize))
	metav1.RegisterMetadataServiceServer(server, svc)
	lis, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() { <-sig; server.Stop() }()
	return server.Serve(lis)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
