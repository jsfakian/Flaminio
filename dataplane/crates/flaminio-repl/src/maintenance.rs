//! The maintenance targets of a node (docs/issues/17, S9 to S14), without I/O.
//!
//! The metadata service lists the volumes whose records name the node as their maintenance target.
//! [`Maintainer`] decides which of them to start, a few at a time, and when each has to end. Its
//! driver makes the metadata calls and runs the targets.
//!
//! No rule here keeps a volume safe: a start applies only while the record names the node, under a
//! new epoch, and a client's attach deposes the target as any later epoch does.

use std::collections::{BTreeMap, BTreeSet, VecDeque};

use crate::meta::{Hold, VolumeMeta};
use crate::types::{Epoch, NodeId, Time};

/// How long a start that failed after it took its epoch keeps its volume from another.
pub const BACK_OFF: Time = 300_000_000;
/// A call not answered for this long is given up at the next listing.
pub const CALL_LIMIT: Time = 10_000_000;
/// The entries that the metadata service puts in one listing, and the volumes kept waiting here.
pub const MAX_LISTED: usize = 1024;
/// While this many ends are in flight, a listing sends no other.
const MAX_ENDS: usize = 16;
/// The reads begun from one listing, for each place under the limit. Only a read leads to a start.
const READS_PER_PLACE: usize = 2;

/// Why a maintenance target ended.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum End {
    /// No move is pending on the volume.
    NoWork,
    /// A later epoch was given out.
    Deposed,
    /// The volume was deleted.
    Gone,
    /// Root, or a client's attach on this node, ended it.
    Detached,
    /// The start took its epoch, and no target ran.
    StartFailed,
}

/// What the driver does next.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Output<K> {
    /// Read the volume, for [`Maintainer::on_view`].
    Get(K),
    /// Take a new epoch and its token, for [`Maintainer::on_started`].
    StartMaintenance(K),
    /// End the record's maintenance at this epoch, for [`Maintainer::on_end_answered`].
    EndMaintenance(K, Epoch),
    /// Start a target, without a device, from this view. [`Maintainer::on_ended`] follows, once,
    /// whether it runs or not.
    Start { vol: K, view: VolumeMeta },
    /// End the running target. Given again at the next view, until [`Maintainer::on_ended`].
    End { vol: K, why: End },
}

/// A volume that holds one of the places under the limit.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum State {
    /// Listed at this epoch, and being read.
    Reading { epoch: Epoch, since: Time },
    /// Listed at this epoch, and its new one was asked for.
    Starting { epoch: Epoch, since: Time },
    /// Its target was handed to the driver. It is being read if `read` says since when.
    Running { epoch: Epoch, read: Option<Time> },
}

/// The last maintenance of a volume that ended here.
#[derive(Debug, Clone, Copy)]
struct Ended {
    epoch: Epoch,
    /// After a failed start: no other before this time.
    not_before: Option<Time>,
    /// Its place among those to be ended again: when it ended, or its end was last sent.
    turn: u64,
}

/// One node's maintenance targets. `K` names a volume.
#[derive(Debug, Clone)]
pub struct Maintainer<K> {
    node: NodeId,
    limit: usize,
    volumes: BTreeMap<K, State>,
    /// The number of each volume's last read, from one counter for all volumes.
    tried: BTreeMap<K, u64>,
    attempts: u64,
    /// The rest of the last listing: those tried least recently first, then by name.
    waiting: VecDeque<(K, Epoch)>,
    /// How many of them may still be read before the next listing.
    reads: usize,
    ended: BTreeMap<K, Ended>,
    /// The end in flight of each volume: its number, and since when.
    ending: BTreeMap<K, (u64, Time)>,
    /// The epoch each volume was listed at before a start that failed, or got no answer.
    unsure: BTreeMap<K, Epoch>,
    busy: BTreeSet<K>,
    out: Vec<Output<K>>,
}

impl<K: Ord + Clone> Maintainer<K> {
    /// At most `limit` targets at a time, those being started included.
    pub fn new(node: NodeId, limit: usize) -> Self {
        Self {
            node,
            limit,
            volumes: BTreeMap::new(),
            tried: BTreeMap::new(),
            attempts: 0,
            waiting: VecDeque::new(),
            reads: 0,
            ended: BTreeMap::new(),
            ending: BTreeMap::new(),
            unsure: BTreeMap::new(),
            busy: BTreeSet::new(),
            out: Vec::new(),
        }
    }

    pub fn take_output(&mut self) -> Vec<Output<K>> {
        std::mem::take(&mut self.out)
    }

    /// The places taken under the limit.
    pub fn places(&self) -> usize {
        self.volumes.len()
    }

    /// The number of the volume's last read, never 0, if it has a place. A start has its read's.
    /// An answer to a call made under another number must not be reported.
    pub fn attempt(&self, vol: &K) -> Option<u64> {
        self.volumes.get(vol).and(self.tried.get(vol).copied())
    }

