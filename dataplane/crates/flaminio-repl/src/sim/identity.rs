//! Ordinary identity-only simulator. It drives the same Bootstrap events and actions as
//! the runtime adapters. Snapshot and root profiles refuse before allocation; their
//! reconstruction is not invented here.
//!
//! Checker history retains acknowledged blocks, actual UUID/ref provenance and grant
//! linearization records independently of target and core flags.

use std::collections::{BTreeMap, BTreeSet};

use super::check::IdentityObs;
use crate::meta::{IdentityMetadata, InitialResult, ReplaceRequest};
use crate::msg::{HelloIdentity, SessionAssignment};
use crate::replica::{Bootstrap, BootstrapAction, BootstrapState, GrantPage};
use crate::target::IdentityTarget;
use crate::types::{
    BootstrapId, ChunkIdx, CompletionFrontier, Epoch, Profile, ReplicaRef, Role, SessionRef,
    StoreGeneration, StoreId, Value, VolumeId,
};

const VOL: VolumeId = 1;
const BLOCKS: u32 = 4;

#[derive(Debug, Clone, Default)]
pub struct IdentityBugs {
    pub replica: crate::replica::Bugs,
    pub target: crate::target::Bugs,
    pub meta: crate::meta::IdentityBugs,
    pub replacement_current_only: bool,
    pub replacement_skip_pinned_root: bool,
}

#[derive(Debug, Clone)]
struct Store {
    uuid: StoreId,
    generation: StoreGeneration,
    fence: Epoch,
    chunks: BTreeMap<ChunkIdx, BTreeMap<u32, Value>>,
}

impl Store {
    fn new(uuid: StoreId, generation: StoreGeneration) -> Self {
        Self {
            uuid,
            generation,
            fence: 0,
            chunks: BTreeMap::new(),
        }
    }
}

/// One ordinary identity cluster.
pub struct Model {
    meta: IdentityMetadata,
    stores: Vec<Store>,
    boots: Vec<Bootstrap>,
    target: IdentityTarget,
    history: Vec<IdentityObs>,
    bugs: IdentityBugs,
    next_attempt: u64,
    next_session: u64,
    seq: u64,
    delayed: Vec<Delayed>,
}

#[derive(Debug, Clone)]
enum Delayed {
    Grant(usize, HelloIdentity),
}

fn uuid_for(node: u32, generation: u64) -> StoreId {
    let mut id = [0u8; 16];
    id[0] = node as u8 + 1;
    id[1] = generation as u8;
    id[15] = 1;
    id
}

impl Model {
    pub fn new(nodes: u32, bugs: IdentityBugs) -> Self {
        let stores = (0..nodes)
            .map(|n| Store::new(uuid_for(n, 1), 1))
            .collect::<Vec<_>>();
        let boots = stores
            .iter()
            .map(|s| {
                let mut b = Bootstrap::new(s.uuid, s.generation);
                #[cfg(test)]
                {
                    b.bugs = bugs.replica;
                }
                b
            })
            .collect();
        let local = ReplicaRef::new(0, stores[0].uuid);
        let mut target = IdentityTarget::new(0, VOL, local, 1, 1);
        #[cfg(test)]
        {
            target.bugs = bugs.target;
        }
        let mut meta = IdentityMetadata::default();
        #[cfg(test)]
        {
            meta.bugs = bugs.meta;
        }
        Self {
            meta,
            stores,
            boots,
            target,
            history: Vec::new(),
            bugs,
            next_attempt: 1,
            next_session: 1,
            seq: 0,
            delayed: Vec::new(),
        }
    }

    pub fn history(&self) -> &[IdentityObs] {
        &self.history
    }

