//! Tests of the scrub pass. In the crate, not under `tests/`: they inject bugs the crate must not
//! offer, and look at the map.

use std::collections::{BTreeMap, BTreeSet, HashMap};

use flaminio_format::Uuid;
use flaminio_format::checksum::block_checksums;
use flaminio_format::consts::MIB;
use flaminio_format::layout::LayoutParams;
use flaminio_format::mkfs::FormatOptions;
use proptest::prelude::*;
use proptest::test_runner::{RngAlgorithm, TestError, TestRng, TestRunner};

use super::*;
use crate::{Allocation, DeferredDevice, MemDevice, Started, StoreConfig, WriteReq};

/// Bugs a test must catch (docs/issues/46, S3).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Bug {
    /// Reports a mismatch at its first read.
    ReportFirstMismatch,
    /// Takes no notice of records applied during a read.
    IgnoreMarks,
}

const BLOCK: u64 = BLOCK_SIZE_U64;
const CHUNK: u64 = MIB;
const KIB: u32 = 1024;

fn key(index: u64) -> ChunkKey {
    ChunkKey {
        volume: Uuid([0xAA; 16]),
        index,
    }
}

/// `n` blocks no other write id has.
fn data(id: u32, n: u64) -> Vec<u8> {
    (0..n)
        .flat_map(|b| {
            let mut block = vec![id as u8; BLOCK_SIZE];
            block[..4].copy_from_slice(&id.to_le_bytes());
            block[4..12].copy_from_slice(&b.to_le_bytes());
            block
        })
        .collect()
}

fn formatted(cluster_size: u32) -> MemDevice {
    let dev = MemDevice::new(256 * MIB);
    let options = FormatOptions {
        disk_uuid: Uuid([1; 16]),
        cluster_uuid: Uuid([2; 16]),
        format_nonce: 0x5EED,
        created_unix_secs: 0,
        layout: LayoutParams {
            journal_size: Some(4 * MIB),
            cluster_size,
        },
        label: String::new(),
    };
    Store::format(&dev, &options).unwrap();
    dev
}

/// First fit reuses a freed cluster as soon as it may.
fn config() -> StoreConfig {
    StoreConfig {
        allocation: Allocation::FirstFit,
        ..StoreConfig::default()
    }
}

/// A store with an empty chunk 0.
fn store(cluster_size: u32) -> Store<MemDevice> {
    let mut s = Store::open(formatted(cluster_size), config()).unwrap();
    s.create_chunk(key(0), CHUNK, CHUNK, 1).unwrap();
    s
}

/// Writes `n` blocks of write `id` from block `first` of a chunk.
fn write<D: BlockDevice>(s: &mut Store<D>, chunk: u64, first: u64, n: u64, id: u32) {
    s.write(key(chunk), first * BLOCK, &data(id, n), u64::from(id), 1)
        .unwrap();
}

/// A block's place in the maps: slot, incarnation, layer, cluster, block of the cluster.
type Pos = (u32, u64, usize, u64, usize);

fn pos(at: &ClusterRef, block: usize) -> Pos {
    let c = at.chunk;
    (c.slot, c.incarnation, at.layer, at.cluster, block)
}

/// Every stored block, with its physical cluster and checksum, from the maps alone.
fn stored<D: BlockDevice>(s: &Store<D>) -> BTreeMap<Pos, (u64, u32)> {
    let mut out = BTreeMap::new();
    for (slot, chunk) in s.state.chunks.iter().enumerate() {
        for (l, layer) in chunk.iter().flat_map(|c| c.layers.iter().enumerate()) {
            for mp in layer
                .table
                .iter()
                .flat_map(|t| t.map_pages.iter().flatten())
            {
                for e in 0..mp.page.len() {
                    if let Phys::Cluster(q) = mp.page.phys(e) {
                        let x = u64::from(mp.page.first_cluster) + e as u64;
                        for (b, &csum) in mp.page.csums(e).iter().enumerate() {
                            let at = (slot as u32, s.state.incarnations[slot], l, x, b);
                            out.insert(at, (q, csum));
                        }
                    }
                }
            }
        }
    }
    out
}

/// The physical cluster of the first stored block.
fn first_cluster<D: BlockDevice>(s: &Store<D>) -> u64 {
    stored(s).pop_first().unwrap().1.0
}

fn read<D: BlockDevice>(s: &Store<D>, t: &ScrubTicket) -> io::Result<Vec<u32>> {
    let mut buf = vec![0; t.len];
    s.device().read_at(t.device_offset, &mut buf)?;
    Ok(block_checksums(&buf))
}

/// The next ticket. Panics if there is nothing to read.
fn ticket<D: BlockDevice>(s: &mut Store<D>, c: &mut ScrubCursor) -> ScrubTicket {
    match s.next_scrub(c).unwrap() {
        ScrubNext::Read(t) => t,
        other => panic!("no ticket but {other:?}"),
    }
}

/// Runs the pass to its end, reading through `reader`: the tickets' device ranges in order, and
/// the sum of the results.
fn drain<D: BlockDevice>(
    s: &mut Store<D>,
    c: &mut ScrubCursor,
    mut reader: impl FnMut(&mut Store<D>, &ScrubTicket) -> io::Result<Vec<u32>>,
) -> (Vec<(u64, usize)>, ScrubResult) {
    let (mut reads, mut sum) = (Vec::new(), ScrubResult::default());
    loop {
        match s.next_scrub(c).unwrap() {
            ScrubNext::Read(t) => {
                reads.push((t.device_offset, t.len));
                let crcs = reader(s, &t);
                let r = s.finish_scrub(c, t, &crcs).unwrap();
                sum.checked += r.checked;
                sum.skipped += r.skipped;
                sum.findings.extend(r.findings);
            }
            ScrubNext::Skipped => sum.skipped += 1,
            ScrubNext::Later => {}
            ScrubNext::Done => return (reads, sum),
        }
    }
}

