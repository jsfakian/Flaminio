package csi

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// testStateStore opens a store on a private test directory owned by the test
// user, without the production bootstrap; root-gated tests cover that path.
func testStateStore(t *testing.T, dir string) *stateStore {
	t.Helper()
	st, err := openTestStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func openTestStateStore(dir string) (*stateStore, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	st := &stateStore{dir: f, uid: uint32(os.Geteuid()), bootID: testOwnerBoot, namespace: testOwnerNS, witnesses: map[string]*os.File{}}
	if err = st.recoverLocked(); err != nil {
		return nil, errors.Join(err, st.closeFilesLocked())
	}
	return st, nil
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writePrivate(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestStateStoreAtomicWriteLayoutAndModes(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	var s unix.Stat_t
	if err := unix.Lstat(filepath.Join(dir, stateProfilesDir), &s); err != nil || s.Mode&07777 != 0700 || s.Mode&unix.S_IFMT != unix.S_IFDIR {
		t.Fatalf("profile directory %+v %v", s, err)
	}
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	if err := st.createOwner(stage); !errors.Is(err, errStateExists) {
		t.Fatalf("exclusive creation: %v", err)
	}
	key := filepath.Join(dir, ownerKey(stage.Path))
	want, _ := encodeOwner(stage)
	got, err := os.ReadFile(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("stored owner %s %v", got, err)
	}
	if err := unix.Lstat(key, &s); err != nil || s.Mode&07777 != 0600 || s.Nlink != 1 || s.Uid != uint32(os.Geteuid()) {
		t.Fatalf("owner file %+v %v", s, err)
	}
	if err := st.putProfile(testProfile(progressNone)); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, filepath.Join(dir, stateProfilesDir)); len(names) != 1 || names[0] != profileKey("vol-1", 7) {
		t.Fatalf("profile inventory %v", names)
	}
	if names := dirNames(t, dir); len(names) != 2 {
		t.Fatalf("temporary or extra entries remain: %v", names)
	}
	if st.records != 2 {
		t.Fatalf("record count %d", st.records)
	}
	got2, found, err := st.owner(stage.Path)
	if err != nil || !found || got2.Path != stage.Path {
		t.Fatalf("owner read %+v %v %v", got2, found, err)
	}
	if _, found, err := st.owner(stage.Path + "x"); found || err != nil {
		t.Fatalf("absent owner %v %v", found, err)
	}
	reopened := testStateStore(t, dir)
	if reopened.records != 2 {
		t.Fatalf("reopen count %d", reopened.records)
	}
}

// The temporary is exactly .tmp-<key>-<32 hex> and exclusively created: a
// pre-existing (foreign) temporary of that name blocks the write and is never
// opened, adopted or removed by the failing write; recovery removes it.
func TestStateStoreExactTemporaryNameAndPoison(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	entropy := bytes.Repeat([]byte{0xab}, 16)
	st.random = bytes.NewReader(entropy)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	tmp := filepath.Join(dir, ".tmp-"+ownerKey(stage.Path)+"-"+strings.Repeat("ab", 16))
	writePrivate(t, tmp, []byte("foreign"), 0600)
	if err := st.createOwner(stage); err == nil || !errors.Is(err, unix.EEXIST) {
		t.Fatalf("exact temporary collision: %v", err)
	}
	if b, err := os.ReadFile(tmp); err != nil || string(b) != "foreign" {
		t.Fatalf("foreign temporary changed: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ownerKey(stage.Path))); !os.IsNotExist(err) {
		t.Fatalf("record committed: %v", err)
	}
	if _, _, err := st.owner(stage.Path); !errors.Is(err, errStateUncertain) {
		t.Fatalf("poisoned store served a read: %v", err)
	}
	if err := st.putProfile(testProfile(progressNone)); !errors.Is(err, errStateUncertain) {
		t.Fatalf("poisoned store wrote: %v", err)
	}
	if _, err := st.ownerRecords(); !errors.Is(err, errStateUncertain) {
		t.Fatalf("poisoned store listed: %v", err)
	}
	st.random = nil
	if err := st.recover(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("recovery kept recognized temporary: %v", err)
	}
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	// A commit that cannot rename (no-replace creation over an existing key)
	// removes its own temporary and poisons the store.
	if err := os.Remove(filepath.Join(dir, ownerKey(stage.Path))); err != nil {
		t.Fatal(err)
	}
	st.records--
	if err := os.Mkdir(filepath.Join(dir, ownerKey(stage.Path)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := st.writeLocked(st.dir, ownerKey(stage.Path), []byte("{}"), true); err == nil {
		t.Fatal("no-replace commit replaced an existing name")
	}
	if names := dirNames(t, dir); len(names) != 2 {
		t.Fatalf("failed commit left a temporary: %v", names)
	}
	if err := st.recover(); err == nil {
		t.Fatal("recovery accepted a directory at a record key")
	}
	if _, _, err := st.owner(stage.Path); !errors.Is(err, errStateUncertain) {
		t.Fatalf("failed recovery cleared poison: %v", err)
	}
}

func TestStateStoreInventoryRefusesUnknownAndUnsafeEntries(t *testing.T) {
	stagePath := "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.flaminio.io/abc/globalmount"
	valid, _ := encodeOwner(testStageOwner(stagePath))
	key := ownerKey(stagePath)
	tmpName := ".tmp-" + key + "-0123456789abcdef0123456789abcdef"
	cases := map[string]func(t *testing.T, dir string){
		"unknown file":       func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, "notes"), nil, 0600) },
		"uppercase key":      func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, strings.ToUpper(key)), valid, 0600) },
		"key with extension": func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, key+".json"), valid, 0600) },
		"group-readable key": func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, key), valid, 0640) },
		"setuid key":         func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, key), valid, 0600|os.ModeSetuid) },
		"temporary bad mode": func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, tmpName), nil, 0644) },
		"oversized key": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, key), make([]byte, maxOwnerRecordBytes+1), 0600)
		},
		"oversized profile": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, stateProfilesDir, profileKey("v", 1)), make([]byte, maxProfileRecordBytes+1), 0600)
		},
		"owner in profiles": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, stateProfilesDir, key), valid, 0600)
		},
		"corrupt record": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, key), append(append([]byte(nil), valid...), ' '), 0600)
		},
		"record under other": func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, ownerKey("/other")), valid, 0600) },
		"lock in profiles": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, stateProfilesDir, stateLockName), nil, 0600)
		},
		"profiles not dir": func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, stateProfilesDir))
			writePrivate(t, filepath.Join(dir, stateProfilesDir), nil, 0600)
		},
		"profiles mode":       func(t *testing.T, dir string) { _ = os.Chmod(filepath.Join(dir, stateProfilesDir), 0750) },
		"lock mode":           func(t *testing.T, dir string) { writePrivate(t, filepath.Join(dir, stateLockName), nil, 0644) },
		"key directory":       func(t *testing.T, dir string) { _ = os.Mkdir(filepath.Join(dir, key), 0700) },
		"key fifo":            func(t *testing.T, dir string) { _ = unix.Mkfifo(filepath.Join(dir, key), 0600) },
		"temporary directory": func(t *testing.T, dir string) { _ = os.Mkdir(filepath.Join(dir, tmpName), 0700) },
		"key symlink": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, "..", "target"), valid, 0600)
			if err := os.Symlink(filepath.Join(dir, "..", "target"), filepath.Join(dir, key)); err != nil {
				t.Fatal(err)
			}
		},
		"key hardlink": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, key), valid, 0600)
			if err := os.Link(filepath.Join(dir, key), filepath.Join(dir, "..", "alias")); err != nil {
				t.Fatal(err)
			}
		},
		"temporary hardlink": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, tmpName), nil, 0600)
			if err := os.Link(filepath.Join(dir, tmpName), filepath.Join(dir, "..", "alias")); err != nil {
				t.Fatal(err)
			}
		},
		"dangling publication": func(t *testing.T, dir string) {
			p := testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", stagePath)
			b, _ := encodeOwner(p)
			writePrivate(t, filepath.Join(dir, ownerKey(p.Path)), b, 0600)
		},
		"too many temporaries": func(t *testing.T, dir string) {
			for i := range maxStateTemporaries + 1 {
				writePrivate(t, filepath.Join(dir, fmt.Sprintf(".tmp-%s-%032x", key, i)), nil, 0600)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := privateTestDir(t)
			if err := os.Mkdir(filepath.Join(dir, stateProfilesDir), 0700); err != nil {
				t.Fatal(err)
			}
			// A valid temporary must survive any refused inventory: cleanup follows validation.
			survivor := filepath.Join(dir, ".tmp-"+ownerKey("/survivor")+"-ffffffffffffffffffffffffffffffff")
			writePrivate(t, survivor, nil, 0600)
			setup(t, dir)
			before := dirNames(t, dir)
			if st, err := openTestStateStore(dir); err == nil {
				_ = st.Close()
				t.Fatal("unsafe inventory accepted")
			}
			if _, err := os.Stat(survivor); err != nil {
				t.Fatalf("cleanup ran before complete validation: %v", err)
			}
			if after := dirNames(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("refused inventory mutated: %v -> %v", before, after)
			}
		})
	}
}

