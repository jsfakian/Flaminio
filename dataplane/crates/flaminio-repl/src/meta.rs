//! Metadata-service transitions (protocol spec §2).
//!
//! The metadata service is linearizable (etcd). Its transitions on the replication path:
//! - [`MetaRequest::Attach`] bumps the epoch, as do the other attaches of [`Transition`];
//! - [`MetaRequest::ChangeIsr`] is applied only under the current epoch and the expected ISR
//!   versions. Only the target makes it. It may also change a chunk's replica set, to carry out
//!   a requested move;
//! - [`MetaRequest::MoveReplica`] only *requests* a move (an administrator: drain). It changes
//!   neither replicas nor ISR: the target does, under its epoch (spec §7, moves).
//!
//! The Go service implements the same table.

use std::collections::{BTreeMap, BTreeSet};

use crate::msg::{HelloIdentity, ReplicaGrantProof, SessionAssignment};
use crate::node_state::{NodeState, NodeStatus, NodeTransition};
use crate::replacement::{Change, Move, Row};
use crate::types::{
    Block, ChunkIdx, Epoch, NodeId, OperationId, Profile, ReplicaRef, Role, StoreGeneration,
    StoreId, VolumeId,
};

/// Maximum number of chunk changes accepted by one metadata-service ISR transaction.
pub const MAX_CHANGES_PER_REQUEST: usize = 64;
/// Initial copies one completion request may name (docs/issues/90/budgets.md).
pub const MAX_INITIAL_PER_REQUEST: usize = 32;

/// Placement and ISR of one chunk.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ChunkMeta {
    /// Nodes that hold a replica of the chunk.
    pub replicas: Vec<NodeId>,
    /// In-sync replicas: those known to hold every acknowledged write.
    pub isr: BTreeSet<NodeId>,
    /// Incremented on every ISR change, and on every change of `replicas`.
    pub isr_ver: u64,
    /// A requested move of the replica on `.0` to `.1`, until the target completes it.
    pub moving: Option<(NodeId, NodeId)>,
}

impl ChunkMeta {
    /// A new chunk: every replica is in the ISR.
    fn new(replicas: Vec<NodeId>) -> Self {
        Self {
            isr: replicas.iter().copied().collect(),
            replicas,
            isr_ver: 0,
            moving: None,
        }
    }
}

/// What a volume's record says besides its target (docs/issues/17). A held volume has no mark, so
/// a record with a target that predates the marks is held.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum Hold {
    #[default]
    Unmarked,
    /// The client's attach on the target has ended.
    Unheld,
    /// The target is a maintenance target.
    Maintenance,
}

/// The changes of a volume's epoch, target and hold, each for a node (docs/issues/17).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Transition {
    /// A client attach: always applies.
    Attach,
    /// A client attach that changes nothing if the volume is held and the node is its target.
    Publish,
    /// A client attach by the target's own node.
    Restart,
    /// The client's attach on the node has ended.
    Unhold,
    /// Makes the node the maintenance target of a volume that is not held.
    AttachMaintenance,
    /// The maintenance target takes a new epoch.
    StartMaintenance,
    /// Ends the maintenance that the node has at `epoch`.
    EndMaintenance { epoch: Epoch },
}

/// Mutations of [`Transition`]'s table that the simulator must catch.
#[derive(Debug, Clone, Copy, Default)]
pub struct Bugs {
    /// Attach for maintenance over a held record.
    pub maintenance_ignores_held: bool,
    /// Start maintenance whatever the hold, for the target.
    pub start_ignores_hold: bool,
    /// Unhold for a node that is not the target.
    pub unhold_any_node: bool,
    /// A publish to the target of an unheld record changes nothing.
    pub publish_keeps_unheld: bool,
    /// End maintenance for the target whatever the hold and epoch.
    pub end_any_hold: bool,
    /// End the target's maintenance at whatever epoch.
    pub end_ignores_epoch: bool,
    /// A restart over a maintenance record keeps the mark.
    pub restart_keeps_maintenance: bool,
}

impl Transition {
    /// Applies the transition to a record, or returns false and changes nothing.
    fn apply(
        self,
        node: NodeId,
        epoch: &mut Epoch,
        target: &mut Option<NodeId>,
        hold: &mut Hold,
        bugs: Bugs,
    ) -> bool {
        let is_target = *target == Some(node);
        let held = is_held(*target, *hold);
        let maintained = is_target && *hold == Hold::Maintenance;
        let (new_epoch, mark) = match self {
            Transition::Publish
                if is_target && (held || bugs.publish_keeps_unheld && *hold == Hold::Unheld) =>
            {
                return true;
            }
            Transition::Attach | Transition::Publish => (true, Hold::Unmarked),
            Transition::Restart if is_target => {
                let keep = bugs.restart_keeps_maintenance && maintained;
                (true, if keep { *hold } else { Hold::Unmarked })
            }
            Transition::Unhold if held && (is_target || bugs.unhold_any_node) => {
                (false, Hold::Unheld)
            }
            Transition::AttachMaintenance if !held || bugs.maintenance_ignores_held => {
                (true, Hold::Maintenance)
            }
            Transition::StartMaintenance if maintained || is_target && bugs.start_ignores_hold => {
                (true, Hold::Maintenance)
            }
            Transition::EndMaintenance { epoch: at }
                if maintained && (at == *epoch || bugs.end_ignores_epoch)
                    || is_target && bugs.end_any_hold =>
            {
                (false, Hold::Unheld)
            }
            _ => return false,
        };
        if new_epoch {
            let Some(next) = epoch.checked_add(1) else {
                return false;
            };
            *epoch = next;
            *target = Some(node);
        }
        *hold = mark;
        true
    }
}

fn is_held(target: Option<NodeId>, hold: Hold) -> bool {
    target.is_some() && hold == Hold::Unmarked
}

/// A volume as the metadata service records it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VolumeMeta {
    pub epoch: Epoch,
    /// Node of the current target, if attached.
    pub target: Option<NodeId>,
    pub hold: Hold,
    /// Writes block rather than proceed with fewer in-sync copies.
    pub min_isr: usize,
    pub blocks_per_chunk: Block,
    pub chunks: Vec<ChunkMeta>,
}

impl VolumeMeta {
    /// A client's attach stands.
    pub fn held(&self) -> bool {
        is_held(self.target, self.hold)
    }

    /// A move is pending on a chunk.
    pub fn has_work(&self) -> bool {
        self.chunks.iter().any(|c| c.moving.is_some())
    }
}

