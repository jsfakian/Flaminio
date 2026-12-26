//! Gray failure: which of a target's nodes acknowledge writes late (docs/issues/47).
//!
//! Each write to two or more ISR members is a `Sample`: a member is compared with the others on
//! the same write. The target's timer closes a window at a time, and judges each node by it. A
//! slow node is asked last for reads; nothing else reads a judgement.

use std::collections::BTreeMap;

use crate::types::{NodeId, Time};

/// The thresholds of the judgement. The floor and `k` are provisional: no healthy lab's write
/// times were measured yet.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LatencyConfig {
    pub window: Time,
    /// A member is behind on a write when its time is above this, and above `k` times the median
    /// of the other members' times.
    pub floor: Time,
    pub k: u64,
    /// Percent of the samples, and of the window: above it a node is over, below the lower one it
    /// is under.
    pub upper_pct: u64,
    pub lower_pct: u64,
    pub min_samples: u64,
    /// Unjudged windows in a row that end a slow judgement.
    pub lapse: u64,
    /// The longest hold, in windows: a power of two.
    pub hold_cap: u64,
}

impl Default for LatencyConfig {
    fn default() -> Self {
        Self {
            window: 5_000_000,
            floor: 5_000,
            k: 4,
            upper_pct: 50,
            lower_pct: 10,
            min_samples: 32,
            lapse: 3,
            hold_cap: 64,
        }
    }
}

impl LatencyConfig {
    pub fn validate(&self) -> Result<(), &'static str> {
        if self.window == 0 {
            return Err("the latency window is empty");
        }
        if self.k == 0 {
            return Err("the latency factor is 0");
        }
        if self.lower_pct >= self.upper_pct || self.upper_pct > 100 {
            return Err("the latency shares are not lower < upper <= 100");
        }
        if self.min_samples == 0 || self.lapse == 0 {
            return Err("the least number of latency samples, or the lapse, is 0");
        }
        if !self.hold_cap.is_power_of_two() {
            return Err("the latency hold's cap is not a power of two");
        }
        Ok(())
    }
}

/// A change of judgement, for the log.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LatencyJudgement {
    pub node: NodeId,
    pub slow: bool,
    /// It stops being slow because too many windows in a row had too few samples.
    pub lapsed: bool,
    /// Windows that it stays slow at least, or had to.
    pub hold_windows: u64,
    /// The end of the window that changed it, on the target's clock. The figures are that
    /// window's.
    pub window_end: Time,
    pub samples: u64,
    pub behind: u64,
    /// A lower bound.
    pub late_us: Time,
    /// None without a sample.
    pub median_us_estimate: Option<Time>,
    pub peer_median_us_estimate: Option<Time>,
}

/// A target's nodes as it judges them ([`crate::target::Target::latency`]).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LatencyReport {
    /// Since the last window's end. None before the first.
    pub window_age_us: Option<Time>,
    pub nodes_total: usize,
    pub slow_total: usize,
    /// At most [`MAX_REPORTED_NODES`]: the slow ones first, each group by node.
    pub nodes: Vec<NodeLatency>,
}

/// A node, and its figures in the last window that ended.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NodeLatency {
    pub node: NodeId,
    pub slow: bool,
    pub slow_for_us: Option<Time>,
    pub samples: Option<u64>,
    pub behind: Option<u64>,
    pub median_us_estimate: Option<Time>,
    pub p99_us_estimate: Option<Time>,
}

/// Most nodes that a report lists.
pub const MAX_REPORTED_NODES: usize = 32;

/// A write in flight, and how long each member took.
#[derive(Debug)]
pub(crate) struct Sample {
    start: Time,
    members: Vec<(NodeId, Option<Time>)>,
}

impl Sample {
    /// None for fewer than two members: there is nothing to compare with.
    pub(crate) fn new(start: Time, members: impl Iterator<Item = NodeId>) -> Option<Self> {
        let members: Vec<_> = members.map(|n| (n, None)).collect();
        (members.len() >= 2).then_some(Self { start, members })
    }

    /// Timed from the write's start, whichever send `node` acknowledged. False if the clock says
    /// that this was before the start: the sample is worthless.
    pub(crate) fn acknowledge(&mut self, node: NodeId, now: Time) -> bool {
        let Some(took) = now.checked_sub(self.start) else {
            return false;
        };
        if let Some((_, t)) = self.members.iter_mut().find(|(n, _)| *n == node) {
            t.get_or_insert(took);
        }
        true
    }

    /// Forgets the members that `stays` does not name. False if fewer than two are left.
    pub(crate) fn retain(&mut self, stays: impl Fn(NodeId) -> bool) -> bool {
        self.members.retain(|&(n, _)| stays(n));
        self.members.len() >= 2
    }

    pub(crate) fn is_complete(&self) -> bool {
        self.members.iter().all(|(_, t)| t.is_some())
    }
}

/// Four buckets per octave cover every `u64`.
const BUCKETS: usize = 252;

#[derive(Debug)]
struct Histogram(Box<[u64; BUCKETS]>);

impl Default for Histogram {
    fn default() -> Self {
        Self(Box::new([0; BUCKETS]))
    }
}

