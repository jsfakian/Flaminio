use flaminio_format::layout::LayoutParams;
use flaminio_format::mkfs::FormatOptions;
use flaminio_net::token::Claims;
use flaminio_repl::types::Version;
use flaminio_store::{DeferredDevice, MemDevice, StoreConfig};

use super::*;

const MIB: u64 = 1 << 20;
const CHUNK: u64 = 4 * MIB;
const BLOCKS: u32 = (CHUNK / BLOCK as u64) as u32;

fn pipeline_config() -> StoreConfig {
    StoreConfig {
        pipelined_commits: true,
        ..StoreConfig::default()
    }
}

fn store_on(dev: MemDevice) -> Store<MemDevice> {
    Store::open(dev, StoreConfig::default()).unwrap()
}

fn service() -> ReplicaService<MemDevice> {
    ReplicaService::new(store_on(formatted()))
}

/// A service whose commits stay in flight until the test completes them.
fn deferred_service() -> ReplicaService<DeferredDevice> {
    let store = Store::open(DeferredDevice::new(formatted()), pipeline_config()).unwrap();
    ReplicaService::new(store)
}

fn coalesce_service() -> ReplicaService<DeferredDevice> {
    let store = Store::open(
        DeferredDevice::new(formatted()),
        StoreConfig {
            flush_coalesce: 2,
            ..StoreConfig::default()
        },
    )
    .unwrap();
    ReplicaService::new(store)
}

fn formatted() -> MemDevice {
    let dev = MemDevice::new(256 * MIB);
    let opts = FormatOptions {
        disk_uuid: Uuid([1; 16]),
        cluster_uuid: Uuid::NIL,
        format_nonce: 9,
        created_unix_secs: 0,
        layout: LayoutParams {
            journal_size: Some(16 * MIB),
            ..Default::default()
        },
        label: String::new(),
    };
    Store::format(&dev, &opts).unwrap();
    dev
}

/// Reopens the service on the same device, as after a crash and restart.
fn restart(s: ReplicaService<MemDevice>) -> ReplicaService<MemDevice> {
    ReplicaService::new(store_on(s.into_store().into_device()))
}

fn accepted(epoch: u64, session: u64, chunks: &[u32]) -> Accepted {
    accepted_in("pvc-1", 4, epoch, session, chunks)
}

fn accepted_in(volume: &str, count: u64, epoch: u64, session: u64, chunks: &[u32]) -> Accepted {
    Accepted {
        peer_node: "fl-a".into(),
        req: 1,
        epoch,
        session,
        claims: Claims {
            volume: volume.into(),
            epoch,
            node: "fl-a".into(),
            issued_at: 0,
            first_epoch: 1,
            legacy_incarnation: [0; 16],
        },
        size: count * CHUNK,
        chunk_size: CHUNK,
        chunks: chunks.to_vec(),
    }
}

fn store_with_chunks(volumes: &[(&str, &[u64])], epoch: u64) -> Store<MemDevice> {
    let mut store = store_on(formatted());
    for (volume, chunks) in volumes {
        for &index in *chunks {
            store
                .create_chunk(
                    ChunkKey {
                        volume: volume_uuid(volume),
                        index,
                    },
                    CHUNK,
                    6 * CHUNK,
                    epoch,
                )
                .unwrap();
        }
    }
    store
}

fn write(session: SessionRef, req: u64, chunk: u32, start: u32, blocks: &[u8], seq: u64) -> Frame {
    Frame::Write {
        req,
        chunk,
        ext: Extent::new(start, blocks.len() as u32),
        version: Version {
            epoch: session.epoch,
            seq,
        },
        prune: None,
        data: blocks
            .iter()
            .flat_map(|&b| vec![b; BLOCK])
            .collect::<Vec<u8>>()
            .into(),
    }
}

fn read(req: u64, chunk: u32, start: u32, len: u32) -> Frame {
    Frame::Read {
        req,
        chunk,
        ext: Extent::new(start, len),
    }
}

/// The first byte of each block of a data reply.
fn blocks(r: &Reply) -> Vec<u8> {
    match r {
        Reply::Send(Frame::Data { data, .. }) => data.chunks(BLOCK).map(|b| b[0]).collect(),
        other => panic!("{other:?}"),
    }
}

#[test]
fn hello_creates_the_placed_chunks_fenced() {
    let mut s = service();
    let (sess, reply) = s.hello(&accepted(3, 1, &[0, 2])).unwrap();
    assert_eq!(
        reply,
        Frame::Fenced {
            req: 1,
            uncertain: vec![(0, vec![]), (2, vec![])],
        },
        "newly created chunks must have explicit empty rows"
    );
    let mut chunks: Vec<(u64, u64)> = s
        .store()
        .chunks()
        .iter()
        .map(|c| (c.key.index, c.fenced_epoch))
        .collect();
    chunks.sort();
    assert_eq!(chunks, vec![(0, 3), (2, 3)]);
    // A chunk not placed here is not served.
    let r = s.handle(&[(sess, write(sess, 2, 1, 0, &[9], 0))]);
    assert_eq!(r, vec![Reply::Nothing]);
}

