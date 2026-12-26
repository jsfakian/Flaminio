package csi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/pkg/captoken"
)

// The owned lifecycle against the real in-memory metadata service, the real durable
// state store and real leaf files, with a simulated kernel (mounts, probe, format) and
// a simulated daemon (operation-bound entries, conditional detach).

const testRootMount = 100

// fakeKernel implements lifecycleOps. Leaves are real files under the test root, so
// the store's witness bookkeeping and removal run for real.
type fakeKernel struct {
	nextID                                                 uint64
	mounts                                                 map[string]mountEvidence
	content                                                map[string]probeClass // by volume: survives reattachment
	probes, formats, mountCalls, binds, unmounts, pinsOpen int
	formatErr                                              error
	unverified, busy, holder                               bool
	// grown are the devices whose filesystem grew; sizeAfterGrow, if set, is their size then.
	grown         []DeviceIdentity
	sizeAfterGrow uint64
	effects       []string
	// blocks are the read-only ublk devices by /dev path (the fake daemon's);
	// volumeState is every volume device's read-only flag and geometry.
	blocks      map[string]fakeBlock
	volumeState blockState
}

type fakeBlock struct {
	rdev  deviceNumber
	seq   uint64
	state blockState
}

func newFakeKernel() *fakeKernel {
	return &fakeKernel{nextID: 500, mounts: map[string]mountEvidence{}, content: map[string]probeClass{}, blocks: map[string]fakeBlock{},
		volumeState: blockState{size: 1 << 30, logicalBlockSize: 4096}}
}

func (k *fakeKernel) pinPath(s *qualifiedSession, path, volume string, kind volumePathKind, create bool) (*pinnedPath, error) {
	m, err := s.mapping(path, volume, kind)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, err
		}
	}
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	p := &pinnedPath{path: path, base: filepath.Base(path), parent: parent}
	file := kind == volumePublishPath && m.block
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if !create {
			_ = parent.Close()
			return nil, err
		}
		if file {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0o600)
			if err != nil {
				return nil, err
			}
			p.created = f
		} else {
			if err := os.Mkdir(path, 0o750); err != nil {
				return nil, err
			}
			if p.created, err = os.Open(path); err != nil {
				return nil, err
			}
		}
	}
	if p.leaf, err = os.Open(path); err != nil {
		_ = p.Close()
		return nil, err
	}
	if ev, ok := k.mounts[path]; ok {
		p.identity = ev.Stat
	} else if p.identity, err = statMountFile(p.leaf); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

type fakeDev struct {
	k      *fakeKernel
	rdev   deviceNumber
	seq    uint64
	state  blockState
	closed bool
}

func (d *fakeDev) Close() error {
	if d.closed {
		return errors.New("double close")
	}
	d.closed = true
	d.k.pinsOpen--
	return nil
}
func (d *fakeDev) stat() (deviceStat, error) {
	return deviceStat{mode: os.ModeDevice, rdev: d.rdev}, nil
}
func (d *fakeDev) diskseq() (uint64, error)        { return d.seq, nil }
func (d *fakeDev) blockState() (blockState, error) { return d.state, nil }

// pinDevice pins a volume device by its expected identity, or a read-only device the
// fake daemon serves by its path alone.
func (k *fakeKernel) pinDevice(path string, expected *DeviceIdentity) (*devicePin, error) {
	if expected == nil {
		b, ok := k.blocks[path]
		if !ok {
			return nil, deviceError{path, "no such block device"}
		}
		k.pinsOpen++
		return &devicePin{path: path, rdev: b.rdev, fd: &fakeDev{k: k, rdev: b.rdev, seq: b.seq, state: b.state}}, nil
	}
	if expected.Device != path {
		return nil, errors.New("strict device identity required")
	}
	k.pinsOpen++
	return &devicePin{path: path, rdev: expected.Rdev, fd: &fakeDev{k: k, rdev: expected.Rdev, seq: expected.Diskseq, state: k.volumeState}}, nil
}

func (k *fakeKernel) blockDevicePath(rdev deviceNumber) (string, error) {
	for path, b := range k.blocks {
		if b.rdev == rdev {
			return path, nil
		}
	}
	return "", os.ErrNotExist
}

func (k *fakeKernel) Inspect(_ *pathBootstrap, target string) (MountInspection, error) {
	var insp MountInspection
	if ev, ok := k.mounts[target]; ok {
		insp.Matches = []MountEntry{ev.Entry}
		st := ev.Stat
		insp.Stat = &st
	} else if fi, err := os.Lstat(target); err == nil {
		insp.Stat = &MountStat{Mode: fi.Mode()}
	}
	for p, ev := range k.mounts {
		if strings.HasPrefix(p, target+"/") {
			insp.Children = append(insp.Children, ev.Entry)
		}
	}
	return insp, nil
}

func (k *fakeKernel) SnapshotDeviceUses(_ *qualifiedSession, _ *devicePin, id DeviceIdentity) (DeviceUseSnapshot, error) {
	if k.holder {
		return DeviceUseSnapshot{}, errUnattributedHolder
	}
	var snap DeviceUseSnapshot
	for _, ev := range k.mounts {
		if ev.Entry.Device == id.Rdev || ev.Stat.block() && ev.Stat.Rdev == id.Rdev {
			snap.Uses = append(snap.Uses, DeviceUse{Mount: ev.Entry, Stat: ev.Stat, Block: ev.Stat.block()})
		}
	}
	return snap, nil
}

func (k *fakeKernel) probeHeldDevice(_ context.Context, _ *qualifiedSession, _ *devicePin, id DeviceIdentity) (probeClass, error) {
	k.probes++
	k.effects = append(k.effects, "probe")
	if c, ok := k.content[id.Volume]; ok {
		return c, nil
	}
	return probeBlank, nil
}

func (k *fakeKernel) formatHeldExt4(_ context.Context, _ *qualifiedSession, _ *devicePin, id DeviceIdentity) error {
	k.formats++
	k.effects = append(k.effects, "format")
	if k.formatErr != nil {
		return k.formatErr
	}
	k.content[id.Volume] = probeExt4
	return nil
}

func (k *fakeKernel) heldDeviceSize(pin *devicePin, expected DeviceIdentity) (uint64, error) {
	return HostMounter{}.heldDeviceSize(pin, expected)
}

func (k *fakeKernel) growHeldExt4(_ context.Context, _ *qualifiedSession, pin *devicePin, id DeviceIdentity) error {
	k.effects = append(k.effects, "grow")
	k.grown = append(k.grown, id)
	if k.sizeAfterGrow != 0 {
		pin.fd.(*fakeDev).state.size = k.sizeAfterGrow
	}
	return nil
}

