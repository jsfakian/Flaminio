# Review loops

The orchestrator's rules for the three loops: the **spec loop** (`issue-to-spec`), the
**design loop** (`spec-to-design`) and the **code loop** (`ship-spec`). Reviewers don't read
this file: their agent file and their brief carry what they need.

## Severity and when a loop ends

- **Critical:** data loss or corruption, a broken safety rule (fencing, durability,
  linearizability), an authorization or identity bypass.
- **High:** wrong behaviour in a realistic case, or a safety rule without its simulator check.
- **Medium:** wrong in an edge case; a rule without a test that fails without the change;
  contract or doc drift that would mislead.
- **Low:** a minor case where the plan or code is wrong or untested.
- **Nit:** clarity, naming, wording, style. Never blocks.

A round is **clear** when it reports nothing of Low or worse; the loop ends there. Every
Low-or-worse finding is fixed and another round follows; Nits are fixed when free.

- **Plan loops stop after round 3:** what is still open goes to the human gate that follows,
  listed with the plan.
- **The code loop stops after round 5** with findings open: don't ship; ask (ship-spec
  step 8).

## Incremental scope and checkpoints

Each loop keeps a review checkpoint in `docs/issues/<n>/report.md`, separately for each
focus and path partition: the base, exact head reviewed, covered paths, completion status
and open finding IDs. A completed review advances its checkpoint even when findings remain;
clearance and coverage are separate. An interrupted or partial review does not advance it.

- **First unreviewed increment:** freeze an exact head and review the issue delta once. The
  code base is the issue's recorded merge base; spec/design scope is the relevant new plan
  text. Exclude generated files (`api/gen`, `meta/testdata/*.jsonl`) from manual code review.
- **Every follow-up:** `git diff <checkpoint>..<head> -- <covered-paths>`. This includes fixes,
  new tests, later units, user feedback, CI/lab corrections and resumed work after clearance.
  A new turn, agent or pipeline invocation does not reset a checkpoint to main.
- **Parts and units:** carry completed coverage forward. Review only parts changed since
  their own checkpoint, and assign new files to a part before advancing coverage. Never
  aggregate already-reviewed units into another full-change audit at the end.
- **Context:** read unchanged callers/callees or plan sections only to resolve a contract
  affected by the delta. Do not re-audit them or reopen closed findings without new evidence
  from the delta. Disposition the prior open findings, then report new regressions.
- **No delta:** carry the prior result forward without another reviewer. Open findings stay
  open until a changed, reviewed fix resolves them.
- **Bookkeeping:** append completed review/check/conformance results and their checkpoints
  without recursively reviewing that record. This covers evidence transcription only;
  new behavior, contracts, accepted risks or operator instructions require a delta review.
- **Resume:** verify the recorded head is an ancestor of the new head. After rewritten history,
  recover equivalent reviewed coverage with `git range-diff`; record any coverage that cannot
  be recovered and review that gap explicitly, including integration with changed base
  contracts. Equivalent issue patches do not establish that changed callees remain compatible.
  Do not silently restart a full review.

A loop is clear only when all required focuses cover the implementation, tests and contract
changes and no Low-or-worse finding remains. Bookkeeping cites its completed evidence.
The report's checkpoint is the authority for the next brief.

## Rounds

- **Reviewers are new agents every round** (`plan-reviewer`, `code-reviewer`,
  `security-reviewer`), never `Explore` or plugin personas.
- **How many:** two per round (code and security focus) when the change touches a **safety
  path**: `flaminio-repl`, `flaminio-store`, `flaminio-format`,
  `flaminio-net`, `flaminio-uring`, `flaminio-io` (ublk), `meta/service`, `pkg/pki`,
  `pkg/captoken`. Otherwise one, with both focuses. The spec loop always has one.
- **Scope:** use the checkpoints above, including the first review of an unreviewed part.
  Freeze both endpoints; never brief a reviewer with a moving `HEAD` or an implicit base.
- **Models and effort:** round 1 the default model, with the built-in `code-review` skill at
  `high` effort on a change touching a safety path, `medium` otherwise. Later rounds
  `model: "sonnet"`, `effort: "medium"`; a `security-reviewer` on a safety-path change keeps
  the default model.
- **The brief** gives the issue number, checkout, loop/round, focus, exact base/head SHAs,
  covered paths, checkpoint/report location, prior open finding IDs, effort, and paths of
  `intent.md`, `spec.md`, `design.md` and `decisions.md`. The reviewer echoes the range and
  scope in its report. Don't paste documents the reviewer can read.

## Fixing a round

- **One commit per round's fix, before the next round** (messages: `docs/issues/README.md`),
  the body listing each finding and what changed. Stage only the files the agents reported,
  never `git add -A`.
- **Cut before adding:** prefer removing a rule or mechanism to guarding it.
- **Code fixes come with a regression test that fails without the fix,** and `make lint test`
  (plus `make sim` / `make contracts` where they apply) pass before the commit.
- **A fix that changes the plan's rules** updates `docs/issues/<n>/` in the same commit.
- **`decisions.md`** records each choice a fix settles, each accepted risk, and why a finding
  does not apply, with the finding that raised it. Don't argue with a finding inline.
- **Log each round** under `## Review rounds`: loop/round, base/head, focus/paths, prior finding
  dispositions, new findings by severity and what changed. Update each completed checkpoint;
  leave unchanged or incomplete parts' checkpoints intact.
- **From round 3,** tell the user in one line per round what is still open.

## Shared root causes

When one root cause shows up in several issues' reviews, fix it once, in an issue of its own
that the others depend on, instead of patching each.
