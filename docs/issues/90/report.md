# Issue #90 — report

## Origin and predecessor review

The user approved splitting the store-identity root-cause slice from #61 on2026-11-13.
Issue90 was filed on2026-11-20. Source draft: `issue/61-instance-store-nvme@5696573a126c0abe26347d3c9700e557489613cf`,
`docs/issues/61/`. The actual predecessor whole-plan R1 reviewers are recorded in the audit
checkout `docs/issues/review-inputs/61-r1-code.json` and `61-r1-security.json`. Their reported
9High/6Medium/1Low findings include shared roots and follow the technical authority here.
They are drafting inputs, not a fresh #90 review or approval. #90 receives a full fresh review
after its moved/fixed intent/spec/design are committed. No runtime implementation or lab action.


## Initial moved draft — 2026-11-20

Two disjoint planner/designers produced the proposed #90 core/migration and ABI/budget/cleanup/
capacity corrections from the predecessor findings. All current #90 approvals remain absent;
source approvals remain provenance only. This is not an inherited or completed review round.

Validation: issue-relative Markdown links and whole-worktree whitespace pass; authors checked
literal frame lengths and Volume/Hello/Fenced budget arithmetic. All runtime/model/adapter tests
are future implementation requirements. Draft focus explicitly retained for whole fresh R1:
worst aggregate ListTombstones response and stored-tombstone size must be checked alongside the
composed full-view bounds. No predecessor finding is declared resolved merely by relocation.

No runtime/source/dependency/active-ADR/lab action. #61 remains waiting until #90 clears and
then its own composition/reference diff is reviewed.

## Review rounds

### Plan review round 1 — 98390ae141d287ec9e8e7443bac6389bd3ade9f7

Scope: full intent/spec/design/decisions/local appendices against source and current dependencies.
Reviewers: /root/remaining_plan_reviews/review90_r1_code (design-code), /root/remaining_plan_reviews/review90_r1_security (design-security).

Code report: First actual #90 round, full design-code/spec review: 3 High, 2 Medium, zero Nits; not clear. Read all #90 intent/spec/design/decisions/ADR and normative appendices, current Go/Rust functions/adapters/transactions, and relevant dependency plans. Dependency hashes are the canonical main-ledger snapshots, not lagging worktree heads; compared their technical diffs (remaining differences are approval/provenance and #52 wording). Source runtime diff against8aaa7a3 is empty. Predecessor findings are inputs only: composed v4 wire, service-owned lifetime, exact cleanup identities/115 compare cap, replacement capacity charges, full history/root frontier, paged grants/Mem caps/fair queues, admin migration APIs and physical-only qualification now have concrete mechanisms. The old response-budget finding remains partly open specifically for tombstone storage/listing; INITIAL earning and the listed composition/migration defects are fresh whole-scope findings. No approval-only defect or cloud/classification work is alleged. No repo edits, tracker writes, subagents, runtime tests, disk or lab actions. Issue worktree remained clean at98390ae.

Security report: Fresh whole-scope #90 R1 design-security/spec-security review: 2 High, 1 Medium, zero Nits; not clear. Read all issue-local drafts/appendices, actual predecessor #61 R1 code/security reports at source5696573 (not relabeled), current source and relevant dependency contracts at the recorded clean HEADs. Most predecessor mechanisms are now concrete: service-owned lifetime/ABA/role ownership, immutable paged grants before mutation, durable-fence callbacks, exact cleanup auth, replacement/history/root frontier, bounded queues/reserved metadata slots, v4 bytes and physical qualification policy. Remaining findings concern implementable initial authority, aggregate cleanup representation and recoverable migration correction. Historical approvals are provenance only; their absence is not a finding. No repository edits, subagents, runtime tests, lab/disk/benchmark actions, tracker writes or dependency edits. #90 checkout remains clean at the reviewed commit.

