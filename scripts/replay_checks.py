"""Measure how often local MCP checks recover previously cited decisions.

Use a trusted, closed akashi-local SQLite snapshot compressed with gzip.
Only a disposable copy is changed. Counts measure citation recovery, not
correctness. Current feedback, retractions and corpus statistics still apply.
"""

import argparse
import asyncio
import contextlib
import gzip
import hashlib
import json
import shutil
import sqlite3
import statistics
import tempfile
import time
from pathlib import Path

from smoke_release import local_server

# The local stdio server runs in the default organization.
ORG = "00000000-0000-0000-0000-000000000000"


def partition(task):
    normalized = " ".join(task.lower().split())
    digest = hashlib.sha256(("akashi-v1 " + normalized).encode()).digest()
    return "holdout" if digest[0] < 77 else "dev"


def utc_key(column):
    # Only fixed expressions from this file. Match storage.SQLiteTime so
    # .1 and .100000 tie, including at the cutoff. Use numbered parameters
    # because the same value appears twice.
    return (f"replace(substr({column},1,19),' ','T') || "
            f"rtrim(rtrim(substr({column},20),'Z0'),'.')")


def cases(db, project=None, exclude_project=None, split=None):
    rows = db.execute(f"""
        SELECT trim(json_extract(d.agent_context, '$.client.task')), p.id,
               d.valid_from, d.project
        FROM decisions d JOIN decisions p ON p.org_id=d.org_id AND p.id=d.precedent_ref
        WHERE d.org_id=? AND d.project=p.project AND d.project NOT IN ('', '*')
          AND p.valid_to IS NULL AND {utc_key('p.valid_from')} < {utc_key('d.valid_from')}
          AND json_type(d.agent_context, '$.client.task')='text'
          AND length(trim(json_extract(d.agent_context, '$.client.task'))) BETWEEN 5 AND 512
        ORDER BY {utc_key('d.valid_from')} DESC, d.id
    """, (ORG,))
    return [row for row in rows
            if (project is None or project == row[3]) and exclude_project != row[3]
            and (split is None or partition(row[0]) == split)]


async def measure(db, tool, samples, *, resume=False):
    if not samples:
        raise ValueError("No eligible citations in this selection")
    first = found = empty = hints = records = reply_bytes = 0
    recent_first = recent_five = recent_at_size = recent_records = either = hint_matches = 0
    resume_first = resume_five = resume_records = 0
    gained = lost = older = older_found = 0
    options = {"resume": True} if resume else {}
    elapsed = []
    # Newest first. Each project only moves backwards. Commit before the
    # separate server process reads, including when multiple rows tie.
    for seq, (task, expected, cutoff, project) in enumerate(samples, 2):
        with db:
            db.execute(f"""
                UPDATE decisions SET valid_to=?
                WHERE org_id=? AND project=? AND valid_to IS NULL
                  AND {utc_key('valid_from')} >= {utc_key('?4')}
            """, (cutoff, ORG, project, cutoff))
        start = time.monotonic()
        result = await asyncio.wait_for(
            tool(seq, "akashi_check", project=project, query=task, limit=5, **options), timeout=30)
        elapsed.append((time.monotonic() - start) * 1000)
        ids = [row["id"] for row in result["decisions"]]
        page = ids + [row["id"] for row in result.get("recent_activity", [])]
        if len(page) > 5 or len(set(page)) != len(page):
            raise RuntimeError("Duplicate decision or overfull page")
        if resume:
            resume_first += expected in page[:1]
            resume_five += expected in page
            resume_records += len(page)
        elif page != ids:
            raise RuntimeError("Recent activity included without request")
        for decision_id in page:
            if not db.execute(f"""
                SELECT 1 FROM decisions WHERE org_id=? AND project=? AND id=?
                AND valid_to IS NULL AND {utc_key('valid_from')} < {utc_key('?4')}
            """, (ORG, project, decision_id, cutoff)).fetchone():
                raise RuntimeError("Check returned an out-of-scope or future decision")
        hint = result.get("precedent_ref_hint")
        if hint and hint not in ids:
            raise RuntimeError("Citation hint outside the visible page")
        if result.get("partial_match") and hint:
            raise RuntimeError("Partial match carried a citation hint")
        first += expected in ids[:1]
        found += expected in ids[:5]
        empty += not ids
        hints += bool(hint)
        hint_matches += hint == expected

        # Compare both a full recent page and an equally long one. The
        # latter abstains on precisely the requests where search did.
        recent = [row[0] for row in db.execute(f"""
            SELECT id FROM decisions WHERE org_id=? AND project=? AND valid_to IS NULL
            ORDER BY {utc_key('valid_from')} DESC, id LIMIT 5
        """, (ORG, project))]
        recent_first += expected in recent[:1]
        recent_five += expected in recent
        recent_records += len(recent)
        recent_at_size += expected in recent[:len(ids)]
        either += expected in recent or expected in ids
        if resume:
            gained += expected in page and expected not in recent
            lost += expected in recent and expected not in page
            # Include missed targets in the denominator. Measure the age
            # of the cited record at the cutoff, not time since last use.
            age, = db.execute("""
                SELECT julianday(?) - julianday(valid_from) FROM decisions
                WHERE org_id=? AND project=? AND id=? AND valid_to IS NULL
            """, (cutoff, ORG, project, expected)).fetchone()
            if age >= 1:
                older += 1
                older_found += expected in page
        records += len(ids)
        reply_bytes += len(json.dumps(result, ensure_ascii=False, separators=(",", ":")).encode())
    counts = dict(pairs=len(samples), first=first, top_five=found, empty=empty, hints=hints,
                hint_matches=hint_matches, records=records, reply_bytes=reply_bytes,
                recent_first=recent_first, recent_five=recent_five, recent_records=recent_records,
                recent_at_size=recent_at_size, either=either,
                median_ms=round(statistics.median(elapsed), 2))
    if resume:
        counts.update(resume_first=resume_first, resume_five=resume_five, resume_records=resume_records,
                      resume_gained=gained, resume_lost=lost, older_pairs=older,
                      older_resume_five=older_found)
    return counts


async def replay(binary, snapshot, *, resume=False, **filters):
    with tempfile.TemporaryDirectory(prefix="akashi-replay-") as home:
        path = Path(home) / "local.db"
        with gzip.open(snapshot, "rb") as source, path.open("xb") as copy:
            shutil.copyfileobj(source, copy)
        with contextlib.closing(sqlite3.connect(path)) as db:
            samples = cases(db, **filters)
            async with local_server(binary.resolve(), home, private=True) as (_, _, tool):
                return await measure(db, tool, samples, resume=resume)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("snapshot", type=Path, help="frozen SQLite .db.gz")
    parser.add_argument("binary", type=Path, help="trusted akashi-local executable")
    scope = parser.add_mutually_exclusive_group()
    scope.add_argument("--project")
    scope.add_argument("--exclude-project")
    parser.add_argument("--split", choices=["dev", "holdout"])
    parser.add_argument("--resume", action="store_true", help="also measure recent_activity within the same five slots")
    args = parser.parse_args()
    print(json.dumps(asyncio.run(replay(args.binary, args.snapshot, project=args.project,
                                        exclude_project=args.exclude_project, split=args.split,
                                        resume=args.resume))))
