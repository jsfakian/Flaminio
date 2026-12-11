package csi

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/flaminio/flaminio/control/failover"
)

const (
	testPodUID   = "0f9e0a8c-1111-4222-8333-444455556666"
	testPodsPath = "/api/v1/namespaces/app/pods?fieldSelector=spec.nodeName%3Da"
)

// fakeKube serves raw JSON objects by API path; a missing path is the API's 404.
type fakeKube struct {
	objects map[string]string
	errs    map[string]error
	user    string
	userErr error
	gets    []string
}

func (f *fakeKube) Get(_ context.Context, path string, out any) error {
	f.gets = append(f.gets, path)
	if err := f.errs[path]; err != nil {
		return err
	}
	o, ok := f.objects[path]
	if !ok {
		return fmt.Errorf("GET %s: %w", path, failover.ErrNotFound)
	}
	return json.Unmarshal([]byte(o), out)
}

func (f *fakeKube) SelfSubject(context.Context) (string, error) { return f.user, f.userErr }

func testPV(name, volume, mode, phase string) string {
	m := ""
	if mode != "" {
		m = fmt.Sprintf(`,"volumeMode":%q`, mode)
	}
	return fmt.Sprintf(`{"metadata":{"name":%q},"spec":{"csi":{"driver":%q,"volumeHandle":%q}%s,"claimRef":{"namespace":"app","name":"data"}},"status":{"phase":%q}}`,
		name, DriverName, volume, m, phase)
}

func testPods(uid, node, volumes string) string {
	return fmt.Sprintf(`{"items":[{"metadata":{"name":"web","namespace":"app","uid":"other"},"spec":{"nodeName":%q}},
		{"metadata":{"name":"web-0","namespace":"app","uid":%q},"spec":{"nodeName":%q,"volumes":[%s]}}]}`, node, uid, node, volumes)
}

const claimVolume = `{"name":"v","persistentVolumeClaim":{"claimName":"data"}}`

// mappedKube is a live API where PV pvc-1 (volume pvc-1, claim app/data) is used by the
// test pod on node a.
func mappedKube(mode string) *fakeKube {
	return &fakeKube{user: nodeServiceAccount, objects: map[string]string{
		"/api/v1/persistentvolumes/pvc-1": testPV("pvc-1", "pvc-1", mode, "Bound"),
		testPodsPath:                      testPods(testPodUID, "a", claimVolume),
	}}
}

func TestKubernetesNameGrammar(t *testing.T) {
	for s, want := range map[string]bool{
		testPodUID: true, "0F9E0A8C-1111-4222-8333-444455556666": false, "0f9e0a8c111142228333444455556666": false,
		"pod-1": false, "": false, testPodUID + "0": false,
	} {
		if kubernetesUID(s) != want {
			t.Errorf("kubernetesUID(%q) != %v", s, want)
		}
	}
	for s, want := range map[string]bool{
		"pvc-1": true, "a.b-c": true, "a": true, "": false, "A": false, "-a": false, "a-": false, "a..b": false,
		"a/b": false, "a~b": false, "a_b": false, strings.Repeat("a", 253): true, strings.Repeat("a", 254): false,
	} {
		if persistentVolumeName(s) != want {
			t.Errorf("persistentVolumeName(%q) != %v", s, want)
		}
	}
}

func TestParseTemplateRoundTrip(t *testing.T) {
	root, volume := "/var/lib/kubelet", "pvc-1"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(volume)))
	for _, tc := range []struct {
		suffix string
		kind   volumePathKind
		want   volumePathMapping
	}{
		{"plugins/kubernetes.io/csi/csi.flaminio.io/" + hash + "/globalmount", volumeStagePath, volumePathMapping{volume: volume, kind: volumeStagePath}},
		{"plugins/kubernetes.io/csi/volumeDevices/staging/pv", volumeStagePath, volumePathMapping{volume: volume, pv: "pv", kind: volumeStagePath, block: true}},
		{"plugins/kubernetes.io/csi/volumeDevices/publish/pv/" + testPodUID, volumePublishPath, volumePathMapping{volume: volume, pv: "pv", pod: testPodUID, kind: volumePublishPath, block: true}},
		{"pods/" + testPodUID + "/volumes/kubernetes.io~csi/pv/mount", volumePublishPath, volumePathMapping{volume: volume, pv: "pv", pod: testPodUID, kind: volumePublishPath}},
	} {
		path := filepath.Join(root, tc.suffix)
		if m, ok := parseTemplate(root, path, volume, tc.kind); !ok || m != tc.want || templatePath(root, m) != path || !grammatical(m) {
			t.Errorf("%s: %+v %v", tc.suffix, m, ok)
		}
		other := volumeStagePath
		if tc.kind == other {
			other = volumePublishPath
		}
		if _, ok := parseTemplate(root, path, volume, other); ok {
			t.Errorf("%s parsed as %s", tc.suffix, other)
		}
	}
	for _, path := range []string{
		root + "/plugins/kubernetes.io/csi/other.driver/" + hash + "/globalmount", // caller-chosen driver
		root + "/plugins/kubernetes.io/csi/csi.flaminio.io/" + strings.Repeat("0", 64) + "/globalmount",
		root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pv/x",
		root + "/plugins/kubernetes.io/csi/volumeDevices/publish/pv",
		root + "/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pv/mount/x",
		root + "/pods/" + testPodUID + "/volumes/other~csi/pv/mount",
		root + "/plugins/kubernetes.io/csi/volumeDevices/staging/..",
		"/var/lib/kubelet-other/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pv/mount",
		root, "/",
	} {
		for _, kind := range []volumePathKind{volumeStagePath, volumePublishPath} {
			if m, ok := parseTemplate(root, path, volume, kind); ok {
				t.Errorf("%s parsed as %+v", path, m)
			}
		}
	}
	// The structure admits names the grammar then refuses.
	m, ok := parseTemplate(root, root+"/pods/pod-1/volumes/kubernetes.io~csi/PV/mount", volume, volumePublishPath)
	if !ok || grammatical(m) {
		t.Fatalf("structure %v, grammar %v", ok, grammatical(m))
	}
}

func TestParseKubeletInventory(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	good := fmt.Sprintf(`{"schema":1,"profile":"kubernetes-v1.35.0","node":"a","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":%q,"kubelet_config_sha256":%q}`, digest, digest)
	for _, b := range []string{good, good + "\n"} {
		if inv, err := parseKubeletInventory([]byte(b)); err != nil || inv.Node != "a" || inv.KubeletRoot != "/var/lib/kubelet" {
			t.Fatalf("%+v %v", inv, err)
		}
	}
	for name, b := range map[string]string{
		"spaced":         strings.Replace(good, `"node":"a"`, `"node": "a"`, 1),
		"reordered":      strings.Replace(strings.Replace(good, `"schema":1,`, ``, 1), `}`, `,"schema":1}`, 1),
		"duplicate":      strings.Replace(good, `"node":"a"`, `"node":"b","node":"a"`, 1),
		"unknown":        strings.Replace(good, `}`, `,"extra":1}`, 1),
		"trailing":       good + "{}",
		"two newlines":   good + "\n\n",
		"schema 2":       strings.Replace(good, `"schema":1`, `"schema":2`, 1),
		"no profile":     strings.Replace(good, `"kubernetes-v1.35.0"`, `""`, 1),
		"bad node":       strings.Replace(good, `"node":"a"`, `"node":"A"`, 1),
		"relative root":  strings.Replace(good, `"/var/lib/kubelet"`, `"var/lib/kubelet"`, 1),
		"unclean root":   strings.Replace(good, `"/var/lib/kubelet"`, `"/var/lib/kubelet/"`, 1),
		"upper digest":   strings.Replace(good, digest, strings.ToUpper(digest), 1),
		"short digest":   strings.Replace(good, digest, digest[:62], 1),
		"missing digest": strings.Replace(good, fmt.Sprintf(`,"kubelet_config_sha256":%q`, digest), ``, 1),
		"null":           "null",
	} {
		if _, err := parseKubeletInventory([]byte(b)); err == nil {
			t.Errorf("%s inventory accepted", name)
		}
	}
}

type profileFixture struct {
	b         *pathBootstrap
	cfg       kubeletProfileConfig
	api       *fakeKube
	inventory string
	invErr    error
	resErr    error
	resCalls  int
}

