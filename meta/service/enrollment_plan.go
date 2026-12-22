package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

type txnPlan struct {
	cmps  []kv.Cmp
	ops   []kv.Op
	cmpAt map[string]int
	opAt  map[string]int
}

func newTxnPlan() *txnPlan {
	return &txnPlan{cmpAt: map[string]int{}, opAt: map[string]int{}}
}

func (p *txnPlan) clone() *txnPlan {
	out := newTxnPlan()
	out.cmps = append([]kv.Cmp(nil), p.cmps...)
	out.ops = append([]kv.Op(nil), p.ops...)
	for k, i := range p.cmpAt {
		out.cmpAt[k] = i
	}
	for k, i := range p.opAt {
		out.opAt[k] = i
	}
	return out
}

func (p *txnPlan) compare(key string, rev int64) error {
	if i, ok := p.cmpAt[key]; ok {
		if p.cmps[i].Rev != rev {
			return status.Error(codes.Aborted, "coupled key revision")
		}
		return nil
	}
	p.cmpAt[key] = len(p.cmps)
	p.cmps = append(p.cmps, kv.Cmp{Key: key, Rev: rev})
	return nil
}

func (p *txnPlan) put(key string, value []byte) {
	if i, ok := p.opAt[key]; ok {
		p.ops[i] = kv.Op{Key: key, Value: value}
		return
	}
	p.opAt[key] = len(p.ops)
	p.ops = append(p.ops, kv.Op{Key: key, Value: value})
}

// planned returns the value this plan writes to key.
func (p *txnPlan) planned(key string) ([]byte, bool) {
	i, ok := p.opAt[key]
	if !ok || p.ops[i].Delete {
		return nil, false
	}
	return p.ops[i].Value, true
}

func (p *txnPlan) del(key string) {
	if i, ok := p.opAt[key]; ok {
		p.ops[i] = kv.Op{Key: key, Delete: true}
		return
	}
	p.opAt[key] = len(p.ops)
	p.ops = append(p.ops, kv.Op{Key: key, Delete: true})
}

func (p *txnPlan) fits() bool {
	return len(p.cmps) <= kv.MaxTxnOps && len(p.ops) <= kv.MaxTxnOps
}

// maxConversionRecordBytes bounds a stored conversion record, with its binding, for its writer and
// every reader.
const maxConversionRecordBytes = 8 << 10

type convertResult struct {
	resolution string
	current    []byte
	quarantine bool
	reason     string // why the conversion itself quarantined the item
}

