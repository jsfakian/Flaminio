//! The replica service: replication sessions served from the replica store.
//!
//! Every request goes through [`ReplicaCore`] (protocol spec §3, §6, §7), which decides; this
//! module carries out its decisions on the store:
//! - fences are made durable before the `Hello` reply;
//! - consecutive writes and copies, from all sessions, share one group commit;
//! - a read first commits the writes before it;
//! - with [`ReplicaService::start`], a commit's I/O can stay in flight while the caller does
//!   other work: the requests after its writes are answered with them, once durable.
//!
//! A store failure on a request closes its session: the target then treats this replica as
//! failed, which the protocol already handles.

use std::collections::{BTreeMap, BTreeSet};

use flaminio_format::Uuid;
use flaminio_metaclient::pb;
use flaminio_net::BLOCK;
use flaminio_net::frame::Frame;
use flaminio_net::session::{Accepted, AcceptedIdentity};
use flaminio_repl::extent::Extent;
use flaminio_repl::msg::{
    HelloIdentity, ReplicaGrantProof, Request, Response, SessionAssignment, ToReplica,
};
use flaminio_repl::release::{Here, Listed, may_delete};
use flaminio_repl::replica::{
    Action, Bootstrap, BootstrapAction, BootstrapState, ChunkError, GrantPage, ReplicaCore,
    UNCERTAINTY_BUDGET,
};
use flaminio_repl::types::{
    Block, BootstrapId, Profile, ReplicaRef as CoreRef, Role, SessionRef as CoreSession, StoreId,
    VolumeId,
};
use flaminio_store::{BlockDevice, ChunkKey, ReadReq, Started, Store, StoreError, WriteReq};

use crate::volume_uuid;

/// The session a request arrived on, as established by its identity `Hello`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SessionRef {
    pub vol: VolumeId,
    pub store: StoreId,
    pub store_generation: u64,
    pub first_epoch: u64,
    pub legacy_incarnation: [u8; 16],
    pub epoch: u64,
    pub session: u64,
    pub bootstrap: BootstrapId,
}

impl SessionRef {
    fn from_core(vol: VolumeId, session: CoreSession) -> Self {
        Self {
            vol,
            store: session.store,
            store_generation: session.store_generation,
            first_epoch: session.first_epoch,
            legacy_incarnation: session.legacy_incarnation,
            epoch: session.epoch,
            session: session.session,
            bootstrap: session.bootstrap,
        }
    }

    fn core(self) -> CoreSession {
        CoreSession {
            store: self.store,
            store_generation: self.store_generation,
            first_epoch: self.first_epoch,
            legacy_incarnation: self.legacy_incarnation,
            epoch: self.epoch,
            session: self.session,
            bootstrap: self.bootstrap,
        }
    }
}

/// One in-flight identity Hello. Remote and synthetic local adapters share this state.
pub struct HelloAttempt {
    pub boot: Bootstrap,
    pub volume: String,
    pub uuid: Uuid,
    pub vol: VolumeId,
    pub req: u64,
    pub size: u64,
    pub chunk_size: u64,
    pub hello: HelloIdentity,
    pub token: Vec<u8>,
    pub peer_node: String,
    pub receiver_node: String,
}

/// A volume's geometry in the metadata that a grant's proof is of. 0: not stated, by an older
/// service.
#[derive(Debug, Clone, Copy, Default)]
pub struct Committed {
    pub size: u64,
    pub chunk_size: u64,
}

/// The outcome of [`ReplicaService::admit_read`].
#[derive(Debug)]
pub enum Admit {
    /// Read `len` bytes at `offset` of chunk `key`, with the session's `epoch`.
    Read {
        key: ChunkKey,
        offset: u64,
        len: usize,
        epoch: u64,
    },
    /// Do not read: answer with this.
    Reply(Reply),
}

/// What to do with a request's connection.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Reply {
    /// Send this frame.
    Send(Frame),
    /// Send nothing: the request belongs to a session that is no longer current.
    Nothing,
    /// Send `Refused` with the reason, then close the connection.
    Close(String),
    /// Answer `NotHeld` if the chunk's record does not name this store, else nothing: the engine
    /// reads the record. Nothing is sent for the reply itself.
    Lookup(Lookup),
}

/// A request for a chunk that its session names and that is not held here.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Lookup {
    pub session: SessionRef,
    pub req: u64,
    pub chunk: u32,
}

/// A chunk's copy on this node.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct ChunkCopy {
    pub volume: Uuid,
    pub index: u64,
    pub fence: u64,
}

#[derive(Debug)]
struct Vol {
    id: VolumeId,
    /// That of the latest Ready session here, or the largest that a chunk recorded.
    size: u64,
    chunk_size: u64,
    chunks: BTreeSet<u32>,
    /// [`ReplicaService::sessions_started`] at its latest session start.
    last_session: u64,
}

/// Replication sessions on one replica store.
pub struct ReplicaService<D: BlockDevice> {
    store: Store<D>,
    /// One-shot fault at the real deletion/store boundary; absent from production builds.
    #[cfg(test)]
    pub(crate) delete_fault: Option<flaminio_store::StoreError>,
    core: ReplicaCore,
    vols: BTreeMap<Uuid, Vol>,
    /// Unsupported held inventories retain their durable chunks/fences, but open no session.
    unsupported: BTreeMap<Uuid, &'static str>,
    next_id: VolumeId,
    store_id: StoreId,
    store_generation: u64,
    attempts: BTreeMap<BootstrapId, HelloAttempt>,
    next_hello: u64,
    sessions: u64,
    last_create_error: Option<String>,
    /// The group commits in flight, oldest first (several with pipelined commits). A group
    /// whose requests were all answered without a commit waits here too, for its turn.
    flying: std::collections::VecDeque<Flying>,
    /// The next group, staged behind them (see [`ReplicaService::stage`]).
    staged: Option<Flying>,
    /// When true, [`Self::poll`] does not move the staged group into flight: the engine grows
    /// it and starts it with [`Self::launch`] (see [`Store::set_hold_staged`]).
    hold_staged: bool,
}

/// A durably fenced volume's remaining deletion work. Only a successful batch advances it.
pub struct Deletion {
    keys: Vec<ChunkKey>,
    deleted: usize,
}

/// What [`ReplicaService::start`] did with a batch of requests.
#[derive(Debug)]
pub struct Progress {
    /// Replies to the first `replies.len()` requests.
    pub replies: Vec<Reply>,
    /// How many requests were handled. Those after `replies` wait for the commit in flight,
    /// and [`ReplicaService::poll`] answers them; those after `handled` were not looked at,
    /// and go to `start` again once it has.
    pub handled: usize,
}

impl Progress {
    /// True if a commit is in flight: some handled requests are not answered yet.
    pub fn in_flight(&self) -> bool {
        self.replies.len() < self.handled
    }
}

/// A commit in flight, and the requests it holds back.
struct Flying {
    /// Replies to the held requests (the first one is the commit's first write), the writes'
    /// to be filled in.
    replies: Vec<Option<Reply>>,
    /// For each store request of the commit: its held request (an index into `replies`), and
    /// that request's id.
    writes: Vec<(usize, u64)>,
}

/// A write to commit: the store request's parts, with the index of the request it answers.
struct PendingWrite {
    item: usize,
    key: ChunkKey,
    offset: u64,
    /// Byte range of the request frame's payload.
    range: std::ops::Range<usize>,
    seq: u64,
    epoch: u64,
}

impl<D: BlockDevice> ReplicaService<D> {
    /// Starts on an open store. The chunks found on it are known to the core, fenced at their
    /// recorded epochs and wholly uncertain, as after any restart.
    pub fn new(store: Store<D>) -> Self {
        Self::with_budget(store, UNCERTAINTY_BUDGET)
    }

    pub(crate) fn with_budget(store: Store<D>, budget: u32) -> Self {
        let store_id = store.superblock().disk_uuid.0;
        let mut s = Self {
            store,
            #[cfg(test)]
            delete_fault: None,
            core: ReplicaCore::with_budget(budget),
            vols: BTreeMap::new(),
            unsupported: BTreeMap::new(),
            next_id: 1,
            store_id,
            store_generation: 0,
            attempts: BTreeMap::new(),
            sessions: 0,
            next_hello: 1,
            last_create_error: None,
            flying: std::collections::VecDeque::new(),
            staged: None,
            hold_staged: false,
        };
        let mut grouped: BTreeMap<Uuid, Vec<_>> = BTreeMap::new();
        for chunk in s.store.chunks() {
            grouped.entry(chunk.key.volume).or_default().push(chunk);
        }
        for (uuid, chunks) in grouped {
            let Some(shape) = chunks.first() else {
                continue;
            };
            let inventory = (|| {
                if chunks.len() > budget as usize {
                    return Err("too many chunks");
                }
                if chunks.iter().any(|c| c.chunk_size != shape.chunk_size) {
                    return Err("inconsistent stored volume geometry");
                }
                // Each chunk recorded the volume's size when it was created: the largest is the
                // latest, but every one must be a size that a volume can have.
                let mut size = 0;
                for c in &chunks {
                    let own = flaminio_repl::geometry::validate_scalar(c.volume_size, c.chunk_size)
                        .map_err(|e| e.0)?;
                    if c.key.index >= u64::from(own.chunks) {
                        return Err("chunk index outside stored volume");
                    }
                    size = size.max(c.volume_size);
                }
                let geometry = flaminio_repl::geometry::validate_scalar(size, shape.chunk_size)
                    .map_err(|e| e.0)?;
                Ok((size, geometry))
            })();
            let (size, geometry) = match inventory {
                Ok(inventory) => inventory,
                Err(reason) => {
                    eprintln!("flaminio-node: volume {uuid:?} unsupported on this node: {reason}");
                    s.unsupported.insert(uuid, reason);
                    continue;
                }
            };
            let id = s.vol_id(uuid, size, shape.chunk_size);
            for c in chunks {
                let index = c.key.index as u32; // The complete inventory was checked above.
                let blocks = geometry.blocks_per_chunk;
                if let Err(error) = s.core.recover_chunk(id, c.fenced_epoch, index, blocks) {
                    let reason = match error {
                        ChunkError::Exists => "duplicate chunk index",
                        ChunkError::TooManyChunks => "too many chunks",
                    };
                    eprintln!("flaminio-node: volume {uuid:?} unsupported on this node: {reason}");
                    s.unsupported.insert(uuid, reason);
                    s.core.remove_volume(id);
                    s.vols.remove(&uuid);
                    break;
                }
                s.vols
                    .get_mut(&uuid)
                    .expect("registered volume")
                    .chunks
                    .insert(index);
            }
        }
        s
    }

