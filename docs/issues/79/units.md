# Issue #79 implementation units

Base: merged main `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935` (PR #110).
Spec/design and both appendices are approved in `decisions.md`, including the published
2026-11-20 snapshot. No approval is inferred from implementation or test results.

One fresh implementer owns each ordered unit. A test engineer adds the unit's regression
checks, then fresh code/security reviewers cover only its new paths/checkpoint delta.
Completed coverage carries forward through later integration; no aggregate re-review.

| Unit | Scope | Rules/contracts | Status |
|---|---|---|---|
| U1 | Additive metadata protobuf/generated Go and handwritten Rust mirror; pure Go use-authority model; Rust initialization model/simulator adapter and shared vectors; default-only constructor wiring | Exact states, profiles, fields, event history and bounds; no service authority enabled yet | complete; I1/I2 resolved by U3a |
| U2 | Go/Rust FLCI signing/verification, purpose-2 FLCH support and bounded parser/fuzz contracts | Exact FLCI/FLCH bytes, claims, signatures and process binding; normal capability semantics retained | complete: independent tests, code/security R1 and contracts; auxiliary G1 resolved |
| U3a | Offline model corrections and shared geometry budget/boundary fixtures | Preserve nonfresh desired identity and same-target Prepare idempotence; B=3072 in Go/Rust; no live header/create authority activation | complete; independent tests/contracts/lint and code/security R1 clear |
| U3b | Metadata header/create identity, atomic use transitions, RPC/auth/needed-client wiring and every ordinary credential-issuance gate | S2–S3/S8; #76/#80 integration; immutable create profile versus permanent effective history; independent public-init issuance oracle | complete: independent normal/race/fuzz/interop/sim, contracts/lint and code/security R1 clear |
| U4 | Engine/daemon operation-bound attachment/status and initialization admission, metaclient calls, direct socket validation/fuzz vectors | S1/S2/S7; #15 full tuple and conditional detach; #83 nonce/run-mark constraints; no ordinary public init attachment | pending |
| U5 | CSI pinned path/mount inspection and native primitives, durable owner/profile store and leaf witnesses | S1–S8 ownership/path/kernel foundations; private state, fsync/flock, no-follow paths and normal unmount | pending |
| U6 | CSI stage/publish/unpublish/unstage recovery state machine, controller profile/create/prepare and node initialization flow | S1–S8 including all crash boundaries, one-shot format start, exact retry and cleanup; readonly-block interim refusal | pending |
| U7 | CLI/startup and pinned kubelet deployment/admission/RBAC wiring; image/loop conformance harness; upgrade/lab/help/ADR records | Accepted cleanup appendix and ADR proposal; qualified v1.35.0 profile, shipped tools and release evidence | pending |

## Integration constraints

- #15, #76, #80 and #83 are now merged. Reuse their current contracts; historical references
  to those dependencies as unimplemented are planning snapshots, not permission to rebuild them.
- U1's Rust metadata protobuf mirror is hand-written `flaminio-metaclient/src/pb.rs`; update
  it explicitly alongside generated Go and default-only constructor wiring.
- Preserve existing protobuf tags. If an approved additive tag is occupied in the merged base,
  report it before editing and record a compatible unused-tag adjustment; never renumber a
  released field. Do not silently change FLCI/FLCH or control-socket grammar.
- Missing/legacy metadata is Unknown, never FreshFs. U1 introduces types/model/contracts;
  U3 enables authority only with the complete transaction and ordinary-issuance gates.
- No per-I/O metadata RPC or lock, replica-store format or steady-state membership change.
- The raw-block readonly choice is explicitly deferred by the user's approved decision.
  Implement the interim `FailedPrecondition` before exposure; do not invent a mechanism,
  use global BLKROSET or claim that release gate is resolved.
- Shared deployment remains subject to ADR 0020 physical-clock admission. Independent owned
  disposable image/mount checks must be distinguished from full admitted-node qualification.

Progress, test evidence, findings and exact review checkpoints are recorded in `report.md`.