func (k *fakeKernel) entry(device deviceNumber, root, fs string, options, super []string) MountEntry {
	k.nextID++
	return MountEntry{ID: k.nextID, ParentID: testRootMount, Device: device, Root: root, FSType: fs, Source: "fake", Options: options, SuperOptions: super}
}

func (k *fakeKernel) effect(path string, ev mountEvidence) (mountEvidence, error) {
	k.mounts[path] = ev
	if k.unverified {
		k.unverified = false
		return ev, fmt.Errorf("%w: injected", errUnverifiedMount)
	}
	return ev, nil
}

func (k *fakeKernel) mountStage(_ context.Context, _ *qualifiedSession, stage *pinnedPath, _ *devicePin, id DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	k.mountCalls++
	k.effects = append(k.effects, "mount")
	if _, ok := k.mounts[stage.path]; ok {
		return mountEvidence{}, errors.New("target path already has a mount")
	}
	super := []string{"rw"}
	if readonly {
		super = []string{"ro"}
	}
	e := k.entry(id.Rdev, "/", "ext4", expectedVFSOptions(c, readonly, false), super)
	return k.effect(stage.path, mountEvidence{Entry: e, Stat: MountStat{MountID: e.ID, Device: id.Rdev, Inode: 2, Mode: os.ModeDir | 0o755}})
}

func (k *fakeKernel) bindFilesystemPublication(_ *qualifiedSession, target, stage *pinnedPath, stageMount mountEvidence, _ *devicePin, id DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	k.binds++
	if cur, ok := k.mounts[stage.path]; !ok || cur.Entry.ID != stageMount.Entry.ID {
		return mountEvidence{}, errors.New("stage mount differs from its record")
	}
	e := k.entry(id.Rdev, "/", "ext4", expectedVFSOptions(c, readonly, false), stageMount.Entry.SuperOptions)
	return k.effect(target.path, mountEvidence{Entry: e, Stat: MountStat{MountID: e.ID, Device: id.Rdev, Inode: 2, Mode: os.ModeDir | 0o755}})
}

func (k *fakeKernel) bindBlockPublication(_ *qualifiedSession, target *pinnedPath, _ *devicePin, id DeviceIdentity, roPin *devicePin, roID DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	if readonly != (roPin != nil) {
		return mountEvidence{}, errReadonlyBlockNeedsDevice
	}
	k.binds++
	if readonly {
		id = roID // the publication's own read-only device, never the volume's
	}
	devtmpfs := deviceNumber{0, 5}
	e := k.entry(devtmpfs, "/"+filepath.Base(id.Device), "devtmpfs", expectedVFSOptions(c, readonly, true), []string{"rw"})
	return k.effect(target.path, mountEvidence{Entry: e, Stat: MountStat{MountID: e.ID, Device: devtmpfs, Rdev: id.Rdev, Inode: 99, Mode: os.ModeDevice | 0o600}, Diskseq: id.Diskseq})
}

func (k *fakeKernel) unmountOwned(_ *qualifiedSession, p *pinnedPath, _ string, _ volumePathKind, want mountEvidence) error {
	k.unmounts++
	ev, ok := k.mounts[p.path]
	if !ok || !sameMountEntry(ev.Entry, want.Entry) || !sameMountedObject(ev.Stat, want.Stat) {
		return errors.New("mount at the path is not the recorded mount")
	}
	if k.busy {
		return errMountBusy
	}
	if err := p.closeRoot(); err != nil {
		return err
	}
	delete(k.mounts, p.path)
	return nil
}

// fakeDaemon implements lifecycleDataplane: operation-bound entries, verified
// current-process handoffs, exact status and conditional detach.
type fakeDaemon struct {
	pub                              ed25519.PublicKey
	boot                             string
	nonce                            []byte
	instance, generation             uint64
	entries                          map[string]*fakeEntry
	attaches, detaches, statuses     int
	loseAttachReply, loseDetachReply bool
	refuse                           error
	// The read-only devices it serves, keyed by (attachment lifetime, key) like the
	// daemon's registry; created in kernel's blocks.
	kernel                                 *fakeKernel
	readonly                               map[string]*fakeReadonly
	roNext, roCreates, roDetaches, roInfos int
	roRefuse, roInfoErr                    error
	loseReadonlyDetachReply                bool
}

type fakeReadonly struct {
	key  string
	id   DeviceIdentity // its own number and disk sequence, its attachment's lifetime
	held bool           // an opener holds it: its teardown waits for the last close
}

type fakeEntry struct {
	operation string
	purpose   operationPurpose
	epoch     uint64
	id        DeviceIdentity
}

func newFakeDaemon(pub ed25519.PublicKey) *fakeDaemon {
	return &fakeDaemon{pub: pub, boot: testOwnerBoot, nonce: bytes.Repeat([]byte{7}, 32), instance: 1, entries: map[string]*fakeEntry{},
		readonly: map[string]*fakeReadonly{}}
}

func (d *fakeDaemon) restart() {
	d.nonce = bytes.Repeat([]byte{byte(d.instance + 8)}, 32)
	d.instance++
	d.entries = map[string]*fakeEntry{}
	for k := range d.readonly {
		d.removeReadonly(k)
	}
}

func (d *fakeDaemon) removeReadonly(k string) {
	if d.kernel != nil {
		delete(d.kernel.blocks, d.readonly[k].id.Device)
	}
	delete(d.readonly, k)
}

// AttachReadonly serves a read-only device over the volume's live normal attachment the
// identity names, idempotently per (attachment, key) (R4).
func (d *fakeDaemon) AttachReadonly(_ context.Context, att DeviceIdentity, key string) (string, error) {
	if d.roRefuse != nil {
		return "", d.roRefuse
	}
	if !att.validLifetime() || !validReadonlyKey(key) {
		return "", errors.New("data plane: invalid attach-readonly request")
	}
	e, ok := d.entries[att.Volume]
	if !ok || e.purpose != purposeNormal {
		return "", errNoWritableAttachment
	}
	if !sameLifetime(e.id, att) {
		return "", errStaleAttachment
	}
	k := lifetimeWords(att) + " " + key
	r, ok := d.readonly[k]
	if !ok {
		d.roNext++
		n := uint64(d.roNext)
		id := DeviceIdentity{Volume: att.Volume, State: "running", BootUUID: d.boot, Device: fmt.Sprintf("/dev/ublkb%d", 100+n),
			Instance: d.instance, Generation: att.Generation, FirstEpoch: att.FirstEpoch, Diskseq: 900 + n, Rdev: deviceNumber{260, uint32(n)}}
		r = &fakeReadonly{key: key, id: id}
		d.readonly[k] = r
		d.roCreates++
		vs := d.kernel.volumeState
		d.kernel.blocks[id.Device] = fakeBlock{rdev: id.Rdev, seq: id.Diskseq, state: blockState{readOnly: 1, size: vs.size, logicalBlockSize: vs.logicalBlockSize}}
	}
	return r.id.Device, nil
}

