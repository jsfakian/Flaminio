//! Deterministic simulator for the replication protocol (protocol spec §9).
//!
//! One run builds a cluster from a seed: nodes that each hold chunk replicas and may run a
//! target, a metadata service, a failover controller, and one client per node. Everything
//! happens on a single thread in event order, so a seed reproduces a run exactly.
//!
//! During the **chaos** phase the simulator injects:
//! - node crashes (volatile state lost);
//! - partitions of single links or whole nodes;
//! - metadata outages;
//! - message delay spikes;
//! - failovers at random moments;
//! - requested replica moves (drain). When a move drops its source, the source's copy of the
//!   chunk is deleted at once: nothing may still depend on it;
//! - under [`Config::maintenance`] (docs/issues/17), unholds and maintenance attaches naming any
//!   node, whatever the record says. Each node's [`Maintainer`] runs its maintenance targets;
//! - under [`Config::growth`] (docs/issues/70), growths of the volume, whatever its target does. A
//!   replica creates its copies of the new chunks at the first Hello that names them.
//!
//! During the **settle** phase it heals everything and waits for the current target to finish
//! resyncing. Then it reads every block and checks the run:
//! - linearizability per block, with the epoch rule for unanswered writes;
//! - identical replicas;
//! - a full ISR everywhere.
//!
//! Throughout, it checks what each resync round counted (`check::resync_round`).

pub mod check;
pub mod create_recovery;
pub mod history;
mod holds;
#[cfg(test)]
pub mod identity;
pub mod initialization;
pub mod lease_clock;
#[cfg(test)]
mod legacy;
#[cfg(test)]
mod permanent_delete;
pub mod placement_admission;
pub mod process_handoff;
#[cfg(test)]
mod replacement;
pub mod run_marks;

use std::cmp::Reverse;
use std::collections::{BTreeMap, BTreeSet, BinaryHeap};

use crate::clock::{ClockAdmissionState, ClockFault};
use crate::extent::Extent;
use crate::latency::LatencyConfig;
use crate::maintenance::{End, Maintainer, Output as Maintain};
use crate::meta::{Hold, MAX_CHANGES_PER_REQUEST, MetaReply, MetaRequest, Metadata, VolumeMeta};
use crate::msg::{FromReplica, MAX_MAPPED_BLOCKS, Response, ToReplica};
use crate::replica::Replica;
use crate::target::{Event, Op, OpResult, Output, Target};
use crate::types::{Block, ChunkIdx, Epoch, NodeId, Time, Timing, Value, VolumeId};
use holds::Holds;
use lease_clock::Clock;
use process_handoff::{Capability, Credentials, Issuance, Process};

use check::{
    CKind, COp, ClockEvent, Uncertainty, check_clock_history, check_fenced_authority,
    check_register, valid_fenced,
};

/// Payloads in the simulator: one value per block of the extent.
pub type Data = Vec<Value>;

/// A target's step as a hash: what it was and produced, and the target's protocol state after it.
#[cfg(test)]
fn step_hash(step: &impl std::fmt::Debug, t: &mut Target<Data>) -> u64 {
    use std::hash::{DefaultHasher, Hash, Hasher};
    let mut h = DefaultHasher::new();
    format!("{step:?}").hash(&mut h);
    t.protocol_state().hash(&mut h);
    h.finish()
}

/// SplitMix64: small, fast and good enough to drive a simulation.
#[derive(Debug, Clone)]
pub struct Rng(u64);

impl Rng {
    pub fn new(seed: u64) -> Self {
        Self(seed)
    }

    pub fn next_u64(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }

    /// Uniform in `lo..=hi`.
    pub fn range(&mut self, lo: u64, hi: u64) -> u64 {
        lo + self.next_u64() % (hi - lo + 1)
    }

    /// True with probability `p` percent.
    pub fn pct(&mut self, p: u64) -> bool {
        self.next_u64() % 100 < p
    }

    pub fn pick<T: Copy>(&mut self, items: &[T]) -> T {
        items[(self.next_u64() % items.len() as u64) as usize]
    }
}

const MS: u64 = 1_000;
const SEC: u64 = 1_000_000;
/// The metadata service's network address.
pub const META: NodeId = NodeId::MAX;
const VOL: VolumeId = 1;
/// Maintenance targets a node runs at most: `flaminio-io`'s default.
const MAX_MAINTENANCE: usize = 2;
/// Growths a run draws at most.
const MAX_GROWTHS: u64 = 4;
/// A run with more events than this is stuck in a loop.
const MAX_EVENTS: u64 = 3_000_000;

/// Shape and fault mix of one run.
#[derive(Debug, Clone)]
pub struct Config {
    pub nodes: u32,
    pub rf: usize,
    pub min_isr: usize,
    pub chunks: u32,
    /// Per-volume held-chunk and precise-record slots on each replica.
    pub uncertainty_budget: u32,
    pub blocks_per_chunk: Block,
    /// Largest client operation, in blocks.
    pub max_op: Block,
    /// Largest repair or copy, in blocks.
    pub max_io: Block,
    /// Repairs and copies in flight per target.
    pub max_bulk: usize,
    /// Largest `Mapped` probe, in blocks: the data plane's limit unless a test lowers it.
    pub max_mapped: Block,
    /// Largest `Digest` request, in blocks: `max_io` unless a test raises it.
    pub max_digest: Block,
    pub timing: Timing,
    /// Real time spent injecting faults.
    pub chaos: u64,
    /// Most real time allowed for settling before the run counts as a liveness failure.
    pub settle_limit: u64,
    /// Client operations issued during chaos, at most.
    pub max_ops: usize,
    /// Mean real time between faults.
    pub fault_every: u64,
    /// Percent chance that a controller round fails the volume over, even with its target
    /// alive.
    pub failover_pct: u64,
    /// Percent of messages that get a delay spike.
    pub spike_pct: u64,
    /// Range of real time between a client's operations.
    pub client_every: (u64, u64),
    /// Range of real time the controller takes to fail over a target it cannot reach.
    pub detect: (u64, u64),
    /// Percent of client operations that are reads.
    pub read_pct: u64,
    /// Percent chance that a controller round requests a replica move.
    pub move_pct: u64,
    /// Client reads take the fast path when the target admits them (spec §5, fast reads).
    pub fast_reads: bool,
    /// Percent of the target's client reads from its own replica that fail without a reply,
    /// during chaos: the data plane's failed local reads, which fail over (docs/issues/5).
    pub local_read_fail_pct: u64,
    /// Outgoing Write prunes and Settle bounds forged to the next session epoch during
    /// chaos only. Zero preserves the existing random stream.
    pub forge_epoch_pct: u64,
    /// Hello answers replaced with bounded malformed replies during chaos only.
    pub invalid_fenced_pct: u64,
    /// Volumes without a client, and maintenance targets (docs/issues/17).
    pub maintenance: bool,
    /// The targets judge their nodes' write latency (docs/issues/47).
    pub latency: Option<LatencyConfig>,
    /// A slow link may be a node's to its own replica.
    pub local_slow: bool,
    /// Percent chance that a controller round grows the volume.
    pub grow_pct: u64,
}

impl Config {
    /// A random configuration for `seed`.
    pub fn random(seed: u64) -> Self {
        let mut r = Rng::new(seed ^ 0xC0FF_EE00);
        let nodes = r.range(3, 4) as u32;
        let rf = r.range(2, 3) as usize;
        let min_isr = r.range(1, rf as u64) as usize;
        let mut c = Self {
            nodes,
            rf,
            min_isr,
            chunks: r.range(1, 2) as u32,
            blocks_per_chunk: r.range(2, 6) as Block,
            max_op: r.range(1, 3) as Block,
            max_io: r.range(1, 3) as Block,
            max_bulk: r.range(1, 4) as usize,
            max_mapped: MAX_MAPPED_BLOCKS,
            max_digest: 0,
            uncertainty_budget: crate::replica::UNCERTAINTY_BUDGET,
            timing: Timing {
                lease: r.range(2, 6) * SEC,
                drift_ppm: r.pick(&[0, 10_000, 100_000]),
                heartbeat: r.range(300, 1000) * MS,
                request_timeout: r.range(1000, 3000) * MS,
                reconnect: r.range(100, 800) * MS,
                meta_timeout: r.range(500, 2000) * MS,
                refresh: r.range(500, 3000) * MS,
            },
            chaos: r.range(20, 60) * SEC,
            settle_limit: 600 * SEC,
            max_ops: 1000,
            fault_every: r.range(1, 6) * SEC,
            failover_pct: r.range(5, 40),
            spike_pct: r.pick(&[0, 1, 3]),
            client_every: r.pick(&[(200, 5 * MS), (MS, 30 * MS), (5 * MS, 150 * MS)]),
            detect: r.pick(&[(100 * MS, 2 * SEC), (SEC, 10 * SEC)]),
            read_pct: r.pick(&[50, 80, 95]),
            move_pct: r.pick(&[0, 10, 30]),
            fast_reads: r.pct(50),
            // Drawn last, so every earlier field of every seed keeps its value.
            local_read_fail_pct: r.pick(&[0, 0, 5, 20]),
            forge_epoch_pct: 0,
            invalid_fenced_pct: 0,
            maintenance: false,
            latency: None,
            local_slow: false,
            grow_pct: 0,
        };
        c.max_digest = c.max_io;
        c
    }

    /// [`Config::random`] with maintenance, and moves for it to carry out.
    pub fn maintenance(seed: u64) -> Self {
        let mut c = Self::random(seed);
        c.maintenance = true;
        c.move_pct = c.move_pct.max(30);
        c
    }

    /// [`Config::random`] with growths, and moves that go on beside them.
    pub fn growth(seed: u64) -> Self {
        let mut c = Self::random(seed);
        c.grow_pct = 20;
        c.move_pct = c.move_pct.max(30);
        c
    }
}

/// `rf` different nodes for a chunk.
fn place(rng: &mut Rng, nodes: u32, rf: usize) -> Vec<NodeId> {
    let mut pool: Vec<NodeId> = (0..nodes).collect();
    (0..rf)
        .map(|_| pool.remove((rng.next_u64() % pool.len() as u64) as usize))
        .collect()
}

