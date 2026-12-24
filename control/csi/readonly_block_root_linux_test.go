//go:build linux

package csi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/kv"
	"github.com/flaminio/flaminio/meta/service"
	"github.com/flaminio/flaminio/pkg/pki"
)

// Readonly raw block on real read-only ublk devices (issue 79, docs/issues/79/readonly-block,
// spec "Tests", the root part; unit RB5), run by `make csi-mount-test` in the shipped image.
// Each test starts its own data plane: the daemon (flaminio-io node, the binary named by
// FLAMINIO_CSI_ROOT_UBLK_TEST) on an owned loop in the run's scratch directory, against an
// in-process metadata service over mutual TLS with per-method authorization, as one
// physical node. The lifecycle is the production one (real state store, real host
// primitives, the real control socket and metadata client as the node's agent), wrapped in
// node_ownership_test.go's seams only to log calls and to stop at a crash boundary. A
// plugin crash is that stop followed by a restart from the durable store, as in the unit
// tests; the kernel, the daemon and every mount keep their state.

const (
	rootUblkEnv    = "FLAMINIO_CSI_ROOT_UBLK_TEST"
	rootUblkTD     = "flaminio-root-test"
	rootUblkNode   = "n1"
	rootUblkVolume = "pvc-ro-root"
	rootUblkSize   = 64 << 20
	rootUblkBlock  = 4096
	// rootUblkRunSource is the source of the tmpfs scripts/dev/csi-mount-test.sh unpacks the
	// image onto: the daemon's /run records and its cleanup stay in it.
	rootUblkRunSource = "flaminio-csi-mount-test"
)

type ublkRoot struct {
	t        *testing.T
	ctx      context.Context
	bin      string
	root     string
	log      string
	sock     ControlSocket
	session  *qualifiedSession
	store    *stateStore
	p        *seamLog
	node     *Node
	agent    *Meta
	ctrl     *Controller
	stage    string
	vc       *csi.VolumeCapability
	targets  map[string]string // pod -> block publication path
	baseline map[string]bool   // read-only ublk disks present before this data plane
	seen     map[string]bool   // read-only device numbers this test recorded
	// nodeAlive reports the node's metadata liveness.
	nodeAlive func() bool
}

// harnessPrivateRun accepts a mount table only if the mount /run is on, the topmost of the
// deepest mount point at or above it, is the harness's tmpfs (its source, as
// scripts/dev/csi-mount-test.sh mounts it).
func harnessPrivateRun(table MountTable) error {
	var top *MountEntry
	for i, e := range table.Entries {
		if beneath("/run", e.Path) && (top == nil || len(e.Path) >= len(top.Path)) {
			top = &table.Entries[i]
		}
	}
	if top == nil {
		return errors.New("no mount holds /run")
	}
	if top.FSType != "tmpfs" || top.Source != rootUblkRunSource {
		return fmt.Errorf("/run is on %s %q at %s, not the harness's tmpfs %q", top.FSType, top.Source, top.Path, rootUblkRunSource)
	}
	return nil
}

