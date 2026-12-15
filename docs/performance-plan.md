# Performance plan: reads to 90% of raw, and a write benchmark that can be trusted

Two parts:
- **Reads:** close the gap on QD32 and 1M sequential reads, measured against the raw disk.
- **Writes:** measure them at all. Until now, write numbers have been unstable, so nothing was
  judged on them. First a method that compares like with like, then the work.

Both start with the same measurement rules (below), because a percentage of raw only means
something if both sides were measured the same way.

## Status (2026-11-04)

R0–R6 are done ([results](benchmarks/2026-10-10-reads-r1-r6.md)), and issue #9's QD1 work
([results](benchmarks/2026-10-29-reads-qd1-queues.md)). Measured on fl-b at 4 vCPUs, caches
dropped before every job, medians of 3 runs. Since 2026-10-29 raw reads a span of the volume's
size where its data is (rule 2); the cells marked * were measured before, against raw rotating
over 16 GiB regions at 0, 32 and 64 GiB. Every run passed fio's end-to-end check of the whole
volume, and every verify-mode run logged 0 checksum failures.

| Read job | Verify, start* | Zero copy, start* | **Zero copy now** | With 100 µs polling | Verify now* |
|---|---:|---:|---:|---:|---:|
| 4K random, QD1 | 82% | 83% | 85% | 88% | 82% |
| 4K random, QD32 | 74% | 88% | **98%** | 96%* | 87% |
| 1M sequential, QD8 | 51% | ≈ 100% | **100%** | 102%* | 58% |

**4 queues, one per vCPU** (zero copy): QD1 88%, and 90% with 100 µs polling; QD32 86%, as one
fio job then shares its CPU with its queue's thread; 1M 100%.

**Two fio jobs, 2 queues (R4)*:** 94% at QD32, against 90% with 1 queue.

**Goal:** QD32 and 1M meet it (≥ 90%). QD1 does not by default: 85%, 88% with polling or with
4 queues. It reaches 90% only with both, which costs a core. The rest is the ublk round trip;
next steps in issue #9's results.

**Decided:** zero copy for performance, the verify path for integrity runs. Polling
(`--poll-us`) and several queues (`--queues`) are per-node settings, off by default. One queue
per vCPU lowers QD1 latency, and costs a single submitter at QD32.

**Writes (2026-10-14):** W1–W2's harness is done, and comparison A (RF 1 against raw
O_DSYNC, steady state) is measured ([results](benchmarks/2026-10-14-writes-rf1.md)). 12
Flaminio runs, each followed by an integrity check: 0 errors, 0 checksum failures.

| Write job, O_DSYNC | Raw | Flaminio, RF 1 | Share |
|---|---:|---:|---:|
| 4K random, QD1 | 466 IOPS | 413 IOPS | **88%** |
| 4K random, QD32 | 8 823 IOPS | 10 245 IOPS | **116%** |
| 1M sequential, QD8 | 1 746 MiB/s | 591 MiB/s | 33% |
| 70/30 random, 4K QD32 | 24 255 IOPS | 8 820 IOPS | 36% |

**Not met:** 1M and the mixed job. Both are limited by synchronous commits on the ublk queue
thread, which block the next group and every read.

**After W4.1 (2026-10-17):** commits off the queue thread, with gathering
([results](benchmarks/2026-10-17-writes-rf1-w41.md)). 36 integrity checks: 0 errors, 0
checksum failures.

