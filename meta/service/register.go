package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

func (s *Service) registerIdentityNode(ctx context.Context, n *metav1.Node) (*metav1.RegisterNodeResponse, error) {
	mode, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, err
	}
	_ = mode
	caller, authenticated := callerOf(ctx)
	uuid := n.GetStoreUuid()
	if uuid != "" {
		if authenticated && (caller.Component != "io" || caller.Node != n.GetId()) {
			return nil, status.Error(codes.PermissionDenied, "only that node's data plane reports a store")
		}
	} else if authenticated && caller.Component == "io" {
		return nil, errStatus(fmt.Errorf("%w: data-plane registration requires the opened store uuid", domain.ErrInvalid))
	}
	key := nodeKey(n.GetId())
	for attempt := range retries {
		if attempt > 0 {
			if err := backoff(ctx, attempt); err != nil {
				return nil, errStatus(err)
			}
		}
		if _, err := s.ensurePlacementGate(ctx); err != nil {
			return nil, errStatus(err)
		}
		markRev, err := s.refuseForgotten(ctx, n.GetId())
		if err != nil {
			return nil, err
		}
		e, ok, err := s.kv.Get(ctx, key)
		if err != nil {
			return nil, errStatus(err)
		}
		// A new node starts with a ledger of nothing; one registered before ledgers has none until
		// InitCapacity.
		var newLedger []kv.Cmp
		var newLedgerOps []kv.Op
		if !ok {
			ledgers, err := s.readLedgers(ctx, []string{n.GetId()})
			if err != nil {
				return nil, errStatus(err)
			}
			if l := ledgers[n.GetId()]; l.rev == 0 {
				b, err := domain.EncodeLedger(domain.Ledger{})
				if err != nil {
					return nil, errStatus(err)
				}
				newLedger, newLedgerOps = []kv.Cmp{{Key: l.key}}, []kv.Op{{Key: l.key, Value: b}}
			}
		}
		var rec nodeRecord
		corrupt := ok && json.Unmarshal(e.Value, &rec) != nil
		if corrupt {
			rec = nodeRecord{}
			ok = false
		}
		address := n.GetAddress()
		if address == "" {
			if rec.Address == "" {
				return nil, errStatus(fmt.Errorf("%w: node %q has no address on record: it registers with one first",
					domain.ErrNotFound, n.GetId()))
			}
			address = rec.Address
		}
		labels := map[string]string{}
		maps.Copy(labels, rec.Labels)
		maps.Copy(labels, n.GetLabels())
		life, lifeRev, lifeOK, err := s.readLifetime(ctx, n.GetId())
		if err != nil {
			return nil, errStatus(err)
		}
		st, err := s.readNodeState(ctx, n.GetId())
		if err != nil {
			return nil, errStatus(err)
		}
		// Nothing removes a label, and a witness has no state: its own agent could else take a failed
		// node out of the states.
		newWitness := isWitness(labels) && !isWitness(rec.Labels)
		if newWitness && (uuid != "" || lifeRev != 0 || st.rev != 0) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"node %q has a store or a state: it cannot become a witness, which has the label before its first heartbeat", n.GetId())
		}
		if uuid == "" {
			if !ok && rec.Address == "" && address == "" {
				return nil, errStatus(fmt.Errorf("%w: node %q has no address on record: it registers with one first",
					domain.ErrNotFound, n.GetId()))
			}
			if ok && rec.Address == address && maps.Equal(rec.Labels, labels) {
				return &metav1.RegisterNodeResponse{}, nil
			}
			var absent []kv.Cmp
			if newWitness {
				absent = []kv.Cmp{{Key: storeLifetimeKey(n.GetId())}, {Key: nodeStateKey(n.GetId())}}
			}
			b, _ := json.Marshal(nodeRecord{Address: address, Labels: labels})
			ge, gok, err := s.kv.Get(ctx, placementGateKey)
			if err != nil {
				return nil, errStatus(err)
			}
			if !gok {
				continue
			}
			applied, err := s.kv.Txn(ctx,
				append([]kv.Cmp{{Key: key, Rev: e.Rev}, {Key: placementGateKey, Rev: ge.Rev}, {Key: identityModeKey(), Rev: modeRev}, {Key: forgottenKey, Rev: markRev}}, append(newLedger, absent...)...),
				append([]kv.Op{{Key: key, Value: b}, bumpPlacementGateOp()}, newLedgerOps...),
			)
			if err != nil {
				return nil, errStatus(err)
			}
			if applied {
				return &metav1.RegisterNodeResponse{}, nil
			}
			continue
		}
		var prev *domain.StoreLifetime
		if lifeOK {
			prev = &life
		}
		next, changed, err := domain.NextLifetime(prev, uuid, false)
		if err != nil {
			return nil, errStatus(err)
		}
		if ok && rec.Address == address && maps.Equal(rec.Labels, labels) && !changed {
			return &metav1.RegisterNodeResponse{}, nil
		}
		lb, err := domain.EncodeStoreLifetime(next)
		if err != nil {
			return nil, errStatus(err)
		}
		nb, _ := json.Marshal(nodeRecord{Address: address, Labels: labels})
		ge, gok, err := s.kv.Get(ctx, placementGateKey)
		if err != nil {
			return nil, errStatus(err)
		}
		if !gok {
			continue
		}
		cmps := []kv.Cmp{
			{Key: key, Rev: e.Rev},
			{Key: storeLifetimeKey(n.GetId()), Rev: lifeRev},
			{Key: placementGateKey, Rev: ge.Rev},
			{Key: identityModeKey(), Rev: modeRev},
			{Key: forgottenKey, Rev: markRev},
		}
		ops := []kv.Op{
			{Key: key, Value: nb},
			{Key: storeLifetimeKey(n.GetId()), Value: lb},
			bumpPlacementGateOp(),
		}
		if changed {
			ops = append(ops, kv.Op{Key: aliveKey(n.GetId()), Delete: true})
		}
		applied, err := s.kv.Txn(ctx, append(cmps, newLedger...), append(ops, newLedgerOps...))
		if err != nil {
			return nil, errStatus(err)
		}
		if applied {
			return &metav1.RegisterNodeResponse{}, nil
		}
	}
	return nil, status.Error(codes.Aborted, "too much contention")
}

