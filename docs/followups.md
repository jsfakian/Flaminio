# Open items and how to close them

What phase 1 left unfinished, with a plan for each: what to build, how to know it works, and in
which order. Each item names the step of [phase1-plan.md](phase1-plan.md) or the later phase it
belongs to.

The open work is tracked as
[issues labelled follow-up](https://github.com/jsfakian/Flaminio/issues?q=label%3Afollow-up),
in [milestones](https://github.com/jsfakian/Flaminio/milestones) ordered by what they depend on.

| # | Item | Why it matters | Order | Issues |
|---|---|---|---|---|
| 1 | Read performance, and a write benchmark that can be trusted: [performance plan](performance-plan.md) | Reads meet 90% of raw at QD32 (95%) and 1M (≈ 100%); 1M writes now reach about 90% of raw ([#10](benchmarks/2026-10-29-writes-1m-floor.md)); only 4K QD1 reads (84%, #9) remain | Next | [#9](https://github.com/jsfakian/Flaminio/issues/9), [#10](https://github.com/jsfakian/Flaminio/issues/10) |
| 2 | Reconciliation after a replica restart | Done: the first read after both replicas of a 16 GiB volume restarted waits 0.2 s (was 160 s) | Before the chaos run (step 8) | [#11](https://github.com/jsfakian/Flaminio/issues/11) |
| 3 | Copying unwritten ranges | Done: a resync of 4 GiB written moves 4.3 GiB and stores 4.0 GiB (was 16 GiB) | With item 2: same tools | – |
| 4 | Failure domains in placement | Done: zone and rack placement, from `metactl` and the StorageClass, kept by moves and drains; the lab cannot show physical independence | Before the edge profile | [#7](https://github.com/jsfakian/Flaminio/issues/7), [#18](https://github.com/jsfakian/Flaminio/issues/18) |
| 5 | More than one volume per node | Runtime/CSI merged (#109); kernel, cleanup and CSI mount checks pass; full node, fault and performance gates pending | Qualification on admitted hosts | [#15](https://github.com/jsfakian/Flaminio/issues/15) |
| 6 | Fuzzing actually running | `make fuzz` runs every target; the 10-minute run each is open (weekly in CI) | Now: small | [#4](https://github.com/jsfakian/Flaminio/issues/4) |
| 7 | Short-lived certificates, rotated | Built: every process picks up a renewed certificate without a restart, and `make pki-renew` renews the lab's. `make rotation-test` has not run yet | Issuing from the operator's CA, with the operator ([#43](https://github.com/jsfakian/Flaminio/issues/43)) | [#16](https://github.com/jsfakian/Flaminio/issues/16) |
| 8 | Deleting a volume's replicas | Done: 100 PVC create/delete cycles leave the stores' used space where it started. After #90 activation, own-node IO lists and confirms exact store refs | With the node agent (step 6) | [#8](https://github.com/jsfakian/Flaminio/issues/8) |
| 9 | The data plane in Kubernetes | `flaminio-io node` runs as a systemd unit beside the kubelet; the CSI node plugin drives it through its control socket | With the node agent (step 6) | [#12](https://github.com/jsfakian/Flaminio/issues/12) |
| 10 | A faster first attach after a restart | Attach limits sized for what an attach does now (docs/issues/6); partition scanning goes off once libublk accepts the flag (ublk-org/libublk-rs#72) | With item 2 | [#6](https://github.com/jsfakian/Flaminio/issues/6) |
| 11 | Draining volumes that are not attached | Built: a drain moves a volume that no client holds through a maintenance target, a target without a device. `make drain-unattached` has not run yet | A run on hosts that can attach a volume | [#17](https://github.com/jsfakian/Flaminio/issues/17) |
| 12 | Zero-copy local reads after an attach | With `--zero-copy`, local reads that waited for reconciliation fail with EINVAL, and the target drops the local replica for 3 s each time | Before the chaos run (step 8) | [#5](https://github.com/jsfakian/Flaminio/issues/5) |
| 13 | Replicas left behind by moves | Built: nodes delete the copies that moves, replacements and deletions leave, and `flaminio-meta forget` clears what waits for a node gone for good. Lab check not run yet | A run of `scripts/checks/releases.sh` on hosts that can attach a volume | [#13](https://github.com/jsfakian/Flaminio/issues/13) |
| 14 | Tombstones on nodes outside Kubernetes | Done: every data node's own data plane sweeps, and nobody confirms by hand | Later items in §14 | [#14](https://github.com/jsfakian/Flaminio/issues/14) |
| 15 | Reclaiming CSI incarnation profiles | The CSI node state never removes a profile and counts profiles toward its 16,384-record bound: after about 16k volume incarnations on one node, new stages and publications are refused for good | Before production use of #79 | [#79](https://github.com/jsfakian/Flaminio/issues/79) |
| 16 | Raw-block readonly | Implemented: each readonly raw-block publication binds a read-only ublk device of its own; the shipped-image root test passed; the lab step waits for a run on §18's hosts | A run of `make csi-test` on §18's hosts; a release gate | [#79](https://github.com/jsfakian/Flaminio/issues/79) |
| 17 | Another kubelet profile, and the lab | The CSI node plugin serves only upstream kubelet v1.35.0; the lab now runs it through kubeadm with the install the plan requires, not yet run there | Before the next CSI lab run | [#79](https://github.com/jsfakian/Flaminio/issues/79) |
| 18 | CSI mount ownership checks not yet run | The admission policy on a real API server, `make csi-mount-test` in the shipped image, and a deployment on qualified nodes | Before release of #79 | [#79](https://github.com/jsfakian/Flaminio/issues/79) |
| 19 | Capacity that placement knows | Built, first step: a ledger of what each node has promised, charged by creates, moves and replacements and refused beyond the watermarks. `make capacity-check` has not run yet. Open: a policy for each device class, with overcommit and the 90% watermark for moves by choice; an error for writes, and what a target does, when space runs out; a reserve for the largest failure domain ([#45](https://github.com/jsfakian/Flaminio/issues/45)); rebalancing; locality; alerts and metrics; several disks per node; measured operating limits; retiring a lost store. Limits below | A run on hosts that can attach a volume | [#72](https://github.com/jsfakian/Flaminio/issues/72) |
| 20 | Replacing the replicas of a failed node | Built, first step: node states, a wait that the service's outages do not count in, and moves that the metadata service requests; off by default. `make rebuild-test` has not run yet | A run on hosts that can attach a volume, then the open steps in §20 | [#45](https://github.com/jsfakian/Flaminio/issues/45) |
| 21 | Scrubbing and repair | Built, first step: each node reads its disk's stored blocks and reports those that do not match their checksums. Nothing is repaired. `make scrub-check` has not run yet, and what a pass costs is not measured | A run on hosts that can run the fixture build, and the measurement, then the open steps in §21 | [#46](https://github.com/jsfakian/Flaminio/issues/46) |
| 22 | Gray failures: a replica that is slow, but not down | Built, first step: a target prefers the other replicas for reads while a node's writes are late. Writes still wait for it. The thresholds are not measured, and `make gray-failure-check` has not run yet | The measurement before a rollout, and a run on hosts that can attach a volume, then the open steps in §22 | [#47](https://github.com/jsfakian/Flaminio/issues/47) |
| 23 | Growing volumes | Built, offline: raw block and ext4, off by default. One missing node of a new chunk stops the volume, so the flag stays off outside the lab. `make csi-expand` has not run yet | Placing a pending initial copy again, before the flag goes on elsewhere; a run on hosts that can attach a volume; then the open steps in §23 | [#70](https://github.com/jsfakian/Flaminio/issues/70) |
| 24 | Volume limits and background work | Built, first step: limits on a volume's requests and bytes, from its StorageClass; off by default. `make qos-check` has not run yet | A run on hosts that can attach a volume, then the open steps in §24 | [#75](https://github.com/jsfakian/Flaminio/issues/75) |

**Limits of the capacity ledger (#72):**
- A copy is charged until its node confirms its deletion. Those of a lost disk cannot be confirmed, not even once their
  volumes are deleted: they stay charged for as long as the node is in use, and each lost disk adds to them. Open: a way for an
  administrator to retire a lost store, which would also free the ids of the deleted volumes. Until then, a node whose ledger is above about half its budget cannot rebuild on a new disk in place
  (`ReplaceReplicaStore` answers `RESOURCE_EXHAUSTED`, and the target asks again every 2 s): drain it instead.
- A copy deleted by hand gives nothing back until its volume is deleted and the node confirms that. A node that was forgotten keeps its charges,
  which no longer matter.
- An interrupted creation keeps its charge until it is finished or deleted (`flaminio-meta delete`); `capacity-init` lists
  them in `claims`.

## Correctness audit (2026-11-12)

The [audit report](audits/2026-11-12/README.md) adds confirmed defects outside the original
follow-ups: [#76](https://github.com/jsfakian/Flaminio/issues/76) interrupted creation
  (immutable plan + recovery; [ADR 0016](adr/0016-create-retains-immutable-admitted-plan.md)),
[#77](https://github.com/jsfakian/Flaminio/issues/77) inconsistent volume reads (fixed: validated
header/prefix snapshots, commit-pinned Attach responses and atomic named ISR views;
[implementation and validation report](issues/77/report.md)),
[#78](https://github.com/jsfakian/Flaminio/issues/78) drain admission
(fixed: placement-gate CAS, durable earlier reservations and same-generation `CheckDrain`;
[implementation and validation report](issues/78/report.md)),
[#79](https://github.com/jsfakian/Flaminio/issues/79) CSI mount ownership,
[#80](https://github.com/jsfakian/Flaminio/issues/80) geometry validation (fixed: shared whole-chunk
admission and future-view budget, checked CSI capacity/identity retries, and validation before
engine/session/store mutation; [implementation and validation report](issues/80/report.md),
[ADR 0018](adr/0018-admit-only-representable-volume-geometries.md)),
[#81](https://github.com/jsfakian/Flaminio/issues/81) ISR RPC batching (fixed: fair batches of
at most 64 changes, stale-reply guards, production-bound fixtures and 129-chunk recovery
interoperation; `make lint test race hygiene contracts sim` pass, with the review correction
validated by `make fmt lint test`; [implementation report](issues/81/report.md)),
[#82](https://github.com/jsfakian/Flaminio/issues/82) node-wide shutdown assertions (fixed: evidence-gated marks, ADR 0015; lab refuse pending) and
[#85](https://github.com/jsfakian/Flaminio/issues/85) io_uring buffer lifetime on error (fixed on `issue/85-io-uring-batch-validation-borrowed-buffers`: preparation before publication, ownership drain/fail-stop, `make lint test race hygiene contracts` pass; `make miri` covers aligned helpers only; `make sanitize QUICK=1` pass).
The subsequent issue-plan review reproduced Fenced uncertainty framing overflow, tracked by
[#86](https://github.com/jsfakian/Flaminio/issues/86): bounded per-volume uncertainty arenas,
per-chunk maximum-Version covers, checked Fenced reports and captured Hello rows address the
overflow independently of geometry admission. Resync retains pending-write evidence and
unresolved source retirement. Coarsening can increase takeover reconciliation traffic;
unsupported legacy held sets are quarantined without deletion and strict consumers require
coordinated producer rollout. See [ADR 0017](adr/0017-bound-uncertainty-with-per-chunk-covers.md)
and the [implementation report](issues/86/report.md) for validation/review status. Complete
geometry/transport admission is tracked by #80 above; aggregate scheduling/resource limits remain #75.
The clock contract in [#83](https://github.com/jsfakian/Flaminio/issues/83) is implemented:
operator-qualified physical Linux admission, checked BOOTTIME lease/takeover timing, sticky
process quarantine with retained I/O ownership, and signed current-process handoffs issued
only after a new Attach epoch. Independent code/security review is clear after two rounds;
full lint/test/race/hygiene/contracts/sim and quick sanitizers pass. See the
[implementation report](issues/83/report.md) and
[ADR 0020](adr/0020-admit-qualified-physical-clocks-and-quarantine-faults.md).
Local injected-clock/native/model fixtures do not qualify physical hardware; unqualified lab
VMs are refused. Block-interface conformance
([#84](https://github.com/jsfakian/Flaminio/issues/84)) has its tests and a kernel check
(`make block-contracts`), which [passed on kernel 7.0](benchmarks/2026-12-23-block-contracts.md);
evidence on the minimum kernel, 6.6, and on a physical disk stack remains. Remaining audit findings need their own
adversarial checks. Proposed ADRs 0007–0011 record the other design corrections.

[#90](https://github.com/jsfakian/Flaminio/issues/90) binds replica membership to the opened
store UUID and a service-owned lifetime. Implementation is on
`issue/90-store-incarnation-authority`. A new database starts in identity mode `LEGACY` and
needs administrator `enroll-store` activation before create or attach. Snapshot and root
identity profiles refuse. After ordinary ISR removal the current target drives
`ReplaceReplicaStore` and reconstructs the current chunk before join. Nodes delete the copies
that moves and replacements release. Still open: a move or replacement whose destination store is
lost again cannot be cancelled (§13). Lab
checks passed on the two physical servers, disk replacement under load included
([report](issues/90/report.md)). With two volumes rebuilding at once under writes over 1 GbE, one
copy timed out 4 times before it went on: copies in flight are bounded for each volume, not for
each link. #61 cloud policy and the later steps of #45 (§20) are not
part of this issue. The issue-local ADR stays Proposed.

## 1. Read performance

Superseded by the [performance plan](performance-plan.md), which adds a profile, measurement
rules and a plan for writes. Kept below for history.

**Where the time goes.** The ublk queue thread is CPU-bound (`perf`, 2026-10-09). Per I/O it
pays for:
- the engine's bookkeeping (B-tree maps, small allocations);
- the target state machine;
- a copy for remote pieces;
- checksum verification;
- one queue for the whole volume.

**Steps:**
1. **Profile-driven trimming of the per-I/O path.** Pre-allocated op slots instead of maps keyed
   by op id, and no `Vec` building in the hot path. *Done when:* 4K depth 32 reaches ≥ 85% of raw
   on fl-b; checked with `make bench-node`.
2. **Several ublk queues.** One reactor thread per queue; each owns its share of the tags.
   - The engine stays single-threaded, but becomes cheap to call. Reads that the local replica
     serves go through a lock-free admission check per queue, and only ISR, lease and session
     changes need the engine.
   - *Done when:* 1M sequential reaches ≥ 85% of raw (it is at 55%, limited by one thread).
3. **Zero-copy for writes** (ublk user-copy or auto buffer registration on kernel ≥ 6.15), so a
   write is not copied into a `Vec` before it is sent and committed.
4. **Benchmark target** `make bench-node`: the fio read jobs on the attached volume and on the raw
   disk, three runs each, the same day, results in `docs/benchmarks/`.

## 2. Reconciliation after a replica restart

A restarted replica reports whole chunks as uncertain (replication-protocol.md §6), and the next
new target copies them all.

**Steps:**
1. **Digest-first reconciliation.** ✅ (protocol, simulator, store, data plane)
   - A new request, `Digest{chunk, ext}`, returns per-block CRC-32C values taken from the
     store's metadata, so no data is read. They are digests of what a read returns: an
     unwritten block gets the zero block's CRC, so replicas compare by content whatever their
     layout. One request covers up to a default chunk (65 536 blocks).
   - The target repairs only the blocks whose digests differ between ISR members.
   - In the simulator, a replica's digest is its block values. A new mutation, trusting
     digests from a single member, must be caught (`catches_trust_single_digest`).
   - *Lab, 2026-10-28:* after restarting both replicas of `vol1` (16 GiB), the first read
     waited 0.21–0.25 s, and one block of every chunk was read within 0.9–1.0 s (was 152–160
     s). Without zero copy; with it, see item 12.
   - The lab found two bugs on the way: unwritten blocks without a digest counted as differing
     from written zeros (a restart rewrote about 12 GiB of zeros onto fl-c), and repair-sized
     digest requests (256 blocks) kept the first read at 5–8 s.
   - Reconciliation order ✅ ([issue #11](https://github.com/jsfakian/Flaminio/issues/11)):
     chunks fenced together are reconciled from chunk 0 up, and a chunk a client waits on goes
     first. *Lab, 2026-11-04:* the first read after restarting both replicas of `vol1` waited
     0.13–0.17 s for chunk 0 and 0.14–0.16 s for chunk 32 (main: 0.20–0.24 and 0.19–0.27 s);
     see [the results](benchmarks/2026-11-04-reconcile-order.md).
2. **Persisting the uncertain set at checkpoints** (a format v1 compat feature), so a restart
   reports only what was really uncertain. Optional once item 1 is in. The durable dirty record of
   [issue #44](https://github.com/jsfakian/Flaminio/issues/44) (its step 1) needs this first: a record that a
   new target may trust must also cover what a restarted replica is uncertain of.

## 3. Copying unwritten ranges

**Steps:**
1. **A store query for mapped extents:** `mapped(key, range) -> extents`. ✅
2. **Resync and repair copy only mapped extents.** ✅ Protocol `Mapped` / `Discard`; the target
   probes the source before `BeginResync`, copies only mapped blocks, and discards holes on the
   joiner (with `force_copy` so writes during the probe are not lost).
3. **Digests for resync too:** ✅ after Mapped, the target digests source vs joiner and copies
   only disagreeing blocks (same `Digest` request as item 2).
4. *Lab, 2026-10-28:* a 16 GiB RF1 volume with 64 MiB written at the start of each chunk (4
   GiB) moved, chunk by chunk, from fl-a to fl-b, where it had no replica. fl-b received
   4 356 MiB over the overlay, WireGuard overhead included, and stored 65 536 clusters
   (4.0 GiB); every written range read back, and unwritten ranges read zeros. Resyncing `vol1`
   back onto fl-a, which already held its data, moved 46 MiB for 16 GiB.
   - The lab found that a whole-chunk `Mapped` probe was longer than the frame decoder allowed
     for a request: the replica closed the session on every attempt. Probes now have their own
     limit (65 536 blocks), and a larger chunk is probed in pieces.
5. **What a target that did not see the writes costs** ([issue #44](https://github.com/jsfakian/Flaminio/issues/44)):
   a target that ran while a member was away resyncs it from its dirty set; one that replaced it compares every
   chunk whole. The target logs what each resync did (`resync_summary`), and
   [`scripts/checks/dirty-resync.sh`](lab.md#dirty-region-resync-44) measures both. **Owed: its run;** there is no
   figure yet. The check is written for fl-a and fl-b, VMs whose clock #83 does not admit: before it can run, it must be
   adapted to the physical nodes, or the VMs qualified. Whether to build a record of the dirty blocks that
   outlives the target is decided from it, by the budget in [the decisions](issues/44/decisions.md).
6. **Open: a chunk's join restarts the member's other resyncs.** Since #90 a session's grant is fixed when it
   opens. A committed join changes the member's role on that chunk, so the target opens a new session, which aborts
   every other round on that member; each is planned and compared again. No data is at risk. Item 5's check fails a
   run with an aborted round, so it is expected to fail until this is fixed: fix this before measuring
   ([#132](https://github.com/jsfakian/Flaminio/issues/132)).

## 4. Failure domains in placement

**Steps:**
1. **Labels:** ✅ nodes register `topology.kubernetes.io/zone` and `flaminio.io/rack`. The CSI
   node plugin (the node agent for now) copies them from the Kubernetes Node object; lab
   registration via `metactl` / `lab.sh` sets them on fl-a and fl-b directly.
2. **Placement:** ✅ `Place` takes a failure-domain level per volume (`node` | `rack` | `zone`)
   and puts no two replicas of a chunk in one domain. `strict` refuses if the topology is short;
   `bestEffort` falls back a level (ARCHITECTURE §8.2, §9). At `rack` or `zone`, `strict` counts
   a node without that label as no domain and, with two replicas or more, places nothing on it
   ([#18](issues/18/spec.md)). Threaded through Spec,
   CreateVolume and CSI StorageClass `failureDomain` / `failureDomainPolicy`.
3. **Tests:** ✅ Go tests in `meta/domain` with synthetic topologies (no two replicas share a
   domain; load spreads; strict refusal; bestEffort fallback).
4. **Lab:** label fl-a and fl-b as different zones (scripted in `lab.sh` meta smoke; for CSI,
   `kubectl label node fl-a topology.kubernetes.io/zone=lab-a flaminio.io/rack=rack-a` and the
   same for fl-b with `lab-b` / `rack-b`). The lab cannot show real independence (one switch,
   and fl-w shares a server with fl-a); that needs a third physical server.
   - *Lab, 2026-10-28, through `metactl`:* zones lab-a and lab-b put every chunk on fl-a and
     fl-b; with both nodes in one zone, zone/strict was refused ("1 distinct zone domains, 2
     replicas") and zone/bestEffort fell back to racks; re-registering a node's zone kept its
     rack.
   - *Through Kubernetes:* the CSI node plugins copied `zone-a` and `zone-b` from the Nodes,
     and a PVC on a zone-strict StorageClass got a replica in each. With both Nodes in one
     zone, the PVC stayed Pending: `ProvisioningFailed ... 1 distinct zone domains, 2
     replicas`.
   - ✅ Moves and drains keep a volume's failure domain, which it records
     ([#18](issues/18/decisions.md)). Left: `make domain-drain-test`, which has not run yet.

## 5. More than one volume per node

The [approved #15 implementation](issues/15/report.md) adds the shared engine worker,
generation-aware routing, 1–16-volume registry (default 8), durable per-volume run marks,
trusted device cleanup records, authoritative CSI device pinning and bounded replica deletion.
Queue threads retain the existing fast-read rules under the shared engine lock. Process-bound
handoffs and clock quarantine from #83 remain required.

Local Rust/Go, model, fuzz, sanitizer and interoperability checks are recorded in the report.
The original implementation merged in PR #109. The [post-merge lab record](issues/15/lab-gates-2026-12-03.md)
records actual Linux 6.8/7.0 kernel-control, production cleanup/CLI and real CSI mount-evidence
checks, including the missing-device error fallback and its correction. Required physical
qualification is still open: full admitted-node held-device/attach and queue-failure cases,
raw-block restart matrix, two-volume fio/fault/deposition checks, the 16,384-chunk deletion
bound and S12 A/B measurements. Current unqualified VMs cannot supply those results; no
replicated-storage or performance result is inferred from the standalone kernel checks.

## 6. Fuzzing

**Steps:**
1. **`make fuzz`:** ✅ `scripts/dev/fuzz.sh` installs the nightly toolchain and cargo-fuzz if
   missing, then runs every target for `FUZZ_SECONDS` each (default 60).
2. **Coverage:** ✅ on-disk format (`superblock`, `metadata_pages`, `journal`) and network
   (`repl_frame`, `capability_token`).
3. *Done when:* every target runs 10 minutes clean (`FUZZ_SECONDS=600 make fuzz`), and a crash
   found is a test case in the repository. Short smoke (`FUZZ_SECONDS=5`) is clean.

## 7. Certificates

Rotation is built ([plan](issues/16/), [ADR 0013](adr/0013-certificates-rotate-by-file-replacement.md)).
**Blocked on the operator** (phase 1 step 7+): issuing 24-hour certificates on CSR, after a
TokenReview. Until then the lab's certificates come from the CAs on the workstation.

**Steps:**
1. **The operator** (phase 1 step 7+) holds the CA and issues 24-hour certificates on CSR, after
   a TokenReview of the node's service account token. Open:
   [#43](https://github.com/jsfakian/Flaminio/issues/43) bootstraps that CA (its step 2); issuing on
   CSR stays [#16](https://github.com/jsfakian/Flaminio/issues/16)'s, once the CA exists. Settled
   for it: a process outside Kubernetes has no token, so an administrator issues a node's first
   pairs by hand, the node renews by presenting its current, valid certificate, a node down for
   longer than a life is issued by hand again, and the CA stops renewing a removed node.
2. **Rotation:** ✅ a renewer replaces the files, and every process picks them up without a restart,
   on every handshake and with no TLS session resumed. A metadata client checks that the server is
   the metadata service. Until step 1, `make pki-renew` renews the lab's certificates, from the
   workstation ([lab guide](lab.md#certificates-and-their-renewal-16)).
   **Left:** `make rotation-test`, which has not run yet: many rotations under load, an expiry, and a
   week on 24-hour certificates.
3. **Accepted:** a connection may outlive its peer's certificate; a new CA or token key needs a restart.

## 8. Deleting a volume's replicas

**Steps:**
1. **The metadata service keeps a tombstone** for each deleted volume (its id, and the nodes
   that held its chunks) until every one of those nodes confirms the deletion. ✅
   `DeleteVolume` drops the volume header and chunk metadata, writes `/flaminio/v1/tombstones/<id>`,
   and exposes `ListTombstones` / `ConfirmDeletion`. The volume id cannot be reused while the
   tombstone remains (so an agent sweep cannot wipe a recreated volume).
2. **Each node's data plane** lists its tombstones, deletes the chunks (`Store::delete_volume`:
   every chunk of the name, whatever its fence), and confirms. ✅ After #90 activation that
   sweep is own-node IO against the opened ReplicaRef. The CSI node plugin authenticates as
   agent and cannot list or confirm identity tombstones.
3. *Lab, 2026-10-28:* 100 cycles of a PVC (RF 2, 1 GiB) and a pod writing 16 MiB through
   its filesystem, alternating fl-a and fl-b, then both deleted: about 20 s a cycle. Afterwards
   fl-a and fl-b had the same chunk replicas and clusters in use as before (168 / 431 167 and
   144 / 393 216), and no tombstone was left.
   - Left: data nodes outside Kubernetes (item 14).
   - Done (docs/issues/8): a move can no longer slip past `DeleteVolume`. A deletion first marks the
     volume's header as deleting, which fences off moves and ISR changes (they compare the
     header), then lists the chunks and writes the tombstone. A completed move's source, which
     no record names any more, is item 13's.

## 9. The data plane in Kubernetes

**Steps:**
1. **The node agent** (step 6) runs as a DaemonSet with the data plane in the same pod,
   privileged, with the data disk and `/dev/ublk*` from the host. The control socket moves to
   a directory shared by the agent and the CSI node plugin.
2. **Upgrades:** a node's data plane restarts only after its targets have moved away (drain);
   replicas rejoin by resync.
3. *Done when:* `make node-up` is no longer needed in a Kubernetes lab, and a rolling upgrade of
   the DaemonSet keeps a pod with a PVC running.

## 10. A faster first attach after a restart

When an attach completes, the new target must still reconcile. Reads of chunks reported uncertain
wait for it.
- **Item 2 fixed the cause:** reconciling 16 GiB after both replicas restarted takes about 1 s.
- **The attach no longer waits for reads** (docs/issues/6, measured on Linux 7.0). The control
  socket answers in under 0.1 s, even when the first read waits 5.8 s for a takeover: the kernel's
  partition scan runs after the device has started.
- **Done: limits sized for what an attach does now.**
  - The data plane answers a control command within 50 s: 30 s for the metadata service, 10 s
    to add the device, and 10 s to start it.
  - The CSI node plugin waits 60 s, unless kubelet's deadline comes first.
  - An attach that times out is dropped in the engine, so a late metadata answer cannot start
    a target without a device. It is also withdrawn on the control socket if it has not begun.
- **Pending: partition scanning off** (`UBLK_F_NO_AUTO_PART_SCAN`, which Linux 7.0 has). It
  keeps a partition table inside a volume off the host. libublk 0.4.8 refuses the flag; it goes
  in once a release includes ublk-org/libublk-rs#72.

## 11. Draining volumes that are not attached

Moves are carried out by the volume's target, so a volume without one kept its replicas on a
draining node until it was next attached.

**Steps:**
1. ✅ **A maintenance target** ([#17](issues/17/decisions.md)). The record says whether a client holds the
   volume. For one that is not held, the drain makes a node with a replica, or about to have one,
   its target, without a ublk device; it resyncs and moves, then ends.
2. **Left: `make drain-unattached`,** which has not run yet.
3. **Left, by design:**
   - a held volume whose target does not run is not moved: the drain waits for it;
   - a volume detached before this change needs one `flaminio-meta unhold`
     ([lab guide](lab.md#upgrading-and-going-back-docsissues17));
   - a volume that no client holds and that is short of replicas, with no drain, is not repaired;
   - each node's listing of its maintenance reads every volume's header, every 5 s: an index would
     avoid it.
4. *Done when:* draining a node that holds replicas of unattached volumes completes, and
   attaching those volumes afterwards finds their data on the new nodes.

## 12. Zero-copy local reads after an attach

Found in the item 2 lab check. With `--zero-copy`, a local read that waited for reconciliation
right after an attach fails: io_uring's `ReadFixed` into the request's auto-registered buffer
returns EINVAL. A failed local read gets no reply, so the target drops the local replica from
the ISR after its request timeout (3 s), then resyncs it. On `vol1` this happened 4–5 times per
attach: the first read still came in 0.2 s, but every chunk was readable only after 7.2 s
instead of 1 s.

**Steps:**
1. **Find why the buffer is not valid:** the device and the kernel's partition scan read first
   and wait; the frontend now logs which step of a zero-copy read failed.
2. **A failed local read should fail over to another ISR member** for that request, not drop
   the local replica.
3. *Done when:* restarting both replicas of `vol1` with zero copy logs no failed local read,
   and every chunk is readable within the time measured without zero copy.

## 13. Replicas left behind by moves

A move ends with the source dropped from the chunk's replicas in the metadata service, but the
source keeps its copy on disk. After the item 3 check moved all 64 chunks of a volume from fl-a
to fl-b, fl-a still held them (4 GiB) until they were deleted by hand through the control
socket (`node.sh delete`).

**Steps:**
1. **Done (#90, [docs/issues/13](issues/13/decisions.md)): each node's data plane deletes them.** A drop records the
   store it released; the node lists its releases every 30 s, deletes the copies and confirms. `flaminio-meta forget`
   clears the releases and tombstones of a node gone for good.
2. **Left: the lab runs** of [`scripts/checks/releases.sh`](lab.md#copies-that-moves-and-deletions-leave-13), and of the
   checks that `make drain-test` and `scripts/checks/resync.sh` make since: the node left keeps no copy.
   *Done when* they pass, and draining a node leaves no chunk replicas of the drained volumes on its disk.
3. **Later** (docs/issues/13, decisions):
   - a move to a forgotten or lost destination cannot be cancelled, and a move and a replacement of one
     chunk can wait for each other for ever (#134);
   - a tombstone can keep its id taken when it is not known what the deletion had to delete (the decisions say
     when), and no command frees it. The same holds for one that waits for a store formatted since, and `tombstones` lists only what
     waits for the stores that the nodes have now;
   - a volume's deletion does not cancel a session whose grant has just finished, which may leave a chunk that no
     record names. `node.sh copies` lists it;
   - copies that no record names are deleted [by hand](lab.md#deleting-volumes-and-the-copies-they-leave), and only by
     the volume's name: fl-c held about 136 on 2026-11-02;
   - each listing of a node's releases reads every chunk record, every 30 s a node: an index of releases by node;
   - `delete VOLUME` on the control socket needs no token: root on a node can delete the copies of any volume there;
   - when the metadata service is slow, `ChangeIsr` requests sent again take places in the data plane's queue of calls
     to it. The queue is bounded since the plan was written: once it is full, further calls are refused, others' too.

## 14. Tombstones on nodes outside Kubernetes

After #90 activation, each data node's own IO sweeps tombstones (item 8). While it is down, its replicas of
deleted volumes stay, and the volume ids stay taken.

**Steps:**
1. **Done (#90, docs/issues/13): no data node is without a sweep.** The data plane does it, not the node agent,
   fl-c's too; `vol-confirm` and `flaminio-meta confirm` are gone.
2. **Done (docs/issues/14), and replaced by step 1: confirming by hand, for fl-c.**
   - *Lab, 2026-11-02:*
     - The one-time cleanup: `vol-confirm` freed wbench and volb, each pending for fl-c only
       since 2026-10-30; no tombstone was left, and the service logged both confirmations with
       fl-c's confirming identity, address and certificate serial. That historical run used the
       then-current agent confirmer; after #90 activation, confirmation is own-node IO or an
       administrator.
     - A campaign of RF 1 on fl-b, one job, two repetitions, from fl-b's node stopped: every
       reset deleted wbench and its replicas (fl-b started formatted when stopped) and left no
       tombstone.
     - A campaign whose `$VOL` (volb) was on fl-c stopped at its start with the procedure;
       after `vol-confirm`, the same command with `RESUME` went on and finished.
     - `vol delete` and `vol create` of volb, twice: each deletion stopped pending for fl-c,
       and completed after `vol-confirm`; volb exists (RF 2, not written).
     - A volume written on fl-c (1 GiB) with fl-c's node stopped: the deletion started the
       node, deleted its 4 replicas, then stopped; `vol-confirm` refused while the node was
       down, and confirmed once it ran.
     - fl-c holds about 136 chunk replicas that no volume record names: older leftovers, #13's.
3. **Later** (docs/issues/14, decisions):
   - a tombstone's incarnation, given by the listing and required by the confirmation, so that a
     confirmation cannot land on a later deletion of the same name;
   - a lab-wide lock: two harness runs at once can delete each other's replicas;
   - the token key and the etcd client certificate on the metadata members only: fl-c holds them
     today;
   - creating a volume again under the same name: done (#30). It starts above every epoch of the
     name, and drops an earlier volume's chunks at its first session on each node. Left (#30,
     S8 and S9): the old tokens still open sessions on nodes the new volume has not reached, and
     a volume created by an old metadata service starts at epoch 0 again;
   - replicas no record names, #13's.

## 15. Reclaiming CSI incarnation profiles

The CSI node plugin's durable state (#79, decisions 79-U5b-1, -4 and -R1-5) keeps one profile
per volume incarnation seen on the node and never removes it: a corroborating cache of the
incarnation's Raw/Ext4 mode and initialization progress (metadata use state stays the authority
for formatting). Profiles count toward the store's 16,384-record bound with
the path owners, so once about 16k incarnations have been seen on a node, `createOwner` and
`putProfile` refuse and the node can stage no new volume. The refusal fails closed: nothing is
dropped or overwritten.

**Steps:**
1. **Decide a reclamation rule** that never loses history still needed, for example dropping
   the profile of an incarnation the metadata service confirms deleted, or a separate budget
   for profiles. Not chosen yet.
2. *Done when:* a node that has seen more incarnations than the bound still stages new volumes,
   and no profile is dropped while reconciliation of its incarnation may still need it.

## 16. Raw-block readonly

#79 enforces readonly for filesystem publications on the detached mount before exposure, but a
VFS readonly bit on a bound block node does not stop writes to the device, and a global
`BLKROSET` on the shared ublk device would change every other publication. Until a mechanism is
chosen, a readonly raw-block NodePublish and a reader-only raw-block NodeStage return
`FailedPrecondition` before the device is exposed (decisions 79-U6b-3, 79-U5c-5; the user's
instruction of 2026-11-13).

**Chosen (approved 2026-12-14):** a second read-only ublk device per publication, served by the
data plane ([plan](issues/79/readonly-block/), ADR 0022). **Implemented** (units RB1–RB5,
[units](issues/79/readonly-block/units.md)): the interim refusal is gone; a readonly raw-block
publication binds its own read-only device, served over the volume's live attachment.
`make csi-mount-test` passed on 2026-12-14 (Linux 6.8): with a writable and two readonly
publications of one volume on a local data plane, every write path through the readonly ones,
opened for writing as root, left the volume unchanged, `O_DIRECT` reads saw the writable one's
writes, and a plugin crash at each boundary left one device per publication and nothing after
cleanup.

**Verified 2026-12-15** on rhythm and rhythm-backup ([report](issues/79/readonly-block/report.md#lab)):
`make csi-test`'s readonly raw-block step and the reboot check by hand passed. Done.

## 17. Another kubelet profile, and the lab

The node plugin's unmount relies on the pinned kubelet's serialization and path templates
([cleanup contract](issues/79/kubelet-cleanup-contract.md)); only `kubernetes-v1.35.0`, upstream
kubelet exactly v1.35.0, is qualified. The lab now runs upstream Kubernetes v1.35.0 through
kubeadm ([lab guide](lab.md), decisions 79-U7b-K-*): `make k8s-up` writes each storage node's
kubelet inventory after verifying its kubelet, and `make csi-deploy` records the system
workloads, runs `scripts/csi-install-check.py` on the planned objects, applies
`deploy/csi/admission.yaml` (exempting kube-proxy and flannel) only when it passes, then the
driver, then the live check. The demo (`make demo-up`) stays on k3s, which the node plugin
refuses.

**Steps:**
1. Run the lab install: `CONFIRM=yes make k8s-uninstall` (the old k3s), `make k8s-up`,
   `make k8s-smoke`, `make csi-deploy`.
2. Another profile (k3s at a pinned version, for the demo or other users) needs its own pinned
   sources, ordering tests and path templates, as the cleanup contract did for v1.35.0.
3. *Done when:* `make csi-deploy` and `make csi-test` pass on the lab with the policy applied.
   `make csi-deploy` passed on 2026-12-11; `make csi-test` waits on a qualified physical host
   (§18).

## 18. CSI mount ownership: the volume check on a qualified host

**Done 2026-12-14:** `CSI_TEST_NODES="rhythm rhythm-backup" make csi-test` passed on the two
physical servers, qualified for both `physical-boottime-v1` and `kubernetes-v1.35.0`, after
`make phys-up` ([report](issues/79/report.md#lab); lab guide,
[Physical nodes](lab.md#physical-nodes-qualified-clock)).

## 20. Replacing the replicas of a failed node

A node that stays away is failed after a wait, and the metadata service requests a move for each of its
replicas ([lab guide](lab.md#node-states-and-the-automatic-rebuild-45),
[ADR 0024](adr/0024-node-failure-requests-ordinary-moves-by-an-outage-aware-wait.md)).

**Steps:**
1. **Done (docs/issues/45): node states, the wait, and the requests as ordinary moves.**
2. **Left: the lab run** of `make rebuild-test`, which has not run. *Done when* it passes, and the time
   from failed to re-protected and the rate are recorded in `docs/benchmarks/`, beside the rate of the
   link. Until then nothing is known of ARCHITECTURE §16.2's target.
3. **Open in #45:**
   - many-to-many copying: today a volume's one target reads and sends every copy of that volume;
   - a bound on the moves asked at once, and a priority of the copies below the clients' I/O. All moves
     are asked together, as in a drain;
   - a reserve of space for the largest failure domain: without it, a rebuild can find no room.
4. **Withdrawing a move whose destination is gone for good.** No command does it, and forgetting the
   destination does not either. The chunk waits for ever, and if no client holds the volume, so do its
   other chunks, until the volume is attached. A move and a replacement of one chunk that wait for each
   other are [#134](https://github.com/jsfakian/Flaminio/issues/134).
5. **Periodic compaction of the lab's etcd.** Heartbeats write a revision for each node every 3 s, and
   the rebuild's clock at most one every 5 s while a node is missing. `scripts/guest/etcd.sh` sets no
   `--auto-compaction-*`, so the history only grows.
6. **A held volume whose target's node is lost** waits for a failover: the rebuild deposes no target.
7. **A node that registers without end.** Each registration with a changed label bumps the placement gate, so a
   compromised node can delay other nodes' transitions, moves and creations. It breaks nothing: what loses is
   tried again. To do: a limit of a node's changed registrations, or no bump for labels that placement does
   not read.
8. **Done (#46): a large volume from before the identity records is drained, rebuilt and moved.** Enrollment marks a volume
   `paged_legacy` when it has more chunks than one full answer holds, and `GetVolume` refuses it. The drain, the rebuild,
   `flaminio-meta move` and `stores` read it with `ReadIdentityVolumePage`. Volumes created since are never paged. No
   lab has one: this is shown by tests only.

## 21. Scrubbing and repair

Each node reads the stored blocks of its own disk every 14 days and reports the bad ones
([lab guide](lab.md#scrub-passes-46), [spec](issues/46/spec.md)). A bad block is found, and stays bad.

**Steps:**
1. **Done (docs/issues/46): the pass, its status and its lab check.**
2. **Left: two lab runs.** Neither has been done.
   - `make scrub-check`. It runs on the data VMs, which cannot run the data plane since #83, and the physical nodes
     get no fixture build without a review of its own. *Done when* it passes on a lab whose clock is admitted.
   - The measurement: fio with and without a pass, and a pass's rate and length
     ([procedure](lab.md#scrub-passes-46)). *Done when* it is recorded in `docs/benchmarks/`, and the default of
     32 MiB/s is kept (within 10%) or lowered.
3. **Open in #46,** in this order:
   - comparing the chunks' digests across replicas: it finds copies that differ though each matches its checksum. A
     digest does not tell blocks apart that differ under equal CRC-32C values (#44);
   - the repair: a write under the volume's epoch, by its target, from an in-sync replica whose data verifies. It
     must never put an older value over a newer one: a new safety rule, with its simulator check and injected bug.
     A volume that no client holds needs a maintenance target for it;
   - the same repair when a client's read finds a mismatch. Until then, a bad block read through the replica
     service still costs that replica its place in the ISR, and the resync leaves the block bad;
   - counts of bad blocks in a disk's health;
   - the metadata pages and the journal, which are checked at recovery only.
4. **Findings and the last pass's time do not outlive a restart.** Keeping them is a change of the on-disk format.
   Until then a node restarted within its period runs no pass by itself.
5. **No schedule across nodes:** two replicas of one chunk may be read at the same time, and during a rebuild.

## 22. Gray failures

A target compares its replicas' write times, and prefers the quick ones for reads
([lab guide](lab.md#slow-replicas-gray-failure-47), [spec](issues/47/spec.md)). A write is still as slow as the slowest
replica in the ISR.

**Steps:**
1. **Done (docs/issues/47): the measurement of each replica, the judgement, the preference for reads, and the log.**
2. **Left, before a rollout: the thresholds.** The judgement is on by default, with a floor of 5 ms and `k` = 4, which nobody has
   measured. Too low, and healthy nodes lose their reads; too high, and slow ones keep them. *Done when* the healthy write times
   of each replica with RF 2 are recorded in `docs/benchmarks/`, at low and high load, and the floor and `k` are kept or
   changed by them.
3. **Left: the lab run** of `make gray-failure-check`, in both modes. Neither has been done. It runs on the data VMs, which
   cannot run the data plane since #83. *Done when* both modes pass on a lab whose clocks are admitted, and the latency
   before and after is recorded. `make chaos` must pass too, and the read and write benchmarks without a fault must not
   change.
4. **Left: the report on request** (S13). The target has the figures; they leave the node with #71's telemetry socket, in
   its schema 2. Until then there is the log only. The lab check is then to read it too.
5. **Done (#49, not yet run in the lab: §25): what `make chaos` leaves behind.** Its delay ends by a timer on the node. A run that is killed leaves a ledger, from which
   `make chaos-heal` undoes the rest. A cut still has no timer (`partition.sh`): it stays until that command.
6. **Open in #47:**
   - writes: a node that stays slow leaves the ISR, if enough replicas stay. A new safety rule, with its simulator
     check and injected bug. It must not inherit the judgement of a target whose own link is slow, which blames its peers;
   - the comparison across the cluster, by disk and device class, and the mark on a disk (`Degraded`);
   - a drain of a disk that is slow again and again, if the policy allows it;
   - a load without writes: a target does not judge by reads, and a slow judgement lapses;
   - a slow disk in the lab (`dm-delay`): until then a slow link stands for it.

## 23. Growing volumes

A volume grows while no pod uses it, as raw block and ext4 ([lab guide](lab.md#growing-volumes-70),
[spec](issues/70/spec.md), [ADR 0025](adr/0025-volumes-grow-offline-in-committed-steps.md)). It is off by default.

**Steps:**
1. **Done (docs/issues/70): growth in the metadata service, the data plane and the CSI driver, and its lab check.**
2. **First, before the flag goes on outside the lab: place a pending initial copy again.** A chunk serves once every initial copy is
   earned, and until then no copy of it moves. A node that is down or full at the attach after a growth stops the new chunk, and with
   it the mount of an ext4 volume and the way to its old data; a node that is gone stops it for ever. The same holds for a new
   volume, which has no data yet. No client write is served while a copy is pending, so the chunk is empty and nothing can be lost. *Done when*
   the drain and the rebuild (§20) move such a copy, as a new transition with its simulator check and injected bug.
3. **Left: the runs.** None has been done: `make csi-mount-test` (root; `resize2fs` on one of two real mounts), `make meta-flags`,
   and `make csi-expand`, which needs the physical nodes. *Done when* they pass. A power failure of a node with a grown volume
   waits for #82.
4. **Volumes without a recorded first epoch** (enrolled from before #90) do not grow. They would need the operation of each creation on
   disk, so that a replica knows its own copy: a change of the format and the protocol, with an ADR. Until then, copy the
   data to a new volume.
5. **#73 adds its part:** the roles, the owner of a volume, and the quota charge of each step.
6. **Open in #70:** growth of a volume in use (`UPDATE_SIZE`, and chunks added to a running target), and XFS.
7. **A growth reads every chunk record of the cluster once,** to spread the new chunks, as each creation does. The CSI driver gives an
   instance 10 s: in a very large cluster no step would commit. Nobody has measured where that begins.

## 24. Volume limits and background work

A StorageClass limits the requests and bytes per second of its volumes ([lab guide](lab.md#volume-limits-75),
[spec](issues/75/spec.md), [ADR 0026](adr/0026-per-volume-limits-act-before-the-replication-state-machine.md)). It is off by default.

**Steps:**
1. **Done (docs/issues/75): the limits, in the metadata service, the data plane and the CSI driver, and the lab check.**
2. **Left: the runs** of `make meta-flags QOS=1` and `make qos-check`, which need the physical nodes. *Done when* the check passes, and
   ADR 0026 names the kernel that kept a request for longer than its timeout.
3. **A lock for each volume in the CSI node plugin.** It handles one request at a time, so a slow format, mount or unmount of a limited volume holds
   up every other volume of the node: 17 minutes for 1 GiB at 1 MiB/s. The ownership rules of #79 rest on that one lock, so it needs a plan of its own.
   A read-only device that stops holds the same lock, up to 30 s for each try, while its reads wait for their turn.
4. **The first format under a low request limit.** `mkfs.ext4` can be cut by the kubelet's 2 minutes, and the volume is then spoiled. The guide asks for
   100 requests/s or more. An attach that only formats could go without limits.
5. **A volume that an older metadata instance made without its limits** is left for an administrator to delete. Software could do it with a delete that
   compares the first epoch and the target, as a new call.
6. **Open in #75:** changing a volume's limits, and overrides by a claim, which need ceilings for tenants; fair scheduling of rebuild, scrub
   and backup against client I/O, with bounded queues, memory reservations and priority for fencing and lease traffic; benchmarks of
   competing volumes; performance gates on fixed hardware; comparisons across RF, encryption (#50), raw devices and peer systems, with #84.

## 25. Chaos test suite

`make chaos` records what a client on the target wrote and read, and checks after the faults and crashes whether some order of its requests
explains each answer ([lab guide](lab.md#phase-1-benchmark-and-chaos-run-step-8), [spec](issues/49/spec.md)).

**Steps:**
1. **Done (docs/issues/49): step 3 of #49 for the faults of `make chaos`.** The client, the checker, the run and its healing. CI proves on a lying device that each
   kind of lie is named. The run itself has been tested against faked VMs only.
2. **Left: the lab run.** It needs data nodes whose clocks are admitted (#83), and no lab host that it reaches has one. *Done when* `make chaos` passes with 4
   rounds, and the writes in flight at each kill, the duration and fio's figures are recorded.
3. **The run on the two physical servers.** The only way to a result soon. It cuts the overlay of shared servers and kills their data plane, beside what else
   runs there: each fault then needs the guards of `phys_guarded`, and the change a security review of its own. Each run needs the owner's word.
4. **Open in #49:** disk faults (`dm-flakey`, `dm-dust`, `dm-delay`, hot-unplug); packet loss, the loss of a zone, an API server that is down; crash replay with
   `dm-log-writes`; upgrades under I/O; a scheduled run; and for each kind of fault a check that fails on a build with an injected bug. #56 uses the client and the
   checker for a node that loses its power.