    pub fn store(&self) -> &Store<D> {
        &self.store
    }

    /// For the scrub pass, which has no session.
    pub(crate) fn store_mut(&mut self) -> &mut Store<D> {
        &mut self.store
    }

    /// Opened superblock UUID. Zero is never a valid store identity.
    pub fn store_id(&self) -> StoreId {
        self.store_id
    }

    /// Canonical lowercase UUID of the opened store.
    pub fn store_uuid(&self) -> String {
        Uuid(self.store_id).to_string()
    }

    pub fn store_generation(&self) -> u64 {
        self.store_generation
    }

    /// Service-owned lifetime learned after registration. Zero refuses new Hellos.
    pub fn set_store_generation(&mut self, generation: u64) {
        self.store_generation = generation;
    }

    /// Revoke sessions without dropping in-flight commits, pins, fences or data.
    pub fn invalidate_clock(&mut self) {
        self.core.invalidate_clock();
    }

    pub fn into_store(self) -> Store<D> {
        self.store
    }

    fn vol_id(&mut self, uuid: Uuid, size: u64, chunk_size: u64) -> VolumeId {
        if let Some(v) = self.vols.get(&uuid) {
            return v.id;
        }
        let id = self.next_id;
        self.next_id += 1;
        self.vols.insert(
            uuid,
            Vol {
                id,
                size,
                chunk_size,
                chunks: BTreeSet::new(),
                last_session: 0,
            },
        );
        id
    }

    /// Starts identity bootstrap for an accepted remote Hello. No store mutation happens
    /// until a complete current grant authorizes cleanup, fence and create.
    pub fn begin_remote_hello(
        &mut self,
        accepted: &AcceptedIdentity,
        id: BootstrapId,
        local: u32,
        peer: u32,
    ) -> Result<Vec<BootstrapAction>, String> {
        self.begin_hello(
            id,
            accepted.req,
            accepted.epoch,
            accepted.session,
            accepted.first_epoch,
            accepted.profile,
            accepted.claims.legacy_incarnation,
            &accepted.volume,
            accepted.size,
            accepted.chunk_size,
            &accepted.chunks,
            accepted.store,
            accepted.store_generation,
            accepted.claims.epoch,
            accepted.claims.first_epoch,
            &accepted.peer_node,
            &accepted.receiver_node,
            NodeIds { local, peer },
            &accepted.token,
        )
    }

