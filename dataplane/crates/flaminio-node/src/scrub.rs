//! The driver of the scrub pass (docs/issues/46): when a pass starts, how fast it reads, and what
//! it found. The store plans each read and decides what it means (`flaminio_store::ScrubCursor`);
//! a [`ScrubReader`] does it on a thread of its own, so that the engine never waits for one.
//!
//! A pass needs no epoch, no token and no metadata, and its times are the process's own, so it
//! goes on under a quarantined clock. It sends nothing and changes nothing.

use std::collections::VecDeque;
use std::io;
use std::time::{Duration, Instant};

use flaminio_format::Uuid;
use flaminio_store::{
    BlockDevice, ScrubCursor, ScrubFinding, ScrubFindingKind, ScrubNext, ScrubTicket, Store,
};

/// Most findings a pass keeps and logs. It counts the others.
pub const MAX_FINDINGS: usize = 1024;

/// The store's largest read of a pass.
const MAX_READ: u64 = 64 << 10;
/// The window that the rate limit holds in.
const SECOND: Duration = Duration::from_secs(1);
/// How much lost time a driver that is woken late makes up for with reads back to back.
const CATCH_UP: Duration = Duration::from_millis(10);
/// The pause after a call that found nothing to read in as much of the map as one call may scan.
const SCAN_PAUSE: Duration = Duration::from_millis(1);

/// One read of a pass: whole 4 KiB blocks, 64 KiB at most.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ScrubRead {
    /// Names the read in its answer.
    pub id: u64,
    /// Byte offset on the device.
    pub offset: u64,
    /// Length in bytes.
    pub len: usize,
}

/// Reads the store's medium for the pass, one read at a time.
pub trait ScrubReader: Send {
    /// Starts a read and returns at once. `Input::ScrubDone` brings the CRC-32C of each block, or
    /// the error. A read that is never answered holds the pass, and nothing else.
    fn submit(&self, read: ScrubRead);
}

/// How fast a pass reads, and how often one starts by itself.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ScrubConfig {
    /// Bytes a second.
    rate: u64,
    period: Option<Duration>,
}

impl ScrubConfig {
    /// `rate_mib`: 1 to 1,024 MiB/s. `period_hours`: 1 to 87,600, or none for no automatic pass.
    pub fn new(rate_mib: u64, period_hours: Option<u64>) -> Result<Self, &'static str> {
        if !(1..=1024).contains(&rate_mib) {
            return Err("the scrub rate must be 1 to 1024 MiB/s");
        }
        if period_hours.is_some_and(|h| !(1..=87_600).contains(&h)) {
            return Err("the scrub period must be 1 to 87600 hours, or off");
        }
        Ok(Self {
            rate: rate_mib << 20,
            period: period_hours.map(|h| Duration::from_secs(h * 3600)),
        })
    }
}

/// 32 MiB/s, every 14 days.
impl Default for ScrubConfig {
    fn default() -> Self {
        Self {
            rate: 32 << 20,
            period: Some(Duration::from_secs(336 * 3600)),
        }
    }
}

/// The answer to a start or a stop. A number is the pass's ([`ScrubPass::id`]).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ScrubAnswer {
    Started(u64),
    /// A start while a pass runs starts none.
    AlreadyRunning(u64),
    /// The pass ends once the read that is out is back.
    Stopping(u64),
    /// A stop with no pass running.
    Idle,
    /// This node runs no pass: it has no reader.
    Unavailable,
}

/// How a pass ended.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ScrubEnd {
    /// It read every stored block that stayed in place.
    Complete,
    /// Stopped by an operator.
    Operator,
    /// Stopped by the node's shutdown.
    Shutdown,
    /// Failed: the store became unusable.
    Poisoned,
}

impl ScrubEnd {
    fn as_str(self) -> &'static str {
        match self {
            Self::Complete => "complete",
            Self::Operator => "stopped by an operator",
            Self::Shutdown => "stopped by the shutdown",
            Self::Poisoned => "failed: the store is unusable",
        }
    }
}

