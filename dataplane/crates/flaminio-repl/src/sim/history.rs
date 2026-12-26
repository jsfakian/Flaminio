//! Checks the block histories that `flaminio-history` recorded on real devices
//! (docs/issues/49; the bytes are fixed in its contracts.md).
//!
//! A history that is malformed, incomplete or too hard to decide is undecided, never a pass. Within
//! a segment, operations are ordered by their node's clock; every answer of a segment precedes every
//! operation of the next, so no two nodes' clocks are compared.

use std::collections::{HashMap, HashSet};
use std::fs::{self, File};
use std::io::Read;
use std::os::unix::fs::MetadataExt;
use std::path::Path;

use super::check::{CKind, COp, MAX_OPS, Search, search_within};

const FRAME: usize = 136;
const BODY: usize = 128;
const MAX_PAYLOAD: usize = 4096;
const MAX_NODE: usize = 128;
const MAX_BLOCKS: usize = 16;
const MAX_SEGMENTS: usize = 1024;
const MAX_PATH: usize = 512;
const MAX_MANIFEST: u64 = 48 + (MAX_SEGMENTS * (8 + 2 + MAX_PATH + 8)) as u64;
/// All segment files of a run together.
const MAX_BYTES: u64 = 128 << 20;
/// States that the searches of a run may visit together. The largest run of the workload's bursts
/// takes at most 1,000,000, and 365,000 when measured; a hostile one ends in half a minute, in a debug
/// build.
const MAX_STATES: usize = 3_000_000;

type Nonce = [u8; 32];
/// Why a history is undecided.
type Refused = String;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Verdict {
    Pass,
    Violation {
        kind: Kind,
        block: u64,
        operations: Vec<Op>,
    },
    Undecided(String),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    LostWrite,
    StaleRead,
    ResurfacedWrite,
    ForeignContent,
}

/// One operation of a segment. Times are nanoseconds of its node's boot-time clock.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Op {
    segment: u64,
    id: u64,
    write: bool,
    block: u64,
    /// The value's id: written, or found by an answered read.
    value: u64,
    /// The read found no value of this run and block.
    foreign: bool,
    invoke: u64,
    /// The Invoke's place in the file.
    invoked: u64,
    issued: Option<u64>,
    answer: Option<Answer>,
    /// A Checkpoint names this read.
    checkpoint: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Answer {
    at: u64,
    /// The Return's place in the file.
    sequence: u64,
    /// 0, or an errno.
    result: u64,
}

impl Op {
    fn acknowledged(&self) -> Option<Answer> {
        self.answer.filter(|a| a.result == 0)
    }

    fn failed(&self) -> Option<Answer> {
        self.answer.filter(|a| a.result != 0)
    }

    /// As the spec has it: a write that failed may have taken effect.
    fn unanswered(&self) -> bool {
        self.answer.is_none() || self.write && self.failed().is_some()
    }

    /// Invoked after `answer` was recorded, by the file's order and by the clock.
    fn follows(&self, answer: Answer) -> bool {
        self.invoked > answer.sequence && self.invoke > answer.at
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct Segment {
    id: u64,
    node: String,
    boot: [u8; 16],
    blocks: Vec<u64>,
    /// In the order of their Invokes.
    ops: Vec<Op>,
    /// The clock just before and just after the target's SIGKILL.
    kill: Option<(u64, u64)>,
}

impl Segment {
    fn of(&self, block: u64) -> impl DoubleEndedIterator<Item = &Op> {
        self.ops.iter().filter(move |o| o.block == block)
    }

    /// Writes issued before the kill that the target did not acknowledge.
    fn in_flight_at_kill(&self) -> usize {
        let Some((before, after)) = self.kill else {
            return 0;
        };
        self.ops
            .iter()
            .filter(|o| o.write && o.issued.is_some_and(|at| at < before))
            .filter(|o| o.answer.is_none_or(|a| a.result != 0 && a.at > after))
            .count()
    }

    /// Operations that failed while the target was alive.
    fn live_target_errors(&self) -> impl Iterator<Item = &Op> {
        self.ops.iter().filter(|o| {
            o.failed()
                .is_some_and(|a| self.kill.is_none_or(|(_, after)| a.at < after))
        })
    }
}

/// The verdict on a run, and what each segment that could be read holds.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Report {
    pub verdict: Verdict,
    segments: Vec<Segment>,
}

impl Report {
    pub fn undecided(reason: impl Into<String>) -> Self {
        Self {
            verdict: Verdict::Undecided(reason.into()),
            segments: Vec::new(),
        }
    }

    pub fn exit_code(&self) -> u8 {
        match self.verdict {
            Verdict::Pass => 0,
            Verdict::Violation { .. } => 1,
            Verdict::Undecided(_) => 2,
        }
    }

    /// One line of printable ASCII.
    pub fn to_json(&self) -> String {
        let (verdict, reason, violation) = match &self.verdict {
            Verdict::Pass => ("pass", "null".into(), "null".into()),
            Verdict::Undecided(reason) => ("undecided", quoted(reason), "null".into()),
            Verdict::Violation {
                kind,
                block,
                operations,
            } => {
                let kind = match kind {
                    Kind::LostWrite => "lost_write",
                    Kind::StaleRead => "stale_read",
                    Kind::ResurfacedWrite => "resurfaced_write",
                    Kind::ForeignContent => "foreign_content",
                };
                let operations = list(operations.iter().map(op_json));
                let violation =
                    format!(r#"{{"kind":"{kind}","block":{block},"operations":{operations}}}"#);
                ("violation", "null".into(), violation)
            }
        };
        let segments = list(self.segments.iter().map(segment_json));
        format!(
            r#"{{"version":1,"verdict":"{verdict}","reason":{reason},"violation":{violation},"segments":{segments}}}"#
        )
    }
}

fn list(items: impl Iterator<Item = String>) -> String {
    format!("[{}]", items.collect::<Vec<_>>().join(","))
}

fn quoted(text: &str) -> String {
    let mut out = String::from('"');
    for c in text.chars() {
        match c {
            '"' | '\\' => out.extend(['\\', c]),
            ' '..='~' => out.push(c),
            _ => {
                for unit in c.encode_utf16(&mut [0; 2]) {
                    out.push_str(&format!("\\u{unit:04x}"));
                }
            }
        }
    }
    out.push('"');
    out
}

fn op_json(o: &Op) -> String {
    let kind = if o.write { "write" } else { "read" };
    let (at, result) = match o.answer {
        Some(a) => (a.at.to_string(), a.result.to_string()),
        None => ("null".into(), "null".into()),
    };
    format!(
        r#"{{"segment":{},"op_id":{},"kind":"{kind}","value_id":{},"invoke":{},"return":{at},"result":{result}}}"#,
        o.segment, o.id, o.value, o.invoke
    )
}

fn segment_json(s: &Segment) -> String {
    let mut boot = String::new();
    for (i, byte) in s.boot.iter().enumerate() {
        if [4, 6, 8, 10].contains(&i) {
            boot.push('-');
        }
        boot.push_str(&format!("{byte:02x}"));
    }
    format!(
        r#"{{"segment":{},"node":{},"boot_id":"{boot}","killed":{},"operations":{},"unanswered":{},"in_flight_at_kill":{},"live_target_errors":{}}}"#,
        s.id,
        quoted(&s.node),
        s.kill.is_some(),
        s.ops.len(),
        s.ops.iter().filter(|o| o.unanswered()).count(),
        s.in_flight_at_kill(),
        list(s.live_target_errors().map(op_json))
    )
}

/// Checks the run that the manifest at `path` seals. Its segments' paths are relative to it.
pub fn check_run(path: &Path) -> Report {
    let manifest = match fs::metadata(path) {
        Ok(m) if m.is_file() => File::open(path).and_then(|f| read_most(f, MAX_MANIFEST)),
        Ok(_) => return Report::undecided("the manifest is not a regular file"),
        Err(e) => Err(e),
    };
    let manifest = match manifest {
        Ok(bytes) => bytes,
        Err(e) => return Report::undecided(format!("cannot read the manifest: {}", e.kind())),
    };
    let dir = path.parent().unwrap_or(Path::new(""));
    check_files(&manifest, |file, length| read_segment(dir, file, length))
}

/// At most one byte more than `length`, which tells a file that is longer.
fn read_most(file: File, length: u64) -> std::io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    file.take(length + 1).read_to_end(&mut bytes)?;
    Ok(bytes)
}

/// Reads a regular file under `dir`, through no link.
fn read_segment(dir: &Path, file: &str, length: u64) -> Result<Vec<u8>, Refused> {
    let io = |e: std::io::Error| format!("cannot be read: {}", e.kind());
    let parts: Vec<&str> = file.split('/').collect();
    let mut path = dir.to_path_buf();
    let mut found = None;
    for (i, part) in parts.iter().enumerate() {
        path.push(part);
        let meta = fs::symlink_metadata(&path).map_err(io)?;
        let last = i + 1 == parts.len();
        if !(if last { meta.is_file() } else { meta.is_dir() }) {
            return Err("is not a regular file under the run's directory".into());
        }
        found = Some((meta.dev(), meta.ino()));
    }
    let open = File::open(&path).map_err(io)?;
    let meta = open.metadata().map_err(io)?;
    if found != Some((meta.dev(), meta.ino())) {
        return Err("changed while it was opened".into());
    }
    read_most(open, length).map_err(io)
}

/// Checks the run that `manifest` seals. `read` gives a segment's file by its path, of which it may
/// leave out what is past the sealed length and one byte.
fn check_files(
    manifest: &[u8],
    mut read: impl FnMut(&str, u64) -> Result<Vec<u8>, Refused>,
) -> Report {
    let mut segments = Vec::new();
    let mut decide = || {
        let (nonce, files) = parse_manifest(manifest)?;
        for (id, (path, length)) in (1..).zip(files) {
            let named = |why: Refused| format!("segment {id}: {why}");
            let bytes = read(&path, length).map_err(named)?;
            if bytes.len() as u64 != length {
                return Err(named("its length is not the sealed one".into()));
            }
            segments.push(parse_segment(&bytes, &nonce, id).map_err(named)?);
        }
        check_complete(&segments)?;
        Ok(check_blocks(&segments, MAX_STATES))
    };
    let verdict = decide().unwrap_or_else(Verdict::Undecided);
    Report { verdict, segments }
}

/// Reads fields one after the other.
struct Fields<'a>(&'a [u8]);

