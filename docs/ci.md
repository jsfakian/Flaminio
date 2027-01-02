# Continuous integration

Every check runs on GitHub-hosted runners, which are free for a public repository and start from
a clean machine each time. Every job is a `make` target, so a failure reproduces locally with the
same command.

## What runs when

| Workflow | When | Jobs (each one `make` target) |
|---|---|---|
| [CI](../.github/workflows/ci.yml) | every pull request and push to `main` | `lint`; Rust tests (`cargo test --locked`, then `test-fixture` and `fuzz-regressions`); `race`; `hygiene`; `contracts`; `sim`; `sanitize QUICK=1` |
| [Nightly](../.github/workflows/nightly.yml) | 01:00 UTC, and by hand | simulation of 200 000 seeds starting from a new one each day; `crash-test`; `race COUNT=20`; `sanitize`; `miri`; `hygiene` |
| [Fuzz](../.github/workflows/fuzz.yml) | Saturdays 02:00 UTC, and by hand | `fuzz`, 10 minutes per target; the corpus carries over between runs as an artifact; failing inputs are kept and reported (see [Fuzzing](#fuzzing)) |
| [Dependabot](../.github/dependabot.yml) | weekly | one pull request each for Cargo (the data plane, and the fuzz crate's own lockfile), Go modules and GitHub Actions |

What the targets check:

- **`lint`:** clippy with warnings as errors, rustfmt, `go vet`, gofmt, `buf lint`, shellcheck on
  every script, and actionlint on the workflows.
  Hermetic script checks cover multi-volume isolation, A/B ordering/adapters and measurement
  report validation without running lab workloads.
- **`test-fixture`:** the tests of the three crates that have the lab's corruption fixture (#46), built with
  it. `lint` has a clippy run with it too, and a check that no other build enables it.
- **`hygiene`:** cargo-deny (known vulnerabilities, unmaintained crates, licenses, duplicate
  versions, crate sources; policy in [`dataplane/deny.toml`](../dataplane/deny.toml) for the data
  plane, and in [`dataplane/fuzz/deny.toml`](../dataplane/fuzz/deny.toml), a copy with the
  libfuzzer-sys exception, for the fuzz crate's own lockfile), unused
  crates (cargo-machete), rustdoc with warnings as errors, staticcheck, govulncheck, and that
  `go.mod` and `go.sum` are tidy and verified. The pinned libublk source copy and its approved
  patches are checked by `dataplane/vendor/check-libublk.py` before dependency checks.
- **`race`:** every Go test under the race detector, in random order. Every Go test package checks
  at its end that no goroutine its tests started is still running (`goleak`, in its
  `main_test.go`).
- **`contracts`:** the generated protobuf code and metadata transition/initialization vectors
  match their sources; Go and Rust check the same geometry admission vectors; the fuzz crate's lockfile
  is current; the Rust metadata client works against the Go service over mutual TLS, including
  admitted maximum future-move views under the normal 4 MiB receive limit. `clock-interop`
  replays signed process-handoff fixtures through real mTLS metadata CAS/crypto and the Rust
  control/engine path with injected clocks and completion sinks; it does not qualify hardware.
  `history-lies` runs the chaos run's client on a device that lies, and its checker must name each lie (#49).
  `initialization-interop` checks actual Go-signed initialization tickets and purpose-2
  process handoffs against the Rust verifier using a temporary manifest removed on exit.
- **`sim`:** the replication-protocol simulator, 20 000 random runs, then every injected bug
  must be caught.
- **`sanitize`** (nightly toolchain): the tests of the crates with threads, io_uring or unsafe code
  (uring, store, node, net and io/frontend, including its clock/profile boundary) under
  AddressSanitizer, which also reports memory leaks, then ThreadSanitizer. With `QUICK=1`
  (pull requests), ThreadSanitizer skips the store's two long single-threaded tests
  (`power_loss_anywhere`, `a_power_cut_with_commits_in_flight_keeps_a_prefix_of_them`), where it
  can find nothing: about a minute instead of five. The sanitizers slow the tests down several
  times, so a test that counts commits or device writes must not depend on how fast it runs;
  the engine tests use `quiet()` timing, with no heartbeat or request
  timeout inside a test.
- **`miri`** (nightly toolchain): the unsafe code that runs without system calls, the aligned
  buffers of `flaminio-uring`, under Miri with strict provenance.
- **Store space:** `chunk_churn_leaves_no_space_behind` (in `cargo test`) creates, writes and
  deletes chunks round after round and requires every data cluster and metadata page back.

The lab VMs are not needed: the runners build and test the Linux-only code (io_uring) themselves.

## Fuzzing

Each target's harness is a function of the fuzz crate (`dataplane/fuzz/src/lib.rs`); the target
binary only calls it. `dataplane/fuzz/regressions/<target>/` holds every input that ever made a
target fail, committed (design: [docs/issues/4](issues/4/design.md)):

- **On every pull request,** `make fuzz-regressions` replays them on the stable toolchain. An
  input fails if its harness panics, aborts, or runs longer than 5 seconds (on a 2 MiB stack:
  stricter than the fuzzer, whose build is slower); the log names it. So does a file not named
  like a regression input (below): the fuzzer would load it too.
- **On every Fuzz run,** they are the fuzzer's second corpus directory, so it replays them first,
  with its memory and leak limits too, and a 10-second timeout per input.

**When a Fuzz run fails or is cancelled,** it opens an issue labelled `fuzz`, or comments on the
open one, saying whether it kept failing inputs or ended without any (a build or toolchain
failure, or a hang). It keeps
the inputs as the artifact `fuzz-artifacts-<attempt>` (90 days), which anyone with a GitHub
account can download. To fix one:

1. Copy the input into `dataplane/fuzz/regressions/<target>/`, keeping libFuzzer's name
   (`crash-<sha1>`, `timeout-…`, `oom-…`, `leak-…`). A `slow-unit-…` file is not a failure:
   leave it out.
2. See it fail: `make fuzz-regressions`. An out-of-memory or leak input passes there; reproduce
   it with `cargo +<nightly> fuzz run <target> <file>` in `dataplane/fuzz`, on Linux
   (LeakSanitizer does not run on macOS).
3. Fix the bug, see it pass, and commit the input with the fix.

A new target needs its harness in `lib.rs` (and its `TARGETS` table), its binary in
`fuzz_targets/` and `Cargo.toml` (with `required-features = ["fuzzing"]`), and
`regressions/<target>/empty`; the regression test fails until all are there. The binary's
`fuzz_target!` line is exactly `fuzz_target!(|data: &[u8]| flaminio_fuzz::<target>(data));`. A new decoder in
`metadata_pages` takes a free slot of its first byte (`selector % 8`), never renumbering the
others. A file in `regressions/` is `empty`, `seed-<what>`, or libFuzzer's name (`crash-<sha1>`,
`timeout-…`, `oom-…`, `leak-…`, `minimized-from-…`).

**A Dependabot pull request for `/dataplane`** that changes a dependency the fuzz crate shares
leaves `dataplane/fuzz/Cargo.lock` stale, and the contracts job fails. Update it on
that branch: `cd dataplane/fuzz && cargo update --workspace`, then commit and push.

**The corpus** is the artifact `fuzz-corpus` of the last Fuzz run on `main`, kept 90 days. A run
that finds none starts from the regression inputs.

## Runners

Every job runs on `ubuntu-24.04`. [`.github/actions/setup`](../.github/actions/setup/action.yml)
installs the pinned toolchains and tools and caches the downloads; a job asks for what it needs
beyond Go and stable Rust with `toolchain: nightly` or `toolchain: check-tools`.

**Pinned versions:** the Rust toolchain in `dataplane/rust-toolchain.toml`, the Go toolchain in
`go.mod`, the nightly and the Go check tools in the `Makefile`, and the cargo tools in
[`scripts/ci/toolchain.sh`](../scripts/ci/toolchain.sh).

**Security. Never register a self-hosted runner on this repository.** It is public: a pull request
from a fork can change the workflow files, so it can ask for any runner registered here, whatever
the workflows on `main` say, and run its code there. Workflow runs of outside contributors also
need a maintainer's approval (Settings → Actions → General).

## Lab checks

The checks that need the lab VMs do not run in CI. Run them by hand from a checkout on a machine
that reaches the lab ([docs/lab.md](lab.md)), with `SSH_IDENTITY` set to the key the VMs authorize
when it is not the default one (on centaur, `~/.ssh/id_rsa_mac`):

| Check | What it does |
|---|---|
| `scripts/lab.sh status all` | VM state. Changes nothing. |
| `scripts/checks/reconcile.sh` | follow-ups §2: restarts every replica of `vol1`, attaches it on fl-a, fails if the first read waits more than 5 s |
| `scripts/checks/resync.sh` | follow-ups §3: a 16 GiB volume with 4 GiB written moved from fl-a to fl-b, fails above 4.5 GiB moved, or if fl-a keeps a copy (#13; this last check has not run yet) |
| `scripts/checks/dirty-resync.sh` | [#44](lab.md#dirty-region-resync-44): what a resync moves after a node's absence, with the same target and with a replaced one; not run yet, and refused on the lab VMs (#83) |
| `scripts/checks/releases.sh` | [#13](lab.md#copies-that-moves-and-deletions-leave-13): the copies that moves and a deletion leave are deleted, and a volume created again reads zeros; not run yet, and refused on the lab VMs (#83) |
| `make rebuild-test` | [#45](lab.md#node-states-and-the-automatic-rebuild-45): the replicas of a failed node are replaced under verified writes; not run yet, and refused on the lab VMs (#83) |
| `make gray-failure-check` | [#47](lab.md#slow-replicas-gray-failure-47): with the link of a replica's node slow, the reads go to the other replica and come back once; not run yet, and refused on the lab VMs (#83) |
| `scripts/checks/pvc-loop.sh` | follow-ups §8: 100 PVC create/use/delete cycles, fails unless the stores end where they started |
| `make node-fault`, `make partition-test` | fault injection |
| `make chaos` | [#49](lab.md#phase-1-benchmark-and-chaos-run-step-8): random faults under a verified write load, each round ending with a crashed target and a verified failover; then the histories of four blocks are checked for lost writes and stale reads; not run yet in this form, and refused on the lab VMs (#83) |
| `scripts/lab.sh csi test` | the CSI driver on the lab's Kubernetes |

Every check but `status` takes the lab over (it restarts nodes, attaches and moves volumes). Run
one at a time, and none during a demo.
