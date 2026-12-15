"""LangChain callback handler that traces agent decisions to Akashi."""

from __future__ import annotations

import json
import logging
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from inspect import isawaitable
from threading import Lock
from typing import Any
from uuid import UUID

from langchain_core.callbacks import AsyncCallbackHandler, BaseCallbackHandler

from akashi import AkashiClient, AkashiSyncClient
from akashi.types import CheckResponse, TraceRequest

logger = logging.getLogger(__name__)

_MAX_OUTCOME = 500
_MAX_REASONING = 500
_MAX_QUERY = 200


def _trunc(value: Any, max_len: int) -> str:
    s = str(value)
    return s[:max_len] if len(s) > max_len else s


def _tool_key(tool: str | None, value: Any) -> tuple[str, str] | None:
    # Preserve JSON types (True == 1 in Python) and ignore object key order.
    if not tool:
        return None
    try:
        return tool, json.dumps(value, sort_keys=True, allow_nan=False)
    except (TypeError, ValueError, RecursionError):
        return None


@dataclass
class _ToolBatch:
    waiting: dict[tuple[str, str], Any] = field(default_factory=dict)
    started: dict[UUID, Any] = field(default_factory=dict)


class _PendingTools:
    """Match sibling actions within one agent run, even across callback threads."""

    def __init__(self) -> None:
        self._runs: dict[UUID, _ToolBatch] = {}
        self._lock = Lock()

    def __contains__(self, parent: UUID) -> bool:
        with self._lock:
            return parent in self._runs

    def add(self, parent: UUID, action: Any) -> None:
        key = _tool_key(action.tool, action.tool_input)
        if key is None:
            return
        with self._lock:
            waiting = self._runs.setdefault(parent, _ToolBatch()).waiting
            # Multiple identical actions can have different reasoning.
            waiting[key] = None if key in waiting else action

    def start(self, parent: UUID | None, child: UUID, tool: str | None, value: Any) -> None:
        if parent is None:
            return
        key = _tool_key(tool, value)
        with self._lock:
            batch = self._runs.get(parent)
            if batch is not None:
                # Even an unmatched start suppresses the single-action fallback.
                batch.started[child] = batch.waiting.pop(key, None) if key else None

    def pop(self, parent: UUID | None, child: UUID) -> Any:
        if parent is None:
            return None
        with self._lock:
            batch = self._runs.get(parent)
            if batch is None:
                return None
            if child in batch.started:
                action = batch.started.pop(child)
            elif not batch.started and len(batch.waiting) == 1:
                # Older callers deliver only action and end callbacks.
                _, action = batch.waiting.popitem()
            else:
                return None
            if not batch.waiting and not batch.started:
                del self._runs[parent]
            return action

    def clear(self, parent: UUID) -> None:
        with self._lock:
            self._runs.pop(parent, None)


