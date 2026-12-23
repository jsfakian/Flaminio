# Issue #90 — decisions

## Approvals

- **Spec:** approved by Ioannis Sfakianakis, 2026-11-20, of the published clear snapshot (`docs/issues/publication-2026-11-20.json`, content_sha256=`c8126d6e64c1c2d9f9be994e55656aa6689949e8a63165129adb2f03ec1bad54`).
- **Design:** approved by Ioannis Sfakianakis, 2026-11-20, of the same published clear snapshot.

The 2026-11-20 approval covers the published clear post-review text (including every plan-review fix recorded after the earlier 2026-11-13 approval, where present).

## Current status

The dedicated tracker move was authorized by the user; #90 exists. Spec and design of the
published clear snapshot are approved 2026-11-20 (see Approvals). That approval is
implementation permission for this issue's plan, which is implemented on
`issue/90-store-incarnation-authority` ([report](report.md)); accepting any ADR remains a separate
ship-spec step. No #61 review round is relabeled as a #90 review.

## Historical source approvals — provenance only

At #61 source commit `5696573a126c0abe26347d3c9700e557489613cf`:

- **Spec:** Ioannis Sfakianakis approved on 2026-11-13.
- **Design:** Ioannis Sfakianakis approved on 2026-11-13, including its issue-local ADR.
- **Enrollment policy Q1:** administrator-reviewed evidence under maintenance binds only known
  unchanged original stores; ambiguous/missing/replaced legacy provenance remains quarantined.
- **Source Q2:** same-node replacement uses full reconstruction and earned store refs; the
  source claimed a shared #72 ReplicaRef/protocol-v2 ABI. The actual dependency plans do not
  contain that shared ABI, and it conflicts with #51/#58 bytes. That historical wording is
  recorded here, not accepted as the corrected #90 contract.
- **Tracker split:** the shared store-identity root cause belongs in a dedicated issue used by
  #45 recovery and #61 cloud policy. The authorized move created #90; #61 remains composition.

## Proposed corrections after source review

Actual predecessor reviews are `/tmp/flaminio-61-r1-code.json` and
`/tmp/flaminio-61-r1-security.json`, reviewing the source hash above. They are findings to fix,
not #90 approvals or #90 review rounds. Dependency snapshots remain read-only; parent report
records actual hashes and the fresh #90 review will verify them again.

- **C1/SEC06/SEC08:** #90 owns ReplicaRef and the composed identity wire profile, exact cleanup
  schemas and byte budgets. Existing #51/#58 schemas remain read-only; second-to-land code
  applies the explicit profile/vector hooks. No claimed #72 ABI or deferred budget calculation.
- **C2/SEC01/03/05:** immutable bounded per-session role grants, current metadata Check,
  durable-fence callbacks and new Hello for added operations; full current/history/root frontier
  rechecked at join. These are concrete mechanisms in core-design.md, not future release gates.
- **C3/SEC02/07:** exact ref/lifetime cleanup auth and all gate/mode comparisons determine the
  recomputed transaction caps in contracts/budgets, including producers, validators and models.
- **C4/SEC09:** one service-owned lifetime survives forget/UUID ABA, binds #52 source proof and
  #72 observations/admission; replacement conservatively charges old and new copies.
- **C5/SEC04:** pure bootstrap/replacement state/events/actions, independent per-rule simulator
  checks and named caught mutants, real remote/local adapters, bounded grants and fair reserved
  metadata control capacity. Resource deadlines do not create epoch/fence authority.
- **C6:** migration.md defines durable administrator-only inventory/enroll/verify/activate APIs,
  provenance/quarantine, bounded CAS batches and restart/lost-reply behavior. Policy history
  does not imply these newly specified mechanisms were approved.
- **SEC10:** qualified physical fixtures are required for production under #83; separately
  authorized pre-#83 VM reformat is exploratory and cannot be claimed as production evidence.

No force promotion, below-minimum exception, cloud classifier/claim policy, same-UUID rollback
claim or active ADR modification is introduced. Future feature hooks apply only to implemented
profiles; ordinary identity-only operation does not wait for unrelated future mechanisms.

