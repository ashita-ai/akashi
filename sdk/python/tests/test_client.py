"""Tests for the Akashi Python SDK client."""

from __future__ import annotations

import json
import uuid
from datetime import datetime, timezone
from pathlib import Path

import httpx
import pytest
import respx
from pydantic import ValidationError as PydanticValidationError

from akashi import (
    AdjudicateConflictRequest,
    ConflictStatusUpdate,
    CreateHoldRequest,
    PurgeRequest,
    ScorerMetrics,
    SetRetentionRequest,
    TimeRange,
    TraceBinding,
)
from akashi.client import AkashiClient, AkashiSyncClient, _handle_response, _USER_AGENT
from akashi.exceptions import (
    AuthenticationError,
    AuthorizationError,
    NotFoundError,
    RateLimitError,
    ServerError,
    ValidationError,
)
from akashi.middleware import AkashiSyncMiddleware
from akashi.types import (
    Agent,
    AgentRun,
    AssessOutcome,
    AssessRequest,
    AssessResponse,
    CheckResponse,
    ConciseCheckResponse,
    CreateAgentRequest,
    CreateGrantRequest,
    DecisionConflict,
    EventInput,
    Grant,
    HealthResponse,
    QueryFilters,
    QueryResponse,
    SearchResponse,
    TraceRequest,
    TraceResponse,
)


BASE_URL = "https://akashi.test"
NOW = datetime.now(tz=timezone.utc).isoformat()
DECISION_ID = str(uuid.uuid4())
RUN_ID = str(uuid.uuid4())
ORG_ID = str(uuid.uuid4())
AGENT_UUID = str(uuid.uuid4())
GRANT_ID = str(uuid.uuid4())


def _mock_auth(router: respx.Router) -> None:
    """Register the auth endpoint on the respx router."""
    router.post(f"{BASE_URL}/auth/token").respond(
        200,
        json={
            "data": {
                "token": "test-token",
                "expires_at": "2099-01-01T00:00:00Z",
            }
        },
    )


def _make_client() -> AkashiSyncClient:
    return AkashiSyncClient(
        base_url=BASE_URL,
        agent_id="test-agent",
        api_key="test-key",
        timeout=5.0,
    )


def _make_async_client() -> AkashiClient:
    return AkashiClient(
        base_url=BASE_URL,
        agent_id="test-agent",
        api_key="test-key",
        timeout=5.0,
    )


def _decision_json(decision_id: str | None = None, run_id: str | None = None) -> dict:
    """Return a minimal valid Decision JSON payload."""
    return {
        "id": decision_id or DECISION_ID,
        "run_id": run_id or RUN_ID,
        "agent_id": "test-agent",
        "org_id": ORG_ID,
        "decision_type": "architecture",
        "outcome": "chose event sourcing",
        "confidence": 0.9,
        "metadata": {},
        "valid_from": NOW,
        "transaction_time": NOW,
        "created_at": NOW,
    }


def _run_json(run_id: str | None = None) -> dict:
    """Return a minimal valid AgentRun JSON payload."""
    return {
        "id": run_id or RUN_ID,
        "agent_id": "test-agent",
        "org_id": ORG_ID,
        "status": "running",
        "metadata": {},
        "started_at": NOW,
        "created_at": NOW,
    }


def _agent_json(agent_id: str = "coder") -> dict:
    """Return a minimal valid Agent JSON payload."""
    return {
        "id": AGENT_UUID,
        "agent_id": agent_id,
        "org_id": ORG_ID,
        "name": "Coder Agent",
        "role": "agent",
        "metadata": {},
        "created_at": NOW,
        "updated_at": NOW,
    }


def _grant_json() -> dict:
    """Return a minimal valid Grant JSON payload."""
    return {
        "id": GRANT_ID,
        "grantor_id": AGENT_UUID,
        "grantee_id": str(uuid.uuid4()),
        "resource_type": "agent_traces",
        "permission": "read",
        "granted_at": NOW,
    }


def _conflict_json() -> dict:
    """Return a minimal valid DecisionConflict JSON payload."""
    return {
        "id": str(uuid.uuid4()),
        "conflict_kind": "cross_agent",
        "decision_a_id": str(uuid.uuid4()),
        "decision_b_id": str(uuid.uuid4()),
        "org_id": ORG_ID,
        "agent_a": "planner",
        "agent_b": "coder",
        "run_a": str(uuid.uuid4()),
        "run_b": str(uuid.uuid4()),
        "decision_type": "architecture",
        "outcome_a": "monolith",
        "outcome_b": "microservices",
        "confidence_a": 0.8,
        "confidence_b": 0.9,
        "decided_at_a": NOW,
        "decided_at_b": NOW,
        "detected_at": NOW,
    }


