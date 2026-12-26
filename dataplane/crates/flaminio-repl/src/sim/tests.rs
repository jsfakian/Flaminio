//! Simulation campaigns and mutation checks.
//!
//! `FLAMINIO_SIM_SEEDS` sets how many seeds the campaign runs (default 200), and
//! `FLAMINIO_SIM_FIRST` the first one. A failing seed reproduces with `run_seed(seed)`.

use super::*;
use crate::meta::{IsrChange, MAX_CHANGES_PER_REQUEST};
use crate::msg::MAX_DIGEST_BLOCKS;

fn advance_scenario(sim: &mut Sim, until: u64) {
    while sim
        .events
        .peek()
        .is_some_and(|Reverse((at, _, _))| *at <= until)
    {
        assert!(sim.step());
    }
    sim.now = until;
}

fn wait_scenario(sim: &mut Sim, what: &str, done: impl Fn(&Sim) -> bool) {
    let deadline = sim.now + 10 * SEC;
    while !done(sim) {
        assert!(
            sim.now < deadline,
            "{what}: {}",
            sim.fail("scenario deadline")
        );
        assert!(sim.step(), "no event while waiting for {what}");
    }
}

fn scheduled_isr_changes(sim: &Sim) -> Vec<&[IsrChange]> {
    sim.payloads
        .iter()
        .filter_map(|event| match event {
            Some(Ev::Deliver(Packet {
                body:
                    Body::MetaReq {
                        body: MetaRequest::ChangeIsr { changes, .. },
                        ..
                    },
                ..
            })) => Some(changes.as_slice()),
            _ => None,
        })
        .collect()
}

fn start_scenario(sim: &mut Sim, node: NodeId) {
    let (view, credentials) = sim.attach(node).expect("authorized attach");
    sim.start_target(node, view, credentials);
}

fn take_scenario_packet(sim: &mut Sim, matches: impl Fn(&Packet) -> bool) -> Packet {
    let index = sim
        .payloads
        .iter()
        .position(|event| matches!(event, Some(Ev::Deliver(packet)) if matches(packet)))
        .expect("scheduled scenario packet");
    sim.events.retain(|Reverse((_, _, i))| *i != index);
    let Some(Ev::Deliver(packet)) = sim.payloads[index].take() else {
        unreachable!()
    };
    packet
}

fn pending_write_hole_scenario(bugs: Bugs) -> Result<Report, String> {
    let mut cfg = scenario_config(2, 1);
    cfg.blocks_per_chunk = 1;
    cfg.timing.refresh = 100 * MS;
    cfg.timing.reconnect = 10 * MS;
    let mut sim = Sim::scripted(cfg, vec![vec![0]], Vec::new()).with_bugs(bugs);
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initial target settled", |s| {
        s.settled() == Some(0)
    });
    let write = sim.submit(0, 0, Extent::new(0, 1), Some(42));
    let mut dropped = take_scenario_packet(
        &mut sim,
        |p| matches!(&p.body, Body::ToReplica(m) if matches!(m.body, crate::msg::Request::Write { .. })),
    );
    let Body::ToReplica(m) = &mut dropped.body else {
        unreachable!()
    };
    let crate::msg::Request::Write {
        prune: Some(bound), ..
    } = &mut m.body
    else {
        unreachable!()
    };
    bound.epoch += 1;
    sim.deliver(dropped);
    assert!(sim.history[write as usize].result.is_none());
    assert_eq!(sim.nodes[0].replica.block(VOL, 0, 0), Some(0));
    assert!(matches!(
        sim.meta.handle(&MetaRequest::MoveReplica {
            vol: VOL,
            chunk: 0,
            from: 0,
            to: 1
        }),
        MetaReply::Applied { .. }
    ));
    wait_scenario(&mut sim, "BeginResync request scheduled", |s| {
        s.payloads.iter().any(|event| {
            matches!(event, Some(Ev::Deliver(Packet { to: 1, body: Body::ToReplica(m), .. }))
                if matches!(m.body, crate::msg::Request::BeginResync { .. }))
        })
    });
    let begin = take_scenario_packet(&mut sim, |p| {
        p.to == 1
            && matches!(&p.body, Body::ToReplica(m) if matches!(m.body, crate::msg::Request::BeginResync { .. }))
    });
    let Body::ToReplica(m) = &begin.body else {
        unreachable!()
    };
    let begin_req = m.req;
    sim.deliver(begin);
    let ack = take_scenario_packet(&mut sim, |p| {
        p.from == 1 && matches!(&p.body, Body::FromReplica(m) if m.req == begin_req)
    });
    // The source retry completes while the destination's BeginResync Ack is delayed.
    // No request is sent to the destination until that Ack opens the replay/copy phase.
    // Delay later replies on this same generated stream too. The source times out first
    // and reconnects before the later BeginResync request's timeout.
    sim.last_delivery.insert((1, 0, ack.conn), sim.now + SEC);
    wait_scenario(&mut sim, "pending source write completed", |s| {
        s.history[write as usize].result.is_some()
    });
    assert!(matches!(
        sim.history[write as usize].result,
        Some((_, OpResult::Written))
    ));
    sim.at(sim.now + 500, Ev::Deliver(ack));
    sim.run_mut()
}

#[test]
fn catches_skipped_pending_resync_seed() {
    pending_write_hole_scenario(Bugs::default()).expect("clean hole scenario");
    let error = pending_write_hole_scenario(target(|b| b.skip_pending_resync_seed = true))
        .expect_err("missing seed was not caught");
    assert!(error.contains("not linearizable"), "{error}");
    eprintln!("snapshot seed omission: {}", error.lines().next().unwrap());
}

fn old_write_completion_scenario(bugs: Bugs) -> Result<Report, String> {
    let mut cfg = scenario_config(3, 1);
    cfg.chunks = 2;
    cfg.blocks_per_chunk = 1;
    cfg.timing.refresh = 10 * MS;
    cfg.timing.reconnect = 10 * MS;
    // The second chunk keeps node 1's session open while chunk 0 moves off and back.
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1], vec![1]], Vec::new()).with_bugs(bugs);
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initial target settled", |s| {
        s.settled() == Some(0)
    });
    sim.deferred_write_reply = Some(DeferredWriteReply {
        node: 1,
        completed: None,
    });
    let write = sim.submit(0, 0, Extent::new(0, 1), Some(42));
    let mut dropped = take_scenario_packet(&mut sim, |p| {
        p.to == 0
            && matches!(&p.body, Body::ToReplica(m) if matches!(m.body, crate::msg::Request::Write { .. }))
    });
    let Body::ToReplica(m) = &mut dropped.body else {
        unreachable!()
    };
    let crate::msg::Request::Write {
        prune: Some(bound), ..
    } = &mut m.body
    else {
        unreachable!()
    };
    bound.epoch += 1;
    sim.deliver(dropped);
    wait_scenario(&mut sim, "old Write completion deferred", |s| {
        s.deferred_write_reply.as_ref().unwrap().completed.is_some()
    });
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), Some(42));
    assert!(matches!(
        sim.meta.handle(&MetaRequest::MoveReplica {
            vol: VOL,
            chunk: 0,
            from: 1,
            to: 2
        }),
        MetaReply::Applied { .. }
    ));
    wait_scenario(&mut sim, "old replica removed", |s| {
        !s.meta.volume(VOL).unwrap().chunks[0].replicas.contains(&1)
    });
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), None);
    assert!(matches!(
        sim.meta.handle(&MetaRequest::MoveReplica {
            vol: VOL,
            chunk: 0,
            from: 2,
            to: 1
        }),
        MetaReply::Applied { .. }
    ));
    wait_scenario(&mut sim, "new filter Write replay scheduled", |s| {
        s.payloads.iter().any(|event| {
            matches!(event, Some(Ev::Deliver(Packet { to: 1, body: Body::ToReplica(m), .. }))
                if matches!(m.body, crate::msg::Request::Write { .. }))
        })
    });
    let mut replay = take_scenario_packet(&mut sim, |p| {
        p.to == 1
            && matches!(&p.body, Body::ToReplica(m) if matches!(m.body, crate::msg::Request::Write { .. }))
    });
    let Body::ToReplica(m) = &mut replay.body else {
        unreachable!()
    };
    let crate::msg::Request::Write {
        prune: Some(bound), ..
    } = &mut m.body
    else {
        unreachable!()
    };
    bound.epoch += 1;
    sim.deliver(replay);
    let until = sim.now + 10 * MS;
    advance_scenario(&mut sim, until);
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), Some(0));
    assert!(sim.history[write as usize].result.is_none());
    let deferred = sim.deferred_write_reply.take().unwrap();
    let (to, conn, reply) = deferred.completed.unwrap();
    sim.send(deferred.node, to, conn, Body::FromReplica(reply));
    wait_scenario(&mut sim, "source write retried and completed", |s| {
        s.history[write as usize].result.is_some()
    });
    assert!(matches!(
        sim.history[write as usize].result,
        Some((_, OpResult::Written))
    ));
    let read = sim.submit(0, 0, Extent::new(0, 1), None);
    wait_scenario(&mut sim, "read after acknowledged write", |s| {
        s.history[read as usize].result.is_some()
    });
    sim.run_mut()
}

fn large_scenario_config(chunks: u32, min_isr: usize) -> Config {
    let mut cfg = scenario_config(3, min_isr);
    cfg.chunks = chunks;
    cfg.blocks_per_chunk = 1;
    cfg.max_ops = 4_000;
    cfg.chaos = 20 * SEC;
    cfg.timing.meta_timeout = 60 * SEC;
    cfg
}

fn large_recovery(chunks: u32, moves: bool) -> Sim {
    use Action::*;
    let mut script = vec![
        (0, Attach(0)),
        (200 * MS, Write(0, 0, 0)),
        (300 * MS, Write(0, chunks - 1, 0)),
        (SEC, Cut(0, 1)),
        // Interrupt metadata while the failed peer's many chunk removals are pending.
        (1100 * MS, Cut(0, META)),
        (1500 * MS, Write(0, chunks - 1, 0)),
        (4 * SEC, Heal(0, META)),
        (6 * SEC, Heal(0, 1)),
        (8 * SEC, Attach(2)),
        (9 * SEC, Write(2, chunks / 2, 0)),
        (10 * SEC, Read(0, chunks - 1, 0)),
        (12 * SEC, Read(2, chunks - 1, 0)),
    ];
    if moves {
        script.push((7 * SEC, Write(0, chunks / 2, 0)));
    }
    let mut cfg = large_scenario_config(chunks, 1);
    cfg.timing.meta_timeout = SEC;
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1]; chunks as usize], script);
    if moves {
        for chunk in (0..chunks).step_by(2) {
            assert!(matches!(
                sim.meta.handle(&MetaRequest::MoveReplica {
                    vol: VOL,
                    chunk,
                    from: 1,
                    to: 2,
                }),
                MetaReply::Applied { .. }
            ));
        }
    }
    sim
}

#[test]
fn large_chunk_recovery_uses_production_metadata_batches() {
    for chunks in [65, 129] {
        for moves in [false, true] {
            let report = large_recovery(chunks, moves).run().unwrap();
            assert!(report.max_meta_batch > 0);
            assert!(report.max_meta_batch <= MAX_CHANGES_PER_REQUEST);
            assert!(report.completed >= chunks as usize);
            assert_eq!(report.final_epoch, 3); // birth epoch 1, then two Attach transitions.
        }
    }
}