    /// The number of the volume's end in flight, for [`Maintainer::on_end_answered`].
    pub fn end_attempt(&self, vol: &K) -> Option<u64> {
        self.ending.get(vol).map(|&(attempt, _)| attempt)
    }

    /// A failed start keeps the volume from another.
    pub fn backs_off(&self, vol: &K, now: Time) -> bool {
        (self.ended.get(vol)).is_some_and(|e| e.not_before.is_some_and(|t| now < t))
    }

    /// The node has a target or an attach of the volume, or is deleting it: nothing starts there.
    /// For a volume whose maintenance target runs it changes nothing.
    pub fn busy(&mut self, vol: K, busy: bool) {
        if busy {
            self.busy.insert(vol);
        } else {
            self.busy.remove(&vol);
        }
    }

    /// The volumes that name this node as their maintenance target, with their epochs.
    ///
    /// A start that failed may have taken its epoch all the same. A later epoch listed after one
    /// is taken for that start's, so the maintenance ends there and the volume backs off. It may
    /// be the epoch of a new ask instead, which looks the same. Then that ask ends once: whoever
    /// asked asks again, and nothing is left here that would end the next one.
    ///
    /// However many volumes are listed, a listing begins a bounded number of calls. The others
    /// wait for a later one, behind those that have waited longer.
    pub fn on_list(&mut self, now: Time, list: &[(K, Epoch)]) {
        let listed: BTreeMap<&K, Epoch> = list.iter().map(|(k, epoch)| (k, *epoch)).collect();
        let waits = |since: Time| now.saturating_sub(since) < CALL_LIMIT;
        let unsure = &mut self.unsure;
        self.volumes.retain(|vol, state| match *state {
            State::Reading { since, .. } => waits(since),
            State::Starting { epoch, since } => {
                if !waits(since) {
                    unsure.insert(vol.clone(), epoch);
                }
                waits(since)
            }
            State::Running { .. } => true,
        });
        self.unsure.retain(|vol, _| listed.contains_key(vol));
        self.busy.retain(|vol| listed.contains_key(vol));
        self.ended.retain(|vol, ended| {
            ended.not_before.is_some_and(|t| now < t) || listed.get(vol) == Some(&ended.epoch)
        });
        self.ending.retain(|_, &mut (_, since)| waits(since));
        self.tried
            .retain(|vol, _| listed.contains_key(vol) || self.volumes.contains_key(vol));
        for (vol, state) in &mut self.volumes {
            if let State::Running { read, .. } = state
                && !read.is_some_and(waits)
            {
                *read = Some(now);
                self.attempts += 1;
                self.tried.insert(vol.clone(), self.attempts);
                self.out.push(Output::Get(vol.clone()));
            }
        }
        let mut again = Vec::new();
        let mut waiting = Vec::new();
        for (vol, epoch) in listed {
            if !self.volumes.contains_key(vol)
                && self.unsure.get(vol).is_some_and(|&before| before < epoch)
            {
                self.unsure.remove(vol);
                self.attempts += 1;
                let ended = Ended {
                    epoch,
                    not_before: Some(now.saturating_add(BACK_OFF)),
                    turn: self.attempts,
                };
                self.ended.insert(vol.clone(), ended);
            }
            if let Some(&ended) = self.ended.get(vol).filter(|e| e.epoch == epoch) {
                // The call that ended it was lost, or is still to be sent.
                if !self.ending.contains_key(vol) {
                    again.push((ended.turn, vol, ended));
                }
            } else if !self.volumes.contains_key(vol) {
                waiting.push((self.tried.get(vol).copied(), vol, epoch));
            }
        }
        again.sort_unstable_by_key(|&(turn, ..)| turn);
        again.truncate(MAX_ENDS.saturating_sub(self.ending.len()));
        for (_, vol, ended) in again {
            self.end(now, vol.clone(), ended.epoch, ended.not_before);
        }
        waiting.sort_unstable();
        waiting.truncate(MAX_LISTED);
        self.waiting = (waiting.into_iter())
            .map(|(_, vol, epoch)| (vol.clone(), epoch))
            .collect();
        self.reads = self.limit.saturating_mul(READS_PER_PLACE);
        self.fill(now);
    }