    /// Starts the same bootstrap for a synthetic local Hello.
    #[allow(clippy::too_many_arguments)]
    pub fn begin_local_hello(
        &mut self,
        id: BootstrapId,
        req: u64,
        epoch: u64,
        session: u64,
        first_epoch: u64,
        volume: &str,
        size: u64,
        chunk_size: u64,
        chunks: &[u32],
        token_epoch: u64,
        token_first_epoch: u64,
        legacy_incarnation: [u8; 16],
        local_node: &str,
        token: &[u8],
    ) -> Result<Vec<BootstrapAction>, String> {
        let profile = if first_epoch == 0 {
            Profile::LegacyOrdinary
        } else {
            Profile::Ordinary
        };
        self.begin_hello(
            id,
            req,
            epoch,
            session,
            first_epoch,
            profile,
            legacy_incarnation,
            volume,
            size,
            chunk_size,
            chunks,
            self.store_id,
            self.store_generation,
            token_epoch,
            token_first_epoch,
            local_node,
            local_node,
            NodeIds { local: 0, peer: 0 },
            token,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn begin_hello(
        &mut self,
        id: BootstrapId,
        req: u64,
        epoch: u64,
        session: u64,
        first_epoch: u64,
        profile: Profile,
        legacy_incarnation: [u8; 16],
        volume: &str,
        size: u64,
        chunk_size: u64,
        chunks: &[u32],
        expected_store: StoreId,
        expected_generation: u64,
        token_epoch: u64,
        token_first_epoch: u64,
        peer_node: &str,
        receiver_node: &str,
        nodes: NodeIds,
        token: &[u8],
    ) -> Result<Vec<BootstrapAction>, String> {
        if !profile.supported() {
            return Err("unsupported identity profile".into());
        }
        if self.store_id == [0; 16] || self.store_generation == 0 {
            return Err("opened store identity is not registered".into());
        }
        let geometry = flaminio_repl::geometry::validate_scalar(size, chunk_size)
            .map_err(|e| format!("unsupported volume geometry: {e}"))?;
        if chunks.len() > geometry.chunks as usize
            || chunks.iter().any(|&c| c >= geometry.chunks)
            || chunks.windows(2).any(|pair| pair[0] >= pair[1])
        {
            return Err("placed chunks must be unique and within the volume".into());
        }
        let uuid = volume_uuid(volume);
        if flaminio_repl::replica::permanently_fenced(self.volume_fence(volume)) {
            return Err("epoch: volume is permanently fenced for deletion".into());
        }
        if let Some(reason) = self.unsupported.get(&uuid) {
            return Err(format!("volume unsupported on this node: {reason}"));
        }
        if let Some(v) = self.other_geometry(uuid, first_epoch, epoch, size, chunk_size) {
            return Err(format!(
                "volume exists here with {} bytes in {}-byte chunks",
                v.size, v.chunk_size
            ));
        }
        let vol = self.vol_id(uuid, size, chunk_size);
        self.sessions += 1;
        if let Some(v) = self.vols.get_mut(&uuid) {
            v.last_session = self.sessions;
        }
        let hello = HelloIdentity {
            id,
            peer: CoreRef::new(nodes.peer, self.store_id),
            expected: CoreRef::new(nodes.local, expected_store),
            generation: expected_generation,
            first_epoch,
            epoch,
            session,
            profile,
            legacy_incarnation,
            chunks: chunks.to_vec(),
            token_epoch,
            token_first_epoch,
        };
        let mut boot = Bootstrap::new(self.store_id, self.store_generation);
        boot.set_held(self.held_chunks(uuid));
        boot.set_durable_fence(self.volume_fence(volume).max(self.core.fenced(vol)));
        let actions = boot.hello_accepted(hello.clone());
        self.attempts.insert(
            id,
            HelloAttempt {
                boot,
                volume: volume.to_string(),
                uuid,
                vol,
                req,
                size,
                chunk_size,
                hello,
                token: token.to_vec(),
                peer_node: peer_node.to_string(),
                receiver_node: receiver_node.to_string(),
            },
        );
        Ok(self.drive_store(id, actions))
    }

    /// The volume, if chunks of it are here in a geometry that the Hello's cannot follow. Only
    /// they bind it: the token says nothing of it, and the grant may not state it. A volume
    /// grows and never shrinks, so a smaller size is an older target's: below the fence, its answer is
    /// `Stale`.
    fn other_geometry(
        &self,
        uuid: Uuid,
        first_epoch: u64,
        epoch: u64,
        size: u64,
        chunk_size: u64,
    ) -> Option<&Vol> {
        self.vols.get(&uuid).filter(|v| {
            let fence = self.core.fenced(v.id);
            !v.chunks.is_empty()
                && (first_epoch == 0 || fence >= first_epoch)
                && (v.chunk_size != chunk_size || (size < v.size && epoch >= fence))
        })
    }

    /// The Hello that creates a volume's first chunk here gives it its geometry.
    fn set_geometry(&mut self, uuid: Uuid, size: u64, chunk_size: u64) {
        if let Some(v) = self.vols.get_mut(&uuid).filter(|v| v.chunks.is_empty()) {
            (v.size, v.chunk_size) = (size, chunk_size);
        }
    }

    /// Applies metadata grant answers and returns the next bootstrap actions.
    pub fn grant_opened(
        &mut self,
        id: BootstrapId,
        grant: [u8; 32],
        digest: [u8; 32],
        cursor: u32,
    ) -> Vec<BootstrapAction> {
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        let actions = attempt.boot.grant_opened(id, grant, digest, cursor);
        self.drive_store(id, actions)
    }

    pub fn grant_page(&mut self, id: BootstrapId, page: GrantPage) -> Vec<BootstrapAction> {
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        let actions = attempt.boot.grant_page(id, page);
        self.drive_store(id, actions)
    }

    pub fn grant_finished(
        &mut self,
        id: BootstrapId,
        proof: ReplicaGrantProof,
        committed: Committed,
    ) -> Vec<BootstrapAction> {
        let Some(a) = self.attempts.get(&id) else {
            return Vec::new();
        };
        let (first, epoch) = (a.hello.first_epoch, a.hello.epoch);
        let (size, chunk_size) = (a.size, a.chunk_size);
        // A volume with no chunk here has its fence in memory only.
        let fence = (self.volume_fence(&a.volume)).max(self.core.fenced(a.vol));
        // Another Hello may have created chunks since this one began.
        let other = self.other_geometry(a.uuid, first, epoch, size, chunk_size);
        if other.is_some() {
            return self.refuse_attempt(id, "geometry");
        }
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        // This decides only: nothing is cleaned up or fenced before `drive_store`.
        let actions = attempt.boot.grant_finished(id, proof, fence);
        let authorized = matches!(
            attempt.boot.state(),
            BootstrapState::Cleaning | BootstrapState::Fencing
        );
        // The Hello's geometry is the target's own word: a false one would bind every later Hello.
        let false_size = committed.size != 0 && size > committed.size;
        let false_chunk = committed.chunk_size != 0 && chunk_size != committed.chunk_size;
        if authorized && (false_size || false_chunk) {
            return self.refuse_attempt(id, "size");
        }
        if authorized && !self.has_room(id) {
            return self.refuse_attempt(id, "slots");
        }
        self.drive_store(id, actions)
    }

    /// True if the chunks that the attempt's grant creates fit here, once its cleanup has freed
    /// the slots of an earlier volume's copies.
    fn has_room(&self, id: BootstrapId) -> bool {
        let Some(a) = self.attempts.get(&id) else {
            return false;
        };
        let kept = held_after_cleanup(&self.store, a.uuid, a.hello.first_epoch);
        let freed = held_after_cleanup(&self.store, a.uuid, 0).len() - kept.len();
        let rows = a.boot.allowed().iter();
        let created = rows
            .filter(|row| row.role.creates_empty() && !kept.contains(&row.chunk))
            .count();
        let used = self.store.stats().chunks - freed;
        created == 0
            || (used + created) as u64 <= self.store.superblock().layout.chunk_slots
                && kept.len() + created <= self.core.budget() as usize
    }

    fn refuse_attempt(&mut self, id: BootstrapId, reason: &'static str) -> Vec<BootstrapAction> {
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        let mut actions = attempt.boot.cancel(id, reason);
        actions.push(BootstrapAction::Refused { id, reason });
        actions
    }

    pub fn initial_completed(
        &mut self,
        id: BootstrapId,
        action: u64,
        ok: bool,
    ) -> Vec<BootstrapAction> {
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        let actions = attempt.boot.initial_completed(id, action, ok);
        self.drive_store(id, actions)
    }

    pub fn cancel_hello(&mut self, id: BootstrapId, reason: &'static str) -> Vec<BootstrapAction> {
        let Some(attempt) = self.attempts.get_mut(&id) else {
            return Vec::new();
        };
        let actions = attempt.boot.cancel(id, reason);
        self.attempts.remove(&id);
        actions
    }

    pub fn hello_attempt(&self, id: BootstrapId) -> Option<&HelloAttempt> {
        self.attempts.get(&id)
    }

    /// Uninstalls a Ready session that admission refused after the core installed it.
    pub fn drop_session(&mut self, session: SessionRef) {
        if self.core.session_identity(session.vol) == Some(session.core()) {
            self.core.drop_session(session.vol);
        }
    }

    pub fn take_ready(
        &mut self,
        id: BootstrapId,
    ) -> Option<(SessionRef, Frame, Vec<SessionAssignment>)> {
        let attempt = self.attempts.get(&id)?;
        if attempt.boot.state() != BootstrapState::Ready {
            return None;
        }
        let session = attempt.boot.session()?;
        let allowed = attempt.boot.allowed().to_vec();
        let vol = attempt.vol;
        let req = attempt.req;
        let sref = SessionRef::from_core(vol, session);
        let frame = Frame::FencedIdentity {
            req,
            actual_device_uuid: session.store,
            actual_store_generation: session.store_generation,
            epoch: session.epoch,
            session: session.session,
            uncertain: self.core.report(vol),
        };
        self.attempts.remove(&id);
        Some((sref, frame, allowed))
    }

    /// Carry out store actions emitted by Bootstrap. Metadata actions stay with the engine.
    fn drive_store(
        &mut self,
        _id: BootstrapId,
        mut actions: Vec<BootstrapAction>,
    ) -> Vec<BootstrapAction> {
        let mut pending = Vec::new();
        while let Some(action) = actions.pop() {
            match action {
                BootstrapAction::DeleteEarlierIncarnation {
                    id,
                    action,
                    first_epoch,
                    ..
                } => match self.cleanup_earlier(id, first_epoch) {
                    Ok(()) => {
                        if let Some(attempt) = self.attempts.get_mut(&id) {
                            actions.extend(attempt.boot.cleanup_done(id, action, true));
                        }
                    }
                    Err(why) => {
                        self.last_create_error = Some(why);
                        if let Some(attempt) = self.attempts.get_mut(&id) {
                            actions.extend(attempt.boot.cleanup_done(id, action, false));
                        }
                    }
                },
                BootstrapAction::PersistFence {
                    id,
                    session,
                    action,
                    epoch,
                    ..
                } => {
                    let ok = self.persist_fence(id, epoch);
                    if ok {
                        if let Some(attempt) = self.attempts.get_mut(&id) {
                            actions.extend(attempt.boot.fence_durable(id, action, epoch, session));
                        }
                    } else if let Some(attempt) = self.attempts.get_mut(&id) {
                        actions.extend(attempt.boot.cancel(id, "fence"));
                        pending.push(BootstrapAction::Refused {
                            id,
                            reason: "fence",
                        });
                    }
                }
                BootstrapAction::CreateAuthorizedChunk {
                    id,
                    session,
                    action,
                    chunk,
                    role,
                    operation,
                } => match self.create_authorized(id, chunk, session.epoch) {
                    Ok(()) => {
                        if let Some(attempt) = self.attempts.get_mut(&id) {
                            actions.extend(
                                attempt
                                    .boot
                                    .chunk_durable(id, action, chunk, role, operation, session),
                            );
                        }
                    }
                    Err(why) => {
                        self.last_create_error = Some(why);
                        if let Some(attempt) = self.attempts.get_mut(&id) {
                            actions.extend(attempt.boot.cancel(id, "create"));
                        }
                        pending.push(BootstrapAction::Refused {
                            id,
                            reason: "create",
                        });
                    }
                },
                BootstrapAction::FencedIdentity {
                    id,
                    session,
                    allowed,
                } => {
                    if let Some(attempt) = self.attempts.get(&id) {
                        let vol = attempt.vol;
                        if self.core.session_identity(vol).is_some_and(|s| {
                            (s.epoch, s.session) > (session.epoch, session.session)
                        }) {
                            // A newer Hello of the same target finished first.
                            pending.push(BootstrapAction::Refused {
                                id,
                                reason: "superseded",
                            });
                            continue;
                        }
                        // The fence and every copy are durable: the volume has this size here now.
                        if let Some(v) = self.vols.get_mut(&attempt.uuid) {
                            (v.size, v.chunk_size) = (attempt.size, attempt.chunk_size);
                        }
                        self.core.raise_fence(vol, session.epoch);
                        let blocks = (attempt.chunk_size / BLOCK as u64) as Block;
                        self.core.set_chunk_blocks(vol, blocks);
                        let map = allowed.iter().map(|row| (row.chunk, *row)).collect();
                        self.core.install_session(vol, session, map);
                    }
                    pending.push(BootstrapAction::FencedIdentity {
                        id,
                        session,
                        allowed,
                    });
                }
                other => pending.push(other),
            }
        }
        pending
    }

    fn cleanup_earlier(&mut self, id: BootstrapId, first_epoch: u64) -> Result<(), String> {
        let Some(attempt) = self.attempts.get(&id) else {
            return Err("attempt".into());
        };
        let uuid = attempt.uuid;
        if first_epoch == 0 {
            return Ok(());
        }
        self.store
            .delete_volume(uuid, Some(first_epoch))
            .map_err(|e| e.to_string())?;
        if let Some(v) = self.vols.get(&uuid)
            && self.core.fenced(v.id) < first_epoch
        {
            let vol = v.id;
            self.core.remove_volume(vol);
            // The Hello's session needs the volume, though it may create no chunk of it.
            let volume = Vol {
                id: vol,
                size: attempt.size,
                chunk_size: attempt.chunk_size,
                chunks: BTreeSet::new(),
                last_session: self.sessions,
            };
            self.vols.insert(uuid, volume);
        }
        if let Some(attempt) = self.attempts.get_mut(&id) {
            attempt
                .boot
                .set_held(held_of(&self.store, uuid, &self.vols));
        }
        Ok(())
    }

    fn persist_fence(&mut self, id: BootstrapId, epoch: u64) -> bool {
        let Some(attempt) = self.attempts.get(&id) else {
            return false;
        };
        let uuid = attempt.uuid;
        let vol = attempt.vol;
        if self.store.fence(uuid, epoch).is_err() {
            return false;
        }
        self.core.raise_fence(vol, epoch);
        if let Some(attempt) = self.attempts.get_mut(&id) {
            attempt.boot.set_durable_fence(epoch);
        }
        true
    }

    fn create_authorized(&mut self, id: BootstrapId, chunk: u32, epoch: u64) -> Result<(), String> {
        let Some(attempt) = self.attempts.get(&id) else {
            return Err("attempt".into());
        };
        let uuid = attempt.uuid;
        let vol = attempt.vol;
        let size = attempt.size;
        let chunk_size = attempt.chunk_size;
        self.core
            .can_add_chunk(vol, chunk)
            .map_err(|error| match error {
                ChunkError::TooManyChunks => format!(
                    "volume would hold more than {} chunks on this node",
                    self.core.budget()
                ),
                ChunkError::Exists => "chunk already exists in replica core".into(),
            })?;
        let key = ChunkKey {
            volume: uuid,
            index: u64::from(chunk),
        };
        self.store
            .create_chunk(key, chunk_size, size, epoch)
            .map_err(|e| e.to_string())?;
        let blocks = (chunk_size / BLOCK as u64) as Block;
        self.core
            .add_chunk(vol, chunk, blocks)
            .map_err(|error| format!("add chunk to replica core: {error:?}"))?;
        self.set_geometry(uuid, size, chunk_size);
        self.vols
            .entry(uuid)
            .or_insert(Vol {
                id: vol,
                size,
                chunk_size,
                chunks: BTreeSet::new(),
                last_session: 0,
            })
            .chunks
            .insert(chunk);
        if let Some(attempt) = self.attempts.get_mut(&id) {
            attempt
                .boot
                .set_held(held_of(&self.store, uuid, &self.vols));
        }
        Ok(())
    }

    fn held_chunks(&self, uuid: Uuid) -> BTreeSet<u32> {
        held_of(&self.store, uuid, &self.vols)
    }

    /// Completes INITIAL rows after durable create and fence. Evidence is the adapter attestation.
    pub fn initial_request(
        &self,
        id: BootstrapId,
        grant: [u8; 32],
        operation: [u8; 16],
        rows: &[(u32, u64)],
    ) -> Option<pb::CompleteInitialReplicasRequest> {
        let attempt = self.attempts.get(&id)?;
        let session = attempt.boot.session()?;
        let fence = self.volume_fence(&attempt.volume);
        Some(pb::CompleteInitialReplicasRequest {
            volume: attempt.volume.clone(),
            first_epoch: session.first_epoch,
            epoch: session.epoch,
            r#ref: Some(pb::ReplicaRef {
                node: attempt.receiver_node.clone(),
                device_uuid: Uuid(self.store_id).to_string(),
            }),
            store_generation: session.store_generation,
            grant: grant.to_vec(),
            initial_operation: operation.to_vec(),
            rows: rows
                .iter()
                .map(|&(chunk, version)| pb::InitialCompletion {
                    chunk,
                    expected_version: version,
                    durable_evidence: initial_evidence(
                        self.store_id,
                        session.first_epoch,
                        session.epoch,
                        session.store_generation,
                        operation,
                        chunk,
                        fence,
                    )
                    .to_vec(),
                })
                .collect(),
        })
    }

