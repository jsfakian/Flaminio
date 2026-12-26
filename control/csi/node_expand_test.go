//go:build linux

package csi

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

// Node expansion (docs/issues/70, S7, S8) on node_ownership_test.go's harness: the real
// records, with a simulated kernel and daemon. The tools' own part is in mount_linux_test.go.

const fakeDeviceSize = 1 << 30 // newFakeKernel's volumes

func expandRequest(v testVolume) *csi.NodeExpandVolumeRequest {
	return &csi.NodeExpandVolumeRequest{VolumeId: v.id, VolumePath: v.target, StagingTargetPath: v.stage, VolumeCapability: v.capability(),
		CapacityRange: &csi.CapacityRange{RequiredBytes: fakeDeviceSize}}
}

func readerOnly(vc *csi.VolumeCapability) *csi.VolumeCapability {
	vc.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	return vc
}

// expandHarness has a filesystem and a block volume, staged and published.
func expandHarness(t *testing.T) (s *seamHarness, fs, block testVolume) {
	s = newSeamHarness(t)
	fs, block = s.volume("pvc-1", false), s.volume("pvc-b", true)
	for _, v := range []testVolume{fs, block} {
		wantCode(t, "stage", s.stage(v), codes.OK)
		wantCode(t, "publish", s.publish(v), codes.OK)
	}
	return s, fs, block
}

func (s *seamHarness) stageReaderOnly(v testVolume) {
	s.t.Helper()
	_, err := s.node.NodeStageVolume(s.ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: readerOnly(v.capability())})
	wantCode(s.t, "reader-only stage", err, codes.OK)
}

func TestNodeExpand(t *testing.T) {
	const grownSize = fakeDeviceSize + 4096 // only a size read after the work can be this
	for name, c := range map[string]struct {
		request func(s *seamHarness, fs, block testVolume) *csi.NodeExpandVolumeRequest
		grows   string // the volume whose filesystem grows
	}{
		"filesystem": {func(_ *seamHarness, fs, _ testVolume) *csi.NodeExpandVolumeRequest { return expandRequest(fs) }, "pvc-1"},
		"no capacity range": {func(_ *seamHarness, fs, _ testVolume) *csi.NodeExpandVolumeRequest {
			r := expandRequest(fs)
			r.CapacityRange = nil
			return r
		}, "pvc-1"},
		"publication leads to its stage": {func(_ *seamHarness, fs, _ testVolume) *csi.NodeExpandVolumeRequest {
			r := expandRequest(fs)
			r.StagingTargetPath = ""
			return r
		}, "pvc-1"},
		"stage as the volume path": {func(_ *seamHarness, fs, _ testVolume) *csi.NodeExpandVolumeRequest {
			r := expandRequest(fs)
			r.VolumePath, r.StagingTargetPath = fs.stage, ""
			return r
		}, "pvc-1"},
		// kubelet's request for a block volume (decisions, point 23).
		"block by its device path": {func(_ *seamHarness, _, block testVolume) *csi.NodeExpandVolumeRequest {
			r := expandRequest(block)
			r.VolumePath = "/dev/ublkb1"
			return r
		}, ""},
		"block publication": {func(_ *seamHarness, _, block testVolume) *csi.NodeExpandVolumeRequest {
			r := expandRequest(block)
			r.StagingTargetPath = ""
			return r
		}, ""},
		"reader-only block": {func(s *seamHarness, _, _ testVolume) *csi.NodeExpandVolumeRequest {
			v := s.volume("pvc-r", true)
			s.stageReaderOnly(v)
			r := expandRequest(v)
			r.VolumeCapability = readerOnly(blockCap())
			return r
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, fs, block := expandHarness(t)
			other := s.volume("pvc-2", false)
			wantCode(t, "stage of another volume", s.stage(other), codes.OK)
			req, want := c.request(s, fs, block), int64(fakeDeviceSize)
			if c.grows != "" {
				s.kernel.sizeAfterGrow, want = grownSize, grownSize
			}
			for i := range 2 { // a repeat runs the tool again (S8)
				m := s.mark()
				resp, err := s.node.NodeExpandVolume(s.ctx, req)
				if err != nil || resp.GetCapacityBytes() != want {
					t.Fatalf("got %v %v, want %d bytes", resp, err, want)
				}
				var muts []string
				if c.grows != "" {
					muts = []string{"ops.grow"}
					if g := s.kernel.grown; len(g) != i+1 || g[i].Volume != c.grows || g[i].Rdev != s.daemon.entries[c.grows].id.Rdev {
						t.Fatalf("grown %+v, want %s's device", g, c.grows)
					}
				}
				if got := s.mutations(m); !slices.Equal(got, muts) {
					t.Fatalf("effects %v, want %v", got, muts)
				}
			}
			s.checkNoLeakedPins()
		})
	}
}

