//! Simulation of store losses: replacement, moves and the deletion of released copies.
//!
//! Every decision is the production code's: [`Target`] and [`ReplicaCore`](crate::replica) for
//! I/O, [`Bootstrap`] for sessions, [`Membership`] for exact stores and replacements,
//! [`may_delete`] for released copies. The metadata service is [`IdentityMetadata`], whose
//! transitions the Go service replays (`isr-identity-vectors.jsonl`). What the node engine does
//! around them is modeled here: it opens a session per Hello, closes one whose roles changed, has
//! one replacement request outstanding, sweeps released copies one call at a time, and reads a
//! chunk's record to answer a request for one it does not hold (docs/issues/13, S17), the header
//! and the chunk at different times.
//!
//! During **chaos**, stores are lost (the node comes back with an empty one), nodes restart,
//! connections break, targets are deposed, moves are requested, and metadata answers are late or
//! lost. A loss never takes a chunk's last good copy. In runs with node states ([`run_states`],
//! docs/issues/45), nodes also stop or are cut off for some seconds, are recorded missing and failed,
//! are declared failed and admitted at any moment, moves are asked off failed nodes, and
//! maintenance targets take the volume. Then the run settles, and checks:
//! - linearizability per block, final reads included;
//! - no copy is deleted while the metadata service names it;
//! - a node's state changes no epoch and no chunk's record;
//! - no move is recorded to a node that is failed then, and no node is marked forgotten that is
//!   alive or not failed then;
//! - a record that a target adopted from a replica's answer was committed;
//! - full, equal replicas on current stores, no move left, and no copy nobody names, for every
//!   chunk but one left in a state that only an administrator can repair ([`World::stuck`]).

use std::collections::{BTreeMap, BTreeSet};

use super::check::{CKind, COp, check_register};
use super::{Data, MS, Rng, SEC};
use crate::extent::Extent;
use crate::meta::{Hold, MetaReply, MetaRequest, Transition, VolumeMeta};
use crate::meta::{IdentityBugs, IdentityMetadata, InitialResult, MAX_RELEASED, ReplaceRequest};
use crate::msg::{ChunkRecord, FromReplica, HelloIdentity, Request, Response, ToReplica};
use crate::node_state::{NodeState, NodeTransition};
use crate::release::{Here, Listed, may_delete};
use crate::replacement::{self, Change, Membership, Proposal, Row, Step};
use crate::replica::{self, Action, Bootstrap, BootstrapAction, GrantPage, Replica};
use crate::target::{self, Op, OpResult, Output, Target};
use crate::types::{
    Block, BootstrapId, ChunkIdx, Epoch, NodeId, OperationId, Profile, ReplicaRef, Role,
    StoreGeneration, StoreId, Time, Timing, Value, VolumeId,
};

const VOL: VolumeId = 1;
const CHUNKS: ChunkIdx = 3;
const BLOCKS: Block = 6;
const RF: usize = 3;
const CHAOS: Time = 20 * SEC;
const SETTLE: Time = 20 * SEC;
/// How long a node's liveness lasts after a heartbeat, and the wait before a missing one fails.
const ALIVE: Time = 1_500 * MS;
const WAIT: Time = SEC;
/// Client operations per block during chaos: the checker's limit, less the final read.
const MAX_BLOCK_OPS: usize = super::check::MAX_OPS - 8;

const TIMING: Timing = Timing {
    lease: SEC,
    drift_ppm: 0,
    heartbeat: 200 * MS,
    request_timeout: 400 * MS,
    reconnect: 50 * MS,
    meta_timeout: 300 * MS,
    refresh: 250 * MS,
};

#[derive(Debug, Clone, Copy, Default)]
pub struct Bugs {
    pub members: replacement::Bugs,
    pub target: target::Bugs,
    pub replica: replica::Bugs,
    pub meta: IdentityBugs,
    /// Delete what a listing named, whatever happened on the node since it was asked for.
    pub delete_by_old_listing: bool,
}

struct Node {
    store: StoreId,
    generation: StoreGeneration,
    replica: Replica,
    held: BTreeSet<ChunkIdx>,
    boot: Bootstrap,
    /// Restarts and store losses.
    inc: u64,
    sessions: u64,
    last_session: u64,
    sweeping: bool,
}

impl Node {
    fn blank(node: NodeId, generation: StoreGeneration, inc: u64, bugs: &Bugs) -> Self {
        let mut store = [0; 16];
        store[..8].copy_from_slice(&generation.to_be_bytes());
        store[15] = node as u8 + 1;
        let mut n = Self {
            store,
            generation,
            replica: Replica::with_chunk_size(BLOCKS),
            held: BTreeSet::new(),
            boot: Bootstrap::new(store, generation),
            inc,
            sessions: 0,
            last_session: 0,
            sweeping: false,
        };
        n.replica.core.set_chunk_blocks(VOL, BLOCKS);
        n.replica.core.bugs = bugs.replica;
        n.boot.bugs = bugs.replica;
        n
    }

    fn me(&self, node: NodeId) -> ReplicaRef {
        ReplicaRef::new(node, self.store)
    }
}

/// A target, and what its node engine keeps beside it.
struct Runtime {
    node: NodeId,
    epoch: Epoch,
    /// No client submits to it.
    maintenance: bool,
    sm: Target<Data>,
    members: Membership,
    /// The stores of the last node list.
    observed: BTreeMap<NodeId, (StoreId, StoreGeneration)>,
    roles: BTreeMap<NodeId, BTreeMap<ChunkIdx, Role>>,
    /// Current session of each node, and those whose connection broke.
    busy: bool,
    /// The chunks of the request under way, when `busy`.
    asked: Vec<ChunkIdx>,
    wake_at: Option<Time>,
    /// Client operations in flight: target operation → history index.
    ops: BTreeMap<u64, usize>,
}

struct Hist {
    invoke: Time,
    ret: Option<Time>,
    chunk: ChunkIdx,
    ext: Extent,
    write: Option<Value>,
    read: Data,
}

/// A request for a chunk that its node does not hold, while the node reads the chunk's record.
#[derive(Debug, Clone)]
struct Lookup {
    target: u64,
    node: NodeId,
    /// The node's restarts and losses when the request came.
    inc: u64,
    epoch: Epoch,
    session: u64,
    req: u64,
    chunk: ChunkIdx,
}

/// A node that answers some requests with a record that its target must not adopt.
struct Forger {
    node: NodeId,
    /// How many requests in a hundred it answers so.
    pct: u64,
    quotes: Quotes,
    rng: Rng,
}

/// Whether the forging node quotes an open drop of itself, which its target adopts.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Quotes {
    Never,
    /// Beside its other records.
    Too,
    Only,
}

/// A metadata call of a target.
#[derive(Debug, Clone)]
enum Call {
    Get { req: u64 },
    Nodes,
    Change { req: u64, changes: Vec<Change> },
    Drop(Vec<Change>),
    Replace(ReplaceRequest),
}

#[derive(Debug, Clone)]
enum Answer {
    Rows {
        req: Option<u64>,
        epoch: Epoch,
        rows: Vec<(ChunkIdx, Row)>,
        /// The request's changes were made.
        applied: bool,
    },
    /// The stores the nodes last registered.
    Nodes(BTreeMap<NodeId, (StoreId, StoreGeneration)>),
    /// No usable answer: the call may have been applied.
    Failed { req: Option<u64> },
}

#[derive(Debug, Clone)]
enum Ev {
    /// A request on a session's connection. A Hello names the store the target expects.
    ToReplica {
        target: u64,
        to: NodeId,
        expected: Option<(StoreId, StoreGeneration)>,
        msg: ToReplica<Data>,
    },
    FromReplica {
        target: u64,
        from: NodeId,
        msg: FromReplica<Data>,
    },
    Call {
        target: u64,
        epoch: Epoch,
        call: Call,
    },
    Answered {
        target: u64,
        answer: Answer,
    },
    Wake {
        target: u64,
    },
    /// A lookup reads the volume's epoch, then the chunk, then its answer arrives.
    LookupHeader(Lookup),
    LookupChunk {
        lookup: Lookup,
        epoch: Epoch,
    },
    LookedUp {
        lookup: Lookup,
        record: ChunkRecord,
    },
    Client,
    Fault,
    /// A lost store comes back.
    Returned {
        node: NodeId,
    },
    Controller,
    Sweep {
        node: NodeId,
    },
    Listed {
        node: NodeId,
        inc: u64,
        listed: Listed,
        chunks: Vec<(ChunkIdx, u64)>,
    },
    Confirm {
        store: ReplicaRef,
        chunks: Vec<(ChunkIdx, u64)>,
    },
    SweepEnds {
        node: NodeId,
        inc: u64,
    },
    /// In runs with node states: every node that can heartbeats, and the observer's pass.
    Heartbeats,
    /// A node stops or is cut off, an administrator acts, or maintenance is asked.
    States,
    /// A node that stopped or was cut off is back.
    Heal {
        node: NodeId,
    },
}

/// What a run went through, so that tests can tell it covered enough.
#[derive(Debug, Clone, Copy, Default)]
pub struct Report {
    pub losses: u32,
    pub replaced: u32,
    pub moves: u32,
    pub deleted: u32,
    pub kept: u32,
    pub returned: u32,
    /// Chunks left in a state that only an administrator can repair.
    pub stuck: u32,
    /// Answers of a node that does not hold the chunk, and those that a target adopted.
    pub not_held: u32,
    pub adopted: u32,
    pub forged: u32,
    /// Drops adopted before they were committed, on the forging node's word.
    pub early: u32,
    /// Those that never were, so that their target ended.
    pub refuted: u32,
    /// Lost stores that came back.
    pub back: u32,
    /// Nodes declared failed while alive, cut off and stopped, and those failed by the wait.
    pub failed_alive: u32,
    pub failed_apart: u32,
    pub failed_down: u32,
    pub timeouts: u32,
    pub admitted: u32,
    /// Moves that ended with their source failed, and those requested to a failed node.
    pub moved_off: u32,
    pub refused_moves: u32,
    /// Requests to forget a node that is alive or not failed.
    pub refused_forgets: u32,
    pub maintenance: u32,
}

/// What a run with node states keeps beside the model's.
struct States {
    /// Its own, so that the other runs draw nothing for it.
    rng: Rng,
    /// Nodes that do not run.
    down: BTreeSet<NodeId>,
    /// Nodes that run, and reach neither the service nor another node.
    apart: BTreeSet<NodeId>,
    last_heartbeat: BTreeMap<NodeId, Time>,
}

pub struct World {
    now: Time,
    seq: u64,
    queue: BTreeMap<(Time, u64), Ev>,
    rng: Rng,
    /// The lookups' own, so that a run without one draws nothing for them.
    relay_rng: Rng,
    forger: Option<Forger>,
    bugs: Bugs,
    meta: IdentityMetadata,
    nodes: Vec<Node>,
    targets: BTreeMap<u64, Runtime>,
    next_target: u64,
    next_op: u64,
    next_attempt: u64,
    next_value: Value,
    /// Messages of one direction of a link arrive in order.
    last_arrival: BTreeMap<(u64, NodeId, bool), Time>,
    /// Sessions whose connection broke: (target, node, session).
    broken: BTreeSet<(u64, NodeId, u64)>,
    newest: BTreeMap<(u64, NodeId), u64>,
    history: Vec<Hist>,
    chaos: bool,
    min_isr: usize,
    spare: bool,
    /// Calls of a target that the service does not answer, in a scripted run.
    unanswered: fn(&Call) -> bool,
    /// Calls that the service carries out, and whose answer is lost.
    answer_lost: fn(&Call) -> bool,
    /// How many calls in a hundred are lost during chaos, and how many answers.
    call_loss: u64,
    /// How many targets in a hundred the service leaves without an answer for some seconds, once
    /// it made a drop of theirs.
    drop_silence: u64,
    silent: BTreeMap<u64, Time>,
    /// Every record that a target's change made, with the last epoch it was made at.
    committed: BTreeMap<(ChunkIdx, u64, BTreeSet<ReplicaRef>, BTreeSet<ReplicaRef>), Epoch>,
    /// The open drops of itself that the forging node quoted.
    quoted: Vec<(ChunkIdx, ChunkRecord)>,
    /// Those that a target adopted before they were committed, the last one of each chunk.
    early: BTreeMap<ChunkIdx, (NodeId, ChunkRecord)>,
    /// Lost stores that will come back.
    away: BTreeMap<NodeId, Node>,
    /// Chunks taken over by a new epoch while such a drop was not committed. The forging node is
    /// still in the ISR then, without what was written since, and may be read: the risk accepted
    /// in S18. Their contents are not checked, nor their history since the first such takeover.
    betrayed: BTreeMap<ChunkIdx, Time>,
    /// Nodes gone for good.
    forgotten: BTreeSet<NodeId>,
    /// The last move seen of each chunk, and the nodes seen marked forgotten.
    moves_seen: BTreeMap<ChunkIdx, OperationId>,
    marks_seen: BTreeSet<NodeId>,
    /// Nodes that nothing reaches.
    cut: BTreeSet<NodeId>,
    states: Option<States>,
    released_before: BTreeSet<(ChunkIdx, ReplicaRef)>,
    /// When a chunk lost its last in-sync copy.
    no_source: BTreeMap<ChunkIdx, Time>,
    report: Report,
    failure: Option<String>,
    /// As [`super::Sim`]'s.
    steps: Option<Vec<u64>>,
    /// Resync summaries seen.
    summaries: usize,
}

fn all(refs: &[ReplicaRef]) -> BTreeSet<ReplicaRef> {
    refs.iter().copied().collect()
}

impl World {
    fn new(seed: u64, bugs: Bugs) -> Self {
        let mut rng = Rng::new(seed);
        let n = rng.range(4, 5) as NodeId;
        let min_isr = rng.range(1, 2) as usize;
        let firsts = [0; CHUNKS as usize].map(|_| rng.range(0, 1) as NodeId);
        Self::placed(rng, bugs, n, min_isr, firsts)
    }

