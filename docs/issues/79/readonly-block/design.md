# Issue #79: CSI mount retries accept the wrong source or incompatible read-only state — readonly raw block — design

How the [spec](spec.md)'s R1–R15 are built on a second read-only ublk device. This ublk plan
replaces the read-only loop-device design of this issue (the user's decision of 2026-12-12 to
abandon the loop device; spec "The choice"). [Units](units.md).
[ADR 0022](../../../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md),
revised in place for this choice. Approved 2026-12-14 with the spec ([decisions](../decisions.md)).

**The facts it starts from:**
- **The gating fact (kernel read-only is available).** `UBLK_ATTR_READ_ONLY (1 << 0)` is a bindgen
  constant from the crates.io dependency `libublk-rs-sys` 0.1.2 (pinned by the `dataplane/Cargo.lock`
  checksum `3fd981fd…`; its `ublk_cmd.h` through the `allowlist_var("…|UBLK_.*|…")` of its
  `build.rs:82`), re-exported by `dataplane/vendor/libublk/src/sys.rs` (`pub use libublk_rs_sys::*`)
  and reached as `libublk::sys::UBLK_ATTR_READ_ONLY`; its sibling `UBLK_ATTR_VOLATILE_CACHE` is
  already used at `dataplane/vendor/libublk/src/io.rs:1078`. On the 6.6 floor the driver applies the
  attribute with `set_disk_ro(ub_disk, true)` (`K:drivers/block/ublk_drv.c#L516-L517`), setting
  `GD_READ_ONLY`, which a root `BLKROSET 0` cannot clear (`K:include/linux/blkdev.h`,
  `bdev_read_only`/`get_disk_ro`). Writes fail at the block layer with `EPERM`/`EOPNOTSUPP`:
  read-only is enforced at the kernel, not merely in the daemon.
- **The daemon serves one ublk device per attachment.** `run_device`→`add_device` makes one device
  and one `/run/flaminio/ublk` `Record` per entry (`ublk.rs:909-986`); `run_device_target` sets
  `UBLK_PARAM_TYPE_BASIC`, `attrs: 0`, `dev_sectors: size>>9` (`ublk.rs:1124-1143`). The handler
  serves reads from the shared engine `node.core` (`serve_copy_request`, `ublk.rs:1388-1470`:
  `UBLK_IO_OP_WRITE`→`Io::Write`; `FLUSH`/`DISCARD`→noop; else `-EOPNOTSUPP`).
- **The control socket** is root-only 0600, one line each way (`control.rs:46-153`): `attach-operation`
  verifies a current-process capability handoff and attaches, idempotent per operation
  (`existing_authorized_retry`); `detach-device VOLUME <#15 identity>` is an identity-matched
  conditional teardown (`control.rs:142-145`; `runtime.detach`→`identity_matches`, replies `ok
  detached`/`ok absent`/`error: VOLUME: identity: stale attachment`, `runtime.rs:519-544`);
  `device-info VOLUME` reports the `DeviceIdentity` (`dataplane.go:131-166`). Ids validated by
  `decode_control` and the id grammar.
- **The Go block bind.** `bindBlockPublication` clones `pin.duplicateFile()` of the held volume device
  opened `O_RDONLY|O_NOFOLLOW` (`mount_linux.go:457-502`, `device_linux.go:38`); `verifyMounted` wants
  its rdev/diskseq at the target; `verifyHeldDevice(pin, expected)` checks the #15 tuple. Publish
  pins the stage's live attachment with `liveDevice(ctx, stage)`→`verifiedStatus` and holds its
  `DeviceIdentity id` (`node_lifecycle.go:752`); it mints no new credential (79-U6b-4). Two readonly
  mode-7 publications of one volume share `stage.Operation` (`node_lifecycle.go:767`;
  `checkPublication` admits multiple mode-7 publications, `capability.go:106-117`).
- **The interim gates.** `request` refuses block with effective readonly
  (`node_lifecycle.go:231-233`, `errReadonlyBlockUnsupported`, 79-U6b-3); `accessRequest` refuses it
  again (`mount_native.go:277-279`, 79-U5c-5).
