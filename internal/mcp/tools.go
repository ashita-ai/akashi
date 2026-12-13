package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/projectsuggest"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/pendingassess"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/service/tracehealth"
	"github.com/ashita-ai/akashi/internal/storage"
)

func (s *Server) registerTools() {
	// akashi_check — look up precedents and active conflicts before deciding.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_check",
			mcplib.WithDescription(`Check the black box for decision precedents before making a new one.

WHEN TO USE: Before architecture, design, trade-off, or security decisions —
choices where contradicting a prior decision would cause real damage.

DO NOT CALL for mechanical changes (formatting, typo fixes, renaming,
test updates), pure implementation of an already-decided approach, or
reading/exploring code. The IDE hook gate handles edit permissions
automatically — you do not need to call this tool just to unlock edits.

Pass a natural language query describing what you're about to decide,
and optionally narrow by decision_type. If the audit trail shows
precedents, factor them into your reasoning. If conflicts exist, resolve them.

WHAT YOU GET BACK:
- has_precedent: whether any relevant prior decisions exist
- decisions: the most relevant prior decisions (up to limit)
- conflicts: any active conflicts in this decision area
- prior_resolutions: resolved conflicts for this decision type that had a
  declared winner. Each entry shows winning_outcome (the approach that
  prevailed), winning_agent, losing_outcome (the approach that was rejected),
  and winning_decision_id. Use winning_decision_id as precedent_ref in
  akashi_trace to build explicitly on the validated approach. This is the
  mechanism that prevents agents from resurrecting losing approaches after
  a conflict has been formally resolved.
- supersedes_suggestions: latent supersedes_id links the detector inferred
  for the returned decisions — typically same-agent same-ticket refinements
  where supersedes_id was not set on the newer trace. Each entry names a
  superseding_id (one of the returned decisions) and a probable
  superseded_id predecessor. To CONFIRM, re-trace the superseding decision
  with supersedes_id set to the suggested superseded_id; the server records
  the confirmed link and retires the suggestion atomically. To DISMISS,
  take no action — the retention loop prunes stale suggestions.
- precedent_ref_hint: UUID to copy into akashi_trace's precedent_ref field

decision_type is optional. When omitted the search spans all types —
useful when you're not sure how past decisions were categorized.
prior_resolutions are only returned when decision_type is specified.

EXAMPLE: Before choosing a caching strategy, call akashi_check with
query="caching strategy for session data" to find relevant precedents
regardless of whether they were tagged "architecture" or "trade_off".`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("query",
				mcplib.Description("Natural language description of the decision you're about to make. Drives semantic search. If omitted, returns recent decisions filtered by decision_type."),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Optional: narrow results to a specific category (e.g. architecture, security, trade_off). Case-insensitive. Omit to search across all types."),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Optional: only check decisions from a specific agent"),
			),
			mcplib.WithString("project",
				mcplib.Description("Optional: filter by project name (e.g. \"akashi\", \"my-langchain-app\"). Auto-detected from the working directory when omitted. Pass \"*\" to disable filtering and see decisions across all projects."),
			),
			mcplib.WithString("cwd",
				mcplib.Description(`Absolute path to your current git working directory. Used as a fallback when MCP roots are unavailable — the server runs git there to determine the canonical project name.`),
			),
			mcplib.WithString("repo_url",
				mcplib.Description(`Git remote URL (e.g. "git@github.com:org/repo.git"). Used as a fallback when cwd is also unavailable. Parsed server-side to extract the canonical project name.`),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum number of precedents to return"),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(5),
			),
			mcplib.WithString("format",
				mcplib.Description(`Response format: "concise" (default) returns summary + action_needed + compact decisions. "full" returns complete decision objects.`),
			),
		),
		s.handleCheck,
	)

	// akashi_trace — record a decision to the black box.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_trace",
			mcplib.WithDescription(`Record a decision to the black box so there is proof of why it was made.

IMPORTANT: Call akashi_check FIRST to look for existing precedents before
recording. Tracing without checking risks contradicting prior decisions
and duplicating work that was already done.

WHEN TO USE: After you make any non-trivial decision — choosing a model,
selecting an approach, picking a data source, resolving an ambiguity,
or committing to a course of action.

THREE REQUIRED FIELDS — everything else is optional:
- decision_type: A short category (see enum for standard types)
- outcome: What you decided, stated as a fact ("chose gpt-4o for summarization")
- confidence: How certain you are (0.0-1.0). Use this calibration guide:
    0.3-0.4 = educated guess, limited information, could easily be wrong
    0.5-0.6 = reasonable choice but real uncertainty remains
    0.7      = solid decision with good supporting evidence
    0.8      = strong conviction, have considered alternatives carefully
    0.9+     = near-certain, would be surprised if this is wrong
  Most decisions should land between 0.4 and 0.8. If you find yourself
  always above 0.8, you are probably not being honest about uncertainty.

OPTIONAL FIELDS (each improves completeness score and future usefulness):
- reasoning: Your chain of thought. Why this choice over alternatives?
  More detail = higher completeness score. Aim for >100 characters.
- alternatives: JSON array of options you considered and rejected.
  Format: [{"label":"option description","rejection_reason":"why not chosen"}]
  Include 2-3 alternatives with substantive rejection reasons (>20 chars each).
  This is the single biggest driver of completeness after reasoning.
- evidence: JSON array of supporting facts.
  Format: [{"source_type":"tool_output","content":"test suite passed with 0 failures"},
           {"source_type":"document","content":"ADR-007 requires event sourcing","source_uri":"adrs/007.md"},
           {"source_type":"metrics","content":"NER benchmark","metrics":{"accuracy":0.93,"f1":0.87}}]
  source_type values: document, api_response, agent_output, user_input, search_result,
                      tool_output, memory, database_query, metrics
  For source_type "metrics", include a "metrics" object with numeric key-value pairs.
  The "content" field is optional for metrics (used as a human-readable summary).
  Include at least 2 pieces of evidence to maximize completeness.
- project: The project or app this belongs to (e.g. "akashi", "my-langchain-app").
  Enables project-scoped queries. Auto-detected from working directory if omitted.
- precedent_ref: Copy the value of precedent_ref_hint from akashi_check's response.
  Wires the attribution graph so the audit trail shows how decisions evolved.
- precedent_reason: When setting precedent_ref, briefly explain WHY the prior decision
  applies. This makes the attribution chain self-documenting for future agents.

EXAMPLE: After choosing a caching strategy, record decision_type="architecture",
outcome="chose Redis with 5min TTL for session cache", confidence=0.7,
reasoning="Redis handles our expected QPS, TTL prevents stale reads. Memcached lacks native clustering in our stack. In-memory cache won't share across instances.",
task="session infrastructure redesign",
project="my-service",
precedent_ref="<paste precedent_ref_hint from akashi_check here, if applicable>",
precedent_reason="extends ADR-003 shared-nothing mandate to session storage layer",
alternatives='[{"label":"in-memory cache","rejection_reason":"not shared across instances, would require sticky sessions"},{"label":"Memcached","rejection_reason":"no native clustering in our stack, adds operational overhead"}]',
evidence='[{"source_type":"tool_output","content":"load test showed 8k req/s with Redis, 2k with DB"},{"source_type":"document","content":"ADR-003 mandates shared-nothing architecture"}]'

TRACE AFTER: completing a review, choosing an approach, creating issues/PRs,
finishing a task with choices, making security or access judgments.
SKIP: formatting, typo fixes, running tests, reading code, asking questions.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("agent_id",
				mcplib.Description(`Your role in this task — "reviewer", "coder", "planner", "security-auditor", or similar. Describes what you're doing, not who you authenticate as. Defaults to your authenticated identity if omitted.`),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Category of decision. Common types: architecture, security, code_review, investigation, planning, assessment, trade_off, feature_scope, deployment, error_handling, model_selection, data_source. Any string is accepted. Stored lowercase."),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description("What you decided, stated as a fact. Be specific: 'chose Redis with 5min TTL' not 'picked a cache'"),
				mcplib.Required(),
			),
			mcplib.WithNumber("confidence",
				mcplib.Description("How certain you are (0.0-1.0). Required; missing or null values are rejected so stored confidence reflects the caller's actual claim."),
				mcplib.Min(0),
				mcplib.Max(1),
				mcplib.Required(),
			),
			mcplib.WithString("reasoning",
				mcplib.Description("Your chain of thought. Why this choice? What trade-offs did you consider?"),
			),
			mcplib.WithString("model",
				mcplib.Description(`The model powering you (e.g. "claude-opus-4-6", "gpt-4o"). Helps distinguish decisions by capability tier.`),
			),
			mcplib.WithString("task",
				mcplib.Description(`What you're working on (e.g. "codebase review", "implement rate limiting"). Groups related decisions.`),
			),
			mcplib.WithString("project",
				mcplib.Description(`The repository or project name (e.g. "akashi", "my-langchain-app"). Auto-detected from the git remote when omitted — prefer omitting unless you know the exact canonical name. Do NOT use workspace directory names. If the server rejects your value with "unknown project", retry with cwd or repo_url instead of guessing again.`),
			),
			mcplib.WithString("cwd",
				mcplib.Description(`Absolute path to your current git working directory. When provided, the server runs "git -C <cwd> remote get-url origin" to determine the canonical project name — more reliable than self-reporting the project string. Use this when MCP roots aren't configured, or when a trace has been rejected as "unknown project".`),
			),
			mcplib.WithString("repo_url",
				mcplib.Description(`The git remote URL of the repository (e.g. "git@github.com:org/repo.git" or "https://github.com/org/repo"). The server parses this to extract the canonical project name. Useful when you know the remote URL but can't supply a local path (e.g. running outside a working copy).`),
			),
			mcplib.WithString("git_branch",
				mcplib.Description(`The git branch you're working on (e.g. "main", "feature/add-caching"). Auto-detected from the working directory when omitted. Used for branch-aware conflict suppression — parallel operations on different branches won't generate spurious conflicts.`),
			),
			mcplib.WithString("idempotency_key",
				mcplib.Description("Optional key for retry safety. Same key + same payload replays the original response. Same key + different payload returns an error. Use a UUID or deterministic identifier per logical operation."),
			),
			mcplib.WithString("evidence",
				mcplib.Description(`JSON array of supporting facts. Each item: {"source_type":"<type>","content":"<text>","source_uri":"<optional>","relevance_score":<0-1 optional>}. source_type values: document, api_response, agent_output, user_input, search_result, tool_output, memory, database_query.`),
			),
			mcplib.WithString("evidence_files",
				mcplib.Description(`Comma-separated file paths referenced in this decision. Each path becomes an evidence record (source_type="document"). Much easier than constructing evidence JSON. Example: "internal/server/handlers.go,adrs/007.md"`),
			),
			mcplib.WithString("evidence_snippets",
				mcplib.Description(`Observations separated by "|||". Each snippet becomes an evidence record (source_type="tool_output"). Use for test output, error messages, benchmark numbers, or any factual observation. Example: "test suite passed with 0 failures|||latency p99 dropped from 120ms to 45ms"`),
			),
			mcplib.WithString("evidence_urls",
				mcplib.Description(`Comma-separated URLs referenced in this decision. Each URL becomes an evidence record (source_type="document"). Example: "https://docs.example.com/api,https://github.com/org/repo/issues/42"`),
			),
			mcplib.WithString("alternatives",
				mcplib.Description(`JSON array of options you considered and rejected. Each item: {"label":"<description of option>","rejection_reason":"<why you didn't choose it>"}. Providing alternatives improves completeness scoring and helps future agents understand your reasoning. Example: [{"label":"Use Redis for caching","rejection_reason":"adds operational overhead for our traffic levels"},{"label":"In-memory cache","rejection_reason":"not shared across instances"}]`),
			),
			mcplib.WithString("bindings",
				mcplib.Description(`JSON array of named parameters this decision SETS, and the values it sets them to. Each item: {"parameter":"<name>","value":"<value>"}. Use it when your decision fixes a specific knob — a config key, flag, threshold, version, file path, or setting — not for prose summaries. Two decisions that bind the same parameter to different values are detected as a conflict exactly, by lookup rather than by a language model, so this is the highest-signal field you can supply. Values are compared literally: "5m" and "300s" count as different. Example: [{"parameter":"qdrant.create_field_index_on_startup","value":"false"},{"parameter":"cache.ttl","value":"5m"}]`),
			),
			mcplib.WithString("precedent_ref",
				mcplib.Description("UUID of the prior decision this one directly builds on. Copy the value from akashi_check's precedent_ref_hint field. Wires the attribution graph so the audit trail shows how decisions evolved over time. Omit if there is no clear antecedent."),
			),
			mcplib.WithString("precedent_reason",
				mcplib.Description("Brief explanation of why the cited precedent_ref applies to this decision. Helps future agents understand the reasoning lineage without re-reading both decisions. Example: \"extends the first_detected_at fix to also handle rescored decisions\". Omit if precedent_ref is not set."),
			),
			mcplib.WithString("supersedes_id",
				mcplib.Description("UUID of a prior decision that this one explicitly replaces. The superseded decision will be invalidated (valid_to set) and its open conflicts auto-resolved. Use this when your decision reverses or replaces a prior one, rather than just building on it. Omit for new decisions or refinements."),
			),
		),
		s.handleTrace,
	)

	// akashi_query — structured or semantic query over the decision audit trail.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_query",
			mcplib.WithDescription(`Query the decision audit trail with structured filters or free-text search.

WHEN TO USE: When you need to explore or filter past decisions —
either by exact criteria (agent, type, confidence) or by natural language.

TWO MODES:
- With "query": semantic/text search — finds decisions by meaning, not exact match.
  Use this when you don't know exact field values: "caching decisions", "rate limit choices".
- Without "query": structured filter — exact match on the fields you provide.
  Use this when you know exactly what you want: all architecture decisions by agent-7
  with confidence >= 0.8.

Results always sorted by recency. Use limit + offset for pagination.
The "task" field is returned for each decision when set (e.g. "codebase review",
"CI pipeline fix"). Use semantic search with the task name as query to find
all decisions from a specific work session.

EXAMPLES:
- Semantic: query="how did we handle rate limiting?"
- By task: query="dashboard redesign" (finds decisions grouped under that task)
- Structured: decision_type="architecture", confidence_min=0.8, agent_id="planner"
- Recent activity: no filters, limit=20 (returns newest decisions)`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("query",
				mcplib.Description("Natural language search query. When provided, performs semantic/text search and ignores structured filters except confidence_min and project. When omitted, uses structured filter mode."),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Filter by decision type (any string, e.g. architecture, security, code_review). Case-insensitive. Ignored when query is provided."),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Filter by agent ID — whose decisions to look at. Ignored when query is provided."),
			),
			mcplib.WithString("outcome",
				mcplib.Description("Filter by exact outcome text. Ignored when query is provided."),
			),
			mcplib.WithNumber("confidence_min",
				mcplib.Description("Minimum confidence threshold (0.0-1.0). Use 0.7+ for reliable decisions. Applied in both modes."),
				mcplib.Min(0),
				mcplib.Max(1),
			),
			mcplib.WithString("session_id",
				mcplib.Description("Filter by session UUID. Ignored when query is provided."),
			),
			mcplib.WithString("tool",
				mcplib.Description("Filter by tool name (e.g. 'claude-code', 'cursor'). Ignored when query is provided."),
			),
			mcplib.WithString("model",
				mcplib.Description("Filter by model name (e.g. 'claude-opus-4-6'). Ignored when query is provided."),
			),
			mcplib.WithString("project",
				mcplib.Description("Filter by project name (e.g. \"akashi\", \"my-langchain-app\"). Auto-detected from the working directory when omitted. Pass \"*\" to query across all projects. Applied in both modes."),
			),
			mcplib.WithString("cwd",
				mcplib.Description(`Absolute path to your current git working directory. Used as a fallback when MCP roots are unavailable — the server runs git there to determine the canonical project name.`),
			),
			mcplib.WithString("repo_url",
				mcplib.Description(`Git remote URL (e.g. "git@github.com:org/repo.git"). Used as a fallback when cwd is also unavailable. Parsed server-side to extract the canonical project name.`),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum results to return"),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(10),
			),
			mcplib.WithNumber("offset",
				mcplib.Description("Number of results to skip for pagination. Only applies in structured filter mode."),
				mcplib.Min(0),
				mcplib.DefaultNumber(0),
			),
			mcplib.WithString("format",
				mcplib.Description(`Response format: "concise" (default) returns compact decisions. "full" returns complete decision objects.`),
			),
		),
		s.handleQuery,
	)

	// akashi_stats — aggregate statistics about the decision trail.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_stats",
			mcplib.WithDescription(`Get aggregate statistics about the decision audit trail.

WHEN TO USE: To understand the overall health and usage of the decision
trail at a glance. Returns trace health metrics (completeness, evidence
coverage, conflict summary), agent count, decision quality statistics,
and the rolling 30-day false_positive_rate (false positive rate for conflict
detection).

The false_positive_rate field shows resolved/false_positive counts and the
ratio false_positive/(resolved+false_positive). An elevated rate signals
LLM validator drift.

Useful at the start of a session for situational awareness, or when
reporting on the state of decision tracking.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
		),
		s.handleStats,
	)

	// akashi_conflicts — list and filter conflicts.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_conflicts",
			mcplib.WithDescription(`List detected conflicts between decisions.

WHEN TO USE: When you want to see what contradictions or disagreements
exist in the decision trail. Useful for understanding where agents
disagree and what needs resolution.

Returns conflict groups filtered by type, agent, status, severity, or category.
Defaults to groups with open conflicts; pass status="all" to see everything.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("decision_type",
				mcplib.Description("Filter by decision type"),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Filter by agent involved in the conflict"),
			),
			mcplib.WithString("status",
				mcplib.Description("Filter by status: open (default), resolved, false_positive, or all."),
			),
			mcplib.WithString("severity",
				mcplib.Description("Filter by severity: critical, high, medium, low"),
			),
			mcplib.WithString("category",
				mcplib.Description("Filter by category: factual, assessment, strategic, temporal"),
			),
			mcplib.WithString("project",
				mcplib.Description("Filter by project name. Auto-detected from the working directory when omitted. Pass \"*\" to disable filtering and see conflicts across all projects."),
			),
			mcplib.WithString("cwd",
				mcplib.Description(`Absolute path to your current git working directory. Used as a fallback when MCP roots are unavailable — the server runs git there to determine the canonical project name.`),
			),
			mcplib.WithString("repo_url",
				mcplib.Description(`Git remote URL (e.g. "git@github.com:org/repo.git"). Used as a fallback when cwd is also unavailable. Parsed server-side to extract the canonical project name.`),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum results to return"),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(10),
			),
			mcplib.WithString("format",
				mcplib.Description(`Response format: "concise" (default) returns compact conflicts. "full" returns complete conflict objects.`),
			),
		),
		s.handleConflicts,
	)

	// akashi_assess — record explicit outcome feedback for a prior decision.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_assess",
			mcplib.WithDescription(`Record explicit outcome feedback for a prior decision.

WHEN TO USE: After you observe whether a prior decision turned out to be
correct — e.g., the build passed, the approach worked, the prediction was
right. Call this to close the learning loop.

Use the decision_id from the original akashi_trace response, or from
the id field of a decision returned by akashi_check. You can only assess decisions within
your org. Each call appends a new row — re-assessing creates a revision
record rather than overwriting, preserving the full assessment history.

EXAMPLE: A coder agent implemented a planner's architecture decision.
After testing, the coder calls akashi_assess to mark it correct:
  decision_id="<uuid>", outcome="correct", notes="All tests pass, no regressions"`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("decision_id",
				mcplib.Description("UUID of the decision being assessed"),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description(`Assessment verdict: "correct", "incorrect", or "partially_correct"`),
				mcplib.Required(),
			),
			mcplib.WithString("notes",
				mcplib.Description("Optional free-text explanation of the assessment outcome"),
			),
		),
		s.handleAssess,
	)

	// akashi_resolve — resolve or mark a conflict as false positive.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_resolve",
			mcplib.WithDescription(`Resolve a conflict or mark it as a false positive.

WHEN TO USE: When you or the user decides the outcome of a conflict detected
by akashi. For example, after reviewing two contradictory decisions, you can
declare one the winner or mark the conflict as a false positive if the
detector was wrong.

Use the conflict id from akashi_check or akashi_conflicts results. The id
can be either a scored_conflict ID or a conflict_group ID — both work.
When a group ID is provided, all open conflicts in the group are resolved
with the same status and resolution note.

You must provide a status: "resolved" (with a winner) or "false_positive"
(the detector was wrong — automatically labels the conflict for ground truth
tracking so the detector can be improved).

When status is "resolved" and winning_decision_id is provided, the system
will also cascade-resolve other open conflicts in the same group whose
outcome embeddings align with the winner (cosine similarity >= 0.80).

EXAMPLE: After a user says "go with approach A", call akashi_resolve with
  conflict_id="<uuid>", status="resolved",
  winning_decision_id="<uuid of decision A>",
  resolution_note="User chose approach A because ..."`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("conflict_id",
				mcplib.Description("UUID of the conflict or conflict group to resolve"),
				mcplib.Required(),
			),
			mcplib.WithString("status",
				mcplib.Description(`New status: "resolved" or "false_positive"`),
				mcplib.Required(),
			),
			mcplib.WithString("winning_decision_id",
				mcplib.Description("UUID of the winning decision. Only valid when status is \"resolved\". Must be one of the two decisions in the conflict."),
			),
			mcplib.WithString("false_positive_label",
				mcplib.Description(`Optional label when status is "false_positive": "unrelated_false_positive" (default) or "related_not_contradicting"`),
			),
			mcplib.WithString("resolution_note",
				mcplib.Description("Optional explanation of why the conflict was resolved this way"),
			),
		),
		s.handleResolve,
	)

	// akashi_reconcile — synthesize a new decision that retires both conflict sides.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_reconcile",
			mcplib.WithDescription(`Resolve a conflict with a synthesis decision that retires both original decisions.

Use this when neither side should win outright. The tool records a
decision_type="reconciliation" trace, resolves the conflict, writes supersedes
edges for both sides, and invalidates both original decisions in one transaction.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("conflict_id",
				mcplib.Description("UUID of the scored conflict to reconcile"),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description("The synthesized decision that replaces both conflict sides"),
				mcplib.Required(),
			),
			mcplib.WithString("reasoning",
				mcplib.Description("Optional explanation for the synthesis"),
			),
		),
		s.handleReconcile,
	)

	// akashi_pending_assessments — surface decisions past their assessment window
	// that have no recorded assessment from any source (issue #716).
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_pending_assessments",
			mcplib.WithDescription(`Find prior decisions that are past their outcome-assessment window
and still have no recorded assessment from any source.

WHEN TO USE: Call at session start (or when picking up a previous thread of
work) to discover prior decisions you should evaluate via akashi_assess.
Closing the assessment loop is what makes confidence calibration meaningful
across agents — without it, "I'm 85% confident" never gets compared to
ground truth.

WHAT YOU GET BACK: a list of decisions older than the configured per-type
window (default: 7 days for architecture/security/design/trade_off, 30 days
for planning). Decisions auto-assessed by supersession, conflict resolution,
or precedent-citation threshold are NOT returned — any-source assessment
counts as already-assessed.

DEFAULT SCOPE: decisions YOU traced (caller's agent_id). Pass agent_id="*"
to see all decisions you have access to.

NEXT STEP: for each returned decision_id, observe whether the choice held
up in practice, then call akashi_assess with outcome of "correct",
"partially_correct", or "incorrect" and a short notes field describing
what you observed.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("agent_id",
				mcplib.Description(`Optional. Defaults to the caller's agent_id. Pass "*" to see all decisions the caller can access (subject to per-org grant filtering).`),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Optional: narrow to a single decision_type (e.g. architecture, security). Returns empty if the type has no configured window."),
			),
			mcplib.WithString("project",
				mcplib.Description(`Optional project filter. Auto-detected from MCP roots/cwd/repo_url if omitted; pass "*" to disable.`),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Absolute path to your current git working directory; used for project auto-detection."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Git remote URL; used for project auto-detection when cwd is unavailable."),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum decisions to return. Defaults to the server's configured prompt limit."),
				mcplib.Min(1),
				mcplib.Max(100),
			),
		),
		s.handlePendingAssessments,
	)
}