func TestStateStoreCleanupRemovesOnlyRecognizedTemporaries(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	if err := st.putProfile(testProfile(progressNone)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	key := ownerKey(stage.Path)
	tmps := []string{
		filepath.Join(dir, ".tmp-"+key+"-0123456789abcdef0123456789abcdef"),
		filepath.Join(dir, ".tmp-"+ownerKey("/never")+"-0123456789abcdef0123456789abcdef"),
		filepath.Join(dir, stateProfilesDir, ".tmp-"+profileKey("vol-1", 7)+"-0123456789abcdef0123456789abcdef"),
	}
	for _, tmp := range tmps {
		writePrivate(t, tmp, []byte("partial {"), 0600)
	}
	reopened := testStateStore(t, dir)
	for _, tmp := range tmps {
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Fatalf("temporary %s survived: %v", tmp, err)
		}
	}
	if r, found, err := reopened.owner(stage.Path); err != nil || !found || r.Path != stage.Path {
		t.Fatalf("keyed record not preserved: %v %v", found, err)
	}
	if p, found, err := reopened.profile("vol-1", 7); err != nil || !found || p.InitializationProgress != progressNone {
		t.Fatalf("profile not preserved: %v %v", found, err)
	}
	// A temporary appearing while open (another writer) is refused, not adopted.
	writePrivate(t, tmps[0], nil, 0600)
	if _, err := reopened.ownerRecords(); err == nil {
		t.Fatal("listing ignored an uncommitted temporary")
	}
}