class AkashiCallbackHandler(BaseCallbackHandler):
    """Synchronous LangChain callback handler that traces agent decisions to Akashi.

    Hooks into three lifecycle events:

    - ``on_agent_action``: check the selected tool and input for precedents.
      An optional ``on_check`` callback receives the response.
    - ``on_tool_end``: the tool completed. Records a ``trace()`` capturing which
      tool was used, the result, and the agent's reasoning.
    - ``on_agent_finish``: the agent produced its final answer. Records a
      ``trace()`` with the output and log.

    SDK calls and ``on_check`` run inline and can add latency. Failures are
    logged at DEBUG without exception details and the chain continues.

    Usage::

        from akashi import AkashiSyncClient
        from akashi_langchain import AkashiCallbackHandler

        client = AkashiSyncClient(base_url="...", agent_id="...", api_key="...")
        handler = AkashiCallbackHandler(client, decision_type="my_agent")

        result = agent.invoke(
            {"input": "What is the capital of France?"},
            config={"callbacks": [handler]},
        )
    """

    raise_error: bool = False  # never bubble akashi errors into LangChain

    def __init__(
        self,
        client: AkashiSyncClient,
        *,
        decision_type: str = "agent_decision",
        confidence: float = 0.7,
        check_before_action: bool = True,
        trace_tool_use: bool = True,
        trace_final_answer: bool = True,
        on_check: Callable[[CheckResponse], None] | None = None,
    ) -> None:
        """
        Args:
            client: A configured ``AkashiSyncClient``.
            decision_type: Label applied to every trace. Defaults to
                ``"agent_decision"``.
            confidence: Default confidence score for traced decisions (0–1).
            check_before_action: If True, check each reported tool selection.
            on_check: Synchronous observer for each successful check. The
                handler ignores the return value and leaves the action unchanged.
            trace_tool_use: If True, record a trace after each tool call.
            trace_final_answer: If True, record a trace when the agent returns
                its final answer.
        """
        super().__init__()
        self.client = client
        self.decision_type = decision_type
        self.confidence = confidence
        self.check_before_action = check_before_action
        self.trace_tool_use = trace_tool_use
        self.trace_final_answer = trace_final_answer
        self._on_check = on_check
        self._pending = _PendingTools()

    # ------------------------------------------------------------------
    # Internal helpers
    # ------------------------------------------------------------------

    def _check(self, query: str | None) -> None:
        try:
            response = self.client.check(self.decision_type, query)
        except Exception:  # noqa: BLE001
            logger.debug("akashi check failed (non-fatal)")
            return
        if self._on_check is not None:
            try:
                self._on_check(response)
            except Exception:  # noqa: BLE001
                logger.debug("akashi on_check failed (non-fatal)")

    def _trace(self, req: TraceRequest) -> None:
        try:
            self.client.trace(req)
        except Exception:  # noqa: BLE001
            logger.debug("akashi trace failed (non-fatal)")

    # ------------------------------------------------------------------
    # LangChain callbacks
    # ------------------------------------------------------------------

    def on_agent_action(
        self,
        action: Any,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        """The agent chose a tool — check for precedents before executing it."""
        if self.trace_tool_use:
            self._pending.add(run_id, action)
        if self.check_before_action:
            query = f"tool={action.tool} input={_trunc(action.tool_input, _MAX_QUERY)}"
            self._check(query)

    def on_tool_start(
        self,
        serialized: dict[str, Any],
        input_str: str,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        inputs: dict[str, Any] | None = None,
        **kwargs: Any,
    ) -> None:
        if not self.trace_tool_use:
            return
        self._pending.start(
            parent_run_id, run_id, serialized.get("name"), inputs if inputs is not None else input_str
        )

    def on_chain_error(self, error: BaseException, *, run_id: UUID, **kwargs: Any) -> None:
        self._pending.clear(run_id)

    def on_chain_end(self, outputs: Any, *, run_id: UUID, **kwargs: Any) -> None:
        self._pending.clear(run_id)

    def on_tool_end(
        self,
        output: str,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        """Tool completed — trace the tool-use decision."""
        if not self.trace_tool_use:
            return
        action = self._pending.pop(parent_run_id, run_id)
        if action is None:
            return
        self._trace(
            TraceRequest(
                decision_type=self.decision_type,
                outcome=f"used tool '{action.tool}': {_trunc(output, _MAX_OUTCOME)}",
                reasoning=_trunc(action.log, _MAX_REASONING) if action.log else None,
                confidence=self.confidence,
                metadata={
                    "tool": action.tool,
                    "tool_input": _trunc(action.tool_input, _MAX_QUERY),
                },
            )
        )

    def on_tool_error(
        self,
        error: BaseException,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        """Clean up the pending action entry on tool failure."""
        self._pending.pop(parent_run_id, run_id)

    def on_agent_finish(
        self,
        finish: Any,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        """The agent produced its final answer — trace the decision."""
        self._pending.clear(run_id)
        if not self.trace_final_answer:
            return
        output = finish.return_values.get("output", str(finish.return_values))
        log = getattr(finish, "log", None)
        self._trace(
            TraceRequest(
                decision_type=self.decision_type,
                outcome=_trunc(output, _MAX_OUTCOME),
                reasoning=_trunc(log, _MAX_REASONING) if log else None,
                confidence=self.confidence,
            )
        )


class AsyncAkashiCallbackHandler(AsyncCallbackHandler):
    """Async variant of :class:`AkashiCallbackHandler`.

    Awaits each SDK call. An optional ``on_check`` can be synchronous or
    return an awaitable, which completes before the handler returns.
    Use with async LangChain chains::

        client = AkashiClient(base_url="...", agent_id="...", api_key="...")
        handler = AsyncAkashiCallbackHandler(client)

        result = await chain.ainvoke(
            {"input": "..."},
            config={"callbacks": [handler]},
        )
    """

    raise_error: bool = False

    def __init__(
        self,
        client: AkashiClient,
        *,
        decision_type: str = "agent_decision",
        confidence: float = 0.7,
        check_before_action: bool = True,
        trace_tool_use: bool = True,
        trace_final_answer: bool = True,
        on_check: Callable[[CheckResponse], Awaitable[None] | None] | None = None,
    ) -> None:
        super().__init__()
        self.client = client
        self.decision_type = decision_type
        self.confidence = confidence
        self.check_before_action = check_before_action
        self.trace_tool_use = trace_tool_use
        self.trace_final_answer = trace_final_answer
        self._on_check = on_check
        self._pending = _PendingTools()

    # ------------------------------------------------------------------
    # Async helpers
    # ------------------------------------------------------------------

    async def _check(self, query: str | None) -> None:
        try:
            response = await self.client.check(self.decision_type, query)
        except Exception:  # noqa: BLE001
            logger.debug("akashi check failed (non-fatal)")
            return
        if self._on_check is not None:
            try:
                result = self._on_check(response)
                if isawaitable(result):
                    await result
            except Exception:  # noqa: BLE001
                logger.debug("akashi on_check failed (non-fatal)")

    async def _trace(self, req: TraceRequest) -> None:
        try:
            await self.client.trace(req)
        except Exception:  # noqa: BLE001
            logger.debug("akashi trace failed (non-fatal)")

    # ------------------------------------------------------------------
    # LangChain async callbacks
    # ------------------------------------------------------------------

    async def on_agent_action(
        self,
        action: Any,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        if self.trace_tool_use:
            self._pending.add(run_id, action)
        if self.check_before_action:
            query = f"tool={action.tool} input={_trunc(action.tool_input, _MAX_QUERY)}"
            await self._check(query)

    async def on_tool_start(
        self,
        serialized: dict[str, Any],
        input_str: str,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        inputs: dict[str, Any] | None = None,
        **kwargs: Any,
    ) -> None:
        if not self.trace_tool_use:
            return
        self._pending.start(
            parent_run_id, run_id, serialized.get("name"), inputs if inputs is not None else input_str
        )

    async def on_chain_error(self, error: BaseException, *, run_id: UUID, **kwargs: Any) -> None:
        self._pending.clear(run_id)

    async def on_chain_end(self, outputs: Any, *, run_id: UUID, **kwargs: Any) -> None:
        self._pending.clear(run_id)

    async def on_tool_end(
        self,
        output: str,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        if not self.trace_tool_use:
            return
        action = self._pending.pop(parent_run_id, run_id)
        if action is None:
            return
        await self._trace(
            TraceRequest(
                decision_type=self.decision_type,
                outcome=f"used tool '{action.tool}': {_trunc(output, _MAX_OUTCOME)}",
                reasoning=_trunc(action.log, _MAX_REASONING) if action.log else None,
                confidence=self.confidence,
                metadata={
                    "tool": action.tool,
                    "tool_input": _trunc(action.tool_input, _MAX_QUERY),
                },
            )
        )

    async def on_tool_error(
        self,
        error: BaseException,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        self._pending.pop(parent_run_id, run_id)

    async def on_agent_finish(
        self,
        finish: Any,
        *,
        run_id: UUID,
        parent_run_id: UUID | None = None,
        **kwargs: Any,
    ) -> None:
        self._pending.clear(run_id)
        if not self.trace_final_answer:
            return
        output = finish.return_values.get("output", str(finish.return_values))
        log = getattr(finish, "log", None)
        await self._trace(
            TraceRequest(
                decision_type=self.decision_type,
                outcome=_trunc(output, _MAX_OUTCOME),
                reasoning=_trunc(log, _MAX_REASONING) if log else None,
                confidence=self.confidence,
            )
        )