impl<'a> Fields<'a> {
    fn take(&mut self, n: usize) -> Result<&'a [u8], Refused> {
        let (head, rest) = self.0.split_at_checked(n).ok_or("ends too early")?;
        self.0 = rest;
        Ok(head)
    }

    fn array<const N: usize>(&mut self) -> Result<[u8; N], Refused> {
        let mut out = [0; N];
        out.copy_from_slice(self.take(N)?);
        Ok(out)
    }

    /// A little-endian integer of `n` bytes, at most 8.
    fn int(&mut self, n: usize) -> Result<u64, Refused> {
        let bytes = self.take(n)?.iter().rev();
        Ok(bytes.fold(0, |v, &b| v << 8 | u64::from(b)))
    }

    fn text(&mut self, n: usize) -> Result<String, Refused> {
        let bytes = self.take(n)?.to_vec();
        String::from_utf8(bytes).map_err(|_| "holds a name that is not UTF-8".into())
    }

    fn end(&self) -> Result<(), Refused> {
        ensure(self.0.is_empty(), "has bytes too many")
    }
}

fn ensure(holds: bool, why: &str) -> Result<(), Refused> {
    if holds { Ok(()) } else { Err(why.into()) }
}

/// What precedes the CRC32C in the last 4 bytes.
fn checked(bytes: &[u8]) -> Result<&[u8], Refused> {
    let (body, crc) = bytes.split_last_chunk::<4>().ok_or("ends too early")?;
    ensure(
        crc32c(body) == u32::from_le_bytes(*crc),
        "has a wrong checksum",
    )?;
    Ok(body)
}

const CRC_TABLE: [u32; 256] = {
    let mut table = [0; 256];
    let mut i = 0;
    while i < 256 {
        let mut crc = i as u32;
        let mut bit = 0;
        while bit < 8 {
            crc = crc >> 1 ^ if crc & 1 == 1 { 0x82F6_3B78 } else { 0 };
            bit += 1;
        }
        table[i] = crc;
        i += 1;
    }
    table
};

fn crc32c(bytes: &[u8]) -> u32 {
    !bytes.iter().fold(!0, |crc, &b| {
        crc >> 8 ^ CRC_TABLE[((crc ^ u32::from(b)) & 0xFF) as usize]
    })
}

/// The run's nonce, and each segment's path and length.
fn parse_manifest(bytes: &[u8]) -> Result<(Nonce, Vec<(String, u64)>), Refused> {
    let named = |why| format!("the manifest {why}");
    ensure(bytes.len() as u64 <= MAX_MANIFEST, "is too long").map_err(named)?;
    let mut f = Fields(checked(bytes).map_err(named)?);
    let mut parse = || {
        ensure(f.take(8)? == b"FLRUN001", "is of another version")?;
        let nonce = f.array()?;
        let count = f.int(4)?;
        ensure(
            (1..=MAX_SEGMENTS as u64).contains(&count),
            "has no segment, or too many",
        )?;
        let mut files: Vec<(String, u64)> = Vec::new();
        let mut paths = HashSet::new();
        let mut total = 0u64;
        for id in 1..=count {
            ensure(f.int(8)? == id, "misses a segment")?;
            let size = f.int(2)? as usize;
            ensure(size <= MAX_PATH, "has a path that is too long")?;
            let path = f.text(size)?;
            ensure(safe(&path), "has an unsafe path")?;
            ensure(paths.insert(path.clone()), "names a file twice")?;
            let length = f.int(8)?;
            total = total.saturating_add(length);
            ensure(total <= MAX_BYTES, "seals more than 128 MiB")?;
            files.push((path, length));
        }
        f.end()?;
        Ok((nonce, files))
    };
    parse().map_err(named)
}

fn safe(path: &str) -> bool {
    path.split('/')
        .all(|part| !["", ".", ".."].contains(&part) && !part.contains(char::is_control))
}

fn parse_segment(bytes: &[u8], nonce: &Nonce, id: u64) -> Result<Segment, Refused> {
    let mut start = Fields(bytes);
    ensure(start.take(8)? == b"FLHST001", "is of another version")?;
    let size = start.int(4)? as usize;
    ensure(size <= MAX_PAYLOAD, "has a header that is too long")?;
    let (header, frames) = bytes
        .split_at_checked(8 + 4 + size + 4)
        .ok_or("ends too early")?;
    let mut f = Fields(&checked(header)?[12..]);
    ensure(f.array()? == *nonce, "is of another run")?;
    ensure(f.int(8)? == id, "is another segment")?;
    let boot = f.array()?;
    let size = f.int(2)? as usize;
    ensure(size <= MAX_NODE, "has a node name that is too long")?;
    let node = f.text(size)?;
    let count = f.int(2)? as usize;
    ensure(
        (1..=MAX_BLOCKS).contains(&count),
        "has no block, or too many",
    )?;
    let mut blocks = Vec::new();
    for _ in 0..count {
        let block = f.int(8)?;
        let in_range = block < i64::MAX as u64 / 4096;
        ensure(in_range, "has a block out of range")?;
        ensure(!blocks.contains(&block), "has a block twice")?;
        blocks.push(block);
    }
    f.end()?;

    let mut segment = Segment {
        id,
        node,
        boot,
        blocks,
        ops: Vec::new(),
        kill: None,
    };
    let mut records = Records {
        nonce,
        segment: &mut segment,
        index: HashMap::new(),
        values: HashSet::new(),
        open: HashMap::new(),
        latest: 0,
        ended: false,
    };
    for (sequence, frame) in (1..).zip(frames.chunks(FRAME)) {
        records
            .add(sequence, frame)
            .map_err(|why| format!("record {sequence} {why}"))?;
    }
    ensure(records.ended, "has no End")?;
    Ok(segment)
}

/// A segment's records so far.
struct Records<'a> {
    nonce: &'a Nonce,
    segment: &'a mut Segment,
    /// Each operation's place in the segment, by its id.
    index: HashMap<u64, usize>,
    /// The ids of the values written.
    values: HashSet<u64>,
    /// The operations of each block without an answer.
    open: HashMap<u64, usize>,
    /// The latest time of any record.
    latest: u64,
    ended: bool,
}

/// What a record says of a value, all zero when it says nothing.
#[derive(PartialEq, Eq)]
struct Seen {
    id: u64,
    nonce: Nonce,
    block: u64,
}

const NOTHING: Seen = Seen {
    id: 0,
    nonce: [0; 32],
    block: 0,
};

impl Records<'_> {
    fn add(&mut self, sequence: u64, frame: &[u8]) -> Result<(), Refused> {
        ensure(!self.ended, "follows the End")?;
        ensure(frame.len() == FRAME, "is torn")?;
        let mut f = Fields(checked(frame)?);
        ensure(f.int(4)? == BODY as u64, "has a wrong length")?;
        let record = f.int(1)?;
        let kind = f.int(1)?;
        let flags = f.int(2)?;
        let result = f.int(4)?;
        ensure(f.int(8)? == sequence, "is out of sequence")?;
        let id = f.int(8)?;
        let block = f.int(8)?;
        let at = f.int(8)?;
        let mut seen = Seen {
            id: f.int(8)?,
            nonce: f.array()?,
            block: 0,
        };
        seen.block = f.int(8)?;
        let digest: [u8; 32] = f.array()?;
        ensure(f.int(8)? == 0, "has a reserved field set")?;

        let foreign = flags == 1;
        let failed = record == 2 && result != 0;
        ensure(
            result == 0 || record == 2 && result <= i32::MAX as u64,
            "has a wrong result",
        )?;
        ensure(
            flags == 0 || foreign && record == 2 && kind == 1 && !failed,
            "has a wrong flag",
        )?;
        ensure(foreign || digest == [0; 32], "has a digest")?;

        if record == 4 {
            ensure(
                kind == 0 && id == 0 && block == u64::MAX && seen.nonce == [0; 32],
                "is a wrong End",
            )?;
            ensure(at >= self.latest, "is an End before another record")?;
            let (before, after) = (seen.id, seen.block);
            if (before, after) != (0, 0) {
                ensure(
                    before != 0 && before <= after && after <= at,
                    "has wrong times of the kill",
                )?;
                self.segment.kill = Some((before, after));
            }
            self.ended = true;
            return Ok(());
        }
        self.latest = self.latest.max(at);

        ensure(kind == 1 || kind == 2, "has a wrong kind")?;
        let write = kind == 2;
        ensure(self.names_segment(id), "has an id of another segment")?;
        if record == 1 {
            ensure(self.segment.blocks.contains(&block), "has a wrong block")?;
            if write {
                ensure(
                    self.names_segment(seen.id),
                    "has a value of another segment",
                )?;
                ensure(
                    seen.nonce == *self.nonce && seen.block == block,
                    "writes a value of another run or block",
                )?;
                ensure(self.values.insert(seen.id), "writes a value again")?;
            } else {
                ensure(seen == NOTHING, "has a value")?;
            }
            let place = self.segment.ops.len();
            ensure(
                self.index.insert(id, place).is_none(),
                "invokes an operation again",
            )?;
            *self.open.entry(block).or_default() += 1;
            self.segment.ops.push(Op {
                segment: self.segment.id,
                id,
                write,
                block,
                value: seen.id,
                foreign: false,
                invoke: at,
                invoked: sequence,
                issued: None,
                answer: None,
                checkpoint: false,
            });
            return Ok(());
        }

        let place = *self.index.get(&id).ok_or("has no Invoke")?;
        let op = &mut self.segment.ops[place];
        ensure(
            op.write == write && op.block == block,
            "has another kind or block than its Invoke",
        )?;
        match record {
            2 => {
                let issued = op
                    .issued
                    .ok_or("answers an operation that was not issued")?;
                ensure(op.answer.is_none(), "answers an operation again")?;
                ensure(at >= issued, "is earlier than its Issued")?;
                if write {
                    let own = seen.id == op.value && seen.nonce == *self.nonce;
                    ensure(
                        own && seen.block == block,
                        "has another value than its Invoke",
                    )?;
                } else {
                    ensure(!(failed || foreign) || seen == NOTHING, "has a value")?;
                    ensure(failed || foreign || seen.id != 0, "has no value")?;
                    op.value = seen.id;
                    op.foreign =
                        !failed && (foreign || seen.nonce != *self.nonce || seen.block != block);
                }
                // Its Invoke counted it.
                self.open.entry(block).and_modify(|n| *n -= 1);
                op.answer = Some(Answer {
                    at,
                    sequence,
                    result,
                });
            }
            3 => {
                ensure(seen == NOTHING, "has a value")?;
                ensure(
                    !write && op.acknowledged().is_some(),
                    "is a Checkpoint of no answered read",
                )?;
                ensure(
                    self.open.get(&block) == Some(&0),
                    "is a Checkpoint among open operations",
                )?;
                ensure(!op.checkpoint, "is a second Checkpoint of a read")?;
                op.checkpoint = true;
            }
            5 => {
                ensure(seen == NOTHING, "has a value")?;
                ensure(op.issued.is_none(), "issues an operation again")?;
                ensure(at >= op.invoke, "is earlier than its Invoke")?;
                op.issued = Some(at);
            }
            _ => return Err("is of an unknown type".into()),
        }
        Ok(())
    }

    fn names_segment(&self, id: u64) -> bool {
        id >> 32 == self.segment.id && id as u32 != 0
    }
}

