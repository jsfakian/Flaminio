package relocate

import (
	"context"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// VolumeReader is the part of the metadata service that reads a volume of any size.
type VolumeReader interface {
	GetVolume(context.Context, *metav1.GetVolumeRequest, ...grpc.CallOption) (*metav1.GetVolumeResponse, error)
	ReadIdentityVolumePage(context.Context, *metav1.ReadIdentityVolumePageRequest, ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error)
}

const (
	pageChunks = 128 // the most that the service gives
	pageReads  = 5
)

// ReadVolume reads a volume with its chunks: by pages if it is paged_legacy, too large for one reply.
// Its pages are of one revision, so a change to the volume starts the reading again. One that changes
// each time is FailedPrecondition, as any volume that cannot be read now: it holds up no other.
func ReadVolume(ctx context.Context, c VolumeReader, id string) (*metav1.Volume, error) {
	g, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	if status.Code(err) != codes.FailedPrecondition {
		return g.GetVolume(), err
	}
	for range pageReads {
		v, pageErr := readPages(ctx, c, id)
		switch status.Code(pageErr) {
		case codes.Aborted:
			continue
		case codes.FailedPrecondition, codes.Unimplemented:
			return nil, err // not paged, or quarantined; or a service without pages
		}
		return v, pageErr
	}
	return nil, status.Errorf(codes.FailedPrecondition, "volume %q changed during each of %d reads of its pages", id, pageReads)
}

func readPages(ctx context.Context, c VolumeReader, id string) (*metav1.Volume, error) {
	var chunks []*metav1.ChunkMeta
	r := &metav1.ReadIdentityVolumePageRequest{Volume: id, Limit: pageChunks}
	for {
		page, err := c.ReadIdentityVolumePage(ctx, r)
		if err != nil {
			return nil, err
		}
		for _, row := range page.GetChunks() {
			// A chunk is known by its place in the volume.
			if row.GetChunk() == nil || uint64(row.GetIndex()) != uint64(len(chunks)) {
				return nil, status.Errorf(codes.Internal, "volume %q: a page lacks chunk %d", id, len(chunks))
			}
			chunks = append(chunks, row.GetChunk())
		}
		h := page.GetHeader()
		if page.GetComplete() && h != nil {
			h.Chunks = chunks
			return h, nil
		}
		if h == nil || page.GetNextChunk() <= r.NextChunk || uint64(page.GetNextChunk()) != uint64(len(chunks)) {
			return nil, status.Errorf(codes.Internal, "volume %q: its pages do not go on after chunk %d", id, len(chunks))
		}
		r.FirstEpoch, r.LegacyIncarnation, r.NextChunk = h.GetFirstEpoch(), h.GetLegacyIncarnation(), page.GetNextChunk()
		r.ExpectedHeaderRevision, r.ExpectedReplicaGateRevision = page.GetHeaderRevision(), page.GetReplicaGateRevision()
	}
}
