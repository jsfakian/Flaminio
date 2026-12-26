//go:build linux

package csi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/control/failover"
)

// Independent regression tests of the owned node lifecycle (#79 U6b; design "Files
// touched": node_ownership_test.go). They reuse node_lifecycle_linux_test.go's harness
// (real in-memory metadata service, real durable state store, real leaf files, simulated
// kernel and daemon) and wrap its four seams so that every call lands in one ordered
// event log. Any call can fail once, before its effect (a failed fsync, an unsent or
// refused request) or after it (a lost reply). A crash is such a failure followed by a
// plugin restart from the durable store.

var errInjected = errors.New("injected failure")

type seamFault struct {
	event string // the event name to fail
	nth   int    // its occurrence, from 1
	after bool   // the effect happens, then its reply is lost
}

func (f seamFault) String() string {
	mode := "before"
	if f.after {
		mode = "after"
	}
	return fmt.Sprintf("%s#%d/%s", f.event, f.nth, mode)
}

type seamLog struct {
	events []string // a failed call is suffixed "!"
	seen   map[string]int
	fault  seamFault
	fired  bool
	// errs fails every call of the named event with that error, without the effect.
	errs map[string]error
	// hooks run before a call of the named event, whether or not it fails.
	hooks map[string]func()
}

func (p *seamLog) do(event string, fn func() error) error {
	if h := p.hooks[event]; h != nil {
		h()
	}
	if p.seen == nil {
		p.seen = map[string]int{}
	}
	p.seen[event]++
	if err := p.errs[event]; err != nil {
		p.events = append(p.events, event+"!")
		return err
	}
	if !p.fired && p.fault.event == event && p.fault.nth == p.seen[event] {
		p.fired = true
		if p.fault.after {
			if err := fn(); err != nil {
				p.events = append(p.events, event+"!")
				return err
			}
		}
		p.events = append(p.events, event+"!")
		return errInjected
	}
	err := fn()
	if err != nil {
		p.events = append(p.events, event+"!")
	} else {
		p.events = append(p.events, event)
	}
	return err
}

func seamCall[T any](p *seamLog, event string, fn func() (T, error)) (T, error) {
	var out T
	// A value returned with an error (unverified mount evidence) passes through; an
	// injected failure before the call returns the zero value.
	err := p.do(event, func() error {
		var err error
		out, err = fn()
		return err
	})
	return out, err
}

// count is the number of calls of event, failed or not.
func (p *seamLog) count(event string) int {
	n := 0
	for _, e := range p.events {
		if e == event || e == event+"!" {
			n++
		}
	}
	return n
}

type seamState struct {
	lifecycleState
	p *seamLog
}

func (s *seamState) createOwner(r ownerRecord) error {
	return s.p.do("state.create", func() error { return s.lifecycleState.createOwner(r) })
}

func (s *seamState) replaceOwner(prev, next ownerRecord) error {
	event := "state.replace:" + string(next.Phase)
	// A readonly device's own transition is its own event (readonly raw block).
	if d := next.ReadonlyDevice; d != nil && (prev.ReadonlyDevice == nil || prev.ReadonlyDevice.State != d.State) {
		event = "state.readonly:" + string(d.State)
	}
	return s.p.do(event, func() error { return s.lifecycleState.replaceOwner(prev, next) })
}

func (s *seamState) retireOwner(prev ownerRecord) error {
	return s.p.do("state.retire", func() error { return s.lifecycleState.retireOwner(prev) })
}

func (s *seamState) putProfile(next incarnationProfile) error {
	return s.p.do("state.profile:"+string(next.InitializationProgress), func() error { return s.lifecycleState.putProfile(next) })
}

func (s *seamState) removeWitnessedLeaf(r ownerRecord, pp *pinnedPath) error {
	return s.p.do("state.unlink", func() error { return s.lifecycleState.removeWitnessedLeaf(r, pp) })
}

type seamMeta struct {
	lifecycleMeta
	p *seamLog
}

func (m *seamMeta) GetVolume(ctx context.Context, id string) (*metav1.Volume, error) {
	out, err := seamCall(m.p, "meta.get", func() (*metav1.Volume, error) { return m.lifecycleMeta.GetVolume(ctx, id) })
	return out, lostReply(err)
}

func (m *seamMeta) Attach(ctx context.Context, r *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	out, err := seamCall(m.p, "meta.attach", func() (*metav1.AttachResponse, error) { return m.lifecycleMeta.Attach(ctx, r) })
	return out, lostReply(err)
}

func (m *seamMeta) ReserveInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	out, err := seamCall(m.p, "meta.reserve", func() (*metav1.InitializationResponse, error) { return m.lifecycleMeta.ReserveInitialization(ctx, r) })
	return out, lostReply(err)
}

func (m *seamMeta) StartInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.InitializationResponse, error) {
	out, err := seamCall(m.p, "meta.start", func() (*metav1.InitializationResponse, error) { return m.lifecycleMeta.StartInitialization(ctx, r) })
	return out, lostReply(err)
}

func (m *seamMeta) FinishInitialization(ctx context.Context, r *metav1.InitializationRequest) (*metav1.VolumeResponse, error) {
	out, err := seamCall(m.p, "meta.finish", func() (*metav1.VolumeResponse, error) { return m.lifecycleMeta.FinishInitialization(ctx, r) })
	return out, lostReply(err)
}

// lostReply presents an injected metadata failure as the transport failure it models.
func lostReply(err error) error {
	if errors.Is(err, errInjected) {
		return errLostReply
	}
	return err
}

type seamDaemon struct {
	lifecycleDataplane
	p *seamLog
	// detached records every conditional detach request exactly as sent.
	detached []DeviceIdentity
	// rewrite, when set, replaces an operation status reply.
	rewrite func(operationStatus, error) (operationStatus, error)
}

func (d *seamDaemon) AttachChallenge(ctx context.Context) ([]byte, error) {
	return seamCall(d.p, "dp.challenge", func() ([]byte, error) { return d.lifecycleDataplane.AttachChallenge(ctx) })
}

func (d *seamDaemon) AttachOperation(ctx context.Context, volume, operation string, token, handoff []byte) (string, error) {
	return seamCall(d.p, "dp.attach", func() (string, error) {
		return d.lifecycleDataplane.AttachOperation(ctx, volume, operation, token, handoff)
	})
}

func (d *seamDaemon) AttachInitialization(ctx context.Context, volume, operation string, ticket, token, handoff []byte) (string, error) {
	return seamCall(d.p, "dp.attach-init", func() (string, error) {
		return d.lifecycleDataplane.AttachInitialization(ctx, volume, operation, ticket, token, handoff)
	})
}

func (d *seamDaemon) OperationStatus(ctx context.Context, volume, operation string, purpose operationPurpose) (operationStatus, error) {
	return seamCall(d.p, "dp.status", func() (operationStatus, error) {
		st, err := d.lifecycleDataplane.OperationStatus(ctx, volume, operation, purpose)
		if d.rewrite != nil {
			return d.rewrite(st, err)
		}
		return st, err
	})
}

func (d *seamDaemon) DetachDevice(ctx context.Context, expected DeviceIdentity) error {
	d.detached = append(d.detached, expected)
	return d.p.do("dp.detach", func() error { return d.lifecycleDataplane.DetachDevice(ctx, expected) })
}

func (d *seamDaemon) AttachReadonly(ctx context.Context, attachment DeviceIdentity, key string) (string, error) {
	return seamCall(d.p, "dp.attach-ro", func() (string, error) { return d.lifecycleDataplane.AttachReadonly(ctx, attachment, key) })
}

func (d *seamDaemon) ReadonlyDeviceInfo(ctx context.Context, volume string, rdev deviceNumber) (DeviceIdentity, error) {
	return seamCall(d.p, "dp.ro-info", func() (DeviceIdentity, error) { return d.lifecycleDataplane.ReadonlyDeviceInfo(ctx, volume, rdev) })
}

func (d *seamDaemon) DetachReadonly(ctx context.Context, device DeviceIdentity) error {
	return d.p.do("dp.detach-ro", func() error { return d.lifecycleDataplane.DetachReadonly(ctx, device) })
}

type seamOps struct {
	lifecycleOps
	p *seamLog
	// readonly records the effective readonly each mount primitive received.
	readonly []bool
}

func (o *seamOps) pinPath(s *qualifiedSession, path, volume string, kind volumePathKind, create bool) (*pinnedPath, error) {
	return seamCall(o.p, "ops.pin", func() (*pinnedPath, error) { return o.lifecycleOps.pinPath(s, path, volume, kind, create) })
}

func (o *seamOps) pinDevice(path string, expected *DeviceIdentity) (*devicePin, error) {
	return seamCall(o.p, "ops.pin-device", func() (*devicePin, error) { return o.lifecycleOps.pinDevice(path, expected) })
}

func (o *seamOps) Inspect(b *pathBootstrap, target string) (MountInspection, error) {
	return seamCall(o.p, "ops.inspect", func() (MountInspection, error) { return o.lifecycleOps.Inspect(b, target) })
}

func (o *seamOps) SnapshotDeviceUses(s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (DeviceUseSnapshot, error) {
	return seamCall(o.p, "ops.snapshot", func() (DeviceUseSnapshot, error) { return o.lifecycleOps.SnapshotDeviceUses(s, pin, expected) })
}

func (o *seamOps) probeHeldDevice(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) (probeClass, error) {
	return seamCall(o.p, "ops.probe", func() (probeClass, error) { return o.lifecycleOps.probeHeldDevice(ctx, s, pin, expected) })
}

func (o *seamOps) formatHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error {
	return o.p.do("ops.format", func() error { return o.lifecycleOps.formatHeldExt4(ctx, s, pin, expected) })
}

func (o *seamOps) heldDeviceSize(pin *devicePin, expected DeviceIdentity) (uint64, error) {
	return seamCall(o.p, "ops.size", func() (uint64, error) { return o.lifecycleOps.heldDeviceSize(pin, expected) })
}

func (o *seamOps) growHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error {
	return o.p.do("ops.grow", func() error { return o.lifecycleOps.growHeldExt4(ctx, s, pin, expected) })
}

func (o *seamOps) mountStage(ctx context.Context, s *qualifiedSession, stage *pinnedPath, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	o.readonly = append(o.readonly, readonly)
	return seamCall(o.p, "ops.mount", func() (mountEvidence, error) {
		return o.lifecycleOps.mountStage(ctx, s, stage, pin, expected, c, readonly)
	})
}

func (o *seamOps) bindFilesystemPublication(s *qualifiedSession, target, stage *pinnedPath, stageMount mountEvidence, pin *devicePin, expected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	o.readonly = append(o.readonly, readonly)
	return seamCall(o.p, "ops.bind", func() (mountEvidence, error) {
		return o.lifecycleOps.bindFilesystemPublication(s, target, stage, stageMount, pin, expected, c, readonly)
	})
}

func (o *seamOps) bindBlockPublication(s *qualifiedSession, target *pinnedPath, pin *devicePin, expected DeviceIdentity, roPin *devicePin, roExpected DeviceIdentity, c ownerCapability, readonly bool) (mountEvidence, error) {
	o.readonly = append(o.readonly, readonly)
	return seamCall(o.p, "ops.bind", func() (mountEvidence, error) {
		return o.lifecycleOps.bindBlockPublication(s, target, pin, expected, roPin, roExpected, c, readonly)
	})
}

func (o *seamOps) blockDevicePath(rdev deviceNumber) (string, error) {
	return seamCall(o.p, "ops.device-path", func() (string, error) { return o.lifecycleOps.blockDevicePath(rdev) })
}

func (o *seamOps) unmountOwned(s *qualifiedSession, pp *pinnedPath, volume string, kind volumePathKind, want mountEvidence) error {
	return o.p.do("ops.unmount", func() error { return o.lifecycleOps.unmountOwned(s, pp, volume, kind, want) })
}

// seamHarness wraps a lifecycle harness's four seams in one log.
type seamHarness struct {
	*lifecycleHarness
	p     *seamLog
	smeta *seamMeta
	sdp   *seamDaemon
	sops  *seamOps
}

func newSeamHarness(t *testing.T) *seamHarness {
	h := newLifecycleHarness(t)
	p := &seamLog{hooks: map[string]func(){}, errs: map[string]error{}}
	s := &seamHarness{lifecycleHarness: h, p: p, smeta: &seamMeta{lifecycleMeta: h.meta, p: p},
		sdp: &seamDaemon{lifecycleDataplane: h.daemon, p: p}, sops: &seamOps{lifecycleOps: h.kernel, p: p}}
	s.install()
	return s
}

// install puts the seam wrappers, and a tripwire on the Node's own data plane (NodeGetInfo's
// list and the tombstone sweep's delete), on the current node.
func (s *seamHarness) install() {
	l := s.node.lifecycle
	l.state = &seamState{lifecycleState: s.state, p: s.p}
	l.meta, l.dp, l.ops = s.smeta, s.sdp, s.sops
	s.node.Dataplane = &legacyTripwire{t: s.t}
}

// crash restarts the plugin from its durable store; the kernel, daemon and metadata
// service keep their state.
func (s *seamHarness) crash() {
	s.restartPlugin()
	s.install()
}

// eraseState replaces the node's durable state with an empty store, as on a fresh node
// or after the local cache was lost.
func (s *seamHarness) eraseState() {
	s.t.Helper()
	if err := s.store.Close(); err != nil {
		s.t.Fatal(err)
	}
	s.store = testStateStore(s.t, privateTestDir(s.t))
	s.state.lifecycleState = s.store
	l := s.node.lifecycle
	s.node = &Node{NodeID: "a", lifecycle: &nodeLifecycle{node: "a", session: l.session, state: s.state, ops: l.ops, dp: l.dp, meta: l.meta}}
	s.install()
}

// arm sets one fault and clears the occurrence counters.
func (s *seamHarness) arm(f seamFault) {
	s.p.fault, s.p.fired, s.p.seen = f, false, nil
}

// mark returns the current log position.
func (s *seamHarness) mark() int { return len(s.p.events) }

// since lists the logged events after mark.
func (s *seamHarness) since(mark int) []string { return slices.Clone(s.p.events[mark:]) }

// mutations lists the logged calls after mark that change state outside the plugin's
// memory: durable state, metadata, the daemon or the kernel.
func (s *seamHarness) mutations(mark int) []string {
	var out []string
	for _, e := range s.p.events[mark:] {
		name := strings.TrimSuffix(e, "!")
		switch {
		case strings.HasPrefix(name, "state."), name == "meta.attach", name == "meta.reserve", name == "meta.start",
			name == "meta.finish", name == "dp.attach", name == "dp.attach-init", name == "dp.detach", name == "dp.attach-ro", name == "dp.detach-ro",
			name == "ops.format", name == "ops.grow", name == "ops.mount", name == "ops.bind", name == "ops.unmount", name == "ops.pin":
			out = append(out, e)
		}
	}
	return out
}

func (s *seamHarness) profileOf(volume string, first uint64) (incarnationProfile, bool) {
	s.t.Helper()
	p, found, err := s.store.profile(volume, first, "")
	if err != nil {
		s.t.Fatal(err)
	}
	return p, found
}

func (s *seamHarness) firstEpoch(volume string) uint64 { return s.init(volume).GetFirstEpoch() }

// guardOrdering checks, at each effect, that what must be durable before it is: the
// intent before any metadata grant or daemon attach, the granted epoch and nonce before
// the daemon attach, the bound tuple before probe, format or mount, the started marker
// and Start before the format, the tool's success before Finish, and only a normal
// attachment of a ReadyFs volume under a mount (S2, initialization contract).
func (s *seamHarness) guardOrdering(t *testing.T, v testVolume) {
	rec := func(what string) (ownerRecord, bool) {
		r, found, err := s.store.owner(v.stage)
		if err != nil {
			t.Errorf("%s: read state: %v", what, err)
		}
		return r, found
	}
	intent := func(what string) func() {
		return func() {
			if r, found := rec(what); !found || r.Operation == "" || len(r.TargetNonce) == 0 && what != "meta.attach" {
				t.Errorf("%s without a durable intent: %+v", what, r)
			}
		}
	}
	s.p.hooks["meta.reserve"] = intent("meta.reserve")
	s.p.hooks["meta.attach"] = intent("meta.attach")
	granted := func(what string) func() {
		return func() {
			r, found := rec(what)
			if !found || r.AuthorityEpoch == 0 || !bytes.Equal(r.TargetNonce, s.daemon.nonce) {
				t.Errorf("%s before the granted epoch and current nonce are durable: %+v", what, r)
			}
		}
	}
	s.p.hooks["dp.attach-init"] = granted("dp.attach-init")
	s.p.hooks["dp.attach"] = granted("dp.attach")
	bound := func(what string) func() {
		return func() {
			r, found := rec(what)
			if _, ok := recordedIdentity(r); !found || !ok || r.Phase == phaseReservedUnbound {
				t.Errorf("%s before the bound tuple is durable: %+v", what, r)
			}
		}
	}
	s.p.hooks["ops.snapshot"] = bound("ops.snapshot")
	s.p.hooks["ops.probe"] = bound("ops.probe")
	s.p.hooks["meta.start"] = func() {
		bound("meta.start")()
		r, _ := rec("meta.start")
		if p, found := s.profileOf(v.id, r.FirstEpoch); !found || p.InitializationProgress != progressStarted || p.Operation != r.Operation {
			t.Errorf("Start before the durable started marker: %+v", p)
		}
	}
	s.p.hooks["ops.format"] = func() {
		bound("ops.format")()
		r, _ := rec("ops.format")
		if p, _ := s.profileOf(v.id, r.FirstEpoch); p.InitializationProgress != progressStarted {
			t.Errorf("format without the durable started marker: %+v", p)
		}
		if s.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED || s.p.count("meta.start") != 1 ||
			!slices.Contains(s.p.events, "meta.start") {
			t.Errorf("format without this operation's successful Start reply: %v", s.p.events)
		}
		if r.Purpose != purposeInitialization || s.daemon.entries[v.id] == nil || s.daemon.entries[v.id].purpose != purposeInitialization {
			t.Errorf("format outside the private initialization attachment")
		}
	}
	s.p.hooks["meta.finish"] = func() {
		r, _ := rec("meta.finish")
		if p, _ := s.profileOf(v.id, r.FirstEpoch); p.InitializationProgress != progressToolSucceeded {
			t.Errorf("Finish without durable tool success: %+v", p)
		}
	}
	s.p.hooks["ops.mount"] = func() {
		bound("ops.mount")()
		r, _ := rec("ops.mount")
		if r.Phase != phasePreparing || r.LeafIno == 0 || r.Purpose != purposeNormal {
			t.Errorf("mount before the leaf evidence is durable, or under an initialization record: %+v", r)
		}
		if e := s.daemon.entries[v.id]; e == nil || e.purpose != purposeNormal || e.operation != r.Operation {
			t.Errorf("mount of a device that is not this record's normal attachment")
		}
		if !v.block {
			if st := s.init(v.id).GetState(); st != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
				t.Errorf("filesystem mount of a volume in use state %v", st)
			}
		}
	}
}