- **R1-C1 — High:** INITIAL creation authority has no defined issuance/consumption transition distinguishing first bootstrap from earned membership. Evidence: 90/core-design.md:24-25,35-47 allows INITIAL to create and requires MEMBER to exist, but defines INITIAL only by the #76 initial-placement operation. 90/contracts.md:45-79 has no pending-initial/earned field or completion transaction. Actual meta/domain/domain.go:199-207 places every new replica in the ISR before any Hello; reviewed #76 design.md:24,48-59 retains create_operation and its immutable plan after publication, attach and later mutation. Consequently those same metadata fields describe both a never-materialized initial copy and an earned copy on a later attach. The grant algorithm cannot select the stated roles or establish when INITIAL can no longer be reissued. No INITIAL replay/consumption check or caught mutant appears in the proof table.
- **R1-C2 — High:** Cleanup has neither a stored-tombstone byte bound nor a bounded ListTombstones response path. Evidence: 90/contracts.md:90-106 stores the entire volume union of placed/moving/released/fenced/claimed refs and per-ref charges in one tombstone and adds refs/pending_refs/confirmed_refs to each reply. Per-chunk release and 16-fence limits do not bound the union to a small record; distinct old UUIDs are deliberately not deduplicated by node. 90/budgets.md:9-42 proves only Volume responses; :46-56 also promises exact deletion for paged legacy volumes up to65536 chunks. No tombstone record bytes, list count/bytes, paging cursor or bounded scan is specified. Actual service.go:584-614 lists the entire tombstone prefix and returns every matching tombstone; meta.proto:182-184 has one unpaged repeated result. Many ordinary pending deletions exceed the unchanged4MiB receive limit, and a large exact-ref union can exceed the backend request/value envelope even when its Volume view has a paged path. 90/migration.md:98-106 also assumes a tombstone fits one16KiB item/binding.
- **R1-C3 — High:** Mandatory replica-gate puts disable #76 delete-only recovery under etcd NOSPACE. Evidence: 90/contracts.md:138-149 requires a compared/incremented gate on creation abort and public cleanup, deletion chunk cleanup and final deletion, with no helper exception. 90/budgets.md:175-181 requires the gate write in other deletion transactions and explicitly adds it to post-header cleanup. Reviewed #76 design.md:80-112 deliberately makes unpublished header rollback, root revocation and orphan plan/public-chunk cleanup delete-only: etcd3.7 rejects any transaction containing a Put while NOSPACE is raised (its source fact is design.md:11-12). Adding the proposed gate Put makes those recovery operations fail precisely when they are needed to reclaim space.
- **R1-C4 — Medium:** The new heartbeat contract drops #45 state ordering and re-admits agent heartbeats. Evidence: 90/budgets.md:126-133 permits an agent/admin heartbeat and replaces TTL work with KV.TxnTTL(cmps,key,value,ttl), a single compared put whose stated comparisons are node+identity-mode. Reviewed #45 design.md State record/heartbeat ordering explicitly refuses agent heartbeats and atomically compares node and node-state, writes alive and transitions Missing to Active. Its lease registration/renewal rules also correlate overlapping commits by revision. The single-put #90 API cannot execute that atomic state update; using it as specified can leave a recovered node Missing or race a Failed transition, and agent liveness can indefinitely hide the stopped data plane. #45 is not included in the final composition-hook list.
- **R1-C5 — Medium:** Enrollment does not handle valid legacy first_epoch=0 volumes before requiring v2 tokens and nonzero incarnation. Evidence: 90/wire-contracts.md:27-30 requires first_epoch>0 and refuses FLCT v1. Actual pkg/captoken/captoken.go:49-75 emits FLCT v1 whenever Header.FirstEpoch is0; the existing metadata read path and reviewed #77 spec.md:44-46 explicitly support these legacy headers. 90/migration.md inventories/converts header first_epoch but defines no positive-incarnation establishment, durable store-fence conversion, token change or explicit treatment of proven unchanged first_epoch=0 data. Its generic schema2 verification can therefore activate a known-original volume that can never establish the required Hello, despite S8 and budgets.md:46-55 promising a coherent operable path for valid proven legacy geometry.
- **SEC90-R1-01 — High:** INITIAL creation has no durable pending-to-earned transition, so first bootstrap and forbidden recreation are not distinguishable. Evidence: 90/core-design.md:24-25,35-44,93-95 authorizes INITIAL by the #76 create operation, permits allocation, and requires earned membership for ordinary acknowledgements/source/lease credit. 90/design.md:48-49 says the created copy stays unearned until reconstruction/join, but no INITIAL completion event, stored state, RPC/CAS, or initial join is defined. Actual #76 design.md:22,53-56 retains create_operation permanently and publishes chunks with initial ISR before any physical materialization; the retained operation is not consumable bootstrap authority. #79 initialization-contract.md controls filesystem use, not per-replica first allocation. Therefore treating that existing ISR as MEMBER refuses every newly created absent chunk; treating the persisted create operation as INITIAL indefinitely permits later empty recreation and still lacks the event making a new volume usable.
- **SEC90-R1-02 — High:** Exact-ref tombstones and their lists have no aggregate storage/response envelope or bounded migration representation. Evidence: 90/contracts.md:90-106 unions every chunk replica/move/released ref and fence holder into one tombstone with refs, pending_refs and confirmed_refs plus per-UUID charges. UUID changes prevent the former node deduplication from bounding that union. 90/budgets.md:26-42 bounds Volume responses only; :46-97 pages oversized legacy Volumes only. Actual meta/service/service.go:584-614 ListTombstones scans and returns every matching full tombstone, with no page/byte cap. Even legal new RF1/N2955 volumes can retain two distinct old UUID releases per chunk, yielding about 5911 refs and roughly 2 MiB in the two full protobuf ref projections per tombstone with maximal node names; three tombstones pending for the same current ref exceed 4 MiB. The explicitly supported N65536 legacy path can exceed that in one tombstone. 90/migration.md:53-59,98-106,131-144 nevertheless requires each whole tombstone inventory/binding item <=16 KiB and to fit one <=120-key coupled transaction; a legal large tombstone cannot satisfy that representation. Raising receive limits would violate the preserved #80 contract.
- **SEC90-R1-03 — Medium:** Enrollment cannot correct an already processed item after changed observations or failed verification. Evidence: 90/migration.md:131-144 accepts only the next inventory positions, or an identical retry of the latest batch ID; it has no amendment/rebind API. :145-157 begins verification only after enroll_cursor==inventory_count, then sends a failed scan back to ENROLLING with a cursor invalidated and requires explicit correction. :164-169 also allows changed UUID observations after binding and requires quarantine/review before VERIFYING. The contracts specify neither a rewind/revision-safe rewrite of an already converted item nor an operation that records that quarantine and updates coupled refs/charges/evidence. Advancing the enrollment cursor to the end therefore removes the only defined way to repair the affected item, while a replacement enrollment job is explicitly forbidden.

Full real reviewer artifacts: audit `review-inputs/90-r1-code.json`, audit `review-inputs/90-r1-security.json`.

Resolution: R1-C1/SEC90-R1-01 define durable per-chunk pending INITIAL refs, real create/fence completion, bounded metadata earning and a fresh MEMBER Hello, with independent early-earn/replay checks and caught mutants. R1-C2/SEC90-R1-02 replace aggregate tombstones with bounded root/ref/index records, streamed build/migration and bounded exact-ref list/cursor/sweep contracts. R1-C3 preserves proof-scoped delete-only unpublished/orphan reclamation under NOSPACE, exact revision comparisons and a model check/caught mutant. R1-C4 retains #45 own-IO/admin authorization, multi-operation TTL CAS and committed lease ordering while adding UUID/generation/mode checks. R1-C5 uses explicit signed legacy-incarnation profiles for proven first_epoch=0 data without destructive cleanup. SEC90-R1-03 adds conditional correction/quarantine of processed enrollment items, durable idempotent receipts and complete verification restart. These are proposed technical fixes pending fresh incremental review; transferred #61 findings remain dependent on the actual #90 clear loop. Historical approvals remain separate; subsequent revisions unapproved. No runtime/dependency/lab changes.

Validation: local Markdown links and whitespace are checked before the fix commit. Numeric envelopes and token/frame layouts are documented and author-checked; production transports, both KV backends, simulator mutants and isolated embedded-etcd NOSPACE cases remain future implementation checks, not runtime results.

Status: needs_incremental_review.

### Plan review round 2 — c734bacfb0502e5198a3dbabb0dcf0fe87c5abf8

Scope: incremental `98390ae..c734bac`, excluding report, and affected paths.
Reviewers: /root/remaining_plan_reviews/review90_r2_code (incremental design-code), /root/remaining_plan_reviews/review90_r2_security (incremental design-security).

Code report: Fresh bounded incremental design-code and changed-spec review of98390ae141d287ec9e8e7443bac6389bd3ade9f7..c734bacfb0502e5198a3dbabb0dcf0fe87c5abf8 excluding report.md: zero comments including Nits. Reviewed all changed normative appendices and affected actual domain creation, service heartbeat/tombstone, KV TTL, capability-token and Store fence/delete call paths. Checked affected dependency slices for #13 release/fence limits, #45 heartbeat/lease ordering, #51 snapshot views, #52/#58 source identity, #72 accounting, #76 delete-only recovery and #79 initialization history. dependency_commits records actual worktree HEADs read, distinct from ledger technical-clear hashes (13:6129791,45:e7dc214,51:a450dc6,52:48d4d82,58:d557e13,72:186074f,76:9642649,79:52f7a96). Dependency proposals were not treated as implemented or reopened. Also inspected correction-generation/CAS fallout and new storage/transport/transaction bounds. No runtime tests were run; named tests are future implementation requirements. No repository mutations or lab/disk/tracker actions. Final HEAD remains c734bac and status is clean.