## Proposed fixes from actual #90 R1 at 98390ae

The first full #90 code/security reviews read commit
`98390ae141d287ec9e8e7443bac6389bd3ade9f7`; their actual findings are recorded by the parent,
not new approvals. These corrections remain unapproved.

- **R1-C1 / SEC90-R1-01:** durable per-chunk/ref initial pending authority is distinct from
  retained create_operation. Actual create/fence completion precedes a bounded metadata earning
  CAS; new Hello obtains MEMBER and consumed INITIAL never recreates an absent earned chunk.
  Separate independent simulator checks catch early earning and consumed-initial replay.
- **R1-C5:** proven FE0 ordinary/snapshot volumes retain their existing data/fences/history,
  use a persisted immutable legacy LID and explicitly versioned signed token/profiles, and skip
  destructive prior-incarnation cleanup. No arbitrary positive epoch rebase or old token fallback.
  Positive-only root/export modes on FE0 explicitly quarantine/refuse, not silently break I/O.
- **SEC90-R1-03:** an administrator can correct a converted item by original/current hash and
  revision/evidence CAS, preserving charges and provenance receipts. Correction/changed observation
  invalidates verification generation and requires a complete rescan; READY is immutable.
- **R1-C2 / SEC90-R1-02:** migration consumes bounded tombstone root/ref-row items and bounded
  legacy source projections defined by contracts.md, never a whole unbounded union.
- **R1-C2 / SEC90-R1-02 (storage/list):** schema3 tombstone roots, exact-ref charge rows and indexes have explicit value/key/transaction caps. Build and legacy conversion stream bounded units; list and sweep bound examined keys, calls, results and bytes. No volume-wide exact-ref array or whole-prefix response remains.
- **R1-C3:** retain #76 proof-scoped delete-only unpublished rollback, private-root revocation and orphan collection under NOSPACE. Exact mode/header/root/key revisions prove these deletes cannot change live authority; all live ref/ledger mutations remain gated. Independent model/mutant and isolated real-etcd alarm cases test the exception.
- **R1-C4:** #45 remains authoritative for own-IO/admin-only heartbeat, atomic node-state plus TTL operations and lease registration by committed revision. #90 adds exact UUID/generation and mode comparisons without reviving agent heartbeats or a single-put replacement API.

## Proposed fix from actual #90 R2 at c734bac

- **SEC90-R2-01:** [local-target-contract.md](local-target-contract.md) owns the missing
  whoever-lands-second FE0/LID integration with the canonical #15/#79/#83 technical snapshots.
  Existing FLCH134 signs the current process nonce and exact FLCTv3 hash, preserving new-epoch
  issuance/ran_epochs. Paged AttachIdentityVolume adds nonce12/handoff5 without reusing its
  existing revision fields. Versioned device-info/detach/status and schema2 normal intent compare
  exact LID alongside every existing lifetime field. Normal/paged CSI acceptance, stale LID/
  handoff, restart and lost-reply tests are explicit; legacy fresh filesystem initialization
  remains refused. This is an unapproved draft correction, not dependency/ADR acceptance.

## Settled during U1 implementation

- **Tombstone.pending28 name:** contracts.md names the identity field `bool pending28`. The
  released message already has `repeated string pending = 3`. Protobuf field names must be
  unique, and a released field is never renamed. Tag 28 stays `bool`; the protobuf name is
  `pending_ref`.

## Settled during U3 implementation

- **identity-mode `operation:null`:** migration.md stores `{mode,operation:uuid16|null,generation}`.
  U2 `DecodeIdentityMode` used the shared strict decoder that rejects every JSON null, so the
  encoded LEGACY/ACTIVE record could not be read back. The decoder now accepts `operation:null`
  and still requires the field; ENROLLING still requires a canonical operation UUID.

## Settled during U6 implementation

