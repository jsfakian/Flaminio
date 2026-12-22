//! Deleting a chunk replica that a move or a store replacement released.
//!
//! The metadata service lists the copies released on a store; the store's node deletes them and
//! confirms. A released store cannot become a replica of the chunk again until its release is
//! confirmed, and its node lists, deletes and confirms in turn. So a copy listed as released can
//! be needed again only if an earlier confirmation, answered late, freed it after the listing.
//! The chunk's target must then open a session here before it writes: a session that started
//! after the listing was asked for keeps the copy. No rule here depends on time.

use crate::types::Epoch;

/// What a listing said, and when it was asked for.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Listed {
    /// The volume's epoch in the listing.
    pub epoch: Epoch,
    /// The node's count of sessions started, when it asked for the listing.
    pub sessions: u64,
}

/// The volume on this node, at the time of the deletion.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct Here {
    /// The count at the volume's latest session start (0: none).
    pub last_session: u64,
    /// A session of the volume is being set up: it may be about to create the chunk.
    pub starting: bool,
    /// The volume's highest durable fence.
    pub fence: Epoch,
}

/// Why a copy is kept.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Keep {
    NewSession,
    Fenced,
}

/// Whether the released copies of a volume may be deleted. A copy that is kept is listed again.
pub fn may_delete(listed: Listed, here: Here) -> Result<(), Keep> {
    if here.starting || here.last_session > listed.sessions {
        return Err(Keep::NewSession);
    }
    if here.fence > listed.epoch {
        return Err(Keep::Fenced);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_copy_is_kept_once_a_later_session_may_use_it() {
        let listed = Listed {
            epoch: 7,
            sessions: 3,
        };
        let quiet = Here {
            last_session: 3,
            starting: false,
            fence: 7,
        };
        assert_eq!(may_delete(listed, quiet), Ok(()));
        for (here, keep) in [
            (
                Here {
                    last_session: 4,
                    ..quiet
                },
                Keep::NewSession,
            ),
            (
                Here {
                    starting: true,
                    ..quiet
                },
                Keep::NewSession,
            ),
            (Here { fence: 8, ..quiet }, Keep::Fenced),
        ] {
            assert_eq!(may_delete(listed, here), Err(keep));
        }
    }
}