class TestCheck:
    def test_concise_handoff_replay(self) -> None:
        fixture = Path(__file__).resolve().parents[3] / "examples/python/handoff/cases.jsonl"
        cases = [json.loads(line) for line in fixture.read_text().splitlines()]
        for row in cases:
            result = ConciseCheckResponse.model_validate(row["check"])
            assert len(result.decisions) == result.relevant_count
            assert result.action_needed is (row["state"] in ("open", "incorrect"))
            assert result.precedent_ref_hint == (
                None if result.action_needed else uuid.UUID(row["id"])
            )
            assert all(d.bindings[0].parameter == row["setting"] for d in result.decisions)
            if row["state"] == "open":
                assert result.conflicts[0].decision_a_id is not None
        assert len(cases) == 96

    @respx.mock
    @pytest.mark.asyncio
    async def test_concise_checks_keep_excerpts_and_rulings(self) -> None:
        _mock_auth(respx)
        payload = {
            "has_precedent": True, "partial_match": True, "action_needed": False,
            "summary": "Read the full outcome.", "relevant_count": 1,
            "decisions": [{
                "id": DECISION_ID, "agent_id": "editor", "decision_type": "policy",
                "outcome": "Limit exports...", "outcome_truncated": True,
                "task": "Archive limits", "confidence": 0.8, "created_at": NOW,
                "context_note": "Verify scope.", "occurrences": 2,
            }],
            "prior_resolutions": [{
                "conflict_id": RUN_ID, "decision_type": "policy",
                "winning_decision_id": DECISION_ID, "winning_agent": "editor",
                "winning_outcome": "Keep exports small.", "losing_agent": "worker",
                "losing_outcome": "Allow large exports.", "resolved_at": NOW,
                "winner_warning": "Verify the rule.",
            }],
        }
        endpoint = respx.post(f"{BASE_URL}/v1/check").respond(200, json={"data": payload})
        with _make_client() as sync:
            first = sync.check("policy", format="concise")
        async with _make_async_client() as client:
            second = await client.check("policy", format="concise")
        assert first == second
        assert isinstance(first, ConciseCheckResponse)
        assert first.decisions[0].outcome_truncated
        assert first.decisions[0].task == "Archive limits"
        assert first.decisions[0].occurrences == 2
        assert first.prior_resolutions[0].conflict_id == uuid.UUID(RUN_ID)
        assert first.prior_resolutions[0].winner_warning == "Verify the rule."
        assert first.precedent_ref_hint is None
        assert all(json.loads(c.request.content)["format"] == "concise" for c in endpoint.calls)
        with pytest.raises(PydanticValidationError):
            CheckResponse.model_validate(payload)

    @respx.mock
    def test_check_returns_check_response(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            200,
            json={
                "data": {
                    "has_precedent": True,
                    "decisions": [
                        {
                            "id": DECISION_ID,
                            "run_id": RUN_ID,
                            "agent_id": "other-agent",
                            "org_id": ORG_ID,
                            "decision_type": "deployment",
                            "outcome": "approved",
                            "confidence": 0.95,
                            "metadata": {},
                            "valid_from": NOW,
                            "transaction_time": NOW,
                            "created_at": NOW,
                        }
                    ],
                    "conflicts": [],
                }
            },
        )

        with _make_client() as client:
            resp = client.check("deployment")

        assert isinstance(resp, CheckResponse)
        assert resp.has_precedent is True
        assert len(resp.decisions) == 1
        assert resp.decisions[0].outcome == "approved"
        assert str(resp.decisions[0].id) == DECISION_ID
        assert resp.scoring_warning is None
        assert resp.decisions[0].assessment_unavailable is False
        assert resp.decisions[0].bindings == []

    @respx.mock
    @pytest.mark.asyncio
    async def test_full_check_keeps_feedback_and_resolution_warnings(self) -> None:
        _mock_auth(respx)
        resolution = {
            "id": str(uuid.uuid4()),
            "decision_type": "architecture",
            "winning_decision_id": str(uuid.uuid4()),
            "winning_agent": "planner",
            "winning_outcome": "Cache for 15 minutes.",
            "losing_agent": "coder",
            "losing_outcome": "Cache for 60 minutes.",
            "resolved_at": NOW,
        }
        warning = "The recorded winner was assessed incorrect."
        binding = {
            "id": str(uuid.uuid4()),
            "decision_id": DECISION_ID,
            "org_id": ORG_ID,
            "parameter": "CacheTTL",
            "value": "15m",
            "parameter_key": "cache.ttl",
            "value_key": "15m",
            "provenance": "declared",
        }
        suggestion = {
            "superseding_id": DECISION_ID,
            "superseded_id": str(uuid.uuid4()),
            "suggested_by": "detector",
            "recorded_at": NOW,
            "superseding_outcome": "Cache for 15 minutes.",
            "superseded_outcome": "Cache for 10 minutes.",
        }
        data = {
            "has_precedent": True,
            "scoring_warning": "Some comparisons are incomplete.",
            "decisions": [{**_decision_json(), "bindings": [binding], "assessment_unavailable": True}],
            "prior_resolutions": [{**resolution, "winner_warning": warning}, resolution],
            "supersedes_suggestions": [suggestion],
        }
        respx.post(f"{BASE_URL}/v1/check").respond(200, json={"data": data})
        async with _make_async_client() as client:
            resp = await client.check("architecture", query="cache.ttl", project="store", format="full")

        assert resp.scoring_warning == data["scoring_warning"]
        assert resp.decisions[0].assessment_unavailable is True
        assert resp.decisions[0].assessment_summary is None
        assert resp.prior_resolutions[0].winner_warning == warning
        assert resp.prior_resolutions[1].winner_warning is None
        assert resp.decisions[0].bindings[0].model_dump(mode="json") == binding
        assert resp.supersedes_suggestions[0].superseding_outcome == suggestion["superseding_outcome"]
        assert resp.supersedes_suggestions[0].superseded_outcome == suggestion["superseded_outcome"]