- **ReplicaCore fence after identity Ready:** core-design requires a durable fence before
  Fenced/Ready, and `still_fenced_at` reads `ReplicaCore::fenced`. U4 `install_session` records
  the identity session and grants but does not raise `CoreVol.fenced`, and identity Hello is
  dropped by `handle`. The node adapter therefore calls a new `ReplicaCore::raise_fence` after
  the store fence is durable, before installing the Ready session.
- **AcceptedIdentity retains the Hello token:** OpenReplicaGrant requires the raw capability
  token. U5 `AcceptedIdentity` kept only verified claims, so U6 adds the token bytes to that
  accepted session. The token is still not a grant and is never reused across processes.
- **REJOIN dirty resync needs Digest, Write and Settle:** core-design allows ordinary dirty
  resync on a REJOIN grant and reserves Read/Digest/Mapped *as authority* for earned
  membership. U4 `ReplicaCore::handle` admitted Digest, Write and Settle only for MEMBER, so
  a rejoining replica dropped the Digest compare, live writes and Settle that protocol §7
  sends to the joiner. Those requests now follow the REJOIN/destination grant; client Read
  remains MEMBER-only.
- **Role change re-Hellos without failing the replica:** core-design closes a session whose
  allowed roles change and opens a new Hello. `Target::fail_peer` would shrink the ISR, so
  U6 adds `Target::rehello` to drop the session and Hello again without treating the replica
  as failed. An ISR member whose Hello is still in flight is not a lost replica: the existing
  "no open session" shrink would otherwise remove a joiner as soon as its REJOIN grant is
  replaced by MEMBER.
- **INITIAL reopen retries Hello immediately:** Bootstrap refuses the first Hello with
  `initial_complete_reopen`. The target must Hello again for MEMBER. Waiting for the request
  timeout would stall attach, especially under the tests' quiet timing, so a refused Hello
  that never became Ready re-Hellos at once.
- **A higher durable fence still answers Stale:** Bootstrap refuses `stale`/`fence` before
  mutation. The replica adapter answers `Frame::Stale` with the durable fence so the target
  deposes, matching the previous Hello path and wire-contracts.
- **Local Ready sessions release admission:** synthetic local Hello activates the same
  per-peer/volume caps as a remote Ready session. Closing, replacing or re-Helloing that
  local session releases the reservation; otherwise role refresh exhausts the peer cap.
- **Attached waits for local MEMBER Ready:** identity Hello is asynchronous. Publishing
  `Attached` on the durable mark, before INITIAL reopen and MEMBER Ready, lets client writes
  queue behind reconciliation Settle and breaks held-group staging. The mark still starts
  Hello; `Attached` is published only after the local MEMBER session is Ready and that
  reconciliation is flushed.

## Settled during U7 implementation

- **Identity GetVolume omits legacy replica names:** budgets.md requires identity-enabled
  responses to omit every legacy node projection. After activation, GetVolume therefore
  returns `replica_refs`/`isr_refs` and empty `replicas`/`isr`. U6 left the engine reading
  only the legacy name arrays, so a U7 attach cannot start a target. The engine now takes
  membership from exact refs when `identity_schema=2`, and still accepts the legacy arrays
  on pre-activation and test fixtures.
- **Paged attach is assembled before the target starts:** GetVolume/Attach refuse
  `paged_legacy` volumes. U7 CSI and the daemon therefore use AttachIdentityVolume and
  ReadIdentityVolumePage, discard a conflicted candidate, and obtain a fresh Attach epoch.
- **FE0 handoff verifies FLCTv3:** local-target-contract keeps unchanged FLCH134 over the
  exact FLCTv3 hash. The previous strict handoff refused every first_epoch 0 token, which
  would make proven FE0 attach impossible. Verification now accepts FLCTv3 with a nonzero
  LID and still refuses first_epoch 0 without that profile.
- **Proven FE0 Prepare/Attach use the enrolled LID:** #79 use snapshots treated FirstEpoch 0
  as an unavailable incarnation, and PrepareVolumeUse rejected a zero first epoch. That
  blocked local-target-contract's FE0 Prepare/normal Attach. Use snapshots now admit
  FirstEpoch 0; Prepare and Attach still require the enrolled nonzero LID and still refuse
  FE0 fresh-filesystem initialization.
