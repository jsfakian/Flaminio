# 0022. Read-only raw-block publications use a second read-only ublk device

- **Status:** Accepted (supersedes [0021](0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md))
- **Date:** 2026-12-12
- **Issue:** [#79](https://github.com/jsfakian/Flaminio/issues/79)

> Retitled 2026-12-12 from "Read-only raw-block publications use a read-only loop device" and
> revised in place, not superseded, at the user's instruction, while it was unmerged; it still
> supersedes ADR 0021.

## Context

[ADR 0021](0021-csi-mount-ownership-is-durable-and-kernel-corroborated.md) made CSI mount ownership
durable and kernel-corroborated, but left the raw-block readonly mechanism open: a readonly raw-block
publication fails closed (`FailedPrecondition`) until a later plan of #79 chooses one, and that
choice stays a release gate for #79. A VFS readonly bind of a device node does not stop writes to the
device. `BLKROSET` on the shared ublk device would take writes from every other publication. Kubelet
v1.35.0 gives a container read-only device access only for a readOnly PVC source, and the plugin
cannot check it.

This record first chose a read-only loop device per publication. On 2026-12-12 the user abandoned
that choice: the kubelet device cgroup grants a tenant's container the loop device, whose consumer
ioctls give the tenant a node-wide denial of service the plugin cannot prevent. A ublk device has no
consumer-reachable ioctl that redirects, clears or frees it, so that class, and the residue and
stacked-scan machinery the loop needed, disappears.

The chosen mechanism is the readonly raw-block [intent](../issues/79/readonly-block/intent.md),
[specification](../issues/79/readonly-block/spec.md) and
[design](../issues/79/readonly-block/design.md). Its evidence is Linux 6.6 to 7.0 ublk, loop and
block-layer sources and kubelet v1.35.0's block mapping. Accepted
[ADR 0003](0003-kernel-baseline.md) permits Linux 6.6 facilities. An accepted ADR changes only by
supersession (`docs/adr/README.md`), so this record restates 0021 with the choice in place of its
open readonly clause.

## Decision

ADR 0021's decision holds, restated in short; 0021's text is incorporated by reference as the full
statement of these points:
- **Durable ownership.** Per-path stage and publication ownership, the normalized capability, the
  phase and the kernel and device evidence persist in a root-only, versioned state directory, each
  write fsynced before the effect that depends on it.
- **Record plus live evidence.** A retry succeeds and a cleanup destroys only with both a durable
  record and matching live evidence, including #15's full device lifetime and conditional detach.
- **Pinned paths and native mounts.** Kubelet paths resolve beneath pinned roots without symlinks;
  filesystem publications get their attributes before exposure; unmount follows the
  [cleanup contract](../issues/79/kubelet-cleanup-contract.md) of kubelet `kubernetes-v1.35.0`.
- **Initialization authority.** A permanent metadata use and initialization authority grants a first
  format only to a new explicit filesystem volume, through a one-time Start.
- **Refuse ambiguity.** Legacy mounts, state loss and identity changes are refused; upgrades are
  quiesced.

In place of 0021's readonly clause:
- **A second read-only ublk device per readonly raw-block publication.** The data-plane daemon serves
  an extra ublk device over the same attached volume, reading the same live store as the writable
  device, for that publication alone. It is configured with `UBLK_ATTR_READ_ONLY` (a bindgen constant
  from the pinned `libublk-rs-sys` 0.1.2 crate), which sets its gendisk read-only (`set_disk_ro`), so
  the block layer refuses every write-class request, and a root `BLKROSET 0` cannot clear
  `GD_READ_ONLY`; the daemon's handler refuses every write-class op again, whatever a kernel version
  leaves unchecked. The writable device is never made read-only and never claimed exclusively; other
  publications keep writing.
- **Created read-only, owned under 0021's rules.** The plugin asks the daemon, over the root-only
  control socket, to serve the device over the live writable attachment, naming that attachment's #15
  identity (which it holds from the stage) and a durable per-publication key. The request is
  authorized by identity, like the existing conditional detach, not by a fresh capability token: the
  attachment was metadata-authorized at the stage, the read-only device exposes only its data over
  the same attachment generation, and serving it advances no epoch or generation. No token is minted
  or persisted and there is no publish-time metadata round trip. The key makes the create idempotent
  per publication, so two readonly publications of one volume — which share the stage operation under
  `SINGLE_NODE_MULTI_WRITER` — get two distinct devices and a crash-recovery retry leaks none. The
  plugin opens the device `O_RDONLY`, corroborates its read-only flag, size, logical block size and
  identity before exposure and again before success, records it durably with forward-only phases, and
  binds it. It tears down only a device whose live identity matches its record, through the daemon's
  identity-matched conditional teardown. A missing facility, a stale attachment or a failed check
  fails closed before exposure. Because a ublk device has no consumer-reachable redirect, clear or
  free, there is no residue: no leftover device, metric, sweep or bound.
- **The device-lifetime contract: one writable + N read-only devices per volume attachment.** This
  amends issue #15's implemented device-lifetime contract and control grammar (the control socket
  gains an identity-matched, keyed `attach-readonly`, a `readonly-device-info`, and a conditional
  `detach-readonly`). A read-only device is torn down with its publication, and every read-only device
  of an attachment is torn down when the attachment detaches. Accepted ADR 0015 (node-wide shutdown
  fence, #82) is untouched: what authorizes shutdown recovery does not change, so it needs no
  superseding ADR.
- **Device numbers are not reused under a running consumer, without relying on a lock loop.** A ublk
  device has no consumer-reachable ioctl to free or redirect it, so a tenant cannot free its own
  device's number mid-run (the risk the loop plan's lock loop defended against). The daemon frees the
  number only at the plugin's teardown, which runs when the publication is unbound; under
  `kubernetes-v1.35.0` the container is terminated and the publication unmapped before NodeUnpublish,
  so there is no live device-cgroup grant to a reused number, and while any opener holds the device the
  daemon defers the kernel delete to the last close. Kubelet still keeps a loop over each block
  publication (now the read-only ublk device); it is defence in depth, not load-bearing, and readonly
  block needs no new profile qualification beyond #79's accepted cleanup contract.

