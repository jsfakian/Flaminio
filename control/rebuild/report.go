package rebuild

import (
	"fmt"
	"slices"

	"github.com/flaminio/flaminio/control/relocate"
)

// Reason is why a chunk's lost replica gets no move, or its move cannot go on (S15).
type Reason string

const (
	NoDestination     Reason = "no_destination"
	Releases          Reason = "releases"
	NoTarget          Reason = "no_target"
	NoMaintenanceNode Reason = "no_maintenance_node"
	ISRMinimum        Reason = "isr_minimum"
	DestinationLost   Reason = "destination_lost"
)

var reasons = []Reason{NoDestination, Releases, NoTarget, NoMaintenanceNode, ISRMinimum, DestinationLost}

type block struct {
	reason Reason
	detail string
}

// Report is what is left to rebuild (S16).
type Report struct {
	// Every failed node, by id.
	Nodes []NodeReport `json:"nodes"`
	// Volumes whose membership the metadata service cannot give: the counts leave them out.
	UnavailableVolumes []string `json:"unavailable_volumes"`
}

// NodeReport is what is left to rebuild of one failed node.
type NodeReport struct {
	Node string `json:"node"`
	// No chunk names the node as a replica or in a move, and every volume could be read.
	Reprotected bool `json:"reprotected"`
	// Chunk replicas on the node, in all and by the redundancy of their chunks. Not the copy that a
	// pending move was bringing there: its source still has the replica.
	LostReplicas     int               `json:"lost_replicas"`
	LostByRedundancy []RedundancyCount `json:"lost_by_redundancy"`
	// Moves pending off the node, and to it.
	MovesPending int `json:"moves_pending"`
	MovesToNode  int `json:"moves_to_node"`
	// By reason, in the order of S15.
	Blocked []BlockedReason `json:"blocked"`
}

// RedundancyCount counts the lost replicas whose chunk has Redundancy in-sync replicas on active
// nodes.
type RedundancyCount struct {
	Redundancy int `json:"redundancy"`
	Replicas   int `json:"replicas"`
}

// BlockedReason is the chunks blocked for one reason.
type BlockedReason struct {
	Reason  Reason          `json:"reason"`
	Chunks  int             `json:"chunks"`
	Volumes []BlockedVolume `json:"volumes"`
}

// BlockedVolume is the chunks of one volume blocked for one reason. Detail is the first one's.
type BlockedVolume struct {
	Volume string `json:"volume"`
	Detail string `json:"detail"`
	Chunks []int  `json:"chunks"`
}

// eachNamed calls f for each failed node and each chunk that names it, as a replica or in a move.
func (p *pass) eachNamed(f func(node string, v *volume, chunk int)) {
	for _, node := range p.failed {
		for _, v := range p.vols {
			for i, ch := range v.GetChunks() {
				if relocate.ReplicaOn(ch, node) != nil || ch.GetMovingFromRef().GetNode() == node || ch.GetMovingToRef().GetNode() == node {
					f(node, v, i)
				}
			}
		}
	}
}

// blockOf is why the chunk is blocked, the first reason that applies; the zero block if it is not.
func (p *pass) blockOf(v *volume, chunk int) block {
	ch := v.GetChunks()[chunk]
	pending := ch.GetMovingFromRef() != nil
	if b, ok := v.blocks[chunk]; ok && !pending {
		return b
	}
	target := v.target
	if v.GetHeld() {
		target = relocate.Target{State: relocate.InUse, Node: v.GetTarget()}
	}
	if target.State == relocate.InUse && !p.nodes[target.Node].GetAlive() {
		return block{NoTarget, fmt.Sprintf("the target's node %q is not alive", target.Node)}
	}
	if p.belowMinimum(v, ch) {
		return p.atMinimum(v, ch)
	}
	if !pending {
		return block{}
	}
	if b := p.stuck(v, ch); b.reason != "" {
		return b
	}
	switch target.State {
	case relocate.NotAsked:
		for i, other := range v.GetChunks() {
			if b := p.stuck(v, other); b.reason != "" {
				return block{b.reason, fmt.Sprintf("waits for chunk %d: %s", i, b.detail)}
			}
		}
	case relocate.NoNode:
		return block{NoMaintenanceNode, "no eligible node"}
	case relocate.Refused:
		return block{NoMaintenanceNode, target.Why}
	}
	return block{}
}

func (p *pass) report() Report {
	rep := Report{Nodes: []NodeReport{}, UnavailableVolumes: append([]string{}, p.unavailable...)}
	slices.Sort(rep.UnavailableVolumes)
	at := map[string]*NodeReport{}
	for _, node := range p.failed {
		rep.Nodes = append(rep.Nodes, NodeReport{Node: node, Reprotected: len(p.unavailable) == 0, LostByRedundancy: []RedundancyCount{}, Blocked: []BlockedReason{}})
	}
	for i := range rep.Nodes {
		at[rep.Nodes[i].Node] = &rep.Nodes[i]
	}
	blocked := map[string]map[Reason]*BlockedReason{}
	p.eachNamed(func(node string, v *volume, chunk int) {
		n, ch := at[node], v.GetChunks()[chunk]
		n.Reprotected = false
		moveTo := ch.GetMovingToRef().GetNode() == node
		if relocate.ReplicaOn(ch, node) != nil && !moveTo {
			n.LostReplicas++
			n.countRedundancy(p.redundancy(ch))
		}
		if ch.GetMovingFromRef().GetNode() == node {
			n.MovesPending++
		}
		if moveTo {
			n.MovesToNode++
		}
		b := p.blockOf(v, chunk)
		if b.reason == "" {
			return
		}
		if blocked[node] == nil {
			blocked[node] = map[Reason]*BlockedReason{}
		}
		r := blocked[node][b.reason]
		if r == nil {
			r = &BlockedReason{Reason: b.reason}
			blocked[node][b.reason] = r
		}
		r.Chunks++
		if last := len(r.Volumes) - 1; last < 0 || r.Volumes[last].Volume != v.GetId() {
			r.Volumes = append(r.Volumes, BlockedVolume{Volume: v.GetId(), Detail: b.detail})
		}
		vol := &r.Volumes[len(r.Volumes)-1]
		vol.Chunks = append(vol.Chunks, chunk)
	})
	for node, by := range blocked {
		for _, reason := range reasons {
			if r := by[reason]; r != nil {
				at[node].Blocked = append(at[node].Blocked, *r)
			}
		}
	}
	return rep
}

func (n *NodeReport) countRedundancy(redundancy int) {
	i, found := slices.BinarySearchFunc(n.LostByRedundancy, redundancy, func(c RedundancyCount, r int) int { return c.Redundancy - r })
	if !found {
		n.LostByRedundancy = slices.Insert(n.LostByRedundancy, i, RedundancyCount{Redundancy: redundancy})
	}
	n.LostByRedundancy[i].Replicas++
}