Security report: Fresh bounded #90 R2 incremental design-security and changed-spec-security review of98390ae141d287ec9e8e7443bac6389bd3ade9f7..c734bacfb0502e5198a3dbabb0dcf0fe87c5abf8, excluding report.md:1 Medium, zero Nits; not clear. All three actual prior security findings are fixed, as are shared INITIAL/cleanup roots and the NOSPACE/heartbeat overlaps. The FE0 correction closes destructive replica bootstrap but leaves the strict local target/device composition above incomplete. Read all changed issue-local contracts and only affected baseline Hello/token/auth/cleanup and mapped dependency paths. dependency_commits records actual worktree HEADs read, distinct from the ledger technical clear hashes (e.g.15 technical3592050,83 technicalf9a0a519); those later provenance/report commits were not treated as implementation or approval of90. No unchanged unrelated scope was reopened. No repository/dependency edits, subagents, tracker writes, runtime tests or lab/disk/benchmark actions; proposed tests remain future work. Reverified clean issue worktree and unchanged technical snapshot at the reviewed full HEAD.

- **SEC90-R2-01 — Medium:** The new FE0/LID profile has no composed strict local target handoff and device-lifetime admission contract. Evidence: 90/migration.md:247-273 promises ordinary/snapshot FE0 Attach and usable I/O after normal #79 checks, and binds LID to replica grants/sessions/read handles/cleanup. No #90 appendix defines LID in the local target/device admission path. At the mapped dependency HEADs, #83 fresh-process-contract.md:23-38 requires a current-process FLCH for target startup and explicitly refuses FirstEpoch0 target lifetimes; #15 device-lifetime-contract.md:19-43 requires FIRST_EPOCH to be nonzero in device-info/detach-device and the validated lifetime tuple; #79 initialization-contract.md:133-147 requires that exact tuple and a purpose1 FLCH even for normal noninitializing attach. Thus a proven FE0 volume can pass the newly added replica profile and enrollment verification yet cannot start a strict target or pass CSI device admission when these supported features are composed. The new AttachIdentityVolume contract in90/budgets.md:83-94 also carries neither a process nonce nor returned handoff.

Full real reviewer artifacts: audit `review-inputs/90-r2-code.json`, audit `review-inputs/90-r2-security.json`.

Resolution: SEC90-R2-01 is addressed by the focused local-target-contract.md composition: existing FLCH134 hashes the exact signed FLCTv3/LID, with current process nonce and a real new Attach epoch; normal and paged Attach return that same handoff. Versioned local device commands and persisted normal CSI intents compare the complete LID-aware lifetime, preserving held-device, operation, restart and lost-reply rules. Proven FE0 remains ineligible for fresh filesystem initialization. #15/#79/#83 remain read-only; #90 owns the exact last-to-land hook. This proposed correction awaits fresh incremental review, including the previously partial R1-C5 affected path. Historical approvals remain separate; subsequent revisions unapproved. No runtime/dependency/lab changes.

Validation: relative Markdown links and whole-worktree whitespace pass. Normal/paged Go/Rust/CSI acceptance, strict parsing boundaries and freshness/model regressions are named future implementation checks; none is claimed run.

Status: needs_incremental_review.

### Plan review round 3 — 331f337d3b847ff2d4faabc572f4ceae74837cd7

Scope: incremental `c734bac..331f337`, excluding report, and affected paths.
Reviewers: /root/remaining_plan_reviews/review90_r3_code (incremental design-code), /root/remaining_plan_reviews/review90_r3_security (incremental design-security).

Code report: Fresh bounded incremental design-code and changed-spec review of c734bacfb0502e5198a3dbabb0dcf0fe87c5abf8..331f337d3b847ff2d4faabc572f4ceae74837cd7 excluding report.md: zero comments including Nits. Read the actual R2 correctness/security reports, every changed normative document and new local-target contract, then only affected owner dependency slices and baseline CSI Node.device, metadata Attach/auth, capability codec, daemon dispatch and Engine::start_target. Checked ordinary/snapshot FE0 full and paged target/CSI admission, wrong/stale LID and handoff, device tuple exactness, operation recovery, daemon/plugin restart, lost metadata/daemon/detach replies, page conflicts, response accounting and continued legacy fresh-filesystem refusal. dependency_commits are actual mapped worktree HEADs read; technical-clear hashes are respectively 3592050cc4da3cacf4c9a759692907534fbcccb3, 52f7a966fa29cbea967d9252880636a328bd0b26 and f9a0a519adf21d4ee2c9048f44139489446c94e7. Dependencies remain read-only proposed/accepted-plan contracts, not implemented features or reopened reviews. No repository/dependency mutation, children, runtime tests, lab/disk/benchmark/tracker actions; all named acceptance/model tests are future implementation obligations. git diff --check passed; final issue HEAD remains the reviewed full hash and git status is clean.

Security report: Fresh bounded incremental #90 R3 design-security and changed-spec-security review of c734bacfb0502e5198a3dbabb0dcf0fe87c5abf8..331f337d3b847ff2d4faabc572f4ceae74837cd7, excluding report.md: zero comments including Nits. Read actual R2 code/security artifacts and all eight changed normative files. Traced affected existing Attach service/auth/proto, CSI device/socket wrappers, engine target-start and capability-codec paths; dependency plans remain unimplemented. Examined canonical ledger-mapped #15 device lifetime, #79 normal intent/use admission and #83 current-process FLCH contracts, including their exact current HEADs listed above; their ledger technical-clear commits are respectively3592050cc4da3cacf4c9a759692907534fbcccb3,52f7a966fa29cbea967d9252880636a328bd0b26,f9a0a519adf21d4ee2c9048f44139489446c94e7. Checked post-clear dependency diffs to distinguish historical approval/provenance annotations from these technical interfaces, without reopening clear dependencies. Confirmed full/paged normal target admission, positive/legacy profile separation, exact LID device/CSI persistence and comparison, bounded strict parsing, no credential persistence, stale/wrong-LID/handoff refusal, lost-reply/restart behavior, handoff response allowance and continued FE0 fresh-filesystem refusal. No unspecified adapter is hidden behind activation: local-target-contract.md specifies the mechanism and #90 owns whoever-lands-second integration. No new security or changed-spec finding. Earlier R1 closures outside the bounded delta are recorded from actual R2 artifacts, not re-audited. git diff --check passed. Final issue HEAD and clean status reverified; dependency snapshots remained unchanged. No repository/dependency edits, child agents, tracker writes, runtime tests or lab/disk/benchmark actions; all named implementation tests remain future requirements.

