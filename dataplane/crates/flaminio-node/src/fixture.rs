//! The lab's corruption fixture (docs/issues/46, S11): what the lab check needs to damage one
//! stored block of a volume of its own and to put it back. It hands out no data, no checksum and
//! no authority over a replica. Only in the lab's build.

use flaminio_format::Uuid;
use flaminio_store::{BlockDevice, ChunkKey, Store};

use crate::volume_uuid;

/// A request about the store's one lease. A number names a lease of this process.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FixtureAsk {
    Status,
    /// Take the lease on a block of a chunk.
    Pin {
        volume: String,
        chunk: u64,
        block: u64,
    },
    /// Whether the block changed since.
    Check(u64),
    /// The same, and the lease ends.
    Release(u64),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FixtureAnswer {
    /// The lease that is held, if any.
    Held(Option<u64>),
    Pinned {
        lease: u64,
        /// The disk's id in its superblock.
        disk: Uuid,
        volume: Uuid,
        /// The block's byte offset on the device.
        offset: u64,
    },
    /// Whether a record covered the block since the lease was taken.
    Changed(bool),
}

/// Answers from memory. `healthy`: the node's clock is not quarantined. If it is, no lease is
/// given, but the block of one that is held can still be put back.
pub(crate) fn answer<D: BlockDevice>(
    store: &mut Store<D>,
    ask: FixtureAsk,
    healthy: bool,
) -> Result<FixtureAnswer, String> {
    let changed = match ask {
        FixtureAsk::Status => return Ok(FixtureAnswer::Held(store.lease())),
        FixtureAsk::Pin { .. } if !healthy => {
            return Err("clock quarantined; operator restart required".into());
        }
        FixtureAsk::Pin {
            volume,
            chunk,
            block,
        } => {
            if !is_run(&volume) {
                return Err(format!("{volume}: not a volume of the scrub check"));
            }
            let key = ChunkKey {
                volume: volume_uuid(&volume),
                index: chunk,
            };
            let (lease, offset) = store
                .lease_block(key, block)
                .map_err(|e| format!("{volume}: {e}"))?;
            return Ok(FixtureAnswer::Pinned {
                lease,
                disk: store.superblock().disk_uuid,
                volume: key.volume,
                offset,
            });
        }
        FixtureAsk::Check(id) => store.lease_changed(id),
        FixtureAsk::Release(id) => store.release_lease(id),
    };
    changed
        .map(FixtureAnswer::Changed)
        .ok_or("no such lease".into())
}

/// Whether the lab check created the volume: `scrub-<unix seconds>-<8 hex digits>`. The fixture
/// touches no other one.
fn is_run(volume: &str) -> bool {
    let parts: Vec<&str> = volume.split('-').collect();
    let ["scrub", seconds, id] = parts[..] else {
        return false;
    };
    !seconds.is_empty()
        && seconds.bytes().all(|b| b.is_ascii_digit())
        && id.len() == 8
        && id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_the_checks_own_volumes_match() {
        for run in ["scrub-1-0123abcd", "scrub-1766620800-ffffffff"] {
            assert!(is_run(run), "{run}");
        }
        for other in [
            "",
            "v",
            "vol1",
            "scrub",
            "scrub-1",
            "scrub--0123abcd",
            "scrub-1-",
            "scrub-1-0123abc",
            "scrub-1-0123abcde",
            "scrub-1-0123ABCD",
            "scrub-1-0123abcg",
            "scrub-x-0123abcd",
            "scrub-1-0123abcd-1",
            "Scrub-1-0123abcd",
            "xscrub-1-0123abcd",
            "scrub-1-0123abcd\n",
            "pvc-scrub-1-0123abcd",
        ] {
            assert!(!is_run(other), "{other:?}");
        }
    }
}
