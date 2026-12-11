package csi

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

const (
	maxMountInfoBytes = 16 << 20
	maxMountEntries   = 65536
)

// MountEntry preserves kernel identities/topology. Root and Source are opaque
// evidence only: neither is opened or authorizes an effect.
type MountEntry struct {
	ID, ParentID               uint64
	Device                     deviceNumber
	Root, Path, FSType, Source string
	Options, SuperOptions      []string
	Optional                   []string
}

type MountTable struct {
	Namespace mountNamespace
	Entries   []MountEntry
}

type MountStat struct {
	Device, Rdev            deviceNumber
	Inode, MountID, Diskseq uint64
	Mode                    os.FileMode
	Flags                   uint64
}

// Inspection retains values, never descriptors on a mounted root.
type MountInspection struct {
	Table    MountTable
	Matches  []MountEntry
	Children []MountEntry
	Stat     *MountStat // nil for an absent leaf
}

type DeviceUse struct {
	Mount MountEntry
	Stat  MountStat
	Block bool
}

// Successful construction means all mounted roots in this qualified namespace
// were inspected consistently. It makes no claim about inaccessible namespaces.
type DeviceUseSnapshot struct {
	Table MountTable
	Uses  []DeviceUse
}

// noDeviceNodeFS lists filesystem types whose inodes are created by the kernel
// only (no mknod), so none can be a block-device node (79-U5a-R1-3). Any other
// type, including FUSE, network and unknown types, can hold one.
var noDeviceNodeFS = map[string]bool{
	"autofs": true, "binfmt_misc": true, "bpf": true, "cgroup": true, "cgroup2": true,
	"configfs": true, "debugfs": true, "devpts": true, "efivarfs": true, "fusectl": true,
	"mqueue": true, "nsfs": true, "proc": true, "pstore": true, "securityfs": true,
	"selinuxfs": true, "sysfs": true, "tracefs": true,
}

// mayBindBlockNode reports whether opening e's root could reach a block device:
// its filesystem can hold device nodes and the mount does not refuse opening them.
func (e MountEntry) mayBindBlockNode() bool {
	return !noDeviceNodeFS[e.FSType] && !hasMountOption(e.Options, "nodev")
}

// mayUse reports whether e can be a use of expected: a filesystem whose superblock
// is the device (mountinfo Device), or a root that could be the device's node.
// Entries that cannot be uses are never opened, hidden or not (79-U5a-R1-3/R1-4).
func (e MountEntry) mayUse(expected DeviceIdentity) bool {
	return e.Device == expected.Rdev || e.mayBindBlockNode()
}

// sameMountedObject compares identity, never st_dev against mountinfo: btrfs
// reports per-subvolume anonymous st_dev (79-U5a-R1-5).
func sameMountedObject(a, b MountStat) bool {
	return a.MountID == b.MountID && a.Device == b.Device && a.Inode == b.Inode && a.Rdev == b.Rdev && a.Mode.Type() == b.Mode.Type()
}

func (s MountStat) block() bool { return s.Mode&os.ModeDevice != 0 && s.Mode&os.ModeCharDevice == 0 }

// errUnattributedHolder: something holds the device exclusively (a filesystem
// whose mountinfo Device is anonymous, dm/md, another O_EXCL opener) while no
// filesystem use was attributed to it (79-U5a-R2-1).
var errUnattributedHolder = errors.New("device has an exclusive holder no filesystem use accounts for")

// mountRoots is the OS seam of a device-use snapshot. cached reads type, rdev,
// inode and mount ID from cached attributes only. full and bound, used only for
// possible uses, also verify effective mount flags; bound reopens a block-node
// root for BLKGETDISKSEQ. exclusive reopens the held device object itself, never
// a path, with an exclusive claim; it fails with errUnattributedHolder if another
// holder has one.
type mountRoots interface {
	cached(MountEntry) (MountStat, error)
	full(MountEntry) (MountStat, error)
	bound(MountEntry) (MountStat, uint64, error)
	exclusive() (openDevice, error)
}

// collectDeviceUses keeps complete classification independent of OS inspection.
// An entry that may be a use must be visible at its path (its own mount ID) and
// verified; an inspection failure never means "unused".
func collectDeviceUses(t MountTable, expected DeviceIdentity, roots mountRoots) (DeviceUseSnapshot, error) {
	snapshot := DeviceUseSnapshot{Table: t}
	for _, e := range t.Entries {
		if !e.mayUse(expected) {
			continue
		}
		cached, err := roots.cached(e)
		if err != nil {
			return DeviceUseSnapshot{}, fmt.Errorf("inspect mount %d: %w", e.ID, err)
		}
		if cached.MountID != e.ID {
			return DeviceUseSnapshot{}, fmt.Errorf("possible device use %d is hidden or differs from mountinfo", e.ID)
		}
		use := DeviceUse{Mount: e}
		switch {
		case e.mayBindBlockNode() && cached.block() && cached.Rdev == expected.Rdev:
			bound, seq, err := roots.bound(e)
			if err != nil {
				return DeviceUseSnapshot{}, fmt.Errorf("inspect bound block node %d: %w", e.ID, err)
			}
			if !sameMountedObject(bound, cached) || seq != expected.Diskseq {
				return DeviceUseSnapshot{}, errors.New("bound block lifetime changed or is ambiguous")
			}
			bound.Diskseq = seq
			use.Stat, use.Block = bound, true
		case e.Device == expected.Rdev:
			if use.Stat, err = roots.full(e); err != nil {
				return DeviceUseSnapshot{}, fmt.Errorf("inspect filesystem use %d: %w", e.ID, err)
			}
			if !sameMountedObject(use.Stat, cached) {
				return DeviceUseSnapshot{}, errors.New("filesystem use changed during inspection")
			}
		default:
			continue
		}
		snapshot.Uses = append(snapshot.Uses, use)
	}
	for _, use := range snapshot.Uses {
		if !use.Block {
			return snapshot, nil // its filesystem holds the device: a claim would fail
		}
	}
	if err := claimUnheld(roots, expected); err != nil {
		return DeviceUseSnapshot{}, err
	}
	return snapshot, nil
}