/// Refuses a run that lacks what the check rests on: the operations that must begin and end each
/// segment.
fn check_complete(segments: &[Segment]) -> Result<(), Refused> {
    let (Some(first), Some(last)) = (segments.first(), segments.last()) else {
        return Err("the run has no segment".into());
    };
    for s in segments {
        let id = s.id;
        ensure(
            s.blocks == first.blocks,
            &format!("segment {id} has other blocks than segment 1"),
        )?;
        ensure(
            id == last.id || s.ops.iter().any(|o| o.write && o.acknowledged().is_some()),
            &format!("segment {id} acknowledged no write"),
        )?;
        for &block in &s.blocks {
            let opening = s.of(block).next();
            let opens = opening.is_some_and(|open| {
                let is_first = id == first.id;
                open.write == is_first
                    && open.acknowledged().is_some_and(|answer| {
                        s.of(block)
                            .skip(1)
                            .filter(|o| is_first || o.write)
                            .all(|o| o.follows(answer))
                    })
            });
            let what = if id == first.id { "write" } else { "read" };
            ensure(
                opens,
                &format!("segment {id} does not begin with an answered {what} of block {block}"),
            )?;
        }
    }
    for &block in &last.blocks {
        let read = last.of(block).next_back();
        let ends = read.is_some_and(|read| {
            !read.write
                && read.acknowledged().is_some()
                && last
                    .of(block)
                    .filter(|o| o.write)
                    .all(|o| o.answer.is_some_and(|a| read.follows(a)))
        });
        ensure(
            ends,
            &format!(
                "the run does not end with an answered read of block {block} after its writes"
            ),
        )?;
    }
    Ok(())
}

/// A moment of the run: a segment, and a time on its node's clock.
type At = (u64, u64);
const NEVER: At = (u64::MAX, u64::MAX);

/// A write, or a read that says something, among those of its block.
struct Event<'a> {
    op: &'a Op,
    invoke: At,
    /// The latest moment at which it took effect: its answer. For an unanswered write, which may also
    /// have no effect, the first answer of a later segment on its block.
    latest: At,
}

/// Visits at most `states` states. After the last one, a violation shows only as foreign content.
fn check_blocks(segments: &[Segment], mut states: usize) -> Verdict {
    let mut undecided = None;
    for &block in segments.first().map_or(&[][..], |s| &s.blocks) {
        match check_block(segments, block, &mut states) {
            Verdict::Pass => {}
            Verdict::Undecided(why) => {
                undecided.get_or_insert(why);
            }
            violation => return violation,
        }
    }
    undecided.map_or(Verdict::Pass, Verdict::Undecided)
}

/// One block's operations, by their invocation.
fn events(segments: &[Segment], block: u64) -> Vec<Event<'_>> {
    let mut events = Vec::new();
    // From the last segment on, so that each knows the first answer after it.
    let mut deadline = NEVER;
    for s in segments.iter().rev() {
        let answered = |o: &Op| o.acknowledged().map(|a| (s.id, a.at));
        events.extend(s.of(block).filter_map(|op| {
            let latest = answered(op).or(op.write.then_some(deadline))?;
            let invoke = (s.id, op.invoke);
            Some(Event { op, invoke, latest })
        }));
        deadline = s.of(block).filter_map(answered).min().unwrap_or(deadline);
    }
    events.sort_by_key(|e| (e.invoke, e.latest, e.op.id));
    events
}

/// Takes the states that it visits from `states`.
fn check_block(segments: &[Segment], block: u64, states: &mut usize) -> Verdict {
    let events = events(segments, block);
    let violation = |kind, mut places: Vec<usize>| {
        places.sort_unstable();
        places.dedup();
        Verdict::Violation {
            kind,
            block,
            operations: places.iter().map(|&i| events[i].op.clone()).collect(),
        }
    };
    let writes: HashMap<u64, usize> = (0..events.len())
        .filter(|&i| events[i].op.write)
        .map(|i| (events[i].op.value, i))
        .collect();
    for (i, read) in events.iter().enumerate().filter(|(_, e)| !e.op.write) {
        let write = writes.get(&read.op.value).filter(|_| !read.op.foreign);
        match write {
            Some(&w) if events[w].invoke <= read.latest => {}
            _ => {
                let places = write.copied().into_iter().chain([i]).collect();
                return violation(Kind::ForeignContent, places);
            }
        }
    }

    // A checkpoint's read is a cut when every operation before it had its last chance to take effect
    // before the read began, and every other began after its answer. Any order of the block then has
    // the read between the two parts, so each part can be searched alone, the second from the value
    // read.
    let mut undecided = None;
    let mut start = 0;
    let mut initial = 0;
    let mut latest = (0, 0);
    for (i, e) in events.iter().enumerate() {
        let quiet = latest < e.invoke && events.get(i + 1).is_none_or(|n| e.latest < n.invoke);
        latest = latest.max(e.latest);
        if !(e.op.checkpoint && quiet) && i + 1 < events.len() {
            continue;
        }
        let slice = &events[start..=i];
        match search_within(&ranked(slice), initial, states) {
            Search::Linearizable => {}
            Search::Violation { unplaced } => {
                let unplaced = unplaced.iter().map(|u| start + u).collect();
                let (kind, places) = classify(&events, start..=i, &writes, unplaced);
                return violation(kind, places);
            }
            Search::Undecided => {
                undecided.get_or_insert_with(|| {
                    let count = slice.len();
                    if count > MAX_OPS {
                        format!("block {block}: {count} operations between two quiet checkpoints")
                    } else {
                        format!("block {block}: the run takes too long to search")
                    }
                });
            }
        }
        start = i + 1;
        initial = e.op.value;
    }
    undecided.map_or(Verdict::Pass, Verdict::Undecided)
}

/// The events with their moments as ranks, which keep only their order.
fn ranked(slice: &[Event]) -> Vec<COp> {
    let mut moments: Vec<At> = slice.iter().flat_map(|e| [e.invoke, e.latest]).collect();
    moments.sort_unstable();
    moments.dedup();
    let rank = |at| moments.partition_point(|&m| m < at) as u64;
    slice
        .iter()
        .map(|e| COp {
            invoke: rank(e.invoke),
            ret: rank(e.latest),
            kind: if e.op.write {
                CKind::Write(e.op.value)
            } else {
                CKind::Read(e.op.value)
            },
            optional: e.op.write && e.op.unanswered(),
        })
        .collect()
}

/// Names a violation in `slice` (the design's "Kinds"), with the operations that show it: the first
/// read of an old value after a write known to be newer was acknowledged or read. Only what was
/// answered before that read says which is newer: a later wrong read would say it of any two.
fn classify(
    events: &[Event],
    slice: std::ops::RangeInclusive<usize>,
    writes: &HashMap<u64, usize>,
    unplaced: Vec<usize>,
) -> (Kind, Vec<usize>) {
    let mut reads: HashMap<u64, Vec<usize>> = HashMap::new();
    for (i, e) in events.iter().enumerate().filter(|(_, e)| !e.op.write) {
        reads.entry(e.op.value).or_default().push(i);
    }
    let reads = |write: usize| reads.get(&events[write].op.value).into_iter().flatten();
    let mut all: Vec<usize> = writes.values().copied().collect();
    all.sort_unstable();

    for read in slice.filter(|&i| !events[i].op.write) {
        let Some(&old) = writes.get(&events[read].op.value) else {
            continue;
        };
        let old_read = reads(old).copied().min_by_key(|&i| events[i].latest);
        let before = |i: usize| events[i].latest < events[read].invoke;
        let by_time = |new: usize| events[old].latest < events[new].invoke;
        // A read of the new value, after one of the old value.
        let by_reads = |new: usize| {
            let first = old_read?;
            reads(new)
                .find(|&&i| before(i) && events[first].latest < events[i].invoke)
                .map(|&i| [first, i])
        };
        let acknowledged = |new: usize| !events[new].op.unanswered() && before(new);
        let read_before = |new: usize| reads(new).copied().find(|&i| before(i));
        let again = |new: usize| reads(new).any(|&i| events[read].latest < events[i].invoke);
        // The operations that show it, if `new` is newer.
        let shown = |new: usize| {
            let mut places = vec![old, new, read];
            if !by_time(new) {
                places.extend(by_reads(new)?);
            }
            if !acknowledged(new) {
                places.push(read_before(new)?);
            }
            Some(places)
        };
        let newer: Vec<usize> = all
            .iter()
            .copied()
            .filter(|&new| new != old && shown(new).is_some())
            .collect();
        let Some(&any) = newer.first() else { continue };
        let find = |test: &dyn Fn(usize) -> bool| newer.iter().copied().find(|&new| test(new));
        let (kind, new) = if events[old].op.unanswered() {
            (Kind::ResurfacedWrite, any)
        } else if let Some(new) = find(&again) {
            (Kind::StaleRead, new)
        } else if let Some(new) = find(&acknowledged) {
            (Kind::LostWrite, new)
        } else {
            (Kind::StaleRead, any)
        };
        return (kind, shown(new).unwrap_or(unplaced));
    }
    (Kind::StaleRead, unplaced)
}

#[cfg(test)]
mod tests {
    use super::super::check;
    use super::*;

    const RUN: Nonce = [0xA5; 32];
    const EIO: i32 = 5;

    /// A record's fields, as contracts.md has them.
    #[derive(Debug, Clone, Default)]
    struct Frame {
        record: u8,
        kind: u8,
        flags: u16,
        result: i32,
        sequence: u64,
        id: u64,
        block: u64,
        at: u64,
        value: u64,
        nonce: Nonce,
        value_block: u64,
        digest: [u8; 32],
        reserved: u64,
    }

    fn sealed(mut bytes: Vec<u8>) -> Vec<u8> {
        let crc = crc32c(&bytes);
        bytes.extend(crc.to_le_bytes());
        bytes
    }

    impl Frame {
        fn encode(&self) -> Vec<u8> {
            let mut b = 128u32.to_le_bytes().to_vec();
            b.extend([self.record, self.kind]);
            b.extend(self.flags.to_le_bytes());
            b.extend(self.result.to_le_bytes());
            for n in [self.sequence, self.id, self.block, self.at, self.value] {
                b.extend(n.to_le_bytes());
            }
            b.extend(self.nonce);
            b.extend(self.value_block.to_le_bytes());
            b.extend(self.digest);
            b.extend(self.reserved.to_le_bytes());
            sealed(b)
        }
    }

    /// Writes one segment's file. A write's value has its operation's id.
    #[derive(Clone)]
    struct Client {
        id: u64,
        nonce: Nonce,
        boot: [u8; 16],
        node: Vec<u8>,
        blocks: Vec<u64>,
        frames: Vec<Frame>,
        ops: u64,
        now: u64,
    }

