"""Exercise tag selection and release assembly without contacting a registry."""

import hashlib
import io
import json
import os
import shutil
import subprocess
import tarfile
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
  'image inspect')
    echo "linux/${5##*-} ${IMAGE_VERSION:-1.2.3} ${IMAGE_SHA:-$GITHUB_SHA}";;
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
        self.git("checkout", "main")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.git("checkout", "--detach", self.env["GITHUB_SHA"])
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

    def test_publish_requires_current_tag_and_no_release(self):
        self.package()
        calls = self.root / "calls"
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

    def test_publish_verified_release(self):
        out = self.package()
        calls = self.root / "calls"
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
        checksums = dict(reversed(line.split()) for line in manifest)
        self.assertEqual(set(checksums), {p.name for p in out.glob("akashi*.gz")} | {"akashi-1.2.3.tgz"})
        for name, digest in checksums.items():
            self.assertEqual(digest, hashlib.sha256((out / name).read_bytes()).hexdigest())
        published = next(line for line in commands.splitlines() if line.startswith("gh release create "))
        self.assertEqual(set(published.split("SHA256SUMS ")[1].split()), set(checksums))

    @staticmethod
    def archive(path, files):
        with tarfile.open(path, "w:gz") as archive:
            for name, content in files.items():
                member = tarfile.TarInfo(name)
                member.mode = 0o755
                member.size = len(content)
                archive.addfile(member, io.BytesIO(content))

    @staticmethod
    def manifest(directory, part):
        pattern = "*.tgz" if part == "chart" else f"*-{part}.tar.gz"
        with (directory / f"checksums-{part}.txt").open("w") as f:
            for path in sorted(directory.glob(pattern)):
                digest = hashlib.sha256(path.read_bytes()).hexdigest()
                f.write(f"{digest}  ./{path.name}\n")

    def chart(self, out, app_version="1.2.3"):
        self.archive(out / "akashi-1.2.3.tgz", {
            "akashi/Chart.yaml": f"name: akashi\nversion: 1.2.3\nappVersion: {app_version}\n".encode(),
            "akashi/values.yaml": b"replicaCount: 1",
            "akashi/templates/deployment.yaml": b"kind: Deployment",
        })

    def package(self, images=True):
        out = self.root / "dist"
        out.mkdir()
        self.chart(out)
        self.manifest(out, "chart")
        for arch in ("amd64", "arm64"):
            if images:
                (out / f"image-{arch}.tar.gz").write_bytes(b"docker save")
            for system in ("linux", "darwin"):
                info = f"version=1.2.3\nrevision={self.env['GITHUB_SHA']}\nos={system}\narch={arch}\n".encode()
                for binary in ("akashi", "akashi-local"):
                    self.archive(out / f"{binary}-1.2.3-{system}-{arch}.tar.gz", {
                        binary: b"synthetic executable",
                        "LICENSE": b"license",
                        "BUILDINFO": info,
                    })
            self.manifest(out, arch)
        return out

    def assert_rejected_before_docker(self):
        result = self.run_script("publish-release", "dist")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("Release verification failed", result.stderr)
        self.assertFalse((self.root / "calls").exists(), result.stderr)

    def test_publish_requires_every_expected_digest_exactly_once(self):
        out = self.package()
        manifest = out / "checksums-arm64.txt"
        lines = manifest.read_text().splitlines(keepends=True)
        for label, invalid in (
            ("partial", lines[1:]),
            ("omitted image", lines[:-1]),
            ("duplicate", lines + [lines[0].replace("./", "")]),
            ("other version", [line.replace("1.2.3", "9.8.7") for line in lines]),
            ("extra", lines + (out / "checksums-chart.txt").read_text().splitlines(keepends=True)),
            ("malformed", lines + ["ignored by sha256sum\n"]),
            ("traversal", ["0" * 64 + "  ../file\n"]),
            ("empty", []),
        ):
            with self.subTest(label):
                manifest.write_text("".join(invalid))
                self.assert_rejected_before_docker()

    def test_reject_missing_corrupt_or_linked_assets(self):
        out = self.package()
        stale = out / "akashi-1.2.2.tgz"
        stale.write_bytes(b"stale output")
        self.assert_rejected_before_docker()
        stale.unlink()
        for name in ("akashi-1.2.3-darwin-arm64.tar.gz", "image-amd64.tar.gz", "akashi-1.2.3.tgz"):
            with self.subTest(name):
                target = out / name
                backup = target.rename(self.root / name)
                self.assert_rejected_before_docker()
                target.write_bytes(b"corrupt")
                self.assert_rejected_before_docker()
                target.unlink()
                target.symlink_to(backup)
                self.assert_rejected_before_docker()
                target.unlink()
                backup.rename(target)

    def test_wrong_payload_with_matching_checksums_is_rejected(self):
        out = self.package()
        target = out / "akashi-1.2.3-darwin-arm64.tar.gz"
        original = target.read_bytes()
        for contents in (b"invalid archive", (out / "akashi-1.2.3-linux-arm64.tar.gz").read_bytes()):
            target.write_bytes(contents)
            self.manifest(out, "arm64")
            self.assert_rejected_before_docker()
        self.archive(target, {
            "akashi": b"synthetic executable",
            "LICENSE": b"license",
            "BUILDINFO": f"version=1.2.2\nrevision={self.env['GITHUB_SHA']}\nos=darwin\narch=arm64\n".encode(),
        })
        self.manifest(out, "arm64")
        self.assert_rejected_before_docker()
        target.write_bytes(original)
        self.manifest(out, "arm64")
        self.chart(out, app_version="1.2.2")
        self.manifest(out, "chart")
        self.assert_rejected_before_docker()

    def test_image_version_and_revision_checked_before_login(self):
        self.package()
        for var in ("IMAGE_VERSION", "IMAGE_SHA"):
            self.env[var] = "wrong"
            result = self.run_script("publish-release", "dist")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Image metadata mismatch", result.stderr)
            self.assertNotIn("login", (self.root / "calls").read_text())
            del self.env[var]

    def operation(self, *flags, version="1.2.3"):
        return subprocess.run(
            ["python3", "scripts/verify_release.py", "dist", version, self.env["GITHUB_SHA"],
             "--receipt-operation", *flags],
            cwd=self.root, env=self.env, capture_output=True,
        )

    def test_receipt_operation_pins_saved_images_and_public_assets(self):
        out = self.package()
        result = self.operation()
        self.assertEqual(result.returncode, 0, result.stderr)
        op = json.loads(result.stdout)
        self.assertEqual(op["tag"], "v1.2.3")
        self.assertEqual(op["revision"], self.env["GITHUB_SHA"])
        self.assertEqual(op["repository"], "ashita-ai/akashi")
        self.assertEqual(op["registry_tags"], [
            "ghcr.io/ashita-ai/akashi:1.2.3", "ghcr.io/ashita-ai/akashi:1.2.3-amd64",
            "ghcr.io/ashita-ai/akashi:1.2.3-arm64",
        ])
        self.assertEqual(len(op["sha256"]), 11)
        self.assertEqual(op["sha256"], {
            path.name: hashlib.sha256(path.read_bytes()).hexdigest()
            for path in out.iterdir() if not path.name.startswith("checksums-")
        })
        self.assertEqual(result.stdout, (json.dumps(op, sort_keys=True, separators=(",", ":")) + "\n").encode())
        manifest = out / "checksums-amd64.txt"
        lines = manifest.read_text().splitlines(keepends=True)
        manifest.write_text("".join(reversed(lines)))
        self.assertEqual(result.stdout, self.operation("--images").stdout)
        # A replaced image with an updated, valid checksum must still break the approval.
        target = out / "image-amd64.tar.gz"
        target.write_bytes(b"another image")
        self.assertNotEqual(self.operation().returncode, 0)
        self.manifest(out, "amd64")
        changed = self.operation()
        self.assertEqual(changed.returncode, 0, changed.stderr)
        self.assertNotEqual(changed.stdout, result.stdout)
        self.assertFalse((self.root / "calls").exists())

    def test_receipt_operation_cannot_cover_a_partial_release(self):
        self.package(images=False)
        for result in (self.operation(), self.operation("--part", "chart"),
                       self.operation(version="0.0.0-ci-123456789abc"), self.operation(version="01.2.3")):
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, b"")
        self.assertFalse((self.root / "calls").exists())

    def test_candidate_without_saved_images_cannot_publish(self):
        out = self.package(images=False)
        result = subprocess.run(
            ["python3", "scripts/verify_release.py", out, "1.2.3", self.env["GITHUB_SHA"]],
            cwd=self.root, env=self.env, capture_output=True, text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(result.stdout.splitlines()), 9)
        self.assert_rejected_before_docker()
