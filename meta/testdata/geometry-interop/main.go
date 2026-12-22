// Test-only mTLS fixture server using the production metadata service and normal message limits.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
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
	"github.com/flaminio/flaminio/meta/testdata/geometry-interop/fixture"
	"github.com/flaminio/flaminio/pkg/pki"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func run() error {
	dir := flag.String("dir", "", "interop certificate directory")
	flag.Parse()
	files := pki.Files{Cert: *dir + "/server.crt", Key: *dir + "/server.key", CA: *dir + "/ca/ca.crt"}
	cfg, e := files.ServerConfig()
	if e != nil {
		return e
	}
	raw, e := os.ReadFile(*dir + "/token.key")
	if e != nil {
		return e
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return fmt.Errorf("invalid token key")
	}
	parsed, e := x509.ParsePKCS8PrivateKey(block.Bytes)
	if e != nil {
		return e
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return fmt.Errorf("token key is not Ed25519")
	}
	store := kv.NewMem(nil)
	defer store.Close()
	ctx := context.Background()
	put := func(key string, value []byte) error {
		_, e := store.Txn(ctx, nil, []kv.Op{{Key: key, Value: value}})
		return e
	}
	mode, e := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1})
	if e != nil {
		return e
	}
	if e := put(domain.IdentityModeKey(), mode); e != nil {
		return e
	}
	gate, e := domain.EncodeReplicaGate(domain.InitialGate())
	if e != nil {
		return e
	}
	storeUUID := func(id string) string {
		sum := sha256.Sum256([]byte("flaminio-test-store:" + id))
		h := hex.EncodeToString(sum[:16])
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	for r := 1; r <= 5; r++ {
		for _, v := range []*domain.Volume{fixture.IdentityVolume(r), fixture.InitializationVolume(r)} {
			hb, e := domain.EncodeIdentityHeader(domain.IdentityHeader{Header: v.Header, IdentitySchema: domain.IdentitySchema})
			if e != nil {
				return e
			}
			if e := put("/flaminio/v1/volumes/"+v.ID, hb); e != nil {
				return e
			}
			if e := put(domain.ReplicaGateKey(v.ID), gate); e != nil {
				return e
			}
			for i, c := range v.Chunks {
				refs := make([]domain.ReplicaRef, len(c.Replicas))
				for j, n := range c.Replicas {
					refs[j] = domain.ReplicaRef{Node: n, DeviceUUID: storeUUID(n)}
				}
				refs = domain.SortRefs(refs)
				ic := domain.IdentityChunk{IdentitySchema: domain.IdentitySchema, ReplicaRefs: refs, ISRRefs: refs, ISRVer: c.ISRVer}
				if c.Moving != nil {
					from := domain.ReplicaRef{Node: c.Moving.From, DeviceUUID: storeUUID(c.Moving.From)}
					to := domain.ReplicaRef{Node: c.Moving.To, DeviceUUID: storeUUID(c.Moving.To)}
					ic.MovingFromRef, ic.MovingToRef = &from, &to
					ic.MoveKind = domain.MoveKindMove
					ic.MoveOperation = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				}
				cb, e := domain.EncodeIdentityChunk(ic)
				if e != nil {
					return e
				}
				if e := put(fmt.Sprintf("/flaminio/v1/chunks/%s/%08d", v.ID, i), cb); e != nil {
					return e
				}
			}
		}
	}
	svc := service.New(store, service.Options{TrustDomain: "lab", TokenKey: key})
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)), grpc.UnaryInterceptor(svc.Authorize))
	metav1.RegisterMetadataServiceServer(server, svc)
	lis, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return e
	}
	if e := os.WriteFile(*dir+"/geometry.addr", []byte(lis.Addr().String()), 0600); e != nil {
		return e
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() { <-sig; server.Stop() }()
	return server.Serve(lis)
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
