// Command flaminio-meta runs the metadata service, and talks to it.
//
//	flaminio-meta serve --listen :7400 --etcd http://10.0.0.1:2379,...
//	flaminio-meta [--server host:7400] nodes
//	flaminio-meta [--server host:7400] register <node> <address> [label=value...]
//	flaminio-meta [--server host:7400] heartbeat <node> [<data-bytes> <slots>]
//	flaminio-meta [--server host:7400] create <volume> <size> [replicas] [min-isr] [chunk] [prefer-node] [failure-domain] [policy] [qos]
//	                  (qos: IOPS,BYTES_PER_SECOND,BURST_IOPS,BURST_BYTES, 0 for no limit; needs serve --qos)
//	flaminio-meta [--server host:7400] get <volume>
//	flaminio-meta [--server host:7400] expand <volume> <size>     (to at least size; needs serve --volume-expansion)
//	flaminio-meta [--server host:7400] [--target-nonce HEX] attach <volume> <node> [unless-target|only-if-target]
//	flaminio-meta [--server host:7400] unhold <volume> <node>     (its client's attach on node has ended)
//	flaminio-meta [--server host:7400] maintain <volume> <node>     (maintenance attach, if no client holds it)
//	flaminio-meta [--server host:7400] delete <volume>
//	flaminio-meta [--server host:7400] volumes
//	flaminio-meta [--server host:7400] stores [volume]     (lost stores, blocked chunks, quarantines)
//	flaminio-meta [--server host:7400] move <volume> <chunk> <from> <to>
//	flaminio-meta [--server host:7400] drain <node> [timeout]     (default 30m; waits until done, or
//	                  fails, naming the volumes, once every replica left has no destination)
//	flaminio-meta [--server host:7400] undrain <node>
//	flaminio-meta [--server host:7400] fail-node <node> <reason>     (it takes no new replica)
//	flaminio-meta [--server host:7400] admit-node <node> <reason>     (a failed node takes replicas again)
//	flaminio-meta [--server host:7400] forget <node> <reason>     (a failed node gone for good, for good)
//	flaminio-meta [--server host:7400] rebuild-policy <wait-seconds> on|off     (automatic failure and rebuild)
//	flaminio-meta [--server host:7400] rebuild-status [node]     (what is left to rebuild of failed nodes)
//	flaminio-meta [--server host:7400] releases <node>     (copies its present store has yet to delete)
//	flaminio-meta [--server host:7400] capacity-init [--all]     (nodes' ledgers, from the records)
//	flaminio-meta [--server host:7400] tombstones [node]     (default: every registered node)
//	flaminio-meta [--server host:7400] enroll-store begin|inventory|bind|item|correct|verify|activate|status --operation UUID ...
//
// Sizes take K, M, G and T suffixes (powers of 1024). Create, attach and ordinary mutation
// require identity mode ACTIVE. A new database starts LEGACY; enroll-store is administrator
// maintenance. After activation, get reports replicaRefs/isrRefs and nodes report storeUuid
// and storeGeneration.
//
// serve --volume-expansion lets volumes grow. It is off by default: volumeExpansionUsage says when to
// turn it on, and what cannot be rolled back then. serve --qos does the same for new volumes with
// limits: see qosUsage.
//
// The server requires mutual TLS: --tls-cert/--tls-key are its certificate, --tls-ca verifies
// callers, whose SPIFFE IDs must be in --trust-domain. --token-key signs capability tokens.
// --etcd-cert/--etcd-key/--etcd-ca authenticate it to etcd. --insecure turns all of that off,
// for development only. The server watches the files of both pairs: a renewed one is used from
// the next handshake, with no restart. The client takes --cert, --key and --ca, and accepts only
// a server with a node's metadata service identity, in the trust domain of its own certificate.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/drain"
	"github.com/flaminio/flaminio/control/rebuild"
	"github.com/flaminio/flaminio/control/relocate"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
	"github.com/flaminio/flaminio/pkg/captoken"
	"github.com/flaminio/flaminio/pkg/geometry"
	"github.com/flaminio/flaminio/pkg/pki"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		if err := serve(os.Args[2:]); err != nil {
			slog.Error("flaminio-meta", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := client(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "flaminio-meta:", err)
		if errors.Is(err, errCapacityUnfinished) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

const volumeExpansionUsage = "let volumes grow. Turn it on only once every metadata instance and every data plane node runs this version: " +
	"an older data plane cannot serve a grown volume. Remove it before a metadata rollback: an older binary does not start with it. " +
	"A data plane rollback after a growth is unsupported. Leave it off outside the lab until a pending initial copy can be placed again: " +
	"until then one missing node of a new chunk stops the volume"

const qosUsage = "allow new volumes with QoS limits; only once every metadata instance and data plane runs this version: " +
	"an older one cannot serve them, so delete them before any rollback"

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", ":7400", "gRPC listen address")
	endpoints := fs.String("etcd", "https://127.0.0.1:2379", "comma-separated etcd endpoints")
	ttl := fs.Duration("liveness-ttl", 10*time.Second, "how long a node stays alive after a heartbeat")
	var tlsFiles, etcdFiles pki.Files
	fs.StringVar(&tlsFiles.Cert, "tls-cert", "", "server certificate")
	fs.StringVar(&tlsFiles.Key, "tls-key", "", "server key")
	fs.StringVar(&tlsFiles.CA, "tls-ca", "", "CA bundle for client certificates")
	trustDomain := fs.String("trust-domain", "", "trust domain of callers' SPIFFE IDs")
	tokenKey := fs.String("token-key", "", "Ed25519 key (PKCS #8 PEM) that signs capability tokens")
	fs.StringVar(&etcdFiles.Cert, "etcd-cert", "", "client certificate for etcd")
	fs.StringVar(&etcdFiles.Key, "etcd-key", "", "client key for etcd")
	fs.StringVar(&etcdFiles.CA, "etcd-ca", "", "CA bundle for etcd's certificates")
	insecureMode := fs.Bool("insecure", false, "no TLS, no authentication, no tokens (so the data plane refuses its volumes): development only")
	storeKind := fs.String("store", "etcd", "etcd, or memory (development and tests: nothing is kept; revisions start at the clock)")
	volumeExpansion := fs.Bool("volume-expansion", false, volumeExpansionUsage)
	qos := fs.Bool("qos", false, qosUsage)
	_ = fs.Parse(args)

	// Ends the watches of the certificates too, so its deferred stop runs last.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := service.Options{TTL: *ttl, VolumeExpansion: *volumeExpansion, QoS: *qos}
	var serverOpts []grpc.ServerOption
	etcdCfg := clientv3.Config{
		Endpoints:   strings.Split(*endpoints, ","),
		DialTimeout: 5 * time.Second,
		// A member cut off by a partition leaves an open-looking connection; keepalives notice
		// it (10 s is gRPC's minimum), and the KV retries requests elsewhere meanwhile.
		DialKeepAliveTime:    10 * time.Second,
		DialKeepAliveTimeout: 3 * time.Second,
		Logger:               zap.NewNop(),
	}
	if !*insecureMode {
		if *trustDomain == "" || *tokenKey == "" {
			return fmt.Errorf("--trust-domain and --token-key are required (or --insecure)")
		}
		var scfg *tls.Config
		var err error
		if scfg, etcdCfg.TLS, err = watchTLS(ctx, tlsFiles, etcdFiles, *storeKind == "etcd"); err != nil {
			return err
		}
		if opts.TokenKey, err = loadEd25519(*tokenKey); err != nil {
			return fmt.Errorf("token key: %w", err)
		}
		opts.TrustDomain = *trustDomain
		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(scfg)))
	}

	var store kv.KV
	switch *storeKind {
	case "etcd":
		c, err := clientv3.New(etcdCfg)
		if err != nil {
			return err
		}
		store = kv.NewEtcd(c)
	case "memory":
		store = kv.NewMem(nil)
	default:
		return fmt.Errorf("unknown store %q", *storeKind)
	}
	lis, err := net.Listen("tcp", *listen)
	if err != nil {
		store.Close()
		return err
	}
	svc := service.New(store, opts)
	svc.StartCreateRecovery(ctx)
	svc.StartRebuild(ctx, instanceName())
	defer func() {
		svc.StopRebuild()
		svc.StopCreateRecovery()
		store.Close()
	}()
	srv := grpc.NewServer(append(serverOpts, grpc.UnaryInterceptor(svc.Authorize))...)
	metav1.RegisterMetadataServiceServer(srv, svc)
	slog.Info("flaminio-meta serving", "listen", lis.Addr().String(), "etcd", *endpoints,
		"tls", !*insecureMode, "trust_domain", *trustDomain)
	return serveUntil(ctx, srv, lis)
}