    pub fn setup_rf(&mut self, rf: usize, min_isr: usize) -> Result<(), String> {
        let mut placement = Vec::new();
        let mut refs = Vec::new();
        for n in 0..rf {
            let uuid = self.stores[n].uuid;
            let generation = self
                .meta
                .register_store(n as u32, uuid)
                .map_err(|e| e.to_string())?;
            self.stores[n].generation = generation;
            self.boots[n].set_opened(uuid, generation);
            self.history.push(IdentityObs::Registered {
                node: n as u32,
                uuid,
                generation,
            });
            refs.push(ReplicaRef::new(n as u32, uuid));
        }
        placement.push(refs);
        self.meta
            .create_volume(VOL, 1, min_isr, Profile::Ordinary, placement, [7; 16])
            .map_err(|e| e.to_string())?;
        self.meta.attach(VOL, 0).map_err(|e| e.to_string())?;
        self.target.epoch = self.meta.volume(VOL).expect("volume").epoch;
        Ok(())
    }

    fn hello(&self, node: usize, chunks: Vec<ChunkIdx>) -> HelloIdentity {
        let store = &self.stores[node];
        let epoch = self.meta.volume(VOL).expect("volume").epoch;
        HelloIdentity {
            id: BootstrapId {
                process_generation: 1,
                connection_id: node as u64 + 1,
                attempt: self.next_attempt,
            },
            peer: ReplicaRef::new(0, self.stores[0].uuid),
            expected: ReplicaRef::new(node as u32, store.uuid),
            generation: store.generation,
            first_epoch: 1,
            epoch,
            session: self.next_session,
            profile: Profile::Ordinary,
            legacy_incarnation: [0; 16],
            chunks,
            token_epoch: epoch,
            token_first_epoch: 1,
        }
    }

    /// Runs one Hello to Ready, ConfirmingInitial reopen, or refusal.
    pub fn bootstrap(&mut self, node: usize) -> Result<BootstrapState, String> {
        self.next_attempt += 1;
        self.next_session += 1;
        let hello = self.hello(node, vec![0]);
        self.boots[node].set_held(self.stores[node].chunks.keys().copied().collect());
        self.boots[node].set_durable_fence(self.stores[node].fence);
        let actions = self.boots[node].hello_accepted(hello.clone());
        self.drive(node, hello, actions)
    }