    /// Chunk `c` goes on three nodes in a row from `firsts[c] + c`.
    fn placed(
        mut rng: Rng,
        bugs: Bugs,
        n: NodeId,
        min_isr: usize,
        firsts: [NodeId; CHUNKS as usize],
    ) -> Self {
        let spare = rng.pct(90);
        let mut meta = IdentityMetadata::default();
        meta.bugs = bugs.meta;
        let nodes: Vec<Node> = (0..n).map(|i| Node::blank(i, 1, 0, &bugs)).collect();
        for (i, node) in nodes.iter().enumerate() {
            meta.register_store(i as NodeId, node.store).unwrap();
        }
        let placement = (0..CHUNKS)
            .map(|c| {
                (0..RF as NodeId)
                    .map(|i| (firsts[c as usize] + i + c) % n)
                    .map(|i| nodes[i as usize].me(i))
                    .collect()
            })
            .collect();
        meta.create_volume(VOL, 1, min_isr, Profile::Ordinary, placement, [7; 16])
            .unwrap();
        let mut w = Self {
            now: 1,
            seq: 0,
            queue: BTreeMap::new(),
            relay_rng: Rng::new(rng.clone().next_u64() ^ 0x5E1A_7000),
            forger: None,
            rng,
            bugs,
            meta,
            nodes,
            targets: BTreeMap::new(),
            next_target: 1,
            next_op: 1,
            next_attempt: 1,
            next_value: 1,
            last_arrival: BTreeMap::new(),
            broken: BTreeSet::new(),
            newest: BTreeMap::new(),
            history: Vec::new(),
            chaos: true,
            min_isr,
            spare,
            unanswered: |_| false,
            answer_lost: |_| false,
            call_loss: 3,
            drop_silence: 0,
            silent: BTreeMap::new(),
            committed: BTreeMap::new(),
            quoted: Vec::new(),
            early: BTreeMap::new(),
            away: BTreeMap::new(),
            betrayed: BTreeMap::new(),
            forgotten: BTreeSet::new(),
            moves_seen: BTreeMap::new(),
            marks_seen: BTreeSet::new(),
            cut: BTreeSet::new(),
            states: None,
            released_before: BTreeSet::new(),
            no_source: BTreeMap::new(),
            report: Report::default(),
            failure: None,
            steps: None,
            summaries: 0,
        };
        w.attach(0);
        w.at(10 * MS, Ev::Client);
        // The initial copies confirm before anything fails.
        w.at(3 * SEC, Ev::Fault);
        w.at(SEC, Ev::Controller);
        for node in 0..n {
            w.at(SEC + u64::from(node) * 100 * MS, Ev::Sweep { node });
        }
        w
    }

    fn at(&mut self, delay: Time, ev: Ev) {
        self.seq += 1;
        self.queue.insert((self.now + delay, self.seq), ev);
    }

    fn fail(&mut self, why: String) {
        let at = self.now;
        self.failure.get_or_insert(format!("at {at} µs: {why}"));
    }

    // --- Assertions, on what the stores hold rather than on what the target believes ---

    /// Whether `value` of a block is older than an acknowledged write: that write was submitted
    /// after the one of `value` was acknowledged.
    fn stale(&self, chunk: ChunkIdx, block: Block, value: Value) -> bool {
        let on = |h: &&Hist| h.write.is_some() && h.chunk == chunk && h.ext.contains(block);
        let written = match value {
            0 => 0,
            v => self
                .history
                .iter()
                .find(|h| h.write == Some(v))
                .and_then(|h| h.ret)
                .unwrap_or(Time::MAX),
        };
        self.history
            .iter()
            .filter(on)
            .any(|h| h.ret.is_some() && h.invoke > written)
    }

    /// The first block of the range that `r`'s store holds an outdated copy of.
    fn outdated(&self, r: ReplicaRef, chunk: ChunkIdx, ext: Extent) -> Option<Block> {
        if self.betrayed.contains_key(&chunk) {
            return None;
        }
        let replica = &self.nodes[r.node as usize].replica;
        ext.blocks()
            .find(|&b| self.stale(chunk, b, replica.block(VOL, chunk, b).unwrap_or(0)))
    }

    /// `full_range_before_join` and `frontier_current_at_join`: a member joins with every
    /// acknowledged block, by a change decided on the current record.
    fn check_change(&mut self, change: &Change, old: &Row) {
        let chunk = change.chunk;
        let operation = old.moving.map(|m| m.operation);
        if change.expected_ver != old.version || change.operation != operation {
            self.fail(format!(
                "frontier_current_at_join: applied {change:?} to {old:?}"
            ));
        }
        for &r in change.isr.iter().filter(|r| !old.isr.contains(r)) {
            if !self.current(r) {
                continue;
            }
            match self.outdated(r, chunk, Extent::new(0, BLOCKS)) {
                Some(b) => self.fail(format!(
                    "full_range_before_join: {r:?} joined chunk {chunk} without block {b}"
                )),
                // The last source may be lost once the copy is complete.
                None => drop(self.no_source.remove(&chunk)),
            }
        }
    }

    /// `pending_initial_blocks_io`, `no_authoritative_source_no_success` and
    /// `ack_lease_ref_isolation`: what must hold as operation `i` succeeds.
    fn check_success(&mut self, i: usize) {
        let h = &self.history[i];
        let (chunk, ext, invoke, write) = (h.chunk, h.ext, h.invoke, h.write.is_some());
        let c = &self.chunks()[chunk as usize];
        if !c.initial_pending.is_empty() {
            self.fail(format!("pending_initial_blocks_io: chunk {chunk}"));
            return;
        }
        // Until the leases of the last members end, a target may still answer.
        if self
            .no_source
            .get(&chunk)
            .is_some_and(|&t| invoke > t + 2 * TIMING.lease)
        {
            self.fail(format!("no_authoritative_source_no_success: chunk {chunk}"));
            return;
        }
        if !write {
            return;
        }
        let members: Vec<_> = c.isr_refs.clone();
        let early = self.early(chunk).cloned();
        for r in members {
            // Only the node that lied may lack the write.
            if self.current(r)
                && early.as_ref().is_none_or(|(liar, _)| r.node != *liar)
                && let Some(b) = self.outdated(r, chunk, ext)
            {
                self.fail(format!(
                    "ack_lease_ref_isolation: chunk {chunk} block {b} acknowledged without {r:?}"
                ));
            }
        }
    }

    /// The drop of the chunk that its target adopted and the service has not made, if any: not
    /// yet, or never, as it made another change of that version.
    fn early(&self, chunk: ChunkIdx) -> Option<&(NodeId, ChunkRecord)> {
        let c = &self.chunks()[chunk as usize];
        self.early.get(&chunk).filter(|(_, e)| {
            c.isr_ver < e.isr_ver || c.isr_ver == e.isr_ver && all(&c.replica_refs) != e.replicas
        })
    }

    fn has_source(&self, chunk: ChunkIdx) -> bool {
        let c = &self.chunks()[chunk as usize];
        c.isr_refs.iter().any(|r| self.current(*r))
    }

    fn chunks(&self) -> &[crate::meta::IdentityChunk] {
        &self.meta.volume(VOL).expect("volume").chunks
    }

    fn current(&self, r: ReplicaRef) -> bool {
        self.nodes[r.node as usize].store == r.store
    }

    fn observed(&self) -> BTreeMap<NodeId, (StoreId, StoreGeneration)> {
        (0..self.nodes.len() as NodeId)
            .map(|n| (n, self.nodes[n as usize].store))
            .map(|(n, store)| (n, (store, self.nodes[n as usize].generation)))
            .collect()
    }

    /// The chunks that can no longer reach their full replica set by themselves. A store that
    /// is gone deletes nothing, so each lost store keeps its release; and a move or replacement
    /// whose destination is lost cannot end. No such chunk holds up another.
    fn stuck(&self) -> BTreeSet<ChunkIdx> {
        // A move cannot drop its source while too few other replicas have their store, and no lost
        // store is replaced before the move ends.
        let held_up = |c: &crate::meta::IdentityChunk| {
            let mut left = all(&c.replica_refs);
            left.extend(c.moving_to);
            left.retain(|r| self.current(*r) && Some(*r) != c.moving_from);
            c.moving_to.is_some() && !c.replacement && left.len() < self.min_isr
        };
        let stuck = |c: &crate::meta::IdentityChunk| {
            held_up(c)
                || c.isr_refs.iter().filter(|r| self.current(**r)).count() < self.min_isr
                || c.moving_to.is_some_and(|to| !self.current(to))
                || c.released.iter().filter(|r| !self.current(**r)).count() >= MAX_RELEASED
        };
        (0..)
            .zip(self.chunks())
            .filter_map(|(i, c)| stuck(c).then_some(i))
            .collect()
    }

    // --- Network ---

    fn delay(&mut self) -> Time {
        if self.chaos && self.rng.pct(2) {
            self.rng.range(10 * MS, 600 * MS)
        } else {
            self.rng.range(50, MS)
        }
    }

    fn deliver_in_order(&mut self, target: u64, node: NodeId, up: bool, ev: Ev) {
        let delay = self.delay();
        let last = self.last_arrival.entry((target, node, up)).or_default();
        let at = (self.now + delay).max(*last + 1);
        *last = at;
        let delay = at - self.now;
        self.at(delay, ev);
    }

    fn call(&mut self, target: u64, epoch: Epoch, call: Call) {
        let delay = self.delay();
        self.at(
            delay,
            Ev::Call {
                target,
                epoch,
                call,
            },
        );
    }

    // --- Targets ---

    fn attach(&mut self, node: NodeId) {
        self.attach_as(node, Transition::Attach);
    }

    fn attach_as(&mut self, node: NodeId, t: Transition) {
        for chunk in 0..CHUNKS {
            if self.early(chunk).is_some() {
                self.betrayed.entry(chunk).or_insert(self.now);
            }
        }
        self.early.clear();
        let v = self.meta.transition(VOL, node, t).expect("attach");
        // The node's data plane has one target of the volume.
        self.end_targets(|rt| rt.node == node);
        let mut members = Membership::new(v.chunks.iter().map(|c| c.row()).collect());
        members.bugs = self.bugs.members;
        let view = view(v.epoch, node, self.min_isr, &members);
        let mut sm = Target::new(node, VOL, &view, TIMING, 2, self.now);
        sm.bugs = self.bugs.target;
        for (i, row) in members.rows().iter().enumerate() {
            sm.set_pending_initial(i as ChunkIdx, row.pending_initial);
        }
        let id = self.next_target;
        self.next_target += 1;
        let observed = self.observed();
        for (&n, &(store, _)) in &observed {
            sm.withhold(n, members.withheld(n, store));
        }
        self.targets.insert(
            id,
            Runtime {
                node,
                epoch: v.epoch,
                maintenance: v.hold == Hold::Maintenance,
                sm,
                members,
                observed,
                roles: BTreeMap::new(),
                busy: false,
                asked: Vec::new(),
                wake_at: None,
                ops: BTreeMap::new(),
            },
        );
        self.drain(id);
    }

    fn end_targets(&mut self, ends: impl Fn(&Runtime) -> bool) {
        self.targets.retain(|_, rt| !ends(rt));
    }

    /// Carries out what the target asks for, then advances a replacement: the engine's `drain`.
    fn drain(&mut self, id: u64) {
        while let Some(rt) = self.targets.get_mut(&id) {
            let out = rt.sm.take_output();
            let mut events = rt.sm.take_events();
            let all = events.len();
            events.retain(|e| !matches!(e, target::Event::ResyncSummary(_)));
            self.summaries += all - events.len();
            for e in &events {
                let (node, chunk, record) = match e {
                    target::Event::Adopted {
                        node,
                        chunk,
                        record,
                    } => (*node, chunk, record),
                    target::Event::Suspect {
                        node,
                        chunk,
                        reason,
                    } => {
                        let lied = self.quoted.iter().any(|(c, _)| c == chunk);
                        self.report.refuted += u32::from(reason.ends_with("the target ends"));
                        if reason.starts_with("it said") && !lied {
                            let why = format!("node {node} is suspected of chunk {chunk}");
                            self.failure.get_or_insert(why);
                        }
                        continue;
                    }
                    _ => continue,
                };
                self.report.adopted += 1;
                let ChunkRecord { isr_ver, .. } = *record;
                let key = (*chunk, isr_ver, record.replicas.clone(), record.isr.clone());
                // Made at a later epoch, by a target that deposed this one.
                if self.committed.get(&key).is_some_and(|&at| at >= rt.epoch) {
                    continue;
                }
                if self.quoted.contains(&(*chunk, record.clone())) {
                    self.report.early += 1;
                    self.early.insert(*chunk, (node, record.clone()));
                } else {
                    self.failure.get_or_insert(format!(
                        "adopted a record never committed: chunk {chunk} version {isr_ver} at epoch {}",
                        rt.epoch
                    ));
                }
            }
            if let Some(steps) = &mut self.steps {
                steps.push(super::step_hash(&(self.now, id, &out, &events), &mut rt.sm));
            }
            let bad = |r| super::check::resync_round(r).err();
            if let Some(error) = rt.sm.resync_rounds().find_map(bad) {
                self.failure.get_or_insert(error);
            }
            if rt.sm.is_deposed() {
                self.targets.remove(&id);
                return;
            }
            if out.is_empty() {
                break;
            }
            for o in out {
                self.output(id, o);
            }
        }
        let Some(rt) = self.targets.get_mut(&id) else {
            return;
        };
        if !rt.busy {
            let step = rt
                .members
                .next_step(self.min_isr, |n| rt.observed.get(&n).copied());
            if let Some(step) = step {
                rt.busy = true;
                rt.asked = match &step {
                    Step::Drop(changes) => changes.iter().map(|c| c.chunk).collect(),
                    Step::Start { chunk, .. } => vec![*chunk],
                };
                let epoch = rt.epoch;
                let call = match step {
                    Step::Drop(changes) => Call::Drop(changes),
                    Step::Start {
                        chunk,
                        expected_ver,
                        old,
                        new,
                        generation,
                    } => Call::Replace(ReplaceRequest {
                        vol: VOL,
                        chunk,
                        old,
                        new,
                        expected_ver,
                        expected_generation: generation,
                        operation: self.operation(),
                        profile: Profile::Ordinary,
                    }),
                };
                self.call(id, epoch, call);
            }
        }
        let now = self.now;
        if let Some(rt) = self.targets.get_mut(&id)
            && let Some(at) = rt.sm.next_wakeup(now).map(|t| t.max(now + 1))
            && rt.wake_at.is_none_or(|t| at < t)
        {
            rt.wake_at = Some(at);
            self.at(at - now, Ev::Wake { target: id });
        }
    }