/// Overwrites a block on the device, beneath the store.
fn damage<D: BlockDevice>(s: &Store<D>, device_offset: u64) {
    s.device()
        .write_at(device_offset, &data(0xDEAD, 1))
        .unwrap();
}

/// The device offset of a stored block of chunk 0's cluster `x`, in layer `layer`.
fn offset_of<D: BlockDevice>(s: &Store<D>, layer: usize, x: u64, block: u64) -> u64 {
    let slot = s.state.slot_of(key(0)).unwrap();
    let found = stored(s)
        .into_iter()
        .find(|((sl, _, l, c, _), _)| (*sl, *l, *c) == (slot, layer, x));
    s.state.layout.data_cluster_offset(found.unwrap().1.0) + block * BLOCK
}

fn finding(layer: usize, block: u64, kind: ScrubFindingKind) -> ScrubFinding {
    ScrubFinding {
        key: key(0),
        layer,
        block,
        kind,
    }
}

#[test]
fn a_pass_checks_each_stored_block_once_and_nothing_else() {
    for cluster_size in [16 * KIB, 64 * KIB, 256 * KIB] {
        let cpc = u64::from(cluster_size) / BLOCK;
        let mut s = store(cluster_size);
        // Chunk 0: three layers. The top one hides a cluster below it with a write, another
        // with zeros, and has one of its own.
        write(&mut s, 0, 0, 3 * cpc, 1);
        s.snapshot(key(0), 1, 1).unwrap();
        s.snapshot(key(0), 2, 1).unwrap();
        write(&mut s, 0, 0, 1, 2);
        s.discard(key(0), cpc * BLOCK, cpc * BLOCK, 1).unwrap();
        write(&mut s, 0, 3 * cpc + 1, 1, 3);
        // Chunk 1: holes, a discarded cluster, and a fence above every writer.
        s.create_chunk(key(1), CHUNK, CHUNK, 1).unwrap();
        write(&mut s, 1, 0, cpc, 4);
        write(&mut s, 1, 2 * cpc, cpc, 5);
        s.discard(key(1), 0, cpc * BLOCK, 1).unwrap();
        // Chunk 2: gone, its data still on the medium.
        s.create_chunk(key(2), CHUNK, CHUNK, 1).unwrap();
        write(&mut s, 2, 0, cpc, 6);
        s.delete_chunk(key(2), 1).unwrap();
        s.fence(key(0).volume, 99).unwrap();

        let map = stored(&s);
        assert_eq!(map.len() as u64, (3 + 2 + 1) * cpc);
        let mut cursor = s.start_scrub().unwrap();
        assert_eq!(cursor.blocks_left(), map.len() as u64);
        let (reads, sum) = drain(&mut s, &mut cursor, |s, t| read(s, t));
        assert_eq!(cursor.blocks_left(), 0);
        assert_eq!(sum.checked, map.len() as u64);
        assert_eq!((sum.skipped, &sum.findings[..]), (0, &[][..]));

        let expected: BTreeSet<u64> = map
            .iter()
            .map(|(p, (q, _))| s.state.layout.data_cluster_offset(*q) + p.4 as u64 * BLOCK)
            .collect();
        let mut seen = BTreeSet::new();
        for (offset, len) in reads {
            assert!(len <= 64 << 10);
            for o in (offset..offset + len as u64).step_by(BLOCK_SIZE) {
                assert!(seen.insert(o), "block at {o} read twice");
            }
        }
        assert_eq!(seen, expected);
        assert!(matches!(s.next_scrub(&mut cursor), Ok(ScrubNext::Done)));
    }
}

#[test]
fn chunks_and_layers_created_during_a_pass_are_passed_over() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    s.create_chunk(key(1), CHUNK, CHUNK, 1).unwrap();
    write(&mut s, 1, 0, 16, 2);
    let mut cursor = s.start_scrub().unwrap();
    // A layer and a chunk more, and chunk 1 created again in its slot, under the same key.
    s.snapshot(key(0), 1, 1).unwrap();
    write(&mut s, 0, 16, 16, 3);
    s.create_chunk(key(2), CHUNK, CHUNK, 1).unwrap();
    write(&mut s, 2, 0, 16, 4);
    let slot = s.state.slot_of(key(1)).unwrap();
    s.delete_chunk(key(1), 1).unwrap();
    s.create_chunk(key(1), CHUNK, CHUNK, 1).unwrap();
    assert_eq!(s.state.slot_of(key(1)).unwrap(), slot);
    write(&mut s, 1, 0, 16, 5);

    let first = offset_of(&s, 0, 0, 0);
    let (reads, sum) = drain(&mut s, &mut cursor, |s, t| read(s, t));
    assert_eq!(reads, [(first, 64 << 10)]);
    assert_eq!((sum.checked, sum.skipped), (16, 0));
}

#[test]
fn a_sparse_map_is_walked_in_bounded_steps() {
    let mut s = Store::open(formatted(64 * KIB), config()).unwrap();
    let size = 512 * MIB;
    s.create_chunk(key(0), size, size, 1).unwrap();
    s.snapshot(key(0), 1, 1).unwrap();
    // Zero entries: each must be looked at.
    s.discard(key(0), 0, size, 1).unwrap();
    write(&mut s, 0, size / BLOCK - 16, 16, 1);
    let entries = (size / s.cluster_size()) as usize;

    let mut cursor = s.start_scrub().unwrap();
    let mut calls = 1;
    while let ScrubNext::Later = s.next_scrub(&mut cursor).unwrap() {
        calls += 1;
    }
    assert!(s.state.watch.is_some(), "the last call found the data");
    // One look more than entries, at the empty lower layer; 4,096 a call.
    assert_eq!((entries, calls), (8192, 3));
}

