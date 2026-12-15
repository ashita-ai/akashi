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

## Skip a model call for an exact integer

When a task already names the project and parameter, the host can read the
integer and its citation directly. Pass the fresh concise reply from the
trusted MCP client to [`read_setting`](../setting_guard.py).

```python
from examples.python.setting_guard import read_setting

result = read_setting(check, project="configstore", parameter="preview.minutes")
if result is None:
    print("No verified value. Leave the file unchanged.")
else:
    print(result.value, result.precedent_ref)
```

On the same 96 frozen examples this deterministic lookup returned the
expected value and ID 48 times and no value on all 48 disputed cases.
The file test below checks it against fresh replies too. The lookup
requires a matching citation hint and an exact declaration in canonical
signed 64-bit integer form. It cannot infer units, resolve aliases, grant
write access or decide whether the setting is appropriate for a task.
A caller that needs to interpret a policy should still consult the evidence.

## Try a real file change with fresh checks

Run this command from the repository root with Go and Python 3.

```sh
python3 -m examples.python.handoff.write_demo
```

The [test](../../../internal/journey/setting_handoff_test.go) uses the
current MCP handlers and temporary SQLite databases. It records two
competing values for `preview.minutes`, approves one, reopens the database
and applies two successive assessments from the same reviewer. The second
run approves the other value. No model, API key or running server is needed.

The [Python host](write_demo.py) tries all four combinations of value and
decision ID at each step. Every attempt starts with the same temporary
configuration file. Only a matching pair can change it.

| Review state | With 17 chosen | With 43 chosen |
| --- | --- | --- |
| Still open | Unchanged | Unchanged |
| Approved | Write 17 and its ID | Write 43 and its ID |
| Winner marked incorrect | Unchanged | Unchanged |
| Assessment corrected | Write 17 and its ID | Write 43 and its ID |

The host verifies four writes and 28 byte-for-byte unchanged files across
32 attempts. The proposals are scripted. This checks the effect of a review
on the example application, independently of model performance. It does
not measure whether a model will choose to ask for a check. For real use,
fetch a fresh check before applying the change. A previous reply cannot
show a correction made since the lookup.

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
