# Conflict Quality Plan and Replay Benchmarks

!!! info "Internal evaluation & engineering scorecard"
    This document tracks the metrics, agent evaluation protocols, and historical replay benchmarks used to measure whether changes to Akashi's retrieval and conflict detection improve real decisions. For user guides, see [Checking Decisions & Citations](checking-decisions.md) and [Conflict Detection & Resolution](conflicts.md).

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

### Local retrieval regression

Run the [topic checks](https://github.com/ashita-ai/akashi/blob/main/internal/journey/topic_check_test.go) with the
SQLite MCP handlers and the [reviewed setting journey](https://github.com/ashita-ai/akashi/blob/main/internal/journey/resolved_precedent_test.go).

```sh
go test -count=1 -tags lite ./internal/journey -run 'TestLite(TopicChecks|ResolvedPrecedent)' -v
```

For the December 2026 cleanup, a separate stdio client compared the binary
at `3a4bfc5a` with the revised binary. Each run wrote 19 synthetic records
across two fresh databases, restarted the server and asked 30 questions with
`limit=1`. The second fixture used a different vocabulary after tuning.
The client compared the first outcome with the intended record and checked
the suggested ID separately. Each question used one check.

| Measure | Before | After |
|---|---:|---:|
| First result matched the intended record, architecture | 6/13 | 12/13 |
| First result matched the intended record, billing | 4/8 | 8/8 |
| Empty results on unrelated or excluded topics | 9/9 | 9/9 |
| Unsupported hints among all hints offered | 1/5 | 0/3 |
| Median receipt tokens across 19 writes | 297 | 74 |
| Total reply tokens across 30 checks | 3,438 | 4,392 |

The question naming `akashi_check` missed a record about a losing decision
that omitted the identifier. The test preserves that constraint. The table
counts the miss against retrieval. The question about Qdrant and pgvector
returned the storage decision as a lead without suggesting a citation.

Counts use `cl100k_base` on the tool's text reply. IDs and timestamps vary.
More questions returned records, raising total check tokens. Tokens per
correct first result across all checks fell from about 344 to 220. These
fixtures measure retrieval on a small local corpus. They exclude model
behavior, tool definitions, production traffic and semantic search.

### Replay earlier tasks

[Replay checks](https://github.com/ashita-ai/akashi/blob/main/scripts/replay_checks.py) runs a trusted local MCP
binary on a private temporary copy of a closed SQLite snapshot. Use a gzip
archive of a complete database with its WAL checkpointed. Each run opens
the input read-only and prints aggregate counts. It needs Python 3.9+ with
SQLite JSON and FTS5 support. To compare two builds, repeat with the same
archive and a different executable.

```sh
go build -tags lite -o bin/akashi-local-preview ./cmd/akashi-local
python3 scripts/replay_checks.py "$SNAPSHOT" bin/akashi-local-preview --project akashi --split dev
python3 scripts/replay_checks.py "$SNAPSHOT" bin/akashi-local-preview --project akashi --split holdout
python3 scripts/replay_checks.py "$SNAPSHOT" bin/akashi-local-preview --exclude-project akashi
# For a binary supporting resume, repeat each command with --resume.
```

Each pair links a saved task to the earlier decision it cited in the same
project. The target must still be current. The replay works backwards in
time, hiding all decisions from that project at or after each cutoff,
including ties. Each task gets one concise `akashi_check` with five results
requested. The script rejects a returned decision outside that scope or a
citation hint on a partial match. The byte count measures re-encoded JSON
without the transport envelope.

In the December 2026 snapshot, the local MCP handoff recovered 582 of
1,020 historical citations. Of the 175 targets at least a day old, it
found only 35. Try a known file or setting when returning to older work.

| SQLite strategy | First result | In five | Records returned |
|---|---:|---:|---:|
| Task search at `3a4bfc5a` | 35 | 39 | 170 |
| Revised task search | 263 | 375 | 1,590 |
| Most recent project decisions | 178 | 403 | 5,045 |
| One check with `resume=true` | 343 | 582 | 5,043 |

We replayed the original and revised binaries against separate copies
of the same snapshot. Search retained all 39 hits and added 336. Empty
pages fell from 915 to 420. Total search replies grew from 0.47 MB to
1.77 MB. At the revised page sizes, recency alone recovered 166 citations.
The original suggested 24 citations, nine matching the historical choice.
The revised version suggested four, one matching. These samples are too
small to estimate the accuracy of citation advice.

The handoff keeps search results first, then prefers recent deliberate
decisions over automatic commits. Compared with the five newest records,
it gained 187 citations and lost eight. Replaying the same tasks with
`--resume` reports those counts as `resume_gained` and `resume_lost`.
The extra activity can be unrelated. It increased total reply size from
1.77 MB to 2.91 MB.

| Age at citation | Pairs | Revised search | Five most recent | Handoff |
|---|---:|---:|---:|---:|
| Under an hour | 428 | 209 | 285 | 344 |
| One hour to under a day | 417 | 143 | 102 | 203 |
| One day to under a week | 113 | 20 | 13 | 30 |
| A week or more | 62 | 3 | 3 | 5 |

Age measures elapsed time between the cited and citing decisions'
`valid_from` timestamps. The replay reports the last two rows together
as `older_pairs` and `older_resume_five`. Only 20 cases followed a full day
without a visible project decision. The replay tells us little about
long absences.

**How we selected the tasks.** A fixed hash groups repeated titles after
lowercasing and collapsing whitespace. We used 180 Akashi pairs for
development, then evaluated 150 remaining Akashi pairs and 870 pairs
from 17 other projects. Those 1,020 cases contained 819 distinct
project and title pairs. We reused the same cases while
tuning handoffs and ticket matching. Treat the final counts as diagnostics.
The largest project contributed 482 pairs. Excluding it, the handoff
found 357 of 538, recency found 316 and search found 203.

Historical citations can be wrong. Feedback, retractions, conflict
history and index statistics reflect the snapshot. To measure whether
an agent acted correctly, use the separate [action test](#test-whether-the-next-agent-makes-a-better-decision).

### Project work keys before general search

A loose substring search could fill a page with decisions mentioning
one common word. We tried a ticket retry on empty searches, then moved
the key lookup directly after the full task title. We compared both
versions on the same 1,020 tasks. PostgreSQL used the decision service
and concise formatter on an isolated copy with embeddings disabled.
SQLite used stdio MCP.

| Measure | Retry on miss | Check ticket first |
|---|---:|---:|
| SQLite search | 375 | 375 |
| SQLite handoff | 583 | 582 |
| PostgreSQL search | 457 | 476 |
| PostgreSQL handoff | 565 | 597 |
| PostgreSQL search records shown | 3,158 | 2,901 |

The PostgreSQL handoff gained 40 citations and lost eight. SQLite lost one
when a longer ticket list displaced recent activity. Server results with
semantic search enabled may differ.

### Check known references separately

A file or setting lookup has a clearer target than an open-ended task.
In the same private SQLite snapshot, we compared the first five IDs
returned by a concise project check with current owners of the reference
in the database. The original paths in this comparison used only ASCII
letters, numbers, dots, underscores, dashes and slashes. We also generated
alternate spellings and near misses. These are regression checks after
tuning on this snapshot.

| Query | Pages matching the expected IDs in order |
|---|---:|
| Repository paths containing a directory | 1,280 / 1,280 |
| Same paths prefixed with `./` | 1,280 / 1,280 |
| Same paths ending in `:27` or `#L27` | 2,560 / 2,560 |
| Root filenames containing a dot | 40 / 40 |
| Paths with an invented backup suffix, expecting no hits | 1,280 / 1,280 |
| Declared parameter names, including 18 free-form labels | 379 / 379 |

We also tested 544 cited files still tracked in five repositories.
For each path we checked the bare name and four questions, including
backticks, optional `./` and line ranges. All 2,720 checks per backend
returned the expected IDs in order on isolated copies. A file can have
multiple citations. This tests retrieval, not which rule applies.

Before adding ticket matching, we repeated the historical replay with
a known reference instead of a task title. Of the 175 citations at least a day old, 43 targets had a
declared parameter or a document path containing a directory. We tried
the alphabetically first declared parameter, falling back to the first
eligible path. This found 40 of 43 in five results. The task handoff
found nine. Choosing the reference from the target uses hindsight.
None of the chosen references appeared verbatim in those task titles.

Choosing a reference from the *later* decision tells a different story.
Of 251 citing decisions with a reference across all ages, the same rule
found only 41 targets, compared with 140 from the task handoff. Only four
of the 41 were missing from the handoff. Use a reference you know was
part of the earlier decision. Automatically picking a file from the new
task is a poor substitute.

File lookups and free-form labels produced no citation hints. Finding the
right file does not tell us whether a decision covers the line in question.
See [file lookup tests](https://github.com/ashita-ai/akashi/blob/main/internal/journey/evidence_path_test.go) and
[setting tests](https://github.com/ashita-ai/akashi/blob/main/internal/journey/resolved_precedent_test.go).

## 1. Establish a baseline

Follow the [blind study guide](conflict-study.md) to freeze one authorized cohort,
split by project and revision family, and draw blinded reviewer packets.
Use the [offline review form](https://github.com/ashita-ai/akashi/blob/main/scripts/conflict_review.html) independently for each
reviewer. A third reviewer settles disagreements. Keep decision text and ratings private.

- For [ADR-019](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-019-label-noise-floor-and-prefilter-routing.md), review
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
- [Regression journeys](https://github.com/ashita-ai/akashi/tree/main/internal/journey) exercise detection, resolution,
  recurrence, audit history and project isolation. The self-contained test uses
  MCP over stdio with SQLite. The test with services uses HTTP and SSE with
  PostgreSQL, Qdrant and a deterministic validator so the test runs
  independently of model accuracy.
- [Frontend tests](https://github.com/ashita-ai/akashi/blob/main/CONTRIBUTING.md) run the production browser bundle with mock
  API responses and exercise the offline reviewer. Include concurrent reviewer tests
  against PostgreSQL when changing preview, save or undo behavior.

```sh
make preflight
go test -race -count=1 -tags integration ./...
go test -race -count=1 -tags lite ./internal/journey
python3 -m unittest discover -s scripts
```
