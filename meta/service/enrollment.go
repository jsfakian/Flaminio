package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

const (
	enrollStateInventory = 1
	enrollStateEnrolling = 2
	enrollStateVerifying = 3
	enrollStateReady     = 4
	enrollStateActive    = 5
)

type enrollmentJob struct {
	Operation              string   `json:"operation"`
	InventoryGeneration    uint64   `json:"inventory_generation"`
	Actor                  string   `json:"actor"`
	EvidenceDigest         string   `json:"evidence_digest"`
	State                  uint32   `json:"state"`
	InventoryCursor        string   `json:"inventory_cursor"`
	InventoryDigest        string   `json:"inventory_digest"`
	InventoryCount         uint64   `json:"inventory_count"`
	EnrollCursor           uint64   `json:"enroll_cursor"`
	VerifyCursor           string   `json:"verify_cursor"`
	VerifyDigest           string   `json:"verify_digest"`
	ConvertedCount         uint64   `json:"converted_count"`
	QuarantinedCount       uint64   `json:"quarantined_count"`
	VerificationGeneration uint64   `json:"verification_generation"`
	LastFailure            string   `json:"last_failure,omitempty"`
	ExpectedSchema         uint32   `json:"expected_schema"`
	ActiveProfiles         []uint32 `json:"active_profiles"`
	BinaryInventoryDigest  string   `json:"binary_inventory_digest"`
	LastBatchID            string   `json:"last_batch_id,omitempty"`
	LastBatchHash          string   `json:"last_batch_hash,omitempty"`
	InventoryPhase         int      `json:"inventory_phase"`
	VerifyPhase            int      `json:"verify_phase"`
	LegacySourceKey        string   `json:"legacy_source_key,omitempty"`
	LegacySourceRev        uint64   `json:"legacy_source_rev,omitempty"`
	LegacySourceHash       string   `json:"legacy_source_hash,omitempty"`
	VerifyChargeVolume     string   `json:"verify_charge_volume,omitempty"`
	VerifyChargeOp         string   `json:"verify_charge_op,omitempty"`
	VerifyChargeRefs       uint64   `json:"verify_charge_refs,omitempty"`
	VerifyChargePending    uint64   `json:"verify_charge_pending,omitempty"`
}

type enrollmentObservation struct {
	UUID              string `json:"uuid"`
	IOIdentity        string `json:"io_identity"`
	Challenge         string `json:"challenge"`
	ObservedAt        int64  `json:"observed_at"`
	NodeRevision      int64  `json:"node_revision"`
	ObservationDigest string `json:"observation_digest"`
}

type storedInventoryItem struct {
	Key            []byte   `json:"key"`
	SourceRevision uint64   `json:"source_revision"`
	SourceHash     []byte   `json:"source_hash"`
	Kind           uint32   `json:"kind"`
	Volume         string   `json:"volume,omitempty"`
	FirstEpoch     uint64   `json:"first_epoch,omitempty"`
	LegacyNodes    []string `json:"legacy_nodes,omitempty"`
	Converted      bool     `json:"converted,omitempty"`
	SourceKey      string   `json:"source_key"`
	Field          string   `json:"field,omitempty"`
	Ordinal        uint32   `json:"ordinal,omitempty"`
	EntryNode      string   `json:"entry_node,omitempty"`
	Confirmed      bool     `json:"confirmed,omitempty"`
	Quarantine     string   `json:"quarantine,omitempty"`
	ItemHash       string   `json:"item_hash,omitempty"`
}

type conversionRecord struct {
	OriginalHash      string                    `json:"original_hash"`
	CurrentHash       string                    `json:"current_hash"`
	Resolution        string                    `json:"resolution"`
	Evidence          string                    `json:"evidence"`
	Observation       string                    `json:"observation,omitempty"`
	LegacyIncarnation string                    `json:"legacy_incarnation,omitempty"`
	Binding           *metav1.EnrollmentBinding `json:"binding,omitempty"`
}

func enrollmentKey(op string) string { return prefix + "store-enrollment/" + op }
func observationKey(op, node string) string {
	return prefix + "store-observation/" + op + "/" + node
}
func inventoryItemKey(op string, n uint64) string {
	return fmt.Sprintf("%sstore-inventory/%s/%08d", prefix, op, n)
}
func conversionKey(op, hash string) string { return prefix + "store-conversion/" + op + "/" + hash }
func correctionKey(op, id string) string   { return prefix + "store-correction/" + op + "/" + id }
func quarantineKey(op, hash string) string { return prefix + "store-quarantine/" + op + "/" + hash }
func quarantineSrcKey(op, hash string) string {
	return prefix + "store-quarantine-src/" + op + "/" + hash
}

func (s *Service) refuseInsecureEnrollment() error {
	if s.opts.TrustDomain == "" {
		return status.Error(codes.PermissionDenied, "enrollment refuses insecure mode")
	}
	return nil
}

func digest32(b []byte) (string, error) {
	if len(b) != 32 {
		return "", fmt.Errorf("%w: digest", domain.ErrInvalid)
	}
	return hex.EncodeToString(b), nil
}

func jobStatus(j enrollmentJob) *metav1.EnrollmentStatus {
	op, _ := hex.DecodeString(j.Operation)
	inv, _ := hex.DecodeString(j.InventoryDigest)
	ver, _ := hex.DecodeString(j.VerifyDigest)
	bin, _ := hex.DecodeString(j.BinaryInventoryDigest)
	return &metav1.EnrollmentStatus{
		Operation: op, InventoryGeneration: j.InventoryGeneration, State: j.State,
		InventoryCount: j.InventoryCount, ConvertedCount: j.ConvertedCount, QuarantinedCount: j.QuarantinedCount,
		InventoryDigest: inv, VerifyDigest: ver, ActiveProfiles: append([]uint32(nil), j.ActiveProfiles...),
		BinaryInventoryDigest: bin, EnrollCursor: j.EnrollCursor, VerificationGeneration: j.VerificationGeneration,
	}
}

