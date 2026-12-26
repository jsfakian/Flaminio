//! Ordinary identity-only simulator. It drives the same Bootstrap events and actions as
//! the runtime adapters. Snapshot and root profiles refuse before allocation; their
//! reconstruction is not invented here. Client I/O and replacement on the sessions this opens
//! are [`super::replacement`]'s.
//!
//! Checker history retains acknowledged blocks, actual UUID/ref provenance and grant
//! linearization records independently of target and core flags.

use std::collections::BTreeMap;

use super::check::{IdentityObs, check_identity};
use crate::meta::{IdentityMetadata, InitialResult, MAX_INITIAL_PER_REQUEST, ReplaceRequest};
use crate::msg::{HelloIdentity, SessionAssignment};
use crate::replacement::Change;
use crate::replica::{Bootstrap, BootstrapAction, BootstrapState, GrantPage};
use crate::types::{
    BootstrapId, ChunkIdx, Epoch, Profile, ReplicaRef, Role, SessionRef, StoreGeneration, StoreId,
    Value, VolumeId,
};

const VOL: VolumeId = 1;
const BLOCKS: u32 = 4;

#[derive(Debug, Clone, Default)]
pub struct IdentityBugs {
    pub replica: crate::replica::Bugs,
    pub meta: crate::meta::IdentityBugs,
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
    history: Vec<IdentityObs>,
    bugs: IdentityBugs,
    next_attempt: u64,
    next_session: u64,
    delayed: Vec<Delayed>,
    delay_grant: bool,
    delay_cleanup: bool,
    delay_fence: bool,
    delay_create: bool,
    delay_metadata: bool,
    held: Vec<Held>,
}

#[derive(Debug, Clone)]
enum Delayed {
    Grant(usize, HelloIdentity),
}

