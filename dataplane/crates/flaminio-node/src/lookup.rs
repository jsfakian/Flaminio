//! Reads of the metadata service for requests that name a chunk not held here (docs/issues/13,
//! S17): the replica answers `NotHeld` with the chunk's record, if that does not name this store.
//!
//! One read is in flight at a time, and volumes take turns. A volume in pages gets one window of
//! chunks a turn. Requests wait without their payload, within bounds, for their volume's read;
//! those over a bound, and those whose read fails, get no answer.

use std::collections::{BTreeMap, VecDeque};
use std::time::{Duration, Instant};

use flaminio_metaclient::{Answer, Call, Code, pb};
use flaminio_net::frame::{Frame, RecordRef, valid_record_refs};

use crate::engine::{PAGE_ROWS, identity_chunk, page_request, valid_page_row};
use crate::replica::{Lookup, parse_uuid};

/// Most requests that wait for a read, on the node.
pub const LOOKUP_WAITERS_MAX: usize = 4096;
/// Most of them for one volume. Also the most records kept of one.
pub const LOOKUP_WAITERS_PER_VOLUME: usize = 256;
/// How long a read answers later requests: the ones that a target sends again as it reconnects.
pub const LOOKUP_CACHE_FOR: Duration = Duration::from_secs(3);
/// How long a volume is not read again after a read that answered none of its requests.
const LOOKUP_PAUSE: Duration = Duration::from_millis(500);

/// One life of a volume: a name used again is another volume.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) struct VolumeLife {
    pub name: String,
    pub first_epoch: u64,
    pub legacy_incarnation: [u8; 16],
}

impl VolumeLife {
    fn lid(&self) -> Vec<u8> {
        match self.first_epoch {
            0 => self.legacy_incarnation.to_vec(),
            _ => Vec::new(),
        }
    }

    fn is(&self, header: &pb::Volume) -> bool {
        header.id == self.name
            && header.first_epoch == self.first_epoch
            && header.legacy_incarnation == self.lid()
    }
}

/// A request that waits, and where its answer goes.
pub(crate) struct Waiter<R> {
    pub route: R,
    pub lookup: Lookup,
}

/// A chunk's record that does not name this store.
#[derive(Clone)]
struct Record {
    epoch: u64,
    isr_ver: u64,
    replicas: Vec<RecordRef>,
    isr: Vec<RecordRef>,
}

struct Volume<R> {
    waiters: Vec<Waiter<R>>,
    /// No request waits for another read before this: the last one answered none.
    paused: Option<Instant>,
    records: BTreeMap<u32, (Instant, Record)>,
    /// The service gives it in pages only.
    paged: bool,
    /// Of such a volume, the row after the last ones read: the next window's waiters are first
    /// looked for from here on, so that none waits for good.
    next: u32,
}

impl<R> Volume<R> {
    /// The chunk whose window is read next.
    fn wanted(&self) -> Option<u32> {
        let chunks = || self.waiters.iter().map(|w| w.lookup.chunk);
        (chunks().filter(|&c| c >= self.next).min()).or_else(|| chunks().min())
    }
}

impl<R> Default for Volume<R> {
    fn default() -> Self {
        Self {
            waiters: Vec::new(),
            paused: None,
            records: BTreeMap::new(),
            paged: false,
            next: 0,
        }
    }
}

/// The read in flight.
struct Flight {
    life: VolumeLife,
    /// The first chunk asked for, of a volume in pages.
    first: u32,
}

pub(crate) struct Lookups<R> {
    volumes: BTreeMap<VolumeLife, Volume<R>>,
    /// The volumes with waiters and no read in flight, each once.
    turn: VecDeque<VolumeLife>,
    in_flight: Option<Flight>,
    waiting: usize,
    /// Requests to answer, unless their chunk is held or their session gone by then.
    due: Vec<(Waiter<R>, Frame)>,
}

impl<R> Default for Lookups<R> {
    fn default() -> Self {
        Self {
            volumes: BTreeMap::new(),
            turn: VecDeque::new(),
            in_flight: None,
            waiting: 0,
            due: Vec::new(),
        }
    }
}

fn fresh(at: Instant, now: Instant) -> bool {
    now.saturating_duration_since(at) < LOOKUP_CACHE_FOR
}

