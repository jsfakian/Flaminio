// Package service implements the metadata service's gRPC API on top of the domain
// transitions and the KV store.
//
// Keys, all under /flaminio/v1/:
//
//	volumes/<id>             volume header (JSON); its first_epoch is the revision of the claim
//	                         that created the volume, above every epoch an earlier volume of
//	                         the name reached (docs/issues/30); admission_generation is the
//	                         placement-gate revision of the winning claim (docs/issues/78)
//	chunks/<id>/<index>      one chunk's placement and ISR (JSON), index as 8 digits
//	create-roots/<op>        durable create progress (docs/issues/76)
//	create-plans/<op>/<i>    immutable initial chunk plan for that operation
//	create-birth/<shard>     permanent birth-revision fence (16 shards); never deleted
//	nodes/<id>               registered node (JSON)
//	alive/<id>               liveness record, expires without heartbeats
//	tombstones/<id>          deleted volume awaiting replica cleanup (JSON)
//	drain/<node>             node being drained: no new replicas go there; marker mod rev is
//	                         the drain generation (docs/issues/78)
//	forgotten                nodes gone for good (JSON), never removed: no move, placement or
//	                         registration to them, no release or tombstone of theirs
//	                         (docs/issues/13); written with the placement gate
//	placement-gate           value "1"; mod revision is the placement generation (docs/issues/78)
//	node-state/<id>          a data node's state (JSON); none: active (docs/issues/45). Written with
//	                         the placement gate into and out of failed
//	rebuild-policy           the wait before a missing node is failed, and whether the service
//	                         fails nodes and rebuilds by itself (JSON); none: off
//	rebuild-clock            the time in which a missing node could have heartbeated (JSON)
//	rebuild-observer         the instance that keeps the clock; expires if it stops
//
// Every update is an optimistic transaction: read, check with the domain rules, then write
// conditional on the revisions read. A conflict means a concurrent update; the operation is
// retried from the read.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/pkg/captoken"
	"github.com/flaminio/flaminio/pkg/geometry"
)

const (
	prefix  = "/flaminio/v1/"
	retries = 32
	// WitnessLabel marks a node that votes in the metadata quorum but holds no volume data
	// (ARCHITECTURE §1.2): placement never uses it.
	WitnessLabel = "flaminio.io/witness"
)

// backoff waits before retrying after a conflicting update: a short, growing, random delay,
// so that contending writers spread out instead of colliding again.
func backoff(ctx context.Context, attempt int) error {
	d := time.Duration(rand.Int64N(int64(time.Millisecond) << min(attempt, 6)))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func volumeKey(id string) string          { return prefix + "volumes/" + id }
func chunkPrefix(id string) string        { return prefix + "chunks/" + id + "/" }
func chunkKey(id string, i uint32) string { return fmt.Sprintf("%s%08d", chunkPrefix(id), i) }
func nodeKey(id string) string            { return prefix + "nodes/" + id }
func aliveKey(id string) string           { return prefix + "alive/" + id }
func tombstoneKey(id string) string       { return prefix + "tombstones/" + id }

// Service is the metadata service.
type Service struct {
	metav1.UnimplementedMetadataServiceServer
	kv   kv.KV
	opts Options

	recoveryMu       sync.Mutex
	recoveryStop     context.CancelFunc
	recoveryDone     chan struct{}
	recoveryPassMu   sync.Mutex
	recoveryFirstSrc int
	recoveryCursors  []sourceCursor
	recoveryCohort   map[string]rootObservation
	recoveryPrev     map[string]rootObservation

	rebuildMu   sync.Mutex
	rebuildStop func()

	grantOnce  sync.Once
	grantTable *grantTable

	badReportsMu sync.Mutex
	badReports   map[string]bool // nodes whose last capacity report was refused

	legacySrcMu sync.Mutex
	legacySrc   []byte

	// Injected bugs, set by the package's tests only: no failure-domain check of a move, or one
	// that forgets the staying replicas without a label.
	skipCollisionCheck, skipStayingCheck bool
}

// New returns a service on store.
func New(store kv.KV, opts Options) *Service {
	if opts.TTL == 0 {
		opts.TTL = 10 * time.Second
	}
	return &Service{kv: store, opts: opts}
}

func errStatus(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, domain.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, domain.ErrExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, domain.ErrPlacement), errors.Is(err, domain.ErrCollision), errors.Is(err, domain.ErrNotTarget), errors.Is(err, domain.ErrUseConflict), errors.Is(err, domain.ErrPrecondition), errors.Is(err, domain.ErrOverflow):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrUseChanged), errors.Is(err, domain.ErrConflict):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, domain.ErrNoRoom), errors.Is(err, domain.ErrCapacity):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, kv.ErrSnapshotGone):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, kv.ErrOversized):
		return status.Error(codes.DataLoss, err.Error())
	case errors.Is(err, kv.ErrWorkBudget):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unavailable, err.Error())
}