impl Histogram {
    /// The time itself below 4 us, then its highest bit and the two bits under it.
    fn bucket(t: Time) -> usize {
        if t < 4 {
            return t as usize;
        }
        let octave = t.ilog2() - 2;
        (4 * (octave + 1)) as usize + ((t >> octave) & 3) as usize
    }

    /// The largest time of bucket `b`.
    fn upper(b: usize) -> Time {
        if b < 4 {
            return b as Time;
        }
        let octave = b / 4 - 1;
        ((4 + b as Time % 4) << octave) + ((1 << octave) - 1)
    }

    fn add(&mut self, t: Time) {
        self.0[Self::bucket(t)] += 1;
    }

    /// An estimate of the `pct` percentile: never below it, and less than a quarter above.
    fn percentile(&self, pct: u64) -> Option<Time> {
        let total: u64 = self.0.iter().sum();
        let mut seen = 0;
        let b = self.0.iter().position(|&n| {
            seen += n;
            seen > 0 && u128::from(seen) * 100 >= u128::from(total) * u128::from(pct)
        })?;
        Some(Self::upper(b))
    }
}

/// What a node did in the open window.
#[derive(Debug, Default)]
struct NodeWindow {
    samples: u64,
    behind: u64,
    late_us: Time,
    /// The end of the last late span counted: writes late together count once.
    late_until: Time,
    own: Histogram,
    /// The other members' times on the node's samples.
    peers: Histogram,
}

impl NodeWindow {
    fn figures(&self) -> Figures {
        Figures {
            samples: self.samples,
            behind: self.behind,
            late_us: self.late_us,
            median: self.own.percentile(50),
            p99: self.own.percentile(99),
            peer_median: self.peers.percentile(50),
        }
    }

    fn clear(&mut self) {
        self.samples = 0;
        self.behind = 0;
        self.late_us = 0;
        self.own.0.fill(0);
        self.peers.0.fill(0);
    }
}

#[derive(Debug, Clone, Copy, Default)]
struct Figures {
    samples: u64,
    behind: u64,
    late_us: Time,
    median: Option<Time>,
    p99: Option<Time>,
    peer_median: Option<Time>,
}

#[derive(Debug, Clone, Copy)]
struct Slow {
    /// The window it became slow in.
    window: u64,
    since: Time,
    hold: u64,
}

#[derive(Debug, Default)]
struct Judgement {
    slow: Option<Slow>,
    /// The window it last stopped being slow in, and the hold it had.
    last: Option<(u64, u64)>,
    /// Unjudged windows in a row.
    unjudged: u64,
}

#[derive(Debug, Default)]
struct Node {
    open: NodeWindow,
    closed: Figures,
    judgement: Judgement,
}

/// One target's judgement of its nodes. Its size follows the nodes, not the writes.
#[derive(Debug)]
pub(crate) struct Judge {
    cfg: LatencyConfig,
    /// The open window: windows are the multiples of their length on the target's clock.
    open: u64,
    /// The end of the last window closed.
    closed: Option<Time>,
    /// The nodes that were in a sample.
    nodes: BTreeMap<NodeId, Node>,
    /// The times of the sample being counted, kept for its allocation.
    times: Vec<Time>,
}

impl Judge {
    pub(crate) fn new(cfg: LatencyConfig, now: Time) -> Self {
        Self {
            cfg,
            open: now / cfg.window,
            closed: None,
            nodes: BTreeMap::new(),
            times: Vec::new(),
        }
    }

    pub(crate) fn window_end(&self) -> Time {
        self.end_of(self.open)
    }

    fn end_of(&self, window: u64) -> Time {
        window.saturating_add(1).saturating_mul(self.cfg.window)
    }

    pub(crate) fn is_slow(&self, n: NodeId) -> bool {
        self.nodes
            .get(&n)
            .is_some_and(|n| n.judgement.slow.is_some())
    }

    /// `n` holds nothing of the volume any more.
    pub(crate) fn forget(&mut self, n: NodeId) {
        self.nodes.remove(&n);
    }

    /// Counts a sample that every member it still has acknowledged.
    pub(crate) fn count(&mut self, s: &Sample) {
        self.fold(s, |t| t);
    }

    /// Counts a sample in flight as it stood at the open window's end: a member that had not
    /// acknowledged by then counts at its age.
    fn count_unfinished(&mut self, s: &Sample) {
        let Some(age) = self.window_end().checked_sub(s.start).filter(|&a| a > 0) else {
            return;
        };
        let by_then = |t: Option<Time>| t.filter(|&t| t <= age);
        if s.members.iter().any(|&(_, t)| by_then(t).is_some()) {
            self.fold(s, |t| by_then(t).or(Some(age)));
        }
    }

