# Issue #75 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design. "Point n" is one of its numbered points. The two
questions "For the user" there block no unit: option A of both needs only the texts of L and D.

| Unit | Scope | Rules | Needs |
|---|---|---|---|
| P | The contract: `meta.proto`, `api/gen`, `domain.QoS` in `Spec` and `CreateSpec`, `Options.QoS`, the Rust messages (points 2, 7) | S1, S5 | — |
| G | The gate: `qos.rs`, pure, with fake time | S1, S2, S4 | — |
| L | The lab flag, `make qos-check`, fakes, `docs/lab.md` (points 26–28) | S4, S5 | the command and flag below |
| M | The metadata service: create, switch, `GetVolume`'s check, `serve --qos`, `metactl create` (points 3–6, 8–10, 25) | S1, S5 | P |
| E | The engine: admission, release, timer, ends, `enforces_qos` (points 11–21) | S2–S5 | P, G |
| C | The CSI controller (points 23, 24) | S1, S5 | P, M |
| I | The interop test between Rust and Go | S1, S5 | P, M |
| D | ADR 0026 and the other docs | all | the rest, and the user's answers |

**The order:** P, G and L together. Then M and E. Then C and I. D is last. No two units that run together touch the same file.

## Files

- **P:** `api/proto/flaminio/meta/v1/meta.proto`, `api/gen/`; `meta/domain/qos.go`, `qos_test.go` (new), `domain.go`; `meta/service/auth.go` (the field
  `Options.QoS` only); `dataplane/crates/flaminio-metaclient/src/pb.rs`. New fields break Rust literals without `..Default::default()`: P mends those, and nothing
  else, in `flaminio-metaclient/src/lib.rs`, `tests/{budget,initialization_contract,interop}.rs`; `flaminio-node/src/{engine,lookup}.rs`, `tests/engine.rs`;
  `flaminio-io/src/{runtime,test_support}.rs`, `src/ublk/native_handoff_tests.rs`.
- **G:** `dataplane/crates/flaminio-node/src/qos.rs` (new), `src/lib.rs` (`mod qos`, with `allow(dead_code)` until E).
- **L:** `scripts/guest/meta.sh`, `scripts/lab.sh`, `scripts/tools/meta-flags-test.sh`; `scripts/checks/qos-check.sh`, `scripts/tools/qos-check-test.sh`,
  `deploy/lab/qos-check.yaml` (new); `Makefile`, `docs/lab.md`.
- **M:** `meta/service/service.go`, `create.go`, `create_identity.go`, `check_create.go`, `auth.go` (the comment on `GetVolume`), `qos_test.go` (new);
  `meta/cmd/flaminio-meta/main.go`, `main_test.go`.
- **E:** `dataplane/crates/flaminio-node/src/engine.rs`, `lookup.rs`, `lib.rs` (the `allow` goes), `tests/engine.rs` (the `mod` line), `tests/engine/qos.rs` (new);
  `dataplane/crates/flaminio-io/src/runtime.rs`.
- **C:** `control/csi/controller.go`, `controller_qos_test.go` (new).
- **I:** `dataplane/crates/flaminio-metaclient/tests/interop.rs`, `meta/testdata/meta-interop/main.go`, `scripts/dev/meta-interop.sh`.
- **D:** `docs/adr/0026-per-volume-limits-act-before-the-replication-state-machine.md` (new), `docs/adr/README.md`, `docs/ARCHITECTURE.md`, `docs/followups.md`,
  `README.md`.

## Contracts

**Messages** (P): the design's `QosPolicy` (`iops` 1, `bytes_per_second` 2, `burst_iops` 3, `burst_bytes` 4, all `uint64`), and:

```proto
QosPolicy qos = 40;       // Volume, CreateVolumeRequest; unset or all zeros: unlimited
bool enforces_qos = 40;   // GetVolumeRequest: the caller is a data plane that enforces qos
```

In Rust: `pb::QosPolicy { iops, bytes_per_second, burst_iops, burst_bytes }`, `Volume.qos` and `CreateVolumeRequest.qos: Option<QosPolicy>`,
`GetVolumeRequest.enforces_qos: bool`.

**Domain** (P; M):

```go
type QoS struct { // JSON names as in the proto, each omitempty; comparable
	IOPS, BytesPerSecond, BurstIOPS, BurstBytes uint64
}
func (q QoS) Limited() bool   // a rate is nonzero
func (q QoS) Validate() error // wraps ErrInvalid: "qos: <rule>"
```

