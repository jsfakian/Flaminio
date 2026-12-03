// Package fixture builds the independent maximum future-view contract fixtures for Go/Rust tests.
package fixture

import (
	"fmt"
	"strings"

	"github.com/flaminio/flaminio/meta/domain"
)

// Caps are approved literals, deliberately independent of the admission implementation.
var Caps = [...]int{5136, 3880, 3118, 2606, 2238}

func VolumeID(r int) string {
	s := fmt.Sprintf("geometry-r%d-", r)
	return s + strings.Repeat("x", 128-len(s))
}
func NodeID(i int) string { s := fmt.Sprintf("n%d-", i); return s + strings.Repeat("x", 128-len(s)) }

const InitializationOperation = "12345678-1234-4234-8234-123456789abc"

func InitializationVolumeID(r int) string {
	s := fmt.Sprintf("initialization-r%d-", r)
	return s + strings.Repeat("x", 128-len(s))
}

// InitializationVolume retains every maximum-width identity field. Its real RPC flow can
// reserve at MAX-1 and attach normally at MAX, while all epochs occupy ten wire bytes.
func InitializationVolume(r int) *domain.Volume {
	v := Volume(r)
	v.ID = InitializationVolumeID(r)
	v.FirstEpoch, v.Epoch = ^uint64(0)-3, ^uint64(0)-2
	v.AdmissionGeneration = 1<<63 - 1
	v.CreateSpec.UseProfile = domain.UseProfileExt4
	v.CreateSpec.PreferNode = NodeID(0)
	v.CreateSpec.Domain, v.CreateSpec.Policy = domain.DomainZone, domain.PolicyBestEffort
	v.Use = &domain.UseAuthority{Schema: 1, Profile: domain.UseProfileExt4, State: domain.UseFreshFs}
	return v
}

// Volume is the largest legal chunk/member shape, including temporary move growth.
// Epoch is one below max so the real Attach RPC can reach max without overflow.
func Volume(r int) *domain.Volume {
	n := Caps[r-1]
	members := make([]string, r+1)
	for i := range members {
		members[i] = NodeID(i)
	}
	spec := domain.Spec{ID: VolumeID(r), SizeBytes: uint64(n) << 30, ChunkBytes: 1 << 30, Replicas: uint32(r), MinISR: uint32(r)}
	identity := domain.CreateSpecFrom(spec)
	v := &domain.Volume{Header: domain.Header{ID: spec.ID, SizeBytes: spec.SizeBytes, ChunkBytes: spec.ChunkBytes, Replicas: spec.Replicas, MinISR: spec.MinISR, Epoch: ^uint64(0) - 1, FirstEpoch: 1, Target: members[0], CreateOperation: fmt.Sprintf("%032x", r), CreateSpec: &identity}, Chunks: make([]domain.Chunk, n)}
	for i := range v.Chunks {
		v.Chunks[i] = domain.Chunk{Replicas: members, ISR: members, ISRVer: ^uint64(0), Moving: &domain.Move{From: members[0], To: members[r]}}
	}
	return v
}