- **Identity cleanup is own-node IO or administrator:** contracts.md refuses agent
  ListTombstones/ConfirmDeletion and node-only requests after activation. The CSI node
  plugin authenticates as agent, so it cannot sweep. Own-node IO lists the opened
  ReplicaRef, deletes local replicas, and confirms with the listed revisions. Administrator
  CLI lists with generation 0; confirm uses own-node IO or administrator and the current
  observed generation.

## Settled during test-failure repair

- **Verify treats a header RF count as geometry:** schema2 `IdentityHeader` embeds
  `domain.Header`, whose JSON `"replicas"` is a number. Enrollment verify refused that
  number as node-only authority. Verify now treats only leftover node-name arrays and
  maps as node-only projections; a numeric RF count is not authority.
- **S1 forget/recreate waits for #13 ForgetNode:** spec S1 and design require the
  service-owned store lifetime to survive node forgetting and recreation. This base has
  no `ForgetNode` RPC and never deletes `nodes/<id>`. Heartbeat expiry removes only
  `alive/<id>`; the node record and `store-lifetime/<id>` remain, and re-register keeps
  the generation. Permanent ForgetNode, its charge waiver and cleanup stay with #13.
  #90 does not invent that waiver. Lifetime retention across the existing expiry and
  re-register path is covered by `TestIdentityLifetimeSurvivesHeartbeatExpiryAndReregister`.

## Settled while fixing implementation review round 1

- **A failed endpoint loses the client's preference (R1-D-M1):** one metadata RPC tries at most
  two endpoints within 6s (core-design.md). Preference used to move only on success, so with the
  first two of three endpoints dead every call retried those two and never reached the third.
  A failed endpoint now hands the preference to the next one; the per-call limits are unchanged.
- **Idle metadata workers recheck admission every 50ms (R1-D-H3):** with several workers, one
  waiting for a call would otherwise hold Busy answers and outlive a clock quarantine.
- **First I/O on a new volume can wait for a refresh:** client I/O stays refused until a metadata
  view shows no pending initial copy (R1-R-H3). The target learns that at its periodic refresh,
  2s by default, not at the moment the last copy is earned. This is safe and bounded; an earlier
  refresh would be an optimization and is not part of #90.
- **Interop fixtures use store identity:** `make contracts` stopped before its interop steps, so
  their pre-identity assumptions went unnoticed. The maximum-geometry fixtures use the B90 caps,
  replies and ISR changes use exact refs, heartbeats name the opened store, and the clock-handoff
  engines register their formatted store and create their initial copies.
- **Name-based create, delete and tombstone helpers are removed:** identity replaced their only
  callers, and `make hygiene` refuses unused code.

## Settled while fixing implementation review round 2

- **A header counts its quarantined chunks (R2-M-1, R2-M-3):** `quarantined_chunks`, beside
  `quarantine`, which names the header's own item. The volume is available when neither is set, so
  each correction lifts only its own cause. A chunk is quarantined only after its header is
  converted: a batch holding both stops before the chunk, and the next one takes it.
- **A quarantined item's source is saved once (R2-M-2),** for headers, chunks and create plans, the
  kinds a correction rebuilds.
- **A drain passes volumes it cannot read (R2-C-1)** and reports them. CheckDrain counts a
  quarantined chunk that names no replica against every node: its copies may be there, so no node
  is certified empty until it is corrected.
- **Shared wire fixture (R1-M-M9):** snapshot and root payloads belong to #51 and #58, which define
  their canonical bytes, and FLDT vectors stay with the handoff tests. Bootstrap refusals are
  checked by the engine and replica tests, not by the fixture.

## Settled while fixing the conformance check

- **Cleanup of released copies is part of #90,** as the user decided: a chunk's two release slots
  would otherwise fill and stop its moves. The node sweeps every 30s, 64 chunks to a
  confirmation. #13 keeps old copies that no record names, and `ForgetNode`.
