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
