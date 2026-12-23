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
    /// End the record's maintenance at this epoch. Its answer is not needed.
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
}

/// One node's maintenance targets. `K` names a volume.
#[derive(Debug, Clone)]
pub struct Maintainer<K> {
    node: NodeId,
    limit: usize,
    volumes: BTreeMap<K, State>,
    /// Which read each volume's last was, counting those of all volumes.
    tried: BTreeMap<K, u64>,
    attempts: u64,
    /// The rest of the last listing: those tried least recently first, then by name.
    waiting: VecDeque<(K, Epoch)>,
    ended: BTreeMap<K, Ended>,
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
            ended: BTreeMap::new(),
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
        self.waiting.clear();
        for (vol, epoch) in listed {
            if !self.volumes.contains_key(vol)
                && self.unsure.get(vol).is_some_and(|&before| before < epoch)
            {
                self.unsure.remove(vol);
                let not_before = Some(now.saturating_add(BACK_OFF));
                self.ended.insert(vol.clone(), Ended { epoch, not_before });
            }
            if self.ended.get(vol).is_some_and(|e| e.epoch == epoch) {
                // The call that ended it was lost.
                self.out.push(Output::EndMaintenance(vol.clone(), epoch));
            } else if !self.volumes.contains_key(vol) {
                self.waiting.push_back((vol.clone(), epoch));
            }
        }
        let tried = &self.tried;
        (self.waiting.make_contiguous()).sort_by_key(|(vol, _)| tried.get(vol).copied());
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
                        self.out.push(Output::EndMaintenance(vol, epoch));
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
            self.out.push(Output::EndMaintenance(vol.clone(), epoch));
            let not_before = (why == End::StartFailed).then(|| now.saturating_add(BACK_OFF));
            self.ended.insert(vol, Ended { epoch, not_before });
        }
        self.fill(now);
    }

    fn named(&self, view: &VolumeMeta) -> bool {
        view.target == Some(self.node) && view.hold == Hold::Maintenance
    }

    /// Gives the free places to the volumes that wait.
    fn fill(&mut self, now: Time) {
        while self.volumes.len() < self.limit {
            let Some((vol, epoch)) = self.waiting.pop_front() else {
                return;
            };
            if self.busy.contains(&vol) {
                continue;
            }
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
            // The end was lost.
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
}
