"""Exercise a built Akashi image or akashi-local executable against isolated local data."""

import argparse
import asyncio
import contextlib
import http.client
import json
import os
import re
import secrets
import signal
import sqlite3
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

POSTGRES = "timescale/timescaledb:latest-pg18"
PORT = 18081  # Exercise AKASHI_PORT and the image's health check.
REPO = "https://example.invalid/smoke/release.git"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def check_conflict(conflict, ids, method):
    actual = {conflict["decision_a_id"], conflict["decision_b_id"]}
    check(len(actual) == 2 and set(ids) == actual, "conflict does not link both traced decisions")
    check(conflict["status"] == "open" and conflict["scoring_method"] == method, "wrong conflict verdict")


@contextlib.asynccontextmanager
async def local_server(binary, home, *, private=False):
    """Run one isolated stdio session. Keep private replies out of logs."""
    env = {"HOME": home, "AKASHI_DB_PATH": str(Path(home) / "local.db"), "PATH": os.defpath}
    process = await asyncio.create_subprocess_exec(
        binary,
        cwd=home,
        stderr=asyncio.subprocess.DEVNULL if private else None,
        env=env,
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        limit=1024 * 1024,  # tools/list can exceed asyncio's 64 KiB default line limit.
    )

    def send(message):
        process.stdin.write(json.dumps({"jsonrpc": "2.0", **message}).encode() + b"\n")

    async def rpc(i, method, params):
        send({"id": i, "method": method, "params": params})
        while True:
            line = await process.stdout.readline()
            check(line, f"akashi-local closed stdout during {method}")
            reply = json.loads(line)
            check(reply.get("jsonrpc") == "2.0", "invalid MCP protocol response")
            if reply.get("method") == "roots/list":
                send({"id": reply["id"], "result": {"roots": []}})
                continue
            if "id" not in reply and "method" in reply:
                continue  # Server notification.
            if reply.get("id") != i or "result" not in reply:
                detail = "" if private else f": {reply}"
                raise RuntimeError(f"unexpected {method} response{detail}")
            return reply["result"]

    async def tool(i, name, **args):
        result = await rpc(i, "tools/call", {"name": name, "arguments": args})
        check(not result.get("isError"), f"{name} failed" if private else f"{name} failed: {result}")
        return json.loads(result["content"][0]["text"])

    try:
        hello = await rpc(
            1,
            "initialize",
            {
                "protocolVersion": "2025-06-18",
                "clientInfo": {"name": "check-replay" if private else "release-smoke", "version": "1"},
                "capabilities": {},
            },
        )
        send({"method": "notifications/initialized"})
        yield hello, rpc, tool
    finally:
        process.stdin.close()
        try:
            await asyncio.wait_for(process.wait(), timeout=10)
        finally:
            if process.returncode is None:
                process.kill()
                await process.wait()
        check(process.returncode == 0, f"akashi-local exited with {process.returncode}")


async def lite_session(binary, home, version, *, traces=(), previous=None):
    async with local_server(binary, home) as (hello, rpc, tool):
        info = hello["serverInfo"]
        check(info["name"] == "akashi" and info["version"] == version, f"wrong akashi-local build: {info}")
        names = {t["name"] for t in (await rpc(2, "tools/list", {}))["tools"]}
        check({"akashi_check", "akashi_trace", "akashi_conflicts", "akashi_resolve"} <= names, "missing MCP tools")

        # The conflict visible at trace time must survive a restart.
        if previous is not None:
            method, ids, note = previous
            groups = await tool(3, "akashi_conflicts", status="open", format="full", project="*")
            check(groups["total"] == 1, f"expected one {method} group after restart")
            group = groups["conflicts"][0]
            check(group["open_count"] == 1, "expected one open conflict in akashi-local")
            conflict = group["representative"]
            check_conflict(conflict, ids, method)
            if method == "binding_v1":
                for value in ("redis", "memcached"):
                    check(value in conflict["explanation"], "missing binding evidence")
            receipt = await tool(
                4,
                "akashi_resolve",
                conflict_id=conflict["id"],
                status="resolved",
                winning_decision_id=ids[0],
                resolution_note=note,
            )
            check(receipt["new_status"] == "resolved", "akashi-local failed to resolve the conflict")
            remaining = await tool(5, "akashi_conflicts", status="open", project="*")
            check(remaining["total"] == 0, "resolved conflict still open in akashi-local")

            handoff = await tool(6, "akashi_check", project="release", query="unrelatedquasar", resume=True)
            check(not handoff["has_precedent"] and "precedent_ref_hint" not in handoff, "history promoted to precedent")
            recent = {row["id"] for row in handoff["recent_activity"]}
            check(set(ids) <= recent, "resume lost project history after restart")

        written = []
        for i, item in enumerate(traces, start=7):
            trace = await tool(i, "akashi_trace", confidence=0.95, repo_url=REPO, **item)
            written.append(str(uuid.UUID(trace["decision_id"])))
        return written