// claimUnheld backs the mountinfo classification: every mounted block filesystem
// claims its device exclusively, and two cannot claim one device. With no
// filesystem use attributed (a btrfs or bcachefs mount reports an anonymous
// Device), a brief exclusive claim of the held object proves none is mounted
// from it (79-U5a-R2-1). The claim is released before returning.
func claimUnheld(roots mountRoots, expected DeviceIdentity) error {
	probe, err := roots.exclusive()
	if err != nil {
		return fmt.Errorf("exclusive device probe: %w", err)
	}
	st, statErr := probe.stat()
	seq, seqErr := probe.diskseq()
	if err := errors.Join(statErr, seqErr, probe.Close()); err != nil {
		return fmt.Errorf("exclusive device probe: %w", err)
	}
	if !st.block() || st.rdev != expected.Rdev || seq != expected.Diskseq {
		return errors.New("exclusively claimed device differs from snapshot lifetime")
	}
	return nil
}

// snapshotDeviceUses rereads the table and compares only the entries that may
// be uses: unrelated mount churn does not void the snapshot (79-U5a-R1-2).
func snapshotDeviceUses(read func() (MountTable, error), expected DeviceIdentity, roots mountRoots) (DeviceUseSnapshot, error) {
	before, err := read()
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	snapshot, err := collectDeviceUses(before, expected, roots)
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	after, err := read()
	if err != nil {
		return DeviceUseSnapshot{}, err
	}
	if !sameEntries(before.mayUse(expected), after.mayUse(expected)) {
		return DeviceUseSnapshot{}, errors.New("possible device uses changed during snapshot")
	}
	return snapshot, nil
}

func (t MountTable) mayUse(expected DeviceIdentity) []MountEntry {
	var found []MountEntry
	for _, e := range t.Entries {
		if e.mayUse(expected) {
			found = append(found, e)
		}
	}
	return found
}

// relevantTo returns the entries evidence about path depends on: mounts at path,
// at its ancestors and below it (79-U5a-R1-2).
func (t MountTable) relevantTo(path string) []MountEntry {
	var found []MountEntry
	for _, e := range t.Entries {
		if beneath(path, e.Path) || beneath(e.Path, path) {
			found = append(found, e)
		}
	}
	return found
}

func sameEntries(a, b []MountEntry) bool { return reflect.DeepEqual(a, b) }

// unchangedFor fails if any mount relevant to path differs between two reads.
func unchangedFor(before, after MountTable, path string) error {
	if before.Namespace != after.Namespace || !sameEntries(before.relevantTo(path), after.relevantTo(path)) {
		return errors.New("mount topology changed during inspection")
	}
	return nil
}

