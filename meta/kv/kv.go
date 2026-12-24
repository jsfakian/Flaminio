// Package kv is the metadata service's narrow storage interface (ADR 0002): a few
// operations that a dedicated etcd cluster provides, and that a custom Raft store could
// provide later. Every implementation must be linearizable.
package kv

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Entry is a key with its value and the revision of its last change.
type Entry struct {
	Key   string
	Value []byte
	Rev   int64
}

// ReadResult is one requested key's position in an atomic ReadSet snapshot.
type ReadResult struct {
	Entry Entry
	Found bool
}

// KeyRev is a key with its modification revision, without a value.
type KeyRev struct {
	Key string
	Rev int64
}

// ScanPage is one page of a keys-only prefix scan.
type ScanPage struct {
	Entries []KeyRev
	// Next is the exclusive continuation cursor (empty when Done).
	Next string
	Done bool
}

// Cmp requires a key to be at a revision; Rev 0 means the key must not exist.
type Cmp struct {
	Key string
	Rev int64
}

// Op writes or deletes one key. TTL > 0 writes a key that disappears ttl after
// this put, in the same compared transaction (docs/issues/90 heartbeat). A transaction may
// carry one such put.
type Op struct {
	Key    string
	Value  []byte
	Delete bool
	TTL    time.Duration
}

// MaxTxnOps is the most compares or operations one transaction may carry: etcd's default
// limit, with room to spare.
const MaxTxnOps = 120

// MaxReadSetKeys bounds one atomic named read (a volume header and up to 64 chunks).
const MaxReadSetKeys = 65

// ScanKeys limits (docs/issues/76).
const (
	ScanKeysMinLimit = 1
	ScanKeysMaxLimit = 64
	// ScanKeysMaxKeyBytes is the largest service key ScanKeys may return. Identity
	// tombstone index and ref keys are at most 512 bytes (docs/issues/90).
	ScanKeysMaxKeyBytes = 512
	// ScanKeysMaxReplyBytes bounds a ScanKeys wire reply (keys only).
	ScanKeysMaxReplyBytes = 32 << 10
	// GetBoundedMaxBytes is the largest value GetBounded may return for create records.
	GetBoundedMaxBytes = 8192
	// GetBoundedRecvCap is the etcd per-RPC receive cap for a bounded value get.
	GetBoundedRecvCap = 16 << 10
	// TombstoneRootMaxBytes, TombstoneRefMaxBytes and TombstoneIndexMaxBytes bound
	// schema3 cleanup records (docs/issues/90).
	TombstoneRootMaxBytes  = 4096
	TombstoneRefMaxBytes   = 512
	TombstoneIndexMaxBytes = 128
	// IdentityTxnMaxBytes and CleanupTxnMaxBytes bound encoded #90 transactions.
	IdentityTxnMaxBytes = 512 << 10
	CleanupTxnMaxBytes  = 64 << 10
	// LegacySourceMaxBytes is the sole bounded source-adapter exception for a legal
	// monolithic legacy tombstone or claim (docs/issues/90).
	LegacySourceMaxBytes = 1_572_864
)

// ErrOversized is returned when a persisted value exceeds the caller’s bound.
var ErrOversized = errors.New("value exceeds bound")

// ErrWorkBudget is returned when a context’s work budget is exhausted.
var ErrWorkBudget = errors.New("work budget exhausted")

// ErrLost is returned by Renew when the key is no longer the entry it was asked to keep.
var ErrLost = errors.New("key lost")

