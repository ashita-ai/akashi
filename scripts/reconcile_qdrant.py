#!/usr/bin/env python3
"""Compare current PostgreSQL decisions with Qdrant without reading vectors.

Usage: python3 scripts/reconcile_qdrant.py [--repair] [--org-id <uuid>]
Requires DATABASE_URL and QDRANT_URL. Optional QDRANT_COLLECTION and QDRANT_API_KEY.
"""

from __future__ import annotations

import argparse
import http.client
import json
import os
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from typing import NamedTuple
from uuid import UUID


class ReconciliationError(RuntimeError):
    """Only fixed diagnostics are safe to print. Never include response bodies."""


class Point(NamedTuple):
    project: str | None
    valid_from_unix: int | None


# Point ownership matters even when comparing the entire collection.
Key = tuple[str, str]  # (org_id, decision_id)


def qdrant_rest_base(raw_url: str) -> str:
    parsed = urllib.parse.urlsplit(raw_url)
    if (parsed.scheme not in {"http", "https"} or not parsed.hostname
            or parsed.username is not None or parsed.query or parsed.fragment):
        raise ReconciliationError("invalid QDRANT_URL")
    host = parsed.hostname
    if ":" in host:
        host = f"[{host}]"
    port = 6333 if parsed.port in (None, 6334) else parsed.port
    return f"{parsed.scheme}://{host}:{port}{parsed.path.rstrip('/')}"


def psql_environment(database_url: str) -> dict[str, str]:
    # libpq connection variables keep credentials out of the process listing.
    env = dict(os.environ)
    for key in ("DATABASE_URL", "QDRANT_API_KEY", "PGHOSTADDR", "PGSERVICE"):
        env.pop(key, None)
    env["PGCLIENTENCODING"] = "UTF8"
    env.setdefault("PGCONNECT_TIMEOUT", "10")
    url = urllib.parse.urlsplit(database_url)
    if not url.scheme and database_url.isidentifier():
        env["PGDATABASE"] = database_url
        return env
    if url.scheme not in {"postgres", "postgresql"} or url.fragment:
        raise ReconciliationError("expected a PostgreSQL DATABASE_URL")
    for key, val in (("PGHOST", url.hostname), ("PGUSER", url.username),
                     ("PGPASSWORD", url.password), ("PGDATABASE", url.path[1:])):
        if val is not None and val != "":
            env[key] = urllib.parse.unquote(val, errors="strict")
    if url.port is not None:
        env["PGPORT"] = str(url.port)
    options = {
        "host": "PGHOST", "port": "PGPORT", "user": "PGUSER", "password": "PGPASSWORD",
        "dbname": "PGDATABASE", "sslmode": "PGSSLMODE", "sslrootcert": "PGSSLROOTCERT",
        "sslcert": "PGSSLCERT", "sslkey": "PGSSLKEY", "channel_binding": "PGCHANNELBINDING",
        "connect_timeout": "PGCONNECT_TIMEOUT", "application_name": "PGAPPNAME",
        "target_session_attrs": "PGTARGETSESSIONATTRS", "options": "PGOPTIONS",
    }
    for name, val in urllib.parse.parse_qsl(url.query, keep_blank_values=True, strict_parsing=True):
        if name not in options:
            raise ReconciliationError("unsupported DATABASE_URL option")
        env[options[name]] = val
    return env


def run_psql(database_url: str, sql: str) -> str:
    try:
        result = subprocess.run(
            ["psql", "-X", "-w", "-qAt", "-v", "ON_ERROR_STOP=1"],
            env=psql_environment(database_url), input=sql, encoding="utf-8",
            capture_output=True, check=False, timeout=120,
        )
    except (OSError, ValueError, subprocess.TimeoutExpired):
        raise ReconciliationError("could not run psql, check DATABASE_URL and connectivity") from None
    if result.returncode != 0:
        raise ReconciliationError("PostgreSQL query failed, check connection and schema")
    return result.stdout.strip()


