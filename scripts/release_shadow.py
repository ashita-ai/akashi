"""Compare a frozen Akashi release to public GitHub and GHCR downloads, without publishing."""

import argparse
import datetime
import http.client
import json
import os
import re
import sys
import tarfile
import urllib.error
import urllib.parse
import urllib.request
import zlib
from pathlib import Path

from release_registry import (
    ARCHES, MAX_JSON, REPOSITORY, Inconsistent, InvalidEvidence, check, decode,
    read_images, saved_config, sha,
)
from verify_release import release_inputs

GITHUB = "https://api.github.com/repos/" + REPOSITORY
MAX_ASSET = 128 << 20
FORMAT = "akashi/published-release/v1"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def get(url, limit, *, token=None, accept="application/octet-stream"):
    """Only anonymous GETs and a registry-issued pull token. Never forward it to a CDN."""
    opener = urllib.request.build_opener(NoRedirect)
    headers = {"Accept": accept, "User-Agent": "akashi-release-shadow"}
    if token:
        check(url.startswith("https://ghcr.io/v2/" + REPOSITORY + "/"), "unexpected token destination")
        headers["Authorization"] = "Bearer " + token
    for _ in range(4):
        try:
            with opener.open(urllib.request.Request(url, headers=headers), timeout=45) as response:
                check(response.status == 200, "unexpected HTTP response")
                size = response.headers.get("Content-Length")
                if size is not None:
                    check(size.isascii() and size.isdigit() and int(size) <= limit, "invalid response size")
                body = response.read(limit + 1)
                check(size is None or int(size) == len(body), "incomplete response")
                check(len(body) <= limit, "response exceeded size limit")
                return body
        except urllib.error.HTTPError as error:
            with error:
                if error.code not in (301, 302, 303, 307, 308):
                    raise
                url = error.headers["Location"]
                target = urllib.parse.urlsplit(url or "")
                check(target.scheme == "https" and target.netloc in (
                    "release-assets.githubusercontent.com", "objects.githubusercontent.com",
                    "pkg-containers.githubusercontent.com",
                ), "unexpected download redirect")
                headers.pop("Authorization", None)
    raise InvalidEvidence("too many redirects")


def encode(value):
    return (json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False) + "\n").encode()


