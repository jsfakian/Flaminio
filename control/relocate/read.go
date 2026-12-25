package relocate

import (
	"bytes"
	"context"
	"strings"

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
	pageTries  = 5
)

// Unreadable reports an answer that concerns one volume, whose records the service cannot give.
func Unreadable(err error) bool {
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.DataLoss, codes.Internal:
		return true
	}
	return false
}

// ReadVolume reads a volume with its chunks: by pages if it is paged_legacy, too large for one reply.
func ReadVolume(ctx context.Context, c VolumeReader, id string) (*metav1.Volume, error) {
	g, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
	// As the data plane tells it (flaminio-node/src/lookup.rs).
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "paged") {
		return g.GetVolume(), err
	}
	v, pageErr := readPages(ctx, c, id)
	if status.Code(pageErr) == codes.Unimplemented {
		return nil, err
	}
	return v, pageErr
}

// readPages goes on where it was if the volume changes meanwhile, as each move and ISR change does. So
// its chunks may be of different moments, each as it was when read: a request made from one compares
// that chunk. The header is the last one read. A volume that changes at each of the tries of one page is
// FailedPrecondition, so that it holds up no other.
func readPages(ctx context.Context, c VolumeReader, id string) (*metav1.Volume, error) {
	var (
		chunks []*metav1.ChunkMeta
		last   *metav1.Volume // the header that the chunks were read under
		tries  int
	)
	r := &metav1.ReadIdentityVolumePageRequest{Volume: id, Limit: pageChunks}
	for {
		page, err := c.ReadIdentityVolumePage(ctx, r)
		if status.Code(err) == codes.Aborted {
			if tries++; tries == pageTries {
				return nil, status.Errorf(codes.FailedPrecondition, "volume %q changed at each of %d reads of its chunks from %d on", id, pageTries, len(chunks))
			}
			// The first page takes the volume as it is now.
			r = &metav1.ReadIdentityVolumePageRequest{Volume: id, Limit: pageChunks}
			if len(chunks) > 0 {
				r.Limit = 1
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		h := page.GetHeader()
		if h == nil {
			return nil, status.Errorf(codes.Internal, "volume %q: a page without a header", id)
		}
		if last != nil && (h.GetFirstEpoch() != last.GetFirstEpoch() || !bytes.Equal(h.GetLegacyIncarnation(), last.GetLegacyIncarnation())) {
			chunks = nil // another volume of the same name
		}
		last = h
		next := uint64(page.GetNextChunk())
		if r.NextChunk > 0 || len(chunks) == 0 {
			tries = 0
			for _, row := range page.GetChunks() {
				// A chunk is known by its place in the volume.
				if row.GetChunk() == nil || uint64(row.GetIndex()) != uint64(len(chunks)) {
					return nil, status.Errorf(codes.Internal, "volume %q: a page lacks chunk %d", id, len(chunks))
				}
				chunks = append(chunks, row.GetChunk())
			}
			if page.GetComplete() {
				h.Chunks = chunks
				return h, nil
			}
			if next <= uint64(r.NextChunk) || next != uint64(len(chunks)) {
				return nil, status.Errorf(codes.Internal, "volume %q: its pages do not go on after chunk %d", id, len(chunks))
			}
		}
		r = &metav1.ReadIdentityVolumePageRequest{
			Volume: id, Limit: pageChunks, NextChunk: uint32(len(chunks)), FirstEpoch: h.GetFirstEpoch(), LegacyIncarnation: h.GetLegacyIncarnation(),
			ExpectedHeaderRevision: page.GetHeaderRevision(), ExpectedReplicaGateRevision: page.GetReplicaGateRevision(),
		}
	}
}