func (s *Service) readJob(ctx context.Context, op string) (enrollmentJob, int64, error) {
	e, ok, err := s.kv.GetBounded(ctx, enrollmentKey(op), 4096)
	if err != nil {
		return enrollmentJob{}, 0, err
	}
	if !ok {
		return enrollmentJob{}, 0, status.Error(codes.NotFound, "unknown enrollment operation")
	}
	var j enrollmentJob
	if err := json.Unmarshal(e.Value, &j); err != nil {
		return enrollmentJob{}, 0, status.Error(codes.DataLoss, "enrollment job")
	}
	return j, e.Rev, nil
}

func (s *Service) BeginStoreEnrollment(ctx context.Context, r *metav1.BeginStoreEnrollmentRequest) (*metav1.BeginStoreEnrollmentResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	ev, err := digest32(r.GetEvidenceDigest())
	if err != nil {
		return nil, errStatus(err)
	}
	bin, err := digest32(r.GetBinaryInventoryDigest())
	if err != nil {
		return nil, errStatus(err)
	}
	for _, p := range r.GetActiveProfiles() {
		if p == 1 || p == 2 || p == 4 {
			return nil, status.Error(codes.FailedPrecondition, "unsupported active profile")
		}
		if p > 4 {
			return nil, errStatus(fmt.Errorf("%w: profile", domain.ErrInvalid))
		}
	}
	caller, _ := callerOf(ctx)
	mode, modeRev, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	if uint64(modeRev) != r.GetExpectedModeRevision() && mode.Mode != domain.ModeEnrolling {
		return nil, status.Error(codes.Aborted, "identity mode revision")
	}
	if mode.Mode == domain.ModeActive {
		return nil, status.Error(codes.FailedPrecondition, "identity mode is active")
	}
	if mode.Mode == domain.ModeEnrolling {
		if mode.Operation == nil || *mode.Operation != op {
			return nil, status.Error(codes.AlreadyExists, "another enrollment operation is active")
		}
		j, rev, err := s.readJob(ctx, op)
		if err != nil {
			return nil, err
		}
		if j.EvidenceDigest != ev || j.BinaryInventoryDigest != bin {
			return nil, status.Error(codes.AlreadyExists, "enrollment inputs changed")
		}
		return &metav1.BeginStoreEnrollmentResponse{Enrollment: jobStatus(j), Revision: uint64(rev)}, nil
	}
	next, err := domain.NextMode(mode, domain.ModeEnrolling, &op)
	if err != nil {
		return nil, errStatus(err)
	}
	seed := sha256.Sum256(append([]byte("FLSTORE-INVENTORY-1"), r.GetOperation()...))
	j := enrollmentJob{
		Operation: op, InventoryGeneration: next.Generation, Actor: caller.String(),
		EvidenceDigest: ev, State: enrollStateInventory, InventoryDigest: hex.EncodeToString(seed[:]),
		ExpectedSchema: 2, ActiveProfiles: append([]uint32(nil), r.GetActiveProfiles()...),
		BinaryInventoryDigest: bin, VerificationGeneration: 1,
	}
	jb, _ := json.Marshal(j)
	mb, err := domain.EncodeIdentityMode(next)
	if err != nil {
		return nil, errStatus(err)
	}
	rev, applied, err := s.kv.TxnRev(ctx,
		[]kv.Cmp{{Key: identityModeKey(), Rev: modeRev}, {Key: enrollmentKey(op), Rev: 0}},
		[]kv.Op{{Key: identityModeKey(), Value: mb}, {Key: enrollmentKey(op), Value: jb}},
	)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "begin enrollment conflict")
	}
	return &metav1.BeginStoreEnrollmentResponse{Enrollment: jobStatus(j), Revision: uint64(rev)}, nil
}

func (s *Service) ObserveEnrollmentStore(ctx context.Context, r *metav1.ObserveEnrollmentStoreRequest) (*metav1.ObserveEnrollmentStoreResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	if !domain.ValidID(r.GetNode()) || !domain.ValidStoreUUID(r.GetStoreUuid()) || len(r.GetChallenge()) != 32 {
		return nil, errStatus(fmt.Errorf("%w: observation", domain.ErrInvalid))
	}
	mode, _, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	if mode.Mode != domain.ModeEnrolling || mode.Operation == nil || *mode.Operation != op {
		return nil, status.Error(codes.FailedPrecondition, "observation is accepted only while enrolling")
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	if j.State != enrollStateInventory && j.State != enrollStateEnrolling {
		return nil, status.Error(codes.FailedPrecondition, "observation phase")
	}
	caller, authenticated := callerOf(ctx)
	if !authenticated || caller.Component != "io" || caller.Node != r.GetNode() {
		return nil, status.Error(codes.PermissionDenied, "observation is own-node io only")
	}
	ioID := caller.String()
	ne, _, _ := s.kv.Get(ctx, nodeKey(r.GetNode()))
	sum := sha256.Sum256(append(append([]byte(r.GetStoreUuid()), r.GetChallenge()...), []byte(ioID)...))
	obs := enrollmentObservation{
		UUID: r.GetStoreUuid(), IOIdentity: ioID, Challenge: hex.EncodeToString(r.GetChallenge()),
		ObservedAt: time.Now().Unix(), NodeRevision: ne.Rev, ObservationDigest: hex.EncodeToString(sum[:]),
	}
	b, _ := json.Marshal(obs)
	if len(b) > 1024 {
		return nil, status.Error(codes.ResourceExhausted, "observation exceeds bound")
	}
	prev, pok, err := s.kv.GetBounded(ctx, observationKey(op, r.GetNode()), 1024)
	if err != nil {
		return nil, errStatus(err)
	}
	prevRev := int64(0)
	if pok {
		prevRev = prev.Rev
		var old enrollmentObservation
		if json.Unmarshal(prev.Value, &old) == nil && old.UUID != obs.UUID {
			j.VerificationGeneration++
			j.VerifyCursor, j.VerifyDigest = "", ""
			if j.State == enrollStateReady {
				return nil, status.Error(codes.FailedPrecondition, "READY is immutable")
			}
			j.State = enrollStateEnrolling
		}
	}
	_, modeRev, err := s.requireEnrolling(ctx, op)
	if err != nil {
		return nil, err
	}
	jb, _ := json.Marshal(j)
	rev, applied, err := s.kv.TxnRev(ctx,
		[]kv.Cmp{{Key: enrollmentKey(op), Rev: jrev}, {Key: observationKey(op, r.GetNode()), Rev: prevRev}, {Key: identityModeKey(), Rev: modeRev}},
		[]kv.Op{{Key: observationKey(op, r.GetNode()), Value: b}, {Key: enrollmentKey(op), Value: jb}},
	)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "observation conflict")
	}
	return &metav1.ObserveEnrollmentStoreResponse{ObservationDigest: sum[:], Revision: uint64(rev)}, nil
}

