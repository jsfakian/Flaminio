package kv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type memSnapshot struct {
	*memImage
	expires time.Time
}

// memImage is the data at one revision, never written again, shared by its handles.
type memImage struct {
	rev   int64
	data  map[string]Entry
	bytes int
	refs  int
}

type etcdSnapshot struct {
	rev     int64
	expires time.Time
}

func newSnapshotHandle() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func snapshotTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 || ttl > SnapshotMaxTTL {
		return SnapshotMaxTTL
	}
	return ttl
}

func (m *Mem) expireSnapshotsLocked() {
	now := m.now()
	for h, s := range m.snapshots {
		if !now.Before(s.expires) {
			m.dropSnapshotLocked(h, s)
		}
	}
}

func (m *Mem) dropSnapshotLocked(handle string, s *memSnapshot) {
	delete(m.snapshots, handle)
	if s.refs--; s.refs == 0 {
		m.snapBytes -= s.bytes
	}
}

// imageLocked returns the image of the present data: one that a handle already holds, or a new
// one if there is room. Expiry removes keys, and nothing else changes, without a new revision.
func (m *Mem) imageLocked() (*memImage, error) {
	for _, s := range m.snapshots {
		if s.rev == m.rev && len(s.data) == len(m.data) {
			return s.memImage, nil
		}
	}
	bytes := 0
	for k, e := range m.data {
		bytes += len(k) + len(e.Value) + 16
	}
	if m.snapBytes+bytes > MemSnapshotMaxBytes {
		return nil, fmt.Errorf("snapshot capacity exhausted")
	}
	data := make(map[string]Entry, len(m.data))
	for k, e := range m.data {
		e.Value = append([]byte(nil), e.Value...)
		data[k] = e
	}
	m.snapBytes += bytes
	return &memImage{rev: m.rev, data: data, bytes: bytes}, nil
}

func (m *Mem) BeginSnapshot(ctx context.Context, ttl time.Duration) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := charge(ctx); err != nil {
		return Snapshot{}, err
	}
	handle, err := newSnapshotHandle()
	if err != nil {
		return Snapshot{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireAll()
	m.snapMu.Lock()
	defer m.snapMu.Unlock()
	if m.snapshots == nil {
		m.snapshots = map[string]*memSnapshot{}
	}
	m.expireSnapshotsLocked()
	if len(m.snapshots) >= MemSnapshotMaxHandles {
		return Snapshot{}, fmt.Errorf("snapshot capacity exhausted")
	}
	image, err := m.imageLocked()
	if err != nil {
		return Snapshot{}, err
	}
	image.refs++
	m.snapshots[handle] = &memSnapshot{memImage: image, expires: m.now().Add(snapshotTTL(ttl))}
	return Snapshot{Revision: image.rev, Handle: handle}, nil
}

func (m *Mem) lookupSnapshot(handle string) (*memSnapshot, error) {
	m.snapMu.Lock()
	defer m.snapMu.Unlock()
	if m.snapshots == nil {
		return nil, ErrSnapshotGone
	}
	m.expireSnapshotsLocked()
	s, ok := m.snapshots[handle]
	if !ok {
		return nil, ErrSnapshotGone
	}
	return s, nil
}

func (m *Mem) GetAt(ctx context.Context, snapshot Snapshot, key string) (Entry, bool, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, false, err
	}
	if snapshot.Handle == "" {
		return Entry{}, false, ErrSnapshotGone
	}
	s, err := m.lookupSnapshot(snapshot.Handle)
	if err != nil {
		return Entry{}, false, err
	}
	if snapshot.Revision != 0 && snapshot.Revision != s.rev {
		return Entry{}, false, ErrSnapshotGone
	}
	e, ok := s.data[key]
	if !ok {
		return Entry{}, false, nil
	}
	e.Value = append([]byte(nil), e.Value...)
	return e, true, nil
}

func (m *Mem) ListPage(ctx context.Context, snapshot Snapshot, prefix, afterExclusive string, limit, maxBytes int) ([]Entry, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", false, err
	}
	if snapshot.Handle == "" || limit < 1 {
		return nil, "", false, fmt.Errorf("invalid snapshot page")
	}
	s, err := m.lookupSnapshot(snapshot.Handle)
	if err != nil {
		return nil, "", false, err
	}
	keys := make([]string, 0)
	for k := range s.data {
		if strings.HasPrefix(k, prefix) && (afterExclusive == "" || k > afterExclusive) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []Entry
	used := 0
	for _, k := range keys {
		e := s.data[k]
		cost := len(k) + len(e.Value)
		if len(out) >= limit || (maxBytes > 0 && len(out) > 0 && used+cost > maxBytes) {
			return out, out[len(out)-1].Key, false, nil
		}
		e.Value = append([]byte(nil), e.Value...)
		out = append(out, e)
		used += cost
	}
	return out, "", true, nil
}

func (m *Mem) EndSnapshot(_ context.Context, handle string) {
	m.snapMu.Lock()
	defer m.snapMu.Unlock()
	if s, ok := m.snapshots[handle]; ok {
		m.dropSnapshotLocked(handle, s)
	}
}