#[test]
fn data_behind_absent_map_pages_is_checked() {
    let mut s = Store::open(formatted(64 * KIB), config()).unwrap();
    let size = 512 * MIB;
    s.create_chunk(key(0), size, size, 1).unwrap();
    write(&mut s, 0, size / BLOCK - 16, 16, 1);
    let slot = s.state.slot_of(key(0)).unwrap() as usize;
    let layer = &s.state.chunks[slot].as_ref().unwrap().layers[0];
    assert!(layer.table.as_ref().unwrap().map_pages[0].is_none());
    let mut cursor = s.start_scrub().unwrap();
    let (_, sum) = drain(&mut s, &mut cursor, |s, t| read(s, t));
    assert_eq!((sum.checked, sum.skipped), (16, 0));
}

#[test]
fn a_cluster_unmapped_between_two_of_its_reads_does_not_shift_the_next() {
    let mut s = store(256 * KIB);
    write(&mut s, 0, 0, 128, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let crcs = read(&s, &t);
    s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    s.discard(key(0), 0, 64 * BLOCK, 1).unwrap();
    let (_, sum) = drain(&mut s, &mut cursor, |s, t| read(s, t));
    assert_eq!((sum.checked, sum.skipped), (64, 0));
}

/// Damage with valid checksums: opening a store does not look for it, `fsck` does.
#[test]
fn a_cluster_named_twice_does_not_fail_the_start_of_a_pass() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    s.state.pending_data.extend([first_cluster(&s); 2]);
    assert_eq!(s.start_scrub().unwrap().blocks_left(), 0);
}

#[test]
fn one_ticket_is_out_at_a_time() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 32, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    assert!(matches!(s.next_scrub(&mut cursor), Ok(ScrubNext::Later)));
    // Nor does another pass get one, until the stopped one's is back.
    let mut other = s.start_scrub().unwrap();
    assert!(matches!(s.next_scrub(&mut other), Ok(ScrubNext::Later)));
    let crcs = read(&s, &t);
    s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    let _ = ticket(&mut s, &mut other);
}

/// Applies `change` while the first ticket is out, and returns how many of its blocks are then
/// skipped. Every other one is checked.
fn skipped_by(s: &mut Store<MemDevice>, change: impl FnOnce(&mut Store<MemDevice>)) -> u64 {
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(s, &mut cursor);
    let blocks = t.csums.len() as u64;
    let before = read(s, &t);
    change(s);
    let r = s.finish_scrub(&mut cursor, t, &before).unwrap();
    assert_eq!((r.checked + r.skipped, r.findings.len()), (blocks, 0));
    r.skipped
}

#[test]
fn a_record_marks_only_the_blocks_it_covers() {
    type Change = fn(&mut Store<MemDevice>);
    let cases: [(&str, u64, Change); 11] = [
        ("in place", 2, |s| write(s, 0, 3, 2, 9)),
        ("in place, the last block", 1, |s| write(s, 0, 15, 1, 9)),
        ("in place, the next cluster", 0, |s| write(s, 0, 16, 1, 9)),
        ("redirected", 16, |s| write(s, 0, 0, 16, 9)),
        ("redirected, with its neighbours", 16, |s| {
            write(s, 0, 0, 48, 9)
        }),
        ("redirected, the next cluster", 0, |s| {
            write(s, 0, 16, 16, 9)
        }),
        ("another chunk", 0, |s| write(s, 1, 0, 16, 9)),
        ("discard", 16, |s| {
            s.discard(key(0), 0, 32 * BLOCK, 1).unwrap()
        }),
        ("discard, the next cluster", 0, |s| {
            s.discard(key(0), 16 * BLOCK, 16 * BLOCK, 1).unwrap()
        }),
        ("delete", 16, |s| s.delete_chunk(key(0), 1).unwrap()),
        ("fence, layer, checkpoint", 0, |s| {
            s.fence(key(0).volume, 2).unwrap();
            s.snapshot(key(0), 1, 2).unwrap();
            s.checkpoint().unwrap();
        }),
    ];
    for (what, expected, change) in cases {
        let mut s = store(64 * KIB);
        s.create_chunk(key(1), CHUNK, CHUNK, 1).unwrap();
        write(&mut s, 0, 0, 48, 1);
        write(&mut s, 1, 0, 16, 2);
        assert_eq!(skipped_by(&mut s, change), expected, "{what}");
    }

    // A lower layer changes only with its chunk.
    let lower = || {
        let mut s = store(64 * KIB);
        write(&mut s, 0, 0, 16, 1);
        s.snapshot(key(0), 1, 1).unwrap();
        write(&mut s, 0, 0, 16, 2);
        s
    };
    let writes = |s: &mut Store<MemDevice>| {
        write(s, 0, 0, 1, 3);
        write(s, 0, 0, 16, 4);
        s.discard(key(0), 0, 16 * BLOCK, 1).unwrap();
    };
    assert_eq!(skipped_by(&mut lower(), writes), 0);
    let delete = |s: &mut Store<MemDevice>| s.delete_chunk(key(0), 1).unwrap();
    assert_eq!(skipped_by(&mut lower(), delete), 16);

    // A cluster of several tickets: the second one's blocks are 16 to 31.
    let mut s = store(256 * KIB);
    write(&mut s, 0, 0, 64, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let crcs = read(&s, &t);
    s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    let t = ticket(&mut s, &mut cursor);
    let crcs = read(&s, &t);
    write(&mut s, 0, 3, 1, 2);
    write(&mut s, 0, 14, 4, 3);
    let r = s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    assert_eq!((r.checked, r.skipped), (14, 2));
}

#[test]
fn an_unreadable_block_is_found_and_the_others_are_checked() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 32, 1);
    let bad = offset_of(&s, 0, 0, 5);
    let mut cursor = s.start_scrub().unwrap();
    let (reads, sum) = drain(&mut s, &mut cursor, |s, t| {
        if (t.device_offset..t.device_offset + t.len as u64).contains(&bad) {
            return Err(io::Error::other("bad sector"));
        }
        read(s, t)
    });
    assert_eq!((sum.checked, sum.skipped), (31, 0));
    assert_eq!(sum.findings, [finding(0, 5, ScrubFindingKind::Unreadable)]);
    assert_eq!(reads.len(), 2 + 16);
    assert!(!s.is_poisoned());
    write(&mut s, 0, 0, 1, 2);
}

