//! Linearizability checking of single-block histories (protocol spec §9).
//!
//! Every block is a register with unique written values, checked on its own: linearizability
//! is compositional, so a history is linearizable exactly when each block's sub-history is.
//! The search follows Wing & Gong, with memoization on (linearized set, current value).

use std::collections::{BTreeMap, HashSet};

use crate::extent::Extent;
use crate::msg::{Request, Response, ToReplica};
use crate::replica::{Action, ReplicaCore, UNCERTAINTY_BUDGET};
use crate::target::FencedAuthority;
use crate::types::{
    Block, BootstrapId, ChunkIdx, Epoch, Profile, Role, StoreGeneration, StoreId, Value, Version,
    VolumeId,
};

/// Independent identity observations. Checkers consume this history, never core flags.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum IdentityObs {
    /// A replica began to bootstrap a Hello for store `expected`, on the store it has open.
    HelloAccepted {
        expected: StoreId,
        opened: StoreId,
    },
    Registered {
        node: u32,
        uuid: StoreId,
        generation: StoreGeneration,
    },
    DurableChunk {
        node: u32,
        uuid: StoreId,
        chunk: ChunkIdx,
    },
    DurableFence {
        node: u32,
        uuid: StoreId,
        epoch: Epoch,
    },
    GrantChecked {
        node: u32,
        uuid: StoreId,
        epoch: Epoch,
        first_epoch: Epoch,
        role: Role,
    },
    PendingConsumed {
        node: u32,
        uuid: StoreId,
        chunk: ChunkIdx,
    },
    Ready {
        id: BootstrapId,
        node: u32,
        uuid: StoreId,
        fence: Epoch,
    },
    Ack {
        chunk: ChunkIdx,
        seq: u64,
        node: u32,
        uuid: StoreId,
        session: u64,
        credited: bool,
    },
    Lease {
        node: u32,
        uuid: StoreId,
        session: u64,
        credited: bool,
    },
    Read {
        source_node: u32,
        source_uuid: StoreId,
        value: Value,
        ok: bool,
    },
    Repair {
        source_node: u32,
        source_uuid: StoreId,
        ok: bool,
    },
    Join {
        node: u32,
        uuid: StoreId,
        complete: bool,
        frontier_match: bool,
    },
    ClientIo {
        ok: bool,
    },
    PendingCount {
        chunk: ChunkIdx,
        count: u32,
    },
    ProfileRefused {
        profile: Profile,
    },
    ProfileAccepted {
        profile: Profile,
    },
    Lost {
        node: u32,
        old: StoreId,
        new: StoreId,
    },
    Cancelled {
        id: BootstrapId,
    },
}

fn durable_chunk(history: &[IdentityObs], node: u32, uuid: StoreId, chunk: ChunkIdx) -> bool {
    history.iter().any(|obs| {
        matches!(
            obs,
            IdentityObs::DurableChunk {
                node: n,
                uuid: u,
                chunk: c
            } if *n == node && *u == uuid && *c == chunk
        )
    })
}

fn durable_fence(history: &[IdentityObs], node: u32, uuid: StoreId) -> Epoch {
    history
        .iter()
        .filter_map(|obs| match obs {
            IdentityObs::DurableFence {
                node: n,
                uuid: u,
                epoch,
            } if *n == node && *u == uuid => Some(*epoch),
            _ => None,
        })
        .max()
        .unwrap_or(0)
}

/// Each consumed pending ref has independently observed durable chunk and floor.
pub fn initial_durable_before_earned(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::PendingConsumed { node, uuid, chunk } = obs
            && (!durable_chunk(history, *node, *uuid, *chunk)
                || durable_fence(history, *node, *uuid) == 0)
        {
            return Err(
                "initial_durable_before_earned: consumed pending without durable chunk and floor"
                    .into(),
            );
        }
    }
    Ok(())
}

/// INITIAL is issued only while the exact pending bit exists: a later MEMBER grant after
/// consume is required, and a blank Ready after erasing an earned chunk is refused.
pub fn initial_consumed_never_reissued(history: &[IdentityObs]) -> Result<(), String> {
    let mut consumed = Vec::new();
    for obs in history {
        match obs {
            IdentityObs::PendingConsumed { node, uuid, chunk } => {
                consumed.push((*node, *uuid, *chunk));
            }
            IdentityObs::GrantChecked {
                node,
                uuid,
                role: Role::Initial,
                ..
            } if consumed.iter().any(|(n, u, _)| n == node && u == uuid) => {
                return Err(
                    "initial_consumed_never_reissued: INITIAL reissued after consume".into(),
                );
            }
            _ => {}
        }
    }
    Ok(())
}

