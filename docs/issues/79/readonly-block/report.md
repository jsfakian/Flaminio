# Issue #79 readonly raw block: report

[Spec](spec.md), [design](design.md), [units](units.md), [decisions](../decisions.md). Code base:
`af67621` (the plan's approval). The rest of #79 is reported in [../report.md](../report.md).

## Review rounds

### Checkpoints

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| RB2 | code+security | `af67621` | `fc4f0f5` | `control/csi/owners.go`, `owners_test.go` | **clear** (Nits 1–4) |
| RB1 | security | `fc4f0f5` | `0d1422e` | `dataplane/` (flaminio-io, flaminio-node), `control/csi/testdata/control-text-vectors.json`, design Risks | **clear** (round 2) |
| RB1 | code | `fc4f0f5` | `0d1422e` | as above | **clear** (round 2) |
| RB4 | code+security | `0d1422e` | `e5543c1` | `control/csi/` (node_readonly, node_lifecycle, node_cleanup, mount_*, device.go, tests) | **clear** (round 2) |
| RB5 | code+security | `e5543c1` | `26416cb` | root tests, `scripts/dev/csi-mount-test.sh`, `scripts/lab.sh`, `deploy/lab/csi-block-ro-test.yaml`, script tests, Makefile, docs (with #114's `ab465f6`, merged) | **clear** (round 2) |
| RB3 | code+security | `95e56cf` | `ec1a6c6` | `control/csi/dataplane.go`, `device.go`, `device_linux.go`, their tests | **clear** (round 2) |

### RB2 round 1: code and security (one reviewer; control/csi is not a safety path)

Clear. The skill's one finding (an `intent` record cannot move to `clearing`) does not apply:
the design retires an `intent` record with no daemon call, and its device, if any, is reaped
when the attachment detaches (R9). 18 mutations of the validate and successor rules: 17 fail
the tests; the survivor guards an unreachable state (Nit 2). Nits: the successor comment
claims the R11 retirement rule that RB4 enforces (1); an unreachable phase check (2); the plan
lists `owners_linux.go` and `owners_other.go`, which needed no change (3); the key's
uniqueness check could be atomic with its write (4, optional).

### RB1 round 1: security (safety path)

Not clear: 1 Medium, 4 Low, 2 Nits. No bypass: no input writes to the volume, exposes a
writable or unverified device, or acts on another volume's or lifetime's device.
- **S-M1:** no test shows the clock quarantine refuses `attach-readonly` and `detach-readonly`.
- **S-L1:** an `attach-readonly` success takes no attachment permit at completion (the clock
  is checked only when the line is admitted).
- **S-L2:** no test fails with the kernel `ro` check removed from the create path.
- **S-L3:** no negative tests: `detach-readonly` with the writable device's identity,
  `detach-device` with a read-only device's, `attach-readonly` across volumes and over an
  initialization attachment.
- **S-L4:** churn of read-only devices consumes the per-run ublk ids shared with writable
  attaches; the cap of 64 bounds concurrency, not the total.
- Nits: no read-only guard in the zero-copy handler; the lock-order comment.

### RB1 round 1: code (safety path)

Not clear: 1 Medium, 3 Low, 5 Nits.
- **C-M1:** a read-only device can hang for good when its writable attachment ends while it is
  serving reads: the writable device's purge of the generation drops the read-only frontends'
  routes too, so a read submitted after the detach never completes; the device, its `/run`
  record and its registry entry leak, and `detach-readonly` times out until the daemon restarts.
- **C-L1** (same as S-L2), **C-L2:** `readonly_running`'s refusal branches are untested,
  **C-L3** (part of S-L3): the initialization-purpose refusal (79-RB-8) is untested.
- Nits: the lock-order comment (as security's); a fixed "30 s" in a message; the read test's
  fill byte equals the store's; `readonly-device-info` cannot answer "is starting"; no test of
  79-RB-10's latency property.

Fix round 1 for RB1 (one implementer, `dataplane/` and design Risks): C-M1, S-M1, S-L1,
S-L2/C-L1, C-L2, S-L3/C-L3, S-L4 (design: the cap bounds concurrency, not id use), and the
Nits but the last.

### RB3 round 1: code and security (one reviewer)

Not clear: 2 Low, 5 Nits. The lines and reply parsing match the daemon's for every reply; every
operand is validated before sending; no key is echoed; the ioctl helper is sound.
- **R3-L1:** `checkReadonlyDevice` does not require the writable attachment's state to be
  `running`, so a ready retry or the check before success can pass while the attachment is
  stopping (R4, R5, R6).
- **R3-L2:** `observeReadonly`'s block-device guard, its fstat and diskseq error branches, and
  `blockState`'s `bs <= 0` branch have no test that fails without them (the real ioctls are
  RB5's root tests).
- Nits: the control-timeout comment omits READONLY_LIMIT and detach-readonly's wait;
  `DetachDevice` could reuse `lifetimeWords`; `errStaleDetach`'s comment; which verbs send which
  reply; one test case's comment.

Fix round 1 for RB3 runs after RB4 (the same package).

### RB1 round 2: code and security, incremental (`95e56cf..0d1422e`)

Clear in both focuses. Every round-1 finding is closed with a test that fails without its fix
(C-M1, S-M1, S-L1, S-L2/C-L1, C-L2, S-L3/C-L3; S-L4 in the design). No regression: kept
read-only routes are keyed by never-reused op ids and every one ends with a `Done`; the
completion permit follows the lock order and cannot be bypassed; `readonly_ready` replies `ok`
only on a verified device and removes the frontend on every error. Nits, not taken: clock
observers are never pruned (an existing pattern); the writable detach's fixed "30 s"; the ready
test's fixed temporary directory; the retry's "no longer live" wording under quarantine. On
record: on an error, `readonly_ready` now forgets the frontend a few milliseconds before the
device and its `/run` record are deleted; the plugin never learned that device, which refuses
writes.

### RB4 round 1: code and security (one reviewer)

Not clear: 2 Low, 5 Nits. The skill's one finding (an `intent` record's device lives until
unstage) is the settled design (R9; 79-RB-12, 79-RB-14). Checked sound: a readonly publication
can never bind the volume device; durable writes precede their effects at every crash point;
R8–R11 and R13; `blockDevicePath` cannot steer the bind to another device.
- **R4-L1:** 79-RB-15's teardown codes are untested: a busy reply counting as deferred, and a
  failed verification answering Unavailable.
- **R4-L2:** `resumable`'s same-request condition (79-RB-13) is untested: without it a preparing
  record retried with another request answers AlreadyExists and stays stuck.
- Nits: the R8 "changed" message also covers transport failures; "refused before exposure"
  after a rolled-back bind; the deferred message can hide the detach's real error; unused test
  knobs; the doc comment's teardown claim for an intent device.

Fix round 1 for RB4 follows RB3's (they share callers).

### RB3 round 2: code and security, incremental (`b5a3237..ec1a6c6`)

Clear. R3-L1 closed: `checkReadonlyDevice` requires a running attachment, and every caller
passes the daemon's live identity (its state is always set), so a healthy publish cannot fail
it. R3-L2 closed: each guard's test fails with the guard removed. No regression; no Nits.

### RB4 round 2: code and security, incremental (`ec1a6c6..e5543c1`)

Clear, no Nits. R4-L1 and R4-L2 closed, each test failing with its rule mutated away; the five
Nits closed. The new `unobserved` path (a created device the daemon does not answer for)
returns before any state write, never repairs, binds or re-creates, and only changes the code
(busy → FailedPrecondition, else Unavailable); real mismatches keep the "changed" refusal.

### RB5 round 1: code and security (one reviewer)

Not clear: 1 High, 4 Low, 5 Nits. `make lint test race hygiene contracts` passed at `6b0e9ec`.
- **R5-H1:** the pre-downgrade check in the upgrade notes (and the lab guide's reboot check),
  `sudo grep -l … node-state/*`, prints nothing even while records with a read-only device
  remain: the operator's shell expands the glob in a root-only directory, so grep searches no
  file. An operator would downgrade and stop every volume on the node.
- **R5-L1:** the lab step never shows that the reader's device is read-only (a device-cgroup
  refusal fails the same writes).
- **R5-L2:** the harness's leak check lists only ublk block disks; a dead leaked device keeps
  only its char device, and a failed reap does not fail the run.
- **R5-L3:** the root tests rely on the harness's private `/run` but never check for it.
- **R5-L4:** a crash test's comment claims the lost reply's device was found again by key, which
  the test does not show.
- Nits: the upgrade notes overstate the kernel's refusal; `modprobe` missing from the harness's
  tool list; a racy test port (not taken); the manifest header's placeholders and line length.

### RB5 round 2: code and security, incremental (`6b0e9ec..26416cb`)

Clear, no Nits. R5-H1 closed: the checks find the owner records (64-hex names directly in the
state directory; `lock`, `profiles` and temporaries never match) as root, and say that error
output means they did not run; no `node-state/*` glob remains. The same glob in two of #114's
own checks (residual leaves, find the record) was fixed on #114's branch (`ab465f6`, CI green)
and merged here. R5-L1 to R5-L4 closed; the harness still removes only what it created. Accepted,
not a finding: the private-`/run` guard stops accidents, not a deliberately spoofed mount.

All five units are clear.

## Tests

At `7bd119a` on Linux 6.8.0-149 (physical host):
- `make lint test race hygiene contracts`: pass. `make sim` not run: `flaminio-repl` is
  unchanged.
- `make csi-mount-test` (root, shipped image
  `flaminio/csi:mount-test-20261214195303@sha256:be5c76dc831714123919ddeb936358ebca1501a6372539b4525ba4f77385aa2a`,
  after RB5's fix round): pass, 11 required tests, including `TestRootReadonlyBlockWritesRefused`,
  `TestRootReadonlyBlockTwoDevicesAndCoherence` and `TestRootReadonlyBlockCrashAndCleanup`;
  nothing left mounted, no loop or ublk device left. Every write path through either readonly
  publication failed with the volume's checksum unchanged: EPERM for write, O_DIRECT, io_uring,
  fallocate zero range, BLKZEROOUT and a write after BLKROSET 0 (BLKROGET still 1); EINVAL for a
  shared writable mmap; ENOTSUP for punch hole, BLKDISCARD and BLKSECDISCARD. The same paths on
  the writable publication changed the volume wherever the volume device supports them.

Per rule: the conformance table below.

## Conformance

PASS (conformance-checker, `af67621..7bd119a`).

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| Invariant | yes | yes | `node_readonly.go`; `bindBlockPublication` refuses `readonly != (roPin != nil)`; `TestReadonlyBlockPublishMatrix`, `TestRootReadonlyBlockWritesRefused`, `TestRootReadonlyBlockTwoDevicesAndCoherence` |
| R1 one device and key per publication | yes | yes | key from the `crypto/rand` path, 32 hex (79-RB-6); `TestTwoReadonlyPublicationsTwoDevices`; root two-devices test |
| R2 attachment untouched | yes | yes | `attach-readonly` reserves only; `attach_readonly_stale_identity_refuses_without_engine_effect_or_generation_bump`; the volume device stays read-write (root) |
| R3 kernel read-only, handler refusal, `O_RDONLY` | yes | yes | `UBLK_ATTR_READ_ONLY` (`ublk.rs`); `readonly_frontend_refuses_writes`; root write-path test |
| R4 identity-matched create, idempotent per key | yes | yes | `text.rs`, `control.rs`, `AttachReadonly`; malformed-line, initialization and cap tests; `TestReadonlyClientMatchesDaemonGrammar`, `TestReadonlyRepliesAreExact` |
| R5 corroborated before the bind and before success | yes | yes | `checkReadonlyDevice`, `BLKROGET`; `TestCheckReadonlyDevice`, `TestObserveReadonlySamplesTheHeldDevice`, `TestReadonlyBlockFailClosed` |
| R6 fail closed | yes | yes | `readonly_create_without_facility_refuses`; `TestReadonlyBlockFailClosed` |
| R7 recorded, forward-only | yes | yes | `readonly_device` (`owners.go`); `TestReadonlyDeviceRecordShapes`, `TestReadonlyDeviceSuccessors`, `FuzzOwnerRecordDecode`, `TestReadonlyBlockCrashWindows` |
| R8 compatible retries | yes | yes | ready-retry path; `TestReadonlyBlockRetries` |
| R9 crash windows | yes | yes | `TestReadonlyBlockCrashWindows`, `TestSiblingPublicationRetiresResumableReadonly`, root crash test (79-RB-12, 79-RB-16) |
| R10 identity fixed once durable | yes | yes | successor rules; `TestReadonlyDeviceSuccessors` |
| R11 conditional teardown | yes | yes | `DetachReadonly`, the `removePath` device step, `detach_readonly`; `TestReadonlyBlockUnpublish`; root cleanup |
| R12 number reuse | yes (no code) | n/a | spec R12, ADR 0022, 79-RB-1 |
| R13 interim refusal ends | yes | yes | `errReadonlyBlockUnsupported` removed; `TestReaderOnlyBlockStage`, `TestUnstageNoStackedScan` |
| R14 coherence | yes | yes | root two-devices test (O_DIRECT; buffered write + fsync); upgrade notes |
| R15 upgrade and downgrade | yes | yes | strict decode; `TestPreviousReaderRefusesReadonlyDevice`; the downgrade warning and its check in the upgrade notes |

Contract drift: none (the control-socket lines and replies match on both sides; shared vectors
extended; no proto change). Deviations from the design: 79-RB-6 to 79-RB-16.

## Lab

Run 2026-12-15 at the user's request, on rhythm and rhythm-backup (qualified for
`physical-boottime-v1` and `kubernetes-v1.35.0`), after #114 was merged:

- **`make phys-up`** (`PHYS_BUILD_ON=local`): both servers run this branch's `flaminio-io`
  (sha256 `5aacb8905f937c9fa5db5aab304ca1134324be549fb593359374a36d5bd7fb17`); `make csi-deploy`:
  install check ok before and after, image `dev-20261215154035`. The metadata service needed no
  upgrade (no `meta/` or `api/` change).
- **`CSI_TEST_NODES="rhythm rhythm-backup" make csi-test`: pass**, both steps. The first run
  failed the readonly step, rightly: the manifest gave the reader a readOnly PV and a writable
  claim, kubelet v1.35.0 then sent a writable publish (`SINGLE_NODE_MULTI_WRITER`, no
  `readonly`), the plugin bound the volume device, and the reader's `blockdev --getro` check
  refused it. kubelet sends a readonly block publish only for the Pod's own readOnly claim
  (79-RB-17); with that, the readonly step passed: the reader's publication bound a read-only
  ublk device of its own (`ublkb13`, `ro` 1), read the writer's 64 MiB with `O_DIRECT`, and its
  `O_DIRECT` write and discard failed; no read-only device remained after it. The move step
  passed in each run.
- **The reboot check, by hand: pass.** With `KEEP=1`, the reader held its readonly publication
  on rhythm (one owner record with a `readonly_device`). rhythm was rebooted at the user's go
  (boot `525b4ed3…` → `951bc70f…`); after its VMs, port forwards and data node were restored,
  kubelet unpublished and unstaged the reader: the plugin retired the previous boot's record
  with no read-only request to the data plane (none in its journal this boot), no ublk device
  was left and no owner record names one. The plugin kept the previous boot's empty publication
  leaf as residue (79-U5b-5), as designed.
- **Found by the run, an operator error in the lab, not a defect:** restoring rhythm's data node
  with `make phys-up` (both servers) also restarted rhythm-backup's, under the first step's
  `KEEP=1` volume: its Pod failed and the plugin refused to unpublish (`publish path has a mount
  its record does not explain`), as designed. Its two mounts were unmounted by hand; the plugin
  then finished unpublish and unstage, and the volume was deleted. The lab guide now says
  `phys-up` restarts the data node on each selected server, and how to restore a rebooted one.
- **Not run:** fio random reads, readonly vs writable (`docs/performance-plan.md`; not a gate).

## ADRs

- Relied on: 0003 (Linux 6.6: `UBLK_ATTR_READ_ONLY`, disk sequence numbers), 0012 (the daemon is
  root and owns the control socket), 0015 (untouched: no superseding ADR, 79-RB-3, 79-RB-5),
  0020 (physical-clock admission: why `make csi-mount-test` needs a physical host).
- [0022](../../../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md):
  accepted with the plan on 2026-12-14; supersedes 0021.