// Every refusal runs no tool and changes nothing.
func TestNodeExpandRefusals(t *testing.T) {
	type request = *csi.NodeExpandVolumeRequest
	for name, c := range map[string]struct {
		block  bool
		change func(s *seamHarness, v testVolume, r request)
		want   codes.Code
		text   string
	}{
		"bad volume id":        {change: func(_ *seamHarness, _ testVolume, r request) { r.VolumeId = "pvc 1" }, want: codes.InvalidArgument},
		"no volume path":       {change: func(_ *seamHarness, _ testVolume, r request) { r.VolumePath = "" }, want: codes.InvalidArgument},
		"no capability":        {change: func(_ *seamHarness, _ testVolume, r request) { r.VolumeCapability = nil }, want: codes.InvalidArgument},
		"xfs requested":        {change: func(_ *seamHarness, _ testVolume, r request) { r.VolumeCapability = mountCap("xfs") }, want: codes.InvalidArgument},
		"negative size":        {change: func(_ *seamHarness, _ testVolume, r request) { r.CapacityRange.RequiredBytes = -1 }, want: codes.InvalidArgument},
		"negative limit":       {change: func(_ *seamHarness, _ testVolume, r request) { r.CapacityRange.LimitBytes = -1 }, want: codes.InvalidArgument},
		"size above the limit": {change: func(_ *seamHarness, _ testVolume, r request) { r.CapacityRange.LimitBytes = 1 }, want: codes.InvalidArgument},
		"noncanonical stage":   {change: func(_ *seamHarness, v testVolume, r request) { r.StagingTargetPath = v.stage + "/." }, want: codes.InvalidArgument},
		"noncanonical volume path": {change: func(_ *seamHarness, v testVolume, r request) {
			r.StagingTargetPath, r.VolumePath = "", v.target+"/."
		}, want: codes.InvalidArgument},
		"another volume's stage": {change: func(s *seamHarness, _ testVolume, r request) {
			r.StagingTargetPath = s.volume("pvc-2", false).stage
		}, want: codes.InvalidArgument},
		"another volume's publication": {change: func(s *seamHarness, _ testVolume, r request) {
			o := s.volume("pvc-2", false)
			wantCode(t, "stage", s.stage(o), codes.OK)
			wantCode(t, "publish", s.publish(o), codes.OK)
			r.StagingTargetPath, r.VolumePath = "", o.target
		}, want: codes.NotFound},
		"unowned volume path": {change: func(_ *seamHarness, v testVolume, r request) {
			r.StagingTargetPath, r.VolumePath = "", v.target+"-other"
		}, want: codes.NotFound, text: "pvc-1 is not staged on this node"},
		"block device path without its stage": {block: true, change: func(_ *seamHarness, _ testVolume, r request) {
			r.StagingTargetPath, r.VolumePath = "", "/dev/ublkb1"
		}, want: codes.NotFound},
		"unstaged": {change: func(s *seamHarness, v testVolume, _ request) {
			wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
			wantCode(t, "unstage", s.unstage(v), codes.OK)
		}, want: codes.NotFound},
		"stage not ready": {change: func(s *seamHarness, _ testVolume, r request) {
			o := s.volume("pvc-2", false)
			s.p.errs["ops.mount"] = errInjected
			wantCode(t, "failed stage", s.stage(o), codes.Internal)
			r.VolumeId, r.StagingTargetPath = o.id, o.stage
		}, want: codes.NotFound},
		"publication not ready": {change: func(s *seamHarness, v testVolume, r request) {
			wantCode(t, "unpublish", s.unpublish(v, v.target), codes.OK)
			s.p.errs["ops.bind"] = errInjected
			wantCode(t, "failed publish", s.publish(v), codes.Internal)
			r.StagingTargetPath = ""
		}, want: codes.NotFound},
		"stage of a previous boot": {change: func(s *seamHarness, _ testVolume, _ request) { s.reboot() }, want: codes.NotFound},
		"device too small": {change: func(_ *seamHarness, _ testVolume, r request) { r.CapacityRange.RequiredBytes++ }, want: codes.FailedPrecondition,
			text: "pvc-1's device is 1073741824 bytes, 1073741825 needed: unstage and stage it again (offline expansion)"},
		"block device too small": {block: true, change: func(_ *seamHarness, _ testVolume, r request) { r.CapacityRange.RequiredBytes++ }, want: codes.FailedPrecondition,
			text: "unstage and stage it again"},
		"readonly stage": {change: func(s *seamHarness, _ testVolume, r request) {
			o := s.volume("pvc-2", false)
			s.stageReaderOnly(o)
			r.VolumeId, r.StagingTargetPath, r.VolumeCapability = o.id, o.stage, readerOnly(mountCap("ext4"))
		}, want: codes.FailedPrecondition, text: "readonly"},
		"block capability of a filesystem": {change: func(_ *seamHarness, _ testVolume, r request) { r.VolumeCapability = blockCap() }, want: codes.FailedPrecondition, text: "capability"},
		"filesystem capability of a block": {block: true, change: func(_ *seamHarness, _ testVolume, r request) { r.VolumeCapability = mountCap("") }, want: codes.FailedPrecondition, text: "capability"},
		"another access mode":              {change: func(_ *seamHarness, _ testVolume, r request) { readerOnly(r.VolumeCapability) }, want: codes.FailedPrecondition, text: "capability"},
		"other mount flags": {change: func(_ *seamHarness, _ testVolume, r request) {
			r.VolumeCapability.GetMount().MountFlags = []string{"noatime"}
		}, want: codes.FailedPrecondition, text: "capability"},
		"lost mount":                 {change: func(s *seamHarness, v testVolume, _ request) { delete(s.kernel.mounts, v.stage) }, want: codes.FailedPrecondition, text: "lost its recorded mount"},
		"another filesystem":         {change: changeStageMount(func(e *MountEntry) { e.FSType = "xfs" }), want: codes.FailedPrecondition, text: "does not explain"},
		"another device's mount":     {change: changeStageMount(func(e *MountEntry) { e.Device.Minor++ }), want: codes.FailedPrecondition, text: "does not explain"},
		"filesystem turned readonly": {change: changeStageMount(func(e *MountEntry) { e.SuperOptions = []string{"ro"} }), want: codes.FailedPrecondition, text: "does not explain"},
		"device lifetime ended":      {change: func(s *seamHarness, _ testVolume, _ request) { s.daemon.restart() }, want: codes.FailedPrecondition, text: "lifetime"},
		"another device lifetime": {change: func(s *seamHarness, _ testVolume, _ request) {
			s.sdp.rewrite = func(st operationStatus, err error) (operationStatus, error) {
				st.Identity.Diskseq++
				return st, err
			}
		}, want: codes.FailedPrecondition, text: "lifetime"},
		"device changed while opened": {change: func(s *seamHarness, _ testVolume, _ request) {
			calls := 0
			s.sdp.rewrite = func(st operationStatus, err error) (operationStatus, error) {
				if calls++; calls == 2 {
					st.Identity.Generation++
				}
				return st, err
			}
		}, want: codes.Unavailable},
		"unreadable size": {change: func(s *seamHarness, _ testVolume, _ request) { s.p.errs["ops.size"] = errInjected }, want: codes.Internal},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, block := expandHarness(t)
			if c.block {
				v = block
			}
			r := expandRequest(v)
			c.change(s, v, r)
			m := s.mark()
			resp, err := s.node.NodeExpandVolume(s.ctx, r)
			wantCode(t, name, err, c.want)
			if resp != nil || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("got %v %v, want %q", resp, err, c.text)
			}
			// mutations has mkfs, mount and resize2fs; blkid is the other tool.
			if got := s.mutations(m); len(got) != 0 || slices.Contains(s.since(m), "ops.probe") || len(s.kernel.grown) != 0 {
				t.Fatalf("a refusal had effects: %v", s.since(m))
			}
			s.checkNoLeakedPins()
		})
	}
	if _, err := (&Node{}).NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{}); !errors.Is(err, errNoLifecycle) {
		t.Fatalf("without a lifecycle: %v", err)
	}
}