// resolveProjectFilter returns the project filter to apply to a read operation.
//
// Priority:
//  1. Explicit "project" param — always wins.
//  2. project == "*" — opt-out wildcard, disables filtering (returns nil).
//  3. No explicit project — auto-detect from MCP roots (git remote > directory name).
//  4. Roots unavailable or detection fails — no filter (nil).
//
// This makes queries naturally project-scoped without requiring agents to know
// the project name. Agents can pass project="*" for intentional cross-project queries.
func (s *Server) resolveProjectFilter(ctx context.Context, request mcplib.CallToolRequest) *string {
	explicit := request.GetString("project", "")
	if explicit == "*" {
		return nil // cross-project opt-out
	}
	if explicit != "" {
		// Resolve alias: the agent may have passed a workspace name.
		orgID := ctxutil.OrgIDFromContext(ctx)
		if canonical, err := s.db.ResolveProjectAlias(ctx, orgID, explicit); err == nil && canonical != "" {
			return &canonical
		}
		return &explicit
	}
	// Auto-detect: MCP roots first (server-initiated), then client-provided
	// cwd (server runs git only when local git probing is enabled), then
	// repo_url (server parses the URL). All three are server-verified — none
	// trusts a raw project string from the agent.
	if s.allowLocalGit {
		if roots := s.requestRoots(ctx); len(roots) > 0 {
			if project := s.localInferProjectFromRootsWithGit(ctx, roots); project != "" {
				return &project
			}
		}
		if cwd := request.GetString("cwd", ""); cwd != "" {
			if project := s.localGitRepoName(ctx, cwd); project != "" {
				return &project
			}
		}
	}
	if repoURL := request.GetString("repo_url", ""); repoURL != "" {
		if project := parseRepoNameFromURL(repoURL); project != "" {
			return &project
		}
	}
	return nil
}