func TestStateStoreConditionalReplaceAndRetire(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	publish := testPublishOwner(filepath.Join(dir, "publish"), stage.Path)
	if err := st.createOwner(publish); err == nil {
		t.Fatal("publication without an owned stage")
	}
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	other := publish
	other.Volume = "vol-2"
	if err := st.createOwner(other); err == nil {
		t.Fatal("publication linked another volume's stage")
	}
	if err := st.createOwner(publish); err != nil {
		t.Fatal(err)
	}
	foreign := testStageOwner(filepath.Join(dir, "foreign"))
	foreign.Stage, foreign.BootID = foreign.Path, "7f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b"
	if err := st.createOwner(foreign); err == nil {
		t.Fatal("new owner recorded another boot")
	}
	foreign.BootID, foreign.MountNamespace = testOwnerBoot, mountNamespace{Device: 4, Inode: 1}
	if err := st.createOwner(foreign); err == nil {
		t.Fatal("new owner recorded another namespace")
	}
	bound := testBound(stage)
	if err := st.replaceOwner(stage, bound); err != nil {
		t.Fatal(err)
	}
	if err := st.replaceOwner(stage, bound); !errors.Is(err, errStateConflict) {
		t.Fatalf("stale replace: %v", err)
	}
	key := filepath.Join(dir, ownerKey(stage.Path))
	var before, after unix.Stat_t
	_ = unix.Lstat(key, &before)
	if err := st.replaceOwner(bound, bound); err != nil {
		t.Fatal(err)
	}
	_ = unix.Lstat(key, &after)
	if before.Ino != after.Ino {
		t.Fatal("identical replace rewrote the record")
	}
	changed := bound
	changed.Volume = "vol-2"
	if err := st.replaceOwner(bound, changed); err == nil {
		t.Fatal("identity change accepted")
	}
	if r, _, _ := st.owner(stage.Path); r.Volume != "vol-1" || r.Phase != phaseBound {
		t.Fatalf("refused replace wrote %+v", r)
	}
	if err := st.retireOwner(bound); err == nil {
		t.Fatal("bound owner retired")
	}
	removing := bound
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(bound, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.retireOwner(removing); err == nil {
		t.Fatal("stage retired under a linked publication")
	}
	if err := st.retireOwner(publish); err != nil {
		t.Fatal(err)
	}
	if err := st.retireOwner(publish); !errors.Is(err, errStateConflict) {
		t.Fatalf("absent retire: %v", err)
	}
	if err := st.retireOwner(removing); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, dir); len(names) != 1 || names[0] != stateProfilesDir || st.records != 0 {
		t.Fatalf("retired inventory %v %d", names, st.records)
	}
}

