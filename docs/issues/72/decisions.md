# Issue #72 — decisions

## Approvals

- **Spec:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Design:** approved by Ioannis Sfakianakis, 2026-11-13.
- **Spec:** approved by Ioannis Sfakianakis, 2026-11-20, of the published clear snapshot (`docs/issues/publication-2026-11-20.json`, content_sha256=`3abda7e4653442892f41b2364c15c5732e2c4bb2c2e96e654db3448175ac26c1`).
- **Design:** approved by Ioannis Sfakianakis, 2026-11-20, of the same published clear snapshot.

The 2026-11-20 approval covers the published clear post-review text (including every plan-review fix recorded after the earlier 2026-11-13 approval, where present). Nothing is implemented yet.

Approved with the recommended answer to each open question (see Settled at approval). The
plan's review loop continues after approval; later fixes are recorded as changes made after
approval. Nothing is implemented. Approved before its plan review cleared (status:
addressing_round_2).

- **After approval:** the design review's round-3 fixes, 2026-11-13, came after this approval
  (see Choices settled by the design review, round 3, below).
- **After approval:** the design review's round-4 fixes, 2026-11-13, came after this approval
  too (see Choices settled by the design review, round 4, below).
- **After approval:** the design review's round-5 fixes, 2026-11-13, came after this approval
  too (see Choices settled by the design review, round 5, below).
- **After approval:** the design review's round-6 fixes, 2026-11-13, came after this approval
  too (see Choices settled by the design review, round 6, below).

## Settled at approval

- **Q1, fixed watermarks** (spec.md, Open questions): kept fixed at soft 80 % and hard 95 % in
  this step, until the configurable per-class policy lands.
- **Q3, old metadata-service instances** (spec.md, Open questions): no automatic exclusion; an
  upgrade runs every instance on the new binary, then `capacity-init --all`, whose rows name the
  placements the ledger did not charge.
- **Q4, 116 nodes per create** (spec.md, Open questions): accepted in this step.
- **Q5, capacity in `ListNodes`** (spec.md, Open questions): accepted; every authenticated
  identity sees it, as it sees addresses.
- **Copies no record names** (design.md, Risks): recommended handling taken: delete them before
  `capacity-init`.
- **Per-node capacity ledger charged in the placement transaction** (adr-proposal.md, Proposed):
  accepted with the plan, as proposed.
- **Capacity contracts** (capacity-contracts.md, "All of it remains Proposed"): accepted as
  written.

## Choices settled by the design review, round 1

- **The step (R1-C12):** this plan is the issue's step 1 with the admission half of step 2: a
  per-node ledger, creates refused from soft, moves admitted to hard, on one store per node.
  Device identity and routing, the class operation, grants, local enforcement, the reserve
  certificate, balancing, locality and metrics are cut, not guarded. Every finding on cut text
  is resolved by the cut (report, round 1).
- **No lock (R1-C3, R1-S1, R1-C18):** each placement compares and writes the ledgers it touches
  in its own transaction; a conflict rereads and retries, as every metadata write does.
- **Identity stays #61's (R1-C4, R1-S2, R1-S3, R1-C5):** no `ReplicaRef`, no Hello v2, no ISR
  counting change. Replicas and ISRs stay node lists; `CheckIsrChange` and the vectors are
  unchanged, so no simulator check is owed.
- **Tags (R1-C6, R1-S6):** only `NodeHeartbeatRequest.capacity = 72` and `Node.capacity = 72`,
  plus new messages. No device class field on `CreateVolumeRequest` or `Volume` in this step.
- **No `Volume` or `ChunkMeta` field (R1-C7, R1-S7):** #80's bound is untouched.
- **One admission rule (R1-C9, nit on thresholds):** per node, the ledger and the physical use,
  each plus the charge, within `floor(T × w / 1,000,000)`, and the same for slots; equality
  admitted; worked examples in the spec (restated in round 2, R2-S3).
- **Totals from the store (R1-S8, revised for R2-S6):** only the node's data plane identity may
  send a report; an administrator's or agent's report is refused. The CLI's typed figures are a
  test input that works only with the node's own `io` certificate.
