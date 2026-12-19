# Conflict Detection: Operator and Contributor Reference

> **Audience:** Contributors and operators tuning or evaluating the conflict detection pipeline. For the everyday user guide (declared settings, conflict lifecycle, resolution, and metrics), start with [conflicts.md](conflicts.md).

This document is about **tuning and evaluating** conflict detection quality. For the
mechanism reference — significance formula, claim extraction, metrics, admin endpoints —
see [conflicts.md](conflicts.md).

The historical evaluation used 4,389 decisions (4,127 with a project set)
across 44 projects and 70 agents from 2026-02-14 to 2026-08-10.
Keep these measurements separate from synthetic regressions, projections and
the results of running the current release on a different collection.

**How to read the results.** The historical labels marked 3.35% of scored
pairs as contradictions. The true prevalence remains uncertain. At 50.5% recall
and a 2.00% majority-class false-positive rate, assumed prevalence of 0.50% to
3.35% gives modeled queue precision of **11.3% to 46.7%**. This range describes
scenarios. It does not estimate a confidence interval or current production quality.
See [ADR-019](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-019-label-noise-floor-and-prefilter-routing.md) for the
calibration design and [the quality plan](quality-plan.md) for rollout criteria.

---

## 1. What the pipeline does, end to end

### 1.1 Trigger and candidate generation

`POST /v1/trace` persists the decision, then fires conflict scoring asynchronously —
`internal/service/decisions/service.go` calls `ScoreForDecision`, implemented in
`internal/conflicts/scorer.go` (`ScoreForDecision` → `scoreForDecision`). Candidates come from a Qdrant vector
search over decision embeddings (`internal/search/qdrant.go`), capped at the top 20 nearest
neighbours (`AKASHI_CONFLICT_CANDIDATE_LIMIT`, default `20`).

When `AKASHI_CONFLICT_MAX_GAP` is positive, the built-in Qdrant and PostgreSQL
candidate finders restrict neighbors to the interval around the source decision's
`valid_from` before applying the limit. For example, a 72-hour gap includes
exactly 72 hours earlier and later, even when backfilling a decision from last
year. This keeps older near-duplicates from filling all 20 slots. More eligible
neighbors can reach validation, so monitor call volume after an upgrade.

Akashi checks declared settings before comparing text. Two traces by the same
agent with verbatim outcome and rationale skip semantic comparison when
their project, type, task, branch, session and lineage also match. Different
declared values can still open a review, even with identical prose. This
shortcut preserves both records and does not apply to external pair scorers.

Qdrant stores whole seconds. It includes points with a missing timestamp for
compatibility. The scorer checks exact PostgreSQL timestamps after retrieval,
including for recent writes and custom finders without window support. A missing
or rounded timestamp can still use a slot. The gap defaults to zero (disabled)
and never restricts exact setting checks. The backfill window controls which
source decisions get processed independently of the allowed gap between pairs.

**Historical measurement before windowed retrieval.** Top-20 retrieval generated
87,570 candidate pairs across the corpus. Only 2,802 reached `scored_conflicts`.
Another 33,151 candidates exceeded the 0.70 similarity floor and were never examined.
Blind-labelling 200 of those unscored candidates found a 1.0% contradiction rate (2/200),
which projects to roughly 332 contradictions never surfaced against 93 found — true funnel
recall of about 22% (95% CI 7%–70%, wide because the sample found only two positives).

### 1.2 Significance and the 0.70 bypass

Each candidate gets a significance score (topic similarity × outcome divergence ×
confidence weight × temporal decay). Candidates below `AKASHI_CONFLICT_EARLY_EXIT_FLOOR`
(default `0.25`) are pruned — *unless* they qualify for the direct-to-scorer bypass:

```go
// internal/conflicts/scorer.go — grep for directToScorer
directToScorer := hasScorer && sc.topicSim >= s.decisionTopicSimFloor
```

`decisionTopicSimFloor` is `AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR`, default `0.70`. The
bypass exists because bi-encoders cannot represent stance opposition: "X is correct" and
"X is wrong" embed close together, so cosine divergence is near zero for exactly the pairs
that matter most. Any pair above the floor goes to the judge regardless of significance.

Do not try to recover precision by raising the significance threshold. Against the gold
labels (2,772 pairs, snapshot 2026-08-12), significance has AUC **0.601** (95% CI
0.54–0.66) and topic similarity **0.616** (0.55–0.68). Their intervals overlap, so neither
is measurably better than the other, and neither has a threshold that separates
contradictions from non-contradictions. `outcome_divergence` is inverted at 0.434
(0.38–0.49); the strongest feature in the scorer is `temporal_decay` at 0.728 (0.67–0.79),
which was never intended as a signal. See ADR-017 §2 for the full table and the correction
note — figures of 0.500/0.587 published before 2026-08-12 do not reproduce.

### 1.3 Structural suppressors (pre-LLM)

Before any LLM call, `scoreForDecision` applies a family of deterministic filters, each
incrementing its own counter so you can see which one is doing the work. The counters are Go
field names on `s.metrics`, all declared in `internal/conflicts/metrics.go`; the predicates
themselves live in the per-filter files alongside `scorer.go` (`branch_filters.go`,
`cross_agent_precedent.go`, `disjoint_resource.go`, `disjoint_work_item.go`,
`operational_progression.go`, `temporal_filter.go`, `workflow_filters.go`):