func newProfileFixture() *profileFixture {
	digest := strings.Repeat("0", 64)
	return &profileFixture{
		b:   &pathBootstrap{rootPath: "/var/lib/kubelet", namespace: mountNamespace{1, 2}},
		cfg: kubeletProfileConfig{Profile: kubeletProfile135, Node: "a", Inventory: "/etc/flaminio/kubelet-inventory.json"},
		api: &fakeKube{user: nodeServiceAccount, objects: map[string]string{
			"/api/v1/nodes/a": `{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`,
		}},
		inventory: fmt.Sprintf(`{"schema":1,"profile":"kubernetes-v1.35.0","node":"a","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":%q,"kubelet_config_sha256":%q}`, digest, digest),
	}
}

func (f *profileFixture) qualify() (*qualifiedSession, error) {
	return qualifyKubeletProfileWith(context.Background(), f.b, f.cfg, f.api, func(path string) ([]byte, error) {
		if path != f.cfg.Inventory {
			return nil, errors.New("wrong inventory path")
		}
		return []byte(f.inventory), f.invErr
	}, func(b *pathBootstrap) error {
		f.resCalls++
		if b != f.b {
			return errors.New("other bootstrap")
		}
		return f.resErr
	})
}

func TestQualifyKubeletProfile(t *testing.T) {
	f := newProfileFixture()
	s, err := f.qualify()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.qualified(); err != nil || s.bootstrap != f.b || s.profile.mapper == nil || s.profile.mapper.node != "a" || len(s.profile.mappings) != 0 || f.b.closed {
		t.Fatalf("session %+v err %v", s.profile, err)
	}
	for name, change := range map[string]func(*profileFixture){
		"other profile": func(f *profileFixture) { f.cfg.Profile = "kubernetes-v1.34.0" },
		"no profile":    func(f *profileFixture) { f.cfg.Profile = "" },
		"bad node name": func(f *profileFixture) { f.cfg.Node = "A" },
		"vendor kubelet": func(f *profileFixture) {
			f.api.objects["/api/v1/nodes/a"] = strings.Replace(f.api.objects["/api/v1/nodes/a"], "v1.35.0", "v1.35.0+k3s1", 1)
		},
		"patch kubelet": func(f *profileFixture) {
			f.api.objects["/api/v1/nodes/a"] = strings.Replace(f.api.objects["/api/v1/nodes/a"], "v1.35.0", "v1.35.1", 1)
		},
		"no kubelet version": func(f *profileFixture) { f.api.objects["/api/v1/nodes/a"] = `{"metadata":{"name":"a"}}` },
		"other node object": func(f *profileFixture) {
			f.api.objects["/api/v1/nodes/a"] = strings.Replace(f.api.objects["/api/v1/nodes/a"], `"a"`, `"b"`, 1)
		},
		"node missing":         func(f *profileFixture) { delete(f.api.objects, "/api/v1/nodes/a") },
		"node read fails":      func(f *profileFixture) { f.api.errs = map[string]error{"/api/v1/nodes/a": errors.New("timeout")} },
		"other identity":       func(f *profileFixture) { f.api.user = "system:serviceaccount:flaminio-system:default" },
		"identity read fails":  func(f *profileFixture) { f.api.userErr = errors.New("forbidden") },
		"inventory unreadable": func(f *profileFixture) { f.invErr = errors.New("not root-owned") },
		"inventory malformed":  func(f *profileFixture) { f.inventory = "{}" },
		"inventory node":       func(f *profileFixture) { f.inventory = strings.Replace(f.inventory, `"node":"a"`, `"node":"b"`, 1) },
		"inventory root": func(f *profileFixture) {
			f.inventory = strings.Replace(f.inventory, `/var/lib/kubelet`, `/data/kubelet`, 1)
		},
		"inventory profile": func(f *profileFixture) { f.inventory = strings.Replace(f.inventory, `v1.35.0`, `v1.34.0`, 1) },
		"resources changed": func(f *profileFixture) { f.resErr = errors.New("namespace differs") },
	} {
		f := newProfileFixture()
		change(f)
		s, err := f.qualify()
		if err == nil || s != nil || !f.b.closed {
			t.Errorf("%s: session %v err %v closed %v", name, s, err, f.b.closed)
		}
	}
	// Refusals before the API is read make no API call.
	f = newProfileFixture()
	f.resErr = errors.New("lock released")
	if _, err := f.qualify(); err == nil || len(f.api.gets) != 0 {
		t.Fatalf("API read after resources refused: %v", f.api.gets)
	}
	if _, err := qualifyKubeletProfileWith(context.Background(), &pathBootstrap{}, f.cfg, nil, nil, nil); err == nil {
		t.Fatal("no API client accepted")
	}
}

