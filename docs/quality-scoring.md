# Quality Scoring

Akashi assigns two quality signals to every decision: a **completeness score** computed
at write time, and an **outcome score** derived from human assessments over time.

## Completeness score

The completeness score (0.0–1.0) measures how thoroughly a decision trace was filled out.
It is computed when the decision is created and does not change afterward.

### Scoring factors

Scoring is **uniform across all decision types**. A score of 0.55 means the same thing
whether it's an investigation or a security decision. This preserves cross-type
comparability and prevents stored score discontinuities.

| Factor | Max contribution | Scoring tiers |
|--------|-----------------|---------------|
| **Confidence** | 0.15 | 0.15 if mid-range (0.05 < c < 0.95); 0.10 at edges (0 < c ≤ 0.05 or 0.95 ≤ c < 1); 0.0 if exactly 0 or 1 |
| **Reasoning** | 0.30 | 0.30 if > 100 chars; 0.24 if > 50; 0.12 if > 20; 0.0 otherwise |
| **Alternatives** | 0.20 | Counts non-selected alternatives with substantive rejection reasons (> 20 chars). 0.20 for ≥ 3; 0.15 for 2; 0.10 for 1; 0.0 for none |
| **Evidence** | 0.15 | 0.15 for ≥ 2 items; 0.10 for 1; 0.0 for none |
| **Outcome** | 0.10 | 0.10 for 21–300 chars; 0.07 for 301–500; 0.04 above 500; 0.0 for ≤ 20 |
| **Precedent ref** | 0.10 | 0.10 if precedent_ref set; 0.0 otherwise |

**Maximum possible score: 1.00** (0.90 from content + 0.10 from precedent_ref)

The outcome factor is the one tier that goes **down** as the field gets longer. An `outcome`
is meant to be the decision stated as a fact; past ~300 characters it is almost always a
change log pasted into the wrong field, so it earns less. Put the narrative in `reasoning`,
which is rewarded for length.

### Per-type differentiation

Instead of changing the scoring formula per type (which would break comparability and
create stored score discontinuities), Akashi differentiates decision types in two ways:

#### 1. Profile-aware completeness tips

Agents get tips tailored to their decision type. An investigation agent won't be told
"add alternatives" because that's not meaningful for investigations. A security agent
will get evidence nudges because evidence matters for security decisions.

| Decision type | Evidence tips | Alternatives tips | Confidence warning |
|---|---|---|---|
| `investigation` | suppressed | suppressed | if > 0.90 without evidence |
| `planning` | suppressed | suppressed | if > 0.85 without evidence |
| `code_review` | shown (min 1 item) | shown | if > 0.85 without evidence |
| `architecture` | shown (min 2 items) | shown | if > 0.80 without evidence |
| `security` | shown (min 2 items) | shown | if > 0.75 without evidence |
| _any other type_ | shown (min 1 item) | shown | never |

