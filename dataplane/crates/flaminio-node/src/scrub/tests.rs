//! Tests of the driver, with a clock under test. `tests/engine/scrub.rs` has those of a pass
//! beside the engine's other work.

use std::sync::{Arc, Mutex};

use flaminio_format::checksum::block_checksums;
use flaminio_format::layout::LayoutParams;
use flaminio_format::mkfs::FormatOptions;
use flaminio_store::{ChunkKey, MemDevice, StoreConfig};

use super::*;

const MIB: u64 = 1 << 20;
const BLOCK: u64 = 4096;
const HOUR: Duration = Duration::from_secs(3600);
const KEY: ChunkKey = ChunkKey {
    volume: Uuid([0xAB; 16]),
    index: 7,
};

/// Keeps what was submitted. It answers nothing by itself.
#[derive(Clone, Default)]
struct Held(Arc<Mutex<Vec<ScrubRead>>>);

impl ScrubReader for Held {
    fn submit(&self, read: ScrubRead) {
        self.0.lock().unwrap().push(read);
    }
}

struct Rig {
    store: Store<MemDevice>,
    scrub: Scrub,
    held: Held,
    now: Instant,
    log: Vec<String>,
    /// Every read issued, with its time.
    reads: Vec<(Instant, u64)>,
}

/// A chunk with `blocks` stored blocks, on clusters of 64 KiB.
fn store(size: u64, blocks: u64) -> Store<MemDevice> {
    let dev = MemDevice::new(256 * MIB);
    let options = FormatOptions {
        disk_uuid: Uuid([1; 16]),
        cluster_uuid: Uuid::NIL,
        format_nonce: 1,
        created_unix_secs: 0,
        layout: LayoutParams {
            journal_size: Some(16 * MIB),
            ..Default::default()
        },
        label: String::new(),
    };
    Store::format(&dev, &options).unwrap();
    let mut s = Store::open(dev, StoreConfig::default()).unwrap();
    s.create_chunk(KEY, size, size, 1).unwrap();
    for at in (0..blocks * BLOCK).step_by(MIB as usize) {
        let len = MIB.min(blocks * BLOCK - at);
        s.write(KEY, at, &vec![at as u8 | 1; len as usize], at / MIB + 1, 1)
            .unwrap();
    }
    s
}

impl Rig {
    fn new(cfg: ScrubConfig, store: Store<MemDevice>) -> Self {
        let (held, now, mut log) = (Held::default(), Instant::now(), Vec::new());
        let reader = Box::new(held.clone());
        let scrub = Scrub::new(reader, cfg, now, &mut |l: &str| log.push(l.into()));
        Self {
            store,
            scrub,
            held,
            now,
            log,
            reads: Vec::new(),
        }
    }

    fn step(&mut self) {
        let log = &mut |l: &str| self.log.push(l.into());
        self.scrub.step(&mut self.store, self.now, log);
        let out = self.held.0.lock().unwrap();
        assert!(out.len() <= 1, "more than one read out");
        if let Some(read) = out.first()
            && self.scrub.reads > self.reads.len() as u64
        {
            assert!(read.len <= 64 << 10);
            self.reads.push((self.now, read.len as u64));
        }
        drop(out);
        assert!(self.scrub.due().is_none_or(|due| due > self.now));
    }

    fn start(&mut self) -> ScrubAnswer {
        let log = &mut |l: &str| self.log.push(l.into());
        self.scrub.start(&self.store, self.now, log)
    }

    fn stop(&mut self) -> ScrubAnswer {
        let log = &mut |l: &str| self.log.push(l.into());
        self.scrub.stop(self.now, log)
    }

    fn out(&self) -> Option<ScrubRead> {
        self.held.0.lock().unwrap().first().copied()
    }

    /// The checksums of what the medium holds.
    fn read(&self, read: ScrubRead) -> io::Result<Vec<u32>> {
        let mut buf = vec![0; read.len];
        self.store.device().read_at(read.offset, &mut buf)?;
        Ok(block_checksums(&buf))
    }

    /// Answers the read that is out, and steps as the engine does.
    fn answer(&mut self, result: io::Result<Vec<u32>>) {
        let read = self.held.0.lock().unwrap().pop().expect("a read out");
        self.done(read.id, result);
    }

    fn done(&mut self, id: u64, result: io::Result<Vec<u32>>) {
        let log = &mut |l: &str| self.log.push(l.into());
        self.scrub.done(&mut self.store, self.now, id, &result, log);
        self.step();
    }

