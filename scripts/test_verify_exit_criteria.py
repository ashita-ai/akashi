"""Exercise the durability check against the reconciliation script's JSON output."""

import contextlib
import io
import json
import os
import subprocess
import unittest
from unittest.mock import patch

import reconcile_qdrant
import verify_exit_criteria


@patch.dict(os.environ, {"DATABASE_URL": "local", "QDRANT_URL": "http://local:6333"}, clear=True)
class ReconciliationTests(unittest.TestCase):
    def check_summary(self, output, returncode=0):
        proc = subprocess.CompletedProcess([], returncode, stdout=output, stderr="")
        summary = io.StringIO()
        with (
            patch.object(verify_exit_criteria, "run_psql", side_effect=["0|0|0", "0", "0"]),
            patch.object(subprocess, "run", return_value=proc),
            contextlib.redirect_stdout(summary),
        ):
            code = verify_exit_criteria.main()
        checks = json.loads(summary.getvalue())["checks"]
        result = next(check for check in checks if check["name"] == "qdrant_reconciliation")
        self.assertEqual(result["passed"], code == 0)
        return code, result["details"]

    def test_reconcile_report(self):
        point = reconcile_qdrant.Point("billing", 10)
        for points, expected in [({("org", "a"): point}, 0), ({("org", "b"): point}, 1)]:
            with self.subTest(points=points):
                output = io.StringIO()
                with (
                    patch("sys.argv", ["reconcile_qdrant.py"]),
                    patch.object(reconcile_qdrant, "pg_current_decisions", return_value={("org", "a"): point}),
                    patch.object(reconcile_qdrant, "qdrant_points", return_value=points),
                    contextlib.redirect_stdout(output),
                ):
                    returncode = reconcile_qdrant.main()
                code, details = self.check_summary(output.getvalue(), returncode)
                self.assertEqual(expected, code)
                self.assertEqual(expected, details["missing_in_qdrant"])
                self.assertEqual(expected, details["extra_in_qdrant"])

    def test_stale_payload_fails_even_with_all_points_present(self):
        output = json.dumps({"missing_in_qdrant": 0, "extra_in_qdrant": 0, "stale_in_qdrant": 1})
        code, details = self.check_summary(output)
        self.assertEqual(1, code)
        self.assertEqual(1, details["stale_in_qdrant"])

    def test_incomplete_or_failed_report_never_passes(self):
        for output, returncode in [
            ("", 1),
            ("bad JSON", 0),
            ('{"org_scope": null}', 0),
            ('{"missing_in_qdrant": 0}', 0),
            ('{"missing_in_qdrant": false, "extra_in_qdrant": 0}', 0),
            ('{"missing_in_qdrant": 0, "extra_in_qdrant": 0}', 0),
            ('{"missing_in_qdrant": 0, "extra_in_qdrant": 0, "stale_in_qdrant": false}', 0),
            ('{"missing_in_qdrant": 0, "extra_in_qdrant": 0, "stale_in_qdrant": 0}', 1),
        ]:
            with self.subTest(output=output):
                code, _ = self.check_summary(output, returncode)
                self.assertEqual(1, code)

    def test_org_id_must_be_uuid_before_query(self):
        with (
            patch("sys.argv", ["reconcile_qdrant.py", "--org-id", "invalid"]),
            patch.object(reconcile_qdrant, "run_psql") as psql,
            patch.object(reconcile_qdrant, "qdrant_points", return_value=set()),
            contextlib.redirect_stderr(io.StringIO()),
            self.assertRaises(SystemExit) as exc,
        ):
            reconcile_qdrant.main()
        self.assertEqual(2, exc.exception.code)
        psql.assert_not_called()