type nodeRecord struct {
	Address string            `json:"address"`
	Labels  map[string]string `json:"labels,omitempty"`
}

func (s *Service) RegisterNode(ctx context.Context, r *metav1.RegisterNodeRequest) (*metav1.RegisterNodeResponse, error) {
	n := r.GetNode()
	if n == nil || !domain.ValidID(n.GetId()) {
		return nil, errStatus(fmt.Errorf("%w: node needs a valid id", domain.ErrInvalid))
	}
	if n.GetStoreGeneration() != 0 {
		return nil, errStatus(fmt.Errorf("%w: callers never supply a store generation", domain.ErrInvalid))
	}
	if n.GetStoreUuid() != "" && !domain.ValidStoreUUID(n.GetStoreUuid()) {
		return nil, errStatus(fmt.Errorf("%w: store uuid", domain.ErrInvalid))
	}
	mode, _, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	if mode.Mode == domain.ModeActive {
		return s.registerIdentityNode(ctx, n)
	}
	if mode.Mode != domain.ModeLegacy {
		return nil, status.Error(codes.FailedPrecondition, "RegisterNode is refused while enrolling; observe the store through ObserveEnrollmentStore")
	}
	if n.GetStoreUuid() != "" {
		return nil, status.Error(codes.FailedPrecondition, "store identity is reported through ObserveEnrollmentStore until activation")
	}
	// Merge labels into any existing record so the data plane's address registration does not
	// wipe failure-domain labels the agent set, and the agent can overlay zone/rack without
	// clearing other labels (e.g. witness). The two register the same node, maybe at once: the
	// merged record is written only if the record is still the one read (docs/issues/7).
	// A changed registration advances the placement gate atomically with the node write
	// (docs/issues/78). No-ops still ensure the gate is initialized, but do not bump it.
	key := nodeKey(n.GetId())
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		if _, err := s.ensurePlacementGate(ctx); err != nil {
			return nil, errStatus(err)
		}
		e, ok, err := s.kv.Get(ctx, key)
		if err != nil {
			return nil, errStatus(err)
		}
		// A record that does not parse counts as having no labels, and is overwritten: failing
		// would leave the node unable to register, and ListNodes broken.
		var rec nodeRecord
		corrupt := ok && json.Unmarshal(e.Value, &rec) != nil
		if corrupt {
			rec = nodeRecord{}
			ok = false
		}
		// No address keeps the stored one: the CSI node plugin registers labels only, and must
		// not put back an address it read before the data plane registered a new one (docs/issues/7).
		address := n.GetAddress()
		if address == "" {
			if rec.Address == "" {
				return nil, errStatus(fmt.Errorf("%w: node %q has no address on record: it registers with one first",
					domain.ErrNotFound, n.GetId()))
			}
			address = rec.Address
		}
		// The request's labels last: they override stored ones of the same name.
		labels := map[string]string{}
		maps.Copy(labels, rec.Labels)
		maps.Copy(labels, n.GetLabels())
		// Nothing to change: no write and no gate advance (docs/issues/78).
		if ok && rec.Address == address && maps.Equal(rec.Labels, labels) {
			return &metav1.RegisterNodeResponse{}, nil
		}
		b, _ := json.Marshal(nodeRecord{Address: address, Labels: labels})
		if corrupt {
			slog.Warn("node record does not parse: overwriting it", "node", n.GetId())
		}
		// Re-read the gate so the compare matches the revision we bump from.
		ge, gok, err := s.kv.Get(ctx, placementGateKey)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			continue
		}
		gateRev := ge.Rev
		// e.Rev is 0 when it read none: the record must then still be absent.
		applied, err := s.kv.Txn(ctx,
			[]kv.Cmp{{Key: key, Rev: e.Rev}, {Key: placementGateKey, Rev: gateRev}},
			[]kv.Op{{Key: key, Value: b}, bumpPlacementGateOp()},
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if applied {
			return &metav1.RegisterNodeResponse{}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) NodeHeartbeat(ctx context.Context, r *metav1.NodeHeartbeatRequest) (*metav1.NodeHeartbeatResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.heartbeatIdentity(ctx, r)
}

func (s *Service) ListNodes(ctx context.Context, _ *metav1.ListNodesRequest) (*metav1.ListNodesResponse, error) {
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	return &metav1.ListNodesResponse{
		Nodes: nodes, WaitSeconds: p.WaitSeconds, PolicyRevision: uint64(p.rev), Enabled: p.Enabled,
	}, nil
}

// nodes reads each node's state before its drain marker: a caller that read the placement gate first
// and compares it has both as they were.
func (s *Service) nodes(ctx context.Context) ([]*metav1.Node, error) {
	entries, err := s.kv.List(ctx, prefix+"nodes/")
	if err != nil {
		return nil, err
	}
	alive, err := s.kv.List(ctx, prefix+"alive/")
	if err != nil {
		return nil, err
	}
	live := map[string][]byte{}
	for _, e := range alive {
		live[strings.TrimPrefix(e.Key, prefix+"alive/")] = e.Value
	}
	states, err := s.kv.List(ctx, nodeStatePrefix)
	if err != nil {
		return nil, err
	}
	stored := map[string]storedState{}
	for _, e := range states {
		stored[strings.TrimPrefix(e.Key, nodeStatePrefix)] = stateOf(e, true)
	}
	capacities, err := s.kv.List(ctx, capacityPrefix)
	if err != nil {
		return nil, err
	}
	ledgers := map[string]nodeLedger{}
	for _, e := range capacities {
		id := strings.TrimPrefix(e.Key, capacityPrefix)
		ledgers[id] = ledgerOf(id, kv.ReadResult{Entry: e, Found: true})
	}
	// Kept apart from the node record, which the node rewrites whenever it registers.
	drains, err := s.kv.List(ctx, prefix+"drain/")
	if err != nil {
		return nil, err
	}
	draining := map[string]bool{}
	for _, e := range drains {
		draining[strings.TrimPrefix(e.Key, prefix+"drain/")] = true
	}
	var out []*metav1.Node
	for _, e := range entries {
		var rec nodeRecord
		if err := json.Unmarshal(e.Value, &rec); err != nil {
			return nil, err
		}
		id := strings.TrimPrefix(e.Key, prefix+"nodes/")
		value, alive := live[id]
		node := &metav1.Node{Id: id, Address: rec.Address, Labels: rec.Labels, Alive: alive, Draining: draining[id]}
		st, found := stored[id]
		if !found {
			st = stateOf(kv.Entry{}, false)
		}
		life, _, ok, err := s.readLifetime(ctx, id)
		if err != nil {
			return nil, err
		}
		if hasState(rec.Labels, ok) {
			st.fill(node)
		} else {
			// With the revision of a record from before its label, an action on it is refused for what the
			// node is.
			node.StateRevision = uint64(st.rev)
		}
		report, reported := reportOf(value, life)
		node.Capacity = capacityPB(ledgers[id], report, reported)
		if ok && life.LastUUID != nil {
			node.StoreUuid = *life.LastUUID
			node.StoreGeneration = life.Generation
		}
		out = append(out, node)
	}
	return out, nil
}

// readHeader returns a volume's header and its revision. A volume still being created does not
// exist yet.
func (s *Service) readHeader(ctx context.Context, id string) (domain.Header, int64, error) {
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(id), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return domain.Header{}, 0, err
	}
	if ok {
		ih, identity, err := decodeStoredHeader(id, e.Value)
		if err != nil {
			return domain.Header{}, 0, err
		}
		if identity {
			h := ih.Header
			if ih.IdentityState == domain.IdentityStateQuarantined {
				return h, e.Rev, status.Error(codes.FailedPrecondition, "volume is quarantined")
			}
			if h.Creating || h.Deleting {
				return h, 0, fmt.Errorf("%w: volume %q", domain.ErrNotFound, id)
			}
			if (h.CreateOperation == "") != (h.CreateSpec == nil) {
				return h, 0, status.Errorf(codes.DataLoss, "volume %q has an incomplete create identity", id)
			}
			return h, e.Rev, nil
		}
	}
	return decodeHeader(id, e, ok)
}

