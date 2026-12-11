package csi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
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

// --- Independent checks of U7a's live mapping through the RPCs (79-U7a-2, 79-U7a-3) ---

// failingKube fails every call and counts them: cleanup must not need the API at all.
type failingKube struct{ calls int }

func (f *failingKube) Get(context.Context, string, any) error {
	f.calls++
	return errors.New("API server unreachable")
}

func (f *failingKube) SelfSubject(context.Context) (string, error) {
	f.calls++
	return "", errors.New("API server unreachable")
}

// effects is what a refused RPC must not have changed.
type effects struct {
	metaAttaches, daemonAttaches, detaches, mountCalls, binds, unmounts, probes, formats, mounts int
}

func (h *lifecycleHarness) effects() effects {
	return effects{h.meta.attaches, h.daemon.attaches, h.daemon.detaches, h.kernel.mountCalls, h.kernel.binds, h.kernel.unmounts,
		h.kernel.probes, h.kernel.formats, len(h.kernel.mounts)}
}

// NodeStage and NodePublish never adopt from an earlier read: each call, an exact retry
// included, reads the API again, and refuses once the objects no longer map, leaving the
// existing records and mounts as they were. With the objects back, the exact retry is
// idempotent.
func TestOwnedLiveMappingIsReadOnEveryAdoption(t *testing.T) {
	h := newLifecycleHarness(t)
	api := mappedKube("")
	h.session.profile.mapper = &kubeMapper{api: api, node: "a"}
	pvPath := "/api/v1/persistentvolumes/pvc-2"
	api.objects = map[string]string{pvPath: testPV("pvc-2", "pvc-2", "Block", "Bound"), testPodsPath: testPods(testPodUID, "a", claimVolume)}
	b := h.volume("pvc-2", true, testPodUID)
	wantCode(t, "block stage", h.stage(b), codes.OK)
	wantCode(t, "block publish", h.publish(b), codes.OK)
	stageRec, _ := h.owner(b.stage)
	targetRec, _ := h.owner(b.target)
	before := h.effects()

	for name, change := range map[string]func(){
		"PV released":          func() { api.objects[pvPath] = testPV("pvc-2", "pvc-2", "Block", "Released") },
		"PV of another handle": func() { api.objects[pvPath] = testPV("pvc-2", "pvc-3", "Block", "Bound") },
		"PV deleted":           func() { delete(api.objects, pvPath) },
		"PV of another driver": func() {
			api.objects[pvPath] = strings.Replace(testPV("pvc-2", "pvc-2", "Block", "Bound"), DriverName, "other.csi", 1)
		},
		"pod gone":                func() { api.objects[testPodsPath] = `{"items":[]}` },
		"pod moved to node b":     func() { api.objects[testPodsPath] = testPods(testPodUID, "b", claimVolume) },
		"pod stopped using claim": func() { api.objects[testPodsPath] = testPods(testPodUID, "a", "") },
	} {
		api.objects = map[string]string{pvPath: testPV("pvc-2", "pvc-2", "Block", "Bound"), testPodsPath: testPods(testPodUID, "a", claimVolume)}
		change()
		podOnly := strings.HasPrefix(name, "pod")
		n := len(api.gets)
		err := h.stage(b)
		if podOnly {
			// A block stage maps its PV alone: a pod change does not refuse it.
			wantCode(t, name+": stage retry", err, codes.OK)
		} else {
			wantCode(t, name+": stage retry", err, codes.InvalidArgument)
		}
		if len(api.gets) == n {
			t.Fatalf("%s: stage retry adopted without a read", name)
		}
		n = len(api.gets)
		wantCode(t, name+": publish retry", h.publish(b), codes.InvalidArgument)
		if len(api.gets) == n {
			t.Fatalf("%s: publish retry adopted without a read", name)
		}
		if got := h.effects(); got != before {
			t.Fatalf("%s: refused retries changed effects %+v -> %+v", name, before, got)
		}
		if r, ok := h.owner(b.stage); !ok || r.Phase != stageRec.Phase {
			t.Fatalf("%s: stage record %+v", name, r)
		}
		if r, ok := h.owner(b.target); !ok || r.Phase != targetRec.Phase {
			t.Fatalf("%s: target record %+v", name, r)
		}
	}
	api.objects = map[string]string{pvPath: testPV("pvc-2", "pvc-2", "Block", "Bound"), testPodsPath: testPods(testPodUID, "a", claimVolume)}
	wantCode(t, "stage retry", h.stage(b), codes.OK)
	n0 := len(api.gets)
	wantCode(t, "publish retry", h.publish(b), codes.OK)
	// The target is read live (its PV and the pod list); the publish's stage path is the
	// template and its record alone, not read again.
	if got := api.gets[n0:]; len(got) != 2 || got[0] != pvPath || got[1] != testPodsPath {
		t.Fatalf("publish retry reads %v", got)
	}
	if got := h.effects(); got != before {
		t.Fatalf("exact retries changed effects %+v -> %+v", before, got)
	}
	// A second pod's publish: its own live read; the first pod's mapping does not carry
	// over to it, and the second pod gone refuses it.
	second := strings.Replace(testPodUID, "0f9e", "2f9e", 1)
	t2 := h.target(b.id, second, true)
	n := len(api.gets)
	wantCode(t, "publish for a pod the API does not list", h.publishAt(b, t2, b.capability(), false), codes.InvalidArgument)
	if len(api.gets) != n+2 {
		t.Fatalf("second pod reads %v", api.gets[n:])
	}
	if _, found := h.owner(t2); found {
		t.Fatal("unmapped second target recorded")
	}
	if _, err := os.Lstat(t2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused target leaf created: %v", err)
	}
	h.session.profile.mapper = &kubeMapper{api: &failingKube{}, node: "a"}
	wantCode(t, "unpublish", h.unpublish(b, b.target), codes.OK)
	wantCode(t, "unstage", h.unstage(b), codes.OK)
	h.checkNoLeakedPins()
}