fn not_held(lookup: &Lookup, record: Record) -> Frame {
    Frame::NotHeld {
        req: lookup.req,
        chunk: lookup.chunk,
        epoch: record.epoch,
        isr_ver: record.isr_ver,
        replicas: record.replicas,
        isr: record.isr,
    }
}

/// The record to answer with, if `row` is usable and does not name `own`.
fn record_of(own: &RecordRef, header: &pb::Volume, row: &pb::ChunkMeta) -> Option<Record> {
    let (replicas, min_isr) = (header.replicas as usize, header.min_isr as usize);
    if !identity_chunk(row) || !valid_page_row(row, replicas, min_isr) {
        return None;
    }
    let refs = |refs: &[pb::ReplicaRef]| -> Option<Vec<RecordRef>> {
        let refs = refs.iter().map(|r| {
            Some(RecordRef {
                node: r.node.clone(),
                store: parse_uuid(&r.device_uuid)?,
            })
        });
        refs.collect::<Option<Vec<_>>>()
            .filter(|refs| valid_record_refs(refs))
    };
    let record = Record {
        epoch: header.epoch,
        isr_ver: row.isr_ver,
        replicas: refs(&row.replica_refs)?,
        isr: refs(&row.isr_refs)?,
    };
    (!record.replicas.contains(own)).then_some(record)
}

impl<R> Lookups<R> {
    /// Takes a request: to answer from the last read, to wait for one, or to leave unanswered.
    pub fn ask(&mut self, now: Instant, life: VolumeLife, waiter: Waiter<R>) {
        let reading = self.in_flight.as_ref().is_some_and(|f| f.life == life);
        let volume = self.volumes.entry(life.clone()).or_default();
        if let Some((at, record)) = volume.records.get(&waiter.lookup.chunk)
            && fresh(*at, now)
        {
            let frame = not_held(&waiter.lookup, record.clone());
            self.due.push((waiter, frame));
            return;
        }
        if volume.paused.is_some_and(|until| now < until) {
            return;
        }
        if self.waiting >= LOOKUP_WAITERS_MAX || volume.waiters.len() >= LOOKUP_WAITERS_PER_VOLUME {
            return;
        }
        if volume.waiters.is_empty() && !reading {
            self.turn.push_back(life);
        }
        volume.waiters.push(waiter);
        self.waiting += 1;
    }

    /// Whether [`Lookups::take_due`] or [`Lookups::start`] has something to give.
    pub fn ready(&self) -> bool {
        !self.due.is_empty() || self.in_flight.is_none() && !self.turn.is_empty()
    }

    pub fn take_due(&mut self) -> Vec<(Waiter<R>, Frame)> {
        std::mem::take(&mut self.due)
    }

    /// The next read, if none is in flight. Its answer goes to [`Lookups::answered`].
    pub fn start(&mut self) -> Option<Call> {
        if self.in_flight.is_some() {
            return None;
        }
        let life = self.turn.pop_front()?;
        let call = match self.volumes.get(&life) {
            Some(volume) if volume.paged => first_page(&life, volume),
            _ => Call::GetVolume(pb::GetVolumeRequest {
                id: life.name.clone(),
                ..Default::default()
            }),
        };
        self.in_flight = Some(Flight { life, first: 0 });
        Some(call)
    }