func (s *Service) planConvertItem(ctx context.Context, op string, item storedInventoryItem, b *metav1.EnrollmentBinding, expectedRev uint64, expectedHash []byte, convRev int64, wasQuarantined bool, plan *txnPlan, itemIndex uint64) (convertResult, error) {
	if item.Quarantine != "" && b.GetKnownOriginal() {
		return convertResult{}, status.Error(codes.FailedPrecondition, item.Quarantine)
	}
	bound := sourceBound(item.Kind)
	var e kv.Entry
	var ok bool
	var err error
	if item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) {
		small, sok, serr := s.kv.GetBounded(ctx, item.SourceKey, domain.MaxTombstoneRootBytes)
		if serr == nil && sok && isSchema3Tombstone(small.Value) {
			e, ok = small, true
			sum := sha256.Sum256(small.Value)
			if expectedRev != 0 && uint64(small.Rev) != expectedRev {
				return convertResult{}, status.Error(codes.Aborted, "inventory source changed")
			}
			if len(expectedHash) == 32 && string(sum[:]) != string(expectedHash) && string(item.SourceHash) != string(expectedHash) {
				// Correction supplies the current published hash; initial enroll supplies the frozen source hash.
				if convRev == 0 {
					return convertResult{}, status.Error(codes.Aborted, "inventory source hash")
				}
			}
		} else {
			var hash []byte
			e, hash, err = s.readLegacySource(ctx, item.SourceKey)
			if err != nil {
				if item.Quarantine != "" {
					ok = true
				} else {
					return convertResult{}, errStatus(err)
				}
			} else {
				ok = true
				if string(hash) != string(item.SourceHash) {
					return convertResult{}, status.Error(codes.Aborted, "inventory source hash")
				}
			}
		}
	} else {
		e, ok, err = s.kv.GetBounded(ctx, item.SourceKey, bound)
		if err != nil {
			return convertResult{}, errStatus(err)
		}
	}
	lifetime := item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE) && strings.HasPrefix(item.SourceKey, prefix+"store-lifetime/")
	if lifetime && ok && uint64(e.Rev) != expectedRev {
		// The node's own item, enrolled earlier, writes this record from the store it observed.
		if err := s.checkConvertedLifetime(ctx, op, item, e); err != nil {
			return convertResult{}, err
		}
	} else if item.Kind != uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION) {
		if item.Quarantine == "" {
			if !ok || uint64(e.Rev) != expectedRev {
				return convertResult{}, status.Error(codes.Aborted, "inventory source changed")
			}
			sum := sha256.Sum256(e.Value)
			if string(sum[:]) != string(expectedHash) {
				return convertResult{}, status.Error(codes.Aborted, "inventory source hash")
			}
		} else if ok && uint64(e.Rev) != expectedRev && expectedRev != 0 {
			return convertResult{}, status.Error(codes.Aborted, "inventory source changed")
		}
	} else if item.Quarantine == "" && ok && !isSchema3Tombstone(e.Value) {
		if uint64(e.Rev) != item.SourceRevision {
			return convertResult{}, status.Error(codes.Aborted, "inventory source changed")
		}
	}
	if ok {
		if err := plan.compare(item.SourceKey, e.Rev); err != nil {
			return convertResult{}, err
		}
	}
	res := convertResult{resolution: "EXACT", current: e.Value}
	if !b.GetKnownOriginal() || item.Quarantine != "" {
		if b.GetQuarantineReason() == "" && item.Quarantine == "" {
			return convertResult{}, errStatus(fmt.Errorf("%w: quarantine reason", domain.ErrInvalid))
		}
		res.resolution = "QUARANTINED"
		res.quarantine = true
	}
	switch item.Kind {
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_NODE):
		if lifetime {
			if err := plan.compare(item.SourceKey, e.Rev); err != nil {
				return convertResult{}, err
			}
			break
		}
		if err := s.planNode(ctx, op, item, b, e, res.quarantine, plan); err != nil {
			return convertResult{}, err
		}
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER):
		cur, unavailable, err := s.planHeader(ctx, item, b, e, res.quarantine, wasQuarantined, plan)
		if err != nil {
			return convertResult{}, err
		}
		res.current = cur
		if unavailable != "" {
			res.resolution, res.quarantine, res.reason = "QUARANTINED", true, unavailable
		}
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK), uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN):
		cur, err := s.planChunk(ctx, item, b, e, res.quarantine, wasQuarantined, plan)
		if err != nil {
			return convertResult{}, err
		}
		res.current = cur
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE):
		cur, err := s.planSchema3Tombstone(item, e, res.quarantine, plan)
		if err != nil {
			return convertResult{}, err
		}
		res.current = cur
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE_REF):
		if err := plan.compare(item.SourceKey, e.Rev); err != nil {
			return convertResult{}, err
		}
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION):
		cur, err := s.planLegacyProjection(ctx, op, item, b, e, res.quarantine, plan, itemIndex)
		if err != nil {
			return convertResult{}, err
		}
		res.current = cur
	}
	curHash := sha256.Sum256(res.current)
	conv := conversionRecord{
		OriginalHash: hex.EncodeToString(item.SourceHash),
		CurrentHash:  hex.EncodeToString(curHash[:]),
		Resolution:   res.resolution,
		Evidence:     hex.EncodeToString(b.GetEvidenceDigest()),
		Binding:      b,
	}
	if h, err := domain.DecodeIdentityHeader(res.current); err == nil && h.LegacyIncarnation != "" {
		conv.LegacyIncarnation = h.LegacyIncarnation
	}
	if root, err := domain.DecodeTombstoneRoot(res.current); err == nil && root.LegacyIncarnation != "" {
		conv.LegacyIncarnation = root.LegacyIncarnation
	}
	cb, err := json.Marshal(conv)
	if err != nil {
		return convertResult{}, err
	}
	if len(cb) > maxConversionRecordBytes {
		return convertResult{}, status.Error(codes.ResourceExhausted, "conversion record")
	}
	ck := conversionKey(op, itemHashOf(item))
	if err := plan.compare(ck, convRev); err != nil {
		return convertResult{}, err
	}
	plan.put(ck, cb)
	if res.quarantine {
		reason := b.GetQuarantineReason()
		if reason == "" {
			reason = item.Quarantine
		}
		if reason == "" {
			reason = res.reason
		}
		qb, _ := json.Marshal(map[string]any{
			"source_key": item.SourceKey, "source_hash": hex.EncodeToString(item.SourceHash),
			"source_revision": item.SourceRevision, "reason": reason, "resolution": "QUARANTINED",
		})
		if len(qb) > 2048 {
			return convertResult{}, status.Error(codes.ResourceExhausted, "quarantine record")
		}
		qk := quarantineKey(op, itemHashOf(item))
		qe, qok, qerr := s.kv.GetBounded(ctx, qk, 2048)
		if qerr != nil {
			return convertResult{}, errStatus(qerr)
		}
		qrev := int64(0)
		if qok {
			qrev = qe.Rev
		}
		if err := plan.compare(qk, qrev); err != nil {
			return convertResult{}, err
		}
		plan.put(qk, qb)
		if len(e.Value) > 0 && correctsFromOriginal(item.Kind) {
			// Written once: the record itself is rewritten as quarantined, so a later correction
			// has only this copy of the source.
			sk := quarantineSrcKey(op, itemHashOf(item))
			se, sok, serr := s.kv.GetBounded(ctx, sk, sourceBound(item.Kind))
			if serr != nil {
				return convertResult{}, errStatus(serr)
			}
			if err := plan.compare(sk, se.Rev); err != nil {
				return convertResult{}, err
			}
			if !sok {
				plan.put(sk, e.Value)
			}
		}
	}
	return res, nil
}

