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

// qualifiedSession deliberately has no production constructor in these
// foundations. The pinned-profile validator must retain the bootstrap's same
// resources and finish live API/inventory/admission checks before issuing one.
// Neither a boolean nor caller-provided path components establish qualification.
type qualifiedSession struct {
	bootstrap *pathBootstrap
	profile   *validatedKubeletProfile
}

type validatedKubeletProfile struct {
	name      string
	root      string
	namespace mountNamespace
	mappings  map[string]volumePathMapping
}

type volumePathKind string

const (
	volumeStagePath   volumePathKind = "stage"
	volumePublishPath volumePathKind = "publish"
)

// The profile validator supplies exact, live-validated PV/Pod mappings. Safe path
// components below do not claim to implement Kubernetes UID/PV name validation.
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
	m, ok := s.profile.mappings[path]
	if !ok || m.volume != volume || m.kind != kind {
		return volumePathMapping{}, errors.New("path has no exact qualified volume mapping")
	}
	var expected string
	root := s.bootstrap.rootPath
	switch {
	case kind == volumeStagePath && !m.block:
		expected = filepath.Join(root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(volume))), "globalmount")
	case kind == volumeStagePath && m.block && safePathComponent(m.pv):
		expected = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging", m.pv)
	case kind == volumePublishPath && m.block && safePathComponent(m.pv) && safePathComponent(m.pod):
		expected = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish", m.pv, m.pod)
	case kind == volumePublishPath && !m.block && safePathComponent(m.pv) && safePathComponent(m.pod):
		expected = filepath.Join(root, "pods", m.pod, "volumes/kubernetes.io~csi", m.pv, "mount")
	}
	if expected != path {
		return volumePathMapping{}, errors.New("path does not match the pinned kubelet template")
	}
	return m, nil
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