    /// The volume as the metadata service has it; `None` only if there is no such volume. A call
    /// that failed is for [`Maintainer::on_failed`].
    pub fn on_view(&mut self, now: Time, vol: K, view: Option<&VolumeMeta>) {
        match self.volumes.get_mut(&vol) {
            Some(State::Running { epoch, read }) => {
                *read = None;
                let epoch = *epoch;
                let why = match view {
                    None => End::Gone,
                    Some(v) if v.epoch > epoch => End::Deposed,
                    Some(v) if v.epoch == epoch && !v.has_work() => End::NoWork,
                    Some(_) => return,
                };
                self.out.push(Output::End { vol, why });
            }
            Some(&mut State::Reading { epoch, .. }) => {
                self.volumes.remove(&vol);
                if let Some(v) = view.filter(|v| v.epoch == epoch && self.named(v)) {
                    if !v.has_work() {
                        let not_before = self.ended.get(&vol).and_then(|e| e.not_before);
                        self.end(now, vol, epoch, not_before);
                    } else if !self.backs_off(&vol, now) && !self.busy.contains(&vol) {
                        self.volumes
                            .insert(vol.clone(), State::Starting { epoch, since: now });
                        self.out.push(Output::StartMaintenance(vol));
                    }
                }
                self.fill(now);
            }
            Some(State::Starting { .. }) | None => {}
        }
    }

    /// A read or a start failed. Its place is free at once, and the volume waits for the next
    /// listing, behind the others. A running target is read again then.
    pub fn on_failed(&mut self, now: Time, vol: &K) {
        match self.volumes.get_mut(vol) {
            None => return,
            Some(State::Running { read, .. }) => {
                *read = None;
                return;
            }
            Some(&mut State::Starting { epoch, .. }) => {
                self.unsure.insert(vol.clone(), epoch);
            }
            Some(State::Reading { .. }) => {}
        }
        self.volumes.remove(vol);
        self.fill(now);
    }

    /// A part of the volume's read came, and the next is asked for.
    pub fn on_page(&mut self, now: Time, vol: &K) {
        match self.volumes.get_mut(vol) {
            Some(State::Reading { since, .. }) => *since = now,
            Some(State::Running { read, .. }) => *read = Some(now),
            Some(State::Starting { .. }) | None => {}
        }
    }

    /// The answer to [`Output::StartMaintenance`], if it applied. One that comes after the call was
    /// given up starts nothing: the next listing has the volume at its new epoch, and ends it.
    pub fn on_started(&mut self, vol: K, view: &VolumeMeta) {
        if !matches!(self.volumes.get(&vol), Some(State::Starting { .. })) {
            return;
        }
        if !self.named(view) {
            self.volumes.remove(&vol);
            return;
        }
        let epoch = view.epoch;
        self.unsure.remove(&vol);
        self.volumes
            .insert(vol.clone(), State::Running { epoch, read: None });
        let view = view.clone();
        self.out.push(Output::Start { vol, view });
    }

    /// The target of [`Output::Start`] at `epoch` ended, or did not start. Any other is ignored.
    pub fn on_ended(&mut self, now: Time, vol: K, epoch: Epoch, why: End) {
        if !matches!(self.volumes.get(&vol), Some(State::Running { epoch: e, .. }) if *e == epoch) {
            return;
        }
        self.volumes.remove(&vol);
        if !matches!(why, End::Deposed | End::Gone) {
            let not_before = (why == End::StartFailed).then(|| now.saturating_add(BACK_OFF));
            self.end(now, vol, epoch, not_before);
        }
        self.fill(now);
    }

    /// The end numbered `attempt` was answered, or failed. One that did not apply is sent again
    /// while the record is listed.
    pub fn on_end_answered(&mut self, vol: &K, attempt: u64) {
        if self.end_attempt(vol) == Some(attempt) {
            self.ending.remove(vol);
        }
    }

    /// The volume's maintenance at `epoch` is over here. Its end is sent now, or, while an earlier
    /// one is in flight, at a later listing.
    fn end(&mut self, now: Time, vol: K, epoch: Epoch, not_before: Option<Time>) {
        self.attempts += 1;
        let ended = Ended {
            epoch,
            not_before,
            turn: self.attempts,
        };
        self.ended.insert(vol.clone(), ended);
        if !self.ending.contains_key(&vol) {
            self.ending.insert(vol.clone(), (self.attempts, now));
            self.out.push(Output::EndMaintenance(vol, epoch));
        }
    }

    fn named(&self, view: &VolumeMeta) -> bool {
        view.target == Some(self.node) && view.hold == Hold::Maintenance
    }