/// Runs a pass over one cluster whose block 5 is read with these outcomes in turn: `Ok(true)`
/// matches, `Ok(false)` does not, `Err` fails. Then the outcomes must be used up.
fn pass_with(outcomes: &[Result<bool, ()>]) -> ScrubResult {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let block = offset_of(&s, 0, 0, 5);
    let mut cursor = s.start_scrub().unwrap();
    let mut left = outcomes.iter();
    let (_, sum) = drain(&mut s, &mut cursor, |s, t| {
        let mut crcs = read(s, t)?;
        if (t.device_offset..t.device_offset + t.len as u64).contains(&block) {
            match left.next().expect("no more reads of the block") {
                Ok(true) => {}
                Ok(false) => crcs[((block - t.device_offset) / BLOCK) as usize] ^= 1,
                Err(()) => return Err(io::Error::other("read error")),
            }
        }
        Ok(crcs)
    });
    assert_eq!(left.next(), None, "every read happened");
    assert_eq!(sum.checked + sum.findings.len() as u64, 16);
    sum
}

#[test]
fn a_block_is_read_at_most_three_times() {
    use ScrubFindingKind::{Mismatch, Unreadable};
    let (good, bad, fails) = (Ok(true), Ok(false), Err(()));
    assert_eq!(pass_with(&[good]).findings, []);
    assert_eq!(pass_with(&[bad, good]).findings, [], "a transient mismatch");
    assert_eq!(pass_with(&[fails, good]).findings, [], "a transient error");
    assert_eq!(pass_with(&[fails, bad, good]).findings, []);
    let mismatch = [finding(0, 5, Mismatch)];
    let unreadable = [finding(0, 5, Unreadable)];
    assert_eq!(pass_with(&[bad, bad]).findings, mismatch);
    assert_eq!(pass_with(&[fails, bad, bad]).findings, mismatch);
    assert_eq!(pass_with(&[fails, fails]).findings, unreadable);
    assert_eq!(pass_with(&[bad, fails]).findings, unreadable);
    assert_eq!(pass_with(&[fails, bad, fails]).findings, unreadable);
}

#[test]
fn a_block_deleted_while_its_read_fails_is_skipped() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let fails = || Err(io::Error::other("read error"));
    let t = ticket(&mut s, &mut cursor);
    s.finish_scrub(&mut cursor, t, &fails()).unwrap();
    let t = ticket(&mut s, &mut cursor);
    assert_eq!(t.len, BLOCK_SIZE);
    s.delete_chunk(key(0), 1).unwrap();
    let r = s.finish_scrub(&mut cursor, t, &fails()).unwrap();
    assert_eq!((r.skipped, &r.findings[..]), (1, &[][..]));
}

#[test]
fn a_wrong_number_of_checksums_is_a_failed_read() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let mut crcs = read(&s, &t).unwrap();
    crcs.pop();
    let r = s.finish_scrub(&mut cursor, t, &Ok(crcs)).unwrap();
    assert_eq!(r, ScrubResult::default(), "nothing decided");
    let (reads, sum) = drain(&mut s, &mut cursor, |s, t| read(s, t));
    assert_eq!((reads.len(), sum.checked), (16, 16));
}

#[test]
fn a_damaged_block_under_writes_to_the_rest_is_reported() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 64, 1);
    damage(&s, offset_of(&s, 0, 1, 5));
    let mut cursor = s.start_scrub().unwrap();
    let mut id = 1;
    let (reads, sum) = drain(&mut s, &mut cursor, |s, t| {
        // In place, on both sides of the damaged block, and redirected, elsewhere.
        for (first, n) in [(16, 5), (22, 10), (0, 16), (32, 16)] {
            id += 1;
            write(s, 0, first, n, id);
        }
        read(s, t)
    });
    assert_eq!(
        sum.findings,
        [finding(0, 16 + 5, ScrubFindingKind::Mismatch)]
    );
    assert_eq!(reads.len(), 4 + 1);
}

