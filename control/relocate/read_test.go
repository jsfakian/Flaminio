package relocate

import (
	"cmp"
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
)

// pages serves a paged volume of three chunks, a chunk in each page. edit may replace an answer.
type pages struct {
	whole error
	reads int
	edit  func(read int, r *metav1.ReadIdentityVolumePageRequest, p *metav1.ReadIdentityVolumePageResponse) error
}

func (c *pages) GetVolume(context.Context, *metav1.GetVolumeRequest, ...grpc.CallOption) (*metav1.GetVolumeResponse, error) {
	if c.whole == nil {
		return &metav1.GetVolumeResponse{Volume: &metav1.Volume{Id: "whole"}}, nil
	}
	return nil, c.whole
}

func (c *pages) ReadIdentityVolumePage(_ context.Context, r *metav1.ReadIdentityVolumePageRequest, _ ...grpc.CallOption) (*metav1.ReadIdentityVolumePageResponse, error) {
	c.reads++
	if first := r.NextChunk == 0; first != (r.ExpectedHeaderRevision == 0) || !first && (r.ExpectedHeaderRevision != 7 || r.ExpectedReplicaGateRevision != 8 || r.FirstEpoch != 5) {
		return nil, status.Error(codes.InvalidArgument, "page predicates")
	}
	p := &metav1.ReadIdentityVolumePageResponse{Header: &metav1.Volume{Id: r.Volume, FirstEpoch: 5}, HeaderRevision: 7, ReplicaGateRevision: 8,
		NextChunk: r.NextChunk + 1, Complete: r.NextChunk == 2,
		Chunks: []*metav1.IndexedChunk{{Index: r.NextChunk, Chunk: &metav1.ChunkMeta{IsrVer: uint64(r.NextChunk)}}}}
	if c.edit != nil {
		if err := c.edit(c.reads, r, p); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func TestReadVolume(t *testing.T) {
	paged := status.Error(codes.FailedPrecondition, "paged volume")
	type request = metav1.ReadIdentityVolumePageRequest
	type response = metav1.ReadIdentityVolumePageResponse
	fail := func(code codes.Code) func(int, *request, *response) error {
		return func(int, *request, *response) error { return status.Error(code, "page") }
	}
	changed := func(chunk uint32, times int) func(int, *request, *response) error {
		return func(_ int, r *request, _ *response) error {
			if r.NextChunk == chunk && times > 0 {
				times--
				return status.Error(codes.Aborted, "page predicates changed")
			}
			return nil
		}
	}
	for name, x := range map[string]struct {
		whole error
		edit  func(int, *request, *response) error
		code  codes.Code
		text  string // of the error
		reads int
	}{
		"whole":                     {reads: 0},
		"paged":                     {whole: paged, reads: 3},
		"changed at the first page": {whole: paged, edit: changed(0, 4), reads: 7},
		// Each refusal costs the first page again, and none of the chunks read.
		"changed at the last page": {whole: paged, edit: changed(2, 4), reads: 11},
		"changed three times at two pages": {whole: paged, edit: func() func(int, *request, *response) error {
			second, third := changed(1, 3), changed(2, 3)
			return func(n int, r *request, p *response) error { return cmp.Or(second(n, r, p), third(n, r, p)) }
		}(), reads: 15},
		"changed each time":          {whole: paged, edit: changed(1, 100), code: codes.FailedPrecondition, text: `volume "v" changed at each of 5 reads of its chunks from 1 on`, reads: 10},
		"quarantined":                {whole: status.Error(codes.FailedPrecondition, "volume is quarantined"), code: codes.FailedPrecondition, text: "volume is quarantined"},
		"a chunk of it quarantined":  {whole: paged, edit: fail(codes.FailedPrecondition), code: codes.FailedPrecondition, text: "page", reads: 1},
		"a service without pages":    {whole: paged, edit: fail(codes.Unimplemented), code: codes.FailedPrecondition, text: "paged volume", reads: 1},
		"deleted before its pages":   {whole: paged, edit: fail(codes.NotFound), code: codes.NotFound, text: "page", reads: 1},
		"damaged":                    {whole: paged, edit: fail(codes.DataLoss), code: codes.DataLoss, text: "page", reads: 1},
		"service lost":               {whole: paged, edit: fail(codes.Unavailable), code: codes.Unavailable, text: "page", reads: 1},
		"another error of the whole": {whole: status.Error(codes.Unavailable, "etcd"), code: codes.Unavailable, text: "etcd"},
		"a chunk left out":           {whole: paged, edit: func(_ int, _ *request, p *response) error { p.Chunks[0].Index++; return nil }, code: codes.Internal, text: `volume "v": a page lacks chunk 0`, reads: 1},
		"a page that does not go on": {whole: paged, edit: func(_ int, r *request, p *response) error { p.NextChunk = r.NextChunk; return nil }, code: codes.Internal, text: `volume "v": its pages do not go on after chunk 1`, reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := &pages{whole: x.whole, edit: x.edit}
			v, err := ReadVolume(t.Context(), c, "v")
			if status.Code(err) != x.code || status.Convert(err).Message() != x.text || c.reads != x.reads {
				t.Fatalf("%v after %d page reads", err, c.reads)
			}
			if err != nil || x.whole == nil {
				if (v == nil) != (err != nil) {
					t.Fatal(v, err)
				}
				return
			}
			if v.Id != "v" || len(v.Chunks) != 3 || v.Chunks[0].IsrVer != 0 || v.Chunks[2].IsrVer != 2 {
				t.Fatalf("%v", v)
			}
		})
	}
}

// Chunks read before a change are kept, unless it is another volume by then.
func TestReadVolumeGoesOnAfterAChange(t *testing.T) {
	for _, anew := range []bool{false, true} {
		changed := false
		c := &pages{whole: status.Error(codes.FailedPrecondition, "paged volume")}
		c.edit = func(_ int, r *metav1.ReadIdentityVolumePageRequest, p *metav1.ReadIdentityVolumePageResponse) error {
			if r.NextChunk == 2 && !changed {
				changed = true
				return status.Error(codes.Aborted, "page predicates changed")
			}
			if changed {
				p.Header.Epoch = 9
				p.Chunks[0].Chunk.IsrVer += 10
				if anew {
					p.Header.LegacyIncarnation = []byte{1}
				}
			}
			return nil
		}
		v, err := ReadVolume(t.Context(), c, "v")
		want := []uint64{0, 1, 12}
		if anew {
			want = []uint64{10, 11, 12}
		}
		if err != nil || v.Epoch != 9 || len(v.Chunks) != 3 {
			t.Fatal(v, err)
		}
		for i, ch := range v.Chunks {
			if ch.IsrVer != want[i] {
				t.Errorf("anew %v: chunk %d of version %d", anew, i, ch.IsrVer)
			}
		}
	}
}
