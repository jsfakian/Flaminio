package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
)

// storeReport is what keeps a volume, or one of its chunks, from its full redundancy: stores its
// membership names that are not their nodes' present ones, and the work that waits for them.
type storeReport struct {
	Volume string  `json:"volume"`
	Chunk  *uint32 `json:"chunk,omitempty"`
	// Unreadable is why the volume could not be read, such as a quarantine.
	Unreadable string `json:"unreadable,omitempty"`
	// Blocked is why the chunk serves no I/O, or none until its nodes act.
	Blocked        string               `json:"blocked,omitempty"`
	LostISR        []*metav1.ReplicaRef `json:"lost_isr,omitempty"`
	Lost           []*metav1.ReplicaRef `json:"lost,omitempty"`
	Moving         string               `json:"moving,omitempty"`
	MovingTo       *metav1.ReplicaRef   `json:"moving_to,omitempty"`
	Released       []*metav1.ReplicaRef `json:"released,omitempty"`
	PendingInitial int                  `json:"pending_initial,omitempty"`
}

// chunkReport reports on one chunk, or nothing when it is as it should be.
func chunkReport(present map[string]domain.ReplicaRef, generations map[string]uint64, c *metav1.ChunkMeta) *storeReport {
	lost := func(r *metav1.ReplicaRef) bool {
		ref := domain.ReplicaRef{Node: r.GetNode(), DeviceUUID: r.GetDeviceUuid()}
		now, ok := present[ref.Node]
		return !ok || domain.ObservedLost(ref, now, generations[ref.Node])
	}
	r := &storeReport{Released: c.GetReleasedRefs(), PendingInitial: len(c.GetInitialPendingRefs())}
	for _, ref := range c.GetReplicaRefs() {
		if !lost(ref) {
			continue
		}
		inISR := slices.ContainsFunc(c.GetIsrRefs(), func(m *metav1.ReplicaRef) bool {
			return m.GetNode() == ref.GetNode() && m.GetDeviceUuid() == ref.GetDeviceUuid()
		})
		if inISR {
			r.LostISR = append(r.LostISR, ref)
		} else {
			r.Lost = append(r.Lost, ref)
		}
	}
	if to := c.GetMovingToRef(); to != nil {
		r.Moving, r.MovingTo = "move", to
		if c.GetMoveKind() == metav1.MoveKind_MOVE_KIND_REPLACEMENT {
			r.Moving = "replacement"
		}
	}
	switch {
	case len(c.GetIsrRefs()) > 0 && len(r.LostISR) == len(c.GetIsrRefs()):
		r.Blocked = "every store with the current data is lost"
	case r.PendingInitial > 0:
		r.Blocked = "initial replicas are not created yet"
	case r.MovingTo != nil && lost(r.MovingTo):
		r.Blocked = "the " + r.Moving + "'s destination store is lost"
	case len(r.Lost) > 0 && r.MovingTo == nil && len(r.Released) >= domain.MaxReleasedRefs:
		r.Blocked = "earlier stores have not deleted their copies: no replacement can start"
	}
	if r.Blocked == "" && len(r.LostISR)+len(r.Lost)+len(r.Released) == 0 && r.MovingTo == nil {
		return nil
	}
	return r
}

// readChunks reads a volume's chunks. Pages are of one revision: a change to a large volume starts
// its reading again, a few times.
func readChunks(ctx context.Context, c metav1.MetadataServiceClient, id string) (chunks []*metav1.ChunkMeta, err error) {
	for range 5 {
		if chunks, err = readChunksOnce(ctx, c, id); status.Code(err) != codes.Aborted {
			break
		}
	}
	return chunks, err
}

func readChunksOnce(ctx context.Context, c metav1.MetadataServiceClient, id string) ([]*metav1.ChunkMeta, error) {
	v, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	if err == nil {
		return v.GetVolume().GetChunks(), nil
	}
	var chunks []*metav1.ChunkMeta
	r := &metav1.ReadIdentityVolumePageRequest{Volume: id, Limit: 128}
	for {
		page, pageErr := c.ReadIdentityVolumePage(ctx, r)
		if pageErr != nil && len(chunks) == 0 && status.Code(pageErr) != codes.Aborted {
			return nil, err
		}
		if pageErr != nil {
			return nil, pageErr
		}
		for _, ch := range page.GetChunks() {
			chunks = append(chunks, ch.GetChunk())
		}
		if page.GetComplete() {
			return chunks, nil
		}
		h := page.GetHeader()
		r.FirstEpoch, r.LegacyIncarnation, r.NextChunk = h.GetFirstEpoch(), h.GetLegacyIncarnation(), page.GetNextChunk()
		r.ExpectedHeaderRevision, r.ExpectedReplicaGateRevision = page.GetHeaderRevision(), page.GetReplicaGateRevision()
	}
}

// reportStores writes one JSON line for each volume and chunk with something to report.
func reportStores(ctx context.Context, c metav1.MetadataServiceClient, only string, out io.Writer) error {
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return err
	}
	present, generations := map[string]domain.ReplicaRef{}, map[string]uint64{}
	for _, n := range nodes.GetNodes() {
		present[n.GetId()] = domain.ReplicaRef{Node: n.GetId(), DeviceUUID: n.GetStoreUuid()}
		generations[n.GetId()] = n.GetStoreGeneration()
	}
	ids := []string{only}
	if only == "" {
		volumes, err := c.ListVolumes(ctx, &metav1.ListVolumesRequest{})
		if err != nil {
			return err
		}
		ids = volumes.GetIds()
	}
	enc := json.NewEncoder(out)
	for _, id := range ids {
		chunks, err := readChunks(ctx, c, id)
		switch status.Code(err) {
		case codes.OK:
		case codes.FailedPrecondition, codes.DataLoss, codes.Aborted:
			if err := enc.Encode(storeReport{Volume: id, Unreadable: status.Convert(err).Message()}); err != nil {
				return err
			}
			continue
		case codes.NotFound:
			if only == "" {
				continue // Deleted since it was listed.
			}
			return err
		default:
			return err
		}
		for i, ch := range chunks {
			if r := chunkReport(present, generations, ch); r != nil {
				n := uint32(i)
				r.Volume, r.Chunk = id, &n
				if err := enc.Encode(r); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
