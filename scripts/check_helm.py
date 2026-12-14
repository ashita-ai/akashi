"""Lint, package and exercise the Akashi chart locally with synthetic credentials."""

import argparse
import subprocess
import tempfile
from pathlib import Path

import yaml

CHART = Path(__file__).resolve().parents[1] / "charts" / "akashi"
VERSION = "0.0.0-ci.1"
IMAGE = "ghcr.io/ashita-ai/akashi"
DIRECT = "postgres://user:pw@db.example.invalid:5432/test?sslmode=require"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def render(chart, values, *, release="smoke", tag=None, error=None):
    command = ["helm", "template", release, chart, "--kube-version", "1.31.0", "-f", "-"]
    if tag:
        command += ["--set-string", f"image.tag={tag}"]
    result = subprocess.run(command, input=yaml.safe_dump(values), capture_output=True, text=True)
    if error:
        check(result.returncode and error in result.stderr, f"expected '{error}', got {result.stderr}")
        return
    check(result.returncode == 0, result.stderr)
    resources = {}
    for item in yaml.safe_load_all(result.stdout):
        kind = item["kind"]
        name = item["metadata"]["name"]
        check((kind, name) not in resources, f"duplicate {kind}/{name}")
        resources[kind, name] = item
    return resources


def verify_services(resources, expected_count):
    pods = {name: obj["spec"]["template"] for (kind, name), obj in resources.items() if kind == "Deployment"}
    services = {name: obj["spec"] for (kind, name), obj in resources.items() if kind == "Service"}
    check(len(services) == expected_count and services.keys() == pods.keys(), "missing deployment or service")
    for name, spec in services.items():
        check(len(name) <= 63, f"service name too long: {name}")
        targets = [n for n, p in pods.items() if spec["selector"].items() <= p["metadata"]["labels"].items()]
        check(targets == [name], f"Service/{name} selects {targets}")
        container = pods[name]["spec"]["containers"][0]
        check(spec["ports"][0]["targetPort"] == container["ports"][0]["name"], f"wrong port on {name}")
        for env in container.get("env", []):
            if "valueFrom" in env:
                ref = env["valueFrom"]["secretKeyRef"]
                secret = resources["Secret", ref["name"]]["stringData"]
                check(secret.get(ref["key"]), f"missing or empty secret for {env['name']}")
    return pods


def test_pooled(chart, values, tag):
    release = "a" * 53
    name = release + "-akashi"
    resources = render(chart, values, release=release, tag=tag)
    pods = verify_services(resources, 3)
    api = pods[name]["spec"]
    server = api["containers"][0]
    check(server["image"] == f"{IMAGE}:{tag}", "image.tag override ignored")
    check(resources["Deployment", name]["metadata"]["labels"]["app.kubernetes.io/version"] == tag[:63].strip("_.-"),
          "version label does not match image")
    check(server["readinessProbe"]["httpGet"]["path"] == "/readyz", "missing readiness check")
    check(server["livenessProbe"]["httpGet"]["path"] == "/health", "missing liveness check")
    check(server["securityContext"]["readOnlyRootFilesystem"], "server root must remain read-only")
    check({"name": "wal", "emptyDir": {}} in api["volumes"], "no pod-local WAL")
    config = resources["ConfigMap", name]["data"]
    check({"name": "wal", "mountPath": config["AKASHI_WAL_DIR"]} in server["volumeMounts"], "missing WAL mount")
    check(config["OLLAMA_URL"] == f"http://{name[:56]}-ollama:11434", "wrong model service address")

    pool = release + "-pgbouncer"
    env = {e["name"]: e.get("value") for e in pods[pool]["spec"]["containers"][0]["env"]}
    check(env["POOL_MODE"] == "session", "embedded migrations need session locks")
    secret = resources["Secret", name]["stringData"]
    prefix = "postgres://user%40db:p%3A%2F%20%2B%3F%23%40%25@"
    check(secret["database-url"] == prefix + pool + ":5432/my%20db?sslmode=disable", "bad pooled credentials")
    check(secret["notify-url"] == prefix + "db.example.invalid:5432/my%20db?sslmode=require", "bad direct URL")
    rotated = {**values, "database": {**values["database"], "password": "rotated"}}
    updated = render(chart, rotated, release=release, tag=tag)
    for service in [name, pool]:
        before = pods[service]["metadata"]["annotations"]["checksum/secret"]
        after = updated["Deployment", service]["spec"]["template"]["metadata"]["annotations"]["checksum/secret"]
        check(before != after, f"password changes must roll {service}")


def test_direct(chart):
    values = {
        "database": {"url": DIRECT},
        "pgbouncer": {"enabled": False},
        "ollama": {"enabled": False},
        "embedding": {"provider": "noop"},
        "akashi": {"adminApiKey": "bootstrap", "jwtSecretName": "keys"},
        "wal": {"existingClaim": "akashi-wal"},
    }
    name = "smoke-akashi"
    resources = render(chart, values)
    api = verify_services(resources, 1)[name]["spec"]
    secret = resources["Secret", name]["stringData"]
    check(secret["database-url"] == secret["notify-url"] == DIRECT, "wrong direct URL fallback")
    for container in api["initContainers"] + api["containers"]:
        check(container["image"] == f"{IMAGE}:{VERSION}", "packaged appVersion ignored")
    volumes = {v["name"]: v for v in api["volumes"]}
    check(volumes["jwt-source"]["secret"]["secretName"] == "keys", "missing JWT Secret")
    check(volumes["jwt"]["emptyDir"]["medium"] == "Memory", "JWT keys must stay in memory")
    check(volumes["wal"]["persistentVolumeClaim"]["claimName"] == "akashi-wal", "wrong WAL claim")
    check(resources["Deployment", name]["spec"]["strategy"]["type"] == "Recreate", "unsafe PVC rollout")

    render(chart, {**values, "replicaCount": 2}, error="wal.existingClaim requires")
    values["autoscaling"] = {"enabled": True}
    render(chart, values, error="wal.existingClaim requires")
    del values["wal"]
    values["database"]["notifyUrl"] = DIRECT.replace("db.", "notify.")
    resources = render(chart, values)
    check(resources["Secret", name]["stringData"]["notify-url"] == values["database"]["notifyUrl"], "lost notifyUrl")
    hpa = resources["HorizontalPodAutoscaler", name]["spec"]
    check(hpa["metrics"][0]["containerResource"]["container"] == "akashi", "HPA counts dependencies")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image-tag", default="ci-abc123")
    args = parser.parse_args()
    values = {
        "akashi": {"adminApiKey": "bootstrap"},
        "database": {"host": "db.example.invalid", "user": "user@db", "password": "p:/ +?#@%", "name": "my db"},
    }
    with tempfile.TemporaryDirectory() as tmp:
        fixture = Path(tmp) / "values.yaml"
        fixture.write_text(yaml.safe_dump(values))
        subprocess.run(["helm", "lint", "--strict", CHART, "-f", fixture], check=True)
        subprocess.run(["helm", "package", CHART, "-d", tmp, "--version", VERSION, "--app-version", VERSION], check=True)
        chart = Path(tmp) / f"akashi-{VERSION}.tgz"
        test_pooled(chart, values, args.image_tag)
        test_direct(chart)
        render(chart, {}, error="database.")
    print(f"Helm checks passed for {IMAGE}:{args.image_tag} and packaged appVersion {VERSION}")


if __name__ == "__main__":
    main()