/// A replica serves only Hellos that name the store it has open: the same node with another store
/// is another replica.
pub fn hello_names_opened_store(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::HelloAccepted { expected, opened } = obs
            && expected != opened
        {
            return Err("hello_names_opened_store: a Hello for another store was accepted".into());
        }
    }
    Ok(())
}

/// Read/source/repair success comes from the exact earned ref.
pub fn earned_ref_only(history: &[IdentityObs]) -> Result<(), String> {
    let mut lost = Vec::new();
    let mut earned = Vec::new();
    let mut last_role = Vec::new();
    for obs in history {
        match obs {
            IdentityObs::Lost { node, old, .. } => {
                lost.push((*node, *old));
                earned.retain(|(n, u)| !(*n == *node && *u == *old));
            }
            IdentityObs::GrantChecked {
                node, uuid, role, ..
            } => {
                last_role.retain(|(n, u, _)| !(*n == *node && *u == *uuid));
                last_role.push((*node, *uuid, *role));
            }
            IdentityObs::Ready { node, uuid, .. } => {
                let member = last_role
                    .iter()
                    .any(|(n, u, role)| *n == *node && *u == *uuid && *role == Role::Member);
                if member && !earned.iter().any(|(n, u)| *n == *node && *u == *uuid) {
                    earned.push((*node, *uuid));
                }
            }
            IdentityObs::Read {
                source_node,
                source_uuid,
                ok: true,
                ..
            }
            | IdentityObs::Repair {
                source_node,
                source_uuid,
                ok: true,
            } if lost
                .iter()
                .any(|(node, uuid)| node == source_node && uuid == source_uuid)
                || *source_uuid == [0; 16]
                || !earned
                    .iter()
                    .any(|(node, uuid)| node == source_node && uuid == source_uuid) =>
            {
                return Err("earned_ref_only: read/repair from a lost or blank store".into());
            }
            _ => {}
        }
    }
    Ok(())
}

/// Every credited ack/confirmation has the exact pending ref/session.
pub fn ack_lease_ref_isolation(history: &[IdentityObs]) -> Result<(), String> {
    let mut lost = Vec::new();
    for obs in history {
        match obs {
            IdentityObs::Lost { node, old, .. } => lost.push((*node, *old)),
            IdentityObs::Ack {
                node,
                uuid,
                credited: true,
                ..
            }
            | IdentityObs::Lease {
                node,
                uuid,
                credited: true,
                ..
            } if lost.iter().any(|(n, u)| n == node && u == uuid) => {
                return Err("ack_lease_ref_isolation: credited ack/lease from a lost store".into());
            }
            _ => {}
        }
    }
    Ok(())
}

/// Every cleanup/create/fence has a complete grant current at its Check point.
pub fn bootstrap_current_authority(history: &[IdentityObs]) -> Result<(), String> {
    for (index, obs) in history.iter().enumerate() {
        if let IdentityObs::DurableFence { node, uuid, epoch } = obs {
            let granted = history[..index].iter().any(|other| {
                matches!(
                    other,
                    IdentityObs::GrantChecked {
                        node: n,
                        uuid: u,
                        epoch: e,
                        ..
                    } if n == node && u == uuid && e == epoch
                )
            });
            if !granted && *epoch > 0 {
                return Err("bootstrap_current_authority: fence without a current grant".into());
            }
        }
    }
    Ok(())
}

/// Ready/Fenced implies matching durable floor and completed action.
pub fn fence_before_ready(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::Ready {
            node, uuid, fence, ..
        } = obs
            && durable_fence(history, *node, *uuid) < *fence
        {
            return Err("fence_before_ready: Ready without matching durable floor".into());
        }
        if let IdentityObs::Ready { fence, .. } = obs
            && *fence == 0
        {
            return Err("fence_before_ready: Ready with empty floor".into());
        }
    }
    Ok(())
}