#[test]
fn large_chunk_recovery_catches_unbounded_meta_batch() {
    let report = large_recovery(65, false)
        .with_bugs(target(|b| b.unbounded_meta_batch = true))
        .run()
        .unwrap();
    assert!(
        report.max_meta_batch > MAX_CHANGES_PER_REQUEST,
        "the emitted-size checker did not expose the original 65-chunk mutation"
    );
}

#[test]
fn simulator_refuses_oversized_isr_without_metadata_mutation() {
    let mut sim = Sim::scripted(
        large_scenario_config(65, 1),
        vec![vec![0, 1]; 65],
        Vec::new(),
    );
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initially settled target", |s| {
        s.settled().is_some()
    });
    let before = sim.meta.volume(VOL).unwrap().clone();
    let changes = (0..65)
        .map(|chunk| IsrChange {
            chunk,
            expected_ver: before.chunks[chunk as usize].isr_ver,
            new_isr: BTreeSet::from([0]),
            new_replicas: None,
        })
        .collect();
    sim.deliver(Packet {
        from: 0,
        to: META,
        to_inc: 0,
        conn: None,
        body: Body::MetaReq {
            req: u64::MAX,
            body: MetaRequest::ChangeIsr {
                vol: VOL,
                epoch: before.epoch,
                changes,
            },
        },
    });
    assert_eq!(sim.meta.volume(VOL), Some(&before));
    assert!(
        !sim.payloads.iter().any(|event| matches!(
            event,
            Some(Ev::Deliver(Packet {
                body: Body::MetaRep { req: u64::MAX, .. },
                ..
            }))
        )),
        "oversized refusal fabricated an authoritative success reply"
    );
}

#[test]
fn simulator_counts_an_oversized_emission_even_when_network_drops_it() {
    let mut sim = Sim::scripted(
        large_scenario_config(65, 1),
        vec![vec![0, 1]; 65],
        Vec::new(),
    )
    .with_bugs(target(|b| b.unbounded_meta_batch = true));
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initially settled target", |s| {
        s.settled().is_some()
    });
    let before = sim.meta.volume(VOL).unwrap().clone();
    sim.script_step(Action::Cut(0, META));
    sim.script_step(Action::Cut(0, 1));
    let at = sim.now + 2 * SEC;
    advance_scenario(&mut sim, at);
    assert_eq!(
        sim.report.max_meta_batch, 65,
        "a dropped oversized emission escaped the size checker"
    );
    assert!(
        scheduled_isr_changes(&sim).is_empty(),
        "proposal reached the service boundary"
    );
    assert_eq!(sim.meta.volume(VOL), Some(&before));
}

#[test]
fn large_recovery_learns_a_hidden_commit_after_reply_loss() {
    let mut cfg = large_scenario_config(129, 1);
    cfg.timing.meta_timeout = SEC;
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1]; 129], Vec::new());
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initially settled target", |s| {
        s.settled().is_some()
    });
    sim.script_step(Action::Cut(0, 1));
    wait_scenario(&mut sim, "first batch committed before its reply", |s| {
        s.meta.volume(VOL).unwrap().chunks[0].isr == BTreeSet::from([0])
    });
    assert_eq!(
        sim.meta
            .volume(VOL)
            .unwrap()
            .chunks
            .iter()
            .filter(|c| c.isr_ver == 1)
            .count(),
        64
    );
    assert!(
        sim.payloads.iter().any(|event| matches!(
            event,
            Some(Ev::Deliver(Packet {
                body: Body::MetaRep {
                    reply: MetaReply::Applied { .. },
                    ..
                },
                ..
            }))
        )),
        "no committed reply available to lose"
    );
    sim.script_step(Action::Cut(0, META));
    let at = sim.now + 500 * MS;
    advance_scenario(&mut sim, at);
    sim.script_step(Action::Heal(0, META));
    wait_scenario(
        &mut sim,
        "all batches recovered after the hidden commit",
        |s| {
            s.meta
                .volume(VOL)
                .unwrap()
                .chunks
                .iter()
                .all(|c| c.isr == BTreeSet::from([0]))
        },
    );
    assert!(
        sim.meta
            .volume(VOL)
            .unwrap()
            .chunks
            .iter()
            .all(|c| c.isr_ver == 1),
        "a hidden committed transition was applied twice"
    );
    sim.script_step(Action::Heal(0, 1));
    let report = sim.run_mut().unwrap();
    assert_eq!(report.max_meta_batch, MAX_CHANGES_PER_REQUEST);
}

/// A completion check stronger than final-value checking: the effective-quorum member has
/// not acknowledged this write, and its metadata removal/join is still deferred.
fn deferred_write_check(sim: &Sim, op: u64, member: NodeId) -> Result<(), &'static str> {
    let h = &sim.history[op as usize];
    if matches!(h.result, Some((_, OpResult::Written)))
        && sim.nodes[member as usize]
            .replica
            .block(VOL, h.chunk, h.ext.start)
            != h.write
    {
        return Err("deferred effective-quorum member lacks an acknowledged write");
    }
    Ok(())
}

fn deferred_shrink_scenario(early_ack: bool) -> (Sim, u64) {
    let mut sim = Sim::scripted(
        large_scenario_config(65, 1),
        vec![vec![0, 1]; 65],
        Vec::new(),
    )
    .with_bugs(target(|b| b.ack_before_shrink = early_ack));
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initially settled target", |s| {
        s.settled().is_some()
    });
    sim.script_step(Action::Slow(0, META, 30 * SEC));
    sim.script_step(Action::Cut(0, 1));
    let at = sim.now + 2 * SEC;
    advance_scenario(&mut sim, at);
    assert!(
        scheduled_isr_changes(&sim)
            .iter()
            .any(|changes| changes.len() == 64 && changes.iter().all(|c| c.chunk != 64))
    );
    assert_eq!(
        sim.nodes[0]
            .target
            .as_ref()
            .unwrap()
            .pending_membership()
            .len(),
        65
    );
    let op = sim.submit(0, 64, Extent::new(0, 1), Some(42));
    let at = sim.now + 10 * MS;
    advance_scenario(&mut sim, at);
    assert!(sim.meta.volume(VOL).unwrap().chunks[64].isr.contains(&1));
    (sim, op)
}

#[test]
fn deferred_chunk_simulation_catches_ack_before_shrink() {
    let (mut fixed, op) = deferred_shrink_scenario(false);
    assert_eq!(deferred_write_check(&fixed, op, 1), Ok(()));
    assert!(fixed.history[op as usize].result.is_none());
    fixed.script_step(Action::Heal(0, 1));
    fixed.script_step(Action::Slow(0, META, 500));
    fixed.run_mut().unwrap();
    let (broken, op) = deferred_shrink_scenario(true);
    assert_eq!(
        deferred_write_check(&broken, op, 1),
        Err("deferred effective-quorum member lacks an acknowledged write")
    );
}

fn deferred_join_scenario(late_join: bool) -> (Sim, u64) {
    let mut sim = Sim::scripted(
        large_scenario_config(65, 1),
        vec![vec![0, 1]; 65],
        Vec::new(),
    )
    .with_bugs(target(|b| b.late_join = late_join));
    for chunk in 0..65 {
        assert!(matches!(
            sim.meta.handle(&MetaRequest::ChangeIsr {
                vol: VOL,
                epoch: sim.first_epoch,
                changes: vec![IsrChange {
                    chunk,
                    expected_ver: 0,
                    new_isr: BTreeSet::from([0]),
                    new_replicas: None,
                }],
            }),
            MetaReply::Applied { .. }
        ));
    }
    sim.script_step(Action::Slow(0, META, 30 * SEC));
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "65 completed resyncs waiting for metadata", |s| {
        let pending = s.nodes[0].target.as_ref().unwrap().pending_membership();
        pending.len() == 65 && pending.iter().all(|(_, joining, _)| *joining == Some(1))
    });
    assert!(
        scheduled_isr_changes(&sim)
            .iter()
            .any(|changes| changes.iter().all(|c| c.chunk != 64))
    );
    sim.script_step(Action::Cut(0, 1));
    let op = sim.submit(0, 64, Extent::new(0, 1), Some(42));
    let at = sim.now + 10 * MS;
    advance_scenario(&mut sim, at);
    assert_eq!(
        sim.meta.volume(VOL).unwrap().chunks[64].isr,
        BTreeSet::from([0])
    );
    (sim, op)
}

#[test]
fn deferred_chunk_simulation_catches_late_join() {
    let (mut fixed, op) = deferred_join_scenario(false);
    assert_eq!(deferred_write_check(&fixed, op, 1), Ok(()));
    assert!(fixed.history[op as usize].result.is_none());
    fixed.script_step(Action::Heal(0, 1));
    fixed.script_step(Action::Slow(0, META, 500));
    fixed.run_mut().unwrap();
    let (broken, op) = deferred_join_scenario(true);
    assert_eq!(
        deferred_write_check(&broken, op, 1),
        Err("deferred effective-quorum member lacks an acknowledged write")
    );
}

fn deferred_move_scenario(early_drop: bool) -> Sim {
    let mut sim = Sim::scripted(
        large_scenario_config(65, 2),
        vec![vec![0, 1]; 65],
        Vec::new(),
    )
    .with_bugs(target(|b| b.drop_before_join = early_drop));
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initially settled target", |s| {
        s.settled().is_some()
    });
    let op = sim.submit(0, 64, Extent::new(0, 1), Some(42));
    wait_scenario(&mut sim, "write durable on original ISR", |s| {
        s.history[op as usize].result.is_some()
    });
    sim.script_step(Action::Cut(0, 2));
    for chunk in 0..65 {
        assert!(matches!(
            sim.meta.handle(&MetaRequest::MoveReplica {
                vol: VOL,
                chunk,
                from: 1,
                to: 2,
            }),
            MetaReply::Applied { .. }
        ));
    }
    start_scenario(&mut sim, 0);
    wait_scenario(
        &mut sim,
        "first 64 move additions leave chunk 64 deferred",
        |s| {
            scheduled_isr_changes(s)
                .iter()
                .any(|changes| changes.len() == 64 && changes.iter().all(|c| c.chunk != 64))
        },
    );
    let at = sim.now + 100 * MS;
    advance_scenario(&mut sim, at);
    sim
}

fn deferred_move_check(sim: &Sim) -> Result<(), &'static str> {
    let ch = &sim.meta.volume(VOL).unwrap().chunks[64];
    if !ch.replicas.contains(&1) && sim.nodes[2].replica.block(VOL, 64, 0) != Some(42) {
        return Err("move source removed before the deferred destination synchronized");
    }
    Ok(())
}

#[test]
fn deferred_chunk_simulation_catches_drop_before_join() {
    let mut fixed = deferred_move_scenario(false);
    assert_eq!(deferred_move_check(&fixed), Ok(()));
    assert!(
        fixed.meta.volume(VOL).unwrap().chunks[64]
            .replicas
            .contains(&1)
    );
    fixed.script_step(Action::Heal(0, 2));
    fixed.run_mut().unwrap();
    assert!(
        fixed
            .meta
            .volume(VOL)
            .unwrap()
            .chunks
            .iter()
            .all(|c| c.replicas == [0, 2] && c.isr.len() >= 2)
    );
    let broken = deferred_move_scenario(true);
    assert_eq!(
        deferred_move_check(&broken),
        Err("move source removed before the deferred destination synchronized")
    );
}

fn seeds() -> std::ops::Range<u64> {
    let var = |name, default| {
        std::env::var(name)
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(default)
    };
    let first = var("FLAMINIO_SIM_FIRST", 0);
    first..first + var("FLAMINIO_SIM_SEEDS", 200)
}

