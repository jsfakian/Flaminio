# Issue #70 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design. "Point n" is one of its numbered points. The two
questions "For the user" there are answered at its end (A; #90's rule, with the flag off outside the lab). No unit builds question 2's option B.

| Unit | Scope | Rules | Needs |
|---|---|---|---|
| P | The RPC: `meta.proto`, `api/gen`, the administrator case and `Options.VolumeExpansion` in `meta/service/auth.go`, `auth_test.go` | S2, S4 | — |
| M | The metadata service: growth steps, placement, charge, the serve flag, the `expand` command (points 1–12) | S1–S4, S8 | P |
| C | CSI controller, the plugin's capability, resizer, RBAC, StorageClass (points 5, 26, 27) | S1, S4, S8, S9 | P |
| N | CSI node: `NodeExpandVolume`, `resize2fs`, the root test (points 21–25) | S7–S9 | — |
| R | `flaminio-repl`: attached chunks only, completion by operation, growth in the models and the simulator (points 13, 14, 20) | S5, S6, S8 | — |
| S | `flaminio-node`, the replica: known size, recovery, slots (points 15–17) | S5, S6, S8 | — |
| E | `flaminio-node`, the engine: refresh, `Attached` without local slots, attach after a growth (points 14, 18) | S5, S6, S8 | R, S |
| L | Lab flags, `make csi-expand`, fakes, `docs/lab.md` (points 28–31) | S9 | the command and flag below |
| D | ADR 0025 and the other docs | S9 | the rest, and the user's answers |

**At the same time:** P first, as it is small. N, R, S and L need nothing from it and can start with it. After P: M and C. After R and S: E. D is
last. No two units that run together touch the same file.

## Files

- **P:** `api/proto/flaminio/meta/v1/meta.proto`, `api/gen/`, `meta/service/auth.go`, `meta/service/auth_test.go`. Until M, the method answers `Unimplemented`.
- **M:** `meta/service/expand.go`, `expand_test.go` (new); `create_identity.go`, `capacity.go` (shared placement and charge, no change of behaviour
  for creates); `meta/cmd/flaminio-meta/main.go`, `main_test.go`.
- **C:** `control/csi/controller.go`, `meta.go`, `csi_test.go`; `controller_expand_test.go` (new); `deploy/csi/driver.yaml`, `rbac.yaml`.
- **N:** `control/csi/node_expand.go`, `node_expand_test.go` (new); `node.go` (capability, RPC), `node_lifecycle.go` (`lifecycleOps`), `mount_native.go`,
  `mount_linux.go`, `mount_other.go` and their tests; `scripts/dev/csi-mount-test.sh`.
- **R:** `dataplane/crates/flaminio-repl/src/target.rs`, `replica.rs`, `meta.rs`, `sim/mod.rs`, `sim/identity.rs`, `sim/tests.rs`; `docs/replication-protocol.md` (the
  attached size, the known size, completion by operation, the table of broken rules).
- **S:** `dataplane/crates/flaminio-node/src/replica/mod.rs`, `replica/tests.rs`; `docs/format/on-disk-format-v1.md` (`volume_size`: the size when the chunk was
  created).
- **E:** `dataplane/crates/flaminio-node/src/engine.rs`, `tests/engine.rs`.
- **L:** `scripts/guest/meta.sh`, `scripts/lab.sh`, `scripts/checks/csi-expand.sh`, `scripts/tools/csi-expand-test.sh`, `scripts/tools/meta-flags-test.sh`,
  `deploy/lab/csi-expand-block.yaml` (new but for the first two), `Makefile`, `docs/lab.md`.
- **D:** `docs/adr/0025-volumes-grow-offline-in-committed-steps.md`, `docs/adr/README.md`, `README.md`, `docs/ARCHITECTURE.md`, `docs/followups.md`.

## Contracts

**RPC** (P writes it; M, C):

```proto
// Grows a volume to at least size_bytes by whole chunks; never shrinks. Caller: an administrator.
rpc ExpandVolume(ExpandVolumeRequest) returns (ExpandVolumeResponse);
message ExpandVolumeRequest { string id = 1; uint64 size_bytes = 2; }
message ExpandVolumeResponse { Volume volume = 1; }
```

| Case, in this order | Code |
|---|---|
| the flag is off: `volume expansion is off: run flaminio-meta serve with --volume-expansion` | `FailedPrecondition` |
| bad id, or size 0 | `InvalidArgument` |
| identity mode not ACTIVE | `FailedPrecondition` |
| no such volume, or one being created or deleted | `NotFound` |
| already large enough: the volume, no write | OK |
| no recorded first epoch: `volume V has no recorded first epoch: it cannot grow yet` (question 1, option A) | `FailedPrecondition` |
| the new size fails `AdmitIdentity` | `InvalidArgument` |
| no placement; no room | `FailedPrecondition`; `ResourceExhausted` |
| 32 lost races for one step | `Aborted` |

Steps already committed stay in every case.

**Command and flag** (M writes them; L): `flaminio-meta [--server host:7400] expand <volume> <size>` prints the volume as `get` does. `flaminio-meta serve
--volume-expansion`, off by default, with the usage text of the design. `make meta-flags VOLUME_EXPANSION=0|1 [VM=…]`.

**CSI client** (C): `(*Meta).ExpandVolume(ctx context.Context, id string, size uint64) (*metav1.Volume, error)`.

**Node primitives** (N), in `lifecycleOps`, with fakes:

```go
heldDeviceSize(pin *devicePin, expected DeviceIdentity) (uint64, error)
growHeldExt4(ctx context.Context, s *qualifiedSession, pin *devicePin, expected DeviceIdentity) error
```

`growHeldExt4` runs `/usr/sbin/resize2fs -- /proc/self/fd/3` with the device as its only inherited file, and checks the device before and after.
A nonzero exit is `Internal`, with at most 4 KiB of output. Its version line on stderr is no failure.

**Core** (R writes them; E): `Target::apply_view` ignores chunks past those attached. `MetaReply` and `VolumeMeta` do not change.

**Replica** (S writes it; E): `grant_finished` answers `BootstrapAction::Refused { reason: "slots" }`, before any cleanup, fence or creation.

## Tests

The design's table holds, with these changes:
- **M:** `TestExpandLegacy` checks the refusal (question 1, A). `TestExpandChargesQuota` is #73's. New: suffix records name exact stores, all pending, one
  operation per step; the replica gate moves with each step; a grant opened before a step does not finish after it; `CreateSpec` is
  unchanged and a repeated create answers as in point 9; failed, unreported and unledgered nodes get nothing; a paged volume does not grow; the
  largest step stays in the transaction's bounds.
- **C:** a size between #90's bound and #80's is `OutOfRange`; the manifest has the resizer and its RBAC.
- **N:** a block request whose `volume_path` is a device path; a stage that lost its mount; two stages, with the root test
  `TestRootGrowsMountedExt4OnLoops` in `REQUIRED_TESTS`, which grows one and leaves the other.
- **R:** `drop_grown_view` and `mix_initial_operations` are each caught by a check of its own, on its own failure line. A growth before the first
  attach, and two growths between two attaches, are earned. Existing seeds give the same runs.
- **S:** a grown volume recovers after a restart; a full replica refuses with its fence, chunks and size unchanged; an earlier volume's copies count as
  free slots; a stale larger Hello gets `Stale`. The full replica is tested through `begin_remote_hello` and `begin_local_hello`, not the tests' `hello()`.
- **E:** a prefix ISR change that comes with a grown view is adopted; with the target's own node full, `Attached` still comes. `a_suffix_chunk_without_a_slot_waits`
  checks #90's rule: the chunk waits until every initial copy is earned (question 2).
- **L:** the design's cases of the flag and of the probes, with fakes only.

**Proof:** M and P `make test race contracts`; C and N `make test race lint`; R `make test sim`; S and E `make test`; L `make lint`; all of it `make lint test race
hygiene contracts sim`. Owed, not run: point 31.
