# Recovering Failed Conflict Scoring

!!! info "Operator playbook"
    Use this guide when `akashi_conflicts` or `akashi_check` returns a `scoring_warning`, or after an Ollama/OpenAI outage or model change. It applies only when running **with services** (PostgreSQL + LLM validation); the self-contained SQLite setup checks text and declared settings locally without a retry queue.

Akashi records every external pair validation in PostgreSQL (`conflict_scoring_pairs`). If a validator call fails or times out, the pair enters a retry queue so the outage never blocks subsequent traces. Completed verdicts (positive or negative) are cached per scorer version and reused automatically.

## Inspect pending work

Use a database operator account with access to the target deployment. The
following command reads one organization. Set `ORG_ID` to its UUID. The
result contains IDs, timestamps, counts and short error classes. The ledger
stores no decision text, prompts, provider responses or raw errors.

```sh
psql -X "$DATABASE_URL" -v org_id="$ORG_ID" -f scripts/scoring-retries.sql
```

| Status | What happens next |
| --- | --- |
| `running` | One worker holds a lease of at least ten minutes. An abandoned attempt is eligible for recovery after that deadline. |
| `retry` | A background sweep can claim the pair at or after `next_attempt_at`. |
| `exhausted` | The fifth attempt failed or its lease expired. The pair waits for operator action. |
| `complete` | No further validation is due. The default listing omits these rows. |

The first failure schedules a retry after one minute. The next delays are
two, four and eight minutes. These are minimum delays. The service checks on
startup and on the conflict backfill interval, five minutes by default.
The worker fetches the two current decisions directly, even if their project
has accumulated newer candidates or they have aged out of the normal
backfill window. It skips retired decisions and pairs whose projects no
longer share conflict scope. Purging a decision removes its ledger entries.

## Replay one exhausted pair

Check the failure class first. Restore provider access or correct the
persistence issue before authorizing more calls. Copy both IDs in their
listed order and the exact scorer version from the listing.

```sh
psql -X "$DATABASE_URL" -v org_id="$ORG_ID" \
  -v decision_a_id="$DECISION_A_ID" -v decision_b_id="$DECISION_B_ID" \
  -v scorer_version="$SCORER_VERSION" -v replay=on \
  -f scripts/scoring-retries.sql
```

`UPDATE 1` gives this pair a new budget of five attempts and makes the first
one due immediately. A matching worker picks it up on the next sweep.
`UPDATE 0` means the key did not match an exhausted pair with two active
decisions. Repeating the command while the pair is pending has no effect.
Check the listing again after the sweep. An absent row normally means the
work completed. A completed pair need not produce a conflict.

## Why an empty queue can be incomplete

A green health check verifies the running service. It cannot establish that
the configured models still accept requests. An empty list says there are
no recorded conflicts matching the caller’s filters and grants. Discovery
can finish while selected pairs still await validation.

On open or unfiltered conflict lists, `akashi_conflicts` and
`GET /v1/conflict-groups` return `scoring_warning` if an accessible pair
has an unfinished retry, exhausted attempt or overdue lease without a later
completion. The check covers both owners, project, decision type and kind.
A failed comparison has no severity, category or detection date yet. The
warning can therefore appear even when those filters exclude all results.
An unavailable diagnostic also returns a warning. Neither warning reveals
pair IDs or provider responses.

On `akashi_check` and HTTP checks, the warning applies to the leading
match or its visible reviewed winner. Concise replies set `action_needed`
and omit `precedent_ref_hint`. Verify the rule before relying on it.
Successful recovery clears the warning. An absent warning cannot prove
that every possible pair was selected.

For `model_unavailable`, check the model named in the server log and the
provider account’s access. Check both `AKASHI_CONFLICT_SCREEN_MODEL` and
`AKASHI_CONFLICT_OPENAI_MODEL`. Setting extraction also uses the screen
model unless `AKASHI_CONFLICT_BINDING_MODEL` overrides it. Older versions
may record this error as `validation`.

## Replay after replacing a model

Each scorer consumes only its own version. First stop workers using the
retired configuration. Verify the new provider with a known disagreement
and a compatible pair. Get `TARGET_VERSION` from the replacement worker’s
`conflict scoring: retry worker configured` startup log. Use the old row’s
version for `SCORER_VERSION`. Start with one previously failed pair.

```sh
psql -X "$DATABASE_URL" -v org_id="$ORG_ID" \
  -v decision_a_id="$DECISION_A_ID" -v decision_b_id="$DECISION_B_ID" \
  -v scorer_version="$SCORER_VERSION" -v target_version="$TARGET_VERSION" \
  -v replay=on -f scripts/scoring-retries.sql
```

`INSERT 0 1` schedules the same input direction under the new version.
This authorizes up to five attempts. The source row must be in `retry` or
`exhausted` with at least one previous attempt and two active, unerased
decisions. Repeating the command leaves existing target work untouched.
The old row stays visible for audit. Look for `complete` on the target
version before scheduling more work. Model replacement does not backfill
settings that extraction missed at write time.

```sql
SELECT scorer_version, status, attempts, last_error, updated_at
FROM conflict_scoring_pairs
WHERE org_id = :'org_id'::uuid
  AND decision_a_id = :'decision_a_id'::uuid
  AND decision_b_id = :'decision_b_id'::uuid
ORDER BY updated_at DESC;
```

## Version and delivery guarantees

The key combines organization, ordered decision IDs and a version digest.
The digest includes the validator model names, cascade order, base prompt,
scoring thresholds and implementation revision. A custom scorer may implement
`ScorerVersion() string` to identify its model and prompt. Otherwise its Go
type identifies it. Change that version when the underlying judge changes.

Each worker only consumes its own version's retries. Changing versions does
not automatically revalidate historical decisions. Use a compatible worker or explicitly
schedule a failed pair under the replacement version. A forced global rescore clears the current
version's ledger and can incur new charges across organizations.

The lease prevents concurrent claims. The default five-minute
pair budget grows to accommodate configured provider deadlines, including
both stages of a cascade. A worker crash after a provider responds but
before PostgreSQL records completion can cause another call. Conflict writes
remain idempotent by decision pair. The ledger does not guarantee exactly-once
billing across that boundary.
