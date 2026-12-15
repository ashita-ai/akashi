# Conflict Detection and Resolution

Akashi flags decisions that may contradict each other. This guide explains how
Akashi finds and scores potential conflicts and how reviewers can resolve them.

> This page describes the mechanism. For the detector's **measured** behaviour — its operating
> point, base rate, judge-model comparison, how to evaluate a change, and the alternatives
> already tried and rejected — see [conflict-detection.md](conflict-detection.md) and ADR-017.
> Read those before changing detection logic.

## Overview

Akashi checks declared settings for conflicting values in both setups.
When Akashi runs with services, PostgreSQL alone supports these checks.
During a Qdrant outage, text search remains available and similarity-based
conflict checks pause.

With Qdrant and embeddings, the server also runs these steps asynchronously.

1. **Retrieves candidates** — finds similar decisions via Qdrant and adds
   recent decisions from PostgreSQL to cover indexing delays.
2. **Scores significance** — computes a composite score from topic similarity, outcome
   divergence, confidence, and temporal decay.
3. **Validates via LLM** (optional) — classifies the relationship as contradiction,
   supersession, complementary, refinement, or unrelated.
4. **Persists conflicts** — the built-in judge routes supersessions to suggestions for review. Contradictions enter the conflict queue.
5. **Notifies** — sends a `LISTEN/NOTIFY` event on `akashi_conflicts` when a pair first opens. Repeated scoring preserves its original detection time.

### Self-contained checks