// correctsFromOriginal reports whether correcting a quarantined item of this kind rebuilds it
// from its saved source.
func correctsFromOriginal(kind uint32) bool {
	switch kind {
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER),
		uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK),
		uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN):
		return true
	}
	return false
}

// checkConvertedLifetime accepts a store-lifetime record that changed since the inventory only
// when it names the store this operation observed on the node.
func (s *Service) checkConvertedLifetime(ctx context.Context, op string, item storedInventoryItem, e kv.Entry) error {
	life, err := domain.DecodeStoreLifetime(e.Value)
	if err != nil {
		return status.Error(codes.DataLoss, "store lifetime")
	}
	node := strings.TrimPrefix(item.SourceKey, prefix+"store-lifetime/")
	oe, ok, err := s.kv.GetBounded(ctx, observationKey(op, node), 1024)
	if err != nil {
		return errStatus(err)
	}
	var o enrollmentObservation
	if !ok || json.Unmarshal(oe.Value, &o) != nil || life.LastUUID == nil || *life.LastUUID != o.UUID {
		return status.Error(codes.Aborted, "inventory source changed")
	}
	return nil
}

func (s *Service) quarantineOriginal(ctx context.Context, item storedInventoryItem) ([]byte, error) {
	e, ok, err := s.kv.GetBounded(ctx, quarantineSrcKey(itemKeyOp(item), itemHashOf(item)), sourceBound(item.Kind))
	if err != nil {
		return nil, errStatus(err)
	}
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "quarantined item has no original source")
	}
	return e.Value, nil
}

func itemKeyOp(item storedInventoryItem) string {
	// store-inventory/<op>/<n>
	rest := strings.TrimPrefix(string(item.Key), prefix+"store-inventory/")
	op, _, _ := strings.Cut(rest, "/")
	return op
}

// countQuarantinedChunk records in the volume's header that one more of its chunks is quarantined,
// or one fewer: the volume is unavailable while any is. The header must be converted first, so
// this never rewrites a legacy header or drops its fence holders.
func (s *Service) countQuarantinedChunk(ctx context.Context, vol string, more bool, plan *txnPlan) error {
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(vol), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return errStatus(err)
	}
	if !ok {
		return nil
	}
	raw := e.Value
	if b, ok := plan.planned(volumeKey(vol)); ok {
		raw = b
	}
	h, identity, err := decodeStoredHeader(vol, raw)
	if err != nil {
		return err
	}
	if !identity {
		return status.Error(codes.FailedPrecondition, "the volume's header is not converted yet")
	}
	if more {
		h.QuarantinedChunks++
	} else {
		if h.QuarantinedChunks == 0 {
			return status.Error(codes.DataLoss, "quarantined chunk count")
		}
		h.QuarantinedChunks--
	}
	h.IdentityState = ""
	if h.Quarantine != "" || h.QuarantinedChunks > 0 {
		h.IdentityState = domain.IdentityStateQuarantined
	}
	hb, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		return err
	}
	if err := plan.compare(volumeKey(vol), e.Rev); err != nil {
		return err
	}
	plan.put(volumeKey(vol), hb)
	return nil
}

