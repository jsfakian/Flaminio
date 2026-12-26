package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/kv/kvtest"
	"github.com/flaminio/flaminio/meta/service"
	"github.com/flaminio/flaminio/pkg/pki"
)

const td = "lab"

func testStoreUUID(id string) string {
	sum := sha256.Sum256([]byte("flaminio-test-store:" + id))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// writeIdentity is auth_test.go's (meta/service): a key and a certificate for id, signed by ca,
// and the CA bundle, in dir.
func writeIdentity(t *testing.T, ca *pki.CA, dir, name, id string, usage pki.Usage) pki.Files {
	t.Helper()
	key, csr, err := pki.NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Sign(csr, pki.Request{ID: id, IPs: []net.IP{net.IPv4(127, 0, 0, 1)}, Validity: time.Hour, Usage: usage})
	if err != nil {
		t.Fatal(err)
	}
	f := pki.Files{Cert: filepath.Join(dir, name+".crt"), Key: filepath.Join(dir, name+".key"), CA: filepath.Join(dir, "ca.crt")}
	for path, b := range map[string][]byte{f.Cert: cert, f.Key: key, f.CA: ca.CertPEM()} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// fixture is the metadata service on an in-memory store, behind mutual TLS on a localhost port,
// counting the calls that reach it.
type fixture struct {
	t          *testing.T
	dir        string
	ca         *pki.CA
	addr       string
	store      kv.KV
	svc        *service.Service
	mu         sync.Mutex
	calls      map[string]int
	lastCreate *metav1.CreateVolumeRequest
	timeLeft   time.Duration // until the last call's deadline
	dropQoS    bool          // answer CreateVolume as an instance that does not know its qos
}

func newFixture(t *testing.T) *fixture {
	return newFixtureAs(t, pki.NodeID(td, "fl-w", "meta"))
}

// newFixtureAs is newFixture, with another identity for the server.
func newFixtureAs(t *testing.T, serverID string) *fixture {
	store := kv.NewMem(nil)
	activate(t, store)
	f := serveFixtureAs(t, store, serverID)
	// Every node heartbeats before any create; fl-s is registered and stopped.
	ctx := context.Background()
	for _, n := range []string{"fl-a", "fl-b", "fl-c", "fl-d", "fl-s"} {
		if _, err := f.svc.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: n, Address: n + ":7411", StoreUuid: testStoreUUID(n)}}); err != nil {
			t.Fatal(err)
		}
		if n == "fl-s" {
			continue
		}
		if _, err := f.svc.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: n, Capacity: &metav1.CapacityReport{DataBytes: 1 << 40, Slots: 1 << 20}}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func activate(t *testing.T, store kv.KV) {
	t.Helper()
	mode, err := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := store.Txn(context.Background(), []kv.Cmp{{Key: domain.IdentityModeKey(), Rev: 0}}, []kv.Op{{Key: domain.IdentityModeKey(), Value: mode}}); err != nil || !applied {
		t.Fatalf("activate identity: %v %v", applied, err)
	}
}

// serveFixture serves store, whatever its identity mode, with no nodes.
func serveFixture(t *testing.T, store kv.KV) *fixture {
	return serveFixtureAs(t, store, pki.NodeID(td, "fl-w", "meta"))
}

func serveFixtureAs(t *testing.T, store kv.KV, serverID string) *fixture {
	t.Helper()
	var err error
	f := &fixture{t: t, dir: t.TempDir(), store: store, calls: map[string]int{}}
	if f.ca, err = pki.NewCA("test", time.Hour); err != nil {
		t.Fatal(err)
	}
	scfg, err := writeIdentity(t, f.ca, f.dir, "server", serverID, pki.Server).ServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	f.svc = service.New(f.store, service.Options{TrustDomain: td, VolumeExpansion: true, QoS: true})
	count := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		f.mu.Lock()
		if r, ok := req.(*metav1.CreateVolumeRequest); ok {
			f.lastCreate = proto.Clone(r).(*metav1.CreateVolumeRequest)
			if f.dropQoS {
				r.Qos = nil
			}
		}
		if d, ok := ctx.Deadline(); ok {
			f.timeLeft = time.Until(d)
		}
		f.calls[info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]]++
		f.mu.Unlock()
		return handler(ctx, req)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(scfg)), grpc.ChainUnaryInterceptor(count, f.svc.Authorize))
	metav1.RegisterMetadataServiceServer(srv, f.svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	f.addr = lis.Addr().String()
	return f
}

// as is a client identity for id.
func (f *fixture) as(name, id string) pki.Files {
	return writeIdentity(f.t, f.ca, f.dir, name, id, pki.Client)
}

// total is the number of calls that reached the service.
func (f *fixture) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

func (f *fixture) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// run runs the client as id (no certificate if id.Cert is empty), with args after the
// connection's flags.
func (f *fixture) run(id pki.Files, args ...string) (stdout, stderr string, err error) {
	full := []string{"--server", f.addr, "--ca", filepath.Join(f.dir, "ca.crt")}
	if id.Cert != "" {
		full = append(full, "--cert", id.Cert, "--key", id.Key)
	}
	var out, errOut bytes.Buffer
	err = client(append(full, args...), &out, &errOut)
	return out.String(), errOut.String(), err
}

// create creates a 1 MiB volume of one replica, as the service's own caller.
func (f *fixture) create(id string) error {
	_, err := f.svc.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{Id: id, SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinIsr: 1})
	return err
}

type listing struct {
	Tombstones []struct {
		Volume string `json:"volume"`
		Ref    *struct {
			Node       string `json:"node"`
			DeviceUuid string `json:"deviceUuid"`
		} `json:"ref"`
		Pending []string `json:"pending"`
	} `json:"tombstones"`
}