// legacyTripwire fails the test if a volume RPC reaches the Node's own data plane, which
// serves only NodeGetInfo and the tombstone sweep; the lifecycle has its own seams.
type legacyTripwire struct{ t *testing.T }

func (l *legacyTripwire) trip(what string) error {
	l.t.Errorf("volume RPC called the Node's data plane: %s", what)
	return errors.New("node data plane")
}

func (l *legacyTripwire) List(context.Context) (NodeVolumes, error) {
	return NodeVolumes{}, l.trip("list")
}
func (l *legacyTripwire) Delete(context.Context, string) error { return l.trip("delete") }

// mutating events can fail after their effect (a lost reply or an fsync error after
// the rename); reads only fail before.
func mutatingEvent(e string) bool {
	switch {
	case strings.HasPrefix(e, "state."), e == "meta.attach", e == "meta.reserve", e == "meta.start", e == "meta.finish",
		e == "dp.attach", e == "dp.attach-init", e == "dp.detach", e == "ops.format":
		return true
	}
	return false
}

// faultsOf lists one fault at every call of a clean run, before and (for mutations)
// after its effect.
func faultsOf(clean []string) []seamFault {
	seen := map[string]int{}
	var out []seamFault
	for _, e := range clean {
		seen[e]++
		out = append(out, seamFault{event: e, nth: seen[e]})
		if mutatingEvent(e) {
			out = append(out, seamFault{event: e, nth: seen[e], after: true})
		}
	}
	return out
}

func cleanStageEvents(t *testing.T, setup func(*seamHarness) testVolume) []string {
	t.Helper()
	s := newSeamHarness(t)
	v := setup(s)
	m := s.mark()
	wantCode(t, "clean stage", s.stage(v), codes.OK)
	events := s.since(m)
	for _, e := range events {
		if strings.HasSuffix(e, "!") {
			t.Fatalf("clean run has a failed call: %v", events)
		}
	}
	return events
}

// --- (1) The one-shot format ---

// The exact step order of a fresh filesystem stage: durable intent, Reserve, durable
// grant, attach-init, durable tuple, blank probe, durable started marker, Start, the
// one format, durable tool success, Finish, conditional detach of the private entry,
// a new normal operation, fresh Attach epoch, normal attach, ext4 probe and mount.
func TestOwnedInitializationStepOrder(t *testing.T) {
	got := cleanStageEvents(t, func(s *seamHarness) testVolume { return s.volume("pvc-1", false) })
	var want []string
	for _, e := range got {
		switch e {
		case "state.profile:none", "state.create", "meta.reserve", "dp.attach-init", "state.replace:bound", "ops.probe", "state.profile:started",
			"meta.start", "ops.format", "state.profile:tool_succeeded", "meta.finish", "dp.detach", "meta.attach", "dp.attach",
			"ops.mount", "state.replace:ready":
			want = append(want, e)
		}
	}
	order := []string{"state.profile:none", "state.create", "meta.reserve", "dp.attach-init", "state.replace:bound", "ops.probe", "state.profile:started",
		"meta.start", "ops.format", "state.profile:tool_succeeded", "meta.finish", "dp.detach", "meta.attach", "dp.attach",
		"state.replace:bound", "ops.probe", "ops.mount", "state.replace:ready"}
	if !slices.Equal(want, order) {
		t.Fatalf("initialization order\n got %v\nwant %v", want, order)
	}
}

// A crash or lost reply at every call of a fresh filesystem stage, then retries with
// plugin restarts from the durable store: at most one Start and one format ever, each
// only after its durable predecessor; every retry before the started marker completes;
// every uncertain start refuses for quiesced manual recovery (initialization contract).
func TestOwnedInitializationCrashAtEveryBoundaryFormatsAtMostOnce(t *testing.T) {
	setup := func(s *seamHarness) testVolume { return s.volume("pvc-1", false) }
	for _, f := range faultsOf(cleanStageEvents(t, setup)) {
		t.Run(f.String(), func(t *testing.T) {
			s := newSeamHarness(t)
			v := setup(s)
			s.guardOrdering(t, v)
			s.arm(f)
			err := s.stage(v)
			if !s.p.fired {
				t.Fatal("the fault never fired: the clean run is not deterministic")
			}
			for i := 0; i < 3 && err != nil; i++ {
				if i > 0 {
					s.crash()
				}
				err = s.stage(v)
			}
			if f.event == "state.replace:ready" && f.after {
				s.readyWithoutMount(t, v, err)
			}
			if n := s.p.count("ops.format"); n > 1 {
				t.Fatalf("formatted %d times", n)
			}
			if n := s.p.count("meta.start"); n > 1 {
				t.Fatalf("started %d times", n)
			}
			first := s.firstEpoch(v.id)
			p, _ := s.profileOf(v.id, first)
			init := s.init(v.id)
			if err == nil {
				rec, _ := s.owner(v.stage)
				if init.GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS || s.kernel.formats != 1 ||
					rec.Phase != phaseReady || rec.Purpose != purposeNormal || s.kernel.mounts[v.stage].Entry.ID == 0 {
					t.Fatalf("staged without exactly one completed initialization: init %v formats %d record %+v", init, s.kernel.formats, rec)
				}
			} else {
				wantCode(t, "unrecoverable retry", err, codes.FailedPrecondition)
				if p.InitializationProgress != progressStarted {
					t.Fatalf("a retry without an uncertain start did not complete: %v (profile %+v)", err, p)
				}
				if st := init.GetState(); st != metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED && st != metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED {
					t.Fatalf("uncertain start left use state %v", st)
				}
				if _, found := s.owner(v.stage); !found {
					t.Fatal("the initialization intent was dropped")
				}
				wantCode(t, "unstage keeps the initialization record", s.unstage(v), codes.FailedPrecondition)
				if _, found := s.owner(v.stage); !found {
					t.Fatal("unstage dropped the initialization intent")
				}
			}
			if p.InitializationProgress == progressStarted && err == nil {
				t.Fatal("staged with an uncertain start")
			}
			s.checkNoLeakedPins()
		})
	}
}

// The same for normal (never formatting) stages: a raw block volume and a filesystem
// volume whose create profile was Unknown and already holds ext4.
func TestOwnedNormalStageCrashAtEveryBoundary(t *testing.T) {
	for name, setup := range map[string]func(*seamHarness) testVolume{
		"block": func(s *seamHarness) testVolume { return s.volume("pvc-b", true) },
		"unknown ext4": func(s *seamHarness) testVolume {
			v := s.unknownVolume("pvc-u", false)
			s.kernel.content[v.id] = probeExt4
			return v
		},
	} {
		for _, f := range faultsOf(cleanStageEvents(t, setup)) {
			t.Run(name+"/"+f.String(), func(t *testing.T) {
				s := newSeamHarness(t)
				v := setup(s)
				s.guardOrdering(t, v)
				s.arm(f)
				err := s.stage(v)
				if !s.p.fired {
					t.Fatal("the fault never fired")
				}
				for i := 0; i < 3 && err != nil; i++ {
					if i > 0 {
						s.crash()
					}
					err = s.stage(v)
				}
				if name == "unknown ext4" && f.event == "state.replace:ready" && f.after {
					s.readyWithoutMount(t, v, err)
				}
				wantCode(t, "eventual stage", err, codes.OK)
				if s.p.count("ops.format") != 0 || s.p.count("meta.start") != 0 || s.p.count("meta.reserve") != 0 {
					t.Fatal("a normal stage reached the initialization path")
				}
				rec, _ := s.owner(v.stage)
				if e := s.daemon.entries[v.id]; rec.Phase != phaseReady || e == nil || e.operation != rec.Operation || len(s.daemon.entries) != 1 {
					t.Fatalf("record %+v entries %v", rec, s.daemon.entries)
				}
				// Nothing leaked: the stage tears down completely.
				wantCode(t, "unstage", s.unstage(v), codes.OK)
				if len(s.daemon.entries) != 0 || len(s.kernel.mounts) != 0 {
					t.Fatalf("after unstage: entries %v mounts %v", s.daemon.entries, s.kernel.mounts)
				}
				s.checkNoLeakedPins()
			})
		}
	}
}

// readyWithoutMount checks the boundary where the ready record became durable although
// its write reported failure, so the verified mount was rolled back. kubelet sends no
// NodeUnstageVolume after that final error: the stage's retry alone retires the mountless
// ready record as unstage would (conditional detach of its lifetime, retire) and stages
// again under a new operation, never remounting the old one (79-U6b-I1 as amended by
// 79-U6b-R1-A3).
func (s *seamHarness) readyWithoutMount(t *testing.T, v testVolume, err error) {
	t.Helper()
	wantCode(t, "stage retry after a ready record without its mount", err, codes.OK)
	rec, _ := s.owner(v.stage)
	if s.p.count("state.retire") != 1 || s.p.count("ops.unmount") != 1 {
		t.Fatalf("the mountless ready record was not retired by the retry: %v", s.p.events)
	}
	if e := s.daemon.entries[v.id]; e == nil || e.operation != rec.Operation || len(s.daemon.entries) != 1 || s.kernel.mounts[v.stage].Entry.ID != rec.MountID {
		t.Fatalf("record %+v entries %v mounts %v", rec, s.daemon.entries, s.kernel.mounts)
	}
}

// unknownVolume creates a volume with no create profile (as an old CSI controller did),
// publishes it to node a and maps its stage path.
func (s *seamHarness) unknownVolume(id string, block bool) testVolume {
	s.t.Helper()
	vc := mountCap("ext4")
	if block {
		vc = blockCap()
	}
	if err := createUnknown(s.meta.Meta, id); err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "a", VolumeCapability: vc}); err != nil {
		s.t.Fatal(err)
	}
	return s.mapVolume(id, block, "pod-1")
}

// mapVolume maps id's stage and one target path of the given access type.
func (s *seamHarness) mapVolume(id string, block bool, pod string) testVolume {
	v := testVolume{id: id, block: block}
	if block {
		v.stage = filepath.Join(s.root, "plugins/kubernetes.io/csi/volumeDevices/staging", id)
	} else {
		v.stage = filepath.Join(s.root, "plugins/kubernetes.io/csi", DriverName, fmt.Sprintf("%x", sha256.Sum256([]byte(id))), "globalmount")
	}
	s.session.profile.mappings[v.stage] = volumePathMapping{volume: id, pv: id, kind: volumeStagePath, block: block}
	v.target = s.target(id, pod, block)
	return v
}

