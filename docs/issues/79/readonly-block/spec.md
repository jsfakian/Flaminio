# Issue #79: CSI mount retries accept the wrong source or incompatible read-only state — readonly raw block — specification

Why: [intent](intent.md). It specifies #79's S5 for raw block ([spec](../spec.md)); the rest of
#79's spec, design and [decisions](../decisions.md) hold unchanged. This ublk plan replaces the
read-only loop-device plan of this issue, at the user's decision of 2026-12-12 to abandon the loop
device: it has a tenant-reachable node-wide denial of service the plugin cannot prevent ("The
choice"). Approved 2026-12-14 with the [design](design.md) ([decisions](../decisions.md)).

## The choice

- **Chosen: a second read-only ublk device per readonly publication, served by the data plane.**
  The daemon serves an extra ublk device over the same attached volume, configured read-only with
  `UBLK_ATTR_READ_ONLY`, which sets its gendisk read-only (`set_disk_ro`); the block layer refuses
  every write-class request to it, and the daemon's target handler refuses write-class ops again.
  The device has no consumer-reachable ioctl that redirects, clears or frees it. It needs a
  data-plane change and a control-socket grammar addition; it needs no new dependency.
- **Rejected: a read-only loop device per publication** (the earlier plan of this issue). Its
  driver refuses writes, but the device cgroup grants the tenant its own loop device, whose
  consumer ioctls give the tenant a node-wide denial of service the plugin cannot prevent. The ublk
  device has no such ioctl, so that class, and the residue/stacked-scan machinery, disappears.
- **Rejected: a read-only device-mapper target** (no write refusal of its own; it claims the volume
  device exclusively, against #79's `allClear` and other publications' `O_EXCL` opens; `dmsetup` is
  absent from the image); the explicit restriction (a mechanism works, so it would narrow S5).
- **ADR:** [ADR 0022](../../../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md),
  which supersedes ADR 0021, is revised in place for this choice (the file keeps its loop slug).

## Terms

- **Readonly block publication:** a block NodePublish whose effective readonly is set (the request,
  a reader-only access mode or an `ro` flag), as #79 S5 derives it.
- **Volume attachment:** the stage's live writable ublk device and its #15 lifetime identity (daemon
  instance, attachment generation, boot, FirstEpoch, device number, disk sequence), held by #79. It
  stays writable. The plugin already holds this identity from the stage's token-authorized attach
  (its `OperationStatus`/`device-info` reply).
- **Readonly device:** a second ublk device the daemon serves over the volume attachment for one
  readonly block publication, configured read-only, reading the same live store as the writable one.
- **Readonly device key:** a per-publication nonce the plugin chooses and records durably before it
  asks the daemon; it distinguishes one readonly publication of a volume from another that shares the
  stage operation, and makes the daemon's create idempotent per publication. The key is a
  cryptographically random value of at least 122 bits (a UUIDv4 from the same `crypto/rand` path as
  operation ids), so two concurrent publications never choose the same one; its uniqueness is
  load-bearing, because the daemon aliases two publications that present the same (attachment
  identity, key).
- **Readonly device identity:** boot ID, daemon instance, the volume attachment's generation, the
  device's own device number and disk sequence number, and FirstEpoch — a #15-shaped tuple.
- **Write-class request:** any request that changes stored contents: write, discard, write-zeroes,
  secure erase, from any entry point (`write(2)`, `io_uring`, `O_DIRECT`, `mmap`, `fallocate`,
  block ioctls).
- **Changed device:** the live device at the recorded number is absent, or its disk sequence does
  not match the record (a daemon or boot change; never a consumer redirect, which has no ioctl).

## The invariant

A readonly block publication succeeds only when the device bound at its target is that
publication's readonly device, served over this volume's current attachment, and the kernel refuses
every write-class request to it. No write through it reaches the volume. The volume attachment and
every other publication keep their access; the writable I/O path is unchanged, takes no metadata
round trip and no new lock, and serving a readonly device advances no epoch or attachment
generation. The plugin tears down only a readonly device whose live identity matches its record,
through the daemon's conditional teardown.

