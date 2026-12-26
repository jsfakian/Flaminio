//! The lab's corruption fixture on an engine (docs/issues/46, S11): what the lab check does with
//! it, on a device in memory.

use super::*;
use flaminio_node::fixture::{FixtureAnswer, FixtureAsk};
use flaminio_store::ChunkKey;

const RUN: &str = "scrub-1766620800-0123abcd";

fn ask(engine: &mut Engine<MemDevice>, ask: FixtureAsk) -> Result<FixtureAnswer, String> {
    let (reply, answer) = mpsc::channel();
    engine.handle(Input::Fixture { ask, reply });
    answer.try_recv().unwrap()
}

fn pin(volume: &str, chunk: u64, block: u64) -> FixtureAsk {
    FixtureAsk::Pin {
        volume: volume.into(),
        chunk,
        block,
    }
}

/// An engine that holds 16 blocks of chunk 0 of the run's volume and of another one.
fn engine(lab: &Lab) -> Engine<MemDevice> {
    let mut store = store();
    for volume in [RUN, "other"] {
        let volume = flaminio_node::volume_uuid(volume);
        let key = ChunkKey { volume, index: 0 };
        store.create_chunk(key, CHUNK, CHUNK, 1).unwrap();
        store.write(key, 0, &pattern(7, 65536), 1, 1).unwrap();
    }
    let (name, model) = ("fl-a", lab.model.clone());
    hand_driven_on(store, name, &lab.ids[name], lab.key(), model, quiet(), None).0
}

fn pass(engine: &mut Engine<MemDevice>, held: &Held) -> (u64, Vec<(u64, ScrubFindingKind)>) {
    start(engine);
    let pass = finish(engine, held);
    assert_eq!(pass.ended.unwrap().1, ScrubEnd::Complete);
    let volume = flaminio_node::volume_uuid(RUN);
    let found = pass.findings.iter().map(|f| {
        assert_eq!((f.key.volume, f.key.index), (volume, 0));
        (f.block, f.kind)
    });
    (pass.checked, found.collect())
}

#[test]
fn a_leased_block_is_damaged_found_and_put_back() {
    let lab = Lab::new("fixture");
    let mut engine = engine(&lab);
    let held = enable(&mut engine);
    let Ok(FixtureAnswer::Pinned {
        lease,
        disk,
        volume,
        offset,
    }) = ask(&mut engine, pin(RUN, 0, 0))
    else {
        panic!("no lease");
    };
    assert_eq!(disk, Uuid([1; 16]));
    assert_eq!(volume, flaminio_node::volume_uuid(RUN));
    assert_eq!(
        ask(&mut engine, FixtureAsk::Status),
        Ok(FixtureAnswer::Held(Some(lease)))
    );

    let mut saved = vec![0; 4096];
    engine.device().read_at(offset, &mut saved).unwrap();
    assert_eq!(saved, pattern(7, 65536)[..4096]);
    let mut flipped = saved.clone();
    flipped[0] ^= 1;
    engine.device().write_at(offset, &flipped).unwrap();
    let found = pass(&mut engine, &held);
    assert_eq!(found, (31, vec![(0, ScrubFindingKind::Mismatch)]));

    // The damage, the pass and the restore change nothing that the lease knows of.
    let unchanged = Ok(FixtureAnswer::Changed(false));
    assert_eq!(ask(&mut engine, FixtureAsk::Check(lease)), unchanged);
    engine.device().write_at(offset, &saved).unwrap();
    assert_eq!(ask(&mut engine, FixtureAsk::Release(lease)), unchanged);
    let gone = Err("no such lease".to_string());
    assert_eq!(ask(&mut engine, FixtureAsk::Check(lease)), gone);
    assert_eq!(ask(&mut engine, FixtureAsk::Release(lease)), gone);
    let none = Ok(FixtureAnswer::Held(None));
    assert_eq!(ask(&mut engine, FixtureAsk::Status), none);
    assert_eq!(pass(&mut engine, &held), (32, vec![]));
}

#[test]
fn a_lease_is_given_on_the_checks_volumes_alone_and_once() {
    let lab = Lab::new("fixture-refused");
    let mut engine = engine(&lab);
    for (volume, chunk, block, why) in [
        // It is stored here, but is not the check's.
        ("other", 0, 0, "other: not a volume of the scrub check"),
        ("scrub-1-0123abcd", 0, 0, "no such chunk"),
        (RUN, 1, 0, "no such chunk"),
        (RUN, 0, 16, "is not stored"),
        (RUN, 0, CHUNK / 4096, "is outside the chunk"),
    ] {
        let error = ask(&mut engine, pin(volume, chunk, block)).unwrap_err();
        assert!(error.contains(why), "{error}");
        let none = Ok(FixtureAnswer::Held(None));
        assert_eq!(ask(&mut engine, FixtureAsk::Status), none);
    }
    ask(&mut engine, pin(RUN, 0, 0)).unwrap();
    let error = ask(&mut engine, pin(RUN, 0, 1)).unwrap_err();
    assert!(error.contains("held already"), "{error}");
}

/// A block that is damaged when the clock fails can still be put back.
#[test]
fn a_quarantined_clock_refuses_a_new_lease_and_answers_for_the_old() {
    let lab = Lab::new("fixture-clock");
    let mut engine = engine(&lab);
    ask(&mut engine, pin(RUN, 0, 0)).unwrap();
    engine.clock_domain().quarantine(ClockFault::SampleFailed);
    let held = Ok(FixtureAnswer::Held(Some(1)));
    assert_eq!(ask(&mut engine, FixtureAsk::Status), held);
    let unchanged = Ok(FixtureAnswer::Changed(false));
    assert_eq!(ask(&mut engine, FixtureAsk::Check(1)), unchanged);
    assert_eq!(ask(&mut engine, FixtureAsk::Release(1)), unchanged);
    let refused = Err("clock quarantined; operator restart required".to_string());
    assert_eq!(ask(&mut engine, pin(RUN, 0, 0)), refused);
    assert_eq!(
        ask(&mut engine, FixtureAsk::Status),
        Ok(FixtureAnswer::Held(None))
    );
}