func decodeHeader(id string, e kv.Entry, ok bool) (domain.Header, int64, error) {
	var h domain.Header
	if ok {
		var err error
		if h, err = decodeHeaderBounded(e.Value); err != nil {
			if len(e.Value) <= domain.MaxCreateRecordBytes && !hasUseField(e.Value) {
				parseErr := json.Unmarshal(e.Value, &h)
				var syntaxErr *json.SyntaxError
				var typeErr *json.UnmarshalTypeError
				if errors.As(parseErr, &syntaxErr) || errors.As(parseErr, &typeErr) &&
					typeErr.Field != "create_spec" && !strings.HasPrefix(typeErr.Field, "create_spec.") &&
					typeErr.Field != "use" && !strings.HasPrefix(typeErr.Field, "use.") {
					err = parseErr
				}
			}
			return h, 0, err
		}
	}
	// A volume being created or deleted does not exist for any other operation.
	if !ok || h.Creating || h.Deleting {
		return h, 0, fmt.Errorf("%w: volume %q", domain.ErrNotFound, id)
	}
	if (h.CreateOperation == "") != (h.CreateSpec == nil) {
		return h, 0, status.Errorf(codes.DataLoss, "volume %q has an incomplete create identity", id)
	}
	return h, e.Rev, nil
}