#[test]
fn a_block_changed_between_its_two_reads_is_skipped_unread() {
    type Change = fn(&mut Store<MemDevice>);
    let changes: [(&str, Change); 4] = [
        ("in place", |s| write(s, 0, 5, 1, 2)),
        ("redirected, the same data", |s| write(s, 0, 0, 16, 1)),
        ("discard", |s| s.discard(key(0), 0, 16 * BLOCK, 1).unwrap()),
        // First fit gives the new chunk the slot and the cluster of the old one, and the data
        // is the same: only the incarnation tells them apart.
        ("created again", |s| {
            let entry = |s: &Store<MemDevice>| {
                let (p, e) = stored(s).pop_first().unwrap();
                (p.0, e)
            };
            let before = entry(s);
            s.delete_chunk(key(0), 1).unwrap();
            s.checkpoint().unwrap();
            s.create_chunk(key(0), CHUNK, CHUNK, 1).unwrap();
            write(s, 0, 0, 16, 1);
            assert_eq!(entry(s), before);
        }),
    ];
    for (what, change) in changes {
        let mut s = store(64 * KIB);
        write(&mut s, 0, 0, 16, 1);
        damage(&s, offset_of(&s, 0, 0, 5));
        let mut cursor = s.start_scrub().unwrap();
        let t = ticket(&mut s, &mut cursor);
        let crcs = read(&s, &t);
        let r = s.finish_scrub(&mut cursor, t, &crcs).unwrap();
        assert_eq!((r.checked, r.skipped, r.findings.len()), (15, 0, 0));
        change(&mut s);
        let next = s.next_scrub(&mut cursor).unwrap();
        assert!(matches!(next, ScrubNext::Skipped), "{what}: {next:?}");
        assert_eq!(s.state.pinned().into_iter().flatten().next(), None);
        assert!(matches!(s.next_scrub(&mut cursor), Ok(ScrubNext::Done)));
    }
}

/// Block 0 written A, B, A, B: the first B inside the first read, A again between the reads, the
/// second B inside the second read. Both reads see B where the map held A.
fn written_during_each_read(bug: Option<Bug>) -> ScrubResult {
    let (a, b) = (1, 2);
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, a);
    let mut cursor = s.start_scrub().unwrap();
    cursor.bug = bug;
    let mut sum = ScrubResult::default();
    loop {
        match s.next_scrub(&mut cursor).unwrap() {
            ScrubNext::Read(t) => {
                write(&mut s, 0, 0, 1, b);
                let crcs = read(&s, &t);
                let r = s.finish_scrub(&mut cursor, t, &crcs).unwrap();
                write(&mut s, 0, 0, 1, a);
                sum.checked += r.checked;
                sum.skipped += r.skipped;
                sum.findings.extend(r.findings);
            }
            ScrubNext::Done => return sum,
            other => panic!("{other:?}"),
        }
    }
}

#[test]
fn a_block_written_during_each_of_its_reads_is_skipped() {
    let sum = written_during_each_read(None);
    assert_eq!((sum.checked, sum.skipped), (15, 1));
    assert_eq!(sum.findings, []);
    let buggy = written_during_each_read(Some(Bug::IgnoreMarks));
    assert_eq!(
        buggy.findings,
        [finding(0, 0, ScrubFindingKind::Mismatch)],
        "the schedule catches a pass that ignores the marks"
    );
}

#[test]
fn a_store_poisoned_during_a_read_fails_the_pass() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    // Block 5 is damaged, and read once before the store fails.
    damage(&s, offset_of(&s, 0, 0, 5));
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let crcs = read(&s, &t);
    s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    let t = ticket(&mut s, &mut cursor);
    let crcs = read(&s, &t);
    // The journal batch and its flush succeed; the write in place does not.
    s.device().fail_after(Some(2));
    let e = s.write(key(0), 0, &data(2, 1), 2, 1).unwrap_err();
    assert!(matches!(e, StoreError::Io(_)));
    let entry = stored(&s).pop_first().unwrap().1;
    assert_eq!(entry.1, block_checksums(&data(2, 1))[0], "applied");
    let r = s.finish_scrub(&mut cursor, t, &crcs);
    assert!(matches!(r, Err(StoreError::Poisoned)), "{r:?}");
    assert!(s.state.watch.is_none());
    let next = s.next_scrub(&mut cursor);
    assert!(matches!(next, Err(StoreError::Poisoned)), "{next:?}");
    assert!(s.start_scrub().is_err());
}

/// Rewrites chunk 0's first cluster and checkpoints: its old cluster is free on disk.
fn free_first_cluster(s: &mut Store<MemDevice>, id: u32) {
    write(s, 0, 0, 16, id);
    s.checkpoint().unwrap();
}

#[test]
fn a_pinned_cluster_is_not_reused_and_no_other_is_held() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let pinned = s.state.pinned()[0].unwrap();
    let free = s.state.data.free();
    for id in 2..20 {
        free_first_cluster(&mut s, id);
        assert!(!s.state.data.get(pinned), "free on disk");
        assert_ne!(first_cluster(&s), pinned);
        assert_eq!(s.state.data.free(), free - 1, "the others came back");
        assert_eq!(s.stats().data_quarantined, 0, "a pass changes no report");
    }
    // The old data is still there to be read.
    let crcs = read(&s, &t);
    assert_eq!(crcs.as_ref().unwrap(), &t.csums);
    let r = s.finish_scrub(&mut cursor, t, &crcs).unwrap();
    assert_eq!(r.skipped, 16);
    write(&mut s, 0, 0, 16, 20);
    assert_eq!(first_cluster(&s), pinned, "first fit");
}

#[test]
fn a_dropped_pin_does_not_end_a_client_reads_quarantine() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let pinned = s.state.pinned()[0].unwrap();
    let mut buf = vec![0; 16 * BLOCK_SIZE];
    let plan = s.plan_read(key(0), 0, &mut buf, 1).unwrap();
    free_first_cluster(&mut s, 2);
    assert_eq!(s.stats().data_quarantined, 1, "pinned and quarantined");
    s.finish_scrub(&mut cursor, t, &Err(io::Error::other("stopped")))
        .unwrap();
    for id in 3..6 {
        write(&mut s, 0, 0, 16, id);
        assert_ne!(first_cluster(&s), pinned);
        assert_eq!(s.stats().data_quarantined, 1);
    }
    s.finish_read(plan);
    write(&mut s, 0, 0, 16, 6);
    assert_eq!(first_cluster(&s), pinned);
}

