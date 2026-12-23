package csi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// openStateStore opens the private store of a qualified session. Its bootstrap
// holds the lifetime flock; the complete inventory is validated, recognized
// uncommitted temporaries are removed and both directories are fsynced before use.
func openStateStore(s *qualifiedSession) (_ *stateStore, err error) {
	if err = s.qualified(); err != nil {
		return nil, err
	}
	b := s.bootstrap
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.state == nil || b.lock == nil {
		return nil, errStateClosed
	}
	if b.stateOpen {
		return nil, errors.New("CSI state store already open for this lifetime lock")
	}
	dir, err := duplicateFile(b.state)
	if err != nil {
		return nil, err
	}
	// The production store is root-only: every entry must be owned by uid 0.
	st := &stateStore{boot: b, dir: dir, uid: 0, bootID: b.bootID, namespace: b.namespace, witnesses: map[string]*os.File{}}
	if err = st.recoverLocked(); err != nil {
		return nil, errors.Join(err, st.closeFilesLocked())
	}
	b.stateOpen = true
	return st, nil
}

func (st *stateStore) enter(allowFailed bool) (func(), error) {
	st.mu.Lock()
	unlock := st.mu.Unlock
	if st.boot != nil {
		st.boot.mu.Lock()
		unlock = func() { st.boot.mu.Unlock(); st.mu.Unlock() }
		if st.boot.closed {
			unlock()
			return nil, errStateClosed
		}
	}
	if st.closed {
		unlock()
		return nil, errStateClosed
	}
	if st.failed != nil && !allowFailed {
		unlock()
		return nil, fmt.Errorf("%w: %v", errStateUncertain, st.failed)
	}
	return unlock, nil
}

// recover revalidates the complete recoverable inventory after durability
// uncertainty, removes uncommitted temporaries and fsyncs both directories. Live
// operation/authority reconciliation remains the caller's (U6) obligation.
func (st *stateStore) recover() error {
	unlock, err := st.enter(true)
	if err != nil {
		return err
	}
	defer unlock()
	if err = st.recoverLocked(); err != nil {
		st.failed = err
	}
	return err
}

func (st *stateStore) Close() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil
	}
	st.closed = true
	if st.boot != nil {
		st.boot.mu.Lock()
		st.boot.stateOpen = false
		st.boot.mu.Unlock()
	}
	err := st.closeFilesLocked()
	for key, w := range st.witnesses {
		err = errors.Join(err, w.Close())
		delete(st.witnesses, key)
	}
	return err
}

func (st *stateStore) closeFilesLocked() error {
	var err error
	for _, f := range []*os.File{st.profiles, st.dir} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	st.profiles, st.dir = nil, nil
	return err
}

func checkPrivateEntry(s *unix.Stat_t, uid uint32, dir bool, limit int64) error {
	switch {
	case dir && (s.Mode&unix.S_IFMT != unix.S_IFDIR || s.Mode&07777 != 0700):
		return errors.New("state directory must be a 0700 directory")
	case !dir && (s.Mode&unix.S_IFMT != unix.S_IFREG || s.Mode&07777 != 0600 || s.Nlink != 1):
		return errors.New("state entry must be a 0600 single-link regular file")
	case s.Uid != uid:
		return errors.New("state entry has the wrong owner")
	case limit > 0 && s.Size > limit:
		return errors.New("state entry exceeds its record bound")
	}
	return nil
}

type stateInventory struct {
	keys, temporaries []string
	profiles, lock    bool
}

