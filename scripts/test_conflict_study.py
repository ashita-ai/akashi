"""Regression tests use synthetic projects only."""

import base64
import hashlib
import json
import sqlite3
import subprocess
import sys
import tempfile
import unittest
import uuid
from copy import deepcopy
from itertools import combinations, islice, product
from pathlib import Path

import conflict_study as study


def decision(key, project="red", bindings=(), neighbors=()):
    return {
        "id": key,
        "project": project,
        "bindings": list(bindings),
        "neighbors": list(neighbors),
        "type": "architecture",
        "outcome": f"Use engine {key}",
        "created": "2026-09-01",
    }


def shadow():
    return {
        "org": "one",
        "source": "postgres",
        "thresholds": {"k": 20, "floor": 0.7},
        "decisions": [
            decision("a", bindings=[["cache.ttl", "10", "declared"]]),
            decision("b", bindings=[["cache.ttl", "60", "declared"]]),
            decision("c", bindings=[["cache.ttl", "10", "extracted"]]),
            decision("d", neighbors=["b"]),
            decision("e", "green"),
            decision("f", "green", neighbors=["e"]),
        ],
        "rules": [["a", "d", "confidence_floor"]],
    }


def packet(data, slot, label="contradiction"):
    p = study.packet(data, slot)
    p["reviewer"] = "reviewer-" + slot
    for r in p["rows"]:
        r.update(label=label, rationale="Incompatible values.")
    return p


def ratings(data):
    return study.consensus(data, [packet(data, "a"), packet(data, "b")])


def predictions(data, budget=20, union=False, disable=None):
    result = study.plan(data, budget, union, disable)
    result.update(model="offline", prompt="p1")
    for call in result["calls"]:
        call.update(result="contradiction", cost_usd=0.1)
    return result


