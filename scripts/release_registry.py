"""Read a saved Akashi image or verify the image behind each registry tag."""

import gzip
import hashlib
import http.client
import io
import json
import re
import tarfile

from verify_release import ARCHES

REPOSITORY = "ashita-ai/akashi"
REGISTRY = f"https://ghcr.io/v2/{REPOSITORY}"
MAX_JSON = 2 << 20
MAX_LAYER = 128 << 20
INDEX = ("application/vnd.oci.image.index.v1+json",
         "application/vnd.docker.distribution.manifest.list.v2+json")
MANIFEST = ("application/vnd.oci.image.manifest.v1+json",
            "application/vnd.docker.distribution.manifest.v2+json")
CONFIG = ("application/vnd.oci.image.config.v1+json", "application/vnd.docker.container.image.v1+json")
GZIP = ("application/vnd.oci.image.layer.v1.tar+gzip", "application/vnd.docker.image.rootfs.diff.tar.gzip")
RAW = "application/vnd.oci.image.layer.v1.tar"


class InvalidEvidence(ValueError):
    """Only fixed diagnostic strings are safe to publish."""


class Inconsistent(InvalidEvidence):
    """Published contents contradict their descriptors or platform labels."""


def check(condition, reason, error=InvalidEvidence):
    if not condition:
        raise error(reason)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def digest(data):
    return "sha256:" + sha(data)


def decode(data):
    def unique(pairs):
        obj = dict(pairs)
        check(len(obj) == len(pairs), "duplicate JSON field")
        return obj

    check(len(data) <= MAX_JSON, "oversized metadata")
    def invalid_number(_):
        raise InvalidEvidence("invalid JSON number")

    return json.loads(data.decode("utf-8"), object_pairs_hook=unique, parse_constant=invalid_number)


def layer_id(data, compressed):
    if not compressed:
        return digest(data)
    # Registry layer digests can change on recompression. The config pins
    # the ordered hashes of the *uncompressed* layers.
    result = hashlib.sha256()
    total = 0
    with gzip.GzipFile(fileobj=io.BytesIO(data)) as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            total += len(chunk)
            check(total <= MAX_LAYER, "oversized expanded layer")
            result.update(chunk)
    return "sha256:" + result.hexdigest()


def verify_config(raw, arch, layers):
    config = decode(raw)
    check(config["os"] == "linux" and config["architecture"] == arch, "wrong image platform", Inconsistent)
    check(config["rootfs"]["type"] == "layers" and config["rootfs"]["diff_ids"] == layers,
          "image layers differ from config", Inconsistent)
    return config


def saved_config(path, expected_hash, version, revision, arch):
    """Bind the configuration to the *same bytes* as the release operation."""
    with path.open("rb") as source:
        raw = source.read(MAX_LAYER + 1)
    check(len(raw) <= MAX_LAYER and sha(raw) == expected_hash, "changed or oversized saved image")
    with gzip.GzipFile(fileobj=io.BytesIO(raw)) as stream:
        expanded = stream.read(2 * MAX_LAYER + 1)
    check(len(expanded) <= 2 * MAX_LAYER, "oversized saved image contents")
    with tarfile.open(fileobj=io.BytesIO(expanded), mode="r:") as archive:
        members = {}
        for item in archive:
            check(len(members) < 1024, "too many image archive members")
            check(item.name not in members, "duplicate image archive member")
            members[item.name] = item

        def read(name, limit=MAX_JSON):
            item = members[name]
            check(item.isfile() and 0 < item.size <= limit, "invalid image member")
            return archive.extractfile(item).read()

        images = decode(read("manifest.json"))
        check(isinstance(images, list) and len(images) == 1, "need one image per archive")
        image = images[0]
        check(image["RepoTags"] == [f"akashi-release:{version}-{arch}"], "wrong saved image tag")
        check(isinstance(image["Layers"], list) and 0 < len(image["Layers"]) <= 64, "invalid layer count")
        layers = []
        for name in image["Layers"]:
            data = read(name, MAX_LAYER)
            layers.append(layer_id(data, data.startswith(b"\x1f\x8b")))
        config = read(image["Config"])
        labels = verify_config(config, arch, layers)["config"]["Labels"]
        check(labels["org.opencontainers.image.revision"] == revision
              and labels["org.opencontainers.image.version"] == version, "wrong saved image labels")
        # A modern Docker save can carry both a legacy manifest and an
        # OCI image layout. Never predict different identities for the two.
        if "index.json" in members:
            index = decode(read("index.json"))
            check(index["schemaVersion"] == 2 and len(index["manifests"]) == 1, "ambiguous saved index")
            child = index["manifests"][0]
            body = read(blob_name(child))
            verify_descriptor(child, body)
            manifest = platform_manifest(child, body)
            check(blob_name(manifest["config"]) == image["Config"]
                  and [blob_name(d) for d in manifest["layers"]] == image["Layers"],
                  "saved image manifests disagree")
            verify_descriptor(manifest["config"], config)
            for desc in manifest["layers"]:
                verify_descriptor(desc, read(blob_name(desc), MAX_LAYER))
        return digest(config)


