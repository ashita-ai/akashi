# Assessments and Quality Scoring

!!! tip "Start with `akashi_assess`"
    To evaluate whether past decisions actually worked, record direct outcomes with `akashi_assess` (`correct`, `partially_correct`, or `incorrect`). Direct assessments drive search ranking and citation advice. The structural **completeness score** below is a legacy heuristic kept for historical reports and the optional ingest gate—it does not affect search ranking.

## Reported confidence

Akashi stores the confidence submitted on a new decision. It can warn when
high confidence lacks evidence. A short explanation, the number of rejected
alternatives and the existence of a citation do not change that value.

### Existing decisions

Deploying the new reader needs no data rewrite. Searches rank existing
decisions at read time. The stored confidence remains part of the content
hash. It still governs `confidence_min` filters and contributes to conflict
scoring. A single threshold can therefore select different proportions
of decisions across releases.

Local queries compare `confidence_min` at the same precision as the
returned score. A decimal 0.8 imported from a PostgreSQL export meets a
threshold of 0.8, just like a 0.8 written by Akashi locally.

Some earlier writers saved `original_confidence` and
`confidence_adjustment_reasons` in **run metadata**. Enriched runs and score exports
show the earlier value separately when the run contained exactly one
decision and the recorded adjustments reproduce its stored confidence.
Erased and superseded decisions count toward that limit. Treat it as
unverified context. Akashi makes no guess when the fields are missing,
ambiguous or inconsistent. The SDKs accept adjustment fields from older
servers.

Migration 096 changed some decision types after hashing. The verification
endpoint and run detail now explain when substituting the original type
from decision metadata reproduces the hash. The current fields still fail
verification. An explanation does not prove who changed the type.

## Outcome evidence

Use `akashi_assess` when someone has observed the result. Citations,
revisions and review winners each keep their own history. A decision can
be widely cited, win a review and still fail when applied. These events
no longer write correctness assessments.

Older records can contain automatic assessments from those events. The
all-source summary and stored outcome score retain that history, and the
pending queue still skips decisions that already have an assessment.
Decision details and enriched runs show direct feedback in
`assessment_summary`. A successful lookup with no direct reports returns
zero counts. If the lookup fails, `assessment_unavailable` is true.
`GET /v1/decisions/{id}/assessments` still returns the full history and
its all-source summary.

Calibration, search feedback and citation advice use explicit assessments
for correctness. The decision's current review status can still block a
citation.

### Export scores for one organization

The read-only report uses the same explicit assessments as calibration.
It includes retired decisions and skips erasures. Each JSON line contains
the decision ID, current flag, stored confidence, hash check, any recoverable
earlier confidence and `manual_outcome_score`. The latter averages the
latest manual verdict from each assessor. Correct earns 1, partially correct
earns 0.5 and incorrect earns 0. A null score means no direct verdict.
Citations and automatic assessments cannot fill that gap.

From a checkout with `DATABASE_URL` and `ORG_ID` set, use a private
directory and check the exit status before using the file.

```sh
umask 077
report=$(mktemp -d)
go run ./scripts/audit-history -org "$ORG_ID" > "$report/history.jsonl" &&
  gzip "$report/history.jsonl" &&
  echo "$report/history.jsonl.gz"
```

For an existing local database, pass `-sqlite` and the local organization
ID. The flag requires a nonempty path. It opens the file read-only and
ignores `DATABASE_URL`. If the file needs an upgrade, start the new server
on a backup copy first.
Use a decompressed SQLite database, including any live WAL, as input.
The local command holds one score per decision in memory and closes
the database before writing to stdout. A stalled output pipe therefore
cannot keep the SQLite write-ahead log from being recycled. PostgreSQL
reports stream as the rows arrive.

```sh
umask 077
report=$(mktemp -d)
go run ./scripts/audit-history -org 00000000-0000-0000-0000-000000000000 \
  -sqlite "$HOME/.akashi/local.db" > "$report/history.jsonl" &&
  gzip "$report/history.jsonl" &&
  echo "$report/history.jsonl.gz"
```

New local traces use the same decision hash as PostgreSQL. Older local
entries can have `no_hash`. The report leaves them unchanged. A hash checks
the decision fields against a stored digest. The SQLite copy does not
contain the server's Merkle proofs.

The report replaces the one-time `rehash-content-hashes` script. It requires
an explicit organization and never writes database rows. Preserve the
original evidence when investigating mismatches.

