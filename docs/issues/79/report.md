# Issue #79: plan and implementation report

## Review rounds

### Design R1 — reviewed 2868b319b8d24e934af916f9d9cc00a9464a8f1d

Reviewers: **review79_code_r1** (design-code) and **review79_sec_r1** (design-security),
fresh independent reviews. Nine distinct findings after merging overlap; code independently
confirmed the device-reuse and detach races as High while security rated device reuse Critical.
The findings below record the supplied reviewer evidence, not a claim that runtime tests ran.

| ID | Severity | Finding/evidence at reviewed revision | Change addressing it |
|---|---|---|---|
| R1-S1 | Critical | Design83–90 checked only new stage path; active raw stage A then filesystem B could mkfs unrecognized raw data. | Scan all volume/device records/effects before probe; retain incarnation access/format profile beyond path retirement; reject raw/fs/other-stage conflict with zero probe/format. |
| R1-S2 | Critical (code High) | Design39–42/83–87 learned diskseq from a path opened after V could die and W reuse it. | #15 shared authoritative device-info/open/device-info binds expected FirstEpoch/boot/instance/generation/rdev/diskseq from daemon-held fd; pin expected object, fail closed on old profile. |
| R1-S3 | High | Design118–121/144–146 retained detach V by name; replacement between client status and daemon execution could be detached. | #15 conditional detach compares entire expected lifetime under registry/entry locks before routing captured generation; stale replacement untouched; no legacy retry fallback. |
| R1-S4 | Medium | Native unmount on a held mount-root FD was not a Linux6.6 successful ordinary cleanup procedure. | Close all mounted-root refs; trusted pinned-parent/basename umount2 with UMOUNT_NOFOLLOW under serialized cooperative namespace ownership, no lazy/force; busy/unknown refuses and real success is required. |
| R1-S5 | Medium | Crash after unlink before record removal allowed identical dev/inode/type ABA and foreign-leaf deletion on retry. | Unlink only with continuous original created-leaf fd witness; after interruption preserve any existing leaf, even identical inode. Test same-number/new-lifetime replacement. |
| R1-S6 | Medium | No durable format-start checkpoint: pre-signature mkfs crash could look blank and trigger another format. | Fsync profile format-start before tool and finish after success; uncertain started marker survives cleanup, always manual maintenance instead of reformat. Test killed tool before signature. |
| R1-S7 | Medium | Go ID guard missed direct Rust control.rs82–103 daemon dispatch. | Require Rust grammar/arity validation before registry/engine for every volume-bearing command, shared Go/Rust vectors and direct-socket rejection tests. |
| R1-S8 | Medium | Effective readonly considered filesystem only; reader-only raw block plus Readonly=false could bypass unsupported-RO gate. | Derive effective readonly for both access types and map complete access-mode/Readonly/flag matrix to fail-closed block gate. |
| R1-C3 | Medium | tmpfs/loop bind tests did not exercise shipped blkid/mkfs.ext4/mount inherited-FD operands and native full cleanup. | Built CSI-image disposable ext4-loop lifecycle with exact image/kernel/tool versions, actual FD probe/format/stage/publish/writes/native unpublish/unstage/loop cleanup and error cases. |

Shared root cause fixed once in **#15 commit 8af7aeb** (parent 48b0ae1):
`docs/issues/15/device-lifetime-contract.md`, spec/design consistency and historical-decision
amendment. That is an unimplemented, unapproved dependency; #79's baseline does not already
supply it. Next review must inspect that cross-issue delta as well as #79's R1 diff.

R1 edits revise spec/design/Proposed ADR coherently and record draft choices in decisions.md.
Documentation validation: diff whitespace check, line-budget check and review of the shared
protocol/spec/design references. No source implementation, runtime/kernel/CSI-image/real mount
or lab tests were run; their test cases are future implementation requirements.

**Status:** addressed in draft, awaiting fresh incremental correctness/security review. This is
not an all-clear or approval. Raw-block readonly mechanism/support, shipped-kernel/tool behavior
and cooperative namespace ownership remain explicit release gates; no risk is accepted here.

### Design R2 — reviewed 31bab4a2f5c3146790fec524e9368be0b540aa1e

Actual reviewers: **review79_code_r2** (incremental design-code) and **review79_sec_r2**
(incremental design-security), dependency #15 reviewed at8af7aeb. Durable supplied input:
`docs/issues/review-inputs/79-round-2.json` in the main checkout. Three distinct pending findings:

| ID | Severity | Supplied finding | Draft correction |
|---|---|---|---|
| Review79-R2-C1 | High | design54–61/71–74/89–90: absent local profile/FirstEpoch cannot prove first initialization across nodes/state loss. | Permanent per-incarnation use authority created atomically with explicit new-volume profile; private initialization admission, one-time Started CAS, auth/model-mutant tests and exact #76/#80 integration in initialization-contract.md. Unknown/raw/import/legacy never grants format. |
| Review79-R2-C2 | Medium | design114–123: ordinary pathname umount depends on unspecified namespace cooperation. | kubelet-cleanup-contract.md pins verified v1.35.0 executor/wildcard conflicts, block reference removal and post-RPC parent cleanup; exact paths, deployment admission/RBAC/profile checks and successful cleanup/concurrent/deadline tests replace the vague gate. |
| Review79-R2-S3 | Medium | design54–57/89–90: device() can attach before reservation, losing durable cleanup intent. | Fsync reserved_unbound operation before every node attach/init mutation, fsync epoch then op-bound daemon attach and #15 tuple bind; explicit absent/starting/lost reply/fsync/crash handling, no volume-name adoption. |

Updated intent/spec/design/Proposed ADR and decisions coherently; two exact appendices carry the
new contracts. #15 remains unchanged. Read code: create/Attach and per-method auth, CSI controller
creation/placement, daemon dispatch and engine attach entry; official Kubernetes v1.35.0 source
links and the inspected functions are recorded in the cleanup appendix. Source inspection proves
that tagged ordering, not arbitrary vendor kubelet/runtime behavior.

Validation: documentation diff whitespace, line budgets, local links and cross-contract inspection.
No source changes, runtime/model/admission/image/kernel tests or lab execution. Planned tests are
requirements, not successful results. **Status: addressed in draft; fresh correctness/security review
required.** No all-clear/approval or accepted risk; raw-block readonly remains a separate open gate.

### Design R3 — reviewed 4164f6390074a643fe2232aa9a3a8caf18d975ea

Actual fresh reviewers: **r79c3** (design-code) and **r79s3** (design-security). Both confirmed
all three R2 findings resolved. Reviewed dependencies: #15 at8af7aeb, #76 at9642649, #80 at8a92832.
The three new findings and their supplied evidence are distinct from that prior resolution:

| ID | Severity | Supplied finding/evidence | Draft correction |
|---|---|---|---|
| Review79-R3-C1 | High | initialization-contract163–165 required no public init attachment without an explicit caught gate-bypass mutant/independent assertion. | Named bypass_public_init_admission mutant, independent issuance/start/exposure history oracle and exact service/CSI/daemon replay; ordinary credentials during Started violate immediately even if downstream checks refuse. |
| Review79-R3-C2 | Medium | initialization-contract143 required authority_revision locally but no RPC supplied it. | Remove the unused local field; retain actual RPC operation/epoch and process nonce, server-internal revision CAS unchanged. |
| Review79-R3-S3 | High | initialization-contract71–75/133–136 allowed absent Reserved attach at the old epoch after daemon restart, without durable ran_epochs/local replica proof. | Required Proposed #83 handoff5a2fcd8 binds epoch/FLCT/purpose to daemon nonce; first Reserve persists nonce after new-epoch CAS, same-nonce recovery only; changed nonce refuses/manual recovery. Same-daemon plugin restart still recovers exact operation. |

Updated spec/design/initialization appendix/Proposed ADR/choices. #83's exact FLCH134, field tags
and purpose rules are composed without changing FLCT/FLCI; #15 lifetime ABI remains unchanged.
No other issue files changed. Validation: whitespace, spec/design budgets, local/dependency links
and cross-contract field/nonce/retry inspection. No implementation/runtime/model/lab tests ran.
**Status: addressed in draft, awaiting fresh correctness/security review.** No approval/all-clear;
raw-block readonly and implementation/conformance remain open.

### Plan review round 4 — 52f7a966fa29cbea967d9252880636a328bd0b26

Scope: correctness against code and security of the draft plan; no runtime implementation.
Reviewers: r79c4 (incremental design-code), r79s4 (incremental design-security).

No comments from the requested review scopes, including Nits.

Changes/resolution: Both fresh reviewers confirmed all three R3 findings resolved: independent public-init issuance/exposure oracle/caught gate-bypass mutant, removed unsourced local authority_revision retaining server CAS, and mandatory #83 signed process handoff/same-daemon nonce binding with changed-daemon old-epoch refusal. Checked affected schemas/retries/credentials and dependencies; zero comments including Nits. No implementation/runtime/lab tests or approval inferred.

Status: clear. Approval remains separate; no approval is inferred.

### Implementation code and security loops — final state

Every unit's code and security loop ended clear; per-round detail and checkpoints are under
"Implementation progress". U5a 4 rounds, U5b 2, U5c 2, U6a 2, U6b 5 rounds plus one
record-only round the user approved past the limit, U7a 3, U7b 2. No finding Low or worse is
open. Accepted, recorded: 79-U5c-1 (a FreshFs volume with nonzero first or last MiB is refused,
not formatted), 79-U7b-R1-7 and R1-8 (Nits), and the design deviation 79-U7b-4 (node-state
directory under the Bidirectional kubelet-root mount, not a separate hostPath), which awaits the
human's sign-off.

## Implementation progress