// Formatting needs the FreshFs grant and a blank probe: an Unknown, ReadyFs or
// SealedRaw volume, or a non-blank fresh one, is never formatted, Started or Reserved.
func TestOwnedNeverFormatsWithoutFreshBlankAuthority(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*seamHarness) testVolume
		want  codes.Code
	}{
		"unknown blank": {func(s *seamHarness) testVolume { return s.unknownVolume("pvc-u", false) }, codes.FailedPrecondition},
		"unknown foreign": {func(s *seamHarness) testVolume {
			v := s.unknownVolume("pvc-u", false)
			s.kernel.content[v.id] = probeForeign
			return v
		}, codes.FailedPrecondition},
		"ready filesystem wiped blank": {func(s *seamHarness) testVolume {
			v := s.volume("pvc-1", false)
			wantCode(t, "initial stage", s.stage(v), codes.OK)
			wantCode(t, "unstage", s.unstage(v), codes.OK)
			s.kernel.content[v.id] = probeBlank
			return v
		}, codes.FailedPrecondition},
		"ready filesystem ambiguous": {func(s *seamHarness) testVolume {
			v := s.volume("pvc-1", false)
			wantCode(t, "initial stage", s.stage(v), codes.OK)
			wantCode(t, "unstage", s.unstage(v), codes.OK)
			s.kernel.content[v.id] = probeAmbiguous
			return v
		}, codes.FailedPrecondition},
		"sealed raw as filesystem": {func(s *seamHarness) testVolume {
			s.volume("pvc-r", true)
			return s.mapVolume("pvc-r", false, "pod-9")
		}, codes.FailedPrecondition},
		"fresh foreign": {func(s *seamHarness) testVolume {
			v := s.volume("pvc-1", false)
			s.kernel.content[v.id] = probeForeign
			return v
		}, codes.FailedPrecondition},
		"fresh ext4": {func(s *seamHarness) testVolume {
			v := s.volume("pvc-1", false)
			s.kernel.content[v.id] = probeExt4
			return v
		}, codes.FailedPrecondition},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			v := c.setup(s)
			formats, starts, mounts := s.kernel.formats, s.meta.starts, s.kernel.mountCalls
			for i := 0; i < 2; i++ {
				wantCode(t, name, s.stage(v), c.want)
				s.crash()
			}
			if s.kernel.formats != formats || s.meta.starts != starts || s.kernel.mountCalls != mounts {
				t.Fatalf("formats %d->%d starts %d->%d mounts %d->%d", formats, s.kernel.formats, starts, s.meta.starts, mounts, s.kernel.mountCalls)
			}
			if st := s.init(v.id).GetState(); st == metav1.InitializationPhase_INITIALIZATION_PHASE_STARTED {
				t.Fatal("a refused volume was started")
			}
			s.checkNoLeakedPins()
		})
	}
}

// Fresh-node and erased-cache cases (S2, S3): permanent metadata use state, not the
// local profile, decides. A formatted volume restaged with no local history mounts
// without a second format; a sealed raw volume staged as a filesystem with no local
// history is refused before any probe.
func TestOwnedErasedLocalHistoryNeverRegrantsFormatting(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	wantCode(t, "stage", s.stage(v), codes.OK)
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	s.eraseState()
	wantCode(t, "restage with no local history", s.stage(v), codes.OK)
	if s.kernel.formats != 1 || s.meta.starts != 1 || s.meta.reserves != 1 {
		t.Fatalf("formats %d starts %d reserves %d", s.kernel.formats, s.meta.starts, s.meta.reserves)
	}

	raw := s.volume("pvc-r", true)
	wantCode(t, "raw stage", s.stage(raw), codes.OK)
	wantCode(t, "raw unstage", s.unstage(raw), codes.OK)
	s.eraseState()
	fs := s.mapVolume(raw.id, false, "pod-7")
	probes, m := s.kernel.probes, s.mark()
	wantCode(t, "filesystem stage of a sealed raw volume", s.stage(fs), codes.FailedPrecondition)
	if s.kernel.probes != probes {
		t.Fatal("a sealed raw volume was probed for a filesystem stage")
	}
	if muts := s.mutations(m); len(muts) != 0 {
		t.Fatalf("refused filesystem stage of a sealed raw volume had effects: %v", muts)
	}
}

// After the private entry was detached and Finish recorded ReadyFs, losing every local
// profile still never formats: the stage record keeps no grant and the volume mounts.
func TestOwnedInitializationLostProfileAfterStartRefuses(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	s.meta.loseStart = true
	wantCode(t, "lost Start reply", s.stage(v), codes.Unavailable)
	// The profile cache is lost, the intent survives: metadata Started still refuses.
	if err := os.RemoveAll(filepath.Join(s.store.dir.Name(), "profiles")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.store.dir.Name(), "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.crash()
	wantCode(t, "retry with the profile lost", s.stage(v), codes.FailedPrecondition)
	if s.kernel.formats != 0 || s.meta.starts != 1 {
		t.Fatalf("formats %d starts %d", s.kernel.formats, s.meta.starts)
	}
}

// --- (3) Lost replies and daemon restarts ---

// A normal stage whose metadata epoch was granted but whose daemon restarted before the
// attach takes a new challenge and a genuinely newer Attach epoch, never the old one.
func TestOwnedNormalDaemonRestartAfterGrantTakesFreshEpoch(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-b", true)
	s.arm(seamFault{event: "dp.attach", nth: 1})
	wantCode(t, "attach not sent", s.stage(v), codes.Unavailable)
	granted, _ := s.owner(v.stage)
	if granted.AuthorityEpoch == 0 || s.daemon.attaches != 0 {
		t.Fatalf("record %+v attaches %d", granted, s.daemon.attaches)
	}
	old := bytes.Clone(s.daemon.nonce)
	s.daemon.restart()
	s.crash()
	wantCode(t, "retry after daemon restart", s.stage(v), codes.OK)
	rec, _ := s.owner(v.stage)
	if rec.Operation != granted.Operation || rec.AuthorityEpoch <= granted.AuthorityEpoch || bytes.Equal(rec.TargetNonce, old) ||
		!bytes.Equal(rec.TargetNonce, s.daemon.nonce) || s.daemon.attaches != 1 {
		t.Fatalf("record %+v (granted %d) attaches %d", rec, granted.AuthorityEpoch, s.daemon.attaches)
	}
}

// A lost attach-init reply recovers in the same daemon process even across a plugin
// restart (exact Reserved operation, same epoch); after a daemon restart it needs
// quiesced manual recovery: no new Reserve, attach or format.
func TestOwnedInitializationLostAttachInitReply(t *testing.T) {
	t.Run("same daemon, plugin restart", func(t *testing.T) {
		// attach-init reached the daemon, its reply and the status query were lost.
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.p.errs["dp.status"] = errors.New("data plane: no answer: EOF")
		wantCode(t, "status unreachable", s.stage(v), codes.Unavailable)
		delete(s.p.errs, "dp.status")
		reserved := s.init(v.id)
		s.crash()
		wantCode(t, "same-process recovery", s.stage(v), codes.OK)
		if s.daemon.attaches != 2 || s.kernel.formats != 1 || s.meta.reserves != 1 || s.init(v.id).GetOperation() != reserved.GetOperation() {
			t.Fatalf("attaches %d formats %d reserves %d", s.daemon.attaches, s.kernel.formats, s.meta.reserves)
		}
	})
	t.Run("same daemon, attach-init never sent", func(t *testing.T) {
		// The entry is absent: the exact Reserved credentials are replayed under the same
		// epoch with the stored nonce, never a new reservation.
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.arm(seamFault{event: "dp.attach-init", nth: 1})
		wantCode(t, "attach-init not sent", s.stage(v), codes.Unavailable)
		reserved := s.init(v.id)
		s.crash()
		wantCode(t, "replay", s.stage(v), codes.OK)
		if s.meta.reserves != 2 || s.daemon.attaches != 2 || s.kernel.formats != 1 {
			t.Fatalf("reserves %d attaches %d formats %d", s.meta.reserves, s.daemon.attaches, s.kernel.formats)
		}
		if p, _ := s.profileOf(v.id, reserved.GetFirstEpoch()); p.Operation != reserved.GetOperation() || p.AuthorityEpoch != reserved.GetEpoch() {
			t.Fatalf("initialization ran under another operation or epoch: %+v, reserved %v", p, reserved)
		}
	})
	t.Run("daemon restart", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.p.errs["dp.status"] = errors.New("data plane: no answer: EOF")
		wantCode(t, "status unreachable", s.stage(v), codes.Unavailable)
		delete(s.p.errs, "dp.status")
		s.daemon.restart()
		s.crash()
		m := s.mark()
		wantCode(t, "new daemon process", s.stage(v), codes.FailedPrecondition)
		for _, e := range s.since(m) {
			// Not even a refused attempt: a new process never replays old credentials.
			if e := strings.TrimSuffix(e, "!"); e == "meta.reserve" || e == "dp.attach-init" || e == "dp.attach" || e == "ops.format" || e == "meta.start" {
				t.Fatalf("new daemon process reached %s", e)
			}
		}
		if st := s.init(v.id).GetState(); st != metav1.InitializationPhase_INITIALIZATION_PHASE_RESERVED {
			t.Fatalf("use state %v", st)
		}
	})
	t.Run("bound, then daemon restart before Start", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.p.errs["ops.snapshot"] = errors.New("injected snapshot failure")
		wantCode(t, "fails after bind", s.stage(v), codes.Internal)
		delete(s.p.errs, "ops.snapshot")
		if rec, _ := s.owner(v.stage); rec.Phase != phaseBound || rec.Purpose != purposeInitialization {
			t.Fatalf("record %+v", rec)
		}
		s.daemon.restart()
		s.crash()
		wantCode(t, "private attachment ended", s.stage(v), codes.FailedPrecondition)
		if s.kernel.formats != 0 || s.meta.starts != 0 || s.daemon.attaches != 1 {
			t.Fatalf("formats %d starts %d attaches %d", s.kernel.formats, s.meta.starts, s.daemon.attaches)
		}
		wantCode(t, "unstage keeps the record", s.unstage(v), codes.FailedPrecondition)
	})
}

// Starting entries wait (Unavailable), stopping entries and entries of another
// operation refuse (FailedPrecondition); none is adopted, probed or mounted.
func TestOwnedDaemonEntryStatesMapToCodes(t *testing.T) {
	// unstage is the code of the granted unbound intent's unstage under the same entry
	// state (79-U6b-I4): an absent or replaced entry is left alone and the intent retired;
	// a stopping one is detached conditionally; anything else keeps the record.
	for name, c := range map[string]struct {
		rewrite       func(operationStatus, error) (operationStatus, error)
		want, unstage codes.Code
	}{
		"starting": {func(st operationStatus, err error) (operationStatus, error) {
			return operationStatus{State: "starting", Epoch: st.Epoch}, err
		}, codes.Unavailable, codes.Unavailable},
		"stopping": {func(st operationStatus, err error) (operationStatus, error) {
			st.Identity.State = "stopping"
			return st, err
		}, codes.FailedPrecondition, codes.OK},
		"another operation": {func(operationStatus, error) (operationStatus, error) {
			return operationStatus{}, errStaleOperation
		}, codes.FailedPrecondition, codes.OK},
		"absent": {func(operationStatus, error) (operationStatus, error) {
			return operationStatus{State: "none"}, nil
		}, codes.Unavailable, codes.OK},
		"another epoch": {func(st operationStatus, err error) (operationStatus, error) {
			st.Epoch++
			return st, err
		}, codes.FailedPrecondition, codes.FailedPrecondition},
		"another incarnation": {func(st operationStatus, err error) (operationStatus, error) {
			st.Identity.FirstEpoch++
			return st, err
		}, codes.FailedPrecondition, codes.FailedPrecondition},
		"another boot": {func(st operationStatus, err error) (operationStatus, error) {
			st.Identity.BootUUID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
			return st, err
		}, codes.FailedPrecondition, codes.FailedPrecondition},
		"transport": {func(operationStatus, error) (operationStatus, error) {
			return operationStatus{}, errors.New("data plane: no answer: EOF")
		}, codes.Unavailable, codes.Unavailable},
		"changed while opened": {func() func(operationStatus, error) (operationStatus, error) {
			calls := 0
			return func(st operationStatus, err error) (operationStatus, error) {
				calls++
				if calls%2 == 0 && st.State == "bound" {
					st.Identity.Generation++ // V died and W replaced it between status and open
				}
				return st, err
			}
		}(), codes.Unavailable, codes.Unavailable},
		"malformed": {func(operationStatus, error) (operationStatus, error) {
			return operationStatus{}, deviceError{"/dev/sda", "not a canonical ublk device path"}
		}, codes.Internal, codes.Internal},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-b", true)
			s.sdp.rewrite = c.rewrite
			wantCode(t, name, s.stage(v), c.want)
			if s.p.count("ops.probe") != 0 || s.p.count("ops.pin") != 0 || s.p.count("ops.snapshot") != 0 {
				t.Fatalf("an unverified entry was opened or used: %v", s.p.events)
			}
			if rec, _ := s.owner(v.stage); rec.Phase != phaseReservedUnbound {
				t.Fatalf("unverified entry bound: %+v", rec)
			}
			wantCode(t, "unstage of "+name, s.unstage(v), c.unstage)
			_, kept := s.owner(v.stage)
			if detached := s.p.count("dp.detach") != 0; kept != (c.unstage != codes.OK) || detached != (name == "stopping") {
				t.Fatalf("unstage kept the record %v, detached %v: %v", kept, detached, s.p.events)
			}
			s.checkNoLeakedPins()
		})
	}
}

// --- (5) Error codes, validation before effects ---