    impl Client {
        fn new(id: u64, blocks: &[u64]) -> Self {
            Client {
                id,
                nonce: RUN,
                boot: std::array::from_fn(|i| i as u8),
                node: b"fl-a".to_vec(),
                blocks: blocks.to_vec(),
                frames: Vec::new(),
                ops: 0,
                // A later segment's clock is behind: nothing may compare the two.
                now: 1_000_000 / id,
            }
        }

        fn push(&mut self, record: u8, write: bool, id: u64, block: u64, at: u64) -> &mut Frame {
            self.now = self.now.max(at);
            self.frames.push(Frame {
                record,
                kind: 1 + u8::from(write),
                sequence: self.frames.len() as u64 + 1,
                id,
                block,
                at,
                ..Frame::default()
            });
            self.frames.last_mut().unwrap()
        }

        fn invoke(&mut self, write: bool, block: u64, at: u64) -> u64 {
            self.ops += 1;
            let (id, nonce) = (self.id << 32 | self.ops, self.nonce);
            let f = self.push(1, write, id, block, at);
            if write {
                (f.value, f.nonce, f.value_block) = (id, nonce, block);
            }
            id
        }

        fn of(&self, id: u64) -> (bool, u64) {
            let f = self.frames.iter().rfind(|f| f.id == id).unwrap();
            (f.kind == 2, f.block)
        }

        fn issue(&mut self, id: u64, at: u64) {
            let (write, block) = self.of(id);
            self.push(5, write, id, block, at);
        }

        /// `value` is what a read found.
        fn answer(&mut self, id: u64, at: u64, result: i32, value: u64) {
            let (write, block) = self.of(id);
            let nonce = self.nonce;
            let f = self.push(2, write, id, block, at);
            f.result = result;
            if write {
                (f.value, f.nonce, f.value_block) = (id, nonce, block);
            } else if result == 0 {
                (f.value, f.nonce, f.value_block) = (value, nonce, block);
            }
        }

        fn start(&mut self, write: bool, block: u64) -> u64 {
            let id = self.invoke(write, block, self.now + 1);
            self.issue(id, self.now + 1);
            id
        }

        fn write(&mut self, block: u64) -> u64 {
            let id = self.start(true, block);
            self.answer(id, self.now + 1, 0, 0);
            id
        }

        fn read(&mut self, block: u64, value: u64) -> u64 {
            let id = self.start(false, block);
            self.answer(id, self.now + 1, 0, value);
            id
        }

        fn mark(&mut self, read: u64) {
            let (_, block) = self.of(read);
            self.push(3, false, read, block, self.now + 1);
        }

        fn checkpoint(&mut self, block: u64, value: u64) -> u64 {
            let id = self.read(block, value);
            self.mark(id);
            id
        }

        fn end(&mut self, kill: (u64, u64)) {
            let at = self.now.max(kill.1) + 1;
            let f = self.push(4, false, 0, u64::MAX, at);
            (f.kind, f.value, f.value_block) = (0, kill.0, kill.1);
        }

        fn header(&self) -> Vec<u8> {
            let mut p = self.nonce.to_vec();
            p.extend(self.id.to_le_bytes());
            p.extend(self.boot);
            p.extend((self.node.len() as u16).to_le_bytes());
            p.extend(&self.node);
            p.extend((self.blocks.len() as u16).to_le_bytes());
            p.extend(self.blocks.iter().flat_map(|b| b.to_le_bytes()));
            let mut b = b"FLHST001".to_vec();
            b.extend((p.len() as u32).to_le_bytes());
            b.extend(p);
            sealed(b)
        }

        fn file(&self) -> Vec<u8> {
            let mut b = self.header();
            b.extend(self.frames.iter().flat_map(Frame::encode));
            b
        }

        fn renumber(&mut self) {
            for (n, f) in (1..).zip(&mut self.frames) {
                f.sequence = n;
            }
        }
    }

    fn manifest(nonce: Nonce, files: &[(u64, &str, u64)]) -> Vec<u8> {
        let mut b = b"FLRUN001".to_vec();
        b.extend(nonce);
        b.extend((files.len() as u32).to_le_bytes());
        for (id, path, length) in files {
            b.extend(id.to_le_bytes());
            b.extend((path.len() as u16).to_le_bytes());
            b.extend(path.bytes());
            b.extend(length.to_le_bytes());
        }
        sealed(b)
    }

    fn seal(files: &[Vec<u8>]) -> Vec<u8> {
        let names: Vec<String> = (1..=files.len()).map(|n| format!("segment-{n}")).collect();
        let list: Vec<_> = (1..)
            .zip(&names)
            .zip(files)
            .map(|((id, name), f)| (id, name.as_str(), f.len() as u64))
            .collect();
        manifest(RUN, &list)
    }

    fn check_sealed(manifest: &[u8], files: &[Vec<u8>]) -> Report {
        let mut files = files.iter();
        check_files(manifest, |_, _| {
            files.next().cloned().ok_or("is not there".into())
        })
    }

    fn check(run: &[Client]) -> Report {
        let files: Vec<_> = run.iter().map(Client::file).collect();
        check_sealed(&seal(&files), &files)
    }

    #[track_caller]
    fn undecided(report: &Report, why: &str) {
        match &report.verdict {
            Verdict::Undecided(reason) if reason.contains(why) => {}
            other => panic!("not refused with {why:?}: {other:?}"),
        }
        assert_eq!(report.exit_code(), 2);
    }

    #[track_caller]
    fn refused(run: &[Client], why: &str) {
        undecided(&check(run), why);
    }

    /// The kind, and the ids of the operations shown.
    #[track_caller]
    fn violates(run: &[Client], kind: Kind, ids: &[u64]) {
        let report = check(run);
        let Verdict::Violation {
            kind: got,
            block: 7,
            operations,
        } = &report.verdict
        else {
            panic!("{:?}", report.verdict)
        };
        let shown: Vec<u64> = operations.iter().map(|o| o.id).collect();
        assert_eq!((*got, &shown[..]), (kind, ids));
        assert_eq!(report.exit_code(), 1);
    }

    #[track_caller]
    fn passes(run: &[Client]) {
        let report = check(run);
        assert_eq!(report.verdict, Verdict::Pass);
        assert_eq!(report.exit_code(), 0);
    }

    /// Two segments of block 7. The first is killed with one write in flight, which took effect.
    /// Its records: 1-3 and 4-6 are answered writes, 7-9 a read, 10 its Checkpoint, 11-12 the open
    /// write, 13 the End.
    fn short_run() -> Vec<Client> {
        let mut a = Client::new(1, &[7]);
        a.write(7);
        let v = a.write(7);
        a.checkpoint(7, v);
        let open = a.start(true, 7);
        let kill = a.now + 1;
        a.end((kill, kill + 1));
        let mut b = Client::new(2, &[7]);
        b.read(7, open);
        let v = b.write(7);
        b.checkpoint(7, v);
        b.end((0, 0));
        vec![a, b]
    }

    #[test]
    fn crc32c_has_the_vectors_of_rfc_3720() {
        assert_eq!(crc32c(&[0; 32]), 0x8A91_36AA);
        assert_eq!(crc32c(&[0xFF; 32]), 0x62A8_AB43);
        assert_eq!(crc32c(&(0..32).collect::<Vec<u8>>()), 0x46DD_794E);
        assert_eq!(crc32c(&(0..32).rev().collect::<Vec<u8>>()), 0x113F_DB5C);
        assert_eq!(crc32c(b"123456789"), 0xE306_9283);
    }

    const GOLDEN_HEADER: &str = "464c48535430303150000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0100000000000000a0a1a2a3a4a5a6a7a8a9aaabacadaeaf0400666c2d61020000000000000000000000200000000000142aaeea";
    const GOLDEN_MANIFEST: &str = "464c52554e303031000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f01000000010000000000000009007365676d656e742d3168090000000000005a6a55bd";
    const GOLDEN_FRAMES: [&str; 17] = [
        // Invoke write
        "800000000102000000000000010000000000000001000000010000000000200000000000e9030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0000200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001206068c",
        // Issued write
        "800000000502000000000000020000000000000001000000010000000000200000000000ea03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000a92a578",
        // Return write
        "800000000202000000000000030000000000000001000000010000000000200000000000eb030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000ef7c15a0",
        // Invoke read
        "800000000101000000000000040000000000000002000000010000000000200000000000ec0300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000c76f2b97",
        // Issued read
        "800000000501000000000000050000000000000002000000010000000000200000000000ed03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004b0c28fd",
        // Return read
        "800000000201000000000000060000000000000002000000010000000000200000000000ee030000000000000100000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000b5cb3cb3",
        // Checkpoint
        "800000000301000000000000070000000000000002000000010000000000200000000000ef03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000006df40e1b",
        // Invoke read 3
        "800000000101000000000000080000000000000003000000010000000000000000000000f003000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000003872e1f3",
        // Issued read 3
        "800000000501000000000000090000000000000003000000010000000000000000000000f10300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000b411e299",
        // Return read, foreign
        "8000000002010100000000000a0000000000000003000000010000000000000000000000f203000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000ad7facb2586fc6e966c004d7d1d16b024f5805ff7cb47c7a85dabd8b48892ca700000000000000005c246d0f",
        // Invoke read 4
        "8000000001010000000000000b0000000000000004000000010000000000000000000000f303000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004620ee78",
        // Issued read 4
        "8000000005010000000000000c0000000000000004000000010000000000000000000000f40300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000164eedac",
        // Return read, error
        "8000000002010000050000000d0000000000000004000000010000000000000000000000f503000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004e49fedd",
        // Invoke write 5
        "8000000001020000000000000e0000000000000005000000010000000000200000000000f6030000000000000200000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000bcd59679",
        // Issued write 5
        "8000000005020000000000000f0000000000000005000000010000000000200000000000f703000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004a3aaf12",
        // Return write, error
        "800000000202000005000000100000000000000005000000010000000000200000000000f8030000000000000200000001000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f0000200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001afc785e",
        // End, killed
        "80000000040000000000000011000000000000000000000000000000fffffffffffffffffb03000000000000f9030000000000000000000000000000000000000000000000000000000000000000000000000000fa03000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000005a60b162",
    ];

    fn unhex(s: &str) -> Vec<u8> {
        let digits = s.as_bytes().chunks(2);
        digits
            .map(|d| u8::from_str_radix(std::str::from_utf8(d).unwrap(), 16).unwrap())
            .collect()
    }