/// The campaign with resync probes of one block each, as the data plane splits a chunk larger
/// than [`MAX_MAPPED_BLOCKS`]: a resync starts only once every probe has answered.
#[test]
fn campaign_with_split_mapped_probes() {
    for seed in seeds() {
        let mut cfg = Config::random(seed);
        cfg.max_mapped = 1;
        if let Err(e) = Sim::new(seed, cfg).run() {
            panic!("seed {seed}: {e}");
        }
    }
}

/// The campaign with whole-chunk digest requests, as the data plane sends them.
#[test]
fn campaign_with_whole_chunk_digests() {
    for seed in seeds() {
        let mut cfg = Config::random(seed);
        cfg.max_digest = MAX_DIGEST_BLOCKS;
        if let Err(e) = Sim::new(seed, cfg).run() {
            panic!("seed {seed}: {e}");
        }
    }
}

#[test]
fn campaign() {
    let mut total = Report::default();
    let mut runs = 0;
    for seed in seeds() {
        let r = run_seed(seed).unwrap_or_else(|e| panic!("seed {seed}: {e}"));
        total.ops += r.ops;
        total.completed += r.completed;
        total.failovers += r.failovers;
        total.crashes += r.crashes;
        total.partitions += r.partitions;
        total.events += r.events;
        total.failed_local_reads += r.failed_local_reads;
        total.resync_summaries += r.resync_summaries;
        runs += 1;
    }
    assert!(total.resync_summaries > 0, "no resync was counted");
    eprintln!(
        "{runs} runs: {} ops ({} completed), {} failovers, {} crashes, {} partitions, {} events, \
         {} failed local reads",
        total.ops,
        total.completed,
        total.failovers,
        total.crashes,
        total.partitions,
        total.events,
        total.failed_local_reads
    );
}

fn bounded(seed: u64, budget: u32) -> Config {
    Config {
        uncertainty_budget: budget,
        ..more_chunks(seed)
    }
}

fn bounded_eight(seed: u64) -> Config {
    bounded(seed, 8)
}

fn bounded_sixteen(seed: u64) -> Config {
    bounded(seed, 16)
}

fn forged(seed: u64) -> Config {
    Config {
        forge_epoch_pct: 20,
        ..Config::random(seed)
    }
}

fn invalid_fenced(seed: u64) -> Config {
    Config {
        invalid_fenced_pct: 20,
        ..Config::random(seed)
    }
}

#[test]
fn small_uncertainty_budgets_cover_faults_and_repair() {
    for budget in [8, 16] {
        let mut total = Report::default();
        for seed in 0..200 {
            let r = Sim::new(seed, bounded(seed, budget))
                .run()
                .unwrap_or_else(|e| panic!("budget {budget}, seed {seed}: {e}"));
            total.uncertainty_checks += r.uncertainty_checks;
            total.coarsened_checks += r.coarsened_checks;
            total.restart_covered_reports += r.restart_covered_reports;
            total.accepted_write_attempts += r.accepted_write_attempts;
            total.repair_write_attempts += r.repair_write_attempts;
            total.uncertainty_prunes += r.uncertainty_prunes;
            total.uncertainty_settles += r.uncertainty_settles;
            total.crashes += r.crashes;
            total.partitions += r.partitions;
        }
        assert!(total.uncertainty_checks > total.accepted_write_attempts);
        assert!(total.coarsened_checks > 0, "budget {budget}: {total:?}");
        assert!(total.restart_covered_reports > 0, "{total:?}");
        assert!(total.repair_write_attempts > 0, "{total:?}");
        assert!(total.uncertainty_prunes > 0, "{total:?}");
        assert!(total.uncertainty_settles > 0, "{total:?}");
        assert!(total.crashes > 0 && total.partitions > 0, "{total:?}");
        eprintln!("200 bounded fault runs at B={budget}: {total:?}");
    }
}

#[test]
fn forged_epochs_leave_runs_clean() {
    let first = env_u64("FLAMINIO_SIM_FIRST").unwrap_or(0);
    let seeds = env_u64("FLAMINIO_SIM_SEEDS").unwrap_or(200);
    let mut injected = 0;
    for seed in first..first + seeds {
        let r = Sim::new(seed, forged(seed))
            .run()
            .unwrap_or_else(|e| panic!("forged seed {seed}: {e}"));
        injected += r.forged_epoch_requests;
    }
    assert!(injected > 0);
    eprintln!("{seeds} clean runs from seed {first} with {injected} forged-epoch requests at 20%");
}

#[test]
fn forged_epoch_resync_regressions_leave_runs_clean() {
    // Found while searching the old-acknowledgement mutation with pending replay enabled.
    // These are clean failures, not mutation catches; preserve them without excluding seeds.
    for seed in [1_833, 9_803, 14_081] {
        Sim::new(seed, forged(seed))
            .run()
            .unwrap_or_else(|e| panic!("forged resync seed {seed}: {e}"));
    }
}

#[test]
fn invalid_fenced_replies_leave_runs_clean() {
    let mut injected = 0;
    for seed in 0..200 {
        let r = Sim::new(seed, invalid_fenced(seed))
            .run()
            .unwrap_or_else(|e| panic!("invalid Fenced seed {seed}: {e}"));
        injected += r.invalid_fenced_replies;
    }
    assert!(injected > 0);
    eprintln!("200 clean runs with {injected} invalid Hello replies at 20%");
}

#[test]
fn invalid_fenced_grants_no_authority_before_retry() {
    let mut cfg = scenario_config(3, 1);
    cfg.uncertainty_budget = 8;
    cfg.invalid_fenced_pct = 100;
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1]], Vec::new());
    start_scenario(&mut sim, 0);
    let authority = |s: &Sim| {
        let target = s.nodes[0].target.as_ref().unwrap();
        [target.fenced_authority(0), target.fenced_authority(1)]
    };
    let before = authority(&sim);
    advance_scenario(&mut sim, 2 * MS);
    assert!(sim.report.invalid_fenced_replies >= 2);
    assert_eq!(sim.check_failure, None);
    assert_eq!(authority(&sim), before);
    assert!(sim.settled().is_none());
    sim.cfg.invalid_fenced_pct = 0;
    sim.run_mut().unwrap();
}

#[test]
fn pending_writes_coarsen_then_restart_and_repair_settle() {
    for budget in [8, 16] {
        let mut cfg = scenario_config(3, 1);
        cfg.uncertainty_budget = budget;
        cfg.blocks_per_chunk = budget + 4;
        cfg.client_every = (MS, 30 * MS);
        let mut sim = Sim::scripted(cfg, vec![vec![0, 1]], Vec::new());
        start_scenario(&mut sim, 0);
        wait_scenario(&mut sim, "initially settled target", |s| {
            s.settled().is_some()
        });
        // The local ISR member accepts every attempt while the remote member cannot yet
        // acknowledge any. No completion proof can advance past this pending window.
        sim.script_step(Action::Slow(0, 1, 30 * SEC));
        let pending: Vec<_> = (0..budget + 2)
            .map(|block| sim.submit(0, 0, Extent::new(block, 1), Some(block as Value + 1)))
            .collect();
        let at = sim.now + 10 * MS;
        advance_scenario(&mut sim, at);
        assert_eq!(sim.check_failure, None);
        for &op in &pending {
            let h = &sim.history[op as usize];
            assert!(
                h.result.is_none(),
                "write completed before remote durability"
            );
            assert_eq!(sim.nodes[0].replica.block(VOL, 0, h.ext.start), h.write);
            assert_eq!(sim.nodes[1].replica.block(VOL, 0, h.ext.start), Some(0));
        }
        assert!(sim.report.coarsened_checks > 0, "B={budget}");
        assert_eq!(
            sim.nodes[0].replica.core.report(VOL),
            vec![(0, vec![Extent::new(0, budget + 4)])]
        );
        let settled_before: u64 = sim.nodes.iter().map(|n| n.uncertainty.stats.settles).sum();
        sim.crash(0);
        sim.restart(0);
        start_scenario(&mut sim, 2);
        let r = sim.run_mut().unwrap();
        assert!(r.restart_covered_reports > 0, "{r:?}");
        assert!(r.repair_write_attempts > 0, "{r:?}");
        assert!(r.uncertainty_settles > settled_before, "{r:?}");
        assert!(
            pending
                .iter()
                .all(|&op| sim.history[op as usize].result.is_none())
        );
        eprintln!("pending/restart/repair at B={budget}: {r:?}");
    }
}

#[test]
fn bounded_faults_repeat_the_same_history_and_checks() {
    for budget in [8, 16] {
        for seed in 0..20 {
            let mut cfg = bounded(seed, budget);
            cfg.forge_epoch_pct = 20;
            cfg.invalid_fenced_pct = 20;
            let (first, first_history) = Sim::new(seed, cfg.clone()).run_with_history();
            let (again, again_history) = Sim::new(seed, cfg).run_with_history();
            assert!(first.is_ok(), "B={budget}, seed {seed}: {first:?}");
            assert_eq!(format!("{first:?}"), format!("{again:?}"));
            assert_eq!(first_history, again_history, "B={budget}, seed {seed}");
        }
    }
}

fn scenario_config(nodes: u32, min_isr: usize) -> Config {
    Config {
        nodes,
        rf: 0,
        min_isr,
        chunks: 1,
        uncertainty_budget: crate::replica::UNCERTAINTY_BUDGET,
        blocks_per_chunk: 2,
        max_op: 1,
        max_io: 1,
        max_bulk: 4,
        max_mapped: MAX_MAPPED_BLOCKS,
        max_digest: 1,
        timing: Timing {
            lease: 5 * SEC,
            drift_ppm: 0,
            heartbeat: 500 * MS,
            request_timeout: SEC,
            reconnect: 200 * MS,
            meta_timeout: 5 * SEC,
            refresh: SEC,
        },
        chaos: 15 * SEC,
        settle_limit: 120 * SEC,
        max_ops: 1000,
        fault_every: 0,
        failover_pct: 0,
        spike_pct: 0,
        client_every: (0, 0),
        detect: (0, 0),
        read_pct: 0,
        move_pct: 0,
        fast_reads: false,
        local_read_fail_pct: 0,
        forge_epoch_pct: 0,
        invalid_fenced_pct: 0,
        maintenance: false,
        latency: None,
        local_slow: false,
        grow_pct: 0,
    }
}

/// Split brain: the target's node is cut off from everything but its own replica, and the
/// volume fails over. The old target keeps serving its client from the local replica, which
/// the new target cannot fence. Its reads must stop before the new target's writes complete:
/// the lease (confirmed by the replica it lost) and the takeover wait see to that.
fn split_brain() -> Sim {
    use Action::*;
    let script = vec![
        (0, Attach(0)),
        (500 * MS, Write(0, 0, 0)),
        (1000 * MS, Cut(0, 1)),
        (1000 * MS, Cut(0, 2)),
        (1000 * MS, Cut(0, META)),
        (1200 * MS, Attach(2)),
        (1500 * MS, Write(2, 0, 0)),
        // Within the old lease, before the new target may write: allowed, sees the old value.
        (2000 * MS, Read(0, 0, 0)),
        // After the old lease expired and the new write completed: must not return.
        (7000 * MS, Read(0, 0, 1)),
        (7000 * MS, Write(2, 0, 1)),
        (7500 * MS, Read(0, 0, 0)),
        (10 * SEC, Heal(0, 1)),
        (10 * SEC, Heal(0, 2)),
        (10 * SEC, Heal(0, META)),
    ];
    Sim::scripted(scenario_config(3, 1), vec![vec![0, 1]], script)
}

