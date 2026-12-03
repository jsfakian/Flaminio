# Issue #15 — report

Implementation started 2026-12-02 from merged main
`2ffc555be9dae2f99ce758d32af22cf50b5c9546` after PR #107 / #83. The approved clear plan is
implemented in [ordered units](units.md). The older plan-only remote branch is preserved.
No lab or destructive host checks are authorized; their required results remain pending.
Local implementation, independent acceptance and incremental code/security reviews are complete.
Local and incremental conformance are PASS; required physical qualification remains pending.

## Implementation units

### U1 — generations and durable epoch barrier

Attachment generations now accompany engine operations, outputs and fast/local read checks;
stale generations cannot submit or detach a replacement. Prepared targets wait for the explicit
`MarkEpoch` → durable file/rename/directory synchronization → `Marked` barrier before Hello.
Private `MarkFs`/`RunMarks`, `--state-dir`, per-volume mark loading/refusal and local-fence checks
provide the persistent bound even without a local chunk. Filesystem work runs outside the
engine mutex. Device arrivals are summed and gather/arrivals deadlines are exposed for U2's
input thread.

The unused unverified-token API/feature and its redundant fuzz invocation are removed; the
existing signed-body mutations retain parser coverage. #83's opaque verified proof, nonce,
clock generation and quarantine/permit rules remain binding.

Focused changed-package tests, all 21 engine integration tests, ordinary and locked-fuzz Clippy,
formatting and whitespace pass. Existing test drivers explicitly acknowledge the durable mark
and run the same reconciliation turn as the real driver before exposing Attached; stale epochs
are now refused before metadata access. Repository lint and the real native handoff bridge pass
before the unit commit (two native tests / 73 actions). Logs: `/tmp/15-u1-{final-tests,clippy,fuzz-clippy,epochs-tests}.log`
and `/tmp/flaminio-15-u1-validation.log`.

These are implementation checks. The independent design-matrix tests, simulator durability
oracle/mutation, shared registry/router/device lifetime and full project checks remain later units.

### U2 — shared runtime and device ownership

The shared Core owns the engine and routes, with node-wide operation IDs and generation-aware
registry entries. I/O outputs are routed under Core's lock; queue wakes and lifecycle delivery
follow after unlock. The sole input worker handles bounded batches of 64, immediately continues
when a backlog remains, observes engine deadlines and continues drain turns during quarantine.
Device-specific stop/delete/wait work runs on device or deletion threads. The existing store
rings have no fixed-thread issuer constraint; per-queue experimental issuer rings remain private.

Device ownership includes monotone IDs, held block-device identity/diskseq, strict lifetime
commands, bounded trusted cleanup records and a records-directory flock. Kernel-dependent
deletion uses asynchronous deletion on 6.9+ and disowned synchronous deletion workers otherwise;
each worker initializes libublk's thread-local control ring. The pre-6.9 limit fallback remains
unselected pending the required gate. Panics abort through the first-main hook/release profile.

Pinned libublk 0.4.8 is vendored with the two approved logical fixes: failed adds disarm automatic
deletion (sync and async paths), and automatic-buffer registration still waits for queue setup.
Both Cargo graphs use the local patch. Provenance, patch and integrity manifest are recorded
under `dataplane/vendor`; `make hygiene` checks the copy. No production dependency version upgrade.

Affected tests pass (77, plus two separately run native tests), including guarded reservation,
captured stale/replacement detach, a no-device worker/join, cross-device same-index routing/wakes,
limits/codecs and child-process abort. Scoped/fuzz Clippy and formatting pass. Root's
`make lint hygiene clock-interop` passes on the final source, with all 73 authenticated replay
actions. Logs: `/tmp/15-u2-{tests,clippy,fuzz-clippy,fmt-check,clock-interop}.log` and
`/tmp/flaminio-15-u2-validation.log`.

These establish local implementation behavior, not physical held-fd/queue-failure/6.8 kernel
qualification. Independent full acceptance and all required hardware/performance gates remain pending.

### U3 — incremental replica deletion

Store deletion now preflights the entire batch before even settling unrelated pending writes,
then writes one deletion plan/commit. `begin_delete` makes MAX durable before listing chunks or
forgetting replica/core evidence. Engine turns delete at most 256 chunks within the actual
journal-record budget, with separate pending and active states. Failed work remains pending
for retry; socket timeout does not cancel it. Registry admission and attempt-specific atomic
reply guards exclude concurrent attachment without taking Registry while Core is held.
Successful delete replies use a fresh single-use clock success permit.

The pure `flaminio_repl::replica::permanently_fenced(epoch)` predicate is shared with the service's
early Hello guard. It rejects a recovered MAX fence before preflight or older-incarnation
cleanup; normal equal-fence behavior remains unchanged. U5 must model this sentinel and catch
an omitted permanent-admission guard.

Focused validation passes: 48 Store tests, 72 node unit tests, 42 IO binary tests (two native
tests intentionally ignored here), the held-staged-groups integration test, touched-crate
all-target Clippy and formatting/whitespace. Coverage includes 40 crash/cache combinations,
fence-before-forget/partial-delete recovery, a 257-chunk two-turn delete, inter-turn Hello/Attach
refusal and timeout admission ownership. Root `make lint sim clock-interop` passes before
commit, including 20,000 seeds, all release tests and the two native tests / 73 actions;
log: `/tmp/flaminio-15-u3-validation.log`.

Independent acceptance still owes the explicit nonpoisoning OutOfSpace/retry case and the rest
of the full matrix. At the default cap, 16,384 chunks require 64 deletion commits plus the
initial fence; the physical 50-second result remains pending.

Quick AddressSanitizer and ThreadSanitizer also pass on frozen Rust source `c02beed` while
Go-only U4 proceeds. Log: `/tmp/flaminio-15-rust-units-sanitize.log`. This covers local runtime,
store and frontend tests, without qualifying the pending physical/kernel cases.

### U4 — CSI identity and limits

CSI now reads the daemon's limit and strictly parses bounded ASCII control replies and lifetime
fields. Only actual historical usage responses select legacy discovery; #83's current challenge,
own-agent issuance, signed handoff and retained retry remain required. Retained proofs are keyed
by volume, with exact prefixed timeout/drop/starting retries and per-volume unstage clearing.

Stage/publish pin the authoritative expected device through tools and mount/bind verification:
ublk path/Lstat/sysfs validation, no-follow open, fstat/rdev/diskseq comparison and repeated full
device-info tuple. Existing foreign targets are refused without unmount. The Linux backend has
private device-fact/ioctl test seams; non-Linux device effects fail closed. No #79 ownership or
conditional-detach client is introduced.

CSI/command tests, CSI race tests, scoped vet, gofmt and `go mod tidy -diff` pass. The only module
change promotes already-locked `x/sys v0.49.0` to direct; `go.sum` is unchanged. Root
`make lint hygiene` passes; log `/tmp/flaminio-15-u4-validation.log`. No live devices or mounts
were tested. The raw-block restart matrix and its conditional fallback remain pending kernel gates.

### U5 — executable models and production parser coverage

Pure target-epoch admission is shared by the simulator, Engine, Registry and durable marks.
Per-node/per-volume simulator marks survive supported crashes; independent append-only
Persist/Start/Recover observations catch the `volatile_run_mark` control as RunMarkDurability.
The nonce still refuses old starts, so this is not reported as a stale-data/two-target witness.
The old-process nonce control uses an issued but never-started old proof above the durable mark.
The existing shared fixture remains 15 schedules with 72 actions after removing that initial Start.

The permanent-delete adapter uses real ReplicaCore and the shared MAX predicate before service
preflight, with independent ideal deletion/disk history across partial-delete recovery. A single
omitted-guard mutation is caught; normal equal-fence behavior remains valid.

Production uses inert bounded decoders extracted into IO's text library. Shared Go/Rust
ID/lifetime vectors, direct-socket rejection and each conditional-detach tuple field are covered.
Three new registered Rust fuzz targets cover control requests, device records and run marks;
each completed 5,000 ASan/libFuzzer runs on explicit nightly. Go native fuzz tests cover the
production reply/scalar parsers. No authority constructor, dependency/lockfile update or vendor
change was introduced.

Affected Rust tests and all 194 replication release tests/controls, CSI tests/race/vet,
touched-crate/locked-fuzz Clippy, all ten fuzz regression targets and formatting pass.
Root `make lint sim contracts` passes before commit: 20,000 seeds, 194 release tests, metadata
interoperability and native replay of all 72 actions. Logs: `/tmp/15-u5-*.log` and
`/tmp/flaminio-15-u5-validation.log`. Full independent acceptance and hardware gates remain pending.

### U6 — operator scripts and measurement harness

Dynamic device discovery replaces fixed device paths. Guest startup retains #83's clock
preflight and own-agent proof exchange, persists state and configures the volume limit.
Shutdown checks recorded mounts and stops the unit before recorded-device cleanup.
`multi-vol`, `node-fault-both` and `bench-ab` now have Make entrypoints. Multi-volume jobs use
distinct finite verified data and require 600 complete concurrent seconds. The A/B harness
pins archives and binaries, alternates sides and normalizes against the shared raw baseline;
unsupported archive layouts or clock admission refuse before startup or formatting.

Focused shellcheck, shell syntax and whitespace checks pass. Hermetic multi-volume/fault,
archive-adapter and report fixtures pass, including negative duration/gap/nonfinite-data cases.
Existing node, clock-handoff, lab-deletion, reference and failover-policy fixtures pass.
No lab, real block device or benchmark was run. Physical/kernel, raw-block restart, large-delete
timing and S12 measurements remain pending. Root lint log: `/tmp/flaminio-15-u6-validation.log`.

## Tests

### Independent acceptance

The independent test engineer exercised S1–S13 through production-shared private seams and
reported two initial failures: **A15-S5-OOS** (missing local pool diagnostic) and
**A15-S6-STORE-ERROR** (terminal poisoned store left both writes pending). The preserved
pre-fix patch is `/tmp/flaminio-15-acceptance-before-fix.patch`, SHA-256
`c0f3fffcb8b70e91fc42a6a82292c65cc41cc29745bfd377882f008c9eb6151b`.
The fresh fix implementer reproduced both failures and fixed them without weakening the
original acceptance tests.

Added coverage includes concurrent admission, monotone paced IDs and ceilings, stale generations,
cross-volume routes, a real split read paused under the router lock, MarkFs durability and
failure teardown, tuple pins, trusted records/cleanup and both detach/stop interleavings.
The deadline test observes the real worker wake and actual commit launch; MemDevice completion
latency is not an io_uring completion-wake measurement. The 10,000-input/two-contender test
checks the approved 100 ms bounds locally.

Actual 1,025-chunk deletion runs five turns with another target's I/O and metadata heartbeats
between turns. One target stays idle beyond its original five-second lease, and verified fast
reads require peer-heartbeat renewal; the final two turns write both targets. A separate
16,384-chunk Store test recovers empty after exactly 64 bounded commits. The delete-error retry
uses an explicitly injected nonpoisoning OutOfSpace at the real delete boundary, since deleting
does not allocate new pages. It retains pending fencing and retries on the same live Store.

Temporary omissions/reorderings of file/directory sync, routing before unlock, delete-pending
retention, timer wake, node heartbeat and target tick are caught. The initial continuous-write
deletion fixture did not catch omitted target tick because writes renewed the lease; retaining
an idle target strengthened that oracle. All mutations were restored. Ordinary disconnected
last-ISR waiting remains a separate passing control.

Affected Rust packages/Clippy, CSI tests, the 2,000-case crash campaign and the large-delete test
pass apart from the two preserved failures before fixes. Hardware-only cases remain in Lab.
Detailed evidence: `/tmp/flaminio-15-acceptance-handback.txt` and `/tmp/15-acceptance-*.log`.

### Acceptance fixes

**A15-S5-OOS resolved:** the replica service logs actual typed `OutOfSpace` with the exhausted
pool. Its recoverable session behavior and healthy reads are retained.
**A15-S6-STORE-ERROR resolved:** a read-only Store poison observation triggers the existing
generation-safe target cleanup. A distinct local `TargetFailed` lifecycle event requests device
shutdown outside Core. Pending writes fail once; prepared attachments and late marks cannot
revive the failed target. This changes neither generic `Close` nor ISR outage waiting.

Additional regressions cover prepared/unpublished targets, stale lifecycle generations, already
completed durable success and held/pipelined commit ownership through actual completion.
Delete fences, #83 clock rules and submitted buffers retain their existing lifetimes.
Both original regression failures reproduce before the fixes and pass afterward, alongside the
ordinary disconnected-last-ISR control. Final affected packages pass **230 tests**, with two
existing native tests ignored and no failure exclusions. All-target Clippy and formatting pass.
Logs: `/tmp/15-fix-before-{oos,store-error}.log`, `/tmp/15-fix-packages.log`,
`/tmp/15-fix-clippy.log`; details `/tmp/15-fix-handback.txt`.

### Main integration

