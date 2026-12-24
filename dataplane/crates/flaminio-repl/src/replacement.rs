//! The chunks' membership by exact store, and the replacement of a store its node lost.
//!
//! [`crate::target::Target`] knows a chunk's replicas by node. This module holds what it does not
//! see: which store of the node is meant. It orders the rows the metadata service answers with,
//! names the stores of a change the target proposes, gives each session its role, and drives a
//! replacement: request it once the lost store is out of the ISR, copy the whole chunk, join the
//! new store, and only then drop the old one. The node engine and the simulator
//! (`sim::replacement`) run the same code.

use std::collections::BTreeSet;

use crate::meta::{ChunkMeta, IsrChange, MAX_CHANGES_PER_REQUEST, MAX_RELEASED};
use crate::msg::ChunkRecord;
use crate::types::{
    ChunkIdx, Epoch, NodeId, OperationId, ReplicaRef, Role, StoreGeneration, StoreId,
};

/// A requested move of a chunk's replica: to another node, or (`replacement`) to the store that
/// took the place of a lost one on the same node.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Move {
    pub from: ReplicaRef,
    pub to: ReplicaRef,
    pub operation: OperationId,
    pub replacement: bool,
}

/// One chunk's membership, as the metadata service recorded it.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Row {
    /// During a replacement, the lost store and its successor: two stores of one node.
    pub replicas: Vec<ReplicaRef>,
    pub isr: Vec<ReplicaRef>,
    pub version: u64,
    pub moving: Option<Move>,
    /// Initial replicas that have not confirmed their empty chunk yet.
    pub pending_initial: u32,
    /// Stores that moves and replacements released, and that have not confirmed deleting their
    /// copies.
    pub released: usize,
}

impl Row {
    fn replacement(&self) -> Option<Move> {
        self.moving.filter(|m| m.replacement)
    }

    /// The chunk as [`crate::target::Target`] sees it: a node once, and no replacement, which
    /// this module drives.
    pub fn view(&self) -> ChunkMeta {
        let mut replicas = Vec::with_capacity(self.replicas.len());
        for r in &self.replicas {
            if !replicas.contains(&r.node) {
                replicas.push(r.node);
            }
        }
        ChunkMeta {
            replicas,
            isr: self.isr.iter().map(|r| r.node).collect(),
            isr_ver: self.version,
            moving: self
                .moving
                .filter(|m| !m.replacement)
                .map(|m| (m.from.node, m.to.node)),
        }
    }

    /// The role that the metadata service grants to node `n`'s store now. A session granted
    /// another one is to be opened again.
    pub fn role(&self, n: NodeId) -> Option<Role> {
        let on = |refs: &[ReplicaRef]| refs.iter().any(|r| r.node == n);
        if on(&self.isr) {
            return Some(Role::Member);
        }
        match self.moving.filter(|m| m.to.node == n) {
            Some(m) if !m.replacement => Some(Role::MoveDest),
            Some(m) if !self.replicas.contains(&m.to) => Some(Role::ReplacementDest),
            _ => on(&self.replicas).then_some(Role::Rejoin),
        }
    }

    /// Whether `new`, read from the metadata service, is not older than this row.
    fn accepts(&self, new: &Row) -> bool {
        if new.version != self.version {
            return new.version > self.version;
        }
        // A requested move has no version of its own. It ends only with an ISR change, so a row
        // without the one held here was read before it. Initial replicas only ever confirm, so a
        // row with more of them pending is older too.
        !(self.moving.is_some() && new.moving.is_none())
            && new.pending_initial <= self.pending_initial
    }
}

/// One chunk's `ChangeIsr` step, naming exact stores.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Change {
    pub chunk: ChunkIdx,
    pub expected_ver: u64,
    pub isr: Vec<ReplicaRef>,
    /// The new replica set, if it changes.
    pub replicas: Option<Vec<ReplicaRef>>,
    /// The move under way, if any: the change is refused once it is another one.
    pub operation: Option<OperationId>,
}

