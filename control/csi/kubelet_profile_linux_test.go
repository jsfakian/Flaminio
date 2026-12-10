package csi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
)

// The production profile's live mapping through the four RPCs: a path to adopt is read live
// (a filesystem stage has no PV to read), and cleanup after the API objects are gone uses the
// durable records alone (79-U7a-3).
func TestOwnedLifecycleLiveKubeletMapping(t *testing.T) {
	h := newLifecycleHarness(t)
	api := mappedKube("")
	h.session.profile.mapper = &kubeMapper{api: api, node: "a"}
	v := h.volume("pvc-1", false, testPodUID)
	wantCode(t, "stage", h.stage(v), codes.OK)
	if len(api.gets) != 0 {
		t.Fatalf("filesystem stage read the API: %v", api.gets)
	}
	wantCode(t, "publish", h.publish(v), codes.OK)
	if len(api.gets) != 2 || api.gets[0] != "/api/v1/persistentvolumes/pvc-1" || api.gets[1] != testPodsPath {
		t.Fatalf("publish reads %v", api.gets)
	}

	other := h.target(v.id, strings.Replace(testPodUID, "0f9e", "1f9e", 1), false)
	wantCode(t, "publish for a pod the API does not have", h.publishAt(v, other, v.capability(), false), codes.InvalidArgument)
	api.errs = map[string]error{"/api/v1/persistentvolumes/pvc-1": errors.New("connection refused")}
	wantCode(t, "publish while the API is down", h.publishAt(v, other, v.capability(), false), codes.Unavailable)
	api.errs = nil
	if _, found := h.owner(other); found {
		t.Fatal("unmapped target was recorded")
	}
	nonUID := h.target(v.id, "pod-1", false)
	wantCode(t, "publish to a non-UID pod path", h.publishAt(v, nonUID, v.capability(), false), codes.InvalidArgument)

	// The API objects disappear: deletion retries still map through the records.
	api.objects, api.gets = map[string]string{}, nil
	wantCode(t, "unpublish", h.unpublish(v, v.target), codes.OK)
	wantCode(t, "unpublish of an unrecorded path", h.unpublish(v, other), codes.OK)
	wantCode(t, "unstage", h.unstage(v), codes.OK)
	if len(api.gets) != 0 {
		t.Fatalf("cleanup read the API: %v", api.gets)
	}
	for _, p := range []string{v.target, v.stage} {
		if _, found := h.owner(p); found {
			t.Fatalf("%s still recorded", p)
		}
	}
	h.checkNoLeakedPins()

	// A raw block stage maps its PV live, with the PV's volume mode.
	b := h.volume("pvc-2", true, testPodUID)
	api.objects = map[string]string{"/api/v1/persistentvolumes/pvc-2": testPV("pvc-2", "pvc-2", "Filesystem", "Bound")}
	wantCode(t, "block stage of a filesystem PV", h.stage(b), codes.InvalidArgument)
	if _, found := h.owner(b.stage); found {
		t.Fatal("unmapped stage was recorded")
	}
	api.objects["/api/v1/persistentvolumes/pvc-2"] = testPV("pvc-2", "pvc-2", "Block", "Bound")
	api.objects[testPodsPath] = testPods(testPodUID, "a", claimVolume)
	wantCode(t, "block stage", h.stage(b), codes.OK)
	wantCode(t, "block publish", h.publish(b), codes.OK)
	api.objects = map[string]string{}
	wantCode(t, "block unpublish", h.unpublish(b, b.target), codes.OK)
	wantCode(t, "block unstage", h.unstage(b), codes.OK)
	h.checkNoLeakedPins()
}

func TestKubeletInventoryNeedsTrustedFile(t *testing.T) {
	for _, path := range []string{"", "/", "relative/inventory.json", "/etc/flaminio/../inventory.json"} {
		if _, err := readKubeletInventory(path); err == nil {
			t.Errorf("%q accepted", path)
		}
	}
	if os.Geteuid() != 0 {
		path := filepath.Join(t.TempDir(), "inventory.json")
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readKubeletInventory(path); err == nil {
			t.Fatal("inventory beneath untrusted ancestors accepted")
		}
	}
}

func TestRootKubeletInventoryFile(t *testing.T) {
	dir, _, _ := rootPathFixture(t)
	path := filepath.Join(dir, "inventory.json")
	if err := os.WriteFile(path, []byte("inventory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := readKubeletInventory(path); err != nil || string(b) != "inventory" {
		t.Fatalf("%q %v", b, err)
	}
	for name, setup := range map[string]func(string) error{
		"group writable": func(p string) error {
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				return err
			}
			return os.Chmod(p, 0o664)
		},
		"symlink":   func(p string) error { return os.Symlink(path, p) },
		"hard link": func(p string) error { return os.Link(path, p) },
		"directory": func(p string) error { return os.Mkdir(p, 0o755) },
		"oversized": func(p string) error { return os.WriteFile(p, make([]byte, maxKubeletInventory+1), 0o644) },
		"not root":  func(p string) error { return errors.Join(os.WriteFile(p, []byte("x"), 0o644), os.Chown(p, 1, 1)) },
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := setup(p); err != nil {
			t.Fatal(err)
		}
		if _, err := readKubeletInventory(p); err == nil {
			t.Errorf("%s inventory accepted", name)
		}
	}
}

func TestRootProfileResources(t *testing.T) {
	_, root, state := rootPathFixture(t)
	b := rootPathSession(t, root, state).bootstrap
	table := func(optional ...string) func(*pathBootstrap) (MountTable, error) {
		return func(*pathBootstrap) (MountTable, error) {
			return MountTable{Entries: []MountEntry{{ID: b.rootMountID + 1, Optional: []string{"shared:1"}}, {ID: b.rootMountID, Optional: optional}}}, nil
		}
	}
	if err := b.checkProfileResourcesWith(table("master:3", "shared:7")); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func(*pathBootstrap) (MountTable, error){
		"private": table(),
		"slave":   table("master:3"),
		"missing": func(*pathBootstrap) (MountTable, error) { return MountTable{}, nil },
		"error":   func(*pathBootstrap) (MountTable, error) { return MountTable{}, errors.New("mountinfo") },
	} {
		if err := b.checkProfileResourcesWith(read); err == nil {
			t.Errorf("%s root mount accepted", name)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.checkProfileResourcesWith(table("shared:7")); err == nil {
		t.Fatal("closed bootstrap accepted")
	}
}
