package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

func nodeOnlyAuthority(raw []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, name := range []string{"replicas", "isr", "moving", "fenced", "nodes", "confirmed", "released"} {
		v, ok := fields[name]
		if !ok {
			continue
		}
		trim := bytes.TrimSpace(v)
		if len(trim) == 0 || string(trim) == "null" || string(trim) == "[]" || string(trim) == "{}" {
			continue
		}
		// Schema2 headers keep Header.Replicas as a JSON number. Leftover node-name
		// arrays and maps are the node-only projections verify must refuse.
		if trim[0] == '[' || trim[0] == '{' {
			return true
		}
	}
	return false
}

func (s *Service) verifyLifetime(ctx context.Context, ref domain.ReplicaRef) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	life, _, ok, err := s.readLifetime(ctx, ref.Node)
	if err != nil {
		return err
	}
	if !ok || life.LastUUID == nil || *life.LastUUID != ref.DeviceUUID {
		return fmt.Errorf("lifetime missing for %s/%s", ref.Node, ref.DeviceUUID)
	}
	return nil
}

func (s *Service) verifyChunkRefs(ctx context.Context, c domain.IdentityChunk) error {
	refs := append([]domain.ReplicaRef{}, c.ReplicaRefs...)
	refs = append(refs, c.ISRRefs...)
	refs = append(refs, c.ReleasedRefs...)
	refs = append(refs, c.InitialPendingRefs...)
	if c.MovingFromRef != nil {
		refs = append(refs, *c.MovingFromRef)
	}
	if c.MovingToRef != nil {
		refs = append(refs, *c.MovingToRef)
	}
	for _, ref := range refs {
		if err := s.verifyLifetime(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) closeVerifyCharges(ctx context.Context, j *enrollmentJob) error {
	if j.VerifyChargeVolume == "" {
		return nil
	}
	e, ok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(j.VerifyChargeVolume), domain.MaxTombstoneRootBytes)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("tombstone root missing for counted refs")
	}
	root, err := domain.DecodeTombstoneRoot(e.Value)
	if err != nil {
		return err
	}
	if root.DeletionOperation != j.VerifyChargeOp || root.RefCount != j.VerifyChargeRefs || root.PendingCount != j.VerifyChargePending {
		return fmt.Errorf("tombstone counts/charges")
	}
	j.VerifyChargeVolume, j.VerifyChargeOp = "", ""
	j.VerifyChargeRefs, j.VerifyChargePending = 0, 0
	return nil
}

func parseTombstoneRefKey(key string) (volume, op, node, uuid string, ok bool) {
	rest := strings.TrimPrefix(key, prefix+"tombstone-refs/")
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

func parseTombstoneIndexKeyParts(key string) (node, uuid, volume, op string, ok bool) {
	rest := strings.TrimPrefix(key, prefix+"tombstone-index/")
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

// verifyQuarantineCoupling refuses a header whose availability disagrees with the recorded
// resolutions: activation would make such a volume unreachable, or serve a quarantined chunk.
func (s *Service) verifyQuarantineCoupling(ctx context.Context, item storedInventoryItem, quarantined bool) error {
	header := item.Kind == uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER)
	if !header && (item.Kind != uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK) || !quarantined) {
		return nil
	}
	vol := volumeFromChunkKey(item.SourceKey)
	if header {
		vol = strings.TrimPrefix(item.SourceKey, prefix+"volumes/")
	}
	e, ok, err := s.kv.GetBounded(ctx, volumeKey(vol), domain.MaxIdentityHeaderBytes)
	if err != nil || !ok {
		return err
	}
	h, _, err := decodeStoredHeader(vol, e.Value)
	if err != nil {
		if header && quarantined {
			return nil // an undecodable source stays quarantined as it is
		}
		return err
	}
	unavailable := h.IdentityState == domain.IdentityStateQuarantined
	if header && unavailable != (quarantined || h.QuarantinedChunks > 0) {
		return fmt.Errorf("header quarantine disagrees with its conversion")
	}
	if !header && (!unavailable || h.QuarantinedChunks == 0) {
		return fmt.Errorf("quarantined chunk in an available volume")
	}
	return nil
}