/// One chunk's part of a [`MetaRequest::ChangeIsr`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IsrChange {
    pub chunk: ChunkIdx,
    pub expected_ver: u64,
    pub new_isr: BTreeSet<NodeId>,
    /// For a move only: the new replica set. Either the current one plus the move's
    /// destination, or the current one minus its source, once the destination is in the new
    /// ISR (which completes the move).
    pub new_replicas: Option<Vec<NodeId>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MetaRequest {
    /// Make `node` the volume's target under a new epoch.
    Attach { vol: VolumeId, node: NodeId },
    /// [`Transition::Publish`].
    Publish { vol: VolumeId, node: NodeId },
    /// [`Transition::Restart`].
    Restart { vol: VolumeId, node: NodeId },
    /// [`Transition::Unhold`].
    Unhold { vol: VolumeId, node: NodeId },
    /// [`Transition::AttachMaintenance`].
    AttachMaintenance { vol: VolumeId, node: NodeId },
    /// [`Transition::StartMaintenance`].
    StartMaintenance { vol: VolumeId, node: NodeId },
    /// [`Transition::EndMaintenance`].
    EndMaintenance {
        vol: VolumeId,
        node: NodeId,
        epoch: Epoch,
    },
    /// Change ISRs atomically, conditional on `epoch` and every `expected_ver`.
    ChangeIsr {
        vol: VolumeId,
        epoch: Epoch,
        changes: Vec<IsrChange>,
    },
    /// Requests that the chunk's replica on `from` move to `to`. Refused unless `from` holds
    /// a replica, `to` does not, and no move is pending on the chunk.
    MoveReplica {
        vol: VolumeId,
        chunk: ChunkIdx,
        from: NodeId,
        to: NodeId,
    },
    /// Reads the volume (the target polls it, to learn of requested moves).
    Get { vol: VolumeId },
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MetaReply {
    /// The request was applied. `view` is the volume afterwards.
    Applied { vol: VolumeId, view: VolumeMeta },
    /// The request was refused; nothing changed. `view` is the current state.
    Rejected { vol: VolumeId, view: VolumeMeta },
    /// No such volume.
    NotFound { vol: VolumeId },
}

/// The metadata service's state.
#[derive(Debug, Clone, Default)]
pub struct Metadata {
    volumes: BTreeMap<VolumeId, VolumeMeta>,
    #[cfg(test)]
    pub bugs: Bugs,
}

impl Metadata {
    /// Creates a volume, unattached, with every replica in the ISR, at its first epoch: the Go
    /// service's is the revision of the claim that creates it, above every epoch an earlier volume
    /// of its name reached (docs/issues/30). 0 for a volume created before it was recorded.
    pub fn create_volume(
        &mut self,
        vol: VolumeId,
        first: Epoch,
        min_isr: usize,
        blocks_per_chunk: Block,
        placement: Vec<Vec<NodeId>>,
    ) {
        let chunks = placement.into_iter().map(ChunkMeta::new).collect();
        self.volumes.insert(
            vol,
            VolumeMeta {
                epoch: first,
                target: None,
                hold: Hold::Unmarked,
                min_isr,
                blocks_per_chunk,
                chunks,
            },
        );
    }

    /// Appends chunks to a volume (docs/issues/70). It changes no epoch, target or earlier chunk:
    /// a target serves the new ones from the next attach. False if there is no such volume.
    pub fn grow(&mut self, vol: VolumeId, placement: Vec<Vec<NodeId>>) -> bool {
        let Some(v) = self.volumes.get_mut(&vol) else {
            return false;
        };
        v.chunks.extend(placement.into_iter().map(ChunkMeta::new));
        true
    }

    pub fn volume(&self, vol: VolumeId) -> Option<&VolumeMeta> {
        self.volumes.get(&vol)
    }

    fn transition(&mut self, vol: VolumeId, node: NodeId, t: Transition) -> MetaReply {
        #[cfg(test)]
        let bugs = self.bugs;
        #[cfg(not(test))]
        let bugs = Bugs::default();
        let Some(v) = self.volumes.get_mut(&vol) else {
            return MetaReply::NotFound { vol };
        };
        let applied = t.apply(node, &mut v.epoch, &mut v.target, &mut v.hold, bugs);
        let view = v.clone();
        if applied {
            MetaReply::Applied { vol, view }
        } else {
            MetaReply::Rejected { vol, view }
        }
    }

    /// Applies one request (spec §2).
    pub fn handle(&mut self, req: &MetaRequest) -> MetaReply {
        match req {
            MetaRequest::Attach { vol, node } => self.transition(*vol, *node, Transition::Attach),
            MetaRequest::Publish { vol, node } => self.transition(*vol, *node, Transition::Publish),
            MetaRequest::Restart { vol, node } => self.transition(*vol, *node, Transition::Restart),
            MetaRequest::Unhold { vol, node } => self.transition(*vol, *node, Transition::Unhold),
            MetaRequest::AttachMaintenance { vol, node } => {
                self.transition(*vol, *node, Transition::AttachMaintenance)
            }
            MetaRequest::StartMaintenance { vol, node } => {
                self.transition(*vol, *node, Transition::StartMaintenance)
            }
            MetaRequest::EndMaintenance { vol, node, epoch } => {
                self.transition(*vol, *node, Transition::EndMaintenance { epoch: *epoch })
            }
            MetaRequest::ChangeIsr {
                vol,
                epoch,
                changes,
            } => {
                let Some(v) = self.volumes.get_mut(vol) else {
                    return MetaReply::NotFound { vol: *vol };
                };
                let distinct = changes
                    .iter()
                    .map(|c| c.chunk)
                    .collect::<BTreeSet<_>>()
                    .len()
                    == changes.len();
                let valid = *epoch == v.epoch
                    && distinct
                    && changes.iter().all(|c| {
                        v.chunks.get(c.chunk as usize).is_some_and(|m| {
                            let replicas = c.new_replicas.as_ref().unwrap_or(&m.replicas);
                            m.isr_ver == c.expected_ver
                                && c.new_isr.len() >= v.min_isr
                                && c.new_isr.iter().all(|n| replicas.contains(n))
                                && c.new_replicas
                                    .as_ref()
                                    .is_none_or(|r| valid_move(m, r, &c.new_isr))
                        })
                    });
                if !valid {
                    return MetaReply::Rejected {
                        vol: *vol,
                        view: v.clone(),
                    };
                }
                for c in changes {
                    let m = &mut v.chunks[c.chunk as usize];
                    m.isr = c.new_isr.clone();
                    m.isr_ver += 1;
                    if let Some(r) = &c.new_replicas {
                        if m.moving.is_some_and(|(from, _)| !r.contains(&from)) {
                            m.moving = None;
                        }
                        m.replicas = r.clone();
                    }
                }
                MetaReply::Applied {
                    vol: *vol,
                    view: v.clone(),
                }
            }
            MetaRequest::MoveReplica {
                vol,
                chunk,
                from,
                to,
            } => {
                let Some(v) = self.volumes.get_mut(vol) else {
                    return MetaReply::NotFound { vol: *vol };
                };
                let Some(m) = v.chunks.get_mut(*chunk as usize) else {
                    return MetaReply::Rejected {
                        vol: *vol,
                        view: v.clone(),
                    };
                };
                if !m.replicas.contains(from) || m.replicas.contains(to) || m.moving.is_some() {
                    return MetaReply::Rejected {
                        vol: *vol,
                        view: v.clone(),
                    };
                }
                m.moving = Some((*from, *to));
                MetaReply::Applied {
                    vol: *vol,
                    view: v.clone(),
                }
            }
            MetaRequest::Get { vol } => match self.volumes.get(vol) {
                Some(v) => MetaReply::Applied {
                    vol: *vol,
                    view: v.clone(),
                },
                None => MetaReply::NotFound { vol: *vol },
            },
        }
    }
}

/// A replica-set change carries out the chunk's requested move: it adds the destination, or
/// removes the source once the destination is in the new ISR.
fn valid_move(m: &ChunkMeta, new: &[NodeId], new_isr: &BTreeSet<NodeId>) -> bool {
    let Some((from, to)) = m.moving else {
        return false;
    };
    let mut add = m.replicas.clone();
    add.push(to);
    let remove: Vec<NodeId> = m.replicas.iter().copied().filter(|&n| n != from).collect();
    (!m.replicas.contains(&to) && new == add.as_slice())
        || (m.replicas.contains(&from) && new_isr.contains(&to) && new == remove.as_slice())
}

/// Whether the model makes the change of chunk 0, whose record is `row`.
#[cfg(test)]
pub(crate) fn accepts_change(row: &Row, change: &Change) -> bool {
    let mut m = IdentityMetadata::default();
    for r in &row.replicas {
        m.register_store(r.node, r.store).unwrap();
    }
    let placement = vec![row.replicas.clone()];
    m.create_volume(1, 1, 1, Profile::Ordinary, placement, [7; 16])
        .unwrap();
    let v = m.volumes.get_mut(&1).unwrap();
    let (epoch, c) = (v.epoch, &mut v.chunks[0]);
    c.initial_pending.clear();
    c.isr_refs = row.isr.clone();
    c.isr_ver = row.version;
    if let Some(moving) = row.moving {
        c.moving_from = Some(moving.from);
        c.moving_to = Some(moving.to);
        c.move_operation = moving.operation;
    }
    m.change_isr(1, epoch, std::slice::from_ref(change))
}

/// Observed store of one node. Lifetime survives forget and A→B→A.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StoreLifetime {
    pub generation: StoreGeneration,
    pub last_uuid: Option<StoreId>,
}