/// Statistics of a run that passed.
#[derive(Debug, Clone, Default)]
pub struct Report {
    /// Largest emitted ISR proposal, including requests refused by the service boundary.
    pub max_meta_batch: usize,
    pub ops: usize,
    pub completed: usize,
    pub failovers: u64,
    pub crashes: u64,
    pub partitions: u64,
    pub final_epoch: Epoch,
    pub events: u64,
    /// Client reads from a target's own replica that the run failed (docs/issues/5).
    pub failed_local_reads: u64,
    /// The targets' pumps that took the waited path (docs/issues/11); 0 outside tests.
    pub waited_pumps: u64,
    /// Of those, the ones with a resync item queued; 0 outside tests.
    pub waited_pumps_with_resync: u64,
    /// Client operations submitted while their chunk was not `Ready`; 0 outside tests.
    pub waiting_submits: u64,
    /// Live demand/allocation and independent exact uncertainty checks.
    pub uncertainty_checks: u64,
    /// Checks where exact retained attempts outnumber the core's precise records.
    pub coarsened_checks: u64,
    /// Reported chunk rows checked against an independent restart proof.
    pub restart_covered_reports: u64,
    pub accepted_write_attempts: u64,
    pub repair_write_attempts: u64,
    pub uncertainty_prunes: u64,
    pub uncertainty_settles: u64,
    pub forged_epoch_requests: u64,
    pub invalid_fenced_replies: u64,
    pub clock_faults: u64,
    pub clock_permits: u64,
    pub process_pauses: u64,
    pub host_suspends: u64,
    pub maintenance_starts: u64,
    /// Moves that a maintenance target completed.
    pub maintenance_moves: u64,
    /// Members the targets reported back in every ISR after a resync (docs/issues/44).
    pub resync_summaries: u64,
    /// Reads sent to another member than the usual one, for a slow node (docs/issues/47); 0
    /// outside tests.
    pub redirected_reads: u64,
    /// Fast reads refused because the local node is slow, by the choice of the source, whatever
    /// the lease and the queue would have said; 0 outside tests.
    pub fast_refused_slow_local: u64,
    /// Fast reads served though the local node's judgement changed under them; 0 outside tests.
    pub fast_done_across_judgement: u64,
    pub growths: u64,
    /// Writes completed on chunks that a growth added, so by a target attached after it.
    pub suffix_writes: usize,
}

/// Deliberate faults for cluster runs and focused service models.
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default)]
pub struct Bugs {
    pub target: crate::target::Bugs,
    pub replica: crate::replica::Bugs,
    pub skip_clock_invalidation: bool,
    pub volatile_run_mark: bool,
    pub omit_permanent_admission_guard: bool,
    pub meta: crate::meta::Bugs,
    /// A maintenance start neither checks nor raises the node's run mark.
    pub maintenance_skips_run_mark: bool,
}

/// A scripted step, for scenario tests: exact failures at exact times.
#[derive(Debug, Clone, Copy)]
pub enum Action {
    /// The failover controller attaches the volume to this node.
    Attach(NodeId),
    /// The CSI controller publishes the volume on this node.
    Publish(NodeId),
    /// This node's agent restarts its node's target.
    AgentRestart(NodeId),
    /// The client's attach on this node has ended.
    Unhold(NodeId),
    AttachMaintenance(NodeId),
    /// Requests a move of the chunk's replica from one node to another.
    Move(ChunkIdx, NodeId, NodeId),
    /// The volume grows by one chunk, on these nodes.
    Grow(&'static [NodeId]),
    /// The link between two endpoints fails ([`META`] is the metadata service).
    Cut(NodeId, NodeId),
    Heal(NodeId, NodeId),
    /// Messages on the link take exactly this long.
    Slow(NodeId, NodeId, u64),
    /// The client on `node` reads or writes one block, if the node runs a live target.
    Read(NodeId, ChunkIdx, Block),
    Write(NodeId, ChunkIdx, Block),
    ProcessPause(NodeId, u64),
    HostSuspend(NodeId, u64),
    ClockFault(NodeId, ClockFault),
    Restart(NodeId),
    VirtualClockStop(NodeId, u64),
    SnapshotRollback(NodeId),
}

#[derive(Debug, Clone)]
enum Body {
    ToReplica(ToReplica<Data>),
    FromReplica(FromReplica<Data>),
    MetaReq {
        req: u64,
        body: MetaRequest,
    },
    MetaRep {
        req: u64,
        reply: MetaReply,
    },
    Start {
        view: VolumeMeta,
        credentials: Credentials,
    },
    /// A maintenance node lists its volumes.
    List,
    Listed(Vec<(VolumeId, Epoch)>),
    /// A maintenance node's metadata call, from the process of `nonce`.
    Maintain {
        req: MetaRequest,
        nonce: u64,
    },
    Maintained {
        req: MetaRequest,
        reply: MetaReply,
        credentials: Option<Credentials>,
    },
}

#[derive(Debug, Clone)]
struct Packet {
    from: NodeId,
    to: NodeId,
    /// Incarnation of the receiving node at send time: a restarted node never sees packets
    /// meant for its previous life.
    to_inc: u64,
    conn: Conn,
    body: Body,
}

/// A connection. Session traffic is an ordered stream that breaks for good on its first
/// lost message, like TCP. Everything else is a datagram.
type Conn = Option<(Epoch, u64)>;

#[derive(Debug, Clone)]
enum Ev {
    Deliver(Packet),
    DeliverSuccess {
        permit: usize,
        op: u64,
        result: OpResult<Data>,
    },
    Wake {
        node: NodeId,
    },
    ClientStep {
        node: NodeId,
        inc: u64,
    },
    Fault,
    /// The drain, or an unpublish.
    Drain,
    /// A node lists the volumes it maintains.
    Scan {
        node: NodeId,
        inc: u64,
    },
    Resume {
        node: NodeId,
    },
    Restart {
        node: NodeId,
    },
    Heal {
        a: NodeId,
        b: NodeId,
    },
    Unslow {
        a: NodeId,
        b: NodeId,
    },
    Failover {
        epoch: Epoch,
    },
    MetaUp,
    Controller,
    EndChaos,
    Script(Action),
    /// A fast read's device read on the local replica, then its completion.
    FastDevice {
        node: NodeId,
        inc: u64,
        op: u64,
    },
    FastDone {
        node: NodeId,
        inc: u64,
        op: u64,
    },
}

/// A fast read in flight on a node: the admission, the target's epoch, and the data once read.
#[derive(Debug)]
struct Fast {
    fr: crate::target::FastRead,
    epoch: Epoch,
    data: Option<Vec<Value>>,
    generation: u64,
}

#[derive(Debug)]
struct Node {
    up: bool,
    inc: u64,
    clock: Clock,
    admission: ClockAdmissionState,
    pause_until: u64,
    suspend: Option<(u64, u64)>,
    expected_suspend_fault: bool,
    process: Process,
    run_marks: BTreeMap<u32, Epoch>,
    last_start: Option<(VolumeMeta, Credentials)>,
    replica: Replica,
    /// Chunks that a growth placed here and that no Hello named yet: there is no copy so far.
    unborn: BTreeSet<ChunkIdx>,
    /// Exact simulator-only records; independent of the bounded production representation.
    uncertainty: Uncertainty,
    target: Option<Target<Data>>,
    maintainer: Maintainer<VolumeId>,
    /// `target` is a maintenance target: no client submits to it.
    maintenance: bool,
    /// Client operations in flight: op id → extent.
    client: BTreeMap<u64, (ChunkIdx, Extent)>,
    /// Fast reads in flight: op id → read.
    fast: BTreeMap<u64, Fast>,
    wake_at: Option<u64>,
}

impl Node {
    /// A client's target keeps maintenance away.
    fn sync_busy(&mut self) {
        let busy = self.target.is_some() && !self.maintenance;
        self.maintainer.busy(VOL, busy);
    }
}

#[derive(Debug, Clone)]
struct HistOp {
    epoch: Epoch,
    chunk: ChunkIdx,
    ext: Extent,
    write: Option<Value>,
    invoke: u64,
    result: Option<(u64, OpResult<Data>)>,
}

/// A selected Write's device completion may notify the target after later requests finish.
/// Hold it before network send, so releasing it still uses the generated reply stream order.
#[cfg(test)]
struct DeferredWriteReply {
    node: NodeId,
    completed: Option<(NodeId, Conn, FromReplica<Data>)>,
}

/// One simulated run.
pub struct Sim {
    cfg: Config,
    rng: Rng,
    now: u64,
    seq: u64,
    events: BinaryHeap<Reverse<(u64, u64, usize)>>,
    payloads: Vec<Option<Ev>>,
    nodes: Vec<Node>,
    meta: Metadata,
    first_epoch: Epoch,
    holds: Holds,
    meta_up: bool,
    down_links: BTreeSet<(NodeId, NodeId)>,
    /// Links with high latency for a while (gray failure): range of extra delay.
    slow_links: BTreeMap<(NodeId, NodeId), (u64, u64)>,
    last_delivery: BTreeMap<(NodeId, NodeId, Conn), u64>,
    broken: BTreeSet<(NodeId, NodeId, Conn)>,
    history: Vec<HistOp>,
    clock_history: Vec<ClockEvent>,
    issuance_history: Vec<Issuance>,
    mark_history: Vec<run_marks::Event>,
    faulted_processes: BTreeSet<(NodeId, u64)>,
    chaos: bool,
    report: Report,
    /// An event may detect a violation before the enclosing run loop can return it.
    check_failure: Option<String>,
    /// `FLAMINIO_SIM_TRACE=chunk,block` prints what happens to that block.
    trace: Option<(ChunkIdx, Block)>,
    /// Scripted run: no random faults, operations or delays.
    script: Option<Vec<(u64, Action)>>,
    #[cfg(test)]
    bugs: Bugs,
    #[cfg(test)]
    deferred_write_reply: Option<DeferredWriteReply>,
    /// Hashes of what each target sent and of its protocol state after each step, if recorded.
    #[cfg(test)]
    steps: Option<Vec<u64>>,
}

impl Sim {
    pub fn new(seed: u64, cfg: Config) -> Self {
        let mut rng = Rng::new(seed);
        let placement = (0..cfg.chunks)
            .map(|_| place(&mut rng, cfg.nodes, cfg.rf))
            .collect();
        Self::build(rng, cfg, placement, None)
    }

    /// A scripted run with the given placement. The script covers the chaos phase; settling
    /// and checking are as usual.
    pub fn scripted(cfg: Config, placement: Vec<Vec<NodeId>>, script: Vec<(u64, Action)>) -> Self {
        Self::build(Rng::new(1), cfg, placement, Some(script))
    }