// An API transport failure while adopting a path is Unavailable and changes nothing: no
// owner record, no metadata attach, no daemon attach, no leaf, no mount (79-U7a-3).
func TestOwnedLiveMappingAPIFailureWritesNothing(t *testing.T) {
	h := newLifecycleHarness(t)
	api := mappedKube("Block")
	h.session.profile.mapper = &kubeMapper{api: api, node: "a"}
	b := h.volume("pvc-1", true, testPodUID)
	before := h.effects()
	api.errs = map[string]error{"/api/v1/persistentvolumes/pvc-1": errors.New("connection refused")}
	wantCode(t, "block stage while the API is down", h.stage(b), codes.Unavailable)
	if got := h.effects(); got != before {
		t.Fatalf("effects %+v -> %+v", before, got)
	}
	if _, found := h.owner(b.stage); found {
		t.Fatal("stage recorded")
	}
	if _, err := os.Lstat(b.stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage leaf created: %v", err)
	}
	if recs, err := h.store.ownerRecords(); err != nil || len(recs) != 0 {
		t.Fatalf("records %v %v", recs, err)
	}

	// A filesystem stage reads nothing; its publish's pod list failing writes nothing.
	f := h.volume("pvc-2", false, testPodUID)
	api.errs = nil
	api.objects["/api/v1/persistentvolumes/pvc-2"] = testPV("pvc-2", "pvc-2", "", "Bound")
	wantCode(t, "filesystem stage", h.stage(f), codes.OK)
	before = h.effects()
	api.errs = map[string]error{testPodsPath: errors.New("http2: stream reset")}
	wantCode(t, "publish while the pod list fails", h.publish(f), codes.Unavailable)
	if got := h.effects(); got != before {
		t.Fatalf("effects %+v -> %+v", before, got)
	}
	if _, found := h.owner(f.target); found {
		t.Fatal("target recorded")
	}
	if _, err := os.Lstat(f.target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target leaf created: %v", err)
	}
	// The failure does not poison the node: with the API back, the publish proceeds.
	api.errs = nil
	wantCode(t, "publish", h.publish(f), codes.OK)
	h.session.profile.mapper = &kubeMapper{api: &failingKube{}, node: "a"}
	wantCode(t, "unpublish", h.unpublish(f, f.target), codes.OK)
	wantCode(t, "unstage", h.unstage(f), codes.OK)
	h.checkNoLeakedPins()
}