Merged `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` (PR #108, the fuzz toml lockfile update)
without rewriting issue history. The integration commit is
`7bdb3cf34cd4529c2186754c585c36c7fb2f934d`. No runtime base contract changed; the new review
base is `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57`. W's reviewed head remains an ancestor.

### Integrated validation

`make lint test race hygiene contracts sim` passes, including 20,000 simulator seeds, all 194
release model tests and both native handoff fixtures replaying all 72 actions. `make miri`
passes both aligned-buffer strict-provenance tests; this does not cover syscall-driven code.
Logs: `/tmp/flaminio-15-full-checks.log`, `/tmp/flaminio-15-final-miri.log`.

The first ASan run exposed a scheduling assumption in the new deadline test: a correctly
expired two-millisecond gather timer can launch immediately without recording a future wait.
A fresh test engineer changed only the private test hook/oracle. A parked real wait independently
observes the real queue signal, then the actual commit launch is checked against its deadline
and the approved 100 ms bound. Future waits may be earlier maintenance turns; an expired
deadline need not appear as a future wait. Cleanup releases and joins the worker on failure.
The omitted-real-signal control still fails within 100 ms, and reinstating the old assertion
fails on deliberately overdue but correctly handled timers. Normal, ASan/LSan and TSan focused
runs pass without disabling sanitizer options. No production behavior changed.
Evidence: `/tmp/15-deadline-handback.txt` and `/tmp/15-deadline-*.log`.
The full rerun replaced the original sanitizer log; its failure excerpt is retained at
`/tmp/flaminio-15-initial-sanitize-failure.txt`, and the complete deterministic old-oracle
failure remains at `/tmp/15-deadline-control-old-exact-oracle.log`.
After the private hook correction, `make lint test` passes again
(`/tmp/flaminio-15-final-lint-test.log`). The full `make sanitize QUICK=1` rerun passes both
ASan/LSan and TSan at source commit `842420b506c9abec0a8854d814218a4bb18c19c8`
(`/tmp/flaminio-15-final-sanitize.log`).

## Lab

The user authorized lab runs on 2026-12-03. The [actual environment preflight](lab-preflight-2026-12-03.md)
is **blocked at admission**: the reviewed release binary refuses on both physical servers and
both data VMs because the default clock-contract file is absent. The VMs also report KVM
provenance, which the accepted profile excludes. Qualified host/contract and dedicated scratch
device details have been requested. Existing services/data were left intact; no storage
campaign has started. No qualification result is claimed from those prerequisite refusals.
The independent CSI comparison subset subsequently passed 20 actual Linux loop-device cases
and three omission controls on rhythm. Its fake sysfs/path mapping and zero-tool scope do not
qualify actual ublk lifetime, mounts, raw restart or the blocked storage campaigns; full details
and confirmed scratch cleanup are in the same preflight record.

No replicated-storage, ublk lifecycle or performance campaign has run for this implementation.
The comparison subset and local fake-backend, temporary-file, injected-fact and model tests
do not qualify the following complete gates:

| Gate | State |
|---|---|
| Two distinct verified volumes with at least ten minutes of measured concurrent completions; detach/depose one and retain the other | pending |
| Node-fault campaign with roles swapped; unaffected volume verified before target failover | pending |
| Held block-fd identity/ID behavior, failed-add ownership and the required Linux 6.8 gate | kernel-control subset passed; full admitted-node qualification pending |
| Forced queue pre-loop, set-params and start failures, both copy modes, exit-before-delete and synchronous-delete fallback | pending |
| Recorded-device restart/foreign-device matrix and kernel delete behavior on 6.8 and the newer lab kernel | production cleanup and del subsets passed; full node restart qualification pending |
| Root/loop-device CSI checks and raw-block data-plane/plugin restart matrix | comparison and real HostMounter mount-evidence checks passed; raw-block/node/plugin restart blocked |
| 16,384-chunk delete timing and concurrent I/O/heartbeat progress | pending |
| Physical-host pinned A/B reads and writes, raw normalization, repetitions/spread and S12 bounds | pending |

The conditional pre-6.9 volume-limit fallback has not been selected: it requires the specified
6.8 gate result. #74 privilege separation and #75 QoS are not landed; their second-to-land
obligations remain in the approved design. The PR must stay draft while these gates are pending.

## ADRs

Existing accepted decisions remain in force: 0003 (kernel baseline), 0005 (replica-confirmed
leases, constrained by the current implemented protocol), 0017 (uncertainty covers), 0018
(representable geometry) and 0020 (qualified clocks/quarantine). No ADR is proposed, accepted
or amended by this implementation. ADR 0007 remains proposed; its status is not changed here.

## Review rounds

### Workflow increment — a26e892a8b7badf67bc200074c0905db1b221341

At the user's request, shared skills now retain per-focus/part review checkpoints across
fixes, resumed work, CI/lab corrections and conformance reruns. One fresh combined code/security
reviewer inspected only `e8a04c5de45910f07897a54755ad0b038916944c..a26e892a8b7badf67bc200074c0905db1b221341`
for the non-runtime workflow increment. Built-in review was unavailable; manual fallback was used.
No Low-or-worse findings or Nits. All four canonical skills pass the skill validator.

Scope W is the exact 15-file manifest of `a26e892`: five `.claude/agents` reviewer/implementer
instructions; the four pipeline `.claude/skills/*/SKILL.md` files and shared review-loop reference;
their four thin `.cursor/skills` metadata mirrors; and `docs/issues/README.md`.
Those paths are unchanged from issue base `2ffc555` through `e8a04c5`, so the scoped review
covers their complete issue delta.
Forward checks covered completed versus incomplete reviews, asymmetric code/security boundaries,
new paths, CI corrections, conformance rows and changed-base integration after rebase. The actual
U3→U4 Rust delta is empty and correctly carries coverage forward without another Rust reviewer.

### Workflow follow-up — 7878b537b4c4a0744db9dd0d7b19a78a646f5a15

A fresh combined reviewer inspected only
`a26e892a8b7badf67bc200074c0905db1b221341..7878b537b4c4a0744db9dd0d7b19a78a646f5a15`
in the shared review-loop reference, ship-spec and `docs/issues/README.md`. Prior findings were
empty; no new Low-or-worse findings or Nits. Evidence transcription can append completed
results/checkpoints without recursively reopening them, while new operator commands, contracts
and accepted risks still require delta review. Forward cases confirmed those boundaries.
The changed skills validate; unchanged W paths carry their prior coverage forward.

| Loop | Part/focus | Paths | Base | Reviewed head | Completion | Open IDs |
|---|---|---|---|---|---|---|
| code | W/code | exact W manifest above | `a26e892a8b7badf67bc200074c0905db1b221341` | `7878b537b4c4a0744db9dd0d7b19a78a646f5a15` | complete, clear | none |
| code | W/security | exact W manifest above | `a26e892a8b7badf67bc200074c0905db1b221341` | `7878b537b4c4a0744db9dd0d7b19a78a646f5a15` | complete, clear | none |

Application review follows independent acceptance. W's completed coverage is carried forward;
any later workflow change is reviewed only from its checkpoint.

### Application round 1 — 842420b506c9abec0a8854d814218a4bb18c19c8

The first unreviewed application increments use exact base
`f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` and exact head
`842420b506c9abec0a8854d814218a4bb18c19c8`, partitioned by the exact path arrays in
[review-scope.json](review-scope.json). A, B1, B2 and C each receive independent code and
security reviewers; D and E each receive a combined reviewer. Built-in review tools are
unavailable, so canonical-role manual review is used. Completed results/checkpoints are
recorded as each focus returns; pending reviews claim no completed coverage.

W is unchanged since its completed checkpoint and carries forward without another audit.
Generated metadata fixtures are validated through contracts; pinned stock libublk is verified
against provenance, while its two logical patches and integration contracts are reviewed.

Completed checkpoints use the exact manifest arrays **at each reviewed head**, with generated
exclusions above. At round 1's head D has 11 paths and E has 32. The fix round assigns the new
Linux opener test to D and the new refusal fixture to E; those new files have no round-1 coverage.

| Part/focus | Base | Reviewed head | Completion | Open IDs |
|---|---|---|---|---|
| A/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| A/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| B1/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | B1-C1 |
| B1/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | B1-S1 |
| B2/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| B2/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| C/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| C/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, clear | none |
| D/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | D-C1 |
| D/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | D-C1 |
| E/code | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | E15-R1-1 |
| E/security | `f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57` | `842420b506c9abec0a8854d814218a4bb18c19c8` | complete, finding open | E15-R1-1 |

**B1-C1 — Low:** `HeldDevice::open` has no direct regression for its nofollow/type guards;
existing held identities are synthetic fixtures. Add safe temporary-file/symlink tests of the
real opener and precise rejection boundary so omitting those guards fails the tests. Real
block identity/mismatch remains a pending kernel gate. No functional defect or additional
finding/Nit was reported in these three completed focuses. Evidence:
`/tmp/15-review-r1-{A-code,A-security,B1-code}.txt`.

**B1-S1 — Medium (confidence 0.97):** startup only syncs a state/epochs directory's parent when
it creates that directory. A failed/interrupted parent sync leaves it present, so the next
startup can persist and acknowledge marks without completing the parent barrier. Both
boundaries reproduce with injected MarkFs over the unchanged production initializer. Complete
both parent barriers on startup, including existing directories, and add same-filesystem retry
regressions. Lost mark durability is the finding; no stale-target exploit bypassing #83 nonce
is claimed. Evidence: `/tmp/15-review-r1-B1-security.txt`,
`/tmp/15-b1-startup-sync-repro.{rs,log}`.

B2 code and security report no findings or Nits. Both independently verified the cached
published libublk 0.4.8 archive SHA/VCS commit, complete upstream inventory/file hashes and
exact patch reconstruction of every vendored byte. Reports:
`/tmp/15-review-r1-B2-{code,security}.txt`.

C code and security report no findings or Nits. Reports:
`/tmp/15-review-r1-C-{code,security}.txt`.

**D-C1 — Low:** Go's real Linux `hostDeviceFS.open` nofollow flag has no direct regression;
existing pin tests inject the opener, and the nominal temporary symlink test fails path grammar
before opening. An isolated overlay removing only `O_NOFOLLOW` leaves those tests passing.
Add a direct safe temporary-symlink opener test requiring ELOOP and no handle; no root/block
device is needed. This is coverage of a present guard, not a confirmed current path exploit.
Report: `/tmp/15-review-r1-D-combined.txt`.

**E15-R1-1 — High (confidence 0.99):** A/B measurement helpers called in command substitutions
rely on errexit, which Bash clears there. A failed reset-time clock/preflight or checksum
verification can be followed by raw/whole-disk work or accepted metrics. The safe callback
reproducer demonstrates both failures returning success. Explicitly propagate all required
and transitively invoked operation failures, retaining SSH 255, and add negative fixtures
asserting no later destructive step or accepted result. Report/reproducer:
`/tmp/15-review-r1-E-combined.txt`, `/tmp/15-E-errexit-repro.sh`.

Initial round complete: one High, one Medium and two Low findings; no Nits. A fresh implementer
is assigned only these four fixes. Follow-up reviewers use `842420b506c9abec0a8854d814218a4bb18c19c8`
to the fix commit for changed B1/D/E paths; unchanged A/B2/C/W coverage carries forward.

Round-1 fix preparation:

- B1-S1: both parent barriers now run on every validated initialization. Four real-directory
  RecordingFs regressions fail on the old initializer for both boundary retries and crash
  leftovers, then pass with ordered barriers before persistence.
- B1-C1: direct daemon symlink/regular-file refusal tests and a private extraction of the same
  open/type code let a read-only `/dev/null` case prove the type boundary. Canonical filename
  admission is unchanged. Omitting either nofollow or the type guard fails the new tests.
- D-C1: direct Linux opener, regular-file/fstat positive control and real lstat classification
  pass; the nofollow-omission overlay fails the new symlink test. CSI race/vet and Darwin
  compile also pass.
- E15-R1-1: required A/B and transitive shared helper operations propagate failures explicitly,
  without relying on shell options. SSH 255 and documented integrity status 2 are retained.
  All 68 nested refusal cases and two full campaign failures pass. Old wrappers, and fixed
  wrappers with old nested reset/stop helpers, fail the new controls. No subsequent destructive
  step, accepted row or summary follows the injected refusal.

Fresh implementer evidence: `/tmp/15-r1-fix-handback.txt` and `/tmp/15-r1-*.log`.
Root's changed-IO ASan/LSan + TSan check passes
(`/tmp/flaminio-15-r1-io-sanitize.log`). Unchanged crates retain their complete sanitizer
coverage at `842420b506c9abec0a8854d814218a4bb18c19c8`; no unsafe/lifetime code changed in this fix.
Root `make lint test contracts` also passes, including both native fixtures and all 72 replay
actions (`/tmp/flaminio-15-r1-checks.log`).

### Application round 2 — 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8

One fix commit addresses all four round-1 findings. Fresh reviewers inspect only
`842420b506c9abec0a8854d814218a4bb18c19c8..7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8`
in changed B1/D/E paths. Later-round Sonnet is unavailable, so default-model medium-effort
manual review is used; the safety security focus retains the default model.

| Part/focus | Base | Reviewed head | Completion | Open IDs |
|---|---|---|---|---|
| B1/code | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |
| B1/security | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |
| D/code | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |
| D/security | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |
| E/code | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |
| E/security | `842420b506c9abec0a8854d814218a4bb18c19c8` | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` | complete, clear | none |

B1-C1, B1-S1 and D-C1 are closed with no new findings or Nits. B1's delta consists only of
`devices.rs`/`epochs.rs`; D adds only `device_linux_test.go`, including the guard-omission
control. Reports: `/tmp/15-review-r2-B1-{code,security}.txt`,
`/tmp/15-review-r2-D-combined.txt`.

E15-R1-1 is also closed with no new findings or Nits. E's combined reviewer re-ran the
successful harness, all 68 refusals, both campaign failures and all four old-source controls,
plus the real remote-cleanup fragment under seven inert kill/query/wait callbacks. The new
failure fixture has complete delta coverage. Report: `/tmp/15-review-r2-E-combined.txt`.

Application code/security state after round 2: **clear**. All four initial findings are
closed; no Low-or-worse finding remains. Evidence-only result transcription does not reopen
its own review. No lab, real SSH/fio/device or destructive action was used by reviewers.

Exact diff checks confirm A/B2/C/W have no changes. Their completed checkpoints remain
`842420b506c9abec0a8854d814218a4bb18c19c8` (A/B2/C) and
`7878b537b4c4a0744db9dd0d7b19a78a646f5a15` (W), carried through the new head without another
review. No aggregate rescan follows the completed parts.

### Plan review round 1 — 976e7d5

Scope: correctness against code and security of the plan, approved 2026-11-13; fixes are
changes made after approval. No runtime implementation.
Reviewers: plan-reviewer (design-code), plan-reviewer (design-security).

- **R1-C1 — High:** a failed `ADD_DEV` at a chosen id deletes whatever device holds that id
  (libublk's drop), and before 6.9 blocks on it; the id plan relied on skipping `EEXIST`.
  Evidence: libublk 0.4.8 `ctrl.rs:1258`, `:1164–1167`, `:1085–1096`, `:1626–1635`;
  design.md:79–80, :342–351.
- **R1-C2 — High:** outputs routed after the engine's lock is let go can deliver a read's `Done`
  before its `Piece`. Evidence: design.md:28–35, :176–180; `ublk.rs:557–606`, `:1341–1353`;
  engine.rs:1612–1630.
- **R1-C3 — Medium:** the plugin side of S9 had no boundary with #79, depended on #79 in a cycle,
  left Q5/U5 against the contract, and gave no fallback for an older daemon. Evidence:
  spec.md:116–129; design.md:281–304; decisions.md:120–124; #79 design.md:30, :142–144.
- **R1-C4 — Medium:** a reserved attach skipped for its deadline never ends its entry. Evidence:
  `ublk.rs:775–781`; `control.rs:137–144`; design.md:58–66.
- **R1-C5 — Medium:** the zero-copy fallback aborted the node on one volume's failed attach,
  against S5. Evidence: design.md:111–114; spec.md:72–73.
- **R1-C6 — Medium:** S5's space case, S2's stopping log and S7's 50 s bound had no named test.
- **R1-C7 — Low:** the stop flag alone does not end `event_loop` on a device that never started.
  Evidence: `ublk.rs:1670`; design.md:115–122.
- **R1-C8 — Low:** `next_wakeup` left out #75's QoS release timer. Evidence: design.md:168–175;
  #75 design.md:123–128.
- **R1-C9 — Low:** the limit error did not start with its volume. Evidence: design.md:55–56;
  spec.md:33.
- **R1-C10 — Low:** one node-wide `Mutex<Routes>` on every submit and completion. Evidence:
  design.md:29–31; `ublk.rs:517`.
- **R1-C11 — Low:** `flaminio-io del` always used `DEL_DEV_ASYNC`, which 6.6–6.8 lack. Evidence:
  design.md:352; ADR 0003.
- **Nits (code):** spec S4 named S11 for S12; decisions still said "to be approved" for the
  limit; the design did not say where the commit settings go.
- **R1-S1 — High:** #15 put in the I/O process what #74's approved `--privsep` forbids: ids,
  `ADD_DEV`/`DEL_DEV`, the held `/dev/ublkbN` open, `/run/flaminio` records, the cleanup.
  Evidence: design.md:72–141, :309–352; #74 spec S2, S3, decisions R1-C7, R1-C8, R2-S7, R5-C1.
- **R1-S2 — Medium:** S11's bar after a crash was not durable for a target holding no chunk of
  the volume. Evidence: `store.rs:1307–1333`; `replica.rs:162–164`; engine.rs:1645–1653;
  replication-protocol.md:58–62.
- **R1-S3 — Medium:** the contract did not require DEVICE to be a ublk disk the kernel names,
  against #74 S6. Evidence: device-lifetime-contract.md:17–30; design.md:88–89.
- **R1-S4 — Low:** `ran_epochs`' key was unspecified. Evidence: design.md:363–373.
- **R1-S5 — Low:** `list` could exceed #74's 4096-byte answer cap. Evidence: design.md:42–43,
  :256.
- **R1-S6 — Low:** no trust model for the records root acts on. Evidence: design.md:309–320,
  :354–356.
- **R1-S7 — Low:** S10's matching branch had no test. Evidence: design.md:489.
- **R1-S8 — Low:** new lab values reached remote shell strings unvalidated. Evidence:
  `scripts/lib.sh:157`, `:175`; design.md:357, :408–409, :509–511.
- **R1-S9 — Low:** S11 and intent 7 described code before #30. Evidence: main's
  engine.rs:1610–1621; `flaminio-node/Cargo.toml:16`.
- **R1-S10 — Low:** the accepted raw block gap understated its impact (blkext minors shared with
  NVMe). Evidence: spec.md:124; decisions.md:152.
- **R1-S11 — Nit:** the limit error did not name its volume (same root as R1-C9).

Changes/resolution:
- R1-S1: under `--privsep` the node takes one volume (limit 1, larger refused at parse); ids, the
  held fd, records and cleanup are direct mode's; add/start/stop/delete go through #74's helper;
  `device-info` reads sysfs; the lab's multi-volume and `ATTACH` checks run with `PRIVSEP=0`;
  whichever of #15 and #74 lands second adds the parse refusal and the run mark's directory.
  Recorded as a narrowing (decisions.md).
- R1-S5: `--max-volumes` 1 to 16; recorded as a narrowing.
- R1-C1: the vendored libublk with #74's failed-add hunk (whichever lands first vendors it); any
  errno moves to the next id; lab test with a foreign device at the next id.
- R1-C2: I/O outputs routed under the engine's lock; new S2 rule (a read's data before its end)
  and a test that fails if routing moves after the unlock.
- R1-C3: S9 states what #15 ships (device check through the contract, checks of new and existing
  mounts, legacy one-volume path until #79) and what #79 ships; "#79 enabled" is the build with
  #79; Q5/U5 superseded by the contract; contract's tool rule restated.
- R1-C4: the reservation is a guard; a skipped request is answered and its entry ends; test.
- R1-C5: a second vendored-libublk hunk waits for queue registration under
  `UBLK_F_AUTO_BUF_REG`; no watchdog, no abort; spec S5 names the case.
- R1-C6: tests for S5 space and its log, S2 stopping log, S7 4 TiB bound.
- R1-C7: `kill_dev` ends pending FETCHes, and `event_loop` breaks on the stop flag.
- R1-C8: `next_wakeup` covers #75's QoS release.
- R1-C9, R1-S11: `error: VOLUME: limit:`, matched with the requested volume.
- R1-C10: routes under the engine's existing lock; no lock added.
- R1-C11: `del` takes the release rule; tested on 6.8 and 7.0.
- R1-S2: durable per-volume run mark written before any `Hello`, replacing `ran_epochs`;
  simulator check and injected bug `volatile_run_mark`; engine test with no local chunk.
- R1-S3: contract and daemon require `/dev/ublkb<N>` with sysfs `dev` matching; loop-device test.
- R1-S4: resolved by the run mark's per-volume key; test.
- R1-S6: records' directory, opens, names and size fixed; `node.sh down` via `flaminio-io
  cleanup`; host tests.
- R1-S7: lab tests of the matching branch.
- R1-S8: revisions by hash, values validated and quoted, `FLAMINIO_IO` under the bench root;
  script tests.
- R1-S9: S11 and intent 7 restated against main; `decode_unverified` and its feature go.
- R1-S10: impact restated in Accepted risks; the owner's re-acceptance is pending; lab check
  added.
- Nits: fixed as listed.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 2 — fe35c40

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 1's changes; fixes are changes made after approval. No runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 1's findings were all found fixed; the items below are new.

- **R2-B1 — Medium:** a leftover run-mark `.tmp` (a crash before the rename, or a failed write)
  makes every later attach of that volume on the node fail with `EEXIST`. Evidence:
  design.md:463–478; spec.md:163–171.
- **R2-B2 — Low:** no test can fail if the mark's fsyncs are dropped; no test of a failed write or
  a malformed mark; the new `epochs/` directory is not made durable in its parent; the refusal
  test names the engine, which never reads marks. Evidence: design.md:459–479, :699–702.
- **R2-B3 — Low:** #15's `checkUblkDevice(path)` is not #74's function, and the plans give
  different codes for the same refusal. Evidence: design.md:343–345, :360–361; #74
  design.md:188–192.
- **R2-B4 — Low:** the daemon's own device check has no test. Evidence: design.md:122–125.
- **R2-B5 — Low:** the routing-order test deadlocks against the fix as worded. Evidence:
  design.md:596–600; `ublk.rs:1275–1277`.
- **R2-B6 — Low:** `flaminio-io cleanup` can delete a device mid-attach beside a live node; its
  wait before 6.9 is unstated and `node.sh down` lost its mount guard; no script test; the
  any-errno id walk has no pace and burns ids on unrelated failures. Evidence: design.md:103–107,
  :399–402; `node.sh:22–25`; `ublk.rs:896–899`.
- **R2-B7 — Low:** #79 pins the contract at `8af7aeb`, which round 1 changed, and the contract has
  no revision marker. Evidence: device-lifetime-contract.md:5–8; #79 design.md:30–35.
- **R2-B8 — Low:** under `--privsep` the device thread (`run_target`'s callback) and S5 are not
  reconciled with #74: no `run_target` there, a fatal `start` limit, and no test of the sysfs
  `device-info`. Evidence: design.md:500–529; spec.md:84–86; #74 design.md:165–179.
- **R2-N1 — Nit:** #75's QoS timer described as today's code.
- **R2-N2 — Nit:** S9's raw block rule reads as unconditional under `--privsep`.
- **R2-N3 — Nit:** record names accept leading zeros, unlike #74's grammar for the same ids.

Changes/resolution:
- R2-B1: the leftover `.tmp` is unlinked before each exclusive create and on any failed write,
  and stray ones at start; tests with a leftover `.tmp` and a read-only state directory.
- R2-B2: a `MarkFs` trait and a test of the write, file `fsync`, rename and directory `fsync`, in
  order, before `Input::Marked`; created directories `fsync`ed in their parent; `flaminio-io`
  tests for a failed write and a malformed mark; the across-restart refusal test moved to
  `flaminio-io`.
- R2-B3: #74's `checkUblkDevice(path)` kept as #74 defines it; #15's comparison of the reply's
  MAJ:MIN with sysfs and with `fstat`, and its diskseq, stated apart; one code, #74's
  `codes.Internal`, for a device that fails the check (kept, as it fits a node fault; #74 needs
  no change); a mount in place on another device stays `FailedPrecondition`; tests assert both.
- R2-B4: the open step takes the path and sysfs root; a test with a symlink, a character device
  and a mismatched rdev fails each attach and keeps no fd.
- R2-B5: the hook releases after a fixed 200 ms and never waits for the queue thread.
- R2-B6: an exclusive `flock` on the records directory for the node's life, which `cleanup` must
  take (it refuses while held); `cleanup` waits up to 5 s for its `DEL_DEV` threads before 6.9;
  `node.sh down` keeps its mount guard for `$dev` and every recorded device; script test of
  `down`; the id walk moves on only when `ublkc<N>` exists, one add per 250 ms until
  `add_device`'s deadline.
- R2-B7: a revision marker in the contract (revision 3, this round); decisions record that #79
  must re-pin and add #15's comparison to its client.
- R2-B8: the device thread's `--privsep` variant (#74's attach steps) stated, for the second of
  #15 and #74 to land, with tests including the sysfs `device-info`; #74's fatal `start` limit
  listed as an S5 exception under `--privsep`.
- R2-N1, R2-N2, R2-N3: fixed as reported.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 3 — 28711dd

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 2's changes; fixes are changes made after approval. No runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 2's findings were all found fixed; the items below are new.

- **R3-B1 — Medium:** the id walk stalls on an id held by a deleted but still-open device:
  `ublkc<N>` is gone, so the walk retries that id until the 10 s deadline, and every attach on
  the node fails until the device is closed (likely on 6.9+, where `DEL_DEV_ASYNC` drops the
  record at once). Evidence: design.md:97–112, :184, :445–448; #74 design.md:84–85, :133–134.
- **R3-C1 — Low:** the new `node.sh down` test keeps `del --id` before the stop for a build
  without records, against #74's test in the same file ("`down` stops the unit before `del`"),
  and the branch has no detection and no need. Evidence: design.md:817–820; #74 design.md:209–211,
  :290.
- **R3-C2 — Low:** the plugin's comparison has no test seam, so its three mismatch cases cannot
  each be reached, and the sysfs case passes with the comparison deleted. Evidence:
  design.md:731–736.
- **R3-C3 — Low:** the `--privsep` device thread leaves out direct mode's udev wait before it
  answers, and does not state its steps after the queue join; `delete` through the helper can
  block with no bound before the entry is stopped. Evidence: design.md:126, :177–190, :564–570;
  #74 outcome 3.
- **R3-N1 — Nit:** the records `flock` is not limited to direct mode.
- **R3-N2 — Nit:** "Any failure of steps 2–4 is `codes.Internal`" includes a changed second
  `device-info`, which is a state change. Evidence: design.md:362, :377–378.
- **R3-N3 — Nit:** `MarkFs` lists four steps, but the tests also drive the directory creation,
  the `.tmp` unlink and the exclusive create through it. Evidence: design.md:509–511, :785–789.

Changes/resolution:
- R3-B1: an id is held when `GET_DEV_INFO` at it answers (a live device or a deleted one still
  open); a held id is skipped at once; an id not held is tried at most 4 times, then skipped; the
  next attach starts above the last id tried. Tests: the walk on a fake kernel; on the lab's 7.0,
  a deleted but open device at the next id, and the attach takes N + 1 within its deadline.
- R3-C1: following #74, `node.sh down` stops before it deletes; the branch for a build without
  records is dropped (main's own `node.sh` keeps its `del --id`), and the test checks the mount
  guard, the stop, then `flaminio-io cleanup`.
- R3-C2: the comparison takes the device path and the sysfs root; the test (a block node named
  `ublkb<N>` with a loop device's rdev, a fake sysfs `dev`) reaches each case, each
  `codes.Internal` with no probe, and fails if the sysfs comparison is removed.
- R3-C3: the variant waits for `/dev/ublkb<DEV>` by `stat` before answering; after the join it
  purges the router, removes the arrivals counter, and ends or stops the entry under its lock,
  then calls `delete`, whose wait is bounded only by the device's last close, as #74 accepts.
  Tests for a late device node and a blocking `delete`.
- R3-N1: the `flock` is direct mode's only.
- R3-N2: `codes.Internal` covers only the device checks (steps 2 and 3, and after mounting); a
  changed second reply is answered as that state is when first seen. Design, spec and contract
  changed; the contract is now revision 4.
- R3-N3: `MarkFs` lists every operation the tests drive.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 4 — baee5c8

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 3's changes; fixes are changes made after approval. No runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 3's findings were all found fixed; the items below are new.

- **R4-B1 — Low:** `node.sh down`'s new text and test name no mode, and collide with #74's
  assertion in the shared test file: under `PRIVSEP=1` the cleanup finds nothing, and #74's `del`
  of `/dev/ublkc<ID>` must stay. Evidence: design.md S10 Scripts, Tests; #74 design.md:139–142,
  :290.
- **R4-B2 — Low:** an unheld id skipped after 4 tries lets a failure unrelated to the id burn
  about 40 ids per failed attach, with no rule for the kernel's id range (2^20), so a node that
  keeps failing can exhaust it. Evidence: design.md:103–113, :224.
- **R4-B3 — Low:** the `--privsep` failure path still ends the entry, and answers the attach,
  only after an unbounded `delete`. Evidence: design.md:587–589, :209–210.
- **R4-B4 — Low:** the claim that `GET_DEV_INFO` answers for a deleted, open device is tested
  only on 7.0 with `DEL_DEV_ASYNC`; 6.6–6.8 delete synchronously. Evidence: design.md:696–698;
  ADR 0003.
- **R4-N1 — Nit:** "answered as that state is when first seen" cannot hold for "none" or
  "another lifetime". Evidence: spec.md:142–145; design.md step 4; the contract.

Changes/resolution:
- R4-B1: `down` stated per mode: mount guard and stop in both, then `flaminio-io cleanup` in
  direct mode and #74's `del` under `PRIVSEP=1`; the test asserts each order; the second plan to
  land turns #74's direct-mode assertion into `cleanup` and keeps its `PRIVSEP=1` case.
- R4-B2: the cap of 4 tries is cut: an unheld id is tried until the deadline and skipped only as
  the attach fails (one id per failed attach); one attach skips at most 40 ids, all held but the
  last; no id above 1048575 is tried, and once none is left every attach is refused until a
  restart (no wrap, which would reuse ids in a run). Spec S2; fake-kernel test.
- R4-B3: the failure path stops, joins, drops the `UblkDev`, then answers the attach, sends
  `Detach`, purges the router, removes the counter and ends the entry, and only then sends
  `delete`; tested with a blocking `delete`.
- R4-B4: a 6.8 test (synchronous `DEL_DEV` on the test's thread, the device held open; the attach
  takes N + 1). Checked against the 6.1 source available (`eve-kernel` 6.1.112): `GET_DEV_INFO`
  answers by `idr_find` until the release, but a synchronous `DEL_DEV` holds `ublk_ctl_mutex`
  across its wait and `ADD_DEV` takes that mutex; for 6.6–6.8 this is unchecked, stated under
  Risks, and the 6.8 test settles it.
- R4-N1: reworded to "the state's code: stopping `FailedPrecondition`; none, starting or another
  lifetime `Unavailable`" in spec, design and contract (now revision 5).

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 5 — dea201b

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 4's changes; fixes are changes made after approval. No runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 4's findings were all found fixed; the items below are new.

- **R5-1 — Low:** "at most 40 ids skipped per attach" contradicted "a held id moves to the next
  at once": only unheld retries were paced. Evidence: design.md:104–112, :690–692.
- **R5-2 — Low:** the ceiling test missed its edges (a held skip at 1048575, `first_id` above
  1048575 at start, a successful add at 1048575), and the spec named no code for the refusal.
  Evidence: design.md:696–698; spec S2.
- **R5-3 — Low:** the 6.8 test was the only check for a possible rule violation (a synchronous
  `DEL_DEV` holding `ublk_ctl_mutex`, blocking every `ADD_DEV`, as in the 6.1 source), with no
  outcome stated if it failed. Evidence: design.md Risks, :722–724; 6.1 `ublk_drv.c:1758–1781`,
  `:1673`.
- **R5-N1 — Nit:** contract revision 5 was named by commit message, not hash. Evidence:
  device-lifetime-contract.md:10–16.

Changes/resolution:
- R5-1: every `ADD_DEV` is paced, one per 250 ms, held id or not (simpler than two bounds: one
  rule, one bound to test); one attach tries at most 40 adds and skips at most 40 ids.
- R5-2: the refusal is `error: VOLUME: limit: no ublk id left in this run; restart the node`,
  mapped to `ResourceExhausted` by the plugin's existing `limit:` rule (spec S2); tests for the
  three edges beside the failing add, each refused with the ceiling's text.
- R5-3 (the coordinator's decision, under the user's "otherwise figure it out"): the 6.8 test is
  a gate before #15 ships, recorded in the report. Pass: nothing changes, and the risk stays
  named for the unchecked 6.6 and 6.7. Fail: before 6.9, the default limit is 1 and a larger one
  is refused at start (spec S1, a kernel-conditional narrowing, as S5 cannot hold there with
  several volumes); 6.9 and later unchanged. #74's reading of 6.8.12 does not settle it.
- R5-N1: revision 5 is `95a1dba`, which #79 pins; this round changed only that line.
- Format (noted by the reviewer): the orphaned bullet in the design's Order rejoined its list.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 6 — 5b20c61

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 5's changes (diff head `d39e372`); fixes are changes made after approval. No runtime
implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 5's findings were all found fixed; the items below are new.

- **R6-1 — Low:** "at most 40 adds and 40 skipped ids per attach" is off by one against the loop
  it copies, which checks the deadline after a failed add and before the wait, so a 41st add runs
  at about 10 s; and it was unsaid whether the ceiling's refusal after a held skip waits the
  pace. Evidence: design.md:111–112, :125–128, :134–135, :719–720; `ublk.rs:891–899`.
- **R6-2 — Low:** spec S1 did not carry the failing gate's outcome in full (the refusal at start,
  its error, an unparsable release counting as before 6.9), and nothing said that branch's tests
  exist only on that outcome. Evidence: spec.md:30–32; design.md:56–60, :708–709.

Changes/resolution:
- R6-1: the loop is kept as today: at most 41 adds per attach (40 waits, the last at about
  10 s), at most 41 ids skipped; the S2 test says 41. The ceiling is checked when the next id is
  chosen, so its refusal after a held skip at 1048575 comes at once, without the wait; tested.
- R6-2: spec S1 states the outcome in full; that branch and its tests are written only if the
  gate fails (spec S1, design S1).

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 7 — cd787d9

Scope: correctness against code and security of the plan, approved 2026-11-13, incremental over
round 6's changes (diff `5b20c61..2cb1f9d`); fixes are changes made after approval. No runtime
implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

Round 6's findings were both found fixed; the items below are new.

- **R7-L1 — Low:** the ceiling's refusal "at once" was not tied to the loop's order: design.md:111
  still said a held id moves on "at the next paced attempt", so a next id chosen after the wait
  would make the refusal wait 250 ms, against R6-1. Evidence: design.md:111, :134.
- **R7-L2 — Low:** when the held add at 1048575 is also the one that ends the deadline (the
  41st), "fails with the last error" and "never the last add's error" disagreed. Evidence:
  design.md:125, :140.

Changes/resolution:
- R7-L1: the order after a failed add is pinned: choose the next id (the next if held, the same
  if not), check the ceiling, then the deadline, then wait 250 ms and add. "At the next paced
  attempt" is gone. The S2 test asserts on a fake clock that no wait passes between the held add
  at 1048575 and the refusal.
- R7-L2: the ceiling check comes before the deadline's, so the ceiling's text wins; a new S2
  case covers the held add at 1048575 that is also the 41st.

Commits: `fc755c0` (the fixes), then `7ba974a` and `ce26a4f`, which only rewrap lines of the
design that the fix left over 100 columns.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 8 — fef9ba1

Scope: correctness against code and security of the draft plan; no runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

- Both round-7 findings fixed (R7-L1 the pinned order; R7-L2 the ceiling text wins); the rewrap
  commits changed no wording.
- **R8-L1 — Low:** the S2 id test (design.md:732–733) still said a held id "moves to the next id at
  the next attempt". Evidence: design.md:124–131 pins "straight after the failed add".

Changes/resolution: R8-L1 reworded to "straight after the failed add"; recorded in decisions.md as
round 8, after approval.

Status: needs_incremental_review. Approval remains separate; no approval is inferred.

### Plan review round 9 — 3592050cc4da3cacf4c9a759692907534fbcccb3

Scope: correctness against code and security of the draft plan; no runtime implementation.
Reviewers: plan-reviewer (design-code and design-security, one agent).

No comments from the requested review scopes, including Nits.

Status: clear. Approval remains separate; no approval is inferred.

## Conformance

PASS

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| S1 Several attaches and limits | yes | yes | node.rs:232; runtime.rs:1107,1150; ublk.rs:2140: atomic reservations, claims/name admission, late entries and expired queued requests; conditional 6.8 outcome remains lab, pending. |
| S2 Device and generation identity | yes | yes | devices.rs:54; runtime.rs:928,1253,1415,1533; ublk.rs:2000,2043: lifetime tuple, monotone paced IDs/ceiling, captured detach and ordered generation routes; physical held-fd/ID qualification lab, pending. |
| S3 Engine thread and deadlines | yes | yes | runtime.rs:786,1028,1363,1702,1722: sole worker, bounded batches, real wake/deadline and 100 ms local contention checks, async commit transitions; busy physical volumes lab, pending. |
| S4 Queue submission and fast reads | yes | yes | ublk.rs:627,2476,2508,2605,2721; runtime.rs:1415,1533: queue submissions, unchanged admission/completion permits and routed remote/local read order; S12 cost lab, pending. |
| S5 Volume isolation | yes | yes | runtime.rs:1253,1339,1971,2191,2313; ublk.rs:2320: isolated detach/stopping/failure generations, pool diagnostics, ordinary disconnected ISR control and exit-before-delete; real queue/fault/deposition qualification lab, pending. |
| S6 Shared durable store | yes | yes | runtime.rs:1533,2087,2128; store/tests/async_commit.rs: shared groups and held/pipelined ownership; actual terminal store fault fails both targets while completed success stays complete. |
| S7 Incremental permanent deletion | yes | yes | runtime.rs:2368; store/tests/store_behavior.rs:311; repl/src/sim/permanent_delete.rs:93: inter-turn I/O/lease progress, 16,384 chunks/64 commits, MAX recovery fencing and caught omitted guard; 4 TiB/50 s physical timing lab, pending. |
| S8 Control socket | yes | yes | control.rs:102; runtime.rs:1185,1887; control/csi/dataplane_test.go:269,355: legacy response shapes, list/status, strict revision-5 identity and conditional detach; landed signed HANDOFF grammar preserved. |
| S9 CSI identity and limits | yes | yes | control/csi/device.go:97,127; device_test.go:193,246,338; dataplane_test.go:242,305; device_linux_test.go:12: double identity check, held pin, foreign-mount refusal, state/error mapping and exact legacy discovery; real block/raw-restart matrix lab, pending. |
| S10 Crash/restart and owned cleanup | yes | yes | devices.rs:628,665,683,742; scripts/tools/bench-node-test.sh; native_handoff_tests.rs: trusted bounded records/flock, foreign-device refusal and aggregate delete wait; legacy startup paths remain refused under recorded ADR 0020 integration; kernel/restart qualification lab, pending. |
| S11 Signed claims and durable per-volume epochs | yes | yes | control.rs:102; epochs.rs:143,330,392,397,426,431,504,618; repl/src/sim/tests.rs:1919,1930: both startup parent barriers, Marked-before-Hello, failed-mark teardown, per-volume recovery and caught volatile-mark mutation without weakening nonce. |
| S12 Physical A/B performance bounds | yes | lab, pending | scripts/lab-bench-ab.sh; scripts/tools/measurement-reports-test.py and bench-ab-failures-test.sh: pinned A/B/raw harness, spread/bounds and fail-closed controls implemented/tested; no physical performance result or accepted inconclusive job. |
| S13 Existing safety and protocol contracts | yes | yes | report.md:218; full lint/test/race/hygiene/contracts/sim, native 72-action handoff replay, ASan/LSan/TSan and aligned-buffer Miri evidence; no API/proto, generated API, format codec, metadata-service or ADR-file delta. |

Contract drift: none. Revision-5 device-info/detach-device grammar, tuple comparisons and server/client error behavior agree. Legacy attach success/plain-status replies remain compatible; attach VOLUME TOKEN HANDOFF [MS], current-process proof/nonce/clock quarantine and refusal of old startup paths follow the explicitly recorded ADR 0020/#83 integration decisions. Cleanup records and run-mark files match their documented private grammars. No frame, protobuf or binary on-disk encoding change requires regeneration. CLI limit/state-directory/cleanup and operator commands match docs/help. #79 ownership/conditional-detach client and unlanded #74/#75 compositions remain their documented later obligations.
ADR conformance: consistent. Accepted 0003, 0005 (subject to stricter implemented takeover protocol), 0017, 0018 and 0020 remain binding. ADR 0007 exists in docs/adr and its index as Proposed; no acceptance or amendment is claimed. The conditional pre-6.9 limit fallback awaits the required 6.8 gate and is not prematurely selected.
Scope drift: none. Every base-to-head changed path is assigned exactly to the recorded review manifests; no manifest path is absent from the diff. New runtime/devices/epochs/text/test-support and CSI device files are implementation decomposition of the approved scope; the shared script fixtures implement the planned script checks. Existing cli.rs needs no change because its serve rule is retained. The vendored source/generated-fixture exclusions have explicit provenance/contracts coverage. Workflow W was separately authorized and reviewed. No unreviewed application path remains.
Docs: done. The design has no standalone Docs section; the required README, architecture, lab, performance, followups, format semantics, CI, report and Makefile help updates are present. Historical approved plan text is interpreted with the recorded integration decisions. Physical qualification is explicitly pending, with no physical clock/kernel/performance claim; PR must remain draft and Part of #15.
Open review findings: none. A15-S5-OOS and A15-S6-STORE-ERROR were reproduced and fixed; B1-C1, B1-S1, D-C1 and E15-R1-1 are closed by complete round-2 code/security reviews. No accepted waiver substitutes for a missing local requirement.

Immutable endpoints: base f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57; final candidate head a6b7e8eda5c140f21dd92a4cd220c98070f603d7. First conformance pass; read-only source verification, no lab or repeated broad checks.

Review coverage: A/B2/C code and security are complete CLEAR at 842420b506c9abec0a8854d814218a4bb18c19c8 and have empty path deltas through the candidate. B1/D/E code and security are complete CLEAR at 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8 following only their 842420b506c9abec0a8854d814218a4bb18c19c8..7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8 fix delta. The versioned manifests have D=11/E=32 at round 1 and D=12/E=33 at round 2, covering both added test files. W is complete CLEAR at 7878b537b4c4a0744db9dd0d7b19a78a646f5a15 and unchanged. The only post-round-2 changes are completed-result transcription in docs/issues/15/report.md and followups status; no behavioral/operator-contract delta. Coverage gaps: none.

Validation evidence: report.md:218-241 records full initial lint/test/race/hygiene/contracts/sim, full quick ASan/LSan+TSan and two aligned-buffer Miri tests. report.md:399-405 records final make lint test contracts and changed-IO ASan/LSan+TSan; round-2 reports and /tmp/15-r1-fix-handback.txt record CSI tests/race/vet/Darwin compile, successful harness, 68 refusal cases, two campaign negatives and old-source/omitted-guard controls. Unchanged checks carry forward because the fix contains no model, dependency, other-Go or unsafe-lifetime change. Earlier acceptance failures are historical before/after evidence, not current findings.

Qualification limits: report.md:243-261 lists the remaining physical clock/admitted-host, held-fd/ID, queue failure, Linux 6.8/newer-kernel, foreign-record restart, root/raw-block, large-delete timing, two-volume/fault/deposition and S12 gates. PASS is local conformance with approved qualification pending; it does not close #15 or permit a ready/merge claim.

## CI correction after submission

Draft PR #109 initially submitted head `d43fe22ac19047d2c7628b567a8869bdfabdec5c`.
Six CI jobs and GitGuardian pass. Sanitizer run `46998216997`, job `143883326177`, fails
`gather_and_arrival_deadlines_armed_by_a_queue_wake_the_input_worker` at the private test's
"worker must wait no later than its armed deadline" assertion. No sanitizer memory diagnostic
is reported. Log: `/tmp/flaminio-15-pr109-sanitize-failure.log`.

**CI-109-SAN1 — Medium:** the test captures its base before staging a held write; staging may
legitimately re-arm an expired gather. Arrivals then add eight milliseconds to a stale base.
It also mixes separately sampled progress with waits that may describe launched/completed work,
and uses a later callback time to select the deadline phase. A deterministic old-capture
control reproduces the CI assertion; no production timer defect is identified.

A fresh implementer corrects only the runtime test/private observation. The base is captured
after staging and before registering arrivals. A snapshot of next wait, decision time, actual
device flushes and request-route presence is taken under Core; the blocking observer remains
outside it. Flush advancement, not route presence alone, proves launch. Independent real wake
and actual launch bounds remain. Eight cases include deliberately expired windows, launch while
the frontend remains pending, and real completed-request waits beyond the former deadline.
Both old-capture and omitted-real-wake controls still fail; cleanup joins on failure.

Corrected logic passes 100 focused normal, 100 ASan/LSan and 100 TSan runs. The final function
pointer representation additionally passes ten normal repetitions and all full IO suites
(7 library, 82 binary, one CLI; two native fixtures separately exercised by contracts).
Details: `/tmp/15-round3-handback.txt`, `/tmp/15-round3-*.log`.
Root `make lint test contracts` passes after the correction, including both native fixtures and
all 72 replay actions (`/tmp/flaminio-15-r3-checks.log`).

Round-3 review starts from C's completed checkpoint
`842420b506c9abec0a8854d814218a4bb18c19c8`, inspecting only the correction delta. A/B1/B2/D/E/W
coverage carries unchanged. Conformance reruns only affected rules/evidence and retains the
prior unaffected rows.

### Application round 3 — CI correction review

Fresh code and security reviewers inspect only C's exact completed-checkpoint delta:
`842420b506c9abec0a8854d814218a4bb18c19c8..75ca40d9a05cdfddec69c0e52c8486abcebb3d4a`.
The sole changed C path is `runtime.rs`; the intervening committed C delta was empty.
Both reviews close CI-109-SAN1, report no new Low-or-worse findings or Nits, and advance their
C checkpoints to `75ca40d9a05cdfddec69c0e52c8486abcebb3d4a`. Reports:
`/tmp/15-review-r3-C-code.txt`, `/tmp/15-review-r3-C-security.txt`.

The correction is test-only. Review confirms coherent post-staging capture, actual flush
progress instead of route-presence inference, independent bounds, no blocking gate under Core,
real eventfd omission control and failure cleanup. Unchanged A/B1/B2/D/E/W coverage is retained
without another audit. The original CI failure is historical; the corrected head's live CI
status is shown on PR #109.

## Incremental conformance after CI correction

PASS

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| S1 Several attaches and limits | yes | yes | node.rs:232; runtime.rs:1107,1150; ublk.rs:2140: atomic reservations, claims/name admission, late entries and expired queued requests; conditional 6.8 outcome remains lab, pending. |
| S2 Device and generation identity | yes | yes | devices.rs:54; runtime.rs:928,1253,1415,1533; ublk.rs:2000,2043: lifetime tuple, monotone paced IDs/ceiling, captured detach and ordered generation routes; physical held-fd/ID qualification lab, pending. |
| S3 Engine thread and deadlines | yes | yes | runtime.rs:833,863,1771,1864,1887,1929,1943,1967 at new head: coherent wait/decision-time/flush/route snapshot under Core, blocking gate outside, post-staging gather capture, eight expiry/in-flight/postcompletion cases, independent 100 ms real-wake and launch bounds; old-capture and omitted-real-wake controls fail. Prior worker/contention/async coverage carries; physical busy-volume qualification lab, pending. |
| S4 Queue submission and fast reads | yes | yes | ublk.rs:627,2476,2508,2605,2721; runtime.rs:1415,1533: queue submissions, unchanged admission/completion permits and routed remote/local read order; S12 cost lab, pending. |
| S5 Volume isolation | yes | yes | runtime.rs:1253,1339,1971,2191,2313; ublk.rs:2320: isolated detach/stopping/failure generations, pool diagnostics, ordinary disconnected ISR control and exit-before-delete; real queue/fault/deposition qualification lab, pending. |
| S6 Shared durable store | yes | yes | runtime.rs:1533,2087,2128; store/tests/async_commit.rs: shared groups and held/pipelined ownership; actual terminal store fault fails both targets while completed success stays complete. |
| S7 Incremental permanent deletion | yes | yes | runtime.rs:2368; store/tests/store_behavior.rs:311; repl/src/sim/permanent_delete.rs:93: inter-turn I/O/lease progress, 16,384 chunks/64 commits, MAX recovery fencing and caught omitted guard; 4 TiB/50 s physical timing lab, pending. |
| S8 Control socket | yes | yes | control.rs:102; runtime.rs:1185,1887; control/csi/dataplane_test.go:269,355: legacy response shapes, list/status, strict revision-5 identity and conditional detach; landed signed HANDOFF grammar preserved. |
| S9 CSI identity and limits | yes | yes | control/csi/device.go:97,127; device_test.go:193,246,338; dataplane_test.go:242,305; device_linux_test.go:12: double identity check, held pin, foreign-mount refusal, state/error mapping and exact legacy discovery; real block/raw-restart matrix lab, pending. |
| S10 Crash/restart and owned cleanup | yes | yes | devices.rs:628,665,683,742; scripts/tools/bench-node-test.sh; native_handoff_tests.rs: trusted bounded records/flock, foreign-device refusal and aggregate delete wait; legacy startup paths remain refused under recorded ADR 0020 integration; kernel/restart qualification lab, pending. |
| S11 Signed claims and durable per-volume epochs | yes | yes | control.rs:102; epochs.rs:143,330,392,397,426,431,504,618; repl/src/sim/tests.rs:1919,1930: both startup parent barriers, Marked-before-Hello, failed-mark teardown, per-volume recovery and caught volatile-mark mutation without weakening nonce. |
| S12 Physical A/B performance bounds | yes | lab, pending | scripts/lab-bench-ab.sh; scripts/tools/measurement-reports-test.py and bench-ab-failures-test.sh: pinned A/B/raw harness, spread/bounds and fail-closed controls implemented/tested; no physical performance result or accepted inconclusive job. |
| S13 Existing safety and protocol contracts | yes | yes | report.md:850,864,869,876 at new head: CI-109-SAN1 fixture correction, 100 normal/ASan+LSan/TSan logic repeats, final full IO suites and root make lint test contracts/native 72 actions pass; prior full race/hygiene/sim, unchanged-package sanitizers and aligned-buffer Miri carry. No production timer, authority, dependency, model, unsafe, profile or protocol change. |

Contract drift: none. This exact delta changes only cfg(test) deadline observations/oracles; binding core.outputs(None) to a local preserves production ordering and lock scope. Blocking observation remains outside Core. All external/protocol/identity/epoch/clock contracts carry unchanged from the prior conformance report.
ADR conformance: consistent. Prior assessment carries unchanged; no ADR-file or authority change. ADR 0007 remains Proposed. Accepted ADR 0020/#83 signed current-process nonce/clock contract remains binding; #74/#75 remain second-to-land obligations.
Scope drift: none. Exact prior-head-to-new-head delta contains runtime.rs and completed-result transcription in report.md/units.md only. C code/security complete CLEAR at 75ca40d9a05cdfddec69c0e52c8486abcebb3d4a covers the entire source delta; the only subsequent candidate delta is 15 lines of completed-review transcription in report.md. A/B1/B2/D/W have empty deltas; E contains only the two evidence documents. Coverage gaps: none.
Docs: done. Report/units accurately record the fixture failure, causal correction, negative controls and completed local validation/reviews. All unaffected documentation findings carry. Every physical/kernel/raw-block/large-delete/S12 gate remains pending; PR must remain draft and Part of #15, with no ready/merge qualification.
Open review findings: none. CI-109-SAN1 is closed by both complete CLEAR round-3 C reviews, with no new findings or Nits. All previously closed findings remain closed.

Immutable endpoints: issue base f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57; prior completed conformance head a6b7e8eda5c140f21dd92a4cd220c98070f603d7; new candidate head 185fb7252bbfd07db379b389198b3247c61c9e46. This is an incremental conformance rerun, not a new whole-spec or code/security audit. S3 and S13 are updated above; every other table row is copied verbatim from /tmp/15-conformance.txt and its pointers refer to that prior immutable head.

Affected evidence: stage_local can rearm an expired gather after the former fixture captured its base. The corrected fixture captures after staging and before arrivals, retaining the independently constructed base plus exactly 8 ms bound. Its immutable decision snapshot includes actual device flushes and route state, so launch is proved separately from frontend completion; route presence alone never exempts an unlaunched group. Eight forced cases cover prior/current gather expiry, arrivals 0/1, ordinary/overdue launch, in-flight work and later postcompletion waits. The real signal and launch-lateness bounds remain 100 ms, and frontend success plus RAII release/Stop/join remain required. Inspected /tmp/15-round3-final-control-old-capture.log reproduces the stale-bound failure; /tmp/15-round3-final-control-omit-queue-wake.log fails at the real-wake timeout in 0.11 s. Repetition is supporting evidence, not a waiver of the original defect.

Validation evidence: /tmp/15-round3-handback.txt records 100 focused normal, 100 ASan/LSan and 100 TSan executions (800 matrix cases each), final function-pointer representation checks and full final IO normal/ASan+LSan/TSan suites: library 7 passed, binary 82 passed/2 existing ignored, clock_cli 1 passed. /tmp/flaminio-15-r3-checks.log records root make lint test contracts passing, including native 72-action replay. No production behavior, dependency/model, other Go, unsafe-lifetime or profile delta requires reopening unchanged validation. No broad checks were repeated by this conformance reviewer.

Coverage checkpoints: C code/security advance from 842420b506c9abec0a8854d814218a4bb18c19c8 to 75ca40d9a05cdfddec69c0e52c8486abcebb3d4a, per /tmp/15-review-r3-C-code.txt and /tmp/15-review-r3-C-security.txt. A/B2 carry complete CLEAR at 842420b506c9abec0a8854d814218a4bb18c19c8; B1/D/E at 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8; W at 7878b537b4c4a0744db9dd0d7b19a78a646f5a15. Their unaffected source contracts are carried, not re-audited. Evidence-only transcription does not reopen its own review.

Qualification limits: this PASS remains local conformance with approved physical qualification pending. No lab, SSH/VM, fio, block/loop, mount, physical clock, kernel or performance result was produced or claimed by this rerun. #15 remains open pending those gates.

## Lab increment — CSI kernel comparisons

The requested lab preflight and independent kernel comparison evidence are recorded in
`lab-preflight-2026-12-03.md`. Storage campaigns are blocked before deployment by the absence
of an admitted physical deployment and identified scratch devices. No clock qualification,
ublk lifetime/restart or performance gate is claimed.

### D lab review, round 1

One fresh reviewer completed both code and security focuses on
`7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8..194f2e7350487d4b08e5bf891aa588a7d7e01c2c`,
restricted to the changed D path `control/csi/device_linux_test.go`. Code and security coverage
advance to `194f2e7350487d4b08e5bf891aa588a7d7e01c2c`; all other part checkpoints carry.
Security is CLEAR. Code reports one Low, **D-LAB-01**: the inherited fake's detach counter
increments only for its configured volume, which is empty in this fixture, so the new
zero-detach assertion misses calls. The fix is confined to the test's unconditional call
recorder and its control; production code is unchanged. Review: `/tmp/15-review-lab-D.txt`.
The next review covers only this completed checkpoint to the committed fix head.

A fresh implementer changed only the Linux test: an unconditional detach-call recorder wraps
the fixture's dataplane, with an ordinary control proving both `v` and foreign `w` calls are
observed even when the inherited counter stays zero. Omitting the recorder fails that control.
CSI package/race/vet and formatting/diff checks pass; the corrected binary passes the 20 native
comparison cases and the ordinary control. Its own read-only loops/backings and remote scratch
are removed, with the original snap-loop inventory unchanged. Evidence:
`/tmp/flaminio-15-csi-root-loop-detach-handback.txt`. Production code and comparator expectations
are unchanged; prior full checks and the three comparison-omission controls carry forward.

### D lab review, round 2

A fresh reviewer completed both code and security focuses on only
`194f2e7350487d4b08e5bf891aa588a7d7e01c2c..278de5731a680cbbf2f5ce22c74872041d1474be`
for `control/csi/device_linux_test.go`. Both are CLEAR: D-LAB-01 is closed, with no new findings
or Nits. D's code/security checkpoints advance to
`278de5731a680cbbf2f5ce22c74872041d1474be`; other source parts retain their completed checkpoints.
Report: `/tmp/15-review-lab-D-fix.txt`. Manual medium review was used because the later-round
Sonnet model and built-in review skills are unavailable here. No aggregate review was repeated.
E's additions are completed-evidence transcription and its manifest assignment; no new
production contract, operator procedure or accepted risk is introduced.

## Incremental conformance after lab comparison checks

PASS

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| S1 Several attaches and limits | yes | yes | node.rs:232; runtime.rs:1107,1150; ublk.rs:2140: atomic reservations, claims/name admission, late entries and expired queued requests; conditional 6.8 outcome remains lab, pending. |
| S2 Device and generation identity | yes | yes | devices.rs:54; runtime.rs:928,1253,1415,1533; ublk.rs:2000,2043: lifetime tuple, monotone paced IDs/ceiling, captured detach and ordered generation routes; physical held-fd/ID qualification lab, pending. |
| S3 Engine thread and deadlines | yes | yes | runtime.rs:833,863,1771,1864,1887,1929,1943,1967 at new head: coherent wait/decision-time/flush/route snapshot under Core, blocking gate outside, post-staging gather capture, eight expiry/in-flight/postcompletion cases, independent 100 ms real-wake and launch bounds; old-capture and omitted-real-wake controls fail. Prior worker/contention/async coverage carries; physical busy-volume qualification lab, pending. |
| S4 Queue submission and fast reads | yes | yes | ublk.rs:627,2476,2508,2605,2721; runtime.rs:1415,1533: queue submissions, unchanged admission/completion permits and routed remote/local read order; S12 cost lab, pending. |
| S5 Volume isolation | yes | yes | runtime.rs:1253,1339,1971,2191,2313; ublk.rs:2320: isolated detach/stopping/failure generations, pool diagnostics, ordinary disconnected ISR control and exit-before-delete; real queue/fault/deposition qualification lab, pending. |
| S6 Shared durable store | yes | yes | runtime.rs:1533,2087,2128; store/tests/async_commit.rs: shared groups and held/pipelined ownership; actual terminal store fault fails both targets while completed success stays complete. |
| S7 Incremental permanent deletion | yes | yes | runtime.rs:2368; store/tests/store_behavior.rs:311; repl/src/sim/permanent_delete.rs:93: inter-turn I/O/lease progress, 16,384 chunks/64 commits, MAX recovery fencing and caught omitted guard; 4 TiB/50 s physical timing lab, pending. |
| S8 Control socket | yes | yes | control.rs:102; runtime.rs:1185,1887; control/csi/dataplane_test.go:269,355: legacy response shapes, list/status, strict revision-5 identity and conditional detach; landed signed HANDOFF grammar preserved. |
| S9 CSI identity and limits | yes | yes | Prior device.go:97,127; device_test.go:193,246,338; dataplane_test.go:242,305 coverage carries. device_linux_test.go:146,264,362: corrected 20/20 native kernel comparisons, expected refusal codes, syscall/repeated-info reachability, closed pins and unconditional zero-detach effects; three comparator omissions and omitted-recorder control fail. Fake sysfs/path mapping/mount context; ublk lifetime, actual mounts and raw-restart matrix lab, pending. |
| S10 Crash/restart and owned cleanup | yes | yes | devices.rs:628,665,683,742; scripts/tools/bench-node-test.sh; native_handoff_tests.rs: trusted bounded records/flock, foreign-device refusal and aggregate delete wait; legacy startup paths remain refused under recorded ADR 0020 integration; kernel/restart qualification lab, pending. |
| S11 Signed claims and durable per-volume epochs | yes | yes | control.rs:102; epochs.rs:143,330,392,397,426,431,504,618; repl/src/sim/tests.rs:1919,1930: both startup parent barriers, Marked-before-Hello, failed-mark teardown, per-volume recovery and caught volatile-mark mutation without weakening nonce. |
| S12 Physical A/B performance bounds | yes | lab, pending | scripts/lab-bench-ab.sh; scripts/tools/measurement-reports-test.py and bench-ab-failures-test.sh: pinned A/B/raw harness, spread/bounds and fail-closed controls implemented/tested; no physical performance result or accepted inconclusive job. |
| S13 Existing safety and protocol contracts | yes | yes | Prior CI-109-SAN1 normal/ASan+LSan/TSan repetitions, full IO suites, root lint/test/contracts/native 72 actions, race/hygiene/sim and aligned-buffer Miri carry from /tmp/15-conformance-rerun.txt. New Linux test-only delta: CSI package/race/vet and gofmt/diff checks pass; ordinary v/w recorder control passes and its omission fails. No production timer, authority, dependency, model, unsafe, profile or protocol change. |

Contract drift: none. The sole source delta is control/csi/device_linux_test.go. Revision-5 identity/error behavior, signed HANDOFF grammar and all production, API/proto, generated API, frame, format, CLI, epoch and clock contracts carry unchanged. The deliberate per-operation alias/loop mapping establishes comparator decisions over actual kernel facts; it does not establish same-path ublk identity.
ADR conformance: consistent. Prior ADR assessment carries; no ADR-file or authority change. Accepted ADR 0020 remains binding: missing clock contracts refuse admission, KVM guests are excluded, and no clock or hardware qualification is inferred. ADR 0007 remains Proposed; #74/#75 remain second-to-land obligations.
Scope drift: none. Exact prior-to-candidate delta contains one Linux test and four evidence/manifest documents: docs/issues/15/lab-preflight-2026-12-03.md, report.md, review-scope.json and units.md. The new preflight is assigned to E. D source is fully covered through 278de5731a680cbbf2f5ce22c74872041d1474be; its remaining candidate delta is empty. The later candidate commit changes only completed-review transcription in report.md. Evidence transcription does not reopen its own review. Coverage gaps: none.
Docs: done. The preflight/report record the initial nodev failure, bounded path-mapping adjustment, original and corrected comparison results, closed D-LAB-01, supplied cleanup and remaining admission/storage gates. All unaffected documentation findings carry. No complete storage gate is reported passed.
Open review findings: none. /tmp/15-review-lab-D.txt completes code/security coverage of 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8..194f2e7350487d4b08e5bf891aa588a7d7e01c2c and records D-LAB-01. /tmp/15-review-lab-D-fix.txt completes both focuses CLEAR for 194f2e7350487d4b08e5bf891aa588a7d7e01c2c..278de5731a680cbbf2f5ce22c74872041d1474be and closes D-LAB-01, with no new findings or Nits. All previously closed findings remain closed.

Immutable endpoints: issue base f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57; prior completed conformance head 185fb7252bbfd07db379b389198b3247c61c9e46; new candidate head e3aced9b46aa0eecfa09cc977a90d525cb16a346. This is the canonical conformance-checker incremental rerun, using inherited-default/manual fallback because Sonnet is unavailable. Only S9 evidence, S13 changed-test validation, scope/checkpoints and qualification status are updated. The eleven unaffected S1–S8/S10–S12 rows above are copied VERBATIM from /tmp/15-conformance-rerun.txt; their evidence pointers retain their prior immutable-head meaning. No whole-issue code/security audit was restarted.

Affected evidence: /tmp/flaminio-15-csi-root-loop-handback.txt records the first successful 20 comparisons and three native omission controls: removed sysfs equality wrongly succeeds, omitted diskseq equality gives Unavailable instead of Internal, and volume-only repeated identity wrongly accepts a changed generation. /tmp/flaminio-15-csi-root-loop-detach-handback.txt and inspected native/control logs record the corrected 20/20 result plus the ordinary v/w recorder positive control. Omitting only the recorder append fails with `detach calls=[] want=[v w]`. The unconditional recorder observes requested detach volumes before delegating, independently of the old fake's empty attachment. The final source SHA-256 b850faa168f67fe7231ecee6689044aeb0473151785b3279e9d3760479e283d7 matches both the reviewed 278de573 head and candidate; the supplied native binary SHA-256 is c489516c4fe1b74529f63f166acc4bc1041d8b4c49eb59bfc64959a0f6014df7.

Validation evidence: final supplied package/race logs pass (0.687 s/2.253 s); vet, gofmt and diff checks pass per the frozen handback. The opt-in kernel test skips in ordinary package checks. The final native log independently records actual lstat/open/fstat/BLKGETDISKSEQ facts over own read-only loops 4/5 (rdev 7:4/7:5, diskseq 50/51), exact reachability/effect/pin assertions, exit 0, detached own loops, byte-for-byte unchanged snap-loop 0–3 inventory, empty own scratch and removed remote directory. Fake sysfs and tool/mount context remain explicit. Initial failed nodev execution and retained backing are recorded and resolved in the supplied cleanup logs. No tests, live SSH/root/loop/device operations or broad validation were run by this reviewer; only evidence/source reads and this /tmp report were performed.

Coverage checkpoints: D code/security advance to 278de5731a680cbbf2f5ce22c74872041d1474be. A/B2 carry complete CLEAR at 842420b506c9abec0a8854d814218a4bb18c19c8; B1/E at 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8; C at 75ca40d9a05cdfddec69c0e52c8486abcebb3d4a; W at 7878b537b4c4a0744db9dd0d7b19a78a646f5a15. All source-part checkpoint-to-candidate deltas are empty; E's exact prior-conformance-to-candidate increment is only completed evidence and manifest assignment. Earlier E coverage and unaffected documentation carry from the prior conformance report.

Qualification status: the user authorized lab runs, but the supplied preflight of reviewed release 7601c4de5d344568ee65dd5b53454a81780a6ef7 refuses the absent default clock contract on rhythm, rhythm-backup, fl-a and fl-b. KVM guests are excluded by accepted ADR 0020; qualified physical hosts/contracts, dedicated scratch devices and the required 6.8 target remain unspecified. No admitted deployment or complete storage qualification gate is established. The comparison subset does not qualify actual ublk held-ID/no-reuse or path reuse, raw-block data-plane/plugin restarts, actual mount lifecycle, physical clocks, replicated multi-volume/fault/deletion campaigns or S12 performance. Pending qualification alone is not FAIL; no accepted waiver or inconclusive-job acceptance exists. PR #109 must remain draft and Part of #15; no ready, merge or issue-close qualification is granted.

## Post-merge lab gates

The user merged PR #109 at `1dfa9ae687f7a8b52b1a341594d839fb21ee65d9` on 2026-12-03 and
requested the pending lab gates. The merge does not supply the pending qualification evidence.
The ongoing [lab record](lab-gates-2026-12-03.md) separates actual kernel observations from the
replicated-storage gates that still lack an admitted physical deployment and scratch devices.

New ignored, root/opt-in/private-namespace tests exercise actual kernel devices using safe
pinned-library buffer APIs and production held identities, cleanup and `del`. Normal full IO
package tests and focused Clippy/format checks pass. The Linux 6.8 run confirms failed-add
preservation and kernel control progress while a synchronous deletion waits on a held fd.
It then fails the existing absent-device cleanup requirement; no complete attach/isolation
gate is inferred from that partial kernel observation.

**LAB15-ABSENT-01 — Medium, fixed; review pending:** the original deleted-device query returns
`UringIOError(-95)` and cleanup keeps absent/failed-add records. A fresh implementer fixed
the pinned library's device-info error fallback while preserving unsupported-opcode
compatibility. `EOPNOTSUPP` must not become deletion authority. The additional third logical
patch implements S10's existing `ENODEV` rule; the rationale is recorded in decisions/design.
No production clock admission, record grammar or dependency version changes.

Source review coverage remains at the prior completed checkpoints until the new increment's
tests and fresh code/security reviews complete. B1's new kernel test is assigned in the
manifest; B2 covers the compatibility patch and provenance. All unchanged source parts retain
their completed coverage. The historical conformance tables above describe their exact
earlier candidates; they do not grant clearance for this new open lab finding.

Final pinned Rust 1.99 validation passes the full IO package (7 library, 82 binary and one
integration test; four ignored), two vendor compatibility regressions, focused Clippy/fmt,
provenance and pristine-patch reconstruction. Both ignored kernel functions pass on Linux
6.8.0-138 and 7.0.0-43 (2/2 on each), including the rebuilt production CLI. Final evidence is
`/tmp/flaminio-15-kernel-absent-fix-handback.txt`; the earlier exact kernel failures provide
the before-fix control. No unsafe code or dependency version changed. All test-owned resources
are gone and both initially unloaded stock drivers have been unloaded again.

The required `make lint test race hygiene contracts` run **passes** against frozen source
`83221d47e5cca7b3f78bffd7446eb7488c5f609a`, logged at
`/tmp/flaminio-15-lab-final-checks.log`. No unrelated acceptance or sanitizer campaign was
repeated for the safe control-error change. Native/provenance and prior unchanged buffer
lifetime checks remain their separate evidence.

### Kernel increment, review round 1

Fresh independent code and security reviewers completed the exact ranges below, at manual
high effort because the built-in review skills are unavailable. They reviewed only the new
delta, including the root opt-in fixture and private-namespace reproduction procedure.

| Part | Completed base → head, both focuses | Covered paths | Code | Security |
|---|---|---|---|---|
| B1 | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` → `83221d47e5cca7b3f78bffd7446eb7488c5f609a` | `devices.rs`, new `devices/kernel_tests.rs` | complete; LAB15-CODE-01 open | complete, CLEAR |
| B2 | `842420b506c9abec0a8854d814218a4bb18c19c8` → `83221d47e5cca7b3f78bffd7446eb7488c5f609a` | vendor `ctrl.rs`, patch, provenance, checker, README | complete, CLEAR | complete, CLEAR |
| E | `7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8` → `83221d47e5cca7b3f78bffd7446eb7488c5f609a` | design, decisions, new lab record, manifest, lab guide, followups | complete, CLEAR | complete, CLEAR |

Both reviews close **LAB15-ABSENT-01**. Security reports no new findings or Nits. Code reports
one new **Medium LAB15-CODE-01**: target readiness failure can panic, then the fixture's
destructor expects the worker's error and panics again, aborting before outer scratch cleanup.
A fresh implementer is fixing only the kernel test's teardown and adding a pure error-worker
unwind regression. Explicit normal teardown must still report worker errors.

Reports: `/tmp/15-review-kernel-code-r1.txt`, `/tmp/15-review-kernel-security-r1.txt`.
Completed B1/B2/E code and security checkpoints advance to the exact head above, separately
from their clearance state. The next round covers only B1's changed test delta from that
checkpoint; B2/E and A/C/D/W retain their completed coverage without another audit.

The fresh implementer changed only `devices/kernel_tests.rs` for LAB15-CODE-01. Teardown
returns worker/join errors, explicit stop still asserts failures, and Drop uses non-panicking
best-effort reporting. Pure regressions exercise the same target owner during startup unwind
with both error and panicked workers, plus explicit-stop error reporting. The temporary
old-Drop control fails through a child-only second-panic exit; it is absent from final source.
Normal pinned IO tests pass (7 library, 84 binary, one integration; four ignored), as do
focused Clippy, formatting and diff checks. Both native functions pass again on both kernels
(6.8: 10.34 s; 7.0: 10.50 s), with empty device inventories, preserved host metadata and
removed remote files. Both stock modules have been unloaded again after all tools completed.
Evidence: `/tmp/flaminio-15-kernel-teardown-handback.txt` and its hash inventory.
The five vendor files are unchanged; completed broad checks and B2/E clearance carry.

### Kernel increment, review round 2

Fresh independent code and security reviewers completed only
`83221d47e5cca7b3f78bffd7446eb7488c5f609a..1f13908bd499688dff03fba250ce29ad933b161d`
for `dataplane/crates/flaminio-io/src/devices/kernel_tests.rs`. Both are **CLEAR**, close
LAB15-CODE-01 and report no new Low-or-worse findings or Nits. B1's code/security checkpoints
advance to `1f13908bd499688dff03fba250ce29ad933b161d`; B2/E remain CLEAR at
`83221d47e5cca7b3f78bffd7446eb7488c5f609a`, and A/C/D/W retain their earlier completed
checkpoints. Later-round Sonnet was unavailable, so default-model manual medium review was
used. Reports: `/tmp/15-review-kernel-code-r2.txt`, `/tmp/15-review-kernel-security-r2.txt`.

All code and security findings in this increment are closed. Captured logs in `lab-data/`
are completed-evidence transcription assigned to E and explicitly excluded from manual source
review; only extra EOF blank lines were removed from three captures for whitespace checks,
with original logs and artifact hashes preserved separately. The added records do not reopen
their own review. No production or test source changes follow the reviewed head.

## Incremental conformance after kernel gates

PASS

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| S1 Several attaches and limits | yes | yes | node.rs:232; runtime.rs:1107,1150; ublk.rs:2140: atomic reservations, claims/name admission, late entries and expired queued requests; conditional 6.8 outcome remains lab, pending. |
| S2 Device and generation identity | yes | yes | Prior devices.rs/runtime.rs/ublk.rs lifetime/generation/id coverage carries. devices/kernel_tests.rs:492: actual 6.8/7.0 failed sync/async ADD preserves identity; held synchronous DEL permits another ADD on both; async-deleted/open rdev stays distinct on 7.0 (259:0/259:1). Full admitted-node held-fd/registry qualification lab, pending. |
| S3 Engine thread and deadlines | yes | yes | runtime.rs:833,863,1771,1864,1887,1929,1943,1967 at new head: coherent wait/decision-time/flush/route snapshot under Core, blocking gate outside, post-staging gather capture, eight expiry/in-flight/postcompletion cases, independent 100 ms real-wake and launch bounds; old-capture and omitted-real-wake controls fail. Prior worker/contention/async coverage carries; physical busy-volume qualification lab, pending. |
| S4 Queue submission and fast reads | yes | yes | ublk.rs:627,2476,2508,2605,2721; runtime.rs:1415,1533: queue submissions, unchanged admission/completion permits and routed remote/local read order; S12 cost lab, pending. |
| S5 Volume isolation | yes | yes | runtime.rs:1253,1339,1971,2191,2313; ublk.rs:2320: isolated detach/stopping/failure generations, pool diagnostics, ordinary disconnected ISR control and exit-before-delete; real queue/fault/deposition qualification lab, pending. |
| S6 Shared durable store | yes | yes | runtime.rs:1533,2087,2128; store/tests/async_commit.rs: shared groups and held/pipelined ownership; actual terminal store fault fails both targets while completed success stays complete. |
| S7 Incremental permanent deletion | yes | yes | runtime.rs:2368; store/tests/store_behavior.rs:311; repl/src/sim/permanent_delete.rs:93: inter-turn I/O/lease progress, 16,384 chunks/64 commits, MAX recovery fencing and caught omitted guard; 4 TiB/50 s physical timing lab, pending. |
| S8 Control socket | yes | yes | control.rs:102; runtime.rs:1185,1887; control/csi/dataplane_test.go:269,355: legacy response shapes, list/status, strict revision-5 identity and conditional detach; landed signed HANDOFF grammar preserved. |
| S9 CSI identity and limits | yes | yes | Prior device.go:97,127; device_test.go:193,246,338; dataplane_test.go:242,305 coverage carries. device_linux_test.go:146,264,362: corrected 20/20 native kernel comparisons, expected refusal codes, syscall/repeated-info reachability, closed pins and unconditional zero-detach effects; three comparator omissions and omitted-recorder control fail. Fake sysfs/path mapping/mount context; ublk lifetime, actual mounts and raw-restart matrix lab, pending. |
| S10 Crash/restart and owned cleanup | yes | yes | Prior trusted records/flock/startup coverage carries. devices/kernel_tests.rs:647: actual 6.8/7.0 production cleanup removes matching-dead and absent/failed-add records, preserves live/mismatched/unrecorded/recovery devices, retains held sync record at 5 s then removes it; rebuilt del CLI passes sync 6.8/async 7.0. :316,341,395: actual Target Drop unwind regression covers Err/panicked workers and explicit-stop assertion; old-Drop control fails. Full node/plugin restart qualification lab, pending. |
| S11 Signed claims and durable per-volume epochs | yes | yes | control.rs:102; epochs.rs:143,330,392,397,426,431,504,618; repl/src/sim/tests.rs:1919,1930: both startup parent barriers, Marked-before-Hello, failed-mark teardown, per-volume recovery and caught volatile-mark mutation without weakening nonce. |
| S12 Physical A/B performance bounds | yes | lab, pending | scripts/lab-bench-ab.sh; scripts/tools/measurement-reports-test.py and bench-ab-failures-test.sh: pinned A/B/raw harness, spread/bounds and fail-closed controls implemented/tested; no physical performance result or accepted inconclusive job. |
| S13 Existing safety and protocol contracts | yes | yes | Prior safety/protocol/sanitizer/model evidence carries. vendor/libublk/src/ctrl.rs:1508,1730,3054,3089: ENODEV-only sync/async info fallback preservation, two pure compatibility matrices pass; EOPNOTSUPP/EINVAL/ENOENT fallback and ADD semantics retained. Root make lint test race hygiene contracts passes at 83221d4; final pinned IO 7 lib/84 binary/1 integration (4 ignored), Clippy/fmt pass after fixture-only teardown fix. No authority, clock, unsafe, dependency-version, wire, model or format change. |

Contract drift: none. This exact increment adds cfg(test) wiring and devices/kernel_tests.rs, and the third narrow logical patch to pinned libublk 0.4.8 plus matching patch/provenance/checker documentation. The production change preserves typed ENODEV for GET_DEV_INFO[2] through the shared legacy retry and both sync/async outer info-query fallback paths. Production absent() remains ENODEV-only (devices.rs:263); record grammar and deletion eligibility do not change. Actual held-DEL tracing shows GET_INFO2 ENOENT followed by GET_INFO success, so ENOENT still falls back. EOPNOTSUPP, EINVAL and unrelated ADD_DEV behavior remain unchanged. No API/proto/generated API, socket grammar, frames, on-disk records, CLI flags/output, defaults, epochs, replication, clock or dependency-version contract changes. The test teardown change adds no production rule or unsafe code.

ADR conformance: consistent. Prior ADR assessment carries; no ADR-file or authority change. Accepted ADR 0003's supported pre-6.9 synchronous deletion is exercised on actual 6.8; 7.0 exercises asynchronous deletion. Accepted ADR 0020 remains binding: missing qualified clock contracts refuse admission, KVM guests remain excluded, and standalone kernel-control results supply no clock or hardware attestation. ADR 0007 remains Proposed; #74/#75 second-to-land obligations carry.

Scope drift: none. Exact prior-to-candidate delta contains the devices.rs test declaration, new devices/kernel_tests.rs, the five vendor compatibility/provenance files, and documentation/evidence only. B1/B2/E assignments in review-scope.json cover these paths. A/C/D/W source deltas remain empty. E's later checkpoint-to-candidate changes are completed-result transcription, six captured logs, and their manifest assignment/exclusion; the reviewed reproduction procedure is unchanged. No source follows the final completed B1/B2 checkpoints. Coverage gaps: none in this increment.

Docs: done. design.md/decisions.md and vendor README describe the third logical compatibility fix and preserve ENOENT fallback. lab-gates-2026-12-03.md, report.md, docs/lab.md and docs/followups.md distinguish actual standalone 6.8/7.0 kernel-control/production cleanup/CLI results from pending admitted-node, storage and performance qualification. Six captured logs are assigned to E. Byte comparisons confirm linux-6.8-kernel.log, linux-7.0-kernel.log and teardown-old-drop-control.log match their originals exactly; before-fix-linux-6.8.log, original-query-cqes.log and vendor-compatibility.log each remove only one EOF blank line, as explicitly recorded. Original /tmp logs and frozen hashes remain available. No additional execution is implied by those captures.

Open review findings: none. Both round-1 focuses close LAB15-ABSENT-01 at 83221d47e5cca7b3f78bffd7446eb7488c5f609a. Code round 1's Medium LAB15-CODE-01 is closed by both round-2 focuses at 1f13908bd499688dff03fba250ce29ad933b161d, with no new Low-or-worse findings or Nits. Reports: /tmp/15-review-kernel-code-r1.txt, /tmp/15-review-kernel-security-r1.txt, /tmp/15-review-kernel-code-r2.txt and /tmp/15-review-kernel-security-r2.txt. Earlier closed findings remain closed. Historical report entries remain their dated snapshots; the latest Kernel increment round-2 checkpoint is authoritative.

Immutable endpoints: issue base f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57; prior completed conformance head e3aced9b46aa0eecfa09cc977a90d525cb16a346; new candidate b2b2d6c176de4615c0144dbb01e952627d03d03b. Base, prior head and both new review checkpoints are ancestors of the candidate. Checkout equals the candidate. This canonical conformance-checker incremental rerun uses inherited-default/manual fallback because Sonnet is unavailable. Only S2, S10 and S13 are updated. The ten unaffected S1/S3-S9/S11-S12 rows above are copied VERBATIM from /tmp/15-conformance-lab-increment.txt; their evidence pointers retain their prior immutable-head meaning. No full issue, source, plan or aggregate code/security audit was restarted.

Affected evidence: committed lab-data/before-fix-linux-6.8.log preserves the pinned original failure, and original-query-cqes.log preserves the temporary native CQE diagnosis (supporting shell-default nightly): final deletion GET_INFO[2] ENODEV was overwritten by legacy EOPNOTSUPP; held synchronous DEL instead reports GET_INFO2 ENOENT then successful older GET_INFO. Final source has no diagnostic tracing. The two pure compatibility tests pass under pinned Rust 1.99, including retry payload retention and unchanged ADD behavior. Supplied provenance/checker and exact pristine-archive patch reconstruction pass. The current five vendor files and devices.rs match their frozen handback digests.

Validation evidence: root's make lint test race hygiene contracts passes at frozen 83221d47e5cca7b3f78bffd7446eb7488c5f609a (/tmp/flaminio-15-lab-final-checks.log). Only the reviewed fixture teardown changes after that baseline; final supplied pinned Rust 1.99 IO checks pass 7 library, 84 binary and 1 integration tests (4 ignored), focused Clippy, formatting and diff checks. Both Err-returning and panicked workers exercise the actual Target destructor during startup unwind and reach the outer cleanup marker; explicit stop still asserts worker failure. The temporary old-Drop control exits its child 86 on the second panic and makes its parent fail 101. Neither the old Drop nor the hook remains; earlier abort/core attempts are recorded honestly and are not suppression proof.

Final native evidence: /tmp/flaminio-15-kernel-teardown-local-native.log and /tmp/flaminio-15-kernel-teardown-rhythm-native.log (committed as lab-data/linux-6.8-kernel.log and linux-7.0-kernel.log) record 2/2 ignored tests passing on Linux 6.8.0-138 in 10.34 s and Linux 7.0.0-43 in 10.50 s. They establish the S2/S10 kernel-control and cleanup/CLI subsets listed above, using only owned memory-backed devices. Both logs show empty final kernel/private-metadata inventories, exact host metadata fingerprints preserved, and all owned resources/files removed. /tmp/flaminio-15-kernel-{local,rhythm}-module-restored-r2.json restores both stock modules to initially UNLOADED, no control node and no devices. The runs used a private mount namespace/private /run, not host mounts. Frozen handback: /tmp/flaminio-15-kernel-teardown-handback.txt plus /tmp/flaminio-15-kernel-teardown-sha256.json; all nine final source/artifact/log hashes independently match. Final test source ac865160a32d435e35aa0334799468c7de03246fc5062b72f6bffcb077a33da8; test binary 644c0c0976b99493b76bbe60d4013e8605e34bc5e556adc117257ed1c4cc0300; production CLI 763afbea9b5ef53decc662d19e9c8046eca5f872782f985b2bdea95015f3aeb9. Earlier vendor frozen handback and pristine-patch evidence remain /tmp/flaminio-15-kernel-absent-fix-handback.txt and /tmp/flaminio-15-kernel-absent-fix-sha256.txt.

Coverage checkpoints: B1 code/security complete CLEAR at 1f13908bd499688dff03fba250ce29ad933b161d after round 2's exact 83221d47e5cca7b3f78bffd7446eb7488c5f609a..1f13908bd499688dff03fba250ce29ad933b161d test-only delta. B2/E remain complete CLEAR at 83221d47e5cca7b3f78bffd7446eb7488c5f609a, reviewed from B2 base 842420b506c9abec0a8854d814218a4bb18c19c8 and E/B1 base 7bfbbb95bcb2c55992e048b61b2b652a54bc3dd8 over their selected paths. A carries 842420b506c9abec0a8854d814218a4bb18c19c8; C 75ca40d9a05cdfddec69c0e52c8486abcebb3d4a; D 278de5731a680cbbf2f5ce22c74872041d1474be; W 7878b537b4c4a0744db9dd0d7b19a78a646f5a15. Independent manifest-scoped diffs show every source checkpoint-to-candidate delta empty. Later E completed-evidence/manifest transcription does not reopen its own review.

Qualification status: PR #109 was USER-MERGED to main 1dfa9ae687f7a8b52b1a341594d839fb21ee65d9; its tree equals prior reviewed PR head 7dc1bdebe180266ada64a9393a2d5c46e202c191. This report does not retroactively label the merged PR draft. The user requested the remaining lab gates. Actual standalone kernel-control and production cleanup/CLI checks now pass, but full admitted-node held-fd/attach/registry isolation, queue-failure, raw CSI/plugin restart and mount lifecycle, concurrent replicated-volume/fault/deposition, 16,384-chunk/50 s physical deletion and S12 physical A/B gates remain BLOCKED on the still-unanswered qualified physical hosts/operator clock contracts/dedicated scratch-device details. Existing KVM hosts are excluded by ADR 0020. No contract, attestation, waiver or accepted inconclusive job is invented. Pending qualification alone is not FAIL. This PASS clears the requested conformance increment; it does not claim all lab gates passed or close #15.

Reviewer actions: source/evidence/checkpoint reads and read-only hash/byte comparisons only; no tests, live kernel actions, SSH, broad checks, repository edits, commits or subagents. The sole write is this requested /tmp report.

## S9 real HostMounter increment

A further test-only increment completes the independently executable named S9 negative/mount
evidence check with actual ublk devices, sysfs, stat/ioctl and mount tables. Go parent/controller
and separately namespaced mount child coordinate with a bounded ignored Rust memory-target
bridge. No production, vendor, dependency, authority or clock code changes.

All eight cases pass on Linux 6.8 and 7.0: wrong diskseq, changed second generation, foreign
volume, newer same-volume instance, stopping state, real foreign filesystem and block mounts,
and an existing own block-bind positive calibration. Foreign mount evidence/sentinels remain;
each pin closes, and HostMounter performs zero probe/format/mount/bind/unmount/detach actions.
The exact eight cases also pass under Go race instrumentation on Linux 6.8. Captured logs and
scope are in the [lab record](lab-gates-2026-12-03.md).

Focused Go CSI package/race/vet and pinned Rust IO package/Clippy/fmt checks pass. The Rust
package has 7 library, 84 binary and one CLI test passing, with five ignored tests including
the explicit controller entry. Default/non-root/controller guards refuse accidental execution
before device setup. Frozen hashes match `/tmp/flaminio-15-csi-real-mount-sha256.txt`.
All devices, children, workers and remote scratch are gone; host fingerprints are identical
and both stock drivers are restored to the initial unloaded state after the final race run.

This increment now awaits fresh code/security review of only B1's bridge delta, D's new test
delta and E's changed rerun instructions. Prior B1/B2/D/E and A/C/W coverage remains at its
completed checkpoints until those new deltas are reviewed. Existing reviewed source and
captured completed results are carried without another full audit. Full admitted-node,
raw-block restart, replicated-I/O and performance gates remain blocked on deployment inputs.

### S9 real mount increment, review round 1

Fresh independent code and security reviewers completed the new S9 increment at
`d6d00ad8dc4bc67786c04ae329beedbcf6c23a35`; both are **CLEAR**, with no Low-or-worse findings
or Nits. Manual high review was used because the built-in skills are unavailable.

| Part | Completed base → head, both focuses | Covered new delta |
|---|---|---|
| D | `278de5731a680cbbf2f5ce22c74872041d1474be` → `d6d00ad8dc4bc67786c04ae329beedbcf6c23a35` | `control/csi/device_linux_test.go` |
| B1 | `1f13908bd499688dff03fba250ce29ad933b161d` → `d6d00ad8dc4bc67786c04ae329beedbcf6c23a35` | `devices/kernel_tests.rs` bridge |
| E | `83221d47e5cca7b3f78bffd7446eb7488c5f609a` → `d6d00ad8dc4bc67786c04ae329beedbcf6c23a35` | new S9 rerun recipe, exact native filters, lab/followups status and manifest |

These advance the separate D/B1/E code/security checkpoints to the reviewed head. B2 remains
CLEAR at `83221d47e5cca7b3f78bffd7446eb7488c5f609a`, and A/C/W retain their completed coverage.
All prior findings remain closed. Completed evidence transcriptions were carried; the new
root namespace/environment instructions were explicitly reviewed. Reports:
`/tmp/15-review-csi-mount-code-r1.txt`, `/tmp/15-review-csi-mount-security-r1.txt`.
No production or test source changes follow the reviewed head.

## Incremental conformance after real CSI mount evidence

PASS

| Rule | Implemented | Tested | Evidence |
|---|---|---|---|
| S1 Several attaches and limits | yes | yes | node.rs:232; runtime.rs:1107,1150; ublk.rs:2140: atomic reservations, claims/name admission, late entries and expired queued requests; conditional 6.8 outcome remains lab, pending. |
| S2 Device and generation identity | yes | yes | Prior devices.rs/runtime.rs/ublk.rs lifetime/generation/id coverage carries. devices/kernel_tests.rs:492: actual 6.8/7.0 failed sync/async ADD preserves identity; held synchronous DEL permits another ADD on both; async-deleted/open rdev stays distinct on 7.0 (259:0/259:1). Full admitted-node held-fd/registry qualification lab, pending. |
| S3 Engine thread and deadlines | yes | yes | runtime.rs:833,863,1771,1864,1887,1929,1943,1967 at new head: coherent wait/decision-time/flush/route snapshot under Core, blocking gate outside, post-staging gather capture, eight expiry/in-flight/postcompletion cases, independent 100 ms real-wake and launch bounds; old-capture and omitted-real-wake controls fail. Prior worker/contention/async coverage carries; physical busy-volume qualification lab, pending. |
| S4 Queue submission and fast reads | yes | yes | ublk.rs:627,2476,2508,2605,2721; runtime.rs:1415,1533: queue submissions, unchanged admission/completion permits and routed remote/local read order; S12 cost lab, pending. |
| S5 Volume isolation | yes | yes | runtime.rs:1253,1339,1971,2191,2313; ublk.rs:2320: isolated detach/stopping/failure generations, pool diagnostics, ordinary disconnected ISR control and exit-before-delete; real queue/fault/deposition qualification lab, pending. |
| S6 Shared durable store | yes | yes | runtime.rs:1533,2087,2128; store/tests/async_commit.rs: shared groups and held/pipelined ownership; actual terminal store fault fails both targets while completed success stays complete. |
| S7 Incremental permanent deletion | yes | yes | runtime.rs:2368; store/tests/store_behavior.rs:311; repl/src/sim/permanent_delete.rs:93: inter-turn I/O/lease progress, 16,384 chunks/64 commits, MAX recovery fencing and caught omitted guard; 4 TiB/50 s physical timing lab, pending. |
| S8 Control socket | yes | yes | control.rs:102; runtime.rs:1185,1887; control/csi/dataplane_test.go:269,355: legacy response shapes, list/status, strict revision-5 identity and conditional detach; landed signed HANDOFF grammar preserved. |
| S9 CSI identity and limits | yes | yes | Prior identity/limits and native 20-case comparison/omission controls carry. device_linux_test.go:390,597,689 and devices/kernel_tests.rs:345: actual ublk/sysfs/lstat-open-fstat-BLKGETDISKSEQ/mountinfo gate passes 8/8 on Linux 6.8 and 7.0 and in a live 6.8 Go race binary. Exact state/error codes, balanced pins, foreign tmpfs/block preservation, own-block OK calibration and zero lifecycle/detach effects pass. Device-info lifetime changes are fake replies; actual path reuse and raw CSI/plugin restart lab, pending. |
| S10 Crash/restart and owned cleanup | yes | yes | Prior trusted records/flock/startup coverage carries. devices/kernel_tests.rs:647: actual 6.8/7.0 production cleanup removes matching-dead and absent/failed-add records, preserves live/mismatched/unrecorded/recovery devices, retains held sync record at 5 s then removes it; rebuilt del CLI passes sync 6.8/async 7.0. :316,341,395: actual Target Drop unwind regression covers Err/panicked workers and explicit-stop assertion; old-Drop control fails. Full node/plugin restart qualification lab, pending. |
| S11 Signed claims and durable per-volume epochs | yes | yes | control.rs:102; epochs.rs:143,330,392,397,426,431,504,618; repl/src/sim/tests.rs:1919,1930: both startup parent barriers, Marked-before-Hello, failed-mark teardown, per-volume recovery and caught volatile-mark mutation without weakening nonce. |
| S12 Physical A/B performance bounds | yes | lab, pending | scripts/lab-bench-ab.sh; scripts/tools/measurement-reports-test.py and bench-ab-failures-test.sh: pinned A/B/raw harness, spread/bounds and fail-closed controls implemented/tested; no physical performance result or accepted inconclusive job. |
| S13 Existing safety and protocol contracts | yes | yes | Prior safety/protocol/vendor-compatibility/sanitizer/model evidence carries. New delta is only Go Linux tests and an ignored Rust controller bridge. Supplied Go CSI package/race/vet and pinned Rust IO 7 lib/84 binary/1 CLI (5 ignored), Clippy/fmt/diff pass; actual race-instrumented 8/8 mount gate passes with default bounds. Root mandatory checks at 83221d4 and prior PR #110 CI carry for unaffected source. No production, vendor, dependency, runtime, clock, authority, unsafe, wire, model or format change. |

Contract drift: none. Exact prior-to-candidate source delta is 442 added Go test lines in control/csi/device_linux_test.go and 46 added Rust test lines in devices/kernel_tests.rs. The new named gate checks S9's existing identity/state/error and foreign-mount preservation rules using production HostMounter device and mount collectors. Its device-info replies deliberately supply wrong diskseq, changed generation, foreign/newer volume lifetime or stopping state; those are test inputs, not new runtime contracts or actual path reuse. The bounded PID/id/path/rdev/diskseq and STOP/EOF protocol exists only between opted-in test processes. There is no production, vendor, dependency, API/proto/generated API, control-socket grammar, wire, format, CLI, default, replication, epoch, clock, authority or unsafe change. The earlier narrow ENODEV compatibility fix and its original unsupported/ENOENT fallback behavior carry unchanged.

ADR conformance: consistent. All earlier ADR findings carry; no ADR-file change or proposed decision is introduced. Actual 6.8/7.0 standalone observations do not qualify physical clocks or admit a replicated node. Accepted ADR 0020 continues to exclude the unqualified KVM deployment and require the operator's qualified clock/deployment inputs. ADR 0003's kernel compatibility remains unchanged; ADR 0007 remains Proposed and prior #74/#75 obligations carry.

Scope drift: none. The only source additions are D's Go test and B1's ignored Rust controller bridge. E covers the new lab section, reviewed root/environment/private-namespace recipe, exact named filters for the two original kernel gates, docs/lab.md, docs/followups.md, manifest assignments and three completed capture files. No design or decisions amendment is required for test coverage of the existing S9 contract. Every source checkpoint-to-candidate delta is empty. E's only later delta is the completed review transcription in report.md; it does not recursively reopen its review. Coverage gaps: none for this increment.

Docs: done. lab-gates-2026-12-03.md records the actual eight-case matrix, real rdev/mountinfo distinction, live race run, exact artifacts, preservation/restoration and explicit remaining limitations. The Go reproduction uses a clean environment and private /run; the Rust controller opt-in is set only by its Go parent. Original kernel reproduction now selects the two exact known tests rather than a broad ignored-test filter that would invoke the interactive bridge. Lab/followups status remains aligned with partial standalone qualification. The three committed csi-mount-linux-6.8.log, csi-mount-linux-7.0.log and csi-mount-linux-6.8-race.log captures are completed evidence. Read-only comparison confirms every nonblank diagnostic/result line equals its original; only whitespace padding differs, as explicitly recorded. Exact originals and frozen hashes remain under /tmp.

Open review findings: none. Fresh code and security round 1 are both complete CLEAR at d6d00ad8dc4bc67786c04ae329beedbcf6c23a35, with no Low-or-worse findings or Nits. Reports: /tmp/15-review-csi-mount-code-r1.txt and /tmp/15-review-csi-mount-security-r1.txt. They cover the new source, operator recipe and exact native filters. LAB15-ABSENT-01 and LAB15-CODE-01 remain closed; unchanged vendor/harness and prior comparison controls were not re-audited. The latest S9 real mount increment round-1 checkpoint in report.md supersedes its earlier awaiting-review snapshot.

Immutable endpoints: issue base f9081aa9f1c7a84717b3ee1db5e4b838f11aaf57; prior completed conformance head b2b2d6c176de4615c0144dbb01e952627d03d03b; new frozen candidate 01a5a70e3eaa3e769f7b46256bb1741e602e9b4d. Issue base, prior head and completed review head d6d00ad8dc4bc67786c04ae329beedbcf6c23a35 are ancestors of the candidate; inspected checkout equals the candidate. Fresh canonical conformance-checker instructions applied with inherited-default/manual fallback because Sonnet is unavailable. Only S9 and S13 are updated. The eleven unaffected S1-S8/S10-S12 rows above are copied VERBATIM from /tmp/15-conformance-kernel-increment.txt; their line pointers retain their prior immutable-head meaning. No full issue, plan, source or aggregate code/security audit was restarted.

Affected evidence: /tmp/flaminio-15-csi-real-mount-handback.txt and /tmp/flaminio-15-csi-real-mount-sha256.txt freeze source, binaries, runner and logs. All 13 listed digests independently match. Go source SHA-256 643577bcf280d4e8aa7755473918215ff4de56ab8e2dace29902e1b2613d8e45; Rust source a3809af1623637d84e5d51be22053fe81268ba15a000b9519bbc184fcf89e259. Go binary de675eae082c7ea44da50394ad3b7c32d579167340db72ac84c5336436c752ed; Go race binary f2f288c40ae80b0b4b4213eda811db516caea9871645060bb30f1162ec8d051d; Rust bridge binary 79cdc6c7df3e2e8670786a368948d40d85ec1efa3181628bc99caf0fe31aea48. Production CLI remains 763afbea9b5ef53decc662d19e9c8046eca5f872782f985b2bdea95015f3aeb9.

Actual native results: /tmp/flaminio-15-csi-real-mount-{local,rhythm,local-race}.log (the three committed S9 captures) show all eight cases pass on Linux 6.8.0-138 and 7.0.0-43, and the same eight pass under the actual Go race binary on local 6.8 without race reports or extended/default-bound changes. Wrong diskseq yields Internal with one device-info call; changed second generation, foreign volume and newer same-volume tuple yield Unavailable; stopping and existing foreign filesystem/block mounts yield FailedPrecondition; own existing block bind yields OK. Every case performs one real pin open/close, fstat and BLKGETDISKSEQ, leaves zero active pins, and reaches two info replies except wrong diskseq. HostMounter performs zero probe/format/mount/bind/unmount/detach effects; the deliberate fake Attach count is one. Real mountinfo bytes, the foreign tmpfs sentinel and the foreign raw bind's exact rdev remain unchanged. The own-bind acceptance calibrates the actual block collector rather than blanket refusal.

Fixture boundaries and cleanup: Rust serves exactly two owned 4 MiB memory devices in an outer private /run namespace; Go mount cases run in a separate exec child with CLONE_NEWNS, private propagation, 12-second test/15-second context bounds and Pdeathsig. The parent reaps that child before STOP/EOF permits Rust deletion, releasing foreign bind references first. Bounded announcements validate the actual helper PID and ordered ids 0/1 with canonical paths and distinct nonzero rdev/diskseq. Rust requires root/opt-in/private metadata plus its controller-only flag and a 20-second control bound. Mount setup/removal belongs to this private fixture; no physical format, replicated I/O or production mount lifecycle is claimed. Final logs show exact owned cleanup, empty inventories/metadata and identical outer host fingerprints. Remote three-file scratch removal is confirmed. /tmp/flaminio-15-csi-mount-{local,rhythm}-module-restored.json and /tmp/flaminio-15-csi-mount-local-race-module-restored.json record initially UNLOADED stock drivers restored, with no devices/control nodes. All children, workers, fds and owned scratch are reported gone.

Validation evidence: supplied focused checks use Go 1.27.4 and repository-pinned Rust 1.99 from dataplane/. Go CSI package/race/vet passes; Rust IO passes 7 library, 84 main and 1 CLI tests with five ignored, including the controller bridge; Clippy/fmt/gofmt/diff and runner checks pass. Default opt-in skip, non-root refusal and direct Rust controller refusal are recorded before device setup. Root's prior make lint test race hygiene contracts at 83221d47e5cca7b3f78bffd7446eb7488c5f609a (/tmp/flaminio-15-lab-final-checks.log), earlier safety validation, and root-supplied PR #110 CI run 47123518344 (all eight jobs successful) carry for unaffected source. Final publication CI is a separate later root check; it is not predeclared here. No tests or broad checks were rerun by this reviewer.

Coverage checkpoints: D/B1/E code and security advance to d6d00ad8dc4bc67786c04ae329beedbcf6c23a35. D's exact reviewed range is 278de5731a680cbbf2f5ce22c74872041d1474be..d6d00ad8dc4bc67786c04ae329beedbcf6c23a35 on control/csi/device_linux_test.go; B1's is 1f13908bd499688dff03fba250ce29ad933b161d..d6d00ad8dc4bc67786c04ae329beedbcf6c23a35 on devices/kernel_tests.rs; E's is 83221d47e5cca7b3f78bffd7446eb7488c5f609a..d6d00ad8dc4bc67786c04ae329beedbcf6c23a35 on the lab record/reproduction, lab guide, followups and manifest. B2 retains complete CLEAR at 83221d47e5cca7b3f78bffd7446eb7488c5f609a; A at 842420b506c9abec0a8854d814218a4bb18c19c8, C at 75ca40d9a05cdfddec69c0e52c8486abcebb3d4a and W at 7878b537b4c4a0744db9dd0d7b19a78a646f5a15. Independent manifest-scoped diffs show all source deltas empty through candidate; E has only report.md completed-review transcription after its checkpoint.

Qualification status: the user's latest request is to run lab tests so PR #110 is ready for review. The affected standalone kernel-control/production cleanup gates and named S9 negative/mount-evidence gate now pass, with no open conformance finding in this increment. This supports review readiness of the scoped change and does not claim global #15 completion. Full admitted-node/other-volume/held-registry isolation, queue-failure, raw CSI/plugin/pod restart and actual path reuse, replicated-volume/fault/deposition, 16,384-chunk/50-second physical deletion and S12 physical A/B gates remain BLOCKED on the still-unanswered qualified physical deployment/operator clock-contract/dedicated scratch-device details. KVM exclusion under ADR 0020 remains. No clock attestation, waiver or accepted inconclusive job is inferred; no production refactor or independent whole-gate qualification is substituted for those missing inputs. Pending qualification alone is not FAIL. Final publication/CI status remains separate from this conformance PASS, and #15 remains open.

Reviewer actions: source/evidence/checkpoint reads and read-only hash/byte comparisons only; no tests, live operations, SSH, broad checks, repository edits, commits or subagents. The sole write is this requested /tmp report.