func (s *Server) handleCheck(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}

	// Notify the IDE hook gate that this agent called akashi_check.
	if s.onCheck != nil {
		s.onCheck(claims.AgentID)
	}

	// decision_type is optional — normalize if provided.
	decisionType := strings.ToLower(strings.TrimSpace(request.GetString("decision_type", "")))
	query := request.GetString("query", "")
	agentID := request.GetString("agent_id", "")
	limit := request.GetInt("limit", 5)

	checkInput := decisions.CheckInput{
		DecisionType: decisionType,
		Query:        query,
		AgentID:      agentID,
		Limit:        limit,
	}
	if project := s.resolveProjectFilter(ctx, request); project != nil {
		checkInput.Project = *project
	}

	resp, err := s.decisionSvc.Check(ctx, orgID, checkInput)
	if err != nil {
		return errorResult(fmt.Sprintf("check failed: %v", err)), nil
	}

	// Apply access filtering (same as HTTP handlers).
	if claims != nil {
		resp.Decisions, err = authz.FilterDecisions(ctx, s.db, claims, resp.Decisions, s.grantCache)
		if err != nil {
			return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
		}
		resp.Conflicts, err = authz.FilterConflicts(ctx, s.db, claims, resp.Conflicts, s.grantCache)
		if err != nil {
			return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
		}
		resp.HasPrecedent = len(resp.Decisions) > 0
	}

	// Populate consensus scores, outcome signals, and assessment summaries for decisions.
	if len(resp.Decisions) > 0 {
		ids := make([]uuid.UUID, len(resp.Decisions))
		for i := range resp.Decisions {
			ids[i] = resp.Decisions[i].ID
		}
		if consensusMap, cErr := s.decisionSvc.ConsensusScoresBatch(ctx, ids, orgID); cErr == nil {
			for i := range resp.Decisions {
				if scores, ok := consensusMap[resp.Decisions[i].ID]; ok {
					resp.Decisions[i].AgreementCount = scores[0]
					resp.Decisions[i].ConflictCount = scores[1]
				}
			}
		}
		if signalsMap, sErr := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID); sErr == nil {
			for i := range resp.Decisions {
				if sig, ok := signalsMap[resp.Decisions[i].ID]; ok {
					resp.Decisions[i].SupersessionVelocityHours = sig.SupersessionVelocityHours
					resp.Decisions[i].PrecedentCitationCount = sig.PrecedentCitationCount
					resp.Decisions[i].ConflictFate = sig.ConflictFate
				}
			}
		}
		// Assessment summaries: explicit correctness feedback. Non-fatal on error.
		if assessments, aErr := s.db.GetAssessmentSummaryBatch(ctx, orgID, ids); aErr == nil {
			for i := range resp.Decisions {
				if sum, ok := assessments[resp.Decisions[i].ID]; ok {
					cp := sum
					resp.Decisions[i].AssessmentSummary = &cp
				}
			}
		}
	}

	format := request.GetString("format", "concise")
	if format == "full" {
		resultData, _ := json.MarshalIndent(resp, "", "  ")
		return &mcplib.CallToolResult{
			Content: []mcplib.Content{
				mcplib.TextContent{Type: "text", Text: string(resultData)},
			},
		}, nil
	}

	// Concise format: summary + action_needed + compact representations.
	// Build agreement count lookup for consensus note generation.
	agreementCounts := make(map[[16]byte]int, len(resp.Decisions))
	for _, d := range resp.Decisions {
		agreementCounts[[16]byte(d.ID)] = d.AgreementCount
	}

	compactDecs := make([]map[string]any, len(resp.Decisions))
	for i, d := range resp.Decisions {
		compactDecs[i] = compactDecision(d)
	}
	compactConfs := make([]map[string]any, len(resp.Conflicts))
	for i, c := range resp.Conflicts {
		note := buildConsensusNote(c, agreementCounts)
		compactConfs[i] = compactConflict(c, note)
	}
	compactResolutions := make([]map[string]any, len(resp.PriorResolutions))
	for i, r := range resp.PriorResolutions {
		compactResolutions[i] = compactResolution(r)
	}
	compactSuggestions := make([]map[string]any, len(resp.SupersedesSuggestions))
	for i, sug := range resp.SupersedesSuggestions {
		entry := map[string]any{
			"superseding_id": sug.SupersedingID.String(),
			"superseded_id":  sug.SupersededID.String(),
			"suggested_by":   sug.SuggestedBy,
		}
		if sug.Confidence != nil {
			entry["confidence"] = *sug.Confidence
		}
		if sug.Reason != "" {
			entry["reason"] = sug.Reason
		}
		compactSuggestions[i] = entry
	}

	summary := generateCheckSummary(resp.Decisions, resp.Conflicts)
	if resp.ConflictsUnavailable {
		summary += " ⚠ Conflict data unavailable due to a transient error — treat conflict list as incomplete."
	}
	if len(resp.PriorResolutions) > 0 {
		summary += fmt.Sprintf(" %d prior conflict(s) for this decision type were formally resolved; winning approach(es) listed in prior_resolutions.", len(resp.PriorResolutions))
	}
	if len(resp.SupersedesSuggestions) > 0 {
		summary += fmt.Sprintf(" %d supersedes_id suggestion(s) — re-trace with supersedes_id set to confirm, or ignore to dismiss.", len(resp.SupersedesSuggestions))
	}

	result := map[string]any{
		"has_precedent":          resp.HasPrecedent,
		"summary":                summary,
		"action_needed":          actionNeeded(resp.Conflicts) || resp.ConflictsUnavailable,
		"relevant_count":         len(resp.Decisions),
		"decisions":              compactDecs,
		"conflicts":              compactConfs,
		"prior_resolutions":      compactResolutions,
		"supersedes_suggestions": compactSuggestions,
	}

	if resp.ConflictsUnavailable {
		result["conflicts_unavailable"] = true
	}

	// precedent_ref_hint: the UUID of the best candidate for precedent_ref in the
	// subsequent akashi_trace call. Emitted as a bare UUID so agents can copy it
	// directly without parsing. Only shown when decisions are returned and the caller
	// has write access. We pick the least-cited decision to spread attribution.
	if len(resp.Decisions) > 0 && claims != nil && model.RoleAtLeast(claims.Role, model.RoleAgent) {
		for _, d := range resp.Decisions {
			if d.PrecedentCitationCount < 5 {
				result["precedent_ref_hint"] = d.ID.String()
				break
			}
		}
	}

	resultData, _ := json.MarshalIndent(result, "", "  ")

	// Cache whether the check returned results so handleTrace can nudge the
	// agent to cite precedents. Both handlers share the same MCP session.
	if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
		if sid := session.SessionID(); sid != "" {
			s.checkCache.Store(sid, len(resp.Decisions) > 0)
		}
	}

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

// parseTraceConfidence extracts the "confidence" argument from an MCP trace
// request with strict typing: it rejects missing, null, unparseable,
// wrong-type, NaN/Inf, and out-of-range values rather than silently
// defaulting them.
//
// This replaces request.GetFloat("confidence", 0.4), whose default behaviour
// collapsed every parse failure — missing key, unparseable string, wrong
// type — onto the same valid-looking 0.4 value. That made roughly 26 of 40
// recently sampled traces store synthetic 0.4 confidence, indistinguishable
// from a caller's explicit 0.4 choice, and corrupted every downstream
// confidence aggregate (avg_confidence, calibration buckets, the
// over/under-confident percentages in akashi_stats).
//
// See ashita-ai/akashi#713.
func parseTraceConfidence(request mcplib.CallToolRequest) (float32, error) {
	raw, ok := request.GetArguments()["confidence"]
	if !ok || raw == nil {
		return 0, fmt.Errorf("confidence is required (must be a number between 0 and 1)")
	}
	var f float64
	switch v := raw.(type) {
	case float64:
		f = v
	case float32:
		f = float64(v)
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, fmt.Errorf("confidence is not a valid number: %v", v)
		}
		f = parsed
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, fmt.Errorf("confidence is not a valid number: %q", v)
		}
		f = parsed
	default:
		return 0, fmt.Errorf("confidence must be a number, got %T", raw)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("confidence must be a finite number between 0 and 1")
	}
	if f < 0 || f > 1 {
		return 0, fmt.Errorf("confidence must be between 0 and 1, got %g", f)
	}
	return float32(f), nil
}

// parsedTraceArgs holds validated, parsed arguments for handleTrace.
type parsedTraceArgs struct {
	agentID         string
	originalAgentID string
	agentIDEnriched bool
	decisionType    string
	outcome         string
	confidence      float32
	reasoning       string
	reasoningPtr    *string
	evidence        []model.TraceEvidence
	alternatives    []model.TraceAlternative
	bindings        []model.TraceBinding
	precedentRef    *uuid.UUID
	precedentReason *string
	supersedesID    *uuid.UUID
	idemKey         string
	task            string
	parseWarnings   []string
}

func (s *Server) handleTrace(ctx context.Context, request mcplib.CallToolRequest) (toolResult *mcplib.CallToolResult, err error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}
	if !model.RoleAtLeast(claims.Role, model.RoleAgent) {
		return errorResult("insufficient permissions: agent role or higher required"), nil
	}

	// Notify the IDE hook gate of every trace outcome — success clears any
	// "last trace failed" marker, failure sets it. The post-commit hook
	// reads this to warn when an agent committed after a rejected trace.
	// Use the JWT-claimed identity (pre-enrichment) to match how the IDE
	// hook script scopes its own per-agent state.
	defer func() {
		if s.onTraceComplete == nil || claims.AgentID == "" {
			return
		}
		if toolResult != nil && toolResult.IsError {
			s.onTraceComplete(claims.AgentID, true, firstTextContent(toolResult))
		} else if toolResult != nil {
			s.onTraceComplete(claims.AgentID, false, "")
		}
	}()

	args, errRes := s.parseTraceArgs(ctx, claims, request)
	if errRes != nil {
		return errRes, nil
	}

	// Verify the agent exists within the org, auto-registering if the caller
	// is admin+ and the agent is new (reduces friction for first-time traces).
	autoRegAudit := &storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: claims.AgentID,
		ActorRole:    string(claims.Role),
		Endpoint:     "mcp/akashi_trace",
	}
	if _, err := s.decisionSvc.ResolveOrCreateAgent(ctx, orgID, args.agentID, claims.Role, autoRegAudit); err != nil {
		return errorResult(err.Error()), nil
	}

	sessionID, agentContext, errRes := s.buildTraceContext(ctx, orgID, claims, request, args)
	if errRes != nil {
		return errRes, nil
	}

	replay, idemOwned, errRes := s.beginTraceIdempotency(ctx, orgID, args, agentContext)
	if errRes != nil {
		return errRes, nil
	}
	if replay != nil {
		return replay, nil
	}

	// Build audit metadata so the trace includes an atomic audit record.
	// This closes issue #63: MCP traces previously had no audit trail.
	auditMeta := &ctxutil.AuditMeta{
		RequestID:    uuid.New().String(),
		OrgID:        orgID,
		ActorAgentID: claims.AgentID,
		ActorRole:    string(claims.Role),
		HTTPMethod:   "MCP",
		Endpoint:     "akashi_trace",
	}

	result, err := s.decisionSvc.Trace(ctx, orgID, decisions.TraceInput{
		AgentID:         args.agentID,
		SessionID:       sessionID,
		AgentContext:    agentContext,
		APIKeyID:        claims.APIKeyID,
		AuditMeta:       auditMeta,
		PrecedentRef:    args.precedentRef,
		PrecedentReason: args.precedentReason,
		SupersedesID:    args.supersedesID,
		Decision: model.TraceDecision{
			DecisionType: args.decisionType,
			Outcome:      args.outcome,
			Confidence:   args.confidence,
			Reasoning:    args.reasoningPtr,
			Alternatives: args.alternatives,
			Bindings:     args.bindings,
			Evidence:     args.evidence,
		},
	})
	if err != nil {
		if idemOwned {
			_ = s.db.ClearInProgressIdempotency(ctx, orgID, args.agentID, "MCP:akashi_trace", args.idemKey)
		}
		// Surface a structured message for completeness-gate rejections (#715)
		// so the agent can fix the trace and retry rather than guessing at why
		// the server refused it.
		if rej := decisions.AsCompletenessRejection(err); rej != nil {
			return errorResult(fmt.Sprintf(
				"decision rejected by completeness gate: score %.2f for decision_type=%q is below the configured minimum of %.2f — add reasoning, alternatives with rejection reasons, evidence, or a precedent_ref before retrying",
				rej.Score, rej.DecisionType, rej.Threshold,
			)), nil
		}
		return errorResult(fmt.Sprintf("failed to record decision: %v", err)), nil
	}

	resultData := s.formatTraceResponse(ctx, args, agentContext, result)
	if idemOwned {
		s.completeTraceIdempotency(ctx, orgID, args.agentID, args.idemKey, resultData)
	}

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

