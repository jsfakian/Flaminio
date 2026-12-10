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
| U4 | Engine/daemon operation-bound attachment/status and initialization admission, authoritative metadata reads, direct socket validation/fuzz vectors | S1/S2/S7; #15 full tuple and conditional detach; #83 nonce/run-mark constraints; no ordinary public init attachment | complete: code/security R2 clear; R1-1 fixed; lint/test/contracts/native normal+race pass |
| U5a | CSI pinned paths, bootstrap/session types, strict mount inspection/complete device-use snapshots and held-device/conditional-detach foundations | S1/S2/S6/S7; exact profile mapping, no-follow parents, bounded kernel evidence; no lifecycle activation | complete: independent tests; I1 and R1–R3 fixed; code/security R4 clear; root-gated tests not yet run |
| U5b | Durable owner/incarnation-profile store, strict schemas, fsync/flock and original leaf-witness bookkeeping | S2/S3/S6/S7; exact path phases and monotonic corroborating init progress; no cached grant | complete: independent tests; R1 fixed; code/security R2 clear; root-gated tests not yet run |
| U5c | Native detached mount/attributes/move, held-FD tool execution, private pinned probe error contract and normal unmount primitives | S3–S7; qualified session, verified sources, complete error-distinguishing probe, close mount-root references, no lazy/force | complete: independent tests; R1 fixed; code/security R2 clear; root-gated tests not yet run |
| U6a | Capability normalization and controller create/profile/prepare integration | S1/S3–S5; immutable profile identity, supported single-node mode table and target placement | complete: independent tests; R1 records; code/security R2 clear; controller flag off until U7b |
| U6b | Complete coherent node stage/publish/unpublish/unstage recovery and consumed Go operation clients | S1–S8; every crash boundary, one-shot format, exact retry/cleanup and readonly-block interim refusal | complete: independent tests; code/security loop 5 rounds + one user-approved record round, clear; lifecycle unset until U7b, which activates all four RPCs together |
| U7a | Production kubelet-profile/inventory/live API validation, exact mapping and admission/RBAC policy | Accepted cleanup appendix; qualified v1.35.0, protected identities, minimum read-only API scope | complete: independent tests (I1, I2 fixed); code/security R3 clear; not wired until U7b |
| U7b | CLI/startup/deployment activation, shipped CSI image/owned-loop conformance harness and release documentation | Complete profile and lifecycle wiring before activation; image/admission evidence, upgrade/lab/help/ADR records | complete: independent tests (I1 fixed); code/security R2 clear; harness, admission integration and qualified-node deployment not run (lab pending) |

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

- U6 consumes the U5 primitives' settled contracts (decisions 79-U5a-*, 79-U5b-*, 79-U5c-*):
  derive effective readonly as request OR reader-only before calling them; treat
  `errUnattributedHolder` as in use (refuse, never retry silently or proceed); treat
  `errUnverifiedMount` with evidence as untrusted and roll back only through `unmountOwned`'s
  recorded-evidence comparison; create owners reserved_unbound and move phases forward only;
  publications inherit their stage's operation; hold a per-volume exclusion across a device-use
  snapshot and the action it authorizes.

- U6b wires `checkPublication` (79-U6a-3) into NodePublish.
- U7b activation is all or nothing (79-U6a-R1-1): no release or deployment runs the U3b
  metadata service with `Controller.UseAuthority` or the U6b node lifecycle off, since
  filesystem volumes published that way are sealed Raw for good; the flag is not an operator
  toggle that defaults to off. Do not deploy intermediate builds of this branch to a cluster with
  filesystem volumes to keep.
- U7b's activation procedure quiesces in-flight CreateVolume and upgrades the metadata service
  before turning the controller flag on (79-U6a-R1-2).
- U7b's release and upgrade notes list the requests now refused even with the flag off
  (79-U6a-R1-3): non-allowlisted mount flags such as `discard`, `ro`+`rw`, two atime modes, `rw`
  under readonly, any `volume_mount_group`, mixed block/filesystem requests.

- U7b's admission integration test on a real API server (79-U7a-R1-8) must show, per container
  class (containers, initContainers, ephemeralContainers), each denial: privileged, hostPID,
  SYS_ADMIN/SYS_PTRACE/ALL including lowercase and the `CAP_` prefix, hostPath and
  Bidirectional; the node plugin exemption and its forgery cases (79-U7a-R1-4: a node-identity
  Pod created by another user, an ephemeral container added to the node Pod); mirror Pods
  created by a node versus by a tenant; exempt agents near, at and under the kubelet root and
  the denied host trees; missing parameters denying; and the policy type-checking against the
  Pod schema with no cost-estimate rejection.
- U7b's lab install records the inventory of the cluster's privileged and hostPath system
  workloads and their exemptions, and runs `scripts/csi-install-check.py` against the live
  cluster before applying the policy (79-U7a-R1-7). That run also compares the ConfigMap's
  `kubeletRoot` with the node DaemonSet's `--kubelet-root` and each node's inventory
  (79-U7a-R1-6). An exemption never permits a hostPath at `/`, `/proc` or below it, `/sys`,
  `/run`, `/var/run`, `/var`, `/var/lib` or overlapping the kubelet root, so workloads needing
  those (other CSI node plugins, node-exporter-style agents) cannot coexist with this policy
  (79-U7a-R2-4).
- U7b's install confirms the cluster's DaemonSet controller authenticates as
  `system:serviceaccount:kube-system:daemon-set-controller` or `system:kube-controller-manager`,
  the identities fixed in the policy; on any other the node plugin's Pods are refused (fail
  closed) and the policy must not be used there until a superseding plan change (79-U7a-R2-3).

- U7b's operator and release notes name the way out of the other-namespace refusal
  (79-U6b-10, R2-1, R3-1, R4-1): when NodeUnpublish or NodeUnstage keeps returning
  FailedPrecondition "quiesced reconciliation is required" for a current-boot record from
  another mount namespace whose device lifetime is still live: first unmount every mount of the
  volume (publications and stage) in that other mount namespace and confirm nothing else uses the device, then end the device lifetime
  (detach the exact recorded operation through the daemon), then retry. Unmounting alone is not
  enough: while the lifetime is live the record stays and the call keeps refusing. Detaching
  before the unmount pulls the device from under a live mount, the harm R3-1 refuses, and no
  check guards a manual detach. Once the operation's status is none, the next NodeUnpublish or
  NodeUnstage retires the record (79-U6b-R5-1). U7b names the exact daemon command.

Progress, test evidence, findings and exact review checkpoints are recorded in `report.md`.