#[test]
fn a_client_reads_end_does_not_drop_the_pin() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let _t = ticket(&mut s, &mut cursor);
    let pinned = s.state.pinned()[0].unwrap();
    let mut buf = vec![0; 16 * BLOCK_SIZE];
    let plan = s.plan_read(key(0), 0, &mut buf, 1).unwrap();
    free_first_cluster(&mut s, 2);
    free_first_cluster(&mut s, 3);
    assert_eq!(s.stats().data_quarantined, 2);
    s.finish_read(plan);
    for id in 4..8 {
        write(&mut s, 0, 0, 16, id);
        assert_ne!(first_cluster(&s), pinned);
        assert_eq!(s.stats().data_quarantined, 0);
    }
}

#[cfg(feature = "lab-tools")]
mod lease;

#[test]
fn debug_output_has_no_checksum() {
    let mut s = store(64 * KIB);
    write(&mut s, 0, 0, 16, 1);
    let mut cursor = s.start_scrub().unwrap();
    let t = ticket(&mut s, &mut cursor);
    let csum = t.csums[0].to_string();
    let text = format!("{:?}", ScrubNext::Read(t));
    assert!(text.contains("device_offset"), "{text}");
    assert!(!text.contains(&csum), "{text}");
}

// -------------------------------------------------------------------------------------------
// Random changes racing a pass.

const CHUNKS: u64 = 3;
const CHUNK_BLOCKS: u64 = CHUNK / BLOCK;

#[derive(Debug, Clone)]
enum Op {
    /// Durable when it returns.
    Write(u64, u64, u64),
    /// Started, or staged behind the commit in flight, and left there.
    Start(u64, u64, u64),
    /// Lands the oldest commit in flight.
    Land,
    Launch,
    Coalesce,
    Discard(u64, u64, u64),
    /// Deletes the chunk, or creates it if there is none.
    DeleteOrCreate(u64),
    Snapshot(u64),
    Checkpoint,
    /// Plans a client read, or ends the one planned.
    ClientRead(u64),
    Scrub(Scrub),
}

/// One step of the pass: gets a ticket, or ends the one that is out.
#[derive(Debug, Clone)]
struct Scrub {
    /// Two bits a block: whether the read saw it as it was when the ticket was given, as it is
    /// now, or torn between the two.
    when: u32,
    /// Blocks whose first read comes back wrong, once.
    glitch: u16,
    /// The ticket's read fails, if it is a first one.
    fail: bool,
}

fn change() -> impl Strategy<Value = Op> {
    // Whole clusters of 64 KiB, or a few blocks.
    let range = prop_oneof![
        (0..CHUNK_BLOCKS / 16, 1..4u64).prop_map(|(c, n)| (c * 16, n * 16)),
        (0..CHUNK_BLOCKS, 1..20u64),
    ]
    .prop_map(|(first, n)| (first, n.min(CHUNK_BLOCKS - first)));
    let at = (0..CHUNKS, range);
    prop_oneof![
        4 => at.clone().prop_map(|(c, (b, n))| Op::Write(c, b, n)),
        6 => at.clone().prop_map(|(c, (b, n))| Op::Start(c, b, n)),
        4 => Just(Op::Land),
        1 => Just(Op::Launch),
        1 => Just(Op::Coalesce),
        2 => at.prop_map(|(c, (b, n))| Op::Discard(c, b, n)),
        1 => (0..CHUNKS).prop_map(Op::DeleteOrCreate),
        1 => (0..CHUNKS).prop_map(Op::Snapshot),
        2 => Just(Op::Checkpoint),
        1 => (0..CHUNKS).prop_map(Op::ClientRead),
    ]
}

fn scrub() -> impl Strategy<Value = Scrub> {
    let glitch = prop_oneof![9 => Just(0), 1 => any::<u16>()];
    (any::<u32>(), glitch, prop::bool::weighted(0.1)).prop_map(|(when, glitch, fail)| Scrub {
        when,
        glitch,
        fail,
    })
}

#[derive(Debug, Clone)]
struct Case {
    cluster_size: u32,
    pipelined: bool,
    coalesce: bool,
    before: Vec<Op>,
    /// Which stored blocks to damage before the pass, as fractions of all.
    damage: Vec<f64>,
    during: Vec<Op>,
    /// How the reads go once `during` is over, over and over.
    after: Vec<Scrub>,
}

fn case() -> impl Strategy<Value = Case> {
    let during = prop_oneof![1 => change(), 1 => scrub().prop_map(Op::Scrub)];
    (
        prop::sample::select(vec![16 * KIB, 64 * KIB, 256 * KIB]),
        any::<bool>(),
        any::<bool>(),
        prop::collection::vec(change(), 5..40),
        prop_oneof![Just(vec![]), prop::collection::vec(0.0..1.0f64, 1..6)],
        prop::collection::vec(during, 1..160),
        prop::collection::vec(scrub(), 1..5),
    )
        .prop_map(
            |(cluster_size, pipelined, coalesce, before, damage, during, after)| Case {
                cluster_size,
                pipelined,
                coalesce,
                before,
                damage,
                during,
                after,
            },
        )
}