| Filter | Counter | What it kills |
|---|---|---|
| FP-pattern suppression | `fpPatternFiltered` | Pair shapes with a known historical FP rate |
| Complementary workflow | `workflowFiltered` | Directional workflow pairs (finding → fix) |
| Coordinated change | `coordinatedFiltered` | Decisions sharing a coordinated change unit |
| Cross-branch mechanical | `crossBranchFiltered` | Same mechanical operation on two branches |
| Same-branch self-correction | `selfCorrectionFiltered` | One agent revising itself on one branch |
| Same-agent same-ticket refinement | `supersedesCandidateFiltered` | Iterative refinement within one ticket |
| Cross-agent precedent refinement | `crossAgentPrecedentFiltered` | Refinement of an explicitly cited precedent |
| Temporal re-assessment | `temporalReassessmentFiltered` | Two review decisions ≥7 days apart |
| Operational state progression | `operationalProgressionFiltered` | Operational state that legitimately mutates |
| Disjoint work item | `disjointWorkItemFiltered` | Different PR/ticket references |
| Disjoint resource | `disjointResourceFiltered` | Different `connector_`/`org_` resources |
| Outcome-similarity agreement | `outcomeSimFiltered` | `AKASHI_CONFLICT_OUTCOME_SIM_FLOOR` (default `0.85`) |

Measured on the live candidate stream (2026-08-11), these rules together suppress **~56%**
of candidate pairs before any judge sees them — 990 of 1,779 in the trailing window. Their
false-negative rate is what migration 111's `suppressed_pair_samples` table exists to
measure, via the deterministic sample enabled by `AKASHI_CONFLICT_SUPPRESSION_SAMPLE_RATE`
(default `0` — off; `0.05` is the intended dogfood setting). Until that sample accumulates
labels, the 56% is a throughput fact, not a safety one.

These are cheap and they cut LLM cost, but **do not expect them to buy precision.** Every
deterministic gate measured against the gold labels sits on the diagonal — it removes
false positives and true positives in the same proportion:

| Gate | FPs suppressed | TPs lost |
|---|---|---|
| Entity-disjoint | 39.1% | 37.4% |
| Missing claim pair | 53.5% | 54.8% |
| Finding-to-fix | 19.5% | 19.1% |
| `outcome_sim >= 0.85` agreement | 0.1% | — |

A gate that is on the diagonal changes throughput and cost, never the precision of what
survives it.

### 1.4 The LLM judge and its taxonomy

`internal/conflicts/validator.go` builds the prompt and parses the response. The judge
emits one of five relationship tokens — `contradiction`, `supersession`, `complementary`,
`refinement`, `unrelated` — which collapse to the four-way gold taxonomy
(`complementary` and `refinement` both map to `related_not_contradicting`; the split is
not reliably separable by human or model raters and no routing decision depends on it).

Two properties of the current prompt are load-bearing and were the only intervention that
moved measured precision:

1. **An ordered three-test procedure.** (1) Name the single specific question both
   decisions answer; different work items, subsystems, incidents, tickets or scopes mean
   no shared question. (2) Timeline test. (3) Are both positions still live and
   incompatible?
2. **A parser-enforced disputed-question contract.** A `contradiction` verdict that names
   no question is downgraded to `complementary` in `ParseValidatorResponse`
   (`internal/conflicts/validator.go`). The verdict is not trusted unless the model can state
   what is in dispute.

The wording is fragile in a specific, measured way. An intermediate version framed step 2
as "a timeline is SUPERSESSION, never CONTRADICTION" and **inverted the failure**:
supersession became the default sink for 54–65% of every class and contradiction recall
collapsed to 1.1%. If you edit this prompt, run the gold eval (§3). Do not eyeball it.

`IsConflict()` returns true for `contradiction` and `supersession` only.

### 1.5 Severity, grouping, supersession routing

- **Severity** (`internal/conflicts/severity.go`) is computed from metadata that is
  independent of the significance score — decision-type impact tiers 1–4, promoted or
  demoted by other signals. `ComputeSeverity` never returns `critical`; that level is
  reserved for precedent escalation, when a conflict reopens the winning side of a
  previously resolved conflict (`FindReopenedResolution`, similarity threshold 0.80).
- **Grouping** assigns each conflict to a topic group via `FindOrCreateTopicGroup`, then
  applies transitive dedup: if both decisions already participate in conflicts inside the
  same group, the pair is dropped (`transitiveGroupFiltered`). This is what prevents the
  O(n²) explosion from supersession chains.
- **Supersession routing.** A `supersession` verdict is recorded as a row in
  `decision_supersedes` with `relationship = 'suggested'` instead of opening a conflict — the
  scorer intercepts the verdict before `IsConflict()` and records the suggestion via
  `internal/conflicts/supersedes_suggestions.go` (direction taken from the judge rather than
  the clock). The validator still *returns* `supersession`, so precision/recall evals are
  unaffected — only the scorer's handling changes.

Auto-resolution policy lives in `internal/conflicts/autoresolve.go` (`ClassifyTier`,
`ShouldAutoResolve`, `DetermineWinner`).

---

## 2. Choosing a judge model

**Judge capability dominates precision.** This is the finding, and it is not close.
Measured on the blind gold set and projected onto the full corpus:

| Judge | Projected precision at 3.35% prevalence | Recall | Projected queue size |
|---|---|---|---|
| `gpt-4o-mini` (shipped default) | 8.1% | 63% | 726 pairs |
| `gpt-4o` | 26.9% | 33% | 115 pairs |
| `gpt-4.1` | 28.7% | 52% | 168 pairs |
| `gpt-5` | **41.5%** | 50.5% | 113 pairs |
| `gpt-5-mini` screen → `gpt-5` confirm | **74.2%** | 38.7% | 49 pairs |