func (d *fakeDaemon) ReadonlyDeviceInfo(_ context.Context, volume string, rdev deviceNumber) (DeviceIdentity, error) {
	d.roInfos++
	if d.roInfoErr != nil {
		return DeviceIdentity{}, d.roInfoErr
	}
	for _, r := range d.readonly {
		if r.id.Volume == volume && r.id.Rdev == rdev {
			id := r.id
			id.Device = ""
			return id, nil
		}
	}
	return DeviceIdentity{}, nil
}

// DetachReadonly is the conditional teardown of one read-only device by its own
// identity; a held device is stopped but stays until its last opener closes.
func (d *fakeDaemon) DetachReadonly(_ context.Context, device DeviceIdentity) error {
	for k, r := range d.readonly {
		if r.id.Volume != device.Volume || r.id.Rdev != device.Rdev {
			continue
		}
		own := r.id
		own.Device = device.Device
		if !sameLifetime(own, device) {
			return errStaleDetach
		}
		d.roDetaches++
		if !r.held {
			d.removeReadonly(k)
		}
		break
	}
	if d.loseReadonlyDetachReply {
		d.loseReadonlyDetachReply = false
		return errors.New("data plane: no answer: EOF")
	}
	return nil
}

// readonlyDevices lists the volume's read-only devices the daemon serves.
func (d *fakeDaemon) readonlyDevices(volume string) []DeviceIdentity {
	var out []DeviceIdentity
	for _, r := range d.readonly {
		if r.id.Volume == volume {
			out = append(out, r.id)
		}
	}
	return out
}

func (d *fakeDaemon) AttachChallenge(context.Context) ([]byte, error) {
	return bytes.Clone(d.nonce), nil
}

func (d *fakeDaemon) start(volume, operation string, purpose operationPurpose, token, handoff []byte, hp captoken.HandoffPurpose) (string, error) {
	if d.refuse != nil {
		return "", d.refuse
	}
	claims, err := captoken.VerifyHandoff(d.pub, hp, d.nonce, token, handoff)
	if err != nil || claims.Volume != volume || claims.Node != "a" {
		return "", controlError("invalid current-process operation credentials")
	}
	if e, ok := d.entries[volume]; ok {
		if e.operation != operation || e.purpose != purpose || e.epoch != claims.Epoch {
			return "", controlError(volume + ": has an existing device lifetime; retry this handoff only after that device stops")
		}
		return e.id.Device, nil
	}
	d.attaches++
	d.generation++
	g := d.generation
	id := DeviceIdentity{Volume: volume, State: "running", BootUUID: d.boot, Device: fmt.Sprintf("/dev/ublkb%d", g),
		Instance: d.instance, Generation: g, FirstEpoch: claims.FirstEpoch, Diskseq: 40 + g, Rdev: deviceNumber{259, uint32(g)}}
	d.entries[volume] = &fakeEntry{operation: operation, purpose: purpose, epoch: claims.Epoch, id: id}
	if d.loseAttachReply {
		d.loseAttachReply = false
		return "", errors.New("data plane: no answer: EOF")
	}
	return id.Device, nil
}

func (d *fakeDaemon) AttachOperation(_ context.Context, volume, operation string, token, handoff []byte) (string, error) {
	return d.start(volume, operation, purposeNormal, token, handoff, captoken.HandoffNormal)
}

func (d *fakeDaemon) AttachInitialization(_ context.Context, volume, operation string, ticket, token, handoff []byte) (string, error) {
	c, err := captoken.VerifyInitialization(d.pub, ticket)
	if err != nil || c.Operation != operation || c.Volume != volume {
		return "", controlError("invalid current-process operation credentials")
	}
	return d.start(volume, operation, purposeInitialization, token, handoff, captoken.HandoffInitialization)
}

func (d *fakeDaemon) OperationStatus(_ context.Context, volume, operation string, purpose operationPurpose) (operationStatus, error) {
	d.statuses++
	e, ok := d.entries[volume]
	if !ok {
		return operationStatus{State: "none"}, nil
	}
	if e.operation != operation || e.purpose != purpose {
		return operationStatus{}, errStaleOperation
	}
	return operationStatus{State: "bound", Epoch: e.epoch, Identity: e.id}, nil
}

func (d *fakeDaemon) DetachDevice(_ context.Context, expected DeviceIdentity) error {
	e, ok := d.entries[expected.Volume]
	if !ok {
		return nil
	}
	if !sameLifetime(e.id, expected) {
		return errStaleDetach
	}
	d.detaches++
	delete(d.entries, expected.Volume)
	// The attachment's end stops every read-only device served over it (R9).
	for k, r := range d.readonly {
		if r.id.Volume == expected.Volume && r.id.Generation == expected.Generation {
			d.removeReadonly(k)
		}
	}
	if d.loseDetachReply {
		d.loseDetachReply = false
		return errors.New("data plane: no answer: EOF")
	}
	return nil
}

// testMeta wraps the real client to lose replies after the server committed.
type testMeta struct {
	*Meta
	loseAttach, loseReserve, loseStart, loseFinish bool
	attaches, reserves, starts, finishes           int
}

var errLostReply = status.Error(codes.Unavailable, "reply lost")

func (m *testMeta) Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	m.attaches++
	out, err := m.Meta.Attach(ctx, r)
	if err == nil && m.loseAttach {
		m.loseAttach = false
		return nil, errLostReply
	}
	return out, err
}

func (m *testMeta) ReserveInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	m.reserves++
	out, err := m.Meta.ReserveInitialization(ctx, r)
	if err == nil && m.loseReserve {
		m.loseReserve = false
		return nil, errLostReply
	}
	return out, err
}

func (m *testMeta) StartInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	m.starts++
	out, err := m.Meta.StartInitialization(ctx, r)
	if err == nil && m.loseStart {
		m.loseStart = false
		return nil, errLostReply
	}
	return out, err
}

func (m *testMeta) FinishInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.VolumeResponse, error) {
	m.finishes++
	out, err := m.Meta.FinishInitialization(ctx, r)
	if err == nil && m.loseFinish {
		m.loseFinish = false
		return nil, errLostReply
	}
	return out, err
}

// faultState fails selected store mutations, as a failed fsync would.
type faultState struct {
	lifecycleState
	failCreate, failReplace, failProfile bool
}

var errInjectedFsync = errors.New("injected fsync failure")

func (f *faultState) createOwner(r ownerRecord) error {
	if f.failCreate {
		return errInjectedFsync
	}
	return f.lifecycleState.createOwner(r)
}