CURRENT = """d.valid_to IS NULL AND d.embedding IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM decision_erasures e
                    WHERE e.org_id = d.org_id AND e.decision_id = d.id)"""


def pg_current_decisions(database_url: str, org_id: str | None) -> dict[Key, Point]:
    scope = f" AND d.org_id = '{UUID(org_id)}'::uuid" if org_id else ""
    # JSON preserves project names containing newlines and delimiters. Go's
    # Time.Unix() floors to seconds, unlike PostgreSQL's rounding bigint cast.
    sql = f"""
SELECT json_build_array(d.org_id, d.id, NULLIF(d.project, ''),
                        floor(extract(epoch FROM d.valid_from))::bigint)
FROM decisions d WHERE {CURRENT}{scope};
"""
    expected = {}
    for line in run_psql(database_url, sql).split("\n"):
        if line:
            org, decision, project, valid_from = json.loads(line)
            key = (str(UUID(org)), str(UUID(decision)))
            if (org_id and org != org_id) or key in expected or type(valid_from) is not int:
                raise ReconciliationError("invalid PostgreSQL decision metadata")
            expected[key] = Point(project, valid_from)
    return expected


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None  # Never forward an API key to another address.


def qdrant_points(base_url: str, collection: str, api_key: str, org_id: str | None) -> dict[Key, Point]:
    headers = {"Content-Type": "application/json"}
    if api_key:
        headers["api-key"] = api_key
    url = f"{base_url}/collections/{urllib.parse.quote(collection, safe='')}/points/scroll"
    opener = urllib.request.build_opener(NoRedirect)
    body = {
        "limit": 1000,
        "with_payload": ["org_id", "project", "valid_from_unix"],
        "with_vector": False,
    }
    if org_id:
        body["filter"] = {"must": [{"key": "org_id", "match": {"value": org_id}}]}

    actual = {}
    seen_offsets = set()
    while True:
        req = urllib.request.Request(url, data=json.dumps(body).encode(), headers=headers, method="POST")
        try:
            with opener.open(req, timeout=20) as resp:
                if resp.status != 200:
                    raise ReconciliationError("unexpected Qdrant HTTP status")
                raw = resp.read(8 * 1024 * 1024 + 1)
                if len(raw) > 8 * 1024 * 1024:
                    raise ReconciliationError("oversized Qdrant scroll page")
                page = json.loads(raw)
        except urllib.error.HTTPError as exc:
            raise ReconciliationError(f"Qdrant scroll failed (HTTP {exc.code})") from None
        except (OSError, http.client.HTTPException):
            raise ReconciliationError("Qdrant scroll failed, check connectivity") from None

        # Fail closed. A partial or malformed page must never imply missing IDs.
        if not isinstance(page, dict) or page.get("status") != "ok":
            raise ReconciliationError("unsuccessful Qdrant scroll")
        result = page.get("result")
        if not isinstance(result, dict) or "next_page_offset" not in result or not isinstance(result.get("points"), list):
            raise ReconciliationError("incomplete Qdrant scroll page")
        if len(result["points"]) > body["limit"]:
            raise ReconciliationError("too many points in Qdrant scroll page")
        for item in result["points"]:
            if not isinstance(item, dict) or not isinstance(item.get("payload"), dict):
                raise ReconciliationError("missing Qdrant point metadata")
            payload = item["payload"]
            org = str(UUID(payload["org_id"]))
            key = (org, str(UUID(item["id"])))
            project, stamp = payload.get("project"), payload.get("valid_from_unix")
            if key in actual or (org_id and org != org_id):
                raise ReconciliationError("duplicate or out-of-scope Qdrant point")
            if project is not None and not isinstance(project, str):
                raise ReconciliationError("invalid Qdrant project")
            if stamp is not None and (type(stamp) not in (int, float) or not float(stamp).is_integer()):
                raise ReconciliationError("invalid Qdrant timestamp")
            actual[key] = Point(project, int(stamp) if stamp is not None else None)

        offset = result["next_page_offset"]
        if offset is None:
            return actual
        offset = str(UUID(offset))
        if not result["points"] or offset in seen_offsets:
            raise ReconciliationError("Qdrant scroll did not advance")
        seen_offsets.add(offset)
        body["offset"] = offset


