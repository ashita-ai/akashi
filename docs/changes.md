# Catch up on a project

Open **Changes** in the dashboard. Choose your project and a date. The link
keeps that selection. The date uses the browser's local calendar, including
days when the clocks change. Refresh for a new snapshot.

Suppose you were away when the team changed invoice retention. Start with
**Needs review**. Two live decisions specifying different retention periods
for the same invoices may conflict. A proposed replacement means someone
or a detector found evidence that one rule could take the other's place.
Both are still active. Review the entire text, especially exceptions about
which customers, environments or dates the rule covers.

In **Decision changes**, follow the original and replacement to their
source decisions. Short edits inside similar wording are highlighted.
An ellipsis marks omitted context. A retired replacement can itself have a
successor. Check the revision history before relying on it. **Retracted**
marks a decision withdrawn that day, even if it was recorded earlier.
Stop applying that decision. A retraction alone does not name a replacement.

**Closed conflicts** can include automatic closures when a source was
retired. A winner appears only if one was recorded. **Recorded decisions**
includes backdated entries on the day Akashi recorded them. One decision
can appear in several sections. The counts describe entries in that
section, so adding them together will double-count some decisions.

## How a replacement becomes current

- When you are explicitly replacing an identified decision, trace the
  successor with `supersedes_id`. The trace retires the predecessor.
- For a citation, use `precedent_ref`. A citation alone leaves the original
  active. In either setup, Akashi can suggest a replacement without an
  embedding service when the outcome or `precedent_reason` starts with a
  direct statement such as “This replaces the cited decision.” The two current
  decisions must share an author, a named project and a decision type.
- With services, the detector can also suggest links from a judge's
  verdict or a shared ticket. Topic similarity describes how closely the
  subjects match. It cannot tell you how likely a replacement is to be correct. A later
  timestamp alone does not establish which decision is authoritative.
- Use `akashi_check` to inspect proposals on returned decisions. In the
  dashboard, **Review replacement** shows the two full outcomes. Confirming
  retires the identified predecessor and closes its open conflicts. Use
  **Dismiss** to remove the proposal while leaving both decisions active.
  Direct confirmations have no one-click undo. Tracing a fresh copy creates
  another decision.

## Scope and timing

This is an on-demand snapshot of what Akashi knows now about one day.
It does not send mail or preserve an immutable record of past inboxes.
Pending items appear on their detection or suggestion day while actionable.
Confirming an older suggestion moves it to the day's changes when the
prior decision is retired, no earlier than recording the replacement.
Undoing a review removes its replacement from the digest. Revising a
restored decision later shows only the new replacement.
Dismissing a proposal removes it. Check **Conflicts** for older open work.

The daily endpoint includes up to 100 entries. It prioritizes review,
then transitions and closures, then recorded decisions. A banner marks
partial results. Reader grants, the project filter and erasures apply
to both sources of each pair before the limit. For a cross-project pair,
choose **All projects** if you have access to both sources.

`GET /v1/changes` takes an inclusive `from`, an exclusive `to` and optional
`project`. Send explicit RFC 3339 offsets or UTC instants for consecutive
local midnights. The interval may be at most 26 hours. For example,
November 2, 2025 in Los Angeles spans 25 hours.

```http
GET /v1/changes?from=2025-11-02T07:00:00Z&to=2025-11-03T08:00:00Z&project=billing
```

See the [OpenAPI contract](../api/openapi.yaml) for response fields and
[reviewed resolutions](reviewed-resolutions.md) for resolving disagreements.