// instanceName names this instance in the records and the log: a nonce, not the name, tells the
// rebuild's owners apart.
func instanceName() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "unknown"
	}
	return name
}

// watchTLS is the configurations of the service's listener and, if withEtcd, of its etcd client,
// each presenting its files' current pair until ctx ends.
func watchTLS(ctx context.Context, serverFiles, etcdFiles pki.Files, withEtcd bool) (server, etcd *tls.Config, err error) {
	pair, err := serverFiles.Watch(ctx, "meta")
	if err != nil {
		return nil, nil, fmt.Errorf("server TLS: %w", err)
	}
	if withEtcd {
		etcdPair, err := etcdFiles.Watch(ctx, "etcd-client")
		if err != nil {
			return nil, nil, fmt.Errorf("etcd TLS: %w", err)
		}
		etcd = etcdPair.ClientConfig()
	}
	return pair.ServerConfig(), etcd, nil
}

// serveUntil serves on lis until ctx ends, which is a clean stop even before it has begun.
func serveUntil(ctx context.Context, srv *grpc.Server, lis net.Listener) error {
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	err := srv.Serve(lis)
	if errors.Is(err, grpc.ErrServerStopped) && ctx.Err() != nil {
		return nil
	}
	return err
}

func loadEd25519(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an Ed25519 key", path)
	}
	return key, nil
}