func TestKubeMapperVerify(t *testing.T) {
	ctx := context.Background()
	stagePV := volumePathMapping{volume: "pvc-1", pv: "pvc-1", kind: volumeStagePath, block: true}
	publishFS := volumePathMapping{volume: "pvc-1", pv: "pvc-1", pod: testPodUID, kind: volumePublishPath}
	publishBlock := publishFS
	publishBlock.block = true

	k := &kubeMapper{api: &fakeKube{}, node: "a"}
	if err := k.verify(ctx, volumePathMapping{volume: "pvc-1", kind: volumeStagePath}); err != nil || len(k.api.(*fakeKube).gets) != 0 {
		t.Fatalf("filesystem stage: %v %v", err, k.api.(*fakeKube).gets)
	}
	for _, tc := range []struct {
		name string
		mode string
		m    volumePathMapping
	}{{"block stage", "Block", stagePV}, {"fs publish", "", publishFS}, {"fs publish explicit", "Filesystem", publishFS}, {"block publish", "Block", publishBlock}} {
		api := mappedKube(tc.mode)
		if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, tc.m); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.m.kind == volumePublishPath && (len(api.gets) != 2 || api.gets[1] != testPodsPath) {
			t.Errorf("%s: reads %v", tc.name, api.gets)
		}
	}
	ephemeral := mappedKube("")
	ephemeral.objects["/api/v1/persistentvolumes/pvc-1"] = strings.Replace(ephemeral.objects["/api/v1/persistentvolumes/pvc-1"], `"name":"data"`, `"name":"web-0-scratch"`, 1)
	ephemeral.objects[testPodsPath] = testPods(testPodUID, "a", `{"name":"scratch","ephemeral":{"volumeClaimTemplate":{}}}`)
	if err := (&kubeMapper{api: ephemeral, node: "a"}).verify(ctx, publishFS); err != nil {
		t.Fatalf("generic ephemeral volume: %v", err)
	}

	pvPath := "/api/v1/persistentvolumes/pvc-1"
	for name, tc := range map[string]struct {
		m      volumePathMapping
		change func(*fakeKube)
	}{
		"pv missing":   {publishFS, func(f *fakeKube) { delete(f.objects, pvPath) }},
		"other driver": {publishFS, func(f *fakeKube) { f.objects[pvPath] = strings.Replace(f.objects[pvPath], DriverName, "other.csi", 1) }},
		"other handle": {publishFS, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-2", "", "Bound") }},
		"other name":   {publishFS, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-2", "pvc-1", "", "Bound") }},
		"not csi":      {publishFS, func(f *fakeKube) { f.objects[pvPath] = `{"metadata":{"name":"pvc-1"},"status":{"phase":"Bound"}}` }},
		"block for fs": {publishFS, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "Block", "Bound") }},
		"fs for block": {stagePV, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "", "Bound") }},
		"unknown mode": {publishFS, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "Other", "Bound") }},
		"released":     {stagePV, func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "Block", "Released") }},
		"no claim": {publishFS, func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"namespace":"app","name":"data"`, `"namespace":"","name":""`, 1)
		}},
		"pod missing":   {publishFS, func(f *fakeKube) { f.objects[testPodsPath] = `{"items":[]}` }},
		"pod elsewhere": {publishFS, func(f *fakeKube) { f.objects[testPodsPath] = testPods(testPodUID, "b", claimVolume) }},
		"pod other claim": {publishFS, func(f *fakeKube) {
			f.objects[testPodsPath] = testPods(testPodUID, "a", `{"name":"v","persistentVolumeClaim":{"claimName":"other"}}`)
		}},
		"pod no volumes": {publishFS, func(f *fakeKube) { f.objects[testPodsPath] = testPods(testPodUID, "a", "") }},
		"pod duplicated": {publishFS, func(f *fakeKube) {
			f.objects[testPodsPath] = strings.Replace(testPods(testPodUID, "a", claimVolume), `"uid":"other"`, `"uid":"`+testPodUID+`"`, 1)
		}},
		"pod other ns": {publishFS, func(f *fakeKube) {
			f.objects[testPodsPath] = strings.Replace(testPods(testPodUID, "a", claimVolume), `"web-0","namespace":"app"`, `"web-0","namespace":"other"`, 1)
		}},
		"ephemeral by name": {publishFS, func(f *fakeKube) {
			f.objects[testPodsPath] = testPods(testPodUID, "a", `{"name":"data","ephemeral":{}}`)
		}},
	} {
		api := mappedKube("")
		if tc.m.block {
			api = mappedKube("Block")
		}
		tc.change(api)
		if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, tc.m); !errors.Is(err, errUnmapped) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, path := range map[string]string{"pv read": pvPath, "pod list": testPodsPath} {
		api := mappedKube("")
		api.errs = map[string]error{path: errors.New("connection refused")}
		if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, publishFS); err == nil || errors.Is(err, errUnmapped) {
			t.Errorf("%s failure: %v", name, err)
		}
	}
}

func TestSessionAdmitRebuildsMappings(t *testing.T) {
	ctx := context.Background()
	root := "/var/lib/kubelet"
	s := fixturePathSession(root)
	// A fixture profile keeps its static table.
	s.profile.mappings["/x"] = volumePathMapping{volume: "v"}
	if err := s.admit(ctx, nil, "v", pathAdmission{path: root + "/nope", kind: volumeStagePath, live: true}); err != nil || len(s.profile.mappings) != 1 {
		t.Fatalf("fixture admit: %v %v", err, s.profile.mappings)
	}
	api := mappedKube("")
	s.profile.mapper = &kubeMapper{api: api, node: "a"}
	target := root + "/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pvc-1/mount"
	stage := filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("pvc-1"))), "globalmount")
	recorded := root + "/pods/" + strings.Replace(testPodUID, "0f9e", "1f9e", 1) + "/volumes/kubernetes.io~csi/pvc-9/mount"
	records := []ownerRecord{
		{Path: recorded, Volume: "pvc-9", Kind: volumePublishPath, Capability: ownerCapability{AccessType: "mount"}},
		{Path: root + "/pods/pod-1/volumes/kubernetes.io~csi/pvc-8/mount", Volume: "pvc-8", Kind: volumePublishPath}, // not grammatical
		{Path: root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pvc-7", Volume: "pvc-7", Kind: volumeStagePath, Capability: ownerCapability{AccessType: "mount"}},
	}
	if err := s.admit(ctx, records, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: stage, kind: volumeStagePath}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.profile.mappings["/x"]; ok || len(s.profile.mappings) != 3 {
		t.Fatalf("table %v", s.profile.mappings)
	}
	for _, c := range []struct {
		path, volume string
		kind         volumePathKind
	}{{target, "pvc-1", volumePublishPath}, {stage, "pvc-1", volumeStagePath}, {recorded, "pvc-9", volumePublishPath}} {
		if _, err := s.mapping(c.path, c.volume, c.kind); err != nil {
			t.Errorf("%s: %v", c.path, err)
		}
	}
	// Records only: cleanup after the API objects are gone needs no read.
	api.objects, api.gets = map[string]string{}, nil
	if err := s.admit(ctx, records, "pvc-9", pathAdmission{path: recorded, kind: volumePublishPath}); err != nil || len(api.gets) != 0 {
		t.Fatalf("recorded cleanup: %v %v", err, api.gets)
	}
	if _, err := s.mapping(target, "pvc-1", volumePublishPath); err == nil {
		t.Fatal("an earlier RPC's live mapping survived the rebuild")
	}
	// A path to adopt is read live, so a gone PV refuses it, and it is not left mapped.
	err := s.admit(ctx, records, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true})
	if !errors.Is(err, errUnmapped) {
		t.Fatalf("adoption without API objects: %v", err)
	}
	if _, err := s.mapping(target, "pvc-1", volumePublishPath); err == nil {
		t.Fatal("refused path mapped")
	}
	if _, err := s.mapping(recorded, "pvc-9", volumePublishPath); err != nil {
		t.Fatalf("recorded mapping lost on refusal: %v", err)
	}
	// The request's path wins over another volume's record there.
	if err := s.admit(ctx, records, "pvc-5", pathAdmission{path: recorded, kind: volumePublishPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mapping(recorded, "pvc-5", volumePublishPath); err != nil {
		t.Fatalf("request mapping: %v", err)
	}
	for name, a := range map[string]pathAdmission{
		"non-UID pod":   {path: root + "/pods/pod-1/volumes/kubernetes.io~csi/pvc-1/mount", kind: volumePublishPath},
		"upper PV name": {path: root + "/plugins/kubernetes.io/csi/volumeDevices/staging/PVC-1", kind: volumeStagePath},
		"not template":  {path: root + "/pods/x", kind: volumePublishPath},
	} {
		if err := s.admit(ctx, nil, "pvc-1", a); !errors.Is(err, errUnmapped) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (&qualifiedSession{}).admit(ctx, nil, "pvc-1"); !errors.Is(err, errUnqualifiedPaths) {
		t.Fatalf("unqualified admit: %v", err)
	}
}

// --- Independent checks of U7a (issue #79, 79-U7a-1…5): written from the plan ---

// countingKube counts every API call, to check the qualification order (79-U7a-5).
type countingKube struct {
	*fakeKube
	selfSubjects int
}

func (c *countingKube) SelfSubject(ctx context.Context) (string, error) {
	c.selfSubjects++
	return c.fakeKube.SelfSubject(ctx)
}

const goodNode = `{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`

type qualifyCase struct {
	b                              *pathBootstrap
	cfg                            kubeletProfileConfig
	api                            *countingKube
	inventory                      string
	resErr                         error
	inventoryReads, resourceChecks int
	inventoryPath                  string
	session                        *qualifiedSession
	err                            error
}

func newQualifyCase() *qualifyCase {
	d := strings.Repeat("c", 64)
	return &qualifyCase{
		b:   &pathBootstrap{rootPath: "/var/lib/kubelet", namespace: mountNamespace{7, 9}},
		cfg: kubeletProfileConfig{Profile: "kubernetes-v1.35.0", Node: "a", Inventory: "/etc/flaminio/inventory.json"},
		api: &countingKube{fakeKube: &fakeKube{user: "system:serviceaccount:flaminio-system:flaminio-csi-node", objects: map[string]string{
			"/api/v1/nodes/a": goodNode,
		}}},
		inventory: `{"schema":1,"profile":"kubernetes-v1.35.0","node":"a","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":"` + d + `","kubelet_config_sha256":"` + d + `"}`,
	}
}

func (c *qualifyCase) run() *qualifyCase {
	c.session, c.err = qualifyKubeletProfileWith(context.Background(), c.b, c.cfg, c.api, func(p string) ([]byte, error) {
		c.inventoryReads++
		c.inventoryPath = p
		return []byte(c.inventory), nil
	}, func(*pathBootstrap) error {
		c.resourceChecks++
		return c.resErr
	})
	return c
}

func (c *qualifyCase) refused(t *testing.T, name string) {
	t.Helper()
	if c.err == nil || c.session != nil || !c.b.closed || !strings.Contains(c.err.Error(), "kubelet profile refused") {
		t.Errorf("%s: session %v err %v bootstrap closed %v", name, c.session, c.err, c.b.closed)
	}
}

// The kubelet version must be exactly v1.35.0: any other release, a vendor build or an
// empty or absent status is another profile (79-U7a-5; the appendix: "A vendor-patched
// binary with the same version is not this profile").
func TestQualifyKubeletVersionIsExact(t *testing.T) {
	for _, v := range []string{
		"v1.35.0+k3s1", "v1.35.0+rke2r1", "v1.35.0-eks-1a2b3c", "v1.35.0-gke.100", "v1.35.0-rc.1", "v1.35.0-alpha.0",
		"v1.35.1", "v1.35.10", "v1.34.9", "v1.36.0", "1.35.0", "V1.35.0", "v1.35", "v1.35.0 ", " v1.35.0", "v1.35.0\n", "",
	} {
		c := newQualifyCase()
		c.api.objects["/api/v1/nodes/a"] = fmt.Sprintf(`{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":%q}}}`, v)
		c.run().refused(t, "kubelet "+strconv.Quote(v))
		if c.api.selfSubjects != 0 {
			t.Errorf("kubelet %q: identity read after the version refused", v)
		}
	}
	for name, node := range map[string]string{
		"no status":        `{"metadata":{"name":"a"}}`,
		"empty nodeInfo":   `{"metadata":{"name":"a"},"status":{"nodeInfo":{}}}`,
		"null status":      `{"metadata":{"name":"a"},"status":null}`,
		"no metadata":      `{"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`,
		"another node":     `{"metadata":{"name":"b"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.0"}}}`,
		"version as label": `{"metadata":{"name":"a","labels":{"kubeletVersion":"v1.35.0"}},"status":{"nodeInfo":{"kubeletVersion":"v1.34.0"}}}`,
		"not an object":    `[]`,
	} {
		c := newQualifyCase()
		c.api.objects["/api/v1/nodes/a"] = node
		c.run().refused(t, name)
	}
	c := newQualifyCase().run()
	if c.err != nil || c.session == nil {
		t.Fatalf("exact v1.35.0: %v", c.err)
	}
}

// The API identity must be exactly the service account the admission policy exempts.
func TestQualifyIdentityIsExactlyTheExemptServiceAccount(t *testing.T) {
	for _, u := range []string{
		"", "system:admin", "admin", "flaminio-csi-node", "system:serviceaccount:flaminio-system:flaminio-csi-controller",
		"system:serviceaccount:flaminio-system:default", "system:serviceaccount:default:flaminio-csi-node",
		"system:serviceaccount:flaminio-system:flaminio-csi-node-x", "system:serviceaccount:flaminio-system:flaminio-csi-node ",
		"System:ServiceAccount:flaminio-system:flaminio-csi-node", "system:serviceaccount:flaminio-system-x:flaminio-csi-node",
		"system:node:a", "system:serviceaccount:flaminio-system:flaminio-csi-node:x",
	} {
		c := newQualifyCase()
		c.api.user = u
		c.run().refused(t, "identity "+strconv.Quote(u))
	}
	c := newQualifyCase()
	c.api.userErr = fmt.Errorf("POST selfsubjectreviews: %w", failover.ErrNotFound)
	c.run().refused(t, "no SelfSubjectReview API")
}

// The profile flag is exactly kubernetes-v1.35.0, and the inventory must name this node,
// this profile and the bootstrap's kubelet root, not a neighbour of it.
func TestQualifyProfileAndInventoryMustNameThisNode(t *testing.T) {
	for _, p := range []string{"kubernetes-v1.35.1", "Kubernetes-v1.35.0", "kubernetes-v1.35.0 ", "kubernetes-v1.35", "k3s-v1.35.0", "v1.35.0"} {
		c := newQualifyCase()
		c.cfg.Profile = p
		c.run().refused(t, "profile "+strconv.Quote(p))
		if c.inventoryReads != 0 || c.resourceChecks != 0 || len(c.api.gets) != 0 || c.api.selfSubjects != 0 {
			t.Errorf("profile %q: later checks ran: inventory %d resources %d gets %v", p, c.inventoryReads, c.resourceChecks, c.api.gets)
		}
	}
	for _, n := range []string{"", "a_b", "a/b", "-a", "a..b", strings.Repeat("a", 254)} {
		c := newQualifyCase()
		c.cfg.Node = n
		c.run().refused(t, "node "+strconv.Quote(n))
	}
	for name, change := range map[string]func(*qualifyCase){
		"root prefix": func(c *qualifyCase) {
			c.inventory = strings.Replace(c.inventory, `"/var/lib/kubelet"`, `"/var/lib/kubelet2"`, 1)
		},
		"root parent": func(c *qualifyCase) {
			c.inventory = strings.Replace(c.inventory, `"/var/lib/kubelet"`, `"/var/lib"`, 1)
		},
		"root child": func(c *qualifyCase) {
			c.inventory = strings.Replace(c.inventory, `"/var/lib/kubelet"`, `"/var/lib/kubelet/pods"`, 1)
		},
		"bootstrap root": func(c *qualifyCase) { c.b.rootPath = "/data/kubelet" },
		"node prefix":    func(c *qualifyCase) { c.inventory = strings.Replace(c.inventory, `"node":"a"`, `"node":"a.b"`, 1) },
		"config node":    func(c *qualifyCase) { c.cfg.Node = "b" },
		"profile release": func(c *qualifyCase) {
			c.inventory = strings.Replace(c.inventory, `kubernetes-v1.35.0`, `kubernetes-v1.35.1`, 1)
		},
		"empty inventory": func(c *qualifyCase) { c.inventory = "" },
	} {
		c := newQualifyCase()
		change(c)
		c.run().refused(t, name)
		if c.resourceChecks != 0 || len(c.api.gets) != 0 || c.api.selfSubjects != 0 {
			t.Errorf("%s: checks after the inventory ran: resources %d gets %v identity %d", name, c.resourceChecks, c.api.gets, c.api.selfSubjects)
		}
	}
	c := newQualifyCase()
	c.cfg.Inventory = "/srv/inventory/a.json"
	if c.run(); c.err != nil || c.inventoryPath != "/srv/inventory/a.json" {
		t.Fatalf("inventory read from %q: %v", c.inventoryPath, c.err)
	}
}

// Qualification order (79-U7a-5): the resources are checked before any API read, the Node
// before the identity; on success every check ran once and the session is bound to this
// bootstrap, its root and namespace, and a mapper for this node with no mapping yet.
func TestQualifyOrderAndSession(t *testing.T) {
	c := newQualifyCase()
	c.resErr = errors.New("flock released")
	c.run().refused(t, "resources")
	if c.inventoryReads != 1 || len(c.api.gets) != 0 || c.api.selfSubjects != 0 {
		t.Fatalf("after a resource refusal: inventory %d gets %v identity %d", c.inventoryReads, c.api.gets, c.api.selfSubjects)
	}
	c = newQualifyCase()
	c.api.errs = map[string]error{"/api/v1/nodes/a": errors.New("connection refused")}
	c.run().refused(t, "node read")
	if c.api.selfSubjects != 0 {
		t.Fatal("identity read after the Node read failed")
	}

	c = newQualifyCase()
	c.cfg.Node = "node-1.example"
	c.inventory = strings.Replace(c.inventory, `"node":"a"`, `"node":"node-1.example"`, 1)
	c.api.objects = map[string]string{"/api/v1/nodes/node-1.example": strings.Replace(goodNode, `"a"`, `"node-1.example"`, 1)}
	c.run()
	if c.err != nil || c.inventoryReads != 1 || c.resourceChecks != 1 || len(c.api.gets) != 1 || c.api.gets[0] != "/api/v1/nodes/node-1.example" || c.api.selfSubjects != 1 {
		t.Fatalf("qualify: %v inventory %d resources %d gets %v identity %d", c.err, c.inventoryReads, c.resourceChecks, c.api.gets, c.api.selfSubjects)
	}
	s := c.session
	if s.bootstrap != c.b || c.b.closed || s.qualified() != nil || s.profile.name != kubeletProfile135 || s.profile.root != "/var/lib/kubelet" ||
		s.profile.namespace != (mountNamespace{7, 9}) || s.profile.mapper == nil || s.profile.mapper.node != "node-1.example" || s.profile.mapper.api != kubeAPI(c.api) {
		t.Fatalf("session %+v mapper %+v", s.profile, s.profile.mapper)
	}
	// A fresh session maps nothing until an RPC admits its paths.
	target := "/var/lib/kubelet/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pvc-1/mount"
	if _, err := s.mapping(target, "pvc-1", volumePublishPath); err == nil {
		t.Fatal("a path is mapped before any admission")
	}

	if _, err := qualifyKubeletProfileWith(context.Background(), nil, c.cfg, c.api, nil, nil); err == nil {
		t.Fatal("no bootstrap accepted")
	}
}

// Every refusal closes the bootstrap's own descriptors, not just its flag: the lifetime
// flock, private state, root and namespace (79-U7a-5: "Any refusal closes the bootstrap,
// before a listener exists").
func TestQualifyRefusalClosesBootstrapDescriptors(t *testing.T) {
	open := func(t *testing.T) (*pathBootstrap, []*os.File) {
		var files []*os.File
		for i := 0; i < 4; i++ {
			f, err := os.CreateTemp(t.TempDir(), "fd")
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
			t.Cleanup(func() { _ = f.Close() })
		}
		return &pathBootstrap{rootPath: "/var/lib/kubelet", lock: files[0], state: files[1], root: files[2], ns: files[3]}, files
	}
	for name, change := range map[string]func(*qualifyCase){
		"profile":   func(c *qualifyCase) { c.cfg.Profile = "kubernetes-v1.34.0" },
		"inventory": func(c *qualifyCase) { c.inventory = "{}" },
		"resources": func(c *qualifyCase) { c.resErr = errors.New("namespace changed") },
		"kubelet": func(c *qualifyCase) {
			c.api.objects["/api/v1/nodes/a"] = strings.Replace(goodNode, "v1.35.0", "v1.35.0+k3s1", 1)
		},
		"identity": func(c *qualifyCase) { c.api.user = "system:serviceaccount:flaminio-system:default" },
	} {
		c := newQualifyCase()
		var files []*os.File
		c.b, files = open(t)
		change(c)
		c.run().refused(t, name)
		for i, f := range files {
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Errorf("%s: bootstrap descriptor %d left open", name, i)
			}
		}
	}
	c := newQualifyCase()
	var files []*os.File
	c.b, files = open(t)
	if c.run(); c.err != nil {
		t.Fatal(c.err)
	}
	for i, f := range files {
		if _, err := f.Stat(); err != nil {
			t.Errorf("qualified session lost descriptor %d: %v", i, err)
		}
	}
}

