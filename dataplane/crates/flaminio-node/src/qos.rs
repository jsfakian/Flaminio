//! A volume's limits (#75): token buckets for requests and bytes, and the requests that wait for
//! them, in arrival order. It reads no clock: every time is the caller's, in microseconds.

use std::collections::VecDeque;

const MICROS: u128 = 1_000_000;
const MIN_BYTES: u64 = 1 << 20;

/// The limits, per second. A rate of 0 is unlimited; a burst of 0 is one second of its rate.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub(crate) struct Policy {
    pub iops: u64,
    pub bytes_per_second: u64,
    pub burst_iops: u64,
    pub burst_bytes: u64,
}

impl Policy {
    /// The same rule, order and texts as `QoS.Validate` in `meta/domain`.
    pub fn check(&self) -> Result<(), &'static str> {
        if self.iops == 0 && self.burst_iops != 0 {
            return Err("burst_iops needs iops");
        }
        if self.bytes_per_second == 0 && self.burst_bytes != 0 {
            return Err("burst_bytes needs bytes_per_second");
        }
        if (1..MIN_BYTES).contains(&self.bytes_per_second) {
            return Err("bytes_per_second must be 0 or at least 1048576");
        }
        if (1..MIN_BYTES).contains(&self.burst_bytes) {
            return Err("burst_bytes must be 0 or at least 1048576");
        }
        Ok(())
    }

    pub fn limited(&self) -> bool {
        self.iops != 0 || self.bytes_per_second != 0
    }
}

/// Balances are in millionths of a request or byte, so a refill is exact: rate × microseconds.
struct Bucket {
    rate: u64,
    cap: u128,
    bal: u128,
    /// The latest time seen: a clock that goes back must not earn the same time twice.
    at: u64,
}

impl Bucket {
    /// An empty bucket, or `None` if the dimension is unlimited.
    fn new(rate: u64, burst: u64, now: u64) -> Option<Bucket> {
        let burst = if burst == 0 { rate } else { burst };
        (rate != 0).then_some(Bucket {
            rate,
            cap: u128::from(burst) * MICROS,
            bal: 0,
            at: now,
        })
    }

    fn refill(&mut self, now: u64) {
        let earned = u128::from(self.rate) * u128::from(now.saturating_sub(self.at));
        self.bal = self.bal.saturating_add(earned).min(self.cap);
        self.at = self.at.max(now);
    }

    /// Clamped to the capacity, so that a full bucket covers any cost.
    fn cost(&self, amount: u64) -> u128 {
        (u128::from(amount) * MICROS).min(self.cap)
    }

    fn covers(&mut self, now: u64, amount: u64) -> bool {
        self.refill(now);
        self.bal >= self.cost(amount)
    }

    fn take(&mut self, now: u64, amount: u64) {
        self.refill(now);
        self.bal = self.bal.saturating_sub(self.cost(amount));
    }

    /// The first time at which `amount` is covered; `u64::MAX` if that is beyond the clock.
    fn due(&mut self, now: u64, amount: u64) -> u64 {
        if self.covers(now, amount) {
            return now;
        }
        let wait = (self.cost(amount) - self.bal).div_ceil(u128::from(self.rate));
        // From `at`, not `now`: a clock that went back earns nothing until it is there again.
        self.at
            .saturating_add(u64::try_from(wait).unwrap_or(u64::MAX))
    }
}

/// Admits the requests of one volume, `T` being what the caller needs to resume one.
pub(crate) struct Gate<T> {
    /// Requests, then bytes.
    buckets: [Option<Bucket>; 2],
    held: VecDeque<(u64, T)>,
}

impl<T> Gate<T> {
    /// A gate for a checked, limited policy. Its buckets start empty: an attach earns no burst.
    pub fn new(policy: &Policy, now: u64) -> Self {
        Gate {
            buckets: [
                Bucket::new(policy.iops, policy.burst_iops, now),
                Bucket::new(policy.bytes_per_second, policy.burst_bytes, now),
            ],
            held: VecDeque::new(),
        }
    }

    /// The limited buckets, each with what a request of `bytes` takes from it.
    fn charges(&mut self, bytes: u64) -> impl Iterator<Item = (&mut Bucket, u64)> {
        self.buckets
            .iter_mut()
            .zip([1, bytes])
            .filter_map(|(bucket, amount)| Some((bucket.as_mut()?, amount)))
    }

    fn credit(&mut self, now: u64, bytes: u64) -> bool {
        self.charges(bytes).all(|(b, amount)| b.covers(now, amount))
    }

    /// Whether a request that arrives now would be admitted. Debits nothing.
    pub fn covers(&mut self, now: u64, bytes: u64) -> bool {
        self.held.is_empty() && self.credit(now, bytes)
    }