- **The owner record and phases.** `ownerRecord` (`owners.go:110-140`), phases
  `reserved_unbound`→`bound`→`preparing`→`ready`, `removing` terminal; strict decode refuses an
  unknown field (`owners_linux.go:199-201`,`:439-441`).

## Data plane: the read-only frontend (R1–R6, S5)

- **A read-only second frontend on the live attachment.** The daemon gains `run_readonly_device`
  beside `run_device`: given a live writable entry (the volume attachment, by `entry.generation`) it
  creates a ublk device with `attrs: sys::UBLK_ATTR_READ_ONLY`, the same `dev_sectors` and
  `logical_bs_shift: 12`, no discard param, its own ublk id and its own `/run` `Record` (shape as a
  writable one), so `devices::cleanup` reaps an orphan the same way (`devices.rs:390-465`).
- **Reads share the live engine.** Its queue threads run `serve_copy_request` against the same
  `node.core` for the attachment's generation, so an `O_DIRECT` read sees every acknowledged write
  (R14). For a read-only frontend the handler returns `-libc::EPERM` for `WRITE`/`FLUSH`/`DISCARD` and
  never calls `ctx.submit(Io::Write…)` (R3, defence in depth above `set_disk_ro`).
- **Serving advances nothing (R2).** `run_readonly_device` finds the existing live entry and attaches
  no target, marks no epoch and does not bump `entry.generation`; it adds a frontend, nothing else.
- **Lifetime (the #15 amendment: one writable + N read-only per attachment).** The `flaminio-node`
  registry tracks, per live generation, the writable device and a set of read-only frontends keyed by
  the readonly device key, each with its own stop signal, up to a fixed per-attachment cap
  (`MAX_READONLY_FRONTENDS`, 64 — defence in depth: it bounds the read-only devices one attachment
  serves at once, not the ublk ids they consume over time, and is not a tenant limit; the root-only
  socket is unreachable by tenants). `attach-readonly`
  past the cap returns an error. `detach-readonly` stops one frontend,
  leaving the attachment; `Input::Detach` of the generation (unstage, depose, daemon exit) stops the
  writable device and every read-only frontend of it (`target_detach`/`device_ended`,
  `ublk.rs:1030-1064`). No `flaminio-repl` transition is added: the frontend only reads an
  already-attached volume.
- **R6 facility.** A kernel that rejects `SET_PARAMS` with the attribute, or a device with no disk
  sequence, fails the create; `attach-readonly` answers `error`.

## Control-socket protocol (R4, R5, R11)

Three verbs, validated like the existing socket (`control.rs:88-153`), no publish-time metadata round
trip, no new lock on the writable I/O path:
- **`attach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ KEY`** — the
  `BOOT_UUID..DISKSEQ` tuple is the live **writable** attachment's #15 identity (the stage device the
  plugin holds); `KEY` is the per-publication readonly device key (bounded lowercase hex, quoted).
  Authorized by identity like `detach-device` (`identity_matches`), not by a token: the attachment
  was metadata-authorized at the stage and the frontend exposes only its data, over its generation.
  The daemon serves a read-only frontend over that live entry, idempotent per `KEY` (same identity +
  key → same device), and replies `ok /dev/ublkbM`; a stale identity → `error: VOLUME: identity:
  stale attachment`; no live attachment → `error: VOLUME: no writable attachment to serve
  read-only`. It never reserves, attaches, marks an epoch or advances the generation.