func changeStageMount(change func(*MountEntry)) func(*seamHarness, testVolume, *csi.NodeExpandVolumeRequest) {
	return func(s *seamHarness, v testVolume, _ *csi.NodeExpandVolumeRequest) {
		ev := s.kernel.mounts[v.stage]
		change(&ev.Entry)
		s.kernel.mounts[v.stage] = ev
	}
}

// A failed tool is Internal, an interrupted one says so; neither changes the stage, and a
// retry grows it.
func TestNodeExpandToolFailures(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want codes.Code
	}{
		"exit":     {errors.New("resize2fs exit 1"), codes.Internal},
		"deadline": {errors.Join(errors.New(toolResize), context.DeadlineExceeded), codes.DeadlineExceeded},
		"canceled": {errors.Join(errors.New(toolResize), context.Canceled), codes.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			s, v, _ := expandHarness(t)
			before, _ := s.owner(v.stage)
			s.p.errs["ops.grow"] = c.err
			_, err := s.node.NodeExpandVolume(s.ctx, expandRequest(v))
			wantCode(t, name, err, c.want)
			if !strings.Contains(err.Error(), c.err.Error()) {
				t.Fatalf("%v hides the tool's report", err)
			}
			if after, _ := s.owner(v.stage); !reflect.DeepEqual(before, after) {
				t.Fatalf("record changed: %+v, was %+v", after, before)
			}
			delete(s.p.errs, "ops.grow")
			_, err = s.node.NodeExpandVolume(s.ctx, expandRequest(v))
			wantCode(t, "retry", err, codes.OK)
			s.checkNoLeakedPins()
		})
	}
}