var inventoryPrefixes = []struct {
	kind   uint32
	prefix string
}{
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "nodes/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "store-lifetime/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER), prefix + "volumes/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN), prefix + "create-plans/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK), prefix + "chunks/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE), prefix + "tombstones/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE_REF), prefix + "tombstone-refs/"},
}

var verifyPrefixes = []struct {
	kind   uint32
	prefix string
}{
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "nodes/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER), prefix + "volumes/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN), prefix + "create-roots/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN), prefix + "create-plans/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK), prefix + "chunks/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE), prefix + "tombstones/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE_REF), prefix + "tombstone-refs/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE_REF), prefix + "tombstone-index/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "store-lifetime/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER), prefix + "replica-gate/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "drain/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE), prefix + "store-shadow-tombstone/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "store-inventory/"},
	{uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE), prefix + "store-conversion/"},
}

func chainDigest(prev string, kind uint32, key string, rev uint64, hash []byte) string {
	p, _ := hex.DecodeString(prev)
	h := sha256.New()
	h.Write(p)
	var u32 [4]byte
	var u64 [8]byte
	binary.BigEndian.PutUint32(u32[:], kind)
	h.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(key)))
	h.Write(u32[:])
	h.Write([]byte(key))
	binary.BigEndian.PutUint64(u64[:], rev)
	h.Write(u64[:])
	h.Write(hash)
	return hex.EncodeToString(h.Sum(nil))
}

func mintInventoryItem(op string, n uint64, item storedInventoryItem) storedInventoryItem {
	item.Key = []byte(inventoryItemKey(op, n))
	item.ItemHash = itemHashOf(item)
	return item
}

func inventoryPB(item storedInventoryItem) *metav1.InventoryItem {
	return &metav1.InventoryItem{
		Key: item.Key, SourceRevision: item.SourceRevision, SourceHash: item.SourceHash,
		Kind: item.Kind, Volume: item.Volume, FirstEpoch: item.FirstEpoch,
		LegacyNodes: append([]string(nil), item.LegacyNodes...), Converted: item.Converted,
	}
}