/// A named change as it was sent to the metadata service, for [`crate::target::Target::proposed`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Proposal {
    pub chunk: ChunkIdx,
    /// The chunk's record once the change is applied.
    pub record: ChunkRecord,
    /// The replicas that the change drops.
    pub drops: BTreeSet<ReplicaRef>,
    /// The ISR members that it leaves out.
    pub leaves: BTreeSet<ReplicaRef>,
}

/// The metadata request that advances a replacement.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Step {
    /// The new stores are in the ISR: drop the old ones.
    Drop(Vec<Change>),
    /// Request the replacement of a lost store that is out of the ISR.
    Start {
        chunk: ChunkIdx,
        expected_ver: u64,
        old: ReplicaRef,
        new: ReplicaRef,
        generation: StoreGeneration,
    },
}

/// Injected bugs, which the simulator must catch.
#[cfg(test)]
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Bugs {
    /// Copy only what the target recorded as missed since the lost store failed.
    pub replacement_dirty_only: bool,
    /// Put the new store in the ISR before it has any data.
    pub promote_blank_source: bool,
    /// Name the replica set again when a new store that joined before rejoins.
    pub rejoin_names_replicas: bool,
    /// Name chunks in a Hello that the node's new store is not assigned.
    pub hello_names_lost_copies: bool,
    /// Ask again for a refused change at once, ahead of every other chunk's.
    pub refused_first: bool,
    /// Let the old store stand for the chunk again when it returns during its replacement.
    pub old_store_stands: bool,
}

/// Every chunk of a target's volume.
#[derive(Debug, Clone, Default)]
pub struct Membership {
    rows: Vec<Row>,
    /// Chunks whose last request failed, until [`Membership::retry_refused`].
    refused: BTreeSet<ChunkIdx>,
    /// Nodes with no room for another copy, until [`Membership::retry_refused`].
    full: BTreeSet<NodeId>,
    /// Where [`Membership::next_step`] starts: after the last refused chunk, so that many
    /// refused ones do not take every turn.
    next: usize,
    #[cfg(test)]
    pub bugs: Bugs,
}

impl Membership {
    pub fn new(rows: Vec<Row>) -> Self {
        Self {
            rows,
            refused: BTreeSet::new(),
            full: BTreeSet::new(),
            next: 0,
            #[cfg(test)]
            bugs: Bugs::default(),
        }
    }

    pub fn rows(&self) -> &[Row] {
        &self.rows
    }

    /// Takes a row the metadata service answered with, unless it is older than the one held:
    /// answers cross in flight.
    ///
    /// Returns the node whose store a replacement recorded in it has begun to replace. The
    /// target must forget what it knows of the old store
    /// ([`crate::target::Target::require_full_copy`]) **before** it sees the new row: else it may
    /// propose the old store's finished resync as the new, empty store's.
    #[must_use]
    pub fn merge(&mut self, chunk: ChunkIdx, new: Row) -> Option<NodeId> {
        let row = self.rows.get_mut(chunk as usize)?;
        if !row.accepts(&new) {
            return None;
        }
        let old = std::mem::replace(row, new).replacement();
        #[cfg(test)]
        if self.bugs.replacement_dirty_only {
            return None;
        }
        let begun = row.replacement()?;
        (old.map(|m| m.operation) != Some(begun.operation)).then_some(begun.to.node)
    }

    /// The chunks that node `n`, whose store is `store` now, held on a store it lost, and whose
    /// replacement by the current one has not begun ([`crate::target::Target::withhold`]). Once
    /// a replacement has begun only its new store will do: the old one, back, could join no more.
    pub fn withheld(&self, n: NodeId, store: StoreId) -> BTreeSet<ChunkIdx> {
        #[cfg(test)]
        if self.bugs.hello_names_lost_copies {
            return BTreeSet::new();
        }
        let current = ReplicaRef::new(n, store);
        let lost = |row: &Row| {
            let replacement = row.replacement().filter(|m| m.to.node == n);
            #[cfg(test)]
            let replacement = replacement.filter(|_| !self.bugs.old_store_stands);
            row.replicas.iter().any(|r| r.node == n)
                && row.moving.is_none_or(|m| m.to != current)
                && (replacement.is_some() || !row.replicas.contains(&current))
        };
        (0..)
            .zip(&self.rows)
            .filter_map(|(i, row)| lost(row).then_some(i))
            .collect()
    }