- **Freshness without clocks (R1-S9):** the report is the liveness record's value, so it expires
  with liveness; no new write path.
- **Out-of-space behaviour unchanged (R1-C8, R1-S4, R1-C11):** no `NoSpace` frame, no grants; a
  full replica fails its session as today.
- **A completed move's source (found while fixing R1-C12; replaced in round 2, R2-S3, and
  again in round 3, R3-S1):** see round 3's released copies.
- **Old metadata-service instances (R1-S5):** not excluded by a mechanism in this step. Their
  placements are not refused, but cannot corrupt durability: a node that runs out fails its
  replica as today. The upgrade replaces every instance before `capacity-init`, whose rows name a
  recorded charge above the ledger. Open as Q3.
- **Drain near capacity (S8):** a destination refused for capacity leaves the step's candidates.
- **Lab (R1-C20):** `make capacity-check` on one disk per node, fl-a and fl-b only, metadata-only
  volumes; `scripts/lab.sh meta up` initializes ledgers (round 2).

## Choices settled by the design review, round 2

- **A completed move's source stays charged (R2-S3, R2-C1, R2-S1):** `ChangeIsr` writes no
  ledger, so a double release cannot happen. Q2 is closed: what remains, copies no record names
  from before this change, is a risk with a recommended handling. The record of that copy was
  #72's own `left` in round 2; round 3 replaces it with #13's `released`.
- **Claim charges (R2-S2):** the claim writes its per-node charge to `capacity-claims/<volume>`;
  the last header write deletes it, and deleting a creating volume moves it into the tombstone.
  #76 must keep it (or the same charges from its sealed plan).
- **Exact initialization (R2-C2, R2-S4, R2-S5):** `InitCapacity` marks, snapshots once, and writes
  comparing the mark, which any concurrent confirmation rewrites; `all` recomputes every node, the
  way out of a leaked charge, an older binary's rewrite or an unreadable ledger. Confirmations
  compare the ledger's revision in every state, 0 when absent.
- **Full zones (R2-S7):** nodes without room still count for failure domains; a full zone
  refuses with `RESOURCE_EXHAUSTED` instead of `bestEffort` falling back.
- **Create retries (R2-C4):** the chunk scan runs once per create; each attempt rereads only
  nodes, reports and ledgers.
- **116 nodes (R2-C nit 1):** a margin under the 118 a claim fits, chosen for #76 and #78.
- **Warnings (R2-S nit):** an invalid report warns once per change of state, per instance.

## Choices settled by the design review, round 3 (after the approval)

- **#13's released copies (R3-S1, R3-C2, R3-S6):** the copy a completed move leaves is #13's
  `released` entry, charged until the node confirms deleting it; a move to a released node is
  refused, as #13's S2 says. #72's `left`, `CompletedMove` and free move back are cut. This plan
  is implemented with or after #13's metadata rules, and needs #13's `ConfirmRelease` to apply
  #72's release rule in its own transaction, so it takes 118 chunks at most. A replaced disk's or
  a hand-deleted released copy is released when #13's sweep confirms it absent, which it does only
  with release deletion on (corrected in round 4, R4-S3).
- **Initialization writes only under its own mark (R3-C1, R3-S3):** any rewrite of the mark (a
  release, another call) leaves the node marked for a rerun; the CLI names the nodes still marked
  (R3-S4; exit 2 since round 4); its answer names the volumes holding a claim (R3-C2).
- **Q3's procedure, corrected after approval (R3-S2):** a tombstone an older binary rewrote
  keeps its pending nodes blocked; run `capacity-init --all` again once it is gone. The answer
  settled at approval stands, with this second run.
- **A nil room map has no room (R3-S7).**
- **`meta up` runs `capacity-init` once, for the whole cluster, visibly (R3-C5).**
- **Misreports (R3-S5):** no bound on a node's figures in this step; Risks states what an
  inflated or a zero report does.

## Choices settled by the design review, round 4 (after the approval)

- **The change to #13 is a prerequisite (R4-2, R4-S1):** spec S11 lists all of it and the places
  in #13's text; #72 lands only with or after it. #13's plan is not edited here.