    fn operation(&mut self) -> [u8; 16] {
        self.next_attempt += 1;
        let mut op = [1; 16];
        op[..8].copy_from_slice(&self.next_attempt.to_be_bytes());
        op
    }

    fn output(&mut self, id: u64, o: Output<Data>) {
        let Some(rt) = self.targets.get_mut(&id) else {
            return;
        };
        match o {
            Output::Send { to, msg } => {
                // §5: the target of the current epoch reads only from the service's ISR.
                if let Request::Read { chunk, .. } = msg.body
                    && let Some(v) = self.meta.volume(VOL).filter(|v| v.epoch == rt.epoch)
                    && !v.chunks[chunk as usize]
                        .isr_refs
                        .iter()
                        .any(|r| r.node == to)
                {
                    self.fail(format!("read of chunk {chunk} from {to}, out of the ISR"));
                    return;
                }
                let expected = matches!(msg.body, Request::Hello { .. }).then(|| {
                    self.newest.insert((id, to), msg.session);
                    rt.roles.insert(to, roles(&rt.members, &rt.sm, to));
                    rt.observed[&to]
                });
                self.deliver_in_order(
                    id,
                    to,
                    true,
                    Ev::ToReplica {
                        target: id,
                        to,
                        expected,
                        msg,
                    },
                );
            }
            Output::Meta { req, body } => {
                let epoch = rt.epoch;
                let call = match body {
                    MetaRequest::ChangeIsr { changes, .. } => {
                        let stores = |n| rt.observed.get(&n).map(|&(store, _)| store);
                        let changes = rt.members.name_changes(&changes, stores);
                        if changes.is_empty() {
                            return;
                        }
                        rt.sm.proposed(req, rt.members.proposals(epoch, &changes));
                        Call::Change { req, changes }
                    }
                    _ => {
                        self.call(id, epoch, Call::Nodes);
                        Call::Get { req }
                    }
                };
                self.call(id, epoch, call);
            }
            Output::Done { op, result } => {
                let Some(i) = rt.ops.remove(&op) else {
                    return;
                };
                let h = &mut self.history[i];
                match result {
                    OpResult::Written => {}
                    OpResult::Read(data) => h.read = data,
                    OpResult::Failed | OpResult::Unreadable => return,
                }
                h.ret = Some(self.now);
                self.check_success(i);
            }
        }
    }

    fn answered(&mut self, id: u64, answer: Answer) {
        let now = self.now;
        let Some(rt) = self.targets.get_mut(&id) else {
            return;
        };
        let (req, epoch, rows, applied) = match answer {
            Answer::Nodes(observed) => {
                rt.observed = observed;
                self.renew_sessions(id, BTreeSet::new());
                return;
            }
            Answer::Failed { req } => {
                if req.is_none() {
                    rt.busy = false;
                    rt.members.refuse(&std::mem::take(&mut rt.asked));
                }
                self.drain(id);
                return;
            }
            Answer::Rows {
                req,
                epoch,
                rows,
                applied,
            } => (req, epoch, rows, applied),
        };
        match req {
            Some(req) if !rt.sm.accepts_meta_reply(req) => return,
            // The engine reads the rows of an applied change only.
            None => {
                rt.busy = false;
                let asked = std::mem::take(&mut rt.asked);
                if rows.is_empty() {
                    rt.members.refuse(&asked);
                }
            }
            Some(_) if rows.len() == CHUNKS as usize => rt.members.retry_refused(),
            Some(_) => {}
        }
        if epoch == rt.epoch {
            for (chunk, row) in rows {
                if let Some(node) = rt.members.merge(chunk, row) {
                    rt.sm.require_full_copy(chunk, node);
                }
            }
        }
        if let Some(req) = req {
            let mut view = view(rt.epoch, rt.node, self.min_isr, &rt.members);
            view.epoch = epoch;
            let reply = match applied {
                true => MetaReply::Applied { vol: VOL, view },
                false => MetaReply::Rejected { vol: VOL, view },
            };
            rt.sm.on_meta(now, req, &reply);
        }
        // Grants are immutable: a session whose pending count or roles changed starts again.
        let mut again = BTreeSet::new();
        for (i, row) in rt.members.rows().iter().enumerate() {
            if rt.sm.pending_initial(i as ChunkIdx) != row.pending_initial {
                rt.sm
                    .set_pending_initial(i as ChunkIdx, row.pending_initial);
                again.extend(rt.roles.keys().copied());
            }
        }
        self.renew_sessions(id, again);
    }

    /// Opens again the sessions of `again`, and those whose roles changed.
    fn renew_sessions(&mut self, id: u64, mut again: BTreeSet<NodeId>) {
        let now = self.now;
        let Some(rt) = self.targets.get_mut(&id) else {
            return;
        };
        for (&n, &(store, _)) in &rt.observed {
            rt.sm.withhold(n, rt.members.withheld(n, store));
        }
        let stale = rt
            .roles
            .iter()
            .filter(|(n, held)| **held != roles(&rt.members, &rt.sm, **n));
        again.extend(stale.map(|(&n, _)| n));
        for n in again {
            rt.roles.remove(&n);
            rt.sm.rehello(now, n);
        }
        self.drain(id);
    }

    // --- The metadata service ---

    fn serve(&mut self, target: u64, epoch: Epoch, call: Call) {
        let silent = self.chaos && self.silent.get(&target).is_some_and(|&end| self.now < end)
            || (self.targets.get(&target)).is_some_and(|rt| self.apart(rt.node));
        if (self.unanswered)(&call) || silent || self.chaos && self.rng.pct(self.call_loss) {
            let req = match call {
                // The target's own timeout covers its requests.
                Call::Get { .. } | Call::Nodes | Call::Change { .. } => return,
                Call::Drop(_) | Call::Replace(_) => None,
            };
            let answer = Answer::Failed { req };
            self.at(TIMING.meta_timeout, Ev::Answered { target, answer });
            return;
        }
        let mut lost = (self.answer_lost)(&call);
        let before: Vec<_> = self.chunks().to_vec();
        let (req, named, changed) = match &call {
            Call::Nodes => {
                let answer = Answer::Nodes(self.observed());
                let delay = self.delay();
                self.at(delay, Ev::Answered { target, answer });
                return;
            }
            Call::Get { req } => (Some(*req), (0..CHUNKS).collect(), None),
            Call::Change { req, changes } => {
                let ok = self.commit(epoch, changes);
                let drops = ok && changes.iter().any(|c| c.replicas.is_some());
                if self.chaos && self.drop_silence > 0 && drops {
                    // The source has the time to delete its copy.
                    if self.relay_rng.pct(self.drop_silence) {
                        self.silent.insert(target, self.now + 3 * SEC);
                        lost = true;
                    }
                }
                (
                    Some(*req),
                    changes.iter().map(|c| c.chunk).collect(),
                    ok.then_some(changes),
                )
            }
            Call::Drop(changes) => {
                let ok = self.commit(epoch, changes);
                // The engine reads the rows of an applied change only.
                let chunks = changes.iter().map(|c| c.chunk).filter(|_| ok).collect();
                (None, chunks, ok.then_some(changes))
            }
            Call::Replace(r) => {
                let ok = self.meta.volume(VOL).is_some_and(|v| v.epoch == epoch)
                    && self.meta.replace_store(*r).is_ok();
                let chunks = if ok { vec![r.chunk] } else { Vec::new() };
                (None, chunks, None)
            }
        };
        for change in changed.iter().copied().flatten() {
            let old = &before[change.chunk as usize];
            self.check_change(change, &old.row());
        }
        for (c, old) in before.iter().enumerate() {
            let new = &self.meta.volume(VOL).expect("volume").chunks[c];
            for r in all(&new.released).difference(&all(&old.released)) {
                if self.forgotten.contains(&r.node) {
                    let why = format!("forgotten {r:?} has to delete chunk {c}");
                    self.failure.get_or_insert(why);
                }
                self.released_before.insert((c as ChunkIdx, *r));
                match old.replacement {
                    true => self.report.replaced += 1,
                    false => {
                        let state = self.meta.node_status(r.node).state;
                        self.report.moves += 1;
                        self.report.moved_off += u32::from(state == NodeState::Failed);
                    }
                }
            }
            for r in all(&new.replica_refs).difference(&all(&old.replica_refs)) {
                let back = self.released_before.contains(&(c as ChunkIdx, *r));
                self.report.returned += u32::from(back);
            }
        }
        let v = self.meta.volume(VOL).expect("volume");
        let answer = Answer::Rows {
            req,
            epoch: v.epoch,
            applied: changed.is_some() || matches!(call, Call::Get { .. }),
            rows: named
                .into_iter()
                .map(|c: ChunkIdx| (c, v.chunks[c as usize].row()))
                .collect(),
        };
        let delay = self.delay();
        let ev = Ev::Answered { target, answer };
        // An answer lost on the way leaves the caller not knowing.
        if lost || self.chaos && self.rng.pct(self.call_loss) {
            let answer = match req {
                Some(_) => return,
                None => Answer::Failed { req },
            };
            self.at(TIMING.meta_timeout, Ev::Answered { target, answer });
        } else {
            self.at(delay, ev);
        }
    }

    /// Applies ISR changes, and remembers the records they made.
    fn commit(&mut self, epoch: Epoch, changes: &[Change]) -> bool {
        let ok = self.meta.change_isr(VOL, epoch, changes);
        for change in changes.iter().filter(|_| ok) {
            let c = &self.chunks()[change.chunk as usize];
            let (replicas, isr) = (all(&c.replica_refs), all(&c.isr_refs));
            let key = (change.chunk, c.isr_ver, replicas, isr);
            self.committed.insert(key, epoch);
        }
        ok
    }

    // --- Replicas ---

    fn at_replica(
        &mut self,
        target: u64,
        to: NodeId,
        expected: Option<(StoreId, StoreGeneration)>,
        msg: ToReplica<Data>,
    ) {
        if self.broken.contains(&(target, to, msg.session)) {
            return;
        }
        if let Some((chunk, record)) = self.forge(target, to, &msg) {
            self.report.forged += 1;
            self.answer_not_held(target, to, (msg.epoch, msg.session, msg.req), chunk, record);
            return;
        }
        let mut lacks = None;
        let reply = match expected {
            Some(expected) => self.bootstrap(to, expected, &msg),
            None => (self.nodes[to as usize].replica).handle_observed(&msg, |action| {
                if let Action::NotHeld { chunk } = action {
                    lacks = Some(*chunk);
                }
            }),
        };
        if let Some(msg) = reply {
            let from = to;
            self.deliver_in_order(target, to, false, Ev::FromReplica { target, from, msg });
        }
        if let Some(chunk) = lacks {
            let lookup = Lookup {
                target,
                node: to,
                inc: self.nodes[to as usize].inc,
                epoch: msg.epoch,
                session: msg.session,
                req: msg.req,
                chunk,
            };
            let delay = self.relay_delay();
            self.at(delay, Ev::LookupHeader(lookup));
        }
    }

    /// One step of a lookup in ten is slow enough for the request to time out, or for a change to
    /// commit between two of them.
    fn relay_delay(&mut self) -> Time {
        if self.relay_rng.pct(10) {
            self.relay_rng.range(50 * MS, 600 * MS)
        } else {
            self.relay_rng.range(50, 2 * MS)
        }
    }

    fn looked_up(&mut self, l: Lookup, record: ChunkRecord) {
        let n = &self.nodes[l.node as usize];
        if n.inc == l.inc
            && n.replica.core.not_held(VOL, l.epoch, l.session, l.chunk)
            && !record.replicas.contains(&n.me(l.node))
        {
            self.report.not_held += 1;
            let of = (l.epoch, l.session, l.req);
            self.answer_not_held(l.target, l.node, of, l.chunk, record);
        }
    }

    fn answer_not_held(
        &mut self,
        target: u64,
        from: NodeId,
        (epoch, session, req): (Epoch, u64, u64),
        chunk: ChunkIdx,
        record: ChunkRecord,
    ) {
        let msg = FromReplica {
            vol: VOL,
            epoch,
            session,
            req,
            body: Response::NotHeld {
                chunk,
                sender: self.nodes[from as usize].me(from),
                record: Some(record),
            },
        };
        self.deliver_in_order(target, from, false, Ev::FromReplica { target, from, msg });
    }

    /// What the forging node answers this request with, if it forges: a record that no change
    /// made, or that its target may not take from it, or the open drop of itself, which its
    /// target adopts whether it is committed or not.
    fn forge(
        &mut self,
        target: u64,
        to: NodeId,
        msg: &ToReplica<Data>,
    ) -> Option<(ChunkIdx, ChunkRecord)> {
        let forger = self.forger.as_mut().filter(|f| f.node == to)?;
        let chunk = match msg.body {
            Request::Hello { .. } | Request::Heartbeat => return None,
            Request::Write { chunk, .. }
            | Request::Read { chunk, .. }
            | Request::BeginResync { chunk }
            | Request::Settle { chunk, .. }
            | Request::Copy { chunk, .. }
            | Request::Digest { chunk, .. }
            | Request::Mapped { chunk, .. }
            | Request::Discard { chunk, .. } => chunk,
        };
        let rt = self.targets.get(&target)?;
        if !forger.rng.pct(forger.pct) {
            return None;
        }
        let me = self.nodes[to as usize].me(to);
        let (open, closed) = rt.sm.known_proposals(chunk);
        let only_me =
            |p: &&Proposal| p.drops.contains(&me) && p.leaves.iter().all(|member| *member == me);
        let row = &rt.members.rows()[chunk as usize];
        let mut left = all(&row.replicas);
        left.remove(&me);
        let isr = left
            .iter()
            .copied()
            .filter(|_| forger.rng.pct(50))
            .collect();
        let mut kinds = vec![vec![ChunkRecord {
            epoch: rt.epoch,
            isr_ver: row.version + 1,
            replicas: left,
            isr,
        }]];
        let later = forger.rng.pct(50);
        let other_epoch = |p: &Proposal| ChunkRecord {
            epoch: if later { rt.epoch + 1 } else { rt.epoch - 1 },
            ..p.record.clone()
        };
        kinds.push(open.iter().filter(only_me).map(other_epoch).collect());
        kinds.push(
            closed
                .iter()
                .filter(only_me)
                .map(|p| p.record.clone())
                .collect(),
        );
        kinds.push(
            open.iter()
                .filter(|p| !only_me(p))
                .map(|p| p.record.clone())
                .collect(),
        );
        let own = open.iter().filter(only_me).map(|p| p.record.clone());
        match forger.quotes {
            Quotes::Never => {}
            Quotes::Too => kinds.push(own.clone().collect()),
            Quotes::Only => kinds = vec![own.clone().collect()],
        }
        kinds.retain(|records| !records.is_empty());
        if kinds.is_empty() {
            return None;
        }
        let kind = forger.rng.range(0, kinds.len() as u64 - 1) as usize;
        let i = forger.rng.range(0, kinds[kind].len() as u64 - 1) as usize;
        let record = kinds[kind].swap_remove(i);
        if own.clone().any(|r| r == record) {
            if forger.quotes == Quotes::Never {
                return None;
            }
            self.quoted.push((chunk, record.clone()));
        }
        Some((chunk, record))
    }

