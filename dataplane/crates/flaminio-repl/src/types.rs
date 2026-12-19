//! Identifiers, versions and timing parameters shared by the state machines.

/// A node: a machine that may run a target, hold chunk replicas, or both.
pub type NodeId = u32;
/// A volume.
pub type VolumeId = u32;
/// Index of a chunk within its volume.
pub type ChunkIdx = u32;
/// Index of a block within its chunk.
pub type Block = u32;
/// Volume epoch, issued by the metadata service on every attach.
pub type Epoch = u64;
/// Block contents. Blocks that were never written read as 0.
pub type Value = u64;
/// Local monotonic time in microseconds. Each node has its own clock; no two agree.
pub type Time = u64;
/// Opened-store UUID. Zero is never a valid store identity.
pub type StoreId = [u8; 16];
/// Service-owned store lifetime generation. Zero means no verified store.
pub type StoreGeneration = u64;
/// Move, replacement or initial-placement operation. Zero is empty.
pub type OperationId = [u8; 16];
/// Proven FE0 legacy incarnation. Zero is empty.
pub type LegacyIncarnation = [u8; 16];

/// Exact replica identity: node and opened store UUID. Generation is session authority,
/// not earned membership.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct ReplicaRef {
    pub node: NodeId,
    pub store: StoreId,
}

impl ReplicaRef {
    pub fn new(node: NodeId, store: StoreId) -> Self {
        Self { node, store }
    }

    pub fn valid(self) -> bool {
        self.store != [0; 16]
    }
}

/// Nonreused bootstrap attempt. Overflow closes admission.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct BootstrapId {
    pub process_generation: u64,
    pub connection_id: u64,
    pub attempt: u64,
}

impl BootstrapId {
    pub fn checked_next(self) -> Option<Self> {
        Some(Self {
            process_generation: self.process_generation,
            connection_id: self.connection_id,
            attempt: self.attempt.checked_add(1)?,
        })
    }
}

/// Exact receiver identity captured by one Hello session.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct SessionRef {
    pub store: StoreId,
    pub store_generation: StoreGeneration,
    pub first_epoch: Epoch,
    pub legacy_incarnation: LegacyIncarnation,
    pub epoch: Epoch,
    pub session: u64,
    pub bootstrap: BootstrapId,
}

/// Immutable per-chunk grant role. Values match the metadata wire enum.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u8)]
pub enum Role {
    Unspecified = 0,
    Initial = 1,
    Member = 2,
    MoveDest = 3,
    ReplacementDest = 4,
    Rejoin = 5,
}

impl Role {
    pub fn from_wire(value: u8) -> Option<Self> {
        Some(match value {
            0 => Self::Unspecified,
            1 => Self::Initial,
            2 => Self::Member,
            3 => Self::MoveDest,
            4 => Self::ReplacementDest,
            5 => Self::Rejoin,
            _ => return None,
        })
    }

    pub fn destination(self) -> bool {
        matches!(self, Self::MoveDest | Self::ReplacementDest)
    }

    pub fn earned(self) -> bool {
        matches!(self, Self::Member | Self::Rejoin)
    }

    pub fn creates_empty(self) -> bool {
        matches!(self, Self::Initial | Self::MoveDest | Self::ReplacementDest)
    }
}

/// Identity Hello profile. Snapshot and root profiles stay named and refuse until those
/// features exist.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u32)]
pub enum Profile {
    Ordinary = 0,
    Snapshot = 1,
    Roots = 2,
    LegacyOrdinary = 3,
    LegacySnapshot = 4,
}

impl Profile {
    pub fn from_wire(value: u32) -> Option<Self> {
        Some(match value {
            0 => Self::Ordinary,
            1 => Self::Snapshot,
            2 => Self::Roots,
            3 => Self::LegacyOrdinary,
            4 => Self::LegacySnapshot,
            _ => return None,
        })
    }

    /// Ordinary identity-only operation. Snapshot, root and legacy-snapshot refuse.
    pub fn supported(self) -> bool {
        matches!(self, Self::Ordinary | Self::LegacyOrdinary)
    }

    pub fn legacy(self) -> bool {
        matches!(self, Self::LegacyOrdinary | Self::LegacySnapshot)
    }
}

/// Join evidence bound to the replacement operation and the frontier used by ChangeIsr.
/// Snapshot catalog and root-set fields stay representable; unsupported profiles refuse
/// before allocation rather than filling them.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CompletionFrontier {
    pub first_epoch: Epoch,
    pub epoch: Epoch,
    pub new_ref: ReplicaRef,
    pub operation: OperationId,
    pub chunk_version: u64,
    pub snapshot_generation: u64,
    pub catalog_revision: u64,
    pub root_set_digest: [u8; 32],
    pub current_generation: u64,
}