    fn build(
        mut rng: Rng,
        cfg: Config,
        placement: Vec<Vec<NodeId>>,
        script: Option<Vec<(u64, Action)>>,
    ) -> Self {
        assert!(
            cfg.chunks <= cfg.uncertainty_budget,
            "chunks exceed uncertainty budget"
        );
        let mut meta = Metadata::default();
        let first_epoch = 1;
        meta.create_volume(
            VOL,
            first_epoch,
            cfg.min_isr,
            cfg.blocks_per_chunk,
            placement.clone(),
        );
        let drift = cfg.timing.drift_ppm;
        let nodes = (0..cfg.nodes)
            .map(|n| {
                let mut replica = Replica::with_chunk_size_and_budget(
                    cfg.blocks_per_chunk,
                    cfg.uncertainty_budget,
                );
                let mut uncertainty = Uncertainty::default();
                for (c, r) in placement.iter().enumerate() {
                    if r.contains(&n) {
                        replica
                            .create_chunk(VOL, c as ChunkIdx, cfg.blocks_per_chunk)
                            .expect("placement fits the uncertainty budget");
                        uncertainty.add_chunk(c as ChunkIdx, cfg.blocks_per_chunk);
                    }
                }
                Node {
                    up: true,
                    inc: 0,
                    clock: Clock::new(1_000_000 + rng.range(0, drift), rng.range(0, 1000 * SEC), 0),
                    admission: ClockAdmissionState::OPEN,
                    pause_until: 0,
                    suspend: None,
                    expected_suspend_fault: false,
                    process: Process::new(1),
                    run_marks: BTreeMap::new(),
                    last_start: None,
                    replica,
                    unborn: BTreeSet::new(),
                    uncertainty,
                    target: None,
                    maintainer: Maintainer::new(n, MAX_MAINTENANCE),
                    maintenance: false,
                    client: BTreeMap::new(),
                    fast: BTreeMap::new(),
                    wake_at: None,
                }
            })
            .collect();
        Self {
            cfg,
            rng,
            now: 0,
            seq: 0,
            events: BinaryHeap::new(),
            payloads: Vec::new(),
            nodes,
            meta,
            first_epoch,
            holds: Holds::default(),
            meta_up: true,
            down_links: BTreeSet::new(),
            slow_links: BTreeMap::new(),
            last_delivery: BTreeMap::new(),
            broken: BTreeSet::new(),
            history: Vec::new(),
            clock_history: Vec::new(),
            issuance_history: Vec::new(),
            mark_history: Vec::new(),
            faulted_processes: BTreeSet::new(),
            chaos: true,
            report: Report::default(),
            check_failure: None,
            trace: std::env::var("FLAMINIO_SIM_TRACE").ok().and_then(|v| {
                let (c, b) = v.split_once(',')?;
                Some((c.parse().ok()?, b.parse().ok()?))
            }),
            script,
            #[cfg(test)]
            bugs: Bugs::default(),
            #[cfg(test)]
            deferred_write_reply: None,
            #[cfg(test)]
            steps: None,
        }
    }

    #[cfg(test)]
    pub fn cfg_mut(&mut self) -> &mut Config {
        &mut self.cfg
    }

    #[cfg(test)]
    pub fn with_bugs(mut self, bugs: Bugs) -> Self {
        self.bugs = bugs;
        self.meta.bugs = bugs.meta;
        for n in &mut self.nodes {
            n.replica.core.bugs = bugs.replica;
        }
        self
    }

    fn at(&mut self, t: u64, ev: Ev) {
        self.payloads.push(Some(ev));
        self.events
            .push(Reverse((t, self.seq, self.payloads.len() - 1)));
        self.seq += 1;
    }

    /// Runs chaos, settles, reads every block and checks the run.
    pub fn run(mut self) -> Result<Report, String> {
        self.run_mut()
    }

    /// The run, and its history's `Debug` text, to compare runs.
    #[cfg(test)]
    pub fn run_with_history(mut self) -> (Result<Report, String>, String) {
        let r = self.run_mut();
        (r, format!("{:?}", self.history))
    }

    /// The run and its steps ([`Sim::steps`]), to compare runs.
    #[cfg(test)]
    pub fn run_with_steps(mut self) -> (Result<Report, String>, Vec<u64>) {
        self.steps = Some(Vec::new());
        let r = self.run_mut();
        (r, self.steps.unwrap_or_default())
    }

    /// Adds the stats of node `node`'s target, before it is replaced or dropped.
    #[cfg(test)]
    fn count_target(&mut self, node: NodeId) {
        if let Some(t) = self.nodes[node as usize].target.as_ref() {
            self.report.waited_pumps += t.stats.waited_pumps;
            self.report.waited_pumps_with_resync += t.stats.waited_pumps_with_resync;
            self.report.waiting_submits += t.stats.waiting_submits;
            self.report.redirected_reads += t.stats.redirected_reads;
            self.report.fast_refused_slow_local += t.stats.fast_refused_slow_local;
            self.report.fast_done_across_judgement += t.stats.fast_done_across_judgement;
        }
    }

    fn run_mut(&mut self) -> Result<Report, String> {
        self.at(self.cfg.chaos, Ev::EndChaos);
        if let Some(script) = self.script.clone() {
            for (t, a) in script {
                self.at(t, Ev::Script(a));
            }
            self.at(self.cfg.chaos, Ev::Controller);
        } else {
            self.at(0, Ev::Controller);
            self.at(self.cfg.fault_every, Ev::Fault);
            for n in 0..self.cfg.nodes {
                self.at(0, Ev::ClientStep { node: n, inc: 0 });
            }
        }
        if self.cfg.maintenance {
            if self.script.is_none() {
                self.at(0, Ev::Drain);
            }
            for node in 0..self.cfg.nodes {
                self.at(0, Ev::Scan { node, inc: 0 });
            }
        }
        let deadline = self.cfg.chaos + self.cfg.settle_limit;
        // Chaos, then settle until the current target is settled.
        loop {
            if !self.chaos && self.settled().is_some() {
                break;
            }
            if self.now > deadline {
                return Err(self.fail("liveness: did not settle"));
            }
            if !self.step_checked()? {
                return Err(self.fail("liveness: no events left"));
            }
            if self.seq > MAX_EVENTS {
                return Err(self.fail("event storm"));
            }
        }
        // Read every block through the settled target.
        let node = self.settled().expect("settled");
        let mut pending = BTreeSet::new();
        for c in 0..self.meta.volume(VOL).expect("volume").chunks.len() as ChunkIdx {
            for b in 0..self.cfg.blocks_per_chunk {
                pending.insert(self.submit(node, c, Extent::new(b, 1), None));
            }
        }
        let read_deadline = self.now + 60 * SEC;
        while pending
            .iter()
            .any(|&op| self.history[op as usize].result.is_none())
        {
            if self.now > read_deadline || !self.step_checked()? {
                return Err(self.fail("liveness: final reads did not complete"));
            }
        }
        // Messages delayed during chaos may still fail a session: settle again.
        while self.settled().is_none() {
            if self.now > read_deadline + self.cfg.settle_limit || !self.step_checked()? {
                return Err(self.fail("liveness: did not settle after the final reads"));
            }
        }
        self.check().map_err(|e| self.fail(&e))?;
        self.report.events = self.seq;
        self.report.ops = self.history.len();
        self.report.completed = self.history.iter().filter(|h| h.result.is_some()).count();
        self.report.suffix_writes = (self.history.iter())
            .filter(|h| h.chunk >= self.cfg.chunks && h.write.is_some() && h.result.is_some())
            .count();
        self.report.final_epoch = self.meta.volume(VOL).expect("volume").epoch;
        for n in &self.nodes {
            let stats = &n.uncertainty.stats;
            self.report.accepted_write_attempts += stats.writes;
            self.report.repair_write_attempts += stats.repairs;
            self.report.uncertainty_prunes += stats.prunes;
            self.report.uncertainty_settles += stats.settles;
        }
        #[cfg(test)]
        for node in 0..self.cfg.nodes {
            self.count_target(node);
        }
        Ok(self.report.clone())
    }

    fn fail(&self, what: &str) -> String {
        let v = self.meta.volume(VOL).expect("volume");
        let targets: Vec<String> = self
            .nodes
            .iter()
            .enumerate()
            .filter_map(|(i, n)| {
                n.target.as_ref().map(|t| {
                    format!(
                        "node {i}: epoch {} deposed {} settled {}: {}",
                        t.epoch(),
                        t.is_deposed(),
                        t.is_settled(),
                        t.describe()
                    )
                })
            })
            .collect();
        format!(
            "{what} at t={}s; meta epoch {} target {:?} isr {:?}; client {:?}; targets [{}]",
            self.now / SEC,
            v.epoch,
            v.target,
            v.chunks.iter().map(|c| &c.isr).collect::<Vec<_>>(),
            self.nodes
                .iter()
                .map(|n| n.client.len())
                .collect::<Vec<_>>(),
            targets.join("; ")
        )
    }

    /// The node whose target holds the current epoch, serves the whole volume and has settled, if
    /// any.
    fn settled(&self) -> Option<NodeId> {
        let v = self.meta.volume(VOL)?;
        let n = v.target?;
        let node = &self.nodes[n as usize];
        let t = node.target.as_ref()?;
        (node.up
            && node.admission.admits(0)
            && node.pause_until <= self.now
            && t.epoch() == v.epoch
            && t.chunk_records().len() == v.chunks.len()
            && t.is_settled()
            && !node.maintenance
            && node.client.is_empty())
        .then_some(n)
    }

    fn step(&mut self) -> bool {
        let Some(Reverse((t, _, idx))) = self.events.pop() else {
            return false;
        };
        assert!(t >= self.now, "scheduler cannot rewind ideal time");
        self.now = t;
        let ev = self.payloads[idx].take().expect("event");
        let scheduled_node = match &ev {
            Ev::Deliver(p) if p.to != META => Some(p.to),
            Ev::Script(
                Action::Read(node, ..) | Action::Write(node, ..) | Action::ClockFault(node, ..),
            )
            | Ev::Wake { node }
            | Ev::ClientStep { node, .. }
            | Ev::Scan { node, .. }
            | Ev::FastDevice { node, .. }
            | Ev::FastDone { node, .. } => Some(*node),
            _ => None,
        };
        if let Some(node) = scheduled_node {
            let until = self.nodes[node as usize].pause_until;
            if until > t {
                if matches!(ev, Ev::Wake { .. }) {
                    self.nodes[node as usize].wake_at = Some(until);
                }
                self.at(until, ev);
                return true;
            }
        }
        match ev {
            Ev::Deliver(p) => self.deliver(p),
            Ev::DeliverSuccess { permit, op, result } => {
                self.clock_history.push(ClockEvent::Delivery {
                    permit,
                    real: self.now,
                });
                self.history[op as usize].result = Some((self.now, result));
            }
            Ev::Wake { node } => {
                let local = self.sample(node);
                let n = &mut self.nodes[node as usize];
                if let Some(local) = local.filter(|_| n.wake_at == Some(t)) {
                    n.wake_at = None;
                    if let Some(tg) = n.target.as_mut() {
                        tg.tick(local);
                    }
                    self.after(node);
                }
            }
            Ev::ClientStep { node, inc } => self.client_step(node, inc),
            Ev::Fault => self.fault(),
            Ev::Drain => self.drain(),
            Ev::Scan { node, inc } => self.scan(node, inc),
            Ev::Resume { node } => {
                let n = &mut self.nodes[node as usize];
                // Host time resumes at the suspend deadline even if a scheduling pause
                // still prevents the process from handling events.
                if n.suspend.is_some_and(|(_, until)| self.now >= until) {
                    n.clock.resume(self.now);
                    n.suspend = None;
                }
                if self.now >= n.pause_until {
                    n.pause_until = 0;
                    let expected = std::mem::take(&mut n.expected_suspend_fault);
                    if expected {
                        self.expected_fault(node);
                    }
                    self.sample(node);
                    self.after(node);
                }
            }
            Ev::Restart { node } => self.restart(node),
            Ev::Heal { a, b } => {
                self.down_links.remove(&(a, b));
            }
            Ev::Unslow { a, b } => {
                self.slow_links.remove(&(a, b));
            }
            Ev::Failover { epoch } => self.failover(epoch),
            Ev::MetaUp => self.meta_up = true,
            Ev::Controller => self.controller(),
            Ev::FastDevice { node, inc, op } => self.fast_device(node, inc, op),
            Ev::FastDone { node, inc, op } => self.fast_done(node, inc, op),
            Ev::EndChaos => self.end_chaos(),
            Ev::Script(a) => self.script_step(a),
        }
        true
    }