async def smoke_lite(binary, version):
    with tempfile.TemporaryDirectory(prefix="akashi-smoke-") as home:
        # Split the declarations across processes. Their unrelated text
        # and distinct types cannot independently trigger a text alert.
        tls = [
            dict(agent_id=f"smoke-{i}", decision_type="policy", outcome=f"{action} TLS for all workers.")
            for i, action in enumerate(("Enable", "Disable"))
        ]
        first = dict(
            agent_id="smoke-cache",
            decision_type="architecture",
            outcome="Reuse the existing cluster.",
            bindings=json.dumps([{"parameter": "imageCache.backend", "value": "redis"}]),
        )
        second = dict(
            agent_id="smoke-ops",
            decision_type="deployment",
            outcome="Connect to the managed endpoint.",
            bindings=json.dumps([{"parameter": "image_cache_backend", "value": "memcached"}]),
        )
        args = (binary, home, version)
        a, b, original = await lite_session(*args, traces=[*tls, first])
        (other,) = await lite_session(
            *args, previous=("text_claims", [a, b], "Keep worker TLS enabled."), traces=[second]
        )
        await lite_session(*args, previous=("binding_v1", [original, other], "Keep the current cache."))
        # A reviewer choosing a rule and agents citing it are both history.
        # Neither observation establishes whether the rule worked.
        async with local_server(binary, home) as (_, _, tool):
            for i in range(3):
                await tool(2+i, "akashi_trace", decision_type="implementation", confidence=0.8,
                           repo_url=REPO, outcome=f"Configure worker {i} for transport.", precedent_ref=a)
        with contextlib.closing(sqlite3.connect(Path(home) / "local.db")) as db:
            check(db.execute("SELECT count(*) FROM decisions WHERE precedent_ref=?", (a,)).fetchone()[0] == 3,
                  "lost citations")
            check(db.execute("SELECT count(*) FROM decision_assessments").fetchone()[0] == 0,
                  "citations or conflict resolution generated outcome assessments")


def docker(*args, env=None, timeout=45):
    result = subprocess.run(
        ["docker", *args],
        check=False,
        env={**os.environ, **(env or {})},
        capture_output=True,
        text=True,
        timeout=timeout,
    )
    check(result.returncode == 0, f"docker {args[0]} failed: {result.stderr.strip()}")
    if args[0] == 'logs':
        return (result.stdout + result.stderr).strip()
    return result.stdout.strip()


