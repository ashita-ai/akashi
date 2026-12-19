"""Exercise the advisory comparison without real credentials, Docker or network access."""

import argparse
import contextlib
import gzip
import io
import json
import subprocess
import sys
import unittest
import urllib.error
from unittest.mock import Mock, patch

import release_registry as registry
import release_shadow as shadow
import test_release
import verify_release

VERSION = "1.2.3"
INDEX = registry.REGISTRY + "/manifests/" + VERSION
ASSETS = shadow.GITHUB + "/releases/123/assets?per_page=100"
COMMIT = shadow.GITHUB + "/commits/refs/tags/v" + VERSION
RELEASE = shadow.GITHUB + "/releases/tags/v" + VERSION


def descriptor(data, media):
    return {"mediaType": media, "size": len(data), "digest": registry.digest(data)}


def config(revision, arch, layers):
    return shadow.encode({
        "architecture": arch, "os": "linux",
        "rootfs": {"type": "layers", "diff_ids": [registry.digest(body) for body in layers]},
        "config": {"Labels": {"org.opencontainers.image.revision": revision,
                              "org.opencontainers.image.version": VERSION}},
    })


class ComparisonTests(unittest.TestCase):
    def setUp(self):
        self.build = test_release.ReleaseTests()
        self.addCleanup(self.build.doCleanups)
        self.build.setUp()
        self.root = self.build.root
        self.dist = self.build.package()
        self.revision = self.build.env["GITHUB_SHA"]
        self.responses = {}
        self.calls = []
        self.layers = {}
        for arch in registry.ARCHES:
            layers = [b"base", arch.encode()]
            self.layers[arch] = layers
            self.save_image(arch, layers)
        self.publish_images()
        self.responses[COMMIT] = shadow.encode({"sha": self.revision})
        self.responses[RELEASE] = shadow.encode({"tag_name": "v" + VERSION, "draft": False,
                                                 "prerelease": False, "id": 123})
        # Exercise the real checksum writer and release asset selection.
        result = self.build.run_script("publish-release", "dist")
        self.assertEqual(result.returncode, 0, result.stderr)
        commands = (self.root / "calls").read_text().splitlines()
        command = next(c for c in commands if c.startswith("gh release create "))
        names = ["SHA256SUMS", *command.split("SHA256SUMS ")[1].split()]
        self.public = {name: (self.dist / name).read_bytes() for name in names}
        self.number = 0

    def save_image(self, arch, layers, *, revision=None, extra=None):
        image = {"Config": "config.json", "RepoTags": [f"akashi-release:{VERSION}-{arch}"],
                 "Layers": ["base.tar", "last.tar.gz"]}
        self.build.archive(self.dist / f"image-{arch}.tar.gz", {
            "manifest.json": shadow.encode([image]), "base.tar": layers[0],
            "last.tar.gz": gzip.compress(layers[1], mtime=10),
            "config.json": config(revision or self.revision, arch, layers), **(extra or {}),
        })
        self.build.manifest(self.dist, arch)

    def publish_images(self, family=0, *, wrong_layers=False):
        def blob(data, media):
            self.responses[registry.REGISTRY + "/blobs/" + registry.digest(data)] = data
            return descriptor(data, media)

        def manifest(data, tag):
            raw = shadow.encode(data)
            self.responses[registry.REGISTRY + "/manifests/" + registry.digest(raw)] = raw
            self.responses[tag] = raw
            return descriptor(raw, data["mediaType"])

        children = []
        for arch, layers in self.layers.items():
            files = list(reversed(layers)) if wrong_layers else layers
            body = {"mediaType": registry.MANIFEST[family], "schemaVersion": 2,
                    "config": blob(config(self.revision, arch, layers), registry.CONFIG[family]),
                    "layers": [blob(gzip.compress(layer, mtime=22), registry.GZIP[family]) for layer in files]}
            item = manifest(body, INDEX + "-" + arch)
            item["platform"] = {"os": "linux", "architecture": arch}
            children.append(item)
        manifest({"mediaType": registry.INDEX[family], "schemaVersion": 2, "manifests": children}, INDEX)

    def fetch(self, url, limit, **kwargs):
        self.calls.append(url)
        if url.startswith("https://ghcr.io/token?"):
            self.assertIn("scope=repository:ashita-ai/akashi:pull", url)
            return b'{"token":"anonymous-only"}'
        if url.startswith(registry.REGISTRY):
            self.assertEqual(kwargs["token"], "anonymous-only")
        else:
            self.assertNotIn("token", kwargs)
        if url == ASSETS:
            self.responses[url] = shadow.encode([
                {"name": name, "id": i, "size": len(data), "state": "uploaded"}
                for i, (name, data) in enumerate(self.public.items(), 1)
            ])
            for i, data in enumerate(self.public.values(), 1):
                self.responses[shadow.GITHUB + "/releases/assets/" + str(i)] = data
        return self.responses[url]

    def run_check(self, status, *, command="audit", pin=None, fetch=None):
        self.number += 1
        self.calls = []
        self.folder = self.root / str(self.number)
        args = argparse.Namespace(command=command, version=VERSION, out=self.folder)
        if command != "observe":
            args.dist, args.revision, args.operation_sha256 = self.dist, self.revision, pin
        else:
            args.expected_sha256 = pin
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            code = shadow.run(args, fetch or self.fetch)
        self.output = output.getvalue()
        report = json.loads((self.folder / "report.json").read_bytes())
        self.assertEqual(report["status"], status, report)
        self.assertEqual(code, {"mismatch": 1, "unavailable": 2, "invalid_candidate": 2}.get(status, 0))
        self.assertEqual(report["authorization"], "not_evaluated")
        for name, digest in report["sha256"].items():
            self.assertEqual(verify_release.checksum(self.folder / name), digest)
        return report

    def test_plan_is_offline_and_identical_to_receipt_operation(self):
        report = self.run_check("prepared", command="plan")
        self.assertEqual(self.calls, [])
        operation = verify_release.release_operation(self.dist, VERSION, self.revision)
        self.assertEqual((self.folder / "operation.json").read_text(), operation + "\n")
        self.assertEqual(len(json.loads(operation)["sha256"]), 11)
        self.assertEqual(len(self.public), 10)
        for family in (0, 1):
            self.publish_images(family)
            result = self.run_check("matched", pin=report["sha256"]["operation.json"])
            self.assertTrue(result["operation_pin_matches"])
            self.assertEqual(result["sha256"]["observed.json"], report["sha256"]["expected.json"])
            self.assertEqual(result["differences"], [])
            self.assertEqual(self.calls.count(INDEX), 2)
            self.assertEqual(self.calls.count(ASSETS), 2)
            self.assertIn(registry.REGISTRY + "/manifests/" + registry.digest(self.responses[INDEX]), self.calls)

    def test_observation_uses_no_build_or_approval_inputs(self):
        self.dist.rename(self.root / "hidden")
        self.run_check("observed", command="observe")
        self.assertFalse((self.folder / "operation.json").exists())
        self.assertEqual(json.loads((self.folder / "observed.json").read_text())["revision"], self.revision)

    def test_check_after_candidate_expiry_requires_exact_observation_bytes(self):
        pin = self.run_check("prepared", command="plan")["sha256"]["expected.json"]
        self.dist.rename(self.root / "hidden")
        self.run_check("matched", command="observe", pin=pin)
        self.public["SHA256SUMS"] += b" "
        report = self.run_check("mismatch", command="observe", pin=pin)
        self.assertEqual(report["differences"][0]["expected"], pin)
        self.assertNotEqual(report["sha256"]["observed.json"], pin)

    def test_changed_image_with_fresh_checksums_does_not_match_operation_pin(self):
        pin = self.run_check("prepared", command="plan")["sha256"]["operation.json"]
        self.save_image("arm64", [b"base", b"substitute"])
        result = self.run_check("invalid_candidate", pin=pin)
        self.assertNotEqual(pin, result["sha256"]["operation.json"])
        self.assertEqual(self.calls, [])
        self.assertIn("operation pin mismatch", self.output)

    def test_inconsistent_saved_images_are_rejected(self):
        for change in ({"revision": "0" * 40}, {"extra": {"last.tar.gz": b"changed"}},
                       {"extra": {"index.json": b'{"schemaVersion":2,"manifests":[]}'}},
                       {"extra": {"manifest.json": b'[{},{}]'}}):
            self.save_image("arm64", self.layers["arm64"], **change)
            self.run_check("invalid_candidate")
            self.assertEqual(self.calls, [])

    def test_missing_extra_modified_files_and_moved_tag(self):
        self.responses[COMMIT] = shadow.encode({"sha": "e" * 40})
        del self.public["akashi-1.2.3.tgz"]
        self.public["surprise"] = b"extra"
        self.public["SHA256SUMS"] = b"rewritten"
        report = self.run_check("mismatch")
        diff = {row["field"]: row for row in report["differences"]}
        self.assertEqual(set(diff), {"revision", "assets/akashi-1.2.3.tgz", "assets/surprise", "assets/SHA256SUMS"})
        self.assertIsNone(diff["assets/akashi-1.2.3.tgz"]["observed"])
        self.assertIsNone(diff["assets/surprise"]["expected"])

    def test_republished_image_with_consistent_new_metadata(self):
        self.layers["amd64"][-1] = b"replacement"
        self.publish_images()
        report = self.run_check("mismatch")
        self.assertEqual([row["field"] for row in report["differences"]], ["images/amd64"])
        self.assertTrue((self.folder / "observed.json").is_file())

    def test_inconsistent_images_never_produce_a_complete_observation(self):
        for failure in ("alias", "layers", "blob", "digest", "duplicate", "variant"):
            self.publish_images(wrong_layers=failure == "layers")
            if failure == "alias":
                self.responses[INDEX + "-amd64"] = self.responses[INDEX + "-arm64"]
            if failure == "blob":
                key = next(k for k in self.responses if "/blobs/" in k)
                self.responses[key] = b"x" * len(self.responses[key])
            if failure in ("duplicate", "variant"):
                index = json.loads(self.responses[INDEX])
                platform = index["manifests"][1]["platform"]
                platform.update({"architecture": "amd64"} if failure == "duplicate" else {"variant": "v6"})
                raw = shadow.encode(index)
                self.responses[INDEX] = raw
                self.responses[registry.REGISTRY + "/manifests/" + registry.digest(raw)] = raw
            if failure == "digest":
                self.responses[registry.REGISTRY + "/manifests/" + registry.digest(self.responses[INDEX])] = b"x"
            with self.subTest(failure):
                report = self.run_check("mismatch")
                self.assertEqual(report["failures"][0]["stage"], "registry")
                self.assertFalse((self.folder / "observed.json").exists())
                self.assertTrue((self.folder / "partial.json").exists())

    def test_keep_evidence_if_only_one_destination_is_reachable(self):
        for service in ("github", "registry"):
            def offline(url, *args, **kwargs):
                if url.startswith(shadow.GITHUB if service == "github" else registry.REGISTRY):
                    raise urllib.error.HTTPError("https://example.org/?secret", 403, "secret", {}, None)
                return self.fetch(url, *args, **kwargs)

            report = self.run_check("unavailable", fetch=offline)
            self.assertEqual(report["failures"], [{"stage": service, "kind": "HTTPError", "http_status": 403}])
            self.assertNotIn("secret", self.output + str(report))
            self.assertFalse((self.folder / "observed.json").exists())
            partial = json.loads((self.folder / "partial.json").read_text())
            self.assertEqual(set(partial), {"images"} if service == "github" else {"revision", "assets"})
        self.public["SHA256SUMS"] += b"x"
        self.run_check("mismatch", fetch=offline)

    def test_failure_between_image_pushes_records_readable_tags(self):
        def interrupted(url, *args, **kwargs):
            if url in (INDEX, INDEX + "-arm64", RELEASE):
                raise urllib.error.HTTPError(url, 404, "missing", {}, None)
            return self.fetch(url, *args, **kwargs)

        report = self.run_check("unavailable", fetch=interrupted)
        self.assertEqual(len(report["failures"]), 2)
        self.assertFalse((self.folder / "observed.json").exists())
        sources = json.loads((self.folder / "sources.json").read_bytes())
        self.assertEqual(sources, {"unverified_registry_tags": {
            VERSION: None, VERSION + "-arm64": None,
            VERSION + "-amd64": registry.digest(self.responses[INDEX + "-amd64"]),
        }})

    def test_unstable_metadata_and_short_downloads_are_inconclusive(self):
        for name in (INDEX, INDEX + "-amd64", COMMIT, ASSETS, "short", "duplicate", "oversize"):
            def unstable(url, *args, **kwargs):
                data = self.fetch(url, *args, **kwargs)
                if url == name and self.calls.count(url) == 2:
                    if url == COMMIT:
                        return shadow.encode({"sha": "a" * 40})
                    if url == ASSETS:
                        return shadow.encode(json.loads(data)[:-1])
                    return data + b" "
                if name == "short" and "/releases/assets/" in url:
                    return data[:-1]
                if url == ASSETS and name in ("duplicate", "oversize"):
                    items = json.loads(data)
                    if name == "duplicate":
                        items.append(items[0])
                    else:
                        items[0]["size"] = shadow.MAX_ASSET + 1
                    return shadow.encode(items)
                return data

            with self.subTest(name):
                self.run_check("unavailable", fetch=unstable)
                self.assertFalse((self.folder / "observed.json").exists())

    def test_cli_keeps_prior_evidence_and_refuses_unstable_tags(self):
        script = self.root / "scripts/release_shadow.py"
        args = [sys.executable, script, "plan", self.dist, VERSION, self.revision, "--out", self.root / "plan"]
        subprocess.run(args, capture_output=True, check=True)
        self.assertEqual(subprocess.run(args, capture_output=True).returncode, 2)
        for version in ("1.2.3-rc", "1.2.03", "../1.2.3"):
            args = [sys.executable, script, "observe", version, "--out", self.root / "ignored"]
            self.assertEqual(subprocess.run(args, capture_output=True).returncode, 2)
        self.assertFalse((self.root / "ignored").exists())