// The appendix's four templates, derived here from its text rather than from templatePath:
// each round-trips, the filesystem stage is kubelet's SHA-256 of the volume handle under
// this driver, and every near miss is refused.
func TestKubeletTemplatesFromTheAppendix(t *testing.T) {
	root, volume, pv, uid := "/var/lib/kubelet", "pvc-0a1b2c", "pvc-0a1b2c.sub-x", "123e4567-e89b-42d3-a456-426614174000"
	sum := sha256.Sum256([]byte(volume))
	hash := hex.EncodeToString(sum[:])
	fsStage := root + "/plugins/kubernetes.io/csi/csi.flaminio.io/" + hash + "/globalmount"
	fsPublish := root + "/pods/" + uid + "/volumes/kubernetes.io~csi/" + pv + "/mount"
	blockStage := root + "/plugins/kubernetes.io/csi/volumeDevices/staging/" + pv
	blockPublish := root + "/plugins/kubernetes.io/csi/volumeDevices/publish/" + pv + "/" + uid
	for _, tc := range []struct {
		path  string
		kind  volumePathKind
		block bool
		pv    string
		pod   string
	}{{fsStage, volumeStagePath, false, "", ""}, {fsPublish, volumePublishPath, false, pv, uid}, {blockStage, volumeStagePath, true, pv, ""}, {blockPublish, volumePublishPath, true, pv, uid}} {
		m, ok := parseTemplate(root, tc.path, volume, tc.kind)
		want := volumePathMapping{volume: volume, pv: tc.pv, pod: tc.pod, kind: tc.kind, block: tc.block}
		if !ok || m != want || !grammatical(m) || templatePath(root, m) != tc.path {
			t.Errorf("%s: %+v %v", tc.path, m, ok)
		}
		// The stage hash is the handle's: another volume's request does not parse.
		if _, ok := parseTemplate(root, tc.path, "pvc-other", tc.kind); ok == (tc.path == fsStage) {
			t.Errorf("%s with another volume: parsed %v", tc.path, ok)
		}
		// A root "/" and a root with a shared prefix do not confuse the templates.
		if _, ok := parseTemplate(root+"/x", tc.path, volume, tc.kind); ok {
			t.Errorf("%s parsed under another root", tc.path)
		}
		if _, ok := parseTemplate("/var/lib/kube", tc.path, volume, tc.kind); ok {
			t.Errorf("%s parsed under a prefix root", tc.path)
		}
	}
	// The hash is of the handle, in lowercase hex: not of the PV name, not uppercase, not
	// another digest length.
	pvSum := sha256.Sum256([]byte(pv))
	for _, bad := range []string{
		strings.Replace(fsStage, hash, strings.ToUpper(hash), 1),
		strings.Replace(fsStage, hash, hex.EncodeToString(pvSum[:]), 1),
		strings.Replace(fsStage, hash, hash[:63], 1),
		strings.Replace(fsStage, hash, hash+"0", 1),
		// A caller-chosen driver component (79-U7a-2: "no caller-controlled driver component").
		strings.Replace(fsStage, "csi.flaminio.io", "csi.flaminio.io.evil", 1),
		strings.Replace(fsStage, "csi.flaminio.io", "other.csi.io", 1),
		strings.Replace(fsStage, "csi.flaminio.io", "volumeDevices", 1),
		strings.Replace(fsStage, "csi.flaminio.io", "..", 1),
		strings.Replace(fsStage, "/globalmount", "/mount", 1),
		strings.Replace(fsStage, "kubernetes.io/csi", "kubernetes.io~csi", 1),
		// Extra or missing components, traversal and empty components.
		fsStage + "/x", strings.TrimSuffix(fsStage, "/globalmount"), fsPublish + "/x", strings.TrimSuffix(fsPublish, "/mount"),
		blockStage + "/x", blockPublish + "/x", strings.TrimSuffix(blockPublish, "/"+uid),
		root + "/pods/" + uid + "/volumes/kubernetes.io~csi/../mount",
		root + "/pods/../volumes/kubernetes.io~csi/" + pv + "/mount",
		root + "/pods/" + uid + "/volumes/kubernetes.io~csi/./mount",
		root + "/pods//volumes/kubernetes.io~csi/" + pv + "/mount",
		root + "/plugins/kubernetes.io/csi/volumeDevices/staging/.",
		root + "/plugins/kubernetes.io/csi/volumeDevices/publish/" + pv + "/..",
		root + "/plugins/kubernetes.io/csi/volumeDevices/publish/../" + uid,
		root + "/pods/" + uid + "/volumes/kubernetes.io~csi/" + pv + "/../" + pv + "/mount",
		strings.Replace(fsPublish, "kubernetes.io~csi", "kubernetes.io~empty-dir", 1),
		strings.Replace(fsPublish, "/volumes/", "/volumeDevices/", 1),
		strings.Replace(blockStage, "/staging/", "/publish/", 1),
		strings.Replace(blockPublish, "/publish/", "/staging/", 1),
		strings.Replace(blockStage, "volumeDevices", "volumedevices", 1),
		"/var/lib/kubelet2/pods/" + uid + "/volumes/kubernetes.io~csi/" + pv + "/mount",
	} {
		for _, kind := range []volumePathKind{volumeStagePath, volumePublishPath} {
			if m, ok := parseTemplate(root, bad, volume, kind); ok {
				t.Errorf("%s parsed as %s %+v", bad, kind, m)
			}
		}
	}
	// The wrong kind for each template is refused (a stage path is not a publish target).
	for path, kind := range map[string]volumePathKind{fsStage: volumePublishPath, fsPublish: volumeStagePath, blockStage: volumePublishPath, blockPublish: volumeStagePath} {
		if _, ok := parseTemplate(root, path, volume, kind); ok {
			t.Errorf("%s parsed as %s", path, kind)
		}
	}
}