/// A pass: the running one, or one that ended.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ScrubPass {
    /// Counts the passes of this process, from 1.
    pub id: u64,
    pub started: Instant,
    /// None while it runs.
    pub ended: Option<(Instant, ScrubEnd)>,
    /// Blocks that match their checksum.
    pub checked: u64,
    /// Blocks rewritten, discarded or deleted while they were read.
    pub skipped: u64,
    /// An estimate of the blocks not read yet.
    pub blocks_left: u64,
    pub mismatches: u64,
    pub unreadable: u64,
    /// The first [`MAX_FINDINGS`] of the mismatches and unreadable blocks.
    pub findings: Vec<ScrubFinding>,
}

impl ScrubPass {
    /// Findings that were only counted.
    pub fn omitted(&self) -> u64 {
        (self.mismatches.saturating_add(self.unreadable)).saturating_sub(self.findings.len() as u64)
    }
}

/// Sums since the node started, over every pass however it ended, and the running one so far.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ScrubTotals {
    /// Passes that ended.
    pub passes: u64,
    pub checked: u64,
    pub mismatches: u64,
    pub unreadable: u64,
}

impl ScrubTotals {
    fn add(&mut self, pass: &ScrubPass) {
        self.checked = self.checked.saturating_add(pass.checked);
        self.mismatches = self.mismatches.saturating_add(pass.mismatches);
        self.unreadable = self.unreadable.saturating_add(pass.unreadable);
    }
}

/// The answer to a status request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ScrubStatus {
    /// The store's disk.
    pub disk: Uuid,
    /// None: this node runs no pass, for it has no reader.
    pub scrub: Option<ScrubReport>,
}

/// What a node that runs passes says of them.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ScrubReport {
    /// The rate limit, in bytes a second.
    pub rate: u64,
    /// When the next automatic pass starts. None while a pass runs, or with the period off.
    pub next_start: Option<Instant>,
    pub running: Option<ScrubPass>,
    /// The last pass that ended.
    pub last: Option<ScrubPass>,
    pub totals: ScrubTotals,
}

/// Holds a pass's reads to the rate: at most a second's bytes in any second, and no burst of them.
struct Throttle {
    /// Bytes a second.
    rate: u64,
    /// The next read's turn, by the pace.
    next: Instant,
    /// The reads of the last second, oldest first, and the sum of their bytes.
    reads: VecDeque<(Instant, u64)>,
    bytes: u64,
}

impl Throttle {
    fn new(rate: u64, now: Instant) -> Self {
        Self {
            rate,
            next: now,
            reads: VecDeque::new(),
            bytes: 0,
        }
    }

    /// When the next read may go, at `now` or later unless that has passed. The store says how
    /// long a read is only with its ticket, so there must be room for the largest.
    fn earliest(&mut self, now: Instant) -> Instant {
        while let Some(&(at, len)) = self.reads.front()
            && now >= at + SECOND
        {
            self.reads.pop_front();
            self.bytes -= len;
        }
        let (mut at, mut bytes) = (self.next, self.bytes);
        for &(read, len) in &self.reads {
            if bytes + MAX_READ <= self.rate {
                break;
            }
            bytes -= len;
            at = at.max(read + SECOND);
        }
        at
    }

    fn charge(&mut self, now: Instant, len: u64) {
        let cost = Duration::from_nanos((len * 1_000_000_000).div_ceil(self.rate));
        // max(next, now - CATCH_UP) + cost, without an instant before the clock's first.
        self.next = (self.next + CATCH_UP).max(now) - CATCH_UP + cost;
        self.reads.push_back((now, len));
        self.bytes += len;
    }
}

struct Running {
    pass: ScrubPass,
    cursor: ScrubCursor,
    /// The read that is out. The store holds its cluster until it is back.
    out: Option<(u64, ScrubTicket)>,
    /// An operator asked it to stop.
    stop: bool,
    /// When to go on, with no read out.
    due: Instant,
}

/// Where the log lines go.
type Log<'a> = &'a mut dyn FnMut(&str);

/// The passes of one node.
pub(crate) struct Scrub {
    reader: Box<dyn ScrubReader>,
    cfg: ScrubConfig,
    /// Outlives a pass: a new one right after a stop keeps to the rate too.
    throttle: Throttle,
    next_start: Option<Instant>,
    passes: u64,
    reads: u64,
    running: Option<Running>,
    last: Option<ScrubPass>,
    totals: ScrubTotals,
}

