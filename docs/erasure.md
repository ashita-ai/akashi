# GDPR Tombstone Erasure

Akashi supports GDPR Article 17 "right to be forgotten" via in-place tombstone erasure.
This scrubs PII from a decision without deleting the row, preserving the audit chain
while removing personal data.

## How it works

```
POST /v1/decisions/{id}/erase
```

**Required role:** `org_owner`

**Request body (optional):**

```json
{
  "reason": "Request ER-2026-0042"
}
```

Use an opaque request ID for the reason. The audit trail preserves this
field, so keep names, email addresses and decision text out of it.

### What gets scrubbed

| Field | Erased value |
|-------|-------------|
| `outcome` | `"[erased]"` |
| `reasoning` | `"[erased]"` |
| `embedding` | `NULL` |
| `outcome_embedding` | `NULL` |
| `content_hash` | Recomputed over scrubbed fields |
| Alternative `label` | `"[erased]"` |
| Alternative `rejection_reason` | `"[erased]"` |
| Evidence `content` | `"[erased]"` |
| Evidence `source_uri` | `NULL` |
| Evidence `embedding` | `NULL` |
| Claim `claim_text` | `"[erased]"` |
| Claim `embedding` | `NULL` |
| Decision `precedent_reason` | `NULL` |
| Decision bindings | Removed |
| Conflict outcome for the erased side | `"[erased]"` |
| Conflict claim for the erased side | `NULL` |
| Generated explanation and disputed question for the pair | `NULL` |
| Supersession suggestion reason for the pair | `NULL` |

Claims (`decision_claims`) are sentence-level statements derived from the outcome and
reasoning, so they carry the same PII as the text they were extracted from and are scrubbed
in the same transaction. The response reports how many rows of each kind were affected.

After erasure, `GET /v1/decisions/{id}/assessments` omits the assessment
notes, which may quote the original decision, while keeping the verdicts
and timestamps. The underlying assessment rows are immutable, so original
notes remain in storage and historical database backups.

### Upgrading (Migration 116)

PostgreSQL migration 116 backfills scrubbing for earlier erasures and clears
legacy generated group topic labels (the API now derives group topics from
the visible representative on read). Reviewer notes and audit history are
preserved. Drain older scoring workers before applying migration 116 and
restart them on the matching server build; expect brief write pauses while
PostgreSQL builds the conflict index.

### Response

```json
{
  "decision_id": "…",
  "erased_at": "2026-08-13T04:21:00Z",
  "original_hash": "…",
  "erased_hash": "…",
  "alternatives_erased": 3,
  "evidence_erased": 2,
  "claims_erased": 5
}
```

Like every JSON response, this arrives wrapped in the standard `{"data": …, "meta": …}`
envelope.

### What is preserved

- Decision ID, timestamps, `valid_from`/`valid_to`, `transaction_time`
- Decision type, confidence score, agent ID, org ID
- The fact that a decision existed (structural metadata)
- The audit trail entry recording the erasure itself

### Audit trail

Each erasure creates:

1. A row in `decision_erasures` with the original content hash, erased content hash,
   the erasing agent, and the reason.
2. A `DecisionErased` event in the `agent_events` hypertable.
3. A mutation audit entry capturing before/after state.
4. A search outbox deletion (removes the decision from Qdrant).

## Retention and agent deletion

A retention purge preserves erased rows and their immutable erasure evidence.
Other eligible decisions can still be purged. Deleting an agent who owns an
erased decision returns HTTP 409 and leaves the account and credentials intact.
Revoke keys separately if access must end. See the
[operator checklist](runbook.md#retention-purge-checklist).

## Legal holds

If a decision is covered by an active legal hold, erasure is blocked with `409 Conflict`.
Legal holds take precedence over erasure requests. Resolve the hold first, then retry.

```
POST /v1/retention/hold     # Create a legal hold (admin)
DELETE /v1/retention/hold/{id}  # Release a legal hold (admin)
```

## Error responses

| Status | Condition |
|--------|-----------|
| `404 Not Found` | Decision does not exist |
| `409 Conflict` | Decision already erased, or active legal hold exists |
| `403 Forbidden` | Caller does not have `org_owner` role |

Erasure is idempotent in the sense that a second call returns `409` with a clear message
rather than silently succeeding — the original erasure audit record is already in place.

## Verification

After erasure, `GET /v1/verify/{id}` returns:

```json
{
  "decision_id": "…",
  "status": "erased",
  "valid": true,
  "content_hash": "…",
  "original_hash": "…",
  "erased_at": "2026-08-13T04:21:00Z",
  "erased_by": "compliance-agent"
}
```

`content_hash` is the hash recomputed over the scrubbed fields; `original_hash` is what it
was before. `valid: true` means the stored hash still matches the stored (scrubbed) content
— the erasure was applied correctly and the chain is intact. Note the erased branch reports
`valid`, not the `verified` field used by the non-erased branches.

## Operational notes

- Erasure is a **single transaction** — either everything is scrubbed or nothing is.
  The transaction sets a session-local variable (`akashi.erasure_in_progress`) to bypass
  the immutability trigger that normally prevents decision mutation.
- Erased decisions are removed from Qdrant via the search outbox, so they no longer
  appear in semantic search results.
- Erased decisions still appear in `GET /v1/decisions/{id}` with `[erased]` placeholder
  text — the row is not deleted.
- The `reason` field is optional but recommended for compliance audit trails.
