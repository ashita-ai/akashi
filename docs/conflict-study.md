# A blind conflict study

Use this workflow to calibrate historical labels or compare a proposed change on
the same unseen decisions. The exporter reads PostgreSQL in a read-only transaction.
The study script uses Python 3.9+ and the standard library. It has no API client,
writes no conflicts or notifications and never changes scorer settings.

**Use a private study directory outside the checkout.** Decision outcomes and
canonical bindings can be sensitive. Use an authorized read-only database role
limited to the study organization and projects. Direct database access relies on
database permissions. HTTP agent grants do not apply. Limit each packet to reviewers
authorized for *all* its projects. Use separate studies for separate access groups.
Outputs use exclusive creation and owner-only permissions. Keep raw ratings and
the study manifest together under your organization's retention policy.

## Freeze a cohort

Set `AKASHI_DB_DSN` through your normal secret injection mechanism. Set `ORG` to
the authorized organization UUID. Use an absolute path for `W`. Run from the repo root.

```sh
umask 077
W=$(mktemp -d)
go run ./cmd/export-conflict-study -org "$ORG" -projects core,november,december \
  -k 20 -floor 0.70 -out "$W/current.json"
python3 scripts/conflict_study.py prepare --snapshot "$W/current.json" \
  --seed baseline-v1 --per-stratum 100 --suppression-rate 1 \
  --holdout-project november --holdout-project december --out "$W/study"
```

Choose the projects, seed, thresholds, sample size and call budget **before** reading
labels. Reserve newer projects for the final comparison. The exporter walks confirmed
revision and reconciliation links through retired decisions. The script rejects
revision families spanning both splits. It never forms cross-project pairs.

Use a bounded test deployment with `AKASHI_CONFLICT_SUPPRESSION_SAMPLE_RATE=1`
for full observation of recorded structural filters. Pass the actual fixed source
rate, including zero when disabled. Use a clean snapshot from a single scorer version.
This replay uses the latest recorded suppression rule for each pair.
A changed rule, a logging failure or an unsampled drop can obscure the original cause.

The current snapshot covers up to 2,000 active, non-erased decisions. Each decision
retrieves earlier same-project neighbors by cosine similarity using stored embeddings.
Recorded suppressions also prove a pair reached retrieval. Null and zero vectors supply
no semantic neighbors. This defines a repeatable offline baseline. Production Qdrant
index timing, additional filters and scoring order can produce different candidates.

The sampler enumerates every unordered same-project pair, including pairs **outside**
retrieval. It draws uniform reservoirs by project, channel and stage, separating each
suppression rule. Channel membership stays fixed across arms. A canonical key collision
with unequal values is declared when both sides declare it, extracted when either side
was inferred and no declared collision exists. Remaining pairs are semantic.

### Historical calibration

Use an authorized frozen snapshot containing the decision texts for
[ADR-019](../adrs/ADR-019-label-noise-floor-and-prefilter-routing.md).
The published feature-only CSV cannot support human review. The repository does
not contain the private corpus.

```sh
go run ./cmd/export-conflict-study -org "$ORG" -projects "$HISTORICAL_PROJECTS" \
  -historical -out "$W/historical.json"
python3 scripts/conflict_study.py prepare --snapshot "$W/historical.json" \
  --mode adr019 --seed calibration-v1 --out "$W/calibration"
```

Historical export uses blind gold labels, including historical revisions. It excludes
erased, unscoped, cross-project and insufficient pairs. Strict mode requires 93
historical positives and 2,679 historical negatives after these exclusions.
It takes **all 93 positives** because even a census has limited power at this base
rate. It draws **387 negatives** to estimate false flags on the much larger class.
Verify snapshot identity separately. Counts alone cannot establish provenance.
Use `--mode calibration` on another corpus for all positives and up to 387 negatives.
This measures the historical rater against the adjudicated human reference.

<a name="lite"></a>

