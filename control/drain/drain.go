// Package drain moves every chunk replica off a node, while its volumes serve I/O.
//
// The node is marked draining (no new volumes are placed on it), and a move is requested for
// each of its chunk replicas, to the least loaded node that may take it. Each volume's target
// carries the moves out under its epoch: it adds the destination, resyncs it, and drops the
// source once the destination is in sync (docs/replication-protocol.md §7, moves). A volume
// without a target cannot move; it is reported, and moves when it is next attached.
package drain

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WitnessLabel marks a node that holds no volume data (as in the metadata service).
const WitnessLabel = "flaminio.io/witness"

// Progress is the state of a drain after one step.
type Progress struct {
	// Chunk replicas still on the node, and how many of them have a move pending.
	Remaining, Moving int
	// Volumes with replicas on the node and no target to move them.
	Unattached []string
	// Volumes whose membership the metadata service refuses to give, such as quarantined ones: this
	// drain moves none of their replicas. CheckDrain still counts them.
	Unavailable []string
	// PendingCreations and Incoming come from CheckDrain (docs/issues/78): earlier creating
	// reservations and recorded moves into the node. Printed when nonzero; Remaining==0 alone
	// never certifies completion.
	PendingCreations, Incoming uint64
}

func (p Progress) String() string {
	s := fmt.Sprintf("%d chunk replicas left, %d moving", p.Remaining, p.Moving)
	if p.PendingCreations > 0 {
		s += fmt.Sprintf("; %d pending creations", p.PendingCreations)
	}
	if p.Incoming > 0 {
		s += fmt.Sprintf("; %d incoming moves", p.Incoming)
	}
	if len(p.Unattached) > 0 {
		s += fmt.Sprintf("; waiting for a target: %v", p.Unattached)
	}
	if len(p.Unavailable) > 0 {
		s += fmt.Sprintf("; unavailable volumes: %v", p.Unavailable)
	}
	return s
}

// Step requests a move for every chunk replica on the node that has none pending, and
// reports what is left.
func Step(ctx context.Context, c metav1.MetadataServiceClient, node string) (Progress, error) {
	var p Progress
	nodes, err := c.ListNodes(ctx, &metav1.ListNodesRequest{})
	if err != nil {
		return p, err
	}
	ids, err := c.ListVolumes(ctx, &metav1.ListVolumesRequest{})
	if err != nil {
		return p, err
	}
	var vols []*metav1.Volume
	load := map[string]int{}
	for _, id := range ids.GetIds() {
		g, err := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: id})
		if status.Code(err) == codes.NotFound {
			continue // deleted since it was listed
		}
		if status.Code(err) == codes.FailedPrecondition {
			p.Unavailable = append(p.Unavailable, id)
			continue
		}
		if err != nil {
			return p, err
		}
		v := g.GetVolume()
		if v.GetIdentitySchema() != 2 {
			return p, status.Error(codes.FailedPrecondition, "drain requires identity membership")
		}
		vols = append(vols, v)
		for _, ch := range v.GetChunks() {
			for _, n := range replicaNodes(ch) {
				load[n]++
			}
			if to := ch.GetMovingToRef().GetNode(); to != "" {
				load[to]++
			}
		}
	}
	byID := map[string]*metav1.Node{}
	var candidates []string
	for _, n := range nodes.GetNodes() {
		byID[n.GetId()] = n
		if _, witness := n.GetLabels()[WitnessLabel]; n.GetId() != node && n.GetAlive() && !witness && !n.GetDraining() && n.GetStoreUuid() != "" && n.GetStoreGeneration() != 0 {
			candidates = append(candidates, n.GetId())
		}
	}
	for _, v := range vols {
		vp, moved, err := stepVolume(ctx, c, node, v, candidates, load, byID)
		if errors.Is(err, errVolumeGone) {
			// Deleted since it was listed: its replicas go with its tombstone (docs/issues/8), and the
			// moves it was given no longer weigh on their destinations.
			for _, to := range moved {
				load[to]--
			}
			continue
		}
		if err != nil {
			return p, err
		}
		p.Remaining += vp.Remaining
		p.Moving += vp.Moving
		p.Unattached = append(p.Unattached, vp.Unattached...)
	}
	return p, nil
}

// errVolumeGone reports a volume deleted since the step listed it.
var errVolumeGone = errors.New("volume deleted")