    /// The bytes of `pkg/blockhistory`'s tests, which an encoder of neither language made.
    #[test]
    fn the_golden_segment_has_the_fields_that_go_reads() {
        let nonce: Nonce = std::array::from_fn(|i| i as u8);
        let far = 2_097_152;
        let digest: [u8; 32] =
            unhex("ad7facb2586fc6e966c004d7d1d16b024f5805ff7cb47c7a85dabd8b48892ca7")
                .try_into()
                .unwrap();
        let mut c = Client::new(1, &[0, far]);
        c.nonce = nonce;
        c.boot = std::array::from_fn(|i| 0xA0 + i as u8);
        c.now = 1000;
        let first = c.write(far);
        c.checkpoint(far, first);
        let read = c.start(false, 0);
        c.answer(read, 1010, 0, 0);
        let f = c.frames.last_mut().unwrap();
        (f.flags, f.nonce, f.digest) = (1, [0; 32], digest);
        let read = c.start(false, 0);
        c.answer(read, 1013, EIO, 0);
        let write = c.start(true, far);
        c.answer(write, 1016, EIO, 0);
        // The recorder counts values apart from operations.
        for f in c
            .frames
            .iter_mut()
            .filter(|f| f.id == write && f.value != 0)
        {
            f.value = first + 1;
        }
        c.end((1017, 1018));

        let frames: Vec<Vec<u8>> = GOLDEN_FRAMES.iter().map(|f| unhex(f)).collect();
        assert_eq!(c.header(), unhex(GOLDEN_HEADER));
        let encoded: Vec<_> = c.frames.iter().map(Frame::encode).collect();
        assert_eq!(encoded, frames);

        let bytes = [unhex(GOLDEN_HEADER), frames.concat()].concat();
        let segment = parse_segment(&bytes, &nonce, 1).unwrap();
        let op = |n: u64, write, block, value, start, result| Op {
            segment: 1,
            id: 1 << 32 | n,
            write,
            block,
            value,
            foreign: n == 3,
            invoke: 1000 + start,
            invoked: start,
            issued: Some(1001 + start),
            answer: Some(Answer {
                at: 1002 + start,
                sequence: start + 2,
                result,
            }),
            checkpoint: n == 2,
        };
        let expected = Segment {
            id: 1,
            node: "fl-a".into(),
            boot: c.boot,
            blocks: vec![0, far],
            ops: vec![
                op(1, true, far, first, 1, 0),
                op(2, false, far, first, 4, 0),
                op(3, false, 0, 0, 8, 0),
                op(4, false, 0, 0, 11, 5),
                op(5, true, far, first + 1, 14, 5),
            ],
            kill: Some((1017, 1018)),
        };
        assert_eq!(segment, expected);

        let golden = unhex(GOLDEN_MANIFEST);
        let file = ("segment-1".to_string(), bytes.len() as u64);
        assert_eq!(parse_manifest(&golden), Ok((nonce, vec![file])));
        undecided(&check_sealed(&golden, &[bytes]), "segment 1 does not begin");
    }