func parseSize(s string) (uint64, error) {
	mult := uint64(1)
	if n := len(s); n > 0 {
		switch strings.ToUpper(s[n-1:]) {
		case "K":
			mult = 1 << 10
		case "M":
			mult = 1 << 20
		case "G":
			mult = 1 << 30
		case "T":
			mult = 1 << 40
		}
		if mult > 1 {
			s = s[:n-1]
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if v > math.MaxUint64/mult {
		return 0, fmt.Errorf("size overflows uint64")
	}
	return v * mult, nil
}

// parseQoS reads create's policy: iops,bytes_per_second,burst_iops,burst_bytes.
func parseQoS(s string) (*metav1.QosPolicy, error) {
	fields := strings.Split(s, ",")
	if len(fields) != 4 {
		return nil, fmt.Errorf("qos %q: want IOPS,BYTES_PER_SECOND,BURST_IOPS,BURST_BYTES", s)
	}
	var n [4]uint64
	for i, f := range fields {
		var err error
		if n[i], err = strconv.ParseUint(f, 10, 64); err != nil {
			return nil, fmt.Errorf("qos %q: %w", s, err)
		}
	}
	return &metav1.QosPolicy{Iops: n[0], BytesPerSecond: n[1], BurstIops: n[2], BurstBytes: n[3]}, nil
}

// sameQoS compares policies by their numbers: one that is not set is all zeros.
func sameQoS(a, b *metav1.QosPolicy) bool {
	return a.GetIops() == b.GetIops() && a.GetBytesPerSecond() == b.GetBytesPerSecond() &&
		a.GetBurstIops() == b.GetBurstIops() && a.GetBurstBytes() == b.GetBurstBytes()
}

func argOr(args []string, i int, def string) string {
	if i < len(args) {
		return args[i]
	}
	return def
}

// usage is the client's usage text; the doc comment has every command's arguments.
const usage = `usage: flaminio-meta serve|nodes|register|heartbeat|create|get|expand|attach|unhold|maintain|delete|volumes|stores|move|drain|undrain|fail-node|admit-node|forget|rebuild-policy|rebuild-status|releases|capacity-init|tombstones|enroll-store [args]
  --target-nonce HEX attach <volume> <node> [only-if-target]: bind the new epoch to the healthy
  daemon's 64-lowercase-hex attach-challenge. JSON token and targetHandoff are standard base64.
  create: the ninth argument, IOPS,BYTES_PER_SECOND,BURST_IOPS,BURST_BYTES, limits the volume's client
  I/O for good: four decimal numbers, 0 for no limit, or for a burst of one second. Refused unless the
  service runs with --qos.
  expand: grows the volume to at least <size>, a whole number of its chunks, and prints it; it never
  shrinks one. A client sees the new size at its next attach. An error may leave a part of the growth, and
  the volume whole at that size: run it again. Refused unless the service runs with --volume-expansion.
  unhold: records that the client's attach on <node> has ended, so that a drain may move the volume:
  only once it is detached there. Without "applied" in the answer, nothing changed.
  maintain: makes <node> the volume's maintenance target, unless a client holds the volume (then the
  answer has no "applied", and nothing changed).
  move: refused if the volume's failure domain is strict and does not allow <to> (get shows it).
  Without "applied" in the answer, nothing changed, and "reason" says why.
  drain: exits 1, naming the volumes, once no replica left on the node has a destination. A volume
  that no client holds is moved by a maintenance target, which the drain asks for.
  fail-node: declares <node> failed, alive or not: no new replica goes there, whatever it does, until
  admit-node. The volumes keep the replicas they have there, and use them.
  admit-node: ends that: the node is active, or missing if it is not alive.
  forget: only for a failed node that is not alive, gone for good, and for good: there is no way back,
  and the id is never used again (a machine that returns registers under a new one). No move, placement
  or registration to it any more; its releases and tombstones are cleared. Its replicas stay until
  drained; a move already going to it can neither finish nor be cancelled. Prints what it cleared, and
  in "pending" the volumes being created: run it again once they are. After an error, run it again too
  (docs/issues/13).
  rebuild-policy: how long a node may be missing before the service fails it (1 to 86400 s), and whether
  it does so, and moves replicas off failed nodes, by itself. nodes shows the policy: without "enabled"
  it is off.
  rebuild-status: what is left to rebuild of each failed node, or of <node>, as the records say: the
  replicas still there, by how many in-sync replicas of their chunks are on active nodes, the moves
  pending, and the chunks that are blocked, by reason. "reprotected": nothing is left there. A volume in
  "unavailable_volumes" could not be read, and is not counted.
  fail-node, admit-node and forget take the reason as one argument, for the record. They and
  rebuild-policy are refused if what they read changed meanwhile: look again, then run them again.
  releases: the chunks moved off <node> whose copies its present store has yet to delete, by volume;
  {} if there are none. "leftOut" names the volumes with a copy there that it cannot speak for: being
  created or deleted, quarantined, or with a record that cannot be read; one whose records do not say which
  stores hold a copy is named for every node. Format no store while one is named.
  heartbeat: with a capacity, the node's report, which the service takes from the node's own data
  plane certificate only: for tests.
  capacity-init: computes what each node has promised from the metadata's records, for the nodes that
  have no ledger, or an unfinished one; --all: for every node. After an upgrade, once every metadata
  instance is new, and again with --all. Until a node has a ledger it takes no new copy. Exits 2,
  with a line for each, if a node needs another run.
  enroll-store: administrator maintenance that inventories, enrolls and activates store identity.
  Create, attach and replica sessions refuse until identity mode is ACTIVE.`

func findNode(ctx context.Context, c metav1.MetadataServiceClient, node string) (*metav1.Node, error) {
	l, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return nil, err
	}
	for _, n := range l.GetNodes() {
		if n.GetId() == node {
			return n, nil
		}
	}
	return nil, fmt.Errorf("%s is not registered", node)
}

func nodeStore(ctx context.Context, c metav1.MetadataServiceClient, node string) (string, uint64, error) {
	n, err := findNode(ctx, c, node)
	if err != nil {
		return "", 0, err
	}
	if n.GetStoreUuid() == "" || n.GetStoreGeneration() == 0 {
		return "", 0, fmt.Errorf("%s has no observed store identity", node)
	}
	return n.GetStoreUuid(), n.GetStoreGeneration(), nil
}

// setNodeState asks for a transition from the node's present state. args are the command, the node
// and the reason.
func setNodeState(ctx context.Context, c metav1.MetadataServiceClient, args []string, action metav1.NodeStateAction) (*metav1.SetNodeStateResponse, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("%s needs exactly two arguments, a node and a reason", args[0])
	}
	n, err := findNode(ctx, c, args[1])
	if err != nil {
		return nil, err
	}
	return c.SetNodeState(ctx, &metav1.SetNodeStateRequest{
		Node: args[1], Action: action, ExpectedStateRevision: n.GetStateRevision(), Reason: args[2],
	})
}