The required fresh review scopes report **zero comments including Nits**.

Full real reviewer artifacts: audit `review-inputs/90-r3-code.json`, audit `review-inputs/90-r3-security.json`.

Resolution: The required fresh review scopes returned zero comments including Nits. No approval is inferred. Historical approvals remain separate; subsequent revisions unapproved. No runtime/dependency/lab changes.

Status: clear.

## Implementation review

Issue base: `43c0d99bf27d8277b2ace39b627287d51a5e2f26`.
Implementation and tests landed through `641542af5ea7d49f2613af8acb58b92784e1f238`.

### Code/security round 1 — reviewed `641542af5ea7d49f2613af8acb58b92784e1f238`

Four parts, code and security each. Built-in review skills were unavailable; reviewers
inspected the frozen diffs directly. Round is **not clear**.

| Part | Code | Security |
|---|---|---|
| metadata (`api/proto`, `api/testdata`, `meta/`, `pkg/captoken/`) | 2 High, 8 Medium, 4 Low | 2 High, 3 Medium, 2 Low |
| replication core (`flaminio-repl/`, `dataplane/fuzz/`) | 2 High, 4 Medium, 3 Low | 2 High, 2 Medium, 2 Low |
| data plane (`flaminio-net/`, `flaminio-node/`, `flaminio-io/`, `flaminio-metaclient/`, `flaminio-disktool/`) | 3 High, 10 Medium, 3 Low | 4 High, 4 Medium, 2 Low |
| CSI, agent, scripts, docs | 1 High, 5 Medium, 4 Low | 2 Medium, 3 Low |

Merged Low-or-worse findings (overlaps collapsed):

**Metadata**
- **R1-M-H1 High:** heartbeat `PutTTL` after a compare-only txn can restore `alive` after a UUID change.
- **R1-M-H2 High:** grant records are mutated without the table lock.
- **R1-M-H3 High:** chunk quarantine-to-exact correction is a no-op; Attach can issue a token for empty refs.
- **R1-M-M1 Medium:** `RegisterNode` still mutates while ENROLLING.
- **R1-M-M2 Medium:** Mem `BeginSnapshot` clones before the 64MiB cap.
- **R1-M-M3 Medium:** new RPC auth matrix and proto caller comments are incomplete.
- **R1-M-M4 Medium:** tombstone build charges every header fence holder on every chunk.
- **R1-M-M5 Medium:** ConfirmDeletion lost-reply retry returns Aborted.
- **R1-M-M6 Medium:** `GetEnrollmentItem` never returns the stored binding.
- **R1-M-M7 Medium:** inventory does not freeze `store-lifetime` records.
- **R1-M-M8 Medium:** CheckDrain is unavailable before activation.
- **R1-M-M9 Medium:** identity-v4 fixture is only the four literal frames.
- **R1-M-L1 Low:** ObserveEnrollmentStore skips insecure-mode and own-node re-check.
- **R1-M-L2 Low:** `Sign` accepts an all-zero FLCTv3 LID.
- **R1-M-L3 Low:** creating-volume missing-chunk tombstone step omits the replica gate.
- **R1-M-L4 Low:** post-publish chunk drop is unbounded and ungated.
- **R1-M-L5 Low:** ListTombstones 32KiB accounting can skip an unreturned row.
- **R1-M-L6 Low:** identity `volumeResponse` falls back to legacy protobuf.

**Replication core**
- **R1-R-H1 High:** `join_stale_frontier` has no caught-mutant test.
- **R1-R-H2 High:** `identity_alias` test forges the counterexample.
- **R1-R-H3 High:** client I/O is admitted while initial copies are still pending.
- **R1-R-M1 Medium:** several named identity checkers do not observe their rules.
- **R1-R-M2 Medium:** `finish_grant` picks a volume by epoch, not volume id.
- **R1-R-M3 Medium:** `GrantFinished` does not check `proof.floor_epoch`.
- **R1-R-M4 Medium:** grant-before-create witness does not run post-move `BeginResync`.
- **R1-R-M5 Medium:** `bootstrap_current_authority` accepts a fence with no grant at that epoch.
- **R1-R-L1 Low:** v4 fuzz ignores `encode_checked` failure.
- **R1-R-L2 Low:** identity simulator cannot delay cleanup/fence/create callbacks independently.
- **R1-R-L3 Low:** `witness_bootstrap_authority` records a fence that never happened.
- **R1-R-L4 Low:** duplicate grant-page retry does not require an identical page.

**Data plane**
- **R1-D-H1 High:** remote Hello always sends profile 0, so proven FE0 replicas cannot open.
- **R1-D-H2 High:** Ready sessions keep the pending admission slot until disconnect.
- **R1-D-H3 High:** metaclient is one serial worker; a stalled bootstrap RPC blocks control.
- **R1-D-H4 High:** one authenticated peer can fill the pre-Hello pool.
- **R1-D-M1 Medium:** one metadata RPC can exceed 6s and try every endpoint.
- **R1-D-M2 Medium:** cancel before Open returns never cancels the metadata grant.
- **R1-D-M3 Medium:** failed Hellos leak `HelloAttempt` state.
- **R1-D-M4 Medium:** admission failure after Ready leaves an installed replica session.
- **R1-D-M5 Medium:** TLS/Hello share one 8s timer; 5s/3s deadlines are not separate.
- **R1-D-M6 Medium:** grant pages and authorization storage are uncapped / uncharged before Open.
- **R1-D-M7 Medium:** a grant row with no replica ref is treated as this store.
- **R1-D-M8 Medium:** named adapter tests for FE0 Hello, flood, stalled metadata, replacement, and FE0 detach/LID are missing.
- **R1-D-L1 Low:** synthetic local Hello never takes a pending slot.
- **R1-D-L2 Low:** `detach-device-v2` checks LID, then drops the lock before v1 detach.
- **R1-D-L3 Low:** test helper `ReplicaService::hello` rewrites `first_epoch` 0 to 1.
- **R1-D-L4 Low:** legacy `verify()` now accepts FLCTv3.