// The grammar (79-U7a-4): POD_UID is a canonical lowercase UUID; PV_NAME a DNS-1123
// subdomain of at most 253 bytes. A structurally valid path with another name is refused.
func TestKubeletTemplateGrammar(t *testing.T) {
	root, volume := "/var/lib/kubelet", "pvc-1"
	for _, uid := range []string{
		"123E4567-E89B-42D3-A456-426614174000", "123e4567-e89b-42d3-a456-42661417400A", "123e4567e89b42d3a456426614174000",
		"{123e4567-e89b-42d3-a456-426614174000}", "urn:uuid:123e4567-e89b-42d3-a456-426614174000", "123e4567-e89b-42d3-a456-4266141740000",
		"123e4567-e89b-42d3-a456-42661417400", "123e4567-e89b-42d3-a456_426614174000", "123e4567-e89b-42d3-a456-42661417400g",
		"pod-1", "static-pod-hash-0123456789abcdef", "",
	} {
		for _, path := range []string{
			root + "/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/mount",
			root + "/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/" + uid,
		} {
			if m, ok := parseTemplate(root, path, volume, volumePublishPath); ok && grammatical(m) {
				t.Errorf("pod UID %q accepted in %s", uid, path)
			}
		}
	}
	for _, pv := range []string{
		"PVC-1", "pvc_1", "pvc 1", "-pvc", "pvc-", ".pvc", "pvc.", "pvc..1", "pvc.-1", "pvc-.1", "pvc~1", "pvc:1", "pvç", strings.Repeat("a", 254),
	} {
		for _, tc := range []struct {
			path string
			kind volumePathKind
		}{
			{root + "/pods/" + testPodUID + "/volumes/kubernetes.io~csi/" + pv + "/mount", volumePublishPath},
			{root + "/plugins/kubernetes.io/csi/volumeDevices/staging/" + pv, volumeStagePath},
			{root + "/plugins/kubernetes.io/csi/volumeDevices/publish/" + pv + "/" + testPodUID, volumePublishPath},
		} {
			if m, ok := parseTemplate(root, tc.path, volume, tc.kind); ok && grammatical(m) {
				t.Errorf("PV name %q accepted in %s", pv, tc.path)
			}
		}
	}
	for _, uid := range []string{"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", testPodUID} {
		if !kubernetesUID(uid) {
			t.Errorf("canonical UID %q refused", uid)
		}
	}
	for _, pv := range []string{"a", "0", "pvc-1", "a.b.c", "1-2.3-4", strings.Repeat("a", 253), strings.Repeat("a", 63) + "." + strings.Repeat("b", 63)} {
		if !persistentVolumeName(pv) {
			t.Errorf("PV name %q refused", pv)
		}
	}
}

