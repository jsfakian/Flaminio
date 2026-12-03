# Issue #79: review choices — draft

## Approvals

- **Spec:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Design:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Spec:** approved by Ioannis Sfakianakis, 2026-11-20, of the published clear snapshot (`docs/issues/publication-2026-11-20.json`, content_sha256=`d6dfc00934502cfe198187a7b8d2d3df75e6420701988ef6988b5c6af03361f3`).
- **Design:** approved by Ioannis Sfakianakis, 2026-11-20, of the same published clear snapshot.

Approved with the recommended answer to each open question (see Settled at approval). The 2026-11-20 approval covers the published clear post-review text (including every plan-review fix recorded after the earlier 2026-11-13 approval, where present). Nothing is implemented yet.

## Settled at approval

- **Ownership direction** ([ADR proposal](adr-proposal.md), Decision proposed and Options): the
  Proposed choice, persistent intent plus live kernel evidence, with its stated consequences
  (state loss can block operations until quiesced reconciliation; unprovable leaves may remain).
  The [ADR proposal](adr-proposal.md) is accepted with the plan.
- **Initialization authority** ([initialization contract](initialization-contract.md), the whole
  Proposed contract; [design](design.md), Ownership and crash boundaries): accepted as written,
  including the R2 scope amendment that adds permanent metadata use state, its RPCs and per-method
  authorization to #79, and its rule that an uncertain Start or an initialization daemon restart
  needs quiesced manual recovery, never another format.
- **Kubelet cleanup profile** ([kubelet cleanup contract](kubelet-cleanup-contract.md), the whole
  Proposed R2 contract; [design](design.md), Access and cleanup): accepted as written. The initial
  supported profile is upstream Kubernetes v1.35.0 with its path templates and deployment
  enforcement; other kubelet versions need a new pinned-source qualification.
- **Raw-block readonly mechanism** ([spec](spec.md), Open questions; [design](design.md), Access
  and cleanup; [ADR proposal](adr-proposal.md), Decision proposed): no recommendation in the plan.
  Settled 2026-11-13 (user's instruction): neither is chosen in this plan; a later plan chooses
  before S5's raw-block readonly is implemented, and it stays a release gate for #79 (see below). Until a tested mechanism is approved, the
  design's interim rule holds: readonly block publish returns `FailedPrecondition` before
  exposure, never a global `BLKROSET` on the shared device.
- **Not settled here:** the plan depends on #15's shared device-lifetime amendment (`8af7aeb`) and
  #83's fresh-process contract (`5a2fcd8`); each is accepted, or not, with its own issue's plan.

## Settled at the user's instruction of 2026-11-13

- **Raw-block readonly mechanism:** neither a per-publication device mechanism nor an explicit
  restriction is chosen in this plan; a later plan of #79, with its own proof (and an ADR if the
  mechanism needs one), chooses before S5's raw-block readonly enforcement is implemented, and
  the choice stays a release gate for #79. Until then the design's interim rule holds (readonly
  block publish returns `FailedPrecondition` before exposure, never a global `BLKROSET` on the
  shared ublk device), and the intent's and S5's promise stand. Recommended by Claude, no
  recommendation in the plan: deferred because the one choice available without a proven
  mechanism, an explicit restriction, would narrow S5's readonly for both block and filesystem
  and the issue's consistent block and filesystem handling.

## Choices resolved in R1

- **R1-S1/S6:** retain incarnation access/format history beyond path retirement; reject raw/fs
  profile conflicts and all other stages/effects before probe/format. Persist format-start and
  fail closed on uncertain completion rather than introducing automatic format repair.
- **R1-S2/S3:** depend on #15's concrete shared lifetime profile at 8af7aeb. Authoritative
  device-info/open/device-info compares all expected identity; detach is conditional at daemon
  execution. Legacy lifecycle effects fail closed, without changing old callers' wire formats.
- **R1-S4/S5:** normal unmount closes mounted-root FDs and uses a trusted pinned parent/path
  under exclusive cooperative namespace mutation. Preserve ambiguous leaves after interruption;
  persistent inode/type evidence cannot authorize an unlink without the original live witness.
- **R1-S7/S8/C3:** daemon-side ID grammar, effective readonly for both modes and the full built-
  image ext4-loop lifecycle are required, with adversarial cases mapped in design tests.