func (f *faultState) replaceOwner(prev, next ownerRecord) error {
	if f.failReplace {
		return errInjectedFsync
	}
	return f.lifecycleState.replaceOwner(prev, next)
}

func (f *faultState) putProfile(p incarnationProfile) error {
	if f.failProfile {
		return errInjectedFsync
	}
	return f.lifecycleState.putProfile(p)
}

type lifecycleHarness struct {
	t       *testing.T
	ctx     context.Context
	root    string
	meta    *testMeta
	ctrl    *Controller
	kernel  *fakeKernel
	daemon  *fakeDaemon
	store   *stateStore
	state   *faultState
	session *qualifiedSession
	node    *Node
}

func newLifecycleHarness(t *testing.T) *lifecycleHarness {
	t.Helper()
	m := metaFixture(t)
	root := filepath.Join(t.TempDir(), "kubelet")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	b := &pathBootstrap{rootPath: root, bootID: testOwnerBoot, namespace: testOwnerNS, rootMountID: testRootMount}
	s := &qualifiedSession{bootstrap: b, profile: &validatedKubeletProfile{name: kubeletProfile135, root: root, namespace: testOwnerNS, mappings: map[string]volumePathMapping{}}}
	store := testStateStore(t, privateTestDir(t))
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	h := &lifecycleHarness{t: t, ctx: context.Background(), root: root, meta: &testMeta{Meta: m}, ctrl: &Controller{Meta: m},
		kernel: newFakeKernel(), daemon: newFakeDaemon(key.Public().(ed25519.PublicKey)), store: store, session: s}
	h.daemon.kernel = h.kernel
	h.state = &faultState{lifecycleState: store}
	h.node = &Node{NodeID: "a", lifecycle: &nodeLifecycle{node: "a", session: s, state: h.state, ops: h.kernel, dp: h.daemon, meta: h.meta}}
	return h
}

// restartPlugin models a plugin restart: volatile witnesses and the poisoned flag are
// lost; the durable records stay.
func (h *lifecycleHarness) restartPlugin() {
	h.t.Helper()
	dir := h.store.dir.Name()
	if err := h.store.Close(); err != nil {
		h.t.Fatal(err)
	}
	h.store = testStateStore(h.t, dir)
	h.state.lifecycleState = h.store
	l := h.node.lifecycle
	h.node = &Node{NodeID: "a", lifecycle: &nodeLifecycle{node: "a", session: l.session, state: h.state, ops: l.ops, dp: l.dp, meta: l.meta}}
}

type testVolume struct {
	id, stage, target string
	block             bool
}

func (h *lifecycleHarness) volume(id string, block bool, pods ...string) testVolume {
	h.t.Helper()
	vc := mountCap("")
	if block {
		vc = blockCap()
	}
	if _, err := h.ctrl.CreateVolume(h.ctx, &csi.CreateVolumeRequest{Name: id, VolumeCapabilities: []*csi.VolumeCapability{vc}}); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.ctrl.ControllerPublishVolume(h.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "a", VolumeCapability: vc}); err != nil {
		h.t.Fatal(err)
	}
	v := testVolume{id: id, block: block}
	maps := h.session.profile.mappings
	if block {
		v.stage = filepath.Join(h.root, "plugins/kubernetes.io/csi/volumeDevices/staging", id)
	} else {
		v.stage = filepath.Join(h.root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(id))), "globalmount")
	}
	maps[v.stage] = volumePathMapping{volume: id, pv: id, kind: volumeStagePath, block: block}
	if len(pods) == 0 {
		pods = []string{"pod-1"}
	}
	for i, pod := range pods {
		target := h.target(id, pod, block)
		if i == 0 {
			v.target = target
		}
	}
	return v
}

func (h *lifecycleHarness) target(id, pod string, block bool) string {
	var target string
	if block {
		target = filepath.Join(h.root, "plugins/kubernetes.io/csi/volumeDevices/publish", id, pod)
	} else {
		target = filepath.Join(h.root, "pods", pod, "volumes/kubernetes.io~csi", id, "mount")
	}
	h.session.profile.mappings[target] = volumePathMapping{volume: id, pv: id, pod: pod, kind: volumePublishPath, block: block}
	return target
}

func (v testVolume) capability() *csi.VolumeCapability {
	if v.block {
		return blockCap()
	}
	return mountCap("ext4")
}

func (h *lifecycleHarness) stage(v testVolume) error {
	_, err := h.node.NodeStageVolume(h.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: v.capability()})
	return err
}

func (h *lifecycleHarness) publishAt(v testVolume, target string, vc *csi.VolumeCapability, readonly bool) error {
	_, err := h.node.NodePublishVolume(h.ctx, &csi.NodePublishVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, TargetPath: target, VolumeCapability: vc, Readonly: readonly})
	return err
}

func (h *lifecycleHarness) publish(v testVolume) error {
	return h.publishAt(v, v.target, v.capability(), false)
}

func (h *lifecycleHarness) unpublish(v testVolume, target string) error {
	_, err := h.node.NodeUnpublishVolume(h.ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: v.id, TargetPath: target})
	return err
}

func (h *lifecycleHarness) unstage(v testVolume) error {
	_, err := h.node.NodeUnstageVolume(h.ctx, &csi.NodeUnstageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage})
	return err
}