class TestTrace:
    @respx.mock
    def test_trace_returns_trace_response(self) -> None:
        _mock_auth(respx)

        def _check_trace_body(request: httpx.Request) -> httpx.Response:
            body = request.content.decode()
            data = json.loads(body)
            assert data["agent_id"] == "test-agent"
            assert data["decision"]["decision_type"] == "model_selection"
            assert data["decision"]["outcome"] == "chose GPT-4"
            assert data["decision"]["bindings"] == [{"parameter": "summary.model", "value": "gpt-4"}]
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 3,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_check_trace_body)

        with _make_client() as client:
            resp = client.trace(
                TraceRequest(
                    decision_type="model_selection",
                    outcome="chose GPT-4",
                    confidence=0.9,
                    reasoning="high confidence from prior data",
                    bindings=[TraceBinding(parameter="summary.model", value="gpt-4")],
                )
            )

        assert isinstance(resp, TraceResponse)
        assert str(resp.run_id) == RUN_ID
        assert str(resp.decision_id) == DECISION_ID
        assert resp.event_count == 3
        assert resp.embedding_skipped is False
        assert resp.warnings == []
        assert resp.confidence_adjusted is False
        assert resp.original_confidence is None
        assert resp.stored_confidence is None
        assert resp.confidence_reasons == []

    @respx.mock
    @pytest.mark.asyncio
    async def test_trace_preserves_all_server_feedback_in_order(self) -> None:
        _mock_auth(respx)
        data = {
            "run_id": RUN_ID,
            "decision_id": DECISION_ID,
            "event_count": 3,
            "embedding_skipped": True,
            "warnings": ["High confidence without evidence.", "Missing reasoning."],
            "confidence_adjusted": True,
            "original_confidence": 0.95,
            "stored_confidence": 0.7,
            "confidence_reasons": ["No evidence", "No reasoning"],
        }
        respx.post(f"{BASE_URL}/v1/trace").respond(201, json={"data": data})
        async with _make_async_client() as client:
            resp = await client.trace(
                TraceRequest(
                    decision_type="architecture",
                    outcome="Cache for 15 minutes.",
                    confidence=0.95,
                    context={"project": "store"},
                )
            )

        assert resp.model_dump(mode="json", exclude_unset=True) == data

    @respx.mock
    def test_trace_sends_user_agent_and_session_headers(self) -> None:
        _mock_auth(respx)

        captured_headers: dict[str, str] = {}

        def _capture_headers(request: httpx.Request) -> httpx.Response:
            captured_headers["user-agent"] = request.headers.get("user-agent", "")
            captured_headers["x-akashi-session"] = request.headers.get("x-akashi-session", "")
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 1,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_capture_headers)

        with _make_client() as client:
            client.trace(
                TraceRequest(
                    decision_type="test",
                    outcome="pass",
                    confidence=1.0,
                )
            )

        assert captured_headers["user-agent"] == _USER_AGENT
        # Session ID should be a valid UUID.
        session_str = captured_headers["x-akashi-session"]
        assert session_str != ""
        uuid.UUID(session_str)  # raises if invalid

    @respx.mock
    def test_trace_with_context(self) -> None:
        _mock_auth(respx)

        captured_body: dict = {}

        def _capture_body(request: httpx.Request) -> httpx.Response:
            captured_body.update(json.loads(request.content.decode()))
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 1,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_capture_body)

        with _make_client() as client:
            client.trace(
                TraceRequest(
                    decision_type="model_selection",
                    outcome="gpt-4o",
                    confidence=0.9,
                    context={"model": "gpt-4o", "task": "summarization", "repo": "example/repo"},
                )
            )

        assert "context" in captured_body
        assert captured_body["context"]["model"] == "gpt-4o"
        assert captured_body["context"]["task"] == "summarization"
        assert captured_body["context"]["repo"] == "example/repo"

    @respx.mock
    def test_session_id_override(self) -> None:
        _mock_auth(respx)

        fixed_session = uuid.UUID("11111111-1111-1111-1111-111111111111")
        captured_session: str = ""

        def _capture_session(request: httpx.Request) -> httpx.Response:
            nonlocal captured_session
            captured_session = request.headers.get("x-akashi-session", "")
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 1,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_capture_session)

        with AkashiSyncClient(
            base_url=BASE_URL,
            agent_id="test-agent",
            api_key="test-key",
            session_id=fixed_session,
        ) as client:
            client.trace(
                TraceRequest(
                    decision_type="test",
                    outcome="pass",
                    confidence=1.0,
                )
            )

        assert captured_session == str(fixed_session)

    @respx.mock
    def test_session_id_consistent_across_traces(self) -> None:
        _mock_auth(respx)

        captured_sessions: list[str] = []

        def _capture_session(request: httpx.Request) -> httpx.Response:
            captured_sessions.append(request.headers.get("x-akashi-session", ""))
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 1,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_capture_session)

        with _make_client() as client:
            for _ in range(3):
                client.trace(
                    TraceRequest(
                        decision_type="test",
                        outcome="pass",
                        confidence=1.0,
                    )
                )

        assert len(captured_sessions) == 3
        assert captured_sessions[0] == captured_sessions[1] == captured_sessions[2]
        uuid.UUID(captured_sessions[0])  # valid UUID


class TestQuery:
    @respx.mock
    def test_query_returns_query_response(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/query").respond(
            200,
            json={
                "data": [_decision_json()],
                "total": 1,
                "has_more": False,
                "limit": 50,
                "offset": 0,
            },
        )

        with _make_client() as client:
            resp = client.query()

        assert isinstance(resp, QueryResponse)
        assert resp.total == 1
        assert len(resp.decisions) == 1
        assert resp.decisions[0].decision_type == "architecture"

    @respx.mock
    def test_query_with_filters(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/query").respond(
            200,
            json={
                "data": [],
                "total": 0,
                "has_more": False,
                "limit": 10,
                "offset": 0,
            },
        )

        with _make_client() as client:
            resp = client.query(
                QueryFilters(decision_type="architecture"),
                limit=10,
                offset=0,
            )

        assert isinstance(resp, QueryResponse)
        assert resp.total == 0

    @respx.mock
    def test_query_serializes_run_and_time_filters(self) -> None:
        _mock_auth(respx)
        current = respx.post(f"{BASE_URL}/v1/query").respond(200, json={"data": []})
        historical = respx.post(f"{BASE_URL}/v1/query/temporal").respond(200, json={"data": {"decisions": []}})
        start = datetime(2025, 1, 1, tzinfo=timezone.utc)
        filters = QueryFilters(run_id=uuid.UUID(RUN_ID), time_range=TimeRange(from_=start))
        with _make_client() as client:
            client.query(filters)
            client.temporal_query(as_of=start, filters=filters)
        for route in (current, historical):
            assert json.loads(route.calls[0].request.content)["filters"] == {
                "run_id": RUN_ID,
                "time_range": {"from": "2025-01-01T00:00:00Z"},
            }


@respx.mock
def test_scorer_eval_preserves_zero_precision() -> None:
    _mock_auth(respx)
    metrics = {"precision": 0, "true_positives": 0, "false_positives": 1, "total_labeled": 1}
    respx.post(f"{BASE_URL}/v1/admin/scorer-eval").respond(
        200, json={"data": {**metrics, "by_scoring_method": {"binding_v1": metrics}}}
    )
    with _make_client() as client:
        result = client.scorer_eval()
    assert result.by_scoring_method == {"binding_v1": ScorerMetrics(**metrics)}


class TestSearch:
    @respx.mock
    def test_search_returns_search_response(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/search").respond(
            200,
            json={
                "data": [
                    {
                        "decision": _decision_json(),
                        "similarity_score": 0.92,
                    }
                ],
                "total": 1,
                "has_more": False,
                "limit": 1,
                "offset": 0,
            },
        )

        with _make_client() as client:
            resp = client.search("event sourcing")

        assert isinstance(resp, SearchResponse)
        assert resp.total == 1
        assert resp.results[0].similarity_score == 0.92


class TestRecent:
    @respx.mock
    def test_recent_returns_decisions(self) -> None:
        _mock_auth(respx)
        respx.get(f"{BASE_URL}/v1/decisions/recent").respond(
            200,
            json={
                "data": [_decision_json()],
                "total": 1,
                "has_more": False,
                "limit": 10,
                "offset": 0,
            },
        )

        with _make_client() as client:
            decisions = client.recent(limit=10)

        assert len(decisions) == 1
        assert decisions[0].outcome == "chose event sourcing"