    /// Names the stores of the changes a target proposes. `observed` is the store each node
    /// last registered. A change decided for another version of its chunk, or adding a member
    /// whose store is not the node's current one, is left out: the target proposes it again
    /// after the next refresh.
    pub fn name_changes(
        &self,
        changes: &[IsrChange],
        observed: impl Fn(NodeId) -> Option<StoreId>,
    ) -> Vec<Change> {
        changes
            .iter()
            .filter_map(|c| self.name_change(c, &observed))
            .collect()
    }

    fn name_change(
        &self,
        change: &IsrChange,
        observed: &impl Fn(NodeId) -> Option<StoreId>,
    ) -> Option<Change> {
        let row = self.rows.get(change.chunk as usize)?;
        // Refs of another version may name a store this change was not decided for.
        if row.version != change.expected_ver {
            return None;
        }
        let of = |refs: &[ReplicaRef], n: NodeId| {
            let current = observed(n).map(|store| ReplicaRef::new(n, store));
            current
                .filter(|r| refs.contains(r))
                .or_else(|| refs.iter().copied().find(|r| r.node == n))
        };
        let dest = row.replacement().map(|m| m.to);
        let mut isr = Vec::with_capacity(change.new_isr.len());
        let mut joins = false;
        for &n in &change.new_isr {
            if let Some(member) = of(&row.isr, n) {
                isr.push(member);
                continue;
            }
            // The target proposes a join once its resync is complete: that session was with the
            // node's current store.
            let joining = match dest {
                Some(to) if to.node == n => {
                    joins = true;
                    to
                }
                _ => row
                    .moving
                    .map(|m| m.to)
                    .filter(|to| to.node == n)
                    .or_else(|| of(&row.replicas, n))?,
            };
            if observed(n) != Some(joining.store) {
                return None;
            }
            isr.push(joining);
        }
        let replicas = if joins {
            // The new store becomes a replica as it joins, beside the old one. If it failed and
            // joins again before the old one is dropped, it already is.
            let to = dest?;
            let present = row.replicas.contains(&to);
            #[cfg(test)]
            let present = present && !self.bugs.rejoin_names_replicas;
            (!present).then(|| {
                let mut all = row.replicas.clone();
                if !all.contains(&to) {
                    all.push(to);
                }
                all
            })
        } else {
            match &change.new_replicas {
                None => None,
                Some(nodes) => Some(
                    nodes
                        .iter()
                        .map(|&n| {
                            of(&row.replicas, n).or_else(|| {
                                let m = row.moving?;
                                [m.to, m.from].into_iter().find(|r| r.node == n)
                            })
                        })
                        .collect::<Option<Vec<_>>>()?,
                ),
            }
        };
        Some(Change {
            chunk: change.chunk,
            expected_ver: change.expected_ver,
            isr,
            replicas,
            operation: row.moving.map(|m| m.operation),
        })
    }

    /// What `changes`, named by [`Membership::name_changes`] and sent at `epoch`, would leave.
    pub fn proposals(&self, epoch: Epoch, changes: &[Change]) -> Vec<Proposal> {
        let set = |refs: &[ReplicaRef]| refs.iter().copied().collect::<BTreeSet<_>>();
        let proposal = |c: &Change| {
            let row = self.rows.get(c.chunk as usize)?;
            let (replicas, isr) = (set(&row.replicas), set(&c.isr));
            let after = c.replicas.as_deref().map_or_else(|| replicas.clone(), set);
            Some(Proposal {
                chunk: c.chunk,
                drops: &replicas - &after,
                leaves: &set(&row.isr) - &isr,
                record: ChunkRecord {
                    epoch,
                    isr_ver: c.expected_ver + 1,
                    replicas: after,
                    isr,
                },
            })
        };
        changes.iter().filter_map(proposal).collect()
    }