// chunkMissing explains a chunk record that is not there: the volume was deleted (or is being
// deleted) since its header was read, which is NotFound like any other operation on it, or its
// records are damaged.
func (s *Service) chunkMissing(ctx context.Context, id string, chunk uint32) error {
	if _, _, err := s.readHeader(ctx, id); err != nil {
		return err
	}
	return status.Errorf(codes.Internal, "volume %q: chunk %d missing", id, chunk)
}

func (s *Service) readVolume(ctx context.Context, id string) (*domain.Volume, error) {
	v, _, err := s.readVolumeView(ctx, id, 0)
	return v, err
}

// readVolumeView validates the header around one atomic prefix snapshot. A positive
// expectedRevision pins the view to an already committed Attach; it never retries a write.
func (s *Service) readVolumeView(ctx context.Context, id string, expectedRevision int64) (*domain.Volume, int64, error) {
	read := func() (domain.Header, int64, error) {
		if err := ctx.Err(); err != nil {
			return domain.Header{}, 0, err
		}
		h, rev, err := s.readHeader(ctx, id)
		if expectedRevision > 0 && (errors.Is(err, domain.ErrNotFound) || err == nil && rev != expectedRevision) {
			return domain.Header{}, 0, status.Errorf(codes.Aborted, "volume %q: committed attach revision %d superseded", id, expectedRevision)
		}
		return h, rev, err
	}
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, 0, err
			}
		}
		h, rev, err := read()
		if err != nil {
			return nil, 0, err
		}
		entries, err := s.kv.List(ctx, chunkPrefix(id))
		if err != nil {
			return nil, 0, err
		}
		_, finalRev, err := read()
		if err != nil {
			return nil, 0, err
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if finalRev != rev {
			continue
		}
		// Only classify chunk state after the unchanged header proves that it coexisted
		// with this prefix snapshot. A concurrent replacement discards the whole candidate.
		count, err := h.ChunkCount()
		if err != nil {
			return nil, 0, status.Errorf(codes.FailedPrecondition, "volume %q: %v; operator action is required", id, err)
		}
		if len(entries) != count {
			return nil, 0, status.Errorf(codes.Internal, "volume %q: %d chunk records, want %d", id, len(entries), count)
		}
		v := &domain.Volume{Header: h, Chunks: make([]domain.Chunk, len(entries))}
		for i, e := range entries {
			if e.Key != chunkKey(id, uint32(i)) {
				return nil, 0, status.Errorf(codes.Internal, "volume %q: chunk key %q, want %q", id, e.Key, chunkKey(id, uint32(i)))
			}
			var probe struct {
				IdentitySchema uint32 `json:"identity_schema"`
			}
			_ = json.Unmarshal(e.Value, &probe)
			if probe.IdentitySchema == domain.IdentitySchema {
				c, err := domain.DecodeIdentityChunk(e.Value, h.Replicas)
				if err != nil {
					return nil, 0, status.Error(codes.DataLoss, err.Error())
				}
				if c.IdentityState == domain.IdentityStateQuarantined {
					return nil, 0, status.Error(codes.FailedPrecondition, "chunk is quarantined")
				}
				for _, r := range c.ReplicaRefs {
					v.Chunks[i].Replicas = append(v.Chunks[i].Replicas, r.Node)
				}
				for _, r := range c.ISRRefs {
					v.Chunks[i].ISR = append(v.Chunks[i].ISR, r.Node)
				}
				v.Chunks[i].ISRVer = c.ISRVer
				continue
			}
			if err := json.Unmarshal(e.Value, &v.Chunks[i]); err != nil {
				return nil, 0, status.Errorf(codes.Internal, "volume %q: chunk %d: %v", id, i, err)
			}
		}
		if v.ID != id || !domain.ValidID(v.ID) || v.Target != "" && !domain.ValidID(v.Target) {
			return nil, 0, status.Error(codes.DataLoss, "volume header identity disagrees with its key or grammar")
		}
		if err := fullVolumeBounds(v); err != nil {
			return nil, 0, err
		}
		return v, rev, nil
	}
	return nil, 0, status.Error(codes.Aborted, "too much contention")
}