def enqueue_repairs(database_url: str, targets: list[Key]) -> int:
    queued = 0
    for start in range(0, len(targets), 500):
        batch = targets[start:start + 500]
        values = ",\n".join(f"('{UUID(org)}'::uuid, '{UUID(did)}'::uuid)" for org, did in batch)
        # A decision may have changed, been erased or acquired a pending
        # operation since the scan. Respect both delete and upsert leases.
        sql = f"""
WITH targets(org_id, decision_id) AS (VALUES {values}),
eligible AS (
    SELECT d.id, d.org_id FROM decisions d
    JOIN targets t ON d.org_id = t.org_id AND d.id = t.decision_id
    WHERE {CURRENT}
      AND NOT EXISTS (SELECT 1 FROM search_outbox o
                      WHERE o.org_id = d.org_id AND o.decision_id = d.id)
    ORDER BY d.org_id, d.id FOR NO KEY UPDATE OF d SKIP LOCKED
), queued AS (
    INSERT INTO search_outbox (decision_id, org_id, operation)
    SELECT id, org_id, 'upsert' FROM eligible
    ON CONFLICT (decision_id, operation) DO NOTHING
    RETURNING id
)
SELECT count(*) FROM queued;
"""
        inserted = int(run_psql(database_url, sql))
        if not 0 <= inserted <= len(batch):
            raise ReconciliationError("invalid PostgreSQL queue count")
        queued += inserted
    return queued


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--repair", action="store_true", help="queue missing or stale decisions for reindexing")
    parser.add_argument("--org-id", type=UUID, help="limit reconciliation to one organization UUID")
    args = parser.parse_args()
    org_id = str(args.org_id) if args.org_id else None

    database_url = os.environ.get("DATABASE_URL", "")
    qdrant_url = os.environ.get("QDRANT_URL", "")
    collection = os.environ.get("QDRANT_COLLECTION", "akashi_decisions")
    api_key = os.environ.get("QDRANT_API_KEY", "")
    if not database_url or not qdrant_url:
        print("error: DATABASE_URL and QDRANT_URL are required", file=sys.stderr)
        return 2
    try:
        base_url = qdrant_rest_base(qdrant_url)
        expected = pg_current_decisions(database_url, org_id)
        actual = qdrant_points(base_url, collection, api_key, org_id)
        missing = expected.keys() - actual.keys()
        extra = actual.keys() - expected.keys()
        stale = {key for key in expected.keys() & actual.keys() if expected[key] != actual[key]}
        report = {
            "postgres_current_count": len(expected),
            "qdrant_count": len(actual),
            "missing_in_qdrant": len(missing),
            "extra_in_qdrant": len(extra),
            "stale_in_qdrant": len(stale),
            "org_scope": org_id,
        }
        pending = len(missing) + len(stale)
        if args.repair:
            # A mismatched owner in an unscoped scan needs manual review.
            extra_ids = {did for _, did in extra}
            targets = sorted(key for key in missing | stale if key[1] not in extra_ids)
            queued = enqueue_repairs(database_url, targets)
            report["queued_repairs"] = queued
            pending -= queued
        print(json.dumps(report, indent=2))
        return 1 if extra or pending else 0
    except ReconciliationError as exc:
        print(f"error: {exc}", file=sys.stderr)
    except (KeyError, ValueError, AttributeError, TypeError, OverflowError):
        print("error: invalid configuration or reconciliation data", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