> **`AKASHI_COMPLETENESS_PROFILES` startup validation.** The variable is parsed and
> validated at startup into `config.CompletenessProfiles` via
> `quality.ParseCompletenessProfiles` (rejecting invalid JSON, unknown fields, negative
> `min_evidence`, or `max_confidence_no_evidence` outside `[0.0, 1.0]`). Wiring the parsed
> map into `internal/mcp/tools.go` tip generation is tracked in
> [#765](https://github.com/ashita-ai/akashi/issues/765). Until that call site is wired,
> the built-in defaults in the table above remain active for MCP tips.

#### 2. Per-type health thresholds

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

### Type canonicalization (this rewrites your input)

Before scoring, `decision_type` is lowercased, trimmed, and then canonicalized:

1. If the org has a stored alias for the value (`decision_type_aliases`), the canonical type
   replaces it.
2. Otherwise, if the value is within Levenshtein distance 2 of a standard type, the standard
   type replaces it **and a durable alias is created** once the trace commits, so every later
   trace using that spelling is redirected the same way.

Either way the original string is preserved on the decision as
`metadata.original_decision_type`. So `trade-off` is not merely flagged — it is stored as
`trade_off`. If you want a genuinely distinct custom type, keep it more than two edits away
from every entry in the standard list above, or add it to `AKASHI_STANDARD_DECISION_TYPES`.

A suggestion tip is separately shown for near-misses at distance ≤ 3, which is wider than the
rewrite threshold: distance-3 types are named in a tip but left alone.

### Anti-gaming measures

The scoring formula includes deliberate anti-gaming rules:

- **Rejection reasons required**: Alternatives only count toward the score if their
  rejection reason is > 20 characters. Padding with "n/a" or empty strings doesn't help.
- **Selected alternatives ignored**: Only non-selected alternatives count — selecting
  everything is not rewarded.
- **Confidence boundaries penalized**: Exactly 0.05 or 0.95 falls to a lower tier than
  the mid-range, discouraging mechanical boundary values.
- **Outcome length capped**: Past 300 characters the outcome factor decreases, so pasting a
  commit message into `outcome` costs score rather than earning it.
- **Whitespace trimmed**: All character counts apply after trimming.

### Calibration status

All weights are currently uncalibrated — chosen by hand without empirical basis. A future
iteration will fit weights against assessed decision data. See the factor table as a
guide to what Akashi values in a decision trace, not as a precise quality metric.

## Confidence deflation

Completeness is not the only thing computed at write time. The `confidence` you send is
**adjusted before it is stored**, because agents systematically over-report it (mean 0.867
across the 824 decisions the rule was fit on). The rules run in order. Each uses the score left by the previous rule.

| Condition | Adjustment |
|---|---|
| `confidence ≥ 0.80` and zero evidence items | −0.15 |
| `confidence ≥ 0.85` and zero alternatives | −0.10 |
| `confidence ≥ 0.80` and reasoning under 50 chars | −0.10 |

For example, 0.90 with evidence, no alternatives and sufficient reasoning
becomes 0.80. A query with `confidence_min=0.8` includes that trace. If the
reasoning is short, the last rule applies as well and the score becomes
0.70. A more precise input such as 0.899 with the same evidence and no
alternatives becomes 0.799 and stays below the cutoff. MCP receipts show
extra decimal places when necessary. Existing scores remain unchanged.

The result is floored at 0.30. Values
outside `[0, 1]` pass through untouched so the database CHECK constraint catches them.

Nothing is lost: the submitted value is preserved on the decision as
`metadata.original_confidence`, with `metadata.confidence_adjustment_reasons` naming which
rules fired. The MCP `akashi_trace` response also returns `confidence_adjusted`,
`original_confidence`, `stored_confidence`, and `confidence_reasons` when an adjustment
happened, so an agent can see it in the same turn.

Two consequences worth knowing:

- Deflation runs **after** the completeness score and the ingest gate below, so neither sees
  the deflated value — the gate judges what you submitted.
- Downstream consumers read the **stored** value, so they see the deflated one — the
  conflict scorer's `confidence_weight` term, the `confidence_min` query filter, and the
  Qdrant `confidence` payload index. (Search re-ranking does not use confidence at all; see
  below.)

The only way to keep a high confidence is to support it: attach evidence, list alternatives,
and write more than 50 characters of reasoning.

## Ingest gate (#715)

The completeness score also feeds an optional ingest gate. When enabled, the
gate refuses or warns on traces whose score falls below a configured
threshold for their decision type. The gate is purely structural — it consumes
the score above, no new logic — and is disabled by default.

| Mode | Behavior on score below threshold |
|------|-----------------------------------|
| `off` (default) | No effect; pre-#715 behavior preserved |
| `warn` | Trace is persisted; a string is appended to the response `warnings` array |
| `reject` | Trace is refused; HTTP `422 Unprocessable Entity` with `COMPLETENESS_BELOW_THRESHOLD` error code and `details` carrying score/threshold/type. The MCP `akashi_trace` tool returns the same information as a tool-error message. The rejected attempt is recorded in `mutation_audit_log` with operation `trace_decision_rejected` |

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
  "assessment": "correct",
  "note": "Approach worked well in production"
}
```

Valid assessment values: `correct`, `partially_correct`, `incorrect`.

Assessments are append-only. A correction from the same assessor
replaces its previous vote in the summary and preserves the earlier
verdict in the audit trail.