// newUblkRoot starts the metadata service and the daemon, creates and places the volume
// (64 MiB, one replica, SINGLE_NODE_MULTI_WRITER block) and maps the pods' targets. It
// skips unless the root gates and the daemon binary are given.
func newUblkRoot(t *testing.T, pods ...string) *ublkRoot {
	t.Helper()
	bin := os.Getenv(rootUblkEnv)
	if bin == "" || os.Getenv("FLAMINIO_CSI_ROOT_LOOP_TEST") != "1" {
		t.Skip("set " + rootUblkEnv + "=<flaminio-io>, FLAMINIO_CSI_ROOT_LOOP_TEST=1 and FLAMINIO_CSI_PATH_ROOT_TEST=1 (make csi-mount-test)")
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	table, err := parseMountTable(f)
	_ = f.Close()
	if err == nil {
		err = harnessPrivateRun(table)
	}
	if err != nil {
		t.Fatalf("refused outside make csi-mount-test's private root (the daemon's /run records and its cleanup are host-wide otherwise): %v", err)
	}
	dir, root, state := rootPathFixture(t)
	r := &ublkRoot{t: t, ctx: context.Background(), bin: bin, root: root, p: &seamLog{hooks: map[string]func(){}, errs: map[string]error{}},
		targets: map[string]string{}, seen: map[string]bool{}, baseline: map[string]bool{}}
	for _, d := range readonlyUblkDisks(t) {
		r.baseline[d] = true
	}
	pkiDir, files, tokenKey := rootUblkPKI(t, dir)
	metaAddr := r.startMeta(files["meta"], tokenKey)
	store := rootWritableLoop(t, dir, "store", 1<<30)
	r.startDaemon(dir, pkiDir, store.path, metaAddr)

	agent, err := DialMeta(t.Context(), []string{metaAddr}, files["agent"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.Close)
	admin, err := DialMeta(t.Context(), []string{metaAddr}, files["admin"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	r.agent, r.ctrl = agent, &Controller{Meta: admin}

	r.session = rootPathSession(t, root, state)
	if r.store, err = openStateStore(r.session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.store.Close() })
	r.install()

	r.vc = blockCap()
	r.vc.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
	if _, err := r.ctrl.CreateVolume(r.ctx, &csi.CreateVolumeRequest{Name: rootUblkVolume, VolumeCapabilities: []*csi.VolumeCapability{r.vc},
		CapacityRange: &csi.CapacityRange{RequiredBytes: rootUblkSize}, Parameters: map[string]string{ParamReplicas: "1", ParamChunkSize: "16Mi"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ctrl.ControllerPublishVolume(r.ctx, &csi.ControllerPublishVolumeRequest{VolumeId: rootUblkVolume, NodeId: rootUblkNode, VolumeCapability: r.vc}); err != nil {
		t.Fatal(err)
	}
	r.stage = filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/staging", rootUblkVolume)
	r.session.profile.mappings[r.stage] = volumePathMapping{volume: rootUblkVolume, pv: rootUblkVolume, kind: volumeStagePath, block: true}
	for _, pod := range pods {
		target := filepath.Join(root, "plugins/kubernetes.io/csi/volumeDevices/publish", rootUblkVolume, pod)
		r.session.profile.mappings[target] = volumePathMapping{volume: rootUblkVolume, pv: rootUblkVolume, pod: pod, kind: volumePublishPath, block: true}
		r.targets[pod] = target
	}
	// Registered last, so it runs first: the test's own publications and stage are undone
	// through the lifecycle before the daemon stops; a normal unmount then takes any own
	// mount a failed test left.
	t.Cleanup(func() {
		r.p.fault, r.p.errs = seamFault{}, map[string]error{}
		for pod := range r.targets {
			if err := r.unpublish(pod); err != nil {
				t.Errorf("cleanup unpublish %s: %v", pod, err)
			}
		}
		if err := r.unstage(); err != nil {
			t.Errorf("cleanup unstage: %v", err)
		}
		for _, p := range append(slices.Collect(maps.Values(r.targets)), r.stage) {
			for i := 0; i < 4 && unix.Unmount(p, unix.UMOUNT_NOFOLLOW) == nil; i++ {
				t.Errorf("cleanup unmounted own %s", p)
			}
		}
	})
	return r
}

// rootUblkPKI writes the run's CA, the token key and the identities: the metadata
// service, the node's data plane (io.crt, io.key, ca.crt, token.pub in pkiDir), its agent
// (the CSI node plugin) and an administrator (the CSI controller).
func rootUblkPKI(t *testing.T, dir string) (string, map[string]pki.Files, ed25519.PrivateKey) {
	t.Helper()
	pkiDir := filepath.Join(dir, "pki")
	if err := os.Mkdir(pkiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA("csi-mount-test CA", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, b []byte, mode os.FileMode) string {
		path := filepath.Join(pkiDir, name)
		if err := os.WriteFile(path, b, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	caFile := write("ca.crt", ca.CertPEM(), 0o644)
	loopback := []net.IP{net.IPv4(127, 0, 0, 1)}
	files := map[string]pki.Files{}
	for _, id := range []struct {
		name, spiffe string
		usage        pki.Usage
		ips          []net.IP
	}{
		{"meta", pki.NodeID(rootUblkTD, "m", "meta"), pki.Server, loopback},
		{"io", pki.NodeID(rootUblkTD, rootUblkNode, "io"), pki.Server | pki.Client, loopback},
		{"agent", pki.NodeID(rootUblkTD, rootUblkNode, "agent"), pki.Client, nil},
		{"admin", pki.AdminID(rootUblkTD, "csi-mount-test"), pki.Client, nil},
	} {
		key, csr, err := pki.NewKeyAndCSR()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := ca.Sign(csr, pki.Request{ID: id.spiffe, IPs: id.ips, Validity: time.Hour, Usage: id.usage})
		if err != nil {
			t.Fatal(err)
		}
		files[id.name] = pki.Files{Cert: write(id.name+".crt", cert, 0o644), Key: write(id.name+".key", key, 0o600), CA: caFile}
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	write("token.pub", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644)
	return pkiDir, files, key
}

// startMeta serves the metadata service on its in-memory store as flaminio-meta serve
// does: mutual TLS and per-method authorization.
func (r *ublkRoot) startMeta(files pki.Files, tokenKey ed25519.PrivateKey) string {
	t := r.t
	t.Helper()
	store := kv.NewMem(nil)
	activateIdentity(t, store)
	svc := service.New(store, service.Options{TokenKey: tokenKey, TrustDomain: rootUblkTD})
	ctx, cancel := context.WithCancel(context.Background())
	svc.StartCreateRecovery(ctx)
	scfg, err := files.ServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(scfg)), grpc.UnaryInterceptor(svc.Authorize))
	metav1.RegisterMetadataServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		<-done
		cancel()
		svc.StopCreateRecovery()
		store.Close()
	})
	r.nodeAlive = func() bool {
		out, err := svc.ListNodes(context.Background(), &metav1.ListNodesRequest{})
		return err == nil && slices.ContainsFunc(out.GetNodes(), func(n *metav1.Node) bool { return n.GetId() == rootUblkNode && n.GetAlive() })
	}
	return lis.Addr().String()
}

// waitFor polls ok for up to 30 seconds.
func (r *ublkRoot) waitFor(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.dumpLog()
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r *ublkRoot) dumpLog() {
	if b, err := os.ReadFile(r.log); err == nil {
		r.t.Logf("flaminio-io log:\n%s", b)
	}
}

// startDaemon formats the owned store loop and runs flaminio-io node on it, with its
// control socket, run marks and log in the scratch directory, under the run's clock
// contract for this physical host. Its cleanup stops it and reaps only its own recorded
// devices (flaminio-io cleanup).
func (r *ublkRoot) startDaemon(dir, pkiDir, device, metaAddr string) {
	t := r.t
	t.Helper()
	source, err := os.ReadFile("/sys/devices/system/clocksource/clocksource0/current_clocksource")
	if err != nil {
		t.Fatal(err)
	}
	contract := filepath.Join(dir, "clock-contract.json")
	body := fmt.Sprintf(`{"version":1,"profile":"physical-boottime-v1","node":%q,"host_kind":"physical","clocksource":%q,"lease_us":5000000,"drift_ppm":100000,"rate_bound_attested":true,"observation_error_ns":1000,"no_live_rollback":true}`,
		rootUblkNode, strings.TrimSpace(string(source)))
	if err := os.WriteFile(contract, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	marks := filepath.Join(dir, "io-state")
	if err := os.Mkdir(marks, 0o700); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatal(err)
	}
	r.sock = ControlSocket{Path: filepath.Join(dir, "node.sock"), Timeout: 30 * time.Second}
	r.log = filepath.Join(dir, "flaminio-io.log")
	logFile, err := os.Create(r.log)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(r.bin, "node", "--device", device, "--node", rootUblkNode, "--listen", listen, "--meta", metaAddr,
		"--pki", pkiDir, "--trust-domain", rootUblkTD, "--clock-contract", contract, "--state-dir", marks,
		"--control", r.sock.Path, "--max-volumes", "2", "--format")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// A test binary that dies takes the daemon with it; the harness then reaps its devices.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		_ = logFile.Close()
		out, err := exec.Command(r.bin, "cleanup").CombinedOutput()
		t.Logf("flaminio-io cleanup: %s %v", bytes.TrimSpace(out), err)
		if t.Failed() {
			r.dumpLog()
		}
	})
	r.waitFor("the daemon to serve", func() bool {
		select {
		case <-done:
			r.dumpLog()
			t.Fatal("flaminio-io exited")
		default:
		}
		b, _ := os.ReadFile(r.log)
		_, err := os.Stat(r.sock.Path)
		return bytes.Contains(b, []byte("serving replicas")) && err == nil
	})
	r.waitFor("the node's liveness", r.nodeAlive)
	b, _ := os.ReadFile(r.log)
	t.Logf("flaminio-io %s: %s", r.bin, bytes.TrimSpace(b))
}

// install builds the lifecycle on the current store; restart is a plugin crash and
// restart: the volatile lifecycle is lost, the durable store is reopened.
func (r *ublkRoot) install() {
	r.node = &Node{NodeID: rootUblkNode, Dataplane: r.sock, lifecycle: &nodeLifecycle{node: rootUblkNode, session: r.session,
		state: &seamState{lifecycleState: r.store, p: r.p}, ops: &seamOps{lifecycleOps: hostLifecycleOps{}, p: r.p},
		dp: &seamDaemon{lifecycleDataplane: r.sock, p: r.p}, meta: r.agent}}
}

func (r *ublkRoot) restart() {
	r.t.Helper()
	if err := r.store.Close(); err != nil {
		r.t.Fatal(err)
	}
	st, err := openStateStore(r.session)
	if err != nil {
		r.t.Fatal(err)
	}
	r.store = st
	r.install()
}

func (r *ublkRoot) stageVolume() error {
	_, err := r.node.NodeStageVolume(r.ctx, &csi.NodeStageVolumeRequest{VolumeId: rootUblkVolume, StagingTargetPath: r.stage, VolumeCapability: r.vc})
	return err
}

func (r *ublkRoot) unstage() error {
	_, err := r.node.NodeUnstageVolume(r.ctx, &csi.NodeUnstageVolumeRequest{VolumeId: rootUblkVolume, StagingTargetPath: r.stage})
	return err
}

func (r *ublkRoot) publish(pod string, readonly bool) error {
	_, err := r.node.NodePublishVolume(r.ctx, &csi.NodePublishVolumeRequest{VolumeId: rootUblkVolume, StagingTargetPath: r.stage,
		TargetPath: r.targets[pod], VolumeCapability: r.vc, Readonly: readonly})
	if err == nil && readonly {
		r.seen[r.readonlyRecord(pod).Rdev] = true
	}
	return err
}

func (r *ublkRoot) unpublish(pod string) error {
	_, err := r.node.NodeUnpublishVolume(r.ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: rootUblkVolume, TargetPath: r.targets[pod]})
	return err
}

func (r *ublkRoot) must(what string, err error) {
	r.t.Helper()
	if err != nil {
		r.dumpLog()
		r.t.Fatalf("%s: %v", what, err)
	}
}

func (r *ublkRoot) record(path string) (ownerRecord, bool) {
	r.t.Helper()
	rec, found, err := r.store.owner(path)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec, found
}

// readonlyRecord is pod's ready readonly publication's created device record.
func (r *ublkRoot) readonlyRecord(pod string) readonlyDevice {
	r.t.Helper()
	rec, found := r.record(r.targets[pod])
	if !found || rec.Phase != phaseReady || !rec.Readonly || rec.ReadonlyDevice == nil || rec.ReadonlyDevice.State != readonlyCreated {
		r.t.Fatalf("%s: no ready readonly publication: %+v", pod, rec)
	}
	return *rec.ReadonlyDevice
}

// stageDevice is the stage's held writable volume device.
func (r *ublkRoot) stageDevice() (string, ownerRecord) {
	r.t.Helper()
	rec, found := r.record(r.stage)
	if !found || rec.DevicePath == nil || rec.DeviceRdev == nil {
		r.t.Fatalf("no bound stage: %+v", rec)
	}
	return *rec.DevicePath, rec
}

// attachment is the daemon's live identity of the stage's attachment (R2: serving a
// read-only device never changes it).
func (r *ublkRoot) attachment() DeviceIdentity {
	r.t.Helper()
	_, rec := r.stageDevice()
	st, err := r.sock.OperationStatus(r.ctx, rootUblkVolume, rec.Operation, rec.Purpose)
	if err != nil || st.State != "bound" {
		r.t.Fatalf("stage attachment status: %+v %v", st, err)
	}
	return st.Identity
}

// boundRdev is the device number of the node bound at pod's target.
func (r *ublkRoot) boundRdev(pod string) string {
	r.t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(r.targets[pod], &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK {
		r.t.Fatalf("%s target: %+v %v", pod, st, err)
	}
	return deviceNumber{unix.Major(st.Rdev), unix.Minor(st.Rdev)}.String()
}

// checkBlockStates asserts the kernel's view (blockState: BLKROGET, BLKGETSIZE64,
// BLKSSZGET) of the writable stage device and of each pod's read-only device, and that
// each read-only device's record holds that size and block size (R3, R5).
func (r *ublkRoot) checkBlockStates(pods ...string) {
	r.t.Helper()
	dev, _ := r.stageDevice()
	if got := deviceBlockState(r.t, dev); got != (blockState{readOnly: 0, size: rootUblkSize, logicalBlockSize: rootUblkBlock}) {
		r.t.Fatalf("volume device %s: %+v, want read-write, %d bytes, %d-byte blocks", dev, got, rootUblkSize, rootUblkBlock)
	}
	for _, pod := range pods {
		d := r.readonlyRecord(pod)
		if got := deviceBlockState(r.t, r.targets[pod]); got != (blockState{readOnly: 1, size: rootUblkSize, logicalBlockSize: rootUblkBlock}) {
			r.t.Fatalf("%s read-only device %s: %+v, want read-only, %d bytes, %d-byte blocks", pod, d.Rdev, got, rootUblkSize, rootUblkBlock)
		}
		if d.Size != rootUblkSize || d.LogicalBlockSize != rootUblkBlock || r.boundRdev(pod) != d.Rdev {
			r.t.Fatalf("%s record %+v, bound %s", pod, d, r.boundRdev(pod))
		}
		if b, err := os.ReadFile("/sys/dev/block/" + d.Rdev + "/ro"); err != nil || strings.TrimSpace(string(b)) != "1" {
			r.t.Fatalf("%s sysfs ro of %s: %q %v", pod, d.Rdev, b, err)
		}
	}
}

// readonlyDevices is the read-only ublk disks this data plane added.
func (r *ublkRoot) readonlyDevices() []string {
	r.t.Helper()
	var out []string
	for _, d := range readonlyUblkDisks(r.t) {
		if !r.baseline[d] {
			out = append(out, d)
		}
	}
	return out
}

// checkNothingLeft: no mount below the kubelet root, no read-only ublk disk of this data
// plane, and every read-only device this test recorded gone from the kernel and the
// daemon (spec "Tests": after both unpublishes and the unstage).
func (r *ublkRoot) checkNothingLeft() {
	r.t.Helper()
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) > 4 && strings.HasPrefix(fields[4], r.root+"/") {
			r.t.Errorf("mount left: %s", sc.Text())
		}
	}
	if left := r.readonlyDevices(); len(left) != 0 {
		r.t.Errorf("read-only ublk devices left: %v", left)
	}
	for rdev := range r.seen {
		n, err := canonicalDeviceNumber(rdev)
		if err != nil {
			r.t.Fatal(err)
		}
		if _, err := os.Stat("/sys/dev/block/" + rdev); !errors.Is(err, os.ErrNotExist) {
			r.t.Errorf("read-only device %s still in the kernel: %v", rdev, err)
		}
		if id, err := r.sock.ReadonlyDeviceInfo(r.ctx, rootUblkVolume, n); err != nil || id.State != "" {
			r.t.Errorf("daemon still holds read-only device %s: %+v %v", rdev, id, err)
		}
	}
}

// readonlyUblkDisks names every ublk disk whose kernel read-only flag is set.
func readonlyUblkDisks(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob("/sys/block/ublkb*")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range paths {
		if b, err := os.ReadFile(filepath.Join(p, "ro")); err == nil && strings.TrimSpace(string(b)) == "1" {
			out = append(out, filepath.Base(p))
		}
	}
	return out
}

func deviceBlockState(t *testing.T, path string) blockState {
	t.Helper()
	held, err := (hostDeviceFS{}).open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	fd, ok := held.(interface{ blockState() (blockState, error) })
	if !ok {
		t.Fatal("held device reports no block state")
	}
	st, err := fd.blockState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// alignedBuffer is page-aligned memory outside the Go heap, for O_DIRECT and io_uring.
func alignedBuffer(t *testing.T, n int, fill byte) []byte {
	t.Helper()
	b, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Munmap(b) })
	for i := range b {
		b[i] = fill
	}
	return b
}

// pattern is a recognizable 64 KiB block for one offset.
func pattern(t *testing.T, tag string, off int64) []byte {
	b := alignedBuffer(t, 64<<10, 0)
	line := []byte(fmt.Sprintf("flaminio %s at %d\n", tag, off))
	for i := 0; i < len(b); i += len(line) {
		copy(b[i:], line)
	}
	return b
}

func directIO(path string, write bool, b []byte, off int64) error {
	flags := unix.O_RDONLY
	if write {
		flags = unix.O_WRONLY
	}
	fd, err := unix.Open(path, flags|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	var n int
	if write {
		n, err = unix.Pwrite(fd, b, off)
		if err == nil {
			err = unix.Fsync(fd)
		}
	} else {
		n, err = unix.Pread(fd, b, off)
	}
	if err == nil && n != len(b) {
		err = fmt.Errorf("short transfer: %d of %d", n, len(b))
	}
	return errors.Join(err, unix.Close(fd))
}

func directRead(t *testing.T, path string, off int64, n int) []byte {
	t.Helper()
	b := alignedBuffer(t, n, 0)
	if err := directIO(path, false, b, off); err != nil {
		t.Fatalf("O_DIRECT read of %s at %d: %v", path, off, err)
	}
	return b
}

// volumeSum is the checksum of the whole volume read with O_DIRECT from the writable
// stage device: the volume's contents, never a page cache.
func (r *ublkRoot) volumeSum() [sha256.Size]byte {
	r.t.Helper()
	dev, _ := r.stageDevice()
	h := sha256.New()
	b := alignedBuffer(r.t, 1<<20, 0)
	for off := int64(0); off < rootUblkSize; off += int64(len(b)) {
		if err := directIO(dev, false, b, off); err != nil {
			r.t.Fatalf("volume read at %d: %v", off, err)
		}
		h.Write(b)
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func errnoName(err error) string {
	if err == nil {
		return "no error"
	}
	var e unix.Errno
	if errors.As(err, &e) {
		return unix.ErrnoName(e) + " (" + err.Error() + ")"
	}
	return err.Error()
}

// ioctlPointer passes a pointer argument to a block ioctl.
func ioctlPointer(fd int, req uint, arg unsafe.Pointer) error {
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func blockRangeIoctl(fd int, req uint, off, n uint64) error {
	r := [2]uint64{off, n}
	return ioctlPointer(fd, req, unsafe.Pointer(&r[0]))
}

// Offsets of struct io_uring_params, its io_sqring_offsets and io_cqring_offsets
// (include/uapi/linux/io_uring.h), and the ring mmap offsets.
const (
	uringParamsSize = 120
	uringSqOff      = 40
	uringCqOff      = 80
	uringOffSqRing  = 0
	uringOffCqRing  = 0x8000000
	uringOffSqes    = 0x10000000
	uringOpWrite    = 23
	uringGetEvents  = 1
	uringSqeSize    = 64
	uringCqeSize    = 16
)

// uringWrite submits one IORING_OP_WRITE of b at off on a test-only ring of its own and
// returns the completion's result: the io_uring write path, without a dependency. An
// error setting up or entering the ring is returned wrapped as such, never as the
// write's refusal.
func uringWrite(fd int, b []byte, off uint64) (refusal error, setup error) {
	var p [uringParamsSize]byte
	ringFd, _, e := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&p[0])), 0)
	if e != 0 {
		return nil, fmt.Errorf("io_uring_setup: %w", e)
	}
	ring := int(ringFd)
	defer unix.Close(ring)
	ne := binary.NativeEndian
	u32 := func(b []byte, at int) int { return int(ne.Uint32(b[at:])) }
	sqEntries, cqEntries := u32(p[:], 0), u32(p[:], 4)
	sqTail, sqMask, sqArray := u32(p[:], uringSqOff+4), u32(p[:], uringSqOff+8), u32(p[:], uringSqOff+24)
	cqHead, cqTail, cqMask, cqes := u32(p[:], uringCqOff), u32(p[:], uringCqOff+4), u32(p[:], uringCqOff+8), u32(p[:], uringCqOff+20)
	prot, flags := unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE
	sq, err := unix.Mmap(ring, uringOffSqRing, sqArray+4*sqEntries, prot, flags)
	if err != nil {
		return nil, fmt.Errorf("mmap SQ ring: %w", err)
	}
	defer unix.Munmap(sq)
	cq, err := unix.Mmap(ring, uringOffCqRing, cqes+uringCqeSize*cqEntries, prot, flags)
	if err != nil {
		return nil, fmt.Errorf("mmap CQ ring: %w", err)
	}
	defer unix.Munmap(cq)
	sqes, err := unix.Mmap(ring, uringOffSqes, uringSqeSize*sqEntries, prot, flags)
	if err != nil {
		return nil, fmt.Errorf("mmap SQEs: %w", err)
	}
	defer unix.Munmap(sqes)

	sqe := sqes[:uringSqeSize]
	clear(sqe)
	sqe[0] = uringOpWrite
	ne.PutUint32(sqe[4:], uint32(fd))
	ne.PutUint64(sqe[8:], off)
	// b is mmap'd memory outside the Go heap: its address is stable for the request.
	ne.PutUint64(sqe[16:], uint64(uintptr(unsafe.Pointer(&b[0]))))
	ne.PutUint32(sqe[24:], uint32(len(b)))
	// The ring indices are shared with the kernel: atomic loads and stores.
	tail := (*uint32)(unsafe.Pointer(&sq[sqTail]))
	t0 := atomic.LoadUint32(tail)
	ne.PutUint32(sq[sqArray+4*int(t0&uint32(u32(sq, sqMask))):], 0)
	atomic.StoreUint32(tail, t0+1)
	if _, _, e := unix.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(ring), 1, 1, uringGetEvents, 0, 0); e != 0 {
		return nil, fmt.Errorf("io_uring_enter: %w", e)
	}
	head := (*uint32)(unsafe.Pointer(&cq[cqHead]))
	h := atomic.LoadUint32(head)
	if h == atomic.LoadUint32((*uint32)(unsafe.Pointer(&cq[cqTail]))) {
		return nil, errors.New("io_uring: no completion")
	}
	cqe := cq[cqes+uringCqeSize*int(h&uint32(u32(cq, cqMask))):]
	res := int32(ne.Uint32(cqe[8:]))
	atomic.StoreUint32(head, h+1)
	switch {
	case res < 0:
		return unix.Errno(-res), nil
	case int(res) != len(b):
		return fmt.Errorf("io_uring short write: %d of %d", res, len(b)), nil
	}
	return nil, nil
}

// readonlyWritePath is one write-class entry point, run on a descriptor of the readonly
// publication opened for writing as root. It returns the write's refusal (nil if it
// claimed success) and fails the test only if the path could not be exercised.
type readonlyWritePath struct {
	name   string
	direct bool
	write  func(t *testing.T, fd int) error
}

const roWriteOff = 1 << 20

func readonlyWritePaths() []readonlyWritePath {
	page := func(t *testing.T) []byte { return alignedBuffer(t, rootUblkBlock, 0xa5) }
	return []readonlyWritePath{
		{"write", false, func(t *testing.T, fd int) error {
			_, err := unix.Pwrite(fd, page(t), roWriteOff)
			return errors.Join(err, unix.Fsync(fd))
		}},
		{"O_DIRECT write", true, func(t *testing.T, fd int) error {
			_, err := unix.Pwrite(fd, page(t), roWriteOff)
			return err
		}},
		{"io_uring write", true, func(t *testing.T, fd int) error {
			refusal, setup := uringWrite(fd, page(t), roWriteOff)
			if setup != nil {
				t.Fatalf("the io_uring path did not run: %v", setup)
			}
			return refusal
		}},
		{"shared writable mmap", false, func(t *testing.T, fd int) error {
			m, err := unix.Mmap(fd, roWriteOff, rootUblkBlock, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			if err != nil {
				return fmt.Errorf("mmap: %w", err)
			}
			copy(m, page(t))
			err = unix.Msync(m, unix.MS_SYNC)
			return errors.Join(err, unix.Munmap(m), unix.Fsync(fd))
		}},
		{"fallocate zero range", false, func(t *testing.T, fd int) error {
			return unix.Fallocate(fd, unix.FALLOC_FL_ZERO_RANGE|unix.FALLOC_FL_KEEP_SIZE, roWriteOff, 1<<20)
		}},
		{"fallocate punch hole", false, func(t *testing.T, fd int) error {
			return unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, roWriteOff, 1<<20)
		}},
		{"BLKDISCARD", false, func(t *testing.T, fd int) error { return blockRangeIoctl(fd, unix.BLKDISCARD, roWriteOff, 1<<20) }},
		{"BLKZEROOUT", false, func(t *testing.T, fd int) error { return blockRangeIoctl(fd, unix.BLKZEROOUT, roWriteOff, 1<<20) }},
		{"BLKSECDISCARD", false, func(t *testing.T, fd int) error { return blockRangeIoctl(fd, unix.BLKSECDISCARD, roWriteOff, 1<<20) }},
		{"write after BLKROSET 0", true, func(t *testing.T, fd int) error {
			zero := int32(0)
			if err := ioctlPointer(fd, unix.BLKROSET, unsafe.Pointer(&zero)); err != nil {
				t.Logf("BLKROSET 0: %s", errnoName(err))
			}
			ro, err := unix.IoctlGetInt(fd, unix.BLKROGET)
			t.Logf("BLKROGET after BLKROSET 0: %d %v", ro, err)
			_, werr := unix.Pwrite(fd, page(t), roWriteOff)
			one := int32(1)
			_ = ioctlPointer(fd, unix.BLKROSET, unsafe.Pointer(&one))
			return werr
		}},
	}
}

// TestRootReadonlyBlockWritesRefused (R3): with a writable and two readonly publications
// of one volume, every write-class entry point of the spec, on each readonly
// publication opened for writing as root, leaves the volume's checksum unchanged. The
// errno is logged, not asserted (the kernel's or the daemon handler's refusal).
func TestRootReadonlyBlockWritesRefused(t *testing.T) {
	r := newUblkRoot(t, "pod-w", "pod-1", "pod-2")
	r.must("stage", r.stageVolume())
	r.must("writable publish", r.publish("pod-w", false))
	r.must("first readonly publish", r.publish("pod-1", true))
	r.must("second readonly publish", r.publish("pod-2", true))
	r.checkBlockStates("pod-1", "pod-2")

	// A non-zero volume, so that a zeroing, discarding or punching path would show.
	fill := alignedBuffer(t, 1<<20, 0x5a)
	for off := int64(0); off < rootUblkSize; off += int64(len(fill)) {
		r.must("fill the volume", directIO(r.targets["pod-w"], true, fill, off))
	}
	want := r.volumeSum()
	for _, pod := range []string{"pod-1", "pod-2"} {
		for _, w := range readonlyWritePaths() {
			flags := unix.O_RDWR | unix.O_CLOEXEC
			if w.direct {
				flags |= unix.O_DIRECT
			}
			fd, err := unix.Open(r.targets[pod], flags, 0)
			if err != nil {
				t.Fatalf("%s: a write open as root of %s was refused, so the path did not run: %s", w.name, pod, errnoName(err))
			}
			refusal := w.write(t, fd)
			if err := unix.Close(fd); err != nil {
				t.Logf("%s on %s: close: %s", w.name, pod, errnoName(err))
			}
			t.Logf("%s through %s: %s", w.name, pod, errnoName(refusal))
			if got := r.volumeSum(); got != want {
				t.Errorf("%s through %s changed the volume", w.name, pod)
				want = got
			}
		}
	}
	r.checkBlockStates("pod-1", "pod-2")
	if got := directRead(t, r.targets["pod-1"], roWriteOff, rootUblkBlock); !bytes.Equal(got, fill[:rootUblkBlock]) {
		t.Errorf("an O_DIRECT read through pod-1 no longer returns the volume")
	}
}

// TestRootReadonlyBlockTwoDevicesAndCoherence (R1, R2, R14): two readonly publications
// bind two distinct read-only devices over the stage's unchanged attachment; writes
// through the writable publication (O_DIRECT, and buffered plus fsync) are read by each
// readonly one with O_DIRECT; the volume device stays read-write throughout; unpublishing
// one readonly publication leaves the other.
func TestRootReadonlyBlockTwoDevicesAndCoherence(t *testing.T) {
	r := newUblkRoot(t, "pod-w", "pod-1", "pod-2")
	r.must("stage", r.stageVolume())
	before := r.attachment()
	r.must("writable publish", r.publish("pod-w", false))
	r.must("first readonly publish", r.publish("pod-1", true))
	r.must("second readonly publish", r.publish("pod-2", true))
	r.checkBlockStates("pod-1", "pod-2")
	_, stage := r.stageDevice()
	a, b := r.readonlyRecord("pod-1"), r.readonlyRecord("pod-2")
	if a.Key == b.Key || a.Rdev == b.Rdev || a.Rdev == *stage.DeviceRdev || b.Rdev == *stage.DeviceRdev || r.boundRdev("pod-w") != *stage.DeviceRdev {
		t.Fatalf("devices: pod-1 %+v, pod-2 %+v, stage %s, writable bound %s", a, b, *stage.DeviceRdev, r.boundRdev("pod-w"))
	}
	if got := r.readonlyDevices(); len(got) != 2 {
		t.Fatalf("read-only ublk devices: %v", got)
	}
	if after := r.attachment(); after != before || a.AttachGeneration != before.Generation || a.DaemonInstance != before.Instance {
		t.Fatalf("serving read-only devices changed the attachment: %+v -> %+v (%+v)", before, after, a)
	}

	// Buffered reads through pod-1 before the writes: its own page cache may lag (R14).
	cached := make([]byte, rootUblkBlock)
	if f, err := os.Open(r.targets["pod-1"]); err == nil {
		_, _ = f.ReadAt(cached, 8<<20)
		_ = f.Close()
	}
	direct := pattern(t, "O_DIRECT", 1<<20)
	r.must("O_DIRECT write", directIO(r.targets["pod-w"], true, direct, 1<<20))
	buffered := pattern(t, "buffered", 8<<20)
	w, err := os.OpenFile(r.targets["pod-w"], os.O_WRONLY, 0)
	r.must("open writable publication", err)
	_, err = w.WriteAt(buffered, 8<<20)
	r.must("buffered write and fsync", errors.Join(err, w.Sync(), w.Close()))
	for _, pod := range []string{"pod-1", "pod-2"} {
		if got := directRead(t, r.targets[pod], 1<<20, len(direct)); !bytes.Equal(got, direct) {
			t.Errorf("%s: O_DIRECT read missed the O_DIRECT write", pod)
		}
		if got := directRead(t, r.targets[pod], 8<<20, len(buffered)); !bytes.Equal(got, buffered) {
			t.Errorf("%s: O_DIRECT read missed the fsynced buffered write", pod)
		}
	}
	if f, err := os.Open(r.targets["pod-1"]); err == nil {
		_, _ = f.ReadAt(cached, 8<<20)
		_ = f.Close()
		t.Logf("a buffered read through pod-1 after the write saw it: %v (may lag, R14; not asserted)", bytes.Equal(cached, buffered[:rootUblkBlock]))
	}
	r.checkBlockStates("pod-1", "pod-2")

	r.must("unpublish pod-1", r.unpublish("pod-1"))
	if _, found := r.record(r.targets["pod-1"]); found {
		t.Fatal("pod-1's record survived its unpublish")
	}
	if _, err := os.Stat("/sys/dev/block/" + a.Rdev); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pod-1's read-only device %s survived its unpublish: %v", a.Rdev, err)
	}
	if got := r.readonlyDevices(); len(got) != 1 || r.readonlyRecord("pod-2") != b {
		t.Fatalf("after unpublishing pod-1: devices %v, pod-2 %+v", got, r.readonlyRecord("pod-2"))
	}
	r.checkBlockStates("pod-2")
	if got := directRead(t, r.targets["pod-2"], 1<<20, len(direct)); !bytes.Equal(got, direct) {
		t.Error("pod-2 no longer reads the volume after pod-1's unpublish")
	}
	r.must("pod-2 exact retry", r.publish("pod-2", true))
	if after := r.attachment(); after != before {
		t.Fatalf("the attachment changed: %+v -> %+v", before, after)
	}

	r.must("unpublish pod-2", r.unpublish("pod-2"))
	r.must("unpublish pod-w", r.unpublish("pod-w"))
	r.must("unstage", r.unstage())
	r.checkNothingLeft()
}