func chunkPB(c domain.Chunk) *metav1.ChunkMeta {
	out := &metav1.ChunkMeta{Replicas: c.Replicas, Isr: c.ISR, IsrVer: c.ISRVer}
	if c.Moving != nil {
		out.MovingFrom, out.MovingTo = c.Moving.From, c.Moving.To
	}
	return out
}

func volumePB(v *domain.Volume) *metav1.Volume {
	u := domain.UseAuthority{Schema: 1}
	if v.Use != nil {
		u = *v.Use
	}
	out := &metav1.Volume{
		Id: v.ID, SizeBytes: v.SizeBytes, ChunkBytes: v.ChunkBytes, Replicas: v.Replicas,
		MinIsr: v.MinISR, Epoch: v.Epoch, Target: v.Target,
		Initialization: &metav1.InitializationState{
			State: metav1.InitializationPhase(u.State), Operation: u.Operation, Node: u.Node,
			Epoch: u.Epoch, FirstEpoch: v.FirstEpoch, EffectiveProfile: metav1.UseProfile(u.Profile),
		},
		FailureDomain: v.FailureDomain, FailureDomainPolicy: v.FailureDomainPolicy,
		Held: v.Held(), Maintenance: v.Maintenance(),
	}
	if out.FailureDomain == "" {
		out.FailureDomain = domain.DomainNode.String()
	}
	if out.FailureDomainPolicy == "" {
		out.FailureDomainPolicy = domain.PolicyStrict.String()
	}
	if v.CreateSpec != nil {
		out.UseProfile = metav1.UseProfile(v.CreateSpec.UseProfile)
		if q := v.CreateSpec.QoS; q.Limited() {
			out.Qos = &metav1.QosPolicy{Iops: q.IOPS, BytesPerSecond: q.BytesPerSecond, BurstIops: q.BurstIOPS, BurstBytes: q.BurstBytes}
		}
	}
	for _, c := range v.Chunks {
		out.Chunks = append(out.Chunks, chunkPB(c))
	}
	return out
}

