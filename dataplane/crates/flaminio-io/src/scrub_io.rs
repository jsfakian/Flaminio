//! The scrub pass (docs/issues/46) at the daemon's edge: the thread that reads the medium for it,
//! and its status as the control socket prints it.
//!
//! No block data leaves the reader, only checksums, and an error's text goes to the node's log
//! and not to the socket: every string of the status is an id or a fixed word.

use std::fs::File;
use std::io;
use std::os::unix::fs::FileExt;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::sync::mpsc;
use std::thread;
use std::time::{Instant, SystemTime};

use flaminio_format::checksum::block_checksums;
use flaminio_format::consts::{BLOCK_SIZE, BLOCK_SIZE_U64};
use flaminio_node::engine::Input;
use flaminio_node::scrub::{
    MAX_FINDINGS, ScrubEnd, ScrubPass, ScrubRead, ScrubReader, ScrubStatus,
};
use flaminio_store::ScrubFindingKind;
use flaminio_uring::AlignedBuf;
use serde::Serialize;

use crate::node::Wake;

/// The largest read of a pass.
const MAX_READ: usize = 64 << 10;

/// The longest status: two full lists of findings, of the running pass and of the last, at 160
/// bytes for the longest finding, and the rest.
pub(crate) const STATUS_BYTES: usize = 2 * MAX_FINDINGS * 160 + 4096;

/// Hands a pass's reads to the thread `flaminio-scrub`, so that the engine never waits for one.
pub(crate) struct Reader {
    reads: mpsc::Sender<ScrubRead>,
    answers: Answers,
}

/// Brings the answers to the engine's thread.
#[derive(Clone)]
struct Answers {
    inputs: mpsc::Sender<Input>,
    wake: Wake,
}

impl Answers {
    fn send(&self, id: u64, result: io::Result<Vec<u32>>) {
        let _ = self.inputs.send(Input::ScrubDone { id, result });
        (self.wake)();
    }
}

impl Reader {
    /// Reads from `medium`, a descriptor that bypasses the page cache, until the reader is dropped.
    pub fn spawn(medium: File, inputs: mpsc::Sender<Input>, wake: Wake) -> io::Result<Self> {
        let mut buf = AlignedBuf::zeroed(MAX_READ);
        Self::start(move |read| checksums(&medium, &mut buf, read), inputs, wake)
    }

    fn start(
        mut read: impl FnMut(ScrubRead) -> io::Result<Vec<u32>> + Send + 'static,
        inputs: mpsc::Sender<Input>,
        wake: Wake,
    ) -> io::Result<Self> {
        let (reads, requests) = mpsc::channel::<ScrubRead>();
        let answers = Answers { inputs, wake };
        let thread_answers = answers.clone();
        thread::Builder::new()
            .name("flaminio-scrub".into())
            .spawn(move || {
                for request in requests {
                    // A read without an answer would hold the pass for good. In the daemon a
                    // panic ends the process before this returns (`install_abort_hook`).
                    let result = catch_unwind(AssertUnwindSafe(|| read(request)))
                        .unwrap_or_else(|_| Err(io::Error::other("the scrub reader panicked")));
                    thread_answers.send(request.id, result);
                }
            })?;
        Ok(Self { reads, answers })
    }
}

impl ScrubReader for Reader {
    fn submit(&self, read: ScrubRead) {
        if self.reads.send(read).is_err() {
            let gone = io::Error::other("the scrub reader is gone");
            self.answers.send(read.id, Err(gone));
        }
    }
}

/// The CRC-32C of each block of `read`. All of it is read, or it is an error: a short read must
/// not pass for damage.
fn checksums(medium: &File, buf: &mut AlignedBuf, read: ScrubRead) -> io::Result<Vec<u32>> {
    let whole = read.offset.is_multiple_of(BLOCK_SIZE_U64) && read.len.is_multiple_of(BLOCK_SIZE);
    if !whole || read.len == 0 || read.len > MAX_READ {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "not a read of 1 to 16 whole blocks",
        ));
    }
    let data = &mut buf[..read.len];
    medium.read_exact_at(data, read.offset)?;
    Ok(block_checksums(data))
}