**CSI, agent, scripts, docs**
- **R1-C-H1 High:** `make meta-smoke` activates identity, then registers nodes with no store UUID.
- **R1-C-M1 Medium:** CSI FE0/LID/v2/paged local-target rules have almost no tests.
- **R1-C-M2 Medium:** FE0 skips the CSI incarnation profile cache.
- **R1-C-M3 Medium:** paged CSI attach reassembles with discovery paging, not the attach summary.
- **R1-C-M4 Medium:** volume deletion still waits on the CSI sweep.
- **R1-C-M5 Medium:** empty-cluster identity activation has no script test.
- **R1-C-M6 Medium:** paged GetVolume assembly is unbounded and can hang.
- **R1-C-L1 Low:** empty-inventory check omits identity prefixes.
- **R1-C-L2 Low:** `vol-confirm` still treats CSI and the agent as sweepers.
- **R1-C-L3 Low:** CSI tombstone helpers remain; tests still use an insecure client.
- **R1-C-L4 Low:** agent device-path checks are untested.
- **R1-C-L5 Low:** `device-info-v2` decoder has no fuzz target.
- **R1-C-L6 Low:** paged assembly accepts a 16-byte zero LID.

Status: needs_fix.

Resolution: every finding above has a fix in the round 1 fix commit, with regression tests in
`review_r1_test.go`, `identity_r1*_test.go`, `host_path_test.go`, `device_info_v2_fuzz_test.go`,
`tests/budget.rs`, `identity-activation-test.sh` and the crates' own test modules. None is
declared closed here: round 2 dispositions them against the fix.

Found while running the gates, also fixed and in round 2's scope (reasons in `decisions.md`):
the metadata client never reached a third endpoint after two dead ones; idle metadata workers
did not recheck admission; `make contracts` had a quoting error and pre-identity interop
fixtures; `make hygiene` failed on code that identity left unused.

### Round 2

Reviewed `641542a..0c02b54` except generated files: code correctness (medium) and security.
Status: needs_fix. Round 1 findings not named here were confirmed fixed. Those left open:

- **R1-R-H1, R1-R-H2 High:** the `join_stale_frontier` and `identity_alias` mutants were caught by
  their witnesses, not by the production rule. Fixed: one path for clean and mutant runs; the
  checkers see what the target proposed, the store that answered and the Hello accepted.
- **R1-C-H1 High:** `meta-smoke` waited through `bash -c` for a shell function. Fixed:
  `store_registered`, with script tests.
- **R1-M-H3 High, R1-M-M7 Medium:** R2-M-1 to R2-M-3 and R2-M-5.
- **R1-R-H3, R1-R-M1 Medium, R1-R-L2 Low:** no test of the target's pending-copy barrier; late
  callbacks never delivered. Fixed with target tests and `witness_late_callbacks`.
- **R1-M-M9 Medium:** the wire fixture held four frames. Fixed: every profile and mode, maximal and
  refused frames, FLCT v1 to v3, checked by Go and Rust (`decisions.md` for what stays out).
- **R1-D-L1 Low:** R2-D-1.

New findings, each fixed in the round 2 fix commit with a regression test unless noted:

- **R2-M-1 High:** quarantining a chunk rewrote its header from the stored one, losing the
  conversion and fence holders.
- **R2-M-2 High:** quarantining an item again overwrote its saved source.
- **R2-M-3 High:** correcting a chunk left its volume quarantined, and verification accepted it.
- **R2-M-4 Medium:** verification bounded conversion records at 2048 bytes, their writer at 8192.
- **R2-M-5 Medium:** an existing store-lifetime record made enrollment impossible to finish.
- **R2-M-6 Low:** an ambiguous commit revoked a lease its key may use. No test: it needs an etcd
  error after a commit.
- **R2-M-7 Low:** sources of kinds never rebuilt from them were saved. No test.
- **R2-M-8 Low:** a fence holder was charged bytes.
- **R2-D-1 High:** a replaced or detached local Hello leaked an active-session slot; 16 stopped
  the node's local sessions.
- **R2-D-2 Medium:** a late refresh replaced newer exact refs.
- **R2-D-3 Low:** an older Hello finishing last replaced a newer session. No test of its own.
- **R2-C-1 Medium:** one quarantined volume stopped every drain.
- **R2-C-2 Medium:** `meta-smoke` no longer registered the witness. Lab only, not run.
- **R2-C-3 Medium:** `docs/lab.md` was stale.

Nits: the busy-answer lock and the `confirm.sh` wording are fixed. `FinishReplicaGrant` holding the
grant lock across one etcd check, and workers left polling when a later one cannot start, stay.

### Round 3

Reviewed `0c02b54..0a26bfa` except the generated fixture: code correctness (medium) and security.
Status: needs_fix. Round 2 findings not named here were confirmed fixed. Each finding is fixed in
the round 3 fix commit, with a test that fails without the fix:

- **R3-M-1 Medium (rest of R2-M-3):** nothing tested that whole verification checks quarantines.
- **R3-M-2 Low (rest of R2-M-6):** a commit whose reply was lost, then a failed retry, still
  revoked the lease of the key it wrote. A new lease is now never revoked; unused, it expires.
- **R3-D-1 Low (rest of R2-D-2):** a refresh sent before a replacement was applied undid it, since a
  replacement keeps the row's version. The answer to such a refresh is dropped.
- **R3-D-2 Low (R2-D-3 and the local-session guards):** untested. The new test also showed that a
  local session stayed open in the store when its target went away during the next Hello: every
  place that replaces a local session now closes it.

Nits: the misplaced comment and the drain documentation are fixed. An ISR change built from a row
of another version waits for the next refresh instead of being refused at once: safe, kept.

### Round 4

Reviewed `0a26bfa..d6a1b8e`: code correctness (medium) and security. Status: needs_fix. R3-M-1,
R3-M-2 and R3-D-2 were confirmed fixed. Each finding is fixed in the round 4 fix commit, with a
test that fails without the fix:

- **R4-D-1 Low (rest of R3-D-1):** a refused ISR change answered with rows read before a replacement
  could still undo it. A move or replacement ends only with an ISR change, which raises the row's
  version, so a row of the same version without the move held is older and is ignored.
- **R4-D-2 Low:** dropping refresh answers after each replacement could hold off every refresh
  during a run of them. The rule above makes that unnecessary: no answer is dropped.
- **R4-D-3 Low:** four of the places that close a local session had no test.

Nit kept: a new lease whose transaction loses its compare on the first attempt also waits to expire.

### Round 5

Reviewed `d6a1b8e..c9848f0`: security clear; code correctness (medium) needs_fix. R4-D-1 and
R4-D-3 were confirmed fixed, R4-D-2 in code only:

- **R5-D-1 Low:** nothing tested that a refresh in flight survives a replacement, though round 4
  says so. Fixed with a test (rest: R6-D-1).

Nit fixed: the rule of R4-D-1 is tested for ordinary moves too.

### Round 6

An extra round the user approved after the loop's limit. Reviewed `c9848f0..81bebe1` (tests and
report only), code correctness and security together: needs_fix, no production or security problem.
The round 5 Nit was confirmed fixed, R5-D-1 partly:

- **R6-D-1 Low (rest of R5-D-1):** the test did not check that the pages a paged refresh has already
  collected survive a replacement. Fixed as the reviewer proposed and tried; not reviewed again.

### Round 7

The one round the user asked for after the conformance check. Reviewed `81bebe1..b217f72`, code
correctness (medium) and security: both needs_fix. R6-D-1 was confirmed fixed. Neither found a way
to delete a copy in use, to bypass authorization, or for an empty store to become a member.

- **R7-S-1 Medium, R7-C-2 High (one cause):** a chunk whose ISR names a lost store and cannot shrink
  had every Hello to the node's new store refused, so none of the node's other chunks of the volume
  was restored. Fixed: the chunk is withheld whether or not its ISR names the store, and the target
  treats the node as failed for that chunk only. The simulator now checks progress chunk by chunk;
  before, one stuck chunk ended the check for its whole run.
- **R7-C-1 High:** a refused replacement was sent again at once, for ever, ahead of every later
  chunk. Fixed: it waits for the next refresh, and a chunk with full release slots is not asked for.
- **Found by the stricter check:** the join of a store lost since its resync, on a chunk that is
  also moving, never ended, and its reads and writes hung. Fixed: the target makes the change
  without that store.
- **R7-S-2, R7-S-3 Low, R7-C-3 Medium:** protocol, decisions and contracts described withholding and
  the release confirmation wrongly. Corrected to the code.
- **R7-C-4 Medium:** nothing tested that a session being set up keeps a released copy. Test added; it
  fails without the guard.
- **R7-C-5 Low:** `stores` stopped at a large volume that changed while it was read. It starts that
  volume again, up to 5 times, then reports it and goes on.
- **Nits R7-S-4, R7-C-N1:** fixed.

New simulator mutants: `catches_new_store_stands_for_lost`, `catches_refused_first`,
`catches_keep_lost_joiner`. The fixes of this round have not been reviewed.

### Round 8

Reviewed `b217f72..acaf47e`: the round 7 fixes, and the tests the conformance check asked for. Code
review: needs_fix (2 Medium, 3 Low, 1 Nit). Security review: needs_fix (2 Medium, 1 Low). All fixed:

- **R8-C-1 (Medium)** an unreachable member that failed first could leave the ISR before one whose
  store is lost, and with it the only copy. `member_failed` now removes the lost store in its
  place, and an ISR of lost stores alone is never asked for. Scenario
  `loss_beside_an_unreachable_member`, bug `remove_lost_like_others`.
- **R8-S-1 (Medium)** a chunk with initial copies pending had the service refuse the ISR changes of
  every chunk in its request. The target leaves it out. Scenario `failure_beside_missing_copies`,
  bug `admit_pending_io`.
- **R8-S-2 (Medium), R8-S-3 (Low)** an old store put back during its replacement stopped the chunk's
  ISR changes, or could stand for the new one. It is withheld. Scenario `old_store_returns`, bug
  `old_store_stands`.
- **R8-C-2 (Medium)** guards without a test. Each guard of a lost store was removed in turn, in a
  copy: 13 mutations, each now fails a test.
- **R8-C-3 (Low)** `Settle` went to a joiner whose store was lost. **R8-C-4 (Low)**
  `flaminio-meta stores` did not start again when the first page was refused. **R8-C-5 (Low)**
  refused chunks of low index could take every turn. **R8-C-6 (Nit)** budgets.md's ConfirmRelease
  row.