The two-stage cascade was measured on identical pairs. A `gpt-5-mini` screen that retains
`contradiction | supersession | refinement` keeps 89.2% of gold contradictions, so the
screen is cheap insurance rather than a recall cliff.

`gpt-5`'s majority-class false-positive rate, measured on 300 pairs, is **2.00%** (6/300,
95% CI 0.74%–4.30%). Weighted FPR across all non-contradiction classes is 2.44%;
specificity 97.56%. An earlier 47-pair sample suggested 0% FPR and 65.2% precision — that
was small-sample noise and was corrected by the 300-pair run. Report the class weights and prevalence assumption with any projection.

### Do not rank judges by F1

`gpt-5-mini` had the *best* sample F1 (0.704) and the *worst* product outcome (17.3%
corpus precision). F1 on a stratified sample cannot see a 4× difference in majority-class
false-positive rate, and at a 3.35% base rate that difference is the entire story. Rank
judges by corpus-projected precision and queue size. §4 explains why.

### Configuration

```bash
AKASHI_CONFLICT_OPENAI_MODEL=gpt-5     # default: gpt-4o-mini
AKASHI_CONFLICT_LLM_TIMEOUT=120s       # default: 15s  <-- RAISE THIS FOR REASONING MODELS
```

**Timeout warning — read this before switching to a reasoning model.** The default
`AKASHI_CONFLICT_LLM_TIMEOUT` is 15s. A `gpt-5` run at 15s failed **159 of 200 calls**. A
failed pair stays eligible for up to four more attempts under the same scorer
version. Those retries run independently of the discovery window and reuse
completed sibling results. Check `akashi.conflicts.llm_calls{result="timeout"}`
and the [pending and exhausted pair ledger](scoring-retries.md) before
interpreting a smaller queue. The `akashi.conflicts.backfill_remaining` gauge
can reach zero while validation failures remain.

Related knobs: `AKASHI_CONFLICT_LLM_MODEL` (Ollama text model), `AKASHI_CONFLICT_LLM_THREADS`
(default `floor(NumCPU/3)`), `AKASHI_CONFLICT_PROFILE` (`balanced` | `high_precision` |
`high_recall`; individual env vars override the profile).

---

## 3. How to evaluate a change

> **Read this before you start: the gold corpus is not distributed, and you cannot run
> `--mode=gold` without building your own.**
>
> `conflict_gold_labels` (migration 107) has exactly one write path in this repository, and it
> is inside a test (`internal/conflicts/goldset_protection_test.go`). There is no endpoint, no
> CLI subcommand, no seed script, and no fixture that populates it. The 2,772 labelled pairs
> behind every number in this document are real decision texts from the maintainer's own
> deployment — they carry ticket references, service names, and customer-adjacent identifiers,
> and they are not published.
>
> So on a fresh clone, `--mode=gold` connects, finds an empty table, and reports nothing. It
> does this *after* you have provisioned a Postgres, set `AKASHI_DB_DSN`, and supplied an
> `OPENAI_API_KEY`. That is a bad way to find out, which is why it is written here first.
>
> **What an outside contributor can offer instead**, in descending order of strength:
>
> 1. **Your own labelled corpus.** Run the detector against your own decision trail, label the
>    scored pairs blind against the four-way taxonomy in §3.2, and report precision the way §3.3
>    describes — re-weighted onto true class sizes, with the sample size and interval attached.
>    This approach works without the private corpus.
> 2. **A counter-example with a mechanism.** A concrete pair the detector gets wrong, plus which
>    stage produced the error (structural suppressor, significance threshold, judge verdict, or
>    parser contract) and the reasoning for the fix. Structural suppressors are individually
>    unit-testable with no database at all — see the per-filter tests in `internal/conflicts/`
>    (`branch_filters_test.go`, `disjoint_resource_test.go`, `disjoint_work_item_test.go`,
>    `operational_progression_test.go`, `temporal_filter_test.go`, `cross_agent_precedent_test.go`).
> 3. **A pure-code change with tests.** Parser contracts, prompt structure, and the suppressors
>    are all testable offline. `go test ./internal/conflicts/...` needs no Docker.
>
> What is *not* useful, and has been tried and measured: threshold tuning, new regex
> suppressors, and hand-written eval sets. §3.2 explains why a hand-written set cannot falsify
> the prompt it was written alongside, and §5 records the alternatives already rejected with
> their numbers. Read both before proposing one.

<a name="quick-local-check-for-lite"></a>

### Test the self-contained detector

Run `go run ./cmd/eval-conflicts --mode=lite` from the repository root.
This uses the built-in labeled pairs without a database, model or API key.
Only a standing contradiction counts as positive. A revision that supersedes
an earlier decision should stay out of the open queue. The check includes
project and decision type filtering and assumes each pair is in the recent
window. Use `--save` to inspect individual predictions and explanations.

To evaluate your own labeled outcomes offline, put one JSON object per
line in a UTF-8 file such as `pairs.jsonl`.

```jsonl
{"a":"Enable daily digests.","b":"Disable daily digests.","conflict":true,"family":"preferences"}
{"a":"Keep invoices for at least 30 days.","b":"Keep invoices for 45 days.","conflict":false,"why":"The minimum is satisfied."}
```

```sh
go run ./cmd/eval-conflicts --mode=lite --pairs pairs.jsonl --check-order
```

