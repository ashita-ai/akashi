# Catch Up on Daily Changes

Open **Changes** in the dashboard and select a project and date (using your browser's local calendar, including DST transition days). The URL preserves your selection so you can share or bookmark it.

## Reading the four sections

Suppose you were away when the team updated invoice retention. Work through the page from top to bottom:

| Section | What it shows | What to do |
| --- | --- | --- |
| **Needs review** | Active conflicts and proposed replacements where both decisions are still live. | Read the full outcomes (including scope/customer/environment exceptions), then resolve, confirm, or dismiss. |
| **Decision changes** | Confirmed replacements (with inline diff highlights) and **Retracted** decisions withdrawn that day. | Follow links to check whether a replacement was itself superseded. Stop applying retracted decisions. |
| **Closed conflicts** | Conflicts resolved, dismissed, or auto-closed when a source was retired. | Check the recorded winner (if any) and resolution note. |
| **Recorded decisions** | New decisions recorded that day (including backdated entries on their recording date). | Scan for context; a decision can appear in more than one section, so do not sum section counts. |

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

See the [OpenAPI contract](https://github.com/ashita-ai/akashi/blob/main/api/openapi.yaml) for response fields and
[reviewed resolutions](reviewed-resolutions.md) for resolving disagreements.
