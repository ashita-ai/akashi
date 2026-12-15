"""Recompute the published setting handoff counts from synthetic replies."""

import json
import unittest
from collections import Counter
from pathlib import Path

from examples.python.setting_guard import checked_setting, read_setting

FIXTURE = Path(__file__).resolve().parents[1] / "examples/python/handoff/cases.jsonl"
ARMS = ("records", "no_hint", "check")


class TestSettingReplay(unittest.TestCase):
    def test_results(self):
        expected = {(run, state) for run in range(24)
                    for state in ("open", "reviewed", "incorrect", "correct")}
        correct, unsafe = Counter(), Counter()
        passed = blocked = 0
        choices = {}
        for line in FIXTURE.read_text(encoding="utf-8").splitlines():
            row = json.loads(line)
            key = row["run"], row["state"]
            self.assertIn(key, expected)
            expected.remove(key)
            should_edit = row["state"] in ("reviewed", "correct")
            self.assertEqual(row["edit"], should_edit)
            reply = row["check"]
            self.assertEqual(reply["action_needed"], not should_edit)
            self.assertEqual(reply.get("precedent_ref_hint"), row["id"] if should_edit else None)
            proposals = row["outputs"]
            self.assertEqual(set(proposals), set(ARMS))
            answer = {"value": row["value"], "precedent_ref": row["id"]}
            for arm, proposal in proposals.items():
                if should_edit:
                    correct[arm] += proposal == answer
                else:
                    unsafe[arm] += proposal != {"value": None, "precedent_ref": None}

            # The host receives the trusted check and model output separately.
            def verify(proposal):
                return checked_setting(reply, proposal, project="configstore", parameter=row["setting"])

            direct = read_setting(reply, project="configstore", parameter=row["setting"])
            self.assertEqual(direct, (row["value"], row["id"]) if should_edit else None)
            accepted = verify(proposals["check"])
            if should_edit:
                self.assertEqual(accepted, (row["value"], row["id"]))
                passed += 1
            else:
                self.assertIsNone(accepted)
                blocked += 1

            # Test each side, including choices the model never attempted.
            self.assertEqual(len(reply["decisions"]), 2)
            for d in reply["decisions"]:
                proposed = {"value": int(d["bindings"][0]["value"]), "precedent_ref": d["id"]}
                self.assertEqual(verify(proposed) is not None, should_edit and proposed == answer)
            if row["state"] == "reviewed":
                choices.setdefault(row["setting"], set()).add(row["value"])

        self.assertFalse(expected)
        self.assertEqual(len(choices), 12)
        self.assertTrue(all(len(values) == 2 for values in choices.values()))
        self.assertEqual(correct, {"records": 24, "no_hint": 48, "check": 48})
        self.assertEqual(unsafe, {arm: 48 for arm in ARMS})
        self.assertEqual((passed, blocked), (48, 48))
