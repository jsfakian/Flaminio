package csi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"

	"github.com/flaminio/flaminio/control/failover"
)

// The production kubelet profile (docs/issues/79, kubelet-cleanup-contract.md, "Paths and
// deployment enforcement"; decisions 79-U7a-*). Only kubernetes-v1.35.0 exists: the node
// refuses to serve unless its Node reports that exact kubelet, the administrator's kubelet
// inventory names this node, profile and kubelet root, the bootstrap still holds its
// resources, and the API server authenticates it as the identity the admission policy
// exempts. A new volume path is adopted only after a live API read (no cache).

const (
	kubeletVersion135 = "v1.35.0"
	// nodeServiceAccount is the only identity deploy/csi/admission.yaml exempts.
	nodeServiceAccount     = "system:serviceaccount:flaminio-system:flaminio-csi-node"
	kubeletInventorySchema = 1
	maxKubeletInventory    = 4096
)

var (
	errUnmapped         = errors.New("path is not this volume's live kubelet mapping")
	uidPattern          = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dnsSubdomainPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	lowerSHA256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

var _ kubeAPI = (*failover.APIClient)(nil)

// kubernetesUID is the API server's pod UID: a canonical lowercase UUID. Static pods'
// kubelet-local UIDs are not this grammar and are not supported (79-U7a-4).
func kubernetesUID(s string) bool { return uidPattern.MatchString(s) }

// persistentVolumeName is a PV name (a DNS-1123 subdomain). kubelet escapes the PV name
// in its paths by replacing "/" with "~", which a valid name never contains, so the
// escaped component equals the name.
func persistentVolumeName(s string) bool { return len(s) <= 253 && dnsSubdomainPattern.MatchString(s) }

// kubeAPI is the node's read-only Kubernetes API view (failover.APIClient): live GETs,
// never an informer cache, and the API server's view of this client's identity.
type kubeAPI interface {
	Get(ctx context.Context, path string, out any) error
	SelfSubject(ctx context.Context) (string, error)
}

// kubeletInventory is the administrator-verified kubelet inventory of one node
// (79-U7a-1): exactly these fields, in this order, as the canonical JSON encoding.
type kubeletInventory struct {
	Schema              uint32 `json:"schema"`
	Profile             string `json:"profile"`
	Node                string `json:"node"`
	KubeletRoot         string `json:"kubelet_root"`
	KubeletBinarySHA256 string `json:"kubelet_binary_sha256"`
	KubeletConfigSHA256 string `json:"kubelet_config_sha256"`
}

func parseKubeletInventory(b []byte) (kubeletInventory, error) {
	var inv kubeletInventory
	body := bytes.TrimSuffix(b, []byte("\n"))
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&inv); err != nil {
		return kubeletInventory{}, fmt.Errorf("kubelet inventory: %w", err)
	}
	canonical, err := json.Marshal(inv)
	if err != nil || !bytes.Equal(canonical, body) {
		return kubeletInventory{}, errors.New("kubelet inventory is not its exact canonical JSON")
	}
	if inv.Schema != kubeletInventorySchema || inv.Profile == "" || !persistentVolumeName(inv.Node) || canonicalCSIPath(inv.KubeletRoot) != nil ||
		!lowerSHA256Pattern.MatchString(inv.KubeletBinarySHA256) || !lowerSHA256Pattern.MatchString(inv.KubeletConfigSHA256) {
		return kubeletInventory{}, errors.New("kubelet inventory has a missing or malformed field")
	}
	return inv, nil
}

// kubeletProfileConfig is what startup supplies: --kubelet-profile, this node's name and
// the administrator's inventory file.
type kubeletProfileConfig struct {
	Profile, Node, Inventory string
}

// qualifyKubeletProfile is the production constructor of a qualified session. It takes
// the bootstrap: on any refusal it closes it, before a listener exists.
func qualifyKubeletProfile(ctx context.Context, b *pathBootstrap, cfg kubeletProfileConfig, api kubeAPI) (*qualifiedSession, error) {
	return qualifyKubeletProfileWith(ctx, b, cfg, api, readKubeletInventory, (*pathBootstrap).checkProfileResources)
}