/// Identity placement of one chunk. Node-only fields stay on [`ChunkMeta`] for the
/// existing cluster simulator.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IdentityChunk {
    pub replica_refs: Vec<ReplicaRef>,
    pub isr_refs: Vec<ReplicaRef>,
    pub isr_ver: u64,
    pub moving_from: Option<ReplicaRef>,
    pub moving_to: Option<ReplicaRef>,
    pub move_operation: OperationId,
    pub replacement: bool,
    pub initial_pending: Vec<ReplicaRef>,
    pub initial_operation: OperationId,
    /// Stores that hold a copy to delete: the sources of ended moves.
    pub released: Vec<ReplicaRef>,
    /// The record's revision: every change of it, versioned or not.
    pub revision: u64,
}

/// Most stores a chunk releases at once.
pub const MAX_RELEASED: usize = 2;

impl IdentityChunk {
    /// The record as the target reads it.
    pub fn row(&self) -> Row {
        Row {
            replicas: self.replica_refs.clone(),
            isr: self.isr_refs.clone(),
            version: self.isr_ver,
            moving: self.moving_from.zip(self.moving_to).map(|(from, to)| Move {
                from,
                to,
                operation: self.move_operation,
                replacement: self.replacement,
            }),
            pending_initial: self.initial_pending.len() as u32,
            released: self.released.len(),
        }
    }

    /// A new chunk: every replica is in the ISR, with its initial copy pending.
    fn new(refs: Vec<ReplicaRef>, operation: OperationId) -> Self {
        Self {
            isr_refs: refs.clone(),
            replica_refs: refs.clone(),
            isr_ver: 0,
            moving_from: None,
            moving_to: None,
            move_operation: [0; 16],
            replacement: false,
            initial_pending: refs,
            initial_operation: operation,
            released: Vec::new(),
            revision: 1,
        }
    }

    fn end_move(&mut self) {
        self.moving_from = None;
        self.moving_to = None;
        self.move_operation = [0; 16];
        self.replacement = false;
    }

    /// A replica-set change carries out the requested move: it adds the destination, or removes
    /// the source once the destination is in the new ISR.
    fn valid_move(&self, replicas: &BTreeSet<ReplicaRef>, isr: &BTreeSet<ReplicaRef>) -> bool {
        let Some((from, to)) = self.moving_from.zip(self.moving_to) else {
            return false;
        };
        let held: BTreeSet<ReplicaRef> = self.replica_refs.iter().copied().collect();
        let mut add = held.clone();
        let adds = add.insert(to);
        let mut left = held;
        let removes = left.remove(&from);
        (adds && *replicas == add) || (removes && isr.contains(&to) && *replicas == left)
    }
}

/// Identity volume header used by bootstrap grants and replacement.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IdentityVolume {
    pub first_epoch: Epoch,
    pub epoch: Epoch,
    pub target: Option<NodeId>,
    pub hold: Hold,
    pub min_isr: usize,
    pub profile: Profile,
    pub snapshot_profile: bool,
    pub root_profile: bool,
    pub replica_gate: u64,
    pub chunks: Vec<IdentityChunk>,
}

/// One in-flight grant. Finish is the authorization linearization point.
#[derive(Debug, Clone)]
pub struct GrantRecord {
    pub grant: [u8; 32],
    pub digest: [u8; 32],
    pub vol: VolumeId,
    pub hello: HelloIdentity,
    pub rows: Vec<SessionAssignment>,
    pub finished: Option<ReplicaGrantProof>,
    pub snapshot_revision: u64,
    pub gate: u64,
}

/// Result of consuming one INITIAL pending ref.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum InitialResult {
    Applied,
    AlreadyEarned,
}

/// Arguments of one replacement admission.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ReplaceRequest {
    pub vol: VolumeId,
    pub chunk: ChunkIdx,
    pub old: ReplicaRef,
    pub new: ReplicaRef,
    pub expected_ver: u64,
    pub expected_generation: StoreGeneration,
    pub operation: OperationId,
    pub profile: Profile,
}

/// Sans-I/O identity metadata: registration, grants, initial earning and replacement.
#[derive(Debug, Clone, Default)]
pub struct IdentityMetadata {
    volumes: BTreeMap<VolumeId, IdentityVolume>,
    lifetimes: BTreeMap<NodeId, StoreLifetime>,
    grants: BTreeMap<[u8; 32], GrantRecord>,
    next_grant: u64,
    revision: u64,
    /// Nodes gone for good. Never shrinks.
    forgotten: BTreeSet<NodeId>,
    /// Those of the nodes that a transition named. The others are active, and not alive.
    states: BTreeMap<NodeId, NodeStatus>,
    #[cfg(test)]
    pub bugs: IdentityBugs,
}

/// Metadata-side mutations caught by the identity simulator.
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default)]
pub struct IdentityBugs {
    pub earn_before_initial_durable: bool,
    pub reissue_consumed_initial: bool,
    pub replace_without_version: bool,
    pub accept_unsupported_profile: bool,
    /// Apply an ISR change decided at another version, or for another move.
    pub join_stale_frontier: bool,
    /// Confirm a release listed before the chunk's record last changed.
    pub confirm_without_revision: bool,
    /// Grant a move's destination REJOIN once it is a replica, though it has no copy yet.
    pub placed_destination_rejoins: bool,
    /// Apply an ISR change while initial copies are still pending.
    pub change_while_pending: bool,
    /// Refuse a whole grant for one chunk that the store is not assigned.
    pub refuse_unassigned: bool,
    /// Move a chunk to a store that still has to delete its copy, or past the bound on releases.
    pub move_while_released: bool,
    /// Forget a node's releases without marking the node forgotten.
    pub forget_without_mark: bool,
    /// Take a node that fails out of its chunks' ISRs.
    pub fail_removes_isr: bool,
    /// Record a move to a failed node.
    pub move_to_failed: bool,
    /// Forget a node that is not failed, and one that is alive.
    pub forget_not_failed: bool,
    pub forget_alive: bool,
}