func (s *Service) planNode(ctx context.Context, op string, item storedInventoryItem, b *metav1.EnrollmentBinding, e kv.Entry, quarantine bool, plan *txnPlan) error {
	node := item.SourceKey[len(prefix+"nodes/"):]
	if quarantine {
		return nil
	}
	obs, ook, err := s.kv.GetBounded(ctx, observationKey(op, node), 1024)
	if err != nil {
		return errStatus(err)
	}
	if !ook {
		return status.Error(codes.FailedPrecondition, "missing store observation")
	}
	var o enrollmentObservation
	if err := json.Unmarshal(obs.Value, &o); err != nil {
		return status.Error(codes.DataLoss, "observation")
	}
	if len(b.GetObservations()) > 0 && string(b.GetObservations()[0]) != o.ObservationDigest {
		// observation digest is hex in storage; binding carries raw 32-byte digests.
		want, err := digest32(b.GetObservations()[0])
		if err != nil || want != o.ObservationDigest {
			return status.Error(codes.FailedPrecondition, "observation digest")
		}
	}
	life, lifeRev, lok, err := s.readLifetime(ctx, node)
	if err != nil {
		return err
	}
	var prev *domain.StoreLifetime
	if lok {
		prev = &life
	}
	next, _, err := domain.NextLifetime(prev, o.UUID, true)
	if err != nil {
		return errStatus(err)
	}
	lb, err := domain.EncodeStoreLifetime(next)
	if err != nil {
		return err
	}
	if err := plan.compare(observationKey(op, node), obs.Rev); err != nil {
		return err
	}
	if err := plan.compare(storeLifetimeKey(node), lifeRev); err != nil {
		return err
	}
	plan.put(storeLifetimeKey(node), lb)
	_ = e
	return nil
}