// Every validation refusal precedes every seam call: no state, metadata, daemon or
// kernel call at all (S1).
func TestOwnedValidationRefusalsCallNoSeam(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	b := s.volume("pvc-b", true)
	other := s.volume("pvc-2", false)
	stage := func(id, path string, vc *csi.VolumeCapability) error {
		_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: id, StagingTargetPath: path, VolumeCapability: vc})
		return err
	}
	publish := func(id, stage, target string, vc *csi.VolumeCapability, ro bool) error {
		_, err := s.node.NodePublishVolume(s.ctx, &csi.NodePublishVolumeRequest{VolumeId: id, StagingTargetPath: stage, TargetPath: target, VolumeCapability: vc, Readonly: ro})
		return err
	}
	unpublish := func(id, target string) error {
		_, err := s.node.NodeUnpublishVolume(s.ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: id, TargetPath: target})
		return err
	}
	unstage := func(id, path string) error {
		_, err := s.node.NodeUnstageVolume(s.ctx, &csi.NodeUnstageVolumeRequest{VolumeId: id, StagingTargetPath: path})
		return err
	}
	withFlags := func(flags ...string) *csi.VolumeCapability {
		vc := mountCap("ext4")
		vc.GetMount().MountFlags = flags
		return vc
	}
	mode := func(vc *csi.VolumeCapability, m csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
		vc.AccessMode.Mode = m
		return vc
	}
	group := mountCap("ext4")
	group.GetMount().VolumeMountGroup = "1000"
	fs := v.capability()
	cases := map[string]error{
		"volume with a newline":       stage("pvc-1\n", v.stage, fs),
		"volume with a space":         stage("pvc 1", v.stage, fs),
		"empty volume":                stage("", v.stage, fs),
		"overlong volume":             stage(strings.Repeat("a", 129), v.stage, fs),
		"empty stage path":            stage(v.id, "", fs),
		"dot-dot stage path":          stage(v.id, filepath.Dir(v.stage)+"/../"+filepath.Base(filepath.Dir(v.stage))+"/globalmount", fs),
		"trailing slash":              stage(v.id, v.stage+"/", fs),
		"NUL in path":                 stage(v.id, v.stage+"\x00", fs),
		"another volume's stage":      stage(v.id, other.stage, fs),
		"publication path as stage":   stage(v.id, v.target, fs),
		"block on filesystem stage":   stage(v.id, v.stage, blockCap()),
		"filesystem on block stage":   stage(b.id, b.stage, fs),
		"nil capability":              stage(v.id, v.stage, nil),
		"xfs":                         stage(v.id, v.stage, mountCap("xfs")),
		"multi-node mode":             stage(v.id, v.stage, mode(mountCap("ext4"), csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)),
		"volume mount group":          stage(v.id, v.stage, group),
		"discard":                     stage(v.id, v.stage, withFlags("discard")),
		"comma flags":                 stage(v.id, v.stage, withFlags("ro,nosuid")),
		"ro and rw":                   stage(v.id, v.stage, withFlags("ro", "rw")),
		"two atime modes":             stage(v.id, v.stage, withFlags("noatime", "strictatime")),
		"rw under reader-only":        stage(v.id, v.stage, mode(withFlags("rw"), csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY)),
		"rw under readonly publish":   publish(v.id, v.stage, v.target, withFlags("rw"), true),
		"publish into a stage path":   publish(v.id, v.stage, v.stage, fs, false),
		"another volume's target":     publish(v.id, v.stage, other.target, fs, false),
		"another volume's staging":    publish(v.id, other.stage, v.target, fs, false),
		"block publish of fs target":  publish(v.id, v.stage, v.target, blockCap(), false),
		"empty target":                publish(v.id, v.stage, "", fs, false),
		"unpublish bad volume":        unpublish("pvc 1", v.target),
		"unpublish another's target":  unpublish(v.id, other.target),
		"unpublish stage path":        unpublish(v.id, v.stage),
		"unpublish relative":          unpublish(v.id, "mount"),
		"unstage bad volume":          unstage("-pvc", v.stage),
		"unstage publication path":    unstage(v.id, v.target),
		"unstage another's stage":     unstage(v.id, other.stage),
		"unstage noncanonical":        unstage(v.id, v.stage+"/."),
		"unstage block path for fs":   unstage(v.id, b.stage),
		"unpublish block target of v": unpublish(v.id, b.target),
	}
	for name, err := range cases {
		wantCode(t, name, err, codes.InvalidArgument)
	}
	if len(s.p.events) != 0 {
		t.Fatalf("validation refusals reached seams: %v", s.p.events)
	}
	// An unqualified session refuses all four RPCs before any seam too.
	s.session.profile.name = "kubernetes-v0"
	for name, err := range map[string]error{
		"stage":     s.stage(v),
		"publish":   s.publish(v),
		"unpublish": s.unpublish(v, v.target),
		"unstage":   s.unstage(v),
	} {
		wantCode(t, "unqualified "+name, err, codes.FailedPrecondition)
	}
	if len(s.p.events) != 0 {
		t.Fatalf("unqualified session reached seams: %v", s.p.events)
	}
}

// Path and inspection failures: traversal of a symlink or another mount and a
// non-directory component are InvalidArgument, other inspection failures Internal; a
// wrong leaf type is InvalidArgument (79-U6b-6).
func TestOwnedPathFailureCodes(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want codes.Code
	}{
		"symlink traversal":    {fmt.Errorf("open pinned child: %w", syscall.ELOOP), codes.InvalidArgument},
		"mount traversal":      {fmt.Errorf("open pinned child: %w", syscall.EXDEV), codes.InvalidArgument},
		"non-directory":        {fmt.Errorf("open pinned child: %w", syscall.ENOTDIR), codes.InvalidArgument},
		"io error":             {fmt.Errorf("read mountinfo: %w", syscall.EIO), codes.Internal},
		"stacked mount":        {errors.New("stacked mounts at inspection target"), codes.Internal},
		"unreadable mountinfo": {errors.New("mountinfo target is inaccessible"), codes.Internal},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-b", true)
			s.p.errs["ops.inspect"] = c.err
			m := s.mark()
			wantCode(t, "unpublish of an unowned path", s.unpublish(v, v.target), c.want)
			wantCode(t, "unstage of an unowned path", s.unstage(v), c.want)
			if muts := s.mutations(m); len(muts) != 0 {
				t.Fatalf("path failure had effects: %v", muts)
			}
			wantCode(t, "stage", s.stage(v), c.want)
			if s.p.count("ops.pin") != 0 {
				t.Fatal("pinned a leaf after a failed inspection")
			}
			delete(s.p.errs, "ops.inspect")
			s.p.errs["ops.pin"] = c.err
			wantCode(t, "stage with a failing pin", s.stage(v), c.want)
			delete(s.p.errs, "ops.pin")
			wantCode(t, "stage recovers", s.stage(v), codes.OK)
		})
	}
	t.Run("wrong leaf types", func(t *testing.T) {
		s := newSeamHarness(t)
		b := s.volume("pvc-b", true)
		wantCode(t, "block stage", s.stage(b), codes.OK)
		if err := os.MkdirAll(b.target, 0o750); err != nil {
			t.Fatal(err)
		}
		// A new target's leaf type is refused before any write (79-U6b-R1-A2).
		m := s.mark()
		wantCode(t, "block publication on a directory", s.publish(b), codes.InvalidArgument)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("wrong target leaf type refused only after effects: %v", muts)
		}
		v := s.volume("pvc-1", false)
		if err := os.MkdirAll(filepath.Dir(v.stage), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v.stage, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		wantCode(t, "filesystem stage on a file", s.stage(v), codes.InvalidArgument)
		if s.kernel.formats != 0 || s.kernel.mountCalls != 0 || s.meta.starts != 0 {
			t.Fatal("formatted or mounted at a file")
		}
		f := s.volume("pvc-f", false)
		wantCode(t, "filesystem stage", s.stage(f), codes.OK)
		if err := os.MkdirAll(filepath.Dir(f.target), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m = s.mark()
		wantCode(t, "filesystem publication on a file", s.publish(f), codes.InvalidArgument)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("wrong target leaf type refused only after effects: %v", muts)
		}
	})
}

// Metadata statuses pass through, except Unimplemented, which is a coordinated-upgrade
// FailedPrecondition; a transport failure is Unavailable. A failed read-only preflight
// leaves no intent (79-U6b-6).
func TestOwnedMetadataFailureCodes(t *testing.T) {
	for name, c := range map[string]struct {
		event string
		err   error
		want  codes.Code
	}{
		"get unimplemented":     {"meta.get", status.Error(codes.Unimplemented, "old"), codes.FailedPrecondition},
		"get not found":         {"meta.get", status.Error(codes.NotFound, "gone"), codes.NotFound},
		"get denied":            {"meta.get", status.Error(codes.PermissionDenied, "no"), codes.PermissionDenied},
		"get transport":         {"meta.get", errors.New("connection reset"), codes.Unavailable},
		"attach unimplemented":  {"meta.attach", status.Error(codes.Unimplemented, "old"), codes.FailedPrecondition},
		"attach precondition":   {"meta.attach", status.Error(codes.FailedPrecondition, "not target"), codes.FailedPrecondition},
		"reserve unimplemented": {"meta.reserve", status.Error(codes.Unimplemented, "old"), codes.FailedPrecondition},
		"reserve aborted":       {"meta.reserve", status.Error(codes.Aborted, "cas"), codes.Aborted},
		"challenge":             {"dp.challenge", errors.New("data plane: no answer"), codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			block := c.event == "meta.attach"
			v := s.volume("pvc-x", block)
			s.p.errs[c.event] = c.err
			wantCode(t, name, s.stage(v), c.want)
			if s.p.count("dp.attach") != 0 || s.p.count("dp.attach-init") != 0 {
				t.Fatal("daemon attach after a metadata failure")
			}
			if c.event == "meta.get" || c.event == "dp.challenge" {
				if _, found := s.owner(v.stage); found {
					t.Fatal("intent persisted after a failed preflight")
				}
			}
		})
	}
	t.Run("not this node's volume", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		if _, err := s.ctrl.ControllerUnpublishVolume(s.ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: v.id, NodeId: "a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.id, NodeId: "b", VolumeCapability: blockCap()}); err != nil {
			t.Fatal(err)
		}
		m := s.mark()
		wantCode(t, "stage of another node's volume", s.stage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("effects: %v", muts)
		}
	})
}

// --- (6) Effective readonly (S5) ---

// Block and filesystem x every supported mode x Readonly x {none, ro, rw}: rw under
// effective readonly is InvalidArgument; otherwise the primitive receives exactly
// request OR reader-only OR ro, and raw-block effective readonly binds its own
// read-only device (readonly raw block, R13).
func TestOwnedEffectiveReadonlyMatrix(t *testing.T) {
	modes := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
	}
	for _, block := range []bool{false, true} {
		for _, mode := range modes {
			t.Run(fmt.Sprintf("block=%v/%v", block, mode), func(t *testing.T) {
				s := newSeamHarness(t)
				capOf := func(flags ...string) *csi.VolumeCapability {
					vc := mountCap("ext4")
					if block {
						vc = blockCap()
					} else {
						vc.GetMount().MountFlags = flags
					}
					vc.AccessMode.Mode = mode
					return vc
				}
				id := "pvc-m"
				if _, err := s.ctrl.CreateVolume(s.ctx, &csi.CreateVolumeRequest{Name: id, VolumeCapabilities: []*csi.VolumeCapability{capOf()}}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "a", VolumeCapability: capOf()}); err != nil {
					t.Fatal(err)
				}
				v := s.mapVolume(id, block, "pod-0")
				reader := mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
				_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: id, StagingTargetPath: v.stage, VolumeCapability: capOf()})
				wantCode(t, "stage", err, codes.OK)
				if !block && (len(s.sops.readonly) != 1 || s.sops.readonly[0] != reader) {
					t.Fatalf("stage mount readonly %v, want %v", s.sops.readonly, reader)
				}
				flagSets := [][]string{nil, {"ro"}, {"rw"}}
				if block {
					flagSets = [][]string{nil}
				}
				pod := 0
				for _, readonly := range []bool{false, true} {
					for _, flags := range flagSets {
						pod++
						target := s.target(id, fmt.Sprintf("pod-%d", pod), block)
						effective := readonly || reader || slices.Contains(flags, "ro")
						s.sops.readonly = nil
						m := s.mark()
						err := s.publishAt(v, target, capOf(flags...), readonly)
						what := fmt.Sprintf("publish readonly=%v flags=%v", readonly, flags)
						switch {
						case slices.Contains(flags, "rw") && effective:
							wantCode(t, what, err, codes.InvalidArgument)
						default:
							wantCode(t, what, err, codes.OK)
							if len(s.sops.readonly) != 1 || s.sops.readonly[0] != effective {
								t.Fatalf("%s: primitive readonly %v, want %v", what, s.sops.readonly, effective)
							}
							rec, _ := s.owner(target)
							if rec.Readonly != effective || slices.Contains(rec.MountOptions, "ro") != effective {
								t.Fatalf("%s: record readonly %v options %v", what, rec.Readonly, rec.MountOptions)
							}
							if ro := block && effective; (rec.ReadonlyDevice != nil) != ro || ro && (rec.ReadonlyDevice.State != readonlyCreated ||
								s.kernel.mounts[target].Stat.Rdev.String() != rec.ReadonlyDevice.Rdev) {
								t.Fatalf("%s: readonly device %+v bound %v", what, rec.ReadonlyDevice, s.kernel.mounts[target].Stat.Rdev)
							}
							wantCode(t, what+" retry", s.publishAt(v, target, capOf(flags...), readonly), codes.OK)
							flipped := !readonly || reader || slices.Contains(flags, "ro")
							switch {
							case flipped == effective:
								wantCode(t, what+" same effective readonly", s.publishAt(v, target, capOf(flags...), !readonly), codes.OK)
							case slices.Contains(flags, "rw") && flipped:
								wantCode(t, what+" rw under readonly", s.publishAt(v, target, capOf(flags...), !readonly), codes.InvalidArgument)
							default:
								wantCode(t, what+" flipped readonly", s.publishAt(v, target, capOf(flags...), !readonly), codes.AlreadyExists)
							}
							wantCode(t, "unpublish", s.unpublish(v, target), codes.OK)
							continue
						}
						if len(s.since(m)) != 0 {
							t.Fatalf("%s: refusal reached seams: %v", what, s.since(m))
						}
					}
				}
			})
		}
	}
}

// --- (8) The publication table (79-U6a-3 wired into NodePublish) ---

