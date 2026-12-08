package csi

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const mountRow = "12 91 240:1 / /stage rw,nosuid,nodev - ext4 diagnostic rw\n"

func TestMountTableStrictRowsAndTopology(t *testing.T) {
	valid := map[string]string{
		// Kernel namespace-file binds have an opaque nsfs root, not a pathname.
		"nsfs-net-root": "17 91 0:4 net:[12345] /run/netns/owned rw - nsfs nsfs rw\n",
		"nsfs-mnt-root": "17 91 0:4 mnt:[12345] /run/namespace/owned rw - nsfs nsfs rw\n",
		// Root is filesystem show_path output. Its spelling is evidence only;
		// only Path may be opened, and only qualified mappings authorize CSI use.
		"opaque-root":          "17 91 0:4 not/a/canonical/../path /run/opaque/owned rw - synthetic-fs diagnostic rw\n",
		"opaque-label":         "17 91 0:4 not-a-namespace-label:[text]suffix /run/opaque/owned rw - nsfs diagnostic rw\n",
		"outside-parent":       mountRow,
		"parent-after-child":   "13 12 0:7 / /stage/child rw - tmpfs none rw\n" + mountRow,
		"propagation":          strings.Replace(mountRow, " - ", " shared:1 master:2 propagate_from:3 unbindable future:value - ", 1),
		"escaped-kernel-paths": "12 91 0:1 /root\\040one /space\\040tab\\011newline\\012slash\\134 rw - tmpfs diagnostic\\040name rw\n",
		"stack-preserved":      mountRow + "13 91 240:2 / /stage ro - ext4 other ro\n",
	}
	for name, data := range valid {
		t.Run(name, func(t *testing.T) {
			table, err := parseMountTable(strings.NewReader(data))
			if err != nil || len(table.Entries) == 0 {
				t.Fatalf("table=%+v err=%v", table, err)
			}
			if name == "escaped-kernel-paths" {
				e := table.Entries[0]
				if e.Root != "/root one" || e.Path != "/space tab\tnewline\nslash\\" || e.Source != "diagnostic name" {
					t.Fatalf("escaped fields: %+v", e)
				}
				if canonicalCSIPath(e.Path) == nil {
					t.Fatal("valid escaped kernel evidence authorized a control-containing CSI request")
				}
			}
			if name == "stack-preserved" && len(table.at("/stage")) != 2 {
				t.Fatal("stack was collapsed")
			}
			if name == "opaque-root" && table.Entries[0].Root != "not/a/canonical/../path" {
				t.Fatal("opaque root was cleaned or rewritten")
			}
		})
	}
	bad := map[string]string{
		"opaque-not-mountpoint":  "17 91 0:4 net:[12345] net:[12345] rw - nsfs nsfs rw\n",
		"opaque-root-bad-escape": "17 91 0:4 net:\\000 /run/netns/owned rw - nsfs nsfs rw\n",
		"empty":                  "", "unterminated": strings.TrimSuffix(mountRow, "\n"), "blank-row": mountRow + "\n",
		"leading-space": " " + mountRow, "double-space": strings.Replace(mountRow, " /stage", "  /stage", 1),
		"missing-separator": strings.Replace(mountRow, " - ", " ", 1), "extra-field": strings.TrimSuffix(mountRow, "\n") + " extra\n",
		"early-separator": "12 91 240:1 / /stage - ext4 source rw\n", "extra-separator": strings.Replace(mountRow, " - ", " - - ", 1),
		"zero-id": strings.Replace(mountRow, "12 ", "0 ", 1), "signed-id": "+" + mountRow,
		"overflow-id": strings.Replace(mountRow, "12 ", "18446744073709551616 ", 1),
		"zero-parent": strings.Replace(mountRow, "91 ", "0 ", 1), "self-parent": strings.Replace(mountRow, "91 ", "12 ", 1),
		"duplicate-id": mountRow + mountRow, "cycle": "12 13 0:1 / /a rw - tmpfs none rw\n13 12 0:1 / /b rw - tmpfs none rw\n",
		"major-overflow": strings.Replace(mountRow, "240:1", "4294967296:1", 1), "minor-sign": strings.Replace(mountRow, "240:1", "240:-1", 1),
		"missing-minor": strings.Replace(mountRow, "240:1", "240:", 1), "relative-target": strings.Replace(mountRow, " / /stage", " / relative", 1),
		"dotdot-path":      strings.Replace(mountRow, "/stage", "/stage/../other", 1),
		"truncated-escape": strings.Replace(mountRow, "/stage", `/stage\04`, 1), "bad-octal": strings.Replace(mountRow, "/stage", `/stage\089`, 1),
		"unsupported-escape": strings.Replace(mountRow, "/stage", `/stage\041`, 1), "raw-tab": strings.Replace(mountRow, "/stage", "/sta\tge", 1),
		"nul": strings.Replace(mountRow, "diagnostic", "diag\x00nostic", 1), "cr": strings.Replace(mountRow, "diagnostic", "diag\rnostic", 1),
		"empty-option": strings.Replace(mountRow, "rw,nosuid", "rw,,nosuid", 1), "conflicting-option": strings.Replace(mountRow, "rw,nosuid", "rw,ro,nosuid", 1),
		"duplicate-rw": strings.Replace(mountRow, "rw,nosuid", "rw,rw,nosuid", 1), "missing-rw": strings.Replace(mountRow, "rw,nosuid", "nosuid", 1),
		"super-missing-rw": strings.Replace(mountRow, "diagnostic rw", "diagnostic noexec", 1),
		"bad-propagation":  strings.Replace(mountRow, " - ", " shared:0 - ", 1), "propagation-overflow": strings.Replace(mountRow, " - ", " master:18446744073709551616 - ", 1),
	}
	for name, data := range bad {
		t.Run(name, func(t *testing.T) {
			got, err := parseMountTable(strings.NewReader(data))
			if err == nil || len(got.Entries) != 0 {
				t.Fatalf("invalid input returned partial/successful evidence: %+v %v", got, err)
			}
		})
	}
}