    /// Debits a request that [`Gate::covers`] accepted.
    pub fn take(&mut self, now: u64, bytes: u64) {
        self.charges(bytes)
            .for_each(|(b, amount)| b.take(now, amount));
    }

    /// Admits the request and returns it, or holds it behind the earlier ones.
    pub fn offer(&mut self, now: u64, bytes: u64, t: T) -> Option<T> {
        if self.covers(now, bytes) {
            self.take(now, bytes);
            return Some(t);
        }
        self.held.push_back((bytes, t));
        None
    }

    /// Admits the oldest held request, if it is covered.
    pub fn release(&mut self, now: u64) -> Option<T> {
        let bytes = self.held.front()?.0;
        if !self.credit(now, bytes) {
            return None;
        }
        self.take(now, bytes);
        self.held.pop_front().map(|(_, t)| t)
    }

    /// The first time at which [`Gate::release`] admits the oldest held request.
    pub fn due(&mut self, now: u64) -> Option<u64> {
        let bytes = self.held.front()?.0;
        self.charges(bytes)
            .map(|(b, amount)| b.due(now, amount))
            .max()
    }

    /// Empties the queue, in arrival order.
    pub fn drain(&mut self) -> Vec<T> {
        self.held.drain(..).map(|(_, t)| t).collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const SEC: u64 = 1_000_000;
    const MIB: u64 = 1 << 20;

    fn policy(iops: u64, bytes_per_second: u64, burst_iops: u64, burst_bytes: u64) -> Policy {
        Policy {
            iops,
            bytes_per_second,
            burst_iops,
            burst_bytes,
        }
    }

    fn gate(p: Policy, now: u64) -> Gate<u32> {
        assert_eq!(p.check(), Ok(()));
        Gate::new(&p, now)
    }

    /// How many requests of `bytes` are admitted at `now`.
    fn admitted(g: &mut Gate<u32>, now: u64, bytes: u64) -> u64 {
        let mut n = 0;
        while g.covers(now, bytes) {
            g.take(now, bytes);
            n += 1;
        }
        n
    }

    /// The head is admitted at `due` and not a microsecond before; returns that time.
    fn release_at_due(g: &mut Gate<u32>, now: u64, want: u32) -> u64 {
        let due = g.due(now).unwrap();
        assert!(due > now);
        assert_eq!(g.release(due - 1), None);
        assert_eq!(g.due(due - 1), Some(due));
        assert_eq!(g.release(due), Some(want));
        due
    }

    #[test]
    fn policy_check_matches_the_contract() {
        let max = u64::MAX;
        for (p, want) in [
            (policy(0, 0, 0, 0), Ok(())),
            (policy(1, 0, 0, 0), Ok(())),
            (policy(1, 0, 1, 0), Ok(())),
            (policy(0, MIB, 0, 0), Ok(())),
            (policy(0, MIB, 0, MIB), Ok(())),
            (policy(max, max, max, max), Ok(())),
            (policy(0, 0, 1, 0), Err("burst_iops needs iops")),
            (policy(0, MIB, 1, 0), Err("burst_iops needs iops")),
            (
                policy(1, 0, 0, MIB),
                Err("burst_bytes needs bytes_per_second"),
            ),
            (
                policy(0, 0, 0, 1),
                Err("burst_bytes needs bytes_per_second"),
            ),
            (
                policy(0, 1, 0, 0),
                Err("bytes_per_second must be 0 or at least 1048576"),
            ),
            (
                policy(0, MIB - 1, 0, 0),
                Err("bytes_per_second must be 0 or at least 1048576"),
            ),
            (
                policy(0, MIB, 0, 1),
                Err("burst_bytes must be 0 or at least 1048576"),
            ),
            (
                policy(0, MIB, 0, MIB - 1),
                Err("burst_bytes must be 0 or at least 1048576"),
            ),
            // The first rule that fails is the answer.
            (policy(0, 0, 1, 1), Err("burst_iops needs iops")),
            (policy(0, 1, 1, 1), Err("burst_iops needs iops")),
            (
                policy(0, 1, 0, 1),
                Err("bytes_per_second must be 0 or at least 1048576"),
            ),
        ] {
            assert_eq!(p.check(), want, "{p:?}");
        }
        assert!(!policy(0, 0, 0, 0).limited());
        assert!(policy(1, 0, 0, 0).limited());
        assert!(policy(0, MIB, 0, 0).limited());
    }

    #[test]
    fn starts_empty_and_refills_at_the_rate() {
        let start = 7 * SEC;
        let mut g = gate(policy(4, 0, 100, 0), start);
        assert!(!g.covers(start, 0));
        assert!(!g.covers(start + SEC / 4 - 1, 0));
        assert_eq!(admitted(&mut g, start + SEC / 4, 0), 1);
        assert_eq!(admitted(&mut g, start + 3 * SEC, 0), 11);

        let mut g = gate(policy(0, MIB, 0, 8 * MIB), start);
        assert!(!g.covers(start, 1));
        assert!(!g.covers(start + 2 * SEC - 1, 2 * MIB));
        assert!(g.covers(start + 2 * SEC, 2 * MIB));
    }

    #[test]
    fn caps_at_the_burst() {
        let mut g = gate(policy(10, 0, 3, 0), 0);
        assert_eq!(admitted(&mut g, 3600 * SEC, 0), 3);
        let mut g = gate(policy(0, MIB, 0, 2 * MIB), 0);
        assert_eq!(admitted(&mut g, 3600 * SEC, 4096), 512);
    }

    #[test]
    fn burst_zero_is_one_second() {
        let mut g = gate(policy(10, 0, 0, 0), 0);
        assert_eq!(admitted(&mut g, 3600 * SEC, 0), 10);
        let mut g = gate(policy(0, 3 * MIB, 0, 0), 0);
        assert_eq!(admitted(&mut g, 3600 * SEC, MIB), 3);
    }

    #[test]
    fn both_dimensions_must_cover() {
        // The bytes come later: 1 MiB takes 1 s, a request 0.1 s.
        let mut g = gate(policy(10, MIB, 0, 0), 0);
        assert_eq!(g.offer(SEC / 2, MIB, 1), None);
        assert_eq!(release_at_due(&mut g, SEC / 2, 1), SEC);
        // Both were debited: the requests hold 9, the bytes nothing.
        assert!(!g.covers(SEC, 1));
        assert_eq!(admitted(&mut g, SEC, 0), 9);

        // The request comes later.
        let mut g = gate(policy(1, 100 * MIB, 0, 0), 0);
        assert_eq!(g.offer(SEC / 2, MIB, 1), None);
        assert_eq!(release_at_due(&mut g, SEC / 2, 1), SEC);
    }

    #[test]
    fn covers_never_debits() {
        let mut g = gate(policy(1, MIB, 0, 0), 0);
        for _ in 0..3 {
            assert!(g.covers(SEC, MIB));
        }
        assert_eq!(g.offer(SEC, MIB, 1), Some(1));
        assert!(!g.covers(SEC, MIB));
    }

    #[test]
    fn a_cost_above_the_burst_is_admitted_at_a_full_bucket() {
        let mut g = gate(policy(0, MIB, 0, 2 * MIB), 0);
        assert_eq!(g.offer(0, u64::MAX, 1), None);
        assert_eq!(release_at_due(&mut g, 0, 1), 2 * SEC);
        assert!(!g.covers(2 * SEC, 1));
    }

    #[test]
    fn a_large_head_is_not_overtaken() {
        let mut g = gate(policy(0, MIB, 0, 0), 0);
        assert_eq!(g.offer(SEC / 2, MIB, 1), None);
        assert_eq!(g.offer(SEC / 2, 4096, 2), None);
        assert_eq!(g.offer(SEC / 2, 0, 3), None);
        assert!(!g.covers(SEC / 2, 0));
        assert_eq!(g.release(SEC / 2), None);
        // Credit for the head does not let a new arrival past it either.
        assert!(!g.covers(SEC, 0));
        assert_eq!(g.offer(SEC, 0, 4), None);
        assert_eq!(g.release(SEC), Some(1));
        assert_eq!(g.release(SEC), None);
        assert_eq!(g.drain(), [2, 3, 4]);
        assert_eq!(g.due(SEC), None);
        assert_eq!(g.release(2 * SEC), None);
        assert!(g.covers(2 * SEC, MIB));
    }

    #[test]
    fn due_is_the_first_covered_microsecond() {
        // None of these rates divides a second.
        for iops in [1, 3, 7, 999_983, 1_000_003] {
            let mut g = gate(policy(iops, 0, 1, 0), 5);
            let mut now = 5;
            for i in 0..20 {
                assert_eq!(g.offer(now, 0, i), None);
                now = release_at_due(&mut g, now, i);
            }
        }
        for rate in [MIB, MIB + 1, 3 * MIB + 7] {
            let mut g = gate(policy(0, rate, 0, 0), 5);
            let mut now = 5;
            for i in 0..20 {
                assert_eq!(g.offer(now, 4097 + u64::from(i), i), None);
                now = release_at_due(&mut g, now, i);
            }
        }
        // A head that is covered already is due now.
        let mut g = gate(policy(1, 0, 0, 0), 0);
        assert_eq!(g.offer(0, 0, 1), None);
        assert_eq!(g.due(5 * SEC), Some(5 * SEC));
    }

    #[test]
    fn a_clock_that_stops_or_goes_back_earns_nothing() {
        let mut g = gate(policy(1, 0, 5, 0), 10 * SEC);
        assert_eq!(admitted(&mut g, 11 * SEC, 0), 1);
        assert_eq!(g.offer(11 * SEC, 0, 1), None);
        assert_eq!(g.release(11 * SEC), None);
        // Back by 5 s: the second from 11 s to 12 s is still to be earned, and only once.
        assert_eq!(g.release(6 * SEC), None);
        assert_eq!(g.due(6 * SEC), Some(12 * SEC));
        assert_eq!(release_at_due(&mut g, 6 * SEC, 1), 12 * SEC);
        assert!(!g.covers(12 * SEC, 0));
        // Credit from before the step stays, and is usable at once.
        assert!(g.covers(13 * SEC, 0));
        assert_eq!(g.offer(6 * SEC, 0, 2), Some(2));
    }

    #[test]
    fn huge_values_do_not_overflow() {
        let max = u64::MAX;
        let mut g = gate(policy(max, max, max, max), 0);
        assert_eq!(g.offer(0, max, 1), None);
        assert_eq!(release_at_due(&mut g, 0, 1), SEC);
        assert!(g.covers(max, max));
        g.take(max, max);
        assert!(!g.covers(max, max));

        // A full bucket and the longest refill at the highest rate.
        let mut g = gate(policy(0, max, 0, 0), 0);
        assert!(g.covers(SEC, max));
        assert!(g.covers(max, max));

        // Never covered within the clock: due says so, and does not wrap.
        let mut g = gate(policy(0, MIB, 0, max), max / 2);
        assert_eq!(g.offer(max / 2, max, 1), None);
        assert_eq!(g.due(max / 2), Some(max));
        assert_eq!(g.release(max - 1), None);
        let mut g = gate(policy(1, 0, 0, 0), max - 1);
        assert_eq!(g.offer(max - 1, 0, 1), None);
        assert_eq!(g.due(max - 1), Some(max));
        // The wait alone is past u64, with a policy that `check` refuses.
        let mut g = Gate::new(&policy(0, 1, 0, max), 0);
        assert_eq!(g.offer(0, max, 1), None);
        assert_eq!(g.due(0), Some(max));
    }

    #[test]
    fn admitted_never_exceed_rate_times_window_plus_effective_burst() {
        let mut seed = 75u64;
        let mut rand = |n: u64| {
            seed = seed
                .wrapping_mul(6_364_136_223_846_793_005)
                .wrapping_add(1_442_695_040_888_963_407);
            (seed >> 33) % n
        };
        for p in [
            policy(100, 0, 0, 0),
            policy(100, 0, 7, 0),
            policy(0, 5 * MIB, 0, 0),
            policy(0, 5 * MIB, 0, MIB),
            policy(50, 20 * MIB, 0, 0),
            policy(50, 20 * MIB, 200, 64 * MIB),
        ] {
            let mut g = Gate::new(&p, 0);
            // The time and the running totals after each admission, from the empty start.
            let mut log = vec![(0u64, [0u64; 2])];
            let mut admit = |now, bytes| {
                let [n, sum] = log.last().unwrap().1;
                log.push((now, [n + 1, sum + bytes]));
            };
            let mut now = 0;
            for _ in 0..2000 {
                now += match rand(20) {
                    0 => rand(3 * SEC),
                    1..=9 => 0,
                    _ => rand(SEC / 20),
                };
                while let Some(bytes) = g.release(now) {
                    admit(now, bytes);
                }
                let bytes = 4096 * (1 + rand(256));
                if let Some(bytes) = g.offer(now, bytes, bytes) {
                    admit(now, bytes);
                }
            }
            while let Some(due) = g.due(now) {
                now = due;
                admit(now, g.release(now).unwrap());
            }
            assert_eq!(log.len(), 2001);

            let limits = [(p.iops, p.burst_iops), (p.bytes_per_second, p.burst_bytes)];
            for (dim, (rate, burst)) in limits.into_iter().enumerate() {
                if rate == 0 {
                    continue;
                }
                let burst = if burst == 0 { rate } else { burst };
                for i in 1..log.len() {
                    // The start is empty, so everything up to here fits the rate alone.
                    assert!(log[i].1[dim] * SEC <= rate * log[i].0, "{p:?}");
                    for j in i..log.len() {
                        let sum = log[j].1[dim] - log[i - 1].1[dim];
                        let window = log[j].0 - log[i].0;
                        assert!(sum * SEC <= burst * SEC + rate * window, "{p:?} {i} {j}");
                    }
                }
            }
        }
    }
}