func (h *lifecycleHarness) owner(path string) (ownerRecord, bool) {
	h.t.Helper()
	r, found, err := h.store.owner(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return r, found
}

func (h *lifecycleHarness) init(id string) *metav1.InitializationState {
	h.t.Helper()
	v, err := h.meta.GetVolume(h.ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return v.GetInitialization()
}

func (h *lifecycleHarness) checkNoLeakedPins() {
	h.t.Helper()
	if h.kernel.pinsOpen != 0 {
		h.t.Fatalf("%d device pins left open", h.kernel.pinsOpen)
	}
}

func TestOwnedLifecycleFreshFilesystemEndToEnd(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false, "pod-1", "pod-2")
	if s := h.init(v.id).GetState(); s != metav1.InitializationPhase_INITIALIZATION_PHASE_FRESH_FS {
		t.Fatalf("new ext4 volume is %v, want FreshFs", s)
	}
	wantCode(t, "stage", h.stage(v), codes.OK)
	init := h.init(v.id)
	if init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS || h.kernel.formats != 1 || h.meta.starts != 1 || h.meta.finishes != 1 {
		t.Fatalf("after stage: init %v formats %d starts %d finishes %d", init, h.kernel.formats, h.meta.starts, h.meta.finishes)
	}
	rec, found := h.owner(v.stage)
	if !found || rec.Phase != phaseReady || rec.Purpose != purposeNormal || rec.Operation == init.GetOperation() || rec.MountID == 0 || !rec.Created {
		t.Fatalf("stage record %+v", rec)
	}
	// The private initialization entry was detached; only the normal one remains.
	if e := h.daemon.entries[v.id]; e == nil || e.purpose != purposeNormal || e.operation != rec.Operation || h.daemon.detaches != 1 {
		t.Fatalf("daemon entries %+v detaches %d", h.daemon.entries, h.daemon.detaches)
	}
	if p, _, _ := h.store.profile(v.id, rec.FirstEpoch, ""); p.InitializationProgress != progressToolSucceeded || p.Operation != init.GetOperation() {
		t.Fatalf("profile %+v", p)
	}
	h.checkNoLeakedPins()

	// An exact retry changes nothing.
	attaches, mounts, probes := h.daemon.attaches, h.kernel.mountCalls, h.kernel.probes
	wantCode(t, "stage retry", h.stage(v), codes.OK)
	if h.daemon.attaches != attaches || h.kernel.mountCalls != mounts || h.kernel.probes != probes || h.kernel.formats != 1 {
		t.Fatal("stage retry repeated an effect")
	}
	// An incompatible stage request at the same path is AlreadyExists.
	ro := mountCap("ext4")
	ro.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	_, err := h.node.NodeStageVolume(h.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: ro})
	wantCode(t, "incompatible stage retry", err, codes.AlreadyExists)

	wantCode(t, "publish", h.publish(v), codes.OK)
	pub, _ := h.owner(v.target)
	if pub.Phase != phaseReady || pub.Operation != rec.Operation || !sameTuple(pub, rec) || h.kernel.binds != 1 {
		t.Fatalf("publication %+v binds %d", pub, h.kernel.binds)
	}
	wantCode(t, "publish retry", h.publish(v), codes.OK)
	if h.kernel.binds != 1 {
		t.Fatal("publish retry remounted")
	}
	wantCode(t, "same target readonly", h.publishAt(v, v.target, v.capability(), true), codes.AlreadyExists)
	second := h.target(v.id, "pod-2", false)
	wantCode(t, "second single-writer target", h.publishAt(v, second, v.capability(), false), codes.FailedPrecondition)
	if _, found := h.owner(second); found || h.kernel.binds != 1 {
		t.Fatal("refused second publication left state or an effect")
	}
	wantCode(t, "unstage with a publication", h.unstage(v), codes.FailedPrecondition)

	wantCode(t, "unpublish", h.unpublish(v, v.target), codes.OK)
	if _, found := h.owner(v.target); found {
		t.Fatal("publication record not retired")
	}
	if _, err := os.Lstat(v.target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created publication leaf not removed: %v", err)
	}
	wantCode(t, "unpublish retry", h.unpublish(v, v.target), codes.OK)

	wantCode(t, "unstage", h.unstage(v), codes.OK)
	if _, found := h.owner(v.stage); found || len(h.daemon.entries) != 0 || len(h.kernel.mounts) != 0 {
		t.Fatalf("after unstage: record %v entries %v mounts %v", found, h.daemon.entries, h.kernel.mounts)
	}
	if _, err := os.Lstat(v.stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created stage leaf not removed: %v", err)
	}
	wantCode(t, "unstage retry", h.unstage(v), codes.OK)

	// Staging again remounts the ReadyFs filesystem under a fresh normal epoch, never
	// formatting it a second time.
	wantCode(t, "restage", h.stage(v), codes.OK)
	if h.kernel.formats != 1 || h.meta.starts != 1 {
		t.Fatalf("restage formatted again: %d", h.kernel.formats)
	}
	h.checkNoLeakedPins()
}

func TestOwnedLifecycleRawBlock(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	wantCode(t, "stage", h.stage(v), codes.OK)
	if h.kernel.probes != 0 || h.kernel.formats != 0 || h.kernel.mountCalls != 0 {
		t.Fatal("block stage probed, formatted or mounted")
	}
	if s := h.init(v.id).GetState(); s != metav1.InitializationPhase_INITIALIZATION_PHASE_SEALED_RAW {
		t.Fatalf("block volume state %v", s)
	}
	wantCode(t, "publish", h.publish(v), codes.OK)
	if ev := h.kernel.mounts[v.target]; !ev.Stat.block() {
		t.Fatalf("block publication %+v", ev)
	}
	wantCode(t, "publish retry", h.publish(v), codes.OK)
	wantCode(t, "unpublish", h.unpublish(v, v.target), codes.OK)
	wantCode(t, "unstage", h.unstage(v), codes.OK)
	if len(h.daemon.entries) != 0 || len(h.kernel.mounts) != 0 {
		t.Fatalf("leftover entries %v mounts %v", h.daemon.entries, h.kernel.mounts)
	}
	h.checkNoLeakedPins()
}

func TestOwnedValidationBeforeEffects(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	other := h.volume("pvc-2", false)
	bad := map[string]error{
		"bad volume id":     h.stage(testVolume{id: "-x", stage: v.stage}),
		"unmapped stage":    h.stage(testVolume{id: v.id, stage: filepath.Join(h.root, "elsewhere")}),
		"noncanonical path": h.stage(testVolume{id: v.id, stage: v.stage + "/"}),
		"relative path":     h.stage(testVolume{id: v.id, stage: "globalmount"}),
		"another volume's":  h.stage(testVolume{id: v.id, stage: other.stage}),
		"block on fs path":  h.stage(testVolume{id: v.id, stage: v.stage, block: true}),
		"unmapped target":   h.publishAt(v, filepath.Join(h.root, "pods/x/volumes/kubernetes.io~csi/pvc-1/mount"), v.capability(), false),
		"unpublish id":      h.unpublish(testVolume{id: "a b"}, v.target),
		"unstage path":      h.unstage(testVolume{id: v.id, stage: v.target}),
	}
	flags := mountCap("ext4")
	flags.GetMount().MountFlags = []string{"discard"}
	_, bad["unsupported flag"] = h.node.NodeStageVolume(h.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: flags})
	both := mountCap("ext4")
	both.GetMount().MountFlags = []string{"rw"}
	bad["rw under readonly"] = h.publishAt(v, v.target, both, true)
	for name, err := range bad {
		wantCode(t, name, err, codes.InvalidArgument)
	}
	records, err := h.store.ownerRecords()
	if err != nil || len(records) != 0 || h.meta.attaches != 0 || h.daemon.statuses != 0 || h.kernel.probes != 0 {
		t.Fatalf("validation failures had effects: records %v", records)
	}
}

