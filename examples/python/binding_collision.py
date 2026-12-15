#!/usr/bin/env python3
"""Conflict detection by exact join — no language model in the loop.

Two agents set the same named parameter to different values. Akashi joins
current decisions in the same organization and project on their declared
parameter keys. Check that this exact pair was flagged by the binding rule.

Prerequisites:
    docker compose -f docker-compose.complete.yml up -d
    export AKASHI_TOKEN=<an admin JWT for your local test instance>

Run:
    python examples/python/binding_collision.py
"""

from __future__ import annotations  # keeps `dict | None` working on Python 3.7+

import json
import os
import sys
import time
import urllib.error
import urllib.request

BASE = os.environ.get("AKASHI_URL", "http://localhost:8080")
TOKEN = os.environ.get("AKASHI_TOKEN", "")
PARAM = "conflict_llm_timeout"


def call(method: str, path: str, body: dict | None = None) -> dict:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method)
    req.add_header("Authorization", f"Bearer {TOKEN}")
    if data:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.loads(r.read())
    except urllib.error.HTTPError as e:
        sys.exit(f"{method} {path} -> {e.code}: {e.read().decode()[:200]}")


def trace(agent: str, outcome: str, value: str) -> str:
    """Record one decision that binds PARAM to value."""
    resp = call(
        "POST",
        "/v1/trace",
        {
            "agent_id": agent,
            "decision": {
                "decision_type": "architecture",
                "outcome": outcome,
                "confidence": 0.8,
                "bindings": [{"parameter": PARAM, "value": value}],
            },
        },
    )
    return resp["data"]["decision_id"]


def main() -> None:
    if not TOKEN:
        sys.exit("Set AKASHI_TOKEN to an admin JWT for your local test instance.")

    print(f"akashi at {BASE}\n")

    a = trace(
        "timeout-agent-a",
        "Set the conflict judge timeout to 15s — enough for chat-completion models.",
        "15s",
    )
    print(f"  agent-a  {PARAM} = 15s   ({a[:8]})")

    b = trace(
        "timeout-agent-b",
        "Set the conflict judge timeout to 120s — reasoning models need far longer.",
        "120s",
    )
    print(f"  agent-b  {PARAM} = 120s  ({b[:8]})")

    # Scoring runs asynchronously after trace, potentially after claim generation.
    print("\nlooking for the collision...")
    for _ in range(75):
        found = [
            c
            for c in call("GET", f"/v1/decisions/{b}/conflicts?status=open&limit=50")["data"]
            if c.get("scoring_method") == "binding_v1"
            and {c.get("decision_a_id"), c.get("decision_b_id")} == {a, b}
        ]
        if found:
            c = found[0]
            print("\nCONFLICT")
            print(f"  method:      {c.get('scoring_method', '(n/a)')}")
            print(f"  explanation: {c.get('explanation', '')}")
            print("The declared values differ. The binding rule found the collision without an LLM.")
            return
        time.sleep(1)

    sys.exit("Timed out waiting for a binding collision. Check the server logs for scoring errors.")


if __name__ == "__main__":
    main()