// stepVolume requests the moves of one volume's chunk replicas on the node, and reports what is
// left of it, and the destinations of the moves it was given.
func stepVolume(ctx context.Context, c metav1.MetadataServiceClient, node string, v *metav1.Volume,
	candidates []string, load map[string]int, nodes map[string]*metav1.Node) (p Progress, moved []string, err error) {
	waiting := false
	for i, ch := range v.GetChunks() {
		from := replicaOn(ch, node)
		if from == nil {
			continue
		}
		p.Remaining++
		if v.GetTarget() == "" {
			waiting = true
		}
		if ch.GetMovingFromRef() != nil {
			p.Moving++
			continue
		}
		to := leastLoaded(candidates, replicaNodes(ch), load)
		if to == "" {
			return p, moved, fmt.Errorf("volume %s chunk %d: no node to move to (live, not a witness, not draining, without a replica of it)", v.GetId(), i)
		}
		dest := nodes[to]
		if dest == nil || dest.GetStoreUuid() == "" || dest.GetStoreGeneration() == 0 {
			return p, moved, fmt.Errorf("volume %s chunk %d: destination %q has no observed store", v.GetId(), i, to)
		}
		r, err := c.MoveReplica(ctx, &metav1.MoveReplicaRequest{
			Volume: v.GetId(), Chunk: uint32(i), FirstEpoch: v.GetFirstEpoch(), ExpectedVer: ch.GetIsrVer(),
			FromRef: from, ToRef: &metav1.ReplicaRef{Node: to, DeviceUuid: dest.GetStoreUuid()},
			ExpectedStoreGeneration: dest.GetStoreGeneration(), Operation: moveOperation(v.GetId(), uint32(i), from, to, dest.GetStoreUuid()),
			LegacyIncarnation: v.GetLegacyIncarnation(),
		})
		if status.Code(err) == codes.NotFound {
			// The volume deleted since it was listed, or the destination gone: tell which.
			switch _, gerr := c.GetVolume(ctx, &metav1.GetVolumeRequest{Id: v.GetId()}); status.Code(gerr) {
			case codes.NotFound:
				return p, moved, errVolumeGone
			case codes.OK:
			default:
				return p, moved, gerr
			}
		}
		if err != nil {
			return p, moved, err
		}
		if r.GetApplied() {
			load[to]++
			moved = append(moved, to)
			p.Moving++
		}
	}
	if waiting {
		p.Unattached = append(p.Unattached, v.GetId())
	}
	return p, moved, nil
}

func replicaNodes(ch *metav1.ChunkMeta) []string {
	out := make([]string, 0, len(ch.GetReplicaRefs()))
	for _, r := range ch.GetReplicaRefs() {
		out = append(out, r.GetNode())
	}
	return out
}

func replicaOn(ch *metav1.ChunkMeta, node string) *metav1.ReplicaRef {
	for _, r := range ch.GetReplicaRefs() {
		if r.GetNode() == node {
			return r
		}
	}
	return nil
}

func moveOperation(volume string, chunk uint32, from *metav1.ReplicaRef, to, toUUID string) []byte {
	h := sha256.New()
	h.Write([]byte("FLDRAIN-MOVE-1"))
	h.Write([]byte(volume))
	var idx [4]byte
	binary.BigEndian.PutUint32(idx[:], chunk)
	h.Write(idx[:])
	h.Write([]byte(from.GetNode()))
	h.Write([]byte(from.GetDeviceUuid()))
	h.Write([]byte(to))
	h.Write([]byte(toUUID))
	sum := h.Sum(nil)
	return sum[:16]
}

func leastLoaded(candidates, exclude []string, load map[string]int) string {
	var ok []string
	for _, n := range candidates {
		if !slices.Contains(exclude, n) {
			ok = append(ok, n)
		}
	}
	sort.SliceStable(ok, func(i, j int) bool {
		if load[ok[i]] != load[ok[j]] {
			return load[ok[i]] < load[ok[j]]
		}
		return ok[i] < ok[j]
	})
	if len(ok) == 0 {
		return ""
	}
	return ok[0]
}

// Run marks the node draining and steps until CheckDrain reports complete for that generation,
// reporting progress after each step. Remaining==0 alone never succeeds (docs/issues/78).
func Run(ctx context.Context, c metav1.MetadataServiceClient, node string, interval time.Duration, report func(Progress)) error {
	mark, err := c.DrainNode(ctx, &metav1.DrainNodeRequest{Node: node, Draining: true})
	if err != nil {
		return err
	}
	generation := mark.GetGeneration()
	if generation == 0 {
		return status.Error(codes.FailedPrecondition, "drain generation is 0; CheckDrain is required")
	}
	for {
		p, err := Step(ctx, c, node)
		if err != nil {
			return err
		}
		check, err := c.CheckDrain(ctx, &metav1.CheckDrainRequest{Node: node, Generation: generation})
		if err != nil {
			return err
		}
		p.PendingCreations = check.GetPendingCreations()
		p.Incoming = check.GetIncomingMoves()
		report(p)
		if check.GetComplete() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