func TestStateStoreProfileMonotonicPersistence(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	if err := st.putProfile(testProfile(progressToolSucceeded)); err == nil {
		t.Fatal("absent profile skipped to tool success")
	}
	for _, p := range []incarnationProfile{testProfile(progressNone), testProfile(progressStarted), testProfile(progressStarted), testProfile(progressToolSucceeded)} {
		if err := st.putProfile(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []incarnationProfile{testProfile(progressNone), testProfile(progressStarted)} {
		if err := st.putProfile(p); err == nil {
			t.Fatalf("progress moved back to %s", p.InitializationProgress)
		}
	}
	got, found, err := st.profile("vol-1", 7)
	if err != nil || !found || got.InitializationProgress != progressToolSucceeded || got.Operation != testOperation {
		t.Fatalf("persisted profile %+v %v %v", got, found, err)
	}
	if _, found, err := st.profile("vol-1", 8); found || err != nil {
		t.Fatalf("other incarnation %v %v", found, err)
	}
	if st.records != 1 {
		t.Fatalf("profile count %d", st.records)
	}
}

func TestStateStoreRecordBound(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	st.records = maxStateRecords
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	if err := st.createOwner(stage); err == nil {
		t.Fatal("owner created beyond the record bound")
	}
	if err := st.putProfile(testProfile(progressNone)); err == nil {
		t.Fatal("profile created beyond the record bound")
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Fatalf("bounded refusal wrote %v", names)
	}
}

// witnessFixture creates a leaf through a pinned parent, like an exclusive pin,
// and returns a durable created owner and the pin that holds its witness.
func witnessFixture(t *testing.T, st *stateStore, dir string) (ownerRecord, *pinnedPath, *os.File) {
	t.Helper()
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Close() })
	created, err := createLeafDir(parent, "leaf", openBeneath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := statMountFile(created)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "leaf")
	r := testBound(testStageOwner(path))
	r.Stage, r.Created, r.LeafDev, r.LeafIno = path, true, id.Device.String(), id.Inode
	if err := st.createOwner(r); err != nil {
		t.Fatal(err)
	}
	pparent, err := duplicateFile(parent)
	if err != nil {
		t.Fatal(err)
	}
	return r, &pinnedPath{path: path, base: "leaf", parent: pparent, created: created, identity: id}, parent
}

func freshPin(t *testing.T, parent *os.File, path string) *pinnedPath {
	t.Helper()
	dup, err := duplicateFile(parent)
	if err != nil {
		t.Fatal(err)
	}
	p := &pinnedPath{path: path, base: filepath.Base(path), parent: dup}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestLeafWitnessBookkeepingAndRemoval(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	r, pin, parent := witnessFixture(t, st, work)
	defer pin.Close()
	wrong := r
	wrong.LeafIno++
	if err := st.holdWitness(wrong, pin); !errors.Is(err, errStateConflict) {
		t.Fatalf("witness held for an undurable record: %v", err)
	}
	if err := st.holdWitness(r, &pinnedPath{path: r.Path}); err == nil {
		t.Fatal("witness held without an original creation")
	}
	if err := st.holdWitness(r, pin); err != nil {
		t.Fatal(err)
	}
	if pin.created != nil || !st.heldWitness(r.Path) {
		t.Fatal("witness not transferred to bookkeeping")
	}
	if err := st.holdWitness(r, pin); err == nil {
		t.Fatal("witness held twice")
	}
	if err := st.removeWitnessedLeaf(r, freshPin(t, parent, r.Path)); err == nil {
		t.Fatal("leaf removed before a durable removing phase")
	}
	removing := r
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(r, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.retireOwner(removing); err == nil {
		t.Fatal("owner retired while its leaf witness is held")
	}
	if _, err := os.Stat(r.Path); err != nil {
		t.Fatalf("refusals removed leaf: %v", err)
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(r.Path); !os.IsNotExist(err) {
		t.Fatalf("witnessed leaf remains: %v", err)
	}
	if st.heldWitness(r.Path) {
		t.Fatal("witness retained after removal")
	}
	// Crash-after-unlink ABA: a recreated leaf, even with reused identity, is
	// never removed without the continuous original witness.
	if err := os.Mkdir(r.Path, 0750); err != nil {
		t.Fatal(err)
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path)); !errors.Is(err, errNoLeafWitness) {
		t.Fatalf("leaf removed without witness: %v", err)
	}
	if _, err := os.Stat(r.Path); err != nil {
		t.Fatalf("foreign leaf removed: %v", err)
	}
	if err := st.retireOwner(removing); err != nil {
		t.Fatal(err)
	}
}

func TestLeafWitnessRefusesSubstitutedLeaf(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	r, pin, parent := witnessFixture(t, st, work)
	defer pin.Close()
	if err := st.holdWitness(r, pin); err != nil {
		t.Fatal(err)
	}
	removing := r
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(r, removing); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(r.Path, r.Path+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.Path, 0750); err != nil {
		t.Fatal(err)
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path)); err == nil {
		t.Fatal("substituted leaf removed")
	}
	for _, p := range []string{r.Path, r.Path + "-original"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s removed: %v", p, err)
		}
	}
	if !st.heldWitness(r.Path) {
		t.Fatal("refused removal dropped the witness")
	}
	if err := st.releaseWitness(r.Path); err != nil || st.heldWitness(r.Path) {
		t.Fatalf("release: %v", err)
	}
	if err := st.retireOwner(removing); err != nil {
		t.Fatal(err)
	}
}

