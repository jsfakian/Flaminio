package csi

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// This synthetic mapping is test evidence supplied to the foundation. It makes
// no claim that live Kubernetes inventory/admission qualification has happened.
func fixturePathSession(root string) *qualifiedSession {
	ns := mountNamespace{1, 2}
	return &qualifiedSession{bootstrap: &pathBootstrap{rootPath: root, namespace: ns}, profile: &validatedKubeletProfile{name: kubeletProfile135, root: root, namespace: ns, mappings: map[string]volumePathMapping{}}}
}

func TestQualifiedPathTemplatesAndExactMapping(t *testing.T) {
	root, volume := "/qualified/kubelet", "volume-1"
	for _, tc := range []struct {
		name, suffix string
		mapping      volumePathMapping
	}{
		{"fs-stage", fmt.Sprintf("plugins/kubernetes.io/csi/csi.flaminio.io/%x/globalmount", sha256.Sum256([]byte(volume))), volumePathMapping{volume: volume, kind: volumeStagePath}},
		{"fs-publish", "pods/pod-uid/volumes/kubernetes.io~csi/pv-name/mount", volumePathMapping{volume: volume, pv: "pv-name", pod: "pod-uid", kind: volumePublishPath}},
		{"block-stage", "plugins/kubernetes.io/csi/volumeDevices/staging/pv-name", volumePathMapping{volume: volume, pv: "pv-name", kind: volumeStagePath, block: true}},
		{"block-publish", "plugins/kubernetes.io/csi/volumeDevices/publish/pv-name/pod-uid", volumePathMapping{volume: volume, pv: "pv-name", pod: "pod-uid", kind: volumePublishPath, block: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixturePathSession(root)
			path := filepath.Join(root, tc.suffix)
			s.profile.mappings[path] = tc.mapping
			if got, err := s.mapping(path, volume, tc.mapping.kind); err != nil || got != tc.mapping {
				t.Fatalf("mapping=%+v err=%v", got, err)
			}
			for _, bad := range []string{path + "/child", path + "-sibling", strings.Replace(path, root, root+"-other", 1), root + "/plugins/csi.flaminio.io/node-state", root + "/csi/csi.sock"} {
				// Even a caller-supplied exact map entry cannot change the approved template.
				s.profile.mappings[bad] = tc.mapping
				if _, err := s.mapping(bad, volume, tc.mapping.kind); err == nil {
					t.Fatalf("non-template accepted %q", bad)
				}
			}
			if _, err := s.mapping(path, "other-volume", tc.mapping.kind); err == nil {
				t.Fatal("wrong volume mapping accepted")
			}
			other := volumeStagePath
			if tc.mapping.kind == volumeStagePath {
				other = volumePublishPath
			}
			if _, err := s.mapping(path, volume, other); err == nil {
				t.Fatal("wrong operation kind accepted")
			}
			delete(s.profile.mappings, path)
			if _, err := s.mapping(path, volume, tc.mapping.kind); err == nil {
				t.Fatal("arbitrary descendant adopted without mapping")
			}
		})
	}
}

func TestPathGrammarAndProfileGates(t *testing.T) {
	for _, path := range []string{"", "relative", "//root/a", "/root/./a", "/root/a/../b", "/root/a/", "/root/\x00a", "/root/\ta", "/root/\na", "/root/\x7fa", "/" + strings.Repeat("a", 4095)} {
		if canonicalCSIPath(path) == nil {
			t.Errorf("noncanonical request accepted %q", path)
		}
	}
	for _, path := range []string{"/", "/root/a", "/root/a b", "/" + strings.Repeat("a", 4094)} {
		if err := canonicalCSIPath(path); err != nil {
			t.Errorf("canonical syntax %q: %v", path, err)
		}
	}
	for _, component := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", strings.Repeat("a", 256)} {
		if safePathComponent(component) {
			t.Errorf("unsafe component %q", component)
		}
	}
	for _, name := range []string{"nil", "no-bootstrap", "no-profile", "wrong-profile", "wrong-root", "wrong-namespace"} {
		t.Run(name, func(t *testing.T) {
			s := fixturePathSession("/qualified")
			switch name {
			case "nil":
				s = nil
			case "no-bootstrap":
				s.bootstrap = nil
			case "no-profile":
				s.profile = nil
			case "wrong-profile":
				s.profile.name = "future-version"
			case "wrong-root":
				s.profile.root = "/other"
			case "wrong-namespace":
				s.profile.namespace.Inode++
			}
			if _, err := s.mapping("/qualified/pods/x", "v", volumePublishPath); err == nil {
				t.Fatal("unqualified mapping admitted")
			}
		})
	}
}

func TestBeneathAndStatePlacement(t *testing.T) {
	for _, tc := range []struct {
		path, root string
		want       bool
	}{
		{"/", "/", true}, {"/a", "/", true}, {"/a/b", "/a", true}, {"/a", "/a", true},
		{"/ab", "/a", false}, {"/", "/a", false}, {"/a", "/a/b", false},
	} {
		if got := beneath(tc.path, tc.root); got != tc.want {
			t.Errorf("beneath(%q, %q) = %v", tc.path, tc.root, got)
		}
	}
	// 79-U5a-R1-7: "/" and ancestors of either volume subtree are refused.
	root := "/var/lib/kubelet"
	for _, state := range []string{"/", "/var", root, root + "/pods", root + "/pods/x", root + "/plugins", root + "/plugins/kubernetes.io", root + "/plugins/kubernetes.io/csi/x"} {
		if !stateOverlapsVolumes(root, state) {
			t.Errorf("state %q accepted", state)
		}
	}
	for _, state := range []string{root + "/plugins/csi.flaminio.io/node-state", "/var/lib/flaminio", root + "/podsx"} {
		if stateOverlapsVolumes(root, state) {
			t.Errorf("state %q refused", state)
		}
	}
	if !stateOverlapsVolumes("/", "/x") {
		t.Error("kubelet root / accepted")
	}
}

// 79-U7b-F-1: the socket is an entry of a directory that is neither "/" nor at, above or
// below the private state, nor overlapping the kubelet root or a volume path subtree.
func TestSocketPathConflict(t *testing.T) {
	root := "/var/lib/kubelet"
	state := root + "/plugins/csi.flaminio.io/node-state"
	for _, socket := range []string{"/csi/csi.sock", root + "/plugins/csi.flaminio.io/socket/csi.sock", "/run/flaminio-csi/csi.sock"} {
		if err := socketPathConflict(root, state, socket); err != nil {
			t.Errorf("socket %q refused: %v", socket, err)
		}
	}
	for _, socket := range []string{
		root + "/plugins/csi.flaminio.io/csi.sock", // The plugin directory: the state's parent.
		state + "/csi.sock", state + "/profiles/csi.sock", root + "/plugins/csi.sock", root + "/csi.sock", "/var/lib/csi.sock",
		root + "/pods/x/csi.sock", root + "/plugins/kubernetes.io/csi/csi.sock", "/csi.sock", "/", "",
		"csi/csi.sock", "/csi/./csi.sock", "/csi/csi.sock/", "/csi//csi.sock", "/csi/csi\n.sock",
	} {
		if err := socketPathConflict(root, state, socket); err == nil {
			t.Errorf("socket %q accepted", socket)
		}
	}
}