class TestStudy(unittest.TestCase):
    def setUp(self):
        self.data = study.prepare(shadow(), "shadow", "fixed", ["red"], suppression_rate=1)

    def test_adr019(self):
        docs = [decision(str(i)) for i in range(80)]
        ids = combinations((d["id"] for d in docs), 2)
        gold = [
            [a, b, "contradiction" if i < 93 else "unrelated", "historical"]
            for i, (a, b) in enumerate(islice(ids, 2772))
        ]
        source = {"org": "one", "source": "gold", "decisions": docs, "gold": gold}
        data = study.prepare(source, "adr019", "fixed")
        self.assertEqual(data, study.prepare(source, "adr019", "fixed"))
        self.assertEqual(480, len(data["rows"]))
        self.assertEqual(93, sum(r["probability"] == 1 for r in data["rows"]))
        self.assertEqual(387, sum(r["probability"] == 387 / 2679 for r in data["rows"]))
        result = study.report(data, ratings(data))["calibration"]
        self.assertAlmostEqual(93 / 2772, result["recall"]["estimate"])
        self.assertAlmostEqual(2679, result["population_counts"]["fn"])
        self.assertIsNone(result["specificity"])
        source["gold"].pop()
        with self.assertRaisesRegex(ValueError, "ADR-019"):
            study.prepare(source, "adr019", "fixed")

    def test_independent_packets_and_third_review(self):
        data = self.data
        a, b = packet(data, "a"), packet(data, "b")
        self.assertNotEqual(a["rows"], b["rows"])
        for r in a["rows"]:
            self.assertEqual({"id", "text", "label", "rationale"}, r.keys())
            self.assertEqual({"type", "created", "outcome"}, r["text"][0].keys())
        b["rows"][0]["label"] = "supersession"
        third = study.consensus(data, [a, b])
        self.assertEqual(1, len(third["rows"]))
        self.assertEqual("", third["rows"][0]["label"])
        third["rows"][0].update(label="insufficient", rationale="Need more context.")
        third["reviewer"] = a["reviewer"].upper()
        with self.assertRaisesRegex(ValueError, "different names"):
            study.consensus(data, [a, b, third])
        third["reviewer"] = "adjudicator"
        result = study.consensus(data, [a, b, third])
        votes = result["ratings"][b["rows"][0]["id"]]
        self.assertEqual([r["label"] for r in votes], ["contradiction", "supersession", "insufficient"])
        b["rows"].pop()
        with self.assertRaisesRegex(ValueError, "missing ratings"):
            study.consensus(data, [a, b])

    def test_prevent_changed_evidence_and_leakage(self):
        data = self.data
        self.assertEqual(7, len(data["rows"]))  # 4 choose 2 + 2 choose 2
        self.assertEqual(1, sum(r["split"] == "development" for r in data["rows"]))
        with self.assertRaisesRegex(ValueError, "revision family"):
            study.prepare(dict(shadow(), lineage=[["a", "e"]]), "shadow", "seed", ["red"], suppression_rate=1)
        a = deepcopy(packet(data, "a"))
        a["rows"][0]["text"][0]["outcome"] = "altered"
        with self.assertRaisesRegex(ValueError, "altered pair"):
            study.consensus(data, [a, packet(data, "b")])
        data["rows"][0]["probability"] = 0.1
        with self.assertRaisesRegex(ValueError, "study was modified"):
            ratings(data)

    def test_union_and_first_misses(self):
        data = self.data
        pred = predictions(data, union=True)
        result = study.report(data, ratings(data), pred, union=True, budget=20)
        self.assertEqual("hold_inconclusive", result["recommendation"])
        test = result["test"]
        self.assertEqual(
            {"retrieval": 4, "suppression/confidence_floor": 1}, test["baseline"]["first_misses"]
        )
        self.assertAlmostEqual(2 / 6, test["baseline"]["funnel"]["retrieved"]["recall"]["estimate"])
        self.assertAlmostEqual(1 / 6, test["baseline"]["funnel"]["after_suppression"]["recall"]["estimate"])
        self.assertAlmostEqual(4 / 6, test["challenger"]["funnel"]["retrieved"]["recall"]["estimate"])
        self.assertEqual(2, test["changes_by_baseline_outcome"]["retrieval"]["tp"])
        self.assertAlmostEqual(0.2, test["changes_by_baseline_outcome"]["retrieval"]["cost_usd"])
        for channel in ("declared", "extracted"):
            self.assertEqual(1, test["channels"][channel]["challenger"]["counts"]["tp"])
        self.assertEqual(1, test["channels"]["semantic"]["challenger"]["counts"]["tp"])
        self.assertEqual(1, result["development"]["baseline"]["calls"])

    def test_mixed_collisions_follow_runtime_provenance(self):
        left = {"cache.ttl": ("5", "declared"), "driver": ("memory", "extracted")}
        right = {"cache.ttl": ("10", "declared"), "driver": ("redis", "declared")}
        for a, b in ((left, right), (right, left)):
            self.assertEqual("extracted", study.collision(a, b))
            self.assertEqual("extracted", study.collision(dict(reversed(list(a.items()))), b))
        # An extracted value that agrees contributes no evidence to the pair.
        right["driver"] = ("memory", "declared")
        self.assertEqual("declared", study.collision(left, right))

    def test_isolated_rule(self):
        data = self.data
        pred = predictions(data, disable="confidence_floor")
        result = study.report(data, ratings(data), pred, disable="confidence_floor", budget=20)
        changes = result["test"]["changes_by_baseline_outcome"]
        self.assertEqual(1, changes["suppression/confidence_floor"]["tp"])
        self.assertEqual(0, changes["retrieval"]["tp"])
        with self.assertRaisesRegex(ValueError, "unknown suppression"):
            study.plan(data, 20, disable="typo")

    def test_prompt_replay_same_pairs_and_cost_cap(self):
        data = self.data
        pred = predictions(data, budget=1)
        alt = deepcopy(pred)
        alt["prompt"] = "p2"
        for c in alt["calls"]:
            c["result"] = "timeout"
        result = study.report(data, ratings(data), pred, alt, budget=1)
        self.assertEqual("hold_incomplete", result["recommendation"])
        cmp = result["test"]
        self.assertEqual(1, cmp["challenger"]["timeouts"])
        self.assertEqual(0, cmp["challenger"]["completion_rate"])
        self.assertEqual(cmp["baseline"]["calls"], cmp["challenger"]["calls"])
        self.assertIsNone(cmp["challenger"]["precision"])
        alt["calls"].pop()
        with self.assertRaisesRegex(ValueError, "missing verdicts"):
            study.report(data, ratings(data), pred, alt, budget=1)
        with self.assertRaisesRegex(ValueError, "budget"):
            study.report(data, ratings(data), pred, pred, budget=2)

    def test_partial_suppression_coverage_and_project_intervals(self):
        data = study.prepare(shadow(), "shadow", "seed", ["red", "green"], suppression_rate=0.25)
        pred = predictions(data, union=True)
        output = study.report(data, ratings(data), pred, union=True, budget=20)
        self.assertEqual("hold_partial_suppression_observations", output["recommendation"])
        self.assertEqual(4, output["test"]["suppression_audit"]["confidence_floor"]["estimated_misses"])
        # Both projects include one recovered TP or the same score as baseline.
        intervals = output["test"]["paired_project_bootstrap"]
        self.assertEqual(2, intervals["projects"])
        self.assertEqual(1000, intervals["recall"]["defined"])
        self.assertEqual(0, intervals["recall"]["delta95"][0])
        self.assertGreater(intervals["recall"]["delta95"][1], 0)

    def test_validation_cannot_read_or_reuse_confirmation(self):
        data = shadow()
        data["decisions"].extend([decision("g", "future"), decision("h", "future", neighbors=["g"])])
        data["decisions"][-1]["outcome"] = "Sealed example"
        full = study.prepare(data, "shadow", "fixed", ["future", "green"], suppression_rate=1)
        validation, confirmation = study.separate_validation(full, data, ["green"])
        self.assertEqual(full["study"], validation["cohort"])
        self.assertEqual(full["study"], confirmation["cohort"])
        self.assertEqual(["green"], validation["holdouts"])
        self.assertEqual(["future"], confirmation["holdouts"])
        self.assertEqual({"red", "green"}, {r["project"] for r in validation["rows"]})
        self.assertEqual({"future"}, {r["project"] for r in confirmation["rows"]})
        self.assertNotIn("Sealed example", json.dumps(validation))
        self.assertNotIn("Sealed example", json.dumps(study.packet(validation, "a")))
        calls = predictions(validation, union=True)
        self.assertNotIn("Sealed example", json.dumps(calls))
        output = study.report(validation, ratings(validation), calls, union=True, budget=20)
        self.assertIn("validation", output)
        self.assertNotIn("test", output)
        self.assertEqual("validation_only", output["recommendation"])
        with self.assertRaisesRegex(ValueError, "different study"):
            study.report(confirmation, ratings(confirmation), calls, union=True, budget=20)
        final = study.report(confirmation, ratings(confirmation),
                             predictions(confirmation, union=True), union=True, budget=20)
        self.assertIn("test", final)
        self.assertNotIn("development", final)
        self.assertEqual("confirmation", final["phase"])

    def test_prepare_separate_directories(self):
        data = shadow()
        data["decisions"].extend([decision("g", "future"), decision("h", "future")])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "snapshot.json"
            study.write(source, data)
            cmd = [
                sys.executable, study.__file__, "prepare", "--snapshot", source, "--seed", "fixed",
                "--suppression-rate", "1", "--validation-project", "green", "--out", root / "tune",
                "--confirmation-out", root / "final", "--holdout-project",
            ]
            bad = subprocess.run([*cmd, "green"], capture_output=True, text=True)
            self.assertNotEqual(0, bad.returncode)
            self.assertIn("overlaps", bad.stderr)
            self.assertFalse((root / "tune").exists())
            self.assertFalse((root / "final").exists())
            subprocess.run([*cmd, "future"], capture_output=True, check=True)
            studies = [study.read(root / phase / "study.json") for phase in ("tune", "final")]
            self.assertEqual(studies[0]["cohort"], studies[1]["cohort"])
            for phase, manifest in zip(("tune", "final"), studies):
                study.check_manifest(manifest)
                self.assertEqual(study.packet(manifest, "a"), study.read(root / phase / "a.json"))

    def test_validation_rejects_overlap_and_cross_family(self):
        data = shadow()
        data["decisions"].extend([decision("g", "future"), decision("h", "future")])
        data["lineage"] = [["g", "e"]]
        full = study.prepare(data, "shadow", "fixed", ["future", "green"], suppression_rate=1)
        with self.assertRaisesRegex(ValueError, "revision family"):
            study.separate_validation(full, data, ["green"])
        for invalid in ([], ["future", "green"], ["absent"], ["red"]):
            with self.assertRaisesRegex(ValueError, "validation projects"):
                study.separate_validation(full, data, invalid)

    def test_missing_label_ranges_match_every_completion(self):
        # The omitted non-alert represents twenty pairs. A complete-case
        # rate of 1/1 for both measures conceals very different risks.
        rows = [
            {"id": "known", "label": "contradiction", "probability": 1},
            {"id": "unclear", "label": "insufficient", "probability": 0.5},
            {"id": "outside", "label": "insufficient", "probability": 0.05},
        ]
        predictions = {
            "known": ("alert", True, 0),
            "unclear": ("alert", True, 0),
            "outside": ("retrieval", False, 0),
        }
        result = study.metrics(rows, predictions)
        coverage = result["label_coverage"]
        self.assertEqual(1, coverage["usable"])
        self.assertAlmostEqual(1 / 23, coverage["weighted_fraction"])
        self.assertEqual({"alert": 2, "retrieval": 20}, coverage["unknown_weight_by_stage"])
        for metric in ("precision", "recall"):
            self.assertEqual(1, result[metric]["estimate"])
            values = []
            for a, b in product(("contradiction", "unrelated"), repeat=2):
                labels = (True, a == "contradiction", b == "contradiction")
                tp = 1 + 2 * labels[1]
                values.append(tp / (3 if metric == "precision" else tp + 20 * labels[2]))
            self.assertEqual([min(values), max(values)], coverage[metric + "_range"])

    def test_unknown_labels_never_clear_screen_or_count_as_zero_misses(self):
        data = self.data
        reviews = study.consensus(data, [packet(data, s, "insufficient") for s in "ab"])
        report = study.report(data, reviews, predictions(data, union=True), union=True, budget=20)
        self.assertEqual("hold_incomplete", report["recommendation"])
        base = report["test"]["baseline"]
        self.assertIsNone(base["precision"])
        self.assertIsNone(base["recall"])
        self.assertEqual([0, 1], base["label_coverage"]["precision_range"])
        self.assertIsNone(base["label_coverage"]["recall_range"])
        audit = report["test"]["suppression_audit"]["confidence_floor"]
        self.assertIsNone(audit["estimated_misses"])
        self.assertEqual([0, 1], audit["misses_range"])
        empty = study.metrics([], {})["label_coverage"]
        self.assertIsNone(empty["weighted_fraction"])
        self.assertIsNone(empty["precision_range"])
        self.assertIsNone(empty["recall_range"])

    def test_suppression_uncertainty_uses_both_sampling_stages(self):
        audit = study.suppression_audit([
            {"rule": "floor", "probability": 1, "label": "contradiction"},
            {"rule": "floor", "probability": 0.5, "label": "insufficient"},
        ], 0.05)["floor"]
        self.assertIsNone(audit["estimated_misses"])
        self.assertEqual([20, 60], audit["misses_range"])

    def test_budget_displacement_and_false_alarms(self):
        rows = [
            {
                "id": "a",
                "channel": "declared",
                "retrieved": False,
                "rule": None,
                "label": "unrelated",
                "probability": 0.5,
            },
            {
                "id": "b",
                "channel": "semantic",
                "retrieved": True,
                "rule": None,
                "label": "contradiction",
                "probability": 1,
            },
        ]
        pred = {key: {"result": "contradiction", "cost_usd": 1} for key in ["a", "b"]}
        a = study.replay(rows, pred, 1)
        b = study.replay(rows, pred, 1, union=True)
        comparison = study.compare(rows, a, b)
        self.assertEqual(1, comparison["challenger"]["calls"])
        self.assertEqual({"budget": 1}, comparison["challenger"]["first_misses"])
        self.assertEqual(2, comparison["changes_by_baseline_outcome"]["retrieval"]["population_fp"])
        self.assertEqual(-1, comparison["changes_by_baseline_outcome"]["alert"]["tp"])

    def test_local_prediction_plan(self):
        data = self.data
        with tempfile.TemporaryDirectory() as tmp:
            judge = Path(tmp) / "judge"
            judge.write_text(
                f"#!{sys.executable}\n"
                + """
import json, os, sys
request=json.load(sys.stdin)
assert set(request) == {"text","model","prompt"}
assert "AKASHI_DB_DSN" not in os.environ
print(json.dumps({"result":"other","cost_usd":0.2}))
"""
            )
            judge.chmod(0o700)
            template = study.plan(data, 1)
            with self.assertRaisesRegex(ValueError, "prediction limit"):
                study.predict(template, judge, "local", "classify", 5, 0)
            pred = study.predict(template, judge, "local", "classify", 5, 2)
            self.assertEqual(2, len(pred["calls"]))
            self.assertTrue(all(c["result"] == "other" for c in pred["calls"]))
            self.assertTrue(pred["prompt"].startswith("sha256:"))
            judge.write_text(f"#!{sys.executable}\nprint('malformed')\n")
            error = study.predict(study.plan(data, 1), judge, "local", "classify", 5, 2)
            self.assertTrue(all(c["result"] == "error" for c in error["calls"]))
            judge.write_text(f"#!{sys.executable}\nimport time;time.sleep(10)\n")
            timeout = study.predict(study.plan(data, 1), judge, "local", "classify", 0.05, 2)
            self.assertTrue(all(c["result"] == "timeout" for c in timeout["calls"]))

    def test_offline_form_content_policy(self):
        html = Path(__file__).with_name("conflict_review.html").read_text()
        policy = html.split('http-equiv="Content-Security-Policy" content="')[1].split('"')[0]
        self.assertIn("default-src 'none'", policy)
        self.assertIn("connect-src 'none'", policy)
        for tag in ("style", "script"):
            block = html.split(f"<{tag}>")[1].split(f"</{tag}>")[0]
            encoded = base64.b64encode(hashlib.sha256(block.encode()).digest()).decode()
            self.assertIn(f"{tag}-src 'sha256-{encoded}'", policy)

    def test_lite_history_windows_exclude_lineage_before_limits(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "lite.db"
            org = str(uuid.UUID(int=0))
            db = sqlite3.connect(path)
            db.executescript("""
                CREATE TABLE decisions(id,org_id,project,valid_from,valid_to,decision_type,outcome,supersedes_id);
                CREATE TABLE decision_supersedes(org_id,superseding_id,superseded_id,relationship);
                CREATE TABLE scored_conflicts(org_id,decision_a_id,decision_b_id,scoring_method);
            """)
            db.executemany(
                "INSERT INTO decisions VALUES(?,?,'red',?,NULL,'policy','Keep audit logs',NULL)",
                [(f"d{i:03d}", org, i) for i in range(181)],
            )
            db.executemany(
                "INSERT INTO decisions VALUES(?,?,?,?,?,?,?,?)",
                [
                    ("bridge", org, "red", 181, 182, "policy", "retired", "d176"),
                    ("short", org, "red", 182, None, "policy", "Do not keep audit logs", "d175"),
                    ("long", org, "red", 183, None, "policy", "é" * 257, None),
                    ("review", org, "red", 184, None, "review", "Enable TLS", None),
                    ("private", org, "blue", 185, None, "policy", "secret", None),
                ],
            )
            db.executemany(
                "INSERT INTO decision_supersedes VALUES(?,?,?,?)",
                [
                    (org, "short", "bridge", "supersedes"),
                    (org, "short", "d177", "suggested"),
                    (org, "d178", "d175", "supersedes"),  # sibling, still eligible
                    ("another", "short", "d179", "supersedes"),
                ],
            )
            db.execute("INSERT INTO scored_conflicts VALUES(?,'short','d000','text_claims')", (org,))
            db.commit()
            db.close()

            snapshot = study.lite_snapshot(path, org, "red")
            docs = {d["id"]: d for d in snapshot["decisions"]}
            self.assertNotIn("secret", json.dumps(snapshot))
            self.assertNotIn("bridge", docs)
            expected = [f"d{i:03d}" for i in range(180, 0, -1) if i not in (175, 176)]
            self.assertEqual(expected, docs["short"]["neighbors"])
            self.assertEqual(50, len(docs["long"]["neighbors"]))
            self.assertFalse(docs["review"]["neighbors"])
            rows = []
            for _, ids, row in study.population(snapshot, docs, "shadow", ["red"]):
                if ids[-1] == "short":
                    rows.append(dict(row, id=ids[0]))
            result = study.replay(rows, {}, 0)
            self.assertEqual("alert", result["d000"][0])  # recorded hit outside the window
            self.assertEqual("older_window_estimate", result["d001"][0])
            self.assertEqual("text_filter", result["d177"][0])
            self.assertEqual("retrieval", result["d175"][0])

    def test_lite_binding_channels_and_unrecorded_matches(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "lite.db"
            org = str(uuid.UUID(int=0))
            db = sqlite3.connect(path)
            db.executescript("""
                CREATE TABLE decisions(id,org_id,project,valid_from,valid_to,decision_type,outcome);
                CREATE TABLE scored_conflicts(org_id,decision_a_id,decision_b_id,scoring_method);
                CREATE TABLE decision_bindings(org_id,decision_id,parameter_key,value_key,provenance,value);
            """)
            db.executemany(
                "INSERT INTO decisions VALUES(?,?,?,?,?,?,?)",
                [
                    ("a", org, "red", 1, None, "policy", "A"),
                    ("b", org, "red", 2, None, "config", "B"),
                    ("c", org, "red", 3, None, "review", "C"),
                    ("d", org, "red", 4, None, "review", "D"),
                    ("e", org, "red", 5, 6, "review", "retired"),
                    ("f", org, "red", 6, None, "review", "[erased]"),
                    ("g", "other", "red", 7, None, "review", "secret"),
                    ("h", org, "green", 8, None, "review", "secret"),
                ],
            )
            db.executemany(
                "INSERT INTO decision_bindings VALUES(?,?,'private.setting',?,?,?)",
                [
                    (org, "a", "5", "declared", "-5"),
                    (org, "b", "5", "declared", ".5"),
                    (org, "c", "5", "extracted", "-.5"),
                ]
                + [(org, key, "secret", "declared", "secret") for key in "efgh"]
                + [("other", "d", "secret", "declared", "secret")],
            )
            db.executemany(
                "INSERT INTO scored_conflicts VALUES(?,?,?,?)",
                [
                    (org, "b", "a", "binding_v1"),
                    (org, "a", "b", "binding_v1"),  # legacy opposite orientation counts once
                    (org, "c", "a", "binding_extracted_v1"),
                    (org, "c", "d", "text_claims"),
                    (org, "a", "d", "unknown"),
                    ("other", "b", "d", "binding_v1"),
                ]
                + [(org, "a", key, "binding_v1") for key in "efgh"],
            )
            db.commit()
            db.close()
            original = path.read_bytes()
            source = study.lite_snapshot(path, org, "red")
            self.assertEqual(original, path.read_bytes())
            self.assertNotIn("secret", json.dumps(source))
            # Equal legacy keys still disagree when the numeric prefixes differ.
            self.assertEqual(
                ["-5", ".5", "-.5"], [d["bindings"][0][1] for d in source["decisions"] if d["bindings"]]
            )
            data = study.prepare(source, "shadow", "seed", ["red"])
            self.assertNotIn("private.setting", json.dumps(data))
            self.assertNotIn("binding_v1", json.dumps(study.packet(data, "a")))
            result = study.report(data, ratings(data))["lite"]
            self.assertEqual(3, result["counts"]["tp"])
            self.assertEqual(3, result["counts"]["fn"])
            self.assertEqual({"retrieval": 2, "binding_window_estimate": 1}, result["first_misses"])
            for channel in ("declared", "extracted", "lite"):
                self.assertEqual(1, result["channels"][channel]["counts"]["tp"])
            self.assertEqual(1, result["channels"]["extracted"]["counts"]["fn"])
            self.assertEqual(0, result["calls"])

    def test_lite_binding_window_counts_decisions_after_lineage(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "lite.db"
            org = str(uuid.UUID(int=0))
            db = sqlite3.connect(path)
            db.executescript("""
                CREATE TABLE decisions(id,org_id,project,valid_from,valid_to,decision_type,outcome,supersedes_id);
                CREATE TABLE scored_conflicts(org_id,decision_a_id,decision_b_id,scoring_method);
                CREATE TABLE decision_bindings(org_id,decision_id,parameter_key,value_key,provenance,value);
            """)
            db.executemany(
                "INSERT INTO decisions VALUES(?,?,'red',?,NULL,'config','First',NULL)",
                [(f"d{i:03d}", org, i) for i in range(103)],
            )
            db.execute(
                "INSERT INTO decisions VALUES('last',?,'red',103,NULL,'policy','Second','d102')", (org,)
            )
            for parameter in ("a", "b"):
                db.execute(
                    "INSERT INTO decision_bindings SELECT org_id,id,?,id,'declared',id FROM decisions", (parameter,)
                )
            db.execute("INSERT INTO scored_conflicts VALUES(?,'last','d000','binding_v1')", (org,))
            db.commit()
            db.close()
            source = study.lite_snapshot(path, org, "red")
            docs = {d["id"]: d for d in source["decisions"]}
            rows = [
                dict(r, id=a)
                for _, (a, b), r in study.population(source, docs, "shadow", ["red"])
                if b == "last"
            ]
            result = study.replay(rows, {}, 0)
            self.assertEqual("alert", result["d000"][0])
            self.assertEqual("retrieval", result["d001"][0])
            self.assertEqual("binding_window_estimate", result["d002"][0])
            self.assertEqual("retrieval", result["d102"][0])
            self.assertEqual(100, sum(p[0] == "binding_window_estimate" for p in result.values()))

    def test_lite_recorded_method_wins_and_frozen_text_studies_still_replay(self):
        source = {
            "source": "lite",
            "org": "one",
            "decisions": [
                decision("a", bindings=[["x", "1", "declared"]]),
                decision("b", bindings=[["x", "2", "declared"]]),
                decision("c"),
            ],
            # First is an older text-only hit. Second has no surviving
            # metadata, so its channel must come from the recorded method.
            "hits": [["a", "b"], ["c", "b", "binding_extracted_v1"]],
        }
        data = study.prepare(source, "shadow", "seed", ["red"])
        report = study.report(data, ratings(data))["lite"]
        self.assertEqual(1, report["channels"]["lite"]["counts"]["tp"])
        self.assertEqual(1, report["channels"]["extracted"]["counts"]["tp"])
        self.assertEqual(0, report["channels"]["declared"]["counts"]["tp"])
        legacy = {"channel": "lite", "id": "old", "retrieved": True, "rule": None, "older": True, "hit": False}
        self.assertEqual("older_window_estimate", study.replay([legacy], {}, 0)["old"][0])

    def test_lite_read_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "lite.db"
            db = sqlite3.connect(path)
            org = str(uuid.UUID(int=0))
            db.executescript("""
                CREATE TABLE decisions(id,org_id,project,valid_from,valid_to,decision_type,outcome);
                CREATE TABLE scored_conflicts(org_id,decision_a_id,decision_b_id,scoring_method);
            """)
            db.executemany(
                "INSERT INTO decisions VALUES(?,?,?,1,NULL,'type',?)",
                [
                    ("a", org, "red", "A"),
                    ("b", org, "red", "B"),
                    ("c", org, "green", "secret"),
                    ("d", "another", "red", "secret"),
                ],
            )
            db.execute("INSERT INTO scored_conflicts VALUES(?,'a','b','text_claims')", (org,))
            db.commit()
            db.close()
            original = path.read_bytes()
            source = study.lite_snapshot(path, org, "red")
            self.assertNotIn("secret", json.dumps(source))
            data = study.prepare(source, "shadow", "seed", ["red"])
            report = study.report(data, ratings(data))
            self.assertEqual(1, report["lite"]["counts"]["tp"])
            self.assertEqual(path.read_bytes(), original)
            private = Path(tmp) / "study"
            study.create(data, private)
            self.assertEqual(0, (private / "a.json").stat().st_mode & 0o077)
            with self.assertRaises(FileExistsError):
                study.create(data, private)


class TestRecordedQueue(unittest.TestCase):
    def setUp(self):
        self.data = {
            "source": "queue", "org": "one", "seed": "frozen", "projects": ["core"],
            "start": "2026-09-01T00:00:00Z", "end": "2026-10-01T00:00:00Z",
            "target": 4, "recorded": 10, "reviewable": 8,
            "rows": [
                {"pair_id": f"hidden-alert-{i}", "project": "core", "decision_ids": [f"left-{i}", f"right-{i}"],
                 "text": [dict(decision(str(i)), status="closed"), decision(str(i + 1))]}
                for i in range(4)
            ],
        }
        self.sample = study.prepare(self.data, "queue", "frozen")

    def test_packets_and_bounds(self):
        a, b = packet(self.sample, "a"), packet(self.sample, "b")
        for review in (a, b):
            self.assertNotIn("hidden-alert", json.dumps(review))
            self.assertNotIn("closed", json.dumps(review))
            self.assertNotIn("core", json.dumps(review))
            self.assertEqual({"id", "text", "label", "rationale"}, set(review["rows"][0]))
            for row in review["rows"]:
                row["label"] = ["contradiction", "supersession", "insufficient", "contradiction"][
                    int(row["text"][0]["outcome"][-1])
                ]
        reviews = study.consensus(self.sample, [a, b])
        report = study.report(self.sample, reviews)
        self.assertNotIn("recommendation", report)
        q = report["queue"]
        self.assertEqual((q["recorded"], q["reviewable"], q["unavailable"], q["sampled"], q["usable"]),
                         (10, 8, 2, 4, 3))
        self.assertEqual(q["precision"], study.rate(2, [1, 1, 1]))
        self.assertEqual(q["sample_precision_bounds"], [.5, .75])
        self.assertEqual(q["recorded_precision_bounds"], [.2, .9])
        self.assertIsNone(q["recall"])
        with self.assertRaises(ValueError):
            study.report(self.sample, reviews, union=True)
        with self.assertRaises(ValueError):
            study.plan(self.sample, 1)

    def test_no_usable_labels(self):
        reviews = study.consensus(self.sample, [packet(self.sample, slot, "insufficient") for slot in "ab"])
        q = study.report(self.sample, reviews)["queue"]
        self.assertIsNone(q["precision"])
        self.assertEqual(q["sample_precision_bounds"], [0, 1])
        self.assertEqual(q["recorded_precision_bounds"], [0, 1])

    def test_early_stop_or_changed_cohort_fails(self):
        for changes in ({"rows": self.data["rows"][:-1]}, {"rows": [self.data["rows"][0]] * 4},
                        {"reviewable": 11}, {"seed": "replacement"}, {"projects": ["different"]}):
            with self.assertRaises(ValueError):
                study.prepare(dict(self.data, **changes), "queue", "frozen")
        with self.assertRaises(ValueError):
            study.prepare(self.data, "shadow", "frozen", ["core"])
        # A small queue is a census. Keep the actual sample count visible.
        tiny = study.prepare(dict(self.data, target=200, recorded=4, reviewable=4), "queue", "frozen")
        q = study.report(tiny, ratings(tiny))["queue"]
        self.assertEqual(q["sampled"], 4)
        self.assertEqual(q["recorded_precision_bounds"], [1, 1])
        with self.assertRaises(ValueError):
            study.report(tiny, ratings(self.sample))

    def test_bounds_cover_exactly_the_possible_completions(self):
        for n in range(1, 7):
            for labels in product(("contradiction", "unrelated", "insufficient"), repeat=n):
                rows = [{"label": label} for label in labels]
                for recorded in (n, n + 2):
                    q = study.queue_metrics({"recorded": recorded, "reviewable": n}, rows)
                    for key, total in (("sample_precision_bounds", n), ("recorded_precision_bounds", recorded)):
                        unknown = labels.count("insufficient") + total - n
                        rates = [(labels.count("contradiction") + extra) / total for extra in range(unknown + 1)]
                        self.assertEqual(q[key], [min(rates), max(rates)])

    def test_queue_cli(self):
        with tempfile.TemporaryDirectory() as directory:
            snapshot = Path(directory) / "queue.json"
            study.write(snapshot, self.data)
            dest = Path(directory) / "private"
            cmd = [sys.executable, study.__file__, "prepare", "--mode", "queue",
                   "--snapshot", str(snapshot), "--seed", "frozen", "--out", str(dest)]
            for invalid in (["--per-stratum", "100"], ["--holdout-project", "core"], ["--suppression-rate", "1"]):
                self.assertNotEqual(0, subprocess.run(cmd + invalid, capture_output=True).returncode)
                self.assertFalse(dest.exists())
            subprocess.run(cmd, check=True, capture_output=True)
            self.assertEqual(self.sample, study.read(dest / "study.json"))
            self.assertEqual(4, len(study.read(dest / "a.json")["rows"]))


if __name__ == "__main__":
    unittest.main()
