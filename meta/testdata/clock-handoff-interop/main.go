// Test-only real mTLS/CAS fixture. No production clock/profile admission is bypassed.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
	"github.com/flaminio/flaminio/pkg/pki"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

func run() error {
	dir := flag.String("dir", "", "private fixture directory")
	call := flag.String("call", "", "test-only Attach JSON")
	rpc := flag.String("rpc", "attach", "test-only fixed RPC selector: attach, prepare, reserve, get, start, finish")
	actor := flag.String("actor", "own_agent", "mTLS identity")
	addr := flag.String("addr", "", "fixture address")
	flag.Parse()
	if *call != "" {
		return invoke(*dir, *addr, *actor, *rpc, *call)
	}
	if *dir == "" {
		return fmt.Errorf("dir required")
	}
	raw, e := os.ReadFile("meta/testdata/lease-clock-handoff.json")
	if e != nil {
		return e
	}
	var fixture struct {
		Schedules []struct {
			Name          string
			FirstEpoch    uint64 `json:"first_epoch"`
			InitialEpoch  uint64 `json:"initial_epoch"`
			InitialTarget uint32 `json:"initial_target"`
			LocalReplica  bool   `json:"local_replica"`
		}
	}
	if e = json.Unmarshal(raw, &fixture); e != nil {
		return e
	}
	ca, e := pki.NewCA("clock acceptance", time.Hour)
	if e != nil {
		return e
	}
	write := func(name string, b []byte) error { return os.WriteFile(filepath.Join(*dir, name), b, 0600) }
	if e = write("ca.crt", ca.CertPEM()); e != nil {
		return e
	}
	issue := func(name, id string, usage pki.Usage) error {
		key, csr, e := pki.NewKeyAndCSR()
		if e != nil {
			return e
		}
		crt, e := ca.Sign(csr, pki.Request{ID: id, IPs: []net.IP{net.IPv4(127, 0, 0, 1)}, Validity: time.Hour, Usage: usage})
		if e != nil {
			return e
		}
		if e = write(name+".key", key); e != nil {
			return e
		}
		return write(name+".crt", crt)
	}
	for _, actor := range []string{"server", "admin", "own_agent", "other_agent", "io", "node", "reader", "fl-a", "fl-b"} {
		id := pki.NodeID("lab", "fl-a", actor)
		usage := pki.Client
		switch actor {
		case "server":
			id = pki.NodeID("lab", "m", "meta")
			usage = pki.Server
		case "admin":
			id = "spiffe://lab/flaminio/admin/test"
		case "own_agent":
			id = pki.NodeID("lab", "fl-a", "agent")
		case "other_agent":
			id = pki.NodeID("lab", "fl-b", "agent")
		case "fl-a", "fl-b":
			id = pki.NodeID("lab", actor, "io")
			usage = pki.Client | pki.Server
		}
		if e = issue(actor, id, usage); e != nil {
			return e
		}
	}
	key := ed25519.NewKeyFromSeed(makeSeed())
	store := kv.NewMem(nil)
	defer store.Close()
	ctx := context.Background()
	ids := []string{}
	put := func(k string, v []byte) error {
		_, e := store.Txn(ctx, nil, []kv.Op{{Key: k, Value: v}})
		return e
	}
	mode, e := domain.EncodeIdentityMode(domain.IdentityMode{Schema: domain.ModeSchema, Mode: domain.ModeActive, Generation: 1})
	if e != nil {
		return e
	}
	if e = put(domain.IdentityModeKey(), mode); e != nil {
		return e
	}
	gate, e := domain.EncodeReplicaGate(domain.InitialGate())
	if e != nil {
		return e
	}
	// native_handoff_tests.rs formats each node's store with the same UUID.
	storeUUID := func(id string) string {
		sum := sha256.Sum256([]byte("flaminio-test-store:" + id))
		h := hex.EncodeToString(sum[:16])
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	plant := func(id string, h domain.Header, member string) error {
		hb, err := domain.EncodeIdentityHeader(domain.IdentityHeader{Header: h, IdentitySchema: domain.IdentitySchema})
		if err != nil {
			return err
		}
		if err := put("/flaminio/v1/volumes/"+id, hb); err != nil {
			return err
		}
		if err := put(domain.ReplicaGateKey(id), gate); err != nil {
			return err
		}
		ref := domain.ReplicaRef{Node: member, DeviceUUID: storeUUID(member)}
		// Not created yet: the engine under test starts on an empty store, and an earned copy
		// missing from its store is refused, never recreated.
		cb, err := domain.EncodeIdentityChunk(domain.IdentityChunk{IdentitySchema: domain.IdentitySchema, ReplicaRefs: []domain.ReplicaRef{ref}, ISRRefs: []domain.ReplicaRef{ref}, InitialPendingRefs: []domain.ReplicaRef{ref}, InitialOperation: h.CreateOperation})
		if err != nil {
			return err
		}
		return put("/flaminio/v1/chunks/"+id+"/00000000", cb)
	}
	for i, s := range fixture.Schedules {
		id := "clock-" + s.Name
		ids = append(ids, id)
		target := "fl-a"
		if s.InitialTarget == 1 {
			target = "fl-b"
		}
		member := "fl-a"
		if !s.LocalReplica {
			member = "fl-b"
		}
		spec := domain.Spec{ID: id, SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinISR: 1}
		identity := domain.CreateSpecFrom(spec)
		h := domain.Header{ID: id, SizeBytes: spec.SizeBytes, ChunkBytes: spec.ChunkBytes, Replicas: 1, MinISR: 1, Epoch: s.InitialEpoch, FirstEpoch: s.FirstEpoch, Target: target, CreateOperation: fmt.Sprintf("%032x", i+1), CreateSpec: &identity}
		if e = plant(id, h, member); e != nil {
			return e
		}
	}
	// Fresh authority is a fixture seed, not proof of CreateVolume atomicity. Transitions,
	// caller authorization and all credential issuance below use the production service.
	for i, id := range []string{"init-u4-complete", "init-u4-reserved-restart", "init-u4-started-restart"} {
		ids = append(ids, id)
		spec := domain.CreateSpecFrom(domain.Spec{ID: id, SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinISR: 1})
		spec.UseProfile = domain.UseProfileExt4
		u, e := domain.InitialUse(domain.UseProfileExt4, domain.UseNewEmptyVolume)
		if e != nil {
			return e
		}
		h := domain.Header{ID: id, SizeBytes: 1 << 20, ChunkBytes: 1 << 20, Replicas: 1, MinISR: 1, Epoch: 10, FirstEpoch: 1, Target: "fl-a", CreateOperation: fmt.Sprintf("%032x", 1000+i), CreateSpec: &spec, Use: &u}
		// No local replica on the initializing node: nonce checks cannot hide behind its fence.
		if e = plant(id, h, "fl-b"); e != nil {
			return e
		}
	}
	svc := service.New(store, service.Options{TrustDomain: "lab", TokenKey: key})
	files := pki.Files{Cert: filepath.Join(*dir, "server.crt"), Key: filepath.Join(*dir, "server.key"), CA: filepath.Join(*dir, "ca.crt")}
	tls, e := files.ServerConfig()
	if e != nil {
		return e
	}
	var mu sync.Mutex
	snapshot := func() {
		mu.Lock()
		defer mu.Unlock()
		state := map[string]json.RawMessage{}
		for _, id := range ids {
			entry, _, e := store.Get(ctx, "/flaminio/v1/volumes/"+id)
			if e != nil {
				panic(e)
			}
			state[id] = entry.Value
		}
		b, e := json.Marshal(state)
		if e != nil {
			panic(e)
		}
		if e = write("state.tmp", b); e != nil {
			panic(e)
		}
		if e = os.Rename(filepath.Join(*dir, "state.tmp"), filepath.Join(*dir, "state.json")); e != nil {
			panic(e)
		}
	}
	snapshot()
	interceptor := func(c context.Context, r any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		defer snapshot()
		// Independent effect observer: inspect actual ordinary response bytes and the
		// pre-call persisted state; do not invoke the admission predicate or engine gate.
		var observed struct {
			Volume string `json:"volume"`
			State  uint8  `json:"state"`
			Issued bool   `json:"issued"`
		}
		if request, ok := r.(*metav1.AttachRequest); ok {
			observed.Volume = request.Volume
			entry, found, err := store.Get(c, "/flaminio/v1/volumes/"+request.Volume)
			if err != nil {
				return nil, err
			}
			if found {
				var raw struct {
					Use struct {
						State uint8 `json:"state"`
					} `json:"use"`
				}
				if err = json.Unmarshal(entry.Value, &raw); err != nil {
					return nil, err
				}
				observed.State = raw.Use.State
			}
		}
		out, err := svc.Authorize(c, r, info, func(c context.Context, r any) (any, error) {
			b, _ := os.ReadFile(filepath.Join(*dir, "available"))
			if string(b) == "0" {
				return nil, status.Error(codes.Unavailable, "fixture metadata outage")
			}
			return h(c, r)
		})
		if observed.Volume != "" {
			if response, ok := out.(*metav1.AttachResponse); ok && response != nil {
				observed.Issued = len(response.Token) > 0 || len(response.TargetHandoff) > 0
			}
			b, marshalErr := json.Marshal(observed)
			if marshalErr != nil {
				panic(marshalErr)
			}
			mu.Lock()
			file, openErr := os.OpenFile(filepath.Join(*dir, "issuance.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if openErr != nil {
				panic(openErr)
			}
			if _, openErr = file.Write(append(b, '\n')); openErr != nil {
				panic(openErr)
			}
			if openErr = file.Close(); openErr != nil {
				panic(openErr)
			}
			mu.Unlock()
		}
		return out, err
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(tls)), grpc.UnaryInterceptor(interceptor))
	metav1.RegisterMetadataServiceServer(server, svc)
	lis, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return e
	}
	if e = write("addr", []byte(lis.Addr().String())); e != nil {
		return e
	}
	return server.Serve(lis)
}
func invoke(dir, addr, actor, rpc, raw string) error {
	identity := actor
	if actor == "anonymous" {
		identity = "reader"
	}
	files := pki.Files{Cert: filepath.Join(dir, identity+".crt"), Key: filepath.Join(dir, identity+".key"), CA: filepath.Join(dir, "ca.crt")}
	cfg, e := files.ClientConfig()
	if e != nil {
		return e
	}
	if actor == "anonymous" {
		cfg.Certificates = nil
	}
	conn, e := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if e != nil {
		return e
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := metav1.NewMetadataServiceClient(conn)
	var response proto.Message
	switch rpc {
	case "attach":
		var request metav1.AttachRequest
		if e = json.Unmarshal([]byte(raw), &request); e != nil {
			return e
		}
		response, e = client.Attach(ctx, &request)
	case "prepare":
		var request metav1.PrepareVolumeUseRequest
		if e = json.Unmarshal([]byte(raw), &request); e != nil {
			return e
		}
		response, e = client.PrepareVolumeUse(ctx, &request)
	case "reserve", "get", "start", "finish":
		var request metav1.InitializationRequest
		if e = json.Unmarshal([]byte(raw), &request); e != nil {
			return e
		}
		switch rpc {
		case "reserve":
			response, e = client.ReserveInitialization(ctx, &request)
		case "get":
			response, e = client.GetInitialization(ctx, &request)
		case "start":
			response, e = client.StartInitialization(ctx, &request)
		case "finish":
			response, e = client.FinishInitialization(ctx, &request)
		}
	default:
		return fmt.Errorf("unsupported test RPC")
	}
	if e != nil {
		return e
	}
	b, e := protojson.Marshal(response)
	if e != nil {
		return e
	}
	fmt.Println(string(b))
	return nil
}
func makeSeed() []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = 83
	}
	return b
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
