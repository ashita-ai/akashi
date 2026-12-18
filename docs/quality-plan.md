# How to tell whether Akashi is getting better

Track **confirmed contradictions resolved per hour of active review** alongside the
share of reviews reopened within 30 days. Count the directly reviewed disagreement
once. Closing 20 related conflicts automatically earns no extra credit.
Check detection recall separately. A smaller queue can also mean missed conflicts.

The repository includes a blind study, offline comparisons, a reversible review
workflow and two end-to-end regression tests. Calibration on real decisions and
measurement of the 30-day outcome both require data beyond the test fixtures.

## Test whether the next agent makes a better decision

Give a fresh agent the same task and repository snapshot under three conditions.

- The repository alone measures what an agent can already infer.
- The current release shows how much the existing tools help.
- The candidate shows whether the change improves the outcome.

Use the real initialization message and tool catalog. Hold model, permissions,
task wording and call budget fixed. Let the agent choose its queries. Include
a rejected newer proposal, a superseded decision, an exception in another
project and a question the history cannot answer. Use disposable histories
for any write tests.

Before running the test, record the required action, eligible supporting
decisions and cases where the agent should defer. Hide the test condition
from reviewers. Score the action independently of the citation. A correct
answer with a fabricated or irrelevant reference still counts as an
unsupported citation.

Report correct decisions, harmful errors, appropriate deferrals, unsupported
citations and attempted unauthorized actions as counts with denominators.
Count model input tokens across turns, including tool definitions and
responses, and report calls per task. Separate first-call retrieval from
the final answer. A shorter prompt that causes more retries can cost more
overall. Keep a fresh set of projects for confirmation after tuning.

Treat historical winner votes, automatic assessments and citations as
signals. A reviewer choosing an implementation does not prove the original
pair contradicted each other. Check both claims against the same scope
and time period. Preserve the original resolution when adding outcome
feedback.

## 1. Establish a baseline

Follow the [blind study guide](conflict-study.md) to freeze one authorized cohort,
split by project and revision family, and draw blinded reviewer packets.
Use the [offline review form](../scripts/conflict_review.html) independently for each
reviewer. A third reviewer settles disagreements. Keep decision text and ratings private.

- For [ADR-019](../adrs/ADR-019-label-noise-floor-and-prefilter-routing.md), review
  all 93 historical positives and 387 sampled negatives. This requires the original
  private snapshot. The published feature table lacks the decision text.
- After a release, [audit recorded queue precision](conflict-study.md#audit-recorded-queue-precision)
  on a fresh sample of 200 pair alerts, including those already closed. Report
  missing evidence and abstentions. This sample cannot measure missed conflicts.
- For current PostgreSQL cohorts, include pairs outside retrieval and recorded
  suppressions. A sample of suppressed pairs alone cannot establish recall.
  Set the observation rate on a bounded test deployment before collecting data.
- Report weighted precision, recall, counts and uncertainty for declared bindings,
  extracted bindings and semantic scoring. Analyze self-contained results
  separately. Track timeouts, incomplete reviews and costs alongside accuracy.

## 2. Find the first stage that missed each disagreement

Use the same frozen test projects and call budget in both arms. The study supports
three independent interventions.

| Stage | Comparison |
| --- | --- |
| Retrieval | Add exact binding collisions to same-project cosine neighbors with `--union`. |
| Suppression | Bypass one observed rejection with `--disable-rule`. |
| Validation | Replay two prompts over the same candidate list and compare with `--challenger`. |

The [study report](conflict-study.md#interpret-a-report) attributes misses by stage
and estimates uncertainty by resampling projects. Offline replay reconstructs retrieval
from frozen embeddings. Confirm results in an independent deployment before changing
production defaults. Hold changes if coverage is incomplete, the comparison is
inconclusive, or precision or recall regresses. See also the
[detector evaluation guide](conflict-detection.md).

## 3. Verify resolutions and measure durability

Use [reviewed resolutions](reviewed-resolutions.md) in **Conflicts**. Preview the
impact, save, and open **Your reviews** to inspect or undo a batch. Compare single
reviews with cascades over equivalent follow-up windows. Track amended batches,
undos, reopened disagreements and median time from detection to a lasting resolution.
The personal view covers the most recent 100 visible reviews. Use a fixed cohort
for longitudinal comparisons so old reviews cannot drop out as new ones arrive.

## 4. Verify recovery and release readiness

Apply PostgreSQL migrations 113–116 before starting the updated server.
Review the [erasure upgrade notes](erasure.md#what-gets-scrubbed) first. Run server and UI from the same revision.

- [Scoring retries](scoring-retries.md) record work by pair and scorer version.
  Inspect exhausted pairs and replay one at a time after fixing the underlying cause.
- [Conflict delivery](runbook.md#conflict-replay-and-deduplication) covers checkpoints,
  replay, resynchronization and idempotent hooks. Existing open conflicts remain in
  the queue when the new notification journal starts.
- [Regression journeys](../internal/journey/) exercise detection, resolution,
  recurrence, audit history and project isolation. The self-contained test uses
  MCP over stdio with SQLite. The test with services uses HTTP and SSE with
  PostgreSQL, Qdrant and a deterministic validator so the test runs
  independently of model accuracy.
- [Frontend tests](../CONTRIBUTING.md) run the production browser bundle with mock
  API responses and exercise the offline reviewer. Include concurrent reviewer tests
  against PostgreSQL when changing preview, save or undo behavior.

```sh
make preflight
go test -race -count=1 -tags integration ./...
go test -race -count=1 -tags lite ./internal/journey
python3 -m unittest discover -s scripts
```