/// A failover while an ISR removal is committed but its reply has not reached the old target.
/// The new target sees an ISR without the removed member, fences all of it, and serves at
/// once. The old target, still holding a lease, must not read from the member it is
/// removing: that member is the one replica the new target did not fence.
fn removal_in_flight() -> Sim {
    use Action::*;
    let script = vec![
        (0, Attach(3)),
        (500 * MS, Write(3, 0, 0)),
        // The old target's metadata link becomes slow: its next ISR change is applied 2 s
        // after it is sent, and the reply takes 2 s more.
        (1000 * MS, Slow(3, META, 2 * SEC)),
        // Replica 2 is cut off from the old target (which proposes its removal) and from
        // node 0, the next target.
        (2000 * MS, Cut(3, 2)),
        (2000 * MS, Cut(0, 2)),
        // The old target reaches replica 2 again, and loses the others.
        (3500 * MS, Heal(3, 2)),
        (3600 * MS, Cut(3, 0)),
        (3600 * MS, Cut(3, 1)),
        (5500 * MS, Attach(0)),
        (5600 * MS, Write(0, 0, 0)),
        (6000 * MS, Read(3, 0, 0)),
        (12 * SEC, Heal(3, 0)),
        (12 * SEC, Heal(3, 1)),
        (12 * SEC, Heal(0, 2)),
        (12 * SEC, Slow(3, META, 500)),
    ];
    Sim::scripted(scenario_config(4, 1), vec![vec![0, 1, 2]], script)
}

/// One chunk on nodes 0 and 1 of 3, and maintenance. A node lists its volumes every second, and a
/// message takes 500 us, so a start is asked for 2 ms after a listing and applied 500 us later.
fn maintained(bugs: Bugs, script: &[(u64, Action)]) -> (Sim, Result<Report, String>) {
    let mut cfg = scenario_config(3, 1);
    cfg.maintenance = true;
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1]], script.to_vec()).with_bugs(bugs);
    let result = sim.run_mut();
    (sim, result)
}

/// The volume's client on node 0 goes, node 1's copy is to move to node 2, and node 2 maintains
/// the volume. Its links to the others are slow, so the copy takes a while.
const TO_NODE_2: [(u64, Action); 7] = [
    (0, Action::Attach(0)),
    (500 * MS, Action::Write(0, 0, 0)),
    (1_500 * MS, Action::Slow(0, 2, 100 * MS)),
    (1_500 * MS, Action::Slow(1, 2, 100 * MS)),
    (1_500 * MS, Action::Unhold(0)),
    (1_500 * MS, Action::Move(0, 1, 2)),
    (1_500 * MS, Action::AttachMaintenance(2)),
];

fn then(at: u64, action: Action) -> Vec<(u64, Action)> {
    let mut script = TO_NODE_2.to_vec();
    script.push((at, action));
    script
}

/// Each bug's shortest run: caught with the bug, and clean without it.
#[test]
fn scenarios_of_holds_and_maintenance_catch_each_bug() {
    use Action::*;
    let over_held = "maintenance over a held record";
    let cases = [
        (
            held(|b| b.maintenance_ignores_held = true),
            vec![(0, Attach(0)), (SEC, AttachMaintenance(1))],
            over_held,
        ),
        (
            // Between the start's asking and its commit.
            held(|b| b.start_ignores_hold = true),
            then(2 * SEC + 2_200, Publish(2)),
            over_held,
        ),
        (
            // The client that came in between has gone again.
            held(|b| b.start_ignores_hold = true),
            [
                then(2 * SEC + 2_200, Publish(2)),
                vec![(2 * SEC + 2_300, Unhold(2))],
            ]
            .concat(),
            "not its maintenance",
        ),
        (
            held(|b| b.unhold_any_node = true),
            vec![(0, Attach(0)), (SEC, Unhold(1))],
            "hold lost",
        ),
        (
            held(|b| b.publish_keeps_unheld = true),
            vec![(0, Attach(0)), (SEC, Unhold(0)), (2 * SEC, Publish(0))],
            "hold lost",
        ),
        (
            // The client's attach ends the target, which then ends its maintenance, too late.
            held(|b| b.end_any_hold = true),
            then(2_100 * MS, Publish(2)),
            over_held,
        ),
        (
            // Without work the first maintenance is ended, while the node is asked again.
            held(|b| b.end_ignores_epoch = true),
            vec![
                (0, Attach(0)),
                (1_500 * MS, Unhold(0)),
                (1_500 * MS, AttachMaintenance(2)),
                (2 * SEC + 2_200, AttachMaintenance(2)),
            ],
            "not its maintenance",
        ),
        (
            held(|b| b.restart_keeps_maintenance = true),
            then(2_100 * MS, AgentRestart(2)),
            "hold lost",
        ),
        (skips_run_mark(), TO_NODE_2.to_vec(), "RunMark"),
    ];
    for (bugs, script, class) in cases {
        maintained(Bugs::default(), &script).1.expect(class);
        let error = maintained(bugs, &script).1.expect_err(class);
        assert!(error.contains(class), "{bugs:?}: {error}");
    }
}

/// A maintenance target carries out the move of a volume without a client, one never attached
/// included, then ends itself and its maintenance: the controller's attach follows only that.
#[test]
fn scenario_maintenance_moves_a_volume_without_a_client() {
    for (script, epochs) in [(&TO_NODE_2[..], 4), (&TO_NODE_2[2..], 3)] {
        let (sim, report) = maintained(Bugs::default(), script);
        let report = report.unwrap();
        assert_eq!(
            (report.maintenance_starts, report.maintenance_moves),
            (1, 1)
        );
        // The attaches, one start, and the controller's attach once the chaos is over.
        assert_eq!(report.final_epoch, 1 + epochs);
        assert_eq!(sim.meta.volume(VOL).unwrap().chunks[0].replicas, [0, 2]);
    }
}

/// A client's attach on the maintenance node, by publish or by the agent's restart, takes the
/// volume in the middle of the move, and the client's target completes it.
#[test]
fn scenario_a_client_takes_over_from_maintenance() {
    for attach in [Action::Publish(2), Action::AgentRestart(2)] {
        let (sim, report) = maintained(Bugs::default(), &then(2_100 * MS, attach));
        let report = report.unwrap();
        assert_eq!(
            (report.maintenance_starts, report.maintenance_moves),
            (1, 0)
        );
        let v = sim.meta.volume(VOL).unwrap();
        assert_eq!((v.epoch, v.target, v.held()), (5, Some(2), true));
        assert_eq!(v.chunks[0].replicas, [0, 2]);
    }
}

/// The maintenance node restarts in the middle of the move, and starts again under a new epoch.
#[test]
fn scenario_maintenance_starts_again_after_a_restart() {
    let (_, report) = maintained(Bugs::default(), &then(2_100 * MS, Action::Restart(2)));
    let report = report.unwrap();
    assert_eq!(
        (report.maintenance_starts, report.maintenance_moves),
        (2, 1)
    );
    assert_eq!(report.final_epoch, 6);
}

#[test]
fn scenario_split_brain() {
    split_brain().run().unwrap();
}

#[test]
fn scenario_removal_in_flight() {
    removal_in_flight().run().unwrap();
}

/// The split brain again, with the old target's client reads on the fast path.
#[test]
fn scenario_split_brain_fast_reads() {
    let mut sim = split_brain();
    sim.cfg_mut().fast_reads = true;
    sim.run().unwrap();
    let mut sim = split_brain().with_bugs(target(|b| b.fast_read_no_lease = true));
    sim.cfg_mut().fast_reads = true;
    let err = sim.run().expect_err("bug not caught");
    assert!(err.contains("not linearizable"), "{err}");
}

#[test]
fn scenario_split_brain_catches_missing_lease_and_wait() {
    for bugs in [
        target(|b| b.no_lease = true),
        target(|b| b.no_takeover_wait = true),
    ] {
        let err = split_brain()
            .with_bugs(bugs)
            .run()
            .expect_err("bug not caught");
        assert!(err.contains("not linearizable"), "{err}");
    }
}

#[test]
fn scenario_removal_in_flight_catches_reads_from_removing() {
    let err = removal_in_flight()
        .with_bugs(target(|b| b.read_from_removing = true))
        .run()
        .expect_err("bug not caught");
    assert!(err.contains("not linearizable"), "{err}");
}

/// A configuration for each seed.
type Configure = fn(u64) -> Config;

fn env_u64(name: &str) -> Option<u64> {
    std::env::var(name).ok().and_then(|v| v.parse().ok())
}

/// Whether this run is a search (`scripts/dev/mutation-search.sh`): `FLAMINIO_MUTATION_FIRST`
/// set.
fn searching() -> bool {
    env_u64("FLAMINIO_MUTATION_FIRST").is_some()
}

/// Runs `seed` with `bugs`. Independent coverage, budget and authority failures are catches,
/// alongside linearizability/agreement, the holds and the run marks. Other classes (`liveness:`, `event storm`) are counted
/// in `skipped` and passed over. Every failing seed must pass with no bug on: one that does not
/// is a bug in the protocol or the simulator, not a catch, and panics.
fn try_seed(bugs: Bugs, config: Configure, seed: u64, skipped: &mut Vec<u64>) -> Option<String> {
    let err = Sim::new(seed, config(seed)).with_bugs(bugs).run().err()?;
    if let Err(clean) = Sim::new(seed, config(seed)).run() {
        panic!(
            "seed {seed} fails with no bug on: fix it first.\nwith the bug: {}\nwith none: {clean}",
            err.lines().next().unwrap_or("")
        );
    }
    if [
        "not linearizable",
        "replicas diverge",
        "uncertainty not covered",
        "uncertainty budget exceeded",
        "invalid Fenced accepted",
        "maintenance over a held record",
        "not its maintenance",
        "hold lost",
        "RunMark",
        "read sent to an unusable member",
        "resync asked an unusable member",
        "fast read admitted on an unusable member",
        "did not adopt a view",
    ]
    .iter()
    .any(|class| err.contains(class))
    {
        Some(err)
    } else {
        skipped.push(seed);
        None
    }
}

/// Runs seeds with a bug until one is caught, and prints the result. Without
/// `FLAMINIO_MUTATION_FIRST`, from seed 0 over `budget` (`FLAMINIO_MUTATION_SEEDS` overrides
/// it), and a bug not caught fails the test. With it, from that seed over
/// `FLAMINIO_MUTATION_SEEDS` (default `budget`), and the test passes either way: a search.
fn find_failure(name: &str, bugs: Bugs, config: Configure, budget: u64) {
    find_failure_class(name, bugs, config, budget, None);
}

fn find_failure_class(
    name: &str,
    bugs: Bugs,
    config: Configure,
    budget: u64,
    expected: Option<&str>,
) {
    let first = env_u64("FLAMINIO_MUTATION_FIRST").unwrap_or(0);
    let seeds = first..first + env_u64("FLAMINIO_MUTATION_SEEDS").unwrap_or(budget);
    let mut skipped = Vec::new();
    let found = seeds.clone().find_map(|seed| {
        let error = try_seed(bugs, config, seed, &mut skipped)?;
        if expected.is_none_or(|class| error.contains(class)) {
            Some((seed, error))
        } else {
            skipped.push(seed);
            None
        }
    });
    let skipped = match skipped.first() {
        Some(s) => format!(
            " ({} other failures passed over, the first at seed {s})",
            skipped.len()
        ),
        None => String::new(),
    };
    match found {
        Some((seed, err)) => eprintln!(
            "{name}: caught at seed {seed}: {}{skipped}",
            err.lines().next().unwrap_or("")
        ),
        None if searching() => eprintln!(
            "{name}: searched [{}, {}): no catch{skipped}",
            seeds.start, seeds.end
        ),
        None => panic!(
            "{name}: the simulator did not catch this bug in [{}, {}){skipped}",
            seeds.start, seeds.end
        ),
    }
}

