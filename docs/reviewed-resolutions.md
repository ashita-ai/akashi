# Reviewing and Undoing Conflict Resolutions

When running with services, Akashi records a **review batch** whenever you resolve a conflict, dismiss a false positive, or reconcile two decisions with a synthesis choice. Open **Conflicts → Your reviews** (or click **View or undo** right after saving) to inspect your latest 100 reviews and undo a mistake safely.

| Action | Effect on original decisions | Undo behavior |
| --- | --- | --- |
| **Resolve single pair** | Marks the pair `resolved` with an optional winner; originals stay active. | Reopens unchanged conflicts and removes unchanged review labels. |
| **Cascade (`Also resolve`)** | Resolves eligible related conflicts in the same project after you inspect a preview token. | Reopens unchanged members; skips any member edited independently afterward. |
| **Reconcile (synthesis)** | Records a new decision; optionally retires both originals (`replace_both`) after previewing closed conflicts. | Atomic all-or-nothing undo: retracts the synthesis, restores retired originals, and reopens affected conflicts unless a later dependency blocks it. |
| **Dismiss (`false_positive`)** | Marks the pair `false_positive` without picking a winner. | Reopens the pair if unchanged. |

*(Access to both sides of every pair in a batch is required for it to appear in **Your reviews**. Legacy writes without a `review` object and automated resolutions do not create review batches.)*

## Before saving

Choose a winner to resolve just the selected pair. Select **Also resolve** to
preview the [eligible related conflicts](conflicts.md#resolution-methods).
Compare the proposed winner with the other outcome in each row. The percentages
measure cosine similarity to your pick. They cannot tell you which side is right. Open the
linked conflicts for more context. Switching winners clears cascade consent.

**Reconcile** records a new decision. By default it keeps both originals active.
Replacing both retires them and closes other open conflicts involving either one,
including conflicts outside the current group. The preview lists these closures
without assigning winners. You can cancel without changing the decisions.

A project link lets the detector compare decisions across projects. Reviewed
cascades and replacements require one project across the affected pairs.
Two unscoped decisions count as a match. If only one side has a project,
resolve the pair directly, dismiss it, or reconcile while keeping both
originals. The same options work for linked projects. A reconciliation inherits
the current project when both sides agree or only one has a project. If the
two named projects differ, the reconciliation stays unscoped.

If another reviewer changes the impact or is editing an affected pair, refresh
the preview and read it again. If any pair is inaccessible, the server blocks
the batch. You can still resolve the original pair alone if you have access.

## How feedback changes the next check

When an agent observes the result of a decision, it can use `akashi_assess`
to record `correct`, `partially_correct` or `incorrect`. Record what happened
in the notes. Send another assessment from the same agent to correct a mistake.
The history keeps both entries. Search and citation advice use the latest
direct assessment from each reviewer.

| Feedback on a decision | Effect in `akashi_check` |
| --- | --- |
| No direct assessment | A matching decision can be cited if it passes the other checks. |
| One reviewer marks it incorrect | The decision remains searchable. The warning takes priority over citation counts. |
| Another agent cites it | The automatic event cannot overturn the warning. |
| The original reviewer corrects the verdict | The warning clears. The decision can qualify for a citation again. |
| A second reviewer disagrees | A tie, like partial feedback alone, withholds the citation hint. |

A majority of `correct` assessments clears the feedback warning. An open
dispute or an earlier loss can still prevent a citation. A check follows only
a visible recorded winner. Similar outcomes from other agents provide context.
Matching language does not establish which rule is right.

Run `go test -tags lite ./internal/journey -run TestLiteFeedbackCorrection`
to replay all five states with synthetic decisions and a temporary database.

## Undo

Confirm **Undo** in **Your reviews**. Only the original reviewer can do this.

- A single review or ordinary cascade reopens unchanged conflicts and reports
  how many members it skipped. Later edits to a note or label protect that member.
  Independent annotations survive. Undo removes labels created by the review
  only when they are still unchanged. A batch can be undone only once.
- A reconciliation is indivisible. Undo retracts the new decision, restores
  any originals retired by that review and reopens the affected conflicts together.
  A later dependency such as another conflict, revision, assessment or precedent
  can block the whole operation. The audit trail retains both actions.
- A later retirement of either side marks a pair as changed. History omits
  reviews involving an erased decision or an erased reconciliation.
- If nothing is safe to undo, the server declines the request. The version checks
  are conservative. Even a later database update that writes the same value can
  invalidate a guard. Refresh history to check the current state.

## API

Both resolution endpoints opt in with a `review` object. A single review
can send `{"status":"resolved","review":{"active_ms":4200}}` to
`PATCH /v1/conflicts/{id}`. Omitted `cascade` means false for reviewed writes.
Clients that omit `review` retain the [legacy behavior](conflicts.md#resolution-methods).

For a cascade, first call `POST /v1/conflicts/{id}/preview` with
`{"winning_decision_id":"<winner-uuid>"}`. Inspect `data.related`. Include
`data.token` when saving with `PATCH /v1/conflicts/{id}`.

```json
{
  "status": "resolved",
  "winning_decision_id": "<winner-uuid>",
  "cascade": true,
  "review": {"active_ms": 4200, "preview_token": "<token>"}
}
```

For replacement, preview with `{"replace_both":true}` and then send the following
body to `POST /v1/conflicts/{id}/adjudicate`.

```json
{
  "outcome": "Keep the ledger in PostgreSQL and rebuild the read model from it.",
  "supersedes": ["<decision-a-uuid>", "<decision-b-uuid>"],
  "review": {"active_ms": 12500, "preview_token": "<token>"}
}
```

The server checks the token and permissions again on save. HTTP 409 means the
review is stale or unsafe to apply. For `REVIEW_SCOPE_CONFLICT`, switch to a
direct review. The requested batch spans projects, includes a retired
dependent decision, or the cascade no longer matches the original owners.
For a stale preview, refresh it and check the changes before saving.
A successful save returns
`data.resolution_batch_id`. List receipts with `GET /v1/resolution-batches`.
Send `POST /v1/resolution-batches/{batch}/undo` to undo a review and inspect
`data.reopened` and `data.skipped`. See the [OpenAPI contract](https://github.com/ashita-ai/akashi/blob/main/api/openapi.yaml).

## Reading the metrics

Filtering by review type recomputes the summary over the visible records.

- Active time is a client estimate for saved reviews. It excludes hidden or
  unfocused time and caps each idle interval at one minute. Dismissals and
  later-undone reviews still consumed time. Abandoned sessions are absent.
- Confirmed pairs count distinct directly reviewed conflict IDs with a genuine
  label, recorded time and an unchanged, still-resolved batch. A winner can
  supply this label. It represents reviewer feedback. Use the [blind study](conflict-study.md)
  for independent validation. The hourly rate appears after one recorded minute.
- After 30 days, a review counts as reopened if any member has a visible linked
  recurrence during that window. Dismissals and undone reviews are excluded.
  Median elapsed time from detection to resolution uses the original pair in
  unchanged batches with no recurrence in the window. **Pending** means there
  is no eligible observation yet.