func TestOwnedPublicationTable(t *testing.T) {
	t.Run("multi-writer admits several publications", func(t *testing.T) {
		s := newSeamHarness(t)
		vc := mountCap("ext4")
		vc.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
		if _, err := s.ctrl.CreateVolume(s.ctx, &csi.CreateVolumeRequest{Name: "pvc-7", VolumeCapabilities: []*csi.VolumeCapability{vc}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "pvc-7", NodeId: "a", VolumeCapability: vc}); err != nil {
			t.Fatal(err)
		}
		v := s.mapVolume("pvc-7", false, "pod-1")
		_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: vc})
		wantCode(t, "stage", err, codes.OK)
		targets := []string{v.target, s.target(v.id, "pod-2", false), s.target(v.id, "pod-3", false)}
		for i, target := range targets {
			wantCode(t, "publish", s.publishAt(v, target, vc, i == 2), codes.OK)
		}
		// Another mode on a new path is refused by the table.
		single := mountCap("ext4")
		wantCode(t, "single writer beside multi-writers", s.publishAt(v, s.target(v.id, "pod-4", false), single, false), codes.FailedPrecondition)
		wantCode(t, "unstage while published", s.unstage(v), codes.FailedPrecondition)
		for _, target := range targets {
			wantCode(t, "unpublish", s.unpublish(v, target), codes.OK)
		}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if len(s.kernel.mounts) != 0 || len(s.daemon.entries) != 0 {
			t.Fatalf("mounts %v entries %v", s.kernel.mounts, s.daemon.entries)
		}
	})
	t.Run("single node modes", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false, "pod-1")
		wantCode(t, "stage", s.stage(v), codes.OK)
		// A first publication whose mode differs from the stage's is refused.
		multi := mountCap("ext4")
		multi.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
		m := s.mark()
		wantCode(t, "mode differs from the stage's", s.publishAt(v, v.target, multi, false), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("refused publication had effects: %v", muts)
		}
		wantCode(t, "publish", s.publish(v), codes.OK)
		// The same path with other flags is the caller's AlreadyExists, without remounting.
		flags := mountCap("ext4")
		flags.GetMount().MountFlags = []string{"noatime"}
		binds := s.kernel.binds
		wantCode(t, "same target, other flags", s.publishAt(v, v.target, flags, false), codes.AlreadyExists)
		reader := mountCap("ext4")
		reader.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
		wantCode(t, "same target, other mode", s.publishAt(v, v.target, reader, false), codes.AlreadyExists)
		// A readonly second publication of a single-writer volume is still a second one.
		wantCode(t, "second publication", s.publishAt(v, s.target(v.id, "pod-2", false), v.capability(), true), codes.FailedPrecondition)
		if s.kernel.binds != binds {
			t.Fatal("refused publications remounted")
		}
		// A removing publication still counts against single-writer ownership.
		s.kernel.busy = true
		wantCode(t, "busy unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		s.kernel.busy = false
		wantCode(t, "second publication beside a removing one", s.publishAt(v, s.target(v.id, "pod-3", false), v.capability(), false), codes.FailedPrecondition)
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "second target after the first is gone", s.publishAt(v, s.target(v.id, "pod-2", false), v.capability(), false), codes.OK)
	})
	t.Run("publish needs an owned ready stage", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		m := s.mark()
		wantCode(t, "no stage", s.publish(v), codes.FailedPrecondition)
		if got := s.since(m); len(s.mutations(m)) != 0 || slices.ContainsFunc(got, func(e string) bool { return !strings.HasPrefix(e, "state.") }) {
			t.Fatalf("publish without a stage reached %v", got)
		}
		// An unfinished initialization stage is not publishable.
		s.meta.loseStart = true
		wantCode(t, "uncertain initialization", s.stage(v), codes.Unavailable)
		m = s.mark()
		wantCode(t, "publish on an initialization record", s.publish(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("effects: %v", muts)
		}
	})
}

// --- (7) Unpublish and unstage ---

// Unstage conditionally detaches with the record's complete lifetime, only after an
// all-clear device-use snapshot; an absent entry or a replacement installed before the
// daemon handles the request is success and untouched (S7, 79-U6b-13).
func TestOwnedUnstageConditionalDetach(t *testing.T) {
	t.Run("exact tuple", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		rec, _ := s.owner(v.stage)
		want, _ := recordedIdentity(rec)
		s.sdp.detached = nil
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if len(s.sdp.detached) != 1 || !sameLifetime(s.sdp.detached[0], want) || s.sdp.detached[0].Device != want.Device {
			t.Fatalf("detached %+v, want %+v", s.sdp.detached, want)
		}
		// Unmount before detach, detach before retiring the record.
		got := s.mutations(m)
		u, d, r := slices.Index(got, "ops.unmount"), slices.Index(got, "dp.detach"), slices.Index(got, "state.retire")
		if u < 0 || d < u || r < d {
			t.Fatalf("unstage order %v", got)
		}
	})
	t.Run("replacement before dispatch", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		wantCode(t, "stage", s.stage(v), codes.OK)
		var w DeviceIdentity
		s.p.hooks["dp.detach"] = func() {
			// V dies, W is attached at the same volume by another operation.
			e := s.daemon.entries[v.id]
			w = e.id
			w.Generation, w.Diskseq, w.Device, w.Rdev = 77, 77, "/dev/ublkb77", deviceNumber{259, 77}
			s.daemon.entries[v.id] = &fakeEntry{operation: testOperation2, purpose: purposeNormal, epoch: e.epoch + 1, id: w}
		}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if e := s.daemon.entries[v.id]; e == nil || e.id != w || s.daemon.detaches != 0 {
			t.Fatalf("replacement W was touched: %+v detaches %d", e, s.daemon.detaches)
		}
		if _, found := s.owner(v.stage); found {
			t.Fatal("record kept after its lifetime ended")
		}
	})
	t.Run("absent entry", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.daemon.restart()
		s.crash()
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if s.p.count("dp.detach") != 0 {
			t.Fatal("detached with no entry")
		}
	})
	t.Run("unrecorded use of the device", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		wantCode(t, "stage", s.stage(v), codes.OK)
		rec, _ := s.owner(v.stage)
		id, _ := recordedIdentity(rec)
		// A bind of the device that no record explains, elsewhere under the root.
		stray := filepath.Join(s.root, "stray")
		s.kernel.mounts[stray] = mountEvidence{Entry: MountEntry{ID: 9, ParentID: testRootMount, Device: deviceNumber{0, 5}, Root: "/ublkb1", FSType: "devtmpfs"},
			Stat: MountStat{MountID: 9, Device: deviceNumber{0, 5}, Rdev: id.Rdev, Mode: os.ModeDevice | 0o600}}
		wantCode(t, "unstage with a dependent use", s.unstage(v), codes.FailedPrecondition)
		if s.p.count("dp.detach") != 0 || s.daemon.entries[v.id] == nil {
			t.Fatal("detached a device in use")
		}
		if _, found := s.owner(v.stage); !found {
			t.Fatal("record dropped while the device is in use")
		}
		delete(s.kernel.mounts, stray)
		wantCode(t, "retry", s.unstage(v), codes.OK)
	})
	t.Run("busy stage unmount", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.kernel.busy = true
		m := s.mark()
		wantCode(t, "busy", s.unstage(v), codes.FailedPrecondition)
		rec, _ := s.owner(v.stage)
		if rec.Phase != phaseRemoving || rec.MountID == 0 || slices.Contains(s.since(m), "dp.detach") || s.kernel.mounts[v.stage].Entry.ID == 0 {
			t.Fatalf("busy unstage: record %+v events %v", rec, s.since(m))
		}
		wantCode(t, "stage while removing", s.stage(v), codes.FailedPrecondition)
		wantCode(t, "publish while removing", s.publish(v), codes.FailedPrecondition)
		s.kernel.busy = false
		wantCode(t, "retry", s.unstage(v), codes.OK)
		if len(s.daemon.entries) != 0 || len(s.kernel.mounts) != 0 {
			t.Fatal("unstage did not complete")
		}
	})
	t.Run("lost detach reply after unmount", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		m := s.mark()
		s.arm(seamFault{event: "dp.detach", nth: 1, after: true})
		wantCode(t, "lost detach reply", s.unstage(v), codes.Unavailable)
		s.crash()
		wantCode(t, "retry", s.unstage(v), codes.OK)
		detaches, unmounts := 0, 0
		for _, e := range s.since(m) {
			switch strings.TrimSuffix(e, "!") {
			case "dp.detach":
				detaches++
			case "ops.unmount":
				unmounts++
			}
		}
		if detaches != 1 || unmounts != 1 || len(s.daemon.entries) != 0 {
			t.Fatalf("detaches %d unmounts %d entries %v", detaches, unmounts, s.daemon.entries)
		}
	})
}

// A granted, attached but never bound operation (the tuple's fsync failed) binds on a
// stage retry without a second attach. (Its unstage: TestOwnedUnboundRecordsAreCleanedUp.)
func TestOwnedTupleFsyncFailure(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-b", true)
	s.arm(seamFault{event: "state.replace:bound", nth: 1})
	wantCode(t, "tuple fsync failure", s.stage(v), codes.Internal)
	if s.p.count("ops.probe") != 0 || s.p.count("ops.pin") != 0 {
		t.Fatal("effects before the bound tuple was durable")
	}
	rec, _ := s.owner(v.stage)
	if rec.Phase != phaseReservedUnbound || rec.AuthorityEpoch == 0 || s.daemon.entries[v.id] == nil {
		t.Fatalf("record %+v", rec)
	}
	s.crash()
	wantCode(t, "stage", s.stage(v), codes.OK)
	if s.daemon.attaches != 1 {
		t.Fatalf("attaches %d", s.daemon.attaches)
	}
}

// After a crash between the witnessed unlink and the record's retirement, a leaf of
// identical type recreated at the path is preserved: no second unlink (S6).
func TestOwnedUnlinkCrashPreservesRecreatedLeaf(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-1", false)
			wantCode(t, "stage", s.stage(v), codes.OK)
			wantCode(t, "publish", s.publish(v), codes.OK)
			s.arm(seamFault{event: "state.retire", nth: 1})
			wantCode(t, "crash after unlink", s.unpublish(v, v.target), codes.Internal)
			if _, err := os.Lstat(v.target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("leaf not unlinked before the crash: %v", err)
			}
			if err := os.Mkdir(v.target, 0o750); err != nil {
				t.Fatal(err)
			}
			if restart {
				s.crash()
			}
			unlinks := s.p.count("state.unlink")
			wantCode(t, "retry", s.unpublish(v, v.target), codes.OK)
			if _, err := os.Stat(v.target); err != nil {
				t.Fatal("the recreated leaf was removed")
			}
			if s.p.count("state.unlink") != unlinks {
				t.Fatal("a second unlink was attempted")
			}
			if _, found := s.owner(v.target); found {
				t.Fatal("record not retired")
			}
		})
	}
}

// A verified publication whose ready record cannot be persisted is rolled back at once;
// if that rollback fails, the mount is unrecorded and all four RPCs refuse it without
// adopting or removing it (79-U6b-7).
func TestOwnedPublicationReadyFsyncFailure(t *testing.T) {
	t.Run("rolled back", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.arm(seamFault{event: "state.replace:ready", nth: 1})
		wantCode(t, "ready fsync failure", s.publish(v), codes.Internal)
		if _, ok := s.kernel.mounts[v.target]; ok {
			t.Fatal("unrecorded mount not rolled back")
		}
		wantCode(t, "retry", s.publish(v), codes.OK)
	})
	t.Run("rollback failed", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.arm(seamFault{event: "state.replace:ready", nth: 1})
		s.kernel.busy = true
		wantCode(t, "ready fsync failure", s.publish(v), codes.Internal)
		s.kernel.busy = false
		s.crash()
		ev := s.kernel.mounts[v.target]
		m := s.mark()
		wantCode(t, "publish retry", s.publish(v), codes.FailedPrecondition)
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		if !sameMountEntry(s.kernel.mounts[v.target].Entry, ev.Entry) || s.p.count("ops.bind") != 1 {
			t.Fatal("the unrecorded publication was adopted, replaced or removed")
		}
		for _, e := range s.since(m) {
			if e == "ops.unmount" || e == "ops.bind" || e == "dp.detach" {
				t.Fatalf("effect on an unrecorded mount: %v", s.since(m))
			}
		}
	})
}

// --- (4) Previous boots and other mount namespaces ---

func (s *seamHarness) reboot() {
	const newBoot = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	s.daemon.restart()
	s.session.bootstrap.bootID = newBoot
	s.daemon.boot = newBoot
	s.crash()
	s.store.bootID = newBoot
}

// A previous boot's record cannot own a live object: with a mount at its path every
// RPC refuses without mutation; an unfinished initialization record stays (79-U6b-5,
// 79-U6b-9); unmounted records are retired by their own RPCs, leaving created leaves.
func TestOwnedPreviousBootRecords(t *testing.T) {
	t.Run("live mount at the path", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.reboot() // the stage mount stays in this simulated kernel
		if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.id, NodeId: "a", VolumeCapability: mountCap("")}); err != nil {
			t.Fatal(err)
		}
		m := s.mark()
		wantCode(t, "stage", s.stage(v), codes.FailedPrecondition)
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("previous-boot record mutated with a live mount: %v", muts)
		}
		if _, found := s.owner(v.stage); !found {
			t.Fatal("record dropped")
		}
	})
	t.Run("unfinished initialization", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.meta.loseStart = true
		wantCode(t, "lost Start reply", s.stage(v), codes.Unavailable)
		s.reboot()
		wantCode(t, "stage", s.stage(v), codes.FailedPrecondition)
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		if _, found := s.owner(v.stage); !found || s.kernel.formats != 0 {
			t.Fatal("unfinished initialization record dropped or formatted")
		}
	})
	t.Run("own RPCs retire unmounted records", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
		s.kernel.mounts = map[string]mountEvidence{}
		s.reboot()
		m := s.mark()
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if slices.Contains(s.since(m), "dp.detach") || slices.Contains(s.since(m), "dp.status") {
			t.Fatal("detached for a previous boot's record")
		}
		for _, p := range []string{v.target, v.stage} {
			if _, found := s.owner(p); found {
				t.Fatalf("%s not retired", p)
			}
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("created leaf %s without a witness was removed", p)
			}
		}
	})
}