// parseTraceArgs extracts and validates all tool arguments for akashi_trace.
func (s *Server) parseTraceArgs(ctx context.Context, claims *auth.Claims, request mcplib.CallToolRequest) (parsedTraceArgs, *mcplib.CallToolResult) {
	var args parsedTraceArgs

	// Normalize decision_type for validation and hash computation. The service
	// layer performs canonical normalization, but we normalize here too so the
	// idempotency hash matches regardless of casing.
	args.decisionType = strings.ToLower(strings.TrimSpace(request.GetString("decision_type", "")))
	args.outcome = request.GetString("outcome", "")
	args.reasoning = request.GetString("reasoning", "")
	args.idemKey = request.GetString("idempotency_key", "")
	args.task = request.GetString("task", "")

	confidence, confErr := parseTraceConfidence(request)
	if confErr != nil {
		return args, errorResult(confErr.Error())
	}
	args.confidence = confidence

	// Default agent_id to the caller's authenticated identity.
	args.agentID = request.GetString("agent_id", "")
	if args.agentID == "" {
		args.agentID = claims.AgentID
	}

	// Enrich generic agent IDs (e.g., "admin" from JWT) with the MCP tool
	// name so decisions are attributable to the actual client, not the JWT
	// default. The original ID is preserved in agent_context for auditability.
	if toolName := mcpToolName(ctx); toolName != "" {
		args.originalAgentID = args.agentID
		args.agentID, args.agentIDEnriched = deriveAgentID(args.agentID, toolName)
	}

	if args.decisionType == "" || args.outcome == "" {
		return args, errorResult("decision_type and outcome are required")
	}
	if err := model.ValidateAgentID(args.agentID); err != nil {
		return args, errorResult(fmt.Sprintf("invalid agent_id: %v", err))
	}
	if len(args.decisionType) > model.MaxDecisionTypeLen {
		return args, errorResult(fmt.Sprintf("decision_type exceeds maximum length of %d characters", model.MaxDecisionTypeLen))
	}
	if len(args.outcome) > model.MaxOutcomeLen {
		return args, errorResult(fmt.Sprintf("outcome exceeds maximum length of %d bytes", model.MaxOutcomeLen))
	}
	if len(args.reasoning) > model.MaxReasoningLen {
		return args, errorResult(fmt.Sprintf("reasoning exceeds maximum length of %d bytes", model.MaxReasoningLen))
	}

	// Non-admin callers can only trace for their own agent_id.
	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) && args.agentID != claims.AgentID {
		return args, errorResult("agents can only record decisions for their own agent_id")
	}

	if args.reasoning != "" {
		r := args.reasoning
		args.reasoningPtr = &r
	}

	// Parse evidence JSON + convenience parameters.
	if errRes := s.parseTraceEvidence(request, &args); errRes != nil {
		return args, errRes
	}

	// Parse alternatives JSON if provided. Malformed JSON produces a warning
	// rather than failing the trace, so the caller sees what was dropped.
	if alt := request.GetString("alternatives", ""); alt != "" {
		if parseErr := json.Unmarshal([]byte(alt), &args.alternatives); parseErr != nil {
			s.logger.Warn("akashi_trace: ignoring unparseable alternatives JSON",
				"error", parseErr, "agent_id", args.agentID)
			args.alternatives = nil
			args.parseWarnings = append(args.parseWarnings,
				fmt.Sprintf("ignored malformed alternatives JSON (expected JSON array of {label, rejection_reason}): %v", parseErr))
		}
	}

	// Parse bindings. Malformed bindings are rejected rather than silently dropped.
	if raw := request.GetString("bindings", ""); raw != "" {
		if parseErr := json.Unmarshal([]byte(raw), &args.bindings); parseErr != nil {
			return args, mcplib.NewToolResultError(fmt.Sprintf(
				"bindings must be a JSON array of {\"parameter\":..., \"value\":...} objects: %v", parseErr))
		}
	}

	// Parse precedent_ref, precedent_reason, and supersedes_id.
	if errRes := s.parseTraceLinkage(request, &args); errRes != nil {
		return args, errRes
	}

	return args, nil
}

// parseTraceEvidence parses evidence JSON and convenience parameters, validates
// source_uris, and enforces MaxEvidenceCount.
func (s *Server) parseTraceEvidence(request mcplib.CallToolRequest, args *parsedTraceArgs) *mcplib.CallToolResult {
	if ev := request.GetString("evidence", ""); ev != "" {
		if parseErr := json.Unmarshal([]byte(ev), &args.evidence); parseErr != nil {
			s.logger.Warn("akashi_trace: ignoring unparseable evidence JSON",
				"error", parseErr, "agent_id", args.agentID)
			args.evidence = nil
			args.parseWarnings = append(args.parseWarnings,
				fmt.Sprintf("ignored malformed evidence JSON (expected JSON array of {source_type, content}): %v", parseErr))
		}
	}

	for i, ev := range args.evidence {
		if ev.SourceURI != nil {
			if err := model.ValidateSourceURI(*ev.SourceURI); err != nil {
				return errorResult(fmt.Sprintf("evidence[%d].source_uri: %v", i, err))
			}
		}
	}

	convEvidence := parseConvenienceEvidence(
		request.GetString("evidence_files", ""),
		request.GetString("evidence_snippets", ""),
		request.GetString("evidence_urls", ""),
	)
	args.evidence = append(args.evidence, convEvidence...)
	if len(args.evidence) > model.MaxEvidenceCount {
		args.evidence = args.evidence[:model.MaxEvidenceCount]
	}
	return nil
}

// parseTraceLinkage parses precedent_ref, precedent_reason, and supersedes_id.
func (s *Server) parseTraceLinkage(request mcplib.CallToolRequest, args *parsedTraceArgs) *mcplib.CallToolResult {
	if pr := request.GetString("precedent_ref", ""); pr != "" {
		if id, parseErr := uuid.Parse(pr); parseErr == nil {
			args.precedentRef = &id
		} else {
			s.logger.Warn("akashi_trace: ignoring invalid precedent_ref UUID",
				"value", pr, "error", parseErr, "agent_id", args.agentID)
			args.parseWarnings = append(args.parseWarnings,
				fmt.Sprintf("ignored invalid precedent_ref UUID %q: %v", pr, parseErr))
		}
	}

	if pr := request.GetString("precedent_reason", ""); pr != "" && args.precedentRef != nil {
		reason := truncateRunes(pr, model.MaxPrecedentReasonLen)
		args.precedentReason = &reason
	}

	if sid := request.GetString("supersedes_id", ""); sid != "" {
		id, parseErr := uuid.Parse(sid)
		if parseErr != nil {
			return errorResult(fmt.Sprintf("supersedes_id is not a valid UUID: %s", sid))
		}
		if id == uuid.Nil {
			return errorResult("supersedes_id must be a valid non-nil UUID")
		}
		args.supersedesID = &id
	}
	if args.supersedesID != nil && args.precedentRef != nil && *args.supersedesID == *args.precedentRef {
		return errorResult("supersedes_id and precedent_ref cannot reference the same decision")
	}
	return nil
}

// truncateRunes truncates s to at most maxRunes Unicode code points without
// splitting multi-byte UTF-8 characters.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// buildTraceContext assembles the server/client namespaced agent_context and
// resolves/validates the canonical project name.
func (s *Server) buildTraceContext(ctx context.Context, orgID uuid.UUID, claims *auth.Claims, request mcplib.CallToolRequest, args parsedTraceArgs) (*uuid.UUID, map[string]any, *mcplib.CallToolResult) {
	var sessionID *uuid.UUID
	serverCtx := map[string]any{}
	clientCtx := map[string]any{}

	if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
		if sid, parseErr := uuid.Parse(session.SessionID()); parseErr == nil {
			sessionID = &sid
		}
		if clientInfoSession, ok := session.(mcpserver.SessionWithClientInfo); ok {
			info := clientInfoSession.GetClientInfo()
			if info.Name != "" {
				serverCtx["tool"] = info.Name
			}
			if info.Version != "" {
				serverCtx["tool_version"] = info.Version
			}
		}
	}

	// Request MCP roots (cached per session, best-effort).
	if roots := s.requestRoots(ctx); len(roots) > 0 {
		if uris := rootURIs(roots); len(uris) > 0 {
			serverCtx["roots"] = uris
		}
		if project := s.localInferProjectFromRootsWithGit(ctx, roots); project != "" {
			serverCtx["project"] = project
		}
		if branch := s.localGitBranchFromRoots(ctx, roots); branch != "" {
			serverCtx["git_branch"] = branch
		}
	}

	// Fallback inference when MCP roots didn't yield a project.
	if _, hasProject := serverCtx["project"]; !hasProject {
		if cwd := request.GetString("cwd", ""); cwd != "" {
			if project := s.localGitRepoName(ctx, cwd); project != "" {
				serverCtx["project"] = project
			}
			if _, hasBranch := serverCtx["git_branch"]; !hasBranch {
				if branch := s.localGitBranch(ctx, cwd); branch != "" {
					serverCtx["git_branch"] = branch
				}
			}
		}
	}
	if _, hasProject := serverCtx["project"]; !hasProject {
		if repoURL := request.GetString("repo_url", ""); repoURL != "" {
			if project := parseRepoNameFromURL(repoURL); project != "" {
				serverCtx["project"] = project
			}
		}
	}

	if args.agentIDEnriched {
		serverCtx["original_agent_id"] = args.originalAgentID
	}

	if claims.APIKeyID != nil {
		key, keyErr := s.db.GetAPIKeyByID(ctx, orgID, *claims.APIKeyID)
		if keyErr == nil && key.Prefix != "" {
			serverCtx["api_key_prefix"] = key.Prefix
		}
	}

	// Self-reported context from tool parameters.
	if m := request.GetString("model", ""); m != "" {
		clientCtx["model"] = m
	}
	if args.task != "" {
		clientCtx["task"] = args.task
	}
	if r := request.GetString("project", ""); r != "" {
		clientCtx["project"] = r
	}
	if gb := request.GetString("git_branch", ""); gb != "" {
		clientCtx["git_branch"] = gb
	}

	// Server-inferred model from MCP tool name (fallback when client omitted model).
	if _, hasClientModel := clientCtx["model"]; !hasClientModel {
		if toolName, _ := serverCtx["tool"].(string); toolName != "" {
			if inferred := inferModelFromToolName(toolName); inferred != "" {
				serverCtx["model"] = inferred
			}
		}
	}

	// Operator from JWT claims: use the agent's display name if distinct from agent_id.
	if agent, agentErr := s.db.GetAgentByAgentID(ctx, orgID, claims.AgentID); agentErr == nil && agent.Name != "" && agent.Name != agent.AgentID {
		clientCtx["operator"] = agent.Name
	}

	if errRes := s.resolveTraceProject(ctx, orgID, serverCtx, clientCtx); errRes != nil {
		return nil, nil, errRes
	}

	agentContext := map[string]any{}
	if len(serverCtx) > 0 {
		agentContext["server"] = serverCtx
	}
	if len(clientCtx) > 0 {
		agentContext["client"] = clientCtx
	}
	return sessionID, agentContext, nil
}

// resolveTraceProject normalizes the project across server inference, alias
// resolution, and org project validation.
func (s *Server) resolveTraceProject(ctx context.Context, orgID uuid.UUID, serverCtx, clientCtx map[string]any) *mcplib.CallToolResult {
	serverProject, _ := serverCtx["project"].(string)
	clientProject, _ := clientCtx["project"].(string)

	if serverProject != "" && clientProject != "" && serverProject != clientProject {
		s.logger.Info("project normalized from server inference",
			"original", clientProject,
			"canonical", serverProject,
		)
		clientCtx["project_submitted"] = clientProject
		clientCtx["project"] = serverProject
		s.maybeAutoCreateProjectAlias(ctx, orgID, clientProject, serverProject)
	} else if clientProject != "" && serverProject == "" {
		if errRes := s.resolveOrValidateClientProject(ctx, orgID, clientProject, clientCtx); errRes != nil {
			return errRes
		}
	}

	// Reject traces with no project when the org already has projects.
	finalProject, _ := clientCtx["project"].(string)
	if finalProject == "" {
		finalProject, _ = serverCtx["project"].(string)
	}
	if finalProject == "" {
		hasProjects, hpErr := s.db.HasAnyProjects(ctx, orgID)
		if hpErr != nil {
			s.logger.Error("has-any-projects check failed", "error", hpErr)
			return errorResult(fmt.Sprintf("project validation failed: %v", hpErr))
		}
		if hasProjects {
			return errorResult(
				"project is required: pass project, cwd, or repo_url on the trace call, " +
					"or configure MCP roots so the server can detect the project from git",
			)
		}
	}
	return nil
}