func TestOwnedRawStageThenFilesystemStageAlreadyExists(t *testing.T) {
	h := newLifecycleHarness(t)
	// One Unknown-profile volume, a raw stage at its block path, then a filesystem stage.
	if err := createUnknown(h.meta.Meta, "pvc-u"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ctrl.ControllerPublishVolume(h.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "pvc-u", NodeId: "a", VolumeCapability: blockCap()}); err != nil {
		t.Fatal(err)
	}
	raw := testVolume{id: "pvc-u", block: true, stage: filepath.Join(h.root, "plugins/kubernetes.io/csi/volumeDevices/staging/pvc-u")}
	h.session.profile.mappings[raw.stage] = volumePathMapping{volume: "pvc-u", pv: "pvc-u", kind: volumeStagePath, block: true}
	wantCode(t, "raw stage", h.stage(raw), codes.OK)
	fs := testVolume{id: "pvc-u", stage: filepath.Join(h.root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte("pvc-u"))), "globalmount")}
	h.session.profile.mappings[fs.stage] = volumePathMapping{volume: "pvc-u", kind: volumeStagePath}
	wantCode(t, "filesystem stage B", h.stage(fs), codes.AlreadyExists)
	if h.kernel.probes != 0 || h.kernel.formats != 0 {
		t.Fatal("filesystem stage B probed or formatted")
	}
	// After the raw path is retired, the incarnation's Raw profile still refuses it.
	wantCode(t, "raw unstage", h.unstage(raw), codes.OK)
	wantCode(t, "filesystem stage after retirement", h.stage(fs), codes.AlreadyExists)
	if h.kernel.probes != 0 || h.kernel.formats != 0 {
		t.Fatal("filesystem stage after retirement probed or formatted")
	}
}

func TestOwnedInitializationLostReserveAndAttachReplies(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.meta.loseReserve = true
	wantCode(t, "lost Reserve reply", h.stage(v), codes.Unavailable)
	reserved := h.init(v.id)
	if reserved.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED || h.daemon.attaches != 0 {
		t.Fatalf("after lost Reserve: %v attaches %d", reserved, h.daemon.attaches)
	}
	rec, _ := h.owner(v.stage)
	if rec.Phase != phaseReservedUnbound || rec.AuthorityEpoch != 0 || rec.Operation != reserved.GetOperation() {
		t.Fatalf("intent after lost Reserve %+v", rec)
	}
	// The retry recovers the same operation's credentials: no second reservation epoch.
	h.daemon.loseAttachReply = true
	wantCode(t, "lost attach-init reply", h.stage(v), codes.OK)
	if h.daemon.attaches != 2 || h.kernel.formats != 1 || h.init(v.id).GetEpoch() != reserved.GetEpoch() {
		t.Fatalf("attaches %d (init + normal) formats %d init %v", h.daemon.attaches, h.kernel.formats, h.init(v.id))
	}
}

func TestOwnedInitializationDaemonRestartNeedsManualRecovery(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.meta.loseReserve = true
	wantCode(t, "lost Reserve reply", h.stage(v), codes.Unavailable)
	h.daemon.restart()
	h.restartPlugin()
	wantCode(t, "new daemon process", h.stage(v), codes.FailedPrecondition)
	if h.daemon.attaches != 0 || h.kernel.probes != 0 || h.kernel.formats != 0 {
		t.Fatal("a new daemon process recovered initialization credentials")
	}
	wantCode(t, "unfinished initialization keeps its record", h.unstage(v), codes.FailedPrecondition)
	if _, found := h.owner(v.stage); !found {
		t.Fatal("initialization intent was dropped")
	}
}

func TestOwnedInitializationUncertainStartNeverFormats(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.meta.loseStart = true
	wantCode(t, "lost Start reply", h.stage(v), codes.Unavailable)
	if h.kernel.formats != 0 || h.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED {
		t.Fatalf("formats %d init %v", h.kernel.formats, h.init(v.id))
	}
	for _, restart := range []bool{false, true} {
		if restart {
			h.restartPlugin()
		}
		wantCode(t, "retry after uncertain Start", h.stage(v), codes.FailedPrecondition)
	}
	if h.kernel.formats != 0 || h.meta.starts != 1 {
		t.Fatalf("uncertain Start led to formats %d starts %d", h.kernel.formats, h.meta.starts)
	}
}

func TestOwnedInitializationUnverifiedFormatIsNotRetried(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.kernel.formatErr = fmt.Errorf("%w: killed", errFormatUnverified)
	wantCode(t, "pre-signature tool kill", h.stage(v), codes.Internal)
	h.kernel.formatErr = nil // the device still probes blank
	wantCode(t, "blank retry", h.stage(v), codes.FailedPrecondition)
	if h.kernel.formats != 1 {
		t.Fatalf("formats %d", h.kernel.formats)
	}
}

func TestOwnedInitializationLostFinishReply(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.meta.loseFinish = true
	wantCode(t, "lost Finish reply", h.stage(v), codes.Unavailable)
	if h.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
		t.Fatal("Finish did not commit")
	}
	h.restartPlugin()
	wantCode(t, "retry after lost Finish", h.stage(v), codes.OK)
	if h.kernel.formats != 1 || h.meta.starts != 1 {
		t.Fatalf("formats %d starts %d", h.kernel.formats, h.meta.starts)
	}
	h.checkNoLeakedPins()
}

func TestOwnedInitializationNonblankFreshVolumeRefusedWithoutStart(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.kernel.content[v.id] = probeUnrecognized
	wantCode(t, "nonblank fresh volume", h.stage(v), codes.FailedPrecondition)
	if h.meta.starts != 0 || h.kernel.formats != 0 || h.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED {
		t.Fatalf("starts %d formats %d", h.meta.starts, h.kernel.formats)
	}
	if p, _, _ := h.store.profile(v.id, h.init(v.id).GetFirstEpoch(), ""); p.InitializationProgress != progressNone {
		t.Fatalf("profile %+v", p)
	}
}

func TestOwnedIntentFsyncFailureBlocksAttach(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.state.failCreate = true
	wantCode(t, "intent fsync failure", h.stage(v), codes.Internal)
	if h.meta.reserves != 0 || h.meta.attaches != 0 || h.daemon.attaches != 0 {
		t.Fatal("metadata or daemon attach without a durable intent")
	}
	h.state.failCreate = false
	wantCode(t, "retry", h.stage(v), codes.OK)
}

func TestOwnedStartedMarkerFsyncFailureBlocksStart(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	// The none profile is written with the intent; fail only the started marker.
	h.node.lifecycle.state = &markerFault{faultState: h.state}
	wantCode(t, "started marker fsync failure", h.stage(v), codes.Internal)
	if h.meta.starts != 0 || h.kernel.formats != 0 {
		t.Fatal("Start or format without a durable started marker")
	}
}