    /// Gives the free places to the volumes that wait, within the reads of a listing.
    fn fill(&mut self, now: Time) {
        while self.volumes.len() < self.limit && self.reads > 0 {
            let Some((vol, epoch)) = self.waiting.pop_front() else {
                return;
            };
            if self.busy.contains(&vol) {
                continue;
            }
            self.reads -= 1;
            self.attempts += 1;
            self.tried.insert(vol.clone(), self.attempts);
            self.volumes
                .insert(vol.clone(), State::Reading { epoch, since: now });
            self.out.push(Output::Get(vol));
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::meta::{MetaReply, MetaRequest, Metadata};

    const NODE: NodeId = 1;
    const SEC: Time = 1_000_000;

    /// A volume that names node 1 as its maintenance target at epoch 1, with a move or without.
    fn view(work: bool) -> VolumeMeta {
        let mut m = Metadata::default();
        m.create_volume(7, 0, 1, 4, vec![vec![1], vec![2]]);
        if work {
            m.handle(&MetaRequest::MoveReplica {
                vol: 7,
                chunk: 1,
                from: 2,
                to: 1,
            });
        }
        let MetaReply::Applied { view, .. } =
            m.handle(&MetaRequest::AttachMaintenance { vol: 7, node: NODE })
        else {
            unreachable!()
        };
        assert_eq!(view.has_work(), work);
        view
    }

    fn at(epoch: Epoch, work: bool) -> VolumeMeta {
        VolumeMeta {
            epoch,
            ..view(work)
        }
    }

    fn new(limit: usize) -> Maintainer<&'static str> {
        Maintainer::new(NODE, limit)
    }

    /// The end in flight of `vol` failed, or its answer does not matter.
    fn end_answered(m: &mut Maintainer<&'static str>, vol: &'static str) {
        let attempt = m.end_attempt(&vol).expect("an end in flight");
        m.on_end_answered(&vol, attempt);
    }

    /// `vol`, listed at epoch 1, runs at epoch 2.
    fn run(m: &mut Maintainer<&'static str>, now: Time, vol: &'static str) {
        m.on_list(now, &[(vol, 1)]);
        m.on_view(now, vol, Some(&at(1, true)));
        m.on_started(vol, &at(2, true));
        let view = at(2, true);
        assert_eq!(m.take_output().last(), Some(&Output::Start { vol, view }));
    }

    #[test]
    fn a_listed_volume_with_work_is_read_then_started() {
        let mut m = new(2);
        m.on_list(0, &[("a", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_view(0, "a", Some(&at(1, true)));
        assert_eq!(m.take_output(), [Output::StartMaintenance("a")]);
        m.on_started("a", &at(2, true));
        let view = at(2, true);
        assert_eq!(m.take_output(), [Output::Start { vol: "a", view }]);
    }

    #[test]
    fn a_record_that_does_not_name_the_node_at_the_listed_epoch_starts_nothing() {
        let other = VolumeMeta {
            target: Some(2),
            ..at(1, true)
        };
        let held = VolumeMeta {
            hold: Hold::Unmarked,
            ..at(1, true)
        };
        let unheld = VolumeMeta {
            hold: Hold::Unheld,
            ..at(1, true)
        };
        let later = at(2, true);
        for v in [None, Some(&other), Some(&held), Some(&unheld), Some(&later)] {
            let mut m = new(1);
            m.on_list(0, &[("a", 1)]);
            m.take_output();
            m.on_view(0, "a", v);
            assert_eq!(m.take_output(), [], "{v:?}");
            // Its place is free.
            m.on_list(0, &[("b", 1)]);
            assert_eq!(m.take_output(), [Output::Get("b")]);
        }
        let mut m = new(1);
        m.on_list(0, &[("a", 1)]);
        m.on_view(0, "a", Some(&at(1, true)));
        m.take_output();
        m.on_started("a", &held);
        assert_eq!(m.take_output(), []);
    }

    #[test]
    fn a_volume_without_work_takes_no_epoch_and_ends_its_maintenance() {
        let mut m = new(1);
        m.on_list(0, &[("a", 1), ("b", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_view(0, "a", Some(&at(1, false)));
        let end = Output::EndMaintenance("a", 1);
        assert_eq!(m.take_output(), [end, Output::Get("b")]);
    }

    #[test]
    fn a_busy_volume_is_passed_over() {
        let mut m = new(1);
        m.busy("a", true);
        m.on_list(0, &[("a", 1)]);
        assert_eq!(m.take_output(), []);
        m.busy("a", false);
        m.on_list(0, &[("a", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        // Busy since the listing.
        m.busy("a", true);
        m.on_view(0, "a", Some(&at(1, true)));
        assert_eq!(m.take_output(), []);
    }

    #[test]
    fn the_limit_counts_starts_and_targets_and_the_rest_wait_by_name() {
        let mut m = new(2);
        m.on_list(0, &[("c", 1), ("b", 1), ("a", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a"), Output::Get("b")]);
        m.on_view(0, "a", Some(&at(1, true)));
        m.on_started("a", &at(2, true));
        m.on_view(0, "b", Some(&at(1, true)));
        m.take_output();
        m.on_list(0, &[("a", 2), ("b", 1), ("c", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_ended(0, "a", 2, End::Deposed);
        assert_eq!(m.take_output(), [Output::Get("c")]);

        let mut none = new(0);
        none.on_list(0, &[("a", 1)]);
        assert_eq!(none.take_output(), []);
    }

    #[test]
    fn a_running_target_ends_with_its_work_its_epoch_or_its_volume() {
        for (view, why, ends) in [
            (Some(at(2, false)), End::NoWork, true),
            (Some(at(3, true)), End::Deposed, false),
            (None, End::Gone, false),
        ] {
            let mut m = new(1);
            run(&mut m, 0, "a");
            m.on_list(0, &[]);
            assert_eq!(m.take_output(), [Output::Get("a")]);
            // A read from before its start, and one with its move still pending.
            m.on_view(0, "a", Some(&at(1, false)));
            m.on_view(0, "a", Some(&at(2, true)));
            assert_eq!(m.take_output(), []);
            m.on_view(0, "a", view.as_ref());
            assert_eq!(m.take_output(), [Output::End { vol: "a", why }]);
            m.on_ended(0, "a", 2, why);
            let end = ends.then_some(Output::EndMaintenance("a", 2));
            assert_eq!(m.take_output(), Vec::from_iter(end));
        }
    }

    #[test]
    fn an_end_is_sent_again_while_the_record_stands_and_starts_nothing() {
        let mut m = new(1);
        run(&mut m, 0, "a");
        m.on_ended(0, "a", 2, End::Detached);
        assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
        end_answered(&mut m, "a");
        m.on_list(5 * SEC, &[("a", 2)]);
        assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
        // Asked of this node again.
        m.on_list(10 * SEC, &[("a", 3)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
    }

    #[test]
    fn a_failed_start_ends_the_maintenance_and_backs_off() {
        let mut m = new(1);
        run(&mut m, 0, "a");
        m.on_ended(SEC, "a", 2, End::StartFailed);
        // One report, for the epoch it holds.
        m.on_ended(SEC, "a", 2, End::StartFailed);
        assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
        end_answered(&mut m, "a");
        m.on_list(2 * SEC, &[("a", 2)]);
        assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
        // Unlisted for a while, then asked of this node again: read, not started.
        m.on_list(3 * SEC, &[]);
        let before = SEC + BACK_OFF - 1;
        m.on_list(before, &[("a", 3)]);
        m.on_view(before, "a", Some(&at(3, true)));
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_list(before + 1, &[("a", 3)]);
        m.on_view(before + 1, "a", Some(&at(3, true)));
        assert_eq!(
            m.take_output(),
            [Output::Get("a"), Output::StartMaintenance("a")]
        );
    }

    #[test]
    fn an_end_at_another_epoch_changes_nothing() {
        let mut m = new(1);
        run(&mut m, 0, "a");
        m.on_ended(0, "a", 1, End::StartFailed);
        m.on_ended(0, "b", 2, End::StartFailed);
        m.on_list(0, &[("b", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
    }

    /// Volumes whose calls always fail sort first and fill the limit: the healthy one starts all
    /// the same, and every volume keeps getting its turn, at most once a listing.
    #[test]
    fn failing_volumes_do_not_keep_the_places() {
        #[derive(Debug, Clone, Copy, PartialEq)]
        enum Fails {
            Read,
            Start,
            Unanswered,
        }
        // An unanswered call is given up at the third listing.
        for (fails, by) in [
            (Fails::Read, 0),
            (Fails::Start, 0),
            (Fails::Unanswered, CALL_LIMIT),
        ] {
            let mut m = new(2);
            let mut started = None;
            let mut tries = BTreeMap::new();
            for now in (0..24).map(|n| n * 5 * SEC) {
                let mut tried = BTreeSet::new();
                m.on_list(now, &[("a", 1), ("b", 1), ("c", 1), ("z", 1)]);
                loop {
                    let out = m.take_output();
                    if out.is_empty() {
                        break;
                    }
                    for o in out {
                        match o {
                            Output::Get("z") => m.on_view(now, "z", Some(&at(1, true))),
                            Output::StartMaintenance("z") => m.on_started("z", &at(2, true)),
                            Output::Start { vol: "z", .. } => started = Some(now),
                            Output::Get(vol) => {
                                assert!(tried.insert(vol), "{fails:?}: {vol} twice at {now}");
                                *tries.entry(vol).or_insert(0) += 1;
                                match fails {
                                    Fails::Read => m.on_failed(now, &vol),
                                    Fails::Start => m.on_view(now, vol, Some(&at(1, true))),
                                    Fails::Unanswered => {}
                                }
                            }
                            Output::StartMaintenance(vol) => m.on_failed(now, &vol),
                            o => panic!("{fails:?}: {o:?}"),
                        }
                    }
                }
            }
            assert_eq!(started, Some(by), "{fails:?}");
            assert!(
                tries.len() == 3 && tries.values().all(|&n| n >= 3),
                "{tries:?}"
            );
            m.on_list(200 * SEC, &[]);
            assert_eq!(Vec::from_iter(m.tried.keys()), [&"z"], "{fails:?}");
        }
    }

    #[test]
    fn a_failed_call_of_a_running_target_changes_nothing() {
        let mut m = new(1);
        run(&mut m, 0, "a");
        m.on_failed(0, &"a");
        assert_eq!((m.places(), m.take_output()), (1, vec![]));
    }

    /// Each part of a long read has the call limit, and a read given up is another attempt.
    #[test]
    fn a_read_in_pages_keeps_its_place_while_they_come() {
        let mut m = new(1);
        m.on_list(0, &[("a", 1), ("b", 1)]);
        let first = m.attempt(&"a");
        assert!(first.is_some());
        m.on_page(CALL_LIMIT - 1, &"a");
        m.on_list(CALL_LIMIT, &[("a", 1)]);
        assert_eq!(m.attempt(&"a"), first);
        m.on_list(2 * CALL_LIMIT, &[("a", 1)]);
        assert!(m.attempt(&"a") > first);
        m.on_failed(2 * CALL_LIMIT, &"a");
        assert_eq!(m.attempt(&"a"), None);
    }

    #[test]
    fn an_unanswered_call_is_given_up_and_its_late_answer_ignored() {
        let mut m = new(1);
        m.on_list(0, &[("a", 1)]);
        m.on_view(0, "a", Some(&at(1, true)));
        m.take_output();
        m.on_list(CALL_LIMIT - 1, &[("a", 2)]);
        assert_eq!(m.take_output(), []);
        m.on_list(CALL_LIMIT, &[("a", 1)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_started("a", &at(2, true));
        assert_eq!(m.take_output(), []);
    }

    /// A start that failed after it took its epoch is ended there, once, and backs off.
    #[test]
    fn a_start_that_took_its_epoch_unseen_is_ended_and_backs_off() {
        for answered in [true, false] {
            let mut m = new(1);
            m.on_list(0, &[("a", 1)]);
            m.on_view(0, "a", Some(&at(1, true)));
            if answered {
                m.on_failed(0, &"a");
            }
            m.take_output();
            // Nothing was taken so far: tried again, and that start fails too.
            let now = CALL_LIMIT;
            m.on_list(now, &[("a", 1)]);
            assert_eq!(m.take_output(), [Output::Get("a")]);
            m.on_failed(now, &"a");
            // The first one's epoch shows late.
            m.on_list(now, &[("a", 2)]);
            assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
            assert!(m.backs_off(&"a", now + BACK_OFF - 1));
            // The end failed.
            end_answered(&mut m, "a");
            m.on_list(now + SEC, &[("a", 2)]);
            assert_eq!(m.take_output(), [Output::EndMaintenance("a", 2)]);
            // Asked of this node again: that ask stands, and starts after the back-off.
            for now in [now + 2 * SEC, now + BACK_OFF - 1] {
                m.on_list(now, &[("a", 3)]);
                m.on_view(now, "a", Some(&at(3, true)));
                assert_eq!(m.take_output(), [Output::Get("a")]);
            }
            let now = now + BACK_OFF;
            m.on_list(now, &[("a", 3)]);
            m.on_view(now, "a", Some(&at(3, true)));
            let start = Output::StartMaintenance("a");
            assert_eq!(m.take_output(), [Output::Get("a"), start]);
        }
    }

    #[test]
    fn a_later_epoch_is_not_a_failed_starts_after_another_start_or_unlisted() {
        // The second start succeeds, and its target ends.
        let mut m = new(1);
        m.on_list(0, &[("a", 1)]);
        m.on_view(0, "a", Some(&at(1, true)));
        m.on_failed(0, &"a");
        run(&mut m, 0, "a");
        m.on_ended(0, "a", 2, End::Deposed);
        m.on_list(0, &[("a", 5)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);

        // The record named this node no more in between.
        let mut m = new(1);
        m.on_list(0, &[("a", 1)]);
        m.on_view(0, "a", Some(&at(1, true)));
        m.on_failed(0, &"a");
        m.on_list(0, &[]);
        m.take_output();
        m.on_list(0, &[("a", 5)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
    }

    /// One read of a running target at a time, each with a number of its own.
    #[test]
    fn a_running_target_has_one_read_at_a_time() {
        let mut m = new(1);
        run(&mut m, 0, "a");
        let get = [Output::Get("a")];
        m.on_list(0, &[]);
        assert_eq!(m.take_output(), get);
        let first = m.attempt(&"a");
        m.on_list(1, &[]);
        m.on_page(CALL_LIMIT - 1, &"a");
        m.on_list(2 * CALL_LIMIT - 2, &[]);
        assert_eq!((m.take_output(), m.attempt(&"a")), (vec![], first));
        m.on_list(2 * CALL_LIMIT - 1, &[]);
        assert_eq!(m.take_output(), get);
        assert!(m.attempt(&"a") > first);
        // A view and a failure end it.
        let now = 2 * CALL_LIMIT;
        m.on_view(now, "a", Some(&at(2, true)));
        m.on_list(now, &[]);
        assert_eq!(m.take_output(), get);
        m.on_failed(now, &"a");
        m.on_list(now, &[]);
        assert_eq!(m.take_output(), get);
        // So does no volume, and the target's end.
        m.on_view(now, "a", None);
        m.on_list(now, &[]);
        let gone = Output::End {
            vol: "a",
            why: End::Gone,
        };
        assert_eq!(m.take_output(), [gone, Output::Get("a")]);
        m.on_ended(now, "a", 2, End::Gone);
        run(&mut m, now, "a");
        m.on_list(now, &[]);
        assert_eq!(m.take_output(), get);
    }

    #[test]
    fn only_listed_volumes_are_kept_as_busy() {
        let mut m = new(1);
        m.busy("a", true);
        m.busy("b", true);
        m.on_list(0, &[("a", 1)]);
        assert_eq!(Vec::from_iter(&m.busy), [&"a"]);
        assert_eq!(m.take_output(), []);
        m.on_list(0, &[]);
        assert!(m.busy.is_empty());
    }

    /// A metadata service that names node 1 in every record it lists, and its calls.
    struct Service {
        m: Maintainer<usize>,
        now: Time,
        records: BTreeMap<usize, Epoch>,
        /// How a start fails: after its epoch, seen or unseen, or before it.
        fails: Fails,
        answers_ends: bool,
        /// Every end sent: when, and of which volume.
        ends: Vec<(Time, usize)>,
        reads: BTreeMap<usize, usize>,
        starts: usize,
        /// When each volume but the failing ones started.
        healthy: BTreeMap<usize, Option<Time>>,
    }

    #[derive(Debug, Clone, Copy, PartialEq)]
    enum Fails {
        Target,
        Unseen,
        Start,
        Read,
        Unanswered,
    }

    impl Service {
        fn new(volumes: usize, limit: usize, fails: Fails) -> Self {
            Self {
                m: Maintainer::new(NODE, limit),
                now: 0,
                records: (0..volumes).map(|vol| (vol, 1)).collect(),
                fails,
                answers_ends: false,
                ends: Vec::new(),
                reads: BTreeMap::new(),
                starts: 0,
                healthy: BTreeMap::new(),
            }
        }

        /// One listing, and all that follows from it. Returns the reads and starts begun.
        fn scan(&mut self) -> (usize, usize) {
            let before = (self.reads.values().sum::<usize>(), self.starts);
            let list = Vec::from_iter(self.records.clone());
            self.m.on_list(self.now, &list);
            loop {
                let out = self.m.take_output();
                if out.is_empty() {
                    break;
                }
                for o in out {
                    self.answer(o);
                }
            }
            self.now += 5 * SEC;
            let reads = self.reads.values().sum::<usize>();
            (reads - before.0, self.starts - before.1)
        }

        fn answer(&mut self, o: Output<usize>) {
            let now = self.now;
            match o {
                Output::Get(vol) => {
                    *self.reads.entry(vol).or_insert(0) += 1;
                    let healthy = self.healthy.contains_key(&vol);
                    match self.fails {
                        Fails::Read if !healthy => self.m.on_failed(now, &vol),
                        Fails::Unanswered if !healthy => {}
                        _ => {
                            let view = at(self.records[&vol], true);
                            self.m.on_view(now, vol, Some(&view));
                        }
                    }
                }
                Output::StartMaintenance(vol) => {
                    self.starts += 1;
                    let healthy = self.healthy.contains_key(&vol);
                    if healthy || self.fails != Fails::Start {
                        *self.records.get_mut(&vol).unwrap() += 1;
                    }
                    if healthy || self.fails == Fails::Target {
                        self.m.on_started(vol, &at(self.records[&vol], true));
                    } else {
                        self.m.on_failed(now, &vol);
                    }
                }
                Output::Start { vol, view } => match self.healthy.get_mut(&vol) {
                    Some(started) => *started = Some(now),
                    None => self.m.on_ended(now, vol, view.epoch, End::StartFailed),
                },
                Output::EndMaintenance(vol, epoch) => {
                    self.ends.push((now, vol));
                    if self.answers_ends {
                        assert_eq!(self.records.remove(&vol), Some(epoch));
                        let attempt = self.m.end_attempt(&vol).unwrap();
                        self.m.on_end_answered(&vol, attempt);
                    }
                }
                o @ Output::End { .. } => panic!("{o:?}"),
            }
        }

        /// The volumes with an end in flight at the last listing.
        fn in_flight(&self) -> Vec<usize> {
            let last = self.now - 5 * SEC;
            let sent = self.ends.iter().rev();
            sent.take_while(|(at, _)| last - at < CALL_LIMIT)
                .map(|&(_, vol)| vol)
                .collect()
        }
    }

    /// 1,000 starts that fail leave 1,000 records to end. Every listing begins few reads and
    /// starts, few ends are in flight, one per volume, and each is sent, again if it was lost.
    #[test]
    fn many_failed_starts_make_few_calls_at_a_time() {
        const N: usize = 1000;
        for limit in [2, 16] {
            for fails in [Fails::Target, Fails::Unseen] {
                let mut s = Service::new(N, limit, fails);
                let most = READS_PER_PLACE * limit;
                let check = |s: &Service| {
                    let ends = s.in_flight();
                    let volumes = BTreeSet::from_iter(&ends).len();
                    assert_eq!(volumes, ends.len(), "two ends of a volume in flight");
                    // Those sent at once, by the starts of two listings, come on top.
                    assert!(ends.len() <= MAX_ENDS + 2 * most, "{}", ends.len());
                };
                for _ in 0..N.div_ceil(most) {
                    let (reads, starts) = s.scan();
                    assert!(reads <= most && starts <= most, "{reads} {starts}");
                    check(&s);
                }
                assert_eq!(s.starts, N, "{limit} {fails:?}");
                // No end is answered: each is given up, and has its turn again.
                let sent = s.ends.len();
                for scan in 0..2 * N.div_ceil(MAX_ENDS) + 4 {
                    assert_eq!(s.scan(), (0, 0));
                    check(&s);
                    assert!(scan < 2 || s.in_flight().len() <= MAX_ENDS);
                }
                let again = BTreeSet::from_iter(s.ends[sent..].iter().map(|&(_, vol)| vol));
                assert_eq!(again.len(), N, "{limit} {fails:?}");
                s.answers_ends = true;
                for _ in 0..N.div_ceil(MAX_ENDS) + 2 {
                    let sent = s.ends.len();
                    s.scan();
                    assert!(s.ends.len() - sent <= MAX_ENDS);
                }
                assert!(s.records.is_empty(), "{limit} {fails:?}");
                assert_eq!(s.starts, N);
            }
        }
    }

    /// However many volumes fail, each has its turn, and one asked for once they have had theirs
    /// starts within three listings. One listed with them, the last by name, waits for one turn of
    /// each.
    #[test]
    fn many_failing_volumes_take_turns_and_delay_no_new_one() {
        for fails in [Fails::Start, Fails::Read, Fails::Unanswered] {
            // The listings that a turn of 100 takes. An unanswered read keeps its place for two.
            let turn = if fails == Fails::Unanswered {
                100
            } else {
                100_usize.div_ceil(READS_PER_PLACE * 2)
            };
            let mut s = Service::new(100, 2, fails);
            s.records.insert(999, 1);
            s.healthy.insert(999, None);
            for _ in 0..=turn {
                s.scan();
            }
            assert!(s.healthy[&999].is_some(), "{fails:?}");
            // It ends, and leaves its place.
            s.m.on_ended(s.now, 999, 2, End::Deposed);
            s.records.remove(&999);
            s.healthy.remove(&999);
            s.records.insert(1000, 1);
            s.healthy.insert(1000, None);
            let asked = s.now;
            for _ in 0..3 {
                s.scan();
            }
            let started = s.healthy[&1000].expect("not started");
            assert!(started <= asked + 2 * 5 * SEC, "{fails:?}: {started}");
            for _ in 0..400 {
                s.scan();
            }
            let turns = (0..100).map(|vol| s.reads.get(&vol).copied().unwrap_or(0));
            let (least, most) = (turns.clone().min().unwrap(), turns.max().unwrap());
            assert!(least >= 1 && most - least <= 1, "{fails:?}: {least} {most}");
        }
    }

    /// A listing longer than the service's own is cut, by turn and not by name.
    #[test]
    fn a_listing_past_the_services_cap_starves_no_volume() {
        let n = 3 * MAX_LISTED;
        let mut s = Service::new(n, 16, Fails::Read);
        for _ in 0..n.div_ceil(READS_PER_PLACE * 16) {
            s.scan();
            assert!(s.m.waiting.len() <= MAX_LISTED);
        }
        assert_eq!(s.reads.len(), n);
    }

    #[test]
    fn a_volume_has_one_end_in_flight_until_it_is_answered_or_given_up() {
        let end = |epoch| [Output::EndMaintenance("a", epoch)];
        let mut m = new(1);
        run(&mut m, 0, "a");
        m.on_ended(0, "a", 2, End::Detached);
        assert_eq!(m.take_output(), end(2));
        let first = m.end_attempt(&"a").unwrap();
        m.on_list(CALL_LIMIT - 1, &[("a", 2)]);
        assert_eq!(m.take_output(), []);
        // Lost: sent again, and the late answer to the first is not the second's.
        m.on_list(CALL_LIMIT, &[("a", 2)]);
        assert_eq!(m.take_output(), end(2));
        m.on_end_answered(&"a", first);
        m.on_list(CALL_LIMIT, &[("a", 2)]);
        assert_eq!(m.take_output(), []);
        // Asked of this node again, without work: that end waits for the one in flight.
        m.on_list(CALL_LIMIT, &[("a", 3)]);
        m.on_view(CALL_LIMIT, "a", Some(&at(3, false)));
        assert_eq!(m.take_output(), [Output::Get("a")]);
        end_answered(&mut m, "a");
        m.on_list(CALL_LIMIT, &[("a", 3)]);
        assert_eq!(m.take_output(), end(3));
    }
}