    fn fold(&mut self, s: &Sample, time: impl Fn(Option<Time>) -> Option<Time>) {
        let end = self.window_end();
        let begin = end.saturating_sub(self.cfg.window);
        let mut times = std::mem::take(&mut self.times);
        times.clear();
        times.extend(s.members.iter().filter_map(|&(_, t)| time(t)));
        times.sort_unstable();
        for &(node, t) in &s.members {
            let Some(t) = time(t) else { continue };
            let Ok(own) = times.binary_search(&t) else {
                continue;
            };
            // The others' median and the bar, doubled: the median of an even number is a mean.
            let other = |i: usize| u128::from(times[i + usize::from(i >= own)]);
            let others = times.len() - 1;
            let median2 = other(others / 2) + other((others - 1) / 2);
            let bar2 = (u128::from(self.cfg.floor) * 2).max(median2 * u128::from(self.cfg.k));
            let n = &mut self.nodes.entry(node).or_default().open;
            n.samples += 1;
            n.own.add(t);
            for (i, &t) in times.iter().enumerate() {
                if i != own {
                    n.peers.add(t);
                }
            }
            if u128::from(t) * 2 > bar2 {
                n.behind += 1;
                // The bar is below `t` here.
                let from = s.start.saturating_add(bar2.div_ceil(2) as Time);
                let from = from.max(begin).max(n.late_until);
                let to = s.start.saturating_add(t).min(end);
                n.late_us += to.saturating_sub(from);
                n.late_until = n.late_until.max(to);
            }
        }
        self.times = times;
    }

    /// Closes the open window if it is over, and pushes the changes of judgement on `out`.
    /// `samples` are those of the writes in flight, `last` is when the timer ran before.
    pub(crate) fn tick<'a>(
        &mut self,
        last: Time,
        now: Time,
        samples: impl Iterator<Item = &'a mut Option<Sample>>,
        mut out: impl FnMut(LatencyJudgement),
    ) {
        let next = now / self.cfg.window;
        if next <= self.open {
            return;
        }
        // The target was not driven, or its clock jumped: its times say nothing of the members.
        let gap = now.saturating_sub(last) > self.cfg.window;
        for s in samples {
            if gap {
                *s = None;
            } else if let Some(s) = s {
                self.count_unfinished(s);
            }
        }
        let first = std::mem::replace(&mut self.open, next);
        self.closed = Some(self.end_of(next - 1));
        for (&node, n) in &mut self.nodes {
            n.closed = if gap {
                Figures::default()
            } else {
                n.open.figures()
            };
            n.open.clear();
            let f = &n.closed;
            let change = n.judgement.close(&self.cfg, f, first, next - first);
            let Some((slow, lapsed, hold, window)) = change else {
                continue;
            };
            out(LatencyJudgement {
                node,
                slow,
                lapsed,
                hold_windows: hold,
                window_end: (window + 1) * self.cfg.window,
                samples: f.samples,
                behind: f.behind,
                late_us: f.late_us,
                median_us_estimate: f.median,
                peer_median_us_estimate: f.peer_median,
            });
        }
    }
}

impl Judgement {
    /// Judges `passed` windows from `first` on, by the figures of all of them: more than one only
    /// after a gap, without a sample. Returns a change: whether it is slow now, whether that is
    /// a lapse, the hold, and the window.
    fn close(
        &mut self,
        cfg: &LatencyConfig,
        f: &Figures,
        first: u64,
        passed: u64,
    ) -> Option<(bool, bool, u64, u64)> {
        let share = |part: u64, of: u64, pct: u64| {
            (u128::from(part) * 100).cmp(&(u128::from(of) * u128::from(pct)))
        };
        let enough = f.samples >= cfg.min_samples;
        let over = enough && share(f.behind, f.samples, cfg.upper_pct).is_gt()
            || share(f.late_us, cfg.window, cfg.upper_pct).is_gt();
        let under = enough
            && share(f.behind, f.samples, cfg.lower_pct).is_lt()
            && share(f.late_us, cfg.window, cfg.lower_pct).is_lt();
        let before = self.unjudged;
        self.unjudged = if enough || over {
            0
        } else {
            before.saturating_add(passed)
        };
        let Some(slow) = self.slow else {
            if !over {
                return None;
            }
            // Slow again soon: moving the reads away may be all that had made it quick.
            let hold = match self.last {
                Some((window, hold)) if first - window <= cfg.hold_cap => {
                    (2 * hold).min(cfg.hold_cap)
                }
                _ => 1,
            };
            self.slow = Some(Slow {
                window: first,
                since: (first + 1) * cfg.window,
                hold,
            });
            return Some((true, false, hold, first));
        };
        let lapsed = self.unjudged >= cfg.lapse;
        if !lapsed && !(under && first - slow.window >= slow.hold) {
            return None;
        }
        // The window in which the lapse was reached, of those that passed.
        let window = if lapsed {
            first + (cfg.lapse - before - 1)
        } else {
            first
        };
        self.slow = None;
        self.last = Some((window, slow.hold));
        Some((false, lapsed, slow.hold, window))
    }
}

/// `nodes` as `judge` sees them, or not judged at all.
pub(crate) fn report(
    judge: Option<&Judge>,
    nodes: impl Iterator<Item = NodeId>,
    now: Time,
) -> LatencyReport {
    let closed = judge.and_then(|j| j.closed);
    let of = |node: NodeId| {
        let n = judge.and_then(|j| j.nodes.get(&node));
        let slow = n.and_then(|n| n.judgement.slow);
        let f = n.map(|n| n.closed).unwrap_or_default();
        NodeLatency {
            node,
            slow: slow.is_some(),
            slow_for_us: slow.map(|s| now.saturating_sub(s.since)),
            samples: closed.map(|_| f.samples),
            behind: closed.map(|_| f.behind),
            median_us_estimate: f.median,
            p99_us_estimate: f.p99,
        }
    };
    let (mut listed, quick): (Vec<_>, Vec<_>) = nodes.map(of).partition(|n| n.slow);
    let slow_total = listed.len();
    listed.extend(quick);
    let nodes_total = listed.len();
    listed.truncate(MAX_REPORTED_NODES);
    LatencyReport {
        window_age_us: closed.map(|end| now.saturating_sub(end)),
        nodes_total,
        slow_total,
        nodes: listed,
    }
}