// Mount evidence from another mount namespace of this boot is relocated only after the
// device lifetime passed the triple check and every recorded field matches; the new
// mount ID and namespace are persisted. Otherwise FailedPrecondition, no unmount
// (79-U6b-10).
func TestOwnedMountNamespaceRestart(t *testing.T) {
	newNS := mountNamespace{Device: 4, Inode: 4026532999}
	setup := func(t *testing.T) (*seamHarness, testVolume) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
		// The plugin restarts in a new mount namespace: mount IDs change.
		for p, ev := range s.kernel.mounts {
			ev.Entry.ID += 1000
			ev.Stat.MountID += 1000
			s.kernel.mounts[p] = ev
		}
		s.session.bootstrap.namespace, s.session.profile.namespace = newNS, newNS
		s.crash()
		s.store.namespace = newNS
		return s, v
	}
	t.Run("relocated", func(t *testing.T) {
		s, v := setup(t)
		m := s.mark()
		wantCode(t, "stage retry", s.stage(v), codes.OK)
		wantCode(t, "publish retry", s.publish(v), codes.OK)
		for _, p := range []string{v.stage, v.target} {
			rec, _ := s.owner(p)
			if rec.MountNamespace != newNS || rec.MountID != s.kernel.mounts[p].Entry.ID {
				t.Fatalf("%s not relocated: %+v", p, rec)
			}
		}
		if slices.Contains(s.since(m), "ops.mount") || slices.Contains(s.since(m), "ops.bind") || slices.Contains(s.since(m), "ops.unmount") {
			t.Fatalf("remounted on relocation: %v", s.since(m))
		}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
	})
	t.Run("evidence differs", func(t *testing.T) {
		s, v := setup(t)
		ev := s.kernel.mounts[v.target]
		ev.Entry.Options = append(slices.Clone(ev.Entry.Options), "noexec")
		s.kernel.mounts[v.target] = ev
		before, _ := s.owner(v.target)
		wantCode(t, "publish retry", s.publish(v), codes.FailedPrecondition)
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		if after, _ := s.owner(v.target); after.MountNamespace != before.MountNamespace || s.p.count("ops.unmount") != 0 {
			t.Fatal("mismatched evidence relocated or unmounted")
		}
	})
	t.Run("lifetime ended", func(t *testing.T) {
		s, v := setup(t)
		s.daemon.entries = map[string]*fakeEntry{}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		if s.p.count("ops.unmount") != 0 {
			t.Fatal("unmounted without a verified lifetime")
		}
	})
	// Nothing mounted needs no relocation: the absent mount is a completed unmount,
	// whatever the lifetime (79-U6b-R1-B5).
	t.Run("lifetime ended, nothing mounted", func(t *testing.T) {
		s, v := setup(t)
		s.daemon.entries = map[string]*fakeEntry{}
		s.kernel.mounts = map[string]mountEvidence{}
		m := s.mark()
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		for _, p := range []string{v.target, v.stage} {
			if _, found := s.owner(p); found {
				t.Fatalf("%s not retired", p)
			}
		}
		if got := s.since(m); slices.Contains(got, "ops.unmount") || slices.Contains(got, "dp.detach") {
			t.Fatalf("effects without a mount or an entry: %v", got)
		}
	})
	// A publication whose mount this namespace cannot see, under a live lifetime, may own
	// a mount in its own namespace: it blocks unstage, counts against a new publication
	// and is not retired by its own retry or its unpublish (79-U6b-R2-1, 79-U6b-R3-1).
	t.Run("publication invisible here, lifetime live", func(t *testing.T) {
		s, v := setup(t)
		delete(s.kernel.mounts, v.target)
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		second := s.target(v.id, "pod-2", false)
		wantCode(t, "second single-writer publication", s.publishAt(v, second, v.capability(), false), codes.FailedPrecondition)
		wantCode(t, "publish retry", s.publish(v), codes.FailedPrecondition)
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
		wantCode(t, "unstage after unpublish", s.unstage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("hidden publication's dependants mutated: %v", muts)
		}
		if _, found := s.owner(v.target); !found {
			t.Fatal("publication retired on invisibility alone")
		}
		if _, ok := s.kernel.mounts[v.stage]; !ok {
			t.Fatal("stage unmounted under a hidden publication")
		}
		s.checkNoLeakedPins()
	})
	// A stage whose mount this namespace cannot see, under a live lifetime, is neither
	// retired nor detached by unstage or its own retry (79-U6b-R3-1).
	t.Run("stage invisible here, lifetime live", func(t *testing.T) {
		s, v := setup(t)
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		delete(s.kernel.mounts, v.stage)
		before, _ := s.owner(v.stage)
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		wantCode(t, "stage retry", s.stage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("hidden stage mutated: %v", muts)
		}
		if after, found := s.owner(v.stage); !found || after.Phase != before.Phase || after.MountID != before.MountID {
			t.Fatalf("stage record %+v changed or retired on invisibility alone", after)
		}
		s.checkNoLeakedPins()
	})
	// Its lifetime shown ended and nothing mounted here, it owns nothing: unstage retires
	// it (79-U6b-R1-B5).
	t.Run("publication invisible here, lifetime ended", func(t *testing.T) {
		s, v := setup(t)
		s.daemon.entries = map[string]*fakeEntry{}
		s.kernel.mounts = map[string]mountEvidence{}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		for _, p := range []string{v.target, v.stage} {
			if _, found := s.owner(p); found {
				t.Fatalf("%s not retired", p)
			}
		}
	})
}

// --- (9) The activation gate ---

// 79-U7b-1: the qualified lifecycle is the only node lifecycle. NewNode's newNode is the
// only production code that constructs Node.lifecycle, and it always does; the command
// builds its Node only through csi.NewNode. No legacy path is left: the Node's data plane
// has no name-only attach, detach or status, the controller has no authority switch, and a
// Node without a lifecycle refuses all four volume RPCs before any effect.
func TestNodeLifecycleOnlyFromQualifiedStartup(t *testing.T) {
	f, ok := reflect.TypeOf(Node{}).FieldByName("lifecycle")
	if !ok || f.IsExported() || f.Type != reflect.TypeOf((*nodeLifecycle)(nil)) {
		t.Fatalf("lifecycle field %+v", f)
	}
	var exported []string
	for i := 0; i < reflect.TypeOf(Node{}).NumField(); i++ {
		if g := reflect.TypeOf(Node{}).Field(i); g.IsExported() && !g.Anonymous {
			exported = append(exported, g.Name)
		}
	}
	if !slices.Equal(exported, []string{"NodeID", "Dataplane"}) {
		t.Fatalf("Node's exported fields %v reach another lifecycle", exported)
	}
	var methods []string
	for i := 0; i < reflect.TypeOf((*Dataplane)(nil)).Elem().NumMethod(); i++ {
		methods = append(methods, reflect.TypeOf((*Dataplane)(nil)).Elem().Method(i).Name)
	}
	if !slices.Equal(methods, []string{"Delete", "List"}) {
		t.Fatalf("Node's data plane has %v", methods)
	}
	for _, name := range []string{"Attach", "Detach", "Status", "DeviceInfo"} {
		if _, ok := reflect.TypeOf(ControlSocket{}).MethodByName(name); ok {
			t.Fatalf("control socket client keeps the name-only %s", name)
		}
	}
	if n := reflect.TypeOf(Controller{}).NumField(); n != 2 {
		t.Fatalf("Controller has %d fields: an authority switch is back", n)
	}

	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	constructions := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.KeyValueExpr:
					if id, ok := n.Key.(*ast.Ident); ok && id.Name == "lifecycle" {
						if fn == nil || fn.Name.Name != "newNode" {
							t.Errorf("%s: Node.lifecycle constructed outside newNode", fset.Position(n.Pos()))
						}
						if lit, ok := n.Value.(*ast.UnaryExpr); !ok || lit.Op != token.AND {
							t.Errorf("%s: newNode's lifecycle is not a new nodeLifecycle", fset.Position(n.Pos()))
						}
						constructions++
					}
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "lifecycle" {
							t.Errorf("%s: production code sets Node.lifecycle", fset.Position(n.Pos()))
						}
					}
				}
				return true
			})
		}
	}
	if constructions != 1 {
		t.Fatalf("newNode constructs the lifecycle %d times", constructions)
	}
	main, err := parser.ParseFile(fset, "../cmd/flaminio-csi/main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	newNodes := 0
	ast.Inspect(main, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Node" {
				t.Errorf("%s: the command builds a csi.Node without NewNode", fset.Position(n.Pos()))
			}
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok && id.Name == "csi" && n.Sel.Name == "NewNode" {
				newNodes++
			}
		}
		return true
	})
	if newNodes != 1 {
		t.Fatalf("the command calls csi.NewNode %d times", newNodes)
	}

	if _, err := NewNode(context.Background(), NodeConfig{NodeID: "a"}); err == nil {
		t.Fatal("NewNode started without the metadata service or the Kubernetes API")
	}
	n := &Node{NodeID: "a", Dataplane: &legacyTripwire{t: t}}
	ctx := context.Background()
	_, err = n.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: "/s", VolumeCapability: mountCap("")})
	wantCode(t, "stage", err, codes.FailedPrecondition)
	_, err = n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: "/s", TargetPath: "/t", VolumeCapability: mountCap("")})
	wantCode(t, "publish", err, codes.FailedPrecondition)
	_, err = n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "v", TargetPath: "/t"})
	wantCode(t, "unpublish", err, codes.FailedPrecondition)
	_, err = n.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: "v", StagingTargetPath: "/s"})
	wantCode(t, "unstage", err, codes.FailedPrecondition)
}

// 79-U7b-2 and 79-U7b-1, structurally (independent U7b tests): no production code of this
// package or the command builds a CreateVolumeRequest without an explicit create profile or
// an AttachRequest that is not the node's operation-bound OnlyIfTarget attach; the
// Controller reaches the metadata service only through GetVolume, CreateVolume,
// CheckCreateVolume, DeleteVolume, ExpandVolume, PrepareVolumeUse and UnholdVolume; and no production code sends the
// daemon's name-only attach, detach or device-info line. The wire tests check the requests
// the existing paths send; this catches a new path that bypasses them. By design it
// matches the literal `Meta` selector (c.Meta.X) and exact counts: an alias of the client or
// a second call site fails the scan, to be reviewed and the test updated, never passed.
func TestNoUnprofiledCreateOrNameOnlyAttachInProduction(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, "../cmd/flaminio-csi/main.go")
	allowed := map[string]bool{"GetVolume": true, "GetVolumePastOlder": true, "UnholdVolume": true, "CreateVolume": true, "CheckCreateVolume": true, "DeleteVolume": true, "ExpandVolume": true, "PrepareVolumeUse": true}
	fset := token.NewFileSet()
	creates, attaches, prepares := 0, 0, 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			controller := false
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && len(fn.Recv.List) == 1 {
				if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
					id, ok := star.X.(*ast.Ident)
					controller = ok && id.Name == "Controller"
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					sel, ok := n.Type.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					pkg, ok := sel.X.(*ast.Ident)
					if !ok || pkg.Name != "metav1" {
						return true
					}
					keys := map[string]ast.Expr{}
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok {
								keys[id.Name] = kv.Value
							}
						}
					}
					at := fset.Position(n.Pos())
					switch sel.Sel.Name {
					case "CreateVolumeRequest":
						creates++
						v, ok := keys["UseProfile"]
						if !ok {
							t.Errorf("%s: CreateVolumeRequest without a create profile", at)
						} else if s, ok := v.(*ast.SelectorExpr); ok && strings.HasSuffix(s.Sel.Name, "UNKNOWN") {
							t.Errorf("%s: CreateVolumeRequest with the Unknown create profile", at)
						}
					case "AttachRequest":
						attaches++
						if v, ok := keys["OnlyIfTarget"].(*ast.Ident); !ok || v.Name != "true" {
							t.Errorf("%s: AttachRequest that is not OnlyIfTarget", at)
						}
						for _, k := range []string{"UseProfile", "TargetNonce"} {
							if _, ok := keys[k]; !ok {
								t.Errorf("%s: AttachRequest without %s", at, k)
							}
						}
						if _, ok := keys["UnlessTarget"]; ok {
							t.Errorf("%s: AttachRequest with UnlessTarget", at)
						}
					}
				case *ast.CallExpr:
					call, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || !controller {
						return true
					}
					if recv, ok := call.X.(*ast.SelectorExpr); ok && recv.Sel.Name == "Meta" {
						if !allowed[call.Sel.Name] {
							t.Errorf("%s: the controller calls Meta.%s", fset.Position(n.Pos()), call.Sel.Name)
						}
						if call.Sel.Name == "PrepareVolumeUse" {
							prepares++
						}
					}
				case *ast.BasicLit:
					if n.Kind != token.STRING {
						return true
					}
					s := strings.Trim(n.Value, "`\"")
					// A command word alone, followed by a space for a concatenated operand, or
					// by a format verb; prose such as "detach the ..." is an error message.
					for _, line := range []string{"attach", "detach", "device-info"} {
						if s == line || s == line+" " || strings.HasPrefix(s, line+" %") {
							t.Errorf("%s: production code sends the name-only %q line", fset.Position(n.Pos()), s)
						}
					}
				}
				return true
			})
		}
	}
	// The scan must see what it guards: the controller's one create request, the node's
	// one operation-bound attach and the controller's one PrepareVolumeUse.
	if creates != 1 || attaches != 1 || prepares != 1 {
		t.Fatalf("scan found %d CreateVolumeRequest, %d AttachRequest, %d PrepareVolumeUse", creates, attaches, prepares)
	}
}

// 79-U7b-1 (independent U7b tests): NewNode refuses without either the metadata client or
// the Kubernetes API, and a startup refused at the path bootstrap reaches neither the API
// nor the state directory: no inventory read, no API call, no state created.
func TestNewNodeRefusesBeforeAnyEffect(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	state := filepath.Join(root, "plugins/csi.flaminio.io/node-state")
	cfg := NodeConfig{NodeID: "a", KubeletRoot: root, NodeStateDir: state, KubeletProfile: kubeletProfile135,
		KubeletInventory: filepath.Join(root, "inventory.json")}
	for name, c := range map[string]NodeConfig{
		"no metadata client": func() NodeConfig { c := cfg; c.Kube = &failover.APIClient{}; return c }(),
		"no Kubernetes API":  func() NodeConfig { c := cfg; c.Meta = &Meta{}; return c }(),
	} {
		n, err := NewNode(ctx, c)
		if err == nil || n != nil || !strings.Contains(err.Error(), "requires the metadata service and the Kubernetes API") {
			t.Fatalf("%s: %v %v", name, n, err)
		}
	}
	// A kubelet root this (unprivileged or test) process does not trust as root-owned, a
	// relative root, a state directory outside the plugin directory: refused at the
	// bootstrap, before the profile.
	for name, c := range map[string]NodeConfig{
		"untrusted root":   cfg,
		"relative root":    func() NodeConfig { c := cfg; c.KubeletRoot = "var/lib/kubelet"; return c }(),
		"state is root":    func() NodeConfig { c := cfg; c.NodeStateDir = root; return c }(),
		"noncanonical dir": func() NodeConfig { c := cfg; c.NodeStateDir = state + "/"; return c }(),
	} {
		if os.Geteuid() == 0 && name == "untrusted root" {
			continue
		}
		api := &fakeKube{user: nodeServiceAccount}
		n, err := newNode(ctx, c, api)
		if err == nil || n != nil || !strings.HasPrefix(err.Error(), "node paths: ") {
			t.Fatalf("%s: %v %v", name, n, err)
		}
		if len(api.gets) != 0 {
			t.Fatalf("%s: a refused bootstrap read the API: %v", name, api.gets)
		}
	}
	if _, err := os.Lstat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused startup created its state directory: %v", err)
	}
}

// --- Findings ---

