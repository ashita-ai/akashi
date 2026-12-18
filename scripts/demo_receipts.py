"""Stage synthetic bytes in a disposable SQLite target with four ephemeral signers."""

import argparse
import base64
import asyncio
import contextlib
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

from smoke_release import check, local_server

SIGNER = Path(__file__).resolve().parents[1] / "examples/receipts/signer.mjs"
ROLES = {"request": "requester", "approval": "approver", "execution": "executor", "observation": "observer"}


def encode(value):
    return (json.dumps(value, separators=(",", ":")) + "\n").encode()


def snapshot(generation, artifact):
    return encode({"generation": generation, "sha256": hashlib.sha256(artifact).hexdigest()})


@contextlib.contextmanager
def signer(node, role, directory):
    with subprocess.Popen(
        [node, SIGNER, role], cwd=directory, env={"PATH": os.defpath},
        stdin=subprocess.PIPE, stdout=subprocess.PIPE,
    ) as child:
        try:
            yield child
        finally:
            if child.poll() is None:
                child.kill()


async def trace(binary, directory):
    async with local_server(binary, str(directory), private=True) as (_, _, tool):
        reply = await tool(2, "akashi_trace", project="staging", decision_type="deployment", confidence=0.9,
                           outcome="Stage the approved sample artifact in the blue slot.")
        return reply["decision_id"]


def demo(binary, directory):
    node = shutil.which("node")
    check(node, "Install Node.js to run the disposable signing processes")
    directory.mkdir(mode=0o700)
    decision = asyncio.run(trace(binary, directory))
    request = str(uuid.uuid4())

    def save(name, data):
        (directory / name).write_bytes(data)

    def cli(*args, expect=0):
        result = subprocess.run(
            [binary, "receipt", *args], cwd=directory, env={"HOME": str(directory), "PATH": os.defpath},
            capture_output=True, timeout=30,
        )
        check(result.returncode == expect, f"Unexpected {args[0]} result: {result.stderr.decode()}")
        return result.stdout

    def issue(role, *extra):
        # Keep --at fixed across preparation and attachment. Rebuild the
        # message from the supplied inputs after the signature comes back.
        args = [role, *offline, "--at", str(int(time.time())), *extra]
        message = cli("prepare", *args)
        child = children[role]
        signature, _ = child.communicate(message, timeout=10)
        check(child.returncode == 0 and len(signature) == 64, "Signing failed")
        with tempfile.NamedTemporaryFile(dir=directory) as detached:
            detached.write(signature)
            detached.flush()
            return cli("attach", role, "--signature", detached.name, *args[1:])

    with contextlib.ExitStack() as stack:
        children = {role: stack.enter_context(signer(node, role, directory)) for role in ROLES}
        scope = {"org_id": str(uuid.UUID(int=0)), "project": "staging", "agent_id": "local",
                 "action": "stage", "resource": "slot/blue"}
        keys = {key: children[role].stdout.readline().decode().strip() for role, key in ROLES.items()}
        save("policy.json", encode({"scope": scope, **keys, "max_seconds": 600}))
        # Four processes, one operator. Show that distinction in the review.
        owners = ["key_sha256,owner"]
        for value in keys.values():
            fingerprint = hashlib.sha256(base64.b64decode(value)).hexdigest()
            owners.append(f"{fingerprint},demo-operator")
        save("owners.csv", ("\n".join(owners) + "\n").encode())
        old, new = b"version one\n", b"version two\n"
        save("candidate", new)
        save("before", snapshot(41, old))
        save("expected", snapshot(42, new))
        target = directory / "target.db"
        with contextlib.closing(sqlite3.connect(target)) as db:
            db.execute("CREATE TABLE slot (generation INTEGER, artifact BLOB)")
            db.execute("CREATE TABLE changes (request TEXT PRIMARY KEY, report BLOB, output BLOB)")
            db.execute("INSERT INTO slot VALUES (?,?)", (41, old))
            db.commit()

            common = ["--policy", "policy.json", "--operation", "candidate", "--expected", "expected"]
            live = [*common, "--db", "local.db", "--decision", decision, "--request", request]
            offline = [*common, "--plan", "plan.json", "--state", "before"]
            save("plan.json", cli("plan", *live, "--state", "before"))
            save("request.json", issue("request"))
            save("approval.json", issue("approval", "--expires-at", str(int(time.time()) + 300), "request.json"))

            # Same original bytes at a new generation are no longer approved.
            save("changed", snapshot(43, old))
            cli("check", *live, "--state", "changed", "approval.json", expect=1)
            print("Refused the old approval at generation 43.")

            # This local exercise owns the temporary files and key processes.
            # Lock the target before inspecting state. Keep the candidate bytes
            # in memory and check that those exact bytes match the returned plan.
            with db:
                db.execute("BEGIN IMMEDIATE")
                generation, artifact = db.execute("SELECT generation, artifact FROM slot").fetchone()
                current = snapshot(generation, artifact)
                save("live", current)
                payload = (directory / "candidate").read_bytes()
                grant = json.loads(cli("check", *live, "--state", "live", "approval.json"))
                check(grant["status"] == "grant_matches", "Missing grant")
                check(grant["plan"]["operation_sha256"] == hashlib.sha256(payload).hexdigest(), "Changed bytes")
                check(grant["plan"]["state_sha256"] == hashlib.sha256(current).hexdigest(), "Changed state")
                db.execute("UPDATE slot SET generation=generation+1, artifact=?", (payload,))
                output = encode({"request": request, "generation": generation + 1})
                with tempfile.NamedTemporaryFile(dir=directory) as pending:
                    pending.write(output)
                    pending.flush()
                    report = issue("execution", "--result", "applied", "--output", pending.name, "approval.json")
                db.execute("INSERT INTO changes VALUES (?,?,?)", (request, report, output))
            print("Committed the approved artifact and execution report at generation 42.")

        # Recover committed evidence and read the resulting slot through a new
        # read-only connection. A real observer controls its own reader.
        with contextlib.closing(sqlite3.connect(target.as_uri() + "?mode=ro", uri=True)) as reader:
            report, output = reader.execute("SELECT report, output FROM changes WHERE request=?", (request,)).fetchone()
            save("execution.json", report)
            save("output", output)
            save("observed", snapshot(*reader.execute("SELECT generation, artifact FROM slot").fetchone()))
        evidence = ["--output", "output", "--observation", "observed"]
        save("observation.json", issue("observation", *evidence, "execution.json"))
        review = json.loads(cli("review", *offline, *evidence, "--require-applied", "observation.json"))
        check(review["status"] == "archived_trail_verified" and review["observation_matches"], "Review failed")
        save("review.html", cli("review", *offline, *evidence, "--format", "html",
                                "--key-owners", "owners.csv", "observation.json"))
        print("Verified the four signatures and the observed artifact.")
        print(f"Review copy: {(directory / 'review.html').as_uri()}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path, help="path to the built akashi-local")
    parser.add_argument("directory", type=Path, help="new disposable directory")
    options = parser.parse_args()
    demo(options.binary.resolve(), options.directory.absolute())