// Cleanup needs no API: with every API call failing, NodeUnpublish and NodeUnstage of
// recorded block and filesystem paths succeed, an unrecorded path is an idempotent
// success, another volume's recorded target is refused without an effect, and the API is
// never called (79-U7a-3, the appendix: "Store the mapping in durable owner records for
// deletion retries after API objects disappear").
func TestOwnedCleanupNeedsNoAPI(t *testing.T) {
	h := newLifecycleHarness(t)
	api := mappedKube("")
	h.session.profile.mapper = &kubeMapper{api: api, node: "a"}
	f := h.volume("pvc-1", false, testPodUID)
	wantCode(t, "fs stage", h.stage(f), codes.OK)
	wantCode(t, "fs publish", h.publish(f), codes.OK)
	api.objects["/api/v1/persistentvolumes/pvc-2"] = testPV("pvc-2", "pvc-2", "Block", "Bound")
	b := h.volume("pvc-2", true, testPodUID)
	wantCode(t, "block stage", h.stage(b), codes.OK)
	wantCode(t, "block publish", h.publish(b), codes.OK)

	down := &failingKube{}
	h.session.profile.mapper = &kubeMapper{api: down, node: "a"}
	// Another volume at f's recorded target: the record is f's, so the lifecycle refuses.
	before := h.effects()
	wantCode(t, "unpublish of another volume's target", h.unpublish(testVolume{id: "pvc-9"}, f.target), codes.FailedPrecondition)
	wantCode(t, "unstage of another volume's stage", h.unstage(testVolume{id: "pvc-9", stage: b.stage}), codes.FailedPrecondition)
	if got := h.effects(); got != before {
		t.Fatalf("refused cleanup changed effects %+v -> %+v", before, got)
	}
	h.restartPlugin()
	h.session.profile.mapper = &kubeMapper{api: down, node: "a"}
	wantCode(t, "fs unpublish", h.unpublish(f, f.target), codes.OK)
	wantCode(t, "fs unpublish retry", h.unpublish(f, f.target), codes.OK)
	wantCode(t, "fs unstage", h.unstage(f), codes.OK)
	wantCode(t, "block unpublish", h.unpublish(b, b.target), codes.OK)
	wantCode(t, "block unstage", h.unstage(b), codes.OK)
	wantCode(t, "block unstage retry", h.unstage(b), codes.OK)
	unrecorded := filepath.Join(h.root, "pods", strings.Replace(testPodUID, "0f9e", "3f9e", 1), "volumes/kubernetes.io~csi/pvc-1/mount")
	wantCode(t, "unpublish of an unrecorded path", h.unpublish(f, unrecorded), codes.OK)
	if down.calls != 0 {
		t.Fatalf("cleanup called the API %d times", down.calls)
	}
	// Cleanup paths still obey the template grammar.
	wantCode(t, "unpublish of a non-UID pod path", h.unpublish(f, filepath.Join(h.root, "pods/pod-1/volumes/kubernetes.io~csi/pvc-1/mount")), codes.InvalidArgument)
	wantCode(t, "unstage of an uppercase PV path", h.unstage(testVolume{id: "pvc-2", stage: filepath.Join(h.root, "plugins/kubernetes.io/csi/volumeDevices/staging/PVC-2")}), codes.InvalidArgument)
	if recs, err := h.store.ownerRecords(); err != nil || len(recs) != 0 {
		t.Fatalf("records left %v %v", recs, err)
	}
	h.checkNoLeakedPins()
}

// --- Independent U7b checks of the production startup (79-U7b-1) ---

// startupKube is the live API of a qualifying node "a", counting every call.
type startupKube struct {
	fakeKube
	selfCalls int
}

func (k *startupKube) SelfSubject(ctx context.Context) (string, error) {
	k.selfCalls++
	return k.fakeKube.SelfSubject(ctx)
}