    fn step_checked(&mut self) -> Result<bool, String> {
        if let Some(error) = self.check_failure.take() {
            return Err(self.fail(&error));
        }
        let stepped = self.step();
        if let Some(error) = self.check_failure.take() {
            return Err(self.fail(&error));
        }
        Ok(stepped)
    }

    fn expected_fault(&mut self, node: NodeId) {
        self.faulted_processes
            .insert((node, self.nodes[node as usize].inc));
        self.clock_history.push(ClockEvent::Fault {
            node,
            process: self.nodes[node as usize].inc,
            real: self.now,
        });
    }

    fn sample(&mut self, node: NodeId) -> Option<Time> {
        let n = &mut self.nodes[node as usize];
        if !n.up || !n.admission.admits(0) {
            return None;
        }
        match n.clock.observe(self.now) {
            Ok(local) => Some(local),
            Err(reason) => {
                self.faulted_processes.insert((node, n.inc));
                self.clock_history.push(ClockEvent::Fault {
                    node,
                    process: n.inc,
                    real: self.now,
                });
                #[cfg(test)]
                if self.bugs.skip_clock_invalidation {
                    return Some(n.clock.local(self.now));
                }
                n.admission = n.admission.quarantine(reason);
                n.process.quarantine();
                self.report.clock_faults += 1;
                if let Some(target) = &mut n.target {
                    target.invalidate_clock();
                }
                n.replica.core.invalidate_clock();
                n.wake_at = None;
                self.check_uncertainty(node);
                None
            }
        }
    }

    fn admit(&mut self, node: NodeId, generation: u64, success: bool) -> bool {
        let n = &self.nodes[node as usize];
        if !n.admission.admits(generation) {
            return false;
        }
        self.clock_history.push(ClockEvent::Admission {
            node,
            process: n.inc,
            generation,
            real: self.now,
            success,
        });
        if generation != 0 || self.faulted_processes.contains(&(node, n.inc)) {
            self.check_failure.get_or_insert_with(|| format!("clock admission invariant: node {node} process {} success={success} after fault", n.inc));
            return false;
        }
        if success {
            self.report.clock_permits += 1;
        }
        true
    }

    fn permit_success(&mut self, node: NodeId, generation: u64, op: u64, result: OpResult<Data>) {
        if self.admit(node, generation, true) {
            let permit = self.clock_history.len() - 1;
            self.at(self.now + 1, Ev::DeliverSuccess { permit, op, result });
        }
    }

    fn check_uncertainty(&mut self, node: NodeId) {
        let n = &self.nodes[node as usize];
        match n.uncertainty.check_core(&n.replica.core, VOL) {
            Ok(checked) => {
                self.report.uncertainty_checks += 1;
                self.report.coarsened_checks += u64::from(checked.coarsened);
                self.report.restart_covered_reports += checked.restarted_chunks as u64;
            }
            Err(error) => {
                self.check_failure
                    .get_or_insert_with(|| format!("node {node}: {error}"));
            }
        }
    }

    fn link_down(&self, a: NodeId, b: NodeId) -> bool {
        a != b && self.down_links.contains(&(a.min(b), a.max(b)))
    }

    fn up(&self, n: NodeId) -> bool {
        if n == META {
            self.meta_up
        } else {
            self.nodes[n as usize].up && self.nodes[n as usize].admission.admits(0)
        }
    }

    fn inc(&self, n: NodeId) -> u64 {
        if n == META {
            0
        } else {
            self.nodes[n as usize].inc
        }
    }

    fn send(&mut self, from: NodeId, to: NodeId, conn: Conn, mut body: Body) {
        // Draw only for eligible requests above a nonzero rate, so ordinary seeds and the
        // fault-free settle phase keep their existing traffic and random stream. Local
        // replicas pass through this same path.
        if self.chaos {
            if self.cfg.forge_epoch_pct > 0
                && let Body::ToReplica(m) = &mut body
            {
                let bound = match &mut m.body {
                    crate::msg::Request::Write {
                        prune: Some(bound), ..
                    }
                    | crate::msg::Request::Settle { below: bound, .. } => Some(bound),
                    _ => None,
                };
                if let Some(bound) = bound
                    && let Some(epoch) = m.epoch.checked_add(1)
                    && self.rng.pct(self.cfg.forge_epoch_pct)
                {
                    bound.epoch = epoch;
                    self.report.forged_epoch_requests += 1;
                }
            }
            if self.cfg.invalid_fenced_pct > 0
                && let Body::FromReplica(m) = &mut body
                && matches!(m.body, Response::Fenced { .. })
                && self.rng.pct(self.cfg.invalid_fenced_pct)
            {
                // Each corruption has at most two rows and one extent. Avoid arithmetic
                // overflow/empty extents here so a validation mutant reaches the authority
                // checker rather than panicking inside unrelated extent operations.
                m.body = match self.rng.range(0, 4) {
                    0 => Response::Ok,
                    1 => Response::Fenced {
                        uncertain: vec![(
                            self.meta.volume(VOL).expect("volume").chunks.len() as ChunkIdx,
                            vec![],
                        )],
                    },
                    2 => Response::Fenced {
                        uncertain: vec![(0, vec![]), (0, vec![])],
                    },
                    3 => Response::Fenced {
                        uncertain: vec![(0, vec![Extent::new(self.cfg.blocks_per_chunk, 1)])],
                    },
                    _ => Response::Fenced {
                        uncertain: vec![(1, vec![]), (0, vec![])],
                    },
                };
                self.report.invalid_fenced_replies += 1;
            }
        }
        let key = (from, to, conn);
        let random = self.chaos && self.script.is_none();
        let lost = !self.up(to)
            || self.link_down(from, to)
            || self.broken.contains(&key)
            || (conn.is_none() && random && self.rng.pct(1));
        if lost {
            self.break_conn(from, to, conn);
            return;
        }
        let slow = self.slow_links.get(&(from.min(to), from.max(to))).copied();
        let latency = if from == to {
            let (lo, hi) = slow.unwrap_or((5, 50));
            self.rng.range(lo, hi)
        } else if random && self.rng.pct(self.cfg.spike_pct) {
            self.rng.range(500 * MS, 8 * SEC)
        } else if let Some((lo, hi)) = slow {
            self.rng.range(lo, hi)
        } else if self.script.is_some() {
            500
        } else {
            self.rng.range(100, 2 * MS)
        };
        let mut t = self.now + latency;
        if conn.is_some() {
            let last = self.last_delivery.entry(key).or_insert(0);
            t = t.max(*last);
            *last = t;
        }
        let to_inc = self.inc(to);
        self.at(
            t,
            Ev::Deliver(Packet {
                from,
                to,
                to_inc,
                conn,
                body,
            }),
        );
    }

    fn break_conn(&mut self, a: NodeId, b: NodeId, conn: Conn) {
        if conn.is_some() {
            self.broken.insert((a, b, conn));
            self.broken.insert((b, a, conn));
        }
    }