    /// Opens an identity session: every step is durable or answered at once here; the identity
    /// witnesses cover their delays.
    fn bootstrap(
        &mut self,
        node: NodeId,
        (store, generation): (StoreId, StoreGeneration),
        msg: &ToReplica<Data>,
    ) -> Option<FromReplica<Data>> {
        let Request::Hello { chunks } = &msg.body else {
            unreachable!("only a Hello names a store");
        };
        self.next_attempt += 1;
        let id = BootstrapId {
            process_generation: 1,
            connection_id: 1,
            attempt: self.next_attempt,
        };
        let hello = HelloIdentity {
            id,
            peer: ReplicaRef::new(node, store),
            expected: ReplicaRef::new(node, store),
            generation,
            first_epoch: 1,
            epoch: msg.epoch,
            session: msg.session,
            profile: Profile::Ordinary,
            legacy_incarnation: [0; 16],
            chunks: chunks.clone(),
            token_epoch: msg.epoch,
            token_first_epoch: 1,
        };
        let n = &mut self.nodes[node as usize];
        n.sessions += 1;
        n.last_session = n.sessions;
        n.boot.set_held(n.held.clone());
        n.boot.set_durable_fence(n.replica.core.fenced(VOL));
        let mut actions = n.boot.hello_accepted(hello.clone());
        while let Some(action) = actions.pop() {
            actions.extend(match action {
                BootstrapAction::OpenGrant { hello, .. } => {
                    match self.meta.open_grant_for(VOL, &hello) {
                        Ok(g) => n.boot.grant_opened(id, g.grant, g.digest, 0),
                        Err(_) => n.boot.cancel(id, "grant"),
                    }
                }
                BootstrapAction::ReadGrantPage { grant, .. } => {
                    let g = self.meta.grant(grant).expect("grant");
                    let page = GrantPage {
                        grant,
                        cursor: 0,
                        rows: g.rows.clone(),
                        next: g.rows.len() as u32,
                        complete: true,
                        digest: g.digest,
                    };
                    n.boot.grant_page(id, page)
                }
                BootstrapAction::FinishGrant { grant, .. } => {
                    let proof = self.meta.finish_grant(grant).expect("nothing changed");
                    n.boot.grant_finished(id, proof, n.replica.core.fenced(VOL))
                }
                BootstrapAction::DeleteEarlierIncarnation { action, .. } => {
                    n.boot.cleanup_done(id, action, true)
                }
                BootstrapAction::PersistFence {
                    session,
                    action,
                    epoch,
                    ..
                } => {
                    n.replica.core.raise_fence(VOL, epoch);
                    n.boot.fence_durable(id, action, epoch, session)
                }
                BootstrapAction::CreateAuthorizedChunk {
                    session,
                    action,
                    chunk,
                    role,
                    operation,
                    ..
                } => {
                    n.replica.create_chunk(VOL, chunk, BLOCKS).expect("create");
                    n.held.insert(chunk);
                    n.boot
                        .chunk_durable(id, action, chunk, role, operation, session)
                }
                BootstrapAction::CompleteInitialReplicas {
                    action,
                    operation,
                    rows,
                    ..
                } => {
                    let done =
                        self.meta
                            .complete_initial(VOL, hello.expected, operation, &rows, true);
                    let ok = done.is_ok_and(|rows| {
                        rows.iter().all(|r| {
                            matches!(r, InitialResult::Applied | InitialResult::AlreadyEarned)
                        })
                    });
                    n.boot.initial_completed(id, action, ok)
                }
                BootstrapAction::FencedIdentity {
                    session, allowed, ..
                } => {
                    let allowed = allowed.into_iter().map(|row| (row.chunk, row)).collect();
                    n.replica.core.install_session(VOL, session, allowed);
                    return Some(FromReplica {
                        vol: VOL,
                        epoch: msg.epoch,
                        session: msg.session,
                        req: msg.req,
                        body: Response::Fenced {
                            uncertain: n.replica.core.report(VOL),
                        },
                    });
                }
                BootstrapAction::Refused { .. } => Vec::new(),
                BootstrapAction::CancelGrant { grant, .. } => {
                    self.meta.cancel_grant(grant);
                    Vec::new()
                }
            });
        }
        None
    }

    // --- Released copies ---

    fn sweep_delay(&mut self) -> Time {
        if self.chaos && self.rng.pct(25) {
            self.rng.range(SEC, 6 * SEC)
        } else {
            self.delay()
        }
    }

    fn sweep(&mut self, node: NodeId) {
        self.at(SEC, Ev::Sweep { node });
        let unreachable = self.unreachable(node);
        let n = &mut self.nodes[node as usize];
        if n.sweeping || unreachable {
            return;
        }
        n.sweeping = true;
        let (inc, me, sessions) = (n.inc, n.me(node), n.sessions);
        let v = self.meta.volume(VOL).expect("volume");
        let listed = Listed {
            epoch: v.epoch,
            sessions,
        };
        let chunks = (0..CHUNKS)
            .zip(&v.chunks)
            .filter(|(_, c)| c.released.contains(&me))
            .map(|(i, c)| (i, c.revision))
            .collect();
        let delay = self.sweep_delay();
        let ev = Ev::Listed {
            node,
            inc,
            listed,
            chunks,
        };
        self.at(delay, ev);
    }

    fn listed(&mut self, node: NodeId, inc: u64, listed: Listed, chunks: Vec<(ChunkIdx, u64)>) {
        let apart = self.apart(node);
        let n = &mut self.nodes[node as usize];
        if n.inc != inc {
            return;
        }
        if apart {
            // The list does not arrive.
            n.sweeping = false;
            return;
        }
        let me = n.me(node);
        let here = Here {
            last_session: n.last_session,
            starting: false,
            fence: n.replica.core.fenced(VOL),
        };
        let allowed = self.bugs.delete_by_old_listing || may_delete(listed, here).is_ok();
        if chunks.is_empty() || !allowed {
            self.report.kept += u32::from(!chunks.is_empty());
            n.sweeping = false;
            return;
        }
        for &(chunk, _) in &chunks {
            if !n.held.remove(&chunk) {
                continue;
            }
            n.replica.remove_chunk(VOL, chunk);
            self.report.deleted += 1;
            let c = &self.meta.volume(VOL).expect("volume").chunks[chunk as usize];
            if c.replica_refs.contains(&me) || c.moving_to == Some(me) {
                let why = format!("node {node} deleted its copy of chunk {chunk}, in use: {c:?}");
                self.failure.get_or_insert(why);
            }
        }
        // The node may give up on a confirmation that still arrives, much later.
        let delay = self.sweep_delay();
        self.at(delay, Ev::Confirm { store: me, chunks });
        self.at(delay.min(SEC), Ev::SweepEnds { node, inc });
    }

    // --- Clients, faults and the failover controller ---

    fn client(&mut self) {
        if self.chaos {
            let delay = self.rng.range(5 * MS, 60 * MS);
            self.at(delay, Ev::Client);
        }
        let clients = self.targets.iter().filter(|(_, rt)| !rt.maintenance);
        let ids: Vec<u64> = clients.map(|(&id, _)| id).collect();
        if ids.is_empty() {
            return;
        }
        let id = self.rng.pick(&ids);
        if self.targets[&id].ops.len() >= 4 {
            return;
        }
        let chunk = self.rng.range(0, u64::from(CHUNKS) - 1) as ChunkIdx;
        let start = self.rng.range(0, u64::from(BLOCKS) - 1) as Block;
        let len = self.rng.range(1, u64::from(BLOCKS - start).min(3)) as Block;
        let ext = Extent::new(start, len);
        let crowded = ext.blocks().any(|b| {
            let on = |h: &&Hist| h.chunk == chunk && h.ext.contains(b);
            self.history.iter().filter(on).count() >= MAX_BLOCK_OPS
        });
        if !crowded {
            let write = self.rng.pct(55);
            self.submit(id, chunk, ext, write);
        }
    }

    fn submit(&mut self, id: u64, chunk: ChunkIdx, ext: Extent, write: bool) {
        let op = self.next_op;
        self.next_op += 1;
        let value = write.then(|| {
            self.next_value += 1;
            self.next_value
        });
        let rt = self.targets.get_mut(&id).expect("target");
        rt.ops.insert(op, self.history.len());
        self.history.push(Hist {
            invoke: self.now,
            ret: None,
            chunk,
            ext,
            write: value,
            read: Vec::new(),
        });
        let kind = match value {
            Some(v) => Op::Write {
                chunk,
                ext,
                data: vec![v; ext.len as usize],
            },
            None => Op::Read { chunk, ext },
        };
        rt.sm.submit(self.now, op, kind);
        self.drain(id);
    }

    /// Whether the store of `node` may be lost: every chunk keeps enough good copies. Most
    /// runs also spare what the run could not recover from by itself ([`World::stuck`]).
    fn may_lose(&self, node: NodeId) -> bool {
        let me = self.nodes[node as usize].me(node);
        let spare = self.spare;
        self.chunks().iter().all(|c| {
            let gone = |r: &ReplicaRef| *r == me || !self.current(*r);
            let good = c.isr_refs.iter().filter(|r| !gone(r)).count();
            let named = all(&c.replica_refs);
            let releases = named.union(&all(&c.released)).filter(|r| gone(r)).count();
            good >= self.min_isr
                && c.initial_pending.is_empty()
                && !(spare && (c.moving_to == Some(me) || releases >= MAX_RELEASED))
        })
    }

    fn fault(&mut self) {
        if !self.chaos {
            return;
        }
        let delay = self.rng.range(100 * MS, 900 * MS);
        self.at(delay, Ev::Fault);
        let node = self.rng.range(0, self.nodes.len() as u64 - 1) as NodeId;
        match self.rng.range(0, 99) {
            // It loses nothing, starts nothing and registers nothing until it is back.
            0..30 | 55..65 if self.unreachable(node) => {}
            0..20 => {
                if self.may_lose(node) {
                    let old = self.take_store(node);
                    // In runs with a forging node only, which draw for it.
                    if self.forger.is_some() && self.relay_rng.pct(50) {
                        self.away.insert(node, old);
                        let delay = self.relay_rng.range(100 * MS, 4 * SEC);
                        self.at(delay, Ev::Returned { node });
                    }
                }
            }
            20..30 => self.restart(node),
            30..55 => {
                let ids: Vec<u64> = self.targets.keys().copied().collect();
                if !ids.is_empty() {
                    let id = self.rng.pick(&ids);
                    self.disconnect(id, node);
                }
            }
            55..65 => self.attach(node),
            _ => {
                let chunk = self.rng.range(0, u64::from(CHUNKS) - 1) as ChunkIdx;
                let from = self.chunks()[chunk as usize].replica_refs.clone();
                let mut from = self.rng.pick(&from);
                // A forging node matters most while it is moved away.
                let forged = self.forger.as_ref().map(|f| f.node);
                let forged = forged.map(|n| self.nodes[n as usize].me(n));
                if let Some(me) =
                    forged.filter(|me| self.chunks()[chunk as usize].replica_refs.contains(me))
                {
                    from = me;
                }
                // Often back to a node that released its copy.
                let back = (self.released_before.iter())
                    .filter(|(c, r)| *c == chunk && self.current(*r))
                    .map(|(_, r)| r.node)
                    .next_back();
                let node = back.filter(|_| self.rng.pct(50)).unwrap_or(node);
                let to = self.nodes[node as usize].me(node);
                let operation = self.operation();
                let _ = self.meta.begin_move(VOL, chunk, from, to, operation);
            }
        }
    }

    fn restart(&mut self, node: NodeId) {
        let n = &mut self.nodes[node as usize];
        n.inc += 1;
        n.sweeping = false;
        n.replica.restart();
        if n.held.is_empty() {
            // The store keeps a volume's fence with its chunks.
            n.replica.core.remove_volume(VOL);
            n.replica.core.set_chunk_blocks(VOL, BLOCKS);
        }
        n.boot = Bootstrap::new(n.store, n.generation);
        n.boot.bugs = self.bugs.replica;
        self.end_targets(|rt| rt.node == node);
    }

    /// The connection of the current session breaks: what is under way on it is lost, and the
    /// node answers no more on it.
    fn disconnect(&mut self, id: u64, node: NodeId) {
        if let Some(&session) = self.newest.get(&(id, node)) {
            self.broken.insert((id, node, session));
        }
    }

    fn lose(&mut self, node: NodeId) {
        self.report.losses += 1;
        let old = &self.nodes[node as usize];
        let n = Node::blank(node, old.generation + 1, old.inc + 1, &self.bugs);
        let generation = self.meta.register_store(node, n.store).expect("register");
        assert_eq!(generation, n.generation);
        self.nodes[node as usize] = n;
        self.end_targets(|rt| rt.node == node);
        for chunk in 0..CHUNKS {
            if !self.has_source(chunk) {
                self.no_source.entry(chunk).or_insert(self.now);
            }
        }
    }

    fn controller(&mut self) {
        self.at(SEC, Ev::Controller);
        let epoch = self.meta.volume(VOL).expect("volume").epoch;
        let runs = |rt: &Runtime| rt.epoch == epoch && !self.unreachable(rt.node);
        if !self.targets.values().any(runs) {
            let node = self.rng.range(0, self.nodes.len() as u64 - 1) as NodeId;
            if !self.unreachable(node) {
                self.attach(node);
            }
        }
    }

    // --- Node states ---

    fn apart(&self, node: NodeId) -> bool {
        (self.states.as_ref()).is_some_and(|s| s.apart.contains(&node))
    }