    /// Synchronous identity Hello for existing tests. Production sessions use metadata grants.
    pub fn hello(&mut self, a: &Accepted) -> Result<(SessionRef, Frame), String> {
        if self.store_generation == 0 {
            self.store_generation = 1;
        }
        let first = a.claims.first_epoch;
        let fence = self.volume_fence(&a.claims.volume);
        if fence > a.epoch && !flaminio_repl::replica::permanently_fenced(fence) {
            let uuid = volume_uuid(&a.claims.volume);
            let vol = self.vol_id(uuid, a.size, a.chunk_size);
            return Ok((
                SessionRef {
                    vol,
                    store: self.store_id,
                    store_generation: self.store_generation,
                    first_epoch: first,
                    legacy_incarnation: a.claims.legacy_incarnation,
                    epoch: a.epoch,
                    session: a.session,
                    bootstrap: BootstrapId {
                        process_generation: 1,
                        connection_id: 1,
                        attempt: 0,
                    },
                },
                Frame::Stale {
                    req: a.req,
                    fenced: fence,
                },
            ));
        }
        let attempt = self.next_hello;
        self.next_hello = self.next_hello.saturating_add(1);
        let id = BootstrapId {
            process_generation: 1,
            connection_id: 1,
            attempt,
        };
        let chunks = a.chunks.clone();
        let uuid = volume_uuid(&a.claims.volume);
        let keys: Vec<_> = chunks
            .iter()
            .map(|&index| ChunkKey {
                volume: uuid,
                index: u64::from(index),
            })
            .collect();
        self.store
            .preflight_chunks(&keys, a.chunk_size)
            .map_err(|e| e.to_string())?;
        let actions = self.begin_local_hello(
            id,
            a.req,
            a.epoch,
            a.session,
            first,
            &a.claims.volume,
            a.size,
            a.chunk_size,
            &chunks,
            a.epoch,
            first,
            a.claims.legacy_incarnation,
            &a.peer_node,
            &[],
        )?;
        self.finish_test_hello(id, actions, &chunks)
    }

    fn finish_test_hello(
        &mut self,
        id: BootstrapId,
        mut actions: Vec<BootstrapAction>,
        chunks: &[u32],
    ) -> Result<(SessionRef, Frame), String> {
        let mut grant = [0u8; 32];
        grant[0] = 1;
        let digest = [2u8; 32];
        loop {
            if actions
                .iter()
                .any(|a| matches!(a, BootstrapAction::FencedIdentity { .. }))
            {
                let (sref, frame, _) = self.take_ready(id).ok_or("ready")?;
                return Ok((sref, fenced_as_legacy(frame)));
            }
            if let Some(BootstrapAction::Refused { reason, .. }) = actions
                .iter()
                .find(|a| matches!(a, BootstrapAction::Refused { .. }))
            {
                if *reason == "initial_complete_reopen" {
                    let attempt = self.hello_attempt(id).ok_or("attempt")?;
                    let hello = attempt.hello.clone();
                    let req = attempt.req;
                    let size = attempt.size;
                    let chunk_size = attempt.chunk_size;
                    let volume = attempt.volume.clone();
                    let peer = attempt.peer_node.clone();
                    self.attempts.remove(&id);
                    if flaminio_repl::replica::permanently_fenced(self.volume_fence(&volume)) {
                        return self.install_test_member(&volume, req, &hello, chunks);
                    }
                    let attempt_n = self.next_hello;
                    self.next_hello = self.next_hello.saturating_add(1);
                    let next = BootstrapId {
                        process_generation: 1,
                        connection_id: 1,
                        attempt: attempt_n,
                    };
                    let actions = self.begin_local_hello(
                        next,
                        req,
                        hello.epoch,
                        hello.session,
                        hello.first_epoch,
                        &volume,
                        size,
                        chunk_size,
                        chunks,
                        hello.epoch,
                        hello.first_epoch,
                        hello.legacy_incarnation,
                        &peer,
                        &[],
                    )?;
                    return self.finish_test_hello(next, actions, chunks);
                }
                if (*reason == "create" || *reason == "cleanup")
                    && let Some(why) = self.last_create_error.take()
                {
                    return Err(why);
                }
                if *reason == "stale" {
                    let attempt = self.hello_attempt(id).ok_or("attempt")?;
                    return Ok((
                        SessionRef::from_core(
                            attempt.vol,
                            attempt.boot.session().unwrap_or(CoreSession {
                                store: self.store_id,
                                store_generation: self.store_generation,
                                first_epoch: attempt.hello.first_epoch,
                                legacy_incarnation: attempt.hello.legacy_incarnation,
                                epoch: attempt.hello.epoch,
                                session: attempt.hello.session,
                                bootstrap: id,
                            }),
                        ),
                        Frame::Stale {
                            req: attempt.req,
                            fenced: self.volume_fence(&attempt.volume),
                        },
                    ));
                }
                return Err((*reason).into());
            }
            let Some(action) = actions.pop() else {
                return Err("bootstrap stalled".into());
            };
            match action {
                BootstrapAction::OpenGrant { id, .. } => {
                    actions.extend(self.grant_opened(id, grant, digest, 0));
                }
                BootstrapAction::ReadGrantPage { id, grant, cursor } => {
                    let attempt = self.hello_attempt(id).ok_or("attempt")?;
                    let uuid = attempt.uuid;
                    let expected = attempt.hello.expected;
                    let first = attempt.hello.first_epoch;
                    let held = held_after_cleanup(&self.store, uuid, first);
                    let rows = test_rows(chunks, expected, &held);
                    actions.extend(self.grant_page(
                        id,
                        GrantPage {
                            grant,
                            cursor,
                            rows,
                            next: chunks.len() as u32,
                            complete: true,
                            digest,
                        },
                    ));
                }
                BootstrapAction::FinishGrant { id, grant, digest } => {
                    let attempt = self.hello_attempt(id).ok_or("attempt")?;
                    let uuid = attempt.uuid;
                    let first = attempt.hello.first_epoch;
                    let held = held_after_cleanup(&self.store, uuid, first);
                    let missing = chunks.iter().filter(|c| !held.contains(c)).count();
                    if missing > (self.core.budget() as usize).saturating_sub(held.len()) {
                        if first > 0 {
                            let _ = self.store.delete_volume(uuid, Some(first));
                            if let Some(v) = self.vols.get(&uuid)
                                && self.core.fenced(v.id) < first
                            {
                                let vol = v.id;
                                self.vols.remove(&uuid);
                                self.core.remove_volume(vol);
                            }
                        }
                        return Err(format!(
                            "volume would hold more than {} chunks on this node",
                            self.core.budget()
                        ));
                    }
                    let proof = ReplicaGrantProof {
                        grant,
                        request_digest: digest,
                        floor_epoch: attempt.hello.epoch,
                        store_generation: self.store_generation,
                        snapshot_revision: 1,
                        replica_gate: 1,
                        profile: attempt.hello.profile,
                        legacy_incarnation: attempt.hello.legacy_incarnation,
                    };
                    actions.extend(self.grant_finished(id, proof, Committed::default()));
                }
                BootstrapAction::CompleteInitialReplicas { id, action, .. } => {
                    actions.extend(self.initial_completed(id, action, true));
                }
                BootstrapAction::CancelGrant { .. } => {}
                other => actions.push(other),
            }
        }
    }

