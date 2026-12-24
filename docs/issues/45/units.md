# Issue #45 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design.

| Unit | Scope | Needs |
|---|---|---|
| A | `meta/kv` (`Renew`, `ErrLost`, the lease rule, `kvtest`); `api/proto`, `api/gen`; `meta/domain/node_state.go`; their tests | — |
| B | `meta/service`: heartbeat, listing, create, move, forget, `SetNodeState`, `SetRebuildPolicy`, authorization; the CLI's `fail-node`, `admit-node`, `forget`, `rebuild-policy`; S7 in `control/drain`; tests | A |
| C | `meta/service/rebuild_clock.go`: ownership, credit clock, Missing and timeout Failed, start and stop; tests | A, B |
| D | `control/rebuild` with the code shared with `control/drain`; the service's adapter; `rebuild-status`; tests | B, C |
| E | `flaminio-repl`: the states in `IdentityMetadata`, vectors and their Go replay, chaos, injected bug; the target tests of S13, S14; `flaminio-metaclient/src/pb.rs` | A |
| F | `scripts/checks/rebuild.sh`, `scripts/lab.sh`, `scripts/tools/`, `Makefile`; docs, ADR 0024 | B, D |