### Self-contained setup

```sh
python3 scripts/conflict_study.py prepare --lite "$LITE_DB" --org "$ORG" \
  --project core --seed lite-v1 --out "$W/lite"
```

The script opens one SQLite project read-only and evaluates recorded `text_claims`,
`binding_v1` and `binding_extracted_v1` detections. The report separates
these as `lite`, `declared` and `extracted`. A collision that depends on any
inferred binding counts as extracted. Recorded methods take precedence over
a reconstruction. Earlier SQLite databases without bindings still support the
text study.

For a later decision with bindings the study estimates up to 100 prior
disagreements across decision types, skipping its revision chain. A
`binding_window_estimate` is a potential candidate, never proof that an
alert fired. Raw binding values stay out of the review packet. Use
**Insufficient** when the displayed outcomes alone cannot establish the
disagreement. Analyze these abstentions separately by channel.

Both stores now preserve leading numeric signs and decimal points in
comparisons, including on old records. Re-export older PostgreSQL snapshots
to evaluate this change. Their original canonical keys alone cannot
distinguish `-1` from `1` or `.5` from `5`.

The study reconstructs the previous 50 active decisions of the same type after
excluding the revision chain. Suggested links do not exclude a pair. For source
outcomes of at most 512 UTF-8 bytes, the study estimates an additional window
of up to 128 eligible rows. The live scorer opens this window only for a single
instruction. It stops at 12 older matches and requires opposite instructions or
incompatible settings. Ordinary text overlap cannot admit an older pair.

An observed detection always counts as retrieved. A miss in the recent window is
`text_filter`. A miss in the estimated older window is `older_window_estimate`.
The study does not repeat the instruction parser or reconstruct the early stop,
so the retrieval funnel can overstate the number of pairs examined. The study
uses the current windows even on historical snapshots. It cannot recover actual
processing order, scorer versions or past changes to scope and lineage. Treat
first misses as estimates and report self-contained results separately.

## Collect human labels

Set `D` to the output directory for the study, calibration or self-contained
run. Keep `study.json` private.
This manifest connects a blind pair ID to both source IDs for internal audit.
Give one reviewer only `a.json`, and a different reviewer only `b.json`. Neither
packet discloses old labels, detector results, sampling strata or reviewer answers.
Give reviewers the standalone [blind review form](../scripts/conflict_review.html)
alongside their own packets. Open the downloaded HTML file directly in a current
browser. No server, network or account is needed.

1. Select **Open review packet**, choose the assigned JSON and enter a distinct
   reviewer ID. Treat decision text as untrusted evidence.
2. Choose one of the five labels and explain the deciding detail. With focus
   outside text fields, keys 1–5 select a label and focus the explanation.
   J and K move between pairs. Ctrl or Command + Enter visits the next unfinished pair.
3. Use **Save draft** or Ctrl or Command + S frequently. Reopen the downloaded
   JSON to resume at the first unfinished pair. Browser storage stays empty.
   Verify your download before closing the tab or switching files.
4. Once every pair has a label and explanation, **Download review** and return
   the file through the approved private channel. Keep it out of source control.
   The organizer uses the finished downloads as `a.json` and `b.json` below.

The command-line workflow also accepts packets with `reviewer`, `label` and
`rationale` filled in directly. Leave IDs and decision text unchanged.

| Label | Question |
| --- | --- |
| `contradiction` | Are two live positions incompatible under the same conditions? |
| `supersession` | Does the later position replace the earlier one? |
| `related_not_contradicting` | Can both positions hold despite a shared topic? |
| `unrelated` | Do the decisions address different questions? |
| `insufficient` | Is the evidence inadequate? |

```sh
D="$W/study"
python3 scripts/conflict_study.py adjudicate "$D/study.json" "$D/a.json" "$D/b.json" \
  --out "$D/first.json"
```