/// [`Config::random`] with 3 to 8 chunks: chunks fenced and reconciled at different times, and
/// clients waiting on some of them (docs/issues/11).
fn more_chunks(seed: u64) -> Config {
    let mut c = Config::random(seed);
    c.chunks = 3 + (seed % 6) as u32;
    c
}

fn campaign_more_chunks(seeds: std::ops::Range<u64>) {
    let (mut runs, mut with_resync) = (0, 0);
    for seed in seeds {
        let r = Sim::new(seed, more_chunks(seed))
            .run()
            .unwrap_or_else(|e| panic!("seed {seed}: {e}"));
        runs += 1;
        if r.waited_pumps_with_resync > 0 {
            with_resync += 1;
        }
    }
    eprintln!("{runs} runs, {with_resync} with a resync item queued while a chunk was waited");
}

#[test]
fn campaign_with_more_chunks() {
    campaign_more_chunks(seeds());
}

#[test]
#[ignore = "slow in debug builds: run with `make sim`"]
fn campaign_with_more_chunks_in_release() {
    campaign_more_chunks(0..2_000);
}

/// The pump with today's switch on gives the same runs wherever no chunk is ever waited
/// (docs/issues/11, S2): one-chunk runs, and runs with no client operation submitted while its
/// chunk was not `Ready`.
#[test]
fn todays_pump_gives_the_same_runs() {
    let configs: [Configure; 2] = [Config::random, more_chunks];
    let zeroed = |r: &Report| {
        let mut r = r.clone();
        r.waited_pumps = 0;
        r.waited_pumps_with_resync = 0;
        r.waiting_submits = 0;
        format!("{r:?}")
    };
    let (mut compared, mut waited) = (0, 0);
    for config in configs {
        for seed in seeds() {
            let cfg = config(seed);
            let chunks = cfg.chunks;
            let (new, new_history) = Sim::new(seed, cfg.clone()).run_with_history();
            let (today, today_history) = Sim::new(seed, cfg)
                .with_bugs(target(|b| b.today_pump = true))
                .run_with_history();
            if let Ok(r) = &new {
                assert!(
                    r.waiting_submits > 0 || r.waited_pumps == 0,
                    "seed {seed}: waited pumps with no client operation waiting: {r:?}"
                );
                if r.waited_pumps > 0 {
                    waited += 1;
                }
            }
            // Picked by today's run: the pump under test does not decide.
            let must_match = chunks == 1 || today.as_ref().is_ok_and(|r| r.waiting_submits == 0);
            if !must_match {
                continue;
            }
            compared += 1;
            assert!(
                new_history == today_history,
                "seed {seed} ({chunks} chunks): the histories differ"
            );
            match (&new, &today) {
                (Ok(a), Ok(b)) => assert_eq!(zeroed(a), zeroed(b), "seed {seed}: the reports"),
                (Err(a), Err(b)) => assert_eq!(a, b, "seed {seed}: the errors"),
                _ => panic!("seed {seed}: {new:?} with the new pump, {today:?} with today's"),
            }
        }
    }
    eprintln!("{compared} runs compared, {waited} with waited pumps");
}

fn campaign_maintenance(seeds: std::ops::Range<u64>) {
    let (mut starts, mut moves) = (0, 0);
    for seed in seeds {
        let r = Sim::new(seed, Config::maintenance(seed))
            .run()
            .unwrap_or_else(|e| panic!("seed {seed}: {e}"));
        starts += r.maintenance_starts;
        moves += r.maintenance_moves;
    }
    eprintln!("{starts} maintenance targets completed {moves} moves");
    assert!(starts > 0 && moves > 0, "the campaign maintained nothing");
}

/// Volumes without a client, and maintenance targets, among the usual faults (docs/issues/17).
#[test]
fn campaign_with_maintenance() {
    campaign_maintenance(seeds());
}

#[test]
#[ignore = "slow in debug builds: run with `make sim`"]
fn campaign_with_maintenance_in_release() {
    campaign_maintenance(0..2_000);
}

fn campaign_growth(seeds: std::ops::Range<u64>) {
    let (mut growths, mut writes) = (0, 0);
    for seed in seeds {
        let r = Sim::new(seed, Config::growth(seed))
            .run()
            .unwrap_or_else(|e| panic!("seed {seed}: {e}"));
        growths += r.growths;
        writes += r.suffix_writes;
    }
    eprintln!("{growths} growths, {writes} writes to the chunks they added");
    assert!(growths > 0 && writes > 0, "the campaign grew nothing");
}

/// Volumes that grow under their targets, among the usual faults and moves (docs/issues/70).
#[test]
fn campaign_with_growth() {
    campaign_growth(seeds());
}

#[test]
#[ignore = "slow in debug builds: run with `make sim`"]
fn campaign_with_growth_in_release() {
    campaign_growth(0..2_000);
}

/// A volume grows under its target, and then loses a member and moves a replica: the target goes
/// on with both. The next target serves the new chunk too.
fn growth_scenario(bugs: Bugs, script: &[(u64, Action)]) -> (Sim, Result<Report, String>) {
    use Action::*;
    let mut all = vec![
        (0, Attach(0)),
        (500 * MS, Write(0, 0, 0)),
        (1000 * MS, Grow(&[0, 1])),
    ];
    all.extend_from_slice(script);
    let cfg = scenario_config(3, 1);
    let mut sim = Sim::scripted(cfg, vec![vec![0, 1]], all).with_bugs(bugs);
    let result = sim.run_mut();
    (sim, result)
}

#[test]
fn scenario_a_grown_volume_keeps_changing_its_first_chunks() {
    use Action::*;
    let shrink = [
        (1500 * MS, Cut(0, 1)),
        (2000 * MS, Write(0, 0, 0)),
        (12 * SEC, Attach(2)),
        (14 * SEC, Write(2, 1, 0)),
    ];
    let moved = [
        (1500 * MS, Move(0, 1, 2)),
        (9 * SEC, Write(0, 0, 0)),
        (12 * SEC, Attach(2)),
        (14 * SEC, Write(2, 1, 0)),
    ];
    for script in [&shrink, &moved] {
        let (sim, report) = growth_scenario(Bugs::default(), script);
        let report = report.unwrap();
        assert_eq!((report.growths, report.suffix_writes), (1, 1));
        // The first target made the change: its write was done before the next attach.
        let write = sim.history.iter().filter(|h| h.write.is_some()).nth(1);
        let (done, _) = write.unwrap().result.as_ref().expect("written");
        assert!(*done < 12 * SEC, "written at {done}");
        let error = growth_scenario(target(|b| b.drop_grown_view = true), script)
            .1
            .expect_err("a view ignored");
        assert!(error.contains("did not adopt a view: chunk 0"), "{error}");
    }
    let (sim, _) = growth_scenario(Bugs::default(), &moved);
    assert_eq!(sim.meta.volume(VOL).unwrap().chunks[0].replicas, [0, 2]);
}

/// The judgement of slow nodes (docs/issues/47), with thresholds that the slow links pass, a
/// node's link to its own replica among them, and fast reads.
fn gray(seed: u64) -> Config {
    Config {
        fast_reads: true,
        latency: Some(LatencyConfig {
            window: SEC,
            floor: MS,
            k: 2,
            min_samples: 4,
            hold_cap: 4,
            ..LatencyConfig::default()
        }),
        local_slow: true,
        ..Config::random(seed)
    }
}

/// Every choice of a source is checked throughout ([`crate::target::Stats::unusable`]).
fn campaign_gray(seeds: std::ops::Range<u64>) -> Report {
    let mut total = Report::default();
    for seed in seeds {
        let r = Sim::new(seed, gray(seed))
            .run()
            .unwrap_or_else(|e| panic!("seed {seed}: {e}"));
        total.redirected_reads += r.redirected_reads;
        total.fast_refused_slow_local += r.fast_refused_slow_local;
        total.fast_done_across_judgement += r.fast_done_across_judgement;
    }
    eprintln!(
        "{} reads redirected, {} fast reads refused for a slow local node, {} served across a \
         change of its judgement",
        total.redirected_reads, total.fast_refused_slow_local, total.fast_done_across_judgement
    );
    total
}

#[test]
fn campaign_with_slow_nodes() {
    let total = campaign_gray(seeds());
    assert!(total.redirected_reads > 0, "no read was redirected");
}

#[test]
#[ignore = "slow in debug builds: run with `make sim`"]
fn campaign_gray_in_release() {
    let total = campaign_gray(0..2_000);
    assert!(total.redirected_reads > 0, "no read was redirected");
    assert!(
        total.fast_refused_slow_local > 0,
        "no fast read was refused"
    );
    assert!(
        total.fast_done_across_judgement > 0,
        "no fast read was served across a change of judgement"
    );
}

/// With no node ever slow, the judgement changes nothing that a client, a replica or the metadata
/// service sees (docs/issues/47, the invariant).
#[test]
fn the_judgement_changes_no_run_while_no_node_is_slow() {
    let configs: [Configure; 3] = [Config::random, more_chunks, Config::maintenance];
    for config in configs {
        for seed in 0..12 {
            let run = |latency| {
                let cfg = Config {
                    latency,
                    ..config(seed)
                };
                let (r, history) = Sim::new(seed, cfg).run_with_history();
                let mut r = r.unwrap_or_else(|e| panic!("seed {seed}: {e}"));
                // The windows' ends are wake-ups of their own, and pump the queue.
                (r.events, r.waited_pumps, r.waited_pumps_with_resync) = (0, 0, 0);
                (format!("{r:?}"), history)
            };
            let never_slow = LatencyConfig {
                floor: 1 << 40,
                ..gray(seed).latency.expect("judged")
            };
            assert!(run(Some(never_slow)) == run(None), "seed {seed}");
        }
    }
}

fn held(f: impl FnOnce(&mut crate::meta::Bugs)) -> Bugs {
    let mut b = Bugs::default();
    f(&mut b.meta);
    b
}

fn skips_run_mark() -> Bugs {
    Bugs {
        maintenance_skips_run_mark: true,
        ..Bugs::default()
    }
}

fn target(f: impl FnOnce(&mut crate::target::Bugs)) -> Bugs {
    let mut b = Bugs::default();
    f(&mut b.target);
    b
}

fn replica(f: impl FnOnce(&mut crate::replica::Bugs)) -> Bugs {
    let mut b = Bugs::default();
    f(&mut b.replica);
    b
}

// Each mutation test runs seeds until the bug shows, up to a budget (`FLAMINIO_MUTATION_SEEDS`
// overrides it), on `Config::random` unless given a configuration. The rarest need thousands of
// seeds, so these run in release builds only: `make sim`. `scripts/dev/mutation-search.sh`
// finds each one's first catch.
macro_rules! mutation {
    ($name:ident, $bugs:expr) => {
        mutation!($name, $bugs, 20_000);
    };
    ($name:ident, $bugs:expr, $budget:expr) => {
        mutation!($name, $bugs, $budget, Config::random);
    };
    ($name:ident, $bugs:expr, $budget:expr, $config:expr) => {
        #[test]
        #[ignore = "slow in debug builds: run with `make sim`"]
        fn $name() {
            find_failure(stringify!($name), $bugs, $config, $budget);
        }
    };
    ($name:ident, $bugs:expr, $budget:expr, $config:expr, $class:expr) => {
        #[test]
        #[ignore = "slow in debug builds: run with `make sim`"]
        fn $name() {
            find_failure_class(stringify!($name), $bugs, $config, $budget, Some($class));
        }
    };
}

