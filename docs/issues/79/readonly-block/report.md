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