type mountReadError struct{}

func (mountReadError) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestMountTableBoundsAndReadFailure(t *testing.T) {
	for name, r := range map[string]io.Reader{
		"io-error":    io.MultiReader(strings.NewReader(mountRow), mountReadError{}),
		"total-bytes": strings.NewReader(strings.Repeat("x", maxMountInfoBytes+1)),
		"line-bytes":  strings.NewReader("12 91 0:1 / /a rw - tmpfs " + strings.Repeat("x", 1<<20) + " rw\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if table, err := parseMountTable(r); err == nil || len(table.Entries) != 0 {
				t.Fatalf("incomplete/oversized evidence admitted: %d %v", len(table.Entries), err)
			}
		})
	}
	var b strings.Builder
	for i := 1; i <= maxMountEntries; i++ {
		fmt.Fprintf(&b, "%d 70000 0:1 / /m/%d rw - tmpfs none rw\n", i, i)
	}
	if got, err := parseMountTable(strings.NewReader(b.String())); err != nil || len(got.Entries) != maxMountEntries {
		t.Fatalf("valid row boundary: %d %v", len(got.Entries), err)
	}
	b.WriteString("65537 70000 0:1 / /overflow rw - tmpfs none rw\n")
	if got, err := parseMountTable(strings.NewReader(b.String())); err == nil || len(got.Entries) != 0 {
		t.Fatalf("row overflow: %d %v", len(got.Entries), err)
	}
}

