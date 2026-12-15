# 0021. CSI mount ownership is durable and corroborated by the kernel

- **Status:** Superseded by [0022](0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md)
- **Date:** 2026-11-13
- **Issue:** [#79](https://github.com/jsfakian/Flaminio/issues/79)

## Context

The CSI node plugin treated the existence of a mount as success and cleaned up without knowing
whose mount it was: a retry could accept another volume's stage or a mount with the wrong
read-only state, and cleanup could unmount or detach what another volume uses. The node is
privileged and acts on caller-supplied paths. Process-local knowledge does not survive a
plugin restart, and pathname checks do not protect an operation from symlink or replacement
races. [ARCHITECTURE §15.1](../ARCHITECTURE.md) requires CSI path isolation; accepted
[ADR 0003](0003-kernel-baseline.md) permits Linux 6.6 facilities.

See the approved [intent](../issues/79/intent.md), [specification](../issues/79/spec.md),
[design](../issues/79/design.md), [initialization contract](../issues/79/initialization-contract.md),
[kubelet cleanup contract](../issues/79/kubelet-cleanup-contract.md) and the settled
[decisions](../issues/79/decisions.md). This record is the plan's
[ADR proposal](../issues/79/adr-proposal.md), accepted with the plan on 2026-11-13.

## Decision

- Persist per-path stage and publication ownership, the normalized capability, the operation
  phase and the kernel and device evidence in a root-only, host-persistent, versioned state
  directory. One process lock; every write uses file and directory fsync and an atomic rename
  before the effect that depends on it.
- Require both durable ownership and corroborating live evidence before a retry succeeds or a
  cleanup destroys anything. Mount source strings, device numbers, mount existence and a record
  alone are insufficient. #15's authoritative device lifetime (FirstEpoch, boot, daemon instance,
  attachment generation, rdev, diskseq) and its atomic conditional detach are required; there is
  no fallback to the name-only lifecycle.
- Resolve the permitted kubelet paths beneath pinned root descriptors without symlink
  traversal, and pin the device, source and parents through every effect. Filesystem
  publications set their attributes on a detached tree before it is exposed. Normal unmount on
  Linux 6.6 is path-based: close every mounted-root descriptor, then `umount2` the trusted
  pinned parent plus basename with `UMOUNT_NOFOLLOW`, under the pinned kubelet serialization,
  path and enforced deployment contract of the [cleanup appendix](../issues/79/kubelet-cleanup-contract.md):
  upstream kubelet v1.35.0 as the only external writer, a fail-closed admission policy, and no
  other mount writer. Busy or unknown cases refuse; no invented descriptor unmount, lazy detach
  or teardown of foreign mounts.
- Keep a permanent, cross-node initialization and use authority in the metadata service,
  initialized only for a new explicit filesystem volume; missing, local, legacy or raw history
  never grants a first format. The [initialization contract](../issues/79/initialization-contract.md)
  admits a private operation-bound initialization attachment, then a one-time Start CAS; no
  ordinary Attach or token issuer bypasses it. #83's signed handoff binds a start to the current
  daemon process, so a changed process cannot recover reserved credentials or reuse that epoch.
  A plugin restart under the same daemon recovers its existing operation; a daemon restart during
  initialization needs manual recovery. Local profile history only corroborates. Persist an
  unbound operation intent before attachment, bind its lifetime afterwards, and recover lost
  replies by operation, never by name. Persist the format start before mkfs; an uncertain
  completion needs quiesced maintenance, never an automatic reformat. Keep the original
  created-leaf witness to unlink a leaf; after an interruption, preserve even a replacement leaf
  with the same inode.
- Refuse ambiguous legacy mounts, state loss and identity changes. Start the new state through
  a coordinated, quiesced upgrade that preserves volume data; unknown legacy history or state
  loss cannot reset initialization eligibility. #74 must keep these checks if a helper later
  owns the privileged operations, and #70 for XFS and expansion.
- A VFS readonly mount is not raw-block write prevention. The raw-block readonly mechanism is
  not chosen: a later plan of #79 chooses it, and it stays a release gate for #79. Until then a
  readonly raw-block publication fails closed (`FailedPrecondition`) before exposure, never with
  a global `BLKROSET` on the shared device. This decision does not accept that incomplete
  capability as fulfilling #79's done criteria.

## Options

- **Kernel inspection only:** handles live flags but cannot recover the intended volume and path
  relationship, creation ownership or interrupted cleanup reliably.
- **In-memory map only:** a small change, but it loses the trust boundary at every plugin
  restart.
- **Persistent intent plus live evidence (chosen):** adds a local state format and recovery
  logic; neither source alone authorizes cleanup safely.

## Consequences

- State durability adds host writes and an [upgrade procedure](../upgrade/79-csi-mount-ownership.md):
  drain, then upgrade the metadata service and nodes before the driver; pre-#79 mounts are never
  adopted. State loss can block operations until quiesced reconciliation; unprovable leaves may
  remain.
- Only the kubelet profile `kubernetes-v1.35.0` (upstream kubelet exactly v1.35.0) is
  supported. Other versions and vendor builds (k3s included) are refused until a new
  pinned-source qualification; a kubelet upgrade drains the node's volumes first. The admission
  policy excludes other mount writers and workloads that need hostPaths overlapping the kubelet
  root or the host trees that reach it.
- Native mount calls need supported Linux wrappers and disposable kernel conformance tests in the
  shipped image. Root on the host remains trusted (#74); a tenant path cannot select another
  volume.
- Metadata gains bounded use and initialization state, its RPCs, per-method authorization and
  private initialization admission, integrated with #76's canonical create and #80's geometry
  identity. No replica frame, store format or steady-state I/O RPC or lock changes. At most one
  initialization start per incarnation is a new control-plane safety invariant, checked by the
  model with caught mutants. Local state stores operation, epoch and nonce, not an authority
  revision; the server keeps its revision CAS.
- Uncertain-format markers need explicit maintenance. Readonly raw-block publication stays
  unavailable until its mechanism is chosen.

## Confirmation

The [design](../issues/79/design.md) maps S1–S8 to request, ownership, mount and restart tests.
Both audit reproductions must fail under the old existence-only behavior. A new volume's first
format must succeed, while a raw stage on node A followed by a filesystem stage on node B with
erased local state performs no probe or format. Crash points, path replacement, mixed owners,
recycled device identities, exact conditional detach, a pre-signature mkfs crash, inode ABA,
real readonly and native-unmount writes, and the admission policy on a real API server must be
checked before release: `make csi-mount-test` runs the root-gated primitives with the shipped
image's tools on disposable loops. Results and review checkpoints are in the
[implementation report](../issues/79/report.md).