If the command reports completion, use `first.json` as `ratings.json`. Otherwise
give only `first.json` to a third authorized reviewer. Open it in the same
form and use their completed download as `c.json`. Their independent rating
settles each disputed pair. Then run the following command.

```sh
python3 scripts/conflict_study.py adjudicate "$D/study.json" "$D/a.json" "$D/b.json" \
  "$D/c.json" --out "$D/ratings.json"
```

The ratings file retains individual judgments and rationales. Reviewers self-identify.
Checksums detect accidental edits. Control access and verify identities separately.
For calibration or a self-contained run, use
`python3 scripts/conflict_study.py report "$D/study.json" "$D/ratings.json" --out "$D/report.json"`.

## Replay one intervention

Generate the call plan before looking at the human labels. Each arm shares the same
maximum number of calls **per split**. Pairs are visited in deterministic blind-ID
order. A newly retrieved pair can displace another when the budget runs out.

```sh
python3 scripts/conflict_study.py plan "$D/study.json" --budget 100 --union --out "$D/plan.json"
python3 scripts/conflict_study.py predict "$D/plan.json" --judge "$LOCAL_JUDGE" \
  --prompt "$PROMPT_FILE" --model "$MODEL_VERSION" --timeout 30 --max-calls 400 \
  --out "$D/verdicts.json"
python3 scripts/conflict_study.py report "$D/study.json" "$D/ratings.json" \
  --baseline "$D/verdicts.json" --budget 100 --union --out "$D/union.json"
```

- **Retrieval** uses `--union` to add same-project canonical binding collisions.
- **Suppression** replaces `--union` in both commands with, for example,
  `--disable-rule confidence_floor`. Only that recorded rejection is bypassed.
  This isolates the effect of sending those pairs directly to the frozen judge.
- **Validator** omits both flags from the plan. Run the same plan twice with different
  prompt files and output names. Use `--challenger "$D/second.json"` in the report
  instead of `--union`. Both validators must cover exactly the same candidates.

Use `predict` only with a trusted local executable in an isolated offline environment.
The operating system controls its permissions. It receives a JSON object with `model`, `prompt`
and `text` on stdin per pair, and returns a JSON object such as
`{"result":"contradiction","cost_usd":0}` on stdout. Valid results are `contradiction`,
`other`, `timeout`, and `error`. The child receives only the system PATH.
A timeout, nonzero exit or malformed reply records an incomplete run and zero
reported local cost. The explicit total limit covers the deduplicated union of
both arms and both splits. The tool never retries. To replay cached results,
populate a copy of the plan with model and prompt versions and every call's
result and nonnegative cost instead.

## Interpret a report

Read `test` separately from `development`. The `funnel` section shows candidate
precision and recall immediately after retrieval and after structural suppression.
Both recall denominators include missed positives outside retrieval.
Inspect `misses` for each human-confirmed
contradiction lost by either arm and `changes_by_baseline_outcome` for incremental
true positives, false alarms, calls and cost. A timeout or exhausted budget can
cause a miss. Insufficient labels are counted separately. Undefined rates are null.

Population totals and rates use inverse within-stratum inclusion probabilities.
For the separate suppression audit, the weight also divides by the original
suppression sampling rate. The all-pairs estimate already covers unlogged pairs.
Cost and call counts are for the replayed sample. The weighted estimates describe
that sampling frame under the simulated budget. They cannot establish production recall.

Rates include approximate Wilson 95% intervals using Kish effective sample size.
The paired bootstrap resamples whole projects 1,000 times using the same draw for
both arms. Fewer than two projects or undefined bootstrap denominators leave an
interval unavailable. Few projects can still give unstable estimates.

Hold changes when the sample is inconclusive, partially observed, incomplete,
or one measured rate regresses. A positive screen requires separated Wilson bands
and a positive paired lower bound for an improved rate. Review costs and replicate
on independent projects before changing defaults. The tool never authorizes rollout.
