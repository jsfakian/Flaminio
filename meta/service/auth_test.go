package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
	"github.com/flaminio/flaminio/pkg/pki"
)

const td = "lab"

func writeIdentity(t *testing.T, ca *pki.CA, dir, name, id string, usage pki.Usage) pki.Files {
	t.Helper()
	return writeIdentityFor(t, ca, dir, name, id, usage, time.Hour)
}

// writeIdentityFor is writeIdentity with another validity: a negative one has expired.
func writeIdentityFor(t *testing.T, ca *pki.CA, dir, name, id string, usage pki.Usage, validity time.Duration) pki.Files {
	t.Helper()
	key, csr, err := pki.NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Sign(csr, pki.Request{ID: id, IPs: []net.IP{net.IPv4(127, 0, 0, 1)}, Validity: validity, Usage: usage})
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

// TestAuthorization runs the service behind mutual TLS and checks each method's caller rule.
func TestAuthorization(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA("test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	server := writeIdentity(t, ca, dir, "server", pki.NodeID(td, "fl-a", "meta"), pki.Server)
	scfg, err := server.ServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, kv.NewMem(nil), Options{TrustDomain: td, TokenKey: key})
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(scfg)), grpc.UnaryInterceptor(svc.Authorize))
	metav1.RegisterMetadataServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	connect := func(f pki.Files) metav1.MetadataServiceClient {
		cfg, err := f.ClientConfig()
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return metav1.NewMetadataServiceClient(conn)
	}
	as := func(name, id string) metav1.MetadataServiceClient {
		return connect(writeIdentity(t, ca, dir, name, id, pki.Client))
	}
	admin := as("admin", pki.AdminID(td, "ops"))
	nodeA := as("a", pki.NodeID(td, "fl-a", "io"))
	nodeB := as("b", pki.NodeID(td, "fl-b", "io"))
	metaA := as("meta-a", pki.NodeID(td, "fl-a", "meta"))
	agentA := as("agent-a", pki.NodeID(td, "fl-a", "agent"))
	agentB := as("agent-b", pki.NodeID(td, "fl-b", "agent"))
	foreign := as("foreign", "spiffe://other/flaminio/admin/ops")
	ctx := context.Background()

	expect := func(what string, err error, want codes.Code) {
		t.Helper()
		if code(err) != want {
			t.Fatalf("%s: got %v, want %v", what, err, want)
		}
	}

	// Nodes register and heartbeat only themselves.
	for _, c := range []struct {
		client metav1.MetadataServiceClient
		node   string
	}{{nodeA, "fl-a"}, {nodeB, "fl-b"}} {
		_, err := c.client.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: c.node, Address: c.node + ":7410", StoreUuid: testStoreUUID(c.node)}})
		expect("register self", err, codes.OK)
		_, err = c.client.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: c.node, StoreUuid: testStoreUUID(c.node), StoreGeneration: 1, Capacity: testCapacity()})
		expect("heartbeat self", err, codes.OK)
	}
	_, err = nodeA.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "fl-b", Address: "evil:1"}})
	expect("register another node", err, codes.PermissionDenied)
	_, err = nodeA.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-b"})
	expect("heartbeat for another node", err, codes.PermissionDenied)
	_, err = metaA.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-a"})
	expect("heartbeat from the wrong component", err, codes.PermissionDenied)
	_, err = admin.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-a", Capacity: testCapacity()})
	expect("an administrator reports a capacity", err, codes.PermissionDenied)
	_, err = agentA.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), StoreGeneration: 1, Capacity: testCapacity()})
	expect("an agent reports a capacity", err, codes.PermissionDenied)
	_, err = nodeA.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-b", StoreUuid: testStoreUUID("fl-b"), StoreGeneration: 1, Capacity: testCapacity()})
	expect("a report for another node", err, codes.PermissionDenied)
	_, err = nodeA.InitCapacity(ctx, &metav1.InitCapacityRequest{})
	expect("a node initializes ledgers", err, codes.PermissionDenied)
	_, err = agentA.InitCapacity(ctx, &metav1.InitCapacityRequest{})
	expect("an agent initializes ledgers", err, codes.PermissionDenied)
	_, err = admin.InitCapacity(ctx, &metav1.InitCapacityRequest{})
	expect("an administrator initializes ledgers", err, codes.OK)
	_, err = foreign.ListNodes(ctx, &metav1.ListNodesRequest{})
	expect("another trust domain", err, codes.Unauthenticated)

	// Only administrators create and attach.
	req := &metav1.CreateVolumeRequest{Id: "v", SizeBytes: mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1}
	_, err = nodeA.CreateVolume(ctx, req)
	expect("node creates a volume", err, codes.PermissionDenied)
	created, err := admin.CreateVolume(ctx, req)
	expect("admin creates a volume", err, codes.OK)
	earnInitialChunks(t, svc, "v")
	first := created.GetVolume().GetEpoch()
	// CheckCreateVolume is explicitly admin-only, even for identities allowed scalar reads.
	check := &metav1.CheckCreateVolumeRequest{Desired: req, RequiredBytes: mib}
	if _, err := admin.CheckCreateVolume(ctx, check); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]metav1.MetadataServiceClient{"io": nodeA, "agent": agentA, "meta": metaA, "reader": as("reader", pki.NodeID(td, "fl-a", "reader"))} {
		_, err := c.CheckCreateVolume(ctx, check)
		expect(name+" compatibility", err, codes.PermissionDenied)
	}
	_, err = foreign.CheckCreateVolume(ctx, check)
	expect("foreign compatibility", err, codes.Unauthenticated)
	called := false
	_, err = svc.Authorize(context.Background(), check, &grpc.UnaryServerInfo{FullMethod: metav1.MetadataService_CheckCreateVolume_FullMethodName}, func(context.Context, any) (any, error) { called = true; return nil, nil })
	expect("anonymous compatibility", err, codes.Unauthenticated)
	if called {
		t.Fatal("anonymous compatibility reached handler")
	}

	_, err = nodeA.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a"})
	expect("node attaches itself", err, codes.PermissionDenied)
	_, err = admin.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a"})
	expect("admin attaches", err, codes.OK)
	// A node's agent restarts its own target, and nothing else.
	_, err = agentB.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-b", OnlyIfTarget: true})
	expect("agent restarts a target it is not", err, codes.FailedPrecondition)
	_, err = agentB.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a", OnlyIfTarget: true})
	expect("agent restarts another node's target", err, codes.PermissionDenied)
	_, err = agentA.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a"})
	expect("agent attaches without only_if_target", err, codes.PermissionDenied)
	_, err = nodeA.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a", OnlyIfTarget: true})
	expect("data plane restarts its target", err, codes.PermissionDenied)
	restart, err := agentA.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a", OnlyIfTarget: true})
	expect("agent restarts its own target", err, codes.OK)
	if restart.Volume.GetEpoch() != first+2 {
		t.Fatalf("restart epoch %d, want %d", restart.Volume.GetEpoch(), first+2)
	}
	att, err := admin.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a"})
	expect("admin attaches again", err, codes.OK)

	// The token names the volume, the epoch, the node and the volume's first epoch.
	claims, err := captoken.Verify(pub, att.Token)
	if err != nil || claims.Volume != "v" || claims.Epoch != first+3 || claims.Node != "fl-a" || claims.FirstEpoch != first {
		t.Fatalf("token %+v %v", claims, err)
	}

	// Only administrators request moves and drains.
	_, err = nodeA.MoveReplica(ctx, &metav1.MoveReplicaRequest{Volume: "v", From: "fl-a", To: "fl-b"})
	expect("node requests a move", err, codes.PermissionDenied)
	_, err = agentA.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a", Draining: true})
	expect("agent drains its node", err, codes.PermissionDenied)
	_, err = admin.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a"})
	expect("admin undrains", err, codes.OK)
	// CheckDrain is administrator-only (docs/issues/78 S7).
	_, err = agentA.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "fl-a", Generation: 1})
	expect("agent CheckDrain", err, codes.PermissionDenied)
	_, err = nodeA.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "fl-a", Generation: 1})
	expect("io CheckDrain", err, codes.PermissionDenied)
	_, err = agentB.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "fl-a", Generation: 1})
	expect("other-node agent CheckDrain", err, codes.PermissionDenied)
	_, err = foreign.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "fl-a", Generation: 1})
	expect("foreign CheckDrain", err, codes.Unauthenticated)
	calledCheck := false
	_, err = svc.Authorize(context.Background(), &metav1.CheckDrainRequest{Node: "fl-a", Generation: 1}, &grpc.UnaryServerInfo{FullMethod: metav1.MetadataService_CheckDrain_FullMethodName}, func(context.Context, any) (any, error) { calledCheck = true; return nil, nil })
	expect("no identity CheckDrain", err, codes.Unauthenticated)
	if calledCheck {
		t.Fatal("unauthenticated completion reached handler")
	}
	mark, err := admin.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a", Draining: true})
	expect("admin marks for completion", err, codes.OK)
	_, err = admin.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: "fl-a", Generation: mark.GetGeneration()})
	expect("admin CheckDrain", err, codes.OK)
	_, err = admin.DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a", Draining: false})
	expect("admin undrains after completion check", err, codes.OK)
	_, err = nodeB.ListVolumes(ctx, &metav1.ListVolumesRequest{})
	expect("node lists volumes", err, codes.OK)

	// Anyone authenticated reads.
	_, err = nodeB.GetVolume(ctx, &metav1.GetVolumeRequest{Id: "v"})
	expect("node reads", err, codes.OK)

	// Tombstones: a node's agent lists and confirms for itself, an administrator for any node
	// (docs/issues/14, S3: flaminio-meta's confirm is narrower, the service's rules are not).
	_, err = admin.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: "v"})
	expect("admin deletes", err, codes.OK)
	_, err = agentB.ListTombstones(ctx, &metav1.ListTombstonesRequest{Node: "fl-a"})
	expect("agent lists another node's tombstones", err, codes.PermissionDenied)
	listedA, err := nodeA.ListTombstones(ctx, &metav1.ListTombstonesRequest{Node: "fl-a", Ref: &metav1.ReplicaRef{Node: "fl-a", DeviceUuid: testStoreUUID("fl-a")}, ObservedStoreGeneration: 1, Limit: 32})
	expect("data plane lists tombstones", err, codes.OK)
	_, err = agentA.ListTombstones(ctx, &metav1.ListTombstonesRequest{Node: "fl-a", Ref: &metav1.ReplicaRef{Node: "fl-a", DeviceUuid: testStoreUUID("fl-a")}, ObservedStoreGeneration: 1, Limit: 32})
	expect("agent lists its tombstones", err, codes.PermissionDenied)
	_, err = agentB.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{Volume: "v", Node: "fl-a"})
	expect("agent confirms for another node", err, codes.PermissionDenied)
	if len(listedA.GetTombstones()) != 1 {
		t.Fatalf("data plane listing for fl-a: %v", listedA)
	}
	tbA := listedA.GetTombstones()[0]
	_, err = nodeA.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{Volume: "v", Node: "fl-a", Ref: tbA.Ref, FirstEpoch: tbA.FirstEpoch, ObservedStoreGeneration: 1, ExpectedRootRevision: tbA.RootRevision, ExpectedRefRevision: tbA.RefRevision, DeletionOperation: tbA.DeletionOperation, LegacyIncarnation: tbA.LegacyIncarnation})
	expect("data plane confirms its deletion", err, codes.OK)
	_, err = agentA.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{Volume: "v", Node: "fl-a"})
	expect("agent confirms its deletion", err, codes.PermissionDenied)
	listed, err := admin.ListTombstones(ctx, &metav1.ListTombstonesRequest{Node: "fl-b", Ref: &metav1.ReplicaRef{Node: "fl-b", DeviceUuid: testStoreUUID("fl-b")}, ObservedStoreGeneration: 0, Limit: 32})
	expect("admin lists a node's tombstones", err, codes.OK)
	if len(listed.GetTombstones()) != 1 || listed.GetTombstones()[0].GetVolume() != "v" {
		t.Fatalf("admin's listing for fl-b: %v", listed)
	}
	tbB := listed.GetTombstones()[0]
	_, err = admin.ConfirmDeletion(ctx, &metav1.ConfirmDeletionRequest{Volume: "v", Node: "fl-b", Ref: tbB.Ref, FirstEpoch: tbB.FirstEpoch, ObservedStoreGeneration: 1, ExpectedRootRevision: tbB.RootRevision, ExpectedRefRevision: tbB.RefRevision, DeletionOperation: tbB.DeletionOperation, LegacyIncarnation: tbB.LegacyIncarnation})
	expect("admin confirms for a node", err, codes.OK)

	// Recreate for the ISR checks below.
	_, err = admin.CreateVolume(ctx, req)
	expect("admin recreates", err, codes.OK)
	earnInitialChunks(t, svc, "v")
	att, err = admin.Attach(ctx, &metav1.AttachRequest{Volume: "v", Node: "fl-a"})
	expect("admin attaches after recreate", err, codes.OK)

	// Only the target's data plane changes the ISR, even with the right epoch and version.
	c0 := att.Volume.Chunks[0]
	change := &metav1.ChangeIsrRequest{Volume: "v", Epoch: att.Volume.Epoch, Changes: []*metav1.IsrChange{isrChange(0, c0.IsrVer, chunkNodes(c0)[0])}}
	r, err := nodeB.ChangeIsr(ctx, change)
	if err != nil || r.Applied {
		t.Fatalf("non-target changed the ISR: %v %v", r, err)
	}
	_, err = admin.ChangeIsr(ctx, change)
	expect("admin changes the ISR", err, codes.PermissionDenied)
	r, err = nodeA.ChangeIsr(ctx, change)
	if err != nil || !r.Applied {
		t.Fatalf("target could not change the ISR: %v %v", r, err)
	}

	t.Run("bounded ISR batches remain target-only", func(t *testing.T) {
		expect := func(what string, err error, want codes.Code) {
			t.Helper()
			if code(err) != want {
				t.Fatalf("%s: got %v, want %v", what, err, want)
			}
		}
		const volume = "auth-batches"
		limit := domain.MaxChangesPerRequest
		_, err := admin.CreateVolume(ctx, &metav1.CreateVolumeRequest{
			Id: volume, SizeBytes: uint64(2*limit+1) * mib, ChunkBytes: mib, Replicas: 2, MinIsr: 1,
		})
		expect("create multi-batch volume", err, codes.OK)
		earnInitialChunks(t, svc, volume)
		attached, err := admin.Attach(ctx, &metav1.AttachRequest{Volume: volume, Node: "fl-a"})
		expect("attach multi-batch volume", err, codes.OK)
		view := attached.Volume
		for start := 0; start < len(view.Chunks); start += limit {
			batch := &metav1.ChangeIsrRequest{Volume: volume, Epoch: view.Epoch}
			for i := start; i < min(start+limit, len(view.Chunks)); i++ {
				c := view.Chunks[i]
				batch.Changes = append(batch.Changes, isrChange(uint32(i), c.IsrVer, chunkNodes(c)[0]))
			}
			refused, err := nodeB.ChangeIsr(ctx, batch)
			expect("non-target submits a bounded batch", err, codes.OK)
			if refused.Applied || refused.Epoch != view.Epoch || len(refused.Chunks) != len(batch.Changes) {
				t.Fatalf("non-target batch beginning at %d: %v", start, refused)
			}
			for i, change := range batch.Changes {
				if !proto.Equal(refused.Chunks[i], view.Chunks[change.Chunk]) {
					t.Fatalf("non-target reply changed chunk %d: %v", change.Chunk, refused.Chunks[i])
				}
			}
			_, err = admin.ChangeIsr(ctx, batch)
			expect("admin submits a bounded batch", err, codes.PermissionDenied)
			_, err = agentA.ChangeIsr(ctx, batch)
			expect("target's agent submits a bounded batch", err, codes.PermissionDenied)
			unchanged, err := admin.GetVolume(ctx, &metav1.GetVolumeRequest{Id: volume})
			expect("read after unauthorized batches", err, codes.OK)
			if !proto.Equal(unchanged.Volume, view) {
				t.Fatalf("unauthorized batch beginning at %d mutated metadata", start)
			}
			applied, err := nodeA.ChangeIsr(ctx, batch)
			expect("target submits a bounded batch", err, codes.OK)
			if !applied.Applied || applied.Epoch != view.Epoch || len(applied.Chunks) != len(batch.Changes) {
				t.Fatalf("target batch beginning at %d: %v", start, applied)
			}
			want := proto.Clone(view).(*metav1.Volume)
			for i, change := range batch.Changes {
				want.Chunks[change.Chunk].IsrRefs = slices.Clone(change.NewIsrRefs)
				want.Chunks[change.Chunk].IsrVer++
				if !proto.Equal(applied.Chunks[i], want.Chunks[change.Chunk]) {
					t.Fatalf("target reply item %d does not describe requested chunk %d", i, change.Chunk)
				}
			}
			current, err := admin.GetVolume(ctx, &metav1.GetVolumeRequest{Id: volume})
			expect("read after target batch", err, codes.OK)
			if !proto.Equal(current.Volume, want) {
				t.Fatalf("target batch beginning at %d changed the wrong chunks", start)
			}
			view = current.Volume
		}
	})

	// Identity grants and enrollment (docs/issues/90).
	_, err = nodeB.OpenReplicaGrant(ctx, &metav1.OpenReplicaGrantRequest{Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), StoreGeneration: 1, Volume: "v", Epoch: 1, Session: 1, Chunks: []uint32{0}})
	expect("other node opens a grant", err, codes.PermissionDenied)
	_, err = agentA.OpenReplicaGrant(ctx, &metav1.OpenReplicaGrantRequest{Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), StoreGeneration: 1, Volume: "v", Epoch: 1, Session: 1, Chunks: []uint32{0}})
	expect("agent opens a grant", err, codes.PermissionDenied)
	_, err = admin.OpenReplicaGrant(ctx, &metav1.OpenReplicaGrantRequest{Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), StoreGeneration: 1, Volume: "v", Epoch: 1, Session: 1, Chunks: []uint32{0}})
	expect("admin opens a grant", err, codes.PermissionDenied)
	_, err = nodeB.CompleteInitialReplicas(ctx, &metav1.CompleteInitialReplicasRequest{Volume: "v", Ref: &metav1.ReplicaRef{Node: "fl-a", DeviceUuid: testStoreUUID("fl-a")}})
	expect("other node completes initial replicas", err, codes.PermissionDenied)
	_, err = nodeA.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{Operation: bytes16(1), EvidenceDigest: make([]byte, 32), BinaryInventoryDigest: make([]byte, 32)})
	expect("io begins enrollment", err, codes.PermissionDenied)
	_, err = agentA.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: bytes16(1), Limit: 1})
	expect("agent inventories stores", err, codes.PermissionDenied)
	_, err = nodeB.ObserveEnrollmentStore(ctx, &metav1.ObserveEnrollmentStoreRequest{Operation: bytes16(1), Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), Challenge: make([]byte, 32)})
	expect("other node observes a store", err, codes.PermissionDenied)
	_, err = admin.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{Operation: bytes16(1)})
	if code(err) == codes.PermissionDenied || code(err) == codes.Unauthenticated {
		t.Fatalf("admin activate refused by auth: %v", err)
	}
	for _, tc := range []struct {
		who           string
		c             metav1.MetadataServiceClient
		list, confirm codes.Code
	}{
		{"its data plane", nodeA, codes.OK, codes.InvalidArgument},
		{"another data plane", nodeB, codes.PermissionDenied, codes.PermissionDenied},
		{"its agent", agentA, codes.PermissionDenied, codes.PermissionDenied},
		{"an administrator", admin, codes.OK, codes.PermissionDenied},
	} {
		ref := refsOfNodes("fl-a")[0]
		_, err = tc.c.ListReleases(ctx, &metav1.ListReleasesRequest{Ref: ref, ObservedStoreGeneration: 1})
		expect(tc.who+" lists releases", err, tc.list)
		_, err = tc.c.ConfirmRelease(ctx, &metav1.ConfirmReleaseRequest{Volume: "v", Ref: ref})
		expect(tc.who+" confirms a release", err, tc.confirm)
	}
	for who, c := range map[string]metav1.MetadataServiceClient{"its data plane": nodeA, "another data plane": nodeB, "its agent": agentA} {
		_, err = c.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "fl-a"})
		expect(who+" forgets a node", err, codes.PermissionDenied)
	}
	// Nor does a node change its own state, or the policy (docs/issues/45, S8).
	for who, c := range map[string]metav1.MetadataServiceClient{"its data plane": nodeA, "its agent": agentA, "its metadata service": metaA} {
		for a := range metav1.NodeStateAction_name {
			_, err = c.SetNodeState(ctx, &metav1.SetNodeStateRequest{Node: "fl-a", Action: metav1.NodeStateAction(a), Reason: "x", ExpectedStateRevision: nodeOf(t, svc, "fl-a").StateRevision})
			expect(who+" sets its state", err, codes.PermissionDenied)
		}
		_, err = c.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{WaitSeconds: 1, Enabled: true})
		expect(who+" sets the policy", err, codes.PermissionDenied)
	}
	// Only an administrator grows a volume (docs/issues/70, S4).
	expand := &metav1.ExpandVolumeRequest{Id: "v", SizeBytes: 1 << 40}
	for who, c := range map[string]metav1.MetadataServiceClient{
		"a data plane": nodeA, "another data plane": nodeB, "an agent": agentA, "another agent": agentB,
		"a metadata service": metaA, "an unknown component": as("expander", pki.NodeID(td, "fl-a", "reader")),
	} {
		_, err = c.ExpandVolume(ctx, expand)
		expect(who+" grows a volume", err, codes.PermissionDenied)
	}
	_, err = foreign.ExpandVolume(ctx, expand)
	expect("another trust domain's administrator grows a volume", err, codes.Unauthenticated)
	reached := false
	_, err = svc.Authorize(ctx, expand, &grpc.UnaryServerInfo{FullMethod: metav1.MetadataService_ExpandVolume_FullMethodName}, func(context.Context, any) (any, error) { reached = true; return nil, nil })
	expect("a caller without an identity grows a volume", err, codes.Unauthenticated)
	if reached {
		t.Fatal("a growth without an identity reached the handler")
	}
	if _, err = admin.ExpandVolume(ctx, expand); code(err) == codes.PermissionDenied || code(err) == codes.Unauthenticated {
		t.Fatalf("an administrator's growth refused by auth: %v", err)
	}
	_, err = agentA.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), StoreGeneration: 1})
	expect("an agent heartbeats", err, codes.PermissionDenied)
	failed, err := admin.SetNodeState(ctx, &metav1.SetNodeStateRequest{
		Node: "fl-b", Action: metav1.NodeStateAction_NODE_STATE_ACTION_FAIL, Reason: "x", ExpectedStateRevision: nodeOf(t, svc, "fl-b").StateRevision,
	})
	expect("an administrator fails a node", err, codes.OK)
	if got := failed.GetNode().GetStateActor(); got != pki.AdminID(td, "ops") {
		t.Fatalf("actor %q", got)
	}
	_, err = nodeB.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-b", StoreUuid: testStoreUUID("fl-b"), StoreGeneration: 1})
	expect("a failed node heartbeats", err, codes.OK)
	if n := nodeOf(t, svc, "fl-b"); n.State != metav1.NodeState_NODE_STATE_FAILED || n.StateRevision != failed.Node.StateRevision {
		t.Fatalf("after its heartbeat: %v", n)
	}
	_, err = admin.SetNodeState(ctx, &metav1.SetNodeStateRequest{
		Node: "fl-b", Action: metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT, Reason: "x", ExpectedStateRevision: failed.Node.StateRevision,
	})
	expect("an administrator admits a node", err, codes.OK)
	_, err = admin.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{WaitSeconds: 600})
	expect("an administrator sets the policy", err, codes.OK)
	_, err = admin.ForgetNode(ctx, &metav1.ForgetNodeRequest{Node: "nobody"})
	expect("an administrator forgets a node not registered", err, codes.NotFound)
	_, err = nodeA.ReplaceReplicaStore(ctx, &metav1.ReplaceReplicaStoreRequest{Volume: "v"})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("target io replace refused by auth: %v", err)
	}
	_, err = admin.ReplaceReplicaStore(ctx, &metav1.ReplaceReplicaStoreRequest{Volume: "v"})
	expect("admin replaces a store", err, codes.PermissionDenied)
	_, err = nodeB.ReadIdentityVolumePage(ctx, &metav1.ReadIdentityVolumePageRequest{Volume: "v", Limit: 1})
	if code(err) == codes.PermissionDenied || code(err) == codes.Unauthenticated {
		t.Fatalf("authenticated page read refused by auth: %v", err)
	}
	_, err = nodeA.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{Volume: "v", Node: "fl-a"})
	expect("io attaches a paged volume", err, codes.PermissionDenied)
	_, err = agentB.AttachIdentityVolume(ctx, &metav1.AttachIdentityVolumeRequest{Volume: "v", Node: "fl-a", OnlyIfTarget: true})
	expect("agent attaches another node's paged volume", err, codes.PermissionDenied)
	_, err = nodeA.CompleteInitialReplicas(ctx, &metav1.CompleteInitialReplicasRequest{Volume: "v", Ref: &metav1.ReplicaRef{Node: "fl-a", DeviceUuid: testStoreUUID("fl-a")}})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("own-node completion refused by auth: %v", err)
	}
	_, err = nodeA.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: make([]byte, 32)})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("own-node grant page refused by auth: %v", err)
	}
	_, err = agentA.ReadReplicaGrantPage(ctx, &metav1.ReadReplicaGrantPageRequest{Grant: make([]byte, 32)})
	expect("agent reads a grant page", err, codes.PermissionDenied)
	_, err = nodeB.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: make([]byte, 32)})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("io finish grant refused by auth: %v", err)
	}
	_, err = admin.FinishReplicaGrant(ctx, &metav1.FinishReplicaGrantRequest{Grant: make([]byte, 32)})
	expect("admin finishes a grant", err, codes.PermissionDenied)
	_, err = nodeA.CancelReplicaGrant(ctx, &metav1.CancelReplicaGrantRequest{Grant: make([]byte, 32)})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("own-node cancel grant refused by auth: %v", err)
	}
	_, err = agentA.CancelReplicaGrant(ctx, &metav1.CancelReplicaGrantRequest{Grant: make([]byte, 32)})
	expect("agent cancels a grant", err, codes.PermissionDenied)
	_, err = admin.ObserveEnrollmentStore(ctx, &metav1.ObserveEnrollmentStoreRequest{Operation: bytes16(1), Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), Challenge: make([]byte, 32)})
	expect("admin observes a store", err, codes.PermissionDenied)
	_, err = nodeA.ObserveEnrollmentStore(ctx, &metav1.ObserveEnrollmentStoreRequest{Operation: bytes16(1), Node: "fl-a", StoreUuid: testStoreUUID("fl-a"), Challenge: make([]byte, 32)})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("own-node observation refused by auth: %v", err)
	}
	for _, call := range []struct {
		name string
		fn   func(metav1.MetadataServiceClient) error
	}{
		{"BeginStoreEnrollment", func(c metav1.MetadataServiceClient) error {
			_, err := c.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{Operation: bytes16(1), EvidenceDigest: make([]byte, 32), BinaryInventoryDigest: make([]byte, 32)})
			return err
		}},
		{"InventoryStores", func(c metav1.MetadataServiceClient) error {
			_, err := c.InventoryStores(ctx, &metav1.InventoryStoresRequest{Operation: bytes16(1), Limit: 1})
			return err
		}},
		{"EnrollStores", func(c metav1.MetadataServiceClient) error {
			_, err := c.EnrollStores(ctx, &metav1.EnrollStoresRequest{Operation: bytes16(1)})
			return err
		}},
		{"GetEnrollmentItem", func(c metav1.MetadataServiceClient) error {
			_, err := c.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: bytes16(1), ItemKey: []byte("x")})
			return err
		}},
		{"CorrectStoreEnrollment", func(c metav1.MetadataServiceClient) error {
			_, err := c.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{Operation: bytes16(1)})
			return err
		}},
		{"VerifyStoreEnrollment", func(c metav1.MetadataServiceClient) error {
			_, err := c.VerifyStoreEnrollment(ctx, &metav1.VerifyStoreEnrollmentRequest{Operation: bytes16(1), Limit: 1})
			return err
		}},
		{"ActivateStoreIdentity", func(c metav1.MetadataServiceClient) error {
			_, err := c.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{Operation: bytes16(1)})
			return err
		}},
		{"GetStoreEnrollment", func(c metav1.MetadataServiceClient) error {
			_, err := c.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: bytes16(1)})
			return err
		}},
	} {
		expect("io "+call.name, call.fn(nodeA), codes.PermissionDenied)
		expect("agent "+call.name, call.fn(agentA), codes.PermissionDenied)
		if err := call.fn(admin); code(err) == codes.PermissionDenied || code(err) == codes.Unauthenticated {
			t.Fatalf("admin %s refused by auth: %v", call.name, err)
		}
	}
	_, err = admin.NodeHeartbeat(ctx, &metav1.NodeHeartbeatRequest{Node: "fl-a"})
	if code(err) == codes.PermissionDenied {
		t.Fatalf("admin heartbeat refused by auth: %v", err)
	}

	// No client certificate at all: the handshake fails.
	scfgNoCert, _ := server.ClientConfig()
	scfgNoCert.Certificates = nil
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(scfgNoCert)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = metav1.NewMetadataServiceClient(conn).ListNodes(ctx, &metav1.ListNodesRequest{})
	expect("no client certificate", err, codes.Unavailable)

	// A certificate from another CA is refused too.
	other, _ := pki.NewCA("other", time.Hour)
	odir := t.TempDir()
	stranger := writeIdentity(t, other, odir, "s", pki.AdminID(td, "ops"), pki.Client)
	stranger.CA = server.CA
	_, err = connect(stranger).ListNodes(ctx, &metav1.ListNodesRequest{})
	expect("certificate from another CA", err, codes.Unavailable)
}

