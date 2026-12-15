package csi

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var errUnqualifiedPaths = errors.New("CSI lifecycle requires a qualified kubelet profile")

const kubeletProfile135 = "kubernetes-v1.35.0"

// mountNamespace is the pinned namespace's raw stat device/inode; owner records
// persist it as the exact object {"device","inode"} (decisions.md).
type mountNamespace struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// pathBootstrap owns only trusted root descriptors and private state setup/locking.
// It grants no volume, device, daemon or metadata mutation authority. Startup must
// close it on refusal, before opening a listener or unlinking a socket.
type pathBootstrap struct {
	mu                    sync.Mutex
	root, state, lock, ns *os.File
	rootPath, statePath   string
	bootID                string
	namespace             mountNamespace
	rootMountID           uint64
	closed                bool
	stateOpen             bool // At most one durable state store per lifetime lock.
}

// qualifiedSession's only production constructor is qualifyKubeletProfile
// (kubelet_profile.go): it retains the bootstrap's same resources and finishes the
// live API, inventory and admission-identity checks before issuing one. Neither a
// boolean nor caller-provided path components establish qualification.
type qualifiedSession struct {
	bootstrap *pathBootstrap
	profile   *validatedKubeletProfile
}

type validatedKubeletProfile struct {
	name      string
	root      string
	namespace mountNamespace
	// mapper is the live Kubernetes API mapping of the production profile; with it,
	// admit rebuilds mappings under Node.mu for each RPC (79-U7a-3). Without it (test
	// fixtures only) mappings is a static table.
	mapper *kubeMapper
	// mu guards mappings, which RPCs read before Node.mu is taken.
	mu       sync.Mutex
	mappings map[string]volumePathMapping
}

type volumePathKind string

const (
	volumeStagePath   volumePathKind = "stage"
	volumePublishPath volumePathKind = "publish"
)

// The profile supplies exact mappings: live-validated PV/Pod mappings for a new path,
// and the durable owner records' own for recorded paths (79-U7a-3). Safe path
// components are the template's structure; admission adds the Kubernetes UID and PV
// name grammar (kubernetesUID, persistentVolumeName).
type volumePathMapping struct {
	volume, pv, pod string
	kind            volumePathKind
	block           bool
}

type pinnedPath struct {
	path, base string
	parent     *os.File // Outside the mounted volume, retained for normal unmount.
	leaf       *os.File // May reference a mounted root: close before normal unmount.
	created    *os.File // Original underlying leaf only; transferred to owner bookkeeping.
	identity   MountStat
}

func canonicalCSIPath(path string) error {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexFunc(path, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return errors.New("path must be canonical, absolute and free of control characters")
	}
	if len(path) > 4095 {
		return errors.New("path exceeds Linux pathname bound")
	}
	return nil
}

