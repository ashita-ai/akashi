"""Replay synthetic concise responses without a server or model."""

import unittest
from copy import deepcopy
from uuid import UUID

from examples.python.setting_guard import CheckedSetting, checked_setting, read_setting


WINNER, OTHER = str(UUID(int=1)), str(UUID(int=2))
PROPOSAL = {"value": 17, "precedent_ref": WINNER}


def decision(ref, value):
    return {
        "id": ref,
        "project": "library",
        "conflict_count": 0,
        "bindings": [{"parameter": "cache.ttl", "value": value, "provenance": "declared"}],
    }


CHECK = {
    "has_precedent": True,
    "action_needed": False,
    "relevant_count": 2,
    "precedent_ref_hint": WINNER,
    "decisions": [decision(OTHER, "43"), decision(WINNER, "17")],
    "supersedes_suggestions": [],
    "conflicts": [],
}


def verify(check, proposal=PROPOSAL):
    return checked_setting(check, proposal, project="library", parameter="cache.ttl")


class TestSettingGuard(unittest.TestCase):
    def test_winner_can_be_second(self):
        self.assertEqual(verify(CHECK), CheckedSetting(17, WINNER))
        self.assertIsNone(verify(CHECK, {"value": 43, "precedent_ref": OTHER}))
        self.assertIsNone(verify(CHECK, {"value": 17, "precedent_ref": OTHER}))

    def test_read_declared_integer_without_a_proposal(self):
        check = deepcopy(CHECK)
        row = check["decisions"][1]

        def read():
            return read_setting(check, project="library", parameter="cache.ttl")

        for value in [0, -1, -(2**63), 2**63 - 1]:
            row["bindings"][0]["value"] = str(value)
            self.assertEqual(read(), CheckedSetting(value, WINNER))
        for raw in [None, 1, True, "", "-0", "+1", " 1", "01", "1_0", "1.0", "1s",
                    str(2**63), str(-(2**63) - 1), "9" * 5000]:
            with self.subTest(raw=str(raw)[:24]):
                row["bindings"][0]["value"] = raw
                self.assertIsNone(read())
        for bindings in [None, {}, [None], [{}], []]:
            row["bindings"] = bindings
            self.assertIsNone(read())

    def test_untrusted_proposal(self):
        for bad in [None, [], {}, {"precedent_ref": WINNER}, {"value": 17}]:
            self.assertIsNone(verify(CHECK, bad))
        for value in [43, None, True, 17.0, "17", "17ms", 2**64]:
            self.assertIsNone(verify(CHECK, dict(PROPOSAL, value=value)))
        for ref in ["", "invalid", str(UUID(int=0)), None]:
            self.assertIsNone(verify(dict(CHECK, precedent_ref_hint=ref), dict(PROPOSAL, precedent_ref=ref)))

    def test_defer_incomplete_or_disputed_checks(self):
        self.assertIsNone(verify(None))
        for field in CHECK:
            with self.subTest(missing=field):
                self.assertIsNone(verify({k: v for k, v in CHECK.items() if k != field}))
        for k, v in {
            "has_precedent": False,
            "action_needed": True,
            "partial_match": True,
            "conflicts_unavailable": True,
            "conflicts": [{"status": "open"}],
            "scoring_warning": "One comparison pending",
            "supersedes_suggestions": [{"superseding_id": OTHER}],
            "relevant_count": 3,
            "decisions": [None, decision(WINNER, "17")],
        }.items():
            with self.subTest(k=k):
                self.assertIsNone(verify(dict(CHECK, **{k: v})))

    def test_require_one_matching_declaration(self):
        for key, replacement in [
            ("id", OTHER), ("project", "warehouse"), ("conflict_count", 1),
            ("bindings", []), ("bindings", CHECK["decisions"][1]["bindings"] * 2),
        ]:
            check = deepcopy(CHECK)
            check["decisions"][1][key] = replacement
            self.assertIsNone(verify(check))
        self.assertIsNone(verify(dict(CHECK, decisions=[decision(WINNER, "17")] * 2)))
        for key, replacement in [
            ("parameter", "cache_ttl"), ("value", "017"), ("provenance", "extracted"),
        ]:
            check = deepcopy(CHECK)
            check["decisions"][1]["bindings"][0][key] = replacement
            self.assertIsNone(verify(check))