Not changed: a refused ISR change is made again without a pause (R8-S-1's last suggestion). Its
answer carries the current rows, so the next request differs, and the one known refusal that
repeats is no longer sent.

### Round 9

Reviewed `acaf47e..7963ee6`: the round 8 fixes and three new tests. Code review: needs_fix (1 High).
Security review: needs_fix (2 Medium, 1 Low, 1 Nit). All fixed:

- **R9-C-1 (High), R9-S-1 (Medium), one cause:** a takeover's removals stood when the fenced member
  lost its store before they committed. The only copies could leave the ISR, or an empty ISR was asked
  for without end, which held up the volume's other changes. They are now decided anew at each pass.
  Scenario `loss_after_a_takeover_removal`, bug `keep_takeover_removals`.
- **R9-S-2 (Medium)** taking back a removal already asked made its member readable while the request
  could still commit: a deposed target could serve a stale read. Reads now wait for a newer ISR version,
  as for a move's source. The simulator checks every read of a current target against the service's
  ISR. Scenario `delayed_removal_commits`, bug `read_after_asked_removal`.
- **R9-S-3 (Low)** a member away could be kept in place of one with an open session.
- **R9-S-4 (Nit)** `meta-interop.sh`'s ports are below the ephemeral range, and a fixture that does not
  start shows its log.

The first version of the fix left a removal whose answer was lost unknown to the target (cluster
simulator, seed 18204): it now asks until it learns the outcome. 40,000 seeds pass.

The reviewer's six sequences were run again on the fixed code.

### Round 10

Reviewed `7963ee6..ce06785`: the round 9 fixes and the lab's LAB-1 fix. Code review: 1 Low, 3 Nits.
Security review: needs_fix (2 Medium). Round 9's fixes were found complete. All fixed:

- **S10-1 (Medium), C10-3:** any `Fenced` reply renewed the bound on a changed grant's retries, even one
  the target then ignored. A faulty replica could stay in the ISR and block writes without end. Only a
  session that opens ends the count now.
- **S10-2 (Medium)** a refusal for a completed initial copy was retried without a bound: same effect. One
  count covers both reasons.
- **C10-1 (Low)** the reason a remote replica sends was not tested:
  `a_replica_names_a_changed_grant_in_its_refusal`.
- **C10-2, C10-4 (Nits)** a local refusal after the request timeout no longer skips the reconnect delay;
  the protocol document names every refusal that is not left to the timeout.

Three injected bugs (count ended by any reply, no reason sent, no bound) each fail a test.

### Round 11

Reviewed `ce06785..2c6f33c`, without the dependency updates merged from `main`. Code review: needs_fix
(1 High, 1 Low). Security review: S10-1 and S10-2 are closed; 1 Low, 1 Nit.

- **C11-1 (High, since the first implementation), fixed:** a node sent all its initial copies in one
  request, and the service refuses more than 32. A new volume of more than 32 chunks (over 8 GiB at the
  default chunk size) never opened. The lab's volumes were smaller. They now go in batches; the model
  enforces the same limit. Tests `initial_copies_are_completed_in_batches`,
  `a_new_volume_of_many_chunks_opens` (two nodes, 130 chunks) and
  `an_overtaken_completion_is_asked_for_again_at_once`.
- **C11-2 (Low), fixed:** test `a_refusal_after_the_timeout_opens_no_session`.
- **S11-1 (Low, older), accepted:** see [decisions](decisions.md). **S11-2 (Nit), fixed:** wording.

Three injected bugs (no batches, no retry of an overtaken completion, no check that the session still
waits) each fail a test.

### Round 12

Reviewed `2c6f33c..b0f856c`. The code reviewer also compared every request's size with the service's
limits. Code review: 2 Medium, 2 Low, all older than the delta. Security review: nothing new; 1 older
Low, 1 Nit. All fixed:

- **C12-1 (Medium)** the service kept the grant of every opened session for 30 s, and holds 128 for the
  whole cluster: a failover of many volumes would have been refused for that long. The node gives the
  grant back once the session is open.
- **C12-2 (Medium)** a grant page was read one record at a time under the lock of all grants. By the
  reviewer's estimate, sessions of a volume of a few thousand chunks would never open within the request
  timeout. It is now a few range reads, outside that lock.
- **S12-1 (Low)** the target asked members to settle chunks whose first copies were still pending. They
  drop that request, so a late refresh failed a healthy member of a new volume.
- **C12-3, C12-4 (Low), S12-2 (Nit)** the engine tests' model pages grants as the service does, the
  many-chunk test has 1000 chunks and requires both copies in the ISR, and a refused completion is
  tested to change nothing.

Tests: `a_chunk_with_initial_copies_pending_is_not_settled`, `a_refused_completion_changes_no_chunk`,
`TestGrantChunksAreReadInWindows`, `TestAGrantPageReadBlocksNoOtherGrant`. Three injected bugs (settle
while pending, a completion that is not atomic, a grant kept) each fail a test. The time to open a large
volume against etcd over a network has not been measured.

### Round 13

Reviewed `b0f856c..5b29d22`. Security review: clear; S13-1 (Nit: page reads in progress are not counted
against the grant limits, which gives a caller nothing `GetVolume` does not) is left. Code review:
1 Medium, 2 Nits, fixed:

- **C13-1 (Medium)** a page was read as a range only where the node holds at least half of the volume's
  chunks: with four nodes or more it was still one request per chunk. It is now read in windows of 256
  chunks, whatever the node holds.
- **C13-2, C13-3 (Nits)** the bound of one range read, and a test that failed outside its goroutine.

### Round 14

Reviewed `5b29d22..1416048`, correctness and security together: clear, 2 Nits, fixed: a stray key in a
volume's chunks now refuses the page instead of reading it again until the call's deadline, and the lock
test reports the bug instead of hanging. **State: clear.**

Later, the review of #84 found that `flaminio-meta tombstones` no longer named the pending nodes, as
the service now answers for one store at a time: `make vol-delete` waited for nothing and said that no
tombstone was left. The command now names the nodes that list each tombstone (`TestTombstones`).

## Lab run

2026-12-23, on `rhythm` and `rhythm-backup` (qualified physical clock), at `9c815e4`. A temporary
etcd and metadata service on fl-a (one member each) kept the shared database out of it. Devices:
a 40 GiB image on `rhythm`, `/dev/ssd/flaminio-data` on `rhythm-backup`, both formatted for the run.

| Check | Result |
|---|---|
| Upgrade: 2 GiB written by the previous release (`43c0d99`'s service and daemon), then enrolled with profiles 0 and 3 | 11 items bound and verified; activated. Create and attach refused before activation, and so was an activation with a wrong digest. Nodes started early registered by themselves after it |
| First-epoch-0 volume through the service, daemon, CSI node code and `ublk` | Old data intact; three rounds of stage, publish, write, read, unpublish, unstage; no device left |
| Lost disk: `/dev/ssd/flaminio-data` erased with writes before, during and after the outage | A blank disk is refused without `--format`; the new store registers as generation 2; 40 chunks rebuilt under load |
| Each rebuilt disk read alone, the other node stopped | Every byte of both volumes as written |
| Deletion of both volumes | Confirmed by both nodes within 15 s; 0 clusters used after a restart |

Limits of the run: the first-epoch-0 volume was made by removing its first epoch (and the fields
newer than it) from the record after the previous release had written the data; the disks do not hold
that number. The CSI node code ran as a test process with canned Kubernetes API answers, not as a pod.
No node was powered off, and the metadata service had one instance.

**Found and fixed: LAB-1 (Medium), slow rebuild with redundancy lost again and again.** A role change
opens a new session, and the next chunk's replacement often changed the membership while that session's
grant was read. The refusal then waited 3 s for the request timeout, which failed the healthy node: all
chunks rebuilt so far left the ISR and rejoined. Data stayed correct. The Hello is now sent again at once
(`grant_changed`); tests `a_changed_grant_is_asked_for_again_at_once` and
`a_remote_changed_grant_does_not_wait_for_the_timeout`. With the fix the other disk was replaced the same
way: 7 such refusals, no timeout after any of them, no rebuilt chunk dropped, 111 s against about 165 s.
The fix was reviewed in round 10.

**Open:** with both volumes rebuilding at once under writes over 1 GbE, the copy of one timed out 4 times
before its first chunk joined, then went on. Copies in flight are bounded for each volume, not for each
link (§7, "Bulk work is bounded"), which would explain it; not confirmed. Released copies on a store that
is gone stay listed, as decided (#13).

## Conformance

Checked `43c0d99..0c19b27`: **FAIL**. The lab campaign has not run. Blocking:

- **B1:** a completed move adds its source to `released_refs`, which nothing ever removes from, and
  which holds two. A chunk cannot move back to such a store, and its third move cannot finish.
- **B2:** a pending deletion converted from the old format is quarantined but still listed, so the
  node deletes its replicas and can never confirm.
- **B3:** `IdentityTarget`, `IdentityMetadata` and `CompletionFrontier` are used by the simulator
  only, so its replacement, source, ack and frontier mutants do not check the production rules.
- **B4:** the planned legacy-cleanup and garbage-collection mutants do not exist.
- **B5:** the paged read and attach, replacement reconstruction and the tables below lack tests.

| Rule / commitment | Verdict | Evidence |
|---|---|---|
| S1 Record identity | PASS | `meta/service/register.go`, `engine.rs` registration; `identity_service_test.go:59` (both backends: A→B→A, label CAS, delayed heartbeat), `TestIdentityLifetimeSurvivesHeartbeatExpiryAndReregister`. ForgetNode deferred (decisions.md) |
| S2 Exact session identity | FAIL (test) | Built: Hello binding `engine.rs:4506-4525`, grant `grant.go:120-240`; tests `identity_remote_tls_hello_refuses_wrong_uuid_and_old_token_before_mutation`, `fast_read_admission_and_completion_check_store_identity`. Old ack/lease non-transfer is tested only on the sim-only model (B3) |
| S3 Authorized durable bootstrap | FAIL (partial test) | Built: `replica.rs` Bootstrap, `replica/mod.rs:481`, `grant.go`; tests `initial_hello_creates_then_member_reopen_and_fence_survives_restart`, `member_hello_never_recreates_a_missing_chunk`, `replica_grant_test.go:72`. Missing: etcd compaction, gate/mode change across pages, chunk-set substitution, 32-row accept and b+4/b+1 bounds, completion epoch/version races, expired grant, takeover and partial-creation restart, metadata-outage behaviour |
| S4 Treat loss honestly | FAIL (test) | Built: registration never rewrites refs; grant refuses a mismatched ref. No adapter or engine test found where a member's UUID changes and the ISR shrinks or waits; old-ref credit is model-only (B3) |
| S5 Replacement admission | FAIL | `isr_identity.go:277`, `identity_records.go` CheckReplace, `engine.rs:4727`; `identity_service_test.go:198` covers admission refusals only. B1, B3, B5 |
| S6 Lost source and fencing | FAIL (test) | Built: CheckReplace needs a surviving ISR; MEMBER never creates. All-ISR-lost is tested only by `catches_promote_blank_source` on the model |
| S7 Format, cleanup, contracts | FAIL | Native exact-ref cleanup tested (`identity_service_test.go:59`). B1, B2. Status shows refs and node store UUID only: a quarantined volume returns "volume is quarantined" (`service.go:309`), and no output shows observed/earned mismatch or blocked chunks. No budget+1 cleanup fixtures |
| S8 Legacy activation | FAIL | Phases, quarantine, correction, FE0: `store_enrollment_test.go:139,254,341,459`. B2. No tests for tombstone projection, paged-legacy path, 16/+1 or 120/+1, lost replies per phase, activation races, CLI `enroll-store`, daemon Observe |
| S9 Executable proof and scope | FAIL | B3, B4. Physical qualification: lab, pending |
| Identity/registration design | PASS | As S1 |
| Consumable INITIAL | PASS | `grant.go:440`; `catches_earn_before_initial_durable`, `catches_reissue_consumed_initial`, `replica_grant_test.go:170-210` |
| Pinned KV snapshot | FAIL (partial) | `meta/kv/snapshot.go:80-90` clones the whole database per handle; core-design requires one image shared per revision. With the 64 MiB cap this limits concurrent grants as the database grows |
| Wire v4 profile | PASS | `frame.rs:32`, `api/testdata/replica-identity-v4.json`; `identity_v4_shared_*`, `TestReplicaIdentityV4Fixture` |
| Resource caps and metaclient | FAIL (partial) | Caps `session.rs:252-263,750-753`, `metaclient/src/lib.rs`; `tests/budget.rs`. Queues are FIFO: no round-robin by volume/peer |
| B90 and transaction table | FAIL (test) | B90 caps: `initialization_geometry_test.go:18-32`. Most boundary fixtures in budgets.md "Planned both-backend boundary tests" are absent |
| Paged legacy read/attach | FAIL (test) | `meta/service/paged.go`; B5 |
| Cleanup schema3 | FAIL | `cleanup_identity.go`; B1, B2 |
| FE0/LID local target and CSI | FAIL (partial test) | `runtime.rs:525-700`, `text.rs:214-260`, CSI `owners.go`; `delayed_old_lid_detach_does_not_stop_the_replacement`, `identity_r1*_test.go`. No parser or daemon tests for `device-info-v2` / `attachment-status-v2`, the 1024/+1 line cap or v1 FE0 refusal; no Go-Rust-CSI FE0 acceptance test |
| Go/Rust interop for grants and replacement | FAIL (test) | `meta-interop` and `interop.rs` call no grant, initial completion, replacement or cleanup RPC (only the static wire fixture) |
| NOSPACE delete-only exception | FAIL (test) | Existing #76 tests still pass the path (`create_test.go:523`, `create_nospace_etcd_test.go:19`); the #90 model check and mutant are missing (B4) |
| Docs | FAIL (partial) | Protocol §§1/3/6/7/9, architecture §10.1, README, lab guide, follow-ups, Makefile help updated. See below |
| Lab campaign | Pending | Not run; not counted as a failure |

### Re-run after round 7

Checked `0c19b27..c5f4c14`: **FAIL, tests only**; no missing or wrong production behaviour found.
B1, B2, B3 and B4 are closed, B5 partly. S1 to S7 and S9 pass, as do every design row not named
here. The lab campaign is pending. The fixes of round 7 have not been reviewed. Still open:

- **Paged read and attach (and S8):** no engine test covers the data plane's paged attach and refresh
  (`apply_page`), and no service test sends a target nonce to `AttachIdentityVolume`.
- **B90 and transaction table:** no test of the transaction budget (120 compares or writes, bytes) at
  its limit and one over, of the 1.5 MiB legacy source bound, or of the tombstone root and index caps.
- **Bootstrap tests named in core-design.md:** 32 completion rows accepted, completion racing an epoch
  or version change, an expired grant, a metadata outage during bootstrap.
- **FE0/LID:** the CSI side of `attachment-status-v2`, and a Go-Rust-CSI first-epoch-0 acceptance test.

Untested where the verdict is PASS: the replica-side `admit_pending_io` mutant is set by no test; no
mutant trips `no_authoritative_source_no_success` or the simulator's `pending_initial_blocks_io`; the
full copy of a move's destination has a unit test only; no concurrent activation race; the daemon's
`observe_enrollment`. `flaminio-meta stores` does not show a quarantined pending deletion.

### Re-run after round 8

Checked `c5f4c14..dde0dec`: **PASS**. S1 to S9 and every design row pass; rows the delta does not
touch are carried from the earlier check. The rows left open before are closed. The full
first-epoch-0 run through service, daemon and CSI is deferred to the lab, and the lab campaign is
pending. The fixes of round 8 were checked for conformance only: no code or security review of them.

Documentation drift it named (contracts.md's ConfirmRelease comparisons, the first-epoch-0 run
missing from the design's lab section, the retry decision) is corrected. Added since:
`enrollment_observes_the_opened_store` (`make meta-interop`), `TestRacingActivations`, and a version 3
token body shared by the Go and Rust tests; each fails when its code is broken. A move destination's full copy has a unit test only, and `flaminio-meta stores`
does not show a quarantined pending deletion.

### Re-run after round 12

Checked `dde0dec..5b29d22`: **PASS**. S1 to S9 and every design row the delta touches pass; the lab
campaign has run. No contract drift. Limits of the lab evidence: it ran at `9c815e4`, and only the LAB-1
fix was run there again. Batched completion and the fixes of rounds 10 to 13 have not run in the lab.