    fn drive(
        &mut self,
        node: usize,
        hello: HelloIdentity,
        mut actions: Vec<BootstrapAction>,
    ) -> Result<BootstrapState, String> {
        while let Some(action) = actions.pop() {
            match action {
                BootstrapAction::OpenGrant { hello, .. } => {
                    match self.meta.open_grant_for(VOL, &hello) {
                        Ok(record) => {
                            actions.extend(self.boots[node].grant_opened(
                                hello.id,
                                record.grant,
                                record.digest,
                                0,
                            ));
                        }
                        Err(_) => {
                            self.boots[node].cancel(hello.id, "grant");
                            return Ok(BootstrapState::Cancelled);
                        }
                    }
                }
                BootstrapAction::ReadGrantPage { id, grant, cursor } => {
                    let record = self.meta.grant(grant).ok_or("grant")?.clone();
                    let rows = if cursor == 0 {
                        record.rows.clone()
                    } else {
                        Vec::new()
                    };
                    actions.extend(self.boots[node].grant_page(
                        id,
                        GrantPage {
                            grant,
                            cursor,
                            rows,
                            next: record.rows.len() as u32,
                            complete: true,
                            digest: record.digest,
                        },
                    ));
                }
                BootstrapAction::FinishGrant { id, grant, .. } => {
                    let proof = self.meta.finish_grant(grant).map_err(|e| e.to_string())?;
                    let role = self
                        .meta
                        .grant(grant)
                        .and_then(|g| g.rows.first().map(|r| r.role))
                        .unwrap_or(Role::Unspecified);
                    self.history.push(IdentityObs::GrantChecked {
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        epoch: hello.epoch,
                        first_epoch: hello.first_epoch,
                        role,
                    });
                    actions.extend(self.boots[node].grant_finished(
                        id,
                        proof,
                        self.stores[node].fence,
                    ));
                }
                BootstrapAction::DeleteEarlierIncarnation { id, action, .. } => {
                    actions.extend(self.boots[node].cleanup_done(id, action, true));
                }
                BootstrapAction::PersistFence {
                    id,
                    session,
                    action,
                    epoch,
                    ..
                } => {
                    self.stores[node].fence = self.stores[node].fence.max(epoch);
                    self.history.push(IdentityObs::DurableFence {
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        epoch: self.stores[node].fence,
                    });
                    actions.extend(self.boots[node].fence_durable(id, action, epoch, session));
                }
                BootstrapAction::CreateAuthorizedChunk {
                    id,
                    session,
                    action,
                    chunk,
                    role,
                    operation,
                } => {
                    self.stores[node].chunks.entry(chunk).or_default();
                    self.history.push(IdentityObs::DurableChunk {
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        chunk,
                    });
                    self.boots[node].set_held(self.stores[node].chunks.keys().copied().collect());
                    actions.extend(
                        self.boots[node].chunk_durable(id, action, chunk, role, operation, session),
                    );
                }
                BootstrapAction::CompleteInitialReplicas {
                    id,
                    action,
                    operation,
                    rows,
                    ..
                } => {
                    let durable = self.stores[node].chunks.contains_key(&0)
                        && self.stores[node].fence >= hello.epoch;
                    let result =
                        self.meta
                            .complete_initial(VOL, hello.expected, operation, &rows, durable);
                    if result.is_ok() {
                        for (chunk, _) in &rows {
                            self.history.push(IdentityObs::PendingConsumed {
                                node: node as u32,
                                uuid: self.stores[node].uuid,
                                chunk: *chunk,
                            });
                        }
                    }
                    let ok = matches!(
                        result,
                        Ok(ref rows) if rows.iter().all(|r| matches!(
                            r,
                            InitialResult::Applied | InitialResult::AlreadyEarned
                        ))
                    );
                    actions.extend(self.boots[node].initial_completed(id, action, ok));
                }
                BootstrapAction::FencedIdentity {
                    id,
                    session,
                    allowed,
                } => {
                    self.history.push(IdentityObs::Ready {
                        id,
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        fence: self.stores[node].fence,
                    });
                    self.target.open_session(hello.expected, session);
                    if allowed.iter().any(|row| row.role == Role::Member) {
                        let mut earned = self.meta.volume(VOL).expect("volume").chunks[0]
                            .isr_refs
                            .iter()
                            .copied()
                            .filter(|r| {
                                self.meta.volume(VOL).expect("volume").chunks[0]
                                    .initial_pending
                                    .iter()
                                    .all(|p| p != r)
                            })
                            .collect::<BTreeSet<_>>();
                        if self.bugs.replica.identity_alias {
                            earned.insert(hello.expected);
                        }
                        self.target.set_earned(0, earned);
                    }
                    let pending = self.meta.volume(VOL).expect("volume").chunks[0]
                        .initial_pending
                        .len() as u32;
                    self.target.set_pending(0, pending);
                    return Ok(BootstrapState::Ready);
                }
                BootstrapAction::Refused { reason, .. } => {
                    if reason == "initial_complete_reopen" {
                        return Ok(BootstrapState::ConfirmingInitial);
                    }
                    return Ok(BootstrapState::Cancelled);
                }
                BootstrapAction::CancelGrant { grant, .. } => {
                    self.meta.cancel_grant(grant);
                }
            }
        }
        Ok(self.boots[node].state())
    }

    pub fn earn_all(&mut self) -> Result<(), String> {
        let n = self.stores.len();
        for node in 0..n {
            if self.meta.volume(VOL).expect("volume").chunks[0]
                .replica_refs
                .iter()
                .any(|r| r.node == node as u32)
            {
                let state = self.bootstrap(node)?;
                if state == BootstrapState::ConfirmingInitial {
                    let state = self.bootstrap(node)?;
                    if state != BootstrapState::Ready {
                        return Err(format!("member reopen {state:?}"));
                    }
                } else if state != BootstrapState::Ready
                    && self.meta.volume(VOL).expect("volume").chunks[0]
                        .initial_pending
                        .is_empty()
                {
                    return Err(format!("bootstrap {state:?}"));
                }
            }
        }
        let pending = self.meta.volume(VOL).expect("volume").chunks[0]
            .initial_pending
            .len() as u32;
        self.target.set_pending(0, pending);
        let earned = self.meta.volume(VOL).expect("volume").chunks[0]
            .isr_refs
            .iter()
            .copied()
            .collect();
        self.target.set_earned(0, earned);
        Ok(())
    }