#[test]
fn unsupported_volume_is_refused_and_kept() {
    let store = store_with_chunks(
        &[("over-budget", &[0, 1, 2, 3, 4]), ("healthy", &[0, 1])],
        9,
    );
    let mut s = ReplicaService::with_budget(store, 4);
    let bad = volume_uuid("over-budget");
    let healthy = volume_uuid("healthy");
    assert_eq!(s.unsupported.get(&bad), Some(&"too many chunks"));
    assert!(
        !s.vols.contains_key(&bad),
        "quarantine allocates no core volume"
    );
    assert_eq!(s.vols.len(), 1, "the healthy volume remains supported");
    let before = s.store().chunks();
    for (epoch, first_epoch) in [(10, 1), (21, 20)] {
        let mut a = accepted_in("over-budget", 6, epoch, epoch, &[0]);
        a.claims.first_epoch = first_epoch;
        assert_eq!(
            s.hello(&a).unwrap_err(),
            "volume unsupported on this node: too many chunks"
        );
        assert_eq!(
            s.store().chunks(),
            before,
            "even a newer incarnation cannot erase quarantine"
        );
        assert!(!s.vols.contains_key(&bad));
    }

    let (good, reply) = s.hello(&accepted_in("healthy", 6, 10, 1, &[0, 1])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    let replies = s.handle(&[
        (good, write(good, 2, 0, 0, &[7], 1)),
        (good, read(3, 0, 0, 1)),
    ]);
    assert_eq!(replies[0], Reply::Send(Frame::Ok { req: 2 }));
    assert_eq!(
        blocks(&replies[1]),
        vec![7],
        "another volume still commits writes"
    );
    let healthy_before: Vec<_> = s
        .store()
        .chunks()
        .into_iter()
        .filter(|chunk| chunk.key.volume == healthy)
        .collect();

    assert_eq!(s.delete_volume("over-budget"), Ok(5));
    assert!(!s.unsupported.contains_key(&bad));
    assert_eq!(
        s.store()
            .chunks()
            .into_iter()
            .filter(|chunk| chunk.key.volume == healthy)
            .collect::<Vec<_>>(),
        healthy_before,
        "deleting quarantine leaves the healthy volume unchanged"
    );
    let mut a = accepted_in("over-budget", 6, 21, 22, &[0]);
    a.claims.first_epoch = 20;
    assert_eq!(
        s.hello(&a).unwrap().1,
        Frame::Fenced {
            req: 1,
            uncertain: vec![(0, vec![])],
        },
        "explicit deletion permits a fresh supported allocation"
    );
}

#[test]
fn unsupported_chunk_index_is_refused_and_kept() {
    let store = store_with_chunks(&[("wide-index", &[1_u64 << 32])], 9);
    let mut s = ReplicaService::with_budget(store, 4);
    let uuid = volume_uuid("wide-index");
    let before = s.store().chunks();
    assert_eq!(
        s.unsupported.get(&uuid),
        Some(&"chunk index outside stored volume")
    );
    assert!(
        s.vols.is_empty(),
        "unsupported indices are not narrowed into core IDs"
    );
    for (epoch, first_epoch) in [(10, 1), (21, 20)] {
        let mut a = accepted_in("wide-index", 6, epoch, epoch, &[0]);
        a.claims.first_epoch = first_epoch;
        assert_eq!(
            s.hello(&a).unwrap_err(),
            "volume unsupported on this node: chunk index outside stored volume"
        );
        assert_eq!(s.store().chunks(), before);
        assert!(s.vols.is_empty());
    }
    assert_eq!(s.delete_volume("wide-index"), Ok(1));
    assert!(!s.unsupported.contains_key(&uuid));
    assert!(s.store().chunks().is_empty());
}

#[test]
fn hello_over_budget_is_refused_before_create() {
    let mut s = ReplicaService::with_budget(store_on(formatted()), 4);
    let (old, _) = s
        .hello(&accepted_in("budget", 6, 9, 1, &[0, 1, 2]))
        .unwrap();
    let before = s.store().chunks();
    assert_eq!(
        s.hello(&accepted_in("budget", 6, 10, 2, &[3, 4]))
            .unwrap_err(),
        "volume would hold more than 4 chunks on this node"
    );
    assert_eq!(s.store().chunks(), before);
    assert_eq!(
        s.fenced_epoch(old),
        9,
        "a refused Hello never advances the fence"
    );
    assert_eq!(
        s.vols[&volume_uuid("budget")].chunks,
        BTreeSet::from([0, 1, 2])
    );
    assert_eq!(blocks(&s.handle(&[(old, read(2, 0, 0, 1))])[0]), vec![0]);
}

#[test]
fn hello_budget_counts_after_earlier_incarnation_delete() {
    let mut s = ReplicaService::with_budget(store_on(formatted()), 4);
    s.hello(&accepted_in("budget", 6, 9, 1, &[0, 1, 2]))
        .unwrap();
    let mut a = accepted_in("budget", 6, 21, 2, &[3, 4]);
    a.claims.first_epoch = 20;
    let (new, reply) = s.hello(&a).unwrap();
    assert_eq!(
        reply,
        Frame::Fenced {
            req: 1,
            uncertain: vec![(3, vec![]), (4, vec![])],
        }
    );
    assert_eq!(chunks_of(&s), vec![(3, 21), (4, 21)]);
    assert_eq!(s.fenced_epoch(new), 21);
    assert_eq!(blocks(&s.handle(&[(new, read(2, 3, 0, 1))])[0]), vec![0]);
}

#[test]
fn hello_over_budget_after_incarnation_delete_creates_nothing() {
    let mut s = ReplicaService::with_budget(store_on(formatted()), 4);
    s.hello(&accepted_in("budget", 6, 9, 1, &[0, 1, 2]))
        .unwrap();
    let mut a = accepted_in("budget", 6, 21, 2, &[0, 1, 2, 3, 4]);
    a.claims.first_epoch = 20;
    assert_eq!(
        s.hello(&a).unwrap_err(),
        "volume would hold more than 4 chunks on this node"
    );
    assert!(
        s.store().chunks().is_empty(),
        "only the earlier incarnation was deleted"
    );
    assert!(!s.vols.contains_key(&volume_uuid("budget")));
}

#[test]
fn moved_chunk_over_budget_is_refused_before_create() {
    let mut s = ReplicaService::with_budget(store_on(formatted()), 4);
    let (sess, _) = s
        .hello(&accepted_in("budget", 6, 9, 1, &[0, 1, 2, 3]))
        .unwrap();
    let before = s.store().chunks();
    let reply = s.handle(&[(sess, Frame::BeginResync { req: 2, chunk: 4 })]);
    assert_eq!(reply, vec![Reply::Nothing]);
    assert_eq!(s.store().chunks(), before);
    assert_eq!(s.fenced_epoch(sess), 9);

    let mut s = ReplicaService::with_budget(store_on(s.into_store().into_device()), 4);
    assert!(
        s.unsupported.is_empty(),
        "refusal cannot leave an unsupported fifth chunk"
    );
    assert_eq!(s.store().chunks(), before);
    let (_, reply) = s
        .hello(&accepted_in("budget", 6, 10, 2, &[0, 1, 2, 3]))
        .unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
}

#[test]
fn reads_return_writes_and_unwritten_blocks_are_zero() {
    let mut s = service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let r = s.handle(&[
        (sess, write(sess, 2, 0, 4, &[1, 2, 3], 0)),
        (sess, read(3, 0, 3, 5)),
    ]);
    assert_eq!(r[0], Reply::Send(Frame::Ok { req: 2 }));
    assert_eq!(blocks(&r[1]), vec![0, 1, 2, 3, 0]);
}

#[test]
fn writes_in_one_batch_share_a_flush() {
    let mut s = service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    // One write per 64 KiB cluster: a group ends at a write touching a cluster an earlier
    // write of the group touched.
    let items: Vec<_> = (0..32)
        .map(|i| (sess, write(sess, 10 + i, 0, (i * 16) as u32, &[i as u8], i)))
        .collect();
    let before = s.store().device().flushes();
    let r = s.handle(&items);
    assert!(r.iter().all(|r| matches!(r, Reply::Send(Frame::Ok { .. }))));
    assert_eq!(
        s.store().device().flushes() - before,
        1,
        "32 writes, one flush"
    );
}

#[test]
fn after_a_restart_the_fence_holds_and_whole_chunks_are_uncertain() {
    let mut s = service();
    let (sess, _) = s.hello(&accepted(5, 1, &[0, 2])).unwrap();
    s.handle(&[(sess, write(sess, 2, 0, 0, &[7], 0))]);
    let mut s = restart(s);
    // An older epoch is refused: the fence was durable.
    let (_, reply) = s.hello(&accepted(4, 1, &[0, 2])).unwrap();
    assert_eq!(reply, Frame::Stale { req: 1, fenced: 5 });
    // The current one learns that every block may hold an unfinished write.
    let (sess, reply) = s.hello(&accepted(5, 2, &[0, 2])).unwrap();
    assert_eq!(
        reply,
        Frame::Fenced {
            req: 1,
            uncertain: vec![
                (0, vec![Extent::new(0, BLOCKS)]),
                (2, vec![Extent::new(0, BLOCKS)])
            ]
        }
    );
    assert_eq!(blocks(&s.handle(&[(sess, read(3, 0, 0, 1))])[0]), vec![7]);
}

#[test]
fn a_failed_store_write_keeps_coarse_uncertainty_through_reconnect_and_restart() {
    let mut s = ReplicaService::with_budget(store_on(formatted()), 4);
    let (sess, _) = s
        .hello(&accepted_in("coarse-failure", 6, 5, 1, &[0]))
        .unwrap();
    for (seq, start) in [(1, 0), (2, 16), (3, 32)] {
        assert_eq!(
            s.handle(&[(sess, write(sess, seq + 1, 0, start, &[seq as u8], seq))]),
            vec![Reply::Send(Frame::Ok { req: seq + 1 })]
        );
    }
    let before = s.core.report(sess.vol);
    assert_eq!(s.core.uncertainty_stats(sess.vol).records, 3);
    assert_eq!(
        before,
        vec![(
            0,
            vec![Extent::new(0, 1), Extent::new(16, 1), Extent::new(32, 1)]
        )],
        "the next retained write exhausts the precise-record budget"
    );

    // The core must retain/coarsen the fourth attempt before the store's first mutation
    // fails. No successful I/O completion may be inferred from the representation change.
    s.store().device().fail_after(Some(0));
    let failed = s.handle(&[(sess, write(sess, 5, 0, 64, &[9], 4))]);
    assert!(
        matches!(&failed[..], [Reply::Close(reason)] if reason.contains("simulated power loss")),
        "{failed:?}"
    );
    let whole = vec![(0, vec![Extent::new(0, BLOCKS)])];
    assert_eq!(s.core.uncertainty_stats(sess.vol).records, 0);
    assert_eq!(
        s.core.report(sess.vol),
        whole,
        "the failed attempt is conservatively covered"
    );
    assert_eq!(s.fenced_epoch(sess), 5);

    // Only the first three versions completed. A bound equal to the failed fourth
    // version may prune them, but must not clear the failed attempt's coarse cover.
    assert_eq!(
        s.handle(&[(
            sess,
            Frame::Settle {
                req: 6,
                chunk: 0,
                below: Version { epoch: 5, seq: 4 },
            },
        )]),
        vec![Reply::Send(Frame::Ok { req: 6 })]
    );
    assert_eq!(
        s.core.report(sess.vol),
        whole,
        "partial proof cannot prune the failed version"
    );

    let reconnect = accepted_in("coarse-failure", 6, 5, 2, &[0]);
    assert_eq!(
        s.hello(&reconnect).unwrap_err(),
        "store is unusable after an earlier failure; reopen it"
    );
    assert_eq!(
        s.core.report(sess.vol),
        whole,
        "a failed reconnect cannot settle uncertainty"
    );
    assert_eq!(s.fenced_epoch(sess), 5);

    // Losing all unflushed blocks leaves the three acknowledged writes, and reopening
    // replaces volatile coarse state with independent restart coverage at the durable fence.
    let image = s.into_store().into_device().crash_keeping(|_| false);
    let mut s = ReplicaService::with_budget(store_on(image), 4);
    let (sess, reply) = s
        .hello(&accepted_in("coarse-failure", 6, 5, 3, &[0]))
        .unwrap();
    assert_eq!(
        reply,
        Frame::Fenced {
            req: 1,
            uncertain: whole,
        }
    );
    assert_eq!(s.fenced_epoch(sess), 5);
    for (req, start, expected) in [(7, 0, 1), (8, 16, 2), (9, 32, 3), (10, 64, 0)] {
        assert_eq!(
            blocks(&s.handle(&[(sess, read(req, 0, start, 1))])[0]),
            vec![expected]
        );
    }
}

#[test]
fn a_fence_is_durable_even_before_any_write() {
    let mut s = service();
    s.hello(&accepted(9, 1, &[1])).unwrap();
    let mut s = restart(s);
    let (_, reply) = s.hello(&accepted(8, 1, &[1])).unwrap();
    assert_eq!(reply, Frame::Stale { req: 1, fenced: 9 });
}

#[test]
fn old_sessions_are_ignored() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let (new, _) = s.hello(&accepted(1, 2, &[0])).unwrap();
    let r = s.handle(&[(old, write(old, 2, 0, 0, &[1], 0)), (new, read(3, 0, 0, 1))]);
    assert_eq!(r[0], Reply::Nothing);
    assert_eq!(blocks(&r[1]), vec![0]);
}

#[test]
fn copies_skip_blocks_with_live_writes() {
    let mut s = service();
    s.hello(&accepted(1, 1, &[0])).unwrap();
    let (id, actions) = start_local(&mut s, 2, 2, 2, &[0]).unwrap();
    let store = s.store_id();
    let (sess, _) = drive_local(
        &mut s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Rejoin, store)],
        2,
    )
    .unwrap();
    let copy = Frame::Copy {
        req: 4,
        chunk: 0,
        ext: Extent::new(0, 4),
        data: [5u8, 6, 7, 8]
            .iter()
            .flat_map(|&b| vec![b; BLOCK])
            .collect(),
    };
    let r = s.handle(&[
        (sess, Frame::BeginResync { req: 2, chunk: 0 }),
        (sess, write(sess, 3, 0, 1, &[1, 2], 0)),
        (sess, copy),
    ]);
    assert_eq!(r[2], Reply::Send(Frame::Ok { req: 4 }));
    let (member, _) = s.hello(&accepted(3, 1, &[0])).unwrap();
    let r = s.handle(&[(member, read(5, 0, 0, 4))]);
    assert_eq!(blocks(&r[0]), vec![5, 1, 2, 8]);
}

#[test]
fn a_volume_keeps_its_geometry() {
    let mut s = service();
    s.hello(&accepted(1, 1, &[0])).unwrap();
    let mut other = accepted(2, 1, &[0]);
    other.chunk_size = 2 * CHUNK;
    other.size = 4 * CHUNK;
    assert!(s.hello(&other).unwrap_err().contains("exists here"));
    let mut bad = accepted(2, 1, &[7]);
    bad.size = 4 * CHUNK;
    assert!(
        s.hello(&bad)
            .unwrap_err()
            .contains("unique and within the volume")
    );
}

#[test]
fn malformed_session_never_deletes_fences_or_creates_before_refusal() {
    for case in 0..12 {
        let mut s = service();
        let (old, _) = s.hello(&accepted(9, 1, &[0, 3])).unwrap();
        s.handle(&[(old, write(old, 2, 0, 0, &[42], 1))]);
        let before = s.store().chunks();
        let mutations = s.store().device().mutations();
        let mut a = accepted_first(20, 21, 2, &[0, 1]);
        match case {
            0 => a.size = 0,
            1 => a.chunk_size = 0,
            2 => a.chunk_size = 4096,
            3 => a.chunk_size = 2 << 30,
            4 => a.chunk_size = (1 << 20) + 4096,
            5 => a.size += 4096,
            6 => a.size = u64::MAX,
            7 => a.size = 65_537 * CHUNK,
            8 => a.chunks = vec![0, 0],
            9 => a.chunks = vec![0, 4],
            10 => a.chunks = vec![u32::MAX],
            _ => a.chunks = vec![0, 1, 2, 3, 4],
        }
        assert!(s.hello(&a).is_err(), "case {case}");
        assert_eq!(s.store().chunks(), before, "case {case}");
        assert_eq!(s.store().device().mutations(), mutations, "case {case}");
        assert_eq!(
            s.handle(&[(old, read(3, 0, 0, 1))])
                .iter()
                .map(blocks)
                .collect::<Vec<_>>(),
            [vec![42]],
            "old session remains usable, case {case}"
        );
        let s = restart(s);
        assert_eq!(s.store().chunks(), before, "durable state, case {case}");
    }
}

#[test]
fn insufficient_session_slots_refuse_before_old_incarnation_cleanup() {
    let mut store = store_on(formatted());
    let slots = flaminio_format::layout::Layout::compute(
        256 * MIB,
        LayoutParams {
            journal_size: Some(16 * MIB),
            ..Default::default()
        },
    )
    .unwrap()
    .chunk_slots;
    store
        .create_chunk(
            ChunkKey {
                volume: volume_uuid("pvc-1"),
                index: 3,
            },
            CHUNK,
            4 * CHUNK,
            9,
        )
        .unwrap();
    for index in 1..slots {
        store
            .create_chunk(
                ChunkKey {
                    volume: volume_uuid("other"),
                    index,
                },
                CHUNK,
                slots * CHUNK,
                9,
            )
            .unwrap();
    }
    let mut s = ReplicaService::new(store);
    let before = s.store().chunks();
    let mutations = s.store().device().mutations();
    assert!(
        s.hello(&accepted_first(20, 21, 2, &[0]))
            .unwrap_err()
            .contains("chunk slots")
    );
    assert_eq!(s.store().chunks(), before);
    assert_eq!(s.store().device().mutations(), mutations);
    assert_eq!(s.delete_volume("pvc-1"), Ok(1));
    s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    assert_eq!(s.store().chunks().len() as u64, slots);
}