    fn deliver(&mut self, p: Packet) {
        let key = (p.from, p.to, p.conn);
        if !self.up(p.to)
            || p.to_inc != self.inc(p.to)
            || self.link_down(p.from, p.to)
            || self.broken.contains(&key)
        {
            self.break_conn(p.from, p.to, p.conn);
            return;
        }
        if p.to != META && self.sample(p.to).is_none() {
            return;
        }
        match p.body {
            Body::ToReplica(m) => {
                if matches!(m.body, crate::msg::Request::Hello { .. })
                    && !self.admit(p.to, 0, false)
                {
                    return;
                }
                if let Some((tc, tb)) = self.trace {
                    use crate::msg::Request as R;
                    let watched = match m.body {
                        R::Write { chunk, ext, .. }
                        | R::Copy { chunk, ext, .. }
                        | R::Read { chunk, ext }
                        | R::Digest { chunk, ext }
                        | R::Mapped { chunk, ext }
                        | R::Discard { chunk, ext } => chunk == tc && ext.contains(tb),
                        R::BeginResync { chunk } | R::Settle { chunk, .. } => chunk == tc,
                        R::Hello { .. } => true,
                        R::Heartbeat => false,
                    };
                    if watched {
                        let before = self.nodes[p.to as usize].replica.block(VOL, tc, tb);
                        let r = self.nodes[p.to as usize].replica.clone().handle(&m);
                        let mut probe = self.nodes[p.to as usize].replica.clone();
                        probe.handle(&m);
                        eprintln!(
                            "{:>10} {}->{} e{} s{} {:?} | block {:?}->{:?} reply {:?}",
                            self.now,
                            p.from,
                            p.to,
                            m.epoch,
                            m.session,
                            m.body,
                            before,
                            probe.block(VOL, tc, tb),
                            r.map(|r| r.body)
                        );
                    }
                }
                let n = &mut self.nodes[p.to as usize];
                let blocks = self.cfg.blocks_per_chunk;
                if let crate::msg::Request::Hello { chunks } = &m.body
                    && m.epoch >= n.replica.core.fenced(VOL)
                {
                    for &c in chunks.iter().filter(|c| n.unborn.remove(c)) {
                        n.replica
                            .create_chunk(VOL, c, blocks)
                            .expect("a growth fits the uncertainty budget");
                        n.uncertainty.add_chunk(c, blocks);
                    }
                }
                let reply = n.replica.handle_observed(&m, |action| {
                    n.uncertainty.observe(&m, action, blocks);
                });
                if let Some(FromReplica {
                    body: Response::Fenced { uncertain },
                    ..
                }) = &reply
                    && let Err(error) = n.uncertainty.check_report(uncertain)
                {
                    self.check_failure.get_or_insert(error);
                }
                self.check_uncertainty(p.to);
                if self.check_failure.is_some() {
                    return;
                }
                if let Some(r) = reply {
                    #[cfg(test)]
                    if let Some(deferred) = self.deferred_write_reply.as_mut()
                        && deferred.node == p.to
                        && deferred.completed.is_none()
                        && matches!(m.body, crate::msg::Request::Write { .. })
                    {
                        deferred.completed = Some((p.from, p.conn, r));
                        return;
                    }
                    self.send(p.to, p.from, p.conn, Body::FromReplica(r));
                }
            }
            Body::FromReplica(m) => {
                // A client read from the target's own replica may fail instead, during chaos
                // only: the final reads after settling must all complete. Nothing is drawn at a
                // rate of 0, so such seeds run as they did before (docs/issues/5).
                let pct = self.cfg.local_read_fail_pct;
                let fail = pct > 0
                    && self.chaos
                    && p.from == p.to
                    && matches!(m.body, Response::Data(_))
                    && self.nodes[p.to as usize].target.as_ref().is_some_and(|t| {
                        m.epoch == t.epoch() && t.client_read_of(p.from, m.req).is_some()
                    })
                    && self.rng.pct(pct);
                let n = &mut self.nodes[p.to as usize];
                let local = n.clock.local(self.now);
                if let Some(t) = n.target.as_mut() {
                    // Only the target that still owns this exact pending Hello can gain
                    // authority from the reply: old replies and dead/replaced targets must not
                    // be associated anew.
                    let invalid_hello = m.vol == VOL
                        && !matches!(m.body, Response::Stale { .. })
                        && t.awaits_hello(p.from, m.epoch, m.session, m.req)
                        && !valid_fenced(
                            &m.body,
                            t.chunk_records().len() as ChunkIdx,
                            self.cfg.blocks_per_chunk,
                        );
                    let before = invalid_hello.then(|| t.fenced_authority(p.from));
                    // A report the target ignores (a stale session) leaves the reply to it.
                    if fail && t.on_read_failed(local, p.from, m.epoch, m.session, m.req) {
                        self.report.failed_local_reads += 1;
                    } else {
                        t.on_reply(local, p.from, &m);
                    }
                    if let Some(before) = before
                        && let Err(error) =
                            check_fenced_authority(&before, &t.fenced_authority(p.from))
                    {
                        self.check_failure.get_or_insert(error);
                    }
                }
                self.after(p.to);
            }
            Body::MetaReq { req, body } => {
                if let MetaRequest::ChangeIsr { changes, .. } = &body
                    && changes.len() > MAX_CHANGES_PER_REQUEST
                {
                    // Production refuses before touching metadata. The adapter's failure
                    // supplies no authoritative view, so the target must time out.
                    return;
                }
                let before: Vec<Vec<NodeId>> = self
                    .meta
                    .volume(VOL)
                    .expect("volume")
                    .chunks
                    .iter()
                    .map(|c| c.replicas.clone())
                    .collect();
                let reply = self.meta_handle(&body);
                // A move dropped its source: that copy is gone for good.
                let after = &self.meta.volume(VOL).expect("volume").chunks;
                for (c, old) in before.iter().enumerate() {
                    for &n in old.iter().filter(|n| !after[c].replicas.contains(n)) {
                        if self.trace.is_some() {
                            eprintln!(
                                "{:>10} chunk {c} moved off node {n}: deleted there",
                                self.now
                            );
                        }
                        self.report.maintenance_moves +=
                            u64::from(self.nodes[p.from as usize].maintenance);
                        self.nodes[n as usize]
                            .replica
                            .remove_chunk(VOL, c as ChunkIdx);
                        self.nodes[n as usize]
                            .uncertainty
                            .remove_chunk(c as ChunkIdx);
                    }
                }
                for n in 0..self.cfg.nodes {
                    self.check_uncertainty(n);
                }
                if self.trace.is_some() {
                    eprintln!(
                        "{:>10} meta from {}: {body:?} -> {reply:?}",
                        self.now, p.from
                    );
                }
                self.send(META, p.from, None, Body::MetaRep { req, reply });
            }
            Body::MetaRep { req, reply } => {
                let n = &mut self.nodes[p.to as usize];
                let local = n.clock.local(self.now);
                if let Some(t) = n.target.as_mut() {
                    let taken = t.accepts_meta_reply(req);
                    t.on_meta(local, req, &reply);
                    if taken && let Err(error) = check_adopted(t, &reply) {
                        self.check_failure.get_or_insert(error);
                    }
                }
                self.after(p.to);
            }
            Body::Start { view, credentials } => self.start_target(p.to, view, credentials),
            Body::List => {
                let v = self.meta.volume(VOL).expect("volume");
                let named = v.target == Some(p.from) && v.hold == Hold::Maintenance;
                let list = named.then_some((VOL, v.epoch)).into_iter().collect();
                self.send(META, p.from, None, Body::Listed(list));
            }
            Body::Listed(list) => {
                let n = &mut self.nodes[p.to as usize];
                n.sync_busy();
                n.maintainer.on_list(n.clock.local(self.now), &list);
                self.maintain(p.to, None);
            }
            Body::Maintain { req, nonce } => {
                let (reply, credentials) = match req {
                    MetaRequest::StartMaintenance { node, .. } => self.issue(&req, node, nonce),
                    _ => (self.meta_handle(&req), None),
                };
                if self.trace.is_some() {
                    eprintln!("{:>10} meta: {req:?} -> {reply:?}", self.now);
                }
                let body = Body::Maintained {
                    req,
                    reply,
                    credentials,
                };
                self.send(META, p.from, None, body);
            }
            Body::Maintained {
                req,
                reply,
                credentials,
            } => {
                let n = &mut self.nodes[p.to as usize];
                n.sync_busy();
                match (req, &reply) {
                    (MetaRequest::Get { .. }, MetaReply::Applied { vol, view }) => {
                        let local = n.clock.local(self.now);
                        n.maintainer.on_view(local, *vol, Some(view));
                    }
                    (MetaRequest::StartMaintenance { .. }, MetaReply::Applied { vol, view }) => {
                        n.maintainer.on_started(*vol, view);
                    }
                    (MetaRequest::EndMaintenance { vol, .. }, _) => {
                        if let Some(attempt) = n.maintainer.end_attempt(&vol) {
                            n.maintainer.on_end_answered(&vol, attempt);
                        }
                    }
                    _ => {}
                }
                self.maintain(p.to, credentials);
            }
        }
    }

    /// The metadata service handles a request, checked against the record of holds.
    fn meta_handle(&mut self, req: &MetaRequest) -> MetaReply {
        let reply = self.meta.handle(req);
        if let MetaReply::Applied { view, .. } = &reply {
            if let Err(error) = self.holds.check(req) {
                self.check_failure.get_or_insert(error);
            }
            self.holds.apply(req, view.epoch);
            if view.held() != self.holds.held() {
                self.check_failure.get_or_insert_with(|| {
                    let (hold, holds) = (view.hold, self.holds);
                    format!("hold lost: {req:?} left the record {hold:?}, not {holds:?}")
                });
            }
        }
        reply
    }

    #[cfg(test)]
    fn attach(&mut self, node: NodeId) -> Option<(VolumeMeta, Credentials)> {
        self.client_attach(&MetaRequest::Attach { vol: VOL, node }, node)
    }

    /// A client attach. `None` also if it applied without a new epoch: a repeated publish.
    fn client_attach(
        &mut self,
        req: &MetaRequest,
        node: NodeId,
    ) -> Option<(VolumeMeta, Credentials)> {
        if !self.meta_up || self.meta.volume(VOL)?.epoch == u64::MAX {
            return None;
        }
        let nonce = self.nodes[node as usize].process.nonce;
        match self.issue(req, node, nonce) {
            (MetaReply::Applied { view, .. }, Some(credentials)) => Some((view, credentials)),
            _ => None,
        }
    }

    /// The metadata service handles a request that takes an epoch, and signs its handoff.
    fn issue(
        &mut self,
        req: &MetaRequest,
        node: NodeId,
        nonce: u64,
    ) -> (MetaReply, Option<Credentials>) {
        let before = self.meta.volume(VOL).expect("volume").epoch;
        let reply = self.meta_handle(req);
        let view = match &reply {
            MetaReply::Applied { view, .. } if view.epoch != before => view,
            _ => return (reply, None),
        };
        let record = Issuance {
            before_epoch: before,
            committed_epoch: view.epoch,
            committed_target: node,
            nonce,
            capability: Capability {
                volume: VOL,
                node,
                incarnation: self.first_epoch,
                epoch: view.epoch,
            },
            authorized: true,
        };
        if let Err(error) = record.check() {
            self.check_failure.get_or_insert(error);
            return (reply, None);
        }
        let credentials = record.credentials(self.issuance_history.len());
        self.issuance_history.push(record);
        (reply, Some(credentials))
    }

    fn start_target(&mut self, node: NodeId, view: VolumeMeta, credentials: Credentials) {
        let timing = self.cfg.timing;
        let Some(local) = self.sample(node) else {
            return;
        };
        if !self.admit(node, 0, false) {
            return;
        }
        let n = &mut self.nodes[node as usize];
        if n.target.as_ref().is_some_and(|t| t.epoch() >= view.epoch) {
            return;
        }
        // The kind of an epoch is the record's (docs/issues/17, S9).
        let maintenance = view.hold == Hold::Maintenance;
        if maintenance && n.target.is_some() {
            return;
        }
        #[cfg(test)]
        self.count_target(node);
        let expected = Capability {
            volume: VOL,
            node,
            incarnation: self.first_epoch,
            epoch: view.epoch,
        };
        let n = &mut self.nodes[node as usize];
        #[cfg(test)]
        let skip_mark = maintenance && self.bugs.maintenance_skips_run_mark;
        #[cfg(not(test))]
        let skip_mark = false;
        let mark = n.run_marks.get(&VOL).copied().filter(|_| !skip_mark);
        if !crate::admission::target_epoch_allowed(
            view.epoch,
            mark.unwrap_or(0),
            n.replica.core.fenced(VOL),
        ) {
            return;
        }
        // Applying the coherent higher metadata epoch retires the previous lifetime first.
        n.process.stop();
        if !n
            .process
            .start(&credentials, expected, process_handoff::Mutation::None)
        {
            return;
        }
        if let Err(error) = process_handoff::check_start(
            &self.issuance_history,
            &credentials,
            n.process.nonce,
            expected,
        ) {
            self.check_failure.get_or_insert(error);
            return;
        }
        // Models the driver's complete file-sync/rename/directory-sync acknowledgement.
        // This precedes Target::new, whose first outputs are Hello, even with no local chunk.
        if !skip_mark {
            n.run_marks.insert(VOL, view.epoch);
            self.mark_history.push(run_marks::Event::Persist {
                node,
                volume: VOL,
                epoch: view.epoch,
            });
        }
        self.mark_history.push(run_marks::Event::Start {
            node,
            volume: VOL,
            process: n.inc,
            epoch: view.epoch,
        });
        n.last_start = Some((view.clone(), credentials));
        // The previous target on this node goes away: its operations stay unanswered.
        n.client.clear();
        n.fast.clear();
        if n.maintenance
            && let Some(old) = &n.target
        {
            // A client's attach ends the maintenance target (docs/issues/17, S12).
            let epoch = old.epoch();
            n.maintainer.on_ended(local, VOL, epoch, End::Detached);
        }
        n.maintenance = maintenance;
        self.report.maintenance_starts += u64::from(maintenance);
        #[allow(unused_mut)]
        let mut t = Target::new(node, VOL, &view, timing, self.cfg.max_io, local);
        t.set_max_bulk(self.cfg.max_bulk);
        t.set_max_mapped(self.cfg.max_mapped);
        t.set_max_digest(self.cfg.max_digest);
        if let Some(cfg) = self.cfg.latency {
            t.set_latency(cfg).expect("a valid latency configuration");
        }
        #[cfg(test)]
        {
            t.bugs = self.bugs.target;
            // Outputs of `new` were produced before the bugs were set; they are only Hellos.
        }
        n.target = Some(t);
        self.after(node);
        self.maintain(node, None);
    }

