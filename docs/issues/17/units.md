# Issue #17: implementation units

In order; each builds on the ones before. [decisions.md](decisions.md), "Settled before implementation", wins
over the design where they differ. Every unit brings its own tests.

| Unit | What | Files | Rules | State |
|---|---|---|---|---|
| 1 | The mark and the transitions: Rust model, vectors, Go domain | `flaminio-repl/src/meta.rs`, its vector examples, `meta/domain`, `meta/testdata` | S1–S6, S8, S11 | done |
| 2 | The service: contracts, five calls, callers, log, `unhold` and `maintain` | `api/proto`, `api/gen`, `meta/service`, `meta/cmd/flaminio-meta` | S1–S8, S11, S19 | done |
| 3 | The `Maintainer` and the simulator's checks and injected bugs | `flaminio-repl/src/maintenance.rs`, `src/sim` | invariant, S9–S14 | done |
| 4 | The CSI controller and node plugin | `control/csi` | S2, S12, S19 | done |
| 5 | The metadata client and the engine | `flaminio-metaclient`, `flaminio-node` | S4, S9–S14 | done |
| 6 | The node: registry entry, lifecycle, control socket, `--max-maintenance` | `flaminio-io` | S9, S11–S14 | done |
| 7 | The drain | `control/drain`, `meta/cmd/flaminio-meta` | S15–S18 | done |
| 8 | Lab check (written, not run), documents | `scripts`, `Makefile`, `docs` | S20 | open |