    /// Runs the pass to its end: each read takes `service`, and each wake is `late`.
    fn run(
        &mut self,
        service: Duration,
        mut late: impl FnMut() -> Duration,
        mut result: impl FnMut(&Self, ScrubRead) -> io::Result<Vec<u32>>,
    ) -> ScrubPass {
        self.step();
        while self.scrub.running.is_some() {
            if let Some(read) = self.out() {
                self.now += service;
                let crcs = result(self, read);
                self.answer(crcs);
                continue;
            }
            self.now = self.scrub.due().unwrap() + late();
            self.step();
            // A wake reads, scans or ends the pass. It never only finds that it is too early.
            assert!(
                self.out().is_some()
                    || self.scrub.running.is_none()
                    || self.scrub.due() == Some(self.now + SCAN_PAUSE),
                "a wake for nothing"
            );
        }
        self.scrub.last.clone().unwrap()
    }

    fn finish(&mut self) -> ScrubPass {
        self.run(Duration::ZERO, || Duration::ZERO, |r, read| r.read(read))
    }

    fn how(&self) -> Option<ScrubEnd> {
        self.scrub.last.as_ref()?.ended.map(|(_, how)| how)
    }

    /// Makes the store unusable, as a failed write does.
    fn poison(&mut self) {
        self.store.device().fail_after(Some(0));
        self.store.write(KEY, 0, &[9; 4096], 99, 1).unwrap_err();
        assert!(self.store.is_poisoned());
        self.store.device().fail_after(None);
    }
}

fn cfg(rate_mib: u64, period_hours: Option<u64>) -> ScrubConfig {
    ScrubConfig::new(rate_mib, period_hours).unwrap()
}

/// No window of one second, wherever it starts, holds more than `rate` bytes.
fn assert_within(reads: &[(Instant, u64)], rate: u64) {
    let (mut end, mut sum) = (0, 0);
    for (i, &(at, len)) in reads.iter().enumerate() {
        while end < reads.len() && reads[end].0 < at + SECOND {
            sum += reads[end].1;
            end += 1;
        }
        assert!(sum <= rate, "{sum} bytes in the second from read {i}");
        sum -= len;
    }
}

/// Bytes a second from the first read to the last.
fn speed(reads: &[(Instant, u64)]) -> f64 {
    let bytes: u64 = reads[1..].iter().map(|r| r.1).sum();
    bytes as f64 / (reads.last().unwrap().0 - reads[0].0).as_secs_f64()
}

/// Lateness of 0 to 10 ms, in no order.
fn up_to_10_ms() -> impl FnMut() -> Duration {
    let mut n = 0u64;
    move || {
        n = n
            .wrapping_mul(6_364_136_223_846_793_005)
            .wrapping_add(1_442_695_040_888_963_407);
        Duration::from_micros((n >> 33) % 10_001)
    }
}

#[test]
fn an_idle_node_reads_at_the_rate_and_never_above_it() {
    // One read in eight does not match: its blocks are read again alone.
    let some_bad = |r: &Rig, read: ScrubRead| {
        let mut crcs = r.read(read)?;
        if read.offset >> 16 & 7 == 0 {
            crcs.iter_mut().for_each(|c| *c ^= 1);
        }
        Ok(crcs)
    };
    for rate in [1, 4] {
        let mut wakes: [Box<dyn FnMut() -> Duration>; 2] =
            [Box::new(|| Duration::ZERO), Box::new(up_to_10_ms())];
        for late in &mut wakes {
            let blocks = rate * 4 * 256;
            let mut r = Rig::new(cfg(rate, None), store(32 * MIB, blocks));
            r.start();
            let pass = r.run(Duration::from_micros(300), late, some_bad);
            assert_eq!(pass.checked + pass.mismatches, blocks);
            assert!(pass.mismatches > 0);
            assert!(r.reads.iter().any(|(_, len)| *len == BLOCK));
            assert_within(&r.reads, rate * MIB);
            let speed = speed(&r.reads) / (rate * MIB) as f64;
            assert!(speed > 0.9, "{speed} of {rate} MiB/s");
        }
    }
}

/// The rates that would need more data than a test's store has.
#[test]
fn the_throttle_keeps_to_the_highest_rate() {
    for (rate, service, len) in [(1024, 20, MAX_READ), (32, 300, MAX_READ), (1, 300, BLOCK)] {
        let mut late = up_to_10_ms();
        let mut now = Instant::now();
        let mut t = Throttle::new(rate * MIB, now);
        let (start, mut reads) = (now, Vec::new());
        while now < start + 4 * SECOND {
            let at = t.earliest(now);
            if at > now {
                now = at + late();
                assert!(t.earliest(now) <= now);
            }
            t.charge(now, len);
            reads.push((now, len));
            now += Duration::from_micros(service);
        }
        assert_within(&reads, rate * MIB);
        assert!(speed(&reads) > 0.9 * (rate * MIB) as f64);
    }
}