func parse(t *testing.T, s string) listing {
	t.Helper()
	var l listing
	if err := json.Unmarshal([]byte(s), &l); err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return l
}

// tombstones lists one node's tombstones, or every registered node's, each once, by volume
// (docs/issues/14, S1).
func TestTombstones(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	if _, err := f.svc.CreateVolume(context.Background(), &metav1.CreateVolumeRequest{
		Id: "v1", SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 2, MinIsr: 1, PreferNode: "fl-a",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.DeleteVolume(context.Background(), &metav1.DeleteVolumeRequest{Id: "v1"}); err != nil {
		t.Fatal(err)
	}

	out, _, err := f.run(admin, "tombstones")
	if err != nil {
		t.Fatal(err)
	}
	l := parse(t, out)
	if len(l.Tombstones) != 1 || l.Tombstones[0].Volume != "v1" || l.Tombstones[0].Ref == nil {
		t.Fatalf("every node's tombstones: %s", out)
	}
	// scripts/lab.sh waits for these nodes.
	if p := l.Tombstones[0].Pending; len(p) != 2 || !slices.Contains(p, "fl-a") {
		t.Fatalf("pending for %v, not for both holders", p)
	}
	out, _, err = f.run(admin, "tombstones", "fl-a")
	if l := parse(t, out); err != nil || len(l.Tombstones) != 1 || l.Tombstones[0].Volume != "v1" ||
		!slices.Equal(l.Tombstones[0].Pending, []string{"fl-a"}) {
		t.Fatalf("fl-a's tombstones: %s %v", out, err)
	}
	out, _, err = f.run(admin, "tombstones", "fl-d")
	if err != nil || strings.TrimSpace(out) != "{}" {
		t.Fatalf("a node with none: %q %v", out, err)
	}
	if err := f.create("v1"); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("create over a pending tombstone: %v", err)
	}
	// An agent cannot list identity tombstones.
	out, _, err = f.run(f.as("agent-a", pki.NodeID(td, "fl-a", "agent")), "tombstones")
	if status.Code(err) != codes.PermissionDenied || out != "" {
		t.Fatalf("an agent's listing of every node: %q %v", out, err)
	}
	// Nobody confirms by hand: the node's sweep does (docs/issues/13, S13).
	if _, _, err = f.run(f.as("admin", pki.AdminID(td, "lab")), "confirm", "v1", "fl-a"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("confirm: %v", err)
	}
}

// The usage text has every command, and no confirmation by hand; -h and a bad flag fail.
func TestUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := client(nil, &out, &errOut); err == nil || !strings.Contains(errOut.String(), "|tombstones|") ||
		strings.Contains(errOut.String(), "confirm") {
		t.Fatalf("usage: %v, %q", err, errOut.String())
	}
	errOut.Reset()
	if err := client([]string{"-h"}, &out, &errOut); err == nil || !strings.Contains(errOut.String(), "|tombstones|") {
		t.Fatalf("-h: %v, %q", err, errOut.String())
	}
	if err := client([]string{"--bogus", "nodes"}, &out, &errOut); err == nil {
		t.Fatal("a bad flag succeeded")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout %q", out.String())
	}
}