/// A pass over a store that changes, and what is known about it.
struct Race {
    s: Store<DeferredDevice>,
    id: u32,
    client_read: Option<crate::ReadPlan>,
    cursor: Option<ScrubCursor>,
    /// The ticket out, the blocks it reads as they were then, and whether its cluster was still
    /// allocated at the last look.
    out: Option<(ScrubTicket, Vec<u8>, bool)>,
    /// How often each block was read.
    reads: HashMap<Pos, u32>,
    /// Per read or skip: the blocks, and how many of them were skipped.
    skips: Vec<(Vec<Pos>, u64)>,
    /// What was damaged, with the entry it had.
    damaged: BTreeMap<Pos, (u64, u32)>,
    found: BTreeSet<Pos>,
    decided: u64,
    done: bool,
    /// The blocks stored at the start whose entry was the same after every change since. The
    /// entry at the end alone does not tell: a block of zeros can be discarded and come back to
    /// the same cluster.
    stable: BTreeMap<Pos, (u64, u32)>,
}

impl Race {
    /// A change of the store. A request may fail on its own (no such chunk, a damaged block to
    /// merge with, no space); the store may not.
    fn change(&mut self, op: &Op) {
        self.id += 1;
        let id = self.id;
        let s = &mut self.s;
        match *op {
            Op::Write(c, b, n) => {
                settle(s);
                let _ = s.write(key(c), b * BLOCK, &data(id, n), u64::from(id), 1);
            }
            Op::Start(c, b, n) => {
                let bytes = data(id, n);
                let req = [WriteReq {
                    key: key(c),
                    offset: b * BLOCK,
                    data: (&bytes).into(),
                    write_seq: u64::from(id),
                    epoch: 1,
                }];
                if s.commit_in_flight() {
                    s.stage_writes(&req).unwrap();
                } else if let Started::Done(_) = s.start_write_batch(&req).unwrap() {
                    assert!(!s.commit_in_flight());
                }
            }
            Op::Land => {
                if s.device().in_flight() {
                    s.device().complete();
                }
                if s.commit_in_flight() {
                    s.poll_write_batch(false).unwrap();
                }
            }
            Op::Launch => drop(s.launch_staged().unwrap()),
            Op::Coalesce => drop(s.maybe_coalesce_partner().unwrap()),
            Op::Discard(c, b, n) => drop(s.discard(key(c), b * BLOCK, n * BLOCK, 1)),
            Op::DeleteOrCreate(c) => {
                if s.chunk_info(key(c)).is_some() {
                    s.delete_chunk(key(c), 1).unwrap();
                } else {
                    s.create_chunk(key(c), CHUNK, CHUNK, 1).unwrap();
                }
            }
            Op::Snapshot(c) => drop(s.snapshot(key(c), u64::from(id), 1)),
            Op::Checkpoint => s.checkpoint().unwrap(),
            Op::ClientRead(c) => match self.client_read.take() {
                Some(plan) => s.finish_read(plan),
                None => {
                    let mut buf = vec![0; CHUNK as usize];
                    self.client_read = s.plan_read(key(c), 0, &mut buf, 1).ok();
                }
            },
            Op::Scrub(_) => unreachable!("not a change"),
        }
        assert!(!s.is_poisoned());
    }

    fn note_changes(&mut self) {
        let now = stored(&self.s);
        self.stable.retain(|p, e| now.get(p) == Some(e));
    }

    /// The cluster being read is not given to anyone else.
    fn check_pin(&mut self) -> Result<(), TestCaseError> {
        if let Some((t, _, allocated)) = &mut self.out {
            let now = self.s.state.data.get(t.at.phys);
            prop_assert!(*allocated || !now, "cluster {} reused", t.at.phys);
            *allocated = now;
        }
        Ok(())
    }

    fn scrub(&mut self, how: &Scrub) -> Result<(), TestCaseError> {
        let cursor = self.cursor.as_mut().expect("started");
        let s = &mut self.s;
        let Some((t, before, _)) = self.out.take() else {
            let again = cursor.retries.front().map(|r| pos(&r.at, r.block));
            match s.next_scrub(cursor).unwrap() {
                ScrubNext::Read(t) => {
                    for i in 0..t.csums.len() {
                        let n = self.reads.entry(pos(&t.at, t.first_block + i));
                        let n = n.and_modify(|n| *n += 1).or_insert(1);
                        prop_assert!(*n <= 3, "read {n} times");
                        prop_assert!(
                            (*n == 1) == (t.attempt == Attempt::First),
                            "the walk came by twice"
                        );
                    }
                    let mut buf = vec![0; t.len];
                    s.device().read_at(t.device_offset, &mut buf).unwrap();
                    self.out = Some((t, buf, true));
                }
                ScrubNext::Skipped => {
                    self.skips.push((vec![again.expect("a retry")], 1));
                    self.decided += 1;
                }
                ScrubNext::Later => {}
                ScrubNext::Done => self.done = true,
            }
            return Ok(());
        };

        let mut buf = vec![0; t.len];
        s.device().read_at(t.device_offset, &mut buf).unwrap();
        let blocks = buf.chunks_exact_mut(BLOCK_SIZE);
        for (i, (now, old)) in blocks.zip(before.chunks_exact(BLOCK_SIZE)).enumerate() {
            match how.when >> (2 * i) & 3 {
                0 => now.copy_from_slice(old),
                1 => now[..512].copy_from_slice(&old[..512]),
                _ => {}
            }
            if t.attempt == Attempt::First && how.glitch & (1 << i) != 0 {
                now[100] ^= 1;
            }
        }
        let read = if t.attempt == Attempt::First && how.fail {
            Err(io::Error::other("read error"))
        } else {
            Ok(block_checksums(&buf))
        };
        let at = t.at;
        let blocks = (0..t.csums.len()).map(|i| pos(&at, t.first_block + i));
        let blocks: Vec<Pos> = blocks.collect();
        let r = s.finish_scrub(cursor, t, &read).unwrap();
        self.skips.push((blocks, r.skipped));
        self.decided += r.checked + r.skipped + r.findings.len() as u64;
        for f in r.findings {
            prop_assert_eq!((f.kind, f.key), (ScrubFindingKind::Mismatch, at.chunk.key));
            let block = (f.block % s.state.cpc as u64) as usize;
            let p = pos(&at, block);
            let entry = s.state.block_entry(&at, block);
            prop_assert!(
                entry.is_some() && self.damaged.get(&p) == entry.as_ref(),
                "a good block was reported: {f:?}"
            );
            prop_assert!(self.found.insert(p), "reported twice: {f:?}");
        }
        Ok(())
    }
}