    fn install_test_member(
        &mut self,
        volume: &str,
        req: u64,
        hello: &HelloIdentity,
        chunks: &[u32],
    ) -> Result<(SessionRef, Frame), String> {
        let uuid = volume_uuid(volume);
        let vol = self.vols.get(&uuid).ok_or("volume")?.id;
        let session = CoreSession {
            store: self.store_id,
            store_generation: self.store_generation,
            first_epoch: hello.first_epoch,
            legacy_incarnation: hello.legacy_incarnation,
            epoch: hello.epoch,
            session: hello.session,
            bootstrap: hello.id,
        };
        let allowed = chunks
            .iter()
            .map(|&chunk| {
                (
                    chunk,
                    SessionAssignment {
                        chunk,
                        role: Role::Member,
                        ref_: hello.expected,
                        operation: [0; 16],
                        chunk_version: 1,
                        snapshot_generation: 0,
                        root_set_digest: [0; 32],
                        pending_initial_count: 0,
                    },
                )
            })
            .collect();
        self.core.raise_fence(vol, hello.epoch);
        self.core.install_session(vol, session, allowed);
        Ok((
            SessionRef::from_core(vol, session),
            Frame::Fenced {
                req,
                uncertain: self.core.report(vol),
            },
        ))
    }
}

/// Local node ids used only to fill HelloIdentity refs. Grant rows reuse the same ids.
#[derive(Clone, Copy)]
struct NodeIds {
    local: u32,
    peer: u32,
}

fn held_of<D: BlockDevice>(
    store: &Store<D>,
    uuid: Uuid,
    vols: &BTreeMap<Uuid, Vol>,
) -> BTreeSet<u32> {
    let mut held = vols
        .get(&uuid)
        .map(|v| v.chunks.clone())
        .unwrap_or_default();
    for chunk in store.chunks() {
        if chunk.key.volume == uuid {
            held.insert(chunk.key.index as u32);
        }
    }
    held
}

fn held_after_cleanup<D: BlockDevice>(store: &Store<D>, uuid: Uuid, first: u64) -> BTreeSet<u32> {
    store
        .chunks()
        .into_iter()
        .filter(|chunk| chunk.key.volume == uuid && (first == 0 || chunk.fenced_epoch >= first))
        .map(|chunk| chunk.key.index as u32)
        .collect()
}

fn test_rows(chunks: &[u32], expected: CoreRef, held: &BTreeSet<u32>) -> Vec<SessionAssignment> {
    chunks
        .iter()
        .map(|&chunk| SessionAssignment {
            chunk,
            role: if held.contains(&chunk) {
                Role::Member
            } else {
                Role::Initial
            },
            ref_: expected,
            operation: if held.contains(&chunk) {
                [0; 16]
            } else {
                [7; 16]
            },
            chunk_version: 1,
            snapshot_generation: 0,
            root_set_digest: [0; 32],
            pending_initial_count: u32::from(!held.contains(&chunk)),
        })
        .collect()
}

fn fenced_as_legacy(frame: Frame) -> Frame {
    match frame {
        Frame::FencedIdentity { req, uncertain, .. } => Frame::Fenced { req, uncertain },
        other => other,
    }
}

fn initial_evidence(
    uuid: StoreId,
    first_epoch: u64,
    epoch: u64,
    generation: u64,
    operation: [u8; 16],
    chunk: u32,
    fence: u64,
) -> [u8; 32] {
    let mut ctx = ring::digest::Context::new(&ring::digest::SHA256);
    ctx.update(b"FLINITIAL1");
    ctx.update(&uuid);
    ctx.update(&first_epoch.to_be_bytes());
    ctx.update(&epoch.to_be_bytes());
    ctx.update(&generation.to_be_bytes());
    ctx.update(&operation);
    ctx.update(&chunk.to_be_bytes());
    ctx.update(&fence.to_be_bytes());
    let digest = ctx.finish();
    let mut out = [0u8; 32];
    out.copy_from_slice(digest.as_ref());
    out
}

/// Converts a metadata grant row into the core assignment. The receiver ref is the
/// opened store; grant rows that name another UUID refuse later in Bootstrap.
pub fn assignment_from_pb(
    row: &pb::SessionAssignment,
    local: u32,
    store: StoreId,
) -> Result<SessionAssignment, String> {
    let role = Role::from_wire(row.role as u8).ok_or("role")?;
    let mut operation = [0u8; 16];
    if !row.operation.is_empty() {
        if row.operation.len() != 16 {
            return Err("operation".into());
        }
        operation.copy_from_slice(&row.operation);
    }
    let mut root = [0u8; 32];
    if row.root_set_digest.len() == 32 {
        root.copy_from_slice(&row.root_set_digest);
    } else if !row.root_set_digest.is_empty() {
        return Err("root digest".into());
    }
    let Some(r) = &row.r#ref else {
        return Err("grant ref".into());
    };
    if !canonical_uuid(&r.device_uuid) || parse_uuid(&r.device_uuid) != Some(store) {
        return Err("grant ref".into());
    }
    Ok(SessionAssignment {
        chunk: row.chunk,
        role,
        ref_: CoreRef::new(local, store),
        operation,
        chunk_version: row.chunk_version,
        snapshot_generation: row.snapshot_generation,
        root_set_digest: root,
        pending_initial_count: row.pending_initial_count,
    })
}

fn canonical_uuid(text: &str) -> bool {
    let b = text.as_bytes();
    b.len() == 36
        && b[8] == b'-'
        && b[13] == b'-'
        && b[18] == b'-'
        && b[23] == b'-'
        && b.iter().enumerate().all(|(i, c)| {
            matches!(i, 8 | 13 | 18 | 23) || c.is_ascii_hexdigit() && !c.is_ascii_uppercase()
        })
}

pub fn parse_uuid(text: &str) -> Option<StoreId> {
    let hex: String = text.chars().filter(|c| *c != '-').collect();
    if hex.len() != 32 {
        return None;
    }
    let mut out = [0u8; 16];
    for (i, chunk) in hex.as_bytes().chunks(2).enumerate() {
        let s = std::str::from_utf8(chunk).ok()?;
        out[i] = u8::from_str_radix(s, 16).ok()?;
    }
    (out != [0; 16]).then_some(out)
}

pub fn bytes32(bytes: &[u8]) -> Option<[u8; 32]> {
    (bytes.len() == 32).then(|| {
        let mut out = [0u8; 32];
        out.copy_from_slice(bytes);
        out
    })
}

impl<D: BlockDevice> ReplicaService<D> {
    /// Creates an empty chunk replica for a replica moving here, fenced at `epoch`.
    fn create_moved_chunk(
        &mut self,
        uuid: Uuid,
        vol: VolumeId,
        chunk: u32,
        epoch: u64,
    ) -> Result<(), String> {
        let v = self.vols.get(&uuid).ok_or("unknown volume")?;
        let (size, chunk_size) = (v.size, v.chunk_size);
        if u64::from(chunk) >= size.div_ceil(chunk_size) {
            return Err("out of range".into());
        }
        self.core
            .can_add_chunk(vol, chunk)
            .map_err(|error| match error {
                ChunkError::TooManyChunks => format!(
                    "volume would hold more than {} chunks on this node",
                    self.core.budget()
                ),
                ChunkError::Exists => "chunk already exists in replica core".into(),
            })?;
        let key = ChunkKey {
            volume: uuid,
            index: u64::from(chunk),
        };
        self.store
            .create_chunk(key, chunk_size, size, epoch)
            .map_err(|e| e.to_string())?;
        self.core
            .add_chunk(vol, chunk, (chunk_size / BLOCK as u64) as Block)
            .map_err(|error| format!("add moved chunk to replica core: {error:?}"))?;
        self.vols
            .get_mut(&uuid)
            .expect("volume")
            .chunks
            .insert(chunk);
        Ok(())
    }

    /// Handles requests from any sessions, in order, and returns one reply per request. A
    /// `Hello` here is refused: a connection carries one session, opened by [`Self::hello`].
    pub fn handle(&mut self, items: &[(SessionRef, Frame)]) -> Vec<Reply> {
        let mut replies = Vec::with_capacity(items.len());
        while replies.len() < items.len() {
            let done = replies.len();
            let p = self.start(&items[done..]);
            let in_flight = p.in_flight();
            replies.extend(p.replies);
            if in_flight {
                replies.extend(self.poll(true).expect("waited for the commit"));
            }
            debug_assert_eq!(replies.len(), done + p.handled);
        }
        replies
    }

