package csi

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// independentAllowlist is the design's flag list (design, Inputs and pinned paths), kept
// apart from the production map so a widened allowlist fails here.
var independentAllowlist = []string{"nodev", "nodiratime", "noatime", "noexec", "nosuid", "relatime", "ro", "rw", "strictatime"}

// S5 (design Tests): block/fs x every supported mode x Readonly x ro/rw. Effective readonly is
// request OR reader-only OR an ro flag; an explicit rw under effective readonly is refused.
func TestNormalizeCapabilityAccessMatrix(t *testing.T) {
	modes := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
	}
	for _, mode := range modes {
		reader := mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
		for _, readonly := range []bool{false, true} {
			// Block carries no flags: always accepted, ro by request or mode alone.
			c, ro, err := normalizeCapability(modeCap(mode, true), readonly)
			if err != nil || ro != (readonly || reader) || c.AccessType != "block" || c.FSType != "" || c.Flags == nil || len(c.Flags) != 0 {
				t.Fatalf("block %s readonly=%v: %+v ro=%v %v", mode, readonly, c, ro, err)
			}
			if err := c.validate(ro); err != nil {
				t.Fatalf("block %s readonly=%v: store refuses %v", mode, readonly, err)
			}
			for _, flag := range []string{"", "ro", "rw"} {
				var flags []string
				if flag != "" {
					flags = []string{flag}
				}
				effective := readonly || reader || flag == "ro"
				c, ro, err := normalizeCapability(modeCap(mode, false, flags...), readonly)
				name := fmt.Sprintf("fs %s readonly=%v flag=%q", mode, readonly, flag)
				if flag == "rw" && effective {
					wantCode(t, name, err, codes.InvalidArgument)
					continue
				}
				want := append([]string{"nodev", "nosuid"}, flags...)
				slices.Sort(want)
				if err != nil || ro != effective || c.AccessType != "mount" || c.FSType != "ext4" || c.AccessMode != uint32(mode) || !slices.Equal(c.Flags, want) {
					t.Fatalf("%s: %+v ro=%v %v; want flags %v ro=%v", name, c, ro, err, want, effective)
				}
				if err := c.validate(ro); err != nil {
					t.Fatalf("%s: store refuses %v", name, err)
				}
			}
		}
	}
}

// Every flag outside the design's allowlist is refused alone; every allowlisted flag is
// accepted alone and lands in the canonical sorted set with nosuid,nodev.
func TestNormalizeCapabilityAllowlistExact(t *testing.T) {
	writer := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, f := range independentAllowlist {
		c, ro, err := normalizeCapability(modeCap(writer, false, f), false)
		want := slices.Compact(slices.Sorted(slices.Values([]string{f, "nodev", "nosuid"})))
		if err != nil || !slices.Equal(c.Flags, want) || ro != (f == "ro") {
			t.Fatalf("allowlisted %q: %+v ro=%v %v", f, c, ro, err)
		}
	}
	for _, f := range []string{
		"suid", "dev", "exec", "atime", "diratime", "lazytime", "nolazytime", "sync", "async", "dirsync",
		"remount", "bind", "rbind", "move", "loop", "defaults", "auto", "noauto", "user", "users", "owner",
		"mand", "nomand", "iversion", "noiversion", "silent", "loud", "discard", "nodelalloc", "noload",
		"errors=remount-ro", "uid=0", "context=x", "ro=1", "RO", "Rw", "noexec ", "\tnoexec", "no exec",
		"noexec,ro", ",", "-o", "--", "x-mount.mkdir", "nosuid\x00", "nodev\r", "noatime ", "ｒｏ",
	} {
		_, _, err := normalizeCapability(modeCap(writer, false, f), false)
		wantCode(t, fmt.Sprintf("flag %q", f), err, codes.InvalidArgument)
	}
}