impl Scrub {
    pub fn new(reader: Box<dyn ScrubReader>, cfg: ScrubConfig, now: Instant, log: Log) -> Self {
        let mut scrub = Self {
            reader,
            cfg,
            throttle: Throttle::new(cfg.rate, now),
            next_start: None,
            passes: 0,
            reads: 0,
            running: None,
            last: None,
            totals: ScrubTotals::default(),
        };
        scrub.schedule(now, log);
        scrub
    }

    /// Plans the next automatic pass, one period from `now`.
    fn schedule(&mut self, now: Instant, log: Log) {
        self.next_start = self.cfg.period.map(|p| now + p);
        match self.cfg.period {
            Some(p) => log(&format!(
                "flaminio-node: scrub: the next automatic pass is due in {} h",
                p.as_secs() / 3600
            )),
            None => log("flaminio-node: scrub: no automatic pass: the period is off"),
        }
    }

    /// When [`Self::step`] has work. None while a read is out: its answer brings the next.
    pub fn due(&self) -> Option<Instant> {
        match &self.running {
            Some(run) => run.out.is_none().then_some(run.due),
            None => self.next_start,
        }
    }

    /// Starts the automatic pass, issues a read or scans the map, if one of them is due.
    /// [`Self::due`] is then absent or later than `now`.
    pub fn step<D: BlockDevice>(&mut self, store: &mut Store<D>, now: Instant, log: Log) {
        if self.running.as_ref().is_some_and(|r| r.out.is_none()) && store.is_poisoned() {
            return self.end(now, ScrubEnd::Poisoned, log);
        }
        if self.due().is_none_or(|due| now < due) {
            return;
        }
        if self.running.is_none() {
            self.start(store, now, log);
        }
        // None: the store is poisoned, and the pass has failed already.
        let Some(run) = &mut self.running else {
            return;
        };
        let at = self.throttle.earliest(now);
        if now < at {
            run.due = at;
            return;
        }
        loop {
            match store.next_scrub(&mut run.cursor) {
                Ok(ScrubNext::Read(ticket)) => {
                    self.throttle.charge(now, ticket.len as u64);
                    self.reads += 1;
                    self.reader.submit(ScrubRead {
                        id: self.reads,
                        offset: ticket.device_offset,
                        len: ticket.len,
                    });
                    run.out = Some((self.reads, ticket));
                    return;
                }
                // At most the blocks of one read.
                Ok(ScrubNext::Skipped) => {
                    run.pass.skipped = run.pass.skipped.saturating_add(1);
                }
                Ok(ScrubNext::Later) => {
                    run.due = now + SCAN_PAUSE;
                    return;
                }
                Ok(ScrubNext::Done) => return self.end(now, ScrubEnd::Complete, log),
                Err(_) => return self.end(now, ScrubEnd::Poisoned, log),
            }
        }
    }

    /// Starts a pass, unless one runs. The next step does its first read.
    pub fn start<D: BlockDevice>(
        &mut self,
        store: &Store<D>,
        now: Instant,
        log: Log,
    ) -> ScrubAnswer {
        if let Some(run) = &self.running {
            return ScrubAnswer::AlreadyRunning(run.pass.id);
        }
        self.passes += 1;
        self.next_start = None;
        let pass = ScrubPass {
            id: self.passes,
            started: now,
            ended: None,
            checked: 0,
            skipped: 0,
            blocks_left: 0,
            mismatches: 0,
            unreadable: 0,
            findings: Vec::new(),
        };
        log(&format!(
            "flaminio-node: scrub pass {} started, at up to {} MiB/s",
            pass.id,
            self.cfg.rate >> 20
        ));
        match store.start_scrub() {
            Ok(cursor) => {
                self.running = Some(Running {
                    pass,
                    cursor,
                    out: None,
                    stop: false,
                    due: now,
                });
            }
            Err(_) => self.ended(pass, now, ScrubEnd::Poisoned, log),
        }
        ScrubAnswer::Started(self.passes)
    }