// fsStagePath is the filesystem stage of volume under root.
func fsStagePath(root, volume string) string {
	sum := sha256.Sum256([]byte(volume))
	return root + "/plugins/kubernetes.io/csi/csi.flaminio.io/" + hex.EncodeToString(sum[:]) + "/globalmount"
}

// Live mapping (79-U7a-2) near misses the implementer's table does not cover.
func TestKubeMapperVerifyNearMisses(t *testing.T) {
	ctx := context.Background()
	pvPath := "/api/v1/persistentvolumes/pvc-1"
	publishFS := volumePathMapping{volume: "pvc-1", pv: "pvc-1", pod: testPodUID, kind: volumePublishPath}
	publishBlock := publishFS
	publishBlock.block = true
	stageBlock := volumePathMapping{volume: "pvc-1", pv: "pvc-1", kind: volumeStagePath, block: true}
	pod := func(name, ns, uid, node, volumes string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q,"uid":%q},"spec":{"nodeName":%q,"volumes":[%s]}}`, name, ns, uid, node, volumes)
	}
	list := func(pods ...string) string { return `{"items":[` + strings.Join(pods, ",") + `]}` }

	for name, tc := range map[string]struct {
		m      volumePathMapping
		mode   string
		change func(*fakeKube)
	}{
		// Two pods with the UID, both using the claim: not a single pod.
		"two pods use the claim": {publishFS, "", func(f *fakeKube) {
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "a", claimVolume), pod("web-1", "app", testPodUID, "a", claimVolume))
		}},
		"pod UID differs in case": {publishFS, "", func(f *fakeKube) {
			f.objects[testPodsPath] = list(pod("web-0", "app", strings.ToUpper(testPodUID), "a", claimVolume))
		}},
		"pod with no node": {publishFS, "", func(f *fakeKube) {
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "", claimVolume))
		}},
		"pod on a node with this prefix": {publishFS, "", func(f *fakeKube) {
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "a2", claimVolume))
		}},
		// A generic ephemeral volume's claim is <pod>-<volume> of this pod, nothing else.
		"another pod's ephemeral claim": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"name":"data"`, `"name":"web-1-scratch"`, 1)
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "a", `{"name":"scratch","ephemeral":{"volumeClaimTemplate":{}}}`))
		}},
		"emptyDir with the ephemeral name": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"name":"data"`, `"name":"web-0-scratch"`, 1)
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "a", `{"name":"scratch","emptyDir":{}}`))
		}},
		"ephemeral null": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"name":"data"`, `"name":"web-0-scratch"`, 1)
			f.objects[testPodsPath] = list(pod("web-0", "app", testPodUID, "a", `{"name":"scratch","ephemeral":null}`))
		}},
		"claim of the same name in another namespace": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"namespace":"app"`, `"namespace":"other"`, 1)
			f.objects["/api/v1/namespaces/other/pods?fieldSelector=spec.nodeName%3Da"] = list(pod("web-0", "app", testPodUID, "a", claimVolume))
		}},
		"claimRef without a name": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"name":"data"`, `"name":""`, 1)
		}},
		"claimRef without a namespace": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"namespace":"app",`, ``, 1)
		}},
		"phase Available":   {stageBlock, "Block", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "Block", "Available") }},
		"phase Pending":     {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "", "Pending") }},
		"phase Failed":      {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "", "Failed") }},
		"phase lowercase":   {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "", "bound") }},
		"no phase":          {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "", "") }},
		"mode lowercase":    {stageBlock, "Block", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "block", "Bound") }},
		"fs mode lowercase": {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "filesystem", "Bound") }},
		"empty mode": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(testPV("pvc-1", "pvc-1", "x", "Bound"), `"volumeMode":"x"`, `"volumeMode":""`, 1)
		}},
		"fs PV for block publish": {publishBlock, "Block", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "pvc-1", "Filesystem", "Bound") }},
		"handle differs in case":  {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("pvc-1", "PVC-1", "", "Bound") }},
		"driver prefix": {publishFS, "", func(f *fakeKube) {
			f.objects[pvPath] = strings.Replace(f.objects[pvPath], `"driver":"`+DriverName+`"`, `"driver":"`+DriverName+`.x"`, 1)
		}},
		"PV object not found under its name": {publishFS, "", func(f *fakeKube) { f.objects[pvPath] = testPV("", "pvc-1", "", "Bound") }},
	} {
		api := mappedKube(tc.mode)
		tc.change(api)
		if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, tc.m); !errors.Is(err, errUnmapped) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// The pod list is the claim's namespace, filtered to this node; no read carries a
	// resourceVersion (live, not an informer cache); a block stage reads only its PV.
	api := mappedKube("")
	api.objects[pvPath] = strings.Replace(api.objects[pvPath], `"namespace":"app"`, `"namespace":"team-x"`, 1)
	teamPods := "/api/v1/namespaces/team-x/pods?fieldSelector=spec.nodeName%3Dnode-1.example"
	api.objects[teamPods] = list(pod("web-0", "team-x", testPodUID, "node-1.example", claimVolume))
	if err := (&kubeMapper{api: api, node: "node-1.example"}).verify(ctx, publishFS); err != nil {
		t.Fatalf("claim namespace team-x: %v", err)
	}
	if len(api.gets) != 2 || api.gets[0] != pvPath || api.gets[1] != teamPods {
		t.Fatalf("reads %v", api.gets)
	}
	api = mappedKube("Block")
	if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, stageBlock); err != nil || len(api.gets) != 1 || api.gets[0] != pvPath {
		t.Fatalf("block stage: %v reads %v", err, api.gets)
	}
	for _, g := range api.gets {
		if strings.Contains(g, "resourceVersion") || strings.Contains(g, "watch") {
			t.Fatalf("cached or watch read %s", g)
		}
	}
	// A pod name in the PV path escapes: a PV name never reaches the API unescaped.
	api = mappedKube("")
	_ = (&kubeMapper{api: api, node: "a"}).verify(ctx, volumePathMapping{volume: "pvc-1", pv: "x/../../nodes/a", pod: testPodUID, kind: volumePublishPath})
	if len(api.gets) == 0 || api.gets[0] != "/api/v1/persistentvolumes/x%2F..%2F..%2Fnodes%2Fa" {
		t.Fatalf("unescaped PV read %v", api.gets)
	}
	// An API error that is not a 404 is never errUnmapped (Unavailable, not InvalidArgument),
	// for the PV read and for the pod list alike.
	for _, p := range []string{pvPath, testPodsPath} {
		api := mappedKube("")
		api.errs = map[string]error{p: errors.New("GET: 403 Forbidden")}
		if err := (&kubeMapper{api: api, node: "a"}).verify(ctx, publishFS); err == nil || errors.Is(err, errUnmapped) {
			t.Errorf("%s forbidden: %v", p, err)
		}
	}
}

// Admission (79-U7a-3) beyond the implementer's table: a refusal of any request path
// leaves none of the request's paths mapped; the publish's stage path is never read live;
// records only map with their own volume, kind and access type under this root; an API
// failure is not errUnmapped and maps nothing new.
func TestSessionAdmitIndependent(t *testing.T) {
	ctx := context.Background()
	root := "/var/lib/kubelet"
	s := fixturePathSession(root)
	api := mappedKube("Block")
	s.profile.mapper = &kubeMapper{api: api, node: "a"}
	target := root + "/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/" + testPodUID
	stage := root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pvc-1"

	// The stage path of a publish is its template alone: one PV read and one pod list.
	if err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: stage, kind: volumeStagePath}); err != nil {
		t.Fatal(err)
	}
	if len(api.gets) != 2 {
		t.Fatalf("publish reads %v", api.gets)
	}
	// The second path refused: the first, though read and verified, is not left mapped.
	err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: root + "/plugins/kubernetes.io/csi/volumeDevices/staging/PVC-1", kind: volumeStagePath})
	if !errors.Is(err, errUnmapped) {
		t.Fatalf("bad stage path: %v", err)
	}
	if _, err := s.mapping(target, "pvc-1", volumePublishPath); err == nil {
		t.Fatal("target left mapped after its stage path was refused")
	}
	// An API failure is not errUnmapped, and maps nothing of the request.
	api.errs = map[string]error{testPodsPath: errors.New("connection reset")}
	err = s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: stage, kind: volumeStagePath})
	if err == nil || errors.Is(err, errUnmapped) {
		t.Fatalf("API failure: %v", err)
	}
	for _, p := range []string{target, stage} {
		if _, ok := s.profile.mappings[p]; ok {
			t.Fatalf("%s mapped after an API failure", p)
		}
	}
	api.errs = nil

	// Records map only as their own template: wrong access type, another volume's stage
	// hash, another root, or a path that is not a template stay unmapped.
	fsTarget := root + "/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pvc-3/mount"
	records := []ownerRecord{
		{Path: stage, Volume: "pvc-1", Kind: volumeStagePath, Capability: ownerCapability{AccessType: "block"}},
		{Path: root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pvc-2", Volume: "pvc-2", Kind: volumeStagePath, Capability: ownerCapability{AccessType: "mount"}},
		{Path: fsStagePath(root, "pvc-4"), Volume: "pvc-5", Kind: volumeStagePath, Capability: ownerCapability{AccessType: "mount"}},
		{Path: fsTarget, Volume: "pvc-3", Kind: volumeStagePath, Capability: ownerCapability{AccessType: "mount"}},
		{Path: "/other/kubelet/pods/" + testPodUID + "/volumes/kubernetes.io~csi/pvc-6/mount", Volume: "pvc-6", Kind: volumePublishPath, Capability: ownerCapability{AccessType: "mount"}},
		{Path: root + "/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-7/" + strings.ToUpper(testPodUID), Volume: "pvc-7", Kind: volumePublishPath, Capability: ownerCapability{AccessType: "block"}},
	}
	api.gets = nil
	if err := s.admit(ctx, records, "pvc-9", pathAdmission{path: fsStagePath(root, "pvc-9"), kind: volumeStagePath}); err != nil {
		t.Fatal(err)
	}
	if len(api.gets) != 0 {
		t.Fatalf("records read the API: %v", api.gets)
	}
	if _, err := s.mapping(stage, "pvc-1", volumeStagePath); err != nil {
		t.Fatalf("block stage record: %v", err)
	}
	for _, r := range records[1:] {
		if _, ok := s.profile.mappings[r.Path]; ok {
			t.Errorf("record %s (%s %s %s) mapped", r.Path, r.Volume, r.Kind, r.Capability.AccessType)
		}
	}
	if len(s.profile.mappings) != 2 {
		t.Fatalf("table %v", s.profile.mappings)
	}
	// An unqualified session maps nothing and leaves the table alone.
	s.profile.name = "kubernetes-v1.34.0"
	if err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}); !errors.Is(err, errUnqualifiedPaths) || len(s.profile.mappings) != 2 {
		t.Fatalf("unqualified: %v %v", err, s.profile.mappings)
	}
}

// RPCs read mappings while admit replaces them under Node.mu: run with -race.
func TestSessionAdmitConcurrentWithMapping(t *testing.T) {
	ctx := context.Background()
	root := "/var/lib/kubelet"
	s := fixturePathSession(root)
	s.profile.mapper = &kubeMapper{api: mappedKube(""), node: "a"}
	stage := fsStagePath(root, "pvc-1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			_, _ = s.mapping(stage, "pvc-1", volumeStagePath)
		}
	}()
	for i := 0; i < 200; i++ {
		if err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: stage, kind: volumeStagePath, live: true}); err != nil {
			t.Error(err)
			break
		}
	}
	<-done
}

// A block publish's stage path carries a PV name from its template alone, never read live:
// it must name the live-verified publish path's PV, or the request maps nothing
// (79-U7a-R1-1).
func TestSessionAdmitBlockStageNamesThePublishPV(t *testing.T) {
	ctx := context.Background()
	root := "/var/lib/kubelet"
	s := fixturePathSession(root)
	api := mappedKube("Block")
	s.profile.mapper = &kubeMapper{api: api, node: "a"}
	target := root + "/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/" + testPodUID
	fsStage := filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("pvc-1"))), "globalmount")
	for name, stage := range map[string]string{
		"another PV's block stage": root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pvc-2",
		"a filesystem stage":       fsStage,
	} {
		err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: stage, kind: volumeStagePath})
		if !errors.Is(err, errUnmapped) {
			t.Fatalf("%s: %v", name, err)
		}
		for _, p := range []string{target, stage} {
			if _, ok := s.profile.mappings[p]; ok {
				t.Fatalf("%s: %s mapped", name, p)
			}
		}
	}
	stage := root + "/plugins/kubernetes.io/csi/volumeDevices/staging/pvc-1"
	if err := s.admit(ctx, nil, "pvc-1", pathAdmission{path: target, kind: volumePublishPath, live: true}, pathAdmission{path: stage, kind: volumeStagePath}); err != nil {
		t.Fatal(err)
	}
	// The version refusal says that only the exact version qualifies.
	f := newProfileFixture()
	f.api.objects["/api/v1/nodes/a"] = strings.Replace(f.api.objects["/api/v1/nodes/a"], "v1.35.0", "v1.35.1", 1)
	if _, err := f.qualify(); err == nil || !strings.Contains(err.Error(), "requires exactly v1.35.0") {
		t.Fatalf("version refusal: %v", err)
	}
}

// Independent U7b docs check (79-U7b-10): the upgrade notes' canonical inventory example
// and their printf command produce what parseKubeletInventory accepts, with the install
// mode readKubeletInventory accepts; the flag table's defaults are the command's; and each
// control socket line the notes give is one the daemon dispatches, with the arity it takes.
func TestUpgradeNotesInventoryFlagsAndSocketLines(t *testing.T) {
	raw, err := os.ReadFile("../../docs/upgrade/79-csi-mount-ownership.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	digest := strings.Repeat("ab", 32)

	// The ```json example, with its placeholders filled in.
	_, rest, ok := strings.Cut(doc, "```json\n")
	example, _, ok2 := strings.Cut(rest, "\n```")
	if !ok || !ok2 {
		t.Fatal("no json inventory example")
	}
	filled := strings.NewReplacer(`"NODE"`, `"fl-a"`, `"HEX"`, `"`+digest+`"`).Replace(example)
	inv, err := parseKubeletInventory([]byte(filled + "\n"))
	if err != nil || inv.Node != "fl-a" || inv.Profile != kubeletProfile135 || inv.KubeletRoot != "/var/lib/kubelet" || inv.KubeletBinarySHA256 != digest {
		t.Fatalf("the notes' inventory example: %+v %v", inv, err)
	}
	if _, err := parseKubeletInventory([]byte(filled + "\n\n")); err == nil {
		t.Fatal("two trailing newlines accepted: the notes allow at most one")
	}

	// The printf line: its single-quoted format with %s for the node and the two digests.
	i := strings.Index(doc, "printf '{")
	if i < 0 {
		t.Fatal("no printf inventory command")
	}
	format, after, ok := strings.Cut(doc[i+len("printf '"):], "' \\\n")
	if !ok || strings.Count(format, "%s") != 3 || !strings.HasSuffix(format, `}\n`) {
		t.Fatalf("printf format %q", format)
	}
	body := fmt.Sprintf(strings.TrimSuffix(format, `\n`)+"\n", "fl-a", digest, digest)
	if inv, err := parseKubeletInventory([]byte(body)); err != nil || inv.Node != "fl-a" || inv.KubeletConfigSHA256 != digest {
		t.Fatalf("the notes' printf output %q: %+v %v", body, inv, err)
	}
	m := regexp.MustCompile(`install -D -o root -g root -m (0[0-7]{3}) /dev/stdin (\S+)`).FindStringSubmatch(after)
	if m == nil {
		t.Fatal("no install command for the inventory")
	}
	if mode, err := strconv.ParseUint(m[1], 8, 32); err != nil || mode&0o022 != 0 || m[2] != "/etc/flaminio/kubelet-inventory.json" {
		t.Fatalf("install mode %s path %s: readKubeletInventory refuses group- or other-writable files", m[1], m[2])
	}

	// The flag table's defaults are main.go's.
	mainSrc, err := os.ReadFile("../cmd/flaminio-csi/main.go")
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{}
	for _, d := range regexp.MustCompile(`fs\.String\("([a-z-]+)", "([^"]*)"`).FindAllStringSubmatch(string(mainSrc), -1) {
		defaults[d[1]] = d[2]
	}
	rows := regexp.MustCompile("(?m)^\\| `--([a-z-]+)` \\| ([^|]+) \\|").FindAllStringSubmatch(doc, -1)
	if len(rows) != 4 {
		t.Fatalf("flag table rows %v", rows)
	}
	for _, r := range rows {
		want, ok := defaults[r[1]]
		got := strings.TrimSpace(r[2])
		if !ok || (want == "" && got != "none, required") || (want != "" && got != "`"+want+"`") {
			t.Errorf("--%s: the notes say %q, main.go %q", r[1], got, want)
		}
	}

	// Socket lines: the daemon's dispatch has each command with exactly these operands.
	control, err := os.ReadFile("../../dataplane/crates/flaminio-io/src/control.rs")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ line, arm string }{
		{"attachment-status VOLUME OPERATION", `["attachment-status", volume, operation] =>`},
		{"detach-device VOLUME BOOT_ID INSTANCE GENERATION FIRST_EPOCH MAJ:MIN DISKSEQ", `["detach-device", volume, identity @ ..] =>`},
	} {
		if !strings.Contains(doc, "ctl "+x.line) || !strings.Contains(string(control), x.arm) {
			t.Errorf("socket line %q: notes or daemon dispatch differ", x.line)
		}
	}
	// detach-device's identity is the six fields the client sends (dataplane.go's format).
	dp, err := os.ReadFile("dataplane.go")
	if err != nil || !strings.Contains(string(dp), `"detach-device %s %s %d %d %d %s %d"`) {
		t.Fatalf("the client's detach-device line is not volume plus six identity fields: %v", err)
	}
	// Each reply the notes interpret is one the daemon gives.
	runtime, err := os.ReadFile("../../dataplane/crates/flaminio-io/src/runtime.rs")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ doc, daemon string }{
		{"`ok none`", `"ok none"`}, {"`ok detached`", `"ok detached"`}, {"`ok absent`", `"ok absent"`},
		{"`error: VOLUME: identity: stale attachment`", `"error: {volume}: identity: stale attachment"`},
		{"stale attachment operation or purpose", `"error: {volume}: stale attachment operation or purpose"`},
		{"`ok starting …`", `"ok starting {operation} {epoch}"`},
		{"`ok bound OPERATION EPOCH VOLUME STATE BOOT_ID INSTANCE GENERATION FIRST_EPOCH\n   /dev/ublkbN MAJ:MIN DISKSEQ`", `"ok bound {operation} {epoch} {fields}"`},
	} {
		if !strings.Contains(doc, x.doc) || !strings.Contains(string(runtime), x.daemon) {
			t.Errorf("reply %s: notes or daemon differ", x.doc)
		}
	}
	for _, s := range []string{`["initialization-status", volume, operation] =>`} {
		if !strings.Contains(string(control), s) {
			t.Errorf("daemon dispatch lacks %s", s)
		}
	}

	// The drain gate names the driver's attacher and Flaminio's device nodes (79-U7b-R1-2).
	if !strings.Contains(doc, `@.spec.attacher=="`+DriverName+`"`) || !strings.Contains(string(control), `format!("ok /dev/ublkb{id}")`) ||
		!strings.Contains(doc, `$1 ~ /^\/dev\/ublkb[0-9]+(\[|$)/ || $2 ~ /^\/ublkb[0-9]+$/`) {
		t.Error("the drain gate's VolumeAttachment attacher or device filter differs from the driver's")
	}
	// The render line fills every placeholder of driver.yaml (79-U7b-R1-4).
	driver, err := os.ReadFile("../../deploy/csi/driver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sedLine := regexp.MustCompile(`(?m)^ *sed (-e "s\|\{\{[A-Z_]+\}\}\|\$[a-z]+\|g" )+deploy/csi/driver\.yaml >driver\.yaml$`).FindString(doc)
	placeholders := regexp.MustCompile(`\{\{[A-Z_]+\}\}`).FindAllString(string(driver), -1)
	if len(placeholders) == 0 {
		t.Fatal("driver.yaml has no placeholders")
	}
	for _, p := range placeholders {
		if !strings.Contains(sedLine, `"s|`+p+`|`) {
			t.Errorf("the notes' render line %q does not fill %s", sedLine, p)
		}
	}
}