// beneath reports whether path is root or lies below it; every path is beneath "/".
func beneath(path, root string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

// stateOverlapsVolumes refuses private state at or above the kubelet root, and at,
// above or below either volume path subtree (79-U5a-R1-7).
func stateOverlapsVolumes(root, state string) bool {
	if root == "/" || beneath(root, state) {
		return true
	}
	for _, volumes := range []string{filepath.Join(root, "pods"), filepath.Join(root, "plugins/kubernetes.io/csi")} {
		if beneath(state, volumes) || beneath(volumes, state) {
			return true
		}
	}
	return false
}

// socketPathConflict refuses a CSI socket path that is not canonical, or whose directory is
// at, above or below the private state, or at or above the kubelet root (so "/"), or overlaps
// a volume path subtree. The sidecars share that directory, so it must never reach the state
// (79-U7b-F-1); checkSocketDir checks the opened directory.
func socketPathConflict(root, state, socket string) error {
	if err := canonicalCSIPath(socket); err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	dir := filepath.Dir(socket)
	if beneath(dir, state) || beneath(state, dir) {
		return errors.New("socket directory is at, above or below the private state")
	}
	if stateOverlapsVolumes(root, dir) {
		return errors.New("socket directory overlaps the kubelet root or a volume path subtree")
	}
	return nil
}

func safePathComponent(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && !strings.ContainsAny(s, "/\\") && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func (s *qualifiedSession) qualified() error {
	if s == nil || s.bootstrap == nil || s.profile == nil || s.profile.name != kubeletProfile135 || s.profile.root != s.bootstrap.rootPath || s.profile.namespace != s.bootstrap.namespace {
		return errUnqualifiedPaths
	}
	return nil
}

func (s *qualifiedSession) mapping(path, volume string, kind volumePathKind) (volumePathMapping, error) {
	if err := s.qualified(); err != nil {
		return volumePathMapping{}, err
	}
	if err := canonicalCSIPath(path); err != nil {
		return volumePathMapping{}, err
	}
	s.profile.mu.Lock()
	m, ok := s.profile.mappings[path]
	s.profile.mu.Unlock()
	if !ok || m.volume != volume || m.kind != kind {
		return volumePathMapping{}, errors.New("path has no exact qualified volume mapping")
	}
	if templatePath(s.bootstrap.rootPath, m) != path {
		return volumePathMapping{}, errors.New("path does not match the pinned kubelet template")
	}
	return m, nil
}

// template derives the mapping a request path names from the pinned kubelet templates
// alone: its structure, not yet an admitted mapping (79-U7a-3).
func (s *qualifiedSession) template(path, volume string, kind volumePathKind) (volumePathMapping, error) {
	if err := s.qualified(); err != nil {
		return volumePathMapping{}, err
	}
	if err := canonicalCSIPath(path); err != nil {
		return volumePathMapping{}, err
	}
	m, ok := parseTemplate(s.bootstrap.rootPath, path, volume, kind)
	if !ok {
		return volumePathMapping{}, errors.New("path does not match the pinned kubelet template")
	}
	return m, nil
}

// templatePath is the kubernetes-v1.35.0 kubelet path of a mapping under root (the
// cleanup appendix's templates), or "" when a component is unsafe. The filesystem stage
// hashes the volume handle as kubelet's makeDeviceMountPath does; the driver is ours.
func templatePath(root string, m volumePathMapping) string {
	switch {
	case m.kind == volumeStagePath && !m.block:
		return filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(m.volume))), "globalmount")
	case m.kind == volumeStagePath && m.block && safePathComponent(m.pv):
		return filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging", m.pv)
	case m.kind == volumePublishPath && m.block && safePathComponent(m.pv) && safePathComponent(m.pod):
		return filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish", m.pv, m.pod)
	case m.kind == volumePublishPath && !m.block && safePathComponent(m.pv) && safePathComponent(m.pod):
		return filepath.Join(root, "pods", m.pod, "volumes/kubernetes.io~csi", m.pv, "mount")
	}
	return ""
}

// parseTemplate returns the mapping of volume that path names, if path is exactly one
// template under root for this kind.
func parseTemplate(root, path, volume string, kind volumePathKind) (volumePathMapping, bool) {
	prefix := strings.TrimSuffix(root, "/") + "/"
	if !strings.HasPrefix(path, prefix) {
		return volumePathMapping{}, false
	}
	parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
	m := volumePathMapping{volume: volume, kind: kind}
	switch {
	case kind == volumeStagePath && len(parts) == 6 && parts[3] == "volumeDevices":
		m.block, m.pv = true, parts[5]
	case kind == volumeStagePath && len(parts) == 6:
	case kind == volumePublishPath && len(parts) == 7 && parts[0] == "plugins":
		m.block, m.pv, m.pod = true, parts[5], parts[6]
	case kind == volumePublishPath && len(parts) == 6 && parts[0] == "pods":
		m.pv, m.pod = parts[4], parts[1]
	default:
		return volumePathMapping{}, false
	}
	return m, templatePath(root, m) == path
}

func (p *pinnedPath) closeRoot() error {
	if p == nil || p.leaf == nil {
		return nil
	}
	err := p.leaf.Close()
	p.leaf = nil
	return err
}

func (p *pinnedPath) takeCreatedWitness() *os.File {
	f := p.created
	p.created = nil
	return f
}

func (p *pinnedPath) Close() error {
	if p == nil {
		return nil
	}
	err := p.closeRoot()
	for _, f := range []*os.File{p.created, p.parent} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	p.created, p.parent = nil, nil
	return err
}

func (b *pathBootstrap) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	var err error
	for _, f := range []*os.File{b.lock, b.state, b.root, b.ns} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	return err
}
