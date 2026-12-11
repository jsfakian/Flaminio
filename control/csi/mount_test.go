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
		// 79-U5a-R1-1: valid kernel rows (mount -t tmpfs "" X; seq_show_option
		// escapes of ',' and '='; a namespace root printed as its own parent).
		"empty-source":   "14046 213 0:108 / /mnt rw,relatime - tmpfs  rw,uid=1001,gid=1001,inode64\n",
		"escaped-super":  "12 91 0:50 / /merged rw - overlay overlay rw,lowerdir=/a\\054b\\075c,upperdir=/u\n",
		"namespace-root": "1 1 0:2 / / rw - rootfs rootfs rw\n13 1 0:7 / /stage rw - tmpfs none rw\n",
		"generic-octal":  strings.Replace(mountRow, "/stage", `/stage\041`, 1),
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
			if name == "empty-source" && (table.Entries[0].Source != "" || table.Entries[0].FSType != "tmpfs") {
				t.Fatalf("empty source: %+v", table.Entries[0])
			}
			if name == "escaped-super" && !reflect.DeepEqual(table.Entries[0].SuperOptions, []string{"rw", "lowerdir=/a,b=c", "upperdir=/u"}) {
				t.Fatalf("escaped ',' split or '=' lost: %q", table.Entries[0].SuperOptions)
			}
			if name == "generic-octal" && table.Entries[0].Path != "/stage!" {
				t.Fatalf("octal escape: %q", table.Entries[0].Path)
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
		"overflow-id":  strings.Replace(mountRow, "12 ", "18446744073709551616 ", 1),
		"zero-parent":  strings.Replace(mountRow, "91 ", "0 ", 1),
		"empty-fstype": "12 91 0:1 / /stage rw -  source rw\n", "empty-root": "12 91 0:1  /stage rw - tmpfs source rw\n",
		"duplicate-id": mountRow + mountRow, "cycle": "12 13 0:1 / /a rw - tmpfs none rw\n13 12 0:1 / /b rw - tmpfs none rw\n",
		"major-overflow": strings.Replace(mountRow, "240:1", "4294967296:1", 1), "minor-sign": strings.Replace(mountRow, "240:1", "240:-1", 1),
		"missing-minor": strings.Replace(mountRow, "240:1", "240:", 1), "relative-target": strings.Replace(mountRow, " / /stage", " / relative", 1),
		"dotdot-path":      strings.Replace(mountRow, "/stage", "/stage/../other", 1),
		"truncated-escape": strings.Replace(mountRow, "/stage", `/stage\04`, 1), "bad-octal": strings.Replace(mountRow, "/stage", `/stage\089`, 1),
		"octal-overflow": strings.Replace(mountRow, "/stage", `/stage\400`, 1), "nul-escape": strings.Replace(mountRow, "diagnostic", `diag\000nostic`, 1),
		"raw-tab": strings.Replace(mountRow, "/stage", "/sta\tge", 1),
		"nul":     strings.Replace(mountRow, "diagnostic", "diag\x00nostic", 1), "cr": strings.Replace(mountRow, "diagnostic", "diag\rnostic", 1),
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

// fakeMountRoots answers per mount ID; bounds/fulls override the cached stat and
// visible maps an entry to the mount actually reached at its path.
type fakeMountRoots struct {
	stats, bounds, fulls map[uint64]MountStat
	visible              map[uint64]uint64
	seq                  uint64
	errs                 map[uint64]error
	opened               []uint64
	// holder reports another exclusive claim on the device; device answers an
	// exclusive reopen otherwise.
	holder bool
	device *fixtureDeviceFS
	probes int
}

func (f *fakeMountRoots) exclusive() (openDevice, error) {
	f.probes++
	if f.holder {
		return nil, errUnattributedHolder
	}
	return f.device.open("")
}

func (f *fakeMountRoots) cached(e MountEntry) (MountStat, error) {
	f.opened = append(f.opened, e.ID)
	if err := f.errs[e.ID]; err != nil {
		return MountStat{}, err
	}
	if top, ok := f.visible[e.ID]; ok {
		return f.stats[top], nil
	}
	return f.stats[e.ID], nil
}

func (f *fakeMountRoots) full(e MountEntry) (MountStat, error) {
	if st, ok := f.fulls[e.ID]; ok {
		return st, nil
	}
	return f.stats[e.ID], nil
}

func (f *fakeMountRoots) bound(e MountEntry) (MountStat, uint64, error) {
	if st, ok := f.bounds[e.ID]; ok {
		return st, f.seq, nil
	}
	return f.stats[e.ID], f.seq, nil
}

const deviceUseRows = "10 99 0:5 / /dev rw - devtmpfs udev rw\n" +
	"11 99 240:1 / /unrecorded/ext4 rw - ext4 different-name rw\n" +
	"12 99 0:5 /ublkb1 /unrecorded/block rw - devtmpfs not-a-device-name rw\n" +
	"13 99 0:5 /other /foreign rw - devtmpfs /dev/ublkb1 rw\n" +
	// systemd's binfmt_misc over its autofs trigger: the autofs is hidden.
	"14 99 0:22 / /proc/sys/fs/binfmt_misc rw - autofs systemd-1 rw\n" +
	"15 14 0:23 / /proc/sys/fs/binfmt_misc rw - binfmt_misc binfmt_misc rw\n" +
	// An unprivileged FUSE mount (fusermount forces nodev) need not be accessible.
	"16 99 0:47 / /run/user/1000/gvfs rw,nosuid,nodev - fuse.gvfsd-fuse gvfsd-fuse rw\n" +
	// 79-U5a-R2-2: Device alone makes a nodev or pseudo-typed entry a use; a
	// nodev bind of our node cannot open it and is never inspected.
	"30 99 240:1 / /unrecorded/nodev-ext4 rw,nodev - ext4 different-name rw\n" +
	"31 99 240:1 / /unrecorded/proc rw - proc proc rw\n" +
	"32 99 0:5 /ublkb1 /unrecorded/nodev-block rw,nosuid,nodev - devtmpfs udev rw\n" +
	// 79-U5a-R2-1: an unrelated btrfs reports an anonymous Device and is no use.
	"33 99 0:60 / /var/lib/kubelet rw,relatime - btrfs /dev/sda2 rw,subvolid=5,subvol=/\n"

func deviceUseFixture(t *testing.T, expected DeviceIdentity) (MountTable, *fakeMountRoots) {
	t.Helper()
	table, err := parseMountTable(strings.NewReader(deviceUseRows))
	if err != nil {
		t.Fatal(err)
	}
	table.Namespace = mountNamespace{1, 2}
	// The mounted ext4 (11) holds the device exclusively.
	roots := &fakeMountRoots{stats: map[uint64]MountStat{}, bounds: map[uint64]MountStat{}, fulls: map[uint64]MountStat{}, visible: map[uint64]uint64{14: 15}, seq: expected.Diskseq, errs: map[uint64]error{}, holder: true, device: newFixtureDeviceFS()}
	for _, e := range table.Entries {
		roots.stats[e.ID] = MountStat{MountID: e.ID, Device: e.Device, Inode: 100 + e.ID, Mode: os.ModeDir}
	}
	for _, id := range []uint64{12, 32} {
		block := roots.stats[id]
		block.Mode, block.Rdev = os.ModeDevice, expected.Rdev
		roots.stats[id] = block
	}
	foreign := roots.stats[13]
	foreign.Mode, foreign.Rdev = os.ModeDevice, deviceNumber{240, 2}
	roots.stats[13] = foreign
	// 79-U5a-R1-5: btrfs-like anonymous st_dev differs from mountinfo Device.
	fsUse := roots.stats[11]
	fsUse.Device = deviceNumber{0, 99}
	roots.stats[11] = fsUse
	return table, roots
}

func TestDeviceUsesInspectAllRootsIncludingDevtmpfsBlockBinds(t *testing.T) {
	expected := fixtureIdentity("v")
	table, roots := deviceUseFixture(t, expected)
	got, err := collectDeviceUses(table, expected, roots)
	// 79-U5a-R1-3/R1-4: the hidden autofs, binfmt_misc and nodev FUSE mounts cannot
	// be uses and are never opened.
	// 79-U5a-R2-2: the nodev ext4 (30) and the proc-typed entry (31) are uses by
	// Device; the nodev devtmpfs bind of our node (32) is never opened.
	// 79-U5a-R2-1: a filesystem use holds the device, so no exclusive probe runs.
	if err != nil || !reflect.DeepEqual(roots.opened, []uint64{10, 11, 12, 13, 30, 31, 33}) || len(got.Uses) != 4 || roots.probes != 0 {
		t.Fatalf("opened=%v uses=%+v probes=%d err=%v", roots.opened, got.Uses, roots.probes, err)
	}
	if got.Table.Namespace != table.Namespace || len(got.Table.Entries) != 11 || got.Uses[0].Mount.ID != 11 || got.Uses[0].Block || got.Uses[1].Mount.ID != 12 || !got.Uses[1].Block || got.Uses[1].Stat.Diskseq != expected.Diskseq ||
		got.Uses[2].Mount.ID != 30 || got.Uses[2].Block || got.Uses[3].Mount.ID != 31 || got.Uses[3].Block {
		t.Fatalf("wrong scope/classification %+v", got)
	}
	for _, tc := range []struct {
		name  string
		alter func(*fakeMountRoots)
	}{
		{"diskseq-reuse", func(f *fakeMountRoots) { f.seq++ }},
		{"missing-diskseq", func(f *fakeMountRoots) { f.seq = 0 }},
		{"mount-id-substitution", func(f *fakeMountRoots) { st := f.stats[12]; st.MountID++; f.stats[12] = st }},
		{"bound-inode-substitution", func(f *fakeMountRoots) { st := f.stats[12]; st.Inode++; f.bounds[12] = st }},
		{"bound-rdev-substitution", func(f *fakeMountRoots) { st := f.stats[12]; st.Rdev.Minor++; f.bounds[12] = st }},
		{"bound-mount-substitution", func(f *fakeMountRoots) { st := f.stats[12]; st.MountID = 13; f.bounds[12] = st }},
		{"filesystem-use-substitution", func(f *fakeMountRoots) { st := f.stats[11]; st.Inode++; f.fulls[11] = st }},
		{"hidden-block-capable", func(f *fakeMountRoots) { f.visible[13] = 10 }},
		{"hidden-filesystem-use", func(f *fakeMountRoots) { f.visible[11] = 10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table, roots := deviceUseFixture(t, expected)
			tc.alter(roots)
			snapshot, err := collectDeviceUses(table, expected, roots)
			if err == nil || len(snapshot.Table.Entries) != 0 || len(snapshot.Uses) != 0 {
				t.Fatalf("ambiguous evidence returned complete: %+v %v", snapshot, err)
			}
		})
	}
	for _, failedID := range []uint64{10, 11, 12, 13, 30, 31, 33} {
		table, roots := deviceUseFixture(t, expected)
		sentinel := errors.New("uninspectable root")
		roots.errs[failedID] = sentinel
		got, err := collectDeviceUses(table, expected, roots)
		if !errors.Is(err, sentinel) || len(got.Table.Entries) != 0 {
			t.Fatalf("root %d silently skipped: %+v %v", failedID, got, err)
		}
	}
	stacked, err := parseMountTable(strings.NewReader(deviceUseRows + "17 13 0:30 / /foreign rw - tmpfs none rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	table, roots = deviceUseFixture(t, expected)
	roots.stats[17] = MountStat{MountID: 17, Inode: 1, Mode: os.ModeDir}
	roots.visible[13] = 17
	if got, err := collectDeviceUses(stacked, expected, roots); err == nil || len(got.Uses) != 0 {
		t.Fatal("hidden block-capable mount under a same-path stack reported complete")
	}
}

// 79-U5a-R2-1: with no filesystem use attributed, a brief exclusive claim of the
// held device decides; an unattributed holder fails the snapshot closed.
func TestDeviceUsesProbeUnattributedExclusiveHolder(t *testing.T) {
	expected := fixtureIdentity("v")
	var rows []string
	for _, row := range strings.SplitAfter(deviceUseRows, "\n") {
		if !strings.Contains(row, " 240:1 ") {
			rows = append(rows, row)
		}
	}
	unattributed, err := parseMountTable(strings.NewReader(strings.Join(rows, "")))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		alter func(*fakeMountRoots)
		want  error
	}{
		"unheld":           {func(f *fakeMountRoots) { f.holder = false }, nil},
		"anonymous-btrfs":  {func(*fakeMountRoots) {}, errUnattributedHolder},
		"probe-rdev":       {func(f *fakeMountRoots) { f.holder = false; f.device.opened.rdev.Minor++ }, nil},
		"probe-diskseq":    {func(f *fakeMountRoots) { f.holder = false; f.device.seq++ }, nil},
		"probe-not-block":  {func(f *fakeMountRoots) { f.holder = false; f.device.opened.mode = os.ModeDir }, nil},
		"probe-stat-error": {func(f *fakeMountRoots) { f.holder = false; f.device.statErr = errors.New("fstat") }, nil},
		"probe-open-error": {func(f *fakeMountRoots) { f.holder = false; f.device.openErr = errors.New("open") }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, roots := deviceUseFixture(t, expected)
			tc.alter(roots)
			got, err := collectDeviceUses(unattributed, expected, roots)
			if roots.probes != 1 || roots.device.active != 0 {
				t.Fatalf("probes=%d open=%d", roots.probes, roots.device.active)
			}
			if name == "unheld" {
				if err != nil || len(got.Uses) != 1 || got.Uses[0].Mount.ID != 12 || !got.Uses[0].Block {
					t.Fatalf("uses=%+v err=%v", got.Uses, err)
				}
				return
			}
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || len(got.Uses) != 0 || len(got.Table.Entries) != 0 {
				t.Fatalf("unproven device returned complete: %+v %v", got, err)
			}
		})
	}
}

func TestSnapshotRechecksOnlyPossibleUses(t *testing.T) {
	expected := fixtureIdentity("v")
	for name, tc := range map[string]struct {
		after string
		ok    bool
	}{
		// 79-U5a-R1-2: churn of mounts that cannot be uses does not void the snapshot.
		"unrelated-added":   {deviceUseRows + "20 99 0:60 / /proc/unrelated rw - proc proc rw\n", true},
		"unrelated-removed": {strings.Replace(deviceUseRows, "16 99 0:47 / /run/user/1000/gvfs rw,nosuid,nodev - fuse.gvfsd-fuse gvfsd-fuse rw\n", "", 1), true},
		"possible-added":    {deviceUseRows + "21 99 0:61 / /new rw - tmpfs none rw\n", false},
		"use-remounted":     {strings.Replace(deviceUseRows, "/unrecorded/ext4 rw", "/unrecorded/ext4 ro", 1), false},
		"became-possible":   {strings.Replace(deviceUseRows, "rw,nosuid,nodev - fuse", "rw,nosuid - fuse", 1), false},
		"use-removed":       {strings.Replace(deviceUseRows, "11 99 240:1 / /unrecorded/ext4 rw - ext4 different-name rw\n", "", 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			before, roots := deviceUseFixture(t, expected)
			after, err := parseMountTable(strings.NewReader(tc.after))
			if err != nil {
				t.Fatal(err)
			}
			after.Namespace = before.Namespace
			reads := []MountTable{before, after}
			got, err := snapshotDeviceUses(func() (MountTable, error) { t := reads[0]; reads = reads[1:]; return t, nil }, expected, roots)
			if tc.ok != (err == nil) || (err == nil && len(got.Uses) != 4) || (err != nil && len(got.Uses) != 0) {
				t.Fatalf("uses=%+v err=%v", got.Uses, err)
			}
		})
	}
	before, roots := deviceUseFixture(t, expected)
	sentinel := errors.New("second read")
	calls := 0
	read := func() (MountTable, error) {
		calls++
		if calls == 2 {
			return MountTable{}, sentinel
		}
		return before, nil
	}
	if got, err := snapshotDeviceUses(read, expected, roots); !errors.Is(err, sentinel) || len(got.Uses) != 0 {
		t.Fatalf("failed recheck returned evidence: %+v %v", got, err)
	}
}

func TestRelevantEvidenceIgnoresUnrelatedMounts(t *testing.T) {
	base := "1 1 0:2 / / rw - rootfs rootfs rw\n10 1 0:20 / /var rw - ext4 disk rw\n11 10 0:21 / /var/lib/kubelet/a rw - tmpfs none rw\n12 1 0:22 / /srv rw - tmpfs none rw\n"
	before, err := parseMountTable(strings.NewReader(base))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		after string
		ok    bool
	}{
		"unrelated-added":  {base + "13 12 0:23 / /srv/x rw - tmpfs none rw\n", true},
		"unrelated-gone":   {strings.Replace(base, "12 1 0:22 / /srv rw - tmpfs none rw\n", "", 1), true},
		"sibling-prefix":   {base + "13 10 0:23 / /var/lib/kubelet/ab rw - tmpfs none rw\n", true},
		"ancestor-changed": {strings.Replace(base, "/var rw - ext4 disk rw", "/var ro - ext4 disk rw", 1), false},
		"root-changed":     {strings.Replace(base, "/ rw - rootfs", "/ ro - rootfs", 1), false},
		"target-mounted":   {base + "13 11 0:23 / /var/lib/kubelet/a/target rw - tmpfs none rw\n", false},
		"child-mounted":    {base + "13 11 0:23 / /var/lib/kubelet/a/target/child rw - tmpfs none rw\n", false},
		"ancestor-stacked": {base + "13 10 0:23 / /var/lib rw - tmpfs none rw\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			after, err := parseMountTable(strings.NewReader(tc.after))
			if err != nil {
				t.Fatal(err)
			}
			if err := unchangedFor(before, after, "/var/lib/kubelet/a/target"); tc.ok != (err == nil) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	other := before
	other.Namespace.Inode++
	if unchangedFor(before, other, "/var/lib/kubelet/a/target") == nil {
		t.Fatal("namespace change ignored")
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
				if _, exists := parents[parent]; !exists || parent == id {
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
