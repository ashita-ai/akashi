"""Run the detached signing demo on synthetic data with the real local binary."""

import contextlib
import io
import json
import shutil
import sqlite3
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import demo_receipts


@unittest.skipUnless(shutil.which("go") and shutil.which("node"), "requires Go and Node.js")
class ReceiptDemoTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(__file__).resolve().parents[1]
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.binary = Path(tmp.name) / "akashi-local"
        subprocess.run(["go", "build", "-tags", "lite", "-o", cls.binary, "./cmd/akashi-local"],
                       cwd=root, check=True, capture_output=True)

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.directory = Path(tmp.name) / "stage #1"
        console = patch("sys.stdout", new=io.StringIO())
        console.start()
        self.addCleanup(console.stop)

    def test_portable_review(self):
        demo_receipts.demo(self.binary, self.directory)
        page = (self.directory / "review.html").read_text()
        self.assertIn("Matches the expected result", page)
        self.assertIn("same owner for multiple roles", page)
        self.assertEqual(page.count("demo-operator"), 4)
        with self.assertRaises(FileExistsError):
            demo_receipts.demo(self.binary, self.directory)
        # Give the auditor only the eight public inputs, with no database.
        review = self.directory.parent / "review"
        review.mkdir()
        args = [self.binary, "receipt", "review", "--require-applied"]
        for flag, name in (
            ("policy", "policy.json"), ("plan", "plan.json"), ("operation", "candidate"),
            ("state", "before"), ("expected", "expected"), ("output", "output"),
            ("observation", "observed"),
        ):
            shutil.copy(self.directory / name, review)
            args.extend(["--" + flag, name])
        shutil.copy(self.directory / "observation.json", review)
        args.append("observation.json")
        report = json.loads(subprocess.check_output(args, cwd=review, env={"HOME": str(review)}))
        self.assertEqual(report["status"], "archived_trail_verified")
        self.assertFalse(report["current_decision_checked"])
        self.assertTrue(report["observation_matches"])
        self.assertEqual(len(set(report["key_sha256"].values())), 4)
        self.assertEqual(len(list(review.iterdir())), 8)
        (review / "candidate").write_bytes(b"version three\n")
        result = subprocess.run(args, cwd=review, env={"HOME": str(review)}, capture_output=True)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, b"")

    def test_refused_execution_signature_rolls_back(self):
        run = subprocess.run

        def corrupt(args, **kwargs):
            if args[1:4] == ["receipt", "attach", "execution"]:
                Path(args[args.index("--signature") + 1]).write_bytes(b"x" * 64)
            return run(args, **kwargs)

        with patch.object(subprocess, "run", corrupt), self.assertRaisesRegex(RuntimeError, "execution signature"):
            demo_receipts.demo(self.binary, self.directory)
        with contextlib.closing(sqlite3.connect(self.directory / "target.db")) as db:
            self.assertEqual(db.execute("SELECT * FROM slot").fetchall(), [(41, b"version one\n")])
            self.assertEqual(db.execute("SELECT count(*) FROM changes").fetchone(), (0,))
        for name in ("execution.json", "output", "observed", "observation.json"):
            self.assertFalse((self.directory / name).exists())