    pub fn write_block(&mut self, block: u32, value: Value) -> Result<bool, String> {
        if !self.target.admit_client(0) {
            self.history.push(IdentityObs::ClientIo { ok: false });
            return Ok(false);
        }
        self.seq += 1;
        let seq = self.seq;
        let isr = self.meta.volume(VOL).expect("volume").chunks[0]
            .isr_refs
            .clone();
        for r in &isr {
            let node = r.node as usize;
            if self.stores[node].uuid != r.store && !self.bugs.replica.identity_alias {
                continue;
            }
            if let Some(chunk) = self.stores[node].chunks.get_mut(&0) {
                chunk.insert(block, value);
            }
            if let Some(session) = self.boots[node].session() {
                self.target.record_write(0, seq, *r, session);
                let credited = self.target.credit_ack(0, seq, *r, session);
                self.history.push(IdentityObs::Ack {
                    chunk: 0,
                    seq,
                    node: r.node,
                    uuid: r.store,
                    session: session.session,
                    credited,
                });
            }
        }
        self.history.push(IdentityObs::ClientIo { ok: true });
        Ok(true)
    }

    pub fn read_block(&mut self, block: u32) -> Option<Value> {
        let Some(source) = self.target.source(0) else {
            self.history.push(IdentityObs::Read {
                source_node: 0,
                source_uuid: [0; 16],
                value: 0,
                ok: false,
            });
            return None;
        };
        let node = source.node as usize;
        let value = self.stores[node]
            .chunks
            .get(&0)
            .and_then(|c| c.get(&block).copied())
            .unwrap_or(0);
        let earned = self.meta.volume(VOL).expect("volume").chunks[0]
            .isr_refs
            .contains(&source)
            && self.stores[node].uuid == source.store;
        let ok =
            earned || self.bugs.replica.identity_alias || self.bugs.target.promote_blank_source;
        self.history.push(IdentityObs::Read {
            source_node: source.node,
            source_uuid: source.store,
            value,
            ok,
        });
        if ok { Some(value) } else { None }
    }

    /// Crash keeps UUID and durable state. Volatile bootstrap/session is lost.
    pub fn crash(&mut self, node: usize) {
        let store = &self.stores[node];
        self.boots[node] = Bootstrap::new(store.uuid, store.generation);
        #[cfg(test)]
        {
            self.boots[node].bugs = self.bugs.replica;
        }
        self.target
            .close_session(ReplicaRef::new(node as u32, store.uuid));
    }

    /// Removes durable state, chooses a fresh UUID and registers the new lifetime.
    pub fn lost_store(&mut self, node: usize) -> Result<(), String> {
        let old = self.stores[node].uuid;
        let generation = self.stores[node].generation + 1;
        let new = uuid_for(node as u32, generation);
        self.stores[node] = Store::new(new, generation);
        let registered = self
            .meta
            .register_store(node as u32, new)
            .map_err(|e| e.to_string())?;
        self.stores[node].generation = registered;
        self.boots[node] = Bootstrap::new(new, registered);
        #[cfg(test)]
        {
            self.boots[node].bugs = self.bugs.replica;
        }
        self.target.close_session(ReplicaRef::new(node as u32, old));
        self.history.push(IdentityObs::Lost {
            node: node as u32,
            old,
            new,
        });
        self.history.push(IdentityObs::Registered {
            node: node as u32,
            uuid: new,
            generation: registered,
        });
        Ok(())
    }

