package csi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	digest    [32]byte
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

// collectDeviceUses keeps complete traversal and classification independent of
// OS inspection. inspect must verify one mounted root and supply a diskseq for a
// block node matching expected.Rdev; an inspection failure never means "unused".
func collectDeviceUses(t MountTable, expected DeviceIdentity, inspect func(MountEntry) (MountStat, error)) (DeviceUseSnapshot, error) {
	snapshot := DeviceUseSnapshot{Table: t}
	paths := make(map[string]bool, len(t.Entries))
	for _, e := range t.Entries {
		if paths[e.Path] {
			return DeviceUseSnapshot{}, errors.New("stacked mounts prevent a complete device-use snapshot")
		}
		paths[e.Path] = true
		actual, err := inspect(e)
		if err != nil {
			return DeviceUseSnapshot{}, fmt.Errorf("inspect mount %d: %w", e.ID, err)
		}
		if actual.MountID != e.ID || actual.Device != e.Device {
			return DeviceUseSnapshot{}, errors.New("mounted object differs from snapshot topology")
		}
		block := actual.Mode&os.ModeDevice != 0 && actual.Mode&os.ModeCharDevice == 0
		if block && actual.Rdev == expected.Rdev {
			if actual.Diskseq != expected.Diskseq {
				return DeviceUseSnapshot{}, errors.New("bound block lifetime changed or is ambiguous")
			}
			snapshot.Uses = append(snapshot.Uses, DeviceUse{Mount: e, Stat: actual, Block: true})
		} else if !block && e.Device == expected.Rdev {
			snapshot.Uses = append(snapshot.Uses, DeviceUse{Mount: e, Stat: actual})
		}
	}
	return snapshot, nil
}

func mountField(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			if i+3 >= len(s) {
				return "", errors.New("truncated mountinfo escape")
			}
			switch s[i+1 : i+4] {
			case "040":
				c = ' '
			case "011":
				c = '\t'
			case "012":
				c = '\n'
			case "134":
				c = '\\'
			default:
				return "", errors.New("invalid mountinfo escape")
			}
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
	t := MountTable{digest: sha256.Sum256(data)}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), 1<<20)
	ids := make(map[uint64]bool)
	for sc.Scan() {
		f := strings.Split(sc.Text(), " ")
		if len(f) < 10 || len(t.Entries) == maxMountEntries {
			return MountTable{}, errors.New("invalid or oversized mountinfo rows")
		}
		for _, v := range f {
			if v == "" {
				return MountTable{}, errors.New("empty mountinfo field")
			}
		}
		sep := 6
		for sep < len(f) && f[sep] != "-" {
			sep++
		}
		if sep+4 != len(f) {
			return MountTable{}, errors.New("invalid mountinfo separator")
		}
		var e MountEntry
		if e.ID, err = decimal(f[0], 64); err != nil || e.ID == 0 || ids[e.ID] {
			return MountTable{}, errors.New("invalid or duplicate mount ID")
		}
		if e.ParentID, err = decimal(f[1], 64); err != nil || e.ParentID == 0 || e.ParentID == e.ID {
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
	// Parents outside this namespace/chroot view are legitimate. Cycles are not.
	done := make(map[uint64]bool, len(parents))
	for id := range parents {
		chain := make(map[uint64]bool)
		for p := id; !done[p]; p = parents[p] {
			if _, present := parents[p]; !present {
				break
			}
			if chain[p] {
				return MountTable{}, errors.New("mountinfo parent cycle")
			}
			chain[p] = true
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
