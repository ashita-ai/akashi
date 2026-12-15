"""Verify an agent's integer proposal against a trusted, fresh akashi_check reply.

Use a project-scoped concise check for the exact parameter. Supply that reply
from the MCP client directly. The agent only supplies the proposed change.
Returns None to leave the setting alone. Never writes files or sends a trace.
"""

from typing import NamedTuple, Optional
from uuid import UUID


class CheckedSetting(NamedTuple):
    value: int
    precedent_ref: str


def checked_setting(
    check: dict, proposal: dict, *, project: str, parameter: str
) -> Optional[CheckedSetting]:
    """Accept only an exact value and citation pair. Aliases require review."""
    if not isinstance(check, dict) or not isinstance(proposal, dict):
        return None
    if not isinstance(project, str) or not project.strip() or project.strip() == "*":
        return None
    if not isinstance(parameter, str) or not parameter.strip():
        return None
    if check.get("has_precedent") is not True or check.get("action_needed") is not False:
        return None
    if any(check.get(k) for k in ("partial_match", "conflicts_unavailable", "scoring_warning")):
        return None
    if check.get("supersedes_suggestions") != []:
        return None

    hint = check.get("precedent_ref_hint")
    if not isinstance(hint, str) or proposal.get("precedent_ref") != hint:
        return None
    try:
        decision_id = UUID(hint)
        if str(decision_id) != hint or not decision_id.int:
            return None
    except ValueError:
        return None

    value = proposal.get("value")
    if type(value) is not int or not -(2**63) <= value < 2**63:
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
    expected = {"parameter": parameter, "value": str(value), "provenance": "declared"}
    if row.get("bindings") != [expected]:
        return None
    return CheckedSetting(value, hint)