| Write job, O_DSYNC | Raw | Flaminio, RF 1 | Share |
|---|---:|---:|---:|
| 4K random, QD1 | 477 IOPS | 409 IOPS | **86%** |
| 4K random, QD32 | 8 344 IOPS | 10 236 IOPS | **123%** |
| 1M sequential, QD8 | 1 737 MiB/s (about 1 000 outside the drive's cache) | 541 MiB/s | 31% (about 53%) |
| 70/30 random, 4K QD32 | 24 010 IOPS | 26 534 IOPS | **111%** |

**Not met:** 1M. Its commits run strictly in turn, about 4 MiB each.

**RF 2, comparison B (2026-10-17):** same build ([results](benchmarks/2026-10-17-writes-rf2-w41.md)).
Network measured in the same campaign: 112 MB/s each way, round trip 1.5–2.0 ms. 36
integrity checks, all clean.

| Write job, O_DSYNC | RF 1 | RF 2 | RF 2 / RF 1 | RF 2 / raw |
|---|---:|---:|---:|---:|
| 4K random, QD1 | 409 IOPS | 386 IOPS | 94% | 83% |
| 4K random, QD32 | 10 236 IOPS | 9 458 IOPS | 92% | 115% |
| 70/30 random, 4K QD32 | 26 534 IOPS | 25 238 IOPS | 95% | 103% |
| 1M sequential, QD8 | 541 MiB/s | 106 MiB/s (the 1 GbE link) | 20% | 5% |

Replication costs 5–8% on small writes: the peer commits in parallel with the local
replica. At 1M, RF 2 runs at the link's speed, the plan's bound.

**After W4.2 (2026-10-19):** overlapped commits ([results](benchmarks/2026-10-19-writes-rf1-w42.md)).
36 integrity checks, all clean.

| Write job, O_DSYNC, RF 1 | Raw | W4.1 | **W4.2** | Share of raw |
|---|---:|---:|---:|---:|
| 4K random, QD1 | 463 IOPS | 409 | **396** | 86% |
| 4K random, QD32 | 7 927 IOPS | 10 236 | **9 847** | **124%** |
| 70/30 random, 4K QD32 | 23 686 IOPS | 26 534 | **26 317** | **111%** |
| 1M sequential, QD8 | 1 655–1 967 MiB/s (about 1 000 outside the drive's cache) | 541 | **701** | about 70% |

**Where writes stand against the plan's bound** (≥ 80% of raw O_DSYNC):
- **Met:** QD1, QD32 and the mixed job.
- **1M is at about 70%** of raw written outside the drive's cache. The flush, one per commit,
  limits it now.

**After W4.3 (2026-10-19):** zero-copy writes, commit `a64ef64`: one copy of a write's data in
user space, down from four ([results](benchmarks/2026-10-19-writes-rf1-w43.md)). A short
validation, one repetition: **not a full 3-repetition campaign.** Integrity clean: 4 runs, 12
checks (RF 1: 9, RF 2: 3), 0 errors, 0 checksum failures.

| Write job, O_DSYNC, RF 1 | Raw | W4.2 | **W4.3** | Share of raw |
|---|---:|---:|---:|---:|
| 4K random, QD32 | unsteady | 9 847 IOPS | **10 512** | – |
| 70/30 random, 4K QD32 | 23 634 IOPS | 26 317 | **27 112** | 114% |
| 1M sequential, QD8 | 1 653 MiB/s (about 1 000 outside the drive's cache) | 701 | **697** | 42% (about 70%) |
| 4K random, QD1, RF 2 | 469 IOPS | 386 (W4.1) | **386** | 82% |

Throughput is flat against W4.2, as expected: writes wait on the flush. The gain is CPU, about
10% less on the queue thread per unit of work (the commit's measurement).

**Pipelined commits / `--defer-taskrun` (2026-10-19–20):** not wins; both stay opt-in
([pipeline](benchmarks/2026-10-19-writes-rf1-pipeline.md),
[defer](benchmarks/2026-10-20-reads-qd1-defer.md)).

**After W4.4 (2026-10-20):** several ublk queues for writes
([results](benchmarks/2026-10-20-writes-queues.md)). Short validation, one repetition:
`QUEUES=2 NUMJOBS=2` vs `1×1` raised aggregate Flaminio 4K QD32 by ~19% (10 444 → 12 389)
and 1M by ~64% (676 → 1 108 MiB/s). Default remains one queue; use `--queues` with several
fio submitters. **Single-stream 1M is unchanged** (~70% of across-disk raw).

**After W4.5 (2026-10-21):** byte-targeted commit gather (`--commit-target-mib`)
([results](benchmarks/2026-10-21-writes-commit-target.md)). Short validation: 8 MiB floor
(with and without holding the staged group) did **not** move single-stream 1M off ~670–685
MiB/s; holding staged regresses it. Default stays off (`0`). The 1M gap remains one flush
per ~4 MiB of overlapped commit.

**After W4.6 (2026-10-21–23):** flush coalesce depth 2 (`--flush-coalesce 2`)
([results](benchmarks/2026-10-21-writes-flush-coalesce.md)). Sharing one `fdatasync` across
two overlapped commits **regressed** single-stream 1M (696 → 511 MiB/s). 4K QD32 stayed
~10.6k. Default stays off (`0`).

**After #10 (2026-11-04):** staged groups held by default, with an 8 MiB floor
([results](benchmarks/2026-10-29-writes-1m-floor.md)). Full campaign, 3 repetitions. 36
integrity checks, all clean.

| Write job, O_DSYNC, RF 1 | Raw | W4.2 | **#10** | Share of raw |
|---|---:|---:|---:|---:|
| 4K random, QD1 | 467 IOPS | 396 | **416** | **89%** |
| 4K random, QD32 | unsteady | 9 847 | **10 357** | – |
| 70/30 random, 4K QD32 | 23 834 IOPS | 26 317 | **25 963** | **108%** |
| 1M sequential, QD8 | 1 748 MiB/s (1 043–1 054 across the disk) | 701 | **935** | **89%** (91–93% interleaved) |

**Where writes stand against the plan's bound** (≥ 80% of raw O_DSYNC): **met.**
- **QD1, the mixed job and 1M** against raw. 1M is up 33% on W4.2: in the traced profile its
  commits carry 7.9 MiB, against raw's 7.6 per flush.
- **QD32:** raw did not reach steady state, so it is judged against W4.2 (124% of raw then):
  within 10%.

## 1. Where reads stood before (fl-b, NVMe, 2026-10-09)

| Read job | Flaminio (pod or node) | Raw | Share |
|---|---:|---:|---:|
| 4K random, QD1 | 12 681 IOPS | 13 854 | 91% |
| 4K random, QD32 | 178 000–184 000 IOPS | 266 507 | **67–69%** |
| 1M sequential, QD8 | 3 180–3 820 MiB/s | 6 277 | **51–61%** |

**Profile** (`perf -e cpu-clock`, system-wide, during each job). In both jobs one thread does
all the work: the ublk queue thread, at 85–88% of a CPU. The VM has 4 vCPUs.

- **1M sequential.** Per byte, the queue thread spends:
  - **about 44% on CRC32C verification** of every 4 KiB read (`crc32c` with SSE4.2,
    3 streams: about 8.5 GB/s per core here);
  - **about 35% in the kernel, copying** from our buffer into the request's pages
    (`_copy_from_iter`, page pinning), because ublk is not zero-copy yet;
  - about 20% on everything else.

  Checksums and the copy alone limit one thread to about 4 GB/s. **6 GB/s needs at least two
  threads, or less work per byte.**
- **4K random, QD32.** About **4.8 µs of CPU per read** on the queue thread, spread thin. No
  symbol takes more than 1.5%:
  - the async executor: a task and a channel per ublk tag, wakeups, queues;
  - allocations (`malloc` and `free`) and B-tree maps in the engine (ops, sub-ops, reads);
  - the target state machine's pump for every read;
  - interrupt and virtio exits.

  The MVP's path, without the replication engine, did about 3.9 µs (219k IOPS, 86%). **90% of
  raw needs at most 3.5 µs on one thread, or several threads.**

## 2. Measurement rules (reads and writes)

Every benchmark run, Flaminio's or the raw disk's, follows the same steps:

1. **Same state of the device.**
   - For reads: the measured range was written once, completely, before the run. A
     never-written block reads as zeros without touching flash (the store skips it, and the
     drive returns zeros for unmapped blocks), which inflates numbers.
   - For writes: the empty state of section 4.
2. **Same span.** The raw jobs cover a range of the same size as the Flaminio volume (16 GiB),
   not the whole 100 GiB disk. A drive's mapping-table cache makes larger spans slower, and the
   two sides must pay the same.
   - **Where, for reads** (since 2026-10-29, [issue #9](issues/9/design.md)): from where the
     volume's data starts on the node's disk. `bench-reads` traces a read of the whole volume to
     find the range its data is in, and stops if that range cannot stand for it: less than 90% or
     more than 110% of the volume read from the disk, or a range over 1.5 times its size plus
     one 1 GiB region.
   - **Why:** regions of a disk can read at different speeds. On fl-b, the regions at 32 and
     64 GiB took 37% longer per 4K read than the one at 0, while the volume's data was at
     0–21 GiB. Before, raw rotated over 0, 32 and 64 GiB.
   - **The raw span must have been written** (rule 1), as the volume's was.
   - The write rules (section 4) keep their own span.
3. **Caches cleared before every job**, in this order:
   1. `sync`;
   2. `echo 3 > /proc/sys/vm/drop_caches` in the guest;
   3. the same on the host (the data disks use `cache=none`, so this is a safeguard).

   Flaminio's in-memory chunk maps stay warm, as they would in production: they are metadata,
   not cached data. Flaminio keeps no data cache.
4. **Same CPU budget.** Both sides run in the same VM with the same vCPUs. The VM's vCPU count
   is recorded, and is the same for all runs compared.
5. **Interleaved repetitions:** at least 3, in the order raw, Flaminio, raw, Flaminio… The
   tables give the median and the spread. A job whose spread exceeds 10% is reported as
   unstable, not as a result.
6. **Recorded with every result:**
   - CPU per thread (`top -H`) and a `perf` profile of the Flaminio side;
   - the drive's temperature before and after (`smartctl`/`nvme smart-log` on the host). A run
     with thermal throttling is discarded.
7. **Results** are kept in `docs/benchmarks/data/`, as fio JSON, with the script that produced
   them.

**Step R0** (and W2 below) puts these rules into the lab's benchmark scripts. `make bench-pod`
and `make bench-raw` do not yet clear caches, match spans or repeat.

## 3. Reads: the plan

Goal: **4K QD32 and 1M sequential at 90% of raw or more** on fl-b, with QD1 kept at 90% or
more. Each step ends with the same benchmark, and the numbers go into this document.

| Step | What | Expected effect | Gate |
|---|---|---|---|
| R0 | **Harness:** the rules of section 2 in `bench-pod`/`bench-raw`; `perf` and `top -H` captured with every run | Trustworthy baselines | 3 interleaved runs with spread ≤ 10% |
| R1 | **Ceilings, by experiment** (debug switches, never shipped on): (a) verification off; (b) a local-read path that skips the engine, as in the MVP; (c) fio with 2 jobs on the raw disk | Shows how much each cost explains, before any rework | Numbers for each |
| R2 | **A lean per-I/O path on one queue:** one completion loop per queue instead of an async task per tag (no channels, no wakeups); pre-allocated slots instead of maps keyed by op id; no allocations per I/O; all completions handled, then one submission (fewer `io_uring_enter` calls and virtio exits) | QD32: from 4.8 µs toward 3 µs per read | 4K QD32 ≥ 85% of raw |
| R3 | **Local reads admitted without the state machine:** each chunk publishes, to the queue threads, its read lease's expiry, its phase, whether the local replica may serve, and its write locks. A read that passes these checks goes straight to the store. Anything else goes through the engine as today. This changes who decides, so it goes into the simulator first: the admission check modelled exactly, plus a mutation (admitting against a stale lease) that must be caught | Removes the target's pump from the hot path | Simulator passes and catches the mutation; then QD32 ≥ 90% |
| R4 | **Several ublk queues:** one queue thread per queue, each with its own ring and buffers, and reads admitted as in R3. The engine stays one thread, for writes and control. Item 5 of [follow-ups](followups.md) (several volumes per node) builds on this | 1M: checksums and copies spread over 2–3 cores | 1M ≥ 90% of raw; QD32 ≥ 90% |
| R5 | **Checksum cost:** keep verification on every read (it is how bit rot and misdirected writes are caught), but make it cheaper: verify the whole extent of an I/O in one call, with the widest CRC32C kernel the CPU has: `vpclmulqdq` folding, 256-bit with AVX2 on fl-b's Xeon E-2436 and 512-bit with AVX-512 on fl-a's Xeon 6527P, against today's 3-stream SSE4.2, chosen at run time | 1M: verification from about 44% of a core toward 20–25% | Measured with R1(a)'s switch |
| R6 | **Zero-copy reads** only if the integrity check stays. With ublk's auto buffer registration the data lands in the request's pages without passing through user space, so it cannot be verified there. Options: verify with a mapping of the request's pages (`UBLK_F_USER_COPY` reads them back: a copy again), or verify in the kernel (none exists). **This is a decision, not an optimisation**, made with R1's numbers: verification is part of Flaminio's integrity promise | Up to the 35% copy share, if a way keeps verification | Decision recorded in ARCHITECTURE |

**VM size.** fl-b has 4 vCPUs on a 12-core host. fio itself uses most of one at 266k IOPS.
Several queues need cores to run on, so R4 is measured both:
- at 4 vCPUs, as today;
- at 8 vCPUs, with the raw baseline remeasured at 8 too.

The 4-vCPU numbers stay the headline: a storage node should not need a large VM to read at
disk speed.

**Order:** R0 → R1 → R2 → R3 → R4 → R5. R6 waits for R1's numbers and a decision.

**Readonly raw block (#79; a measurement, not a gate).** A readonly raw-block publication reads
through a read-only ublk device of its own, served by the same daemon over the volume's live
attachment and the same engine ([plan](issues/79/readonly-block/)): one ublk layer, as the
writable device, not a device stacked on it. Readonly frontends always run in copy mode
(79-RB-9). To measure on a qualified node (follow-ups §18): fio 4K random reads at
QD1 and QD32, `--direct=1`, the same volume and data, through a readonly publication and through
a writable one, three interleaved runs each (section 2's rules); with the node started without
`--zero-copy`, so both are in copy mode, the two should match within the runs' spread. Nothing measured yet.

## 4. Writes: the plan

### Why write numbers have been unstable

An SSD's write speed depends on what happened to it before. Several layers matter in the lab,
and none of them is controlled today:

| Layer | Effect on writes |
|---|---|
| The drive's FTL | A drive with free, erased blocks (fresh, or just trimmed) writes fast. Once it must collect garbage to find free blocks, it slows down, sometimes by several times. Writes first land in an SLC cache that is fast until it fills. |
| The drive's DRAM and SLC caches | Short runs measure the caches, not the flash |
| The host's file layer | Each VM's data disk is a preallocated file on ext4. The first write to a preallocated range converts unwritten extents (journalled metadata), later writes do not. On fl-b's host the NVMe also holds the host's OS. fl-a, fl-c and fl-w share the SATA SSDs. |
| The guest | Page cache (bypassed with `O_DIRECT`), and the virtio disk's write cache (`cache=none` exposes a volatile write cache to the guest) |
| Flaminio's store | Its journal, checkpoints, and allocation state: a fresh store and an aged, fragmented one differ |
| Replication | The 1 GbE link (about 117 MB/s) bounds every RF 2 write in the lab, whatever the disks do |

### W0: a disk that can be reset (needs your decision)

To compare from an empty state, the reset must reach the flash. Through a file on ext4 it
does not. Options, best first:

1. **A dedicated device per data VM**, given to the VM whole (virtio-blk on the block device,
   or PCI passthrough of an NVMe). The guest's `blkdiscard` (or `nvme format`) then reaches the
   drive. It needs a spare disk, or space on one:
   - rhythm's volume group has no free space;
   - rhythm-backup's NVMe also holds its OS.
2. **A dedicated partition or LV** on the existing drives, if space can be freed on the hosts.
   That means shrinking a filesystem: offline, on the hosts' consoles.
3. **Keep file-backed disks, and reset every layer:**
   1. the guest discards the whole disk;
   2. QEMU (with `discard=unmap`) punches holes in the file;
   3. the host trims its filesystem;
   4. the file is preallocated again;
   5. then a fixed idle wait.

   Workable, but the host filesystem stays in the path, and the result is less clean. On fl-b's
   host the OS shares the drive.

Recommendation: **option 1 on rhythm-backup** (an NVMe added for the benchmark VM, or
passthrough of a spare one), and option 3 on rhythm until then. Every write result states which
option it was measured with.

### W1: the empty state, before every write run

The same procedure runs before every write job, for Flaminio and for the raw disk alike:

1. **Stop all I/O on the node:** stop its data plane, detach volumes, and check that nothing
   holds the disk.
2. **Discard the whole device**: `blkdiscard` (option 1 or 2), or the full reset of option 3.
   For NVMe, `nvme format --ses=0` where the drive supports it is equivalent.
3. **Idle for a fixed time** (5 minutes, to be confirmed by measurement): the drive finishes
   background garbage collection.
4. **Clear caches** (section 2, step 3) in the guest and on the host.
5. **Flaminio only:**
   - format the store (`flaminio-disk format`);
   - start the node;
   - create a fresh volume of the test size.

   For the raw disk there is nothing else to do.
6. **Check the state:**
   - the drive's temperature is in range;
   - for NVMe, `nvme smart-log` shows no ongoing operation;
   - its *Data Units Written* counter is recorded, to compute write amplification after.

### W2: what is measured

- **Two regimes, both reported:**
  - **Fresh** (right after W1). It shows the SLC cache and the best case. It is not a
    sustained number.
  - **Steady state** (SNIA PTS-style).
    1. Write the whole disk once, sequentially (then, for Flaminio, format the store and
       create the volume again).
       - Added on 2026-10-11: with option 3, the host's first write to each block after the
         reset costs 3–4× more, as its filesystem converts the preallocated, unwritten extents
         (145 against 460 MB/s for 1M writes at QD1; 2 891 against 10 830 IOPS at 4K QD32).
       - The raw side rewrites one span, but the store allocates data clusters over the whole
         disk with a rotating cursor, so without this step its steady state kept paying for
         first writes (1M writes at 7% of raw).
       - It also matches SNIA's whole-device preconditioning, and both sides do it.
    2. Precondition the test span: sequential 128 KiB writes, twice over.
    3. Idle for a fixed time (5 minutes), on both sides. Added on 2026-10-13: the drive works
       off the whole-disk write and the preconditioning only when idle.
       - Under load it stays in a slow mode for more than 20 minutes: 4K QD1 with O_DSYNC at
         about 275 IOPS against 460.
       - 5 minutes of idle restore it: every 20 s probe over the next 25 minutes gave 431–505
         IOPS.
       - Without this wait, runs switched between the two modes mid-run, at random, on both
         sides.
    4. Run the workload in 1-minute rounds until 5 rounds in a row stay within ±10% of their
       mean, with no trend.
    5. Report the steady-state window.

  Results are judged on steady state.
- **Same span, same free space:** 16 GiB on both sides, on a freshly discarded 100 GiB disk.
  The drive then has the same free space to collect garbage into, for Flaminio and for raw.
- **Same durability.** Flaminio acknowledges a write only once it is durable on every ISR
  member. The raw comparison is therefore `O_DIRECT` with `O_DSYNC` (the `-sync` jobs of
  `make bench-raw`). Plain `O_DIRECT` without sync is not durable behind the virtio write
  cache. It is reported only as a ceiling.
- **Jobs:**
  - 4K random write at QD1 (latency) and QD32;
  - 1M sequential write at QD8;
  - 70/30 random read/write at 4K QD32.

  Each runs long enough to write at least 3× the SLC cache: the size of that cache is measured
  first, as the point where a fresh sequential write slows down.
- **Write amplification**, two levels:
  - Flaminio's own: bytes the guest sent to the data disk (`/sys/block/vdb/stat`) per byte the
    client wrote. It covers journal, metadata and checksums.
  - The drive's: NAND or host writes from SMART, per byte the guest sent.
- **Repetitions:** 3, interleaved, each preceded by W1, as in section 2.

### W3: comparisons

| Comparison | What it isolates | Expected bound |
|---|---|---|
| **A. RF 1, local** (volume on the node's own disk, no replication) **against raw `O_DSYNC`** | The store's overhead: journal, group commit, checksums, metadata | ≥ 80% of raw sync at steady state, to be confirmed |
| **B. RF 2 against A, with the network measured** (`iperf3` and RTT in the same run) | Replication's overhead | Bandwidth: the link (about 117 MB/s in the lab). Latency: A plus one round trip |
| **C. RF 2 against raw `O_DSYNC` on fl-b with fl-a's disk** | Only as context | The lab's 1 GbE dominates: not a product number |

A and B are the numbers to judge. C needs a faster interconnect to mean anything (25 GbE or
more, phase 6).

### W4: write work, after the baseline

Only with trustworthy numbers from W1–W3, in order of the likely gain:
1. **Group commit:**
   - tune the batch size and wait;
   - measure the journal's share of device writes (W2's write amplification).

   *Done (2026-10-16):*
   - **Commits off the queue thread.** A commit's writes and flush stay in flight on a
     second ring while the queue thread serves reads and gathers the next group.
   - **Gathering.** After a commit, the next one waits up to 300 µs for the writes it
     acknowledged to come back.
   - **Results** (full campaign, [results](benchmarks/2026-10-17-writes-rf1-w41.md)): the
     70/30 mix from 36% to 111% of raw, 4K QD32 at 123%, 1M sequential unchanged (541 MiB/s:
     see W4.2).
2. **Overlapped commits: the next group's data written during the current flush.** Today one
   commit is in flight at a time: the next group's writes start only when the current flush
   has completed, so at 1M each commit pays its data (about 4 MiB), then its flush, in turn
   (541 MiB/s, about 53% of raw written outside the drive's cache).
   - **What overlaps:** the next group's redirect-on-write data goes to the device while the
     current flush runs. Its journal batch, and its own flush, still wait for the current
     flush to complete.
   - **Why it is safe:**
     - That data goes to clusters reserved for the group, which no durable batch references.
       Until the group's batch is durable, they read as free.
     - The batches stay durable one at a time, in order, so recovery's rule still holds: only
       the last batch can lack its data.
     - Small writes into mapped clusters are not written early. They overwrite live data, and
       go through the journal as today.
   - **Measure:** 1M sequential, against W4.1's result. Crash tests and the store's crash
     proptest cover an early data write whose batch never commits.

   *Done (2026-10-18), commits `104f7d2` and `0f6bd66`:*
   - **What is staged:** only writes that cover a whole cluster, whose data can go early.
     Staging small journaled writes gained nothing, and it bypassed gathering: 4K QD32 fell
     to 6 700 IOPS until they were left out.
   - **Other conditions:** a staged write touches no cluster of the commit in flight, and the
     metadata pool and the journal have room for it. Checkpoints wait while a group is
     staged.
   - **The device's flush:** the device submits a commit's flush once that commit's writes
     have completed. IOSQE_IO_DRAIN would also have held back the early writes queued after
     it.
   - **Tests:** a power cut at 4 points of a staging pipeline × 8 crash images keeps exactly
     the landed writes, and a pipeline that fills the journal stops staging and goes on.
   - **Short validation** (one repetition, settled):
     - 1M sequential at 689 MiB/s, against 541 with W4.1: about 69% of raw written across the
       disk.
     - 4K QD32 at 10 136 IOPS and the 70/30 mix at 25 760, as with W4.1.
     - 10 minutes of 1M: 590–720 MiB/s sustained, against 500–560.
   - **Full campaign** ([results](benchmarks/2026-10-19-writes-rf1-w42.md)): 1M sequential at
     701 MiB/s, up 30%; QD1, QD32 and the mixed job as with W4.1.
3. **Zero-copy writes** (performance item 1.3): the data goes from the request to the store
   and the network without a copy into a `Vec`.

   *Done (2026-10-19), commit `a64ef64`:*
   - **One copy instead of four** in user space: from the ublk staging slot into an aligned
     buffer shared as `bytes::Bytes`. The engine, the frames of every replica, the store and
     the device take slices of it.
   - **CPU:** about 10% less on the queue thread per unit of work (1M: 0.049 → 0.044% of a core
     per MiB/s). Throughput is expected unchanged, since writes are bound by the flush.
   - **Short validation** ([results](benchmarks/2026-10-19-writes-rf1-w43.md); one repetition,
     not a full campaign):
     - RF 1: 4K QD32 at 10 512 IOPS, the 70/30 mix at 27 112, 1M sequential at 697 MiB/s
       (W4.2: 9 847, 26 317, 701): flat.
     - RF 2, 4K QD1: 386 IOPS, as with W4.1.
     - 4 integrity runs, 12 checks: 0 errors, 0 checksum failures.

   **Pipelined commits (tried 2026-10-19):** up to 4 commits in flight
   ([results](benchmarks/2026-10-19-writes-rf1-pipeline.md)). Launch-every-stage: 1M at
   **548 MiB/s**. Gather-before-launch: **588 MiB/s**. Both below W4.3's 697; small writes
   flat; integrity clean. **Off by default** (`--pipelined-commits`); leave opt-in.
4. **Several queues for writes** (R4 brings them for reads).

   *Done (2026-10-20), short validation
   ([results](benchmarks/2026-10-20-writes-queues.md)):* `bench-writes` honors `QUEUES` /
   `NUMJOBS`. Two queues with two fio jobs raise aggregate 4K QD32 and 1M; default stays 1
   queue. Does not move single-job 1M.
5. **Larger commits / fewer flushes for 1M** (the remaining ~30% of across-disk raw). Disk
   write amp for 1M is already 1.00; the limit is one flush per ~4 MiB commit. Journal bypass
   for large aligned writes was listed here earlier; measured amp shows it would not close
   this hole.

   *Tried (2026-10-21), short validation
   ([results](benchmarks/2026-10-21-writes-commit-target.md)):* `--commit-target-mib` byte
   gather floor (and held staging). Flat or worse on 1M; **off by default**. A different
   commit shape is still needed for ≥ ~80% of across-disk raw.

   *Done (2026-11-04), issue #10 ([results](benchmarks/2026-10-29-writes-1m-floor.md)):*
   - **Why the floor fell short:** the returning writes waited unwritten, the queue waited
     for every copy, and the window ran out with 13–14 of 16 requests.
   - **Holding is on by default, with an 8 MiB floor.** A stageable write is staged with
     nothing in flight; a large write reaches the engine once its own data is copied in; a
     large-write wait holds while large writes are being copied in, up to 8 ms more.
   - **Traced profile:** commits carry 7.9 MiB, 1M at 102–114% of raw.
   - **Full campaign:** 1M at 935 MiB/s, up 33% from 701; 89–93% of raw written across the
     disk, measured interleaved. 4K QD1, 4K QD32 and the 70/30 mix within 10% of W4.2.
     Integrity clean.

## 5. Order, and what is needed

**#15 regression campaign (pending):** `make bench-ab A=REV B=REV` pins each archive/binary,
preflights the physical clock profile, runs reads before reset-disk writes, alternates build
order and compares median shares of raw. The accepted bounds are 3% for reads, 5% for writes,
plus the existing 1M-write floor; spread may require one additional repetition and an
inconclusive result. This harness has no physical measurements yet. Its kernel/fault and A/B
gates are tracked in the [#15 report](issues/15/report.md); authorization is required before
running the campaign or reformatting scratch disks.

1. **R0 and W2's harness** together: the same scripts serve both.
2. **R1:** a few hours, and it settles R6's question with numbers.
3. **W0: your decision** on the device layer, then W1.
4. **R2 → R3** (simulator first) **→ R4 → R5.**
5. **W3 baselines**, then W4.

**Decisions (2026-10-09):**
- **W0: option 3.** No spare disk exists on either server, and the hosts' filesystems are not
  to be touched. The data disks stay files, and every layer is reset before each write run.
- **R6: zero-copy for the numbers, and a separate integrity run.** Reads are benchmarked with
  zero copy (`--zero-copy`: no checksum verification on that path). A second run, on the
  verifying path, checks for corruption.
  - In both modes, fio rereads the whole volume and checks the checksum it wrote into every
    block, end to end.
  - In verifying mode, Flaminio's own checksum failures are also counted, and must be zero.
- **vCPUs: 4,** for Flaminio and for the raw baseline alike. 8 is not used for now.