    /// The metadata service did not apply the last request for these chunks. Leaves them out of
    /// [`Membership::next_step`], so that one chunk that cannot be replaced neither holds up the
    /// others nor has the target ask without a pause.
    pub fn refuse(&mut self, chunks: &[ChunkIdx]) {
        #[cfg(test)]
        if self.bugs.refused_first {
            return;
        }
        self.refused.extend(chunks);
        self.next = chunks.last().map_or(self.next, |&c| c as usize + 1);
    }

    /// `node`'s new store has no room for the copy of `chunk`, nor then for the next chunk's: no
    /// replacement of a copy on it starts until [`Membership::retry_refused`].
    pub fn refuse_full(&mut self, chunk: ChunkIdx, node: NodeId) {
        self.refuse(&[chunk]);
        self.full.insert(node);
    }

    /// The volume was read again: the refused requests may be made again.
    pub fn retry_refused(&mut self) {
        self.refused.clear();
        self.full.clear();
    }

    /// The next request that advances a replacement. One is outstanding at a time.
    pub fn next_step(
        &self,
        min_isr: usize,
        observed: impl Fn(NodeId) -> Option<(StoreId, StoreGeneration)>,
    ) -> Option<Step> {
        let in_turn = || {
            let rows = self.rows.iter().enumerate();
            let start = self.next.min(self.rows.len());
            rows.clone().skip(start).chain(rows.take(start))
        };
        let mut drops = Vec::new();
        for (i, row) in in_turn() {
            let Some(m) = row
                .replacement()
                .filter(|_| !self.refused.contains(&(i as ChunkIdx)))
            else {
                continue;
            };
            let change = |isr: Vec<ReplicaRef>, replicas: Vec<ReplicaRef>| Change {
                chunk: i as ChunkIdx,
                expected_ver: row.version,
                isr,
                replicas: Some(replicas),
                operation: Some(m.operation),
            };
            #[cfg(test)]
            if self.bugs.promote_blank_source && !row.replicas.contains(&m.to) {
                let with = |refs: &[ReplicaRef]| [refs, &[m.to]].concat();
                drops.push(change(with(&row.isr), with(&row.replicas)));
                continue;
            }
            if row.isr.contains(&m.to) && row.replicas.contains(&m.from) {
                let left = row.replicas.iter().copied().filter(|r| *r != m.from);
                drops.push(change(row.isr.clone(), left.collect()));
            }
        }
        if !drops.is_empty() {
            drops.truncate(MAX_CHANGES_PER_REQUEST);
            return Some(Step::Drop(drops));
        }
        for (i, row) in in_turn() {
            if row.pending_initial > 0
                || row.moving.is_some()
                || row.isr.len() < min_isr
                || row.released >= MAX_RELEASED
                || self.refused.contains(&(i as ChunkIdx))
            {
                continue;
            }
            for &old in row.replicas.iter().filter(|r| !row.isr.contains(r)) {
                if let Some((store, generation)) = observed(old.node)
                    && store != old.store
                    && store != [0; 16]
                    && generation != 0
                    && !self.full.contains(&old.node)
                {
                    return Some(Step::Start {
                        chunk: i as ChunkIdx,
                        expected_ver: row.version,
                        old,
                        new: ReplicaRef::new(old.node, store),
                        generation,
                    });
                }
            }
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn r(node: NodeId, store: u8) -> ReplicaRef {
        ReplicaRef::new(node, [store; 16])
    }

    fn row(replicas: &[ReplicaRef], isr: &[ReplicaRef]) -> Row {
        Row {
            replicas: replicas.to_vec(),
            isr: isr.to_vec(),
            version: 3,
            ..Row::default()
        }
    }

    fn replacing(mut row: Row, from: ReplicaRef, to: ReplicaRef) -> Row {
        row.moving = Some(Move {
            from,
            to,
            operation: [7; 16],
            replacement: true,
        });
        row
    }

    fn propose(row: &Row, isr: &[NodeId]) -> Vec<Change> {
        let change = IsrChange {
            chunk: 0,
            expected_ver: 3,
            new_isr: isr.iter().copied().collect(),
            new_replicas: None,
        };
        // Node 1's store is now 9.
        Membership::new(vec![row.clone()])
            .name_changes(&[change], |n| Some([if n == 1 { 9 } else { n as u8 }; 16]))
    }

    #[test]
    fn older_rows_are_ignored() {
        let base = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        let moving = replacing(base.clone(), r(1, 1), r(1, 9));
        let ended = Row {
            version: 4,
            ..base.clone()
        };
        let pending = Row {
            pending_initial: 1,
            ..base.clone()
        };
        let mut m = Membership::new(vec![pending.clone()]);
        // (answer, row held after it)
        for (new, held) in [
            (&base, &base),
            (&pending, &base),
            (&moving, &moving),
            (&base, &moving),
            (&ended, &ended),
            (&moving, &ended),
        ] {
            let begun = new
                .moving
                .filter(|_| held == new && m.rows()[0].moving.is_none());
            assert_eq!(m.merge(0, new.clone()), begun.map(|_| 1));
            assert_eq!(&m.rows()[0], held);
        }
        assert_eq!(m.merge(9, base), None);
        assert_eq!(m.rows().len(), 1);
    }

    #[test]
    fn a_chunk_that_cannot_be_replaced_waits_for_no_other() {
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        let full = Row {
            released: MAX_RELEASED,
            ..lost.clone()
        };
        let mut m = Membership::new(vec![full, lost.clone(), lost]);
        let next = |m: &Membership| match m.next_step(1, |n| (n == 1).then_some(([9; 16], 1))) {
            Some(Step::Start { chunk, .. }) => Some(chunk),
            _ => None,
        };
        assert_eq!(next(&m), Some(1));
        m.refuse(&[1]);
        assert_eq!(next(&m), Some(2));
        m.refuse(&[2]);
        assert_eq!(next(&m), None, "asked again before the volume was read");
        m.retry_refused();
        assert_eq!(next(&m), Some(1));
    }

    #[test]
    fn a_full_node_is_asked_once_and_holds_up_no_other() {
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        let elsewhere = row(&[r(0, 0), r(2, 2)], &[r(0, 0)]);
        let mut m = Membership::new(vec![lost.clone(), lost, elsewhere]);
        let next = |m: &Membership| match m.next_step(1, |n| (n > 0).then_some(([9; 16], 1))) {
            Some(Step::Start { chunk, .. }) => Some(chunk),
            _ => None,
        };
        assert_eq!(next(&m), Some(0));
        m.refuse_full(0, 1);
        assert_eq!(next(&m), Some(2));
        m.refuse_full(2, 2);
        assert_eq!(next(&m), None);
        m.retry_refused();
        assert_eq!(next(&m), Some(0));
    }

    #[test]
    fn only_the_nodes_current_store_joins() {
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        // Without a replacement, the new store may not join in the old one's name.
        assert!(propose(&lost, &[0, 1]).is_empty());
        // Changes that add nobody go through, and keep the exact members.
        assert_eq!(propose(&lost, &[0])[0].isr, [r(0, 0)]);
        // A replacement by a store that was lost too may not join either.
        assert!(propose(&replacing(lost.clone(), r(1, 1), r(1, 8)), &[0, 1]).is_empty());

        let join = propose(&replacing(lost, r(1, 1), r(1, 9)), &[0, 1]);
        assert_eq!(join[0].isr, [r(0, 0), r(1, 9)]);
        assert_eq!(
            join[0].replicas,
            Some(vec![r(0, 0), r(1, 1), r(1, 9)]),
            "beside the old one"
        );
        assert_eq!(join[0].operation, Some([7; 16]));
        // It failed after that, and joins again: the replica set stays.
        let failed = row(&[r(0, 0), r(1, 1), r(1, 9)], &[r(0, 0)]);
        let again = propose(&replacing(failed, r(1, 1), r(1, 9)), &[0, 1]);
        assert_eq!(again[0].isr, [r(0, 0), r(1, 9)]);
        assert_eq!(again[0].replicas, None);
    }

    #[test]
    fn a_change_that_cannot_be_named_does_not_hold_up_the_others() {
        let ok = row(&[r(0, 0), r(2, 2)], &[r(0, 0), r(2, 2)]);
        let m = Membership::new(vec![
            Row {
                version: 4,
                ..ok.clone()
            },
            ok,
        ]);
        let shrink = |chunk| IsrChange {
            chunk,
            expected_ver: 3,
            new_isr: [0].into(),
            new_replicas: None,
        };
        let named = m.name_changes(&[shrink(0), shrink(1), shrink(5)], |n| Some([n as u8; 16]));
        assert_eq!(named.iter().map(|c| c.chunk).collect::<Vec<_>>(), [1]);
    }

    #[test]
    fn a_replacement_starts_out_of_the_isr_and_drops_the_old_store_last() {
        let observed = |n: NodeId| Some(([if n == 1 { 9 } else { n as u8 }; 16], 2));
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0), r(1, 1)]);
        let step = |row: &Row| Membership::new(vec![row.clone()]).next_step(1, observed);
        assert_eq!(step(&lost), None, "still in the ISR");
        let out = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        let start = Step::Start {
            chunk: 0,
            expected_ver: 3,
            old: r(1, 1),
            new: r(1, 9),
            generation: 2,
        };
        assert_eq!(step(&out), Some(start));
        assert_eq!(
            Membership::new(vec![out.clone()]).next_step(2, observed),
            None,
            "below the minimum ISR"
        );