// Every full-volume wrapper fits below this maximum credential-bearing wrapper. Checking
// actual encoding also refuses corrupt chunk shapes that exceed the geometry accounting.
func fullVolumeBounds(v *domain.Volume) error {
	b, err := geometry.MetadataBound(uint64(len(v.Chunks)), v.Replicas)
	if err != nil || b > geometry.MetadataBytes {
		return status.Error(codes.FailedPrecondition, "unsupported full-volume reply geometry")
	}
	worst := &metav1.InitializationResponse{
		Volume: volumePB(v), Operation: strings.Repeat("x", 36), Epoch: ^uint64(0),
		Credentials: &metav1.InitializationCredentials{
			ReplicaToken: make([]byte, captoken.MaxLen), InitializerTicket: make([]byte, captoken.InitializationMaxLen),
			TargetHandoff: make([]byte, captoken.HandoffLen),
		},
	}
	if size := uint64(proto.Size(worst)); size > b || size > geometry.MetadataBytes {
		return status.Error(codes.DataLoss, "full-volume reply exceeds its metadata bound")
	}
	return nil
}

func requestedUseProfile(profile metav1.UseProfile) (domain.UseProfile, error) {
	if profile < metav1.UseProfile_USE_PROFILE_UNKNOWN || profile > metav1.UseProfile_USE_PROFILE_EXT4 {
		return 0, fmt.Errorf("%w: use profile", domain.ErrInvalid)
	}
	return domain.UseProfile(profile), nil
}

func requestedCreateSpec(r *metav1.CreateVolumeRequest) (domain.Spec, error) {
	profile, err := requestedUseProfile(r.GetUseProfile())
	if err != nil {
		return domain.Spec{}, err
	}
	fd, err := domain.ParseFailureDomain(r.GetFailureDomain())
	if err != nil {
		return domain.Spec{}, err
	}
	pol, err := domain.ParsePlacementPolicy(r.GetFailureDomainPolicy())
	if err != nil {
		return domain.Spec{}, err
	}
	spec := domain.Spec{
		ID: r.GetId(), SizeBytes: r.GetSizeBytes(), ChunkBytes: r.GetChunkBytes(),
		Replicas: r.GetReplicas(), MinISR: r.GetMinIsr(), PreferNode: r.GetPreferNode(),
		Domain: fd, Policy: pol, UseProfile: profile,
		QoS: domain.QoS{
			IOPS: r.GetQos().GetIops(), BytesPerSecond: r.GetQos().GetBytesPerSecond(),
			BurstIOPS: r.GetQos().GetBurstIops(), BurstBytes: r.GetQos().GetBurstBytes(),
		},
	}
	if err := spec.Validate(); err != nil {
		return domain.Spec{}, err
	}
	return spec, nil
}

func (s *Service) CreateVolume(ctx context.Context, r *metav1.CreateVolumeRequest) (*metav1.CreateVolumeResponse, error) {
	spec, err := requestedCreateSpec(r)
	if err != nil {
		return nil, errStatus(err)
	}
	v, err := s.createVolume(ctx, spec)
	if err != nil {
		return nil, errStatus(err)
	}
	vol, err := s.volumeResponse(ctx, v)
	if err != nil {
		return nil, err
	}
	return &metav1.CreateVolumeResponse{Volume: vol}, nil
}

func (s *Service) GetVolume(ctx context.Context, r *metav1.GetVolumeRequest) (*metav1.GetVolumeResponse, error) {
	var vol *metav1.Volume
	if s.identityActive(ctx) {
		h, chunks, _, err := s.readIdentityVolume(ctx, r.GetId())
		if err != nil {
			return nil, errStatus(err)
		}
		vol = identityVolumePB(h, chunks)
	} else {
		// Read-only legacy inventory remains available before activation.
		v, err := s.readVolume(ctx, r.GetId())
		if err != nil {
			return nil, errStatus(err)
		}
		vol = volumePB(v)
	}
	// Whatever the switch: an older data plane would serve the volume without its limits.
	if caller, ok := callerOf(ctx); ok && caller.Component == "io" && vol.Qos != nil && !r.GetEnforcesQos() {
		return nil, status.Errorf(codes.FailedPrecondition, "volume %s has a QoS policy and this data plane does not enforce it", vol.Id)
	}
	return &metav1.GetVolumeResponse{Volume: vol}, nil
}