class TestCreateRun:
    @respx.mock
    def test_create_run_returns_agent_run(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/runs").respond(
            201, json={"data": _run_json()}
        )

        with _make_client() as client:
            run = client.create_run(trace_id="my-trace")

        assert isinstance(run, AgentRun)
        assert str(run.id) == RUN_ID
        assert run.status == "running"


class TestAppendEvents:
    @respx.mock
    def test_append_events_succeeds(self) -> None:
        _mock_auth(respx)
        run_id = uuid.UUID(RUN_ID)
        respx.post(f"{BASE_URL}/v1/runs/{run_id}/events").respond(
            202,
            json={
                "data": {
                    "accepted": 1,
                    "event_ids": [str(uuid.uuid4())],
                }
            },
        )

        with _make_client() as client:
            # Should not raise.
            client.append_events(
                run_id,
                [EventInput(event_type="DecisionMade", payload={"key": "value"})],
            )


class TestCompleteRun:
    @respx.mock
    def test_complete_run_returns_updated_run(self) -> None:
        _mock_auth(respx)
        run_id = uuid.UUID(RUN_ID)
        completed_run = _run_json()
        completed_run["status"] = "completed"
        completed_run["completed_at"] = NOW
        respx.post(f"{BASE_URL}/v1/runs/{run_id}/complete").respond(
            200, json={"data": completed_run}
        )

        with _make_client() as client:
            run = client.complete_run(run_id, "completed")

        assert isinstance(run, AgentRun)
        assert run.status == "completed"


class TestGetRun:
    @respx.mock
    def test_get_run_returns_typed_response(self) -> None:
        _mock_auth(respx)
        from akashi.types import GetRunResponse

        run_id = uuid.UUID(RUN_ID)
        respx.get(f"{BASE_URL}/v1/runs/{run_id}").respond(
            200,
            json={
                "data": {
                    "run": _run_json(),
                    "events": [],
                    "decisions": [_decision_json()],
                }
            },
        )

        with _make_client() as client:
            resp = client.get_run(run_id)

        assert isinstance(resp, GetRunResponse)
        assert resp.run.status == "running"
        assert len(resp.events) == 0
        assert len(resp.decisions) == 1


class TestCreateAgent:
    @respx.mock
    def test_create_agent_returns_agent(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/agents").respond(
            201, json={"data": _agent_json("new-agent")}
        )

        with _make_client() as client:
            agent = client.create_agent(
                CreateAgentRequest(
                    agent_id="new-agent",
                    name="New Agent",
                    role="agent",
                    api_key="secret-key",
                )
            )

        assert isinstance(agent, Agent)
        assert agent.agent_id == "new-agent"


class TestListAgents:
    @respx.mock
    def test_list_agents_returns_list(self) -> None:
        _mock_auth(respx)
        # Server wraps the array in data envelope.
        respx.get(f"{BASE_URL}/v1/agents").respond(
            200,
            json={
                "data": [_agent_json("agent-a"), _agent_json("agent-b")]
            },
        )

        with _make_client() as client:
            agents = client.list_agents()

        assert len(agents) == 2
        assert all(isinstance(a, Agent) for a in agents)


class TestDeleteAgent:
    @respx.mock
    def test_delete_agent_succeeds(self) -> None:
        _mock_auth(respx)
        respx.delete(f"{BASE_URL}/v1/agents/old-agent").respond(204)

        with _make_client() as client:
            # Should not raise.
            client.delete_agent("old-agent")


class TestTemporalQuery:
    @respx.mock
    def test_temporal_query_returns_decisions(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/query/temporal").respond(
            200,
            json={
                "data": {
                    "as_of": NOW,
                    "decisions": [_decision_json()],
                }
            },
        )

        with _make_client() as client:
            decisions = client.temporal_query(
                as_of=datetime.now(tz=timezone.utc),
            )

        assert len(decisions) == 1


class TestAgentHistory:
    @respx.mock
    def test_agent_history_returns_decisions(self) -> None:
        _mock_auth(respx)
        respx.get(f"{BASE_URL}/v1/agents/coder/history").respond(
            200,
            json={
                "data": [_decision_json()],
                "total": 1,
                "has_more": False,
                "limit": 50,
                "offset": 0,
            },
        )

        with _make_client() as client:
            decisions = client.agent_history("coder")

        assert len(decisions) == 1


class TestCreateGrant:
    @respx.mock
    def test_create_grant_returns_grant(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/grants").respond(
            201, json={"data": _grant_json()}
        )

        with _make_client() as client:
            grant = client.create_grant(
                CreateGrantRequest(
                    grantee_agent_id="reader-agent",
                    resource_type="agent_traces",
                    permission="read",
                )
            )

        assert isinstance(grant, Grant)
        assert grant.permission == "read"


class TestDeleteGrant:
    @respx.mock
    def test_delete_grant_succeeds(self) -> None:
        _mock_auth(respx)
        grant_id = uuid.UUID(GRANT_ID)
        respx.delete(f"{BASE_URL}/v1/grants/{grant_id}").respond(204)

        with _make_client() as client:
            client.delete_grant(grant_id)