impl CompletionFrontier {
    pub fn ordinary(
        first_epoch: Epoch,
        epoch: Epoch,
        new_ref: ReplicaRef,
        operation: OperationId,
        chunk_version: u64,
    ) -> Self {
        Self {
            first_epoch,
            epoch,
            new_ref,
            operation,
            chunk_version,
            snapshot_generation: 0,
            catalog_revision: 0,
            root_set_digest: [0; 32],
            current_generation: 0,
        }
    }
}

/// Version of a write: the target's epoch and its sequence number within that epoch.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Version {
    pub epoch: Epoch,
    pub seq: u64,
}

/// Timing parameters of a target. All durations are measured on the target's own clock.
#[derive(Debug, Clone, Copy)]
pub struct Timing {
    /// Lease length `L`: a confirmation for a request sent at `t` is valid until `t + L`.
    pub lease: Time,
    /// Bound on clock-rate difference `ρ`, in parts per million: any two clocks run at speeds
    /// within a factor `1 + ρ` of each other.
    pub drift_ppm: u64,
    /// Interval between heartbeats to each replica node.
    pub heartbeat: Time,
    /// A request without a reply after this long fails its session.
    pub request_timeout: Time,
    /// Wait before reopening a failed session.
    pub reconnect: Time,
    /// A metadata request without a reply after this long is sent again.
    pub meta_timeout: Time,
    /// How often the target reads its volume from the metadata service, to learn of
    /// requested replica moves.
    pub refresh: Time,
}

impl Timing {
    /// Two qualified absolute read errors and microsecond conversion quantization.
    pub const ELAPSED_ERROR_US: Time = 3;

    /// How long a new target waits after fencing one ISR member before it may act without
    /// the others: `ceil((L + E) × (1 + ρ)) + E`, with E = 3 us. By then any older
    /// target's lease has expired, even under opposing elapsed-observation errors.
    pub fn takeover_wait(&self) -> Result<Time, crate::clock::ClockFault> {
        self.takeover_wait_with_error(Self::ELAPSED_ERROR_US)
    }

    /// Model mutation seam: retain the real arithmetic while deliberately omitting E.
    pub(crate) fn takeover_wait_without_error(&self) -> Result<Time, crate::clock::ClockFault> {
        self.takeover_wait_with_error(0)
    }

    fn takeover_wait_with_error(&self, error_us: Time) -> Result<Time, crate::clock::ClockFault> {
        let lease = u128::from(self.lease).checked_add(u128::from(error_us));
        let rate = u128::from(self.drift_ppm).checked_add(1_000_000);
        let wait = lease
            .zip(rate)
            .and_then(|(lease, rate)| lease.checked_mul(rate))
            .and_then(|product| product.checked_add(999_999))
            .map(|product| product / 1_000_000)
            .and_then(|wait| wait.checked_add(u128::from(error_us)))
            .ok_or(crate::clock::ClockFault::Overflow)?;
        Time::try_from(wait).map_err(|_| crate::clock::ClockFault::Overflow)
    }
}

impl Default for Timing {
    fn default() -> Self {
        Self {
            lease: 5_000_000,
            drift_ppm: 100_000,
            heartbeat: 1_000_000,
            request_timeout: 3_000_000,
            reconnect: 500_000,
            meta_timeout: 2_000_000,
            refresh: 2_000_000,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn takeover_wait_rounds_up() {
        let t = Timing {
            lease: 1_000_001,
            drift_ppm: 1,
            ..Timing::default()
        };
        assert_eq!(t.takeover_wait(), Ok(1_000_009));
        assert_eq!(Timing::default().takeover_wait(), Ok(5_500_007));
    }
    #[test]
    fn takeover_wait_checks_intermediate_and_result_overflow_at_the_valid_boundary() {
        for (lease, drift_ppm) in [
            (u64::MAX, 0),
            (u64::MAX, u64::MAX),
            (u64::MAX - 1, u64::MAX - 999_999),
        ] {
            let t = Timing {
                lease,
                drift_ppm,
                ..Timing::default()
            };
            assert_eq!(t.takeover_wait(), Err(crate::clock::ClockFault::Overflow));
        }
        let largest = Timing {
            lease: u64::MAX - 2 * Timing::ELAPSED_ERROR_US,
            drift_ppm: 0,
            ..Timing::default()
        };
        assert_eq!(largest.takeover_wait(), Ok(u64::MAX));
        assert_eq!(
            Timing {
                lease: largest.lease + 1,
                ..largest
            }
            .takeover_wait(),
            Err(crate::clock::ClockFault::Overflow)
        );
    }
}