func (s *Service) InventoryStores(ctx context.Context, r *metav1.InventoryStoresRequest) (*metav1.InventoryStoresResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	limit := r.GetLimit()
	if limit == 0 {
		limit = 16
	}
	if limit < 1 || limit > 16 {
		return nil, errStatus(fmt.Errorf("%w: inventory limit", domain.ErrInvalid))
	}
	_, modeRev, err := s.requireEnrolling(ctx, op)
	if err != nil {
		return nil, err
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	if uint64(jrev) != r.GetExpectedRevision() {
		return nil, status.Error(codes.Aborted, "enrollment revision")
	}
	if j.State != enrollStateInventory {
		return &metav1.InventoryStoresResponse{Complete: true, Status: jobStatus(j), Revision: uint64(jrev)}, nil
	}
	if len(r.GetCursor()) > 0 && string(r.GetCursor()) != j.InventoryCursor {
		return nil, status.Error(codes.Aborted, "inventory cursor")
	}
	out := &metav1.InventoryStoresResponse{}
	pending := make([]storedInventoryItem, 0, limit)
	pageBytes := 0
	phase := j.InventoryPhase
	after := j.InventoryCursor
	addItem := func(item storedInventoryItem) bool {
		item = mintInventoryItem(op, j.InventoryCount+uint64(len(pending)), item)
		pb := inventoryPB(item)
		sz := len(pb.Key) + len(pb.SourceHash) + len(pb.Volume) + 64
		for _, n := range pb.LegacyNodes {
			sz += len(n)
		}
		if len(pending) > 0 && (uint32(len(pending)) >= limit || pageBytes+sz > inventoryPageMaxBytes) {
			return false
		}
		pending = append(pending, item)
		pageBytes += sz
		return true
	}
	for phase < len(inventoryPrefixes) && uint32(len(pending)) < limit && pageBytes < inventoryPageMaxBytes {
		p := inventoryPrefixes[phase]
		if src, field, next, ok := parseProjectionCursor(after); ok {
			if err := s.appendLegacyProjections(ctx, &j, src, field, next, int(limit)-len(pending), addItem); err != nil {
				return nil, err
			}
			if _, _, _, still := parseProjectionCursor(j.InventoryCursor); still {
				break
			}
			after = j.InventoryCursor
			continue
		}
		page, err := s.kv.ScanKeys(ctx, p.prefix, after, int(limit)-len(pending))
		if err != nil {
			return nil, errStatus(err)
		}
		stopped := false
		for _, kr := range page.Entries {
			if p.kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE) {
				kind, e, hash, quarantine, err := s.classifyTombstone(ctx, kr.Key, kr.Rev)
				if err != nil {
					return nil, errStatus(err)
				}
				if kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE) {
					item := storedInventoryItem{
						SourceRevision: uint64(e.Rev), SourceHash: hash, Kind: kind,
						SourceKey: kr.Key, Volume: volumeFromTombstoneKey(kr.Key),
					}
					if !addItem(item) {
						stopped = true
						break
					}
					j.InventoryCursor = kr.Key
					continue
				}
				j.LegacySourceKey = kr.Key
				j.LegacySourceRev = uint64(e.Rev)
				j.LegacySourceHash = hex.EncodeToString(hash)
				if quarantine != "" {
					item := storedInventoryItem{
						SourceRevision: uint64(e.Rev), SourceHash: hash,
						Kind: kind, SourceKey: kr.Key, Volume: volumeFromTombstoneKey(kr.Key),
						Field: legacyProjFieldQuarantine, Quarantine: quarantine,
					}
					if !addItem(item) {
						stopped = true
						break
					}
					j.InventoryCursor = kr.Key
					j.LegacySourceKey, j.LegacySourceHash, j.LegacySourceRev = "", "", 0
					continue
				}
				if err := s.appendLegacyProjections(ctx, &j, kr.Key, "", 0, int(limit)-len(pending), addItem); err != nil {
					return nil, err
				}
				if _, _, _, still := parseProjectionCursor(j.InventoryCursor); still {
					stopped = true
					break
				}
				continue
			}
			bound := sourceBound(p.kind)
			e, ok, err := s.kv.GetBounded(ctx, kr.Key, bound)
			if err != nil {
				if errorsIsOversized(err) {
					sum := sha256.Sum256([]byte("FLSTORE-OVERSIZED|" + kr.Key))
					item := storedInventoryItem{
						SourceRevision: uint64(kr.Rev), SourceHash: sum[:], Kind: p.kind,
						SourceKey: kr.Key, Quarantine: "oversized source record",
					}
					if !addItem(item) {
						stopped = true
						break
					}
					j.InventoryCursor = kr.Key
					continue
				}
				return nil, errStatus(err)
			}
			if !ok {
				continue
			}
			sum := sha256.Sum256(e.Value)
			item := storedInventoryItem{
				SourceRevision: uint64(kr.Rev), SourceHash: sum[:],
				Kind: p.kind, SourceKey: kr.Key,
			}
			if p.kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER) {
				item.Volume = kr.Key[len(prefix+"volumes/"):]
			}
			if p.kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK) {
				item.Volume = volumeFromChunkKey(kr.Key)
			}
			if !addItem(item) {
				stopped = true
				break
			}
			j.InventoryCursor = kr.Key
		}
		if stopped {
			break
		}
		if page.Done {
			phase++
			after = ""
			j.InventoryCursor = ""
			j.InventoryPhase = phase
		} else {
			break
		}
	}
	complete := phase >= len(inventoryPrefixes)
	if complete {
		j.State = enrollStateEnrolling
		j.InventoryCursor = ""
		j.LegacySourceKey, j.LegacySourceHash, j.LegacySourceRev = "", "", 0
	}
	cmps := []kv.Cmp{{Key: identityModeKey(), Rev: modeRev}, {Key: enrollmentKey(op), Rev: jrev}}
	ops := []kv.Op{}
	for i, item := range pending {
		n := j.InventoryCount + uint64(i)
		ib, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		if len(ib) > projectionItemMaxBytes {
			return nil, status.Error(codes.ResourceExhausted, "inventory item")
		}
		cmps = append(cmps, kv.Cmp{Key: inventoryItemKey(op, n), Rev: 0})
		ops = append(ops, kv.Op{Key: inventoryItemKey(op, n), Value: ib})
		j.InventoryDigest = chainDigest(j.InventoryDigest, item.Kind, string(item.Key), item.SourceRevision, item.SourceHash)
		out.Items = append(out.Items, inventoryPB(item))
	}
	j.InventoryCount += uint64(len(pending))
	jb, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	ops = append(ops, kv.Op{Key: enrollmentKey(op), Value: jb})
	if len(cmps) > 18 || len(ops) > 17 {
		return nil, status.Error(codes.ResourceExhausted, "inventory page exceeds 18 compares or 17 writes")
	}
	rev, applied, err := s.kv.TxnRev(ctx, cmps, ops)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "inventory conflict")
	}
	out.Complete = complete
	if !complete {
		out.NextCursor = []byte(j.InventoryCursor)
	}
	out.Status = jobStatus(j)
	out.Revision = uint64(rev)
	return out, nil
}

func errorsIsOversized(err error) bool {
	return errors.Is(err, kv.ErrOversized)
}

func (s *Service) appendLegacyProjections(ctx context.Context, j *enrollmentJob, sourceKey, field string, next uint32, limit int, addItem func(storedInventoryItem) bool) error {
	if limit < 1 {
		j.InventoryCursor = projectionCursor(sourceKey, field, next)
		return nil
	}
	if limit > projectionPageMaxEntries {
		limit = projectionPageMaxEntries
	}
	src, hash, err := s.readLegacySource(ctx, sourceKey)
	if err != nil {
		return errStatus(err)
	}
	if j.LegacySourceKey == sourceKey {
		if uint64(src.Rev) != j.LegacySourceRev || hex.EncodeToString(hash) != j.LegacySourceHash {
			return status.Error(codes.Aborted, "legacy tombstone source changed")
		}
	} else {
		j.LegacySourceKey = sourceKey
		j.LegacySourceRev = uint64(src.Rev)
		j.LegacySourceHash = hex.EncodeToString(hash)
	}
	emitted := 0
	resumeField, resumeOrd := field, next
	nextField, nextOrd, done, err := streamLegacyTombstone(src.Value, field, next, limit, func(ent legacyProjEntry) error {
		item := storedInventoryItem{
			SourceRevision: uint64(src.Rev), SourceHash: hash,
			Kind:      uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION),
			SourceKey: sourceKey, Volume: volumeFromTombstoneKey(sourceKey),
			Field: ent.Field, Ordinal: ent.Ordinal, EntryNode: ent.Node, Confirmed: ent.Confirmed,
		}
		if ent.Node != "" {
			item.LegacyNodes = []string{ent.Node}
		}
		if !addItem(item) {
			return errPageFull
		}
		emitted++
		resumeField, resumeOrd = ent.Field, ent.Ordinal+1
		return nil
	})
	if err == errPageFull {
		j.InventoryCursor = projectionCursor(sourceKey, resumeField, resumeOrd)
		return nil
	}
	if err != nil {
		return errStatus(err)
	}
	if !done {
		j.InventoryCursor = projectionCursor(sourceKey, nextField, nextOrd)
		return nil
	}
	j.InventoryCursor = sourceKey
	j.LegacySourceKey, j.LegacySourceHash, j.LegacySourceRev = "", "", 0
	_ = emitted
	return nil
}

