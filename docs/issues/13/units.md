# Issue #13 — units

What is left to build: [decisions](decisions.md), "Settled before implementation (2026-12-24)", which wins over the
design. One implementer per unit; units 1 and 2 have disjoint files and may run together.

| Unit | What | Rules | State |
|---|---|---|---|
| 1 | Metadata service (Go): `ForgetNode` and its mark, `flaminio-meta forget`, the grant's `ROLE_NOT_HELD` row; the proto of both | S19, S9, S5's test | done |
| 2 | Core (`flaminio-repl`): `NotHeld` in the replica and the target, forgetting in the reference model, the simulator's checks and injected bugs, the vectors | S17, S18, S9, S19 | done |
| 3 | Node (`flaminio-net`, `flaminio-node`, `flaminio-metaclient`, `flaminio-io`): the frame, the lookups, the engine's adoption, `copies`; the test that replaces S10 | S8, S9, S10, S17, S18 | done |
| 4 | Lab and documents: `vol-confirm` goes, `node.sh copies`, `scripts/checks/releases.sh`, docs | S13, docs | done; every lab check owed |