#[test]
fn startup_bad_geometry_is_read_only_and_explicit_delete_remains_available() {
    for case in 0..6 {
        let mut store = store_on(formatted());
        let uuid = volume_uuid("legacy");
        let (chunk, size, index) = match case {
            0 => (65536, CHUNK, 0), // A legacy small chunk still legal to the store.
            1 => (CHUNK, 0, 0),
            2 => (CHUNK, CHUNK + 4096, 0),
            3 => (CHUNK, 65_537 * CHUNK, 0),
            4 => (CHUNK, 4 * CHUNK, 4),
            _ => (CHUNK, 4 * CHUNK, 0),
        };
        store
            .create_chunk(
                ChunkKey {
                    volume: uuid,
                    index,
                },
                chunk,
                size,
                9,
            )
            .unwrap();
        if case == 5 {
            store
                .create_chunk(
                    ChunkKey {
                        volume: uuid,
                        index: 1,
                    },
                    2 * CHUNK,
                    4 * CHUNK,
                    9,
                )
                .unwrap();
        }
        let before = store.chunks();
        let mutations = store.device().mutations();
        let mut s = ReplicaService::new(store);
        assert!(s.unsupported.contains_key(&uuid), "case {case}");
        assert!(!s.vols.contains_key(&uuid));
        assert_eq!(s.store().device().mutations(), mutations);
        let mut a = accepted_in("legacy", 4, 21, 1, &[0]);
        a.claims.first_epoch = 20;
        assert!(
            s.hello(&a)
                .unwrap_err()
                .contains("unsupported on this node")
        );
        assert_eq!(s.store().chunks(), before);
        assert_eq!(s.store().device().mutations(), mutations);
        assert_eq!(s.delete_volume("legacy").unwrap(), before.len());
        assert!(s.store().chunks().is_empty());
    }
}

#[test]
fn io_failure_after_first_session_create_preserves_durable_work_and_retries() {
    // Measure one real ChunkCreate commit rather than relying on its write count.
    let mut measure = store_on(formatted());
    let before = measure.device().mutations();
    measure
        .create_chunk(
            ChunkKey {
                volume: volume_uuid("pvc-1"),
                index: 0,
            },
            CHUNK,
            4 * CHUNK,
            21,
        )
        .unwrap();
    let one_create = measure.device().mutations() - before;
    let mut s = service();
    s.store().device().fail_after(Some(one_create));
    let a = accepted_first(20, 21, 1, &[0, 1]);
    assert!(s.hello(&a).unwrap_err().contains("I/O error"));
    assert_eq!(chunks_of(&s), [(0, 21)]);
    s.store().device().fail_after(None);
    let mut s = restart(s);
    assert_eq!(chunks_of(&s), [(0, 21)]);
    let (_, reply) = s.hello(&a).unwrap();
    assert_eq!(chunks_of(&s), [(0, 21), (1, 21)]);
    let Frame::Fenced { uncertain, .. } = reply else {
        panic!("{reply:?}")
    };
    assert_eq!(uncertain, [(0, vec![Extent::new(0, BLOCKS)]), (1, vec![])]);
    assert!(Frame::Fenced { req: 1, uncertain }.encode_checked().is_ok());
    s.store().fsck(false).unwrap();
}

#[test]
fn a_hello_inside_a_session_is_refused() {
    let mut s = service();
    let (sess, hello) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let r = s.handle(&[(sess, hello)]);
    assert!(matches!(r[0], Reply::Close(_)), "{r:?}");
}

#[test]
fn a_commit_in_flight_holds_the_requests_after_its_writes() {
    let mut s = deferred_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let items = [
        (sess, Frame::Heartbeat { req: 2 }),
        (sess, write(sess, 3, 0, 4, &[7, 8], 0)),
        (sess, Frame::Heartbeat { req: 4 }),
        (sess, read(5, 0, 4, 2)),
    ];
    let p = s.start(&items);
    assert!(p.in_flight());
    assert_eq!(
        p.replies.len(),
        1,
        "the heartbeat before the write is answered at once"
    );
    assert_eq!(p.handled, 3, "the read waits for the commit");
    assert!(s.poll(false).is_none());

    s.store().device().complete();
    let held = s.poll(false).expect("durable");
    assert_eq!(held.len(), 2);
    assert_eq!(held[0], Reply::Send(Frame::Ok { req: 3 }));
    assert!(!s.commit_in_flight());
    let p = s.start(&items[3..]);
    assert!(!p.in_flight());
    assert_eq!(blocks(&p.replies[0]), vec![7, 8]);
}

#[test]
fn a_hello_waits_for_the_commit_in_flight() {
    let mut s = deferred_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let p = s.start(&[(sess, write(sess, 2, 0, 0, &[5], 0))]);
    assert!(p.in_flight());
    // A new target's fence must not be durable before the writes ahead of it.
    s.hello(&accepted(2, 2, &[0])).unwrap();
    assert!(!s.store().device().in_flight());
    assert_eq!(
        s.poll(false).expect("kept for the caller"),
        vec![Reply::Send(Frame::Ok { req: 2 })]
    );
}

#[test]
fn handle_waits_for_its_commits() {
    let mut s = deferred_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let r = s.handle(&[
        (sess, write(sess, 2, 0, 4, &[1, 2, 3], 0)),
        (sess, read(3, 0, 3, 5)),
        (sess, write(sess, 4, 0, 0, &[9], 0)),
    ]);
    assert_eq!(r.len(), 3);
    assert_eq!(r[0], Reply::Send(Frame::Ok { req: 2 }));
    assert_eq!(blocks(&r[1]), vec![0, 1, 2, 3, 0]);
    assert_eq!(r[2], Reply::Send(Frame::Ok { req: 4 }));
    assert!(!s.commit_in_flight());
}

#[test]
fn a_deleted_volume_can_be_created_again_from_epoch_one() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(2, 1, &[0, 1])).unwrap();
    let r = s.handle(&[(old, write(old, 2, 0, 0, &[3], 1))]);
    assert_eq!(r, vec![Reply::Send(Frame::Ok { req: 2 })]);
    assert_eq!(s.delete_volume("pvc-1"), Ok(2));
    assert!(s.store().chunks().is_empty());
    assert_eq!(s.delete_volume("pvc-1"), Ok(0), "nothing left");

    // A new volume of the same name, from epoch 1: not refused by the old fence.
    let (new, reply) = s.hello(&accepted(1, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    let r = s.handle(&[
        (new, write(new, 3, 0, 0, &[4], 1)),
        (new, read(4, 0, 0, 2)),
        (old, write(old, 5, 0, 0, &[5], 2)),
    ]);
    assert_eq!(r[0], Reply::Send(Frame::Ok { req: 3 }));
    assert_eq!(blocks(&r[1]), vec![4, 0], "the old data is gone");
    assert!(
        matches!(&r[2], Reply::Close(why) if why.contains("unknown volume")),
        "{:?}",
        r[2]
    );

    let s = restart(s);
    assert_eq!(s.store().chunks().len(), 1, "the deletion is durable");
}

#[test]
fn delete_volume_after_restart_clears_store_chunks() {
    let mut s = service();
    s.hello(&accepted(1, 1, &[0, 1])).unwrap();
    assert_eq!(s.store().chunks().len(), 2);
    let mut s = restart(s);
    assert_eq!(
        s.store().chunks().len(),
        2,
        "chunks survive a process restart"
    );
    assert_eq!(s.delete_volume("pvc-1"), Ok(2));
    assert!(s.store().chunks().is_empty());
}

/// `delete VOLUME` deletes every chunk of the name, even one fenced at the highest epoch.
#[test]
fn delete_volume_deletes_a_chunk_fenced_at_the_highest_epoch() {
    let mut s = service();
    s.hello(&accepted(u64::MAX, 1, &[0])).unwrap();
    assert_eq!(chunks_of(&s), vec![(0, u64::MAX)]);
    assert_eq!(s.delete_volume("pvc-1"), Ok(1));
    assert!(s.store().chunks().is_empty());
}

#[test]
fn incremental_delete_fences_before_forgetting_and_resumes_after_crashes() {
    let mut s = service();
    s.hello(&accepted(7, 1, &[0, 1, 2, 3])).unwrap();
    let before = s.store().device().flushes();
    let _work = s.begin_delete("pvc-1").unwrap();
    assert_eq!(
        s.store().device().flushes() - before,
        1,
        "one durable fence first"
    );
    assert!(s.vols.is_empty());
    let image = s.into_store().into_device().crash(3);
    let mut s = ReplicaService::new(store_on(image));
    assert!(
        s.store()
            .chunks()
            .iter()
            .all(|c| c.fenced_epoch == u64::MAX)
    );
    for epoch in [8, u64::MAX] {
        let mut a = accepted(epoch, 2, &[0, 1, 2, 3]);
        a.claims.first_epoch = epoch;
        let before = s.store().device().mutations();
        assert!(s.hello(&a).unwrap_err().contains("permanently fenced"));
        assert_eq!(s.store().device().mutations(), before);
    }
    let mut work = s.begin_delete("pvc-1").unwrap();
    let before = s.store().device().flushes();
    assert_eq!(s.delete_step(&mut work, 2).unwrap(), None);
    assert_eq!(s.store().device().flushes() - before, 1, "one batch commit");
    let mut s = ReplicaService::new(store_on(s.into_store().into_device().crash(9)));
    assert_eq!(s.store().chunks().len(), 2);
    assert!(s.hello(&accepted(8, 3, &[0, 1])).is_err());
    assert_eq!(s.delete_volume("pvc-1").unwrap(), 2);
    assert!(s.store().chunks().is_empty());
}

#[test]
fn staged_writes_are_answered_after_their_own_commit() {
    let mut s = deferred_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let p = s.start(&[(sess, write(sess, 2, 0, 0, &[1], 1))]);
    assert!(p.in_flight());
    // Behind it: a whole-cluster write elsewhere is staged; one into its cluster is not, nor
    // what follows. A small write is not staged either.
    assert_eq!(s.stage(&[(sess, write(sess, 9, 0, 128, &[7], 9))]), 0);
    let rest = [
        (sess, write(sess, 3, 0, 64, &[2; 16], 2)),
        (sess, write(sess, 4, 0, 1, &[3], 3)),
        (sess, read(5, 0, 64, 1)),
    ];
    assert_eq!(s.stage(&rest), 1);
    assert!(s.poll(false).is_none());
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 2 })]));
    assert!(
        s.commit_in_flight(),
        "the staged write's commit is in flight"
    );
    assert!(s.poll(false).is_none());
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 3 })]));
    assert!(!s.commit_in_flight());
    let r = s.handle(&rest[1..]);
    assert_eq!(r[0], Reply::Send(Frame::Ok { req: 4 }));
    assert_eq!(blocks(&r[1]), vec![2], "the staged write reads back");
}

#[test]
fn flush_coalesce_answers_both_after_one_device_flush() {
    let mut s = coalesce_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    assert!(
        s.start(&[(sess, write(sess, 2, 0, 0, &[1; 16], 1))])
            .in_flight()
    );
    assert_eq!(s.stage(&[(sess, write(sess, 3, 0, 16, &[2; 16], 2))]), 1);
    assert!(
        s.coalesce_partner(),
        "partner journal joined before the shared flush"
    );
    assert_eq!(s.store().device().commits_in_flight(), 2);
    assert!(s.poll(false).is_none());
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 2 })]));
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 3 })]));
    assert!(!s.commit_in_flight());
    let r = s.handle(&[(sess, read(4, 0, 0, 32))]);
    assert_eq!(blocks(&r[0]), [vec![1u8; 16], vec![2; 16]].concat());
}