`Spec.QoS QoS`; `CreateSpec.QoS QoS` with `json:"qos,omitzero"`. `CreateSpecFrom` copies it, `CreateSpec.Validate` checks it. `ScalarEqual` does not change.
`Options.QoS bool`: new limited creates are allowed.

**The rule,** the same in Go and Rust. The first that fails is the text:

| Fails when | `<rule>` |
|---|---|
| `iops = 0` and `burst_iops ≠ 0` | `burst_iops needs iops` |
| `bytes_per_second = 0` and `burst_bytes ≠ 0` | `burst_bytes needs bytes_per_second` |
| `0 < bytes_per_second < 1048576` | `bytes_per_second must be 0 or at least 1048576` |
| `0 < burst_bytes < 1048576` | `burst_bytes must be 0 or at least 1048576` |

**The gate** (G; E). Times are the engine's microseconds:

```rust
pub(crate) struct Policy { pub iops: u64, pub bytes_per_second: u64, pub burst_iops: u64, pub burst_bytes: u64 }
impl Policy {
    pub fn check(&self) -> Result<(), &'static str>; // the rule's text
    pub fn limited(&self) -> bool;
}
impl<T> Gate<T> {
    pub fn new(policy: &Policy, now: u64) -> Self;               // of a checked, limited policy; empty buckets
    pub fn covers(&mut self, now: u64, bytes: u64) -> bool;      // never debits; false while a request is held
    pub fn take(&mut self, now: u64, bytes: u64);                // debits a covered cost
    pub fn offer(&mut self, now: u64, bytes: u64, t: T) -> Option<T>; // None: held
    pub fn release(&mut self, now: u64) -> Option<T>;            // the head, if covered
    pub fn due(&mut self, now: u64) -> Option<u64>;              // when the head is covered, rounded up
    pub fn drain(&mut self) -> Vec<T>;                           // in arrival order
}
```

**The engine** (E, both sides): `Engine::qos_due(&self) -> Option<Instant>`, `Engine::take_qos_timer(&mut self) -> Option<Instant>`, and
`pub(crate) fn get_volume(id: &str) -> pb::GetVolumeRequest`, with `enforces_qos: true`, for the four reads of point 17.

**Errors:**

| Where | Case | Answer |
|---|---|---|
| `CreateVolume`, `CheckCreateVolume` | an invalid policy | `InvalidArgument`, `qos: <rule>` |
| `CreateVolume` | the switch is off, and nothing has that id | `FailedPrecondition`, `qos: limits are off on this metadata service` |
| `CreateVolume`, `CheckCreateVolume` | the volume has another policy | `AlreadyExists`, with the text of any other difference |
| `GetVolume` | limited, the caller is `io`, `enforces_qos` unset | `FailedPrecondition`, `volume <id> has a QoS policy and this data plane does not enforce it` |
| CSI | a bad parameter | `InvalidArgument`, `parameter <name>=<value in quotes>: <error>` |
| CSI | the switch is off | `ResourceExhausted`, the service's text (today's mapping) |
| CSI | `OK`, another policy, no target | deletes, then `FailedPrecondition`, `the metadata service did not store the QoS policy of <id>; the volume was deleted: upgrade every instance first`; if the delete fails, its error |
| CSI | `OK`, another policy, a target | deletes nothing: `AlreadyExists`, `volume <id> exists with another QoS policy` |
| CSI | another policy after `CheckCreateVolume` | the same `AlreadyExists` |
| `metactl create` | the answer lacks the policy | prints the volume, exit 1: `volume <id> was created without its QoS policy (an older metadata instance): delete it and upgrade every instance` |
| attach | an unusable policy | `AttachFailed`, `unusable QoS policy: <rule>` |

**Commands** (M writes them; L, I):
- `flaminio-meta create <volume> <size> …` takes a ninth optional argument, `IOPS,BYTES_PER_SECOND,BURST_IOPS,BURST_BYTES`: four decimal numbers, or it
  refuses before any call. `create` and `get` print `volume.qos` with 64-bit numbers as strings.
- `flaminio-meta serve --qos`, off by default. Usage: `allow new volumes with QoS limits; only once every metadata instance and data plane runs this
  version: an older one cannot serve them, so delete them before any rollback`.
