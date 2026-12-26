//! The volume target: the per-volume I/O coordinator (protocol spec §4–§7).
//!
//! A target is created from the metadata service's reply to `Attach`, and lives until it is
//! deposed or its node goes away. It holds no durable state. The caller feeds it client
//! operations, replica replies, metadata replies and clock ticks, and collects [`Output`]s.
//!
//! Operations cover an extent of one chunk; the caller splits I/O at chunk boundaries. `P` is
//! the payload type (see [`crate::msg`]): the target only stores and forwards payloads.

use std::collections::{BTreeMap, BTreeSet, HashMap, VecDeque};
use std::fmt::Debug;

use crate::extent::{Extent, ExtentSet};
use crate::latency::{self, Judge, LatencyConfig, LatencyJudgement, LatencyReport, Sample};
use crate::meta::{
    ChunkMeta, IsrChange, MAX_CHANGES_PER_REQUEST, MetaReply, MetaRequest, VolumeMeta,
};
use crate::msg::{
    ChunkRecord, FromReplica, MAX_DIGEST_BLOCKS, MAX_MAPPED_BLOCKS, Request, Response, ToReplica,
};
use crate::replacement::Proposal;
use crate::replica::UNCERTAINTY_BUDGET;
use crate::types::{Block, ChunkIdx, Epoch, NodeId, ReplicaRef, Time, Timing, Version, VolumeId};

/// A client operation on one extent of one chunk.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Op<P> {
    Read {
        chunk: ChunkIdx,
        ext: Extent,
    },
    Write {
        chunk: ChunkIdx,
        ext: Extent,
        data: P,
    },
}

impl<P> Op<P> {
    fn key(&self) -> (ChunkIdx, Extent) {
        match *self {
            Op::Read { chunk, ext } | Op::Write { chunk, ext, .. } => (chunk, ext),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum OpResult<P> {
    Written,
    Read(P),
    /// The target was deposed. A write may or may not have taken effect.
    Failed,
    /// A read that no ISR member could serve: the one that failed it was the only member left
    /// (docs/issues/5).
    Unreadable,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Output<P> {
    Send { to: NodeId, msg: ToReplica<P> },
    Meta { req: u64, body: MetaRequest },
    Done { op: u64, result: OpResult<P> },
}

/// Deliberate protocol violations, for checking that the simulator catches them.
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default)]
pub struct Bugs {
    /// Grant authority before validating the complete reply to Hello.
    pub accept_invalid_fenced: bool,
    /// Propose every pending chunk together, ignoring the metadata service's batch limit.
    pub unbounded_meta_batch: bool,
    /// Complete writes once a failed member's removal is proposed, not committed.
    pub ack_before_shrink: bool,
    /// Return reads without checking the lease.
    pub no_lease: bool,
    /// After the first fence, remove unfenced ISR members without waiting `L × (1 + ρ)`.
    pub no_takeover_wait: bool,
    /// Read from ISR members whose removal is in flight.
    pub read_from_removing: bool,
    /// Serve without reconciling uncertain extents.
    pub no_reconcile: bool,
    /// A joining replica counts for leases and writes only once its expansion is committed.
    pub late_join: bool,
    /// Reconciliation writes prune uncertain sets.
    pub prune_reconcile: bool,
    /// The dirty set of a removed member omits the writes in flight at its removal.
    pub no_dirty_inflight: bool,
    /// Settle uncertain sets as soon as reconciliation starts, not once it is done.
    pub early_settle: bool,
    /// A moving replica joins the ISR as it is added, without a resync.
    pub move_without_resync: bool,
    /// Drop a move's source once the destination is a replica, not once it is in the ISR
    /// (counting the destination in the ISR).
    pub drop_before_join: bool,
    /// Admit and complete fast reads without checking the lease.
    pub fast_read_no_lease: bool,
    /// Complete fast reads without checking that the local replica stayed in the ISR.
    pub fast_read_ignores_membership: bool,
    /// (Checked by the caller, which owns the replica.) Complete fast reads without checking
    /// that the local replica is still fenced at the read's epoch.
    pub fast_read_no_fence_check: bool,
    /// Trust digests from a single ISR member and skip repair (must be caught by the checker).
    pub trust_single_digest: bool,
    /// Omit writes already in flight when a resync member installs its new filter.
    pub skip_pending_resync_replay: bool,
    /// Omit pre-existing writes from the new snapshot round's forced-copy extent set.
    pub skip_pending_resync_seed: bool,
    /// Not a bug: `pump` tries the queue in its order always, as before docs/issues/11, so that
    /// runs can be compared with it (S2). The order of the digests queued by one progress pass
    /// (S1) stays the new one.
    pub today_pump: bool,
    /// Keep a dropped replica's acknowledgement evidence, including requests from before its
    /// new resync filter, so a node added back counts as holding those writes (S11).
    pub keep_dropped_acks: bool,
    /// Not a bug: each newly fenced chunk's digests go to the queue's front as it fences, as
    /// before docs/issues/11, so the last chunk fenced in a progress pass goes first (S1).
    pub today_queue_order: bool,
    /// Keep a finished resync of a store that is being replaced: its join is proposed for the new
    /// store.
    pub join_for_lost_store: bool,
    /// Let a node's new store stand for the lost one that a chunk's ISR names.
    pub new_store_stands_for_lost: bool,
    /// Remove failed members in the order they failed, whether or not their store is lost.
    pub remove_lost_like_others: bool,
    /// A takeover's removals stand, whichever members lose their store or come back later.
    pub keep_takeover_removals: bool,
    /// Reads go to a member once its removal is taken back, though the request may still commit.
    pub read_after_asked_removal: bool,
    /// Go on asking for the join of a store that was lost since.
    pub keep_lost_joiner: bool,
    /// Credit a member with the writes its previous session left unanswered.
    pub transfer_old_ack_lease: bool,
    /// Admit client read/write/repair while initial copies are still pending.
    pub admit_pending_io: bool,
    /// Not a bug: resync rounds are not counted, so that runs can be compared with counted ones
    /// (docs/issues/44, S6).
    pub no_observer: bool,
    /// Take a placed chunk without a row in the `Fenced` reply as fenced, with nothing uncertain.
    pub fence_without_a_row: bool,
    /// Adopt a `NotHeld` record whatever its epoch.
    pub not_held_any_epoch: bool,
    /// Adopt any `NotHeld` record of the next version at the target's epoch.
    pub not_held_any_next_version: bool,
    /// Adopt a proposal that was refused or given up.
    pub not_held_keep_closed: bool,
    /// Adopt a proposal that does not drop the store that answered.
    pub not_held_any_sender: bool,
    /// Adopt a proposal that leaves other members out too.
    pub not_held_other_leavers: bool,
    /// Read again from the members that open changes leave out, once a drop is adopted.
    pub not_held_forgets_blocks: bool,
    /// Read from a joiner of an adopted drop before a view confirms it.
    pub not_held_reads_joiners: bool,
    /// Leave every member whose store was lost out of an adopted drop that is sent again.
    pub resend_without_lost_members: bool,
    /// End the pending join of a lost store once a drop without it is adopted.
    pub not_held_ends_join: bool,
    /// Take an adopted drop for committed, and do not send it again.
    pub not_held_is_final: bool,
    /// Prefer among the chunk's replicas with an open session, not among its usable members.
    pub prefer_open_replicas: bool,
    /// Ignore a view with more chunks than the target attached with.
    pub drop_grown_view: bool,
}

/// What the target counted, for the simulator's reports (docs/issues/11).
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default)]
pub struct Stats {
    /// Pumps that took the waited path: a queued client operation waited on a chunk.
    pub waited_pumps: u64,
    /// Of those, the ones with a resync item queued.
    pub waited_pumps_with_resync: u64,
    /// Client operations submitted while their chunk was not `Ready`.
    pub waiting_submits: u64,
    /// With the judgement on (docs/issues/47): reads sent to another member than without it.
    pub redirected_reads: u64,
    /// Fast reads refused because the local node is slow: counted at the choice of the source,
    /// before the lease and the queue are looked at, which may refuse the read as well.
    pub fast_refused_slow_local: u64,
    /// Fast reads served though the local node's judgement changed under them.
    pub fast_done_across_judgement: u64,
    /// Choices of a node that is no usable member of its chunk, by [`Asks`]. A fast read's is
    /// counted before the lease and the queue are looked at, so it may not have been admitted.
    pub unusable: [u64; 3],
}

/// What a source is chosen for, for the check of the choice.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Asks {
    /// A client read through the queue, a repair or a copy.
    Read,
    /// A resync's digest or `Mapped` probe.
    Resync,
    FastRead,
}

/// Fixed operation counts for complete Fenced validation and its sorted merge.
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct FencedWork {
    pub rows: u64,
    pub extents: u64,
    pub merged_rows: u64,
    pub chunks: u64,
    pub replica_checks: u64,
    /// Calls into the existing ordered run-map union, excluding its internal tree operations.
    pub union_extents: u64,
}

/// Read-only authority facts, independent of the session's retry bookkeeping.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct FencedAuthority {
    pub(crate) session_open: bool,
    pub(crate) confirmed_until: Time,
    pub(crate) chunks: Vec<FencedChunkAuthority>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct FencedChunkAuthority {
    pub(crate) fenced: BTreeSet<NodeId>,
    pub(crate) first_fence: Option<Time>,
    pub(crate) uncertain: Vec<Extent>,
    pub(crate) reconciling: Option<Vec<Extent>>,
    pub(crate) ready: bool,
}

/// A read admitted by [`Target::try_fast_read`]: carried out by the caller on the local
/// replica, then handed back to [`Target::finish_fast_read`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct FastRead {
    pub chunk: ChunkIdx,
    pub ext: Extent,
    /// The local replica's session: the read goes to the replica's rules on it (fencing).
    pub session: u64,
    /// The chunk's local-membership generation at admission (see `Chunk::local_gen`).
    member_gen: u64,
}

/// Something worth logging that the target did on its own.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Event {
    /// A session failed, and why.
    SessionFailed { node: NodeId, reason: &'static str },
    /// A member is back in the ISR of every chunk it holds.
    ResyncSummary(ResyncSummary),
    /// A node of the target became slow, or no longer is (docs/issues/47).
    LatencyJudgement(LatencyJudgement),
    /// `node` says that it no longer holds the chunk, and answered with a change that this target
    /// sent and that nothing settled yet: the target goes on without `node`. The caller has
    /// nothing to do. Its rows stay as the metadata service last gave them, and the target sends
    /// the change again until a view settles it.
    Adopted {
        node: NodeId,
        chunk: ChunkIdx,
        record: ChunkRecord,
    },
    /// `node` did something with the chunk that a sound member does not do, or only once it was
    /// dropped. For the log.
    Suspect {
        node: NodeId,
        chunk: ChunkIdx,
        reason: &'static str,
    },
}

/// A drop taken from its member's word ([`Event::Adopted`]), which no view showed yet.
#[derive(Debug)]
struct Unconfirmed {
    node: NodeId,
    /// The drop, as it was sent.
    change: IsrChange,
    /// Those that it adds to the ISR.
    joiners: BTreeSet<NodeId>,
    /// The request that carried it again, alone.
    req: Option<u64>,
}

/// Most distinct open proposals kept for a chunk.
const MAX_OPEN_PROPOSALS: usize = 4;

/// A change of the chunk that was sent at its present version, and that no answer settled: it may
/// be committed.
#[derive(Debug)]
struct OpenProposal {
    proposal: Proposal,
    /// The last request that carried it.
    req: u64,
}

/// What a member's resync rounds did since its last summary, in blocks (docs/issues/44).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResyncSummary {
    pub node: NodeId,
    /// The target's epoch.
    pub epoch: Epoch,
    /// The plans the rounds started from.
    pub planned: u64,
    /// Blocks whose digests both the source and the member gave.
    pub compared: u64,
    /// Blocks of the copies the member acknowledged.
    pub copied: u64,
    /// Blocks of the discards the member acknowledged.
    pub discarded: u64,
    pub joined_chunks: u64,
    /// Of those, the ones whose last round started from this target's dirty set.
    pub dirty_chunks: u64,
    pub aborted_rounds: u64,
    /// From the start of the first round to the view that brought the member back.
    pub elapsed_us: u64,
}

/// What a round's plan comes from.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ResyncPlan {
    /// This target's dirty set for the member.
    Dirty,
    /// The whole chunk.
    Whole,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub(crate) struct RoundCounts {
    pub(crate) planned: u64,
    pub(crate) compared: u64,
    pub(crate) copied: u64,
    pub(crate) discarded: u64,
}

/// A chunk's round, until its join commits or it is aborted.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ResyncRound {
    member: NodeId,
    round: u64,
    plan: ResyncPlan,
    started: Time,
    pub(crate) counts: RoundCounts,
    /// Once its join is proposed: the blocks it had left to copy or discard.
    pub(crate) left: Option<u64>,
}

#[cfg(test)]
impl ResyncRound {
    pub(crate) fn with(counts: RoundCounts, left: Option<u64>) -> Self {
        Self {
            member: 0,
            round: 0,
            plan: ResyncPlan::Whole,
            started: 0,
            counts,
            left,
        }
    }
}

/// A member's ended rounds since its last summary.
#[derive(Debug)]
struct ResyncTotals {
    since: Time,
    counts: RoundCounts,
    /// The chunks that joined, and the plan of each one's last round.
    joined: BTreeMap<ChunkIdx, ResyncPlan>,
    aborted: u64,
}

/// Counts resync rounds. It only observes: nothing the target decides or sends reads it.
#[derive(Debug, Default)]
struct ResyncObserver {
    /// One slot per chunk.
    rounds: Vec<Option<ResyncRound>>,
    members: BTreeMap<NodeId, ResyncTotals>,
}

impl ResyncObserver {
    fn new(chunks: usize) -> Self {
        Self {
            rounds: vec![None; chunks],
            members: BTreeMap::new(),
        }
    }

    /// The counts of `chunk`'s round, if `round` is still the current one: the callers have checked,
    /// this keeps a count from ever going to another round.
    fn counts(&mut self, chunk: ChunkIdx, round: u64) -> Option<&mut RoundCounts> {
        self.rounds
            .get_mut(chunk as usize)?
            .as_mut()
            .filter(|r| r.round == round)
            .map(|r| &mut r.counts)
    }

    /// Ends chunk `i`'s round, if `member` has one there: every way a round ends comes here. Its
    /// counts go to the member's totals.
    fn close(&mut self, i: usize, member: NodeId, joined: bool) {
        let Some(r) = self
            .rounds
            .get_mut(i)
            .and_then(|r| r.take_if(|r| r.member == member))
        else {
            return;
        };
        let t = self.members.entry(member).or_insert(ResyncTotals {
            since: r.started,
            counts: RoundCounts::default(),
            joined: BTreeMap::new(),
            aborted: 0,
        });
        // Rounds of several chunks overlap: the first to end need not be the first that started.
        t.since = t.since.min(r.started);
        t.counts.planned += r.counts.planned;
        t.counts.compared += r.counts.compared;
        t.counts.copied += r.counts.copied;
        t.counts.discarded += r.counts.discarded;
        let chunk = i as ChunkIdx;
        if joined {
            t.joined.insert(chunk, r.plan);
        } else {
            t.aborted += 1;
            if let Some(plan) = t.joined.get_mut(&chunk) {
                *plan = r.plan;
            }
        }
    }
}

/// How much of the target's state an event may have changed.
enum Scope {
    All,
    Chunk(usize),
    Queue,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum Phase {
    /// Waiting for the ISR to be fenced (spec §6 steps 1–2).
    Fencing,
    /// Copying the authority's data of each uncertain extent to the ISR (step 3).
    Reconciling {
        pending: ExtentSet,
    },
    Ready,
}

#[derive(Debug)]
struct Resync {
    member: NodeId,
    /// Source whose mapped snapshot planned this round.
    source: NodeId,
    round: u64,
    /// The member's session that carried `BeginResync`.
    session: u64,
    /// `Mapped` replies still awaited from the source before `BeginResync` (follow-ups §3).
    awaiting_mapped: usize,
    /// What the source's `Mapped` replies so far report as holding data.
    mapped: ExtentSet,
    started: bool,
    /// Blocks not yet copied and acknowledged.
    todo: ExtentSet,
    /// Writes pending before Mapped or started before BeginResync Ack: always copy these,
    /// even if the stale Mapped reply omitted them.
    force_copy: ExtentSet,
    /// Unmapped on the source: discard on the joiner so stale data does not survive.
    discard: ExtentSet,
    /// Blocks of live writes sent to the member since `BeginResync`.
    live: ExtentSet,
    /// Live writes sent to the member and not yet acknowledged by it, completed or not.
    unacked: BTreeSet<u64>,
}

#[derive(Debug)]
struct Chunk {
    replicas: Vec<NodeId>,
    isr: BTreeSet<NodeId>,
    isr_ver: u64,
    phase: Phase,
    /// Replicas this target has fenced.
    fenced: BTreeSet<NodeId>,
    /// Union of the ISR members' uncertain sets.
    uncertain: ExtentSet,
    /// When the first ISR member was fenced.
    first_fence: Option<Time>,
    /// Blocks with an operation in flight.
    locks: ExtentSet,
    /// ISR members whose removal is (to be) proposed.
    removing: BTreeSet<NodeId>,
    /// A resynced replica whose expansion is (to be) proposed. It counts for leases and
    /// writes from now on.
    joining: Option<NodeId>,
    resync: Option<Resync>,
    /// For members this target removed during I/O: blocks they may lack. Members without an
    /// entry need a full copy.
    dirty: BTreeMap<NodeId, ExtentSet>,
    /// A requested move of the replica on `.0` to `.1` (spec §7, moves).
    moving: Option<(NodeId, NodeId)>,
    /// The move's next step, to be proposed: add the destination, or drop the source.
    add_replica: Option<NodeId>,
    drop_replica: Option<NodeId>,
    /// Emitted move removals may already have deleted the source's copy. Only a metadata
    /// version newer than the conditional update's expected version resolves that hazard.
    read_blocked: BTreeMap<NodeId, u64>,
    /// Counts the local node's departures from the ISR. A fast read counts only if the local
    /// replica stayed in the ISR throughout: a replica dropped and added again in between holds
    /// different data (possibly a chunk recreated empty), though the lease may hold.
    local_gen: u64,
    /// Initial refs still unearned. Client I/O and repair stay refused while this is nonzero.
    pending_initial: u32,
    /// Oldest first, all distinct.
    open: Vec<OpenProposal>,
    /// The drop that made this version, while only the dropped member vouches for it. No other
    /// change of the chunk is sent before it is settled.
    unconfirmed: Option<Unconfirmed>,
    /// The last ones closed at this version, for an injected bug and the forging node.
    #[cfg(test)]
    closed: VecDeque<Proposal>,
}

impl Chunk {
    /// Closes the open proposals that `which` names: they are not to be adopted any more.
    fn close_proposals(&mut self, which: impl Fn(&OpenProposal) -> bool) {
        #[cfg(test)]
        for o in self.open.iter().filter(|o| which(o)) {
            self.closed.push_back(o.proposal.clone());
            if self.closed.len() > MAX_OPEN_PROPOSALS {
                self.closed.pop_front();
            }
        }
        self.open.retain(|o| !which(o));
    }

    /// Gives up the move's next step, and with it the requests that carried it.
    fn cancel_step(&mut self) {
        let (add, drop) = (self.add_replica.take(), self.drop_replica.take());
        if add.is_none() && drop.is_none() {
            return;
        }
        let nodes: BTreeSet<NodeId> = self.replicas.iter().copied().collect();
        self.close_proposals(|o| {
            let after = o.proposal.record.replicas.iter().map(|r| r.node);
            after.collect::<BTreeSet<_>>() != nodes
        });
    }

    fn required(&self) -> BTreeSet<NodeId> {
        let mut s = self.isr.clone();
        s.extend(self.joining);
        s
    }

    /// A removal asked and then taken back is pending too: the next request, for the ISR as it is
    /// now, either makes a newer version or is refused with the one that the removal made.
    fn change_pending(&self) -> bool {
        !self.removing.is_empty()
            || !self.read_blocked.is_empty()
            || self.joining.is_some()
            || self.add_replica.is_some()
            || self.drop_replica.is_some()
            || self.unconfirmed.is_some()
    }
}

#[derive(Debug)]
enum Work<P> {
    Client {
        op: u64,
        kind: Op<P>,
    },
    /// Compare digests across the ISR before repairing (follow-ups §2).
    Digest {
        chunk: ChunkIdx,
        ext: Extent,
    },
    Repair {
        chunk: ChunkIdx,
        ext: Extent,
    },
    Copy {
        chunk: ChunkIdx,
        round: u64,
        ext: Extent,
    },
    /// Discard unmapped holes on a joining replica (follow-ups §3).
    Discard {
        chunk: ChunkIdx,
        round: u64,
        ext: Extent,
    },
    /// Compare source vs joiner digests before copying (follow-ups §3).
    ResyncDigest {
        chunk: ChunkIdx,
        round: u64,
        ext: Extent,
    },
}

/// What kind of bulk work a queued item is, and whose (docs/issues/11).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Class {
    Client,
    /// A digest or a repair of the chunk.
    Reconcile(ChunkIdx),
    /// A copy, a discard or a resync digest of the chunk's resync round.
    Resync(ChunkIdx, u64),
}

impl<P> Work<P> {
    /// The one place that sorts queued items by kind.
    fn class(&self) -> Class {
        match *self {
            Work::Client { .. } => Class::Client,
            Work::Digest { chunk, .. } | Work::Repair { chunk, .. } => Class::Reconcile(chunk),
            Work::Copy { chunk, round, .. }
            | Work::Discard { chunk, round, .. }
            | Work::ResyncDigest { chunk, round, .. } => Class::Resync(chunk, round),
        }
    }
}

#[derive(Debug)]
struct DigestOp {
    chunk: ChunkIdx,
    ext: Extent,
    need: BTreeSet<NodeId>,
    got: BTreeMap<NodeId, Vec<Option<u32>>>,
    /// When set, shrink that resync round's `todo` to digest mismatches instead of repairing.
    resync: Option<u64>,
}

#[derive(Debug, Clone, Copy)]
enum ReadFor {
    Client { op: u64 },
    Repair,
    Copy { round: u64 },
}

#[derive(Debug)]
struct ReadOp {
    chunk: ChunkIdx,
    ext: Extent,
    purpose: ReadFor,
    locked: bool,
}

#[derive(Debug)]
struct WriteOp<P> {
    chunk: ChunkIdx,
    ext: Extent,
    data: P,
    client: Option<u64>,
    sent: BTreeSet<NodeId>,
    acked: BTreeSet<NodeId>,
    /// Its members' times, until they are counted. None with the judgement off.
    sample: Option<Sample>,
}

#[derive(Debug, Clone, Copy)]
enum ReqKind {
    Hello,
    Heartbeat,
    Write {
        seq: u64,
        chunk: ChunkIdx,
    },
    Read {
        id: u64,
    },
    BeginResync {
        chunk: ChunkIdx,
        round: u64,
    },
    Settle {
        chunk: ChunkIdx,
    },
    Copy {
        chunk: ChunkIdx,
        round: u64,
        ext: Extent,
    },
    Digest {
        id: u64,
    },
    Mapped {
        chunk: ChunkIdx,
        round: u64,
    },
    Discard {
        chunk: ChunkIdx,
        round: u64,
        ext: Extent,
    },
}

#[derive(Debug)]
struct Session {
    id: u64,
    open: bool,
    inflight: BTreeMap<u64, (Time, ReqKind)>,
}

#[derive(Debug, Default)]
struct Peer {
    session: Option<Session>,
    retry_at: Time,
    /// The replica has confirmed our epoch until this time.
    confirmed_until: Time,
}

/// A volume target.
#[derive(Debug)]
pub struct Target<P> {
    node: NodeId,
    vol: VolumeId,
    epoch: Epoch,
    min_isr: usize,
    blocks_per_chunk: Block,
    /// Largest extent of one repair or copy.
    max_io: Block,
    /// Largest extent of one `Mapped` probe.
    max_mapped: Block,
    /// Largest extent of one `Digest` request.
    max_digest: Block,
    timing: Timing,
    chunks: Vec<Chunk>,
    peers: BTreeMap<NodeId, Peer>,
    #[cfg(test)]
    fenced_work: FencedWork,
    next_session: u64,
    /// Chunks left out of each node's Hello ([`Target::withhold`]).
    withheld: BTreeMap<NodeId, BTreeSet<ChunkIdx>>,
    next_req: u64,
    next_seq: u64,
    next_read: u64,
    next_round: u64,
    next_digest: u64,
    /// Repairs and resync copies in flight, and the most allowed. Bulk work shares the
    /// sessions with client I/O and heartbeats, so it is bounded: unbounded, it would queue
    /// enough data ahead of them to make their requests time out.
    bulk: usize,
    max_bulk: usize,
    writes: BTreeMap<u64, WriteOp<P>>,
    reads: BTreeMap<u64, ReadOp>,
    digests: BTreeMap<u64, DigestOp>,
    queue: VecDeque<Work<P>>,
    /// Client reads that failed on a member without a reply and wait to be sent again, by
    /// operation: the member each must not go to next, and how many times in a row it failed
    /// there (docs/issues/5).
    avoid: BTreeMap<u64, (NodeId, u32)>,
    meta_inflight: Option<(u64, Time)>,
    /// First chunk considered for the next bounded metadata proposal.
    next_meta_chunk: usize,
    next_heartbeat: Time,
    /// When to read the volume from the metadata service next, and the read in flight. It has
    /// its own slot: an ISR change must never wait behind it.
    next_refresh: Time,
    refresh_inflight: Option<(u64, Time)>,
    deposed: bool,
    out: Vec<Output<P>>,
    events: Vec<Event>,
    observer: ResyncObserver,
    /// Which nodes are slow (docs/issues/47). None: not judged.
    latency: Option<Judge>,
    last_tick: Time,
    /// Chunks fenced in the current progress pass, and their digests, for
    /// [`Target::queue_newly_fenced`].
    newly_fenced: Vec<(usize, Vec<Extent>)>,
    /// Chunks not `Ready`. Phases only move forward, so it only falls.
    unready: usize,
    /// Whether the last slot given went to a waited chunk's item (S3).
    last_waited: bool,
    /// Fast reads admitted and not finished, for the accounting check, and whether the local node
    /// was slow at the admission.
    #[cfg(test)]
    fast_reads: Vec<(ChunkIdx, Extent, bool)>,
    #[cfg(test)]
    pub stats: Stats,
    #[cfg(test)]
    pub bugs: Bugs,
}

/// Repairs and resync copies in flight per target, unless set otherwise.
pub const DEFAULT_MAX_BULK: usize = 4;

impl<P: Clone + Debug> Target<P> {
    /// Starts a target from the metadata service's `Attach` reply, and fences every replica.
    /// Repairs and copies move at most `max_io` blocks at a time.
    pub fn new(
        node: NodeId,
        vol: VolumeId,
        view: &VolumeMeta,
        timing: Timing,
        max_io: Block,
        now: Time,
    ) -> Self {
        let chunks: Vec<Chunk> = view
            .chunks
            .iter()
            .map(|m| Chunk {
                replicas: m.replicas.clone(),
                isr: m.isr.clone(),
                isr_ver: m.isr_ver,
                phase: Phase::Fencing,
                fenced: BTreeSet::new(),
                uncertain: ExtentSet::new(),
                first_fence: None,
                locks: ExtentSet::new(),
                removing: BTreeSet::new(),
                joining: None,
                resync: None,
                dirty: BTreeMap::new(),
                moving: m.moving,
                add_replica: None,
                drop_replica: None,
                read_blocked: BTreeMap::new(),
                local_gen: 0,
                pending_initial: 0,
                open: Vec::new(),
                unconfirmed: None,
                #[cfg(test)]
                closed: VecDeque::new(),
            })
            .collect();
        let peers = chunks
            .iter()
            .flat_map(|c| c.replicas.iter().map(|&n| (n, Peer::default())))
            .collect();
        let chunks_len = chunks.len();
        let mut t = Self {
            node,
            vol,
            epoch: view.epoch,
            min_isr: view.min_isr,
            blocks_per_chunk: view.blocks_per_chunk,
            max_io: max_io.max(1),
            max_mapped: MAX_MAPPED_BLOCKS,
            max_digest: MAX_DIGEST_BLOCKS,
            timing,
            chunks,
            peers,
            #[cfg(test)]
            fenced_work: FencedWork::default(),
            next_session: 1,
            withheld: BTreeMap::new(),
            next_req: 1,
            next_seq: 0,
            next_read: 0,
            next_round: 0,
            next_digest: 0,
            bulk: 0,
            max_bulk: DEFAULT_MAX_BULK,
            writes: BTreeMap::new(),
            reads: BTreeMap::new(),
            digests: BTreeMap::new(),
            queue: VecDeque::new(),
            avoid: BTreeMap::new(),
            meta_inflight: None,
            next_meta_chunk: 0,
            next_heartbeat: now,
            next_refresh: now.saturating_add(timing.refresh),
            refresh_inflight: None,
            deposed: false,
            out: Vec::new(),
            events: Vec::new(),
            observer: ResyncObserver::new(chunks_len),
            latency: None,
            last_tick: now,
            newly_fenced: Vec::new(),
            unready: chunks_len,
            last_waited: false,
            #[cfg(test)]
            fast_reads: Vec::new(),
            #[cfg(test)]
            stats: Stats::default(),
            #[cfg(test)]
            bugs: Bugs::default(),
        };
        if timing.takeover_wait().is_err() {
            t.invalidate_clock();
        } else {
            t.tick_inner(now);
        }
        #[cfg(test)]
        t.check_accounting();
        t
    }

    pub fn epoch(&self) -> Epoch {
        self.epoch
    }

    /// The client operation that request `req` to node `to` reads for, if it is a client's
    /// read. The data plane serves such reads from the local replica straight into the
    /// client's buffer.
    pub fn client_read_of(&self, to: NodeId, req: u64) -> Option<u64> {
        let s = self.peers.get(&to)?.session.as_ref()?;
        let ReqKind::Read { id } = s.inflight.get(&req)?.1 else {
            return None;
        };
        match self.reads.get(&id)?.purpose {
            ReadFor::Client { op } => Some(op),
            _ => None,
        }
    }

    /// Client reads waiting to be sent again after a failed read, for the tests: each entry goes
    /// once its read is sent elsewhere, or ends.
    #[cfg(test)]
    pub fn avoid_len(&self) -> usize {
        self.avoid.len()
    }

    /// Sets how many repairs and resync copies may be in flight at once (at least one).
    pub fn set_max_bulk(&mut self, n: usize) {
        self.max_bulk = n.max(1);
    }

    /// Sets the largest extent one `Mapped` probe covers, from one block to
    /// [`MAX_MAPPED_BLOCKS`] (the default).
    pub fn set_max_mapped(&mut self, n: Block) {
        self.max_mapped = n.clamp(1, MAX_MAPPED_BLOCKS);
    }

    /// Sets the largest extent one `Digest` request covers, from one block to
    /// [`MAX_DIGEST_BLOCKS`] (the default).
    pub fn set_max_digest(&mut self, n: Block) {
        self.max_digest = n.clamp(1, MAX_DIGEST_BLOCKS);
    }

    /// Judges the target's nodes by their write latency from now on (docs/issues/47). It starts
    /// off, and stays off if the configuration is refused.
    pub fn set_latency(&mut self, cfg: LatencyConfig) -> Result<(), &'static str> {
        cfg.validate()?;
        self.latency = Some(Judge::new(cfg, self.last_tick));
        Ok(())
    }

    /// The judgement of each node, and its last window's figures. Judges nothing by itself.
    pub fn latency(&self, now: Time) -> LatencyReport {
        latency::report(self.latency.as_ref(), self.peers.keys().copied(), now)
    }

    fn is_slow(&self, n: NodeId) -> bool {
        self.latency.as_ref().is_some_and(|l| l.is_slow(n))
    }

    fn release_bulk(&mut self) {
        debug_assert!(self.bulk > 0, "bulk accounting");
        self.bulk = self.bulk.saturating_sub(1);
    }

    pub fn is_deposed(&self) -> bool {
        self.deposed
    }

    /// Permanently stop this target after its process clock becomes untrustworthy.
    /// Pending output has no success permit: fail completions and discard traffic before
    /// the ordinary depose cleanup. This changes no durable replica state.
    pub fn invalidate_clock(&mut self) {
        self.out.retain_mut(|output| match output {
            Output::Done { result, .. } => {
                *result = OpResult::Failed;
                true
            }
            _ => false,
        });
        self.depose();
    }

    /// True when every chunk is serving and fully replicated, and nothing is in flight.
    pub fn is_settled(&self) -> bool {
        !self.deposed
            && self.queue.is_empty()
            && self.writes.is_empty()
            && self.reads.is_empty()
            && self.digests.is_empty()
            && self.meta_inflight.is_none()
            && self.chunks.iter().all(|c| {
                c.phase == Phase::Ready
                    && c.isr.len() == c.replicas.len()
                    && !c.change_pending()
                    && c.moving.is_none()
            })
    }

    /// A one-line summary of the target's state, for failure reports.
    pub fn describe(&self) -> String {
        let chunks: Vec<String> = self
            .chunks
            .iter()
            .map(|c| {
                format!(
                    "{:?} replicas {:?} isr {:?} fenced {:?} removing {:?} joining {:?} moving {:?} resync {:?} locks {:?}",
                    c.phase,
                    c.replicas,
                    c.isr,
                    c.fenced,
                    c.removing,
                    c.joining,
                    c.moving,
                    c.resync.as_ref().map(|r| (r.member, r.started, &r.todo)),
                    c.locks
                )
            })
            .collect();
        let peers: Vec<String> = self
            .peers
            .iter()
            .map(|(n, p)| match &p.session {
                Some(s) => format!(
                    "{n}:s{}{}+{}",
                    s.id,
                    if s.open { "" } else { "(opening)" },
                    s.inflight.len()
                ),
                None => format!("{n}:none"),
            })
            .collect();
        format!(
            "queue {} writes {:?} reads {} meta {:?} peers [{}] chunks [{}]",
            self.queue.len(),
            self.writes
                .iter()
                .map(|(s, w)| (*s, w.chunk, w.ext, &w.acked))
                .collect::<Vec<_>>(),
            self.reads.len(),
            self.meta_inflight,
            peers.join(" "),
            chunks.join(" | ")
        )
    }

    /// Takes the events recorded so far, for logging.
    pub fn take_events(&mut self) -> Vec<Event> {
        std::mem::take(&mut self.events)
    }

    /// Takes the outputs produced so far.
    pub fn take_output(&mut self) -> Vec<Output<P>> {
        std::mem::take(&mut self.out)
    }

    /// Admits a client read to be served by the local replica without going through the queue
    /// (spec §5, fast reads). It is admitted only when the queue would start it at once, by the
    /// same rules: the chunk is serving, the local replica is a usable ISR member (not being
    /// removed, its session open), the lease holds, no operation in flight holds an
    /// overlapping lock, and no client operation waits on an overlapping extent ahead of it.
    /// The read takes its blocks' lock until [`Target::finish_fast_read`].
    pub fn try_fast_read(&mut self, now: Time, chunk: ChunkIdx, ext: Extent) -> Option<FastRead> {
        let fr = self.try_fast_read_inner(now, chunk, ext);
        #[cfg(test)]
        {
            if fr.is_some() {
                self.fast_reads.push((chunk, ext, self.is_slow(self.node)));
            }
            self.check_accounting();
        }
        fr
    }

    fn try_fast_read_inner(&mut self, now: Time, chunk: ChunkIdx, ext: Extent) -> Option<FastRead> {
        let i = chunk as usize;
        let c = self.chunks.get(i)?;
        if self.deposed
            || ext.len == 0
            || ext.end() > self.blocks_per_chunk
            || c.phase != Phase::Ready
            || c.locks.overlaps(&ext)
            || self.pending_blocked(i)
            || self.choose(i, None, Asks::FastRead) != Some(self.node)
        {
            return None;
        }
        #[cfg(test)]
        let lease = self.bugs.fast_read_no_lease || self.lease_ok(i, now);
        #[cfg(not(test))]
        let lease = self.lease_ok(i, now);
        if !lease
            || self.queue.iter().any(|w| match w {
                Work::Client { kind, .. } => {
                    let (qc, qx) = kind.key();
                    qc == chunk && qx.overlaps(&ext)
                }
                _ => false,
            })
        {
            return None;
        }
        let session = self.session_of(self.node)?;
        let c = &mut self.chunks[i];
        c.locks.insert(ext);
        Some(FastRead {
            chunk,
            ext,
            session,
            member_gen: c.local_gen,
        })
    }

    /// Ends a fast read. Its data counts only if the local replica served it (`ok`), the lease
    /// still holds now, after the read, and the local replica stayed a usable ISR member on the
    /// same session throughout: then the read is linearized while all of that held. Otherwise
    /// the caller submits the read again, through the queue.
    pub fn finish_fast_read(&mut self, now: Time, fr: FastRead, ok: bool) -> bool {
        #[cfg(test)]
        let mut rejudged = false;
        #[cfg(test)]
        if !self.deposed
            && let Some(k) = self
                .fast_reads
                .iter()
                .position(|&(c, x, _)| (c, x) == (fr.chunk, fr.ext))
        {
            let (_, _, was_slow) = self.fast_reads.remove(k);
            rejudged = was_slow != self.is_slow(self.node);
        }
        let served = self.finish_fast_read_inner(now, fr, ok);
        #[cfg(test)]
        {
            self.stats.fast_done_across_judgement += u64::from(served && rejudged);
            self.check_accounting();
        }
        served
    }

    fn finish_fast_read_inner(&mut self, now: Time, fr: FastRead, ok: bool) -> bool {
        if self.deposed {
            return false;
        }
        let i = fr.chunk as usize;
        self.chunks[i].locks.remove(&fr.ext);
        #[cfg(test)]
        let lease = self.bugs.fast_read_no_lease || self.lease_ok(i, now);
        #[cfg(not(test))]
        let lease = self.lease_ok(i, now);
        // Usable still, preferred or not: a judgement redirects only the reads that start later.
        let member = self.chunks[i].local_gen == fr.member_gen
            && !self.pending_blocked(i)
            && self.is_usable(i, self.node)
            && self.session_of(self.node) == Some(fr.session);
        #[cfg(test)]
        let member = member || self.bugs.fast_read_ignores_membership;
        // The lock's release may let queued work start.
        self.pump(now);
        ok && lease && member
    }

    /// Submits a client operation. Its result comes as an [`Output::Done`].
    pub fn submit(&mut self, now: Time, op: u64, kind: Op<P>) {
        self.submit_inner(now, op, kind);
        #[cfg(test)]
        self.check_accounting();
    }

    fn submit_inner(&mut self, now: Time, op: u64, kind: Op<P>) {
        if self.deposed {
            self.out.push(Output::Done {
                op,
                result: OpResult::Failed,
            });
            return;
        }
        #[cfg(test)]
        if self
            .chunks
            .get(kind.key().0 as usize)
            .is_some_and(|c| c.phase != Phase::Ready)
        {
            self.stats.waiting_submits += 1;
        }
        self.queue.push_back(Work::Client { op, kind });
        // A new operation changes no chunk's state: only queued work can start.
        self.pump(now);
    }

    /// The earliest local time after `now` at which [`Target::tick`] has something to do.
    pub fn next_wakeup(&self, now: Time) -> Option<Time> {
        if self.deposed {
            return None;
        }
        let wait = self.timing.takeover_wait().ok()?;
        let requests = self.peers.values().filter_map(|p| match &p.session {
            Some(s) => s
                .inflight
                .values()
                .map(|(t, _)| t + self.timing.request_timeout)
                .min(),
            None => Some(p.retry_at),
        });
        let fences = self.chunks.iter().filter_map(|c| match c.phase {
            Phase::Fencing => c.first_fence.and_then(|t| t.checked_add(wait)),
            _ => None,
        });
        let meta = self
            .meta_inflight
            .iter()
            .chain(&self.refresh_inflight)
            .map(|(_, t)| t + self.timing.meta_timeout)
            .min();
        requests
            .chain(fences)
            .chain(meta)
            .chain([self.next_heartbeat, self.next_refresh])
            .filter(|&t| t > now)
            // Due at once if the window is over already.
            .chain((self.latency.as_ref()).map(|l| l.window_end().max(now.saturating_add(1))))
            .min()
    }

    /// Handles timeouts, reconnects, heartbeats and waits that are due at `now`.
    pub fn tick(&mut self, now: Time) {
        self.tick_inner(now);
        #[cfg(test)]
        self.check_accounting();
    }

    fn tick_inner(&mut self, now: Time) {
        if self.deposed {
            return;
        }
        let last = std::mem::replace(&mut self.last_tick, now);
        if let Some(l) = &mut self.latency {
            let samples = self.writes.values_mut().map(|w| &mut w.sample);
            l.tick(last, now, samples, |c| {
                self.events.push(Event::LatencyJudgement(c));
            });
        }
        let timeout = self.timing.request_timeout;
        let expired: Vec<NodeId> = self
            .peers
            .iter()
            .filter(|(_, p)| {
                p.session
                    .as_ref()
                    .is_some_and(|s| s.inflight.values().any(|(t, _)| t + timeout <= now))
            })
            .map(|(&n, _)| n)
            .collect();
        for n in expired {
            self.events.push(Event::SessionFailed {
                node: n,
                reason: "a request timed out",
            });
            self.fail_peer(now, n);
        }
        let reconnect: Vec<NodeId> = self
            .peers
            .iter()
            .filter(|(_, p)| p.session.is_none() && p.retry_at <= now)
            .map(|(&n, _)| n)
            .collect();
        for n in reconnect {
            self.open_session(now, n);
        }
        if self.next_heartbeat <= now {
            self.next_heartbeat = now + self.timing.heartbeat;
            let open: Vec<NodeId> = self
                .peers
                .iter()
                .filter(|(_, p)| p.session.as_ref().is_some_and(|s| s.open))
                .map(|(&n, _)| n)
                .collect();
            for n in open {
                self.send(now, n, Request::Heartbeat, ReqKind::Heartbeat);
            }
        }
        if self
            .meta_inflight
            .is_some_and(|(_, t)| t + self.timing.meta_timeout <= now)
        {
            self.meta_inflight = None;
        }
        if self
            .refresh_inflight
            .is_some_and(|(_, t)| t + self.timing.meta_timeout <= now)
        {
            self.refresh_inflight = None;
        }
        self.progress(now);
        self.refresh(now);
    }

    /// Reads the volume: the reply goes through [`Target::on_meta`] like any other view. A
    /// view older than what this target knows changes nothing (versions only grow).
    fn refresh(&mut self, now: Time) {
        if self.deposed || self.refresh_inflight.is_some() || now < self.next_refresh {
            return;
        }
        self.next_refresh = now + self.timing.refresh;
        let req = self.next_req;
        self.next_req += 1;
        self.refresh_inflight = Some((req, now));
        self.out.push(Output::Meta {
            req,
            body: MetaRequest::Get { vol: self.vol },
        });
    }

    /// Handles a reply from replica node `from`.
    pub fn on_reply(&mut self, now: Time, from: NodeId, m: &FromReplica<P>) {
        self.on_reply_inner(now, from, m);
        #[cfg(test)]
        self.check_accounting();
    }

    fn on_reply_inner(&mut self, now: Time, from: NodeId, m: &FromReplica<P>) {
        if self.deposed || m.vol != self.vol || m.epoch != self.epoch {
            return;
        }
        let Some(peer) = self.peers.get_mut(&from) else {
            return;
        };
        let Some(session) = peer.session.as_mut().filter(|s| s.id == m.session) else {
            return;
        };
        let Some((sent_at, kind)) = session.inflight.remove(&m.req) else {
            return;
        };
        if let Response::Stale { .. } = m.body {
            self.depose();
            return;
        }
        if matches!(kind, ReqKind::Hello) {
            // Neither transport decoding nor the local path supplies volume geometry. Validate
            // all rows before installing any authority.
            let valid = match &m.body {
                Response::Fenced { uncertain } => Self::valid_fenced(
                    uncertain,
                    self.chunks.len(),
                    self.blocks_per_chunk,
                    #[cfg(test)]
                    &mut self.fenced_work,
                ),
                _ => false,
            };
            #[cfg(test)]
            let valid = valid || self.bugs.accept_invalid_fenced;
            if !valid {
                self.fail_reply(now, from, m.req, sent_at, kind, "an invalid Fenced reply");
                return;
            }
            session.open = true;
        }
        peer.confirmed_until = peer.confirmed_until.max(sent_at + self.timing.lease);
        // How much to advance afterwards: the hot replies (reads, writes) touch at most one
        // chunk's state; everything else gets a full pass.
        let mut scope = Scope::All;
        match (kind, &m.body) {
            (ReqKind::Hello, Response::Fenced { uncertain }) => {
                self.on_fenced(now, from, uncertain);
                self.retransmit(now, from);
            }
            (ReqKind::Heartbeat | ReqKind::Settle { .. }, Response::Ok) => {}
            (
                _,
                Response::NotHeld {
                    chunk,
                    sender,
                    record,
                },
            ) if sender.node == from => {
                let of = self.chunk_of(kind);
                // The work of a digest that another member's failure retired is queued already.
                let retired = of.is_none() && matches!(kind, ReqKind::Digest { .. });
                if of == Some(*chunk) {
                    self.on_not_held(now, *sender, (m.req, sent_at, kind), *chunk, record);
                } else if !retired {
                    let why = "a NotHeld that did not answer its request";
                    self.fail_reply(now, from, m.req, sent_at, kind, why);
                }
            }
            (ReqKind::Write { seq, chunk }, Response::Ok) => {
                if let Some(r) = self.chunks[chunk as usize]
                    .resync
                    .as_mut()
                    .filter(|r| r.member == from)
                {
                    r.unacked.remove(&seq);
                }
                if let Some(w) = self.writes.get_mut(&seq) {
                    // An acknowledgement counts only for a send the write still records: the
                    // sends to a replica its chunk's list dropped are forgotten, and a node
                    // added back is sent the write again only on a new session (S11).
                    #[cfg(test)]
                    let counts = w.sent.contains(&from) || self.bugs.keep_dropped_acks;
                    #[cfg(not(test))]
                    let counts = w.sent.contains(&from);
                    if counts {
                        w.acked.insert(from);
                        w.sample.take_if(|s| !s.acknowledge(from, now));
                        if let Some(l) = &mut self.latency
                            && let Some(s) = w.sample.take_if(|s| s.is_complete())
                        {
                            l.count(&s);
                        }
                        self.check_write(seq);
                    }
                }
                // A completed write may finish the chunk's reconciliation or unblock a join.
                scope = Scope::Chunk(chunk as usize);
            }
            (ReqKind::Read { id }, Response::Data(data)) => {
                let data = data.clone();
                self.on_read(now, id, data);
                scope = Scope::Queue;
            }
            (ReqKind::Digest { id }, Response::Digests(sums)) => {
                let sums = sums.clone();
                self.on_digest(now, from, (m.req, sent_at), id, sums);
                scope = Scope::All;
            }
            (ReqKind::Mapped { chunk, round }, Response::Mapped(exts)) => {
                self.on_mapped(now, chunk, round, exts);
            }
            (ReqKind::BeginResync { chunk, round }, Response::Ok) => {
                let (max_io, max_digest) = (self.max_io, self.max_digest);
                if let Some(r) = self.resync_mut(chunk, round) {
                    // Writes that landed after Mapped was applied, before this Ack.
                    let force = std::mem::take(&mut r.force_copy);
                    r.todo.extend(&force);
                    for e in force.iter() {
                        r.discard.remove(&e);
                    }
                    r.started = true;
                    #[cfg(test)]
                    let replay_pending = !self.bugs.skip_pending_resync_replay;
                    #[cfg(not(test))]
                    let replay_pending = true;
                    if replay_pending {
                        let pending: Vec<(u64, Extent)> = self
                            .writes
                            .iter()
                            .filter(|(_, w)| w.chunk == chunk)
                            .map(|(&seq, w)| (seq, w.ext))
                            .collect();
                        // A previous send's Ack cannot prove this replay reached the new
                        // replica or its freshly installed filter. Retire its request first.
                        #[cfg(test)]
                        let retire_prior = !self.bugs.keep_dropped_acks;
                        #[cfg(not(test))]
                        let retire_prior = true;
                        if retire_prior
                            && let Some(s) =
                                self.peers.get_mut(&from).and_then(|p| p.session.as_mut())
                        {
                            s.inflight.retain(|_, (_, kind)| {
                                !matches!(kind, ReqKind::Write { chunk: old, .. } if *old == chunk)
                            });
                        }
                        for (seq, ext) in pending {
                            if let Some(r) = self.resync_mut(chunk, round) {
                                r.live.insert(ext);
                            }
                            // Even a previous Ack leaves the new filter unprotected. Replay
                            // every pending write before sending any snapshot work.
                            self.send_write(now, seq, from);
                        }
                    }
                    if let Some(r) = self.resync_mut(chunk, round) {
                        let discards = r.discard.pieces(max_io);
                        let digests = r.todo.pieces(max_digest);
                        for ext in discards {
                            self.queue.push_back(Work::Discard { chunk, round, ext });
                        }
                        // Digests first: copy only blocks that still disagree with the source.
                        for ext in digests {
                            self.queue
                                .push_back(Work::ResyncDigest { chunk, round, ext });
                        }
                    }
                }
            }
            (ReqKind::Copy { chunk, round, ext }, Response::Ok) => {
                self.release_bulk();
                if let Some(r) = self.resync_mut(chunk, round) {
                    r.todo.remove(&ext);
                    if let Some(n) = self.observer.counts(chunk, round) {
                        n.copied += u64::from(ext.len);
                    }
                }
            }
            (ReqKind::Discard { chunk, round, ext }, Response::Ok) => {
                self.release_bulk();
                if let Some(r) = self.resync_mut(chunk, round) {
                    r.discard.remove(&ext);
                    if let Some(n) = self.observer.counts(chunk, round) {
                        n.discarded += u64::from(ext.len);
                    }
                }
            }
            _ => {
                self.fail_reply(
                    now,
                    from,
                    m.req,
                    sent_at,
                    kind,
                    "a reply did not answer its request",
                );
            }
        }
        match scope {
            Scope::All => self.progress(now),
            Scope::Chunk(i) => {
                if !self.deposed {
                    self.advance_chunk(now, i);
                    self.send_meta(now);
                    self.pump(now);
                }
            }
            Scope::Queue => self.pump(now),
        }
    }

    /// The client read `req`, sent to `from` at `epoch` on `session`, failed there without a
    /// reply: a local read whose device read or checksums failed (docs/issues/5). It is sent again
    /// to another ISR member, and `from` stays a member, its session open. A report that does not
    /// match a client read in flight is ignored, as a stray reply is: then it returns false.
    pub fn on_read_failed(
        &mut self,
        now: Time,
        from: NodeId,
        epoch: Epoch,
        session: u64,
        req: u64,
    ) -> bool {
        let failed = self.on_read_failed_inner(now, from, epoch, session, req);
        #[cfg(test)]
        self.check_accounting();
        failed
    }

    fn on_read_failed_inner(
        &mut self,
        now: Time,
        from: NodeId,
        epoch: Epoch,
        session: u64,
        req: u64,
    ) -> bool {
        if self.deposed || epoch != self.epoch {
            return false;
        }
        let Some(op) = self.client_read_of(from, req) else {
            return false;
        };
        let Some(s) = self
            .peers
            .get_mut(&from)
            .and_then(|p| p.session.as_mut())
            .filter(|s| s.id == session)
        else {
            return false;
        };
        let Some((_, ReqKind::Read { id })) = s.inflight.remove(&req) else {
            unreachable!("client_read_of found a read");
        };
        let r = self.reads.remove(&id).expect("client_read_of found it");
        // Client reads take their blocks' lock, and no bulk slot.
        if r.locked {
            self.chunks[r.chunk as usize].locks.remove(&r.ext);
        }
        let failures = match self.avoid.get(&op) {
            Some(&(n, f)) if n == from => f + 1,
            _ => 1,
        };
        self.avoid.insert(op, (from, failures));
        // Ahead of what was queued after it, as when a session fails.
        self.queue.push_front(Work::Client {
            op,
            kind: Op::Read {
                chunk: r.chunk,
                ext: r.ext,
            },
        });
        self.pump(now);
        true
    }

    /// Handles the reply to metadata request `req`.
    pub fn on_meta(&mut self, now: Time, req: u64, reply: &MetaReply) {
        self.on_meta_inner(now, req, reply);
        #[cfg(test)]
        self.check_accounting();
    }

    /// Whether `req` still names a live metadata request of this target instance.
    pub fn accepts_meta_reply(&self, req: u64) -> bool {
        !self.deposed
            && (self.refresh_inflight.is_some_and(|(r, _)| r == req)
                || self.meta_inflight.is_some_and(|(r, _)| r == req))
    }

    fn on_meta_inner(&mut self, now: Time, req: u64, reply: &MetaReply) {
        if !self.accepts_meta_reply(req) {
            return;
        }
        let applied = matches!(reply, MetaReply::Applied { .. });
        let mut refused = None;
        if self.refresh_inflight.is_some_and(|(r, _)| r == req) {
            self.refresh_inflight = None;
        } else if self.meta_inflight.is_some_and(|(r, _)| r == req) {
            self.meta_inflight = None;
            for (i, c) in self.chunks.iter_mut().enumerate() {
                c.close_proposals(|o| o.req == req);
                let Some(u) = c.unconfirmed.as_ref().filter(|u| u.req == Some(req)) else {
                    continue;
                };
                if !applied {
                    refused = Some(i);
                } else {
                    // Had the drop been committed before, this one would have been refused.
                    self.events.push(Event::Suspect {
                        node: u.node,
                        chunk: i as ChunkIdx,
                        reason: "it said that it was dropped before it was",
                    });
                }
            }
        } else {
            return;
        }
        match reply {
            MetaReply::Applied { view, .. } | MetaReply::Rejected { view, .. } => {
                if view.epoch > self.epoch {
                    self.depose();
                    return;
                }
                #[cfg(test)]
                let dropped = self.bugs.drop_grown_view && view.chunks.len() > self.chunks.len();
                #[cfg(not(test))]
                let dropped = false;
                if view.epoch == self.epoch && !dropped {
                    self.apply_view(now, view);
                }
            }
            MetaReply::NotFound { .. } => {
                self.depose();
                return;
            }
        }
        if let Some(i) = refused
            && let Some(u) = self.chunks.get(i).and_then(|c| c.unconfirmed.as_ref())
        {
            // Nothing else was asked, and the version is still the one the drop was decided for:
            // it can never be made, and no other change of the chunk may go before it.
            self.events.push(Event::Suspect {
                node: u.node,
                chunk: i as ChunkIdx,
                reason: "it said that it was dropped, and the drop is refused: the target ends",
            });
            self.depose();
            return;
        }
        self.progress(now);
    }

    fn resync_mut(&mut self, chunk: ChunkIdx, round: u64) -> Option<&mut Resync> {
        self.chunks[chunk as usize]
            .resync
            .as_mut()
            .filter(|r| r.round == round)
    }

    fn depose(&mut self) {
        self.deposed = true;
        let mut failed: Vec<u64> = Vec::new();
        failed.extend(self.queue.iter().filter_map(|w| match w {
            Work::Client { op, .. } => Some(*op),
            _ => None,
        }));
        failed.extend(self.reads.values().filter_map(|r| match r.purpose {
            ReadFor::Client { op } => Some(op),
            _ => None,
        }));
        failed.extend(self.writes.values().filter_map(|w| w.client));
        for op in failed {
            self.out.push(Output::Done {
                op,
                result: OpResult::Failed,
            });
        }
        self.queue.clear();
        self.avoid.clear();
        self.reads.clear();
        self.writes.clear();
        self.digests.clear();
        self.peers.clear();
        self.meta_inflight = None;
        self.refresh_inflight = None;
        self.bulk = 0;
        self.latency = None;
        // What its resyncs did goes with the target, a summary not taken yet included.
        self.observer = ResyncObserver::default();
        self.events
            .retain(|e| !matches!(e, Event::ResyncSummary(_)));
        // A deposed target starts nothing: no lock is held for it, and fast reads are refused.
        self.newly_fenced.clear();
        self.last_waited = false;
        for c in &mut self.chunks {
            c.locks.clear();
        }
        #[cfg(test)]
        self.fast_reads.clear();
    }

    /// Puts a request whose reply did not answer it back in flight on `to`'s session, before
    /// that session fails (`fail_peer`).
    fn put_back(&mut self, to: NodeId, req: u64, sent_at: Time, kind: ReqKind) {
        if let Some(s) = self.peers.get_mut(&to).and_then(|p| p.session.as_mut()) {
            s.inflight.insert(req, (sent_at, kind));
        }
    }

    fn fail_reply(
        &mut self,
        now: Time,
        from: NodeId,
        req: u64,
        sent_at: Time,
        kind: ReqKind,
        reason: &'static str,
    ) {
        // Put the request back first, so the failed session handles it with the others.
        self.put_back(from, req, sent_at, kind);
        self.events
            .push(Event::SessionFailed { node: from, reason });
        self.fail_peer(now, from);
    }

    fn open_session(&mut self, now: Time, to: NodeId) {
        let id = self.next_session;
        self.next_session += 1;
        let chunks: Vec<ChunkIdx> = self
            .chunks
            .iter()
            .enumerate()
            .filter(|(_, c)| c.replicas.contains(&to))
            .map(|(i, _)| i as ChunkIdx)
            .filter(|&i| !self.is_withheld(to, i))
            .collect();
        let peer = self.peers.get_mut(&to).expect("known peer");
        if chunks.is_empty() && self.withheld.contains_key(&to) {
            peer.retry_at = now + self.timing.reconnect;
            return;
        }
        peer.session = Some(Session {
            id,
            open: false,
            inflight: BTreeMap::new(),
        });
        self.send(now, to, Request::Hello { chunks }, ReqKind::Hello);
    }

    /// Leaves `chunks` out of the next Hellos to `n`, which lost the store that held them. Its
    /// new store is granted nothing on them until they are replaced. For these chunks `n` has
    /// failed, whatever its session: the new store confirms no lease, serves no read and counts as
    /// fenced for none of them.
    pub fn withhold(&mut self, n: NodeId, chunks: BTreeSet<ChunkIdx>) {
        let before = self.withheld.remove(&n).unwrap_or_default();
        if !chunks.is_empty() {
            self.withheld.insert(n, chunks);
        }
        for i in 0..self.chunks.len() {
            if self.lost(i, n) {
                self.chunks[i].fenced.remove(&n);
                // Since it was withheld, no sample of the chunk names it.
                if !before.contains(&(i as ChunkIdx)) {
                    self.trim_samples(i);
                }
            }
        }
    }

    pub fn is_withheld(&self, n: NodeId, chunk: ChunkIdx) -> bool {
        self.withheld.get(&n).is_some_and(|c| c.contains(&chunk))
    }

    /// Whether `n`'s store that chunk `i` names is lost, so its session says nothing about it.
    fn lost(&self, i: usize, n: NodeId) -> bool {
        #[cfg(test)]
        if self.bugs.new_store_stands_for_lost {
            return false;
        }
        self.is_withheld(n, i as ChunkIdx)
    }

    /// Chunk `i`'s samples in flight forget the members that left its ISR or its replica list, or
    /// lost their store: nothing is compared with a node that is gone.
    fn trim_samples(&mut self, i: usize) {
        let Some(mut l) = self.latency.take() else {
            return;
        };
        let mut writes = std::mem::take(&mut self.writes);
        let c = &self.chunks[i];
        let stays = |n| c.isr.contains(&n) && c.replicas.contains(&n) && !self.lost(i, n);
        for w in writes.values_mut().filter(|w| w.chunk as usize == i) {
            w.sample.take_if(|s| !s.retain(stays));
            if let Some(s) = w.sample.take_if(|s| s.is_complete()) {
                l.count(&s);
            }
        }
        self.writes = writes;
        self.latency = Some(l);
    }

    /// Sends a request on the peer's session. Only `Hello` may go on a session that is not
    /// open yet. Returns false if there is no usable session.
    fn send(&mut self, now: Time, to: NodeId, body: Request<P>, kind: ReqKind) -> bool {
        let Some(s) = self.peers.get_mut(&to).and_then(|p| p.session.as_mut()) else {
            return false;
        };
        if !s.open && !matches!(kind, ReqKind::Hello) {
            return false;
        }
        let req = self.next_req;
        self.next_req += 1;
        s.inflight.insert(req, (now, kind));
        self.out.push(Output::Send {
            to,
            msg: ToReplica {
                vol: self.vol,
                epoch: self.epoch,
                session: s.id,
                req,
                body,
            },
        });
        true
    }

    fn session_of(&self, n: NodeId) -> Option<u64> {
        self.peers
            .get(&n)
            .and_then(|p| p.session.as_ref())
            .filter(|s| s.open)
            .map(|s| s.id)
    }

    /// A Hello in flight is not an open session, but the replica has not failed.
    fn session_held(&self, n: NodeId) -> bool {
        self.peers
            .get(&n)
            .and_then(|p| p.session.as_ref())
            .is_some()
    }

    /// True while `n`'s current session is still waiting for its Hello reply.
    pub fn hello_pending(&self, n: NodeId) -> bool {
        self.peers
            .get(&n)
            .and_then(|p| p.session.as_ref())
            .is_some_and(|s| !s.open)
    }

    /// True once `n`'s current session accepted its Hello reply.
    pub fn session_open(&self, n: NodeId) -> bool {
        self.peers
            .get(&n)
            .and_then(|p| p.session.as_ref())
            .is_some_and(|s| s.open)
    }

    /// Drops the current session and opens a new Hello without treating the replica as failed.
    /// Immutable identity grants cannot change in place, so a membership or move that changes
    /// roles uses this path instead of `fail_peer`.
    pub fn rehello(&mut self, now: Time, n: NodeId) {
        if self.deposed {
            return;
        }
        self.drop_session(n);
        if self.peers.contains_key(&n) {
            self.open_session(now, n);
        }
    }

    /// Node `n`, out of the ISR, holds the chunk on a new, empty store now. Forgets what the old
    /// one had: its dirty set, so that the next resync copies the whole chunk, holes included;
    /// the writes it acknowledged; and its resync, even if finished. The expansion proposed
    /// after a finished one names the old store, and the service refuses it: the chunk's
    /// replacement was recorded since.
    pub fn require_full_copy(&mut self, chunk: ChunkIdx, n: NodeId) {
        let Some(c) = self.chunks.get_mut(chunk as usize) else {
            return;
        };
        c.dirty.remove(&n);
        #[cfg(test)]
        if self.bugs.join_for_lost_store {
            return;
        }
        c.joining = c.joining.filter(|&j| j != n);
        if c.resync.as_ref().is_some_and(|r| r.member == n) {
            c.resync = None;
        }
        self.observer.close(chunk as usize, n, false);
        for w in self.writes.values_mut().filter(|w| w.chunk == chunk) {
            w.acked.remove(&n);
            w.sent.remove(&n);
        }
    }

    /// A session failed: drop it, retry reads elsewhere, and handle the member's failure.
    fn fail_peer(&mut self, now: Time, n: NodeId) {
        self.drop_session(n);
        if let Some(peer) = self.peers.get_mut(&n) {
            peer.retry_at = now + self.timing.reconnect;
        }
        for i in 0..self.chunks.len() {
            if self.chunks[i].isr.contains(&n) {
                self.member_failed(i, n);
            }
        }
    }

    fn drop_session(&mut self, n: NodeId) {
        let Some(peer) = self.peers.get_mut(&n) else {
            return;
        };
        let Some(s) = peer.session.take() else {
            return;
        };
        #[cfg(test)]
        if self.bugs.transfer_old_ack_lease {
            for (_, kind) in s.inflight.values() {
                if let ReqKind::Write { seq, .. } = kind
                    && let Some(w) = self.writes.get_mut(seq)
                {
                    w.acked.insert(n);
                }
            }
        }
        for (_, kind) in s.inflight.into_values().rev() {
            self.fail_request(kind);
        }
        for i in 0..self.chunks.len() {
            if self.chunks[i]
                .resync
                .as_ref()
                .is_some_and(|r| r.member == n)
            {
                self.abort_resync(i);
            }
        }
    }

    /// A request ended without its answer: gives back its slot, and has its work tried again.
    fn fail_request(&mut self, kind: ReqKind) {
        if let ReqKind::Copy { .. } | ReqKind::Discard { .. } = kind {
            self.release_bulk();
        }
        if let ReqKind::Mapped { chunk, round } = kind {
            // Probe failed: abort this resync round; drive_resync will try again.
            let abort = self.chunks[chunk as usize]
                .resync
                .as_ref()
                .is_some_and(|r| r.round == round && r.awaiting_mapped > 0);
            if abort {
                self.abort_resync(chunk as usize);
            }
        }
        if let ReqKind::Digest { id } = kind
            && let Some(d) = self.digests.remove(&id)
        {
            self.release_bulk();
            let work = match d.resync {
                Some(round) => Work::ResyncDigest {
                    chunk: d.chunk,
                    round,
                    ext: d.ext,
                },
                None => Work::Digest {
                    chunk: d.chunk,
                    ext: d.ext,
                },
            };
            self.queue.push_front(work);
        }
        if let ReqKind::Read { id } = kind {
            self.retry_read(id);
        }
    }

    /// The chunk a request is for, unless its work was retired since.
    fn chunk_of(&self, kind: ReqKind) -> Option<ChunkIdx> {
        match kind {
            ReqKind::Hello | ReqKind::Heartbeat => None,
            ReqKind::Write { chunk, .. }
            | ReqKind::BeginResync { chunk, .. }
            | ReqKind::Settle { chunk }
            | ReqKind::Copy { chunk, .. }
            | ReqKind::Mapped { chunk, .. }
            | ReqKind::Discard { chunk, .. } => Some(chunk),
            ReqKind::Read { id } => self.reads.get(&id).map(|r| r.chunk),
            ReqKind::Digest { id } => self.digests.get(&id).map(|d| d.chunk),
        }
    }

    /// Records the exact changes that request `req`, sent just now, carries: what
    /// [`crate::replacement::Membership::proposals`] made of those this target decided on. If the
    /// answer is lost, a member that a change dropped can still tell that it was committed.
    pub fn proposed(&mut self, req: u64, proposals: Vec<Proposal>) {
        if self.deposed {
            return;
        }
        for proposal in proposals {
            let (epoch, version) = (proposal.record.epoch, proposal.record.isr_ver);
            let Some(c) = self.chunks.get_mut(proposal.chunk as usize) else {
                continue;
            };
            if let Some(u) = &mut c.unconfirmed {
                // The adopted drop, sent again.
                if (epoch, version) == (self.epoch, c.isr_ver) {
                    u.req = Some(req);
                }
                continue;
            }
            if epoch != self.epoch || version != c.isr_ver + 1 {
                continue;
            }
            // The same change again keeps its place.
            if let Some(o) = c.open.iter_mut().find(|o| o.proposal == proposal) {
                o.req = req;
                continue;
            }
            if c.open.len() == MAX_OPEN_PROPOSALS {
                c.open.remove(0);
            }
            c.open.push(OpenProposal { proposal, req });
        }
        #[cfg(test)]
        self.check_accounting();
    }

    /// `sender` does not hold the chunk of this request, and the chunk's record does not name it
    /// (docs/issues/13, S18). Only a target commits changes at its epoch, so a record that equals
    /// a proposal of ours still open is that proposal, committed. It is adopted only if it does no
    /// more than drop the sender: a node that lies can then have only itself dropped, and no other
    /// member's confirmation is asked for less.
    ///
    /// The sender may quote the drop before it is committed. The target cannot tell, and goes on
    /// without it either way, but sends the drop again until a view settles it: applied or
    /// refused, the answer shows the chunk at the adopted version.
    fn on_not_held(
        &mut self,
        now: Time,
        sender: ReplicaRef,
        (req, sent_at, kind): (u64, Time, ReqKind),
        chunk: ChunkIdx,
        record: &Option<ChunkRecord>,
    ) {
        let (i, from) = (chunk as usize, sender.node);
        if !self.chunks[i].replicas.contains(&from) {
            // The view learned of the drop first.
            self.fail_request(kind);
            return;
        }
        let Some(record) = record.as_ref().filter(|r| self.adoptable(i, sender, r)) else {
            let why = "a NotHeld that is no proposal of ours";
            self.fail_reply(now, from, req, sent_at, kind, why);
            return;
        };
        let nodes = |refs: &BTreeSet<ReplicaRef>| -> BTreeSet<NodeId> {
            refs.iter().map(|r| r.node).collect()
        };
        let replicas: Vec<NodeId> = nodes(&record.replicas).into_iter().collect();
        let committed = ChunkMeta {
            isr: nodes(&record.isr),
            isr_ver: record.isr_ver,
            moving: (self.chunks[i].moving).filter(|(source, _)| replicas.contains(source)),
            replicas,
        };
        let change = IsrChange {
            chunk,
            expected_ver: self.chunks[i].isr_ver,
            new_isr: committed.isr.clone(),
            new_replicas: Some(committed.replicas.clone()),
        };
        let c = &self.chunks[i];
        let mut blocked = c.read_blocked.clone();
        blocked.remove(&from);
        #[cfg(test)]
        if self.bugs.not_held_forgets_blocks {
            blocked.clear();
        }
        let joiners: BTreeSet<NodeId> = committed.isr.difference(&c.isr).copied().collect();
        blocked.extend(joiners.iter().map(|&n| (n, c.isr_ver)));
        self.apply_chunk(now, i, &committed, true);
        // Another drop of the sender may be the one committed, and a member that one of them
        // leaves out may be out of the service's ISR: no reads from it before a view tells.
        #[cfg(test)]
        if self.bugs.not_held_reads_joiners {
            blocked.retain(|n, _| !joiners.contains(n));
        }
        self.chunks[i].read_blocked = blocked;
        #[cfg(test)]
        let settled = self.bugs.not_held_is_final;
        #[cfg(not(test))]
        let settled = false;
        self.chunks[i].unconfirmed = (!settled).then_some(Unconfirmed {
            node: from,
            change,
            joiners,
            req: None,
        });
        self.fail_request(kind);
        self.after_view(now);
        self.events.push(Event::Adopted {
            node: from,
            chunk,
            record: record.clone(),
        });
    }

    fn adoptable(&self, i: usize, sender: ReplicaRef, record: &ChunkRecord) -> bool {
        let c = &self.chunks[i];
        let only_sender = |p: &Proposal| {
            p.drops.contains(&sender) && p.leaves.iter().all(|member| *member == sender)
        };
        #[cfg(test)]
        {
            let bugs = &self.bugs;
            if bugs.not_held_any_next_version {
                return record.epoch == self.epoch && record.isr_ver == c.isr_ver + 1;
            }
            let closed = c.closed.iter().filter(|_| bugs.not_held_keep_closed);
            c.open.iter().map(|o| &o.proposal).chain(closed).any(|p| {
                let mut own = p.record.clone();
                if bugs.not_held_any_epoch {
                    own.epoch = record.epoch;
                }
                own == *record
                    && (only_sender(p)
                        || bugs.not_held_any_sender && p.leaves.is_empty()
                        || bugs.not_held_other_leavers && p.drops.contains(&sender))
            })
        }
        #[cfg(not(test))]
        c.open
            .iter()
            .any(|o| o.proposal.record == *record && only_sender(&o.proposal))
    }

    /// Retires a read receipt and retries its work ahead of later queued operations.
    fn retry_read(&mut self, id: u64) {
        let Some(r) = self.reads.remove(&id) else {
            return;
        };
        if !matches!(r.purpose, ReadFor::Client { .. }) {
            self.release_bulk();
        }
        if r.locked {
            self.chunks[r.chunk as usize].locks.remove(&r.ext);
        }
        let (chunk, ext) = (r.chunk, r.ext);
        let work = match r.purpose {
            ReadFor::Client { op } => Work::Client {
                op,
                kind: Op::Read { chunk, ext },
            },
            ReadFor::Repair => Work::Repair { chunk, ext },
            ReadFor::Copy { round } => Work::Copy { chunk, round, ext },
        };
        self.queue.push_front(work);
    }

    /// A move removal was emitted: this source may already have lost its local copy, even
    /// while the target still sees the old metadata. Retire its reads without failing the
    /// session or other chunks. Unique request ids keep delayed replies retired after rejoin.
    fn retire_source_reads(&mut self, i: usize, from: NodeId) {
        let chunk = i as ChunkIdx;
        let resync_source = self.chunks[i]
            .resync
            .as_ref()
            .is_some_and(|r| r.source == from)
            || self
                .digests
                .values()
                .any(|d| d.chunk == chunk && d.resync.is_some() && d.need.contains(&from));
        if resync_source {
            // Old snapshot replies name the aborted round and cannot affect its successor.
            // Copies already sent precede its next BeginResync on the member's stream.
            self.abort_resync(i);
        }
        let pending: Vec<(u64, u64)> = self
            .peers
            .get(&from)
            .and_then(|p| p.session.as_ref())
            .into_iter()
            .flat_map(|s| &s.inflight)
            .filter_map(|(&req, &(_, kind))| match kind {
                ReqKind::Read { id } if self.reads.get(&id).is_some_and(|r| r.chunk == chunk) => {
                    Some((req, id))
                }
                _ => None,
            })
            .collect();
        for (req, id) in pending.into_iter().rev() {
            if let Some(s) = self.peers.get_mut(&from).and_then(|p| p.session.as_mut()) {
                s.inflight.remove(&req);
            }
            self.retry_read(id);
        }
    }

    fn abort_resync(&mut self, i: usize) {
        let c = &mut self.chunks[i];
        let Some(r) = c.resync.take() else {
            return;
        };
        self.observer.close(i, r.member, false);
        if let Some(d) = c.dirty.get_mut(&r.member) {
            d.extend(&r.live);
            d.extend(&r.todo);
            d.extend(&r.force_copy);
        }
    }

    /// An ISR member failed. Remove it if the ISR stays at or above the minimum; otherwise
    /// writes wait for it to come back (spec §4 step 4).
    ///
    /// Members whose store is lost go first, in place of a removal already decided if need be:
    /// the others may come back with the only copy left.
    fn member_failed(&mut self, i: usize, n: NodeId) {
        let c = &self.chunks[i];
        if c.phase == Phase::Fencing || c.removing.contains(&n) {
            return;
        }
        #[cfg(test)]
        if self.bugs.remove_lost_like_others {
            if c.isr.len() - c.removing.len() > self.min_isr {
                self.chunks[i].removing.insert(n);
            }
            return;
        }
        self.chunks[i].removing.insert(n);
        self.trim_removals(i, Some(n));
    }

    /// Takes back removals of chunk `i` until the members left are as many as the minimum and
    /// one of them still has its store: first one with an open session, then `last`, then the highest
    /// node, and lost stores only when no other is left. Writes wait for a member that cannot be removed (spec §4);
    /// it is proposed again, if still failed, once that is possible.
    fn trim_removals(&mut self, i: usize, last: Option<NodeId>) {
        loop {
            let c = &self.chunks[i];
            let mut left = c.isr.difference(&c.removing).peekable();
            let intact = left.peek().is_none() || left.any(|&n| !self.lost(i, n));
            let enough = c.isr.len() - c.removing.len() >= self.min_isr.min(c.isr.len());
            if enough && intact {
                return;
            }
            let back = c.removing.iter().copied().max_by_key(|&n| {
                (
                    !self.lost(i, n),
                    self.session_of(n).is_some(),
                    Some(n) == last,
                    n,
                )
            });
            let Some(n) = back else {
                return;
            };
            self.chunks[i].removing.remove(&n);
        }
    }

    /// One pass over report rows/extents. The transport shares the row/extent budget; this also
    /// checks geometry on local, unencoded replies. A chunk that the Hello named and that has no
    /// row is not held there: it is given nothing (docs/issues/13, S9).
    fn valid_fenced(
        uncertain: &[(ChunkIdx, Vec<Extent>)],
        chunks: usize,
        blocks_per_chunk: Block,
        #[cfg(test)] work: &mut FencedWork,
    ) -> bool {
        if uncertain.len() > UNCERTAINTY_BUDGET as usize {
            return false;
        }
        let mut total = 0usize;
        let mut previous_chunk = None;
        for (chunk, exts) in uncertain {
            #[cfg(test)]
            {
                work.rows += 1;
            }
            if *chunk as usize >= chunks
                || previous_chunk.is_some_and(|previous| previous >= *chunk)
            {
                return false;
            }
            previous_chunk = Some(*chunk);
            let Some(count) = total.checked_add(exts.len()) else {
                return false;
            };
            total = count;
            if total > UNCERTAINTY_BUDGET as usize {
                return false;
            }
            let mut previous_end = None;
            for ext in exts {
                #[cfg(test)]
                {
                    work.extents += 1;
                }
                let Some(end) = ext.start.checked_add(ext.len) else {
                    return false;
                };
                if ext.len == 0
                    || end > blocks_per_chunk
                    || previous_end.is_some_and(|previous| previous > ext.start)
                {
                    return false;
                }
                previous_end = Some(end);
            }
        }
        // Existing Fenced v1 body: tag + request + row count, then 8 bytes per row/extent.
        // Keep the check here as local replies do not pass through the transport preflight.
        let body = uncertain
            .len()
            .checked_add(total)
            .and_then(|entries| entries.checked_mul(8))
            .and_then(|bytes| bytes.checked_add(13));
        body.is_some_and(|bytes| bytes <= 1_048_704)
    }

    fn on_fenced(&mut self, now: Time, from: NodeId, uncertain: &[(ChunkIdx, Vec<Extent>)]) {
        let lost: Vec<bool> = (0..self.chunks.len()).map(|i| self.lost(i, from)).collect();
        let mut rows = uncertain.iter().peekable();
        let mut lacking = None;
        for (i, c) in self.chunks.iter_mut().enumerate() {
            #[cfg(test)]
            {
                self.fenced_work.chunks += 1;
            }
            let exts = if rows.peek().is_some_and(|(chunk, _)| *chunk as usize == i) {
                #[cfg(test)]
                {
                    self.fenced_work.merged_rows += 1;
                }
                rows.next().map(|(_, exts)| exts)
            } else {
                None
            };
            let placed = c.replicas.iter().any(|node| {
                #[cfg(test)]
                {
                    self.fenced_work.replica_checks += 1;
                }
                *node == from
            });
            #[cfg(test)]
            let exts = exts.or(self
                .bugs
                .fence_without_a_row
                .then_some(const { &Vec::new() }));
            let Some(exts) = exts.filter(|_| placed && !lost[i]) else {
                if exts.is_none() && c.isr.contains(&from) && !lost[i] {
                    lacking.get_or_insert(i as ChunkIdx);
                }
                continue;
            };
            c.fenced.insert(from);
            if c.phase == Phase::Fencing && c.isr.contains(&from) {
                c.first_fence.get_or_insert(now);
                for x in exts {
                    #[cfg(test)]
                    {
                        self.fenced_work.union_extents += 1;
                    }
                    c.uncertain.insert(*x);
                }
            }
        }
        // One for the reply: it may lack thousands.
        if let Some(chunk) = lacking {
            self.events.push(Event::Suspect {
                node: from,
                chunk,
                reason: "it is in the ISR as last seen, and does not hold it (the first such chunk)",
            });
        }
    }

    /// A session to `n` (re)opened: resend every in-flight write that `n` must hold and has
    /// not acknowledged (spec §4 step 4).
    fn retransmit(&mut self, now: Time, n: NodeId) {
        let seqs: Vec<u64> = self
            .writes
            .iter()
            .filter(|(_, w)| {
                !w.acked.contains(&n) && self.chunks[w.chunk as usize].required().contains(&n)
            })
            .map(|(&s, _)| s)
            .collect();
        for seq in seqs {
            self.send_write(now, seq, n);
        }
    }

    fn send_write(&mut self, now: Time, seq: u64, to: NodeId) {
        let w = &self.writes[&seq];
        if self.lost(w.chunk as usize, to) {
            return;
        }
        let repair = w.client.is_none();
        #[cfg(test)]
        let repair = repair && !self.bugs.prune_reconcile;
        let acked_below = self.writes.keys().next().copied().unwrap_or(self.next_seq);
        let body = Request::Write {
            chunk: w.chunk,
            ext: w.ext,
            data: w.data.clone(),
            version: Version {
                epoch: self.epoch,
                seq,
            },
            prune: (!repair).then_some(Version {
                epoch: self.epoch,
                seq: acked_below,
            }),
        };
        let chunk = w.chunk;
        if self.send(now, to, body, ReqKind::Write { seq, chunk }) {
            self.writes.get_mut(&seq).expect("write").sent.insert(to);
            if let Some(r) = self.chunks[chunk as usize]
                .resync
                .as_mut()
                .filter(|r| r.member == to)
            {
                r.unacked.insert(seq);
            }
        }
    }

    fn start_write(
        &mut self,
        now: Time,
        chunk: ChunkIdx,
        ext: Extent,
        data: P,
        client: Option<u64>,
    ) {
        let seq = self.next_seq;
        self.next_seq += 1;
        let i = chunk as usize;
        let sample = self.latency.as_ref().and_then(|_| {
            let members = self.chunks[i].isr.iter().copied();
            // A lost store is sent nothing.
            Sample::new(now, members.filter(|&n| !self.lost(i, n)))
        });
        self.writes.insert(
            seq,
            WriteOp {
                chunk,
                ext,
                data,
                client,
                sent: BTreeSet::new(),
                acked: BTreeSet::new(),
                sample,
            },
        );
        let c = &mut self.chunks[chunk as usize];
        let mut targets = c.required();
        if let Some(r) = c.resync.as_mut() {
            if r.started {
                targets.insert(r.member);
                r.live.insert(ext);
            } else {
                // Before BeginResync Ack: Mapped (or the gap until Ack) may omit this write.
                r.force_copy.insert(ext);
            }
        }
        for (r, d) in c.dirty.iter_mut() {
            if !targets.contains(r) {
                d.insert(ext);
            }
        }
        for n in targets {
            self.send_write(now, seq, n);
        }
        self.check_write(seq);
    }

    fn check_write(&mut self, seq: u64) {
        let w = &self.writes[&seq];
        if !self.write_quorum(w.chunk as usize).is_subset(&w.acked) {
            return;
        }
        let w = self.writes.remove(&seq).expect("write");
        let c = &mut self.chunks[w.chunk as usize];
        c.locks.remove(&w.ext);
        match w.client {
            Some(op) => self.out.push(Output::Done {
                op,
                result: OpResult::Written,
            }),
            None => {
                if let Phase::Reconciling { pending } = &mut c.phase {
                    pending.remove(&w.ext);
                }
                self.release_bulk();
            }
        }
    }

    /// Source mapped extents for a resync: once every probe has answered, copy only those and
    /// discard the rest of the plan.
    fn on_mapped(&mut self, now: Time, chunk: ChunkIdx, round: u64, exts: &[Extent]) {
        let Some(r) = self.resync_mut(chunk, round) else {
            return;
        };
        if r.awaiting_mapped == 0 {
            return;
        }
        for e in exts {
            r.mapped.insert(*e);
        }
        r.awaiting_mapped -= 1;
        if r.awaiting_mapped > 0 {
            return;
        }
        let mapped = std::mem::take(&mut r.mapped);
        let planned = r.todo.clone();
        let force = r.force_copy.clone();
        let mut todo = planned.intersection(&mapped);
        todo.extend(&force);
        let mut holes = ExtentSet::new();
        for e in planned.iter() {
            for h in mapped.missing_from(&e) {
                holes.insert(h);
            }
        }
        for e in force.iter() {
            holes.remove(&e);
        }
        r.todo = todo;
        r.discard = holes;
        // Force-copies so far are in todo; clear so post-Mapped writes accumulate until Ack.
        r.force_copy.clear();
        let member = r.member;
        let body = Request::BeginResync { chunk };
        if !self.send(now, member, body, ReqKind::BeginResync { chunk, round }) {
            self.abort_resync(chunk as usize);
        }
    }

    /// Digests from one ISR member. When every member has answered, repair only the blocks
    /// where digests disagree (or skip repair entirely when they all match).
    /// `req` is the reply's request and when it was sent.
    fn on_digest(
        &mut self,
        now: Time,
        from: NodeId,
        req: (u64, Time),
        id: u64,
        sums: Vec<Option<u32>>,
    ) {
        let Some(d) = self.digests.get_mut(&id) else {
            return;
        };
        if !d.need.contains(&from) || sums.len() != d.ext.len as usize {
            // As in `on_reply`: back in flight, so that the session's failure sends it again.
            self.put_back(from, req.0, req.1, ReqKind::Digest { id });
            self.events.push(Event::SessionFailed {
                node: from,
                reason: "a digest reply did not answer its request",
            });
            self.fail_peer(now, from);
            return;
        }
        d.got.insert(from, sums);
        #[cfg(test)]
        let trust_one = self.bugs.trust_single_digest;
        #[cfg(not(test))]
        let trust_one = false;
        let ready = trust_one || d.got.len() == d.need.len();
        if !ready {
            return;
        }
        let d = self.digests.remove(&id).expect("digest");
        self.release_bulk();
        let mismatch = if trust_one && d.resync.is_none() {
            // Bug: treat the first reply as agreement and never repair.
            ExtentSet::new()
        } else {
            digest_mismatch(&d.ext, &d.got)
        };
        if let Some(round) = d.resync {
            let max_io = self.max_io;
            let pieces = mismatch.pieces(max_io);
            if let Some(r) = self.resync_mut(d.chunk, round) {
                r.todo.remove(&d.ext);
                for &ext in &pieces {
                    r.todo.insert(ext);
                }
                if let Some(n) = self.observer.counts(d.chunk, round) {
                    n.compared += u64::from(d.ext.len);
                }
            }
            for ext in pieces.into_iter().rev() {
                self.queue.push_front(Work::Copy {
                    chunk: d.chunk,
                    round,
                    ext,
                });
            }
            let _ = now;
            return;
        }
        let i = d.chunk as usize;
        if let Phase::Reconciling { pending } = &mut self.chunks[i].phase {
            // Agreed blocks need no copy; remove the whole piece, then re-queue mismatches.
            pending.remove(&d.ext);
            for ext in mismatch.pieces(self.max_io).into_iter().rev() {
                pending.insert(ext);
                self.queue.push_front(Work::Repair {
                    chunk: d.chunk,
                    ext,
                });
            }
        }
        let _ = now;
    }

    fn on_read(&mut self, now: Time, id: u64, data: P) {
        let Some(r) = self.reads.remove(&id) else {
            return;
        };
        let (chunk, ext) = (r.chunk, r.ext);
        match r.purpose {
            ReadFor::Client { op } => {
                self.chunks[chunk as usize].locks.remove(&ext);
                if self.lease_ok(chunk as usize, now) {
                    // Served, possibly by the member that failed it before (docs/issues/5).
                    self.avoid.remove(&op);
                    self.out.push(Output::Done {
                        op,
                        result: OpResult::Read(data),
                    });
                } else {
                    self.queue.push_front(Work::Client {
                        op,
                        kind: Op::Read { chunk, ext },
                    });
                }
            }
            // Keep the lock: the repair write takes it over.
            ReadFor::Repair => self.start_write(now, chunk, ext, data, None),
            ReadFor::Copy { round } => {
                if r.locked {
                    self.chunks[chunk as usize].locks.remove(&ext);
                }
                let sent = match self.resync_mut(chunk, round) {
                    Some(rs) => {
                        let (member, session) = (rs.member, rs.session);
                        self.session_of(member) == Some(session) && {
                            let body = Request::Copy { chunk, ext, data };
                            self.send(now, member, body, ReqKind::Copy { chunk, round, ext })
                        }
                    }
                    None => false,
                };
                if !sent {
                    self.release_bulk();
                }
            }
        }
    }

    /// Members whose acknowledgement completes a write: the ISR and a joining replica.
    fn write_quorum(&self, i: usize) -> BTreeSet<NodeId> {
        let c = &self.chunks[i];
        #[cfg(test)]
        {
            let mut r = if self.bugs.late_join {
                c.isr.clone()
            } else {
                c.required()
            };
            if self.bugs.ack_before_shrink {
                r.retain(|n| !c.removing.contains(n));
            }
            r
        }
        #[cfg(not(test))]
        c.required()
    }

    /// Revalidate a queued client success at the frontend's final clock sample.
    /// The operation already passed its read/write rules; leases must still hold for
    /// every chunk it touched, and no fencing transition may have deposed this target.
    pub fn revalidate_success(&self, now: Time, chunks: &[ChunkIdx]) -> bool {
        !self.deposed
            && chunks.iter().all(|&chunk| {
                self.chunks.get(chunk as usize).is_some() && self.lease_ok(chunk as usize, now)
            })
    }

    /// Every member that must confirm the lease has done so recently (spec §5).
    fn lease_ok(&self, i: usize, now: Time) -> bool {
        let c = &self.chunks[i];
        #[cfg(test)]
        {
            if self.bugs.no_lease {
                return true;
            }
            if self.bugs.late_join {
                return c
                    .isr
                    .iter()
                    .all(|n| self.peers.get(n).is_some_and(|p| p.confirmed_until > now));
            }
        }
        c.required().iter().all(|n| {
            !(c.isr.contains(n) && self.lost(i, *n))
                && self.peers.get(n).is_some_and(|p| p.confirmed_until > now)
        })
    }

    fn pending_blocked(&self, i: usize) -> bool {
        #[cfg(test)]
        if self.bugs.admit_pending_io {
            return false;
        }
        self.chunks.get(i).is_some_and(|c| c.pending_initial > 0)
    }

    /// Records the snapshot pending-initial count. A change requires a new Hello before
    /// the cached barrier can clear.
    pub fn set_pending_initial(&mut self, chunk: ChunkIdx, count: u32) {
        if let Some(c) = self.chunks.get_mut(chunk as usize) {
            c.pending_initial = count;
        }
    }

    /// Snapshot pending-initial count last installed for `chunk`.
    pub fn pending_initial(&self, chunk: ChunkIdx) -> u32 {
        self.chunks
            .get(chunk as usize)
            .map_or(0, |c| c.pending_initial)
    }

    /// A usable member to read from: this node if possible, else the lowest id. The slow ones
    /// only if there is no other (docs/issues/47).
    fn source(&self, i: usize, exclude: Option<NodeId>) -> Option<NodeId> {
        if self.pending_blocked(i) {
            return None;
        }
        self.first_usable(i, |n| Some(n) != exclude && !self.is_slow(n))
            .or_else(|| self.first_usable(i, |n| Some(n) != exclude))
    }

    /// The first usable member that `may` admits: this node, then the lowest id.
    fn first_usable(&self, i: usize, may: impl Fn(NodeId) -> bool) -> Option<NodeId> {
        #[cfg(test)]
        if self.bugs.prefer_open_replicas && self.latency.is_some() {
            let replicas = self.chunks[i].replicas.iter().copied();
            let mut open = replicas.filter(|&n| may(n) && self.session_of(n).is_some());
            let local = open.clone().find(|&n| n == self.node);
            return local.or_else(|| open.next());
        }
        let ok = |n: &NodeId| may(*n) && self.is_usable(i, *n);
        if ok(&self.node) {
            return Some(self.node);
        }
        self.chunks[i].isr.iter().copied().find(ok)
    }

    /// Whether a read of chunk `i` may go to `n` now: an ISR member, its session open.
    fn is_usable(&self, i: usize, n: NodeId) -> bool {
        self.chunks[i].isr.contains(&n) && self.may_read_from(i, n) && self.session_of(n).is_some()
    }

    /// [`Target::source`], for `asks`: the test build checks and counts each choice.
    fn choose(&mut self, i: usize, exclude: Option<NodeId>, asks: Asks) -> Option<NodeId> {
        let from = self.source(i, exclude);
        #[cfg(test)]
        self.check_choice(i, exclude, asks, from);
        #[cfg(not(test))]
        let _ = asks;
        from
    }

    /// Whether chunk `i` has an ISR member other than `failed` that reads may go to, now or
    /// once its session opens: one whose removal is not in flight.
    fn has_other_source(&self, i: usize, failed: NodeId) -> bool {
        self.chunks[i]
            .isr
            .iter()
            .any(|&n| n != failed && self.may_read_from(i, n))
    }

    /// Whether ISR member `n` of chunk `i` may serve reads: not while its removal is in flight
    /// (§5, read sources), nor once its store is lost.
    fn may_read_from(&self, i: usize, n: NodeId) -> bool {
        #[cfg(test)]
        if self.bugs.read_from_removing {
            return true;
        }
        let c = &self.chunks[i];
        !self.lost(i, n)
            && !c.removing.contains(&n)
            && c.drop_replica != Some(n)
            && !c.read_blocked.contains_key(&n)
    }

    fn start_read(
        &mut self,
        now: Time,
        i: usize,
        ext: Extent,
        from: NodeId,
        purpose: ReadFor,
        lock: bool,
    ) {
        let id = self.next_read;
        self.next_read += 1;
        if lock {
            self.chunks[i].locks.insert(ext);
        }
        self.reads.insert(
            id,
            ReadOp {
                chunk: i as ChunkIdx,
                ext,
                purpose,
                locked: lock,
            },
        );
        let body = Request::Read {
            chunk: i as ChunkIdx,
            ext,
        };
        let sent = self.send(now, from, body, ReqKind::Read { id });
        debug_assert!(sent);
    }

    /// Tries to start one queued item. Returns false if it must wait.
    fn try_start(&mut self, now: Time, w: &Work<P>) -> bool {
        match w {
            Work::Client { op, kind } => {
                let op = *op;
                let (chunk, ext) = kind.key();
                let i = chunk as usize;
                let c = &self.chunks[i];
                if c.phase != Phase::Ready || c.locks.overlaps(&ext) || self.pending_blocked(i) {
                    return false;
                }
                match kind {
                    Op::Write { data, .. } => {
                        self.chunks[i].locks.insert(ext);
                        self.start_write(now, chunk, ext, data.clone(), Some(op));
                        true
                    }
                    Op::Read { .. } => {
                        if !self.lease_ok(i, now) {
                            return false;
                        }
                        // A read that failed on a member goes to another one. With no other
                        // member left to serve it, it goes back to that member once more, in
                        // case the failure passed, and ends as unreadable if it fails there
                        // again (docs/issues/5).
                        let avoid = self.avoid.get(&op).copied();
                        let other =
                            avoid.is_some_and(|(failed, _)| self.has_other_source(i, failed));
                        let exclude = match avoid {
                            Some((failed, n)) if n >= 2 || other => Some(failed),
                            _ => None,
                        };
                        let Some(from) = self.choose(i, exclude, Asks::Read) else {
                            if exclude.is_some() && !other {
                                self.avoid.remove(&op);
                                self.out.push(Output::Done {
                                    op,
                                    result: OpResult::Unreadable,
                                });
                                return true;
                            }
                            return false;
                        };
                        // Sent elsewhere, the read avoids the member that failed it no longer:
                        // if this one fails too, that member may serve it again.
                        if avoid.is_some_and(|(failed, _)| failed != from) {
                            self.avoid.remove(&op);
                        }
                        self.start_read(now, i, ext, from, ReadFor::Client { op }, true);
                        true
                    }
                }
            }
            &Work::Digest { chunk, ext } => {
                let i = chunk as usize;
                let c = &self.chunks[i];
                if !matches!(c.phase, Phase::Reconciling { .. }) || self.bulk >= self.max_bulk {
                    return false;
                }
                let need: BTreeSet<NodeId> = c.isr.iter().copied().collect();
                if need.is_empty()
                    || need
                        .iter()
                        .any(|&n| self.lost(i, n) || self.session_of(n).is_none())
                {
                    return false;
                }
                let id = self.next_digest;
                self.next_digest += 1;
                self.bulk += 1;
                self.digests.insert(
                    id,
                    DigestOp {
                        chunk,
                        ext,
                        need: need.clone(),
                        got: BTreeMap::new(),
                        resync: None,
                    },
                );
                let body = Request::Digest { chunk, ext };
                for n in need {
                    if !self.send(now, n, body.clone(), ReqKind::Digest { id }) {
                        // Session vanished mid-send: fail the digest and retry later.
                        self.digests.remove(&id);
                        self.release_bulk();
                        return false;
                    }
                }
                true
            }
            &Work::Repair { chunk, ext } => {
                let i = chunk as usize;
                let c = &self.chunks[i];
                if !matches!(c.phase, Phase::Reconciling { .. })
                    || c.locks.overlaps(&ext)
                    || self.bulk >= self.max_bulk
                    || self.pending_blocked(i)
                {
                    return false;
                }
                let Some(from) = self.choose(i, None, Asks::Read) else {
                    return false;
                };
                self.bulk += 1;
                self.start_read(now, i, ext, from, ReadFor::Repair, true);
                true
            }
            &Work::Copy { chunk, round, ext } => {
                // Copies take no lock: the replica's resync filter keeps them from
                // overwriting live writes, so a resync never stalls client I/O.
                let i = chunk as usize;
                let Some(r) = self.chunks[i].resync.as_ref().filter(|r| r.round == round) else {
                    return true; // resync aborted or finished: drop
                };
                let member = r.member;
                if self.bulk >= self.max_bulk {
                    return false;
                }
                let Some(from) = self.choose(i, Some(member), Asks::Read) else {
                    return false;
                };
                self.bulk += 1;
                self.start_read(now, i, ext, from, ReadFor::Copy { round }, false);
                true
            }
            &Work::Discard { chunk, round, ext } => {
                let i = chunk as usize;
                let Some(r) = self.chunks[i].resync.as_ref().filter(|r| r.round == round) else {
                    return true;
                };
                let member = r.member;
                if self.bulk >= self.max_bulk || self.session_of(member).is_none() {
                    return false;
                }
                self.bulk += 1;
                let body = Request::Discard { chunk, ext };
                if !self.send(now, member, body, ReqKind::Discard { chunk, round, ext }) {
                    self.release_bulk();
                    return false;
                }
                true
            }
            &Work::ResyncDigest { chunk, round, ext } => {
                let i = chunk as usize;
                let Some(r) = self.chunks[i].resync.as_ref().filter(|r| r.round == round) else {
                    return true;
                };
                let member = r.member;
                if self.bulk >= self.max_bulk || self.session_of(member).is_none() {
                    return false;
                }
                let Some(from) = self.choose(i, Some(member), Asks::Resync) else {
                    return false;
                };
                if self.session_of(from).is_none() {
                    return false;
                }
                let id = self.next_digest;
                self.next_digest += 1;
                self.bulk += 1;
                let need: BTreeSet<NodeId> = [from, member].into_iter().collect();
                self.digests.insert(
                    id,
                    DigestOp {
                        chunk,
                        ext,
                        need: need.clone(),
                        got: BTreeMap::new(),
                        resync: Some(round),
                    },
                );
                let body = Request::Digest { chunk, ext };
                for n in need {
                    if !self.send(now, n, body.clone(), ReqKind::Digest { id }) {
                        self.digests.remove(&id);
                        self.release_bulk();
                        return false;
                    }
                }
                true
            }
        }
    }

    /// Queues the digests of the chunks fenced in this progress pass ahead of what was queued
    /// before, from the lowest chunk's first piece up (S1).
    fn queue_newly_fenced(&mut self) {
        for (i, pieces) in std::mem::take(&mut self.newly_fenced).into_iter().rev() {
            for ext in pieces.into_iter().rev() {
                self.queue.push_front(Work::Digest {
                    chunk: i as ChunkIdx,
                    ext,
                });
            }
        }
    }

    /// Starts whatever queued work can start. Client operations on overlapping extents start
    /// in submission order. While a queued client operation waits on a chunk that does not
    /// serve, the free slots go first to that chunk's reconciliation, with at most one resync
    /// item in flight beside it (docs/issues/11, S3); otherwise the queue is tried in its
    /// order.
    fn pump(&mut self, now: Time) {
        if self.deposed {
            return;
        }
        self.queue_newly_fenced();
        #[cfg(test)]
        let in_order = self.unready == 0 || self.bugs.today_pump;
        #[cfg(not(test))]
        let in_order = self.unready == 0;
        if in_order {
            self.last_waited = false;
            self.pump_in_order(now);
            return;
        }
        // Pass 1: drop stale resync items, find the waited chunks in wait order, and note each
        // bulk item's place.
        let mut items: Vec<Option<Work<P>>> = std::mem::take(&mut self.queue)
            .into_iter()
            .map(Some)
            .collect();
        // Each waited chunk's wait rank.
        let mut rank: HashMap<ChunkIdx, usize> = HashMap::new();
        let mut reconcile_all: Vec<(usize, ChunkIdx)> = Vec::new();
        let mut resync: Vec<usize> = Vec::new();
        for (k, item) in items.iter_mut().enumerate() {
            let Some(w) = item.as_ref() else {
                continue;
            };
            match w.class() {
                Class::Client => {
                    let Work::Client { kind, .. } = w else {
                        continue;
                    };
                    let chunk = kind.key().0;
                    let serves = self
                        .chunks
                        .get(chunk as usize)
                        .is_none_or(|c| c.phase == Phase::Ready);
                    if !serves {
                        let next = rank.len();
                        rank.entry(chunk).or_insert(next);
                    }
                }
                Class::Reconcile(chunk) => reconcile_all.push((k, chunk)),
                Class::Resync(chunk, round) => {
                    let live = self.chunks[chunk as usize]
                        .resync
                        .as_ref()
                        .is_some_and(|r| r.round == round);
                    if live {
                        resync.push(k);
                    } else {
                        // As `try_start` does: the round was aborted or finished.
                        *item = None;
                    }
                }
            }
        }
        if rank.is_empty() {
            self.last_waited = false;
            self.queue = items.into_iter().flatten().collect();
            self.pump_in_order(now);
            return;
        }
        #[cfg(test)]
        {
            self.stats.waited_pumps += 1;
            if !resync.is_empty() {
                self.stats.waited_pumps_with_resync += 1;
            }
        }
        let is_waited = |c: ChunkIdx| rank.contains_key(&c);
        // The waited chunks' items, chunk by chunk in wait order, and the others, each in
        // queue order.
        let mut by_rank: Vec<Vec<usize>> = vec![Vec::new(); rank.len()];
        let mut reconcile: Vec<usize> = Vec::new();
        for &(k, c) in &reconcile_all {
            match rank.get(&c) {
                Some(&r) => by_rank[r].push(k),
                None => reconcile.push(k),
            }
        }
        let waited: Vec<usize> = by_rank.concat();
        // What is in flight, from the maps.
        let mut resync_in_flight = self.digests.values().filter(|d| d.resync.is_some()).count()
            + self
                .reads
                .values()
                .filter(|r| matches!(r.purpose, ReadFor::Copy { .. }))
                .count()
            + self
                .peers
                .values()
                .filter_map(|p| p.session.as_ref())
                .flat_map(|s| s.inflight.values())
                .filter(|(_, k)| matches!(k, ReqKind::Copy { .. } | ReqKind::Discard { .. }))
                .count();
        let mut waited_in_flight = self
            .digests
            .values()
            .filter(|d| d.resync.is_none() && is_waited(d.chunk))
            .count()
            + self
                .reads
                .values()
                .filter(|r| matches!(r.purpose, ReadFor::Repair) && is_waited(r.chunk))
                .count()
            + self
                .writes
                .values()
                .filter(|w| w.client.is_none() && is_waited(w.chunk))
                .count();
        #[cfg(test)]
        let before = self.client_view();
        // The selection (S3): one start per round, while a slot is free.
        let (mut wc, mut rc, mut cc) = (0, 0, 0);
        while self.bulk < self.max_bulk {
            if resync_in_flight == 0
                && self.last_waited
                && self.start_first(now, &mut items, &resync, &mut rc)
            {
                resync_in_flight += 1;
                self.last_waited = false;
                continue;
            }
            if self.start_first(now, &mut items, &waited, &mut wc) {
                waited_in_flight += 1;
                self.last_waited = true;
                continue;
            }
            let started = if waited_in_flight > 0 {
                if resync_in_flight == 0 && self.start_first(now, &mut items, &resync, &mut rc) {
                    resync_in_flight += 1;
                    true
                } else {
                    self.start_first(now, &mut items, &reconcile, &mut cc)
                }
            } else {
                match self.start_merged(now, &mut items, (&resync, &mut rc), (&reconcile, &mut cc))
                {
                    Some(true) => {
                        resync_in_flight += 1;
                        true
                    }
                    Some(false) => true,
                    None => false,
                }
            };
            if !started {
                break;
            }
            self.last_waited = false;
        }
        #[cfg(test)]
        assert!(
            before == self.client_view(),
            "bulk starts changed what client operations depend on"
        );
        // Pass 2: every client operation, in queue order, as `pump_in_order` tries them.
        debug_assert!(self.queue.is_empty(), "the selection queued work");
        let mut blocked: BTreeMap<ChunkIdx, ExtentSet> = BTreeMap::new();
        let mut keep = VecDeque::new();
        for w in items.into_iter().flatten() {
            if self.deposed {
                return;
            }
            let Work::Client { kind, .. } = &w else {
                keep.push_back(w);
                continue;
            };
            let (c, x) = kind.key();
            let behind = blocked.get(&c).is_some_and(|b| b.overlaps(&x));
            if behind || !self.try_start(now, &w) {
                blocked.entry(c).or_default().insert(x);
                keep.push_back(w);
            }
        }
        self.queue = keep;
    }

    /// Starts the first item of `list` from `cursor` on that starts, and moves the cursor past
    /// every item tried: an item that does not start now cannot start later in the same pump.
    fn start_first(
        &mut self,
        now: Time,
        items: &mut [Option<Work<P>>],
        list: &[usize],
        cursor: &mut usize,
    ) -> bool {
        while let Some(&k) = list.get(*cursor) {
            *cursor += 1;
            if self.try_item(now, items, k) {
                return true;
            }
        }
        false
    }

    /// Starts the first item that starts of two lists merged by queue index. Returns whether
    /// it was one of the first list's, or `None` if nothing started.
    fn start_merged(
        &mut self,
        now: Time,
        items: &mut [Option<Work<P>>],
        (a, ac): (&[usize], &mut usize),
        (b, bc): (&[usize], &mut usize),
    ) -> Option<bool> {
        loop {
            let first = match (a.get(*ac), b.get(*bc)) {
                (None, None) => return None,
                (Some(x), Some(y)) => x < y,
                (x, _) => x.is_some(),
            };
            let k = if first {
                *ac += 1;
                a[*ac - 1]
            } else {
                *bc += 1;
                b[*bc - 1]
            };
            if self.try_item(now, items, k) {
                return Some(first);
            }
        }
    }

    /// Tries the queued item at index `k`; once started, it leaves the queue.
    fn try_item(&mut self, now: Time, items: &mut [Option<Work<P>>], k: usize) -> bool {
        let Some(w) = items[k].take() else {
            return false;
        };
        if self.try_start(now, &w) {
            return true;
        }
        items[k] = Some(w);
        false
    }

    /// What client operations depend on, which bulk starts must leave as it is: the locks of
    /// every serving chunk, and the open sessions.
    #[cfg(test)]
    fn client_view(&self) -> (Vec<Option<ExtentSet>>, Vec<(NodeId, u64)>) {
        let locks = self
            .chunks
            .iter()
            .map(|c| (c.phase == Phase::Ready).then(|| c.locks.clone()))
            .collect();
        let open = self
            .peers
            .iter()
            .filter_map(|(&n, p)| p.session.as_ref().filter(|s| s.open).map(|s| (n, s.id)))
            .collect();
        (locks, open)
    }

    /// Tries the queue in its order: the pump before docs/issues/11, unchanged.
    fn pump_in_order(&mut self, now: Time) {
        let mut blocked: BTreeMap<ChunkIdx, ExtentSet> = BTreeMap::new();
        let mut keep = VecDeque::new();
        while let Some(w) = self.queue.pop_front() {
            if self.deposed {
                return;
            }
            let client = match &w {
                Work::Client { kind, .. } => Some(kind.key()),
                _ => None,
            };
            let behind =
                client.is_some_and(|(c, x)| blocked.get(&c).is_some_and(|b| b.overlaps(&x)));
            if behind || !self.try_start(now, &w) {
                if let Some((c, x)) = client {
                    blocked.entry(c).or_default().insert(x);
                }
                keep.push_back(w);
            }
        }
        self.queue = keep;
    }

    /// Advances fencing, reconciliation, resync, ISR changes and queued work.
    fn progress(&mut self, now: Time) {
        if self.deposed {
            return;
        }
        for i in 0..self.chunks.len() {
            self.advance_chunk(now, i);
        }
        self.send_meta(now);
        self.pump(now);
    }

    /// Advances one chunk: failed members, fencing, reconciliation, resync.
    fn advance_chunk(&mut self, now: Time, i: usize) {
        let Ok(wait) = self.timing.takeover_wait() else {
            self.invalidate_clock();
            return;
        };
        {
            // ISR members without a session have failed. A Hello still in flight is not a
            // failure: identity role changes close the old session and Hello again.
            let failed = |n: &NodeId| self.lost(i, *n) || !self.session_held(*n);
            if self.chunks[i].phase != Phase::Fencing && self.chunks[i].isr.iter().any(failed) {
                let gone: Vec<NodeId> = self.chunks[i].isr.iter().copied().filter(failed).collect();
                for n in gone {
                    self.member_failed(i, n);
                }
            }
            let min = self.min_isr;
            let c = &mut self.chunks[i];
            match &c.phase {
                Phase::Fencing => {
                    if c.isr.is_subset(&c.fenced) {
                        #[cfg(test)]
                        if !self.bugs.keep_takeover_removals {
                            c.removing.clear();
                        }
                        #[cfg(not(test))]
                        c.removing.clear();
                        let pending = c.uncertain.clone();
                        #[cfg(test)]
                        let pending = if self.bugs.no_reconcile {
                            ExtentSet::new()
                        } else {
                            pending
                        };
                        // Digests first, then repairs only where ISR members disagree. Queued
                        // once the progress pass is over (`queue_newly_fenced`).
                        let pieces = pending.pieces(self.max_digest);
                        #[cfg(test)]
                        if self.bugs.today_queue_order {
                            for ext in pieces.iter().rev() {
                                let chunk = i as ChunkIdx;
                                self.queue.push_front(Work::Digest { chunk, ext: *ext });
                            }
                        } else if !pieces.is_empty() {
                            self.newly_fenced.push((i, pieces));
                        }
                        #[cfg(not(test))]
                        if !pieces.is_empty() {
                            self.newly_fenced.push((i, pieces));
                        }
                        c.phase = Phase::Reconciling { pending };
                        #[cfg(test)]
                        if self.bugs.early_settle {
                            self.settle(now, i);
                        }
                    } else if let Some(t) = c.first_fence {
                        let waited = t.checked_add(wait).is_some_and(|deadline| deadline <= now);
                        #[cfg(test)]
                        let waited = waited || self.bugs.no_takeover_wait;
                        let fenced = c.isr.intersection(&c.fenced).count();
                        #[cfg(test)]
                        let keep = self.bugs.keep_takeover_removals;
                        #[cfg(not(test))]
                        let keep = false;
                        // Decided anew at every pass, until the change is made: a member fenced
                        // before may have lost its store, and one away may be back.
                        if !keep {
                            c.removing.clear();
                        }
                        if waited && fenced >= min {
                            let unfenced: Vec<NodeId> =
                                c.isr.difference(&c.fenced).copied().collect();
                            c.removing.extend(unfenced);
                        }
                    }
                }
                Phase::Reconciling { .. } | Phase::Ready => {}
            }
            let c = &mut self.chunks[i];
            if matches!(&c.phase, Phase::Reconciling { pending } if pending.is_empty()) {
                c.phase = Phase::Ready;
                self.unready -= 1;
                // The ISR agrees on everything older than this epoch now.
                #[cfg(test)]
                let settle = !self.bugs.early_settle;
                #[cfg(not(test))]
                let settle = true;
                if settle {
                    self.settle(now, i);
                }
            }
            let c = &self.chunks[i];
            if c.phase == Phase::Ready {
                self.drive_resync(now, i);
                self.drive_move(i);
            }
        }
    }

    /// The next step of a requested move: add the destination as a replica outside the ISR
    /// (it is then resynced and joins like any replica out of the ISR); once it is in the ISR,
    /// drop the source. [`Target::send_meta`] checks each step against the current state.
    fn drive_move(&mut self, i: usize) {
        #[cfg(test)]
        let early = self.bugs.drop_before_join;
        #[cfg(not(test))]
        let early = false;
        let c = &mut self.chunks[i];
        let Some((from, to)) = c.moving else {
            return;
        };
        if c.add_replica.is_some() || c.drop_replica.is_some() || !c.replicas.contains(&from) {
            return;
        }
        if !c.replicas.contains(&to) {
            c.add_replica = Some(to);
        } else if (c.isr.contains(&to) || early)
            && c.joining.is_none()
            && c.resync.as_ref().is_none_or(|r| r.member != from)
        {
            c.drop_replica = Some(from);
        }
    }

    /// Starts a resync of an out-of-ISR replica, or proposes the expansion once it is done.
    fn drive_resync(&mut self, now: Time, i: usize) {
        let c = &self.chunks[i];
        if c.joining.is_some() {
            return;
        }
        if let Some(r) = &c.resync {
            let member = r.member;
            // Every write in flight on the chunk must be on the joiner already.
            let unacked = self
                .writes
                .values()
                .any(|w| w.chunk as usize == i && !w.acked.contains(&member));
            if r.started
                && r.todo.is_empty()
                && r.discard.is_empty()
                && r.unacked.is_empty()
                && !unacked
            {
                let left = r.todo.blocks() + r.discard.blocks();
                if let Some(Some(o)) = self.observer.rounds.get_mut(i) {
                    o.left = Some(left);
                }
                let c = &mut self.chunks[i];
                c.resync = None;
                c.joining = Some(member);
            }
            return;
        }
        // A move's source out of the ISR is not worth a resync once the destination is a
        // replica: it is about to go.
        let leaving = c
            .moving
            .filter(|(_, to)| c.replicas.contains(to))
            .map(|(from, _)| from);
        let Some(member) = c.replicas.iter().copied().find(|n| {
            !c.isr.contains(n)
                && Some(*n) != leaving
                && self.session_of(*n).is_some()
                && !self.is_withheld(*n, i as ChunkIdx)
        }) else {
            return;
        };
        let Some(from) = self.choose(i, Some(member), Asks::Resync) else {
            return;
        };
        let session = self.session_of(member).expect("open");
        let round = self.next_round;
        self.next_round += 1;
        let (plan, todo) = match self.chunks[i].dirty.get(&member) {
            Some(d) => (ResyncPlan::Dirty, d.clone()),
            None => (
                ResyncPlan::Whole,
                ExtentSet::of(Extent::new(0, self.blocks_per_chunk)),
            ),
        };
        self.observe_round(now, i, member, round, plan, todo.blocks());
        // Ask the source what holds data; copy only that, discard the rest (follow-ups §3).
        // A chunk larger than one probe is asked in pieces.
        let probes = ExtentSet::of(Extent::new(0, self.blocks_per_chunk)).pieces(self.max_mapped);
        // A pending Write may not have been admitted by the source yet. If it completes
        // before BeginResync Ack, it disappears from replay but must still be copied even
        // when the earlier Mapped snapshot saw a hole.
        let mut force_copy = ExtentSet::new();
        #[cfg(test)]
        let seed_pending = !self.bugs.skip_pending_resync_seed;
        #[cfg(not(test))]
        let seed_pending = true;
        if seed_pending {
            for w in self.writes.values().filter(|w| w.chunk as usize == i) {
                force_copy.insert(w.ext);
            }
        }
        self.chunks[i].resync = Some(Resync {
            member,
            source: from,
            round,
            session,
            awaiting_mapped: probes.len(),
            mapped: ExtentSet::new(),
            started: false,
            todo,
            force_copy,
            discard: ExtentSet::new(),
            live: ExtentSet::new(),
            unacked: BTreeSet::new(),
        });
        let chunk = i as ChunkIdx;
        for ext in probes {
            if !self.send(
                now,
                from,
                Request::Mapped { chunk, ext },
                ReqKind::Mapped { chunk, round },
            ) {
                self.abort_resync(i);
                return;
            }
        }
        // The BeginResync Ack replays writes still in flight into the member's new filter.
        // Ordered source requests alone do not prove that an earlier write was admitted.
    }

    /// Starts counting chunk `i`'s round, planned over `planned` blocks.
    fn observe_round(
        &mut self,
        now: Time,
        i: usize,
        member: NodeId,
        round: u64,
        plan: ResyncPlan,
        planned: u64,
    ) {
        #[cfg(test)]
        if self.bugs.no_observer {
            return;
        }
        if let Some(slot) = self.observer.rounds.get_mut(i) {
            *slot = Some(ResyncRound {
                member,
                round,
                plan,
                started: now,
                counts: RoundCounts {
                    planned,
                    ..RoundCounts::default()
                },
                left: None,
            });
        }
    }

    /// After a view: reports the totals of each member that is in the ISR of every chunk it
    /// holds, and drops those of one that holds none.
    fn summarize_resyncs(&mut self, now: Time) {
        let (chunks, events, epoch) = (&self.chunks, &mut self.events, self.epoch);
        self.observer.members.retain(|&node, t| {
            let mut held = chunks
                .iter()
                .filter(|c| c.replicas.contains(&node))
                .peekable();
            if held.peek().is_none() {
                return false;
            }
            if !held.all(|c| c.isr.contains(&node)) {
                return true;
            }
            let dirty = t.joined.values().filter(|&&p| p == ResyncPlan::Dirty);
            events.push(Event::ResyncSummary(ResyncSummary {
                node,
                epoch,
                planned: t.counts.planned,
                compared: t.counts.compared,
                copied: t.counts.copied,
                discarded: t.counts.discarded,
                joined_chunks: t.joined.len() as u64,
                dirty_chunks: dirty.count() as u64,
                aborted_rounds: t.aborted,
                elapsed_us: now.saturating_sub(t.since),
            }));
            false
        });
    }

    /// Proposes the pending ISR changes, one request at a time.
    fn send_meta(&mut self, now: Time) {
        if self.meta_inflight.is_some() {
            return;
        }
        // A move's step goes only while it still applies: the destination not yet a replica;
        // or the destination in the ISR, staying, and the ISR minimum kept without the source.
        let min = self.min_isr;
        #[cfg(test)]
        let early = self.bugs.drop_before_join;
        #[cfg(not(test))]
        let early = false;
        for c in &mut self.chunks {
            let Some((from, to)) = c.moving else {
                c.cancel_step();
                continue;
            };
            if c.add_replica.is_some() && c.replicas.contains(&to) {
                c.cancel_step();
            }
            if c.drop_replica.is_some() {
                let after = c
                    .isr
                    .iter()
                    .filter(|n| !c.removing.contains(n) && **n != from)
                    .count()
                    + usize::from(early && !c.isr.contains(&to));
                let joined = (c.isr.contains(&to) || early) && !c.removing.contains(&to);
                if !c.replicas.contains(&from) || !joined || after < min {
                    c.cancel_step();
                }
            }
        }
        // The service refuses a request that names a chunk whose initial copies are pending, and
        // with it the changes of every other chunk.
        let ready = |i: usize, c: &Chunk| c.change_pending() && !self.pending_blocked(i);
        if !self.chunks.iter().enumerate().any(|(i, c)| ready(i, c)) {
            return;
        }
        #[cfg(test)]
        let skip_resync = self.bugs.move_without_resync;
        #[cfg(not(test))]
        let skip_resync = false;
        #[cfg(test)]
        let batch_limit = if self.bugs.unbounded_meta_batch {
            usize::MAX
        } else {
            MAX_CHANGES_PER_REQUEST
        };
        #[cfg(not(test))]
        let batch_limit = MAX_CHANGES_PER_REQUEST;
        let count = self.chunks.len();
        let mut changes: Vec<IsrChange> = (0..count)
            .map(|offset| (self.next_meta_chunk + offset) % count)
            .map(|i| (i, &self.chunks[i]))
            .filter(|(i, c)| ready(*i, c))
            .take(batch_limit)
            .map(|(i, c)| {
                if let Some(u) = &c.unconfirmed {
                    let mut change = u.change.clone();
                    // A joiner lost since could not be named. A member is, by the store it had:
                    // the service refuses the drop without the move's destination in the ISR.
                    let left_out = |n: &NodeId| u.joiners.contains(n);
                    #[cfg(test)]
                    let left_out =
                        |n: &NodeId| left_out(n) || self.bugs.resend_without_lost_members;
                    change
                        .new_isr
                        .retain(|n| !(left_out(n) && self.lost(i, *n)));
                    return change;
                }
                let mut new_isr: BTreeSet<NodeId> =
                    c.isr.difference(&c.removing).copied().collect();
                // A joiner lost since its resync is left out. The request that named it may still
                // be applied, until this one makes the version it expects an old one: only then
                // is the join over (`apply_view`).
                let left_out = |j: NodeId| self.lost(i, j);
                #[cfg(test)]
                let left_out = |j: NodeId| left_out(j) && !self.bugs.keep_lost_joiner;
                new_isr.extend(c.joining.filter(|&j| !left_out(j)));
                let new_replicas = if let Some(to) = c.add_replica {
                    if skip_resync {
                        new_isr.insert(to);
                    }
                    let mut r = c.replicas.clone();
                    r.push(to);
                    Some(r)
                } else if let Some(from) = c.drop_replica {
                    new_isr.remove(&from);
                    if early && let Some((_, to)) = c.moving {
                        new_isr.insert(to);
                    }
                    Some(c.replicas.iter().copied().filter(|&n| n != from).collect())
                } else {
                    None
                };
                IsrChange {
                    chunk: i as ChunkIdx,
                    expected_ver: c.isr_ver,
                    new_isr,
                    new_replicas,
                }
            })
            .collect();
        if changes.is_empty() {
            return;
        }
        // An adopted drop goes alone: a refusal is then its own, and refuses nothing else.
        let alone = |c: &IsrChange| self.chunks[c.chunk as usize].unconfirmed.is_some();
        let others = changes.iter().take_while(|c| !alone(c)).count();
        changes.truncate(others.max(1));
        for change in &changes {
            let i = change.chunk as usize;
            // Whoever this leaves out may be out of the service's ISR from now on, even if the
            // removal is taken back before an answer (§5, read sources).
            let c = &self.chunks[i];
            let out: Vec<NodeId> = c.isr.difference(&change.new_isr).copied().collect();
            #[cfg(test)]
            let out: Vec<NodeId> = out
                .into_iter()
                .filter(|&n| !self.bugs.read_after_asked_removal || c.drop_replica == Some(n))
                .collect();
            for from in out {
                let c = &mut self.chunks[i];
                if c.read_blocked.insert(from, change.expected_ver).is_none() {
                    if from == self.node {
                        c.local_gen += 1;
                    }
                    self.retire_source_reads(i, from);
                }
            }
        }
        // Advance even if this batch is refused or its reply is lost, so retries of early
        // chunks cannot keep eligible later chunks from getting a transaction slot.
        self.next_meta_chunk = (changes.last().expect("nonempty batch").chunk as usize + 1) % count;
        let req = self.next_req;
        self.next_req += 1;
        self.meta_inflight = Some((req, now));
        self.out.push(Output::Meta {
            req,
            body: MetaRequest::ChangeIsr {
                vol: self.vol,
                epoch: self.epoch,
                changes,
            },
        });
    }

    /// The oldest write still in flight on chunk `i`: everything below it has completed.
    fn settled_below(&self, i: usize) -> Version {
        let seq = self
            .writes
            .iter()
            .find(|(_, w)| w.chunk as usize == i)
            .map_or(self.next_seq, |(&s, _)| s);
        Version {
            epoch: self.epoch,
            seq,
        }
    }

    /// Tells the chunk's ISR members that the entries below its oldest write in flight are
    /// settled.
    ///
    /// A chunk with initial copies pending has no entries, and its members' sessions would drop
    /// the request, which would fail them.
    fn settle(&mut self, now: Time, i: usize) {
        if self.pending_blocked(i) {
            return;
        }
        let below = self.settled_below(i);
        let members: Vec<NodeId> = self.chunks[i].isr.iter().copied().collect();
        for n in members {
            if self.lost(i, n) {
                continue;
            }
            self.send(
                now,
                n,
                Request::Settle {
                    chunk: i as ChunkIdx,
                    below,
                },
                ReqKind::Settle {
                    chunk: i as ChunkIdx,
                },
            );
        }
    }

    /// Adopts the metadata service's view of our own epoch: our changes that were applied. The
    /// volume may have grown since this target attached: the chunks added are the next one's.
    fn apply_view(&mut self, now: Time, view: &VolumeMeta) {
        // Another change of ours, sent earlier, was committed in place of the drop that a member
        // quoted: that member is in the ISR for good, and may lack writes acknowledged since.
        // Only a new epoch sorts that out.
        let mut chunks = (0..).zip(self.chunks.iter().zip(&view.chunks));
        let refuted = chunks.find_map(|(chunk, (c, m))| {
            let u = c.unconfirmed.as_ref()?;
            (m.isr_ver >= c.isr_ver && m.replicas.contains(&u.node)).then_some((chunk, u.node))
        });
        if let Some((chunk, node)) = refuted {
            self.events.push(Event::Suspect {
                node,
                chunk,
                reason: "it said that it was dropped and never was: the target ends",
            });
            self.depose();
            return;
        }
        for (i, m) in view.chunks.iter().take(self.chunks.len()).enumerate() {
            self.apply_chunk(now, i, m, false);
        }
        self.after_view(now);
    }

    /// Takes over chunk `i`'s record, unless it is older than what this target knows.
    /// `quoted`: only the member that it drops vouches for it.
    fn apply_chunk(&mut self, now: Time, i: usize, m: &ChunkMeta, quoted: bool) {
        let c = &mut self.chunks[i];
        // Requested moves change no version: any view at least as new as ours tells.
        if m.isr_ver >= c.isr_ver {
            c.moving = m.moving;
        }
        // The view that settles an adopted drop may differ from it: a joiner lost since.
        let settles = m.isr_ver >= c.isr_ver && c.unconfirmed.take().is_some();
        if m.isr_ver <= c.isr_ver && !settles {
            return;
        }
        c.open.clear();
        #[cfg(test)]
        c.closed.clear();
        // Even an equal-version snapshot can predate an emitted conditional removal.
        // A strictly newer chunk version makes every older conditional update final.
        c.read_blocked.retain(|_, expected| m.isr_ver <= *expected);
        let removed: Vec<NodeId> = c.isr.difference(&m.isr).copied().collect();
        let during_io = c.phase != Phase::Fencing;
        // Digest-first reconciliation may shrink the ISR before every member has been
        // compared: an empty inflight set must not mean "already in sync".
        let reconciling = matches!(c.phase, Phase::Reconciling { .. });
        let blocks = self.blocks_per_chunk;
        for r in removed {
            let mut d = ExtentSet::new();
            for w in self.writes.values() {
                if w.chunk as usize == i && !w.acked.contains(&r) {
                    d.insert(w.ext);
                }
            }
            if reconciling {
                d = ExtentSet::of(Extent::new(0, blocks));
            }
            #[cfg(test)]
            if self.bugs.no_dirty_inflight {
                d.clear();
            }
            let c = &mut self.chunks[i];
            c.removing.remove(&r);
            // A move's destination may have no copy (its grant allows it to create an empty
            // one), so nothing recorded about it is trusted: it is copied in full.
            let destination = c.moving.is_some_and(|(_, to)| to == r);
            if during_io && !destination {
                c.dirty.insert(r, std::mem::take(&mut d));
            }
        }
        // Another drop of the same member may be the one committed, with the joiner in it: writes
        // wait for the joiner until a view tells, whether its store is lost or not.
        #[cfg(test)]
        let quoted = quoted && !self.bugs.not_held_ends_join;
        let gone = (self.chunks[i].joining).filter(|&j| !quoted && self.lost(i, j));
        let c = &mut self.chunks[i];
        if let Some(j) = gone.filter(|j| !m.isr.contains(j)) {
            c.joining = None;
            c.dirty.remove(&j);
            self.observer.close(i, j, false);
        }
        let mut joined = None;
        if let Some(j) = c.joining
            && m.isr.contains(&j)
        {
            c.joining = None;
            c.dirty.remove(&j);
            joined = Some(j);
            self.observer.close(i, j, true);
        }
        if c.isr.contains(&self.node) && !m.isr.contains(&self.node) {
            c.local_gen += 1;
        }
        c.isr = m.isr.clone();
        c.isr_ver = m.isr_ver;
        let isr = c.isr.clone();
        c.removing.retain(|n| isr.contains(n));
        // A move's drop may have shrunk the ISR under removals decided against the larger
        // one.
        self.trim_removals(i, None);
        let c = &mut self.chunks[i];
        if m.replicas != c.replicas {
            self.adopt_replicas(now, i, &m.replicas);
        }
        self.trim_samples(i);
        // A joiner whose store was lost since has nothing to settle, and its new store no role.
        if let Some(j) = joined.filter(|&j| !self.lost(i, j)) {
            // The joiner holds what the ISR holds: its older entries are settled too.
            let below = self.settled_below(i);
            self.send(
                now,
                j,
                Request::Settle {
                    chunk: i as ChunkIdx,
                    below,
                },
                ReqKind::Settle {
                    chunk: i as ChunkIdx,
                },
            );
        }
    }

    /// What follows from the chunks taken over from a view.
    fn after_view(&mut self, now: Time) {
        // Nodes that hold none of this volume's chunks any more: their sessions end.
        let gone: Vec<NodeId> = self
            .peers
            .keys()
            .copied()
            .filter(|n| !self.chunks.iter().any(|c| c.replicas.contains(n)))
            .collect();
        for n in gone {
            self.fail_peer(now, n);
            self.peers.remove(&n);
            if let Some(l) = &mut self.latency {
                l.forget(n);
            }
        }
        let seqs: Vec<u64> = self.writes.keys().copied().collect();
        for seq in seqs {
            self.check_write(seq);
        }
        self.summarize_resyncs(now);
    }

    /// A move's step committed: chunk `i`'s replica set is now `replicas`.
    fn adopt_replicas(&mut self, now: Time, i: usize, replicas: &[NodeId]) {
        let c = &mut self.chunks[i];
        let added: Vec<NodeId> = replicas
            .iter()
            .copied()
            .filter(|n| !c.replicas.contains(n))
            .collect();
        let removed: Vec<NodeId> = c
            .replicas
            .iter()
            .copied()
            .filter(|n| !replicas.contains(n))
            .collect();
        #[cfg(test)]
        let forget = !self.bugs.keep_dropped_acks;
        #[cfg(not(test))]
        let forget = true;
        for r in &removed {
            // A write counts as on a replica only while it exists: a node added back is a new
            // replica, which holds the write once it acknowledges it or its resync copies it
            // (S11).
            if forget {
                for w in self.writes.values_mut().filter(|w| w.chunk as usize == i) {
                    w.acked.remove(r);
                    w.sent.remove(r);
                }
            }
            c.dirty.remove(r);
            c.removing.remove(r);
            if c.resync.as_ref().is_some_and(|x| x.member == *r) {
                c.resync = None;
            }
            self.observer.close(i, *r, false);
        }
        c.replicas = replicas.to_vec();
        c.add_replica = None;
        c.drop_replica = None;
        for n in added {
            if let std::collections::btree_map::Entry::Vacant(e) = self.peers.entry(n) {
                e.insert(Peer::default());
                self.open_session(now, n);
            }
        }
    }
}

impl<P: Clone + Debug> Target<P> {
    /// Whether the reply answers a still-pending Hello, for an independent reply checker.
    pub(crate) fn awaits_hello(&self, from: NodeId, epoch: Epoch, session: u64, req: u64) -> bool {
        let s = self.peers.get(&from).and_then(|p| p.session.as_ref());
        !self.deposed
            && epoch == self.epoch
            && s.is_some_and(|s| {
                s.id == session && matches!(s.inflight.get(&req), Some((_, ReqKind::Hello)))
            })
    }

    /// The version and the requested move that the target knows of each chunk it attached with, for
    /// the simulator's checks.
    pub(crate) fn chunk_records(
        &self,
    ) -> impl ExactSizeIterator<Item = (u64, Option<(NodeId, NodeId)>)> {
        self.chunks.iter().map(|c| (c.isr_ver, c.moving))
    }

    /// The rounds being counted, for the simulator's checks.
    pub(crate) fn resync_rounds(&self) -> impl Iterator<Item = &ResyncRound> {
        self.observer.rounds.iter().flatten()
    }

    pub(crate) fn fenced_authority(&self, from: NodeId) -> Option<FencedAuthority> {
        let peer = self.peers.get(&from)?;
        Some(FencedAuthority {
            session_open: peer.session.as_ref().is_some_and(|s| s.open),
            confirmed_until: peer.confirmed_until,
            chunks: self
                .chunks
                .iter()
                .map(|c| FencedChunkAuthority {
                    fenced: c.fenced.clone(),
                    first_fence: c.first_fence,
                    uncertain: c.uncertain.iter().collect(),
                    reconciling: match &c.phase {
                        Phase::Reconciling { pending } => Some(pending.iter().collect()),
                        _ => None,
                    },
                    ready: c.phase == Phase::Ready,
                })
                .collect(),
        })
    }
}

#[cfg(test)]
impl<P: Clone + Debug> Target<P> {
    pub fn fenced_work(&self) -> FencedWork {
        self.fenced_work
    }

    /// The chunk's open proposals, and those closed at its present version, for the forging node.
    pub(crate) fn known_proposals(&self, chunk: ChunkIdx) -> (Vec<Proposal>, Vec<Proposal>) {
        let c = &self.chunks[chunk as usize];
        let open = c.open.iter().map(|o| o.proposal.clone()).collect();
        (open, c.closed.iter().cloned().collect())
    }

    /// Counts what the judgement made of a choice, and asks whether `from` is a usable member,
    /// whatever `bugs` says. A no is counted: a later step of the same event may change the
    /// membership.
    fn check_choice(
        &mut self,
        i: usize,
        exclude: Option<NodeId>,
        asks: Asks,
        from: Option<NodeId>,
    ) {
        if self.latency.is_none() {
            return;
        }
        let bugs = std::mem::take(&mut self.bugs);
        let today = (!self.pending_blocked(i))
            .then(|| self.first_usable(i, |n| Some(n) != exclude))
            .flatten();
        let usable = from.is_none_or(|n| self.is_usable(i, n));
        self.bugs = bugs;
        if asks == Asks::FastRead {
            let moved = today == Some(self.node) && from != today;
            self.stats.fast_refused_slow_local += u64::from(moved);
            // Another source admits no fast read.
            if from != Some(self.node) {
                return;
            }
        } else if asks == Asks::Read && from.is_some() {
            self.stats.redirected_reads += u64::from(from != today);
        }
        self.stats.unusable[asks as usize] += u64::from(!usable);
    }

    /// Read-only scheduling observations for deterministic deferred-membership scenarios.
    pub(crate) fn pending_membership(&self) -> Vec<(ChunkIdx, Option<NodeId>, BTreeSet<NodeId>)> {
        self.chunks
            .iter()
            .enumerate()
            .filter(|(_, c)| c.change_pending())
            .map(|(i, c)| (i as ChunkIdx, c.joining, c.removing.clone()))
            .collect()
    }

    /// Deposes the target, then checks it, as the `pub` methods do.
    pub fn depose_checked(&mut self) {
        self.depose();
        self.check_accounting();
    }

    /// The whole state but the resync observer's, as text, to compare runs.
    pub(crate) fn protocol_state(&mut self) -> String {
        let observer = std::mem::take(&mut self.observer);
        let off = std::mem::take(&mut self.bugs.no_observer);
        let state = format!("{self:?}");
        self.observer = observer;
        self.bugs.no_observer = off;
        state
    }

    /// Checks that each round, and only a round, is being counted (docs/issues/44).
    fn check_observer(&self) {
        if self.deposed {
            let pending = |e| matches!(e, &Event::ResyncSummary(_));
            assert!(
                self.observer.rounds.is_empty()
                    && self.observer.members.is_empty()
                    && !self.events.iter().any(pending),
                "a deposed target still counts resyncs"
            );
            return;
        }
        if self.bugs.no_observer {
            return;
        }
        for (i, (c, o)) in self.chunks.iter().zip(&self.observer.rounds).enumerate() {
            let want = match (&c.resync, c.joining) {
                (Some(r), _) => Some((r.member, Some(r.round))),
                (None, Some(j)) if c.replicas.contains(&j) => Some((j, None)),
                _ => None,
            };
            let got = o
                .as_ref()
                .map(|o| (o.member, o.left.is_none().then_some(o.round)));
            assert_eq!(got, want, "chunk {i}'s round: {}", self.describe());
        }
    }

    /// Checks that the slots, the requests in flight and the locks agree with the work in
    /// flight (docs/issues/11). Run after every `pub` call that changes state.
    pub fn check_accounting(&self) {
        self.check_observer();
        let requests = || {
            self.peers.iter().flat_map(|(&n, p)| {
                p.session
                    .iter()
                    .flat_map(move |s| s.inflight.values().map(move |&(_, k)| (n, k)))
            })
        };
        let copies = requests()
            .filter(|(_, k)| matches!(k, ReqKind::Copy { .. } | ReqKind::Discard { .. }))
            .count();
        let bulk = self.digests.len()
            + self
                .reads
                .values()
                .filter(|r| !matches!(r.purpose, ReadFor::Client { .. }))
                .count()
            + self.writes.values().filter(|w| w.client.is_none()).count()
            + copies;
        assert_eq!(self.bulk, bulk, "bulk slots: {}", self.describe());
        for (&id, d) in &self.digests {
            for n in d.need.iter().filter(|n| !d.got.contains_key(n)) {
                assert!(
                    requests()
                        .any(|(m, k)| m == *n && matches!(k, ReqKind::Digest { id: x } if x == id)),
                    "digest {id} awaits node {n}, with no request in flight: {}",
                    self.describe()
                );
            }
        }
        for &id in self.reads.keys() {
            assert!(
                requests().any(|(_, k)| matches!(k, ReqKind::Read { id: x } if x == id)),
                "read {id} with no request in flight: {}",
                self.describe()
            );
        }
        for (i, c) in self.chunks.iter().enumerate() {
            let mut locks = ExtentSet::new();
            for r in self.reads.values() {
                if r.locked && r.chunk as usize == i {
                    locks.insert(r.ext);
                }
            }
            for w in self.writes.values() {
                if w.chunk as usize == i {
                    locks.insert(w.ext);
                }
            }
            for &(fc, ext, _) in &self.fast_reads {
                if fc as usize == i {
                    locks.insert(ext);
                }
            }
            assert_eq!(c.locks, locks, "chunk {i}'s locks: {}", self.describe());
            assert!(c.open.len() <= MAX_OPEN_PROPOSALS, "chunk {i}'s proposals");
            for (k, o) in c.open.iter().enumerate() {
                let (p, record) = (&o.proposal, &o.proposal.record);
                assert!(
                    record.epoch == self.epoch
                        && record.isr_ver == c.isr_ver + 1
                        && c.open[..k].iter().all(|other| other.proposal != *p),
                    "chunk {i}'s open proposals: {:?}",
                    c.open
                );
            }
        }
        if self.deposed {
            assert!(
                self.queue.is_empty()
                    && self.reads.is_empty()
                    && self.writes.is_empty()
                    && self.digests.is_empty()
                    && self.avoid.is_empty()
                    && self.peers.is_empty()
                    && self.newly_fenced.is_empty()
                    && self.fast_reads.is_empty()
                    && self.bulk == 0,
                "a deposed target holds work: {}",
                self.describe()
            );
        }
    }
}

/// Blocks of `ext` where ISR digest replies disagree (or a reply is the wrong length).
fn digest_mismatch(ext: &Extent, got: &BTreeMap<NodeId, Vec<Option<u32>>>) -> ExtentSet {
    let mut bad = ExtentSet::new();
    let Some(first) = got.values().next() else {
        return bad;
    };
    for i in 0..ext.len as usize {
        let want = first.get(i).copied().unwrap_or(None);
        if got
            .values()
            .any(|v| v.get(i).copied().unwrap_or(None) != want)
        {
            bad.insert(Extent::new(ext.start + i as u32, 1));
        }
    }
    bad
}

#[cfg(test)]
mod tests {
    //! The target against in-memory replicas and metadata, its messages delivered at once
    //! unless a test holds them back: a failed local read (docs/issues/5), and the order of
    //! bulk work (docs/issues/11).
    use super::*;
    use crate::meta::{ChunkMeta, Hold, MetaRequest, Metadata};
    use crate::msg::Request;
    use crate::replica::Replica;
    use crate::sim::Rng;
    use crate::types::Value;

    const VOL: VolumeId = 1;
    const MS: Time = 1_000;
    const SEC: Time = 1_000 * MS;
    const TARGET: NodeId = 1;
    /// Blocks per chunk.
    const BLOCKS: Block = 4;

    type Pred = fn(&ToReplica<Vec<Value>>) -> bool;
    /// A request to a node, and its reply, held back from the target.
    type Held = (NodeId, ToReplica<Vec<Value>>, FromReplica<Vec<Value>>);
    type HelloRequests = BTreeMap<NodeId, ToReplica<Vec<Value>>>;

    #[test]
    fn overflowing_takeover_timing_deposes_without_protocol_work() {
        let (healthy, _) = opening_target(&[&[TARGET]], BLOCKS);
        for drift_ppm in [0, u64::MAX] {
            let timing = Timing {
                lease: u64::MAX,
                drift_ppm,
                ..Timing::default()
            };
            let view = VolumeMeta {
                epoch: 3,
                target: Some(TARGET),
                hold: Hold::Unmarked,
                min_isr: 1,
                blocks_per_chunk: BLOCKS,
                chunks: vec![ChunkMeta {
                    replicas: vec![TARGET],
                    isr: [TARGET].into(),
                    isr_ver: 0,
                    moving: None,
                }],
            };
            let mut target = Target::<Vec<Value>>::new(TARGET, VOL, &view, timing, 1, 7);
            assert!(!healthy.is_deposed());
            assert!(target.is_deposed());
            assert!(target.take_output().is_empty());
        }
    }

    fn opening_target(
        placement: &[&[NodeId]],
        blocks: Block,
    ) -> (Target<Vec<Value>>, HelloRequests) {
        let view = VolumeMeta {
            epoch: 3,
            target: Some(TARGET),
            hold: Hold::Unmarked,
            min_isr: 1,
            blocks_per_chunk: blocks,
            chunks: placement
                .iter()
                .map(|nodes| ChunkMeta {
                    replicas: nodes.to_vec(),
                    isr: nodes.iter().copied().collect(),
                    isr_ver: 0,
                    moving: None,
                })
                .collect(),
        };
        let mut target = Target::new(TARGET, VOL, &view, Timing::default(), 1, 7);
        let hellos = target
            .take_output()
            .into_iter()
            .filter_map(|out| match out {
                Output::Send { to, msg } if matches!(msg.body, Request::Hello { .. }) => {
                    Some((to, msg))
                }
                _ => None,
            })
            .collect();
        (target, hellos)
    }

    fn answer_opening(
        target: &mut Target<Vec<Value>>,
        from: NodeId,
        hello: &ToReplica<Vec<Value>>,
        body: Response<Vec<Value>>,
    ) {
        target.on_reply(
            10,
            from,
            &FromReplica {
                vol: hello.vol,
                epoch: hello.epoch,
                session: hello.session,
                req: hello.req,
                body,
            },
        );
    }

    /// A view of a grown volume changes the chunks the target attached with, and adds none
    /// (docs/issues/70). Its new nodes get no session.
    #[test]
    fn a_grown_view_changes_the_attached_chunks_only() {
        let mut b = Bench::new(&[1, 2], 1);
        assert!(b.meta.grow(VOL, vec![vec![1, 9], vec![2, 9]]));
        b.replicas
            .insert(3, Replica::with_chunk_size_and_budget(BLOCKS, 8));
        b.request_move(2, 3);
        b.until("moved", |b| b.t.chunks[0].replicas == [1, 3]);
        b.until("settled", |b| b.t.is_settled());
        assert_eq!(b.isr(), [1, 3].into());
        assert_eq!(b.t.chunks.len(), 1);
        assert!(!b.t.peers.contains_key(&9));
        assert_eq!(b.meta.volume(VOL).unwrap().chunks.len(), 3);
        assert!(!b.t.is_deposed());
        // The next target serves them all.
        b.replicas.insert(9, Replica::with_chunk_size(BLOCKS));
        for (node, chunk) in [(1, 1), (9, 1), (2, 2), (9, 2)] {
            let r = b.replicas.get_mut(&node).unwrap();
            r.create_chunk(VOL, chunk, BLOCKS).unwrap();
        }
        b.restart(1);
        b.until("settled", |b| b.t.is_settled());
        let write = b.write_at(2, 0, 5);
        assert_eq!(b.done.get(&write), Some(&OpResult::Written));
    }

    #[test]
    fn hello_answered_ok_grants_nothing() {
        for body in [
            Response::Ok,
            Response::Data(vec![9]),
            Response::Digests(vec![Some(9)]),
            Response::Mapped(vec![Extent::new(0, 1)]),
        ] {
            let (mut target, hellos) = opening_target(&[&[1, 2], &[1, 2]], BLOCKS);
            let before = target.fenced_authority(1).unwrap();
            answer_opening(&mut target, 1, &hellos[&1], body);
            assert_eq!(target.fenced_authority(1), Some(before));
            assert!(!target.is_deposed());
            assert_eq!(
                target.take_events(),
                vec![Event::SessionFailed {
                    node: 1,
                    reason: "an invalid Fenced reply"
                }]
            );
        }
    }

    #[test]
    fn malformed_fenced_rows_grant_no_session_lease_or_chunk_authority() {
        let rows = [
            ("duplicate", vec![(0, vec![]), (0, vec![]), (1, vec![])]),
            ("decreasing", vec![(1, vec![]), (0, vec![])]),
            ("out of range", vec![(0, vec![]), (1, vec![]), (2, vec![])]),
            (
                "maximum chunk id",
                vec![(0, vec![]), (1, vec![]), (u32::MAX, vec![])],
            ),
            (
                "zero extent",
                vec![(0, vec![Extent { start: 0, len: 0 }]), (1, vec![])],
            ),
            (
                "wrapping extent",
                vec![
                    (
                        0,
                        vec![Extent {
                            start: u32::MAX,
                            len: 2,
                        }],
                    ),
                    (1, vec![]),
                ],
            ),
            (
                "beyond geometry",
                vec![(0, vec![Extent::new(BLOCKS - 1, 2)]), (1, vec![])],
            ),
            (
                "decreasing extents",
                vec![(0, vec![Extent::new(2, 1), Extent::new(0, 1)]), (1, vec![])],
            ),
            (
                "overlapping extents",
                vec![(0, vec![Extent::new(0, 2), Extent::new(1, 1)]), (1, vec![])],
            ),
        ];
        for (case, uncertain) in rows {
            let (mut target, hellos) = opening_target(&[&[1, 2], &[1, 2]], BLOCKS);
            let before = target.fenced_authority(1).unwrap();
            answer_opening(&mut target, 1, &hellos[&1], Response::Fenced { uncertain });
            assert_eq!(target.fenced_authority(1), Some(before), "{case}");
            assert!(!target.is_deposed(), "{case}");
            assert_eq!(
                target.take_events(),
                vec![Event::SessionFailed {
                    node: 1,
                    reason: "an invalid Fenced reply"
                }],
                "{case}"
            );
        }
    }

    #[test]
    fn invalid_extra_held_rows_are_checked_before_assigned_rows_grant_authority() {
        let (mut target, hellos) = opening_target(&[&[1, 2], &[1, 2], &[2]], BLOCKS);
        let before = target.fenced_authority(1).unwrap();
        answer_opening(
            &mut target,
            1,
            &hellos[&1],
            Response::Fenced {
                uncertain: vec![(0, vec![]), (1, vec![]), (2, vec![Extent::new(BLOCKS, 1)])],
            },
        );
        assert_eq!(target.fenced_authority(1), Some(before));
    }

    #[test]
    fn stale_reply_to_hello_still_deposes_the_target() {
        let (mut target, hellos) = opening_target(&[&[1, 2]], BLOCKS);
        answer_opening(&mut target, 1, &hellos[&1], Response::Stale { fenced: 4 });
        assert!(target.is_deposed());
        assert!(target.fenced_authority(1).is_none());
    }

    #[test]
    fn valid_extra_held_rows_are_accepted_and_ignored_when_unplaced() {
        let (mut target, hellos) = opening_target(&[&[1, 2], &[1, 2], &[2]], BLOCKS);
        answer_opening(
            &mut target,
            1,
            &hellos[&1],
            Response::Fenced {
                uncertain: vec![
                    (0, vec![Extent::new(0, 1)]),
                    (1, vec![]),
                    (2, vec![Extent::new(0, BLOCKS)]),
                ],
            },
        );
        let authority = target.fenced_authority(1).unwrap();
        assert!(authority.session_open && authority.confirmed_until > 0);
        assert_eq!(authority.chunks[0].fenced, [1].into());
        assert_eq!(authority.chunks[0].uncertain, vec![Extent::new(0, 1)]);
        assert_eq!(authority.chunks[1].fenced, [1].into());
        assert!(authority.chunks[2].fenced.is_empty());
        assert!(authority.chunks[2].uncertain.is_empty());
        assert!(authority.chunks[2].first_fence.is_none());
    }

    /// The node deleted its copy of a chunk that the Hello named: the session opens, and that
    /// chunk gets nothing from it (docs/issues/13, S9).
    #[test]
    fn a_chunk_without_a_row_is_given_nothing() {
        let (mut target, hellos) = opening_target(&[&[1, 2], &[1, 2], &[1, 2]], BLOCKS);
        let hello = &hellos[&1];
        assert!(target.awaits_hello(1, hello.epoch, hello.session, hello.req));
        let rows = vec![(0, vec![]), (2, vec![Extent::new(0, 1)])];
        answer_opening(&mut target, 1, hello, Response::Fenced { uncertain: rows });
        assert!(!target.awaits_hello(1, hello.epoch, hello.session, hello.req));
        let after = target.fenced_authority(1).unwrap();
        assert!(after.session_open && after.confirmed_until > 0);
        for (i, held) in [true, false, true].into_iter().enumerate() {
            let c = &after.chunks[i];
            assert_eq!(c.fenced.contains(&1), held, "chunk {i}");
            assert_eq!(c.first_fence.is_some(), held, "chunk {i}");
        }
        assert_eq!(after.chunks[2].uncertain, vec![Extent::new(0, 1)]);
        let events = target.take_events();
        assert!(
            matches!(
                events[..],
                [Event::Suspect {
                    node: 1,
                    chunk: 1,
                    ..
                }]
            ),
            "{events:?}"
        );
    }

    #[test]
    fn fenced_count_boundaries_and_whole_gib_extents_validate_without_io_size_limits() {
        let budget = UNCERTAINTY_BUDGET as usize;
        let rows: Vec<_> = (0..=UNCERTAINTY_BUDGET)
            .map(|chunk| (chunk, vec![]))
            .collect();
        let mut work = FencedWork::default();
        assert!(!Target::<Vec<Value>>::valid_fenced(
            &rows,
            budget + 1,
            1,
            &mut work
        ));
        assert_eq!(work.rows, 0, "row count is checked before iteration");
        let too_many = vec![(
            0,
            (0..=UNCERTAINTY_BUDGET)
                .map(|i| Extent::new(i * 2, 1))
                .collect(),
        )];
        let mut work = FencedWork::default();
        assert!(!Target::<Vec<Value>>::valid_fenced(
            &too_many, 1, 262_144, &mut work
        ));
        assert_eq!(
            work.extents, 0,
            "aggregate count is checked before extent iteration"
        );
        let (mut target, hellos) = opening_target(&[&[1, 2]], 262_144);
        answer_opening(
            &mut target,
            1,
            &hellos[&1],
            Response::Fenced {
                uncertain: vec![(0, vec![Extent::new(0, 262_144)])],
            },
        );
        assert!(target.fenced_authority(1).unwrap().session_open);
        assert_eq!(
            target.chunks[0].uncertain.iter().collect::<Vec<_>>(),
            vec![Extent::new(0, 262_144)]
        );
    }

    #[test]
    fn maximum_fenced_set_has_linear_scans_and_bounded_union_calls() {
        let members = [2, 3, 4, 5, 1]; // Put the replying member last for worst-case membership scans.
        let placement: Vec<&[NodeId]> = vec![members.as_slice(); UNCERTAINTY_BUDGET as usize];
        let (mut target, hellos) = opening_target(&placement, 1);
        let uncertain: Vec<_> = (0..UNCERTAINTY_BUDGET)
            .map(|chunk| (chunk, vec![Extent::new(0, 1)]))
            .collect();
        answer_opening(&mut target, 1, &hellos[&1], Response::Fenced { uncertain });
        let n = u64::from(UNCERTAINTY_BUDGET);
        assert_eq!(
            target.fenced_work(),
            FencedWork {
                rows: n,
                extents: n,
                merged_rows: n,
                chunks: n,
                replica_checks: 5 * n,
                union_extents: n
            }
        );
        assert!(
            target
                .chunks
                .iter()
                .all(|c| c.fenced.contains(&1) && c.uncertain == ExtentSet::of(Extent::new(0, 1)))
        );
    }

    #[test]
    fn sorted_fenced_merge_preserves_precise_and_whole_chunk_unions() {
        let (mut target, _) = opening_target(&[&[1, 2], &[1, 2], &[1, 2]], BLOCKS);
        let first = vec![
            (0, vec![Extent::new(0, 1), Extent::new(1, 1)]),
            (1, vec![Extent::new(0, BLOCKS)]),
            (2, vec![]),
        ];
        let second = vec![
            (0, vec![Extent::new(1, 2)]),
            (1, vec![]),
            (2, vec![Extent::new(3, 1)]),
        ];
        for (node, rows) in [(1, &first), (2, &second)] {
            let mut work = FencedWork::default();
            assert!(Target::<Vec<Value>>::valid_fenced(
                rows, 3, BLOCKS, &mut work
            ));
            target.on_fenced(10, node, rows);
        }
        assert_eq!(
            target.chunks[0].uncertain.iter().collect::<Vec<_>>(),
            vec![Extent::new(0, 3)]
        );
        assert_eq!(
            target.chunks[1].uncertain.iter().collect::<Vec<_>>(),
            vec![Extent::new(0, BLOCKS)]
        );
        assert_eq!(
            target.chunks[2].uncertain.iter().collect::<Vec<_>>(),
            vec![Extent::new(3, 1)]
        );
        assert_eq!(target.fenced_work().union_extents, 5);
    }

    #[test]
    fn reconnect_reports_retain_only_the_active_geometry_union() {
        let blocks = 262_144;
        let (mut target, hellos) = opening_target(&[&[1, 2]], blocks);
        let precise = UNCERTAINTY_BUDGET - 1;
        let first: Vec<_> = (0..precise).map(|i| Extent::new(i * 2, 1)).collect();
        let second: Vec<_> = (0..precise)
            .map(|i| Extent::new(2 * UNCERTAINTY_BUDGET + i * 2, 1))
            .collect();
        let reports = [first, second.clone(), second, vec![Extent::new(0, blocks)]];
        let expected_runs = [
            precise as usize,
            2 * precise as usize,
            2 * precise as usize,
            1,
        ];
        for (round, (extents, expected)) in reports.into_iter().zip(expected_runs).enumerate() {
            let now = 10 + 3 * round as Time;
            let hello = if round == 0 {
                hellos[&1].clone()
            } else {
                target.fail_peer(now, 1);
                target.open_session(now + 1, 1);
                target
                    .take_output()
                    .into_iter()
                    .find_map(|out| match out {
                        Output::Send { to: 1, msg } if is_hello(&msg) => Some(msg),
                        _ => None,
                    })
                    .unwrap()
            };
            let rows = vec![(0, extents)];
            let mut checked = FencedWork::default();
            assert!(Target::<Vec<Value>>::valid_fenced(
                &rows,
                1,
                blocks,
                &mut checked
            ));
            target.on_reply(
                now + 2,
                1,
                &FromReplica {
                    vol: hello.vol,
                    epoch: hello.epoch,
                    session: hello.session,
                    req: hello.req,
                    body: Response::Fenced { uncertain: rows },
                },
            );
            let retained = target.chunks[0].uncertain.iter().count();
            assert_eq!(retained, expected);
            assert!(retained <= blocks.div_ceil(2) as usize);
            assert_eq!(target.chunks[0].phase, Phase::Fencing);
        }
        // The map contains active block uncertainty, not one entry per received report.
        // It can exceed the producer's B-slot budget; its run bound is the chunk geometry.
        assert_eq!(
            target.chunks[0].uncertain.iter().collect::<Vec<_>>(),
            vec![Extent::new(0, blocks)]
        );
    }

    /// What the target started, read off the requests it sent: the chunk, and the first block
    /// of the extent.
    #[derive(Debug, Clone, Copy, PartialEq, Eq)]
    enum Start {
        /// A reconciliation digest (sent to each ISR member, counted once).
        Dg(ChunkIdx, Block),
        /// A repair, at its read.
        Rp(ChunkIdx, Block),
        /// A resync digest (counted once).
        Rs(ChunkIdx, Block),
        /// A copy, at its read.
        Cp(ChunkIdx, Block),
        /// A discard.
        Ds(ChunkIdx, Block),
        /// A client read, at each send.
        Rd(ChunkIdx, Block),
        /// A client write (sent to each member, counted once).
        Wr(ChunkIdx, Block),
    }
    use Start::*;

    struct Bench {
        now: Time,
        meta: Metadata,
        replicas: BTreeMap<NodeId, Replica>,
        t: Target<Vec<Value>>,
        /// Nodes whose requests are dropped.
        down: BTreeSet<NodeId>,
        /// Requests to each node whose replies are held back.
        hold: BTreeMap<NodeId, Pred>,
        held: Vec<Held>,
        /// Metadata requests are held back, unanswered.
        hold_meta: bool,
        /// Metadata requests that match are held back, to be answered later (`release_meta`).
        hold_meta_if: Option<fn(&MetaRequest) -> bool>,
        held_meta: Vec<(u64, MetaRequest)>,
        /// Where each client read was sent, in order.
        reads_to: Vec<NodeId>,
        done: BTreeMap<u64, OpResult<Vec<Value>>>,
        next_op: u64,
        /// Client operations submitted to the current target.
        submitted: Vec<u64>,
        /// What the current target started, in order.
        log: Vec<Start>,
        /// The client operation of each client read sent, and of each client write at its first
        /// send, in order.
        client_log: Vec<u64>,
        seen_digests: BTreeSet<u64>,
        seen_writes: BTreeSet<u64>,
        /// The settings of the targets `restart` makes.
        max_bulk: usize,
        max_digest: Block,
        max_io: Block,
        today: bool,
        /// The targets `restart` makes queue newly fenced digests as before (S1).
        today_queue_order: bool,
        /// The test deposes the target: the teardown does not drain it.
        deposed_ok: bool,
    }

    fn is_any(_: &ToReplica<Vec<Value>>) -> bool {
        true
    }

    fn is_hello(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Hello { .. })
    }

    fn is_read(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Read { .. })
    }

    fn is_write(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Write { .. })
    }

    fn is_digest(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Digest { .. })
    }

    fn is_digest_or_write(m: &ToReplica<Vec<Value>>) -> bool {
        is_digest(m) || is_write(m)
    }

    fn is_copy(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Copy { .. })
    }

    fn is_discard(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Discard { .. })
    }

    fn is_mapped(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Mapped { .. })
    }

    /// A resync's requests to its joiner.
    fn is_resync(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(
            m.body,
            Request::BeginResync { .. }
                | Request::Digest { .. }
                | Request::Copy { .. }
                | Request::Discard { .. }
        )
    }

    /// A digest or a read of a chunk other than 0.
    fn is_reconcile_off_chunk_0(m: &ToReplica<Vec<Value>>) -> bool {
        matches!(m.body, Request::Digest { chunk, .. } | Request::Read { chunk, .. } if chunk != 0)
    }

    /// A reply of another type than `body`, which answers no request `body` answers.
    fn wrong(body: &Response<Vec<Value>>) -> Response<Vec<Value>> {
        match body {
            Response::Ok => Response::Digests(Vec::new()),
            _ => Response::Ok,
        }
    }

    impl Bench {
        /// A one-chunk volume of 4 blocks on `replicas`, attached on node 1, serving.
        fn new(replicas: &[NodeId], min_isr: usize) -> Self {
            Self::with_chunks(&[replicas], min_isr)
        }

        /// A volume of 4-block chunks, chunk `i` on `placement[i]`, attached on node 1,
        /// serving.
        fn with_chunks(placement: &[&[NodeId]], min_isr: usize) -> Self {
            Self::with_chunks_and_budget(placement, min_isr, UNCERTAINTY_BUDGET)
        }

        fn with_chunks_and_budget(
            placement: &[&[NodeId]],
            min_isr: usize,
            uncertainty_budget: u32,
        ) -> Self {
            let mut meta = Metadata::default();
            let lists = placement.iter().map(|p| p.to_vec()).collect();
            meta.create_volume(VOL, 0, min_isr, BLOCKS, lists);
            let MetaReply::Applied { view, .. } = meta.handle(&MetaRequest::Attach {
                vol: VOL,
                node: TARGET,
            }) else {
                panic!("attach refused");
            };
            let mut replicas: BTreeMap<NodeId, Replica> = BTreeMap::new();
            for (i, nodes) in placement.iter().enumerate() {
                for &n in *nodes {
                    replicas
                        .entry(n)
                        .or_insert_with(|| {
                            Replica::with_chunk_size_and_budget(BLOCKS, uncertainty_budget)
                        })
                        .create_chunk(VOL, i as ChunkIdx, BLOCKS)
                        .unwrap();
                }
            }
            let t = Target::new(TARGET, VOL, &view, Timing::default(), 4, 0);
            let mut b = Self {
                now: 0,
                meta,
                replicas,
                t,
                down: BTreeSet::new(),
                hold: BTreeMap::new(),
                held: Vec::new(),
                hold_meta: false,
                hold_meta_if: None,
                held_meta: Vec::new(),
                reads_to: Vec::new(),
                done: BTreeMap::new(),
                next_op: 1,
                submitted: Vec::new(),
                log: Vec::new(),
                client_log: Vec::new(),
                seen_digests: BTreeSet::new(),
                seen_writes: BTreeSet::new(),
                max_bulk: DEFAULT_MAX_BULK,
                max_digest: MAX_DIGEST_BLOCKS,
                max_io: 4,
                today: false,
                today_queue_order: false,
                deposed_ok: false,
            };
            b.run();
            b.until("serving", |b| b.t.is_settled());
            b
        }

        /// Restarts `node`'s replica, which then reports every block of its chunks as
        /// uncertain, and attaches a new target, at the next epoch, with the bench's settings.
        fn restart(&mut self, node: NodeId) {
            self.replicas.get_mut(&node).expect("replica").restart();
            let MetaReply::Applied { view, .. } = self.meta.handle(&MetaRequest::Attach {
                vol: VOL,
                node: TARGET,
            }) else {
                panic!("attach refused");
            };
            self.t = Target::new(TARGET, VOL, &view, Timing::default(), self.max_io, self.now);
            self.t.set_max_bulk(self.max_bulk);
            self.t.set_max_digest(self.max_digest);
            self.t.bugs.today_pump = self.today;
            self.t.bugs.today_queue_order = self.today_queue_order;
            self.held.clear();
            self.held_meta.clear();
            self.submitted.clear();
            self.log.clear();
            self.client_log.clear();
            self.seen_digests.clear();
            self.seen_writes.clear();
            self.run();
        }

        /// Takes `node` out of the chunk's ISR in the metadata, for the next target
        /// (`restart`): it is then resynced.
        fn out_of_isr(&mut self, chunk: ChunkIdx, node: NodeId) {
            let v = self.meta.volume(VOL).expect("volume").clone();
            let m = &v.chunks[chunk as usize];
            let mut new_isr = m.isr.clone();
            new_isr.remove(&node);
            let reply = self.meta.handle(&MetaRequest::ChangeIsr {
                vol: VOL,
                epoch: v.epoch,
                changes: vec![IsrChange {
                    chunk,
                    expected_ver: m.isr_ver,
                    new_isr,
                    new_replicas: None,
                }],
            });
            assert!(
                matches!(reply, MetaReply::Applied { .. }),
                "ISR change refused"
            );
        }

        /// Sets a block on one replica only, so that digests disagree.
        fn diverge(&mut self, node: NodeId, chunk: ChunkIdx, block: Block, v: Value) {
            self.replicas
                .get_mut(&node)
                .expect("replica")
                .set_block(VOL, chunk, block, v);
        }

        /// Holds back the replies that match `p` from every node.
        fn hold_all(&mut self, p: Pred) {
            for &n in self.replicas.keys() {
                self.hold.insert(n, p);
            }
        }

        /// Delivers everything the target sends, and what that causes, until it is quiet.
        fn run(&mut self) {
            loop {
                let out = self.t.take_output();
                if out.is_empty() {
                    return;
                }
                for o in out {
                    match o {
                        Output::Send { to, msg } => self.send(to, msg),
                        Output::Meta { req, body }
                            if self.hold_meta_if.is_some_and(|p| p(&body)) =>
                        {
                            self.held_meta.push((req, body));
                        }
                        Output::Meta { req, body } if !self.hold_meta => {
                            let reply = self.meta.handle(&body);
                            self.t.on_meta(self.now, req, &reply);
                        }
                        Output::Meta { .. } => {}
                        Output::Done { op, result } => {
                            assert!(self.done.insert(op, result).is_none(), "op {op} done twice");
                        }
                    }
                }
            }
        }

        fn send(&mut self, to: NodeId, msg: ToReplica<Vec<Value>>) {
            if is_read(&msg) && self.t.client_read_of(to, msg.req).is_some() {
                self.reads_to.push(to);
            }
            self.record(to, &msg);
            if self.down.contains(&to) {
                return;
            }
            let Some(reply) = self.replicas.get_mut(&to).expect("replica").handle(&msg) else {
                return;
            };
            if self.hold.get(&to).is_some_and(|p| p(&msg)) {
                self.held.push((to, msg, reply));
            } else {
                self.t.on_reply(self.now, to, &reply);
            }
        }

        /// Notes what the request starts, if anything, from the target's state as it sends it.
        fn record(&mut self, to: NodeId, msg: &ToReplica<Vec<Value>>) {
            let Some(kind) = self
                .t
                .peers
                .get(&to)
                .and_then(|p| p.session.as_ref())
                .filter(|s| s.id == msg.session)
                .and_then(|s| s.inflight.get(&msg.req))
                .map(|&(_, k)| k)
            else {
                return;
            };
            let start = match (&msg.body, kind) {
                (&Request::Digest { chunk, ext }, ReqKind::Digest { id }) => {
                    if !self.seen_digests.insert(id) {
                        return;
                    }
                    match self.t.digests.get(&id) {
                        Some(d) if d.resync.is_some() => Rs(chunk, ext.start),
                        Some(_) => Dg(chunk, ext.start),
                        None => return,
                    }
                }
                (&Request::Read { chunk, ext }, ReqKind::Read { id }) => {
                    match self.t.reads.get(&id).map(|r| r.purpose) {
                        Some(ReadFor::Client { op }) => {
                            self.client_log.push(op);
                            Rd(chunk, ext.start)
                        }
                        Some(ReadFor::Repair) => Rp(chunk, ext.start),
                        Some(ReadFor::Copy { .. }) => Cp(chunk, ext.start),
                        None => return,
                    }
                }
                (&Request::Write { chunk, ext, .. }, ReqKind::Write { seq, .. }) => {
                    let Some(op) = self.t.writes.get(&seq).and_then(|w| w.client) else {
                        return;
                    };
                    if !self.seen_writes.insert(seq) {
                        return;
                    }
                    self.client_log.push(op);
                    Wr(chunk, ext.start)
                }
                (&Request::Discard { chunk, ext }, _) => Ds(chunk, ext.start),
                _ => return,
            };
            self.log.push(start);
        }

        /// The starts so far must be `want`: the assertion the order tests rest on.
        fn expect_starts(&self, want: &[Start]) {
            assert!(
                self.log == want,
                "out of order: started {:?}, want {want:?}",
                self.log
            );
        }

        fn advance(&mut self, dt: Time) {
            self.now += dt;
            self.t.tick(self.now);
            self.run();
        }

        /// Advances in steps of 10 ms until `f` holds, for at most 30 s.
        fn until(&mut self, what: &str, f: impl Fn(&Self) -> bool) {
            for _ in 0..3000 {
                if f(self) {
                    return;
                }
                self.advance(10 * MS);
            }
            panic!("not {what} after 30 s: {}", self.t.describe());
        }

        fn submit(&mut self, op: Op<Vec<Value>>) -> u64 {
            let id = self.next_op;
            self.next_op += 1;
            self.submitted.push(id);
            self.t.submit(self.now, id, op);
            self.run();
            id
        }

        fn write(&mut self, block: Block, v: Value) {
            let op = self.write_at(0, block, v);
            assert_eq!(self.done.get(&op), Some(&OpResult::Written));
        }

        fn read(&mut self, block: Block) -> u64 {
            self.read_at(0, block)
        }

        fn read_at(&mut self, chunk: ChunkIdx, block: Block) -> u64 {
            self.submit(Op::Read {
                chunk,
                ext: Extent::new(block, 1),
            })
        }

        fn write_at(&mut self, chunk: ChunkIdx, block: Block, v: Value) -> u64 {
            self.submit(Op::Write {
                chunk,
                ext: Extent::new(block, 1),
                data: vec![v],
            })
        }

        /// Delivers the held reply `i`.
        fn deliver(&mut self, i: usize) {
            let (to, _, reply) = self.held.remove(i);
            self.t.on_reply(self.now, to, &reply);
            self.run();
        }

        /// The first reply held from `node`, whose request matches `f`.
        fn held_from(&self, node: NodeId, f: Pred) -> usize {
            self.held
                .iter()
                .position(|(n, m, _)| *n == node && f(m))
                .unwrap_or_else(|| panic!("no reply held from node {node}"))
        }

        /// Delivers the first reply held from `node`.
        fn deliver_from(&mut self, node: NodeId) {
            let i = self.held_from(node, is_any);
            self.deliver(i);
        }

        /// Delivers the held reply `i` with a body of another type: a reply that does not
        /// answer its request.
        fn deliver_wrong(&mut self, i: usize) {
            let body = wrong(&self.held[i].2.body);
            self.deliver_as(i, body);
        }

        /// Delivers the held reply `i` with another body.
        fn deliver_as(&mut self, i: usize, body: Response<Vec<Value>>) {
            let (to, _, mut reply) = self.held.remove(i);
            reply.body = body;
            self.t.on_reply(self.now, to, &reply);
            self.run();
        }

        /// Reports the held reply `i` as a failed read.
        fn fail_held(&mut self, i: usize) {
            let (to, msg, _) = self.held.remove(i);
            self.t
                .on_read_failed(self.now, to, msg.epoch, msg.session, msg.req);
            self.run();
        }

        fn isr(&self) -> BTreeSet<NodeId> {
            self.t.chunks[0].isr.clone()
        }

        /// Answers the metadata requests held back, in order.
        fn release_meta(&mut self) {
            for (req, body) in std::mem::take(&mut self.held_meta) {
                let reply = self.meta.handle(&body);
                self.t.on_meta(self.now, req, &reply);
                self.run();
            }
        }

        fn request_move(&mut self, from: NodeId, to: NodeId) {
            let reply = self.meta.handle(&MetaRequest::MoveReplica {
                vol: VOL,
                chunk: 0,
                from,
                to,
            });
            assert!(matches!(reply, MetaReply::Applied { .. }), "move refused");
        }

        /// Resync items in flight: resync digests, copies and discards.
        fn resync_in_flight(&self) -> usize {
            let t = &self.t;
            let copies = t
                .peers
                .values()
                .filter_map(|p| p.session.as_ref())
                .flat_map(|s| s.inflight.values())
                .filter(|(_, k)| matches!(k, ReqKind::Copy { .. } | ReqKind::Discard { .. }))
                .count();
            t.digests.values().filter(|d| d.resync.is_some()).count()
                + t.reads
                    .values()
                    .filter(|r| matches!(r.purpose, ReadFor::Copy { .. }))
                    .count()
                + copies
        }

        fn serves(&self, chunk: ChunkIdx) -> bool {
            self.t.chunks[chunk as usize].phase == Phase::Ready
        }

        /// Lets everything through, then ticks until the target is settled: every chunk
        /// serves, every replica is in its ISR, and every operation is done.
        fn drain(&mut self) {
            self.down.clear();
            self.hold.clear();
            self.hold_meta = false;
            self.hold_meta_if = None;
            while !self.held.is_empty() {
                self.deliver(0);
            }
            self.release_meta();
            for _ in 0..6000 {
                if self.t.is_settled() {
                    break;
                }
                self.advance(10 * MS);
            }
            assert!(
                self.t.is_settled(),
                "not settled after 60 s of draining: {}",
                self.t.describe()
            );
            for op in &self.submitted {
                assert!(self.done.contains_key(op), "op {op} never done");
            }
        }
    }

    impl Drop for Bench {
        fn drop(&mut self) {
            if !std::thread::panicking() && !self.deposed_ok {
                self.drain();
            }
        }
    }

    #[test]
    fn target_repair_writes_without_prune_are_cleared_only_by_its_completed_settle() {
        let mut b = Bench::with_chunks_and_budget(&[&[1, 2]], 2, 4);
        for node in [1, 2] {
            let session = b.t.peers[&node].session.as_ref().unwrap().id;
            for seq in 0..4 {
                // An old target's unacknowledged attempts make a real coarse cover.
                let reply = b.replicas.get_mut(&node).unwrap().handle(&ToReplica {
                    vol: VOL,
                    epoch: b.t.epoch,
                    session,
                    req: 1000 + seq,
                    body: Request::Write {
                        chunk: 0,
                        ext: Extent::new(seq as Block, 1),
                        data: vec![0],
                        version: Version {
                            epoch: b.t.epoch,
                            seq: 100 + seq,
                        },
                        prune: None,
                    },
                });
                assert!(matches!(
                    reply,
                    Some(FromReplica {
                        body: Response::Ok,
                        ..
                    })
                ));
            }
            assert_eq!(b.replicas[&node].core.uncertainty_stats(VOL).records, 0);
            assert_eq!(
                b.replicas[&node].core.report(VOL),
                vec![(0, vec![Extent::new(0, BLOCKS)])]
            );
        }
        for block in 0..BLOCKS {
            b.diverge(1, 0, block, 7 + u64::from(block));
        }
        b.max_io = 1;
        b.hold_all(is_write);
        b.restart(2); // Node 1 retains coarse cover; node 2 additionally has restart evidence.
        assert_eq!(b.held.len(), 8, "four real repair writes to each member");
        let largest = b
            .held
            .iter()
            .map(|(_, msg, _)| match msg.body {
                Request::Write {
                    version,
                    prune: None,
                    ..
                } => version,
                ref body => panic!("repair must not carry a prune bound: {body:?}"),
            })
            .max()
            .unwrap();
        for node in [1, 2] {
            assert_eq!(b.replicas[&node].core.uncertainty_stats(VOL).records, 0);
            assert_eq!(
                b.replicas[&node].core.report(VOL),
                vec![(0, vec![Extent::new(0, BLOCKS)])]
            );
        }
        // Deliver durable repair acknowledgements but intercept the Target's actual Settle
        // requests before either replica receives them.
        for (node, _, reply) in std::mem::take(&mut b.held) {
            b.t.on_reply(b.now, node, &reply);
        }
        let mut settles = BTreeMap::new();
        loop {
            let out = b.t.take_output();
            if out.is_empty() {
                break;
            }
            for output in out {
                match output {
                    Output::Send { to, msg } if matches!(msg.body, Request::Settle { .. }) => {
                        assert!(settles.insert(to, msg).is_none());
                    }
                    Output::Send { to, msg } => b.send(to, msg),
                    Output::Meta { req, body } => b.t.on_meta(b.now, req, &b.meta.handle(&body)),
                    Output::Done { op, result } => {
                        assert!(b.done.insert(op, result).is_none());
                    }
                }
            }
        }
        assert_eq!(settles.len(), 2);
        for (&node, msg) in &settles {
            assert!(matches!(msg.body, Request::Settle { chunk: 0, below } if below > largest));
            assert_eq!(
                b.replicas[&node].core.report(VOL),
                vec![(0, vec![Extent::new(0, BLOCKS)])]
            );
            for block in 0..BLOCKS {
                assert_eq!(
                    b.replicas[&node].block(VOL, 0, block),
                    Some(7 + u64::from(block))
                );
            }
        }
        b.send(1, settles.remove(&1).unwrap());
        assert_eq!(b.replicas[&1].core.report(VOL), vec![(0, vec![])]);
        assert_eq!(
            b.replicas[&2].core.report(VOL),
            vec![(0, vec![Extent::new(0, BLOCKS)])]
        );
        b.send(2, settles.remove(&2).unwrap());
        b.run();
        assert_eq!(b.replicas[&2].core.report(VOL), vec![(0, vec![])]);
        assert!(b.t.is_settled());
    }

    /// A metadata request that drops node 2's replica.
    fn drops_node_2(m: &MetaRequest) -> bool {
        matches!(m, MetaRequest::ChangeIsr { changes, .. }
            if changes.iter().any(|c| c.new_replicas.as_ref().is_some_and(|r| !r.contains(&2))))
    }

    fn source_removal_bench() -> Bench {
        let mut b = Bench::new(&[1, 2], 2);
        b.write(0, 42);
        b.replicas.insert(3, Replica::with_chunk_size(BLOCKS));
        b.hold_meta_if = Some(|m| {
            matches!(m, MetaRequest::ChangeIsr { changes, .. }
                if changes.iter().any(|c| c.new_replicas.as_ref().is_some_and(|r| !r.contains(&1))))
        });
        b
    }

    fn propose_source_removal(b: &mut Bench) -> u64 {
        b.request_move(1, 3);
        b.until("source removal emitted", |b| !b.held_meta.is_empty());
        let (_, MetaRequest::ChangeIsr { changes, .. }) = &b.held_meta[0] else {
            panic!("expected source removal");
        };
        assert_eq!(changes.len(), 1);
        assert!(!changes[0].new_replicas.as_ref().unwrap().contains(&1));
        changes[0].expected_ver
    }

    fn cancel_source_removal(b: &mut Bench, expected: u64) {
        // Move intent is refreshed even at the same chunk version. Losing that mutable
        // intent cannot prove that the already emitted conditional removal did not commit.
        b.hold_meta_if = Some(holds_isr_change);
        b.t.next_refresh = Time::MAX;
        let mut view = b.meta.volume(VOL).unwrap().clone();
        view.chunks[0].moving = None;
        b.t.apply_view(b.now, &view);
        b.run();
        b.advance(b.t.timing.meta_timeout);
        assert_eq!(b.t.chunks[0].isr_ver, expected);
        assert_eq!(b.t.chunks[0].drop_replica, None);
        assert!(!b.t.chunks[0].removing.contains(&1));
    }

    fn advance_source_version(b: &mut Bench, expected: u64) {
        let v = b.meta.volume(VOL).unwrap();
        let reply = b.meta.handle(&MetaRequest::ChangeIsr {
            vol: VOL,
            epoch: v.epoch,
            changes: vec![IsrChange {
                chunk: 0,
                expected_ver: expected,
                new_isr: v.chunks[0].isr.clone(),
                new_replicas: None,
            }],
        });
        let MetaReply::Applied { view, .. } = reply else {
            panic!("competing authoritative update refused");
        };
        b.t.apply_view(b.now, &view);
        assert_eq!(b.t.chunks[0].isr_ver, expected + 1);
        assert_eq!(b.t.source(0, None), Some(1));
    }

    #[test]
    fn a_canceled_move_removal_keeps_its_source_retired_until_a_newer_version() {
        let mut b = source_removal_bench();
        let expected = propose_source_removal(&mut b);
        cancel_source_removal(&mut b, expected);
        let mut view = b.meta.volume(VOL).unwrap().clone();
        for version in [expected - 1, expected, expected] {
            view.chunks[0].isr_ver = version;
            b.t.apply_view(b.now, &view);
            assert_eq!(b.t.source(0, None), Some(2), "version {version}");
            assert!(b.t.try_fast_read(b.now, 0, Extent::new(0, 1)).is_none());
        }
        let op = b.read(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to.last(), Some(&2));
        advance_source_version(&mut b, expected);
        let op = b.read(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to.last(), Some(&1));
    }

    #[test]
    fn the_read_from_removing_control_exposes_a_canceled_move_source_read() {
        let mut b = source_removal_bench();
        let expected = propose_source_removal(&mut b);
        cancel_source_removal(&mut b, expected);
        // Metadata may already have committed the unanswered removal, and a delayed Hello
        // can recreate the source empty. Stable retirement is the remaining read guard.
        b.replicas.get_mut(&1).unwrap().remove_chunk(VOL, 0);
        b.replicas
            .get_mut(&1)
            .unwrap()
            .create_chunk(VOL, 0, BLOCKS)
            .unwrap();
        let clean = b.read(0);
        assert_eq!(b.done.get(&clean), Some(&OpResult::Read(vec![42])));
        b.t.bugs.read_from_removing = true;
        let bad = b.read(0);
        assert_eq!(b.done.get(&bad), Some(&OpResult::Read(vec![0])));
        assert_eq!(b.reads_to, [2, 1]);
        b.t.bugs.read_from_removing = false;
    }

    #[test]
    fn a_retired_sources_delayed_read_cannot_revive_when_its_version_resolves() {
        let mut b = source_removal_bench();
        b.hold_all(|m| matches!(m.body, Request::Read { ext, .. } if ext.start == 3));
        let op = b.read(3);
        let old = b.held[b.held_from(1, is_read)].1.req;
        assert_eq!(b.t.client_read_of(1, old), Some(op));
        let expected = propose_source_removal(&mut b);
        assert_eq!(b.t.client_read_of(1, old), None);
        assert_eq!(b.reads_to, [1, 2]);
        cancel_source_removal(&mut b, expected);
        advance_source_version(&mut b, expected);
        b.deliver_from(1);
        assert_eq!(b.done.get(&op), None, "retired receipt completed the read");
        b.hold.clear();
        b.deliver_from(2);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
    }

    #[test]
    fn a_retired_sources_fast_ticket_stays_invalid_after_a_newer_version() {
        let mut b = source_removal_bench();
        let old = b.t.try_fast_read(b.now, 0, Extent::new(3, 1)).unwrap();
        let expected = propose_source_removal(&mut b);
        cancel_source_removal(&mut b, expected);
        advance_source_version(&mut b, expected);
        assert!(!b.t.finish_fast_read(b.now, old, true));
        let fresh = b.t.try_fast_read(b.now, 0, Extent::new(3, 1)).unwrap();
        assert!(b.t.finish_fast_read(b.now, fresh, true));
        b.run();
    }

    #[test]
    fn a_failed_local_read_is_answered_by_another_member() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        assert_eq!((b.held.len(), b.done.get(&op)), (1, None));
        b.fail_held(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 2]);
        // The local replica stays a member, on the same session, and nothing is left to avoid.
        assert_eq!(b.isr(), BTreeSet::from([1, 2]));
        assert!(b.t.session_of(TARGET).is_some());
        assert_eq!(b.t.avoid_len(), 0);
        // Only that read avoided it: the next one goes to the local replica again.
        b.hold.clear();
        let next = b.read(0);
        assert_eq!(b.done.get(&next), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 2, 1]);
    }

    #[test]
    fn a_read_sent_elsewhere_may_come_back_to_the_local_replica() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        // Node 2 takes the read again but never answers; its session fails and it is removed.
        b.down.insert(2);
        b.fail_held(0);
        assert_eq!(b.reads_to, [1, 2]);
        assert_eq!(
            b.t.avoid_len(),
            0,
            "sent elsewhere, the read avoids nothing"
        );
        b.hold.clear();
        b.until("read done", |b| b.done.contains_key(&op));
        // Not unreadable: the local replica, still a member, serves it.
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 2, 1]);
    }

    #[test]
    fn a_failed_read_goes_again_before_later_overlapping_reads() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let first = b.read(0);
        // Waits for the first read's lock.
        let second = b.read(0);
        assert_eq!(b.reads_to, [1]);
        b.hold.clear();
        b.fail_held(0);
        assert_eq!(b.reads_to, [1, 2, 1]);
        assert_eq!(b.done.get(&first), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.done.get(&second), Some(&OpResult::Read(vec![42])));
    }

    #[test]
    fn a_read_that_failed_twice_on_the_only_member_is_unreadable() {
        let mut b = Bench::new(&[1], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        b.fail_held(0);
        // Tried once more on the only member.
        assert_eq!(
            (b.reads_to.as_slice(), b.held.len()),
            ([1, 1].as_slice(), 1)
        );
        assert_eq!(b.done.get(&op), None);
        b.fail_held(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Unreadable));
        assert_eq!(b.reads_to, [1, 1]);
        assert_eq!(b.isr(), BTreeSet::from([1]));
        assert_eq!(b.t.avoid_len(), 0);
    }

    #[test]
    fn a_read_that_failed_once_on_the_only_member_is_served_there() {
        let mut b = Bench::new(&[1], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        b.hold.clear();
        b.fail_held(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 1]);
        assert_eq!(b.t.avoid_len(), 0);
    }

    #[test]
    fn a_member_being_removed_does_not_count() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        // Node 2 stops answering; its removal is proposed but never committed.
        b.hold_meta = true;
        b.down.insert(2);
        b.until("removing node 2", |b| b.t.chunks[0].removing.contains(&2));
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        assert_eq!(b.held.len(), 1, "the read went to the local replica");
        b.fail_held(0);
        assert_eq!(
            b.held.len(),
            1,
            "tried once more on the local replica, not on node 2"
        );
        b.fail_held(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Unreadable));
        assert_eq!(b.reads_to, [1, 1]);
        assert_eq!(b.t.avoid_len(), 0);
    }

    #[test]
    fn a_waiting_read_goes_back_once_its_other_member_is_being_removed() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        // Node 2 stops answering, and its removal stays proposed.
        b.hold_meta = true;
        b.down.insert(2);
        b.until("node 2's session down", |b| b.t.session_of(2).is_none());
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        b.hold.clear();
        b.fail_held(0);
        // Waits for node 2, until it is being removed: then back to the local replica.
        b.until("read done", |b| b.done.contains_key(&op));
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 1]);
    }

    #[test]
    fn a_failed_read_waits_for_a_member_whose_session_is_down() {
        // With min_isr 2, node 2 stays in the ISR while its session is down.
        let mut b = Bench::new(&[1, 2], 2);
        b.write(0, 42);
        b.down.insert(2);
        b.until("node 2's session down", |b| b.t.session_of(2).is_none());
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        assert_eq!(b.held.len(), 1, "the read went to the local replica");
        b.fail_held(0);
        assert_eq!(b.done.get(&op), None);
        assert_eq!(b.t.avoid_len(), 1);
        b.down.clear();
        b.until("read done", |b| b.done.contains_key(&op));
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.reads_to, [1, 2]);
        assert_eq!(b.isr(), BTreeSet::from([1, 2]));
        assert_eq!(b.t.avoid_len(), 0);
    }

    #[test]
    fn stray_failure_reports_are_ignored() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        let (_, msg, reply) = b.held.pop().expect("held read");
        let (e, s, r) = (msg.epoch, msg.session, msg.req);
        for (epoch, session, req) in [(e + 1, s, r), (e, s + 1, r), (e, s, r + 1000)] {
            b.t.on_read_failed(b.now, TARGET, epoch, session, req);
            b.run();
            assert_eq!(
                b.t.client_read_of(TARGET, r),
                Some(op),
                "{epoch} {session} {req}"
            );
        }
        assert_eq!(b.reads_to, [1]);
        b.t.on_reply(b.now, TARGET, &reply);
        b.run();
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));

        // A report for a request that is not a client read leaves it in flight.
        b.hold.insert(TARGET, is_write);
        let w = b.submit(Op::Write {
            chunk: 0,
            ext: Extent::new(1, 1),
            data: vec![7],
        });
        let (_, msg, reply) = b.held.pop().expect("held write");
        b.t.on_read_failed(b.now, TARGET, msg.epoch, msg.session, msg.req);
        b.run();
        assert_eq!(b.done.get(&w), None);
        b.t.on_reply(b.now, TARGET, &reply);
        b.run();
        assert_eq!(b.done.get(&w), Some(&OpResult::Written));
    }

    /// Leave a write pending on the target but dropped before the source admits it, as the
    /// forged-epoch simulator fault does. The session remains open and the source stays old.
    fn write_dropped_before_resync(previous: Option<Value>) -> (Bench, u64, u64) {
        let mut b = Bench::new(&[1], 1);
        if let Some(value) = previous {
            b.write(0, value);
        }
        b.replicas.insert(2, Replica::with_chunk_size(4));
        let op = b.next_op;
        b.next_op += 1;
        b.submitted.push(op);
        b.t.submit(
            b.now,
            op,
            Op::Write {
                chunk: 0,
                ext: Extent::new(0, 1),
                data: vec![42],
            },
        );
        let mut out = b.t.take_output();
        assert_eq!(out.len(), 1);
        let Output::Send { to: 1, mut msg } = out.pop().unwrap() else {
            panic!("expected the pending write to the source");
        };
        let Request::Write { version, prune, .. } = &mut msg.body else {
            panic!("expected a write");
        };
        let seq = version.seq;
        prune.as_mut().unwrap().epoch += 1;
        assert!(b.replicas.get_mut(&1).unwrap().handle(&msg).is_none());
        assert!(b.t.session_of(1).is_some());
        assert_eq!(b.replicas[&1].block(VOL, 0, 0), Some(previous.unwrap_or(0)));
        assert_eq!(b.done.get(&op), None);
        (b, op, seq)
    }

    #[test]
    fn a_pending_write_is_replayed_before_resync_and_its_receipt_survives_completion() {
        let (mut b, op, seq) = write_dropped_before_resync(Some(41));
        b.hold.insert(2, is_write);
        b.request_move(1, 2);
        b.until("old snapshot copied with replay Ack held", |b| {
            b.t.chunks[0].resync.as_ref().is_some_and(|r| {
                r.member == 2 && r.started && r.todo.is_empty() && r.discard.is_empty()
            })
        });
        assert!(b.log.contains(&Cp(0, 0)), "the old source copy was sent");
        assert_eq!(b.replicas[&1].block(VOL, 0, 0), Some(41));
        assert_eq!(
            b.replicas[&2].block(VOL, 0, 0),
            Some(42),
            "the fresh replay protects the new filter from the old snapshot"
        );
        let r = b.t.chunks[0].resync.as_ref().unwrap();
        assert!(r.live.contains_block(0));
        assert_eq!(r.unacked, [seq].into_iter().collect());
        assert!(b.t.writes.contains_key(&seq));
        assert!(!b.isr().contains(&2));

        // Retry on the ISR after its old snapshot was copied. Client completion removes the
        // WriteOp, but cannot erase the separate receipt owed by the resync destination.
        b.t.retransmit(b.now, 1);
        b.run();
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert!(!b.t.writes.contains_key(&seq));
        let r = b.t.chunks[0].resync.as_ref().unwrap();
        assert_eq!(r.unacked, [seq].into_iter().collect());
        assert!(
            !b.isr().contains(&2),
            "the fresh replay Ack still gates joining"
        );
        b.hold.remove(&2);
        b.deliver_from(2);
        b.until("the fresh destination joins", |b| b.isr().contains(&2));
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(42));
    }

    #[test]
    fn completing_a_write_before_begin_resync_ack_does_not_leave_an_orphan_receipt() {
        for previous in [Some(41), None] {
            let (mut b, op, seq) = write_dropped_before_resync(previous);
            b.hold
                .insert(2, |m| matches!(m.body, Request::BeginResync { .. }));
            b.request_move(1, 2);
            b.until("BeginResync Ack held", |b| {
                b.held
                    .iter()
                    .any(|(n, m, _)| *n == 2 && matches!(m.body, Request::BeginResync { .. }))
            });
            let r = b.t.chunks[0].resync.as_ref().unwrap();
            assert!(!r.started);
            assert!(r.todo.contains_block(0), "pending write omitted by Mapped");
            assert!(!r.discard.contains_block(0));
            b.t.retransmit(b.now, 1);
            b.run();
            assert_eq!(b.done.get(&op), Some(&OpResult::Written));
            assert!(!b.t.writes.contains_key(&seq));
            assert!(b.t.chunks[0].resync.as_ref().unwrap().unacked.is_empty());
            b.hold.remove(&2);
            b.deliver_from(2);
            b.until("completed write copied and destination joined", |b| {
                b.isr().contains(&2)
            });
            assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(42));
            assert!(b.t.chunks[0].resync.is_none());
        }
    }

    #[test]
    fn aborting_before_mapped_preserves_pending_write_extents_for_retry() {
        let (mut b, op, seq) = write_dropped_before_resync(None);
        b.hold.insert(1, is_mapped);
        b.request_move(1, 2);
        b.until("Mapped reply held", |b| {
            b.held.iter().any(|(n, m, _)| *n == 1 && is_mapped(m))
        });
        let r = b.t.chunks[0].resync.as_ref().unwrap();
        let round = r.round;
        assert!(r.force_copy.contains_block(0));
        // A retained clean baseline must not hide what this unfinished round added.
        b.t.chunks[0].dirty.insert(2, ExtentSet::new());
        b.t.abort_resync(0);
        assert!(b.t.chunks[0].dirty[&2].contains_block(0));
        b.t.retransmit(b.now, 1);
        b.run();
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert!(!b.t.writes.contains_key(&seq));
        b.until("a new Mapped round", |b| {
            b.t.chunks[0]
                .resync
                .as_ref()
                .is_some_and(|r| r.round != round)
        });
        assert!(
            b.t.chunks[0]
                .resync
                .as_ref()
                .unwrap()
                .todo
                .contains_block(0)
        );
        b.hold.clear();
        while !b.held.is_empty() {
            b.deliver(0);
        }
        b.until("retry destination joined", |b| b.isr().contains(&2));
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(42));
    }

    /// A write waits on node 1. Node 2 acknowledged it, then lost its store, and a new one takes
    /// its place: it holds the write once it acknowledges it itself.
    #[test]
    fn a_new_store_starts_without_the_lost_ones_acknowledgements() {
        let mut b = Bench::new(&[1, 2, 3], 1);
        b.out_of_isr(0, 2);
        b.until("node 2 back in the ISR", |b| b.isr().contains(&2));
        b.hold.insert(TARGET, is_write);
        let op = b.submit(Op::Write {
            chunk: 0,
            ext: Extent::new(0, 1),
            data: vec![42],
        });
        assert_eq!((b.held.len(), b.done.get(&op)), (1, None));
        assert!(b.t.writes.values().any(|w| w.acked.contains(&2)));
        b.t.chunks[0].joining = Some(2);
        b.t.require_full_copy(0, 2);
        assert!(!b.t.writes.values().any(|w| w.acked.contains(&2)));
        assert_eq!(b.t.chunks[0].joining, None);
        assert!(!b.t.chunks[0].dirty.contains_key(&2));
    }

    /// A move's destination that leaves the ISR again is copied in full: its grant would have
    /// it create an empty copy if it had none.
    #[test]
    fn a_destination_out_of_the_isr_is_copied_in_full() {
        let mut b = Bench::new(&[1, 2], 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.hold_meta_if = Some(drops_node_2);
        b.request_move(2, 3);
        b.until("node 3 in the ISR", |b| b.isr().contains(&3));
        b.hold_meta_if = Some(|_| true);
        b.out_of_isr(0, 3);
        let view = b.meta.volume(VOL).unwrap().clone();
        b.t.apply_view(b.now, &view);
        assert!(!b.t.chunks[0].isr.contains(&3));
        assert_eq!(b.t.chunks[0].dirty.get(&3), None, "no partial copy");
    }

    /// Docs/issues/45, S13: node 2 is down and in an ISR at its minimum, and a write waits for it.
    /// The replay of the write to node 3 (#86) lets it join, so the move and the write complete.
    #[test]
    fn a_move_off_a_down_member_at_the_minimum_completes_a_waiting_write() {
        let mut b = Bench::new(&[1, 2], 2);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.down.insert(2);
        let op = b.write_at(0, 0, 42);
        b.advance(SEC);
        assert_eq!((b.isr(), b.done.get(&op)), ([1, 2].into(), None));
        b.request_move(2, 3);
        b.until("the move done", |b| b.t.chunks[0].replicas == [1, 3]);
        assert_eq!(b.isr(), [1, 3].into());
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert_eq!(b.replicas[&3].block(VOL, 0, 0), Some(42));
    }

    /// Docs/issues/45, S13, today's limit: a new target stays in fencing while fewer members than
    /// the minimum answer. A move off the one that is down, and a write, wait for its return.
    #[test]
    fn a_new_target_below_the_minimum_moves_nothing_off_a_down_member() {
        let mut b = Bench::new(&[1, 2], 2);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.down.insert(2);
        b.restart(TARGET);
        let op = b.write_at(0, 0, 42);
        b.request_move(2, 3);
        for _ in 0..1000 {
            b.advance(10 * MS);
            assert!(!b.serves(0));
            assert_eq!((b.isr(), b.done.get(&op)), ([1, 2].into(), None));
        }
        b.down.clear();
        b.until("the move done", |b| b.t.chunks[0].replicas == [1, 3]);
        assert_eq!(b.isr(), [1, 3].into());
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
    }

    /// S11: node 2's replica acknowledges a write that waits on node 1, a move drops it, and
    /// node 2 comes back as a new replica. Its old acknowledgement cannot replace the fresh
    /// replay's acknowledgement, even once the write has completed on the ISR.
    #[test]
    fn a_dropped_replicas_ack_does_not_count_after_it_rejoins() {
        let mut b = Bench::new(&[1, 2], 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        // Node 3 joins; the drop of node 2 that follows is held back.
        b.hold_meta_if = Some(drops_node_2);
        b.request_move(2, 3);
        b.until("node 3 in the ISR", |b| b.isr().contains(&3));
        assert_eq!(b.held_meta.len(), 1, "the drop of node 2 is proposed");
        // A write that nodes 2 and 3 acknowledge, and that waits on node 1.
        b.hold.insert(TARGET, is_write);
        let op = b.submit(Op::Write {
            chunk: 0,
            ext: Extent::new(0, 1),
            data: vec![42],
        });
        assert_eq!((b.held.len(), b.done.get(&op)), (1, None));
        // The drop commits, and node 2's copy is deleted.
        b.hold_meta_if = None;
        b.release_meta();
        assert_eq!(b.t.chunks[0].replicas, [1, 3]);
        b.replicas
            .get_mut(&2)
            .expect("replica")
            .remove_chunk(VOL, 0);
        // Node 2 comes back as a new replica. Hold its new replay acknowledgement so the
        // already received acknowledgement from its deleted replica is the only one counted.
        b.hold.insert(2, is_write);
        b.request_move(3, 2);
        b.until("node 2 resynced or joined", |b| {
            let c = &b.t.chunks[0];
            c.joining == Some(2)
                || c.isr.contains(&2)
                || c.resync.as_ref().is_some_and(|r| {
                    r.member == 2 && r.started && r.todo.is_empty() && r.discard.is_empty()
                })
        });
        assert_eq!(
            b.replicas[&2].block(VOL, 0, 0),
            Some(42),
            "the copy has the block"
        );
        assert_eq!(b.done.get(&op), None, "the write still waits on node 1");
        let c = &b.t.chunks[0];
        assert!(
            c.joining != Some(2) && !c.isr.contains(&2),
            "node 2 joined on its old replica's acknowledgement: {}",
            b.t.describe()
        );
        // Node 1's acknowledgement completes the write; the fresh replay still gates the join.
        let (_, _, reply) = b.held.remove(0);
        b.hold.clear();
        b.t.on_reply(b.now, TARGET, &reply);
        b.run();
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert!(!b.isr().contains(&2), "node 2 still owes the replay Ack");
        b.deliver_from(2);
        b.until("node 2 in the ISR", |b| b.isr().contains(&2));
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(42));
    }

    /// S11: node 2 keeps its session through chunk 1 while a move drops it from chunk 0 and
    /// adds it back. Its acknowledgement of a write sent to its dropped replica, delivered late,
    /// does not count: node 2 does not join, and the write waits on node 1.
    #[test]
    fn a_dropped_replicas_late_ack_does_not_count_after_the_drop() {
        late_ack(false);
    }

    /// As above, the late acknowledgement delivered once node 2 is a replica again.
    #[test]
    fn a_dropped_replicas_late_ack_does_not_count_after_it_rejoins() {
        late_ack(true);
    }

    fn late_ack(after_rejoin: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.hold_meta_if = Some(drops_node_2);
        b.request_move(2, 3);
        b.until("node 3 in the ISR", |b| b.isr().contains(&3));
        // A write that node 3 acknowledges; nodes 1 and 2's acknowledgements are held.
        b.hold.insert(TARGET, is_write);
        b.hold.insert(2, is_write);
        let op = b.write_at(0, 0, 42);
        assert_eq!((b.held.len(), b.done.get(&op)), (2, None));
        // The drop commits; node 2 keeps its session, and its copy of chunk 0 is deleted.
        b.hold_meta_if = None;
        b.release_meta();
        assert_eq!(b.t.chunks[0].replicas, [1, 3]);
        assert!(b.t.session_of(2).is_some(), "node 2 holds chunk 1");
        b.hold.remove(&2);
        b.replicas
            .get_mut(&2)
            .expect("replica")
            .remove_chunk(VOL, 0);
        let late = b.held_from(2, is_write);
        let late_req = b.held[late].1.req;
        if !after_rejoin {
            b.deliver(late);
        }
        // Hold the fresh replay separately: only its Ack can prove the recreated replica
        // admitted the write, even while the node keeps its session through chunk 1.
        b.hold.insert(2, is_write);
        b.request_move(3, 2);
        b.until("node 2 a replica again", |b| {
            b.t.chunks[0].replicas.contains(&2)
        });
        if after_rejoin {
            let late = b.held_from(2, is_write);
            b.deliver(late);
        }
        b.until("node 2 resynced or joined", |b| {
            let c = &b.t.chunks[0];
            c.joining == Some(2)
                || c.isr.contains(&2)
                || c.resync.as_ref().is_some_and(|r| {
                    r.member == 2 && r.started && r.todo.is_empty() && r.discard.is_empty()
                })
        });
        let c = &b.t.chunks[0];
        assert!(
            c.joining != Some(2) && !c.isr.contains(&2),
            "node 2 joined on its dropped replica's acknowledgement: {}",
            b.t.describe()
        );
        assert_eq!(b.done.get(&op), None, "the write still waits on node 1");
        let replay = b.held_from(2, is_write);
        assert_ne!(
            b.held[replay].1.req, late_req,
            "a new send must prove admission"
        );
        // Node 1's acknowledgement completes the write; the replay Ack still gates the join.
        b.hold.clear();
        b.deliver_from(TARGET);
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert!(!b.isr().contains(&2), "node 2 still owes the replay Ack");
        b.deliver_from(2);
        b.until("node 2 in the ISR", |b| b.isr().contains(&2));
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(42));
    }

    #[test]
    fn deposition_ends_reads_waiting_to_go_again() {
        let mut b = Bench::new(&[1, 2], 2);
        b.deposed_ok = true;
        b.write(0, 42);
        b.down.insert(2);
        b.until("node 2's session down", |b| b.t.session_of(2).is_none());
        b.hold.insert(TARGET, is_read);
        let op = b.read(0);
        let (_, msg, _) = b.held[0].clone();
        b.fail_held(0);
        assert_eq!(b.t.avoid_len(), 1);
        b.t.depose_checked();
        b.run();
        assert_eq!(b.done.get(&op), Some(&OpResult::Failed));
        assert_eq!(b.t.avoid_len(), 0);
        // A report after deposition changes nothing.
        b.t.on_read_failed(b.now, TARGET, msg.epoch, msg.session, msg.req);
        b.run();
        assert_eq!(b.t.avoid_len(), 0);
    }

    // docs/issues/11. Unless said, `max_bulk` is 1: each start is then the queue's choice
    // for one free slot. The tests of S3, S6 and S8 that `ORDER_TESTS` lists are built so that
    // they fail with today's pump: the waited chunk's work sits behind other work in queue
    // order.

    /// An order test, run with today's pump or not.
    type OrderTest = fn(bool);

    /// The tests that fail with today's pump (`Bugs::today_pump`), each run with it by
    /// `the_order_tests_fail_with_todays_pump`.
    const ORDER_TESTS: &[(&str, OrderTest)] = &[
        ("read_on_a_middle_chunk", read_on_a_middle_chunk),
        ("write_moves_its_chunk", write_moves_its_chunk),
        ("wait_order", wait_order),
        ("two_pieces", two_pieces),
        ("repairs_not_waited", repairs_not_waited),
        ("alternate", alternate),
        ("one_resync_item", one_resync_item),
        ("last_start_resets", last_start_resets),
        ("next_free_slot", next_free_slot),
        ("fenced_first_and_waited", fenced_first_and_waited),
        ("fenced_late", fenced_late),
        ("ahead_of_repairs", ahead_of_repairs),
        ("sent_again", sent_again),
    ];

    #[test]
    fn the_order_tests_fail_with_todays_pump() {
        for &(name, test) in ORDER_TESTS {
            let err = std::panic::catch_unwind(|| test(true))
                .expect_err(&format!("{name} passes with today's pump"));
            let msg = err
                .downcast_ref::<String>()
                .map(String::as_str)
                .or_else(|| err.downcast_ref::<&str>().copied())
                .unwrap_or_default();
            assert!(
                msg.starts_with("out of order"),
                "{name} fails with today's pump for another reason: {msg}"
            );
        }
    }

    /// S1: chunks fenced in one progress pass queue their digests from chunk 0 up.
    #[test]
    fn digests_of_chunks_fenced_together_go_from_chunk_0() {
        fenced_together(false);
    }

    /// S1's test fails with the queue order of before docs/issues/11.
    #[test]
    #[should_panic(expected = "out of order")]
    fn digests_of_chunks_fenced_together_fail_with_todays_queue_order() {
        fenced_together(true);
    }

    fn fenced_together(today_queue_order: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2], &[1, 2]], 1);
        b.max_bulk = 1;
        b.max_digest = 2;
        b.today_queue_order = today_queue_order;
        b.restart(1);
        b.expect_starts(&[Dg(0, 0), Dg(0, 2), Dg(1, 0), Dg(1, 2), Dg(2, 0), Dg(2, 2)]);
    }

    /// S2: with no chunk waited, the queue goes in its order: a copy at the front, a chunk
    /// fenced later ahead of those fenced before it, and chunks fenced together from chunk 0.
    #[test]
    fn with_nothing_waited_requests_go_in_queue_order() {
        let mut b = Bench::with_chunks(&[&[1, 3, 4], &[1, 2], &[1, 2], &[1, 2, 5]], 1);
        // Node 4 falls behind on chunk 0: block 0 is on its ISR only.
        b.out_of_isr(0, 4);
        b.diverge(1, 0, 0, 7);
        b.diverge(3, 0, 0, 7);
        b.max_bulk = 1;
        b.hold.insert(2, is_hello);
        b.hold.insert(5, is_hello);
        b.hold.insert(4, is_digest);
        b.restart(2);
        // Chunk 0 serves and resyncs node 4: a discard of what its source does not hold, then a
        // digest of the rest, held.
        b.expect_starts(&[Ds(0, 1), Rs(0, 0)]);
        // Chunks 1 and 2 are fenced together; chunk 3 later.
        b.deliver_from(2);
        b.deliver_from(5);
        // Block 0 differs on node 4: its copy goes to the front.
        b.deliver_from(4);
        b.expect_starts(&[Ds(0, 1), Rs(0, 0), Cp(0, 0), Dg(3, 0), Dg(1, 0), Dg(2, 0)]);
        assert_eq!(b.t.stats.waited_pumps, 0);
    }

    /// Five chunks on nodes 1 and 2, node 1 restarted: every chunk reconciles, and fences once
    /// node 2's `Hello` is delivered.
    fn five_chunks_fencing(today: bool, max_bulk: usize) -> Bench {
        let mut b = Bench::with_chunks(&[&[1, 2][..]; 5], 1);
        b.today = today;
        b.max_bulk = max_bulk;
        b.hold.insert(2, is_hello);
        b.restart(1);
        b
    }

    /// S3.2: a read queued before the fence completes, on chunk 2 of 5.
    fn read_on_a_middle_chunk(today: bool) {
        let mut b = five_chunks_fencing(today, 1);
        let op = b.read_at(2, 0);
        b.deliver_from(2);
        b.expect_starts(&[Dg(2, 0), Dg(0, 0), Rd(2, 0), Dg(1, 0), Dg(3, 0), Dg(4, 0)]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
    }

    #[test]
    fn a_read_on_a_middle_chunk_reconciles_it_first() {
        read_on_a_middle_chunk(false);
    }

    fn write_moves_its_chunk(today: bool) {
        let mut b = five_chunks_fencing(today, 1);
        let op = b.write_at(3, 1, 42);
        b.deliver_from(2);
        b.expect_starts(&[Dg(3, 0), Dg(0, 0), Wr(3, 1), Dg(1, 0), Dg(2, 0), Dg(4, 0)]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
    }

    #[test]
    fn a_write_moves_its_chunk_ahead() {
        write_moves_its_chunk(false);
    }

    /// Reads on chunk 3, then on chunk 1: chunk 3 first; with two slots, both at once.
    fn wait_order(today: bool) {
        let mut b = five_chunks_fencing(today, 1);
        let (r3, r1) = (b.read_at(3, 0), b.read_at(1, 0));
        b.deliver_from(2);
        b.expect_starts(&[
            Dg(3, 0),
            Dg(1, 0),
            Rd(3, 0),
            Dg(0, 0),
            Rd(1, 0),
            Dg(2, 0),
            Dg(4, 0),
        ]);
        assert!(b.done.contains_key(&r3) && b.done.contains_key(&r1));

        let mut b = five_chunks_fencing(today, 2);
        b.read_at(3, 0);
        b.read_at(1, 0);
        b.hold.insert(2, is_digest);
        b.deliver_from(2);
        b.expect_starts(&[Dg(3, 0), Dg(1, 0)]);
        assert_eq!(b.t.digests.len(), 2);
    }

    #[test]
    fn waited_chunks_go_in_wait_order() {
        wait_order(false);
    }

    /// A request across chunks 3 and 4, in two pieces submitted one after the other.
    fn two_pieces(today: bool) {
        let mut b = five_chunks_fencing(today, 1);
        b.read_at(3, 3);
        b.read_at(4, 0);
        b.deliver_from(2);
        b.expect_starts(&[
            Dg(3, 0),
            Dg(4, 0),
            Rd(3, 3),
            Dg(0, 0),
            Rd(4, 0),
            Dg(1, 0),
            Dg(2, 0),
        ]);
    }

    #[test]
    fn two_pieces_go_in_submission_order() {
        two_pieces(false);
    }

    /// Runs a read, a fast read and a write while an initial copy is pending: whether any was
    /// served, and whether both queued operations finish once none is pending.
    fn io_while_pending_initial(admit: bool) -> (bool, bool) {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 7);
        b.deposed_ok = admit; // the fast read the mutant admits is never finished
        b.t.bugs.admit_pending_io = admit;
        b.t.set_pending_initial(0, 1);
        let fast = b.t.try_fast_read(b.now, 0, Extent::new(0, 1)).is_some();
        let read = b.read(0);
        let write = b.write_at(0, 1, 8);
        b.advance(10 * MS);
        let served = fast || b.done.contains_key(&read) || b.done.contains_key(&write);
        b.t.set_pending_initial(0, 0);
        b.advance(10 * MS);
        let finished = b.done.get(&read) == Some(&OpResult::Read(vec![7]))
            && b.done.get(&write) == Some(&OpResult::Written);
        (served, finished)
    }

    #[test]
    fn client_io_waits_for_every_initial_copy() {
        assert_eq!(io_while_pending_initial(false), (false, true));
        assert!(
            io_while_pending_initial(true).0,
            "the mutant was not caught"
        );
    }

    /// A repair is not sent while an initial copy is pending.
    #[test]
    fn repair_waits_for_every_initial_copy() {
        for admit in [false, true] {
            let mut b = Bench::new(&[1, 2], 1);
            b.diverge(2, 0, 2, 9);
            b.hold.insert(2, is_digest);
            b.restart(1);
            b.t.bugs.admit_pending_io = admit;
            b.t.set_pending_initial(0, 1);
            b.hold.remove(&2);
            b.deliver_from(2);
            b.advance(10 * MS);
            let repaired = b.replicas[&2].block(VOL, 0, 2) == Some(0);
            assert_eq!(repaired, admit);
            b.t.set_pending_initial(0, 0);
            b.until("serving", |b| b.t.is_settled());
            assert_eq!(b.replicas[&2].block(VOL, 0, 2), Some(0));
        }
    }

    /// A member whose session was opened while another's first copy was pending drops a Settle:
    /// none is sent before the count clears.
    #[test]
    fn a_chunk_with_initial_copies_pending_is_not_settled() {
        fn is_settle(m: &ToReplica<Vec<Value>>) -> bool {
            matches!(m.body, Request::Settle { .. })
        }
        for pending in [0, 1] {
            let mut b = Bench::new(&[1, 2], 1);
            b.hold.insert(2, is_settle);
            b.t.set_pending_initial(0, pending);
            let before = asked(&b, 2, is_settle);
            let now = b.now;
            b.t.settle(now, 0);
            b.advance(10 * MS);
            assert_eq!(asked(&b, 2, is_settle) > before, pending == 0);
        }
    }

    /// Chunk 0's digests differ; chunk 1 is waited: its digest goes before chunk 0's
    /// repairs, which were queued ahead of it.
    fn repairs_not_waited(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.today = today;
        b.max_bulk = 1;
        b.diverge(2, 0, 0, 9);
        b.diverge(2, 0, 2, 9);
        b.hold.insert(2, is_digest);
        b.restart(1);
        let op = b.read_at(1, 0);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0)]);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Rp(0, 0), Rd(1, 0), Rp(0, 2)]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
        assert_eq!(b.replicas[&2].block(VOL, 0, 2), Some(0), "repaired");
    }

    #[test]
    fn repairs_of_a_chunk_not_waited_wait() {
        repairs_not_waited(false);
    }

    /// Chunk 0 on nodes 1, 3 and 4 serves and resyncs node 4, which lacks all of it (four
    /// copies, with `max_io` 1); chunk 1 on nodes 1 and 2 reconciles, node 2 having restarted,
    /// and its four blocks differ on node 2. Node 2's `Hello` and node 4's digests are held.
    fn resync_beside_a_waited_chunk(today: bool, max_bulk: usize) -> Bench {
        let mut b = Bench::with_chunks(&[&[1, 3, 4], &[1, 2]], 1);
        b.today = today;
        b.max_bulk = max_bulk;
        b.max_io = 1;
        b.out_of_isr(0, 4);
        for blk in 0..BLOCKS {
            b.diverge(1, 0, blk, 7);
            b.diverge(3, 0, blk, 7);
            b.diverge(2, 1, blk, 9);
        }
        b.hold.insert(2, is_hello);
        b.hold.insert(4, is_digest);
        b.restart(2);
        b.expect_starts(&[Rs(0, 0)]);
        b
    }

    /// S3.1, S3.3: one slot, a waited chunk with four repairs, a resync with four copies.
    fn alternate(today: bool) {
        let mut b = resync_beside_a_waited_chunk(today, 1);
        let op = b.read_at(1, 0);
        b.deliver_from(2);
        b.deliver_from(4);
        b.expect_starts(&[
            Rs(0, 0),
            Dg(1, 0),
            Cp(0, 0),
            Rp(1, 0),
            Cp(0, 1),
            Rp(1, 1),
            Cp(0, 2),
            Rp(1, 2),
            Cp(0, 3),
            Rp(1, 3),
            Rd(1, 0),
        ]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
        assert!(b.serves(1));
    }

    #[test]
    fn waited_work_and_a_resync_alternate() {
        alternate(false);
    }

    /// S3.1, S3.3: four slots, all free in one pump, with four copies queued ahead of the
    /// waited chunk's digest. The resync digest, in flight when the chunk became waited, runs
    /// to its end.
    fn one_resync_item(today: bool) {
        let mut b = resync_beside_a_waited_chunk(today, 1);
        let op = b.read_at(1, 0);
        b.hold.insert(2, is_digest);
        b.deliver_from(2);
        b.t.set_max_bulk(4);
        b.hold.insert(4, is_copy);
        b.deliver_from(4);
        b.expect_starts(&[Rs(0, 0), Dg(1, 0), Cp(0, 0)]);
        assert_eq!((b.resync_in_flight(), b.t.bulk), (1, 2));
        // The digest's reply queues four repairs: three start, beside the one copy.
        b.deliver_from(2);
        b.expect_starts(&[
            Rs(0, 0),
            Dg(1, 0),
            Cp(0, 0),
            Rp(1, 0),
            Rp(1, 1),
            Rp(1, 2),
            Rp(1, 3),
            Cp(0, 1),
            Cp(0, 2),
            Cp(0, 3),
            Rd(1, 0),
        ]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
    }

    #[test]
    fn one_resync_item_in_flight_while_a_chunk_is_waited() {
        one_resync_item(false);
    }

    /// S3.4: chunk 1's ISR has node 4, which is down, and the ISR minimum is 2: chunk 1
    /// stays fencing, its read waits, and caps nothing. (Today's pump has no cap: this test
    /// passes with it.)
    #[test]
    fn a_chunk_stuck_fencing_caps_no_resync() {
        let mut b = Bench::with_chunks(&[&[1, 2, 3], &[1, 4]], 2);
        b.down.insert(4);
        b.out_of_isr(0, 3);
        for blk in 0..BLOCKS {
            b.diverge(1, 0, blk, 7);
            b.diverge(2, 0, blk, 7);
        }
        b.max_bulk = 4;
        b.max_digest = 1;
        b.hold.insert(2, is_digest);
        b.hold.insert(3, is_digest);
        b.restart(1);
        b.expect_starts(&[Dg(0, 0), Dg(0, 1), Dg(0, 2), Dg(0, 3)]);
        let op = b.read_at(1, 0);
        b.hold.remove(&2);
        for _ in 0..4 {
            b.deliver_from(2);
        }
        assert!(b.serves(0) && !b.serves(1));
        b.expect_starts(&[
            Dg(0, 0),
            Dg(0, 1),
            Dg(0, 2),
            Dg(0, 3),
            Rs(0, 0),
            Rs(0, 1),
            Rs(0, 2),
            Rs(0, 3),
        ]);
        assert_eq!((b.resync_in_flight(), b.t.bulk), (4, 4));
        assert_eq!(b.done.get(&op), None);
        assert!(b.t.stats.waited_pumps_with_resync > 0);
    }

    /// S3, S7: reads on five reconciling chunks, a resync of chunk 0, and node 2, in the ISR
    /// of the five at the ISR minimum, failing every 1.3 s. Replies from nodes 2 and 4 come
    /// 200 ms late. (Liveness: passes with today's pump.)
    #[test]
    fn resyncs_progress_while_a_member_flaps() {
        let mut b = Bench::with_chunks(
            &[&[1, 3, 4], &[1, 2], &[1, 2], &[1, 2], &[1, 2], &[1, 2]],
            2,
        );
        b.out_of_isr(0, 4);
        for blk in 0..BLOCKS {
            b.diverge(1, 0, blk, 7);
            b.diverge(3, 0, blk, 7);
        }
        for c in 1..=5 {
            b.diverge(2, c, 1, 9);
        }
        b.max_io = 1;
        b.max_bulk = 1;
        b.hold.insert(2, is_any);
        b.hold.insert(4, is_any);
        b.restart(2);
        let ops: Vec<u64> = (1..=5).map(|c| b.read_at(c, 1)).collect();
        let over = |b: &Bench| {
            (0..6).all(|c| b.serves(c))
                && b.t.chunks[0].isr.contains(&4)
                && ops.iter().all(|op| b.done.contains_key(op))
        };
        let mut failures = 0;
        for step in 1..=3000 {
            if over(&b) {
                break;
            }
            b.advance(10 * MS);
            if step % 20 == 0 {
                for _ in 0..b.held.len() {
                    b.deliver(0);
                }
            }
            if step % 130 == 0
                && let Some(i) = b.held.iter().position(|h| h.0 == 2)
            {
                b.deliver_wrong(i);
                failures += 1;
            }
        }
        assert!(over(&b), "not done after 30 s: {}", b.t.describe());
        assert!(failures > 0, "node 2 never failed");
        assert!(b.t.stats.waited_pumps_with_resync > 0);
        for op in &ops {
            assert_eq!(b.done.get(op), Some(&OpResult::Read(vec![0])));
        }
    }

    /// The last start resets once no chunk is waited: chunk 2, waited after chunk 1 served,
    /// takes the first free slot, ahead of the copies queued before its digest.
    fn last_start_resets(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 3, 4], &[1, 2], &[1, 2]], 1);
        b.today = today;
        b.max_bulk = 1;
        b.max_io = 1;
        b.out_of_isr(0, 4);
        for blk in 0..BLOCKS {
            b.diverge(1, 0, blk, 7);
            b.diverge(3, 0, blk, 7);
        }
        b.hold.insert(2, is_hello);
        b.hold.insert(4, is_digest);
        b.restart(2);
        b.read_at(1, 0);
        b.hold.insert(2, is_digest);
        b.deliver_from(2);
        b.hold.insert(4, is_copy);
        // The resync digest's reply queues the copies; chunk 1's digest starts (a waited start).
        b.deliver_from(4);
        b.expect_starts(&[Rs(0, 0), Dg(1, 0)]);
        // Chunk 1 serves: nothing is waited, a copy starts.
        b.deliver_from(2);
        b.expect_starts(&[Rs(0, 0), Dg(1, 0), Cp(0, 0), Rd(1, 0)]);
        b.read_at(2, 0);
        b.deliver_from(4);
        b.expect_starts(&[Rs(0, 0), Dg(1, 0), Cp(0, 0), Rd(1, 0), Dg(2, 0)]);
        b.deliver_from(2);
        b.expect_starts(&[
            Rs(0, 0),
            Dg(1, 0),
            Cp(0, 0),
            Rd(1, 0),
            Dg(2, 0),
            Cp(0, 1),
            Rd(2, 0),
        ]);
    }

    #[test]
    fn the_last_start_resets_when_nothing_is_waited() {
        last_start_resets(false);
    }

    /// S4: a joiner whose session fails on each round: the round's items leave the queue in
    /// the pump that follows, so the queue does not grow. Chunk 1 stays fencing, waited, so
    /// that the pumps take the waited path.
    #[test]
    fn aborted_rounds_leave_the_queue() {
        let mut b = Bench::with_chunks(&[&[1, 3, 4], &[1, 2]], 2);
        b.out_of_isr(0, 4);
        b.diverge(1, 0, 0, 7);
        b.diverge(3, 0, 0, 7);
        b.max_bulk = 1;
        b.hold.insert(2, is_hello);
        b.hold.insert(4, is_discard);
        b.restart(2);
        b.read_at(1, 0);
        let resync_items = |b: &Bench| {
            b.t.queue
                .iter()
                .filter(|w| matches!(w.class(), Class::Resync(..)))
                .count()
        };
        for _ in 0..4 {
            // The discard in flight, its round's digest queued.
            let round = b.t.chunks[0].resync.as_ref().expect("a resync").round;
            assert_eq!(resync_items(&b), 1);
            assert!(b.t.queue.iter().all(|w| match w.class() {
                Class::Resync(_, r) => r == round,
                _ => true,
            }));
            let i = b.held_from(4, is_discard);
            b.deliver_wrong(i);
            assert!(b.t.chunks[0].resync.is_none(), "the round is aborted");
            assert_eq!((resync_items(&b), b.t.bulk), (0, 0));
            b.until("node 4's next round", |b| b.t.chunks[0].resync.is_some());
            b.until("its discard in flight", |b| b.t.bulk == 1);
        }
        assert!(b.t.stats.waited_pumps > 0);
    }

    /// S4: every slot is taken, by chunk 1's digest; a read and a write queued on chunk 0,
    /// which serves, start at once.
    #[test]
    fn every_client_operation_is_tried_with_every_slot_taken() {
        let mut b = Bench::with_chunks(&[&[1, 3], &[1, 2], &[1, 2]], 1);
        b.max_bulk = 1;
        b.hold.insert(2, is_digest);
        b.restart(2);
        b.read_at(1, 0);
        let r = b.read_at(0, 0);
        let w = b.write_at(0, 1, 5);
        b.expect_starts(&[Dg(1, 0), Rd(0, 0), Wr(0, 1)]);
        assert_eq!(b.done.get(&r), Some(&OpResult::Read(vec![0])));
        assert_eq!(b.done.get(&w), Some(&OpResult::Written));
        assert!(b.t.stats.waited_pumps > 0);
    }

    /// S5: node 1 holds 5 in block 0, node 2 0: a read queued on the chunk goes once the
    /// repair is acknowledged, and returns 5.
    #[test]
    fn a_waited_read_returns_the_repaired_value() {
        let mut b = Bench::new(&[1, 2], 1);
        b.diverge(1, 0, 0, 5);
        b.hold.insert(2, is_hello);
        b.restart(2);
        let op = b.read_at(0, 0);
        b.hold.insert(2, is_write);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Rp(0, 0)]);
        assert_eq!(b.done.get(&op), None);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Rp(0, 0), Rd(0, 0)]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![5])));
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(5));
    }

    /// S5: a write, then a read of its block, both queued while the chunk is waited; then the
    /// same with node 2's session failing while the write waits on it.
    #[test]
    fn a_write_then_a_read_keep_their_order_while_waited() {
        for fail in [false, true] {
            let mut b = Bench::new(&[1, 2], 2);
            b.hold.insert(2, is_hello);
            b.restart(2);
            let w = b.write_at(0, 0, 42);
            let r = b.read_at(0, 0);
            if fail {
                b.hold.insert(2, is_write);
            }
            b.deliver_from(2);
            if fail {
                assert_eq!(b.done.get(&w), None);
                let i = b.held_from(2, is_write);
                b.deliver_wrong(i);
                b.hold.clear();
                b.until("read done", |b| b.done.contains_key(&r));
            }
            assert_eq!(b.client_log, [w, r], "fail {fail}");
            assert_eq!(b.done.get(&w), Some(&OpResult::Written));
            assert_eq!(b.done.get(&r), Some(&OpResult::Read(vec![42])));
        }
    }

    /// S5: a fast read is refused on a chunk that does not serve; then on blocks of a queued
    /// write; then on blocks of a read sent again and queued, after a failed local read and
    /// after a lapsed lease.
    #[test]
    fn fast_reads_wait_for_the_chunk_and_queued_operations() {
        let x = |b: Block| Extent::new(b, 1);
        let mut b = Bench::new(&[1, 2], 2);
        b.hold.insert(2, is_hello);
        b.restart(2);
        b.read_at(0, 3);
        assert_eq!(b.t.try_fast_read(b.now, 0, x(0)), None, "fencing");
        b.hold.insert(2, is_digest);
        b.deliver_from(2);
        assert_eq!(b.t.try_fast_read(b.now, 0, x(0)), None, "reconciling");
        b.deliver_from(2);
        assert!(b.serves(0));
        let fr = b.t.try_fast_read(b.now, 0, x(0)).expect("serving");
        assert!(b.t.finish_fast_read(b.now, fr, true));
        b.run();

        // A write on blocks 0 and 1 in flight; one on blocks 1 and 2 queued behind it.
        b.hold.insert(2, is_write);
        let w1 = b.submit(Op::Write {
            chunk: 0,
            ext: Extent::new(0, 2),
            data: vec![10, 11],
        });
        let w2 = b.submit(Op::Write {
            chunk: 0,
            ext: Extent::new(1, 2),
            data: vec![21, 22],
        });
        assert_eq!(b.t.try_fast_read(b.now, 0, x(2)), None, "a write queued");
        let fr = b.t.try_fast_read(b.now, 0, x(3)).expect("block 3");
        assert!(b.t.finish_fast_read(b.now, fr, true));
        b.run();
        b.deliver_from(2);
        b.deliver_from(2);
        assert_eq!(b.done.get(&w1), Some(&OpResult::Written));
        assert_eq!(b.done.get(&w2), Some(&OpResult::Written));
        b.hold.clear();

        // Node 2 stops answering; with the ISR minimum 2 it stays a member. Its lease lasts a
        // little beyond its session.
        b.down.insert(2);
        b.until("node 2's session down", |b| b.t.session_of(2).is_none());
        assert!(b.t.lease_ok(0, b.now));
        b.hold.insert(TARGET, is_read);
        let r3 = b.read_at(0, 3);
        b.fail_held(0);
        assert_eq!(b.t.avoid_len(), 1, "waits for node 2");
        assert_eq!(b.t.try_fast_read(b.now, 0, x(3)), None, "a read sent again");
        let fr = b.t.try_fast_read(b.now, 0, x(0)).expect("block 0");
        assert!(b.t.finish_fast_read(b.now, fr, true));
        b.run();
        // A read whose reply comes after the lease lapsed is queued again.
        let r2 = b.read_at(0, 2);
        b.until("the lease lapsed", |b| !b.t.lease_ok(0, b.now));
        let i = b.held_from(TARGET, is_read);
        b.deliver(i);
        assert_eq!(b.done.get(&r2), None);
        assert!(
            b.t.queue
                .iter()
                .any(|w| matches!(w, Work::Client { op, .. } if *op == r2))
        );
        assert_eq!(b.t.try_fast_read(b.now, 0, x(2)), None, "a read sent again");
        b.hold.clear();
        b.down.clear();
        b.until("reads done", |b| {
            b.done.contains_key(&r2) && b.done.contains_key(&r3)
        });
        assert_eq!(b.done.get(&r2), Some(&OpResult::Read(vec![22])));
        assert_eq!(b.done.get(&r3), Some(&OpResult::Read(vec![0])));
    }

    /// S9: a deposed target fails the operations waiting on its chunks.
    #[test]
    fn deposition_fails_waiting_operations() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2], &[1, 2]], 1);
        b.deposed_ok = true;
        b.hold.insert(2, is_hello);
        b.restart(1);
        let ops = [b.read_at(1, 0), b.write_at(2, 0, 7), b.read_at(0, 1)];
        // Another target takes over; this one learns of it from its next read of the volume.
        b.meta.handle(&MetaRequest::Attach { vol: VOL, node: 9 });
        b.until("deposed", |b| b.t.is_deposed());
        for op in ops {
            assert_eq!(b.done.get(&op), Some(&OpResult::Failed));
        }
    }

    /// S6: four digests in flight; a read on chunk 5 takes the first slot that frees.
    fn next_free_slot(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2][..]; 6], 1);
        b.today = today;
        b.max_bulk = 4;
        b.hold.insert(2, is_digest);
        b.restart(1);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Dg(2, 0), Dg(3, 0)]);
        b.read_at(5, 0);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Dg(2, 0), Dg(3, 0), Dg(5, 0)]);
    }

    #[test]
    fn a_waited_chunk_takes_the_next_free_slot() {
        next_free_slot(false);
    }

    /// S6: chunk A (0) on nodes 1 and 2, B (1) on 1 and 3, digests of one block. A is fenced
    /// first and waited; B's digests, fenced later, are queued ahead of A's last three.
    fn fenced_first_and_waited(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 3]], 1);
        b.today = today;
        b.max_bulk = 1;
        b.max_digest = 1;
        b.hold.insert(3, is_hello);
        b.hold.insert(2, is_digest);
        b.restart(1);
        b.expect_starts(&[Dg(0, 0)]);
        let op = b.read_at(0, 0);
        b.deliver_from(3);
        b.hold.remove(&2);
        b.deliver_from(2);
        b.expect_starts(&[
            Dg(0, 0),
            Dg(0, 1),
            Dg(0, 2),
            Dg(0, 3),
            Dg(1, 0),
            Rd(0, 0),
            Dg(1, 1),
            Dg(1, 2),
            Dg(1, 3),
        ]);
        assert!(b.done.contains_key(&op));
    }

    #[test]
    fn a_chunk_fenced_first_and_waited_goes_before_one_fenced_later() {
        fenced_first_and_waited(false);
    }

    /// S6: the same placement, A's digests differing. B, fenced late and waited, takes the
    /// slot A's digest frees, ahead of A's repairs.
    fn fenced_late(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 3]], 1);
        b.today = today;
        b.max_bulk = 1;
        b.diverge(2, 0, 0, 9);
        b.diverge(2, 0, 2, 9);
        b.hold.insert(3, is_hello);
        b.hold.insert(2, is_digest);
        b.restart(1);
        let op = b.read_at(1, 0);
        b.deliver_from(3);
        b.deliver_from(2);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Rp(0, 0), Rd(1, 0), Rp(0, 2)]);
        assert!(b.done.contains_key(&op));
    }

    #[test]
    fn a_chunk_fenced_late_takes_the_next_free_slot() {
        fenced_late(false);
    }

    /// S6: two slots; chunks 0 (X) and 1 (W) differ in blocks 0 and 2, and W is waited. X's
    /// repairs, queued at the front after W's, go only to slots W cannot use.
    fn ahead_of_repairs(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.today = today;
        b.max_bulk = 2;
        for c in 0..2 {
            b.diverge(2, c, 0, 9);
            b.diverge(2, c, 2, 9);
        }
        b.hold.insert(2, is_digest);
        b.restart(1);
        let op = b.read_at(1, 0);
        b.hold.insert(2, is_digest_or_write);
        fn w_digest(m: &ToReplica<Vec<Value>>) -> bool {
            matches!(m.body, Request::Digest { chunk: 1, .. })
        }
        fn w_write_0(m: &ToReplica<Vec<Value>>) -> bool {
            matches!(m.body, Request::Write { chunk: 1, ext, .. } if ext.start == 0)
        }
        fn w_write_2(m: &ToReplica<Vec<Value>>) -> bool {
            matches!(m.body, Request::Write { chunk: 1, ext, .. } if ext.start == 2)
        }
        let i = b.held_from(2, w_digest);
        b.deliver(i);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Rp(1, 0)]);
        // X's digest: its repairs go to the front, the slot it frees to W.
        let i = b.held_from(2, is_digest);
        b.deliver(i);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Rp(1, 0), Rp(1, 2)]);
        // W has nothing left to start: the slot goes to X meanwhile.
        let i = b.held_from(2, w_write_0);
        b.deliver(i);
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Rp(1, 0), Rp(1, 2), Rp(0, 0)]);
        let i = b.held_from(2, w_write_2);
        b.deliver(i);
        b.expect_starts(&[
            Dg(0, 0),
            Dg(1, 0),
            Rp(1, 0),
            Rp(1, 2),
            Rp(0, 0),
            Rp(0, 2),
            Rd(1, 0),
        ]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![0])));
    }

    #[test]
    fn a_waited_chunk_goes_ahead_of_repairs_queued_before_it() {
        ahead_of_repairs(false);
    }

    /// S6, no idle slot: chunk 1 on nodes 1 and 3 is waited, and its digest cannot start
    /// (node 3's session is down, the ISR at its minimum); chunks 0 and 2 reconcile meanwhile.
    /// (Today's pump idles no slot either: this test passes with it.)
    #[test]
    fn a_waited_digest_that_cannot_start_holds_nothing() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 3], &[1, 2]], 2);
        b.max_bulk = 1;
        b.hold.insert(2, is_hello);
        b.hold.insert(3, is_digest);
        b.restart(1);
        b.expect_starts(&[Dg(1, 0)]);
        b.hold.insert(3, is_hello);
        let i = b.held_from(3, is_digest);
        b.deliver_wrong(i);
        assert!(b.t.session_of(3).is_none());
        let op = b.read_at(1, 0);
        b.deliver_from(2);
        b.expect_starts(&[Dg(1, 0), Dg(0, 0), Dg(2, 0)]);
        assert!(b.serves(0) && b.serves(2) && !b.serves(1));
        assert_eq!(b.done.get(&op), None);
    }

    /// S8: chunk 0's digest fails in flight with node 2's session (the ISR at its minimum, so
    /// no removal) and goes back to the front; chunk 1's, waited, still goes first.
    fn sent_again(today: bool) {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 2);
        b.today = today;
        b.max_bulk = 1;
        b.hold.insert(2, is_digest);
        b.restart(1);
        let op = b.read_at(1, 0);
        let i = b.held_from(2, is_digest);
        b.deliver_wrong(i);
        assert!(matches!(
            b.t.queue.front(),
            Some(Work::Digest { chunk: 0, .. })
        ));
        b.hold.clear();
        b.until("node 2's session open", |b| b.t.session_of(2).is_some());
        b.expect_starts(&[Dg(0, 0), Dg(1, 0), Dg(0, 0), Rd(1, 0)]);
        assert!(b.done.contains_key(&op));
    }

    #[test]
    fn a_digest_sent_again_does_not_pass_a_waited_chunk() {
        sent_again(false);
    }

    /// A reply that does not match: a digest reply of the wrong length, or of the wrong type,
    /// fails the session and sends the digest again, its slot freed.
    #[test]
    fn a_digest_reply_of_the_wrong_length_frees_its_slot() {
        for body in [Response::Digests(vec![Some(0)]), Response::Ok] {
            let mut b = Bench::new(&[1, 2], 2);
            b.max_bulk = 1;
            b.hold.insert(2, is_digest);
            b.restart(1);
            assert_eq!((b.t.bulk, b.t.digests.len()), (1, 1));
            let i = b.held_from(2, is_digest);
            b.deliver_as(i, body.clone());
            assert_eq!((b.t.bulk, b.t.digests.len()), (0, 0), "{body:?}");
            assert!(matches!(
                b.t.queue.front(),
                Some(Work::Digest { chunk: 0, .. })
            ));
            b.hold.clear();
            b.until("serving", |b| b.serves(0));
            b.expect_starts(&[Dg(0, 0), Dg(0, 0)]);
        }
    }

    /// A reply of the wrong type: a client read goes again, before the write on its block
    /// queued behind it. (The wrong-type digest is in the test above.)
    #[test]
    fn a_reply_of_the_wrong_type_requeues_its_request() {
        let mut b = Bench::new(&[1, 2], 2);
        b.write(0, 42);
        b.hold.insert(TARGET, is_read);
        let r = b.read(0);
        let w = b.write_at(0, 0, 43);
        assert_eq!(b.done.get(&w), None, "behind the read");
        let i = b.held_from(TARGET, is_read);
        b.deliver_wrong(i);
        b.hold.clear();
        b.until("write done", |b| b.done.contains_key(&w));
        assert_eq!(b.done.get(&r), Some(&OpResult::Read(vec![42])));
        assert_eq!(b.done.get(&w), Some(&OpResult::Written));
        assert_eq!(b.reads_to, [1, 2]);
        let first_write = b.client_log.iter().position(|&op| op == w);
        assert_eq!(first_write, Some(3), "{:?}", b.client_log);
    }

    /// Chunk 0 on nodes 1, 3 and 4, node 4 out of its ISR and lacking block 0: a discard of
    /// blocks 1 to 3, a digest of block 0, then its copy.
    fn resyncing(hold: Pred) -> Bench {
        let mut b = Bench::with_chunks(&[&[1, 3, 4]], 1);
        b.out_of_isr(0, 4);
        b.diverge(1, 0, 0, 7);
        b.diverge(3, 0, 0, 7);
        b.max_bulk = 1;
        b.hold.insert(4, hold);
        b.restart(3);
        b
    }

    #[test]
    fn retiring_a_snapshot_source_aborts_mapped_digest_and_copy_reads() {
        for stage in [is_mapped as Pred, is_digest, is_read] {
            let mut b = Bench::with_chunks(&[&[1, 3, 4]], 1);
            b.out_of_isr(0, 4);
            b.diverge(1, 0, 0, 7);
            b.diverge(3, 0, 0, 7);
            b.max_bulk = 1;
            b.hold.insert(1, is_mapped);
            b.restart(3);
            b.until("source Mapped held", |b| {
                b.held.iter().any(|(n, m, _)| *n == 1 && is_mapped(m))
            });
            let round = b.t.chunks[0].resync.as_ref().unwrap().round;
            if !stage(&b.held[b.held_from(1, is_mapped)].1) {
                b.hold.insert(1, stage);
                b.deliver_from(1);
            }
            let old = b.held[b.held_from(1, stage)].1.req;
            let read_receipt = is_read(&b.held[b.held_from(1, stage)].1);
            // This is a move whose destination has already joined. Another replica's
            // snapshot round still uses the source when its removal becomes sendable.
            let mut view = b.meta.volume(VOL).unwrap().clone();
            view.chunks[0].moving = Some((1, 3));
            b.t.apply_view(b.now, &view);
            b.hold_meta_if = Some(holds_isr_change);
            b.t.tick(b.now);
            b.run();
            assert!(!b.held_meta.is_empty(), "source removal was not emitted");
            assert!(
                b.t.chunks[0]
                    .resync
                    .as_ref()
                    .is_none_or(|r| r.round != round)
            );
            assert_eq!(b.t.source(0, None), Some(3));
            if read_receipt {
                assert!(
                    !b.t.peers[&1]
                        .session
                        .as_ref()
                        .unwrap()
                        .inflight
                        .contains_key(&old)
                );
            }
            b.hold.clear();
            while !b.held.is_empty() {
                b.deliver(0);
                assert!(
                    b.t.chunks[0]
                        .resync
                        .as_ref()
                        .is_none_or(|r| r.round != round)
                );
            }
            b.hold_meta_if = None;
            b.release_meta();
            b.until("replacement snapshot joined", |b| b.isr().contains(&4));
            assert_eq!(summary(&mut b, 4)[4..], [1, 0, 1], "one aborted round");
            assert_eq!(b.replicas[&4].block(VOL, 0, 0), Some(7));
        }
    }

    /// A reply of the wrong type to a copy, or to a discard: the slot is freed once, nothing
    /// goes back to the queue, and the round is aborted.
    #[test]
    fn a_copy_reply_of_the_wrong_type_frees_its_slot_once() {
        let cases: [(Pred, &[Start]); 2] = [
            (is_copy, &[Dg(0, 0), Ds(0, 1), Rs(0, 0), Cp(0, 0)]),
            (is_discard, &[Dg(0, 0), Ds(0, 1)]),
        ];
        for (hold, starts) in cases {
            let mut b = resyncing(hold);
            b.expect_starts(starts);
            let round = b.t.chunks[0].resync.as_ref().expect("a resync").round;
            assert_eq!(b.t.bulk, 1);
            let i = b.held_from(4, hold);
            b.deliver_wrong(i);
            assert_eq!(b.t.bulk, 0);
            assert!(b.t.chunks[0].resync.is_none(), "the round is aborted");
            assert!(
                b.t.queue
                    .iter()
                    .all(|w| !matches!(w.class(), Class::Resync(_, r) if r == round)),
                "nothing of the round is queued"
            );
            b.hold.clear();
            b.until("node 4 in the ISR", |b| b.isr().contains(&4));
            assert_eq!(b.replicas[&4].block(VOL, 0, 0), Some(7));
        }
    }

    /// A reply of the wrong type to a `Mapped` probe aborts its round: it does not wait for
    /// the probe for ever.
    #[test]
    fn a_mapped_reply_of_the_wrong_type_aborts_the_round() {
        let mut b = Bench::with_chunks(&[&[1, 3, 4]], 2);
        b.out_of_isr(0, 4);
        b.diverge(1, 0, 0, 7);
        b.diverge(3, 0, 0, 7);
        b.hold.insert(TARGET, is_mapped);
        b.restart(3);
        let round = {
            let r = b.t.chunks[0].resync.as_ref().expect("a resync");
            assert_eq!(r.awaiting_mapped, 1);
            r.round
        };
        let i = b.held_from(TARGET, is_mapped);
        b.deliver_wrong(i);
        // The next round asks node 3, node 1's session being down.
        assert!(
            b.t.chunks[0]
                .resync
                .as_ref()
                .is_none_or(|r| r.round != round),
            "the round is aborted"
        );
        b.hold.clear();
        b.until("node 4 in the ISR", |b| b.isr().contains(&4));
        assert_eq!(b.replicas[&4].block(VOL, 0, 0), Some(7));
    }

    /// A random extent of a chunk.
    fn any_extent(rng: &mut Rng) -> Extent {
        let start = rng.range(0, u64::from(BLOCKS) - 1) as Block;
        let len = rng.range(1, u64::from(BLOCKS - start)) as Block;
        Extent::new(start, len)
    }

    /// S5: on random queues the pump starts the same client operations, in the same order, as
    /// today's, and admits the same fast reads. Chunks 1 up reconcile throughout (their
    /// digests and reads are held); in half the cases chunk 0 serves and resyncs node 4.
    #[test]
    fn client_starts_match_todays_pump() {
        for case in 0..1000u64 {
            let mut rng = Rng::new(case);
            let resync = case % 2 == 0;
            let k = rng.range(2, 4) as usize;
            let max_digest = rng.range(1, u64::from(BLOCKS)) as Block;
            let max_io = rng.range(1, u64::from(BLOCKS)) as Block;
            let mut data: Vec<(Block, Value)> = Vec::new();
            for blk in 0..BLOCKS {
                if rng.pct(60) {
                    data.push((blk, rng.range(1, 99)));
                }
            }
            let pieces = BLOCKS.div_ceil(max_digest) as usize * k;
            let build = |today: bool| {
                let first: &[NodeId] = if resync { &[1, 3, 4] } else { &[1, 3] };
                let mut placement = vec![first];
                placement.extend(std::iter::repeat_n(&[1, 2][..], k));
                let mut b = Bench::with_chunks(&placement, 1);
                if resync {
                    b.out_of_isr(0, 4);
                    for &(blk, v) in &data {
                        b.diverge(1, 0, blk, v);
                        b.diverge(3, 0, blk, v);
                    }
                    b.hold.insert(4, is_resync);
                }
                b.today = today;
                b.max_digest = max_digest;
                b.max_io = max_io;
                // Every digest in flight, and two slots more for the resync.
                b.max_bulk = if resync { pieces + 2 } else { pieces };
                b.hold.insert(1, is_reconcile_off_chunk_0);
                b.hold.insert(2, is_reconcile_off_chunk_0);
                b.restart(2);
                b
            };
            let mut benches = [build(false), build(true)];
            let mut answers: [Vec<String>; 2] = Default::default();
            let mut fast: [Vec<FastRead>; 2] = Default::default();
            for _ in 0..rng.range(10, 60) {
                let chunk = rng.range(0, k as u64) as ChunkIdx;
                let ext = any_extent(&mut rng);
                let roll = rng.range(0, 99);
                let pick = rng.next_u64();
                for (j, b) in benches.iter_mut().enumerate() {
                    match roll {
                        0..=29 => {
                            b.submit(Op::Read { chunk, ext });
                        }
                        30..=54 => {
                            let data = vec![pick % 100; ext.len as usize];
                            b.submit(Op::Write { chunk, ext, data });
                        }
                        55..=69 => {
                            let fr = b.t.try_fast_read(b.now, chunk, ext);
                            answers[j].push(format!("{fr:?}"));
                            fast[j].extend(fr);
                        }
                        70..=79 if !fast[j].is_empty() => {
                            let fr = fast[j].remove(pick as usize % fast[j].len());
                            let ok = b.t.finish_fast_read(b.now, fr, true);
                            answers[j].push(format!("finish {ok}"));
                            b.run();
                        }
                        _ => {
                            if let Some(i) = b.held.iter().position(|h| h.0 == 4) {
                                b.deliver(i);
                            }
                        }
                    }
                }
            }
            for (j, b) in benches.iter_mut().enumerate() {
                for fr in std::mem::take(&mut fast[j]) {
                    let ok = b.t.finish_fast_read(b.now, fr, true);
                    answers[j].push(format!("finish {ok}"));
                    b.run();
                }
                assert!((1..=k).all(|c| !b.serves(c as ChunkIdx)), "case {case}");
            }
            let [a, t] = &benches;
            assert_eq!(a.client_log, t.client_log, "case {case}: client starts");
            assert_eq!(answers[0], answers[1], "case {case}: fast reads");
            assert_eq!(a.done, t.done, "case {case}: results");
        }
    }

    /// S5: of two client operations on overlapping blocks, the one submitted first starts
    /// first, with replies delivered in random order (in order per node) and at random times,
    /// sessions failing on replies of the wrong type, and chunks coming to serve along the
    /// way.
    #[test]
    fn overlapping_client_operations_start_in_queue_order() {
        for case in 0..1000u64 {
            let mut rng = Rng::new(case);
            let nodes: &[NodeId] = if rng.pct(50) { &[1, 2, 3] } else { &[1, 2] };
            let chunks = rng.range(1, 3) as usize;
            let min_isr = rng.range(1, 2) as usize;
            let mut b = Bench::with_chunks(&vec![nodes; chunks], min_isr);
            for c in 0..chunks as ChunkIdx {
                for blk in 0..BLOCKS {
                    if rng.pct(30) {
                        let v = rng.range(1, 99);
                        b.diverge(rng.pick(nodes), c, blk, v);
                    }
                }
            }
            b.max_bulk = rng.range(1, 4) as usize;
            b.max_digest = rng.range(1, u64::from(BLOCKS)) as Block;
            b.max_io = rng.range(1, u64::from(BLOCKS)) as Block;
            b.hold_all(is_any);
            b.restart(rng.pick(nodes));
            let mut ops: Vec<(u64, ChunkIdx, Extent)> = Vec::new();
            for _ in 0..rng.range(20, 100) {
                let roll = rng.range(0, 99);
                let from = rng.pick(nodes);
                match roll {
                    0..=29 => {
                        let chunk = rng.range(0, chunks as u64 - 1) as ChunkIdx;
                        let ext = any_extent(&mut rng);
                        let op = if rng.pct(50) {
                            b.submit(Op::Read { chunk, ext })
                        } else {
                            let v = rng.range(1, 99);
                            b.submit(Op::Write {
                                chunk,
                                ext,
                                data: vec![v; ext.len as usize],
                            })
                        };
                        ops.push((op, chunk, ext));
                    }
                    30..=79 => {
                        if let Some(i) = b.held.iter().position(|h| h.0 == from) {
                            b.deliver(i);
                        }
                    }
                    80..=94 => b.advance(rng.range(1, 400) * MS),
                    _ => {
                        if let Some(i) = b.held.iter().position(|h| h.0 == from) {
                            b.deliver_wrong(i);
                        }
                    }
                }
            }
            b.drain();
            let first = |op: u64| {
                b.client_log
                    .iter()
                    .position(|&o| o == op)
                    .unwrap_or_else(|| panic!("case {case}: op {op} never started"))
            };
            for (i, &(a, ca, xa)) in ops.iter().enumerate() {
                for &(z, cz, xz) in &ops[i + 1..] {
                    if ca == cz && xa.overlaps(&xz) {
                        assert!(
                            first(a) < first(z),
                            "case {case}: op {z} started before op {a}: {:?}",
                            b.client_log
                        );
                    }
                }
            }
        }
    }

    fn holds_isr_change(body: &MetaRequest) -> bool {
        matches!(body, MetaRequest::ChangeIsr { .. })
    }

    fn next_isr_batch(b: &mut Bench) -> (u64, MetaRequest) {
        let (req, body) = b.held_meta.remove(0);
        assert!(b.t.accepts_meta_reply(req));
        let MetaRequest::ChangeIsr { changes, .. } = &body else {
            panic!("not an ISR request");
        };
        assert!(!changes.is_empty());
        assert!(changes.len() <= crate::meta::MAX_CHANGES_PER_REQUEST);
        let unique: BTreeSet<_> = changes.iter().map(|c| c.chunk).collect();
        assert_eq!(unique.len(), changes.len(), "duplicate chunk in a batch");
        (req, body)
    }

    fn apply_isr_batch(b: &mut Bench, req: u64, body: &MetaRequest) -> MetaReply {
        let reply = b.meta.handle(body);
        b.t.on_meta(b.now, req, &reply);
        b.run();
        reply
    }

    fn shrinking_many_chunks(chunks: usize, takeover: bool) -> Bench {
        let placement: Vec<&[NodeId]> = vec![&[1, 2]; chunks];
        let mut b = Bench::with_chunks(&placement, 1);
        b.hold_meta_if = Some(holds_isr_change);
        b.down.insert(2);
        if takeover {
            b.restart(1);
        } else {
            b.t.fail_peer(b.now, 2);
            b.t.tick(b.now);
            b.run();
        }
        b.until("a shrink proposal", |b| !b.held_meta.is_empty());
        b
    }

    /// The audit's 65-chunk peer-loss takeover, plus both sides of every batch boundary.
    /// Committing one batch must leave the other chunks' pending membership untouched.
    #[test]
    fn shrink_after_losing_peer_fits_metadata_rpc_limit() {
        for takeover in [false, true] {
            for chunks in [1, 64, 65, 128, 129] {
                let mut b = shrinking_many_chunks(chunks, takeover);
                let mut committed = BTreeSet::new();
                let mut batches = 0;
                while committed.len() != chunks {
                    let (req, body) = next_isr_batch(&mut b);
                    let MetaRequest::ChangeIsr { changes, .. } = &body else {
                        unreachable!();
                    };
                    assert_eq!(changes.len(), (chunks - committed.len()).min(64));
                    let named: BTreeSet<_> = changes.iter().map(|c| c.chunk).collect();
                    let deferred: Vec<_> =
                        b.t.chunks
                            .iter()
                            .enumerate()
                            .filter(|(i, _)| {
                                !committed.contains(&(*i as u32)) && !named.contains(&(*i as u32))
                            })
                            .map(|(i, c)| (i, c.uncertain.clone(), c.dirty.clone()))
                            .collect();
                    for c in changes {
                        assert!(committed.insert(c.chunk), "chunk committed twice");
                        assert_eq!(c.expected_ver, 0);
                        assert_eq!(c.new_isr, BTreeSet::from([1]));
                    }
                    assert!(matches!(
                        apply_isr_batch(&mut b, req, &body),
                        MetaReply::Applied { .. }
                    ));
                    batches += 1;
                    for (i, uncertain, dirty) in deferred {
                        let c = &b.t.chunks[i];
                        assert_eq!(c.isr_ver, 0, "another batch changed chunk {i}");
                        assert_eq!(c.required(), BTreeSet::from([1, 2]));
                        assert!(c.removing.contains(&2));
                        assert_eq!(c.uncertain, uncertain);
                        assert_eq!(c.dirty, dirty);
                    }
                }
                assert_eq!(batches, chunks.div_ceil(64));
                assert!(b.t.chunks.iter().all(|c| c.isr == BTreeSet::from([1])));
                assert!(
                    b.meta
                        .volume(VOL)
                        .unwrap()
                        .chunks
                        .iter()
                        .all(|c| c.isr_ver == 1)
                );
            }
        }
    }

    /// Disabling the fix reproduces the original counterexample, rather than passing only
    /// because the fixture silently accepts the same oversized request as the old engine.
    #[test]
    fn the_batch_boundary_check_catches_the_unbounded_producer() {
        let mut b = shrinking_many_chunks(65, true);
        let (req, _) = next_isr_batch(&mut b);
        b.t.bugs.unbounded_meta_batch = true;
        b.now += b.t.timing.meta_timeout;
        b.t.tick(b.now);
        b.run();
        assert!(!b.t.accepts_meta_reply(req));
        let (_, MetaRequest::ChangeIsr { changes, .. }) = b.held_meta.remove(0) else {
            panic!("missing retry");
        };
        assert_eq!(changes.len(), 65, "the audit mutation was not exposed");
        assert!(changes.len() > crate::meta::MAX_CHANGES_PER_REQUEST);
        b.deposed_ok = true;
    }

    fn deferred_shrink(early_ack: bool) -> (Bench, u64) {
        let mut b = shrinking_many_chunks(129, false);
        b.t.bugs.ack_before_shrink = early_ack;
        let op = b.write_at(128, 0, 42);
        (b, op)
    }

    #[test]
    fn deferred_shrink_keeps_write_waiting() {
        let (mut b, op) = deferred_shrink(false);
        assert!(!b.done.contains_key(&op));
        for _ in 0..2 {
            let (req, body) = next_isr_batch(&mut b);
            assert!(matches!(
                apply_isr_batch(&mut b, req, &body),
                MetaReply::Applied { .. }
            ));
            assert!(
                !b.done.contains_key(&op),
                "another chunk's batch released the write"
            );
            assert!(b.t.chunks[128].required().contains(&2));
        }
        let (req, body) = next_isr_batch(&mut b);
        assert!(matches!(
            apply_isr_batch(&mut b, req, &body),
            MetaReply::Applied { .. }
        ));
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert_eq!(b.replicas[&1].block(VOL, 128, 0), Some(42));
        assert!(b.t.chunks[128].dirty[&2].contains_block(0));
    }

    #[test]
    fn deferred_shrink_exposes_ack_before_shrink() {
        let (mut b, op) = deferred_shrink(true);
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert!(b.meta.volume(VOL).unwrap().chunks[128].isr.contains(&2));
        assert_ne!(b.replicas[&2].block(VOL, 128, 0), Some(42));
        b.deposed_ok = true;
    }

    fn joining_many_chunks() -> Bench {
        let placement: Vec<&[NodeId]> = vec![&[1, 2]; 65];
        let mut b = Bench::with_chunks(&placement, 1);
        for chunk in 0..65 {
            b.out_of_isr(chunk, 2);
        }
        b.hold_meta_if = Some(holds_isr_change);
        b.restart(1);
        b.until("every joiner waiting for metadata", |b| {
            b.t.chunks.iter().all(|c| c.joining == Some(2))
        });
        assert!(!b.held_meta.is_empty());
        b
    }

    #[test]
    fn deferred_joiner_counts_for_write_and_lease() {
        let mut b = joining_many_chunks();
        b.hold.insert(2, is_write);
        let op = b.write_at(64, 0, 42);
        assert!(!b.done.contains_key(&op));
        assert_eq!(b.t.chunks[64].required(), BTreeSet::from([1, 2]));
        let confirmed = b.t.peers[&2].confirmed_until;
        b.t.peers.get_mut(&2).unwrap().confirmed_until = b.now;
        assert!(
            !b.t.lease_ok(64, b.now),
            "an unconfirmed joiner was omitted from the lease"
        );
        b.t.peers.get_mut(&2).unwrap().confirmed_until = confirmed;
        let (req, body) = next_isr_batch(&mut b);
        assert!(
            matches!(&body, MetaRequest::ChangeIsr { changes, .. } if changes.iter().all(|c| c.chunk != 64))
        );
        apply_isr_batch(&mut b, req, &body);
        assert_eq!(b.t.chunks[64].joining, Some(2));
        assert!(!b.done.contains_key(&op));
        while !b.held_meta.is_empty() {
            let (req, body) = next_isr_batch(&mut b);
            apply_isr_batch(&mut b, req, &body);
        }
        assert_eq!(b.t.chunks[64].joining, None);
        assert!(
            !b.done.contains_key(&op),
            "committing the join is not a write acknowledgement"
        );
        b.hold.clear();
        b.deliver_from(2);
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
    }

    #[test]
    fn deferred_joiner_exposes_late_join() {
        let mut b = joining_many_chunks();
        b.t.bugs.late_join = true;
        b.hold.insert(2, is_write);
        let op = b.write_at(64, 0, 42);
        assert_eq!(b.done.get(&op), Some(&OpResult::Written));
        assert_eq!(b.t.chunks[64].joining, Some(2));
        b.t.peers.get_mut(&2).unwrap().confirmed_until = b.now;
        assert!(
            b.t.lease_ok(64, b.now),
            "late-join mutation was not exposed"
        );
        b.deposed_ok = true;
    }

    #[test]
    fn lost_batch_reply_is_learned_by_refresh() {
        let mut b = shrinking_many_chunks(129, false);
        let (old_req, old_body) = next_isr_batch(&mut b);
        let old_reply = b.meta.handle(&old_body);
        assert!(matches!(old_reply, MetaReply::Applied { .. }));
        b.t.next_refresh = Time::MAX;
        b.advance(b.t.timing.meta_timeout);
        assert!(!b.t.accepts_meta_reply(old_req));
        let (next_req, next_body) = next_isr_batch(&mut b);
        assert!(
            matches!(&next_body, MetaRequest::ChangeIsr { changes, .. } if changes[0].chunk == 64)
        );
        b.t.on_meta(b.now, old_req, &old_reply);
        assert!(
            b.t.accepts_meta_reply(next_req),
            "late reply cleared the next batch"
        );
        assert_eq!(b.t.chunks[0].isr_ver, 0, "late reply was installed");
        b.t.next_refresh = b.now;
        b.t.tick(b.now);
        b.run();
        assert_eq!(
            b.t.chunks[0].isr_ver, 1,
            "refresh did not recover the hidden commit"
        );
        assert!(
            b.t.accepts_meta_reply(next_req),
            "refresh answered a different batch's slot"
        );
        apply_isr_batch(&mut b, next_req, &next_body);
        while !b.held_meta.is_empty() {
            let (req, body) = next_isr_batch(&mut b);
            apply_isr_batch(&mut b, req, &body);
        }
        b.t.next_refresh = b.now;
        b.t.tick(b.now);
        b.run();
        assert!(b.t.chunks.iter().all(|c| c.isr_ver == 1));
        assert!(
            b.meta
                .volume(VOL)
                .unwrap()
                .chunks
                .iter()
                .all(|c| c.isr_ver == 1)
        );
    }

    #[test]
    fn takeover_between_batches_fences_old_owner() {
        let mut b = shrinking_many_chunks(129, false);
        let (req, body) = next_isr_batch(&mut b);
        apply_isr_batch(&mut b, req, &body);
        let (req, body) = next_isr_batch(&mut b);
        let op = b.write_at(128, 0, 42);
        let new_owner = b.meta.handle(&MetaRequest::Attach { vol: VOL, node: 3 });
        assert!(matches!(new_owner, MetaReply::Applied { .. }));
        assert!(matches!(
            apply_isr_batch(&mut b, req, &body),
            MetaReply::Rejected { .. }
        ));
        assert!(b.t.is_deposed());
        assert_eq!(b.done.get(&op), Some(&OpResult::Failed));
        assert!(
            b.meta.volume(VOL).unwrap().chunks[64..]
                .iter()
                .all(|c| c.isr_ver == 0)
        );
        assert!(!b.t.accepts_meta_reply(req));
        b.deposed_ok = true;
    }

    #[test]
    fn round_robin_batches_do_not_starve_tail() {
        let mut b = shrinking_many_chunks(129, false);
        for first in [0, 64] {
            let (req, body) = next_isr_batch(&mut b);
            let MetaRequest::ChangeIsr { changes, epoch, .. } = &body else {
                unreachable!()
            };
            assert_eq!(changes[0].chunk, first);
            // A real competing transaction changes a version but retains the same ISR.
            // Thus every removal remains pending after this whole batch is refused.
            let c = &b.meta.volume(VOL).unwrap().chunks[first as usize];
            let conflict = MetaRequest::ChangeIsr {
                vol: VOL,
                epoch: *epoch,
                changes: vec![IsrChange {
                    chunk: first,
                    expected_ver: c.isr_ver,
                    new_isr: c.isr.clone(),
                    new_replicas: None,
                }],
            };
            assert!(matches!(
                b.meta.handle(&conflict),
                MetaReply::Applied { .. }
            ));
            assert!(matches!(
                apply_isr_batch(&mut b, req, &body),
                MetaReply::Rejected { .. }
            ));
            assert!(b.t.chunks.iter().all(|c| c.removing.contains(&2)));
        }
        let (req, body) = next_isr_batch(&mut b);
        assert!(matches!(&body, MetaRequest::ChangeIsr { changes, .. } if changes[0].chunk == 128));
        apply_isr_batch(&mut b, req, &body);
        assert_eq!(b.t.chunks[128].isr, BTreeSet::from([1]));
        while !b.held_meta.is_empty() {
            let (req, body) = next_isr_batch(&mut b);
            assert!(matches!(
                apply_isr_batch(&mut b, req, &body),
                MetaReply::Applied { .. }
            ));
        }
        assert!(b.t.chunks.iter().all(|c| c.isr == BTreeSet::from([1])));
    }

    fn moving_many_chunks(early_drop: bool) -> Bench {
        let placement: Vec<&[NodeId]> = vec![&[1, 2]; 65];
        let mut b = Bench::with_chunks(&placement, 2);
        b.replicas.insert(3, Replica::with_chunk_size(BLOCKS));
        b.hold_meta_if = Some(holds_isr_change);
        b.hold.insert(3, is_resync);
        b.t.bugs.drop_before_join = early_drop;
        for chunk in 0..65 {
            assert!(matches!(
                b.meta.handle(&MetaRequest::MoveReplica {
                    vol: VOL,
                    chunk,
                    from: 2,
                    to: 3,
                }),
                MetaReply::Applied { .. }
            ));
        }
        b.t.next_refresh = b.now;
        b.t.tick(b.now);
        b.run();
        b.until("move additions proposed", |b| !b.held_meta.is_empty());
        b
    }

    #[test]
    fn deferred_move_drop_waits_for_join() {
        let mut b = moving_many_chunks(false);
        // Commit additions, holding every destination resync acknowledgement.
        while !b.held_meta.is_empty() {
            let (req, body) = next_isr_batch(&mut b);
            assert!(
                matches!(&body, MetaRequest::ChangeIsr { changes, .. } if changes.iter().all(|c| c.new_isr == BTreeSet::from([1, 2]) && c.new_replicas.as_ref().is_some_and(|r| r.contains(&2) && r.contains(&3))))
            );
            apply_isr_batch(&mut b, req, &body);
        }
        assert!(
            b.t.chunks
                .iter()
                .all(|c| c.replicas.contains(&2) && !c.isr.contains(&3))
        );
        b.hold.clear();
        while !b.held.is_empty() {
            b.deliver(0);
        }
        b.until("all move destinations waiting to join", |b| {
            b.t.chunks.iter().all(|c| c.joining == Some(3))
        });
        assert!(b.t.chunks.iter().all(|c| c.drop_replica.is_none()));
        let mut batches = 0;
        while !b.held_meta.is_empty() {
            let (req, body) = next_isr_batch(&mut b);
            let MetaRequest::ChangeIsr { changes, .. } = &body else {
                unreachable!()
            };
            for c in changes {
                if c.new_replicas.as_ref().is_some_and(|r| !r.contains(&2)) {
                    assert!(
                        b.t.chunks[c.chunk as usize].isr.contains(&3),
                        "source dropped before join committed"
                    );
                }
                assert!(c.new_isr.len() >= 2);
            }
            assert!(matches!(
                apply_isr_batch(&mut b, req, &body),
                MetaReply::Applied { .. }
            ));
            batches += 1;
        }
        assert!(batches > 1);
        assert!(
            b.t.chunks
                .iter()
                .all(|c| c.replicas == [1, 3] && c.isr == BTreeSet::from([1, 3]))
        );
    }

    #[test]
    fn deferred_move_exposes_drop_before_join() {
        let mut b = moving_many_chunks(true);
        let (req, body) = next_isr_batch(&mut b);
        apply_isr_batch(&mut b, req, &body);
        while let Some((_, MetaRequest::ChangeIsr { changes, .. })) = b.held_meta.first() {
            if changes
                .iter()
                .any(|c| c.new_replicas.as_ref().is_some_and(|r| !r.contains(&2)))
            {
                assert!(
                    changes
                        .iter()
                        .any(|c| !b.t.chunks[c.chunk as usize].isr.contains(&3))
                );
                b.deposed_ok = true;
                return;
            }
            let (req, body) = next_isr_batch(&mut b);
            apply_isr_batch(&mut b, req, &body);
        }
        panic!("early source-removal mutation was not exposed");
    }

    /// Node `n` has a new, empty store; the chunk still names the old one.
    fn lose_store(b: &mut Bench, n: NodeId) {
        b.deposed_ok = true; // the chunk cannot settle: nothing replaces the store here
        b.t.withhold(n, [0].into());
    }

    fn asked(b: &Bench, n: NodeId, f: Pred) -> usize {
        b.held.iter().filter(|(to, m, _)| *to == n && f(m)).count()
    }

    #[test]
    fn a_lost_store_leaves_the_isr_before_an_unreachable_member() {
        // The replicas with the minimum, and the ISR without the lost store on node 2.
        let cases: [(&[NodeId], usize, &[NodeId]); 2] =
            [(&[2, 3], 1, &[3]), (&[2, 3, 4], 2, &[3, 4])];
        for (replicas, min, left) in cases {
            for lost_first in [true, false] {
                let mut b = Bench::new(replicas, min);
                let now = b.now;
                b.down.insert(3);
                if lost_first {
                    lose_store(&mut b, 2);
                    b.t.fail_peer(now, 3);
                } else {
                    b.t.fail_peer(now, 3);
                    assert_eq!(b.t.chunks[0].removing, [3].into());
                    lose_store(&mut b, 2);
                }
                b.until("without a member", |b| b.isr().len() < replicas.len());
                let left = left.iter().copied().collect();
                assert_eq!(b.isr(), left, "lost first: {lost_first}");
                // A copy that is needed stays while its node is away.
                b.advance(5_000 * MS);
                assert_eq!(b.isr(), left);
            }
        }
    }

    /// A new target of two chunks, both on nodes 2 and 3 or more: node 2 is fenced, and the
    /// removal of the others, which are away, is asked and gets no answer.
    fn takeover_without(replicas: &[NodeId]) -> Bench {
        let mut b = Bench::with_chunks(&[replicas, &[5, 6]], 1);
        b.down.extend(&replicas[1..]);
        b.hold_meta_if = Some(|m| matches!(m, MetaRequest::ChangeIsr { .. }));
        b.restart(2);
        b.until("the removal is asked", |b| !b.held_meta.is_empty());
        b
    }

    #[test]
    fn a_takeover_removal_is_decided_anew_when_a_store_is_lost() {
        for replicas in [&[2, 3][..], &[2, 3, 4]] {
            // The others are still away when the first request is given up, or back already.
            for back in [false, true] {
                let mut b = takeover_without(replicas);
                lose_store(&mut b, 2);
                b.held_meta.clear();
                b.hold_meta_if = None;
                if !back {
                    b.advance(10_000 * MS);
                    assert_eq!(b.isr().len(), replicas.len(), "a copy left the ISR");
                }
                b.down.clear();
                b.until("served from the others", |b| b.serves(0));
                assert_eq!(b.isr(), replicas[1..].iter().copied().collect());
                // Nothing asked in vain held up the other chunk.
                b.down.insert(6);
                b.until("chunk 1 without 6", |b| b.t.chunks[1].isr == [5].into());
            }
        }
    }

    #[test]
    fn a_member_with_a_session_is_kept_before_one_away() {
        let mut b = Bench::new(&[2, 3, 4], 1);
        b.hold_meta_if = Some(|m| matches!(m, MetaRequest::ChangeIsr { .. }));
        b.down.extend([3, 4]);
        let now = b.now;
        b.t.fail_peer(now, 3);
        b.t.fail_peer(now, 4);
        b.advance(10 * MS);
        assert_eq!(b.t.chunks[0].removing, [3, 4].into());
        b.down.remove(&3);
        b.until("3 is back", |b| b.t.session_of(3).is_some());
        lose_store(&mut b, 2);
        b.advance(10 * MS);
        assert_eq!(b.t.chunks[0].removing, [2, 4].into());
    }

    #[test]
    fn a_removal_asked_and_taken_back_blocks_reads_until_a_newer_version() {
        let mut b = Bench::new(&[2, 3], 1);
        b.hold_meta_if = Some(|m| matches!(m, MetaRequest::ChangeIsr { .. }));
        b.down.insert(3);
        let (now, ver) = (b.now, b.t.chunks[0].isr_ver);
        b.t.fail_peer(now, 3);
        b.advance(10 * MS);
        assert_eq!(b.held_meta.len(), 1);
        // 2 loses its store, which takes the removal of 3 back; then its disk returns, and 3.
        lose_store(&mut b, 2);
        b.advance(10 * MS);
        assert_eq!(b.t.chunks[0].removing, [2].into());
        b.t.withhold(2, BTreeSet::new());
        b.down.clear();
        b.until("3 is back", |b| b.t.session_of(3).is_some());
        assert!(
            !b.t.may_read_from(0, 3),
            "the first request may still commit"
        );
        // Its answer is lost; the next request is made on the version it left.
        b.held_meta.clear();
        b.hold_meta_if = None;
        b.until("reads from 3", |b| b.t.may_read_from(0, 3));
        assert!(b.t.chunks[0].isr_ver > ver);
    }

    #[test]
    fn a_takeover_removal_that_committed_unheard_is_learned() {
        let mut b = takeover_without(&[2, 3]);
        b.down.clear();
        b.until("3 is fenced", |b| b.t.chunks[0].fenced.contains(&3));
        // It commits, but its answer is lost; 3 has come back meanwhile.
        let (_, body) = b.held_meta.remove(0);
        assert!(matches!(b.meta.handle(&body), MetaReply::Applied { .. }));
        b.held_meta.clear();
        b.hold_meta_if = None;
        let service = |b: &Bench| b.meta.volume(VOL).unwrap().chunks[0].isr.clone();
        b.until("3 is a member again", |b| {
            b.t.chunks[0].isr_ver > 1 && b.isr() == [2, 3].into()
        });
        assert_eq!(service(&b), [2, 3].into());
    }

    #[test]
    fn reads_go_on_when_every_removal_asked_is_taken_back() {
        let mut b = Bench::new(&[2, 3], 1);
        let ver = b.t.chunks[0].isr_ver;
        b.t.chunks[0].read_blocked = [(2, ver), (3, ver)].into();
        let op = b.read(0);
        assert!(!b.done.contains_key(&op));
        b.until("the read", |b| b.done.contains_key(&op));
        assert_eq!(b.isr(), [2, 3].into());
        assert!(b.t.chunks[0].isr_ver > ver && !b.t.chunks[0].change_pending());
    }

    #[test]
    fn stores_that_are_all_lost_stay_in_the_isr() {
        let mut b = Bench::new(&[2, 3], 1);
        lose_store(&mut b, 2);
        lose_store(&mut b, 3);
        b.advance(5_000 * MS);
        assert_eq!(b.isr(), [2, 3].into(), "either may come back");
    }

    #[test]
    fn a_trimmed_removal_is_not_the_lost_members() {
        let mut b = Bench::new(&[2, 3, 4], 1);
        b.t.withhold(2, [0].into());
        b.deposed_ok = true;
        b.t.chunks[0].removing = [2, 3].into();
        b.t.min_isr = 2;
        b.t.trim_removals(0, None);
        assert_eq!(b.t.chunks[0].removing, [2].into());
    }

    #[test]
    fn a_new_store_is_not_fenced_for_the_lost_one() {
        let mut b = Bench::new(&[1, 2], 1);
        b.hold.insert(2, is_hello);
        b.restart(1);
        lose_store(&mut b, 2);
        b.deliver_from(2);
        assert!(!b.t.chunks[0].fenced.contains(&2));
        assert!(!b.serves(0), "the takeover went on without the old store");
        b.until("serving", |b| b.serves(0));
        assert_eq!(b.isr(), [1].into());
    }

    #[test]
    fn a_fence_of_the_lost_store_does_not_count() {
        let mut b = Bench::new(&[1, 2, 3], 3);
        b.hold.insert(3, is_hello);
        b.restart(1);
        assert!(b.t.chunks[0].fenced.contains(&2));
        lose_store(&mut b, 2);
        b.deliver_from(3);
        b.advance(10 * MS);
        assert!(b.t.chunks[0].phase == Phase::Fencing);
    }

    #[test]
    fn a_new_store_confirms_no_lease_for_the_lost_one() {
        for lost in [false, true] {
            let mut b = Bench::new(&[1, 2], 2);
            if lost {
                lose_store(&mut b, 2);
            }
            b.advance(100 * MS);
            let op = b.read(0);
            assert_eq!(b.done.contains_key(&op), !lost);
        }
    }

    #[test]
    fn a_new_store_is_asked_for_no_digest_or_write_of_the_lost_one() {
        let mut b = Bench::new(&[1, 2], 2);
        b.max_digest = 1;
        b.max_bulk = 1;
        b.hold.insert(2, is_digest);
        b.restart(1);
        assert_eq!(asked(&b, 2, is_digest), 1);
        lose_store(&mut b, 2);
        b.deliver_from(2);
        b.advance(10 * MS);
        assert_eq!(asked(&b, 2, is_digest), 0);

        let mut b = Bench::new(&[1, 2], 2);
        b.hold.insert(2, is_write);
        lose_store(&mut b, 2);
        let op = b.write_at(0, 0, 7);
        b.advance(10 * MS);
        assert_eq!(asked(&b, 2, is_write), 0);
        assert!(!b.done.contains_key(&op), "acknowledged below the minimum");
    }

    #[test]
    fn a_joiner_lost_as_its_join_applies_is_sent_nothing_to_settle() {
        fn is_settle(m: &ToReplica<Vec<Value>>) -> bool {
            matches!(m.body, Request::Settle { .. })
        }
        for lost in [false, true] {
            let mut b = Bench::new(&[1, 2], 1);
            b.out_of_isr(0, 2);
            b.hold.insert(2, is_settle);
            b.hold_meta_if = Some(|m| matches!(m, MetaRequest::ChangeIsr { .. }));
            b.restart(1);
            b.until("a join is asked for", |b| !b.held_meta.is_empty());
            let before = asked(&b, 2, is_settle);
            if lost {
                lose_store(&mut b, 2);
            }
            b.release_meta();
            assert!(b.isr().contains(&2));
            assert_eq!(asked(&b, 2, is_settle) > before, !lost);
        }
    }

    #[test]
    fn a_chunk_with_initial_copies_pending_is_left_out_of_isr_changes() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.deposed_ok = true;
        b.hold_meta = true;
        b.t.set_pending_initial(0, 1);
        b.down.insert(2);
        b.t.fail_peer(b.now, 2);
        b.t.tick(b.now);
        let changes = b.t.take_output().into_iter().find_map(|o| match o {
            Output::Meta {
                body: MetaRequest::ChangeIsr { changes, .. },
                ..
            } => Some(changes),
            _ => None,
        });
        let chunks: Vec<_> = changes.expect("a change").iter().map(|c| c.chunk).collect();
        assert_eq!(chunks, [1]);
    }

    fn summaries(b: &mut Bench) -> Vec<ResyncSummary> {
        let events = b.t.take_events().into_iter();
        events
            .filter_map(|e| match e {
                Event::ResyncSummary(s) => Some(s),
                _ => None,
            })
            .collect()
    }

    /// The figures of the only summary so far, which must be `node`'s: planned, compared, copied
    /// and discarded blocks, joined and dirty chunks, aborted rounds.
    fn summary(b: &mut Bench, node: NodeId) -> [u64; 7] {
        let got = summaries(b);
        let [s] = &got[..] else {
            panic!("not one summary: {got:?}");
        };
        assert_eq!((s.node, s.epoch), (node, b.t.epoch()));
        [
            s.planned,
            s.compared,
            s.copied,
            s.discarded,
            s.joined_chunks,
            s.dirty_chunks,
            s.aborted_rounds,
        ]
    }

    /// Stops node 2 until every chunk's ISR is without it.
    fn stop_node_2(b: &mut Bench) {
        b.down.insert(2);
        b.until("node 2 out of every ISR", |b| {
            b.t.chunks.iter().all(|c| !c.isr.contains(&2))
        });
    }

    fn in_every_isr(b: &Bench, node: NodeId) -> bool {
        b.t.chunks.iter().all(|c| c.isr.contains(&node))
    }

    /// Node 2 out of the ISR of chunk 0, whose blocks 0 and 1 differ there, and a new target.
    /// Its replies that match `hold` are held; each copy is one block.
    fn copying_to_node_2(hold: Pred) -> Bench {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 1);
        b.write(1, 1);
        b.out_of_isr(0, 2);
        b.diverge(1, 0, 0, 7);
        b.diverge(1, 0, 1, 8);
        b.max_io = 1;
        b.hold.insert(2, hold);
        b.restart(1);
        b
    }

    fn totals_of(b: &Bench, node: NodeId) -> (RoundCounts, usize, u64) {
        let t = &b.t.observer.members[&node];
        (t.counts, t.joined.len(), t.aborted)
    }

    /// S1 to S3: the plan is what was written meanwhile, and only what differs is copied. The time
    /// is the target's, from the round's start to the view.
    #[test]
    fn a_member_of_this_target_is_summarized_with_a_dirty_plan() {
        let mut b = Bench::new(&[1, 2], 1);
        for (block, v) in [(0, 1), (1, 1), (2, 5)] {
            b.write(block, v);
        }
        stop_node_2(&mut b);
        b.write(1, 2);
        b.write(2, 5);
        b.hold.insert(2, is_copy);
        b.down.clear();
        b.until("a copy", |b| !b.held.is_empty());
        let started = b.t.observer.rounds[0].as_ref().unwrap().started;
        assert_eq!(started, b.now);
        b.advance(30 * MS);
        assert_eq!(summaries(&mut b), []);
        b.hold.clear();
        b.deliver(0);
        assert!(b.isr().contains(&2));
        assert_eq!(
            summaries(&mut b),
            [ResyncSummary {
                node: 2,
                epoch: b.t.epoch(),
                planned: 2,
                compared: 2,
                copied: 1,
                discarded: 0,
                joined_chunks: 1,
                dirty_chunks: 1,
                aborted_rounds: 0,
                elapsed_us: 30 * MS,
            }]
        );
        // The totals start again: a second absence, without a write, has a plan with no block.
        stop_node_2(&mut b);
        b.advance(SEC);
        b.down.clear();
        b.until("node 2 back", |b| b.isr().contains(&2));
        assert_eq!(summary(&mut b, 2), [0, 0, 0, 0, 1, 1, 0]);
        b.advance(5 * SEC);
        assert_eq!(summaries(&mut b), []);
    }

    /// S1: a target that knows nothing of the member plans the whole chunk, compares what the
    /// source maps and discards the rest.
    #[test]
    fn a_new_target_is_summarized_with_a_whole_plan() {
        let mut b = Bench::new(&[1, 2], 1);
        b.write(0, 1);
        b.write(2, 1);
        b.out_of_isr(0, 2);
        b.diverge(1, 0, 2, 7);
        b.restart(1);
        b.until("node 2 back", |b| b.isr().contains(&2));
        assert_eq!(summary(&mut b, 2), [4, 2, 1, 2, 1, 0, 0]);
    }

    /// S1, S2: of the aborted round, what was acknowledged counts, once; the next round's work
    /// adds to it.
    #[test]
    fn an_aborted_round_counts_what_was_acknowledged() {
        let mut b = copying_to_node_2(is_copy);
        assert_eq!(b.held.len(), 2);
        let (_, _, first) = b.held[0].clone();
        let (_, _, second) = b.held[1].clone();
        b.deliver(0);
        b.t.on_reply(b.now, 2, &first);
        b.deliver_wrong(0);
        assert!(b.t.chunks[0].resync.is_none(), "the round is aborted");
        // Too late: its session is gone.
        b.t.on_reply(b.now, 2, &second);
        let counts = RoundCounts {
            planned: 4,
            compared: 2,
            copied: 1,
            discarded: 2,
        };
        assert_eq!(totals_of(&b, 2), (counts, 0, 1));
        assert_eq!(summaries(&mut b), []);
        b.hold.clear();
        b.until("node 2 back", |b| b.isr().contains(&2));
        // The member had done the second copy, though it was not heard.
        assert_eq!(summary(&mut b, 2), [8, 4, 1, 4, 1, 0, 1]);
    }

    /// Settled 2: a comparison that a failed source session sends back counts once, when both
    /// digests are in.
    #[test]
    fn a_comparison_asked_twice_counts_once() {
        // With a minimum of 2, node 1 stays a source when its session fails.
        let mut b = Bench::with_chunks(&[&[1, 3, 4]], 2);
        b.out_of_isr(0, 4);
        b.diverge(1, 0, 0, 7);
        b.diverge(3, 0, 0, 7);
        b.hold.insert(TARGET, is_mapped);
        b.restart(3);
        b.until("the reconciliation done", |b| !b.held.is_empty());
        b.hold.insert(TARGET, is_digest);
        b.deliver_from(TARGET);
        let compared = |b: &Bench| b.t.observer.rounds[0].as_ref().unwrap().counts.compared;
        assert_eq!(compared(&b), 0, "one digest of two");
        let round = b.t.chunks[0].resync.as_ref().unwrap().round;
        b.hold.insert(4, is_copy);
        let i = b.held_from(TARGET, is_digest);
        b.deliver_wrong(i);
        assert_eq!(b.t.chunks[0].resync.as_ref().unwrap().round, round);
        assert_eq!(compared(&b), 1);
        b.hold.clear();
        b.deliver(0);
        b.until("node 4 back", |b| b.isr().contains(&4));
        let s = summaries(&mut b);
        let s = s.iter().find(|s| s.node == 4).unwrap();
        assert_eq!((s.compared, s.copied, s.aborted_rounds), (1, 1, 0));
    }

    /// S1: a copy counts whole, though the member's filter kept a live write from it.
    #[test]
    fn a_copy_over_a_live_write_counts_whole() {
        let mut b = copying_to_node_2(is_digest);
        b.t.max_io = 4;
        b.write(0, 42);
        b.hold.insert(1, is_read);
        b.deliver(0);
        // The copy's data is from before this write, which the member has already.
        b.write(1, 43);
        b.hold.clear();
        b.deliver_from(1);
        b.until("node 2 back", |b| b.isr().contains(&2));
        assert_eq!(b.replicas[&2].block(VOL, 0, 1), Some(43));
        assert_eq!(summary(&mut b, 2), [4, 2, 2, 2, 1, 0, 0]);
    }

    /// S3: one summary, once the last chunk's join commits; none while it is proposed.
    #[test]
    fn a_member_is_summarized_after_its_last_join() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        stop_node_2(&mut b);
        b.write_at(0, 0, 1);
        b.write_at(1, 0, 2);
        b.write_at(1, 1, 2);
        b.hold.insert(
            2,
            |m| matches!(m.body, Request::Copy { chunk, .. } if chunk == 1),
        );
        b.down.clear();
        b.until("chunk 0 joined", |b| b.t.chunks[0].isr.contains(&2));
        assert_eq!(summaries(&mut b), []);
        b.hold.clear();
        b.hold_meta_if = Some(holds_isr_change);
        b.deliver(0);
        assert_eq!(b.t.chunks[1].joining, Some(2));
        b.advance(10 * MS);
        assert_eq!(summaries(&mut b), [], "the join is only proposed");
        b.hold_meta_if = None;
        b.release_meta();
        assert!(in_every_isr(&b, 2));
        assert_eq!(summary(&mut b, 2), [3, 3, 3, 0, 2, 2, 0]);
        assert!(b.t.observer.members.is_empty());
    }

    /// S3: the time runs from the first round to start, though a later one ends before it.
    #[test]
    fn the_time_runs_from_the_first_round_to_start() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.out_of_isr(0, 2);
        b.diverge(1, 0, 0, 7);
        b.hold.insert(2, is_copy);
        b.restart(1);
        let first = b.t.observer.rounds[0].as_ref().unwrap().started;
        b.advance(20 * MS);
        b.out_of_isr(1, 2);
        let view = b.meta.volume(VOL).unwrap().clone();
        b.t.apply_view(b.now, &view);
        b.advance(20 * MS);
        assert!(b.t.chunks[1].isr.contains(&2));
        assert!(b.t.observer.members[&2].since > first);
        b.hold.clear();
        b.deliver(0);
        assert!(in_every_isr(&b, 2));
        assert_eq!(summaries(&mut b)[0].elapsed_us, b.now - first);
    }

    /// S2: a chunk that joins twice before the summary counts once, by its last round's plan.
    #[test]
    fn a_chunk_that_joins_twice_counts_once_by_its_last_plan() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.write_at(1, 0, 2);
        b.out_of_isr(0, 2);
        b.out_of_isr(1, 2);
        b.hold.insert(2, is_digest);
        b.restart(1);
        b.until("chunk 0 joined", |b| b.t.chunks[0].isr.contains(&2));
        stop_node_2(&mut b);
        b.held.clear();
        b.hold.clear();
        b.down.clear();
        b.until("node 2 back", |b| in_every_isr(b, 2));
        assert_eq!(summary(&mut b, 2)[4..], [2, 1, 1]);
    }

    /// S2: a round aborted after the chunk joined is its last one: its plan is what counts.
    #[test]
    fn an_aborted_round_after_a_join_is_the_chunks_last_plan() {
        use ResyncPlan::{Dirty, Whole};
        let mut o = ResyncObserver::new(1);
        for (plan, joined, last) in [
            (Whole, false, None),
            (Dirty, true, Some(Dirty)),
            (Whole, false, Some(Whole)),
        ] {
            o.rounds[0] = Some(ResyncRound {
                plan,
                ..ResyncRound::with(RoundCounts::default(), None)
            });
            o.close(0, 0, joined);
            assert_eq!(o.members[&0].joined.get(&0).copied(), last);
        }
        assert_eq!(o.members[&0].aborted, 2);
    }

    /// S3: a move's destination is a member like any other. Its source, out of the ISR, is no
    /// longer waited for once the move removes it.
    #[test]
    fn a_move_summarizes_its_destination_and_its_source() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.write_at(0, 0, 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        stop_node_2(&mut b);
        b.write_at(1, 0, 1);
        b.hold.insert(3, is_copy);
        b.request_move(2, 3);
        b.until("a copy to node 3", |b| !b.held.is_empty());
        b.down.clear();
        b.until("node 2 in chunk 1's ISR", |b| {
            b.t.chunks[1].isr.contains(&2)
        });
        assert!(b.t.chunks[0].replicas.contains(&2));
        b.advance(10 * MS);
        assert_eq!(summaries(&mut b), []);
        b.hold.clear();
        b.deliver(0);
        b.until("the move done", |b| b.t.chunks[0].replicas == [1, 3]);
        let got = summaries(&mut b);
        let figures: Vec<_> = got
            .iter()
            .map(|s| (s.node, s.planned, s.copied, s.joined_chunks, s.dirty_chunks))
            .collect();
        assert_eq!(figures, [(3, 4, 1, 1, 0), (2, 1, 1, 1, 1)]);
    }

    /// S3: a member that holds nothing after a view gets no summary, and counts from zero when it
    /// is back.
    #[test]
    fn a_member_that_holds_nothing_loses_its_totals() {
        let mut b = copying_to_node_2(is_copy);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.down.insert(2);
        b.until("the round aborted", |b| {
            b.t.observer.members.contains_key(&2)
        });
        b.held.clear();
        b.hold.clear();
        b.request_move(2, 3);
        b.until("the move done", |b| b.t.chunks[0].replicas == [1, 3]);
        assert!(b.t.observer.members.is_empty());
        assert_eq!(summary(&mut b, 3)[4..], [1, 0, 0]);
        b.replicas.get_mut(&2).unwrap().remove_chunk(VOL, 0);
        b.down.clear();
        b.advance(SEC);
        b.request_move(3, 2);
        let back = b.now;
        b.until("node 2 back", |b| b.isr().contains(&2));
        let s = summaries(&mut b).remove(0);
        assert_eq!((s.node, s.planned, s.aborted_rounds), (2, 4, 0));
        assert!(s.elapsed_us <= b.now - back);
    }

    /// Settled 1: a member's new store ends its round, running or finished, as aborted, once.
    #[test]
    fn a_replaced_store_aborts_its_round_once() {
        let mut b = copying_to_node_2(is_copy);
        b.t.require_full_copy(0, 2);
        b.t.require_full_copy(0, 2);
        assert_eq!(totals_of(&b, 2).2, 1);
        b.held.clear();
        b.hold.clear();
        b.hold_meta_if = Some(holds_isr_change);
        b.until("the join proposed", |b| b.t.chunks[0].joining == Some(2));
        assert_eq!(totals_of(&b, 2).2, 1, "a finished round is still open");
        b.t.require_full_copy(0, 2);
        b.t.require_full_copy(0, 2);
        assert_eq!((totals_of(&b, 2).1, totals_of(&b, 2).2), (0, 2));
        // The proposal is lost.
        b.held_meta.clear();
        b.hold_meta_if = None;
        b.until("node 2 back", |b| b.isr().contains(&2));
        assert_eq!(summary(&mut b, 2)[4..], [1, 0, 2]);
    }

    /// Settled 1: a finished round whose join a view undoes, its store being lost, is aborted.
    #[test]
    fn a_join_that_a_view_undoes_is_an_aborted_round() {
        let mut b = Bench::new(&[1, 2], 1);
        b.out_of_isr(0, 2);
        b.hold_meta_if = Some(holds_isr_change);
        b.restart(1);
        b.until("the join proposed", |b| !b.held_meta.is_empty());
        b.held_meta.clear();
        b.hold_meta_if = None;
        b.t.withhold(2, [0].into());
        b.until("the join undone", |b| b.t.chunks[0].joining.is_none());
        assert_eq!((totals_of(&b, 2).1, totals_of(&b, 2).2), (0, 1));
        b.t.withhold(2, BTreeSet::new());
        b.until("node 2 back", |b| b.isr().contains(&2));
        assert_eq!(summary(&mut b, 2)[4..], [1, 0, 1]);
    }

    /// A view that removes the member's replica ends its round there as aborted, running or
    /// finished.
    #[test]
    fn a_removed_replica_aborts_its_round() {
        for finished in [false, true] {
            let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
            b.deposed_ok = true;
            b.write_at(0, 0, 1);
            b.out_of_isr(0, 2);
            b.out_of_isr(1, 2);
            if !finished {
                b.hold.insert(2, is_digest);
            }
            b.hold_meta_if = Some(holds_isr_change);
            b.restart(1);
            b.until("the round under way", |b| {
                (b.t.chunks[0].joining == Some(2)) == finished && b.t.observer.rounds[0].is_some()
            });
            let mut view = b.meta.volume(VOL).unwrap().clone();
            view.chunks[0].replicas = vec![1];
            view.chunks[0].isr_ver += 1;
            b.t.apply_view(b.now, &view);
            assert_eq!((totals_of(&b, 2).1, totals_of(&b, 2).2), (0, 1));
            assert_eq!(b.t.observer.rounds[0], None);
        }
    }

    /// S5: a target that is deposed reports nothing, not even a summary not taken yet, and the
    /// next one counts from its own start.
    #[test]
    fn a_deposed_target_reports_no_summary() {
        // While a round copies, once its join is proposed, and once the summary is queued.
        for stage in 0..3 {
            let mut b = copying_to_node_2(is_copy);
            if stage > 0 {
                b.hold.clear();
                b.hold_meta_if = (stage == 1).then_some(holds_isr_change);
                b.deliver(0);
                b.deliver(0);
                assert_eq!(b.isr().contains(&2), stage == 2);
            }
            let queued = |e: &Event| matches!(e, Event::ResyncSummary(_));
            assert_eq!(b.t.events.iter().any(queued), stage == 2);
            b.t.depose_checked();
            assert_eq!(b.t.take_events(), []);
            b.hold.clear();
            b.hold_meta_if = None;
            b.restart(1);
            b.until("node 2 in the ISR", |b| b.isr().contains(&2));
            if stage == 2 {
                assert_eq!(summaries(&mut b), []);
            } else {
                assert_eq!(summary(&mut b, 2), [4, 2, 0, 2, 1, 0, 0]);
            }
        }
    }

    /// A target on node 1, driven by hand, whose chunks 0 and 1 are on node 2 too. `new`: chunk 0
    /// moves from node 2 to node 3, its drop of node 2 sent and not answered, with a write of the
    /// chunk in flight.
    struct Dropping {
        t: Target<Vec<Value>>,
        members: crate::replacement::Membership,
        now: Time,
        /// The last request for an ISR change, and what it asks.
        req: u64,
        asked: Vec<IsrChange>,
        /// Requests that match are not answered.
        hold: HoldFrom,
        held: Vec<(NodeId, ToReplica<Vec<Value>>)>,
        done: Vec<(u64, OpResult<Vec<Value>>)>,
        /// The sources of a resync hold data in every block, or in none.
        mapped: bool,
    }

    type HoldFrom = fn(NodeId, &ToReplica<Vec<Value>>) -> bool;

    fn store_of(n: NodeId) -> ReplicaRef {
        ReplicaRef::new(n, [n as u8; 16])
    }

    fn row_of(replicas: &[NodeId], isr: &[NodeId]) -> crate::replacement::Row {
        crate::replacement::Row {
            replicas: replicas.iter().map(|&n| store_of(n)).collect(),
            isr: isr.iter().map(|&n| store_of(n)).collect(),
            ..Default::default()
        }
    }

    impl Dropping {
        fn new() -> Self {
            let mut row = row_of(&[1, 2, 3, 4], &[1, 2, 3, 4]);
            row.moving = Some(crate::replacement::Move {
                from: store_of(2),
                to: store_of(3),
                operation: [7; 16],
                replacement: false,
            });
            let hold = |n, m: &_| n == 2 && is_write(m);
            let mut d = Self::placed(row, &[], true, hold);
            d.collect();
            assert!(d.req > 0, "no drop: {}", d.t.describe());
            d.submit(1, true);
            d
        }

        /// Chunk 0's row, and the blocks of it that every member reports as uncertain.
        fn placed(
            row: crate::replacement::Row,
            uncertain: &[Extent],
            mapped: bool,
            hold: HoldFrom,
        ) -> Self {
            let rows = vec![row, row_of(&[2, 3], &[2, 3])];
            let members = crate::replacement::Membership::new(rows);
            let t = Target::new(TARGET, VOL, &view_of(&members), Timing::default(), 1, 7);
            let mut d = Self {
                t,
                members,
                now: 10,
                req: 0,
                asked: Vec::new(),
                hold,
                held: Vec::new(),
                done: Vec::new(),
                mapped,
            };
            for out in d.t.take_output() {
                let Output::Send { to, msg } = out else {
                    continue;
                };
                let Request::Hello { chunks } = &msg.body else {
                    panic!("{msg:?}");
                };
                let of = |c| if c == 0 { uncertain.to_vec() } else { vec![] };
                let uncertain = chunks.iter().map(|&c| (c, of(c))).collect();
                answer_opening(&mut d.t, to, &msg, Response::Fenced { uncertain });
            }
            d
        }

        /// A write or a read of the first block of chunk 0.
        fn submit(&mut self, id: u64, write: bool) {
            let (chunk, ext) = (0, Extent::new(0, 1));
            let data = vec![5];
            let op = match write {
                true => Op::Write { chunk, ext, data },
                false => Op::Read { chunk, ext },
            };
            self.t.submit(self.now, id, op);
            self.collect();
        }

        /// Sends the changes the target decided on, and answers what is not held.
        fn collect(&mut self) {
            loop {
                let out = self.t.take_output();
                if out.is_empty() {
                    return;
                }
                for o in out {
                    match o {
                        Output::Meta {
                            req,
                            body: MetaRequest::ChangeIsr { changes, .. },
                        } => {
                            let named = self.names(&changes);
                            assert_eq!(named.len(), changes.len(), "{changes:?}");
                            self.t.proposed(req, self.members.proposals(3, &named));
                            (self.req, self.asked) = (req, changes);
                        }
                        Output::Send { to, msg } if (self.hold)(to, &msg) => {
                            self.held.push((to, msg));
                        }
                        Output::Send { to, msg } => {
                            let body = match &msg.body {
                                Request::Hello { .. } => continue,
                                Request::Read { ext, .. } => {
                                    Response::Data(vec![5; ext.len as usize])
                                }
                                Request::Mapped { ext, .. } if self.mapped => {
                                    Response::Mapped(vec![*ext])
                                }
                                Request::Mapped { .. } => Response::Mapped(vec![]),
                                // No two nodes agree.
                                Request::Digest { ext, .. } => {
                                    Response::Digests(vec![Some(to); ext.len as usize])
                                }
                                _ => Response::Ok,
                            };
                            self.reply(to, &msg, body);
                        }
                        Output::Done { op, result } => self.done.push((op, result)),
                        Output::Meta { .. } => {}
                    }
                }
            }
        }

        fn reply(&mut self, from: NodeId, m: &ToReplica<Vec<Value>>, body: Response<Vec<Value>>) {
            let reply = FromReplica {
                vol: VOL,
                epoch: m.epoch,
                session: m.session,
                req: m.req,
                body,
            };
            self.t.on_reply(self.now, from, &reply);
        }

        /// The record that the drop of node `n` from chunk 0 makes.
        fn without(&self, n: NodeId) -> ChunkRecord {
            let row = &self.members.rows()[0];
            let left = |refs: &[ReplicaRef]| refs.iter().copied().filter(|r| r.node != n).collect();
            ChunkRecord {
                epoch: 3,
                isr_ver: row.version + 1,
                replicas: left(&row.replicas),
                isr: left(&row.isr),
            }
        }

        fn dropped(&self) -> ChunkRecord {
            self.without(2)
        }

        /// The metadata service makes the record, and the target's driver learns of it.
        fn commit(&mut self, record: &ChunkRecord) {
            let row = crate::replacement::Row {
                replicas: record.replicas.iter().copied().collect(),
                isr: record.isr.iter().copied().collect(),
                version: record.isr_ver,
                ..Default::default()
            };
            assert_eq!(self.members.merge(0, row), None);
        }

        /// Whether the service accepts the change of chunk 0 that was asked for last.
        fn accepts(&self) -> bool {
            let changes: Vec<_> = self
                .asked
                .iter()
                .filter(|c| c.chunk == 0)
                .cloned()
                .collect();
            let named = self.names(&changes);
            crate::meta::accepts_change(&self.members.rows()[0], &named[0])
        }

        /// The changes as the driver names them. A lost store has a new one in its place.
        fn names(&self, changes: &[IsrChange]) -> Vec<crate::replacement::Change> {
            let now = |n| match self.t.lost(0, n) {
                true => [n as u8 + 100; 16],
                false => store_of(n).store,
            };
            self.members.name_changes(changes, |n| Some(now(n)))
        }

        /// The service answers request `req`, with the rows as the driver has them.
        fn answer(&mut self, req: u64, applied: bool) {
            let (vol, view) = (VOL, view_of(&self.members));
            let reply = match applied {
                true => MetaReply::Applied { vol, view },
                false => MetaReply::Rejected { vol, view },
            };
            self.t.on_meta(self.now, req, &reply);
        }

        /// The pending request for a change times out, and is sent again.
        fn time_out(&mut self) {
            let old = self.req;
            self.now += Timing::default().meta_timeout;
            self.t.tick(self.now);
            self.collect();
            assert!(self.req > old, "not sent again");
        }

        /// Node 2 answers the first request held from it.
        fn not_held(&mut self, sender: ReplicaRef, record: Option<ChunkRecord>) -> Vec<Event> {
            let first = self.held.iter().position(|(n, _)| *n == 2);
            let (_, m) = self.held.remove(first.expect("a request to node 2"));
            let body = Response::NotHeld {
                chunk: 0,
                sender,
                record,
            };
            self.reply(2, &m, body);
            let mut events = self.t.take_events();
            events.retain(|e| !matches!(e, Event::ResyncSummary(_)));
            events
        }

        fn assert_adopted(&mut self, why: &str) {
            let (session, record) = (self.t.session_of(2), self.dropped());
            let events = self.not_held(store_of(2), Some(record.clone()));
            let adopted = Event::Adopted {
                node: 2,
                chunk: 0,
                record,
            };
            assert_eq!(events, [adopted], "{why}");
            assert_eq!(self.t.session_of(2), session, "{why}: the session stays");
            assert_eq!(self.t.chunks[0].replicas, [1, 3, 4], "{why}");
            assert_eq!(self.t.chunks[0].moving, None, "{why}");
            self.collect();
            assert_eq!(self.done, [(1, OpResult::Written)], "{why}");
        }

        fn assert_refused(mut self, sender: ReplicaRef, record: Option<ChunkRecord>, why: &str) {
            let events = self.not_held(sender, record);
            assert!(
                matches!(events[..], [Event::SessionFailed { node: 2, .. }]),
                "{why}: {events:?}"
            );
            assert_eq!(self.t.chunks[0].replicas, [1, 2, 3, 4], "{why}");
        }

        /// Another change of chunk 0, sent as request `req`: it drops `dropped`, and leaves out
        /// `out` too.
        fn propose(&mut self, req: u64, dropped: NodeId, out: &[NodeId]) {
            let mut record = self.without(dropped);
            record.isr.retain(|r| !out.contains(&r.node));
            let leaves = out.iter().copied().chain([dropped]).map(store_of);
            let isr = &self.members.rows()[0].isr;
            let proposal = Proposal {
                chunk: 0,
                record,
                drops: [store_of(dropped)].into(),
                leaves: leaves.filter(|r| isr.contains(r)).collect(),
            };
            self.t.proposed(req, vec![proposal]);
        }
    }

    fn view_of(members: &crate::replacement::Membership) -> VolumeMeta {
        VolumeMeta {
            epoch: 3,
            target: Some(TARGET),
            hold: Hold::Unmarked,
            min_isr: 1,
            blocks_per_chunk: BLOCKS,
            chunks: members.rows().iter().map(|r| r.view()).collect(),
        }
    }

    /// Only a drop of the sender that is still open is adopted (docs/issues/13, S18).
    #[test]
    fn a_not_held_record_is_adopted_only_if_it_is_the_open_drop_of_its_sender() {
        Dropping::new().assert_adopted("the drop");
        let d = Dropping::new();
        let record = d.dropped();
        d.assert_refused(store_of(2), None, "no record");
        Dropping::new().assert_refused(
            ReplicaRef::new(2, [9; 16]),
            Some(record.clone()),
            "another store of the node",
        );
        for (why, change) in [
            ("epoch", (|r| r.epoch = 4) as fn(&mut ChunkRecord)),
            ("version", |r| r.isr_ver = 2),
            ("ISR", |r| r.isr = [store_of(1)].into()),
            ("replicas", |r| r.replicas.extend([store_of(2)])),
        ] {
            let mut other = record.clone();
            change(&mut other);
            Dropping::new().assert_refused(store_of(2), Some(other), why);
        }
        // It would shrink the ISR by a member that did not answer.
        let mut d = Dropping::new();
        d.propose(90, 2, &[4]);
        let (open, _) = d.t.known_proposals(0);
        let both = open[1].record.clone();
        d.assert_refused(store_of(2), Some(both), "another member");
        // Node 2 answers in the name of node 3, whose drop is open.
        let mut d = Dropping::new();
        d.propose(90, 3, &[]);
        let other = d.without(3);
        d.assert_refused(store_of(3), Some(other), "another node");
    }

    #[test]
    fn a_proposal_closes_once_it_is_answered_given_up_or_pushed_out() {
        let mut d = Dropping::new();
        let (req, record) = (d.req, d.dropped());
        d.answer(req, false);
        d.assert_refused(store_of(2), Some(record.clone()), "refused by the service");

        let mut d = Dropping::new();
        d.t.chunks[0].cancel_step();
        d.assert_refused(store_of(2), Some(record.clone()), "given up");

        // An answer to a request that timed out is not one to its successor.
        let mut d = Dropping::new();
        let old = d.req;
        d.time_out();
        d.answer(old, false);
        d.assert_adopted("sent again");
        // The answer to the successor closes the drop that both carried.
        let mut d = Dropping::new();
        d.time_out();
        d.answer(d.req, false);
        d.assert_refused(store_of(2), Some(record.clone()), "refused when sent again");

        // Three others beside it, the same ones again, then a fourth.
        let mut d = Dropping::new();
        for req in 90..96 {
            d.propose(req, 2, [&[1], &[3], &[4]][req as usize % 3]);
        }
        d.assert_adopted("the first of four");
        let mut d = Dropping::new();
        for (req, out) in (90..).zip([&[1][..], &[3], &[4], &[3, 4]]) {
            d.propose(req, 2, out);
        }
        d.assert_refused(store_of(2), Some(record), "the first of five");
    }

    #[test]
    fn a_not_held_after_the_view_learned_of_the_drop_keeps_the_session() {
        let mut d = Dropping::new();
        let (session, record) = (d.t.session_of(2), d.dropped());
        d.commit(&record);
        d.answer(d.req, true);
        assert!(d.t.known_proposals(0).0.is_empty());
        assert_eq!(d.not_held(store_of(2), Some(record)), []);
        assert_eq!(d.t.session_of(2), session);
    }

    /// Every other kind of request gets its slot and its lock back and is tried on another
    /// member, or its round starts again, whether the view learned of the drop first or the
    /// target adopts it.
    #[test]
    fn work_that_is_answered_not_held_goes_on_without_the_sender() {
        struct Case {
            what: &'static str,
            isr: &'static [NodeId],
            uncertain: &'static [Extent],
            mapped: bool,
            hold: HoldFrom,
            /// Once everything else is answered.
            ends: fn(&Dropping) -> bool,
        }
        const BLOCK: &[Extent] = &[Extent { start: 0, len: 1 }];
        let joins = |d: &Dropping| d.t.chunks[0].joining == Some(4);
        let left_alone = |d: &Dropping| {
            let c = &d.t.chunks[0];
            c.resync.is_none() && c.joining.is_none()
        };
        let cases = [
            Case {
                what: "a client read",
                isr: &[2, 3, 4],
                uncertain: &[],
                mapped: true,
                hold: |n, m| n == 2 && is_read(m),
                ends: |d| d.done == [(1, OpResult::Read(vec![5]))],
            },
            Case {
                what: "a reconciliation digest",
                isr: &[2, 3, 4],
                uncertain: BLOCK,
                mapped: true,
                hold: |n, m| n == 2 && is_digest(m),
                ends: |d| d.t.chunks[0].phase == Phase::Ready,
            },
            Case {
                what: "a mapped probe",
                isr: &[2, 3],
                uncertain: &[],
                mapped: true,
                hold: |n, m| n == 2 && is_mapped(m),
                ends: joins,
            },
            Case {
                what: "a resync digest",
                isr: &[2, 3],
                uncertain: &[],
                mapped: true,
                hold: |n, m| n == 2 && is_digest(m),
                ends: joins,
            },
            Case {
                what: "a copy",
                isr: &[3, 4],
                uncertain: &[],
                mapped: true,
                hold: |n, m| n == 2 && is_copy(m),
                ends: left_alone,
            },
            Case {
                what: "a discard",
                isr: &[3, 4],
                uncertain: &[],
                mapped: false,
                hold: |n, m| n == 2 && is_discard(m),
                ends: left_alone,
            },
        ];
        for (case, adopt) in cases.iter().flat_map(|c| [(c, false), (c, true)]) {
            let why = format!("{}, adopted: {adopt}", case.what);
            let row = row_of(&[2, 3, 4], case.isr);
            let mut d = Dropping::placed(row, case.uncertain, case.mapped, case.hold);
            d.collect();
            if d.held.is_empty() {
                d.submit(1, false);
            }
            let (session, record) = (d.t.session_of(2), d.dropped());
            assert!(session.is_some(), "{why}");
            if adopt {
                d.propose(90, 2, &[]);
            } else {
                d.commit(&record);
                d.t.apply_view(d.now, &view_of(&d.members));
            }
            let events = d.not_held(store_of(2), Some(record));
            let adopted = matches!(events[..], [Event::Adopted { .. }]);
            assert!(adopted == adopt && events.len() < 2, "{why}: {events:?}");
            assert_eq!(d.t.session_of(2), session, "{why}");
            while d.held.iter().any(|(n, _)| *n == 2) {
                assert_eq!(d.not_held(store_of(2), None), [], "{why}");
            }
            d.hold = |_, _| false;
            d.collect();
            assert!((case.ends)(&d), "{why}: {}", d.t.describe());
            assert_eq!(d.t.bulk, 0, "{why}");
            assert!(d.t.reads.is_empty() && d.t.digests.is_empty(), "{why}");
            assert_eq!(d.t.chunks[0].locks, ExtentSet::new(), "{why}");
        }
    }

    /// The work of a digest that another member's failure retired is queued already.
    #[test]
    fn a_not_held_for_a_retired_digest_keeps_the_session() {
        let row = row_of(&[2, 3], &[2, 3]);
        let mut d = Dropping::placed(row, &[Extent::new(0, 1)], true, |_, m| is_digest(m));
        d.collect();
        assert_eq!(d.held.len(), 2);
        d.t.fail_peer(d.now, 3);
        assert!(d.t.digests.is_empty());
        let session = d.t.session_of(2);
        assert_eq!(d.not_held(store_of(2), None), []);
        assert!(session.is_some());
        assert_eq!(d.t.session_of(2), session);
    }

    /// Node 2 quotes the drop before it is committed: the target goes on without it, and has the
    /// drop made before anything else (docs/issues/13, S18).
    #[test]
    fn an_adopted_drop_is_sent_until_a_view_settles_it() {
        let ask = |d: &Dropping| {
            let [change] = &d.asked[..] else {
                panic!("{:?}", d.asked);
            };
            let replicas = change.new_replicas.clone();
            (change.expected_ver, replicas, change.new_isr.clone())
        };
        let drop = (0, Some(vec![1, 3, 4]), BTreeSet::from([1, 3, 4]));
        let mut d = Dropping::new();
        d.assert_adopted("early");
        // Another member fails meanwhile, and a read from before the drop arrives.
        d.t.fail_peer(d.now, 4);
        d.t.apply_view(d.now, &view_of(&d.members));
        assert_eq!(d.t.chunks[0].replicas, [1, 3, 4], "node 2 is not back");
        d.time_out();
        assert_eq!(ask(&d), drop);
        d.t.take_events();
        d.commit(&d.dropped());
        d.answer(d.req, true);
        let events = d.t.take_events();
        let lied = |e: &Event| {
            matches!(
                e,
                Event::Suspect {
                    node: 2,
                    chunk: 0,
                    ..
                }
            )
        };
        assert_eq!(events.iter().filter(|e| lied(e)).count(), 1, "{events:?}");
        d.collect();
        assert_eq!(ask(&d), (1, None, BTreeSet::from([1, 3])));

        // It was committed: a refresh or a refusal tells, and nobody is suspected.
        for refused in [false, true] {
            let mut d = Dropping::new();
            d.assert_adopted("in time");
            d.time_out();
            assert_eq!(ask(&d), drop);
            d.commit(&d.dropped());
            match refused {
                true => d.answer(d.req, false),
                false => d.t.apply_view(d.now, &view_of(&d.members)),
            }
            assert!(d.t.chunks[0].unconfirmed.is_none());
            assert!(!d.t.take_events().iter().any(lied));
        }

        // The store of a member is lost meanwhile, the move's destination or another: the drop
        // names it by that store, or the service would refuse it.
        for lost in [3, 4] {
            let mut d = Dropping::new();
            d.assert_adopted("then a loss");
            d.t.withhold(lost, [0].into());
            d.time_out();
            assert_eq!(ask(&d), drop, "node {lost}");
            assert!(d.accepts());
            d.commit(&d.dropped());
            d.answer(d.req, true);
            d.collect();
            assert_eq!((ask(&d).0, ask(&d).2.contains(&lost)), (1, false));
        }

        // An earlier request of ours was committed in its place: node 2 is still a member.
        let mut d = Dropping::new();
        let mut record = d.dropped();
        record.replicas.insert(store_of(2));
        record.isr = [1, 2, 3].map(store_of).into();
        d.assert_adopted("then refuted");
        d.time_out();
        d.commit(&record);
        d.answer(d.req, false);
        assert!(d.t.is_deposed());
        assert!(d.t.take_events().iter().any(lied));
    }

    /// Node 4 is a replica out of the ISR, and joins while the drop of node 2 is open: the drop
    /// is asked for without it, then with it.
    fn joining_beside_a_drop() -> Dropping {
        let mut row = row_of(&[1, 2, 3, 4], &[1, 2, 3]);
        row.moving = Some(crate::replacement::Move {
            from: store_of(2),
            to: store_of(3),
            operation: [7; 16],
            replacement: false,
        });
        let mut d = Dropping::placed(row, &[], true, |n, m| n == 2 && is_write(m));
        d.collect();
        assert!(!d.asked[0].new_isr.contains(&4));
        d.time_out();
        assert!(d.asked[0].new_isr.contains(&4));
        d
    }

    /// Another open drop leaves out node 4 too, and may be the one that was made: the adopted one,
    /// which keeps node 4, does not allow reads from it before a view does.
    #[test]
    fn an_adopted_drop_keeps_the_reads_that_another_blocks() {
        for made in [true, false] {
            let mut d = Dropping::new();
            d.t.withhold(4, [0].into());
            d.time_out();
            assert_eq!(d.asked[0].new_isr, BTreeSet::from([1, 3]));
            // The removal is taken back.
            d.t.withhold(4, BTreeSet::new());
            d.t.chunks[0].removing.clear();
            let events = d.not_held(store_of(2), Some(d.dropped()));
            assert!(matches!(events[..], [Event::Adopted { .. }]), "{events:?}");
            assert!(d.t.chunks[0].isr.contains(&4) && !d.t.may_read_from(0, 4));
            assert!(d.t.may_read_from(0, 3));
            let mut record = d.dropped();
            record.isr.retain(|r| made || r.node != 4);
            d.commit(&record);
            d.answer(d.req, false);
            assert_eq!(d.t.chunks[0].isr.contains(&4), made);
            assert!(d.t.may_read_from(0, 4));
        }
    }

    /// The drop that was made may lack the joiner of the adopted one.
    #[test]
    fn a_joiner_of_an_adopted_drop_is_not_read_before_a_view() {
        let mut d = joining_beside_a_drop();
        d.submit(1, true);
        let mut record = d.dropped();
        record.isr.insert(store_of(4));
        let events = d.not_held(store_of(2), Some(record.clone()));
        assert!(matches!(events[..], [Event::Adopted { .. }]), "{events:?}");
        assert!(d.t.chunks[0].isr.contains(&4) && !d.t.may_read_from(0, 4));
        d.commit(&record);
        d.answer(d.req, true);
        assert!(d.t.may_read_from(0, 4));
    }

    /// A joiner whose store is lost cannot be named, and is left out of the drop.
    #[test]
    fn a_lost_joiner_is_left_out_of_an_adopted_drop() {
        let mut d = joining_beside_a_drop();
        d.submit(1, true);
        let mut record = d.dropped();
        record.isr.insert(store_of(4));
        let events = d.not_held(store_of(2), Some(record));
        assert!(matches!(events[..], [Event::Adopted { .. }]), "{events:?}");
        d.t.withhold(4, [0].into());
        d.time_out();
        assert_eq!(d.asked[0].new_isr, BTreeSet::from([1, 3]));
        assert!(d.accepts());
        d.commit(&d.dropped());
        d.answer(d.req, true);
        assert_eq!(d.t.chunks[0].isr, BTreeSet::from([1, 3]));
        assert!(!d.t.is_deposed());
    }

    /// The drop that the service made has a joiner that the quoted one has not. No write is
    /// acknowledged without the joiner, lost store or not, or it would be a member that lacks it.
    #[test]
    fn a_pending_join_outlives_the_quote_of_a_drop_without_it() {
        let mut d = joining_beside_a_drop();
        let mut committed = d.dropped();
        committed.isr.insert(store_of(4));
        d.submit(1, true);
        d.t.withhold(4, [0].into());
        d.time_out();
        assert!(!d.asked[0].new_isr.contains(&4));
        let events = d.not_held(store_of(2), Some(d.dropped()));
        assert!(matches!(events[..], [Event::Adopted { .. }]), "{events:?}");
        d.hold = |n, m| n == 4 && is_write(m);
        d.held.clear();
        d.submit(2, true);
        assert!(!d.done.iter().any(|(op, _)| *op == 2), "without node 4");
        // The store comes back, and a view tells that it is a member.
        d.t.withhold(4, BTreeSet::new());
        d.commit(&committed);
        d.answer(d.req, false);
        assert!(d.t.chunks[0].isr.contains(&4) && !d.t.is_deposed());
        d.collect();
        assert!(!d.done.iter().any(|(op, _)| *op == 2), "without node 4");
    }

    /// The service refuses the drop at the version it was decided for: it never will be made, and
    /// nothing else may be asked for the chunk. Asking again at once would not end.
    #[test]
    fn an_adopted_drop_that_is_refused_for_good_ends_the_target() {
        let mut d = Dropping::new();
        d.assert_adopted("then refused");
        // An answer to the first request, which the drop did not go out with again.
        d.answer(d.req, false);
        assert!(!d.t.is_deposed());
        d.collect();
        d.t.take_events();
        d.answer(d.req, false);
        assert!(d.t.is_deposed());
        let events = d.t.take_events();
        assert!(
            matches!(events[..], [Event::Suspect { node: 2, chunk: 0, reason }] if reason.contains("refused")),
            "{events:?}"
        );
    }

    /// The driver may leave the drop out of the request, and node 2 is then not suspected of what
    /// the service made of the rest.
    #[test]
    fn a_request_without_the_adopted_drop_settles_nothing() {
        for applied in [false, true] {
            let mut d = Dropping::new();
            d.assert_adopted("not sent");
            let old = d.req;
            d.now += Timing::default().meta_timeout;
            d.t.tick(d.now);
            let asked = d.t.take_output().into_iter().find_map(|o| match o {
                Output::Meta {
                    req,
                    body: MetaRequest::ChangeIsr { .. },
                } => Some(req),
                _ => None,
            });
            let req = asked.expect("the drop again");
            assert!(req > old);
            d.t.proposed(req, vec![]);
            d.answer(req, applied);
            assert!(!d.t.is_deposed() && d.t.take_events().is_empty());
        }
    }

    /// Chunk 1's change neither waits for the adopted drop of chunk 0 nor is refused with it.
    #[test]
    fn an_adopted_drop_goes_in_a_request_of_its_own() {
        let mut d = Dropping::new();
        d.assert_adopted("early");
        d.t.fail_peer(d.now, 3);
        let mut chunks = Vec::new();
        for _ in 0..4 {
            d.time_out();
            assert_eq!(d.asked.len(), 1, "{:?}", d.asked);
            chunks.push(d.asked[0].chunk);
        }
        assert!(
            chunks == [0, 1, 0, 1] || chunks == [1, 0, 1, 0],
            "{chunks:?}"
        );
    }

    // The judgement of slow nodes (docs/issues/47).

    /// The default window.
    const WINDOW: Time = 5 * SEC;

    type Change = fn(&mut Bench);

    impl Bench {
        /// Two chunks on `replicas`: room for eight writes at once.
        fn judging(replicas: &[NodeId], min_isr: usize) -> Self {
            let mut b = Self::with_chunks(&[replicas, replicas], min_isr);
            b.judge();
            b
        }

        /// Turns the judgement on, for which a write of each block is enough, and goes to the
        /// begin of a window.
        fn judge(&mut self) {
            let cfg = LatencyConfig {
                min_samples: self.t.chunks.len() as u64 * u64::from(BLOCKS),
                ..LatencyConfig::default()
            };
            self.t.set_latency(cfg).unwrap();
            self.to(self.now.next_multiple_of(WINDOW));
        }

        /// To `at`, in steps of 10 ms at most, so that no session or lease ends for want of a tick.
        fn to(&mut self, at: Time) {
            while self.now < at {
                self.advance((at - self.now).min(10 * MS));
            }
        }

        fn end_window(&mut self) {
            self.to((self.now / WINDOW + 1) * WINDOW);
        }

        /// A write of each block.
        fn write_all(&mut self) -> Vec<u64> {
            let blocks = 0..self.t.chunks.len() as Block * BLOCKS;
            blocks
                .map(|i| self.write_at(i / BLOCKS, i % BLOCKS, 7 + u64::from(i)))
                .collect()
        }

        /// A window in which each node of `late` acknowledges a write of each block
        /// after a time, and the others at once.
        fn window(&mut self, late: &[(NodeId, Time)]) {
            for &(n, _) in late {
                self.hold.insert(n, is_write);
            }
            let start = self.now;
            self.write_all();
            for &(n, t) in late {
                self.to(start + t);
                while self.held.iter().any(|(to, ..)| *to == n) {
                    self.deliver_from(n);
                }
                self.hold.remove(&n);
            }
            self.end_window();
        }

        fn force(&mut self, n: NodeId, slow: bool) {
            self.t.latency.as_mut().unwrap().force(n, slow);
        }

        fn open_window(&self, n: NodeId) -> (u64, u64, Time) {
            self.t.latency.as_ref().unwrap().open_window(n)
        }

        /// The last window's samples of each node, and how many it was behind on.
        fn figures(&self) -> Vec<(NodeId, u64, u64)> {
            let nodes = self.t.latency(self.now).nodes;
            let mut of: Vec<_> = nodes
                .iter()
                .map(|n| (n.node, n.samples.unwrap(), n.behind.unwrap()))
                .collect();
            of.sort_unstable();
            of
        }

        /// The estimate of `n`'s median time in the last window.
        fn median(&self, n: NodeId) -> Time {
            let nodes = self.t.latency(self.now).nodes;
            let of = nodes.iter().find(|of| of.node == n).unwrap();
            of.median_us_estimate.unwrap()
        }

        fn samples_in_flight(&self) -> usize {
            self.t
                .writes
                .values()
                .filter(|w| w.sample.is_some())
                .count()
        }

        /// The changes of judgement since the last call.
        fn judgements(&mut self) -> Vec<LatencyJudgement> {
            let events = self.t.take_events().into_iter();
            events
                .filter_map(|e| match e {
                    Event::LatencyJudgement(c) => Some(c),
                    _ => None,
                })
                .collect()
        }

        /// The same: the node, and whether it is slow.
        fn changes(&mut self) -> Vec<(NodeId, bool)> {
            let changes = self.judgements();
            changes.iter().map(|c| (c.node, c.slow)).collect()
        }

        /// Where a read of chunk 0 goes.
        fn read_goes_to(&mut self) -> NodeId {
            self.read(0);
            *self.reads_to.last().unwrap()
        }

        fn fast_read(&mut self) -> Option<FastRead> {
            self.t.try_fast_read(self.now, 0, Extent::new(0, 1))
        }
    }

    /// S1, S2: C stops answering with eight writes in flight, and its removal commits before the
    /// window's end, or after it.
    #[test]
    fn a_departed_member_leaves_the_samples() {
        let mut b = Bench::judging(&[1, 2, 3], 1);
        b.to(b.now + SEC);
        b.down.insert(3);
        let ops = b.write_all();
        assert_eq!(b.samples_in_flight(), 8);
        b.end_window();
        assert_eq!(b.isr(), [1, 2].into());
        assert!(ops.iter().all(|op| b.done.contains_key(op)));
        assert_eq!(b.figures(), [(1, 8, 0), (2, 8, 0), (3, 0, 0)]);
        assert_eq!(b.changes(), []);

        let mut b = Bench::judging(&[1, 2, 3], 1);
        b.to(b.now + 3 * SEC);
        b.down.insert(3);
        b.write_all();
        b.end_window();
        assert_eq!(b.isr(), [1, 2, 3].into());
        assert_eq!(b.figures(), [(1, 8, 0), (2, 8, 0), (3, 8, 8)]);
        let changes = b.judgements();
        let [c] = &changes[..] else {
            panic!("{changes:?}")
        };
        // Late for the two seconds less the bar.
        assert_eq!((c.node, c.slow, c.late_us), (3, true, 2 * SEC - 5 * MS));
        b.end_window();
        assert_eq!(b.isr(), [1, 2].into());
        // The writes are complete once C has left them: counted once more, not for C.
        assert_eq!(b.figures(), [(1, 8, 0), (2, 8, 0), (3, 0, 0)]);
        assert_eq!(b.samples_in_flight(), 0);
    }

    #[test]
    fn a_sample_left_with_one_member_is_dropped() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.to(b.now + SEC);
        b.down.insert(2);
        b.write_all();
        b.end_window();
        assert_eq!(b.isr(), [1].into());
        assert_eq!(b.figures(), [(1, 0, 0), (2, 0, 0)]);
        // A write to the only member left is none.
        b.write_all();
        assert_eq!(b.open_window(1), (0, 0, 0));
    }

    #[test]
    fn a_moves_drop_leaves_the_samples() {
        let mut b = Bench::new(&[1, 2], 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.hold_meta_if = Some(drops_node_2);
        b.request_move(2, 3);
        b.until("node 3 in the ISR", |b| b.isr().contains(&3));
        b.judge();
        b.held_meta.clear();
        b.until("the drop asked again", |b| !b.held_meta.is_empty());
        b.hold.insert(2, is_write);
        b.write_at(0, 0, 42);
        assert_eq!(b.samples_in_flight(), 1);
        b.hold_meta_if = None;
        b.release_meta();
        assert_eq!(b.t.chunks[0].replicas, [1, 3]);
        assert_eq!([1, 2, 3].map(|n| b.open_window(n).0), [1, 0, 1]);

        // The same drop, on node 2's word.
        let mut d = Dropping::new();
        d.t.set_latency(LatencyConfig::default()).unwrap();
        d.t.writes.values_mut().for_each(|w| {
            w.sample = Sample::new(10, [1, 2, 4].into_iter());
            let s = w.sample.as_mut().unwrap();
            assert!(s.acknowledge(1, 10) && s.acknowledge(4, 10));
        });
        d.assert_adopted("a drop with a sample in flight");
        let of = |n| d.t.latency.as_ref().unwrap().open_window(n).0;
        assert_eq!([1, 2, 4].map(of), [1, 0, 1]);
    }

    /// A member whose store was lost can never acknowledge: it is in no sample.
    #[test]
    fn a_lost_store_leaves_the_samples() {
        let mut b = Bench::judging(&[1, 2, 3], 3);
        b.hold.insert(3, is_write);
        b.write_at(0, 0, 42);
        lose_store(&mut b, 3);
        assert!(b.isr().contains(&3));
        assert_eq!([1, 2, 3].map(|n| b.open_window(n).0), [1, 1, 0]);
        b.write_at(0, 1, 43);
        assert_eq!([1, 2, 3].map(|n| b.open_window(n).0), [2, 2, 0]);
        // The other chunk, found lost later.
        b.write_at(1, 0, 44);
        assert_eq!(b.samples_in_flight(), 1);
        b.t.withhold(3, [0, 1].into());
        assert_eq!([1, 2, 3].map(|n| b.open_window(n).0), [3, 3, 0]);

        let mut b = Bench::judging(&[1, 2], 2);
        b.hold.insert(2, is_write);
        b.write_at(0, 0, 42);
        assert_eq!(b.samples_in_flight(), 1);
        lose_store(&mut b, 2);
        b.write_at(0, 1, 43);
        assert_eq!(b.samples_in_flight(), 0);
        assert_eq!(b.open_window(1), (0, 0, 0));
    }

    #[test]
    fn a_write_sent_again_is_timed_from_its_start() {
        // At the minimum, so node 2 stays in the ISR while its session is down.
        let mut b = Bench::judging(&[1, 2], 2);
        b.down.insert(2);
        let start = b.now;
        let op = b.write_at(0, 0, 42);
        b.until("node 2's session down", |b| b.t.session_of(2).is_none());
        b.down.clear();
        b.until("the write done", |b| b.done.contains_key(&op));
        let took = b.now - start;
        assert!(took > 3 * SEC);
        assert_eq!(b.open_window(2), (1, 1, took - 5 * MS));
        b.end_window();
        let median = b.median(2);
        assert!(median >= took && median < took + took / 4, "{median}");
    }

    #[test]
    fn an_unacknowledged_write_counts_in_each_window_at_its_age_then() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.t.timing.request_timeout = 60 * SEC;
        b.hold.insert(2, is_write);
        b.to(b.now + 4 * SEC);
        b.write_at(0, 0, 42);
        for age in [SEC, 6 * SEC, 11 * SEC] {
            b.end_window();
            assert_eq!(b.figures(), [(1, 1, 0), (2, 1, 1)]);
            let median = b.median(2);
            assert!((age..age + age / 4).contains(&median), "{median} for {age}");
        }
        b.to(b.now + SEC);
        b.deliver_from(2);
        assert_eq!(b.open_window(2), (1, 1, SEC));
        b.end_window();
        b.end_window();
        assert_eq!(b.figures(), [(1, 0, 0), (2, 0, 0)]);

        // Unacknowledged by all: there is nothing to compare with.
        b.hold.insert(1, is_write);
        b.write_at(0, 1, 43);
        b.end_window();
        assert_eq!(b.figures(), [(1, 0, 0), (2, 0, 0)]);
        b.hold.clear();
    }

    #[test]
    fn ages_are_taken_at_the_windows_end_however_late_the_timer() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.hold.insert(2, is_write);
        let end = b.now + WINDOW;
        b.to(end - 100 * MS);
        b.write_at(0, 0, 42);
        b.now = end + MS;
        // Started after the end, so for the next window, though node 1 acknowledges it at once.
        b.write_at(0, 1, 43);
        b.hold.insert(1, is_write);
        b.advance(2 * SEC);
        assert_eq!(b.figures(), [(1, 1, 0), (2, 1, 1)]);
        let age = b.median(2);
        assert!((100 * MS..125 * MS).contains(&age), "{age}");
        assert_eq!(b.t.latency(b.now).window_age_us, Some(2 * SEC + MS));
    }

    #[test]
    fn a_write_that_waits_for_a_joiner_counts_once() {
        fn is_join(m: &MetaRequest) -> bool {
            matches!(m, MetaRequest::ChangeIsr { .. })
        }
        let mut b = Bench::new(&[1, 2, 3], 1);
        b.out_of_isr(0, 3);
        b.hold_meta_if = Some(is_join);
        b.restart(TARGET);
        b.until("node 3 joining", |b| b.t.chunks[0].joining == Some(3));
        b.judge();
        assert_eq!(b.t.chunks[0].joining, Some(3));
        b.t.timing.request_timeout = 60 * SEC;
        b.hold.insert(3, is_write);
        let op = b.write_at(0, 0, 42);
        assert_eq!(
            [1, 2, 3].map(|n| b.open_window(n)),
            [(1, 0, 0), (1, 0, 0), (0, 0, 0)]
        );
        b.end_window();
        assert_eq!(b.figures(), [(1, 1, 0), (2, 1, 0), (3, 0, 0)]);
        b.end_window();
        assert_eq!(b.figures(), [(1, 0, 0), (2, 0, 0), (3, 0, 0)]);
        assert_eq!(b.done.get(&op), None);
    }

    /// Repairs are samples; what a resync does, reads, and writes to one member are not.
    #[test]
    fn repairs_are_samples_and_copies_are_not() {
        let mut b = Bench::new(&[1, 2, 3], 1);
        b.diverge(2, 0, 1, 99);
        b.out_of_isr(0, 3);
        b.hold_all(is_digest);
        b.restart(2);
        b.t.set_latency(LatencyConfig::default()).unwrap();
        b.hold.clear();
        while !b.held.is_empty() {
            b.deliver(0);
        }
        b.until("node 3 back", |b| b.isr().contains(&3));
        assert!(b.log.iter().any(|s| matches!(s, Rp(..))), "{:?}", b.log);
        assert!(b.log.iter().any(|s| matches!(s, Rs(..))), "{:?}", b.log);
        b.read(0);
        let repairs = b.log.iter().filter(|s| matches!(s, Rp(..))).count() as u64;
        assert_eq!([1, 2, 3].map(|n| b.open_window(n).0), [repairs, repairs, 0]);

        let mut b = Bench::judging(&[1], 1);
        b.write_all();
        assert_eq!(b.open_window(1), (0, 0, 0));
    }

    #[test]
    fn only_the_answer_to_a_write_acknowledges_it() {
        let mut b = Bench::judging(&[1, 2], 2);
        b.hold.insert(2, is_write);
        b.write_at(0, 0, 42);
        let (to, _, mut stale) = b.held[0].clone();
        stale.session += 1;
        b.t.on_reply(b.now, to, &stale);
        assert_eq!(b.samples_in_flight(), 1);
        // Of another type: the session fails, and the write is sent again.
        let (_, _, first) = b.held[0].clone();
        b.deliver_wrong(0);
        b.until("sent again", |b| !b.held.is_empty());
        b.t.on_reply(b.now, to, &first);
        assert_eq!((b.samples_in_flight(), b.open_window(2).0), (1, 0));
        let (_, _, second) = b.held[0].clone();
        b.deliver(0);
        b.t.on_reply(b.now, to, &second);
        assert_eq!((b.samples_in_flight(), b.open_window(2).0), (0, 1));
    }

    #[test]
    fn a_fault_of_four_windows_moves_the_reads_and_back() {
        // No local replica: the reads go to the lowest id.
        let mut b = Bench::judging(&[2, 3], 1);
        b.window(&[]);
        assert_eq!(b.read_goes_to(), 2);
        for _ in 0..4 {
            b.window(&[(2, 100 * MS)]);
            assert_eq!(b.read_goes_to(), 3);
        }
        b.window(&[]);
        assert_eq!(b.read_goes_to(), 2);
        b.window(&[]);
        assert_eq!(b.changes(), [(2, true), (2, false)]);
    }

    #[test]
    fn a_new_target_starts_clean_and_a_new_session_does_not() {
        let mut b = Bench::judging(&[1, 2], 2);
        b.window(&[(2, 100 * MS)]);
        assert_eq!(b.changes(), [(2, true)]);
        b.t.fail_peer(b.now, 2);
        b.until("reopened", |b| b.t.session_of(2).is_some());
        assert!(b.t.is_slow(2));
        b.restart(TARGET);
        b.judge();
        assert_eq!(b.t.latency(b.now).slow_total, 0);
        b.window(&[(2, 100 * MS)]);
        assert_eq!(b.judgements()[0].hold_windows, 1);
    }

    #[test]
    fn a_node_that_leaves_the_volume_and_returns_starts_clean() {
        let mut b = Bench::new(&[1, 2], 1);
        b.replicas.insert(3, Replica::with_chunk_size(4));
        b.judge();
        // To a second hold.
        for late in [&[(2, 100 * MS)][..], &[], &[(2, 100 * MS)]] {
            b.window(late);
        }
        assert_eq!(b.judgements().last().unwrap().hold_windows, 2);
        b.request_move(2, 3);
        b.until("the move done", |b| b.t.chunks[0].replicas == [1, 3]);
        let nodes = |b: &Bench| -> Vec<NodeId> {
            let r = b.t.latency(b.now);
            r.nodes.iter().map(|n| n.node).collect()
        };
        assert_eq!(nodes(&b), [1, 3]);
        assert!(!b.t.is_slow(2));
        b.replicas.get_mut(&2).unwrap().remove_chunk(VOL, 0);
        b.request_move(3, 2);
        b.until("the move back done", |b| b.t.chunks[0].replicas == [1, 2]);
        assert_eq!(nodes(&b), [1, 2]);
        assert_eq!(b.t.latency(b.now).slow_total, 0);
        b.end_window();
        b.window(&[(2, 100 * MS)]);
        assert_eq!(b.judgements()[0].hold_windows, 1);
    }

    #[test]
    fn a_clock_jump_changes_no_judgement() {
        let mut b = Bench::judging(&[1, 2, 3], 1);
        b.t.timing.request_timeout = 600 * SEC;
        b.window(&[(3, 100 * MS)]);
        assert_eq!(b.changes(), [(3, true)]);
        b.hold.insert(2, is_write);
        b.write_all();
        assert_eq!(b.samples_in_flight(), 8);
        b.advance(2 * WINDOW + MS);
        assert_eq!(b.samples_in_flight(), 0);
        assert_eq!(b.changes(), []);
        assert_eq!(b.figures(), [(1, 0, 0), (2, 0, 0), (3, 0, 0)]);
        // Nor are they counted once they complete.
        while !b.held.is_empty() {
            b.deliver(0);
        }
        assert_eq!(b.open_window(2), (0, 0, 0));
        assert!(b.t.is_slow(3));
    }

    #[test]
    fn a_deposed_target_judges_nothing() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.window(&[(2, 100 * MS)]);
        b.hold.insert(2, is_write);
        b.write_all();
        b.deposed_ok = true;
        b.t.invalidate_clock();
        assert_eq!(b.samples_in_flight(), 0);
        let r = b.t.latency(b.now);
        assert_eq!((r.nodes_total, r.slow_total, r.window_age_us), (0, 0, None));
        assert_eq!(b.t.next_wakeup(b.now), None);
        b.advance(WINDOW);
        // The change that was made before is still to be logged.
        assert_eq!(b.changes(), [(2, true)]);
    }

    /// The target cannot tell its own slow link from slow peers.
    #[test]
    fn the_targets_own_slow_link_names_its_peer_only_with_two_replicas() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.window(&[(2, 100 * MS)]);
        assert_eq!(b.changes(), [(2, true)]);
        assert_eq!(b.read_goes_to(), 1);
        let mut b = Bench::judging(&[1, 2, 3], 1);
        b.window(&[(2, 100 * MS), (3, 100 * MS)]);
        assert_eq!(b.figures(), [(1, 8, 0), (2, 8, 0), (3, 8, 0)]);
        assert_eq!(b.changes(), []);
    }

    #[test]
    fn a_windows_end_is_a_wakeup_that_sends_nothing() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.hold.insert(2, is_write);
        b.write_all();
        b.to(b.now + 100 * MS);
        while !b.held.is_empty() {
            b.deliver(0);
        }
        let end = b.now / WINDOW * WINDOW + WINDOW;
        b.to(end - 10 * MS);
        // No other timer.
        (b.t.next_heartbeat, b.t.next_refresh) = (end + SEC, end + SEC);
        let later = |b: &mut Bench| {
            let judge = b.t.latency.take();
            let wake = b.t.next_wakeup(b.now);
            b.t.latency = judge;
            wake
        };
        assert_eq!(b.t.next_wakeup(b.now), Some(end));
        assert_eq!(later(&mut b), Some(end + SEC), "not judged, today's");
        b.t.tick(end - 1);
        assert_eq!(b.changes(), []);
        // Overdue, it is due at once.
        assert_eq!(b.t.next_wakeup(end + 5), Some(end + 6));
        b.t.tick(end);
        assert!(matches!(
            b.t.take_events()[..],
            [Event::LatencyJudgement(LatencyJudgement {
                node: 2,
                slow: true,
                ..
            })]
        ));
        assert_eq!(b.t.take_output(), []);
        b.now = end;
        assert_eq!(b.t.next_wakeup(end), Some(end + SEC));
    }

    #[test]
    fn a_target_judges_nothing_unless_it_is_told_to() {
        let mut b = Bench::with_chunks(&[&[1, 2], &[1, 2]], 1);
        b.window(&[(2, 100 * MS)]);
        b.hold.insert(2, is_write);
        b.write_all();
        assert_eq!(b.samples_in_flight(), 0);
        assert_eq!(b.changes(), []);
        let r = b.t.latency(b.now);
        assert_eq!((r.nodes_total, r.slow_total, r.window_age_us), (2, 0, None));
        // A configuration that is refused leaves it off.
        let bad = LatencyConfig {
            window: 0,
            ..LatencyConfig::default()
        };
        assert!(b.t.set_latency(bad).is_err());
        assert!(b.t.latency.is_none());
    }

    #[test]
    fn a_read_goes_to_the_first_usable_member_that_is_not_slow() {
        let sources = |replicas: &[NodeId], slow: &[NodeId]| {
            let mut b = Bench::judging(replicas, 1);
            slow.iter().for_each(|&n| b.force(n, true));
            b.read_goes_to()
        };
        // The slow nodes, and where a read goes: the local node is 1.
        let cases: [(&[NodeId], NodeId); 6] = [
            (&[], 1),
            (&[2], 1),
            (&[1], 2),
            (&[1, 2], 3),
            (&[1, 3], 2),
            (&[1, 2, 3], 1),
        ];
        for (slow, goes_to) in cases {
            assert_eq!(sources(&[1, 2, 3], slow), goes_to, "{slow:?} slow");
        }
        assert_eq!(sources(&[2, 3], &[2]), 3);
        assert_eq!(sources(&[2, 3], &[2, 3]), 2);
        assert_eq!(sources(&[1], &[1]), 1);
    }

    #[test]
    fn a_member_that_is_not_usable_is_never_preferred() {
        // Node 1 is slow and the only other member, node 2, may not be read from: whatever is
        // slow, node 1 serves.
        let unusable: [(&str, Change); 6] = [
            ("removed", |b| {
                b.t.chunks[0].removing.insert(2);
            }),
            ("dropped", |b| b.t.chunks[0].drop_replica = Some(2)),
            ("asked to go", |b| {
                b.t.chunks[0].read_blocked.insert(2, 9);
            }),
            ("lost", |b| b.t.withhold(2, [0].into())),
            ("out of the ISR", |b| {
                b.t.chunks[0].isr.remove(&2);
            }),
            ("without a session", |b| b.t.drop_session(2)),
        ];
        for (why, make) in unusable {
            for slow in [&[1][..], &[1, 2], &[2], &[]] {
                let mut b = Bench::judging(&[1, 2], 1);
                b.deposed_ok = true;
                slow.iter().for_each(|&n| b.force(n, true));
                make(&mut b);
                assert_eq!(b.t.source(0, None), Some(1), "{why}, {slow:?} slow");
                assert_eq!(b.t.source(0, Some(1)), None, "{why}, {slow:?} slow");
                let read = b.t.first_usable(0, |_| true);
                assert_eq!(read, Some(1), "{why}");
            }
        }
        // Initial copies pending: no read at all.
        let mut b = Bench::judging(&[1, 2], 1);
        b.deposed_ok = true;
        b.force(1, true);
        b.t.set_pending_initial(0, 1);
        assert_eq!(b.t.source(0, None), None);
    }

    #[test]
    fn a_failed_read_avoids_its_member_slow_or_not() {
        // It fails on node 1; node 2 is slow, and serves it unless node 3 can.
        for (replicas, then) in [(&[1, 2][..], 2), (&[1, 2, 3], 3)] {
            let mut b = Bench::judging(replicas, 1);
            b.write(0, 42);
            b.force(2, true);
            b.hold.insert(1, is_read);
            let op = b.read(0);
            b.fail_held(0);
            assert_eq!(b.reads_to, [1, then]);
            assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        }
        // It fails on the only one that is not slow: the slow one serves it.
        let mut b = Bench::judging(&[1, 2], 1);
        b.write(0, 42);
        b.force(1, true);
        b.hold.insert(2, is_read);
        let op = b.read(0);
        b.fail_held(0);
        assert_eq!(b.reads_to, [2, 1]);
        assert_eq!(b.done.get(&op), Some(&OpResult::Read(vec![42])));
        // A slow only member that fails it twice: unreadable, as ever.
        let mut b = Bench::judging(&[1], 1);
        b.force(1, true);
        b.hold.insert(1, is_read);
        let op = b.read(0);
        b.fail_held(0);
        b.fail_held(0);
        assert_eq!(b.done.get(&op), Some(&OpResult::Unreadable));
    }

    /// Q5: repairs and copies follow the preference.
    #[test]
    fn repairs_and_copies_read_from_a_member_that_is_not_slow() {
        for (slow, source) in [(1, 2), (3, 1)] {
            let mut b = Bench::new(&[1, 2, 3], 1);
            b.write(0, 42);
            b.diverge(2, 0, 1, 99);
            b.out_of_isr(0, 3);
            b.hold_all(is_digest);
            b.restart(2);
            b.t.set_latency(LatencyConfig::default()).unwrap();
            b.force(slow, true);
            b.hold_all(is_read);
            while let Some(i) = b.held.iter().position(|(_, m, _)| is_digest(m)) {
                b.deliver(i);
            }
            assert_eq!(b.held[b.held_from(source, is_read)].0, source);
            assert!(b.held.iter().all(|(n, ..)| *n == source));
            b.diverge(3, 0, 0, 98);
            while b.isr().len() < 3 {
                match b.held.iter().position(|(_, m, _)| is_read(m)) {
                    Some(i) => {
                        assert_eq!(b.held[i].0, source);
                        b.deliver(i);
                    }
                    None => b.advance(10 * MS),
                }
            }
            assert!(b.log.iter().any(|s| matches!(s, Cp(..))), "{:?}", b.log);
        }
    }

    #[test]
    fn a_slow_local_node_admits_a_fast_read_only_when_no_other_can_serve() {
        let mut b = Bench::judging(&[1, 2], 1);
        b.force(1, true);
        assert_eq!(b.fast_read(), None);
        assert_eq!(b.read_goes_to(), 2);
        assert_eq!(b.t.stats.fast_refused_slow_local, 1);
        assert_eq!(b.t.stats.redirected_reads, 1);
        // Slow too, node 2 is no better.
        b.force(2, true);
        let fr = b.fast_read().unwrap();
        assert!(b.t.finish_fast_read(b.now, fr, true));
        b.force(2, false);
        assert_eq!(b.fast_read(), None);
        b.force(1, false);
        let fr = b.fast_read().unwrap();
        assert!(b.t.finish_fast_read(b.now, fr, true));

        let mut b = Bench::judging(&[1], 1);
        b.force(1, true);
        let fr = b.fast_read().unwrap();
        assert!(b.t.finish_fast_read(b.now, fr, true));
        assert_eq!(b.t.stats.fast_refused_slow_local, 0);
    }

    /// S10: a change of judgement redirects only the reads that start after it.
    #[test]
    fn a_read_under_way_does_not_follow_a_change_of_judgement() {
        let mut b = Bench::judging(&[1, 2], 1);
        let fr = b.fast_read().unwrap();
        // Waits for the fast read's lock: it has no member yet.
        let queued = b.read(0);
        assert!(b.reads_to.is_empty());
        b.force(1, true);
        b.hold.insert(2, is_read);
        assert!(
            b.t.finish_fast_read(b.now, fr, true),
            "still a usable member"
        );
        assert_eq!(b.t.stats.fast_done_across_judgement, 1);
        b.run();
        assert_eq!(b.reads_to, [2], "by the judgement of the moment it starts");
        // Sent to node 2, it stays there.
        b.force(1, false);
        b.force(2, true);
        b.advance(10 * MS);
        assert_eq!(
            (b.reads_to.as_slice(), b.done.get(&queued)),
            (&[2][..], None)
        );
        b.deliver_from(2);
        assert!(matches!(b.done.get(&queued), Some(OpResult::Read(_))));

        // What ends a fast read today ends it still.
        let ends: [Change; 4] = [
            |b| {
                b.t.chunks[0].removing.insert(1);
            },
            |b| b.t.chunks[0].local_gen += 1,
            |b| b.t.drop_session(1),
            |b| b.t.set_pending_initial(0, 1),
        ];
        for (i, end) in ends.into_iter().enumerate() {
            let mut b = Bench::judging(&[1, 2], 1);
            b.deposed_ok = true;
            let fr = b.fast_read().unwrap();
            b.force(1, true);
            end(&mut b);
            assert!(!b.t.finish_fast_read(b.now, fr, true), "case {i}");
        }
    }

    /// S11: just inside the request timeout, for as long as it likes.
    #[test]
    fn a_slow_member_stays_in_the_isr_and_is_waited_for() {
        let mut b = Bench::judging(&[1, 2], 1);
        let before = b.meta.volume(VOL).unwrap().chunks.clone();
        b.t.take_events();
        for _ in 0..3 {
            b.hold.insert(2, is_write);
            let start = b.now;
            let ops = b.write_all();
            b.to(start + 2_900 * MS);
            assert!(ops.iter().all(|op| !b.done.contains_key(op)));
            while !b.held.is_empty() {
                b.deliver(0);
            }
            assert!(ops.iter().all(|op| b.done[op] == OpResult::Written));
            b.end_window();
        }
        assert!(matches!(
            b.t.take_events()[..],
            [Event::LatencyJudgement(LatencyJudgement {
                node: 2,
                slow: true,
                ..
            })]
        ));
        assert_eq!(b.meta.volume(VOL).unwrap().chunks, before);
        assert!(!b.t.chunks[0].change_pending());

        // Out of the ISR, a slow replica is resynced like another.
        b.hold.clear();
        b.down.insert(2);
        b.until("removed", |b| b.isr() == [1].into());
        assert!(b.t.is_slow(2));
        b.write(0, 77);
        b.down.clear();
        b.until("back", |b| b.isr() == [1, 2].into());
        assert_eq!(b.replicas[&2].block(VOL, 0, 0), Some(77));
    }

    /// The simulator's check of the choice covers the two sites of a resync too: the digest and
    /// the `Mapped` probe.
    #[test]
    fn prefer_open_replicas_reaches_the_resync() {
        for (bug, from) in [(true, 3), (false, 4)] {
            // Node 2 is resynced, node 3 is out of the ISR as well, node 4 is the ISR; the target's
            // node holds nothing.
            let bench = || {
                let mut b = Bench::new(&[2, 3, 4], 1);
                b.deposed_ok = true;
                b.t.set_latency(LatencyConfig::default()).unwrap();
                b.t.bugs.prefer_open_replicas = bug;
                b.t.chunks[0].isr = [4].into();
                assert_eq!(b.t.chunks[0].replicas, [2, 3, 4]);
                assert!([2, 3, 4].iter().all(|&n| b.t.session_of(n).is_some()));
                b
            };
            let counted = [0, u64::from(bug), 0];

            let mut b = bench();
            b.t.drive_resync(b.now, 0);
            let r = b.t.chunks[0].resync.as_ref().unwrap();
            assert_eq!((r.member, r.source), (2, from));
            assert_eq!(b.t.stats.unusable, counted, "the probe");

            let mut b = bench();
            let ext = Extent::new(0, 1);
            b.t.chunks[0].resync = Some(Resync {
                member: 2,
                source: 4,
                round: 7,
                session: b.t.session_of(2).unwrap(),
                awaiting_mapped: 0,
                mapped: ExtentSet::new(),
                started: true,
                todo: ExtentSet::of(ext),
                force_copy: ExtentSet::new(),
                discard: ExtentSet::new(),
                live: ExtentSet::new(),
                unacked: BTreeSet::new(),
            });
            let (chunk, round) = (0, 7);
            let work = Work::ResyncDigest { chunk, round, ext };
            assert!(b.t.try_start(b.now, &work));
            let digest = b.t.digests.values().next().unwrap();
            assert_eq!(digest.need, [2, from].into());
            assert_eq!(b.t.stats.unusable, counted, "the digest");
        }
    }
}