func (s *Service) verifyRuntimeKey(ctx context.Context, op string, j *enrollmentJob, keyPrefix, key string, raw []byte) error {
	switch {
	case strings.HasPrefix(keyPrefix, prefix+"store-shadow-tombstone/"):
		return fmt.Errorf("unpublished shadow tombstone remains")
	case strings.HasPrefix(keyPrefix, prefix+"store-inventory/"):
		if !strings.HasPrefix(key, prefix+"store-inventory/"+op+"/") {
			return nil
		}
		var item storedInventoryItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return fmt.Errorf("inventory item")
		}
		ce, cok, err := s.kv.GetBounded(ctx, conversionKey(op, itemHashOf(item)), maxConversionRecordBytes)
		if err != nil {
			return err
		}
		if !cok {
			return fmt.Errorf("inventory item is unconverted")
		}
		var conv conversionRecord
		if err := json.Unmarshal(ce.Value, &conv); err != nil {
			return fmt.Errorf("conversion record")
		}
		if conv.Resolution != "EXACT" && conv.Resolution != "QUARANTINED" {
			return fmt.Errorf("conversion resolution")
		}
		return s.verifyQuarantineCoupling(ctx, item, conv.Resolution == "QUARANTINED")
	case strings.HasPrefix(keyPrefix, prefix+"store-conversion/"):
		if !strings.HasPrefix(key, prefix+"store-conversion/"+op+"/") {
			return nil
		}
		var conv conversionRecord
		if err := json.Unmarshal(raw, &conv); err != nil {
			return fmt.Errorf("conversion record")
		}
		return nil
	case keyPrefix == prefix+"nodes/":
		var rec nodeRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return fmt.Errorf("node record")
		}
		return nil
	case keyPrefix == prefix+"store-lifetime/":
		if _, err := domain.DecodeStoreLifetime(raw); err != nil {
			return fmt.Errorf("store lifetime")
		}
		return nil
	case keyPrefix == prefix+"replica-gate/":
		if _, err := domain.DecodeReplicaGate(raw); err != nil {
			return fmt.Errorf("replica gate")
		}
		return nil
	case keyPrefix == prefix+"drain/":
		return nil
	case keyPrefix == prefix+"create-roots/":
		var root createRoot
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("create root")
		}
		if root.Volume == "" {
			return nil
		}
		he, hok, err := s.kv.GetBounded(ctx, volumeKey(root.Volume), domain.MaxIdentityHeaderBytes)
		if err != nil {
			return err
		}
		if !hok {
			return nil
		}
		h, identity, err := decodeStoredHeader(root.Volume, he.Value)
		if err != nil || !identity {
			return fmt.Errorf("create root volume is not schema2")
		}
		if h.IdentityState != domain.IdentityStateQuarantined {
			if _, _, gok, gerr := s.readGate(ctx, root.Volume); gerr != nil {
				return gerr
			} else if !gok {
				return fmt.Errorf("replica gate missing")
			}
		}
		return nil
	case keyPrefix == prefix+"volumes/":
		if nodeOnlyAuthority(raw) {
			return fmt.Errorf("node-only header authority")
		}
		id := strings.TrimPrefix(key, prefix+"volumes/")
		h, identity, err := decodeStoredHeader(id, raw)
		if err != nil || !identity || h.IdentitySchema != domain.IdentitySchema {
			return fmt.Errorf("header is not schema2")
		}
		if h.IdentityState != domain.IdentityStateQuarantined {
			if err := h.Validate(); err != nil {
				return err
			}
			if h.FirstEpoch == 0 && (h.LegacyIncarnation == "" || !domain.ValidStoreUUID(h.LegacyIncarnation)) {
				return fmt.Errorf("first epoch 0 missing legacy incarnation")
			}
			if h.FirstEpoch != 0 && h.LegacyIncarnation != "" {
				return fmt.Errorf("legacy incarnation with positive first epoch")
			}
			for _, ref := range h.FencedRefs {
				if err := s.verifyLifetime(ctx, ref); err != nil {
					return err
				}
			}
			if _, _, gok, gerr := s.readGate(ctx, h.ID); gerr != nil {
				return gerr
			} else if !gok {
				return fmt.Errorf("replica gate missing")
			}
		} else if h.FirstEpoch == 0 && h.LegacyIncarnation != "" && !domain.ValidStoreUUID(h.LegacyIncarnation) {
			return fmt.Errorf("quarantined first epoch 0 incarnation")
		}
		return nil
	case keyPrefix == prefix+"chunks/", keyPrefix == prefix+"create-plans/":
		if nodeOnlyAuthority(raw) {
			return fmt.Errorf("node-only chunk authority")
		}
		c, err := domain.DecodeIdentityChunk(raw, 5)
		if err != nil {
			var q domain.IdentityChunk
			if json.Unmarshal(raw, &q) != nil || q.IdentityState != domain.IdentityStateQuarantined {
				return fmt.Errorf("chunk is not schema2")
			}
			return nil
		}
		if err := s.verifyChunkRefs(ctx, c); err != nil {
			return err
		}
		if keyPrefix == prefix+"chunks/" {
			vol := volumeFromChunkKey(key)
			he, hok, herr := s.kv.GetBounded(ctx, volumeKey(vol), domain.MaxIdentityHeaderBytes)
			if herr != nil {
				return herr
			}
			if hok {
				h, identity, derr := decodeStoredHeader(vol, he.Value)
				if derr != nil || !identity {
					return fmt.Errorf("chunk volume is not schema2")
				}
				if h.FirstEpoch == 0 && h.IdentityState != domain.IdentityStateQuarantined {
					if h.LegacyIncarnation == "" {
						return fmt.Errorf("first epoch 0 missing legacy incarnation")
					}
					if len(c.InitialPendingRefs) > 0 {
						return fmt.Errorf("first epoch 0 chunk is not earned")
					}
				}
				if h.IdentityState != domain.IdentityStateQuarantined {
					if _, _, gok, gerr := s.readGate(ctx, vol); gerr != nil {
						return gerr
					} else if !gok {
						return fmt.Errorf("replica gate missing")
					}
				}
			}
		}
		return nil
	case keyPrefix == prefix+"tombstones/":
		if nodeOnlyAuthority(raw) {
			return fmt.Errorf("legacy tombstone remains")
		}
		root, err := domain.DecodeTombstoneRoot(raw)
		if err != nil {
			return fmt.Errorf("tombstone root is not schema3")
		}
		if root.Phase == domain.TombstoneBuilding {
			return fmt.Errorf("tombstone conversion incomplete")
		}
		if root.IdentityState != domain.IdentityStateQuarantined {
			if root.FirstEpoch == 0 && (root.LegacyIncarnation == "" || !domain.ValidStoreUUID(root.LegacyIncarnation)) {
				return fmt.Errorf("first epoch 0 missing legacy incarnation")
			}
			if root.FirstEpoch != 0 && root.LegacyIncarnation != "" {
				return fmt.Errorf("legacy incarnation with positive first epoch")
			}
		}
		if root.RefCount == 0 && root.PendingCount != 0 {
			return fmt.Errorf("tombstone counts")
		}
		page, err := s.kv.ScanKeys(ctx, domain.TombstoneRefPrefix(root.Volume, root.DeletionOperation), "", 1)
		if err != nil {
			return err
		}
		if root.RefCount == 0 && len(page.Entries) > 0 {
			return fmt.Errorf("tombstone counts/charges")
		}
		if root.RefCount > 0 && len(page.Entries) == 0 {
			return fmt.Errorf("tombstone counts/charges")
		}
		return nil
	case keyPrefix == prefix+"tombstone-refs/":
		row, err := domain.DecodeTombstoneRefRow(raw)
		if err != nil {
			return fmt.Errorf("tombstone ref is not schema1")
		}
		vol, dop, node, uuid, ok := parseTombstoneRefKey(key)
		if !ok || row.Ref.Node != node || row.Ref.DeviceUUID != uuid {
			return fmt.Errorf("tombstone ref key")
		}
		if err := s.verifyLifetime(ctx, row.Ref); err != nil {
			return err
		}
		re, rok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(vol), domain.MaxTombstoneRootBytes)
		if err != nil {
			return err
		}
		if !rok {
			return fmt.Errorf("dangling tombstone ref")
		}
		root, err := domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return fmt.Errorf("dangling unconverted cleanup reference")
		}
		if root.DeletionOperation != dop {
			return fmt.Errorf("tombstone ref operation")
		}
		if root.FirstEpoch == 0 && root.IdentityState != domain.IdentityStateQuarantined && root.LegacyIncarnation == "" {
			return fmt.Errorf("cleanup reference missing legacy incarnation")
		}
		ie, iok, err := s.kv.GetBounded(ctx, domain.TombstoneIndexKey(node, uuid, vol, dop), domain.MaxTombstoneIndexBytes)
		if err != nil {
			return err
		}
		if !iok {
			return fmt.Errorf("tombstone index missing")
		}
		if _, err := domain.DecodeTombstoneIndex(ie.Value); err != nil {
			return fmt.Errorf("tombstone index")
		}
		if j.VerifyChargeVolume != "" && (j.VerifyChargeVolume != vol || j.VerifyChargeOp != dop) {
			if err := s.closeVerifyCharges(ctx, j); err != nil {
				return err
			}
		}
		j.VerifyChargeVolume, j.VerifyChargeOp = vol, dop
		j.VerifyChargeRefs++
		if row.State == domain.RefPending {
			j.VerifyChargePending++
		}
		if row.Slots == 0 && row.Bytes == 0 && root.IdentityState != domain.IdentityStateQuarantined {
			return fmt.Errorf("tombstone charge missing")
		}
		return nil
	case keyPrefix == prefix+"tombstone-index/":
		if _, err := domain.DecodeTombstoneIndex(raw); err != nil {
			return fmt.Errorf("tombstone index is not schema1")
		}
		node, uuid, vol, dop, ok := parseTombstoneIndexKeyParts(key)
		if !ok {
			return fmt.Errorf("tombstone index key")
		}
		re, rok, err := s.kv.GetBounded(ctx, domain.TombstoneRootKey(vol), domain.MaxTombstoneRootBytes)
		if err != nil {
			return err
		}
		if !rok {
			return fmt.Errorf("dangling tombstone index")
		}
		root, err := domain.DecodeTombstoneRoot(re.Value)
		if err != nil {
			return fmt.Errorf("dangling unconverted cleanup reference")
		}
		if root.DeletionOperation != dop {
			return fmt.Errorf("tombstone index operation")
		}
		if root.FirstEpoch == 0 && root.IdentityState != domain.IdentityStateQuarantined && root.LegacyIncarnation == "" {
			return fmt.Errorf("cleanup reference missing legacy incarnation")
		}
		rowE, rowOK, err := s.kv.GetBounded(ctx, domain.TombstoneRefKey(vol, dop, node, uuid), domain.MaxTombstoneRefBytes)
		if err != nil {
			return err
		}
		if !rowOK {
			return fmt.Errorf("dangling tombstone index")
		}
		if _, err := domain.DecodeTombstoneRefRow(rowE.Value); err != nil {
			return fmt.Errorf("tombstone ref")
		}
		return nil
	default:
		return nil
	}
}

func verifyBound(kind uint32, keyPrefix string) int {
	switch {
	case strings.Contains(keyPrefix, "tombstone-index/"):
		return domain.MaxTombstoneIndexBytes
	case strings.Contains(keyPrefix, "tombstone-refs/"):
		return domain.MaxTombstoneRefBytes
	case strings.Contains(keyPrefix, "tombstones/"), strings.Contains(keyPrefix, "store-shadow-tombstone/"):
		return domain.MaxTombstoneRootBytes
	case strings.Contains(keyPrefix, "store-lifetime/"):
		return domain.MaxLifetimeRecordBytes
	case strings.Contains(keyPrefix, "replica-gate/"):
		return domain.MaxGateRecordBytes
	case strings.Contains(keyPrefix, "store-inventory/"):
		return 16 << 10
	case strings.Contains(keyPrefix, "store-conversion/"):
		return maxConversionRecordBytes
	case strings.Contains(keyPrefix, "create-roots/"):
		return domain.MaxCreateRecordBytes
	default:
		return sourceBound(kind)
	}
}