#[test]
fn flush_coalesce_then_stage_again_stays_ordered() {
    // After the partner joins flying, further staged writes are a new group: the engine's
    // committing / staged tracking must not merge them (that desync panics in start).
    let mut s = coalesce_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    assert!(
        s.start(&[(sess, write(sess, 2, 0, 0, &[1; 16], 1))])
            .in_flight()
    );
    assert_eq!(s.stage(&[(sess, write(sess, 3, 0, 16, &[2; 16], 2))]), 1);
    assert!(s.coalesce_partner());
    assert_eq!(s.stage(&[(sess, write(sess, 4, 0, 32, &[3; 16], 3))]), 1);
    assert!(!s.coalesce_partner(), "depth 2: third group stays staged");
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 2 })]));
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 3 })]));
    // Oldest landing promotes the third group's commit.
    assert!(s.commit_in_flight());
    assert!(s.poll(false).is_none());
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 4 })]));
    assert!(!s.commit_in_flight());
}

#[test]
fn pipelined_commits_answer_in_order() {
    let mut s = deferred_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    assert!(
        s.start(&[(sess, write(sess, 2, 0, 0, &[1; 16], 1))])
            .in_flight()
    );
    // Two more groups of whole clusters, each launched behind the commits in flight.
    assert_eq!(s.stage(&[(sess, write(sess, 3, 0, 16, &[2; 16], 2))]), 1);
    assert!(s.launch());
    assert_eq!(s.stage(&[(sess, write(sess, 4, 0, 32, &[3; 16], 3))]), 1);
    assert!(s.launch());
    assert_eq!(s.store().device().commits_in_flight(), 3);
    for req in [2, 3, 4] {
        assert!(s.poll(false).is_none());
        s.store().device().complete();
        assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req })]));
    }
    assert!(!s.commit_in_flight());
    let r = s.handle(&[(sess, read(5, 0, 0, 48))]);
    assert_eq!(
        blocks(&r[0]),
        [vec![1u8; 16], vec![2; 16], vec![3; 16]].concat()
    );
}

/// A session of a volume created at first epoch `first` (docs/issues/30): its token carries it.
fn accepted_first(first: u64, epoch: u64, session: u64, chunks: &[u32]) -> Accepted {
    let mut a = accepted(epoch, session, chunks);
    a.claims.first_epoch = first;
    a
}

/// The store's chunks of the volume: (index, fenced epoch), sorted.
fn chunks_of<D: BlockDevice>(s: &ReplicaService<D>) -> Vec<(u64, u64)> {
    let mut c: Vec<(u64, u64)> = s
        .store()
        .chunks()
        .iter()
        .map(|c| (c.key.index, c.fenced_epoch))
        .collect();
    c.sort();
    c
}

/// An earlier volume of the name left chunks 0 and 3, fenced at 9, with data. A new volume's
/// first Hello drops them all, placed here or not, and starts afresh (docs/issues/30, S5).
#[test]
fn a_hello_drops_an_earlier_volumes_chunks() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(9, 1, &[0, 3])).unwrap();
    let r = s.handle(&[
        (old, write(old, 2, 0, 0, &[7], 1)),
        (old, write(old, 3, 3, 0, &[8], 2)),
    ]);
    assert!(r.iter().all(|r| matches!(r, Reply::Send(Frame::Ok { .. }))));
    let (new, reply) = s.hello(&accepted_first(20, 21, 2, &[0, 1])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(chunks_of(&s), vec![(0, 21), (1, 21)], "chunk 3 is gone");
    let r = s.handle(&[(new, read(4, 0, 0, 2)), (new, read(5, 1, 0, 2))]);
    assert_eq!(blocks(&r[0]), vec![0, 0], "the old data is gone");
    assert_eq!(blocks(&r[1]), vec![0, 0]);
    assert_eq!(s.fenced_epoch(new), 21);
}

/// Without a first epoch, a leftover fenced above the epoch deposes the session, as before; a
/// volume whose first epoch is above it drops it.
#[test]
fn a_leftover_fenced_above_the_epoch_is_dropped_by_a_first_epoch_above_it() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(30, 1, &[0])).unwrap();
    s.handle(&[(old, write(old, 2, 0, 0, &[7], 1))]);
    let (_, reply) = s.hello(&accepted(21, 2, &[0])).unwrap();
    assert_eq!(reply, Frame::Stale { req: 1, fenced: 30 });
    let (new, reply) = s.hello(&accepted_first(40, 41, 3, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(blocks(&s.handle(&[(new, read(4, 0, 0, 1))])[0]), vec![0]);
}

/// An earlier volume of another chunk size no longer refuses the Hello: it is dropped first.
#[test]
fn a_leftover_of_another_geometry_is_dropped() {
    let mut s = service();
    let mut old = accepted(9, 1, &[0]);
    old.chunk_size = 2 * CHUNK;
    s.hello(&old).unwrap();
    let (_, reply) = s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(chunks_of(&s), vec![(0, 21)]);
    assert_eq!(s.store().chunks()[0].chunk_size, CHUNK);
}

/// A volume's own chunks are fenced above its first epoch: its next Hello, after a restart too,
/// deletes nothing.
#[test]
fn a_volume_keeps_its_own_chunks() {
    let mut s = service();
    let (sess, _) = s.hello(&accepted_first(20, 21, 1, &[0])).unwrap();
    s.handle(&[(sess, write(sess, 2, 0, 0, &[7], 1))]);
    let mut s = restart(s);
    let (sess, reply) = s.hello(&accepted_first(20, 22, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(chunks_of(&s), vec![(0, 22)]);
    assert_eq!(blocks(&s.handle(&[(sess, read(3, 0, 0, 1))])[0]), vec![7]);
}

/// A volume without a first epoch (created before it was recorded) is handled as before.
#[test]
fn without_a_first_epoch_nothing_is_dropped() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(9, 1, &[0, 3])).unwrap();
    s.handle(&[(old, write(old, 2, 0, 0, &[7], 1))]);
    let (sess, _) = s.hello(&accepted(10, 2, &[0])).unwrap();
    assert_eq!(chunks_of(&s), vec![(0, 10), (3, 10)]);
    assert_eq!(blocks(&s.handle(&[(sess, read(3, 0, 0, 1))])[0]), vec![7]);
}

/// The earlier volume's sessions end at the drop, and its tokens are stale.
#[test]
fn an_earlier_volumes_sessions_end_at_the_drop() {
    let mut s = service();
    let (old, _) = s.hello(&accepted(9, 1, &[0])).unwrap();
    s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    let r = s.handle(&[(old, write(old, 2, 0, 0, &[7], 1))]);
    assert!(matches!(&r[0], Reply::Nothing | Reply::Close(_)), "{r:?}");
    let (_, reply) = s.hello(&accepted(9, 3, &[0])).unwrap();
    assert_eq!(reply, Frame::Stale { req: 1, fenced: 21 });
}

/// An earlier volume that had a first epoch too: once the new volume has fenced here, its token
/// (version 2) is stale, and its Hello drops nothing of the new volume.
#[test]
fn an_earlier_volumes_version_2_token_is_stale_and_drops_nothing() {
    let mut s = service();
    let (old, _) = s.hello(&accepted_first(5, 9, 1, &[0])).unwrap();
    let r = s.handle(&[(old, write(old, 2, 0, 0, &[7], 1))]);
    assert_eq!(r, vec![Reply::Send(Frame::Ok { req: 2 })]);
    let (new, reply) = s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    let r = s.handle(&[(new, write(new, 3, 0, 0, &[8], 1))]);
    assert_eq!(r, vec![Reply::Send(Frame::Ok { req: 3 })]);
    let (_, reply) = s.hello(&accepted_first(5, 9, 3, &[0])).unwrap();
    assert_eq!(reply, Frame::Stale { req: 1, fenced: 21 });
    assert_eq!(chunks_of(&s), vec![(0, 21)]);
    assert_eq!(blocks(&s.handle(&[(new, read(4, 0, 0, 1))])[0]), vec![8]);
}

/// A drop whose commit fails fails the Hello and changes nothing in memory; once the store is
/// reopened, the next Hello drops the chunks.
#[test]
fn a_failed_drop_leaves_the_chunks_for_the_next_hello() {
    let mut s = deferred_service();
    let (old, _) = s.hello(&accepted(9, 1, &[0, 3])).unwrap();
    let uuid = volume_uuid("pvc-1");
    let id = s.vols[&uuid].id;
    s.store().device().fail_commit();
    assert!(s.hello(&accepted_first(20, 21, 2, &[0])).is_err());
    assert_eq!(s.vols[&uuid].id, id, "the volume is still known");
    assert_eq!(s.vols[&uuid].chunks, BTreeSet::from([0, 3]));
    assert_eq!(s.fenced_epoch(old), 9, "the core's fence is unchanged");

    let dev = s.into_store().into_device().into_inner();
    let mut s = ReplicaService::new(Store::open(dev, pipeline_config()).unwrap());
    assert_eq!(chunks_of(&s), vec![(0, 9), (3, 9)]);
    let (_, reply) = s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(chunks_of(&s), vec![(0, 21)]);
}

/// A drop larger than one journal batch commits in several: a crash between two leaves only
/// chunks fenced below the first epoch, which the next Hello drops.
#[test]
fn a_crash_between_two_batches_of_a_drop_leaves_the_rest_for_the_next_hello() {
    // Enough chunk slots for more chunks than a 4 KiB batch deletes (252).
    const N: u64 = 300;
    let dev = MemDevice::new(32 << 30);
    let opts = FormatOptions {
        disk_uuid: Uuid([1; 16]),
        cluster_uuid: Uuid::NIL,
        format_nonce: 9,
        created_unix_secs: 0,
        layout: LayoutParams {
            journal_size: Some(16 * MIB),
            ..Default::default()
        },
        label: String::new(),
    };
    Store::format(&dev, &opts).unwrap();
    let small = StoreConfig {
        max_batch_bytes: 4096,
        ..StoreConfig::default()
    };
    let mut store = Store::open(dev, small.clone()).unwrap();
    let uuid = volume_uuid("pvc-1");
    for i in 0..N {
        let key = ChunkKey {
            volume: uuid,
            index: i,
        };
        store.create_chunk(key, CHUNK, N * CHUNK, 9).unwrap();
    }
    let mut s = ReplicaService::new(store);
    let mut a = accepted_first(20, 21, 1, &[0]);
    a.size = N * CHUNK;
    // The first batch's write and flush land; the second batch's write fails.
    s.store().device().fail_after(Some(2));
    assert!(s.hello(&a).is_err());

    let dev = s.into_store().into_device().crash_keeping(|_| false);
    let mut s = ReplicaService::new(Store::open(dev, small).unwrap());
    let left = chunks_of(&s);
    assert!(
        !left.is_empty() && (left.len() as u64) < N,
        "{} chunks left of {N}",
        left.len()
    );
    assert!(left.iter().all(|&(_, fenced)| fenced == 9));
    let (_, reply) = s.hello(&a).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert_eq!(chunks_of(&s), vec![(0, 21)]);
}

/// The drop lands an earlier session's commit in flight, and one staged behind it, first: their
/// writes are answered, then their chunks go.
#[test]
fn a_drop_lands_the_commits_in_flight_and_staged_first() {
    let mut s = deferred_service();
    let (old, _) = s.hello(&accepted(9, 1, &[0])).unwrap();
    assert!(s.start(&[(old, write(old, 2, 0, 0, &[1], 1))]).in_flight());
    assert_eq!(s.stage(&[(old, write(old, 3, 0, 64, &[2; 16], 2))]), 1);
    let (new, reply) = s.hello(&accepted_first(20, 21, 2, &[0])).unwrap();
    assert!(matches!(reply, Frame::Fenced { .. }), "{reply:?}");
    assert!(!s.store().device().in_flight());
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 2 })]));
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 3 })]));
    assert!(!s.commit_in_flight());
    assert_eq!(chunks_of(&s), vec![(0, 21)]);
    let r = s.handle(&[(new, read(4, 0, 0, 1)), (new, read(5, 0, 64, 1))]);
    assert_eq!(blocks(&r[0]), vec![0]);
    assert_eq!(blocks(&r[1]), vec![0]);
}

