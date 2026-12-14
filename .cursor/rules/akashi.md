---
description: "Decision tracing workflow for AI agents using Akashi"
alwaysApply: true
---

# Working with Akashi

Follow [AGENTS.md](../../AGENTS.md) for repository checks and conventions.

Use the shared [MCP workflow](../../AGENTS.md#use-akashi-while-building-akashi)
for this project. Check precedents with `akashi_check`, record each significant
choice once with `akashi_trace` and verify it with `akashi_query`. Use
`project="akashi"`. Keep credentials and private payloads out of traces.

Use `akashi_query` for history and `akashi_conflicts` for open disagreements.
Read both sides before proposing a winner, a false positive or a synthesis.
Replacing both decisions retires their settings. Record any intended settings
explicitly when tracing the new choice. See [review rules](../../docs/reviewed-resolutions.md).