func setRebuildPolicy(ctx context.Context, c metav1.MetadataServiceClient, args []string) (*metav1.SetRebuildPolicyResponse, error) {
	if len(args) != 3 || args[2] != "on" && args[2] != "off" {
		return nil, errors.New("rebuild-policy needs exactly two arguments, the wait in seconds and on|off")
	}
	wait, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil {
		return nil, err
	}
	l, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return nil, err
	}
	return c.SetRebuildPolicy(ctx, &metav1.SetRebuildPolicyRequest{
		ExpectedRevision: l.GetPolicyRevision(), WaitSeconds: uint32(wait), Enabled: args[2] == "on",
	})
}

// rebuildStatus prints what is left to rebuild, of one failed node if args name it.
func rebuildStatus(ctx context.Context, c metav1.MetadataServiceClient, args []string, stdout io.Writer) error {
	if len(args) > 1 {
		return errors.New("rebuild-status takes at most one node")
	}
	rep, err := rebuild.Status(ctx, c)
	if err != nil {
		return err
	}
	if len(args) == 1 {
		rep.Nodes = slices.DeleteFunc(rep.Nodes, func(n rebuild.NodeReport) bool { return n.Node != args[0] })
		if len(rep.Nodes) == 0 {
			if _, err := findNode(ctx, c, args[0]); err != nil {
				return err
			}
			return fmt.Errorf("%s has not failed", args[0])
		}
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

// timeLimit is how long a command may take: long for those that wait, or that read all the chunks of a
// large volume or of every one, or that commit in steps.
func timeLimit(command string) time.Duration {
	switch command {
	case "drain", "forget", "releases", "rebuild-status", "capacity-init", "move", "stores", "expand":
		return 30 * time.Minute
	}
	return 30 * time.Second
}

// requestMove asks for a move of the chunk's replica between two nodes, by the stores they have.
func requestMove(ctx context.Context, c metav1.MetadataServiceClient, volume string, chunk uint32, from, to string) (*metav1.MoveReplicaResponse, error) {
	v, err := relocate.ReadVolume(ctx, c, volume)
	if err != nil {
		return nil, err
	}
	if uint64(chunk) >= uint64(len(v.GetChunks())) {
		return nil, fmt.Errorf("%s has %d chunks, no chunk %d", volume, len(v.GetChunks()), chunk)
	}
	ch := v.GetChunks()[chunk]
	i := slices.IndexFunc(ch.GetReplicaRefs(), func(r *metav1.ReplicaRef) bool { return r.GetNode() == from })
	if i < 0 {
		return nil, fmt.Errorf("%s holds no replica of %s chunk %d", from, volume, chunk)
	}
	uuid, generation, err := nodeStore(ctx, c, to)
	if err != nil {
		return nil, err
	}
	operation := make([]byte, 16)
	if _, err := rand.Read(operation); err != nil {
		return nil, err
	}
	return c.MoveReplica(ctx, &metav1.MoveReplicaRequest{
		Volume: volume, Chunk: chunk, FirstEpoch: v.GetFirstEpoch(), ExpectedVer: ch.GetIsrVer(),
		FromRef: ch.GetReplicaRefs()[i], ToRef: &metav1.ReplicaRef{Node: to, DeviceUuid: uuid},
		ExpectedStoreGeneration: generation, Operation: operation, LegacyIncarnation: v.GetLegacyIncarnation(),
	})
}

// listReleases reads every page of the releases of the node's present store.
func listReleases(ctx context.Context, c metav1.MetadataServiceClient, node string) (*metav1.ListReleasesResponse, error) {
	uuid, generation, err := nodeStore(ctx, c, node)
	if err != nil {
		return nil, err
	}
	all := &metav1.ListReleasesResponse{}
	for cursor := ""; ; {
		r, err := c.ListReleases(ctx, &metav1.ListReleasesRequest{
			Ref: &metav1.ReplicaRef{Node: node, DeviceUuid: uuid}, ObservedStoreGeneration: generation, Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		for _, v := range r.GetVolumes() {
			// A volume may go on from the page before.
			if n := len(all.Volumes); n > 0 && all.Volumes[n-1].GetVolume() == v.GetVolume() {
				all.Volumes[n-1].Chunks = append(all.Volumes[n-1].Chunks, v.GetChunks()...)
				continue
			}
			all.Volumes = append(all.Volumes, v)
		}
		for _, id := range r.GetLeftOut() {
			if n := len(all.LeftOut); n == 0 || all.LeftOut[n-1] != id {
				all.LeftOut = append(all.LeftOut, id)
			}
		}
		if cursor = r.GetNextCursor(); cursor == "" {
			return all, nil
		}
	}
}

func listIdentityTombstones(ctx context.Context, c metav1.MetadataServiceClient, node, uuid string, gen uint64) ([]*metav1.Tombstone, error) {
	var (
		out    []*metav1.Tombstone
		cursor []byte
	)
	for range 1024 {
		r, err := c.ListTombstones(ctx, &metav1.ListTombstonesRequest{
			Node: node, Ref: &metav1.ReplicaRef{Node: node, DeviceUuid: uuid},
			ObservedStoreGeneration: gen, Limit: 32, Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, r.GetTombstones()...)
		if r.GetComplete() {
			return out, nil
		}
		if len(r.GetNextCursor()) == 0 || bytes.Equal(r.GetNextCursor(), cursor) {
			return nil, errors.New("tombstone list cursor did not advance")
		}
		cursor = r.GetNextCursor()
	}
	return nil, errors.New("tombstone list exceeded its page bound")
}

func client(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("flaminio-meta", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, usage)
		fs.PrintDefaults()
	}
	server := fs.String("server", "127.0.0.1:7400", "metadata service address")
	var files pki.Files
	fs.StringVar(&files.Cert, "cert", "", "client certificate (none: plain-text connection)")
	fs.StringVar(&files.Key, "key", "", "client key")
	fs.StringVar(&files.CA, "ca", "", "CA bundle for the server's certificate")
	nonceHex := fs.String("target-nonce", "", "64 lowercase hex characters from attach-challenge (attach only; put before command)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	args = fs.Args()
	if len(args) == 0 {
		fs.Usage()
		return errors.New("no command")
	}
	var targetNonce []byte
	nonceSet := false
	fs.Visit(func(f *flag.Flag) { nonceSet = nonceSet || f.Name == "target-nonce" })
	if nonceSet {
		var err error
		targetNonce, err = hex.DecodeString(*nonceHex)
		if args[0] != "attach" || len(*nonceHex) != 64 || *nonceHex != strings.ToLower(*nonceHex) || err != nil || !captoken.ValidTargetNonce(targetNonce) {
			return errors.New("--target-nonce requires attach and a nonzero 32-byte lowercase-hex daemon challenge")
		}
	}
	if args[0] == "attach" {
		if len(args) < 3 || len(args) > 4 {
			return errors.New("attach needs volume, node and optional unless-target|only-if-target")
		}
		if nonceSet && argOr(args, 3, "") == "unless-target" {
			return errors.New("--target-nonce cannot be combined with unless-target; a new epoch is required")
		}
	}
	if files.Cert == "" && (files.Key != "" || files.CA != "") {
		return errors.New("--key and --ca need --cert: without it the connection is plain text")
	}
	creds := insecure.NewCredentials()
	if files.Cert != "" {
		cfg, err := files.ClientConfig()
		if err != nil {
			return err
		}
		cfg.VerifyConnection = pki.VerifyMeta(files.TrustDomain())
		creds = credentials.NewTLS(cfg)
	}
	conn, err := grpc.NewClient(*server, grpc.WithTransportCredentials(creds),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(geometry.MetadataBytes)))
	if err != nil {
		return err
	}
	defer conn.Close()
	c := metav1.NewMetadataServiceClient(conn)
	timeout := timeLimit(args[0])
	if args[0] == "drain" && len(args) > 2 {
		if timeout, err = time.ParseDuration(args[2]); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	need := func(n int) error {
		if len(args) < n+1 {
			return fmt.Errorf("%s needs %d arguments", args[0], n)
		}
		return nil
	}
	var out proto.Message
	var unfinished error // after the answer is printed
	switch args[0] {
	case "nodes":
		out, err = c.ListNodes(ctx, &metav1.ListNodesRequest{})
	case "register":
		if err = need(2); err == nil {
			labels := map[string]string{}
			for _, l := range args[3:] {
				k, v, _ := strings.Cut(l, "=")
				labels[k] = v
			}
			out, err = c.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: args[1], Address: args[2], Labels: labels}})
		}
	case "heartbeat":
		if err = need(1); err != nil {
			break
		}
		r := &metav1.NodeHeartbeatRequest{Node: args[1]}
		if len(args) > 2 {
			if len(args) != 4 {
				err = errors.New("heartbeat takes a node, or a node, its data bytes and its slots")
				break
			}
			r.Capacity = &metav1.CapacityReport{}
			if r.Capacity.DataBytes, err = parseSize(args[2]); err != nil {
				break
			}
			if r.Capacity.Slots, err = strconv.ParseUint(args[3], 10, 64); err != nil {
				break
			}
			if r.StoreUuid, r.StoreGeneration, err = nodeStore(ctx, c, args[1]); err != nil {
				break
			}
		}
		out, err = c.NodeHeartbeat(ctx, r)
	case "create":
		if err = need(2); err != nil {
			break
		}
		var size, chunk uint64
		var rf, min uint64
		if size, err = parseSize(args[2]); err != nil {
			break
		}
		if rf, err = strconv.ParseUint(argOr(args, 3, "2"), 10, 32); err != nil {
			break
		}
		if min, err = strconv.ParseUint(argOr(args, 4, "1"), 10, 32); err != nil {
			break
		}
		if chunk, err = parseSize(argOr(args, 5, "256M")); err != nil {
			break
		}
		var qos *metav1.QosPolicy
		if len(args) > 9 {
			if qos, err = parseQoS(args[9]); err != nil {
				break
			}
		}
		var r *metav1.CreateVolumeResponse
		r, err = c.CreateVolume(ctx, &metav1.CreateVolumeRequest{
			Id: args[1], SizeBytes: size, ChunkBytes: chunk, Replicas: uint32(rf), MinIsr: uint32(min),
			PreferNode:          argOr(args, 6, ""),
			FailureDomain:       argOr(args, 7, ""),
			FailureDomainPolicy: argOr(args, 8, ""),
			Qos:                 qos,
		})
		if err == nil && !sameQoS(r.GetVolume().GetQos(), qos) {
			// Not a word that this call created it: an older instance answers a repeat alike.
			unfinished = fmt.Errorf("volume %s exists with another QoS policy than asked for. If an older metadata instance created it just now: "+
				"upgrade every instance, then delete it, but only if nothing uses it", args[1])
		}
		out = r
	case "get":
		if err = need(1); err == nil {
			out, err = c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: args[1]})
		}
	case "expand":
		if len(args) != 3 {
			err = errors.New("expand needs exactly two arguments, a volume and a size")
			break
		}
		var size uint64
		if size, err = parseSize(args[2]); err == nil {
			out, err = c.ExpandVolume(ctx, &metav1.ExpandVolumeRequest{Id: args[1], SizeBytes: size})
		}
	case "attach":
		if err = need(2); err == nil {
			mode := argOr(args, 3, "")
			if mode != "" && mode != "unless-target" && mode != "only-if-target" {
				err = fmt.Errorf("attach mode %q: use unless-target or only-if-target", mode)
				break
			}
			out, err = c.Attach(ctx, &metav1.AttachRequest{
				Volume: args[1], Node: args[2],
				UnlessTarget: mode == "unless-target", OnlyIfTarget: mode == "only-if-target",
				TargetNonce: targetNonce,
			})
		}
	case "unhold":
		if err = need(2); err == nil {
			out, err = c.UnholdVolume(ctx, &metav1.UnholdVolumeRequest{Volume: args[1], Node: args[2]})
		}
	case "maintain":
		if err = need(2); err == nil {
			out, err = c.AttachMaintenance(ctx, &metav1.AttachMaintenanceRequest{Volume: args[1], Node: args[2]})
		}
	case "delete":
		if err = need(1); err == nil {
			out, err = c.DeleteVolume(ctx, &metav1.DeleteVolumeRequest{Id: args[1]})
		}
	case "volumes":
		out, err = c.ListVolumes(ctx, &metav1.ListVolumesRequest{})
	case "stores":
		return reportStores(ctx, c, argOr(args, 1, ""), stdout)
	case "move":
		if err = need(4); err == nil {
			var chunk uint64
			if chunk, err = strconv.ParseUint(args[2], 10, 32); err == nil {
				out, err = requestMove(ctx, c, args[1], uint32(chunk), args[3], args[4])
			}
		}
	case "drain":
		if err = need(1); err == nil {
			start := time.Now()
			err = drain.Run(ctx, c, args[1], 5*time.Second, func(p drain.Progress) {
				fmt.Fprintf(stderr, "%4.0fs %s: %s\n", time.Since(start).Seconds(), args[1], p)
			})
			out = &metav1.DrainNodeResponse{}
		}
	case "undrain":
		if err = need(1); err == nil {
			out, err = c.DrainNode(ctx, &metav1.DrainNodeRequest{Node: args[1], Draining: false})
		}
	case "forget":
		var r *metav1.SetNodeStateResponse
		r, err = setNodeState(ctx, c, args, metav1.NodeStateAction_NODE_STATE_ACTION_FORGET)
		out = r.GetForgotten()
	case "fail-node":
		out, err = setNodeState(ctx, c, args, metav1.NodeStateAction_NODE_STATE_ACTION_FAIL)
	case "admit-node":
		out, err = setNodeState(ctx, c, args, metav1.NodeStateAction_NODE_STATE_ACTION_ADMIT)
	case "rebuild-policy":
		out, err = setRebuildPolicy(ctx, c, args)
	case "rebuild-status":
		return rebuildStatus(ctx, c, args[1:], stdout)
	case "releases":
		if err = need(1); err == nil {
			out, err = listReleases(ctx, c, args[1])
		}
	case "capacity-init":
		if len(args) > 2 || len(args) == 2 && args[1] != "--all" {
			err = errors.New("capacity-init takes no argument but --all")
			break
		}
		var r *metav1.InitCapacityResponse
		if r, err = c.InitCapacity(ctx, &metav1.InitCapacityRequest{All: len(args) == 2}); err == nil {
			out, unfinished = r, reportUnfinished(stderr, r)
		}
	case "tombstones":
		// One node's, or every registered node's, each tombstone once, pending for the nodes
		// among them that list it: the service answers for one store at a time.
		var listed *metav1.ListNodesResponse
		if listed, err = c.ListNodes(ctx, &metav1.ListNodesRequest{}); err != nil {
			break
		}
		want := ""
		if len(args) > 1 {
			want = args[1]
		}
		all := &metav1.ListTombstonesResponse{}
		seen := map[string]*metav1.Tombstone{}
		for _, n := range listed.GetNodes() {
			if want != "" && n.GetId() != want {
				continue
			}
			if n.GetStoreUuid() == "" || n.GetStoreGeneration() == 0 {
				continue
			}
			var tombs []*metav1.Tombstone
			if tombs, err = listIdentityTombstones(ctx, c, n.GetId(), n.GetStoreUuid(), n.GetStoreGeneration()); err != nil {
				break
			}
			for _, t := range tombs {
				if seen[t.GetVolume()] == nil {
					seen[t.GetVolume()] = t
					all.Tombstones = append(all.Tombstones, t)
				}
				first := seen[t.GetVolume()]
				first.Pending = append(first.Pending, n.GetId())
			}
		}
		if err == nil && want != "" && !slices.ContainsFunc(listed.GetNodes(), func(n *metav1.Node) bool { return n.GetId() == want }) {
			err = fmt.Errorf("%s is not registered", want)
		}
		slices.SortFunc(all.Tombstones, func(a, b *metav1.Tombstone) int { return strings.Compare(a.GetVolume(), b.GetVolume()) })
		out = all
	case "enroll-store":
		if len(args) < 2 {
			return errors.New(enrollUsage)
		}
		return enrollStore(ctx, c, files, args[1:], stdout)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		return err
	}
	b, err := protojson.MarshalOptions{Multiline: true, EmitUnpopulated: false}.Marshal(out)
	if err != nil {
		return err
	}
	var pretty any
	if json.Unmarshal(b, &pretty) == nil {
		b, _ = json.MarshalIndent(pretty, "", "  ")
	}
	fmt.Fprintln(stdout, string(b))
	return unfinished
}

// errCapacityUnfinished makes the command exit 2.
var errCapacityUnfinished = errors.New("capacity-init is not finished for every node")

// reportUnfinished tells what to do for each node whose ledger is not what the records say.
func reportUnfinished(w io.Writer, r *metav1.InitCapacityResponse) error {
	var err error
	for _, n := range r.GetNodes() {
		what := ""
		switch by := n.GetBlockedBy(); {
		case by == "" && !n.GetMarked():
			continue
		case by == "":
			what = "still marked: run it again"
		case n.GetMarked() && n.GetHadLedger():
			what = fmt.Sprintf("blocked by %s: raced a release: run it again", by)
		case n.GetMarked():
			what = fmt.Sprintf("blocked by %s: wait for its confirmations or repair it, then run it again", by)
		default:
			what = fmt.Sprintf("blocked by %s: kept its earlier ledger; run it again with --all once %s clears", by, by)
		}
		fmt.Fprintf(w, "capacity-init: %s %s\n", n.GetNode(), what)
		err = errCapacityUnfinished
	}
	return err
}