func TestGeometrySizeGrammar(t *testing.T) {
	for _, x := range []struct {
		s    string
		want uint64
	}{
		{"1K", 1024}, {"1k", 1024}, {"1M", 1 << 20}, {"1m", 1 << 20}, {"1G", 1 << 30}, {"1g", 1 << 30}, {"1T", 1 << 40}, {"1t", 1 << 40},
		{"18446744073709551615", ^uint64(0)}, {"18014398509481983K", 18446744073709550592},
		{"17592186044415M", 18446744073708503040}, {"17179869183G", 18446744072635809792}, {"16777215T", 18446742974197923840},
	} {
		n, e := parseSize(x.s)
		if e != nil || n != x.want {
			t.Fatalf("%q = %d,%v want %d", x.s, n, e, x.want)
		}
	}
	for _, s := range []string{"17592186044417M", "17592186044416M", "18014398509481984K", "17179869184G", "16777216T", "1Mi", "-1", "1.5M", "", "18446744073709551616"} {
		if _, e := parseSize(s); e == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestGeometryAdminRejectsOverflowBeforeRPC(t *testing.T) {
	f := newFixture(t)
	admin := f.as("geometry-admin", pki.AdminID(td, "geometry"))
	for _, s := range []string{"17592186044417M", "18014398509481984K", "17179869184G", "16777216T"} {
		for _, argument := range []string{"capacity", "chunk"} {
			t.Run(s+"/"+argument, func(t *testing.T) {
				args := []string{"create", "overflow", "1M", "1", "1", "1M"}
				if argument == "capacity" {
					args[2] = s
				} else {
					args[5] = s
				}
				before := f.total()
				_, _, e := f.run(admin, args...)
				if e == nil || f.total() != before {
					t.Fatalf("overflow sent RPC: %v, calls=%d", e, f.total()-before)
				}
			})
		}
	}
	// An exact parser boundary is forwarded intact, even though service geometry rejects it.
	for _, argument := range []string{"capacity", "chunk"} {
		args := []string{"create", "boundary", "1M", "1", "1", "1M"}
		if argument == "capacity" {
			args[2] = "17592186044415M"
		} else {
			args[5] = "17592186044415M"
		}
		before := f.count("CreateVolume")
		_, _, e := f.run(admin, args...)
		if status.Code(e) != codes.InvalidArgument || f.count("CreateVolume") != before+1 {
			t.Fatalf("boundary did not reach admission unchanged: %v", e)
		}
		f.mu.Lock()
		r := f.lastCreate
		f.mu.Unlock()
		v := r.SizeBytes
		if argument == "chunk" {
			v = r.ChunkBytes
		}
		if v != 18446744073708503040 {
			t.Fatalf("boundary narrowed: %d", v)
		}
	}
}

// get and create print the recorded failure domain; move and drain fail, with the reason, when it
// leaves no destination (docs/issues/18).
func TestFailureDomainCommands(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	run := func(args ...string) string {
		t.Helper()
		out, _, err := f.run(admin, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	label := func(node, zone string) {
		t.Helper()
		run("register", node, node+":7411", "topology.kubernetes.io/zone="+zone)
	}
	label("fl-a", "z1")
	label("fl-b", "z2")
	recorded := func(out string) {
		t.Helper()
		var r struct {
			Volume struct{ FailureDomain, FailureDomainPolicy string }
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Volume.FailureDomain != "zone" || r.Volume.FailureDomainPolicy != "strict" {
			t.Fatalf("%v in %s", err, out)
		}
	}
	// The other nodes have no zone: the replicas go to fl-a and fl-b.
	recorded(run("create", "v", "1M", "2", "1", "1M", "", "zone", "strict"))
	recorded(run("get", "v"))
	key := "/flaminio/v1/chunks/v/00000000"
	e, ok, err := f.store.Get(context.Background(), key)
	if err != nil || !ok {
		t.Fatal(err)
	}
	ch, err := domain.DecodeIdentityChunk(e.Value, 2)
	if err != nil {
		t.Fatal(err)
	}
	ch.InitialPendingRefs = nil // as once its nodes have created it
	b, err := domain.EncodeIdentityChunk(ch)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.Txn(context.Background(), nil, []kv.Op{{Key: key, Value: b}}); err != nil || !ok {
		t.Fatal(err)
	}

	label("fl-c", "z1")
	out, _, err := f.run(admin, "move", "v", "0", "fl-b", "fl-c")
	if status.Code(err) != codes.FailedPrecondition || out != "" ||
		!strings.Contains(err.Error(), `shares zone "z1" with replica "fl-a"`) {
		t.Fatalf("move into fl-a's zone: %q, %v", out, err)
	}
	for _, args := range [][]string{{"move", "v", "1", "fl-b", "fl-c"}, {"move", "v", "0", "fl-c", "fl-d"}, {"move", "v", "0", "fl-b", "nope"}} {
		if out, _, err := f.run(admin, args...); err == nil || out != "" {
			t.Fatalf("%v: %q, %v", args, out, err)
		}
	}
	out, progress, err := f.run(admin, "drain", "fl-b", "20s")
	if err == nil || out != "" || !strings.Contains(err.Error(), "drain of fl-b cannot finish: 1 chunk replicas have no destination: v (zone/strict, 1 chunks: ") ||
		!strings.Contains(progress, "1 blocked (no destination): v (zone/strict") ||
		!strings.Contains(progress, "; v: waiting: no destination (zone/strict)\n") {
		t.Fatalf("drain: stdout %q, stderr %q, %v", out, progress, err)
	}
	run("undrain", "fl-b")
	label("fl-c", "z3")
	if out := run("move", "v", "0", "fl-b", "fl-c"); !strings.Contains(out, `"applied": true`) {
		t.Fatalf("move to a zone of its own: %s", out)
	}
	if !strings.Contains(usage, "drain: exits 1") || !strings.Contains(usage, "move: refused if") {
		t.Fatal("the usage text does not say how move and drain fail")
	}
}

// expand prints the grown volume as get does, never shrinks it, and sends no request for arguments that
// it cannot read (docs/issues/70).
func TestExpand(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	if err := f.create("v"); err != nil {
		t.Fatal(err)
	}
	for _, size := range []string{"3M", "3145728", "2M"} {
		out, _, err := f.run(admin, "expand", "v", size)
		if err != nil {
			t.Fatalf("%s: %v", size, err)
		}
		get, _, err := f.run(admin, "get", "v")
		if err != nil || out != get || !strings.Contains(out, `"sizeBytes": "3145728"`) {
			t.Fatalf("%s: expand printed %s, get %s, %v", size, out, get, err)
		}
	}
	calls := f.total()
	for _, args := range [][]string{{"v"}, {"v", "4M", "more"}, {"v", "4Mi"}, {"v", "-1"}, {"v", ""}, {"v", "16777216T"}} {
		if out, _, err := f.run(admin, append([]string{"expand"}, args...)...); err == nil || out != "" || f.total() != calls {
			t.Fatalf("%q: %q, %v", args, out, err)
		}
	}
	for want, args := range map[codes.Code][]string{
		codes.InvalidArgument: {"expand", "../v", "4M"}, codes.NotFound: {"expand", "none", "4M"},
	} {
		if out, _, err := f.run(admin, args...); status.Code(err) != want || out != "" {
			t.Fatalf("%q: %q, %v", args, out, err)
		}
	}
	if _, _, err := f.run(f.as("agent-a", pki.NodeID(td, "fl-a", "agent")), "expand", "v", "4M"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("an agent: %v", err)
	}
	if !strings.Contains(usage, "|expand|") {
		t.Fatal("the usage text does not name expand")
	}
}

// create's ninth argument is the volume's policy, whole or refused before any call.
func TestCreateQoSArgument(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	create := func(id string, qos ...string) (string, error) {
		out, _, err := f.run(admin, append([]string{"create", id, "1M", "1", "1", "1M", "", "", ""}, qos...)...)
		return out, err
	}
	type policy struct{ Iops, BytesPerSecond, BurstIops, BurstBytes string }
	for i, x := range []struct {
		arg  string
		want *policy
	}{
		{"100,1048576,7,2097152", &policy{"100", "1048576", "7", "2097152"}},
		{"18446744073709551615,0,0,0", &policy{Iops: "18446744073709551615"}},
		{"0,0,0,0", nil},
	} {
		id := fmt.Sprintf("v%d", i)
		created, err := create(id, x.arg)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := f.run(admin, "get", id)
		if err != nil {
			t.Fatal(err)
		}
		for _, out := range []string{created, got} {
			var answer struct{ Volume struct{ Qos *policy } }
			if err := json.Unmarshal([]byte(out), &answer); err != nil || !reflect.DeepEqual(answer.Volume.Qos, x.want) {
				t.Fatalf("%s: %s %v", x.arg, out, err)
			}
		}
	}
	calls := f.total()
	for _, arg := range []string{"", "1", "1,0,0", "1,0,0,0,0", "1e6,0,0,0", "-1,0,0,0", "+1,0,0,0", "1, 0,0,0", "1,,0,0", "1K,0,0,0", "0x1,0,0,0", "18446744073709551616,0,0,0"} {
		if out, err := create("bad", arg); err == nil || out != "" || f.total() != calls {
			t.Fatalf("%q: %q, %v, %d calls", arg, out, err, f.total()-calls)
		}
	}
	if out, err := create("bad", "0,0,1,0"); status.Code(err) != codes.InvalidArgument || !strings.HasSuffix(err.Error(), "qos: burst_iops needs iops") || out != "" {
		t.Fatalf("an invalid policy: %q, %v", out, err)
	}
	// Behind TLS too, a data plane that says nothing gets no limited volume.
	if _, _, err := f.run(f.as("io-a", pki.NodeID(td, "fl-a", "io")), "get", "v0"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("an io caller: %v", err)
	}
}

func TestSameQoS(t *testing.T) {
	if !sameQoS(nil, &metav1.QosPolicy{}) {
		t.Fatal("unset is not all zeros")
	}
	for _, q := range []*metav1.QosPolicy{{Iops: 1}, {BytesPerSecond: 1}, {BurstIops: 1}, {BurstBytes: 1}} {
		if sameQoS(q, nil) || sameQoS(nil, q) || !sameQoS(q, q) {
			t.Fatal(q)
		}
	}
}

// An older instance drops the policy: create prints the volume that it made, fails, and deletes nothing.
func TestCreateQoSNotStored(t *testing.T) {
	f := newFixture(t)
	f.dropQoS = true
	admin := f.as("admin", pki.AdminID(td, "ops"))
	out, _, err := f.run(admin, "create", "v", "1M", "1", "1", "1M", "", "", "", "100,0,0,0")
	want := "volume v exists with another QoS policy than asked for. If an older metadata instance created it just now: " +
		"upgrade every instance, then delete it, but only if nothing uses it"
	if err == nil || err.Error() != want || !strings.Contains(out, `"id": "v"`) {
		t.Fatalf("%q, %v", out, err)
	}
	if f.count("DeleteVolume") != 0 {
		t.Fatal("it deleted the volume")
	}
	for id, args := range map[string][]string{"none": nil, "zeros": {"0,0,0,0"}} {
		if _, _, err := f.run(admin, append([]string{"create", id, "1M", "1", "1", "1M", "", "", ""}, args...)...); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

// withServed runs serve with flags, and call on it, then stops it.
func withServed(t *testing.T, flags []string, call func(context.Context, metav1.MetadataServiceClient)) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close()
	done := make(chan error, 1)
	go func() { done <- serve(append([]string{"--insecure", "--listen", addr}, flags...)) }()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.WaitForReady(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call(ctx, metav1.NewMetadataServiceClient(conn))
	// It serves, so it takes the signal as a clean stop.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// serve refuses new limited volumes unless it runs with --qos. On an etcd, since the switch acts only
// once the identity mode is active.
func TestServeQoS(t *testing.T) {
	etcd := kvtest.Start(t)
	activate(t, etcd.KV)
	for _, x := range []struct {
		flags []string
		want  string
	}{
		{nil, "qos: limits are off on this metadata service"},
		{[]string{"--qos"}, "not enough nodes for placement"}, // the next check, without nodes
	} {
		withServed(t, append([]string{"--etcd", etcd.Client.Endpoints()[0]}, x.flags...), func(ctx context.Context, c metav1.MetadataServiceClient) {
			_, err := c.CreateVolume(ctx, &metav1.CreateVolumeRequest{
				Id: "v", SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinIsr: 1, Qos: &metav1.QosPolicy{Iops: 1}})
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), x.want) {
				t.Fatalf("%v: %v", x.flags, err)
			}
		})
	}
	for _, part := range []string{"every metadata instance and data plane runs this version", "delete them before any rollback"} {
		if !strings.Contains(qosUsage, part) {
			t.Errorf("the flag's usage text lacks %q", part)
		}
	}
}

// serve refuses growth unless it runs with --volume-expansion, whose usage text says what it asks for.
func TestServeVolumeExpansion(t *testing.T) {
	for _, x := range []struct {
		flags []string
		want  string
	}{
		{nil, "volume expansion is off: run flaminio-meta serve with --volume-expansion"},
		{[]string{"--volume-expansion"}, "identity mode is not active"}, // the next check, on an empty store
	} {
		withServed(t, append([]string{"--store", "memory"}, x.flags...), func(ctx context.Context, c metav1.MetadataServiceClient) {
			_, err := c.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: "v", SizeBytes: 1 << 20})
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), x.want) {
				t.Fatalf("%v: %v", x.flags, err)
			}
		})
	}
	for _, part := range []string{
		"every data plane node", "before a metadata rollback", "data plane rollback after a growth is unsupported",
		"off outside the lab until a pending initial copy can be placed again", "one missing node of a new chunk stops the volume",
	} {
		if !strings.Contains(volumeExpansionUsage, part) {
			t.Errorf("the flag's usage text lacks %q", part)
		}
	}
}

// unhold and maintain print the answer, and succeed when it says nothing changed (docs/issues/17).
func TestUnholdAndMaintain(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	if err := f.create("v"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		args                       []string
		applied, held, maintenance bool
		target                     string
	}{
		{[]string{"attach", "v", "fl-a"}, false, true, false, "fl-a"},
		{[]string{"maintain", "v", "fl-b"}, false, true, false, "fl-a"},
		{[]string{"unhold", "v", "fl-b"}, false, true, false, "fl-a"},
		{[]string{"unhold", "v", "fl-a"}, true, false, false, "fl-a"},
		{[]string{"maintain", "v", "fl-b"}, true, false, true, "fl-b"},
	} {
		out, _, err := f.run(admin, x.args...)
		if err != nil {
			t.Fatalf("%v: %v", x.args, err)
		}
		var r struct {
			Applied bool
			Volume  struct {
				Target            string
				Held, Maintenance bool
			}
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Applied != x.applied || r.Volume.Held != x.held ||
			r.Volume.Maintenance != x.maintenance || r.Volume.Target != x.target {
			t.Fatalf("%v: %v in %s", x.args, err, out)
		}
	}
	calls := f.total()
	for _, command := range []string{"unhold", "maintain"} {
		if _, _, err := f.run(admin, command, "v"); err == nil || f.total() != calls {
			t.Fatalf("%s without a node: %v", command, err)
		}
		if !strings.Contains(usage, "|"+command+"|") {
			t.Fatalf("the usage text does not name %s", command)
		}
	}
}

// forget takes exactly a node and a reason, only once the node has failed and is not alive, prints what it cleared, and says that there is no way back
// (docs/issues/13, S19).
func TestForget(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	// Its one replica is on fl-a.
	if err := f.create("v"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.run(admin, "delete", "v"); err != nil {
		t.Fatal(err)
	}
	calls := f.total()
	for _, args := range [][]string{{"forget"}, {"forget", "fl-a"}, {"forget", "fl-a", "gone", "fl-c"}} {
		if _, _, err := f.run(admin, args...); err == nil || f.total() != calls {
			t.Fatalf("%v: %v, %d calls", args, err, f.total()-calls)
		}
	}
	for _, want := range []string{"is not failed", "is alive"} {
		if _, _, err := f.run(admin, "forget", "fl-a", "gone"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), want) {
			t.Fatalf("forget, want %q: %v", want, err)
		}
		if _, _, err := f.run(admin, "fail-node", "fl-a", "gone"); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := f.store.Txn(context.Background(), nil, []kv.Op{{Key: "/flaminio/v1/alive/fl-a", Delete: true}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	out, _, err := f.run(admin, "forget", "fl-a", "gone")
	var r struct{ Tombstones int }
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.Tombstones != 1 {
		t.Fatalf("forget: %q, %v", out, err)
	}
	if f.timeLeft < 29*time.Minute { // it reads the chunks of every volume
		t.Fatalf("forget has %v", f.timeLeft)
	}
	if out, _, err = f.run(admin, "forget", "fl-a", "gone"); err != nil || strings.TrimSpace(out) != "{}" {
		t.Fatalf("forget again: %q, %v", out, err)
	}
	if _, _, err := f.run(admin, "undrain", "fl-a"); err == nil || !strings.Contains(err.Error(), "is forgotten") {
		t.Fatalf("undrain: %v", err)
	}
	if !strings.Contains(usage, "|forget|") || !strings.Contains(usage, "gone for good, and for good") {
		t.Fatal("the usage text does not say that forget is for good, for a node gone for good")
	}
	if !strings.Contains(usage, "can neither finish nor be cancelled") {
		t.Fatal("the usage text does not say what becomes of a move to the node")
	}
}

// The commands of the node states read the revision they send; nodes shows what they did.
func TestNodeStateCommands(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	calls := f.total()
	for _, args := range [][]string{
		{"fail-node"}, {"fail-node", "fl-a"}, {"fail-node", "fl-a", "two", "words"}, {"admit-node", "fl-a"},
		{"rebuild-policy"}, {"rebuild-policy", "600"}, {"rebuild-policy", "600", "yes"}, {"rebuild-policy", "ten", "on"},
	} {
		if _, _, err := f.run(admin, args...); err == nil || f.total() != calls {
			t.Fatalf("%v: %v, %d calls", args, err, f.total()-calls)
		}
	}
	type node struct{ Id, State, StateReason, StateActor string }
	nodes := func() (out struct {
		Nodes       []node
		WaitSeconds uint32
		Enabled     bool
	}) {
		t.Helper()
		s, _, err := f.run(admin, "nodes")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if l := nodes(); l.WaitSeconds != 600 || l.Enabled {
		t.Fatalf("the default policy: %+v", l)
	}
	// Twice each: the second reads the first one's revision.
	for _, x := range []struct{ command, reason, state string }{
		{"fail-node", "its disk makes noises", "NODE_STATE_FAILED"},
		{"fail-node", "again", "NODE_STATE_FAILED"},
		{"admit-node", "a new disk", "NODE_STATE_ACTIVE"},
		{"admit-node", "again", "NODE_STATE_ACTIVE"},
	} {
		out, _, err := f.run(admin, x.command, "fl-a", x.reason)
		var r struct{ Node node }
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.Node.State != x.state {
			t.Fatalf("%s: %s %v", x.command, out, err)
		}
		if x.reason == "again" {
			continue
		}
		want := node{"fl-a", x.state, x.reason, pki.AdminID(td, "ops")}
		if l := nodes(); r.Node != want || l.Nodes[0] != want {
			t.Fatalf("%s: %+v, listed %+v, want %+v", x.command, r.Node, l.Nodes[0], want)
		}
	}
	if _, _, err := f.run(admin, "fail-node", "nobody", "x"); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatal(err)
	}
	for _, x := range []struct {
		wait, on string
		seconds  uint32
	}{{"30", "on", 30}, {"900", "off", 900}} {
		if _, _, err := f.run(admin, "rebuild-policy", x.wait, x.on); err != nil {
			t.Fatal(err)
		}
		if l := nodes(); l.WaitSeconds != x.seconds || l.Enabled != (x.on == "on") {
			t.Fatalf("policy %v: %+v", x, l)
		}
	}
	if _, _, err := f.run(admin, "rebuild-policy", "0", "on"); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	for _, command := range []string{"fail-node", "admit-node", "rebuild-policy"} {
		if !strings.Contains(usage, "|"+command+"|") || !strings.Contains(usage, "  "+command+": ") {
			t.Fatalf("the usage text does not explain %s", command)
		}
	}
}

// The releases of a node's present store, from every page, a volume that two pages hold once.
func TestReleases(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	ctx := context.Background()
	if _, err := f.svc.CreateVolume(ctx, &metav1.CreateVolumeRequest{Id: "v", SizeBytes: 70 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinIsr: 1}); err != nil {
		t.Fatal(err)
	}
	out, _, err := f.run(admin, "releases", "fl-s")
	if err != nil || strings.TrimSpace(out) != "{}" {
		t.Fatalf("none: %q, %v", out, err)
	}
	if f.timeLeft < 29*time.Minute { // it reads the chunks of every volume
		t.Fatalf("releases has %v", f.timeLeft)
	}
	for chunk, store := range map[int]string{3: "fl-s", 5: "fl-s-before", 69: "fl-s"} {
		key := fmt.Sprintf("/flaminio/v1/chunks/v/%08d", chunk)
		e, _, err := f.store.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := domain.DecodeIdentityChunk(e.Value, 1)
		if err != nil {
			t.Fatal(err)
		}
		c.InitialPendingRefs = nil
		c.ReleasedRefs = []domain.ReplicaRef{{Node: "fl-s", DeviceUUID: testStoreUUID(store)}}
		b, err := domain.EncodeIdentityChunk(c)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.store.Txn(ctx, nil, []kv.Op{{Key: key, Value: b}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	out, _, err = f.run(admin, "releases", "fl-s")
	var r struct {
		Volumes []struct {
			Volume string
			Chunks []struct{ Chunk int }
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || len(r.Volumes) != 1 || r.Volumes[0].Volume != "v" ||
		len(r.Volumes[0].Chunks) != 2 || r.Volumes[0].Chunks[0].Chunk != 3 || r.Volumes[0].Chunks[1].Chunk != 69 {
		t.Fatalf("releases: %q, %v", out, err)
	}
	// Its header damaged, the volume is named once, though its chunks fill two pages.
	if ok, err := f.store.Txn(ctx, nil, []kv.Op{{Key: "/flaminio/v1/volumes/v", Value: []byte("not json")}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if out, _, err = f.run(admin, "releases", "fl-s"); err != nil || strings.Join(strings.Fields(out), "") != `{"leftOut":["v"]}` {
		t.Fatalf("a damaged volume: %q, %v", out, err)
	}
	for _, args := range [][]string{{"releases"}, {"releases", "fl-x"}} {
		if _, _, err := f.run(admin, args...); err == nil {
			t.Fatalf("%v succeeded", args)
		}
	}
	if !strings.Contains(usage, "|releases|") || !strings.Contains(usage, "  releases: ") {
		t.Fatal("the usage text does not name releases")
	}
}

// S6 of docs/issues/72: the ledgers from the records, and the exit code 2 for a node left behind.
func TestCapacityInit(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	if err := f.create("v"); err != nil {
		t.Fatal(err)
	}
	put := func(key, value string) {
		t.Helper()
		if ok, err := f.store.Txn(context.Background(), nil, []kv.Op{{Key: key, Value: []byte(value)}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	type rows struct {
		Nodes []struct {
			Node                           string
			HadLedger, Initialized, Marked bool
			BlockedBy                      string
		}
	}
	run := func(args ...string) (rows, string, error) {
		t.Helper()
		out, errOut, err := f.run(admin, append([]string{"capacity-init"}, args...)...)
		var r rows
		if jerr := json.Unmarshal([]byte(out), &r); jerr != nil {
			t.Fatalf("%q: %v (%v)", out, jerr, err)
		}
		return r, errOut, err
	}
	r, errOut, err := run()
	if err != nil || errOut != "" || len(r.Nodes) != 5 || r.Nodes[0].Initialized {
		t.Fatalf("%+v %q %v", r, errOut, err)
	}
	if f.timeLeft < 29*time.Minute {
		t.Fatalf("capacity-init has %v", f.timeLeft)
	}
	if r, _, err = run("--all"); err != nil || !r.Nodes[0].Initialized {
		t.Fatalf("%+v %v", r, err)
	}
	// Its volume damaged, a node keeps its ledger or, with none, takes no copies.
	v, err := f.svc.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "v"})
	if err != nil {
		t.Fatal(err)
	}
	node := v.Volume.Chunks[0].ReplicaRefs[0].Node
	put("/flaminio/v1/volumes/v", "not json")
	if _, errOut, err = run("--all"); !errors.Is(err, errCapacityUnfinished) || errOut != "capacity-init: "+node+" blocked by v: kept its earlier ledger; run it again with --all once v clears\n" {
		t.Fatalf("%q %v", errOut, err)
	}
	put("/flaminio/v1/capacity/"+node, "not json")
	if _, errOut, err = run(); !errors.Is(err, errCapacityUnfinished) || errOut != "capacity-init: "+node+" blocked by v: wait for its confirmations or repair it, then run it again\n" {
		t.Fatalf("%q %v", errOut, err)
	}
	before := f.total()
	for _, args := range [][]string{{"capacity-init", "-all"}, {"capacity-init", "--all", "x"}, {"heartbeat", "fl-a", "1G"}, {"heartbeat", "fl-a", "x", "1"}, {"heartbeat", "fl-a", "1G", "-1"}} {
		if _, _, err := f.run(admin, args...); err == nil {
			t.Fatalf("%v succeeded", args)
		}
	}
	if f.total() != before {
		t.Fatal("a malformed command reached the service")
	}
	if _, _, err := f.run(f.as("io", pki.NodeID(td, "fl-a", "io")), "capacity-init"); err == nil {
		t.Fatal("a node computed the ledgers")
	}
	// A node's own report, and where it shows.
	if _, _, err := f.run(admin, "heartbeat", "fl-a", "100G", "3200"); err == nil {
		t.Fatal("an administrator reported a capacity")
	}
	if _, _, err := f.run(f.as("io", pki.NodeID(td, "fl-a", "io")), "heartbeat", "fl-a", "100G", "3200"); err != nil {
		t.Fatal(err)
	}
	out, _, err := f.run(admin, "nodes")
	if err != nil || !strings.Contains(strings.Join(strings.Fields(out), ""), `"report":{"dataBytes":"107374182400","slots":"3200"}`) {
		t.Fatalf("nodes: %s %v", out, err)
	}
	if !strings.Contains(usage, "|capacity-init|") || !strings.Contains(usage, "  capacity-init: ") {
		t.Fatal("the usage text does not name capacity-init")
	}
}

func TestUnfinishedLines(t *testing.T) {
	for want, n := range map[string]*metav1.NodeCharge{
		"":                             {Node: "n", HadLedger: true},
		"n still marked: run it again": {Node: "n", Marked: true},
		"n blocked by v: raced a release: run it again":                                  {Node: "n", Marked: true, HadLedger: true, BlockedBy: "v"},
		"n blocked by v: wait for its confirmations or repair it, then run it again":     {Node: "n", Marked: true, BlockedBy: "v"},
		"n blocked by v: kept its earlier ledger; run it again with --all once v clears": {Node: "n", HadLedger: true, BlockedBy: "v"},
	} {
		var b bytes.Buffer
		err := reportUnfinished(&b, &metav1.InitCapacityResponse{Nodes: []*metav1.NodeCharge{n}})
		if want != "" {
			want = "capacity-init: " + want + "\n"
		}
		if b.String() != want || (err == nil) != (want == "") {
			t.Errorf("%q %v, want %q", b.String(), err, want)
		}
	}
}

// S15 of docs/issues/16: a node's data plane, at the right address and signed by the same CA,
// does not pass for the metadata service.
func TestClientChecksMeta(t *testing.T) {
	io := pki.NodeID(td, "fl-w", "io")
	f := newFixtureAs(t, io)
	_, _, err := f.run(f.as("ops", pki.AdminID(td, "ops")), "nodes")
	if err == nil || !strings.Contains(err.Error(), io+" is not the metadata service") {
		t.Fatalf("a data plane as the server: %v", err)
	}
	if n := f.total(); n != 0 {
		t.Fatalf("%d calls reached a server that is not the metadata service", n)
	}
	f = newFixture(t)
	if out, _, err := f.run(f.as("ops", pki.AdminID(td, "ops")), "nodes"); err != nil || !strings.Contains(out, "fl-a") {
		t.Fatalf("the metadata service: %q %v", out, err)
	}
}

// TestServeAcrossRenewal: what serve gives its listener and its etcd client presents the pairs
// renewed since (docs/issues/16 S1). The bubble's clock passes the watchers' interval.
func TestServeAcrossRenewal(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ca, err := pki.NewCA("test", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		issue := func(name string, usage pki.Usage) pki.Files {
			return writeIdentity(t, ca, dir, name, pki.NodeID(td, "fl-w", name), usage)
		}
		serial := func(f pki.Files) string {
			pair, err := tls.LoadX509KeyPair(f.Cert, f.Key)
			if err != nil {
				t.Fatal(err)
			}
			return pair.Leaf.SerialNumber.String()
		}
		metaFiles, etcdFiles := issue("meta", pki.Server), issue("meta-etcd", pki.Client)
		peerServer, err := issue("etcd", pki.Server).ServerConfig()
		if err != nil {
			t.Fatal(err)
		}
		peerClient, err := issue("io", pki.Client).ClientConfig()
		if err != nil {
			t.Fatal(err)
		}
		peerClient.ServerName = "127.0.0.1"
		server, etcd, err := watchTLS(t.Context(), metaFiles, etcdFiles, true)
		if err != nil {
			t.Fatal(err)
		}
		etcd.ServerName = "127.0.0.1"
		// shown is the serials that a server and a client show each other.
		shown := func(server, client *tls.Config) (srv, cli string) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			s, c := tls.Server(a, server), tls.Client(b, client)
			done := make(chan error, 1)
			go func() { done <- s.Handshake() }()
			if err := errors.Join(c.Handshake(), <-done); err != nil {
				t.Fatal(err)
			}
			return c.ConnectionState().PeerCertificates[0].SerialNumber.String(), s.ConnectionState().PeerCertificates[0].SerialNumber.String()
		}
		check := func(when string) {
			t.Helper()
			if got, _ := shown(server, peerClient); got != serial(metaFiles) {
				t.Fatalf("%s: the listener shows %s, not %s", when, got, serial(metaFiles))
			}
			if _, got := shown(peerServer, etcd); got != serial(etcdFiles) {
				t.Fatalf("%s: the etcd client shows %s, not %s", when, got, serial(etcdFiles))
			}
		}
		check("at the start")
		issue("meta", pki.Server)
		issue("meta-etcd", pki.Client)
		time.Sleep(pki.ReloadInterval)
		synctest.Wait()
		check("renewed")
	})
}

// A stop that arrives before the server serves is a clean one; a server that stops for another
// reason is an error.
func TestStopBeforeServing(t *testing.T) {
	for _, asked := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer()
		srv.Stop()
		if asked {
			cancel()
		}
		if err := serveUntil(ctx, srv, lis); (err == nil) != asked {
			t.Fatalf("asked to stop %v: %v", asked, err)
		}
	}
}

// Half a TLS configuration is refused, not answered with a plain-text connection.
func TestClientNeedsItsCertificate(t *testing.T) {
	for _, flag := range []string{"--ca", "--key"} {
		var out bytes.Buffer
		err := client([]string{"--server", "127.0.0.1:1", flag, "x", "nodes"}, &out, &out)
		if err == nil || !strings.Contains(err.Error(), "need --cert") {
			t.Fatalf("%s alone: %v", flag, err)
		}
	}
}

// What is left to rebuild, of every failed node or of one.
func TestRebuildStatus(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	status := func(args ...string) (rep rebuild.Report) {
		t.Helper()
		out, _, err := f.run(admin, append([]string{"rebuild-status"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return rep
	}
	if rep := status(); rep.Nodes == nil || len(rep.Nodes) != 0 {
		t.Fatalf("no failed node: %+v", rep)
	}
	if err := f.create("v"); err != nil {
		t.Fatal(err)
	}
	v, err := f.svc.GetVolume(context.Background(), &metav1.GetVolumeRequest{Id: "v"})
	if err != nil {
		t.Fatal(err)
	}
	on := v.Volume.Chunks[0].ReplicaRefs[0].Node
	for _, n := range []string{on, "fl-s"} {
		if _, _, err := f.run(admin, "fail-node", n, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if rep := status(); len(rep.Nodes) != 2 {
		t.Fatalf("two failed nodes: %+v", rep)
	}
	if rep := status(on); len(rep.Nodes) != 1 || rep.Nodes[0].Node != on || rep.Nodes[0].LostReplicas != 1 || rep.Nodes[0].Reprotected {
		t.Fatalf("%s: %+v", on, rep)
	}
	if rep := status("fl-s"); len(rep.Nodes) != 1 || !rep.Nodes[0].Reprotected {
		t.Fatalf("fl-s: %+v", rep)
	}
	active := "fl-a"
	if on == active {
		active = "fl-b"
	}
	for args, want := range map[string]string{"nobody": "nobody is not registered", active: active + " has not failed"} {
		if out, _, err := f.run(admin, "rebuild-status", args); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Fatalf("%s: %q %v", args, out, err)
		}
	}
	calls := f.total()
	if _, _, err := f.run(admin, "rebuild-status", "a", "b"); err == nil || f.total() != calls {
		t.Fatalf("two nodes: %v", err)
	}
	if !strings.Contains(usage, "|rebuild-status|") || !strings.Contains(usage, "  rebuild-status: ") {
		t.Fatal("the usage text does not explain it")
	}
}

// move takes a chunk of a volume that is read by pages.
func TestMoveOfAPagedVolume(t *testing.T) {
	f := newFixture(t)
	admin := f.as("admin", pki.AdminID(td, "ops"))
	run := func(args ...string) string {
		t.Helper()
		out, _, err := f.run(admin, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	edit := func(key string, change func([]byte) ([]byte, error)) {
		t.Helper()
		e, ok, err := f.store.Get(context.Background(), key)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		b, err := change(e.Value)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.store.Txn(context.Background(), nil, []kv.Op{{Key: key, Value: b}}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	run("create", "v", "2M", "2", "1", "1M")
	edit("/flaminio/v1/volumes/v", func(b []byte) ([]byte, error) {
		h, err := domain.DecodeIdentityHeader(b)
		h.PagedLegacy, h.FirstEpoch, h.LegacyIncarnation = true, 0, testStoreUUID("incarnation")
		if err != nil {
			return nil, err
		}
		return domain.EncodeIdentityHeader(h)
	})
	var from, to string
	edit("/flaminio/v1/chunks/v/00000001", func(b []byte) ([]byte, error) {
		ch, err := domain.DecodeIdentityChunk(b, 2)
		if err != nil {
			return nil, err
		}
		ch.InitialPendingRefs = nil // as once its nodes have created it
		from = ch.ReplicaRefs[1].Node
		for _, n := range []string{"fl-a", "fl-b", "fl-c", "fl-d"} {
			if n != ch.ReplicaRefs[0].Node && n != from {
				to = n
			}
		}
		return domain.EncodeIdentityChunk(ch)
	})
	if _, _, err := f.run(admin, "get", "v"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a paged volume read whole: %v", err)
	}
	if _, _, err := f.run(admin, "move", "v", "2", from, to); err == nil || !strings.Contains(err.Error(), "v has 2 chunks, no chunk 2") {
		t.Fatalf("move of a chunk it has not: %v", err)
	}
	if out := run("move", "v", "1", from, to); !strings.Contains(out, `"applied": true`) {
		t.Fatalf("move: %s", out)
	}
	if out := run("stores", "v"); strings.Contains(out, "unreadable") || !strings.Contains(out, `"chunk":1`) {
		t.Fatalf("stores: %s", out)
	}
}

func TestTimeLimit(t *testing.T) {
	for command, want := range map[string]time.Duration{"get": 30 * time.Second, "drain": 30 * time.Minute, "move": 30 * time.Minute, "stores": 30 * time.Minute, "expand": 30 * time.Minute} {
		if got := timeLimit(command); got != want {
			t.Errorf("%s: %v", command, got)
		}
	}
}