    /// The answer to the read in flight. `own` is this store. May give a call that goes on with
    /// the same read.
    pub fn answered(&mut self, now: Instant, own: &RecordRef, answer: Answer) -> Option<Call> {
        let Flight { life, first } = self.in_flight.take()?;
        let volume = self.volumes.get_mut(&life)?;
        // Whether the volume has rows after these.
        let mut more = false;
        let (header, rows) = match answer {
            Answer::GetVolume(pb::GetVolumeResponse {
                volume: Some(mut v),
            }) => {
                let rows = std::mem::take(&mut v.chunks);
                (v, rows)
            }
            Answer::Failed { message, .. } if !volume.paged && message.contains("paged") => {
                volume.paged = true;
                let call = first_page(&life, volume);
                self.in_flight = Some(Flight { life, first: 0 });
                return Some(call);
            }
            Answer::ReadIdentityVolumePage(r) => {
                // Else a wrong answer, or another volume of the name.
                let other = r.header.as_ref().is_some_and(|h| !life.is(h));
                let Some(header) = r.header.filter(|_| !other) else {
                    if other {
                        volume.paused = Some(now + LOOKUP_CACHE_FOR);
                    }
                    self.end(now, life);
                    return None;
                };
                if let Some(wanted) = volume.wanted()
                    && first == 0
                    && wanted > 0
                    && wanted >= r.next_chunk
                    && !r.complete
                {
                    // Only the first page may be read without the revisions that it gives.
                    let call = Call::ReadIdentityVolumePage(page_request(
                        &life.name,
                        life.first_epoch,
                        &life.lid(),
                        wanted,
                        r.header_revision,
                        r.replica_gate_revision,
                    ));
                    self.in_flight = Some(Flight {
                        life,
                        first: wanted,
                    });
                    return Some(call);
                }
                let contiguous = r.chunks.len() <= PAGE_ROWS
                    && (first..).zip(&r.chunks).all(|(i, row)| row.index == i);
                let rows: Option<Vec<_>> = r.chunks.into_iter().map(|row| row.chunk).collect();
                let Some(rows) = rows.filter(|rows| contiguous && !rows.is_empty()) else {
                    self.end(now, life);
                    return None;
                };
                more = !r.complete;
                volume.next = first.saturating_add(rows.len() as u32);
                (header, rows)
            }
            Answer::GetVolume(_)
            | Answer::Failed {
                code: Code::NotFound,
                ..
            } => {
                volume.paused = Some(now + LOOKUP_CACHE_FOR);
                self.end(now, life);
                return None;
            }
            // The volume of that life is gone. Changed revisions are `Aborted` too.
            Answer::Failed {
                code: Code::Aborted,
                message,
            } if message.contains("incarnation changed") => {
                volume.paused = Some(now + LOOKUP_CACHE_FOR);
                self.end(now, life);
                return None;
            }
            _ => {
                self.end(now, life);
                return None;
            }
        };
        if !life.is(&header) {
            volume.paused = Some(now + LOOKUP_CACHE_FOR);
            self.end(now, life);
            return None;
        }
        volume.records.retain(|_, (at, _)| fresh(*at, now));
        let answered = self.due.len();
        // The rows from the first one asked for on are kept too, as far as there is room: a peer
        // that asks for one chunk after the other has not each of them read for it.
        let asked = volume.waiters.iter().map(|w| w.lookup.chunk);
        let asked = asked.filter(|&c| c >= first).min().unwrap_or(first);
        // Older rows give way to newer ones, or a peer that goes on past the room gets no saving.
        let new = rows.len() - (asked - first).min(rows.len() as u32) as usize;
        if volume.records.len() + new > LOOKUP_WAITERS_PER_VOLUME {
            volume.records.clear();
        }
        for waiter in std::mem::take(&mut volume.waiters) {
            let chunk = waiter.lookup.chunk;
            let row = (chunk.checked_sub(first)).and_then(|i| rows.get(i as usize));
            if chunk < first || row.is_none() && more {
                // Another window's: the volume's next turn.
                volume.waiters.push(waiter);
                continue;
            }
            self.waiting -= 1;
            let Some(record) = row.and_then(|row| record_of(own, &header, row)) else {
                continue;
            };
            let frame = not_held(&waiter.lookup, record.clone());
            if volume.records.len() < LOOKUP_WAITERS_PER_VOLUME {
                volume.records.insert(chunk, (now, record));
            }
            self.due.push((waiter, frame));
        }
        let rows = (first..).zip(&rows).skip((asked - first) as usize);
        for (chunk, row) in rows {
            if volume.records.len() >= LOOKUP_WAITERS_PER_VOLUME {
                break;
            }
            if let Some(record) = record_of(own, &header, row) {
                volume.records.insert(chunk, (now, record));
            }
        }
        // Else a peer that asks again at once keeps a read in flight all the time.
        volume.paused = (self.due.len() == answered).then_some(now + LOOKUP_PAUSE);
        if !volume.waiters.is_empty() {
            self.turn.push_back(life);
        }
        None
    }