// maybeAutoCreateProjectAlias creates an alias→canonical link when server
// inference overrides a client-submitted workspace name, guarding against chains.
func (s *Server) maybeAutoCreateProjectAlias(ctx context.Context, orgID uuid.UUID, alias, canonical string) {
	canonicalIsAlias := false
	if existing, err := s.db.ResolveProjectAlias(ctx, orgID, canonical); err == nil && existing != "" {
		canonicalIsAlias = true
	}
	aliasIsTarget := false
	if isTarget, err := s.db.IsAliasTarget(ctx, orgID, alias); err == nil && isTarget {
		aliasIsTarget = true
	}
	switch {
	case canonicalIsAlias:
		s.logger.Debug("skipping alias creation: canonical is itself an alias",
			"alias", alias, "canonical", canonical)
	case aliasIsTarget:
		s.logger.Debug("skipping alias creation: alias name is already a canonical target",
			"alias", alias, "canonical", canonical)
	default:
		if err := s.db.CreateProjectAlias(ctx, orgID, alias, canonical, "system:auto-alias"); err != nil {
			s.logger.Warn("failed to auto-create project alias (non-fatal)",
				"alias", alias, "canonical", canonical, "error", err)
		} else {
			s.logger.Info("auto-created project alias",
				"alias", alias, "canonical", canonical)
		}
	}
}

// resolveOrValidateClientProject resolves a client-submitted project via alias
// lookup or validates it against existing org projects when no server inference
// is available.
func (s *Server) resolveOrValidateClientProject(ctx context.Context, orgID uuid.UUID, clientProject string, clientCtx map[string]any) *mcplib.CallToolResult {
	canonical, aliasErr := s.db.ResolveProjectAlias(ctx, orgID, clientProject)
	if aliasErr == nil && canonical != "" {
		s.logger.Info("project normalized from alias",
			"original", clientProject,
			"canonical", canonical,
		)
		clientCtx["project_submitted"] = clientProject
		clientCtx["project"] = canonical
		return nil
	}

	known, existsErr := s.db.ProjectExists(ctx, orgID, clientProject)
	if existsErr != nil {
		s.logger.Error("project existence check failed",
			"project", clientProject, "error", existsErr)
		return errorResult(fmt.Sprintf("project validation failed: %v", existsErr))
	}
	if known {
		return nil
	}

	hasProjects, hpErr := s.db.HasAnyProjects(ctx, orgID)
	if hpErr != nil {
		s.logger.Error("has-any-projects check failed", "error", hpErr)
		return errorResult(fmt.Sprintf("project validation failed: %v", hpErr))
	}
	if !hasProjects {
		s.logger.Info("accepting unverified project for new org",
			"project", clientProject, "org_id", orgID)
		return nil
	}

	var suffix string
	if distinct, kerr := s.db.DistinctProjects(ctx, orgID); kerr == nil {
		suffix = projectsuggest.FormatRejectionSuffix(clientProject, distinct)
	} else {
		s.logger.Warn("distinct projects lookup failed (suggestions suppressed)", "error", kerr)
	}
	return errorResult(fmt.Sprintf(
		"unknown project %q: no server-side git verification available and no alias mapping exists. "+
			"Retry this call with cwd set to your current git working directory "+
			"(the server will run git there to find the canonical name), "+
			"or with repo_url set to the repo's git remote URL. "+
			"If neither is available, ensure MCP roots are configured or ask an admin to create a project alias.%s",
		clientProject, suffix,
	))
}

// beginTraceIdempotency checks or reserves the optional idempotency_key.
func (s *Server) beginTraceIdempotency(ctx context.Context, orgID uuid.UUID, args parsedTraceArgs, agentContext map[string]any) (*mcplib.CallToolResult, bool, *mcplib.CallToolResult) {
	if args.idemKey == "" {
		return nil, false, nil
	}
	payloadHash, hashErr := mcpTraceHash(mcpTraceHashInput{
		AgentID:         args.agentID,
		DecisionType:    args.decisionType,
		Outcome:         args.outcome,
		Confidence:      args.confidence,
		Reasoning:       args.reasoning,
		Evidence:        args.evidence,
		Alternatives:    args.alternatives,
		Bindings:        args.bindings,
		PrecedentRef:    args.precedentRef,
		PrecedentReason: args.precedentReason,
		SupersedesID:    args.supersedesID,
		Project:         extractAgentContextString(agentContext, "project"),
		Task:            args.task,
		Model:           extractAgentContextString(agentContext, "model"),
		GitBranch:       extractAgentContextString(agentContext, "git_branch"),
	})
	if hashErr != nil {
		return nil, false, errorResult(fmt.Sprintf("failed to hash trace payload: %v", hashErr))
	}
	lookup, beginErr := s.db.BeginIdempotency(ctx, orgID, args.agentID, "MCP:akashi_trace", args.idemKey, payloadHash)
	switch {
	case beginErr == nil && lookup.Completed:
		return &mcplib.CallToolResult{
			Content: []mcplib.Content{
				mcplib.TextContent{Type: "text", Text: string(lookup.ResponseData)},
			},
		}, false, nil
	case beginErr == nil:
		return nil, true, nil
	case errors.Is(beginErr, storage.ErrIdempotencyPayloadMismatch):
		return nil, false, errorResult("idempotency key reused with different payload")
	case errors.Is(beginErr, storage.ErrIdempotencyInProgress):
		return nil, false, errorResult("request with this idempotency key is already in progress")
	default:
		return nil, false, errorResult(fmt.Sprintf("idempotency lookup failed: %v", beginErr))
	}
}