type markerFault struct{ *faultState }

func (m *markerFault) putProfile(p incarnationProfile) error {
	if p.InitializationProgress == progressStarted {
		return errInjectedFsync
	}
	return m.faultState.putProfile(p)
}

func TestOwnedNormalAttachLostReplies(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	h.meta.loseAttach = true
	wantCode(t, "lost metadata Attach reply", h.stage(v), codes.Unavailable)
	if h.daemon.attaches != 0 {
		t.Fatal("daemon attach without a granted epoch")
	}
	first, _ := h.meta.GetVolume(h.ctx, v.id)
	h.daemon.loseAttachReply = true
	wantCode(t, "lost daemon reply recovered by status", h.stage(v), codes.OK)
	rec, _ := h.owner(v.stage)
	if h.daemon.attaches != 1 || rec.AuthorityEpoch <= first.GetEpoch() || rec.Phase != phaseReady {
		t.Fatalf("attaches %d record %+v", h.daemon.attaches, rec)
	}
}

func TestOwnedDaemonRestartBeforeEffectsTakesNewOperation(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	// Bind, then lose the entry before the stage became ready.
	h.node.lifecycle.state = &readyFault{faultState: h.state}
	wantCode(t, "crash before ready", h.stage(v), codes.Internal)
	rec, _ := h.owner(v.stage)
	if rec.Phase != phasePreparing {
		t.Fatalf("record %+v", rec)
	}
	h.daemon.restart()
	h.restartPlugin()
	wantCode(t, "retry after daemon restart", h.stage(v), codes.OK)
	next, _ := h.owner(v.stage)
	if next.Operation == rec.Operation || next.Phase != phaseReady || h.daemon.attaches != 2 {
		t.Fatalf("record %+v attaches %d", next, h.daemon.attaches)
	}
}

type readyFault struct{ *faultState }

func (r *readyFault) replaceOwner(prev, next ownerRecord) error {
	if next.Phase == phaseReady {
		return errInjectedFsync
	}
	return r.faultState.replaceOwner(prev, next)
}

func TestOwnedUnrecordedStageMountIsNotAdopted(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	h.node.lifecycle.state = &readyFault{faultState: h.state}
	h.kernel.busy = true // the best-effort rollback also fails
	wantCode(t, "crash between mount and ready", h.stage(v), codes.Internal)
	h.kernel.busy = false
	h.restartPlugin()
	mounts := h.kernel.mountCalls
	wantCode(t, "unrecorded live mount", h.stage(v), codes.FailedPrecondition)
	wantCode(t, "unstage keeps it", h.unstage(v), codes.FailedPrecondition)
	if h.kernel.mountCalls != mounts || h.kernel.unmounts != 1 || len(h.kernel.mounts) != 1 {
		t.Fatalf("unrecorded mount was adopted or removed: %v", h.kernel.mounts)
	}
}

func TestOwnedPublishUnverifiedEffectRolledBack(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	wantCode(t, "stage", h.stage(v), codes.OK)
	h.kernel.unverified = true
	wantCode(t, "unverified bind", h.publish(v), codes.Internal)
	rec, _ := h.owner(v.target)
	if _, ok := h.kernel.mounts[v.target]; ok || rec.MountID != 0 || rec.Phase != phasePreparing || h.kernel.unmounts != 1 {
		t.Fatalf("unverified bind not rolled back: record %+v", rec)
	}
	wantCode(t, "retry", h.publish(v), codes.OK)
	if h.kernel.binds != 2 {
		t.Fatalf("binds %d", h.kernel.binds)
	}
}

func TestOwnedUnpublishPreservesForeignAndPreexisting(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	wantCode(t, "stage", h.stage(v), codes.OK)

	// Absent: success without removing anything.
	if err := os.MkdirAll(v.target, 0o750); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "absent", h.unpublish(v, v.target), codes.OK)
	if _, err := os.Stat(v.target); err != nil {
		t.Fatal("absent unpublish removed an unowned leaf")
	}
	// An unowned live mount refuses without mutation.
	h.kernel.mounts[v.target] = mountEvidence{Entry: MountEntry{ID: 9, ParentID: testRootMount, Root: "/", FSType: "tmpfs"}}
	wantCode(t, "unowned mount", h.unpublish(v, v.target), codes.FailedPrecondition)
	delete(h.kernel.mounts, v.target)

	// A preexisting leaf is observed, not created, and stays after unpublish.
	wantCode(t, "publish on preexisting leaf", h.publish(v), codes.OK)
	if rec, _ := h.owner(v.target); rec.Created {
		t.Fatal("preexisting leaf recorded as created")
	}
	other := h.volume("pvc-2", false)
	wantCode(t, "another volume's unpublish", h.unpublish(other, v.target), codes.InvalidArgument)
	wantCode(t, "unpublish", h.unpublish(v, v.target), codes.OK)
	if _, err := os.Stat(v.target); err != nil {
		t.Fatal("unpublish removed a preexisting leaf")
	}
}

func TestOwnedUnpublishAfterRestartPreservesCreatedLeaf(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	wantCode(t, "stage", h.stage(v), codes.OK)
	wantCode(t, "publish", h.publish(v), codes.OK)
	h.restartPlugin() // the original created-leaf witness is gone
	wantCode(t, "unpublish", h.unpublish(v, v.target), codes.OK)
	if _, err := os.Stat(v.target); err != nil {
		t.Fatal("a created leaf was removed without its continuous witness")
	}
	if _, found := h.owner(v.target); found {
		t.Fatal("record not retired")
	}
}

func TestOwnedUnpublishBusyRetainsState(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	wantCode(t, "stage", h.stage(v), codes.OK)
	wantCode(t, "publish", h.publish(v), codes.OK)
	h.kernel.busy = true
	wantCode(t, "busy", h.unpublish(v, v.target), codes.FailedPrecondition)
	rec, found := h.owner(v.target)
	if !found || rec.Phase != phaseRemoving || rec.MountID == 0 {
		t.Fatalf("busy unpublish record %+v", rec)
	}
	wantCode(t, "publish while removing", h.publish(v), codes.FailedPrecondition)
	h.kernel.busy = false
	wantCode(t, "retry", h.unpublish(v, v.target), codes.OK)
	if _, err := os.Lstat(v.target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created leaf kept despite its continuous witness")
	}
}

