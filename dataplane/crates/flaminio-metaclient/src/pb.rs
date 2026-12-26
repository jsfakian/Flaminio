//! The messages of `api/proto/flaminio/meta/v1/meta.proto` that the data plane uses, written
//! with prost's derives instead of generated, so the build needs no `protoc`. Field numbers
//! must match the proto file; the interop test against the Go server checks them.

#[derive(Clone, PartialEq, prost::Message)]
pub struct Node {
    #[prost(string, tag = "1")]
    pub id: String,
    #[prost(string, tag = "2")]
    pub address: String,
    #[prost(map = "string, string", tag = "3")]
    pub labels: std::collections::HashMap<String, String>,
    #[prost(bool, tag = "4")]
    pub alive: bool,
    #[prost(bool, tag = "5")]
    pub draining: bool,
    #[prost(string, tag = "20")]
    pub store_uuid: String,
    #[prost(uint64, tag = "21")]
    pub store_generation: u64,
    /// Set by ListNodes.
    #[prost(message, optional, tag = "72")]
    pub capacity: Option<NodeCapacity>,
}

/// A node store's capacity and use.
#[derive(Clone, Copy, PartialEq, prost::Message)]
pub struct CapacityReport {
    #[prost(uint64, tag = "1")]
    pub data_bytes: u64,
    /// With what was freed since the last checkpoint.
    #[prost(uint64, tag = "2")]
    pub used_bytes: u64,
    /// Freed, but held back from reuse; not in `used_bytes`.
    #[prost(uint64, tag = "3")]
    pub quarantined_bytes: u64,
    /// Chunk replica slots.
    #[prost(uint64, tag = "4")]
    pub slots: u64,
    #[prost(uint64, tag = "5")]
    pub slots_used: u64,
}