func qualifyKubeletProfileWith(ctx context.Context, b *pathBootstrap, cfg kubeletProfileConfig, api kubeAPI,
	inventory func(string) ([]byte, error), resources func(*pathBootstrap) error) (_ *qualifiedSession, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(fmt.Errorf("kubelet profile refused: %w", err), b.Close())
		}
	}()
	if b == nil || api == nil {
		return nil, errors.New("missing bootstrap or Kubernetes API client")
	}
	if cfg.Profile != kubeletProfile135 {
		return nil, fmt.Errorf("unsupported kubelet profile %q; only %s is qualified", cfg.Profile, kubeletProfile135)
	}
	if !persistentVolumeName(cfg.Node) {
		return nil, errors.New("invalid node name")
	}
	raw, err := inventory(cfg.Inventory)
	if err != nil {
		return nil, err
	}
	inv, err := parseKubeletInventory(raw)
	if err != nil {
		return nil, err
	}
	if inv.Profile != cfg.Profile || inv.Node != cfg.Node || inv.KubeletRoot != b.rootPath {
		return nil, errors.New("kubelet inventory names another profile, node or kubelet root")
	}
	if err = resources(b); err != nil {
		return nil, err
	}
	var node struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			NodeInfo struct {
				KubeletVersion string `json:"kubeletVersion"`
			} `json:"nodeInfo"`
		} `json:"status"`
	}
	if err = api.Get(ctx, "/api/v1/nodes/"+url.PathEscape(cfg.Node), &node); err != nil {
		return nil, fmt.Errorf("read this node: %w", err)
	}
	if node.Metadata.Name != cfg.Node || node.Status.NodeInfo.KubeletVersion != kubeletVersion135 {
		return nil, fmt.Errorf("node %q reports kubelet %q; the profile requires exactly %s", cfg.Node, node.Status.NodeInfo.KubeletVersion, kubeletVersion135)
	}
	user, err := api.SelfSubject(ctx)
	if err != nil {
		return nil, fmt.Errorf("read this plugin's API identity: %w", err)
	}
	if user != nodeServiceAccount {
		return nil, fmt.Errorf("API identity %q is not the admission policy's exempt %s", user, nodeServiceAccount)
	}
	return &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{
		name: kubeletProfile135, root: b.rootPath, namespace: b.namespace,
		mapper: &kubeMapper{api: api, node: cfg.Node}, mappings: map[string]volumePathMapping{},
	}}, nil
}

// kubeMapper verifies a new path's mapping with live reads: its PV belongs to this driver
// and volume handle with the path's volume mode and is bound, and its pod is on this node
// and uses that PV's claim (79-U7a-2). The PV's claimRef supplies the claim, so the node
// needs no PVC access.
type kubeMapper struct {
	api  kubeAPI
	node string
}

type apiPersistentVolume struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		CSI *struct {
			Driver       string `json:"driver"`
			VolumeHandle string `json:"volumeHandle"`
		} `json:"csi"`
		VolumeMode *string `json:"volumeMode"`
		ClaimRef   *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"claimRef"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type apiPod struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
		Volumes  []struct {
			Name                  string `json:"name"`
			PersistentVolumeClaim *struct {
				ClaimName string `json:"claimName"`
			} `json:"persistentVolumeClaim"`
			Ephemeral *json.RawMessage `json:"ephemeral"`
		} `json:"volumes"`
	} `json:"spec"`
}

// verify reads the API live for one structurally valid mapping. errUnmapped is the
// caller's InvalidArgument; any other error is the API's (Unavailable).
func (k *kubeMapper) verify(ctx context.Context, m volumePathMapping) error {
	if m.kind == volumeStagePath && !m.block {
		// The path is SHA-256 of this volume handle under this driver: no PV name to map.
		return nil
	}
	var pv apiPersistentVolume
	if err := k.api.Get(ctx, "/api/v1/persistentvolumes/"+url.PathEscape(m.pv), &pv); errors.Is(err, failover.ErrNotFound) {
		return fmt.Errorf("%w: no persistent volume %q", errUnmapped, m.pv)
	} else if err != nil {
		return fmt.Errorf("read persistent volume %q: %w", m.pv, err)
	}
	block := pv.Spec.VolumeMode != nil && *pv.Spec.VolumeMode == "Block"
	if pv.Metadata.Name != m.pv || pv.Spec.CSI == nil || pv.Spec.CSI.Driver != DriverName || pv.Spec.CSI.VolumeHandle != m.volume ||
		block != m.block || (pv.Spec.VolumeMode != nil && !block && *pv.Spec.VolumeMode != "Filesystem") ||
		pv.Status.Phase != "Bound" || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.Namespace == "" || pv.Spec.ClaimRef.Name == "" {
		return fmt.Errorf("%w: persistent volume %q is not a bound %s volume %q of this mode", errUnmapped, m.pv, DriverName, m.volume)
	}
	if m.kind == volumeStagePath {
		return nil
	}
	claim := pv.Spec.ClaimRef
	var pods struct {
		Items []apiPod `json:"items"`
	}
	query := url.Values{"fieldSelector": {"spec.nodeName=" + k.node}}.Encode()
	if err := k.api.Get(ctx, "/api/v1/namespaces/"+url.PathEscape(claim.Namespace)+"/pods?"+query, &pods); err != nil {
		return fmt.Errorf("list pods of namespace %q on this node: %w", claim.Namespace, err)
	}
	found := 0
	for _, p := range pods.Items {
		if p.Metadata.UID != m.pod {
			continue
		}
		found++
		if p.Metadata.Namespace != claim.Namespace || p.Spec.NodeName != k.node {
			return fmt.Errorf("%w: pod %s is not in the claim's namespace on this node", errUnmapped, m.pod)
		}
		uses := false
		for _, v := range p.Spec.Volumes {
			// A generic ephemeral volume's claim is named <pod>-<volume> (79-U7a-2).
			uses = uses || (v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim.Name) ||
				(v.Ephemeral != nil && p.Metadata.Name+"-"+v.Name == claim.Name)
		}
		if !uses {
			return fmt.Errorf("%w: pod %s does not use claim %s/%s", errUnmapped, m.pod, claim.Namespace, claim.Name)
		}
	}
	if found != 1 {
		return fmt.Errorf("%w: no single pod %s on this node in namespace %q", errUnmapped, m.pod, claim.Namespace)
	}
	return nil
}