    /// Stops the running pass: now, or once the read that is out is back.
    pub fn stop(&mut self, now: Instant, log: Log) -> ScrubAnswer {
        let Some(run) = &mut self.running else {
            return ScrubAnswer::Idle;
        };
        let id = run.pass.id;
        run.stop = true;
        if run.out.is_none() {
            self.end(now, ScrubEnd::Operator, log);
        }
        ScrubAnswer::Stopping(id)
    }

    /// Ends the running pass for the node's shutdown, which waits for no read. The store's hold
    /// on that read's cluster ends with the process.
    pub fn shutdown(&mut self, now: Instant, log: Log) {
        self.end(now, ScrubEnd::Shutdown, log);
    }

    /// Takes the answer to a read. The caller steps after it.
    pub fn done<D: BlockDevice>(
        &mut self,
        store: &mut Store<D>,
        now: Instant,
        id: u64,
        read: &io::Result<Vec<u32>>,
        log: Log,
    ) {
        let Some(run) = &mut self.running else {
            return;
        };
        let Some((_, ticket)) = run.out.take_if(|(out, _)| *out == id) else {
            return;
        };
        let Ok(result) = store.finish_scrub(&mut run.cursor, ticket, read) else {
            return self.end(now, ScrubEnd::Poisoned, log);
        };
        let pass = &mut run.pass;
        pass.checked = pass.checked.saturating_add(result.checked);
        pass.skipped = pass.skipped.saturating_add(result.skipped);
        for f in result.findings {
            let (count, what) = match f.kind {
                ScrubFindingKind::Mismatch => (&mut pass.mismatches, "mismatch".into()),
                ScrubFindingKind::Unreadable => {
                    let why = match read {
                        Err(e) => e.to_string(),
                        Ok(_) => "not all of it was read".into(),
                    };
                    // Quoted, so that it stays on its line.
                    (&mut pass.unreadable, format!("unreadable: {why:?}"))
                }
            };
            *count = count.saturating_add(1);
            if pass.findings.len() == MAX_FINDINGS {
                continue;
            }
            log(&format!(
                "flaminio-node: scrub pass {}: volume {} chunk {} layer {} block {}: {what}",
                pass.id, f.key.volume, f.key.index, f.layer, f.block
            ));
            pass.findings.push(f);
            if pass.findings.len() == MAX_FINDINGS {
                log(&format!(
                    "flaminio-node: scrub pass {}: {MAX_FINDINGS} findings: further ones are only counted",
                    pass.id
                ));
            }
        }
        run.due = now;
        if run.stop {
            self.end(now, ScrubEnd::Operator, log);
        }
    }

    pub fn report(&self) -> ScrubReport {
        let mut totals = self.totals;
        if let Some(run) = &self.running {
            totals.add(&run.pass);
        }
        ScrubReport {
            rate: self.cfg.rate,
            next_start: self.next_start,
            running: self.running.as_ref().map(|run| ScrubPass {
                blocks_left: run.cursor.blocks_left(),
                ..run.pass.clone()
            }),
            last: self.last.clone(),
            totals,
        }
    }

    fn end(&mut self, now: Instant, how: ScrubEnd, log: Log) {
        if let Some(run) = self.running.take() {
            let mut pass = run.pass;
            pass.blocks_left = run.cursor.blocks_left();
            self.ended(pass, now, how, log);
        }
    }

    fn ended(&mut self, mut pass: ScrubPass, now: Instant, how: ScrubEnd, log: Log) {
        pass.ended = Some((now, how));
        log(&format!(
            "flaminio-node: scrub pass {} ended after {} s, {}: {} blocks checked, {} skipped, {} mismatches, {} unreadable",
            pass.id,
            now.saturating_duration_since(pass.started).as_secs(),
            how.as_str(),
            pass.checked,
            pass.skipped,
            pass.mismatches,
            pass.unreadable
        ));
        self.totals.passes = self.totals.passes.saturating_add(1);
        self.totals.add(&pass);
        self.last = Some(pass);
        if how != ScrubEnd::Shutdown {
            self.schedule(now, log);
        }
    }
}

#[cfg(test)]
mod tests;