// TestRootReadonlyBlockCrashAndCleanup (R7, R9, R11): the plugin stops before the key is
// durable, after the daemon made a device whose reply was lost, and after the bind before
// ready; each restart from the durable store ends in one ready device per publication: a
// publish that crashed after the daemon made its device is bound, after the restart, to that
// same disk (with the recorded key resumed, so no second device), and a created device is
// found by its recorded identity, never asked for again. A ready device survives a restart.
// After both unpublishes and the unstage, no mount and no read-only device remain.
func TestRootReadonlyBlockCrashAndCleanup(t *testing.T) {
	r := newUblkRoot(t, "pod-w", "pod-1", "pod-2")
	r.must("stage", r.stageVolume())
	r.must("writable publish", r.publish("pod-w", false))
	devices := func(want int) {
		t.Helper()
		if got := r.readonlyDevices(); len(got) != want {
			t.Fatalf("read-only ublk devices %v, want %d", got, want)
		}
	}
	// crashAt stops pod's readonly publish at fault, checks what was recorded and which
	// read-only disks the crashed publish made (none before the key is durable, else one),
	// restarts the plugin and publishes again, bound to that disk if one was made, and
	// returns the events since the restart.
	crashAt := func(pod string, fault seamFault, state readonlyDeviceState) []string {
		t.Helper()
		before := r.readonlyDevices()
		r.p.fault, r.p.fired, r.p.seen = fault, false, nil
		if err := r.publish(pod, true); err == nil || !r.p.fired {
			t.Fatalf("%s: publish at %v: %v (fired %v)", pod, fault, err, r.p.fired)
		}
		var made []string
		for _, d := range r.readonlyDevices() {
			if !slices.Contains(before, d) {
				made = append(made, d)
			}
		}
		want := 1
		if state == "" {
			want = 0
		}
		if len(made) != want {
			t.Fatalf("%s: the publish crashed at %v made read-only disks %v, want %d", pod, fault, made, want)
		}
		rec, _ := r.record(r.targets[pod])
		if d := rec.ReadonlyDevice; state == "" && d != nil || state != "" && (d == nil || d.State != state) {
			t.Fatalf("%s: recorded at %v: %+v", pod, fault, d)
		}
		r.restart()
		m := len(r.p.events)
		r.must(pod+" publish after restart", r.publish(pod, true))
		after := r.readonlyRecord(pod)
		if state != "" && after.Key != rec.ReadonlyDevice.Key {
			t.Fatalf("%s: the recorded key was not resumed", pod)
		}
		for _, d := range made {
			b, err := os.ReadFile(filepath.Join("/sys/block", d, "dev"))
			if err != nil {
				t.Fatalf("%s: the crashed publish's disk %s: %v", pod, d, err)
			}
			if got := r.boundRdev(pod); got != strings.TrimSpace(string(b)) || after.Rdev != got {
				t.Fatalf("%s: bound to %s (recorded %s), not %s (%s), the disk the crashed publish made", pod, got, after.Rdev, d, bytes.TrimSpace(b))
			}
		}
		return r.p.events[m:]
	}

	crashAt("pod-1", seamFault{event: "state.readonly:intent", nth: 1}, "")
	devices(1)
	crashAt("pod-2", seamFault{event: "dp.attach-ro", nth: 1, after: true}, readonlyIntent)
	devices(2) // pod-2 is bound to the disk the lost reply named, its recorded key resumed: no second device
	r.must("unpublish pod-2", r.unpublish("pod-2"))
	devices(1)
	if events := crashAt("pod-2", seamFault{event: "state.replace:ready", nth: 1}, readonlyCreated); slices.Contains(events, "dp.attach-ro") {
		t.Fatalf("a created device was asked for again by key: %v", events)
	}
	devices(2)
	r.checkBlockStates("pod-1", "pod-2")

	// A ready device survives a plugin restart: an exact retry finds it by its recorded
	// identity and creates or binds nothing.
	a, b := r.readonlyRecord("pod-1"), r.readonlyRecord("pod-2")
	r.restart()
	m := len(r.p.events)
	r.must("pod-1 retry after restart", r.publish("pod-1", true))
	r.must("pod-2 retry after restart", r.publish("pod-2", true))
	if events := r.p.events[m:]; slices.Contains(events, "dp.attach-ro") || slices.Contains(events, "ops.bind") {
		t.Fatalf("ready retries after restart: %v", events)
	}
	if r.readonlyRecord("pod-1") != a || r.readonlyRecord("pod-2") != b || r.boundRdev("pod-1") != a.Rdev || r.boundRdev("pod-2") != b.Rdev {
		t.Fatal("a ready device changed across the restart")
	}
	devices(2)

	r.must("unpublish pod-1", r.unpublish("pod-1"))
	r.must("unpublish pod-2", r.unpublish("pod-2"))
	r.must("unpublish pod-w", r.unpublish("pod-w"))
	r.must("unstage", r.unstage())
	r.checkNothingLeft()
}