var errPageFull = fmt.Errorf("inventory page full")

func (s *Service) EnrollStores(ctx context.Context, r *metav1.EnrollStoresRequest) (*metav1.EnrollStoresResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	batch, err := operationHex(r.GetBatchId())
	if err != nil {
		return nil, errStatus(err)
	}
	if len(r.GetBindings()) < 1 || len(r.GetBindings()) > 16 {
		return nil, errStatus(fmt.Errorf("%w: enrollment batch", domain.ErrInvalid))
	}
	_, modeRev, err := s.requireEnrolling(ctx, op)
	if err != nil {
		return nil, err
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	payload, _ := proto.Marshal(r)
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	if j.LastBatchID == batch {
		if j.LastBatchHash != hash {
			return nil, status.Error(codes.AlreadyExists, "batch payload changed")
		}
		return &metav1.EnrollStoresResponse{Status: jobStatus(j), Revision: uint64(jrev)}, nil
	}
	if j.State != enrollStateEnrolling || uint64(jrev) != r.GetExpectedRevision() || r.GetInventoryGeneration() != j.InventoryGeneration {
		return nil, status.Error(codes.Aborted, "enrollment revision or phase")
	}
	base := newTxnPlan()
	if err := base.compare(identityModeKey(), modeRev); err != nil {
		return nil, err
	}
	if err := base.compare(enrollmentKey(op), jrev); err != nil {
		return nil, err
	}
	accepted := 0
	plan := base
	nextJob := j
	for i, b := range r.GetBindings() {
		item, err := s.readInventoryItem(ctx, op, j.EnrollCursor+uint64(i))
		if err != nil {
			return nil, err
		}
		if string(b.GetItem().GetKey()) != string(item.Key) {
			return nil, status.Error(codes.FailedPrecondition, "binding is not the next inventory item")
		}
		if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) && accepted > 0 {
			break
		}
		trial := plan.clone()
		res, err := s.planConvertItem(ctx, op, item, b, item.SourceRevision, item.SourceHash, 0, false, trial, j.EnrollCursor+uint64(i))
		if err != nil {
			if accepted == 0 {
				return nil, err
			}
			break
		}
		alone := newTxnPlan()
		_ = alone.compare(identityModeKey(), modeRev)
		_ = alone.compare(enrollmentKey(op), jrev)
		if _, err := s.planConvertItem(ctx, op, item, b, item.SourceRevision, item.SourceHash, 0, false, alone, j.EnrollCursor+uint64(i)); err != nil {
			if accepted == 0 {
				return nil, err
			}
			break
		}
		alone.put(enrollmentKey(op), []byte("{}"))
		if !alone.fits() {
			return nil, status.Error(codes.ResourceExhausted, "enrollment item exceeds 120 compares or 120 writes")
		}
		trialJob := nextJob
		if res.quarantine {
			trialJob.QuarantinedCount++
		} else {
			trialJob.ConvertedCount++
		}
		trialJob.EnrollCursor++
		trialJob.LastBatchID = batch
		trialJob.LastBatchHash = hash
		jb, err := json.Marshal(trialJob)
		if err != nil {
			return nil, err
		}
		trial.put(enrollmentKey(op), jb)
		if !trial.fits() {
			if accepted == 0 {
				return nil, status.Error(codes.ResourceExhausted, "enrollment item exceeds 120 compares or 120 writes")
			}
			break
		}
		plan = trial
		nextJob = trialJob
		accepted++
		if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) {
			break
		}
	}
	if accepted == 0 {
		return nil, status.Error(codes.FailedPrecondition, "enrollment batch accepted no items")
	}
	if err := kv.CheckTxnBudget(plan.cmps, plan.ops, kv.IdentityTxnMaxBytes); err != nil {
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	}
	rev, applied, err := s.kv.TxnRev(ctx, plan.cmps, plan.ops)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "enroll conflict")
	}
	return &metav1.EnrollStoresResponse{Status: jobStatus(nextJob), Revision: uint64(rev)}, nil
}

func (s *Service) readInventoryItem(ctx context.Context, op string, n uint64) (storedInventoryItem, error) {
	e, ok, err := s.kv.GetBounded(ctx, inventoryItemKey(op, n), 16<<10)
	if err != nil {
		return storedInventoryItem{}, err
	}
	if !ok {
		return storedInventoryItem{}, status.Error(codes.FailedPrecondition, "inventory item missing")
	}
	var item storedInventoryItem
	if err := json.Unmarshal(e.Value, &item); err != nil {
		return storedInventoryItem{}, status.Error(codes.DataLoss, "inventory item")
	}
	return item, nil
}

func mapLegacyRef(node string, refs []domain.ReplicaRef) (domain.ReplicaRef, error) {
	for _, r := range refs {
		if r.Node == node {
			return r, nil
		}
	}
	return domain.ReplicaRef{}, fmt.Errorf("%w: binding missing ref for %s", domain.ErrInvalid, node)
}