// KV is the storage interface. Its revisions only grow, across restarts too: a volume's first
// epoch is the revision of the claim that created it, above every epoch an earlier volume of its
// name reached, only while they do (docs/issues/30).
type KV interface {
	// Get returns a key, or ok=false if it does not exist.
	Get(ctx context.Context, key string) (e Entry, ok bool, err error)
	// List returns every key under prefix, sorted by key, at one linearizable read point.
	// Any pagination must retain that single snapshot across all pages.
	List(ctx context.Context, prefix string) ([]Entry, error)
	// ReadSet returns exactly one result per requested key, in request order, at one
	// linearizable read point. Repeated keys retain their positions. At most
	// MaxReadSetKeys keys may be requested; errors return no partial snapshot.
	ReadSet(ctx context.Context, keys []string) ([]ReadResult, error)
	// ScanKeys returns a latest linearizable keys-only page under prefix, exclusive of after
	// (byte-lexicographic). limit must be in [1,64]. Values are never returned. An empty page
	// is complete only with Done=true. No cross-page snapshot.
	ScanKeys(ctx context.Context, prefix, after string, limit int) (ScanPage, error)
	// GetBounded returns the current value of key if present and its encoded size is at most
	// maxBytes. Oversized or invalid values fail closed before the caller decodes.
	GetBounded(ctx context.Context, key string, maxBytes int) (e Entry, ok bool, err error)
	// Txn applies ops atomically if every compare holds. It reports whether it applied.
	Txn(ctx context.Context, cmps []Cmp, ops []Op) (bool, error)
	// TxnRev is Txn, and the revision its writes got (0 if it did not apply): a later compare
	// on a key it wrote needs no read, so nothing can come between (docs/issues/8). It is meant for a
	// transaction that writes a key: without one, the revision names no key, and differs
	// between stores.
	TxnRev(ctx context.Context, cmps []Cmp, ops []Op) (rev int64, ok bool, err error)
	// PutTTL writes a key that disappears ttl after its last PutTTL.
	PutTTL(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Renew makes the key that this KV wrote with a TTL at rev last that TTL from now. If the key is
	// gone or was written since, it returns ErrLost; on any other error the key may not have been
	// renewed. It writes nothing: the key keeps its revision, and one that is gone stays gone
	// (docs/issues/45).
	Renew(ctx context.Context, key string, rev int64) error
	// BeginSnapshot linearizably selects one current revision after expiring TTL keys.
	BeginSnapshot(ctx context.Context, ttl time.Duration) (Snapshot, error)
	// GetAt returns key at the snapshot revision. A raw revision or unknown handle fails.
	GetAt(ctx context.Context, snapshot Snapshot, key string) (Entry, bool, error)
	// ListPage returns a sorted prefix page at the snapshot revision.
	ListPage(ctx context.Context, snapshot Snapshot, prefix, afterExclusive string, limit, maxBytes int) (entries []Entry, next string, complete bool, err error)
	// EndSnapshot releases a snapshot handle.
	EndSnapshot(ctx context.Context, handle string)
	// Check is a linearizable read-only compare transaction with zero writes.
	Check(ctx context.Context, cmps []Cmp) (bool, error)
	Close() error
}

// Snapshot is one pinned metadata revision used by bootstrap grants.
type Snapshot struct {
	Revision int64
	Handle   string
}

const (
	// SnapshotMaxTTL is the longest grant snapshot lifetime.
	SnapshotMaxTTL = 30 * time.Second
	// MemSnapshotMaxBytes bounds Mem snapshot images.
	MemSnapshotMaxBytes = 64 << 20
	// MemSnapshotMaxHandles bounds concurrent Mem snapshot handles.
	MemSnapshotMaxHandles = 128
)

// ErrSnapshotGone is returned when a snapshot expired, compacted or was released.
var ErrSnapshotGone = errors.New("snapshot unavailable")

type workBudgetKey struct{}

// WithWorkBudget returns a context that charges every backend wire attempt against budget.
// Exhaustion returns ErrWorkBudget without another send.
func WithWorkBudget(ctx context.Context, budget int) context.Context {
	if budget < 0 {
		budget = 0
	}
	b := &workBudget{n: budget}
	return context.WithValue(ctx, workBudgetKey{}, b)
}

type workBudget struct {
	n int
}

func charge(ctx context.Context) error {
	b, ok := ctx.Value(workBudgetKey{}).(*workBudget)
	if !ok || b == nil {
		return nil
	}
	if b.n <= 0 {
		return ErrWorkBudget
	}
	b.n--
	return nil
}

// RemainingWork returns the remaining budget, or -1 if none was set.
func RemainingWork(ctx context.Context) int {
	b, ok := ctx.Value(workBudgetKey{}).(*workBudget)
	if !ok || b == nil {
		return -1
	}
	return b.n
}

func checkScanLimit(limit int) error {
	if limit < ScanKeysMinLimit || limit > ScanKeysMaxLimit {
		return fmt.Errorf("scan limit %d: want %d..%d", limit, ScanKeysMinLimit, ScanKeysMaxLimit)
	}
	return nil
}

// checkTxn refuses a transaction over MaxTxnOps, or with more than one TTL put: Etcd keeps one
// lease a transaction. It returns the TTL put, if any.
func checkTxn(cmps []Cmp, ops []Op) (*Op, error) {
	if len(cmps) > MaxTxnOps || len(ops) > MaxTxnOps {
		return nil, fmt.Errorf("transaction too large: %d compares, %d ops", len(cmps), len(ops))
	}
	var put *Op
	for i, o := range ops {
		if o.Delete || o.TTL <= 0 {
			continue
		}
		if put != nil {
			return nil, fmt.Errorf("transaction with two TTL puts: %q and %q", put.Key, o.Key)
		}
		put = &ops[i]
	}
	return put, nil
}

// TxnBytes is a conservative encoded size of one transaction: keys, values and compare
// revisions. Constructors refuse an over-budget request before submission.
func TxnBytes(cmps []Cmp, ops []Op) int {
	n := 0
	for _, c := range cmps {
		n += len(c.Key) + 16
	}
	for _, o := range ops {
		n += len(o.Key) + 16
		if !o.Delete {
			n += len(o.Value)
		}
	}
	return n
}

// CheckTxnBudget refuses a transaction that exceeds MaxTxnOps or the encoded byte cap.
func CheckTxnBudget(cmps []Cmp, ops []Op, maxBytes int) error {
	if len(cmps) > MaxTxnOps || len(ops) > MaxTxnOps {
		return fmt.Errorf("transaction too large: %d compares, %d ops", len(cmps), len(ops))
	}
	if maxBytes > 0 && TxnBytes(cmps, ops) > maxBytes {
		return fmt.Errorf("transaction exceeds %d bytes", maxBytes)
	}
	return nil
}
