package csi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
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