class TestRetention:
    @pytest.mark.asyncio
    @pytest.mark.parametrize("use_async", [True, False])
    @respx.mock
    async def test_policy_and_hold_dates(self, use_async: bool) -> None:
        _mock_auth(respx)
        endpoint = f"{BASE_URL}/v1/retention"
        policy = {
            "retention_days": None, "retention_exclude_types": [], "holds": [],
            "last_run": None, "last_run_deleted": None, "next_run": None,
        }
        hold = {
            "id": str(uuid.uuid4()), "org_id": ORG_ID, "reason": "audit",
            "from": "2025-06-01T00:00:00Z", "to": "2025-06-02T00:00:00Z",
            "created_at": NOW, "created_by": "admin",
        }
        respx.get(endpoint).respond(200, json={"data": policy})
        create = respx.post(endpoint + "/hold").respond(201, json={"data": hold})
        respx.put(endpoint).respond(200, json={
            "data": {**policy, "retention_days": 90, "holds": [hold]},
        })
        req = CreateHoldRequest(
            reason="audit",
            from_time=datetime(2025, 6, 1, tzinfo=timezone.utc),
            to_time=datetime(2025, 6, 2, tzinfo=timezone.utc),
        )
        update = SetRetentionRequest(retention_days=90)
        if use_async:
            async with _make_async_client() as client:
                empty = await client.get_retention()
                created = await client.create_hold(req)
                updated = await client.set_retention(update)
        else:
            with _make_client() as sync_client:
                empty = sync_client.get_retention()
                created = sync_client.create_hold(req)
                updated = sync_client.set_retention(update)
        assert empty.holds == []
        assert empty.retention_days is None and empty.last_run_deleted is None
        body = json.loads(create.calls.last.request.content)
        assert (body["from"], body["to"]) == (hold["from"], hold["to"])
        assert (created.hold_from, created.hold_to) == (req.from_time, req.to_time)
        assert updated.holds == [created]

    @pytest.mark.asyncio
    @pytest.mark.parametrize("use_async", [True, False])
    @pytest.mark.parametrize("dry_run", [True, False])
    @respx.mock
    async def test_purge_count_branches(self, use_async: bool, dry_run: bool) -> None:
        _mock_auth(respx)
        counts = {
            "decisions": 1, "alternatives": 2, "evidence": 3,
            "claims": 4, "assessments": 5, "events": 6,
        }
        data = {"dry_run": dry_run, "would_delete" if dry_run else "deleted": counts}
        route = respx.post(f"{BASE_URL}/v1/retention/purge").respond(200, json={"data": data})
        req = PurgeRequest(before=datetime(2025, 6, 1, tzinfo=timezone.utc), dry_run=dry_run)
        if use_async:
            async with _make_async_client() as client:
                result = await client.purge_decisions(req)
        else:
            with _make_client() as sync_client:
                result = sync_client.purge_decisions(req)
        assert json.loads(route.calls.last.request.content) == {
            "before": "2025-06-01T00:00:00Z", "dry_run": dry_run,
        }
        assert result.model_dump(exclude_none=True) == data


class TestConflictResolution:
    @pytest.mark.asyncio
    @pytest.mark.parametrize("use_async", [True, False])
    @respx.mock
    async def test_sends_winner_supersedes_and_cascade(self, use_async: bool) -> None:
        _mock_auth(respx)
        conflict = _conflict_json()
        conflict_id = uuid.UUID(conflict["id"])
        winner = uuid.UUID(conflict["decision_a_id"])
        loser = uuid.UUID(conflict["decision_b_id"])
        endpoint = f"{BASE_URL}/v1/conflicts/{conflict_id}"
        patch = respx.patch(endpoint).respond(200, json={"data": conflict})
        adjudicate = respx.post(endpoint + "/adjudicate").respond(200, json={"data": conflict})
        update = ConflictStatusUpdate(status="resolved", winning_decision_id=winner, cascade=False)
        request = AdjudicateConflictRequest(
            outcome="Retain A", winning_decision_id=winner, supersedes=[loser], cascade=False
        )
        if use_async:
            async with _make_async_client() as client:
                await client.patch_conflict(conflict_id, update)
                await client.adjudicate_conflict(conflict_id, request)
        else:
            with _make_client() as sync_client:
                sync_client.patch_conflict(conflict_id, update)
                sync_client.adjudicate_conflict(conflict_id, request)
        for route in [patch, adjudicate]:
            body = json.loads(route.calls.last.request.content)
            assert body["winning_decision_id"] == str(winner)
            assert body["cascade"] is False
        assert json.loads(adjudicate.calls.last.request.content)["supersedes"] == [str(loser)]


class TestListConflicts:
    @respx.mock
    def test_list_conflicts_returns_conflicts(self) -> None:
        _mock_auth(respx)
        respx.get(f"{BASE_URL}/v1/conflicts").respond(
            200,
            json={
                "data": [_conflict_json()],
                "total": 1,
                "has_more": False,
                "limit": 25,
                "offset": 0,
            },
        )

        with _make_client() as client:
            conflicts = client.list_conflicts()

        assert len(conflicts) == 1
        assert isinstance(conflicts[0], DecisionConflict)
        assert conflicts[0].outcome_a == "monolith"


class TestHealth:
    @respx.mock
    def test_health_returns_health_response(self) -> None:
        # Health does NOT require auth — no _mock_auth call.
        respx.get(f"{BASE_URL}/health").respond(
            200,
            json={
                "data": {
                    "status": "healthy",
                    "version": "0.1.0",
                    "postgres": "connected",
                    "qdrant": "connected",
                    "uptime_seconds": 3600,
                }
            },
        )

        with _make_client() as client:
            health = client.health()

        assert isinstance(health, HealthResponse)
        assert health.status == "healthy"
        assert health.uptime_seconds == 3600

    @respx.mock
    def test_health_no_auth_header_sent(self) -> None:
        """Verify the health endpoint does not send an Authorization header."""

        def _check_no_auth(request: httpx.Request) -> httpx.Response:
            assert "Authorization" not in request.headers
            return httpx.Response(
                200,
                json={
                    "data": {
                        "status": "healthy",
                        "version": "0.1.0",
                        "postgres": "connected",
                        "uptime_seconds": 100,
                    }
                },
            )

        respx.get(f"{BASE_URL}/health").mock(side_effect=_check_no_auth)

        with _make_client() as client:
            client.health()