class TransportTests(unittest.TestCase):
    @patch("urllib.request.build_opener")
    def test_redirect_strips_token_and_disallows_untrusted_hosts(self, opener):
        def redirect(location):
            return urllib.error.HTTPError(INDEX, 307, "redirect", {"Location": location}, io.BytesIO())

        download = opener.return_value.open
        response = io.BytesIO(b"ok")
        response.status = 200
        response.headers = {}
        download.side_effect = [redirect("https://pkg-containers.githubusercontent.com/file"), response]
        self.assertEqual(shadow.get(INDEX, 2, token="private"), b"ok")
        first, second = download.call_args_list
        self.assertEqual(first.args[0].get_header("Authorization"), "Bearer private")
        self.assertFalse(second.args[0].has_header("Authorization"))
        for target in ("http://objects.githubusercontent.com", "https://example.org",
                       "https://objects.githubusercontent.com@evil.example"):
            download.side_effect = [redirect(target)]
            with self.assertRaises(registry.InvalidEvidence):
                shadow.get(INDEX, 10, token="private")
        with self.assertRaises(registry.InvalidEvidence):
            shadow.get(COMMIT, 10, token="private")

    def test_bounded_downloads_and_decoding(self):
        for size, limit in (("4", 2), ("4", 5), (None, 2)):
            stream = io.BytesIO(b"abc")
            stream.status, stream.headers = 200, {"Content-Length": size}
            with patch("urllib.request.build_opener", return_value=Mock(open=lambda *a, **kw: stream)):
                with self.assertRaises(registry.InvalidEvidence):
                    shadow.get(COMMIT, limit)
        for invalid in (b'{"token":"a","token":"b"}', b'{"id":NaN}', b' ' * (registry.MAX_JSON + 1)):
            with self.assertRaises(registry.InvalidEvidence):
                registry.decode(invalid)
        with patch.object(registry, "MAX_LAYER", 5):
            with self.assertRaises(registry.InvalidEvidence):
                registry.layer_id(gzip.compress(b"123456"), True)