/// Creation/reconstruction matches the exact granted operation and role.
pub fn grant_role_before_create(history: &[IdentityObs]) -> Result<(), String> {
    for (index, obs) in history.iter().enumerate() {
        if let IdentityObs::DurableChunk { node, uuid, .. } = obs {
            let granted = history[..index].iter().rev().find_map(|other| match other {
                IdentityObs::GrantChecked {
                    node: n,
                    uuid: u,
                    role,
                    ..
                } if n == node && u == uuid => Some(*role),
                _ => None,
            });
            let granted = granted.is_some_and(|role| {
                matches!(role, Role::Initial | Role::MoveDest | Role::ReplacementDest)
            });
            if !granted {
                return Err(
                    "grant_role_before_create: chunk created without a create role grant".into(),
                );
            }
        }
    }
    Ok(())
}

/// Cancelled/superseded BootstrapId never publishes success.
pub fn callbacks_cannot_resurrect(history: &[IdentityObs]) -> Result<(), String> {
    let mut cancelled = Vec::new();
    for obs in history {
        match obs {
            IdentityObs::Cancelled { id } => cancelled.push(*id),
            IdentityObs::Ready { id, .. } if cancelled.contains(id) => {
                return Err(
                    "callbacks_cannot_resurrect: cancelled BootstrapId published Ready".into(),
                );
            }
            _ => {}
        }
    }
    Ok(())
}

/// Replacement/join is bound to current epoch/version/operation/newRef.
pub fn replacement_current_version(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::Join {
            complete: true,
            frontier_match: false,
            ..
        } = obs
        {
            return Err("replacement_current_version: join on a stale frontier".into());
        }
    }
    Ok(())
}

/// Fresh destination proves every current block/hole, not the dirty set.
pub fn full_range_before_join(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::Join {
            complete: false,
            frontier_match: true,
            ..
        } = obs
        {
            return Err("full_range_before_join: join without a complete current range".into());
        }
    }
    Ok(())
}

/// Snapshot stages verified before join. Unsupported profiles refuse instead.
pub fn history_before_join(history: &[IdentityObs]) -> Result<(), String> {
    unsupported_profile_refused(history, Profile::Snapshot)
}

/// Join evidence equals the catalog/root frontier used by the winning CAS.
pub fn frontier_current_at_join(history: &[IdentityObs]) -> Result<(), String> {
    for obs in history {
        if let IdentityObs::Join {
            complete: true,
            frontier_match: false,
            ..
        } = obs
        {
            return Err(
                "frontier_current_at_join: join evidence is not the winning frontier".into(),
            );
        }
    }
    Ok(())
}

/// Committed and pinned roots exist on the joiner. Unsupported profiles refuse.
pub fn roots_receipts_before_join(history: &[IdentityObs]) -> Result<(), String> {
    unsupported_profile_refused(history, Profile::Roots)
}

fn unsupported_profile_refused(history: &[IdentityObs], profile: Profile) -> Result<(), String> {
    if history
        .iter()
        .any(|obs| matches!(obs, IdentityObs::ProfileAccepted { profile: p } if *p == profile))
    {
        return Err(format!(
            "unsupported_profile_refused: {profile:?} was accepted"
        ));
    }
    Ok(())
}

/// No reconstruction/ISR join from a non-ISR or empty store.
pub fn no_authoritative_source_no_success(history: &[IdentityObs]) -> Result<(), String> {
    let mut live = Vec::new();
    let mut lost_all = false;
    for obs in history {
        match obs {
            IdentityObs::Ready { node, uuid, .. } => {
                if !live.iter().any(|(n, u)| n == node && u == uuid) {
                    live.push((*node, *uuid));
                }
            }
            IdentityObs::Lost { node, old, .. } => {
                live.retain(|(n, u)| !(*n == *node && *u == *old));
                if live.is_empty() {
                    lost_all = true;
                }
            }
            IdentityObs::Read { ok: true, .. } | IdentityObs::Repair { ok: true, .. }
                if lost_all =>
            {
                return Err(
                    "no_authoritative_source_no_success: read after every ISR store was lost"
                        .into(),
                );
            }
            IdentityObs::ClientIo { ok: true } if lost_all => {
                return Err(
                    "no_authoritative_source_no_success: write after every ISR store was lost"
                        .into(),
                );
            }
            _ => {}
        }
    }
    Ok(())
}