- `make meta-flags [VOLUME_EXPANSION=0|1] [QOS=0|1] [VM=…]`, at least one of the two. `CSI_TEST_NODES="N1 N2" make qos-check`.

**StorageClass** (C; L): `qosIops`, `qosBytesPerSecond`, `qosBurstIops`, `qosBurstBytes`. Decimal numbers without a suffix, default 0.

## Tests

The design's table holds, with these changes:
- **P:** `TestQoSValidate`, one case per row of the rule. `CreateSpec` with a policy round-trips. `DecodeCreateSpec` refuses a `qos` that has an unknown field, is
  invalid or is all zero. An unlimited spec encodes to the same bytes as before.
- **G:** the design's `qos.rs` tests, and `policy_check_matches_the_contract` with the rule's table.
- **M:** `TestCreateVolumeStoresQoS`, `TestGetVolumeQoSNeedsAnEnforcingDataPlane`, `TestGetVolumeQoSSwitchOff`, `TestCreateQoSArgument`, `TestCreateQoSNotStored` as
  designed. Changed or new:
  - `TestCreateVolumeQoSOff`: with the switch off, the same request for an existing limited volume is `OK` (the design had `AlreadyExists`), and another policy is
    `AlreadyExists`;
  - a create cut after its admission is finished with the switch off, with its policy;
  - `TestHeaderWritersKeepQoS`: the policy is the same after each writer of point 4 that a limited volume can reach;
  - a volume without a `CreateSpec` does not match a request with a policy, in both calls;
  - `TestServeQoS`, as `TestServeVolumeExpansion`.
- **E,** in `tests/engine/qos.rs`: the design's S2 to S4 cases and `a_refused_volume_read_fails_the_attach`. New:
  - held requests end on a store failure (`StoreFailed`) and on a clock quarantine (`ClockQuarantined`), and the engine then has no timer left;
  - two volumes: one waits for credit, the other is not delayed;
  - a fast read refused because another member is the better choice is charged once;
  - RF 2, limited, #47's judgement on: held writes give no sample and no judgement;
  - a volume that grew while attached keeps its buckets;
  - a maintenance target of a limited volume starts, with a policy it cannot use too;
  - each of the four reads sets `enforces_qos`.
  In `runtime.rs`: `drive` wakes at `qos_due`, and a `pump` on another thread with an earlier one signals it.
- **C:** `TestControllerQoS`, `TestControllerQoSMixedInstances` as designed, the retry after a lost answer included: on a current instance
  it is `AlreadyExists` and the volume stays. New: the retry on an older instance finds the volume with `OK`. Without a target it is deleted; with one, nothing is. An older instance that ignores `desired.qos` in `CheckCreateVolume` gives `AlreadyExists`, with no `DeleteVolume`.
  `metaFixture` has the switch off: the tests make a service of their own.
- **I:** volume `q` with `100,1048576,0,0`: refused to the Rust client without the flag, each field decoded with it. The fixture's `Options` get `QoS: true`.
- **L,** with fakes only. `meta-flags-test.sh`: each flag alone keeps the other, both together, none given, and `QOS=2` and `QOS='1 x'` refused before any remote call.
  `qos-check-test.sh`: the design's cases of the probe and its trap, and an unset `CSI_TEST_NODES` refused with nothing changed.

**What `docs/lab.md` says** (L), in a section "Volume limits (#75)" after "Growing volumes (#70)":
- the parameters and their rule, the two rollouts, and the rollback in the design's order (an older instance cannot serve limited volumes);
- the longest wait, and no `kernel.hung_task_panic=1` on a node that may attach a limited volume;
- `qosIops` of 100 or more for a filesystem, and why; a slow unmount holds up the node's other volumes (both questions, option A);
- below about 7 IOPS slow replicas are not found (point 20);
- the check has not run.

**What D changes:** `docs/ARCHITECTURE.md` says "StorageClass or PVC annotation", and the annotation is not read. `docs/followups.md` gets a row for #75, with the steps that
stay open and, if the user agrees, a lock per volume in the node plugin.

**Proof:** P, M and C `make test race lint`; P and I also `make contracts`; G and E `make test lint`; L `make lint`; all of it `make lint test race hygiene contracts`.
`flaminio-repl`, the store and unsafe code do not change, so `sim`, `crash-test` and `miri` show nothing new. Owed, not run: point 28.