// Every subset of the allowlist, in any order and with duplicates: accepted exactly when it
// holds neither ro with rw nor two atime modes; the result is the sorted unique set plus
// nosuid,nodev, independent of input order, accepted by the store and idempotent.
func TestNormalizeCapabilitySubsetsCanonical(t *testing.T) {
	writer := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	atime := map[string]bool{"noatime": true, "relatime": true, "strictatime": true}
	for mask := 0; mask < 1<<len(independentAllowlist); mask++ {
		var set []string
		n := 0
		for i, f := range independentAllowlist {
			if mask&(1<<i) != 0 {
				set = append(set, f)
				if atime[f] {
					n++
				}
			}
		}
		refuse := slices.Contains(set, "ro") && slices.Contains(set, "rw") || n > 1
		want := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(set), "nodev", "nosuid"))))
		reversed := slices.Clone(set)
		slices.Reverse(reversed)
		// Reversed and doubled input must give the same result.
		for _, in := range [][]string{set, append(reversed, set...)} {
			c, ro, err := normalizeCapability(modeCap(writer, false, in...), false)
			if refuse {
				wantCode(t, fmt.Sprintf("%v", in), err, codes.InvalidArgument)
				continue
			}
			if err != nil || !slices.Equal(c.Flags, want) || ro != slices.Contains(set, "ro") {
				t.Fatalf("%v: %+v ro=%v %v, want %v", in, c, ro, err, want)
			}
			if err := c.validate(ro); err != nil {
				t.Fatalf("%v: store refuses %v", in, err)
			}
			c2, ro2, err := normalizeCapability(modeCap(writer, false, c.Flags...), ro)
			if err != nil || ro2 != ro || !slices.Equal(c2.Flags, c.Flags) || c2.AccessType != c.AccessType || c2.FSType != c.FSType || c2.AccessMode != c.AccessMode {
				t.Fatalf("%v: not idempotent: %+v ro=%v %v", in, c2, ro2, err)
			}
		}
	}
}

// fs_type is exactly "" or "ext4"; malformed shapes are refused; block stores an empty JSON
// list, which the store requires, and no filesystem type.
func TestNormalizeCapabilityShapes(t *testing.T) {
	writer := &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}
	for _, fs := range []string{"ext4 ", " ext4", "Ext4", "ext3", "ext2", "ext4\x00", "xfs", "btrfs", "ext4,ro", "auto"} {
		_, _, err := normalizeCapability(mountCap(fs), false)
		wantCode(t, fmt.Sprintf("fs %q", fs), err, codes.InvalidArgument)
	}
	for name, vc := range map[string]*csi.VolumeCapability{
		"nil mount":   {AccessMode: writer, AccessType: &csi.VolumeCapability_Mount{}},
		"nil block":   {AccessMode: writer, AccessType: &csi.VolumeCapability_Block{}},
		"no mode":     {AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
		"group gid":   {AccessMode: writer, AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{VolumeMountGroup: "0"}}},
		"group noise": {AccessMode: writer, AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4", VolumeMountGroup: " "}}},
	} {
		_, _, err := normalizeCapability(vc, false)
		wantCode(t, name, err, codes.InvalidArgument)
	}
	c, _, err := normalizeCapability(blockCap(), false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(c)
	if err != nil || string(b) != `{"access_type":"block","access_mode":1,"fs_type":"","flags":[]}` {
		t.Fatalf("block capability JSON %s %v", b, err)
	}
}

// S1/design "No secret logging": a refusal never carries the refused flag's text, a
// filesystem type or control bytes back to the caller.
func TestNormalizeCapabilityErrorsDoNotEchoInput(t *testing.T) {
	writer := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, x := range []struct {
		vc     *csi.VolumeCapability
		secret string
	}{
		{modeCap(writer, false, "password=hunter2SECRET"), "hunter2SECRET"},
		{modeCap(writer, false, "noexec", "x-SECRET-token"), "SECRET"},
		{modeCap(writer, false, "noexec\nINJECTED line"), "INJECTED"},
		{modeCap(writer, false, "\x1b[31mESCAPE"), "ESCAPE"},
		{mountCap("SECRETfs"), "SECRETfs"},
		{&csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: writer},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{VolumeMountGroup: "SECRETgroup"}}}, "SECRETgroup"},
	} {
		_, _, err := normalizeCapability(x.vc, false)
		wantCode(t, x.secret, err, codes.InvalidArgument)
		msg := status.Convert(err).Message()
		if strings.Contains(msg, x.secret) || strings.ContainsFunc(msg, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			t.Fatalf("refusal echoes input: %q", msg)
		}
	}
}

