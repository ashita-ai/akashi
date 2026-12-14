"""Offline conflict study. The only database access here is a read-only Lite snapshot."""

import argparse
import json
import math
import os
import random
import sqlite3
import subprocess
import uuid
from collections import Counter, defaultdict
from hashlib import sha256
from itertools import combinations, islice
from pathlib import Path

LABELS = {"contradiction", "supersession", "related_not_contradicting", "unrelated", "insufficient"}
CHANNELS = ("declared", "extracted", "semantic", "lite")

# Match the candidate windows in internal/conflicts/lite_retrieval.go.
LITE_RECENT = 50
LITE_OLDER = 128
LITE_SOURCE_BYTES = 512
LITE_EXTRA = 12


def check(ok, message):
    if not ok:
        raise ValueError(message)


def digest(obj):
    return sha256(json.dumps(obj, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def write(path, data):
    # Refuse to overwrite prior judgments or follow a symlink.
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as f:
        json.dump(data, f, indent=2, allow_nan=False)
        f.write("\n")


def read(path):
    return json.loads(Path(path).read_text())


def lite_lineage(db, org, project):
    """Find live same-project endpoints, including across retired intermediates."""
    edges = []
    if "supersedes_id" in {r[1] for r in db.execute("PRAGMA table_info(decisions)")}:
        edges.append(
            "SELECT id, supersedes_id FROM decisions WHERE org_id=:org AND supersedes_id IS NOT NULL"
        )
    if db.execute("SELECT 1 FROM sqlite_master WHERE name='decision_supersedes'").fetchone():
        edges.append(
            "SELECT superseding_id, superseded_id FROM decision_supersedes"
            " WHERE org_id=:org AND relationship <> 'suggested'"
        )

    related = defaultdict(set)
    if not edges:
        return related
    # Traverse ancestors only. Adding both directions after traversal keeps
    # siblings eligible. No intermediate outcomes or IDs leave SQLite.
    rows = db.execute(
        f"""
        WITH RECURSIVE edges(child, parent) AS ({" UNION ".join(edges)}),
        chain(origin, node, depth) AS (
            SELECT id, id, 0 FROM decisions
             WHERE org_id=:org AND project=:project AND valid_to IS NULL AND outcome <> '[erased]'
            UNION
            SELECT c.origin, e.parent, c.depth + 1 FROM chain c
              JOIN edges e ON e.child=c.node
              JOIN decisions d ON d.id=e.parent AND d.org_id=:org
             WHERE c.depth < 100
        )
        SELECT DISTINCT c.origin, c.node FROM chain c
          JOIN decisions d ON d.id=c.node AND d.org_id=:org
         WHERE c.origin<>c.node AND d.project=:project AND d.valid_to IS NULL AND d.outcome <> '[erased]'
        """,
        {"org": org, "project": project},
    )
    for child, parent in rows:
        related[child].add(parent)
        related[parent].add(child)
    return related


def lite_snapshot(path, org, project):
    """One held-out Lite project. Use recorded hits, never run the live scorer."""
    org = str(uuid.UUID(org))
    check(project.strip() and project != "*", "name one authorized project")
    db = sqlite3.connect(Path(path).resolve().as_uri() + "?mode=ro", uri=True)
    try:
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        rows = db.execute(
            """
            SELECT id,decision_type,outcome,valid_from FROM decisions
             WHERE org_id=? AND project=? AND valid_to IS NULL AND outcome <> '[erased]'
             ORDER BY valid_from, id DESC LIMIT 2001""",
            (org, project),
        ).fetchall()
        check(len(rows) <= 2000, "select a smaller test project")
        related = lite_lineage(db, org, project)
        decisions = []
        recent = defaultdict(list)
        for key, kind, outcome, created in rows:
            limit = LITE_RECENT
            # Estimate the largest possible older window. The snapshot cannot
            # reproduce the Go instruction parser or its 12-match early stop.
            if len(outcome.encode("utf-8")) <= LITE_SOURCE_BYTES:
                limit += LITE_OLDER
            eligible = (d for d in reversed(recent[kind]) if d not in related[key])
            decisions.append(
                {
                    "id": key,
                    "type": kind,
                    "outcome": outcome,
                    "project": project,
                    "created": created,
                    "neighbors": list(islice(eligible, limit)),
                    "bindings": [],
                }
            )
            recent[kind].append(key)
        hits = list(
            db.execute(
                """
            SELECT a.id,b.id FROM scored_conflicts c
            JOIN decisions a ON c.decision_a_id=a.id AND c.org_id=a.org_id
            JOIN decisions b ON c.decision_b_id=b.id AND c.org_id=b.org_id
            WHERE c.org_id=? AND a.project=? AND a.project=b.project AND c.scoring_method='text_claims'
              AND a.valid_to IS NULL AND b.valid_to IS NULL
              AND a.outcome <> '[erased]' AND b.outcome <> '[erased]'""",
                (org, project),
            )
        )
        return {
            "source": "lite",
            "decisions": decisions,
            "org": org,
            "hits": hits,
            "thresholds": {
                "same_type_limit": LITE_RECENT,
                "older_window": LITE_OLDER,
                "older_source_bytes": LITE_SOURCE_BYTES,
                "older_match_limit": LITE_EXTRA,
            },
        }
    finally:
        db.close()


def pair(a, b):
    check(a != b, "a pair must contain distinct decisions")
    return tuple(sorted((a, b)))


def collision(left, right):
    # These are already canonicalized by the server. Re-normalizing in Python
    # would silently give the challenger a different definition of identity.
    best = "semantic"
    for key, (value, provenance) in left.items():
        if key in right and right[key][0] != value:
            if provenance == right[key][1] == "declared":
                return "declared"
            best = "extracted"
    return best


def population(data, docs, mode, holdouts):
    source = data["source"]
    projects = defaultdict(list)
    for key, d in docs.items():
        check(d["project"].strip() and d["outcome"].strip(), "missing project or outcome")
        projects[d["project"]].append(key)
    check(set(holdouts) <= projects.keys(), "unknown holdout project")
    if mode in ("adr019", "calibration"):
        check(source == "gold" and not holdouts, "calibration requires a historical snapshot")
        seen = set()
        for a, b, label, method in data["gold"]:
            ids = pair(a, b)
            check(
                ids not in seen and docs[a]["project"] == docs[b]["project"],
                "duplicate or cross-project pair",
            )
            check(label in LABELS - {"insufficient"} and method, "missing gold label or provenance")
            seen.add(ids)
            yield (
                ("positive" if label == "contradiction" else "negative"),
                ids,
                {"split": "calibration", "historical": label, "method": method, "channel": "historical"},
            )
        return

    check(source in ("postgres", "lite") and holdouts, "select at least one held-out project")
    check(len(docs) <= 2000, "select smaller test projects")
    split = {key: "test" if d["project"] in holdouts else "development" for key, d in docs.items()}
    for a, b in data.get("lineage", []):
        check(split[a] == split[b], "revision family spans development and test projects")
    rules = {}
    for a, b, rule in data.get("rules", []):
        check(docs[a]["project"] == docs[b]["project"] and rule, "invalid suppression sample")
        rules[pair(a, b)] = rule  # latest recorded suppression per unordered pair
    hits = {pair(*p) for p in data.get("hits", [])}
    neighbors = {key: set(d["neighbors"]) for key, d in docs.items()}
    older = {}
    if source == "lite":
        older = {key: set(d["neighbors"][LITE_RECENT:]) for key, d in docs.items()}
    bindings = {}
    for key, d in docs.items():
        bindings[key] = {k: (v, prov) for k, v, prov in d["bindings"]}
        check(len(bindings[key]) == len(d["bindings"]), "duplicate canonical binding")
        check(
            all(k and v and p in ("declared", "extracted") for k, (v, p) in bindings[key].items()),
            "invalid binding key, value or provenance",
        )
    for project in sorted(projects):
        for a, b in combinations(sorted(projects[project]), 2):
            rule = rules.get((a, b))
            hit = (a, b) in hits
            retrieved = a in neighbors[b] or b in neighbors[a] or hit or bool(rule)
            channel = "lite" if source == "lite" else collision(bindings[a], bindings[b])
            stage = "suppressed" if rule else "candidate" if retrieved else "outside"
            row = {"split": split[a], "channel": channel, "retrieved": retrieved, "rule": rule, "hit": hit}
            if source == "lite":
                row["older"] = a in older[b] or b in older[a]
            yield ((split[a], project, channel, stage, rule), (a, b), row)


def prepare(data, mode, seed, holdouts=(), per_stratum=100, suppression_rate=0.0):
    """Uniform reservoir within each disjoint stratum. Include every gold positive."""
    check(per_stratum > 0 and seed, "provide a seed and a positive per-stratum count")
    check(0 <= suppression_rate <= 1, "suppression rate must be between zero and one")
    check(not data.get("rules") or suppression_rate, "record the source suppression sampling rate")
    docs = {d["id"]: d for d in data["decisions"]}
    check(len(docs) == len(data["decisions"]), "duplicate decision")
    rng = random.Random(seed)
    counts, sample = Counter(), defaultdict(list)
    for group, ids, row in population(data, docs, mode, holdouts):
        counts[group] += 1
        limit = 387 if group == "negative" else per_stratum
        bucket = sample[group]
        if group == "positive" or len(bucket) < limit:
            bucket.append((ids, row))
        else:
            i = rng.randrange(counts[group])
            if i < limit:
                bucket[i] = (ids, row)
    check(sample, "no eligible pairs")
    if mode == "adr019":
        check(
            counts == {"positive": 93, "negative": 2679},
            "ADR-019 requires exactly 93 positives and 2679 negatives after scoping",
        )
    rows = []
    for group, bucket in sample.items():
        for ids, row in bucket:
            # Include the content in the blind ID so an old review cannot be
            # joined onto a changed decision that retained the same ID.
            text = [{k: docs[key][k] for k in ("type", "outcome", "created")} for key in ids]
            key = digest([data["org"], seed, ids, text])
            row.update(
                id=key,
                decision_ids=list(ids),
                text=text,
                project=docs[ids[0]]["project"],
                probability=len(bucket) / counts[group],
                population=counts[group],
            )
            rows.append(row)
    rows.sort(key=lambda r: r["id"])
    check(mode != "shadow" or any(r["split"] == "test" for r in rows), "no pairs on holdout projects")
    study = {
        "snapshot": digest(data),
        "source": data["source"],
        "mode": mode,
        "seed": seed,
        "suppression_rate": suppression_rate,
        "thresholds": data.get("thresholds", {}),
        "holdouts": sorted(holdouts),
        "per_stratum": per_stratum,
        "rows": rows,
    }
    return dict(study=digest(study), **study)


def check_manifest(study):
    check(digest({k: v for k, v in study.items() if k != "study"}) == study["study"], "study was modified")


def packet(study, slot, only=None):
    rows = [
        {"id": r["id"], "text": r["text"], "label": "", "rationale": ""}
        for r in study["rows"]
        if only is None or r["id"] in only
    ]
    random.Random(study["study"] + slot).shuffle(rows)
    return {"study": study["study"], "slot": slot, "reviewer": "", "rows": rows}


def create(study, directory):
    directory = Path(directory)
    directory.mkdir(mode=0o700)
    write(directory / "study.json", study)
    for slot in ("a", "b"):
        write(directory / (slot + ".json"), packet(study, slot))


def plan(study, budget, union=False, disable=None):
    """Freeze reachable calls before rating. Shared prompt runs use identical IDs."""
    check_manifest(study)
    check(study["source"] == "postgres", "plans require a postgres snapshot")
    check(budget > 0, "use a positive budget")
    check(not disable or any(r["rule"] == disable for r in study["rows"]), "unknown suppression rule")
    needed = set()
    # Use a dummy result since routing must never depend on the label or verdict.
    dummy = defaultdict(lambda: {"result": "other", "cost_usd": 0})
    for split in ("development", "test"):
        rows = [r for r in study["rows"] if r["split"] == split]
        for variant in (replay(rows, dummy, budget), replay(rows, dummy, budget, union, disable)):
            needed.update(key for key, (_, called, _) in variant.items() if called)
    calls = [
        {"id": r["id"], "text": r["text"], "result": "", "cost_usd": None}
        for r in study["rows"]
        if r["id"] in needed
    ]
    return {
        "study": study["study"],
        "model": "",
        "prompt": "",
        "thresholds": study["thresholds"],
        "budget_per_split": budget,
        "union": union,
        "disable_rule": disable,
        "calls": calls,
    }


def predict(template, executable, model, prompt, timeout, max_calls):
    """Run a trusted offline judge on each unique input without forwarding credentials."""
    check(math.isfinite(timeout) and timeout > 0, "use a positive timeout")
    check(model.strip() and prompt.strip(), "supply model identity and nonempty prompt")
    check(len(template["calls"]) <= max_calls, "plan exceeds the explicit total prediction limit")
    command = Path(executable).resolve(strict=True)
    template.update(
        model=model, prompt="sha256:" + sha256(prompt.encode()).hexdigest(), timeout_seconds=timeout
    )
    for call in template["calls"]:
        request = {"model": model, "prompt": prompt, "text": call["text"]}
        try:
            completed = subprocess.run(
                [str(command)],
                check=True,
                input=json.dumps(request),
                text=True,
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                timeout=timeout,
                env={"PATH": os.defpath},
            )
            reply = json.loads(completed.stdout)
            check(reply["result"] in ("contradiction", "other", "timeout", "error"), "invalid verdict")
            cost = reply["cost_usd"]
            check(type(cost) in (int, float) and math.isfinite(cost) and cost >= 0, "invalid local cost")
            call.update(result=reply["result"], cost_usd=cost)
        except subprocess.TimeoutExpired:
            call.update(result="timeout", cost_usd=0)
        except (subprocess.CalledProcessError, ValueError, TypeError, KeyError):
            call.update(result="error", cost_usd=0)
    return template


def consensus(study, packets):
    """Keep raw ratings and rationales. A third reviewer resolves only ties."""
    check_manifest(study)
    check(2 <= len(packets) <= 3, "supply two reviews and optionally one adjudication")
    voters, ratings = set(), defaultdict(list)
    disputed = set()
    for slot, review in zip("abc", packets):
        reviewer = review["reviewer"].strip().casefold()
        check(reviewer and reviewer not in voters, "reviewers must have different names")
        voters.add(reviewer)
        expected = packet(study, slot, disputed if slot == "c" else None)
        check(review["study"] == study["study"] and review["slot"] == slot, "wrong packet")
        pending = {r["id"]: r["text"] for r in expected["rows"]}
        for r in review["rows"]:
            check(
                r["id"] in pending and pending.pop(r["id"]) == r["text"], "unknown, duplicate or altered pair"
            )
            check(r["label"] in LABELS and r["rationale"].strip(), "every rating needs a label and rationale")
            ratings[r["id"]].append({"reviewer": reviewer, "label": r["label"], "rationale": r["rationale"]})
        check(not pending, "missing ratings")
        if slot == "b":
            disputed = {key for key, votes in ratings.items() if votes[0]["label"] != votes[1]["label"]}
    if disputed and len(packets) < 3:
        return packet(study, "c", disputed)
    outcome = {"study": study["study"], "disagreements": len(disputed), "ratings": ratings}
    return dict(checksum=digest(outcome), **outcome)


def verdicts(expected, raw):
    check(
        all(
            raw[k] == expected[k]
            for k in ("study", "thresholds", "budget_per_split", "union", "disable_rule")
        ),
        "different study, budget or intervention",
    )
    pending = {r["id"]: r["text"] for r in expected["calls"]}
    check(raw["model"].strip() and raw["prompt"].strip(), "record model and prompt version")
    calls = {}
    for c in raw["calls"]:
        check(c["result"] in ("contradiction", "other", "timeout", "error"), "unknown verdict")
        cost = c["cost_usd"]
        check(type(cost) in (int, float) and math.isfinite(cost) and cost >= 0, "invalid cost")
        check(
            c["id"] in pending and pending.pop(c["id"]) == c["text"], "duplicate, unknown or altered verdict"
        )
        calls[c["id"]] = c
    check(not pending, "missing verdicts")
    return calls


def replay(rows, calls, budget, union=False, disable=None):
    """One intervention per replay. Charge calls only for reached candidates."""
    check(budget >= 0, "negative call budget")
    check(not (union and disable), "change one stage at a time")
    remaining = budget
    results = {}
    for r in rows:
        key = r["id"]
        cost, called = 0, False
        retrieved = r["retrieved"] or (union and r["channel"] in ("declared", "extracted"))
        if not retrieved:
            stage = "retrieval"
        elif r["rule"] and r["rule"] != disable:
            stage = "suppression/" + r["rule"]
        elif r["channel"] == "lite":
            stage = "older_window_estimate" if r.get("older") else "text_filter"
            if r["hit"]:
                stage = "alert"
        elif not remaining:
            stage = "budget"
        else:
            remaining -= 1
            called = True
            call = calls[key]
            cost = call["cost_usd"]
            stage = {"contradiction": "alert", "other": "validator"}.get(call["result"], call["result"])
        results[key] = (stage, called, cost)
    return results


def rate(successes, denominators):
    """Inverse-probability ratio with an approximate Wilson interval at Kish n."""
    total = sum(denominators)
    if not total:
        return None
    p = min(1.0, successes / total)  # roundoff when all weighted observations succeed
    n = total * total / sum(w * w for w in denominators)
    z = 1.959963984540054
    center = (p + z * z / (2 * n)) / (1 + z * z / n)
    margin = z * math.sqrt(p * (1 - p) / n + z * z / (4 * n * n)) / (1 + z * z / n)
    return {"estimate": p, "interval95": [max(0, center - margin), min(1, center + margin)], "effective_n": n}


def metrics(rows, predictions):
    # Include incomplete calls in the end-to-end denominator. Their individual
    # reasons are reported separately. An unclassifiable pair is never a TN.
    counts, weighted, misses, stages = Counter(), Counter(), Counter(), Counter()
    weights = defaultdict(list)
    reached = Counter()
    costs = calls = 0
    for row in rows:
        stage, called, cost = predictions[row["id"]]
        stages[stage] += 1
        costs += cost
        calls += called
        if row["label"] == "insufficient":
            counts["insufficient"] += 1
            continue
        actual, predicted = row["label"] == "contradiction", stage == "alert"
        key = ("t" if actual == predicted else "f") + ("p" if predicted else "n")
        w = 1 / row["probability"]
        counts[key] += 1
        weighted[key] += w
        weights["all"].append(w)
        weights["positive" if actual else "negative"].append(w)
        # Measure each boundary against all human positives. This separates a
        # valuable retrieval change from a change the validator later rejects.
        if row.get("channel") != "historical" and stage != "retrieval":
            weights["retrieved"].append(w)
            if actual:
                reached["retrieved"] += w
            if not stage.startswith("suppression/"):
                weights["after_suppression"].append(w)
                if actual:
                    reached["after_suppression"] += w
        if predicted:
            weights["alerts"].append(w)
        if key == "fn":
            misses[stage] += 1
    return {
        "n": len(rows),
        "counts": {k: counts[k] for k in ("tp", "fp", "fn", "tn", "insufficient")},
        "population_counts": {k: weighted[k] for k in ("tp", "fp", "fn", "tn")},
        "funnel": {
            name: {
                "sampled": len(weights[name]),
                "population_tp": reached[name],
                "population_fp": sum(weights[name]) - reached[name],
                "precision": rate(reached[name], weights[name]),
                "recall": rate(reached[name], weights["positive"]),
            }
            for name in ("retrieved", "after_suppression")
            if rows and rows[0].get("channel") != "historical"
        },
        "prevalence": rate(weighted["tp"] + weighted["fn"], weights["all"]),
        "precision": rate(weighted["tp"], weights["alerts"]),
        "recall": rate(weighted["tp"], weights["positive"]),
        "specificity": rate(weighted["tn"], weights["negative"]),
        "false_positive_rate": rate(weighted["fp"], weights["negative"]),
        "calls": calls,
        "cost_usd": costs,
        "timeouts": stages["timeout"],
        "errors": stages["error"],
        "completion_rate": (calls - stages["timeout"] - stages["error"]) / calls if calls else None,
        "first_misses": misses,
        "outcomes": stages,
    }


def compare(rows, base, alternative):
    """Group changes by the first baseline stage, including displaced budget calls."""
    changes = defaultdict(Counter)
    for row in rows:
        k = row["id"]
        before, called_a, cost_a = base[k]
        after, called_b, cost_b = alternative[k]
        stage = changes[before]
        stage["calls"] += called_b - called_a
        stage["cost_usd"] += cost_b - cost_a
        if row["label"] != "insufficient":
            flag = "tp" if row["label"] == "contradiction" else "fp"
            delta = int(after == "alert") - int(before == "alert")
            stage[flag] += delta
            stage["population_" + flag] += delta / row["probability"]
    return {
        "baseline": metrics(rows, base),
        "challenger": metrics(rows, alternative),
        "changes_by_baseline_outcome": changes,
    }


def paired_intervals(rows, baseline, challenger, seed):
    """Resample whole projects to preserve dependence between pairs and arms."""
    projects = defaultdict(list)
    for row in rows:
        projects[row["project"]].append(row)
    out = {"projects": len(projects), "replicates": 0}
    if len(projects) < 2:
        return out
    samples = []
    for group in projects.values():
        counts = [metrics(group, pred)["population_counts"] for pred in (baseline, challenger)]
        samples.append([m[k] for m in counts for k in ("tp", "fp", "fn")])
    rng = random.Random(seed)
    simulations = defaultdict(list)
    out["replicates"] = 1000
    for _ in range(out["replicates"]):
        draw = rng.choices(samples, k=len(samples))
        ta, fa, ma, tb, fb, mb = map(sum, zip(*draw))
        for name, a, b in (("precision", ta + fa, tb + fb), ("recall", ta + ma, tb + mb)):
            if a and b:
                simulations[name].append(tb / b - ta / a)
    for name in ("precision", "recall"):
        values = sorted(simulations[name])
        # Missing denominators can make a reported interval misleading.
        out[name] = {
            "defined": len(values),
            "delta95": [values[24], values[974]] if len(values) == out["replicates"] else None,
        }
    return out


def suppression_audit(rows, source_rate):
    # A second estimand, conditional on entering the suppression log. Apply
    # both stages of sampling only here. The main all-pairs frame already
    # includes every pair, including pairs without a suppression record.
    groups = defaultdict(list)
    for r in rows:
        if r["rule"]:
            groups[r["rule"]].append(r)
    audit = {}
    for rule, group in groups.items():
        usable = [r for r in group if r["label"] != "insufficient"]
        weights = [1 / (r["probability"] * source_rate) for r in usable]
        contradictions = sum(w for w, r in zip(weights, usable) if r["label"] == "contradiction")
        audit[rule] = {
            "n": len(group),
            "usable": len(usable),
            "estimated_misses": contradictions,
            "contradiction_rate": rate(contradictions, weights),
        }
    return audit


def recommendation(report, suppression_rate):
    """Conservative screen, never a deployment action."""
    a, b = report["baseline"], report["challenger"]
    if suppression_rate < 1:
        return "hold_partial_suppression_observations"
    if any(m["timeouts"] or m["errors"] or m["counts"]["insufficient"] for m in (a, b)):
        return "hold_incomplete"
    for name in ("precision", "recall"):
        if not a[name] or not b[name]:
            return "hold_undefined_rate"
        if b[name]["estimate"] < a[name]["estimate"]:
            return "hold_regression"
    bootstrap = report["paired_project_bootstrap"]
    if any(
        b[name]["interval95"][0] > a[name]["interval95"][1]
        and bootstrap.get(name, {}).get("delta95")
        and bootstrap[name]["delta95"][0] > 0
        for name in ("precision", "recall")
    ):
        return "review_costs_and_validate_on_independent_projects"
    return "hold_inconclusive"


def report(study, reviews, baseline=None, alternative=None, union=False, disable=None, budget=None):
    check_manifest(study)
    check(study["study"] == reviews["study"] and "ratings" in reviews, "complete adjudication first")
    check(
        digest({k: v for k, v in reviews.items() if k != "checksum"}) == reviews.get("checksum"),
        "rating file was modified",
    )
    rows = [dict(r, label=reviews["ratings"][r["id"]][-1]["label"]) for r in study["rows"]]
    source = study["source"]
    result = {
        "study": study["study"],
        "source": source,
        "snapshot": study["snapshot"],
        "mode": study["mode"],
        "seed": study["seed"],
        "disagreement_count": reviews["disagreements"],
        "agreement_rate": 1 - reviews["disagreements"] / len(rows),
        "thresholds": study["thresholds"],
        "interval": "approximate Wilson 95%, Kish effective sample size",
    }
    weights = [1 / r["probability"] for r in rows]
    agreement = sum(w for w, row in zip(weights, rows) if len(reviews["ratings"][row["id"]]) == 2)
    result["population_agreement"] = rate(agreement, weights)
    if source != "postgres":
        check(
            not any((baseline, alternative, union, disable, budget)),
            "shadow options require a postgres snapshot",
        )
        if source == "gold":
            pred = {
                r["id"]: ("alert" if r["historical"] == "contradiction" else "historical_negative", False, 0)
                for r in rows
            }
            result["calibration"] = metrics(rows, pred)
            result["label_methods"] = sorted({r["method"] for r in rows})
        else:
            pred = replay(rows, {}, 0)
            result["lite"] = metrics(rows, pred)
            result["lite"]["misses"] = [
                {"id": r["id"], "stage": pred[r["id"]][0]}
                for r in rows
                if r["label"] == "contradiction" and pred[r["id"]][0] != "alert"
            ]
        return result

    check(baseline and budget is not None, "supply baseline and a shared call budget per split")
    check(sum(map(bool, (alternative, union, disable))) == 1, "choose one intervention")
    alt = alternative or baseline
    expected = plan(study, budget, union, disable)
    base_calls, alt_calls = verdicts(expected, baseline), verdicts(expected, alt)
    result.update(
        budget_per_split=budget,
        suppression_rate=study["suppression_rate"],
        intervention="binding_union" if union else "disable/" + disable if disable else "validator",
        runs=[
            {
                "model": p["model"],
                "prompt": p["prompt"],
                "timeout_seconds": p.get("timeout_seconds"),
                "digest": digest(p),
            }
            for p in (baseline, alt)
        ],
    )
    for split in ("development", "test"):
        subset = [r for r in rows if r["split"] == split]
        if not subset:
            continue
        a = replay(subset, base_calls, budget)
        b = replay(subset, alt_calls, budget, union, disable)
        comparison = compare(subset, a, b)
        comparison["paired_project_bootstrap"] = paired_intervals(subset, a, b, study["study"])
        comparison["suppression_audit"] = suppression_audit(subset, study["suppression_rate"])
        comparison["channels"] = {
            channel: compare([r for r in subset if r["channel"] == channel], a, b)
            for channel in CHANNELS[:-1]
        }
        comparison["misses"] = [
            {"id": r["id"], "baseline": a[r["id"]][0], "challenger": b[r["id"]][0]}
            for r in subset
            if r["label"] == "contradiction" and (a[r["id"]][0] != "alert" or b[r["id"]][0] != "alert")
        ]
        result[split] = comparison
    result["recommendation"] = recommendation(result["test"], study["suppression_rate"])
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    sample = commands.add_parser("prepare", help="create a private study and two independent blind packets")
    source = sample.add_mutually_exclusive_group(required=True)
    source.add_argument("--snapshot")
    source.add_argument("--lite")
    sample.add_argument("--org")
    sample.add_argument("--project")
    sample.add_argument("--mode", choices=["adr019", "calibration", "shadow"], default="shadow")
    sample.add_argument("--seed", required=True)
    sample.add_argument("--holdout-project", action="append", default=[])
    sample.add_argument("--per-stratum", type=int, default=100)
    sample.add_argument("--suppression-rate", type=float, default=0)
    sample.add_argument("--out", required=True)
    freeze = commands.add_parser("plan", help="build the shared blind validator input under the call budget")
    freeze.add_argument("study")
    freeze.add_argument("--budget", type=int, required=True)
    intervention = freeze.add_mutually_exclusive_group()
    intervention.add_argument("--union", action="store_true")
    intervention.add_argument("--disable-rule")
    freeze.add_argument("--out", required=True)
    local = commands.add_parser("predict", help="run an explicitly selected local judge on one blind plan")
    local.add_argument("plan")
    local.add_argument("--judge", required=True)
    local.add_argument("--model", required=True)
    local.add_argument("--prompt", required=True, help="local prompt file")
    local.add_argument("--timeout", type=float, default=30)
    local.add_argument("--max-calls", type=int, required=True)
    local.add_argument("--out", required=True)
    review = commands.add_parser(
        "adjudicate", help="create a third packet or persist consensus and raw ratings"
    )
    review.add_argument("study")
    review.add_argument("packets", nargs="+")
    review.add_argument("--out", required=True)
    score = commands.add_parser("report", help="measure a calibration or replay frozen verdicts")
    score.add_argument("study")
    score.add_argument("ratings")
    score.add_argument("--baseline")
    score.add_argument("--budget", type=int)
    challenger = score.add_mutually_exclusive_group()
    challenger.add_argument("--union", action="store_true")
    challenger.add_argument("--disable-rule")
    challenger.add_argument("--challenger")
    score.add_argument("--out", required=True)
    args = parser.parse_args()
    try:
        if args.action == "prepare":
            if args.lite:
                check(args.org and args.project, "Lite requires --org and --project")
                data = lite_snapshot(args.lite, args.org, args.project)
                holdouts = [args.project]
            else:
                data = read(args.snapshot)
                holdouts = args.holdout_project
            study = prepare(data, args.mode, args.seed, holdouts, args.per_stratum, args.suppression_rate)
            create(study, args.out)
            print(f"Prepared {len(study['rows'])} pairs")
        elif args.action == "plan":
            expected = plan(read(args.study), args.budget, args.union, args.disable_rule)
            write(args.out, expected)
            print(f"Planned {len(expected['calls'])} distinct predictions")
        elif args.action == "predict":
            check(not Path(args.out).exists(), "output already exists")
            result = predict(
                read(args.plan),
                args.judge,
                args.model,
                Path(args.prompt).read_text(),
                args.timeout,
                args.max_calls,
            )
            write(args.out, result)
            print(dict(Counter(r["result"] for r in result["calls"])))
        elif args.action == "adjudicate":
            result = consensus(read(args.study), [read(path) for path in args.packets])
            write(args.out, result)
            print("Independent third review required" if "slot" in result else "Adjudication complete")
        else:
            result = report(
                read(args.study),
                read(args.ratings),
                read(args.baseline) if args.baseline else None,
                read(args.challenger) if args.challenger else None,
                args.union,
                args.disable_rule,
                args.budget,
            )
            write(args.out, result)
            print(result.get("recommendation", "Report complete"))
    except (ValueError, KeyError, TypeError, OSError, sqlite3.Error) as exc:
        parser.error(str(exc))


if __name__ == "__main__":
    main()