    fn down(&self, node: NodeId) -> bool {
        (self.states.as_ref()).is_some_and(|s| s.down.contains(&node))
    }

    fn unreachable(&self, node: NodeId) -> bool {
        self.apart(node) || self.down(node)
    }

    /// Whether a message between a target and a node is lost. A node that is cut off still
    /// reaches itself, but opens no session: that takes a grant.
    fn severed(&self, target: u64, node: NodeId, hello: bool) -> bool {
        let from = self.targets.get(&target).map(|rt| rt.node);
        self.down(node)
            || if from == Some(node) {
                hello && self.apart(node)
            } else {
                self.apart(node) || from.is_some_and(|n| self.apart(n))
            }
    }

    /// Changes a node's state, which must leave the volume as it was.
    fn node_transition(&mut self, node: NodeId, t: NodeTransition) -> bool {
        let before = self.meta.volume(VOL).cloned();
        let applied = self.meta.node_transition(node, t).is_ok();
        if self.meta.volume(VOL) != before.as_ref() {
            self.fail(format!(
                "a node's state changed a record: {t:?} of node {node}"
            ));
        }
        applied
    }

    fn heartbeats(&mut self) {
        self.at(500 * MS, Ev::Heartbeats);
        for node in 0..self.nodes.len() as NodeId {
            if !self.unreachable(node) {
                self.node_transition(node, NodeTransition::Heartbeat);
                let states = self.states.as_mut().expect("states");
                states.last_heartbeat.insert(node, self.now);
                continue;
            }
            let states = self.states.as_ref().expect("states");
            let last = states.last_heartbeat.get(&node).copied().unwrap_or(0);
            if self.now > last + ALIVE {
                self.node_transition(node, NodeTransition::Lapse);
                self.node_transition(node, NodeTransition::Missing);
            }
            if self.now > last + ALIVE + WAIT {
                let failed = self.node_transition(node, NodeTransition::Timeout);
                self.report.timeouts += u32::from(failed);
            }
        }
    }

    fn change_states(&mut self) {
        if !self.chaos {
            return;
        }
        let last = self.nodes.len() as u64 - 1;
        let states = self.states.as_mut().expect("states");
        let rng = &mut states.rng;
        let delay = rng.range(50 * MS, 600 * MS);
        let node = rng.range(0, last) as NodeId;
        let what = rng.range(0, 99);
        let stops = rng.pct(50);
        let back = rng.range(200 * MS, 6 * SEC);
        self.at(delay, Ev::States);
        self.forget_too_soon(node);
        match what {
            0..15 if !self.unreachable(node) => {
                self.at(back, Ev::Heal { node });
                if stops {
                    self.restart(node);
                }
                let states = self.states.as_mut().expect("states");
                let set = if stops {
                    &mut states.down
                } else {
                    &mut states.apart
                };
                set.insert(node);
            }
            15..35 => {
                if self.node_transition(node, NodeTransition::Fail) {
                    let count = if self.down(node) {
                        &mut self.report.failed_down
                    } else if self.apart(node) {
                        &mut self.report.failed_apart
                    } else {
                        &mut self.report.failed_alive
                    };
                    *count += 1;
                }
            }
            35..50 => {
                let admitted = self.node_transition(node, NodeTransition::Admit);
                self.report.admitted += u32::from(admitted);
            }
            50..90 => self.move_off_a_failed_node(node),
            90.. if !self.unreachable(node) => self.maintain(node, stops),
            _ => {}
        }
    }

    /// Checks the records themselves, whatever the request was answered: each new move and each new
    /// mark, by the state the node has as it is recorded.
    fn check_node_records(&mut self) {
        for chunk in 0..CHUNKS {
            let c = &self.chunks()[chunk as usize];
            let Some(to) = c.moving_to.filter(|_| !c.replacement) else {
                continue;
            };
            let operation = c.move_operation;
            if self.moves_seen.insert(chunk, operation) != Some(operation)
                && self.meta.node_status(to.node).state == NodeState::Failed
            {
                self.fail(format!(
                    "chunk {chunk} has a move recorded to failed {to:?}"
                ));
            }
        }
        for node in 0..self.nodes.len() as NodeId {
            if !self.meta.is_forgotten(node) || !self.marks_seen.insert(node) {
                continue;
            }
            let status = self.meta.node_status(node);
            if status.state != NodeState::Failed {
                self.fail(format!("node {node} is marked forgotten, and not failed"));
            }
            if status.alive {
                self.fail(format!("node {node} is marked forgotten, and alive"));
            }
        }
    }

    /// An administrator's mistake: a node is to be forgotten that is alive or not failed. A node gone
    /// for good is [`forgotten_node`]'s: here every node comes back.
    fn forget_too_soon(&mut self, node: NodeId) {
        let status = self.meta.node_status(node);
        if status.state != NodeState::Failed || status.alive {
            let _ = self.meta.forget(node);
            self.report.refused_forgets += 1;
        }
    }

    /// What the rebuild asks, for some chunk; the destination may be failed too.
    fn move_off_a_failed_node(&mut self, to: NodeId) {
        let failed = |n: NodeId| self.meta.node_status(n).state == NodeState::Failed;
        let lost: Vec<_> = (0..)
            .zip(self.chunks())
            .flat_map(|(i, c)| c.replica_refs.iter().map(move |r| (i, *r)))
            .filter(|(_, r)| failed(r.node))
            .collect();
        if lost.is_empty() {
            return;
        }
        let refused = failed(to);
        let (chunk, from) = self.states.as_mut().expect("states").rng.pick(&lost);
        let to = self.nodes[to as usize].me(to);
        let operation = self.operation();
        let asked = self.meta.begin_move(VOL, chunk, from, to, operation);
        self.check_node_records();
        if refused && asked.is_ok() {
            self.fail(format!("chunk {chunk} moves to {to:?}, which is failed"));
        }
        self.report.refused_moves += u32::from(refused);
    }

    fn heal(&mut self, node: NodeId) {
        let states = self.states.as_mut().expect("states");
        states.down.remove(&node);
        states.apart.remove(&node);
    }

    /// The client goes, and `node` gets a maintenance target. The client's target may still run.
    fn maintain(&mut self, node: NodeId, detached: bool) {
        let v = self.meta.volume(VOL).expect("volume");
        if let Some(target) = v.target.filter(|_| v.hold == Hold::Unmarked) {
            if detached {
                self.end_targets(|rt| rt.node == target);
            }
            let unheld = self.meta.transition(VOL, target, Transition::Unhold);
            unheld.expect("held by its target");
        }
        let asked = (self.meta).transition(VOL, node, Transition::AttachMaintenance);
        asked.expect("not held");
        self.attach_as(node, Transition::StartMaintenance);
        self.report.maintenance += 1;
    }

    // --- The run ---

    fn step(&mut self) {
        let ((at, _), ev) = self.queue.pop_first().expect("periodic events");
        self.now = at;
        match ev {
            Ev::ToReplica { to, .. } if self.cut.contains(&to) => {}
            // What follows on a connection that lost a message does not arrive either.
            Ev::ToReplica {
                target,
                to,
                expected,
                ref msg,
            } if self.severed(target, to, expected.is_some()) => {
                self.broken.insert((target, to, msg.session));
            }
            Ev::FromReplica {
                target,
                from,
                ref msg,
            } if self.severed(target, from, false) => {
                self.broken.insert((target, from, msg.session));
            }
            Ev::ToReplica {
                target,
                to,
                expected,
                msg,
            } => self.at_replica(target, to, expected, msg),
            Ev::FromReplica { target, from, msg } => {
                if self.broken.contains(&(target, from, msg.session)) {
                    return;
                }
                if let Some(rt) = self.targets.get_mut(&target) {
                    rt.sm.on_reply(at, from, &msg);
                    self.drain(target);
                }
            }
            Ev::Call {
                target,
                epoch,
                call,
            } => self.serve(target, epoch, call),
            Ev::Answered { target, answer } => self.answered(target, answer),
            Ev::Wake { target } => {
                if let Some(rt) = self.targets.get_mut(&target) {
                    rt.wake_at = None;
                    rt.sm.tick(at);
                    self.drain(target);
                }
            }
            Ev::LookupHeader(l) | Ev::LookupChunk { lookup: l, .. } if self.apart(l.node) => {}
            Ev::LookupHeader(lookup) => {
                let epoch = self.meta.volume(VOL).expect("volume").epoch;
                let delay = self.relay_delay();
                self.at(delay, Ev::LookupChunk { lookup, epoch });
            }
            Ev::LookupChunk { lookup, epoch } => {
                let c = &self.chunks()[lookup.chunk as usize];
                let record = ChunkRecord {
                    epoch,
                    isr_ver: c.isr_ver,
                    replicas: all(&c.replica_refs),
                    isr: all(&c.isr_refs),
                };
                let delay = self.relay_delay();
                self.at(delay, Ev::LookedUp { lookup, record });
            }
            Ev::LookedUp { lookup, record } => self.looked_up(lookup, record),
            Ev::Client => self.client(),
            Ev::Fault => self.fault(),
            Ev::Returned { node } => {
                if let Some(old) = self.away.remove(&node) {
                    self.put_back(node, old).expect("a store registers");
                    for chunk in 0..CHUNKS {
                        if self.has_source(chunk) {
                            self.no_source.remove(&chunk);
                        }
                    }
                    self.report.back += 1;
                }
            }
            Ev::Controller => self.controller(),
            Ev::Sweep { node } => self.sweep(node),
            Ev::Listed {
                node,
                inc,
                listed,
                chunks,
            } => self.listed(node, inc, listed, chunks),
            Ev::Confirm { store, chunks } => {
                for (chunk, revision) in chunks {
                    self.meta.confirm_release(VOL, chunk, store, revision);
                }
            }
            Ev::Heartbeats => self.heartbeats(),
            Ev::States => self.change_states(),
            Ev::Heal { node } => self.heal(node),
            Ev::SweepEnds { node, inc } => {
                let n = &mut self.nodes[node as usize];
                if n.inc == inc {
                    n.sweeping = false;
                }
            }
        }
    }

    fn run_until(&mut self, end: Time) -> Result<(), String> {
        while self.now < end {
            self.step();
            self.check_node_records();
            if let Some(why) = self.failure.take() {
                return Err(why);
            }
        }
        Ok(())
    }

    fn check_settled(&self, stuck: &BTreeSet<ChunkIdx>) -> Result<(), String> {
        for (i, c) in self.chunks().iter().enumerate() {
            let chunk = i as ChunkIdx;
            if stuck.contains(&chunk) {
                continue;
            }
            let bad = |why: &str| Err(format!("chunk {i} {why} after settling: {c:?}"));
            if c.moving_to.is_some() {
                return bad("still moves");
            }
            if c.isr_refs.len() != RF || !c.isr_refs.iter().all(|r| self.current(*r)) {
                return bad("lacks replicas");
            }
            if c.released.iter().any(|r| self.current(*r)) {
                return bad("still releases a copy");
            }
            for (n, node) in self.nodes.iter().enumerate() {
                if self.forgotten.contains(&(n as NodeId)) {
                    continue;
                }
                let named = c.replica_refs.contains(&node.me(n as NodeId));
                if node.held.contains(&chunk) != named {
                    return bad(&format!("is held by node {n} or not, unlike its record,"));
                }
            }
            for b in 0..BLOCKS {
                let of = |r: &ReplicaRef| self.nodes[r.node as usize].replica.block(VOL, chunk, b);
                let values: BTreeSet<_> = c.isr_refs.iter().map(of).collect();
                if values.len() != 1 && !self.betrayed.contains_key(&chunk) {
                    return bad(&format!("block {b} differs between replicas: {values:?}"));
                }
            }
        }
        Ok(())
    }

    fn check_history(&self) -> Result<(), String> {
        for chunk in 0..CHUNKS {
            let end = self.betrayed.get(&chunk).copied().unwrap_or(Time::MAX);
            let ret = |h: &Hist| h.ret.filter(|&at| at < end);
            for b in 0..BLOCKS {
                let ops: Vec<COp> = self
                    .history
                    .iter()
                    .filter(|h| h.chunk == chunk && h.ext.contains(b))
                    .filter(|h| h.invoke < end && (h.write.is_some() || ret(h).is_some()))
                    .map(|h| COp {
                        invoke: h.invoke,
                        ret: ret(h).unwrap_or(Time::MAX),
                        kind: match h.write {
                            Some(v) => CKind::Write(v),
                            None => CKind::Read(h.read[(b - h.ext.start) as usize]),
                        },
                        optional: ret(h).is_none(),
                    })
                    .collect();
                check_register(&ops).map_err(|e| format!("chunk {chunk} block {b}: {e}"))?;
            }
        }
        Ok(())
    }

    fn run(mut self) -> Result<Report, String> {
        if self.chaos {
            self.run_until(CHAOS)?;
        }
        self.chaos = false;
        self.forger = None;
        if let Some(states) = &mut self.states {
            states.down.clear();
            states.apart.clear();
            let v = self.meta.volume(VOL).expect("volume");
            if let Some(node) = v.target.filter(|_| v.hold != Hold::Unmarked) {
                self.attach(node);
            }
        }
        self.run_until(CHAOS + SETTLE)?;
        let stuck = self.stuck();
        self.report.stuck = stuck.len() as u32;
        let epoch = self.meta.volume(VOL).expect("volume").epoch;
        let id = *self
            .targets
            .iter()
            .find(|(_, rt)| rt.epoch == epoch)
            .ok_or("no target after settling")?
            .0;
        let first = self.history.len();
        for chunk in 0..CHUNKS {
            self.submit(id, chunk, Extent::new(0, BLOCKS), false);
        }
        self.run_until(CHAOS + SETTLE + 5 * SEC)?;
        self.check_history()?;
        let unread = |h: &&Hist| h.ret.is_none() && !stuck.contains(&h.chunk);
        if let Some(h) = self.history[first..].iter().find(unread) {
            return Err(format!(
                "the final read of chunk {} did not complete",
                h.chunk
            ));
        }
        self.check_settled(&stuck)?;
        Ok(self.report)
    }
}

fn view(epoch: Epoch, target: NodeId, min_isr: usize, members: &Membership) -> VolumeMeta {
    VolumeMeta {
        epoch,
        target: Some(target),
        hold: Hold::Unmarked,
        min_isr,
        blocks_per_chunk: BLOCKS,
        chunks: members.rows().iter().map(Row::view).collect(),
    }
}