/// Client read/write/repair stays refused while any initial ref is still pending.
pub fn pending_initial_blocks_io(history: &[IdentityObs]) -> Result<(), String> {
    let mut pending = 0u32;
    for obs in history {
        match obs {
            IdentityObs::PendingCount { count, .. } => pending = *count,
            IdentityObs::ClientIo { ok: true } | IdentityObs::Read { ok: true, .. }
                if pending > 0 =>
            {
                return Err(
                    "pending_initial_blocks_io: client I/O succeeded while initial copies were pending"
                        .into(),
                );
            }
            _ => {}
        }
    }
    Ok(())
}

/// Runs every ordinary identity assertion.
pub fn check_identity(history: &[IdentityObs]) -> Result<(), String> {
    initial_durable_before_earned(history)?;
    initial_consumed_never_reissued(history)?;
    hello_names_opened_store(history)?;
    earned_ref_only(history)?;
    ack_lease_ref_isolation(history)?;
    bootstrap_current_authority(history)?;
    fence_before_ready(history)?;
    grant_role_before_create(history)?;
    callbacks_cannot_resurrect(history)?;
    replacement_current_version(history)?;
    full_range_before_join(history)?;
    history_before_join(history)?;
    frontier_current_at_join(history)?;
    roots_receipts_before_join(history)?;
    no_authoritative_source_no_success(history)?;
    pending_initial_blocks_io(history)?;
    Ok(())
}

/// Independent reference state for bounded simulator inputs. Every admitted attempt keeps
/// its exact extent/version, including duplicate and unanswered writes. There is deliberately
/// no arena, coarse mode, maximum-version summary, or completed-operation history here.
#[derive(Debug, Default)]
pub(super) struct Uncertainty {
    fenced: Epoch,
    session: Option<(Epoch, u64)>,
    chunks: BTreeMap<ChunkIdx, ShadowChunk>,
    pub stats: UncertaintyEvents,
}

#[derive(Debug, Default)]
struct ShadowChunk {
    blocks: Block,
    records: Vec<(Extent, Version)>,
    restarted_at: Option<Epoch>,
}

#[derive(Debug, Default)]
pub(super) struct UncertaintyEvents {
    pub writes: u64,
    pub repairs: u64,
    pub prunes: u64,
    pub settles: u64,
}

pub(super) struct CheckedUncertainty {
    pub coarsened: bool,
    pub restarted_chunks: usize,
}

impl Uncertainty {
    pub fn add_chunk(&mut self, chunk: ChunkIdx, blocks: Block) {
        // Existing chunks retain every reason for uncertainty.
        self.chunks.entry(chunk).or_insert_with(|| ShadowChunk {
            blocks,
            ..ShadowChunk::default()
        });
    }

    pub fn remove_chunk(&mut self, chunk: ChunkIdx) {
        self.chunks.remove(&chunk);
    }

    pub fn restart(&mut self) {
        self.session = None;
        for c in self.chunks.values_mut() {
            c.records.clear();
            c.restarted_at = Some(self.fenced);
        }
    }

    fn prune(&mut self, chunk: ChunkIdx, below: Version) {
        if let Some(c) = self.chunks.get_mut(&chunk) {
            c.records.retain(|(_, version)| *version >= below);
            if c.restarted_at.is_some_and(|epoch| epoch < below.epoch) {
                c.restarted_at = None;
            }
        }
    }

    /// Admission is observed before I/O, not inferred from a successful response. Session
    /// and fence proof are tracked independently; a foreign or stale bound proves nothing.
    pub fn observe<P>(&mut self, m: &ToReplica<P>, action: &Action<P>, blocks: Block) {
        if let (Request::Hello { chunks }, Action::Fence { .. }) = (&m.body, action) {
            if m.epoch >= self.fenced {
                self.fenced = m.epoch;
                if self.session.is_none_or(|old| old < (m.epoch, m.session)) {
                    self.session = Some((m.epoch, m.session));
                }
                for &chunk in chunks {
                    self.add_chunk(chunk, blocks);
                }
            }
            return;
        }
        let current = self.session == Some((m.epoch, m.session)) && m.epoch == self.fenced;
        match (&m.body, action) {
            (
                Request::Write {
                    chunk,
                    ext,
                    version,
                    prune,
                    ..
                },
                Action::Write { .. },
            ) => {
                self.stats.writes += 1;
                self.stats.repairs += u64::from(prune.is_none());
                let proof = prune.filter(|bound| current && bound.epoch == m.epoch);
                // Original exact-record semantics: retain the accepted attempt first,
                // then apply only independently valid strict completion proof.
                if let Some(c) = self.chunks.get_mut(chunk) {
                    c.records.push((*ext, *version));
                }
                if let Some(below) = proof {
                    self.stats.prunes += 1;
                    self.prune(*chunk, below);
                }
            }
            (Request::Settle { chunk, below }, Action::Reply(Response::Ok))
                if current && below.epoch == m.epoch =>
            {
                self.stats.settles += 1;
                self.prune(*chunk, *below);
            }
            (Request::BeginResync { chunk }, Action::Reply(Response::Ok)) => {
                self.add_chunk(*chunk, blocks);
            }
            _ => {}
        }
    }

