# Checking Decisions and Following Citations

Before making a consequential change, an agent calls `akashi_check` (or `akashi-local check` from the terminal) to find relevant precedents, active conflicts, and prior review rulings.

This guide explains how to query effectively, how Akashi matches different kinds of inputs, and when to trust a suggested citation (`precedent_ref_hint`).

---

## Choosing the Right Query

Pass the **project name** and the most specific subject you have:

| What you know | Example call | How Akashi searches |
| --- | --- | --- |
| **Topic or question** | `akashi_check(project="library", query="archive exports")` | Vector search (if enabled) or full-text search with word-overlap fallback. |
| **Exact setting name** | `akashi_check(project="library", query="cache.ttl")` | Matches active decisions that declared that setting in `bindings`, even if the name is absent from prose. |
| **Work item / ticket** | `akashi_check(project="library", query="BOOK-42")` | Matches the whole ticket key (case-insensitive) in task title, Git branch, outcome, and rationale. |
| **PR or issue number** | `akashi_check(project="library", query="#42")` | Matches `#42` (or `issue-42`) as a distinct token in the owning project. |
| **File path** | `akashi_check(project="library", query="internal/desk/reserve.go")` | Finds decisions citing that path in text or `evidence_files`. |
| **Specific decision ID** | `akashi_check(query="<full-uuid>")` | Looks up that exact active decision directly (works across projects you can access). |
| **Recent activity only** | `akashi_check(project="library")` | Omits `query` to browse recent decisions chronologically (no citation hints). |
| **Topic + recent handoff** | `akashi_check(project="library", query="archive exports", resume=true)` | Returns topic matches first, then fills spare slots with recent project activity. |

---

## How Each Lookup Mode Works

### 1. Topic search and partial matches

For a topic query like `"archive exports"` or `"Qdrant pgvector"`, Akashi searches semantic vectors (when configured) and falls back to full-text / word-overlap matching across the outcome, rationale, and task title.

- **Grouped repeats:** In concise mode, repeated identical statements from the same author, rationale, and context are grouped. `occurrences` tells you how many rows a displayed entry represents, and `relevant_count` counts the displayed rows. A repeated statement does not count as independent approval. Pass `format="full"` to inspect individual rows.
- **Partial matches (`partial_match: true`):** When Akashi falls back to word overlap—or when a multi-word topic is only mentioned incidentally in the rationale—it flags the hit with `partial_match: true` and omits `precedent_ref_hint`. In concise replies, the first outcome stays intact while later partial matches may be truncated at 200 characters (`outcome_truncated: true`). Re-run with `format="full"` to read any exceptions before acting.

### 2. Declared settings (`bindings`)

Pass the exact setting name (such as `cache.ttl` or `export.concurrency`). Akashi matches active decisions that explicitly declared that setting in `bindings`, and displays the matching `bindings` entry in the concise reply.

- **Naming normalization:** `cache.ttl`, `cache_ttl`, and `CacheTTL` match the same structured setting. Prose labels like `"Cache lifetime"` require the exact spelling and are treated as leads only—prefer structured dotted names so declarations compare cleanly across agents.
- **Scopes and numeric indices are literal:** `cache.ttl[zone.2]` and `cache.ttl[zone.3]` are distinct settings, and `cache.<zone>.ttl` matches only that literal template.
- **Fallback:** If no active decisions declare that setting, Akashi falls back to ordinary text search.

### 3. Work items, PRs, and issues

- **Ticket keys (`BOOK-42`):** Use uppercase keys. Akashi matches whole identifiers (`BOOK-42` will not match `BOOK-421`). Natural questions like `"Why did BOOK-42 change?"` check the exact task title first, then the ticket key within the same project. For unambiguous tickets, a miss stays empty rather than substituting a similar issue. (Technical terms that look like keys, such as `SHA-256`, still fall back to general search.)
- **PR and issue markers (`#42`, `issue-42`):** Preserves the spelling of the marker, so `#42` and `issue-42` are searched separately. Always specify the owning `project`; a shared number alone never proves two decisions are related.
- Ticket and issue matches never carry an automatic citation hint because multiple decisions often share the same ticket.

### 4. File paths

Pass a repository-relative path with forward slashes (for example `internal/desk/reserve.go`, `./internal/desk/reserve.go`, `internal/desk/reserve.go:27:5`, `internal/desk/reserve.go#L27-L29`, or root-level `README.md`).

- Questions like `"What changed in internal/desk/reserve.go?"` extract a single path containing a directory and no spaces (backticks and line numbers are optional). To compare multiple files, run one check per file.
- File lookups match recorded references and `evidence_files` without opening the file on disk.
- Hits always carry `partial_match: true` and no `precedent_ref_hint`. When a path misses, explicit paths like `src/read.go` exclude unrelated text matches such as `src/read.go.bak`.