/// After a pause it makes up for 10 ms, not for the whole pause.
#[test]
fn a_pause_is_not_made_up_for_by_a_burst() {
    let start = Instant::now();
    let mut t = Throttle::new(32 * MIB, start);
    let now = start + 10 * SECOND;
    let mut burst = 0;
    while t.earliest(now) <= now {
        t.charge(now, MAX_READ);
        burst += 1;
    }
    // 10 ms at 512 reads a second, and the read that is due.
    assert_eq!(burst, 6);
}

/// The limit is of the disk, not of a pass: stopping and starting gains no bytes.
#[test]
fn a_new_pass_keeps_to_the_rate_of_the_last() {
    let mut r = Rig::new(cfg(1, None), store(4 * MIB, 512));
    for _ in 0..40 {
        r.start();
        r.step();
        if let Some(read) = r.out() {
            let crcs = r.read(read);
            r.answer(crcs);
        }
        r.stop();
        r.now += Duration::from_millis(1);
    }
    assert!(r.reads.len() < 4, "{} reads in 40 ms", r.reads.len());
}

#[test]
fn a_sparse_map_is_scanned_once_a_millisecond() {
    let size = 512 * MIB;
    let mut s = store(size, 0);
    // Zeros over a snapshot, each to be looked at, and data at the end.
    s.snapshot(KEY, 1, 1).unwrap();
    s.discard(KEY, 0, size, 1).unwrap();
    s.write(KEY, size - 4096, &[1; 4096], 1, 1).unwrap();
    let mut r = Rig::new(cfg(32, None), s);
    r.start();
    let started = r.now;
    let pass = r.finish();
    assert_eq!((pass.checked, r.reads.len()), (16, 1));
    // 8,192 clusters and the empty layer below, 4,096 a scan: the third finds the data.
    assert_eq!(r.reads[0].0 - started, 2 * SCAN_PAUSE);
}

#[test]
fn passes_start_a_period_after_the_start_and_after_each_end() {
    let mut r = Rig::new(cfg(32, Some(5)), store(4 * MIB, 64));
    assert_eq!(r.scrub.due(), Some(r.now + 5 * HOUR));
    r.now += 5 * HOUR - Duration::from_nanos(1);
    r.step();
    assert!(r.scrub.running.is_none());
    r.now += Duration::from_nanos(1);
    r.step();
    assert!(r.out().is_some(), "the wake that starts a pass reads");
    assert_eq!(r.scrub.report().next_start, None);
    // However long the pass takes, the next is a period after its end.
    r.now += 7 * HOUR;
    let pass = r.finish();
    assert_eq!(
        (pass.id, pass.checked, r.how()),
        (1, 64, Some(ScrubEnd::Complete))
    );
    assert_eq!(pass.blocks_left, 0);
    assert_eq!(r.scrub.due(), Some(r.now + 5 * HOUR));

    // On request, and stopped: the schedule moves.
    r.now += 2 * HOUR;
    assert_eq!(r.start(), ScrubAnswer::Started(2));
    r.now += HOUR;
    assert_eq!(r.stop(), ScrubAnswer::Stopping(2));
    assert_eq!(r.how(), Some(ScrubEnd::Operator));
    assert_eq!(r.scrub.due(), Some(r.now + 5 * HOUR));

    // Failed: likewise, and the next fails too.
    r.poison();
    for id in 3..5 {
        r.now += 5 * HOUR;
        r.step();
        assert_eq!(r.scrub.last.as_ref().unwrap().id, id);
        assert_eq!(r.how(), Some(ScrubEnd::Poisoned));
        assert_eq!(r.scrub.due(), Some(r.now + 5 * HOUR));
    }
    let totals = r.scrub.report().totals;
    assert_eq!((totals.passes, totals.checked), (4, 64));
    let due = r.log.iter().filter(|l| l.contains("due in 5 h")).count();
    assert_eq!(due, 5, "{:?}", r.log);
}

#[test]
fn with_the_period_off_passes_run_on_request_only() {
    let mut r = Rig::new(cfg(32, None), store(4 * MIB, 64));
    assert_eq!(r.scrub.due(), None);
    r.now += 100_000 * HOUR;
    r.step();
    assert!(r.scrub.running.is_none());
    assert_eq!(r.start(), ScrubAnswer::Started(1));
    assert_eq!(r.finish().checked, 64);
    assert_eq!(r.scrub.due(), None);
}

