//! Target admission shared by the runtime and executable models.

/// A new target lifetime must exceed both durable bounds for this node and volume.
/// Zero denotes an absent bound; MAX (including permanent deletion) admits nothing.
pub const fn target_epoch_allowed(epoch: u64, run_mark: u64, local_fence: u64) -> bool {
    epoch > run_mark && epoch > local_fence
}