// TestUpgradeNotesSocketSenderRefusesMalformedFields runs the notes' ctl helper against a
// stand-in socket: a well-formed command is sent as one line of its fields, and anything
// else is refused before connecting (79-U7b-R1-3).
func TestUpgradeNotesSocketSenderRefusesMalformedFields(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	raw, err := os.ReadFile("../../docs/upgrade/79-csi-mount-ownership.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "ctl() { sudo python3 -I -c '")
	code, _, ok2 := strings.Cut(rest, `' "$@"; }`)
	if !ok || !ok2 || strings.Count(code, `"/run/flaminio/node.sock"`) != 1 {
		t.Fatal("no ctl helper connecting to /run/flaminio/node.sock in the notes")
	}
	// The block is indented under its list item; rendered, as a reader copies it, it is not.
	code = strings.ReplaceAll(code, "\n   ", "\n")
	sock := filepath.Join(t.TempDir(), "node.sock")
	code = strings.Replace(code, `"/run/flaminio/node.sock"`, strconv.Quote(sock), 1)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 64) // never blocks the accept loop: more than every case below
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			lines <- line
			_, _ = c.Write([]byte("ok none\n"))
			_ = c.Close()
		}
	}()
	defer func() { _ = l.Close(); <-done }()

	const (
		vol  = "pvc-0f9e0a8c-1111-4222-8333-444455556666"
		op   = "0f9e0a8c-1111-4222-8333-444455556666"
		boot = "12345678-1234-1234-1234-123456789abc"
	)
	run := func(args ...string) (string, error) {
		out, err := exec.Command(python, append([]string{"-I", "-c", code}, args...)...).CombinedOutput()
		return string(out), err
	}
	for _, args := range [][]string{
		{"attachment-status", vol, op},
		{"initialization-status", vol, op},
		{"detach-device", vol, boot, "1", "2", "3", "259:1", "4"},
	} {
		out, err := run(args...)
		if err != nil || strings.TrimSpace(out) != "ok none" {
			t.Fatalf("ctl %q: %v %s", args, err, out)
		}
		if got := <-lines; got != strings.Join(args, " ")+"\n" {
			t.Fatalf("ctl %q sent %q", args, got)
		}
	}
	for _, args := range [][]string{
		{},
		{"attachment-status " + vol + " " + op},
		{"detach", vol},
		{"attachment-status", vol},
		{"attachment-status", vol, op, "x"},
		{"attachment-status", vol + "\nlist", op},
		{"attachment-status", vol + " x", op},
		{"attachment-status", "-v", op},
		{"attachment-status", strings.Repeat("v", 129), op},
		{"attachment-status", vol, strings.ToUpper(op)},
		{"attachment-status", vol, strings.Repeat("ab", 32)},
		{"attachment-status", vol, op + "\n"},
		{"detach-device", vol, strings.ToUpper(boot), "1", "2", "3", "259:1", "4"},
		{"detach-device", vol, boot, "1", "-2", "3", "259:1", "4"},
		{"detach-device", vol, boot, "1", "2", "3", "259", "4"},
		{"detach-device", vol, boot, "1", "2", "3", "259:1\t", "4"},
		{"detach-device", vol, boot, "1", "2", "3", "259:1", "４"},
	} {
		if out, err := run(args...); err == nil || !strings.Contains(out, "ctl: refused") {
			t.Errorf("ctl %q: not refused: %v %s", args, err, out)
		}
	}
	select {
	case got := <-lines:
		t.Fatalf("a refused command reached the socket: %q", got)
	default:
	}
}
