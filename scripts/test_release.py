"""Exercise tag selection and release assembly without contacting a registry."""

import hashlib
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parent


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.env = {
            "PATH": str(self.root) + os.pathsep + os.environ["PATH"],
            "HOME": str(self.root),
            "GITHUB_EVENT_NAME": "push",
            "GITHUB_REF": "refs/tags/v1.2.3",
            "GITHUB_REPOSITORY": "ashita-ai/akashi",
            "GITHUB_ACTOR": "ci",
            "GH_TOKEN": "placeholder",
            "LOG": str(self.root / "calls"),
        }
        shutil.copytree(
            SCRIPTS,
            self.root / "scripts",
            ignore=shutil.ignore_patterns("*.pyc", "__pycache__"),
        )
        self.git("init", "-b", "main")
        self.git("config", "user.name", "Release test")
        self.git("config", "user.email", "test@example.invalid")
        self.git("commit", "--allow-empty", "-m", "First")
        self.git("tag", "-a", "v1.2.3", "-m", "Stable")
        self.env["GITHUB_SHA"] = self.git("rev-parse", "HEAD")
        self.git("commit", "--allow-empty", "-m", "Second")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.git("checkout", "--detach", self.env["GITHUB_SHA"])
        # Synthetic fixture calls cannot use a real registry, credentials or Docker daemon.
        for name in ("docker", "gh"):
            exe = self.root / name
            exe.write_text("""#!/usr/bin/env bash
echo "${0##*/} $*" >> "$LOG"
case "$1 $2" in
  'api --paginate') echo "$RELEASES"; exit "${API_STATUS:-0}";;
  'api repos/'*) echo "${REMOTE_SHA:-$GITHUB_SHA}";;
  'inspect -f')
    if [[ $3 == *Architecture* ]]; then echo "${4##*-}"; else echo "$GITHUB_SHA"; fi;;
  'login ghcr.io') cat >/dev/null;;
esac
""")
            exe.chmod(0o700)

    def git(self, *args):
        return subprocess.run(
            ["git", *args],
            cwd=self.root,
            env=self.env,
            check=True,
            capture_output=True,
            text=True,
        ).stdout.strip()

    def run_script(self, script="release-version", *args):
        return subprocess.run(
            ["bash", f"scripts/{script}.sh", *args],
            cwd=self.root,
            env=self.env,
            capture_output=True,
            text=True,
        )

    def test_tag_requires_exact_commit_on_main(self):
        self.assertEqual(self.run_script().stdout.strip(), "1.2.3")
        for tag in ("v01.2.3", "v1.2.3-rc.1", "v1.2", "v9.9.9"):
            self.env["GITHUB_REF"] = "refs/tags/" + tag
            self.assertNotEqual(self.run_script().returncode, 0)
        self.git("commit", "--allow-empty", "-m", "Side branch")
        self.git("tag", "v9.9.9")
        self.env["GITHUB_SHA"] = self.git("rev-parse", "HEAD")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.env["GITHUB_REF"] = "refs/tags/v1.2.3"
        self.assertNotEqual(self.run_script().returncode, 0)

    def test_untagged_and_manual_runs_cannot_publish(self):
        for event, ref in (
            ("push", "refs/heads/main"),
            ("pull_request", "refs/pull/123/merge"),
            ("workflow_dispatch", "refs/tags/v1.2.3"),
        ):
            self.env.update(GITHUB_EVENT_NAME=event, GITHUB_REF=ref)
            self.assertEqual(
                self.run_script().stdout.strip(),
                "0.0.0-ci-" + self.env["GITHUB_SHA"][:12],
            )
            self.assertNotEqual(self.run_script("publish-release", ".").returncode, 0)
            self.assertFalse((self.root / "calls").exists())

    def test_publish_checks_archives_before_login(self):
        out = self.root / "dist"
        out.mkdir()
        (out / "akashi-1.2.3.tgz").write_bytes(b"chart")
        (out / "checksums-chart.txt").write_text(
            f"{hashlib.sha256(b'chart').hexdigest()}  akashi-1.2.3.tgz\n"
        )
        for arch in ("amd64", "arm64"):
            names = [f"image-{arch}.tar.gz"]
            names.extend(
                f"{b}-1.2.3-{system}-{arch}.tar.gz"
                for b in ("akashi", "akashi-local")
                for system in ("linux", "darwin")
            )
            with (out / f"checksums-{arch}.txt").open("w") as f:
                for name in names:
                    (out / name).write_bytes(name.encode())
                    f.write(f"{hashlib.sha256(name.encode()).hexdigest()}  {name}\n")
        target = out / "akashi-1.2.3-darwin-arm64.tar.gz"
        target.write_bytes(b"corrupt")
        self.assertNotEqual(self.run_script("publish-release", "dist").returncode, 0)
        calls = self.root / "calls"
        self.assertNotIn("login", calls.read_text() if calls.exists() else "")
        target.write_bytes(target.name.encode())
        for releases, status in (("v1.2.3", "0"), ("", "1")):
            self.env.update(RELEASES=releases, API_STATUS=status)
            self.assertNotEqual(
                self.run_script("publish-release", "dist").returncode, 0
            )
            self.assertNotIn("login", calls.read_text())
        self.env.update(RELEASES="v1.2.2", API_STATUS="0")
        self.env["REMOTE_SHA"] = "moved"
        self.assertNotEqual(self.run_script("publish-release", "dist").returncode, 0)
        self.assertNotIn("login", calls.read_text())
        del self.env["REMOTE_SHA"]
        result = self.run_script("publish-release", "dist")
        self.assertEqual(result.returncode, 0, result.stderr)
        commands = calls.read_text()
        self.assertEqual(commands.count("docker push "), 2)
        self.assertIn(
            "imagetools create --tag ghcr.io/ashita-ai/akashi:1.2.3 ", commands
        )
        self.assertIn("gh release create v1.2.3", commands)
        manifest = (out / "SHA256SUMS").read_text().splitlines()
        self.assertEqual(len(manifest), 9)
        self.assertFalse(any("image-" in line for line in manifest))
