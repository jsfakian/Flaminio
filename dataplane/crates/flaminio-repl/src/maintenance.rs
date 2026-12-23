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
    /// Its new epoch was asked for.
    Starting { since: Time },
    /// Its target was handed to the driver.
    Running { epoch: Epoch },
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
    /// When each volume last took a place, as a count of the places given.
    tried: BTreeMap<K, u64>,
    attempts: u64,
    /// The rest of the last listing: those tried least recently first, then by name.
    waiting: VecDeque<(K, Epoch)>,
    ended: BTreeMap<K, Ended>,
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

    /// Which hold of a place the volume has now, never 0. An answer to a call made under another
    /// must not be reported.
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
    pub fn on_list(&mut self, now: Time, list: &[(K, Epoch)]) {
        let listed: BTreeMap<&K, Epoch> = list.iter().map(|(k, epoch)| (k, *epoch)).collect();
        self.volumes.retain(|_, state| match state {
            State::Reading { since, .. } | State::Starting { since } => {
                now.saturating_sub(*since) < CALL_LIMIT
            }
            State::Running { .. } => true,
        });
        self.ended.retain(|vol, ended| {
            ended.not_before.is_some_and(|t| now < t) || listed.get(vol) == Some(&ended.epoch)
        });
        self.tried
            .retain(|vol, _| listed.contains_key(vol) || self.volumes.contains_key(vol));
        for (vol, state) in &self.volumes {
            if matches!(state, State::Running { .. }) {
                self.out.push(Output::Get(vol.clone()));
            }
        }
        self.waiting.clear();
        for (vol, epoch) in listed {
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
        match self.volumes.get(&vol) {
            Some(&State::Running { epoch }) => {
                let why = match view {
                    None => End::Gone,
                    Some(v) if v.epoch > epoch => End::Deposed,
                    Some(v) if v.epoch == epoch && !v.has_work() => End::NoWork,
                    Some(_) => return,
                };
                self.out.push(Output::End { vol, why });
            }
            Some(&State::Reading { epoch, .. }) => {
                self.volumes.remove(&vol);
                if let Some(v) = view.filter(|v| v.epoch == epoch && self.named(v)) {
                    if !v.has_work() {
                        self.out.push(Output::EndMaintenance(vol, epoch));
                    } else if !self.backs_off(&vol, now) && !self.busy.contains(&vol) {
                        self.volumes
                            .insert(vol.clone(), State::Starting { since: now });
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
        if let Some(State::Reading { .. } | State::Starting { .. }) = self.volumes.get(vol) {
            self.volumes.remove(vol);
            self.fill(now);
        }
    }

    /// A part of the volume's read came, and the next is asked for.
    pub fn on_page(&mut self, now: Time, vol: &K) {
        if let Some(State::Reading { since, .. }) = self.volumes.get_mut(vol) {
            *since = now;
        }
    }

    /// The answer to [`Output::StartMaintenance`], if it applied. One that comes after the call was
    /// given up starts nothing: the next listing has the volume at its new epoch.
    pub fn on_started(&mut self, vol: K, view: &VolumeMeta) {
        if !matches!(self.volumes.get(&vol), Some(State::Starting { .. })) {
            return;
        }
        if !self.named(view) {
            self.volumes.remove(&vol);
            return;
        }
        let epoch = view.epoch;
        self.volumes.insert(vol.clone(), State::Running { epoch });
        let view = view.clone();
        self.out.push(Output::Start { vol, view });
    }

    /// The target of [`Output::Start`] at `epoch` ended, or did not start. Any other is ignored.
    pub fn on_ended(&mut self, now: Time, vol: K, epoch: Epoch, why: End) {
        if self.volumes.get(&vol) != Some(&State::Running { epoch }) {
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
        m.on_list(CALL_LIMIT, &[("a", 2)]);
        assert_eq!(m.take_output(), [Output::Get("a")]);
        m.on_started("a", &at(2, true));
        assert_eq!(m.take_output(), []);
    }
}