// TestAuthorizationAcrossRenewal checks the caller rules across a renewal of the server's
// certificate and then of the callers' (docs/issues/16 S1, S2, S5, S6).
func TestAuthorizationAcrossRenewal(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA("test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	watch := func(f pki.Files) *pki.Pair {
		p, err := f.Watch(t.Context(), "test")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	serverID, adminID, nodeID := pki.NodeID(td, "fl-a", "meta"), pki.AdminID(td, "ops"), pki.NodeID(td, "fl-a", "io")
	server := watch(writeIdentity(t, ca, dir, "server", serverID, pki.Server))
	svc := newTestService(t, kv.NewMem(nil), Options{TrustDomain: td})
	callerSerial := ""
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(server.ServerConfig())), grpc.ChainUnaryInterceptor(
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			p, _ := peer.FromContext(ctx)
			callerSerial = p.AuthInfo.(credentials.TLSInfo).State.PeerCertificates[0].SerialNumber.String()
			return h(ctx, req)
		}, svc.Authorize))
	metav1.RegisterMetadataServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	connect := func(p *pki.Pair) *grpc.ClientConn {
		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(p.ClientConfig())))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// rules makes one call only an administrator may make, as an administrator and as a node,
	// and returns the serials that the node's connection shows.
	rules := func(what string, admin, node *grpc.ClientConn) (caller, server string) {
		t.Helper()
		if _, err := metav1.NewMetadataServiceClient(admin).DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a"}); code(err) != codes.NotFound && err != nil {
			t.Fatalf("%s: administrator: %v", what, err)
		}
		var p peer.Peer
		if _, err := metav1.NewMetadataServiceClient(node).DrainNode(ctx, &metav1.DrainNodeRequest{Node: "fl-a"}, grpc.Peer(&p)); code(err) != codes.PermissionDenied {
			t.Fatalf("%s: node: %v", what, err)
		}
		return callerSerial, p.AuthInfo.(credentials.TLSInfo).State.PeerCertificates[0].SerialNumber.String()
	}
	adminPair := watch(writeIdentity(t, ca, dir, "admin", adminID, pki.Client))
	nodePair := watch(writeIdentity(t, ca, dir, "node", nodeID, pki.Client))
	admin, node := connect(adminPair), connect(nodePair)
	caller0, server0 := rules("at the start", admin, node)

	writeIdentity(t, ca, dir, "server", serverID, pki.Server)
	server.Reload(time.Now())
	if c, s := rules("open connections, the server renewed", admin, node); c != caller0 || s != server0 {
		t.Fatal("a renewal of the server replaced an open connection")
	}
	caller1, server1 := rules("the server renewed", connect(adminPair), connect(nodePair))
	if caller1 != caller0 || server1 == server0 {
		t.Fatalf("after the server's renewal: caller %s then %s, server %s then %s", caller0, caller1, server0, server1)
	}

	writeIdentity(t, ca, dir, "admin", adminID, pki.Client)
	writeIdentity(t, ca, dir, "node", nodeID, pki.Client)
	adminPair.Reload(time.Now())
	nodePair.Reload(time.Now())
	caller2, server2 := rules("the callers renewed", connect(adminPair), connect(nodePair))
	if caller2 == caller1 || server2 != server1 {
		t.Fatalf("after the callers' renewal: caller %s then %s, server %s then %s", caller1, caller2, server1, server2)
	}

	// An expired caller is refused, and answered on the same ClientConn once it is renewed.
	latePair := watch(writeIdentityFor(t, ca, dir, "late", adminID, pki.Client, -time.Minute))
	late := connect(latePair)
	if _, err := metav1.NewMetadataServiceClient(late).ListNodes(ctx, &metav1.ListNodesRequest{}); code(err) != codes.Unavailable {
		t.Fatalf("expired caller: %v", err)
	}
	writeIdentity(t, ca, dir, "late", adminID, pki.Client)
	latePair.Reload(time.Now())
	// The renewed pair is there for the next connection: do not wait for the backoff.
	late.ResetConnectBackoff()
	for {
		_, err := metav1.NewMetadataServiceClient(late).ListNodes(ctx, &metav1.ListNodesRequest{}, grpc.WaitForReady(true))
		if err == nil {
			break
		}
		// One attempt with the expired pair may still be under way.
		if code(err) != codes.Unavailable {
			t.Fatalf("renewed caller: %v", err)
		}
	}
}