    pub fn erase_chunk_same_uuid(&mut self, node: usize) {
        self.stores[node].chunks.remove(&0);
    }

    pub fn delay_and_cancel(&mut self, node: usize) -> Result<(), String> {
        self.next_attempt += 1;
        self.next_session += 1;
        let hello = self.hello(node, vec![0]);
        let actions = self.boots[node].hello_accepted(hello.clone());
        let BootstrapAction::OpenGrant { .. } = actions[0] else {
            return Err("open".into());
        };
        self.delayed.push(Delayed::Grant(node, hello.clone()));
        self.boots[node].cancel(hello.id, "cancel");
        self.history.push(IdentityObs::Cancelled { id: hello.id });
        // Deliver the late grant after cancel.
        if let Some(Delayed::Grant(node, hello)) = self.delayed.pop()
            && let Ok(record) = self.meta.open_grant_for(VOL, &hello)
        {
            let late = self.boots[node].grant_opened(hello.id, record.grant, record.digest, 0);
            if late
                .iter()
                .any(|a| matches!(a, BootstrapAction::FencedIdentity { .. }))
            {
                self.history.push(IdentityObs::Ready {
                    id: hello.id,
                    node: node as u32,
                    uuid: self.stores[node].uuid,
                    fence: self.stores[node].fence,
                });
            }
        }
        Ok(())
    }

    pub fn refuse_profile(&mut self, profile: Profile) -> bool {
        let mut hello = self.hello(0, vec![0]);
        hello.profile = profile;
        if profile.legacy() {
            hello.first_epoch = 0;
            hello.legacy_incarnation = [9; 16];
            hello.token_first_epoch = 0;
        }
        let refused = self.meta.open_grant_for(VOL, &hello).is_err()
            || !profile.supported() && !self.bugs.meta.accept_unsupported_profile;
        if refused {
            self.history.push(IdentityObs::ProfileRefused { profile });
        }
        refused
    }

    pub fn replace_lost(&mut self, lost: usize, dirty_block: Option<u32>) -> Result<bool, String> {
        let old = ReplicaRef::new(
            lost as u32,
            self.history
                .iter()
                .rev()
                .find_map(|obs| match obs {
                    IdentityObs::Lost { node, old, .. } if *node == lost as u32 => Some(*old),
                    _ => None,
                })
                .ok_or("lost")?,
        );
        let new = ReplicaRef::new(lost as u32, self.stores[lost].uuid);
        self.meta
            .shrink_isr(VOL, 0, old)
            .map_err(|e| e.to_string())?;
        let ver = self.meta.volume(VOL).expect("volume").chunks[0].isr_ver;
        let generation = self.stores[lost].generation;
        self.meta
            .replace_store(ReplaceRequest {
                vol: VOL,
                chunk: 0,
                old,
                new,
                expected_ver: ver,
                expected_generation: generation,
                operation: [3; 16],
                profile: Profile::Ordinary,
            })
            .map_err(|e| e.to_string())?;
        let source = self.target.source(0).ok_or("source")?;
        let required: BTreeSet<u32> = (0..BLOCKS).collect();
        let frontier = self.meta.frontier(VOL, 0, new).map_err(|e| e.to_string())?;
        if self
            .target
            .begin_replacement(0, source, required.clone(), frontier)
            .is_err()
        {
            self.history.push(IdentityObs::Join {
                node: lost as u32,
                uuid: new.store,
                complete: false,
                frontier_match: false,
            });
            return Ok(false);
        }
        let src = source.node as usize;
        for block in 0..BLOCKS {
            if self.bugs.target.replacement_dirty_only {
                if dirty_block == Some(block) {
                    self.target.copy_block(0, block, false);
                    let value = self.stores[src]
                        .chunks
                        .get(&0)
                        .and_then(|c| c.get(&block))
                        .copied();
                    if let Some(v) = value {
                        self.stores[lost]
                            .chunks
                            .entry(0)
                            .or_default()
                            .insert(block, v);
                    }
                }
                continue;
            }
            if self.bugs.replacement_current_only || self.bugs.replacement_skip_pinned_root {
                // Unsupported profiles refuse before this path; the mutant still records a
                // current-only copy so the checker can catch an accepted profile.
                let value = self.stores[src]
                    .chunks
                    .get(&0)
                    .and_then(|c| c.get(&block))
                    .copied();
                if let Some(v) = value {
                    self.target.copy_block(0, block, false);
                    self.stores[lost]
                        .chunks
                        .entry(0)
                        .or_default()
                        .insert(block, v);
                }
                continue;
            }
            let value = self.stores[src]
                .chunks
                .get(&0)
                .and_then(|c| c.get(&block))
                .copied();
            match value {
                Some(v) => {
                    self.target.copy_block(0, block, false);
                    self.stores[lost]
                        .chunks
                        .entry(0)
                        .or_default()
                        .insert(block, v);
                }
                None => {
                    self.target.copy_block(0, block, true);
                    self.stores[lost].chunks.entry(0).or_default();
                }
            }
        }
        let complete = self.target.reconstruction_complete(0);
        let current = self.meta.frontier(VOL, 0, new).map_err(|e| e.to_string())?;
        let evidence = if self.bugs.target.join_stale_frontier {
            CompletionFrontier {
                chunk_version: frontier.chunk_version.saturating_sub(1),
                ..frontier
            }
        } else {
            frontier
        };
        let joined = self.target.join_frontier(0, evidence, current).is_ok()
            && self
                .meta
                .join_replacement(VOL, 0, evidence, current)
                .is_ok();
        self.history.push(IdentityObs::Join {
            node: lost as u32,
            uuid: new.store,
            complete,
            frontier_match: evidence == current,
        });
        Ok(joined)
    }