class TestUserAgent:
    @respx.mock
    def test_user_agent_on_all_requests(self) -> None:
        """Verify User-Agent is sent on check (POST) and recent (GET) requests."""
        _mock_auth(respx)

        captured_uas: list[str] = []

        def _capture_ua(request: httpx.Request) -> httpx.Response:
            captured_uas.append(request.headers.get("user-agent", ""))
            return httpx.Response(
                200,
                json={
                    "data": {
                        "has_precedent": False,
                        "decisions": [],
                        "conflicts": [],
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/check").mock(side_effect=_capture_ua)

        with _make_client() as client:
            client.check("test")

        assert len(captured_uas) == 1
        assert captured_uas[0] == _USER_AGENT


class TestDecisionSpec31Fields:
    @respx.mock
    def test_decision_deserializes_session_id_and_agent_context(self) -> None:
        _mock_auth(respx)
        session_id = str(uuid.uuid4())
        respx.post(f"{BASE_URL}/v1/query").respond(
            200,
            json={
                "data": [
                    {
                        **_decision_json(),
                        "session_id": session_id,
                        "agent_context": {
                            "tool": "claude-code",
                            "tool_version": "akashi-python/0.2.0",
                            "model": "claude-opus-4-6",
                        },
                    }
                ],
                "total": 1,
                "has_more": False,
                "limit": 50,
                "offset": 0,
            },
        )

        with _make_client() as client:
            resp = client.query()

        assert len(resp.decisions) == 1
        d = resp.decisions[0]
        assert str(d.session_id) == session_id
        assert d.agent_context["tool"] == "claude-code"
        assert d.agent_context["model"] == "claude-opus-4-6"


class TestErrorMapping:
    @respx.mock
    def test_401_raises_authentication_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            401,
            json={"error": {"code": "UNAUTHORIZED", "message": "bad token"}},
        )
        with _make_client() as client:
            with pytest.raises(AuthenticationError, match="bad token"):
                client.check("test")

    @respx.mock
    def test_403_raises_authorization_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            403,
            json={"error": {"code": "FORBIDDEN", "message": "no access"}},
        )
        with _make_client() as client:
            with pytest.raises(AuthorizationError, match="no access"):
                client.check("test")

    @respx.mock
    def test_404_raises_not_found_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            404,
            json={"error": {"code": "NOT_FOUND", "message": "not found"}},
        )
        with _make_client() as client:
            with pytest.raises(NotFoundError, match="not found"):
                client.check("test")

    @respx.mock
    def test_400_raises_validation_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            400,
            json={
                "error": {
                    "code": "INVALID_INPUT",
                    "message": "decision_type required",
                }
            },
        )
        with _make_client() as client:
            with pytest.raises(ValidationError, match="decision_type required"):
                client.check("test")

    @respx.mock
    def test_429_raises_rate_limit_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            429,
            json={
                "error": {
                    "code": "RATE_LIMITED",
                    "message": "too many requests",
                }
            },
        )
        with _make_client() as client:
            with pytest.raises(RateLimitError, match="too many requests"):
                client.check("test")

    @respx.mock
    def test_500_raises_server_error(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            500,
            json={"error": {"code": "INTERNAL", "message": "kaboom"}},
        )
        with _make_client() as client:
            with pytest.raises(ServerError, match="kaboom"):
                client.check("test")


class TestAuthErrorExtraction:
    @respx.mock
    def test_auth_failure_surfaces_server_message(self) -> None:
        respx.post(f"{BASE_URL}/auth/token").respond(
            401,
            json={"error": {"message": "invalid api key"}},
        )
        with _make_client() as client:
            with pytest.raises(httpx.HTTPStatusError, match="invalid api key"):
                client.check("test")

    @respx.mock
    def test_auth_failure_falls_back_without_message(self) -> None:
        respx.post(f"{BASE_URL}/auth/token").respond(401, json={})
        with _make_client() as client:
            with pytest.raises(httpx.HTTPStatusError, match="401"):
                client.check("test")


class TestMiddleware:
    @respx.mock
    def test_sync_middleware_check_then_trace(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/check").respond(
            200,
            json={
                "data": {
                    "has_precedent": False,
                    "decisions": [],
                    "conflicts": [],
                }
            },
        )
        respx.post(f"{BASE_URL}/v1/trace").respond(
            201,
            json={
                "data": {
                    "run_id": RUN_ID,
                    "decision_id": DECISION_ID,
                    "event_count": 1,
                }
            },
        )

        class MyResult:
            def to_trace(self) -> TraceRequest:
                return TraceRequest(
                    decision_type="test",
                    outcome="result",
                    confidence=0.7,
                )

        def decide(precedents: CheckResponse) -> MyResult:
            assert precedents.has_precedent is False
            return MyResult()

        with _make_client() as client:
            middleware = AkashiSyncMiddleware(client=client)
            result = middleware.wrap("test", decide)

        assert isinstance(result, MyResult)


class TestHandleResponse:
    def test_unwraps_data_envelope(self) -> None:
        resp = httpx.Response(200, json={"data": {"key": "value"}})
        result = _handle_response(resp)
        assert result == {"key": "value"}

    def test_falls_back_without_envelope(self) -> None:
        resp = httpx.Response(200, json={"decisions": []})
        result = _handle_response(resp)
        assert result == {"decisions": []}


class TestAsyncClient:
    """Verify that at least one async method works via the async client."""

    @respx.mock
    @pytest.mark.asyncio
    async def test_async_health(self) -> None:
        respx.get(f"{BASE_URL}/health").respond(
            200,
            json={
                "data": {
                    "status": "healthy",
                    "version": "0.1.0",
                    "postgres": "connected",
                    "uptime_seconds": 99,
                }
            },
        )

        async with _make_async_client() as client:
            health = await client.health()

        assert isinstance(health, HealthResponse)
        assert health.status == "healthy"

    @respx.mock
    @pytest.mark.asyncio
    async def test_async_create_run(self) -> None:
        _mock_auth(respx)
        respx.post(f"{BASE_URL}/v1/runs").respond(
            201, json={"data": _run_json()}
        )

        async with _make_async_client() as client:
            run = await client.create_run(trace_id="async-trace")

        assert isinstance(run, AgentRun)
        assert run.status == "running"

    @respx.mock
    @pytest.mark.asyncio
    async def test_async_delete_grant(self) -> None:
        _mock_auth(respx)
        grant_id = uuid.UUID(GRANT_ID)
        respx.delete(f"{BASE_URL}/v1/grants/{grant_id}").respond(204)

        async with _make_async_client() as client:
            await client.delete_grant(grant_id)

    @respx.mock
    @pytest.mark.asyncio
    async def test_async_assess(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        assessment_id = str(uuid.uuid4())
        respx.post(f"{BASE_URL}/v1/decisions/{decision_id}/assess").respond(
            201,
            json={
                "data": {
                    "id": assessment_id,
                    "decision_id": DECISION_ID,
                    "org_id": ORG_ID,
                    "assessor_agent_id": "test-agent",
                    "outcome": "correct",
                    "notes": "looks good",
                    "created_at": NOW,
                }
            },
        )

        async with _make_async_client() as client:
            resp = await client.assess(
                decision_id,
                AssessRequest(outcome=AssessOutcome.correct, notes="looks good"),
            )

        assert isinstance(resp, AssessResponse)
        assert resp.outcome == AssessOutcome.correct
        assert resp.notes == "looks good"

    @respx.mock
    @pytest.mark.asyncio
    async def test_async_list_assessments(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        respx.get(f"{BASE_URL}/v1/decisions/{decision_id}/assessments").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "summary": {"total": 1, "correct": 0, "incorrect": 0, "partially_correct": 1},
                    "assessments": [
                        {
                            "id": str(uuid.uuid4()),
                            "decision_id": DECISION_ID,
                            "org_id": ORG_ID,
                            "assessor_agent_id": "reviewer",
                            "outcome": "partially_correct",
                            "notes": "needs more context",
                            "created_at": NOW,
                        }
                    ],
                    "count": 1,
                },
            },
        )

        async with _make_async_client() as client:
            items = await client.list_assessments(decision_id)

        assert len(items) == 1
        assert isinstance(items[0], AssessResponse)
        assert items[0].outcome == AssessOutcome.partially_correct