The self-contained binary (`akashi-local`) uses
[`LiteScorer`](../internal/conflicts/lite_scorer.go). It checks declared settings
across decision types and compares outcome text within the same organization,
project and type. It recognizes some explicit negations
such as “do not” and “must not”, ignores reordered copies of the same claims and
distinguishes explicit environment suffixes such as “in staging” and “in production”.
The detector checks the latest 50 eligible decisions, excluding confirmed revision
links before counting. For a single short instruction it can inspect another
128 and admit up to 12 explicit opposites. For example, “Enable invoice
watermarking” conflicts with “Disable invoice watermarking”. The detector
treats “1 minute” and “60 seconds” as the same duration in matching settings.
Older paraphrases and instructions with long rationales can be missed. See
[the local evaluation](conflict-detection.md#test-the-self-contained-detector).

<a name="settings-in-lite"></a>

### Declared settings with SQLite

An agent can declare the settings it chooses, even if its outcome text
doesn't repeat the values. Supply `bindings` to `akashi_trace` as a JSON
string. For example, include these fields with the rest of the trace.

```json
{
  "outcome": "Use the existing cluster for image previews.",
  "bindings": "[{\"parameter\":\"thumbnailCache.backend\",\"value\":\"redis\"}]"
}
```

A second agent that chooses `memcached` for `thumbnail_cache_backend` in
the same project creates one `binding_v1` alert, even across a restart or
a change in decision type. Either type filter finds it. The explanation
names both values. A difference can reflect incompatible instructions,
a revision, or two descriptions of the same policy. Check the scope and
effective dates on both decisions before choosing a side. Use the
individual conflict ID and winning decision ID with `akashi_resolve`
to record the choice.

Concise conflict results distinguish `binding_v1` (both values declared)
from `binding_extracted_v1` (at least one value inferred from prose).
New explanations mark each inferred value. Older alerts may lack the
side-specific label. Check the original statements before treating an
inference as a rule.

- Akashi compares up to 100 recent conflicting decisions in the same organization
  and project, after excluding retired decisions and confirmed revisions.
  Unscoped decisions match only other unscoped decisions.
- Parameter names match across case, separators and camel case. Values
  normalize case and separators. Use consistent units because declarations
  carry no type information. For example, `60s` and `1m` differ as declared
  values even though the text heuristic recognizes equivalent durations.
- Multiple settings in dispute on the same pair share one alert.
  Check `open_count` before treating a representative as the entire group.
- Upgrading preserves existing groups and review history. Earlier binaries
  did not store declarations, so past values cannot be recovered. Review
  mixed-project groups one pair at a time. Bulk review checks both current
  decisions of every open pair before it changes anything.

When reconciling settings, choose which declarations should remain active.
The MCP tool `akashi_reconcile` retires both originals. In the dashboard,
**Replace both decisions** does the same. A synthesis does not copy the
original declarations. To check future choices against a replacement, record
the agreed values with `akashi_trace` and explicit `bindings` in the same
project. Never assume the implementation can infer them from the synthesis.

The following semantic scoring sections apply when running with services,
including Qdrant and an embedding provider.


## Significance scoring

Every candidate pair receives a significance score:

```
significance = topic_similarity × outcome_divergence × confidence_weight × temporal_decay
```

| Component | Formula | Meaning |
|-----------|---------|---------|
| Topic similarity | `cosine(embedding_A, embedding_B)` | How related the decisions are |
| Outcome divergence | `1 - cosine(outcome_emb_A, outcome_emb_B)` | How much the conclusions differ |
| Confidence weight | `sqrt(confidence_A × confidence_B)` | Penalizes low-confidence decisions |
| Temporal decay | `exp(-lambda × days_between)` | Older conflicts matter less |

The default cutoff is **0.30**. When a judge is available, high topic similarity
or directly opposing instructions of the same type can send a pair to the
judge even below this cutoff. Other filters still apply.

## Claim-level scoring

A claim is an individual statement within a decision. Akashi compares
claims when topic similarity reaches `AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR`.
The default varies by embedding profile. For example, it is 0.62 for
`text-embedding-3-small`.

After filtering candidates, Akashi loads the source and eligible candidates'
claims in one database query. A higher claim score wins over the full
outcome. Ties keep the full outcome or the earlier claim in extraction
order. A successful lookup with no claims uses the full outcome. A failed
lookup leaves discovery pending for retry.

### Claim extraction

Claims are extracted using one of two strategies:

- **Regex extraction** (default): Splits on markdown lists, sentence boundaries, numbered
  items, colons, and semicolons. Filters boilerplate phrases ("LGTM", "all tests pass",
  etc.) and deduplicates. Minimum claim length: 20 characters.

- **LLM extraction** (opt-in via `AKASHI_CLAIM_EXTRACTION_LLM=true`): Uses the configured
  conflict LLM (Ollama or OpenAI) to extract structured claims with categories:

  | Category | Participates in conflict scoring? |
  |----------|-----------------------------------|
  | `finding` | Yes |
  | `assessment` | Yes |
  | `recommendation` | No (informational only) |
  | `status` | No (informational only) |

  LLM extraction adds latency and cost. Evaluate the resulting claims against
  reviewed cases before relying on a precision improvement.

### Winning claim pairs

When claim-level scoring wins, the specific `claim_text_a` and `claim_text_b` that
produced the highest score are persisted on the conflict record. These appear in the UI
to help reviewers understand exactly which statements are in tension.

## LLM validation

When an LLM validator is configured (Ollama or OpenAI), candidate pairs that pass the
significance threshold are classified into relationship types:

| Relationship | Meaning | Creates conflict? |
|-------------|---------|-------------------|
| `contradiction` | Incompatible positions on the same question | Yes |
| `supersession` | One decision explicitly replaces the other | No — routed to `supersedes_suggestions` |
| `complementary` | Different findings about different aspects | No |
| `refinement` | One deepens the other without contradicting | No |
| `unrelated` | Different topics despite surface similarity | No |

`IsConflict()` still returns true for both `contradiction` and `supersession`, so evals are
unaffected — but the scorer intercepts a `supersession` verdict before that check and records
it as a row in `supersedes_suggestions` rather than opening a conflict. Supersession is a
lifecycle event, not a standing disagreement. The suggestion surfaces in `akashi_check`; you
confirm it by re-tracing the newer decision with `supersedes_id` set, or ignore it and let
retention prune it.

The validator also assigns:

- **Category**: `factual`, `assessment`, `strategic`, or `temporal`
- **Severity**: `high`, `medium`, or `low`. `critical` is never assigned by scoring — it is
  reserved for precedent escalation, when a conflict reopens the winning side of a
  previously resolved one.

A `contradiction` verdict that does not name the disputed question is downgraded to
`complementary` by the response parser: the judge is not trusted to claim a disagreement it
cannot state.

### False positive reduction

**Review history can raise the cutoff.** For conflicts detected in the last
90 days, Akashi counts labeled reviews within the organization, per unordered
pair of decision types. A single group action counts once per type pair.
Separate annotations count individually. System and cascade labels and erased
pairs are excluded. With at least five reviews and more than 80% marked as
false positives, the significance cutoff doubles. Pairs routed directly to
the judge bypass this cutoff. A review never picks a winner for a future pair.

**Structural suppressors run before any LLM call.** Deterministic filters drop
pairs with signals such as different PR or ticket references,
different `connector_`/`org_` resources, one agent revising itself on one branch, the same
mechanical operation on two branches, operational state that legitimately mutates,
iterative refinement within a ticket, and so on. Each increments its own OTel counter.
Together they suppress roughly 56% of candidates. The full table, the counter names, and the
measured caveat — these buy throughput and LLM cost, **not** precision, because they remove
true and false positives in the same proportion — are in
[conflict-detection.md §1.3](conflict-detection.md).

**The LLM prompt then includes contextual signals:**

- **Cross-project**: Decisions from different projects are flagged as almost certainly unrelated.
- **Same session**: Sequential decisions in the same session (e.g., review → fix) are
  hinted as likely refinement or complementary.
- **Workflow pairs**: Known cause-and-effect patterns (code_review → bug_fix, assessment →
  implementation) are flagged.

## Performance optimizations

### Early exit

When `AKASHI_CONFLICT_EARLY_EXIT_FLOOR` > 0 (default: 0.25), candidates are sorted by
pre-computed significance in descending order. Candidates below the floor are skipped
unless they qualify for "direct-to-scorer" bypass (high topic similarity pairs that only
an LLM can properly classify).

### NLI / cross-encoder reranking

An optional sidecar can pre-filter candidates before LLM validation, reducing LLM calls by
50–80%. Two implementations share one `POST /score` contract
(`{"text_a":…,"text_b":…}` → `{"score":0.0-1.0}`):

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_CONFLICT_NLI_URL` | _(empty)_ | DeBERTa-v3-base NLI sidecar (`services/nli/`). Stance-aware, so more accurate here than a generic cross-encoder. **Takes precedence when both are set.** |
| `AKASHI_CONFLICT_CROSS_ENCODER_URL` | _(empty)_ | Generic cross-encoder service endpoint. Empty = disabled. |
| `AKASHI_CONFLICT_CROSS_ENCODER_THRESHOLD` | `0.50` | Minimum contradiction score to proceed to LLM. Applies to both. |

Pairs below the threshold are skipped without an LLM call. If the service is unreachable,
the system falls open to LLM validation (no silent suppression).

### Revision chain exclusion

Decisions linked by `supersedes_id` (intentional revisions) are excluded from conflict
detection. The scorer walks both forward and backward through the revision chain (up to
100 hops) to find all related decisions.

## Conflict lifecycle

| Status | Meaning |
|--------|---------|
| `open` | Detected and awaiting review |
| `resolved` | Closed, optionally with a winning decision |
| `false_positive` | Dismissed because the two decisions can coexist |

A new pair can reopen a prior disagreement while preserving the original review.
Matching requires a still-active winner and similar outcomes on **both** sides
within the same project. Untagged decisions match only untagged history.

## Narrow the review queue

The web queue and `GET /v1/conflict-groups` apply project, severity and category
to the same pair. Counts, open members and the representative use that subset.
For example, an open critical conflict in one project and an open low-severity
conflict in another cannot satisfy a request for critical conflicts in the latter.
Access grants apply before pagination. The page total includes only visible groups.

Status applies to the selected members. Open means at least one remains open.
Resolved means all are closed. False positive also requires at least one dismissal.
The group dates cover the entire cluster. Use individual review for a filtered
subset. The batch group endpoint affects the whole group.

## Resolution methods

The web app uses [reviewed resolutions](reviewed-resolutions.md). Preview related
closures before saving and use **Your reviews** to undo eligible changes.

### Simple status update

```
PATCH /v1/conflicts/{id}
```

```json
{
  "status": "resolved",
  "resolution_note": "Team agreed on approach A",
  "winning_decision_id": "uuid-of-winning-decision",
  "cascade": false
}
```

A winner must belong to this pair. Omit it when neither side won.
On both resolution endpoints, send `"cascade": false` to limit winner selection to
this conflict. The UI does this by default. A request with `review` requires
explicit `cascade: true` and a matching preview token to propagate a winner.
Clients that omit both `review` and `cascade` still request a best-effort
cascade when they specify a winner.

On PostgreSQL, a cascade compares active decisions in the same group and project.
Both outcomes need nonzero embeddings. The closer match must reach 0.80 cosine
similarity and lead by at least 0.10. Reopened conflicts, binding collisions,
critical conflicts and high-severity conflicts with both confidences above 0.8
stay open for review. SQLite skips cascades.

### Adjudication trace

```
POST /v1/conflicts/{id}/adjudicate
```

```json
{
  "outcome": "Chose microservices based on team capacity",
  "reasoning": "Monolith would require rewrite of auth layer",
  "winning_decision_id": "uuid-of-winning-decision",
  "cascade": false
}
```

This atomically creates a new decision (the adjudication trace) and resolves the conflict.
The UI calls this action **Reconcile**. By default, both originals remain active.
Selecting the replacement option includes both original decision IDs in `supersedes`.
Retiring decisions can close other open conflicts involving them, even with
`cascade` disabled.

### Batch group resolution

Conflicts between the same agent pair, decision type, and conflict kind are grouped.
Resolve all open conflicts in a group with one call:

```
PATCH /v1/conflict-groups/{id}/resolve
```

```json
{
  "status": "resolved",
  "resolution_note": "Cleaning up stale conflicts after architecture review",
  "winning_agent": "planner-agent"
}
```

When `winning_agent` is provided, the winning decision for each conflict is automatically
derived from the agent columns. For a same-agent disagreement, choose the
winning decision on the individual conflict or close the group without a winner.

### Auto-resolve on revision

When a decision is revised (superseded by a new version), all open conflicts involving
the old decision are automatically resolved. This prevents stale conflicts from
accumulating when agents correct themselves.

## Resolution recommendations

For unresolved conflicts, `GET /v1/conflicts/{id}` returns an optional `recommendation`
field computed from four heuristic signals:

| Signal | Weight | Logic |
|--------|--------|-------|
| Confidence delta | 0.35 | Higher-confidence decision favored |
| Recency | 0.25 | More recent decision favored (tanh-normalized over 1 week) |
| Agent win rate | 0.25 | Agent's historical success rate on this decision type (requires ≥ 3 prior resolutions) |
| Revision depth | 0.15 | Deeper revision chain = more refined position (tanh-normalized at depth 3) |

Recommendations are computed on-demand (not stored) and only returned when the composite
signal exceeds 0.10. Each recommendation includes human-readable reasons sorted by
contribution magnitude.

The adjudication dialog explains the suggestion and shows both outcomes.
Reviewers select a winner and save separately. Switching sides resets cascade consent.
The win-rate signal excludes self-conflicts, policy resolutions and cascade picks.

## Analytics

```
GET /v1/conflicts/analytics
```

Returns aggregated conflict metrics over a time window:

- **Summary**: Total detected, total resolved, mean time to resolution, false-positive rate
- **Breakdowns**: By agent pair, decision type, severity
- **Trend**: Daily detected-vs-resolved counts

### Query parameters

| Param | Values | Default | Description |
|-------|--------|---------|-------------|
| `period` | `7d`, `30d`, `90d` | `7d` | Convenience time window |
| `from` / `to` | RFC 3339 timestamps | — | Custom range (overrides `period`, max 365 days) |
| `agent_id` | string | — | Filter by agent |
| `decision_type` | string | — | Filter by type |
| `conflict_kind` | `cross_agent`, `self_contradiction` | — | Filter by kind |

### Measuring detector quality

`POST /v1/admin/scorer-eval` returns precision on labeled conflicts overall and
in `by_scoring_method`. Check `total_labeled` before interpreting a zero. An absent
method has no labels. These labels describe reviewed alerts and cannot measure
missed contradictions. See the [evaluation guide](conflict-detection.md) and
[quality plan](quality-plan.md) for sampling and validation.

## Observability

When OpenTelemetry is configured, the conflict pipeline emits these metrics:

### Counters

| Metric | Attributes | Description |
|--------|------------|-------------|
| `akashi.conflicts.detected` | scoring_method, relationship, conflict_kind, severity | Conflicts found |
| `akashi.conflicts.resolved` | status, conflict_kind | Conflicts resolved |
| `akashi.conflicts.llm_calls` | result (success/error/timeout), validator | LLM validation calls |
| `akashi.conflicts.candidates_evaluated` | — | Candidate pairs evaluated |
| `akashi.conflicts.claim_level_wins` | — | Times claim scoring beat full-outcome scoring |

### Histograms

| Metric | Unit | Description |
|--------|------|-------------|
| `akashi.conflicts.scoring_duration_ms` | ms | Per-decision conflict scoring latency |
| `akashi.conflicts.llm_call_duration_ms` | ms | Per-call LLM validation latency |
| `akashi.conflicts.significance_distribution` | — | Significance scores of detected conflicts |
| `akashi.conflicts.candidates_examined` | — | Candidates examined after early exit |

### Gauges

| Metric | Description |
|--------|-------------|
| `akashi.conflicts.open_total` | Current open conflicts |
| `akashi.conflicts.backfill_remaining` | Embedded decisions awaiting discovery. Monitor pending and exhausted pair retries separately. |

### Alerting recommendations

- **`akashi.conflicts.open_total` > 50**: Conflicts are accumulating faster than resolution. Review triage workflow.
- **`akashi.conflicts.llm_calls{result=error}` sustained**: LLM service degraded. Check Ollama/OpenAI connectivity.
- **`akashi.conflicts.scoring_duration_ms` p99 > 5000**: Scoring is slow. Consider enabling early exit or cross-encoder.
- **`akashi.conflicts.backfill_remaining` not decreasing**: Backfill stalled. Check embedding provider health.

### Validation failures

A failed validation schedules the affected pair for another sweep. The
database remembers completed siblings, including negative verdicts. Each
pair and scorer version gets five attempts, with minimum delays of one,
two, four and eight minutes. Check `akashi.conflicts.llm_calls` for timeouts
and errors. Even when `akashi.conflicts.backfill_remaining` reaches zero,
[pair retries may still need attention](scoring-retries.md).

## Configuration reference

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD` | `0.30` | Minimum significance to persist a conflict |
| `AKASHI_CONFLICT_CANDIDATE_LIMIT` | `20` | Max candidates retrieved from Qdrant per decision |
| `AKASHI_CONFLICT_EARLY_EXIT_FLOOR` | `0.25` | Min pre-LLM significance for early exit (0 disables) |
| `AKASHI_CONFLICT_DECAY_LAMBDA` | `0.01` | Temporal decay rate (0 disables; ~70 days to half significance) |
| `AKASHI_CONFLICT_BACKFILL_WORKERS` | `4` | Parallel workers for batch scoring |
| `AKASHI_CONFLICT_LLM_MODEL` | _(empty)_ | Ollama model for validation (e.g., `qwen3.5:9b`) |
| `AKASHI_CONFLICT_OPENAI_MODEL` | `gpt-4o-mini` | OpenAI judge when `_LLM_MODEL` is unset. **The highest-leverage knob in the pipeline** — see [conflict-detection.md §2](conflict-detection.md) |
| `AKASHI_CONFLICT_LLM_TIMEOUT` | `15s` | OpenAI validation deadline per call. For reasoning models start with 120s and measure timeouts. A timed-out pair enters the [retry queue](scoring-retries.md) with five total attempts per scorer version. |
| `AKASHI_CONFLICT_LLM_THREADS` | `floor(NumCPU/3)` | CPU threads for Ollama |
| `AKASHI_CONFLICT_OUTCOME_SIM_FLOOR` | `0.85` | Outcome-embedding similarity above which a pair is suppressed as complementary |
| `AKASHI_CONFLICT_NLI_URL` | _(empty)_ | NLI sidecar for stance-aware pre-filtering |
| `AKASHI_CONFLICT_SUPPRESSION_SAMPLE_RATE` | `0.0` | Fraction of structurally-suppressed pairs recorded for blind labelling |
| `AKASHI_CONFLICT_BACKFILL_WINDOW` | `0` (unbounded) | How far back discovery reaches after a rescore. Existing pair retries run outside this window. |
| `AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR` | `0.60` | Min cosine similarity for claim pairs |
| `AKASHI_CONFLICT_CLAIM_DIV_FLOOR` | `0.15` | Min outcome divergence for claim pairs |
| `AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR` | `0.70` | Min decision similarity to activate claim scoring |
| `AKASHI_CONFLICT_CROSS_ENCODER_URL` | _(empty)_ | Cross-encoder reranking endpoint |
| `AKASHI_CONFLICT_CROSS_ENCODER_THRESHOLD` | `0.50` | Min cross-encoder score for LLM validation |
| `AKASHI_CLAIM_EXTRACTION_LLM` | `false` | Use LLM for structured claim extraction |
| `AKASHI_FORCE_CONFLICT_RESCORE` | `false` | On startup with an LLM validator, clear eligible open conflicts, reset discovery and clear the active version’s pair ledger across all organizations in one transaction. Reviewed resolutions, false positives and protected labels survive. Disable after one restart to avoid repeat charges. |

## Admin tools

### Test the LLM validator

```
POST /v1/admin/conflicts/validate-pair
```

```json
{
  "outcome_a": "Use microservices for the payment system",
  "outcome_b": "Use a monolith for the payment system",
  "type_a": "architecture",
  "type_b": "architecture"
}
```

Returns the relationship, category, severity, and explanation without persisting anything.

### Evaluate validator accuracy

```
POST /v1/admin/conflicts/eval
```

Runs the built-in evaluation dataset and returns precision, recall, F1, and accuracy.

This is a smoke test, not a quality measurement: the dataset was written alongside the prompt
it tests and scored 1.000/1.000 while the shipped detector was at 3.4% precision in
production. For a number worth acting on, use `cmd/eval-conflicts --mode=gold` against a
blind-labelled corpus — see [conflict-detection.md §3](conflict-detection.md).