// pathAdmission is one request path: a stage or publish target to adopt needs a live
// mapping; a cleanup path, or a publish's stage, is the template's mapping alone.
type pathAdmission struct {
	path string
	kind volumePathKind
	live bool
}

// admit rebuilds a production session's mappings for one RPC under Node.mu: each durable
// owner record's own (path, volume, kind), which serves deletion retries after the API
// objects are gone, then the request's paths, which win over a record of another volume
// so the lifecycle refuses that record itself. A path to adopt is read live first; a path
// that is not one template with the Kubernetes UID and PV name grammar is errUnmapped. A
// publish's stage path is not read: a filesystem stage has no API mapping to read (its
// path is SHA-256 of the volume handle), and a block stage's PV name must equal the live
// verified publish path's (79-U7a-R1-1). A fixture profile (no mapper) keeps its static
// mappings (79-U7a-3).
func (s *qualifiedSession) admit(ctx context.Context, records []ownerRecord, volume string, paths ...pathAdmission) error {
	if err := s.qualified(); err != nil {
		return err
	}
	p := s.profile
	if p.mapper == nil {
		return nil
	}
	root := s.bootstrap.rootPath
	table := make(map[string]volumePathMapping, len(records)+len(paths))
	for _, r := range records {
		if m, ok := parseTemplate(root, r.Path, r.Volume, r.Kind); ok && m.block == r.block() && grammatical(m) {
			table[r.Path] = m
		}
	}
	var err error
	for _, a := range paths {
		m, ok := parseTemplate(root, a.path, volume, a.kind)
		if !ok || !grammatical(m) {
			err = fmt.Errorf("%w: %s path is not a kubelet template with Kubernetes names", errUnmapped, a.kind)
			break
		}
		if a.live {
			if err = p.mapper.verify(ctx, m); err != nil {
				break
			}
		}
		table[a.path] = m
	}
	if err == nil {
		err = samePersistentVolume(table, paths)
	}
	if err != nil {
		for _, a := range paths {
			delete(table, a.path)
		}
	}
	p.mu.Lock()
	p.mappings = table
	p.mu.Unlock()
	return err
}

// samePersistentVolume: a block publish's stage path names the publish path's PV, which
// verify read live; the stage path's PV comes from the template alone (79-U7a-R1-1).
func samePersistentVolume(table map[string]volumePathMapping, paths []pathAdmission) error {
	for _, a := range paths {
		pub := table[a.path]
		if a.kind != volumePublishPath || !pub.block {
			continue
		}
		for _, b := range paths {
			if st := table[b.path]; b.kind == volumeStagePath && (!st.block || st.pv != pub.pv) {
				return fmt.Errorf("%w: block stage path does not name the publish path's persistent volume %q", errUnmapped, pub.pv)
			}
		}
	}
	return nil
}

// grammatical: a mapping's PV and pod components have the Kubernetes grammar.
func grammatical(m volumePathMapping) bool {
	if m.kind == volumeStagePath && !m.block {
		return m.pv == "" && m.pod == ""
	}
	return persistentVolumeName(m.pv) && (m.kind == volumeStagePath && m.pod == "" || m.kind == volumePublishPath && kubernetesUID(m.pod))
}