    /// [`Self::handle`], without waiting for a commit's I/O when the store's device can do it
    /// asynchronously: see [`Progress`]. Nothing may start while a commit is in flight.
    pub fn start(&mut self, items: &[(SessionRef, Frame)]) -> Progress {
        assert!(
            !self.commit_in_flight(),
            "a commit is in flight: poll it first"
        );
        let mut replies: Vec<Option<Reply>> = vec![None; items.len()];
        let mut pending: Vec<PendingWrite> = Vec::new();
        for (i, (s, f)) in items.iter().enumerate() {
            if matches!(f, Frame::Read { .. })
                && !pending.is_empty()
                && self.commit(items, &mut pending, &mut replies)
            {
                // Reads see every write before them: this one waits for the commit.
                return self.held(replies, i);
            }
            let Some((req, body)) = to_request(f) else {
                replies[i] = Some(Reply::Close("not a request".into()));
                continue;
            };
            let msg = ToReplica {
                vol: s.vol,
                epoch: s.epoch,
                session: s.session,
                req,
                body,
            };
            let Some(uuid) = self.uuid_of(s.vol) else {
                replies[i] = Some(Reply::Close("unknown volume".into()));
                continue;
            };
            if !self.session_current(*s) {
                replies[i] = Some(Reply::Nothing);
                continue;
            }
            let mut action = self.core.handle(&msg);
            if let Action::CreateChunk { chunk } = action {
                // MEMBER/REJOIN never recreate a missing chunk. Identity sessions drop it.
                if self.core.session_identity(s.vol).is_some() {
                    replies[i] = Some(Reply::Nothing);
                    continue;
                }
                // A replica moving here: create the chunk, empty, then handle the request again.
                if let Err(e) = self.create_moved_chunk(uuid, s.vol, chunk, s.epoch) {
                    replies[i] = Some(Reply::Close(format!("create chunk {chunk}: {e}")));
                    continue;
                }
                action = self.core.handle(&msg);
            }
            match action {
                Action::CreateChunk { .. } => replies[i] = Some(Reply::Nothing),
                Action::Reply(r) => replies[i] = Some(Reply::Send(response_frame(req, r))),
                Action::Fence { .. } => unreachable!("Hello never reaches handle"),
                Action::Drop => replies[i] = Some(Reply::Nothing),
                Action::NotHeld { chunk } => replies[i] = Some(lookup(*s, req, chunk)),
                Action::Write { chunk, ext, .. } => {
                    let Frame::Write { version, data, .. } = f else {
                        unreachable!("a write action comes from a write")
                    };
                    pending.push(PendingWrite {
                        item: i,
                        key: key(uuid, chunk),
                        offset: offset(ext),
                        range: 0..data.len(),
                        seq: version.seq,
                        epoch: s.epoch,
                    });
                }
                Action::Copy {
                    chunk, ext, parts, ..
                } => {
                    if parts.is_empty() {
                        replies[i] = Some(Reply::Send(Frame::Ok { req }));
                    }
                    for p in parts {
                        let from = (p.start - ext.start) as usize * BLOCK;
                        pending.push(PendingWrite {
                            item: i,
                            key: key(uuid, chunk),
                            offset: offset(p),
                            range: from..from + p.len as usize * BLOCK,
                            seq: 0,
                            epoch: s.epoch,
                        });
                    }
                }
                Action::Read { chunk, ext } => {
                    let mut buf = vec![0u8; ext.len as usize * BLOCK];
                    let mut r = [ReadReq {
                        key: key(uuid, chunk),
                        offset: offset(ext),
                        buf: &mut buf,
                        epoch: s.epoch,
                    }];
                    replies[i] = Some(match self.store.read_batch(&mut r) {
                        Ok(mut res) => match res.pop().expect("one result") {
                            Ok(()) => Reply::Send(Frame::Data { req, data: buf }),
                            Err(e) => Reply::Close(e.to_string()),
                        },
                        Err(e) => Reply::Close(e.to_string()),
                    });
                }
                Action::Digest { chunk, ext } => {
                    replies[i] = Some(
                        match self.store.digests(key(uuid, chunk), offset(ext), len(ext)) {
                            Ok(sums) => Reply::Send(Frame::Digests { req, sums }),
                            Err(e) => Reply::Close(e.to_string()),
                        },
                    );
                }
                Action::Mapped { chunk, ext } => {
                    replies[i] = Some(
                        match self.store.mapped(key(uuid, chunk), offset(ext), len(ext)) {
                            Ok(ranges) => {
                                let exts = ranges
                                    .into_iter()
                                    .map(|(o, l)| {
                                        Extent::new(
                                            (o / BLOCK as u64) as u32,
                                            (l / BLOCK as u64) as u32,
                                        )
                                    })
                                    .collect();
                                Reply::Send(Frame::Mappings { req, exts })
                            }
                            Err(e) => Reply::Close(e.to_string()),
                        },
                    );
                }
                Action::Discard { chunk, parts, .. } => {
                    let mut err = None;
                    for p in &parts {
                        if let Err(e) =
                            self.store
                                .discard(key(uuid, chunk), offset(*p), len(*p), s.epoch)
                        {
                            err = Some(e);
                            break;
                        }
                    }
                    replies[i] = Some(match err {
                        None => Reply::Send(Frame::Ok { req }),
                        Some(e) => Reply::Close(e.to_string()),
                    });
                }
            }
        }
        if self.commit(items, &mut pending, &mut replies) {
            return self.held(replies, items.len());
        }
        Progress {
            replies: replies
                .into_iter()
                .map(|r| r.expect("every request answered"))
                .collect(),
            handled: items.len(),
        }
    }

    /// True when several commits may be in flight at once (the store's pipelined commits).
    pub fn pipelined(&self) -> bool {
        self.store.pipelined()
    }

    /// True while staged groups are held (see [`Self::set_hold_staged`]).
    pub fn holding(&self) -> bool {
        self.hold_staged
    }

    /// Defers starting the staged group when a commit lands (see [`Store::set_hold_staged`]).
    pub fn set_hold_staged(&mut self, hold: bool) {
        self.hold_staged = hold;
        self.store.set_hold_staged(hold);
    }

    /// No staged partner for flush coalesce: let the commit in flight flush alone.
    pub fn clear_coalesce_expect(&mut self) {
        self.store.clear_coalesce_expect();
    }

    /// Stages writes behind the commit in flight (the store's [`Store::stage_writes`]): takes
    /// the longest prefix of `items` made of writes the store can stage now, decides them, and
    /// holds their replies for their own commit, which starts as soon as the one in flight is
    /// durable (or sooner via [`Self::coalesce_partner`] / [`Self::launch`]). Returns how many
    /// items it took; the rest wait, in order.
    pub fn stage(&mut self, items: &[(SessionRef, Frame)]) -> usize {
        // Behind a commit in flight; or, with hold_staged, with nothing in flight too: the
        // writes start or join the held group (docs/issues/10, S2).
        if self.flying.is_empty() && !self.hold_staged {
            return 0;
        }
        let mut taken = 0;
        for (s, f) in items {
            let Frame::Write {
                req, chunk, ext, ..
            } = f
            else {
                break;
            };
            let Some(uuid) = self.uuid_of(s.vol) else {
                break;
            };
            let key = key(uuid, *chunk);
            let at = offset(*ext);
            if !self.store.can_stage(key, at, payload(f).len() as u64) {
                break;
            }
            if !self.session_current(*s) {
                // The write is taken and answered without store I/O: a superseded session
                // must not stage, and a held group with nothing to commit is launched later.
                let st = self.staged.get_or_insert_with(|| Flying {
                    replies: Vec::new(),
                    writes: Vec::new(),
                });
                st.replies.push(Some(Reply::Nothing));
                taken += 1;
                continue;
            }
            let (req, body) = (*req, to_request(f).expect("a write").1);
            let msg = ToReplica {
                vol: s.vol,
                epoch: s.epoch,
                session: s.session,
                req,
                body,
            };
            let st = self.staged.get_or_insert_with(|| Flying {
                replies: Vec::new(),
                writes: Vec::new(),
            });
            let at_reply = st.replies.len();
            match self.core.handle(&msg) {
                Action::Write { .. } => {
                    let Frame::Write { version, data, .. } = f else {
                        unreachable!("a write")
                    };
                    let w = WriteReq {
                        key,
                        offset: at,
                        data: data.clone().into(),
                        write_seq: version.seq,
                        epoch: s.epoch,
                    };
                    let st = self.staged.as_mut().expect("staged");
                    match self.store.stage_writes(&[w]) {
                        Ok(1) => {
                            st.replies.push(None);
                            st.writes.push((at_reply, req));
                        }
                        // can_stage said yes and the store took nothing: it failed.
                        Ok(_) => st.replies.push(Some(Reply::Close(
                            "the store refused a staged write".into(),
                        ))),
                        Err(e) => st.replies.push(Some(Reply::Close(e.to_string()))),
                    }
                }
                Action::Reply(r) => self
                    .staged
                    .as_mut()
                    .expect("staged")
                    .replies
                    .push(Some(Reply::Send(response_frame(req, r)))),
                Action::Drop => self
                    .staged
                    .as_mut()
                    .expect("staged")
                    .replies
                    .push(Some(Reply::Nothing)),
                Action::NotHeld { chunk } => self
                    .staged
                    .as_mut()
                    .expect("staged")
                    .replies
                    .push(Some(lookup(*s, req, chunk))),
                other => self
                    .staged
                    .as_mut()
                    .expect("staged")
                    .replies
                    .push(Some(Reply::Close(format!(
                        "unexpected action for a staged write: {other:?}"
                    )))),
            }
            taken += 1;
        }
        taken
    }

