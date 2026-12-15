# Recover failed conflict scoring

Akashi records each external pair score or LLM validation in PostgreSQL.
A validator outage leaves the affected pair in the retry queue. The original
decision can finish discovery, so the outage cannot block later decisions
behind it. A completed positive or negative verdict is reused when either
decision rediscovers the pair. The self-contained setup checks text and
declared settings locally, without a validation queue.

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

## Version and delivery guarantees

The key combines organization, ordered decision IDs and a version digest.
The digest includes the validator model names, cascade order, base prompt,
scoring thresholds and implementation revision. A custom scorer may implement
`ScorerVersion() string` to identify its model and prompt. Otherwise its Go
type identifies it. Change that version when the underlying judge changes.

Each worker only consumes its own version's retries. Changing versions does
not automatically revalidate historical decisions. Restore a compatible
worker before replaying old work. A forced global rescore clears the current
version's ledger and can incur new charges across organizations.

The lease prevents concurrent claims. The default five-minute
pair budget grows to accommodate configured provider deadlines, including
both stages of a cascade. A worker crash after a provider responds but
before PostgreSQL records completion can cause another call. Conflict writes
remain idempotent by decision pair. The ledger does not guarantee exactly-once
billing across that boundary.
