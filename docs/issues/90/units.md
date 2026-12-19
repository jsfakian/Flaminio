# Issue #90 implementation units

Base: `origin/main` at `43c0d99bf27d8277b2ace39b627287d51a5e2f26`.
Spec and design are approved in `decisions.md` (published 2026-11-20 snapshot). No approval is
inferred from implementation or test results.

The design is too large for one agent. One fresh implementer owns each ordered unit. Tests come
after the units, then the review loop covers each unit's paths. Completed coverage carries
forward.

| Unit | Scope | Rules and contracts | Depends on |
|---|---|---|---|
| U1 | Additive metadata protobuf, generated Go, handwritten Rust metaclient mirror, shared wire/budget fixtures | [wire-contracts](wire-contracts.md), [budgets](budgets.md), [contracts](contracts.md) public types | none |
| U2 | `meta/domain`, `meta/kv`: ReplicaRef, store lifetime, placement refs, gates, tombstone root/ref/index records, capacity charges | S1, S4, S7; [contracts](contracts.md), [budgets](budgets.md) | U1 |
| U3 | `meta/service` registration, placement, bootstrap grants, replacement, cleanup, migration RPCs and per-method auth | S1–S8; [contracts](contracts.md), [migration](migration.md), [budgets](budgets.md), [local-target-contract](local-target-contract.md) | U2 |
| U4 | `flaminio-repl` bootstrap/roles/frontier, simulator checker and named caught mutants | S2–S6, S9; [core-design](core-design.md) | U1 |
| U5 | `flaminio-net` identity frames/sessions and bounded queues | S2, S3; [wire-contracts](wire-contracts.md), [budgets](budgets.md) | U1, U4 |
| U6 | `flaminio-node` remote and synthetic local Hello, store UUID, grant callbacks, session identity | S1–S3, S6; [core-design](core-design.md) | U4, U5 |
| U7 | `flaminio-io`, disktool, agent, CSI local-target/LID admission, CLI diagnostics | S1, S2, S7, S8; [local-target-contract](local-target-contract.md) | U3, U6 |
| U8 | Protocol, architecture §10.1, README, lab guide, follow-ups, Makefile help, CLI text | Design Lab and documentation | U7 |

## Integration constraints

- #13, #51, #58 and #72 are not implemented on this base. Last-to-land hooks apply only when
  that feature is present. Unsupported snapshot/root/capacity profiles refuse before allocation.
  Do not invent those mechanisms or wait for them for ordinary identity-only operation.
- #15, #76, #79, #80 and #83 are merged. Compose with their current contracts; do not rebuild
  them. Preserve existing protobuf tags. If an approved additive tag is occupied, stop and
  report it; never renumber a released field.
- No on-disk format change. Existing UUID and fence records suffice.
- Steady-state I/O and heartbeats take no metadata round trip and no new lock.
- Activation refuses mixed-version identity-unaware writers. No silent legacy projection trust.
- Do not implement cloud claiming, force promotion, or #45 recovery stages.
