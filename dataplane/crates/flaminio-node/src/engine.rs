//! The engine: one thread that owns the replica service and the volume targets.
//!
//! **Inputs** ([`Input`]):
//! - network events (sessions from other nodes' targets, replies to ours);
//! - metadata answers;
//! - attach requests;
//! - client I/O.
//!
//! **Outputs** ([`Output`]): I/O completions and target state changes.
//!
//! Each turn the engine also ticks its targets, and sends the requests that queued for the
//! local replica as **one batch**, so concurrent writes share a group commit.
//!
//! **Targets** run the verified state machine (`flaminio_repl::target`), and the engine only
//! routes their messages:
//! - to the local replica service, in process;
//! - to other nodes over the network thread, one TLS connection per session;
//! - to the metadata service.
//!
//! **Untrusted data is checked before it reaches a target.** A data reply must be exactly the
//! length the engine asked for. Otherwise it is dropped, and the target's timeout treats the
//! replica as failed.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::net::SocketAddr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, mpsc};
use std::time::{Duration, Instant};

use crate::clock::{ClockDomain, ClockGeneration, ClockObserver, ClockSample, SuccessPermit};
use bytes::Bytes;
use flaminio_format::layout::Layout;
use flaminio_metaclient::{Answer, Call, MetaClient, pb};
use flaminio_net::BLOCK;
use flaminio_net::frame::{Frame, RecordRef};
use flaminio_net::handoff::{Purpose, VerifiedHandoff};
use flaminio_net::initialization::VerifiedInitialization;
use flaminio_net::session::AcceptedIdentity;
use flaminio_repl::extent::Extent;
use flaminio_repl::geometry::{self, Geometry};
use flaminio_repl::initialization::{Profile, valid_operation};
use flaminio_repl::latency::{LatencyConfig, LatencyJudgement};
use flaminio_repl::maintenance::{End, MAX_LISTED, Maintainer, Output as MOut};
use flaminio_repl::meta::{
    ChunkMeta, Hold, MAX_CHANGES_PER_REQUEST, MetaReply, MetaRequest, VolumeMeta,
};
use flaminio_repl::msg::{ChunkRecord, FromReplica, Request, Response, ToReplica};
use flaminio_repl::release::Listed;
use flaminio_repl::replacement::{Change, Membership, Move, Row, Step};
use flaminio_repl::target::{Event, FastRead, Op, OpResult, Output as TOut, ResyncSummary, Target};
use flaminio_repl::types::{Block, NodeId, ReplicaRef as CoreRef, Role, Timing};
use flaminio_store::{BlockDevice, Stats};
use smol::channel;

use crate::lookup::{Lookups, VolumeLife, Waiter};
use crate::net::{ConnId, Key, Net, NetCommand, NetEvent};
use crate::qos::{Gate, Policy};
use crate::replica::{
    ChunkCopy, Committed, Lookup, ReplicaService, Reply, SessionRef, assignment_from_pb, bytes32,
};
use crate::scrub::{Scrub, ScrubAnswer, ScrubConfig, ScrubReader, ScrubStatus};
use flaminio_repl::msg::ReplicaGrantProof;
use flaminio_repl::replica::{BootstrapAction, GrantPage};
use flaminio_repl::types::{BootstrapId, Profile as IdentityProfile};

/// Data in flight.
#[derive(Clone, PartialEq, Eq)]
pub enum Payload {
    /// A shared, immutable buffer: sliced and passed on (to frames, to the store) without a
    /// copy.
    Bytes(Bytes),
    /// A client read's data, already placed in the client's buffer by the frontend.
    Placed(usize),
}

impl Payload {
    pub fn len(&self) -> usize {
        match self {
            Payload::Bytes(b) => b.len(),
            Payload::Placed(n) => *n,
        }
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// The bytes, shared (no copy).
    fn shared(&self) -> Bytes {
        match self {
            Payload::Bytes(b) => b.clone(),
            Payload::Placed(_) => unreachable!("placed data is never forwarded"),
        }
    }
}

impl std::fmt::Debug for Payload {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "<{} bytes>", self.len())
    }
}

/// Where metadata calls go. The engine's answers come back as [`Input::Meta`].
pub trait MetaPort: Send {
    fn call(&self, id: u64, call: Call);
}

impl MetaPort for MetaClient {
    fn call(&self, id: u64, call: Call) {
        MetaClient::call(self, id, call);
    }
}

/// How long, by default, a commit may wait for writes to gather (see `Engine::set_commit_gather`):
/// longer than a client takes to send a write again after its acknowledgement, short against a
/// commit (a flush takes milliseconds). Measured in the lab's VMs at 4K QD32: 100 µs ran out
/// for 80% of the commits (16 writes each), 300 µs gathered 23.5, like commits that block the
/// queue thread, and longer windows gained nothing.
pub const DEFAULT_GATHER: Duration = Duration::from_micros(300);

/// Default floor on write-data bytes gathered into one commit (see [`Engine::set_commit_target_bytes`]).
/// With it, staged groups are held (docs/issues/10): 1M QD8 on fl-b, from ~686 MiB/s to ~849 (86%
/// of raw across the disk), every commit carrying the 16 requests in flight. Zero: count/time
/// gather only, as before.
pub const DEFAULT_COMMIT_TARGET_BYTES: u64 = 8 << 20;

/// The least window of a large-write wait (docs/issues/10, S1): a client sends its 1 MiB writes
/// again 0.4–1.1 ms after a landing (fl-b).
const LARGE_WINDOW: Duration = Duration::from_millis(2);

/// How long past its window a large-write wait goes on while large writes are being copied in
/// (docs/issues/10, S4).
const ARRIVALS_LIMIT: Duration = Duration::from_millis(8);

/// The most read-only frontends one attachment generation serves at once (issue #79, readonly
/// raw block): defence in depth against a faulty plugin, bounding concurrent devices, not the
/// ublk ids they consume over time; not a tenant limit (the control socket is root-only).
pub const MAX_READONLY_FRONTENDS: usize = 64;

/// Requests a local commit holds back (docs/issues/10): who sent them, in order; how many are
/// writes, their payload bytes, and how many of the writes are large ([`flaminio_store::large`]).
#[derive(Default)]
struct LocalGroup {
    from: Vec<LocalFrom>,
    writes: usize,
    bytes: u64,
    large: usize,
    /// Started at once for a request queued behind it (or to settle): no wait after its
    /// landing, so that the request starts then.
    forced: bool,
}

/// Which wait for writes to gather a commit is in (docs/issues/10, S1).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Wait {
    /// After large writes, holding: 2 ms at least, and longer while large writes are being
    /// copied in.
    Large,
    /// Otherwise: the gather window.
    Small,
}

/// A wait for writes to gather: until `target` writes are queued or staged, or `until`.
#[derive(Clone, Copy, Debug)]
struct Gather {
    target: usize,
    until: Instant,
    wait: Wait,
    /// It went on past its window for writes being copied in (counted once).
    held: bool,
    /// ... and reached the limit (counted once).
    limited: bool,
}

/// Local commits since the last report.
#[derive(Default)]
struct CommitStats {
    commits: u64,
    writes: u64,
    /// Started when their wait for writes ran out.
    expired: u64,
    /// Staged groups among them.
    staged: u64,
    /// Waits that went on past their window for writes being copied in.
    arrival_waits: u64,
    /// ... up to the limit.
    limit_hits: u64,
}

#[derive(Debug, Clone)]
pub struct EngineConfig {
    /// This node's name.
    pub node: String,
    /// This node's replication address (`ip:port`), registered with the metadata service.
    pub address: String,
    pub timing: Timing,
    /// Largest repair or resync copy, in blocks.
    pub max_io: Block,
    /// Interval of node-liveness heartbeats; None: none.
    pub heartbeat: Option<Duration>,
    /// Most maintenance targets at a time (docs/issues/17, S14); 0 starts none.
    pub max_maintenance: usize,
    /// How every target judges its nodes by their write latency (docs/issues/47); None: not at all.
    pub latency: Option<LatencyConfig>,
}

/// What an attach and its target are for: the volume's record at their epoch decides.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    /// A consumer of the volume, through a device.
    Client,
    /// The volume's pending moves (docs/issues/17): no device, and no client I/O. Its generation
    /// ends with one `Output::Detached`, whatever ends it.
    Maintenance,
}

/// Client I/O on a volume. Offsets and lengths are 4 KiB-aligned.
#[derive(Debug, Clone)]
pub enum Io {
    Read {
        offset: u64,
        len: u64,
    },
    /// A read whose data the frontend places itself: pieces from the local replica come as
    /// [`Output::LocalRead`] to carry out, pieces from other replicas as [`Output::Piece`],
    /// and `Done` carries no data.
    ReadDirect {
        offset: u64,
        len: u64,
    },
    Write {
        offset: u64,
        /// Shared: sliced per chunk and passed to the replicas without a copy. Best 4 KiB
        /// aligned, so the local store writes it as is.
        data: Bytes,
    },
}

impl Io {
    /// Its byte offset and length.
    fn range(&self) -> (u64, u64) {
        match self {
            Io::Read { offset, len } | Io::ReadDirect { offset, len } => (*offset, *len),
            Io::Write { offset, data } => (*offset, data.len() as u64),
        }
    }
}

/// A client read admitted on the fast path ([`Engine::try_fast_read`]): every piece is on the
/// local replica, and the frontend reads them from the store itself.
#[derive(Debug)]
pub struct FastLocal {
    clock_generation: ClockGeneration,
    volume: String,
    generation: u64,
    pieces: Vec<FastPiece>,
}

#[derive(Debug)]
struct FastPiece {
    fr: FastRead,
    /// The local replica's session it was admitted on.
    sref: SessionRef,
    /// Byte offset and length of the piece within the client's read.
    at: usize,
    len: usize,
    key: flaminio_store::ChunkKey,
    offset: u64,
    epoch: u64,
}

impl FastLocal {
    /// The pieces, as (byte offset in the client's read, length).
    pub fn pieces(&self) -> impl Iterator<Item = (usize, usize)> + '_ {
        self.pieces.iter().map(|p| (p.at, p.len))
    }
}

/// A piece of a direct read to serve from the local replica: plan it with
/// [`Engine::plan_local_read`] into the client's buffer at `at`, read it, verify it, and report
/// with [`Engine::local_read_done`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalRead {
    pub op: u64,
    /// Byte offset of the piece within the operation.
    pub at: usize,
    pub len: usize,
    token: u64,
    pub generation: u64,
    clock_generation: ClockGeneration,
}

#[derive(Debug, thiserror::Error, Clone, PartialEq, Eq)]
pub enum IoError {
    #[error("clock quarantined; operator restart required")]
    ClockQuarantined,
    #[error("the volume is not attached here")]
    NotAttached,
    #[error("misaligned or out of range")]
    Invalid,
    #[error("the target was deposed: the volume moved to another node")]
    Deposed,
    #[error("no replica could serve the read")]
    Unreadable,
    #[error("the local store failed; operator restart required")]
    StoreFailed,
}

/// A delete's reply and optional node admission token. Completion belongs to the engine,
/// even if the socket stops waiting. Dropping queued work also releases its own token.
pub struct DeleteReply {
    reply: mpsc::Sender<Result<usize, String>>,
    completed: Option<Arc<std::sync::atomic::AtomicBool>>,
}

impl From<mpsc::Sender<Result<usize, String>>> for DeleteReply {
    fn from(reply: mpsc::Sender<Result<usize, String>>) -> Self {
        Self {
            reply,
            completed: None,
        }
    }
}

impl DeleteReply {
    pub fn tracked(
        reply: mpsc::Sender<Result<usize, String>>,
        completed: Arc<std::sync::atomic::AtomicBool>,
    ) -> Self {
        Self {
            reply,
            completed: Some(completed),
        }
    }

    fn send(self, result: Result<usize, String>) {
        let _ = self.reply.send(result);
    }
}

impl Drop for DeleteReply {
    fn drop(&mut self) {
        if let Some(completed) = &self.completed {
            completed.store(true, Ordering::Release);
        }
    }
}

/// Immutable local attachment authority. Initializer proof is never ordinary exposure authority.
#[derive(Clone, Debug)]
pub enum AttachmentAuthority {
    Normal,
    Operation(String),
    Initialization(VerifiedInitialization),
}

impl AttachmentAuthority {
    pub fn operation(&self) -> Option<&str> {
        match self {
            Self::Normal => None,
            Self::Operation(operation) => Some(operation),
            Self::Initialization(proof) => Some(&proof.claims().operation),
        }
    }

    pub fn purpose(&self) -> Purpose {
        match self {
            Self::Normal | Self::Operation(_) => Purpose::Normal,
            Self::Initialization(_) => Purpose::Initialization,
        }
    }

    pub fn same_operation(&self, other: &Self) -> bool {
        self.purpose() == other.purpose() && self.operation() == other.operation()
    }

    /// Check operation syntax and the separate FLCI proof against the exact FLCT claims.
    /// Process freshness and authoritative metadata are checked independently by the engine.
    pub fn matches_proof(&self, proof: &VerifiedHandoff) -> bool {
        if self.operation().is_some_and(|op| !valid_operation(op)) {
            return false;
        }
        match self {
            Self::Initialization(initializer) => {
                let c = proof.claims();
                initializer.matches_operation(
                    &c.volume,
                    c.first_epoch,
                    c.epoch,
                    &c.node,
                    &initializer.claims().operation,
                    Profile::Ext4,
                )
            }
            _ => true,
        }
    }

    fn admit(&self, volume: &pb::Volume, first_epoch: u64) -> Result<(), String> {
        let state = validate_use(volume, first_epoch)?;
        let allowed = match self {
            Self::Normal | Self::Operation(_) => matches!(
                pb::InitializationPhase::try_from(state.state),
                Ok(pb::InitializationPhase::SealedRaw | pb::InitializationPhase::ReadyFs)
            ),
            Self::Initialization(initializer) => {
                matches!(
                    pb::InitializationPhase::try_from(state.state),
                    Ok(pb::InitializationPhase::Reserved | pb::InitializationPhase::Started)
                ) && initializer.matches_operation(
                    &volume.id,
                    state.first_epoch,
                    volume.epoch,
                    &volume.target,
                    &state.operation,
                    Profile::Ext4,
                )
            }
        };
        if !allowed {
            return Err("incompatible or private initialization use authority".into());
        }
        Ok(())
    }
}

/// Validate only the authority disclosed by GetVolume. Its public protobuf deliberately has
/// no persisted schema/nonce/revision; the separate signed proofs bind private process authority.
fn validate_use(volume: &pb::Volume, first_epoch: u64) -> Result<&pb::InitializationState, String> {
    use pb::{InitializationPhase as Phase, UseProfile as Profile};
    let invalid = || "missing or inconsistent metadata use authority".to_string();
    let desired = Profile::try_from(volume.use_profile).map_err(|_| invalid())?;
    let state = volume.initialization.as_ref().ok_or_else(invalid)?;
    let effective = Profile::try_from(state.effective_profile).map_err(|_| invalid())?;
    let phase = Phase::try_from(state.state).map_err(|_| invalid())?;
    if state.first_epoch != first_epoch || first_epoch > volume.epoch {
        return Err(invalid());
    }
    if first_epoch == 0 {
        if volume.legacy_incarnation.len() != 16
            || volume.legacy_incarnation.iter().all(|&b| b == 0)
            || volume.identity_schema != 2
        {
            return Err("FirstEpoch 0 requires the enrolled legacy incarnation profile".into());
        }
    } else if !volume.legacy_incarnation.is_empty() {
        return Err(invalid());
    }
    let history = !state.operation.is_empty() || !state.node.is_empty() || state.epoch != 0;
    let valid_history = valid_operation(&state.operation)
        && valid_node_name(&state.node)
        && state.epoch > first_epoch
        && state.epoch <= volume.epoch;
    let valid = match phase {
        Phase::Unknown => effective == Profile::Unknown && !history,
        Phase::SealedRaw => effective == Profile::Raw && !history,
        Phase::FreshFs => {
            first_epoch != 0 && effective == Profile::Ext4 && desired == Profile::Ext4 && !history
        }
        Phase::Reserved | Phase::Started => {
            first_epoch != 0
                && effective == Profile::Ext4
                && desired == Profile::Ext4
                && valid_history
                && state.node == volume.target
                && state.epoch == volume.epoch
        }
        // Completed initialization history belongs to its original node/epoch, including
        // after normal cross-node remounts. History-free ReadyFs is recognized, nonfresh use.
        Phase::ReadyFs => {
            effective == Profile::Ext4 && (!history || (desired == Profile::Ext4 && valid_history))
        }
    };
    if !valid {
        return Err(invalid());
    }
    Ok(state)
}

pub enum Input {
    Net(NetEvent),
    Meta {
        id: u64,
        answer: Answer,
    },
    /// Become the target of `volume`, with the capability token from its attach.
    Attach {
        volume: String,
        proof: VerifiedHandoff,
        generation: u64,
        kind: Kind,
    },
    /// Operation-bound normal attachment or private initialization, using separately verified
    /// FLCI authority for the latter. No mutation RPC or agent credential is used by this engine.
    AttachOperation {
        volume: String,
        proof: VerifiedHandoff,
        generation: u64,
        authority: AttachmentAuthority,
    },
    /// The driver has made this attach's run mark durable. No Hello is sent before this.
    Marked {
        volume: String,
        generation: u64,
    },
    Io {
        volume: String,
        generation: u64,
        op: u64,
        io: Io,
    },
    /// Test and diagnosis: read the local replica's copy of a range, around the target.
    InspectLocal {
        volume: String,
        offset: u64,
        len: u64,
        reply: mpsc::Sender<Option<Vec<u8>>>,
    },
    /// The chunk copies on this node, of every volume or of one, from memory.
    ListCopies {
        volume: Option<String>,
        reply: mpsc::Sender<Vec<ChunkCopy>>,
    },
    /// The scrub reader's answer to read `id`: the CRC-32C of each block, or the error.
    ScrubDone {
        id: u64,
        result: std::io::Result<Vec<u32>>,
    },
    /// Start a pass over this node's disk, unless one runs.
    ScrubStart {
        reply: mpsc::Sender<ScrubAnswer>,
    },
    /// Stop the running pass. The answer does not wait for its end.
    ScrubStop {
        reply: mpsc::Sender<ScrubAnswer>,
    },
    ScrubStatus {
        reply: mpsc::Sender<ScrubStatus>,
    },
    /// The lab's corruption fixture. Under a quarantined clock it gives no lease, and answers the
    /// rest.
    #[cfg(feature = "lab-tools")]
    Fixture {
        ask: crate::fixture::FixtureAsk,
        reply: mpsc::Sender<Result<crate::fixture::FixtureAnswer, String>>,
    },
    /// Test only: drop every request from other nodes' targets until this instant.
    #[doc(hidden)]
    Deafen {
        until: Instant,
    },
    /// Stop being the target of `volume`, as if the target had crashed: its pending I/O
    /// fails, and the next target reconciles what was in flight.
    Detach {
        volume: String,
        generation: u64,
    },
    /// End the maintenance attach or target of this generation, and nothing else. `why` is for
    /// the log.
    DetachMaintenance {
        volume: String,
        generation: u64,
        why: &'static str,
    },
    /// The driver refused the start of this `Output::Maintain`: no attach follows.
    MaintainFailed {
        volume: String,
        epoch: u64,
    },
    /// Delete the local replicas of a volume deleted from the metadata service (see
    /// `ReplicaService::begin_delete`). Refused while this node is its target.
    DeleteReplicas {
        volume: String,
        reply: DeleteReply,
    },
    /// Nothing: wakes the engine's driver.
    Nop,
    Stop,
}

impl Input {
    /// Whether it is about the scrub pass, which a quarantined clock does not stop.
    fn is_scrub(&self) -> bool {
        matches!(
            self,
            Self::ScrubDone { .. }
                | Self::ScrubStart { .. }
                | Self::ScrubStop { .. }
                | Self::ScrubStatus { .. }
        )
    }
}

#[derive(Debug)]
pub enum Output {
    Done {
        generation: u64,
        op: u64,
        result: Result<Option<Vec<u8>>, IoError>,
        permit: Option<SuccessPermit>,
    },
    Attached {
        volume: String,
        generation: u64,
        epoch: u64,
        size: u64,
    },
    AttachFailed {
        volume: String,
        generation: u64,
        why: String,
    },
    /// A newer target took the volume over. Its pending I/O failed.
    Deposed { volume: String, generation: u64 },
    /// The volume was detached. Its pending I/O failed.
    Detached { volume: String, generation: u64 },
    /// The local store is unusable. Its pending I/O failed and its device must stop.
    TargetFailed { volume: String, generation: u64 },
    /// Persist the volume's run mark outside the engine lock, then send `Input::Marked`.
    MarkEpoch {
        volume: String,
        generation: u64,
        epoch: u64,
    },
    /// Start a maintenance target of `volume` with this token and handoff: `Input::Attach` of
    /// kind maintenance, or `Input::MaintainFailed`, answers it, once.
    Maintain {
        volume: String,
        epoch: u64,
        token: Secret,
        handoff: Secret,
    },
    /// A piece of a direct read to read from the local store (see [`LocalRead`]).
    LocalRead(LocalRead),
    /// A piece of a direct read that came from another replica: copy it to the operation's
    /// buffer at `at`.
    Piece {
        generation: u64,
        clock_generation: ClockGeneration,
        op: u64,
        at: usize,
        data: Bytes,
    },
}

/// A signed credential, which no log or panic message may show.
#[derive(Clone, PartialEq, Eq)]
pub struct Secret(pub Vec<u8>);

impl std::fmt::Debug for Secret {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_tuple("Secret").finish_non_exhaustive()
    }
}

// Equality compares observable results; a permit is an uncloneable delivery capability,
// not part of the client's result. Callers inspecting admission use the permit explicitly.
impl PartialEq for Output {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (
                Self::Done {
                    generation: ag,
                    op: a,
                    result: ar,
                    ..
                },
                Self::Done {
                    generation: bg,
                    op: b,
                    result: br,
                    ..
                },
            ) => ag == bg && a == b && ar == br,
            (
                Self::Attached {
                    volume: a,
                    generation: ag,
                    epoch: ae,
                    size: az,
                },
                Self::Attached {
                    volume: b,
                    generation: bg,
                    epoch: be,
                    size: bz,
                },
            ) => ag == bg && a == b && ae == be && az == bz,
            (
                Self::AttachFailed {
                    volume: a,
                    generation: ag,
                    why: ar,
                },
                Self::AttachFailed {
                    volume: b,
                    generation: bg,
                    why: br,
                },
            ) => ag == bg && a == b && ar == br,
            (
                Self::Deposed {
                    volume: a,
                    generation: ag,
                },
                Self::Deposed {
                    volume: b,
                    generation: bg,
                },
            )
            | (
                Self::TargetFailed {
                    volume: a,
                    generation: ag,
                },
                Self::TargetFailed {
                    volume: b,
                    generation: bg,
                },
            )
            | (
                Self::Detached {
                    volume: a,
                    generation: ag,
                },
                Self::Detached {
                    volume: b,
                    generation: bg,
                },
            ) => ag == bg && a == b,
            (
                Self::MarkEpoch {
                    volume: a,
                    generation: ag,
                    epoch: ae,
                },
                Self::MarkEpoch {
                    volume: b,
                    generation: bg,
                    epoch: be,
                },
            ) => ag == bg && a == b && ae == be,
            (
                Self::Maintain {
                    volume: a,
                    epoch: ae,
                    token: at,
                    handoff: ah,
                },
                Self::Maintain {
                    volume: b,
                    epoch: be,
                    token: bt,
                    handoff: bh,
                },
            ) => a == b && ae == be && at == bt && ah == bh,
            (Self::LocalRead(a), Self::LocalRead(b)) => a == b,
            (
                Self::Piece {
                    generation: ag,
                    op: a,
                    at: aa,
                    data: ad,
                    ..
                },
                Self::Piece {
                    generation: bg,
                    op: b,
                    at: ba,
                    data: bd,
                    ..
                },
            ) => ag == bg && a == b && aa == ba && ad == bd,
            _ => false,
        }
    }
}
impl Eq for Output {}

/// An admitted local read, waiting for the frontend.
struct PendingLocal {
    clock_generation: ClockGeneration,
    generation: u64,
    volume: String,
    /// The local replica's session the read was admitted on.
    sref: SessionRef,
    session: u64,
    req: u64,
    key: flaminio_store::ChunkKey,
    offset: u64,
    epoch: u64,
}

/// A client operation, split into one target operation per chunk it touches.
struct ClientOp {
    chunks: Vec<u32>,
    pending: usize,
    failed: Option<IoError>,
    read: Option<Vec<u8>>,
    direct: bool,
}

#[derive(Clone)]
enum Sess {
    Local {
        session: u64,
        sref: Option<SessionRef>,
        roles: BTreeMap<u32, Role>,
        assignment_bytes: usize,
    },
    Remote {
        session: u64,
        key: Key,
        /// The store that the Hello named.
        store: [u8; 16],
        roles: BTreeMap<u32, Role>,
    },
}

/// A Hello refused because the volume's membership changed while the replica read its grant,
/// which the target's own changes do. Only the grant is stale: the next Hello gets a new one.
const GRANT_CHANGED: &str = "grant_changed";
/// The refusal of the Hello that completed the node's initial copies: only a new session, whose
/// grant names them as earned, may use them.
const INITIAL_REOPEN: &str = "initial_complete_reopen";
/// How often in a row the target sends a Hello refused for one of these reasons again at once.
/// After that the refusal counts as any other: the request timeout fails the session. The replica
/// chooses the reason, so without a bound a faulty one would stay in the ISR and block writes.
const HELLO_RETRIES: u32 = 4;
/// The refusal of a Hello whose grant creates more chunks than the node has room for. It comes
/// before any cleanup, fence or creation.
const NO_SLOTS: &str = "slots";

struct TargetRt {
    sm: Target<Payload>,
    view: VolumeMeta,
    /// The attach attempt that owns this target, including its metadata requests.
    generation: u64,
    kind: Kind,
    token: Vec<u8>,
    authority: AttachmentAuthority,
    /// The volume's first epoch, from the token: the local replica's session carries it, as a
    /// remote one's token does (docs/issues/30, S6).
    first_epoch: u64,
    /// Signed FE0 LID from the verified token; zero when first_epoch is positive.
    legacy_incarnation: [u8; 16],
    /// Refresh uses ReadIdentityVolumePage when GetVolume refuses a paged volume.
    paged: bool,
    page: Option<PageAssembly>,
    /// Exact stores of every chunk. Empty on a pre-activation or test fixture volume.
    members: Membership,
    identity: bool,
    /// One in-flight ReplaceReplicaStore or replacement drop, owned by the engine.
    replace_busy: bool,
    size: u64,
    chunk_size: u64,
    replica_count: usize,
    /// NodeId → node name, and address.
    nodes: Vec<String>,
    addrs: Vec<Option<SocketAddr>>,
    local: NodeId,
    sessions: BTreeMap<NodeId, Sess>,
    /// Hellos sent again at once since the node's last open session ([`HELLO_RETRIES`]).
    hello_retries: BTreeMap<NodeId, u32>,
    ops: BTreeMap<u64, ClientOp>,
    /// Target operation → (client operation, byte offset in it, length).
    subs: BTreeMap<u64, (u64, usize, usize)>,
    /// Outstanding read requests to replicas: (node, req) → expected bytes.
    reads: BTreeMap<(NodeId, u64), usize>,
    deposed_reported: bool,
    /// The metadata service has no such volume any more.
    gone: bool,
    /// When a suspicion of each kind was last logged, by node.
    suspected: BTreeMap<(NodeId, &'static str), Instant>,
    /// The volume's limits, and the client requests that wait for credit in front of `sm`. None:
    /// unlimited.
    qos: Option<Gate<(u64, Io)>>,
}

impl TargetRt {
    /// The client operations that a target which ends leaves: those in flight, then the held.
    fn unanswered(&mut self) -> Vec<u64> {
        let held = self.qos.as_mut().map(Gate::drain).unwrap_or_default();
        let held = held.into_iter().map(|(op, _)| op);
        self.ops.keys().copied().chain(held).collect()
    }

    /// A move is pending on a chunk, a replacement included, as far as the target knows.
    fn has_work(&self) -> bool {
        self.view.has_work() || self.members.rows().iter().any(|r| r.moving.is_some())
    }

    /// The id of node `name` in this target's views, adding it if new. A new node's address
    /// comes from the next node list ([`TargetRt::missing_addrs`]).
    fn node_id(&mut self, name: &str) -> NodeId {
        match self.nodes.iter().position(|n| n == name) {
            Some(i) => i as NodeId,
            None => {
                self.nodes.push(name.to_string());
                self.addrs.push(None);
                (self.nodes.len() - 1) as NodeId
            }
        }
    }

    fn chunk_meta(&mut self, c: &pb::ChunkMeta) -> ChunkMeta {
        let (replicas, isr, moving_from, moving_to) = chunk_membership(c)
            .unwrap_or_else(|| (Vec::new(), Vec::new(), String::new(), String::new()));
        // Same-node replacement is driven by the engine, not the name-based move steps.
        let moving = (!moving_from.is_empty() && c.move_kind != pb::MoveKind::Replacement as i32)
            .then(|| (self.node_id(&moving_from), self.node_id(&moving_to)));
        ChunkMeta {
            replicas: replicas.iter().map(|r| self.node_id(r)).collect(),
            isr: isr.iter().map(|r| self.node_id(r)).collect(),
            isr_ver: c.isr_ver,
            moving,
        }
    }

    /// Validate a complete metadata payload before assigning any new peer IDs.
    fn valid_chunks(&self, chunks: &[pb::ChunkMeta]) -> bool {
        if !valid_chunk_membership(chunks, self.replica_count, self.view.min_isr) {
            return false;
        }
        let mut added = BTreeSet::new();
        for c in chunks {
            let Some((replicas, _, moving_from, moving_to)) = chunk_membership(c) else {
                return false;
            };
            for name in replicas.iter().chain([&moving_from, &moving_to]) {
                if !name.is_empty() && !self.nodes.contains(name) {
                    added.insert(name.clone());
                }
            }
        }
        // Peer IDs are retained across moves, so bound the accumulated map before narrowing.
        self.nodes
            .len()
            .checked_add(added.len())
            .and_then(|n| n.checked_sub(1))
            .is_some_and(|last| NodeId::try_from(last).is_ok())
    }

    /// The volume may have grown since the attach (docs/issues/70), which changes no epoch:
    /// [`validate_volume`] checks that its size is whole chunks, with a record for each.
    fn valid_refresh(&self, volume: &str, v: &pb::Volume) -> bool {
        let grown = v.epoch == self.view.epoch && v.size_bytes > self.size;
        validate_volume(volume, v).is_ok()
            && (v.size_bytes == self.size || grown)
            && v.chunk_bytes == self.chunk_size
            && v.replicas as usize == self.replica_count
            && v.min_isr as usize == self.view.min_isr
            && valid_node_name(&v.target)
            && (v.epoch != self.view.epoch || v.target == self.nodes[self.local as usize])
            && (v.chunks.get(..self.view.chunks.len()))
                .is_some_and(|attached| self.valid_chunks(attached))
    }

    /// The exact stores of a chunk record that [`TargetRt::valid_chunks`] accepted.
    fn row(&mut self, c: &pb::ChunkMeta) -> Row {
        let refs = |rt: &mut Self, refs: &[pb::ReplicaRef]| {
            refs.iter().filter_map(|r| rt.exact(r)).collect::<Vec<_>>()
        };
        Row {
            replicas: refs(self, &c.replica_refs),
            isr: refs(self, &c.isr_refs),
            version: c.isr_ver,
            moving: match (&c.moving_from_ref, &c.moving_to_ref) {
                (Some(from), Some(to)) => {
                    self.exact(from).zip(self.exact(to)).map(|(from, to)| Move {
                        from,
                        to,
                        operation: c.move_operation.as_slice().try_into().unwrap_or_default(),
                        replacement: c.move_kind == pb::MoveKind::Replacement as i32,
                    })
                }
                _ => None,
            },
            pending_initial: c.initial_pending_refs.len() as u32,
            released: c.released_refs.len(),
        }
    }

    fn exact(&mut self, r: &pb::ReplicaRef) -> Option<CoreRef> {
        let store = crate::replica::parse_uuid(&r.device_uuid)?;
        Some(CoreRef::new(self.node_id(&r.node), store))
    }

    /// Whether to log a suspicion of `node`: a peer can raise one with each session or answer.
    fn log_suspect(&mut self, now: Instant, node: NodeId, reason: &'static str) -> bool {
        let last = self.suspected.get(&(node, reason));
        if last.is_some_and(|&at| now.saturating_duration_since(at) < SUSPECT_LOG_EVERY) {
            return false;
        }
        self.suspected.insert((node, reason), now);
        true
    }

    /// A `NotHeld` of node `from`. Its sender is the store of the session: the frame names none.
    /// A record that names a node unknown here is none of this target's changes.
    fn not_held(
        &mut self,
        from: NodeId,
        session: u64,
        frame: Frame,
    ) -> Option<(u64, Response<Payload>)> {
        let Frame::NotHeld {
            req,
            chunk,
            epoch,
            isr_ver,
            replicas,
            isr,
        } = frame
        else {
            return None;
        };
        let store = match self.sessions.get(&from)? {
            Sess::Local {
                session: s,
                sref: Some(sref),
                ..
            } if *s == session => sref.store,
            Sess::Remote {
                session: s, store, ..
            } if *s == session => *store,
            _ => return None,
        };
        // A read answered so gets no data.
        self.reads.remove(&(from, req));
        let known = |r: &RecordRef| {
            let node = self.nodes.iter().position(|n| *n == r.node)?;
            Some(CoreRef::new(node as NodeId, r.store))
        };
        let refs = |refs: &[RecordRef]| refs.iter().map(known).collect::<Option<BTreeSet<_>>>();
        let record = refs(&replicas)
            .zip(refs(&isr))
            .map(|(replicas, isr)| ChunkRecord {
                epoch,
                isr_ver,
                replicas,
                isr,
            });
        let body = Response::NotHeld {
            chunk,
            sender: CoreRef::new(from, store),
            record,
        };
        Some((req, body))
    }

    /// Keeps chunks out of the Hellos to the stores that are not assigned them.
    fn withhold(&mut self, peers: &PeerStores) {
        for (n, name) in self.nodes.iter().enumerate().filter(|_| self.identity) {
            let store = peers.get(name).map(|&(store, ..)| store);
            if let Some(store) = store.filter(|store| *store != [0; 16]) {
                let n = n as NodeId;
                self.sm.withhold(n, self.members.withheld(n, store));
            }
        }
    }

    /// Retain per-chunk monotonicity when refresh and ISR replies cross in flight.
    fn merge_chunk(&mut self, i: usize, new: &pb::ChunkMeta) {
        if self.identity {
            let row = self.row(new);
            if let Some(node) = self.members.merge(i as u32, row) {
                self.sm.require_full_copy(i as u32, node);
            }
            if let Some(row) = self.members.rows().get(i) {
                self.view.chunks[i] = row.view();
            }
            return;
        }
        let version = self.view.chunks[i].isr_ver;
        if new.isr_ver >= version {
            let meta = self.chunk_meta(new);
            if new.isr_ver > version {
                self.view.chunks[i] = meta;
            } else {
                self.view.chunks[i].moving = meta.moving;
            }
        }
    }

    fn missing_addrs(&self) -> bool {
        self.addrs
            .iter()
            .enumerate()
            .any(|(i, a)| a.is_none() && i as NodeId != self.local)
    }
}

fn end_text(why: End) -> &'static str {
    match why {
        End::NoWork => "no work left",
        End::Deposed => "deposed",
        End::Gone => "the volume is gone",
        End::Detached => "detached",
        End::StartFailed => "the start failed",
    }
}

fn valid_node_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 128
        && name.as_bytes()[0].is_ascii_alphanumeric()
        && name
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'.' | b'_' | b'-'))
}

fn grant_reservation_bytes(chunks: usize, token: usize) -> usize {
    chunks
        .max(1)
        .saturating_mul(512)
        .saturating_add(token)
        .saturating_add(512)
}

fn volume_lid(v: &pb::Volume) -> [u8; 16] {
    let mut lid = [0; 16];
    if v.first_epoch == 0 && v.legacy_incarnation.len() == 16 {
        lid.copy_from_slice(&v.legacy_incarnation);
    }
    lid
}

/// The rows of each page of a volume but its last: what is asked for, and what the service sends.
pub(crate) const PAGE_ROWS: usize = 128;
/// A volume has a page for every [`PAGE_ROWS`] chunks, so this bounds its read too. The client
/// refuses a larger reply already.
const PAGE_BYTES: usize = flaminio_metaclient::VOLUME_PAGE_BYTES;

/// The one way that the data plane reads a volume: the metadata service refuses a limited volume
/// to a caller that does not say it enforces the limits.
pub(crate) fn get_volume(id: &str) -> pb::GetVolumeRequest {
    pb::GetVolumeRequest {
        id: id.to_string(),
        enforces_qos: true,
    }
}

pub(crate) fn page_request(
    volume: &str,
    first_epoch: u64,
    lid: &[u8],
    next_chunk: u32,
    header_revision: i64,
    gate_revision: i64,
) -> pb::ReadIdentityVolumePageRequest {
    pb::ReadIdentityVolumePageRequest {
        volume: volume.to_string(),
        first_epoch,
        next_chunk,
        limit: PAGE_ROWS as u32,
        expected_header_revision: header_revision,
        expected_replica_gate_revision: gate_revision,
        accepted_encryption_profile: String::new(),
        accepted_snapshot_profile: String::new(),
        accepted_dr_profile: String::new(),
        legacy_incarnation: lid.to_vec(),
    }
}

fn apply_page(
    page: &mut PageAssembly,
    r: pb::ReadIdentityVolumePageResponse,
) -> Result<bool, String> {
    if flaminio_metaclient::volume_page_encoded_len(&r) > PAGE_BYTES {
        return Err("paged volume page exceeds the size of a page".into());
    }
    let header = r.header.ok_or("paged volume page has no header")?;
    if header.id != page.header.id && !page.header.id.is_empty() {
        return Err("paged volume page names another volume".into());
    }
    if page.chunks.is_empty() {
        if header.first_epoch != page.first_epoch || header.legacy_incarnation != page.lid {
            return Err("paged volume page predicates changed".into());
        }
        // The service sends the chunks as rows only. As for a row, checked before it is kept.
        if !header.chunks.is_empty() || header.fenced_refs.len() > MAX_FENCED_REFS {
            return Err("paged volume page has an invalid header".into());
        }
        page.header = header;
        page.header_revision = r.header_revision;
        page.gate_revision = r.replica_gate_revision;
    } else if header.first_epoch != page.first_epoch
        || header.legacy_incarnation != page.lid
        || r.header_revision != page.header_revision
        || r.replica_gate_revision != page.gate_revision
    {
        return Err("paged volume page predicates changed".into());
    }
    if r.header_revision == 0 || r.replica_gate_revision == 0 {
        return Err("paged volume page has no committed revisions".into());
    }
    if r.chunks.len() < PAGE_ROWS && !r.complete {
        return Err("paged volume page is neither full nor the last".into());
    }
    let h = &page.header;
    let shape = geometry::validate(h.size_bytes, h.chunk_bytes, h.replicas, h.min_isr)
        .map_err(|e| format!("unsupported volume geometry: {e}"))?;
    if r.chunks.len() > shape.chunks as usize - page.chunks.len() {
        return Err("paged volume has more rows than its geometry".into());
    }
    let (replicas, min_isr) = (h.replicas as usize, h.min_isr as usize);
    for row in r.chunks {
        if row.index as usize != page.chunks.len() {
            return Err("paged volume page is not contiguous".into());
        }
        let chunk = row.chunk.ok_or("paged volume page has an empty chunk")?;
        if !valid_page_row(&chunk, replicas, min_isr) {
            return Err("paged volume page has an invalid row".into());
        }
        page.chunks.push(chunk);
    }
    page.next_chunk = r.next_chunk;
    if r.complete {
        page.header.chunks = std::mem::take(&mut page.chunks);
        page.header.paged_legacy = true;
        Ok(true)
    } else if r.next_chunk as usize != page.chunks.len() {
        Err("paged volume next chunk does not follow the assembled rows".into())
    } else {
        Ok(false)
    }
}

/// The service records no more released copies of a chunk (`MaxReleasedRefs` in meta/domain).
const MAX_RELEASED_REFS: usize = 2;
/// Nor more fenced copies of a volume (`MaxFenceHolders`, there too).
const MAX_FENCED_REFS: usize = 16;

/// How often a target logs the same suspicion of a node, whatever the chunk.
const SUSPECT_LOG_EVERY: Duration = Duration::from_secs(60);

/// Bounds what a row of a page takes in memory, where an empty reference is far larger than in the
/// page. The lists that [`valid_chunk_membership`] does not count are no longer than the service
/// records them (`IdentityChunk.Validate` in meta/domain).
pub(crate) fn valid_page_row(c: &pb::ChunkMeta, replicas: usize, min_isr: usize) -> bool {
    c.released_refs.len() <= MAX_RELEASED_REFS
        && c.initial_pending_refs.len() <= replicas
        && c.isr_refs.len() <= replicas + 1
        && valid_chunk_membership(std::slice::from_ref(c), replicas, min_isr)
}

fn uuid_text(uuid: [u8; 16]) -> String {
    flaminio_format::Uuid(uuid).to_string()
}

fn new_operation() -> Option<Vec<u8>> {
    let mut op = [0u8; 16];
    ring::rand::SecureRandom::fill(&ring::rand::SystemRandom::new(), &mut op).ok()?;
    (op != [0; 16]).then_some(op.to_vec())
}

fn hold(v: &pb::Volume) -> Hold {
    if v.maintenance && !v.held {
        Hold::Maintenance
    } else if v.held || v.target.is_empty() {
        Hold::Unmarked
    } else {
        Hold::Unheld
    }
}

/// A record as the [`Maintainer`] reads it: its epoch, whether it names `node`, which is node 0
/// there, and which chunks have a move pending, of either kind.
fn maintenance_view(node: &str, v: &pb::Volume) -> VolumeMeta {
    let chunk = |c: &pb::ChunkMeta| ChunkMeta {
        replicas: Vec::new(),
        isr: BTreeSet::new(),
        isr_ver: c.isr_ver,
        moving: (c.moving_to_ref.is_some() || !c.moving_to.is_empty()).then_some((0, 0)),
    };
    VolumeMeta {
        epoch: v.epoch,
        target: Some(NodeId::from(v.target != node)),
        hold: hold(v),
        min_isr: v.min_isr as usize,
        blocks_per_chunk: 0,
        chunks: v.chunks.iter().map(chunk).collect(),
    }
}

type PeerStores = BTreeMap<String, ([u8; 16], u64, Option<SocketAddr>)>;

/// The store each node of a target last registered, and its generation.
fn observed<'a>(
    nodes: &'a [String],
    peers: &'a PeerStores,
) -> impl Fn(NodeId) -> Option<([u8; 16], u64)> + 'a {
    |n| {
        let (store, generation, _) = peers.get(nodes.get(n as usize)?)?;
        Some((*store, *generation))
    }
}

/// The role of node `n` in a chunk of a volume without store identities.
fn view_role(c: &ChunkMeta, n: NodeId) -> Option<Role> {
    if c.moving.is_some_and(|(_, to)| to == n) {
        Some(Role::MoveDest)
    } else if c.isr.contains(&n) {
        Some(Role::Member)
    } else {
        c.replicas.contains(&n).then_some(Role::Rejoin)
    }
}

/// The report of a heartbeat; none if a figure overflows. No cluster is both used and
/// quarantined: the store holds back only clusters it has freed.
fn capacity_report(stats: &Stats, layout: &Layout) -> Option<pb::CapacityReport> {
    let bytes = |clusters: u64| clusters.checked_mul(layout.cluster_size.into());
    Some(pb::CapacityReport {
        data_bytes: bytes(stats.data_clusters)?,
        used_bytes: bytes(stats.data_used)?,
        quarantined_bytes: bytes(stats.data_quarantined)?,
        slots: layout.chunk_slots,
        slots_used: stats.chunks as u64,
    })
}

fn change_pb(nodes: &[String], c: Change) -> pb::IsrChange {
    let refs = |refs: &[CoreRef]| refs.iter().map(|&r| ref_pb(nodes, r)).collect::<Vec<_>>();
    pb::IsrChange {
        chunk: c.chunk,
        expected_ver: c.expected_ver,
        change_replicas: c.replicas.is_some(),
        new_isr_refs: refs(&c.isr),
        new_replica_refs: refs(c.replicas.as_deref().unwrap_or_default()),
        expected_move_operation: c.operation.map(|op| op.to_vec()).unwrap_or_default(),
        ..Default::default()
    }
}

fn ref_pb(nodes: &[String], r: CoreRef) -> pb::ReplicaRef {
    pb::ReplicaRef {
        node: nodes[r.node as usize].clone(),
        device_uuid: uuid_text(r.store),
    }
}

fn valid_store_uuid(uuid: &str) -> bool {
    uuid.len() == 36
        && uuid.bytes().enumerate().all(|(i, b)| {
            if [8, 13, 18, 23].contains(&i) {
                b == b'-'
            } else {
                b.is_ascii_digit() || (b'a'..=b'f').contains(&b)
            }
        })
        && uuid.bytes().any(|b| b != b'0' && b != b'-')
}

pub(crate) fn identity_chunk(c: &pb::ChunkMeta) -> bool {
    c.identity_schema == 2 || !c.replica_refs.is_empty()
}

fn chunk_membership(c: &pb::ChunkMeta) -> Option<(Vec<String>, Vec<String>, String, String)> {
    if identity_chunk(c) {
        if !c.replicas.is_empty()
            || !c.isr.is_empty()
            || !c.moving_from.is_empty()
            || !c.moving_to.is_empty()
        {
            return None;
        }
        let names = |refs: &[pb::ReplicaRef], unique_nodes: bool| -> Option<Vec<String>> {
            let mut out = Vec::with_capacity(refs.len());
            let mut seen = BTreeSet::new();
            for r in refs {
                if !valid_node_name(&r.node) || !valid_store_uuid(&r.device_uuid) {
                    return None;
                }
                if !seen.insert((r.node.clone(), r.device_uuid.clone())) {
                    return None;
                }
                if unique_nodes && out.contains(&r.node) {
                    return None;
                }
                if !out.contains(&r.node) {
                    out.push(r.node.clone());
                }
            }
            Some(out)
        };
        // Same-node replacement may temporarily keep old and new UUIDs in replica_refs.
        let replicas = names(&c.replica_refs, false)?;
        let isr = names(&c.isr_refs, true)?;
        let (from, to) = match (&c.moving_from_ref, &c.moving_to_ref) {
            (None, None) => (String::new(), String::new()),
            (Some(a), Some(b))
                if valid_node_name(&a.node)
                    && valid_store_uuid(&a.device_uuid)
                    && valid_node_name(&b.node)
                    && valid_store_uuid(&b.device_uuid) =>
            {
                (a.node.clone(), b.node.clone())
            }
            _ => return None,
        };
        Some((replicas, isr, from, to))
    } else {
        Some((
            c.replicas.clone(),
            c.isr.clone(),
            c.moving_from.clone(),
            c.moving_to.clone(),
        ))
    }
}

fn valid_chunk_membership(chunks: &[pb::ChunkMeta], replica_count: usize, min_isr: usize) -> bool {
    chunks.len() <= geometry::MAX_CHUNKS as usize
        && chunks.iter().all(|c| {
            let Some((replicas, isr, moving_from, moving_to)) = chunk_membership(c) else {
                return false;
            };
            let moving = !moving_from.is_empty() || !moving_to.is_empty();
            let replacement = c.move_kind == pb::MoveKind::Replacement as i32;
            let unique = |names: &[String]| {
                names
                    .iter()
                    .enumerate()
                    .all(|(i, name)| valid_node_name(name) && !names[..i].contains(name))
            };
            replicas.len() >= replica_count
                && replicas.len() <= replica_count + usize::from(moving)
                && unique(&replicas)
                && isr.len() >= min_isr
                && isr.len() <= replicas.len()
                && unique(&isr)
                && isr.iter().all(|n| replicas.contains(n))
                && (!moving
                    || (valid_node_name(&moving_from)
                        && valid_node_name(&moving_to)
                        && (replacement || moving_from != moving_to)
                        && replicas.contains(&moving_from)
                        && (replacement
                            || replicas.contains(&moving_to)
                                == (replicas.len() == replica_count + 1))))
        })
}

/// Metadata chunk rows carry no index: their exact position is the volume's chunk index.
fn validate_volume(volume: &str, v: &pb::Volume) -> Result<Geometry, String> {
    let shape = geometry::validate(v.size_bytes, v.chunk_bytes, v.replicas, v.min_isr)
        .map_err(|e| format!("unsupported volume geometry: {e}"))?;
    if v.id != volume || !valid_node_name(&v.id) || !valid_node_name(&v.target) {
        return Err("invalid volume or target identity in metadata".into());
    }
    if v.identity_schema != 0 && v.identity_schema != 2 {
        return Err("unsupported identity schema".into());
    }
    if v.identity_schema == 2 && v.first_epoch == 0 && v.legacy_incarnation.len() != 16 {
        return Err("FirstEpoch 0 requires the enrolled legacy incarnation".into());
    }
    if v.chunks.len() != shape.chunks as usize {
        return Err("volume chunk-record count does not match its geometry".into());
    }
    if !valid_chunk_membership(&v.chunks, v.replicas as usize, v.min_isr as usize) {
        return Err("invalid replica, ISR or move membership in metadata".into());
    }
    // Exact positional rows form unique in-range chunk IDs. Every node's placed/moving
    // union is a subset of those rows and therefore also fits the scalar Hello limit.
    Ok(shape)
}

/// Saved request order is the reply order; ChangeIsr's ChunkMeta rows have no wire index.
fn valid_isr_indices(chunks: &[u32], count: usize) -> bool {
    !chunks.is_empty()
        && chunks.len() <= MAX_CHANGES_PER_REQUEST
        && chunks.iter().all(|&c| (c as usize) < count)
        && chunks.iter().copied().collect::<BTreeSet<_>>().len() == chunks.len()
}

struct Attaching {
    /// Which attach of the volume this is: answers to an earlier one, dropped since, carry
    /// another (docs/issues/6).
    attempt: u64,
    generation: u64,
    kind: Kind,
    proof: VerifiedHandoff,
    authority: AttachmentAuthority,
    volume: Option<pb::Volume>,
    nodes: Option<Vec<pb::Node>>,
    page: Option<PageAssembly>,
}

struct PageAssembly {
    header: pb::Volume,
    chunks: Vec<pb::ChunkMeta>,
    header_revision: i64,
    gate_revision: i64,
    next_chunk: u32,
    first_epoch: u64,
    lid: Vec<u8>,
}

/// How long after a failed registration it is sent again.
const REGISTER_RETRY: Duration = Duration::from_secs(3);

/// Where the node's registration with the metadata service stands.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Registration {
    InFlight,
    Done,
    /// It failed, or the service lost it: sent again at the next heartbeat.
    Needed,
}

enum MetaWait {
    /// The node's registration.
    Register,
    /// A node heartbeat, sent under the registration numbered `registered`.
    Heartbeat {
        registered: u64,
    },
    Attach {
        volume: String,
        part: u8,
        attempt: u64,
    },
    Isr {
        volume: String,
        generation: u64,
        sm_req: u64,
        chunks: Vec<u32>,
    },
    /// The target's read of its volume.
    Refresh {
        volume: String,
        generation: u64,
        sm_req: u64,
    },
    /// Addresses of nodes the target learned of after it started (a move's destination).
    Nodes {
        volume: String,
        generation: u64,
    },
    /// Own store lifetime after registration.
    OwnLifetime,
    OpenGrant {
        id: BootstrapId,
    },
    GrantPage {
        id: BootstrapId,
    },
    FinishGrant {
        id: BootstrapId,
    },
    CancelGrant {
        #[allow(dead_code)]
        id: BootstrapId,
    },
    CompleteInitial {
        id: BootstrapId,
        action: u64,
    },
    AttachPage {
        volume: String,
        attempt: u64,
    },
    RefreshPage {
        volume: String,
        generation: u64,
        sm_req: u64,
    },
    ListTombstones,
    ConfirmDeletion,
    ListReleases {
        sessions: u64,
    },
    ConfirmRelease,
    Replace {
        volume: String,
        generation: u64,
        chunk: u32,
        /// Whose copy it replaces.
        node: NodeId,
    },
    ReplaceDrop {
        volume: String,
        generation: u64,
        chunks: Vec<u32>,
    },
    ListMaintenance,
    /// The [`Maintainer`]'s read of a volume, for its attempt, and what its pages gave so far.
    MaintenanceView {
        volume: String,
        attempt: u64,
        page: Option<Box<PageAssembly>>,
    },
    StartMaintenance {
        volume: String,
        attempt: u64,
    },
    EndMaintenance {
        volume: String,
        attempt: u64,
    },
    /// The read in flight of [`Lookups`].
    Lookup,
}

/// The node's sweeps: of the deleted volumes, and of the copies released on its store.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Sweep {
    Tombstones,
    Releases,
}

enum HelloSink {
    Remote {
        conn: ConnId,
        replies: channel::Sender<Reply>,
    },
    Local {
        volume: String,
        session: u64,
        #[allow(dead_code)]
        req: u64,
    },
}

struct LiveConn {
    session: SessionRef,
    replies: channel::Sender<Reply>,
    peer: String,
    volume: String,
    assignment_bytes: usize,
}

struct PendingHello {
    sink: HelloSink,
    volume: String,
    peer: String,
    grant: [u8; 32],
    cursor: u32,
    grant_bytes: usize,
    local_pending: bool,
}

/// Where a reply from the local replica goes.
enum LocalFrom {
    Target {
        volume: String,
        generation: u64,
        session: u64,
    },
    Conn(ConnId),
}

/// The log line of a member's resync summary (docs/issues/44, S4). `scripts/checks/dirty-resync.sh`
/// reads it.
pub fn resync_summary_line(volume: &str, member: &str, s: &ResyncSummary) -> String {
    format!(
        "flaminio-node: resync_summary volume={volume} member={member} epoch={} \
         planned_blocks={} compared_blocks={} copied_blocks={} discarded_blocks={} \
         joined_chunks={} dirty_chunks={} aborted_rounds={} elapsed_us={}",
        s.epoch,
        s.planned,
        s.compared,
        s.copied,
        s.discarded,
        s.joined_chunks,
        s.dirty_chunks,
        s.aborted_rounds,
        s.elapsed_us
    )
}

/// The log line of a change of judgement (docs/issues/47, S12), a median without a sample as `-`.
/// `scripts/checks/gray-failure.sh` reads it.
pub fn latency_line(volume: &str, node: &str, epoch: u64, j: &LatencyJudgement) -> String {
    let judged = match (j.slow, j.lapsed) {
        (true, _) => format!("slow for at least {} windows", j.hold_windows),
        (false, false) => "not slow".into(),
        (false, true) => "not slow (unjudged_lapse)".into(),
    };
    let us = |t: Option<u64>| t.map_or("-".into(), |t| t.to_string());
    format!(
        "flaminio-node: {volume}: latency of {node} at epoch {epoch}: {judged}: samples {}, \
         behind {}, late {} us, median (estimate) {} us, others {} us",
        j.samples,
        j.behind,
        j.late_us,
        us(j.median_us_estimate),
        us(j.peer_median_us_estimate)
    )
}

pub struct Engine<D: BlockDevice> {
    cfg: EngineConfig,
    service: ReplicaService<D>,
    net: Net,
    meta: Box<dyn MetaPort>,
    clock: Arc<ClockDomain>,
    observers: HashMap<std::thread::ThreadId, ClockObserver>,
    nonce: [u8; 32],
    run_marks: BTreeMap<String, u64>,
    quarantined: bool,
    conns: BTreeMap<ConnId, LiveConn>,
    pending_hello: BTreeMap<BootstrapId, PendingHello>,
    next_bootstrap: u64,
    peer_stores: BTreeMap<String, ([u8; 16], u64, Option<SocketAddr>)>,
    targets: BTreeMap<String, TargetRt>,
    /// The volumes with held requests ([`TargetRt::qos`]). One whose target ended goes at the
    /// next [`Self::release_held`].
    held: BTreeSet<String>,
    /// When the first of them is covered: in the clock's microseconds, which are exact, and for
    /// the driver.
    qos_due: Option<(u64, Instant)>,
    /// That instant became earlier: the driver arms a timer for it.
    qos_timer: Option<Instant>,
    attaching: BTreeMap<String, Attaching>,
    /// Validated targets whose first output is held until the driver's durable mark.
    prepared: BTreeMap<String, TargetRt>,
    /// Marked targets whose `Attached` waits for the local identity Hello to become Ready.
    pending_attached: BTreeMap<String, (u64, u64, u64)>,
    /// Retained after a failed delete; only finishing deletion clears this admission bar.
    pending_delete: BTreeSet<String>,
    deleting: Option<Deleting>,
    next_attempt: u64,
    keys: BTreeMap<Key, (String, NodeId, u64)>,
    next_key: Key,
    next_meta: u64,
    meta_waits: BTreeMap<u64, MetaWait>,
    next_sub: u64,
    local: Vec<(LocalFrom, SessionRef, Frame)>,
    /// For each of the local replica's commits in flight, oldest first (several with pipelined
    /// commits): who sent the requests it holds back, in order, how many are writes, and their
    /// payload bytes.
    committing: std::collections::VecDeque<LocalGroup>,
    /// The same for the group staged behind them. With pipelined commits it launches after a
    /// gather wait (see [`Self::maybe_launch_staged`]); otherwise its commit starts when the
    /// oldest in flight lands.
    staged: Option<LocalGroup>,
    /// After a commit completes (or a staged group is waiting to launch), the next waits until
    /// this many writes are queued or staged, or until the instant (see `finish_commit`).
    gather: Option<Gather>,
    /// How long the next commit may wait for writes to gather.
    gather_window: Duration,
    /// A wait for writes to gather began: the driver arms a timer for its end.
    gather_timer: Option<Instant>,
    /// Floor on write-data bytes before the next commit starts (0: count/time only). Raised into
    /// the count target as `ceil(bytes / avg_write)`, so 1 MiB traffic packs toward 8 MiB while
    /// 4K still ends the wait on the time window.
    commit_target_bytes: u64,
    /// Large writes the frontend is copying in (zero copy) and has not handed over yet
    /// (docs/issues/10, S4).
    arrivals: BTreeMap<u64, Arc<AtomicUsize>>,
    /// The scrub passes. None: the node has no reader for them.
    scrub: Option<Scrub>,
    /// Where the resync summaries of every volume and the scrub's lines go ([`Self::set_log`]).
    log: Box<dyn FnMut(&str) + Send>,
    /// The read-only frontends of each live attachment generation, by readonly device key, each
    /// with its own stop. Detaching the generation stops them all (issue #79, readonly block).
    readonly: BTreeMap<u64, BTreeMap<String, mpsc::Sender<()>>>,
    /// The local store's data cluster size, for telling large writes.
    cluster_size: u64,
    /// Inside `settle_local`: every wait for writes is over.
    settling: bool,
    /// Landings, launches and requests started: how `settle_local` sees that it progresses.
    progress: u64,
    /// Local commits since the last report.
    commit_stats: CommitStats,
    /// Whether the local replica's commits may stay in flight between turns. Off, each commit is
    /// waited for: for a thread that cannot learn when one completes.
    async_commits: bool,
    out: Vec<Output>,
    local_reads: BTreeMap<u64, PendingLocal>,
    next_token: u64,
    draining: bool,
    pending_drain: std::collections::BTreeSet<String>,
    next_heartbeat: Instant,
    next_tombstone: Instant,
    tombstone_cursor: Vec<u8>,
    /// The confirmation to send of a tombstone's deletion.
    tombstone_confirm: Option<pb::ConfirmDeletionRequest>,
    next_release: Instant,
    release_cursor: String,
    /// A call of one of the two sweeps is unanswered.
    sweep_busy: bool,
    last_sweep: Sweep,
    /// Deletions of released copies to confirm, one call at a time.
    release_confirms: std::collections::VecDeque<pb::ConfirmReleaseRequest>,
    /// Requests for chunks not held here, while their records are read.
    lookups: Lookups<LocalFrom>,
    maintainer: Maintainer<String>,
    /// Maintenance generations, each until its `Detached` is taken: a clock or store fault drops
    /// none of their outputs.
    maintaining: BTreeSet<u64>,
    next_maintenance: Instant,
    maintenance_busy: bool,
    /// The metadata service is older than maintenance, which was logged.
    maintenance_unknown: bool,
    /// Whether the metadata service has this node's registration.
    registration: Registration,
    /// Successful registrations so far: a heartbeat's NotFound counts only if no registration
    /// succeeded after the heartbeat was sent.
    registrations: u64,
    /// When a failed registration is sent again, heartbeats or not.
    next_register: Instant,
    deaf_until: Option<Instant>,
}

struct Deleting {
    volume: String,
    work: crate::replica::Deletion,
    reply: DeleteReply,
    confirm: Option<pb::Tombstone>,
}

const TOMBSTONE_SWEEP: Duration = Duration::from_secs(5);
/// A sweep reads every chunk record, in pages: rarer than the tombstones', which are indexed.
const RELEASE_SWEEP: Duration = Duration::from_secs(30);
/// How often the volumes that this node maintains are listed.
const MAINTENANCE_SCAN: Duration = Duration::from_secs(5);

// 16,384 chunks (4 TiB at 256 MiB/chunk) take 64 deletion commits at the default
// journal budget. Each turn releases the engine between commits; disk timing is qualified
// by S7's lab measurement, not inferred from this count.
const DELETE_CHUNKS_PER_TURN: usize = 256;

impl<D: BlockDevice> Engine<D> {
    /// Refuses a configuration that no target could run with.
    pub fn new(
        cfg: EngineConfig,
        service: ReplicaService<D>,
        net: Net,
        meta: Box<dyn MetaPort>,
        clock: Arc<ClockDomain>,
        nonce: [u8; 32],
    ) -> Result<Self, &'static str> {
        if let Some(latency) = &cfg.latency {
            latency.validate()?;
        }
        let now = Instant::now();
        if !Arc::ptr_eq(&clock, net.clock_domain()) {
            clock.quarantine(crate::clock::ClockFault::Profile);
            net.clock_domain()
                .quarantine(crate::clock::ClockFault::Profile);
        }
        let maintainer = Maintainer::new(0, cfg.max_maintenance);
        let mut e = Self {
            cfg,
            service,
            net,
            meta,
            clock,
            observers: HashMap::new(),
            nonce,
            run_marks: BTreeMap::new(),
            quarantined: false,
            conns: BTreeMap::new(),
            pending_hello: BTreeMap::new(),
            next_bootstrap: 1,
            peer_stores: BTreeMap::new(),
            targets: BTreeMap::new(),
            held: BTreeSet::new(),
            qos_due: None,
            qos_timer: None,
            attaching: BTreeMap::new(),
            prepared: BTreeMap::new(),
            pending_attached: BTreeMap::new(),
            pending_delete: BTreeSet::new(),
            deleting: None,
            next_attempt: 1,
            keys: BTreeMap::new(),
            next_key: 1,
            next_meta: 1,
            meta_waits: BTreeMap::new(),
            next_sub: 1,
            local: Vec::new(),
            committing: std::collections::VecDeque::new(),
            staged: None,
            gather: None,
            gather_window: DEFAULT_GATHER,
            gather_timer: None,
            // Through the setter, below, so that the replica service and the store hold too.
            commit_target_bytes: 0,
            arrivals: BTreeMap::new(),
            scrub: None,
            log: Box::new(|line| eprintln!("{line}")),
            readonly: BTreeMap::new(),
            cluster_size: 0,
            settling: false,
            progress: 0,
            commit_stats: CommitStats::default(),
            async_commits: false,
            out: Vec::new(),
            local_reads: BTreeMap::new(),
            next_token: 1,
            draining: false,
            pending_drain: std::collections::BTreeSet::new(),
            next_heartbeat: now,
            next_tombstone: now,
            tombstone_cursor: Vec::new(),
            tombstone_confirm: None,
            next_release: now,
            release_cursor: String::new(),
            sweep_busy: false,
            last_sweep: Sweep::Releases,
            release_confirms: std::collections::VecDeque::new(),
            lookups: Lookups::default(),
            maintainer,
            maintaining: BTreeSet::new(),
            next_maintenance: now,
            maintenance_busy: false,
            maintenance_unknown: false,
            deaf_until: None,
            registration: Registration::Needed,
            registrations: 0,
            next_register: now,
        };
        e.cluster_size = e.service.cluster_size();
        e.set_commit_target_bytes(DEFAULT_COMMIT_TARGET_BYTES);
        e.register();
        Ok(e)
    }

    /// Registers the node's address with the metadata service. A registration that fails is
    /// sent again `REGISTER_RETRY` later (docs/issues/7).
    fn register(&mut self) {
        let reg = pb::RegisterNodeRequest {
            node: Some(pb::Node {
                id: self.cfg.node.clone(),
                address: self.cfg.address.clone(),
                store_uuid: self.service.store_uuid(),
                ..Default::default()
            }),
        };
        self.registration = Registration::InFlight;
        self.meta_call(Call::RegisterNode(reg), MetaWait::Register);
    }

    pub fn service(&self) -> &ReplicaService<D> {
        &self.service
    }

    pub fn into_service(mut self) -> ReplicaService<D> {
        self.settle_local(Instant::now());
        self.service
    }

    pub fn clock_domain(&self) -> &Arc<ClockDomain> {
        &self.clock
    }

    /// Load the driver's durable, per-volume marks before any attach is admitted. A malformed
    /// mark is represented by `u64::MAX`, which refuses that volume without affecting others.
    pub fn load_run_marks(&mut self, marks: BTreeMap<String, u64>) -> Result<(), String> {
        if !self.targets.is_empty() || !self.attaching.is_empty() || !self.prepared.is_empty() {
            return Err("run marks must be loaded before attaching".into());
        }
        for (volume, epoch) in marks {
            let mark = self.run_marks.entry(volume).or_default();
            *mark = (*mark).max(epoch);
        }
        Ok(())
    }

    /// The attachment that currently owns the volume, including a target held for its mark.
    pub fn attachment_generation(&self, volume: &str) -> Option<u64> {
        self.targets
            .get(volume)
            .or_else(|| self.prepared.get(volume))
            .map(|rt| rt.generation)
            .or_else(|| self.attaching.get(volume).map(|a| a.generation))
    }

    pub fn attach_challenge(&mut self) -> Result<[u8; 32], String> {
        let sample = self
            .sample()
            .ok_or("clock quarantined; operator restart required")?;
        self.clock.admit(sample).map_err(|e| e.to_string())?;
        Ok(self.nonce)
    }

    /// Validate a frontend's already-started lifetime immediately before publishing its
    /// device. This cannot start a target or revive a quarantined/deposed lifetime.
    pub fn attachment_permit(
        &mut self,
        volume: &str,
        proof: &VerifiedHandoff,
    ) -> Option<SuccessPermit> {
        self.attachment_permit_with_authority(volume, proof, &AttachmentAuthority::Normal)
    }

    pub fn attachment_permit_with_authority(
        &mut self,
        volume: &str,
        proof: &VerifiedHandoff,
        authority: &AttachmentAuthority,
    ) -> Option<SuccessPermit> {
        let sample = self.sample()?;
        self.fail_store_targets();
        let rt = self.targets.get(volume)?;
        if rt.kind != Kind::Client
            || rt.sm.is_deposed()
            || !rt.authority.same_operation(authority)
            || !authority.matches_proof(proof)
            || !proof.is_current(&self.nonce, authority.purpose())
            || !proof.matches_target(volume, &self.cfg.node, rt.view.epoch)
            || proof.claims().first_epoch != rt.first_epoch
            || proof.claims().legacy_incarnation != rt.legacy_incarnation
            // An operation retry authorizes only this live lifetime, never a new session.
            || (authority.operation().is_none() && rt.token != proof.capability())
        {
            return None;
        }
        self.clock.success_permit(sample).ok()
    }

    fn sample(&mut self) -> Option<ClockSample> {
        let observer = self
            .observers
            .entry(std::thread::current().id())
            .or_insert_with(|| self.clock.observer());
        match observer.sample() {
            Ok(sample) => Some(sample),
            Err(_) => {
                self.invalidate_clock();
                None
            }
        }
    }

    fn admit(&mut self) -> bool {
        let Some(sample) = self.sample() else {
            return false;
        };
        if self.clock.admit(sample).is_err() {
            self.invalidate_clock();
            return false;
        }
        true
    }

    fn invalidate_clock(&mut self) {
        if self.quarantined {
            return;
        }
        self.quarantined = true;
        eprintln!(
            "flaminio-node: clock quarantined: {}; operator restart required",
            self.clock.status().reason.map_or("profile", |r| r.as_str())
        );
        self.net.send(NetCommand::Quarantine);
        self.service.invalidate_clock();
        if let Some(deleting) = self.deleting.take() {
            deleting
                .reply
                .send(Err("clock quarantined; operator restart required".into()));
        }
        self.conns.clear();
        self.keys.clear();
        self.local.clear();
        self.local_reads.clear();
        self.meta_waits.clear();
        self.lookups = Lookups::default();
        self.sweep_busy = false;
        self.tombstone_confirm = None;
        self.release_confirms.clear();
        self.held.clear();
        self.qos_due = None;
        self.qos_timer = None;
        // Keep device work and its buffers alive. Poll/settle only work already submitted;
        // no queued network or client request is admitted after the gate closes.
        let permitted: BTreeSet<u64> = self
            .out
            .iter()
            .filter_map(|o| match o {
                Output::Done {
                    op,
                    permit: Some(_),
                    ..
                } => Some(*op),
                _ => None,
            })
            .collect();
        let unpublished: Vec<(String, u64)> = self
            .out
            .iter()
            .filter_map(|o| match o {
                Output::Attached {
                    volume, generation, ..
                } if !self.maintaining.contains(generation) => Some((volume.clone(), *generation)),
                _ => None,
            })
            .collect();
        for (volume, generation) in unpublished {
            self.out.push(Output::AttachFailed {
                volume,
                generation,
                why: "clock quarantined; operator restart required".into(),
            });
        }
        self.out.retain(|o| {
            matches!(
                o,
                Output::AttachFailed { .. }
                    | Output::Done { result: Err(_), .. }
                    | Output::Done {
                        permit: Some(_),
                        ..
                    }
            ) || matches!(o, Output::Piece { op, .. } if permitted.contains(op))
                || matches!(o, Output::Maintain { .. })
                || matches!(o, Output::Attached { generation, .. }
                    | Output::MarkEpoch { generation, .. }
                    | Output::Detached { generation, .. } if self.maintaining.contains(generation))
        });
        for (volume, attach) in std::mem::take(&mut self.attaching) {
            let (generation, epoch) = (attach.generation, attach.proof.claims().epoch);
            let why = "clock quarantined; operator restart required";
            self.refuse(volume, generation, attach.kind, epoch, why);
        }
        for (volume, rt) in std::mem::take(&mut self.prepared) {
            let why = "clock quarantined; operator restart required";
            self.refuse(volume, rt.generation, rt.kind, rt.view.epoch, why);
        }
        for (volume, (generation, _, _)) in std::mem::take(&mut self.pending_attached) {
            self.out.push(Output::AttachFailed {
                volume,
                generation,
                why: "clock quarantined; operator restart required".into(),
            });
        }
        for (volume, mut rt) in std::mem::take(&mut self.targets) {
            rt.sm.invalidate_clock();
            if rt.kind == Kind::Maintenance {
                let why = "clock quarantined; operator restart required";
                let (generation, epoch) = (rt.generation, rt.view.epoch);
                self.maintenance_ended(volume, generation, epoch, End::Detached, why);
                continue;
            }
            for op in rt.unanswered() {
                self.out.push(Output::Done {
                    generation: rt.generation,
                    op,
                    result: Err(IoError::ClockQuarantined),
                    permit: None,
                });
            }
        }
    }

    fn finish_quarantined_io(&mut self, _now: Instant) {
        loop {
            if self.staged.is_some() && self.service.holding() && self.service.launch() {
                self.take_staged(true);
            }
            if self.committing.is_empty() {
                break;
            }
            if self.service.poll(false).is_none() {
                break;
            }
            self.committing.pop_front();
            if !self.service.holding()
                && let Some(st) = self.staged.take()
            {
                self.committing.push_back(st);
            }
        }
        self.gather = None;
        self.gather_timer = None;
    }

    fn reject_quarantined(&mut self, input: Input) -> bool {
        match input {
            Input::Stop => {
                self.settle_local(Instant::now());
                self.shutdown_scrub();
                return false;
            }
            Input::Detach { volume, generation } => self.detach(&volume, generation),
            Input::Io { op, generation, .. } => self.out.push(Output::Done {
                generation,
                op,
                result: Err(IoError::ClockQuarantined),
                permit: None,
            }),
            Input::Attach {
                volume,
                generation,
                proof,
                kind,
            } => {
                let why = "clock quarantined; operator restart required";
                self.refuse(volume, generation, kind, proof.claims().epoch, why);
            }
            Input::MaintainFailed { volume, epoch } => self.maintain_failed(volume, epoch),
            Input::AttachOperation {
                volume, generation, ..
            } => self.out.push(Output::AttachFailed {
                volume,
                generation,
                why: "clock quarantined; operator restart required".into(),
            }),
            Input::DeleteReplicas { reply, .. } => {
                reply.send(Err("clock quarantined; operator restart required".into()));
            }
            Input::InspectLocal { reply, .. } => {
                let _ = reply.send(None);
            }
            Input::ListCopies { volume, reply } => {
                let _ = reply.send(self.service.copies(volume.as_deref()));
            }
            #[cfg(feature = "lab-tools")]
            Input::Fixture { ask, reply } => {
                let store = self.service.store_mut();
                let _ = reply.send(crate::fixture::answer(store, ask, false));
            }
            _ => {}
        }
        true
    }

    fn meta_call(&mut self, call: Call, wait: MetaWait) {
        if !self.admit() {
            return;
        }
        let id = self.next_meta;
        self.next_meta += 1;
        self.meta_waits.insert(id, wait);
        self.meta.call(id, call);
    }

    /// Takes the outputs produced so far.
    pub fn take_output(&mut self) -> Vec<Output> {
        let _ = self.sample();
        self.fail_store_targets();
        if !self.maintaining.is_empty() {
            for o in &self.out {
                if let Output::Detached { generation, .. } = o {
                    self.maintaining.remove(generation);
                }
            }
        }
        std::mem::take(&mut self.out)
    }

    /// The next time the engine has work, if no input arrives before: [`Engine::turn`] at
    /// [`Engine::next_turn`], [`Engine::scrub_step`] at [`Engine::scrub_due`], and
    /// [`Engine::flush`] at [`Engine::qos_due`].
    pub fn next_wakeup(&self) -> Instant {
        let others = self.scrub_due().into_iter().chain(self.qos_due());
        others.fold(self.next_turn(), Instant::min)
    }

    /// The next time [`Engine::turn`] has work. A wake for the scrub alone needs no turn, which
    /// looks at every request in flight.
    pub fn next_turn(&self) -> Instant {
        let mut t = self.next_heartbeat;
        if self.registration == Registration::Needed {
            t = t.min(self.next_register);
        }
        // Relative timers only wake the driver; every awakened transition resamples BOOTTIME.
        if !self.targets.is_empty() || self.deleting.is_some() {
            t = t.min(Instant::now() + Duration::from_millis(10));
        }
        if self.lookups.ready() {
            t = Instant::now();
        }
        // A call that is not answered yet wakes the engine with its answer.
        if !self.quarantined && !self.sweep_busy && self.service.store_generation() != 0 {
            if self.tombstone_confirm.is_some() || !self.release_confirms.is_empty() {
                t = Instant::now();
            } else if self.deleting.is_none() {
                t = t.min(self.next_tombstone).min(self.next_release);
            }
        }
        if let Some(gather) = self.gather {
            let now = Instant::now();
            let due = if now >= gather.until && gather.wait == Wait::Large && self.arrivals() > 0 {
                gather.until + ARRIVALS_LIMIT
            } else {
                gather.until
            };
            t = t.min(due);
        }
        t
    }

    fn begin_attach(
        &mut self,
        volume: String,
        proof: VerifiedHandoff,
        generation: u64,
        kind: Kind,
        authority: AttachmentAuthority,
    ) {
        let epoch = proof.claims().epoch;
        if kind == Kind::Maintenance {
            self.maintaining.insert(generation);
        }
        if self.service.store().is_poisoned() {
            self.refuse(
                volume,
                generation,
                kind,
                epoch,
                &IoError::StoreFailed.to_string(),
            );
            return;
        }
        if self.pending_delete.contains(&volume) {
            self.refuse(
                volume,
                generation,
                kind,
                epoch,
                "volume is pending deletion",
            );
            return;
        }
        if generation == 0
            || !proof.is_current(&self.nonce, authority.purpose())
            || !authority.matches_proof(&proof)
            || !proof.matches_target(&volume, &self.cfg.node, proof.claims().epoch)
        {
            self.refuse(
                volume,
                generation,
                kind,
                epoch,
                "a current-process agent/admin Attach handoff is required",
            );
            return;
        }
        if self.targets.contains_key(&volume) {
            self.refuse(volume, generation, kind, epoch, "already attached");
            return;
        }
        // Each attach gets an answer: a second one would silently replace the first.
        if self.attaching.contains_key(&volume) || self.prepared.contains_key(&volume) {
            self.refuse(volume, generation, kind, epoch, "already attaching");
            return;
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            proof.claims().epoch,
            self.run_marks.get(&volume).copied().unwrap_or(0),
            self.service.volume_fence(&volume),
        ) {
            self.refuse(
                volume,
                generation,
                kind,
                epoch,
                "epoch: at or below the volume's run mark or local fence",
            );
            return;
        }
        let attempt = self.next_attempt;
        self.next_attempt += 1;
        self.attaching.insert(
            volume.clone(),
            Attaching {
                attempt,
                generation,
                kind,
                proof,
                authority,
                volume: None,
                nodes: None,
                page: None,
            },
        );
        self.meta_call(
            Call::GetVolume(get_volume(&volume)),
            MetaWait::Attach {
                volume: volume.clone(),
                part: 0,
                attempt,
            },
        );
        self.meta_call(
            Call::ListNodes(pb::ListNodesRequest {}),
            MetaWait::Attach {
                volume,
                part: 1,
                attempt,
            },
        );
    }

    /// Handles one input. Returns false on [`Input::Stop`].
    pub fn handle(&mut self, input: Input) -> bool {
        let now = Instant::now();
        if !input.is_scrub() && !self.admit() {
            return self.reject_quarantined(input);
        }
        self.fail_store_targets();
        match input {
            Input::Net(e) => self.on_net(now, e),
            Input::Meta { id, answer } => self.on_meta(now, id, answer),
            Input::Attach {
                volume,
                proof,
                generation,
                kind,
            } => self.begin_attach(volume, proof, generation, kind, AttachmentAuthority::Normal),
            Input::AttachOperation {
                volume,
                proof,
                generation,
                authority,
            } => {
                if authority.operation().is_none() {
                    self.out.push(Output::AttachFailed {
                        volume,
                        generation,
                        why: "operation-bound attachment requires an operation".into(),
                    });
                } else {
                    self.begin_attach(volume, proof, generation, Kind::Client, authority);
                }
            }
            Input::Marked { volume, generation } => {
                if self
                    .prepared
                    .get(&volume)
                    .is_some_and(|rt| rt.generation == generation)
                {
                    let rt = self.prepared.remove(&volume).expect("prepared");
                    let epoch = rt.view.epoch;
                    self.run_marks.insert(volume.clone(), epoch);
                    let size = rt.size;
                    let kind = rt.kind;
                    self.targets.insert(volume.clone(), rt);
                    if kind == Kind::Maintenance {
                        // It serves no client, so it waits for no session: it runs from here.
                        self.out.push(Output::Attached {
                            volume: volume.clone(),
                            generation,
                            epoch,
                            size,
                        });
                        self.drain(now, &volume);
                        self.fail_store_targets();
                        return true;
                    }
                    self.drain(now, &volume);
                    let local_hello = self.pending_hello.values().any(|pending| {
                        pending.volume == volume && matches!(pending.sink, HelloSink::Local { .. })
                    }) || self.targets.get(&volume).is_some_and(|rt| {
                        matches!(
                            rt.sessions.get(&rt.local),
                            Some(Sess::Local { sref: Some(_), .. })
                        )
                    });
                    if local_hello {
                        // Client I/O waits until the local identity Hello earns membership.
                        self.pending_attached
                            .insert(volume.clone(), (generation, epoch, size));
                    } else {
                        self.out.push(Output::Attached {
                            volume: volume.clone(),
                            generation,
                            epoch,
                            size,
                        });
                    }
                }
            }
            Input::Io {
                volume,
                generation,
                op,
                io,
            } => self.submit(now, &volume, generation, op, io),
            Input::InspectLocal {
                volume,
                offset,
                len,
                reply,
            } => {
                self.settle_local(now);
                let _ = reply.send(self.inspect(&volume, offset, len));
            }
            Input::ListCopies { volume, reply } => {
                let _ = reply.send(self.service.copies(volume.as_deref()));
            }
            Input::ScrubDone { id, result } => {
                if let Some(scrub) = &mut self.scrub {
                    scrub.done(self.service.store_mut(), now, id, &result, &mut *self.log);
                }
                self.scrub_step(now);
            }
            Input::ScrubStart { reply } => {
                let _ = reply.send(match &mut self.scrub {
                    Some(scrub) => scrub.start(self.service.store(), now, &mut *self.log),
                    None => ScrubAnswer::Unavailable,
                });
            }
            Input::ScrubStop { reply } => {
                let _ = reply.send(match &mut self.scrub {
                    Some(scrub) => scrub.stop(now, &mut *self.log),
                    None => ScrubAnswer::Unavailable,
                });
            }
            Input::ScrubStatus { reply } => {
                let _ = reply.send(ScrubStatus {
                    disk: flaminio_format::Uuid(self.service.store_id()),
                    scrub: self.scrub.as_ref().map(Scrub::report),
                });
            }
            #[cfg(feature = "lab-tools")]
            Input::Fixture { ask, reply } => {
                let store = self.service.store_mut();
                let _ = reply.send(crate::fixture::answer(store, ask, true));
            }
            Input::Deafen { until } => self.deaf_until = Some(until),
            Input::Detach { volume, generation } => self.detach(&volume, generation),
            Input::DetachMaintenance {
                volume,
                generation,
                why,
            } => self.end_maintenance(&volume, generation, End::Detached, why),
            Input::MaintainFailed { volume, epoch } => self.maintain_failed(volume, epoch),
            Input::DeleteReplicas { volume, reply } => {
                if self.targets.contains_key(&volume)
                    || self.attaching.contains_key(&volume)
                    || self.prepared.contains_key(&volume)
                {
                    reply.send(Err(format!("{volume} is attached here")));
                } else if self.deleting.is_some() {
                    reply.send(Err("a delete is under way".into()));
                } else {
                    self.pending_delete.insert(volume.clone());
                    self.settle_local(now);
                    if self.admit() {
                        match self.service.begin_delete(&volume) {
                            Ok(work) => {
                                self.deleting = Some(Deleting {
                                    volume,
                                    work,
                                    reply,
                                    confirm: None,
                                })
                            }
                            Err(why) => reply.send(Err(why)),
                        }
                    } else {
                        reply.send(Err("clock quarantined; operator restart required".into()));
                    }
                }
            }
            Input::Nop => {}
            Input::Stop => {
                self.settle_local(now);
                self.shutdown_scrub();
                return false;
            }
        }
        self.fail_store_targets();
        true
    }

    /// Ticks targets and heartbeats, and sends what queued for the local replica.
    pub fn turn(&mut self) {
        let now = Instant::now();
        if self.sample().is_none() {
            self.finish_quarantined_io(now);
            return;
        }
        self.fail_store_targets();
        // A registration that failed, or that the service lost, goes again, with or without
        // heartbeats. Without this, a metadata service that was down or contended when the node
        // started would leave it unregistered, and never live, until a restart.
        if self.registration == Registration::Needed && now >= self.next_register {
            self.register();
        }
        if let Some(every) = self.cfg.heartbeat
            && now >= self.next_heartbeat
        {
            self.next_heartbeat = now + every;
            // Sent whatever the registration's state: a node whose record exists stays live
            // while a registration that keeps failing is retried. Generation 0 is not a
            // lifetime yet: wait until ListNodes reports the registered store.
            if self.service.store_generation() != 0 {
                let hb = pb::NodeHeartbeatRequest {
                    node: self.cfg.node.clone(),
                    store_uuid: self.service.store_uuid(),
                    store_generation: self.service.store_generation(),
                    capacity: {
                        let store = self.service.store();
                        capacity_report(&store.stats(), &store.superblock().layout)
                    },
                };
                let registered = self.registrations;
                self.meta_call(Call::NodeHeartbeat(hb), MetaWait::Heartbeat { registered });
            }
        } else if self.cfg.heartbeat.is_none() {
            self.next_heartbeat = now + Duration::from_secs(3600);
        }
        let vols: Vec<String> = self.targets.keys().cloned().collect();
        for v in vols {
            let Some(sample) = self.sample() else {
                return;
            };
            let us = sample.elapsed_us();
            if let Some(rt) = self.targets.get_mut(&v) {
                rt.sm.tick(us);
            }
            self.drain(now, &v);
        }
        self.release_held(now);
        self.flush_local(now);
        self.lookups.prune(now);
        self.lookup_turn(now);
        self.delete_turn(now);
        self.sweep_turn(now);
        self.maintenance_turn(now);
        self.fail_store_targets();
    }

    fn delete_turn(&mut self, now: Instant) {
        let Some(mut deleting) = self.deleting.take() else {
            return;
        };
        self.settle_local(now);
        if !self.admit() {
            deleting
                .reply
                .send(Err("clock quarantined; operator restart required".into()));
            return;
        }
        let result = self
            .service
            .delete_step(&mut deleting.work, DELETE_CHUNKS_PER_TURN);
        // A commit may have blocked across a clock fault. Never publish new success after it.
        if !self.admit() {
            deleting
                .reply
                .send(Err("clock quarantined; operator restart required".into()));
            return;
        }
        match result {
            Ok(Some(n)) => {
                let permit = self
                    .sample()
                    .and_then(|sample| self.clock.success_permit(sample).ok());
                let Some(permit) = permit else {
                    self.invalidate_clock();
                    deleting
                        .reply
                        .send(Err("clock quarantined; operator restart required".into()));
                    return;
                };
                self.pending_delete.remove(&deleting.volume);
                permit.consume();
                deleting.reply.send(Ok(n));
                if let Some(tombstone) = deleting.confirm {
                    self.confirm_tombstone(tombstone);
                }
            }
            Ok(None) => self.deleting = Some(deleting),
            Err(why) => deleting.reply.send(Err(why)),
        }
    }

    /// Whose call the sweeps' slot is free for, if one is due: they take turns.
    fn next_sweep(&self, now: Instant) -> Option<Sweep> {
        if self.sweep_busy || self.service.store_generation() == 0 {
            return None;
        }
        let list = self.deleting.is_none();
        let tombstones = self.tombstone_confirm.is_some() || list && now >= self.next_tombstone;
        let releases = !self.release_confirms.is_empty() || list && now >= self.next_release;
        match (tombstones, releases) {
            (false, false) => None,
            (true, true) if self.last_sweep == Sweep::Tombstones => Some(Sweep::Releases),
            (true, _) => Some(Sweep::Tombstones),
            (false, true) => Some(Sweep::Releases),
        }
    }

    /// Makes the sweeps' next call. The two have one call at the metadata service between them
    /// (docs/issues/13, S6), so that a `ChangeIsr` waits behind no more of theirs.
    fn sweep_turn(&mut self, now: Instant) {
        let Some(sweep) = self.next_sweep(now) else {
            return;
        };
        self.sweep_busy = true;
        self.last_sweep = sweep;
        let (call, wait) = match sweep {
            Sweep::Tombstones => self.tombstone_call(now),
            Sweep::Releases => self.release_call(now),
        };
        self.meta_call(call, wait);
    }

    /// The confirmation of the volume deleted last, or a page of tombstones.
    fn tombstone_call(&mut self, now: Instant) -> (Call, MetaWait) {
        if let Some(confirm) = self.tombstone_confirm.take() {
            return (Call::ConfirmDeletion(confirm), MetaWait::ConfirmDeletion);
        }
        self.next_tombstone = now + TOMBSTONE_SWEEP;
        let list = pb::ListTombstonesRequest {
            node: self.cfg.node.clone(),
            r#ref: Some(self.own_ref()),
            observed_store_generation: self.service.store_generation(),
            limit: 32,
            cursor: self.tombstone_cursor.clone(),
        };
        (Call::ListTombstones(list), MetaWait::ListTombstones)
    }

    /// The next confirmation, or a page of the copies released on this store
    /// (`flaminio_repl::release`).
    fn release_call(&mut self, now: Instant) -> (Call, MetaWait) {
        if let Some(confirm) = self.release_confirms.pop_front() {
            return (Call::ConfirmRelease(confirm), MetaWait::ConfirmRelease);
        }
        self.next_release = now + RELEASE_SWEEP;
        let list = pb::ListReleasesRequest {
            r#ref: Some(self.own_ref()),
            observed_store_generation: self.service.store_generation(),
            cursor: self.release_cursor.clone(),
        };
        let sessions = self.service.sessions_started();
        (
            Call::ListReleases(list),
            MetaWait::ListReleases { sessions },
        )
    }

    /// Has the record read for a request whose chunk is not held here.
    fn ask_lookup(&mut self, now: Instant, route: LocalFrom, lookup: Lookup) {
        let name = match &route {
            LocalFrom::Conn(conn) => match self.conns.get(conn) {
                Some(live) => live.volume.clone(),
                None => return,
            },
            LocalFrom::Target { volume, .. } => volume.clone(),
        };
        let life = VolumeLife {
            name,
            first_epoch: lookup.session.first_epoch,
            legacy_incarnation: lookup.session.legacy_incarnation,
        };
        self.lookups.ask(now, life, Waiter { route, lookup });
    }

    /// Answers the requests whose record was read, and starts the next read.
    fn lookup_turn(&mut self, now: Instant) {
        if !self.lookups.ready() {
            return;
        }
        let (mut from, mut replies) = (Vec::new(), Vec::new());
        for (Waiter { route, lookup }, frame) in self.lookups.take_due() {
            if self.service.not_held(lookup.session, lookup.chunk) {
                from.push(route);
                replies.push(Reply::Send(frame));
            }
        }
        if !from.is_empty() {
            self.deliver_local(now, from, replies);
            self.flush_local(now);
        }
        if let Some(call) = self.lookups.start() {
            self.meta_call(call, MetaWait::Lookup);
        }
    }

    fn own_ref(&self) -> pb::ReplicaRef {
        pb::ReplicaRef {
            node: self.cfg.node.clone(),
            device_uuid: self.service.store_uuid(),
        }
    }

    /// Deletes a page's released copies, then confirms them.
    fn delete_releases(&mut self, now: Instant, page: pb::ListReleasesResponse, sessions: u64) {
        // An empty cursor ends the sweep.
        if !page.next_cursor.is_empty() && page.next_cursor != self.release_cursor {
            self.next_release = now;
        }
        self.release_cursor = page.next_cursor;
        for v in page.volumes {
            if v.chunks.is_empty() || self.pending_delete.contains(&v.volume) {
                continue;
            }
            self.settle_local(now);
            if !self.admit() {
                return;
            }
            let chunks: Vec<u32> = v.chunks.iter().map(|c| c.chunk).collect();
            let listed = Listed {
                epoch: v.epoch,
                sessions,
            };
            match self.service.delete_released(&v.volume, &chunks, listed) {
                Ok(n) => {
                    eprintln!(
                        "flaminio-node: {}: {n} released chunks deleted, {} absent",
                        v.volume,
                        chunks.len() - n
                    );
                    self.release_confirms.push_back(pb::ConfirmReleaseRequest {
                        volume: v.volume,
                        chunks: v.chunks,
                        r#ref: Some(self.own_ref()),
                        first_epoch: v.first_epoch,
                        observed_store_generation: self.service.store_generation(),
                        legacy_incarnation: v.legacy_incarnation,
                    });
                }
                Err(why) => {
                    eprintln!("flaminio-node: {}: released chunks: {why}", v.volume);
                }
            }
        }
    }

    fn confirm_tombstone(&mut self, tombstone: pb::Tombstone) {
        self.tombstone_confirm = Some(pb::ConfirmDeletionRequest {
            volume: tombstone.volume,
            node: self.cfg.node.clone(),
            r#ref: tombstone.r#ref,
            first_epoch: tombstone.first_epoch,
            observed_store_generation: self.service.store_generation(),
            expected_root_revision: tombstone.root_revision,
            expected_ref_revision: tombstone.ref_revision,
            deletion_operation: tombstone.deletion_operation,
            legacy_incarnation: tombstone.legacy_incarnation,
        });
    }

    fn start_tombstone_delete(&mut self, now: Instant, tombstone: pb::Tombstone) {
        let volume = tombstone.volume.clone();
        if self.targets.contains_key(&volume)
            || self.attaching.contains_key(&volume)
            || self.prepared.contains_key(&volume)
            || self.deleting.is_some()
        {
            return;
        }
        self.pending_delete.insert(volume.clone());
        self.settle_local(now);
        if !self.admit() {
            return;
        }
        match self.service.begin_delete(&volume) {
            Ok(work) => {
                let (reply, _) = mpsc::channel();
                self.deleting = Some(Deleting {
                    volume,
                    work,
                    reply: reply.into(),
                    confirm: Some(tombstone),
                });
            }
            Err(why) => {
                eprintln!("flaminio-node: tombstone delete {volume}: {why}");
            }
        }
    }

    /// Sends what queued for the local replica and routes the targets' outputs, without
    /// ticking: for after an I/O event. Ticks (timeouts, heartbeats, leases) scan every
    /// request in flight, so they belong on a timer, not on every I/O.
    pub fn flush(&mut self) {
        let now = Instant::now();
        if self.sample().is_none() {
            self.finish_quarantined_io(now);
            return;
        }
        self.release_held(now);
        self.flush_local(now);
        self.lookup_turn(now);
        self.fail_store_targets();
    }

    /// Hands the held requests that are covered by now to their targets, and finds when the next
    /// one is.
    fn release_held(&mut self, now: Instant) {
        if self.held.is_empty() {
            return;
        }
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        let mut held = std::mem::take(&mut self.held);
        for volume in &held {
            // Looked up each time: a release can end any target.
            while let Some(rt) = self.targets.get_mut(volume)
                && let Some((op, io)) = rt.qos.as_mut().and_then(|gate| gate.release(us))
            {
                Self::start_io(rt, &mut self.next_sub, us, op, io);
                self.drain(now, volume);
            }
        }
        let mut first: Option<u64> = None;
        held.retain(|volume| {
            let gate = self.targets.get_mut(volume).and_then(|rt| rt.qos.as_mut());
            let due = gate.and_then(|gate| gate.due(us));
            first = first.into_iter().chain(due).min();
            due.is_some()
        });
        self.held = held;
        let due = first.map(|at| (at, now + Duration::from_micros(at.saturating_sub(us))));
        if let Some((at, instant)) = due
            && self.qos_due.is_none_or(|(before, _)| at < before)
        {
            self.qos_timer = Some(instant);
        }
        self.qos_due = due;
    }

    /// When [`Engine::flush`] can release the first held request. None: no request is held.
    pub fn qos_due(&self) -> Option<Instant> {
        self.qos_due.map(|(_, at)| at)
    }

    /// [`Engine::qos_due`], once each time it becomes earlier: the thread that waits for it may be
    /// waiting for longer.
    pub fn take_qos_timer(&mut self) -> Option<Instant> {
        self.qos_timer.take()
    }

    /// Goes on with the scrub pass, if it is due: at most one read is issued, or a bounded part
    /// of the map scanned. For the thread that waits on [`Engine::next_wakeup`], after its turn
    /// or flush, and not for one that serves client I/O.
    pub fn scrub_step(&mut self, now: Instant) {
        if let Some(scrub) = &mut self.scrub {
            scrub.step(self.service.store_mut(), now, &mut *self.log);
        }
    }

    /// When [`Engine::scrub_step`] has work. None while a pass's read is out, whose answer brings
    /// the next, and with no pass to come.
    pub fn scrub_due(&self) -> Option<Instant> {
        self.scrub.as_ref().and_then(Scrub::due)
    }

    fn shutdown_scrub(&mut self) {
        if let Some(scrub) = &mut self.scrub {
            scrub.shutdown(Instant::now(), &mut *self.log);
        }
    }

    /// Runs the engine on this thread until [`Input::Stop`] or until every sender is gone.
    pub fn run(mut self, inputs: mpsc::Receiver<Input>, mut outputs: impl FnMut(Output)) -> Self {
        loop {
            self.turn();
            self.scrub_step(Instant::now());
            for mut o in self.take_output() {
                if let Output::Done { permit, .. } = &mut o
                    && let Some(p) = permit.take()
                {
                    p.consume();
                }
                outputs(o);
            }
            let wait = self.next_wakeup().saturating_duration_since(Instant::now());
            let first = match inputs.recv_timeout(wait.max(Duration::from_micros(100))) {
                Ok(i) => i,
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => return self,
            };
            if !self.handle(first) {
                return self;
            }
            // Everything that has arrived is one batch.
            for _ in 0..1024 {
                match inputs.try_recv() {
                    Ok(i) => {
                        if !self.handle(i) {
                            return self;
                        }
                    }
                    Err(_) => break,
                }
            }
        }
    }

    // --- Replica side: sessions from other nodes' targets ---------------------------------

    fn on_net(&mut self, now: Instant, e: NetEvent) {
        let deaf = self.deaf_until.is_some_and(|t| now < t);
        match e {
            NetEvent::Opened {
                conn,
                accepted,
                replies,
            } => {
                if deaf {
                    return;
                }
                if self.pending_delete.contains(&accepted.claims.volume) {
                    let _ = replies.try_send(Reply::Close("volume is pending deletion".into()));
                    return;
                }
                // A Hello fences the store, which settles it: a held group starts first.
                self.settle_local(now);
                if !self.admit() {
                    return;
                }
                let id = self.next_bootstrap_id(conn);
                match self.service.begin_remote_hello(&accepted, id, 0, 1) {
                    Ok(actions) => {
                        self.pending_hello.insert(
                            id,
                            PendingHello {
                                sink: HelloSink::Remote {
                                    conn,
                                    replies: replies.clone(),
                                },
                                volume: accepted.volume.clone(),
                                peer: accepted.peer_node.clone(),
                                grant: [0; 32],
                                cursor: 0,
                                grant_bytes: 0,
                                local_pending: false,
                            },
                        );
                        self.drive_bootstrap(now, id, actions, Some(&accepted));
                    }
                    Err(why) => {
                        let _ = replies.try_send(Reply::Close(why));
                    }
                }
            }
            NetEvent::Request { conn, frame } => {
                if deaf {
                    return;
                }
                if let Some(live) = self.conns.get(&conn) {
                    self.local
                        .push((LocalFrom::Conn(conn), live.session, frame));
                } else if self
                    .pending_hello
                    .values()
                    .any(|p| matches!(p.sink, HelloSink::Remote { conn: c, .. } if c == conn))
                {
                    // No request is accepted before Ready.
                    self.cancel_conn_hello(conn, "not ready");
                }
            }
            NetEvent::Closed { conn } => {
                self.settle_local(now);
                if let Some(live) = self.conns.remove(&conn) {
                    self.net.admission().close_active(
                        &live.peer,
                        &live.volume,
                        live.assignment_bytes,
                    );
                }
                self.cancel_conn_hello(conn, "disconnect");
            }
            NetEvent::Reply { key, frame } => {
                let Some((vol, node, session)) = self.keys.get(&key).cloned() else {
                    return;
                };
                if let Frame::FencedIdentity {
                    actual_device_uuid,
                    actual_store_generation,
                    epoch,
                    session: reply_session,
                    ..
                } = &frame
                {
                    let expect = self.peer_stores.get(&self.node_name(&vol, node));
                    let target_epoch = self.targets.get(&vol).map(|rt| rt.sm.epoch()).unwrap_or(0);
                    if expect.is_none_or(|(uuid, generation, _)| {
                        uuid != actual_device_uuid
                            || generation != actual_store_generation
                            || *epoch != target_epoch
                            || *reply_session != session
                    }) {
                        return;
                    }
                }
                self.reply_to_target(now, &vol, node, session, frame);
                self.drain(now, &vol);
            }
            NetEvent::Lost { key, why } => {
                if let Some((vol, node, _)) = self.keys.remove(&key) {
                    eprintln!(
                        "flaminio-node: {vol}: session to {} lost: {why}",
                        self.node_name(&vol, node)
                    );
                    if why.contains(INITIAL_REOPEN) || why.contains(GRANT_CHANGED) {
                        self.retry_refused_hello(now, &vol, node);
                    }
                }
            }
        }
    }

    fn node_name(&self, vol: &str, n: NodeId) -> String {
        self.targets
            .get(vol)
            .and_then(|rt| rt.nodes.get(n as usize).cloned())
            .unwrap_or_else(|| format!("node {n}"))
    }

    /// Lets the local replica's commits stay in flight between turns (`on`), for a thread that
    /// pumps the engine when the store's device signals a commit done. Turning it off settles
    /// the local replica: the commits in flight, a held group and the queued requests.
    pub fn set_async_commits(&mut self, on: bool) {
        let now = Instant::now();
        // Settled while still asynchronous, so that a held group is handled by the held rules
        // (`holding()` reads this flag).
        if !on {
            self.settle_local(now);
        }
        self.async_commits = on;
        if !on {
            self.gather = None;
            let s = std::mem::take(&mut self.commit_stats);
            if s.commits > 0 {
                eprintln!(
                    "flaminio-node: {} local commits ({} staged), {:.1} writes each; {} started when their wait for writes ran out, {} waited on writes being copied in, {} of them to the limit",
                    s.commits,
                    s.staged,
                    s.writes as f64 / s.commits as f64,
                    s.expired,
                    s.arrival_waits,
                    s.limit_hits
                );
            }
        }
    }

    /// How long a commit may wait for writes to gather (see `finish_commit`); zero: never.
    pub fn set_commit_gather(&mut self, window: Duration) {
        self.gather_window = window;
    }

    /// Floor on write-data bytes gathered into one commit (see [`DEFAULT_COMMIT_TARGET_BYTES`]).
    /// Non-zero also holds the staged group (docs/issues/10): after a landing it waits, and grows,
    /// before its commit starts, and large writes are staged with nothing in flight. Zero:
    /// gather by write count and time only, as before the byte floor. Turning it off first
    /// settles a held group, which nothing would start otherwise.
    pub fn set_commit_target_bytes(&mut self, bytes: u64) {
        if bytes == 0 && self.staged.is_some() {
            self.settle_local(Instant::now());
        }
        self.commit_target_bytes = bytes;
        self.service.set_hold_staged(bytes > 0);
    }

    /// True while the local replica's groups are held (docs/issues/10): commits asynchronous and a
    /// byte floor set. The frontend then hands large writes over as soon as each is copied in,
    /// and counts them in [`Self::set_arrivals`]'s counter meanwhile.
    pub fn holding(&self) -> bool {
        self.async_commits && self.commit_target_bytes > 0
    }

    /// The local store's data cluster size, for telling large writes
    /// ([`flaminio_store::large`]).
    pub fn cluster_size(&self) -> u64 {
        self.cluster_size
    }

    /// Compatibility for the single-device driver: replace its one arrivals counter.
    pub fn set_arrivals(&mut self, arrivals: Arc<AtomicUsize>) {
        self.arrivals.clear();
        self.add_arrivals(1, arrivals);
    }

    /// Register one attachment's large-write arrivals without replacing another's counter.
    pub fn add_arrivals(&mut self, generation: u64, arrivals: Arc<AtomicUsize>) {
        self.arrivals.insert(generation, arrivals);
    }

    pub fn remove_arrivals(&mut self, generation: u64) {
        self.arrivals.remove(&generation);
    }

    /// Lets this node run scrub passes over its disk, through `reader`: on request, and by the
    /// period of `cfg`, first one period after `now`. For when the engine is built. Without it
    /// the scrub is unavailable: a pass must read the medium, which a buffered store cannot.
    pub fn enable_scrub(&mut self, reader: Box<dyn ScrubReader>, cfg: ScrubConfig, now: Instant) {
        self.scrub = Some(Scrub::new(reader, cfg, now, &mut *self.log));
    }

    /// Sends the log lines of resync summaries ([`resync_summary_line`]) and of the scrub to
    /// `sink`, not stderr.
    pub fn set_log(&mut self, sink: Box<dyn FnMut(&str) + Send>) {
        self.log = sink;
    }

    /// Registers a read-only frontend of `volume`'s live attachment `generation` under `key`,
    /// stopped by `stop` when the generation detaches. It reads the attached target and changes
    /// nothing of it: no epoch, no generation. Refused unless that generation is the volume's
    /// live target, for a key already served, or past [`MAX_READONLY_FRONTENDS`]. Returns the
    /// volume's size.
    pub fn add_readonly_frontend(
        &mut self,
        volume: &str,
        generation: u64,
        key: &str,
        stop: mpsc::Sender<()>,
    ) -> Result<u64, String> {
        let Some(size) = self
            .targets
            .get(volume)
            .filter(|rt| rt.generation == generation && rt.kind == Kind::Client)
            .filter(|rt| !rt.sm.is_deposed())
            .map(|rt| rt.size)
        else {
            return Err("no writable attachment to serve read-only".into());
        };
        let served = self.readonly.get(&generation);
        if served.is_some_and(|f| f.contains_key(key)) {
            return Err("read-only device key already served".into());
        }
        if served.is_some_and(|f| f.len() >= MAX_READONLY_FRONTENDS) {
            return Err(format!(
                "limit: {MAX_READONLY_FRONTENDS} read-only devices on this attachment"
            ));
        }
        self.readonly
            .entry(generation)
            .or_default()
            .insert(key.into(), stop);
        Ok(size)
    }

    /// Whether the read-only frontend `key` of `generation` is still registered (not stopped by
    /// a detach of its generation).
    pub fn has_readonly_frontend(&self, generation: u64, key: &str) -> bool {
        self.readonly
            .get(&generation)
            .is_some_and(|f| f.contains_key(key))
    }

    pub fn remove_readonly_frontend(&mut self, generation: u64, key: &str) {
        if let Some(frontends) = self.readonly.get_mut(&generation) {
            frontends.remove(key);
            if frontends.is_empty() {
                self.readonly.remove(&generation);
            }
        }
    }

    pub fn arrivals(&self) -> usize {
        self.arrivals
            .values()
            .fold(0usize, |n, a| n.saturating_add(a.load(Ordering::Relaxed)))
    }

    /// The instant to pump the engine at, once, when a commit starts waiting for writes to
    /// gather: the driver pumps it then.
    pub fn take_gather_timer(&mut self) -> Option<Instant> {
        self.gather_timer.take()
    }

    /// Writes (and copies) queued for the local replica.
    fn queued_writes(&self) -> usize {
        self.local.iter().filter(|(_, _, f)| is_write(f)).count()
    }

    fn queued_write_bytes(&self) -> u64 {
        self.local
            .iter()
            .filter(|(_, _, f)| is_write(f))
            .map(|(_, _, f)| write_data_len(f))
            .sum()
    }

    fn pending_write_count(&self) -> usize {
        self.queued_writes() + self.staged.as_ref().map_or(0, |s| s.writes)
    }

    fn pending_write_bytes(&self) -> u64 {
        self.queued_write_bytes() + self.staged.as_ref().map_or(0, |s| s.bytes)
    }

    /// A large write: one the store can stage, of at least 64 KiB (docs/issues/10).
    fn is_large(&self, f: &Frame) -> bool {
        match f {
            Frame::Write { ext, data, .. } => flaminio_store::large(
                self.cluster_size,
                u64::from(ext.start) * BLOCK as u64,
                data.len() as u64,
            ),
            _ => false,
        }
    }

    /// Arms a wait for writes to gather: until `target` writes are queued or staged, or the
    /// window passes, 2 ms at least for a large-write wait (docs/issues/10, S1).
    fn arm(&mut self, now: Instant, target: usize, wait: Wait) {
        if self.gather_window.is_zero() {
            return;
        }
        let window = match wait {
            Wait::Large => self.gather_window.max(LARGE_WINDOW),
            Wait::Small => self.gather_window,
        };
        let until = now + window;
        self.gather = Some(Gather {
            target,
            until,
            wait,
            held: false,
            limited: false,
        });
        self.gather_timer = Some(until);
    }

    /// Arms the wait after the landing of `landed`'s commit. Holding, after large writes, it
    /// waits for every write outstanding at the landing: the commit's, the held group's and the
    /// queued ones, which a client keeping its queue full sends again at once. Otherwise, as
    /// before, for those the commit acknowledged plus those queued. Starting at once would split
    /// the client's writes into two halves that commit in turn (4K QD32: 13 writes per commit
    /// against 23; 1M QD8: 4 MiB per flush against 8).
    fn arm_after_landing(&mut self, now: Instant, landed: &LocalGroup) {
        if landed.forced {
            // It started for what is queued behind it, which starts now.
            self.gather = None;
            return;
        }
        let queued = self.queued_writes();
        let (staged, staged_large) = self.staged.as_ref().map_or((0, 0), |s| (s.writes, s.large));
        let large = staged_large > 0 || (landed.writes > 0 && landed.large == landed.writes);
        if self.commit_target_bytes > 0 && large {
            self.arm(now, landed.writes + staged + queued, Wait::Large);
        } else {
            self.arm(now, landed.writes + queued, Wait::Small);
        }
    }

    /// Whether the wait for writes to gather is over: the floor's bytes are there, or the count,
    /// or the window has passed. A large-write wait goes on past its window while large writes
    /// are being copied in, up to `ARRIVALS_LIMIT` more, and before its window its count is met
    /// only once none is: so the two halves of a 1 MiB write join one commit (docs/issues/10, S1
    /// and S4). Settling, every wait is over. Returns `(ready, expired)`.
    fn gather_ready(&mut self, now: Instant, count: usize) -> (bool, bool) {
        let Some(g) = self.gather else {
            return (true, false);
        };
        if self.settling {
            return (true, false);
        }
        if self.commit_target_bytes > 0 && self.pending_write_bytes() >= self.commit_target_bytes {
            return (true, false);
        }
        let arriving = g.wait == Wait::Large && self.arrivals() > 0;
        if now < g.until {
            return (count >= g.target && !arriving, false);
        }
        if count >= g.target {
            return (true, false);
        }
        if arriving {
            let g = self.gather.as_mut().expect("gather");
            if !g.held {
                g.held = true;
                self.commit_stats.arrival_waits += 1;
            }
            if now < g.until + ARRIVALS_LIMIT {
                return (false, false);
            }
            if !g.limited {
                g.limited = true;
                self.commit_stats.limit_hits += 1;
            }
        }
        (true, true)
    }

    /// Sends the requests queued for the local replica, a batch at a time, until none are left
    /// or a commit stays in flight.
    fn flush_local(&mut self, now: Instant) {
        if self.sample().is_none() {
            return;
        }
        for _ in 0..16 {
            if !self.admit() {
                return;
            }
            if !self.finish_commit(now, !self.async_commits) {
                self.stage_local(now);
                self.maybe_launch_staged(now);
                return;
            }
            // Holding: the writes the store can stage go to the held group, even with nothing in
            // flight, their data to the disk at once; the group's commit starts by its wait
            // (docs/issues/10, S1 and S2). Nothing else starts while a group is staged: the store
            // holds it, and every other request would settle it behind the engine's back.
            if self.holding() {
                self.stage_local(now);
                if self.staged.is_some() {
                    if self.local.is_empty() {
                        self.maybe_launch_staged(now);
                    } else {
                        // Queued behind the group, a request it cannot take (a small write, a
                        // read, a write the store refuses): in order, it can grow no more.
                        self.launch_held();
                    }
                    if self.staged.is_some() || !self.committing.is_empty() {
                        return;
                    }
                }
            }
            if self.local.is_empty() {
                return;
            }
            if self.gather.is_some() {
                let (ready, expired) = self.gather_ready(now, self.queued_writes());
                if !ready {
                    return;
                }
                if expired {
                    self.commit_stats.expired += 1;
                }
                self.gather = None;
            }
            let batch = std::mem::take(&mut self.local);
            let mut from = Vec::with_capacity(batch.len());
            let mut items = Vec::with_capacity(batch.len());
            for (f, s, frame) in batch {
                from.push(f);
                items.push((s, frame));
            }
            // The store holds no group the engine has not launched (docs/issues/10, S5).
            debug_assert!(self.staged.is_none(), "start with a group staged");
            let p = self.service.start(&items);
            self.progress += p.handled as u64;
            // Requests not handled yet wait for the commit, ahead of anything queued since.
            let rest: Vec<_> = from
                .drain(p.handled..)
                .zip(items.drain(p.handled..))
                .map(|(f, (s, frame))| (f, s, frame))
                .collect();
            if !rest.is_empty() {
                let newer = std::mem::replace(&mut self.local, rest);
                self.local.extend(newer);
            }
            let held = from.split_off(p.replies.len());
            if !held.is_empty() {
                let held_items = &items[p.replies.len()..];
                let writes = held_items.iter().filter(|(_, f)| is_write(f)).count();
                let bytes: u64 = held_items
                    .iter()
                    .filter(|(_, f)| is_write(f))
                    .map(|(_, f)| write_data_len(f))
                    .sum();
                let large = held_items.iter().filter(|(_, f)| self.is_large(f)).count();
                self.commit_stats.commits += 1;
                self.commit_stats.writes += writes as u64;
                self.committing.push_back(LocalGroup {
                    from: held,
                    writes,
                    bytes,
                    large,
                    forced: false,
                });
            }
            self.deliver_local(now, from, p.replies);
        }
        if !self.async_commits {
            self.finish_commit(now, true);
        }
    }

    /// Ends the local replica's commit in flight if it is done (with `wait`, waits for it), and
    /// delivers the replies it held back. Returns true if no commit is in flight any more.
    ///
    /// With commits in flight, the next commit then waits, briefly, for writes to gather
    /// ([`Self::arm_after_landing`]). A client with one write in flight waits for nothing: its
    /// next write is the target.
    ///
    /// Commits land in order. Without a byte floor, a group staged behind them joins them when
    /// the oldest lands, its commit started then. With one, the group is held: it starts when
    /// it holds the floor's bytes, or by its wait.
    fn finish_commit(&mut self, now: Instant, wait: bool) -> bool {
        loop {
            if self.committing.is_empty() {
                return true;
            }
            let Some(replies) = self.service.poll(wait) else {
                return false;
            };
            let landed = self.committing.pop_front().expect("a commit in flight");
            self.progress += 1;
            let holding = self.commit_target_bytes > 0;
            debug_assert_eq!(
                holding,
                self.service.holding(),
                "the engine and the replica service disagree on holding staged groups"
            );
            // The staged group's bookkeeping comes before the replies: delivering them can make
            // a target say Hello to its local replica, which settles (docs/issues/10, S5), and the
            // engine's view of the group must match the service's by then.
            if !holding {
                // The service started the group's commit with this landing.
                if let Some(st) = self.staged.take() {
                    self.count_staged(st.writes);
                    self.committing.push_back(st);
                }
            } else if let Some(st) = self.staged.as_ref() {
                if st.bytes >= self.commit_target_bytes && self.service.launch() {
                    self.take_staged(false);
                } else if self.async_commits {
                    self.arm_after_landing(now, &landed);
                }
            }
            let LocalGroup {
                from,
                writes,
                large,
                forced,
                ..
            } = landed;
            self.deliver_local(now, from, replies);
            if !self.committing.is_empty() {
                continue;
            }
            if self.async_commits && self.staged.is_none() {
                let landed = LocalGroup {
                    writes,
                    large,
                    forced,
                    ..LocalGroup::default()
                };
                self.arm_after_landing(now, &landed);
            }
            return true;
        }
    }

    /// Stages the writes at the head of the local queue (`ReplicaService::stage`): behind the
    /// commit in flight, or, holding, with nothing in flight too. Their data goes to the disk
    /// now. The staged group's commit starts when the oldest in flight lands, or, holding or
    /// with pipelined commits, by [`Self::maybe_launch_staged`].
    fn stage_local(&mut self, now: Instant) {
        if !self.admit() {
            return;
        }
        if !self.async_commits {
            return;
        }
        let holding = self.commit_target_bytes > 0;
        if self.committing.is_empty() && !holding {
            return;
        }
        let n = self
            .local
            .iter()
            .take_while(|(_, _, f)| matches!(f, Frame::Write { .. }))
            .count();
        if n == 0 {
            self.service.clear_coalesce_expect();
            return;
        }
        let mut from = Vec::with_capacity(n);
        let mut items = Vec::with_capacity(n);
        for (f, s, frame) in self.local.drain(..n) {
            from.push(f);
            items.push((s, frame));
        }
        let taken = self.service.stage(&items);
        if taken == 0 {
            self.service.clear_coalesce_expect();
        }
        let rest: Vec<_> = from
            .drain(taken..)
            .zip(items.drain(taken..))
            .map(|(f, (s, frame))| (f, s, frame))
            .collect();
        if !rest.is_empty() {
            let newer = std::mem::replace(&mut self.local, rest);
            self.local.extend(newer);
        }
        if taken > 0 {
            let bytes: u64 = items[..taken].iter().map(|(_, f)| write_data_len(f)).sum();
            let large = items[..taken]
                .iter()
                .filter(|(_, f)| self.is_large(f))
                .count();
            let new = self.staged.is_none();
            let st = self.staged.get_or_insert_with(LocalGroup::default);
            st.from.extend(from);
            st.writes += taken;
            st.bytes += bytes;
            st.large += large;
            // A group started with nothing in flight keeps the last landing's wait while its
            // window lasts. Otherwise it arms its own from its first write: as long as the old
            // one waited for, or what is outstanding now (docs/issues/10, S1).
            if new
                && holding
                && self.committing.is_empty()
                && self.gather.is_none_or(|g| now >= g.until)
            {
                let target = self
                    .gather
                    .map_or(0, |g| g.target)
                    .max(self.pending_write_count());
                let wait = if large > 0 { Wait::Large } else { Wait::Small };
                self.arm(now, target, wait);
            }
            // Flush coalesce: partner's journal joins now; track it like launch().
            if self.service.coalesce_partner() {
                let st = self.staged.take().expect("staged");
                self.count_staged(st.writes);
                self.committing.push_back(st);
            }
        }
    }

    /// Starts the staged group's commit once its wait is over: holding, the wait armed at the
    /// last landing or at the group's first write; with pipelined commits, behind those in
    /// flight, after the same window as after a landing. Launching at the first staged write
    /// bypassed gathering and cut 1M sequential from about 700 to 548 MiB/s.
    fn maybe_launch_staged(&mut self, now: Instant) {
        let (staged_n, staged_large) = match &self.staged {
            Some(st) if st.writes > 0 => (st.writes, st.large),
            _ => return,
        };
        if self.async_commits && !self.gather_window.is_zero() {
            if self.gather.is_none() {
                // Behind a commit in flight that nothing can join: its landing arms the wait.
                if !self.committing.is_empty() && !self.service.pipelined() {
                    return;
                }
                let wait = if self.commit_target_bytes > 0 && staged_large > 0 {
                    Wait::Large
                } else {
                    Wait::Small
                };
                self.arm(now, staged_n.max(self.pending_write_count()), wait);
                // A group that already holds the floor's bytes need not wait a pump for it.
                if !(self.commit_target_bytes > 0
                    && self.pending_write_bytes() >= self.commit_target_bytes)
                {
                    return;
                }
            }
            let (ready, expired) = self.gather_ready(now, self.pending_write_count());
            // The wait stays until the group can start: behind a commit in flight, it may not.
            if !ready || !self.service.launch() {
                return;
            }
            if expired {
                self.commit_stats.expired += 1;
            }
            self.gather = None;
            self.take_staged(false);
            return;
        }
        if self.service.launch() {
            self.take_staged(false);
        }
    }

    /// The staged group, launched (`ReplicaService::launch` returned true), joins the commits in
    /// flight. `forced`: it started for a request queued behind it, or to settle.
    fn take_staged(&mut self, forced: bool) {
        let mut st = self.staged.take().expect("staged");
        st.forced = forced;
        self.count_staged(st.writes);
        self.progress += 1;
        self.committing.push_back(st);
    }

    fn count_staged(&mut self, writes: usize) {
        self.commit_stats.commits += 1;
        self.commit_stats.writes += writes as u64;
        self.commit_stats.staged += 1;
    }

    /// Starts the held group's commit now, whatever its wait, when nothing is in flight: before
    /// anything that settles the store (docs/issues/10, S5).
    fn launch_held(&mut self) {
        if self.committing.is_empty() && self.staged.is_some() && self.service.launch() {
            self.take_staged(true);
        }
    }

    /// Retain submitted buffers until their real CQEs arrive, without delivering success.
    fn drain_quarantined_local(&mut self) {
        self.invalidate_clock();
        // Stop/detach may wait for actual CQEs; submitted write buffers must outlive them.
        while !self.committing.is_empty() || self.staged.is_some() {
            self.launch_held();
            if self.staged.is_some() && self.service.holding() && self.service.launch() {
                self.take_staged(true);
            }
            if self.committing.is_empty() {
                break;
            }
            let _ = self.service.poll(true);
            self.committing.pop_front();
            if !self.service.holding()
                && let Some(st) = self.staged.take()
            {
                self.committing.push_back(st);
            }
        }
    }

    /// Everything queued for the local replica handled and durable, a held group included,
    /// without waiting for writes to gather: before using the replica directly, or anything
    /// that settles its store (docs/issues/10, S5).
    fn settle_local(&mut self, now: Instant) {
        if !self.clock.status().is_healthy() {
            self.drain_quarantined_local();
            return;
        }
        let settling = std::mem::replace(&mut self.settling, true);
        while !self.committing.is_empty() || !self.local.is_empty() || self.staged.is_some() {
            let before = self.progress;
            self.launch_held();
            self.finish_commit(now, true);
            self.launch_held();
            self.flush_local(now);
            if !self.clock.status().is_healthy() {
                self.drain_quarantined_local();
                break;
            }
            if self.progress == before {
                eprintln!(
                    "flaminio-node: settling the local replica made no progress ({} commits in flight, {} requests queued, a group staged: {})",
                    self.committing.len(),
                    self.local.len(),
                    self.staged.is_some()
                );
                debug_assert!(false, "settle_local made no progress");
                break;
            }
        }
        self.settling = settling;
    }

    fn deliver_local(&mut self, now: Instant, from: Vec<LocalFrom>, replies: Vec<Reply>) {
        if self.sample().is_none() {
            return;
        }
        self.fail_store_targets();
        let mut touched = Vec::new();
        for (from, reply) in from.into_iter().zip(replies) {
            if let Reply::Lookup(lookup) = reply {
                self.ask_lookup(now, from, lookup);
                continue;
            }
            match from {
                LocalFrom::Conn(c) => {
                    if let Some(live) = self.conns.get(&c) {
                        let _ = live.replies.try_send(reply);
                    }
                }
                LocalFrom::Target {
                    volume,
                    generation,
                    session,
                } => {
                    if let Reply::Send(frame) = reply {
                        let local = self
                            .targets
                            .get(&volume)
                            .filter(|rt| rt.generation == generation)
                            .map(|rt| rt.local);
                        if let Some(local) = local {
                            self.reply_to_target(now, &volume, local, session, frame);
                            touched.push(volume);
                        }
                    }
                    // Nothing or Close: the target's timeout handles it.
                }
            }
        }
        touched.dedup();
        for v in touched {
            self.drain(now, &v);
        }
    }

    fn inspect(&mut self, volume: &str, offset: u64, len: u64) -> Option<Vec<u8>> {
        let rt = self.targets.get(volume);
        let (chunk_size, sref) = match rt {
            Some(rt) => match rt.sessions.get(&rt.local) {
                Some(Sess::Local { sref: Some(s), .. }) => (rt.chunk_size, *s),
                _ => return None,
            },
            None => {
                // Not a target here: find a replica session of the volume.
                let live = self.conns.values().next()?;
                (self.service.chunk_size_of(live.session.vol)?, live.session)
            }
        };
        let mut out = Vec::with_capacity(len as usize);
        let mut off = offset;
        while off < offset + len {
            let chunk = (off / chunk_size) as u32;
            let within = off % chunk_size;
            let n = (chunk_size - within).min(offset + len - off);
            let f = Frame::Read {
                req: 0,
                chunk,
                ext: Extent::new((within / BLOCK as u64) as u32, (n / BLOCK as u64) as u32),
            };
            match self.service.handle(&[(sref, f)]).pop()? {
                Reply::Send(Frame::Data { data, .. }) => out.extend_from_slice(&data),
                _ => return None,
            }
            off += n;
        }
        Some(out)
    }

    // --- Targets -----------------------------------------------------------------------------

    fn on_meta(&mut self, now: Instant, id: u64, answer: Answer) {
        let Some(wait) = self.meta_waits.remove(&id) else {
            return;
        };
        match wait {
            MetaWait::Register => match answer {
                Answer::Failed { code, message } => {
                    eprintln!(
                        "flaminio-node: registration failed: {code:?}: {message}; trying again"
                    );
                    self.registration = Registration::Needed;
                    self.next_register = now + REGISTER_RETRY;
                }
                _ => {
                    self.registration = Registration::Done;
                    self.registrations += 1;
                    // Live at once: the first heartbeat goes out at the next turn.
                    self.next_heartbeat = now;
                    self.meta_call(
                        Call::ListNodes(pb::ListNodesRequest {}),
                        MetaWait::OwnLifetime,
                    );
                }
            },
            MetaWait::Heartbeat { registered } => {
                if let Answer::Failed { code, message } = answer {
                    eprintln!("flaminio-node: heartbeat failed: {code:?}: {message}");
                    // The service does not know the node (its record is gone): register again,
                    // unless a registration already succeeded since this heartbeat went out.
                    if code == flaminio_metaclient::Code::NotFound
                        && registered == self.registrations
                        && self.registration == Registration::Done
                    {
                        self.registration = Registration::Needed;
                        self.next_register = now;
                    }
                }
            }
            MetaWait::Attach {
                volume,
                part,
                attempt,
            } => {
                // An answer to an attach dropped since, whether data or a failure, must neither
                // fill in nor end the attach that holds the volume now (docs/issues/6, S3).
                if self
                    .attaching
                    .get(&volume)
                    .is_none_or(|a| a.attempt != attempt)
                {
                    return;
                }
                match (part, answer) {
                    (0, Answer::GetVolume(r)) => match r.volume {
                        Some(v) => {
                            if let Some(a) = self.attaching.get_mut(&volume) {
                                a.volume = Some(v);
                            }
                        }
                        // An empty answer would leave the attach waiting for good.
                        None => {
                            self.fail_attach(volume, "the metadata service has no such volume");
                            return;
                        }
                    },
                    (0, Answer::Failed { message, .. }) if message.contains("paged") => {
                        let Some(a) = self.attaching.get_mut(&volume) else {
                            return;
                        };
                        let first_epoch = a.proof.claims().first_epoch;
                        let lid = if first_epoch == 0 {
                            a.proof.claims().legacy_incarnation.to_vec()
                        } else {
                            Vec::new()
                        };
                        a.page = Some(PageAssembly {
                            header: pb::Volume {
                                id: volume.clone(),
                                ..Default::default()
                            },
                            chunks: Vec::new(),
                            header_revision: 0,
                            gate_revision: 0,
                            next_chunk: 0,
                            first_epoch,
                            lid: lid.clone(),
                        });
                        self.meta_call(
                            Call::ReadIdentityVolumePage(page_request(
                                &volume,
                                first_epoch,
                                &lid,
                                0,
                                0,
                                0,
                            )),
                            MetaWait::AttachPage {
                                volume: volume.clone(),
                                attempt,
                            },
                        );
                        return;
                    }
                    (1, Answer::ListNodes(r)) => {
                        self.remember_nodes(&r.nodes);
                        let Some(a) = self
                            .attaching
                            .get_mut(&volume)
                            .filter(|a| a.attempt == attempt)
                        else {
                            return;
                        };
                        a.nodes = Some(r.nodes);
                    }
                    (_, Answer::Failed { message, .. }) => {
                        self.fail_attach(volume, &message);
                        return;
                    }
                    _ => return,
                }
                if self.attaching.get(&volume).is_some_and(|a| {
                    a.attempt == attempt && a.volume.is_some() && a.nodes.is_some()
                }) {
                    let a = self.attaching.remove(&volume).expect("attaching");
                    let (generation, kind) = (a.generation, a.kind);
                    let token_epoch = a.proof.claims().epoch;
                    match self.prepare_target(now, &volume, a) {
                        Ok(rt) => {
                            let epoch = rt.view.epoch;
                            self.prepared.insert(volume.clone(), rt);
                            self.out.push(Output::MarkEpoch {
                                volume: volume.clone(),
                                generation,
                                epoch,
                            })
                        }
                        Err(why) => self.refuse(volume, generation, kind, token_epoch, &why),
                    }
                }
            }
            MetaWait::Isr {
                volume,
                generation,
                sm_req,
                chunks,
            } => {
                let Some(sample) = self.sample() else {
                    return;
                };
                let us = sample.elapsed_us();
                let Some(rt) = self
                    .targets
                    .get_mut(&volume)
                    .filter(|rt| rt.generation == generation && rt.sm.accepts_meta_reply(sm_req))
                else {
                    return;
                };
                if let Answer::Failed { code, .. } = &answer
                    && *code == flaminio_metaclient::Code::NotFound
                {
                    self.volume_gone(now, us, &volume, sm_req);
                    return;
                }
                let Answer::ChangeIsr(r) = answer else { return };
                if r.epoch > rt.view.epoch {
                    // Fencing precedes payload validation: even an unusable payload must
                    // not hide a higher authenticated epoch from the current target.
                    let mut view = rt.view.clone();
                    view.epoch = r.epoch;
                    rt.sm
                        .on_meta(us, sm_req, &MetaReply::Rejected { vol: 0, view });
                    self.drain(now, &volume);
                    return;
                }
                if !valid_isr_indices(&chunks, rt.view.chunks.len())
                    || r.chunks.len() != chunks.len()
                    || !rt.valid_chunks(&r.chunks)
                {
                    return;
                }
                if r.epoch == rt.view.epoch {
                    for (&c, m) in chunks.iter().zip(&r.chunks) {
                        rt.merge_chunk(c as usize, m);
                    }
                }
                let mut view = rt.view.clone();
                view.epoch = r.epoch;
                if rt.missing_addrs() {
                    self.meta_call(
                        Call::ListNodes(pb::ListNodesRequest {}),
                        MetaWait::Nodes {
                            volume: volume.clone(),
                            generation,
                        },
                    );
                }
                let Some(rt) = self.targets.get_mut(&volume) else {
                    return;
                };
                let reply = if r.applied {
                    MetaReply::Applied { vol: 0, view }
                } else {
                    MetaReply::Rejected { vol: 0, view }
                };
                rt.sm.on_meta(us, sm_req, &reply);
                self.close_stale_role_sessions(now, &volume);
                self.drain(now, &volume);
            }
            MetaWait::Refresh {
                volume,
                generation,
                sm_req,
            } => {
                let Some(sample) = self.sample() else {
                    return;
                };
                let us = sample.elapsed_us();
                let Some(_rt) = self
                    .targets
                    .get(&volume)
                    .filter(|rt| rt.generation == generation && rt.sm.accepts_meta_reply(sm_req))
                else {
                    return;
                };
                if let Answer::Failed { code, .. } = &answer
                    && *code == flaminio_metaclient::Code::NotFound
                {
                    self.volume_gone(now, us, &volume, sm_req);
                    return;
                }
                // Without an answer the target's read times out, and it reads again later.
                if let Answer::Failed { message, .. } = &answer
                    && message.contains("paged")
                {
                    let Some(rt) = self.targets.get_mut(&volume) else {
                        return;
                    };
                    rt.paged = true;
                    let first_epoch = rt.first_epoch;
                    let lid = if first_epoch == 0 {
                        rt.legacy_incarnation.to_vec()
                    } else {
                        Vec::new()
                    };
                    self.meta_call(
                        Call::ReadIdentityVolumePage(page_request(
                            &volume,
                            first_epoch,
                            &lid,
                            0,
                            0,
                            0,
                        )),
                        MetaWait::RefreshPage {
                            volume,
                            generation,
                            sm_req,
                        },
                    );
                    return;
                }
                let Answer::GetVolume(r) = answer else { return };
                let Some(v) = r.volume else { return };
                if v.paged_legacy
                    && let Some(rt) = self.targets.get_mut(&volume)
                {
                    rt.paged = true;
                }
                self.apply_refresh(now, us, &volume, generation, sm_req, v);
            }
            MetaWait::OwnLifetime => {
                let Answer::ListNodes(r) = answer else { return };
                self.remember_nodes(&r.nodes);
                if let Some((_, generation, _)) = self.peer_stores.get(&self.cfg.node)
                    && *generation != 0
                {
                    self.service.set_store_generation(*generation);
                    self.net.set_store_generation(*generation);
                }
            }
            MetaWait::AttachPage { volume, attempt } => {
                if self
                    .attaching
                    .get(&volume)
                    .is_none_or(|a| a.attempt != attempt)
                {
                    return;
                }
                match answer {
                    Answer::ReadIdentityVolumePage(r) => {
                        let Some(a) = self.attaching.get_mut(&volume) else {
                            return;
                        };
                        let Some(page) = a.page.as_mut() else {
                            self.fail_attach(volume, "paged attach lost its candidate view");
                            return;
                        };
                        match apply_page(page, r) {
                            Ok(true) => {
                                a.volume = a.page.take().map(|page| page.header);
                            }
                            Ok(false) => {
                                let next = page.next_chunk;
                                let first_epoch = page.first_epoch;
                                let lid = page.lid.clone();
                                let header_revision = page.header_revision;
                                let gate_revision = page.gate_revision;
                                self.meta_call(
                                    Call::ReadIdentityVolumePage(page_request(
                                        &volume,
                                        first_epoch,
                                        &lid,
                                        next,
                                        header_revision,
                                        gate_revision,
                                    )),
                                    MetaWait::AttachPage {
                                        volume: volume.clone(),
                                        attempt,
                                    },
                                );
                                return;
                            }
                            Err(why) => {
                                self.fail_attach(volume, &why);
                                return;
                            }
                        }
                    }
                    Answer::Failed { message, .. } => {
                        self.fail_attach(volume, &message);
                        return;
                    }
                    _ => return,
                }
                if self.attaching.get(&volume).is_some_and(|a| {
                    a.attempt == attempt && a.volume.is_some() && a.nodes.is_some()
                }) {
                    let a = self.attaching.remove(&volume).expect("attaching");
                    let (generation, kind) = (a.generation, a.kind);
                    let token_epoch = a.proof.claims().epoch;
                    match self.prepare_target(now, &volume, a) {
                        Ok(rt) => {
                            let epoch = rt.view.epoch;
                            self.prepared.insert(volume.clone(), rt);
                            self.out.push(Output::MarkEpoch {
                                volume: volume.clone(),
                                generation,
                                epoch,
                            })
                        }
                        Err(why) => self.refuse(volume, generation, kind, token_epoch, &why),
                    }
                }
            }
            MetaWait::RefreshPage {
                volume,
                generation,
                sm_req,
            } => {
                let Some(sample) = self.sample() else {
                    return;
                };
                let us = sample.elapsed_us();
                let Some(rt) = self
                    .targets
                    .get_mut(&volume)
                    .filter(|rt| rt.generation == generation && rt.sm.accepts_meta_reply(sm_req))
                else {
                    return;
                };
                if let Answer::Failed { code, .. } = &answer
                    && *code == flaminio_metaclient::Code::NotFound
                {
                    self.volume_gone(now, us, &volume, sm_req);
                    return;
                }
                match answer {
                    Answer::ReadIdentityVolumePage(r) => {
                        if rt.page.is_none() {
                            rt.page = Some(PageAssembly {
                                header: pb::Volume {
                                    id: volume.clone(),
                                    ..Default::default()
                                },
                                chunks: Vec::new(),
                                header_revision: 0,
                                gate_revision: 0,
                                next_chunk: 0,
                                first_epoch: rt.first_epoch,
                                lid: if rt.first_epoch == 0 {
                                    rt.legacy_incarnation.to_vec()
                                } else {
                                    Vec::new()
                                },
                            });
                        }
                        let page = rt.page.as_mut().expect("page");
                        match apply_page(page, r) {
                            Ok(true) => {
                                let v = std::mem::take(&mut page.header);
                                rt.page = None;
                                self.apply_refresh(now, us, &volume, generation, sm_req, v);
                            }
                            Ok(false) => {
                                let next = page.next_chunk;
                                let first_epoch = page.first_epoch;
                                let lid = page.lid.clone();
                                let header_revision = page.header_revision;
                                let gate_revision = page.gate_revision;
                                self.meta_call(
                                    Call::ReadIdentityVolumePage(page_request(
                                        &volume,
                                        first_epoch,
                                        &lid,
                                        next,
                                        header_revision,
                                        gate_revision,
                                    )),
                                    MetaWait::RefreshPage {
                                        volume,
                                        generation,
                                        sm_req,
                                    },
                                );
                            }
                            Err(_) => {
                                rt.page = None;
                            }
                        }
                    }
                    _ => {
                        rt.page = None;
                    }
                }
            }
            MetaWait::OpenGrant { id } => self.on_grant_open(id, answer),
            MetaWait::GrantPage { id } => self.on_grant_page(id, answer),
            MetaWait::FinishGrant { id } => self.on_grant_finish(id, answer),
            MetaWait::CancelGrant { .. } => {}
            MetaWait::CompleteInitial { id, action } => {
                self.on_initial_complete(id, action, answer)
            }
            MetaWait::ListTombstones => {
                self.sweep_busy = false;
                match answer {
                    Answer::ListTombstones(page) => {
                        if let Some(tombstone) = page.tombstones.into_iter().find(|t| {
                            !t.volume.is_empty()
                                && t.r#ref.as_ref().is_some_and(|r| {
                                    r.node == self.cfg.node
                                        && r.device_uuid == self.service.store_uuid()
                                })
                                && !self.targets.contains_key(&t.volume)
                                && !self.attaching.contains_key(&t.volume)
                                && !self.prepared.contains_key(&t.volume)
                        }) {
                            self.start_tombstone_delete(now, tombstone);
                        } else if page.complete {
                            self.tombstone_cursor.clear();
                        } else if !page.next_cursor.is_empty()
                            && page.next_cursor != self.tombstone_cursor
                        {
                            self.tombstone_cursor = page.next_cursor;
                            self.next_tombstone = now;
                        } else {
                            self.tombstone_cursor.clear();
                        }
                    }
                    Answer::Failed { code, message } => {
                        eprintln!("flaminio-node: tombstone list failed: {code:?}: {message}");
                        self.tombstone_cursor.clear();
                    }
                    _ => self.tombstone_cursor.clear(),
                }
                self.sweep_turn(now);
            }
            MetaWait::ListReleases { sessions } => {
                self.sweep_busy = false;
                match answer {
                    Answer::ListReleases(page) => self.delete_releases(now, page, sessions),
                    Answer::Failed { code, message } => {
                        eprintln!("flaminio-node: release list failed: {code:?}: {message}");
                        self.release_cursor.clear();
                    }
                    _ => self.release_cursor.clear(),
                }
                self.sweep_turn(now);
            }
            MetaWait::Lookup => {
                let own = RecordRef {
                    node: self.cfg.node.clone(),
                    store: self.service.store_id(),
                };
                if let Some(call) = self.lookups.answered(now, &own, answer) {
                    self.meta_call(call, MetaWait::Lookup);
                }
            }
            MetaWait::ConfirmRelease => {
                self.sweep_busy = false;
                if let Answer::Failed { code, message } = answer {
                    eprintln!("flaminio-node: release confirm failed: {code:?}: {message}");
                }
                self.sweep_turn(now);
            }
            MetaWait::ConfirmDeletion => {
                self.sweep_busy = false;
                if let Answer::Failed { code, message } = answer {
                    eprintln!("flaminio-node: tombstone confirm failed: {code:?}: {message}");
                }
                self.sweep_turn(now);
            }
            MetaWait::Replace {
                volume,
                generation,
                chunk,
                node,
            } => {
                let Some(rt) = self
                    .targets
                    .get_mut(&volume)
                    .filter(|rt| rt.generation == generation)
                else {
                    return;
                };
                rt.replace_busy = false;
                match answer {
                    Answer::ReplaceReplicaStore(r) if r.applied => {
                        if let Some(row) = r.chunk
                            && (chunk as usize) < rt.members.rows().len()
                            && rt.valid_chunks(std::slice::from_ref(&row))
                        {
                            rt.merge_chunk(chunk as usize, &row);
                        }
                        self.refresh_pending_initial(now, &volume);
                        self.close_stale_role_sessions(now, &volume);
                    }
                    Answer::ReplaceReplicaStore(r) => {
                        rt.members.refuse(&[chunk]);
                        eprintln!(
                            "flaminio-node: {volume}: replacement of chunk {chunk} refused: {}",
                            r.reason
                        );
                    }
                    Answer::Failed { code, message } => {
                        if code == flaminio_metaclient::Code::ResourceExhausted {
                            rt.members.refuse_full(chunk, node);
                        } else {
                            rt.members.refuse(&[chunk]);
                        }
                        eprintln!(
                            "flaminio-node: {volume}: ReplaceReplicaStore failed: {code:?}: {message}"
                        );
                    }
                    _ => {}
                }
                self.drain(now, &volume);
            }
            MetaWait::ReplaceDrop {
                volume,
                generation,
                chunks,
            } => {
                let Some(rt) = self
                    .targets
                    .get_mut(&volume)
                    .filter(|rt| rt.generation == generation)
                else {
                    return;
                };
                rt.replace_busy = false;
                if !matches!(&answer, Answer::ChangeIsr(r) if r.applied) {
                    rt.members.refuse(&chunks);
                }
                let Answer::ChangeIsr(r) = answer else {
                    self.drain(now, &volume);
                    return;
                };
                if r.epoch > rt.view.epoch {
                    self.drain(now, &volume);
                    return;
                }
                if r.applied
                    && valid_isr_indices(&chunks, rt.view.chunks.len())
                    && r.chunks.len() == chunks.len()
                    && rt.valid_chunks(&r.chunks)
                    && r.epoch == rt.view.epoch
                {
                    for (&c, m) in chunks.iter().zip(&r.chunks) {
                        rt.merge_chunk(c as usize, m);
                    }
                }
                self.close_stale_role_sessions(now, &volume);
                self.drain(now, &volume);
            }
            MetaWait::ListMaintenance => self.on_maintenance_list(answer),
            // The answer to a call that was given up: its place is another's now.
            MetaWait::MaintenanceView {
                volume, attempt, ..
            }
            | MetaWait::StartMaintenance { volume, attempt }
                if self.maintainer.attempt(&volume) != Some(attempt) => {}
            MetaWait::MaintenanceView { volume, page, .. } => {
                self.on_maintenance_view(volume, page, answer)
            }
            MetaWait::StartMaintenance { volume, .. } => {
                self.on_maintenance_started(volume, answer)
            }
            MetaWait::EndMaintenance { volume, attempt } => {
                self.maintainer.on_end_answered(&volume, attempt);
                if let Answer::Failed { code, message } = answer {
                    eprintln!(
                        "flaminio-node: {volume}: ending the maintenance failed: {code:?}: {message}"
                    );
                }
            }
            MetaWait::Nodes { volume, generation } => {
                if self
                    .targets
                    .get(&volume)
                    .is_none_or(|rt| rt.generation != generation)
                {
                    return;
                }
                let Answer::ListNodes(r) = answer else { return };
                self.remember_nodes(&r.nodes);
                let Some(rt) = self
                    .targets
                    .get_mut(&volume)
                    .filter(|rt| rt.generation == generation)
                else {
                    return;
                };
                for (i, name) in rt.nodes.iter().enumerate() {
                    if rt.addrs[i].is_none()
                        && let Some(n) = r.nodes.iter().find(|n| &n.id == name)
                    {
                        rt.addrs[i] = n.address.parse().ok();
                    }
                }
                if rt.identity {
                    self.close_stale_role_sessions(now, &volume);
                    self.drain(now, &volume);
                }
            }
        }
    }

    fn apply_refresh(
        &mut self,
        now: Instant,
        us: u64,
        volume: &str,
        generation: u64,
        sm_req: u64,
        v: pb::Volume,
    ) {
        let Some(rt) = self
            .targets
            .get_mut(volume)
            .filter(|rt| rt.generation == generation && rt.sm.accepts_meta_reply(sm_req))
        else {
            return;
        };
        if v.epoch > rt.view.epoch {
            let mut view = rt.view.clone();
            view.epoch = v.epoch;
            rt.sm
                .on_meta(us, sm_req, &MetaReply::Applied { vol: 0, view });
            self.drain(now, volume);
            return;
        }
        if !rt.valid_refresh(volume, &v) {
            return;
        }
        if v.epoch == rt.view.epoch {
            rt.members.retry_refused();
            // Chunks added since the attach are the next target's: no name of theirs enters here.
            let attached = rt.view.chunks.len();
            for (i, new) in v.chunks.iter().take(attached).enumerate() {
                rt.merge_chunk(i, new);
            }
        }
        let mut view = rt.view.clone();
        view.epoch = v.epoch;
        if rt.missing_addrs() || rt.identity {
            self.meta_call(
                Call::ListNodes(pb::ListNodesRequest {}),
                MetaWait::Nodes {
                    volume: volume.to_string(),
                    generation,
                },
            );
        }
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        rt.sm
            .on_meta(us, sm_req, &MetaReply::Applied { vol: 0, view });
        self.refresh_pending_initial(now, volume);
        self.close_stale_role_sessions(now, volume);
        self.drain(now, volume);
    }

    fn refresh_pending_initial(&mut self, now: Instant, volume: &str) {
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        if !rt.identity {
            return;
        }
        let mut changed = false;
        for (i, chunk) in rt.members.rows().iter().enumerate() {
            let count = chunk.pending_initial;
            if rt.sm.pending_initial(i as u32) != count {
                changed = true;
            }
            rt.sm.set_pending_initial(i as u32, count);
        }
        if !changed {
            return;
        }
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        let nodes: Vec<NodeId> = self
            .targets
            .get(volume)
            .map(|rt| rt.sessions.keys().copied().collect())
            .unwrap_or_default();
        for node in nodes {
            if let Some(sess) = self
                .targets
                .get(volume)
                .and_then(|rt| rt.sessions.get(&node).cloned())
            {
                self.end_local_session(volume, &sess);
            }
            if let Some(Sess::Remote { key, .. }) = self
                .targets
                .get(volume)
                .and_then(|rt| rt.sessions.get(&node).cloned())
            {
                self.keys.remove(&key);
                self.net.send(NetCommand::Close { key });
            }
            if let Some(rt) = self.targets.get_mut(volume) {
                rt.sessions.remove(&node);
                rt.sm.rehello(us, node);
            }
        }
        self.drain(now, volume);
    }

    fn prepare_target(
        &mut self,
        _now: Instant,
        volume: &str,
        a: Attaching,
    ) -> Result<TargetRt, String> {
        let v = a.volume.ok_or("no such volume")?;
        let geometry = validate_volume(volume, &v)?;
        if v.target != self.cfg.node {
            return Err(format!(
                "the volume's target is {:?}, not this node",
                v.target
            ));
        }
        // The local replica takes the volume's first epoch from the token, so the token must be
        // this attach's: epochs of different volumes of a name never overlap, so the epoch fixes
        // the volume (docs/issues/30, S6). The opaque proof verified both signatures.
        if !a.proof.is_current(&self.nonce, a.authority.purpose())
            || !a.authority.matches_proof(&a.proof)
            || !a.proof.matches_target(volume, &self.cfg.node, v.epoch)
        {
            return Err(format!(
                "epoch: handoff is for epoch {} on {}; current metadata epoch {} requires a matching current-process agent/admin Attach",
                a.proof.claims().epoch,
                a.proof.claims().node,
                v.epoch
            ));
        }
        let claims = a.proof.claims();
        match (a.kind, hold(&v) == Hold::Maintenance) {
            // The token of a maintenance that ended passes too: accepted (docs/issues/17,
            // decisions, item 25).
            (Kind::Client, false) => a.authority.admit(&v, claims.first_epoch)?,
            // Whatever its use is: a maintenance target serves no client.
            (Kind::Maintenance, true) => {
                validate_use(&v, claims.first_epoch)?;
            }
            (Kind::Client, true) => {
                return Err("epoch: a maintenance epoch starts no device".into());
            }
            (Kind::Maintenance, false) => {
                return Err("epoch: the record is not a maintenance record".into());
            }
        }
        if claims.legacy_incarnation != volume_lid(&v)
            || (claims.first_epoch == 0) != (v.first_epoch == 0 && v.identity_schema == 2)
        {
            return Err(
                "handoff legacy incarnation does not match the current metadata header".into(),
            );
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            v.epoch,
            self.run_marks.get(volume).copied().unwrap_or(0),
            0,
        ) {
            return Err(
                "epoch: at or below the volume's durable run mark; obtain a new-epoch Attach handoff".into(),
            );
        }
        if !flaminio_repl::admission::target_epoch_allowed(
            v.epoch,
            0,
            self.service.volume_fence(volume),
        ) {
            return Err("epoch: at or below the local replica's durable fence".into());
        }
        // Validated record/member caps bound this map to 1 + N*(R+1), below u32::MAX.
        let mut nodes: Vec<String> = Vec::new();
        let id = |name: &str, nodes: &mut Vec<String>| -> NodeId {
            match nodes.iter().position(|n| n == name) {
                Some(i) => i as NodeId,
                None => {
                    nodes.push(name.to_string());
                    (nodes.len() - 1) as NodeId
                }
            }
        };
        let local = id(&self.cfg.node, &mut nodes);
        let mut chunks = Vec::with_capacity(v.chunks.len());
        for c in &v.chunks {
            let Some((replicas, isr, moving_from, moving_to)) = chunk_membership(c) else {
                return Err("invalid replica, ISR or move membership in metadata".into());
            };
            chunks.push(ChunkMeta {
                replicas: replicas.iter().map(|r| id(r, &mut nodes)).collect(),
                isr: isr.iter().map(|r| id(r, &mut nodes)).collect(),
                isr_ver: c.isr_ver,
                moving: (!moving_from.is_empty()
                    && c.move_kind != pb::MoveKind::Replacement as i32)
                    .then(|| (id(&moving_from, &mut nodes), id(&moving_to, &mut nodes))),
            });
        }
        let all = a.nodes.unwrap_or_default();
        let addrs = nodes
            .iter()
            .map(|n| {
                all.iter()
                    .find(|x| &x.id == n)
                    .and_then(|x| x.address.parse().ok())
            })
            .collect();
        let view = VolumeMeta {
            epoch: v.epoch,
            target: Some(local),
            hold: hold(&v),
            min_isr: v.min_isr as usize,
            blocks_per_chunk: geometry.blocks_per_chunk,
            chunks,
        };
        let sample = self
            .sample()
            .ok_or("clock quarantined; operator restart required")?;
        let us = sample.elapsed_us();
        self.clock.admit(sample).map_err(|e| e.to_string())?;
        let mut sm = Target::new(local, 0, &view, self.cfg.timing, self.cfg.max_io, us);
        if let Some(latency) = self.cfg.latency {
            sm.set_latency(latency)?;
        }
        let identity = v.identity_schema == 2;
        if identity {
            for (i, chunk) in v.chunks.iter().enumerate() {
                sm.set_pending_initial(i as u32, chunk.initial_pending_refs.len() as u32);
            }
        }
        let qos = match &v.qos {
            Some(q) if a.kind == Kind::Client => {
                let policy = Policy {
                    iops: q.iops,
                    bytes_per_second: q.bytes_per_second,
                    burst_iops: q.burst_iops,
                    burst_bytes: q.burst_bytes,
                };
                let checked = policy.check();
                checked.map_err(|rule| format!("unusable QoS policy: {rule}"))?;
                policy.limited().then(|| Gate::new(&policy, us))
            }
            // A maintenance target serves no client.
            _ => None,
        };
        let mut rt = TargetRt {
            sm,
            view,
            generation: a.generation,
            kind: a.kind,
            token: a.proof.capability().to_vec(),
            authority: a.authority,
            first_epoch: claims.first_epoch,
            legacy_incarnation: claims.legacy_incarnation,
            paged: v.paged_legacy,
            page: None,
            members: Membership::default(),
            identity,
            replace_busy: false,
            size: v.size_bytes,
            chunk_size: v.chunk_bytes,
            replica_count: v.replicas as usize,
            nodes,
            addrs,
            local,
            sessions: BTreeMap::new(),
            hello_retries: BTreeMap::new(),
            ops: BTreeMap::new(),
            subs: BTreeMap::new(),
            reads: BTreeMap::new(),
            deposed_reported: false,
            gone: false,
            suspected: BTreeMap::new(),
            qos,
        };
        if identity {
            let rows = v.chunks.iter().map(|c| rt.row(c)).collect();
            rt.members = Membership::new(rows);
            rt.withhold(&self.peer_stores);
        }
        Ok(rt)
    }

    fn submit(&mut self, now: Instant, volume: &str, generation: u64, op: u64, io: Io) {
        let Some(sample) = self.sample() else {
            // This operation is not in rt.ops yet, so invalidation cannot complete it.
            self.out.push(Output::Done {
                generation,
                op,
                result: Err(IoError::ClockQuarantined),
                permit: None,
            });
            return;
        };
        let us = sample.elapsed_us();
        let Some(rt) = self
            .targets
            .get_mut(volume)
            .filter(|rt| rt.generation == generation && rt.kind == Kind::Client)
        else {
            self.out.push(Output::Done {
                generation,
                op,
                result: Err(IoError::NotAttached),
                permit: None,
            });
            return;
        };
        let (offset, len) = io.range();
        let b = BLOCK as u64;
        if len == 0
            || !offset.is_multiple_of(b)
            || !len.is_multiple_of(b)
            || offset.checked_add(len).is_none_or(|e| e > rt.size)
        {
            self.out.push(Output::Done {
                generation,
                op,
                result: Err(IoError::Invalid),
                permit: None,
            });
            return;
        }
        let (op, io) = match &mut rt.qos {
            None => (op, io),
            Some(gate) => match gate.offer(us, len, (op, io)) {
                Some(admitted) => admitted,
                None => {
                    self.held.insert(volume.to_string());
                    return;
                }
            },
        };
        Self::start_io(rt, &mut self.next_sub, us, op, io);
        self.drain(now, volume);
    }

    /// Gives the target a valid request that the limits admitted, split at chunk boundaries. The
    /// caller drains the target.
    fn start_io(rt: &mut TargetRt, next_sub: &mut u64, us: u64, op: u64, io: Io) {
        let b = BLOCK as u64;
        let (offset, len) = io.range();
        let mut pieces = Vec::new();
        let mut off = offset;
        while off < offset + len {
            let chunk = (off / rt.chunk_size) as u32;
            let within = off % rt.chunk_size;
            let n = (rt.chunk_size - within).min(offset + len - off);
            pieces.push((
                chunk,
                Extent::new((within / b) as u32, (n / b) as u32),
                (off - offset) as usize,
                n as usize,
            ));
            off += n;
        }
        rt.ops.insert(
            op,
            ClientOp {
                chunks: pieces.iter().map(|(chunk, ..)| *chunk).collect(),
                pending: pieces.len(),
                failed: None,
                read: matches!(io, Io::Read { .. }).then(|| vec![0u8; len as usize]),
                direct: matches!(io, Io::ReadDirect { .. }),
            },
        );
        for (chunk, ext, at, n) in pieces {
            let sub = *next_sub;
            *next_sub += 1;
            rt.subs.insert(sub, (op, at, n));
            let kind = match &io {
                Io::Read { .. } | Io::ReadDirect { .. } => Op::Read { chunk, ext },
                Io::Write { data, .. } => Op::Write {
                    chunk,
                    ext,
                    data: Payload::Bytes(data.slice(at..at + n)),
                },
            };
            rt.sm.submit(us, sub, kind);
        }
    }

    /// Routes a target's outputs. Not reentrant: routing can produce replies that make the
    /// same or another target output more, and those wait for the current outputs to be
    /// routed, so every session's messages leave in the order the target produced them.
    fn drain(&mut self, now: Instant, volume: &str) {
        self.pending_drain.insert(volume.to_string());
        if self.draining {
            return;
        }
        self.draining = true;
        while let Some(v) = self.pending_drain.pop_first() {
            self.drain_one(now, &v);
        }
        self.draining = false;
    }

    fn drain_one(&mut self, now: Instant, volume: &str) {
        if self.sample().is_none() {
            return;
        }
        self.fail_store_targets();
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        let epoch = rt.sm.epoch();
        for e in rt.sm.take_events() {
            if let Event::Suspect { node, reason, .. } = e
                && !rt.log_suspect(now, node, reason)
            {
                continue;
            }
            let name = |node: NodeId| rt.nodes.get(node as usize).map_or("?", String::as_str);
            match e {
                Event::SessionFailed { node, reason } => {
                    let name = name(node);
                    eprintln!("flaminio-node: {volume}: session to {name} failed: {reason}");
                }
                Event::ResyncSummary(s) => {
                    (self.log)(&resync_summary_line(volume, name(s.node), &s));
                }
                Event::LatencyJudgement(j) => {
                    (self.log)(&latency_line(volume, name(j.node), epoch, &j));
                }
                Event::Adopted {
                    node,
                    chunk,
                    record,
                } => {
                    (self.log)(&format!(
                        "flaminio-node: {volume}: chunk {chunk}: {} says that it no longer \
                         holds it: adopted its drop at version {}, to be confirmed",
                        name(node),
                        record.isr_ver
                    ));
                }
                Event::Suspect {
                    node,
                    chunk,
                    reason,
                } => {
                    (self.log)(&format!(
                        "flaminio-node: {volume}: chunk {chunk}: {}: {reason}",
                        name(node)
                    ));
                }
            }
        }
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        let generation = rt.generation;
        let outs = rt.sm.take_output();
        for o in outs {
            if self.sample().is_none() {
                return;
            }
            self.fail_store_targets();
            if !self
                .targets
                .get(volume)
                .is_some_and(|rt| rt.generation == generation)
            {
                return;
            }
            match o {
                TOut::Send { to, msg } => self.send_from_target(now, volume, to, msg),
                TOut::Meta {
                    req,
                    body: MetaRequest::Get { .. },
                } => {
                    let paged = self.targets.get(volume).is_some_and(|rt| rt.paged);
                    if paged {
                        let rt = self.targets.get(volume).expect("target");
                        let lid = if rt.first_epoch == 0 {
                            rt.legacy_incarnation.to_vec()
                        } else {
                            Vec::new()
                        };
                        self.meta_call(
                            Call::ReadIdentityVolumePage(page_request(
                                volume,
                                rt.first_epoch,
                                &lid,
                                0,
                                0,
                                0,
                            )),
                            MetaWait::RefreshPage {
                                volume: volume.to_string(),
                                generation,
                                sm_req: req,
                            },
                        );
                    } else {
                        self.meta_call(
                            Call::GetVolume(get_volume(volume)),
                            MetaWait::Refresh {
                                volume: volume.to_string(),
                                generation,
                                sm_req: req,
                            },
                        );
                    }
                }
                TOut::Meta { req, body } => {
                    let MetaRequest::ChangeIsr { epoch, changes, .. } = body else {
                        continue;
                    };
                    if changes.is_empty() || changes.len() > MAX_CHANGES_PER_REQUEST {
                        // Keep a producer regression from forwarding an unsupported RPC.
                        // The core retains its pending work and retries after its timeout.
                        continue;
                    }
                    let rt = self.targets.get_mut(volume).expect("target");
                    let chunks: Vec<u32> = changes.iter().map(|c| c.chunk).collect();
                    if !valid_isr_indices(&chunks, rt.view.chunks.len()) {
                        continue;
                    }
                    let names = |s: &std::collections::BTreeSet<NodeId>| -> Vec<String> {
                        s.iter().map(|n| rt.nodes[*n as usize].clone()).collect()
                    };
                    let mut summary: BTreeMap<Vec<String>, usize> = BTreeMap::new();
                    for c in &changes {
                        *summary.entry(names(&c.new_isr)).or_default() += 1;
                    }
                    for (isr, n) in summary {
                        eprintln!(
                            "flaminio-node: {volume}: proposing ISR {} for {n} chunks",
                            isr.join("+")
                        );
                    }
                    let mut chunks = chunks;
                    let call = if rt.identity {
                        let stores = observed(&rt.nodes, &self.peer_stores);
                        let named = rt
                            .members
                            .name_changes(&changes, |n| stores(n).map(|(store, _)| store));
                        if named.is_empty() {
                            continue;
                        }
                        chunks = named.iter().map(|c| c.chunk).collect();
                        let proposals = rt.members.proposals(epoch, &named);
                        rt.sm.proposed(req, proposals);
                        pb::ChangeIsrRequest {
                            volume: volume.to_string(),
                            epoch,
                            changes: named.into_iter().map(|c| change_pb(&rt.nodes, c)).collect(),
                        }
                    } else {
                        pb::ChangeIsrRequest {
                            volume: volume.to_string(),
                            epoch,
                            changes: changes
                                .iter()
                                .map(|c| pb::IsrChange {
                                    chunk: c.chunk,
                                    expected_ver: c.expected_ver,
                                    new_isr: names(&c.new_isr),
                                    change_replicas: c.new_replicas.is_some(),
                                    new_replicas: c
                                        .new_replicas
                                        .iter()
                                        .flatten()
                                        .map(|n| rt.nodes[*n as usize].clone())
                                        .collect(),
                                    ..Default::default()
                                })
                                .collect(),
                        }
                    };
                    self.meta_call(
                        Call::ChangeIsr(call),
                        MetaWait::Isr {
                            volume: volume.to_string(),
                            generation,
                            sm_req: req,
                            chunks,
                        },
                    );
                }
                TOut::Done { op: sub, result } => self.sub_done(volume, sub, result),
            }
        }
        self.drive_replacement(volume);
        self.fail_store_targets();
        let deposed = self.targets.get(volume).and_then(|rt| {
            (rt.sm.is_deposed() && !rt.deposed_reported).then(|| {
                (
                    rt.generation,
                    rt.sessions.values().cloned().collect::<Vec<_>>(),
                )
            })
        });
        if let Some(rt) = self.targets.get(volume)
            && deposed.is_some()
            && rt.kind == Kind::Maintenance
        {
            let why = if rt.gone { End::Gone } else { End::Deposed };
            self.end_maintenance(volume, rt.generation, why, end_text(why));
            return;
        }
        if let Some((generation, sessions)) = deposed {
            if let Some(rt) = self.targets.get_mut(volume) {
                rt.deposed_reported = true;
            }
            self.cancel_local_hellos(volume);
            for sess in &sessions {
                self.end_local_session(volume, sess);
                if let Sess::Remote { key, .. } = sess {
                    self.net.send(NetCommand::Close { key: *key });
                }
            }
            let ended = self.targets.remove(volume);
            for op in ended.map(|mut rt| rt.unanswered()).unwrap_or_default() {
                self.out.push(Output::Done {
                    generation,
                    op,
                    result: Err(IoError::Deposed),
                    permit: None,
                });
            }
            self.out.push(Output::Deposed {
                volume: volume.to_string(),
                generation,
            });
            self.pending_attached.remove(volume);
        }
    }

    /// Observe the store's actual terminal state, never a session refusal or timeout. Keep
    /// commits/staged data owned by the service: submitted buffers still await their CQEs.
    /// The driver handles the lifecycle outputs and stops devices outside the engine lock.
    fn fail_store_targets(&mut self) {
        if !self.service.store().is_poisoned() {
            return;
        }
        // Do not publish an attach/mark produced earlier in this batch after the store failed.
        // A running target below receives the same stopping lifecycle as a failed device.
        self.out.retain(|output| {
            !matches!(output, Output::Attached { generation, .. } | Output::MarkEpoch { generation, .. }
                if !self.maintaining.contains(generation))
        });
        for (volume, attach) in std::mem::take(&mut self.attaching) {
            let (generation, epoch) = (attach.generation, attach.proof.claims().epoch);
            let why = IoError::StoreFailed.to_string();
            self.refuse(volume, generation, attach.kind, epoch, &why);
        }
        for (volume, rt) in std::mem::take(&mut self.prepared) {
            let why = IoError::StoreFailed.to_string();
            self.refuse(volume, rt.generation, rt.kind, rt.view.epoch, &why);
        }
        let unpublished = std::mem::take(&mut self.pending_attached);
        for (volume, (generation, _, _)) in &unpublished {
            self.out.push(Output::AttachFailed {
                volume: volume.clone(),
                generation: *generation,
                why: IoError::StoreFailed.to_string(),
            });
        }
        let targets: Vec<_> = self
            .targets
            .iter()
            .map(|(volume, rt)| (volume.clone(), rt.generation, rt.kind))
            .collect();
        for (volume, generation, kind) in targets {
            if kind == Kind::Maintenance {
                let why = IoError::StoreFailed.to_string();
                self.end_maintenance(&volume, generation, End::Detached, &why);
                continue;
            }
            eprintln!("flaminio-node: {volume}: {}", IoError::StoreFailed);
            self.remove_target(&volume, generation, IoError::StoreFailed);
            if !unpublished.contains_key(&volume) {
                self.out.push(Output::TargetFailed { volume, generation });
            }
        }
    }

    fn detach(&mut self, volume: &str, generation: u64) {
        if self.maintenance_epoch(volume, generation).is_some() {
            self.end_maintenance(volume, generation, End::Detached, "detached");
            return;
        }
        // An attach still waiting for the metadata service ends too: its answers are ignored.
        self.remove_target(volume, generation, IoError::NotAttached);
        // Every read-only frontend of the generation stops with it.
        for stop in self
            .readonly
            .remove(&generation)
            .into_iter()
            .flat_map(|f| f.into_values())
        {
            let _ = stop.send(());
        }
        self.out.push(Output::Detached {
            volume: volume.to_string(),
            generation,
        });
    }

    fn remove_target(&mut self, volume: &str, generation: u64, error: IoError) {
        if self
            .attaching
            .get(volume)
            .is_some_and(|a| a.generation == generation)
        {
            self.attaching.remove(volume);
        }
        if self
            .prepared
            .get(volume)
            .is_some_and(|rt| rt.generation == generation)
        {
            self.prepared.remove(volume);
        }
        if self
            .pending_attached
            .get(volume)
            .is_some_and(|(g, _, _)| *g == generation)
        {
            self.pending_attached.remove(volume);
        }
        if self
            .targets
            .get(volume)
            .is_some_and(|rt| rt.generation == generation)
        {
            self.cancel_local_hellos(volume);
            let mut rt = self.targets.remove(volume).expect("target");
            for s in rt.sessions.values() {
                self.end_local_session(volume, s);
                if let Sess::Remote { key, .. } = s {
                    self.net.send(NetCommand::Close { key: *key });
                }
            }
            for op in rt.unanswered() {
                self.out.push(Output::Done {
                    generation,
                    op,
                    result: Err(error.clone()),
                    permit: None,
                });
            }
            self.keys.retain(|_, (v, _, _)| v != volume);
            self.local_reads
                .retain(|_, p| p.volume != volume || p.generation != generation);
        }
    }

    /// The one answer to an attach that starts no target.
    fn refuse(&mut self, volume: String, generation: u64, kind: Kind, epoch: u64, why: &str) {
        match kind {
            Kind::Client => self.out.push(Output::AttachFailed {
                volume,
                generation,
                why: why.into(),
            }),
            Kind::Maintenance => {
                self.maintenance_ended(volume, generation, epoch, End::StartFailed, why)
            }
        }
    }

    fn fail_attach(&mut self, volume: String, why: &str) {
        if let Some(a) = self.attaching.remove(&volume) {
            self.refuse(volume, a.generation, a.kind, a.proof.claims().epoch, why);
        }
    }

    /// The metadata service has no such volume: its target ends, as a deposed one does.
    fn volume_gone(&mut self, now: Instant, us: u64, volume: &str, sm_req: u64) {
        if let Some(rt) = self.targets.get_mut(volume) {
            rt.gone = true;
            rt.sm.on_meta(us, sm_req, &MetaReply::NotFound { vol: 0 });
            self.drain(now, volume);
        }
    }

    // --- Maintenance targets (docs/issues/17) ------------------------------------------------

    /// This node's maintenance targets, to read.
    pub fn maintenance(&self) -> &Maintainer<String> {
        &self.maintainer
    }

    fn maintenance_turn(&mut self, now: Instant) {
        if self.cfg.max_maintenance == 0
            || self.maintenance_busy
            || now < self.next_maintenance
            || self.service.store_generation() == 0
        {
            return;
        }
        self.next_maintenance = now + MAINTENANCE_SCAN;
        self.maintenance_busy = true;
        self.meta_call(
            Call::ListMaintenance(pb::ListMaintenanceRequest {
                node: self.cfg.node.clone(),
            }),
            MetaWait::ListMaintenance,
        );
    }

    fn on_maintenance_list(&mut self, answer: Answer) {
        self.maintenance_busy = false;
        let entries = match answer {
            Answer::ListMaintenance(r) => r.entries,
            Answer::Failed { code, message } => {
                let older = code == flaminio_metaclient::Code::Unimplemented;
                if !older || !std::mem::replace(&mut self.maintenance_unknown, true) {
                    eprintln!("flaminio-node: maintenance list failed: {code:?}: {message}");
                }
                return;
            }
            _ => return,
        };
        if entries.len() > MAX_LISTED {
            // Cut by the `Maintainer`, which knows whose turn it is, and not here by name.
            eprintln!(
                "flaminio-node: maintenance list: {} volumes, more than {MAX_LISTED}: the others \
                 wait for a later list",
                entries.len()
            );
        }
        let mut list = Vec::with_capacity(entries.len());
        let mut invalid = 0;
        for e in entries {
            // Listed names reach log lines, the control socket and the run marks' path.
            if !valid_node_name(&e.volume) {
                invalid += 1;
                continue;
            }
            self.maintainer
                .busy(e.volume.clone(), self.occupied(&e.volume));
            list.push((e.volume, e.epoch));
        }
        if invalid > 0 {
            eprintln!("flaminio-node: maintenance list: {invalid} invalid volume ids");
        }
        let Some(sample) = self.sample() else {
            return;
        };
        self.maintainer.on_list(sample.elapsed_us(), &list);
        self.drive_maintenance(None);
    }

    /// No maintenance target of the volume can start: it has a target or an attach here, or is
    /// being deleted, or the store has failed.
    fn occupied(&self, volume: &str) -> bool {
        self.service.store().is_poisoned()
            || self.targets.contains_key(volume)
            || self.attaching.contains_key(volume)
            || self.prepared.contains_key(volume)
            || self.pending_delete.contains(volume)
    }

    /// Only a volume that does not exist is reported as such: any other failure is a failed call.
    fn on_maintenance_view(
        &mut self,
        volume: String,
        page: Option<Box<PageAssembly>>,
        answer: Answer,
    ) {
        let record = match (answer, page) {
            (Answer::GetVolume(r), None) => match r.volume {
                Some(v) => Some(v),
                None => return self.maintenance_call_failed(volume, "no volume in the answer"),
            },
            (Answer::ReadIdentityVolumePage(r), Some(mut page)) => {
                if page.chunks.is_empty()
                    && let Some(header) = &r.header
                {
                    // No token names the incarnation yet: the first page does.
                    page.first_epoch = header.first_epoch;
                    page.lid = header.legacy_incarnation.clone();
                }
                match apply_page(&mut page, r) {
                    Ok(true) => Some(page.header),
                    Ok(false) => return self.read_maintenance_page(volume, page),
                    Err(why) => return self.maintenance_call_failed(volume, &why),
                }
            }
            (
                Answer::Failed {
                    code: flaminio_metaclient::Code::NotFound,
                    ..
                },
                _,
            ) => None,
            (Answer::Failed { message, .. }, None) if message.contains("paged") => {
                let page = Box::new(PageAssembly {
                    header: pb::Volume {
                        id: volume.clone(),
                        ..Default::default()
                    },
                    chunks: Vec::new(),
                    header_revision: 0,
                    gate_revision: 0,
                    next_chunk: 0,
                    first_epoch: 0,
                    lid: Vec::new(),
                });
                return self.read_maintenance_page(volume, page);
            }
            (Answer::Failed { code, message }, _) => {
                return self.maintenance_call_failed(volume, &format!("{code:?}: {message}"));
            }
            _ => return self.maintenance_call_failed(volume, "unexpected answer"),
        };
        if let Some(v) = &record
            && let Err(why) = validate_volume(&volume, v)
        {
            return self.maintenance_call_failed(volume, &why);
        }
        let Some(sample) = self.sample() else {
            return;
        };
        let view = record.map(|v| maintenance_view(&self.cfg.node, &v));
        self.maintainer.busy(volume.clone(), self.occupied(&volume));
        self.maintainer
            .on_view(sample.elapsed_us(), volume, view.as_ref());
        self.drive_maintenance(None);
    }

    /// A read or a start failed: the [`Maintainer`] gives its place to the next volume.
    fn maintenance_call_failed(&mut self, volume: String, why: &str) {
        eprintln!("flaminio-node: {volume}: maintenance: {why}");
        let Some(sample) = self.sample() else {
            return;
        };
        self.maintainer.on_failed(sample.elapsed_us(), &volume);
        self.drive_maintenance(None);
    }

    fn read_maintenance_page(&mut self, volume: String, page: Box<PageAssembly>) {
        let Some(sample) = self.sample() else {
            return;
        };
        self.maintainer.on_page(sample.elapsed_us(), &volume);
        let attempt = self.maintainer.attempt(&volume).unwrap_or(0);
        self.meta_call(
            Call::ReadIdentityVolumePage(page_request(
                &volume,
                page.first_epoch,
                &page.lid,
                page.next_chunk,
                page.header_revision,
                page.gate_revision,
            )),
            MetaWait::MaintenanceView {
                volume,
                attempt,
                page: Some(page),
            },
        );
    }

    /// A start that failed may have taken its epoch: a later listing shows it, and the
    /// [`Maintainer`] ends it.
    fn on_maintenance_started(&mut self, volume: String, answer: Answer) {
        match answer {
            Answer::StartMaintenance(r) => {
                let Some(v) = r.volume.filter(|v| v.id == volume) else {
                    return self.maintenance_call_failed(volume, "started another volume");
                };
                self.maintainer
                    .on_started(volume, &maintenance_view(&self.cfg.node, &v));
                self.drive_maintenance(Some((r.token, r.target_handoff)));
            }
            Answer::Failed { code, message } => {
                self.maintenance_call_failed(volume, &format!("start: {code:?}: {message}"));
            }
            _ => self.maintenance_call_failed(volume, "unexpected answer to a start"),
        }
    }

    /// Carries out what the [`Maintainer`] decided. `grant` is the token and handoff of the start
    /// it was just told of.
    fn drive_maintenance(&mut self, mut grant: Option<(Vec<u8>, Vec<u8>)>) {
        for o in self.maintainer.take_output() {
            let node = self.cfg.node.clone();
            match o {
                MOut::Get(volume) => self.meta_call(
                    Call::GetVolume(get_volume(&volume)),
                    MetaWait::MaintenanceView {
                        attempt: self.maintainer.attempt(&volume).unwrap_or(0),
                        volume,
                        page: None,
                    },
                ),
                MOut::StartMaintenance(volume) => self.meta_call(
                    Call::StartMaintenance(pb::StartMaintenanceRequest {
                        volume: volume.clone(),
                        node,
                        target_nonce: self.nonce.to_vec(),
                    }),
                    MetaWait::StartMaintenance {
                        attempt: self.maintainer.attempt(&volume).unwrap_or(0),
                        volume,
                    },
                ),
                MOut::EndMaintenance(volume, epoch) => self.meta_call(
                    Call::EndMaintenance(pb::EndMaintenanceRequest {
                        volume: volume.clone(),
                        node,
                        epoch,
                    }),
                    MetaWait::EndMaintenance {
                        attempt: self.maintainer.end_attempt(&volume).unwrap_or(0),
                        volume,
                    },
                ),
                MOut::Start { vol, view } => {
                    let (token, handoff) = grant.take().unwrap_or_default();
                    self.out.push(Output::Maintain {
                        volume: vol,
                        epoch: view.epoch,
                        token: Secret(token),
                        handoff: Secret(handoff),
                    });
                }
                // Given again at the next view, if its target does not run yet, or still has a
                // move that the record had no longer.
                MOut::End { vol, why } => {
                    if let Some(rt) = self.targets.get(&vol)
                        && (why != End::NoWork || !rt.has_work())
                    {
                        self.end_maintenance(&vol, rt.generation, why, end_text(why));
                    }
                }
            }
        }
    }

    /// The epoch of a maintenance generation that lives, and whether its target runs.
    fn maintenance_epoch(&self, volume: &str, generation: u64) -> Option<(u64, bool)> {
        let ours = |g: u64, kind: Kind| g == generation && kind == Kind::Maintenance;
        let target = |rts: &BTreeMap<String, TargetRt>| {
            rts.get(volume)
                .filter(|rt| ours(rt.generation, rt.kind))
                .map(|rt| rt.view.epoch)
        };
        if let Some(epoch) = target(&self.targets) {
            return Some((epoch, true));
        }
        target(&self.prepared)
            .or_else(|| {
                (self.attaching.get(volume))
                    .filter(|a| ours(a.generation, a.kind))
                    .map(|a| a.proof.claims().epoch)
            })
            .map(|epoch| (epoch, false))
    }

    /// Ends a maintenance generation, if it lives. One whose target never ran is a failed start,
    /// whatever ended it.
    fn end_maintenance(&mut self, volume: &str, generation: u64, why: End, text: &str) {
        let Some((epoch, ran)) = self.maintenance_epoch(volume, generation) else {
            return;
        };
        self.remove_target(volume, generation, IoError::NotAttached);
        let why = if ran { why } else { End::StartFailed };
        self.maintenance_ended(volume.to_string(), generation, epoch, why, text);
    }

    /// The last word on a maintenance generation, which the engine holds no more: the
    /// [`Maintainer`] knows of its end before the driver takes `Detached`.
    fn maintenance_ended(
        &mut self,
        volume: String,
        generation: u64,
        epoch: u64,
        why: End,
        text: &str,
    ) {
        let what = if why == End::StartFailed {
            "start failed"
        } else {
            "target ended"
        };
        eprintln!("flaminio-node: {volume}: maintenance {what} at epoch {epoch}: {text}");
        // Without a clock nothing starts again, so no back-off matters.
        let now = self.sample().map_or(0, |s| s.elapsed_us());
        self.maintainer.on_ended(now, volume.clone(), epoch, why);
        self.maintaining.insert(generation);
        self.out.push(Output::Detached { volume, generation });
        self.drive_maintenance(None);
    }

    fn maintain_failed(&mut self, volume: String, epoch: u64) {
        let now = self.sample().map_or(0, |s| s.elapsed_us());
        self.maintainer
            .on_ended(now, volume, epoch, End::StartFailed);
        self.drive_maintenance(None);
    }

    fn sub_done(&mut self, volume: &str, sub: u64, result: OpResult<Payload>) {
        let Some(sample) = self.sample() else {
            return;
        };
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        let Some((op, at, n)) = rt.subs.remove(&sub) else {
            return;
        };
        let Some(c) = rt.ops.get_mut(&op) else { return };
        match result {
            OpResult::Written => {}
            OpResult::Read(p) if p.len() != n => c.failed = Some(IoError::Invalid),
            // Already in the client's buffer.
            OpResult::Read(Payload::Placed(_)) if c.direct => {}
            OpResult::Read(Payload::Bytes(b)) if c.direct => self.out.push(Output::Piece {
                generation: rt.generation,
                clock_generation: sample.generation(),
                op,
                at,
                data: b,
            }),
            OpResult::Read(Payload::Bytes(b)) => match c.read.as_mut() {
                Some(buf) => buf[at..at + n].copy_from_slice(&b),
                None => c.failed = Some(IoError::Invalid),
            },
            OpResult::Read(Payload::Placed(_)) => c.failed = Some(IoError::Invalid),
            OpResult::Failed => c.failed = Some(IoError::Deposed),
            OpResult::Unreadable => c.failed = Some(IoError::Unreadable),
        }
        c.pending -= 1;
        if c.pending == 0 {
            let c = rt.ops.remove(&op).expect("op");
            let result = match c.failed {
                Some(e) => Err(e),
                None => Ok(c.read),
            };
            let mut result = result;
            let permit = if result.is_ok() {
                if rt.sm.revalidate_success(sample.elapsed_us(), &c.chunks) {
                    self.clock.success_permit(sample).ok()
                } else {
                    None
                }
            } else {
                None
            };
            if result.is_ok() && permit.is_none() {
                result = Err(if self.clock.status().is_healthy() {
                    IoError::Deposed
                } else {
                    IoError::ClockQuarantined
                });
            }
            self.out.push(Output::Done {
                generation: rt.generation,
                op,
                result,
                permit,
            });
        }
    }

    fn send_from_target(
        &mut self,
        now: Instant,
        volume: &str,
        to: NodeId,
        msg: ToReplica<Payload>,
    ) {
        let Some(sample) = self.sample() else {
            return;
        };
        let generation = sample.generation();
        let rt = self.targets.get_mut(volume).expect("target");
        if let Request::Read { ext, .. } = &msg.body {
            rt.reads.insert((to, msg.req), ext.len as usize * BLOCK);
        }
        if let Request::Hello { chunks } = msg.body {
            if to == rt.local {
                let first_epoch = rt.first_epoch;
                let legacy_incarnation = rt.legacy_incarnation;
                let size = rt.size;
                let chunk_size = rt.chunk_size;
                let token = rt.token.clone();
                let req = msg.req;
                let epoch = msg.epoch;
                let session = msg.session;
                self.cancel_local_hellos(volume);
                // A Hello fences the store, which settles it: a held group starts first.
                self.settle_local(now);
                if !self.admit() {
                    return;
                }
                let id = self.next_bootstrap_id(0);
                if self
                    .net
                    .admission()
                    .begin_pending(&self.cfg.node, volume)
                    .is_err()
                {
                    eprintln!(
                        "flaminio-node: {volume}: local replica refused the session: pending"
                    );
                    return;
                }
                match self.service.begin_local_hello(
                    id,
                    req,
                    epoch,
                    session,
                    first_epoch,
                    volume,
                    size,
                    chunk_size,
                    &chunks,
                    epoch,
                    first_epoch,
                    legacy_incarnation,
                    &self.cfg.node,
                    &token,
                ) {
                    Ok(actions) => {
                        if let Some(old) = self
                            .targets
                            .get(volume)
                            .and_then(|rt| rt.sessions.get(&rt.local).cloned())
                        {
                            self.end_local_session(volume, &old);
                        }
                        if let Some(rt) = self.targets.get_mut(volume) {
                            let roles = Self::roles_for(rt, rt.local);
                            rt.sessions.insert(
                                rt.local,
                                Sess::Local {
                                    session,
                                    sref: None,
                                    roles,
                                    assignment_bytes: 0,
                                },
                            );
                        }
                        self.pending_hello.insert(
                            id,
                            PendingHello {
                                sink: HelloSink::Local {
                                    volume: volume.to_string(),
                                    session,
                                    req,
                                },
                                volume: volume.to_string(),
                                peer: self.cfg.node.clone(),
                                grant: [0; 32],
                                cursor: 0,
                                grant_bytes: 0,
                                local_pending: true,
                            },
                        );
                        self.drive_bootstrap(now, id, actions, None);
                    }
                    Err(why) => {
                        self.net.admission().end_pending(&self.cfg.node, volume);
                        eprintln!(
                            "flaminio-node: {volume}: local replica refused the session: {why}"
                        );
                    }
                }
                return;
            }
            let Some(addr) = rt.addrs.get(to as usize).copied().flatten() else {
                return; // no address: the request times out
            };
            let key = self.next_key;
            self.next_key += 1;
            let roles = Self::roles_for(rt, to);
            let store = self.peer_stores.get(&rt.nodes[to as usize]);
            if let Some(Sess::Remote { key: old, .. }) = rt.sessions.insert(
                to,
                Sess::Remote {
                    session: msg.session,
                    key,
                    store: store.map_or([0; 16], |&(store, ..)| store),
                    roles,
                },
            ) {
                self.keys.remove(&old);
                self.net.send(NetCommand::Close { key: old });
            }
            self.keys.insert(key, (volume.to_string(), to, msg.session));
            let receiver = rt.nodes[to as usize].clone();
            let Some((uuid, store_generation, _)) = self.peer_stores.get(&receiver).copied() else {
                return;
            };
            if uuid == [0; 16] || store_generation == 0 {
                return;
            }
            let hello = Frame::HelloIdentity {
                version: 4,
                profile: if rt.first_epoch == 0 { 3 } else { 0 },
                mode: 0,
                req: msg.req,
                epoch: msg.epoch,
                session: msg.session,
                first_epoch: rt.first_epoch,
                volume: volume.to_string(),
                receiver_node: receiver,
                expected_device_uuid: uuid,
                expected_store_generation: store_generation,
                token: rt.token.clone(),
                size: rt.size,
                chunk_size: rt.chunk_size,
                chunks,
            };
            self.net.send(NetCommand::Connect {
                generation,
                key,
                addr,
                node: rt.nodes[to as usize].clone(),
                hello: Box::new(hello),
            });
            return;
        }
        // A direct client read from the local replica: admitted by the replica rules here,
        // carried out by the frontend straight into the client's buffer.
        if let Request::Read { chunk, ext } = msg.body
            && to == rt.local
            && let Some(Sess::Local {
                session,
                sref: Some(sref),
                ..
            }) = rt.sessions.get(&to)
            && *session == msg.session
            && let Some(sub) = rt.sm.client_read_of(to, msg.req)
            && let Some(&(op, at, n)) = rt.subs.get(&sub)
            && rt.ops.get(&op).is_some_and(|c| c.direct)
        {
            let sref = *sref;
            // No flush of earlier local requests is needed: the target holds the blocks'
            // lock, so any earlier write to them has completed here already.
            match self.service.admit_read(sref, msg.req, chunk, ext) {
                crate::replica::Admit::Read {
                    key, offset, epoch, ..
                } => {
                    let token = self.next_token;
                    self.next_token += 1;
                    self.local_reads.insert(
                        token,
                        PendingLocal {
                            clock_generation: generation,
                            generation: rt.generation,
                            volume: volume.to_string(),
                            sref,
                            session: msg.session,
                            req: msg.req,
                            key,
                            offset,
                            epoch,
                        },
                    );
                    self.out.push(Output::LocalRead(LocalRead {
                        op,
                        at,
                        len: n,
                        token,
                        generation: rt.generation,
                        clock_generation: generation,
                    }));
                }
                crate::replica::Admit::Reply(Reply::Send(frame)) => {
                    let local = self.targets[volume].local;
                    self.reply_to_target(now, volume, local, msg.session, frame);
                }
                crate::replica::Admit::Reply(Reply::Lookup(lookup)) => {
                    let route = LocalFrom::Target {
                        volume: volume.to_string(),
                        generation: rt.generation,
                        session: msg.session,
                    };
                    self.ask_lookup(now, route, lookup);
                }
                crate::replica::Admit::Reply(_) => {} // the target's timeout handles it
            }
            return;
        }
        let frame = to_frame(&msg);
        match rt.sessions.get(&to) {
            Some(Sess::Local {
                session,
                sref: Some(sref),
                ..
            }) if *session == msg.session => {
                let sref = *sref;
                self.local.push((
                    LocalFrom::Target {
                        volume: volume.to_string(),
                        generation: rt.generation,
                        session: msg.session,
                    },
                    sref,
                    frame,
                ));
            }
            Some(Sess::Remote { session, key, .. }) if *session == msg.session => {
                self.net.send(NetCommand::Send {
                    generation,
                    key: *key,
                    frame,
                });
            }
            _ => {} // no such session any more: the request times out
        }
    }

    fn reply_to_target(
        &mut self,
        _now: Instant,
        volume: &str,
        from: NodeId,
        session: u64,
        frame: Frame,
    ) {
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        let answer = match frame {
            Frame::NotHeld { .. } => rt.not_held(from, session, frame),
            frame => from_frame(frame),
        };
        let Some((req, body)) = answer else {
            return;
        };
        if let Response::Data(p) = &body {
            // Exactly the length asked for, or the reply is dropped.
            match rt.reads.remove(&(from, req)) {
                Some(n) if n == p.len() => {}
                _ => return,
            }
        }
        let m = FromReplica {
            vol: 0,
            epoch: rt.sm.epoch(),
            session,
            req,
            body,
        };
        let pending = rt.sm.hello_pending(from);
        rt.sm.on_reply(us, from, &m);
        // Only a reply the target accepted ends the count: the replica chooses what it sends.
        if pending && rt.sm.session_open(from) {
            rt.hello_retries.remove(&from);
        }
    }

    fn roles_for(rt: &TargetRt, node: NodeId) -> BTreeMap<u32, Role> {
        (0..rt.view.chunks.len())
            .filter(|&i| !rt.sm.is_withheld(node, i as u32))
            .filter_map(|i| {
                let role = match rt.members.rows().get(i) {
                    Some(row) => row.role(node),
                    None => view_role(&rt.view.chunks[i], node),
                };
                Some((i as u32, role?))
            })
            .collect()
    }

    /// Cached grants are immutable. A membership or move that changes a session's roles
    /// closes it so the next Hello authorizes the new set.
    fn close_stale_role_sessions(&mut self, now: Instant, volume: &str) {
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        rt.withhold(&self.peer_stores);
        let stale: Vec<(NodeId, Sess)> = rt
            .sessions
            .iter()
            .filter_map(|(&node, sess)| {
                let current = Self::roles_for(rt, node);
                let held = match sess {
                    Sess::Local { roles, sref, .. } if sref.is_some() => roles,
                    Sess::Remote { roles, .. } => roles,
                    _ => return None,
                };
                (held != &current).then_some((node, sess.clone()))
            })
            .collect();
        for (node, sess) in stale {
            self.end_local_session(volume, &sess);
            if let Sess::Remote { key, .. } = sess {
                self.keys.remove(&key);
                self.net.send(NetCommand::Close { key });
            }
            if let Some(rt) = self.targets.get_mut(volume) {
                rt.sessions.remove(&node);
                rt.sm.rehello(us, node);
            }
        }
        let _ = now;
    }

    /// After ordinary ISR removal, replace a lost store UUID and reconstruct the current
    /// frontier before join. Snapshot and root profiles refuse at ReplaceReplicaStore.
    fn drive_replacement(&mut self, volume: &str) {
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        if !rt.identity || rt.replace_busy || rt.sm.is_deposed() {
            return;
        }
        let stores = observed(&rt.nodes, &self.peer_stores);
        let Some(step) = rt.members.next_step(rt.view.min_isr, stores) else {
            return;
        };
        let (generation, epoch) = (rt.generation, rt.view.epoch);
        let volume = volume.to_string();
        let (call, wait) = match step {
            Step::Drop(changes) => (
                Call::ChangeIsr(pb::ChangeIsrRequest {
                    volume: volume.clone(),
                    epoch,
                    changes: (changes.iter().cloned())
                        .map(|c| change_pb(&rt.nodes, c))
                        .collect(),
                }),
                MetaWait::ReplaceDrop {
                    volume,
                    generation,
                    chunks: changes.iter().map(|c| c.chunk).collect(),
                },
            ),
            Step::Start {
                chunk,
                expected_ver,
                old,
                new,
                generation: store_generation,
            } => {
                let Some(operation) = new_operation() else {
                    return;
                };
                let node = old.node;
                let old = ref_pb(&rt.nodes, old);
                eprintln!(
                    "flaminio-node: {volume}: replacing store {} of {} chunk {chunk}",
                    old.device_uuid, old.node
                );
                (
                    Call::ReplaceReplicaStore(pb::ReplaceReplicaStoreRequest {
                        volume: volume.clone(),
                        first_epoch: rt.first_epoch,
                        epoch,
                        chunk,
                        expected_ver,
                        old_ref: Some(old),
                        new_ref: Some(ref_pb(&rt.nodes, new)),
                        expected_store_generation: store_generation,
                        operation,
                        legacy_incarnation: if rt.first_epoch == 0 {
                            rt.legacy_incarnation.to_vec()
                        } else {
                            Vec::new()
                        },
                    }),
                    MetaWait::Replace {
                        volume,
                        generation,
                        chunk,
                        node,
                    },
                )
            }
        };
        rt.replace_busy = true;
        self.meta_call(call, wait);
    }

    fn retry_hello(&mut self, now: Instant, volume: &str, node: NodeId) {
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        if let Some(sess) = self
            .targets
            .get(volume)
            .and_then(|rt| rt.sessions.get(&node).cloned())
        {
            self.end_local_session(volume, &sess);
        }
        if let Some(rt) = self.targets.get_mut(volume) {
            rt.sessions.remove(&node);
            rt.sm.rehello(us, node);
        }
        self.drain(now, volume);
    }

    /// Sends a Hello refused with [`INITIAL_REOPEN`] or [`GRANT_CHANGED`] again, at most
    /// [`HELLO_RETRIES`] times in a row. Waiting for the request timeout instead would fail a
    /// healthy member.
    fn retry_refused_hello(&mut self, now: Instant, volume: &str, node: NodeId) {
        let Some(rt) = self.targets.get_mut(volume) else {
            return;
        };
        if !rt.sm.hello_pending(node) {
            return;
        }
        let tries = rt.hello_retries.entry(node).or_default();
        if *tries < HELLO_RETRIES {
            *tries += 1;
            self.retry_hello(now, volume, node);
        }
    }

    fn release_grant_reservation(&self, bytes: usize) {
        if bytes > 0 {
            self.net.grants().release(bytes);
        }
    }

    /// Ends a local session the target no longer uses: its admission slot, and the session in the
    /// store, which nothing else would close.
    fn end_local_session(&mut self, volume: &str, sess: &Sess) {
        if let Sess::Local {
            sref: Some(sref),
            assignment_bytes,
            ..
        } = sess
        {
            self.net
                .admission()
                .close_active(&self.cfg.node, volume, *assignment_bytes);
            self.service.drop_session(*sref);
        }
    }

    /// Cancels the volume's local Hellos still in progress: a newer one replaces them, or the
    /// target goes away.
    fn cancel_local_hellos(&mut self, volume: &str) {
        let ids: Vec<_> = self
            .pending_hello
            .iter()
            .filter(|(_, p)| matches!(p.sink, HelloSink::Local { .. }) && p.volume == volume)
            .map(|(id, _)| *id)
            .collect();
        for id in ids {
            let _ = self.abandon_hello(id);
        }
    }

    /// Cancels a Hello in progress and its grant, and gives back everything it reserved.
    fn abandon_hello(&mut self, id: BootstrapId) -> Option<PendingHello> {
        let actions = self.service.cancel_hello(id, "refused");
        for action in actions {
            if let BootstrapAction::CancelGrant { grant, .. } = action {
                self.meta_call(
                    Call::CancelReplicaGrant(pb::CancelReplicaGrantRequest {
                        grant: grant.to_vec(),
                    }),
                    MetaWait::CancelGrant { id },
                );
            }
        }
        let pending = self.pending_hello.remove(&id)?;
        self.release_grant_reservation(pending.grant_bytes);
        if pending.local_pending {
            self.net
                .admission()
                .end_pending(&pending.peer, &pending.volume);
        }
        Some(pending)
    }

    fn next_bootstrap_id(&mut self, connection_id: u64) -> BootstrapId {
        let attempt = self.next_bootstrap;
        self.next_bootstrap = self.next_bootstrap.saturating_add(1);
        BootstrapId {
            process_generation: 1,
            connection_id,
            attempt,
        }
    }

    fn remember_nodes(&mut self, nodes: &[pb::Node]) {
        for n in nodes {
            let uuid = crate::replica::parse_uuid(&n.store_uuid).unwrap_or([0; 16]);
            self.peer_stores.insert(
                n.id.clone(),
                (uuid, n.store_generation, n.address.parse().ok()),
            );
        }
    }

    fn drive_bootstrap(
        &mut self,
        now: Instant,
        id: BootstrapId,
        actions: Vec<BootstrapAction>,
        accepted: Option<&AcceptedIdentity>,
    ) {
        for action in actions {
            match action {
                BootstrapAction::OpenGrant { hello, session, .. } => {
                    let Some(volume) = self.pending_hello.get(&id).map(|p| p.volume.clone()) else {
                        return;
                    };
                    let token = accepted
                        .map(|a| a.token.clone())
                        .or_else(|| self.targets.get(&volume).map(|rt| rt.token.clone()))
                        .unwrap_or_default();
                    let bytes = grant_reservation_bytes(hello.chunks.len(), token.len());
                    if self.net.grants().reserve(bytes).is_err() {
                        self.fail_hello(now, id, "grant");
                        return;
                    }
                    if let Some(pending) = self.pending_hello.get_mut(&id) {
                        pending.grant_bytes = bytes;
                    }
                    self.meta_call(
                        Call::OpenReplicaGrant(pb::OpenReplicaGrantRequest {
                            node: self.cfg.node.clone(),
                            store_uuid: self.service.store_uuid(),
                            store_generation: self.service.store_generation(),
                            volume,
                            first_epoch: hello.first_epoch,
                            epoch: hello.epoch,
                            session: hello.session,
                            token,
                            chunks: hello.chunks,
                            profile: hello.profile as u32,
                            legacy_incarnation: if hello.legacy_incarnation == [0; 16] {
                                Vec::new()
                            } else {
                                hello.legacy_incarnation.to_vec()
                            },
                        }),
                        MetaWait::OpenGrant { id },
                    );
                    let _ = session;
                }
                BootstrapAction::ReadGrantPage { grant, cursor, .. } => {
                    if let Some(pending) = self.pending_hello.get_mut(&id) {
                        pending.grant = grant;
                        pending.cursor = cursor;
                    }
                    self.meta_call(
                        Call::ReadReplicaGrantPage(pb::ReadReplicaGrantPageRequest {
                            grant: grant.to_vec(),
                            cursor,
                        }),
                        MetaWait::GrantPage { id },
                    );
                }
                BootstrapAction::FinishGrant { grant, digest, .. } => {
                    self.meta_call(
                        Call::FinishReplicaGrant(pb::FinishReplicaGrantRequest {
                            grant: grant.to_vec(),
                            request_digest: digest.to_vec(),
                        }),
                        MetaWait::FinishGrant { id },
                    );
                }
                BootstrapAction::CompleteInitialReplicas {
                    action,
                    grant,
                    operation,
                    rows,
                    ..
                } => {
                    if let Some(req) = self.service.initial_request(id, grant, operation, &rows) {
                        self.meta_call(
                            Call::CompleteInitialReplicas(req),
                            MetaWait::CompleteInitial { id, action },
                        );
                    } else {
                        self.fail_hello(now, id, "initial");
                    }
                }
                BootstrapAction::FencedIdentity { .. } => {
                    self.finish_hello(now, id);
                }
                BootstrapAction::CancelGrant { grant, .. } => {
                    self.meta_call(
                        Call::CancelReplicaGrant(pb::CancelReplicaGrantRequest {
                            grant: grant.to_vec(),
                        }),
                        MetaWait::CancelGrant { id },
                    );
                }
                BootstrapAction::Refused { reason, .. } => {
                    self.fail_hello(now, id, reason);
                }
                _ => {}
            }
        }
    }

    fn on_grant_open(&mut self, id: BootstrapId, answer: Answer) {
        let now = Instant::now();
        let Answer::OpenReplicaGrant(r) = answer else {
            self.fail_hello(now, id, "grant");
            return;
        };
        let (Some(grant), Some(digest)) = (bytes32(&r.grant), bytes32(&r.request_digest)) else {
            if self.pending_hello.contains_key(&id) {
                self.fail_hello(now, id, "grant");
            }
            return;
        };
        if !self.pending_hello.contains_key(&id) || self.service.hello_attempt(id).is_none() {
            self.meta_call(
                Call::CancelReplicaGrant(pb::CancelReplicaGrantRequest {
                    grant: grant.to_vec(),
                }),
                MetaWait::CancelGrant { id },
            );
            return;
        }
        if let Some(pending) = self.pending_hello.get_mut(&id) {
            pending.grant = grant;
            pending.cursor = r.cursor;
        }
        let actions = self.service.grant_opened(id, grant, digest, r.cursor);
        self.drive_bootstrap(now, id, actions, None);
    }

    fn on_grant_page(&mut self, id: BootstrapId, answer: Answer) {
        let now = Instant::now();
        let Answer::ReadReplicaGrantPage(r) = answer else {
            self.fail_hello(now, id, "grant");
            return;
        };
        let Some(digest) = bytes32(&r.request_digest) else {
            self.fail_hello(now, id, "grant");
            return;
        };
        if r.assignments.len() > flaminio_net::session::MAX_GRANT_ROWS
            || flaminio_metaclient::grant_page_encoded_len(&r)
                > flaminio_net::session::MAX_GRANT_PAGE_BYTES
        {
            self.fail_hello(now, id, "grant");
            return;
        }
        if self.service.hello_attempt(id).is_none() {
            return;
        }
        let store = self.service.store_id();
        let mut rows = Vec::new();
        for row in &r.assignments {
            match assignment_from_pb(row, 0, store) {
                Ok(row) => rows.push(row),
                Err(_) => {
                    self.fail_hello(now, id, "row");
                    return;
                }
            }
        }
        let Some(pending) = self.pending_hello.get(&id) else {
            return;
        };
        let grant_id = pending.grant;
        let cursor = pending.cursor;
        let actions = self.service.grant_page(
            id,
            GrantPage {
                grant: grant_id,
                cursor,
                rows,
                next: r.next_cursor,
                complete: r.complete,
                digest,
            },
        );
        self.drive_bootstrap(now, id, actions, None);
    }

    fn on_grant_finish(&mut self, id: BootstrapId, answer: Answer) {
        let now = Instant::now();
        let r = match answer {
            Answer::FinishReplicaGrant(r) => r,
            Answer::Failed {
                code: flaminio_metaclient::Code::Aborted,
                ..
            } => {
                self.fail_hello(now, id, GRANT_CHANGED);
                return;
            }
            _ => {
                self.fail_hello(now, id, "grant");
                return;
            }
        };
        let Some(proof) = r.proof else {
            self.fail_hello(now, id, "proof");
            return;
        };
        let (Some(grant), Some(digest)) = (bytes32(&proof.grant), bytes32(&proof.request_digest))
        else {
            self.fail_hello(now, id, "proof");
            return;
        };
        let Some(profile) = IdentityProfile::from_wire(proof.profile) else {
            self.fail_hello(now, id, "profile");
            return;
        };
        let mut lid = [0u8; 16];
        if proof.legacy_incarnation.len() == 16 {
            lid.copy_from_slice(&proof.legacy_incarnation);
        }
        let actions = self.service.grant_finished(
            id,
            ReplicaGrantProof {
                grant,
                request_digest: digest,
                floor_epoch: proof.floor_epoch,
                store_generation: proof.store_generation,
                snapshot_revision: proof.snapshot_revision,
                replica_gate: proof.replica_gate,
                profile,
                legacy_incarnation: lid,
            },
            Committed {
                size: proof.size_bytes,
                chunk_size: proof.chunk_bytes,
            },
        );
        self.drive_bootstrap(now, id, actions, None);
    }

    fn on_initial_complete(&mut self, id: BootstrapId, action: u64, answer: Answer) {
        let now = Instant::now();
        // Another replica completed its copy of a chunk first, which changed the chunk's version.
        if let Answer::Failed {
            code: flaminio_metaclient::Code::Aborted,
            ..
        } = answer
        {
            self.fail_hello(now, id, GRANT_CHANGED);
            return;
        }
        let ok = matches!(answer, Answer::CompleteInitialReplicas(_));
        let actions = self.service.initial_completed(id, action, ok);
        self.drive_bootstrap(now, id, actions, None);
    }

    fn finish_hello(&mut self, now: Instant, id: BootstrapId) {
        let Some(pending) = self.pending_hello.remove(&id) else {
            return;
        };
        let Some((sref, frame, allowed)) = self.service.take_ready(id) else {
            self.release_grant_reservation(pending.grant_bytes);
            if pending.local_pending {
                self.net
                    .admission()
                    .end_pending(&pending.peer, &pending.volume);
            }
            self.fail_hello(now, id, "ready");
            return;
        };
        // The session keeps its rows. The service holds a bounded number of grants for all nodes.
        self.meta_call(
            Call::CancelReplicaGrant(pb::CancelReplicaGrantRequest {
                grant: pending.grant.to_vec(),
            }),
            MetaWait::CancelGrant { id },
        );
        if let HelloSink::Local {
            volume, session, ..
        } = &pending.sink
            && !self.targets.get(volume).is_some_and(|rt| {
                matches!(rt.sessions.get(&rt.local),
                    Some(Sess::Local { session: s, sref: None, .. }) if s == session)
            })
        {
            // The target is gone, or has opened another session since.
            self.service.drop_session(sref);
            self.release_grant_reservation(pending.grant_bytes);
            if pending.local_pending {
                self.net
                    .admission()
                    .end_pending(&pending.peer, &pending.volume);
            }
            return;
        }
        let bytes = allowed.len().saturating_mul(64);
        if self
            .net
            .admission()
            .activate(&pending.peer, &pending.volume, bytes)
            .is_err()
        {
            self.service.drop_session(sref);
            self.release_grant_reservation(pending.grant_bytes);
            if pending.local_pending {
                self.net
                    .admission()
                    .end_pending(&pending.peer, &pending.volume);
            }
            match pending.sink {
                HelloSink::Remote { replies, .. } => {
                    let _ = replies.try_send(Reply::Close("admission".into()));
                }
                HelloSink::Local { volume, .. } => {
                    eprintln!(
                        "flaminio-node: {volume}: local replica refused the session: admission"
                    );
                }
            }
            return;
        }
        self.release_grant_reservation(pending.grant_bytes);
        if pending.local_pending {
            self.net
                .admission()
                .end_pending(&pending.peer, &pending.volume);
        }
        match pending.sink {
            HelloSink::Remote { conn, replies } => {
                let _ = replies.try_send(Reply::Send(frame));
                self.conns.insert(
                    conn,
                    LiveConn {
                        session: sref,
                        replies,
                        peer: pending.peer,
                        volume: pending.volume,
                        assignment_bytes: bytes,
                    },
                );
            }
            HelloSink::Local {
                volume,
                session,
                req: _,
            } => {
                if let Some(rt) = self.targets.get_mut(&volume) {
                    let local = rt.local;
                    let roles = Self::roles_for(rt, local);
                    rt.sessions.insert(
                        local,
                        Sess::Local {
                            session,
                            sref: Some(sref),
                            roles,
                            assignment_bytes: bytes,
                        },
                    );
                    let fenced = match frame {
                        Frame::FencedIdentity { req, uncertain, .. } => {
                            Frame::Fenced { req, uncertain }
                        }
                        other => other,
                    };
                    self.reply_to_target(now, &volume, local, session, fenced);
                    self.drain(now, &volume);
                    self.flush_local(now);
                    if let Some((generation, epoch, size)) = self.pending_attached.remove(&volume) {
                        self.out.push(Output::Attached {
                            volume,
                            generation,
                            epoch,
                            size,
                        });
                    }
                }
            }
        }
    }

    fn fail_hello(&mut self, now: Instant, id: BootstrapId, reason: &str) {
        let req = self.service.hello_attempt(id).map(|attempt| attempt.req);
        let Some(pending) = self.abandon_hello(id) else {
            return;
        };
        let stale = matches!(reason, "stale" | "fence");
        let fenced = self.service.volume_fence(&pending.volume);
        match pending.sink {
            HelloSink::Remote { replies, .. } => {
                if stale && let Some(req) = req {
                    let _ = replies.try_send(Reply::Send(Frame::Stale { req, fenced }));
                } else {
                    let _ = replies.try_send(Reply::Close(reason.into()));
                }
            }
            HelloSink::Local {
                volume, session, ..
            } => {
                eprintln!("flaminio-node: {volume}: local replica refused the session: {reason}");
                if stale
                    && let Some(req) = req
                    && let Some(local) = self.targets.get(&volume).map(|rt| rt.local)
                {
                    self.reply_to_target(
                        now,
                        &volume,
                        local,
                        session,
                        Frame::Stale { req, fenced },
                    );
                    self.drain(now, &volume);
                } else if matches!(reason, INITIAL_REOPEN | GRANT_CHANGED)
                    && let Some(local) = self.targets.get(&volume).map(|rt| rt.local)
                {
                    self.retry_refused_hello(now, &volume, local);
                } else if reason == NO_SLOTS
                    && let Some((generation, epoch, size)) = self.pending_attached.remove(&volume)
                {
                    // The volume grew beyond this node's room. The target serves from its other
                    // members, as on a node without replicas, and goes on trying this one.
                    self.out.push(Output::Attached {
                        volume,
                        generation,
                        epoch,
                        size,
                    });
                }
            }
        }
    }

    fn cancel_conn_hello(&mut self, conn: ConnId, reason: &'static str) {
        let ids: Vec<_> = self
            .pending_hello
            .iter()
            .filter_map(|(id, p)| match p.sink {
                HelloSink::Remote { conn: c, .. } if c == conn => Some(*id),
                _ => None,
            })
            .collect();
        let now = Instant::now();
        for id in ids {
            self.fail_hello(now, id, reason);
        }
    }
}

impl<D: BlockDevice> Engine<D> {
    /// The fast path for a client read (spec §5, fast reads): if the volume's target admits
    /// every piece at once, by the same rules as its queue, and the local replica admits each
    /// on the target's session, the frontend reads the pieces from the store itself
    /// ([`Self::plan_fast_read`]) and ends with [`Self::finish_fast_read`]. `None`: use
    /// [`Input::Io`], which applies the same rules through the queue.
    pub fn try_fast_read(
        &mut self,
        volume: &str,
        generation: u64,
        offset: u64,
        len: u64,
    ) -> Option<FastLocal> {
        let now = Instant::now();
        let sample = self.sample()?;
        let us = sample.elapsed_us();
        let rt = self
            .targets
            .get_mut(volume)
            .filter(|rt| rt.generation == generation && rt.kind == Kind::Client)?;
        let b = BLOCK as u64;
        if len == 0
            || !offset.is_multiple_of(b)
            || !len.is_multiple_of(b)
            || offset.checked_add(len).is_none_or(|e| e > rt.size)
        {
            return None;
        }
        // Not covered, or behind held requests: it waits in the queue. Refused below, it costs
        // nothing here.
        if let Some(gate) = &mut rt.qos
            && !gate.covers(us, len)
        {
            return None;
        }
        let Some(Sess::Local {
            session,
            sref: Some(sref),
            ..
        }) = rt.sessions.get(&rt.local)
        else {
            return None;
        };
        let (session, sref) = (*session, *sref);
        let mut pieces = Vec::with_capacity(1);
        let mut off = offset;
        let mut refused = false;
        while off < offset + len {
            let chunk = (off / rt.chunk_size) as u32;
            let within = off % rt.chunk_size;
            let n = (rt.chunk_size - within).min(offset + len - off);
            let ext = Extent::new((within / b) as u32, (n / b) as u32);
            let Some(fr) = rt.sm.try_fast_read(us, chunk, ext) else {
                refused = true;
                break;
            };
            // The local replica's rules on the target's session: fencing above all.
            let admitted = fr.session == session
                && match self.service.admit_read(sref, 0, chunk, ext) {
                    crate::replica::Admit::Read {
                        key,
                        offset: in_chunk,
                        epoch,
                        ..
                    } => {
                        pieces.push(FastPiece {
                            fr,
                            sref,
                            at: (off - offset) as usize,
                            len: n as usize,
                            key,
                            offset: in_chunk,
                            epoch,
                        });
                        true
                    }
                    crate::replica::Admit::Reply(_) => false,
                };
            if !admitted {
                rt.sm.finish_fast_read(us, fr, false);
                refused = true;
                break;
            }
            off += n;
        }
        if refused {
            for p in pieces {
                rt.sm.finish_fast_read(us, p.fr, false);
            }
            self.drain(now, volume);
            return None;
        }
        if let Some(gate) = &mut rt.qos {
            gate.take(us, len);
        }
        Some(FastLocal {
            pieces,
            clock_generation: sample.generation(),
            volume: volume.to_string(),
            generation,
        })
    }

    /// Plans piece `i` of a fast read into `buf` (exactly its length): the device reads to
    /// perform. Never-written ranges are zero-filled now.
    pub fn plan_fast_read(
        &mut self,
        fast: &FastLocal,
        i: usize,
        buf: &mut [u8],
    ) -> Result<flaminio_store::ReadPlan, IoError> {
        if !self.admit() {
            return Err(IoError::ClockQuarantined);
        }
        self.clock
            .check_generation(fast.clock_generation)
            .map_err(|_| IoError::ClockQuarantined)?;
        if !self
            .targets
            .get(&fast.volume)
            .is_some_and(|rt| rt.generation == fast.generation)
        {
            return Err(IoError::NotAttached);
        }
        let p = fast.pieces.get(i).ok_or(IoError::Invalid)?;
        if buf.len() != p.len {
            return Err(IoError::Invalid);
        }
        self.service
            .plan_read(p.key, p.offset, buf, p.epoch)
            .map_err(|e| {
                eprintln!("flaminio-node: fast read plan: {e}");
                IoError::Invalid
            })
    }

    /// Ends a fast read: `ok` if every piece was read (and verified). A final permit means its data
    /// counts; otherwise the frontend submits the read again through [`Input::Io`]. The data
    /// counts only if no newer target fenced the local replica while the reads were under way:
    /// a newer target writes only to replicas it has fenced (spec §5, fast reads).
    pub fn finish_fast_read(
        &mut self,
        volume: &str,
        generation: u64,
        fast: FastLocal,
        ok: bool,
    ) -> Option<SuccessPermit> {
        let now = Instant::now();
        let sample = self.sample()?;
        self.clock.check_generation(fast.clock_generation).ok()?;
        if fast.volume != volume || fast.generation != generation {
            return None;
        }
        let us = sample.elapsed_us();
        let ok = ok
            && fast
                .pieces
                .iter()
                .all(|p| self.service.still_fenced_at(p.sref));
        let rt = self
            .targets
            .get_mut(volume)
            .filter(|rt| rt.generation == generation)?;
        let mut all = ok;
        for p in fast.pieces {
            all &= rt.sm.finish_fast_read(us, p.fr, ok);
        }
        let permit = all
            .then(|| self.clock.success_permit(sample).ok())
            .flatten();
        self.drain(now, volume);
        permit
    }

    /// Plans a local read into `buf` (exactly `lr.len` bytes): the device reads for the
    /// frontend to perform. Unmapped ranges are zero-filled now.
    pub fn plan_local_read(
        &mut self,
        lr: &LocalRead,
        buf: &mut [u8],
    ) -> Result<flaminio_store::ReadPlan, IoError> {
        if !self.admit() {
            return Err(IoError::ClockQuarantined);
        }
        self.clock
            .check_generation(lr.clock_generation)
            .map_err(|_| IoError::ClockQuarantined)?;
        let p = self.local_reads.get(&lr.token).ok_or(IoError::Invalid)?;
        if lr.generation != p.generation
            || !self
                .targets
                .get(&p.volume)
                .is_some_and(|rt| rt.generation == p.generation)
        {
            return Err(IoError::NotAttached);
        }
        if buf.len() != lr.len {
            return Err(IoError::Invalid);
        }
        self.service
            .plan_read(p.key, p.offset, buf, p.epoch)
            .map_err(|e| {
                eprintln!("flaminio-node: {}: read plan: {e}", p.volume);
                IoError::Invalid
            })
    }

    /// The target epoch, session and request of a pending local read, for the tests.
    #[doc(hidden)]
    pub fn local_read_ids(&self, lr: &LocalRead) -> Option<(u64, u64, u64)> {
        let p = self.local_reads.get(&lr.token)?;
        Some((p.sref.epoch, p.session, p.req))
    }

    /// Ends a local read: `ok` if its device reads completed and verified. A failed read is
    /// sent again to another ISR member, and the local replica stays a member (docs/issues/5).
    pub fn local_read_done(
        &mut self,
        lr: &LocalRead,
        plan: Option<flaminio_store::ReadPlan>,
        ok: bool,
    ) {
        let now = Instant::now();
        if let Some(plan) = plan {
            self.service.finish_read(plan);
        }
        let Some(p) = self.local_reads.remove(&lr.token) else {
            return;
        };
        if self.clock.check_generation(p.clock_generation).is_err() {
            let _ = self.sample();
            return;
        }
        if !ok {
            eprintln!("flaminio-node: {}: local read failed", p.volume);
        }
        let Some(sample) = self.sample() else {
            return;
        };
        let us = sample.elapsed_us();
        let Some(rt) = self.targets.get_mut(&p.volume) else {
            return;
        };
        // Pending reads outlive a deposed target until the detach, and a new target numbers its
        // sessions and requests from 1 again: a stale read must not touch the new one's. The
        // read's session is the target's local session, opened at the target's epoch.
        if p.generation != rt.generation || p.sref.epoch != rt.sm.epoch() {
            return;
        }
        let local = rt.local;
        let expected = rt.reads.remove(&(local, p.req));
        // The read was admitted before the device read: if a newer target fenced the replica
        // meanwhile, it may have written to it, and the answer is what the replica would have
        // given at the time of the read (spec §5, fast reads). That holds for a failed read
        // too, which a fence can cause (the store refuses to plan a read at an older epoch):
        // the target learns it was deposed, instead of trying another member.
        let fenced = self.service.fenced_epoch(p.sref);
        if !ok && fenced == p.sref.epoch {
            rt.sm
                .on_read_failed(us, local, p.sref.epoch, p.session, p.req);
            self.drain(now, &p.volume);
            return;
        }
        if expected != Some(lr.len) {
            return;
        }
        let body = if fenced == p.sref.epoch {
            Response::Data(Payload::Placed(lr.len))
        } else {
            Response::Stale { fenced }
        };
        let m = FromReplica {
            vol: 0,
            epoch: p.sref.epoch,
            session: p.session,
            req: p.req,
            body,
        };
        rt.sm.on_reply(us, local, &m);
        self.drain(now, &p.volume);
    }

    /// Releases a plan without ending its local read, to plan it again.
    pub fn finish_plan(&self, plan: flaminio_store::ReadPlan) {
        self.service.finish_read(plan);
    }

    /// The device the store reads from, for the frontend's own reads.
    pub fn device(&self) -> &D {
        self.service.store().device()
    }
}

/// Whether a frame for the local replica writes to its store.
fn is_write(f: &Frame) -> bool {
    matches!(f, Frame::Write { .. } | Frame::Copy { .. })
}

fn write_data_len(f: &Frame) -> u64 {
    match f {
        Frame::Write { data, .. } | Frame::Copy { data, .. } => data.len() as u64,
        _ => 0,
    }
}

fn to_frame(m: &ToReplica<Payload>) -> Frame {
    let req = m.req;
    match &m.body {
        Request::Hello { .. } => unreachable!("Hello frames carry the session's token"),
        Request::Heartbeat => Frame::Heartbeat { req },
        Request::Write {
            chunk,
            ext,
            data,
            version,
            prune,
        } => Frame::Write {
            req,
            chunk: *chunk,
            ext: *ext,
            version: *version,
            prune: *prune,
            data: data.shared(),
        },
        Request::Read { chunk, ext } => Frame::Read {
            req,
            chunk: *chunk,
            ext: *ext,
        },
        Request::Digest { chunk, ext } => Frame::Digest {
            req,
            chunk: *chunk,
            ext: *ext,
        },
        Request::Mapped { chunk, ext } => Frame::Mapped {
            req,
            chunk: *chunk,
            ext: *ext,
        },
        Request::Discard { chunk, ext } => Frame::Discard {
            req,
            chunk: *chunk,
            ext: *ext,
        },
        Request::BeginResync { chunk } => Frame::BeginResync { req, chunk: *chunk },
        Request::Settle { chunk, below } => Frame::Settle {
            req,
            chunk: *chunk,
            below: *below,
        },
        Request::Copy { chunk, ext, data } => Frame::Copy {
            req,
            chunk: *chunk,
            ext: *ext,
            data: data.shared(),
        },
    }
}

fn from_frame(f: Frame) -> Option<(u64, Response<Payload>)> {
    Some(match f {
        Frame::Fenced { req, uncertain } => (req, Response::Fenced { uncertain }),
        Frame::FencedIdentity { req, uncertain, .. } => (req, Response::Fenced { uncertain }),
        Frame::Ok { req } => (req, Response::Ok),
        Frame::Data { req, data } => (req, Response::Data(Payload::Bytes(Bytes::from(data)))),
        Frame::Digests { req, sums } => (req, Response::Digests(sums)),
        Frame::Mappings { req, exts } => (req, Response::Mapped(exts)),
        Frame::Stale { req, fenced } => (req, Response::Stale { fenced }),
        _ => return None,
    })
}

#[cfg(test)]
mod metadata_tests {
    mod maintenance;

    use super::*;
    use flaminio_format::Uuid;
    use flaminio_format::layout::LayoutParams;
    use flaminio_format::mkfs::FormatOptions;
    use flaminio_net::session::{Accepted, AcceptedIdentity};
    use flaminio_net::token::{Claims, IdentityClaims};
    use flaminio_repl::types::Profile;
    use flaminio_store::{MemDevice, Store, StoreConfig};
    use std::sync::Mutex;

    const ISR: u64 = 100;
    const REFRESH: u64 = 101;

    struct TestClock(
        std::sync::atomic::AtomicU64,
        std::sync::atomic::AtomicUsize,
        std::sync::atomic::AtomicUsize,
    );
    impl TestClock {
        fn fail_after(&self, successful_reads: usize) {
            self.2.store(
                self.1.load(Ordering::SeqCst) + successful_reads + 1,
                Ordering::SeqCst,
            );
        }
    }
    impl crate::clock::ElapsedClock for TestClock {
        fn read(&self) -> Result<crate::clock::ClockReading, crate::clock::ClockFault> {
            let read = self.1.fetch_add(1, Ordering::SeqCst) + 1;
            if self.2.load(Ordering::SeqCst) == read {
                return Err(crate::clock::ClockFault::SampleFailed);
            }
            let ns = self.0.load(Ordering::Relaxed) as u128 * 1000;
            Ok(crate::clock::ClockReading {
                monotonic_before_ns: ns,
                boottime_ns: ns,
                monotonic_after_ns: ns,
            })
        }
    }
    /// A token for fl-a and its handoff to this process: of an old volume with `lid`.
    fn signed(volume: &str, epoch: u64, lid: Option<[u8; 16]>) -> (Vec<u8>, Vec<u8>) {
        let key = ring::signature::Ed25519KeyPair::from_seed_unchecked(&[83; 32]).unwrap();
        let mut token = b"FLCT".to_vec();
        token.push(if lid.is_some() { 3 } else { 2 });
        token.extend_from_slice(&(volume.len() as u16).to_be_bytes());
        token.extend_from_slice(volume.as_bytes());
        token.extend_from_slice(&epoch.to_be_bytes());
        token.extend_from_slice(b"\x00\x04fl-a");
        token.extend_from_slice(&0i64.to_be_bytes());
        token.extend_from_slice(&u64::from(lid.is_none()).to_be_bytes());
        token.extend_from_slice(&lid.map_or(vec![], Vec::from));
        token.extend_from_slice(key.sign(&token).as_ref());
        let mut handoff = b"FLCH\x01\x01".to_vec();
        handoff.extend_from_slice(&[83; 32]);
        handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
        handoff.extend_from_slice(key.sign(&handoff).as_ref());
        (token, handoff)
    }

    fn verified((token, handoff): &(Vec<u8>, Vec<u8>)) -> VerifiedHandoff {
        use ring::signature::{Ed25519KeyPair, KeyPair};
        let key = Ed25519KeyPair::from_seed_unchecked(&[83; 32]).unwrap();
        flaminio_net::token::TokenKey::from_raw(key.public_key().as_ref())
            .unwrap()
            .verify_handoff(token, handoff, &[83; 32], Purpose::Normal)
            .unwrap()
    }

    fn proof() -> VerifiedHandoff {
        verified(&signed("v", 7, None))
    }

    struct NoMeta;
    impl MetaPort for NoMeta {
        fn call(&self, _: u64, _: Call) {}
    }

    struct RecMeta(Arc<Mutex<Vec<Call>>>);
    impl MetaPort for RecMeta {
        fn call(&self, _: u64, call: Call) {
            self.0.lock().unwrap().push(call);
        }
    }

    struct Fixture {
        engine: Engine<MemDevice>,
        volume: pb::Volume,
        isr_req: u64,
        refresh_req: u64,
        clock: Arc<TestClock>,
        earned: BTreeSet<u32>,
    }

    fn store_of(node: &str, uuid: u8) -> pb::ReplicaRef {
        pb::ReplicaRef {
            node: node.into(),
            device_uuid: Uuid([uuid; 16]).to_string(),
        }
    }

    /// Requests the replacement of fl-b's store.
    fn replacing(mut row: pb::ChunkMeta) -> pb::ChunkMeta {
        row.move_kind = pb::MoveKind::Replacement as i32;
        row.move_operation = vec![7; 16];
        row.moving_from_ref = Some(store_of("fl-b", 81));
        row.moving_to_ref = Some(store_of("fl-b", 91));
        row
    }

    impl Fixture {
        fn new(generation: u64) -> Self {
            Self::with_chunks(generation, 2)
        }

        fn with_chunks(generation: u64, count: u32) -> Self {
            let timing = Timing {
                lease: 10,
                drift_ppm: 0,
                heartbeat: 1_000_000,
                request_timeout: 1_000_000,
                reconnect: 1_000_000,
                meta_timeout: 1_000,
                refresh: 30,
            };
            let view = VolumeMeta {
                epoch: 7,
                target: Some(0),
                hold: Hold::Unmarked,
                min_isr: 1,
                blocks_per_chunk: 256,
                chunks: (0..count)
                    .map(|_| ChunkMeta {
                        replicas: vec![0, 1],
                        isr: [0, 1].into(),
                        isr_ver: 0,
                        moving: None,
                    })
                    .collect(),
            };
            let mut sm = Target::new(0, 0, &view, timing, 1, 0);
            let hello = sm
                .take_output()
                .into_iter()
                .find_map(|o| match o {
                    TOut::Send { to: 0, msg } if matches!(msg.body, Request::Hello { .. }) => {
                        Some(msg)
                    }
                    _ => None,
                })
                .unwrap();
            sm.on_reply(
                1,
                0,
                &FromReplica {
                    vol: 0,
                    epoch: 7,
                    session: hello.session,
                    req: hello.req,
                    body: Response::Fenced {
                        uncertain: (0..count).map(|c| (c, vec![])).collect(),
                    },
                },
            );
            sm.tick(1 + timing.takeover_wait().unwrap());
            let isr_req = sm
                .take_output()
                .into_iter()
                .find_map(|o| match o {
                    TOut::Meta {
                        req,
                        body: MetaRequest::ChangeIsr { changes, .. },
                    } => {
                        assert_eq!(changes.len(), 64.min(count as usize));
                        Some(req)
                    }
                    _ => None,
                })
                .expect("the missing peer requires a real shrink proposal");
            sm.tick(30);
            let refresh_req = sm
                .take_output()
                .into_iter()
                .find_map(|o| match o {
                    TOut::Meta {
                        req,
                        body: MetaRequest::Get { .. },
                    } => Some(req),
                    _ => None,
                })
                .unwrap();
            let device = MemDevice::new(256 << 20);
            Store::format(
                &device,
                &FormatOptions {
                    disk_uuid: Uuid([81; 16]),
                    cluster_uuid: Uuid::NIL,
                    format_nonce: 1,
                    created_unix_secs: 0,
                    layout: LayoutParams {
                        journal_size: Some(16 << 20),
                        ..Default::default()
                    },
                    label: String::new(),
                },
            )
            .unwrap();
            let clock = Arc::new(TestClock(
                std::sync::atomic::AtomicU64::new(0),
                std::sync::atomic::AtomicUsize::new(0),
                std::sync::atomic::AtomicUsize::new(0),
            ));
            let domain = Arc::new(
                ClockDomain::new(
                    clock.clone(),
                    crate::clock::ClockQualification::new(1, 1, 1000).unwrap(),
                )
                .unwrap(),
            );
            let net = crate::net::spawn(
                crate::net::NetConfig {
                    clock: domain.clone(),
                    trust_domain: "test".into(),
                    local_node: "fl-a".into(),
                    opened_store: [81; 16],
                    store_generation: std::sync::Arc::new(std::sync::atomic::AtomicU64::new(0)),
                    server: None,
                    client: None,
                },
                Arc::new(|_| {}),
            )
            .unwrap();
            let mut engine = Engine::new(
                EngineConfig {
                    node: "fl-a".into(),
                    address: "127.0.0.1:1".into(),
                    timing,
                    max_io: 1,
                    heartbeat: None,
                    max_maintenance: 2,
                    latency: None,
                },
                ReplicaService::new(Store::open(device, StoreConfig::default()).unwrap()),
                net,
                Box::new(NoMeta),
                domain,
                [83; 32],
            )
            .unwrap();
            engine.service.set_store_generation(1);
            engine.net.set_store_generation(1);
            engine
                .peer_stores
                .insert("fl-a".into(), ([81; 16], 1, None));
            engine.peer_stores.insert(
                "fl-b".into(),
                ([81; 16], 1, Some("127.0.0.1:1".parse().unwrap())),
            );
            engine.targets.insert(
                "v".into(),
                TargetRt {
                    sm,
                    view,
                    generation,
                    kind: Kind::Client,
                    token: vec![],
                    authority: AttachmentAuthority::Normal,
                    first_epoch: 7,
                    legacy_incarnation: [0; 16],
                    paged: false,
                    page: None,
                    size: u64::from(count) << 20,
                    chunk_size: 1 << 20,
                    replica_count: 2,
                    nodes: vec!["fl-a".into(), "fl-b".into()],
                    addrs: vec![Some("127.0.0.1:1".parse().unwrap()); 2],
                    local: 0,
                    sessions: BTreeMap::new(),
                    hello_retries: BTreeMap::new(),
                    ops: BTreeMap::new(),
                    subs: BTreeMap::new(),
                    reads: BTreeMap::new(),
                    deposed_reported: false,
                    gone: false,
                    suspected: BTreeMap::new(),
                    qos: None,
                    members: Membership::default(),
                    identity: false,
                    replace_busy: false,
                },
            );
            engine.meta_waits.insert(
                ISR,
                MetaWait::Isr {
                    volume: "v".into(),
                    generation,
                    sm_req: isr_req,
                    chunks: (0..count.min(64)).collect(),
                },
            );
            engine.meta_waits.insert(
                REFRESH,
                MetaWait::Refresh {
                    volume: "v".into(),
                    generation,
                    sm_req: refresh_req,
                },
            );
            let volume = pb::Volume {
                use_profile: pb::UseProfile::Unknown as i32,
                initialization: Some(pb::InitializationState {
                    state: pb::InitializationPhase::SealedRaw as i32,
                    effective_profile: pb::UseProfile::Raw as i32,
                    first_epoch: 1,
                    ..Default::default()
                }),
                id: "v".into(),
                size_bytes: u64::from(count) << 20,
                chunk_bytes: 1 << 20,
                replicas: 2,
                min_isr: 1,
                epoch: 7,
                target: "fl-a".into(),
                chunks: (0..count)
                    .map(|_| pb::ChunkMeta {
                        replicas: vec!["fl-a".into(), "fl-b".into()],
                        isr: vec!["fl-a".into(), "fl-b".into()],
                        ..Default::default()
                    })
                    .collect(),
                ..Default::default()
            };
            Self {
                engine,
                volume,
                isr_req,
                refresh_req,
                clock,
                earned: BTreeSet::new(),
            }
        }

        /// Makes "v" an identity volume, its rows naming the stores of [`Fixture::new`].
        fn identity(&mut self) {
            for c in &mut self.volume.chunks {
                c.identity_schema = 2;
                c.replica_refs = c.replicas.drain(..).map(|n| store_of(&n, 81)).collect();
                c.isr_refs = c.isr.drain(..).map(|n| store_of(&n, 81)).collect();
            }
            self.volume.identity_schema = 2;
            self.volume.first_epoch = 1;
            let rows = self.volume.chunks.clone();
            let rt = self.engine.targets.get_mut("v").unwrap();
            rt.identity = true;
            let rows = rows.iter().map(|c| rt.row(c)).collect();
            rt.members = Membership::new(rows);
        }

        fn answer(&mut self, id: u64, answer: Answer) {
            self.clock.0.store(31, Ordering::Relaxed);
            self.engine.on_meta(Instant::now(), id, answer);
        }

        fn isr(&mut self, chunks: Vec<pb::ChunkMeta>, epoch: u64) {
            self.answer(
                ISR,
                Answer::ChangeIsr(pb::ChangeIsrResponse {
                    applied: true,
                    epoch,
                    chunks,
                }),
            );
        }

        fn refresh(&mut self, volume: pb::Volume) {
            self.answer(
                REFRESH,
                Answer::GetVolume(pb::GetVolumeResponse {
                    volume: Some(volume),
                }),
            );
        }

        fn finish_hellos(&mut self) {
            for _ in 0..32 {
                let waits: Vec<_> = self
                    .engine
                    .meta_waits
                    .iter()
                    .filter_map(|(&id, wait)| match wait {
                        MetaWait::OpenGrant { .. }
                        | MetaWait::GrantPage { .. }
                        | MetaWait::FinishGrant { .. }
                        | MetaWait::CompleteInitial { .. }
                        | MetaWait::CancelGrant { .. } => Some((id, wait)),
                        _ => None,
                    })
                    .map(|(id, wait)| (id, matches!(wait, MetaWait::CompleteInitial { .. })))
                    .collect();
                if waits.is_empty() {
                    return;
                }
                for (id, complete) in waits {
                    let answer = if complete {
                        if self.engine.pending_hello.values().next().is_some() {
                            for chunk in 0..self.volume.chunks.len() as u32 {
                                self.earned.insert(chunk);
                            }
                        }
                        Answer::CompleteInitialReplicas(pb::CompleteInitialReplicasResponse {
                            results: Vec::new(),
                        })
                    } else {
                        self.grant_answer(id)
                    };
                    self.engine.handle(Input::Meta { id, answer });
                }
            }
        }

        fn grant_answer(&self, id: u64) -> Answer {
            match self.engine.meta_waits.get(&id) {
                Some(MetaWait::OpenGrant { .. }) => {
                    Answer::OpenReplicaGrant(pb::OpenReplicaGrantResponse {
                        grant: vec![1; 32],
                        cursor: 0,
                        request_digest: vec![2; 32],
                        expires_in_ms: 30_000,
                    })
                }
                Some(MetaWait::GrantPage { id: boot }) => {
                    let chunks = self
                        .engine
                        .service
                        .hello_attempt(*boot)
                        .map(|a| a.hello.chunks.clone())
                        .unwrap_or_default();
                    let cursor = self
                        .engine
                        .pending_hello
                        .get(boot)
                        .map(|p| p.cursor)
                        .unwrap_or(0);
                    let start = (cursor as usize).min(chunks.len());
                    let end = start.saturating_add(256).min(chunks.len());
                    Answer::ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse {
                        assignments: chunks[start..end]
                            .iter()
                            .map(|&chunk| pb::SessionAssignment {
                                chunk,
                                role: if self.earned.contains(&chunk) {
                                    pb::Role::Member as i32
                                } else {
                                    pb::Role::Initial as i32
                                },
                                r#ref: Some(pb::ReplicaRef {
                                    node: "fl-a".into(),
                                    device_uuid: flaminio_format::Uuid([81; 16]).to_string(),
                                }),
                                operation: if self.earned.contains(&chunk) {
                                    Vec::new()
                                } else {
                                    vec![7; 16]
                                },
                                chunk_version: 1,
                                snapshot_generation: 0,
                                root_set_digest: Vec::new(),
                                pending_initial_count: u32::from(!self.earned.contains(&chunk)),
                            })
                            .collect(),
                        next_cursor: end as u32,
                        complete: end == chunks.len(),
                        request_digest: vec![2; 32],
                    })
                }
                Some(MetaWait::FinishGrant { id: boot }) => {
                    let attempt = self.engine.service.hello_attempt(*boot);
                    Answer::FinishReplicaGrant(pb::FinishReplicaGrantResponse {
                        proof: Some(pb::ReplicaGrantProof {
                            grant: vec![1; 32],
                            request_digest: vec![2; 32],
                            floor_epoch: attempt.map(|a| a.hello.epoch).unwrap_or(7),
                            store_generation: 1,
                            snapshot_revision: 1,
                            replica_gate: 1,
                            profile: 0,
                            legacy_incarnation: Vec::new(),
                            size_bytes: self.volume.size_bytes,
                            chunk_bytes: self.volume.chunk_bytes,
                        }),
                    })
                }
                _ => Answer::CancelReplicaGrant(pb::CancelReplicaGrantResponse {}),
            }
        }

        fn shrunk(&self, version: u64) -> Vec<pb::ChunkMeta> {
            self.volume
                .chunks
                .iter()
                .cloned()
                .map(|mut c| {
                    c.isr = vec!["fl-a".into()];
                    c.isr_ver = version;
                    c
                })
                .collect()
        }
    }

    #[test]
    fn stale_isr_reply_does_not_regress_cache() {
        let mut f = Fixture::new(7);
        let mut fresh = f.volume.clone();
        fresh.chunks = f.shrunk(5);
        f.refresh(fresh);
        f.isr(f.shrunk(1), 7);
        let rt = &f.engine.targets["v"];
        assert!(
            rt.view
                .chunks
                .iter()
                .all(|c| c.isr_ver == 5 && c.isr == [0].into())
        );
        assert!(!rt.sm.is_deposed());
        assert!(!rt.sm.accepts_meta_reply(f.isr_req));
    }

    #[test]
    fn stale_refresh_reply_does_not_regress_cache() {
        let mut f = Fixture::new(7);
        f.isr(f.shrunk(5), 7);
        f.refresh(f.volume.clone());
        let rt = &f.engine.targets["v"];
        assert!(
            rt.view
                .chunks
                .iter()
                .all(|c| c.isr_ver == 5 && c.isr == [0].into())
        );
        assert!(!rt.sm.accepts_meta_reply(f.refresh_req));
    }

    #[test]
    fn expired_isr_reply_cannot_answer_or_depose_the_next_batch() {
        let mut f = Fixture::new(7);
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.sm.tick(1_100);
        let next = rt
            .sm
            .take_output()
            .into_iter()
            .find_map(|o| match o {
                TOut::Meta {
                    req,
                    body: MetaRequest::ChangeIsr { .. },
                } => Some(req),
                _ => None,
            })
            .unwrap();
        assert_ne!(next, f.isr_req);
        assert!(rt.sm.accepts_meta_reply(next));
        let before = rt.view.clone();
        let mut delayed = f.shrunk(999);
        delayed[0].replicas = vec!["fl-a".into(), "new-node".into()];
        f.isr(delayed, 7);
        let rt = &f.engine.targets["v"];
        assert_eq!(rt.view, before);
        assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
        assert!(rt.sm.accepts_meta_reply(next));
        assert!(!rt.sm.is_deposed());
    }

    #[test]
    fn expired_refresh_reply_cannot_pollute_the_next_request() {
        let mut f = Fixture::new(7);
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.sm.tick(1_100);
        let next = rt
            .sm
            .take_output()
            .into_iter()
            .find_map(|o| match o {
                TOut::Meta {
                    req,
                    body: MetaRequest::Get { .. },
                } => Some(req),
                _ => None,
            })
            .unwrap();
        assert_ne!(next, f.refresh_req);
        let before = rt.view.clone();
        let mut delayed = f.volume.clone();
        delayed.chunks = f.shrunk(999);
        delayed.chunks[0].replicas = vec!["fl-a".into(), "new-node".into()];
        f.refresh(delayed);
        let rt = &f.engine.targets["v"];
        assert_eq!(rt.view, before);
        assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
        assert!(rt.sm.accepts_meta_reply(next));
        assert!(!rt.sm.is_deposed());
    }

    #[test]
    fn reattach_ignores_previous_generation() {
        for id in [ISR, REFRESH] {
            let mut f = Fixture::new(7);
            let mut replacement = Fixture::new(8);
            assert_eq!(f.isr_req, replacement.isr_req);
            assert_eq!(f.refresh_req, replacement.refresh_req);
            f.engine
                .targets
                .insert("v".into(), replacement.engine.targets.remove("v").unwrap());
            let answer = if id == ISR {
                Answer::ChangeIsr(pb::ChangeIsrResponse {
                    applied: true,
                    epoch: 999,
                    chunks: vec![],
                })
            } else {
                let mut v = f.volume.clone();
                v.epoch = 999;
                v.chunks.clear();
                Answer::GetVolume(pb::GetVolumeResponse { volume: Some(v) })
            };
            f.answer(id, answer);
            let rt = &f.engine.targets["v"];
            assert_eq!(rt.generation, 8);
            assert_eq!(rt.view.epoch, 7);
            assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
            assert!(rt.sm.accepts_meta_reply(f.isr_req));
            assert!(rt.sm.accepts_meta_reply(f.refresh_req));
        }
    }

    #[test]
    fn isr_reply_requires_complete_count() {
        for count in [0, 1, 3] {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let mut c = f.shrunk(4).remove(0);
            c.replicas = vec!["fl-a".into(), "fl-c".into()];
            f.isr(vec![c; count], 7);
            let rt = &f.engine.targets["v"];
            assert_eq!(rt.view, before);
            assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
            assert!(rt.sm.accepts_meta_reply(f.isr_req));
        }
    }

    #[test]
    fn higher_epoch_malformed_metadata_deposes_before_conversion() {
        for id in [ISR, REFRESH] {
            for malformed_move in [false, true] {
                let mut f = Fixture::new(7);
                let mut v = f.volume.clone();
                v.epoch = 8;
                if malformed_move {
                    v.chunks[0].moving_from = "fl-a".into();
                    v.chunks[0].moving_to = "fl-b".into();
                } else {
                    v.size_bytes = 0;
                    v.chunks.clear();
                    v.target = "bad\nnode".into();
                }
                if id == ISR {
                    f.isr(v.chunks, v.epoch);
                } else {
                    f.refresh(v);
                }
                assert!(!f.engine.targets.contains_key("v"));
                assert!(f.engine.take_output().iter().any(
                    |o| matches!(o, Output::Deposed { generation: _, volume } if volume == "v")
                ));
            }
        }
    }

    #[test]
    fn invalid_membership_is_not_partially_converted_or_adopted() {
        for id in [ISR, REFRESH] {
            for epoch in [6, 7] {
                let mut f = Fixture::new(7);
                let before = f.engine.targets["v"].view.clone();
                let mut chunks = f.shrunk(4);
                chunks[0].replicas = vec!["fl-a".into(), "new-valid-node".into()];
                chunks[1].isr = vec!["fl-a".into(), "fl-a".into()];
                if id == ISR {
                    f.isr(chunks, epoch);
                } else {
                    let mut v = f.volume.clone();
                    v.chunks = chunks;
                    v.epoch = epoch;
                    f.refresh(v);
                }
                let rt = &f.engine.targets["v"];
                assert_eq!(rt.view, before);
                assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
                assert!(rt.sm.accepts_meta_reply(if id == ISR {
                    f.isr_req
                } else {
                    f.refresh_req
                }));
            }
        }
    }

    #[test]
    fn malformed_refresh_geometry_preserves_cache_and_live_request() {
        for (case, epoch) in (0..19).flat_map(|case| [6, 7].map(|epoch| (case, epoch))) {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let mut v = f.volume.clone();
            v.epoch = epoch;
            match case {
                0 => v.id = "other".into(),
                1 => v.size_bytes += BLOCK as u64,
                2 => v.chunk_bytes *= 2,
                3 => v.replicas = 1,
                4 => v.min_isr = 2,
                5 => {
                    v.chunks.pop();
                }
                6 => v.id = "bad/id".into(),
                7 => v.size_bytes = 0,
                8 => v.size_bytes = u64::MAX,
                9 => v.chunk_bytes = 0,
                10 => v.chunk_bytes = 4096,
                11 => v.chunk_bytes = 2 << 30,
                12 => v.chunk_bytes = (1 << 20) + 4096,
                13 => v.size_bytes = 65_537 << 20,
                14 => v.size_bytes = 3882 << 20,
                15 => v.replicas = u32::MAX,
                16 => v.min_isr = 0,
                17 => v.chunks.push(v.chunks[0].clone()),
                _ => v.target = "bad\nnode".into(),
            }
            f.refresh(v);
            let rt = &f.engine.targets["v"];
            assert_eq!(rt.view, before, "case {case}");
            assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
            assert!(rt.sm.accepts_meta_reply(f.refresh_req));
        }
        let mut f = Fixture::new(7);
        let mut v = f.volume.clone();
        v.target = "fl-b".into();
        f.refresh(v);
        assert!(f.engine.targets["v"].sm.accepts_meta_reply(f.refresh_req));
    }

    /// The volume grew by a chunk on fl-a and fl-z since the attach, and chunk 0's record changed:
    /// it moves to a node that no earlier view named.
    fn grown(f: &Fixture) -> pb::Volume {
        let mut v = f.volume.clone();
        v.chunks = f.shrunk(4);
        v.chunks[0].moving_from = "fl-b".into();
        v.chunks[0].moving_to = "fl-c".into();
        let new = ["fl-a", "fl-z"].map(String::from).to_vec();
        v.chunks.push(pb::ChunkMeta {
            replicas: new.clone(),
            isr: new,
            ..Default::default()
        });
        v.size_bytes += v.chunk_bytes;
        v
    }

    /// The target takes the changes of its own chunks, and nothing of the one it does not serve.
    #[test]
    fn a_prefix_change_that_comes_with_a_grown_view_is_adopted() {
        for identity in [false, true] {
            let mut f = Fixture::new(7);
            let mut v = grown(&f);
            if identity {
                f.identity();
                (v.identity_schema, v.first_epoch) = (2, 1);
                for c in &mut v.chunks {
                    c.identity_schema = 2;
                    c.replica_refs = c.replicas.drain(..).map(|n| store_of(&n, 81)).collect();
                    c.isr_refs = c.isr.drain(..).map(|n| store_of(&n, 81)).collect();
                }
                let c = &mut v.chunks[0];
                c.moving_from_ref = Some(store_of(&std::mem::take(&mut c.moving_from), 81));
                c.moving_to_ref = Some(store_of(&std::mem::take(&mut c.moving_to), 81));
                c.move_operation = vec![8; 16];
                c.move_kind = pb::MoveKind::Move as i32;
                v.chunks[2].initial_pending_refs = v.chunks[2].replica_refs.clone();
                v.chunks[2].initial_operation = vec![9; 16];
            }
            f.refresh(v);
            let rt = &f.engine.targets["v"];
            assert!(!rt.sm.accepts_meta_reply(f.refresh_req), "not taken");
            assert!(!rt.sm.is_deposed());
            assert_eq!((rt.size, rt.view.chunks.len()), (2 << 20, 2));
            assert_eq!(rt.members.rows().len(), if identity { 2 } else { 0 });
            assert_eq!(rt.nodes, ["fl-a", "fl-b", "fl-c"]);
            for c in &rt.view.chunks {
                assert_eq!((c.isr_ver, &c.isr), (4, &[0].into()));
            }
            assert_eq!(rt.view.chunks[0].moving, Some((1, 2)));
        }
    }

    /// Each view carries a change of chunk 0 that would be adopted, with a new name.
    #[test]
    fn a_malformed_refresh_is_refused() {
        type Case = (&'static str, fn(&mut pb::Volume));
        let cases: [Case; 13] = [
            ("an earlier epoch", |v| v.epoch = 6),
            ("another target", |v| v.target = "fl-b".into()),
            ("a smaller size", |v| {
                v.chunks.truncate(1);
                v.size_bytes = 1 << 20;
            }),
            ("part of a chunk", |v| v.size_bytes += BLOCK as u64),
            ("a record missing", |v| v.size_bytes += 1 << 20),
            ("a record too many", |v| {
                v.chunks.push(v.chunks[2].clone());
            }),
            ("records without a size", |v| v.size_bytes = 2 << 20),
            ("larger chunks", |v| {
                v.chunks.pop();
                v.chunk_bytes = 2 << 20;
                v.size_bytes = 4 << 20;
            }),
            ("another replica count", |v| {
                v.replicas = 3;
                for c in &mut v.chunks {
                    c.replicas.push("fl-d".into());
                }
            }),
            ("another minimum ISR", |v| {
                v.min_isr = 2;
                for c in &mut v.chunks {
                    c.isr = c.replicas.clone();
                }
            }),
            ("a bad name in the new chunk", |v| {
                v.chunks[2].replicas[1] = "bad\nnode".into();
            }),
            ("a new chunk without an ISR", |v| v.chunks[2].isr.clear()),
            ("too large", |v| {
                v.chunks.resize(3882, v.chunks[2].clone());
                v.size_bytes = 3882 << 20;
            }),
        ];
        for (case, change) in cases {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let mut v = grown(&f);
            change(&mut v);
            f.refresh(v);
            let rt = &f.engine.targets["v"];
            assert_eq!((&rt.view, rt.size), (&before, 2 << 20), "{case}");
            assert_eq!(rt.nodes, ["fl-a", "fl-b"], "{case}");
            assert!(rt.sm.accepts_meta_reply(f.refresh_req), "{case}");
            let listed = waiting(&f, |w| matches!(w, MetaWait::Nodes { .. }));
            assert!(listed.is_none(), "{case}");
        }
    }

    /// An attach waits for the local session, but not on a node without room for the volume.
    #[test]
    fn only_a_refusal_for_slots_publishes_the_attach() {
        for (reason, published) in [
            (NO_SLOTS, true),
            (GRANT_CHANGED, false),
            (INITIAL_REOPEN, false),
            ("geometry", false),
            ("size", false),
            ("grant", false),
            ("initial", false),
            ("fence", false),
            ("stale", false),
        ] {
            let mut f = Fixture::new(1);
            f.engine.retry_hello(Instant::now(), "v", 0);
            f.engine
                .pending_attached
                .insert("v".into(), (1, 7, 2 << 20));
            let id = *f.engine.pending_hello.keys().next().unwrap();
            f.engine.fail_hello(Instant::now(), id, reason);
            let out = f.engine.take_output();
            let attached = |o: &Output| {
                matches!(o, Output::Attached { volume, generation: 1, epoch: 7, size }
                    if volume == "v" && *size == 2 << 20)
            };
            assert_eq!(out.iter().any(attached), published, "{reason}");
        }
    }

    /// The committed size of the grant reaches the replica, and its refusal ends the Hello.
    #[test]
    fn a_session_of_another_size_than_the_committed_is_refused_for_good() {
        for (committed, chunk, opened) in [
            (1 << 20, 1 << 20, false),
            (2 << 20, 2 << 20, false),
            (2 << 20, 1 << 20, true),
            (0, 0, true),
        ] {
            let mut f = Fixture::new(1);
            let chunks = f.engine.service.store().chunks();
            (f.volume.size_bytes, f.volume.chunk_bytes) = (committed, chunk);
            f.engine
                .pending_attached
                .insert("v".into(), (1, 7, 2 << 20));
            f.engine.take_output();
            f.engine.retry_hello(Instant::now(), "v", 0);
            assert_eq!(f.engine.pending_hello.len(), 1);
            for _ in 0..3 {
                let waiting = |w: &MetaWait| {
                    matches!(
                        w,
                        MetaWait::OpenGrant { .. }
                            | MetaWait::GrantPage { .. }
                            | MetaWait::FinishGrant { .. }
                    )
                };
                let id = f.engine.meta_waits.iter().find(|(_, w)| waiting(w));
                let id = *id.expect("the grant goes on").0;
                let answer = f.grant_answer(id);
                f.engine.handle(Input::Meta { id, answer });
            }
            let kept = f.engine.service.store().chunks() == chunks;
            assert_eq!(kept, !opened, "{committed} {chunk}");
            if !opened {
                assert!(f.engine.pending_hello.is_empty(), "sent again at once");
                let out = f.engine.take_output();
                assert!(!out.iter().any(|o| matches!(o, Output::Attached { .. })));
            }
        }
    }

    /// The first row introduces a legal new peer; a bad later row must not leave that
    /// peer in the runtime map before the complete payload has been validated.
    fn malformed_memberships(base: &[pb::ChunkMeta]) -> Vec<(&'static str, Vec<pb::ChunkMeta>)> {
        let mut cases = Vec::new();
        for case in 0..16 {
            let mut chunks = base.to_vec();
            chunks[0].replicas = vec!["fl-a".into(), "new-peer".into()];
            chunks[0].isr = vec!["fl-a".into()];
            chunks[0].isr_ver = 100;
            let c = &mut chunks[1];
            let name = match case {
                0 => {
                    c.replicas.clear();
                    "empty replicas"
                }
                1 => {
                    c.replicas.pop();
                    "short replicas"
                }
                2 => {
                    c.replicas.push("extra".into());
                    "extra replicas without move"
                }
                3 => {
                    c.replicas[1] = c.replicas[0].clone();
                    "duplicate replicas"
                }
                4 => {
                    c.replicas[1] = "bad\nnode".into();
                    "invalid replica id"
                }
                5 => {
                    c.isr.clear();
                    "empty ISR"
                }
                6 => {
                    c.isr.push("fl-a".into());
                    "duplicate ISR"
                }
                7 => {
                    c.isr = vec!["outsider".into()];
                    "ISR outside replicas"
                }
                8 => {
                    c.moving_from = "fl-b".into();
                    "missing move destination"
                }
                9 => {
                    c.moving_to = "fl-c".into();
                    "missing move source"
                }
                10 => {
                    c.moving_from = "fl-b".into();
                    c.moving_to = "fl-b".into();
                    "self move"
                }
                11 => {
                    c.moving_from = "outsider".into();
                    c.moving_to = "fl-c".into();
                    "unplaced move source"
                }
                12 => {
                    c.moving_from = "fl-b".into();
                    c.moving_to = "bad/node".into();
                    "invalid move id"
                }
                13 => {
                    c.replicas.push("fl-c".into());
                    c.moving_from = "fl-b".into();
                    c.moving_to = "fl-d".into();
                    "grown move omits destination"
                }
                14 => {
                    c.moving_from = "fl-a".into();
                    c.moving_to = "fl-b".into();
                    "planned move destination already placed"
                }
                _ => {
                    c.replicas[1] = "x".repeat(129);
                    "overlong node id"
                }
            };
            cases.push((name, chunks));
        }
        cases
    }

    #[test]
    fn every_metadata_membership_refusal_precedes_peer_cache_and_core_mutation() {
        let base = Fixture::new(7).volume;
        for (case, chunks) in malformed_memberships(&base.chunks) {
            let mut initial = base.clone();
            initial.chunks = chunks.clone();
            assert!(validate_volume("v", &initial).is_err(), "initial {case}");
            let mut f = Fixture::new(7);
            f.engine.targets.clear();
            let before = f.engine.service.store().device().mutations();
            let error = f
                .engine
                .prepare_target(
                    Instant::now(),
                    "v",
                    Attaching {
                        generation: 1,
                        kind: Kind::Client,
                        attempt: 1,
                        proof: proof(),
                        authority: AttachmentAuthority::Normal,
                        volume: Some(initial.clone()),
                        nodes: Some(vec![]),
                        page: None,
                    },
                )
                .err()
                .expect("invalid target accepted");
            assert!(error.contains("membership"), "initial {case}: {error}");
            assert!(f.engine.targets.is_empty());
            assert_eq!(f.engine.service.store().device().mutations(), before);
            for id in [ISR, REFRESH] {
                for epoch in [6, 7] {
                    let mut f = Fixture::new(7);
                    let rt = &f.engine.targets["v"];
                    let before = (rt.view.clone(), rt.nodes.clone(), rt.addrs.clone());
                    if id == ISR {
                        f.isr(chunks.clone(), epoch);
                    } else {
                        let mut v = initial.clone();
                        v.epoch = epoch;
                        f.refresh(v);
                    }
                    let rt = &f.engine.targets["v"];
                    assert_eq!(
                        (rt.view.clone(), rt.nodes.clone(), rt.addrs.clone()),
                        before,
                        "{case}, reply {id}, epoch {epoch}"
                    );
                    assert!(rt.sm.accepts_meta_reply(if id == ISR {
                        f.isr_req
                    } else {
                        f.refresh_req
                    }));
                    assert!(!rt.sm.is_deposed());
                    assert!(f.engine.take_output().is_empty(), "{case}");
                }
            }
        }
    }

    #[test]
    fn initial_geometry_and_identity_refuse_before_target_or_replica_creation() {
        for case in 0..15 {
            let mut f = Fixture::new(7);
            f.engine.targets.clear();
            let mut v = f.volume.clone();
            match case {
                0 => v.size_bytes = 0,
                1 => v.chunk_bytes = 0,
                2 => v.chunk_bytes = 4096,
                3 => v.chunk_bytes = 2 << 30,
                4 => v.size_bytes = u64::MAX,
                5 => v.size_bytes += 4096,
                6 => v.size_bytes = 65_537 << 20,
                7 => v.size_bytes = 3_882 << 20, // RF2's first over-budget count.
                8 => v.replicas = u32::MAX,
                9 => v.min_isr = 0,
                10 => v.min_isr = 3,
                11 => v.chunks.clear(),
                12 => v.chunks.push(v.chunks[0].clone()),
                13 => v.id = "different-volume".into(),
                _ => v.target = "bad/node".into(),
            }
            let before = f.engine.service.store().chunks();
            let result = f.engine.prepare_target(
                Instant::now(),
                "v",
                Attaching {
                    generation: 1,
                    kind: Kind::Client,
                    attempt: 1,
                    proof: proof(),
                    authority: AttachmentAuthority::Normal,
                    volume: Some(v),
                    nodes: Some(vec![]),
                    page: None,
                },
            );
            let error = result.err().expect("invalid target accepted");
            assert!(
                !error.contains("token"),
                "case {case}: geometry must fail first: {error}"
            );
            assert!(f.engine.targets.is_empty());
            assert_eq!(f.engine.service.store().chunks(), before);
        }
    }

    #[test]
    fn generic_refresh_rejects_even_self_consistent_immutable_geometry_changes() {
        for case in 0..4 {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let mut v = f.volume.clone();
            match case {
                0 => {
                    v.size_bytes /= 2;
                    v.chunks.pop();
                }
                1 => {
                    v.chunk_bytes *= 2;
                    v.chunks.pop();
                }
                2 => {
                    v.replicas = 3;
                    for c in &mut v.chunks {
                        c.replicas.push("fl-c".into());
                    }
                }
                _ => v.min_isr = 2,
            }
            assert!(
                validate_volume("v", &v).is_ok(),
                "valid geometry case {case}"
            );
            f.refresh(v);
            let rt = &f.engine.targets["v"];
            assert_eq!(rt.view, before);
            assert_eq!(rt.nodes, ["fl-a", "fl-b"]);
            assert!(rt.sm.accepts_meta_reply(f.refresh_req));
        }
    }

    #[test]
    fn isr_saved_indices_are_unique_bounded_and_reply_rows_remain_positional() {
        for indices in [
            vec![],
            vec![0, 0],
            vec![0, 2],
            vec![u32::MAX, 0],
            vec![0; MAX_CHANGES_PER_REQUEST + 1],
        ] {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let MetaWait::Isr { chunks, .. } = f.engine.meta_waits.get_mut(&ISR).unwrap() else {
                unreachable!()
            };
            *chunks = indices.clone();
            f.isr(vec![f.shrunk(4)[0].clone(); indices.len()], 7);
            let rt = &f.engine.targets["v"];
            assert_eq!(rt.view, before, "indices {indices:?}");
            assert!(rt.sm.accepts_meta_reply(f.isr_req));
        }
        let mut f = Fixture::new(7);
        let MetaWait::Isr { chunks, .. } = f.engine.meta_waits.get_mut(&ISR).unwrap() else {
            unreachable!()
        };
        *chunks = vec![1, 0];
        let mut rows = f.shrunk(4);
        rows[1].isr_ver = 5;
        f.isr(rows, 7);
        let rt = &f.engine.targets["v"];
        assert_eq!(rt.view.chunks[1].isr_ver, 4);
        assert_eq!(rt.view.chunks[0].isr_ver, 5);
        assert!(!rt.sm.accepts_meta_reply(f.isr_req));
    }

    #[test]
    fn legal_move_stages_are_adopted_from_refresh_and_isr_replies() {
        for id in [ISR, REFRESH] {
            for stage in 0..3 {
                let mut f = Fixture::new(7);
                let mut v = f.volume.clone();
                for c in &mut v.chunks {
                    c.isr_ver = 100;
                    c.moving_from = "fl-b".into();
                    c.moving_to = "fl-c".into();
                    if stage >= 1 {
                        c.replicas.push(c.moving_to.clone());
                    }
                    if stage == 2 {
                        c.isr.push(c.moving_to.clone());
                    }
                }
                assert!(validate_volume("v", &v).is_ok());
                if id == ISR {
                    f.isr(v.chunks, v.epoch);
                } else {
                    f.refresh(v);
                }
                let rt = &f.engine.targets["v"];
                assert_eq!(rt.nodes, ["fl-a", "fl-b", "fl-c"]);
                for c in &rt.view.chunks {
                    assert_eq!(c.isr_ver, 100);
                    assert_eq!(c.moving, Some((1, 2)));
                    assert_eq!(
                        c.replicas,
                        if stage == 0 {
                            vec![0, 1]
                        } else {
                            vec![0, 1, 2]
                        }
                    );
                    assert_eq!(
                        c.isr,
                        if stage == 2 {
                            [0, 1, 2].into()
                        } else {
                            [0, 1].into()
                        }
                    );
                }
                assert!(!rt.sm.accepts_meta_reply(if id == ISR {
                    f.isr_req
                } else {
                    f.refresh_req
                }));
                assert!(!rt.sm.is_deposed());
            }
        }
    }

    #[test]
    fn valid_concentrated_and_moving_views_at_every_rf_cap() {
        for (rf, count) in (1..=5).zip([5136, 3880, 3118, 2606, 2238]) {
            let mut v = Fixture::new(7).volume;
            v.size_bytes = count * (1 << 30);
            v.chunk_bytes = 1 << 30;
            v.replicas = rf;
            v.min_isr = rf;
            let members: Vec<_> = (0..rf).map(|i| format!("n{i}")).collect();
            let mut c = pb::ChunkMeta {
                replicas: members.clone(),
                isr: members,
                isr_ver: u64::MAX,
                ..Default::default()
            };
            v.chunks = vec![c.clone(); count as usize];
            assert_eq!(validate_volume("v", &v).unwrap().chunks, count as u32);
            // Requested moves may have only R members; in-progress moves have R+1.
            c.moving_from = "n0".into();
            c.moving_to = format!("n{rf}");
            v.chunks.fill(c.clone());
            assert!(validate_volume("v", &v).is_ok());
            c.replicas.push(c.moving_to.clone());
            v.chunks.fill(c.clone());
            assert!(validate_volume("v", &v).is_ok());
            c.isr = c.replicas.clone();
            v.chunks.fill(c.clone());
            assert!(validate_volume("v", &v).is_ok());
            v.chunks.push(c);
            v.size_bytes += 1 << 30;
            assert!(validate_volume("v", &v).unwrap_err().contains("budget"));
        }
    }

    #[test]
    fn equal_version_refresh_changes_only_the_requested_move() {
        let mut f = Fixture::new(7);
        let mut v = f.volume.clone();
        v.chunks[0].isr = vec!["fl-b".into()];
        v.chunks[0].moving_from = "fl-b".into();
        v.chunks[0].moving_to = "fl-c".into();
        f.refresh(v);
        let rt = &f.engine.targets["v"];
        assert_eq!(rt.view.chunks[0].isr, [0, 1].into());
        assert_eq!(rt.view.chunks[0].replicas, vec![0, 1]);
        assert_eq!(rt.view.chunks[0].moving, Some((1, 2)));
    }

    #[test]
    fn lower_epoch_metadata_cannot_install_newer_chunk_versions() {
        for id in [ISR, REFRESH] {
            let mut f = Fixture::new(7);
            let before = f.engine.targets["v"].view.clone();
            let chunks = f.shrunk(999);
            if id == ISR {
                f.isr(chunks, 6);
            } else {
                let mut v = f.volume.clone();
                v.epoch = 6;
                v.chunks = chunks;
                f.refresh(v);
            }
            assert_eq!(f.engine.targets["v"].view, before);
        }
    }

    #[test]
    fn hello_adapters_preserve_the_captured_chunk_set_instead_of_cached_placement() {
        for peer in [0, 1] {
            let mut f = Fixture::new(7);
            let (net, commands) = crate::net::Net::test_channel(f.engine.clock.clone());
            f.engine.net = net;
            let rt = f.engine.targets.get_mut("v").unwrap();
            let mut original = rt.view.clone();
            original.chunks[0].replicas = vec![1 - peer];
            original.chunks[0].isr = [1 - peer].into();
            let mut sm = Target::new(0, 0, &original, f.engine.cfg.timing, 1, 0);
            let hello = sm
                .take_output()
                .into_iter()
                .find_map(|out| match out {
                    TOut::Send { to, msg }
                        if to == peer && matches!(msg.body, Request::Hello { .. }) =>
                    {
                        Some(msg)
                    }
                    _ => None,
                })
                .unwrap();
            let Request::Hello { chunks } = &hello.body else {
                unreachable!()
            };
            assert_eq!(chunks, &[1]);
            let captured = chunks.clone();
            let ids = (hello.req, hello.epoch, hello.session);
            rt.sm = sm;
            // Its cached view now places this peer on both chunks, after the Hello was made.
            assert!(rt.view.chunks.iter().all(|c| c.replicas.contains(&peer)));
            f.engine.send_from_target(Instant::now(), "v", peer, hello);
            if peer == 0 {
                let pending = f
                    .engine
                    .pending_hello
                    .values()
                    .next()
                    .expect("local Hello starts identity bootstrap");
                let attempt = f
                    .engine
                    .service
                    .hello_attempt(*f.engine.pending_hello.keys().next().expect("bootstrap id"))
                    .expect("local attempt");
                assert_eq!(
                    attempt.hello.chunks, captured,
                    "local Hello must preserve the captured set"
                );
                assert_eq!(pending.volume, "v");
                assert!(
                    f.engine.service.store().chunks().is_empty(),
                    "authorization precedes create"
                );
                assert!(
                    commands.try_recv().is_err(),
                    "local Hello does not use the network"
                );
            } else {
                let NetCommand::Connect { node, hello, .. } =
                    commands.try_recv().expect("actual outgoing Connect")
                else {
                    panic!("not a Connect command")
                };
                assert_eq!(node, "fl-b");
                assert!(
                    matches!(*hello, Frame::HelloIdentity { req, epoch, session, size, chunk_size, ref chunks, .. }
                    if (req, epoch, session) == ids && size == 2 << 20 && chunk_size == 1 << 20 && *chunks == captured)
                );
                assert!(commands.try_recv().is_err());
            }
        }
    }
    #[test]
    fn first_clock_fault_while_settling_a_queued_request_does_not_panic() {
        let mut f = Fixture::new(1);
        f.engine.out.clear();
        let accepted = Accepted {
            peer_node: "fl-a".into(),
            req: 1,
            epoch: 8,
            session: 1,
            claims: Claims {
                volume: "v".into(),
                epoch: 8,
                node: "fl-a".into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
            },
            size: 2 << 20,
            chunk_size: 1 << 20,
            chunks: vec![0],
        };
        let (sref, _) = f.engine.service.hello(&accepted).unwrap();
        let (tx, _rx) = channel::unbounded();
        f.engine.conns.insert(
            90,
            LiveConn {
                session: sref,
                replies: tx,
                peer: "fl-a".into(),
                volume: "v".into(),
                assignment_bytes: 0,
            },
        );
        f.engine.handle(Input::Net(NetEvent::Request {
            conn: 90,
            frame: Frame::Read {
                req: 2,
                chunk: 0,
                ext: Extent::new(0, 1),
            },
        }));
        assert_eq!(f.engine.local.len(), 1);
        assert!(f.engine.committing.is_empty() && f.engine.staged.is_none());
        f.clock.fail_after(1); // outer handle admits; flush_local first observes the fault.
        let (tx, _rx) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 91,
            accepted: Box::new(opened_identity(
                "v",
                "fl-a",
                8,
                1,
                2 << 20,
                1 << 20,
                vec![0],
            )),
            replies: tx,
        }));
        assert!(!f.engine.clock.status().is_healthy());
        assert!(f.engine.local.is_empty() && f.engine.conns.is_empty());
        assert_eq!(f.engine.clock.status().generation.number(), 1);
    }

    #[test]
    fn clock_fault_keeps_only_consistently_prepermitted_piece_done_pairs() {
        let mut f = Fixture::new(1);
        f.engine.out.clear();
        let domain = f.engine.clock_domain().clone();
        let sample = domain.observer().sample().unwrap();
        let generation = sample.generation();
        let permit = domain.success_permit(sample).unwrap();
        f.engine.out.push(Output::Piece {
            generation: 1,
            clock_generation: generation,
            op: 9001,
            at: 0,
            data: vec![1; 4096].into(),
        });
        f.engine.out.push(Output::Done {
            generation: 1,
            op: 9001,
            result: Ok(None),
            permit: Some(permit),
        });
        f.engine.out.push(Output::Piece {
            generation: 1,
            clock_generation: generation,
            op: 9002,
            at: 0,
            data: vec![2; 4096].into(),
        });
        domain.quarantine(crate::clock::ClockFault::SampleFailed);
        let outputs = f.engine.take_output();
        assert_eq!(outputs.len(), 2);
        assert!(matches!(&outputs[0], Output::Piece { op: 9001, .. }));
        assert!(matches!(
            &outputs[1],
            Output::Done {
                generation: _,
                op: 9001,
                result: Ok(_),
                permit: Some(_)
            }
        ));
        assert!(f.engine.targets.is_empty());
        assert!(f.engine.meta_waits.is_empty());
        f.engine.handle(Input::Meta {
            id: ISR,
            answer: Answer::ChangeIsr(pb::ChangeIsrResponse {
                applied: true,
                epoch: 7,
                chunks: f.shrunk(99),
            }),
        });
        assert!(f.engine.targets.is_empty());
        assert!(f.engine.take_output().is_empty());
        assert_eq!(domain.status().generation.number(), 1);
    }
    #[test]
    fn replica_deletion_advances_one_bounded_batch_and_keeps_admission_closed() {
        let mut f = Fixture::new(1);
        let dev = MemDevice::new(16 << 30);
        Store::format(
            &dev,
            &FormatOptions {
                disk_uuid: Uuid([15; 16]),
                cluster_uuid: Uuid::NIL,
                format_nonce: 15,
                created_unix_secs: 0,
                layout: LayoutParams {
                    journal_size: Some(16 << 20),
                    ..Default::default()
                },
                label: String::new(),
            },
        )
        .unwrap();
        f.engine.service = ReplicaService::new(Store::open(dev, StoreConfig::default()).unwrap());
        let accepted = Accepted {
            peer_node: "fl-b".into(),
            req: 1,
            epoch: 7,
            session: 1,
            claims: Claims {
                volume: "w".into(),
                epoch: 7,
                node: "fl-b".into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
            },
            size: (DELETE_CHUNKS_PER_TURN as u64 + 1) << 20,
            chunk_size: 1 << 20,
            chunks: (0..=DELETE_CHUNKS_PER_TURN as u32).collect(),
        };
        f.engine.service.hello(&accepted).unwrap();
        let (reply, answer) = mpsc::channel();
        let completed = Arc::new(std::sync::atomic::AtomicBool::new(false));
        f.engine.handle(Input::DeleteReplicas {
            volume: "w".into(),
            reply: DeleteReply::tracked(reply, completed.clone()),
        });
        assert_eq!(
            f.engine.service.store().chunks().len(),
            DELETE_CHUNKS_PER_TURN + 1
        );
        assert!(answer.try_recv().is_err());
        f.engine.turn();
        assert_eq!(f.engine.service.store().chunks().len(), 1);
        assert!(!completed.load(Ordering::Acquire));
        assert!(f.engine.targets.contains_key("v"));
        let (reply, second) = mpsc::channel();
        f.engine.handle(Input::DeleteReplicas {
            volume: "w".into(),
            reply: reply.into(),
        });
        assert!(
            second
                .try_recv()
                .unwrap()
                .unwrap_err()
                .contains("under way")
        );
        f.engine.handle(Input::Attach {
            kind: Kind::Client,
            volume: "w".into(),
            proof: proof(),
            generation: 2,
        });
        assert!(f.engine.take_output().iter().any(|o| matches!(o, Output::AttachFailed { volume, why, .. } if volume == "w" && why.contains("pending deletion"))));
        let (replies, peer) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 900,
            accepted: Box::new(opened_identity(
                "w",
                "fl-b",
                7,
                1,
                (DELETE_CHUNKS_PER_TURN as u64 + 1) << 20,
                1 << 20,
                (0..=DELETE_CHUNKS_PER_TURN as u32).collect(),
            )),
            replies,
        }));
        assert!(
            matches!(peer.try_recv().unwrap(), Reply::Close(why) if why.contains("pending deletion"))
        );
        // A timed-out caller no longer waits, but the next turn still finishes the deletion.
        drop(answer);
        f.engine.turn();
        assert!(completed.load(Ordering::Acquire));
        assert!(f.engine.deleting.is_none());
        assert!(!f.engine.pending_delete.contains("w"));
        assert!(f.engine.service.store().chunks().is_empty());
    }

    #[test]
    fn clock_fault_ends_delete_reply_but_preserves_pending_fence() {
        let mut f = Fixture::new(1);
        let (reply, answer) = mpsc::channel();
        f.engine.handle(Input::DeleteReplicas {
            volume: "w".into(),
            reply: reply.into(),
        });
        assert!(f.engine.deleting.is_some());
        f.clock.fail_after(0);
        f.engine.turn();
        assert!(
            answer
                .try_recv()
                .unwrap()
                .unwrap_err()
                .contains("clock quarantined")
        );
        assert!(f.engine.deleting.is_none());
        assert!(f.engine.pending_delete.contains("w"));
    }

    #[test]
    fn out_of_space_during_delete_keeps_fenced_admission_and_retries_the_live_store() {
        // Deletions themselves allocate no pages. Inject exactly the nonpoisoning Store
        // error at the delete-step boundary, rather than mislabeling ENOSPC I/O (poisoning).
        let mut f = Fixture::new(1);
        let accepted = Accepted {
            peer_node: "fl-b".into(),
            req: 1,
            epoch: 7,
            session: 1,
            claims: Claims {
                volume: "w".into(),
                epoch: 7,
                node: "fl-b".into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
            },
            size: 2 << 20,
            chunk_size: 1 << 20,
            chunks: vec![0, 1],
        };
        f.engine.service.hello(&accepted).unwrap();
        let (reply, answer) = mpsc::channel();
        f.engine.handle(Input::DeleteReplicas {
            volume: "w".into(),
            reply: reply.into(),
        });
        f.engine.service.delete_fault =
            Some(flaminio_store::StoreError::OutOfSpace("metadata page pool"));
        f.engine.turn();
        let why = answer.try_recv().unwrap().unwrap_err();
        assert!(why.contains("metadata page pool"), "{why}");
        assert!(f.engine.deleting.is_none());
        assert!(f.engine.pending_delete.contains("w"));
        assert_eq!(f.engine.service.store().chunks().len(), 2);
        assert_eq!(f.engine.service.volume_fence("w"), u64::MAX);
        assert_eq!(f.engine.attachment_generation("v"), Some(1));
        f.engine.handle(Input::Attach {
            kind: Kind::Client,
            volume: "w".into(),
            generation: 2,
            proof: proof(),
        });
        assert!(f.engine.take_output().iter().any(|o| matches!(o,
            Output::AttachFailed { volume, why, .. } if volume == "w" && why.contains("pending deletion")
        )));
        let (replies, peer) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 901,
            accepted: Box::new(opened_identity(
                "w",
                "fl-b",
                7,
                1,
                2 << 20,
                1 << 20,
                vec![0, 1],
            )),
            replies,
        }));
        assert!(
            matches!(peer.try_recv().unwrap(), Reply::Close(why) if why.contains("pending deletion"))
        );
        // No reopen, replacement store, or clearing of pending state: begin_delete runs
        // again on the same live store and its durable MAX fence, then the turn completes.
        let (reply, answer) = mpsc::channel();
        f.engine.handle(Input::DeleteReplicas {
            volume: "w".into(),
            reply: reply.into(),
        });
        assert!(f.engine.deleting.is_some());
        f.engine.turn();
        assert_eq!(answer.try_recv().unwrap().unwrap(), 2);
        assert!(!f.engine.pending_delete.contains("w"));
        assert!(f.engine.service.store().chunks().is_empty());
        assert_eq!(f.engine.attachment_generation("v"), Some(1));
    }

    #[test]
    fn stale_attachment_generation_cannot_submit_or_detach_a_current_target() {
        let mut f = Fixture::new(1);
        f.engine.out.clear();
        f.engine.handle(Input::Io {
            volume: "v".into(),
            generation: 2,
            op: 9007,
            io: Io::Read {
                offset: 0,
                len: 4096,
            },
        });
        let out = f.engine.take_output();
        assert!(matches!(
            &out[..],
            [Output::Done {
                generation: 2,
                op: 9007,
                result: Err(IoError::NotAttached),
                permit: None,
            }]
        ));
        f.engine.handle(Input::Detach {
            volume: "v".into(),
            generation: 2,
        });
        assert_eq!(f.engine.attachment_generation("v"), Some(1));
        assert_eq!(
            f.engine.take_output(),
            vec![Output::Detached {
                volume: "v".into(),
                generation: 2
            }]
        );
        f.engine.handle(Input::Detach {
            volume: "v".into(),
            generation: 1,
        });
        assert_eq!(f.engine.attachment_generation("v"), None);
        assert_eq!(
            f.engine.take_output(),
            vec![Output::Detached {
                volume: "v".into(),
                generation: 1
            }]
        );
    }

    fn attach_metadata_without_mark(f: &mut Fixture, generation: u64, fail_metadata: bool) {
        attach_authorized_metadata_without_mark(f, generation, fail_metadata, None);
    }

    fn attach_authorized_metadata_without_mark(
        f: &mut Fixture,
        generation: u64,
        fail_metadata: bool,
        authorized: Option<(VerifiedHandoff, AttachmentAuthority)>,
    ) {
        f.engine.targets.clear();
        f.engine.meta_waits.clear();
        f.engine.out.clear();
        f.engine.handle(match authorized {
            Some((proof, authority)) => Input::AttachOperation {
                volume: "v".into(),
                generation,
                proof,
                authority,
            },
            None => Input::Attach {
                kind: Kind::Client,
                volume: "v".into(),
                generation,
                proof: proof(),
            },
        });
        let waits: Vec<_> = f
            .engine
            .meta_waits
            .iter()
            .filter_map(|(&id, wait)| match wait {
                MetaWait::Attach { part, .. } => Some((id, *part)),
                _ => None,
            })
            .collect();
        if waits.is_empty() {
            return; // A malformed proof is refused synchronously before metadata calls.
        }
        assert_eq!(waits.len(), 2);
        for (id, part) in waits {
            let answer = if fail_metadata && part == 0 {
                Answer::Failed {
                    code: flaminio_metaclient::Code::Unavailable,
                    message: "metadata down".into(),
                }
            } else if part == 0 {
                Answer::GetVolume(pb::GetVolumeResponse {
                    volume: Some(f.volume.clone()),
                })
            } else {
                Answer::ListNodes(pb::ListNodesResponse {
                    nodes: ["fl-a", "fl-b"]
                        .into_iter()
                        .map(|id| pb::Node {
                            id: id.into(),
                            address: "127.0.0.1:1".into(),
                            store_uuid: flaminio_format::Uuid([81; 16]).to_string(),
                            store_generation: 1,
                            ..Default::default()
                        })
                        .collect(),
                })
            };
            f.engine.handle(Input::Meta { id, answer });
        }
    }

    fn opened_identity(
        volume: &str,
        peer: &str,
        epoch: u64,
        session: u64,
        size: u64,
        chunk_size: u64,
        chunks: Vec<u32>,
    ) -> AcceptedIdentity {
        AcceptedIdentity {
            peer_node: peer.into(),
            req: 1,
            epoch,
            session,
            first_epoch: 1,
            profile: Profile::Ordinary,
            mode: 0,
            claims: IdentityClaims {
                volume: volume.into(),
                epoch,
                node: peer.into(),
                issued_at: 0,
                first_epoch: 1,
                legacy_incarnation: [0; 16],
                version: 2,
            },
            size,
            chunk_size,
            chunks,
            receiver_node: "fl-a".into(),
            store: [81; 16],
            store_generation: 1,
            volume: volume.into(),
            token: Vec::new(),
        }
    }

    const INITIALIZATION_OP: &str = "00112233-4455-4677-8899-aabbccddeeff";

    fn private_proof(
        operation: &str,
        first_epoch: u64,
        nonce: [u8; 32],
    ) -> (VerifiedHandoff, AttachmentAuthority) {
        use ring::signature::{Ed25519KeyPair, KeyPair};
        let signer = Ed25519KeyPair::from_seed_unchecked(&[83; 32]).unwrap();
        let key = flaminio_net::token::TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
        let token = proof().capability().to_vec();
        let mut ticket = b"FLCI\x01\x00\x01v".to_vec();
        ticket.extend_from_slice(&first_epoch.to_be_bytes());
        ticket.extend_from_slice(&7u64.to_be_bytes());
        ticket.extend_from_slice(b"\x00\x04fl-a");
        let hex = operation.replace('-', "");
        for pair in hex.as_bytes().chunks_exact(2) {
            ticket.push(u8::from_str_radix(std::str::from_utf8(pair).unwrap(), 16).unwrap());
        }
        ticket.push(2);
        ticket.extend_from_slice(signer.sign(&ticket).as_ref());
        let mut handoff = b"FLCH\x01\x02".to_vec();
        handoff.extend_from_slice(&nonce);
        handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
        handoff.extend_from_slice(signer.sign(&handoff).as_ref());
        (
            key.verify_handoff(&token, &handoff, &nonce, Purpose::Initialization)
                .unwrap(),
            AttachmentAuthority::Initialization(key.verify_initialization(&ticket).unwrap()),
        )
    }

    #[test]
    fn operation_public_admission_requires_positive_current_authority_before_any_target_effect() {
        let base = Fixture::new(1).volume;
        let mut cases = vec![];
        let mut push = |name: &str, change: fn(&mut pb::Volume)| {
            let mut v = base.clone();
            change(&mut v);
            cases.push((name.to_owned(), v));
        };
        push("missing", |v| v.initialization = None);
        push("unknown desired enum", |v| v.use_profile = 99);
        push("unknown effective enum", |v| {
            v.initialization.as_mut().unwrap().effective_profile = 99
        });
        push("unknown phase enum", |v| {
            v.initialization.as_mut().unwrap().state = 99
        });
        push("zero incarnation", |v| {
            v.initialization.as_mut().unwrap().first_epoch = 0
        });
        push("wrong incarnation", |v| {
            v.initialization.as_mut().unwrap().first_epoch = 2
        });
        push("raw with history", |v| {
            v.initialization.as_mut().unwrap().operation = INITIALIZATION_OP.into()
        });
        push("raw wrong mode", |v| {
            v.initialization.as_mut().unwrap().effective_profile = pb::UseProfile::Ext4 as i32
        });
        for phase in [
            pb::InitializationPhase::Unknown,
            pb::InitializationPhase::FreshFs,
            pb::InitializationPhase::Reserved,
            pb::InitializationPhase::Started,
        ] {
            let mut v = base.clone();
            v.use_profile = pb::UseProfile::Ext4 as i32;
            let u = v.initialization.as_mut().unwrap();
            u.state = phase as i32;
            u.effective_profile = if phase == pb::InitializationPhase::Unknown {
                0
            } else {
                2
            };
            if matches!(
                phase,
                pb::InitializationPhase::Reserved | pb::InitializationPhase::Started
            ) {
                u.operation = INITIALIZATION_OP.into();
                u.node = "fl-a".into();
                u.epoch = 7;
            }
            cases.push((format!("private or unknown {phase:?}"), v));
        }
        for (name, v) in cases {
            for operation_bound in [false, true] {
                let mut f = Fixture::new(1);
                f.volume = v.clone();
                let authority = operation_bound.then(|| {
                    (
                        proof(),
                        AttachmentAuthority::Operation(INITIALIZATION_OP.into()),
                    )
                });
                attach_authorized_metadata_without_mark(&mut f, 15, false, authority);
                let out = f.engine.take_output();
                assert!(
                    matches!(&out[..], [Output::AttachFailed { generation: 15, .. }]),
                    "{name}: {out:?}"
                );
                assert!(
                    f.engine.targets.is_empty() && f.engine.prepared.is_empty(),
                    "{name}"
                );
                assert!(
                    f.engine.keys.is_empty() && f.engine.run_marks.is_empty(),
                    "{name}"
                );
                assert!(
                    f.engine.service.store().chunks().is_empty(),
                    "{name}: Hello reached store"
                );
            }
        }
    }

    #[test]
    fn operation_normal_admission_accepts_nonfresh_profile_seals_and_historical_cross_node_ready() {
        for desired in [0, 1, 2] {
            for ready in [false, true] {
                let mut f = Fixture::new(1);
                f.volume.use_profile = desired;
                let u = f.volume.initialization.as_mut().unwrap();
                u.state = if ready { 5 } else { 1 };
                u.effective_profile = if ready { 2 } else { 1 };
                attach_authorized_metadata_without_mark(
                    &mut f,
                    15,
                    false,
                    Some((
                        proof(),
                        AttachmentAuthority::Operation(INITIALIZATION_OP.into()),
                    )),
                );
                assert!(matches!(
                    &f.engine.take_output()[..],
                    [Output::MarkEpoch {
                        generation: 15,
                        epoch: 7,
                        ..
                    }]
                ));
                assert!(f.engine.targets.is_empty() && f.engine.keys.is_empty());
                f.engine.handle(Input::Marked {
                    volume: "v".into(),
                    generation: 15,
                });
                assert_eq!(f.engine.attachment_generation("v"), Some(15));
                assert!(!f.engine.keys.is_empty());
            }
        }
        let mut f = Fixture::new(1);
        f.volume.use_profile = 2;
        let u = f.volume.initialization.as_mut().unwrap();
        u.state = 5;
        u.effective_profile = 2;
        u.operation = INITIALIZATION_OP.into();
        u.node = "fl-b".into();
        u.epoch = 6;
        attach_metadata_without_mark(&mut f, 15, false);
        assert!(matches!(
            &f.engine.take_output()[..],
            [Output::MarkEpoch {
                generation: 15,
                epoch: 7,
                ..
            }]
        ));
        f.engine.handle(Input::Marked {
            volume: "v".into(),
            generation: 15,
        });
        assert_eq!(f.engine.attachment_generation("v"), Some(15));
    }

    #[test]
    fn operation_live_permit_matches_immutable_authority_instead_of_issue_time() {
        use ring::signature::{Ed25519KeyPair, KeyPair};
        let signer = Ed25519KeyPair::from_seed_unchecked(&[83; 32]).unwrap();
        let key = flaminio_net::token::TokenKey::from_raw(signer.public_key().as_ref()).unwrap();
        let reissued = |first: u64| {
            let mut token = proof().capability().to_vec();
            token.truncate(token.len() - 80);
            token.extend_from_slice(&60i64.to_be_bytes());
            token.extend_from_slice(&first.to_be_bytes());
            token.extend_from_slice(signer.sign(&token).as_ref());
            let mut handoff = b"FLCH\x01\x01".to_vec();
            handoff.extend_from_slice(&[83; 32]);
            handoff.extend_from_slice(ring::digest::digest(&ring::digest::SHA256, &token).as_ref());
            handoff.extend_from_slice(signer.sign(&handoff).as_ref());
            key.verify_handoff(&token, &handoff, &[83; 32], Purpose::Normal)
                .unwrap()
        };
        let mut f = Fixture::new(1);
        let authority = AttachmentAuthority::Operation(INITIALIZATION_OP.into());
        attach_authorized_metadata_without_mark(
            &mut f,
            15,
            false,
            Some((proof(), authority.clone())),
        );
        assert!(matches!(
            &f.engine.take_output()[..],
            [Output::MarkEpoch { .. }]
        ));
        f.engine.handle(Input::Marked {
            volume: "v".into(),
            generation: 15,
        });
        f.engine.take_output();
        let keys = f.engine.keys.clone();
        let marks = f.engine.run_marks.clone();
        let sessions = |f: &Fixture| {
            f.engine.targets["v"]
                .sessions
                .iter()
                .map(|(node, sess)| {
                    let session = match sess {
                        Sess::Local { session, .. } | Sess::Remote { session, .. } => *session,
                    };
                    (*node, session)
                })
                .collect::<Vec<_>>()
        };
        let original_sessions = sessions(&f);
        assert_eq!(proof().claims().issued_at, 0);
        assert_eq!(reissued(1).claims().issued_at, 60);
        f.engine
            .attachment_permit_with_authority("v", &reissued(1), &authority)
            .unwrap()
            .consume();
        assert!(
            f.engine
                .attachment_permit_with_authority("v", &reissued(2), &authority)
                .is_none()
        );
        assert_eq!(f.engine.attachment_generation("v"), Some(15));
        assert_eq!(f.engine.keys, keys);
        assert_eq!(f.engine.run_marks, marks);
        assert_eq!(sessions(&f), original_sessions);
        assert!(f.engine.targets["v"].token == proof().capability());
        assert!(f.engine.take_output().is_empty());
    }

    #[test]
    fn operation_initializer_requires_exact_proofs_and_current_public_shape_and_consumes_epoch_once()
     {
        for phase in [
            pb::InitializationPhase::Reserved,
            pb::InitializationPhase::Started,
        ] {
            for wrong in 0..7 {
                let mut f = Fixture::new(1);
                f.volume.use_profile = 2;
                let u = f.volume.initialization.as_mut().unwrap();
                u.state = phase as i32;
                u.effective_profile = 2;
                u.operation = INITIALIZATION_OP.into();
                u.node = "fl-a".into();
                u.epoch = 7;
                let (mut p, mut a) = private_proof(INITIALIZATION_OP, 1, [83; 32]);
                match wrong {
                    1 => u.operation = "10112233-4455-4677-8899-aabbccddeeff".into(),
                    2 => u.first_epoch = 2,
                    3 => u.node = "fl-b".into(),
                    4 => (p, a) = private_proof(INITIALIZATION_OP, 2, [83; 32]),
                    5 => (p, a) = private_proof(INITIALIZATION_OP, 1, [84; 32]),
                    6 => p = proof(),
                    _ => {}
                }
                attach_authorized_metadata_without_mark(
                    &mut f,
                    15,
                    false,
                    Some((p.clone(), a.clone())),
                );
                let out = f.engine.take_output();
                if wrong != 0 {
                    assert!(
                        matches!(&out[..], [Output::AttachFailed { .. }]),
                        "{phase:?}/{wrong}: {out:?}"
                    );
                    assert!(
                        f.engine.targets.is_empty()
                            && f.engine.prepared.is_empty()
                            && f.engine.keys.is_empty()
                    );
                    assert!(
                        f.engine.run_marks.is_empty()
                            && f.engine.service.store().chunks().is_empty()
                    );
                } else {
                    assert!(matches!(&out[..], [Output::MarkEpoch { .. }]));
                    f.engine.handle(Input::Marked {
                        volume: "v".into(),
                        generation: 15,
                    });
                    assert!(
                        f.engine
                            .attachment_permit_with_authority("v", &p, &a)
                            .is_some()
                    );
                    assert!(f.engine.attachment_permit("v", &p).is_none());
                    f.engine.handle(Input::Detach {
                        volume: "v".into(),
                        generation: 15,
                    });
                    f.engine.take_output();
                    f.engine.handle(Input::AttachOperation {
                        volume: "v".into(),
                        generation: 16,
                        proof: p,
                        authority: a,
                    });
                    assert!(matches!(
                        &f.engine.take_output()[..],
                        [Output::AttachFailed { generation: 16, .. }]
                    ));
                    assert!(f.engine.targets.is_empty() && f.engine.prepared.is_empty());
                }
            }
        }
    }

    #[test]
    fn no_chunk_target_emits_no_local_or_remote_hello_until_its_exact_generation_is_marked() {
        for detach_first in [false, true] {
            let mut f = Fixture::new(1);
            attach_metadata_without_mark(&mut f, 15, false);
            assert!(
                matches!(&f.engine.take_output()[..], [Output::MarkEpoch { volume, generation: 15, epoch: 7 }] if volume == "v")
            );
            assert!(f.engine.targets.is_empty());
            assert!(f.engine.prepared.contains_key("v"));
            assert!(
                f.engine.keys.is_empty(),
                "no remote Hello connection before Marked"
            );
            assert!(
                f.engine.service.store().chunks().is_empty(),
                "no local Hello effects before Marked"
            );
            f.engine.handle(Input::Marked {
                volume: "v".into(),
                generation: 14,
            });
            assert!(f.engine.targets.is_empty());
            if detach_first {
                f.engine.handle(Input::Detach {
                    volume: "v".into(),
                    generation: 15,
                });
                assert!(f.engine.prepared.is_empty());
            }
            f.engine.handle(Input::Marked {
                volume: "v".into(),
                generation: 15,
            });
            f.finish_hellos();
            if detach_first {
                assert!(f.engine.targets.is_empty());
                assert!(f.engine.keys.is_empty());
                assert!(f.engine.service.store().chunks().is_empty());
            } else {
                assert_eq!(f.engine.attachment_generation("v"), Some(15));
                assert_eq!(f.engine.run_marks.get("v"), Some(&7));
                assert!(
                    !f.engine.keys.is_empty(),
                    "positive control must send remote Hello"
                );
                assert_eq!(
                    f.engine.service.store().chunks().len(),
                    2,
                    "positive control must send local Hello"
                );
            }
        }
    }

    #[test]
    fn metadata_failure_before_mark_does_not_consume_the_epoch_or_start_any_hello() {
        let mut f = Fixture::new(1);
        attach_metadata_without_mark(&mut f, 15, true);
        let out = f.engine.take_output();
        assert!(
            out.iter()
                .any(|o| matches!(o, Output::AttachFailed { generation: 15, .. }))
        );
        assert!(!out.iter().any(|o| matches!(o, Output::MarkEpoch { .. })));
        assert!(f.engine.run_marks.is_empty());
        assert!(f.engine.service.store().chunks().is_empty());
        assert!(f.engine.keys.is_empty());
        attach_metadata_without_mark(&mut f, 16, false);
        assert!(matches!(
            &f.engine.take_output()[..],
            [Output::MarkEpoch {
                generation: 16,
                epoch: 7,
                ..
            }]
        ));
    }

    #[test]
    fn remote_fe0_hello_uses_profile_3_and_keeps_the_enrolled_lid() {
        let mut f = Fixture::new(1);
        let (net, commands) = crate::net::Net::test_channel(f.engine.clock_domain().clone());
        f.engine.net = net;
        {
            let rt = f.engine.targets.get_mut("v").unwrap();
            rt.first_epoch = 0;
            rt.legacy_incarnation = [5; 16];
            rt.token = vec![3, 5, 7];
        }
        let hello = f.engine.targets.get_mut("v").unwrap().sm.take_output();
        let _ = hello;
        f.engine.send_from_target(
            Instant::now(),
            "v",
            1,
            ToReplica {
                vol: 0,
                epoch: 7,
                session: 9,
                req: 3,
                body: Request::Hello { chunks: vec![0] },
            },
        );
        let NetCommand::Connect { hello, .. } = commands.try_recv().expect("FE0 Connect") else {
            panic!("not Connect");
        };
        match *hello {
            Frame::HelloIdentity {
                profile,
                first_epoch,
                token,
                ..
            } => {
                assert_eq!(profile, 3);
                assert_eq!(first_epoch, 0);
                assert_eq!(token, vec![3, 5, 7]);
            }
            other => panic!("{other:?}"),
        }
    }

    #[test]
    fn local_hello_takes_and_releases_a_pending_slot() {
        let mut f = Fixture::new(1);
        f.engine.send_from_target(
            Instant::now(),
            "v",
            0,
            ToReplica {
                vol: 0,
                epoch: 7,
                session: 1,
                req: 1,
                body: Request::Hello { chunks: vec![0] },
            },
        );
        assert_eq!(f.engine.net.admission().pending_count(), 1);
        f.finish_hellos();
        assert_eq!(f.engine.net.admission().pending_count(), 0);
    }

    fn local_hello(f: &mut Fixture, session: u64) {
        f.engine.send_from_target(
            Instant::now(),
            "v",
            0,
            ToReplica {
                vol: 0,
                epoch: 7,
                session,
                req: session,
                body: Request::Hello { chunks: vec![0] },
            },
        );
    }

    /// Lets the copies the fixture grants be created, so the next Hello opens as a member.
    fn earn_local(f: &mut Fixture) {
        local_hello(f, 1);
        f.finish_hellos();
        f.finish_hellos();
    }

    #[test]
    fn superseded_and_detached_local_hellos_leave_no_admission_slot() {
        let mut f = Fixture::new(1);
        earn_local(&mut f);
        for session in 10..30 {
            // The second Hello replaces the first while its grant is still being read.
            local_hello(&mut f, session * 2);
            local_hello(&mut f, session * 2 + 1);
            assert_eq!(f.engine.net.admission().pending_count(), 1);
            f.finish_hellos();
            assert_eq!(f.engine.net.admission().pending_count(), 0);
            assert_eq!(f.engine.net.admission().active_count(), 1);
        }
        let Some(Sess::Local {
            sref: Some(sref), ..
        }) = f.engine.targets["v"].sessions.get(&0)
        else {
            panic!("no local session");
        };
        let sref = *sref;
        assert!(f.engine.service.still_fenced_at(sref));
        local_hello(&mut f, 100);
        f.engine.remove_target("v", 1, IoError::Deposed);
        assert!(
            !f.engine.service.still_fenced_at(sref),
            "session outlived its target"
        );
        f.finish_hellos();
        assert!(f.engine.pending_hello.is_empty());
        assert_eq!(f.engine.net.admission().pending_count(), 0);
        assert_eq!(f.engine.net.admission().active_count(), 0);
    }

    #[test]
    fn local_hello_that_is_no_longer_current_opens_nothing() {
        let mut f = Fixture::new(1);
        earn_local(&mut f);
        local_hello(&mut f, 50);
        let Some(Sess::Local { session, .. }) =
            f.engine.targets.get_mut("v").unwrap().sessions.get_mut(&0)
        else {
            panic!("no local session");
        };
        *session = 51;
        f.finish_hellos();
        assert_eq!(f.engine.net.admission().pending_count(), 0);
        assert_eq!(f.engine.net.admission().active_count(), 0);
        assert!(matches!(
            f.engine.targets["v"].sessions[&0],
            Sess::Local {
                session: 51,
                sref: None,
                ..
            }
        ));
    }

    #[test]
    fn answers_read_before_a_replacement_do_not_undo_it() {
        let moving = |f: &Fixture| {
            let row = &f.engine.targets["v"].members.rows()[0];
            row.moving.map(|m| m.operation)
        };
        let mut f = Fixture::new(1);
        f.identity();
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.replace_busy = true;
        rt.page = Some(PageAssembly {
            header: pb::Volume::default(),
            chunks: vec![f.volume.chunks[0].clone()],
            header_revision: 1,
            gate_revision: 1,
            next_chunk: 1,
            first_epoch: 1,
            lid: Vec::new(),
        });
        let row = replacing(f.volume.chunks[0].clone());
        f.engine.meta_waits.insert(
            9_001,
            MetaWait::RefreshPage {
                volume: "v".into(),
                generation: 1,
                sm_req: 0,
            },
        );
        f.engine.meta_waits.insert(
            9_000,
            MetaWait::Replace {
                volume: "v".into(),
                generation: 1,
                chunk: 0,
                node: 1,
            },
        );
        f.answer(
            9_000,
            Answer::ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse {
                applied: true,
                chunk: Some(row.clone()),
                ..Default::default()
            }),
        );
        assert_eq!(moving(&f), Some([7; 16]));
        // The refresh in flight is kept: a run of replacements must not hold off every one.
        assert!(f.engine.meta_waits.contains_key(&REFRESH));
        assert!(f.engine.meta_waits.contains_key(&9_001), "paged refresh");
        assert!(f.engine.targets["v"].page.is_some(), "pages read so far");
        // A refused ISR change answers with the rows it read.
        f.answer(
            ISR,
            Answer::ChangeIsr(pb::ChangeIsrResponse {
                applied: false,
                epoch: 7,
                chunks: f.volume.chunks.clone(),
            }),
        );
        assert_eq!(moving(&f), Some([7; 16]));
        let older = f.volume.clone();
        f.refresh(older);
        assert_eq!(moving(&f), Some([7; 16]));
        // The change that ends the replacement has a version of its own.
        let mut done = f.volume.chunks[0].clone();
        done.isr_ver += 1;
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.merge_chunk(0, &done);
        assert_eq!(moving(&f), None);
    }

    #[test]
    fn row_read_before_a_move_does_not_undo_it() {
        let mut f = Fixture::new(1);
        f.identity();
        let older = f.volume.chunks[0].clone();
        let mut row = older.clone();
        row.moving_from_ref = Some(store_of("fl-b", 81));
        row.moving_to_ref = Some(store_of("fl-c", 93));
        row.move_kind = pb::MoveKind::Move as i32;
        row.move_operation = vec![7; 16];
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.merge_chunk(0, &row);
        assert_eq!(rt.view.chunks[0].moving, Some((1, 2)));
        rt.merge_chunk(0, &older);
        assert_eq!(rt.view.chunks[0].moving, Some((1, 2)));
        assert_eq!(rt.members.rows()[0].view(), rt.view.chunks[0]);
    }

    /// Volume "w", with chunks 0 to 2 held here for a session of fl-b.
    fn hold_w(f: &mut Fixture, session: u64, epoch: u64) -> SessionRef {
        let (sref, _) = f
            .engine
            .service
            .hello(&Accepted {
                peer_node: "fl-b".into(),
                req: 1,
                epoch,
                session,
                claims: Claims {
                    volume: "w".into(),
                    epoch,
                    node: "fl-b".into(),
                    issued_at: 0,
                    first_epoch: 1,
                    legacy_incarnation: [0; 16],
                },
                size: 4 << 20,
                chunk_size: 1 << 20,
                chunks: vec![0, 1, 2],
            })
            .unwrap();
        sref
    }

    /// Starts a sweep, and returns its listing call.
    fn ask_releases(f: &mut Fixture) -> u64 {
        f.engine.next_tombstone = Instant::now() + TOMBSTONE_SWEEP;
        f.engine.next_release = Instant::now();
        f.engine.sweep_turn(Instant::now());
        waiting(f, |w| matches!(w, MetaWait::ListReleases { .. })).expect("no listing asked for")
    }

    fn waiting(f: &Fixture, is: impl Fn(&MetaWait) -> bool) -> Option<u64> {
        f.engine
            .meta_waits
            .iter()
            .find_map(|(&id, w)| is(w).then_some(id))
    }

    fn released(volume: &str, chunks: &[u32]) -> pb::VolumeReleases {
        pb::VolumeReleases {
            volume: volume.into(),
            chunks: chunks
                .iter()
                .map(|&chunk| pb::ChunkRelease { chunk, revision: 5 })
                .collect(),
            first_epoch: 1,
            epoch: 7,
            ..Default::default()
        }
    }

    fn held_w(f: &Fixture) -> Vec<u64> {
        let mut held: Vec<u64> = (f.engine.service.store().chunks().iter())
            .map(|c| c.key.index)
            .collect();
        held.sort_unstable();
        held
    }

    #[test]
    fn released_chunks_are_deleted_then_confirmed() {
        let mut f = Fixture::new(1);
        hold_w(&mut f, 1, 7);
        let id = ask_releases(&mut f);
        // Chunk 3 is already absent; x has nothing here at all.
        f.answer(
            id,
            Answer::ListReleases(pb::ListReleasesResponse {
                volumes: vec![released("w", &[1, 3]), released("x", &[0])],
                next_cursor: "more".into(),
            }),
        );
        assert_eq!(held_w(&f), [0, 2], "only the released chunk goes");
        assert_eq!(
            f.engine.service.volume_fence("w"),
            7,
            "the others stay fenced"
        );
        // One confirmation at a time, and no other listing meanwhile.
        let is_confirm = |w: &MetaWait| matches!(w, MetaWait::ConfirmRelease);
        for left in [1, 0] {
            assert_eq!(f.engine.release_confirms.len(), left);
            f.engine.sweep_turn(Instant::now());
            assert!(waiting(&f, |w| matches!(w, MetaWait::ListReleases { .. })).is_none());
            let id = waiting(&f, is_confirm).expect("no confirmation");
            f.answer(id, Answer::ConfirmRelease(pb::ConfirmReleaseResponse {}));
        }
        assert!(waiting(&f, is_confirm).is_none());
        // The next page follows at once.
        assert!(waiting(&f, |w| matches!(w, MetaWait::ListReleases { .. })).is_some());
        assert_eq!(f.engine.release_cursor, "more");
    }

    /// S17: a request for a deleted chunk is answered with its record, unless what it was asked
    /// on is over by then, or the chunk is held again.
    #[test]
    fn a_read_of_a_deleted_chunk_is_answered_with_its_record() {
        type Then = fn(&mut Fixture);
        let cases: [(&str, bool, Then); 5] = [
            ("nothing since", true, |_| {}),
            ("a volume in pages", true, |f| {
                let id = waiting(f, |w| matches!(w, MetaWait::Lookup)).expect("no read");
                let refused = Answer::Failed {
                    code: flaminio_metaclient::Code::FailedPrecondition,
                    message: "paged volume requires pages".into(),
                };
                f.answer(id, refused);
            }),
            ("a later session", false, |f| {
                hold_w(f, 2, 7);
            }),
            ("a newer epoch", false, |f| {
                hold_w(f, 1, 8);
            }),
            ("its connection closed", false, |f| {
                f.engine.handle(Input::Net(NetEvent::Closed { conn: 90 }));
            }),
        ];
        for (name, answered, then) in cases {
            let mut f = Fixture::new(1);
            let sref = hold_w(&mut f, 1, 7);
            let id = ask_releases(&mut f);
            f.answer(
                id,
                Answer::ListReleases(pb::ListReleasesResponse {
                    volumes: vec![released("w", &[1])],
                    next_cursor: String::new(),
                }),
            );
            let (tx, replies) = channel::unbounded();
            let live = LiveConn {
                session: sref,
                replies: tx,
                peer: "fl-b".into(),
                volume: "w".into(),
                assignment_bytes: 0,
            };
            f.engine.conns.insert(90, live);
            let calls = Arc::new(Mutex::new(Vec::new()));
            f.engine.meta = Box::new(RecMeta(calls.clone()));
            for req in [5, 6] {
                f.engine.handle(Input::Net(NetEvent::Request {
                    conn: 90,
                    frame: Frame::Read {
                        req,
                        chunk: 1,
                        ext: Extent::new(0, 1),
                    },
                }));
                f.engine.flush();
            }
            let reads = |calls: &[Call]| {
                (calls.iter())
                    .filter(|c| matches!(c, Call::GetVolume(r) if r.id == "w"))
                    .count()
            };
            assert_eq!(reads(&calls.lock().unwrap()), 1, "{name}");
            then(&mut f);
            let row = pb::ChunkMeta {
                isr_ver: 3,
                replica_refs: vec![store_of("fl-b", 81), store_of("fl-c", 82)],
                isr_refs: vec![store_of("fl-b", 81)],
                identity_schema: 2,
                ..Default::default()
            };
            let volume = pb::Volume {
                id: "w".into(),
                first_epoch: 1,
                epoch: 7,
                replicas: 2,
                min_isr: 1,
                identity_schema: 2,
                chunks: vec![row; 4],
                ..Default::default()
            };
            let id = waiting(&f, |w| matches!(w, MetaWait::Lookup)).expect("no read");
            let answer = match calls.lock().unwrap().last() {
                Some(Call::ReadIdentityVolumePage(_)) => {
                    let rows = (0..).zip(volume.chunks.clone());
                    Answer::ReadIdentityVolumePage(pb::ReadIdentityVolumePageResponse {
                        chunks: rows
                            .map(|(index, row)| pb::IndexedChunk {
                                index,
                                chunk: Some(row),
                            })
                            .collect(),
                        header: Some(volume),
                        next_chunk: 4,
                        complete: true,
                        ..Default::default()
                    })
                }
                _ => Answer::GetVolume(pb::GetVolumeResponse {
                    volume: Some(volume),
                }),
            };
            f.answer(id, answer);
            f.engine.flush();
            let got: Vec<_> = std::iter::from_fn(|| replies.try_recv().ok())
                .filter_map(|r| match r {
                    Reply::Send(Frame::NotHeld { req, chunk, .. }) => Some((req, chunk)),
                    _ => None,
                })
                .collect();
            let want: &[_] = if answered { &[(5, 1), (6, 1)] } else { &[] };
            assert_eq!(got, want, "{name}");
            assert!(!f.engine.lookups.ready(), "{name}");
        }
    }

    fn sweep_calls(f: &Fixture) -> Vec<(u64, Sweep)> {
        (f.engine.meta_waits.iter())
            .filter_map(|(&id, w)| match w {
                MetaWait::ListTombstones | MetaWait::ConfirmDeletion => {
                    Some((id, Sweep::Tombstones))
                }
                MetaWait::ListReleases { .. } | MetaWait::ConfirmRelease => {
                    Some((id, Sweep::Releases))
                }
                _ => None,
            })
            .collect()
    }

    /// Answers up to `n` calls of the sweeps, each as `answer` says, and says whose they were.
    /// Of the two sweeps only one ever has a call unanswered (docs/issues/13, S6).
    fn sweeps(
        f: &mut Fixture,
        n: usize,
        mut answer: impl FnMut(usize, &MetaWait) -> Answer,
    ) -> Vec<Sweep> {
        let mut order = Vec::new();
        for i in 0..n {
            // A deletion takes turns without a call.
            for _ in 0..8 {
                f.engine.turn();
            }
            let calls = sweep_calls(f);
            assert!(calls.len() <= 1, "call {i}: {calls:?} outstanding");
            let Some(&(id, sweep)) = calls.first() else {
                break;
            };
            order.push(sweep);
            let answer = answer(i, &f.engine.meta_waits[&id]);
            f.answer(id, answer);
        }
        order
    }

    fn tombstone_of(volume: &str) -> pb::Tombstone {
        pb::Tombstone {
            volume: volume.into(),
            first_epoch: 1,
            r#ref: Some(store_of("fl-a", 81)),
            ..Default::default()
        }
    }

    /// Both have more to do than fits: pages and pages, deletions, confirmations, failures.
    #[test]
    fn the_sweeps_share_one_call_and_take_turns() {
        let mut f = Fixture::new(1);
        hold_w(&mut f, 1, 7);
        let (mut order, mut i, mut confirmed) = (Vec::new(), 0u8, 0);
        for _ in 0..10 {
            let now = Instant::now();
            (f.engine.next_tombstone, f.engine.next_release) = (now, now);
            order.extend(sweeps(&mut f, 8, |_, wait| {
                i += 1;
                match wait {
                    _ if i % 7 == 6 => Answer::Failed {
                        code: flaminio_metaclient::Code::Unavailable,
                        message: "stalled".into(),
                    },
                    MetaWait::ListTombstones => {
                        Answer::ListTombstones(pb::ListTombstonesResponse {
                            tombstones: Vec::from_iter((i % 3 == 0).then(|| tombstone_of("x"))),
                            next_cursor: vec![i],
                            ..Default::default()
                        })
                    }
                    MetaWait::ListReleases { .. } => {
                        Answer::ListReleases(pb::ListReleasesResponse {
                            volumes: vec![released("w", &[1]), released("y", &[0])],
                            next_cursor: i.to_string(),
                        })
                    }
                    MetaWait::ConfirmRelease => Answer::ConfirmRelease(Default::default()),
                    MetaWait::ConfirmDeletion => {
                        confirmed += 1;
                        Answer::ConfirmDeletion(Default::default())
                    }
                    _ => unreachable!(),
                }
            }));
        }
        assert_eq!(held_w(&f), [0, 2]);
        assert!(confirmed > 0, "no deletion was confirmed");
        for sweep in [Sweep::Tombstones, Sweep::Releases] {
            let calls = order.iter().filter(|s| **s == sweep).count();
            assert!(calls >= 20, "{sweep:?}: {order:?}");
        }
    }

    /// While one sweep lists page after page, the other's call is made after the one under way.
    #[test]
    fn neither_sweep_starves_the_other() {
        let mut f = Fixture::new(1);
        for (long, short) in [
            (Sweep::Tombstones, Sweep::Releases),
            (Sweep::Releases, Sweep::Tombstones),
        ] {
            let now = Instant::now();
            (f.engine.next_tombstone, f.engine.next_release) = (now, now);
            let order = sweeps(&mut f, 10, |i, wait| {
                let more = |sweep| {
                    if sweep == long {
                        i.to_string()
                    } else {
                        String::new()
                    }
                };
                match wait {
                    MetaWait::ListTombstones => {
                        let next_cursor = more(Sweep::Tombstones).into_bytes();
                        Answer::ListTombstones(pb::ListTombstonesResponse {
                            complete: next_cursor.is_empty(),
                            next_cursor,
                            ..Default::default()
                        })
                    }
                    _ => Answer::ListReleases(pb::ListReleasesResponse {
                        next_cursor: more(Sweep::Releases),
                        ..Default::default()
                    }),
                }
            });
            assert!(order[..2].contains(&short), "{short:?} waits: {order:?}");
            let of_long = order.iter().filter(|s| **s == long).count();
            assert_eq!(of_long, 9, "{long:?} waits: {order:?}");
            let (id, _) = sweep_calls(&f)[0];
            let down = Answer::Failed {
                code: flaminio_metaclient::Code::Unavailable,
                message: "down".into(),
            };
            f.answer(id, down);
            // Nothing is due: no call, and no wakeup before the next sweep.
            f.engine.turn();
            assert!(sweep_calls(&f).is_empty());
            f.engine.next_heartbeat = now + Duration::from_secs(60);
            f.engine.targets.clear();
            let wake = f.engine.next_wakeup();
            assert_eq!(wake, f.engine.next_tombstone.min(f.engine.next_release));
            assert!(wake > now + TOMBSTONE_SWEEP - Duration::from_secs(2));
        }
    }

    /// A confirmation that waits for the slot wakes the engine, and a fault forgets the sweeps.
    #[test]
    fn sweeps_wake_the_engine_and_end_at_a_fault() {
        let mut f = Fixture::new(1);
        f.engine.targets.clear();
        ask_releases(&mut f);
        let far = Instant::now() + Duration::from_secs(60);
        f.engine.next_heartbeat = far;
        f.engine.next_tombstone = Instant::now();
        assert_eq!(f.engine.next_wakeup(), far, "wakes for a slot in use");
        // Neither waits for the next listing.
        (f.engine.next_tombstone, f.engine.next_release) = (far, far);
        f.engine.confirm_tombstone(tombstone_of("x"));
        f.engine.sweep_busy = false;
        assert!(f.engine.next_wakeup() <= Instant::now());
        f.engine.sweep_turn(Instant::now());
        assert!(waiting(&f, |w| matches!(w, MetaWait::ConfirmDeletion)).is_some());
        f.engine.confirm_tombstone(tombstone_of("x"));
        f.engine.release_confirms.push_back(Default::default());
        f.clock.fail_after(0);
        f.engine.turn();
        assert!(!f.engine.clock.status().is_healthy());
        assert!(!f.engine.sweep_busy && f.engine.tombstone_confirm.is_none());
        assert!(f.engine.release_confirms.is_empty());
        assert_eq!(f.engine.next_wakeup(), far, "a stopped engine spins");
    }

    /// With a metadata client that answers nothing, a `ChangeIsr` has at most two calls of the
    /// node's own before it: one of the sweeps, and one lookup (docs/issues/13, S17).
    #[test]
    fn a_stalled_client_holds_a_change_isr_behind_two_calls() {
        let mut f = Fixture::new(1);
        let session = hold_w(&mut f, 1, 7);
        let calls = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(RecMeta(calls.clone()));
        let now = Instant::now();
        (f.engine.next_tombstone, f.engine.next_release) = (now, now);
        for (req, name) in [(5, "w"), (6, "x"), (7, "y")] {
            let life = VolumeLife {
                name: name.into(),
                first_epoch: 1,
                legacy_incarnation: [0; 16],
            };
            let lookup = Lookup {
                session,
                req,
                chunk: 1,
            };
            let route = LocalFrom::Conn(90);
            f.engine.lookups.ask(now, life, Waiter { route, lookup });
        }
        for _ in 0..5 {
            f.engine.turn();
        }
        // The change that was sent before times out, and is sent again.
        f.clock.0.store(1_100_000, Ordering::Relaxed);
        f.engine.turn();
        let calls = calls.lock().unwrap();
        let change = calls.iter().position(|c| matches!(c, Call::ChangeIsr(_)));
        let before = &calls[..change.expect("no change sent")];
        let sweeps = |c: &&Call| {
            matches!(
                c,
                Call::ListTombstones(_)
                    | Call::ConfirmDeletion(_)
                    | Call::ListReleases(_)
                    | Call::ConfirmRelease(_)
            )
        };
        let lookups = |c: &&Call| matches!(c, Call::GetVolume(r) if r.id != "v");
        assert_eq!(before.iter().filter(sweeps).count(), 1, "{before:?}");
        assert_eq!(before.iter().filter(lookups).count(), 1, "{before:?}");
    }

    /// The engine wakes for a read to start, forgets old ones, and all of them at a fault.
    #[test]
    fn lookups_follow_the_engines_turns() {
        let mut f = Fixture::new(1);
        let session = hold_w(&mut f, 1, 7);
        f.engine.turn();
        let life = VolumeLife {
            name: "w".into(),
            first_epoch: 1,
            legacy_incarnation: [0; 16],
        };
        let waiter = || Waiter {
            route: LocalFrom::Conn(90),
            lookup: Lookup {
                session,
                req: 5,
                chunk: 1,
            },
        };
        let old = Instant::now() - Duration::from_secs(10);
        let own = RecordRef {
            node: "fl-a".into(),
            store: [81; 16],
        };
        f.engine.lookups.ask(old, life.clone(), waiter());
        assert!(f.engine.next_wakeup() <= Instant::now());
        f.engine.lookups.start().unwrap();
        let gone = Answer::GetVolume(pb::GetVolumeResponse { volume: None });
        f.engine.lookups.answered(old, &own, gone);
        assert!(!f.engine.lookups.is_empty());
        f.engine.turn();
        assert!(f.engine.lookups.is_empty(), "an old read is kept");
        f.engine.lookups.ask(Instant::now(), life, waiter());
        f.clock.fail_after(0);
        f.engine.turn();
        assert!(!f.engine.clock.status().is_healthy());
        assert!(f.engine.lookups.is_empty(), "kept through a fault");
    }

    /// #75, S5: the metadata service refuses a limited volume to a read that does not say so.
    #[test]
    fn every_read_of_a_volume_declares_the_limits() {
        let mut f = Fixture::new(1);
        f.engine.meta_waits.clear();
        let calls = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(RecMeta(calls.clone()));
        // The refresh, of "v".
        let refresh = 2 * Timing::default().refresh + 2 * Timing::default().meta_timeout;
        f.clock.0.fetch_add(refresh, Ordering::SeqCst);
        f.engine.turn();
        f.engine.handle(Input::Attach {
            volume: "attach".into(),
            proof: verified(&signed("attach", 7, None)),
            generation: 2,
            kind: Kind::Client,
        });
        let entry = pb::MaintenanceEntry {
            volume: "maintenance".into(),
            epoch: 7,
        };
        let listed = pb::ListMaintenanceResponse {
            entries: vec![entry],
        };
        f.engine
            .on_maintenance_list(Answer::ListMaintenance(listed));
        let session = hold_w(&mut f, 1, 7);
        let life = VolumeLife {
            name: "lookup".into(),
            first_epoch: 1,
            legacy_incarnation: [0; 16],
        };
        let waiter = Waiter {
            route: LocalFrom::Conn(90),
            lookup: Lookup {
                session,
                req: 5,
                chunk: 1,
            },
        };
        f.engine.lookups.ask(Instant::now(), life, waiter);
        f.engine.flush();
        let calls = calls.lock().unwrap();
        let reads: BTreeMap<&str, bool> = (calls.iter())
            .filter_map(|c| match c {
                Call::GetVolume(r) => Some((r.id.as_str(), r.enforces_qos)),
                _ => None,
            })
            .collect();
        let want = ["attach", "lookup", "maintenance", "v"].map(|id| (id, true));
        assert_eq!(reads, want.into());
    }

    /// Three writes held on "v", at 1 a second, whose credit has come.
    fn held_and_covered() -> Fixture {
        let mut f = Fixture::new(1);
        f.engine.out.clear();
        let policy = Policy {
            iops: 1,
            burst_iops: 3,
            ..Default::default()
        };
        let now = f.clock.0.load(Ordering::SeqCst);
        f.engine.targets.get_mut("v").unwrap().qos = Some(Gate::new(&policy, now));
        for op in 1..=3 {
            f.engine.handle(Input::Io {
                volume: "v".into(),
                generation: 1,
                op,
                io: Io::Write {
                    offset: op * 4096,
                    data: vec![1; 4096].into(),
                },
            });
        }
        assert!(f.engine.held.contains("v") && f.engine.out.is_empty());
        f.clock.0.fetch_add(3_000_000, Ordering::SeqCst);
        f
    }

    fn answers(f: &mut Fixture) -> Vec<(u64, Result<(), IoError>)> {
        let answer = |o| match o {
            Output::Done { op, result, .. } => Some((op, result.map(|_| ()))),
            _ => None,
        };
        f.engine
            .take_output()
            .into_iter()
            .filter_map(answer)
            .collect()
    }

    /// #75: the first released request finds its target deposed, and ends it.
    #[test]
    fn a_release_into_a_deposed_target_answers_every_request() {
        let mut f = held_and_covered();
        let us = f.clock.0.load(Ordering::SeqCst);
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.sm
            .on_meta(us, f.refresh_req, &MetaReply::NotFound { vol: 0 });
        assert!(rt.sm.is_deposed());
        f.engine.flush();
        assert!(f.engine.targets.is_empty() && f.engine.held.is_empty());
        assert_eq!(f.engine.qos_due(), None);
        let want = [1, 2, 3].map(|op| (op, Err(IoError::Deposed)));
        assert_eq!(answers(&mut f), want);
    }

    /// #75: wherever the clock fails, each request is answered once, whether it was released.
    #[test]
    fn a_clock_fault_during_a_release_answers_every_request() {
        let mut faults = 0;
        for reads in 0.. {
            let mut f = held_and_covered();
            f.clock.fail_after(reads);
            f.engine.flush();
            let mut got = answers(&mut f);
            if f.engine.clock.status().is_healthy() {
                assert!(got.is_empty() && f.engine.held.is_empty());
                assert_eq!(f.engine.targets["v"].ops.len(), 3);
                break;
            }
            faults += 1;
            got.sort_by_key(|(op, _)| *op);
            let want = [1, 2, 3].map(|op| (op, Err(IoError::ClockQuarantined)));
            assert_eq!(got, want, "after {reads} reads");
            assert!(f.engine.held.is_empty() && f.engine.qos_due().is_none());
            f.engine.flush();
            assert!(answers(&mut f).is_empty() && f.engine.qos_due().is_none());
        }
        assert!(faults > 3, "no fault between the releases");
    }

    /// A peer that does the same again and again gets a line a minute, one kind apart from another.
    #[test]
    fn a_suspicion_is_not_logged_again_at_once() {
        let mut f = Fixture::new(1);
        let rt = f.engine.targets.get_mut("v").unwrap();
        let now = Instant::now();
        let soon = now + SUSPECT_LOG_EVERY - Duration::from_millis(1);
        assert!(rt.log_suspect(now, 1, "one"));
        assert!(!rt.log_suspect(soon, 1, "one"));
        assert!(rt.log_suspect(soon, 1, "other") && rt.log_suspect(soon, 2, "one"));
        assert!(rt.log_suspect(now + SUSPECT_LOG_EVERY, 1, "one"));
        assert_eq!(rt.suspected.len(), 3);
    }

    /// The sender of a `NotHeld` is the store of its session, whatever the record says, and the
    /// read that it answers waits for no data.
    #[test]
    fn a_not_held_is_from_the_store_of_its_session() {
        let mut f = Fixture::new(1);
        let rt = f.engine.targets.get_mut("v").unwrap();
        let peer = rt.nodes.iter().position(|n| n == "fl-b").unwrap() as NodeId;
        let sess = Sess::Remote {
            session: 4,
            key: 9,
            store: [81; 16],
            roles: BTreeMap::new(),
        };
        rt.sessions.insert(peer, sess);
        let on = |node: &str| {
            vec![RecordRef {
                node: node.into(),
                store: [82; 16],
            }]
        };
        let frame = |replicas: &str, isr: &str| Frame::NotHeld {
            req: 5,
            chunk: 0,
            epoch: 7,
            isr_ver: 3,
            replicas: on(replicas),
            isr: on(isr),
        };
        rt.reads.insert((peer, 5), 4096);
        rt.reads.insert((peer, 6), 4096);
        assert!(rt.not_held(peer, 3, frame("fl-b", "fl-b")).is_none());
        assert_eq!(rt.reads.len(), 2, "an earlier session's answer");
        let known = CoreRef::new(peer, [82; 16]);
        for (replicas, isr, resolved) in [
            ("fl-b", "fl-b", true),
            ("fl-z", "fl-b", false),
            ("fl-b", "fl-z", false),
        ] {
            let Some((5, Response::NotHeld { sender, record, .. })) =
                rt.not_held(peer, 4, frame(replicas, isr))
            else {
                panic!("not taken");
            };
            assert_eq!(sender, CoreRef::new(peer, [81; 16]));
            let want = resolved.then(|| ChunkRecord {
                epoch: 7,
                isr_ver: 3,
                replicas: [known].into(),
                isr: [known].into(),
            });
            assert_eq!(record, want);
        }
        assert!(rt.reads.keys().eq([&(peer, 6)]));
    }

    #[test]
    fn released_chunks_are_kept_unless_the_listing_still_holds() {
        type Then = fn(&mut Fixture);
        let cases: [(&str, Then); 3] = [
            ("a session since the listing", |f| {
                hold_w(f, 2, 7);
            }),
            ("a newer epoch", |f| {
                hold_w(f, 1, 8);
            }),
            ("a failed deletion", |f| {
                f.engine.service.delete_fault =
                    Some(flaminio_store::StoreError::OutOfSpace("metadata page pool"));
            }),
        ];
        for (name, then) in cases {
            let mut f = Fixture::new(1);
            hold_w(&mut f, 1, 7);
            let id = ask_releases(&mut f);
            then(&mut f);
            f.answer(
                id,
                Answer::ListReleases(pb::ListReleasesResponse {
                    volumes: vec![released("w", &[1])],
                    next_cursor: String::new(),
                }),
            );
            assert_eq!(held_w(&f), [0, 1, 2], "{name}");
            assert!(
                waiting(&f, |w| matches!(w, MetaWait::ConfirmRelease)).is_none(),
                "{name}: confirmed a copy that is still here"
            );
            // The next sweep lists it again, and deletes it.
            let id = ask_releases(&mut f);
            let mut again = released("w", &[1]);
            again.epoch = 8;
            f.answer(
                id,
                Answer::ListReleases(pb::ListReleasesResponse {
                    volumes: vec![again],
                    next_cursor: String::new(),
                }),
            );
            assert_eq!(held_w(&f), [0, 2], "{name}, next sweep");
        }
    }

    /// A Hello that began before the listing and waits for its grant may be about to use a copy.
    #[test]
    fn released_chunks_are_kept_while_a_session_is_being_set_up() {
        let mut f = Fixture::new(1);
        hold_w(&mut f, 1, 7);
        let id = BootstrapId {
            process_generation: 1,
            connection_id: 9,
            attempt: 9,
        };
        let service = &mut f.engine.service;
        service
            .begin_local_hello(
                id,
                1,
                7,
                2,
                1,
                "w",
                4 << 20,
                1 << 20,
                &[0, 1, 2],
                7,
                1,
                [0; 16],
                "fl-a",
                b"token",
            )
            .unwrap();
        for (setting_up, held) in [(true, vec![0, 1, 2]), (false, vec![0, 2])] {
            if !setting_up {
                f.engine.service.cancel_hello(id, "test");
            }
            let listing = ask_releases(&mut f);
            f.answer(
                listing,
                Answer::ListReleases(pb::ListReleasesResponse {
                    volumes: vec![released("w", &[1])],
                    next_cursor: String::new(),
                }),
            );
            assert_eq!(held_w(&f), held, "setting up: {setting_up}");
        }
    }

    /// A figure that does not fit its field leaves the heartbeat without a report.
    #[test]
    fn a_capacity_report_that_overflows_is_none() {
        let f = Fixture::new(1);
        let store = f.engine.service.store();
        let layout = store.superblock().layout;
        let cluster = u64::from(layout.cluster_size);
        let most = u64::MAX / cluster;
        let stats = Stats {
            data_clusters: most,
            data_used: 5,
            data_quarantined: 2,
            chunks: 3,
            ..store.stats()
        };
        assert_eq!(
            capacity_report(&stats, &layout),
            Some(pb::CapacityReport {
                data_bytes: most * cluster,
                used_bytes: 5 * cluster,
                quarantined_bytes: 2 * cluster,
                slots: layout.chunk_slots,
                slots_used: 3,
            })
        );
        let over: [fn(&mut Stats, u64); 3] = [
            |s, n| s.data_clusters = n,
            |s, n| s.data_used = n,
            |s, n| s.data_quarantined = n,
        ];
        for set in over {
            let mut stats = stats.clone();
            set(&mut stats, most + 1);
            assert_eq!(capacity_report(&stats, &layout), None, "{stats:?}");
        }
    }

    /// fl-b has a new store, and each chunk's copy on its old one waits to be replaced: the first
    /// request is out.
    fn lost_on_b() -> (Fixture, pb::Volume) {
        let mut f = Fixture::new(1);
        f.identity();
        f.engine.peer_stores.insert(
            "fl-b".into(),
            ([91; 16], 2, Some("127.0.0.1:1".parse().unwrap())),
        );
        let mut v = f.volume.clone();
        for row in &mut v.chunks {
            row.isr_ver = 1;
            row.isr_refs = vec![store_of("fl-a", 81)];
        }
        let rt = f.engine.targets.get_mut("v").unwrap();
        for (i, row) in v.chunks.iter().enumerate() {
            rt.merge_chunk(i, row);
        }
        f.engine.drive_replacement("v");
        (f, v)
    }

    /// A node without room is not asked about its next chunk either.
    #[test]
    fn a_full_node_is_asked_again_after_the_next_refresh() {
        let (mut f, v) = lost_on_b();
        let sent = |f: &Fixture| waiting(f, |w| matches!(w, MetaWait::Replace { .. }));
        let id = sent(&f).expect("no request");
        f.answer(
            id,
            Answer::Failed {
                code: flaminio_metaclient::Code::ResourceExhausted,
                message: "full".into(),
            },
        );
        assert_eq!(sent(&f), None, "asked again at once");
        f.refresh(v);
        assert!(sent(&f).is_some(), "not asked again after a refresh");
    }

    /// A refused replacement neither repeats at once nor holds up the next chunk's.
    #[test]
    fn a_refused_replacement_waits_for_the_next_refresh() {
        let (mut f, v) = lost_on_b();
        let refused = [
            Answer::ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse::default()),
            Answer::Failed {
                code: flaminio_metaclient::Code::FailedPrecondition,
                message: "refused".into(),
            },
        ];
        for (chunk, answer) in (0..).zip(refused) {
            let id = waiting(&f, |w| matches!(w, MetaWait::Replace { .. })).expect("no request");
            assert!(matches!(
                f.engine.meta_waits[&id],
                MetaWait::Replace { chunk: c, .. } if c == chunk
            ));
            f.answer(id, answer);
        }
        let sent = |f: &Fixture| waiting(f, |w| matches!(w, MetaWait::Replace { .. }));
        assert_eq!(sent(&f), None, "asked again at once");
        f.refresh(v);
        assert!(sent(&f).is_some(), "not asked again after a refresh");
    }

    #[test]
    fn a_refused_drop_waits_for_the_next_refresh() {
        let refused = [
            Answer::ChangeIsr(pb::ChangeIsrResponse {
                applied: false,
                epoch: 7,
                chunks: Vec::new(),
            }),
            Answer::Failed {
                code: flaminio_metaclient::Code::FailedPrecondition,
                message: "refused".into(),
            },
        ];
        for answer in refused {
            let mut f = Fixture::new(1);
            f.identity();
            let mut v = f.volume.clone();
            for row in &mut v.chunks {
                *row = replacing(row.clone());
                row.isr_ver = 1;
                row.replica_refs.push(store_of("fl-b", 91));
                row.isr_refs = vec![store_of("fl-a", 81), store_of("fl-b", 91)];
            }
            let rt = f.engine.targets.get_mut("v").unwrap();
            for (i, row) in v.chunks.iter().enumerate() {
                rt.merge_chunk(i, row);
            }
            let sent = |f: &Fixture| waiting(f, |w| matches!(w, MetaWait::ReplaceDrop { .. }));
            f.engine.drive_replacement("v");
            let id = sent(&f).expect("the old stores are not dropped");
            f.answer(id, answer);
            assert_eq!(sent(&f), None, "asked again at once");
            f.refresh(v);
            assert!(sent(&f).is_some(), "not asked again after a refresh");
        }
    }

    #[test]
    fn a_chunk_whose_release_slots_are_full_is_not_replaced() {
        let mut f = Fixture::new(1);
        f.identity();
        f.engine.peer_stores.insert(
            "fl-b".into(),
            ([91; 16], 2, Some("127.0.0.1:1".parse().unwrap())),
        );
        let mut v = f.volume.clone();
        for row in &mut v.chunks {
            row.isr_ver = 1;
            row.isr_refs = vec![store_of("fl-a", 81)];
        }
        v.chunks[0].released_refs = vec![store_of("fl-b", 71), store_of("fl-b", 72)];
        let rt = f.engine.targets.get_mut("v").unwrap();
        for (i, row) in v.chunks.iter().enumerate() {
            rt.merge_chunk(i, row);
        }
        f.engine.drive_replacement("v");
        let id = waiting(&f, |w| matches!(w, MetaWait::Replace { .. })).expect("no request");
        assert!(matches!(
            f.engine.meta_waits[&id],
            MetaWait::Replace { chunk: 1, .. }
        ));
    }

    #[test]
    fn every_way_a_local_session_ends_closes_it_in_the_store() {
        type End = fn(&mut Fixture);
        let ends: [(&str, End); 5] = [
            ("retried Hello", |f| {
                f.engine.retry_hello(Instant::now(), "v", 0);
            }),
            ("changed roles", |f| {
                let rt = f.engine.targets.get_mut("v").unwrap();
                rt.view.chunks[0].isr.retain(|n| *n != 0);
                f.engine.close_stale_role_sessions(Instant::now(), "v");
            }),
            ("initial copies", |f| {
                f.volume.chunks[0].initial_pending_refs = vec![store_of("fl-b", 81)];
                f.identity();
                f.engine.refresh_pending_initial(Instant::now(), "v");
            }),
            ("deposed target", |f| {
                f.answer(
                    ISR,
                    Answer::ChangeIsr(pb::ChangeIsrResponse {
                        applied: false,
                        epoch: 8,
                        chunks: f.volume.chunks.clone(),
                    }),
                );
                assert!(!f.engine.targets.contains_key("v"), "not deposed");
            }),
            ("removed target", |f| {
                f.engine.remove_target("v", 1, IoError::Deposed);
            }),
        ];
        for (name, end) in ends {
            let mut f = Fixture::new(1);
            earn_local(&mut f);
            local_hello(&mut f, 50);
            f.finish_hellos();
            let Some(Sess::Local {
                sref: Some(sref), ..
            }) = f.engine.targets["v"].sessions.get(&0)
            else {
                panic!("{name}: no local session");
            };
            let sref = *sref;
            assert!(f.engine.service.still_fenced_at(sref), "{name}");
            assert_eq!(f.engine.net.admission().active_count(), 1, "{name}");
            end(&mut f);
            assert!(
                !f.engine.service.still_fenced_at(sref),
                "{name}: still open"
            );
            assert_eq!(f.engine.net.admission().active_count(), 0, "{name}");
        }
    }

    #[test]
    fn stale_refresh_does_not_regress_identity_rows() {
        let mut f = Fixture::new(1);
        f.identity();
        let mut change = |version, pending: usize| {
            let row = pb::ChunkMeta {
                isr_ver: version,
                initial_pending_refs: vec![store_of("fl-b", 81); pending],
                ..f.volume.chunks[0].clone()
            };
            let rt = f.engine.targets.get_mut("v").unwrap();
            rt.merge_chunk(0, &row);
            let held = &rt.members.rows()[0];
            assert_eq!(rt.view.chunks[0].isr_ver, held.version);
            (held.version, held.pending_initial)
        };
        assert_eq!(change(1, 1), (1, 1));
        assert_eq!(change(1, 0), (1, 0));
        assert_eq!(change(1, 1), (1, 0));
        assert_eq!(change(5, 0), (5, 0));
        assert_eq!(change(1, 1), (5, 0));
    }

    const LID: [u8; 16] = [9; 16];

    /// The chunks of a volume that is read in two pages, and the first of its second page.
    const PAGED: u32 = SECOND + 2;
    const SECOND: u32 = PAGE_ROWS as u32;

    /// "v" is what enrollment leaves of an old volume too large for one reply: of first epoch 0,
    /// named by its incarnation, and read in pages.
    fn paged() -> Fixture {
        let mut f = Fixture::with_chunks(1, PAGED);
        f.identity();
        f.volume.first_epoch = 0;
        f.volume.legacy_incarnation = LID.to_vec();
        f.volume.initialization.as_mut().unwrap().first_epoch = 0;
        let rt = f.engine.targets.get_mut("v").unwrap();
        (rt.first_epoch, rt.legacy_incarnation) = (0, LID);
        f
    }

    fn legacy_proof() -> VerifiedHandoff {
        verified(&signed("v", 7, Some(LID)))
    }

    /// The page from `chunk` on that the service answers for "v" at header revision 40, gate 41.
    fn page_of(f: &Fixture, chunk: u32) -> pb::ReadIdentityVolumePageResponse {
        let mut header = f.volume.clone();
        header.chunks.clear();
        header.paged_legacy = true;
        let count = f.volume.chunks.len() as u32;
        let next_chunk = count.min(chunk + PAGE_ROWS as u32);
        pb::ReadIdentityVolumePageResponse {
            header: Some(header),
            chunks: (chunk..next_chunk)
                .map(|index| pb::IndexedChunk {
                    index,
                    chunk: Some(f.volume.chunks[index as usize].clone()),
                })
                .collect(),
            next_chunk,
            complete: next_chunk == count,
            header_revision: 40,
            replica_gate_revision: 41,
        }
    }

    fn too_large() -> Answer {
        Answer::Failed {
            code: flaminio_metaclient::Code::FailedPrecondition,
            message: "volume is paged_legacy: read it in pages".into(),
        }
    }

    /// The page requests made since the last call: first chunk, header and gate revision.
    fn pages_asked(calls: &Mutex<Vec<Call>>) -> Vec<(u32, i64, i64)> {
        std::mem::take(&mut *calls.lock().unwrap())
            .into_iter()
            .filter_map(|call| match call {
                Call::ReadIdentityVolumePage(r) => {
                    assert_eq!((r.first_epoch, &r.legacy_incarnation[..]), (0, &LID[..]));
                    Some((
                        r.next_chunk,
                        r.expected_header_revision,
                        r.expected_replica_gate_revision,
                    ))
                }
                _ => None,
            })
            .collect()
    }

    fn wait_of(f: &Fixture, want: impl Fn(&MetaWait) -> bool) -> u64 {
        *f.engine
            .meta_waits
            .iter()
            .find(|(_, w)| want(w))
            .expect("no such metadata call")
            .0
    }

    /// Starts an attach of a volume whose GetVolume refuses as paged.
    fn attach_in_pages() -> (Fixture, Arc<Mutex<Vec<Call>>>) {
        let mut f = paged();
        let calls = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(RecMeta(calls.clone()));
        f.engine.targets.clear();
        f.engine.meta_waits.clear();
        f.engine.out.clear();
        f.engine.handle(Input::Attach {
            kind: Kind::Client,
            volume: "v".into(),
            generation: 15,
            proof: legacy_proof(),
        });
        let nodes = wait_of(&f, |w| matches!(w, MetaWait::Attach { part: 1, .. }));
        let volume = wait_of(&f, |w| matches!(w, MetaWait::Attach { part: 0, .. }));
        f.answer(volume, too_large());
        f.answer(
            nodes,
            Answer::ListNodes(pb::ListNodesResponse {
                nodes: ["fl-a", "fl-b"]
                    .map(|id| pb::Node {
                        id: id.into(),
                        address: "127.0.0.1:1".into(),
                        store_uuid: Uuid([81; 16]).to_string(),
                        store_generation: 1,
                        ..Default::default()
                    })
                    .into(),
            }),
        );
        (f, calls)
    }

    fn answer_attach_page(f: &mut Fixture, page: pb::ReadIdentityVolumePageResponse) {
        let id = wait_of(f, |w| matches!(w, MetaWait::AttachPage { .. }));
        f.answer(id, Answer::ReadIdentityVolumePage(page));
    }

    #[test]
    fn a_paged_volume_starts_once_every_page_is_read() {
        let (mut f, calls) = attach_in_pages();
        assert_eq!(pages_asked(&calls), [(0, 0, 0)]);
        let page = page_of(&f, 0);
        answer_attach_page(&mut f, page);
        // The next page is of the same header and gate, or the service refuses it.
        assert_eq!(pages_asked(&calls), [(SECOND, 40, 41)]);
        assert!(f.engine.prepared.is_empty(), "started on a partial read");
        assert!(f.engine.take_output().is_empty());
        let page = page_of(&f, SECOND);
        answer_attach_page(&mut f, page);
        assert!(matches!(
            &f.engine.take_output()[..],
            [Output::MarkEpoch { volume, generation: 15, epoch: 7 }] if volume == "v"
        ));
        f.engine.handle(Input::Marked {
            volume: "v".into(),
            generation: 15,
        });
        assert_eq!(f.engine.attachment_generation("v"), Some(15));
        let rt = &f.engine.targets["v"];
        assert!(rt.paged && rt.identity);
        assert_eq!((rt.first_epoch, rt.legacy_incarnation), (0, LID));
        assert_eq!(rt.view.chunks.len(), PAGED as usize);
    }

    #[test]
    fn pages_that_do_not_make_one_view_fail_the_attach() {
        type Change = fn(&mut pb::ReadIdentityVolumePageResponse);
        let cases: [(&str, Change); 12] = [
            ("no progress", |p| {
                p.chunks.clear();
                (p.next_chunk, p.complete) = (SECOND, false);
            }),
            ("little progress", |p| {
                p.chunks.truncate(1);
                (p.next_chunk, p.complete) = (SECOND + 1, false);
            }),
            ("too many rows", |p| {
                let row = p.chunks[0].clone();
                let row = |index| pb::IndexedChunk {
                    index,
                    ..row.clone()
                };
                p.chunks = (SECOND..2 * SECOND).map(row).collect();
                (p.next_chunk, p.complete) = (2 * SECOND, false);
            }),
            ("header", |p| p.header_revision += 1),
            ("gate", |p| p.replica_gate_revision += 1),
            ("epoch", |p| p.header.as_mut().unwrap().first_epoch = 1),
            ("incarnation", |p| {
                p.header.as_mut().unwrap().legacy_incarnation = vec![8; 16]
            }),
            ("volume", |p| p.header.as_mut().unwrap().id = "w".into()),
            ("gap", |p| p.chunks[0].index += 1),
            ("repeat", |p| p.chunks[0].index = 0),
            ("no row", |p| p.chunks[0].chunk = None),
            ("short", |p| p.chunks.clear()),
        ];
        for (name, change) in cases {
            let (mut f, calls) = attach_in_pages();
            let page = page_of(&f, 0);
            answer_attach_page(&mut f, page);
            let mut page = page_of(&f, SECOND);
            change(&mut page);
            pages_asked(&calls);
            answer_attach_page(&mut f, page);
            assert!(
                matches!(
                    &f.engine.take_output()[..],
                    [Output::AttachFailed { volume, generation: 15, .. }] if volume == "v"
                ),
                "{name}"
            );
            assert!(pages_asked(&calls).is_empty(), "{name}");
            assert!(f.engine.attaching.is_empty() && f.engine.prepared.is_empty());
        }
        // The service refuses a page whose header or gate has moved on.
        let (mut f, _) = attach_in_pages();
        let id = wait_of(&f, |w| matches!(w, MetaWait::AttachPage { .. }));
        f.answer(
            id,
            Answer::Failed {
                code: flaminio_metaclient::Code::Aborted,
                message: "page predicates changed".into(),
            },
        );
        assert!(matches!(
            &f.engine.take_output()[..],
            [Output::AttachFailed { generation: 15, .. }]
        ));
    }

    #[test]
    fn a_paged_refresh_applies_whole_or_not_at_all() {
        let mut f = paged();
        let calls = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(RecMeta(calls.clone()));
        for c in &mut f.volume.chunks {
            c.isr_refs = vec![store_of("fl-a", 81)];
            c.isr_ver = 5;
        }
        let versions = |f: &Fixture| {
            let chunks = &f.engine.targets["v"].view.chunks;
            chunks.iter().map(|c| c.isr_ver).collect::<Vec<_>>()
        };
        let all = |version| vec![version; PAGED as usize];
        let answer = |f: &mut Fixture, page| {
            let id = wait_of(f, |w| matches!(w, MetaWait::RefreshPage { .. }));
            let answer = Answer::ReadIdentityVolumePage(page);
            f.engine.on_meta(Instant::now(), id, answer);
        };
        f.answer(REFRESH, too_large());
        assert_eq!(pages_asked(&calls), [(0, 0, 0)]);
        let first = page_of(&f, 0);
        answer(&mut f, first.clone());
        assert_eq!(pages_asked(&calls), [(SECOND, 40, 41)]);
        assert_eq!(versions(&f), all(0), "half a view was applied");
        // The gate moved between the pages: what was read is dropped, and nothing asked again now.
        let mut second = page_of(&f, SECOND);
        second.replica_gate_revision += 1;
        answer(&mut f, second);
        assert_eq!(versions(&f), all(0));
        assert!(f.engine.targets["v"].page.is_none());
        assert!(pages_asked(&calls).is_empty());
        // The target's next read starts from the first page.
        f.clock.0.store(1_100, Ordering::Relaxed);
        let rt = f.engine.targets.get_mut("v").unwrap();
        rt.sm.tick(1_100);
        f.engine.drain(Instant::now(), "v");
        assert_eq!(pages_asked(&calls), [(0, 0, 0)]);
        answer(&mut f, first);
        let second = page_of(&f, SECOND);
        answer(&mut f, second);
        assert_eq!(versions(&f), all(5));
    }

    /// Applies a page to a read that has none yet.
    fn read_of(page: pb::ReadIdentityVolumePageResponse) -> (PageAssembly, Result<bool, String>) {
        let header = page.header.as_ref().unwrap();
        let mut read = PageAssembly {
            header: pb::Volume::default(),
            chunks: Vec::new(),
            header_revision: 0,
            gate_revision: 0,
            next_chunk: 0,
            first_epoch: header.first_epoch,
            lid: header.legacy_incarnation.clone(),
        };
        let applied = apply_page(&mut read, page);
        (read, applied)
    }

    /// The row of a chunk with every list as long as the service can record it: five replicas and
    /// the destination of a move, all in sync, and two released copies.
    fn largest_row() -> pb::ChunkMeta {
        let store = |i: usize| store_of(&format!("{i:0>128}"), 81);
        let stores = |n| (0..n).map(store).collect::<Vec<_>>();
        pb::ChunkMeta {
            identity_schema: 2,
            replica_refs: stores(6),
            isr_refs: stores(6),
            moving_from_ref: Some(store(0)),
            moving_to_ref: Some(store(5)),
            released_refs: stores(2),
            isr_ver: u64::MAX,
            move_kind: 1,
            move_operation: vec![7; 16],
            initial_operation: vec![7; 16],
            ..Default::default()
        }
    }

    /// A page takes every volume the service can have, and no byte more than it sends.
    #[test]
    fn a_page_holds_what_the_service_can_send() {
        let apply = |page| read_of(page).1;
        let len = flaminio_metaclient::volume_page_encoded_len;
        // Names of 128 bytes, five replicas, and in every chunk a move and all it can have besides.
        let mut f = paged();
        f.volume.id = "v".repeat(128);
        f.volume.target = "n".repeat(128);
        f.volume.fenced_refs = vec![store_of(&"n".repeat(128), 81); 16];
        (f.volume.replicas, f.volume.epoch) = (5, u64::MAX);
        f.volume.chunks.fill(largest_row());
        let mut page = page_of(&f, 0);
        assert!(len(&page) > PAGE_BYTES * 9 / 10, "{}", len(&page));
        assert_eq!(apply(page.clone()), Ok(false));
        // Up to the bound and past it, by a text that no service gives.
        let pad = |page: &mut pb::ReadIdentityVolumePageResponse, bytes| {
            let header = page.header.as_mut().unwrap();
            header.target.push_str(&"x".repeat(bytes));
        };
        // The first makes every length as wide as it will be.
        pad(&mut page, 20_000);
        let rest = PAGE_BYTES - len(&page);
        pad(&mut page, rest);
        assert_eq!(len(&page), PAGE_BYTES);
        assert_eq!(apply(page.clone()), Ok(false));
        pad(&mut page, 1);
        assert!(apply(page).unwrap_err().contains("exceeds"));
    }

    /// A row is refused at its page, before it is kept, when a list in it is longer than any that
    /// the service records: an empty reference is far larger in memory than in the page.
    #[test]
    fn a_page_with_a_longer_row_than_the_service_records_is_refused() {
        let mut f = paged();
        f.volume.replicas = 5;
        f.volume.chunks.fill(largest_row());
        let first = page_of(&f, 0);
        let apply = |row: &pb::ChunkMeta| {
            let mut page = first.clone();
            page.chunks[1].chunk = Some(row.clone());
            let (read, applied) = read_of(page);
            assert_eq!(read.chunks.len(), if applied.is_ok() { 128 } else { 1 });
            applied
        };
        // A new chunk none of whose copies is there yet.
        let initial = pb::ChunkMeta {
            replica_refs: largest_row().replica_refs[..5].to_vec(),
            isr_refs: largest_row().isr_refs[..5].to_vec(),
            initial_pending_refs: largest_row().replica_refs[..5].to_vec(),
            moving_from_ref: None,
            moving_to_ref: None,
            released_refs: vec![],
            move_kind: 0,
            move_operation: vec![],
            ..largest_row()
        };
        let names = |n: usize| (0..n).map(|i| format!("{i:0>128}")).collect::<Vec<_>>();
        let named = pb::ChunkMeta {
            replicas: names(6),
            isr: names(6),
            moving_from: names(1).remove(0),
            moving_to: names(6).remove(5),
            ..Default::default()
        };
        for row in [&largest_row(), &initial, &named] {
            assert_eq!(apply(row), Ok(false));
        }
        type Longer = fn(&mut pb::ChunkMeta);
        let cases: [(&str, &pb::ChunkMeta, Longer); 9] = [
            ("replicas", &largest_row(), |c| {
                c.replica_refs.push(store_of("n", 81))
            }),
            ("in sync", &largest_row(), |c| {
                c.isr_refs.push(store_of("n", 81))
            }),
            ("released", &largest_row(), |c| {
                c.released_refs.push(Default::default())
            }),
            ("pending", &initial, |c| {
                c.initial_pending_refs.push(Default::default())
            }),
            ("names beside references", &largest_row(), |c| {
                c.replicas.push(String::new())
            }),
            ("in-sync names beside references", &largest_row(), |c| {
                c.isr.push(String::new())
            }),
            ("replica names", &named, |c| c.replicas.push("n".into())),
            ("in-sync names", &named, |c| c.isr.push("n".into())),
            ("references beside names", &named, |c| {
                c.isr_refs = vec![Default::default(); 7]
            }),
        ];
        for (name, row, longer) in cases {
            let mut row = row.clone();
            longer(&mut row);
            assert!(apply(&row).unwrap_err().contains("invalid row"), "{name}");
        }
    }

    /// So is a header with chunks of its own, which the service sends as rows, or too many fences.
    #[test]
    fn a_page_with_a_longer_header_than_the_service_sends_is_refused() {
        let mut f = paged();
        f.volume.fenced_refs = vec![store_of("n", 81); 16];
        let first = page_of(&f, 0);
        assert_eq!(read_of(first.clone()).1, Ok(false));
        type Longer = fn(&mut pb::Volume);
        let cases: [(&str, Longer); 2] = [
            ("chunks", |h| h.chunks.push(Default::default())),
            ("fences", |h| h.fenced_refs.push(Default::default())),
        ];
        for (name, longer) in cases {
            let mut page = first.clone();
            longer(page.header.as_mut().unwrap());
            let (read, applied) = read_of(page);
            assert!(applied.unwrap_err().contains("invalid header"), "{name}");
            assert!(read.header.chunks.is_empty() && read.header.fenced_refs.is_empty());
        }
    }

    /// A finished read is the header with every row, moved there and not copied.
    #[test]
    fn a_finished_read_holds_its_rows_once() {
        let f = paged();
        let (mut read, applied) = read_of(page_of(&f, 0));
        assert_eq!(applied, Ok(false));
        assert_eq!(apply_page(&mut read, page_of(&f, SECOND)), Ok(true));
        assert!(read.chunks.is_empty());
        assert_eq!(read.header.chunks, f.volume.chunks);
    }

    #[test]
    fn a_refresh_page_not_full_or_with_too_many_rows_is_dropped() {
        for rows in [0, 1, SECOND - 1, PAGED + 1] {
            let mut f = paged();
            let calls = Arc::new(Mutex::new(Vec::new()));
            f.engine.meta = Box::new(RecMeta(calls.clone()));
            f.answer(REFRESH, too_large());
            pages_asked(&calls);
            let mut page = page_of(&f, 0);
            let row = page.chunks.remove(0);
            page.chunks = (0..rows)
                .map(|index| pb::IndexedChunk {
                    index,
                    ..row.clone()
                })
                .collect();
            page.next_chunk = rows;
            let id = wait_of(&f, |w| matches!(w, MetaWait::RefreshPage { .. }));
            let answer = Answer::ReadIdentityVolumePage(page);
            f.engine.on_meta(Instant::now(), id, answer);
            assert!(f.engine.targets["v"].page.is_none(), "{rows}");
            assert!(pages_asked(&calls).is_empty(), "{rows}");
        }
    }

    /// Metadata that fails at any step of a Hello opens no session and keeps no slot or grant
    /// memory, and a later Hello opens once metadata answers again.
    #[test]
    fn a_metadata_outage_during_bootstrap_opens_nothing_and_recovers() {
        type Step = fn(&MetaWait) -> bool;
        let steps: [(&str, Step); 4] = [
            ("open", |w| matches!(w, MetaWait::OpenGrant { .. })),
            ("page", |w| matches!(w, MetaWait::GrantPage { .. })),
            ("finish", |w| matches!(w, MetaWait::FinishGrant { .. })),
            ("complete", |w| {
                matches!(w, MetaWait::CompleteInitial { .. })
            }),
        ];
        for (failing, (name, step)) in steps.iter().enumerate() {
            let mut f = Fixture::new(1);
            local_hello(&mut f, 1);
            for (_, step) in &steps[..failing] {
                let id = wait_of(&f, step);
                let answer = f.grant_answer(id);
                f.answer(id, answer);
            }
            let id = wait_of(&f, step);
            f.answer(
                id,
                Answer::Failed {
                    code: flaminio_metaclient::Code::Unavailable,
                    message: "metadata down".into(),
                },
            );
            assert!(f.engine.pending_hello.is_empty(), "{name}");
            let admission = f.engine.net.admission();
            assert_eq!(admission.pending_count(), 0, "{name}");
            assert_eq!(admission.active_count(), 0, "{name}");
            assert!(
                !matches!(
                    f.engine.targets["v"].sessions.get(&0),
                    Some(Sess::Local { sref: Some(_), .. })
                ),
                "{name}: opened without metadata"
            );
            // Copies appear only under a finished grant.
            assert_eq!(
                f.engine.service.store().chunks().is_empty(),
                *name != "complete",
                "{name}"
            );
            earn_local(&mut f);
            local_hello(&mut f, 50);
            f.finish_hellos();
            assert!(
                matches!(
                    f.engine.targets["v"].sessions.get(&0),
                    Some(Sess::Local { sref: Some(_), .. })
                ),
                "{name}: no session after the outage"
            );
        }
    }

    /// Fails the grant in progress as the service does when the membership changed meanwhile.
    fn change_grant(f: &mut Fixture) {
        fail_grant_finish(f, flaminio_metaclient::Code::Aborted);
    }

    fn fail_grant_finish(f: &mut Fixture, code: flaminio_metaclient::Code) {
        let steps: [fn(&MetaWait) -> bool; 2] = [
            |w| matches!(w, MetaWait::OpenGrant { .. }),
            |w| matches!(w, MetaWait::GrantPage { .. }),
        ];
        for step in steps {
            let id = wait_of(f, step);
            let answer = f.grant_answer(id);
            f.answer(id, answer);
        }
        let id = wait_of(f, |w| matches!(w, MetaWait::FinishGrant { .. }));
        f.answer(
            id,
            Answer::Failed {
                code,
                message: "grant authority changed".into(),
            },
        );
    }

    /// A grant that changed under a Hello has the next Hello sent at once, a bounded number of
    /// times until a session opens.
    #[test]
    fn a_changed_grant_is_asked_for_again_at_once() {
        let mut f = Fixture::new(1);
        // Both chunks' copies exist, so the next Hello opens as a member.
        f.engine.retry_hello(Instant::now(), "v", 0);
        f.finish_hellos();
        for _ in 0..2 {
            f.engine.retry_hello(Instant::now(), "v", 0);
            for _ in 0..HELLO_RETRIES {
                change_grant(&mut f);
                assert_eq!(f.engine.pending_hello.len(), 1, "no new Hello");
            }
            f.finish_hellos();
            assert!(matches!(
                f.engine.targets["v"].sessions.get(&0),
                Some(Sess::Local { sref: Some(_), .. })
            ));
        }
        f.engine.retry_hello(Instant::now(), "v", 0);
        for _ in 0..=HELLO_RETRIES {
            change_grant(&mut f);
        }
        assert!(f.engine.pending_hello.is_empty(), "retried without a bound");
        assert_eq!(f.engine.net.admission().pending_count(), 0);
    }

    /// The completion of a node's first copies loses to another node's: the versions it read are
    /// old, so it is asked for again at once.
    #[test]
    fn an_overtaken_completion_is_asked_for_again_at_once() {
        let mut f = Fixture::new(1);
        f.engine.retry_hello(Instant::now(), "v", 0);
        let steps: [fn(&MetaWait) -> bool; 3] = [
            |w| matches!(w, MetaWait::OpenGrant { .. }),
            |w| matches!(w, MetaWait::GrantPage { .. }),
            |w| matches!(w, MetaWait::FinishGrant { .. }),
        ];
        for step in steps {
            let id = wait_of(&f, step);
            let answer = f.grant_answer(id);
            f.answer(id, answer);
        }
        let id = wait_of(&f, |w| matches!(w, MetaWait::CompleteInitial { .. }));
        f.answer(
            id,
            Answer::Failed {
                code: flaminio_metaclient::Code::Aborted,
                message: "chunk version".into(),
            },
        );
        assert_eq!(f.engine.pending_hello.len(), 1, "no new Hello");
        f.finish_hellos();
        assert!(f.engine.targets["v"].sm.session_open(0));
    }

    /// A refusal that comes after the request timeout failed the session starts no new one: the
    /// target reconnects in its own time.
    #[test]
    fn a_refusal_after_the_timeout_opens_no_session() {
        let mut f = Fixture::new(1);
        f.engine.retry_hello(Instant::now(), "v", 0);
        let rt = f.engine.targets.get_mut("v").unwrap();
        assert!(rt.sm.hello_pending(0));
        rt.sm.tick(u64::MAX / 2);
        assert!(!rt.sm.hello_pending(0), "the session did not time out");
        change_grant(&mut f);
        assert!(!f.engine.targets["v"].sm.hello_pending(0));
        assert!(f.engine.pending_hello.is_empty(), "sent a new Hello");
    }

    /// The same refusal from a remote replica, which arrives as its connection's close. Replies
    /// that open no session do not renew the bound.
    #[test]
    fn a_remote_changed_grant_does_not_wait_for_the_timeout() {
        for (why, again) in [
            (format!("refused: {GRANT_CHANGED}"), true),
            (format!("refused: {INITIAL_REOPEN}"), true),
            ("refused: grant".into(), false),
        ] {
            for unknown_reply in [false, true] {
                let mut f = Fixture::new(2);
                let session = |f: &Fixture| match f.engine.targets["v"].sessions.get(&1) {
                    Some(Sess::Remote { key, session, .. }) => (*key, *session),
                    _ => panic!("no session to fl-b"),
                };
                f.engine.retry_hello(Instant::now(), "v", 1);
                for turn in 1..=HELLO_RETRIES + 1 {
                    let (key, id) = session(&f);
                    if unknown_reply {
                        let (uuid, generation, _) = f.engine.peer_stores["fl-b"];
                        let frame = Frame::FencedIdentity {
                            req: u64::MAX,
                            actual_device_uuid: uuid,
                            actual_store_generation: generation,
                            epoch: f.engine.targets["v"].sm.epoch(),
                            session: id,
                            uncertain: Default::default(),
                        };
                        f.engine.handle(Input::Net(NetEvent::Reply { key, frame }));
                    }
                    f.engine.handle(Input::Net(NetEvent::Lost {
                        key,
                        why: why.clone(),
                    }));
                    assert_eq!(
                        session(&f).0 != key,
                        again && turn <= HELLO_RETRIES,
                        "{why}, {turn}"
                    );
                }
            }
        }
    }

    /// What a remote replica answers when its grant's last step fails: only a changed membership
    /// is named as such.
    #[test]
    fn a_replica_names_a_changed_grant_in_its_refusal() {
        use flaminio_metaclient::Code;
        for (code, reason) in [(Code::Aborted, GRANT_CHANGED), (Code::Unavailable, "grant")] {
            let mut f = Fixture::new(1);
            let (tx, rx) = channel::unbounded();
            f.engine.handle(Input::Net(NetEvent::Opened {
                conn: 7,
                accepted: Box::new(opened_identity(
                    "v",
                    "fl-b",
                    7,
                    1,
                    2 << 20,
                    1 << 20,
                    vec![0],
                )),
                replies: tx,
            }));
            fail_grant_finish(&mut f, code);
            let replies: Vec<_> = std::iter::from_fn(|| rx.try_recv().ok()).collect();
            assert!(
                matches!(&replies[..], [Reply::Close(why)] if why == reason),
                "{code:?}: {} replies",
                replies.len()
            );
        }
    }

    #[test]
    fn late_grant_after_cancel_is_cancelled() {
        let mut f = Fixture::new(1);
        let calls = Arc::new(Mutex::new(Vec::new()));
        f.engine.meta = Box::new(RecMeta(calls.clone()));
        let (tx, _rx) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 7,
            accepted: Box::new(opened_identity(
                "v",
                "fl-b",
                7,
                1,
                2 << 20,
                1 << 20,
                vec![0],
            )),
            replies: tx,
        }));
        let open_id = *f
            .engine
            .meta_waits
            .iter()
            .find(|(_, wait)| matches!(wait, MetaWait::OpenGrant { .. }))
            .map(|(id, _)| id)
            .expect("OpenGrant");
        f.engine.handle(Input::Net(NetEvent::Closed { conn: 7 }));
        f.engine.handle(Input::Meta {
            id: open_id,
            answer: Answer::OpenReplicaGrant(pb::OpenReplicaGrantResponse {
                grant: vec![9; 32],
                cursor: 0,
                request_digest: vec![2; 32],
                expires_in_ms: 30_000,
            }),
        });
        assert!(
            calls
                .lock()
                .unwrap()
                .iter()
                .any(|c| matches!(c, Call::CancelReplicaGrant(r) if r.grant == vec![9; 32])),
            "late grant id must be cancelled"
        );
    }

    #[test]
    fn oversized_grant_page_is_refused_before_bootstrap() {
        let mut f = Fixture::new(1);
        let (tx, rx) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 8,
            accepted: Box::new(opened_identity(
                "v",
                "fl-b",
                7,
                1,
                2 << 20,
                1 << 20,
                vec![0],
            )),
            replies: tx,
        }));
        let open_id = *f
            .engine
            .meta_waits
            .iter()
            .find(|(_, wait)| matches!(wait, MetaWait::OpenGrant { .. }))
            .map(|(id, _)| id)
            .unwrap();
        f.engine.handle(Input::Meta {
            id: open_id,
            answer: f.grant_answer(open_id),
        });
        let page_id = *f
            .engine
            .meta_waits
            .iter()
            .find(|(_, wait)| matches!(wait, MetaWait::GrantPage { .. }))
            .map(|(id, _)| id)
            .unwrap();
        f.engine.handle(Input::Meta {
            id: page_id,
            answer: Answer::ReadReplicaGrantPage(pb::ReadReplicaGrantPageResponse {
                assignments: (0..257)
                    .map(|chunk| pb::SessionAssignment {
                        chunk,
                        role: pb::Role::Member as i32,
                        r#ref: Some(pb::ReplicaRef {
                            node: "fl-a".into(),
                            device_uuid: Uuid([81; 16]).to_string(),
                        }),
                        ..Default::default()
                    })
                    .collect(),
                next_cursor: 257,
                complete: true,
                request_digest: vec![2; 32],
            }),
        });
        assert!(f.engine.pending_hello.is_empty());
        assert!(matches!(rx.try_recv(), Ok(crate::replica::Reply::Close(_))));
    }

    #[test]
    fn admission_failure_after_ready_uninstalls_the_session() {
        let mut f = Fixture::new(1);
        for i in 0..flaminio_net::session::MAX_ACTIVE_PER_PEER {
            f.engine
                .net
                .admission()
                .activate("fl-b", &format!("other-{i}"), 0)
                .unwrap();
        }
        let (tx, rx) = channel::unbounded();
        f.engine.handle(Input::Net(NetEvent::Opened {
            conn: 9,
            accepted: Box::new(opened_identity(
                "v",
                "fl-b",
                7,
                1,
                2 << 20,
                1 << 20,
                vec![0],
            )),
            replies: tx,
        }));
        f.finish_hellos();
        assert!(f.engine.conns.is_empty());
        assert!(f.engine.pending_hello.is_empty());
        assert_eq!(f.engine.net.admission().pending_count(), 0);
        assert!(matches!(rx.try_recv(), Ok(crate::replica::Reply::Close(_))));
    }

    #[test]
    fn pending_initial_refresh_rehellos_when_the_count_changes() {
        let mut f = Fixture::new(1);
        {
            f.volume.chunks[0].initial_pending_refs = vec![store_of("fl-a", 81)];
            f.identity();
            let rt = f.engine.targets.get_mut("v").unwrap();
            rt.sm.set_pending_initial(0, 1);
        }
        f.engine.targets.get_mut("v").unwrap().sessions.insert(
            0,
            Sess::Local {
                session: 1,
                sref: None,
                roles: BTreeMap::new(),
                assignment_bytes: 0,
            },
        );
        let mut v = f.volume.clone();
        v.chunks[0].initial_pending_refs.clear();
        f.refresh(v);
        assert_eq!(f.engine.targets["v"].sm.pending_initial(0), 0);
        assert!(
            !f.engine.pending_hello.is_empty(),
            "a pending-count change must Hello again"
        );
    }

    /// What the engine sends as a store that held both chunks is replaced: one request at a
    /// time, the exact stores in each, and the old store dropped only once the new one joined.
    #[test]
    fn a_lost_store_is_replaced_chunk_by_chunk() {
        let mut f = Fixture::new(1);
        f.identity();
        f.engine.peer_stores.insert(
            "fl-b".into(),
            ([91; 16], 2, Some("127.0.0.1:1".parse().unwrap())),
        );
        let sent = |f: &Fixture| waiting(f, |w| matches!(w, MetaWait::Replace { .. }));
        f.engine.drive_replacement("v");
        assert_eq!(sent(&f), None, "the lost store is still in the ISR");

        let mut rows = f.volume.chunks.clone();
        for row in &mut rows {
            row.isr_ver = 1;
            row.isr_refs = vec![store_of("fl-a", 81)];
        }
        let merge = |f: &mut Fixture, rows: &[pb::ChunkMeta]| {
            let rt = f.engine.targets.get_mut("v").unwrap();
            for (i, row) in rows.iter().enumerate() {
                rt.merge_chunk(i, row);
            }
        };
        merge(&mut f, &rows);
        for (chunk, row) in rows.iter_mut().enumerate() {
            f.engine.drive_replacement("v");
            f.engine.drive_replacement("v");
            let id = sent(&f).expect("no replacement requested");
            assert!(matches!(
                f.engine.meta_waits[&id],
                MetaWait::Replace { chunk: c, .. } if c as usize == chunk
            ));
            *row = replacing(row.clone());
            f.answer(
                id,
                Answer::ReplaceReplicaStore(pb::ReplaceReplicaStoreResponse {
                    applied: true,
                    chunk: Some(row.clone()),
                    ..Default::default()
                }),
            );
        }
        assert_eq!(sent(&f), None);
        let rt = f.engine.targets.get_mut("v").unwrap();
        assert_eq!(
            Engine::<MemDevice>::roles_for(rt, 1),
            [(0, Role::ReplacementDest), (1, Role::ReplacementDest)].into()
        );

        for row in &mut rows {
            row.isr_ver = 2;
            row.isr_refs.push(store_of("fl-b", 91));
            row.replica_refs.push(store_of("fl-b", 91));
        }
        merge(&mut f, &rows);
        f.engine.drive_replacement("v");
        let id = waiting(&f, |w| matches!(w, MetaWait::ReplaceDrop { .. })).expect("no drop");
        assert!(matches!(
            &f.engine.meta_waits[&id],
            MetaWait::ReplaceDrop { chunks, .. } if *chunks == [0, 1]
        ));
        let rt = &f.engine.targets["v"];
        let Some(Step::Drop(drops)) = rt.members.next_step(1, |_| None) else {
            panic!("no drop");
        };
        let sent = change_pb(&rt.nodes, drops[0].clone());
        assert_eq!(
            sent,
            pb::IsrChange {
                chunk: 0,
                expected_ver: 2,
                change_replicas: true,
                new_isr_refs: vec![store_of("fl-a", 81), store_of("fl-b", 91)],
                new_replica_refs: vec![store_of("fl-a", 81), store_of("fl-b", 91)],
                expected_move_operation: vec![7; 16],
                ..Default::default()
            }
        );
    }
}