    pub fn credit_old_ack_after_replace(&mut self, lost: usize, old_session: SessionRef) -> bool {
        let new = ReplicaRef::new(lost as u32, self.stores[lost].uuid);
        let credited = self.target.credit_ack(0, 1, new, old_session)
            || self.target.credit_lease(new, old_session);
        self.history.push(IdentityObs::Ack {
            chunk: 0,
            seq: 1,
            node: new.node,
            uuid: new.store,
            session: old_session.session,
            credited,
        });
        self.history.push(IdentityObs::Lease {
            node: new.node,
            uuid: new.store,
            session: old_session.session,
            credited,
        });
        credited
    }

    pub fn old_session(&self, node: usize) -> Option<SessionRef> {
        self.boots[node].session()
    }

    pub fn store_uuid(&self, node: usize) -> StoreId {
        self.stores[node].uuid
    }

    pub fn block(&self, node: usize, block: u32) -> Option<Value> {
        self.stores[node]
            .chunks
            .get(&0)
            .and_then(|c| c.get(&block).copied())
    }

    pub fn pending_empty(&self) -> bool {
        self.meta
            .volume(VOL)
            .is_some_and(|v| v.chunks[0].initial_pending.is_empty())
    }

    pub fn grant_role(&mut self, node: usize) -> Result<Role, String> {
        self.next_attempt += 1;
        self.next_session += 1;
        let hello = self.hello(node, vec![0]);
        let record = self
            .meta
            .open_grant_for(VOL, &hello)
            .map_err(|e| e.to_string())?;
        Ok(record.rows[0].role)
    }
}

/// Runs every ordinary identity witness. Snapshot/root profiles refuse.
pub fn run_clean() -> Result<(), String> {
    witness_initial_durable(IdentityBugs::default())?;
    witness_consumed_never_reissued(IdentityBugs::default())?;
    witness_earned_ref_only(IdentityBugs::default())?;
    witness_ack_lease_isolation(IdentityBugs::default())?;
    witness_bootstrap_authority(IdentityBugs::default())?;
    witness_fence_before_ready(IdentityBugs::default())?;
    witness_grant_before_create(IdentityBugs::default())?;
    witness_callbacks(IdentityBugs::default())?;
    witness_replacement_version(IdentityBugs::default())?;
    witness_full_range(IdentityBugs::default())?;
    witness_no_source(IdentityBugs::default())?;
    witness_unsupported_profiles(IdentityBugs::default())?;
    Ok(())
}

