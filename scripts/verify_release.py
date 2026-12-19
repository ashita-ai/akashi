"""Check the exact release inventory before loading images or contacting a registry."""

import argparse
import hashlib
import json
import re
import tarfile
from pathlib import Path

ARCHES = ("amd64", "arm64")


def check(condition, message):
    if not condition:
        raise ValueError(message)


def checksum(path):
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_manifest(directory, part, expected):
    # sha256sum -c only checks listed files. Compare the whole inventory before
    # reading any path, including when a name is repeated with a ./ prefix.
    manifest = directory / f"checksums-{part}.txt"
    found = {}
    for line in manifest.read_text(encoding="ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  (?:\./)?([a-z0-9.-]+)", line)
        check(match, f"malformed checksum in {manifest.name}")
        digest, name = match.groups()
        check(name not in found, f"duplicate checksum for {name}")
        found[name] = digest
    different = sorted(found.keys() ^ expected.keys())
    check(not different, f"wrong inventory in {manifest.name}: {different}")
    for name in expected:
        path = directory / name
        check(path.stat().st_size and checksum(path) == found[name], f"checksum failure for {name}")
    return found


def verify_chart(path, version):
    # Helm emits these three top-level scalars unquoted for our version format.
    with tarfile.open(path, "r:gz") as archive:
        names = archive.getnames()
        for member in ("akashi/Chart.yaml", "akashi/values.yaml", "akashi/templates/deployment.yaml"):
            check(names.count(member) == 1, f"missing or duplicate {member} in {path.name}")
            info = archive.getmember(member)
            check(info.isfile() and info.size, f"empty or invalid {member} in {path.name}")
        chart = archive.extractfile("akashi/Chart.yaml").read().decode()
        for key, expected in (("name", "akashi"), ("version", version), ("appVersion", version)):
            values = re.findall(rf"^{key}: (.*)$", chart, re.MULTILINE)
            check(values == [expected], f"wrong chart {key} in {path.name}")


def verify_binary(path, binary, version, revision, system, arch):
    with tarfile.open(path, "r:gz") as archive:
        members = archive.getmembers()
        expected_names = sorted([binary, "LICENSE", "BUILDINFO"])
        check(sorted(m.name for m in members) == expected_names, f"wrong contents in {path.name}")
        check(all(m.isfile() and m.size for m in members), f"empty or non-file member in {path.name}")
        check(archive.getmember(binary).mode & 0o111, f"missing executable bit in {path.name}")
        info = archive.extractfile("BUILDINFO").read().decode()
        expected = f"version={version}\nrevision={revision}\nos={system}\narch={arch}\n"
        check(info == expected, f"wrong build metadata in {path.name}")


def verify(directory, version, revision, part, images, *, include_saved_images=False):
    check(re.fullmatch(r"\d+\.\d+\.\d+(?:-ci-[0-9a-f]{12})?", version), "invalid version")
    check(re.fullmatch(r"[0-9a-f]{40}", revision), "invalid revision")
    parts = [part] if part else ["chart", *ARCHES]
    verified = {}
    allowed = set()
    for current in parts:
        if current == "chart":
            files = {f"akashi-{version}.tgz": None}
        else:
            files = {
                f"{binary}-{version}-{system}-{current}.tar.gz": (binary, system)
                for system in ("linux", "darwin")
                for binary in ("akashi", "akashi-local")
            }
            if images:
                files[f"image-{current}.tar.gz"] = None
        manifest = f"checksums-{current}.txt"
        for name in [manifest, *files]:
            allowed.add(name)
            path = directory / name
            check(path.is_file() and not path.is_symlink(), f"missing or unsafe file: {name}")
        digests = verify_manifest(directory, current, files)
        for name, target in files.items():
            if current == "chart":
                verify_chart(directory / name, version)
            elif target:
                binary, system = target
                verify_binary(directory / name, binary, version, revision, system, current)
            elif not include_saved_images:
                continue  # Saved image archives stay out of the public manifest.
            verified[name] = digests[name]
    if not part:
        allowed.add("SHA256SUMS")  # Local retries may have already produced this output.
    extras = sorted(path.name for path in directory.iterdir() if path.name not in allowed)
    check(not extras, f"unexpected release files: {extras}")
    return verified


def release_inputs(directory, version, revision):
    """Verified inputs, retaining publication order for SHA256SUMS."""
    component = r"(?:0|[1-9][0-9]*)"
    check(re.fullmatch(rf"{component}\.{component}\.{component}", version), "need a stable release version")
    files = verify(directory, version, revision, None, True, include_saved_images=True)
    operation = {
        "format": "akashi/release/v1",
        "repository": "ashita-ai/akashi",
        "tag": f"v{version}",
        "revision": revision,
        "registry_tags": [f"ghcr.io/ashita-ai/akashi:{version}{suffix}" for suffix in ("", "-amd64", "-arm64")],
        "sha256": files,
    }
    return operation


def release_operation(directory, version, revision):
    """Exact bytes for an approval of this repository's complete release input."""
    operation = release_inputs(directory, version, revision)
    return json.dumps(operation, sort_keys=True, separators=(",", ":"))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("version")
    parser.add_argument("revision")
    parser.add_argument("--part", choices=["chart", *ARCHES])
    parser.add_argument("--images", action="store_true", help="require both saved images on release runs")
    parser.add_argument("--receipt-operation", action="store_true",
                        help="emit a complete stable release operation as JSON, requiring both saved images")
    args = parser.parse_args()
    try:
        if args.receipt_operation:
            check(not args.part, "cannot approve a partial release")
            print(release_operation(args.directory, args.version, args.revision))
            return
        public = verify(args.directory, args.version, args.revision, args.part, args.images)
    except (ValueError, OSError, KeyError, EOFError, tarfile.TarError) as exc:
        parser.exit(1, f"Release verification failed: {exc}\n")
    for name, digest in public.items():
        print(f"{digest}  {name}")


if __name__ == "__main__":
    main()