// DeleteVolume deletes a volume in two steps (docs/issues/8). First it marks the header as
// deleting: from then on the volume does not exist for any other operation, and moves and ISR
// changes, which compare the header, can no longer change a chunk's replicas. Then it lists the
// chunks, so its tombstone names every node that may hold a copy, and deletes the header and writes
// the tombstone in one transaction. A deletion interrupted between the two steps leaves the header
// marked; the next DeleteVolume of the volume finishes it. It drops the chunk records last. Nodes
// delete their local replicas and ConfirmDeletion; the tombstone goes when all have confirmed.
func (s *Service) DeleteVolume(ctx context.Context, r *metav1.DeleteVolumeRequest) (*metav1.DeleteVolumeResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.deleteIdentityVolume(ctx, r)
}

func (s *Service) ListTombstones(ctx context.Context, r *metav1.ListTombstonesRequest) (*metav1.ListTombstonesResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.listIdentityTombstones(ctx, r)
}

func (s *Service) ConfirmDeletion(ctx context.Context, r *metav1.ConfirmDeletionRequest) (*metav1.ConfirmDeletionResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.confirmIdentityDeletion(ctx, r)
}

func logConfirmation(ctx context.Context, volume, node string, pending []string, rev int64) {
	caller, addr, serial := callerFields(ctx)
	slog.Info("deletion confirmed", "caller", caller, "peer", addr, "serial", serial,
		"volume", volume, "node", node, "pending", pending, "revision", rev)
}

// actorKey carries the name of the part of the service that calls, for the log. It grants nothing.
type actorKey struct{}

// callerFields are the caller's identity, address and certificate serial, for the log.
func callerFields(ctx context.Context) (caller, addr, serial string) {
	caller = "unauthenticated"
	if actor, ok := ctx.Value(actorKey{}).(string); ok {
		caller = actor
	}
	if id, ok := callerOf(ctx); ok {
		caller = id.String()
	}
	if p, ok := peer.FromContext(ctx); ok {
		if p.Addr != nil {
			addr = p.Addr.String()
		}
		if t, ok := p.AuthInfo.(credentials.TLSInfo); ok && len(t.State.PeerCertificates) > 0 {
			serial = t.State.PeerCertificates[0].SerialNumber.Text(16)
		}
	}
	return caller, addr, serial
}

func (s *Service) Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	return s.attachIdentity(ctx, r)
}

func (s *Service) ChangeIsr(ctx context.Context, r *metav1.ChangeIsrRequest) (*metav1.ChangeIsrResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.changeIdentityIsr(ctx, r)
}

func drainKey(node string) string { return prefix + "drain/" + node }

func (s *Service) DrainNode(ctx context.Context, r *metav1.DrainNodeRequest) (*metav1.DrainNodeResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	if !domain.ValidID(r.GetNode()) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, r.GetNode()))
	}
	node := r.GetNode()
	if r.GetDraining() {
		return s.markDrain(ctx, node)
	}
	return s.unmarkDrain(ctx, node)
}