// Searched from seed 0 on 2026-11-27 with scripts/dev/mutation-search.sh (200 seeds,
// two ranges). The independent class and clean same-seed rerun are required by the harness:
// drop/coarse-prune/foreign-epoch/invalid-Fenced first catch at 0; budget bypass at 1.
mutation!(
    catches_drop_on_coarsen,
    replica(|b| b.drop_on_coarsen = true),
    200,
    bounded_eight,
    "uncertainty not covered"
);
mutation!(
    catches_coarse_prune_early,
    replica(|b| b.coarse_prune_early = true),
    200,
    bounded_eight,
    "uncertainty not covered"
);
mutation!(
    catches_bypass_uncertainty_budget,
    replica(|b| b.bypass_uncertainty_budget = true),
    200,
    bounded_sixteen,
    "uncertainty budget exceeded"
);
mutation!(
    catches_accept_foreign_epoch,
    replica(|b| b.accept_foreign_epoch = true),
    200,
    forged,
    "uncertainty not covered"
);
mutation!(
    catches_accept_invalid_fenced,
    target(|b| b.accept_invalid_fenced = true),
    200,
    invalid_fenced,
    "invalid Fenced accepted"
);
// Searched [0, 200), in two ranges on 2026-11-27. First catch: seed 4, with a clean
// same-seed rerun required by try_seed; omitting replay admits an older snapshot value.
mutation!(
    catches_skipped_pending_resync_replay,
    target(|b| b.skip_pending_resync_replay = true),
    200,
    forged,
    "not linearizable"
);

mutation!(
    catches_retired_move_source_reads,
    target(|b| b.read_from_removing = true),
    2_000,
    forged,
    "not linearizable"
);

mutation!(
    catches_ack_before_shrink,
    target(|b| b.ack_before_shrink = true)
);
mutation!(catches_reads_without_lease, target(|b| b.no_lease = true));
mutation!(
    catches_no_takeover_wait,
    target(|b| b.no_takeover_wait = true)
);
mutation!(catches_no_reconciliation, target(|b| b.no_reconcile = true));
mutation!(
    catches_trust_single_digest,
    target(|b| b.trust_single_digest = true)
);
mutation!(catches_late_join, target(|b| b.late_join = true));
// Rare by nature: a target must die between two repairs that are usually sent together.
mutation!(
    catches_reconciliation_pruning,
    target(|b| b.prune_reconcile = true),
    60_000
);
// Rare like pruning: a target must die after settling and before its repairs reach a replica.
mutation!(
    catches_early_settle,
    target(|b| b.early_settle = true),
    60_000
);
mutation!(
    catches_dirty_set_missing_inflight,
    target(|b| b.no_dirty_inflight = true)
);
mutation!(
    catches_old_sessions_accepted,
    replica(|b| b.any_session = true)
);
mutation!(
    catches_copies_over_live_writes,
    replica(|b| b.no_resync_filter = true)
);
mutation!(
    catches_move_without_resync,
    target(|b| b.move_without_resync = true)
);
mutation!(
    catches_drop_before_join,
    target(|b| b.drop_before_join = true)
);
mutation!(
    catches_fast_reads_without_lease,
    target(|b| b.fast_read_no_lease = true)
);
// Rare too: a move must drop and re-add the local replica during one slow device read. First
// caught at seed 18962 (2026-10-28; searched again from seed 0 on 2026-11-04, docs/issues/11:
// unchanged).
mutation!(
    catches_fast_reads_from_a_replaced_replica,
    target(|b| b.fast_read_ignores_membership = true),
    60_000
);
// The rarest: a slow device read must straddle a complete takeover. The historical two-chunk
// hint 103223 stopped catching after #86's safety fixes. A 2026-11-27 search found no catch
// in [0, 200000); the previously documented one-chunk candidates 1001529 and 3626767 were
// then checked directly. Both catch with a clean same-seed rerun. This is a verified hint,
// not a claim that the interval above 200000 was searched for its first catch.
// `make sim` tries the hint only; a search (`FLAMINIO_MUTATION_FIRST`, with
// `FLAMINIO_MUTATION_NO_HINT=1` to skip the hint) covers a range, as for the other checks.
#[test]
#[ignore = "slow in debug builds: run with `make sim`"]
fn catches_fast_reads_across_a_fence() {
    hinted(
        "catches_fast_reads_across_a_fence",
        target(|b| b.fast_read_no_fence_check = true),
        1_001_529,
        4_000_000,
    );
}

// S11: defer device completion before generating its reply. Normal pending replay stays on;
// only its new send is rejected, so the old request cannot satisfy the new filter's receipt.
#[test]
fn catches_keep_dropped_acks() {
    old_write_completion_scenario(Bugs::default()).expect("clean old completion scenario");
    let error = old_write_completion_scenario(target(|b| b.keep_dropped_acks = true))
        .expect_err("old acknowledgement evidence was not caught");
    assert!(error.contains("not linearizable"), "{error}");
    eprintln!(
        "old Write completion evidence: {}",
        error.lines().next().unwrap()
    );
}

/// A check whose first catch is too far for `make sim` to search: it tries `hint` only, and
/// fails if that no longer catches. A search (`FLAMINIO_MUTATION_FIRST`) tries the hint first,
/// unless `FLAMINIO_MUTATION_NO_HINT=1`, then its range, over `budget` seeds by default.
fn hinted(name: &str, bugs: Bugs, hint: u64, budget: u64) {
    let no_hint = searching() && std::env::var("FLAMINIO_MUTATION_NO_HINT").as_deref() == Ok("1");
    if !no_hint {
        let mut skipped = Vec::new();
        if let Some(err) = try_seed(bugs, Config::random, hint, &mut skipped) {
            eprintln!(
                "{name}: caught at seed {hint}: {}",
                err.lines().next().unwrap_or("")
            );
            return;
        }
        assert!(
            searching(),
            "{name}: the hint {hint} no longer catches: search again (docs/issues/11, the search)"
        );
    }
    find_failure(name, bugs, Config::random, budget);
}

mutation!(
    catches_drop_grown_view,
    target(|b| b.drop_grown_view = true),
    200,
    Config::growth,
    "did not adopt a view"
);

// The checks on the campaign with more chunks (docs/issues/11).
mutation!(
    catches_no_reconciliation_more_chunks,
    target(|b| b.no_reconcile = true),
    20_000,
    more_chunks
);
mutation!(
    catches_trust_single_digest_more_chunks,
    target(|b| b.trust_single_digest = true),
    20_000,
    more_chunks
);
mutation!(
    catches_early_settle_more_chunks,
    target(|b| b.early_settle = true),
    20_000,
    more_chunks
);
mutation!(
    catches_dirty_set_missing_inflight_more_chunks,
    target(|b| b.no_dirty_inflight = true),
    20_000,
    more_chunks
);
mutation!(
    catches_move_without_resync_more_chunks,
    target(|b| b.move_without_resync = true),
    20_000,
    more_chunks
);
mutation!(
    catches_copies_over_live_writes_more_chunks,
    replica(|b| b.no_resync_filter = true),
    20_000,
    more_chunks
);

// The checks of the preference among slow nodes (docs/issues/47), each by its own failure.
mutation!(
    catches_prefer_open_replicas_on_a_queued_read,
    target(|b| b.prefer_open_replicas = true),
    2_000,
    gray,
    "read sent to an unusable member"
);
mutation!(
    catches_prefer_open_replicas_on_a_fast_read,
    target(|b| b.prefer_open_replicas = true),
    2_000,
    gray,
    "fast read admitted on an unusable member"
);

// The checks of the holds and of maintenance starts (docs/issues/17). First caught, from seed 0 on
// 2026-12-23: maintenance over held at 0, start over held at 502 and over unheld at 1889,
// unhold for another node at 1, publish keeping unheld at 7, end over held at 18 and at another
// epoch at 351, restart keeping maintenance at 18, without the run mark at 0.
mutation!(
    catches_maintenance_over_held,
    held(|b| b.maintenance_ignores_held = true),
    20_000,
    Config::maintenance,
    "maintenance over a held record"
);
mutation!(
    catches_start_over_held,
    held(|b| b.start_ignores_hold = true),
    20_000,
    Config::maintenance,
    "maintenance over a held record"
);
mutation!(
    catches_start_over_unheld,
    held(|b| b.start_ignores_hold = true),
    20_000,
    Config::maintenance,
    "not its maintenance"
);
mutation!(
    catches_unhold_for_another_node,
    held(|b| b.unhold_any_node = true),
    20_000,
    Config::maintenance,
    "hold lost"
);
mutation!(
    catches_publish_keeping_unheld,
    held(|b| b.publish_keeps_unheld = true),
    20_000,
    Config::maintenance,
    "hold lost"
);
mutation!(
    catches_end_over_held,
    held(|b| b.end_any_hold = true),
    20_000,
    Config::maintenance,
    "maintenance over a held record"
);
mutation!(
    catches_end_at_another_epoch,
    held(|b| b.end_ignores_epoch = true),
    20_000,
    Config::maintenance,
    "not its maintenance"
);
mutation!(
    catches_restart_keeping_maintenance,
    held(|b| b.restart_keeps_maintenance = true),
    20_000,
    Config::maintenance,
    "hold lost"
);
mutation!(
    catches_maintenance_without_run_mark,
    skips_run_mark(),
    20_000,
    Config::maintenance,
    "RunMark"
);

// #83 executable model witnesses. These are bounded deterministic schedules; native
// runtime/CAS/crypto acceptance is deliberately separate from their symbolic identities.
#[test]
fn clock_profile_handoff_schedules_parse_and_execute_every_expectation() {
    let file = process_handoff::parse_schedules(include_str!(
        "../../../../../meta/testdata/lease-clock-handoff.json"
    ))
    .unwrap();
    assert_eq!(file.schedules.len(), 15);
    process_handoff::check_fixture(&file).unwrap();
    for schedule in &file.schedules {
        let report =
            process_handoff::run_schedule(schedule, process_handoff::Mutation::None).unwrap();
        assert_eq!(report.steps, schedule.steps.len());
    }
}

#[test]
fn catches_accept_old_process_handoff_without_a_local_replica() {
    let file = process_handoff::parse_schedules(include_str!(
        "../../../../../meta/testdata/lease-clock-handoff.json"
    ))
    .unwrap();
    let schedule = file
        .schedules
        .iter()
        .find(|s| s.name == "old_process_no_local_replica")
        .unwrap();
    assert!(!schedule.local_replica);
    assert!(
        process_handoff::run_schedule(schedule, process_handoff::Mutation::None)
            .unwrap()
            .violations
            .is_empty()
    );
    let mutated =
        process_handoff::run_schedule(schedule, process_handoff::Mutation::AcceptOldProcessHandoff)
            .unwrap();
    assert!(
        mutated
            .violations
            .iter()
            .any(|v| v.contains("FreshProcessEpoch"))
    );
}

