package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

const (
	legacyProjFieldNodes      = "nodes"
	legacyProjFieldConfirmed  = "confirmed"
	legacyProjFieldRoot       = "root"
	legacyProjFieldQuarantine = "quarantine"
	inventoryPageMaxBytes     = 256 << 10
	projectionPageMaxEntries  = 32
	projectionItemMaxBytes    = 16 << 10
)

type legacyProjEntry struct {
	Field     string
	Ordinal   uint32
	Node      string
	Confirmed bool
}

func shadowTombstoneKey(op, volume string) string {
	return prefix + "store-shadow-tombstone/" + op + "/" + volume
}

func itemHashOf(item storedInventoryItem) string {
	if item.ItemHash != "" {
		return item.ItemHash
	}
	sum := sha256.Sum256(item.Key)
	return hex.EncodeToString(sum[:])
}

func projectionItemKey(sourceKey, field string, ordinal uint32) []byte {
	return []byte(sourceKey + "#p/" + field + "/" + strconv.FormatUint(uint64(ordinal), 10))
}

func projectionCursor(sourceKey, field string, next uint32) string {
	return "P\x00" + sourceKey + "\x00" + field + "\x00" + strconv.FormatUint(uint64(next), 10)
}

func parseProjectionCursor(cur string) (sourceKey, field string, next uint32, ok bool) {
	if !strings.HasPrefix(cur, "P\x00") {
		return "", "", 0, false
	}
	parts := strings.Split(cur, "\x00")
	if len(parts) != 4 {
		return "", "", 0, false
	}
	n, err := strconv.ParseUint(parts[3], 10, 32)
	if err != nil {
		return "", "", 0, false
	}
	return parts[1], parts[2], uint32(n), true
}