The approved plan is being implemented in the ordered units in [units.md](units.md).
The implementation base is merged main `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935`
(PR #110). The completed design reviews above cover planning documents only; they do
not establish implementation review coverage.

### U1 — additive API and permanent-use model

Source commit: `fc967ac7659ebd35f0dda433562c8b0499a3769b`. Adds the metadata API,
handwritten Rust protobuf mirror, pure Go/Rust planners and simulator adapter. Existing
runtime constructors supply Unknown/None defaults. Live header/service authority is
deferred to U3, together with transaction authorization and all ordinary issuance gates.

Independent model, event-history, mutant and cross-language contract tests passed.
The U1 reviews at the frozen checkpoint completed; later integration findings are tracked
below. No runtime conformance,
CSI image, mount, shared-lab or full-issue clearance is claimed.

### U1 initial checks

The implementer reports PASS for `make proto fmt build lint`, workspace/all-target Rust
checking, Go domain/service/CSI tests and the affected Rust packages. The initial Rust
replication run passed 164 tests with 30 opt-in tests ignored. Affected socket tests passed
under approved escalation after the sandbox denied socket creation. Kernel/mount opt-in
tests were not run for this unit.

### U1 independent test pass

The test engineer froze these changes after all tools completed:

- Go domain tests and race checks passed, including five new top-level tests and 156 shared
  planner cases. The fixture has 15 creation cases and 156 planner rows (28 accepted,
  128 refused), covering modes, targets, missing history, transitions, replays, snapshots,
  CAS, bindings and bounds.
- Affected Rust package tests and all-target clippy with warnings denied passed. Three
  existing service-dependent interop tests remained opt-in/ignored.
- `make sim` passed all 20,000 seeds, 202 unit tests and 3 integration tests. Independent
  event-history oracles caught `regrant_fresh_fs`, `reuse_start` and
  `bypass_public_init_admission`. The Started bypass is detected at ordinary credential
  issuance, before the independent engine gate; a stale CAS plan emits no issuance.
- Fixture regeneration into `/tmp` compared byte-for-byte; formatting and whitespace
  checks passed. `make contracts` and the complete lint target also passed after the test commit; regeneration left the tree clean.

The test engineer reported no production defect and changed production code only to declare
the simulator's test module. These are U1 model/contract results, not U2–U7 or lab evidence.

### Implementation review checkpoints

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U1 | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `db5e997e5948999b8e33368bdf3f35029a655652` | exact U1 partition below | complete; I1/I2 resolved in U3a below |
| U1 | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `db5e997e5948999b8e33368bdf3f35029a655652` | exact U1 partition below | complete; I1/I2 resolved in U3a below |

Generated protobuf files and generated vector data are verified through regeneration and
cross-language replay, rather than manual review. Their handwritten schema, generator,
consumers and independent expectations remain in the manual review scope.

### U1 implementation review, round 1

Fresh reviewers `review_79_u1_code_r1` (code) and `review_79_u1_sec_r1` (security)
completed the exact base/head above at high effort. Both returned zero findings, including
Nits. Built-in review Skill tools were unavailable; both explicitly performed the manual
equivalent and did not claim those tools ran. Both verified the independent effect/history
oracle and all three caught mutants. No earlier design-review coverage was reused.

The code reviewer investigated and withdrew a proposed ReadyFs history/create-profile
restriction: it did not demonstrate a reachable incorrect planner result, and immutable
desired profile alone cannot identify nonfresh import/restore provenance. No additional
restriction, accepted risk or protocol change resulted. U3 still must integrate the existing
immutable-identity and nonfresh-origin contract in real Header/Create persistence.

The 21 exact manually covered paths for both completed focuses are:

```text
Makefile
api/proto/flaminio/meta/v1/meta.proto
dataplane/crates/flaminio-io/src/runtime.rs
dataplane/crates/flaminio-io/src/test_support.rs
dataplane/crates/flaminio-metaclient/src/pb.rs
dataplane/crates/flaminio-metaclient/tests/initialization_contract.rs
dataplane/crates/flaminio-node/src/engine.rs
dataplane/crates/flaminio-node/tests/engine.rs
dataplane/crates/flaminio-repl/examples/initialization_vectors.rs
dataplane/crates/flaminio-repl/src/initialization.rs
dataplane/crates/flaminio-repl/src/lib.rs
dataplane/crates/flaminio-repl/src/sim/initialization.rs
dataplane/crates/flaminio-repl/src/sim/initialization_tests.rs
dataplane/crates/flaminio-repl/src/sim/mod.rs
dataplane/crates/flaminio-repl/tests/initialization.rs
dataplane/crates/flaminio-repl/tests/support/initialization_vectors.rs
docs/issues/79/decisions.md
docs/issues/79/units.md
meta/domain/initialization_contract_test.go
meta/domain/use_authority.go
meta/domain/use_authority_test.go
```

Generated exclusions verified by regeneration/replay:

```text
api/gen/go/flaminio/meta/v1/meta.pb.go
api/gen/go/flaminio/meta/v1/meta_grpc.pb.go
meta/testdata/initialization-v1.json
```

`docs/issues/79/report.md` is review/checkpoint evidence transcription. Later source/test
changes use these completed per-path checkpoints; unchanged U1 coverage carries forward.
U2 and later units remain unreviewed and pending; there is no full-issue clearance.

### Integration finding from U3 preparation — 79-U3-I1 (Medium; resolved in U3a)

After the completed U1 review, the U3 implementer's read-only integration preparation
identified a concrete valid case missing from the pure model: `InitialUse(Ext4, Imported)`
correctly returns effective Unknown, but snapshot validation rejects immutable desired
CreateProfile=Ext4 with that effective state. Desired Raw/nonnew Unknown is also rejected.
The simulator currently normalizes create identity to the effective profile, masking the
distinction. This differs from the withdrawn ReadyFs-history restriction above: it prevents
the required nonfresh state from validating before any sealing or initialization permission.

The existing approved contract requires preserving desired identity while effective Unknown
can seal once to Raw or recognized ReadyFs, without formatting. U3a will correct the Go/Rust
validators and simulator constructor and add independent regression/vector coverage. Fresh
initialization still requires explicit Ext4 identity and FreshFs authority. U1's exact completed
coverage remains recorded, but this integration finding is open; affected paths will get only
their checkpoint-to-fix review delta. No full model/integration clearance is claimed meanwhile.

U3 is split into offline model/shared-budget work (U3a) and complete live metadata activation
(U3b). A fresh implementer owns each subunit. Header/Create authority, all new transaction/auth
paths and every ordinary issuance gate must activate together in U3b; splitting reviews into
path partitions does not permit partial live activation.

### Integration finding from U3 preparation — 79-U3-I2 (Medium; resolved in U3a)

The normal-state Prepare planner currently advances the epoch even for the current target.
That would depose an existing target on a repeated ControllerPublish. Branching only on a
prior FreshFs read is insufficient: initialization and normal attachment can complete between
that read and Prepare. U3a will preserve the epoch for all admitted same-target Prepare calls,
including an Unknown sealing CAS, while retaining zero credentials, mode checks, existing
initialization transfer restrictions and different-target checked epoch advancement.
Ordinary Attach's fresh-start semantics remain unchanged. This finding is open pending
regressions and incremental review of the affected U1 model paths.

### U2 — signed initialization tickets and authenticated parsing

Source `7c22a29877d88a52b72207d0329e806908ef8a09`; independent tests/interop wiring
`5918dd0d8c9a4aa3bba06d09a5075474917b15f5`. Exact Go/Rust FLCI codecs and opaque
Rust claim proof enforce the frozen format and bounds. Existing purpose-2 FLCH support is
reused unchanged. No live metadata, daemon or CSI authority is enabled by U2.

Go normal/race tests, Rust 15 unit + 4 new integration + 8 session tests, all-target clippy
and formatting passed. Actual Go issuance replay passed all 127 independently named Rust
cases: 109 tickets (7 accepted, 102 refused) and 18 handoffs (1 accepted, 17 refused).
Authenticated negatives include 39 re-signed malformed bodies and 54 re-signed body prefixes.
Fuzz regression checks passed 5/5, including exact semantic checks for all 12 unsigned
initialization seeds (2 valid, 10 refused). No credentials or new dependencies are committed.
The root's complete lint target passed after the test commit.

Fresh high-effort reviewers `review_79_u2_code_r1` and `review_79_u2_sec_r1` both completed
with zero findings, including Nits. Built-in Skill tools were unavailable; both recorded the
manual equivalent. Completed U1 coverage was carried forward. The U2 Makefile extension was
reviewed only from its existing U1 checkpoint; the pending U3 working documents were excluded.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U2 new handwritten scope | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | exact partition below | complete; clear; none open |
| U2 new handwritten scope | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | exact partition below | complete; clear; none open |
| U1 Makefile extension only | code | `db5e997e5948999b8e33368bdf3f35029a655652` | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | exact partition below | complete; clear; none open |
| U1 Makefile extension only | security | `db5e997e5948999b8e33368bdf3f35029a655652` | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | exact partition below | complete; clear; none open |

U2 new handwritten scope exact paths:

```text
dataplane/crates/flaminio-net/src/initialization.rs
dataplane/crates/flaminio-net/src/lib.rs
dataplane/crates/flaminio-net/tests/initialization.rs
dataplane/fuzz/Cargo.toml
dataplane/fuzz/fuzz_targets/initialization_ticket.rs
dataplane/fuzz/regressions/initialization_ticket/empty
dataplane/fuzz/regressions/initialization_ticket/seed-bad-id
dataplane/fuzz/regressions/initialization_ticket/seed-bad-profile
dataplane/fuzz/regressions/initialization_ticket/seed-bad-uuid-variant
dataplane/fuzz/regressions/initialization_ticket/seed-bad-uuid-version
dataplane/fuzz/regressions/initialization_ticket/seed-bad-version
dataplane/fuzz/regressions/initialization_ticket/seed-equal-epochs
dataplane/fuzz/regressions/initialization_ticket/seed-max-ids
dataplane/fuzz/regressions/initialization_ticket/seed-trailing
dataplane/fuzz/regressions/initialization_ticket/seed-truncated
dataplane/fuzz/regressions/initialization_ticket/seed-valid
dataplane/fuzz/regressions/initialization_ticket/seed-zero-first
dataplane/fuzz/src/lib.rs
docs/ci.md
pkg/captoken/handoff_test.go
pkg/captoken/initialization.go
pkg/captoken/initialization_test.go
```

U1 Makefile extension only exact paths:

```text
Makefile
```

There are no generated exclusions in U2; unsigned corpus bytes are in the manual scope.
These per-path checkpoints supersede U1's Makefile checkpoint only for that changed path.
U1's unchanged model coverage and the later open U3 integration findings remain separate.

### Contract gate finding — 79-U2-G1 (Medium; resolved)

The full `make contracts` run failed in the unchanged
`native_handoff_fixture_cancels_idle_sessions_writers_and_metadata` quarantine assertion.
Read-only investigation proved a fixture ordering gap: it publishes a guard-entry counter
before the guard samples/quarantines, while the main test waits only for that entry count.
Sequentially consistent atomics do not order the guard's subsequent work before the main
health check. The nonblocking callback check also accepts Empty and could miss a late callback.

All 11 narrow reruns passed, but they do not repair the proven race. A fresh implementer is
correcting only `dataplane/crates/flaminio-io/src/ublk/native_handoff_tests.rs`, using actual
worker/callback completion before the existing quarantine and no-late-callback assertions.
No production clock/admission change is indicated. The auxiliary fix received its own fresh,
exact-path code/security review; U2 codec coverage is retained. The completed correction
and gate results follow.

### Auxiliary fixture correction and review

Correction commit: `9d2a94871d7034bb793521163bd1a7ebf1602480`, 9 added/5 removed lines
in `dataplane/crates/flaminio-io/src/ublk/native_handoff_tests.rs`. The fixture now requires
callback-channel disconnection before observing guard completion/quarantine; a callback or
bounded timeout fails. It preserves both fallback branches and all semantic assertions.
No production code, clock behavior, credential/model semantics or timeout duration changed.

Focused `make clock-interop` passed 2/2; required `make lint test` passed, including full
Rust/Go suites and five fuzz checks. The complete root `make contracts` rerun passed at this
commit, including regenerated code/vectors, maximum metadata views, native handoff replay,
strengthened cancellation checks and the new 127-case initialization interop.

Fresh reviewers `review_79_aux_code_r1` and `review_79_aux_sec_r1` both returned clear with
zero findings/Nits and closed 79-U2-G1. Both explicitly recorded the manual fallback for
unavailable built-in Skill tools. Their exact first-coverage range is the issue base to the
fix head for the single path below; that file was unchanged from the issue base through
`5918dd0d8c9a4aa3bba06d09a5075474917b15f5`, so this does not repeat a prior-issue audit.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| Auxiliary fixture | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `9d2a94871d7034bb793521163bd1a7ebf1602480` | `dataplane/crates/flaminio-io/src/ublk/native_handoff_tests.rs` | complete; clear; G1 resolved |
| Auxiliary fixture | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `9d2a94871d7034bb793521163bd1a7ebf1602480` | same exact single path | complete; clear; G1 resolved |

U2 and its auxiliary gate correction are complete. U3a next addresses the separate open
79-U3-I1/I2 model integrations and shared bounds. U3's pending decision/units documentation
and current architecture profile update remain explicit new U3 review scope.

### U3a — offline model integration and shared bounds: complete

Source `ef6042245265e85a9a05fb2ab9ab572e08ca6208`; independent tests
`f329a7b2a66f8e82783db4ae3624b4a80160f011`. Both integration findings are resolved:
nonfresh desired identity survives effective Unknown/sealing; same-target Prepare validates
mode and preserves epoch, including Unknown-only sealing and epoch MAX. Ordinary Attach
still advances, and private initialization transfers still refuse.

The shared profile uses B=3072 under the unchanged 4 MiB limit, with RF 1–5 caps
5136/3880/3118/2606/2238. Current architecture, handwritten geometry expectations and actual
maximum-view fixture counts agree. Existing unsupported volumes refuse before mutation.
No live Header/Create authority or new RPC/auth activation occurs in this unit.

Independent checks passed: Go model/geometry normal and race; memory+etcd old-cap normal and
race; Rust 177 unit +6 model integration +2 wire in the ordinary run; formatting/clippy,
geometry replay, generation and byte comparison. The final simulator passed 20,000/20,000
seeds, 207 unit tests and 6 integration tests. Generated initialization fixtures contain
15 creation cases and 468 planner cases (158 accepted, 310 refused), including 204 nonfresh
and 108 Prepare-retry cases. Independent consumers assert named outcomes and family counts.

The same-desired-Ext4 regrant mutant is caught by NoRegrantFreshFs for every nonfresh origin,
with desired identity fixed throughout. A stale-Fresh observation followed by ReadyFs and a
live public session cannot make Prepare depose that session. All five prior legal maxima
now fail Get/Attach with identical stored bytes/revision and zero writes.

Fresh reviewers `review_79_u3a_code_r1` and `review_79_u3a_sec_r1` both closed I1/I2 and
reported no new findings or Nits at high effort, recording manual fallback for unavailable
Skill tools. Root `make contracts` and the complete `make lint` target passed at the frozen
head; regeneration left the tree clean. Existing U2 and auxiliary fixture coverage carried
forward without re-audit.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U1 model and integration-document delta | code | `db5e997e5948999b8e33368bdf3f35029a655652` | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | exact partition below | complete; clear; I1/I2 resolved |
| U1 model and integration-document delta | security | `db5e997e5948999b8e33368bdf3f35029a655652` | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | exact partition below | complete; clear; I1/I2 resolved |
| New geometry profile and boundary coverage | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | exact partition below | complete; clear; I1/I2 resolved |
| New geometry profile and boundary coverage | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | exact partition below | complete; clear; I1/I2 resolved |

U1 model and integration-document delta exact paths:

```text
dataplane/crates/flaminio-node/src/engine.rs
dataplane/crates/flaminio-repl/src/initialization.rs
dataplane/crates/flaminio-repl/src/sim/initialization.rs
dataplane/crates/flaminio-repl/src/sim/initialization_tests.rs
dataplane/crates/flaminio-repl/tests/initialization.rs
dataplane/crates/flaminio-repl/tests/support/initialization_vectors.rs
docs/issues/79/decisions.md
docs/issues/79/units.md
meta/domain/use_authority.go
meta/domain/use_authority_test.go
```

New geometry profile and boundary coverage exact paths:

```text
control/csi/csi_test.go
dataplane/crates/flaminio-metaclient/tests/interop.rs
dataplane/crates/flaminio-repl/src/geometry.rs
docs/ARCHITECTURE.md
meta/domain/domain_test.go
meta/service/service_test.go
meta/testdata/geometry-interop/fixture/fixture.go
meta/testdata/geometry-v1.json
pkg/geometry/geometry.go
pkg/geometry/geometry_test.go
```

`meta/testdata/geometry-v1.json` is handwritten and manually covered.
`meta/testdata/initialization-v1.json` is generated and excluded from manual review, with
its generator, consumers and independent oracles covered. These checkpoints advance only
the listed paths; other U1/U2/auxiliary checkpoints remain intact. U3b activation remains next.

### U3b — complete live metadata authority: complete

Source `25bfcd4ccb0f7e3a6f1958f650b949cb474843ec`; independent tests
`e0220870c9183bb2d8a9be582fe7be1a93f55ce2`. Header/Create authority and immutable
profile, strict bounded persisted decoding, all five authorized conditional RPCs, every
ordinary issuance gate, actual full-reply bounds and consumed CSI client wrappers landed
together. FirstEpoch0 remains readable legacy metadata but cannot admit attachment.
Start dispatches once to the preferred endpoint and cannot replay an uncertain outcome.

The independent pass covered memory/etcd lifecycle, incarnation/revision/tombstone CAS,
concurrent and lost replies, one-time Start, retained Finish replay, actual nonfresh sealing,
delayed Prepare, strict decoder/fuzz corruption, exact mTLS role/node matrix, actual applied
header history versus signed ordinary credential issuance, and single-dispatch client behavior.
No production bypass hook or observer API was introduced; no production defect was found.
The real issuance oracle observes returned credentials before any engine gate and is calibrated
with signed forbidden events. It does not claim to observe discarded internal signer calls.

Checks passed: affected Go normal and race/shuffle suites; final lost-create Ext4 assertion
delta separately normal/race; authority fuzz 494,554 and drain fuzz 163,654 executions;
affected Rust/clippy/vet/format/shellcheck; real mTLS interop 4/4; 20,000 simulator seeds,
207 unit tests and 6 integration tests. Shared fixtures contain 15 creation and 576 planner
cases, including 108 new ordinary-admission rows, with independent consumers and byte-stable
regeneration. Root full `make contracts` and `make lint` also passed at the frozen head.

Actual Go-issued maximum FLCT/FLCI/FLCH lengths are 353/362/134 bytes. Real maximum Reserve
reply sizes for RF 1–5 were 4,110,206 / 4,121,965 / 4,129,637 / 4,134,521 / 4,137,229 bytes;
each fits its B=3072 bound and the unchanged 4,194,304-byte cap. Complete max Header/identity/
authority and all relevant full-volume wrappers were checked. List remains IDs-only, with
no claim that the per-volume bound limits an arbitrary catalog.

Fresh high-effort reviewers `review_79_u3b_code_r1` and `review_79_u3b_sec_r1` completed both
partitions with zero findings/Nits, recording manual fallback for unavailable built-in Skill
tools. No prior covered unit was audited again. U4/U6 device and CSI effects remain pending.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| Reviewed model and fixture extensions | code | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | exact partition below | complete; clear; none open |
| Reviewed model and fixture extensions | security | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | exact partition below | complete; clear; none open |
| New live metadata activation and regression coverage | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | exact partition below | complete; clear; none open |
| New live metadata activation and regression coverage | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | exact partition below | complete; clear; none open |

Reviewed model and fixture extensions exact paths:

```text
dataplane/crates/flaminio-metaclient/tests/interop.rs
dataplane/crates/flaminio-repl/src/initialization.rs
dataplane/crates/flaminio-repl/tests/initialization.rs
dataplane/crates/flaminio-repl/tests/support/initialization_vectors.rs
docs/issues/79/decisions.md
meta/domain/use_authority.go
meta/domain/use_authority_test.go
meta/service/service_test.go
meta/testdata/geometry-interop/fixture/fixture.go
```

New live metadata activation and regression coverage exact paths:

```text
control/csi/meta.go
control/csi/meta_test.go
meta/domain/domain.go
meta/domain/use_authority_json.go
meta/domain/use_authority_json_test.go
meta/service/admission_test.go
meta/service/auth.go
meta/service/check_create.go
meta/service/create.go
meta/service/initialization.go
meta/service/initialization_auth_test.go
meta/service/initialization_create_test.go
meta/service/initialization_geometry_test.go
meta/service/initialization_test.go
meta/service/service.go
meta/testdata/geometry-interop/main.go
scripts/dev/meta-interop.sh
```

Generated exclusion: `meta/testdata/initialization-v1.json`. Its generator, consumers and
independent expectations are covered. These checkpoints advance only the listed paths.

### U4 — daemon admission and operation recovery, review round 1

Source `3ceeb2962a6f2faf5289415702c906fd686f747f`; independent tests
`bf5101aea8ac064c396371640c05f710ae70ea9a`. Implemented authoritative public/private
admission, immutable operation/purpose/start epoch, exact status and private isolation,
strict new-command framing/credentials, and reuse of #15/#83 lifetime/process fences.

Independent checks passed: affected Rust (IO lib8/bin88/CLI1, node lib78/integration22),
Go shared vectors and race, six fuzz checks including 13 unsigned operation corpus seeds,
scoped lint/format/vet/shellcheck, and normal plus race-built-Go native replay 3/3. The new
native case executes actual metadata/auth/CAS/crypto/control/engine initialization/recovery
and independently observes ordinary issuance before the separate engine gate. It uses
injected clocks, MemDevice and a fake held-device/publication/completion sink; it proves no
kernel block identity, mkfs/mount, CSI image or physical-host qualification.

Root `make contracts` passed at the frozen head. Fresh high-effort reviewers
`review_79_u4_code_r1` and `review_79_u4_sec_r1` completed all six partitions below, using
explicit manual fallback for unavailable Skill tools. Both found the same Medium issue,
merged as **79-U4-R1-1** (aliases 79-U4-C1 / 79-U4-S1); zero other findings or Nits.

| Finding | Severity | Evidence/failure | Required correction |
|---|---|---|---|
| 79-U4-R1-1 | Medium | runtime.rs:224 and engine.rs:1133 compare the original FLCT bytes. Same-op Reserved recovery may refresh signed IssuedAt/expiry, so valid credentials fail replay of an existing live device. Native replay checked recovered claims but retried the original command. | Match immutable operation authority after full incoming crypto validation; retain fresh engine liveness and all new-session fences. Add different-IssuedAt live retry plus actual recovered-credential replay regression. |

Coverage is complete at this checkpoint even though clearance remains open. Fix review uses
only checkpoint-to-fix paths; no full U4 or earlier-unit audit restarts.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U4 Path checkpoint 0e9b328 | code | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint 0e9b328 | security | `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint db5e997 | code | `db5e997e5948999b8e33368bdf3f35029a655652` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint db5e997 | security | `db5e997e5948999b8e33368bdf3f35029a655652` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint 9d2a948 | code | `9d2a94871d7034bb793521163bd1a7ebf1602480` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint 9d2a948 | security | `9d2a94871d7034bb793521163bd1a7ebf1602480` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint f329a7b | code | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint f329a7b | security | `f329a7b2a66f8e82783db4ae3624b4a80160f011` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint 5918dd0 | code | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint 5918dd0 | security | `5918dd0d8c9a4aa3bba06d09a5075474917b15f5` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint e022087 | code | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |
| U4 Path checkpoint e022087 | security | `e0220870c9183bb2d8a9be582fe7be1a93f55ce2` | `bf5101aea8ac064c396371640c05f710ae70ea9a` | exact partition below | complete; R1-1 resolved by R2 below |

U4 Path checkpoint 0e9b328 exact paths:

```text
control/csi/dataplane_test.go
control/csi/testdata/control-text-vectors.json
dataplane/crates/flaminio-io/src/control.rs
dataplane/crates/flaminio-io/src/text.rs
dataplane/crates/flaminio-io/src/ublk.rs
dataplane/fuzz/regressions/control_request/seed-initialization-status
dataplane/fuzz/regressions/control_request/seed-operation-bad-variant
dataplane/fuzz/regressions/control_request/seed-operation-bad-version
dataplane/fuzz/regressions/control_request/seed-operation-extra
dataplane/fuzz/regressions/control_request/seed-operation-init
dataplane/fuzz/regressions/control_request/seed-operation-normal
dataplane/fuzz/regressions/control_request/seed-operation-oversized
dataplane/fuzz/regressions/control_request/seed-operation-padding
dataplane/fuzz/regressions/control_request/seed-operation-standard-base64
dataplane/fuzz/regressions/control_request/seed-operation-status
dataplane/fuzz/regressions/control_request/seed-operation-tab
dataplane/fuzz/regressions/control_request/seed-operation-unused-bits
dataplane/fuzz/regressions/control_request/seed-operation-uppercase
meta/testdata/clock-handoff-interop/main.go
```

U4 Path checkpoint db5e997 exact paths:

```text
dataplane/crates/flaminio-io/src/runtime.rs
dataplane/crates/flaminio-io/src/test_support.rs
dataplane/crates/flaminio-node/tests/engine.rs
```

U4 Path checkpoint 9d2a948 exact paths:

```text
dataplane/crates/flaminio-io/src/ublk/native_handoff_tests.rs
```

U4 Path checkpoint f329a7b exact paths:

```text
dataplane/crates/flaminio-node/src/engine.rs
```

U4 Path checkpoint 5918dd0 exact paths:

```text
dataplane/fuzz/src/lib.rs
```

U4 Path checkpoint e022087 exact paths:

```text
docs/issues/79/decisions.md
```

All fixtures in this U4 scope are handwritten/unsigned and manually reviewed; no generated
exclusion applies. The pending unit decomposition is bookkeeping for later implementation.
U5 source work waits for the U4 fix, fresh delta reviews and passing gates.

### U4 review round 2 — recovered credentials: clear

Fix `0767fc571d59f57131737bcb8f49575318d88425` resolves 79-U4-R1-1 (C1/S1).
Runtime and engine match immutable operation authority after full incoming crypto validation,
retain the original proof/token/authority/start epoch and held device, and get a fresh live
engine permit. Legacy Normal byte matching and every new-session/consumed-epoch fence remain.

New deterministic valid signed issue-time tests, direct engine tests and the actual Go issuer
replay failed against the pre-fix code at the intended behavior assertions. They now pass,
including same held tuple/device/generation, zero new marks/Hello/session and changed-binding
refusals. The native test recovers after first attachment until signed issue time differs,
then replays those recovered credentials; it does not merely verify their claims.

Focused tests, native 3/3, race-built-Go native 3/3, full `make lint test`, six fuzz checks and
root full `make contracts` passed. Fresh reviewers `review_79_u4_code_r2` and
`review_79_u4_sec_r2` closed the finding with zero new findings/Nits. Round 2 used direct
manual medium-effort delta review; Sonnet was unavailable, so code used inherited default
model fallback and security retained the default model. No built-in skill run was claimed.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U4 recovered-credential fix | code | `bf5101aea8ac064c396371640c05f710ae70ea9a` | `0767fc571d59f57131737bcb8f49575318d88425` | exact four paths below | complete; clear; R1-1 closed |
| U4 recovered-credential fix | security | `bf5101aea8ac064c396371640c05f710ae70ea9a` | `0767fc571d59f57131737bcb8f49575318d88425` | exact four paths below | complete; clear; R1-1 closed |

```text
dataplane/crates/flaminio-io/src/runtime.rs
dataplane/crates/flaminio-node/src/engine.rs
dataplane/crates/flaminio-io/src/ublk/native_handoff_tests.rs
docs/issues/79/decisions.md
```

Only these paths advance to the fix head; every other completed U4/earlier-unit checkpoint
carries forward. U4 is complete with no open finding. Native evidence remains component
scope, with injected clocks/MemDevice/fake held-device sink; U5–U7 effects remain pending.

### U5a — pinned paths and complete device-use inspection

Source commit `89956d80ab706eb091771e3ae83b6bee6bcf1219` adds private path bootstrap and
qualified-session foundations, bounded strict mountinfo inspection, complete namespace-visible
device-use collection, held-device descriptor duplication and the consumed Go revision-5
conditional-detach client. Bootstrap grants only private state-directory/lock setup; U7 owns
the production qualification constructor. The legacy Node lifecycle remains unchanged until U6.

The implementer completed full `make lint`, affected CSI normal tests, pinned formatting,
Darwin unsupported-stub compilation and whitespace checks. Nine reported source hashes were
verified before commit. Independent regression tests are in progress; no U5a review clearance,
native mount/image/admission evidence or shared-lab execution is claimed at this checkpoint.

Independent testing found **79-U5a-I1**: the mountinfo decoder requires every root to be an
absolute canonical path, but actual kernel nsfs bind mounts can have roots such as `net:[…]`.
Consequently, a valid unrelated namespace mount can prevent all inspection.

I1 fix: `parseMountTable` (`control/csi/mount_inspect.go`) keeps Root verbatim as opaque,
escape-validated evidence and requires a canonical absolute path only for the mountpoint.
Root is not opened and authorizes nothing (decisions.md, 79-U5a-I1). The regression cases in
`mount_test.go` (`nsfs-net-root`, `nsfs-mnt-root`, `opaque-root`, `opaque-label`) fail
without the fix and pass with it; opaque mountpoints and bad Root escapes are still refused.
A throwaway probe parsed the workstation's real `/proc/self/mountinfo` (220 entries,
67 nsfs) and was then deleted. CSI normal and race tests, Darwin `go vet` and full
`make lint test` pass. I1 is fixed; U5a review has not yet run.

### U5a review round 1 — both focuses (one reviewer; control/csi is not a safety path)

Range `92f2737..e8b0f127c03fee9ff58a5b072e21decc38850ee2`, `control/csi/` (source 89956d8 plus
tests and the I1 fix in e8b0f12). Built-in code-review at medium plus repo rules; default model.
79-U5a-I1 closed, verified. New: 5 Medium, 3 Low, 2 Nits. Not clear.

- **R1-1 (Medium):** valid kernel mountinfo rejected: empty source field (reproduced with
  `unshare -rm`), generic `\ooo` escapes such as `\054`/`\075` in superblock options, and a
  namespace root printed with ParentID == ID. One unrelated mount fails every inspection.
- **R1-2 (Medium):** before/after comparison hashes the whole mountinfo, so unrelated pod
  mount churn fails pin, Inspect and snapshot.
- **R1-3 (Medium):** any same-path stack or hidden mount anywhere (systemd binfmt_misc over
  autofs, reproduced) fails every device-use snapshot.
- **R1-4 (Medium):** the snapshot stats/statfs every mount root under `b.mu` on a locked
  thread; a dead hard NFS mount hangs the node's path operations, a private FUSE mount fails them.
- **R1-5 (Medium, from kernel source):** `st_dev` must equal the mountinfo device; btrfs
  subvolumes report anonymous `st_dev`, so snapshots and Inspect fail on btrfs hosts.
- **R1-6 (Low):** `pinVolumePath` loses the created-leaf witness on a failure after creation.
- **R1-7 (Low):** private state `/` bypasses the 0700 check; state that is an ancestor of
  kubelet volume roots is accepted.
- **R1-8 (Low):** no test of the Linux snapshot's per-mount checks, bound-node rdev/diskseq
  comparison or digest recheck.
- **Nits:** N1 `validLifetime` accepts Rdev 0:0; N2 the block-leaf witness is reopened by name.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5a | code+security | `92f2737` | `e8b0f127c03fee9ff58a5b072e21decc38850ee2` | `control/csi/` U5a files and tests | complete; open R1-1…R1-8 |

### U5a review round 2 — both focuses, incremental

Range `e8b0f12..e76de3f9c67f5371f278c710d94ee00d9b15a812` (round-1 fix), `control/csi/` plus
the design.md/decisions.md edits. Sonnet, medium. Closed: R1-1, R1-2, R1-3, R1-4 (documented
residual), R1-7, R1-8, N1, N2. Partly open: R1-5 (now R2-1), R1-6 (now R2-3/R2-4).
New: 2 Medium, 1 Low, 2 Nits. Not clear.

- **R2-1 (Medium):** a filesystem on our device whose mountinfo Device is anonymous (btrfs,
  bcachefs) is opened, found to be a directory and skipped: the snapshot reports no uses
  while one is live (fail-open since R1-5 removed the st_dev comparison).
- **R2-2 (Medium):** the `Device == rdev` disjunct of the may-use rule has no test (a nodev or
  listed-fstype entry on our device); also untested: a nodev devtmpfs bind is never opened.
- **R2-3 (Low):** a directory leaf made by Mkdirat is orphaned when the witness reopen fails.
- **Nits:** R2-4 statx/unlinkat same-type substitution residual and untested mounted-leaf
  preservation; R2-5 callers must serialize per volume across snapshot and action.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5a | code+security | `92f2737` | `e76de3f9c67f5371f278c710d94ee00d9b15a812` | `control/csi/` U5a files and tests | complete; open R2-1, R2-2, R2-3 |

### U5a review round 3 — both focuses, incremental

Range `e76de3f..6b76553c2fd1212b5e2af8e6221e73b529676c67` (round-2 fix). Sonnet, medium.
Closed: R2-1 (the exclusive-holder probe reaches the held bdev and re-verifies identity; no
conflict with the daemon, the pin or udev), R2-2, R2-3; Nits R2-4, R2-5 recorded.
New: 2 Low, 2 Nits. Not clear.

- **R3-1 (Low):** no test that the probe opens the held object rather than the path: the gated
  test leaves the loop node in place, so a mutant reopening the pathname passes.
- **R3-2 (Low):** a workload holding its published raw volume O_EXCL makes every block-bind-only
  snapshot refuse; the decision does not say U6/U7 must treat that as in use, not retryable.
- **Nits:** R3-3 createLeafDir's unlink shares the R2-4 same-type residual; R3-4 the pin must
  outlive `exclusive()` (fd-number reuse).

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5a | code+security | `92f2737` | `6b76553c2fd1212b5e2af8e6221e73b529676c67` | `control/csi/` U5a files and tests | complete; open R3-1, R3-2 |

### U5a review round 4 — both focuses, incremental: clear

Range `6b76553..a78bd5f6254b0e54d61ad77fe8feab3bc0e4b65e` (round-3 fix). Sonnet, medium.
Closed: R3-1 (`TestExclusiveProbeReopensHeldObjectNotPath` fails for a path-reopening probe;
the gated loop test replaces the pinned path with another loop's node), R3-2, Nits R3-3, R3-4.
No new findings; one cosmetic Nit (an unevenly wrapped design.md line). Clear.

Root-gated tests (`TestRootPaths*`, `TestRootSnapshotFindsLoopBlockBindAndRefusesDiskseqMismatch`
with `FLAMINIO_CSI_ROOT_LOOP_TEST=1`) compile and pass `go vet` but have not run: no root in
the implementation sessions. They need a root scratch host before U5a's native evidence is claimed.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5a | code+security | `92f2737` | `a78bd5f6254b0e54d61ad77fe8feab3bc0e4b65e` | `control/csi/` U5a files and tests | complete; clear |

### U5b — durable owner records and incarnation profiles

Source commit `029f20ceb70a5f5751ed6faf980631856c3ca14b` adds the strict bounded state store
(`control/csi/owners*.go`), the small `paths.go` hooks (namespace JSON tags,
`qualifiedSession.qualified()`, one store per lifetime lock) and decisions 79-U5b-1…5. Nothing
calls the store yet (U6). Implementer checks: `make lint test`, CSI race, Darwin vet.

Independent tests (owners_test.go, owners_linux_test.go): canonical bytes against the schema1
appendix, per-field device-tuple and nonce rules, the phase matrix, crash points at each write
step, poisoning, exact size/temporary/record bounds, inventory refusal, linkage and leaf-witness
ABA. 37 one-line mutations: the implementer's tests killed 10; with the new tests 34, the
other three being an equivalent mutant, an ineffective one, and one only the root-gated test
catches. No production finding. Root-gated tests did not run (no root). Observations passed to
review: owner phases may move back among bound/preparing/ready and be created past
reserved_unbound; publications are not checked to share their stage's operation; `recover`
creates `profiles/` before validating; `holdWitness` does not check the phase.

### U5b review round 1 — both focuses (one reviewer; control/csi is not a safety path)

Range `50eba10..993bea257fdb5a76e3f4abeaaaafd82ae162a069`, `control/csi/` (source 029f20c and
independent tests 993bea2). Built-in code-review at medium plus repo rules; default model.
New: 1 Medium, 4 Low, 5 Nits. Not clear. Of the test-engineer's observations, (1) and (2) are
defects (R1-2, R1-4); (3) and (4) are not (Nits N1, N2).

- **R1-1 (Medium):** mount evidence (ID, root, fs, options, source inode) can change while the
  record keeps an old namespace or boot, contrary to the comment and design ("comparable only
  within their recorded namespace").
- **R1-2 (Low):** `createOwner` accepts phases past reserved_unbound; the same operation may
  move backwards among bound/preparing/ready.
- **R1-3 (Low):** a leaf recorded `created:false` can be relabelled `created:true`.
- **R1-4 (Low):** a publication may link a removing, unbound, initialization or other-access stage,
  or carry another operation; a stage in removing can then be wedged by a new publication.
- **R1-5 (Low):** profiles are never removed and count toward the 16,384-record bound, so
  incarnation churn eventually stops staging on the node, undocumented.
- **Nits:** N1 create `profiles/` after validation; N2 `holdWitness` could refuse removing;
  N3 set the store uid explicitly; N4 `removeWitnessedLeaf` consumes the pin's leaf on refusal;
  N5 an entropy failure poisons before any mutation.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5b | code+security | `50eba10` | `993bea257fdb5a76e3f4abeaaaafd82ae162a069` | `control/csi/owners*.go`, `paths.go` delta | complete; open R1-1…R1-5 |

### U5b review round 2 — both focuses, incremental: clear

Range `993bea2..6da68674a0f07e5a1d790337a05024e317b49b5c` (round-1 fix), `control/csi/` plus
decisions.md and followups.md. Sonnet, medium. Closed R1-1…R1-5 and Nits N1–N4 (N5 kept, as
recorded); each regression test fails against the pre-fix source (checked in a throwaway
worktree). No flow the design needs is blocked by forward-only phases or the publication/stage
checks. No new finding of Low or worse; two Nits: item 15 links an implementation issue, as item 5 already does; the
round-1 Nits are listed by name above. Root-gated tests have not run.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5b | code+security | `50eba10` | `6da68674a0f07e5a1d790337a05024e317b49b5c` | `control/csi/owners*.go`, `paths.go` delta, followups item 15 | complete; clear |

### U5c — native mount, held-device tool and unmount primitives

Source commit `a5749392fd5506565b97adc9498e512f3c1eef42` adds `control/csi/mount_native.go`,
`mount_linux.go`, `mount_other.go`, the `native` seam in `mount.go` and decisions 79-U5c-1…9.
Probe/format use blkid/mkfs.ext4 on the held descriptor; stage mounts use util-linux (as the
design says) on pinned descriptors; publications use open_tree/mount_setattr/move_mount; unmount
is parent-relative UMOUNT_NOFOLLOW. Nothing calls them yet (U6). Accepted risk recorded by the
implementer (79-U5c-1): a FreshFs volume whose first or last MiB is not zero is refused, not
formatted.

Independent tests (mount_native_test.go, mount_linux_test.go): probe classification and zero
windows, refused vs unverified format, tool runner environment and allowlist, the full access
matrix against an independent model, every pre- and post-effect refusal, descriptor sources,
unmount flags (source scan) and bootstrap-mutex scope. 56 one-line mutations: the
implementer's tests left 30 alive; with the new tests none survive. No production finding.
For U6: derive readonly as request OR reader-only so a reader-only block reaches the RO gate.
Root-gated `TestRootNativeMountLifecycleOnLoops` did not run; host tools were the workstation's
util-linux 2.37.2 and e2fsprogs, not the shipped image (U7b's `make csi-mount-test`).

### U5c review round 1 — both focuses (one reviewer; control/csi is not a safety path)

Range `8280e9c..5947bc1e6c816eb5e6fe21e601d78160acb3b3b4`, `control/csi/` (source a574939 and
independent tests 5947bc1). Built-in code-review at medium plus repo rules; default model.
New: 1 Medium, 2 Low, 5 Nits. Not clear. Judgements: the 79-U5c-1 blank rule is the
implementer's narrowing and sound (bytes can only veto FreshFs; never-written data reads zero);
classic mount(2) with `/proc/self/fd` operands verified on util-linux 2.37.2; the reader-only
block gate is U6's (effective readonly); the close-after-move_mount path is tested, but returns
no evidence (R1-1).

- **R1-1 (Medium):** a failed mount tool that left a mount, and a clone close failure after
  move_mount, return `errUnverifiedMount` without evidence, contrary to 79-U5c-7; U6 can neither
  roll back nor adopt (for example a deadline that expires during a long journal replay).
- **R1-2 (Low):** the shipped image's util-linux (2.40+) uses the new mount API; without
  `MOVE_MOUNT_T_SYMLINKS` the `/proc/self/fd/4` target would not be followed, so stage mounting
  would fail closed. Unverified offline.
- **R1-3 (Low):** a lifetime mismatch or duplicate failure before blkid is not wrapped in
  `errProbeUndetermined`.
- **Nits:** held-fd dev_t non-reuse unstated; `unmountOwned` consumes the pin leaf; refuse a
  read-only stage superblock before a writable publication; document effective readonly;
  state the path-based umount2 residual.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5c | code+security | `8280e9c` | `5947bc1e6c816eb5e6fe21e601d78160acb3b3b4` | `control/csi/mount_native*.go`, `mount_linux*.go`, `mount_other.go`, `mount.go` seam | complete; open R1-1…R1-3 |

### U5c review round 2 — both focuses, incremental: clear

Range `5947bc1..ff8aeca8ffb1b76baeb27967b5adf865491eaf84` (round-1 fix), `control/csi/` plus
decisions.md. Sonnet, medium. Closed R1-1…R1-3 and Nits 1–5; each regression test fails on the
pre-fix code. Post-unlock verification matches only a unique, identity-checked mount (foreign
replacement in the gap is the accepted 79-U5c-8 residual); a killed tool can never read as
success. No new finding of Low or worse; Nits: the runner passing the mount env and a real
exit-races-kill are not exercised (U7b's image test covers the first); U6 must cross-reference
the errUnverifiedMount evidence contract (added to units.md). Root-gated tests have not run.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U5c | code+security | `8280e9c` | `ff8aeca8ffb1b76baeb27967b5adf865491eaf84` | `control/csi/mount_native*.go`, `mount_linux*.go`, `mount_other.go`, `mount.go` seam | complete; clear |

### U6a — capability normalization and the controller's profile and Prepare path

Source commit `a21a9236f13533dec0bef1044e7ec4d35a31d45e` adds `control/csi/capability.go`, the
controller changes behind the default-off `Controller.UseAuthority` (79-U6a-1: today's node
attaches without a profile, so U7b enables it with U6b) and decisions 79-U6a-1…5. Capability
validation is on regardless of the flag.

Independent tests (capability_test.go, controller_use_test.go): the access matrix, the exact
allowlist and all 512 flag subsets, refusals with zero metadata RPCs on every path, the
flag-off wire format (the same test also passes at pre-U6a `c44c0a6`), the Prepare wire and
error mapping, and the create-profile retry matrix. 38 mutations: 34 killed, 4 equivalent. No
production finding. For U7b's release notes: with the flag still off, mount flags outside the
allowlist (for example StorageClass `mountOptions: [discard]`), `ro`+`rw`, two atime modes,
any `volume_mount_group` and mixed block/filesystem requests are now refused.

### U6a review round 1 — both focuses (one reviewer; control/csi is not a safety path)

Range `c44c0a6..087cd594903f3b0503ecfe5887834b0028e201f4`, `control/csi/` (source a21a923 and
independent tests 087cd59). Built-in code-review at medium plus repo rules; default model.
New: 1 Medium, 2 Low, 2 Nits; all fixes are records, no code. Not clear. Judgements: the
default-off flag is the right gate and nothing security-relevant depends on it (issuance gates
live in the U3b service); the new refusals are design-mandated except the `volume_mount_group`
refusal, which fails closed; the narrow single-node reading is CSI's own; prepare() matches the
contract, with no Attach or credential.

- **R1-1 (Medium):** the flag-off path is wire-identical but not outcome-identical: the U3b
  service seals Unknown to Raw at the first ordinary admission, so filesystem volumes published
  by a flag-off build are permanently SealedRaw and fail after activation.
- **R1-2 (Low):** CreateVolume retries crossing activation, or meeting legacy headers, get
  AlreadyExists (or Internal from a service that drops `use_profile`) and orphan the volume.
- **R1-3 (Low):** the requests refused with the flag off were recorded only in report prose.
- **Nits:** prepare's pre-check uses only the create profile while Validate falls back to the
  sealed one (both end FailedPrecondition); `checkPublication` has no caller until U6b.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6a | code+security | `c44c0a6` | `087cd594903f3b0503ecfe5887834b0028e201f4` | `control/csi/capability*.go`, `controller.go`, `controller_use_test.go` | complete; open R1-1…R1-3 |

### U6a review round 2 — both focuses, incremental: clear

Range `087cd59..a7cfeb25edbd6f827a78291f2cb7293cf1cbd09f` (round-1 fix: decisions.md and
units.md records only). Sonnet, medium. Closed R1-1…R1-3 and Nit 2: the records match
`admitOrdinary`, the controller's create checks and design.md's quiesced upgrade, and bind U7b
in units.md. Refusing activation when SealedRaw filesystem volumes already exist is not
required by the design. No new findings.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6a | code+security | `c44c0a6` | `a7cfeb25edbd6f827a78291f2cb7293cf1cbd09f` | `control/csi/capability*.go`, `controller.go`, `controller_use_test.go`, U6a records | complete; clear |

### U6b — the node lifecycle on owned paths, held devices and operations

Source commit `db5644f96706edca5cf028312c8d6be1c968cbef` adds `node_lifecycle.go`,
`node_attach.go`, `node_cleanup.go`, `node_lifecycle_linux.go`, the operation clients in
`dataplane.go` and decisions 79-U6b-1…13. All four node RPCs run on the new lifecycle behind one
unexported `Node.lifecycle` gate, nil until U7b sets it with `Controller.UseAuthority` and
removes the legacy path (79-U6b-1).

Independent tests (`node_ownership_test.go`, `dataplane_operation_test.go`): validation with zero
effects for 38 invalid requests, crash before and after each of about 45 calls of a fresh-ext4
stage with restarts from the store (at most one Start and one format), the never-format matrix,
the publication table, the effective-readonly matrix, unlink/rollback/conditional-detach and
previous-boot/namespace cases, and the daemon client against the Rust grammar vectors. 26
mutations: 24 killed, 2 equivalent. Findings, fixed before commit (decisions 79-U6b-I1…I4):

- **I4 (Medium):** reserved_unbound records could never be cleaned up (removing needs a tuple);
  now retired directly when nothing is mounted, with a granted epoch's daemon entry detached
  conditionally by exact operation status.
- **I2 (Low):** the stage path was inspected only after grant and attach; now before any effect.
- **I3 (Low):** a symlink leaf was Internal; now ELOOP → InvalidArgument.
- **I1 (Low):** a ready record without its mount gave code Unknown; now FailedPrecondition, and
  unstage cleans it up (ready retries never remount, 79-U6b-11).

`make lint test`, CSI race ×2 and Darwin vet pass. Root-gated and kernel tests did not run.

### U6b review round 1 — two parts in parallel, both focuses each

Range `1756cb7..16d4ffd23a66827a0582e7e7fc811bc4d568a688` (5,327 changed lines, split by
component). Part A: stage, attach, initialization, publish, daemon client
(`node_lifecycle.go`, `node_attach.go`, `node.go`, `dataplane.go` and their tests). Part B:
unpublish, unstage, detach, retirement (`node_cleanup.go` and the cleanup parts of
`node_lifecycle.go`). Built-in code-review at medium on each part plus repo rules; default model.

Clear on both sides: the one-shot format (server Start CAS, durable markers, crash-at-every-
boundary and erased-history tests), the intent/grant/tuple order, exact-status lost-reply
recovery, the daemon client vs the Rust grammar, no credential in logs, effective readonly and
the readonly-block refusal, the gate, and never detaching or unmounting an unrecorded object
(I4's branch cannot reach a newer operation's entry). Not clear: the findings are cleanup
liveness — records that kubelet's call pattern never cleans up.

- **A1 (High):** publish creates its record before the stage-device, target and bind checks; a
  failed publish leaves a record that blocks unstage and further single-writer publishes, and
  kubelet never sends NodeUnpublish after a final NodePublish error. Reproduced.
- **A2 (Medium):** publish validates the target's leaf type and mounts only after record writes
  (S1; I2 fixed stage only); the test asserts no bind, not zero mutations.
- **A3 (Medium):** I1's recovery relies on NodeUnstage, which kubelet does not send after a final
  NodeStage error; the stage record and daemon entry leak and the volume cannot restage.
- **A4 (Low):** a replaced or changed daemon lifetime is treated as ended and takes a fresh
  metadata epoch over the occupant (79-U6b-6/-8 say FailedPrecondition).
- **A5 = B2 (Medium):** a previous-boot record is compared (AlreadyExists) before it is retired.
- **B1 (Medium):** NodeUnstage of a previous-boot stage is refused while previous-boot
  publication records remain.
- **B3 (Medium):** I4's unbound-cleanup refusals and detachRecorded's starting/mismatch cases
  have no failing-without-change tests (three mutants survive).
- **B4 (Low):** `initializationSettled` treats a GetVolume reply for another volume as settled.
- **B5 (Low):** another namespace's record with an ended lifetime is refused even when nothing
  is mounted.
- **B6 (Low):** filesystem unstage unmounts before the all-clear snapshot can refuse.
- **Nits:** misleading message at `node_lifecycle.go:387`; epoch `>` on retry; join the daemon's
  attach refusal; ready filesystem publication retry checks only its own mount; mappings read
  before `Node.mu`; dead `unstage` branch in a test; log wording on incomplete leaf removal;
  phase check before trying a witnessed unlink.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b-A | code+security | `1756cb7` | `16d4ffd23a66827a0582e7e7fc811bc4d568a688` | stage/attach/publish/client files and tests | complete; open A1–A5 |
| U6b-B | code+security | `1756cb7` | `16d4ffd23a66827a0582e7e7fc811bc4d568a688` | `node_cleanup.go`, cleanup parts and tests | complete; open B1–B6 |

### U6b review round 2 — both focuses, both parts, incremental

Range `16d4ffd..49a73e53fb75c31e8b87a36067731840ff39fa4c` (round-1 fix, ~800 lines). Sonnet,
medium. All 11 round-1 findings closed; reverting each fix in a scratch copy fails its tests.
The new retirement paths retire only crash leftovers (Node.mu in all four RPCs; Inspect
errors are not treated as absent; stacked mounts count), never detach an old-boot tuple, and a
restage after A3's cleanup takes a normal ext4 path that cannot format. New: 2 Low, 2 Nits.
Not clear.

- **R2-1 (Low):** a current-boot publication recorded in another mount namespace is retired
  when nothing is visible at its path here; its live mount loses its record and the stage is
  left unmounted in removing (nothing detached).
- **R2-2 (Low):** the A3 "restage never formats" test preloads ext4, so `formats == 0` is
  vacuous.
- **Nits:** a ready filesystem publication retry now also requires the stage mount; R1-B6's
  wording overstates (a non-mount exclusive holder is caught only before detach).

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b | code+security | `1756cb7` | `49a73e53fb75c31e8b87a36067731840ff39fa4c` | all U6b files and tests | complete; open R2-1, R2-2 |

### U6b review round 3 — both focuses, incremental

Range `49a73e5..0c0242b351cd612bf17449de60c7ec06bc665481` (round-2 fix). Sonnet, medium. R2-2
closed (the rewritten test proves at most one format and one Start across retire-and-restage);
R2 Nits closed; R2-1 closed for NodeUnstage, NodeStage's cleanup, the access table and the
publish retry, but open through NodeUnpublish. New: 1 Medium, 1 Nit. Not clear.

- **R3-1 (Medium):** NodeUnpublish's `unmountRecorded` retires a current-boot other-namespace
  publication with a live lifetime because nothing is visible here, so the following NodeUnstage
  proceeds while the other namespace may still hold the mount; inconsistent with R2-1 and
  79-U6b-10 (an other-namespace record is acted on only after its lifetime verifies).
- **Nit R3-2:** the rewritten R2-2 subtest's name no longer describes its scenario.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b | code+security | `1756cb7` | `0c0242b351cd612bf17449de60c7ec06bc665481` | all U6b files and tests | complete; open R3-1 |

### U6b review round 4 — both focuses, incremental

Range `0c0242b..99dd885d230c12c3a5a1414fbaabb2c19b98f509` (round-3 fix). Sonnet, medium. R3-1
closed (each new test fails with the check reverted; nothing is written before the check on any
path; previous-boot, ended-lifetime and reappearing-mount behaviour unchanged; the double status
query is harmless); Nit R3-2 closed. New: 1 Low, 1 Nit.

- **R4-1 (Low):** no operator procedure for the "quiesced reconciliation is required" refusal.
  Fixed as a record: a binding U7b release-note item in units.md (unmount in that namespace or
  end the device lifetime, then retry).
- **Nit R4-2:** no stage variant of the ended-lifetime, nothing-mounted case (shared code path
  with the tested publication case); not taken.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b | code+security | `1756cb7` | `99dd885d230c12c3a5a1414fbaabb2c19b98f509` | all U6b files and tests | complete; R4-1 fixed in units.md, pending round 5 |

### U6b review round 5 — both focuses, incremental: stopped with one finding, fixed after

Range `99dd885..7f258cb856e77523360e99ebd9c477ddd2625f3a` (the R4-1 record). Sonnet, medium.
R4-1 partly closed. **R5-1 (Medium):** the recorded procedure said "unmount … or end the device
lifetime"; unmounting alone never clears the refusal (`hiddenLive` is false only on status
none), and detaching before the unmount would pull the device from under a live mount. Round 5
is the code loop's last round, so the loop stopped with R5-1 open. The orchestrator then
reworded the units.md bullet as the reviewer proposed (unmount and confirm no other use, then
detach the exact operation, then retry). That rewording has not been reviewed; the user decides
whether it needs another round.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b | code+security | `1756cb7` | `7f258cb856e77523360e99ebd9c477ddd2625f3a` | all U6b files, tests and records | complete; R5-1 reworded after the last round, unreviewed |

### U6b review round 6 — record only, after the user's go-ahead

The user chose to continue past the round-5 limit with one short round on the reworded R5-1
bullet. Range `7f258cb..ac1e000` (units.md only). Sonnet, medium. R5-1 closed: the order
(unmount every mount in the other namespace and confirm no other use, then detach the exact
operation, then retry) matches `hiddenLive`/`verifiedStatus` (status none only), and the retry
retires publications and then the stage without calling `DetachDevice` for an ended operation.
Nit R6-1 (name publications and stage in "unmount") taken. **Clear.**

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U6b | code+security | `1756cb7` | `ac1e000` | all U6b files, tests and records | **clear** |

### U7a — kubelet profile, live mapping, admission and RBAC

Implemented in `f0e4494`; independent tests and two validator fixes in `8e730ec`. Production
diff about 900 lines (`kubelet_profile.go`, `paths*.go`, the admit hook in `node_lifecycle.go`
and `node_cleanup.go`, `failover/kube.go` Get/SelfSubject/ErrNotFound, `deploy/csi/admission.yaml`,
`deploy/csi/rbac.yaml`, `scripts/csi-install-check.py`); decisions 79-U7a-1…8. No new Go
dependency (the existing in-cluster client is extended). `Node.lifecycle` stays unset and
`Controller.UseAuthority` off; `qualifyKubeletProfile` has no production caller (U7b wires it).

- Independent tests: exact profile, kubeletVersion (17 near misses incl. `v1.35.0+k3s1`) and SA
  identity; refusals close all bootstrap descriptors; templates rebuilt from the appendix text
  with an independent SHA256; grammar; 30+ live-mapping near misses; re-read on every
  NodeStage/NodePublish adoption; an API failure writes nothing; cleanup after the API objects
  vanish makes zero API reads; validator fixtures (104 cases). Mutations caught that the
  implementer's tests missed: descriptors not closed on refusal, `found != 1` → `found == 0`,
  a refused second path leaving the first mapped.
- **I1, I2 (fixed in `8e730ec`):** the install validator accepted a policy narrowed by its own
  `matchConstraints`/`matchConditions`, and recognised a node plugin Pod by its DaemonSet owner
  alone, without the service account.
- Not run here: the root-gated inventory and shared-root tests; the CEL was evaluated offline
  only (cel-go scratch harness, 70 sample Pods), not type-checked by an API server — U7b.
- Consequence to note in U7b: lab k3s nodes report `v1.35.0+k3s1` and are refused by the single
  accepted profile.

### U7a review round 1 — both focuses, two parts

Range `0e21a0b..8e730ec22a05218c46e15c834a1e6481cab4a3da`. Sonnet, medium. Part A (Go under
`control/`): 1 Low, 3 Nits. Part B (`deploy/`, `scripts/`, Makefile): 3 Medium, 3 Low, 1 Nit;
cel-go offline evaluation of the policy against 24 sample Pods behaved as planned; RBAC minimal
and complete. Not clear.

- **A1 (Low):** a block publish does not tie the stage path's PV to the publish path's PV.
- **B1 (Medium):** the node-plugin exemption is forgeable (owner reference matched without uid
  or creator) and lets anyone who can update `pods/ephemeralcontainers` in flaminio-system add a
  privileged ephemeral container to the real node Pod.
- **B2 (Medium):** no committed test of the policy's denial semantics (only substring greps).
  Disposition: registered as a binding U7b gate (the admission integration test must cover each
  container class and the exemptions); no cel-go dependency is added to go.mod.
- **B3 (Medium):** the validator honours the mirror annotation on any object and ignores the
  owner reference's uid.
- **B4 (Low):** the installed policy's variables and validations are never compared with the
  shipped ones.
- **B5 (Low):** rollout order and kube-system hostPath/privileged workloads can stall or brick
  Pod admission; U7b is not told.
- **B6 (Low):** textual hostPath overlap (`/proc/1/root`, symlinks) and an unvalidated
  `kubeletRoot` parameter.
- **Nits:** A2 (filesystem stage has no API mapping to read), A3 (Node.mu held across API
  calls), A4 (version refusal wording), B-Nit (`re.match` with `$` accepts a trailing newline).

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U7a-A | code+security | `0e21a0b` | `8e730ec22a05218c46e15c834a1e6481cab4a3da` | `control/` | complete; open A1 |
| U7a-B | code+security | `0e21a0b` | `8e730ec22a05218c46e15c834a1e6481cab4a3da` | `deploy/`, `scripts/`, Makefile | complete; open B1, B3–B6 (B2 → U7b gate) |

### U7a review round 2 — both focuses, both parts, incremental

Range `04a7212..9814183fc9be948e9464fbbe51590de9bfe91bed`. Sonnet, medium. A1, B1–B6 and the Nits
closed (validator mutations each fail named fixtures; UPDATE cannot forge a node Pod since
`serviceAccountName` is immutable; the B4 reader fails closed). New: 1 Low, 3 Nits. Not clear.

- **R2-1 (Low):** `/var/run` (a symlink to `/run` on mainstream distros) is not in the exempt
  agents' denied host paths.
- **Nits:** R2-2 the reader/PyYAML cross-check is skipped silently; R2-3 the controller
  identities are hard-coded in the policy (fail-closed; document the step); R2-4 the rollout
  header overstates what an exemption permits.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U7a | code+security | `0e21a0b` | `9814183fc9be948e9464fbbe51590de9bfe91bed` | all U7a files | complete; open R2-1 |

### U7a review round 3 — both focuses, incremental

Range `9814183..40fc74460988973561a3da4cf32a54db54a74f46`. Sonnet, medium. R2-1 closed (the
`/var/run` fixture fails with the fix reverted); Nits R2-2…4 closed; the denied host set is
stated identically in the policy, validator, header, decisions and units. **Clear.**

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U7a | code+security | `0e21a0b` | `40fc74460988973561a3da4cf32a54db54a74f46` | all U7a files | **clear** |

### U7b — activation, conformance harness, upgrade notes and ADR

Part 1 (`52ac99d`): `NewNode` is the only production node constructor (path bootstrap →
`qualifyKubeletProfile` → owner state store → lifecycle, before any listener; any refusal stops
startup); new node flags; `Controller.UseAuthority` and every legacy controller/node branch,
mount helper and name-only daemon call deleted (about 1,800 lines); driver.yaml passes the
flags and mounts the inventory. Part 2 (`75c2ea8`): opt-in `make csi-mount-test`
(`scripts/dev/csi-mount-test.sh`); install-check kubeletRoot comparison and pre-install mode;
`docs/upgrade/79-csi-mount-ownership.md`; README, lab guide, Makefile help, follow-ups §16–§18;
ADR 0021. Independent tests and fixes (`3139bb8`). Decisions 79-U7b-1…15.

- **Deviation for the human (79-U7b-4):** the node-state directory is not a separate hostPath;
  it lives under the kubelet root, which is already mounted at the same host path with
  Bidirectional propagation (a nested hostPath would propagate back and pile up on restarts).
- Independent tests: qualified startup and each refusal (no listener, lock released, store
  untouched), no unprofiled create or name-only daemon line in production, manifests vs
  main.go/RBAC/policy (pre-install mode passes on the shipped manifests), install-check flag
  forms, harness guards without root, the upgrade notes' inventory example and socket lines
  against the real parser and `control.rs`.
- **I1 (Low, fixed):** Go's flag parser stops at `--` or the first non-flag word and the rest
  was ignored, so the install check could accept a `--kubelet-root` the plugin never read.
  Every mode now refuses leftover arguments and the check reads flags where Go stops. Harness
  hardening (private mount namespace, more kubelet names), stricter root loop assertions, and
  the unused `VolumeStatus` client deleted.
- Not run: `make csi-mount-test` and every root-gated test (no root; the startup root tests ran
  in a user namespace only); the admission integration test on a real API server; any
  deployment on upstream kubelet v1.35.0. The lab's k3s nodes are refused by the profile.
- `make hygiene` fails on `main` as well: three new RustSec advisories against serde_json in
  `dataplane/Cargo.lock`, which this branch does not change.

### U7b review round 1 — both focuses, two parts

Range `2504fea..3139bb8b8208279ef3a498308f9a51e7642a23b4`. Sonnet, medium. Part A (Go under
`control/`): clear, 4 Nits (startup releases everything on each refusal; the deletion removed
nothing the plan keeps; every create and publish goes through the authority). Part B
(deploy, scripts, docs): 1 Medium, 3 Low, 4 Nits; harness safety, the 79-U7b-4 deviation,
flag parsing, socket grammar and the upgrade notes' coverage of units.md judged sound. Not
clear.

- **B1 (Medium):** the pre-install check reads one JSON object or List per file, but
  `kubectl apply --dry-run=client -o json` on a multi-document file likely prints concatenated
  objects; tests only use List-wrapped input.
- **B2 (Low):** the drain gate's `findmnt` filter matches every CSI driver's mounts and misses
  raw-block volumes.
- **B3 (Low):** the notes' manual socket sender does not validate ids before writing a line.
- **B4 (Low):** a missing inventory leaves Pods in ContainerCreating (hostPath type File), not a
  logged refusal; the notes do not name driver.yaml's placeholders or how to render it.
- **Nits:** A1 stale/lost test comments, A2 source-scan guard limits, A3 `List` maps old usage
  replies to Limit 1, A4 helper placement; B5 README "Kubernetes ≥ 1.29" wording, B6 harness
  header/guards, B7 parser accepts flag names Go rejects (fails closed at start), B8 ADR drops one
  proposal sentence.

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U7b-A | code+security | `2504fea` | `3139bb8b8208279ef3a498308f9a51e7642a23b4` | `control/` | **clear** (Nits only) |
| U7b-B | code+security | `2504fea` | `3139bb8b8208279ef3a498308f9a51e7642a23b4` | deploy, scripts, docs, Makefile, README | complete; open B1–B4 |

### U7b review round 2 — both focuses, both parts, incremental

Range `1df338e..9ef9ba455b32513076e5d42a92a9198897eaa6fa`. Sonnet, medium. B1–B4 and the Nits
closed: the stream reader has no false pass; the sender's regexes match `domain.idPattern`,
`valid_operation` and `canonical_boot` (the daemon is stricter on all-zero and zero values,
which is harmless); the drain filter's fields and the raw-block bind's FSROOT are right; the
harness's namespace check applies on the root-without-sudo path. New: Nits only. R2-1 taken
(the drain filter also matches a `/dev/ublkbN[/sub]` bind); R2-2 and R2-3 (line wrapping) not
taken. **Clear.**

| Part | Focus | Base | Completed head | Paths | State/open findings |
|---|---|---|---|---|---|
| U7b | code+security | `2504fea` | `9ef9ba455b32513076e5d42a92a9198897eaa6fa` | all U7b files | **clear** |

## Tests

Run at `2056871` on Linux 6.8.0-138 (no root):

- `make lint`, `make test`, `make race`, `make contracts`: pass.
- `make sim`: pass (20,000 seeds, 0 failed; 207 flaminio-repl tests including ignored).
- `make hygiene`: fails only on three RustSec advisories against serde_json in
  `dataplane/Cargo.lock` (RUSTSEC-2026-0649, -0650, -0659); the lock file is unchanged from
  `main`, which fails the same way. A separate dependency bump, not part of #79.
- `go test ./control/csi -v`: every non-root test passes; only the `TestRoot*` tests skip.

Per rule (evidence in the conformance table below): S1–S8 and the invariant pass on the
unit tests with fake mount and device seams, the metadata/model tests, the simulator's
initialization checks and the Rust daemon tests. Their real-kernel and cluster halves are
pending: `make csi-mount-test` and every `TestRoot*` suite (need root), the admission
integration test on a real API server, and a deployment on upstream kubelet v1.35.0 nodes.
The startup root tests ran only inside an unprivileged user namespace.

## Conformance

PASS (with PASS-pending-lab rows; no rule is unimplemented and no rule lacks a test).

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| Invariant (no mutation of another volume's or ambiguous objects) | yes | yes | Fake-seam lifecycle suite. Real-kernel half is PASS-pending-lab: `TestRootNativeMountLifecycleOnLoops` and `make csi-mount-test`. |
| S1 validation before effects | yes | yes | `TestOwnedValidationRefusalsCallNoSeam`, `TestOwnedValidationBeforeEffects`, `TestOwnedPathFailureCodes`, `TestOwnedSymlinkLeafIsInvalidArgument`; `paths*.go`, `capability.go`, `dataplane.go`, `dataplane_operation_test.go`, Rust `control.rs`/`text.rs` with shared `control-text-vectors.json` and fuzz seeds. Real openat2 behaviour is PASS-pending-lab: `TestRootPaths*`. |
| S2 durable ownership/crash boundaries | yes | yes | Crash-at-every-boundary, lost-reply, fsync-failure, unlink-crash, restart/boot and unbound-cleanup tests in `node_ownership_test.go`/`node_lifecycle_linux_test.go`; metadata authority in `meta/service/initialization*_test.go`, `meta/domain/use_authority*_test.go`, `flaminio-repl/src/sim/initialization_tests.rs`, `tests/initialization.rs`. |
| S3 stage compatibility / one-shot format | yes | yes | `TestOwnedNeverFormatsWithoutFreshBlankAuthority`, `TestOwnedErasedLocalHistoryNeverRegrantsFormatting`, `TestOwnedRawStageThenFilesystemStageAlreadyExists`, `TestOwnedInitializationUncertainStartNeverFormats`, `TestOwnedStageDeviceLifetimeChangeRefused`. |
| S4 publish compatibility | yes | yes | `TestOwnedPublicationTable`, `TestOwnedLifecycleRawBlock`, `TestOwnedFailedPublishBlocksNothing`. Real native bind/move is PASS-pending-lab: `TestRootNativeMountLifecycleOnLoops`. |
| S5 effective access / raw-block readonly | partial, by the settled decision | yes | Effective readonly (request OR reader-only) enforced: `node_lifecycle.go`, `mount_native.go`, `TestOwnedEffectiveReadonlyMatrix`, `TestNativeAccessMatrixAgreesWithAnIndependentKernelModel`. Readonly raw-block returns `FailedPrecondition` before exposure (`errReadonlyBlockUnsupported`; `TestOwnedReadonlyRawBlockRefusedBeforeAnyEffect`), matching the human-settled deferral. Real write attempts are PASS-pending-lab. The raw-block mechanism remains an open release gate by decision. |
| S6 unpublish only its owner | yes | yes | `TestOwnedUnpublishPreservesForeignAndPreexisting`, `TestOwnedUnpublishBusyRetainsState`, `TestOwnedUnlinkCrashPreservesRecreatedLeaf`, `TestOwnedUnboundRecordNeverUnlinksItsCreatedLeaf`; profile checks in `kubelet_profile*_test.go`. Real umount2 with mount-root FDs closed is PASS-pending-lab. |
| S7 unstage only when unused | yes | yes | `TestOwnedUnstageConditionalDetach`, `TestOwnedUnstageConditionalDetachLostReplyAndReplacement`, `TestOwnedUnstageRefusesUnattributedHolder`, `TestOwnedFilesystemUnstageRefusesForeignUseBeforeUnmount`; daemon side `flaminio-node/src/engine.rs`, `runtime.rs`, `flaminio-io/src/ublk/native_handoff_tests.rs`. |
| S8 upgrade / unsupported state | yes | yes | `docs/upgrade/79-csi-mount-ownership.md`, `TestOwnedLegacyMountsWithoutRecordsAreNeverTouched`, previous-boot tests, `TestNewNodeRefusesBeforeAnyEffect`, `scripts/tools/csi-install-check-test.sh`. The deployed cluster check and the real-API-server admission test are PASS-pending-lab. |

Contract drift: none (meta.proto additive, mirrored in `api/gen/go` and `pb.rs`; socket lines
validated in Rust and Go against shared vectors; full lifetime tuple on conditional detach;
flag defaults match the design; status codes match). Deviation: 79-U7b-4, recorded, awaiting
the human's sign-off. Scope beyond the design's file list is recorded in decisions or this
report. Cosmetic: the spec and design status lines were updated to "implemented".

## Lab

Run 2026-12-10/11 at the user's request (`/ship-spec 79 lab`), with the user's approval to replace
the lab's k3s with upstream kubeadm v1.35.0.

- **`make csi-mount-test`** (local root, at b47152c): pass, 8 required tests, in
  `flaminio/csi:mount-test-20261211080715@sha256:fea971b3…` (Ubuntu 26.04.1, util-linux 2.41.3,
  e2fsprogs 1.47.2) on Linux 6.8.0-138; every `TestRoot*` suite passed (the ublk evidence test
  skips: it needs an authorized scratch host); no mount or loop device left. An earlier run at
  3e3def7 passed its 7 required tests.
- **`make csi-admission-test`** (local, disposable kube-apiserver and kube-controller-manager
  v1.35.0 with etcd 3.6.6, pinned by digest): 126 cases, 126 ok at 9ec66cf, including each
  denial per container class, the node plugin's exemption and its forgeries, mirror Pods, exempt
  agents, Bidirectional outside the node plugin (79-U7b-F-2), missing parameters, type-checking
  with no warning and a negative control, and the install check before and after.
- **Lab Kubernetes** (79-U7b-K-*): `CONFIRM=yes make k8s-uninstall` removed k3s (and the Longhorn
  demo) from fl-a, fl-b and fl-w; `make k8s-up` built kubeadm v1.35.0 (kubelet v1.35.0,
  containerd 2.3.8, flannel over wg0), deleted the bootstrap tokens and wrote fl-a's and fl-b's
  kubelet inventories (`kubernetes-v1.35.0`); `make k8s-smoke` passed. The metadata service
  stayed active throughout. Two lab findings, fixed: unattended-upgrades holding the dpkg lock
  after boot (e9dc64e), and upstream's kubelet package shipping `/var/lib/kubelet` 0775, which
  the node plugin refused (79-U7b-K-19, 7e74f51; the plugin's rule is unchanged).
- **`make csi-deploy`** at 7e74f51: pass. Pre-install `csi-install-check: ok` against 25 live
  system workloads (exempt kube-system/kube-proxy and kube-flannel/flannel); the controller
  identity confirmed; `flaminio-csi-node-paths` applied; the controller, failover controller and
  node DaemonSet rolled out (node plugin 3/3 on fl-a and fl-b, qualified against the real
  kubelet); live `csi-install-check: ok`. Live probe: a tenant Pod with a hostPath at
  `/var/lib/kubelet` is denied by the policy on the real API server. The kubelet-created socket
  directory is `root:root 0755` holding only `csi.sock`; `node-state` is `0700` (79-U7b-F-1).
- **`make csi-test` on the VMs: cannot run.** `make node-up` refuses the data plane on the lab
  VMs ("clock profile refused; qualified physical host and operator clock contract required"):
  since #83 (ADR 0020) the storage node starts only on a qualified physical host, and the lab
  guide forbids a false attestation or a bypass. It ran on the physical servers instead (below).

Run 2026-12-14 at the user's request, on the physical servers rhythm and rhythm-backup
(decisions 79-U7b-P-*, follow-ups §18), with the user's clock attestation of 2026-12-11:

- **`make phys-firewall`, `make phys-up`** (`PHYS_BUILD_ON=local`): pass at 3e64f64. Both
  servers joined the kubeadm v1.35.0 cluster as workers and data nodes (rhythm: the 100 GiB
  image file on a direct-I/O loop device; rhythm-backup: the 100 GiB LV `ssd/flaminio-data` on a
  new RAID1 over its two Micron 5400 SSDs), each data device formatted blank. After every step,
  each server's containers, host settings, published ports and VMs were as before (the Docker
  guard; rhythm-backup's CI runners were paused for the run). `flaminio-io` sha256
  `3f70122b0d0d96e07e13b7be3e21dcfd2feecf696baaa2d1ee5d71d10304908a`.
- **Found by the run, fixed, each with its test:** rhythm's `DOCKER-USER` rule keeps its
  containers off the Internet, so the build runs on the workstation (`PHYS_BUILD_ON=local`,
  79-U7b-P-30); mdadm 4.3 drops the devices after `--` (79-U7b-P-31); the overlay check waits
  for a WireGuard handshake (79-U7b-P-32); csi-test's node affinity used one `matchFields` term
  with two values, which the API server refuses (one term per Node now). Also: rhythm had lost
  the lab's port forwards to its VMs (`iptables` rules are not kept across a reboot), so
  rhythm-backup could not reach them after `mesh up`; `make net-setup` restored them.
- **Metadata service upgraded first,** as the upgrade notes require: the lab's
  `flaminio-meta` was the 2026-11-19 build, which refused the new driver's create ("metadata
  service lacks CheckCreateVolume; coordinated service upgrade is required"). The controller
  was scaled to 0, the failed test claim and its volume deleted, `make meta-up` (sha256
  `76ef1bf73b39cf20f40aa45a7ea7725bbd13ec6fefb536aacca1659cb8fc7145` on fl-a, fl-b, fl-w), then
  `make csi-deploy`: install check ok before and after, the policy applied, the node plugin
  running on both servers (on fl-a and fl-b it exits: no data plane, #83). The other volumes
  (`pvc-950c7516-…`, `vol1`, `volb`) were not touched.
- **`CSI_TEST_NODES="rhythm rhythm-backup" make csi-test`: pass.** Pod Ready on rhythm after
  11 s ("created on rhythm"); volume `pvc-ff28c0f7-9c27-415b-819b-3f8e3baa83fd`, epoch 3120223,
  target rhythm, replicas rhythm+rhythm-backup; moved off rhythm, Ready on rhythm-backup after
  14 s ("verified on rhythm-backup"): provisioned, attached, formatted, written, moved with its
  data intact. The test namespace and volume were deleted afterwards.
- **Not run:** readonly raw block (refused by design in this pull request; its plan is separate),
  and the node reboot with previous-boot records.

## ADRs

- Relied on: 0001–0006 (languages, etcd, Linux baseline, replication) unchanged; 0020
  (physical-clock admission) still governs shared deployment.
- Proposed by the design and accepted with the plan on 2026-11-13: ADR 0021, "CSI mount
  ownership is durable and kernel-corroborated", added as Accepted with its index row. It keeps
  the raw-block readonly gate open with the interim refusal.