class TestAssess:
    """Tests for assess() and list_assessments() on the sync client."""

    @respx.mock
    def test_assess_returns_assess_response(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        assessment_id = str(uuid.uuid4())
        respx.post(f"{BASE_URL}/v1/decisions/{decision_id}/assess").respond(
            201,
            json={
                "data": {
                    "id": assessment_id,
                    "decision_id": DECISION_ID,
                    "org_id": ORG_ID,
                    "assessor_agent_id": "test-agent",
                    "outcome": "correct",
                    "notes": "all tests passed",
                    "created_at": NOW,
                }
            },
        )

        with _make_client() as client:
            resp = client.assess(
                decision_id,
                AssessRequest(outcome=AssessOutcome.correct, notes="all tests passed"),
            )

        assert isinstance(resp, AssessResponse)
        assert resp.outcome == AssessOutcome.correct
        assert resp.notes == "all tests passed"
        assert resp.assessor_agent_id == "test-agent"

    @respx.mock
    def test_assess_without_notes(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        captured_body: dict = {}

        def _capture(request: httpx.Request) -> httpx.Response:
            captured_body.update(json.loads(request.content.decode()))
            return httpx.Response(
                201,
                json={
                    "data": {
                        "id": str(uuid.uuid4()),
                        "decision_id": DECISION_ID,
                        "org_id": ORG_ID,
                        "assessor_agent_id": "test-agent",
                        "outcome": "incorrect",
                        "created_at": NOW,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/decisions/{decision_id}/assess").mock(side_effect=_capture)

        with _make_client() as client:
            resp = client.assess(decision_id, AssessRequest(outcome=AssessOutcome.incorrect))

        assert resp.outcome == AssessOutcome.incorrect
        assert captured_body.get("notes") is None

    @respx.mock
    def test_list_assessments_returns_history(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        respx.get(f"{BASE_URL}/v1/decisions/{decision_id}/assessments").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "summary": {"total": 1, "correct": 0, "incorrect": 0, "partially_correct": 1},
                    "assessments": [
                        {
                            "id": str(uuid.uuid4()),
                            "decision_id": DECISION_ID,
                            "org_id": ORG_ID,
                            "assessor_agent_id": "reviewer",
                            "outcome": "partially_correct",
                            "notes": "needs more evidence",
                            "created_at": NOW,
                        },
                        {
                            "id": str(uuid.uuid4()),
                            "decision_id": DECISION_ID,
                            "org_id": ORG_ID,
                            "assessor_agent_id": "reviewer",
                            "outcome": "correct",
                            "notes": "updated verdict",
                            "created_at": NOW,
                        },
                    ],
                    "count": 2,
                },
            },
        )

        with _make_client() as client:
            items = client.list_assessments(decision_id)

        assert len(items) == 2
        assert items[0].outcome == AssessOutcome.partially_correct
        assert items[1].outcome == AssessOutcome.correct

    @respx.mock
    def test_list_assessments_empty(self) -> None:
        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        respx.get(f"{BASE_URL}/v1/decisions/{decision_id}/assessments").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "summary": {"total": 0, "correct": 0, "incorrect": 0, "partially_correct": 0},
                    "assessments": [],
                    "count": 0,
                },
            },
        )

        with _make_client() as client:
            items = client.list_assessments(decision_id)

        assert items == []


class TestDecisionTypeNormalization:
    """decision_type should be lowercased and stripped before sending (issue #254)."""

    @respx.mock
    def test_trace_normalizes_decision_type(self) -> None:
        _mock_auth(respx)
        captured_body: dict = {}

        def _capture(request: httpx.Request) -> httpx.Response:
            captured_body.update(json.loads(request.content.decode()))
            return httpx.Response(
                201,
                json={
                    "data": {
                        "run_id": RUN_ID,
                        "decision_id": DECISION_ID,
                        "event_count": 1,
                    }
                },
            )

        respx.post(f"{BASE_URL}/v1/trace").mock(side_effect=_capture)

        cases = [
            ("Architecture", "architecture"),
            ("  SECURITY  ", "security"),
            ("Trade_Off", "trade_off"),
            ("code_review", "code_review"),
        ]

        with _make_client() as client:
            for raw, want in cases:
                captured_body.clear()
                client.trace(TraceRequest(
                    decision_type=raw,
                    outcome="chose option",
                    confidence=0.8,
                ))
                got = captured_body["decision"]["decision_type"]
                assert got == want, f"expected {want!r} for input {raw!r}, got {got!r}"


class TestVerifyDecision:
    @respx.mock
    def test_verify_returns_verify_response(self) -> None:
        from akashi.types import VerifyResponse

        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        respx.get(f"{BASE_URL}/v1/verify/{decision_id}").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "status": "verified",
                    "valid": True,
                    "content_hash": "sha256:abc123",
                }
            },
        )

        with _make_client() as client:
            resp = client.verify_decision(decision_id)

        assert isinstance(resp, VerifyResponse)
        assert resp.status == "verified"
        assert resp.valid is True
        assert resp.content_hash == "sha256:abc123"


class TestGetDecisionRevisions:
    @respx.mock
    def test_revisions_returns_typed_response(self) -> None:
        from akashi.types import RevisionsResponse

        _mock_auth(respx)
        decision_id = uuid.UUID(DECISION_ID)
        d2_id = str(uuid.uuid4())
        respx.get(f"{BASE_URL}/v1/decisions/{decision_id}/revisions").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "revisions": [
                        _decision_json(),
                        _decision_json(decision_id=d2_id),
                    ],
                    "count": 2,
                }
            },
        )

        with _make_client() as client:
            resp = client.get_decision_revisions(decision_id)

        assert isinstance(resp, RevisionsResponse)
        assert resp.count == 2
        assert len(resp.revisions) == 2