// markDrain ensures the placement gate, then marks the node draining. An existing marker is
// idempotent: its modification revision is returned after initialization. Otherwise the marker
// and gate advance together; the drain generation is the marker's modification revision.
func (s *Service) markDrain(ctx context.Context, node string) (*metav1.DrainNodeResponse, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		if _, err := s.ensurePlacementGate(ctx); err != nil {
			return nil, errStatus(err)
		}
		ne, nok, err := s.kv.Get(ctx, nodeKey(node))
		if err != nil {
			return nil, errStatus(err)
		}
		if !nok {
			return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, node))
		}
		de, dok, err := s.kv.Get(ctx, drainKey(node))
		if err != nil {
			return nil, errStatus(err)
		}
		if dok {
			gen, err := generationToUint64(de.Rev)
			if err != nil {
				return nil, errStatus(err)
			}
			return &metav1.DrainNodeResponse{Generation: gen}, nil
		}
		ge, gok, err := s.kv.Get(ctx, placementGateKey)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			continue
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return nil, err
		}
		rev, applied, err := s.kv.TxnRev(ctx,
			[]kv.Cmp{
				{Key: nodeKey(node), Rev: ne.Rev},
				{Key: placementGateKey, Rev: ge.Rev},
				{Key: drainKey(node), Rev: 0},
				{Key: identityModeKey(), Rev: modeRev},
			},
			[]kv.Op{
				{Key: drainKey(node), Value: []byte("1")},
				bumpPlacementGateOp(),
			},
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if applied {
			// Marker and gate share the transaction revision.
			gen, err := generationToUint64(rev)
			if err != nil {
				return nil, errStatus(err)
			}
			return &metav1.DrainNodeResponse{Generation: gen}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

// unmarkDrain deletes the drain marker and advances the placement gate together. Already absent
// is a no-op (generation 0). It does not cancel creations. A forgotten node stays marked.
func (s *Service) unmarkDrain(ctx context.Context, node string) (*metav1.DrainNodeResponse, error) {
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		if _, err := s.ensurePlacementGate(ctx); err != nil {
			return nil, errStatus(err)
		}
		de, dok, err := s.kv.Get(ctx, drainKey(node))
		if err != nil {
			return nil, errStatus(err)
		}
		if !dok {
			return &metav1.DrainNodeResponse{}, nil
		}
		ge, gok, err := s.kv.Get(ctx, placementGateKey)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			continue
		}
		// Read after the gate, which forgetting a node bumps: the compare below covers the mark.
		if _, err := s.refuseForgotten(ctx, node); err != nil {
			return nil, err
		}
		_, modeRev, err := s.requireActive(ctx)
		if err != nil {
			return nil, err
		}
		applied, err := s.kv.Txn(ctx,
			[]kv.Cmp{
				{Key: drainKey(node), Rev: de.Rev},
				{Key: placementGateKey, Rev: ge.Rev},
				{Key: identityModeKey(), Rev: modeRev},
			},
			[]kv.Op{
				{Key: drainKey(node), Delete: true},
				bumpPlacementGateOp(),
			},
		)
		if err != nil {
			return nil, errStatus(err)
		}
		if applied {
			return &metav1.DrainNodeResponse{}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

func (s *Service) ListVolumes(ctx context.Context, _ *metav1.ListVolumesRequest) (*metav1.ListVolumesResponse, error) {
	entries, err := s.kv.List(ctx, prefix+"volumes/")
	if err != nil {
		return nil, errStatus(err)
	}
	out := &metav1.ListVolumesResponse{}
	for _, e := range entries {
		var h domain.Header
		if json.Unmarshal(e.Value, &h) == nil && !h.Creating && !h.Deleting {
			out.Ids = append(out.Ids, h.ID)
		}
	}
	return out, nil
}

// MoveReplica records a requested move on the chunk, conditional on the chunk record, the
// volume header and the placement gate it read (docs/issues/78). It changes neither replicas
// nor ISR, and bumps no version: the target does that, under its epoch, and a concurrent ISR
// change of the target's fails its compare and is tried again. Comparing the header fences the
// move off a volume being deleted (docs/issues/8): a deletion marks the header first, so the
// move then finds the volume gone (NotFound). An attach meanwhile makes the move read again.
// A failed or currently draining destination is refused before any CheckMove no-op. A strict volume's failure
// domain may refuse the destination too (docs/issues/18): this is the only check of it, as
// ChangeIsr carries out recorded moves only.
func (s *Service) MoveReplica(ctx context.Context, r *metav1.MoveReplicaRequest) (*metav1.MoveReplicaResponse, error) {
	if _, _, err := s.requireActive(ctx); err != nil {
		return nil, err
	}
	return s.moveIdentityReplica(ctx, r, nil)
}
