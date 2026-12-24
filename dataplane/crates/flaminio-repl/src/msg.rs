//! Messages between a target and replica nodes (protocol spec §3–§7).
//!
//! `P` is the payload: the data of an extent. The simulator uses one value per block; the data
//! plane uses handles to buffers.

use std::collections::BTreeSet;

use crate::extent::Extent;
use crate::types::{
    Block, BootstrapId, ChunkIdx, Epoch, LegacyIncarnation, Profile, ReplicaRef, Role, SessionRef,
    StoreGeneration, Version, VolumeId,
};

/// Most blocks one [`Request::Mapped`] covers: its reply then holds at most half as many
/// extents, which fits a frame. A target probes a larger chunk in pieces.
pub const MAX_MAPPED_BLOCKS: Block = 1 << 16;

/// Most blocks one [`Request::Digest`] covers. Digests carry no data (5 bytes a block on the
/// wire), so they go in much larger pieces than repairs: one per default 256 MiB chunk.
pub const MAX_DIGEST_BLOCKS: Block = 1 << 16;

/// A request from a target to a replica node. Every request gets at most one reply.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ToReplica<P> {
    pub vol: VolumeId,
    pub epoch: Epoch,
    /// Session within the epoch. A `Hello` makes it current; other sessions are ignored.
    pub session: u64,
    /// Request id, echoed in the reply.
    pub req: u64,
    pub body: Request<P>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Request<P> {
    /// Opens a session and fences the volume at `epoch`. Reply: [`Response::Fenced`].
    Hello {
        /// The ascending chunk set advertised when this session was opened.
        chunks: Vec<ChunkIdx>,
    },
    /// Confirms the epoch for the lease. Reply: [`Response::Ok`].
    Heartbeat,
    /// A write of one extent. `prune` lets the replica drop uncertain-set entries older than
    /// it: every write below it has completed. Reconciliation writes carry no `prune`.
    Write {
        chunk: ChunkIdx,
        ext: Extent,
        data: P,
        version: Version,
        prune: Option<Version>,
    },
    /// Reply: [`Response::Data`].
    Read { chunk: ChunkIdx, ext: Extent },
    /// Starts a resync filter for the chunk: from now on, remember which blocks got live
    /// writes, and skip copies for them.
    BeginResync { chunk: ChunkIdx },
    /// Every uncertain-set entry of the chunk older than `below` is settled, and so is any
    /// uncertainty left from a restart: the ISR agrees on those blocks (sent once the chunk is
    /// reconciled, and to a replica that joins the ISR). Reply: [`Response::Ok`].
    Settle { chunk: ChunkIdx, below: Version },
    /// A resync copy. Applied to the blocks that got no live write since `BeginResync`.
    Copy {
        chunk: ChunkIdx,
        ext: Extent,
        data: P,
    },
    /// Per-block digests for an extent of at most [`MAX_DIGEST_BLOCKS`] (follow-ups §2).
    /// Reply: [`Response::Digests`].
    /// Unwritten blocks are `None` on the wire; the simulator uses each block's value.
    Digest { chunk: ChunkIdx, ext: Extent },
    /// Sub-extents of `ext` that hold data on this replica (follow-ups §3). Reply:
    /// [`Response::Mapped`]. Unwritten ranges are omitted so the target can skip copies and
    /// discard stale data on the destination. At most [`MAX_MAPPED_BLOCKS`] long.
    Mapped { chunk: ChunkIdx, ext: Extent },
    /// Drops data in `ext` (advisory discard). Reply: [`Response::Ok`]. Used when the source
    /// of a resync or repair has nothing mapped there.
    Discard { chunk: ChunkIdx, ext: Extent },
}

/// A reply from a replica node.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FromReplica<P> {
    pub vol: VolumeId,
    pub epoch: Epoch,
    pub session: u64,
    pub req: u64,
    pub body: Response<P>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Response<P> {
    /// The volume is fenced at the request's epoch. Lists, for every chunk of the volume this
    /// node holds, the extents whose last write may not have completed. A chunk that the `Hello`
    /// named and that has no row is not held there, and gets nothing from the reply.
    Fenced {
        uncertain: Vec<(ChunkIdx, Vec<Extent>)>,
    },
    Ok,
    Data(P),
    /// One CRC-32C per block of the requested extent, of what a read returns: an unwritten
    /// block reads as zeros, so replicas compare by content whatever their layout. The
    /// simulator uses each block's value. `None` means no digest, which counts as differing.
    Digests(Vec<Option<u32>>),
    /// Extents inside the request that hold data. Disjoint, ordered, clipped to the request.
    Mapped(Vec<Extent>),
    /// The volume is fenced at a higher epoch: the sender has been deposed.
    Stale {
        fenced: Epoch,
    },
    /// This store does not hold the chunk of the request, and the chunk's record does not name it
    /// (docs/issues/13, S17).
    NotHeld {
        chunk: ChunkIdx,
        /// The store of the session that answered. The receiver fills it in from its session,
        /// never from the message.
        sender: ReplicaRef,
        /// The record, as read from the metadata service. `None` if it names a node that the
        /// target does not know: it is then none of its proposals.
        record: Option<ChunkRecord>,
    },
}

/// A chunk's record in the metadata service, as a replica read it or as a change would leave it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ChunkRecord {
    /// The volume's epoch.
    pub epoch: Epoch,
    pub isr_ver: u64,
    pub replicas: BTreeSet<ReplicaRef>,
    pub isr: BTreeSet<ReplicaRef>,
}

/// One immutable grant row installed for a Hello session.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SessionAssignment {
    pub chunk: ChunkIdx,
    pub role: Role,
    pub ref_: ReplicaRef,
    pub operation: [u8; 16],
    pub chunk_version: u64,
    pub snapshot_generation: u64,
    pub root_set_digest: [u8; 32],
    pub pending_initial_count: u32,
}

/// Identity Hello accepted by the adapter after local shape checks. The core never
/// activates a session merely because TLS or a token passed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HelloIdentity {
    pub id: BootstrapId,
    pub peer: ReplicaRef,
    pub expected: ReplicaRef,
    pub generation: StoreGeneration,
    pub first_epoch: Epoch,
    pub epoch: Epoch,
    pub session: u64,
    pub profile: Profile,
    pub legacy_incarnation: LegacyIncarnation,
    pub chunks: Vec<ChunkIdx>,
    pub token_epoch: Epoch,
    pub token_first_epoch: Epoch,
}

/// Finish proof returned by metadata. Opaque to the target; the replica checks it
/// against the accepted Hello before any store action.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ReplicaGrantProof {
    pub grant: [u8; 32],
    pub request_digest: [u8; 32],
    pub floor_epoch: Epoch,
    pub store_generation: StoreGeneration,
    pub snapshot_revision: u64,
    pub replica_gate: u64,
    pub profile: Profile,
    pub legacy_incarnation: LegacyIncarnation,
}

/// Fenced reply bound to the exact store identity of the Ready session.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FencedIdentity {
    pub session: SessionRef,
    pub uncertain: Vec<(ChunkIdx, Vec<Extent>)>,
}