// planHeader converts a volume header. The second result says why the conversion itself made the
// volume unavailable, if it did.
func (s *Service) planHeader(ctx context.Context, item storedInventoryItem, b *metav1.EnrollmentBinding, e kv.Entry, quarantine, wasQuarantined bool, plan *txnPlan) ([]byte, string, error) {
	h, identity, err := decodeStoredHeader(item.SourceKey[len(prefix+"volumes/"):], e.Value)
	if err != nil {
		return nil, "", err
	}
	var legacy struct {
		Fenced []string `json:"fenced"`
	}
	src := e.Value
	// A header is unavailable by its own binding (wasQuarantined) or only by its chunks' count,
	// which this item's correction neither sets nor clears.
	chunks, lid := h.QuarantinedChunks, h.LegacyIncarnation
	if wasQuarantined && !quarantine {
		if src, err = s.quarantineOriginal(ctx, item); err != nil {
			return nil, "", err
		}
		if h, identity, err = decodeStoredHeader(item.SourceKey[len(prefix+"volumes/"):], src); err != nil {
			return nil, "", err
		}
		if h.LegacyIncarnation == "" && h.FirstEpoch == 0 {
			h.LegacyIncarnation = lid
		}
		h.Quarantine = ""
	}
	_ = json.Unmarshal(src, &legacy)
	if identity && !quarantine && !wasQuarantined && (h.IdentityState != domain.IdentityStateQuarantined || chunks > 0) {
		g, grev, gok, err := s.readGate(ctx, h.ID)
		if err != nil {
			return nil, "", err
		}
		if !gok {
			gb, err := domain.EncodeReplicaGate(domain.InitialGate())
			if err != nil {
				return nil, "", err
			}
			if err := plan.compare(replicaGateKey(h.ID), 0); err != nil {
				return nil, "", err
			}
			plan.put(replicaGateKey(h.ID), gb)
		} else {
			if err := plan.compare(replicaGateKey(h.ID), grev); err != nil {
				return nil, "", err
			}
			_ = g
		}
		return e.Value, "", nil
	}
	h.IdentitySchema = domain.IdentitySchema
	unavailable := ""
	if h.ID == "" {
		h.ID = item.SourceKey[len(prefix+"volumes/"):]
	}
	if quarantine {
		h.IdentityState = domain.IdentityStateQuarantined
	} else {
		if h.FirstEpoch == 0 && h.LegacyIncarnation == "" {
			lid, err := canonicalLegacyID()
			if err != nil {
				return nil, "", err
			}
			h.LegacyIncarnation = lid
		}
		h.IdentityState = ""
		if len(legacy.Fenced) > domain.MaxFenceHolders {
			unavailable = "too many fence holders"
		} else if len(legacy.Fenced) > 0 {
			refs, err := refsFromPB(b.GetRefs())
			if err != nil {
				return nil, "", errStatus(err)
			}
			if len(refs) != len(legacy.Fenced) {
				return nil, "", errStatus(fmt.Errorf("%w: binding refs must match stored fence holders", domain.ErrInvalid))
			}
			for i, node := range legacy.Fenced {
				if refs[i].Node != node {
					return nil, "", errStatus(fmt.Errorf("%w: binding ref order", domain.ErrInvalid))
				}
				life, lifeRev, lok, err := s.readLifetime(ctx, node)
				if err != nil {
					return nil, "", err
				}
				if !lok || life.LastUUID == nil || *life.LastUUID != refs[i].DeviceUUID {
					return nil, "", status.Error(codes.FailedPrecondition, "fence holder lifetime")
				}
				if err := plan.compare(storeLifetimeKey(node), lifeRev); err != nil {
					return nil, "", err
				}
			}
			h.FencedRefs = domain.SortRefs(refs)
		}
		if _, err := domain.AdmitIdentity(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR); err != nil {
			if _, err2 := domain.AdmitPagedLegacy(h.SizeBytes, h.ChunkBytes, h.Replicas, h.MinISR); err2 != nil {
				unavailable = "unsupported geometry"
			} else {
				h.PagedLegacy = true
			}
		}
	}
	h.QuarantinedChunks = chunks
	if quarantine || unavailable != "" {
		h.Quarantine = itemHashOf(item)
	}
	if h.Quarantine != "" || chunks > 0 {
		h.IdentityState = domain.IdentityStateQuarantined
	}
	hb, err := domain.EncodeIdentityHeader(h)
	if err != nil {
		if quarantine || h.IdentityState == domain.IdentityStateQuarantined {
			hb, err = json.Marshal(h)
		}
		if err != nil {
			return nil, "", err
		}
	}
	plan.put(item.SourceKey, hb)
	g, grev, gok, err := s.readGate(ctx, h.ID)
	if err != nil {
		return nil, "", err
	}
	if !gok {
		gb, err := domain.EncodeReplicaGate(domain.InitialGate())
		if err != nil {
			return nil, "", err
		}
		if err := plan.compare(replicaGateKey(h.ID), 0); err != nil {
			return nil, "", err
		}
		plan.put(replicaGateKey(h.ID), gb)
	} else {
		if err := plan.compare(replicaGateKey(h.ID), grev); err != nil {
			return nil, "", err
		}
		_ = g
	}
	return hb, unavailable, nil
}