## Completeness score

Akashi retains this legacy structural score for historical reports and
the optional ingest gate. The weights are uncalibrated. A short, verifiable
decision can score lower than an unsupported paragraph. The score has no
effect on search ranking. Use observed outcomes to evaluate a decision.

### Scoring factors

All decision types use the same formula. Length checks count bytes after trimming whitespace.

| Factor | Max contribution | Scoring tiers |
|--------|-----------------|---------------|
| **Confidence** | 0.15 | 0.15 if mid-range (0.05 < c < 0.95); 0.10 at edges (0 < c ≤ 0.05 or 0.95 ≤ c < 1); 0.0 if exactly 0 or 1 |
| **Reasoning** | 0.30 | 0.30 if > 100 bytes; 0.24 if > 50; 0.12 if > 20; 0.0 otherwise |
| **Alternatives** | 0.20 | Counts alternatives with rejection reasons longer than 20 bytes. 0.20 for ≥ 3; 0.15 for 2; 0.10 for 1; 0.0 for none |
| **Evidence** | 0.15 | 0.15 for ≥ 2 items; 0.10 for 1; 0.0 for none |
| **Outcome** | 0.10 | 0.10 for 21–300 bytes; 0.07 for 301–500; 0.04 above 500; 0.0 for ≤ 20 |
| **Precedent ref** | 0.10 | 0.10 if precedent_ref set; 0.0 otherwise |

### MCP receipts and statistics

New trace receipts omit `completeness_score` and `precedent_ref_missed`.
A successful write can still report missing evidence, type normalization,
an ignored citation or an operator-configured gate warning. Attach only
sources you actually used. Replaying an older idempotency key can return
the original receipt.

By default MCP can suggest a source when none was provided. An explicit
`AKASHI_COMPLETENESS_PROFILES` entry can also request additional sources
or a rejected alternative if one was considered. See [configuration](configuration.md).

`akashi_stats` returns aggregate counts and coverage. Administrators can
request `GET /v1/trace-health` for the full breakdown by agent and type,
calibration data and diagnostics. Health status describes the configured
metrics and open queue. It cannot establish correctness or detector recall.

### Per-type health thresholds

The `completeness_by_type` breakdown in trace-health enriches each type with an
`expected_min` threshold and `status` ("healthy" or "needs_attention"). This surfaces
which decision types fall below expectations for that type's importance level.

| Decision type | Expected minimum |
|---|---|
| `investigation` | 0.30 |
| `planning` | 0.30 |
| `assessment` | 0.30 |
| `code_review` | 0.45 |
| `architecture` | 0.55 |
| `trade_off` | 0.55 |
| `security` | 0.60 |

A security decision averaging 0.35 completeness shows as "needs_attention" while an
investigation averaging 0.35 shows as "healthy." Same score, different expectation.

### Standard decision types

The following types are considered "standard" for suggestion purposes: `model_selection`,
`architecture`, `data_source`, `error_handling`, `feature_scope`, `trade_off`, `deployment`,
`security`, `code_review`, `investigation`, `planning`, `assessment`.

Custom types are fully supported with no scoring penalty. Override the standard list per org
via `AKASHI_STANDARD_DECISION_TYPES` (comma-separated).

### Type canonicalization

Akashi trims and lowercases the type, then resolves existing organization aliases.
The run metadata records the submitted type when an alias applies.
Custom names such as `planting` and `planning` stay distinct. The standard list
controls spelling suggestions in MCP. A suggestion leaves the saved type and the
organization's aliases unchanged.

When upgrading, check per-type gates and filters for names that previously
depended on automatic spelling correction. Existing aliases still apply.

## Optional ingest gate

The completeness score also feeds an optional ingest gate. When enabled, the
gate warns on or refuses traces whose structural score falls below a configured
threshold for their decision type. Disabled by default.

| Mode | Behavior on score below threshold |
|------|-----------------------------------|
| `off` (default) | Disabled; all valid traces are accepted |
| `warn` | Trace is persisted and a warning is appended to `warnings` |
| `reject` | Trace is refused with HTTP `422 Unprocessable Entity` (`COMPLETENESS_BELOW_THRESHOLD` plus score/threshold/type details) or an MCP tool error, and logged in `mutation_audit_log` as `trace_decision_rejected` |