    /// Check the live demand and retained allocation before constructing another report.
    pub fn check_core(
        &self,
        core: &ReplicaCore,
        vol: VolumeId,
    ) -> Result<CheckedUncertainty, String> {
        let stats = core.uncertainty_stats(vol);
        let budget = core.budget() as usize;
        if stats.chunks > budget
            || stats.records > budget.saturating_sub(stats.chunks)
            || stats.allocated_slots > budget
            || stats.records > stats.allocated_slots
        {
            return Err(format!(
                "uncertainty budget exceeded: chunks {} records {} allocated {} budget {budget}",
                stats.chunks, stats.records, stats.allocated_slots
            ));
        }
        let report = core.report(vol);
        let extents = report
            .iter()
            .map(|(_, extents)| extents.len())
            .sum::<usize>();
        if report.len() > budget || extents > budget {
            return Err(format!(
                "uncertainty budget exceeded: report rows {} extents {extents} budget {budget}",
                report.len()
            ));
        }
        self.check_report(&report)?;
        Ok(CheckedUncertainty {
            coarsened: self.chunks.values().map(|c| c.records.len()).sum::<usize>() > stats.records,
            restarted_chunks: self
                .chunks
                .values()
                .filter(|c| c.restarted_at.is_some())
                .count(),
        })
    }

    pub fn check_report(&self, report: &[(ChunkIdx, Vec<Extent>)]) -> Result<(), String> {
        if report.len() != self.chunks.len() {
            return Err("uncertainty not covered: held chunk rows differ".to_string());
        }
        for ((&chunk, expected), (reported_chunk, extents)) in self.chunks.iter().zip(report) {
            if chunk != *reported_chunk {
                return Err(format!("uncertainty not covered: chunk {chunk} has no row"));
            }
            let mut previous_end = 0;
            for extent in extents {
                let Some(end) = extent.start.checked_add(extent.len) else {
                    return Err(format!(
                        "uncertainty not covered: malformed chunk {chunk} row"
                    ));
                };
                if extent.len == 0 || extent.start < previous_end || end > expected.blocks {
                    return Err(format!(
                        "uncertainty not covered: malformed chunk {chunk} row"
                    ));
                }
                previous_end = end;
            }
            let missing = if expected.restarted_at.is_some() {
                (!covers(extents, Extent::new(0, expected.blocks))).then_some("restart")
            } else {
                expected
                    .records
                    .iter()
                    .find_map(|(extent, _)| (!covers(extents, *extent)).then_some("accepted write"))
            };
            if let Some(reason) = missing {
                return Err(format!("uncertainty not covered: chunk {chunk} {reason}"));
            }
        }
        Ok(())
    }
}

/// Interval containment, independent of the producer's ExtentSet and coarsening algorithms.
fn covers(report: &[Extent], expected: Extent) -> bool {
    let mut next = expected.start;
    for extent in report {
        if extent.start > next {
            break;
        }
        next = next.max(extent.end());
        if next >= expected.end() {
            return true;
        }
    }
    false
}