/// A service whose commits stay in flight until the test completes them, holding staged groups
/// (docs/issues/10).
fn held_service() -> ReplicaService<DeferredDevice> {
    let store = Store::open(DeferredDevice::new(formatted()), StoreConfig::default()).unwrap();
    let mut s = ReplicaService::new(store);
    s.set_hold_staged(true);
    s
}

#[test]
fn holding_stages_with_nothing_in_flight() {
    let mut s = held_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    assert!(!s.commit_in_flight());
    assert_eq!(
        s.stage(&[(sess, write(sess, 2, 0, 0, &[1; 16], 1))]),
        1,
        "a whole cluster"
    );
    assert!(!s.store().device().in_flight(), "held: no commit yet");
    assert!(s.launch());
    assert!(s.poll(false).is_none());
    assert_eq!(
        s.store().device().pending_writes(),
        1,
        "its batch only: the data was written when it was staged"
    );
    s.store().device().complete();
    assert_eq!(s.poll(false), Some(vec![Reply::Send(Frame::Ok { req: 2 })]));
    let r = s.handle(&[(sess, read(3, 0, 0, 16))]);
    assert_eq!(blocks(&r[0]), vec![1u8; 16]);
}

#[test]
fn a_held_group_with_no_writes_is_answered() {
    let mut s = held_service();
    let (old, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    s.hello(&accepted(2, 2, &[0])).unwrap();
    // The old session's write is answered by the replica (fenced), not written: the group has
    // nothing for the store, and nothing in flight would ever land to answer it.
    assert_eq!(s.stage(&[(old, write(old, 2, 0, 0, &[1; 16], 1))]), 1);
    assert!(s.launch(), "answered without a commit");
    assert!(!s.store().device().in_flight());
    let r = s.poll(false).expect("answered");
    assert_eq!(r.len(), 1);
    assert_ne!(r[0], Reply::Send(Frame::Ok { req: 2 }), "{:?}", r[0]);
    assert!(!s.commit_in_flight());
}

#[test]
fn a_held_group_whose_commit_cannot_start_is_answered_with_the_error() {
    let mut s = held_service();
    let (sess, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    assert!(
        s.start(&[(sess, write(sess, 2, 0, 0, &[1; 16], 1))])
            .in_flight()
    );
    assert_eq!(s.stage(&[(sess, write(sess, 3, 0, 16, &[2; 16], 2))]), 1);
    // The commit ahead fails: the store is poisoned, and the held group cannot start.
    s.store().device().fail_commit();
    let r = s.poll(false).expect("the failed commit answered");
    assert_ne!(r[0], Reply::Send(Frame::Ok { req: 2 }));
    assert!(s.launch(), "the held group is answered, not stranded");
    let r = s.poll(false).expect("answered with the error");
    assert_eq!(r.len(), 1);
    assert_ne!(r[0], Reply::Send(Frame::Ok { req: 3 }), "{:?}", r[0]);
    assert!(!s.commit_in_flight());
}

#[test]
fn a_staged_write_outside_its_chunk_is_refused_not_a_panic() {
    // A peer's whole-cluster write past the end of a chunk that has a mapping table: staging
    // must refuse it before touching the chunk's tables, from a current session or a fenced one
    // (the security review of docs/issues/10). It then goes the plain way, where it is refused too.
    let mut s = held_service();
    let (old, _) = s.hello(&accepted(1, 1, &[0])).unwrap();
    let (cur, _) = s.hello(&accepted(2, 2, &[0])).unwrap();
    assert!(
        s.start(&[(cur, write(cur, 2, 0, 0, &[1; 16], 1))])
            .in_flight()
    );
    s.store().device().complete();
    assert!(s.poll(false).is_some());
    for (sess, req) in [(cur, 3), (old, 4)] {
        let w = write(sess, req, 0, BLOCKS * 64, &[2; 16], 2);
        assert_eq!(s.stage(&[(sess, w.clone())]), 0, "session of request {req}");
        let r = s.handle(&[(sess, w)]);
        assert_ne!(r[0], Reply::Send(Frame::Ok { req }), "{:?}", r[0]);
    }
    assert!(!s.commit_in_flight());
    let r = s.handle(&[(cur, read(5, 0, 0, 16))]);
    assert_eq!(blocks(&r[0]), vec![1u8; 16], "the chunk is intact");
}

fn boot_id(attempt: u64) -> flaminio_repl::types::BootstrapId {
    flaminio_repl::types::BootstrapId {
        process_generation: 1,
        connection_id: 1,
        attempt,
    }
}

fn assignment(
    chunk: u32,
    role: flaminio_repl::types::Role,
    store: flaminio_repl::types::StoreId,
) -> flaminio_repl::msg::SessionAssignment {
    flaminio_repl::msg::SessionAssignment {
        chunk,
        role,
        ref_: flaminio_repl::types::ReplicaRef::new(0, store),
        operation: if role.creates_empty() {
            [7; 16]
        } else {
            [0; 16]
        },
        chunk_version: 1,
        snapshot_generation: 0,
        root_set_digest: [0; 32],
        pending_initial_count: u32::from(role == flaminio_repl::types::Role::Initial),
    }
}

fn drive_local(
    s: &mut ReplicaService<MemDevice>,
    id: flaminio_repl::types::BootstrapId,
    actions: Vec<flaminio_repl::replica::BootstrapAction>,
    rows: Vec<flaminio_repl::msg::SessionAssignment>,
    epoch: u64,
) -> Result<(SessionRef, Frame), String> {
    drive_sized(s, id, actions, rows, epoch, Committed::default())
}

/// [`drive_local`] with a grant that states the volume's committed geometry.
fn drive_sized(
    s: &mut ReplicaService<MemDevice>,
    id: flaminio_repl::types::BootstrapId,
    mut actions: Vec<flaminio_repl::replica::BootstrapAction>,
    rows: Vec<flaminio_repl::msg::SessionAssignment>,
    epoch: u64,
    committed: Committed,
) -> Result<(SessionRef, Frame), String> {
    let grant = [1u8; 32];
    let digest = [2u8; 32];
    loop {
        if actions.iter().any(|a| {
            matches!(
                a,
                flaminio_repl::replica::BootstrapAction::FencedIdentity { .. }
            )
        }) {
            let (sref, frame, _) = s.take_ready(id).ok_or("ready")?;
            return Ok((sref, frame));
        }
        if let Some(flaminio_repl::replica::BootstrapAction::Refused { reason, .. }) = actions
            .iter()
            .find(|a| matches!(a, flaminio_repl::replica::BootstrapAction::Refused { .. }))
        {
            return Err((*reason).into());
        }
        let Some(action) = actions.pop() else {
            return Err("bootstrap stalled".into());
        };
        match action {
            flaminio_repl::replica::BootstrapAction::OpenGrant { id, .. } => {
                actions.extend(s.grant_opened(id, grant, digest, 0));
            }
            flaminio_repl::replica::BootstrapAction::ReadGrantPage { id, grant, cursor } => {
                actions.extend(s.grant_page(
                    id,
                    flaminio_repl::replica::GrantPage {
                        grant,
                        cursor,
                        rows: rows.clone(),
                        next: rows.len() as u32,
                        complete: true,
                        digest,
                    },
                ));
            }
            flaminio_repl::replica::BootstrapAction::FinishGrant { id, grant, digest } => {
                let hello = s.hello_attempt(id).ok_or("attempt")?.hello.clone();
                actions.extend(s.grant_finished(
                    id,
                    flaminio_repl::msg::ReplicaGrantProof {
                        grant,
                        request_digest: digest,
                        floor_epoch: epoch,
                        store_generation: 1,
                        snapshot_revision: 1,
                        replica_gate: 1,
                        profile: hello.profile,
                        legacy_incarnation: hello.legacy_incarnation,
                    },
                    committed,
                ));
            }
            flaminio_repl::replica::BootstrapAction::CompleteInitialReplicas {
                id, action, ..
            } => {
                actions.extend(s.initial_completed(id, action, true));
            }
            flaminio_repl::replica::BootstrapAction::CancelGrant { .. } => {}
            other => actions.push(other),
        }
    }
}

fn start_local(
    s: &mut ReplicaService<MemDevice>,
    attempt: u64,
    epoch: u64,
    token_epoch: u64,
    chunks: &[u32],
) -> Result<
    (
        flaminio_repl::types::BootstrapId,
        Vec<flaminio_repl::replica::BootstrapAction>,
    ),
    String,
> {
    s.set_store_generation(1);
    let id = boot_id(attempt);
    let actions = s.begin_local_hello(
        id,
        1,
        epoch,
        1,
        1,
        "pvc-1",
        4 * CHUNK,
        CHUNK,
        chunks,
        token_epoch,
        1,
        [0; 16],
        "fl-a",
        &[],
    )?;
    Ok((id, actions))
}

#[test]
fn identity_hello_refuses_old_token_before_mutation() {
    let mut s = service();
    let before = s.store().chunks();
    let (id, actions) = start_local(&mut s, 1, 3, 2, &[0]).unwrap();
    let store = s.store_id();
    let err = drive_local(
        &mut s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Initial, store)],
        3,
    )
    .unwrap_err();
    assert_eq!(err, "token");
    assert_eq!(s.store().chunks(), before);
    assert!(s.take_ready(id).is_none());
}

#[test]
fn member_hello_never_recreates_a_missing_chunk() {
    let mut s = service();
    let (id, actions) = start_local(&mut s, 1, 3, 3, &[0]).unwrap();
    let store = s.store_id();
    let err = drive_local(
        &mut s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Member, store)],
        3,
    )
    .unwrap_err();
    assert_eq!(err, "missing_member");
    assert!(s.store().chunks().is_empty());
}

fn earn_initial(s: &mut ReplicaService<MemDevice>, attempt: u64, epoch: u64) {
    let (id, actions) = start_local(s, attempt, epoch, epoch, &[0]).unwrap();
    let store = s.store_id();
    let err = drive_local(
        s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Initial, store)],
        epoch,
    )
    .unwrap_err();
    assert_eq!(err, "initial_complete_reopen");
    assert_eq!(s.volume_fence("pvc-1"), epoch);
    assert_eq!(s.store().chunks().len(), 1);
}

fn open_member(s: &mut ReplicaService<MemDevice>, attempt: u64, epoch: u64) -> SessionRef {
    let (id, actions) = start_local(s, attempt, epoch, epoch, &[0]).unwrap();
    let store = s.store_id();
    let (sess, reply) = drive_local(
        s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Member, store)],
        epoch,
    )
    .unwrap();
    assert!(
        matches!(reply, Frame::FencedIdentity { epoch: e, .. } if e == epoch),
        "{reply:?}"
    );
    sess
}

#[test]
fn initial_hello_creates_then_member_reopen_and_fence_survives_restart() {
    let mut s = service();
    earn_initial(&mut s, 1, 3);
    let sess = open_member(&mut s, 2, 3);
    assert_eq!(s.fenced_epoch(sess), 3);

    let mut s = restart(s);
    s.set_store_generation(1);
    assert_eq!(s.volume_fence("pvc-1"), 3);
    let sess = open_member(&mut s, 3, 4);
    let r = s.handle(&[(sess, Frame::BeginResync { req: 2, chunk: 1 })]);
    assert_eq!(r, vec![Reply::Nothing]);
    assert_eq!(s.store().chunks().len(), 1);
}