func (s *Service) planChunk(ctx context.Context, item storedInventoryItem, b *metav1.EnrollmentBinding, e kv.Entry, quarantine, wasQuarantined bool, plan *txnPlan) ([]byte, error) {
	vol := volumeFromChunkKey(item.SourceKey)
	if quarantine {
		c := domain.IdentityChunk{IdentitySchema: domain.IdentitySchema, IdentityState: domain.IdentityStateQuarantined}
		if prev, err := domain.DecodeIdentityChunk(e.Value, 5); err == nil {
			c = prev
			c.IdentityState = domain.IdentityStateQuarantined
		} else if legacy, lerr := decodeChunkBounded(e.Value); lerr == nil {
			c.ISRVer = legacy.ISRVer
		}
		if c.ReplicaRefs == nil {
			c.ReplicaRefs = []domain.ReplicaRef{}
		}
		if c.ISRRefs == nil {
			c.ISRRefs = []domain.ReplicaRef{}
		}
		cb, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		plan.put(item.SourceKey, cb)
		if vol != "" && !wasQuarantined {
			if err := s.countQuarantinedChunk(ctx, vol, true, plan); err != nil {
				return nil, err
			}
		}
		return cb, nil
	}
	src := e.Value
	quarantined := false
	if c, err := domain.DecodeIdentityChunk(e.Value, 5); err == nil {
		if c.IdentityState != domain.IdentityStateQuarantined {
			return e.Value, nil
		}
		quarantined = true
	} else {
		var probe struct {
			IdentitySchema uint32 `json:"identity_schema"`
			IdentityState  string `json:"identity_state"`
		}
		if json.Unmarshal(e.Value, &probe) == nil && probe.IdentitySchema == domain.IdentitySchema && probe.IdentityState == domain.IdentityStateQuarantined {
			quarantined = true
		}
	}
	if quarantined {
		orig, oerr := s.quarantineOriginal(ctx, item)
		if oerr != nil {
			return nil, oerr
		}
		src = orig
		if vol != "" && wasQuarantined {
			if err := s.countQuarantinedChunk(ctx, vol, false, plan); err != nil {
				return nil, err
			}
		}
		if origChunk, err := domain.DecodeIdentityChunk(src, 5); err == nil && origChunk.IdentityState != domain.IdentityStateQuarantined {
			cb, err := domain.EncodeIdentityChunk(origChunk)
			if err != nil {
				return nil, err
			}
			plan.put(item.SourceKey, cb)
			return cb, nil
		}
	}
	refs, err := refsFromPB(b.GetRefs())
	if err != nil {
		return nil, errStatus(err)
	}
	legacy, err := decodeChunkBounded(src)
	if err != nil {
		return nil, err
	}
	if len(refs) != len(legacy.Replicas) {
		return nil, errStatus(fmt.Errorf("%w: binding refs must match stored replica roles", domain.ErrInvalid))
	}
	c := domain.IdentityChunk{IdentitySchema: domain.IdentitySchema, ISRVer: legacy.ISRVer}
	for i, node := range legacy.Replicas {
		if refs[i].Node != node {
			return nil, errStatus(fmt.Errorf("%w: binding ref order", domain.ErrInvalid))
		}
		life, lifeRev, lok, err := s.readLifetime(ctx, node)
		if err != nil {
			return nil, err
		}
		if !lok || life.LastUUID == nil || *life.LastUUID != refs[i].DeviceUUID {
			return nil, status.Error(codes.FailedPrecondition, "replica lifetime")
		}
		if err := plan.compare(storeLifetimeKey(node), lifeRev); err != nil {
			return nil, err
		}
		c.ReplicaRefs = append(c.ReplicaRefs, refs[i])
	}
	c.ReplicaRefs = domain.SortRefs(c.ReplicaRefs)
	for _, node := range legacy.ISR {
		ref, err := mapLegacyRef(node, refs)
		if err != nil {
			return nil, errStatus(err)
		}
		c.ISRRefs = append(c.ISRRefs, ref)
	}
	c.ISRRefs = domain.SortRefs(c.ISRRefs)
	if legacy.Moving != nil {
		from, err := mapLegacyRef(legacy.Moving.From, refs)
		if err != nil {
			return nil, errStatus(err)
		}
		to, err := mapLegacyRef(legacy.Moving.To, refs)
		if err != nil {
			life, lifeRev, lok, lerr := s.readLifetime(ctx, legacy.Moving.To)
			if lerr != nil {
				return nil, lerr
			}
			if !lok || life.LastUUID == nil {
				return nil, errStatus(err)
			}
			to = domain.ReplicaRef{Node: legacy.Moving.To, DeviceUUID: *life.LastUUID}
			if err := plan.compare(storeLifetimeKey(legacy.Moving.To), lifeRev); err != nil {
				return nil, err
			}
		}
		opID, err := newOperationID()
		if err != nil {
			return nil, err
		}
		c.MovingFromRef, c.MovingToRef = &from, &to
		c.MoveOperation, c.MoveKind = opID, domain.MoveKindMove
	}
	cb, err := domain.EncodeIdentityChunk(c)
	if err != nil {
		return nil, err
	}
	plan.put(item.SourceKey, cb)
	if vol != "" {
		_, grev, gok, err := s.readGate(ctx, vol)
		if err != nil {
			return nil, err
		}
		if gok {
			if err := plan.compare(replicaGateKey(vol), grev); err != nil {
				return nil, err
			}
		}
	}
	return cb, nil
}

func (s *Service) planSchema3Tombstone(item storedInventoryItem, e kv.Entry, quarantine bool, plan *txnPlan) ([]byte, error) {
	root, err := domain.DecodeTombstoneRoot(e.Value)
	if err != nil {
		return nil, status.Error(codes.DataLoss, "tombstone root")
	}
	if quarantine {
		root.IdentityState = domain.IdentityStateQuarantined
		root.Quarantine = domain.TombstoneQuarantineEnrollment
		rb, err := domain.EncodeTombstoneRoot(root)
		if err != nil {
			return nil, err
		}
		plan.put(item.SourceKey, rb)
		return rb, nil
	}
	return e.Value, nil
}

