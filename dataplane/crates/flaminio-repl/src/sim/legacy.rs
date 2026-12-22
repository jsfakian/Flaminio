//! The first identity session of a volume enrolled from the old format. Its copies carry no
//! first epoch, so nothing tells them from an earlier volume's: bootstrap must delete none.

use std::collections::BTreeSet;

use crate::meta::IdentityMetadata;
use crate::msg::HelloIdentity;
use crate::replica::{Bootstrap, BootstrapAction, BootstrapState, Bugs, GrantPage, Replica};
use crate::types::{BootstrapId, ChunkIdx, Profile, ReplicaRef, VolumeId};

const VOL: VolumeId = 1;
const BLOCKS: u32 = 4;
const ME: ReplicaRef = ReplicaRef {
    node: 1,
    store: [2; 16],
};

/// Blocks acknowledged before enrollment: (chunk, block, value).
const ACKED: [(ChunkIdx, u32, u64); 3] = [(0, 0, 41), (0, 3, 42), (1, 2, 43)];

/// Opens a session, crashing before action `crash_at`. Returns whether it became ready.
fn session(
    meta: &mut IdentityMetadata,
    replica: &mut Replica,
    bugs: &Bugs,
    attempt: u64,
    crash_at: usize,
) -> Result<bool, String> {
    let epoch = meta.volume(VOL).expect("volume").epoch;
    let id = BootstrapId {
        process_generation: attempt,
        connection_id: 1,
        attempt,
    };
    let hello = HelloIdentity {
        id,
        peer: ReplicaRef::new(0, [1; 16]),
        expected: ME,
        generation: 1,
        first_epoch: 0,
        epoch,
        session: attempt,
        profile: Profile::LegacyOrdinary,
        legacy_incarnation: [9; 16],
        chunks: vec![0, 1],
        token_epoch: epoch,
        token_first_epoch: 0,
    };
    let mut boot = Bootstrap::new(ME.store, 1);
    boot.bugs = *bugs;
    let held: BTreeSet<ChunkIdx> = (0..2)
        .filter(|&c| replica.block(VOL, c, 0).is_some())
        .collect();
    boot.set_held(held);
    boot.set_durable_fence(replica.core.fenced(VOL));
    let mut actions = boot.hello_accepted(hello);
    let mut step = 0;
    while let Some(action) = actions.pop() {
        if step == crash_at {
            return Ok(false);
        }
        step += 1;
        actions.extend(match action {
            BootstrapAction::OpenGrant { hello, .. } => {
                let g = meta.open_grant_for(VOL, &hello)?;
                boot.grant_opened(id, g.grant, g.digest, 0)
            }
            BootstrapAction::ReadGrantPage { grant, .. } => {
                let g = meta.grant(grant).expect("grant");
                let page = GrantPage {
                    grant,
                    cursor: 0,
                    rows: g.rows.clone(),
                    next: g.rows.len() as u32,
                    complete: true,
                    digest: g.digest,
                };
                boot.grant_page(id, page)
            }
            BootstrapAction::FinishGrant { grant, .. } => {
                let proof = meta.finish_grant(grant)?;
                boot.grant_finished(id, proof, replica.core.fenced(VOL))
            }
            BootstrapAction::DeleteEarlierIncarnation { action, .. } => {
                (0..2).for_each(|c| replica.remove_chunk(VOL, c));
                boot.set_held(BTreeSet::new());
                boot.cleanup_done(id, action, true)
            }
            BootstrapAction::PersistFence {
                session,
                action,
                epoch,
                ..
            } => {
                replica.core.raise_fence(VOL, epoch);
                boot.fence_durable(id, action, epoch, session)
            }
            BootstrapAction::FencedIdentity { .. } => return Ok(true),
            BootstrapAction::Refused { reason, .. } => {
                legacy_no_destructive_cleanup(replica)?;
                return Err(format!("refused: {reason}"));
            }
            other => return Err(format!("a legacy session may not {other:?}")),
        });
    }
    Ok(boot.state() == BootstrapState::Ready)
}

/// Every acknowledged block is on the store it was acknowledged by.
fn legacy_no_destructive_cleanup(replica: &Replica) -> Result<(), String> {
    for (chunk, block, value) in ACKED {
        let found = replica.block(VOL, chunk, block);
        if found != Some(value) {
            return Err(format!(
                "legacy_no_destructive_cleanup: chunk {chunk} block {block} is {found:?}, not {value}"
            ));
        }
    }
    Ok(())
}

/// A crash before each step of the first session, a retry, then a takeover.
fn witness(bugs: &Bugs) -> Result<(), String> {
    let mut crashes = 0;
    for crash_at in 0.. {
        let mut meta = IdentityMetadata::default();
        let refs = vec![ReplicaRef::new(0, [1; 16]), ME];
        for r in &refs {
            meta.register_store(r.node, r.store)?;
        }
        let placement = vec![refs; 2];
        meta.create_volume(VOL, 0, 1, Profile::LegacyOrdinary, placement, [0; 16])?;
        meta.attach(VOL, 0)?;
        let mut replica = Replica::with_chunk_size(BLOCKS);
        for chunk in 0..2 {
            replica
                .create_chunk(VOL, chunk, BLOCKS)
                .map_err(|e| format!("{e:?}"))?;
        }
        for (chunk, block, value) in ACKED {
            replica.set_block(VOL, chunk, block, value);
        }
        let ready = session(&mut meta, &mut replica, bugs, 1, crash_at)?;
        legacy_no_destructive_cleanup(&replica)?;
        for attempt in 2..4 {
            replica.restart();
            if !session(&mut meta, &mut replica, bugs, attempt, usize::MAX)? {
                return Err("the retry did not become ready".into());
            }
            legacy_no_destructive_cleanup(&replica)?;
            meta.attach(VOL, 0)?;
        }
        if ready {
            break;
        }
        crashes += 1;
    }
    assert!(crashes >= 4, "only {crashes} crash points");
    Ok(())
}

#[test]
fn enrolled_copies_survive_their_first_sessions() {
    witness(&Bugs::default()).unwrap();
}

#[test]
fn catches_legacy_zero_epoch_cleanup() {
    let bugs = Bugs {
        legacy_zero_epoch_cleanup: true,
        ..Bugs::default()
    };
    let caught = witness(&bugs).unwrap_err();
    assert!(caught.contains("legacy_no_destructive_cleanup"), "{caught}");
}