func qualifyingKube() *startupKube {
	return &startupKube{fakeKube: fakeKube{user: nodeServiceAccount, objects: map[string]string{
		"/api/v1/nodes/a": `{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`,
	}}}
}

// startupFixture is an owned kubelet root, its state directory and a root-owned
// inventory naming them, for newNode with the production bootstrap, qualification and store.
type startupFixture struct {
	t                     *testing.T
	dir, root, state, inv string
	cfg                   NodeConfig
}

func newStartupFixture(t *testing.T) *startupFixture {
	dir, root, state := rootPathFixture(t)
	f := &startupFixture{t: t, dir: dir, root: root, state: state, inv: filepath.Join(dir, "kubelet-inventory.json")}
	f.inventory("a", root)
	// The socket directory the sidecars share, beside the state (79-U7b-F-1).
	if err := os.Mkdir(filepath.Join(dir, "socket"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg = NodeConfig{NodeID: "a", KubeletRoot: root, NodeStateDir: state, KubeletProfile: kubeletProfile135,
		KubeletInventory: f.inv, Meta: &Meta{}, Dataplane: ControlSocket{Path: filepath.Join(dir, "node.sock")},
		Endpoint: "unix://" + filepath.Join(dir, "socket", "csi.sock")}
	return f
}

func (f *startupFixture) inventory(node, root string) {
	f.t.Helper()
	digest := strings.Repeat("a", 64)
	body := `{"schema":1,"profile":"kubernetes-v1.35.0","node":"` + node + `","kubelet_root":"` + root +
		`","kubelet_binary_sha256":"` + digest + `","kubelet_config_sha256":"` + digest + `"}` + "\n"
	if err := os.WriteFile(f.inv, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// released requires the lifetime lock to be free again (a new bootstrap gets it) and the
// owner store never to have been opened (it creates "profiles" when it opens).
func (f *startupFixture) released(what string) {
	f.t.Helper()
	b, err := acquirePathBootstrap(f.root, f.state)
	if err != nil {
		f.t.Fatalf("%s: the refused startup kept its bootstrap: %v", what, err)
	}
	if err := b.Close(); err != nil {
		f.t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(f.state, stateProfilesDir)); !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("%s: a refused startup opened the owner store: %v", what, err)
	}
}

// Each refusal before the API (profile, node name, inventory) and each live-API refusal
// stops newNode with no Node, releases the bootstrap's lock, never opens the store, and
// reaches the API only where its step needs it. Needs FLAMINIO_CSI_PATH_ROOT_TEST=1; the
// live-API cases also FLAMINIO_CSI_ROOT_LOOP_TEST=1 (a shared bind of the owned root).
func TestRootNewNodeRefusalsReleaseTheBootstrap(t *testing.T) {
	f := newStartupFixture(t)
	ctx := context.Background()
	// Each refusal names its own step: a private root mount (this fixture's) is refused
	// later, so a removed check would still be refused, for another reason.
	for _, x := range []struct {
		name, want string
		setup      func(*NodeConfig)
	}{
		{"no profile", "unsupported kubelet profile", func(c *NodeConfig) { c.KubeletProfile = "" }},
		{"another profile", "unsupported kubelet profile", func(c *NodeConfig) { c.KubeletProfile = "kubernetes-v1.34.0" }},
		{"invalid node name", "invalid node name", func(c *NodeConfig) { c.NodeID = "A_1" }},
		{"no inventory", "kubelet inventory", func(c *NodeConfig) { c.KubeletInventory = filepath.Join(f.dir, "missing.json") }},
		{"inventory of another node", "kubelet inventory names another profile, node or kubelet root", func(*NodeConfig) { f.inventory("b", f.root) }},
		{"inventory of another root", "kubelet inventory names another profile, node or kubelet root", func(*NodeConfig) { f.inventory("a", "/var/lib/kubelet") }},
	} {
		f.inventory("a", f.root)
		c := f.cfg
		x.setup(&c)
		api := qualifyingKube()
		n, err := newNode(ctx, c, api)
		closeStartedNode(t, n)
		if err == nil || n != nil || !strings.Contains(err.Error(), "kubelet profile refused: "+x.want) {
			t.Fatalf("%s: %v %v", x.name, n, err)
		}
		if len(api.gets) != 0 || api.selfCalls != 0 {
			t.Fatalf("%s: refused before the API but called it: %v %d", x.name, api.gets, api.selfCalls)
		}
		f.released(x.name)
	}
	f.inventory("a", f.root)

	// 79-U7b-F-1: a socket directory the sidecars would share with the state is refused
	// after the bootstrap, before the profile and the API: the plugin directory (the
	// pre-F-1 layout), one holding something other than the socket, and an endpoint that is
	// not unix:///path.
	extra := filepath.Join(f.dir, "socket-extra")
	if err := errors.Join(os.Mkdir(extra, 0o755), os.WriteFile(filepath.Join(extra, "lock"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for name, endpoint := range map[string]string{
		"the plugin directory":        "unix://" + filepath.Join(filepath.Dir(f.state), "csi.sock"),
		"a directory holding a file":  "unix://" + filepath.Join(extra, "csi.sock"),
		"an endpoint other than unix": "tcp://127.0.0.1:10000",
	} {
		c := f.cfg
		c.Endpoint = endpoint
		api := qualifyingKube()
		n, err := newNode(ctx, c, api)
		closeStartedNode(t, n)
		if err == nil || n != nil || !strings.HasPrefix(err.Error(), "node socket: ") {
			t.Fatalf("%s: %v %v", name, n, err)
		}
		if len(api.gets) != 0 || api.selfCalls != 0 {
			t.Fatalf("%s: refused before the API but called it: %v %d", name, api.gets, api.selfCalls)
		}
		f.released(name)
	}

	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("live-API refusals need a shared bind mount: set FLAMINIO_CSI_ROOT_LOOP_TEST=1 too")
	}
	f.sharedRoot()
	for _, x := range []struct {
		name, want string
		setup      func(*startupKube)
	}{
		{"node read fails", "read this node", func(k *startupKube) {
			k.errs = map[string]error{"/api/v1/nodes/a": errors.New("API server unreachable")}
		}},
		{"vendor kubelet", "the profile requires exactly v1.35.0", func(k *startupKube) {
			k.objects["/api/v1/nodes/a"] = `{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0+k3s1"}}}`
		}},
		{"another node object", "the profile requires exactly v1.35.0", func(k *startupKube) {
			k.objects["/api/v1/nodes/a"] = `{"metadata":{"name":"b"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`
		}},
		{"identity read fails", "read this plugin's API identity", func(k *startupKube) { k.userErr = errors.New("API server unreachable") }},
		{"another identity", "is not the admission policy's exempt", func(k *startupKube) { k.user = "system:serviceaccount:flaminio-system:flaminio-csi-controller" }},
	} {
		api := qualifyingKube()
		x.setup(api)
		n, err := newNode(ctx, f.cfg, api)
		closeStartedNode(t, n)
		if err == nil || n != nil || !strings.Contains(err.Error(), "kubelet profile refused: ") || !strings.Contains(err.Error(), x.want) {
			t.Fatalf("%s: %v %v", x.name, n, err)
		}
		if len(api.gets) == 0 {
			t.Fatalf("%s: refused without reading the API: the refusal is not the API's", x.name)
		}
		f.released(x.name)
	}
}

// closeStartedNode releases what a started Node holds (its store and bootstrap), so a
// failing check never leaves a descriptor that keeps the shared bind busy.
func closeStartedNode(t *testing.T, n *Node) {
	if n == nil || n.lifecycle == nil || n.lifecycle.session == nil {
		return
	}
	var err error
	if st, ok := n.lifecycle.state.(*stateStore); ok {
		err = st.Close()
	}
	if err = errors.Join(err, n.lifecycle.session.bootstrap.Close()); err != nil {
		t.Error(err)
	}
}

// sharedRoot bind-mounts the owned kubelet root on itself in a shared peer group, as the
// Bidirectional kubelet-root mount is; the profile refuses a private root mount.
func (f *startupFixture) sharedRoot() {
	f.t.Helper()
	if err := unix.Mount(f.root, f.root, "", unix.MS_BIND, ""); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if err := unix.Unmount(f.root, unix.UMOUNT_NOFOLLOW); err != nil {
			f.t.Errorf("unmount own shared root %s: %v", f.root, err)
		}
	})
	if err := unix.Mount("", f.root, "", unix.MS_SHARED, ""); err != nil {
		f.t.Fatal(err)
	}
}

// A qualified startup builds the one lifecycle with the host primitives, the control socket
// and the metadata client, holds the lifetime lock and the open store for as long as the
// Node lives (a second startup on the same state is refused and leaves the first intact),
// and a store that cannot open (a corrupt owner record) stops startup and releases the
// bootstrap without touching the record. Needs FLAMINIO_CSI_PATH_ROOT_TEST=1 and
// FLAMINIO_CSI_ROOT_LOOP_TEST=1.
func TestRootNewNodeQualifiedStartupHoldsItsLockAndStore(t *testing.T) {
	f := newStartupFixture(t)
	if os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("needs a shared bind mount: set FLAMINIO_CSI_ROOT_LOOP_TEST=1 too")
	}
	f.sharedRoot()
	ctx := context.Background()

	// The bootstrap creates the private state directory; a record in it is corrupt.
	b, err := acquirePathBootstrap(f.root, f.state)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(f.state, strings.Repeat("0", 64))
	if err := os.WriteFile(corrupt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := newNode(ctx, f.cfg, qualifyingKube())
	closeStartedNode(t, n)
	if err == nil || n != nil || !strings.Contains(err.Error(), "node state: ") {
		t.Fatalf("corrupt store: %v %v", n, err)
	}
	if b, err := os.ReadFile(corrupt); err != nil || string(b) != "{" {
		t.Fatalf("a refused startup changed the corrupt record: %q %v", b, err)
	}
	b, err = acquirePathBootstrap(f.root, f.state)
	if err != nil {
		t.Fatalf("a store refusal kept the bootstrap: %v", err)
	}
	if err := errors.Join(b.Close(), os.Remove(corrupt)); err != nil {
		t.Fatal(err)
	}

	n, err = newNode(ctx, f.cfg, qualifyingKube())
	t.Cleanup(func() { closeStartedNode(t, n) })
	if err != nil || n == nil || n.lifecycle == nil {
		t.Fatalf("qualified startup: %v %v", n, err)
	}
	l := n.lifecycle
	dp, ok := l.dp.(ControlSocket)
	st, isStore := l.state.(*stateStore)
	if n.NodeID != "a" || l.node != "a" || n.Dataplane != f.cfg.Dataplane || !ok || dp != f.cfg.Dataplane ||
		l.meta != lifecycleMeta(f.cfg.Meta) || l.ops != lifecycleOps(hostLifecycleOps{}) || !isStore ||
		l.session == nil || l.session.bootstrap == nil || l.session.profile == nil || l.session.profile.root != f.root {
		t.Fatalf("lifecycle wiring: %+v", l)
	}
	if err := l.session.qualified(); err != nil {
		t.Fatalf("session not qualified: %v", err)
	}
	// One plugin per state directory: the second startup is refused at the lock and
	// leaves the first's lock and store as they were.
	again, err := newNode(ctx, f.cfg, qualifyingKube())
	closeStartedNode(t, again)
	if err == nil || again != nil || !strings.Contains(err.Error(), "lifetime lock") {
		t.Fatalf("second startup on the same state: %v %v", again, err)
	}
	if b, err := acquirePathBootstrap(f.root, f.state); err == nil {
		_ = b.Close()
		t.Fatal("the first Node's lifetime lock was released")
	}
	if _, err := openStateStore(l.session); err == nil {
		t.Fatal("the first Node's store is no longer open")
	}
	if err := errors.Join(st.Close(), l.session.bootstrap.Close()); err != nil {
		t.Fatal(err)
	}
	b, err = acquirePathBootstrap(f.root, f.state)
	if err != nil {
		t.Fatalf("closing the Node did not release its lock: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