// Requests mixing block and filesystem access in any position are refused; access modes may
// differ within one access type, which keeps a single profile.
func TestRequestProfileMixedPositions(t *testing.T) {
	ro, multi := csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER
	fs := []*csi.VolumeCapability{mountCap(""), modeCap(ro, false, "ro"), modeCap(multi, false, "noexec")}
	for i := range len(fs) + 1 {
		mixed := slices.Insert(slices.Clone(fs), i, blockCap())
		if p, err := requestProfile(mixed); status.Code(err) != codes.InvalidArgument || p != domain.UseProfileUnknown {
			t.Fatalf("block at %d: %v %v", i, p, err)
		}
	}
	if p, err := requestProfile(fs); err != nil || p != domain.UseProfileExt4 {
		t.Fatalf("fs modes: %v %v", p, err)
	}
	if p, err := requestProfile([]*csi.VolumeCapability{modeCap(ro, true), blockCap(), modeCap(multi, true)}); err != nil || p != domain.UseProfileRaw {
		t.Fatalf("block modes: %v %v", p, err)
	}
	if _, err := requestProfile([]*csi.VolumeCapability{mountCap(""), nil}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("nil entry: %v", err)
	}
	if _, err := requestProfile([]*csi.VolumeCapability{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty list: %v", err)
	}
}

// 79-U6a-3, exhaustively: stage block/fs x mode, up to three recorded publications of any
// mode, a next publication of any mode and access type.
func TestCheckPublicationExhaustive(t *testing.T) {
	modes := []uint32{1, 2, 6, 7}
	capOf := func(block bool, mode uint32) ownerCapability {
		if block {
			return ownerCapability{AccessType: "block", AccessMode: mode, Flags: []string{}}
		}
		return ownerCapability{AccessType: "mount", AccessMode: mode, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}
	}
	var lists [][]uint32
	lists = append(lists, nil)
	for n := 1; n <= 3; n++ {
		var grow func(prefix []uint32)
		grow = func(prefix []uint32) {
			if len(prefix) == n {
				lists = append(lists, slices.Clone(prefix))
				return
			}
			for _, m := range modes {
				grow(append(prefix, m))
			}
		}
		grow(nil)
	}
	for _, stageBlock := range []bool{false, true} {
		for _, stageMode := range modes {
			stage := capOf(stageBlock, stageMode)
			for _, list := range lists {
				existing := make([]ownerCapability, 0, len(list))
				for _, m := range list {
					existing = append(existing, capOf(stageBlock, m))
				}
				for _, nextBlock := range []bool{false, true} {
					for _, nextMode := range modes {
						allMulti := !slices.ContainsFunc(list, func(m uint32) bool { return m != 7 })
						ok := nextBlock == stageBlock && nextMode == stageMode && (len(list) == 0 || nextMode == 7 && allMulti)
						err := checkPublication(stage, existing, capOf(nextBlock, nextMode))
						if ok != (err == nil) || err != nil && status.Code(err) != codes.FailedPrecondition {
							t.Fatalf("stage block=%v mode %d, existing %v, next block=%v mode %d: %v", stageBlock, stageMode, list, nextBlock, nextMode, err)
						}
					}
				}
			}
		}
	}
	// The filesystem type is part of the stage's identity even when the rest matches.
	stage := capOf(false, 7)
	other := stage
	other.FSType = "xfs"
	wantCode(t, "fs type differs", checkPublication(stage, nil, other), codes.FailedPrecondition)
}
