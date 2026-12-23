//! The replication transport of Flaminio's data plane.
//!
//! - [`frame`]: the wire format of the replication protocol (`flaminio_repl::msg`), with
//!   payloads as bytes. Every decoder treats its input as untrusted.
//! - [`identity`]: SPIFFE-style workload identities, read from peer certificates.
//! - [`tls`]: TLS 1.3 configurations that require and verify client certificates.
//! - [`token`]: capability tokens issued by the metadata service (Ed25519).
//! - [`handoff`]: signed local handoffs binding an exact capability to one daemon process.
//! - [`initialization`]: operation-specific private initialization tickets, separate from I/O capabilities.
//! - [`session`]: one connection carries one session: the first frame is a `Hello` whose token
//!   names the session's volume and epoch, and the node of the peer's certificate. Identity
//!   sessions require ALPN `flaminio-repl/4` and a `HelloIdentity` bound to the opened store.
//!
//! The identity and token formats are those of the Go control plane (`pkg/pki`,
//! `pkg/captoken`), and the tests check the Go vectors.

pub mod frame;
pub mod handoff;
pub mod identity;
pub mod initialization;
pub mod session;
pub mod tls;
pub mod token;

/// Bytes per block: extents count 4 KiB blocks.
pub const BLOCK: usize = 4096;