#[test]
fn wrong_uuid_grant_row_creates_nothing() {
    let mut s = service();
    let (id, actions) = start_local(&mut s, 1, 3, 3, &[0]).unwrap();
    let err = drive_local(
        &mut s,
        id,
        actions,
        vec![assignment(0, flaminio_repl::types::Role::Initial, [9; 16])],
        3,
    )
    .unwrap_err();
    assert_eq!(err, "row");
    assert!(s.store().chunks().is_empty());
}

#[test]
fn cancelled_hello_ignores_late_grant_callbacks() {
    let mut s = service();
    let (id, _) = start_local(&mut s, 1, 3, 3, &[0]).unwrap();
    let _ = s.cancel_hello(id, "disconnect");
    let late = s.grant_opened(id, [1; 32], [2; 32], 0);
    assert!(late.iter().all(|a| !matches!(
        a,
        flaminio_repl::replica::BootstrapAction::FencedIdentity { .. }
    )));
    assert!(s.take_ready(id).is_none());
    assert!(s.store().chunks().is_empty());
}

#[test]
fn fast_read_admission_and_completion_check_store_identity() {
    let mut s = service();
    earn_initial(&mut s, 1, 3);
    let sess = open_member(&mut s, 2, 3);
    assert!(matches!(
        s.admit_read(sess, 2, 0, flaminio_repl::extent::Extent::new(0, 1)),
        Admit::Read { .. }
    ));
    assert!(s.still_fenced_at(sess));
    let mut stale = sess;
    stale.store_generation = 99;
    assert!(!s.still_fenced_at(stale));
    assert!(matches!(
        s.admit_read(stale, 3, 0, flaminio_repl::extent::Extent::new(0, 1)),
        Admit::Reply(Reply::Nothing)
    ));
}

#[test]
fn snapshot_and_root_profiles_refuse_before_allocation() {
    let mut s = service();
    s.set_store_generation(1);
    let err = s
        .begin_remote_hello(
            &flaminio_net::session::AcceptedIdentity {
                peer_node: "fl-a".into(),
                req: 1,
                epoch: 3,
                session: 1,
                first_epoch: 1,
                profile: flaminio_repl::types::Profile::Snapshot,
                mode: 0,
                claims: flaminio_net::token::IdentityClaims {
                    volume: "pvc-1".into(),
                    epoch: 3,
                    node: "fl-a".into(),
                    issued_at: 0,
                    first_epoch: 1,
                    legacy_incarnation: [0; 16],
                    version: 2,
                },
                size: 4 * CHUNK,
                chunk_size: CHUNK,
                chunks: vec![0],
                receiver_node: "fl-b".into(),
                store: s.store_id(),
                store_generation: 1,
                volume: "pvc-1".into(),
                token: vec![],
            },
            boot_id(1),
            0,
            1,
        )
        .unwrap_err();
    assert!(err.contains("unsupported"), "{err}");
    assert!(s.store().chunks().is_empty());

    let err = s
        .begin_remote_hello(
            &flaminio_net::session::AcceptedIdentity {
                peer_node: "fl-a".into(),
                req: 1,
                epoch: 3,
                session: 1,
                first_epoch: 1,
                profile: flaminio_repl::types::Profile::Roots,
                mode: 0,
                claims: flaminio_net::token::IdentityClaims {
                    volume: "pvc-1".into(),
                    epoch: 3,
                    node: "fl-a".into(),
                    issued_at: 0,
                    first_epoch: 1,
                    legacy_incarnation: [0; 16],
                    version: 2,
                },
                size: 4 * CHUNK,
                chunk_size: CHUNK,
                chunks: vec![0],
                receiver_node: "fl-b".into(),
                store: s.store_id(),
                store_generation: 1,
                volume: "pvc-1".into(),
                token: vec![],
            },
            boot_id(2),
            0,
            1,
        )
        .unwrap_err();
    assert!(err.contains("unsupported"), "{err}");
    assert!(s.store().chunks().is_empty());
}

#[test]
fn hello_helper_keeps_first_epoch_zero() {
    let mut s = service();
    s.set_store_generation(1);
    let mut a = accepted(3, 1, &[0]);
    a.claims.first_epoch = 0;
    a.claims.legacy_incarnation = [4; 16];
    let err = s.hello(&a).unwrap_err();
    assert!(
        err.contains("legacy")
            || err.contains("grant")
            || err.contains("token")
            || err == "profile",
        "{err}"
    );
    let (id, actions) = {
        let id = boot_id(9);
        let actions = s
            .begin_local_hello(
                id,
                1,
                3,
                1,
                0,
                "pvc-1",
                4 * CHUNK,
                CHUNK,
                &[0],
                3,
                0,
                [4; 16],
                "fl-a",
                &[],
            )
            .unwrap();
        (id, actions)
    };
    let attempt = s.hello_attempt(id).unwrap();
    assert_eq!(attempt.hello.first_epoch, 0);
    assert_eq!(
        attempt.hello.profile,
        flaminio_repl::types::Profile::LegacyOrdinary
    );
    let _ = actions;
}

/// A volume enrolled from the old format: its copies carry no first epoch, and none is deleted,
/// created or fenced below what they already hold, on the store itself.
#[test]
fn an_enrolled_volumes_copies_survive_its_sessions() {
    use flaminio_repl::types::Role;
    let mut s = ReplicaService::new(store_with_chunks(&[("pvc-1", &[0, 1])], 3));
    let open = |s: &mut ReplicaService<MemDevice>, attempt, epoch, role| {
        s.set_store_generation(1);
        let id = boot_id(attempt);
        let actions = s
            .begin_local_hello(
                id,
                1,
                epoch,
                attempt,
                0,
                "pvc-1",
                6 * CHUNK,
                CHUNK,
                &[0, 1],
                epoch,
                0,
                [4; 16],
                "fl-a",
                &[],
            )
            .unwrap();
        let store = s.store_id();
        let rows = vec![assignment(0, role, store), assignment(1, role, store)];
        drive_local(s, id, actions, rows, epoch)
    };
    let copies = |s: &ReplicaService<MemDevice>| {
        let chunks = s.store().chunks().into_iter();
        chunks.map(|c| (c.key, c.fenced_epoch)).collect::<Vec<_>>()
    };
    let at = |epoch| {
        [0, 1].map(|index| {
            (
                ChunkKey {
                    volume: volume_uuid("pvc-1"),
                    index,
                },
                epoch,
            )
        })
    };
    assert_eq!(copies(&s), at(3));
    let (sess, _) = open(&mut s, 1, 5, Role::Member).unwrap();
    assert_eq!(copies(&s), at(5));
    let r = s.handle(&[(sess, write(sess, 2, 1, 4, &[7, 8], 0))]);
    assert_eq!(r, [Reply::Send(Frame::Ok { req: 2 })]);

    let mut s = restart(s);
    assert!(
        open(&mut s, 2, 4, Role::Member).is_err(),
        "an earlier epoch"
    );
    assert_eq!(
        open(&mut s, 3, 6, Role::Initial).unwrap_err(),
        "legacy_initial"
    );
    let (sess, _) = open(&mut s, 4, 6, Role::Member).unwrap();
    let r = s.handle(&[(sess, read(3, 1, 3, 4))]);
    assert_eq!(blocks(&r[0]), [0, 7, 8, 0]);
    assert_eq!(copies(&s), at(6));
}

#[test]
fn missing_or_noncanonical_grant_ref_is_refused() {
    let store = [0xab; 16];
    let mut row = pb::SessionAssignment {
        chunk: 0,
        role: pb::Role::Member as i32,
        r#ref: None,
        ..Default::default()
    };
    assert!(assignment_from_pb(&row, 0, store).is_err());
    row.r#ref = Some(pb::ReplicaRef {
        node: "fl-a".into(),
        device_uuid: "abababababababababababababababab".into(),
    });
    assert!(assignment_from_pb(&row, 0, store).is_err());
    row.r#ref = Some(pb::ReplicaRef {
        node: "fl-a".into(),
        device_uuid: flaminio_format::Uuid(store).to_string().to_uppercase(),
    });
    assert!(assignment_from_pb(&row, 0, store).is_err());
}

#[test]
fn cancelled_hello_drops_the_attempt() {
    let mut s = service();
    let (id, _) = start_local(&mut s, 1, 3, 3, &[0]).unwrap();
    assert!(s.hello_attempt(id).is_some());
    s.cancel_hello(id, "refused");
    assert!(s.hello_attempt(id).is_none());
}

/// Two Hellos of one target overlap and the older one's grant arrives last.
#[test]
fn older_hello_finishing_last_leaves_the_newer_session() {
    use flaminio_repl::types::Role;
    let mut s = service();
    earn_initial(&mut s, 1, 3);
    let store = s.store_id();
    let begin = |s: &mut ReplicaService<MemDevice>, n: u64, session: u64| {
        let id = boot_id(n);
        let actions = s
            .begin_local_hello(
                id,
                1,
                3,
                session,
                1,
                "pvc-1",
                4 * CHUNK,
                CHUNK,
                &[0],
                3,
                1,
                [0; 16],
                "fl-a",
                &[],
            )
            .unwrap();
        (id, actions)
    };
    let member = || vec![assignment(0, Role::Member, store)];
    let (old, old_actions) = begin(&mut s, 10, 5);
    let (new, new_actions) = begin(&mut s, 11, 6);
    let (sref, _) = drive_local(&mut s, new, new_actions, member(), 3).unwrap();
    assert_eq!(
        drive_local(&mut s, old, old_actions, member(), 3).unwrap_err(),
        "superseded"
    );
    assert!(matches!(
        s.admit_read(sref, 2, 0, Extent::new(0, 1)),
        Admit::Read { .. }
    ));
}

/// Whoever says what size a volume has that has no chunk here binds no later Hello by it.
#[test]
fn a_volume_with_no_chunk_here_has_no_geometry_yet() {
    use flaminio_repl::types::Role::{MoveDest, NotHeld};
    let mut s = service();
    s.set_store_generation(1);
    let store = s.store_id();
    let begin = |s: &mut ReplicaService<MemDevice>, n: u64, epoch: u64, count: u64, chunk: u32| {
        let id = boot_id(n);
        let (first, lid) = (1, [0; 16]);
        let size = count * CHUNK;
        let chunks = [chunk];
        s.begin_local_hello(
            id,
            1,
            epoch,
            n,
            first,
            "pvc-1",
            size,
            CHUNK,
            &chunks,
            epoch,
            first,
            lid,
            "fl-a",
            &[],
        )
        .map(|actions| (id, actions))
    };
    let mut go = |n, epoch, count, role| {
        let (id, actions) = begin(&mut s, n, epoch, count, 0)?;
        drive_local(&mut s, id, actions, vec![assignment(0, role, store)], epoch).map(|_| ())
    };
    assert_eq!(go(1, 3, 8, NotHeld), Ok(()));
    assert_eq!(go(2, 4, 4, NotHeld), Ok(()));
    // Of two that are under way at once, the one that creates the first chunk binds the other.
    let (late, late_actions) = begin(&mut s, 3, 5, 4, 1).unwrap();
    let (id, actions) = begin(&mut s, 4, 5, 8, 0).unwrap();
    let rows = vec![assignment(0, MoveDest, store)];
    drive_local(&mut s, id, actions, rows, 5).unwrap();
    let rows = vec![assignment(1, MoveDest, store)];
    let refused = drive_local(&mut s, late, late_actions, rows, 5);
    assert_eq!(refused.unwrap_err(), "geometry");
    let why = begin(&mut s, 5, 6, 4, 0).unwrap_err();
    assert!(why.contains("33554432 bytes"), "{why}");
    let held: Vec<_> = s.copies(None).iter().map(|c| c.index).collect();
    assert_eq!(held, [0]);
    assert_eq!(s.vols[&volume_uuid("pvc-1")].size, 8 * CHUNK);
}