/// Validate an entire Hello answer independently of Target::valid_fenced. The required set
/// is the one captured when the pending Hello was sent, even after placement changes.
pub(super) fn valid_fenced<P>(
    body: &Response<P>,
    required: &[ChunkIdx],
    chunks: u32,
    blocks: Block,
) -> bool {
    let Response::Fenced { uncertain } = body else {
        return false;
    };
    let mut required = required.iter().copied().peekable();
    let mut previous_chunk = None;
    let mut total = 0usize;
    if uncertain.len() > UNCERTAINTY_BUDGET as usize {
        return false;
    }
    for (chunk, extents) in uncertain {
        if *chunk >= chunks || previous_chunk.is_some_and(|previous| previous >= *chunk) {
            return false;
        }
        previous_chunk = Some(*chunk);
        if required.peek().is_some_and(|needed| *needed < *chunk) {
            return false;
        }
        if required.peek() == Some(chunk) {
            required.next();
        }
        let Some(count) = total.checked_add(extents.len()) else {
            return false;
        };
        total = count;
        if total > UNCERTAINTY_BUDGET as usize {
            return false;
        }
        let mut previous_end = 0;
        for extent in extents {
            let Some(end) = extent.start.checked_add(extent.len) else {
                return false;
            };
            if extent.len == 0 || extent.start < previous_end || end > blocks {
                return false;
            }
            previous_end = end;
        }
    }
    required.next().is_none()
        && uncertain
            .len()
            .checked_add(total)
            .and_then(|n| n.checked_mul(8))
            .and_then(|n| n.checked_add(13))
            .is_some_and(|body| body <= 1_048_704)
}

pub(super) fn check_fenced_authority(
    before: &Option<FencedAuthority>,
    after: &Option<FencedAuthority>,
) -> Result<(), String> {
    if before != after {
        return Err(
            "invalid Fenced accepted: authority changed after invalid Hello answer".to_string(),
        );
    }
    Ok(())
}

/// One operation on a block, with real (simulator) times.
#[derive(Debug, Clone, Copy)]
pub struct COp {
    pub invoke: u64,
    /// Completion time. For an optional operation, the latest time it may take effect.
    pub ret: u64,
    pub kind: CKind,
    /// The operation may also never take effect (a write without an answer).
    pub optional: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CKind {
    Read(Value),
    Write(Value),
}

/// Most operations per block the checker accepts.
pub const MAX_OPS: usize = 128;

/// Checks one block's history, starting from value 0. Returns an explanation on failure.
pub fn check_register(ops: &[COp]) -> Result<(), String> {
    assert!(ops.len() <= MAX_OPS, "too many operations for one block");
    let mut ops = ops.to_vec();
    ops.sort_by_key(|o| (o.invoke, o.ret));
    let all: u128 = if ops.len() == 128 {
        u128::MAX
    } else {
        (1u128 << ops.len()) - 1
    };
    let mut seen = HashSet::new();
    let mut deepest = 0u128;
    if search(&ops, 0, 0, all, &mut seen, &mut deepest) {
        return Ok(());
    }
    // Explain from the longest prefix found: the first operation that could not be placed.
    let stuck: Vec<String> = (0..ops.len())
        .filter(|i| deepest & (1 << i) == 0)
        .take(6)
        .map(|i| format!("{:?}", ops[i]))
        .collect();
    Err(format!(
        "not linearizable; placed {} of {} operations; next unplaced: {}",
        deepest.count_ones(),
        ops.len(),
        stuck.join(", ")
    ))
}

fn search(
    ops: &[COp],
    done: u128,
    value: Value,
    all: u128,
    seen: &mut HashSet<(u128, Value)>,
    deepest: &mut u128,
) -> bool {
    if done == all {
        return true;
    }
    if !seen.insert((done, value)) {
        return false;
    }
    if done.count_ones() > deepest.count_ones() {
        *deepest = done;
    }
    // An operation can go next only if it was invoked before every other open operation
    // returned.
    let open = |i: usize| done & (1 << i) == 0;
    let mut first_ret = u64::MAX;
    let mut second_ret = u64::MAX;
    let mut first_idx = usize::MAX;
    for (i, o) in ops.iter().enumerate().filter(|(i, _)| open(*i)) {
        if o.ret < first_ret {
            second_ret = first_ret;
            first_ret = o.ret;
            first_idx = i;
        } else if o.ret < second_ret {
            second_ret = o.ret;
        }
    }
    for (i, o) in ops.iter().enumerate() {
        if !open(i) {
            continue;
        }
        let others_ret = if i == first_idx {
            second_ret
        } else {
            first_ret
        };
        if o.invoke > others_ret {
            // Sorted by invocation: no later operation can go first either.
            break;
        }
        let next = done | (1 << i);
        match o.kind {
            CKind::Read(v) if v == value => {
                if search(ops, next, value, all, seen, deepest) {
                    return true;
                }
            }
            CKind::Read(_) => {}
            CKind::Write(v) => {
                if search(ops, next, v, all, seen, deepest) {
                    return true;
                }
            }
        }
        if o.optional && search(ops, next, value, all, seen, deepest) {
            return true;
        }
    }
    false
}

#[cfg(test)]
mod tests {
    use super::*;