#[cfg(test)]
impl Judge {
    /// Makes `n` slow or not at once, for the tests of what follows from it.
    pub(crate) fn force(&mut self, n: NodeId, slow: bool) {
        let (window, since) = (self.open, 0);
        let slow = slow.then_some(Slow {
            window,
            since,
            hold: 1,
        });
        self.nodes.entry(n).or_default().judgement.slow = slow;
    }

    /// The node's open window: samples, how many behind, and the late time.
    pub(crate) fn open_window(&self, n: NodeId) -> (u64, u64, Time) {
        let of = |n: &Node| (n.open.samples, n.open.behind, n.open.late_us);
        self.nodes.get(&n).map_or((0, 0, 0), of)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::sim::Rng;

    const MS: Time = 1_000;
    const SEC: Time = 1_000 * MS;
    const W: Time = 5 * SEC;

    /// A judge driven alone, its timer on time.
    struct Bench {
        j: Judge,
        in_flight: Vec<Option<Sample>>,
        last: Time,
        changes: Vec<LatencyJudgement>,
    }

    impl Bench {
        fn new(cfg: LatencyConfig) -> Self {
            cfg.validate().unwrap();
            Self {
                j: Judge::new(cfg, 0),
                in_flight: Vec::new(),
                last: 0,
                changes: Vec::new(),
            }
        }

        /// A write at `start` that node `i` acknowledges after `times[i]`.
        fn write(&mut self, start: Time, times: &[Time]) {
            self.j.count(&sample(start, times.iter().map(|&t| Some(t))));
        }

        fn tick(&mut self, now: Time) {
            let samples = self.in_flight.iter_mut();
            self.j
                .tick(self.last, now, samples, |c| self.changes.push(c));
            self.last = now;
        }

        /// A window of 100 writes that nodes 0 and 1 share: node 0 is behind on `behind` of them.
        fn window(&mut self, behind: u64) {
            let begin = self.j.window_end() - W;
            for i in 0..100 {
                // Each on its own, and short: the late time stays small.
                let t = if i < behind { 6 * MS } else { 5 * MS };
                self.write(begin + i * 10 * MS, &[t, 0]);
            }
            self.tick(begin + W);
        }

        /// Windows without a late write, until node 0 is not slow.
        fn until_quick(&mut self) {
            for _ in 0..10 {
                if self.slow() {
                    self.window(0);
                }
            }
            assert!(!self.slow());
        }

        fn slow(&self) -> bool {
            self.j.is_slow(0)
        }

        /// The changes of node 0 since the last call: the window that made each, and the hold.
        fn changed(&mut self) -> Vec<(bool, u64, u64)> {
            let of = |c: LatencyJudgement| (c.slow, c.window_end / W - 1, c.hold_windows);
            self.changes
                .drain(..)
                .filter(|c| c.node == 0)
                .map(of)
                .collect()
        }
    }

    fn sample(start: Time, times: impl Iterator<Item = Option<Time>>) -> Sample {
        let members = (0..).zip(times).collect();
        Sample { start, members }
    }

    /// Whether each member is behind on one write with these times.
    fn behind(cfg: LatencyConfig, times: &[Time]) -> Vec<bool> {
        let mut b = Bench::new(cfg);
        b.write(0, times);
        let of = |n| b.j.open_window(n);
        (0..times.len() as NodeId).map(|n| of(n).1 == 1).collect()
    }

    #[test]
    fn a_member_is_behind_above_the_floor_and_above_k_times_the_others_median() {
        let cfg = LatencyConfig::default();
        let (no, yes) = (false, true);
        // At the floor, against a peer at 0 us, and just above it.
        assert_eq!(behind(cfg, &[5 * MS, 0]), [no, no]);
        assert_eq!(behind(cfg, &[5 * MS + 1, 0]), [yes, no]);
        // At four times the other's time, and just above.
        assert_eq!(behind(cfg, &[40 * MS, 10 * MS]), [no, no]);
        assert_eq!(behind(cfg, &[40 * MS + 1, 10 * MS]), [yes, no]);
        // Three: the mean of the other two, exact to half a microsecond.
        assert_eq!(behind(cfg, &[30 * MS, 5 * MS, 10 * MS]), [no, no, no]);
        assert_eq!(behind(cfg, &[30 * MS + 1, 5 * MS, 10 * MS]), [yes, no, no]);
        let odd = LatencyConfig { k: 1, ..cfg };
        assert_eq!(behind(odd, &[7_501, 7_501, 7_500]), [yes, yes, no]);
        // Five: the median of the other four lies between the two in the middle.
        let four = [2 * MS, 10 * MS, 20 * MS, 90 * MS];
        for (own, late) in [(60 * MS, no), (60 * MS + 1, yes)] {
            let times: Vec<Time> = [own].into_iter().chain(four).collect();
            assert_eq!(behind(cfg, &times)[0], late);
        }
        // Equal times: nobody is behind.
        assert_eq!(behind(cfg, &[SEC, SEC, SEC]), [no, no, no]);
        assert_eq!(behind(cfg, &[u64::MAX, 0]), [yes, no]);
    }

    #[test]
    fn a_sample_needs_two_members_and_a_clock_that_goes_forward() {
        assert!(Sample::new(0, [1].into_iter()).is_none());
        let mut s = Sample::new(10, [1, 2].into_iter()).unwrap();
        assert!(!s.acknowledge(1, 9), "before the start");
        assert!(s.acknowledge(1, 15));
        assert!(s.acknowledge(1, 50));
        assert!(s.acknowledge(7, 20), "not a member");
        assert_eq!(s.members, [(1, Some(5)), (2, None)]);
        assert!(!s.is_complete());
    }

    #[test]
    fn late_spans_count_once_and_only_within_the_window() {
        let mut b = Bench::new(LatencyConfig::default());
        // Two writes late over the same span, then one that goes on for 10 ms longer.
        b.write(SEC, &[105 * MS, 0]);
        b.write(SEC, &[105 * MS, 0]);
        assert_eq!(b.j.open_window(0), (2, 2, 100 * MS));
        b.write(SEC + 50 * MS, &[65 * MS, 0]);
        assert_eq!(b.j.open_window(0), (3, 3, 110 * MS));
        // Acknowledged after the end, before the timer ran: late to the end only.
        b.write(W - 105 * MS, &[SEC, 0]);
        assert_eq!(b.j.open_window(0).2, 210 * MS);
        // From before the window: late from its begin only.
        b.tick(W);
        b.write(W - SEC, &[SEC + 20 * MS, 0]);
        assert_eq!(b.j.open_window(0), (1, 1, 20 * MS));
        // With no late span before it to cover the rest.
        let mut b = Bench::new(LatencyConfig::default());
        b.tick(W);
        b.write(W - SEC, &[SEC + 20 * MS, 0]);
        assert_eq!(b.j.open_window(0), (1, 1, 20 * MS));
    }

    /// The timer runs late: node 1 acknowledged after the window's end, and node 2 has not yet.
    #[test]
    fn an_acknowledgement_after_the_windows_end_counts_at_the_age_then() {
        let run = |first: Time| {
            let mut b = Bench::new(LatencyConfig::default());
            let times = [Some(first), Some(150 * MS), None];
            let write = sample(W - 100 * MS, times.into_iter());
            b.in_flight.push(Some(write));
            b.tick(W - 50 * MS);
            b.tick(W + 200 * MS);
            [0, 1, 2].map(|n| b.j.nodes.get(&n).map(|n| n.closed))
        };
        for late in &run(MS)[1..] {
            let f = late.unwrap();
            assert_eq!(f.samples, 1);
            let age = f.median.unwrap();
            assert!((100 * MS..125 * MS).contains(&age), "{age}");
        }
        // Nobody had by then: the write says nothing of one against another.
        assert!(run(120 * MS).iter().all(Option::is_none));
    }

    /// Whatever the order of the acknowledgements, the late time is at most the union of the
    /// late spans, and it is that union when they are acknowledged in the order they began.
    #[test]
    fn late_time_is_never_overcounted() {
        let floor = LatencyConfig::default().floor;
        let mut rng = Rng::new(47);
        for round in 0..200 {
            let mut writes: Vec<(Time, Time)> = (0..20)
                .map(|_| (rng.range(0, 4_000), rng.range(0, 900)))
                .map(|(start, t)| (start * MS, t * MS))
                .collect();
            let in_order = round % 2 == 0;
            if in_order {
                writes.sort_unstable();
                for i in 1..writes.len() {
                    let end = writes[i - 1].0 + writes[i - 1].1;
                    writes[i].1 = writes[i].1.max(end.saturating_sub(writes[i].0));
                }
            }
            let mut b = Bench::new(LatencyConfig::default());
            for &(start, t) in &writes {
                b.write(start, &[t, 0]);
            }
            let late = |ms: Time| {
                let at = ms * MS;
                writes.iter().any(|&(s, t)| s + floor <= at && at < s + t)
            };
            let union = (0..5_000).filter(|&ms| late(ms)).count() as Time * MS;
            let counted = b.j.open_window(0).2;
            assert!(counted <= union, "{counted} of {union}: {writes:?}");
            assert!(!in_order || counted == union, "{counted} of {union}");
        }
    }

    /// A member that stalls blocks the queue: it has few samples while it is slowest.
    #[test]
    fn a_long_stall_is_over_and_a_short_one_under_whatever_its_share_of_samples() {
        for (stall, slow) in [(2_800 * MS, true), (400 * MS, false)] {
            let mut b = Bench::new(LatencyConfig::default());
            for w in 0..3 {
                let begin = w * W;
                for i in 0..1_000 {
                    b.write(begin + stall + i * 2 * MS, &[MS, MS]);
                }
                for i in 0..4 {
                    b.write(begin + i, &[stall - i, MS]);
                }
                let (samples, behind, _) = b.j.open_window(0);
                assert!(behind * 100 < samples, "{behind} of {samples}");
                b.tick(begin + W);
                assert_eq!(b.slow(), slow, "stalled for {stall} us");
            }
            // The other way: slow before, it clears only when the stall is short.
            assert_eq!(
                b.changes.iter().filter(|c| c.node == 0).count(),
                usize::from(slow)
            );
            let mut b = Bench::new(LatencyConfig::default());
            b.j.force(0, true);
            b.tick(W);
            for i in 0..1_000 {
                b.write(W + stall + i * 2 * MS, &[MS, MS]);
            }
            b.write(W, &[stall, MS]);
            b.tick(2 * W);
            assert_eq!(b.slow(), slow);
        }
    }

    #[test]
    fn a_fault_of_four_windows_changes_the_judgement_twice() {
        let mut b = Bench::new(LatencyConfig::default());
        for behind in [0, 100, 100, 100, 100, 0, 0, 0, 0] {
            b.window(behind);
        }
        assert_eq!(b.changed(), [(true, 1, 1), (false, 5, 1)]);
    }

    #[test]
    fn between_the_shares_nothing_changes() {
        let mut b = Bench::new(LatencyConfig::default());
        // At the upper share, and just above it.
        b.window(50);
        assert!(!b.slow());
        b.window(51);
        assert!(b.slow());
        // At the lower share, and just below it.
        for behind in [50, 11, 49, 10] {
            b.window(behind);
            assert!(b.slow());
        }
        b.window(9);
        assert!(!b.slow());
        for behind in [50, 11, 30] {
            b.window(behind);
            assert!(!b.slow());
        }
        assert_eq!(b.changed().len(), 2);
    }

    #[test]
    fn too_few_samples_judge_nothing_until_the_lapse() {
        let few = |b: &mut Bench, t: Time| {
            let begin = b.j.window_end() - W;
            for i in 0..31 {
                b.write(begin + i * 10 * MS, &[t, 0]);
            }
            b.tick(begin + W);
        };
        let mut b = Bench::new(LatencyConfig::default());
        for _ in 0..5 {
            few(&mut b, 6 * MS);
        }
        assert_eq!(b.changes, []);
        // One more is enough.
        let begin = b.j.window_end() - W;
        for i in 0..32 {
            b.write(begin + i * 10 * MS, &[6 * MS, 0]);
        }
        b.tick(begin + W);
        assert!(b.slow());
        b.changes.clear();
        // A window that judges starts the count again, whatever it says.
        for behind in [None, None, Some(30), None, None] {
            match behind {
                Some(n) => b.window(n),
                None => few(&mut b, 0),
            }
            assert!(b.slow());
        }
        few(&mut b, 0);
        let [c] = &b.changes[..] else {
            panic!("{:?}", b.changes)
        };
        assert!(!c.slow && c.lapsed);
        assert_eq!((c.samples, c.behind, c.late_us), (31, 0, 0));
        assert_eq!(c.window_end, begin + 7 * W);
    }

    /// Late for long enough, a node is over however few its samples: no window goes unjudged.
    #[test]
    fn a_node_over_by_its_late_time_alone_does_not_lapse() {
        let mut b = Bench::new(LatencyConfig::default());
        b.j.force(0, true);
        for w in 0..LatencyConfig::default().lapse + 2 {
            b.write(w * W, &[3 * SEC, MS]);
            b.tick((w + 1) * W);
            assert!(b.slow(), "window {w}");
        }
        assert_eq!(b.changes, []);
    }

    /// At a share exactly, the late time is neither over nor under.
    #[test]
    fn the_late_time_is_over_above_half_the_window_and_under_below_a_tenth() {
        let floor = LatencyConfig::default().floor;
        for (late, slow) in [(W / 2, false), (W / 2 + 1, true)] {
            let mut b = Bench::new(LatencyConfig::default());
            b.write(0, &[floor + late, 0]);
            assert_eq!(b.j.open_window(0), (1, 1, late));
            b.tick(W);
            assert_eq!(b.slow(), slow, "late for {late} us");
        }
        for (late, slow) in [(W / 10, true), (W / 10 - 1, false)] {
            let mut b = Bench::new(LatencyConfig::default());
            b.j.force(0, true);
            b.tick(W);
            for _ in 0..99 {
                b.write(W, &[0, 0]);
            }
            b.write(W, &[floor + late, 0]);
            assert_eq!(b.j.open_window(0), (100, 1, late));
            b.tick(2 * W);
            assert_eq!(b.slow(), slow, "late for {late} us");
        }
    }

    /// The node that serves the reads is late, and quick once they have left.
    #[test]
    fn a_latency_that_follows_the_reads_changes_less_and_less_often() {
        let mut b = Bench::new(LatencyConfig {
            hold_cap: 8,
            ..LatencyConfig::default()
        });
        for w in 0..64 {
            let reads = [0, 1].into_iter().find(|&n| !b.j.is_slow(n)).unwrap_or(0);
            for i in 0..100 {
                let mut times = [0; 2];
                times[reads as usize] = 6 * MS;
                b.write(w * W + i * 10 * MS, &times);
            }
            b.tick((w + 1) * W);
        }
        for node in [0, 1] {
            let of = b.changes.iter().filter(|c| c.node == node);
            let changes: Vec<(u64, u64)> =
                of.map(|c| (c.window_end / W - 1, c.hold_windows)).collect();
            assert!((3..=18).contains(&changes.len()), "{changes:?}");
            let at_cap = changes.iter().position(|&(_, hold)| hold == 8);
            for c in changes[at_cap.expect("the cap is reached")..].windows(3) {
                assert!(c[2].0 - c[0].0 >= 8, "{changes:?}");
            }
        }
    }

    #[test]
    fn the_hold_doubles_up_to_the_cap_and_starts_again_after_it() {
        let mut b = Bench::new(LatencyConfig {
            hold_cap: 4,
            ..LatencyConfig::default()
        });
        let holds = |b: &mut Bench, quick: usize| {
            b.window(100);
            b.until_quick();
            for _ in 1..quick {
                b.window(0);
            }
            let changes = b.changed();
            let [(true, from, hold), (false, to, _)] = changes[..] else {
                panic!("{changes:?}")
            };
            assert_eq!(to - from, hold);
            hold
        };
        // Slow again the cap's length after it stopped is soon; one window more is not.
        let quick = [1, 1, 4, 5, 1];
        assert_eq!(quick.map(|n| holds(&mut b, n)), [1, 2, 4, 4, 1]);
    }

    #[test]
    fn a_lapse_ends_a_hold() {
        let mut b = Bench::new(LatencyConfig::default());
        // To a hold of 8.
        for _ in 0..3 {
            b.window(100);
            b.until_quick();
        }
        b.window(100);
        b.changes.clear();
        for i in 1..=3 {
            assert!(b.slow(), "after {i} windows");
            let end = b.j.window_end();
            b.tick(end);
        }
        assert!(!b.slow());
        let c = &b.changes[0];
        assert_eq!((c.lapsed, c.hold_windows, c.samples), (true, 8, 0));
        assert_eq!(
            (c.median_us_estimate, c.peer_median_us_estimate),
            (None, None)
        );
    }

    /// Writes that come in bursts: the lapse ends each hold, so the hold does not bound the
    /// changes. Two for each lapse and burst do.
    #[test]
    fn bursts_of_late_writes_change_a_node_once_a_burst_and_once_a_lapse() {
        let mut b = Bench::new(LatencyConfig::default());
        for _ in 0..32 {
            b.changes.clear();
            b.window(100);
            for _ in 0..3 {
                assert!(b.slow());
                let end = b.j.window_end();
                b.tick(end);
            }
            let changes: Vec<_> = b.changes.iter().map(|c| (c.slow, c.lapsed)).collect();
            assert_eq!(changes, [(true, false), (false, true)]);
        }
        assert_eq!(b.changes[0].hold_windows, 64);
    }

    #[test]
    fn a_gap_judges_nothing_short_of_the_lapse() {
        let mut b = Bench::new(LatencyConfig::default());
        b.window(100);
        let changes = b.changes.len();
        let (end, begin) = (b.j.window_end(), b.last);
        for i in 0..100 {
            b.write(begin + i, &[0, 6 * MS]);
        }
        b.in_flight = vec![Some(sample(begin, [Some(0), None].into_iter()))];
        // Two windows end unjudged, the open one among them, with all it had counted.
        b.tick(end + W + MS);
        assert!(b.in_flight[0].is_none());
        assert_eq!(
            (b.changes.len(), b.slow(), b.j.is_slow(1)),
            (changes, true, false)
        );
        assert_eq!(b.j.nodes[&0].closed.samples, 0);
        assert_eq!(b.j.open, 3);
        // They count toward the lapse, which the next one reaches, and a longer gap passes.
        let mut long = Bench::new(LatencyConfig::default());
        long.window(100);
        long.tick(20 * W + MS);
        b.tick(4 * W);
        for b in [b, long] {
            let c = b.changes.last().unwrap();
            assert_eq!((c.lapsed, c.window_end), (true, 4 * W), "{c:?}");
        }
        // A tick exactly a window after the last is none.
        let mut b = Bench::new(LatencyConfig::default());
        b.tick(W - 1);
        for i in 0..40 {
            b.write(i * 10 * MS, &[6 * MS, 0]);
        }
        b.tick(2 * W - 1);
        assert!(b.slow());
    }

    #[test]
    fn a_nodes_histogram_estimates_from_above_by_less_than_a_quarter() {
        let mut next = 0;
        for b in 0..BUCKETS {
            assert_eq!(Histogram::bucket(next), b);
            let upper = Histogram::upper(b);
            assert_eq!(Histogram::bucket(upper), b);
            next = upper.wrapping_add(1);
        }
        assert_eq!(next, 0, "every u64 has a bucket");
        assert_eq!(Histogram::default().percentile(50), None);
        let mut rng = Rng::new(47);
        for _ in 0..300 {
            let bits = rng.range(1, 63);
            let mut h = Histogram::default();
            let n = rng.range(1, 300);
            let mut times: Vec<Time> = (0..n).map(|_| rng.range(0, 1 << bits)).collect();
            times.iter().for_each(|&t| h.add(t));
            times.sort_unstable();
            for pct in [50, 99] {
                let exact = times[(n * pct).div_ceil(100) as usize - 1];
                let estimate = h.percentile(pct).unwrap();
                assert!(estimate >= exact);
                assert!(
                    (estimate - exact) as u128 * 4 < exact.max(1) as u128,
                    "{estimate} {exact}"
                );
            }
        }
    }

    /// The change's figures, and the report's, are those of the window that ended.
    #[test]
    fn a_change_and_the_report_give_the_windows_figures() {
        let mut b = Bench::new(LatencyConfig::default());
        let nodes = || [0, 1, 2].into_iter();
        let before = report(Some(&b.j), nodes(), W - 1);
        assert_eq!((before.window_age_us, before.nodes_total), (None, 3));
        assert_eq!(
            (before.nodes[0].samples, before.nodes[0].behind),
            (None, None)
        );
        for i in 0..100 {
            let t = if i < 60 { 100 * MS } else { MS };
            b.write(i * 10 * MS, &[t, 2 * MS]);
        }
        b.write(2 * SEC, &[900 * MS, 2 * MS]);
        b.write(3 * SEC, &[900 * MS, 2 * MS]);
        b.tick(W);
        let [c] = &b.changes[..] else {
            panic!("{:?}", b.changes)
        };
        assert_eq!(
            (c.node, c.slow, c.lapsed, c.hold_windows),
            (0, true, false, 1)
        );
        assert_eq!((c.window_end, c.samples, c.behind), (W, 102, 62));
        // 60 writes 10 ms apart, each late from its bar (8 ms) to 100 ms, and two of 900 ms.
        assert_eq!(c.late_us, 59 * 10 * MS + 92 * MS + 2 * 892 * MS);
        let near = |e: Option<Time>, t: Time| e.is_some_and(|e| e >= t && (e - t) * 4 < t);
        assert!(near(c.median_us_estimate, 100 * MS), "{c:?}");
        assert!(near(c.peer_median_us_estimate, 2 * MS), "{c:?}");
        // I/O of the next window does not show, and asking changes nothing.
        b.write(W, &[SEC, 0]);
        let state = format!("{:?}", b.j);
        let r = report(Some(&b.j), nodes(), W + 7);
        assert_eq!(format!("{:?}", b.j), state);
        assert_eq!(
            (r.window_age_us, r.nodes_total, r.slow_total),
            (Some(7), 3, 1)
        );
        let n = &r.nodes[0];
        assert_eq!((n.node, n.slow, n.slow_for_us), (0, true, Some(7)));
        assert_eq!((n.samples, n.behind), (Some(102), Some(62)));
        assert!(near(n.median_us_estimate, 100 * MS) && near(n.p99_us_estimate, 900 * MS));
        assert_eq!((r.nodes[1].slow, r.nodes[1].slow_for_us), (false, None));
        // A node without a sample, and one that was in none yet.
        let idle = &r.nodes[2];
        assert_eq!((idle.samples, idle.median_us_estimate), (Some(0), None));
        // Slow for longer, by the same clock.
        b.window(100);
        let r = report(Some(&b.j), nodes(), 2 * W + 9);
        assert_eq!(
            (r.window_age_us, r.nodes[0].slow_for_us),
            (Some(9), Some(W + 9))
        );
    }

    #[test]
    fn a_report_lists_32_nodes_the_slow_ones_first() {
        let mut j = Judge::new(LatencyConfig::default(), 0);
        for n in [3, 35, 39] {
            j.force(n, true);
        }
        let r = report(Some(&j), 0..40, 0);
        assert_eq!((r.nodes_total, r.slow_total), (40, 3));
        let listed: Vec<NodeId> = r.nodes.iter().map(|n| n.node).collect();
        let quick = (0..30).filter(|&n| n != 3);
        assert_eq!(
            listed,
            [3, 35, 39].into_iter().chain(quick).collect::<Vec<_>>()
        );
        (0..40).for_each(|n| j.force(n, true));
        let r = report(Some(&j), 0..40, 0);
        assert_eq!((r.slow_total, r.nodes.len()), (40, 32));
        // Not judged.
        let r = report(None, 0..2, 5);
        assert_eq!((r.window_age_us, r.nodes_total, r.slow_total), (None, 2, 0));
        assert_eq!(r.nodes[1].samples, None);
    }

    #[test]
    fn the_size_does_not_follow_the_writes() {
        let mut size = None;
        for writes in [100, 50_000] {
            let mut b = Bench::new(LatencyConfig::default());
            for i in 0..writes {
                b.write(i, &[6 * MS, 5 * MS, 0]);
            }
            let now = (b.j.nodes.len(), b.j.times.capacity());
            assert_eq!(*size.get_or_insert(now), now);
        }
    }

    #[test]
    fn a_configuration_that_judges_nothing_sensible_is_refused() {
        let ok = LatencyConfig::default();
        assert_eq!(ok.validate(), Ok(()));
        let cases: [fn(&mut LatencyConfig); 9] = [
            |c| c.window = 0,
            |c| c.k = 0,
            |c| c.lower_pct = 50,
            |c| c.upper_pct = 101,
            |c| c.lower_pct = 60,
            |c| c.min_samples = 0,
            |c| c.lapse = 0,
            |c| c.hold_cap = 0,
            |c| c.hold_cap = 48,
        ];
        for (i, case) in cases.into_iter().enumerate() {
            let mut c = ok;
            case(&mut c);
            assert!(c.validate().is_err(), "case {i}");
        }
    }
}