Use `true` for incompatible standing decisions and `false` for decisions
that can coexist. Each row represents two distinct active decisions in
the same project, of the same type, with no revision link. Both outcomes
must be nonblank strings of at most 32 KiB each. The boolean `conflict`
is required. Optional `family` and `why` strings are ignored. Keep each
line below 1 MiB. Empty files, blank lines and invalid rows fail the run
without printing decision text or reporting partial metrics.

Only `--mode=lite` accepts `--pairs`. No decisions go to a server or model.
The report counts TP, FP, TN and FN and shows precision, recall and F1.
It breaks down true and false alerts by the evidence that triggered them.
`pattern` covers opposing instructions, incompatible settings and conflicting
review findings. `word_overlap` flags similar wording with different details.
For local comparisons, Git attribution lines such as
`Co-authored-by: Sam <sam@example.org>` at the end of an outcome are
ignored. The original text stays in the decision and its evidence.

When **both** decisions came from the automatic commit hook
(`agent_context.source` or `agent_context.client.source` is `auto-hook`),
similar wording alone does not open a conflict. Branch names, ticket IDs
and merge titles repeat across unrelated changes. Opposing instructions
and incompatible bindings still qualify. This can miss a real change
expressed only in prose. Trace important choices directly and declare
the setting when possible. A pair with a manual decision retains normal
wording checks. The offline JSONL test treats both decisions as manual.

The detector discounts a repeated event such as “during regional recovery” when
two short instructions ask for independent checks on different objects.
Explicit opposition and conflicting bindings still take precedence.
Check whether the decisions actually exclude each other. For example, a
default page size and a maximum page size can coexist. Each alert gets
one `alert_basis` in saved results. Misses stay in the overall counts.

With `--check-order` it scores both directions separately and exits
nonzero if swapping the outcomes changes any alert. For custom pairs,
`--save` identifies predictions by line number and omits the supplied
text, notes and scorer explanations.

Pair symmetry does not guarantee the same alerts after importing a
history in a different order. Lite compares text against a limited window
of current decisions. A pair can fall outside that window by the time the
second decision arrives. Rechecking the full database can still miss it.

In a December 2026 replay on two private copies of 12,871 current decisions,
we kept the existing reviews and made decisions visible one at a time.
Processing them in transaction order and then rescoring the full copy added
72 alerts. Reversing the order produced 34, all included in the first 72.
Another full pass changed neither copy. These counts measure which pairs
surfaced, not their accuracy. Preserve reviewed conflicts during a restore.
Evaluate new alerts on a separate copy before merging any into a review queue.

To reproduce the second regression set, run

```sh
go run ./cmd/eval-conflicts --mode=lite --pairs cmd/eval-conflicts/testdata/policy-pairs.jsonl --check-order
```

These 120 synthetic pairs cover ten topics with equal numbers of conflicts
and compatible policies. They were generated separately from the built-in
examples. Both sets have informed development. They test regressions and
do not estimate performance on a real review queue. The self-contained
detector misses many paraphrases that require interpreting intent.

### Switches and permissions

`Turn on the preview` and `Leave the preview disabled` disagree.
`Guests must enable previews` and `Editors must disable previews`
refer to different actors. Two bans on changing a switch can both hold
when nobody touches it. The detector keeps the actor, obligation and
object together and leaves compound instructions to the fallback scorer.

```sh
go run ./cmd/eval-conflicts --mode=lite --pairs cmd/eval-conflicts/testdata/switch-pairs.jsonl --check-order
```

On 100 separately written synthetic pairs, the change raised detection
from 36 to 38 of 50 conflicts and reduced false alerts from 34 to 29 of
50 compatible pairs. Recognizing qualified settings and visibility
commands such as `Keep the toolbar visible while editing` then reduced
false alerts to 25. Six true alerts came from explicit patterns. Word
overlap accounted for the other 32 and all 25 false alerts.

The second change also reduced false alerts from 27 to 24 on a separate
100-pair set about controls, roles and conditions. Detection stayed at
24 of 50 conflicts. Swapping inputs produced the same results in both
sets. A qualifier can describe an overlapping group, so differently
worded conditions can still trigger an alert.

```sh
go run ./cmd/eval-conflicts --mode=lite --pairs cmd/eval-conflicts/testdata/control-pairs.jsonl --check-order
```

These tests score supplied pairs directly and exclude candidate retrieval.
Treat a word-overlap alert as a reason to read both decisions. The
absence of an alert cannot establish that two decisions agree.

### Numeric constraints

The detector compares explicit values and bounds, including strict inequalities,
duration units, signed decimals and per-account limits. For example,
`drift >= -.5s` conflicts with `drift < -500ms`. This comparison is for
instructions in prose. Declared bindings still require consistent units.

For a range, ask whether at least one value satisfies both rules for the
same setting. `Keep retry_delay between 1 and 2 seconds` permits `2000ms`.
It conflicts with `retry_delay > 2s`. In interval notation, `[1, 2)`
excludes 2, so `[1, 2)` and `[2, 3]` are disjoint. Explicit units on both
ends can differ if each is a duration. Use the same setting name and scope
throughout. The parser does not infer that two different descriptions refer
to the same quantity. A wording-only alert still needs review.

To replay endpoint comparisons and SQLite scoring in both orders, run
`go test -tags lite ./internal/conflicts -run 'TestIntervalEndpoints|TestBoundedSetting'`.

The detector can also recognize opposing access
rules and some conflicting review findings for the same subject. Different
rubrics, qualified verdicts and unrelated environments can change the result.
For long lists it indexes shared words without truncating the claim set.

For the SQLite retrieval path, run the following tests.