#[test]
fn the_default_is_32_mib_a_second_every_14_days() {
    assert_eq!(ScrubConfig::default(), cfg(32, Some(14 * 24)));
}

#[test]
fn rates_and_periods_out_of_range_are_refused() {
    for (rate, period, ok) in [
        (0, None, false),
        (1, None, true),
        (1024, Some(1), true),
        (1025, None, false),
        (u64::MAX, None, false),
        (32, Some(0), false),
        (32, Some(87_600), true),
        (32, Some(87_601), false),
        (32, Some(u64::MAX), false),
    ] {
        let got = ScrubConfig::new(rate, period).is_ok();
        assert_eq!(got, ok, "{rate} MiB/s, {period:?} h");
    }
}

#[test]
fn a_second_start_starts_none_and_a_stop_waits_for_the_read_that_is_out() {
    let mut r = Rig::new(cfg(32, None), store(4 * MIB, 64));
    assert_eq!(r.stop(), ScrubAnswer::Idle);
    assert_eq!(r.start(), ScrubAnswer::Started(1));
    r.step();
    let read = r.out().unwrap();
    assert_eq!(r.start(), ScrubAnswer::AlreadyRunning(1));
    assert_eq!(r.stop(), ScrubAnswer::Stopping(1));
    assert_eq!(r.stop(), ScrubAnswer::Stopping(1));
    assert_eq!(r.start(), ScrubAnswer::AlreadyRunning(1));
    r.now += HOUR;
    r.step();
    assert!(r.scrub.report().running.is_some(), "its read is still out");
    assert_eq!(r.scrub.due(), None);

    let crcs = r.read(read);
    r.answer(crcs);
    let report = r.scrub.report();
    assert_eq!(report.running, None);
    let last = report.last.unwrap();
    assert_eq!(last.ended, Some((r.now, ScrubEnd::Operator)));
    assert_eq!((last.checked, last.blocks_left, r.reads.len()), (16, 48, 1));
    assert_eq!(r.stop(), ScrubAnswer::Idle);
    // The store took its ticket back: the next pass reads.
    assert_eq!(r.start(), ScrubAnswer::Started(2));
    r.now += SECOND;
    r.step();
    let read = r.out().unwrap();
    // The totals have the running pass's blocks at once, and the pass once it ended.
    let crcs = r.read(read);
    r.answer(crcs);
    let report = r.scrub.report();
    assert!(report.running.is_some());
    assert_eq!((report.totals.passes, report.totals.checked), (1, 32));
}

#[test]
fn an_answer_to_no_read_that_is_out_changes_nothing() {
    let mut r = Rig::new(cfg(32, None), store(4 * MIB, 64));
    r.done(1, Ok(vec![0; 16]));
    r.start();
    r.step();
    let read = r.out().unwrap();
    r.done(read.id + 1, Ok(vec![0; 16]));
    assert_eq!(r.out(), Some(read));
    assert_eq!(r.scrub.due(), None);
    let pass = r.finish();
    assert_eq!((pass.checked, pass.mismatches), (64, 0));
}

#[test]
fn a_shutdown_ends_the_pass_and_waits_for_no_read() {
    let mut r = Rig::new(cfg(32, Some(1)), store(4 * MIB, 64));
    r.start();
    r.step();
    assert!(r.out().is_some());
    let log = &mut |l: &str| r.log.push(l.into());
    r.scrub.shutdown(r.now, log);
    assert_eq!(r.how(), Some(ScrubEnd::Shutdown));
    assert!(r.log.last().unwrap().contains("stopped by the shutdown"));
}

