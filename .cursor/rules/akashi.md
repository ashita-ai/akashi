---
description: "Decision tracing workflow for AI agents using Akashi"
alwaysApply: true
---

# Working with Akashi

Follow [AGENTS.md](../../AGENTS.md) for repository checks and conventions.

1. Before choosing an approach, changing behavior, reviewing work, making an
   access decision or filing an issue or PR, call `akashi_check`. Describe the
   decision in natural language and inspect relevant precedents and conflicts.
2. After deciding, call `akashi_trace` with the outcome, reasoning, confidence
   from 0 to 1 and project. Cite any precedents that influenced the choice.
   Record review conclusions and significant trade-offs once per decision.

Skip tracing for exploration, questions, formatting and typo fixes. Keep
credentials and private payloads out of traces.

Use `akashi_query` for history and `akashi_conflicts` for open disagreements.
Read both sides before proposing a winner, a false positive or a synthesis.
Replacing both decisions retires their settings. Record any intended settings
explicitly when tracing the new choice. See [review rules](../../docs/reviewed-resolutions.md).