fn roles(members: &Membership, sm: &Target<Data>, node: NodeId) -> BTreeMap<ChunkIdx, Role> {
    (0..CHUNKS)
        .zip(members.rows())
        .filter(|(i, _)| !sm.is_withheld(node, *i))
        .filter_map(|(i, row)| Some((i, row.role(node)?)))
        .collect()
}

pub fn run_seed(seed: u64, bugs: Bugs) -> Result<Report, String> {
    World::new(seed, bugs).run()
}

/// A random run with a forging node, whose target often hears nothing from the service.
pub fn run_forged(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::new(seed, bugs);
    let mut rng = Rng::new(seed ^ 0xF0_26E5);
    let node = rng.range(0, w.nodes.len() as u64 - 1) as NodeId;
    w.forger = Some(Forger {
        node,
        pct: 10,
        quotes: Quotes::Too,
        rng,
    });
    w.call_loss = 30;
    w.drop_silence = 20;
    w.run()
}

/// A random run whose nodes stop, are cut off, fail and are admitted (docs/issues/45).
pub fn run_states(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::new(seed, bugs);
    w.states = Some(States {
        rng: Rng::new(seed ^ 0x57A7_E500),
        down: BTreeSet::new(),
        apart: BTreeSet::new(),
        last_heartbeat: BTreeMap::new(),
    });
    w.at(0, Ev::Heartbeats);
    w.at(3 * SEC, Ev::States);
    w.run()
}

/// Scripted runs: orders of events that a random run seldom has. Each settles and is checked as
/// a random one.
impl World {
    fn scripted(seed: u64, bugs: Bugs) -> Result<Self, String> {
        let mut w = World::calm(seed, bugs);
        w.run_until(3 * SEC)?;
        Ok(w)
    }

    fn calm(seed: u64, bugs: Bugs) -> Self {
        let mut w = World::placed(Rng::new(seed), bugs, 5, 1, [0; CHUNKS as usize]);
        w.chaos = false;
        w
    }

    fn wait(&mut self, what: &str, until: impl Fn(&Self) -> bool) -> Result<(), String> {
        let end = self.now + 5 * SEC;
        while !until(self) {
            if self.now > end {
                return Err(format!("{what}: not within 5 s"));
            }
            self.run_until(self.now + 1)?;
        }
        Ok(())
    }

    /// The node loses its store, which is returned as it was.
    fn take_store(&mut self, node: NodeId) -> Node {
        let n = &self.nodes[node as usize];
        let blank = Node::blank(node, n.generation, n.inc, &self.bugs);
        let old = std::mem::replace(&mut self.nodes[node as usize], blank);
        self.lose(node);
        old
    }

    /// The node starts again with a store it had before.
    fn put_back(&mut self, node: NodeId, mut old: Node) -> Result<(), String> {
        old.generation = self.meta.register_store(node, old.store)?;
        old.inc = self.nodes[node as usize].inc + 1;
        old.sweeping = false;
        old.replica.restart();
        old.boot = Bootstrap::new(old.store, old.generation);
        old.boot.bugs = self.bugs.replica;
        self.nodes[node as usize] = old;
        self.end_targets(|rt| rt.node == node);
        Ok(())
    }

    fn break_links(&mut self, node: NodeId) {
        let ids: Vec<u64> = self.targets.keys().copied().collect();
        for id in ids {
            self.disconnect(id, node);
        }
    }

    /// The service applies a request for this ISR of chunk 0, and no answer arrives.
    fn shrink(&mut self, isr: Vec<ReplicaRef>) -> Result<(), String> {
        let change = Change {
            chunk: 0,
            expected_ver: self.chunks()[0].isr_ver,
            isr,
            replicas: None,
            operation: None,
        };
        let epoch = self.meta.volume(VOL).expect("volume").epoch;
        if !self.commit(epoch, &[change]) {
            return Err("the shrink was refused".into());
        }
        Ok(())
    }

    /// The service answers again, and `away`, the only copy of chunk 0, returns.
    fn only_copy_stays(mut self, away: ReplicaRef) -> Result<Report, String> {
        self.run_until(self.now + 3 * SEC)?;
        self.unanswered = |_| false;
        self.run_until(self.now + 10 * SEC)?;
        if !self.in_isr(0, away) {
            return Err("the only copy left the ISR".into());
        }
        self.cut.clear();
        self.run()
    }

    fn in_isr(&self, chunk: ChunkIdx, r: ReplicaRef) -> bool {
        self.chunks()[chunk as usize].isr_refs.contains(&r)
    }

    /// Moves chunk 0's replica from `from` to `to`, until `from` is released.
    fn moves(&mut self, from: NodeId, to: NodeId) -> Result<(), String> {
        let (from, to) = (
            self.nodes[from as usize].me(from),
            self.nodes[to as usize].me(to),
        );
        let operation = self.operation();
        self.meta
            .begin_move(VOL, 0, from, to, operation)
            .map_err(|e| format!("move: {e}"))?;
        self.wait("the move", |w| w.chunks()[0].released.contains(&from))
    }
}

/// Nodes with a replica of chunk 0 of a scripted run, not the target's, and without one.
const HOLDER: NodeId = 1;
const SPARE: NodeId = 4;

/// A node cannot be reached before it has made its first copies. Its chunks serve nothing until
/// it has, and everything once it can be reached.
pub fn first_copies_missing(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::calm(seed, bugs);
    w.cut.insert(HOLDER);
    w.run_until(3 * SEC)?;
    if w.chunks()[0].initial_pending.is_empty() {
        return Err("the first copies were made without their node".into());
    }
    w.cut.clear();
    w.run()
}

/// The initial copies of chunks 0 and 1 stay pending on a node that cannot be reached, and
/// another node fails. Chunk 2 does not name the first node: it goes on without the other.
pub fn failure_beside_missing_copies(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::calm(seed, bugs);
    w.cut.insert(HOLDER);
    w.run_until(3 * SEC)?;
    let c = &w.chunks()[2];
    if !c.initial_pending.is_empty() || c.isr_refs.iter().any(|r| r.node == HOLDER) {
        return Err(format!("chunk 2 is not apart: {c:?}"));
    }
    let target = w.targets.values().next_back().expect("a target").node;
    let other = c.isr_refs.iter().find(|r| r.node != target);
    let other = *other.expect("a member");
    w.cut.insert(other.node);
    w.break_links(other.node);
    w.wait("the shrink of chunk 2", |w| !w.in_isr(2, other))?;
    w.cut.clear();
    w.run()
}

/// Of the two members left of chunk 0, one cannot be reached and then the other loses its store,
/// under a target on a third node. The copy out of reach is the only one: it stays a member.
pub fn loss_beside_an_unreachable_member(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, away, lost) = two_left(seed, bugs)?;
    // The target decides to remove it, but gets no answer.
    w.run_until(w.now + SEC)?;
    w.lose(lost.node);
    w.only_copy_stays(away)
}

/// The same, but a new target decides at its takeover to go on without the unreachable member,
/// before the other loses its store.
pub fn loss_after_a_takeover_removal(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, away, lost) = two_left(seed, bugs)?;
    w.attach(SPARE);
    w.run_until(w.now + 10 * SEC)?;
    w.lose(lost.node);
    w.only_copy_stays(away)
}

/// Again the same, but the other member returns and the lost store is put back; then the request
/// that left out the latter, delayed until now, commits, and its answer is lost.
pub fn delayed_removal_commits(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, away, lost) = two_left(seed, bugs)?;
    w.run_until(w.now + SEC)?;
    // No replacement begins, so the old store will do when it returns.
    w.unanswered = |call| matches!(call, Call::Change { .. } | Call::Replace(_));
    let old = w.take_store(lost.node);
    w.run_until(w.now + SEC)?;
    w.cut.clear();
    w.run_until(w.now + 2 * SEC)?;
    w.put_back(lost.node, old)?;
    w.run_until(w.now + 2 * SEC)?;
    w.shrink(vec![lost])?;
    let id = *w.targets.keys().next_back().expect("a target");
    for block in 0..BLOCKS {
        w.submit(id, 0, Extent::new(block, 1), false);
    }
    w.run_until(w.now + 100 * MS)?;
    if w.in_isr(0, away) {
        return Err("the delayed request did not commit".into());
    }
    w.unanswered = |_| false;
    w.run()
}

/// Chunk 0 with two members left, under a target on a third node whose ISR changes get no
/// answer: the first member cannot be reached any more, the second is still there.
fn two_left(seed: u64, bugs: Bugs) -> Result<(World, ReplicaRef, ReplicaRef), String> {
    let mut w = World::scripted(seed, bugs)?;
    let isr = w.chunks()[0].isr_refs.clone();
    let left: Vec<ReplicaRef> = isr.iter().copied().filter(|r| r.node != 0).collect();
    w.unanswered = |call| matches!(call, Call::Change { .. });
    w.attach(SPARE);
    w.run_until(w.now + 2 * SEC)?;
    w.shrink(left.clone())?;
    let zero = isr.iter().find(|r| r.node == 0).expect("a member").node;
    w.cut.insert(zero);
    w.break_links(zero);
    w.run_until(w.now + 3 * SEC)?;
    w.cut.insert(left[0].node);
    w.break_links(left[0].node);
    Ok((w, left[0], left[1]))
}

/// A node's old store is put back after its replacement by a new one has begun, and another
/// member of the chunk fails. The replacement cannot end, but the chunk goes on without both.
pub fn old_store_returns(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let old = w.take_store(HOLDER);
    w.wait("the replacement", |w| w.chunks()[0].moving_to.is_some())?;
    let new = w.nodes[HOLDER as usize].me(HOLDER);
    if w.in_isr(0, new) {
        return Err("the new store joined at once".into());
    }
    w.put_back(HOLDER, old)?;
    w.run_until(w.now + 10 * SEC)?;
    let target = w.targets.values().next_back().expect("a target").node;
    let mut isr = w.chunks()[0].isr_refs.iter();
    let other = isr.find(|r| r.node != target && r.node != HOLDER);
    let other = *other.expect("a member");
    w.cut.insert(other.node);
    w.break_links(other.node);
    w.wait("the shrink of chunk 0", |w| !w.in_isr(0, other))?;
    w.cut.clear();
    w.run()
}

/// Two nodes lose their stores, and two chunks on both each replace another one first. Neither
/// replacement may wait for the other.
pub fn crossed_replacements(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    w.unanswered = |call| matches!(call, Call::Replace(_));
    // Both hold chunks 0 and 1.
    let lost = [1, 2].map(|n: NodeId| w.nodes[n as usize].me(n));
    for r in lost {
        w.lose(r.node);
    }
    w.wait("the shrinks", |w| {
        (0..2).all(|c| lost.iter().all(|r| !w.in_isr(c, *r)))
    })?;
    for (chunk, old) in (0..).zip(lost) {
        let operation = w.operation();
        let request = ReplaceRequest {
            vol: VOL,
            chunk,
            old,
            new: w.nodes[old.node as usize].me(old.node),
            expected_ver: w.chunks()[chunk as usize].isr_ver,
            expected_generation: w.nodes[old.node as usize].generation,
            operation,
            profile: Profile::Ordinary,
        };
        w.meta.replace_store(request).map_err(String::from)?;
    }
    w.wait("the first copies", |w| {
        (0..).zip(lost).all(|(c, old)| {
            let new = w.nodes[old.node as usize].me(old.node);
            w.in_isr(c, new)
        })
    })?;
    w.unanswered = |_| false;
    w.run()
}

/// The new store joins, fails before the old one is dropped, and joins again.
pub fn rejoin_before_drop(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    w.unanswered = |call| matches!(call, Call::Drop(_));
    let node = HOLDER;
    w.lose(node);
    let new = w.nodes[node as usize].me(node);
    w.wait("the join", |w| w.in_isr(0, new))?;
    // The target opens a member's session first.
    w.run_until(w.now + 100 * MS)?;
    w.break_links(node);
    w.wait("the shrink", |w| !w.in_isr(0, new))?;
    w.unanswered = |_| false;
    w.run()
}

/// A replica is lost once its resync is done, before the service hears of it.
pub fn lost_while_joining(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let node = HOLDER;
    let old = w.nodes[node as usize].me(node);
    w.break_links(node);
    w.wait("the shrink", |w| !w.in_isr(0, old))?;
    w.unanswered = |call| matches!(call, Call::Change { .. });
    let joins = |ev: &Ev| match ev {
        Ev::Call {
            call: Call::Change { changes, .. },
            ..
        } => changes.iter().any(|c| c.chunk == 0 && c.isr.contains(&old)),
        _ => false,
    };
    w.wait("the join's request", |w| w.queue.values().any(joins))?;
    w.lose(node);
    w.run_until(w.now + 10 * MS)?;
    w.unanswered = |_| false;
    w.run()
}

/// A listing of released copies arrives once the chunk is back on the node.
pub fn late_listing(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let (node, spare) = (HOLDER, SPARE);
    w.moves(node, spare)?;
    let listed = Listed {
        epoch: w.meta.volume(VOL).expect("volume").epoch,
        sessions: w.nodes[node as usize].sessions,
    };
    let (inc, revision) = (w.nodes[node as usize].inc, w.chunks()[0].revision);
    w.wait("the sweep", |w| w.chunks()[0].released.is_empty())?;
    w.moves(spare, node)?;
    w.listed(node, inc, listed, vec![(0, revision)]);
    w.run()
}

/// A confirmation arrives once the node released the chunk a second time.
pub fn late_confirmation(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let (node, spare) = (HOLDER, SPARE);
    w.moves(node, spare)?;
    let (me, revision) = (w.nodes[node as usize].me(node), w.chunks()[0].revision);
    w.wait("the sweep", |w| w.chunks()[0].released.is_empty())?;
    w.moves(spare, node)?;
    w.wait("the sweep", |w| w.chunks()[0].released.is_empty())?;
    w.moves(node, spare)?;
    w.meta.confirm_release(VOL, 0, me, revision);
    w.run()
}

/// Whether the call asks to drop `HOLDER`'s replica of a chunk.
fn drops_holder(call: &Call) -> bool {
    match call {
        Call::Change { changes, .. } => changes.iter().any(|c| {
            (c.replicas.as_ref()).is_some_and(|left| left.iter().all(|r| r.node != HOLDER))
        }),
        _ => false,
    }
}