#[derive(Debug, Clone)]
enum Held {
    /// The metadata service's answer, on its way.
    Grant(usize, HelloIdentity, [u8; 32], [u8; 32]),
    Cleanup(usize, HelloIdentity, u64),
    Fence(usize, HelloIdentity, u64, Epoch, SessionRef),
    Create(
        usize,
        HelloIdentity,
        u64,
        ChunkIdx,
        Role,
        crate::types::OperationId,
        SessionRef,
    ),
    Metadata(
        usize,
        HelloIdentity,
        BootstrapId,
        u64,
        crate::types::OperationId,
        Vec<(ChunkIdx, u64)>,
    ),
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
        let mut meta = IdentityMetadata::default();
        #[cfg(test)]
        {
            meta.bugs = bugs.meta;
        }
        Self {
            meta,
            stores,
            boots,
            history: Vec::new(),
            bugs,
            next_attempt: 1,
            next_session: 1,
            delayed: Vec::new(),
            delay_grant: false,
            delay_cleanup: false,
            delay_fence: false,
            delay_create: false,
            delay_metadata: false,
            held: Vec::new(),
        }
    }

    pub fn delay_callbacks(
        &mut self,
        grant: bool,
        cleanup: bool,
        fence: bool,
        create: bool,
        metadata: bool,
    ) {
        self.delay_grant = grant;
        self.delay_cleanup = cleanup;
        self.delay_fence = fence;
        self.delay_create = create;
        self.delay_metadata = metadata;
    }

    pub fn held_len(&self) -> usize {
        self.held.len()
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
        let chunks = self.meta.volume(VOL).expect("volume").chunks.len();
        let hello = self.hello(node, (0..chunks as ChunkIdx).collect());
        self.bootstrap_with(node, hello)
    }

    /// One growth step of `chunks` chunks on every store, under an operation of its own. It must
    /// leave the epoch and the earlier chunks as they were.
    fn grow(&mut self, chunks: usize) -> Result<(), String> {
        let before = self.meta.volume(VOL).expect("volume").clone();
        let nodes = 0..self.stores.len();
        let refs: Vec<_> = nodes
            .map(|n| ReplicaRef::new(n as u32, self.stores[n].uuid))
            .collect();
        let operation = [100 + before.chunks.len() as u8; 16];
        self.meta.grow(VOL, vec![refs; chunks], operation)?;
        let after = self.meta.volume(VOL).expect("volume");
        if after.epoch != before.epoch || !after.chunks.starts_with(&before.chunks) {
            return Err("growth: a step changed the epoch or an earlier chunk".into());
        }
        Ok(())
    }

    /// Every store earns its initial copies in one session and serves in the next.
    fn earn_grown(&mut self) -> Result<(), String> {
        for node in 0..self.stores.len() {
            let states = [self.bootstrap(node)?, self.bootstrap(node)?];
            let store = ReplicaRef::new(node as u32, self.stores[node].uuid);
            let chunks = &self.meta.volume(VOL).expect("volume").chunks;
            let pending = (chunks.iter())
                .filter(|c| c.initial_pending.contains(&store))
                .count();
            if pending > 0 || states[1] != BootstrapState::Ready {
                return Err(format!(
                    "growth: node {node} never earns {pending} of its {} copies: {states:?}",
                    chunks.len()
                ));
            }
        }
        Ok(())
    }

    /// Sends `hello` to the replica on `node`, whatever store it names.
    fn bootstrap_with(
        &mut self,
        node: usize,
        hello: HelloIdentity,
    ) -> Result<BootstrapState, String> {
        self.boots[node].set_held(self.stores[node].chunks.keys().copied().collect());
        self.boots[node].set_durable_fence(self.stores[node].fence);
        let previous = self.boots[node].session().map(|s| s.bootstrap);
        let actions = self.boots[node].hello_accepted(hello.clone());
        if actions
            .iter()
            .any(|a| matches!(a, BootstrapAction::OpenGrant { .. }))
        {
            self.history.push(IdentityObs::HelloAccepted {
                expected: hello.expected.store,
                opened: self.stores[node].uuid,
            });
            if let Some(id) = previous.filter(|id| *id != hello.id) {
                self.history.push(IdentityObs::Cancelled { id });
            }
        }
        self.drive(node, hello, actions)
    }

    /// The copies of `rows` and the fence of `hello` are on the store.
    fn durable(&self, node: usize, hello: &HelloIdentity, rows: &[(ChunkIdx, u64)]) -> bool {
        let store = &self.stores[node];
        rows.iter().all(|(c, _)| store.chunks.contains_key(c)) && store.fence >= hello.epoch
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
                    if self.delay_grant {
                        let record = self
                            .meta
                            .open_grant_for(VOL, &hello)
                            .map_err(|e| e.to_string())?;
                        self.held
                            .push(Held::Grant(node, hello, record.grant, record.digest));
                        return Ok(self.boots[node].state());
                    }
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
                    let rows = &self.meta.grant(grant).ok_or("grant")?.rows;
                    let rows = rows
                        .iter()
                        .map(|r| (r.chunk, r.role, r.operation))
                        .collect();
                    self.history.push(IdentityObs::GrantChecked {
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        epoch: hello.epoch,
                        first_epoch: hello.first_epoch,
                        rows,
                    });
                    actions.extend(self.boots[node].grant_finished(
                        id,
                        proof,
                        self.stores[node].fence,
                    ));
                }
                BootstrapAction::DeleteEarlierIncarnation { id, action, .. } => {
                    if self.delay_cleanup {
                        self.held.push(Held::Cleanup(node, hello, action));
                        return Ok(self.boots[node].state());
                    }
                    actions.extend(self.boots[node].cleanup_done(id, action, true));
                }
                BootstrapAction::PersistFence {
                    id,
                    session,
                    action,
                    epoch,
                    ..
                } => {
                    if self.delay_fence {
                        self.held
                            .push(Held::Fence(node, hello, action, epoch, session));
                        return Ok(self.boots[node].state());
                    }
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
                    if self.delay_create {
                        self.held.push(Held::Create(
                            node, hello, action, chunk, role, operation, session,
                        ));
                        return Ok(self.boots[node].state());
                    }
                    self.stores[node].chunks.entry(chunk).or_default();
                    self.history.push(IdentityObs::DurableChunk {
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        chunk,
                        operation,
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
                    if self.delay_metadata {
                        self.held
                            .push(Held::Metadata(node, hello, id, action, operation, rows));
                        return Ok(self.boots[node].state());
                    }
                    let durable = self.durable(node, &hello, &rows);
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
                BootstrapAction::FencedIdentity { id, .. } => {
                    self.history.push(IdentityObs::Ready {
                        id,
                        node: node as u32,
                        uuid: self.stores[node].uuid,
                        fence: self.stores[node].fence,
                    });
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
        Ok(())
    }

    /// Crash keeps UUID and durable state. Volatile bootstrap/session is lost.
    pub fn deliver_held(&mut self) -> Result<BootstrapState, String> {
        let Some(held) = self.held.pop() else {
            return Err("held".into());
        };
        match held {
            Held::Grant(node, hello, grant, digest) => {
                let actions = self.boots[node].grant_opened(hello.id, grant, digest, 0);
                self.drive(node, hello, actions)
            }
            Held::Cleanup(node, hello, action) => {
                let actions = self.boots[node].cleanup_done(hello.id, action, true);
                self.drive(node, hello, actions)
            }
            Held::Fence(node, hello, action, epoch, session) => {
                self.stores[node].fence = self.stores[node].fence.max(epoch);
                self.history.push(IdentityObs::DurableFence {
                    node: node as u32,
                    uuid: self.stores[node].uuid,
                    epoch: self.stores[node].fence,
                });
                let actions = self.boots[node].fence_durable(hello.id, action, epoch, session);
                self.drive(node, hello, actions)
            }
            Held::Create(node, hello, action, chunk, role, operation, session) => {
                self.stores[node].chunks.entry(chunk).or_default();
                self.history.push(IdentityObs::DurableChunk {
                    node: node as u32,
                    uuid: self.stores[node].uuid,
                    chunk,
                    operation,
                });
                self.boots[node].set_held(self.stores[node].chunks.keys().copied().collect());
                let actions = self.boots[node]
                    .chunk_durable(hello.id, action, chunk, role, operation, session);
                self.drive(node, hello, actions)
            }
            Held::Metadata(node, hello, id, action, operation, rows) => {
                let durable = self.durable(node, &hello, &rows);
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
                let actions = self.boots[node].initial_completed(id, action, ok);
                self.drive(node, hello, actions)
            }
        }
    }

    pub fn crash(&mut self, node: usize) {
        self.held.retain(|held| match held {
            Held::Grant(n, _, _, _)
            | Held::Cleanup(n, _, _)
            | Held::Fence(n, _, _, _, _)
            | Held::Create(n, _, _, _, _, _, _)
            | Held::Metadata(n, _, _, _, _, _) => *n != node,
        });
        let store = &self.stores[node];
        self.boots[node] = Bootstrap::new(store.uuid, store.generation);
        #[cfg(test)]
        {
            self.boots[node].bugs = self.bugs.replica;
        }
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
        } else {
            self.history.push(IdentityObs::ProfileAccepted { profile });
        }
        refused
    }

    pub fn old_session(&self, node: usize) -> Option<SessionRef> {
        self.boots[node].session()
    }

    pub fn store_uuid(&self, node: usize) -> StoreId {
        self.stores[node].uuid
    }

    fn grant_row(&mut self, node: usize) -> Result<SessionAssignment, String> {
        self.next_attempt += 1;
        self.next_session += 1;
        let hello = self.hello(node, vec![0]);
        let record = self
            .meta
            .open_grant_for(VOL, &hello)
            .map_err(|e| e.to_string())?;
        Ok(record.rows[0])
    }
}

/// Runs every ordinary identity witness. Snapshot/root profiles refuse.
pub fn run_clean() -> Result<(), String> {
    witness_initial_durable(IdentityBugs::default())?;
    witness_consumed_never_reissued(IdentityBugs::default())?;
    witness_earned_ref_only(IdentityBugs::default())?;
    witness_bootstrap_authority(IdentityBugs::default())?;
    witness_fence_before_ready(IdentityBugs::default())?;
    witness_grant_before_create(IdentityBugs::default())?;
    witness_callbacks(IdentityBugs::default())?;
    witness_replacement_version(IdentityBugs::default())?;
    witness_unsupported_profiles(IdentityBugs::default())?;
    witness_delayed_callbacks(IdentityBugs::default())?;
    witness_late_callbacks(IdentityBugs::default())?;
    witness_growth(IdentityBugs::default())?;
    Ok(())
}

/// A volume that grew before its first attach, and twice between two attaches, serves: each
/// step's copies are earned under its own operation (docs/issues/70).
pub fn witness_growth(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    // More than one request's worth.
    m.grow(MAX_INITIAL_PER_REQUEST + 1)?;
    m.grow(2)?;
    m.earn_grown()?;
    check_identity(m.history())?;

    m.grow(1)?;
    // A step crosses this grant.
    m.delay_callbacks(true, false, false, false, false);
    m.bootstrap(0)?;
    m.grow(2)?;
    if m.deliver_held() != Err("gate".into()) {
        return Err("growth: a grant opened before a step finished after it".into());
    }
    m.delay_callbacks(false, false, false, false, false);
    m.meta.attach(VOL, 1)?;
    m.earn_grown()?;
    check_identity(m.history())?;

    // An earned copy is lost, and its MEMBER row comes beside an INITIAL one: it is not made anew.
    m.erase_chunk_same_uuid(0);
    m.crash(0);
    m.grow(1)?;
    m.meta.attach(VOL, 0)?;
    let state = m.bootstrap(0)?;
    check_identity(m.history())?;
    if state != BootstrapState::Cancelled {
        return Err(format!(
            "growth: a session without an earned copy: {state:?}"
        ));
    }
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
        m.delay_callbacks(false, false, true, true, false);
        let _ = m.bootstrap(0);
        m.crash(0);
        m.delay_callbacks(false, false, false, false, false);
        let _ = m.bootstrap(0);
        m.earn_all()?;
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_consumed_never_reissued(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs.clone());
    m.setup_rf(2, 1)?;
    m.earn_all()?;
    m.erase_chunk_same_uuid(1);
    m.crash(1);
    let SessionAssignment {
        role, operation, ..
    } = m.grant_row(1)?;
    m.history.push(IdentityObs::GrantChecked {
        node: 1,
        uuid: m.stores[1].uuid,
        epoch: m.meta.volume(VOL).expect("volume").epoch,
        first_epoch: 1,
        rows: vec![(0, role, operation)],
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
    let old = ReplicaRef::new(1, m.stores[1].uuid);
    let old_generation = m.stores[1].generation;
    m.lost_store(1)?;
    // A Hello that still names the lost store reaches the one that replaced it.
    m.next_attempt += 1;
    m.next_session += 1;
    let mut hello = m.hello(1, vec![0]);
    hello.expected.store = old.store;
    hello.generation = old_generation;
    let _ = m.bootstrap_with(1, hello)?;
    let _ = m.bootstrap(1);
    crate::sim::check::check_identity(m.history())
}

pub fn witness_bootstrap_authority(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(3, bugs);
    m.setup_rf(3, 1)?;
    m.earn_all()?;
    let before = m.history.len();
    let state = m.bootstrap(2)?;
    if state != BootstrapState::Ready && state != BootstrapState::ConfirmingInitial {
        return Err(format!("bootstrap_current_authority: {state:?}"));
    }
    let driven = &m.history[before..];
    if !driven
        .iter()
        .any(|obs| matches!(obs, IdentityObs::GrantChecked { node: 2, .. }))
        || !driven
            .iter()
            .any(|obs| matches!(obs, IdentityObs::DurableFence { node: 2, .. }))
    {
        return Err("bootstrap_current_authority: grant and fence were not driven".into());
    }
    m.meta.attach(VOL, 1).map_err(|e| e.to_string())?;
    m.next_attempt += 1;
    m.next_session += 1;
    let mut hello = m.hello(2, vec![0]);
    hello.token_epoch = hello.epoch.saturating_sub(1);
    hello.token_first_epoch = 0;
    let before = m.history.len();
    let actions = m.boots[2].hello_accepted(hello.clone());
    let _ = m.drive(2, hello, actions);
    if m.history[before..]
        .iter()
        .any(|obs| matches!(obs, IdentityObs::DurableFence { node: 2, .. }))
    {
        return Err("bootstrap_current_authority: old token fenced the replica".into());
    }
    m.lost_store(2)?;
    m.next_attempt += 1;
    m.next_session += 1;
    let mut mismatch = m.hello(2, vec![0]);
    mismatch.first_epoch = mismatch.first_epoch.saturating_add(1);
    mismatch.token_first_epoch = mismatch.first_epoch;
    let before = m.history.len();
    let actions = m.boots[2].hello_accepted(mismatch.clone());
    let _ = m.drive(2, mismatch, actions);
    if m.history[before..]
        .iter()
        .any(|obs| matches!(obs, IdentityObs::DurableFence { node: 2, .. }))
    {
        return Err("bootstrap_current_authority: first_epoch mismatch fenced".into());
    }
    crate::sim::check::check_identity(m.history())
}

pub fn witness_fence_before_ready(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.delay_callbacks(false, true, false, false, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, false, true, false, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, false, false, false, false);
    let _ = m.bootstrap(0);
    crate::sim::check::check_identity(m.history())
}

pub fn witness_grant_before_create(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(3, bugs);
    m.setup_rf(2, 1)?;
    m.meta
        .register_store(2, m.stores[2].uuid)
        .map_err(|e| e.to_string())?;
    m.earn_all()?;
    // Keep the member session, apply the move, then BeginResync on that old session.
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
    m.meta
        .begin_move(
            VOL,
            0,
            ReplicaRef::new(1, m.store_uuid(1)),
            ReplicaRef::new(2, m.store_uuid(2)),
            [5; 16],
        )
        .map_err(|e| e.to_string())?;
    let action = core.handle(&crate::msg::ToReplica {
        vol: VOL,
        epoch: session.epoch,
        session: session.session,
        req: 1,
        body: crate::msg::Request::<()>::BeginResync { chunk: 0 },
    });
    if !matches!(action, crate::replica::Action::Drop) {
        m.history.push(IdentityObs::DurableChunk {
            node: 0,
            uuid: m.store_uuid(0),
            chunk: 0,
            operation: [5; 16],
        });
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
    let row = m.meta.volume(VOL).expect("volume").chunks[0].row();
    let shrink = Change {
        chunk: 0,
        expected_ver: row.version,
        isr: row.isr.iter().copied().filter(|r| *r != old).collect(),
        replicas: None,
        operation: None,
    };
    let epoch = m.meta.volume(VOL).expect("volume").epoch;
    if !m.meta.change_isr(VOL, epoch, &[shrink]) {
        return Err("shrink".into());
    }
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

pub fn witness_unsupported_profiles(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    for profile in [Profile::Snapshot, Profile::Roots, Profile::LegacySnapshot] {
        let _ = m.refuse_profile(profile);
    }
    crate::sim::check::check_identity(m.history())
}

/// Each delayed callback arrives after a newer Hello, at a newer epoch, has replaced its attempt.
pub fn witness_late_callbacks(bugs: IdentityBugs) -> Result<(), String> {
    for kind in 0..5 {
        let mut m = Model::new(2, bugs.clone());
        m.setup_rf(2, 1)?;
        m.delay_callbacks(kind == 0, kind == 1, kind == 2, kind == 3, kind == 4);
        let _ = m.bootstrap(0)?;
        if m.held_len() != 1 {
            return Err(format!("late callback {kind} was not held"));
        }
        m.delay_callbacks(false, false, false, false, false);
        m.meta.attach(VOL, 0).map_err(|e| e.to_string())?;
        let _ = m.bootstrap(0)?;
        let newer = (m.boots[0].session(), m.boots[0].state());
        let _ = m.deliver_held()?;
        crate::sim::check::check_identity(m.history())?;
        if (m.boots[0].session(), m.boots[0].state()) != newer {
            return Err(format!("late callback {kind} changed the newer attempt"));
        }
        if m.bootstrap(0)? != BootstrapState::Ready {
            return Err(format!("no session after late callback {kind}"));
        }
        crate::sim::check::check_identity(m.history())?;
    }
    Ok(())
}

pub fn witness_delayed_callbacks(bugs: IdentityBugs) -> Result<(), String> {
    let mut m = Model::new(2, bugs);
    m.setup_rf(2, 1)?;
    m.delay_callbacks(true, false, false, false, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, true, false, false, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, false, true, false, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, false, false, true, false);
    let _ = m.bootstrap(0);
    m.crash(0);
    m.delay_callbacks(false, false, false, false, true);
    let state = m.bootstrap(0)?;
    if state != BootstrapState::ConfirmingInitial || m.held_len() == 0 {
        return Err("delayed metadata callback was not held".into());
    }
    if m.meta.volume(VOL).expect("volume").chunks[0]
        .initial_pending
        .is_empty()
    {
        return Err("delayed metadata callback earned before delivery".into());
    }
    m.crash(0);
    if m.held_len() != 0 {
        return Err("crash did not drop the held metadata callback".into());
    }
    m.delay_callbacks(false, false, false, false, false);
    let _ = m.bootstrap(0);
    crate::sim::check::check_identity(m.history())
}