- **The mark keeps the earlier ledger (R4-1, R4-S2):** `prev` in the mark; releases subtract from
  it; a blocked node is restored from it. The CLI exits 2 for nodes still marked, naming for each
  whether to rerun or to clear its blocker. (Round 5 makes every write compare this call's mark.)
- **Hand deletion frees no capacity while #13's release deletion is off (R4-S3).**
- **Fence holders are charged one slot (R4-S4):** in `VolumeCharges`, tombstones and
  initialization; `ConfirmRelease` keeps one slot when it adds the node to `Fenced`.
- **Parallelizable only in part (R4-3):** the Go domain and service units follow #13's rules.

## Choices settled by the design review, round 5 (after the approval)

- **The one rule for initialization and releases (R5-B1, R5-B2):** stated once, in the contracts:
  every write `InitCapacity` makes, restores included, compares this call's own mark, with no
  retry; every release on a mark rewrites it, a mark without `prev` included. So a release during
  a call leaves the node marked for a rerun, and none is lost.
- **`ConfirmDeletion`'s callers stay today's (R5-B3):** whichever identity `auth.go` allows for
  the node (its agent today, its data plane after #13's S12) or an administrator; S11 does not
  depend on #13's S12.
- **A restored blocked node exits 2 (R5-B4)** with a line saying to run `--all` once its blocker
  clears.
- **`previous_*` and `had_ledger` count a mark's `prev` (R5 nit 3).**
- **Growth (cross-plan with #70):** each growth step charges this ledger at soft in the
  transaction that exposes the new chunks; #70 adds it and its test (since #70's round 6, #70
  lands with or after #72; this replaced "whichever of #70 and #72 lands second").

## Choices settled by the design review, round 6 (after the approval)

- **CLI lines (R6-B1, R6-B2):** a blocked target whose restore raced a release (it keeps `prev`)
  gets `raced a release: run it again`; `blocked_by` is set only for the call's targets, so a
  node the call did not touch never makes it exit 2.
- **Growth's design side (R6-B3):** once #70 has landed, its `ExpandVolume` steps charge the
  ledger by #70's "Charges"; #70 adds it with `TestExpandChargesLedger`. Growth leaves the intent's open list. (Changed after #70's round 6:
  #70 lands with or after #72 and adds the charge itself; it has no step-1 refusal to remove.)

## Settled before implementation (2026-12-24)

The plan was approved before #90, #17, #18 and #13 were built. Fitted to the code as it is now; where this section and the
design or the contracts differ, this section wins. The intent does not change. What is taken from #90's approved budgets
(`docs/issues/90/budgets.md`, "Reports and replacement charges" and the transaction table) is marked **(#90)**.

**What exists already:** `domain/capacity.go` has `Charge`, the claim (schema 2, with the charge of each store) and the
alive report's record, none of them used; a tombstone has a row for each store with its bytes and slots; every node has a
store UUID and generation; the drain takes a refused destination out of its candidates (S8, #18).

**What changes:**

1. **A copy belongs to a store, the ledger to the node (#90).** `capacity/<node>` stays the one ledger; copies of two stores
   of one node are two copies. The volume's charge is the sum over its chunks of `CopyRefs(chunk, nil)`, a chunk size and a
   slot each, plus one slot for each of the header's `fenced_refs`: what the tombstone's rows already hold.
2. **S1: the report is in the heartbeat as `capacity = 72`,** five figures. The request already names the store and its
   generation, so `CapacityReport` does not repeat them (#90 had it do so). The stored value is `AliveReport`,
   schema 2; one whose store is not the node's present one is no report. The heartbeat's transaction is as it is.
3. **S3: at most 110 nodes a create (#90),** not 116: admission has six more compares, and the tenancy plan adds four.
4. **S3, S5: the claim's transaction is `admitIdentityCreate`,** which comes after the plan of the chunks is stored in many
   steps. It reads the ledgers and the reports again there, checks the room of each node for all the copies placed on it at
   soft, and charges them. A ledger that moved is read again without a new placement, up to 32 times; only a node that
   no longer has the room makes the create place again. Otherwise a large volume would hardly ever be admitted beside others.
5. **S3: replacing a store (`ReplaceReplicaStore`, new since the plan) charges the new store's copy** at hard, as a move does
   (#90). The old store's copy stays charged when it is released. **Known limit, as approved (S11, Risks; #90):** a
   lost disk cannot confirm its releases, so its copies stay charged until the node is forgotten or their
   volumes are deleted. A node whose ledger is above about half its budget therefore cannot rebuild on a new disk in place;
   the chunks move to other nodes instead. **Worse than it was approved (review, R2-S2):** deleting the volumes gives nothing back
   either, as a store that is gone can never confirm; the charge lasts for as long as the node is in use. Goes to `docs/followups.md`.
6. **S4: the rollback of a create that never finished writes no ledger (#90, #76):** it must work when etcd is out of
   space, where every write but a deletion is refused. It leaves the claim key. No store can hold a copy of a volume not
   published (no grant is given for one), so nothing has to be confirmed. A claim is **live** while the header is at the
   claim's own revision, which one transaction wrote; any other claim is **left over**, and is settled in a transaction of its
   own: header compared as read, claim deleted, each node's ledger by the release rule. Done after the rollback, by the recovery
   pass, and before an admission of the same name, which compares the claim key's absence. A claim whose revision is the
   published volume's first epoch was left by an older instance that finished the create: it is removed, and releases nothing: the volume's deletion does so before anything else, as without the header the claim
   would look left over (review, R1-S1). While the header does not parse, the claim stays and blocks its nodes in S6; the
   volume's deletion removes it and releases nothing.
7. **S4: `ConfirmDeletion` releases what the store's row holds.** The tombstone gets no `charges`, and an older instance
   cannot drop them. **A damaged volume's rows** hold one byte a chunk, its chunk size being unknown: no
   multiple of the smallest chunk size, so they are recognized, also beside real ones, release nothing, and block their node in S6.
8. **S11: `ConfirmRelease` takes 64 chunks (#90)** and compares the ledger too: 69 compares. No node becomes a fence holder any
   more (#13, item 5), so it releases n chunk sizes and n slots, and no slot is kept.
9. **S6: the snapshot is read in pages** (`BeginSnapshot`, `ListPage`) at one revision, not as one list of all metadata; #90
   asked for bounded reads. A snapshot lives 30 s: one that ends fails the call (`ABORTED`), its nodes left marked. The
   recorded charge is: each published volume, one being deleted included until its tombstone is published; each pending row of
   a published tombstone; **every claim, a left-over one too,** because its settlement will subtract it. A volume being
   created without a claim (by an older instance) counts by its stored plan. The transactions compare the identity mode: 119
   marks a batch.
10. **S6: a chunk record that does not parse** blocks the nodes whose id it contains, as a damaged header does those
    its chunks name.
11. **`ForgetNode` changes no ledger (#90):** a forgotten node takes no copy again.
12. **S10: agents may not heartbeat at all** since #90. A report comes from the node's `io` identity; an administrator's
    heartbeat with one is refused, and one without leaves the node without a report until its next own heartbeat.
13. **S11's tests** `TestFenceHoldersAtMost16` and the slot kept are void with item 8.

**Unchanged:** the watermarks, the room rule, the one rule for initialization and releases, the CLI and its exit codes, the
errors' texts, the upgrade order. Growth stays #70's.

**For the tenancy plan (#90):** a create's admission compares seven records and a ledger for each node, one of the seven the
claim's absence, which `docs/issues/90/budgets.md` does not count. Its four more compares would make 121 at 110 nodes, above 120: with tenancy
the limit is 109 nodes, or one compare less.

**Differences found by the conformance check:**
- **S5, refusals:** the text gives the figures of at most eight nodes, the fullest first, and counts the others: it travels in a header of
  bounded size, and 500 nodes would not fit. The same for the nodes without a report or a ledger.
- **Lab check:** not metadata only. A chunk moves only once its first copy exists, so the check attaches its one-chunk volume on fl-b once,
  and needs hosts that can attach (#83). It still writes no data.
- **The claim's charges in #76's recoverable creation,** open in the intent, are built: the claim is made with the admission of the stored plan.