#[test]
fn catches_mint_handoff_without_epoch_advance_before_target_admission() {
    let file = process_handoff::parse_schedules(include_str!(
        "../../../../../meta/testdata/lease-clock-handoff.json"
    ))
    .unwrap();
    let schedule = file
        .schedules
        .iter()
        .find(|s| s.name == "same_epoch_issuance_before_any_start")
        .unwrap();
    assert!(
        process_handoff::run_schedule(schedule, process_handoff::Mutation::None)
            .unwrap()
            .violations
            .is_empty()
    );
    let mutated = process_handoff::run_schedule(
        schedule,
        process_handoff::Mutation::MintHandoffWithoutEpochAdvance,
    )
    .unwrap();
    assert_eq!(mutated.started, 0);
    assert!(
        mutated
            .violations
            .iter()
            .any(|v| v.contains("strict epoch advance"))
    );
}

#[test]
fn catches_ignore_observation_error_with_independent_error_phase_reads() {
    use lease_clock::{TimingMutation, takeover_witness};
    for drift_ppm in [0, 1, 100_000] {
        let timing = Timing {
            drift_ppm,
            ..Timing::default()
        };
        for phase in (0..1_000).step_by(7) {
            let clean = takeover_witness(timing, TimingMutation::None, phase);
            clean.check().unwrap();
            let mutant = takeover_witness(timing, TimingMutation::IgnoreObservationError, phase);
            assert!(
                mutant
                    .check()
                    .unwrap_err()
                    .contains("ideal takeover overlap")
            );
        }
    }
    assert_eq!(Timing::default().takeover_wait(), Ok(5_500_007));
}

#[test]
fn excluded_clock_stop_and_snapshot_restore_do_not_rewind_ideal_history() {
    use lease_clock::{ExcludedEvent, excluded_trace};
    for event in [
        ExcludedEvent::VirtualClockStop,
        ExcludedEvent::SnapshotRollback,
    ] {
        let trace = excluded_trace(event);
        assert!(!trace.profile_admitted);
        assert!(trace.observations_indistinguishable);
        assert!(trace.real_times.windows(2).all(|pair| pair[0] < pair[1]));
        assert_eq!(trace.observed_elapsed[1], trace.observed_elapsed[2]);
        let action = match event {
            ExcludedEvent::VirtualClockStop => Action::VirtualClockStop(0, SEC),
            ExcludedEvent::SnapshotRollback => Action::SnapshotRollback(0),
        };
        let result = Sim::scripted(scenario_config(2, 1), vec![vec![0]], vec![(0, action)]).run();
        assert!(result.unwrap_err().contains("excluded clock environment"));
    }
}

fn clock_fault_fast_handle_scenario(fault: ClockFault, skip: bool) -> Result<Report, String> {
    let mut cfg = scenario_config(2, 1);
    cfg.fast_reads = true;
    let mut sim = Sim::scripted(cfg, vec![vec![0]], Vec::new()).with_bugs(Bugs {
        skip_clock_invalidation: skip,
        ..Bugs::default()
    });
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "clock target settled", |s| {
        s.nodes[0].target.as_ref().unwrap().is_settled()
    });
    let read = sim.submit(0, 0, Extent::new(0, 1), None);
    assert!(sim.nodes[0].fast.contains_key(&read));
    let generation = sim.nodes[0].fast[&read].generation;
    sim.script_step(Action::ClockFault(0, fault));
    assert!(
        sim.nodes[0].fast.contains_key(&read),
        "device lifetime survives invalidation"
    );
    // Complete the already-admitted device read at the same ideal time: lease expiry is
    // irrelevant, so the injected omission must fail admission, not allege stale data.
    sim.fast_device(0, sim.nodes[0].inc, read);
    sim.fast_done(0, sim.nodes[0].inc, read);
    assert_eq!(generation, 0);
    if skip {
        return Err(sim
            .check_failure
            .unwrap_or_else(|| "mutation was not caught".into()));
    }
    assert!(sim.history[read as usize].result.is_none());
    assert_eq!(sim.nodes[0].admission.generation(), 1);
    assert!(!sim.nodes[0].admission.admits(generation));
    sim.script_step(Action::Restart(0));
    start_scenario(&mut sim, 0);
    sim.run_mut()
}

#[test]
fn catches_skip_clock_invalidation_on_bad_backwards_and_overflow_observations() {
    for fault in [
        ClockFault::SampleFailed,
        ClockFault::Backwards,
        ClockFault::Overflow,
    ] {
        clock_fault_fast_handle_scenario(fault, false).unwrap();
        let error = clock_fault_fast_handle_scenario(fault, true).unwrap_err();
        assert!(
            error.contains("clock admission invariant"),
            "{fault:?}: {error}"
        );
    }
}

#[test]
fn overlapping_process_and_host_pauses_compose_scheduling_and_active_clock_separately() {
    for (first, second, active_us) in [
        (
            Action::ProcessPause(0, 10 * SEC),
            Action::ProcessPause(0, 1),
            2 * SEC,
        ),
        (
            Action::HostSuspend(0, 10 * SEC),
            Action::ProcessPause(0, 1),
            0,
        ),
        (
            Action::ProcessPause(0, 10 * SEC),
            Action::HostSuspend(0, 1),
            2 * SEC - 1,
        ),
        (
            Action::HostSuspend(0, 10 * SEC),
            Action::HostSuspend(0, 1),
            0,
        ),
    ] {
        let mut sim = Sim::scripted(scenario_config(2, 1), vec![vec![0, 1]], vec![]);
        sim.nodes[0].clock = Clock::new(1_000_000, 0, 0);
        sim.script_step(first);
        sim.at(SEC, Ev::Script(second));
        sim.at(
            2 * SEC,
            Ev::Script(Action::ClockFault(0, ClockFault::SampleFailed)),
        );
        advance_scenario(&mut sim, 2 * SEC);
        assert_eq!(sim.nodes[0].pause_until, 10 * SEC, "{first:?} / {second:?}");
        assert!(
            sim.nodes[0].admission.admits(0),
            "paused node must not execute its queued fault"
        );
        assert_eq!(
            sim.nodes[0].clock.values(sim.now),
            (u128::from(2 * SEC) * 1_000, u128::from(active_us) * 1_000)
        );
        advance_scenario(&mut sim, 10 * SEC);
        assert!(!sim.nodes[0].admission.admits(0));
    }
}

#[test]
fn integrated_handoffs_start_after_birth_and_refuse_invalid_incarnations() {
    use process_handoff::{Capability, Issuance, Mutation, Process};
    let mut sim = Sim::scripted(scenario_config(2, 1), vec![vec![0, 1]], vec![]);
    let birth = sim.meta.volume(VOL).unwrap().epoch;
    assert!(birth > 0);
    let (_, credentials) = sim.attach(0).unwrap();
    assert_eq!(credentials.capability.incarnation, birth);
    assert!(credentials.capability.epoch > birth);
    for incarnation in [0, 2, 3] {
        let expected = Capability {
            volume: VOL,
            node: 0,
            incarnation,
            epoch: 2,
        };
        let record = Issuance {
            before_epoch: 1,
            committed_epoch: 2,
            committed_target: 0,
            nonce: 1,
            capability: expected,
            authorized: true,
        };
        assert!(record.check().is_err(), "invalid incarnation {incarnation}");
        let proof = record.credentials(0);
        assert!(!Process::new(1).start(&proof, expected, Mutation::None));
        assert!(process_handoff::check_start(&[record], &proof, 1, expected).is_err());
    }
}

#[test]
fn supported_process_pause_and_short_full_host_suspend_preserve_history_or_quarantine() {
    for duration in [1, 500, 1_001, 7 * SEC] {
        for suspended in [false, true] {
            let action = if suspended {
                Action::HostSuspend(0, duration)
            } else {
                Action::ProcessPause(0, duration)
            };
            let script = vec![
                (0, Action::Attach(0)),
                (2 * SEC, Action::Write(0, 0, 0)),
                (3 * SEC, action),
                (3 * SEC + duration + MS, Action::Read(0, 0, 0)),
                (3 * SEC + duration + 2 * MS, Action::Restart(0)),
                (3 * SEC + duration + 3 * MS, Action::Attach(0)),
                (3 * SEC + duration + 2 * SEC, Action::Read(0, 0, 0)),
            ];
            let mut cfg = scenario_config(2, 1);
            cfg.chaos = 15 * SEC + duration;
            cfg.fast_reads = true;
            let report = Sim::scripted(cfg, vec![vec![0, 1]], script).run().unwrap();
            assert_eq!(report.host_suspends, u64::from(suspended));
            assert_eq!(report.process_pauses, u64::from(!suspended));
            assert_eq!(report.clock_faults > 0, suspended && duration > 1_000);
        }
    }
}

#[test]
fn partial_durable_write_clock_fault_fresh_epoch_fences_and_reconciles_actual_core() {
    let mut sim = Sim::scripted(scenario_config(2, 1), vec![vec![0, 1]], Vec::new());
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "initial settled", |s| {
        s.nodes[0].target.as_ref().unwrap().is_settled()
    });
    let old_epoch = sim.nodes[0].target.as_ref().unwrap().epoch();
    let acknowledged = sim.submit(0, 0, Extent::new(1, 1), Some(11));
    wait_scenario(&mut sim, "acknowledged durable baseline", |s| {
        s.history[acknowledged as usize].result.is_some()
    });
    let write = sim.submit(0, 0, Extent::new(0, 1), Some(73));
    let remote = take_scenario_packet(&mut sim, |p| {
        p.to == 1
            && matches!(
                p.body,
                Body::ToReplica(ToReplica {
                    body: crate::msg::Request::Write { .. },
                    ..
                })
            )
    });
    let pending = ToReplica {
        vol: VOL,
        epoch: old_epoch,
        session: remote.conn.unwrap().1,
        req: u64::MAX - 1,
        body: crate::msg::Request::Write {
            chunk: 0,
            ext: Extent::new(1, 1),
            data: vec![99],
            version: crate::types::Version {
                epoch: old_epoch,
                seq: 2,
            },
            prune: None,
        },
    };
    sim.deliver(remote);
    // A second action is admitted but its device execution is still pending. Its exact
    // uncertainty must survive invalidation even though it has neither durable data nor ACK.
    let action = sim.nodes[1].replica.core.handle(&pending);
    assert!(matches!(action, crate::replica::Action::Write { .. }));
    sim.nodes[1]
        .uncertainty
        .observe(&pending, &action, sim.cfg.blocks_per_chunk);
    let pending_report = sim.nodes[1].replica.core.report(VOL);
    let pending_stats = sim.nodes[1].replica.core.uncertainty_stats(VOL);
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), Some(73));
    assert!(sim.history[write as usize].result.is_none());
    let fence = sim.nodes[1].replica.core.fenced(VOL);
    sim.script_step(Action::ClockFault(1, ClockFault::SampleFailed));
    assert_eq!(sim.nodes[1].replica.core.fenced(VOL), fence);
    assert_eq!(sim.nodes[1].replica.core.report(VOL), pending_report);
    assert_eq!(
        sim.nodes[1].replica.core.uncertainty_stats(VOL),
        pending_stats
    );
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), Some(73));
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 1), Some(11));
    sim.check_uncertainty(1);
    assert!(sim.check_failure.is_none());
    sim.script_step(Action::ClockFault(0, ClockFault::Backwards));
    assert!(sim.history[write as usize].result.is_none());
    sim.script_step(Action::Restart(0));
    sim.script_step(Action::Restart(1));
    start_scenario(&mut sim, 0);
    assert!(sim.nodes[0].target.as_ref().unwrap().epoch() > old_epoch);
    wait_scenario(&mut sim, "fresh epoch reconciled", |s| {
        s.nodes[0].target.as_ref().unwrap().is_settled()
    });
    assert_eq!(sim.nodes[0].replica.core.fenced(VOL), old_epoch + 1);
    assert_eq!(sim.nodes[1].replica.core.fenced(VOL), old_epoch + 1);
    let read = sim.submit(0, 0, Extent::new(0, 1), None);
    wait_scenario(&mut sim, "recovery read", |s| {
        s.history[read as usize].result.is_some()
    });
    assert_eq!(sim.nodes[0].replica.block(VOL, 0, 1), Some(11));
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 1), Some(11));
    let recovered = sim.nodes[0].replica.block(VOL, 0, 0).unwrap();
    assert!([0, 73].contains(&recovered)); // unanswered write may have taken effect
    assert_eq!(sim.nodes[1].replica.block(VOL, 0, 0), Some(recovered));
    assert_eq!(
        sim.history[read as usize].result.as_ref().unwrap().1,
        OpResult::Read(vec![recovered])
    );
    sim.run_mut().unwrap();
}