// heartbeatIdentity records in one transaction that the node is alive and, at its first heartbeat or
// if it is missing, that it is active (docs/issues/45). A state that cannot be read stays as it is.
func (s *Service) heartbeatIdentity(ctx context.Context, r *metav1.NodeHeartbeatRequest) (*metav1.NodeHeartbeatResponse, error) {
	_, modeRev, err := s.requireActive(ctx)
	if err != nil {
		return nil, err
	}
	if !domain.ValidID(r.GetNode()) {
		return nil, errStatus(fmt.Errorf("%w: node id %q", domain.ErrInvalid, r.GetNode()))
	}
	caller, authenticated := callerOf(ctx)
	admin := authenticated && caller.Admin != ""
	if authenticated && caller.Component == "agent" {
		return nil, status.Error(codes.PermissionDenied, "agents may not heartbeat")
	}
	if r.GetCapacity() != nil && admin {
		return nil, status.Error(codes.PermissionDenied, "only the node's data plane reports its capacity")
	}
	markRev, err := s.refuseForgotten(ctx, r.GetNode())
	if err != nil {
		return nil, err
	}
	ne, nok, err := s.kv.Get(ctx, nodeKey(r.GetNode()))
	if err != nil {
		return nil, errStatus(err)
	}
	if !nok {
		return nil, errStatus(fmt.Errorf("%w: node %q is not registered", domain.ErrNotFound, r.GetNode()))
	}
	life, lifeRev, lifeOK, err := s.readLifetime(ctx, r.GetNode())
	if err != nil {
		return nil, errStatus(err)
	}
	uuid, gen := r.GetStoreUuid(), r.GetStoreGeneration()
	if uuid == "" && gen == 0 {
		if authenticated && !admin {
			return nil, errStatus(fmt.Errorf("%w: heartbeat requires the opened store lifetime", domain.ErrInvalid))
		}
	} else {
		if !domain.ValidStoreUUID(uuid) || gen == 0 {
			return nil, errStatus(fmt.Errorf("%w: heartbeat requires the opened store lifetime", domain.ErrInvalid))
		}
		if !lifeOK || life.LastUUID == nil || *life.LastUUID != uuid || life.Generation != gen {
			return nil, status.Error(codes.FailedPrecondition, "heartbeat store identity does not match")
		}
	}
	alive, err := s.aliveValue(r.GetNode(), r.GetCapacity(), life)
	if err != nil {
		return nil, errStatus(err)
	}
	st, err := s.readNodeState(ctx, r.GetNode())
	if err != nil {
		return nil, errStatus(err)
	}
	ops := []kv.Op{{Key: aliveKey(r.GetNode()), Value: alive, TTL: s.opts.TTL}}
	actor, _, _ := callerFields(ctx)
	next, changed := st.Heartbeat(time.Now().UnixMilli(), actor)
	var rec nodeRecord
	if json.Unmarshal(ne.Value, &rec) == nil && !hasState(rec.Labels, lifeOK) {
		changed = false // it has no state
	}
	var state []byte
	if changed {
		if state, err = domain.EncodeNodeState(next); err != nil {
			return nil, errStatus(err)
		}
		ops = append(ops, kv.Op{Key: nodeStateKey(r.GetNode()), Value: state})
	}
	// Without a transition, a second one sent is not refused for the first.
	rev, applied, err := s.txnOf(ctx, nodeStateKey(r.GetNode()), state, []kv.Cmp{
		{Key: nodeKey(r.GetNode()), Rev: ne.Rev},
		{Key: storeLifetimeKey(r.GetNode()), Rev: lifeRev},
		{Key: identityModeKey(), Rev: modeRev},
		{Key: forgottenKey, Rev: markRev},
		{Key: nodeStateKey(r.GetNode()), Rev: st.rev},
	}, ops)
	attrs := nodeStateAttrs(ctx, r.GetNode(), st, next)
	if err != nil {
		if changed {
			warnNodeState(attrs, st.rev, err)
		}
		return nil, errStatus(err)
	}
	if !applied {
		return nil, status.Error(codes.Aborted, "heartbeat raced another change of the node")
	}
	if changed {
		logNodeState(attrs, rev)
	}
	return &metav1.NodeHeartbeatResponse{TtlSeconds: uint32(s.opts.TTL / time.Second)}, nil
}