impl IdentityMetadata {
    pub fn register_store(
        &mut self,
        node: NodeId,
        uuid: StoreId,
    ) -> Result<StoreGeneration, &'static str> {
        if uuid == [0; 16] {
            return Err("uuid");
        }
        if self.forgotten.contains(&node) {
            return Err("forgotten");
        }
        let entry = self.lifetimes.entry(node).or_insert(StoreLifetime {
            generation: 0,
            last_uuid: None,
        });
        if entry.last_uuid != Some(uuid) {
            entry.generation = entry.generation.checked_add(1).ok_or("generation")?;
            entry.last_uuid = Some(uuid);
        } else if entry.generation == 0 {
            entry.generation = 1;
        }
        self.revision = self.revision.saturating_add(1);
        Ok(entry.generation)
    }

    pub fn node_status(&self, node: NodeId) -> NodeStatus {
        self.states.get(&node).copied().unwrap_or_default()
    }

    /// Applies one row of the table (docs/issues/45). It touches no volume and no chunk.
    pub fn node_transition(
        &mut self,
        node: NodeId,
        t: NodeTransition,
    ) -> Result<NodeStatus, &'static str> {
        if !self.lifetimes.contains_key(&node) {
            return Err("node");
        }
        let mut status = self.node_status(node);
        if !status.apply(t, self.forgotten.contains(&node)) {
            return Err("refused");
        }
        #[cfg(test)]
        if self.bugs.fail_removes_isr && matches!(t, NodeTransition::Timeout | NodeTransition::Fail)
        {
            for c in self.volumes.values_mut().flat_map(|v| &mut v.chunks) {
                if c.isr_refs.iter().any(|r| r.node == node) {
                    c.isr_refs.retain(|r| r.node != node);
                    c.isr_ver += 1;
                    c.revision += 1;
                }
            }
        }
        self.states.insert(node, status);
        self.revision = self.revision.saturating_add(1);
        Ok(status)
    }

    #[cfg(test)]
    pub fn is_forgotten(&self, node: NodeId) -> bool {
        self.forgotten.contains(&node)
    }

    fn failed(&self, node: NodeId) -> bool {
        self.node_status(node).state == NodeState::Failed
    }

    pub fn lifetime(&self, node: NodeId) -> Option<StoreLifetime> {
        self.lifetimes.get(&node).copied()
    }

    pub fn observed(&self, node: NodeId) -> Option<ReplicaRef> {
        let life = self.lifetimes.get(&node)?;
        Some(ReplicaRef::new(node, life.last_uuid?))
    }

    pub fn create_volume(
        &mut self,
        vol: VolumeId,
        first_epoch: Epoch,
        min_isr: usize,
        profile: Profile,
        placement: Vec<Vec<ReplicaRef>>,
        initial_operation: OperationId,
    ) -> Result<(), &'static str> {
        if !profile.supported() {
            return Err("unsupported_profile");
        }
        if first_epoch == 0 && !profile.legacy() {
            return Err("first_epoch");
        }
        if profile.legacy() && first_epoch != 0 {
            return Err("legacy");
        }
        if placement.iter().flatten().any(|r| self.failed(r.node)) {
            return Err("failed");
        }
        let chunks = placement
            .into_iter()
            .map(|refs| {
                let mut c = IdentityChunk::new(refs, initial_operation);
                if profile.legacy() {
                    c.initial_pending.clear();
                    c.initial_operation = [0; 16];
                }
                c
            })
            .collect();
        self.volumes.insert(
            vol,
            IdentityVolume {
                first_epoch,
                epoch: first_epoch,
                target: None,
                hold: Hold::Unmarked,
                min_isr,
                profile,
                snapshot_profile: false,
                root_profile: false,
                replica_gate: 1,
                chunks,
            },
        );
        self.revision = self.revision.saturating_add(1);
        Ok(())
    }

    /// One growth step (docs/issues/70): appends chunks whose copies are all initial, under an
    /// operation of their own. The gate moves, so a grant opened before it does not finish.
    pub fn grow(
        &mut self,
        vol: VolumeId,
        placement: Vec<Vec<ReplicaRef>>,
        operation: OperationId,
    ) -> Result<(), &'static str> {
        if placement.iter().flatten().any(|r| self.failed(r.node)) {
            return Err("failed");
        }
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        if v.first_epoch == 0 {
            return Err("legacy");
        }
        let new = placement.into_iter();
        v.chunks
            .extend(new.map(|refs| IdentityChunk::new(refs, operation)));
        self.bump_gate(vol)
    }

    pub fn volume(&self, vol: VolumeId) -> Option<&IdentityVolume> {
        self.volumes.get(&vol)
    }

    pub fn attach(&mut self, vol: VolumeId, node: NodeId) -> Result<IdentityVolume, &'static str> {
        self.transition(vol, node, Transition::Attach)
    }

    /// Applies one row of the table. A new epoch raises the replica gate too.
    pub fn transition(
        &mut self,
        vol: VolumeId,
        node: NodeId,
        t: Transition,
    ) -> Result<IdentityVolume, &'static str> {
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        let (epoch, hold) = (v.epoch, v.hold);
        let bugs = Bugs::default();
        if !t.apply(node, &mut v.epoch, &mut v.target, &mut v.hold, bugs) {
            return Err("refused");
        }
        if v.epoch != epoch {
            self.bump_gate(vol)?;
        } else if v.hold != hold {
            self.revision = self.revision.saturating_add(1);
        }
        Ok(self.volumes[&vol].clone())
    }

    fn bump_gate(&mut self, vol: VolumeId) -> Result<(), &'static str> {
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        v.replica_gate = v.replica_gate.checked_add(1).ok_or("gate")?;
        self.revision = self.revision.saturating_add(1);
        Ok(())
    }

    pub fn select_role(
        &self,
        vol: VolumeId,
        chunk: ChunkIdx,
        r: ReplicaRef,
    ) -> Result<SessionAssignment, &'static str> {
        let v = self.volumes.get(&vol).ok_or("volume")?;
        let c = v.chunks.get(chunk as usize).ok_or("chunk")?;
        let pending = c.initial_pending.contains(&r);
        let mut pending_initial_count = c.initial_pending.len() as u32;
        let placed = c.replica_refs.contains(&r);
        let in_isr = c.isr_refs.contains(&r);
        #[cfg(test)]
        let reissue = self.bugs.reissue_consumed_initial
            && c.initial_operation != [0; 16]
            && c.initial_pending.is_empty()
            && placed;
        #[cfg(not(test))]
        let reissue = false;
        #[cfg(test)]
        let rejoins = self.bugs.placed_destination_rejoins;
        #[cfg(not(test))]
        let rejoins = false;
        let (role, operation) = if reissue || (pending && c.initial_operation != [0; 16]) {
            if v.first_epoch == 0 {
                return Err("legacy_initial");
            }
            (Role::Initial, c.initial_operation)
        } else if in_isr {
            (Role::Member, [0; 16])
        } else if placed && (c.replacement || c.moving_to != Some(r) || rejoins) {
            (Role::Rejoin, [0; 16])
        } else if c.moving_to == Some(r) {
            (
                if c.replacement {
                    Role::ReplacementDest
                } else {
                    Role::MoveDest
                },
                c.move_operation,
            )
        } else {
            #[cfg(test)]
            if self.bugs.refuse_unassigned {
                return Err("unassigned");
            }
            // The grant's other chunks still open: only this one gives the store nothing.
            pending_initial_count = 0;
            (Role::NotHeld, [0; 16])
        };
        Ok(SessionAssignment {
            chunk,
            role,
            ref_: r,
            operation,
            chunk_version: c.isr_ver,
            snapshot_generation: 0,
            root_set_digest: [0; 32],
            pending_initial_count,
        })
    }

    pub fn open_grant_for(
        &mut self,
        vol: VolumeId,
        hello: &HelloIdentity,
    ) -> Result<GrantRecord, &'static str> {
        #[cfg(test)]
        let accept_unsupported = self.bugs.accept_unsupported_profile;
        #[cfg(not(test))]
        let accept_unsupported = false;
        if !hello.profile.supported() && !accept_unsupported {
            return Err("unsupported_profile");
        }
        let v = self.volumes.get(&vol).ok_or("volume")?;
        if (v.snapshot_profile || v.root_profile || !v.profile.supported()) && !accept_unsupported {
            return Err("unsupported_profile");
        }
        if (hello.profile != v.profile && !accept_unsupported)
            || hello.first_epoch != v.first_epoch
            || hello.epoch != v.epoch
        {
            return Err("epoch");
        }
        let life = self.lifetimes.get(&hello.expected.node).ok_or("lifetime")?;
        if life.last_uuid != Some(hello.expected.store) || life.generation != hello.generation {
            return Err("lifetime");
        }
        let mut rows = Vec::new();
        for &chunk in &hello.chunks {
            rows.push(self.select_role(vol, chunk, hello.expected)?);
        }
        self.next_grant = self.next_grant.saturating_add(1);
        let mut grant = [0u8; 32];
        grant[..8].copy_from_slice(&self.next_grant.to_be_bytes());
        let mut digest = [0u8; 32];
        digest[..8].copy_from_slice(&hello.epoch.to_be_bytes());
        digest[8..16].copy_from_slice(&hello.session.to_be_bytes());
        digest[16..20].copy_from_slice(&hello.expected.node.to_be_bytes());
        let record = GrantRecord {
            grant,
            digest,
            vol,
            hello: hello.clone(),
            rows,
            finished: None,
            snapshot_revision: self.revision,
            gate: v.replica_gate,
        };
        self.grants.insert(grant, record.clone());
        Ok(record)
    }

    pub fn finish_grant(&mut self, grant: [u8; 32]) -> Result<ReplicaGrantProof, &'static str> {
        let record = self.grants.get(&grant).ok_or("grant")?.clone();
        if let Some(proof) = record.finished {
            return Ok(proof);
        }
        let v = self.volumes.get(&record.vol).ok_or("volume")?;
        if v.replica_gate != record.gate {
            return Err("gate");
        }
        let proof = ReplicaGrantProof {
            grant,
            request_digest: record.digest,
            floor_epoch: record.hello.epoch,
            store_generation: record.hello.generation,
            snapshot_revision: record.snapshot_revision,
            replica_gate: record.gate,
            profile: record.hello.profile,
            legacy_incarnation: record.hello.legacy_incarnation,
        };
        self.grants.get_mut(&grant).expect("grant").finished = Some(proof);
        Ok(proof)
    }

    pub fn cancel_grant(&mut self, grant: [u8; 32]) {
        self.grants.remove(&grant);
    }

    pub fn grant(&self, grant: [u8; 32]) -> Option<&GrantRecord> {
        self.grants.get(&grant)
    }

    /// Consumes INITIAL pending refs after durable create/fence. Never refills a consumed bit.
    pub fn complete_initial(
        &mut self,
        vol: VolumeId,
        r: ReplicaRef,
        operation: OperationId,
        rows: &[(ChunkIdx, u64)],
        durable: bool,
    ) -> Result<Vec<InitialResult>, &'static str> {
        #[cfg(test)]
        let skip_durable = self.bugs.earn_before_initial_durable;
        #[cfg(not(test))]
        let skip_durable = false;
        if !durable && !skip_durable {
            return Err("not_durable");
        }
        if rows.is_empty() || rows.len() > MAX_INITIAL_PER_REQUEST {
            return Err("rows");
        }
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        let mut out = Vec::new();
        // One transaction: a refused row leaves every chunk as it was.
        let mut chunks = v.chunks.clone();
        for &(chunk, expected) in rows {
            let c = chunks.get_mut(chunk as usize).ok_or("chunk")?;
            if c.initial_operation != operation {
                return Err("operation");
            }
            if !c.initial_pending.contains(&r) {
                if c.replica_refs.contains(&r) && c.isr_refs.contains(&r) {
                    out.push(InitialResult::AlreadyEarned);
                    continue;
                }
                return Err("consumed");
            }
            if c.isr_ver != expected {
                return Err("version");
            }
            c.initial_pending.retain(|pending| *pending != r);
            c.isr_ver = c.isr_ver.saturating_add(1);
            c.revision += 1;
            out.push(InitialResult::Applied);
        }
        v.replica_gate = v.replica_gate.checked_add(1).ok_or("gate")?;
        v.chunks = chunks;
        self.revision = self.revision.saturating_add(1);
        Ok(out)
    }

    /// Changes ISRs atomically, under the current epoch and the expected versions. It also carries
    /// out requested moves. The Go service follows the same table (`isr-identity-vectors.jsonl`).
    pub fn change_isr(&mut self, vol: VolumeId, epoch: Epoch, changes: &[Change]) -> bool {
        #[cfg(test)]
        let (stale, unearned) = (
            self.bugs.join_stale_frontier,
            self.bugs.change_while_pending,
        );
        #[cfg(not(test))]
        let (stale, unearned) = (false, false);
        let Some(v) = self.volumes.get_mut(&vol) else {
            return false;
        };
        if v.epoch != epoch {
            return false;
        }
        let set = |refs: &[ReplicaRef]| refs.iter().copied().collect::<BTreeSet<_>>();
        let mut seen = BTreeSet::new();
        for change in changes {
            let Some(c) = v.chunks.get(change.chunk as usize) else {
                return false;
            };
            let isr = set(&change.isr);
            let current = c.isr_ver == change.expected_ver
                && change.operation == c.moving_to.map(|_| c.move_operation);
            if !seen.insert(change.chunk)
                || !(c.initial_pending.is_empty() || unearned)
                || !(current || stale)
                || isr.len() < v.min_isr
            {
                return false;
            }
            let replicas = match &change.replicas {
                Some(refs) if !c.valid_move(&set(refs), &isr) => return false,
                Some(refs) => set(refs),
                None => set(&c.replica_refs),
            };
            if !isr.is_subset(&replicas) {
                return false;
            }
        }
        for change in changes {
            let c = &mut v.chunks[change.chunk as usize];
            c.isr_refs = set(&change.isr).into_iter().collect();
            c.isr_ver = c.isr_ver.saturating_add(1);
            c.revision += 1;
            if let Some(refs) = &change.replicas {
                if let Some(from) = c.moving_from.filter(|from| !refs.contains(from)) {
                    c.end_move();
                    if !c.released.contains(&from) && !self.forgotten.contains(&from.node) {
                        c.released.push(from);
                    }
                }
                c.replica_refs = set(refs).into_iter().collect();
            }
        }
        v.replica_gate = v.replica_gate.saturating_add(1);
        self.revision = self.revision.saturating_add(1);
        true
    }

    /// Forgets the release of a copy its store has deleted, if the chunk's record is still the
    /// one listed.
    pub fn confirm_release(
        &mut self,
        vol: VolumeId,
        chunk: ChunkIdx,
        store: ReplicaRef,
        revision: u64,
    ) -> bool {
        #[cfg(test)]
        let any_revision = self.bugs.confirm_without_revision;
        #[cfg(not(test))]
        let any_revision = false;
        let Some(v) = self.volumes.get_mut(&vol) else {
            return false;
        };
        let Some(c) = v.chunks.get_mut(chunk as usize) else {
            return false;
        };
        if self.forgotten.contains(&store.node)
            || (c.revision != revision && !any_revision)
            || !c.released.contains(&store)
        {
            return false;
        }
        c.released.retain(|r| *r != store);
        c.revision += 1;
        v.replica_gate = v.replica_gate.saturating_add(1);
        true
    }

    /// Forgets a node gone for good (docs/issues/13, S19): marks it first, so that no move or
    /// replacement goes to it and no drop releases it again, then takes its stores out of every
    /// release. Returns how many it took out. Only a node that is failed and not alive is marked;
    /// one marked before may be forgotten again, whatever its state, to finish what stopped halfway.
    pub fn forget(&mut self, node: NodeId) -> Result<usize, &'static str> {
        #[cfg(test)]
        let (any_state, alive) = (self.bugs.forget_not_failed, self.bugs.forget_alive);
        #[cfg(not(test))]
        let (any_state, alive) = (false, false);
        if !self.forgotten.contains(&node) {
            let status = self.node_status(node);
            if status.state != NodeState::Failed && !any_state {
                return Err("not failed");
            }
            if status.alive && !alive {
                return Err("alive");
            }
        }
        #[cfg(test)]
        let mark = !self.bugs.forget_without_mark;
        #[cfg(not(test))]
        let mark = true;
        if mark {
            self.forgotten.insert(node);
        }
        let mut taken = 0;
        for v in self.volumes.values_mut() {
            for c in &mut v.chunks {
                let before = c.released.len();
                c.released.retain(|r| r.node != node);
                if c.released.len() < before {
                    taken += before - c.released.len();
                    c.revision += 1;
                    v.replica_gate = v.replica_gate.saturating_add(1);
                }
            }
        }
        self.revision = self.revision.saturating_add(1);
        Ok(taken)
    }

    pub fn replace_store(&mut self, req: ReplaceRequest) -> Result<(), &'static str> {
        let ReplaceRequest {
            vol,
            chunk,
            old,
            new,
            expected_ver,
            expected_generation,
            operation,
            profile,
        } = req;
        if !profile.supported() {
            return Err("unsupported_profile");
        }
        let v = self.volumes.get(&vol).ok_or("volume")?;
        if v.snapshot_profile || v.root_profile {
            return Err("unsupported_profile");
        }
        if self.forgotten.contains(&new.node) {
            return Err("forgotten");
        }
        let life = self.lifetimes.get(&new.node).ok_or("lifetime")?;
        if life.last_uuid != Some(new.store) || life.generation != expected_generation {
            return Err("lifetime");
        }
        let c = v.chunks.get(chunk as usize).ok_or("chunk")?;
        #[cfg(test)]
        let skip_ver = self.bugs.replace_without_version;
        #[cfg(not(test))]
        let skip_ver = false;
        if !skip_ver && c.isr_ver != expected_ver {
            return Err("version");
        }
        if old.node != new.node || old.store == new.store {
            return Err("refs");
        }
        if c.moving_to.is_some() || !c.initial_pending.is_empty() {
            return Err("conflict");
        }
        if !c.replica_refs.contains(&old) || c.isr_refs.contains(&old) {
            return Err("old_ref");
        }
        if c.replica_refs.contains(&new) || c.released.contains(&new) {
            return Err("new_ref");
        }
        if c.released.len() >= MAX_RELEASED {
            return Err("released");
        }
        if c.isr_refs.len() < v.min_isr {
            return Err("source");
        }
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        let c = v.chunks.get_mut(chunk as usize).ok_or("chunk")?;
        c.moving_from = Some(old);
        c.moving_to = Some(new);
        c.move_operation = operation;
        c.replacement = true;
        c.revision += 1;
        v.replica_gate = v.replica_gate.checked_add(1).ok_or("gate")?;
        self.revision = self.revision.saturating_add(1);
        Ok(())
    }

    /// Records a requested move so a pre-move MEMBER session cannot BeginResync.
    pub fn begin_move(
        &mut self,
        vol: VolumeId,
        chunk: ChunkIdx,
        from: ReplicaRef,
        to: ReplicaRef,
        operation: OperationId,
    ) -> Result<(), &'static str> {
        #[cfg(test)]
        let (ignore_releases, to_failed) =
            (self.bugs.move_while_released, self.bugs.move_to_failed);
        #[cfg(not(test))]
        let (ignore_releases, to_failed) = (false, false);
        if self.forgotten.contains(&to.node) {
            return Err("forgotten");
        }
        if self.failed(to.node) && !to_failed {
            return Err("failed");
        }
        let v = self.volumes.get_mut(&vol).ok_or("volume")?;
        let c = v.chunks.get_mut(chunk as usize).ok_or("chunk")?;
        if !c.replica_refs.contains(&from)
            || c.replica_refs.iter().any(|r| r.node == to.node)
            || c.moving_to.is_some()
            || !ignore_releases && (c.released.contains(&to) || c.released.len() >= MAX_RELEASED)
        {
            return Err("move");
        }
        if !c.initial_pending.is_empty() {
            return Err("pending");
        }
        c.moving_from = Some(from);
        c.moving_to = Some(to);
        c.move_operation = operation;
        c.replacement = false;
        c.revision += 1;
        v.replica_gate = v.replica_gate.checked_add(1).ok_or("gate")?;
        self.revision = self.revision.saturating_add(1);
        Ok(())
    }

    pub fn pending_blocks_io(&self, vol: VolumeId, chunk: ChunkIdx) -> bool {
        self.volumes
            .get(&vol)
            .and_then(|v| v.chunks.get(chunk as usize))
            .is_some_and(|c| !c.initial_pending.is_empty())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn set(n: &[NodeId]) -> BTreeSet<NodeId> {
        n.iter().copied().collect()
    }

    fn meta() -> Metadata {
        let mut m = Metadata::default();
        m.create_volume(7, 0, 2, 4, vec![vec![1, 2, 3], vec![2, 3, 4]]);
        m
    }

    fn change(chunk: ChunkIdx, ver: u64, isr: &[NodeId]) -> IsrChange {
        IsrChange {
            chunk,
            expected_ver: ver,
            new_isr: set(isr),
            new_replicas: None,
        }
    }

    /// One completion is one transaction, of a bounded number of rows.
    #[test]
    fn a_refused_completion_changes_no_chunk() {
        let store = ReplicaRef::new(1, [1; 16]);
        let mut m = IdentityMetadata::default();
        m.register_store(store.node, store.store).unwrap();
        let many = MAX_INITIAL_PER_REQUEST + 1;
        m.create_volume(7, 1, 1, Profile::Ordinary, vec![vec![store]; many], [7; 16])
            .unwrap();
        let version = m.volume(7).unwrap().chunks[0].isr_ver;
        let mut complete = |rows: &[(ChunkIdx, u64)]| {
            let done = m.complete_initial(7, store, [7; 16], rows, true);
            let left = m.volume(7).unwrap().chunks.iter();
            let left = left.filter(|c| !c.initial_pending.is_empty()).count();
            (done.map(|rows| rows.len()), left)
        };
        assert_eq!(
            complete(&[(0, version), (1, version + 1)]),
            (Err("version"), many)
        );
        let all: Vec<_> = (0..many as ChunkIdx).map(|c| (c, version)).collect();
        assert_eq!(complete(&all), (Err("rows"), many));
        assert_eq!(complete(&[]), (Err("rows"), many));
        assert_eq!(complete(&all[1..]), (Ok(many - 1), 1));
    }

    #[test]
    fn a_growth_is_refused_on_a_failed_node_and_without_a_first_epoch() {
        let (mut m, [a, _, c]) = three_nodes();
        let before = m.volume(1).unwrap().clone();
        m.node_transition(2, NodeTransition::Fail).unwrap();
        assert_eq!(m.grow(1, vec![vec![a, c]], [8; 16]), Err("failed"));
        assert_eq!(m.volume(1), Some(&before));
        let legacy = vec![vec![a]];
        m.create_volume(2, 0, 1, Profile::LegacyOrdinary, legacy.clone(), [0; 16])
            .unwrap();
        assert_eq!(m.grow(2, legacy, [8; 16]), Err("legacy"));
        assert_eq!(m.volume(2).unwrap().chunks.len(), 1);
    }

    #[test]
    fn attach_bumps_the_epoch() {
        let mut m = meta();
        for e in 1..=3 {
            let r = m.handle(&MetaRequest::Attach { vol: 7, node: e });
            let MetaReply::Applied { view, .. } = r else {
                panic!("{r:?}")
            };
            assert_eq!(view.epoch, e as u64);
            assert_eq!(view.target, Some(e));
        }
    }

    /// Every row of the table over every kind of record, in both models: when it applies, and
    /// the whole record after it (docs/issues/17, S1-S6, S11).
    #[test]
    fn transitions_follow_the_table() {
        use Hold::{Maintenance, Unheld, Unmarked};
        use Transition as T;
        const E: Epoch = 9;
        // Never attached; held, as a record older than the marks is; unheld; under maintenance.
        let records = [
            (None, Unmarked),
            (Some(1), Unmarked),
            (Some(1), Unheld),
            (Some(1), Maintenance),
        ];
        let rows = [
            T::Attach,
            T::Publish,
            T::Restart,
            T::Unhold,
            T::AttachMaintenance,
            T::StartMaintenance,
            T::EndMaintenance { epoch: E },
            T::EndMaintenance { epoch: E - 1 },
        ];
        for (target, hold) in records {
            for node in [1, 2] {
                for t in rows {
                    let (at, held) = (target == Some(node), target.is_some() && hold == Unmarked);
                    let maintained = at && hold == Maintenance;
                    let client = Some((E + 1, Some(node), Unmarked));
                    let want = match t {
                        T::Attach => client,
                        T::Publish if held && at => Some((E, target, hold)),
                        T::Publish => client,
                        T::Restart => client.filter(|_| at),
                        T::Unhold => (held && at).then_some((E, target, Unheld)),
                        T::AttachMaintenance => (!held).then_some((E + 1, Some(node), Maintenance)),
                        T::StartMaintenance => maintained.then_some((E + 1, target, Maintenance)),
                        T::EndMaintenance { epoch } => {
                            (maintained && epoch == E).then_some((E, target, Unheld))
                        }
                    };
                    let after = want.unwrap_or((E, target, hold));
                    let case = format!("{t:?} for {node} over {target:?} {hold:?}");

                    let mut m = meta();
                    let v = m.volumes.get_mut(&7).unwrap();
                    (v.epoch, v.target, v.hold) = (E, target, hold);
                    let chunks = v.chunks.clone();
                    assert_eq!(v.held(), held, "{case}");
                    let vol = 7;
                    let reply = m.handle(&match t {
                        T::Attach => MetaRequest::Attach { vol, node },
                        T::Publish => MetaRequest::Publish { vol, node },
                        T::Restart => MetaRequest::Restart { vol, node },
                        T::Unhold => MetaRequest::Unhold { vol, node },
                        T::AttachMaintenance => MetaRequest::AttachMaintenance { vol, node },
                        T::StartMaintenance => MetaRequest::StartMaintenance { vol, node },
                        T::EndMaintenance { epoch } => {
                            MetaRequest::EndMaintenance { vol, node, epoch }
                        }
                    });
                    let applied = matches!(reply, MetaReply::Applied { .. });
                    assert_eq!(applied, want.is_some(), "{case}");
                    let v = m.volume(7).unwrap();
                    assert_eq!((v.epoch, v.target, v.hold), after, "{case}");
                    assert_eq!(v.chunks, chunks, "{case}");

                    let mut m = IdentityMetadata::default();
                    let store = ReplicaRef::new(1, [1; 16]);
                    m.create_volume(7, 1, 1, Profile::Ordinary, vec![vec![store]], [7; 16])
                        .unwrap();
                    let v = m.volumes.get_mut(&7).unwrap();
                    (v.epoch, v.target, v.hold) = (E, target, hold);
                    let gate = v.replica_gate;
                    let applied = m.transition(7, node, t).is_ok();
                    assert_eq!(applied, want.is_some(), "{case}");
                    let v = m.volume(7).unwrap();
                    assert_eq!((v.epoch, v.target, v.hold), after, "{case}");
                    assert_eq!(v.replica_gate, gate + (after.0 - E), "{case}");
                }
            }
        }
    }

    /// Each switch breaks its own row, so the simulator has something to catch.
    #[test]
    fn injected_bugs_break_their_rows() {
        type Case = (
            fn(&mut Bugs),
            Option<NodeId>,
            Hold,
            MetaRequest,
            Epoch,
            Hold,
        );
        let (vol, on, off) = (7, 1, 2);
        let cases: [Case; 7] = [
            (
                |b| b.maintenance_ignores_held = true,
                Some(on),
                Hold::Unmarked,
                MetaRequest::AttachMaintenance { vol, node: off },
                10,
                Hold::Maintenance,
            ),
            (
                |b| b.start_ignores_hold = true,
                Some(on),
                Hold::Unmarked,
                MetaRequest::StartMaintenance { vol, node: on },
                10,
                Hold::Maintenance,
            ),
            (
                |b| b.unhold_any_node = true,
                Some(on),
                Hold::Unmarked,
                MetaRequest::Unhold { vol, node: off },
                9,
                Hold::Unheld,
            ),
            (
                |b| b.publish_keeps_unheld = true,
                Some(on),
                Hold::Unheld,
                MetaRequest::Publish { vol, node: on },
                9,
                Hold::Unheld,
            ),
            (
                |b| b.end_any_hold = true,
                Some(on),
                Hold::Unmarked,
                MetaRequest::EndMaintenance {
                    vol,
                    node: on,
                    epoch: 3,
                },
                9,
                Hold::Unheld,
            ),
            (
                |b| b.end_ignores_epoch = true,
                Some(on),
                Hold::Maintenance,
                MetaRequest::EndMaintenance {
                    vol,
                    node: on,
                    epoch: 8,
                },
                9,
                Hold::Unheld,
            ),
            (
                |b| b.restart_keeps_maintenance = true,
                Some(on),
                Hold::Maintenance,
                MetaRequest::Restart { vol, node: on },
                10,
                Hold::Maintenance,
            ),
        ];
        for (set, target, hold, req, epoch, after) in cases {
            for broken in [false, true] {
                let mut m = meta();
                let v = m.volumes.get_mut(&vol).unwrap();
                (v.epoch, v.target, v.hold) = (9, target, hold);
                if broken {
                    set(&mut m.bugs);
                }
                m.handle(&req);
                let v = m.volume(vol).unwrap();
                assert_eq!((v.epoch, v.hold) == (epoch, after), broken, "{req:?}");
            }
        }
    }

    #[test]
    fn isr_change_is_conditional_and_atomic() {
        let mut m = meta();
        m.handle(&MetaRequest::Attach { vol: 7, node: 1 });
        let req = |epoch, changes| MetaRequest::ChangeIsr {
            vol: 7,
            epoch,
            changes,
        };
        // Wrong epoch, wrong version, below the minimum, not a replica: all refused.
        for bad in [
            req(0, vec![change(0, 0, &[1, 2])]),
            req(1, vec![change(0, 1, &[1, 2])]),
            req(1, vec![change(0, 0, &[1])]),
            req(1, vec![change(0, 0, &[1, 4])]),
            // Atomic: the valid first change is not applied either.
            req(1, vec![change(0, 0, &[1, 2]), change(1, 0, &[2])]),
            // The same chunk twice.
            req(1, vec![change(0, 0, &[1, 2]), change(0, 0, &[1, 3])]),
        ] {
            assert!(
                matches!(m.handle(&bad), MetaReply::Rejected { .. }),
                "{bad:?}"
            );
        }
        assert_eq!(m.volume(7).unwrap().chunks[0].isr_ver, 0);

        let r = m.handle(&req(1, vec![change(0, 0, &[1, 2]), change(1, 0, &[3, 4])]));
        let MetaReply::Applied { view, .. } = r else {
            panic!("{r:?}")
        };
        assert_eq!(view.chunks[0].isr, set(&[1, 2]));
        assert_eq!(view.chunks[1].isr, set(&[3, 4]));
        assert_eq!((view.chunks[0].isr_ver, view.chunks[1].isr_ver), (1, 1));

        // A retry of an applied change no longer matches its version.
        let r = m.handle(&req(1, vec![change(0, 0, &[1, 2])]));
        assert!(matches!(r, MetaReply::Rejected { .. }));
    }

    #[test]
    fn moves_are_requested_then_carried_out_by_the_target() {
        let mut m = meta();
        m.handle(&MetaRequest::Attach { vol: 7, node: 1 });
        let mv = |from, to| MetaRequest::MoveReplica {
            vol: 7,
            chunk: 0,
            from,
            to,
        };
        // Only from a replica, to a node without one, one move at a time.
        assert!(matches!(m.handle(&mv(4, 5)), MetaReply::Rejected { .. }));
        assert!(matches!(m.handle(&mv(1, 2)), MetaReply::Rejected { .. }));
        assert!(matches!(m.handle(&mv(1, 4)), MetaReply::Applied { .. }));
        assert!(matches!(m.handle(&mv(2, 5)), MetaReply::Rejected { .. }));
        let c0 = m.volume(7).unwrap().chunks[0].clone();
        assert_eq!(
            (c0.moving, c0.isr_ver, c0.replicas.clone()),
            (Some((1, 4)), 0, vec![1, 2, 3])
        );

        let change = |ver, isr: &[NodeId], replicas: &[NodeId]| MetaRequest::ChangeIsr {
            vol: 7,
            epoch: 1,
            changes: vec![IsrChange {
                chunk: 0,
                expected_ver: ver,
                new_isr: set(isr),
                new_replicas: Some(replicas.to_vec()),
            }],
        };
        let applied = |r: MetaReply| matches!(r, MetaReply::Applied { .. });
        // Dropping the source before the destination is in sync, or another replica: refused.
        assert!(!applied(m.handle(&change(0, &[2, 3], &[2, 3]))));
        assert!(!applied(m.handle(&change(0, &[1, 2, 3], &[1, 2]))));
        // Adding the destination, outside the ISR.
        assert!(applied(m.handle(&change(0, &[1, 2, 3], &[1, 2, 3, 4]))));
        // Still refused: the destination is not in the new ISR.
        assert!(!applied(m.handle(&change(1, &[2, 3], &[2, 3, 4]))));
        // It joins (a plain ISR change), then the source goes, and the move is done.
        let mut join = change(1, &[1, 2, 3, 4], &[]);
        if let MetaRequest::ChangeIsr { changes, .. } = &mut join {
            changes[0].new_replicas = None;
        }
        assert!(applied(m.handle(&join)));
        assert!(applied(m.handle(&change(2, &[2, 3, 4], &[2, 3, 4]))));
        let c0 = &m.volume(7).unwrap().chunks[0];
        assert_eq!(
            (c0.moving, c0.replicas.clone(), c0.isr_ver),
            (None, vec![2, 3, 4], 3)
        );
        // No move pending: replica sets are fixed again.
        assert!(!applied(m.handle(&change(3, &[2, 3], &[2, 3]))));
    }

    #[test]
    fn finish_grant_uses_the_recorded_volume_not_a_matching_epoch() {
        let mut meta = IdentityMetadata::default();
        let a = [1; 16];
        let b = [2; 16];
        meta.register_store(0, a).unwrap();
        meta.register_store(1, b).unwrap();
        let place = vec![vec![
            crate::types::ReplicaRef::new(0, a),
            crate::types::ReplicaRef::new(1, b),
        ]];
        meta.create_volume(1, 1, 1, Profile::Ordinary, place.clone(), [7; 16])
            .unwrap();
        meta.create_volume(2, 1, 1, Profile::Ordinary, place, [8; 16])
            .unwrap();
        meta.attach(1, 0).unwrap();
        meta.attach(2, 0).unwrap();
        assert_eq!(meta.volume(1).unwrap().epoch, meta.volume(2).unwrap().epoch);
        let hello = HelloIdentity {
            id: crate::types::BootstrapId {
                process_generation: 1,
                connection_id: 1,
                attempt: 1,
            },
            peer: crate::types::ReplicaRef::new(0, a),
            expected: crate::types::ReplicaRef::new(0, a),
            generation: 1,
            first_epoch: 1,
            epoch: meta.volume(1).unwrap().epoch,
            session: 1,
            profile: Profile::Ordinary,
            legacy_incarnation: [0; 16],
            chunks: vec![0],
            token_epoch: meta.volume(1).unwrap().epoch,
            token_first_epoch: 1,
        };
        let record = meta.open_grant_for(1, &hello).unwrap();
        meta.attach(2, 0).unwrap();
        let proof = meta.finish_grant(record.grant).unwrap();
        assert_eq!(proof.floor_epoch, hello.epoch);
        assert_eq!(meta.grant(record.grant).unwrap().vol, 1);
    }

    /// Node 0's store, and what its session at the volume's epoch is granted.
    fn session_of_node_0(meta: &mut IdentityMetadata) -> (Vec<SessionAssignment>, Epoch) {
        let r = meta.observed(0).unwrap();
        let epoch = meta.volume(1).unwrap().epoch;
        let hello = HelloIdentity {
            id: crate::types::BootstrapId {
                process_generation: 1,
                connection_id: 1,
                attempt: 1,
            },
            peer: r,
            expected: r,
            generation: 1,
            first_epoch: 1,
            epoch,
            session: 1,
            profile: Profile::Ordinary,
            legacy_incarnation: [0; 16],
            chunks: vec![0],
            token_epoch: epoch,
            token_first_epoch: 1,
        };
        let record = meta.open_grant_for(1, &hello).unwrap();
        let proof = meta.finish_grant(record.grant).unwrap();
        (record.rows, proof.floor_epoch)
    }

    fn three_nodes() -> (IdentityMetadata, [ReplicaRef; 3]) {
        let mut m = IdentityMetadata::default();
        let refs = [0, 1, 2].map(|n| ReplicaRef::new(n, [n as u8 + 1; 16]));
        for r in refs {
            m.register_store(r.node, r.store).unwrap();
        }
        let placement = vec![vec![refs[0], refs[1]]];
        m.create_volume(1, 1, 1, Profile::Ordinary, placement, [7; 16])
            .unwrap();
        for r in &refs[..2] {
            let ver = m.volume(1).unwrap().chunks[0].isr_ver;
            m.complete_initial(1, *r, [7; 16], &[(0, ver)], true)
                .unwrap();
        }
        m.attach(1, 1).unwrap();
        (m, refs)
    }

    /// S14: a node's session opens, and gets the same, whatever its state. No transition touches
    /// the volume.
    #[test]
    fn a_state_changes_no_record_and_no_session() {
        use NodeTransition::{Admit, Fail, Heartbeat, Lapse, Missing, Timeout};
        let (mut m, _) = three_nodes();
        let volume = m.volume(1).unwrap().clone();
        let granted = session_of_node_0(&mut m);
        assert_eq!(granted.0[0].role, Role::Member);
        let mut seen = Vec::new();
        for t in [
            Heartbeat, Lapse, Missing, Heartbeat, Lapse, Missing, Timeout, Heartbeat, Admit, Fail,
            Lapse, Admit, Fail,
        ] {
            seen.push(m.node_transition(0, t).unwrap().state);
            assert_eq!(m.volume(1), Some(&volume), "{t:?}");
            assert_eq!(session_of_node_0(&mut m), granted, "{t:?}");
        }
        use NodeState as S;
        #[rustfmt::skip]
        assert_eq!(seen, [
            S::Active, S::Active, S::Missing, S::Active, S::Active, S::Missing, S::Failed,
            S::Failed, S::Active, S::Failed, S::Failed, S::Missing, S::Failed,
        ]);
        assert_eq!(m.node_transition(9, Fail), Err("node"));
    }

    #[test]
    fn a_failed_node_takes_no_new_replica() {
        let (mut m, [a, b, c]) = three_nodes();
        m.node_transition(2, NodeTransition::Fail).unwrap();
        assert_eq!(m.begin_move(1, 0, a, c, [8; 16]), Err("failed"));
        let create = |m: &mut IdentityMetadata| {
            m.create_volume(2, 1, 1, Profile::Ordinary, vec![vec![a, c]], [9; 16])
        };
        assert_eq!(create(&mut m), Err("failed"));
        // Missing is no reason to refuse.
        m.node_transition(2, NodeTransition::Admit).unwrap();
        assert_eq!(m.node_status(2).state, NodeState::Missing);
        create(&mut m).unwrap();
        m.node_transition(1, NodeTransition::Fail).unwrap();
        m.begin_move(1, 0, b, c, [8; 16]).unwrap();
    }

    /// S4, S6: only a node that is failed and not alive is forgotten, then never admitted.
    #[test]
    fn a_node_is_forgotten_only_failed_and_not_alive() {
        let (mut m, _) = three_nodes();
        m.node_transition(0, NodeTransition::Heartbeat).unwrap();
        assert_eq!(m.forget(0), Err("not failed"));
        m.node_transition(0, NodeTransition::Fail).unwrap();
        assert_eq!(m.forget(0), Err("alive"));
        m.node_transition(0, NodeTransition::Lapse).unwrap();
        assert_eq!(m.forget(0), Ok(0));
        let admitted = m.node_transition(0, NodeTransition::Admit);
        assert_eq!(admitted, Err("refused"));
        // Again, though it is alive now.
        m.node_transition(0, NodeTransition::Heartbeat).unwrap();
        assert_eq!(m.node_status(0).state, NodeState::Failed);
        assert_eq!(m.forget(0), Ok(0));
    }
}
