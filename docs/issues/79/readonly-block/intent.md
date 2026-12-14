# Issue #79: CSI mount retries accept the wrong source or incompatible read-only state — readonly raw block — intent

[Issue #79](https://github.com/jsfakian/Flaminio/issues/79), [follow-ups §16](../../../followups.md#16-raw-block-readonly).
This is the later plan of #79 that its [decisions](../decisions.md) and
[ADR 0021](../../../adr/0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md) call for: it
chooses the raw-block readonly mechanism and specifies it. It keeps #79's [spec](../spec.md) S5
promise unchanged. #79 stays open until this is implemented and verified: it is a release gate.

This intent first chose a read-only loop device per publication. On 2026-12-12 the user abandoned
that choice for a tenant-reachable node-wide denial of service (below) and chose a second
read-only ublk device served by the data plane. The [spec](spec.md), [design](design.md) and the
revised [ADR 0022](../../../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md)
are the ublk plan.

Kernel sources are Linux [v6.6](https://github.com/torvalds/linux/tree/v6.6) (the floor, ADR 0003)
unless stated; `K:` abbreviates `https://github.com/torvalds/linux/blob/v6.6/`.

## Why

- **Readonly raw block is refused today.** `control/csi/node_lifecycle.go:231-233` returns
  `FailedPrecondition` for a block request whose effective readonly is set (request, reader-only mode
  or `ro`), at NodePublish and NodeStage, before any effect (79-U6b-3); `mount_native.go:277-279` is
  the second gate (79-U5c-5). S5 and ADR 0021 call this incomplete.
- **The shared volume device cannot be made read-only.** `BLKROSET` sets the whole device's
  `bd_read_only` (K:block/ioctl.c#L381-L398): every other publication would lose writes.
- **Kubelet's device permission is not enough.** Kubelet v1.35.0 gives the container `r` only when the
  Pod's PVC source is readOnly ([kubelet_pods.go#L248-L252](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/kubelet_pods.go#L248-L252)),
  not for a readonly PV or a reader-only mode, and the plugin cannot corroborate it. Opening a
  read-only disk for writing is allowed (K:block/bdev.c#L760-L763 checks only the device cgroup), so a
  consumer may hold its device open for writing.
- **What the block layer refuses on a read-only disk.** `write(2)`, `O_DIRECT` and `io_uring` writes
  fail with `EPERM` (K:block/fops.c#L653-L654); shared writable `mmap` is refused
  (K:block/fops.c#L816-L823); discard, write-zeroes, the zero-page fallback and secure erase fail with
  `EPERM` in blk-lib (K:block/blk-lib.c#L43-L44, #L125, #L176, #L321), which `BLKDISCARD`, `BLKZEROOUT`,
  `BLKSECDISCARD` and `fallocate` reach. `submit_bio` itself only warns
  (K:block/blk-core.c#L499-L508): a path a kernel version leaves unchecked reaches the driver. A
  driver that refuses writes itself is defence in depth across versions. So the mechanism must expose
  a per-publication device that is a read-only disk AND whose driver refuses writes again.

## The choice: a second read-only ublk device per publication

The data-plane daemon serves an extra ublk device over the same attached volume, for one readonly
publication, reading the same live store as the writable device. It is configured with
`UBLK_ATTR_READ_ONLY`, which the driver applies with `set_disk_ro(ub_disk, true)`
(K:drivers/block/ublk_drv.c#L516-L517): the disk is read-only, so the block layer refuses every
write-class request above, and a root `BLKROSET 0` cannot clear `GD_READ_ONLY`
(K:include/linux/blkdev.h, `bdev_read_only`/`get_disk_ro`). The daemon's target handler refuses every
write-class op again (`EPERM`), whatever a kernel version leaves unchecked. `UBLK_ATTR_READ_ONLY` is a
bindgen constant from the pinned crates.io dependency `libublk-rs-sys` 0.1.2 (`dataplane/Cargo.lock`
checksum `3fd981fd…`; its `ublk_cmd.h` through the `allowlist_var("…|UBLK_.*|…")` of its `build.rs`),
re-exported by `dataplane/vendor/libublk/src/sys.rs` (`pub use libublk_rs_sys::*`) and reached as
`libublk::sys::UBLK_ATTR_READ_ONLY`; its sibling `UBLK_ATTR_VOLATILE_CACHE` is already used at
`dataplane/vendor/libublk/src/io.rs:1078`, so no new dependency is needed. Read-only is enforced at
the kernel, not merely in the daemon.

Crucially, a ublk block device exposes **no consumer-reachable ioctl that redirects or clears it**:
the device cgroup grants the tenant only `/dev/ublkbM`, whose block ioctls cannot free, redirect or
reconfigure it (ublk's control is the root-only `/dev/ublk-control` and the char device). So the
loop's whole class of consumer powers, residue and stacked scans disappears.

### Why not a loop device (the earlier choice, abandoned)

- **(a) A read-only loop device per publication.** Its driver fails every write-class request with
  `EIO` when `LO_FLAGS_READ_ONLY` is set (K:drivers/block/loop.c#L1898-L1901), the flag is fixed at
  configuration, and it needs no data-plane change. But the device cgroup grants the tenant its own
  loop device, whose consumer ioctls give the tenant a node-wide denial of service the plugin cannot
  prevent, and let it leave residue (a device bound to none of the volume, one per publication,
  unbounded). **Abandoned** for the denial of service; the ublk device has neither problem.
- **(b) A read-only device-mapper linear target** (`dmsetup --readonly`): the disk is read-only
  (K:drivers/md/dm-ioctl.c#L1200-L1202), but dm has no write refusal of its own. It claims the volume
  device exclusively (K:drivers/md/dm.c#L736), which makes #79's `allClear` refuse
  (`node_lifecycle.go:1039-1052`) and fails other publications' `O_EXCL` opens. Its control needs
  hand-written `CAP_SYS_ADMIN` table ioctls, or `dmsetup` (not in the image). **Rejected.**
- **(d) The explicit restriction:** acceptable only if no mechanism works. The ublk device works.
  **Rejected:** it would narrow S5.

### What a consumer or kubelet can do to the ublk device

- **Block-layer ioctls only.** `BLKROSET 0` cannot clear `GD_READ_ONLY`; no ioctl frees, redirects or
  reconfigures the device. Nothing like the loop driver's consumer ioctls exists.
- **Holding it open.** A consumer, or kubelet's lock loop, can hold the read-only device open. Kubelet
  v1.35.0 keeps a loop over each block publication from `MapBlockVolume` to `UnmapBlockVolume`
  ([util.go#L448-L452](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/volume/util/util.go#L448-L452),
  #L471-L472), now over the read-only ublk device; its writes fail at the read-only disk. While a consumer holds the device open, the
  daemon defers its kernel delete to the last close. Number-reuse safety does not depend on this lock
  loop under ublk: a ublk device has no consumer-reachable free/clear, and the daemon frees the number
  only at the plugin's unpublish, when the publication is unbound and the container is gone. The lock
  loop remains kubelet's existing behaviour, defence in depth (decisions.md, 79-RB-1).

Every separate device has its own page cache: a buffered read through the readonly device may be
stale against writes through a writable publication on the node, as a reader on another node's would
be. An `O_DIRECT` read sees every acknowledged write, because the readonly device reads the same live
store. Consumers that must see each other's writes read with `O_DIRECT`, or writers `fsync`.

## What we want

1. A readonly raw-block NodePublish and a reader-only raw-block NodeStage succeed. The device the
   publication exposes is its own read-only ublk device over the volume's live attachment, read-only
   at the kernel and refused by the daemon's handler. Other publications stay writable; the volume's
   device is never made read-only.
2. The readonly device is an owned effect under #79's rules: a durable record, forward-only phases,
   kernel corroboration before exposure and before cleanup, crash and reboot recovery, exact cleanup
   of only our own effects through the daemon's identity-matched conditional teardown, fail closed.
3. The data plane serves the device: one writable + N read-only devices per volume attachment,
   authorized over the root-only control socket, the read-only frontends torn down with the
   publication and with the attachment. No replication, membership or recovery change; the steady
   writable I/O path takes no metadata round trip and no new lock.
4. Unstage is unchanged: the read-only device is a separate ublk device, not stacked on the volume
   device, so #79 S7's device-use check needs no stacked scan.
5. Proof, as follow-ups §16 asks: the shipped-image root test writes through a readonly publication by
   every write path, which fails and leaves the data unchanged, while a writable publication of the
   same volume writes; cleanup leaves nothing.
6. ADR 0021 is superseded by ADR 0022, revised in place for this choice
   (`docs/adr/README.md`, AGENTS.md: an accepted ADR changes only by supersession).

## Out of scope

- Replication, metadata and the store format: the read-only frontend only reads an already-attached
  volume; no replica frame, store-format or steady-state writable-I/O change.
- Multi-node access modes (only single-node modes are supported, `capability.go:22-29`).
- Filesystem readonly (#79 S5, implemented).
- Tuning readonly read performance. What to measure later, not a gate: fio random reads, QD1 and QD32,
  through a readonly and a writable publication of one volume on a qualified host.
- The lab run: `make csi-test` waits on a qualified host (follow-ups §18).