// A ready record whose recorded mount is no longer there (the ready record became
// durable although its write reported failure, so finishEffect rolled the mount back; or
// the mount vanished) is never remounted. kubelet sends no NodeUnstageVolume or
// NodeUnpublishVolume after a final error, so the record's own retry retires it as its
// cleanup RPC would and starts over under a new record; a publication's stage lookup
// still refuses a stage whose mount is gone. Findings 79-U6b-I1 (errNotMounted passed
// through unwrapped, gRPC Unknown) and 79-U6b-R1-A3 (only NodeUnstage recovered it).
func TestOwnedReadyRecordWithoutItsMountIsRetiredByItsRetry(t *testing.T) {
	t.Run("restage ready write failed after rename", func(t *testing.T) {
		// A blank FreshFs volume is initialized once (79-U6b-R2-2: the retry must not
		// format or start it again).
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "initial stage", s.stage(v), codes.OK)
		if s.kernel.formats != 1 || s.meta.starts != 1 || s.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
			t.Fatalf("initial stage: formats %d starts %d init %v", s.kernel.formats, s.meta.starts, s.init(v.id))
		}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		reserves, detaches := s.meta.reserves, s.daemon.detaches
		s.arm(seamFault{event: "state.replace:ready", nth: 1, after: true})
		wantCode(t, "ready fsync reported failure", s.stage(v), codes.Internal)
		old, _ := s.owner(v.stage)
		if old.Phase != phaseReady {
			t.Fatalf("record %+v", old)
		}
		if _, ok := s.kernel.mounts[v.stage]; ok {
			t.Fatal("rollback did not run")
		}
		s.crash()
		wantCode(t, "stage retry", s.stage(v), codes.OK)
		rec, _ := s.owner(v.stage)
		if rec.Operation == old.Operation || rec.Phase != phaseReady || s.kernel.mounts[v.stage].Entry.ID != rec.MountID ||
			s.daemon.detaches != detaches+1 || len(s.daemon.entries) != 1 {
			t.Fatalf("record %+v detaches %d entries %v", rec, s.daemon.detaches-detaches, s.daemon.entries)
		}
		if s.kernel.formats != 1 || s.meta.starts != 1 || s.meta.reserves != reserves || s.kernel.content[v.id] != probeExt4 ||
			s.init(v.id).GetState() != metav1.InitializationPhase_INITIALIZATION_PHASE_READY_FS {
			t.Fatalf("retry reinitialized: formats %d starts %d reserves %d->%d content %v init %v",
				s.kernel.formats, s.meta.starts, reserves, s.meta.reserves, s.kernel.content[v.id], s.init(v.id))
		}
	})
	t.Run("stage mount vanished", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
		delete(s.kernel.mounts, v.stage)
		// The ready publication's retry checks its stage's mount too.
		wantCode(t, "publish retry", s.publish(v), codes.FailedPrecondition)
		// A live publication keeps the mountless stage: nothing is detached under it.
		m := s.mark()
		wantCode(t, "stage retry under a live publication", s.stage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatal("detached under a live publication")
		}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "first publish of a mountless stage", s.publish(v), codes.FailedPrecondition)
		wantCode(t, "stage retry", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
	})
	t.Run("publication mount vanished", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
		old, _ := s.owner(v.target)
		delete(s.kernel.mounts, v.target)
		wantCode(t, "publish retry", s.publish(v), codes.OK)
		if rec, _ := s.owner(v.target); rec.MountID == old.MountID || s.kernel.mounts[v.target].Entry.ID != rec.MountID {
			t.Fatalf("record %+v", rec)
		}
	})
}

// NodeStage checks the stage path's live state (leaf type, unrecorded mount) before any
// intent, metadata grant or daemon attach (S1); a wrong leaf type is the caller's
// InvalidArgument (79-U6b-6). Finding 79-U6b-I2: it was checked only after the intent,
// the grant (for a FreshFs volume, Reserve with an epoch advance) and the attach.
func TestOwnedStagePathCheckedBeforeAnyEffect(t *testing.T) {
	for name, block := range map[string]bool{"fresh filesystem": false, "block": true} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-1", block)
			if err := os.MkdirAll(filepath.Dir(v.stage), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(v.stage, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			m := s.mark()
			wantCode(t, "stage on a file", s.stage(v), codes.InvalidArgument)
			if muts := s.mutations(m); len(muts) != 0 {
				t.Fatalf("wrong leaf type refused only after effects: %v (use state %v)", muts, s.init(v.id).GetState())
			}
		})
	}
	t.Run("unrecorded mount at an Unknown volume's stage path", func(t *testing.T) {
		// As after an upgrade from the pre-#79 lifecycle: a live stage mount, no record.
		s := newSeamHarness(t)
		v := s.unknownVolume("pvc-u", false)
		s.kernel.content[v.id] = probeExt4
		s.kernel.mounts[v.stage] = mountEvidence{Entry: MountEntry{ID: 9, ParentID: testRootMount, Device: deviceNumber{259, 1}, Root: "/", FSType: "ext4"},
			Stat: MountStat{MountID: 9, Device: deviceNumber{259, 1}, Inode: 2, Mode: os.ModeDir | 0o755}}
		m := s.mark()
		wantCode(t, "stage over an unrecorded mount", s.stage(v), codes.FailedPrecondition)
		if muts := s.mutations(m); len(muts) != 0 {
			t.Fatalf("unrecorded mount refused only after effects: %v (daemon entries %v)", muts, s.daemon.entries)
		}
	})
}

// A symlink leaf at a request path is the caller's InvalidArgument (79-U6b-6, S1).
// Finding 79-U6b-I3: the real inspection's "symlink inspection target" was Internal.
func TestOwnedSymlinkLeafIsInvalidArgument(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-b", true)
	b := syntheticReadOnlyBootstrap(t, s.root)
	b.rootMountID, b.bootID = s.session.bootstrap.rootMountID, s.session.bootstrap.bootID
	s.sops.lifecycleOps = realInspect{fakeKernel: s.kernel, b: b}
	if err := os.MkdirAll(filepath.Dir(v.target), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", v.target); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "unpublish at a symlink leaf", s.unpublish(v, v.target), codes.InvalidArgument)
}

// realInspect runs the production mount-table inspection on a test bootstrap.
type realInspect struct {
	*fakeKernel
	b *pathBootstrap
}

func (r realInspect) Inspect(_ *pathBootstrap, target string) (MountInspection, error) {
	return HostMounter{}.Inspect(r.b, target)
}

// A record still reserved_unbound, left by a non-final NodeStage error (a lost reply)
// after which kubelet calls NodeUnstage, is retired with nothing mounted at its path; a
// granted stage operation's entry is first conditionally detached by its exact status.
// A publication intent is no longer written before its stage is verified. Finding
// 79-U6b-I4: unmountRecorded always persisted removing, which the store refuses without a
// device tuple, so both RPCs returned Internal on every retry and the unbound detach was
// unreachable.
func TestOwnedUnboundRecordsAreCleanedUp(t *testing.T) {
	t.Run("stage intent after a lost metadata Attach reply", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		s.meta.loseAttach = true
		wantCode(t, "lost Attach reply", s.stage(v), codes.Unavailable)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if _, found := s.owner(v.stage); found {
			t.Fatal("intent not retired")
		}
	})
	t.Run("granted and attached, tuple fsync failed", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		s.arm(seamFault{event: "state.replace:bound", nth: 1})
		wantCode(t, "tuple fsync failure", s.stage(v), codes.Internal)
		s.crash()
		wantCode(t, "unstage", s.unstage(v), codes.OK)
		if s.daemon.detaches != 1 || len(s.daemon.entries) != 0 {
			t.Fatalf("this operation's entry was not detached: detaches %d entries %v", s.daemon.detaches, s.daemon.entries)
		}
	})
	t.Run("publication intent while the stage's entry is starting", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.sdp.rewrite = func(st operationStatus, err error) (operationStatus, error) {
			return operationStatus{State: "starting", Epoch: st.Epoch}, err
		}
		m := s.mark()
		wantCode(t, "publish while starting", s.publish(v), codes.Unavailable)
		s.sdp.rewrite = nil
		// The stage is verified before any publication intent (79-U6b-R1-A1).
		if rec, found := s.owner(v.target); found || len(s.mutations(m)) != 0 {
			t.Fatalf("publication record %+v effects %v", rec, s.mutations(m))
		}
		wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
		wantCode(t, "unstage", s.unstage(v), codes.OK)
	})
}

// A second stage path of one volume is AlreadyExists from the local records alone,
// before any metadata read or effect (design: raw stage A -> filesystem stage B).
func TestOwnedSecondStagePathRefusedBeforeMetadataRead(t *testing.T) {
	s := newSeamHarness(t)
	raw := s.unknownVolume("pvc-u", true)
	wantCode(t, "raw stage A", s.stage(raw), codes.OK)
	fs := s.mapVolume(raw.id, false, "pod-2")
	m := s.mark()
	wantCode(t, "filesystem stage B", s.stage(fs), codes.AlreadyExists)
	if got := s.since(m); len(got) != 0 {
		t.Fatalf("stage B reached %v", got)
	}
}

// --- Serialization, exact retries and upgrade state ---

// Node.mu is held for each whole RPC (79-U6b-2; cleanup appendix): a request whose
// client deadline passed still waits for the running handler, and its effects never
// interleave with that handler's.
func TestOwnedRPCsSerializeAcrossClientDeadlines(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	wantCode(t, "stage", s.stage(v), codes.OK)
	entered, release := make(chan struct{}), make(chan struct{})
	s.p.hooks["ops.bind"] = func() {
		close(entered)
		<-release
	}
	published := make(chan error, 1)
	go func() { published <- s.publish(v) }()
	<-entered
	mark := len(s.p.events)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	unpublished := make(chan error, 1)
	go func() {
		_, err := s.node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: v.id, TargetPath: v.target})
		unpublished <- err
	}()
	unstaged := make(chan error, 1)
	go func() {
		_, err := s.node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage})
		unstaged <- err
	}()
	<-ctx.Done()
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-unpublished:
		t.Fatalf("unpublish returned while publish held the node: %v", err)
	case err := <-unstaged:
		t.Fatalf("unstage returned while publish held the node: %v", err)
	default:
	}
	if len(s.p.events) != mark {
		t.Fatalf("effects interleaved with a running publish: %v", s.p.events[mark:])
	}
	delete(s.p.hooks, "ops.bind")
	close(release)
	wantCode(t, "publish", <-published, codes.OK)
	// Whichever waiter ran first, the stage outlived its publication or was refused.
	errU, errS := <-unpublished, <-unstaged
	wantCode(t, "unpublish", errU, codes.OK)
	if c := status.Code(errS); c != codes.OK && c != codes.FailedPrecondition {
		t.Fatalf("unstage: %v", errS)
	}
	if status.Code(errS) == codes.FailedPrecondition {
		wantCode(t, "unstage retry", s.unstage(v), codes.OK)
	}
	if len(s.kernel.mounts) != 0 || len(s.daemon.entries) != 0 {
		t.Fatalf("mounts %v entries %v", s.kernel.mounts, s.daemon.entries)
	}
}

// Ready retries are local (79-U6b-11): the daemon's status/open/status of the recorded
// lifetime and the recorded mount, no metadata call, no write and no remount.
func TestOwnedReadyRetriesAreLocal(t *testing.T) {
	for _, block := range []bool{false, true} {
		t.Run(fmt.Sprintf("block=%v", block), func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-1", block)
			wantCode(t, "stage", s.stage(v), codes.OK)
			wantCode(t, "publish", s.publish(v), codes.OK)
			m := s.mark()
			wantCode(t, "stage retry", s.stage(v), codes.OK)
			wantCode(t, "publish retry", s.publish(v), codes.OK)
			for _, e := range s.since(m) {
				if e != "dp.status" && e != "ops.pin-device" && e != "ops.inspect" {
					t.Fatalf("ready retries reached %s: %v", e, s.since(m))
				}
			}
			s.checkNoLeakedPins()
		})
	}
}

// Pre-#79 mounts have no records (S8): they are never adopted, unmounted or detached by
// name; every RPC refuses them with FailedPrecondition.
func TestOwnedLegacyMountsWithoutRecordsAreNeverTouched(t *testing.T) {
	s := newSeamHarness(t)
	v := s.unknownVolume("pvc-u", false)
	s.kernel.content[v.id] = probeExt4
	legacy := func(id uint64) mountEvidence {
		return mountEvidence{Entry: MountEntry{ID: id, ParentID: testRootMount, Device: deviceNumber{259, 1}, Root: "/", FSType: "ext4", Options: []string{"rw"}},
			Stat: MountStat{MountID: id, Device: deviceNumber{259, 1}, Inode: 2, Mode: os.ModeDir | 0o755}}
	}
	s.kernel.mounts[v.stage], s.kernel.mounts[v.target] = legacy(7), legacy(8)
	wantCode(t, "unpublish", s.unpublish(v, v.target), codes.FailedPrecondition)
	wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
	wantCode(t, "publish", s.publish(v), codes.FailedPrecondition)
	wantCode(t, "stage", s.stage(v), codes.FailedPrecondition)
	if s.p.count("ops.unmount") != 0 || s.p.count("dp.detach") != 0 || s.p.count("ops.mount") != 0 || s.p.count("ops.bind") != 0 || len(s.kernel.mounts) != 2 {
		t.Fatalf("legacy mounts touched: %v", s.p.events)
	}
}

// A stage whose device lifetime ended after a mount effect was recorded is an
// unexplained live change, never a new operation (79-U6b-8).
func TestOwnedRestartWithMountEvidenceIsUnexplained(t *testing.T) {
	s := newSeamHarness(t)
	v := s.unknownVolume("pvc-u", false)
	s.kernel.content[v.id] = probeExt4
	s.kernel.unverified, s.kernel.busy = true, true // an unverified mount whose rollback is busy
	wantCode(t, "unverified mount", s.stage(v), codes.Internal)
	rec, _ := s.owner(v.stage)
	if rec.Phase != phasePreparing || rec.MountID == 0 {
		t.Fatalf("record %+v", rec)
	}
	s.kernel.busy = false
	s.daemon.restart()
	s.crash()
	attaches := s.daemon.attaches
	wantCode(t, "retry after the lifetime ended", s.stage(v), codes.FailedPrecondition)
	if after, _ := s.owner(v.stage); after.Operation != rec.Operation || s.daemon.attaches != attaches {
		t.Fatal("a stage with mount evidence took a new operation")
	}
}

// --- Code review round 1 of U6b ---

