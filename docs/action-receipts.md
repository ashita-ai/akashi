# Signed Action Receipts

!!! warning "Experimental"
    Action receipts are an optional, experimental Go package (`receipt/`) and `akashi-local receipt` CLI for multi-party cryptographic authorization checks. They are **not required** for normal Akashi decision tracing, MCP integration, or conflict resolution.

An ordinary decision can say “approved” even when the approver never saw it.
An **action receipt** links an Akashi decision to four statements signed
with separate Ed25519 keys (requester, approver, executor, and observer), leaving
ordinary traces, permissions, and reviews unchanged.

Start with the [one-process example](#try-it-offline) to see the checks.
For the full handoff, try [four disposable signers](#use-separate-signing-tools).
An auditor can [review an archived action](#review-an-archived-action)
without a live Akashi database.

Suppose a librarian approved archiving volumes A and C. At execution time
the shelf contains B and C. The count still matches. A check that includes
the volume IDs in the approved state detects the substitution.

## Try it offline

From the repository root, run these commands in Bash or Zsh. They create a
new temporary directory with a disposable database, public keys and synthetic
evidence. The demo keeps all four private keys in memory in one process.
It demonstrates the protocol. Real separation of authority requires
independent control of the keys and systems.

```sh
work=$(mktemp -d)
go build -tags lite -o "$work/akashi-local" ./cmd/akashi-local
go run ./examples/receipts "$work/demo"
(
  cd "$work/demo" || exit 1
  common=(--db local.db --policy policy.json --operation operation --state state --expected expected
          --decision "$(cat decision.id)" --request "$(cat request.id)")
  ../akashi-local receipt plan "${common[@]}"
  ../akashi-local receipt check "${common[@]}" grant.json
  ../akashi-local receipt audit "${common[@]}" --require-applied --output output --observation observation trail.json
)
```

The [sample executor](https://github.com/ashita-ai/akashi/blob/main/examples/receipts/executor.go) refuses the substituted
volumes. With the original shelf, it commits the change, request ID and
signed report in one transaction in a **separate** SQLite file, `target.db`.
The demo closes the target, reopens it, refuses a duplicate request and
recovers the report without running the operation again.
The CLI reads the **saved** precondition snapshot in this demo.
It can still return `grant_matches` for a consumed grant during its ten-minute
lifetime. Only the executor has the consumption record.

For a negative test, replace the **demo** state file with `B,C` and a newline.
Repeat the check. It exits 1. Restore `A,C` and a newline to audit the original
trail. Changing a single byte of either evidence file also fails the audit.

## What the commands establish

| Command | Meaning of exit 0 on a verification run |
|---|---|
| `plan` | A current local decision matches the scope and its stored v2 content hash. The unsigned plan identifies the intended action and inputs. |
| `check` | The request and approval signatures match the supplied plan and policy at the local clock time. The JSON status is `grant_matches`. |
| `audit` | The four signatures and supplied evidence match. The reported execution time falls inside the approval interval. Status is `trail_verified`. Read `result` separately. An authenticated failure has `result: "failed"`. |

For a predictable effect, supply `--expected FILE` in all three commands.
The plan pins the exact observation bytes **before** approval. An audit
then reports `observation_matches`. A mismatch remains auditable even if
the executor reported success. Add `--require-applied` to the audit to
exit 1 unless the executor reported `applied` and the independent
observation matches. This option requires a pinned expectation. Omit
both flags for workflows that require a separate interpretation of the
observed effect.

On a failed check the CLI writes a diagnostic to stderr and exits 1.
Incorrect usage exits 2. Help exits 0. Parse and require the expected status
for the specific command. No mode runs the operation, issues a grant, checks
a revocation service, or marks a request consumed.

The plan, check and audit modes open the existing local database read-only. Supply an
explicit `--db` in automation. A missing, superseded, erased, future-dated,
out-of-scope or hash-mismatched decision fails closed. Older records without
a matching v2 hash are ineligible. The signed request cannot predate
the decision's validity start or transaction time at whole-second resolution.
The v2 hash covers ID, type, outcome,
confidence, validity start and reasoning. The plan separately binds the
organization, project and agent. Include any material evidence, bindings,
target identity, conditions and versions in the approved operation or state
snapshot. The decision hash alone omits those extra fields.

## Integrate with an executor

Use [the Go package](https://github.com/ashita-ai/akashi/blob/main/receipt/receipt.go) from the root module. Each role
signs through a Go `crypto.Signer` using Ed25519. Keep signing keys outside
agent control. The CLI takes no private keys.

1. **Operator** supplies a trusted `receipt.Policy`. Pin the exact organization,
   project, agent, action and resource, four distinct public keys, a positive
   maximum grant duration in seconds, and any revoked request IDs. The local
   organization is the zero UUID. Load the current policy from a protected
   source. Accepting a policy from the submitter would let them select every
   key. Record which principal controls each key outside the receipt.
2. **Requester** obtains a fresh, unique request UUID and checks the exact
   operation, target, decision and state before calling `receipt.Request`.
   The action should describe a single operation. Bind versions or generations
   when a resource can change and later return to the same apparent state.
3. **Approver** reconstructs the expected plan from trusted inputs, calls
   `receipt.VerifyRequest`, inspects the evidence and decides whether to call
   `receipt.Approve`. A grant is valid from approval through the instant
   before expiry. Key replacement changes the plan's role digest. Reapprove
   under the new keys.
4. **Executor** reconstructs the plan using the actual operation bytes and
   live preconditions, checks policy freshness and calls `receipt.Check`.
   Recheck the relevant conditions, consume the request ID exactly once
   and apply the authorized operation in one transaction. Enforce this on
   every execution path. When there is an external effect, plan for retries
   and reconciliation at the receiver. Use `receipt.Record` to sign the
   reported result and output digest. Preserve failed attempts too.
5. **Observer** calls `receipt.VerifyExecution` to authenticate the reported
   attempt and measures the resulting state independently. Use
   `receipt.Observe` to sign that observation's digest and the preceding
   execution statement. Preserve the original bytes for comparison.
6. **Auditor** calls `receipt.Audit` with the trusted expected plan and policy.
   Compare the signed output and observation digests against the actual files
   as the CLI does. Decide separately whether the observation satisfies the
   expected outcome. A signed observation can contradict a reported success.
   Use `receipt.RequireApplied` for the stricter deterministic comparison.

## Use separate signing tools

Run the following from the repository root with Go, Python 3 and Node.js
installed. This [second example](https://github.com/ashita-ai/akashi/blob/main/scripts/demo_receipts.py) starts a
disposable Akashi instance over MCP. It records a deployment decision and
creates four short-lived [Node signers](https://github.com/ashita-ai/akashi/blob/main/examples/receipts/signer.mjs).
Each process generates its own key, returns one signature and exits.
No private key is written to the demo files. The same operator controls
all processes and they sign automatically. Never use these signers for
real approval.

```sh
work=$(mktemp -d)
go build -tags lite -o "$work/akashi-local" ./cmd/akashi-local
python3 scripts/demo_receipts.py "$work/akashi-local" "$work/stage"
```

The example approves a change from generation 41 to 42. It first tests a
snapshot of the old artifact at generation 43. The original approval fails.
With the original state, it stages synthetic bytes in a separate SQLite
database. The report, request ID and artifact commit together. A read-only
connection retrieves the evidence and measures the resulting state.
Open the printed link to read the generated `review.html` file.

### Sign one statement

Give each participant a trusted policy and an independently checked plan.
Keep the plan returned by `receipt plan` outside the submitter's control.
Inspect the decision, destination, operation, preconditions and expected
effect before signing. The offline commands compare files to a plan and
authenticate earlier statements. They cannot determine whether the
decision is still current.

1. Run `akashi-local receipt prepare ROLE` with the flags below. Redirect
   stdout to a file. Keep the exact bytes, including the domain prefix.
2. Have the designated signer inspect the message and sign it with
   Ed25519. Use the original bytes without prehashing, shell substitution,
   reformatting or adding a newline. Keep control of the private key.
3. Repeat the same inputs with `receipt attach ROLE --signature FILE`
   using the **raw 64-byte** signature. Attach reconstructs the statement
   and verifies the completed chain. Only pass on its JSON after exit 0.

Both commands require `--plan`, `--policy`, `--operation`, `--state`,
`--expected` if pinned and `--at` with the same event time in Unix seconds.
The previous JSON document, when required, comes after all flags.

| Role | Additional flags | Previous document | JSON from attach |
|---|---|---|---|
| `request` | None | None | Request |
| `approval` | `--expires-at SECONDS` | Request | Grant |
| `execution` | `--result applied` or `--result failed`, plus `--output FILE` | Grant | Execution |
| `observation` | `--output FILE --observation FILE` | Execution | Trail |

Approval requires a live grant interval at both steps. Execution reports
can be signed later if the reported execution time was within the interval.
An executor still needs a fresh check before acting and must prevent replay.
An observer should sign what it actually found, including disagreement.

For Go integrations, use [SigningBytes](https://github.com/ashita-ai/akashi/blob/main/receipt/signing.go) on an unsigned
outer statement. After adding the signature, call `VerifyRequest`, `Check`,
`VerifyExecution` or `Audit` as appropriate.

## Review an archived action

Continue from the four-signer example. This is also a recipe for a reviewer
who has only the eight named files.

```sh
(
  cd "$work/stage" || exit 1
  ../akashi-local receipt review --policy policy.json --plan plan.json \
    --operation candidate --state before --expected expected \
    --output output --observation observed --require-applied observation.json
)
```

`archived_trail_verified` means the signatures and evidence agree with
the supplied plan and policy. The result includes the reported event
times, expiry, file digests and SHA-256 fingerprints of all four raw
public keys. Look up who controlled each key in an independent register.
Without `--require-applied`, inspect `result` and `observation_matches`
separately. Missing `observation_matches` means no expectation was pinned.

For a printable review copy, add `--format html` before the trail filename
and redirect stdout to `review.html`. The report is self-contained. It
includes identifiers and digests, so share it only with authorized reviewers.
It is editable. Keep the signed files and rerun the verification before relying
on the report.

### Identify the key owners

Optionally add `--key-owners owners.csv` to `review` before the trail
filename. Supply a trusted register for the period under review, separate
from the signers’ submissions. Use UTF-8 CSV with header `key_sha256,owner`
and exactly one row for each of the four public keys. Use lowercase hex
fingerprints and stable owner IDs of up to 256 bytes. Row order is
irrelevant. Missing, extra or duplicate keys fail the review.

The JSON `key_owners` field contains the register digest, owner IDs by
role and `shared_owner`, which flags an exact ID shared by two or more
roles. The demo lists one operator for all four keys. Even four distinct
IDs cannot prove independent control. The owner register is external
evidence. The receipt signatures do not authenticate it. The same applies
to roles changing hands over time. Protect old snapshots and treat their
contents as potentially sensitive.

**Obtain the policy and plan independently.** Accepting both from the
submitter would let them manufacture a consistent story. Use the applicable
historical policy after key rotation. The review cannot reconstruct whether
a revocation existed at that time. It does not read decision content or
verify its original transaction time. The output explicitly sets
`current_decision_checked` to false. Use `audit` for a current local decision.
Plan retention and erasure of external files explicitly. Erasing a decision
in Akashi cannot remove copies held by other parties.

## Apply the same checks to a code change

For Akashi itself, [generate a release operation](releases.md#prepare-an-approval-for-the-release-files) from the verified inputs.

For a release, an agent thread can explain a proposed change. Keep the
conversation reference in the decision and include an immutable revision
or artifact digest in the operation. A moving branch name cannot pin the
bytes. Decide which facts the executor can check at the point of use.

| File | One release example |
|---|---|
| `operation` | Exact artifact digest, destination and rollout parameters |
| `state` | Deployment generation, current artifact digest and applicable policy version |
| `expected` | Desired artifact digest at the named destination after rollout |
| `output` | Deployment system's committed change record |
| `observation` | Artifact digest actually read at that destination by a separate principal |

Give the expected and observed files the same deterministic representation.
Keep the richer deployment record separately. If generation 41 advances
to 42 and then reverts to the old artifact at 43, a digest alone would
allow the old approval to match again. Bind the generation as well and
make the deployment conditional on it. If the deployment service cannot
do that atomically, the gap between check and action remains.

For an audit of a team, start from the execution system's independent
inventory for the period. Join by request ID. Count missing trails,
duplicate attempts, failed operations and inconsistent observations
separately. A folder of valid receipts cannot tell you which operations
never generated a receipt.

## Measure coverage across operations

Run this inside the demo directory. The demo writes one inventory row
and one signed trail. The second command simulates losing that trail.

```sh
../akashi-local receipt coverage --policy policy.json --inventory inventory.jsonl --trails trails.jsonl
touch empty.jsonl
../akashi-local receipt coverage --policy policy.json --inventory inventory.jsonl --trails empty.jsonl
```

For a real study, export **every operation** in the selected scope and
period independently from the target. Each inventory line contains one
compact `Plan` built from the trusted ledger. Each trail line contains one
compact `Trail`. Use one policy snapshot per report. Each input has limits
of 25,000 rows, 32 MiB overall and 1 MiB per document. The command refuses
an empty inventory, mixed inventory scopes or malformed lines.

Every inventory row contributes to `operations`, including repeated request
IDs. The first applicable category wins.

| Count | Interpretation |
|---|---|
| `duplicate_request` | Several ledger entries share the request ID. Inspect all of them. |
| `missing` | No trail claims this request. |
| `duplicate_trail` | Multiple reports claim the request. No winner is inferred. |
| `unverified` | The single report fails verification against this plan, policy or time. |
| `reported_failure` | The executor signed a failure. |
| `no_expectation` | The approver pinned no expected observation. |
| `different_observation` | The reported outcome digest differs from the approved one. |
| `matched` | The unique report verifies, claims success and matches the expected digest. |

`exceptions` lists affected inventory IDs. `unmatched_trails` counts extra
documents outside the inventory separately. Duplicate and unmatched counts
describe submitted claims that may be unauthenticated. By default exit 0
means the report ran, even if every trail is missing.

For automation, add `--require-matched`. The report is still printed.
Exit 1 indicates an exception or unmatched submission, or an error
producing the report. Require exit 0 and parse the expected JSON.
Each report includes `inventory_sha256` and `trails_sha256` over the
exact input bytes, including line endings. To detect a shortened ledger,
pass `--inventory-sha256 DIGEST` with the lowercase digest recorded by
the target at export time. A mismatch stops the report. Recomputing
the pin from the file under review cannot detect an earlier omission.

This offline check
compares signed digests. It reads neither Akashi nor the underlying evidence
files. Use `audit` for a current decision and the original evidence files.

## Format and limits

Use the Go structs and `encoding/json.Marshal` to produce v1 documents.
`receipt.Decode` accepts a single document up to 1 MiB with optional
indentation. It requires the emitted field names, order and encoding.
This rejects ambiguous inputs such as duplicate keys. Keys and signatures
are standard padded base64. Times are Unix seconds. Supply regular files from a protected directory. File digests are
lowercase SHA-256 over the exact nonempty bytes, including newlines.

Each signature covers the UTF-8 prefix `akashi/action/v1/`, the role
(`request`, `approval`, `execution` or `observation`), one newline, and the
compact Go JSON of the statement with its own signature omitted. All nested
signatures are included. The roles digest covers `akashi/action/v1/roles`,
one newline, then the four raw public keys in the order above.

A signature identifies a key. It cannot prove who physically used the key,
which facts a model considered, whether the signer told the truth or whether
the timestamp is accurate. The CLI compares caller-supplied files and a
database snapshot at different instants. It offers no lock over a separate
system, no independent timestamp, and no proof that unrecorded actions
were impossible. Treat missing evidence as unknown.