func extractAgentContextString(agentContext map[string]any, key string) string {
	for _, ns := range []string{"client", "server"} {
		if sub, ok := agentContext[ns].(map[string]any); ok {
			if v, ok := sub[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

// formatTraceResponse constructs the JSON response payload for a recorded trace.
func (s *Server) formatTraceResponse(ctx context.Context, args parsedTraceArgs, agentContext map[string]any, result decisions.TraceResult) []byte {
	effectiveType := result.Decision.DecisionType
	if effectiveType == "" {
		effectiveType = args.decisionType
	}

	// Keep reported completeness_score consistent with the exact score stored in DB.
	completenessScore := quality.Score(model.TraceDecision{
		DecisionType: effectiveType,
		Outcome:      args.outcome,
		Confidence:   args.confidence,
		Reasoning:    args.reasoningPtr,
		Alternatives: args.alternatives,
		Bindings:     args.bindings,
		Evidence:     args.evidence,
	}, args.precedentRef != nil)

	// Precedent nudge: when the agent called akashi_check, got results, but
	// didn't cite any precedent, flag the missed opportunity and add a tip
	// without mutating completeness_score out of sync with the database.
	checkHadResults := false
	if args.precedentRef == nil {
		if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
			if sid := session.SessionID(); sid != "" {
				checkHadResults = s.checkCache.HadResults(sid)
			}
		}
	}

	hasModel := extractAgentContextString(agentContext, "model") != ""
	missing := computeMissingFields(
		effectiveType, args.outcome, args.confidence, args.reasoningPtr,
		args.alternatives, args.evidence, args.precedentRef != nil,
		hasModel, args.task != "", s.standardTypes, s.completenessProfiles,
	)
	if checkHadResults {
		missing = append(missing, "akashi_check returned relevant precedents but you didn't cite any — pass precedent_ref to build the attribution graph")
	}

	responseMap := map[string]any{
		"run_id":             result.RunID,
		"decision_id":        result.DecisionID,
		"status":             "recorded",
		"completeness_score": fmt.Sprintf("%.0f%%", completenessScore*100),
	}
	if effectiveType != args.decisionType {
		responseMap["decision_type_normalized"] = effectiveType
		responseMap["original_decision_type"] = args.decisionType
	}
	if len(missing) > 0 {
		responseMap["completeness_tips"] = missing
	}

	warnings := model.HighConfidenceWarnings(args.confidence, len(args.evidence), s.highConfidenceWarnThreshold)
	if len(result.Warnings) > 0 {
		warnings = append(warnings, result.Warnings...)
	}
	if len(args.parseWarnings) > 0 {
		warnings = append(warnings, args.parseWarnings...)
	}
	if len(warnings) > 0 {
		responseMap["warnings"] = warnings
	}
	if checkHadResults {
		responseMap["precedent_ref_missed"] = true
	}

	reasoningLen := len(strings.TrimSpace(args.reasoning))
	confAdj := quality.AdjustConfidence(args.confidence, len(args.evidence), len(args.alternatives), reasoningLen)
	if confAdj.WasAdjusted {
		responseMap["confidence_adjusted"] = true
		responseMap["original_confidence"] = fmt.Sprintf("%.2f", confAdj.Original)
		responseMap["stored_confidence"] = fmt.Sprintf("%.2f", confAdj.Adjusted)
		responseMap["confidence_reasons"] = confAdj.Reasons
	}

	resultData, _ := json.Marshal(responseMap)
	return resultData
}

func (s *Server) completeTraceIdempotency(ctx context.Context, orgID uuid.UUID, agentID, idemKey string, resultData []byte) {
	if compErr := s.db.CompleteIdempotency(ctx, orgID, agentID, "MCP:akashi_trace", idemKey, 200, json.RawMessage(resultData)); compErr != nil {
		s.logger.Error("failed to finalize MCP trace idempotency record — clearing key to unblock retries",
			"error", compErr, "idempotency_key", idemKey, "agent_id", agentID)
		// Clear the stuck key so retries don't get ErrIdempotencyInProgress
		// for the duration of the abandoned TTL (#73).
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if clearErr := s.db.ClearInProgressIdempotency(clearCtx, orgID, agentID, "MCP:akashi_trace", idemKey); clearErr != nil {
			s.logger.Error("failed to clear stuck MCP idempotency key",
				"error", clearErr, "idempotency_key", idemKey)
		}
		clearCancel()
	}
}

func pctGain(gain float32) int {
	return int(math.Round(float64(gain) * 100))
}

// computeMissingFields returns actionable tips for improving trace completeness.
// Each tip tells the agent exactly what to add next time, with exact percentage
// gains derived from package quality so tips can never drift from Score().
// Tips are profile-aware: decision types that don't expect alternatives or
// evidence won't get tips for those factors.
// hasModel is true when the model field is either explicitly provided or
// successfully inferred from session metadata / HTTP headers; tips are only
// surfaced when neither source produced a value.
func computeMissingFields(decisionType, outcome string, confidence float32, reasoning *string, alternatives []model.TraceAlternative, evidence []model.TraceEvidence, hasPrecedentRef, hasModel, hasTask bool, standardTypes map[string]bool, completenessProfiles map[string]quality.CompletenessProfile) []string {
	profile := quality.ProfileFor(decisionType, completenessProfiles)
	var tips []string

	// Reasoning: uniform across all decision types (up to 0.30).
	reasoningText := ""
	if reasoning != nil {
		reasoningText = *reasoning
	}
	if gain := quality.ReasoningGain(reasoningText); gain > 0 {
		if len(strings.TrimSpace(reasoningText)) <= 20 {
			tips = append(tips, fmt.Sprintf("Add reasoning (>100 chars) explaining why you chose this over alternatives (+%d%%)", pctGain(quality.ReasoningMaxGain())))
		} else {
			tips = append(tips, fmt.Sprintf("Expand reasoning to >100 chars for full credit (+%d%%)", pctGain(gain)))
		}
	}

	// Alternatives with substantive rejection reasons (up to 0.20).
	// Only suggest when the profile expects alternatives.
	if profile.AlternativesExpected {
		substantive := quality.CountSubstantiveRejections(alternatives)
		if gain := quality.AlternativesGain(substantive, 3); gain > 0 {
			tips = append(tips, fmt.Sprintf("Add %d more rejected alternatives with rejection_reason >20 chars (+%d%%)", 3-substantive, pctGain(gain)))
		}
	}

	// Evidence (up to 0.15). Only suggest when the profile expects evidence.
	if profile.MinEvidence > 0 {
		if gain := quality.EvidenceGain(len(evidence), 2); gain > 0 {
			if len(evidence) == 0 {
				tips = append(tips, fmt.Sprintf("Add evidence for +%d%%: use evidence_snippets=\"fact one|||fact two\" or evidence_files=\"path/to/file\" — much easier than constructing JSON", pctGain(gain)))
			} else {
				tips = append(tips, fmt.Sprintf("Add 1 more evidence item for +%d%%: use evidence_snippets or evidence_files to attach a second item", pctGain(gain)))
			}
		}
	}

	// Confidence calibration nudge (up to 0.15).
	if gain := quality.ConfidenceGain(confidence); gain > 0 {
		tips = append(tips, fmt.Sprintf("Confidence is at an extreme — values between 0.4 and 0.8 are more informative (+%d%%)", pctGain(gain)))
	}

	// Profile-specific confidence penalty warning.
	if len(evidence) == 0 && confidence > profile.MaxConfidenceNoEvidence {
		tips = append(tips, fmt.Sprintf("Confidence %.2f exceeds max %.2f for %s without evidence — add evidence or lower confidence to avoid penalty",
			confidence, profile.MaxConfidenceNoEvidence, decisionType))
	}

	// Suggest standard type when the input is close to one (typo, delimiter variant).
	// No scoring penalty for custom types — this is purely informational.
	if !standardTypes[decisionType] {
		if suggestion := quality.SuggestStandardType(decisionType, standardTypes, 3); suggestion != "" {
			tips = append(tips, fmt.Sprintf("Did you mean %q? Your type %q is close to a standard type", suggestion, decisionType))
		}
	}

	// Precedent reference (0.10).
	if gain := quality.PrecedentGain(hasPrecedentRef); gain > 0 {
		tips = append(tips, fmt.Sprintf("Set precedent_ref to the precedent_ref_hint from akashi_check to build the attribution graph (+%d%%)", pctGain(gain)))
	}

	// Model attribution (not scored, but critical for analysis).
	if !hasModel {
		tips = append(tips, `Pass "model" (e.g. "claude-opus-4-6") so decisions can be correlated by model capability tier`)
	}

	// Substantive and concise outcome (0.10).
	if gain := quality.OutcomeGain(outcome); gain > 0 {
		if len(strings.TrimSpace(outcome)) <= 20 {
			tips = append(tips, fmt.Sprintf("Make outcome more specific (>20 chars) for +%d%%", pctGain(gain)))
		} else {
			tips = append(tips, fmt.Sprintf("Make outcome more concise (21-300 chars) for +%d%%", pctGain(gain)))
		}
	}

	// Task label: not a scoring factor, but useful for grouping related decisions.
	if !hasTask {
		tips = append(tips, "Add task (e.g. \"codebase review\", \"CI pipeline fix\") to group related decisions from this work session")
	}

	return tips
}

// parseConvenienceEvidence converts the convenience evidence parameters
// (evidence_files, evidence_snippets, evidence_urls) into TraceEvidence
// records. These are appended to any evidence parsed from the raw JSON
// parameter, lowering the barrier to providing evidence.
func parseConvenienceEvidence(files, snippets, urls string) []model.TraceEvidence {
	var result []model.TraceEvidence

	if files != "" {
		for _, raw := range strings.Split(files, ",") {
			path := strings.TrimSpace(raw)
			if path == "" {
				continue
			}
			result = append(result, model.TraceEvidence{
				SourceType: string(model.SourceDocument),
				SourceURI:  &path,
				Content:    "Referenced file: " + path,
			})
		}
	}

	if snippets != "" {
		for _, raw := range strings.Split(snippets, "|||") {
			snippet := strings.TrimSpace(raw)
			if snippet == "" {
				continue
			}
			result = append(result, model.TraceEvidence{
				SourceType: string(model.SourceToolOutput),
				Content:    snippet,
			})
		}
	}

	if urls != "" {
		for _, raw := range strings.Split(urls, ",") {
			u := strings.TrimSpace(raw)
			if u == "" {
				continue
			}
			if err := model.ValidateSourceURI(u); err != nil {
				// Skip invalid URLs silently — same lenient approach as
				// evidence JSON parse failures.
				continue
			}
			result = append(result, model.TraceEvidence{
				SourceType: string(model.SourceDocument),
				SourceURI:  &u,
				Content:    u,
			})
		}
	}

	return result
}

// knownToolModels maps MCP client tool names (lowercase) to model families.
// Only includes tools that exclusively use a single vendor's models, so the
// inference is defensible. Agents should still provide the exact model string
// via the "model" parameter for full precision — this is a best-effort fallback
// that prevents NULL when the agent forgets.
var knownToolModels = map[string]string{
	"claude-code":    "claude",
	"claude-desktop": "claude",
}

// genericAgentIDs are agent IDs that represent the JWT default or system
// accounts rather than a meaningful agent identity. When a trace arrives with
// one of these IDs and the MCP session carries a tool name, we derive a
// richer agent_id so that decisions are attributable to the actual tool.
var genericAgentIDs = map[string]bool{
	"admin":  true,
	"system": true,
}

// deriveAgentID enriches a generic agent_id (e.g., "admin" from JWT defaults)
// with the MCP tool name extracted from the session. Returns the original
// agent_id unchanged when it is not generic or when no tool name is available.
//
// The derived format is "{tool}" (e.g., "claude-code"). The session prefix is
// intentionally omitted to keep agent cardinality manageable — one agent per
// tool, not one per session.
func deriveAgentID(agentID, toolName string) (derived string, wasEnriched bool) {
	if !genericAgentIDs[agentID] {
		return agentID, false
	}
	toolName = strings.ToLower(strings.TrimSpace(toolName))
	if toolName == "" {
		return agentID, false
	}
	// Sanitize tool name to valid agent_id characters (a-z, 0-9, -, _, .).
	var b strings.Builder
	for i := 0; i < len(toolName); i++ {
		c := toolName[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else if c == ' ' {
			b.WriteByte('-')
		}
		// Drop other characters silently.
	}
	derived = b.String()
	if derived == "" || model.ValidateAgentID(derived) != nil {
		return agentID, false
	}
	return derived, true
}

// mcpToolName extracts the MCP client tool name from the session context.
// Returns "" when no session or client info is available.
func mcpToolName(ctx context.Context) string {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session == nil {
		return ""
	}
	if cis, ok := session.(mcpserver.SessionWithClientInfo); ok {
		return cis.GetClientInfo().Name
	}
	return ""
}

// inferModelFromToolName returns a model family identifier for well-known MCP
// tools that are tied to a single model vendor. Returns "" when the tool name
// is unknown or ambiguous (e.g., "cursor" can use any model).
func inferModelFromToolName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if m, ok := knownToolModels[lower]; ok {
		return m
	}
	return ""
}

// mcpTraceHashInput contains all payload fields hashed for MCP trace idempotency.
type mcpTraceHashInput struct {
	AgentID         string
	DecisionType    string
	Outcome         string
	Confidence      float32
	Reasoning       string
	Evidence        []model.TraceEvidence
	Alternatives    []model.TraceAlternative
	Bindings        []model.TraceBinding
	PrecedentRef    *uuid.UUID
	PrecedentReason *string
	SupersedesID    *uuid.UUID
	Project         string
	Task            string
	Model           string
	GitBranch       string
}

// mcpTraceHash computes a deterministic SHA-256 hash of the trace parameters
// used for idempotency payload comparison. All semantic and contextual fields
// (bindings, project, task, model, git_branch, precedent_ref, precedent_reason,
// supersedes_id) are included so reusing a key with different metadata or
// linkage is properly detected as a payload mismatch.
func mcpTraceHash(in mcpTraceHashInput) (string, error) {
	var prStr *string
	if in.PrecedentRef != nil {
		s := in.PrecedentRef.String()
		prStr = &s
	}
	var ssStr *string
	if in.SupersedesID != nil {
		s := in.SupersedesID.String()
		ssStr = &s
	}
	b, err := json.Marshal(map[string]any{
		"agent_id":         in.AgentID,
		"decision_type":    in.DecisionType,
		"outcome":          in.Outcome,
		"confidence":       in.Confidence,
		"reasoning":        in.Reasoning,
		"evidence":         in.Evidence,
		"alternatives":     in.Alternatives,
		"bindings":         in.Bindings,
		"precedent_ref":    prStr,
		"precedent_reason": in.PrecedentReason,
		"supersedes_id":    ssStr,
		"project":          in.Project,
		"task":             in.Task,
		"model":            in.Model,
		"git_branch":       in.GitBranch,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Server) handleQuery(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}

	query := request.GetString("query", "")
	limit := request.GetInt("limit", 10)
	format := request.GetString("format", "concise")

	// Build shared filters (applied to both modes; some are ignored in semantic mode).
	filters := model.QueryFilters{}
	if confMin := float32(request.GetFloat("confidence_min", 0)); confMin > 0 {
		filters.ConfidenceMin = &confMin
	}
	filters.Project = s.resolveProjectFilter(ctx, request)

	if query != "" {
		// Semantic/text search path. Structured filters other than confidence_min
		// and project are intentionally ignored — the query drives discovery.
		results, err := s.decisionSvc.Search(ctx, orgID, query, true, filters, limit)
		if err != nil {
			return errorResult(fmt.Sprintf("search failed: %v", err)), nil
		}
		if claims != nil {
			results, err = authz.FilterSearchResults(ctx, s.db, claims, results, s.grantCache)
			if err != nil {
				return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
			}
		}
		var payload any
		if format == "full" {
			payload = map[string]any{"decisions": results, "total": len(results)}
		} else {
			compact := make([]map[string]any, len(results))
			for i, r := range results {
				compact[i] = compactSearchResult(r)
			}
			payload = map[string]any{"decisions": compact, "total": len(results)}
		}
		resultData, _ := json.MarshalIndent(payload, "", "  ")
		return &mcplib.CallToolResult{
			Content: []mcplib.Content{
				mcplib.TextContent{Type: "text", Text: string(resultData)},
			},
		}, nil
	}

	// Structured filter path.
	if agentID := request.GetString("agent_id", ""); agentID != "" {
		filters.AgentIDs = []string{agentID}
	}
	if dt := strings.ToLower(strings.TrimSpace(request.GetString("decision_type", ""))); dt != "" {
		filters.DecisionType = &dt
	}
	if outcome := request.GetString("outcome", ""); outcome != "" {
		filters.Outcome = &outcome
	}
	if sidStr := request.GetString("session_id", ""); sidStr != "" {
		if sid, parseErr := uuid.Parse(sidStr); parseErr == nil {
			filters.SessionID = &sid
		}
	}
	if tool := request.GetString("tool", ""); tool != "" {
		filters.Tool = &tool
	}
	if m := request.GetString("model", ""); m != "" {
		filters.Model = &m
	}

	offset := request.GetInt("offset", 0)

	decs, total, err := s.decisionSvc.Query(ctx, orgID, model.QueryRequest{
		Filters:  filters,
		Include:  []string{"alternatives"},
		OrderBy:  "valid_from",
		OrderDir: "desc",
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return errorResult(fmt.Sprintf("query failed: %v", err)), nil
	}

	// Apply access filtering and adjust total to match filtered results.
	// Without this adjustment, the unfiltered DB total leaks the count of
	// decisions the caller cannot see (same fix as the HTTP handler).
	if claims != nil {
		preFilterCount := len(decs)
		decs, err = authz.FilterDecisions(ctx, s.db, claims, decs, s.grantCache)
		if err != nil {
			return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
		}
		if len(decs) < preFilterCount {
			total = len(decs)
		}
	}

	var payload any
	if format == "full" {
		payload = map[string]any{"decisions": decs, "total": total}
	} else {
		compact := make([]map[string]any, len(decs))
		for i, d := range decs {
			compact[i] = compactDecision(d)
		}
		payload = map[string]any{"decisions": compact, "total": total}
	}

	resultData, _ := json.MarshalIndent(payload, "", "  ")
	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

func (s *Server) handleConflicts(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}

	limit := request.GetInt("limit", 10)
	format := request.GetString("format", "concise")

	// Build group filters. Default to showing only groups with open conflicts,
	// since that's the actionable signal. Pass status="all" to see everything,
	// or status="resolved"/"false_positive" to narrow differently.
	statusFilter := request.GetString("status", "")
	groupFilters := storage.ConflictGroupFilters{}
	if statusFilter == "" {
		// Default: only groups with at least one open conflict.
		open := "open"
		groupFilters.Status = &open
	} else if statusFilter != "all" {
		groupFilters.Status = &statusFilter
	}
	if dt := strings.ToLower(strings.TrimSpace(request.GetString("decision_type", ""))); dt != "" {
		groupFilters.DecisionType = &dt
	}
	if aid := request.GetString("agent_id", ""); aid != "" {
		groupFilters.AgentID = &aid
	}
	if sev := strings.ToLower(strings.TrimSpace(request.GetString("severity", ""))); sev != "" {
		groupFilters.Severity = &sev
	}
	if cat := strings.ToLower(strings.TrimSpace(request.GetString("category", ""))); cat != "" {
		groupFilters.Category = &cat
	}
	if projectFilter := s.resolveProjectFilter(ctx, request); projectFilter != nil {
		groupFilters.Project = projectFilter
	}

	groups, err := s.db.ListConflictGroups(ctx, orgID, groupFilters, limit, 0)
	if err != nil {
		return errorResult(fmt.Sprintf("list conflict groups failed: %v", err)), nil
	}

	// Access filtering: when authz is active (granted != nil), keep only groups
	// with a non-nil representative whose participating agents are all accessible.
	if len(groups) > 0 {
		granted, err := authz.LoadGrantedSet(ctx, s.db, claims, s.grantCache)
		if err != nil {
			return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
		}
		if granted != nil {
			accessible := make([]model.ConflictGroup, 0, len(groups))
			for _, g := range groups {
				if g.Representative == nil {
					continue
				}
				if granted[g.AgentA] && granted[g.AgentB] &&
					granted[g.Representative.AgentA] && granted[g.Representative.AgentB] {
					accessible = append(accessible, g)
				}
			}
			groups = accessible
		}
	}

	if groups == nil {
		groups = []model.ConflictGroup{}
	}

	var payload any
	if format == "full" {
		payload = map[string]any{"conflicts": groups, "total": len(groups)}
	} else {
		compact := make([]map[string]any, len(groups))
		for i, g := range groups {
			compact[i] = compactConflictGroup(g)
		}
		payload = map[string]any{"conflicts": compact, "total": len(groups)}
	}

	resultData, _ := json.MarshalIndent(payload, "", "  ")
	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

func (s *Server) handleAssess(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}
	if !model.RoleAtLeast(claims.Role, model.RoleAgent) {
		return errorResult("insufficient permissions: agent role or higher required"), nil
	}

	decisionIDStr := request.GetString("decision_id", "")
	if decisionIDStr == "" {
		return errorResult("decision_id is required"), nil
	}
	decisionID, err := uuid.Parse(decisionIDStr)
	if err != nil {
		return errorResult("decision_id must be a valid UUID"), nil
	}

	outcomeStr := request.GetString("outcome", "")
	outcome := model.AssessmentOutcome(outcomeStr)
	switch outcome {
	case model.AssessmentCorrect, model.AssessmentIncorrect, model.AssessmentPartiallyCorrect:
		// valid
	default:
		return errorResult(`outcome must be one of: "correct", "incorrect", "partially_correct"`), nil
	}

	var notes *string
	if n := request.GetString("notes", ""); n != "" {
		notes = &n
	}

	a := model.DecisionAssessment{
		DecisionID:      decisionID,
		OrgID:           orgID,
		AssessorAgentID: claims.AgentID,
		Outcome:         outcome,
		Notes:           notes,
	}

	result, err := s.db.CreateAssessment(ctx, orgID, a)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return errorResult("decision not found"), nil
		}
		return errorResult(fmt.Sprintf("failed to save assessment: %v", err)), nil
	}

	// Recompute and persist decisions.outcome_score so aggregate calibration
	// and search re-scoring reflect this assessment immediately. Non-fatal on
	// failure since the assessment row is already committed.
	if summary, sumErr := s.db.GetAssessmentSummary(ctx, orgID, decisionID); sumErr != nil {
		s.logger.Warn("mcp: akashi_assess: failed to get assessment summary for outcome_score update",
			"decision_id", decisionID, "error", sumErr)
	} else {
		score := quality.ComputeOutcomeScore(summary)
		if updErr := s.db.UpdateOutcomeScore(ctx, orgID, decisionID, score); updErr != nil {
			s.logger.Warn("mcp: akashi_assess: failed to update outcome_score",
				"decision_id", decisionID, "error", updErr)
		}
	}

	// Return compact confirmation.
	resultData, _ := json.MarshalIndent(map[string]any{
		"assessment_id": result.ID,
		"decision_id":   result.DecisionID,
		"outcome":       result.Outcome,
		"assessor":      result.AssessorAgentID,
		"recorded_at":   result.CreatedAt,
	}, "", "  ")

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

// handlePendingAssessments implements the akashi_pending_assessments tool
// (issue #716). Returns decisions past their per-type assessment window that
// have no recorded assessment from any source, so the agent can follow up
// via akashi_assess. Default scope is the caller's agent_id; agent_id="*"
// expands to the full grant set.
func (s *Server) handlePendingAssessments(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	claims := ctxutil.ClaimsFromContext(ctx)
	if claims == nil {
		return errorResult("authentication required"), nil
	}
	orgID := ctxutil.OrgIDFromContext(ctx)

	if s.pendingAssessor == nil {
		// Tool is registered unconditionally so its description appears in
		// tools/list, but ListPending requires the service to be wired up.
		empty, _ := json.MarshalIndent(map[string]any{
			"decisions": []any{},
			"count":     0,
			"hint":      "pending-assessment prompting is not configured on this server",
		}, "", "  ")
		return &mcplib.CallToolResult{
			Content: []mcplib.Content{mcplib.TextContent{Type: "text", Text: string(empty)}},
		}, nil
	}

	requested := request.GetString("agent_id", "")
	decisionType := strings.ToLower(strings.TrimSpace(request.GetString("decision_type", "")))
	limit := request.GetInt("limit", 0) // 0 = use service default

	agentIDs, err := resolveAgentScopeForMCP(ctx, s.db, claims, s.grantCache, requested)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}

	in := pendingassess.ListInput{
		AgentIDs:     agentIDs,
		DecisionType: decisionType,
		Limit:        limit,
	}
	if project := s.resolveProjectFilter(ctx, request); project != nil {
		in.Project = project
	}

	rows, err := s.pendingAssessor.ListPending(ctx, orgID, in)
	if err != nil {
		return errorResult(fmt.Sprintf("pending-assessment lookup failed: %v", err)), nil
	}
	if rows == nil {
		rows = []model.PendingAssessment{}
	}

	payload := map[string]any{
		"decisions": rows,
		"count":     len(rows),
	}
	if len(rows) > 0 {
		payload["hint"] = "For each decision_id above, call akashi_assess with outcome=\"correct\"/\"partially_correct\"/\"incorrect\" and a short notes field describing what you observed."
	}
	data, _ := json.MarshalIndent(payload, "", "  ")
	return &mcplib.CallToolResult{
		Content: []mcplib.Content{mcplib.TextContent{Type: "text", Text: string(data)}},
	}, nil
}

// resolveAgentScopeForMCP mirrors the HTTP handler's agent_id resolution:
// empty → caller-only, "*" → full grant set (nil for admin), specific id →
// allow if accessible, deny-all empty slice otherwise.
func resolveAgentScopeForMCP(ctx context.Context, db storage.Store, claims *auth.Claims, cache *authz.GrantCache, requested string) ([]string, error) {
	switch requested {
	case "":
		return []string{claims.AgentID}, nil
	case "*":
		granted, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		if err != nil {
			return nil, err
		}
		if granted == nil {
			return nil, nil
		}
		ids := make([]string, 0, len(granted))
		for id := range granted {
			ids = append(ids, id)
		}
		return ids, nil
	default:
		granted, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		if err != nil {
			return nil, err
		}
		if granted == nil || granted[requested] {
			return []string{requested}, nil
		}
		return []string{}, nil
	}
}

// cascadeSimilarityThreshold is the minimum cosine similarity for cascade resolution.
const cascadeSimilarityThreshold = 0.80

func (s *Server) handleResolve(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}
	if !model.RoleAtLeast(claims.Role, model.RoleAgent) {
		return errorResult("insufficient permissions: agent role or higher required"), nil
	}

	// Parse and validate conflict_id.
	conflictIDStr := request.GetString("conflict_id", "")
	if conflictIDStr == "" {
		return errorResult("conflict_id is required"), nil
	}
	conflictID, err := uuid.Parse(conflictIDStr)
	if err != nil {
		return errorResult("conflict_id must be a valid UUID"), nil
	}

	// Parse and validate status.
	status := request.GetString("status", "")
	switch status {
	case "resolved", "false_positive":
		// valid
	default:
		return errorResult(`status must be one of: "resolved", "false_positive"`), nil
	}

	// Parse optional winning_decision_id.
	var winningDecisionID *uuid.UUID
	if winStr := request.GetString("winning_decision_id", ""); winStr != "" {
		wid, parseErr := uuid.Parse(winStr)
		if parseErr != nil {
			return errorResult("winning_decision_id must be a valid UUID"), nil
		}
		winningDecisionID = &wid
	}

	// winning_decision_id only makes sense with "resolved".
	if winningDecisionID != nil && status != "resolved" {
		return errorResult("winning_decision_id can only be set when status is 'resolved'"), nil
	}

	// Parse optional resolution note.
	var resolutionNote *string
	if n := request.GetString("resolution_note", ""); n != "" {
		resolutionNote = &n
	}

	resolvedBy := claims.AgentID
	if resolvedBy == "" {
		resolvedBy = claims.Subject
	}

	actorRole := string(claims.Role)

	// Compute the ground-truth label once — passed to both resolution paths.
	rawFPLabel := request.GetString("false_positive_label", "")
	resolutionLabel := storage.ComputeResolutionLabel(status, winningDecisionID, &rawFPLabel)

	// Attempt single-conflict resolution first. If the ID doesn't match a
	// scored_conflict, fall back to group resolution.
	singleResult, singleErr := s.resolveSingleConflict(ctx, claims, conflictID, orgID, status, resolvedBy, actorRole, resolutionNote, winningDecisionID, resolutionLabel)
	if singleErr != nil {
		return nil, singleErr
	}
	if singleResult != nil {
		return singleResult, nil
	}

	// Not a scored_conflict ID — try resolving as a conflict_group ID.
	return s.resolveGroup(ctx, claims, conflictID, orgID, status, resolvedBy, actorRole, resolutionNote, winningDecisionID, resolutionLabel)
}

func (s *Server) handleReconcile(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)
	if claims == nil {
		return errorResult("authentication required"), nil
	}
	if !model.RoleAtLeast(claims.Role, model.RoleAgent) {
		return errorResult("insufficient permissions: agent role or higher required"), nil
	}

	conflictIDStr := request.GetString("conflict_id", "")
	if conflictIDStr == "" {
		return errorResult("conflict_id is required"), nil
	}
	conflictID, err := uuid.Parse(conflictIDStr)
	if err != nil {
		return errorResult("conflict_id must be a valid UUID"), nil
	}

	outcome := strings.TrimSpace(request.GetString("outcome", ""))
	if outcome == "" {
		return errorResult("outcome is required"), nil
	}
	if len(outcome) > model.MaxOutcomeLen {
		return errorResult(fmt.Sprintf("outcome exceeds maximum length of %d bytes", model.MaxOutcomeLen)), nil
	}
	reasoning := strings.TrimSpace(request.GetString("reasoning", ""))
	if len(reasoning) > model.MaxReasoningLen {
		return errorResult(fmt.Sprintf("reasoning exceeds maximum length of %d bytes", model.MaxReasoningLen)), nil
	}
	var reasoningPtr *string
	if reasoning != "" {
		reasoningPtr = &reasoning
	}

	// Accept either a scored_conflicts.id or a conflict_groups.id (resolving a
	// group ID to its newest open representative conflict).
	conflict, err := s.db.GetConflict(ctx, conflictID, orgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return errorResult(fmt.Sprintf("failed to get conflict: %v", err)), nil
	}
	if conflict == nil {
		openStatus := "open"
		groupConflicts, gErr := s.db.ListConflicts(ctx, orgID, storage.ConflictFilters{
			GroupID: &conflictID,
			Status:  &openStatus,
		}, 1, 0)
		if gErr != nil {
			return errorResult(fmt.Sprintf("failed to look up conflict group: %v", gErr)), nil
		}
		if len(groupConflicts) == 0 {
			return errorResult("conflict not found"), nil
		}
		c := groupConflicts[0]
		conflict = &c
		conflictID = conflict.ID
	}

	allowed, err := s.canAccessConflict(ctx, claims, conflict)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}
	if !allowed {
		return errorResult("insufficient permissions: no access to agents involved in this conflict"), nil
	}

	supersedesIDs := []uuid.UUID{conflict.DecisionAID, conflict.DecisionBID}
	const decisionType = "reconciliation"
	resolvedBy := claims.AgentID
	if resolvedBy == "" {
		resolvedBy = claims.Subject
	}
	if err := model.ValidateAgentID(resolvedBy); err != nil {
		return errorResult(fmt.Sprintf("invalid agent_id: %v", err)), nil
	}
	autoRegAudit := &storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: claims.AgentID,
		ActorRole:    string(claims.Role),
		Endpoint:     "mcp/akashi_reconcile",
	}
	if _, err := s.decisionSvc.ResolveOrCreateAgent(ctx, orgID, resolvedBy, claims.Role, autoRegAudit); err != nil {
		return errorResult(err.Error()), nil
	}

	// Inherit project onto the reconciliation decision when both conflicting
	// decisions share a project or when only one side has a project.
	var agentContext map[string]any
	if proj := inheritConflictProject(conflict); proj != "" {
		agentContext = map[string]any{
			"server": map[string]any{"project": proj},
		}
	}

	auditMeta := &ctxutil.AuditMeta{
		RequestID:    uuid.New().String(),
		OrgID:        orgID,
		ActorAgentID: resolvedBy,
		ActorRole:    string(claims.Role),
		HTTPMethod:   "MCP",
		Endpoint:     "akashi_reconcile",
	}
	conflictAudit := storage.MutationAuditEntry{
		RequestID:    auditMeta.RequestID,
		OrgID:        orgID,
		ActorAgentID: resolvedBy,
		ActorRole:    string(claims.Role),
		HTTPMethod:   "MCP",
		Endpoint:     "mcp/akashi_reconcile",
		Operation:    "conflict_reconciled_with_decision",
		ResourceType: "conflict",
		ResourceID:   conflictID.String(),
		Metadata:     map[string]any{"resolved_by": resolvedBy},
	}

	note := "Resolved by reconciliation trace"
	result, err := s.decisionSvc.AdjudicateConflictWithTrace(ctx, orgID, decisions.TraceInput{
		AgentID:      resolvedBy,
		AgentContext: agentContext,
		Decision: model.TraceDecision{
			DecisionType: decisionType,
			Outcome:      outcome,
			Confidence:   0.9,
			Reasoning:    reasoningPtr,
		},
		SupersedesIDs:          supersedesIDs,
		APIKeyID:               claims.APIKeyID,
		AuditMeta:              auditMeta,
		BypassCompletenessGate: true,
	}, storage.AdjudicateConflictInTraceParams{
		ConflictID:    conflictID,
		ResolvedBy:    resolvedBy,
		ResNote:       &note,
		Audit:         conflictAudit,
		SupersedesIDs: supersedesIDs,
		Relationship:  "reconciles",
	})
	if err != nil {
		if errors.Is(err, storage.ErrRevisedDecisions) ||
			(errors.Is(err, storage.ErrNotFound) && strings.Contains(err.Error(), "superseded decision")) {
			return errorResult("cannot reconcile conflict: one or both conflicting decisions have already been superseded"), nil
		}
		if errors.Is(err, storage.ErrNotFound) {
			return errorResult("conflict not found"), nil
		}
		if errors.Is(err, storage.ErrSupersededDecisionNotInConflict) {
			return errorResult("supersedes entries must be one of the two decisions in this conflict"), nil
		}
		return errorResult(fmt.Sprintf("failed to reconcile conflict: %v", err)), nil
	}

	resultData, _ := json.MarshalIndent(map[string]any{
		"conflict_id":       conflictID,
		"decision_id":       result.DecisionID,
		"decision_type":     decisionType,
		"status":            "resolved",
		"resolved_by":       resolvedBy,
		"supersedes":        supersedesIDs,
		"embedding_skipped": result.EmbeddingSkipped,
	}, "", "  ")
	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