    /// The node's target goes away: its operations stay unanswered.
    fn end_target(&mut self, node: NodeId) {
        #[cfg(test)]
        self.count_target(node);
        let n = &mut self.nodes[node as usize];
        n.process.stop();
        n.target = None;
        n.maintenance = false;
        n.client.clear();
        n.fast.clear();
        n.wake_at = None;
    }

    fn scan(&mut self, node: NodeId, inc: u64) {
        let n = &self.nodes[node as usize];
        if n.inc != inc || !n.up {
            return;
        }
        // A deposed client target's device closes, and the target with it.
        if !n.maintenance && n.target.as_ref().is_some_and(|t| t.is_deposed()) {
            self.end_target(node);
        }
        let next = if self.script.is_some() {
            SEC
        } else {
            self.rng.range(500 * MS, 5 * SEC)
        };
        self.at(self.now + next, Ev::Scan { node, inc });
        if self.sample(node).is_some() {
            self.send(node, META, None, Body::List);
        }
    }

    /// Carries out what the node's `Maintainer` decided. `credentials` are those of the answer it
    /// just took.
    fn maintain(&mut self, node: NodeId, mut credentials: Option<Credentials>) {
        loop {
            let out = self.nodes[node as usize].maintainer.take_output();
            if out.is_empty() {
                return;
            }
            for o in out {
                let req = match o {
                    Maintain::Get(vol) => MetaRequest::Get { vol },
                    Maintain::StartMaintenance(vol) => MetaRequest::StartMaintenance { vol, node },
                    Maintain::EndMaintenance(vol, epoch) => {
                        MetaRequest::EndMaintenance { vol, node, epoch }
                    }
                    Maintain::Start { vol, view } => {
                        let epoch = view.epoch;
                        if let Some(credentials) = credentials.take() {
                            self.start_target(node, view, credentials);
                        }
                        let n = &mut self.nodes[node as usize];
                        if n.target.as_ref().is_none_or(|t| t.epoch() != epoch) {
                            let local = n.clock.local(self.now);
                            n.maintainer.on_ended(local, vol, epoch, End::StartFailed);
                        }
                        continue;
                    }
                    Maintain::End { why, .. } => {
                        self.end_maintenance(node, why);
                        continue;
                    }
                };
                let nonce = self.nodes[node as usize].process.nonce;
                self.send(node, META, None, Body::Maintain { req, nonce });
            }
        }
    }

    /// Ends the node's maintenance target. [`Sim::maintain`] follows.
    fn end_maintenance(&mut self, node: NodeId, why: End) {
        let n = &mut self.nodes[node as usize];
        let Some(epoch) = n.target.as_ref().map(Target::epoch) else {
            return;
        };
        let local = n.clock.local(self.now);
        self.end_target(node);
        let n = &mut self.nodes[node as usize];
        n.maintainer.on_ended(local, VOL, epoch, why);
    }

    /// Routes a node's target outputs and schedules its next wakeup.
    fn after(&mut self, node: NodeId) {
        let healthy = self.sample(node).is_some();
        let n = &mut self.nodes[node as usize];
        let Some(t) = n.target.as_mut() else {
            return;
        };
        let out = t.take_output();
        let mut events = t.take_events();
        // Not in the steps: judged or not, a run without a slow node takes the same ones.
        events.retain(|e| !matches!(e, Event::LatencyJudgement(_)));
        events.retain(|e| {
            !matches!(e, Event::ResyncSummary(_)) || {
                self.report.resync_summaries += 1;
                false
            }
        });
        #[cfg(test)]
        if let Some(steps) = &mut self.steps {
            steps.push(step_hash(&(self.now, node, &out, &events), t));
        }
        #[cfg(test)]
        if let Some(asks) = t.stats.unusable.iter().position(|&n| n > 0) {
            let lines = [
                "read sent to an unusable member",
                "resync asked an unusable member",
                "fast read admitted on an unusable member",
            ];
            self.check_failure
                .get_or_insert_with(|| format!("{} on node {node}", lines[asks]));
        }
        if let Some(error) = t.resync_rounds().find_map(|r| check::resync_round(r).err()) {
            self.check_failure.get_or_insert(error);
        }
        let epoch = t.epoch();
        let local = n.clock.local(self.now);
        let wake = t
            .next_wakeup(local)
            .and_then(|l| n.clock.real_at(l, self.now))
            .map(|real| real.max(self.now + 1));
        for o in out {
            if !healthy {
                if let Output::Done { op, .. } = o {
                    self.nodes[node as usize].client.remove(&op);
                }
                continue;
            }
            match o {
                Output::Send { to, msg } => {
                    if !self.admit(node, 0, false) {
                        continue;
                    }
                    if let Some((tc, tb)) = self.trace
                        && let crate::msg::Request::Write {
                            chunk,
                            ext,
                            ref data,
                            ..
                        } = msg.body
                        && chunk == tc
                        && ext.contains(tb)
                    {
                        eprintln!(
                            "{:>10} send {node}->{to} s{} write {ext:?} {data:?}",
                            self.now, msg.session
                        );
                    }
                    let conn = Some((msg.epoch, msg.session));
                    self.send(node, to, conn, Body::ToReplica(msg));
                }
                Output::Meta { req, body } => {
                    if let MetaRequest::ChangeIsr { changes, .. } = &body {
                        self.report.max_meta_batch = self.report.max_meta_batch.max(changes.len());
                    }
                    self.send(node, META, None, Body::MetaReq { req, body })
                }
                Output::Done { op, result } => {
                    if let Some((tc, tb)) = self.trace {
                        let h = &self.history[op as usize];
                        if h.chunk == tc && h.ext.contains(tb) {
                            eprintln!(
                                "{:>10} done op {op} on node {node}: write {:?} -> {result:?}",
                                self.now, h.write
                            );
                        }
                    }
                    self.nodes[node as usize].client.remove(&op);
                    let h = &mut self.history[op as usize];
                    debug_assert_eq!(h.epoch, epoch);
                    match result {
                        OpResult::Failed | OpResult::Unreadable => {}
                        r => {
                            let _ = h;
                            self.permit_success(node, 0, op, r);
                        }
                    }
                }
            }
        }
        if let Some(w) = wake.filter(|_| healthy) {
            let n = &mut self.nodes[node as usize];
            if n.wake_at.is_none_or(|cur| w < cur) {
                n.wake_at = Some(w);
                self.at(w, Ev::Wake { node });
            }
        }
        let n = &self.nodes[node as usize];
        if healthy && n.maintenance && n.target.as_ref().is_some_and(|t| t.is_deposed()) {
            self.end_maintenance(node, End::Deposed);
            self.maintain(node, None);
        }
    }

    /// Submits a client operation. A write puts the same value in every block of its extent.
    fn submit(&mut self, node: NodeId, chunk: ChunkIdx, ext: Extent, write: Option<Value>) -> u64 {
        let op = self.history.len() as u64;
        let sampled = self.sample(node);
        let n = &mut self.nodes[node as usize];
        assert!(!n.maintenance, "client I/O to a maintenance target");
        let t = n.target.as_mut().expect("target");
        self.history.push(HistOp {
            epoch: t.epoch(),
            chunk,
            ext,
            write,
            invoke: self.now,
            result: None,
        });
        n.client.insert(op, (chunk, ext));
        let Some(local) = sampled else {
            n.client.remove(&op);
            return op;
        };
        if write.is_none() && self.cfg.fast_reads && self.fast_read(node, op, chunk, ext) {
            return op;
        }
        let n = &mut self.nodes[node as usize];
        let t = n.target.as_mut().expect("target");
        let kind = match write {
            Some(value) => Op::Write {
                chunk,
                ext,
                data: vec![value; ext.len as usize],
            },
            None => Op::Read { chunk, ext },
        };
        t.submit(local, op, kind);
        self.after(node);
        op
    }

    /// Starts a fast read if the target admits it: the local replica's rules (fencing, the
    /// session) apply now, its device read happens later, and the target completes it after
    /// that, as in the data plane. Returns false if it must go through the queue.
    fn fast_read(&mut self, node: NodeId, op: u64, chunk: ChunkIdx, ext: Extent) -> bool {
        let Some(local) = self.sample(node) else {
            return false;
        };
        let n = &mut self.nodes[node as usize];
        let t = n.target.as_mut().expect("target");
        let Some(fr) = t.try_fast_read(local, chunk, ext) else {
            return false;
        };
        let epoch = t.epoch();
        let msg = ToReplica {
            vol: VOL,
            epoch,
            session: fr.session,
            req: u64::MAX,
            body: crate::msg::Request::<Data>::Read { chunk, ext },
        };
        let admitted = matches!(
            n.replica.core.handle(&msg),
            crate::replica::Action::Read { .. }
        );
        if !admitted {
            // Refused by the replica (fenced at a newer epoch, or another session): back to
            // the queue, where its reply deposes the target or times out.
            let ok = t.finish_fast_read(local, fr, false);
            debug_assert!(!ok);
            self.after(node);
            return false;
        }
        n.fast.insert(
            op,
            Fast {
                fr,
                epoch,
                data: None,
                generation: n.admission.generation(),
            },
        );
        // A device read: usually quick, sometimes slow enough to outlast a lease.
        let delay = if self.rng.pct(95) {
            self.rng.range(10, 3 * MS)
        } else {
            self.rng.range(MS, 2 * self.cfg.timing.lease)
        };
        let inc = n.inc;
        self.at(self.now + delay, Ev::FastDevice { node, inc, op });
        true
    }

    fn fast_device(&mut self, node: NodeId, inc: u64, op: u64) {
        let n = &mut self.nodes[node as usize];
        if n.inc != inc {
            return;
        }
        let Some(f) = n.fast.get_mut(&op) else {
            return;
        };
        let (chunk, ext) = (f.fr.chunk, f.fr.ext);
        // The replica may have lost the chunk since (a move dropped it): the read fails.
        f.data = ext
            .blocks()
            .map(|b| n.replica.block(VOL, chunk, b))
            .collect::<Option<Vec<Value>>>();
        let delay = self.rng.range(1, 300);
        self.at(self.now + delay, Ev::FastDone { node, inc, op });
    }