class TestUpdateAgentTags:
    @respx.mock
    def test_update_tags_returns_agent(self) -> None:
        _mock_auth(respx)
        agent_data = _agent_json("tagger")
        agent_data["tags"] = ["backend", "infra"]
        respx.patch(f"{BASE_URL}/v1/agents/tagger/tags").respond(
            200,
            json={"data": agent_data},
        )

        with _make_client() as client:
            agent = client.update_agent_tags("tagger", ["backend", "infra"])

        assert isinstance(agent, Agent)
        assert agent.tags == ["backend", "infra"]


class TestSearchSemantic:
    @respx.mock
    def test_search_sends_semantic_flag(self) -> None:
        _mock_auth(respx)
        captured_body: dict = {}

        def _capture(request: httpx.Request) -> httpx.Response:
            captured_body.update(json.loads(request.content.decode()))
            return httpx.Response(
                200,
                json={
                    "data": [],
                    "total": 0,
                    "has_more": False,
                    "limit": 5,
                    "offset": 0,
                },
            )

        respx.post(f"{BASE_URL}/v1/search").mock(side_effect=_capture)

        with _make_client() as client:
            client.search("test query", semantic=True)

        assert captured_body["semantic"] is True


class TestQueryFiltersProject:
    @respx.mock
    def test_query_sends_project_not_repo(self) -> None:
        _mock_auth(respx)
        captured_body: dict = {}

        def _capture(request: httpx.Request) -> httpx.Response:
            captured_body.update(json.loads(request.content.decode()))
            return httpx.Response(
                200,
                json={
                    "data": [],
                    "total": 0,
                    "has_more": False,
                    "limit": 50,
                    "offset": 0,
                },
            )

        respx.post(f"{BASE_URL}/v1/query").mock(side_effect=_capture)

        with _make_client() as client:
            client.query(QueryFilters(project="ashita-ai/akashi"))

        assert captured_body["filters"]["project"] == "ashita-ai/akashi"
        assert "repo" not in captured_body["filters"]


class TestLineageTraceHealthAndReviewEndpoints:
    @respx.mock
    def test_lineage_and_trace_health_and_new_endpoints(self) -> None:
        from datetime import datetime, timezone

        _mock_auth(respx)
        dec_id = uuid.UUID(DECISION_ID)
        conflict_id = uuid.uuid4()
        batch_id = uuid.uuid4()
        proof_id = uuid.uuid4()

        respx.get(f"{BASE_URL}/v1/decisions/{dec_id}/lineage").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "preceded_by": {
                        "id": DECISION_ID,
                        "run_id": RUN_ID,
                        "agent_id": "agent-a",
                        "decision_type": "architecture",
                        "outcome": "old",
                        "confidence": 0.8,
                        "created_at": NOW,
                        "valid_from": NOW,
                    },
                    "cited_by": [],
                    "cited_by_has_more": True,
                }
            },
        )
        respx.get(f"{BASE_URL}/v1/trace-health").respond(
            200,
            json={
                "data": {
                    "status": "healthy",
                    "completeness": {"total_decisions": 7, "avg_completeness": 0.9},
                    "evidence": {"total_decisions": 7, "coverage_pct": 85.0},
                    "gaps": [],
                }
            },
        )
        respx.get(f"{BASE_URL}/v1/decisions/pending-assessment").respond(
            200,
            json={
                "data": {
                    "decisions": [{
                        "decision_id": DECISION_ID,
                        "run_id": RUN_ID,
                        "agent_id": "agent-a",
                        "decision_type": "architecture",
                        "outcome": "use sqlite",
                        "confidence": 0.8,
                        "created_at": NOW,
                        "valid_from": NOW,
                    }],
                    "count": 1,
                }
            },
        )
        respx.get(f"{BASE_URL}/v1/changes").respond(200, json={"data": {"decisions": []}})
        respx.post(f"{BASE_URL}/v1/conflicts/{conflict_id}/preview").respond(
            200, json={"data": {"token": "tok-1", "related": []}}
        )
        respx.get(f"{BASE_URL}/v1/resolution-batches").respond(
            200,
            json={"data": [{"id": str(batch_id), "mode": "single", "conflict_id": str(conflict_id), "active_ms": 500, "reviewed_at": NOW, "count": 1, "changed": 1}]},
        )
        respx.post(f"{BASE_URL}/v1/resolution-batches/{batch_id}/undo").respond(
            200, json={"data": {"reopened": 1, "skipped": 0}}
        )
        respx.get(f"{BASE_URL}/v1/supersedes-suggestions").respond(200, json={"data": []})
        respx.get(f"{BASE_URL}/v1/integrity/proof/{dec_id}").respond(
            200,
            json={
                "data": {
                    "decision_id": DECISION_ID,
                    "content_hash": "abc",
                    "proof_id": str(proof_id),
                    "root_hash": "root",
                    "batch_start": NOW,
                    "batch_end": NOW,
                    "proof_path": [{"hash": "sib", "position": "left"}],
                    "verified": True,
                }
            },
        )

        with _make_client() as client:
            lineage = client.get_decision_lineage(dec_id)
            assert lineage.preceded_by is not None
            assert lineage.cited_by_has_more is True

            health = client.get_trace_health()
            assert health.status == "healthy"
            assert health.completeness is not None and health.completeness.total_decisions == 7

            pending = client.list_pending_assessments(project="core", limit=5)
            assert pending.count == 1

            changes = client.get_changes(datetime(2026, 1, 1, tzinfo=timezone.utc), datetime(2026, 1, 2, tzinfo=timezone.utc))
            assert "decisions" in changes

            preview = client.preview_conflict_resolution(conflict_id, winning_decision_id=dec_id)
            assert preview.token == "tok-1"

            batches = client.list_resolution_batches()
            assert len(batches) == 1 and batches[0].id == batch_id

            undo = client.undo_resolution_batch(batch_id)
            assert undo.reopened == 1

            assert client.list_supersedes_suggestions(limit=10) == []

            proof = client.get_integrity_proof(dec_id)
            assert proof.verified is True and len(proof.proof_path) == 1