/// A node's capacity as the service sees it.
#[derive(Clone, Copy, PartialEq, prost::Message)]
pub struct NodeCapacity {
    /// Unset: no valid report of the node's present store.
    #[prost(message, optional, tag = "1")]
    pub report: Option<CapacityReport>,
    /// False: no readable ledger, so the node takes no new copy.
    #[prost(bool, tag = "2")]
    pub ledger: bool,
    #[prost(uint64, tag = "3")]
    pub committed_bytes: u64,
    #[prost(uint64, tag = "4")]
    pub committed_slots: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReplicaRef {
    #[prost(string, tag = "1")]
    pub node: String,
    #[prost(string, tag = "2")]
    pub device_uuid: String,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct RegisterNodeRequest {
    #[prost(message, optional, tag = "1")]
    pub node: Option<Node>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct RegisterNodeResponse {}

#[derive(Clone, PartialEq, prost::Message)]
pub struct NodeHeartbeatRequest {
    #[prost(string, tag = "1")]
    pub node: String,
    #[prost(string, tag = "20")]
    pub store_uuid: String,
    #[prost(uint64, tag = "21")]
    pub store_generation: u64,
    /// Without a valid one the node takes no new copy.
    #[prost(message, optional, tag = "72")]
    pub capacity: Option<CapacityReport>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct NodeHeartbeatResponse {
    #[prost(uint32, tag = "1")]
    pub ttl_seconds: u32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ChunkMeta {
    #[prost(string, repeated, tag = "1")]
    pub replicas: Vec<String>,
    #[prost(string, repeated, tag = "2")]
    pub isr: Vec<String>,
    #[prost(uint64, tag = "3")]
    pub isr_ver: u64,
    /// A requested move: empty if none.
    #[prost(string, tag = "4")]
    pub moving_from: String,
    #[prost(string, tag = "5")]
    pub moving_to: String,
    #[prost(message, repeated, tag = "20")]
    pub replica_refs: Vec<ReplicaRef>,
    #[prost(message, repeated, tag = "21")]
    pub isr_refs: Vec<ReplicaRef>,
    #[prost(message, optional, tag = "22")]
    pub moving_from_ref: Option<ReplicaRef>,
    #[prost(message, optional, tag = "23")]
    pub moving_to_ref: Option<ReplicaRef>,
    #[prost(message, repeated, tag = "24")]
    pub released_refs: Vec<ReplicaRef>,
    #[prost(bytes = "vec", tag = "25")]
    pub move_operation: Vec<u8>,
    #[prost(enumeration = "MoveKind", tag = "26")]
    pub move_kind: i32,
    #[prost(uint32, tag = "27")]
    pub identity_schema: u32,
    #[prost(message, repeated, tag = "28")]
    pub initial_pending_refs: Vec<ReplicaRef>,
    #[prost(bytes = "vec", tag = "29")]
    pub initial_operation: Vec<u8>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, prost::Enumeration)]
#[repr(i32)]
pub enum MoveKind {
    None = 0,
    Move = 1,
    Replacement = 2,
}

/// Limits on client I/O. A rate of 0 is unlimited; a burst of 0 is one second of its rate.
#[derive(Clone, Copy, PartialEq, prost::Message)]
pub struct QosPolicy {
    #[prost(uint64, tag = "1")]
    pub iops: u64,
    #[prost(uint64, tag = "2")]
    pub bytes_per_second: u64,
    #[prost(uint64, tag = "3")]
    pub burst_iops: u64,
    #[prost(uint64, tag = "4")]
    pub burst_bytes: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct Volume {
    #[prost(string, tag = "1")]
    pub id: String,
    #[prost(uint64, tag = "2")]
    pub size_bytes: u64,
    #[prost(uint64, tag = "3")]
    pub chunk_bytes: u64,
    #[prost(uint32, tag = "4")]
    pub replicas: u32,
    #[prost(uint32, tag = "5")]
    pub min_isr: u32,
    #[prost(uint64, tag = "6")]
    pub epoch: u64,
    #[prost(string, tag = "7")]
    pub target: String,
    #[prost(message, repeated, tag = "8")]
    pub chunks: Vec<ChunkMeta>,
    #[prost(enumeration = "UseProfile", tag = "9")]
    pub use_profile: i32,
    #[prost(message, optional, tag = "10")]
    pub initialization: Option<InitializationState>,
    /// A client's attach stands (docs/issues/17).
    #[prost(bool, tag = "16")]
    pub held: bool,
    /// The target is a maintenance target. Never with `held`.
    #[prost(bool, tag = "17")]
    pub maintenance: bool,
    #[prost(uint32, tag = "22")]
    pub identity_schema: u32,
    #[prost(message, repeated, tag = "23")]
    pub fenced_refs: Vec<ReplicaRef>,
    #[prost(bool, tag = "24")]
    pub paged_legacy: bool,
    #[prost(uint64, tag = "25")]
    pub first_epoch: u64,
    #[prost(bytes = "vec", tag = "26")]
    pub legacy_incarnation: Vec<u8>,
    #[prost(message, optional, tag = "40")]
    pub qos: Option<QosPolicy>,
}

// Keep enum fields as i32 on messages: unknown wire values must survive decoding for
// explicit admission rejection, rather than silently becoming legacy Unknown.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, prost::Enumeration)]
#[repr(i32)]
pub enum UseProfile {
    Unknown = 0,
    Raw = 1,
    Ext4 = 2,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, prost::Enumeration)]
#[repr(i32)]
pub enum InitializationPhase {
    Unknown = 0,
    SealedRaw = 1,
    FreshFs = 2,
    Reserved = 3,
    Started = 4,
    ReadyFs = 5,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitializationState {
    #[prost(enumeration = "InitializationPhase", tag = "1")]
    pub state: i32,
    #[prost(string, tag = "2")]
    pub operation: String,
    #[prost(string, tag = "3")]
    pub node: String,
    #[prost(uint64, tag = "4")]
    pub epoch: u64,
    #[prost(uint64, tag = "5")]
    pub first_epoch: u64,
    #[prost(enumeration = "UseProfile", tag = "6")]
    pub effective_profile: i32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct CreateVolumeRequest {
    #[prost(string, tag = "1")]
    pub id: String,
    #[prost(uint64, tag = "2")]
    pub size_bytes: u64,
    #[prost(uint64, tag = "3")]
    pub chunk_bytes: u64,
    #[prost(uint32, tag = "4")]
    pub replicas: u32,
    #[prost(uint32, tag = "5")]
    pub min_isr: u32,
    #[prost(string, tag = "6")]
    pub prefer_node: String,
    #[prost(string, tag = "7")]
    pub failure_domain: String,
    #[prost(string, tag = "8")]
    pub failure_domain_policy: String,
    #[prost(enumeration = "UseProfile", tag = "9")]
    pub use_profile: i32,
    #[prost(message, optional, tag = "40")]
    pub qos: Option<QosPolicy>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct AttachRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(bool, tag = "3")]
    pub unless_target: bool,
    #[prost(bool, tag = "4")]
    pub only_if_target: bool,
    #[prost(enumeration = "UseProfile", tag = "5")]
    pub use_profile: i32,
    #[prost(bytes = "vec", tag = "6")]
    pub target_nonce: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct AttachResponse {
    #[prost(message, optional, tag = "1")]
    pub volume: Option<Volume>,
    #[prost(bytes = "vec", tag = "2")]
    pub token: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub target_handoff: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct PrepareVolumeUseRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(uint64, tag = "3")]
    pub first_epoch: u64,
    #[prost(enumeration = "UseProfile", tag = "4")]
    pub profile: i32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct VolumeResponse {
    #[prost(message, optional, tag = "1")]
    pub volume: Option<Volume>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitializationRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub first_epoch: u64,
    #[prost(string, tag = "3")]
    pub operation: String,
    #[prost(string, tag = "4")]
    pub node: String,
    #[prost(uint64, tag = "5")]
    pub expected_epoch: u64,
    #[prost(bytes = "vec", tag = "6")]
    pub target_nonce: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitializationResponse {
    #[prost(message, optional, tag = "1")]
    pub volume: Option<Volume>,
    #[prost(string, tag = "2")]
    pub operation: String,
    #[prost(uint64, tag = "3")]
    pub epoch: u64,
    #[prost(message, optional, tag = "4")]
    pub credentials: Option<InitializationCredentials>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitializationCredentials {
    #[prost(bytes = "vec", tag = "1")]
    pub replica_token: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub initializer_ticket: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub target_handoff: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct GetVolumeRequest {
    #[prost(string, tag = "1")]
    pub id: String,
    /// The caller is a data plane that enforces `Volume.qos`.
    #[prost(bool, tag = "40")]
    pub enforces_qos: bool,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct GetVolumeResponse {
    #[prost(message, optional, tag = "1")]
    pub volume: Option<Volume>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct IsrChange {
    #[prost(uint32, tag = "1")]
    pub chunk: u32,
    #[prost(uint64, tag = "2")]
    pub expected_ver: u64,
    #[prost(string, repeated, tag = "3")]
    pub new_isr: Vec<String>,
    #[prost(bool, tag = "4")]
    pub change_replicas: bool,
    #[prost(string, repeated, tag = "5")]
    pub new_replicas: Vec<String>,
    #[prost(message, repeated, tag = "20")]
    pub new_isr_refs: Vec<ReplicaRef>,
    #[prost(message, repeated, tag = "21")]
    pub new_replica_refs: Vec<ReplicaRef>,
    #[prost(bytes = "vec", tag = "22")]
    pub expected_move_operation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ChangeIsrRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub epoch: u64,
    #[prost(message, repeated, tag = "3")]
    pub changes: Vec<IsrChange>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ChangeIsrResponse {
    #[prost(bool, tag = "1")]
    pub applied: bool,
    #[prost(uint64, tag = "2")]
    pub epoch: u64,
    #[prost(message, repeated, tag = "3")]
    pub chunks: Vec<ChunkMeta>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListNodesRequest {}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListNodesResponse {
    #[prost(message, repeated, tag = "1")]
    pub nodes: Vec<Node>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReplaceReplicaStoreRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub first_epoch: u64,
    #[prost(uint64, tag = "3")]
    pub epoch: u64,
    #[prost(uint32, tag = "4")]
    pub chunk: u32,
    #[prost(uint64, tag = "5")]
    pub expected_ver: u64,
    #[prost(message, optional, tag = "6")]
    pub old_ref: Option<ReplicaRef>,
    #[prost(message, optional, tag = "7")]
    pub new_ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "8")]
    pub expected_store_generation: u64,
    #[prost(bytes = "vec", tag = "9")]
    pub operation: Vec<u8>,
    #[prost(bytes = "vec", tag = "10")]
    pub legacy_incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReplaceReplicaStoreResponse {
    #[prost(bool, tag = "1")]
    pub applied: bool,
    #[prost(message, optional, tag = "2")]
    pub chunk: Option<ChunkMeta>,
    #[prost(string, tag = "3")]
    pub reason: String,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct IndexedChunk {
    #[prost(uint32, tag = "1")]
    pub index: u32,
    #[prost(message, optional, tag = "2")]
    pub chunk: Option<ChunkMeta>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReadIdentityVolumePageRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub first_epoch: u64,
    #[prost(uint32, tag = "3")]
    pub next_chunk: u32,
    #[prost(uint32, tag = "4")]
    pub limit: u32,
    #[prost(int64, tag = "5")]
    pub expected_header_revision: i64,
    #[prost(int64, tag = "6")]
    pub expected_replica_gate_revision: i64,
    #[prost(string, tag = "7")]
    pub accepted_encryption_profile: String,
    #[prost(string, tag = "8")]
    pub accepted_snapshot_profile: String,
    #[prost(string, tag = "9")]
    pub accepted_dr_profile: String,
    #[prost(bytes = "vec", tag = "10")]
    pub legacy_incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReadIdentityVolumePageResponse {
    #[prost(message, optional, tag = "1")]
    pub header: Option<Volume>,
    #[prost(message, repeated, tag = "2")]
    pub chunks: Vec<IndexedChunk>,
    #[prost(int64, tag = "3")]
    pub header_revision: i64,
    #[prost(int64, tag = "4")]
    pub replica_gate_revision: i64,
    #[prost(uint32, tag = "5")]
    pub next_chunk: u32,
    #[prost(bool, tag = "6")]
    pub complete: bool,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct AttachIdentityVolumeRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(bool, tag = "3")]
    pub unless_target: bool,
    #[prost(bool, tag = "4")]
    pub only_if_target: bool,
    #[prost(enumeration = "UseProfile", tag = "5")]
    pub use_profile: i32,
    #[prost(uint64, tag = "6")]
    pub expected_first_epoch: u64,
    #[prost(string, tag = "7")]
    pub accepted_identity_profile: String,
    #[prost(string, tag = "8")]
    pub accepted_encryption_profile: String,
    #[prost(string, tag = "9")]
    pub accepted_snapshot_profile: String,
    #[prost(string, tag = "10")]
    pub accepted_dr_profile: String,
    #[prost(bytes = "vec", tag = "11")]
    pub legacy_incarnation: Vec<u8>,
    #[prost(bytes = "vec", tag = "12")]
    pub target_nonce: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct AttachIdentityVolumeResponse {
    #[prost(message, optional, tag = "1")]
    pub header: Option<Volume>,
    #[prost(bytes = "vec", tag = "2")]
    pub token: Vec<u8>,
    #[prost(int64, tag = "3")]
    pub header_revision: i64,
    #[prost(int64, tag = "4")]
    pub replica_gate_revision: i64,
    #[prost(bytes = "vec", tag = "5")]
    pub target_handoff: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitialCompletion {
    #[prost(uint32, tag = "1")]
    pub chunk: u32,
    #[prost(uint64, tag = "2")]
    pub expected_version: u64,
    #[prost(bytes = "vec", tag = "3")]
    pub durable_evidence: Vec<u8>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, prost::Enumeration)]
#[repr(i32)]
pub enum InitialResultCode {
    Unspecified = 0,
    Applied = 1,
    AlreadyEarned = 2,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct InitialResult {
    #[prost(uint32, tag = "1")]
    pub chunk: u32,
    #[prost(enumeration = "InitialResultCode", tag = "2")]
    pub result: i32,
    #[prost(uint64, tag = "3")]
    pub version: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct CompleteInitialReplicasRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub first_epoch: u64,
    #[prost(uint64, tag = "3")]
    pub epoch: u64,
    #[prost(message, optional, tag = "4")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "5")]
    pub store_generation: u64,
    #[prost(bytes = "vec", tag = "6")]
    pub grant: Vec<u8>,
    #[prost(bytes = "vec", tag = "7")]
    pub initial_operation: Vec<u8>,
    #[prost(message, repeated, tag = "8")]
    pub rows: Vec<InitialCompletion>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct CompleteInitialReplicasResponse {
    #[prost(message, repeated, tag = "1")]
    pub results: Vec<InitialResult>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, prost::Enumeration)]
#[repr(i32)]
pub enum Role {
    Unspecified = 0,
    Initial = 1,
    Member = 2,
    MoveDest = 3,
    ReplacementDest = 4,
    Rejoin = 5,
    /// The chunk's record does not name the caller's store.
    NotHeld = 6,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct SessionAssignment {
    #[prost(uint32, tag = "1")]
    pub chunk: u32,
    #[prost(enumeration = "Role", tag = "2")]
    pub role: i32,
    #[prost(message, optional, tag = "3")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(bytes = "vec", tag = "4")]
    pub operation: Vec<u8>,
    #[prost(uint64, tag = "5")]
    pub chunk_version: u64,
    #[prost(uint64, tag = "6")]
    pub snapshot_generation: u64,
    #[prost(bytes = "vec", tag = "7")]
    pub root_set_digest: Vec<u8>,
    #[prost(uint32, tag = "8")]
    pub pending_initial_count: u32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReplicaGrantProof {
    #[prost(bytes = "vec", tag = "1")]
    pub grant: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub request_digest: Vec<u8>,
    #[prost(uint64, tag = "3")]
    pub floor_epoch: u64,
    #[prost(uint64, tag = "4")]
    pub store_generation: u64,
    #[prost(uint64, tag = "5")]
    pub snapshot_revision: u64,
    #[prost(uint64, tag = "6")]
    pub replica_gate: u64,
    #[prost(uint32, tag = "7")]
    pub profile: u32,
    #[prost(bytes = "vec", tag = "8")]
    pub legacy_incarnation: Vec<u8>,
    /// The volume's committed size; 0 from a service that does not state it.
    #[prost(uint64, tag = "9")]
    pub size_bytes: u64,
    /// The volume's chunk size; 0 likewise.
    #[prost(uint64, tag = "10")]
    pub chunk_bytes: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct OpenReplicaGrantRequest {
    #[prost(string, tag = "1")]
    pub node: String,
    #[prost(string, tag = "2")]
    pub store_uuid: String,
    #[prost(uint64, tag = "3")]
    pub store_generation: u64,
    #[prost(string, tag = "4")]
    pub volume: String,
    #[prost(uint64, tag = "5")]
    pub first_epoch: u64,
    #[prost(uint64, tag = "6")]
    pub epoch: u64,
    #[prost(uint64, tag = "7")]
    pub session: u64,
    #[prost(bytes = "vec", tag = "8")]
    pub token: Vec<u8>,
    #[prost(uint32, repeated, tag = "9")]
    pub chunks: Vec<u32>,
    #[prost(uint32, tag = "10")]
    pub profile: u32,
    #[prost(bytes = "vec", tag = "11")]
    pub legacy_incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct OpenReplicaGrantResponse {
    #[prost(bytes = "vec", tag = "1")]
    pub grant: Vec<u8>,
    #[prost(uint32, tag = "2")]
    pub cursor: u32,
    #[prost(bytes = "vec", tag = "3")]
    pub request_digest: Vec<u8>,
    #[prost(uint32, tag = "4")]
    pub expires_in_ms: u32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReadReplicaGrantPageRequest {
    #[prost(bytes = "vec", tag = "1")]
    pub grant: Vec<u8>,
    #[prost(uint32, tag = "2")]
    pub cursor: u32,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ReadReplicaGrantPageResponse {
    #[prost(message, repeated, tag = "1")]
    pub assignments: Vec<SessionAssignment>,
    #[prost(uint32, tag = "2")]
    pub next_cursor: u32,
    #[prost(bool, tag = "3")]
    pub complete: bool,
    #[prost(bytes = "vec", tag = "4")]
    pub request_digest: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct FinishReplicaGrantRequest {
    #[prost(bytes = "vec", tag = "1")]
    pub grant: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub request_digest: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct FinishReplicaGrantResponse {
    #[prost(message, optional, tag = "1")]
    pub proof: Option<ReplicaGrantProof>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct CancelReplicaGrantRequest {
    #[prost(bytes = "vec", tag = "1")]
    pub grant: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct CancelReplicaGrantResponse {}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ObserveEnrollmentStoreRequest {
    #[prost(bytes = "vec", tag = "1")]
    pub operation: Vec<u8>,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(string, tag = "3")]
    pub store_uuid: String,
    #[prost(bytes = "vec", tag = "4")]
    pub challenge: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ObserveEnrollmentStoreResponse {
    #[prost(bytes = "vec", tag = "1")]
    pub observation_digest: Vec<u8>,
    #[prost(uint64, tag = "2")]
    pub revision: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct Tombstone {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(message, optional, tag = "20")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "21")]
    pub charged_bytes: u64,
    #[prost(uint64, tag = "22")]
    pub charged_slots: u64,
    #[prost(uint64, tag = "23")]
    pub first_epoch: u64,
    #[prost(int64, tag = "24")]
    pub root_revision: i64,
    #[prost(bytes = "vec", tag = "25")]
    pub deletion_operation: Vec<u8>,
    #[prost(bytes = "vec", tag = "26")]
    pub legacy_incarnation: Vec<u8>,
    #[prost(int64, tag = "27")]
    pub ref_revision: i64,
    #[prost(bool, tag = "28")]
    pub pending_ref: bool,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListTombstonesRequest {
    #[prost(string, tag = "1")]
    pub node: String,
    #[prost(message, optional, tag = "20")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "21")]
    pub observed_store_generation: u64,
    #[prost(uint32, tag = "22")]
    pub limit: u32,
    #[prost(bytes = "vec", tag = "23")]
    pub cursor: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListTombstonesResponse {
    #[prost(message, repeated, tag = "1")]
    pub tombstones: Vec<Tombstone>,
    #[prost(bytes = "vec", tag = "20")]
    pub next_cursor: Vec<u8>,
    #[prost(bool, tag = "21")]
    pub complete: bool,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ConfirmDeletionRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(message, optional, tag = "20")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "21")]
    pub first_epoch: u64,
    #[prost(uint64, tag = "22")]
    pub observed_store_generation: u64,
    #[prost(int64, tag = "23")]
    pub expected_root_revision: i64,
    #[prost(int64, tag = "24")]
    pub expected_ref_revision: i64,
    #[prost(bytes = "vec", tag = "25")]
    pub deletion_operation: Vec<u8>,
    #[prost(bytes = "vec", tag = "26")]
    pub legacy_incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ConfirmDeletionResponse {}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ChunkRelease {
    #[prost(uint32, tag = "1")]
    pub chunk: u32,
    #[prost(int64, tag = "2")]
    pub revision: i64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct VolumeReleases {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(message, repeated, tag = "2")]
    pub chunks: Vec<ChunkRelease>,
    #[prost(uint64, tag = "3")]
    pub first_epoch: u64,
    #[prost(bytes = "vec", tag = "8")]
    pub legacy_incarnation: Vec<u8>,
    #[prost(uint64, tag = "9")]
    pub epoch: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListReleasesRequest {
    #[prost(message, optional, tag = "20")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "21")]
    pub observed_store_generation: u64,
    #[prost(string, tag = "22")]
    pub cursor: String,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListReleasesResponse {
    #[prost(message, repeated, tag = "1")]
    pub volumes: Vec<VolumeReleases>,
    #[prost(string, tag = "2")]
    pub next_cursor: String,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ConfirmReleaseRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(message, repeated, tag = "3")]
    pub chunks: Vec<ChunkRelease>,
    #[prost(message, optional, tag = "20")]
    pub r#ref: Option<ReplicaRef>,
    #[prost(uint64, tag = "21")]
    pub first_epoch: u64,
    #[prost(uint64, tag = "22")]
    pub observed_store_generation: u64,
    #[prost(bytes = "vec", tag = "25")]
    pub legacy_incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ConfirmReleaseResponse {}

#[derive(Clone, PartialEq, prost::Message)]
pub struct StartMaintenanceRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(bytes = "vec", tag = "3")]
    pub target_nonce: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct StartMaintenanceResponse {
    /// Without its chunks if `paged_legacy`.
    #[prost(message, optional, tag = "1")]
    pub volume: Option<Volume>,
    #[prost(bytes = "vec", tag = "2")]
    pub token: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub target_handoff: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct EndMaintenanceRequest {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(string, tag = "2")]
    pub node: String,
    #[prost(uint64, tag = "3")]
    pub epoch: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct EndMaintenanceResponse {
    #[prost(bool, tag = "1")]
    pub applied: bool,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListMaintenanceRequest {
    #[prost(string, tag = "1")]
    pub node: String,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct MaintenanceEntry {
    #[prost(string, tag = "1")]
    pub volume: String,
    #[prost(uint64, tag = "2")]
    pub epoch: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
pub struct ListMaintenanceResponse {
    #[prost(message, repeated, tag = "1")]
    pub entries: Vec<MaintenanceEntry>,
}
