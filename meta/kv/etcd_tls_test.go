package kv_test

import (
	"context"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.etcd.io/etcd/client/pkg/v3/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
	"go.uber.org/zap"

	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/pki"
)

// TestEtcdClientAcrossRenewal: the metadata service's etcd client presents a renewed pair when it
// reconnects (docs/issues/16 S1, S2). The member that comes back trusts only the CA of the
// renewed pair, so that the old one could not pass.
func TestEtcdClientAcrossRenewal(t *testing.T) {
	dir := t.TempDir()
	newCA := func(name string) (*pki.CA, string) {
		ca, err := pki.NewCA(name, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name+".crt")
		if err := os.WriteFile(path, ca.CertPEM(), 0o600); err != nil {
			t.Fatal(err)
		}
		return ca, path
	}
	first, firstFile := newCA("first")
	second, secondFile := newCA("second")
	issue := func(ca *pki.CA, name string, usage pki.Usage) pki.Files {
		key, csr, err := pki.NewKeyAndCSR()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := ca.Sign(csr, pki.Request{ID: pki.NodeID("lab", "fl-a", name), IPs: []net.IP{net.IPv4(127, 0, 0, 1)}, Validity: time.Hour, Usage: usage})
		if err != nil {
			t.Fatal(err)
		}
		f := pki.Files{Cert: filepath.Join(dir, name+".crt"), Key: filepath.Join(dir, name+".key"), CA: firstFile}
		for path, b := range map[string][]byte{f.Cert: cert, f.Key: key} {
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	member := issue(first, "etcd", pki.Server|pki.Client)
	client := issue(first, "meta-etcd", pki.Client)

	start := func(addr, clientCA string) (at string, stop func()) {
		t.Helper()
		cfg := embed.NewConfig()
		cfg.Dir = filepath.Join(dir, "data")
		cfg.ZapLoggerBuilder = embed.NewZapLoggerBuilder(zap.NewNop())
		cfg.ClientTLSInfo = transport.TLSInfo{CertFile: member.Cert, KeyFile: member.Key, TrustedCAFile: clientCA, ClientCertAuth: true}
		clients, peers := url.URL{Scheme: "https", Host: addr}, url.URL{Scheme: "http", Host: "127.0.0.1:0"}
		cfg.ListenClientUrls, cfg.AdvertiseClientUrls = []url.URL{clients}, []url.URL{clients}
		cfg.ListenPeerUrls, cfg.AdvertisePeerUrls = []url.URL{peers}, []url.URL{peers}
		cfg.InitialCluster = cfg.Name + "=" + peers.String()
		e, err := embed.StartEtcd(cfg)
		if err != nil {
			t.Fatal(err)
		}
		stop = sync.OnceFunc(e.Close) // a second Close panics
		t.Cleanup(stop)
		select {
		case <-e.Server.ReadyNotify():
		case <-time.After(30 * time.Second):
			t.Fatal("etcd did not start")
		}
		return e.Clients[0].Addr().String(), stop
	}
	addr, stop := start("127.0.0.1:0", firstFile)

	pair, err := client.Watch(t.Context(), "etcd-client")
	if err != nil {
		t.Fatal(err)
	}
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{"https://" + addr}, DialTimeout: 5 * time.Second, TLS: pair.ClientConfig(), Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	store := kv.NewEtcd(c)
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if ok, err := store.Txn(ctx, []kv.Cmp{{Key: "/a", Rev: 0}}, []kv.Op{{Key: "/a", Value: []byte("1")}}); err != nil || !ok {
		t.Fatalf("before the renewal: %v %v", ok, err)
	}

	issue(second, "meta-etcd", pki.Client)
	pair.Reload(time.Now())
	if _, _, err := store.Get(ctx, "/a"); err != nil {
		t.Fatalf("on the open connection: %v", err)
	}
	stop()
	start(addr, secondFile)
	if got, found, err := store.Get(ctx, "/a"); err != nil || !found || string(got.Value) != "1" {
		t.Fatalf("after the renewal and a reconnection: %+v %v %v", got, found, err)
	}
}