def write(folder, name, value):
    with os.fdopen(os.open(folder / name, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "wb") as out:
        out.write(encode(value))


def publication(version, revision, assets, images):
    return {"format": FORMAT, "repository": REPOSITORY, "tag": "v" + version, "revision": revision,
            "assets": assets, "images": images}


def prepare(dist, version, revision):
    operation = release_inputs(dist, version, revision)
    files = operation["sha256"]
    assets = {name: digest for name, digest in files.items() if not name.startswith("image-")}
    sums = "".join(f"{digest}  {name}\n" for name, digest in assets.items())
    assets["SHA256SUMS"] = sha(sums.encode("ascii"))
    images = {}
    for arch in ARCHES:
        name = f"image-{arch}.tar.gz"
        images[arch] = saved_config(dist / name, files[name], version, revision, arch)
    return operation, publication(version, revision, assets, images)


def github_state(fetch, version):
    """List by release ID, independently resolve the Git tag and capture a stable set of asset IDs."""
    def api(path):
        return decode(fetch(GITHUB + path, MAX_JSON, accept="application/vnd.github+json"))

    def identifier(value):
        check(type(value) is int and value > 0, "invalid GitHub ID")
        return value

    tag = f"v{version}"
    revision = api(f"/commits/refs/tags/{tag}")["sha"]
    check(re.fullmatch("[0-9a-f]{40}", revision), "invalid tag target")
    release = api(f"/releases/tags/{tag}")
    check(release["tag_name"] == tag and release["draft"] is False and release["prerelease"] is False,
          "expected a published stable release")
    release_id = identifier(release["id"])
    items = api(f"/releases/{release_id}/assets?per_page=100")
    check(isinstance(items, list) and len(items) <= 20, "unexpected asset count")
    assets = {}
    for item in items:
        name = item["name"]
        check(re.fullmatch("[A-Za-z0-9._-]{1,180}", name) and name not in assets, "invalid or repeated asset")
        check(item["state"] == "uploaded" and type(item["size"]) is int and 0 < item["size"] <= MAX_ASSET,
              "asset not ready or too large")
        assets[name] = {"id": identifier(item["id"]), "size": item["size"]}
    check(len({v["id"] for v in assets.values()}) == len(assets), "duplicate asset ID")
    return {"revision": revision, "release_id": release_id, "assets": assets}


def read_github(fetch, version):
    start = github_state(fetch, version)
    assets = {}
    for name, meta in start["assets"].items():
        data = fetch(f"{GITHUB}/releases/assets/{meta['id']}", meta["size"])
        check(len(data) == meta["size"], "incomplete asset download")
        assets[name] = sha(data)
    check(github_state(fetch, version) == start, "GitHub release changed during observation")
    return assets, start


READ_ERRORS = (KeyError, ValueError, TypeError, IndexError, AttributeError, OSError, EOFError,
               tarfile.TarError, zlib.error, RecursionError, OverflowError, http.client.HTTPException)


def failure(stage, error):
    # Never copy arbitrary exceptions, tokens, signed redirect URLs or response bodies.
    issue = {"stage": stage, "kind": type(error).__name__}
    if isinstance(error, InvalidEvidence):
        issue["reason"] = str(error)
    if isinstance(error, urllib.error.HTTPError):
        issue["http_status"] = error.code
    return issue


def observe(version, fetch=get):
    """Read both destinations even if publication stopped between them."""
    measured, sources, failures = {}, {}, []
    try:
        measured["assets"], sources["github"] = read_github(fetch, version)
        measured["revision"] = sources["github"]["revision"]
    except READ_ERRORS as error:
        failures.append(failure("github", error))
    tag_reads = {}
    try:
        measured["images"], sources["registry"] = read_images(fetch, version, tag_reads)
    except READ_ERRORS as error:
        if tag_reads:
            sources["unverified_registry_tags"] = tag_reads
        failures.append(failure("registry", error))
    if failures:
        return measured, sources, failures
    return publication(version, **measured), sources, []


def compare(expected, observed):
    """Produce machine-readable findings, even for removed and unexpected public assets."""
    differences = []
    for field in ("format", "repository", "tag", "revision"):
        if field in observed and expected[field] != observed[field]:
            differences.append({"field": field, "expected": expected[field], "observed": observed[field]})
    for field in ("assets", "images"):
        if field not in observed:
            continue
        a, b = expected[field], observed[field]
        for name in sorted(a.keys() | b.keys()):
            if a.get(name) != b.get(name):
                differences.append({"field": field + "/" + name, "expected": a.get(name), "observed": b.get(name)})
    return differences


def timestamp():
    return datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")


def run(args, fetch=get):
    folder = args.out
    folder.mkdir(mode=0o700)
    report = {"format": "akashi/release-shadow/v1", "version": args.version,
              "started": timestamp(), "authorization": "not_evaluated", "sha256": {}}

    def retain(name, data):
        write(folder, name, data)
        report["sha256"][name] = sha(encode(data))

    def finish(status, code):
        report.update(status=status, finished=timestamp())
        write(folder, "report.json", report)
        print(f"Publication comparison: {status}. Authorization was not evaluated.")
        for name in ("operation.json", "expected.json", "observed.json"):
            if name in report["sha256"]:
                print(f"- {name} SHA-256 `{report['sha256'][name]}`")
        for problem in report.get("failures", []):
            detail = problem.get("reason") or problem.get("http_status") or problem["kind"]
            print(f"- {problem['stage']}: {detail}")
        for difference in report.get("differences", []):
            print(f"- Difference in {difference['field']}")
        return code

    if args.command != "observe":
        try:
            operation, expected = prepare(args.dist, args.version, args.revision)
            retain("operation.json", operation)
            retain("expected.json", expected)
            if args.operation_sha256:
                check(report["sha256"]["operation.json"] == args.operation_sha256, "operation pin mismatch")
                report["operation_pin_matches"] = True
        except READ_ERRORS as error:
            report["failures"] = [failure("candidate", error)]
            return finish("invalid_candidate", 2)
        if args.command == "plan":
            return finish("prepared", 0)

    measured, sources, failures = observe(args.version, fetch)
    retain("sources.json", sources)
    if failures:
        report["failures"] = failures
        if measured:
            retain("partial.json", measured)
    else:
        retain("observed.json", measured)
    if args.command == "audit":
        report["differences"] = compare(expected, measured)
        if report["differences"] or any(f["kind"] == Inconsistent.__name__ for f in failures):
            return finish("mismatch", 1)
    if failures:
        return finish("unavailable", 2)
    if args.command == "observe" and args.expected_sha256:
        observed = report["sha256"]["observed.json"]
        report["expected_sha256"] = args.expected_sha256
        if observed != args.expected_sha256:
            report["differences"] = [{"field": "publication", "expected": args.expected_sha256, "observed": observed}]
            return finish("mismatch", 1)
        return finish("matched", 0)
    return finish("matched" if args.command == "audit" else "observed", 0)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for name, help_text in (("plan", "freeze candidate and expected publication offline"),
                            ("observe", "read public assets and registry without candidate inputs"),
                            ("audit", "compare a candidate with a fresh public observation")):
        sub = commands.add_parser(name, help=help_text)
        if name != "observe":
            sub.add_argument("dist", type=Path)
        sub.add_argument("version", help="stable version, without v")
        if name != "observe":
            sub.add_argument("revision", help="full commit SHA")
            sub.add_argument("--operation-sha256", help="independently retained operation digest")
        else:
            sub.add_argument("--expected-sha256", help="compare with a previously pinned publication digest")
        sub.add_argument("--out", type=Path, required=True, help="new evidence directory")
    args = parser.parse_args(argv)
    if not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", args.version):
        parser.error("expected a stable version")
    pin = args.expected_sha256 if args.command == "observe" else args.operation_sha256
    if pin is not None and not re.fullmatch("[0-9a-f]{64}", pin):
        parser.error("expected a lowercase SHA-256 digest")
    try:
        return run(args)
    except OSError:
        parser.exit(2, "Cannot create new release evidence. Check the output path.\n")


if __name__ == "__main__":
    sys.exit(main())