## Behaviour

### The readonly device

**R1. One readonly device per publication.** Each readonly block publication has its own readonly
device key (durable before the daemon is asked) and binds its own readonly device at its target,
never the volume's writable device. Two readonly publications of one volume share the stage
operation (both mode 7, `SINGLE_NODE_MULTI_WRITER`) but have distinct keys, hence two distinct
devices. Unpublishing one tears down only that device. Before it asks the daemon, the plugin refuses a key already live for another readonly publication of the volume (a defensive check; an accidental collision of two random keys is otherwise negligible).

**R2. The volume attachment is left as it is.** The writable device is never set read-only and never
claimed exclusively by a readonly device. Writable publications keep writing before, during and
after a readonly one. Serving a readonly device finds the existing live writable attachment and
reads its same live store (R14); it never reserves, attaches, marks an epoch or advances the
attachment generation. The steady-state writable I/O path gains no metadata round trip and no lock.

**R3. Read-only at the kernel.** The daemon serves the readonly device with `UBLK_ATTR_READ_ONLY`,
which sets its gendisk read-only (`set_disk_ro`), so the block layer refuses every write-class
request; a root `BLKROSET 0` cannot clear `GD_READ_ONLY`. It advertises no discard. The daemon's
handler refuses every write-class op again, defence in depth across kernel versions. The plugin
opens the device `O_RDONLY` only, in any window, retry or crash.

**R4. Created on request over the live attachment, identity-matched.** The plugin asks the daemon,
over the root-only control socket, to serve a readonly device over the volume's live writable
attachment, naming that attachment's full #15 identity (which it holds from the stage) and the
publication's readonly device key. The request is authorized by identity like the existing
conditional `detach-device`, not by a fresh capability token: the attachment was authorized by the
metadata service at the stage, and the readonly device exposes only data that attachment already
exposes, over the same generation, advancing no epoch. No token is minted or persisted (consistent
with 79-U6b-4), and there is no publish-time metadata round trip. Ids are validated and quoted. A
stale attachment identity, or no live attachment, fails closed. The daemon's create is idempotent
per key: the same identity and key return the same device; a different key returns a different
device.

**R5. Corroborated before exposure.** Before the target is bound, and again before success, the
plugin checks the live device against its record: a block node under `/dev` of the readonly
device's number and disk sequence; `BLKROGET` 1; the volume's size (`BLKGETSIZE64`) and logical
block size (`BLKSSZGET`); and the daemon's held identity for it (boot, instance, the attachment's
generation, FirstEpoch, device number, disk sequence), served over this volume's current
attachment. Any mismatch returns an error with nothing exposed; only the publication's own
still-matching effects are undone.

**R6. Fail closed.** A kernel or daemon without the facility (no ublk read-only attribute, no disk
sequence numbers), a stale or absent writable attachment, or any failed check returns
`FailedPrecondition` before exposure, the interim gate's answer. A readonly block publication is
never exposed writable or unverified.

### Ownership and recovery

**R7. Recorded, forward-only.** The publication's record holds the intent to create a readonly
device, including the readonly device key, before the daemon is asked, and the device's identity
before the bind. Phases only move forward. A record from another boot is retired with no daemon
call: its device number names another boot's device.

**R8. Compatible retries.** An exact retry of a ready readonly publication succeeds after R5's checks
pass live. A changed or absent device returns `FailedPrecondition`; nothing is repaired, remounted
or created again behind an existing bind. An occupied target with the other readonly state returns
`AlreadyExists`, as #79 S4 says.

**R9. Crash windows.** The readonly device key is durable before the daemon is asked, so a plugin
crash leaves at most one daemon readonly device for the publication: recovery re-issues the create
with the recorded key, which the daemon answers idempotently with the same device, or retires the
record and tears the device down (R11). A readonly device with no plugin record is reaped when the
volume attachment detaches (unstage stops every readonly device of the attachment), harmless until
then (read-only, bound to no target). Once the identity is durable, the device survives plugin
restarts and is found only by its recorded identity, never adopted by device index, path or key
alone.

