# Issue #15 implementation units

Base: merged main `2ffc555be9dae2f99ce758d32af22cf50b5c9546` (PR #107 / #83).
The published clear spec/design and device-lifetime revision 5 are approved, 2026-11-20.
The older remote `issue/15-volumes-per-node` contains plan commits only; preserve it.
Implementation uses `issue/15-multi-volume-runtime` from current main.

Root coordinates documentation, Makefile, checks and git without reading runtime code.
One fresh implementer owns each ordered unit; necessary caller/export wiring keeps it buildable.

| Unit | Scope | Rules/contracts | State |
|---|---|---|---|
| U1 Engine generations and durable epochs | node engine inputs/outputs/fast-read generations and deadlines/arrivals; IO durable run marks, configuration and current caller wiring | S2–S4/S11/S13; MarkEpoch → durable file/rename/directory sync → Marked before Hello | complete; focused checks, full lint and native bridge pass |
| U2 Shared runtime and device ownership | IO Node/Core/router/registry/engine thread/control/device threads; monotone ids, held identities, trusted records/cleanup; vendored libublk patches | S1–S5/S8/S10/S11; device-lifetime revision 5; no device control under registry/engine locks | complete; focused tests, lint, hygiene and native bridge pass |
| U3 Incremental replica deletion | store batch deletes, replica service durable delete fence and engine deletion turns | S6/S7/S13; max fence before effects, resumable pending delete, shared commit durability | complete; focused checks pass; U5 sentinel model and independent bounded-delete/retry checks pass |
| U4 CSI identity and limits | Go dataplane commands/identity parser, NodeGetInfo, device pin/check/mount verification and error mapping | S8/S9, lifetime revision 5; preserve #83 authorized challenge/proof flow and no old-token fallback | complete; CSI/command tests, race/vet, full lint/hygiene pass |
| U5 Executable models and parser coverage | simulator durable per-volume run marks and caught mutation; shared ID/identity/record parser vectors and fuzz coverage as applicable | S2/S11/S13; independent expected history and retained #83 clock/handoff controls | complete; focused/fuzz checks, lint, sim and contracts pass |
| U6 Operator scripts and measurement harness | guest/host/check/tool scripts, multi-volume and benchmark targets, docs/help | S1/S2/S8/S10/S12; dynamic validated device paths, quoted inputs, no lab execution | complete; focused shell checks and hermetic campaign, archive and measurement fixtures pass |
| Independent acceptance and fixes | private production-shared kernel/FS/runtime seams and full rule matrix; pool diagnostic and terminal-store target teardown | S1–S13; retain #83 authority and ordinary replica-outage waiting | complete; both reproduced failures fixed, all 230 affected tests and Clippy pass without failure exclusions |

Then independent acceptance → full required checks → partitioned code/security review/address
loop → final conformance → PR. Keep one fix commit per review round and wait for the user's merge
before another issue.

Current state: implementation, independent acceptance, incremental application and CI-correction
reviews and final local conformance are complete. All findings are closed. Required physical
qualification remains pending; the pull request stays draft and does not close #15.

## Landed-contract integration

The older plan's standalone-token syntax and startup attach references predate accepted ADR
0020. Preserve #83's current-process signed proof, nonce, strict control grammar, fresh sampling,
permanent clock quarantine, completion permits and refusal of legacy startup/serve paths.
The new generation is the attachment generation; it does not replace the clock generation or
the unpredictable process nonce. #83's existing signature validation stays in force.

Compose the durable run mark with the verified proof and current metadata view before any new
target's Hello. Do not revive the removed unverified token path. Record concrete integration
choices in decisions.md as implementers establish them. #74 privilege separation and #75 QoS
are not landed: preserve their documented second-to-land obligations without inventing APIs.

## Execution limits

No lab, shared disks, live mounts, loop devices, host suspend, VM pause or benchmarking is
authorized. Implement their harnesses and local fake-backend tests. Record S2's 6.8 gate,
held-device/queue-failure checks, raw-block restart matrix, two-volume fio/fault tests and S12
performance measurements as pending. Do not choose the conditional pre-6.9 limit fallback
without the specified gate result, or claim hardware qualification from local fixtures.