#[test]
fn findings_past_the_bound_are_counted_exactly() {
    let blocks = 1200;
    let mut r = Rig::new(cfg(1024, None), store(8 * MIB, blocks));
    r.start();
    // Every other block does not match, and the last 16 cannot be read.
    let mut first = None;
    let pass = r.run(
        Duration::ZERO,
        || Duration::ZERO,
        |r, read| {
            let block = (read.offset - *first.get_or_insert(read.offset)) / BLOCK;
            if block >= blocks - 16 {
                return Err(io::Error::other("a \"bad\"\nsector"));
            }
            let mut crcs = r.read(read)?;
            for (i, crc) in crcs.iter_mut().enumerate() {
                *crc ^= (block as u32 + i as u32) & 1;
            }
            Ok(crcs)
        },
    );
    assert_eq!((pass.mismatches, pass.unreadable), (592, 16));
    assert_eq!((pass.checked, pass.skipped), (592, 0));
    assert_eq!((pass.findings.len(), pass.omitted()), (608, 0));

    // All of them: more than are kept.
    r.start();
    let from = r.log.len();
    let pass = r.run(
        Duration::ZERO,
        || Duration::ZERO,
        |r, read| Ok(r.read(read)?.iter().map(|c| c ^ 1).collect()),
    );
    assert_eq!(
        (pass.mismatches, pass.unreadable, pass.checked),
        (1200, 0, 0)
    );
    assert_eq!((pass.findings.len(), pass.omitted()), (1024, 176));
    let found: std::collections::BTreeSet<u64> = pass.findings.iter().map(|f| f.block).collect();
    assert_eq!(found.len(), 1024, "each once");
    let lines = |what: &str| r.log[from..].iter().filter(|l| l.contains(what)).count();
    assert_eq!(lines(": mismatch"), 1024);
    assert_eq!(lines("further ones are only counted"), 1);
    // Those two, the end, and that no other pass is due.
    assert_eq!(r.log.len() - from, 1027);

    let totals = r.scrub.report().totals;
    let want = ScrubTotals {
        passes: 2,
        checked: 592,
        mismatches: 1792,
        unreadable: 16,
    };
    assert_eq!(totals, want);
}

#[test]
fn a_finding_is_logged_by_its_place_and_an_error_on_one_line() {
    let mut r = Rig::new(cfg(1024, None), store(4 * MIB, 16));
    r.start();
    r.run(
        Duration::ZERO,
        || Duration::ZERO,
        |r, read| {
            if read.len > 4096 {
                return r.read(read).map(|crcs| crcs[1..].to_vec());
            }
            match r.reads.len() {
                // The first block fails, the second comes back short, the third is another block.
                2 => Err(io::Error::other("a \"bad\"\nsector")),
                3 => Ok(vec![]),
                4 | 18 => Ok(vec![0xDEAD_BEEF]),
                _ => r.read(read),
            }
        },
    );
    let at =
        "flaminio-node: scrub pass 1: volume abababab-abab-abab-abab-abababababab chunk 7 layer 0";
    let found: Vec<&String> = r.log.iter().filter(|l| l.contains("chunk")).collect();
    assert_eq!(
        found,
        [
            &format!(r#"{at} block 0: unreadable: "a \"bad\"\nsector""#),
            &format!(r#"{at} block 1: unreadable: "not all of it was read""#),
            &format!("{at} block 2: mismatch"),
        ]
    );
    assert!(r.log.iter().all(|l| !l.contains('\n')));
}

#[test]
fn a_poisoned_store_fails_the_pass_at_its_next_step() {
    // With no read out: before the pace allows another.
    let mut r = Rig::new(cfg(1, None), store(4 * MIB, 64));
    r.start();
    r.step();
    let crcs = r.read(r.out().unwrap());
    r.answer(crcs);
    assert!(r.scrub.due().unwrap() > r.now);
    r.poison();
    r.step();
    assert_eq!(r.how(), Some(ScrubEnd::Poisoned));
    assert_eq!(r.reads.len(), 1);

    // With one out: once it is back, and whatever it brings is no finding.
    let mut r = Rig::new(cfg(1, None), store(4 * MIB, 64));
    r.start();
    r.step();
    r.poison();
    r.step();
    assert!(r.scrub.running.is_some());
    r.answer(Ok(vec![0; 16]));
    assert_eq!(r.how(), Some(ScrubEnd::Poisoned));
    let last = r.scrub.last.as_ref().unwrap();
    assert_eq!((last.mismatches, last.checked), (0, 0));

    // A start on it fails at once.
    assert_eq!(r.start(), ScrubAnswer::Started(2));
    assert_eq!(r.scrub.last.as_ref().unwrap().id, 2);
    assert_eq!(r.how(), Some(ScrubEnd::Poisoned));
}

/// A read that did not match, and its blocks rewritten before each is read again.
#[test]
fn blocks_rewritten_between_two_reads_are_counted_as_skipped() {
    let mut r = Rig::new(cfg(1024, None), store(4 * MIB, 64));
    r.start();
    r.step();
    r.answer(Ok(vec![0; 16]));
    r.store.write(KEY, 0, &[9; 64 << 10], 99, 1).unwrap();
    let pass = r.finish();
    assert_eq!((pass.checked, pass.skipped, pass.mismatches), (48, 16, 0));
    assert_eq!(r.reads.len(), 4);
}