func TestMountTableExactPathsAndUnsafeTopology(t *testing.T) {
	data := mountRow + "13 12 0:7 / /stage/child rw - tmpfs none rw\n14 91 0:8 / /stage-other rw - tmpfs none rw\n"
	table, err := parseMountTable(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(table.at("/sta")) != 0 || len(table.at("/stage")) != 1 || len(table.below("/stage")) != 1 {
		t.Fatal("path prefix was treated as topology")
	}
	if table.validateVolumePath("/stage", "/") == nil || table.validateVolumePath("/stage/child/leaf", "/stage") == nil {
		t.Fatal("child/unknown ancestor accepted")
	}
	if err := table.validateVolumePath("/stage-other", "/"); err != nil {
		t.Fatal(err)
	}
	for _, vfs := range []string{"ro", "rw"} {
		for _, super := range []string{"ro", "rw"} {
			e := MountEntry{Options: []string{vfs}, SuperOptions: []string{super}}
			if e.ReadOnly() != (vfs == "ro" || super == "ro") {
				t.Fatalf("effective readonly %s/%s", vfs, super)
			}
		}
	}
}

func TestDeviceUsesInspectAllRootsIncludingDevtmpfsBlockBinds(t *testing.T) {
	expected := fixtureIdentity("v")
	table, err := parseMountTable(strings.NewReader("10 99 0:5 / /dev rw - devtmpfs udev rw\n11 99 240:1 / /unrecorded/ext4 rw - ext4 different-name rw\n12 99 0:5 /ublkb1 /unrecorded/block rw - devtmpfs not-a-device-name rw\n13 99 0:5 /other /foreign rw - devtmpfs /dev/ublkb1 rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	table.Namespace = mountNamespace{1, 2}
	stats := map[uint64]MountStat{}
	for _, e := range table.Entries {
		stats[e.ID] = MountStat{MountID: e.ID, Device: e.Device, Inode: 100 + e.ID, Mode: os.ModeDir}
	}
	block := stats[12]
	block.Mode, block.Rdev, block.Diskseq = os.ModeDevice, expected.Rdev, expected.Diskseq
	stats[12] = block
	foreign := stats[13]
	foreign.Mode, foreign.Rdev = os.ModeDevice, deviceNumber{240, 2}
	stats[13] = foreign
	var visited []uint64
	got, err := collectDeviceUses(table, expected, func(e MountEntry) (MountStat, error) { visited = append(visited, e.ID); return stats[e.ID], nil })
	if err != nil || !reflect.DeepEqual(visited, []uint64{10, 11, 12, 13}) || len(got.Uses) != 2 {
		t.Fatalf("visited=%v uses=%+v err=%v", visited, got.Uses, err)
	}
	if got.Table.Namespace != table.Namespace || len(got.Table.Entries) != 4 || got.Uses[0].Mount.ID != 11 || got.Uses[0].Block || got.Uses[1].Mount.ID != 12 || !got.Uses[1].Block {
		t.Fatalf("wrong scope/classification %+v", got)
	}
	for _, tc := range []struct {
		name  string
		alter func(*MountStat)
	}{
		{"diskseq-reuse", func(st *MountStat) { st.Diskseq++ }}, {"missing-diskseq", func(st *MountStat) { st.Diskseq = 0 }},
		{"mount-id-substitution", func(st *MountStat) { st.MountID++ }}, {"stat-device-substitution", func(st *MountStat) { st.Device.Minor++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := stats[12]
			tc.alter(&bad)
			snapshot, err := collectDeviceUses(table, expected, func(e MountEntry) (MountStat, error) {
				if e.ID == 12 {
					return bad, nil
				}
				return stats[e.ID], nil
			})
			if err == nil || len(snapshot.Table.Entries) != 0 || len(snapshot.Uses) != 0 {
				t.Fatalf("ambiguous evidence returned complete: %+v %v", snapshot, err)
			}
		})
	}
	for _, failedID := range []uint64{10, 11, 12, 13} {
		sentinel := errors.New("uninspectable root")
		got, err := collectDeviceUses(table, expected, func(e MountEntry) (MountStat, error) {
			if e.ID == failedID {
				return MountStat{}, sentinel
			}
			return stats[e.ID], nil
		})
		if !errors.Is(err, sentinel) || len(got.Table.Entries) != 0 {
			t.Fatalf("root %d silently skipped: %+v %v", failedID, got, err)
		}
	}
	stack := table
	stack.Entries = append(append([]MountEntry(nil), table.Entries...), MountEntry{ID: 14, Path: "/foreign"})
	if got, err := collectDeviceUses(stack, expected, func(e MountEntry) (MountStat, error) { return stats[e.ID], nil }); err == nil || len(got.Uses) != 0 {
		t.Fatal("stack reported complete")
	}
}

func FuzzMountTable(f *testing.F) {
	f.Add("17 91 0:4 net:[12345] /run/netns/owned rw - nsfs nsfs rw\n")
	f.Add("17 91 0:4 not/a/canonical/../path /run/opaque/owned rw - synthetic-fs diagnostic rw\n")
	for _, seed := range []string{mountRow, "", "\n", strings.TrimSuffix(mountRow, "\n"), mountRow + mountRow, "12 99 0:1 /a\\040b /c\\011d rw shared:1 - tmpfs source\\134name rw\n", "12 13 0:1 / /a rw - tmpfs none rw\n13 12 0:1 / /b rw - tmpfs none rw\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data string) {
		table, err := parseMountTable(strings.NewReader(data))
		if err != nil {
			if len(table.Entries) != 0 {
				t.Fatal("error exposed partial mount table")
			}
			return
		}
		if data == "" || !strings.HasSuffix(data, "\n") || len(data) > maxMountInfoBytes || len(table.Entries) == 0 || len(table.Entries) > maxMountEntries {
			t.Fatal("incomplete evidence accepted")
		}
		ids := map[uint64]bool{}
		for _, e := range table.Entries {
			if e.ID == 0 || e.ParentID == 0 || ids[e.ID] || !filepath.IsAbs(e.Path) || filepath.Clean(e.Path) != e.Path || e.Root == "" {
				t.Fatal("invalid identity/path")
			}
			ids[e.ID] = true
			for _, opts := range [][]string{e.Options, e.SuperOptions} {
				n := 0
				for _, option := range opts {
					if option == "ro" || option == "rw" {
						n++
					}
				}
				if n != 1 {
					t.Fatal("ambiguous access")
				}
			}
		}
		// Independently remove acyclic leaves; any remaining in-view edges are a cycle.
		parents := map[uint64]uint64{}
		for _, e := range table.Entries {
			parents[e.ID] = e.ParentID
		}
		for len(parents) > 0 {
			removed := 0
			for id, parent := range parents {
				if _, exists := parents[parent]; !exists {
					delete(parents, id)
					removed++
				}
			}
			if removed == 0 {
				t.Fatal("cycle accepted")
			}
		}
		first, _, _ := strings.Cut(data, "\n")
		for _, broken := range []string{strings.TrimSuffix(data, "\n"), data + "\n", data + first + "\n"} {
			if _, err := parseMountTable(strings.NewReader(broken)); err == nil {
				t.Fatal("truncation/duplicate/blank-row mutation accepted")
			}
		}
	})
}