    fn op(invoke: u64, ret: u64, kind: CKind) -> COp {
        COp {
            invoke,
            ret,
            kind,
            optional: false,
        }
    }

    fn opt(invoke: u64, deadline: u64, v: Value) -> COp {
        COp {
            invoke,
            ret: deadline,
            kind: CKind::Write(v),
            optional: true,
        }
    }

    use CKind::{Read as R, Write as W};

    #[test]
    fn sequential_histories() {
        assert!(check_register(&[op(0, 1, W(1)), op(2, 3, R(1))]).is_ok());
        assert!(check_register(&[op(0, 1, R(0)), op(2, 3, W(1)), op(4, 5, R(1))]).is_ok());
        // A stale read after a completed write.
        assert!(check_register(&[op(0, 1, W(1)), op(2, 3, R(0))]).is_err());
        // Reading a value nobody wrote.
        assert!(check_register(&[op(0, 1, R(7))]).is_err());
    }

    #[test]
    fn concurrent_operations_may_go_either_way() {
        // A read overlapping a write may see either value.
        assert!(check_register(&[op(0, 10, W(1)), op(2, 3, R(0))]).is_ok());
        assert!(check_register(&[op(0, 10, W(1)), op(2, 3, R(1))]).is_ok());
        // But once a read saw the new value, a later read cannot see the old one.
        assert!(check_register(&[op(0, 10, W(1)), op(2, 3, R(1)), op(4, 5, R(0))]).is_err());
    }

    #[test]
    fn optional_writes() {
        // An unanswered write may take effect...
        assert!(check_register(&[opt(0, u64::MAX, 1), op(5, 6, R(1))]).is_ok());
        // ...or not...
        assert!(check_register(&[opt(0, u64::MAX, 1), op(5, 6, R(0))]).is_ok());
        // ...but not both, in that order.
        assert!(check_register(&[opt(0, u64::MAX, 1), op(5, 6, R(1)), op(7, 8, R(0))]).is_err());
        // And not after its deadline: here, after a newer write completed and was read.
        assert!(
            check_register(&[opt(0, 4, 1), op(2, 4, W(2)), op(5, 6, R(2)), op(7, 8, R(1))])
                .is_err()
        );
        assert!(check_register(&[opt(0, 4, 1), op(2, 4, W(2)), op(5, 6, R(2))]).is_ok());
    }
}

/// Append-only oracle journal. Fault entries come from the scripted environment (and
/// observed backend failures), never from the admission state's own healthy predicate.
#[derive(Debug, Clone, Copy)]
pub(super) enum ClockEvent {
    Delivery {
        permit: usize,
        real: u64,
    },
    Fault {
        node: u32,
        process: u64,
        real: u64,
    },
    Admission {
        node: u32,
        process: u64,
        generation: u64,
        real: u64,
        success: bool,
    },
}

pub(super) fn check_clock_history(history: &[ClockEvent]) -> Result<(), String> {
    let mut faults = std::collections::BTreeSet::new();
    let mut last_real = 0;
    let mut consumed = std::collections::BTreeSet::new();
    for (index, event) in history.iter().enumerate() {
        let real = match *event {
            ClockEvent::Delivery { permit, real } => {
                if permit >= index
                    || !matches!(
                        history.get(permit),
                        Some(ClockEvent::Admission { success: true, .. })
                    )
                    || !consumed.insert(permit)
                {
                    return Err(
                        "clock admission invariant: delivery lacks a unique earlier success permit"
                            .into(),
                    );
                }
                real
            }
            ClockEvent::Fault {
                node,
                process,
                real,
            } => {
                faults.insert((node, process));
                real
            }
            ClockEvent::Admission {
                node,
                process,
                generation,
                real,
                success,
            } => {
                if generation != 0 || faults.contains(&(node, process)) {
                    return Err(format!(
                        "clock admission invariant: node {node} process {process} generation {generation} {} after fault at ideal time {real}",
                        if success {
                            "success permit"
                        } else {
                            "session/dispatch"
                        }
                    ));
                }
                real
            }
        };
        if real < last_real {
            return Err("clock history rewound ideal time".into());
        }
        last_real = real;
    }
    Ok(())
}