func (s *Service) planLegacyProjection(ctx context.Context, op string, item storedInventoryItem, b *metav1.EnrollmentBinding, e kv.Entry, quarantine bool, plan *txnPlan, itemIndex uint64) ([]byte, error) {
	vol := item.Volume
	if vol == "" {
		vol = volumeFromTombstoneKey(item.SourceKey)
	}
	shadowKey := shadowTombstoneKey(op, vol)
	se, sok, err := s.kv.GetBounded(ctx, shadowKey, domain.MaxTombstoneRootBytes)
	if err != nil {
		return nil, errStatus(err)
	}
	var root domain.TombstoneRoot
	shadowRev := int64(0)
	if sok {
		root, err = domain.DecodeTombstoneRoot(se.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, "shadow tombstone")
		}
		shadowRev = se.Rev
	} else {
		opID, err := newOperationID()
		if err != nil {
			return nil, err
		}
		first, lid, unknown, ierr := s.legacyTombstoneIdentity(ctx, vol)
		if ierr != nil {
			return nil, ierr
		}
		root = domain.TombstoneRoot{
			Schema: domain.TombstoneSchema, Volume: vol, FirstEpoch: first,
			LegacyIncarnation: lid, DeletionOperation: opID, Phase: domain.TombstoneBuilding,
		}
		if quarantine || unknown {
			root.IdentityState = domain.IdentityStateQuarantined
		}
	}
	if err := plan.compare(shadowKey, shadowRev); err != nil {
		return nil, err
	}
	if len(e.Value) > 0 && isSchema3Tombstone(e.Value) {
		published, err := domain.DecodeTombstoneRoot(e.Value)
		if err != nil {
			return nil, status.Error(codes.DataLoss, "tombstone root")
		}
		if quarantine {
			published.IdentityState = domain.IdentityStateQuarantined
			published.Quarantine = domain.TombstoneQuarantineEnrollment
		}
		rb, err := domain.EncodeTombstoneRoot(published)
		if err != nil {
			return nil, err
		}
		plan.put(item.SourceKey, rb)
		return rb, nil
	}
	if item.Field == legacyProjFieldQuarantine || quarantine {
		root.IdentityState = domain.IdentityStateQuarantined
	} else if item.Field != legacyProjFieldRoot && item.EntryNode != "" {
		ref, err := s.refForLegacyNode(ctx, item.EntryNode, b, plan)
		if err != nil {
			root.IdentityState = domain.IdentityStateQuarantined
		} else {
			rowKey := domain.TombstoneRefKey(vol, root.DeletionOperation, ref.Node, ref.DeviceUUID)
			idxKey := domain.TombstoneIndexKey(ref.Node, ref.DeviceUUID, vol, root.DeletionOperation)
			re, rok, err := s.kv.GetBounded(ctx, rowKey, domain.MaxTombstoneRefBytes)
			if err != nil {
				return nil, errStatus(err)
			}
			var row domain.TombstoneRefRow
			rowRev := int64(0)
			if rok {
				row, err = domain.DecodeTombstoneRefRow(re.Value)
				if err != nil {
					return nil, status.Error(codes.DataLoss, "tombstone row")
				}
				rowRev = re.Rev
			}
			if err := plan.compare(rowKey, rowRev); err != nil {
				return nil, err
			}
			ie, iok, err := s.kv.GetBounded(ctx, idxKey, domain.MaxTombstoneIndexBytes)
			if err != nil {
				return nil, errStatus(err)
			}
			idxRev := int64(0)
			if iok {
				idxRev = ie.Rev
			}
			if err := plan.compare(idxKey, idxRev); err != nil {
				return nil, err
			}
			if item.Field == legacyProjFieldNodes {
				if rok {
					root.IdentityState = domain.IdentityStateQuarantined
				} else {
					row = domain.TombstoneRefRow{Schema: domain.TombstoneRowSchema, Ref: ref, Bytes: 0, Slots: 1, State: domain.RefPending}
					root.RefCount++
					root.PendingCount++
				}
			} else if item.Field == legacyProjFieldConfirmed && item.Confirmed {
				if !rok {
					row = domain.TombstoneRefRow{Schema: domain.TombstoneRowSchema, Ref: ref, Bytes: 0, Slots: 1, State: domain.RefConfirmed}
					root.RefCount++
				} else if row.State == domain.RefPending {
					row.State = domain.RefConfirmed
					if root.PendingCount > 0 {
						root.PendingCount--
					}
				}
			}
			rb, err := domain.EncodeTombstoneRefRow(row)
			if err != nil {
				return nil, err
			}
			ib, err := domain.EncodeTombstoneIndex(domain.TombstoneIndex{Schema: domain.TombstoneRowSchema})
			if err != nil {
				return nil, err
			}
			plan.put(rowKey, rb)
			plan.put(idxKey, ib)
		}
	}
	root.SourceCursor++
	last, err := s.legacyProjectionLast(ctx, op, item, itemIndex)
	if err != nil {
		return nil, err
	}
	rb, err := domain.EncodeTombstoneRoot(root)
	if err != nil {
		rb, _ = json.Marshal(root)
	}
	if !last {
		plan.put(shadowKey, rb)
		return e.Value, nil
	}
	if root.FirstEpoch == 0 && root.LegacyIncarnation == "" {
		root.IdentityState = domain.IdentityStateQuarantined
	}
	if root.IdentityState == domain.IdentityStateQuarantined {
		root.Quarantine = domain.TombstoneQuarantineEnrollment
	}
	if err := domain.PublishTombstone(&root); err != nil {
		root.Phase = domain.TombstonePending
		if root.PendingCount == 0 {
			root.Phase = domain.TombstoneDrained
		}
	}
	pub, err := domain.EncodeTombstoneRoot(root)
	if err != nil {
		if root.IdentityState == domain.IdentityStateQuarantined {
			pub, _ = json.Marshal(root)
		} else {
			return nil, err
		}
	}
	plan.put(item.SourceKey, pub)
	plan.del(shadowKey)
	return pub, nil
}

