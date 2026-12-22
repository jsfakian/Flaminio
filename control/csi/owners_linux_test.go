package csi

import (
	"bytes"
	"encoding/json"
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

// unboundOf is r's reserved_unbound intent: the same operation and evidence
// without a device tuple.
func unboundOf(r ownerRecord) ownerRecord {
	r.Phase = phaseReservedUnbound
	r.DaemonInstance, r.AttachGeneration, r.DevicePath, r.DeviceRdev, r.DeviceDiskseq = nil, nil, nil, nil, nil
	return r
}

// createOwnerAt creates r's unbound intent (a new owner starts reserved_unbound)
// and moves it forward to r.
func createOwnerAt(t *testing.T, st *stateStore, r ownerRecord) {
	t.Helper()
	if err := st.createOwner(unboundOf(r)); err != nil {
		t.Fatal(err)
	}
	if r.Phase != phaseReservedUnbound {
		if err := st.replaceOwner(unboundOf(r), r); err != nil {
			t.Fatal(err)
		}
	}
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
	if names := dirNames(t, filepath.Join(dir, stateProfilesDir)); len(names) != 1 || names[0] != profileKey("vol-1", 7, "") {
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
			writePrivate(t, filepath.Join(dir, stateProfilesDir, profileKey("v", 1, "")), make([]byte, maxProfileRecordBytes+1), 0600)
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
		filepath.Join(dir, stateProfilesDir, ".tmp-"+profileKey("vol-1", 7, "")+"-0123456789abcdef0123456789abcdef"),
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
	if p, found, err := reopened.profile("vol-1", 7, ""); err != nil || !found || p.InitializationProgress != progressNone {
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
	bound := testBound(stage)
	if err := st.replaceOwner(stage, bound); err != nil {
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
	got, found, err := st.profile("vol-1", 7, "")
	if err != nil || !found || got.InitializationProgress != progressToolSucceeded || got.Operation != testOperation {
		t.Fatalf("persisted profile %+v %v %v", got, found, err)
	}
	if _, found, err := st.profile("vol-1", 8, ""); found || err != nil {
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
	createOwnerAt(t, st, r)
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
	for path, mode := range map[string]uint32{filepath.Join(state, ownerKey(stage.Path)): 0600, filepath.Join(state, stateProfilesDir): 0700, filepath.Join(state, stateProfilesDir, profileKey("vol-1", 7, "")): 0600} {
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

// --- Independent U5b regression checks (test engineer). ---

func testTmpName(key string, fill byte) string {
	return ".tmp-" + key + "-" + strings.Repeat(string("0123456789abcdef"[fill&15]), 32)
}

func readFileOrNil(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A crash at each step of a write (temporary created, written, fsynced, renamed,
// directory fsynced) leaves one of these on-disk states. Reopening (open runs the
// same recovery as recover()) keeps exactly the committed keyed record (old or
// new), never adopts a temporary's bytes, removes the recognized temporary and
// leaves a usable store.
func TestStateStoreCrashPointsRecoverCommittedRecordOnly(t *testing.T) {
	type state struct {
		key, tmp []byte // nil = absent
	}
	oldOwner := testStageOwner("/s/stage")
	oldOwner.Stage = oldOwner.Path
	newOwner := testBound(oldOwner)
	oldB, newB := mustEncodeOwner(t, oldOwner), mustEncodeOwner(t, newOwner)
	oldP, _ := encodeProfile(testProfile(progressNone))
	newP, _ := encodeProfile(testProfile(progressStarted))
	for _, c := range []struct {
		name    string
		profile bool
		disk    state
		want    []byte
	}{
		{"create: temporary created", false, state{nil, []byte{}}, nil},
		{"create: temporary partly written", false, state{nil, newB[:len(newB)/2]}, nil},
		{"create: temporary complete and fsynced", false, state{nil, newB}, nil},
		{"create: renamed, directory not fsynced", false, state{newB, nil}, newB},
		{"replace: temporary created", false, state{oldB, []byte{}}, oldB},
		{"replace: temporary partly written", false, state{oldB, newB[:10]}, oldB},
		{"replace: temporary complete and fsynced", false, state{oldB, newB}, oldB},
		{"replace: rename lost", false, state{oldB, nil}, oldB},
		{"replace: renamed", false, state{newB, nil}, newB},
		{"profile create: temporary complete", true, state{nil, newP}, nil},
		{"profile step: temporary complete", true, state{oldP, newP}, oldP},
		{"profile step: renamed", true, state{newP, nil}, newP},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := privateTestDir(t)
			if err := os.Mkdir(filepath.Join(dir, stateProfilesDir), 0700); err != nil {
				t.Fatal(err)
			}
			sub, key := dir, ownerKey(oldOwner.Path)
			if c.profile {
				sub, key = filepath.Join(dir, stateProfilesDir), profileKey("vol-1", 7, "")
			}
			if c.disk.key != nil {
				writePrivate(t, filepath.Join(sub, key), c.disk.key, 0600)
			}
			tmp := filepath.Join(sub, testTmpName(key, 7))
			if c.disk.tmp != nil {
				writePrivate(t, tmp, c.disk.tmp, 0600)
			}
			st := testStateStore(t, dir)
			if got := readFileOrNil(t, filepath.Join(sub, key)); !bytes.Equal(got, c.want) {
				t.Fatalf("recovered record %s, want %s", got, c.want)
			}
			if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
				t.Fatalf("temporary survived recovery: %v", err)
			}
			if c.profile {
				p, found, err := st.profile("vol-1", 7, "")
				if err != nil || found != (c.want != nil) || found && p.InitializationProgress == progressStarted != bytes.Equal(c.want, newP) {
					t.Fatalf("profile after recovery %+v %v %v", p, found, err)
				}
				return
			}
			r, found, err := st.owner(oldOwner.Path)
			if err != nil || found != (c.want != nil) || found && !bytes.Equal(mustEncodeOwner(t, r), c.want) {
				t.Fatalf("owner after recovery %+v %v %v", r, found, err)
			}
			// The store is usable: the interrupted write can be redone exactly once.
			if !found {
				if err := st.createOwner(oldOwner); err != nil {
					t.Fatal(err)
				}
				return
			}
			if bytes.Equal(c.want, oldB) {
				if err := st.replaceOwner(oldOwner, newOwner); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.replaceOwner(oldOwner, newOwner); !errors.Is(err, errStateConflict) {
				t.Fatalf("stale replace after recovery: %v", err)
			}
		})
	}
}

// recover() on an open, poisoned store behaves like reopen: the crash residue of
// a failed write (here a leftover temporary holding complete next bytes) is
// removed, never committed, and the store becomes usable again.
func TestStateStoreRecoverDoesNotAdoptTemporary(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	bound := testBound(stage)
	tmp := filepath.Join(dir, testTmpName(ownerKey(stage.Path), 3))
	writePrivate(t, tmp, mustEncodeOwner(t, bound), 0600)
	st.random = bytes.NewReader(bytes.Repeat([]byte{0x33}, 16)) // collides with tmp
	if err := st.replaceOwner(stage, bound); err == nil {
		t.Fatal("write over an existing exact temporary succeeded")
	}
	if err := st.recover(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temporary survived: %v", err)
	}
	r, found, err := st.owner(stage.Path)
	if err != nil || !found || r.Phase != phaseReservedUnbound {
		t.Fatalf("recover adopted temporary bytes: %+v %v %v", r, found, err)
	}
}

// Any failed mutation poisons, even one that fails before touching the disk;
// the profile directory's writes poison too; recover() clears it.
func TestStateStorePoisonOnEveryFailedMutation(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	st.random = bytes.NewReader(make([]byte, 15)) // entropy fails before any file exists
	if err := st.createOwner(stage); err == nil {
		t.Fatal("write without temporary-name entropy succeeded")
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Fatalf("failed write left %v", names)
	}
	if _, _, err := st.profile("vol-1", 7, ""); !errors.Is(err, errStateUncertain) {
		t.Fatalf("entropy failure did not poison: %v", err)
	}
	for name, op := range map[string]func() error{
		"replace": func() error { return st.replaceOwner(stage, testBound(stage)) },
		"retire":  func() error { return st.retireOwner(stage) },
		"hold": func() error {
			return st.holdWitness(stage, &pinnedPath{path: stage.Path})
		},
		"remove leaf": func() error { return st.removeWitnessedLeaf(stage, &pinnedPath{path: stage.Path}) },
	} {
		if err := op(); !errors.Is(err, errStateUncertain) {
			t.Errorf("poisoned %s: %v", name, err)
		}
	}
	st.random = nil
	if err := st.recover(); err != nil {
		t.Fatal(err)
	}
	if err := st.createOwner(stage); err != nil {
		t.Fatal(err)
	}
	// A profile-directory commit failure poisons as well.
	pkey := profileKey("vol-1", 7, "")
	ptmp := filepath.Join(dir, stateProfilesDir, testTmpName(pkey, 5))
	writePrivate(t, ptmp, []byte("x"), 0600)
	st.random = bytes.NewReader(bytes.Repeat([]byte{0x55}, 16))
	if err := st.putProfile(testProfile(progressNone)); err == nil {
		t.Fatal("profile write over an exact temporary succeeded")
	}
	if b := readFileOrNil(t, ptmp); string(b) != "x" {
		t.Fatalf("foreign profile temporary changed: %q", b)
	}
	if _, _, err := st.owner(stage.Path); !errors.Is(err, errStateUncertain) {
		t.Fatalf("profile write failure did not poison: %v", err)
	}
	st.random = nil
	if err := st.recover(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(ptmp); !os.IsNotExist(err) {
		t.Fatalf("recovery kept profile temporary: %v", err)
	}
	if _, found, err := st.profile("vol-1", 7, ""); found || err != nil {
		t.Fatalf("failed profile write committed: %v %v", found, err)
	}
}

// Corrupt state is never overwritten, adopted or removed: every reader and
// writer of that key, and every listing, refuses, and its bytes stay intact.
func TestStateStoreNeverOverwritesCorruptRecords(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	key := filepath.Join(dir, ownerKey(stage.Path))
	corrupt := append(mustEncodeOwner(t, stage), '\n')
	writePrivate(t, key, corrupt, 0600)
	if _, _, err := st.owner(stage.Path); err == nil {
		t.Fatal("corrupt owner read")
	}
	if _, err := st.ownerRecords(); err == nil {
		t.Fatal("listing ignored a corrupt owner")
	}
	if err := st.createOwner(stage); err == nil {
		t.Fatal("owner created over corrupt state")
	}
	if err := st.replaceOwner(stage, testBound(stage)); err == nil {
		t.Fatal("corrupt owner replaced")
	}
	if err := st.retireOwner(stage); err == nil {
		t.Fatal("corrupt owner retired")
	}
	if got := readFileOrNil(t, key); !bytes.Equal(got, corrupt) {
		t.Fatalf("corrupt owner changed: %q", got)
	}
	pkey := filepath.Join(dir, stateProfilesDir, profileKey("vol-1", 7, ""))
	pcorrupt := []byte(`{"schema":1}`)
	writePrivate(t, pkey, pcorrupt, 0600)
	if _, _, err := st.profile("vol-1", 7, ""); err == nil {
		t.Fatal("corrupt profile read")
	}
	for _, p := range []incarnationProfile{testProfile(progressNone), testProfile(progressStarted)} {
		if err := st.putProfile(p); err == nil {
			t.Fatal("profile written over corrupt state")
		}
	}
	if got := readFileOrNil(t, pkey); !bytes.Equal(got, pcorrupt) {
		t.Fatalf("corrupt profile changed: %q", got)
	}
	if err := st.recover(); err == nil {
		t.Fatal("recovery accepted corrupt records")
	}
	if got := readFileOrNil(t, key); !bytes.Equal(got, corrupt) {
		t.Fatalf("recovery changed corrupt owner: %q", got)
	}
}

// ownerOfSize pads mount evidence so the canonical owner is exactly n bytes.
func ownerOfSize(t *testing.T, path string, n int) ownerRecord {
	t.Helper()
	r := testStageOwner(path)
	r.Stage, r.MountID, r.MountRoot, r.MountFS, r.SourceIno = path, 41, "/", "ext4", 2
	r.MountOptions = []string{}
	base := len(mustEncodeOwner(t, r))
	for need := n - base; need > 0; {
		// Each further option costs its length plus two quotes and a comma.
		l := min(maxEvidenceBytes, need-3)
		if len(r.MountOptions) == 0 {
			l = min(maxEvidenceBytes, need-2)
		}
		if l < 1 {
			t.Fatalf("cannot pad to %d", n)
		}
		r.MountOptions = append(r.MountOptions, strings.Repeat("o", l))
		need = n - len(mustEncodeOwner(t, r))
	}
	if got := len(mustEncodeOwner(t, r)); got != n {
		t.Fatalf("padded owner is %d bytes, want %d", got, n)
	}
	return r
}

// The 64 KiB owner bound is inclusive at every layer: encode, write, inventory
// scan, read and decode accept exactly 65536 bytes and refuse one more.
func TestStateStoreOwnerSizeBoundIsExact(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	r := ownerOfSize(t, filepath.Join(dir, "stage"), maxOwnerRecordBytes)
	if err := st.createOwner(r); err != nil {
		t.Fatalf("exactly 64 KiB owner refused: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = testStateStore(t, dir)
	if got, found, err := st.owner(r.Path); err != nil || !found || len(got.MountOptions) != len(r.MountOptions) {
		t.Fatalf("exactly 64 KiB owner unreadable: %v %v", found, err)
	}
	if list, err := st.ownerRecords(); err != nil || len(list) != 1 {
		t.Fatalf("exactly 64 KiB owner unlisted: %v", err)
	}
	over := r
	over.MountOptions = append(append([]string(nil), r.MountOptions...), "")
	over.MountOptions[len(over.MountOptions)-1] = "o"
	if b, err := json.Marshal(over.normalized()); err != nil || len(b) <= maxOwnerRecordBytes {
		t.Fatalf("fixture not oversized: %d %v", len(b), err)
	}
	if _, err := encodeOwner(over); err == nil {
		t.Fatal("owner over 64 KiB encoded")
	}
	big := ownerOfSize(t, filepath.Join(dir, "big"), maxOwnerRecordBytes+1-len("x"))
	big.MountOptions[0] = big.MountOptions[0][:len(big.MountOptions[0])-1] + "oo"
	raw, _ := json.Marshal(big.normalized())
	if len(raw) != maxOwnerRecordBytes+1 {
		t.Fatalf("fixture is %d bytes", len(raw))
	}
	if _, err := decodeOwner(ownerKey(big.Path), raw); err == nil {
		t.Fatal("65537-byte canonical owner decoded")
	}
	writePrivate(t, filepath.Join(dir, ownerKey(big.Path)), raw, 0600)
	if _, _, err := st.owner(big.Path); err == nil {
		t.Fatal("65537-byte owner read")
	}
	if err := st.recover(); err == nil {
		t.Fatal("65537-byte owner passed the inventory")
	}
}

// Exactly 16 temporaries across both directories are recoverable; one more,
// split so neither directory alone exceeds the bound, refuses with nothing removed.
func TestStateStoreTemporaryBoundSpansBothDirectories(t *testing.T) {
	for _, c := range []struct {
		top, profiles int
		ok            bool
	}{{8, 8, true}, {16, 0, true}, {0, 16, true}, {9, 8, false}, {1, 16, false}} {
		t.Run(fmt.Sprintf("%d+%d", c.top, c.profiles), func(t *testing.T) {
			dir := privateTestDir(t)
			pdir := filepath.Join(dir, stateProfilesDir)
			if err := os.Mkdir(pdir, 0700); err != nil {
				t.Fatal(err)
			}
			var tmps []string
			for i := range c.top {
				tmps = append(tmps, filepath.Join(dir, fmt.Sprintf(".tmp-%s-%032x", ownerKey("/t"), i)))
			}
			for i := range c.profiles {
				tmps = append(tmps, filepath.Join(pdir, fmt.Sprintf(".tmp-%s-%032x", profileKey("v", 1, ""), i)))
			}
			for _, tmp := range tmps {
				writePrivate(t, tmp, nil, 0600)
			}
			st, err := openTestStateStore(dir)
			if st != nil {
				defer st.Close()
			}
			if (err == nil) != c.ok {
				t.Fatalf("open: %v", err)
			}
			for _, tmp := range tmps {
				_, statErr := os.Lstat(tmp)
				if c.ok != os.IsNotExist(statErr) {
					t.Fatalf("temporary %s after open(ok=%v): %v", tmp, c.ok, statErr)
				}
			}
		})
	}
}

// The 16,384-record bound counts owners plus profiles, on disk and in the
// running count; updates of an existing profile remain possible at the bound.
func TestStateStoreRecordBoundCountsOwnersAndProfiles(t *testing.T) {
	dir := privateTestDir(t)
	pdir := filepath.Join(dir, stateProfilesDir)
	if err := os.Mkdir(pdir, 0700); err != nil {
		t.Fatal(err)
	}
	for e := uint64(1); e < maxStateRecords; e++ {
		p := testProfile(progressNone)
		p.FirstEpoch = e
		b, err := encodeProfile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, profileKey(p.Volume, e, "")), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	st := testStateStore(t, dir)
	if st.records != maxStateRecords-1 {
		t.Fatalf("counted %d records", st.records)
	}
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	if err := st.createOwner(stage); err != nil {
		t.Fatalf("last record refused: %v", err)
	}
	other := testStageOwner(filepath.Join(dir, "other"))
	other.Stage = other.Path
	if err := st.createOwner(other); err == nil {
		t.Fatal("owner beyond the shared bound")
	}
	newProfile := testProfile(progressNone)
	newProfile.FirstEpoch = maxStateRecords + 5
	if err := st.putProfile(newProfile); err == nil {
		t.Fatal("profile beyond the shared bound")
	}
	existing := testProfile(progressStarted)
	existing.FirstEpoch = 1
	if err := st.putProfile(existing); err != nil {
		t.Fatalf("existing profile step refused at the bound: %v", err)
	}
	if err := st.retireOwner(stage); err != nil {
		t.Fatal(err)
	}
	if err := st.createOwner(other); err != nil {
		t.Fatalf("retire did not free a record: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// One more keyed record on disk than the bound refuses the whole inventory.
	extra := testStageOwner("/extra")
	extra.Stage = extra.Path
	writePrivate(t, filepath.Join(dir, ownerKey(extra.Path)), mustEncodeOwner(t, extra), 0600)
	tmp := filepath.Join(dir, testTmpName(ownerKey(extra.Path), 1))
	writePrivate(t, tmp, nil, 0600)
	if st, err := openTestStateStore(dir); err == nil {
		_ = st.Close()
		t.Fatal("inventory over the record bound opened")
	}
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("over-bound inventory cleaned up: %v", err)
	}
}

// Inventory refusals beyond the implementer's table: corrupt profile content,
// a publication linking another volume's or incarnation's stage, or another
// publication. A recognized temporary in either directory survives every one.
func TestStateStoreInventoryRefusesBadLinksAndProfiles(t *testing.T) {
	stagePath := "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.flaminio.io/abc/globalmount"
	pubPath := "/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount"
	stage := testStageOwner(stagePath)
	put := func(t *testing.T, dir string, r ownerRecord) {
		writePrivate(t, filepath.Join(dir, ownerKey(r.Path)), mustEncodeOwner(t, r), 0600)
	}
	cases := map[string]func(t *testing.T, dir string){
		"publication of another volume": func(t *testing.T, dir string) {
			put(t, dir, stage)
			p := testPublishOwner(pubPath, stagePath)
			p.Volume = "vol-2"
			put(t, dir, p)
		},
		"publication of another incarnation": func(t *testing.T, dir string) {
			put(t, dir, stage)
			p := testPublishOwner(pubPath, stagePath)
			p.FirstEpoch = 9
			put(t, dir, p)
		},
		"publication linking a publication": func(t *testing.T, dir string) {
			put(t, dir, stage)
			put(t, dir, testPublishOwner(pubPath, stagePath))
			put(t, dir, testPublishOwner(pubPath+"2", pubPath))
		},
		"profile semantic corruption": func(t *testing.T, dir string) {
			b, _ := encodeProfile(testProfile(progressNone))
			b = bytes.Replace(b, []byte(`"profile":2`), []byte(`"profile":0`), 1)
			writePrivate(t, filepath.Join(dir, stateProfilesDir, profileKey("vol-1", 7, "")), b, 0600)
		},
		"profile under another key": func(t *testing.T, dir string) {
			b, _ := encodeProfile(testProfile(progressNone))
			writePrivate(t, filepath.Join(dir, stateProfilesDir, profileKey("vol-1", 8, "")), b, 0600)
		},
		"profile record in top directory": func(t *testing.T, dir string) {
			b, _ := encodeProfile(testProfile(progressNone))
			writePrivate(t, filepath.Join(dir, profileKey("vol-1", 7, "")), b, 0600)
		},
		"profile subdirectory": func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, stateProfilesDir, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
		},
		"profile empty record": func(t *testing.T, dir string) {
			writePrivate(t, filepath.Join(dir, stateProfilesDir, profileKey("vol-1", 7, "")), nil, 0600)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := privateTestDir(t)
			if err := os.Mkdir(filepath.Join(dir, stateProfilesDir), 0700); err != nil {
				t.Fatal(err)
			}
			survivors := []string{
				filepath.Join(dir, testTmpName(ownerKey("/survivor"), 15)),
				filepath.Join(dir, stateProfilesDir, testTmpName(profileKey("s", 1, ""), 15)),
			}
			for _, s := range survivors {
				writePrivate(t, s, nil, 0600)
			}
			setup(t, dir)
			if st, err := openTestStateStore(dir); err == nil {
				_ = st.Close()
				t.Fatal("bad inventory accepted")
			}
			for _, s := range survivors {
				if _, err := os.Lstat(s); err != nil {
					t.Fatalf("cleanup before complete validation: %v", err)
				}
			}
		})
	}
	// The valid counterpart opens and lists both owners.
	dir := privateTestDir(t)
	if err := os.Mkdir(filepath.Join(dir, stateProfilesDir), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, dir, stage)
	put(t, dir, testPublishOwner(pubPath, stagePath))
	st := testStateStore(t, dir)
	if list, err := st.ownerRecords(); err != nil || len(list) != 2 {
		t.Fatalf("valid linked inventory: %d %v", len(list), err)
	}
}

// createOwner's publication linkage requires a stage-kind owner of the same
// volume and FirstEpoch; replaceOwner cannot rename a record onto another key.
func TestStateStoreLinkageAndKeyStability(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testBound(testStageOwner(filepath.Join(dir, "stage")))
	stage.Stage = stage.Path
	createOwnerAt(t, st, stage)
	pub := testPublishOwner(filepath.Join(dir, "pub"), stage.Path)
	epoch := pub
	epoch.FirstEpoch = 9
	if err := st.createOwner(epoch); err == nil {
		t.Fatal("publication linked another incarnation's stage")
	}
	if err := st.createOwner(pub); err != nil {
		t.Fatal(err)
	}
	chained := testPublishOwner(filepath.Join(dir, "pub2"), pub.Path)
	if err := st.createOwner(chained); err == nil {
		t.Fatal("publication linked a publication")
	}
	moved := stage
	moved.Path, moved.Stage = filepath.Join(dir, "moved"), filepath.Join(dir, "moved")
	if err := st.replaceOwner(stage, moved); err == nil {
		t.Fatal("replace moved a record to another path")
	}
	if names := dirNames(t, dir); len(names) != 3 {
		t.Fatalf("refusals changed inventory: %v", names)
	}
	if _, found, _ := st.owner(moved.Path); found {
		t.Fatal("replace created a record at another key")
	}
	movedPub := pub
	movedPub.Path = filepath.Join(dir, "pub-moved")
	if err := st.replaceOwner(pub, movedPub); err == nil {
		t.Fatal("replace moved a publication to another path")
	}
	if _, found, _ := st.owner(movedPub.Path); found {
		t.Fatal("replace created a publication at another key")
	}
	if st.records != 2 {
		t.Fatalf("records %d", st.records)
	}
	// A stage with a linked publication is not retirable from any phase, even
	// once it has moved on to a new unbound operation.
	fresh := unboundOf(stage)
	fresh.Operation, fresh.AuthorityEpoch, fresh.TargetNonce = testOperation2, 0, nil
	if err := st.replaceOwner(stage, fresh); err != nil {
		t.Fatal(err)
	}
	unboundPub := pub
	if err := st.retireOwner(fresh); err == nil {
		t.Fatal("unbound stage retired under a linked publication")
	}
	if err := st.retireOwner(unboundPub); err != nil {
		t.Fatal(err)
	}
	if err := st.retireOwner(fresh); err != nil {
		t.Fatal(err)
	}
}

// Retirement is limited to reserved_unbound and removing owners.
func TestStateStoreRetireOnlyUnboundOrRemoving(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	for _, phase := range []ownerPhase{phaseBound, phasePreparing, phaseReady, phaseRemoving} {
		stage := testStageOwner(filepath.Join(dir, string(phase)))
		stage.Stage = stage.Path
		if err := st.createOwner(stage); err != nil {
			t.Fatal(err)
		}
		next := testBound(stage)
		next.Phase = phase
		if err := st.replaceOwner(stage, next); err != nil {
			t.Fatal(err)
		}
		err := st.retireOwner(next)
		if (err == nil) != (phase == phaseRemoving) {
			t.Errorf("retire %s: %v", phase, err)
		}
	}
}

// Store open and lifetime rules that need no root: unqualified sessions, a
// closed bootstrap or a second store per lifetime lock refuse before touching
// the directory; a failed open leaves the bootstrap reusable; a store refuses
// everything once its bootstrap closes, and closing it frees the slot.
func TestStateStoreOpenGuardsWithoutRoot(t *testing.T) {
	dir := privateTestDir(t)
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	b := &pathBootstrap{state: f, lock: f, rootPath: "/r", bootID: testOwnerBoot, namespace: testOwnerNS}
	qualified := func() *qualifiedSession {
		return &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: "/r", namespace: testOwnerNS}}
	}
	for name, s := range map[string]*qualifiedSession{
		"nil":             nil,
		"no profile":      {bootstrap: b},
		"other profile":   {bootstrap: b, profile: &validatedKubeletProfile{name: "kubernetes-v1.34.0", root: "/r", namespace: testOwnerNS}},
		"other root":      {bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: "/x", namespace: testOwnerNS}},
		"other namespace": {bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: "/r", namespace: mountNamespace{Device: 4, Inode: 1}}},
	} {
		if _, err := openStateStore(s); !errors.Is(err, errUnqualifiedPaths) {
			t.Errorf("%s session: %v", name, err)
		}
	}
	b.stateOpen = true
	if _, err := openStateStore(qualified()); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("second store under one lifetime lock: %v", err)
	}
	b.stateOpen = false
	// Non-root: the directory lacks a root-owned lock, so open fails closed,
	// creates nothing and leaves the slot free.
	if _, err := openStateStore(qualified()); err == nil {
		t.Fatal("store opened without a root-owned lifetime lock")
	}
	if b.stateOpen || len(dirNames(t, dir)) != 0 {
		t.Fatalf("failed open left state: open=%v %v", b.stateOpen, dirNames(t, dir))
	}
	b.closed = true
	if _, err := openStateStore(qualified()); !errors.Is(err, errStateClosed) {
		t.Fatalf("open on closed bootstrap: %v", err)
	}
	b.closed = false

	st := testStateStore(t, privateTestDir(t))
	st.boot = b
	b.stateOpen = true
	b.closed = true
	stage := testStageOwner("/s")
	for name, op := range map[string]func() error{
		"owner":   func() error { _, _, err := st.owner("/s"); return err },
		"list":    func() error { _, err := st.ownerRecords(); return err },
		"create":  func() error { return st.createOwner(stage) },
		"profile": func() error { return st.putProfile(testProfile(progressNone)) },
		"recover": st.recover,
	} {
		if err := op(); !errors.Is(err, errStateClosed) {
			t.Errorf("%s after bootstrap close: %v", name, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if b.stateOpen {
		t.Fatal("closing the store kept the lifetime slot")
	}
}

func blockPair(t *testing.T, st *stateStore, dir string) (stage ownerRecord, pub ownerRecord, pin *pinnedPath, parent *os.File) {
	t.Helper()
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Close() })
	stage = testBound(testStageOwner(filepath.Join(dir, "staging")))
	stage.Stage = stage.Path
	stage.Capability = ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
	createOwnerAt(t, st, stage)
	created, err := openBeneath(parent, "dev", unix.O_CREAT|unix.O_EXCL|unix.O_RDONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	id, err := statMountFile(created)
	if err != nil {
		t.Fatal(err)
	}
	pub = testBound(testPublishOwner(filepath.Join(dir, "dev"), stage.Path))
	pub.Capability = stage.Capability
	pub.Created, pub.LeafDev, pub.LeafIno = true, id.Device.String(), id.Inode
	createOwnerAt(t, st, pub)
	dup, err := duplicateFile(parent)
	if err != nil {
		t.Fatal(err)
	}
	pin = &pinnedPath{path: pub.Path, base: "dev", parent: dup, created: created, identity: id}
	t.Cleanup(func() { _ = pin.Close() })
	return stage, pub, pin, parent
}

// A block publication's created leaf is a regular file: its witness is held and
// removes exactly that file; a filesystem owner refuses a file witness, and a
// block publication refuses a directory witness.
func TestLeafWitnessTypeFollowsOwnerKind(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	_, pub, pin, parent := blockPair(t, st, work)
	fsLike := pub
	fsLike.Capability = ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}
	if err := st.checkWitness(fsLike, pin.created); err == nil {
		t.Fatal("filesystem publication accepted a regular-file witness")
	}
	if err := st.holdWitness(pub, pin); err != nil {
		t.Fatal(err)
	}
	removing := pub
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(pub, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, pub.Path)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(pub.Path); !os.IsNotExist(err) {
		t.Fatalf("block leaf remains: %v", err)
	}
	dirLeaf, err := createLeafDir(parent, "dirleaf", openBeneath)
	if err != nil {
		t.Fatal(err)
	}
	defer dirLeaf.Close()
	id, _ := statMountFile(dirLeaf)
	blockDir := removing
	blockDir.LeafDev, blockDir.LeafIno = id.Device.String(), id.Inode
	if err := st.checkWitness(blockDir, dirLeaf); err == nil {
		t.Fatal("block publication accepted a directory witness")
	}
}

// Witness preconditions: matching path, a created owner, the exact durable
// record and a fresh pin that created nothing; any refusal preserves the leaf
// and keeps a held witness. A store restart (witness lost) never rebuilds it:
// a matching leaf found by name is preserved.
func TestLeafWitnessPreconditionsAndRestart(t *testing.T) {
	work := t.TempDir()
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	r, pin, parent := witnessFixture(t, st, work)
	defer pin.Close()
	elsewhere := *pin
	elsewhere.path = r.Path + "x"
	if err := st.holdWitness(r, &elsewhere); err == nil {
		t.Fatal("witness held for another path")
	}
	notCreated := testStageOwner(filepath.Join(work, "plain"))
	notCreated.Stage = notCreated.Path
	if err := st.createOwner(notCreated); err != nil {
		t.Fatal(err)
	}
	plainPin := *pin
	plainPin.path = notCreated.Path
	if err := st.holdWitness(notCreated, &plainPin); err == nil {
		t.Fatal("witness held for an owner without a created leaf")
	}
	// Even when it records the witness's own leaf identity, an owner that
	// observed (not created) the leaf cannot take the creation witness.
	observed := testStageOwner(filepath.Join(work, "observed"))
	observed.Stage, observed.LeafDev, observed.LeafIno = observed.Path, r.LeafDev, r.LeafIno
	if err := st.createOwner(observed); err != nil {
		t.Fatal(err)
	}
	observedPin := *pin
	observedPin.path = observed.Path
	if err := st.holdWitness(observed, &observedPin); err == nil || pin.created == nil {
		t.Fatalf("witness held for an owner that only observed the leaf: %v", err)
	}
	if err := st.holdWitness(r, pin); err != nil {
		t.Fatal(err)
	}
	removing := r
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(r, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.removeWitnessedLeaf(r, freshPin(t, parent, r.Path)); !errors.Is(err, errStateConflict) {
		t.Fatalf("stale record removal: %v", err)
	}
	creating := freshPin(t, parent, r.Path)
	other, err := createLeafDir(parent, "other", openBeneath)
	if err != nil {
		t.Fatal(err)
	}
	creating.created = other
	if err := st.removeWitnessedLeaf(removing, creating); err == nil {
		t.Fatal("removal through a pin that created a leaf")
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path+"x")); err == nil {
		t.Fatal("removal through a pin of another path")
	}
	if err := st.removeWitnessedLeaf(removing, &pinnedPath{path: r.Path, base: "leaf"}); err == nil {
		t.Fatal("removal without a pinned parent")
	}
	if _, err := os.Stat(r.Path); err != nil || !st.heldWitness(r.Path) {
		t.Fatalf("refusals lost the leaf or witness: %v %v", err, st.heldWitness(r.Path))
	}
	// Restart: the volatile witness is gone with the old store.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := testStateStore(t, dir)
	if restarted.heldWitness(r.Path) {
		t.Fatal("witness survived a restart")
	}
	if err := restarted.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path)); !errors.Is(err, errNoLeafWitness) {
		t.Fatalf("removal after restart: %v", err)
	}
	reopened, err := openBeneath(parent, "leaf", unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.holdWitness(removing, &pinnedPath{path: r.Path, base: "leaf", leaf: reopened}); err == nil {
		t.Fatal("witness rebuilt from a reopened leaf")
	}
	_ = reopened.Close()
	if _, err := os.Stat(r.Path); err != nil {
		t.Fatalf("leaf not preserved after restart: %v", err)
	}
	if err := restarted.retireOwner(removing); err != nil {
		t.Fatalf("residue-preserving retire: %v", err)
	}
	if _, err := os.Stat(r.Path); err != nil {
		t.Fatalf("retire removed the preserved leaf: %v", err)
	}
}

// Released witness: the leaf is preserved from then on, even though its
// identity still matches the durable record.
func TestLeafWitnessReleasedIsNeverReused(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	r, pin, parent := witnessFixture(t, st, work)
	defer pin.Close()
	if err := st.holdWitness(r, pin); err != nil {
		t.Fatal(err)
	}
	if err := st.releaseWitness(r.Path); err != nil {
		t.Fatal(err)
	}
	if err := st.releaseWitness(r.Path); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if err := st.holdWitness(r, pin); err == nil {
		t.Fatal("released witness held again from the emptied pin")
	}
	removing := r
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(r, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.removeWitnessedLeaf(removing, freshPin(t, parent, r.Path)); !errors.Is(err, errNoLeafWitness) {
		t.Fatalf("released leaf removal: %v", err)
	}
	if _, err := os.Stat(r.Path); err != nil {
		t.Fatalf("released leaf removed: %v", err)
	}
}

// --- U5b review round 1 regressions. ---

// A new owner starts reserved_unbound: creation past it is refused and writes
// nothing (79-U5b-R1-2).
func TestStateStoreCreateOwnerStartsUnbound(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	for _, phase := range []ownerPhase{phaseBound, phasePreparing, phaseReady, phaseRemoving} {
		r := testBound(testStageOwner(filepath.Join(dir, string(phase))))
		r.Stage, r.Phase = r.Path, phase
		if err := st.createOwner(r); err == nil {
			t.Errorf("owner created %s", phase)
		}
	}
	if names := dirNames(t, dir); len(names) != 1 || st.records != 0 {
		t.Fatalf("refused creations wrote %v %d", names, st.records)
	}
}

// A publication is created or becomes bound only on a bound, normal stage that
// is not removing, of its access type and operation, and binds to the stage's
// device tuple (79-U5b-R1-4). A removing stage cannot gain a bound publication.
func TestStateStorePublicationNeedsLiveStage(t *testing.T) {
	dir := privateTestDir(t)
	st := testStateStore(t, dir)
	stage := testStageOwner(filepath.Join(dir, "stage"))
	stage.Stage = stage.Path
	createOwnerAt(t, st, stage)
	pub := testPublishOwner(filepath.Join(dir, "pub"), stage.Path)
	if err := st.createOwner(pub); err == nil {
		t.Fatal("publication of an unbound stage")
	}
	bound := testBound(stage)
	if err := st.replaceOwner(stage, bound); err != nil {
		t.Fatal(err)
	}
	initStage := testBound(testStageOwner(filepath.Join(dir, "init")))
	initStage.Stage, initStage.Purpose = initStage.Path, purposeInitialization
	createOwnerAt(t, st, initStage)
	for name, r := range map[string]ownerRecord{
		"initialization stage": testPublishOwner(filepath.Join(dir, "pub-init"), initStage.Path),
		"other access type": func() ownerRecord {
			r := pub
			r.Capability = ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{}}
			return r
		}(),
		"other operation": func() ownerRecord { r := pub; r.Operation = testOperation2; return r }(),
	} {
		if err := st.createOwner(r); err == nil {
			t.Errorf("publication created with %s", name)
		}
	}
	if err := st.createOwner(pub); err != nil {
		t.Fatal(err)
	}
	otherTuple := testBound(pub)
	otherTuple.AttachGeneration = u64p(6)
	if err := st.replaceOwner(pub, otherTuple); err == nil {
		t.Fatal("publication bound to another device lifetime")
	}
	// The stage moves to a new operation, bound with the same tuple: the old
	// publication cannot bind to it.
	renewed := unboundOf(bound)
	renewed.Operation, renewed.AuthorityEpoch, renewed.TargetNonce = testOperation2, 0, nil
	if err := st.replaceOwner(bound, renewed); err != nil {
		t.Fatal(err)
	}
	if err := st.replaceOwner(pub, testBound(pub)); err == nil {
		t.Fatal("publication bound to an unbound stage")
	}
	renewedBound := testBound(renewed)
	if err := st.replaceOwner(renewed, renewedBound); err != nil {
		t.Fatal(err)
	}
	if err := st.replaceOwner(pub, testBound(pub)); err == nil {
		t.Fatal("publication bound under another operation")
	}
	// Removing-stage wedge: once the stage is removing, no publication binds to
	// it or is created on it; the unbound publication retires and so the stage.
	pub2 := testPublishOwner(filepath.Join(dir, "pub2"), stage.Path)
	pub2.Operation = testOperation2
	if err := st.createOwner(pub2); err != nil {
		t.Fatal(err)
	}
	removing := renewedBound
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(renewedBound, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.replaceOwner(pub2, testBound(pub2)); err == nil {
		t.Fatal("publication bound to a removing stage")
	}
	pub3 := pub2
	pub3.Path = filepath.Join(dir, "pub3")
	if err := st.createOwner(pub3); err == nil {
		t.Fatal("publication created on a removing stage")
	}
	for _, r := range []ownerRecord{pub, pub2, removing} {
		if err := st.retireOwner(r); err != nil {
			t.Fatal(err)
		}
	}
	// Binding with the stage's tuple, operation and live phase succeeds.
	live := testBound(testStageOwner(filepath.Join(dir, "live")))
	live.Stage = live.Path
	createOwnerAt(t, st, live)
	livePub := testPublishOwner(filepath.Join(dir, "live-pub"), live.Path)
	if err := st.createOwner(livePub); err != nil {
		t.Fatal(err)
	}
	if err := st.replaceOwner(livePub, testBound(livePub)); err != nil {
		t.Fatal(err)
	}
}

// Recovery validates every owner before it creates profiles/ (79-U5b-R1-N).
func TestStateStoreOpenValidatesBeforeCreatingProfiles(t *testing.T) {
	dir := privateTestDir(t)
	stage := testStageOwner("/s/stage")
	stage.Stage = stage.Path
	writePrivate(t, filepath.Join(dir, ownerKey(stage.Path)), append(mustEncodeOwner(t, stage), '\n'), 0600)
	if st, err := openTestStateStore(dir); err == nil {
		_ = st.Close()
		t.Fatal("corrupt owner opened")
	}
	if _, err := os.Lstat(filepath.Join(dir, stateProfilesDir)); !os.IsNotExist(err) {
		t.Fatalf("refused open created the profile directory: %v", err)
	}
}

// A removing owner never takes a created-leaf witness (79-U5b-R1-N).
func TestLeafWitnessRefusedForRemovingOwner(t *testing.T) {
	work := t.TempDir()
	st := testStateStore(t, privateTestDir(t))
	r, pin, _ := witnessFixture(t, st, work)
	defer pin.Close()
	removing := r
	removing.Phase = phaseRemoving
	if err := st.replaceOwner(r, removing); err != nil {
		t.Fatal(err)
	}
	if err := st.holdWitness(removing, pin); err == nil || pin.created == nil || st.heldWitness(r.Path) {
		t.Fatalf("removing owner took the witness: %v", err)
	}
}