    fn fast_done(&mut self, node: NodeId, inc: u64, op: u64) {
        let sampled = self.sample(node);
        let n = &mut self.nodes[node as usize];
        if n.inc != inc {
            return;
        }
        let Some(f) = n.fast.remove(&op) else {
            return;
        };
        let Some(local) = sampled else {
            n.client.remove(&op);
            return;
        };
        let generation = f.generation;
        // The local replica still fenced at the read's epoch: no newer target can have written
        // to it while the device read was under way (spec §5, fast reads).
        let fenced = n.replica.core.fenced(VOL) == f.epoch;
        #[cfg(test)]
        let fenced = fenced || self.bugs.target.fast_read_no_fence_check;
        let Some(t) = n.target.as_mut().filter(|t| t.epoch() == f.epoch) else {
            return;
        };
        let (chunk, ext) = (f.fr.chunk, f.fr.ext);
        if t.finish_fast_read(local, f.fr, f.data.is_some() && fenced)
            && let Some(data) = f.data
        {
            n.client.remove(&op);
            self.permit_success(node, generation, op, OpResult::Read(data));
        } else {
            t.submit(local, op, Op::Read { chunk, ext });
        }
        self.after(node);
    }

    fn client_step(&mut self, node: NodeId, inc: u64) {
        let n = &self.nodes[node as usize];
        if !self.chaos || n.inc != inc || !n.up {
            return;
        }
        let target = (n.target.as_ref()).filter(|t| !n.maintenance && !t.is_deposed());
        let attached = target.map(|t| t.chunk_records().len() as u64);
        let busy: Vec<(ChunkIdx, Extent)> = n.client.values().copied().collect();
        let (lo, hi) = self.cfg.client_every;
        let next = self.now + self.rng.range(lo, hi);
        self.at(next, Ev::ClientStep { node, inc });
        let Some(chunks) = attached.filter(|_| self.history.len() < self.cfg.max_ops) else {
            return;
        };
        let chunk = self.rng.range(0, chunks - 1) as ChunkIdx;
        let bpc = self.cfg.blocks_per_chunk;
        let start = self.rng.range(0, bpc as u64 - 1) as Block;
        let len = self.rng.range(1, self.cfg.max_op.min(bpc - start) as u64) as Block;
        let ext = Extent::new(start, len);
        // One operation in flight per block, and at most MAX_OPS per block in the history.
        let crowded = ext.blocks().any(|b| {
            self.history
                .iter()
                .filter(|h| h.chunk == chunk && h.ext.contains(b))
                .count()
                >= check::MAX_OPS - 2
        });
        if crowded || busy.iter().any(|(c, x)| *c == chunk && x.overlaps(&ext)) {
            return;
        }
        // Values are unique: the operation id, plus one so that 0 stays "never written".
        let write = (!self.rng.pct(self.cfg.read_pct)).then_some(self.history.len() as Value + 1);
        self.submit(node, chunk, ext, write);
    }

    fn script_step(&mut self, a: Action) {
        let key = |a: NodeId, b: NodeId| (a.min(b), a.max(b));
        match a {
            Action::ProcessPause(node, duration) | Action::HostSuspend(node, duration) => {
                let suspended = matches!(a, Action::HostSuspend(..));
                let n = &mut self.nodes[node as usize];
                let until = self.now + duration;
                n.pause_until = n.pause_until.max(until);
                if suspended {
                    let (since, previous_until) = n.suspend.unwrap_or((self.now, self.now));
                    if n.suspend.is_none() {
                        n.clock.suspend(self.now, false);
                    }
                    let until = previous_until.max(until);
                    n.suspend = Some((since, until));
                    n.expected_suspend_fault |= until - since > 1_000;
                    self.report.host_suspends += 1;
                } else {
                    self.report.process_pauses += 1;
                }
                self.at(self.now + duration, Ev::Resume { node });
            }
            Action::ClockFault(node, fault) => {
                self.expected_fault(node);
                self.nodes[node as usize].clock.inject(fault);
                self.sample(node);
                self.after(node);
            }
            Action::Restart(node) => {
                self.crash(node);
                self.restart(node);
            }
            Action::VirtualClockStop(..) | Action::SnapshotRollback(..) => {
                self.check_failure.get_or_insert(
                    "excluded clock environment: physical-boottime-v1 profile refusal".into(),
                );
            }
            Action::Unhold(node) => {
                self.meta_handle(&MetaRequest::Unhold { vol: VOL, node });
            }
            Action::AttachMaintenance(node) => {
                self.meta_handle(&MetaRequest::AttachMaintenance { vol: VOL, node });
            }
            Action::Move(chunk, from, to) => {
                self.meta_handle(&MetaRequest::MoveReplica {
                    vol: VOL,
                    chunk,
                    from,
                    to,
                });
            }
            Action::Grow(nodes) => self.grow(vec![nodes.to_vec()]),
            Action::Attach(node) | Action::Publish(node) | Action::AgentRestart(node) => {
                let req = match a {
                    Action::Publish(_) => MetaRequest::Publish { vol: VOL, node },
                    Action::AgentRestart(_) => MetaRequest::Restart { vol: VOL, node },
                    _ => MetaRequest::Attach { vol: VOL, node },
                };
                if let Some((view, credentials)) = self.client_attach(&req, node) {
                    self.report.failovers += 1;
                    self.send(META, node, None, Body::Start { view, credentials });
                }
            }
            Action::Cut(a, b) => {
                self.down_links.insert(key(a, b));
            }
            Action::Heal(a, b) => {
                self.down_links.remove(&key(a, b));
            }
            Action::Slow(a, b, latency) => {
                self.slow_links.insert(key(a, b), (latency, latency));
            }
            Action::Read(node, chunk, block) | Action::Write(node, chunk, block) => {
                let n = &self.nodes[node as usize];
                let ext = Extent::new(block, 1);
                let busy = n
                    .client
                    .values()
                    .any(|&(c, x)| c == chunk && x.overlaps(&ext));
                if n.up
                    && !busy
                    && !n.maintenance
                    && n.target.as_ref().is_some_and(|t| !t.is_deposed())
                {
                    let write =
                        matches!(a, Action::Write(..)).then_some(self.history.len() as Value + 1);
                    self.submit(node, chunk, ext, write);
                }
            }
        }
    }

    fn crash(&mut self, node: NodeId) {
        if self.trace.is_some() {
            eprintln!("{:>10} crash node {node}", self.now);
        }
        #[cfg(test)]
        self.count_target(node);
        let n = &mut self.nodes[node as usize];
        n.up = false;
        n.inc += 1;
        n.target = None;
        n.maintainer = Maintainer::new(node, MAX_MAINTENANCE);
        n.maintenance = false;
        n.client.clear();
        n.fast.clear();
        n.wake_at = None;
        n.replica.restart();
        n.uncertainty.restart();
        #[cfg(test)]
        if self.bugs.volatile_run_mark {
            n.run_marks.clear();
        }
        self.check_uncertainty(node);
        self.report.crashes += 1;
    }

    fn restart(&mut self, node: NodeId) {
        let drift = self.cfg.timing.drift_ppm;
        let rate = 1_000_000 + self.rng.range(0, drift);
        let offset = self.rng.range(0, 1000 * SEC);
        let n = &mut self.nodes[node as usize];
        if n.up {
            return;
        }
        n.up = true;
        n.clock = Clock::new(rate, offset, self.now);
        n.admission = ClockAdmissionState::OPEN;
        n.pause_until = 0;
        n.suspend = None;
        n.expected_suspend_fault = false;
        n.process = Process::new(n.inc.checked_add(1).expect("process identity overflow"));
        let inc = n.inc;
        self.mark_history.push(run_marks::Event::Recover {
            node,
            marks: n.run_marks.clone(),
        });
        // Re-submit the last accepted Start as a new control request after restart. Network
        // packet incarnation filtering must not hide this persisted-client retry.
        if let Some((view, credentials)) = n.last_start.clone() {
            self.send(META, node, None, Body::Start { view, credentials });
        }
        if self.script.is_none() {
            self.at(self.now + 1, Ev::ClientStep { node, inc });
        }
        if self.cfg.maintenance {
            self.at(self.now + 1, Ev::Scan { node, inc });
        }
    }

    fn fault(&mut self) {
        if !self.chaos {
            return;
        }
        let next = self.now
            + self
                .rng
                .range(self.cfg.fault_every / 4, self.cfg.fault_every * 2);
        self.at(next, Ev::Fault);
        let ids: Vec<NodeId> = (0..self.cfg.nodes).collect();
        match self.rng.range(0, 13) {
            12..=13 => {
                // A random cut: every link, metadata included, fails with some probability.
                let mut ends = ids.clone();
                ends.push(META);
                let heal = self.now + self.rng.range(200 * MS, 15 * SEC);
                for (i, &a) in ends.iter().enumerate() {
                    for &b in &ends[i + 1..] {
                        if self.rng.pct(35) {
                            let key = (a.min(b), a.max(b));
                            self.down_links.insert(key);
                            self.at(heal, Ev::Heal { a: key.0, b: key.1 });
                        }
                    }
                }
                self.report.partitions += 1;
            }
            10..=11 => {
                // A slow link, possibly to the metadata service.
                let a = self.rng.pick(&ids);
                let mut others: Vec<NodeId> = ids.iter().copied().filter(|&x| x != a).collect();
                others.push(META);
                if self.cfg.local_slow {
                    others.push(a);
                }
                let b = self.rng.pick(&others);
                let key = (a.min(b), a.max(b));
                let lo = self.rng.range(MS, 100 * MS);
                let hi = lo + self.rng.range(0, 700 * MS);
                self.slow_links.insert(key, (lo, hi));
                let until = self.now + self.rng.range(SEC, 20 * SEC);
                self.at(until, Ev::Unslow { a: key.0, b: key.1 });
            }
            0..=2 => {
                let n = self.rng.pick(&ids);
                if self.nodes[n as usize].up {
                    self.crash(n);
                    let back = self.now + self.rng.range(200 * MS, 20 * SEC);
                    self.at(back, Ev::Restart { node: n });
                }
            }
            3..=5 => {
                // One link, possibly to the metadata service.
                let a = self.rng.pick(&ids);
                let mut others: Vec<NodeId> = ids.iter().copied().filter(|&x| x != a).collect();
                others.push(META);
                let b = self.rng.pick(&others);
                self.partition(a, b);
            }
            6..=7 => {
                // A whole node, metadata included. Half the time the target's node: the
                // split-brain case, where the old target keeps serving its client.
                let target = self.meta.volume(VOL).expect("volume").target;
                let a = match target {
                    Some(t) if self.rng.pct(50) => t,
                    _ => self.rng.pick(&ids),
                };
                let mut others: Vec<NodeId> = ids.iter().copied().filter(|&x| x != a).collect();
                others.push(META);
                let heal = self.now + self.rng.range(200 * MS, 15 * SEC);
                for b in others {
                    let key = (a.min(b), a.max(b));
                    self.down_links.insert(key);
                    self.at(heal, Ev::Heal { a: key.0, b: key.1 });
                }
                self.report.partitions += 1;
            }
            _ => {
                if self.meta_up {
                    self.meta_up = false;
                    let up = self.now + self.rng.range(500 * MS, 10 * SEC);
                    self.at(up, Ev::MetaUp);
                }
            }
        }
    }