// The root tests refuse to start a data plane unless /run is on the harness's tmpfs: the
// image root it chroots into, not the host's /run or a tmpfs over it (R5-L3).
func TestHarnessPrivateRunAcceptsOnlyTheHarnessTmpfs(t *testing.T) {
	m := func(path, fstype, source string) MountEntry {
		return MountEntry{Path: path, FSType: fstype, Source: source}
	}
	harness := m("/", "tmpfs", rootUblkRunSource)
	for name, c := range map[string]struct {
		entries []MountEntry
		ok      bool
	}{
		"the harness's image root":            {[]MountEntry{harness, m("/proc", "proc", "proc"), m("/sys", "sysfs", "sysfs"), m("/dev", "devtmpfs", "udev")}, true},
		"a host root":                         {[]MountEntry{m("/", "ext4", "/dev/sda1")}, false},
		"a host /run tmpfs":                   {[]MountEntry{m("/", "ext4", "/dev/sda1"), m("/run", "tmpfs", "tmpfs")}, false},
		"another mount over /run":             {[]MountEntry{harness, m("/run", "tmpfs", "tmpfs")}, false},
		"the harness's source on /run itself": {[]MountEntry{m("/", "ext4", "/dev/sda1"), m("/run", "tmpfs", rootUblkRunSource)}, true},
		"a mount stacked on the harness's":    {[]MountEntry{harness, m("/", "tmpfs", "other")}, false},
		"a mount beside /run only":            {[]MountEntry{harness, m("/running", "tmpfs", "tmpfs"), m("/run2", "ext4", "/dev/sdb")}, true},
		"not the harness's fstype":            {[]MountEntry{m("/", "ramfs", rootUblkRunSource)}, false},
		"no mount at all":                     {nil, false},
	} {
		if err := harnessPrivateRun(MountTable{Entries: c.entries}); (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok %v", name, err, c.ok)
		}
	}
}