## Options

- **A second read-only ublk device per publication (chosen):** read-only is enforced at the kernel
  and again by the daemon; the device has no consumer-reachable ioctl, so no node-wide denial of service, no
  number-reuse-via-consumer-clear and no residue; the create is identity-matched and keyed, minting no
  token and advancing no epoch. Costs: a data-plane change, a control-socket grammar addition, and the
  device's own page cache (buffered reads may lag; `O_DIRECT` reads do not). No new dependency.
- **A read-only loop device per publication (rejected, was the chosen option):** the loop driver
  refuses writes itself and needs no data-plane change, but the kubelet device cgroup grants the
  tenant its own loop device, whose consumer ioctls give the tenant the node-wide denial of service
  above, which the plugin cannot prevent, and let it leave residue.
- **A read-only device-mapper linear target:** the disk is read-only, but dm has no write refusal of
  its own; it claims the volume device exclusively, against 0021's device-use checks and other
  publications' `O_EXCL` opens; its control needs hand-written ioctls or `dmsetup`, not in the image.
- **An explicit restriction (no readonly raw block):** acceptable only if no mechanism works; one
  does, so it would narrow #79's S5.

## Consequences

- #79's S5 is complete for raw block once the shipped-image test shows that every write path through a
  readonly publication fails and leaves the data unchanged, while a writable publication of the same
  volume writes. The interim refusal (79-U6b-3, 79-U5c-5) ends.
- **Coherence.** An `O_DIRECT` read through a readonly publication returns every write acknowledged
  through another publication before it started, because the readonly device reads the same live
  store. A buffered read may return data cached in the readonly device's own page cache, as a reader
  on another node could. Consumers that must see each other's writes read with `O_DIRECT`, or writers
  `fsync` (settled 2026-12-12).
- **No residue, no stacked scan.** A ublk device cannot be redirected, cleared or freed by a consumer,
  so the loop plan's residue store, metric, sweep and 256-per-node bound are gone, and the readonly
  device is not a stacked device on the volume device, so unstage needs no stacked scan. A consumer or
  kubelet's lock loop may hold the readonly device open; the daemon then defers its kernel delete to
  the last close, and the plugin's unpublish returns `FailedPrecondition` until a retry sees it gone.
- **Compatibility.** State records gain a readonly-device field (a per-publication key and the device
  identity). A plugin without it refuses its whole state while one exists, so every volume on the node
  stops until those publications are unpublished by a plugin that knows them: unpublish readonly
  raw-block publications before a downgrade. The data-plane `/run/flaminio/ublk` records are unchanged
  in shape.
- **Data plane.** The daemon serves a second read-only ublk frontend over an existing attachment,
  reading the same engine and store; it adds no replication, membership or recovery transition, so
  `flaminio-repl` and its simulator are unchanged. No store-format v1, replica-frame, metadata-RPC or
  steady-state writable-I/O change. Readonly reads cross the ublk layer once (to be measured; not a
  gate).
- **Unchanged from 0021:** the state, kubelet profile and admission consequences; host root trusted.

## Confirmation

The [design](../issues/79/readonly-block/design.md) maps R1–R15 to flaminio-io unit tests (the
handler refuses every write-class op and never submits a write; the create refuses without the
facility and advances no generation), Go unit tests with fake control-socket and device seams (two
readonly publications of one volume get two keyed devices; crash windows and idempotent re-create by
key; conditional teardown; changed devices), and root tests in the shipped image
(`make csi-mount-test`, required tests) that write through a readonly publication by every write path
and leave no mount or device. Each rule's test fails with the rule disabled. A source check refuses
`BLKROSET` on the volume device in the plugin. The lab step of `make csi-test` on a qualified host
(follow-ups §18) runs a readonly raw-block Pod over a real ublk volume. ADR 0021's confirmation holds
for the rest.
