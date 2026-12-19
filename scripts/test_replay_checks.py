"""Synthetic checks for the private, chronological citation replay."""

import contextlib
import gzip
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import replay_checks as replay


class ReplayTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.execute("""CREATE TABLE decisions
            (org_id, project, id, valid_from, precedent_ref, valid_to, agent_context)""")

        def add(name, second, ref=None, project="library", org=replay.ORG, end=None):
            task = json.dumps({"client": {"task": "private example " + name}})
            self.db.execute("INSERT INTO decisions VALUES (?,?,?,?,?,?,?)",
                            (org, project, name, "2026-02-01T00:00:" + second + "Z", ref, end, task))

        add("original", "00")
        add("revision", "00.1", "original")
        add("tied", "00.100000", "revision")
        add("last", "01", "revision")
        add("other project", "01", "original", project="shop")
        add("other org", "01", "original", org="other")
        add("retired", "00", end="2026-02-02T00:00:00Z")
        add("stale", "01", "retired")
        self.db.commit()

    def test_sample(self):
        self.db.execute("UPDATE decisions SET valid_from='2026-02-01 00:00:01' WHERE id='last'")
        self.assertEqual(replay.partition("Deep Review"), replay.partition(" deep  REVIEW "))
        rows = replay.cases(self.db)
        self.assertEqual([r[1] for r in rows], ["revision", "original"])
        self.assertEqual(replay.cases(self.db, exclude_project="library"), [])
        self.assertEqual(replay.cases(self.db, project="library"), rows)
        splits = [replay.cases(self.db, split=s) for s in ("dev", "holdout")]
        self.assertCountEqual(splits[0] + splits[1], rows)

    async def test_handoff_vs_recent(self):
        # The cited decision is exactly a day old and has fallen out of
        # the latest five. The next sample loses a recent citation.
        for i in range(6):
            self.db.execute("""INSERT INTO decisions (org_id, project, id, valid_from)
                VALUES (?, 'library', ?, ?)""", (replay.ORG, str(i), f"2026-02-01T01:00:0{i}Z"))
        samples = [("archive", target, "2026-02-02T00:00:00Z", "library")
                   for target in ("original", "5")]

        async def tool(*args, **kwargs):
            return {"decisions": [{"id": "original"}]}

        counts = await replay.measure(self.db, tool, samples, resume=True)
        self.assertEqual((counts["resume_gained"], counts["resume_lost"]), (1, 1))
        self.assertEqual((counts["older_pairs"], counts["older_resume_five"]), (1, 1))

    async def test_mixed_precision_cutoff(self):
        self.db.execute("UPDATE decisions SET valid_from='2026-02-01T00:00:00.100000Z' WHERE id='revision'")
        self.db.execute("UPDATE decisions SET valid_from='2026-02-01T00:00:00.1Z' WHERE id='tied'")

        async def tool(*args, **kwargs):
            return {"decisions": [{"id": "tied"}]}

        with self.assertRaisesRegex(RuntimeError, "future decision"):
            await replay.measure(self.db, tool, replay.cases(self.db))

    async def test_copy_and_cutoff(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        source = Path(folder.name) / "original.db"
        with contextlib.closing(sqlite3.connect(source)) as dest:
            self.db.backup(dest)
        archive = source.with_suffix(".db.gz")
        original = gzip.compress(source.read_bytes())
        archive.write_bytes(original)
        paths = []

        @contextlib.asynccontextmanager
        async def server(binary, home, private):
            self.assertTrue(private)
            paths.append(Path(home))
            with contextlib.closing(sqlite3.connect(Path(home) / "local.db")) as db:
                async def tool(seq, name, project, query, limit, resume):
                    self.assertTrue(resume)
                    self.assertEqual((name, project, limit), ("akashi_check", "library", 5))
                    visible = {r[0] for r in db.execute(
                        "SELECT id FROM decisions WHERE valid_to IS NULL AND project=? AND org_id=?",
                        (project, replay.ORG))}
                    if seq == 2:
                        self.assertEqual(visible, {"original", "revision", "tied"})
                        return {"decisions": [{"id": "original"}, {"id": "revision"}],
                                "recent_activity": [{"id": "tied"}]}
                    self.assertEqual(visible, {"original"})
                    return {"decisions": [{"id": "original"}]}
                yield None, None, tool

        with patch.object(replay, "local_server", server):
            counts = await replay.replay(Path("fake"), archive, resume=True)
        self.assertEqual((counts["resume_first"], counts["resume_five"], counts["resume_records"]), (1, 2, 4))
        self.assertEqual((counts["first"], counts["top_five"], counts["records"]), (1, 2, 3))
        self.assertEqual((counts["recent_five"], counts["recent_records"]), (2, 4))
        self.assertEqual((counts["recent_at_size"], counts["either"]), (2, 2))
        self.assertNotIn("private", json.dumps(counts))
        self.assertEqual(archive.read_bytes(), original)
        self.assertFalse(paths[0].exists())

    async def test_reject_invalid_results(self):
        samples = replay.cases(self.db)
        for result in ({"decisions": [{"id": "last"}]},
                       {"decisions": [], "recent_activity": [{"id": "last"}]},
                       {"decisions": [{"id": "original"}], "recent_activity": [{"id": "original"}]},
                       {"decisions": [], "recent_activity": [{"id": "original"}],
                        "precedent_ref_hint": "original"},
                       {"decisions": [{"id": "other org"}]},
                       {"decisions": [], "precedent_ref_hint": "original"},
                       {"decisions": [{"id": "original"}], "partial_match": True,
                        "precedent_ref_hint": "original"}):
            async def tool(*args, **kwargs):
                return result
            with self.assertRaises(RuntimeError):
                await replay.measure(self.db, tool, samples, resume=True)