    /// With flush coalesce, promotes the staged group's journal behind the commit in flight so
    /// both share one fdatasync. Returns whether it did: the caller must move its staged
    /// tracking into the commits in flight, as with [`Self::launch`].
    pub fn coalesce_partner(&mut self) -> bool {
        match self.store.maybe_coalesce_partner() {
            Ok(true) => {
                if let Some(st) = self.staged.take() {
                    self.flying.push_back(st);
                }
                true
            }
            // A store failure shows at the next poll.
            Ok(false) | Err(_) => false,
        }
    }

    /// The replies to the requests the oldest commit in flight held back, once it is durable
    /// (with `wait`, waits for it). `None` while it is still in flight. A group staged behind
    /// the commits in flight joins them when the oldest lands (its commit starts then), and a
    /// later poll answers it.
    pub fn poll(&mut self, wait: bool) -> Option<Vec<Reply>> {
        let f = self.flying.front()?;
        if f.writes.is_empty() {
            // Answered without a commit: its turn has come.
            let f = self.flying.pop_front().expect("in flight");
            return Some(
                f.replies
                    .into_iter()
                    .map(|r| r.expect("answered"))
                    .collect(),
            );
        }
        let results = match self.store.poll_write_batch(wait) {
            Ok(None) => return None,
            Ok(Some(r)) => r,
            Err(e) => f.writes.iter().map(|_| Err(clone_err(&e))).collect(),
        };
        let Flying {
            mut replies,
            writes,
        } = self.flying.pop_front().expect("in flight");
        // Without hold, the store started the staged group's commit with this one's landing.
        if !self.hold_staged
            && let Some(st) = self.staged.take()
        {
            self.flying.push_back(st);
        }
        for ((at, req), r) in writes.into_iter().zip(results) {
            fill(&mut replies[at], req, r);
        }
        Some(
            replies
                .into_iter()
                .map(|r| r.expect("every held request answered"))
                .collect(),
        )
    }

    /// True while a commit is in flight.
    pub fn commit_in_flight(&self) -> bool {
        !self.flying.is_empty()
    }

    /// Starts the staged group's commit now, behind the commits in flight, if the store can
    /// (pipelined commits, below their depth: `Store::launch_staged`). Returns whether it did.
    ///
    /// A group whose items were all answered without a write (stale epochs, dropped sessions,
    /// store refusals) has nothing for the store to commit. With nothing in flight it is
    /// answered now, behind a commit in flight at that commit's landing (docs/issues/10, S5).
    pub fn launch(&mut self) -> bool {
        let Some(st) = &self.staged else {
            return false;
        };
        if st.writes.is_empty() {
            if !self.flying.is_empty() {
                return false;
            }
            let st = self.staged.take().expect("staged");
            self.flying.push_back(st);
            return true;
        }
        // A settle behind the engine's back would have started the store's group already,
        // stranding this one (docs/issues/10, S5).
        debug_assert!(
            self.store.holds_group(),
            "the store lost the staged group's writes"
        );
        match self.store.launch_staged() {
            Ok(true) => {
                let st = self.staged.take().expect("staged");
                self.flying.push_back(st);
                true
            }
            Ok(false) => false,
            // The store is poisoned now (it was, or the promotion failed): nothing retries.
            // The group's writes are answered with the error, and the group is answered in its
            // turn, without the store.
            Err(e) => {
                let mut st = self.staged.take().expect("staged");
                for (at, req) in std::mem::take(&mut st.writes) {
                    fill(&mut st.replies[at], req, Err(clone_err(&e)));
                }
                self.flying.push_back(st);
                true
            }
        }
    }

    /// The store's data cluster size, in bytes.
    pub fn cluster_size(&self) -> u64 {
        self.store.cluster_size()
    }

    /// The progress of `start` when a commit stays in flight: the requests up to its first
    /// write are answered; those up to `handled` are held for it.
    fn held(&mut self, replies: Vec<Option<Reply>>, handled: usize) -> Progress {
        let f = self.flying.back_mut().expect("a commit in flight");
        let first = f.writes.first().expect("a commit has writes").0;
        let mut replies = replies;
        replies.truncate(handled);
        let held = replies.split_off(first);
        for w in &mut f.writes {
            w.0 -= first;
        }
        f.replies = held;
        Progress {
            replies: replies
                .into_iter()
                .map(|r| r.expect("requests before the commit answered"))
                .collect(),
            handled,
        }
    }

    /// Commits the pending writes as one group. Returns true if its I/O is in flight
    /// (`self.flying` then holds it); otherwise their replies are filled in.
    fn commit(
        &mut self,
        items: &[(SessionRef, Frame)],
        pending: &mut Vec<PendingWrite>,
        replies: &mut [Option<Reply>],
    ) -> bool {
        if pending.is_empty() {
            return false;
        }
        let reqs: Vec<WriteReq<'_>> = pending
            .iter()
            .map(|p| WriteReq {
                key: p.key,
                offset: p.offset,
                // A slice of the frame's shared buffer: the store writes it without a copy.
                data: shared_payload(&items[p.item].1)
                    .slice(p.range.clone())
                    .into(),
                write_seq: p.seq,
                epoch: p.epoch,
            })
            .collect();
        let started = self.store.start_write_batch(&reqs);
        let writes: Vec<(usize, u64)> = pending
            .drain(..)
            .map(|p| (p.item, req_of(&items[p.item].1)))
            .collect();
        let results: Vec<Result<(), StoreError>> = match started {
            Ok(Started::InFlight) => {
                self.flying.push_back(Flying {
                    replies: Vec::new(),
                    writes,
                });
                return true;
            }
            Ok(Started::Done(r)) => r,
            Err(e) => writes.iter().map(|_| Err(clone_err(&e))).collect(),
        };
        for ((item, req), r) in writes.into_iter().zip(results) {
            fill(&mut replies[item], req, r);
        }
        false
    }

    /// Admits a read through the replica rules without performing it: for a caller that
    /// reads the store asynchronously itself ([`Self::plan_read`]). Returns where to read, or
    /// the reply to give instead.
    pub fn admit_read(&mut self, s: SessionRef, req: u64, chunk: u32, ext: Extent) -> Admit {
        let Some(uuid) = self.uuid_of(s.vol) else {
            return Admit::Reply(Reply::Close("unknown volume".into()));
        };
        if !self.session_current(s) {
            return Admit::Reply(Reply::Nothing);
        }
        let msg = ToReplica {
            vol: s.vol,
            epoch: s.epoch,
            session: s.session,
            req,
            body: Request::<()>::Read { chunk, ext },
        };
        match self.core.handle(&msg) {
            Action::Read { chunk, ext } => Admit::Read {
                key: key(uuid, chunk),
                offset: offset(ext),
                len: ext.len as usize * BLOCK,
                epoch: s.epoch,
            },
            Action::Reply(r) => Admit::Reply(Reply::Send(response_frame(req, r))),
            Action::Drop => Admit::Reply(Reply::Nothing),
            Action::NotHeld { chunk } => Admit::Reply(lookup(s, req, chunk)),
            other => Admit::Reply(Reply::Close(format!(
                "unexpected action for a read: {other:?}"
            ))),
        }
    }

    /// Plans an admitted read into `buf` (see `Store::plan_read`).
    pub fn plan_read(
        &self,
        key: ChunkKey,
        offset: u64,
        buf: &mut [u8],
        epoch: u64,
    ) -> Result<flaminio_store::ReadPlan, StoreError> {
        self.store.plan_read(key, offset, buf, epoch)
    }

    /// Ends a planned read.
    pub fn finish_read(&self, plan: flaminio_store::ReadPlan) {
        self.store.finish_read(plan);
    }

    /// True if the volume of session `s` is still fenced at the session's epoch. A read
    /// admitted on `s` and performed later counts only if this holds after it: a newer target
    /// writes only to replicas it has fenced (spec §5, fast reads).
    pub fn still_fenced_at(&self, s: SessionRef) -> bool {
        self.session_current(s) && self.fenced_epoch(s) == s.epoch
    }

    fn session_current(&self, s: SessionRef) -> bool {
        s.store == self.store_id
            && s.store_generation == self.store_generation
            && self.core.session_identity(s.vol) == Some(s.core())
    }

    /// Whether a request of session `s` for the chunk is still to be answered `NotHeld`.
    pub fn not_held(&self, s: SessionRef, chunk: u32) -> bool {
        self.session_current(s) && self.core.not_held(s.vol, s.epoch, s.session, chunk)
    }

    /// The copies on this node, or those of one volume, by volume then index.
    pub fn copies(&self, volume: Option<&str>) -> Vec<ChunkCopy> {
        let only = volume.map(volume_uuid);
        let mut copies: Vec<_> = (self.store.chunks().into_iter())
            .filter(|c| only.is_none_or(|uuid| c.key.volume == uuid))
            .map(|c| ChunkCopy {
                volume: c.key.volume,
                index: c.key.index,
                fence: c.fenced_epoch,
            })
            .collect();
        copies.sort_unstable();
        copies
    }