/// A grant of an older target that comes after a newer one's session, on a node with no chunk of
/// the volume to keep the fence, creates and installs nothing.
#[test]
fn a_late_grant_does_not_pass_a_fence_in_memory() {
    use flaminio_repl::types::Role::{MoveDest, NotHeld};
    for (role, dropped) in [
        (NotHeld, false),
        (NotHeld, true),
        (MoveDest, false),
        (MoveDest, true),
    ] {
        let mut s = service();
        let store = s.store_id();
        let (old, old_actions) = start_local(&mut s, 1, 2, 2, &[0]).unwrap();
        let (new, actions) = start_local(&mut s, 2, 3, 3, &[1]).unwrap();
        let rows = vec![assignment(1, NotHeld, store)];
        let (sref, _) = drive_local(&mut s, new, actions, rows, 3).unwrap();
        if dropped {
            s.drop_session(sref);
        }
        let rows = vec![assignment(0, role, store)];
        let refused = drive_local(&mut s, old, old_actions, rows, 2);
        assert_eq!(refused.unwrap_err(), "fence", "{role:?} {dropped}");
        assert_eq!(s.copies(None), [], "{role:?} {dropped}: created a chunk");
        assert_eq!(s.session_current(sref), !dropped, "{role:?}");
        assert_eq!(s.core.session_identity(sref.vol).is_some(), !dropped);
    }
}

/// A Hello of `pvc-1` for the growth tests, by the paths of production.
#[derive(Clone, Copy)]
struct Grown {
    remote: bool,
    first: u64,
    epoch: u64,
    session: u64,
    /// The volume's size, in chunks.
    count: u64,
}

fn begin_grown(
    s: &mut ReplicaService<MemDevice>,
    h: Grown,
    chunks: &[u32],
) -> Result<(BootstrapId, Vec<BootstrapAction>), String> {
    begin_chunked(s, h, CHUNK, chunks)
}

fn begin_chunked(
    s: &mut ReplicaService<MemDevice>,
    h: Grown,
    chunk_size: u64,
    chunks: &[u32],
) -> Result<(BootstrapId, Vec<BootstrapAction>), String> {
    s.set_store_generation(1);
    let id = boot_id(h.epoch * 100 + h.session);
    let size = h.count * chunk_size;
    let (profile, lid) = match h.first {
        0 => (Profile::LegacyOrdinary, [4; 16]),
        _ => (Profile::Ordinary, [0; 16]),
    };
    if !h.remote {
        return s
            .begin_local_hello(
                id,
                1,
                h.epoch,
                h.session,
                h.first,
                "pvc-1",
                size,
                chunk_size,
                chunks,
                h.epoch,
                h.first,
                lid,
                "fl-b",
                &[],
            )
            .map(|actions| (id, actions));
    }
    let hello = AcceptedIdentity {
        peer_node: "fl-a".into(),
        req: 1,
        epoch: h.epoch,
        session: h.session,
        first_epoch: h.first,
        profile,
        mode: 0,
        claims: flaminio_net::token::IdentityClaims {
            volume: "pvc-1".into(),
            epoch: h.epoch,
            node: "fl-a".into(),
            issued_at: 0,
            first_epoch: h.first,
            legacy_incarnation: lid,
            version: if h.first == 0 { 3 } else { 2 },
        },
        size,
        chunk_size,
        chunks: chunks.to_vec(),
        receiver_node: "fl-b".into(),
        store: s.store_id(),
        store_generation: 1,
        volume: "pvc-1".into(),
        token: vec![],
    };
    s.begin_remote_hello(&hello, id, 0, 1)
        .map(|actions| (id, actions))
}

fn finish_grown(
    s: &mut ReplicaService<MemDevice>,
    h: Grown,
    (id, actions): (BootstrapId, Vec<BootstrapAction>),
    rows: &[(u32, Role)],
) -> Result<SessionRef, String> {
    let store = s.store_id();
    let rows = rows.iter().map(|&(c, role)| assignment(c, role, store));
    drive_local(s, id, actions, rows.collect(), h.epoch).map(|(session, _)| session)
}

fn open_grown(
    s: &mut ReplicaService<MemDevice>,
    h: Grown,
    rows: &[(u32, Role)],
) -> Result<SessionRef, String> {
    let chunks: Vec<_> = rows.iter().map(|row| row.0).collect();
    let begun = begin_grown(s, h, &chunks)?;
    finish_grown(s, h, begun, rows)
}

/// The size of `pvc-1` that the replica knows, in chunks.
fn known(s: &ReplicaService<MemDevice>) -> u64 {
    s.vols[&volume_uuid("pvc-1")].size / CHUNK
}

/// `pvc-1` with 4 chunks at epoch 3, two of them here and earned.
fn before_growth(s: &mut ReplicaService<MemDevice>, h: Grown) -> SessionRef {
    let initial = [(0, Role::Initial), (1, Role::Initial)];
    assert_eq!(
        open_grown(s, h, &initial).unwrap_err(),
        "initial_complete_reopen"
    );
    let h = Grown { session: 2, ..h };
    open_grown(s, h, &[(0, Role::Member), (1, Role::Member)]).unwrap()
}

const SMALL: Grown = Grown {
    remote: false,
    first: 1,
    epoch: 3,
    session: 1,
    count: 4,
};

/// Fills the store with another volume's chunks, but for `free` slots.
fn fill(s: &mut ReplicaService<MemDevice>, free: u64) {
    let slots = s.store.superblock().layout.chunk_slots;
    let used = s.store.chunks().len() as u64;
    for index in 0..slots - used - free {
        let key = ChunkKey {
            volume: volume_uuid("other"),
            index,
        };
        s.store.create_chunk(key, CHUNK, slots * CHUNK, 1).unwrap();
    }
}

#[test]
fn a_larger_hello_raises_the_size_once_its_copies_are_durable() {
    for remote in [false, true] {
        let mut s = service();
        let small = Grown { remote, ..SMALL };
        let sess = before_growth(&mut s, small);
        let r = s.handle(&[(sess, write(sess, 2, 1, 0, &[7], 1))]);
        assert_eq!(r, [Reply::Send(Frame::Ok { req: 2 })]);

        let large = Grown {
            epoch: 5,
            count: 6,
            ..small
        };
        let suffix = |role| [(0, Role::Member), (1, Role::Member), (5, role)];
        assert_eq!(
            open_grown(&mut s, large, &suffix(Role::Initial)).unwrap_err(),
            "initial_complete_reopen"
        );
        assert_eq!(known(&s), 4, "no session has this size yet");
        let large = Grown {
            session: 2,
            ..large
        };
        let sess = open_grown(&mut s, large, &suffix(Role::Member)).unwrap();
        assert_eq!(known(&s), 6);
        assert_eq!(chunks_of(&s), [(0, 5), (1, 5), (5, 5)]);
        let r = s.handle(&[
            (sess, write(sess, 3, 5, 0, &[8], 1)),
            (sess, read(4, 1, 0, 1)),
        ]);
        assert_eq!(blocks(&r[1]), [7], "the old data stays");

        // The chunks recorded different sizes, and the replica still knows the larger one.
        let mut s = restart(s);
        assert!(s.unsupported.is_empty());
        assert_eq!(known(&s), 6);
        for epoch in [5, 6] {
            let h = Grown {
                epoch,
                session: 3,
                ..small
            };
            let why = begin_grown(&mut s, h, &[0, 1]).unwrap_err();
            assert!(why.contains("exists here with 25165824 bytes"), "{why}");
        }
        let h = Grown { epoch: 4, ..small };
        let stale = open_grown(&mut s, h, &[(0, Role::Member), (1, Role::Member)]);
        assert_eq!(stale.unwrap_err(), "stale", "the target before the growth");
        assert_eq!(chunks_of(&s), [(0, 5), (1, 5), (5, 5)]);
        let h = Grown { epoch: 6, ..large };
        let sess = open_grown(&mut s, h, &suffix(Role::Member)).unwrap();
        let r = s.handle(&[(sess, read(5, 5, 0, 1)), (sess, read(6, 1, 0, 1))]);
        assert_eq!((blocks(&r[0]), blocks(&r[1])), (vec![8], vec![7]));
    }
}

#[test]
fn a_stale_larger_hello_changes_nothing() {
    for remote in [false, true] {
        let mut s = service();
        let small = Grown { remote, ..SMALL };
        let sess = before_growth(&mut s, small);
        let before = s.store().chunks();
        let mutations = s.store().device().mutations();
        let h = Grown {
            epoch: 2,
            count: 6,
            ..small
        };
        let rows = [(0, Role::Member), (1, Role::Member), (5, Role::Initial)];
        assert_eq!(open_grown(&mut s, h, &rows).unwrap_err(), "stale");
        assert_eq!(known(&s), 4);
        assert_eq!(s.store().chunks(), before);
        assert_eq!(s.store().device().mutations(), mutations);
        assert_eq!(s.fenced_epoch(sess), 3);
        assert!(s.session_current(sess));
    }
}

#[test]
fn a_superseded_larger_hello_does_not_raise_the_size() {
    let mut s = service();
    before_growth(&mut s, SMALL);
    let rows = [(0, Role::Member), (1, Role::Member)];
    let old = Grown {
        session: 5,
        count: 6,
        ..SMALL
    };
    let begun = begin_grown(&mut s, old, &[0, 1]).unwrap();
    let new = Grown {
        session: 6,
        ..SMALL
    };
    let sess = open_grown(&mut s, new, &rows).unwrap();
    let late = finish_grown(&mut s, old, begun, &rows);
    assert_eq!(late.unwrap_err(), "superseded");
    assert_eq!(known(&s), 4);
    assert!(s.session_current(sess));
}

#[test]
fn a_failed_creation_keeps_the_old_size() {
    let large = Grown {
        epoch: 5,
        count: 6,
        ..SMALL
    };
    let rows = |role| [(0, Role::Member), (1, Role::Member), (4, role), (5, role)];
    // What the fence and the first new chunk write, so that the second one's creation fails.
    let mut measure = service();
    before_growth(&mut measure, SMALL);
    let before = measure.store().device().mutations();
    open_grown(&mut measure, large, &rows(Role::Initial)[..3]).unwrap_err();
    let first = measure.store().device().mutations() - before;

    let mut s = service();
    before_growth(&mut s, SMALL);
    s.store().device().fail_after(Some(first));
    let failed = open_grown(&mut s, large, &rows(Role::Initial));
    assert_eq!(failed.unwrap_err(), "create");
    assert_eq!(known(&s), 4);
    s.store().device().fail_after(None);

    let mut s = restart(s);
    assert_eq!(chunks_of(&s), [(0, 5), (1, 5), (4, 5)]);
    let old = Grown { epoch: 4, ..SMALL };
    let stale = open_grown(&mut s, old, &[(0, Role::Member), (1, Role::Member)]);
    assert_eq!(stale.unwrap_err(), "stale");
    let again = Grown {
        session: 2,
        ..large
    };
    assert_eq!(
        open_grown(&mut s, again, &rows(Role::Initial)).unwrap_err(),
        "initial_complete_reopen"
    );
    let again = Grown {
        session: 3,
        ..large
    };
    open_grown(&mut s, again, &rows(Role::Member)).unwrap();
    assert_eq!(known(&s), 6);
    assert_eq!(chunks_of(&s), [(0, 5), (1, 5), (4, 5), (5, 5)]);
}