func canonicalLegacyID() (string, error) {
	var lid [16]byte
	if _, err := rand.Read(lid[:]); err != nil {
		return "", err
	}
	lid[6] = (lid[6] & 0x0f) | 0x40
	lid[8] = (lid[8] & 0x3f) | 0x80
	h := hex.EncodeToString(lid[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

func (s *Service) GetEnrollmentItem(ctx context.Context, r *metav1.GetEnrollmentItemRequest) (*metav1.GetEnrollmentItemResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	itemKey := string(r.GetItemKey())
	if len(itemKey) == 0 || len(itemKey) > 512 || !strings.HasPrefix(itemKey, prefix+"store-inventory/"+op+"/") {
		return nil, status.Error(codes.NotFound, "inventory item")
	}
	eItem, okItem, err := s.kv.GetBounded(ctx, itemKey, projectionItemMaxBytes)
	if err != nil {
		return nil, errStatus(err)
	}
	if !okItem {
		return nil, status.Error(codes.NotFound, "inventory item")
	}
	var found storedInventoryItem
	if err := json.Unmarshal(eItem.Value, &found); err != nil {
		return nil, status.Error(codes.DataLoss, "inventory item")
	}
	_ = j
	var sum [32]byte
	rev := int64(0)
	if found.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) && found.Quarantine == "" {
		src, hash, err := s.readLegacySource(ctx, found.SourceKey)
		if err != nil {
			return nil, errStatus(err)
		}
		copy(sum[:], hash)
		rev = src.Rev
	} else {
		e, ok, err := s.kv.GetBounded(ctx, found.SourceKey, sourceBound(found.Kind))
		if err != nil && !errorsIsOversized(err) {
			return nil, errStatus(err)
		}
		if ok {
			sum = sha256.Sum256(e.Value)
			rev = e.Rev
		}
	}
	ce, cok, err := s.kv.GetBounded(ctx, conversionKey(op, itemHashOf(found)), maxConversionRecordBytes)
	if err != nil {
		return nil, errStatus(err)
	}
	crev := int64(0)
	var binding *metav1.EnrollmentBinding
	if cok {
		crev = ce.Rev
		var conv conversionRecord
		if err := json.Unmarshal(ce.Value, &conv); err != nil {
			return nil, status.Error(codes.DataLoss, "conversion record")
		}
		binding = conv.Binding
	}
	found.Converted = cok
	return &metav1.GetEnrollmentItemResponse{
		Item:            inventoryPB(found),
		Binding:         binding,
		CurrentRevision: uint64(rev), CurrentHash: sum[:], ConversionRevision: uint64(crev), JobRevision: uint64(jrev),
	}, nil
}

type correctionReceipt struct {
	Correction       string `json:"correction"`
	PayloadHash      string `json:"payload_hash"`
	OriginalHash     string `json:"original_hash"`
	CurrentHash      string `json:"current_hash"`
	NewHash          string `json:"new_hash"`
	Resolution       string `json:"resolution"`
	Evidence         string `json:"evidence"`
	ConvertedCount   uint64 `json:"converted_count"`
	QuarantinedCount uint64 `json:"quarantined_count"`
}

func (s *Service) CorrectStoreEnrollment(ctx context.Context, r *metav1.CorrectStoreEnrollmentRequest) (*metav1.CorrectStoreEnrollmentResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	corr, err := operationHex(r.GetCorrection())
	if err != nil {
		return nil, errStatus(err)
	}
	payload, _ := proto.Marshal(r)
	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	if existing, ok, err := s.kv.GetBounded(ctx, correctionKey(op, corr), 2048); err != nil {
		return nil, errStatus(err)
	} else if ok {
		var rec correctionReceipt
		if err := json.Unmarshal(existing.Value, &rec); err != nil {
			return nil, status.Error(codes.DataLoss, "correction receipt")
		}
		if rec.PayloadHash != payloadHash {
			return nil, status.Error(codes.AlreadyExists, "correction payload changed")
		}
		curHash, _ := hex.DecodeString(rec.NewHash)
		return &metav1.CorrectStoreEnrollmentResponse{Status: jobStatus(j), Revision: uint64(jrev), CurrentHash: curHash}, nil
	}
	_, modeRev, err := s.requireEnrolling(ctx, op)
	if err != nil {
		return nil, err
	}
	if j.State != enrollStateEnrolling {
		return nil, status.Error(codes.FailedPrecondition, "correction phase")
	}
	if uint64(jrev) != r.GetExpectedRevision() || r.GetInventoryGeneration() != j.InventoryGeneration {
		return nil, status.Error(codes.Aborted, "enrollment revision")
	}
	itemKey := string(r.GetItem().GetKey())
	if !strings.HasPrefix(itemKey, prefix+"store-inventory/"+op+"/") {
		return nil, status.Error(codes.NotFound, "inventory item")
	}
	eItem, okItem, err := s.kv.GetBounded(ctx, itemKey, projectionItemMaxBytes)
	if err != nil {
		return nil, errStatus(err)
	}
	if !okItem {
		return nil, status.Error(codes.NotFound, "inventory item")
	}
	var item storedInventoryItem
	if err := json.Unmarshal(eItem.Value, &item); err != nil {
		return nil, status.Error(codes.DataLoss, "inventory item")
	}
	if item.SourceRevision != r.GetItem().GetSourceRevision() || string(item.SourceHash) != string(r.GetItem().GetSourceHash()) {
		return nil, status.Error(codes.Aborted, "frozen inventory identity")
	}
	ce, convOK, err := s.kv.GetBounded(ctx, conversionKey(op, itemHashOf(item)), maxConversionRecordBytes)
	if err != nil {
		return nil, errStatus(err)
	}
	if !convOK {
		return nil, status.Error(codes.FailedPrecondition, "item is not yet converted")
	}
	if uint64(ce.Rev) != r.GetExpectedConversionRevision() {
		return nil, status.Error(codes.Aborted, "conversion revision")
	}
	var prev conversionRecord
	if err := json.Unmarshal(ce.Value, &prev); err != nil {
		return nil, status.Error(codes.DataLoss, "conversion record")
	}
	var curHash []byte
	var curRev uint64
	if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) && item.Quarantine == "" {
		src, hash, err := s.readLegacySource(ctx, item.SourceKey)
		if err != nil {
			// After publication the source is a schema3 root.
			e, ok, gerr := s.kv.GetBounded(ctx, item.SourceKey, domain.MaxTombstoneRootBytes)
			if gerr != nil || !ok {
				return nil, errStatus(err)
			}
			sum := sha256.Sum256(e.Value)
			curHash, curRev = sum[:], uint64(e.Rev)
		} else {
			curHash, curRev = hash, uint64(src.Rev)
			if isSchema3Tombstone(src.Value) {
				sum := sha256.Sum256(src.Value)
				curHash = sum[:]
			}
		}
	} else {
		cur, cok, err := s.kv.GetBounded(ctx, item.SourceKey, sourceBound(item.Kind))
		if err != nil {
			return nil, errStatus(err)
		}
		if !cok {
			return nil, status.Error(codes.Aborted, "current record missing")
		}
		sum := sha256.Sum256(cur.Value)
		curHash, curRev = sum[:], uint64(cur.Rev)
	}
	if curRev != r.GetExpectedCurrentRevision() || string(curHash) != string(r.GetExpectedCurrentHash()) {
		return nil, status.Error(codes.Aborted, "current record revision or hash")
	}
	plan := newTxnPlan()
	if err := plan.compare(identityModeKey(), modeRev); err != nil {
		return nil, err
	}
	if err := plan.compare(enrollmentKey(op), jrev); err != nil {
		return nil, err
	}
	if err := plan.compare(correctionKey(op, corr), 0); err != nil {
		return nil, err
	}
	res, err := s.planConvertItem(ctx, op, item, r.GetBinding(), curRev, curHash, ce.Rev, prev.Resolution == "QUARANTINED", plan, inventoryIndexOf(itemKey))
	if err != nil {
		return nil, err
	}
	if prev.Resolution == "EXACT" && res.quarantine {
		if j.ConvertedCount > 0 {
			j.ConvertedCount--
		}
		j.QuarantinedCount++
	} else if prev.Resolution == "QUARANTINED" && !res.quarantine {
		if j.QuarantinedCount > 0 {
			j.QuarantinedCount--
		}
		j.ConvertedCount++
	}
	j.VerificationGeneration++
	j.VerifyCursor, j.VerifyDigest = "", ""
	j.VerifyPhase = 0
	j.State = enrollStateEnrolling
	j.LastFailure = itemKey
	newSum := sha256.Sum256(res.current)
	jb, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	plan.put(enrollmentKey(op), jb)
	receipt := correctionReceipt{
		Correction: corr, PayloadHash: payloadHash,
		OriginalHash: hex.EncodeToString(item.SourceHash), CurrentHash: hex.EncodeToString(curHash),
		NewHash: hex.EncodeToString(newSum[:]), Resolution: res.resolution,
		Evidence:       hex.EncodeToString(r.GetBinding().GetEvidenceDigest()),
		ConvertedCount: j.ConvertedCount, QuarantinedCount: j.QuarantinedCount,
	}
	rb, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	if len(rb) > 2048 {
		return nil, status.Error(codes.ResourceExhausted, "correction receipt")
	}
	plan.put(correctionKey(op, corr), rb)
	if !plan.fits() {
		return nil, status.Error(codes.ResourceExhausted, "correction exceeds 120 compares or 120 writes")
	}
	if err := kv.CheckTxnBudget(plan.cmps, plan.ops, kv.IdentityTxnMaxBytes); err != nil {
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	}
	rev, applied, err := s.kv.TxnRev(ctx, plan.cmps, plan.ops)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "correction conflict")
	}
	return &metav1.CorrectStoreEnrollmentResponse{Status: jobStatus(j), Revision: uint64(rev), CurrentHash: newSum[:]}, nil
}