- **A release needs no age limit and no fence holder:** safety comes from the chunk records'
  listed revisions, which the confirmation names, and from the replica's own sessions, not from
  time. Header, gate, mode and lifetime are read by the confirmation and only guard its own
  transaction, so the listing carries no header or gate revision (contracts.md corrected).
- **A quarantined tombstone is not cleanup authority:** it is not listed and cannot be confirmed.
  Pending deletions must finish before enrollment; otherwise the volume's name stays blocked.
- **A placed move destination is granted MOVE_DEST.** core-design.md said REJOIN, protocol §7
  MOVE_DEST. REJOIN never creates a chunk, so no move could finish. The target copies such a
  destination in full, so the wider role cannot promote an empty copy.
- **Withheld chunks:** a chunk on a node's lost store is left out of the new store's session until
  its replacement begins, whether or not its ISR still names the store, instead of refusing the
  whole session. For that chunk the target treats the node as failed. Otherwise two nodes that
  both lost a store deadlock, and one chunk without a source stops the node's others (R7-S-1).
- **A refused replacement waits for the next refresh,** 2s by default, behind the other chunks
  (R7-C-1).
- **`initial_operation` is kept after the initial copies are earned;** only `initial_pending_refs`
  forbids a move, replacement or release.
- **Metadata calls take turns by volume** within their class, and in order within a volume.
- **Memory snapshots of one revision share an image** when their key counts also match: expiry
  removes keys without a new revision.
- **Status is a client command:** `flaminio-meta stores` computes the report from the nodes and
  volumes an administrator can already read. It adds no RPC and prints no token or grant.
- **`enroll-store` reads keys and digests as it prints them (base64);** digests also in hex.
  It read cursors in hex only, so an inventory of more than one page could not be finished from
  its own output.
- **Known limits:** a move or replacement whose destination store is lost before it joins cannot be
  cancelled, and a store that is gone never confirms its release (#13's `ForgetNode`).
  Both show in `flaminio-meta stores`.
- **A changed grant, or a completed initial copy, is retried by the target, at most 4 times in a
  row.** The service refuses to
  finish a grant when the replica gate moved, and a rebuild moves it for every chunk. Waiting for
  the request timeout failed the healthy member and took every chunk already rebuilt out of the
  ISR (found in the lab). The bound keeps a refusal that repeats from blocking writes:
  the replica chooses the reason, so the count ends only when a session opens (review 10). A replica
  that answers late each time can still spend five request timeouts, about 15 s, before a session
  opens or fails.
- **Accepted: a compromised replica can hold up writes while a volume's first copies are pending**
  (review 11, S11-1). Each change of a pending count opens new sessions, which restarts their
  timeouts. A replica that completes its copies one by one and acknowledges no write stays in the ISR
  until its copies run out. It needs a node's certificate, touches only the volume being created and
  loses nothing; such a replica can also delay every write by just under the timeout. Carrying a
  request's age over to the next session would close it.
- **Initial copies are completed at most 32 per request, in one session** (review 11). The session is
  refused for the MEMBER Hello after the last batch. A batch that another node's completion overtook is
  answered `Aborted` and counts as a changed grant.
- **First epoch 0 across Go, Rust and CSI is tested in parts:** the service signs the token and
  handoff of a paged attach, the engine attaches with such a proof page by page, and the daemon
  and the CSI driver run one recorded control exchange (`first-epoch-zero-control.json`). One run
  through all of them needs a converted volume and a `ublk` device: done in the lab
  ([report](report.md), Lab run).
- **A first copy that is missing is guarded three times:** by the target, the replica and the
  service's refusal to change the ISR. The simulator's `catches_admit_pending_io` removes all
  three, because any one of them keeps the rule.
- **`no_authoritative_source_no_success` has no injected bug of its own:** an empty store can only
  answer after it joins, and `full_range_before_join` reports that first.
- **A refused ISR change is made again without a pause:** the answer carries the current rows, so the
  next request differs. The two known refusals that repeated are no longer sent: a chunk with initial
  copies pending, and an ISR below the minimum after a takeover (removals are decided anew at each
  pass).