func (s *Service) refForLegacyNode(ctx context.Context, node string, b *metav1.EnrollmentBinding, plan *txnPlan) (domain.ReplicaRef, error) {
	if refs, err := refsFromPB(b.GetRefs()); err == nil {
		if ref, err := mapLegacyRef(node, refs); err == nil {
			life, lifeRev, lok, lerr := s.readLifetime(ctx, node)
			if lerr != nil {
				return domain.ReplicaRef{}, lerr
			}
			if lok && life.LastUUID != nil && *life.LastUUID == ref.DeviceUUID {
				if err := plan.compare(storeLifetimeKey(node), lifeRev); err != nil {
					return domain.ReplicaRef{}, err
				}
				return ref, nil
			}
		}
	}
	life, lifeRev, lok, err := s.readLifetime(ctx, node)
	if err != nil {
		return domain.ReplicaRef{}, err
	}
	if !lok || life.LastUUID == nil {
		return domain.ReplicaRef{}, status.Error(codes.FailedPrecondition, "legacy cleanup lifetime")
	}
	if err := plan.compare(storeLifetimeKey(node), lifeRev); err != nil {
		return domain.ReplicaRef{}, err
	}
	return domain.ReplicaRef{Node: node, DeviceUUID: *life.LastUUID}, nil
}

func (s *Service) legacyTombstoneIdentity(ctx context.Context, volume string) (uint64, string, bool, error) {
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(volume), domain.MaxIdentityHeaderBytes)
	if err != nil {
		return 0, "", false, errStatus(err)
	}
	if !ok {
		// The deleted name retained no header, so the incarnation is unknown.
		return 0, "", true, nil
	}
	h, identity, err := decodeStoredHeader(volume, e.Value)
	if err != nil {
		return 0, "", true, nil
	}
	if !identity || h.IdentityState == domain.IdentityStateQuarantined {
		return h.FirstEpoch, h.LegacyIncarnation, true, nil
	}
	if h.FirstEpoch == 0 {
		if h.LegacyIncarnation == "" || !domain.ValidStoreUUID(h.LegacyIncarnation) {
			return 0, "", true, nil
		}
		return 0, h.LegacyIncarnation, false, nil
	}
	if h.LegacyIncarnation != "" {
		return 0, "", true, nil
	}
	return h.FirstEpoch, "", false, nil
}

func (s *Service) legacyProjectionLast(ctx context.Context, op string, item storedInventoryItem, itemIndex uint64) (bool, error) {
	j, _, err := s.readJob(ctx, op)
	if err != nil {
		return false, err
	}
	next := itemIndex + 1
	if next >= j.InventoryCount {
		return true, nil
	}
	nitem, err := s.readInventoryItem(ctx, op, next)
	if err != nil {
		return false, err
	}
	return nitem.SourceKey != item.SourceKey, nil
}