func (m *Mem) Check(ctx context.Context, cmps []Cmp) (bool, error) {
	if len(cmps) > MaxTxnOps {
		return false, fmt.Errorf("transaction too large: %d compares", len(cmps))
	}
	if err := charge(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireAll()
	for _, c := range cmps {
		if m.data[c.Key].Rev != c.Rev {
			return false, nil
		}
	}
	return true, nil
}

func (e *Etcd) BeginSnapshot(ctx context.Context, ttl time.Duration) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	r, err := retry(ctx, func(ctx context.Context) (*clientv3.GetResponse, error) {
		return e.c.Get(ctx, "\x00", clientv3.WithLimit(1))
	})
	if err != nil {
		return Snapshot{}, err
	}
	handle, err := newSnapshotHandle()
	if err != nil {
		return Snapshot{}, err
	}
	e.snapMu.Lock()
	if e.snapshots == nil {
		e.snapshots = map[string]etcdSnapshot{}
	}
	now := time.Now()
	for h, s := range e.snapshots {
		if !now.Before(s.expires) {
			delete(e.snapshots, h)
		}
	}
	e.snapshots[handle] = etcdSnapshot{rev: r.Header.GetRevision(), expires: now.Add(snapshotTTL(ttl))}
	e.snapMu.Unlock()
	return Snapshot{Revision: r.Header.GetRevision(), Handle: handle}, nil
}

func (e *Etcd) lookupEtcdSnapshot(handle string) (etcdSnapshot, error) {
	e.snapMu.Lock()
	defer e.snapMu.Unlock()
	s, ok := e.snapshots[handle]
	if !ok || !time.Now().Before(s.expires) {
		if ok {
			delete(e.snapshots, handle)
		}
		return etcdSnapshot{}, ErrSnapshotGone
	}
	return s, nil
}

func (e *Etcd) GetAt(ctx context.Context, snapshot Snapshot, key string) (Entry, bool, error) {
	if snapshot.Handle == "" {
		return Entry{}, false, ErrSnapshotGone
	}
	s, err := e.lookupEtcdSnapshot(snapshot.Handle)
	if err != nil {
		return Entry{}, false, err
	}
	if snapshot.Revision != 0 && snapshot.Revision != s.rev {
		return Entry{}, false, ErrSnapshotGone
	}
	r, err := retry(ctx, func(ctx context.Context) (*clientv3.GetResponse, error) {
		return e.c.Get(ctx, key, clientv3.WithRev(s.rev))
	})
	if err != nil {
		if err == rpctypes.ErrCompacted {
			return Entry{}, false, ErrSnapshotGone
		}
		return Entry{}, false, err
	}
	if len(r.Kvs) == 0 {
		return Entry{}, false, nil
	}
	kv := r.Kvs[0]
	return Entry{Key: string(kv.Key), Value: kv.Value, Rev: kv.ModRevision}, true, nil
}

func (e *Etcd) ListPage(ctx context.Context, snapshot Snapshot, prefix, afterExclusive string, limit, maxBytes int) ([]Entry, string, bool, error) {
	if snapshot.Handle == "" || limit < 1 {
		return nil, "", false, fmt.Errorf("invalid snapshot page")
	}
	s, err := e.lookupEtcdSnapshot(snapshot.Handle)
	if err != nil {
		return nil, "", false, err
	}
	start := prefix
	if afterExclusive != "" {
		start = afterExclusive + "\x00"
		if start < prefix {
			start = prefix
		}
	}
	opts := []clientv3.OpOption{
		clientv3.WithRev(s.rev),
		clientv3.WithRange(prefixEnd(prefix)),
		clientv3.WithSort(clientv3.SortByKey, clientv3.SortAscend),
		clientv3.WithLimit(int64(limit + 1)),
	}
	r, err := retry(ctx, func(ctx context.Context) (*clientv3.GetResponse, error) {
		return e.c.Get(ctx, start, opts...)
	})
	if err != nil {
		if err == rpctypes.ErrCompacted {
			return nil, "", false, ErrSnapshotGone
		}
		return nil, "", false, err
	}
	var out []Entry
	used := 0
	for _, kv := range r.Kvs {
		e := Entry{Key: string(kv.Key), Value: kv.Value, Rev: kv.ModRevision}
		cost := len(e.Key) + len(e.Value)
		if len(out) >= limit || (maxBytes > 0 && len(out) > 0 && used+cost > maxBytes) {
			return out, out[len(out)-1].Key, false, nil
		}
		out = append(out, e)
		used += cost
	}
	if r.More {
		if len(out) == 0 {
			return out, afterExclusive, false, nil
		}
		return out, out[len(out)-1].Key, false, nil
	}
	return out, "", true, nil
}

func (e *Etcd) EndSnapshot(_ context.Context, handle string) {
	e.snapMu.Lock()
	defer e.snapMu.Unlock()
	delete(e.snapshots, handle)
}

func (e *Etcd) Check(ctx context.Context, cmps []Cmp) (bool, error) {
	if len(cmps) > MaxTxnOps {
		return false, fmt.Errorf("transaction too large: %d compares", len(cmps))
	}
	cs := make([]clientv3.Cmp, len(cmps))
	for i, c := range cmps {
		cs[i] = clientv3.Compare(clientv3.ModRevision(c.Key), "=", c.Rev)
	}
	r, err := retry(ctx, func(ctx context.Context) (*clientv3.TxnResponse, error) {
		return e.c.Txn(ctx).If(cs...).Commit()
	})
	if err != nil {
		return false, err
	}
	return r.Succeeded, nil
}
