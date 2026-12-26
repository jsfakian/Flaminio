# Issue #46 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design.

| Unit | Scope | Needs |
|---|---|---|
| A | `flaminio-store`: `scrub.rs` (cursor, ticket, watch, results), incarnations, marks and pins in `state.rs`, `bitmap.rs`, `store.rs`; unit and property tests, the two injected bugs. No fixture | — |
| B | `flaminio-node`: `scrub.rs` (driver, throttle, schedule, findings, counts), the engine's inputs, step and wake-up; tests with a held reader and a clock under test | A |
| C | `flaminio-uring` (`try_clone_fd`); `flaminio-io`: `scrub_io.rs`, the flags, the socket's `scrub` lines and status, `drive`; tests | B |
| L | The `lab-tools` fixture in the three crates, `fixture-feature-lint.sh`, `make test-fixture`, CI, `LAB_TOOLS=1`; tests | A, C, and the review of its boundary |
| S | `lab.sh` and Makefile commands, `scripts/guest/node.sh`, `scripts/checks/scrub.sh`, `scripts/guest/scrub-check.sh`, `scripts/tools/scrub-test.sh`; docs | C, L |