    #[test]
    fn a_verdict_is_one_json_object_and_always_the_same() {
        let mut run = short_run();
        run[0].node = "a\"\\\n\u{e9}".into();
        let report = check(&run);
        let expected = concat!(
            r#"{"version":1,"verdict":"pass","reason":null,"violation":null,"segments":["#,
            r#"{"segment":1,"node":"a\"\\\u000a\u00e9","#,
            r#""boot_id":"00010203-0405-0607-0809-0a0b0c0d0e0f","killed":true,"operations":4,"#,
            r#""unanswered":1,"in_flight_at_kill":1,"live_target_errors":[]},"#,
            r#"{"segment":2,"node":"fl-a","boot_id":"00010203-0405-0607-0809-0a0b0c0d0e0f","#,
            r#""killed":false,"operations":3,"unanswered":0,"in_flight_at_kill":0,"#,
            r#""live_target_errors":[]}]}"#,
        );
        assert_eq!(report.to_json(), expected);
        let json: serde_json::Value = serde_json::from_str(expected).unwrap();
        assert_eq!(json["segments"][0]["node"], "a\"\\\n\u{e9}");

        let mut c = Client::new(1, &[7]);
        let old = c.write(7);
        let new = c.write(7);
        c.read(7, old);
        c.end((0, 0));
        let json = check(std::slice::from_ref(&c)).to_json();
        assert_eq!(json, check(&[c]).to_json());
        let violation = format!(
            r#""violation":{{"kind":"lost_write","block":7,"operations":[{{"segment":1,"op_id":{old},"kind":"write","value_id":{old},"invoke":1000001,"return":1000003,"result":0}},{{"segment":1,"op_id":{new},"#
        );
        assert!(json.contains(&violation), "{json}");
        let open = op_json(&report.segments[0].ops[3]);
        assert!(open.ends_with(r#""return":null,"result":null}"#), "{open}");
        assert_eq!(
            Report::undecided("why").to_json(),
            r#"{"version":1,"verdict":"undecided","reason":"why","violation":null,"segments":[]}"#
        );
    }

    #[test]
    fn concurrent_operations_pass_in_any_order() {
        for seen in [0, 1] {
            let mut c = Client::new(1, &[7]);
            c.write(7);
            let t = c.now;
            let writes = [c.invoke(true, 7, t + 1), c.invoke(true, 7, t + 1)];
            let read = c.invoke(false, 7, t + 1);
            for id in [writes[0], writes[1], read] {
                c.issue(id, t + 2);
            }
            c.answer(read, t + 5, 0, writes[seen]);
            c.answer(writes[0], t + 6, 0, 0);
            c.answer(writes[1], t + 7, 0, 0);
            c.checkpoint(7, writes[1 - seen]);
            c.end((0, 0));
            passes(&[c]);
        }
    }

    #[test]
    fn each_kind_within_a_segment() {
        let mut base = Client::new(1, &[7]);
        let old = base.write(7);
        base.checkpoint(7, old);
        let new = base.write(7);

        let mut c = base.clone();
        let read = c.checkpoint(7, old);
        c.end((0, 0));
        violates(&[c], Kind::LostWrite, &[old, new, read]);

        let mut c = base.clone();
        c.checkpoint(7, new);
        let stale = c.read(7, old);
        c.checkpoint(7, new);
        c.end((0, 0));
        violates(&[c], Kind::StaleRead, &[old, new, stale]);

        // A write that was never recorded.
        let mut c = base.clone();
        let read = c.read(7, 1 << 32 | 99);
        c.end((0, 0));
        violates(&[c], Kind::ForeignContent, &[read]);

        // A value read before its write began.
        let mut c = base;
        let read = c.read(7, 1 << 32 | 5);
        let late = c.write(7);
        assert_eq!(late, 1 << 32 | 5);
        c.checkpoint(7, late);
        c.end((0, 0));
        violates(&[c], Kind::ForeignContent, &[read, late]);
    }

    #[test]
    fn foreign_content_of_each_form() {
        for form in 0..3 {
            let mut c = Client::new(1, &[7, 8]);
            let v = c.write(7);
            let other = c.write(8);
            c.read(8, other);
            let read = c.read(7, v);
            let f = c.frames.last_mut().unwrap();
            match form {
                0 => f.nonce = [1; 32],
                1 => f.value_block = 8,
                _ => {
                    (f.value, f.nonce, f.value_block) = (0, [0; 32], 0);
                    (f.flags, f.digest) = (1, [9; 32]);
                }
            }
            c.end((0, 0));
            violates(&[c], Kind::ForeignContent, &[read]);
        }
    }

    /// An order that no single newer write contradicts is a stale read, with what the search left.
    #[test]
    fn a_violation_of_another_form_is_a_stale_read() {
        let mut c = Client::new(1, &[7]);
        c.write(7);
        let t = c.now;
        let (a, b) = (c.invoke(true, 7, t + 1), c.invoke(true, 7, t + 1));
        for id in [a, b] {
            c.issue(id, t + 2);
        }
        for id in [a, b] {
            c.answer(id, t + 3, 0, 0);
        }
        c.checkpoint(7, a);
        let read = c.read(7, b);
        c.end((0, 0));
        violates(&[c], Kind::StaleRead, &[read]);
    }

    /// Only reads order two writes that overlap, and one of them was never acknowledged.
    #[test]
    fn a_read_shows_which_write_is_newer() {
        let mut c = Client::new(1, &[7]);
        c.write(7);
        let t = c.now;
        let (a, b) = (c.invoke(true, 7, t + 1), c.invoke(true, 7, t + 1));
        for id in [a, b] {
            c.issue(id, t + 2);
        }
        c.answer(a, t + 3, 0, 0);
        c.answer(b, t + 3, EIO, 0);
        let ids = [a, b, a].map(|v| c.read(7, v));
        c.end((0, 0));
        violates(&[c], Kind::StaleRead, &[a, b, ids[0], ids[1], ids[2]]);
    }

    /// `old` is read at a checkpoint, then `new`, then a write is not acknowledged: it has no answer,
    /// or an error.
    fn killed(error: bool) -> (Client, u64, u64, u64) {
        let mut a = Client::new(1, &[7]);
        let old = a.write(7);
        a.checkpoint(7, old);
        let new = a.write(7);
        a.checkpoint(7, new);
        let open = a.start(true, 7);
        let kill = a.now + 1;
        if error {
            a.answer(open, kill + 2, EIO, 0);
        }
        a.end((kill, kill + 1));
        (a, old, new, open)
    }

    /// The segment after `killed`: checkpoints of these values, 0 for a write.
    fn next(values: &[u64]) -> (Client, Vec<u64>) {
        let mut b = Client::new(2, &[7]);
        let mut last = 0;
        let mut ids = Vec::new();
        for &v in values {
            if v == 0 {
                last = b.write(7);
                ids.push(last);
            } else {
                ids.push(b.checkpoint(7, if v == 1 { last } else { v }));
            }
        }
        b.end((0, 0));
        (b, ids)
    }

    #[test]
    fn each_kind_at_a_change_of_segment() {
        for error in [false, true] {
            let (a, old, new, open) = killed(error);
            let (b, ids) = next(&[old]);
            violates(&[a.clone(), b], Kind::LostWrite, &[old, new, ids[0]]);

            // The open write took effect before the first read, or not at all, or between that read
            // and its answer.
            for values in [[open, open], [new, new], [new, open]] {
                passes(&[a.clone(), next(&values).0]);
            }

            // It shows only after a newer write, whose value was read or not.
            let (b, ids) = next(&[new, 0, open]);
            violates(
                &[a.clone(), b],
                Kind::ResurfacedWrite,
                &[open, ids[1], ids[2]],
            );
            let (b, ids) = next(&[new, 0, 1, open]);
            violates(
                &[a.clone(), b],
                Kind::ResurfacedWrite,
                &[open, ids[1], ids[3]],
            );

            // It shows only after a read that began after its deadline.
            let (b, _) = next(&[new, new, open]);
            let report = check(&[a, b]);
            assert_eq!(report.exit_code(), 1, "{:?}", report.verdict);
        }
    }

    /// A checkpoint is no cut while an open write may still take effect.
    #[test]
    fn a_checkpoint_does_not_cut_an_open_write() {
        let mut a = Client::new(1, &[7, 8]);
        let v = a.write(7);
        a.write(8);
        let open = a.start(true, 7);
        a.answer(open, a.now + 1, EIO, 0);
        a.checkpoint(7, v);
        a.end((0, 0));
        let run = |value| {
            let mut b = Client::new(2, &[7, 8]);
            b.checkpoint(7, value);
            b.checkpoint(8, 1 << 32 | 2);
            b.end((0, 0));
            vec![a.clone(), b]
        };
        passes(&run(open));
        passes(&run(v));
    }

    /// Nor beside a write that may take effect after its read, though its Checkpoint is recorded once
    /// both are answered; the shorter read between them changes nothing.
    #[test]
    fn a_checkpoint_does_not_cut_beside_an_overlapping_write() {
        for answer in [4, 9] {
            let mut c = Client::new(1, &[7]);
            let v = c.write(7);
            let t = c.now;
            let w = c.invoke(true, 7, t + 1);
            c.issue(w, t + 1);
            for (at, until) in [(t + 2, t + 3), (t + 4, t + 5)] {
                let read = c.invoke(false, 7, at);
                c.issue(read, at);
                c.answer(read, until, 0, v);
            }
            c.answer(w, t + answer, 0, 0);
            c.mark(w + 2);
            c.read(7, w);
            c.end((0, 0));
            passes(&[c]);
        }
    }

    #[test]
    fn a_checkpoint_waits_for_the_operations_of_its_block_only() {
        for block in [7, 8] {
            let mut c = Client::new(1, &[7, 8]);
            let (v, u) = (c.write(7), c.write(8));
            let value = if block == 7 { v } else { u };
            let open = [c.start(false, block), c.start(false, block)];
            c.answer(open[0], c.now + 1, 0, value);
            c.checkpoint(7, v);
            c.answer(open[1], c.now + 1, 0, value);
            c.read(8, u);
            c.end((0, 0));
            if block == 7 {
                refused(&[c], "is a Checkpoint among open operations");
            } else {
                // The last operation on block 7 is its checkpoint.
                passes(&[c]);
            }
        }
    }

    #[test]
    fn violations_across_several_segments() {
        let (a, old, new, open) = killed(false);
        let (b, ids) = next(&[new, 0]);
        let run = |value| {
            let mut c = Client::new(3, &[7]);
            let read = c.checkpoint(7, value);
            c.end((0, 0));
            (vec![a.clone(), b.clone(), c], read)
        };
        passes(&run(ids[1]).0);
        let (r, read) = run(old);
        violates(&r, Kind::LostWrite, &[old, new, read]);
        let (r, read) = run(open);
        violates(&r, Kind::ResurfacedWrite, &[open, ids[1], read]);
        let (r, read) = run(new);
        violates(&r, Kind::LostWrite, &[new, ids[1], read]);
    }

    /// A read that failed says nothing, so it is no deadline either.
    #[test]
    fn a_failed_read_is_no_answer() {
        let (a, _, new, open) = killed(false);
        let mut b = Client::new(2, &[7]);
        let t = b.now;
        let (first, failed) = (b.invoke(false, 7, t + 1), b.invoke(false, 7, t + 1));
        b.issue(first, t + 1);
        b.issue(failed, t + 1);
        b.answer(failed, t + 2, EIO, 0);
        let second = b.start(false, 7);
        b.answer(second, t + 8, 0, new);
        b.answer(first, t + 9, 0, open);
        b.checkpoint(7, open);
        b.end((0, 0));
        passes(&[a, b]);
    }

    #[test]
    fn malformed_records_are_undecided() {
        passes(&short_run());
        type Change = fn(&mut Vec<Frame>);
        let cases: [(&str, Change); 47] = [
            ("record 2 is out of sequence", |f| f[1].sequence = 3),
            ("record 1 is out of sequence", |f| f[0].sequence = 0),
            ("record 7 is out of sequence", |f| f[6..].rotate_left(1)),
            ("record 12 is of an unknown type", |f| f[11].record = 0),
            ("record 9 is of an unknown type", |f| f[8].record = 6),
            ("record 1 has a wrong kind", |f| f[0].kind = 0),
            ("record 7 has a wrong kind", |f| f[6].kind = 3),
            ("record 1 has a wrong flag", |f| f[0].flags = 1),
            ("record 6 has a wrong flag", |f| f[5].flags = 1),
            ("record 9 has a wrong flag", |f| f[8].flags = 2),
            ("record 9 has a wrong flag", |f| {
                (f[8].flags, f[8].result) = (1, 5)
            }),
            ("record 9 has a value", |f| f[8].flags = 1),
            ("record 9 has a value", |f| f[8].result = 5),
            ("record 9 has no value", |f| f[8].value = 0),
            ("record 9 has a wrong result", |f| f[8].result = -5),
            ("record 8 has a wrong result", |f| f[7].result = 5),
            ("record 9 has a digest", |f| f[8].digest[31] = 1),
            ("record 9 has a reserved", |f| f[8].reserved = 1 << 63),
            ("record 1 has an id of another segment", |f| {
                f[0].id = 2 << 32 | 1
            }),
            ("record 1 has an id of another segment", |f| {
                f[0].id = 1 << 32
            }),
            ("record 1 has a value of another segment", |f| {
                f[0].value = 2 << 32 | 1
            }),
            ("record 1 has a value of another segment", |f| {
                f[0].value = 1 << 32
            }),
            ("record 1 writes a value of another", |f| f[0].nonce[0] = 0),
            ("record 1 writes a value of another", |f| {
                f[0].value_block = 8
            }),
            ("record 4 writes a value again", |f| f[3].value = f[0].value),
            ("record 4 invokes an operation again", |f| f[3].id = f[0].id),
            ("record 1 has a wrong block", |f| f[0].block = 8),
            ("record 7 has a value", |f| f[6].value = 1),
            ("record 7 has a value", |f| f[6].nonce[9] = 1),
            ("record 7 has a value", |f| f[6].value_block = 1),
            ("record 2 has a value", |f| f[1].value = f[0].value),
            ("record 2 has a value", |f| f[1].value_block = 7),
            ("record 2 has no Invoke", |f| f[1].id = 1 << 32 | 99),
            ("record 2 has another kind", |f| f[1].kind = 1),
            ("record 2 has another kind", |f| f[1].block = 8),
            ("record 2 is earlier than its Invoke", |f| {
                f[1].at = f[0].at - 1
            }),
            ("record 3 is earlier than its Issued", |f| {
                f[2].at = f[1].at - 1
            }),
            ("record 3 has another value", |f| f[2].value += 1),
            ("record 3 has another value", |f| f[2].nonce = [0; 32]),
            ("record 3 has another value", |f| f[2].value_block = 8),
            ("record 10 is a Checkpoint of no answered read", |f| {
                (f[9].kind, f[9].id) = (2, f[0].id)
            }),
            ("record 10 has a value", |f| f[9].value = 1),
            ("record 13 is a wrong End", |f| f[12].id = 1),
            ("record 13 is a wrong End", |f| f[12].kind = 1),
            ("record 13 is a wrong End", |f| f[12].block = 7),
            ("record 13 is a wrong End", |f| f[12].nonce[0] = 1),
            ("record 13 is an End before another", |f| {
                f[12].at = f[11].at - 1
            }),
        ];
        for (why, change) in cases {
            let mut run = short_run();
            change(&mut run[0].frames);
            refused(&run, &format!("segment 1: {why}"));
        }
        // Records in a wrong order, numbered as they stand.
        let orders: [(&str, Change); 9] = [
            ("record 3 issues an operation again", |f| {
                f.insert(2, f[1].clone())
            }),
            ("record 4 issues an operation again", |f| {
                f.insert(3, f[1].clone());
                f[3].at = f[2].at;
            }),
            ("record 4 answers an operation again", |f| {
                f.insert(3, f[2].clone())
            }),
            ("record 2 answers an operation that was not", |f| {
                f[1..].rotate_left(1)
            }),
            ("record 9 is a Checkpoint of no", |f| f.swap(8, 9)),
            ("record 11 is a Checkpoint among open", |f| f.swap(9, 10)),
            ("record 11 is a second Checkpoint", |f| {
                f.insert(10, f[9].clone())
            }),
            ("record 14 follows the End", |f| f.push(f[12].clone())),
            ("has no End", |f| f.truncate(12)),
        ];
        for (why, change) in orders {
            let mut run = short_run();
            change(&mut run[0].frames);
            run[0].renumber();
            refused(&run, &format!("segment 1: {why}"));
        }
        // The kill's samples; the End is at the second and one.
        let at = short_run()[0].frames[12].at;
        for (samples, ok) in [
            ((at - 2, at - 1), true),
            ((at, at), true),
            ((0, at), false),
            ((at, 0), false),
            ((at - 1, at - 2), false),
            ((at, at + 1), false),
        ] {
            let mut run = short_run();
            let end = &mut run[0].frames[12];
            (end.value, end.value_block) = samples;
            if ok {
                passes(&run);
            } else {
                refused(&run, "wrong times of the kill");
            }
        }
    }

    #[test]
    fn wrong_headers_are_undecided() {
        let try_header = |why: &str, change: &dyn Fn(&mut Client)| {
            let mut run = short_run();
            change(&mut run[1]);
            refused(&run, &format!("segment 2{why}"));
        };
        try_header(": is of another run", &|c| c.nonce = [1; 32]);
        try_header(": is another segment", &|c| c.id = 1);
        try_header(": has a node name", &|c| c.node = vec![b'n'; 129]);
        try_header(": holds a name", &|c| c.node = vec![0xFF]);
        try_header(": has no block", &|c| c.blocks.clear());
        try_header(": has no block, or too many", &|c| {
            c.blocks = (0..17).collect()
        });
        try_header(": has a block twice", &|c| c.blocks = vec![7, 7]);
        try_header(": has a block out of range", &|c| {
            c.blocks = vec![7, (1 << 51) - 1]
        });
        try_header(" has other blocks", &|c| c.blocks = vec![7, (1 << 51) - 2]);
        for (at, why) in [(7, "of another version"), (9, "header that is too long")] {
            let mut files: Vec<_> = short_run().iter().map(Client::file).collect();
            files[0][at] ^= 0x40;
            undecided(&check_sealed(&seal(&files), &files), why);
        }
    }

    #[test]
    fn wrong_manifests_are_undecided() {
        let files: Vec<_> = short_run().iter().map(Client::file).collect();
        let (a, b) = (files[0].len() as u64, files[1].len() as u64);
        let try_list = |list: &[(u64, &str, u64)], why: &str| {
            undecided(&check_sealed(&manifest(RUN, list), &files), why);
        };
        try_list(&[], "has no segment");
        try_list(&[(1, "a", a), (3, "b", b)], "misses a segment");
        try_list(&[(2, "a", a), (1, "b", b)], "misses a segment");
        try_list(&[(1, "a", a), (2, "a", b)], "names a file twice");
        try_list(&[(1, "a", a - 1), (2, "b", b)], "segment 1: its length");
        try_list(&[(1, "a", a), (2, "b", b + 1)], "segment 2: its length");
        try_list(
            &[(1, "a", a), (2, "b", b), (3, "c", 1)],
            "segment 3: is not",
        );
        for bad in [
            "", "/a", "a/", "a//b", ".", "..", "a/../b", "./a", "a\nb", "a\0",
        ] {
            try_list(&[(1, bad, a)], "has an unsafe path");
        }
        try_list(&[(1, &"p".repeat(513), a)], "path that is too long");
        // A sum that wraps is too long as well.
        for (x, y) in [(MAX_BYTES, 1), (1, MAX_BYTES), (u64::MAX, 2)] {
            try_list(&[(1, "a", x), (2, "b", y)], "seals more than 128 MiB");
        }
        try_list(
            &[(1, "a", MAX_BYTES - b), (2, "b", b)],
            "segment 1: its length",
        );
        let many: Vec<_> = (1..=1025).map(|n| (n, "a", 0)).collect();
        try_list(&many, "has no segment, or too many");

        let mut long = manifest(RUN, &[(1, "a", a), (2, "b", b)]);
        long.truncate(long.len() - 4);
        long.push(0);
        undecided(&check_sealed(&sealed(long), &files), "has bytes too many");
        undecided(&check_sealed(&vec![0; 1 << 20], &files), "is too long");
    }

    /// What a segment must begin and end with.
    #[test]
    fn incomplete_runs_are_undecided() {
        type Build = fn(&mut Client);
        let mut first = Client::new(1, &[7, 8]);
        let (x, y) = (first.write(7), first.write(8));
        first.end((0, 0));

        let last: [(&str, Build); 9] = [
            ("does not begin with an answered read of block 7", |_| ()),
            ("does not begin with an answered read of block 8", |c| {
                c.read(7, 1 << 32 | 1);
            }),
            ("does not begin with an answered read of block 7", |c| {
                c.write(7);
                c.read(7, 2 << 32 | 1);
                c.read(8, 1 << 32 | 2);
            }),
            // The first read failed; it is answered only after a write began; or by the clock.
            ("does not begin with an answered read of block 7", |c| {
                let r = c.start(false, 7);
                c.answer(r, c.now + 1, EIO, 0);
                c.read(7, 1 << 32 | 1);
                c.read(8, 1 << 32 | 2);
            }),
            ("does not begin with an answered read of block 7", |c| {
                let r = c.start(false, 7);
                let w = c.start(true, 7);
                c.answer(r, c.now + 1, 0, 1 << 32 | 1);
                c.answer(w, c.now + 1, 0, 0);
                c.read(7, w);
                c.read(8, 1 << 32 | 2);
            }),
            ("does not begin with an answered read of block 7", |c| {
                let r = c.start(false, 7);
                let t = c.now;
                c.answer(r, t + 5, 0, 1 << 32 | 1);
                let w = c.invoke(true, 7, t + 5);
                c.issue(w, t + 6);
                c.answer(w, t + 7, 0, 0);
                c.read(7, w);
                c.read(8, 1 << 32 | 2);
            }),
            ("does not end with an answered read of block 7", |c| {
                c.read(7, 1 << 32 | 1);
                c.read(8, 1 << 32 | 2);
                c.write(7);
            }),
            ("does not end with an answered read of block 8", |c| {
                c.read(7, 1 << 32 | 1);
                c.read(8, 1 << 32 | 2);
                c.start(false, 8);
            }),
            ("does not end with an answered read of block 7", |c| {
                c.read(7, 1 << 32 | 1);
                c.read(8, 1 << 32 | 2);
                c.start(true, 7);
                c.read(7, 1 << 32 | 1);
            }),
        ];
        for (why, build) in last {
            let mut c = Client::new(2, &[7, 8]);
            build(&mut c);
            c.end((0, 0));
            refused(&[first.clone(), c], why);
        }

        // The last read must begin after the writes' answers, by the file and by the clock.
        for clock in [false, true] {
            let mut c = Client::new(1, &[7]);
            let v = c.write(7);
            let w = c.start(true, 7);
            let t = c.now;
            if clock {
                c.answer(w, t + 1, 0, 0);
            }
            let r = c.invoke(false, 7, if clock { t + 1 } else { t + 2 });
            c.issue(r, t + 2);
            if !clock {
                c.answer(w, t + 1, 0, 0);
            }
            c.answer(r, t + 4, 0, v);
            c.end((0, 0));
            refused(&[c], "does not end with an answered read of block 7");
        }

        let segment_one: [(&str, Build); 4] = [
            ("does not begin with an answered write of block 7", |c| {
                let r = c.start(false, 7);
                c.answer(r, c.now + 1, EIO, 0);
                c.write(7);
            }),
            ("does not begin with an answered write of block 7", |c| {
                let w = c.start(true, 7);
                c.answer(w, c.now + 1, EIO, 0);
                c.write(7);
            }),
            ("does not begin with an answered write of block 7", |c| {
                let w = c.start(true, 7);
                let r = c.start(false, 7);
                c.answer(w, c.now + 1, 0, 0);
                c.answer(r, c.now + 1, 0, w);
            }),
            ("segment 1 acknowledged no write", |c| {
                c.start(true, 7);
            }),
        ];
        for (why, build) in segment_one {
            let mut c = Client::new(1, &[7]);
            build(&mut c);
            c.end((0, 0));
            let mut b = Client::new(2, &[7]);
            b.read(7, 1 << 32 | 1);
            b.end((0, 0));
            refused(&[c, b], why);
        }

        // A segment between that only read.
        let mut b = Client::new(2, &[7, 8]);
        b.read(7, x);
        b.read(8, y);
        b.end((0, 0));
        let mut c = b.clone();
        c.id = 3;
        for f in &mut c.frames {
            f.id += u64::from(f.id != 0) << 32;
        }
        passes(&[first.clone(), b.clone()]);
        refused(&[first, b, c], "segment 2 acknowledged no write");
    }

    #[test]
    fn a_search_beyond_the_limits_is_undecided() {
        // One write, then `n` reads, of which none is a checkpoint.
        let run = |n: usize, last: u64| {
            let mut c = Client::new(1, &[7]);
            let v = c.write(7);
            let w = c.write(7);
            for _ in 3..n {
                c.read(7, w);
            }
            c.checkpoint(7, if last == 0 { w } else { v });
            c.end((0, 0));
            c
        };
        passes(&[run(MAX_OPS, 0)]);
        refused(&[run(MAX_OPS + 1, 0)], "129 operations between two quiet");
        refused(&[run(MAX_OPS + 1, 1)], "129 operations between two quiet");
        let file = run(9, 0).file();
        let segments = [parse_segment(&file, &RUN, 1).unwrap()];
        assert_eq!(check_block(&segments, 7, &mut 9), Verdict::Pass);
        let Verdict::Undecided(why) = check_block(&segments, 7, &mut 8) else {
            panic!("decided beyond its limit")
        };
        assert!(why.contains("takes too long to search"), "{why}");

        // Checkpoints keep a long history decidable, and a violation outweighs what is undecided.
        let mut c = Client::new(1, &[7, 8]);
        let (v, u) = (c.write(7), c.write(8));
        let mut w = v;
        for _ in 0..500 {
            w = c.write(7);
            c.checkpoint(7, w);
            c.read(8, u);
        }
        let mut good = c.clone();
        good.end((0, 0));
        refused(&[good], "block 8: 501 operations");
        let read = c.checkpoint(7, v);
        c.end((0, 0));
        violates(&[c], Kind::LostWrite, &[v, 1 << 32 | 3, read]);
        assert_ne!(w, v);
    }

    /// All blocks and slices share the states. What is reached within them is reported.
    #[test]
    fn a_run_has_one_budget_of_states() {
        // Two slices of block 7, and two of block 8, of two operations each. The last read of block 8
        // finds `last`, or content of no run.
        let run = |last: Option<u64>| {
            let mut c = Client::new(1, &[7, 8]);
            for block in [7, 8] {
                let v = c.write(block);
                c.checkpoint(block, v);
                let w = c.write(block);
                c.checkpoint(block, w);
            }
            c.read(8, last.unwrap_or(1));
            if last.is_none() {
                c.frames.last_mut().unwrap().nonce = [1; 32];
            }
            c.end((0, 0));
            [parse_segment(&c.file(), &RUN, 1).unwrap()]
        };
        let old = 1 << 32 | 5;
        let good = run(Some(1 << 32 | 7));
        assert_eq!(check_blocks(&good, 9), Verdict::Pass);
        for states in 0..9 {
            let verdict = check_blocks(&good, states);
            assert!(matches!(verdict, Verdict::Undecided(_)), "{states}");
        }
        let kind = |verdict| match verdict {
            Verdict::Violation { kind, .. } => Some(kind),
            _ => None,
        };
        assert_eq!(
            kind(check_blocks(&run(Some(old)), 9)),
            Some(Kind::LostWrite)
        );
        assert_eq!(kind(check_blocks(&run(Some(old)), 8)), None);
        assert_eq!(
            kind(check_blocks(&run(None), 0)),
            Some(Kind::ForeignContent)
        );
    }

    /// A run of 128 MiB whose bursts all overlap as much as they can stays far below the limit.
    #[test]
    fn the_largest_honest_run_is_far_from_the_budget() {
        let mut most = 0;
        for (first, second, last) in (0..27).map(|n| (n / 9, n / 3 % 3, n % 3)) {
            let op = |kind| COp {
                invoke: 0,
                ret: 1,
                kind,
                optional: false,
            };
            let mut burst = [
                CKind::Write(1),
                CKind::Write(2),
                CKind::Read(first),
                CKind::Read(second),
                CKind::Read(last),
            ]
            .map(op);
            (burst[4].invoke, burst[4].ret) = (2, 3);
            let mut states = 1000;
            if search_within(&burst, 0, &mut states) == Search::Linearizable {
                most = most.max(1000 - states);
            }
        }
        // Three records for each of the burst's operations, and the Checkpoint.
        let bursts = MAX_BYTES as usize / ((3 * 5 + 1) * FRAME);
        assert!(bursts * most * 3 < MAX_STATES, "{bursts} of {most}");
    }

    /// The first segment's own verdict, whatever the check of the values says.
    fn kill_facts(c: &Client) -> (usize, usize) {
        let s = parse_segment(&c.file(), &RUN, 1).unwrap();
        (s.in_flight_at_kill(), s.live_target_errors().count())
    }

    #[test]
    fn writes_in_flight_at_the_kill_and_errors_before_it() {
        const KILL: (u64, u64) = (2_000_000, 2_000_100);
        // A write or a read issued at one time, and its answer.
        let one = |write, issued: Option<u64>, answer: Option<(u64, i32)>, kill| {
            let mut c = Client::new(1, &[7]);
            let v = c.write(7);
            let id = c.invoke(write, 7, 1_500_000);
            if let Some(at) = issued {
                c.issue(id, at);
            }
            if let Some((at, result)) = answer {
                c.answer(id, at, result, v);
            }
            c.end(kill);
            kill_facts(&c)
        };
        let before = Some(1_900_000);
        assert_eq!(one(true, before, None, KILL), (1, 0));
        assert_eq!(one(true, before, Some((2_000_200, 0)), KILL), (0, 0));
        assert_eq!(one(true, before, Some((2_000_050, 0)), KILL), (0, 0));
        assert_eq!(one(true, before, Some((2_000_200, EIO)), KILL), (1, 0));
        assert_eq!(one(true, before, Some((2_000_050, EIO)), KILL), (0, 1));
        assert_eq!(one(true, before, Some((1_999_999, EIO)), KILL), (0, 1));
        assert_eq!(one(true, None, None, KILL), (0, 0));
        assert_eq!(one(true, Some(2_000_000), None, KILL), (0, 0));
        assert_eq!(one(true, Some(2_000_050), None, KILL), (0, 0));
        assert_eq!(one(false, before, None, KILL), (0, 0));
        assert_eq!(one(false, before, Some((2_000_050, EIO)), KILL), (0, 1));
        assert_eq!(one(false, before, Some((2_000_200, EIO)), KILL), (0, 0));
        // Without a kill, every error counts.
        assert_eq!(one(false, before, Some((2_000_200, EIO)), (0, 0)), (0, 1));
        assert_eq!(one(true, before, None, (0, 0)), (0, 0));

        let mut c = Client::new(1, &[7]);
        let ids: Vec<u64> = (0..4).map(|_| c.start(true, 7)).collect();
        for &id in &ids[..3] {
            c.answer(id, 2_000_050, 0, 0);
        }
        c.end(KILL);
        assert_eq!(kill_facts(&c), (1, 0));
        let report = check(&[c]);
        assert!(
            report
                .to_json()
                .contains(r#""unanswered":1,"in_flight_at_kill":1"#)
        );
    }

    /// Marsaglia's xorshift: the tests need no better.
    struct Random(u64);

    impl Random {
        fn below(&mut self, n: u64) -> u64 {
            self.0 ^= self.0 << 13;
            self.0 ^= self.0 >> 7;
            self.0 ^= self.0 << 17;
            (self.0 >> 11) % n
        }
    }

    /// A run of a correct register on block 7. Each operation takes effect at a moment of its own
    /// between its Invoke and its Return, and a read finds what is there. A segment that is killed
    /// leaves writes open, which take effect by the next segment's first answer, or never.
    fn model_run(random: &mut Random, segments: u64, bursts: u64) -> Vec<Client> {
        let mut run = Vec::new();
        let mut value = 0;
        let mut open: Vec<u64> = Vec::new();
        for id in 1..=segments {
            let mut c = Client::new(id, &[7]);
            if id == 1 {
                value = c.write(7);
            } else {
                // Some take effect before the first read does, some after it, before its answer.
                let (mut early, mut late) = (None, None);
                for w in open.drain(..) {
                    match random.below(3) {
                        0 => early = Some(w),
                        1 => late = Some(w),
                        _ => {}
                    }
                }
                value = early.unwrap_or(value);
                c.read(7, value);
                value = late.unwrap_or(value);
            }
            for burst in 0..bursts {
                // Each operation's moments: issued, in effect, answered.
                let mut steps = Vec::new();
                let start = c.now + 1;
                for write in [true, true, false, false] {
                    let invoke = start + random.below(60);
                    let op = c.invoke(write, 7, invoke);
                    let issued = invoke + random.below(20);
                    let effect = issued + random.below(20);
                    let answer = effect + random.below(20);
                    steps.push((issued, 0, op, write));
                    steps.push((effect, 1, op, write));
                    steps.push((answer, 2, op, write));
                }
                steps.sort_unstable();
                let killed = id < segments && burst + 1 == bursts;
                let cut = start + random.below(100);
                let mut found = HashMap::new();
                for (at, step, op, write) in steps {
                    if killed && at > cut && step > 0 {
                        if step == 1 && write {
                            open.push(op);
                        }
                        continue;
                    }
                    match step {
                        0 => c.issue(op, at),
                        1 if write => value = op,
                        1 => drop(found.insert(op, value)),
                        _ => c.answer(op, at, 0, found.get(&op).copied().unwrap_or(0)),
                    }
                }
                if !killed {
                    let read = c.read(7, value);
                    if random.below(4) > 0 {
                        c.mark(read);
                    }
                }
            }
            c.end((0, 0));
            run.push(c);
        }
        run
    }

    /// Splitting at checkpoints decides as one search of the whole block does, for histories of a
    /// correct register and for the same with some answers altered. So it does with any read marked
    /// as a checkpoint, also among open operations: the marks prove nothing by themselves.
    #[test]
    fn slices_decide_as_the_whole_history_does() {
        let mut random = Random(49);
        let (mut good, mut bad) = (0, 0);
        for _ in 0..500 {
            let mut run = model_run(&mut random, 3, 3);
            passes(&run);
            let writes: Vec<u64> = run
                .iter()
                .flat_map(|c| &c.frames)
                .filter(|f| (f.record, f.kind) == (1, 2))
                .map(|f| f.id)
                .collect();
            for _ in 0..random.below(2) + 1 {
                let c = &mut run[random.below(3) as usize];
                let mut answers: Vec<_> = c
                    .frames
                    .iter_mut()
                    .filter(|f| (f.record, f.kind) == (2, 1))
                    .collect();
                let n = random.below(answers.len() as u64) as usize;
                answers[n].value = writes[random.below(writes.len() as u64) as usize];
            }
            let files: Vec<_> = run.iter().map(Client::file).collect();
            let mut segments: Vec<_> = (1..)
                .zip(&files)
                .map(|(id, f)| parse_segment(f, &RUN, id).unwrap())
                .collect();
            let whole = ranked(&events(&segments, 7));
            let whole = check::search_register(&whole, 0, usize::MAX);
            let report = check(&run);
            match (&whole, &report.verdict) {
                (Search::Linearizable, Verdict::Pass) => good += 1,
                (Search::Violation { .. }, Verdict::Violation { .. }) => bad += 1,
                other => panic!("{other:?}"),
            }
            assert_eq!(report, check(&run));
            for _ in 0..4 {
                for op in segments.iter_mut().flat_map(|s| &mut s.ops) {
                    op.checkpoint = !op.write && random.below(2) == 0;
                }
                let marked = check_block(&segments, 7, &mut { MAX_STATES });
                assert_eq!(marked == Verdict::Pass, whole == Search::Linearizable);
            }
        }
        assert!(good > 20 && bad > 200, "{good} good, {bad} bad");
    }

    #[test]
    fn no_changed_byte_passes_and_none_panics() {
        let run = short_run();
        let files: Vec<_> = run.iter().map(Client::file).collect();
        let list = seal(&files);
        let whole = [&list[..], &files[0], &files[1]].concat();
        let ends = [list.len(), list.len() + files[0].len(), whole.len()];
        let split = |b: &[u8]| {
            let part = |from: usize, to: usize| b[from.min(b.len())..to.min(b.len())].to_vec();
            let files = [part(ends[0], ends[1]), part(ends[1], ends[2])];
            (part(0, ends[0]), files)
        };
        for at in 0..whole.len() {
            let mut bytes = whole.clone();
            bytes[at] ^= 1 << (at % 8);
            let (list, files) = split(&bytes);
            assert_eq!(check_sealed(&list, &files).exit_code(), 2, "byte {at}");
            let (list, files) = split(&whole[..at]);
            assert_eq!(check_sealed(&list, &files).exit_code(), 2, "cut at {at}");
        }

        // Sealed again after the change: only a time, a name, or an error of the second write (whose
        // effect is then optional) may still pass.
        let header = run[0].header().len();
        for at in 0..files[0].len() {
            for bits in [1, 0xFF] {
                let mut bad = files.clone();
                bad[0][at] ^= bits;
                let (from, to, free) = if at < header {
                    (0, header, (52..68).contains(&at) || (70..74).contains(&at))
                } else {
                    let (n, field) = ((at - header) / FRAME, (at - header) % FRAME);
                    let kill = (44..52).contains(&field) || (84..92).contains(&field);
                    let from = header + n * FRAME;
                    let error = n == 5 && (8..12).contains(&field);
                    let time = (36..44).contains(&field) || n == 12 && kill;
                    (from, from + FRAME, time || error)
                };
                if (from..to - 4).contains(&at) {
                    let crc = crc32c(&bad[0][from..to - 4]);
                    bad[0][to - 4..to].copy_from_slice(&crc.to_le_bytes());
                }
                let code = check_sealed(&seal(&bad), &bad).exit_code();
                assert!(code != 0 || free, "byte {at} of the segment");
            }
            let mut cut = files.clone();
            cut[0].truncate(at);
            let code = check_sealed(&seal(&cut), &cut).exit_code();
            assert_eq!(code, 2, "cut at {at}, and sealed");
        }
        for at in 0..list.len() - 4 {
            let mut bad = list[..list.len() - 4].to_vec();
            bad[at] ^= 0xFF;
            check_sealed(&sealed(bad), &files);
        }
    }

    #[test]
    fn a_run_is_read_from_its_directory_through_no_link() {
        let dir = std::env::temp_dir().join(format!("flaminio-history-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(dir.join("run/sub")).unwrap();
        let files: Vec<_> = short_run().iter().map(Client::file).collect();
        let path = dir.join("run/manifest");
        let write = |second: &str| {
            let list = [
                (1, "segment-1", files[0].len() as u64),
                (2, second, files[1].len() as u64),
            ];
            fs::write(&path, manifest(RUN, &list)).unwrap();
        };
        for (name, bytes) in [("run/segment-1", 0), ("run/sub/two", 1), ("out", 1)] {
            fs::write(dir.join(name), &files[bytes]).unwrap();
        }
        let link = std::os::unix::fs::symlink::<&str, _>;
        link("sub/two", dir.join("run/link")).unwrap();
        link("sub", dir.join("run/dir")).unwrap();

        write("sub/two");
        assert_eq!(check_run(&path).verdict, Verdict::Pass);
        for bad in ["link", "dir/two", "sub"] {
            write(bad);
            undecided(&check_run(&path), "segment 2: is not a regular file");
        }
        write("missing");
        undecided(&check_run(&path), "segment 2: cannot be read");
        write("sub/two");
        let mut longer = files[1].clone();
        longer.push(0);
        fs::write(dir.join("run/sub/two"), longer).unwrap();
        undecided(&check_run(&path), "segment 2: its length");
        undecided(&check_run(&dir), "the manifest is not a regular file");
        undecided(&check_run(&dir.join("none")), "cannot read the manifest");
        fs::remove_dir_all(&dir).unwrap();
    }
}