```sh
go test -count=1 -run 'TestLite(Retrieval|SemanticRegression)' ./internal/conflicts
```

Measure older decisions separately. A pair that scores highly on text
overlap can disappear when 50 newer eligible decisions intervene. The
older window admits only explicit opposites. Run the
[self-contained study](conflict-study.md#self-contained-setup) on an
authorized snapshot to see what the queue missed. Synthetic precision
and recall cannot predict production performance.

### Test the Ollama judge directly

A slow local model can outlive an HTTP evaluation request. Run the judge
directly from a terminal to check the built-in pairs one request at a time.
The only model endpoint used is `OLLAMA_URL`. No database or Akashi API
credentials are needed. Use a model already available to that Ollama server.

```sh
export OLLAMA_URL=http://localhost:11434
export AKASHI_CONFLICT_LLM_MODEL=qwen3.5:9b
export AKASHI_CONFLICT_OLLAMA_TIMEOUT=90s
export AKASHI_CONFLICT_OLLAMA_STRUCTURED=false
AKASHI_CONFLICT_OLLAMA_NO_THINK=false go run ./cmd/eval-conflicts --mode=ollama --check-order --save
AKASHI_CONFLICT_OLLAMA_NO_THINK=true go run ./cmd/eval-conflicts --mode=ollama --check-order --save
AKASHI_CONFLICT_OLLAMA_STRUCTURED=true AKASHI_CONFLICT_OLLAMA_NO_THINK=true go run ./cmd/eval-conflicts --mode=ollama --check-order --save
```

Each command with `--check-order` makes two passes, swapping the decisions
and their context in the second pass. At 122 pairs that means 244 calls per
command. Omit the flag for a single pass. The second command requests direct
answers with `think: false`. The third also sends a JSON schema to constrain
the response. The settings are independent. Both default to off.

The report counts changed alerts, changed relationships and changed
replacement directions separately. For example, returning A in both orders
names two different successors. The denominator for changed direction is
`comparable_supersessions`, pairs classified as supersession with a named
side in both passes. Inspect this count alongside `changed_directions`.
Agreement on direction alone cannot establish that either choice was right.

Structured output can prevent unreadable verdicts, but it changes the model's
choices. Check false alarms as well as misses on your own reviewed cases. The
same evidence rules apply to both formats. A contradiction requires a shared
question, and a supersession requires the replacing side. A server that ignores
the schema and returns plain text produces a failed call. The judge does not
silently retry with a different prompt. A change to the format creates a new
scorer version, so results cached in text mode cannot mask the effect.

As in the self-contained test, only contradictions count as positive for the open queue.
The server's validator benchmark also counts supersessions as actionable.
Compare equivalent targets. The CLI displays precision, recall and the number
of paired successful calls whose alert or relationship changed. Sampling
variation can also cause differences between calls. Failed calls are excluded
from the denominators and give the command a nonzero exit. With `--save`, the
private report in `eval-results/` includes the model, settings, verdicts and
per-call milliseconds in dataset order. Inspect timeouts and invalid responses
before interpreting partial results. Interrupting a run stops further requests
and saves available results when requested.

### 3.1 Run the gold eval

```bash
AKASHI_DB_DSN='postgres://...' \
OPENAI_API_KEY=sk-... \
go run ./cmd/eval-conflicts --mode=gold \
  --gold-model=gpt-5 \
  --gold-timeout=120s \
  --gold-limit=0 \
  --gold-conc=8 \
  --save
```

| Flag | Default | Meaning |
|---|---|---|
| `--mode` | `validator` | `validator`, `scorer`, `lite`, `ollama`, `benchmark`, `gold` |
| `--gold-limit` | `200` | Max labeled pairs; `0` = all |
| `--gold-conc` | `8` | Concurrent validator calls |
| `--gold-model` | `gpt-4o-mini` | OpenAI model under test |
| `--gold-timeout` | `15s` | Per-call deadline — raise for reasoning models |
| `--gold-classes` | *(all)* | Comma-separated gold classes to evaluate |
| `--save` | off | Write JSON to `./eval-results/` |

Gold mode talks to Postgres directly (`AKASHI_DB_DSN`, `AKASHI_ORG_ID`, `OPENAI_API_KEY`),
not to a running server.

A positive `--gold-limit` caps sampled pairs across classes. Incomplete validator
runs return exit code 1 after reporting the partial results. A label-noise correction
that cannot establish a base rate returns 2. A class-restricted run can be useful
for diagnosis, but a corpus projection requires coverage of the relevant classes.

### 3.2 What `conflict_gold_labels` is, and why the hand-written eval set was useless

The table (migration `107_conflict_gold_labels.sql`) holds **blind** four-way labels on
2,772 of the 2,781 scored pairs — method `blind_llm_stratified_v1` (212) and
`blind_llm_fullcorpus_v1` (2,560). Blind means the rater saw only the two decision texts
and their structural metadata, never the pipeline's verdict.

Gold distribution:

| Label | Count | Share |
|---|---|---|
| `related_not_contradicting` | 2,017 | 72.8% |
| `supersession` | 627 | 22.6% |
| `contradiction` | 93 | **3.35%** |
| `unrelated` | 35 | 1.3% |

This exists because the hand-written `DefaultEvalDataset` scored **1.000 precision / 1.000
recall** while the shipped detector was running at **3.4% precision** in production. An
eval set written from the same intuitions as the prompt cannot falsify that prompt: if you
add examples to a fixture file and the fixture passes, you have measured nothing.

The scale of what the gold set exposed: the shipped detector emitted `contradiction` for
**97.8% of pairs** (2,711 of 2,772) and `supersession` only 61 times against 627 real
supersessions. Human adjudication was no safety net either — of 134 conflicts a human
resolved with a winner, only **11.2%** were real contradictions (53% supersessions, 35%
merely related); of 2,296 bulk-cleared, 57 were real.

**Label ceiling.** An independent 200-pair re-rate gives Cohen's kappa **0.766** for
contradiction-vs-rest, 88.4% raw agreement, 81.7% recall of pass-1 contradictions, 5.7%
false-flag rate on non-contradictions. No judge can be meaningfully "better" than the label
noise, so treat differences inside that band as unresolved.

### 3.3 Reading the output — and why the sample number flatters everything

`reportGold` prints two precision figures. They are not interchangeable.

```
relationship accuracy  : NN.N%
contradiction precision: NN.N%  recall: NN.N%  F1: N.NNN  (stratified sample)
corpus-projected queue : NNN pairs, precision NN.N% (base rate 3.4%, lift NN.Nx)
```

The **stratified sample** number is computed over a sample that deliberately oversamples
contradictions so there are enough positives to measure recall. That inflates the apparent
base rate, and therefore inflates precision, for *every* judge. It is useful only for
comparing per-class behaviour.

The **corpus-projected** number re-weights each class's flag rate by its true corpus size
(in the historical gold corpus: contradiction 93, supersession 627,
complementary 2,017, unrelated 35), then recomputes precision on the reweighted totals.
That is the queue an operator would actually see. **Report this one** — for `gpt-5` it
reads 113 pairs at 41.5% precision, lift 12.4×.

To measure the number that actually bounds precision — the false-positive rate on the
majority class — run the judge against non-contradictions only:

```bash
go run ./cmd/eval-conflicts --mode=gold \
  --gold-classes=related_not_contradicting \
  --gold-limit=300 --gold-model=gpt-5 --gold-timeout=120s
```

300 pairs is the sample size behind the 2.00% figure in §2; smaller samples produce
confidence intervals too wide to act on (the 47-pair run read 0%).

Also available: `POST /v1/admin/conflicts/validate-pair` for a single ad-hoc pair, and
`--mode=benchmark` for local scorer changes with no server or API key.

#### Correcting for label noise: `--label-sensitivity` and `--label-specificity`

Added with ADR-019. If `--help` on your build does not list them, you are on an older build and every
precision figure it prints is uncorrected.

The gold labels are LLM-generated, so the 3.35% base rate that every projection above divides by is
itself an estimate from a noisy rater. These two flags supply that rater's reliability and apply the
Rogan–Gladen correction to the base rate before precision is projected:

```bash
go run ./cmd/eval-conflicts --mode=gold --gold-model=gpt-5 --gold-timeout=120s \
  --label-sensitivity=0.817 \
  --label-specificity=0.943
```

`--label-sensitivity` is the rater's recall of true contradictions; `--label-specificity` is
`1 - (the rater's false-flag rate on non-contradictions)`. Both flags are required together and both
default to unset, in which case no correction is applied and the printed base rate is the raw 3.35%.

The 0.817 / 0.943 above come from the 200-pair re-rate reported in ADR-017 §Measurements. **The
per-pair agreement rows behind them were never persisted**, so treat them as sensitivity-analysis
inputs and sweep them rather than trusting either digit.

**Reading an inadmissible result.** The correction is `theta = (p + Sp - 1) / (Se + Sp - 1)`, and it
returns a positive prevalence only when `(1 - Sp) < p` — the rater's false-flag rate must be below the
base rate it is measuring. At the constants above it is not (5.7% against a 3.35% base rate), so
`theta` comes out at **-3.09%**. A negative prevalence is not a number the run can use, and it is not
clamped to zero: the correction reports the failure, names the positivity condition it violated, and
the run exits non-zero.

Three things this does **not** mean:

- It does not mean the corpus has no contradictions. It means this labelling protocol cannot resolve a
  prevalence this low, so the base rate is not established.
- It is not a bug in the run, and it is not fixed by supplying different constants. Only a better
  reference labeller moves `Sp`.
- The historical 41.5% projection assumes 3.35% prevalence and a weighted false-positive rate of 2.44%.

**What to do with it.** Report precision as a band over prevalence rather than a point. At the gpt-5
operating point (s = 0.505, f = 2.00%):

| Assumed prevalence | Queue precision | Break-even miss:false-alarm ratio |
|---|---|---|
| 3.35% | 46.7% | 1.14 : 1 |
| 2.00% | 34.0% | 1.94 : 1 |
| 1.00% | 20.3% | 3.92 : 1 |
| 0.50% | 11.3% | 7.88 : 1 |

The 46.7% top row and the 41.5% projection above are the same operating point at the same 3.35%
prevalence, differing only in the false-positive rate: this table uses the majority-class f = 2.00%
measured on 300 pairs, while 41.5% comes from ADR-017's class-weighted f = 2.44% across all
non-contradiction classes.

If your cost ratio sits inside that band, the feature is unproven for your cost structure — treat §4's
break-even arithmetic as unresolved rather than passed. ADR-019 has the full sweep, the positivity
condition, and the calibration work that would close it.

---

## 4. Choosing an operating point from a cost ratio

At base rate π and judge sensitivity s with majority-class false-positive rate f:

```
precision = π·s / (π·s + (1-π)·f)
```

With π = 3.35%, precision is a near-vertical function of `f`:

| `f` | Resulting precision |
|---|---|
| 5.7% | 23% |
| 2.0% | 46% |
| 1.0% | 63% |
| 0.5% | 78% |
| 0.1% | 95% |

Recall barely participates. At f = 1%, raising recall from 30% to 80% moves precision only
51% → 74%. **Buy false-positive rate, not recall.**

### The break-even arithmetic

Decision-curve analysis (Vickers & Elkin 2006) defines net benefit as

```
NB = sensitivity·prevalence − (1 − specificity)·(1 − prevalence)·w,   w = pt/(1 − pt)
```

where `pt` is the threshold probability — the precision at which you are indifferent
between investigating a flag and ignoring it. Net benefit is positive exactly when
precision > `pt`. At the `gpt-5` operating point (precision 41.5%):

```
(1 − 0.415) / 0.415 = 1.41
```

**The queue pays for itself only if one missed contradiction costs at least ~1.4× one
false alarm.** Independently computed: normalized expected cost is **1.198** at a 1:1
miss:false-alarm ratio — *worse than never flagging at all* — with break-even at
**1.39:1**. The two methods agree.

The decision procedure:

1. Estimate your own miss:false-alarm cost ratio.
2. If it is below ~1.4:1, do not run an open queue at 41.5% precision. Use the
   `gpt-5-mini` → `gpt-5` cascade — 74.2% precision, so break-even is
   `(1 − 0.742)/0.742 ≈ 0.35:1` — and accept 38.7% recall.
3. If it is well above 1.4:1, the single-judge configuration is defensible and you keep
   the higher recall.

Supporting figures at the 41.5% point: MCC 0.439, lift 12.4×, LR+ 20.7.

**Metrics to distrust.** Mutual information is unsuitable as a headline number: it is
invariant to label inversion, so a detector that outputs the exact negation of the truth
scores identically. Class-averaged F1 is unsuitable for the reason given in §2.

### Cheap prefilters that raise the base rate

The contradiction fingerprint is 97% cross-agent with a median gap of 6.2h, versus 118h
for non-contradictions.

| Prefilter | Base rate | Pairs kept |
|---|---|---|
| All scored pairs | 3.35% | 100% |
| Cross-agent + gap < 72h | 6.38% | 74% |
| Cross-agent + gap < 24h | 7.99% | 62% |

Note that "cross-agent" *alone* is worth only 1.01× lift — 96% of scored pairs are already
cross-agent. The time window does all the work.

### Volume

62 distinct disputes (connected components) over 25.3 weeks = **2.45 disputes/week**. Size
your triage rota against that, not against the raw conflict count.

---

## 5. Known limitations, and how to measure them yourself

**The historical funnel recall estimate was about 22%.** Only two positives
in the sample supported this estimate (95% interval 7%–70%). Top-20 retrieval
shows the judge a fraction of the corpus.
To re-measure: sample unscored candidate pairs above the 0.70 similarity floor, label them
blind, and compare the projected contradiction count against the 93 found. Raising
`AKASHI_CONFLICT_CANDIDATE_LIMIT` increases LLM cost linearly and has not been evaluated
for precision impact.

**Pairwise checking cannot certify global consistency.** Akashi is pairwise-only. He,
Kirschbaum and Kasiviswanathan ([arXiv:2601.13600](https://arxiv.org/abs/2601.13600),
20 Jan 2026) state that "pairwise checks are insufficient to guarantee global coherence"
and that verifying global consistency "requires exponentially many oracle queries in the
worst case"; they propose an adaptive divide-and-conquer algorithm identifying minimal
inconsistent subsets (MUSes) with optional minimal repairs via hitting-sets, at low-degree
polynomial query complexity. Cuppens et al.
([arXiv:1912.07283](https://arxiv.org/abs/1912.07283)) give the concrete counterexample:
rules R1 and R2 can be pairwise-consistent yet jointly shadow R3.

**Parameter bindings accounted for 27% of the historical sample.**
The `gpt-4.1` classification assigned these shapes to 93 labeled contradictions.

| Shape | Share |
|---|---|
| `mutually_exclusive_action` | 34.4% |
| `incompatible_factual_claim` | 30.1% |
| `parameter_binding` (a named parameter bound to two incompatible values) | 27% |
| `incompatible_direction` | 8.6% |

This breakdown measures how often a label appeared in one sample. It sets
no general limit on what deterministic rules can detect. Explicit opposing
actions can also be checked when the subject and conditions match.
Kubernetes server-side apply raises conflicts because identity is a
[JSON field path](https://kubernetes.io/docs/reference/using-api/server-side-apply/); Open
Policy Agent's conflict is a runtime per-input error ("complete rules must not produce
multiple outputs") with
[no cross-policy semantic detection](https://www.openpolicyagent.org/docs/policy-language);
and Wikidata property constraints are explicitly advisory — "Constraints are hints, not
firm restrictions, and are meant as a help or guidance to the editor"
([portal](https://www.wikidata.org/wiki/Help:Property_constraints_portal)).

**Do not re-propose these — all measured on this corpus and all failed:**

| Approach | Result |
|---|---|
| Threshold tuning on scorer features | no separating threshold; significance AUC 0.601 (0.54–0.66), topic similarity 0.616 (0.55–0.68) — see §1.2 |
| Deterministic gates | all on the diagonal (§1.3) |
| Fine-tuned DeBERTa cross-encoder | held-out AUC 0.494 at 67 training positives |
| Embedding-pair classifier (1024-d, \|a−b\| and a·b, PCA-64) | AUC 0.611 — worse than metadata alone (0.730) |
| Stock NLI (`cross-encoder/nli-deberta-v3-base`, 2,781 pairs) | corpus AUC 0.569 |
| Two-model ensemble requiring agreement | no better than the stronger model alone |
| Retrofitting identity from prose | 4 independent failures: typed-artifact token join 1.30× lift at 41% recall; rejected-alternative token join 1.03–1.13×; rejected-alternative semantic join AUC 0.576 (best 1.90× at 9.7% recall); continuous "tension" logit AUC 0.669, max 9.6% corpus precision |
| Expanding English regexes for multi-clause architectural prose | `directives.go` + `bounds.go` (575 LOC) fired `0` pattern alerts across 258 realistic prose pairs (`adr-prose-pairs.jsonl`, `policy-pairs.jsonl`, `control-pairs.jsonl`) — see self-contained baseline below |

**Self-contained (Lite) real-prose baseline (`--mode=lite --check-order`, 0 order asymmetry):**

| Fixture | Pairs | Pattern alerts (TP/FP) | Word-overlap alerts (TP/FP) | Precision | Recall |
|---|---|---|---|---|---|
| `testdata/adr-prose-pairs.jsonl` (ADR-001..019 prose) | 38 | 0 / 0 | 1 / 0 | 100.0% | 5.3% |
| `testdata/policy-pairs.jsonl` | 120 | 0 / 0 | 13 / 6 | 68.4% | 21.7% |
| `testdata/control-pairs.jsonl` | 100 | 0 / 0 | 24 / 24 | 50.0% | 48.0% |
| `testdata/switch-pairs.jsonl` | 100 | 6 / 0 | 32 / 25 | 60.3% | 76.0% |
| Built-in default dataset | 122 | 10 / 0 | 12 / 1 | 95.7% | 35.5% |

Do not add more bespoke English grammar regexes to `directives.go` or `bounds.go` to chase prose recall. In self-contained mode, deterministic coverage comes from declared `bindings`; catching contradictions in multi-clause architectural prose requires the full service stack with semantic retrieval and an LLM judge.

**What did move the number:** the prompt rewrite (§1.4), a stronger judge (§2), the
two-stage cascade (§2), and stacking a regression over multiple judges' outputs — AUC
0.843 / AP 0.844 versus 0.743 for the best single judge, with structure-only features
reproducing AUC 0.683–0.730. Stacking is not shipped.

**Calibrate your expectations against the literature.** Contradiction detection is hard
everywhere, not just here. DECODE (Nie et al., ACL 2021,
[paper](https://aclanthology.org/2021.acl-long.134/)) reports precision 23.94 / recall
74.28 for its anchored model at a 4.27% natural base rate, and 17.05 / 50.13 unstructured.
de Marneffe, Rafferty and Manning (ACL 2008,
[paper](https://aclanthology.org/P08-1118/)) report RTE3 test precision 22.95 / recall
19.44. A 41.5%-precision queue at a 3.35% base rate is above that bar; a 3.4% queue was far
below it.

### Re-measuring after any change

1. Use deterministic three-way candidate-pair splits (`dev` 60% / `validation` 20% / `locked-blind` 20%) so prompt and threshold iteration never leaks into the holdout:
   - Error analysis & prompt iteration: `go run ./cmd/eval-conflicts --mode=gold --split=dev --gold-limit=0 --gold-model=<m> --gold-timeout=120s --save`
   - Threshold / cascade selection: `--split=validation`
   - Release-candidate check only: `--split=locked-blind --release-candidate` (`locked-blind` is rejected unless `--release-candidate` is passed explicitly).
2. Candidate-level IPW & Wilson CI audit (combining surviving `conflict_gold_labels` at `w=1` with labeled `suppressed_pair_samples` at `w=1/p` for unbiased end-to-end recall and per-rule false-negative Wilson CIs):
   - Against PostgreSQL: `AKASHI_DB_DSN=... go run ./cmd/eval-conflicts --mode=audit --split=dev --suppression-rate=0.05 --save`
   - Against a local JSONL file: `go run ./cmd/eval-conflicts --mode=audit --pairs path/to/audit.jsonl --split=dev`
3. Majority-class FPR on ≥300 pairs: add `--gold-classes=related_not_contradicting`.
4. Read the **corpus-projected** line, never the stratified-sample line.
5. Recompute break-even as `(1 − precision) / precision` and compare against your cost ratio.
6. Confirm the run was not silently truncated by timeouts: the `errors=` field in the eval
   header and `akashi.conflicts.llm_calls{result="timeout"}` in production must both be near zero.

### Typed `bindings` conflict-join contract

Both the PostgreSQL and SQLite scorers share the single-pass typed value parser in `internal/conflicts/binding_contract.go` (wired into `IsNonContradictoryBindingMismatch`):

- **Exact rational unit equivalence (`*big.Rat`):** Explicit durations (`15s` ≡ `15000ms`, `1h 30m` ≡ `5400s`, `5m` ≡ `300s`), exact byte sizes (`1024 MiB` ≡ `1 GiB`, `1000 MB` ≡ `1 GB` — keeping SI and IEC strictly distinct and rejecting bit symbols like `Mb` or bare `b`), and percentages (`50%` ≡ `50.0 percent`) are recognized as equivalent rather than opening false-positive `binding_v1` conflicts.
- **Ambiguity safety:** Bare `m` resolves as minutes only when paired with an unambiguous duration unit or a duration-suffixed parameter key (`.timeout`, `.ttl`, `.interval`, etc.). Bare numbers (`1` vs `1.0`), booleans (`true` vs `yes`), and prose stay uninterpreted.
