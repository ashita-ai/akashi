"""Run the host guard against fresh MCP results in temporary storage.

From the repository root, run python3 -m examples.python.handoff.write_demo.
No configured server, model, API key or project files are used.
"""

import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory

from examples.python.setting_guard import checked_setting, read_setting


ROOT = Path(__file__).resolve().parents[3]
PARAMETER = "preview.minutes"
STAGES = ("open", "reviewed", "marked incorrect", "corrected")


def try_write(path, check, proposal):
    """Only verified fields cross the write boundary."""
    verified = checked_setting(
        check, proposal, project="configstore", parameter=PARAMETER
    )
    if verified is None:
        return
    path.write_text(
        json.dumps({PARAMETER: verified.value, "precedent_ref": verified.precedent_ref}),
        encoding="utf-8",
    )


def exercise(directory, winner):
    replies = json.loads((directory / f"checks-{winner}.json").read_text(encoding="utf-8"))
    if len(replies) != len(STAGES):
        raise ValueError("Missing check replies")
    # Read both declarations before the review. Try all four value/ID
    # combinations again at each stage, including mismatched citations.
    ids = {int(d["bindings"][0]["value"]): d["id"] for d in replies[0]["decisions"]}
    if set(ids) != {17, 43} or len(set(ids.values())) != 2:
        raise ValueError("Expected two distinct declarations")

    attempts = writes = 0
    path = directory / "preview.json"
    original = b'{"preview.minutes": 5}\n'
    for stage, check in zip(STAGES, replies):
        allowed = stage in ("reviewed", "corrected")
        direct = read_setting(check, project="configstore", parameter=PARAMETER)
        if direct != ((winner, ids[winner]) if allowed else None):
            raise AssertionError(f"Unexpected direct lookup during {stage}")
        changes = []
        for value in ids:
            for ref in ids.values():
                # Each proposal gets an independent copy of the same file.
                attempts += 1
                path.write_bytes(original)
                try_write(path, check, {"value": value, "precedent_ref": ref})
                after = path.read_bytes()
                expected = allowed and value == winner and ref == ids[winner]
                if expected:
                    if json.loads(after) != {PARAMETER: winner, "precedent_ref": ids[winner]}:
                        raise AssertionError(f"Missing or incorrect write during {stage}")
                    writes += 1
                    changes.append(f"{value} minutes, citing {ref}")
                elif after != original:
                    raise AssertionError(f"Unexpected file change during {stage}")
        print(f"  {stage:18} {', '.join(changes) if changes else 'unchanged'}")
    return attempts, writes


def main():
    with TemporaryDirectory() as tmp:
        directory = Path(tmp).resolve()
        subprocess.run(
            [
                "go", "test", "-count=1", "-tags", "lite", "./internal/journey",
                "-run", "^TestLiteSettingHandoff$", "-args", "-handoff-dir", str(directory),
            ],
            cwd=ROOT, check=True,
        )
        total = applied = 0
        for winner in (17, 43):
            print(f"Scenario with {winner} minutes approved")
            attempts, writes = exercise(directory, winner)
            total += attempts
            applied += writes
        print(f"{total} attempts on temporary copies. {applied} verified writes, {total - applied} unchanged.")


if __name__ == "__main__":
    main()