// kubelet sends no NodeUnpublishVolume after a final NodePublishVolume error, so a failed
// publish must leave nothing that blocks its stage's unstage or another pod's publish:
// the stage is verified before any publication intent, and a publication record with
// nothing mounted at its path is retired instead of counted. Finding 79-U6b-R1-A1.
func TestOwnedFailedPublishBlocksNothing(t *testing.T) {
	t.Run("stage lifetime ended", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		wantCode(t, "stage", s.stage(v), codes.OK)
		s.daemon.restart()
		m := s.mark()
		wantCode(t, "publish", s.publish(v), codes.FailedPrecondition)
		if _, found := s.owner(v.target); found || len(s.mutations(m)) != 0 {
			t.Fatalf("failed publish left a record or effects: %v", s.mutations(m))
		}
		wantCode(t, "unstage", s.unstage(v), codes.OK)
	})
	for _, next := range []string{"unstage", "second pod"} {
		t.Run("failed bind, then "+next, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-1", false)
			wantCode(t, "stage", s.stage(v), codes.OK)
			s.p.errs["ops.bind"] = errInjected
			wantCode(t, "failed bind", s.publish(v), codes.Internal)
			delete(s.p.errs, "ops.bind")
			if rec, found := s.owner(v.target); !found || rec.Phase != phasePreparing || !rec.Created {
				t.Fatalf("publication record %+v", rec)
			}
			if next == "second pod" {
				second := s.target(v.id, "pod-2", false)
				wantCode(t, "second pod's publish", s.publishAt(v, second, v.capability(), false), codes.OK)
				wantCode(t, "second pod's unpublish", s.unpublish(v, second), codes.OK)
			}
			wantCode(t, "unstage", s.unstage(v), codes.OK)
			for _, p := range []string{v.target, v.stage} {
				if _, found := s.owner(p); found {
					t.Fatalf("%s not retired", p)
				}
			}
			// The failed publication's created leaf went with its witness.
			if _, err := os.Lstat(v.target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("created leaf kept despite its continuous witness: %v", err)
			}
			if len(s.kernel.mounts) != 0 || len(s.daemon.entries) != 0 {
				t.Fatalf("mounts %v entries %v", s.kernel.mounts, s.daemon.entries)
			}
		})
	}
}

// Only an ended lifetime (status none) restarts a stage under a new operation; an entry
// of another operation, or a changed lifetime under this one, is FailedPrecondition with
// no new grant (79-U6b-6, 79-U6b-8). Finding 79-U6b-R1-A4: both restarted.
func TestOwnedBoundStageRestartsOnlyOnAnEndedLifetime(t *testing.T) {
	for name, change := range map[string]func(e *fakeEntry){
		"another operation": func(e *fakeEntry) { e.operation = testOperation2 },
		"changed lifetime":  func(e *fakeEntry) { e.id.Generation, e.id.Diskseq = e.id.Generation+1, e.id.Diskseq+1 },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-b", true)
			s.arm(seamFault{event: "state.replace:preparing", nth: 1})
			wantCode(t, "fails after bind", s.stage(v), codes.Internal)
			rec, _ := s.owner(v.stage)
			if rec.Phase != phaseBound {
				t.Fatalf("record %+v", rec)
			}
			change(s.daemon.entries[v.id])
			m := s.mark()
			wantCode(t, "stage retry", s.stage(v), codes.FailedPrecondition)
			if muts := s.mutations(m); len(muts) != 0 {
				t.Fatalf("restarted on %s: %v", name, muts)
			}
			if after, _ := s.owner(v.stage); after.Operation != rec.Operation {
				t.Fatalf("took a new operation: %+v", after)
			}
		})
	}
}

// A previous boot's record cannot own a live object, whatever its request: NodeStage and
// NodePublish retire it before comparing requests (79-U6b-9). Finding 79-U6b-R1-A5: a
// changed request was AlreadyExists forever.
func TestOwnedPreviousBootRecordsYieldToChangedRequests(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	wantCode(t, "stage", s.stage(v), codes.OK)
	wantCode(t, "publish", s.publish(v), codes.OK)
	s.kernel.mounts = map[string]mountEvidence{}
	s.reboot()
	if _, err := s.ctrl.ControllerPublishVolume(s.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.id, NodeId: "a", VolumeCapability: mountCap("")}); err != nil {
		t.Fatal(err)
	}
	flags := mountCap("ext4")
	flags.GetMount().MountFlags = []string{"noatime"}
	_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: flags})
	wantCode(t, "restage with other flags", err, codes.OK)
	wantCode(t, "republish with other flags", s.publishAt(v, v.target, flags, false), codes.OK)
	for _, p := range []string{v.stage, v.target} {
		if rec, _ := s.owner(p); rec.BootID != s.session.bootstrap.bootID || !slices.Contains(rec.Capability.Flags, "noatime") {
			t.Fatalf("%s record %+v", p, rec)
		}
	}
}

// Unstaging a previous boot's stage retires its previous boot's publications, with
// nothing mounted at their paths, and refuses a mounted one. Finding 79-U6b-R1-B1: any
// publication refused it, so a reboot without NodeUnpublish blocked it forever.
func TestOwnedPreviousBootUnstageWithoutUnpublish(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	wantCode(t, "stage", s.stage(v), codes.OK)
	wantCode(t, "publish", s.publish(v), codes.OK)
	pub := s.kernel.mounts[v.target]
	s.kernel.mounts = map[string]mountEvidence{v.target: pub}
	s.reboot()
	m := s.mark()
	wantCode(t, "unstage under a mounted publication", s.unstage(v), codes.FailedPrecondition)
	if muts := s.mutations(m); len(muts) != 0 {
		t.Fatalf("refusal had effects: %v", muts)
	}
	delete(s.kernel.mounts, v.target)
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	for _, p := range []string{v.target, v.stage} {
		if _, found := s.owner(p); found {
			t.Fatalf("%s not retired", p)
		}
	}
	if got := s.since(m); slices.Contains(got, "dp.status") || slices.Contains(got, "dp.detach") {
		t.Fatalf("queried or detached for a previous boot's record: %v", got)
	}
}

// The unbound cleanup refusals of 79-U6b-I4 and 79-U6b-5 keep the record: a mount at an
// unbound record's path or mount evidence on it, a device use the all-clear snapshot
// sees, and an unfinished initialization. Finding 79-U6b-R1-B3: untested.
func TestOwnedUnboundCleanupRefusalsKeepTheRecord(t *testing.T) {
	kept := func(t *testing.T, s *seamHarness, v testVolume, m int) {
		t.Helper()
		if _, found := s.owner(v.stage); !found {
			t.Fatal("record dropped")
		}
		for _, e := range s.since(m) {
			if strings.TrimSuffix(e, "!") == "dp.detach" || strings.TrimSuffix(e, "!") == "ops.unmount" {
				t.Fatalf("refusal had effects: %v", s.since(m))
			}
		}
	}
	t.Run("mount at the path", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		s.meta.loseAttach = true
		wantCode(t, "lost Attach reply", s.stage(v), codes.Unavailable)
		s.kernel.mounts[v.stage] = mountEvidence{Entry: MountEntry{ID: 9, ParentID: testRootMount, Root: "/", FSType: "tmpfs"}}
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		kept(t, s, v, m)
	})
	t.Run("mount evidence", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.unknownVolume("pvc-u", false)
		s.kernel.content[v.id] = probeExt4
		wantCode(t, "stage", s.stage(v), codes.OK)
		rec, _ := s.owner(v.stage)
		next := rec
		next.Operation, next.Phase, next.AuthorityEpoch, next.TargetNonce = testOperation2, phaseReservedUnbound, 0, stateNonce{}
		next.DaemonInstance, next.AttachGeneration, next.DevicePath, next.DeviceRdev, next.DeviceDiskseq = nil, nil, nil, nil, nil
		if err := s.store.replaceOwner(rec, next); err != nil {
			t.Fatal(err)
		}
		delete(s.kernel.mounts, v.stage)
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		kept(t, s, v, m)
	})
	t.Run("device in use", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-b", true)
		s.arm(seamFault{event: "state.replace:bound", nth: 1})
		wantCode(t, "tuple fsync failure", s.stage(v), codes.Internal)
		id := s.daemon.entries[v.id].id
		stray := filepath.Join(s.root, "stray")
		s.kernel.mounts[stray] = mountEvidence{Entry: MountEntry{ID: 9, ParentID: testRootMount, Device: deviceNumber{0, 5}, Root: "/ublkb1", FSType: "devtmpfs"},
			Stat: MountStat{MountID: 9, Device: deviceNumber{0, 5}, Rdev: id.Rdev, Mode: os.ModeDevice | 0o600}}
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		kept(t, s, v, m)
		delete(s.kernel.mounts, stray)
		wantCode(t, "unstage retry", s.unstage(v), codes.OK)
		if s.daemon.detaches != 1 || len(s.daemon.entries) != 0 {
			t.Fatalf("detaches %d entries %v", s.daemon.detaches, s.daemon.entries)
		}
	})
	t.Run("unfinished initialization", func(t *testing.T) {
		s := newSeamHarness(t)
		v := s.volume("pvc-1", false)
		s.arm(seamFault{event: "dp.attach-init", nth: 1})
		wantCode(t, "attach-init not sent", s.stage(v), codes.Unavailable)
		if rec, _ := s.owner(v.stage); rec.Phase != phaseReservedUnbound || rec.Purpose != purposeInitialization {
			t.Fatalf("record %+v", rec)
		}
		m := s.mark()
		wantCode(t, "unstage", s.unstage(v), codes.FailedPrecondition)
		kept(t, s, v, m)
	})
}

// otherVolumeMeta answers GetVolume with another volume.
type otherVolumeMeta struct {
	lifecycleMeta
	other string
}

func (o otherVolumeMeta) GetVolume(ctx context.Context, _ string) (*metav1.Volume, error) {
	return o.lifecycleMeta.GetVolume(ctx, o.other)
}

// An initialization record's settlement is read from its own volume only: a reply for
// another volume is Internal and the record is kept. Finding 79-U6b-R1-B4: it counted as
// settled, and the record and its private entry went.
func TestOwnedInitializationSettledNeedsItsOwnVolume(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	other := s.volume("pvc-2", false)
	s.meta.loseStart = true
	wantCode(t, "lost Start reply", s.stage(v), codes.Unavailable)
	s.node.lifecycle.meta = otherVolumeMeta{lifecycleMeta: s.smeta, other: other.id}
	m := s.mark()
	wantCode(t, "unstage", s.unstage(v), codes.Internal)
	if _, found := s.owner(v.stage); !found || len(s.mutations(m)) != 0 {
		t.Fatalf("record dropped or effects: %v", s.mutations(m))
	}
}

// Before a filesystem stage is unmounted, its device may have no use but that mount: a
// foreign bind is refused with no write and no unmount. Finding 79-U6b-R1-B6: the stage
// was unmounted first, then the detach's all-clear refused.
func TestOwnedFilesystemUnstageRefusesForeignUseBeforeUnmount(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-1", false)
	wantCode(t, "stage", s.stage(v), codes.OK)
	ev := s.kernel.mounts[v.stage]
	stray := filepath.Join(s.root, "stray")
	bind := ev
	bind.Entry.ID, bind.Stat.MountID = 9, 9
	s.kernel.mounts[stray] = bind
	m := s.mark()
	wantCode(t, "unstage beside a foreign bind", s.unstage(v), codes.FailedPrecondition)
	if muts := s.mutations(m); len(muts) != 0 || s.kernel.mounts[v.stage].Entry.ID != ev.Entry.ID {
		t.Fatalf("refusal had effects: %v", muts)
	}
	if rec, _ := s.owner(v.stage); rec.Phase != phaseReady {
		t.Fatalf("record %+v", rec)
	}
	delete(s.kernel.mounts, stray)
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	if len(s.kernel.mounts) != 0 || len(s.daemon.entries) != 0 {
		t.Fatalf("mounts %v entries %v", s.kernel.mounts, s.daemon.entries)
	}
}

// replayMeta replays the last metadata Attach reply once replay is set.
type replayMeta struct {
	lifecycleMeta
	last   *metav1.AttachResponse
	replay bool
}

func (r *replayMeta) Attach(ctx context.Context, req *metav1.AttachRequest) (*metav1.AttachResponse, error) {
	if r.replay && r.last != nil {
		return r.last, nil
	}
	out, err := r.lifecycleMeta.Attach(ctx, req)
	if err == nil {
		r.last = out
	}
	return out, err
}

// An unbound epoch only rises (79-U6b-4): a metadata Attach reply whose epoch is not above
// the one already granted is refused before any daemon attach (review nit of round 1).
func TestOwnedAttachEpochOnlyRises(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-b", true)
	rm := &replayMeta{lifecycleMeta: s.smeta}
	s.node.lifecycle.meta = rm
	s.arm(seamFault{event: "dp.attach", nth: 1})
	wantCode(t, "attach not sent", s.stage(v), codes.Unavailable)
	rm.replay = true
	m := s.mark()
	wantCode(t, "replayed grant", s.stage(v), codes.FailedPrecondition)
	if slices.Contains(s.since(m), "dp.attach") || s.daemon.attaches != 0 {
		t.Fatalf("attached under a replayed epoch: %v", s.since(m))
	}
}

// A created leaf of an unbound record (a stage renewed after its lifetime ended) has no
// durable removing owner: its witness is released and the leaf kept, with no unlink
// attempt (79-U6b-I4; review nit of round 1).
func TestOwnedUnboundRecordNeverUnlinksItsCreatedLeaf(t *testing.T) {
	s := newSeamHarness(t)
	v := s.volume("pvc-b", true)
	s.arm(seamFault{event: "state.replace:ready", nth: 1})
	wantCode(t, "ready fsync failure", s.stage(v), codes.Internal)
	if rec, _ := s.owner(v.stage); rec.Phase != phasePreparing || !rec.Created || !s.store.heldWitness(v.stage) {
		t.Fatalf("record %+v", rec)
	}
	s.daemon.restart()
	s.p.errs["meta.attach"] = errInjected
	wantCode(t, "renewed, then the grant fails", s.stage(v), codes.Unavailable)
	delete(s.p.errs, "meta.attach")
	if rec, _ := s.owner(v.stage); rec.Phase != phaseReservedUnbound || !rec.Created {
		t.Fatalf("record %+v", rec)
	}
	wantCode(t, "unstage", s.unstage(v), codes.OK)
	if _, found := s.owner(v.stage); found || s.p.count("state.unlink") != 0 || s.store.heldWitness(v.stage) {
		t.Fatalf("record retired %v, unlink attempts %d", !found, s.p.count("state.unlink"))
	}
	if _, err := os.Stat(v.stage); err != nil {
		t.Fatalf("the created leaf of an unbound record was removed: %v", err)
	}
}