    /// The volume's read gave no records: its waiters get no answer.
    fn end(&mut self, now: Instant, life: VolumeLife) {
        if let Some(volume) = self.volumes.get_mut(&life) {
            self.waiting -= volume.waiters.len();
            volume.waiters.clear();
            volume.records.clear();
            let paused = volume.paused.filter(|until| now + LOOKUP_PAUSE < *until);
            volume.paused = paused.or(Some(now + LOOKUP_PAUSE));
        }
    }

    #[cfg(test)]
    pub fn is_empty(&self) -> bool {
        self.volumes.is_empty()
    }

    /// Forgets the volumes that nothing waits for and whose last read is too old to answer.
    pub fn prune(&mut self, now: Instant) {
        self.volumes.retain(|_, volume| {
            !volume.waiters.is_empty()
                || volume.paused.is_some_and(|until| now < until)
                || volume.records.values().any(|(at, _)| fresh(*at, now))
        });
    }
}

/// The first page of a volume, with all its rows if one of them is wanted next.
fn first_page<R>(life: &VolumeLife, volume: &Volume<R>) -> Call {
    let mut request = page_request(&life.name, life.first_epoch, &life.lid(), 0, 0, 0);
    if (volume.wanted()).is_some_and(|chunk| chunk as usize >= PAGE_ROWS) {
        request.limit = 1;
    }
    Call::ReadIdentityVolumePage(request)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::replica::SessionRef;
    use flaminio_repl::types::BootstrapId;

    /// Tests route by request id.
    type Test = Lookups<u64>;

    fn life(name: &str) -> VolumeLife {
        VolumeLife {
            name: name.into(),
            first_epoch: 1,
            legacy_incarnation: [0; 16],
        }
    }

    fn own() -> RecordRef {
        RecordRef {
            node: "fl-b".into(),
            store: [2; 16],
        }
    }

    fn session() -> SessionRef {
        SessionRef {
            vol: 1,
            store: [2; 16],
            store_generation: 1,
            first_epoch: 1,
            legacy_incarnation: [0; 16],
            epoch: 7,
            session: 1,
            bootstrap: BootstrapId {
                process_generation: 1,
                connection_id: 1,
                attempt: 1,
            },
        }
    }

    fn ask(l: &mut Test, now: Instant, name: &str, chunk: u32, req: u64) {
        let lookup = Lookup {
            session: session(),
            req,
            chunk,
        };
        l.ask(now, life(name), Waiter { route: req, lookup });
    }

    fn row(nodes: &[(&str, u8)]) -> pb::ChunkMeta {
        let refs: Vec<_> = nodes
            .iter()
            .map(|&(node, store)| pb::ReplicaRef {
                node: node.into(),
                device_uuid: flaminio_format::Uuid([store; 16]).to_string(),
            })
            .collect();
        pb::ChunkMeta {
            isr_ver: 4,
            replica_refs: refs.clone(),
            isr_refs: refs,
            identity_schema: 2,
            ..Default::default()
        }
    }

    fn header(name: &str) -> pb::Volume {
        pb::Volume {
            id: name.into(),
            first_epoch: 1,
            epoch: 7,
            replicas: 2,
            min_isr: 1,
            identity_schema: 2,
            ..Default::default()
        }
    }

    /// Volume `name`: the even chunks have moved from this store to fl-c.
    fn whole(name: &str, chunks: u32) -> Answer {
        let volume = pb::Volume {
            chunks: (0..chunks).map(record).collect(),
            ..header(name)
        };
        Answer::GetVolume(pb::GetVolumeResponse {
            volume: Some(volume),
        })
    }

    fn record(chunk: u32) -> pb::ChunkMeta {
        match chunk % 2 {
            0 => row(&[("fl-a", 1), ("fl-c", 3)]),
            _ => row(&[("fl-a", 1), ("fl-b", 2)]),
        }
    }

    fn failed(code: Code, message: &str) -> Answer {
        Answer::Failed {
            code,
            message: message.into(),
        }
    }

    fn read_name(call: Option<Call>) -> String {
        match call {
            Some(Call::GetVolume(r)) => r.id,
            other => panic!("no read of a volume: {other:?}"),
        }
    }

    /// The requests answered since the last time, with their chunks.
    fn due(l: &mut Test) -> Vec<(u64, u32)> {
        let due = l.take_due().into_iter().map(|(waiter, frame)| {
            let Frame::NotHeld {
                req,
                chunk,
                epoch,
                isr_ver,
                replicas,
                isr,
            } = frame
            else {
                panic!("another frame");
            };
            assert_eq!((waiter.route, epoch, isr_ver), (req, 7, 4));
            assert!(!replicas.contains(&own()) && isr == replicas);
            assert_eq!(replicas[1].node, "fl-c");
            (req, chunk)
        });
        due.collect()
    }

    #[test]
    fn waiters_join_their_volumes_read() {
        let (mut l, now) = (Test::default(), Instant::now());
        ask(&mut l, now, "v", 0, 1);
        assert_eq!(read_name(l.start()), "v");
        ask(&mut l, now, "v", 2, 2);
        ask(&mut l, now, "v", 1, 3);
        ask(&mut l, now, "w", 1, 4);
        assert!(l.start().is_none(), "a second read in flight");
        assert!(l.answered(now, &own(), whole("v", 4)).is_none());
        assert_eq!(due(&mut l), [(1, 0), (2, 2)], "chunk 1 is named here");
        assert_eq!(read_name(l.start()), "w");
        l.answered(now, &own(), whole("w", 4));
        assert!(!l.ready());
        assert_eq!(l.waiting, 0);
    }

    #[test]
    fn a_resend_within_3_s_is_answered_from_the_cache() {
        let (mut l, now) = (Test::default(), Instant::now());
        ask(&mut l, now, "v", 0, 1);
        ask(&mut l, now, "v", 1, 2);
        l.start().unwrap();
        l.answered(now, &own(), whole("v", 4));
        due(&mut l);
        let soon = now + LOOKUP_CACHE_FOR - Duration::from_millis(1);
        ask(&mut l, soon, "v", 0, 3);
        assert_eq!(due(&mut l), [(3, 0)]);
        // So is a chunk read with it, but not one that names this store.
        ask(&mut l, soon, "v", 2, 4);
        assert_eq!(due(&mut l), [(4, 2)]);
        assert!(!l.ready());
        ask(&mut l, now + LOOKUP_CACHE_FOR, "v", 0, 5);
        assert_eq!(due(&mut l), [], "answered from an old read");
        assert_eq!(read_name(l.start()), "v");
        l.answered(now + LOOKUP_CACHE_FOR, &own(), whole("v", 4));
        assert_eq!(due(&mut l), [(5, 0)]);
        ask(&mut l, now + LOOKUP_CACHE_FOR, "v", 1, 6);
        assert_eq!(due(&mut l), []);
        assert_eq!(read_name(l.start()), "v");
    }

    #[test]
    fn the_rows_kept_are_bounded_and_start_at_the_chunk_asked_for() {
        let (mut l, now) = (Test::default(), Instant::now());
        ask(&mut l, now, "v", 1000, 1);
        l.start().unwrap();
        l.answered(now, &own(), whole("v", 4000));
        due(&mut l);
        let kept = &l.volumes[&life("v")].records;
        assert_eq!(kept.len(), LOOKUP_WAITERS_PER_VOLUME);
        assert_eq!(kept.keys().next(), Some(&1000));
    }

    /// A peer that asks again and again for what gets no answer keeps no read in flight.
    #[test]
    fn a_read_that_answers_nothing_pauses_its_volume() {
        for (answer, chunk) in [
            (whole("v", 4), 1),
            (failed(Code::Unavailable, "down"), 0),
            (Answer::ListNodes(Default::default()), 0),
        ] {
            let (mut l, now) = (Test::default(), Instant::now());
            ask(&mut l, now, "v", chunk, 1);
            l.start().unwrap();
            l.answered(now, &own(), answer);
            ask(&mut l, now, "v", chunk, 2);
            assert!(l.start().is_none(), "read again at once");
            l.prune(now);
            ask(&mut l, now, "v", chunk, 3);
            assert!(l.start().is_none(), "forgot the pause");
            ask(&mut l, now, "w", 0, 4);
            assert_eq!(read_name(l.start()), "w");
            l.answered(now, &own(), whole("w", 1));
            ask(&mut l, now + LOOKUP_PAUSE, "v", chunk, 5);
            assert_eq!(read_name(l.start()), "v");
        }
    }

    /// A peer that asks for one chunk after the other, for more of them than are kept.
    #[test]
    fn a_full_cache_makes_room_for_newer_rows() {
        let (mut l, now) = (Test::default(), Instant::now());
        let mut reads = 0;
        for i in 0..1000 {
            ask(&mut l, now, "v", 2 * i, u64::from(i));
            if l.start().is_some() {
                reads += 1;
                l.answered(now, &own(), whole("v", 2000));
            }
            assert_eq!(due(&mut l), [(u64::from(i), 2 * i)]);
            assert!(l.volumes[&life("v")].records.len() <= LOOKUP_WAITERS_PER_VOLUME);
        }
        assert_eq!(reads, 4);
    }

    #[test]
    fn volumes_are_read_in_turn() {
        let (mut l, now) = (Test::default(), Instant::now());
        for (name, req) in [("v", 1), ("w", 2), ("v", 3), ("x", 4)] {
            ask(&mut l, now, name, 0, req);
        }
        let mut order = Vec::new();
        while let Some(call) = l.start() {
            let name = read_name(Some(call));
            if order.len() < 2 {
                // It asks again while others wait: they come first.
                ask(&mut l, now, &name, 1, 9);
            }
            l.answered(now, &own(), whole(&name, 2));
            ask(&mut l, now, "v", 1, 10);
            order.push(name);
            if order.len() == 4 {
                break;
            }
        }
        assert_eq!(order, ["v", "w", "x", "v"]);
    }

    #[test]
    fn waiters_past_the_bounds_drop() {
        let (mut l, now) = (Test::default(), Instant::now());
        for req in 0..LOOKUP_WAITERS_PER_VOLUME as u64 + 50 {
            ask(&mut l, now, "v", 0, req);
        }
        assert_eq!(l.waiting, LOOKUP_WAITERS_PER_VOLUME);
        // One volume does not fill the node's.
        ask(&mut l, now, "w", 0, 1);
        assert_eq!(l.waiting, LOOKUP_WAITERS_PER_VOLUME + 1);
        for i in 0..LOOKUP_WAITERS_MAX as u64 {
            ask(&mut l, now, &format!("x{}", i / 100), 0, i);
        }
        assert_eq!(l.waiting, LOOKUP_WAITERS_MAX);
        while let Some(call) = l.start() {
            let name = read_name(Some(call));
            l.answered(now, &own(), whole(&name, 1));
        }
        assert_eq!(due(&mut l).len(), LOOKUP_WAITERS_MAX);
        assert_eq!(l.waiting, 0);
    }

    /// What waits is a request's name, without its payload.
    #[test]
    fn no_payload_is_held() {
        fn plain<T: Copy>() {}
        plain::<Lookup>();
        assert!(std::mem::size_of::<Lookup>() <= 128);
    }

    #[test]
    fn a_failed_read_drops_its_waiters_and_the_cache() {
        for answer in [
            failed(Code::Unavailable, "down"),
            failed(Code::ResourceExhausted, "metadata queue is full"),
            Answer::ListNodes(Default::default()),
        ] {
            let (mut l, now) = (Test::default(), Instant::now());
            ask(&mut l, now, "v", 0, 1);
            l.start().unwrap();
            l.answered(now, &own(), whole("v", 2));
            due(&mut l);
            ask(&mut l, now, "v", 2, 2);
            l.start().unwrap();
            assert!(l.answered(now, &own(), answer).is_none());
            assert_eq!((due(&mut l), l.waiting), (vec![], 0));
            let now = now + LOOKUP_PAUSE;
            ask(&mut l, now, "v", 0, 3);
            assert_eq!(due(&mut l), []);
            assert_eq!(read_name(l.start()), "v");
        }
    }

    #[test]
    fn a_gone_volume_is_not_read_again_within_3_s() {
        let again = pb::Volume {
            first_epoch: 9,
            chunks: vec![record(0)],
            ..header("v")
        };
        for answer in [
            failed(Code::NotFound, "volume"),
            Answer::GetVolume(pb::GetVolumeResponse { volume: None }),
            // Its name is another volume's now.
            Answer::GetVolume(pb::GetVolumeResponse {
                volume: Some(again),
            }),
        ] {
            let (mut l, now) = (Test::default(), Instant::now());
            ask(&mut l, now, "v", 0, 1);
            l.start().unwrap();
            l.answered(now, &own(), answer);
            ask(&mut l, now, "v", 0, 2);
            assert_eq!((due(&mut l), l.waiting), (vec![], 0));
            assert!(!l.ready(), "read again at once");
            // The new volume of the name has its own reads.
            let other = VolumeLife {
                first_epoch: 9,
                ..life("v")
            };
            let lookup = Lookup {
                session: SessionRef {
                    first_epoch: 9,
                    ..session()
                },
                req: 3,
                chunk: 0,
            };
            l.ask(now, other, Waiter { route: 3, lookup });
            assert_eq!(read_name(l.start()), "v");
            l.answered(now, &own(), failed(Code::Unavailable, "down"));
            ask(&mut l, now + LOOKUP_CACHE_FOR, "v", 0, 4);
            assert!(l.ready());
        }
    }

    #[test]
    fn old_entries_are_pruned() {
        let (mut l, now) = (Test::default(), Instant::now());
        ask(&mut l, now, "answered", 0, 1);
        ask(&mut l, now, "gone", 0, 2);
        ask(&mut l, now, "failed", 0, 3);
        for answer in [
            whole("answered", 1),
            failed(Code::NotFound, "volume"),
            failed(Code::Unavailable, "down"),
        ] {
            l.start().unwrap();
            l.answered(now, &own(), answer);
        }
        ask(&mut l, now, "waiting", 0, 4);
        l.prune(now);
        assert_eq!(l.volumes.len(), 4);
        l.prune(now + LOOKUP_PAUSE);
        assert_eq!(l.volumes.len(), 3, "a failed read left something");
        l.prune(now + LOOKUP_CACHE_FOR);
        assert_eq!(l.volumes.len(), 1);
        assert_eq!(read_name(l.start()), "waiting");
    }

    /// Unusable rows are not passed on.
    #[test]
    fn only_valid_records_are_answered_with() {
        let mut names = row(&[("fl-a", 1), ("fl-c", 3)]);
        names.replica_refs[0].node = "../fl-a".into();
        let mut store = row(&[("fl-a", 1), ("fl-c", 3)]);
        store.replica_refs[1].device_uuid = "3".into();
        let by_name = pb::ChunkMeta {
            replicas: vec!["fl-a".into(), "fl-c".into()],
            isr: vec!["fl-a".into()],
            ..Default::default()
        };
        // Another store of this node: this one is not named.
        let replaced = row(&[("fl-a", 1), ("fl-b", 9)]);
        let (mut l, now) = (Test::default(), Instant::now());
        for chunk in 0..5 {
            ask(&mut l, now, "v", chunk, u64::from(chunk));
        }
        l.start().unwrap();
        let volume = pb::Volume {
            chunks: vec![names, store, by_name, replaced],
            ..header("v")
        };
        let answer = pb::GetVolumeResponse {
            volume: Some(volume),
        };
        l.answered(now, &own(), Answer::GetVolume(answer));
        let answered: Vec<_> = l.take_due().iter().map(|(w, _)| w.route).collect();
        assert_eq!((answered, l.waiting), (vec![3], 0));
        assert!(!l.ready());
    }

    /// The page that `call` asks for, of a volume of `chunks`: its answer, first row and limit.
    fn page(call: Option<Call>, chunks: u32) -> (Answer, u32, u32) {
        let Some(Call::ReadIdentityVolumePage(r)) = call else {
            panic!("no page asked for: {call:?}");
        };
        let revisions = (r.expected_header_revision, r.expected_replica_gate_revision);
        let first = r.next_chunk;
        assert_eq!(revisions, if first == 0 { (0, 0) } else { (5, 6) });
        let end = (first + r.limit).min(chunks);
        let answer = pb::ReadIdentityVolumePageResponse {
            header: Some(header("v")),
            chunks: (first..end)
                .map(|index| pb::IndexedChunk {
                    index,
                    chunk: Some(record(index)),
                })
                .collect(),
            next_chunk: end,
            complete: end == chunks,
            header_revision: 5,
            replica_gate_revision: 6,
        };
        (Answer::ReadIdentityVolumePage(answer), first, r.limit)
    }

    #[test]
    fn a_volume_in_pages_is_read_a_window_a_turn() {
        let (mut l, now) = (Test::default(), Instant::now());
        for (chunk, req) in [(500, 1), (300, 2), (302, 3), (700, 4)] {
            ask(&mut l, now, "v", chunk, req);
        }
        ask(&mut l, now, "w", 0, 5);
        assert_eq!(read_name(l.start()), "v");
        let paged = failed(Code::FailedPrecondition, "paged volume requires pages");
        let call = l.answered(now, &own(), paged);
        let (answer, first, limit) = page(call, 600);
        assert_eq!((first, limit), (0, 1), "only the revisions are needed");
        let call = l.answered(now, &own(), answer);
        let (answer, first, _) = page(call, 600);
        assert_eq!(first, 300);
        assert!(l.answered(now, &own(), answer).is_none());
        assert_eq!(due(&mut l), [(2, 300), (3, 302)]);
        // The other volume first, then the next window, at once in pages.
        assert_eq!(read_name(l.start()), "w");
        l.answered(now, &own(), whole("w", 1));
        due(&mut l);
        // A lower chunk asked for again and again does not keep the others waiting.
        ask(&mut l, now, "v", 4, 6);
        let (answer, _, limit) = page(l.start(), 600);
        assert_eq!(limit, 1);
        let call = l.answered(now, &own(), answer);
        let (answer, first, _) = page(call, 600);
        assert_eq!(first, 500);
        l.answered(now, &own(), answer);
        // Chunk 700 is none of the volume's.
        assert_eq!((due(&mut l), l.waiting), (vec![(1, 500)], 1));
        let (answer, first, limit) = page(l.start(), 600);
        assert_eq!((first, limit), (0, 128));
        assert!(l.answered(now, &own(), answer).is_none());
        assert_eq!((due(&mut l), l.waiting), (vec![(6, 4)], 0));
        assert!(!l.ready());
    }

    /// Only a volume that is gone, not one whose rows changed, is left alone for 3 s.
    #[test]
    fn a_volume_in_pages_whose_life_ended_is_gone() {
        let other = pb::ReadIdentityVolumePageResponse {
            header: Some(pb::Volume {
                first_epoch: 9,
                ..header("v")
            }),
            ..Default::default()
        };
        for (answer, gone) in [
            (Answer::ReadIdentityVolumePage(other), true),
            (failed(Code::Aborted, "incarnation changed"), true),
            (failed(Code::Aborted, "page predicates changed"), false),
        ] {
            let (mut l, now) = (Test::default(), Instant::now());
            ask(&mut l, now, "v", 0, 1);
            l.start().unwrap();
            let paged = failed(Code::FailedPrecondition, "paged volume");
            assert!(l.answered(now, &own(), paged).is_some());
            assert!(l.answered(now, &own(), answer).is_none());
            assert_eq!(l.waiting, 0);
            ask(&mut l, now + LOOKUP_PAUSE, "v", 0, 2);
            assert_eq!(l.ready(), !gone);
            ask(&mut l, now + LOOKUP_CACHE_FOR, "v", 0, 3);
            assert!(l.ready());
        }
    }

    #[test]
    fn a_wrong_page_ends_the_read() {
        type Break = fn(&mut pb::ReadIdentityVolumePageResponse);
        let breaks: [Break; 4] = [
            |r| r.chunks[1].index = 7,
            |r| r.chunks[1].chunk = None,
            |r| r.chunks.clear(),
            |r| r.header.as_mut().unwrap().first_epoch = 9,
        ];
        for wrong in breaks {
            let (mut l, now) = (Test::default(), Instant::now());
            ask(&mut l, now, "v", 2, 1);
            l.start().unwrap();
            let paged = failed(Code::FailedPrecondition, "paged volume");
            let call = l.answered(now, &own(), paged);
            let (Answer::ReadIdentityVolumePage(mut r), ..) = page(call, 600) else {
                unreachable!()
            };
            wrong(&mut r);
            let answer = Answer::ReadIdentityVolumePage(r);
            assert!(l.answered(now, &own(), answer).is_none());
            assert_eq!((due(&mut l), l.waiting), (vec![], 0));
            assert!(!l.ready());
        }
    }
}