func TestStateStoreCloseReleasesWitnessesAndRefuses(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	r, pin, _ := witnessFixture(t, st, work)
	defer pin.Close()
	if err := st.holdWitness(r, pin); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st.heldWitness(r.Path) {
		t.Fatal("closed store retains witness")
	}
	if _, _, err := st.owner(r.Path); !errors.Is(err, errStateClosed) {
		t.Fatalf("closed store read: %v", err)
	}
}

func TestRootStateStoreUsesBootstrapLockAndRefusesAfterClose(t *testing.T) {
	_, root, state := rootPathFixture(t)
	s := rootPathSession(t, root, state)
	if _, err := openStateStore(&qualifiedSession{bootstrap: s.bootstrap}); !errors.Is(err, errUnqualifiedPaths) {
		t.Fatalf("unqualified store open: %v", err)
	}
	st, err := openStateStore(s)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	stage := testStageOwner(filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging/pv"))
	stage.Stage, stage.BootID, stage.MountNamespace = stage.Path, s.bootstrap.bootID, s.bootstrap.namespace
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	if err := st.putProfile(testProfile(progressNone)); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]uint32{filepath.Join(state, ownerKey(stage.Path)): 0600, filepath.Join(state, stateProfilesDir): 0700, filepath.Join(state, stateProfilesDir, profileKey("vol-1", 7)): 0600} {
		var s unix.Stat_t
		if err := unix.Lstat(path, &s); err != nil || s.Uid != 0 || s.Mode&07777 != mode {
			t.Fatalf("root state %s: %+v %v", path, s, err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRootPathsLockChild$", "-test.v")
	cmd.Env = append(os.Environ(), "FLAMINIO_CSI_LOCK_CHILD="+strconv.FormatBool(true), "FLAMINIO_CSI_LOCK_ROOT="+root, "FLAMINIO_CSI_LOCK_STATE="+state)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("second process acquired the store's lifetime lock: %s %v", out, err)
	}
	if second, err := openStateStore(s); err == nil {
		_ = second.Close()
		t.Fatal("second store opened under one lifetime lock")
	}
	foreign := filepath.Join(state, "foreign")
	writePrivate(t, foreign, nil, 0600)
	if err := st.recover(); err == nil {
		t.Fatal("unknown state entry accepted")
	}
	if _, _, err := st.owner(stage.Path); !errors.Is(err, errStateUncertain) {
		t.Fatalf("refused inventory left the store usable: %v", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if err := st.recover(); err != nil {
		t.Fatal(err)
	}
	if err := s.bootstrap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.owner(stage.Path); !errors.Is(err, errStateClosed) {
		t.Fatalf("store outlived its lifetime lock: %v", err)
	}
	if err := st.putProfile(testProfile(progressStarted)); !errors.Is(err, errStateClosed) {
		t.Fatalf("store wrote after lifetime lock release: %v", err)
	}
	if _, err := openStateStore(s); !errors.Is(err, errStateClosed) {
		t.Fatalf("store opened on a closed bootstrap: %v", err)
	}
}