func mountField(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			// The kernel octal-escapes any byte of its escape set (" \t\n\\", and
			// ",=" in seq_show_option values) as \ooo (79-U5a-R1-1). Strings never
			// hold NUL, so a decoded NUL is invalid evidence.
			if i+3 >= len(s) {
				return "", errors.New("truncated mountinfo escape")
			}
			v := 0
			for _, d := range s[i+1 : i+4] {
				if d < '0' || d > '7' {
					return "", errors.New("invalid mountinfo escape")
				}
				v = v*8 + int(d-'0')
			}
			if v == 0 || v > 0377 {
				return "", errors.New("invalid mountinfo escape")
			}
			c = byte(v)
			i += 3
		} else if c <= 32 || c == 127 {
			return "", errors.New("unescaped mountinfo control or space")
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func mountOptions(s string) ([]string, error) {
	parts := strings.Split(s, ",")
	ro, rw := 0, 0
	for i, p := range parts {
		if p == "" {
			return nil, errors.New("empty mount option")
		}
		v, err := mountField(p)
		if err != nil {
			return nil, err
		}
		parts[i] = v
		if v == "ro" {
			ro++
		}
		if v == "rw" {
			rw++
		}
	}
	if ro+rw != 1 {
		return nil, errors.New("mount options need exactly one ro/rw flag")
	}
	return parts, nil
}

func parseMountTable(r io.Reader) (MountTable, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxMountInfoBytes+1))
	if err != nil {
		return MountTable{}, fmt.Errorf("read mountinfo: %w", err)
	}
	if len(data) == 0 || len(data) > maxMountInfoBytes || data[len(data)-1] != '\n' {
		return MountTable{}, errors.New("empty, incomplete or oversized mountinfo")
	}
	var t MountTable
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), 1<<20)
	ids := make(map[uint64]bool)
	for sc.Scan() {
		f := strings.Split(sc.Text(), " ")
		if len(f) < 10 || len(t.Entries) == maxMountEntries {
			return MountTable{}, errors.New("invalid or oversized mountinfo rows")
		}
		sep := 6
		for sep < len(f) && f[sep] != "-" {
			sep++
		}
		if sep+4 != len(f) {
			return MountTable{}, errors.New("invalid mountinfo separator")
		}
		// Only the mount source may be empty (mount -t tmpfs "" X); 79-U5a-R1-1.
		for i, v := range f {
			if v == "" && i != sep+2 {
				return MountTable{}, errors.New("empty mountinfo field")
			}
		}
		var e MountEntry
		if e.ID, err = decimal(f[0], 64); err != nil || e.ID == 0 || ids[e.ID] {
			return MountTable{}, errors.New("invalid or duplicate mount ID")
		}
		// ParentID == ID is a namespace root (79-U5a-R1-1).
		if e.ParentID, err = decimal(f[1], 64); err != nil || e.ParentID == 0 {
			return MountTable{}, errors.New("invalid mount parent ID")
		}
		if e.Device, err = parseDeviceNumber(f[2]); err != nil {
			return MountTable{}, fmt.Errorf("mountinfo device: %w", err)
		}
		if e.Root, err = mountField(f[3]); err != nil {
			return MountTable{}, err
		}
		if e.Path, err = mountField(f[4]); err != nil {
			return MountTable{}, err
		}
		// Root is the filesystem's show_path output (nsfs prints net:[…]), kept
		// verbatim as opaque evidence. Only the mountpoint must be a canonical path.
		if !filepath.IsAbs(e.Path) || filepath.Clean(e.Path) != e.Path {
			return MountTable{}, errors.New("noncanonical mountinfo mountpoint")
		}
		if e.Options, err = mountOptions(f[5]); err != nil {
			return MountTable{}, err
		}
		for _, v := range f[6:sep] {
			decoded, err := mountField(v)
			if err != nil {
				return MountTable{}, err
			}
			if name, value, ok := strings.Cut(decoded, ":"); ok && (name == "shared" || name == "master" || name == "propagate_from") {
				if n, err := decimal(value, 64); err != nil || n == 0 {
					return MountTable{}, errors.New("invalid mount propagation ID")
				}
			}
			e.Optional = append(e.Optional, decoded)
		}
		if e.FSType, err = mountField(f[sep+1]); err != nil {
			return MountTable{}, err
		}
		if e.Source, err = mountField(f[sep+2]); err != nil {
			return MountTable{}, err
		}
		if e.SuperOptions, err = mountOptions(f[sep+3]); err != nil {
			return MountTable{}, err
		}
		t.Entries = append(t.Entries, e)
		ids[e.ID] = true
	}
	if err := sc.Err(); err != nil {
		return MountTable{}, fmt.Errorf("scan mountinfo: %w", err)
	}
	parents := make(map[uint64]uint64, len(t.Entries))
	for _, e := range t.Entries {
		parents[e.ID] = e.ParentID
	}
	// Parents outside this namespace/chroot view and self-parented namespace roots
	// end a chain. Other cycles are invalid.
	done := make(map[uint64]bool, len(parents))
	for id := range parents {
		chain := make(map[uint64]bool)
		for p := id; !done[p]; p = parents[p] {
			parent, present := parents[p]
			if !present {
				break
			}
			if chain[p] {
				return MountTable{}, errors.New("mountinfo parent cycle")
			}
			chain[p] = true
			if parent == p {
				break
			}
		}
		for p := range chain {
			done[p] = true
		}
	}
	return t, nil
}

func hasMountOption(options []string, name string) bool {
	for _, option := range options {
		if option == name {
			return true
		}
	}
	return false
}

func (e MountEntry) ReadOnly() bool {
	return hasMountOption(e.Options, "ro") || hasMountOption(e.SuperOptions, "ro")
}

func (t MountTable) at(path string) []MountEntry {
	var found []MountEntry
	for _, e := range t.Entries {
		if e.Path == path {
			found = append(found, e)
		}
	}
	return found
}

func (t MountTable) below(path string) []MountEntry {
	var found []MountEntry
	for _, e := range t.Entries {
		if e.Path != path && beneath(e.Path, path) {
			found = append(found, e)
		}
	}
	return found
}

func (t MountTable) validateVolumePath(path, root string) error {
	for _, e := range t.Entries {
		if e.Path != path && beneath(e.Path, path) {
			return errors.New("volume path has a child mount")
		}
		if e.Path != root && e.Path != path && beneath(e.Path, root) && beneath(path, e.Path) {
			return errors.New("volume path crosses an unqualified ancestor mount")
		}
	}
	return nil
}