// A tool that outlives its cancellation (a device whose chunk no replica serves) keeps the
// node's lock: its RPC answers only once it returned, and the volume's unstage waits.
func TestNodeToolIgnoringCancellationKeepsTheLock(t *testing.T) {
	for event, call := range map[string]func(context.Context, *seamHarness, testVolume) error{
		"ops.grow": func(ctx context.Context, s *seamHarness, v testVolume) error {
			_, err := s.node.NodeExpandVolume(ctx, expandRequest(v))
			return err
		},
		"ops.probe": func(ctx context.Context, s *seamHarness, v testVolume) error {
			_, err := s.node.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: v.id, StagingTargetPath: v.stage, VolumeCapability: v.capability()})
			return err
		},
	} {
		t.Run(event, func(t *testing.T) {
			s := newSeamHarness(t)
			v := s.volume("pvc-1", false)
			wantCode(t, "stage", s.stage(v), codes.OK)
			if event == "ops.probe" { // a normal stage, which probes before its mount
				wantCode(t, "unstage", s.unstage(v), codes.OK)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			s.p.hooks[event] = func() {
				close(entered)
				<-release
			}
			s.p.errs[event] = context.Canceled
			ctx, cancel := context.WithCancel(s.ctx)
			defer cancel()
			called, unstaged := make(chan error, 1), make(chan error, 1)
			go func() { called <- call(ctx, s, v) }()
			select {
			case <-entered:
			case err := <-called:
				t.Fatalf("the tool never ran: %v", err)
			}
			mark := s.mark()
			go func() { unstaged <- s.unstage(v) }()
			cancel()
			time.Sleep(20 * time.Millisecond)
			select {
			case err := <-called:
				t.Fatalf("answered while its tool ran: %v", err)
			case err := <-unstaged:
				t.Fatalf("unstage ran beside the tool: %v", err)
			default:
			}
			if got := s.since(mark); len(got) != 0 {
				t.Fatalf("effects beside the tool: %v", got)
			}
			close(release)
			if err := <-called; err == nil {
				t.Fatal("an interrupted tool succeeded")
			}
			wantCode(t, "unstage", <-unstaged, codes.OK)
			s.checkNoLeakedPins()
		})
	}
}

func TestNodeAdvertisesExpansion(t *testing.T) {
	resp, err := (&Node{}).NodeGetCapabilities(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []csi.NodeServiceCapability_RPC_Type
	for _, c := range resp.GetCapabilities() {
		got = append(got, c.GetRpc().GetType())
	}
	if want := []csi.NodeServiceCapability_RPC_Type{csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER, csi.NodeServiceCapability_RPC_EXPAND_VOLUME}; !slices.Equal(got, want) {
		t.Fatalf("capabilities %v, want %v", got, want)
	}
}