/// A move's drop commits and its answer is lost, with everything the service says to the target
/// after it. The source deletes its copy while the chunk is idle, and may restart. The next write
/// learns of the drop from the source, and goes on (docs/issues/13, S17, S18).
fn cut_off_proposer(seed: u64, bugs: Bugs, restart: bool) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let id = *w.targets.keys().next_back().expect("a target");
    w.answer_lost = drops_holder;
    w.moves(HOLDER, SPARE)?;
    w.unanswered = |_| true;
    w.wait("the sweep", |w| !w.nodes[HOLDER as usize].held.contains(&0))?;
    if restart {
        w.restart(HOLDER);
    }
    // Chunk 1 is on the source too, and stays there.
    let first = w.history.len();
    for chunk in [0, 1] {
        w.submit(id, chunk, Extent::new(0, BLOCKS), true);
    }
    w.run_until(w.now + 3 * SEC)?;
    if !w.targets.contains_key(&id) || w.history[first..].iter().any(|h| h.ret.is_none()) {
        return Err("the next write did not go on".into());
    }
    if w.report.adopted != 1 {
        return Err(format!("{} records adopted, not one", w.report.adopted));
    }
    w.unanswered = |_| false;
    w.answer_lost = |_| false;
    w.run()
}

pub fn cut_off_proposer_learns_its_drop(seed: u64, bugs: Bugs) -> Result<Report, String> {
    cut_off_proposer(seed, bugs, false)
}

pub fn and_after_the_source_restarts(seed: u64, bugs: Bugs) -> Result<Report, String> {
    cut_off_proposer(seed, bugs, true)
}

/// The source of a move forges its answers while the service does not hear of its drop, and
/// `also`, another member, fails.
fn forged_during_a_drop(seed: u64, bugs: Bugs, also: NodeId) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    w.unanswered = drops_holder;
    let (from, to) = (
        w.nodes[HOLDER as usize].me(HOLDER),
        w.nodes[SPARE as usize].me(SPARE),
    );
    let operation = w.operation();
    (w.meta.begin_move(VOL, 0, from, to, operation)).map_err(|e| format!("move: {e}"))?;
    let asked = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call));
    w.wait("the drop's request", |w| w.queue.values().any(asked))?;
    w.unanswered = |call| matches!(call, Call::Change { .. });
    w.forger = Some(Forger {
        node: HOLDER,
        pct: 100,
        quotes: Quotes::Never,
        rng: Rng::new(seed),
    });
    w.cut.insert(also);
    w.break_links(also);
    let id = *w.targets.keys().next_back().expect("a target");
    w.submit(id, 0, Extent::new(0, BLOCKS), true);
    w.run_until(w.now + 3 * SEC)?;
    w.forger = None;
    w.cut.clear();
    w.unanswered = |_| false;
    w.run()
}

/// The next request drops the source and leaves out a second member.
pub fn forged_beside_another_failure(seed: u64, bugs: Bugs) -> Result<Report, String> {
    forged_during_a_drop(seed, bugs, 2)
}

/// The move's destination fails: the target gives the drop up.
pub fn forged_after_a_drop_given_up(seed: u64, bugs: Bugs) -> Result<Report, String> {
    forged_during_a_drop(seed, bugs, SPARE)
}

/// The source of a move of chunk 0 says that it was dropped before the service hears of its drop,
/// and the target adopts it. Gives the target, the source, and where the history of that is.
fn quoted_early(seed: u64, bugs: Bugs) -> Result<(World, u64, ReplicaRef, usize), String> {
    let mut w = World::scripted(seed, bugs)?;
    w.unanswered = drops_holder;
    let (from, to) = (
        w.nodes[HOLDER as usize].me(HOLDER),
        w.nodes[SPARE as usize].me(SPARE),
    );
    let operation = w.operation();
    (w.meta.begin_move(VOL, 0, from, to, operation)).map_err(|e| format!("move: {e}"))?;
    let asked = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call));
    w.wait("the drop's request", |w| w.queue.values().any(asked))?;
    w.unanswered = |call| matches!(call, Call::Change { .. });
    w.forger = Some(Forger {
        node: HOLDER,
        pct: 100,
        quotes: Quotes::Only,
        rng: Rng::new(seed),
    });
    let id = *w.targets.keys().next_back().expect("a target");
    let first = w.history.len();
    w.submit(id, 0, Extent::new(0, BLOCKS), true);
    w.run_until(w.now + SEC)?;
    if w.report.early != 1 || !w.in_isr(0, from) {
        return Err("the drop was not adopted early".into());
    }
    Ok((w, id, from, first))
}

/// The source of a move says that it was dropped before the service hears of its drop. The target
/// goes on without it, and once the service answers the chunk's ISR can still change.
pub fn quoted_before_the_drop(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, id, from, first) = quoted_early(seed, bugs)?;
    w.unanswered = |_| false;
    // Another member fails: writes wait until it is out of the ISR.
    let away = w.nodes[2].me(2);
    w.cut.insert(2);
    w.break_links(2);
    w.submit(id, 0, Extent::new(0, BLOCKS), true);
    w.run_until(w.now + 4 * SEC)?;
    let written = w.history[first..].iter().all(|h| h.ret.is_some());
    if !w.targets.contains_key(&id) || !written || w.in_isr(0, away) || w.in_isr(0, from) {
        return Err("the ISR did not change any more".into());
    }
    w.forger = None;
    w.cut.clear();
    w.run()
}

/// The move's destination loses its store once the drop is adopted early, and the target hears of
/// that before the service answers changes again: the drop is made all the same.
pub fn quoted_then_the_destination_is_lost(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, id, from, first) = quoted_early(seed, bugs)?;
    w.lose(SPARE);
    let told = |w: &World| (w.targets.get(&id)).is_some_and(|rt| rt.sm.is_withheld(SPARE, 0));
    w.wait("the loss is seen", told)?;
    w.unanswered = |_| false;
    w.run_until(w.now + 4 * SEC)?;
    let written = w.history[first..].iter().all(|h| h.ret.is_some());
    if !w.targets.contains_key(&id) || !written || w.in_isr(0, from) {
        return Err("the drop was not made".into());
    }
    w.forger = None;
    w.run()
}

/// Node 2 comes back into the ISR of chunk 0 while its source leaves it: one open drop is without
/// node 2, and a later one is with it. Gives the target, the source and node 2's copy.
fn joining_beside_a_drop(
    seed: u64,
    bugs: Bugs,
) -> Result<(World, u64, ReplicaRef, ReplicaRef), String> {
    let mut w = World::scripted(seed, bugs)?;
    let id = *w.targets.keys().next_back().expect("a target");
    let (from, to, joiner) = (
        w.nodes[HOLDER as usize].me(HOLDER),
        w.nodes[SPARE as usize].me(SPARE),
        w.nodes[2].me(2),
    );
    w.cut.insert(2);
    w.break_links(2);
    w.wait("the shrink", |w| !w.in_isr(0, joiner))?;
    let joins = |call: &Call| match call {
        Call::Change { changes, .. } => {
            (changes.iter()).any(|c| c.chunk == 0 && c.isr.iter().any(|r| r.node == 2))
        }
        _ => false,
    };
    w.unanswered = |call| drops_holder(call);
    let operation = w.operation();
    (w.meta.begin_move(VOL, 0, from, to, operation)).map_err(|e| format!("move: {e}"))?;
    let asked = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call));
    w.wait("the drop's request", |w| w.queue.values().any(asked))?;
    w.cut.clear();
    let both = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call) && joins(call));
    w.wait("the request with the join", |w| w.queue.values().any(both))?;
    Ok((w, id, from, joiner))
}

/// Two drops of the source are open: the one that the service made adds node 2 to the ISR, whose
/// store is lost since, and the other was asked for without node 2. The source quotes either one.
/// The store comes back after a write: node 2 is a member, and must have it.
pub fn quoted_without_the_joiner(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (mut w, id, from, joiner) = joining_beside_a_drop(seed, bugs)?;
    w.answer_lost = drops_holder;
    w.unanswered = |_| false;
    w.wait("the drop", |w| w.in_isr(0, joiner) && !w.in_isr(0, from))?;
    // The target still hears which stores the nodes have.
    w.unanswered = |call| !matches!(call, Call::Nodes);
    w.forger = Some(Forger {
        node: HOLDER,
        pct: 100,
        quotes: Quotes::Only,
        rng: Rng::new(seed),
    });
    let old = w.take_store(2);
    let told = |w: &World| (w.targets.get(&id)).is_some_and(|rt| rt.sm.is_withheld(2, 0));
    w.wait("the loss is seen", told)?;
    // The drop is asked for again, without node 2.
    w.run_until(w.now + 2 * TIMING.meta_timeout)?;
    w.submit(id, 0, Extent::new(0, BLOCKS), true);
    w.run_until(w.now + SEC)?;
    if w.report.adopted != 1 {
        return Err(format!("{} records adopted, not one", w.report.adopted));
    }
    w.put_back(2, old)?;
    w.unanswered = |_| false;
    w.answer_lost = |_| false;
    w.forger = None;
    w.run()
}

/// The source quotes one of its open drops, and every member but node 2 fails. The target keeps
/// node 2 then, though it asked for its removal, and does not read from it: it is not in the
/// service's ISR. Then all of it settles.
fn read_after_a_quote(mut w: World, id: u64, seed: u64) -> Result<Report, String> {
    w.unanswered = |call| !matches!(call, Call::Nodes);
    w.forger = Some(Forger {
        node: HOLDER,
        pct: 100,
        quotes: Quotes::Only,
        rng: Rng::new(seed),
    });
    w.submit(id, 0, Extent::new(0, BLOCKS), true);
    w.run_until(w.now + SEC)?;
    if w.report.early != 1 || w.chunks()[0].isr_refs.iter().any(|r| r.node == 2) {
        return Err("the drop was not adopted early".into());
    }
    for node in [0, SPARE] {
        w.cut.insert(node);
        w.break_links(node);
    }
    for block in 0..BLOCKS {
        w.submit(id, 0, Extent::new(block, 1), false);
    }
    // The requests to the two time out first.
    w.run_until(w.now + SEC)?;
    w.cut.clear();
    w.unanswered = |_| false;
    w.answer_lost = |_| false;
    w.forger = None;
    w.run()
}

/// The quoted drop may be the one that node 2 joins with, which the service did not make.
pub fn quoted_with_the_joiner(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let (w, id, ..) = joining_beside_a_drop(seed, bugs)?;
    read_after_a_quote(w, id, seed)
}

/// The drop that the service made leaves out node 2, which was away for a while, and its answer is
/// lost. The quoted one keeps node 2.
pub fn quoted_beside_the_drop_made(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let id = *w.targets.keys().next_back().expect("a target");
    let (from, to, away) = (
        w.nodes[HOLDER as usize].me(HOLDER),
        w.nodes[SPARE as usize].me(SPARE),
        w.nodes[2].me(2),
    );
    w.unanswered = drops_holder;
    let operation = w.operation();
    (w.meta.begin_move(VOL, 0, from, to, operation)).map_err(|e| format!("move: {e}"))?;
    let asked = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call));
    w.wait("the drop's request", |w| w.queue.values().any(asked))?;
    w.cut.insert(2);
    w.break_links(2);
    let without = |call: &Call| match call {
        Call::Change { changes, .. } => {
            (changes.iter()).any(|c| c.chunk == 0 && c.isr.iter().all(|r| r.node != 2))
        }
        _ => false,
    };
    let both = |ev: &Ev| matches!(ev, Ev::Call { call, .. } if drops_holder(call) && without(call));
    w.wait("the request without node 2", |w| w.queue.values().any(both))?;
    w.answer_lost = drops_holder;
    w.unanswered = |_| false;
    w.wait("the drop", |w| !w.in_isr(0, away) && !w.in_isr(0, from))?;
    w.unanswered = |call| !matches!(call, Call::Nodes);
    w.cut.clear();
    w.run_until(w.now + SEC)?;
    read_after_a_quote(w, id, seed)
}

/// A node is gone for good, with a copy to delete and a replica, and is forgotten. Its replica
/// moves away and leaves nothing for it to delete, and no chunk goes back to it (S19).
pub fn forgotten_node(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    // It sweeps no more.
    w.nodes[HOLDER as usize].sweeping = true;
    w.moves(HOLDER, SPARE)?;
    w.cut.insert(HOLDER);
    w.break_links(HOLDER);
    let me = w.nodes[HOLDER as usize].me(HOLDER);
    if w.meta.forget(HOLDER).is_ok() || !w.node_transition(HOLDER, NodeTransition::Fail) {
        return Err("a node is forgotten that did not fail".into());
    }
    if w.meta.forget(HOLDER) != Ok(1) || !w.chunks()[0].released.is_empty() {
        return Err("the release stays".into());
    }
    w.forgotten.insert(HOLDER);
    let operation = w.operation();
    let to = w.nodes[0].me(0);
    (w.meta.begin_move(VOL, 1, me, to, operation)).map_err(|e| format!("move: {e}"))?;
    w.wait("the move", |w| !w.chunks()[1].replica_refs.contains(&me))?;
    let operation = w.operation();
    if w.meta.begin_move(VOL, 1, to, me, operation).is_ok() {
        return Err("a chunk moves to a forgotten node".into());
    }
    w.run()
}

/// The only store with a chunk's current data is lost. Nothing can restore that chunk, and the
/// node's others are replaced all the same.
pub fn sole_source_lost(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let me = w.nodes[HOLDER as usize].me(HOLDER);
    let alone = Change {
        chunk: 0,
        expected_ver: w.chunks()[0].isr_ver,
        isr: vec![me],
        replicas: None,
        operation: None,
    };
    let epoch = w.meta.volume(VOL).expect("volume").epoch;
    if !w.commit(epoch, &[alone]) {
        return Err("the shrink was refused".into());
    }
    w.lose(HOLDER);
    let r = w.run()?;
    if r.stuck != 1 {
        return Err(format!("{} chunks are stuck, not one", r.stuck));
    }
    Ok(r)
}

