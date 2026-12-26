# Architecture Decision Records

Each significant design decision is recorded here as a short ADR: the context, the decision and
its consequences. An ADR's status is one of **Proposed**, **Accepted**, **Superseded by NNNN** or
**Rejected**. Accepted ADRs are not edited. To change one, write a new ADR that supersedes it.

| ADR | Title | Status |
|---|---|---|
| [0001](0001-languages.md) | Go for the control plane, Rust for the data plane | Accepted |
| [0002](0002-metadata-backend-etcd.md) | Metadata service backed by a dedicated etcd cluster | Accepted |
| [0003](0003-kernel-baseline.md) | Linux 6.6 minimum kernel | Accepted |
| [0004](0004-target-environments.md) | Bare metal first, then edge, then cloud | Accepted |
| [0005](0005-replica-confirmed-leases.md) | Replica-confirmed I/O leases | Accepted |
| [0006](0006-edge-two-node-degraded-writes.md) | 2-node edge sites keep writing on a single copy | Accepted |
| [0015](0015-node-wide-shutdown-requires-held-fence.md) | Node-wide shutdown recovery requires a held shutdown fence | Accepted |
| [0016](0016-create-retains-immutable-admitted-plan.md) | Creation retains an immutable admitted plan and cooperative progress | Accepted |
| [0017](0017-bound-uncertainty-with-per-chunk-covers.md) | Bound uncertainty with per-chunk maximum-Version covers | Accepted |
| [0018](0018-admit-only-representable-volume-geometries.md) | Admit only complete and representable volume geometries | Accepted |
| [0019](0019-fence-placement-admission-and-drain-completion.md) | Fence placement admission and validate drain generations | Accepted |
| [0020](0020-admit-qualified-physical-clocks-and-quarantine-faults.md) | Admit qualified physical lease clocks and quarantine discontinuities | Accepted |
| [0021](0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md) | CSI mount ownership is durable and corroborated by the kernel | Superseded by 0022 |
| [0022](0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md) | Read-only raw-block publications use a second read-only ublk device | Accepted |
| [0023](0023-placement-charges-a-per-node-capacity-ledger.md) | Placement charges a per-node capacity ledger in its own transaction | Accepted |
| [0024](0024-node-failure-requests-ordinary-moves-by-an-outage-aware-wait.md) | Node failure requests ordinary moves, after a wait that outages do not count in | Accepted |
| [0025](0025-volumes-grow-offline-in-committed-steps.md) | Volumes grow offline, in committed steps that the next attach serves | Accepted |
| [0026](0026-per-volume-limits-act-before-the-replication-state-machine.md) | Per-volume limits act before the replication state machine | Accepted |

The 2026-11-12 review found that ADR 0005's immediate-read rule predates the stricter,
implemented takeover protocol. Proposed ADR 0007 records the correction; do not use the old
wording to relax the current protocol. Accepted ADR files remain unchanged pending acceptance
of a superseding decision.

| Proposed ADR | Title | Status |
|---|---|---|
| [0007](0007-takeover-readiness-and-clock-contract.md) | Takeover readiness and clock contract (supersedes 0005 upon acceptance) | Proposed |
| [0008](0008-metadata-recovery-authority.md) | Metadata recovery authority barrier | Proposed |
| [0009](0009-encrypted-data-and-key-retention.md) | Encrypted integrity and retained-key lifetimes | Proposed |
| [0010](0010-block-device-durability-contract.md) | Block-device durability contract | Proposed |
| [0011](0011-snapshot-and-backup-commit-boundaries.md) | Snapshot and backup commit boundaries | Proposed |
| [0012](0012-privileged-data-plane-pod.md) | A privileged data-plane pod, until privilege separation | Proposed |
| [0013](0013-certificates-rotate-by-file-replacement.md) | A certificate is rotated by replacing its files; every process watches its own | Accepted |
| [0014](0014-maintenance-attach-only-while-not-held.md) | A target that no client asked for is admitted only while no client holds the volume | Accepted |
