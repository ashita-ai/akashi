"""Exercise reconciliation with synthetic PostgreSQL and Qdrant responses."""

import contextlib
import io
import json
import os
import subprocess
import unittest
import urllib.error
from unittest.mock import Mock, patch
from uuid import UUID

import reconcile_qdrant as recon


def uid(number):
    return str(UUID(int=number))


ORG = uid(1)
OTHER = uid(2)
DATABASE = "postgresql://ops%40team:hidden%2Fsecret@db.invalid:6543/app%2Dname?sslmode=verify-full"
ENV = {"DATABASE_URL": DATABASE, "QDRANT_URL": "https://index.invalid:6334", "QDRANT_API_KEY": "test-key"}


def point(number, project="billing", stamp=100, org=ORG):
    payload = {"org_id": org}
    if project is not None:
        payload["project"] = project
    if stamp is not None:
        payload["valid_from_unix"] = stamp
    return {"id": uid(number), "payload": payload}


def page(*points, offset=None):
    return {"status": "ok", "result": {"points": list(points), "next_page_offset": offset}}


def response(data):
    resp = io.BytesIO(data if isinstance(data, bytes) else json.dumps(data).encode())
    resp.status = 200
    return resp


@patch.dict(os.environ, ENV, clear=True)
class ReconciliationTests(unittest.TestCase):
    def check(self, records, pages, *args, counts=()):
        stdout = io.StringIO()
        stderr = io.StringIO()
        db = "\n".join(json.dumps(row) for row in records)
        opener = Mock()
        opener.open.side_effect = [p if isinstance(p, Exception) else response(p) for p in pages]
        with (
            patch("sys.argv", ["reconcile_qdrant.py", *args]),
            patch.object(recon.urllib.request, "build_opener", return_value=opener),
            patch.object(recon, "run_psql", side_effect=[db, *counts]) as sql,
            contextlib.redirect_stdout(stdout),
            contextlib.redirect_stderr(stderr),
        ):
            code = recon.main()
        self.assertNotIn(DATABASE, stdout.getvalue() + stderr.getvalue())
        self.assertNotIn("test-key", stdout.getvalue() + stderr.getvalue())
        self.assertNotIn("private project", stdout.getvalue() + stderr.getvalue())
        report = json.loads(stdout.getvalue()) if stdout.getvalue() else None
        return code, report, [c.args[1] for c in sql.call_args_list], opener.open.call_args_list

    def test_scope_pages_and_metadata(self):
        records = [
            [ORG, uid(4), "private project|\nline", 100],
            [ORG, uid(5), None, 101],
            [ORG, uid(6), "billing", 100],
            [ORG, uid(7), "billing", 100],
            [ORG, uid(8), "billing", 100],
        ]
        pages = [
            page(point(4, "private project|\nline", 100.0), point(5, None, 101), offset=uid(6)),
            page(point(6, "moved"), point(7, stamp=None), point(8, stamp=99), point(9)),
        ]
        code, report, queries, requests = self.check(records, pages, "--org-id", ORG)
        self.assertEqual(1, code)
        self.assertEqual({
            "postgres_current_count": 5, "qdrant_count": 6, "org_scope": ORG,
            "missing_in_qdrant": 0, "extra_in_qdrant": 1, "stale_in_qdrant": 3,
        }, report)
        self.assertEqual(1, len(queries))
        self.assertIn(f"d.org_id = '{ORG}'::uuid", queries[0])
        self.assertIn("floor(extract(epoch FROM d.valid_from))", queries[0])
        self.assertEqual(2, len(requests))
        for call in requests:
            req = call.args[0]
            self.assertEqual("https://index.invalid:6333/collections/akashi_decisions/points/scroll", req.full_url)
            data = json.loads(req.data)
            self.assertFalse(data["with_vector"])
            self.assertEqual(["org_id", "project", "valid_from_unix"], data["with_payload"])
            self.assertEqual({"must": [{"key": "org_id", "match": {"value": ORG}}]}, data["filter"])
        self.assertNotIn("offset", json.loads(requests[0].args[0].data))
        self.assertEqual(uid(6), json.loads(requests[1].args[0].data)["offset"])

    def test_only_missing_and_stale_decisions_can_be_queued(self):
        records = [[ORG, uid(i), "billing", 100] for i in range(5, 8)]
        pages = [page(point(5), point(6, "old"))]
        code, report, queries, _ = self.check(records, pages, "--repair", "--org-id", ORG, counts=["2"])
        self.assertEqual(0, code)
        self.assertEqual(1, report["missing_in_qdrant"])
        self.assertEqual(1, report["stale_in_qdrant"])
        self.assertEqual(2, report["queued_repairs"])
        self.assertEqual(2, len(queries))
        for query in queries:
            self.assertIn("d.valid_to IS NULL AND d.embedding IS NOT NULL", query)
            self.assertIn("e.org_id = d.org_id AND e.decision_id = d.id", query)
        insert = queries[1]
        self.assertNotIn(uid(5), insert)
        self.assertIn(uid(6), insert)
        self.assertIn(uid(7), insert)
        self.assertIn("d.org_id = t.org_id AND d.id = t.decision_id", insert)
        self.assertIn("NOT EXISTS (SELECT 1 FROM search_outbox", insert)
        self.assertIn("SKIP LOCKED", insert)
        self.assertIn("ON CONFLICT (decision_id, operation) DO NOTHING", insert)
        self.assertNotIn("DO UPDATE", insert)
        self.assertNotIn("DELETE", insert)

    def test_existing_or_retired_targets_do_not_count_as_queued(self):
        rows = [[ORG, uid(i), "billing", 100] for i in range(3, 505)]
        code, report, queries, _ = self.check(rows, [page()], "--repair", counts=["500", "0"])
        self.assertEqual(1, code)
        self.assertEqual(500, report["queued_repairs"])
        self.assertEqual(502, report["missing_in_qdrant"])
        self.assertEqual(3, len(queries))
        self.assertNotIn(uid(504), queries[1])
        self.assertIn(uid(504), queries[2])

    def test_owner_mismatch_or_extra_never_overwritten(self):
        code, report, queries, _ = self.check(
            [[ORG, uid(3), "billing", 100]], [page(point(3, org=OTHER), point(4))], "--repair",
        )
        self.assertEqual(1, code)
        self.assertEqual(2, report["extra_in_qdrant"])
        self.assertEqual(1, report["missing_in_qdrant"])
        self.assertEqual(0, report["queued_repairs"])
        self.assertEqual(1, len(queries))

    def test_invalid_page_aborts_repair_before_writes(self):
        pages = [
            b"not json", {}, {"status": "error", "result": {"points": [], "next_page_offset": None}},
            {"status": "ok", "result": {"points": []}},
            {"status": "ok", "result": {"next_page_offset": None}},
            page({"id": uid(6)}), page({"id": "malformed", "payload": {"org_id": ORG}}),
            page({"id": uid(6), "payload": {}}), page(point(6, stamp=False)), page(point(6, stamp="100")),
            page(point(6, project=[])), page(point(6, org=OTHER)), page(point(5)),
            page(point(6), offset=uid(6)), page(offset=uid(7)), page(point(6), offset=0),
            urllib.error.HTTPError("https://index.invalid", 403, "test-key", {}, io.BytesIO(b"private project")),
            urllib.error.URLError(DATABASE),
        ]
        for index, invalid in enumerate(pages):
            with self.subTest(index=index):
                code, report, queries, _ = self.check(
                    [[ORG, uid(4), "billing", 100]], [page(point(5), offset=uid(6)), invalid],
                    "--repair", "--org-id", ORG,
                )
                self.assertEqual(2, code)
                self.assertIsNone(report)
                self.assertEqual(1, len(queries))

    def test_psql_does_not_expose_credentials_or_read_startup_files(self):
        error = subprocess.CompletedProcess([], 1, stdout="", stderr=DATABASE)
        with patch.object(recon.subprocess, "run", return_value=error) as run:
            with self.assertRaises(recon.ReconciliationError) as exc:
                recon.run_psql(DATABASE, "SELECT 1;")
        self.assertNotIn("hidden", str(exc.exception))
        argv = run.call_args.args[0]
        self.assertNotIn("hidden", " ".join(argv))
        self.assertIn("-X", argv)
        self.assertIn("-w", argv)
        env = run.call_args.kwargs["env"]
        self.assertEqual("ops@team", env["PGUSER"])
        self.assertEqual("hidden/secret", env["PGPASSWORD"])
        self.assertEqual("db.invalid", env["PGHOST"])
        self.assertEqual("6543", env["PGPORT"])
        self.assertEqual("app-name", env["PGDATABASE"])
        self.assertEqual("verify-full", env["PGSSLMODE"])
        self.assertNotIn("DATABASE_URL", env)
        self.assertNotIn("QDRANT_API_KEY", env)
