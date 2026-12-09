package csi

import (
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"github.com/flaminio/flaminio/meta/domain"
)

func modeCap(mode csi.VolumeCapability_AccessMode_Mode, block bool, flags ...string) *csi.VolumeCapability {
	vc := &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode}}
	if block {
		vc.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	} else {
		vc.AccessType = &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: flags}}
	}
	return vc
}

// The supported single-node table: modes 1, 2, 6 and 7 for block and filesystem; every
// other mode, including unknown values, is InvalidArgument.
func TestNormalizeCapabilityModeTable(t *testing.T) {
	supported := map[csi.VolumeCapability_AccessMode_Mode]bool{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:        true,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:   true,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER: true,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:  true,
	}
	for mode := csi.VolumeCapability_AccessMode_Mode(0); mode <= 8; mode++ {
		for _, block := range []bool{false, true} {
			c, ro, err := normalizeCapability(modeCap(mode, block), false)
			if !supported[mode] {
				wantCode(t, mode.String(), err, codes.InvalidArgument)
				continue
			}
			if err != nil || c.AccessMode != uint32(mode) {
				t.Fatalf("%s block=%v: %+v %v", mode, block, c, err)
			}
			if ro != (mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY) {
				t.Fatalf("%s block=%v: effective readonly %v", mode, block, ro)
			}
		}
	}
	_, _, err := normalizeCapability(modeCap(99, false), false)
	wantCode(t, "unknown mode value", err, codes.InvalidArgument)
	_, _, err = normalizeCapability(&csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}, false)
	wantCode(t, "no access mode", err, codes.InvalidArgument)
}

func TestNormalizeCapabilityCanonicalForm(t *testing.T) {
	writer := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, x := range []struct {
		name     string
		vc       *csi.VolumeCapability
		readonly bool
		want     ownerCapability
		wantRO   bool
	}{
		{"block", modeCap(writer, true), false, ownerCapability{AccessType: "block", AccessMode: 1, FSType: "", Flags: []string{}}, false},
		{"block readonly", modeCap(writer, true), true, ownerCapability{AccessType: "block", AccessMode: 1, FSType: "", Flags: []string{}}, true},
		{"fs default", mountCap(""), false, ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}, false},
		{"fs ext4", mountCap("ext4"), false, ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}, false},
		{"sorted unique", modeCap(writer, false, "noexec", "nosuid", "noexec", "nodiratime", "noatime"), false,
			ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"noatime", "nodev", "nodiratime", "noexec", "nosuid"}}, false},
		{"ro flag", modeCap(writer, false, "ro"), false, ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid", "ro"}}, true},
		{"rw flag", modeCap(writer, false, "rw", "strictatime"), false, ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid", "rw", "strictatime"}}, false},
		{"request readonly", modeCap(writer, false, "relatime"), true, ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid", "relatime"}}, true},
		{"reader-only block", modeCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, true), false, ownerCapability{AccessType: "block", AccessMode: 2, FSType: "", Flags: []string{}}, true},
	} {
		c, ro, err := normalizeCapability(x.vc, x.readonly)
		if err != nil || ro != x.wantRO || c.AccessType != x.want.AccessType || c.AccessMode != x.want.AccessMode || c.FSType != x.want.FSType || !slices.Equal(c.Flags, x.want.Flags) || c.Flags == nil {
			t.Fatalf("%s: got %+v ro=%v %v, want %+v ro=%v", x.name, c, ro, err, x.want, x.wantRO)
		}
		if err := c.validate(ro); err != nil {
			t.Fatalf("%s: the store refuses the normalized value: %v", x.name, err)
		}
		// Idempotence: the normalized value, fed back as a request, normalizes to itself.
		again := modeCap(csi.VolumeCapability_AccessMode_Mode(c.AccessMode), c.AccessType == "block", c.Flags...)
		c2, ro2, err := normalizeCapability(again, ro)
		if err != nil || ro2 != ro || c2.AccessType != c.AccessType || c2.FSType != c.FSType || !slices.Equal(c2.Flags, c.Flags) {
			t.Fatalf("%s: renormalized to %+v ro=%v %v", x.name, c2, ro2, err)
		}
	}
}

