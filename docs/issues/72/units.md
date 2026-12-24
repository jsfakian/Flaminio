# Issue #72 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design.

| Unit | Scope | Needs |
|---|---|---|
| A | `api/proto`, `api/gen`; `meta/domain`: ledger, budget, room, report validity, volume charge, `Place` with room, `ErrCapacity`; their tests | — |
| B | `meta/service`: report and `ListNodes`, registration's ledger, create, settlement of claims, move, replacement, the two confirmations, authorization; tests | A |
| C | `meta/service/capacity_init.go`, `meta/cmd/flaminio-meta`: S6 and the CLI; tests | B |
| D | `flaminio-metaclient/src/pb.rs`, `flaminio-node/src/engine.rs`, interop: the report; tests | A (proto) |
| E | `scripts/lab.sh`, `Makefile`, `scripts/dev/meta-interop.sh`, `control/` tests, docs | B, C |