func inventoryIndexOf(itemKey string) uint64 {
	i := strings.LastIndex(itemKey, "/")
	if i < 0 {
		return 0
	}
	var n uint64
	_, _ = fmt.Sscanf(itemKey[i+1:], "%d", &n)
	return n
}

func (s *Service) VerifyStoreEnrollment(ctx context.Context, r *metav1.VerifyStoreEnrollmentRequest) (*metav1.VerifyStoreEnrollmentResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	if uint64(jrev) != r.GetExpectedRevision() {
		return nil, status.Error(codes.Aborted, "enrollment revision")
	}
	if j.EnrollCursor != j.InventoryCount {
		return nil, status.Error(codes.FailedPrecondition, "enrollment incomplete")
	}
	if j.State == enrollStateReady {
		return &metav1.VerifyStoreEnrollmentResponse{Complete: true, Status: jobStatus(j), Revision: uint64(jrev)}, nil
	}
	j.State = enrollStateVerifying
	limit := r.GetLimit()
	if limit == 0 {
		limit = 16
	}
	if limit < 1 || limit > 16 {
		return nil, errStatus(fmt.Errorf("%w: verify limit", domain.ErrInvalid))
	}
	if len(r.GetCursor()) > 0 && string(r.GetCursor()) != j.VerifyCursor {
		return nil, status.Error(codes.Aborted, "verify cursor")
	}
	after := j.VerifyCursor
	if j.VerifyDigest == "" {
		seed := sha256.Sum256(append([]byte("FLSTORE-VERIFY-1"), mustHex(op)...))
		j.VerifyDigest = hex.EncodeToString(seed[:])
	}
	complete := true
	seen := uint32(0)
	fail := func(key, reason string) {
		j.State = enrollStateEnrolling
		j.LastFailure = key + ": " + reason
		j.VerifyCursor, j.VerifyDigest = "", ""
		j.VerifyPhase = 0
		j.VerifyChargeVolume, j.VerifyChargeOp = "", ""
		j.VerifyChargeRefs, j.VerifyChargePending = 0, 0
		j.VerificationGeneration++
		complete = false
	}
	for j.VerifyPhase < len(verifyPrefixes) && seen < limit {
		p := verifyPrefixes[j.VerifyPhase]
		page, err := s.kv.ScanKeys(ctx, p.prefix, after, int(limit-seen))
		if err != nil {
			return nil, errStatus(err)
		}
		for _, kr := range page.Entries {
			seen++
			bound := verifyBound(p.kind, p.prefix)
			e, ok, err := s.kv.GetBounded(ctx, kr.Key, bound)
			if err != nil {
				if errorsIsOversized(err) {
					fail(kr.Key, "runtime record exceeds bound")
					goto done
				}
				return nil, errStatus(err)
			}
			if !ok {
				continue
			}
			if err := s.verifyRuntimeKey(ctx, op, &j, p.prefix, kr.Key, e.Value); err != nil {
				fail(kr.Key, err.Error())
				goto done
			}
			sum := sha256.Sum256(e.Value)
			j.VerifyDigest = chainDigest(j.VerifyDigest, p.kind, kr.Key, uint64(kr.Rev), sum[:])
			j.VerifyCursor = kr.Key
		}
		if !page.Done {
			complete = false
			break
		}
		if p.prefix == prefix+"tombstone-refs/" {
			if err := s.closeVerifyCharges(ctx, &j); err != nil {
				fail(j.VerifyChargeVolume, err.Error())
				goto done
			}
		}
		j.VerifyPhase++
		j.VerifyCursor = ""
		after = ""
		if seen >= limit {
			complete = j.VerifyPhase >= len(verifyPrefixes)
			break
		}
	}
	if j.VerifyPhase < len(verifyPrefixes) {
		complete = false
	}
done:
	if complete && j.State != enrollStateEnrolling {
		if err := s.closeVerifyCharges(ctx, &j); err != nil {
			fail(j.VerifyChargeVolume, err.Error())
		} else if j.ConvertedCount+j.QuarantinedCount != j.InventoryCount || j.EnrollCursor != j.InventoryCount || j.InventoryDigest == "" || j.VerifyDigest == "" {
			fail("store-enrollment/"+op, "counts or digests")
		} else {
			j.State = enrollStateReady
			j.VerifyCursor = ""
		}
	}
	if j.State == enrollStateEnrolling {
		j.VerifyChargeVolume, j.VerifyChargeOp = "", ""
		j.VerifyChargeRefs, j.VerifyChargePending = 0, 0
	}
	_, modeRev, err := s.requireEnrolling(ctx, op)
	if err != nil {
		return nil, err
	}
	jb, _ := json.Marshal(j)
	rev, applied, err := s.kv.TxnRev(ctx, []kv.Cmp{{Key: enrollmentKey(op), Rev: jrev}, {Key: identityModeKey(), Rev: modeRev}}, []kv.Op{{Key: enrollmentKey(op), Value: jb}})
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "verify conflict")
	}
	out := &metav1.VerifyStoreEnrollmentResponse{Complete: j.State == enrollStateReady, Status: jobStatus(j), Revision: uint64(rev)}
	if !out.Complete {
		out.NextCursor = []byte(j.VerifyCursor)
	}
	return out, nil
}