**R10. When a recorded identity may change.** The record's identity is replaced by a new device's
only before the identity is durable, and only once the old device is verified changed or absent at
the daemon. Once the identity is durable it is fixed for the device's life: no consumer ioctl can
redirect or clear a ublk device, so a ready readonly device never changes under the plugin except by
the plugin's own teardown (R11) or the attachment ending.

### Cleanup

**R11. Unpublish tears down only its own device.** After the bind is unmounted (#79 S6), the plugin
records that it is clearing, then asks the daemon to tear down the readonly device by its own full
identity (a conditional teardown: a stale or absent device is success, another lifetime is left
untouched), and verifies from the daemon or sysfs that the device is gone. Still present means a
consumer holds it open (kubelet's lock loop, a tenant loop or dm stacked on the readonly device):
the daemon defers the kernel delete to the last close, the plugin returns `FailedPrecondition` with
state kept, and a retry verifies it gone. The record retires only then. The plugin never tears down
a device it did not create and record.

**R12. Device numbers are not reused under a running consumer.** A ublk device has no
consumer-reachable ioctl to free or redirect it, so a tenant cannot free its own device's number
mid-run (the risk the loop plan's lock loop defended against). Only the daemon frees the number, and
only at the plugin's teardown, which runs when the publication is unbound: under the pinned kubelet
profile (`kubernetes-v1.35.0`, [cleanup contract](../kubelet-cleanup-contract.md)) the container is
terminated and the publication unmapped before NodeUnpublish, so there is no live device-cgroup
grant to a reused number; and while any opener holds the device the daemon defers the kernel delete
to the last close. Number-reuse safety therefore does not depend on the lock loop, which remains
kubelet's existing behaviour (now over the readonly ublk device) as defence in depth. The dependence
on that terminate-before-unpublish ordering is already part of #79's accepted cleanup contract, so
readonly block needs no new profile qualification.

### Requests, coherence, versions

**R13. The interim refusal ends.** A readonly block NodePublish and a reader-only block NodeStage
proceed under R1-R12 (79-U6b-3 and 79-U5c-5 are replaced). The stage itself exposes nothing and
attaches the writable device as today. The access-mode table, #79 S4's rules and filesystem readonly
are unchanged. Unstage is unchanged: the readonly device is a separate ublk device, not stacked on
the volume device, so #79 S7's device-use check needs no stacked scan.

**R14. Coherence.** A write is acknowledged once a write with `O_DIRECT` completed, or a buffered
write and then an `fsync` completed. A read with `O_DIRECT` through a readonly publication returns
every write acknowledged through another publication before it started, because the readonly device
reads the same live store. A buffered read may return data cached in the readonly device's own page
cache, as a reader on another node could.

**R15. Upgrade and downgrade.** Records without a readonly device stay valid unchanged. A plugin that
does not know readonly devices refuses its whole state while any record has one
(`owners_linux.go:199-201`, `:439-441`): every volume on the node stops until those publications are
unpublished by a plugin that knows them. The #79 upgrade notes say to unpublish readonly block
publications before a downgrade. The data plane's `/run/flaminio/ublk` records are unchanged in shape
(a readonly device records like a writable one); an older daemon tears down an orphan readonly record
by its kernel identity as it does any device.

### Removed from the loop plan

The residue store, record, gauge, sweep and 256-per-node bound; the stacked-loop scan at unstage
(the loop plan's R13); the leftover-device metric; the loop ioctl seam and both clear behaviours.
None has an analog: a ublk device has no consumer-reachable redirect, clear or free, and the readonly
device is not a stacked device on the volume device.

## Tests

Each rule's test fails with the rule removed (checked by disabling it), as in #79.

- **R3, R6 (Rust, flaminio-io):** the readonly frontend's handler refuses every write-class op and
  never submits a write to the engine; a read is served; a daemon built without the
  `UBLK_ATTR_READ_ONLY` facility refuses the create. The readonly frontend adds no flaminio-repl
  state transition, so the simulator is unchanged; if engine integration needs a repl rule, it gains
  a simulator check and an injected bug (AGENTS.md, Risks).
- **R4, R5, R6 (control socket):** malformed and identity-stale `attach-readonly` / `detach-readonly`
  / `readonly-device-info` lines refuse before any effect, ids validated and quoted (Rust control
  tests and the Go client); a create against no live attachment, or with a stale attachment identity,
  fails closed; each R5 mismatch (read-only flag, size, block size, bound number or diskseq, held
  identity) returns the R6 code with zero binds; serving a readonly device advances no generation.
- **R1-R2, R7-R10 (Go unit, fake seams):** the effective-readonly matrix for block; two readonly
  publications of one volume (sharing the stage operation) get two distinct keys and two distinct
  devices, exercising the real keying, and unpublishing one leaves the other bound; writable
  publications unchanged; a crash at every boundary (before the key is durable; after the key before
  the identity; before the bind; before ready), then restart (idempotent re-create by the recorded
  key; a ready device survives restart; a record of another boot retired with no daemon call); exact,
  changed and readonly-mismatch retries; no identity replaced once durable.
- **R11, R12 (Go unit, fake seams):** unpublish with matching, deferred (a consumer holds the device)
  and changed devices, interrupted at each step; a conditional teardown leaves another lifetime
  untouched; the record retires only once the device is verified gone.
- **R13, R15 (Go unit):** reader-only block NodeStage succeeds and its publications are readonly;
  unstage runs no stacked scan; the previous schema's reader refuses a state with a readonly-device
  record.
- **Root, shipped image (`make csi-mount-test`), on real read-only ublk devices** served by the
  daemon over a volume with a writable and TWO readonly publications (`SINGLE_NODE_MULTI_WRITER`).
  Logs the kernel (6.8 locally, 7.0 in the lab), image digest and tool versions.
  - **Writes through each readonly publication, opened for writing as root, each fail and leave the
    volume's checksum unchanged** (the gate is the unchanged checksum; the errno is logged, not
    asserted — typically `EPERM` or `EOPNOTSUPP`): `write`, `O_DIRECT` and `io_uring` writes; shared
    writable `mmap`; `fallocate` zero range and punch hole, `BLKDISCARD`, `BLKZEROOUT`;
    `BLKSECDISCARD`; a write after `BLKROSET 0`. The handler's refusal is defence in depth.
  - **Two readonly devices, one volume:** both publications bind distinct devices; the writable one
    writes by `O_DIRECT` and by buffered write plus `fsync`; each readonly one reads it with
    `O_DIRECT`; the volume device reports read-write throughout; unpublishing one leaves the other.
  - **Crashes and cleanup:** the plugin killed before the key is durable and before ready; a ready
    device survives a plugin restart; the idempotent re-create by the recorded key makes no second
    device. After both unpublishes and the unstage, no mount and no readonly device remain.
- **Lab (not a gate for this plan):** on a qualified host (follow-ups §18), `make csi-test` with a
  readonly block Pod over a real ublk volume, and a node reboot (previous-boot records retired with
  no daemon call).

## Open questions

- **Buffered-read coherence (R14).** Every per-device page cache is separate, so buffered reads
  through a readonly publication may be stale against writes through a writable one on the same node.
  Carried from the loop plan, settled 2026-12-12 (user's instruction): accepted and documented in the
  ADR and the user docs (consumers that must see each other's writes use `O_DIRECT` reads, or writers
  `fsync`). The ublk mechanism does not change it.
- **Authorization posture of `attach-readonly` (for the user).** The design authorizes it by the live
  writable attachment's #15 identity over the root-only socket, like `detach-device`, with no fresh
  capability token (R4): the attachment was already metadata-authorized at the stage and no epoch is
  advanced. A stronger posture would require a fresh current-process capability handoff at
  NodePublish (a control-plane round trip, a same-epoch non-advancing capability). Recommend the
  identity-matched form; it matches the existing conditional-mutation model and avoids a publish-time
  metadata dependency. Left for the user if the stronger posture is wanted.