#[test]
fn recovery_takes_the_largest_size_and_refuses_damaged_ones() {
    let open = |chunks: &[(u64, u64, u64)]| {
        let mut store = store_on(formatted());
        for &(index, chunk_size, size) in chunks {
            let key = ChunkKey {
                volume: volume_uuid("pvc-1"),
                index,
            };
            store.create_chunk(key, chunk_size, size, 3).unwrap();
        }
        ReplicaService::new(store)
    };
    let small = (0, CHUNK, 4 * CHUNK);
    let large = (5, CHUNK, 6 * CHUNK);
    for chunks in [[small, large], [large, small]] {
        let s = open(&chunks);
        assert!(s.unsupported.is_empty());
        assert_eq!(known(&s), 6);
        assert_eq!(s.vols[&volume_uuid("pvc-1")].chunks, BTreeSet::from([0, 5]));
    }
    let whole = "volume size must be a positive whole number of chunks";
    for (bad, why) in [
        // Inside the largest size, but not inside its own.
        ((4, CHUNK, 4 * CHUNK), "chunk index outside stored volume"),
        ((6, CHUNK, 6 * CHUNK), "chunk index outside stored volume"),
        (
            (1 << 32, CHUNK, 6 * CHUNK),
            "chunk index outside stored volume",
        ),
        (
            (1, 2 * CHUNK, 6 * CHUNK),
            "inconsistent stored volume geometry",
        ),
        ((1, CHUNK, 0), whole),
        ((1, CHUNK, CHUNK + 4096), whole),
        (
            (1, CHUNK, 65_537 * CHUNK),
            "volume exceeds the 65,536 chunk limit",
        ),
    ] {
        for chunks in [[large, bad], [bad, large]] {
            let mut s = open(&chunks);
            let before = s.store().chunks();
            assert_eq!(
                s.unsupported.get(&volume_uuid("pvc-1")),
                Some(&why),
                "{bad:?}"
            );
            let h = Grown {
                epoch: 5,
                count: 6,
                ..SMALL
            };
            assert!(begin_grown(&mut s, h, &[0]).is_err(), "{bad:?}");
            assert_eq!(s.store().chunks(), before);
        }
    }
}

#[test]
fn a_full_replica_refuses_before_its_fence_moves() {
    let rows = |role| [(0, Role::Member), (1, Role::Member), (4, role), (5, role)];
    for remote in [false, true] {
        // Room for one of the two new chunks: in the store's slots, then in the volume's budget.
        for budget in [UNCERTAINTY_BUDGET, 3] {
            let mut s = ReplicaService::with_budget(store_on(formatted()), budget);
            let small = Grown { remote, ..SMALL };
            let sess = before_growth(&mut s, small);
            if budget == UNCERTAINTY_BUDGET {
                fill(&mut s, 1);
            }
            let before = s.store().chunks();
            let mutations = s.store().device().mutations();
            let large = Grown {
                epoch: 5,
                count: 6,
                ..small
            };
            for (session, role) in [Role::Initial, Role::MoveDest, Role::ReplacementDest]
                .into_iter()
                .enumerate()
            {
                let h = Grown {
                    session: session as u64 + 1,
                    ..large
                };
                let refused = open_grown(&mut s, h, &rows(role));
                assert_eq!(refused.unwrap_err(), "slots", "{role:?}");
            }
            assert_eq!(s.store().chunks(), before, "no chunk or fence changed");
            assert_eq!(s.store().device().mutations(), mutations);
            assert_eq!(known(&s), 4);
            assert_eq!(s.fenced_epoch(sess), 3);
            assert!(s.session_current(sess), "the older session still serves");

            // What fits is taken: one new chunk uses the last slot, then none is needed.
            let h = Grown {
                session: 4,
                ..large
            };
            assert_eq!(
                open_grown(&mut s, h, &rows(Role::Initial)[..3]).unwrap_err(),
                "initial_complete_reopen"
            );
            // Its completion was lost: the copy is held, and the same grant needs no more room.
            let h = Grown {
                session: 5,
                ..large
            };
            assert_eq!(
                open_grown(&mut s, h, &rows(Role::Initial)[..3]).unwrap_err(),
                "initial_complete_reopen"
            );
            let h = Grown {
                session: 6,
                ..large
            };
            open_grown(&mut s, h, &rows(Role::Member)[..3]).unwrap();
            assert_eq!(known(&s), 6);
        }

        // A volume without a first epoch has no cleanup: its fence comes first.
        let mut s = ReplicaService::new(store_with_chunks(&[("pvc-1", &[0, 1])], 3));
        fill(&mut s, 1);
        let before = s.store().chunks();
        let mutations = s.store().device().mutations();
        let legacy = Grown {
            remote,
            first: 0,
            epoch: 5,
            session: 1,
            count: 6,
        };
        let refused = open_grown(&mut s, legacy, &rows(Role::MoveDest));
        assert_eq!(refused.unwrap_err(), "slots");
        assert_eq!(s.store().chunks(), before);
        assert_eq!(s.store().device().mutations(), mutations);
        assert_eq!(s.core.fenced(s.vols[&volume_uuid("pvc-1")].id), 3);
        let legacy = Grown {
            session: 2,
            ..legacy
        };
        open_grown(&mut s, legacy, &rows(Role::MoveDest)[..3]).unwrap();
    }
}

/// An attempt that a newer target fenced off is refused for that, whatever room there is: the
/// engine treats `slots` as a member that is merely missing. So is one of a false size.
#[test]
fn a_fenced_off_hello_is_not_refused_for_slots_or_size() {
    let mut s = service();
    before_growth(&mut s, SMALL);
    fill(&mut s, 0);
    let old = Grown {
        epoch: 4,
        count: 6,
        ..SMALL
    };
    let begun = begin_grown(&mut s, old, &[0, 1, 5]).unwrap();
    let members = [(0, Role::Member), (1, Role::Member)];
    open_grown(&mut s, Grown { epoch: 5, ..old }, &members).unwrap();
    let rows = [(0, Role::Member), (1, Role::Member), (5, Role::Initial)];
    let store = s.store_id();
    let rows = rows.map(|(c, role)| assignment(c, role, store)).to_vec();
    let stated = Committed {
        size: 5 * CHUNK,
        chunk_size: CHUNK,
    };
    let late = drive_sized(&mut s, begun.0, begun.1, rows, old.epoch, stated);
    assert_eq!(late.unwrap_err(), "fence");
}

#[test]
fn an_earlier_volumes_copies_count_as_free_slots() {
    let initial = [(0, Role::Initial), (1, Role::Initial), (2, Role::Initial)];
    for remote in [false, true] {
        let mut s = service();
        let small = Grown { remote, ..SMALL };
        before_growth(&mut s, small);
        fill(&mut s, 0);
        let before = s.store().chunks();
        let mutations = s.store().device().mutations();
        let new = Grown {
            first: 20,
            epoch: 21,
            ..small
        };
        // The cleanup would free two slots: three chunks do not fit, and it does not run.
        let refused = open_grown(&mut s, new, &initial);
        assert_eq!(refused.unwrap_err(), "slots");
        assert_eq!(s.store().chunks(), before);
        assert_eq!(s.store().device().mutations(), mutations);

        let new = Grown { session: 2, ..new };
        assert_eq!(
            open_grown(&mut s, new, &initial[..2]).unwrap_err(),
            "initial_complete_reopen"
        );
        assert_eq!(s.volume_fence("pvc-1"), 21);
        assert_eq!(s.store().chunks().len(), before.len());
    }
}

/// A target's word is not enough for a size: a false one would refuse every honest target after it,
/// and a chunk created by its session would keep it over a restart.
#[test]
fn a_size_beyond_the_committed_one_is_refused_before_anything_changes() {
    let committed = |s: &mut ReplicaService<MemDevice>, h: Grown, rows: &[(u32, Role)], size| {
        let chunks: Vec<_> = rows.iter().map(|row| row.0).collect();
        let (id, actions) = begin_grown(s, h, &chunks)?;
        let store = s.store_id();
        let rows = rows.iter().map(|&(c, role)| assignment(c, role, store));
        let stated = Committed {
            size: size * CHUNK,
            chunk_size: CHUNK,
        };
        drive_sized(s, id, actions, rows.collect(), h.epoch, stated).map(|(sess, _)| sess)
    };
    let members = [(0, Role::Member), (1, Role::Member)];
    for remote in [false, true] {
        for created in [
            None,
            Some(Role::Initial),
            Some(Role::MoveDest),
            Some(Role::ReplacementDest),
        ] {
            let mut s = service();
            let small = Grown { remote, ..SMALL };
            let sess = before_growth(&mut s, small);
            let before = s.store().chunks();
            let mutations = s.store().device().mutations();
            let mut rows = members.to_vec();
            rows.extend(created.map(|role| (2, role)));
            for (session, count) in [(1, 5), (2, 65_536)] {
                let lie = Grown {
                    epoch: 4,
                    session,
                    count,
                    ..small
                };
                let refused = committed(&mut s, lie, &rows, 4);
                assert_eq!(refused.unwrap_err(), "size", "{created:?} {count}");
            }
            // One of a later volume of the name does not run the cleanup either.
            let lie = Grown {
                first: 20,
                epoch: 21,
                count: 5,
                ..small
            };
            let refused = committed(&mut s, lie, &[(0, Role::Initial)], 4);
            assert_eq!(refused.unwrap_err(), "size");
            assert_eq!(s.store().chunks(), before);
            assert_eq!(s.store().device().mutations(), mutations);
            assert_eq!(known(&s), 4);
            assert_eq!(s.fenced_epoch(sess), 3);
            assert!(s.session_current(sess));

            // Honest targets: before a growth, one attached before it, and at the exact size.
            let honest = Grown { epoch: 5, ..small };
            committed(&mut s, honest, &members, 4).unwrap();
            let mut s = restart(s);
            assert_eq!(known(&s), 4);
            let older = Grown { epoch: 6, ..small };
            committed(&mut s, older, &members, 6).unwrap();
            let large = Grown {
                epoch: 7,
                count: 6,
                ..small
            };
            committed(&mut s, large, &members, 6).unwrap();
            assert_eq!(known(&s), 6);
            // A metadata service from before the growth states no size.
            let large = Grown { epoch: 8, ..large };
            committed(&mut s, large, &members, 0).unwrap();
        }
    }
}

/// The volume's first chunk here gives it its geometry: that one is checked too.
#[test]
fn a_false_geometry_does_not_create_the_first_chunk() {
    let lies = [(65_536, CHUNK), (2, 2 * CHUNK), (8, CHUNK / 2)];
    for (remote, role, (count, chunk_size)) in [false, true].into_iter().flat_map(|remote| {
        [Role::Initial, Role::MoveDest]
            .into_iter()
            .flat_map(move |role| lies.map(|lie| (remote, role, lie)))
    }) {
        let mut s = service();
        let mutations = s.store().device().mutations();
        let lie = Grown {
            remote,
            count,
            ..SMALL
        };
        let rows = vec![assignment(0, role, s.store_id())];
        let (id, actions) = begin_chunked(&mut s, lie, chunk_size, &[0]).unwrap();
        let stated = Committed {
            size: 4 * CHUNK,
            chunk_size: CHUNK,
        };
        let refused = drive_sized(&mut s, id, actions, rows, 3, stated);
        assert_eq!(
            refused.unwrap_err(),
            "size",
            "{role:?} {count} {chunk_size}"
        );
        assert!(s.store().chunks().is_empty());
        assert_eq!(s.store().device().mutations(), mutations);
        let vol = &s.vols[&volume_uuid("pvc-1")];
        assert!(vol.chunks.is_empty());
        assert_eq!(s.core.fenced(vol.id), 0);
        before_growth(
            &mut s,
            Grown {
                remote,
                epoch: 4,
                ..SMALL
            },
        );
        assert_eq!(known(&s), 4);
    }
}