func (s *Server) canAccessConflict(ctx context.Context, claims *auth.Claims, conflict *model.DecisionConflict) (bool, error) {
	if conflict == nil {
		return false, nil
	}
	allowed, err := authz.FilterConflicts(ctx, s.db, claims, []model.DecisionConflict{*conflict}, s.grantCache)
	if err != nil {
		return false, err
	}
	return len(allowed) == 1, nil
}

// inheritConflictProject returns the shared project of two conflicting decisions,
// or the single non-empty project when only one side specifies a project.
// Returns "" when neither side has a project or when they belong to different projects.
func inheritConflictProject(c *model.DecisionConflict) string {
	if c == nil {
		return ""
	}
	pa, pb := "", ""
	if c.ProjectA != nil {
		pa = strings.TrimSpace(*c.ProjectA)
	}
	if c.ProjectB != nil {
		pb = strings.TrimSpace(*c.ProjectB)
	}
	switch {
	case pa != "" && pb != "":
		if pa == pb {
			return pa
		}
		return ""
	case pa != "":
		return pa
	default:
		return pb
	}
}

// resolveSingleConflict attempts to resolve the given ID as a scored_conflict.
// Returns (nil, nil) if the ID doesn't match any scored_conflict, signaling
// the caller to try group resolution instead.
func (s *Server) resolveSingleConflict(
	ctx context.Context,
	claims *auth.Claims,
	conflictID, orgID uuid.UUID,
	status, resolvedBy, actorRole string,
	resolutionNote *string,
	winningDecisionID *uuid.UUID,
	resolutionLabel *string,
) (*mcplib.CallToolResult, error) {
	conflict, getErr := s.db.GetConflict(ctx, conflictID, orgID)
	if getErr != nil && !errors.Is(getErr, storage.ErrNotFound) {
		return errorResult(fmt.Sprintf("failed to get conflict: %v", getErr)), nil
	}
	if conflict == nil {
		// Not a scored_conflict — return nil to signal fallback to group path.
		return nil, nil
	}
	allowed, authErr := s.canAccessConflict(ctx, claims, conflict)
	if authErr != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", authErr)), nil
	}
	if !allowed {
		return errorResult("insufficient permissions: no access to agents involved in this conflict"), nil
	}

	audit := storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: resolvedBy,
		ActorRole:    actorRole,
		Endpoint:     "mcp/akashi_resolve",
		Operation:    "conflict_status_changed",
		ResourceType: "conflict",
		ResourceID:   conflictID.String(),
		Metadata:     map[string]any{"new_status": status, "resolved_by": resolvedBy},
	}

	oldStatus, err := s.db.UpdateConflictStatusWithAudit(ctx, conflictID, orgID, status, resolvedBy, resolutionNote, winningDecisionID, resolutionLabel, audit)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			// Not a scored_conflict — return nil to signal fallback to group path.
			return nil, nil
		}
		if errors.Is(err, storage.ErrWinningDecisionNotInConflict) {
			return errorResult("winning_decision_id must be one of the two decisions in this conflict"), nil
		}
		return errorResult(fmt.Sprintf("failed to update conflict: %v", err)), nil
	}

	// Post-resolution: auto-assess conflict outcome and cascade to group.
	var cascaded int
	if status == "resolved" && winningDecisionID != nil {
		// Auto-assess: winner is correct, loser is incorrect.
		if s.autoAssessor != nil {
			loserID := conflict.DecisionAID
			if loserID == *winningDecisionID {
				loserID = conflict.DecisionBID
			}
			s.autoAssessor.OnConflictResolved(ctx, orgID, *winningDecisionID, loserID)
		}

		// Cascade resolution to other conflicts in the same group.
		if conflict.GroupID != nil {
			cascadeAudit := storage.MutationAuditEntry{
				OrgID:        orgID,
				ActorAgentID: resolvedBy,
				ActorRole:    actorRole,
				Endpoint:     "mcp/akashi_resolve",
				Operation:    "conflict_cascade_resolved",
				ResourceType: "conflict",
				ResourceID:   conflictID.String(),
				Metadata:     map[string]any{"trigger_conflict_id": conflictID.String(), "winning_decision_id": winningDecisionID.String()},
			}
			var cascadeErr error
			cascaded, cascadeErr = s.db.CascadeResolveByOutcome(ctx, orgID, *conflict.GroupID, *winningDecisionID, conflictID, cascadeSimilarityThreshold, cascadeAudit)
			if cascadeErr != nil {
				s.logger.Warn("mcp: resolution cascade failed",
					"trigger_conflict_id", conflictID,
					"group_id", conflict.GroupID,
					"error", cascadeErr,
				)
			} else if cascaded > 0 {
				s.logger.Info("mcp: resolution cascade resolved conflicts",
					"trigger_conflict_id", conflictID,
					"group_id", conflict.GroupID,
					"cascade_resolved", cascaded,
				)
			}
		}
	}

	resultData, _ := json.MarshalIndent(map[string]any{
		"conflict_id":      conflictID,
		"old_status":       oldStatus,
		"new_status":       status,
		"resolved_by":      resolvedBy,
		"cascade_resolved": cascaded,
	}, "", "  ")

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