func TestOwnedUnstageConditionalDetachLostReplyAndReplacement(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	wantCode(t, "stage", h.stage(v), codes.OK)
	h.daemon.loseDetachReply = true
	wantCode(t, "lost detach reply", h.unstage(v), codes.Unavailable)
	if rec, _ := h.owner(v.stage); rec.Phase != phaseRemoving {
		t.Fatalf("record %+v", rec)
	}
	// A replacement entry under another operation appears: it is stale and untouched.
	h.daemon.entries[v.id] = &fakeEntry{operation: testOperation2, purpose: purposeNormal, epoch: 99,
		id: DeviceIdentity{Volume: v.id, State: "running", BootUUID: testOwnerBoot, Device: "/dev/ublkb9", Instance: 1, Generation: 9, FirstEpoch: 1, Diskseq: 9, Rdev: deviceNumber{259, 9}}}
	wantCode(t, "retry", h.unstage(v), codes.OK)
	if e := h.daemon.entries[v.id]; e == nil || e.operation != testOperation2 || h.daemon.detaches != 1 {
		t.Fatal("replacement entry was detached")
	}
}

func TestOwnedUnstageRefusesUnattributedHolder(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	wantCode(t, "stage", h.stage(v), codes.OK)
	h.kernel.holder = true
	wantCode(t, "holder", h.unstage(v), codes.FailedPrecondition)
	if h.daemon.detaches != 0 {
		t.Fatal("detached a device in use")
	}
	h.kernel.holder = false
	wantCode(t, "retry", h.unstage(v), codes.OK)
}

func TestOwnedStageDeviceLifetimeChangeRefused(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-1", false)
	wantCode(t, "stage", h.stage(v), codes.OK)
	rec, _ := h.owner(v.stage)
	// V dies and W appears at the same path under the same operation name: refused.
	e := h.daemon.entries[v.id]
	e.id.Generation++
	e.id.Diskseq++
	mounts, binds := h.kernel.mountCalls, h.kernel.binds
	wantCode(t, "stage retry", h.stage(v), codes.FailedPrecondition)
	wantCode(t, "publish", h.publish(v), codes.FailedPrecondition)
	if h.kernel.mountCalls != mounts || h.kernel.binds != binds {
		t.Fatal("effect on a changed lifetime")
	}
	if after, _ := h.owner(v.stage); !sameTuple(after, rec) {
		t.Fatal("record adopted the changed lifetime")
	}
}

func TestOwnedPreviousBootRecordsRetiredWhenUnmounted(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	wantCode(t, "stage", h.stage(v), codes.OK)
	wantCode(t, "publish", h.publish(v), codes.OK)
	// Reboot: the kernel and daemon state are gone; records name the old boot.
	h.kernel.mounts = map[string]mountEvidence{}
	h.daemon.restart()
	const newBoot = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	h.session.bootstrap.bootID = newBoot
	h.daemon.boot = newBoot
	h.restartPlugin()
	h.store.bootID = newBoot
	if _, err := h.ctrl.ControllerPublishVolume(h.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.id, NodeId: "a", VolumeCapability: blockCap()}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "stage after reboot", h.stage(v), codes.OK)
	rec, _ := h.owner(v.stage)
	if rec.BootID != newBoot || rec.Phase != phaseReady {
		t.Fatalf("record %+v", rec)
	}
	if _, found := h.owner(v.target); found {
		t.Fatal("old-boot publication not retired")
	}
	wantCode(t, "publish after reboot", h.publish(v), codes.OK)
}

func TestOwnedStateFailureRecoversBeforeNextRPC(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	h.store.failed = errInjectedFsync // as after a failed mutation
	wantCode(t, "poisoned store", h.stage(v), codes.Internal)
	if h.meta.attaches != 0 {
		t.Fatal("effect after a state failure")
	}
	wantCode(t, "recovered", h.stage(v), codes.OK)
}

// docs/issues/17, S1, S5: the node's own attaches need nothing after an unhold. Each takes a new
// epoch and holds the volume again, whether or not a publish came first, and so does the private
// initialization of a volume unheld before its first stage. An unstage between them is a detach.
func TestOwnedStageAfterUnhold(t *testing.T) {
	for _, republish := range []bool{false, true} {
		for _, block := range []bool{false, true} {
			h := newLifecycleHarness(t)
			v := h.volume("pvc-1", block)
			var last uint64
			for round := range 3 {
				wantCode(t, "controller unpublish", unpublishWith(h.ctrl, v.id, "a"), codes.OK)
				if r, err := h.meta.GetVolume(h.ctx, v.id); err != nil || r.GetHeld() || r.GetTarget() != "a" {
					t.Fatalf("after unpublish: held %v target %q %v", r.GetHeld(), r.GetTarget(), err)
				}
				if republish {
					if _, err := publishWith(h.ctrl, v.id, "a", v.capability()); err != nil {
						t.Fatal(err)
					}
				}
				if !republish && !block && round == 0 {
					// No client holds it, so a late stage must not claim its first format.
					wantCode(t, "first stage without a publish", h.stage(v), codes.FailedPrecondition)
					if r, err := h.meta.GetVolume(h.ctx, v.id); err != nil || r.GetHeld() || h.kernel.formats != 0 {
						t.Fatalf("after a refused stage: held %v, %d formats, %v", r.GetHeld(), h.kernel.formats, err)
					}
					if _, err := publishWith(h.ctrl, v.id, "a", v.capability()); err != nil {
						t.Fatal(err)
					}
				}
				wantCode(t, "stage", h.stage(v), codes.OK)
				r, err := h.meta.GetVolume(h.ctx, v.id)
				rec, _ := h.owner(v.stage)
				if err != nil || !r.GetHeld() || r.GetEpoch() <= last || rec.AuthorityEpoch != r.GetEpoch() {
					t.Fatalf("republish %v block %v round %d: held %v epoch %d after %d, record %d, %v", republish, block, round, r.GetHeld(), r.GetEpoch(), last, rec.AuthorityEpoch, err)
				}
				last = r.GetEpoch()
				wantCode(t, "unstage", h.unstage(v), codes.OK)
			}
			if !block && h.kernel.formats != 1 {
				t.Fatalf("formatted %d times", h.kernel.formats)
			}
			h.checkNoLeakedPins()
		}
	}
}

// The data plane's refusals of an attach that waited for its maintenance target reach kubelet
// with their codes, and the stage succeeds once that target has ended (S12).
func TestOwnedStageWhileMaintenanceEnds(t *testing.T) {
	h := newLifecycleHarness(t)
	v := h.volume("pvc-b", true)
	h.daemon.refuse = controlError(v.id + ": the maintenance target did not end within 30 s")
	wantCode(t, "30 s passed", h.stage(v), codes.Unavailable)
	h.daemon.refuse = controlError(v.id + ": the attach's time ran out waiting for the maintenance target to end")
	wantCode(t, "its own time ran out", h.stage(v), codes.DeadlineExceeded)
	h.daemon.refuse = nil
	wantCode(t, "retry", h.stage(v), codes.OK)
	h.checkNoLeakedPins()
}