/// The answer to `scrub status`. Times are in seconds since 1970, by the wall clock of the
/// moment of the answer: a pass itself knows only the process's `Instant`.
#[derive(Serialize)]
struct Status {
    disk: String,
    /// Another one means another process, whose passes count from 1 again.
    generation: String,
    /// `idle`, `running` or `unavailable`.
    state: &'static str,
    /// Why the scrub is unavailable.
    reason: Option<&'static str>,
    rate_mib: Option<u64>,
    /// When the next automatic pass starts.
    next_start: Option<u64>,
    running: Option<Pass>,
    last: Option<Pass>,
    since_start: Option<Totals>,
}

#[derive(Serialize)]
struct Pass {
    pass: u64,
    start: u64,
    end: Option<u64>,
    /// `complete`, `stopped` or `failed`.
    result: Option<&'static str>,
    /// `operator`, `shutdown` or `poisoned`.
    reason: Option<&'static str>,
    checked_blocks: u64,
    skipped_blocks: u64,
    estimated_remaining: u64,
    mismatches: u64,
    unreadable: u64,
    /// Findings counted above that are not in the list.
    omitted_findings: u64,
    findings: Vec<Finding>,
}

#[derive(Serialize)]
struct Finding {
    /// The store's id of the volume, as `copies` prints it.
    volume: String,
    chunk: u64,
    layer: usize,
    /// The 4 KiB block within the chunk.
    block: u64,
    kind: &'static str,
}

/// Since the node started, the running pass included; `passes` counts only those that ended.
#[derive(Serialize)]
struct Totals {
    passes: u64,
    checked_blocks: u64,
    mismatches: u64,
    unreadable: u64,
}

/// One line of JSON. `now` and `wall` are the same moment.
pub(crate) fn status_json(
    status: &ScrubStatus,
    generation: u64,
    now: Instant,
    wall: SystemTime,
) -> serde_json::Result<String> {
    let unix = |at: Instant| {
        let wall = if at > now {
            wall.checked_add(at - now)
        } else {
            wall.checked_sub(now - at)
        };
        wall.and_then(|t| t.duration_since(SystemTime::UNIX_EPOCH).ok())
            .map_or(0, |t| t.as_secs())
    };
    let pass = |p: &ScrubPass| {
        let (result, reason) = match p.ended.map(|(_, how)| how) {
            None => (None, None),
            Some(ScrubEnd::Complete) => (Some("complete"), None),
            Some(ScrubEnd::Operator) => (Some("stopped"), Some("operator")),
            Some(ScrubEnd::Shutdown) => (Some("stopped"), Some("shutdown")),
            Some(ScrubEnd::Poisoned) => (Some("failed"), Some("poisoned")),
        };
        Pass {
            pass: p.id,
            start: unix(p.started),
            end: p.ended.map(|(at, _)| unix(at)),
            result,
            reason,
            checked_blocks: p.checked,
            skipped_blocks: p.skipped,
            estimated_remaining: p.blocks_left,
            mismatches: p.mismatches,
            unreadable: p.unreadable,
            omitted_findings: p.omitted(),
            findings: p
                .findings
                .iter()
                .map(|f| Finding {
                    volume: f.key.volume.to_string(),
                    chunk: f.key.index,
                    layer: f.layer,
                    block: f.block,
                    kind: match f.kind {
                        ScrubFindingKind::Mismatch => "mismatch",
                        ScrubFindingKind::Unreadable => "unreadable",
                    },
                })
                .collect(),
        }
    };
    let scrub = status.scrub.as_ref();
    serde_json::to_string(&Status {
        disk: status.disk.to_string(),
        generation: format!("{generation:016x}"),
        state: match scrub {
            None => "unavailable",
            Some(s) if s.running.is_some() => "running",
            Some(_) => "idle",
        },
        // The one cause of a node without a reader.
        reason: scrub.is_none().then_some("buffered"),
        rate_mib: scrub.map(|s| s.rate >> 20),
        next_start: scrub.and_then(|s| s.next_start).map(unix),
        running: scrub.and_then(|s| s.running.as_ref()).map(pass),
        last: scrub.and_then(|s| s.last.as_ref()).map(pass),
        since_start: scrub.map(|s| Totals {
            passes: s.totals.passes,
            checked_blocks: s.totals.checked,
            mismatches: s.totals.mismatches,
            unreadable: s.totals.unreadable,
        }),
    })
}

#[cfg(test)]
pub(crate) mod tests;