def blob_name(desc):
    key = desc["digest"]
    check(re.fullmatch("sha256:[0-9a-f]{64}", key), "invalid blob digest")
    return "blobs/sha256/" + key[7:]


def verify_descriptor(descriptor, data):
    check(type(descriptor["size"]) is int and len(data) == descriptor["size"]
          and digest(data) == descriptor["digest"], "descriptor size or digest mismatch", Inconsistent)


def platform_manifest(child, raw):
    body = decode(raw)
    check(body["schemaVersion"] == 2 and body["mediaType"] in MANIFEST
          and body["mediaType"] == child["mediaType"], "wrong platform manifest type")
    check(body["config"]["mediaType"] in CONFIG, "wrong config media type")
    check(isinstance(body["layers"], list) and 0 < len(body["layers"]) <= 64, "invalid layer count")
    return body


def read_images(get, version, tag_reads):
    """Fetch the index, both platform tags and their blobs. Never load or run them."""
    auth = get(f"https://ghcr.io/token?service=ghcr.io&scope=repository:{REPOSITORY}:pull", MAX_JSON)
    token = decode(auth)["token"]
    check(isinstance(token, str) and re.fullmatch(r"[A-Za-z0-9._~+/=-]+", token), "invalid registry token")

    def manifest(tag):
        return get(f"{REGISTRY}/manifests/{tag}", MAX_JSON, token=token, accept=", ".join(INDEX + MANIFEST))

    def blob(desc, limit):
        key = desc["digest"]
        check(re.fullmatch("sha256:[0-9a-f]{64}", key), "invalid blob digest")
        check(type(desc["size"]) is int and 0 < desc["size"] <= limit, "invalid blob size")
        check(not desc.get("urls") and "data" not in desc, "external or inline blob")
        data = get(f"{REGISTRY}/blobs/{key}", desc["size"], token=token)
        verify_descriptor(desc, data)
        return data

    # The publisher pushes two architecture tags before writing the index.
    # Preserve the readable tag digests even if another push never happened.
    initial = {}
    failure = None
    for tag in [version, *(f"{version}-{arch}" for arch in ARCHES)]:
        try:
            initial[tag] = manifest(tag)
            tag_reads[tag] = digest(initial[tag])
        except (OSError, ValueError, http.client.HTTPException) as error:
            tag_reads[tag] = None
            failure = failure or error
    if failure:
        raise failure

    index_raw = initial[version]
    check(manifest(digest(index_raw)) == index_raw, "index unavailable by digest", Inconsistent)
    index = decode(index_raw)
    check(index["schemaVersion"] == 2 and index["mediaType"] in INDEX, "expected multi-platform index")
    children = index["manifests"]
    check(isinstance(children, list) and len(children) == len(ARCHES), "unexpected platform count", Inconsistent)
    configs, manifests, layer_digests = {}, {}, {}
    for child in children:
        target = child["platform"]
        arch = target["architecture"]
        check(target["os"] == "linux" and arch in ARCHES and arch not in configs,
              "wrong or duplicate platform", Inconsistent)
        check(target.get("variant", "") in (("", "v8") if arch == "arm64" else ("",)),
              "unexpected CPU variant", Inconsistent)
        raw = initial[f"{version}-{arch}"]
        check(not child.get("urls") and "data" not in child, "external or inline platform manifest")
        verify_descriptor(child, raw)
        check(manifest(digest(raw)) == raw, "platform unavailable by digest", Inconsistent)
        body = platform_manifest(child, raw)
        config = blob(body["config"], MAX_JSON)
        layers = []
        for desc in body["layers"]:
            media = desc["mediaType"]
            check(media in GZIP or media == RAW, "unsupported registry layer")
            layers.append(layer_id(blob(desc, MAX_LAYER), media in GZIP))
        verify_config(config, arch, layers)
        configs[arch] = digest(config)
        manifests[arch] = digest(raw)
        layer_digests[arch] = [d["digest"] for d in body["layers"]]
    for arch in ARCHES:
        check(digest(manifest(f"{version}-{arch}")) == manifests[arch], "platform tag changed during observation")
    check(manifest(version) == index_raw, "index changed during observation")
    return configs, {"index": digest(index_raw), "manifests": manifests, "layers": layer_digests}