Per-type overrides take precedence over the global floor. Configure via
`AKASHI_MIN_COMPLETENESS`, `AKASHI_MIN_COMPLETENESS_MODE`, and
`AKASHI_MIN_COMPLETENESS_BY_TYPE` — see [configuration.md](configuration.md#completeness-ingest-gate).

Gate activity is observable via two OTel counters labeled by `decision_type`:

- `akashi.trace.completeness_gate_rejects`
- `akashi.trace.completeness_gate_warns`

## Review counts

In `GET /v1/trace-health`, each resolved pair with a selected participant
adds one to both `conflicts_won` and `conflicts_lost`. A resolution with no
eligible selection adds one to `conflicts_no_winner`. Open and dismissed
pairs contribute to none of these totals. The report window uses the time
of resolution, including the start and excluding the end. The same decision
can participate in several pairs.

## Citations after review

The admin report at `GET /v1/trace-health` includes
`outcome_signals.reviewed_citations`. It answers a narrow question. When
someone cites a decision after a review, which side do they reference?

| Field | What it counts |
| --- | --- |
| `selected` | Later references to a decision that had won and never lost |
| `overridden` | Later references to a decision that had lost and never won |
| `mixed` | Later references to a decision with both wins and losses |
| `other_agent` | References in those three groups from another agent ID |
| `distinct_targets` | Different decisions referenced across those groups |
| `assessed` | Citing decisions with direct outcome feedback |
| `majority_correct` | Assessed citing decisions with a strict majority of correct verdicts |

Add the first three counts for the total. The remaining fields describe
those same references. For example, ten citations of the same decision by its author
can produce `selected=10`, `other_agent=0` and `distinct_targets=1`.
One citation counts once even when the cited decision won several reviews.

Check feedback coverage before interpreting results. If 20 decisions cite
reviewed choices and only four have direct feedback, `assessed=4` and
`majority_correct=3` mean three of the four assessed decisions earned a
majority. The other 16 outcomes are unknown. With zero assessments, leave
the success rate undefined.

Feedback applies to the later decision that cited the precedent. Count
each assessor's latest explicit verdict once. A partially correct verdict
counts in the denominator but does not endorse the whole decision. Ties
do not qualify. Automated signals are excluded. Feedback can arrive after
the report window and change the result for an earlier cohort.

Only currently resolved pairs with a selected side qualify. The review must
precede the citing decision's recording time. The report window filters
the citing decision by its effective date, so a backdated trace still needs
a ruling that existed when it was written. The counts exclude retired
citations and erased evidence on either side. A reversal or erasure can
therefore change a report for a past period.

A citation can document an exception, migration or disagreement. Inspect
its reason before treating a reference to an overridden rule as a mistake.
Different agent IDs can represent the same operator. These counts do not
measure adherence, avoided rework or the causal effect of a review. They
do not supply training labels or change a review.

## Outcome score

The stored outcome score (0.0–1.0, or `null`) summarizes the latest
assessment from each assessor, including automatic signals. Agents can
record direct feedback via `POST /v1/decisions/{id}/assess`.

### Formula

```
outcome_score = (correct + 0.5 × partially_correct) / total_assessments
```

- Returns `null` when no assessments exist (not 0.0 — absence of feedback is different
  from negative feedback).
- Updated each time a new assessment is recorded.
- Partially correct assessments contribute half weight, preserving nuance.

### How it influences search

Semantic search calculates the **assessment signal** from each assessor's
latest explicit feedback using the same formula. It carries 40% of the
outcome weight. Automatic events cannot supply this boost. Missing direct
feedback contributes zero. A strict majority of incorrect verdicts removes
all outcome boosts. Relevance and other signals still affect the order.

**Completeness does not affect ranking.** It was deliberately removed from the relevance
formula: filling in evidence and alternatives says how thorough a trace is, not whether the
decision was correct, and rewarding it in search would have let a well-formatted wrong answer
outrank a terse right one. The authoritative formula is the doc comment on `ReScore` in
`internal/search/search.go`.

## Recording assessments

```
POST /v1/decisions/{id}/assess
```

```json
{
  "outcome": "correct",
  "notes": "Approach worked well in production"
}
```

Valid `outcome` values: `correct`, `partially_correct`, `incorrect`.

Assessments are append-only. A correction from the same assessor
replaces its previous vote in the summary and preserves the earlier
verdict in the audit trail.
