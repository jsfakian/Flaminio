# Issue #47 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design.

| Unit | Scope | Needs |
|---|---|---|
| A | `flaminio-repl`: `latency.rs`, the target (samples, windows, preference, fast reads, event, `Target::latency`), the simulator (slow local replica, gray campaign, counts, source check, injected bug); unit tests | — |
| B | `flaminio-node` and `flaminio-io`: the `latency` field of `EngineConfig`, the daemon's defaults, the log line; engine tests | A |
| L | `scripts/guest/chaos.sh`, `scripts/checks/gray-failure.sh`, `scripts/tools/gray-failure-test.sh`, Makefile, `docs/lab.md`, ARCHITECTURE §7.2 and §11.3, followups | the log line's form, below |

The log line (B writes it, L reads it), one line for each change:

```text
flaminio-node: VOLUME: latency of NODE at epoch E: slow for at least H windows: samples N, behind M, late L us, median (estimate) A us, others B us
flaminio-node: VOLUME: latency of NODE at epoch E: not slow: samples N, behind M, late L us, median (estimate) A us, others B us
flaminio-node: VOLUME: latency of NODE at epoch E: not slow (unjudged_lapse): samples N, behind M, late L us, median (estimate) A us, others B us
```

A figure without a sample is `-`.