def wait_for(description, probe, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = probe()
        if value:
            return value
        time.sleep(0.5)
    raise RuntimeError(f"timed out waiting for {description}")


def smoke_http(port, version, key, frontend):
    token = None

    def request(path, payload=None, expected=200, method=None):
        headers = {"Authorization": f"Bearer {token}"} if token else {}
        body = None
        if payload is not None:
            headers["Content-Type"] = "application/json"
            body = json.dumps(payload)
        with contextlib.closing(http.client.HTTPConnection("127.0.0.1", port, timeout=5)) as client:
            client.request(method or ("POST" if body else "GET"), path, body, headers)
            resp = client.getresponse()
            check(resp.status == expected, f"{path} returned HTTP {resp.status}, expected {expected}")
            return resp.headers, resp.read()

    def api(*args, **kwargs):
        headers, raw = request(*args, **kwargs)
        check(headers.get_content_type() == "application/json", f"expected JSON at {args[0]}")
        return json.loads(raw)["data"]

    ready = api("/readyz")
    check(ready["status"] == "ready" and ready["checks"]["postgres"] == "connected", "not ready")
    health = api("/health")
    check(health["status"] == "healthy" and health["postgres"] == "connected", "unhealthy server")
    check(health["version"] == version, f"expected {version}, found {health['version']}")

    headers, index = request("/")
    check(headers.get_content_type() == "text/html" and b'id="root"' in index, "missing dashboard")
    check(request("/conflicts")[1] == index, "SPA deep link failed")
    assets = re.findall(r'(?:src|href)="(/assets/[^"]+\.(?:js|css))"', index.decode())
    check({"js", "css"} <= {path.rsplit(".", 1)[-1] for path in assets}, "dashboard assets missing")
    for path in assets:
        headers, asset = request(path)
        types = ("text/css",) if path.endswith(".css") else ("text/javascript", "application/javascript")
        check(asset and headers.get_content_type() in types, f"invalid embedded asset {path}")
        check("immutable" in headers.get("Cache-Control", ""), f"missing immutable cache policy for {path}")

    if frontend:
        check(index == (frontend / "index.html").read_bytes(), "wrong frontend build")
        for file in (frontend / "assets").rglob("*"):
            if file.is_file():
                path = "/" + file.relative_to(frontend).as_posix()
                check(request(path)[1] == file.read_bytes(), f"frontend mismatch at {path}")

    request("/v1/agents", expected=401)
    token = api("/auth/token", {"agent_id": "admin", "api_key": key})["token"]
    agents = api("/v1/agents")
    check(any(a["agent_id"] == "admin" for a in agents), "admin missing after authenticated login")
    ids = []
    for value in ("30", "60"):
        trace = api(
            "/v1/trace",
            {
                "agent_id": f"smoke-{value}",
                "context": {"repo_url": REPO},
                "decision": {
                    "decision_type": "policy",
                    "confidence": 0.95,
                    "outcome": f"Keep access logs for {value} days.",
                    "bindings": [{"parameter": "access_log_retention_days", "value": value}],
                },
            },
            expected=201,
        )
        ids.append(str(uuid.UUID(trace["decision_id"])))
    conflicts = wait_for("binding conflict", lambda: api("/v1/conflicts?status=open"), timeout=15)
    check(len(conflicts) == 1, "expected exactly one open conflict")
    check_conflict(conflicts[0], ids, "binding_v1")
    resolved = api(
        f"/v1/conflicts/{conflicts[0]['id']}",
        {"status": "resolved", "winning_decision_id": ids[0], "resolution_note": "Retain logs for 30 days."},
        method="PATCH",
    )
    check(
        resolved["status"] == "resolved" and resolved["winning_decision_id"] == ids[0],
        "server failed to record the chosen decision",
    )


def smoke_image(image, version, dist):
    with contextlib.ExitStack() as cleanup:
        name = f"akashi-smoke-{uuid.uuid4().hex}"
        network = docker("network", "create", "--internal", name)
        cleanup.callback(docker, "network", "rm", network)
        # Docker cannot publish a port on an internal-only network. Attach
        # only the app to a second private bridge, with loopback publishing.
        frontend = docker("network", "create", name + "-web")
        cleanup.callback(docker, "network", "rm", frontend)

        def start(ref, env, *options):
            # Capture IDs before starting. Remove only these containers and
            # their anonymous volumes, even on partial startup or failed checks.
            variables = [arg for name in env for arg in ("--env", name)]
            cid = docker("create", "--network", network, *variables, *options, ref, env=env, timeout=240)
            cleanup.callback(docker, "rm", "-fv", cid)
            docker("start", cid)
            return cid

        def healthy(cid):
            state = json.loads(docker("inspect", "--format", "{{json .State}}", cid))
            check(state["Running"], f"container {cid[:12]} exited with {state['ExitCode']}")
            return state["Health"]["Status"] == "healthy"

        password, key = secrets.token_hex(16), secrets.token_hex(32)
        postgres = start(
            POSTGRES,
            {"POSTGRES_USER": "akashi", "POSTGRES_DB": "akashi", "POSTGRES_PASSWORD": password},
            "--network-alias",
            "postgres",
            "--health-cmd",
            "pg_isready -h 127.0.0.1 -U akashi -d akashi",
            "--health-interval",
            "2s",
        )
        wait_for("TimescaleDB", lambda: healthy(postgres))
        dsn = f"postgres://akashi:{password}@postgres:5432/akashi?sslmode=disable"
        server = start(
            image,
            {
                "DATABASE_URL": dsn,
                "NOTIFY_URL": dsn,
                "AKASHI_ADMIN_API_KEY": key,
                "AKASHI_EMBEDDING_PROVIDER": "noop",
                "AKASHI_PORT": str(PORT),
            },
            "--pull=never",
            "--network",
            frontend,
            "--publish",
            f"127.0.0.1::{PORT}",
            "--health-interval",
            "2s",
        )
        try:
            wait_for("image health check", lambda: healthy(server), timeout=90)
            migrations = docker(
                "exec",
                postgres,
                "psql",
                "-U",
                "akashi",
                "-d",
                "akashi",
                "-Atc",
                "SELECT version FROM schema_migrations ORDER BY version",
            )
            expected = sorted(
                p.name for p in (Path(__file__).resolve().parents[1] / "migrations").glob("*.sql")
            )
            check(
                expected and sorted(migrations.splitlines()) == expected,
                "embedded migrations differ from checkout",
            )
            port = docker("port", server, f"{PORT}/tcp")
            check(port.startswith("127.0.0.1:"), f"expected loopback port, got {port}")
            smoke_http(int(port.split(":")[1]), version, key, dist)
            docker("stop", "--time", "30", server)
            check(docker("inspect", "--format", "{{.State.ExitCode}}", server) == "0", "unclean shutdown")
        except Exception:
            logs = docker("logs", "--tail", "25", server)
            print(logs.replace(key, "***").replace(password, "***"))
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--image", help="locally built Akashi image")
    mode.add_argument("--lite", type=Path, metavar="PATH", help="built akashi-local executable")
    parser.add_argument("--version", required=True, help="exact main.version injected during the build")
    parser.add_argument("--frontend", type=Path, help="compare the dashboard to this built UI")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    if args.image:
        smoke_image(args.image, args.version, args.frontend)
    else:
        asyncio.run(asyncio.wait_for(smoke_lite(args.lite.resolve(), args.version), timeout=45))
    print(f"{'Akashi image' if args.image else 'akashi-local'} {args.version} smoke test passed")


if __name__ == "__main__":
    main()