### 5. Resuming work (`resume=true`)

Pass `resume=true` alongside a `query` and a single `project` when picking up an ongoing thread of work:

```text
akashi_check(project="library", query="archive exports", resume=true)
```

- Query matches appear first in `decisions`.
- Unused slots in `recent_activity` are filled from the latest two pages of the same project (10 records at the default limit of 5): human/agent decisions newest first, followed by automatic commit traces (`"source": "auto-hook"` with trailing Git bylines stripped).
- `has_precedent`, `action_needed`, `conflicts`, and `precedent_ref_hint` still describe **only the query matches**, not `recent_activity`.
- If the project history changes concurrently while combining both lists, Akashi retries once and then returns `"project history changed during resume"` so you can safely repeat the check.

### 6. Looking up a single decision by UUID

Pass a full hyphenated UUID as the entire `query` (e.g. `akashi-local check <uuid>` or `akashi_check(query="<uuid>")`) to follow a citation directly. This works across any project you are authorized to read and skips text search and citation hints. Retired, erased, unauthorized, or out-of-filter IDs return zero matches.

---

## Understanding Citation Hints and Review Verdicts

In a concise `akashi_check` reply:

- `has_precedent: true` means matching history exists.
- `precedent_ref_hint` is a **suggestion**, not a mandate. Only pass it as `precedent_ref` to `akashi_trace` if that decision actually influenced your choice. A missing hint is normal and valid.
- An MCP reply cannot enforce writes on its own—see [`examples/python/setting_guard.py`](https://github.com/ashita-ai/akashi/blob/main/examples/python/setting_guard.py) for how a host application can verify a proposed value and citation before applying a change.

### How conflict reviews affect `precedent_ref_hint`

Suppose a reviewer chose a 15-minute cache lifetime over a newer 60-minute proposal. Both records remain searchable so future agents can see the full history:

| Review state | What `akashi_check` does |
| --- | --- |
| **Conflict is open** | Neither side receives a `precedent_ref_hint`; `action_needed` warns you to resolve or escalate. |
| **Resolved with a winner (both sides matched)** | `precedent_ref_hint` points to the winning decision (if eligible). |
| **Resolved with a winner (only losing side matched)** | Sets `action_needed`, flags the override in `prior_resolutions` (with `conflict_id`), and withholds `precedent_ref_hint`. Inspect `akashi_conflicts(status="resolved")` to verify the winning decision before citing it. |
| **Reconciled (synthesis decision replaced both)** | Follow `resolution_decision_id` on the resolved pair to inspect the replacement decision. |
| **Closed without a winner** | Neither side is approved; checking either asks for verification. |
| **Dismissed as `false_positive`** | Both sides remain eligible. (For two conflicting declared values on the same setting, dismissal alone still does not pick a single value.) |

### How assessments and citation volume affect hints

- **Direct assessments:** If a decision has direct feedback from `akashi_assess`, Akashi suggests it only when a strict majority of assessors marked it `correct`. Mixed, negative, or partial verdicts suppress the hint so you verify the details first.
- **Citation cap:** Ordinary topic searches stop auto-suggesting a precedent once it has more than five visible active citations (to avoid rubber-stamping stale defaults). Exact declared-setting lookups can still recommend a reviewed winner when the losing declaration is also visible and no newer dispute exists.

---

## Warnings You Must Check Before Acting

Never treat an empty conflict list or a prior ruling as proof of safety without checking these response flags:

| Field | What it means | What to do |
| --- | --- | --- |
| `action_needed` | Open conflicts, overridden rules, or incomplete coverage require attention. | Read the conflicts or `prior_resolutions` before deciding. |
| `winner_warning` | A prior winning decision later lost another review, faces a new open conflict, or received negative direct feedback. | Verify which rule currently applies before following the old winner. |
| `scoring_warning` | Background or local conflict scoring failed or was incomplete for some pairs. | Inspect the relevant decisions directly; see [Scoring Retries](scoring-retries.md). |
| `conflicts_unavailable` | The conflict lookup failed during `akashi_check`. | Retry before relying on the result. |
| `assessment_unavailable` | Direct feedback lookup failed during vector search. | Verify the decision's current status before relying on it. |

### Checking conflict scope with `akashi_conflicts`

When inspecting conflicts directly via `akashi_conflicts`:

- Check `project_scope` (`explicit`, `inferred`, or `all`) and `status_filter` (defaults to `open`). An empty page applies only to those filters.
- `total` counts **conflict groups** on the page; `open_pairs_in_groups` counts the **individual open pairs** inside them.
- If `has_more` is `true`, increase `limit` (up to 100) or narrow your filters.
- Concise replies show one representative pair per group. Call with `format="full"` to inspect every open pair in a group before resolving it.