- **`readonly-device-info VOLUME MAJ:MIN`** — reports the frontend's `DeviceIdentity` (boot, instance,
  the attachment's generation, FirstEpoch, rdev, diskseq, state) as `ok VOLUME running …`, or `ok
  none`; mirrors `device-info`.
- **`detach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ`** — a conditional
  teardown of one frontend by its own device identity, replying `ok detached`/`ok absent`/`error:
  VOLUME: identity: stale attachment`; it never ends the writable attachment.

## CSI node: create, corroborate, bind, retire (R1, R5–R11, R13)

`publish` runs `l.readonlyDevice(rec, id)` (new `node_readonly.go`) after `pinLeaf`, before the bind,
with `id` the stage's live writable `DeviceIdentity`:
1. **`intent`** (sub-state): choose a readonly device key — a UUIDv4 from `newOperationID`'s
   `crypto/rand` path (`node_lifecycle.go:109`), ≥122 bits — and, after checking no live readonly
   publication of this volume already holds it, write it durably (no device identity yet). Call
   `attach-readonly` with `id` and the key; open `/dev/ublkbM`
   `O_RDONLY|O_NOFOLLOW|O_CLOEXEC`, read rdev and diskseq, call `readonly-device-info`.
2. **`created`.** Write the identity (boot, instance, attach generation, FirstEpoch, rdev, diskseq,
   size, logical block size). Forward-only successors (RB2).
3. **R5 check** (`checkReadonlyDevice`, pure): rdev and `BLKGETDISKSEQ` as recorded; `BLKROGET` 1;
   `BLKGETSIZE64` and `BLKSSZGET` the volume's; the daemon identity equals the record and names this
   volume's current generation; then `verifyHeldDevice`.
4. **Bind.** `bindBlockPublication(s, target, roPin, roIdentity, c, readonly)` refuses
   `readonly != (roPin != nil)` with `errReadonlyBlockNeedsDevice` (replaces
   `errReadonlyBlockUnsupported`), clones the read-only device's descriptor (never the volume
   device's), and `verifyMounted` takes its rdev and diskseq. `MOUNT_ATTR_RDONLY` stays.
   `finishEffect`→`ready`; close the descriptor.
- **Resume, not retire.** A new `resumable` predicate at the retire point (`node_lifecycle.go:717-725`,
  which today retires a publication with nothing mounted): a `preparing` publication of this boot with
  a `readonly_device` and nothing mounted is resumed with its recorded key; any other is retired as
  today. `livePublications` keeps retiring a sibling's resumable record, calling `detach-readonly` for
  its own device first (the loop plan's churn, without residue).
- **Ready retry (R8).** `currentMount` wants the device's rdev at the target; then open it,
  `readonly-device-info` and the R5 check. A changed or absent device: `FailedPrecondition` "readonly
  device changed; refused, nothing repaired". The other readonly state stays `AlreadyExists`.
- **R6.** No facility, no live attachment, a stale attachment identity or an R5 mismatch:
  `FailedPrecondition` with a named cause.

## Cleanup (R11, R12)

`removePath` (also run by `livePublications`) gains the device step, before `removing` retires:
- **Another boot's record, or `intent`:** retired with no daemon call (R7, R9). An `intent` record
  has no device identity, so there is nothing to detach; any frontend the daemon created just before
  the crash is reaped when its attachment generation detaches (R9).
- **`created`/`ready`:** after the bind is unmounted (S6), write `clearing`, call `detach-readonly`
  with the recorded identity; `ok absent`/`ok detached` then verify gone via `readonly-device-info`
  (`ok none`) or sysfs, and retire. Still present (a consumer holds it open): `FailedPrecondition`
  "readonly device teardown deferred until its last opener closes; state retained"; a retry verifies
  gone. A stale identity is left untouched (conditional teardown), logged. The plugin never tears down
  a device it did not record.
- **R12** needs no code: number-reuse safety rests on the ublk device's lack of a consumer free/clear
  and the daemon tearing down only at the plugin's unpublish (publication unbound, container gone);
  the lock loop is defence in depth (spec R12; 79-RB-1).

## Requests, coherence, versions (R13–R15)

- **R13.** Delete the gate at `node_lifecycle.go:231-233` and the branch at `mount_native.go:277-279`.
  A reader-only block stage proceeds; its publications are readonly (`checkPublication`). `allClear`
  and unstage are unchanged: the read-only device is a separate ublk device, not stacked on the volume
  device, so no stacked scan.
- **R14.** No code: the upgrade notes and ADR 0022 say `O_DIRECT` reads see every acknowledged write
  and buffered reads may be stale (read with `O_DIRECT`, or writers `fsync`).
- **R15.** The upgrade notes: unpublish readonly block publications before a downgrade. `/run` records
  are unchanged in shape.

## Files touched

- `dataplane/crates/flaminio-io/src/ublk.rs`: `run_readonly_device`, `UBLK_ATTR_READ_ONLY`, the
  read-only handler path, the per-generation keyed frontend set (R1–R3, lifetime).
- `dataplane/crates/flaminio-node/src/engine.rs`: the per-generation read-only-frontend registry and
  stop on detach (lifetime).
- `dataplane/crates/flaminio-io/src/control.rs`, `runtime.rs`: `attach-readonly` (identity-matched,
  keyed), `readonly-device-info`, `detach-readonly`, their validation and conditional teardown (R4, R5, R11).
- `dataplane/crates/flaminio-io/src/devices.rs`: a read-only device's `/run` record (shape-identical).
- `control/csi/dataplane.go`: `AttachReadonly`, `ReadonlyDeviceInfo`, `DetachReadonly` (R4, R5, R11).
- `control/csi/owners.go`, `owners_linux.go`, `owners_other.go`: `readonly_device` field (with the
  key), sub-states, successors, decode fuzz (R7, R9, R10, R15).
- New `control/csi/node_readonly.go`: key, create, corroborate, resume, retry, clear (R1, R5–R11).
- `control/csi/node_lifecycle.go`, `node_cleanup.go`: gate, resume, retry, `removePath` device step
  (R5, R7, R8, R11, R13).
- `control/csi/mount_linux.go`, `mount_native.go`, `mount_other.go`: bind the read-only device,
  `verifyMounted`, the facility/readonly error (R1, R5, R13).
- `control/csi/device_linux.go`: `BLKROGET` helper (R5).
- `control/csi/testdata/control-text-vectors.json`, `scripts/dev/csi-mount-test.sh`, `scripts/lab.sh`,
  new `deploy/lab/csi-block-ro-test.yaml` (Tests, Lab).

## Contracts

- **Control socket (both planes build against this), replies carry the `ok ` prefix like the socket:**
  `attach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ KEY` → `ok /dev/ublkbM`
  | `error: VOLUME: identity: stale attachment` | `error: VOLUME: no writable attachment to serve
  read-only` | `error: …`;
  `readonly-device-info VOLUME MAJ:MIN` → `ok VOLUME running BOOT INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ`
  | `ok none` | `error: …`;
  `detach-readonly VOLUME BOOT_UUID INSTANCE GEN FIRST_EPOCH MAJ:MIN DISKSEQ` → `ok detached` | `ok
  absent` | `error: VOLUME: identity: stale attachment` | `error: …`. All root-only; in `attach-readonly`
  the tuple is the live **writable** attachment's identity and `GEN` its generation; in the other two,
  the read-only device's own. `KEY` is bounded lowercase hex. Ids obey the metadata grammar; no secret
  echoed.
- **`/run/flaminio/ublk` record:** unchanged grammar (`text.rs:89-135`); a read-only device records
  `VOLUME INSTANCE GEN ID QUEUES DEPTH BYTES FLAGS UID GID` like a writable one. No format or version
  change; `devices::cleanup` reaps orphans by kernel identity.
- **Owner record field:** `"readonly_device":{"state":"created","key":"<hex>","rdev":"259:4",
  "diskseq":41,"size":1073741824,"logical_block_size":4096,"boot_id":B,"daemon_instance":D,
  "attach_generation":G,"first_epoch":E}`, after `"purpose"`, `omitempty`, present on a block
  publication with effective readonly. States `intent` (key only, no identity), `created`, `clearing`.
  Schema stays 1; other records byte for byte as today; an older reader refuses the whole state (R15).
- **Go seam:** `(ControlSocket).AttachReadonly/ReadonlyDeviceInfo/DetachReadonly`; `readonlyDevice`
  pin (`rdev`/`diskseq`/`BLKROGET`/size/block size); `checkReadonlyDevice` (pure). No proto, `api/gen`
  or `make proto`/`contracts` change (the control socket is not the gRPC API).

## Tests

Each rule's test fails with the rule disabled (checked).
- **R3, R6 (Rust):** `flaminio-io` `readonly_frontend_refuses_writes` (handler returns `-EPERM`,
  never submits a write; a read is served); `readonly_create_without_facility_refuses`; control tests
  `attach_readonly_*`/`detach_readonly_*` refuse malformed/identity-stale lines with no secret echo,
  no engine effect and no generation bump, extending `malformed_*_socket_commands`
  (`control.rs:342-473`). No `flaminio-repl`/simulator change (Risks). `make test race`.
- **R1–R2, R7–R11, R13, R15 (Go unit, fake seams):** `node_readonly_test.go`
  `TestReadonlyBlockPublishMatrix`, `TestTwoReadonlyPublicationsTwoDevices` (two mode-7 publications
  share the stage operation, get distinct keys and distinct devices via the real daemon-fake keying;
  unpublishing one leaves the other bound), `TestReadonlyBlockFailClosed` (facility, stale
  attachment, each R5 field: R6 code, zero binds), `TestReadonlyBlockCrashWindows` (key-durable,
  identity, pre-bind, pre-ready; idempotent re-create by key), `TestReadonlyBlockRetries`,
  `TestSiblingPublicationRetiresResumableReadonly`, `TestReadonlyBlockUnpublish` (matching, deferred,
  changed; conditional teardown), `TestReaderOnlyBlockStage`, `TestUnstageNoStackedScan`;
  `owners_test.go` `TestReadonlyDeviceRecordShapes`, `TestReadonlyDeviceSuccessors`,
  `FuzzOwnerRecordDecode`, `TestPreviousReaderRefusesReadonlyDevice`. `make test`.
- **Root, shipped image (`make csi-mount-test`, `REQUIRED_TESTS`):** daemon-served real read-only
  ublk devices over a volume with a writable and TWO readonly publications (MULTI_WRITER), kernel and
  image logged. `TestRootReadonlyBlockWritesRefused` (the spec's write paths on a write open as root;
  gate on the volume's checksum unchanged, errno logged not asserted; a test-only `io_uring` ring),
  `TestRootReadonlyBlockTwoDevicesAndCoherence` (two distinct devices; `O_DIRECT` reads; unpublishing
  one leaves the other), `TestRootReadonlyBlockCrashAndCleanup` (plugin killed before the key and
  before ready; a ready device survives restart; idempotent re-create makes no second device; nothing
  left). `make csi-mount-test` (6.8 local, 7.0 on a non-node host).
- **Targets:** `make lint test race`, `make csi-mount-test`. No proto, metadata or store-format
  change: `contracts`, `sim`, `crash-test`, `miri`, `sanitize` unaffected unless engine integration
  touches `flaminio-repl` (Risks).

## Lab

- **Not a gate; waits for a qualified host (follow-ups §18).** `make csi-test` gains a last step on
  its first Node, `deploy/lab/csi-block-ro-test.yaml` (namespace `flaminio-test-block`, baseline): a
  writer Pod writes a 64 MiB Block PVC with `dd oflag=direct`; then a static readOnly PV on the same
  handle is bound to a reader Pod whose claim is readOnly (kubelet v1.35.0 sends a readonly block
  publish only for the Pod's readOnly claim; 79-RB-17): `blockdev --getro` prints 1, `dd
  iflag=direct` reads the pattern, `dd oflag=direct` and `blkdiscard` fail, and no readonly ublk
  device backed by the volume remains. The step deletes its PVC and namespace (`KEEP=1` keeps them);
  nothing is reformatted. By hand (`docs/lab.md`): reboot the reader's node; its records retire with
  no daemon call.

## Docs

- `docs/upgrade/79-csi-mount-ownership.md`: drop the refusal; coherence (R14) and the downgrade warning
  (R15); no residue removal rule (none exists).
- `docs/followups.md`: §16 implemented, verification pending §18; drop the residue-gauge/#71 note.
- `docs/lab.md` (the `csi-test` step, the reboot); `docs/performance-plan.md` (fio random reads, QD1
  and QD32, readonly vs writable, one ublk layer not a loop); Makefile help. README: no change.
- `decisions.md` (owned by the user, not written here): replace the loop-specific 79-RB entries
  (residue, 256 bound, stacked scan); 79-RB-1 narrowed (number reuse safe without the lock loop under
  ublk; lock loop defence in depth); 79-RB-2 (interim refusal ends) stays. The design supplies the
  replacement 79-RB-1 text.

## Risks

- **Safety.** Read-only is enforced at the kernel (`set_disk_ro`), not only in the daemon; the handler
  refusal is defence in depth. The frontend reads an already-attached volume and adds no
  `flaminio-repl` transition, so the simulator is unchanged. **Open (judgment):** if engine integration
  of a second frontend per generation needs a `flaminio-repl` change, it gains a simulator check and an
  injected bug (AGENTS.md); the design keeps the write-refusal and frontend lifetime in
  `flaminio-io`/`flaminio-node` to avoid that. An orphan readonly device (crash before the identity is
  durable) is reaped at the attachment's detach; harmless meanwhile (read-only, bound to no target).
- **ublk ids.** Each read-only create/teardown cycle consumes an id of the per-run ublk id space
  that writable attaches share (#15's ceiling); the cap does not prevent its exhaustion, and a
  daemon restart resets it.
- **Security / authorization (open for the user).** `attach-readonly` is authorized by the live
  writable attachment's #15 identity over the root-only socket, like `detach-device`, with no fresh
  capability token and no publish-time metadata round trip (the attachment was metadata-authorized at
  the stage; no epoch is advanced). Recommend this; a stronger posture (a fresh current-process
  capability handoff at NodePublish) is left for the user (spec Open questions). Tenants cannot reach
  the root-only socket or `/dev/ublk-control`; the device cgroup grants only the readonly ublk device,
  which has no redirect/clear/free ioctl and whose `BLKROSET 0` cannot clear `GD_READ_ONLY`. The loop
  plan's denial of service has no analog (the reason for this re-plan).
- **Compatibility.** An older plugin refuses the whole state while a readonly-device record exists
  (R15). The `/run` record shape is unchanged. No store-format v1, replica-frame, metadata-RPC or
  steady-state writable-I/O change.
- **ADR form (judgment, recommend).** "One writable + N read-only devices per attachment" amends issue
  #15's implemented device-lifetime contract and control grammar, not accepted ADR 0015 (node-wide
  shutdown fence, #82), whose decision is untouched. Recommend: ADR 0022 carries the #15 amendment;
  ADR 0015 needs no superseding ADR. **Open for the user** if #15's contract is held to be ADR-level.
- **decisions.md** still carries loop-specific 79-RB wording; the user applies the replacement 79-RB-1
  this plan supplies (Docs).

## ADRs

- **0003** (Linux 6.6): `UBLK_ATTR_READ_ONLY` and disk sequence numbers are present; `ublk_drv` is a
  baseline requirement.
- **0012** (Proposed, privileged pod): the daemon is root and owns the control socket and ublk control.
- **0015** (node-wide shutdown fence): unaffected; no superseding ADR (Risks).
- **0021:** superseded by **0022**, revised in place for the ublk choice (its file keeps the loop slug).
- **0001, 0002, 0004–0006, 0016–0020:** consistent: no replication, metadata or store-format change.

## Parallelizable?

Yes. RB1 (Rust data plane + control-socket server) and RB2 (Go owner-record state) build in parallel
against Contracts; RB3 (Go control client) against the control-socket contract; RB4 (Go node
lifecycle) follows RB2, RB3; RB5 (root test, lab, docs) follows RB4 and RB1. The control-socket wire
is the only cross-language contract, fixed above.