func (s *Service) readLegacySource(ctx context.Context, key string) (kv.Entry, []byte, error) {
	s.legacySrcMu.Lock()
	defer s.legacySrcMu.Unlock()
	e, ok, err := s.kv.GetBounded(ctx, key, domain.LegacySourceMaxBytes)
	if err != nil {
		return kv.Entry{}, nil, err
	}
	if !ok {
		return kv.Entry{}, nil, status.Error(codes.Aborted, "legacy source missing")
	}
	if cap(s.legacySrc) < domain.LegacySourceMaxBytes {
		s.legacySrc = make([]byte, 0, domain.LegacySourceMaxBytes)
	}
	s.legacySrc = append(s.legacySrc[:0], e.Value...)
	sum := sha256.Sum256(s.legacySrc)
	e.Value = append([]byte(nil), s.legacySrc...)
	return e, sum[:], nil
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{', '[':
		for dec.More() {
			if delim == '{' {
				if _, err := dec.Token(); err != nil {
					return err
				}
			}
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	default:
		return fmt.Errorf("unexpected delimiter")
	}
}

func streamLegacyTombstone(raw []byte, startField string, startOrdinal uint32, limit int, visit func(legacyProjEntry) error) (nextField string, nextOrdinal uint32, done bool, err error) {
	if limit < 1 {
		return startField, startOrdinal, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return "", 0, false, err
	}
	if tok != json.Delim('{') {
		return "", 0, false, fmt.Errorf("legacy tombstone is not an object")
	}
	seenNodes, seenConfirmed := false, false
	emitted := 0
	field := startField
	if field == "" {
		field = legacyProjFieldNodes
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", 0, false, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", 0, false, fmt.Errorf("legacy tombstone key")
		}
		switch key {
		case "nodes":
			seenNodes = true
			arr, err := dec.Token()
			if err != nil {
				return "", 0, false, err
			}
			if arr != json.Delim('[') {
				return "", 0, false, fmt.Errorf("legacy tombstone nodes")
			}
			var ordinal uint32
			for dec.More() {
				var node string
				if err := dec.Decode(&node); err != nil {
					return "", 0, false, err
				}
				if !domain.ValidID(node) {
					return "", 0, false, fmt.Errorf("legacy tombstone node")
				}
				if field == legacyProjFieldNodes && ordinal >= startOrdinal {
					if emitted == limit {
						return legacyProjFieldNodes, ordinal, false, nil
					}
					if err := visit(legacyProjEntry{Field: legacyProjFieldNodes, Ordinal: ordinal, Node: node}); err != nil {
						return "", 0, false, err
					}
					emitted++
				}
				ordinal++
			}
			if _, err := dec.Token(); err != nil {
				return "", 0, false, err
			}
			if field == legacyProjFieldNodes {
				field = legacyProjFieldConfirmed
				startOrdinal = 0
			}
		case "confirmed":
			seenConfirmed = true
			obj, err := dec.Token()
			if err != nil {
				return "", 0, false, err
			}
			if obj != json.Delim('{') {
				return "", 0, false, fmt.Errorf("legacy tombstone confirmed")
			}
			var ordinal uint32
			for dec.More() {
				nameTok, err := dec.Token()
				if err != nil {
					return "", 0, false, err
				}
				node, ok := nameTok.(string)
				if !ok || !domain.ValidID(node) {
					return "", 0, false, fmt.Errorf("legacy tombstone confirmed node")
				}
				var confirmed bool
				if err := dec.Decode(&confirmed); err != nil {
					return "", 0, false, err
				}
				if (field == legacyProjFieldConfirmed || field == legacyProjFieldNodes && !seenNodes) && ordinal >= startOrdinal {
					if field == legacyProjFieldNodes {
						field = legacyProjFieldConfirmed
						startOrdinal = 0
					}
					if field == legacyProjFieldConfirmed && ordinal >= startOrdinal {
						if emitted == limit {
							return legacyProjFieldConfirmed, ordinal, false, nil
						}
						if err := visit(legacyProjEntry{Field: legacyProjFieldConfirmed, Ordinal: ordinal, Node: node, Confirmed: confirmed}); err != nil {
							return "", 0, false, err
						}
						emitted++
					}
				}
				ordinal++
			}
			if _, err := dec.Token(); err != nil {
				return "", 0, false, err
			}
			field = legacyProjFieldRoot
			startOrdinal = 0
		default:
			if err := skipJSONValue(dec); err != nil {
				return "", 0, false, err
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return "", 0, false, err
	}
	if _, err := dec.Token(); err != io.EOF && err != nil {
		return "", 0, false, err
	}
	if !seenNodes && !seenConfirmed && emitted == 0 && (startField == "" || startField == legacyProjFieldNodes || startField == legacyProjFieldRoot) {
		if err := visit(legacyProjEntry{Field: legacyProjFieldRoot, Ordinal: 0}); err != nil {
			return "", 0, false, err
		}
		return legacyProjFieldRoot, 1, true, nil
	}
	if field != legacyProjFieldRoot && emitted < limit && startField != legacyProjFieldRoot {
		// nodes/confirmed exhausted; a trailing root marker publishes after the last entry.
	}
	return legacyProjFieldRoot, 0, true, nil
}

func validateLegacyTombstone(raw []byte) error {
	_, _, _, err := streamLegacyTombstone(raw, "", 0, int(^uint(0)>>1), func(legacyProjEntry) error { return nil })
	return err
}

func findLegacyProjection(raw []byte, field string, ordinal uint32) (legacyProjEntry, error) {
	var found legacyProjEntry
	ok := false
	_, _, _, err := streamLegacyTombstone(raw, field, ordinal, 1, func(e legacyProjEntry) error {
		if e.Field == field && e.Ordinal == ordinal {
			found = e
			ok = true
		}
		return nil
	})
	if err != nil {
		return legacyProjEntry{}, err
	}
	if field == legacyProjFieldRoot {
		return legacyProjEntry{Field: legacyProjFieldRoot}, nil
	}
	if !ok {
		return legacyProjEntry{}, fmt.Errorf("legacy projection missing")
	}
	return found, nil
}

func isSchema3Tombstone(raw []byte) bool {
	if len(raw) > domain.MaxTombstoneRootBytes {
		return false
	}
	_, err := domain.DecodeTombstoneRoot(raw)
	return err == nil
}

func (s *Service) classifyTombstone(ctx context.Context, key string, rev int64) (kind uint32, e kv.Entry, hash []byte, quarantine string, err error) {
	small, ok, err := s.kv.GetBounded(ctx, key, domain.MaxTombstoneRootBytes)
	if err != nil && !errors.Is(err, kv.ErrOversized) {
		return 0, kv.Entry{}, nil, "", err
	}
	if err == nil && ok && isSchema3Tombstone(small.Value) {
		sum := sha256.Sum256(small.Value)
		return uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE), small, sum[:], "", nil
	}
	src, sum, err := s.readLegacySource(ctx, key)
	if err != nil {
		if errors.Is(err, kv.ErrOversized) {
			sentinel := sha256.Sum256([]byte("FLSTORE-OVERSIZED|" + key + "|" + strconv.FormatInt(rev, 10)))
			return uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION), kv.Entry{Key: key, Rev: rev}, sentinel[:], "oversized legacy tombstone", nil
		}
		return 0, kv.Entry{}, nil, "", err
	}
	if isSchema3Tombstone(src.Value) {
		return uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE), src, sum, "", nil
	}
	if err := validateLegacyTombstone(src.Value); err != nil {
		return uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION), src, sum, "corrupt legacy tombstone", nil
	}
	return uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION), src, sum, "", nil
}

func sourceBound(kind uint32) int {
	switch kind {
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_HEADER):
		return domain.MaxIdentityHeaderBytes
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CHUNK), uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_CREATE_PLAN):
		return domain.MaxIdentityChunkBytes
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE):
		return domain.MaxTombstoneRootBytes
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_TOMBSTONE_REF):
		return domain.MaxTombstoneRefBytes
	case uint32(metav1.InventoryItemKind_INVENTORY_ITEM_KIND_LEGACY_TOMBSTONE_PROJECTION):
		return domain.LegacySourceMaxBytes
	default:
		return domain.MaxCreateRecordBytes
	}
}

func volumeFromTombstoneKey(key string) string {
	return strings.TrimPrefix(key, prefix+"tombstones/")
}

func volumeFromChunkKey(key string) string {
	rest := strings.TrimPrefix(key, prefix+"chunks/")
	if i := strings.LastIndex(rest, "/"); i > 0 {
		return rest[:i]
	}
	return ""
}
