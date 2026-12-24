# Issue #16: implementation units

The three share no file and are built side by side against the design's Contracts.
[decisions.md](decisions.md), "Settled before implementation", wins over the design where they differ. Every unit
brings its own tests.

| Unit | What | Files | Rules | State |
|---|---|---|---|---|
| 1 | Go: the watched pair, the `meta` check, its users, the CA tool's lives | `pkg/pki`, `meta/cmd/flaminio-meta`, `meta/service` and `meta/kv` tests, `control/csi/*.go`, `control/cmd` | S1–S8, S11, S15 | done |
| 2 | Rust: the watched pair, the metadata client's connector, the node | `dataplane` | S1–S8, S15 | done |
| 3 | Scripts and manifests: installing, the lab's renewal, the lab check (written, not run), documents | `scripts`, `deploy`, `Makefile`, `docs` | S9–S14 | done |
