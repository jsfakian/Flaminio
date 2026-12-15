package csi

import (
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/flaminio/flaminio/meta/domain"
)

// normalizeCapability turns a CSI capability and the request's readonly field into the
// durable capability the owner store validates (79-U5b) and the effective readonly: the
// request OR reader-only access OR an explicit ro flag (design, Access and cleanup).
// Every refusal is InvalidArgument and happens before any side effect (S1). Mount flags
// are never echoed: a refused flag could carry a secret or control bytes.
func normalizeCapability(vc *csi.VolumeCapability, readonly bool) (ownerCapability, bool, error) {
	if vc == nil {
		return ownerCapability{}, false, status.Error(codes.InvalidArgument, "volume capability is required")
	}
	mode := vc.GetAccessMode().GetMode()
	switch mode {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
	default:
		return ownerCapability{}, false, status.Errorf(codes.InvalidArgument, "access mode %s: a volume is served from one node at a time", mode)
	}
	readonly = readonly || mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	c := ownerCapability{AccessMode: uint32(mode), Flags: []string{}}
	switch {
	case vc.GetBlock() != nil:
		c.AccessType = "block"
	case vc.GetMount() != nil:
		m := vc.GetMount()
		switch m.GetFsType() {
		case "", "ext4":
		default:
			return ownerCapability{}, false, status.Error(codes.InvalidArgument, "filesystem type: ext4 only")
		}
		// This node advertises no VOLUME_MOUNT_GROUP; a group it would ignore is refused.
		if m.GetVolumeMountGroup() != "" {
			return ownerCapability{}, false, status.Error(codes.InvalidArgument, "volume mount group is not supported")
		}
		c.AccessType, c.FSType = "mount", "ext4"
		for i, f := range m.GetMountFlags() {
			// The allowlist admits single exact flags only, so it also refuses commas,
			// whitespace, control bytes, case variants and option values.
			if !capabilityFlags[f] {
				return ownerCapability{}, false, status.Errorf(codes.InvalidArgument, "mount flag %d is not supported", i)
			}
			c.Flags = append(c.Flags, f)
		}
		// Filesystems are always nosuid,nodev (design, Inputs and pinned paths).
		c.Flags = append(c.Flags, "nosuid", "nodev")
		slices.Sort(c.Flags)
		c.Flags = slices.Compact(c.Flags)
	default:
		return ownerCapability{}, false, status.Error(codes.InvalidArgument, "access type: block or mount")
	}
	readonly = readonly || slices.Contains(c.Flags, "ro")
	// The store's validation is the contract. It refuses what normalization leaves to
	// it: ro with rw, two atime modes and rw under effective readonly.
	if err := c.validate(readonly); err != nil {
		return ownerCapability{}, false, status.Errorf(codes.InvalidArgument, "capability: %v", err)
	}
	return c, readonly, nil
}

// profile is the immutable create/use profile a normalized capability requests.
func (c ownerCapability) profile() domain.UseProfile {
	if c.AccessType == "block" {
		return domain.UseProfileRaw
	}
	return domain.UseProfileExt4
}

// requestProfile normalizes every capability of a request and requires them all to agree
// on block versus filesystem and the filesystem type (initialization appendix: mixed
// requests fail InvalidArgument before creation).
func requestProfile(caps []*csi.VolumeCapability) (domain.UseProfile, error) {
	if len(caps) == 0 {
		return domain.UseProfileUnknown, status.Error(codes.InvalidArgument, "no volume capabilities")
	}
	var first ownerCapability
	for i, vc := range caps {
		c, _, err := normalizeCapability(vc, false)
		if err != nil {
			return domain.UseProfileUnknown, err
		}
		if i == 0 {
			first = c
		} else if c.AccessType != first.AccessType || c.FSType != first.FSType {
			return domain.UseProfileUnknown, status.Error(codes.InvalidArgument, "capabilities mix block and filesystem access or filesystem types")
		}
	}
	return first.profile(), nil
}

// checkPublication applies the supported single-node access-mode table to a new
// publication at a path other than those of the stage's recorded publications (S4).
// The publication keeps its stage's access type, filesystem and access mode; only
// SINGLE_NODE_MULTI_WRITER admits more than one publication at a time, and only when
// every one of them is SINGLE_NODE_MULTI_WRITER. Readonly is per publication. A refusal
// is FailedPrecondition; a same-path incompatible retry is the caller's AlreadyExists.
func checkPublication(stage ownerCapability, existing []ownerCapability, next ownerCapability) error {
	if next.AccessType != stage.AccessType || next.FSType != stage.FSType || next.AccessMode != stage.AccessMode {
		return status.Error(codes.FailedPrecondition, "publication capability differs from its stage's")
	}
	if len(existing) == 0 {
		return nil
	}
	multi := uint32(csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER)
	if next.AccessMode != multi || slices.ContainsFunc(existing, func(c ownerCapability) bool { return c.AccessMode != multi }) {
		return status.Error(codes.FailedPrecondition, "access mode admits one publication at a time")
	}
	return nil
}