/// Lands every commit.
fn settle(s: &mut Store<DeferredDevice>) {
    while s.commit_in_flight() {
        s.poll_write_batch(true).unwrap();
    }
}

fn race(case: &Case, bug: Option<Bug>) -> Result<(), TestCaseError> {
    let config = StoreConfig {
        pipelined_commits: case.pipelined,
        flush_coalesce: if case.coalesce { 2 } else { 0 },
        ..config()
    };
    let dev = DeferredDevice::new(formatted(case.cluster_size));
    let mut s = Store::open(dev, config).unwrap();
    for c in 0..CHUNKS {
        s.create_chunk(key(c), CHUNK, CHUNK, 1).unwrap();
    }
    let mut r = Race {
        s,
        id: 0,
        client_read: None,
        cursor: None,
        out: None,
        reads: HashMap::new(),
        skips: Vec::new(),
        damaged: BTreeMap::new(),
        found: BTreeSet::new(),
        decided: 0,
        done: false,
        stable: BTreeMap::new(),
    };
    for op in &case.before {
        r.change(op);
    }
    settle(&mut r.s);

    let start = stored(&r.s);
    r.stable = start.clone();
    for f in &case.damage {
        if let Some((&p, &entry)) = start.iter().nth((f * start.len() as f64) as usize) {
            let cluster = r.s.state.layout.data_cluster_offset(entry.0);
            damage(&r.s, cluster + p.4 as u64 * BLOCK);
            r.damaged.insert(p, entry);
        }
    }
    let mut cursor = r.s.start_scrub().unwrap();
    cursor.bug = bug;
    r.cursor = Some(cursor);
    for op in &case.during {
        match op {
            Op::Scrub(how) => r.scrub(how)?,
            op => {
                r.change(op);
                r.note_changes();
            }
        }
        r.check_pin()?;
    }
    for how in case.after.iter().cycle().take(100_000) {
        if r.done {
            break;
        }
        r.scrub(how)?;
    }
    prop_assert!(r.done, "the pass ends");

    settle(&mut r.s);
    r.note_changes();
    for p in r.stable.keys() {
        prop_assert!(r.reads.contains_key(p), "{p:?} stayed and was not read");
        prop_assert_eq!(r.damaged.contains_key(p), r.found.contains(p), "{:?}", p);
    }
    for (blocks, skipped) in &r.skips {
        let changed = blocks.iter().filter(|p| !r.stable.contains_key(p)).count() as u64;
        prop_assert!(*skipped <= changed, "skipped a block that stayed");
    }
    prop_assert_eq!(r.decided, r.reads.len() as u64, "each block decided once");

    if let Some(plan) = r.client_read.take() {
        r.s.finish_read(plan);
    }
    // Everything is allocated or free again, the pinned clusters too.
    r.s.checkpoint().unwrap();
    let data = &r.s.state.data;
    prop_assert_eq!(data.free(), data.len() - data.ones());
    let fsck = r.s.fsck(r.damaged.is_empty());
    prop_assert!(fsck.is_ok(), "{:?}", fsck);
    Ok(())
}

proptest! {
    #[test]
    fn a_pass_racing_changes_finds_the_damage_and_nothing_else(case in case()) {
        race(&case, None)?;
    }
}

/// The untouched blocks of a cluster discarded and written again have the same entry: they changed
/// all the same.
#[test]
fn the_race_knows_a_block_that_came_back_to_its_place() {
    let step = || {
        Op::Scrub(Scrub {
            when: u32::MAX,
            glitch: 0,
            fail: false,
        })
    };
    let case = Case {
        cluster_size: 64 * KIB,
        pipelined: false,
        coalesce: false,
        before: vec![Op::Write(0, 0, 1)],
        damage: vec![],
        during: vec![
            step(),
            Op::Discard(0, 0, 16),
            step(),
            Op::Checkpoint,
            Op::Write(0, 0, 1),
        ],
        after: vec![Scrub {
            when: u32::MAX,
            glitch: 0,
            fail: false,
        }],
    };
    race(&case, None).unwrap();
}

#[test]
fn the_race_catches_a_mismatch_reported_at_its_first_read() {
    let config = ProptestConfig {
        failure_persistence: None,
        max_shrink_iters: 0,
        ..ProptestConfig::default()
    };
    let rng = TestRng::deterministic_rng(RngAlgorithm::ChaCha);
    let caught = TestRunner::new_with_rng(config, rng)
        .run(&case(), |c| race(&c, Some(Bug::ReportFirstMismatch)));
    match caught {
        Err(TestError::Fail(why, _)) => {
            assert!(why.message().contains("a good block was reported"), "{why}");
        }
        other => panic!("not caught: {other:?}"),
    }
}
