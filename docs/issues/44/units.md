# Issue #44: implementation units

The two share no file and are built side by side against the design's event and log line.
[decisions.md](decisions.md), "Settled before implementation", wins over the design where they differ. Every unit
brings its own tests.

| Unit | What | Files | Rules | State |
|---|---|---|---|---|
| 1 | The observer, the summary event, the simulator's checks, the log line | `flaminio-repl`, `flaminio-node` | S1–S6 | done |
| 2 | The lab check (written, not run), its offline test, documents | `scripts`, `Makefile`, `docs` | S7–S15 | done |