func (s *Service) ActivateStoreIdentity(ctx context.Context, r *metav1.ActivateStoreIdentityRequest) (*metav1.ActivateStoreIdentityResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	mode, modeRev, err := s.ensureIdentityMode(ctx)
	if err != nil {
		return nil, errStatus(err)
	}
	j, jrev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	if mode.Mode == domain.ModeActive && j.State == enrollStateActive {
		return &metav1.ActivateStoreIdentityResponse{ModeRevision: uint64(modeRev), Status: jobStatus(j)}, nil
	}
	if j.State != enrollStateReady || uint64(jrev) != r.GetExpectedRevision() || r.GetInventoryGeneration() != j.InventoryGeneration {
		return nil, status.Error(codes.FailedPrecondition, "activation requires READY")
	}
	inv, _ := hex.DecodeString(j.InventoryDigest)
	ver, _ := hex.DecodeString(j.VerifyDigest)
	bin, _ := hex.DecodeString(j.BinaryInventoryDigest)
	if string(inv) != string(r.GetInventoryDigest()) || string(ver) != string(r.GetVerifyDigest()) || string(bin) != string(r.GetBinaryInventoryDigest()) {
		return nil, status.Error(codes.FailedPrecondition, "activation digest")
	}
	next, err := domain.NextMode(mode, domain.ModeActive, nil)
	if err != nil {
		return nil, errStatus(err)
	}
	j.State = enrollStateActive
	jb, _ := json.Marshal(j)
	mb, err := domain.EncodeIdentityMode(next)
	if err != nil {
		return nil, errStatus(err)
	}
	rev, applied, err := s.kv.TxnRev(ctx,
		[]kv.Cmp{{Key: enrollmentKey(op), Rev: jrev}, {Key: identityModeKey(), Rev: modeRev}},
		[]kv.Op{{Key: enrollmentKey(op), Value: jb}, {Key: identityModeKey(), Value: mb}},
	)
	if err != nil {
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "activation conflict")
	}
	return &metav1.ActivateStoreIdentityResponse{ModeRevision: uint64(rev), Status: jobStatus(j)}, nil
}

func (s *Service) GetStoreEnrollment(ctx context.Context, r *metav1.GetStoreEnrollmentRequest) (*metav1.GetStoreEnrollmentResponse, error) {
	if err := s.refuseInsecureEnrollment(); err != nil {
		return nil, err
	}
	op, err := operationHex(r.GetOperation())
	if err != nil {
		return nil, errStatus(err)
	}
	j, rev, err := s.readJob(ctx, op)
	if err != nil {
		return nil, err
	}
	return &metav1.GetStoreEnrollmentResponse{Status: jobStatus(j), Revision: uint64(rev)}, nil
}