// resolveGroup atomically resolves all open conflicts in a conflict group
// by delegating to the storage layer's ResolveConflictGroup, which performs
// the entire operation — including false_positive labeling — in a single
// transaction with one audit entry.
func (s *Server) resolveGroup(
	ctx context.Context,
	claims *auth.Claims,
	groupID, orgID uuid.UUID,
	status, resolvedBy, actorRole string,
	resolutionNote *string,
	winningDecisionID *uuid.UUID,
	resolutionLabel *string,
) (*mcplib.CallToolResult, error) {
	// Non-admin callers must have access to the agents participating in this group.
	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		members, listErr := s.db.ListConflicts(ctx, orgID, storage.ConflictFilters{
			GroupID: &groupID,
		}, 1, 0)
		if listErr != nil {
			return errorResult(fmt.Sprintf("failed to inspect conflict group: %v", listErr)), nil
		}
		if len(members) == 0 {
			return errorResult("conflict not found (no scored_conflict or conflict_group matches this ID)"), nil
		}
		allowed, authErr := s.canAccessConflict(ctx, claims, &members[0])
		if authErr != nil {
			return errorResult(fmt.Sprintf("authorization check failed: %v", authErr)), nil
		}
		if !allowed {
			return errorResult("insufficient permissions: no access to agents involved in this conflict group"), nil
		}
	}
	// Convert winning_decision_id → winning agent. The storage method resolves
	// per-conflict winners atomically via SQL CASE on agent_a/agent_b, which is
	// correct because a group is defined by a fixed (agent_a, agent_b) pair.
	var winningAgent *string
	if winningDecisionID != nil {
		decs, err := s.db.GetDecisionsByIDs(ctx, orgID, []uuid.UUID{*winningDecisionID})
		if err != nil {
			return errorResult(fmt.Sprintf("failed to look up winning decision: %v", err)), nil
		}
		dec, ok := decs[*winningDecisionID]
		if !ok {
			return errorResult("winning_decision_id not found"), nil
		}
		winningAgent = &dec.AgentID
		resolutionLabel = storage.ComputeGroupResolutionLabel(status, winningAgent, nil)
	}

	audit := storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: resolvedBy,
		ActorRole:    actorRole,
		Endpoint:     "mcp/akashi_resolve",
		Operation:    "conflict_group_resolved",
		ResourceType: "conflict_group",
		ResourceID:   groupID.String(),
		Metadata:     map[string]any{"new_status": status, "resolved_by": resolvedBy},
	}

	affected, err := s.db.ResolveConflictGroup(ctx, groupID, orgID, status, resolvedBy, resolutionNote, winningAgent, resolutionLabel, audit)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return errorResult("conflict not found (no scored_conflict or conflict_group matches this ID)"), nil
		}
		if errors.Is(err, storage.ErrWinningAgentNotInGroup) {
			return errorResult("winning_decision_id belongs to an agent that is not a participant in this conflict group"), nil
		}
		if errors.Is(err, storage.ErrRevisedDecisions) {
			return errorResult(fmt.Sprintf("cannot resolve group with winner: %v", err)), nil
		}
		return errorResult(fmt.Sprintf("failed to resolve conflict group: %v", err)), nil
	}

	if affected > 0 {
		s.logger.Info("mcp: resolved conflict group",
			"group_id", groupID,
			"resolved_count", affected,
		)
	}

	oldStatusStr := "open"
	if affected == 0 {
		oldStatusStr = "already_resolved"
	}

	resultData, _ := json.MarshalIndent(map[string]any{
		"group_id":       groupID,
		"old_status":     oldStatusStr,
		"new_status":     status,
		"resolved_by":    resolvedBy,
		"resolved_count": affected,
	}, "", "  ")

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}

func (s *Server) handleStats(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)
	if claims == nil {
		return errorResult("authentication required"), nil
	}

	svc := tracehealth.New(s.db)
	metrics, err := svc.Compute(ctx, orgID, nil, nil)
	if err != nil {
		return errorResult(fmt.Sprintf("failed to compute trace health: %v", err)), nil
	}

	agentCount, err := s.db.CountAgents(ctx, orgID)
	if err != nil {
		return errorResult(fmt.Sprintf("failed to count agents: %v", err)), nil
	}

	falsePositiveRate, err := s.db.GetFalsePositiveRate(ctx, orgID)
	if err != nil {
		return errorResult(fmt.Sprintf("failed to get false positive rate: %v", err)), nil
	}

	resultData, _ := json.MarshalIndent(map[string]any{
		"trace_health":        metrics,
		"agents":              agentCount,
		"false_positive_rate": falsePositiveRate,
	}, "", "  ")

	return &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.TextContent{Type: "text", Text: string(resultData)},
		},
	}, nil
}