These are review fixes to draft contracts, not evidence of implementation or human acceptance.
Raw-block readonly mechanism/support: Settled 2026-11-13 (user's instruction): neither is chosen
in this plan; a later plan chooses, and it stays a release gate (see below).

## Choices resolved in R2

- **Review79-R2-C1:** replace R1's unspecified trusted history inventory/local profile authority
  with permanent metadata use state atomically created for new volumes. FreshFs and one-shot
  Start CAS are the only format authority; raw/unknown/legacy/import/restore never grant it.
  This explicitly amends intent's metadata exclusion and requires per-method auth, an executable
  model with caught mutants, and coordinated #76 fullidentity/#80 budget integration. No new
  steady-state metadata RPC/lock is introduced; shared #15 lifetime remains unchanged.
- **Review79-R2-C2:** replace vague cooperative ownership with upstream kubelet v1.35.0's verified
  executor/path/teardown contract, concrete admitted-writer restrictions and startup profile checks.
  Preserve normal successful parent-relative unmount; arbitrary trusted root mutation cannot be
  atomically fenced by Linux6.6 umount2 and is explicitly outside that deployment contract.
- **Review79-R2-S3:** fsync unbound operation intent before metadata/daemon attachment, persist
  returned epoch, then bind authoritative lifetime before probe/effects. New daemon operation
  wrappers make lost replies recoverable without adopting/detaching a different entry. An unknown
  Start outcome intentionally blocks automatic formatting and requires quiesced maintenance.

These supersede only the stated R1 assumptions. All architecture remains Proposed/unaccepted;
implementation/conformance remain unresolved, not approvals or test results. Raw-block readonly:
Settled 2026-11-13 (user's instruction): neither is chosen in this plan (see below).

## Choices resolved in R3

- **Review79-R3-C1:** require a named public-init admission bypass mutant and an independent
  event/history oracle; forbidden ordinary credential issuance fails even when another layer still
  blocks the resulting public attachment. Do not test a gate by reusing its own predicate.
- **Review79-R3-C2:** remove unused local authority_revision; no RPC returns it. Keep authoritative
  epoch/operation/nonce locally and keep conditional header-revision transactions at the service.
- **Review79-R3-S3:** compose required Proposed #83 fresh-process contract at5a2fcd8 exactly.
  First Reserve stores nonce and mints purpose2 FLCH only after the new epoch CAS; same Reserved
  op/node/epoch/nonce can recover credentials, changed daemon nonce cannot. Same-daemon plugin
  restart remains supported; init daemon restart requires quiesced manual recovery. Normal
  ReadyFs/Raw recovery obtains fresh Attach epoch/purpose1 FLCH. No FLCT/FLCI wire change.

These remain draft review corrections, not acceptance or proof that planned tests have run.

## Implementation integration (U1)

- Base is merged main `0e9b3288dd2e0f3c8cc5a3c5b2ef8f5410ade935`, after PR #110. The #15,
  #76, #80 and #83 dependencies are implemented; their historical unimplemented references in
  approved planning text do not justify recreating or weakening the landed contracts.
- All approved additive protobuf tags are free in this base. Preserve the exact fields,
  shared request/response messages and Unknown-zero semantics. Scoped `buf:lint:ignore`
  comments cover only the frozen RPC shared-name/uniqueness and enum-zero naming conflicts;
  global lint rules remain enabled.
- Rust's metadata protobufs in `flaminio-metaclient/src/pb.rs` are hand-written prost types.
  U1 aligns them explicitly with the additive schema and supplies Unknown/None defaults to
  existing constructors; merely ignoring unknown fields during decode is not wire parity.
- Snapshot revision is server-internal CAS context, not a local authority revision or RPC
  field. Prepare returns no credential permission in any state; its response has no credentials
  and it has no daemon nonce. Actual ordinary handoffs still require the later fresh Attach.
- **Reserve replay:** if Reserve observing epoch 11 commits Reserved at epoch 12 and loses its
  reply, repeating stale expected epoch 11 refuses without mutation or credentials. Exact-op
  Get with expected epoch 0 recovers the stored epoch without credentials; the same operation,
  node and process nonce may then recover credentials using observed epoch 12 while that is
  still the current header epoch. No second reservation or epoch advance occurs. CSI request
  recovery performs this readback rather than treating stale RPC success as authority.
- **Completed Finish replay:** the original ReadyFs operation history retains its initialization
  epoch, node and nonce. A replay must observe the current header epoch and still match the
  current target and retained operation/node/nonce. After a normal same-node move from epoch
  12 to 13, stale expected 12 refuses; refreshed expected 13 may acknowledge the completed
  operation without mutation, credentials or another Start permission, retaining history epoch
  12. A target change to another node refuses the old node's Finish even at observed epoch 13.
  This composes repeated-Finish acknowledgement with the appendix's current-target/observed-
  epoch checks; lost Finish can also be reconciled by reading ReadyFs directly.
- Shared model test vectors use a neutral numeric DTO and explicit nonce bytes, independent
  of Go/Rust model serde representation. It is a test fixture format, not a storage/wire schema.

U1 does not enable header/service initialization authority. Persistence, transaction/auth and
all ordinary credential-issuance gates are implemented together in U3. The user's separate
raw-block readonly decision remains deferred with the approved interim refusal.