    /// Unholds or attaches for maintenance, whatever the record says.
    fn drain(&mut self) {
        if !self.chaos {
            return;
        }
        let next = self.now + self.rng.range(SEC, 8 * SEC);
        self.at(next, Ev::Drain);
        let mut node = self.rng.range(0, self.cfg.nodes as u64 - 1) as NodeId;
        let unhold = self.rng.pct(50);
        if !self.meta_up {
            return;
        }
        if !unhold {
            self.script_step(Action::AttachMaintenance(node));
            return;
        }
        let v = self.meta.volume(VOL).expect("volume");
        if let Some(target) = v.target.filter(|_| self.rng.pct(50)) {
            node = target;
            // An unpublish follows the detach, unless the node was lost.
            let n = &self.nodes[node as usize];
            if v.held() && n.up && n.target.is_some() && !n.maintenance && self.rng.pct(50) {
                self.end_target(node);
            }
        }
        self.script_step(Action::Unhold(node));
    }

    fn partition(&mut self, a: NodeId, b: NodeId) {
        let key = (a.min(b), a.max(b));
        self.down_links.insert(key);
        let heal = self.now + self.rng.range(200 * MS, 15 * SEC);
        self.at(heal, Ev::Heal { a: key.0, b: key.1 });
        self.report.partitions += 1;
    }

    /// The failover controller: attaches the volume when its target is gone or unreachable
    /// from the metadata service (after a detection delay), and during chaos also at random
    /// moments, with the old target alive.
    fn controller(&mut self) {
        let next = self.now + self.rng.range(300 * MS, 5 * SEC);
        self.at(next, Ev::Controller);
        if !self.meta_up {
            return;
        }
        let epoch = self.meta.volume(VOL).expect("volume").epoch;
        if self.chaos && self.rng.pct(self.cfg.move_pct) {
            self.request_move();
        }
        if self.chaos
            && self.cfg.grow_pct > 0
            && self.report.growths < MAX_GROWTHS
            && self.rng.pct(self.cfg.grow_pct)
        {
            let placement = (0..self.rng.range(1, 2))
                .map(|_| place(&mut self.rng, self.cfg.nodes, self.cfg.rf))
                .collect();
            self.grow(placement);
        }
        // During chaos nobody waits for a volume that no client holds.
        let wanted = !self.cfg.maintenance || !self.chaos || self.holds.held();
        if wanted && !self.target_alive() {
            let (lo, hi) = self.cfg.detect;
            let at = self.now
                + if self.chaos {
                    self.rng.range(lo, hi)
                } else {
                    0
                };
            self.at(at, Ev::Failover { epoch });
        } else if self.chaos && self.rng.pct(self.cfg.failover_pct) {
            self.at(self.now, Ev::Failover { epoch });
        }
    }

    /// Appends chunks to the volume. No replica has a copy of them yet.
    fn grow(&mut self, placement: Vec<Vec<NodeId>>) {
        let first = self.meta.volume(VOL).expect("volume").chunks.len();
        assert!(
            first + placement.len() <= self.cfg.uncertainty_budget as usize,
            "chunks exceed uncertainty budget"
        );
        for (c, replicas) in (first as ChunkIdx..).zip(&placement) {
            for &n in replicas {
                self.nodes[n as usize].unborn.insert(c);
            }
        }
        if self.trace.is_some() {
            eprintln!("{:>10} grow from chunk {first}: {placement:?}", self.now);
        }
        assert!(self.meta.grow(VOL, placement), "volume");
        self.report.growths += 1;
    }

    /// Requests a move of a random chunk's replica to a node without one (drain).
    fn request_move(&mut self) {
        let chunks = self.meta.volume(VOL).expect("volume").chunks.len() as u64;
        let chunk = self.rng.range(0, chunks - 1) as ChunkIdx;
        // The service moves no chunk with an initial copy still to be made.
        if self.nodes.iter().any(|n| n.unborn.contains(&chunk)) {
            return;
        }
        let replicas = self.meta.volume(VOL).expect("volume").chunks[chunk as usize]
            .replicas
            .clone();
        let spare: Vec<NodeId> = (0..self.cfg.nodes)
            .filter(|n| !replicas.contains(n))
            .collect();
        if spare.is_empty() {
            return;
        }
        let from = self.rng.pick(&replicas);
        let to = self.rng.pick(&spare);
        let reply = self.meta.handle(&MetaRequest::MoveReplica {
            vol: VOL,
            chunk,
            from,
            to,
        });
        if self.trace.is_some() {
            eprintln!(
                "{:>10} move chunk {chunk} from {from} to {to}: {}",
                self.now,
                matches!(reply, MetaReply::Applied { .. })
            );
        }
    }

    /// The current target is running and reachable from the metadata service. After chaos, it also
    /// serves the whole volume: a growth is over once the volume is attached again.
    fn target_alive(&self) -> bool {
        let v = self.meta.volume(VOL).expect("volume");
        v.target.is_some_and(|n| {
            let node = &self.nodes[n as usize];
            node.up
                && !self.link_down(META, n)
                && node.target.as_ref().is_some_and(|t| {
                    t.epoch() == v.epoch
                        && !t.is_deposed()
                        && (self.chaos || t.chunk_records().len() == v.chunks.len())
                })
        })
    }

    /// Attaches the volume to a random reachable node, unless the epoch moved on meanwhile.
    /// After chaos, only if the current target is gone.
    fn failover(&mut self, epoch: Epoch) {
        if !self.meta_up
            || self.meta.volume(VOL).expect("volume").epoch != epoch
            || (!self.chaos && self.target_alive())
        {
            return;
        }
        let up: Vec<NodeId> = (0..self.cfg.nodes)
            .filter(|&n| self.nodes[n as usize].up && !self.link_down(META, n))
            .collect();
        if up.is_empty() {
            return;
        }
        let mut node = self.rng.pick(&up);
        let mut req = MetaRequest::Attach { vol: VOL, node };
        if self.cfg.maintenance && self.chaos {
            match self.rng.range(0, 2) {
                0 => {}
                1 => req = MetaRequest::Publish { vol: VOL, node },
                _ => {
                    // The agent of the node that the record names, if it can be reached.
                    let target = self.meta.volume(VOL).expect("volume").target;
                    node = target.filter(|t| up.contains(t)).unwrap_or(node);
                    req = MetaRequest::Restart { vol: VOL, node };
                }
            }
        }
        if let Some((view, credentials)) = self.client_attach(&req, node) {
            if self.trace.is_some() {
                eprintln!(
                    "{:>10} {req:?}: epoch {} on node {node}",
                    self.now, view.epoch
                );
            }
            self.report.failovers += 1;
            self.send(META, node, None, Body::Start { view, credentials });
        }
    }

    fn end_chaos(&mut self) {
        self.chaos = false;
        self.down_links.clear();
        self.slow_links.clear();
        self.meta_up = true;
        for n in 0..self.cfg.nodes {
            if !self.nodes[n as usize].admission.admits(0) {
                self.crash(n);
            }
            if !self.nodes[n as usize].up {
                self.restart(n);
            }
        }
    }

    /// Checks linearizability, convergence and full ISRs.
    fn check(&self) -> Result<(), String> {
        if let Some(error) = &self.check_failure {
            return Err(error.clone());
        }
        run_marks::check_history(&self.mark_history)?;
        check_clock_history(&self.clock_history)?;
        for n in &self.nodes {
            n.uncertainty.check_core(&n.replica.core, VOL)?;
        }
        let v = self.meta.volume(VOL).expect("volume");
        for (c, m) in v.chunks.iter().enumerate() {
            if m.isr.len() != m.replicas.len() {
                return Err(format!("liveness: chunk {c} ISR {:?} not full", m.isr));
            }
        }
        for c in 0..v.chunks.len() as ChunkIdx {
            for b in 0..self.cfg.blocks_per_chunk {
                self.check_block(c, b)?;
                let values: BTreeSet<Option<Value>> = v.chunks[c as usize]
                    .replicas
                    .iter()
                    .map(|&n| self.nodes[n as usize].replica.block(VOL, c, b))
                    .collect();
                if values.len() != 1 {
                    return Err(format!(
                        "replicas diverge on chunk {c} block {b}: {values:?}"
                    ));
                }
            }
        }
        Ok(())
    }

    fn check_block(&self, c: ChunkIdx, b: Block) -> Result<(), String> {
        let ops: Vec<&HistOp> = self
            .history
            .iter()
            .filter(|h| h.chunk == c && h.ext.contains(b))
            .collect();
        let mut cops = Vec::new();
        for h in &ops {
            let kind = match (h.write, &h.result) {
                (None, Some((_, OpResult::Read(v)))) => CKind::Read(v[(b - h.ext.start) as usize]),
                (None, _) => continue,
                (Some(v), _) => CKind::Write(v),
            };
            let (ret, optional) = match h.result {
                Some((t, _)) => (t, false),
                None => {
                    // An unanswered write may take effect only before the first operation of
                    // a later epoch on this block completes.
                    let deadline = ops
                        .iter()
                        .filter(|o| o.epoch > h.epoch)
                        .filter_map(|o| o.result.as_ref().map(|(t, _)| *t))
                        .min()
                        .unwrap_or(u64::MAX);
                    if deadline < h.invoke {
                        continue;
                    }
                    (deadline, true)
                }
            };
            cops.push(COp {
                invoke: h.invoke,
                ret,
                kind,
                optional,
            });
        }
        check_register(&cops).map_err(|e| {
            let lines: Vec<String> = ops
                .iter()
                .map(|h| {
                    format!(
                        "  e{} {} invoke {} -> {:?}",
                        h.epoch,
                        match h.write {
                            Some(v) => format!("write {v}"),
                            None => "read".to_string(),
                        },
                        h.invoke,
                        h.result
                    )
                })
                .collect();
            format!("chunk {c} block {b}: {e}\n{}", lines.join("\n"))
        })
    }
}

/// A target that took a view of its epoch knows as much of each chunk it attached with, also when
/// the volume has grown since (docs/issues/70).
fn check_adopted(t: &Target<Data>, reply: &MetaReply) -> Result<(), String> {
    let (MetaReply::Applied { view, .. } | MetaReply::Rejected { view, .. }) = reply else {
        return Ok(());
    };
    if t.is_deposed() || view.epoch != t.epoch() {
        return Ok(());
    }
    let attached = t.chunk_records().len();
    for (i, ((ver, moving), m)) in t.chunk_records().zip(&view.chunks).enumerate() {
        if ver < m.isr_ver || ver == m.isr_ver && moving != m.moving {
            return Err(format!(
                "did not adopt a view: chunk {i} of {attached} attached at version {ver}, move \
                 {moving:?}; the view of {} chunks has version {}, move {:?}",
                view.chunks.len(),
                m.isr_ver,
                m.moving
            ));
        }
    }
    Ok(())
}

/// Runs one seed with a random configuration.
pub fn run_seed(seed: u64) -> Result<Report, String> {
    Sim::new(seed, Config::random(seed)).run()
}

#[cfg(test)]
mod tests;