/// A new target takes over right after a loss, when the other holders of chunk 0 cannot be
/// reached. The empty store must not pass for the member that is left.
pub fn takeover_after_loss(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let holders = w.chunks()[0].isr_refs.iter().map(|r| r.node);
    w.cut = holders.filter(|&n| n != HOLDER).collect();
    w.lose(HOLDER);
    w.attach(SPARE);
    w.run_until(w.now + 10 * SEC)?;
    w.cut.clear();
    let r = w.run()?;
    if r.stuck != 0 {
        return Err("a lost store took the place of the copies left".into());
    }
    Ok(r)
}

/// A replica is lost once its resync is done, while another move of its chunk is under way: no
/// replacement can begin until the move ends, and the move waits for the join.
pub fn lost_joiner_of_a_moving_chunk(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    let old = w.nodes[HOLDER as usize].me(HOLDER);
    w.break_links(HOLDER);
    w.wait("the shrink", |w| !w.in_isr(0, old))?;
    w.unanswered = |call| matches!(call, Call::Change { .. });
    let joins = |ev: &Ev| match ev {
        Ev::Call {
            call: Call::Change { changes, .. },
            ..
        } => changes.iter().any(|c| c.chunk == 0 && c.isr.contains(&old)),
        _ => false,
    };
    w.wait("the join's request", |w| w.queue.values().any(joins))?;
    let isr = &w.chunks()[0].isr_refs;
    let from = *isr.iter().find(|r| r.node != HOLDER).expect("a member");
    let to = w.nodes[SPARE as usize].me(SPARE);
    let operation = w.operation();
    w.meta
        .begin_move(VOL, 0, from, to, operation)
        .map_err(|e| format!("move: {e}"))?;
    w.lose(HOLDER);
    w.run_until(w.now + 10 * MS)?;
    w.unanswered = |_| false;
    w.run()
}

/// The service never answers the requests to replace chunk 0. The node's others are replaced.
pub fn first_refused(seed: u64, bugs: Bugs) -> Result<Report, String> {
    let mut w = World::scripted(seed, bugs)?;
    w.unanswered = |call| matches!(call, Call::Replace(r) if r.chunk == 0);
    w.lose(HOLDER);
    let new = w.nodes[HOLDER as usize].me(HOLDER);
    let others = (1..CHUNKS).filter(|&c| {
        w.chunks()[c as usize]
            .replica_refs
            .iter()
            .any(|r| r.node == HOLDER)
    });
    let others: Vec<ChunkIdx> = others.collect();
    w.run_until(w.now + 20 * SEC)?;
    if others.is_empty() || !others.iter().all(|&c| w.in_isr(c, new)) {
        return Err(format!("one of {others:?} lacks replicas"));
    }
    w.unanswered = |_| false;
    w.run()
}

#[cfg(test)]
mod tests {
    use super::*;

    type Run = fn(u64, Bugs) -> Result<Report, String>;
    const SCRIPTED: [Run; 25] = [
        first_copies_missing,
        failure_beside_missing_copies,
        loss_beside_an_unreachable_member,
        loss_after_a_takeover_removal,
        delayed_removal_commits,
        old_store_returns,
        crossed_replacements,
        rejoin_before_drop,
        lost_while_joining,
        late_listing,
        late_confirmation,
        sole_source_lost,
        first_refused,
        takeover_after_loss,
        lost_joiner_of_a_moving_chunk,
        cut_off_proposer_learns_its_drop,
        and_after_the_source_restarts,
        forged_beside_another_failure,
        forged_after_a_drop_given_up,
        quoted_before_the_drop,
        quoted_then_the_destination_is_lost,
        quoted_without_the_joiner,
        quoted_with_the_joiner,
        quoted_beside_the_drop_made,
        forgotten_node,
    ];

    #[test]
    fn stores_are_replaced_without_losing_a_write() {
        let mut total = Report::default();
        let mut stuck = 0;
        for seed in 0..100 {
            let r = run_seed(seed, Bugs::default()).unwrap_or_else(|e| panic!("seed {seed}: {e}"));
            total.losses += r.losses;
            total.replaced += r.replaced;
            total.moves += r.moves;
            total.deleted += r.deleted;
            total.kept += r.kept;
            total.returned += r.returned;
            stuck += r.stuck;
        }
        // The runs must have been through what they are for.
        assert!(stuck < 30, "{stuck} chunks were not checked for progress");
        assert!(
            total.losses > 100
                && total.replaced > 100
                && total.moves > 100
                && total.deleted > 100
                && total.kept > 10
                && total.returned > 10,
            "{total:?}"
        );
    }

    /// As `the_resync_observer_changes_no_step` of the cluster runs, with stores lost and replaced.
    #[test]
    fn the_resync_observer_changes_no_step_of_a_replacement() {
        let mut summaries = 0;
        for seed in 0..20 {
            let mut steps = |no_observer| {
                let mut bugs = Bugs::default();
                bugs.target.no_observer = no_observer;
                let mut w = World::new(seed, bugs);
                w.steps = Some(Vec::new());
                w.run_until(CHAOS).unwrap();
                assert!(!no_observer || w.summaries == 0);
                summaries += w.summaries;
                w.steps.unwrap()
            };
            let (on, off) = (steps(false), steps(true));
            assert!(!on.is_empty());
            let differs = on.iter().zip(&off).position(|(a, b)| a != b);
            assert_eq!(differs, None, "seed {seed}: the first step that differs");
            assert_eq!(on.len(), off.len(), "seed {seed}");
        }
        assert!(summaries > 0, "no resync was observed");
    }

    fn forged_seeds(seeds: std::ops::Range<u64>) -> Report {
        let mut total = Report::default();
        for seed in seeds {
            let r =
                run_forged(seed, Bugs::default()).unwrap_or_else(|e| panic!("seed {seed}: {e}"));
            total.not_held += r.not_held;
            total.adopted += r.adopted;
            total.forged += r.forged;
            total.early += r.early;
            total.refuted += r.refuted;
            total.back += r.back;
        }
        total
    }

    #[test]
    fn a_forging_node_gets_only_itself_dropped() {
        let total = forged_seeds(0..100);
        assert!(
            total.forged > 1000 && total.not_held > 0 && total.adopted > 0,
            "{total:?}"
        );
    }

    #[test]
    #[ignore = "run by `make sim`"]
    fn many_forged_seeds() {
        let total = forged_seeds(100..4_000);
        // Some hundreds of each, and some tens of early ones.
        assert!(
            total.not_held > 500 && total.adopted > 100 && total.early > 5,
            "{total:?}"
        );
    }

    fn state_seeds(seeds: std::ops::Range<u64>) -> Report {
        let (mut total, mut stuck) = (Report::default(), 0);
        let count = seeds.end - seeds.start;
        for seed in seeds {
            let r =
                run_states(seed, Bugs::default()).unwrap_or_else(|e| panic!("seed {seed}: {e}"));
            total.failed_alive += r.failed_alive;
            total.failed_apart += r.failed_apart;
            total.failed_down += r.failed_down;
            total.timeouts += r.timeouts;
            total.admitted += r.admitted;
            total.moved_off += r.moved_off;
            total.refused_moves += r.refused_moves;
            total.refused_forgets += r.refused_forgets;
            total.maintenance += r.maintenance;
            total.losses += r.losses;
            stuck += u64::from(r.stuck);
        }
        assert!(
            stuck * 10 < count * 3,
            "{stuck} chunks were not checked for progress"
        );
        total
    }

    /// Docs/issues/45: a node's state says where replicas should be, never which data is good.
    #[test]
    fn a_nodes_state_costs_copies_and_no_write() {
        let t = state_seeds(0..100);
        assert!(
            t.failed_alive > 100
                && t.failed_apart > 20
                && t.failed_down > 20
                && t.timeouts > 20
                && t.admitted > 100
                && t.moved_off > 100
                && t.refused_moves > 100
                && t.refused_forgets > 1000
                && t.maintenance > 100
                && t.losses > 50,
            "{t:?}"
        );
    }

    #[test]
    #[ignore = "run by `make sim`"]
    fn many_state_seeds() {
        state_seeds(100..4_000);
    }

    /// The wide run of `make sim`, in parts that run at the same time.
    fn many_seeds(part: u64) {
        let mut total = Report::default();
        for seed in (0..12_000).filter(|seed| seed % 4 == part) {
            let r = run_seed(seed, Bugs::default()).unwrap_or_else(|e| panic!("seed {seed}: {e}"));
            total.not_held += r.not_held;
            total.adopted += r.adopted;
        }
        // Without a forging node too, some target learns of its drop from the source.
        assert!(total.not_held > 0 && total.adopted > 0, "{total:?}");
    }

    macro_rules! many_seeds {
        ($($test:ident: $part:expr;)+) => {
            $(#[test]
            #[ignore = "run by `make sim`"]
            fn $test() {
                many_seeds($part);
            })+
        };
    }

    many_seeds! {
        many_seeds_0: 0;
        many_seeds_1: 1;
        many_seeds_2: 2;
        many_seeds_3: 3;
    }

    #[test]
    fn scripted_orders_settle() {
        for (i, run) in SCRIPTED.iter().enumerate() {
            for seed in 0..20 {
                run(seed, Bugs::default()).unwrap_or_else(|e| panic!("run {i}, seed {seed}: {e}"));
            }
        }
    }

    /// `run` must end with an error that names `check` within a few seeds.
    fn caught(bugs: Bugs, run: Run, check: &str) {
        let errors: Vec<String> = (0..20).filter_map(|seed| run(seed, bugs).err()).collect();
        assert!(
            errors.iter().any(|e| e.contains(check)),
            "not caught by {check:?}: {errors:?}"
        );
    }

    macro_rules! catches {
        ($($test:ident: $($bug:ident).+, $run:expr, $check:expr;)+) => {
            $(#[test]
            fn $test() {
                let mut bugs = Bugs::default();
                bugs.$($bug).+ = true;
                caught(bugs, $run, $check);
            })+
        };
    }

    catches! {
        catches_replacement_dirty_only: members.replacement_dirty_only, run_seed,
            "full_range_before_join";
        catches_promote_blank_source: members.promote_blank_source, run_seed,
            "full_range_before_join";
        catches_rejoin_names_replicas: members.rejoin_names_replicas, rejoin_before_drop,
            "still moves";
        catches_hello_names_lost_copies: members.hello_names_lost_copies,
            loss_beside_an_unreachable_member, "the only copy left the ISR";
        catches_transfer_old_ack_lease: target.transfer_old_ack_lease, run_seed,
            "ack_lease_ref_isolation";
        catches_refused_first: members.refused_first, first_refused, "lacks replicas";
        catches_new_store_stands_for_lost: target.new_store_stands_for_lost,
            lost_joiner_of_a_moving_chunk, "still moves";
        catches_change_with_copies_pending: target.admit_pending_io, failure_beside_missing_copies,
            "the shrink of chunk 2";
        catches_keep_takeover_removals: target.keep_takeover_removals,
            loss_after_a_takeover_removal, "the only copy left the ISR";
        catches_read_after_asked_removal: target.read_after_asked_removal,
            delayed_removal_commits, "out of the ISR";
        catches_remove_lost_like_others: target.remove_lost_like_others,
            loss_beside_an_unreachable_member, "the only copy left the ISR";
        catches_old_store_stands: members.old_store_stands, old_store_returns,
            "the shrink of chunk 0";
        catches_keep_lost_joiner: target.keep_lost_joiner, lost_joiner_of_a_moving_chunk,
            "still moves";
        catches_join_for_lost_store: target.join_for_lost_store, lost_while_joining,
            "full_range_before_join";
        catches_join_stale_frontier: meta.join_stale_frontier, run_seed,
            "frontier_current_at_join";
        catches_placed_destination_rejoins: meta.placed_destination_rejoins, late_listing,
            "the move";
        catches_delete_by_old_listing: delete_by_old_listing, late_listing, "in use";
        catches_confirm_without_revision: meta.confirm_without_revision, late_confirmation,
            "unlike its record";
        catches_refuse_unassigned: meta.refuse_unassigned, and_after_the_source_restarts,
            "did not go on";
        catches_move_while_released: meta.move_while_released, run_seed, "in use";
        catches_forget_without_mark: meta.forget_without_mark, forgotten_node, "forgotten";
        catches_fail_removes_isr: meta.fail_removes_isr, run_states,
            "a node's state changed a record";
        catches_move_to_failed: meta.move_to_failed, run_states, "a move recorded to failed";
        catches_forget_not_failed: meta.forget_not_failed, run_states,
            "marked forgotten, and not failed";
        catches_forget_alive: meta.forget_alive, run_states, "marked forgotten, and alive";
        catches_not_held_any_epoch: target.not_held_any_epoch, forged_beside_another_failure,
            "never committed";
        catches_not_held_any_next_version: target.not_held_any_next_version, run_forged,
            "never committed";
        catches_not_held_keep_closed: target.not_held_keep_closed, forged_after_a_drop_given_up,
            "never committed";
        catches_not_held_any_sender: target.not_held_any_sender, run_forged, "never committed";
        catches_not_held_forgets_blocks: target.not_held_forgets_blocks,
            quoted_beside_the_drop_made, "out of the ISR";
        catches_not_held_reads_joiners: target.not_held_reads_joiners, quoted_with_the_joiner,
            "out of the ISR";
        catches_resend_without_lost_members: target.resend_without_lost_members,
            quoted_then_the_destination_is_lost, "the drop was not made";
        catches_not_held_ends_join: target.not_held_ends_join, quoted_without_the_joiner,
            "differs between replicas";
        catches_not_held_is_final: target.not_held_is_final, quoted_before_the_drop,
            "did not change any more";
        catches_not_held_other_leavers: target.not_held_other_leavers,
            forged_beside_another_failure,
            "never committed";
    }

    /// A new store has no row for a chunk that names the lost one, and is withheld too.
    #[test]
    fn catches_fence_without_a_row() {
        let mut bugs = Bugs::default();
        bugs.target.fence_without_a_row = true;
        bugs.target.new_store_stands_for_lost = true;
        caught(bugs, takeover_after_loss, "took the place");
    }

    #[test]
    fn catches_admit_pending_io() {
        let mut bugs = Bugs::default();
        // Target and replica refuse the request, and the service refuses to shrink the ISR to the
        // copies that exist: any one of them keeps the rule.
        bugs.target.admit_pending_io = true;
        bugs.replica.admit_pending_io = true;
        bugs.meta.change_while_pending = true;
        caught(bugs, first_copies_missing, "pending_initial_blocks_io");
    }
}
