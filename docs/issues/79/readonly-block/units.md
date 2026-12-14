# Issue #79 readonly raw block: implementation units

Base: branch `issue/79-csi-mount-ownership` at this design's approval. [Spec](spec.md),
[design](design.md) and the revised
[ADR 0022](../../../adr/0022-read-only-raw-block-publications-use-a-second-read-only-ublk-device.md) are
approved together (decisions.md, at approval); no approval is inferred from implementation or tests.
This ublk split replaces the loop-era units (the user's decision of 2026-12-12 to abandon the loop
device).

As in #79's [units](../units.md): one fresh implementer per unit, then a test engineer adds the
unit's regression checks (each fails with its rule disabled), then fresh code and security reviewers
cover only the unit's new paths.

| Unit | Scope | Rules and contracts | Depends on |
|---|---|---|---|
| RB1 | Rust data plane: `run_readonly_device` with `attrs: UBLK_ATTR_READ_ONLY` and the write-refusing handler path, serving over an existing entry with no epoch/generation advance (`flaminio-io/ublk.rs`); the per-generation key-indexed read-only-frontend registry (a fixed per-attachment cap, 64) and stop-on-detach (`flaminio-node/engine.rs`); the shape-identical `/run` record (`devices.rs`); control-socket server verbs `attach-readonly` (identity-matched + key, idempotent per key), `readonly-device-info`, `detach-readonly` with validation and conditional teardown (`control.rs`, `runtime.rs`); Rust control tests | R3, R4, R6, R11; Contracts: control socket (server), `/run` record | none |
| RB2 | Go state: `readonly_device` field with the per-publication key, its `intent`/`created`/`clearing` sub-states (`intent` has the key, no identity), `validate`, `checkReadonlyDeviceSuccessor`; `owners_linux.go`/`owners_other.go`; decode fuzz | R7, R9, R10, R15; Contracts: owner record | none |
| RB3 | Go control client: `(ControlSocket).AttachReadonly`/`ReadonlyDeviceInfo`/`DetachReadonly`, `DeviceIdentity` reuse, `BLKROGET` helper, `checkReadonlyDevice` (pure) | R5; Contracts: control socket (client), Go seam | none (wire from design) |
| RB4 | Go node lifecycle: `node_readonly.go` (choose a ≥122-bit crypto-random key and record it, refusing a key already live for the volume; create, corroborate, resume by key, ready retry, clear); gate removal, `removePath` device step; `bindBlockPublication`/`verifyMounted` source | R1–R15 wiring; messages and codes | RB2, RB3 |
| RB5 | Root tests in the shipped image (two read-only publications of one volume) and `REQUIRED_TESTS`; lab step and manifest (static readOnly PV); upgrade notes, follow-ups, lab guide, performance plan, Makefile help; the replacement 79-RB-1 text the user applies to decisions.md | Tests, Lab, Docs | RB4, RB1 |

## What carries over from the loop-era units

- **RB2 from loop-era RB1:** the owner-record field, forward-only sub-states, strict decode and the
  decode fuzz target survive; the inner fields change to the per-publication key plus the #15-shaped
  device identity (boot, instance, attach generation, FirstEpoch, rdev, diskseq, size, block size).
  The residue store, `residueRecord`, its 256-per-node bound and `maxResidueRecords` are removed.
- **RB4 from loop-era RB3:** the create/corroborate/bind/record/resume/retry/clear flow survives,
  now keyed per publication; the loop seam, `openFree`/`clear` ioctls, the sweep, the in-process
  residue gauge and `ReadonlyResidue()`, and the `allClear` stacked-loop scan (old R13) are removed.
- **RB1 is new** (no Rust unit existed in the loop plan): the data plane now serves the device.

## Integration constraints

- Writable and filesystem requests behave as before; `allClear` and unstage gain no stacked scan.
- A record without `readonly_device` encodes byte for byte as before; schema stays 1. The
  `/run/flaminio/ublk` record grammar is unchanged (a readonly device records like a writable one),
  so there is no data-plane on-disk format or version change.
- Each readonly publication has its own durable key (written in the `intent` sub-state before the
  daemon is asked), so two publications of one volume that share the stage operation get two devices,
  and a crash-recovery retry is idempotent per key (no device leak). The daemon keys the frontend by
  (attachment identity, key).
- `attach-readonly` is identity-matched over the root-only socket against the live writable
  attachment, mints no token and makes no publish-time metadata round trip, and serves over the
  existing `entry.generation` without advancing the epoch or generation. The plugin opens the
  readonly device `O_RDONLY` only, binds only a device whose live identity matches its record, and
  tears one down only through the daemon's identity-matched conditional teardown.
- No `api/proto`, `api/gen`, `make proto`/`contracts`, metadata-RPC, replica-frame or store-format
  change; the steady-state writable I/O path gains no metadata round trip and no new lock.
- The read-only frontend adds no `flaminio-repl` state transition; the simulator is unchanged. If
  engine integration is found to need a repl rule, RB1 adds a simulator check and an injected bug
  (AGENTS.md); it is called out in the design's Risks as the one open safety judgment.
- No plaintext listener; nothing new is served over a socket but the root-only control socket.
- Open for the user (design Risks / spec Open questions): the authorization posture of
  `attach-readonly` (identity-matched, recommended, vs. a fresh capability handoff) and the ADR form
  of the #15 device-lifetime amendment (ADR 0022 carries it, recommended). Buffered-read coherence
  was settled 2026-12-12.