        let copying = replacing(out, r(1, 1), r(1, 9));
        assert_eq!(step(&copying), None);
        assert_eq!(copying.role(1), Some(Role::ReplacementDest));
        assert_eq!(copying.view().moving, None);

        let mut joined = copying;
        joined.replicas.push(r(1, 9));
        joined.isr.push(r(1, 9));
        assert_eq!(joined.role(1), Some(Role::Member));
        assert_eq!(joined.view().replicas, [0, 1], "one node");
        let Some(Step::Drop(drops)) = step(&joined) else {
            panic!("the old store stays");
        };
        assert_eq!(drops[0].replicas, Some(vec![r(0, 0), r(1, 9)]));
        assert_eq!(drops[0].isr, joined.isr);
    }

    #[test]
    fn drops_go_in_requests_the_service_accepts() {
        let joined = replacing(row(&[r(1, 1), r(1, 9)], &[r(1, 9)]), r(1, 1), r(1, 9));
        let m = Membership::new(vec![joined; MAX_CHANGES_PER_REQUEST + 1]);
        let Some(Step::Drop(drops)) = m.next_step(1, |_| None) else {
            panic!("nothing dropped");
        };
        assert_eq!(drops.len(), MAX_CHANGES_PER_REQUEST);
    }

    #[test]
    fn many_refused_chunks_do_not_take_every_turn() {
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        let mut m = Membership::new(vec![lost; 5]);
        let mut asked = Vec::new();
        // Two requests fit between refreshes.
        for _ in 0..3 {
            for _ in 0..2 {
                let step = m.next_step(1, |n| (n == 1).then_some(([9; 16], 1)));
                let Some(Step::Start { chunk, .. }) = step else {
                    panic!("no request");
                };
                m.refuse(&[chunk]);
                asked.push(chunk);
            }
            m.retry_refused();
        }
        assert_eq!(asked, [0, 1, 2, 3, 4, 0]);
    }

    #[test]
    fn only_the_new_store_will_do_once_a_replacement_has_begun() {
        let withheld = |row: &Row, store: u8| {
            !Membership::new(vec![row.clone()])
                .withheld(1, [store; 16])
                .is_empty()
        };
        let lost = row(&[r(0, 0), r(1, 1)], &[r(0, 0)]);
        assert!(!withheld(&lost, 1) && withheld(&lost, 9));
        let begun = replacing(lost, r(1, 1), r(1, 9));
        // Joined, and the old store not dropped yet.
        let both = row(&[r(0, 0), r(1, 1), r(1, 9)], &[r(0, 0), r(1, 9)]);
        let joined = replacing(both, r(1, 1), r(1, 9));
        for row in [begun, joined] {
            assert!(withheld(&row, 1), "the old store is back");
            assert!(!withheld(&row, 9));
        }
    }
}