func TestNormalizeCapabilityRefusals(t *testing.T) {
	writer := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	reader := csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	for _, x := range []struct {
		name     string
		vc       *csi.VolumeCapability
		readonly bool
	}{
		{"nil", nil, false},
		{"no access type", &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: writer}}, false},
		{"xfs", mountCap("xfs"), false},
		{"EXT4", mountCap("EXT4"), false},
		{"mount group", &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: writer},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{VolumeMountGroup: "1000"}}}, false},
		{"comma", modeCap(writer, false, "ro,noexec"), false},
		{"newline", modeCap(writer, false, "noexec\n"), false},
		{"nul", modeCap(writer, false, "noexec\x00"), false},
		{"space", modeCap(writer, false, " noexec"), false},
		{"empty flag", modeCap(writer, false, ""), false},
		{"case", modeCap(writer, false, "NOEXEC"), false},
		{"unknown flag", modeCap(writer, false, "discard"), false},
		{"option value", modeCap(writer, false, "errors=remount-ro"), false},
		{"suid", modeCap(writer, false, "suid"), false},
		{"ro and rw", modeCap(writer, false, "ro", "rw"), false},
		{"two atime", modeCap(writer, false, "noatime", "relatime"), false},
		{"atime and strict", modeCap(writer, false, "strictatime", "noatime"), false},
		{"rw readonly request", modeCap(writer, false, "rw"), true},
		{"rw reader-only", modeCap(reader, false, "rw"), false},
	} {
		_, _, err := normalizeCapability(x.vc, x.readonly)
		wantCode(t, x.name, err, codes.InvalidArgument)
	}
}

func TestRequestProfile(t *testing.T) {
	multi := csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
	for _, x := range []struct {
		name string
		caps []*csi.VolumeCapability
		want domain.UseProfile
		code codes.Code
	}{
		{"none", nil, domain.UseProfileUnknown, codes.InvalidArgument},
		{"block", []*csi.VolumeCapability{blockCap(), modeCap(multi, true)}, domain.UseProfileRaw, codes.OK},
		{"fs default and explicit ext4 agree", []*csi.VolumeCapability{mountCap(""), mountCap("ext4"), modeCap(multi, false, "noexec")}, domain.UseProfileExt4, codes.OK},
		{"mixed block and fs", []*csi.VolumeCapability{blockCap(), mountCap("")}, domain.UseProfileUnknown, codes.InvalidArgument},
		{"mixed fs and block", []*csi.VolumeCapability{mountCap(""), blockCap()}, domain.UseProfileUnknown, codes.InvalidArgument},
		{"one invalid", []*csi.VolumeCapability{mountCap(""), mountCap("xfs")}, domain.UseProfileUnknown, codes.InvalidArgument},
	} {
		got, err := requestProfile(x.caps)
		wantCode(t, x.name, err, x.code)
		if got != x.want {
			t.Fatalf("%s: profile %v, want %v", x.name, got, x.want)
		}
	}
}

func TestCheckPublicationModeTable(t *testing.T) {
	norm := func(mode csi.VolumeCapability_AccessMode_Mode, block bool, readonly bool, flags ...string) ownerCapability {
		t.Helper()
		c, _, err := normalizeCapability(modeCap(mode, block, flags...), readonly)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	snw, snro := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	snsw, snmw := csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{snw, snro, snsw, snmw} {
		for _, block := range []bool{false, true} {
			stage := norm(mode, block, false)
			if err := checkPublication(stage, nil, norm(mode, block, true)); err != nil {
				t.Fatalf("%s block=%v: first publication: %v", mode, block, err)
			}
			err := checkPublication(stage, []ownerCapability{norm(mode, block, false)}, norm(mode, block, false))
			if mode == snmw {
				if err != nil {
					t.Fatalf("multi-writer second publication: %v", err)
				}
			} else {
				wantCode(t, mode.String()+" second publication", err, codes.FailedPrecondition)
			}
		}
	}
	stage := norm(snmw, false, false)
	wantCode(t, "multi-writer beside single-writer", checkPublication(stage, []ownerCapability{norm(snsw, false, false)}, norm(snmw, false, false)), codes.FailedPrecondition)
	wantCode(t, "single-writer beside multi-writer", checkPublication(norm(snsw, false, false), []ownerCapability{norm(snmw, false, false)}, norm(snsw, false, false)), codes.FailedPrecondition)
	wantCode(t, "mode change", checkPublication(stage, nil, norm(snsw, false, false)), codes.FailedPrecondition)
	wantCode(t, "access type change", checkPublication(stage, nil, norm(snmw, true, false)), codes.FailedPrecondition)
	if err := checkPublication(stage, []ownerCapability{norm(snmw, false, false, "noexec")}, norm(snmw, false, true, "noatime")); err != nil {
		t.Fatalf("multi-writer publications differ only in flags and readonly: %v", err)
	}
}