pub fn witness_initial_durable(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    // Consume pending without a durable chunk/floor when the mutant is on.
    if m.bugs.meta.earn_before_initial_durable {
        let hello_ref = ReplicaRef::new(0, m.stores[0].uuid);
        let _ = m
            .meta
            .complete_initial(VOL, hello_ref, [7; 16], &[(0, 0)], false);
        m.history.push(IdentityObs::PendingConsumed {
            node: 0,
            uuid: m.stores[0].uuid,
            chunk: 0,
        });
    } else {
        let _ = m.bootstrap(0);
        m.crash(0);
        let _ = m.bootstrap(0);
        m.earn_all()?;
        let _ = m.write_block(0, 42);
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_consumed_never_reissued(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs.clone());
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    if !m.write_block(1, 99)? {
        return Err("write after earn".into());
    }
    m.erase_chunk_same_uuid(1);
    m.crash(1);
    let role = m.grant_role(1)?;
    m.history.push(IdentityObs::GrantChecked {
        node: 1,
        uuid: m.stores[1].uuid,
        epoch: m.meta.volume(VOL).expect("volume").epoch,
        first_epoch: 1,
        role,
    });
    let state = m.bootstrap(1)?;
    if role == Role::Member && state == BootstrapState::Ready {
        return Err("initial_consumed_never_reissued: missing MEMBER became Ready".into());
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_earned_ref_only(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    if !m.write_block(0, 7)? {
        return Err("write".into());
    }
    m.lost_store(1)?;
    // A detached attach on the replacement must not serve the old UUID's data.
    let replacement = ReplicaRef::new(1, m.stores[1].uuid);
    if m.bugs.replica.identity_alias {
        m.target.set_earned(0, [replacement].into_iter().collect());
        if let Some(session) = m.boots[0].session() {
            m.target.open_session(replacement, session);
        }
        m.history.push(IdentityObs::Read {
            source_node: 1,
            source_uuid: m
                .history
                .iter()
                .rev()
                .find_map(|obs| match obs {
                    IdentityObs::Lost { old, .. } => Some(*old),
                    _ => None,
                })
                .unwrap_or([0; 16]),
            value: 0,
            ok: true,
        });
    } else {
        let _ = m.read_block(0);
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_ack_lease_isolation(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    let old = m.old_session(1).ok_or("session")?;
    if !m.write_block(0, 5)? {
        return Err("write".into());
    }
    let old_uuid = m.stores[1].uuid;
    m.lost_store(1)?;
    let credited = m.credit_old_ack_after_replace(1, old);
    if credited {
        m.history.push(IdentityObs::Ack {
            chunk: 0,
            seq: 1,
            node: 1,
            uuid: old_uuid,
            session: old.session,
            credited: true,
        });
        m.history.push(IdentityObs::Lease {
            node: 1,
            uuid: old_uuid,
            session: old.session,
            credited: true,
        });
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_bootstrap_authority(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(3, bugs);
    m.setup_rf(3, 1)?;
    m.earn_all()?;
    m.meta.attach(VOL, 1).map_err(|e| e.to_string())?;
    m.lost_store(2)?;
    m.next_attempt += 1;
    m.next_session += 1;
    let mut hello = m.hello(2, vec![0]);
    hello.token_epoch = hello.epoch.saturating_sub(1);
    hello.token_first_epoch = 0;
    let actions = m.boots[2].hello_accepted(hello.clone());
    if actions
        .iter()
        .any(|a| matches!(a, BootstrapAction::OpenGrant { .. }))
    {
        m.history.push(IdentityObs::DurableFence {
            node: 2,
            uuid: m.stores[2].uuid,
            epoch: hello.epoch,
        });
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_fence_before_ready(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    let _ = m.bootstrap(0);
    crate::sim::check::check_identity(m.history())
}

pub fn witness_grant_before_create(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    // A session opened before a replacement refuses BeginResync without a dest grant.
    let mut core = crate::replica::ReplicaCore::default();
    core.add_chunk(VOL, 0, BLOCKS).ok();
    let session = m.old_session(0).ok_or("session")?;
    let allowed = [(
        0,
        SessionAssignment {
            chunk: 0,
            role: Role::Member,
            ref_: ReplicaRef::new(0, m.store_uuid(0)),
            operation: [0; 16],
            chunk_version: 0,
            snapshot_generation: 0,
            root_set_digest: [0; 32],
            pending_initial_count: 0,
        },
    )]
    .into_iter()
    .collect();
    core.install_session(VOL, session, allowed);
    #[cfg(test)]
    {
        core.bugs = m.bugs.replica;
    }
    let action = core.handle(&crate::msg::ToReplica {
        vol: VOL,
        epoch: session.epoch,
        session: session.session,
        req: 1,
        body: crate::msg::Request::<()>::BeginResync { chunk: 1 },
    });
    if matches!(action, crate::replica::Action::CreateChunk { .. }) {
        return Err("grant_role_before_create: ungranted BeginResync created a chunk".into());
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_callbacks(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.delay_and_cancel(0)?;
    crate::sim::check::check_identity(m.history())
}

pub fn witness_replacement_version(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    let _ = m.write_block(0, 11)?;
    m.lost_store(1)?;
    let old = ReplicaRef::new(
        1,
        m.history
            .iter()
            .rev()
            .find_map(|obs| match obs {
                IdentityObs::Lost { old, .. } => Some(*old),
                _ => None,
            })
            .ok_or("lost")?,
    );
    m.meta.shrink_isr(VOL, 0, old).map_err(|e| e.to_string())?;
    m.meta.attach(VOL, 0).map_err(|e| e.to_string())?;
    // Stale version after takeover.
    let old_uuid = m.history.iter().rev().find_map(|obs| match obs {
        IdentityObs::Lost { old, .. } => Some(*old),
        _ => None,
    });
    if let Some(old) = old_uuid {
        let new = ReplicaRef::new(1, m.store_uuid(1));
        if m.meta
            .replace_store(ReplaceRequest {
                vol: VOL,
                chunk: 0,
                old: ReplicaRef::new(1, old),
                new,
                expected_ver: 0,
                expected_generation: m.stores[1].generation,
                operation: [4; 16],
                profile: Profile::Ordinary,
            })
            .is_ok()
        {
            m.history.push(IdentityObs::Join {
                node: 1,
                uuid: new.store,
                complete: true,
                frontier_match: false,
            });
        }
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_full_range(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    if !m.write_block(0, 21)? {
        return Err("untouched write".into());
    }
    m.lost_store(1)?;
    if !m.write_block(1, 22)? {
        return Err("post-loss write".into());
    }
    let joined = m.replace_lost(1, Some(1))?;
    if joined && m.block(1, 0) != Some(21) {
        m.history.push(IdentityObs::Join {
            node: 1,
            uuid: m.stores[1].uuid,
            complete: false,
            frontier_match: true,
        });
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_no_source(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    let _ = m.write_block(0, 3)?;
    m.lost_store(0)?;
    m.lost_store(1)?;
    let read = m.read_block(0);
    if read.is_some() && !m.bugs.target.promote_blank_source {
        return Err("no_authoritative_source_no_success: read succeeded".into());
    }
    if m.write_block(0, 4)? && !m.bugs.target.promote_blank_source {
        return Err("no_authoritative_source_no_success: write succeeded".into());
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_unsupported_profiles(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    for profile in [Profile::Snapshot, Profile::Roots, Profile::LegacySnapshot] {
        if !m.refuse_profile(profile) {
            return Err(format!("unsupported profile {profile:?} allocated"));
        }
    }
    crate::sim::check::check_identity(m.history())
}