// scanState classifies a whole bounded directory without opening any entry.
// Unknown names and bad type, owner, mode, link count or size fail closed.
func (st *stateStore) scanState(dir *os.File, top bool) (inv stateInventory, err error) {
	f, err := openBeneath(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return inv, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	limit := int64(maxProfileRecordBytes)
	if top {
		limit = maxOwnerRecordBytes
	}
	for total := 0; ; {
		names, readErr := f.Readdirnames(256)
		total += len(names)
		if total > maxStateRecords+maxStateTemporaries+2 {
			return inv, errors.New("state inventory exceeds its bound")
		}
		for _, name := range names {
			var s unix.Stat_t
			if err = unix.Fstatat(int(dir.Fd()), name, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return inv, fmt.Errorf("stat state entry %q: %w", name, err)
			}
			switch {
			case top && name == stateLockName:
				inv.lock, err = true, checkPrivateEntry(&s, st.uid, false, 0)
			case top && name == stateProfilesDir:
				inv.profiles, err = true, checkPrivateEntry(&s, st.uid, true, 0)
			case stateKeyName(name):
				inv.keys, err = append(inv.keys, name), checkPrivateEntry(&s, st.uid, false, limit)
			case stateTemporaryName(name):
				inv.temporaries, err = append(inv.temporaries, name), checkPrivateEntry(&s, st.uid, false, limit)
			default:
				err = errors.New("unknown entry")
			}
			if err != nil {
				return inv, fmt.Errorf("state entry %q: %w", name, err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return inv, nil
		}
		if readErr != nil {
			return inv, fmt.Errorf("list state directory: %w", readErr)
		}
	}
}

// recoverLocked validates both complete inventories and every record before it
// unlinks any recognized temporary; keyed records are never removed or adopted here.
func (st *stateStore) recoverLocked() error {
	top, err := st.scanState(st.dir, true)
	if err != nil {
		return err
	}
	if st.boot != nil && !top.lock {
		return errors.New("state directory lacks the lifetime lock")
	}
	// Validate the top directory completely before creating profiles/ (79-U5b-R1-N).
	if len(top.keys) > maxStateRecords || len(top.temporaries) > maxStateTemporaries {
		return errors.New("state inventory exceeds its record or temporary bound")
	}
	owners := make(map[string]ownerRecord, len(top.keys))
	for _, key := range top.keys {
		b, _, err := st.readLocked(st.dir, key, maxOwnerRecordBytes)
		if err != nil {
			return err
		}
		if owners[key], err = decodeOwner(key, b); err != nil {
			return fmt.Errorf("owner %s: %w", key, err)
		}
	}
	if err = checkOwnerLinks(owners); err != nil {
		return err
	}
	if st.profiles != nil {
		err = st.profiles.Close()
		st.profiles = nil
		if err != nil {
			return err
		}
	}
	if !top.profiles {
		if err = unix.Mkdirat(int(st.dir.Fd()), stateProfilesDir, 0700); err != nil {
			return fmt.Errorf("create profile directory: %w", err)
		}
	}
	if st.profiles, err = openBeneath(st.dir, stateProfilesDir, unix.O_RDONLY|unix.O_DIRECTORY, 0); err != nil {
		return err
	}
	if !top.profiles {
		if err = unix.Fchmod(int(st.profiles.Fd()), 0700); err != nil {
			return err
		}
	}
	var s unix.Stat_t
	if err = unix.Fstat(int(st.profiles.Fd()), &s); err != nil {
		return err
	}
	if err = checkPrivateEntry(&s, st.uid, true, 0); err != nil {
		return fmt.Errorf("profile directory: %w", err)
	}
	profiles, err := st.scanState(st.profiles, false)
	if err != nil {
		return err
	}
	records := len(top.keys) + len(profiles.keys)
	if records > maxStateRecords || len(top.temporaries)+len(profiles.temporaries) > maxStateTemporaries {
		return errors.New("state inventory exceeds its record or temporary bound")
	}
	for _, key := range profiles.keys {
		b, _, err := st.readLocked(st.profiles, key, maxProfileRecordBytes)
		if err != nil {
			return err
		}
		if _, err = decodeProfile(key, b); err != nil {
			return fmt.Errorf("profile %s: %w", key, err)
		}
	}
	for _, c := range []struct {
		dir   *os.File
		names []string
		limit int64
	}{{st.dir, top.temporaries, maxOwnerRecordBytes}, {st.profiles, profiles.temporaries, maxProfileRecordBytes}} {
		for _, name := range c.names {
			if err = unix.Fstatat(int(c.dir.Fd()), name, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if err = checkPrivateEntry(&s, st.uid, false, c.limit); err != nil {
				return err
			}
			if err = unix.Unlinkat(int(c.dir.Fd()), name, 0); err != nil {
				return fmt.Errorf("remove uncommitted state temporary: %w", err)
			}
		}
	}
	if err = st.profiles.Sync(); err != nil {
		return fmt.Errorf("sync profile directory: %w", err)
	}
	if err = st.dir.Sync(); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	st.records, st.failed = records, nil
	return nil
}

// checkOwnerLinks requires each publication to link an existing stage owner of
// the same volume incarnation.
func checkOwnerLinks(owners map[string]ownerRecord) error {
	for _, r := range owners {
		if r.Kind != volumePublishPath {
			continue
		}
		stage, ok := owners[ownerKey(r.Stage)]
		if !ok || stage.Kind != volumeStagePath || stage.Volume != r.Volume || stage.FirstEpoch != r.FirstEpoch {
			return fmt.Errorf("publication %q does not link an owned stage of its volume", r.Path)
		}
	}
	return nil
}

func (st *stateStore) readLocked(dir *os.File, key string, limit int64) (_ []byte, found bool, err error) {
	f, err := openBeneath(dir, key, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var s unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &s); err != nil {
		return nil, false, err
	}
	if err = checkPrivateEntry(&s, st.uid, false, limit); err != nil {
		return nil, false, fmt.Errorf("state record %s: %w", key, err)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > limit {
		return nil, false, fmt.Errorf("state record %s exceeds its bound", key)
	}
	return b, true, nil
}

// writeLocked persists data under key: exclusive temporary, exact mode check,
// write, fsync, rename (no-replace for creation) and directory fsync. Any failure
// poisons the store: after rename the old or new record may survive.
func (st *stateStore) writeLocked(dir *os.File, key string, data []byte, create bool) (err error) {
	defer func() {
		if err != nil {
			st.failed = err
		}
	}()
	random := make([]byte, 16)
	source := st.random
	if source == nil {
		source = rand.Reader
	}
	if _, err = io.ReadFull(source, random); err != nil {
		return err
	}
	tmp := ".tmp-" + key + "-" + hex.EncodeToString(random)
	f, err := openBeneath(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create state temporary: %w", err)
	}
	renamed := false
	defer func() {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
		if !renamed {
			if rmErr := unix.Unlinkat(int(dir.Fd()), tmp, 0); rmErr != nil {
				err = errors.Join(err, fmt.Errorf("remove state temporary: %w", rmErr))
			}
		}
	}()
	if err = unix.Fchmod(int(f.Fd()), 0600); err != nil {
		return err
	}
	var s unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &s); err != nil {
		return err
	}
	if err = checkPrivateEntry(&s, st.uid, false, 0); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return fmt.Errorf("write state temporary: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync state temporary: %w", err)
	}
	err, f = f.Close(), nil
	if err != nil {
		return err
	}
	if create {
		err = unix.Renameat2(int(dir.Fd()), tmp, int(dir.Fd()), key, unix.RENAME_NOREPLACE)
	} else {
		err = unix.Renameat(int(dir.Fd()), tmp, int(dir.Fd()), key)
	}
	if err != nil {
		return fmt.Errorf("commit state record: %w", err)
	}
	renamed = true
	if err = dir.Sync(); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	return nil
}

func (st *stateStore) ownerLocked(path string) (ownerRecord, []byte, bool, error) {
	key := ownerKey(path)
	b, found, err := st.readLocked(st.dir, key, maxOwnerRecordBytes)
	if err != nil || !found {
		return ownerRecord{}, nil, false, err
	}
	r, err := decodeOwner(key, b)
	if err != nil {
		return ownerRecord{}, nil, false, fmt.Errorf("owner %s: %w", key, err)
	}
	return r, b, true, nil
}

// expectOwnerLocked requires the stored record to be exactly the caller's view.
func (st *stateStore) expectOwnerLocked(path string, want []byte) error {
	_, current, found, err := st.ownerLocked(path)
	if err != nil {
		return err
	}
	if !found || !bytes.Equal(current, want) {
		return errStateConflict
	}
	return nil
}

// owner returns the validated record at a canonical path: evidence, not authority.
func (st *stateStore) owner(path string) (ownerRecord, bool, error) {
	unlock, err := st.enter(false)
	if err != nil {
		return ownerRecord{}, false, err
	}
	defer unlock()
	if err = canonicalCSIPath(path); err != nil {
		return ownerRecord{}, false, err
	}
	r, _, found, err := st.ownerLocked(path)
	return r, found, err
}

func (st *stateStore) ownersLocked() (map[string]ownerRecord, error) {
	inv, err := st.scanState(st.dir, true)
	if err != nil {
		return nil, err
	}
	if len(inv.temporaries) != 0 {
		return nil, errors.New("uncommitted state temporary requires recovery")
	}
	owners := make(map[string]ownerRecord, len(inv.keys))
	for _, key := range inv.keys {
		b, found, err := st.readLocked(st.dir, key, maxOwnerRecordBytes)
		if err != nil || !found {
			return nil, errors.Join(err, errors.New("state record changed during listing"))
		}
		if owners[key], err = decodeOwner(key, b); err != nil {
			return nil, fmt.Errorf("owner %s: %w", key, err)
		}
	}
	return owners, checkOwnerLinks(owners)
}

// ownerRecords lists every validated path record, so reconciliation can scan all
// stages and publications of a volume; any invalid entry fails the whole listing.
func (st *stateStore) ownerRecords() ([]ownerRecord, error) {
	unlock, err := st.enter(false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	owners, err := st.ownersLocked()
	if err != nil {
		return nil, err
	}
	out := make([]ownerRecord, 0, len(owners))
	for _, r := range owners {
		out = append(out, r)
	}
	return out, nil
}

// createOwner exclusively persists a new reserved_unbound owner for this boot and
// namespace. A publication must link an existing stage owner of its volume
// incarnation that it may publish (checkPublicationStage).
func (st *stateStore) createOwner(r ownerRecord) error {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	r = r.normalized()
	data, err := encodeOwner(r)
	if err != nil {
		return err
	}
	if r.BootID != st.bootID || r.MountNamespace != st.namespace {
		return errors.New("new owner must record the current boot and mount namespace")
	}
	if r.Phase != phaseReservedUnbound {
		return errors.New("new owner starts reserved_unbound")
	}
	if _, _, found, err := st.ownerLocked(r.Path); err != nil {
		return err
	} else if found {
		return errStateExists
	}
	if r.Kind == volumePublishPath {
		stage, _, found, err := st.ownerLocked(r.Stage)
		if err != nil {
			return err
		}
		if !found || checkOwnerLinks(map[string]ownerRecord{ownerKey(r.Stage): stage, ownerKey(r.Path): r}) != nil {
			return errors.New("publication must link an owned stage of its volume incarnation")
		}
		if err = checkPublicationStage(r, stage); err != nil {
			return err
		}
	}
	if st.records >= maxStateRecords {
		return errors.New("state record bound reached")
	}
	if err = st.writeLocked(st.dir, ownerKey(r.Path), data, true); err != nil {
		return err
	}
	st.records++
	return nil
}

// replaceOwner commits next only if the stored record is exactly prev and next is
// an allowed successor; an identical record is not rewritten. A publication
// becomes bound only on a stage it may publish (checkPublicationStage).
func (st *stateStore) replaceOwner(prev, next ownerRecord) error {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	prev, next = prev.normalized(), next.normalized()
	want, err := encodeOwner(prev)
	if err != nil {
		return err
	}
	data, err := encodeOwner(next)
	if err != nil {
		return err
	}
	if err = st.expectOwnerLocked(prev.Path, want); err != nil {
		return err
	}
	if err = checkOwnerSuccessor(prev, next, st.bootID, st.namespace); err != nil {
		return err
	}
	if next.Kind == volumePublishPath && prev.Phase == phaseReservedUnbound && next.Phase != phaseReservedUnbound && next.Phase != phaseRemoving {
		stage, _, found, err := st.ownerLocked(next.Stage)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("publication must link an owned stage of its volume incarnation")
		}
		if err = checkPublicationStage(next, stage); err != nil {
			return err
		}
	}
	if bytes.Equal(want, data) {
		return nil
	}
	return st.writeLocked(st.dir, ownerKey(next.Path), data, false)
}

// retireOwner removes path state the caller verified complete: only an unbound
// intent or a removing owner, with no held leaf witness and no linked publication.
func (st *stateStore) retireOwner(prev ownerRecord) (err error) {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	prev = prev.normalized()
	want, err := encodeOwner(prev)
	if err != nil {
		return err
	}
	key := ownerKey(prev.Path)
	if err = st.expectOwnerLocked(prev.Path, want); err != nil {
		return err
	}
	switch {
	case prev.Phase != phaseReservedUnbound && prev.Phase != phaseRemoving:
		return errors.New("only unbound or removing owners can be retired")
	case st.witnesses[key] != nil:
		return errors.New("created leaf witness still held; remove or release it first")
	}
	if prev.Kind == volumeStagePath {
		owners, err := st.ownersLocked()
		if err != nil {
			return err
		}
		for _, r := range owners {
			if r.Kind == volumePublishPath && r.Stage == prev.Path {
				return errors.New("stage still has a linked publication")
			}
		}
	}
	defer func() {
		if err != nil {
			st.failed = err
		}
	}()
	if err = unix.Unlinkat(int(st.dir.Fd()), key, 0); err != nil {
		return fmt.Errorf("retire owner: %w", err)
	}
	st.records--
	if err = st.dir.Sync(); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	return nil
}

// profile returns the corroborating cache of one incarnation; it is never a grant.
func (st *stateStore) profile(volume string, firstEpoch uint64, lid string) (incarnationProfile, bool, error) {
	unlock, err := st.enter(false)
	if err != nil {
		return incarnationProfile{}, false, err
	}
	defer unlock()
	return st.profileLocked(volume, firstEpoch, lid)
}

func (st *stateStore) profileLocked(volume string, firstEpoch uint64, lid string) (incarnationProfile, bool, error) {
	key := profileKey(volume, firstEpoch, lid)
	b, found, err := st.readLocked(st.profiles, key, maxProfileRecordBytes)
	if err != nil || !found {
		return incarnationProfile{}, false, err
	}
	p, err := decodeProfile(key, b)
	if err != nil {
		return incarnationProfile{}, false, fmt.Errorf("profile %s: %w", key, err)
	}
	return p, true, nil
}

// putProfile records a profile or its next monotonic progress step. There is no
// profile removal: history outlives path retirement.
func (st *stateStore) putProfile(next incarnationProfile) error {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := encodeProfile(next)
	if err != nil {
		return err
	}
	prev, found, err := st.profileLocked(next.Volume, next.FirstEpoch, next.LegacyIncarnation)
	if err != nil {
		return err
	}
	var current *incarnationProfile
	if found {
		current = &prev
	} else if st.records >= maxStateRecords {
		return errors.New("state record bound reached")
	}
	write, err := checkProfileSuccessor(current, next)
	if err != nil || !write {
		return err
	}
	if err = st.writeLocked(st.profiles, profileKey(next.Volume, next.FirstEpoch, next.LegacyIncarnation), data, !found); err != nil {
		return err
	}
	if !found {
		st.records++
	}
	return nil
}

func (st *stateStore) checkWitness(r ownerRecord, w *os.File) error {
	ws, err := statMountFile(w)
	if err != nil {
		return err
	}
	wantFile := r.Kind == volumePublishPath && r.block()
	if ws.Device.String() != r.LeafDev || ws.Inode != r.LeafIno || wantFile != ws.Mode.IsRegular() || !wantFile && !ws.Mode.IsDir() {
		return errors.New("created leaf witness does not match the recorded leaf")
	}
	return nil
}

// holdWitness takes the original exclusive-creation witness of p into volatile
// bookkeeping after the created leaf's evidence is durable in r. It is never
// reconstructed after a restart: without it the leaf is preserved.
func (st *stateStore) holdWitness(r ownerRecord, p *pinnedPath) error {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	r = r.normalized()
	want, err := encodeOwner(r)
	if err != nil {
		return err
	}
	key := ownerKey(r.Path)
	if err = st.expectOwnerLocked(r.Path, want); err != nil {
		return err
	}
	switch {
	case p == nil || p.created == nil || p.path != r.Path:
		return errors.New("pinned path has no original created-leaf witness")
	case !r.Created:
		return errors.New("owner does not record a created leaf")
	case r.Phase == phaseRemoving:
		return errors.New("a removing owner cannot take a created-leaf witness")
	case st.witnesses[key] != nil:
		return errors.New("created leaf witness already held")
	}
	if err = st.checkWitness(r, p.created); err != nil {
		return err
	}
	st.witnesses[key] = p.takeCreatedWitness()
	return nil
}

func (st *stateStore) heldWitness(path string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.witnesses[ownerKey(path)] != nil
}

// releaseWitness gives up the witness; its leaf can then only be preserved.
func (st *stateStore) releaseWitness(path string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := ownerKey(path)
	w := st.witnesses[key]
	if w == nil {
		return nil
	}
	delete(st.witnesses, key)
	return w.Close()
}

// removeWitnessedLeaf unlinks a plugin-created leaf only with its continuous
// original witness, a durable removing owner that records it, and a no-follow
// parent-relative match of witness and name (79-U5a-R1-6). Any mismatch or a
// missing witness preserves the leaf. Once the checks pass, the fresh pin's root
// reference is consumed (closed) before removal is tried, whatever its outcome.
func (st *stateStore) removeWitnessedLeaf(r ownerRecord, p *pinnedPath) error {
	unlock, err := st.enter(false)
	if err != nil {
		return err
	}
	defer unlock()
	r = r.normalized()
	want, err := encodeOwner(r)
	if err != nil {
		return err
	}
	key := ownerKey(r.Path)
	if err = st.expectOwnerLocked(r.Path, want); err != nil {
		return err
	}
	w := st.witnesses[key]
	switch {
	case r.Phase != phaseRemoving || !r.Created:
		return errors.New("leaf removal requires a durable removing owner of a created leaf")
	case w == nil:
		return errNoLeafWitness
	case p == nil || p.parent == nil || p.created != nil || p.path != r.Path:
		return errors.New("leaf removal requires a fresh pin of the owner path")
	}
	if err = st.checkWitness(r, w); err != nil {
		return err
	}
	if err = p.closeRoot(); err != nil {
		return err
	}
	p.created = w
	err = p.removeCreatedLeaf()
	p.created = nil
	if err != nil {
		return err
	}
	delete(st.witnesses, key)
	err = w.Close()
	parent, openErr := openBeneath(p.parent, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	return errors.Join(err, parent.Sync(), parent.Close())
}