    /// Durably fences all remaining chunks before listing them or forgetting any volatile
    /// sessions/evidence. The caller settles its held groups before this and each delete step.
    pub fn begin_delete(&mut self, volume: &str) -> Result<Deletion, String> {
        let uuid = volume_uuid(volume);
        self.store
            .fence(uuid, u64::MAX)
            .map_err(|e| format!("fence deleted volume: {e}"))?;
        let keys = self
            .store
            .chunks()
            .into_iter()
            .filter(|chunk| chunk.key.volume == uuid)
            .map(|chunk| chunk.key)
            .collect();
        if let Some(v) = self.vols.remove(&uuid) {
            self.core.remove_volume(v.id);
        }
        self.unsupported.remove(&uuid);
        Ok(Deletion { keys, deleted: 0 })
    }

    /// Deletes at most `k` chunks through one store batch. Returns the total only when done.
    /// A failed batch leaves the work unchanged, so a later begin_delete can resume from disk.
    pub fn delete_step(&mut self, work: &mut Deletion, k: usize) -> Result<Option<usize>, String> {
        if k == 0 {
            return Err("delete step must contain at least one chunk".into());
        }
        let n = k.min(self.store.delete_batch_limit()).min(work.keys.len());
        if !work.keys.is_empty() {
            #[cfg(test)]
            if let Some(error) = self.delete_fault.take() {
                return Err(format!("delete chunks: {error}"));
            }
            self.store
                .delete_chunks(&work.keys[work.keys.len() - n..])
                .map_err(|e| format!("delete chunks: {e}"))?;
            work.keys.truncate(work.keys.len() - n);
            work.deleted += n;
        }
        Ok(work.keys.is_empty().then_some(work.deleted))
    }

    /// How many sessions started here, the refused ones included: only grows.
    pub fn sessions_started(&self) -> u64 {
        self.sessions
    }

    /// Deletes the listed chunks that a move or a replacement released here, if
    /// [`flaminio_repl::release::may_delete`] allows it. On `Ok`, none of them is on disk. The
    /// caller settles its held groups first.
    pub fn delete_released(
        &mut self,
        volume: &str,
        chunks: &[u32],
        listed: Listed,
    ) -> Result<usize, String> {
        let uuid = volume_uuid(volume);
        let here = Here {
            last_session: self.vols.get(&uuid).map_or(0, |v| v.last_session),
            starting: self.attempts.values().any(|a| a.uuid == uuid),
            fence: self.volume_fence(volume),
        };
        may_delete(listed, here).map_err(|keep| format!("kept: {keep:?}"))?;
        let held = self.held_chunks(uuid);
        let keys: Vec<ChunkKey> = chunks
            .iter()
            .filter(|c| held.contains(c))
            .map(|&c| ChunkKey {
                volume: uuid,
                index: u64::from(c),
            })
            .collect();
        for batch in keys.chunks(self.store.delete_batch_limit().max(1)) {
            #[cfg(test)]
            if let Some(error) = self.delete_fault.take() {
                return Err(format!("delete chunks: {error}"));
            }
            self.store
                .delete_chunks(batch)
                .map_err(|e| format!("delete chunks: {e}"))?;
            if let Some(v) = self.vols.get_mut(&uuid) {
                for key in batch {
                    v.chunks.remove(&(key.index as u32));
                    self.core.remove_chunk(v.id, key.index as u32);
                }
            }
        }
        Ok(keys.len())
    }

    /// Synchronous convenience for callers without an engine turn loop.
    pub fn delete_volume(&mut self, volume: &str) -> Result<usize, String> {
        let mut work = self.begin_delete(volume)?;
        loop {
            if let Some(deleted) = self.delete_step(&mut work, 256)? {
                return Ok(deleted);
            }
        }
    }

    /// The epoch the volume of session `s` is fenced at now.
    pub fn fenced_epoch(&self, s: SessionRef) -> u64 {
        self.core.fenced(s.vol)
    }

    /// Highest durable fence of the named volume, including chunks recovered before a Hello.
    /// A target must not start at or below it, even when no session currently names it.
    pub fn volume_fence(&self, volume: &str) -> u64 {
        let uuid = volume_uuid(volume);
        self.store
            .chunks()
            .into_iter()
            .filter(|chunk| chunk.key.volume == uuid)
            .map(|chunk| chunk.fenced_epoch)
            .max()
            .unwrap_or(0)
    }

    /// The chunk size of a volume known here.
    pub fn chunk_size_of(&self, id: VolumeId) -> Option<u64> {
        self.vols
            .values()
            .find(|v| v.id == id)
            .map(|v| v.chunk_size)
    }

    fn uuid_of(&self, id: VolumeId) -> Option<Uuid> {
        self.vols.iter().find(|(_, v)| v.id == id).map(|(&u, _)| u)
    }
}

fn lookup(session: SessionRef, req: u64, chunk: u32) -> Reply {
    Reply::Lookup(Lookup {
        session,
        req,
        chunk,
    })
}

fn clone_err(e: &StoreError) -> StoreError {
    StoreError::Invalid(e.to_string())
}

/// A write's reply from its store result. A copy split in parts answers once, unless a part
/// failed.
fn fill(reply: &mut Option<Reply>, req: u64, r: Result<(), StoreError>) {
    match r {
        Ok(()) => {
            if reply.is_none() {
                *reply = Some(Reply::Send(Frame::Ok { req }));
            }
        }
        Err(e) => {
            if matches!(e, StoreError::OutOfSpace(_)) {
                eprintln!("flaminio-node: local replica write failed: {e}");
            }
            *reply = Some(Reply::Close(e.to_string()));
        }
    }
}

fn key(volume: Uuid, chunk: u32) -> ChunkKey {
    ChunkKey {
        volume,
        index: u64::from(chunk),
    }
}

fn offset(ext: Extent) -> u64 {
    u64::from(ext.start) * BLOCK as u64
}

fn len(ext: Extent) -> u64 {
    u64::from(ext.len) * BLOCK as u64
}

/// The shared payload of a write or a copy.
fn shared_payload(f: &Frame) -> &bytes::Bytes {
    match f {
        Frame::Write { data, .. } | Frame::Copy { data, .. } => data,
        _ => unreachable!("only writes and copies carry a payload to store"),
    }
}

fn payload(f: &Frame) -> &[u8] {
    match f {
        Frame::Write { data, .. } | Frame::Copy { data, .. } => data,
        _ => &[],
    }
}

fn req_of(f: &Frame) -> u64 {
    match f {
        Frame::Hello { req, .. }
        | Frame::HelloIdentity { req, .. }
        | Frame::Heartbeat { req }
        | Frame::Write { req, .. }
        | Frame::Read { req, .. }
        | Frame::Digest { req, .. }
        | Frame::Mapped { req, .. }
        | Frame::Discard { req, .. }
        | Frame::BeginResync { req, .. }
        | Frame::Settle { req, .. }
        | Frame::Copy { req, .. }
        | Frame::Fenced { req, .. }
        | Frame::FencedIdentity { req, .. }
        | Frame::Ok { req }
        | Frame::Data { req, .. }
        | Frame::Digests { req, .. }
        | Frame::Mappings { req, .. }
        | Frame::Stale { req, .. }
        | Frame::NotHeld { req, .. } => *req,
        Frame::Refused { .. } => 0,
    }
}

/// A request frame as a core request. Payloads stay in the frame.
fn to_request(f: &Frame) -> Option<(u64, Request<()>)> {
    Some(match *f {
        Frame::Heartbeat { req } => (req, Request::Heartbeat),
        Frame::Write {
            req,
            chunk,
            ext,
            version,
            prune,
            ..
        } => (
            req,
            Request::Write {
                chunk,
                ext,
                data: (),
                version,
                prune,
            },
        ),
        Frame::Read { req, chunk, ext } => (req, Request::Read { chunk, ext }),
        Frame::Digest { req, chunk, ext } => (req, Request::Digest { chunk, ext }),
        Frame::Mapped { req, chunk, ext } => (req, Request::Mapped { chunk, ext }),
        Frame::Discard { req, chunk, ext } => (req, Request::Discard { chunk, ext }),
        Frame::BeginResync { req, chunk } => (req, Request::BeginResync { chunk }),
        Frame::Settle { req, chunk, below } => (req, Request::Settle { chunk, below }),
        Frame::Copy {
            req, chunk, ext, ..
        } => (
            req,
            Request::Copy {
                chunk,
                ext,
                data: (),
            },
        ),
        // A Hello opens a connection's only session (see `hello`); anything else is not a
        // request.
        _ => return None,
    })
}

fn response_frame(req: u64, r: Response<()>) -> Frame {
    match r {
        Response::Fenced { uncertain } => Frame::Fenced { req, uncertain },
        Response::Ok => Frame::Ok { req },
        Response::Stale { fenced } => Frame::Stale { req, fenced },
        Response::Data(()) => unreachable!("reads are carried out by the service"),
        Response::Digests(_) => unreachable!("digests are carried out by the service"),
        Response::Mapped(_) => unreachable!("mappings are carried out by the service"),
        Response::NotHeld { .. } => unreachable!("the core asks for a lookup instead"),
    }
}

#[cfg(test)]
mod tests;