#[test]
fn pre_fault_permit_can_deliver_once_after_quarantine() {
    let mut sim = Sim::scripted(scenario_config(2, 1), vec![vec![0]], Vec::new());
    start_scenario(&mut sim, 0);
    wait_scenario(&mut sim, "pre-permit target settled", |s| {
        s.nodes[0].target.as_ref().unwrap().is_settled()
    });
    let read = sim.submit(0, 0, Extent::new(0, 1), None);
    wait_scenario(&mut sim, "success permitted but not delivered", |s| {
        s.payloads
            .iter()
            .any(|e| matches!(e, Some(Ev::DeliverSuccess { op, .. }) if *op == read))
    });
    assert!(sim.history[read as usize].result.is_none());
    sim.script_step(Action::ClockFault(0, ClockFault::Backwards));
    wait_scenario(&mut sim, "pre-fault permitted delivery", |s| {
        s.history[read as usize].result.is_some()
    });
    check_clock_history(&sim.clock_history).unwrap();
    let mut duplicated = sim.clock_history.clone();
    let delivery = duplicated
        .iter()
        .find(|e| matches!(e, ClockEvent::Delivery { .. }))
        .copied()
        .unwrap();
    duplicated.push(delivery);
    assert!(
        check_clock_history(&duplicated)
            .unwrap_err()
            .contains("unique earlier success permit")
    );
}

#[test]
fn piecewise_clock_inverse_resumes_from_current_ideal_time() {
    let mut clock = Clock::new(1_100_000, 37, 0);
    let before = clock.local(100);
    clock.suspend(100, true);
    assert_eq!(clock.real_at(before + 100, 500), None);
    clock.resume(10 * SEC);
    let wake = clock.real_at(before + 100, 10 * SEC).unwrap();
    assert!(wake > 10 * SEC);
    assert!(clock.local(wake) >= before + 100);
    assert!(clock.local(wake - 1) < before + 100);
    let mut physical = Clock::new(1_000_000, 37, 0);
    physical.suspend(100, false);
    physical.resume(10 * SEC);
    assert_eq!(physical.local(10 * SEC), 10 * SEC);
    assert_eq!(physical.real_at(1, 10 * SEC), Some(10 * SEC));
}

fn run_mark_crash_scenario(bugs: Bugs) -> Result<(), String> {
    let mut sim = Sim::scripted(scenario_config(2, 1), vec![vec![1]], Vec::new()).with_bugs(bugs);
    // Node 0 has no local replica: its replica fence cannot stand in for the mark.
    let (view, credentials) = sim.attach(0).unwrap();
    let epoch = view.epoch;
    sim.start_target(0, view.clone(), credentials.clone());
    assert!(sim.nodes[0].target.is_some());
    assert_eq!(sim.nodes[0].replica.core.fenced(VOL), 0);
    assert_eq!(sim.nodes[0].run_marks.get(&VOL), Some(&epoch));
    sim.crash(0);
    sim.restart(0);
    // Old proof is refused by the current-process nonce even under the mark-loss mutation.
    sim.start_target(0, view, credentials);
    assert!(sim.nodes[0].target.is_none());
    run_marks::check_history(&sim.mark_history)
}

#[test]
fn catches_volatile_run_mark_without_weakening_process_nonce() {
    run_mark_crash_scenario(Bugs::default()).unwrap();
    let error = run_mark_crash_scenario(Bugs {
        volatile_run_mark: true,
        ..Bugs::default()
    })
    .unwrap_err();
    assert!(error.contains("RunMarkDurability"), "{error}");
}

#[test]
fn run_marks_are_independent_per_node_and_volume_and_precede_output() {
    use run_marks::Event::*;
    let mut marks = BTreeMap::new();
    let mut history = Vec::new();
    for (node, volume) in [(0, 1), (0, 2), (1, 1)] {
        let mark = marks.get(&(node, volume)).copied().unwrap_or(0);
        assert!(crate::admission::target_epoch_allowed(7, mark, 0));
        marks.insert((node, volume), 7);
        history.push(Persist {
            node,
            volume,
            epoch: 7,
        });
        history.push(Start {
            node,
            volume,
            process: 1,
            epoch: 7,
        });
        assert!(!crate::admission::target_epoch_allowed(7, 7, 0));
        assert!(!crate::admission::target_epoch_allowed(6, 7, 0));
        assert!(crate::admission::target_epoch_allowed(8, 7, 0));
    }
    history.push(Recover {
        node: 0,
        marks: BTreeMap::from([(1, 7), (2, 7)]),
    });
    run_marks::check_history(&history).unwrap();
    assert!(
        run_marks::check_history(&[Start {
            node: 0,
            volume: 1,
            process: 1,
            epoch: 7
        }])
        .is_err()
    );
}

fn identity_clean() {
    crate::sim::identity::run_clean().unwrap_or_else(|e| panic!("{e}"));
}

fn identity_caught(
    name: &str,
    bugs: crate::sim::identity::IdentityBugs,
    witness: fn(crate::sim::identity::IdentityBugs) -> Result<(), String>,
) {
    identity_clean();
    let err = witness(bugs).expect_err(name);
    assert!(
        !err.is_empty(),
        "{name}: mutant produced an empty counterexample"
    );
}

#[test]
fn catches_mix_initial_operations() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.mix_initial_operations = true;
    identity_clean();
    let error = crate::sim::identity::witness_growth(bugs).expect_err("mix_initial_operations");
    assert!(error.contains("growth: node 0 never earns"), "{error}");
}

#[test]
fn catches_create_missing_member() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.create_missing_member = true;
    identity_clean();
    let error = crate::sim::identity::witness_growth(bugs).expect_err("create_missing_member");
    assert!(error.contains("without a create role grant"), "{error}");
}

#[test]
fn identity_clean_witnesses_pass() {
    identity_clean();
}

#[test]
fn catches_earn_before_initial_durable() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.meta.earn_before_initial_durable = true;
    identity_caught(
        "earn_before_initial_durable",
        bugs,
        crate::sim::identity::witness_initial_durable,
    );
}

#[test]
fn catches_reissue_consumed_initial() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.meta.reissue_consumed_initial = true;
    identity_caught(
        "reissue_consumed_initial",
        bugs,
        crate::sim::identity::witness_consumed_never_reissued,
    );
}

#[test]
fn catches_identity_alias() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.identity_alias = true;
    identity_caught(
        "identity_alias",
        bugs,
        crate::sim::identity::witness_earned_ref_only,
    );
}

#[test]
fn catches_bootstrap_old_token() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.bootstrap_old_token = true;
    identity_caught(
        "bootstrap_old_token",
        bugs,
        crate::sim::identity::witness_bootstrap_authority,
    );
}

#[test]
fn catches_ready_before_fence() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.ready_before_fence = true;
    identity_caught(
        "ready_before_fence",
        bugs,
        crate::sim::identity::witness_fence_before_ready,
    );
}

#[test]
fn catches_begin_without_grant() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.begin_without_grant = true;
    identity_caught(
        "begin_without_grant",
        bugs,
        crate::sim::identity::witness_grant_before_create,
    );
}

#[test]
fn catches_accept_cancelled_grant() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.accept_cancelled_grant = true;
    identity_caught(
        "accept_cancelled_grant",
        bugs,
        crate::sim::identity::witness_callbacks,
    );
}

#[test]
fn catches_replace_without_version() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.meta.replace_without_version = true;
    identity_caught(
        "replace_without_version",
        bugs,
        crate::sim::identity::witness_replacement_version,
    );
}

#[test]
fn catches_accept_unsupported_profile() {
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.meta.accept_unsupported_profile = true;
    identity_caught(
        "accept_unsupported_profile",
        bugs,
        crate::sim::identity::witness_unsupported_profiles,
    );
}

#[test]
fn ordinary_identity_refuses_snapshot_and_root_reconstruction() {
    crate::sim::identity::witness_unsupported_profiles(
        crate::sim::identity::IdentityBugs::default(),
    )
    .unwrap_or_else(|e| panic!("{e}"));
}

#[test]
fn late_callbacks_never_revive_a_replaced_attempt() {
    crate::sim::identity::witness_late_callbacks(crate::sim::identity::IdentityBugs::default())
        .unwrap();
    let mut bugs = crate::sim::identity::IdentityBugs::default();
    bugs.replica.accept_cancelled_grant = true;
    identity_caught(
        "accept_cancelled_grant",
        bugs,
        crate::sim::identity::witness_late_callbacks,
    );
}

#[test]
fn delayed_metadata_callback_is_dropped_on_crash() {
    crate::sim::identity::witness_delayed_callbacks(crate::sim::identity::IdentityBugs::default())
        .unwrap_or_else(|e| panic!("{e}"));
}

/// The runs with the resync observer on and off take the same steps: what each target sends, in
/// order, and its protocol state (docs/issues/44, S6).
#[test]
fn the_resync_observer_changes_no_step() {
    let configs: [Configure; 3] = [Config::random, more_chunks, Config::maintenance];
    let mut summaries = 0;
    for config in configs {
        for seed in 0..12 {
            let run = |no_observer| {
                Sim::new(seed, config(seed))
                    .with_bugs(target(|b| b.no_observer = no_observer))
                    .run_with_steps()
            };
            let ((on, on_steps), (off, off_steps)) = (run(false), run(true));
            assert!(!on_steps.is_empty());
            let differs = on_steps.iter().zip(&off_steps).position(|(a, b)| a != b);
            assert_eq!(differs, None, "seed {seed}: the first step that differs");
            assert_eq!(on_steps.len(), off_steps.len(), "seed {seed}");
            let (mut on, off) = (on.unwrap(), off.unwrap());
            summaries += on.resync_summaries;
            assert_eq!(off.resync_summaries, 0);
            on.resync_summaries = 0;
            assert_eq!(format!("{on:?}"), format!("{off:?}"), "seed {seed}");
        }
    }
    assert!(summaries > 0, "nothing was observed");
}

/// The checks of what a round counted refuse a round that breaks them.
#[test]
fn a_miscounted_resync_round_is_refused() {
    let round = |compared, copied, left| {
        let counts = crate::target::RoundCounts {
            compared,
            copied,
            ..Default::default()
        };
        check::resync_round(&crate::target::ResyncRound::with(counts, left))
    };
    assert_eq!(round(2, 2, None), Ok(()));
    assert_eq!(round(2, 1, Some(0)), Ok(()));
    assert!(round(1, 2, None).is_err());
    assert!(round(2, 1, Some(1)).is_err());
}
