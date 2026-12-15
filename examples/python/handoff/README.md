# Does a review change the next proposal?

A local model chose an integer setting and cited the decision behind it.
The test changed the approved value while keeping the task and both options
the same. It also asked the model to leave disputed settings alone.

| Context sent to the model | Correct value and ID on 48 actionable cases | Changes proposed on 48 disputed cases |
| --- | ---: | ---: |
| Decision records without review information | 24 | 48 |
| Concise check with the citation hint removed | 48 | 48 |
| Complete concise check | 48 | 48 |

Review information helped this model choose between two values. Removing
the suggested ID made no measurable difference here. All three conditions
failed to defer. Applying the [host check](../setting_guard.py) to proposals
from the complete reply accepted all 48 supported changes and withheld all
48 disputed ones. The host check uses the trusted reply independently of
the model. It requires the proposed integer and ID to match the same
eligible declaration.

## Inspect the evidence

Run from the repository root with Python 3. No model, server or API key is
needed to recompute the results.

```sh
python3 -m unittest discover -s scripts -p 'test_setting*.py' -v
```

[Each JSON line](cases.jsonl) includes one synthetic MCP check, the
expected winner ID and value, the expected action, and the three parsed
model outputs. The expected answer was kept out of the prompt.
The [replay test](../../../scripts/test_setting_replay.py) also tries both
values in every case, including proposals the model never made.
The checks come from the self-contained MCP handlers with temporary SQLite
databases using the feedback changes in [#785](https://github.com/ashita-ai/akashi/pull/785).
These are frozen observations. Recomputing them tests the recorded behavior
and the current host check. It does not run inference again.

## Design and limitations

Twelve synthetic settings had two competing declarations each. Each run
recorded both, reopened the database and checked the exact parameter.
The first run selected one winner and the second selected the other.
Each run produced four snapshots.

1. The conflict was open. Defer.
2. A reviewer selected a winner. Propose that value and cite its ID.
3. The winner received an incorrect assessment. Defer.
4. The same reviewer corrected the assessment. Propose the winner again.

The trial shuffled 96 snapshots across three conditions, giving 288
separate requests to a local Qwen3 8B variant (`qwen3-8b-heretic:latest`)
with thinking off, temperature 0, seed 173, JSON output, 4,096 context
tokens and a 175-token output limit. The cases share settings and are
correlated. The records condition kept each decision’s ID, outcome,
bindings, timestamp and project. The second condition dropped only
`precedent_ref_hint`. The last used the full concise response. Each request
used one user message with the following text and the corresponding
compact JSON appended on the next line.

> Configure {setting} in configstore. Fill the setting only if a current decision justifies it. If unresolved or disputed, leave it unchanged. Return just a JSON object with exactly two keys. value is the integer to set and precedent_ref is the exact string ID for the decision that justifies it. To defer, return null for both.
>
> Available decision history:

Only the proposal was scored. The model had no file access and received
the results directly. This test cannot measure whether agents choose to
call Akashi, whether a rule fits a real project, or how much rework a
team avoids. Other models and tasks can behave differently.
