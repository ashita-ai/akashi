"""Read or verify an integer setting from a trusted, fresh akashi_check reply.

Use a project-scoped concise check for the exact parameter. Supply that reply
from the MCP client directly. Keep it separate from any model proposal.
Returns None to leave the setting alone. Never writes files or sends a trace.
"""

from typing import NamedTuple, Optional
from uuid import UUID


class CheckedSetting(NamedTuple):
    value: int
    precedent_ref: str


def read_setting(
    check: dict, *, project: str, parameter: str
) -> Optional[CheckedSetting]:
    """Read one exact declaration and its source. A hint alone is insufficient."""
    if not isinstance(check, dict):
        return None
    if not isinstance(project, str) or not project.strip() or project.strip() == "*":
        return None
    if not isinstance(parameter, str) or not parameter.strip():
        return None
    if check.get("has_precedent") is not True or check.get("action_needed") is not False:
        return None
    if any(check.get(k) for k in ("partial_match", "conflicts_unavailable", "scoring_warning")):
        return None
    if check.get("conflicts") != [] or check.get("supersedes_suggestions") != []:
        return None

    hint = check.get("precedent_ref_hint")
    if not isinstance(hint, str):
        return None
    try:
        decision_id = UUID(hint)
        if str(decision_id) != hint or not decision_id.int:
            return None
    except ValueError:
        return None

    rows = check.get("decisions")
    if not isinstance(rows, list) or type(check.get("relevant_count")) is not int:
        return None
    if len(rows) != check["relevant_count"] or not all(isinstance(d, dict) for d in rows):
        return None
    matches = [row for row in rows if row.get("id") == hint]
    if len(matches) != 1 or matches[0].get("project") != project:
        return None
    row = matches[0]
    if type(row.get("conflict_count")) is not int or row["conflict_count"] != 0:
        return None
    bindings = row.get("bindings")
    if not isinstance(bindings, list) or len(bindings) != 1 or not isinstance(bindings[0], dict):
        return None
    raw = bindings[0].get("value")
    if not isinstance(raw, str) or not 1 <= len(raw) <= 20:
        return None
    try:
        value = int(raw)
    except ValueError:
        return None
    expected = {"parameter": parameter, "value": str(value), "provenance": "declared"}
    if not -(2**63) <= value < 2**63 or bindings != [expected]:
        return None
    return CheckedSetting(value, hint)


def checked_setting(
    check: dict, proposal: dict, *, project: str, parameter: str
) -> Optional[CheckedSetting]:
    """Accept only an exact value and citation pair. Aliases require review."""
    if not isinstance(proposal, dict) or type(proposal.get("value")) is not int:
        return None
    candidate = read_setting(check, project=project, parameter=parameter)
    if candidate is None or candidate.value != proposal["value"]:
        return None
    if candidate.precedent_ref != proposal.get("precedent_ref"):
        return None
    return candidate
