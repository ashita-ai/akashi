package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/tracehealth"
)

func (s *Server) registerTools() {
	// akashi_check — look up precedents and active conflicts before deciding.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_check",
			mcplib.WithDescription(`Before a consequential choice or review, find relevant decisions and disputes in the current project. Skip routine edits. Start with query and a known project. Stop when answered. Check scope, scoring_warning and open conflicts even when action_needed is false. Partial matches and recent activity are leads. A past loser is history. Supersedes suggestions are unconfirmed. Cite precedent_ref_hint only when that decision directly applies. An empty result does not establish a default.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("query",
				mcplib.Description("The decision question without sensitive details or an exact setting (cache.ttl), work ID (BOOK-42) or repository path (src/read.go). Omit to browse recent activity."),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Omit unless restricting results to a known category. Required only for prior_resolutions."),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Restrict to one author."),
			),
			mcplib.WithString("project",
				mcplib.Description("Use a known project. HTTP needs project or repo_url to scope the search. Without detection or with *, all accessible projects are searched."),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Local stdio only. Absolute Git directory if MCP roots are unavailable."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Credential-free Git remote URL for project detection."),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum decisions."),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(5),
			),
			mcplib.WithString("format",
				mcplib.Description("concise (default) includes action_needed and citation advice. full returns complete records."),
			),
		),
		s.handleCheck,
	)

	// akashi_trace — record a decision to the black box.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_trace",
			mcplib.WithDescription(`Write one new decision with permission. The THREE REQUIRED FIELDS are decision_type, outcome and confidence. Include the rationale and evidence. Skip read-only tasks, routine work and duplicates.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("agent_id",
				mcplib.Description("Defaults to your authenticated ID. Only admins can trace for another agent."),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Short category stored lowercase, e.g. architecture, security, code_review or trade_off."),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description(`State the specific choice and scope, e.g. "Cache sessions in Redis for 5m".`),
				mcplib.Required(),
			),
			mcplib.WithNumber("confidence",
				mcplib.Description("Required number from 0 to 1. Use 0.4 for a guess, 0.7 for solid evidence and 0.9+ for near certainty."),
				mcplib.Min(0),
				mcplib.Max(1),
				mcplib.Required(),
			),
			mcplib.WithString("reasoning",
				mcplib.Description("Brief rationale. Note affected callers, exceptions and how to verify the behavior."),
			),
			mcplib.WithString("model",
				mcplib.Description("Model name if known."),
			),
			mcplib.WithString("task",
				mcplib.Description("Task name with its work ID when known, e.g. BOOK-42."),
			),
			mcplib.WithString("project",
				mcplib.Description("Canonical project name. Required in an existing workspace unless detected. Git detection takes precedence."),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Local stdio only. Absolute Git working directory."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Credential-free Git remote URL for project detection."),
			),
			mcplib.WithString("git_branch",
				mcplib.Description("Current branch if undetected. Helps separate parallel work."),
			),
			mcplib.WithString("idempotency_key",
				mcplib.Description("Reuse a unique key with identical input on retries to get the original response. Changed input fails."),
			),
			mcplib.WithString("evidence",
				mcplib.Description(`JSON array encoded as a string, e.g. [{"source_type":"tool_output","content":"Tests passed"}]. Optional source_uri and relevance_score (0-1). Other sources include document, api_response, agent_output, user_input, search_result, memory, database_query. For source_type "metrics", include "metrics" with numeric values.`),
			),
			mcplib.WithString("evidence_files",
				mcplib.Description("Comma-separated repository paths that support the decision, including relevant tests."),
			),
			mcplib.WithString("evidence_snippets",
				mcplib.Description("Tool observations separated by |||."),
			),
			mcplib.WithString("evidence_urls",
				mcplib.Description("Comma-separated public URLs without credentials."),
			),
			mcplib.WithString("alternatives",
				mcplib.Description(`Rejected options as a JSON array encoded as a string, e.g. [{"label":"Local cache","rejection_reason":"Cannot share sessions across replicas"}].`),
			),
			mcplib.WithString("bindings",
				mcplib.Description(`Settings fixed by this decision as a JSON array encoded as a string, e.g. [{"parameter":"cache.ttl","value":"5m"}]. Up to 16 distinct parameters. Use consistent units because 5m and 300s conflict.`),
			),
			mcplib.WithString("precedent_ref",
				mcplib.Description("UUID of a decision you built on. Use precedent_ref_hint only if it applies."),
			),
			mcplib.WithString("precedent_reason",
				mcplib.Description("How the cited precedent informed this choice. Omit without precedent_ref."),
			),
			mcplib.WithString("supersedes_id",
				mcplib.Description("UUID of a decision fully replaced by this one. Retires it and closes its open conflicts. Must differ from precedent_ref."),
			),
		),
		s.handleTrace,
	)

	// akashi_query — structured or semantic query over the decision audit trail.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_query",
			mcplib.WithDescription(`Omit query for current decisions newest first. Use session_id for a handoff or the exact outcome to verify a trace. With query, semantic or text search uses only project and confidence_min as filters and ignores offset.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("query",
				mcplib.Description(`Distinctive search terms, e.g. "session cache".`),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Case-insensitive category."),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Agent that made the decision."),
			),
			mcplib.WithString("outcome",
				mcplib.Description("Exact, complete outcome text."),
			),
			mcplib.WithNumber("confidence_min",
				mcplib.Description("Minimum confidence in either mode."),
				mcplib.Min(0),
				mcplib.Max(1),
			),
			mcplib.WithString("session_id",
				mcplib.Description("Session UUID."),
			),
			mcplib.WithString("tool",
				mcplib.Description("Client name, e.g. cursor."),
			),
			mcplib.WithString("model",
				mcplib.Description("Model name."),
			),
			mcplib.WithString("project",
				mcplib.Description(`Project name. Auto-detected if possible, otherwise all projects. "*" selects all.`),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Local stdio only. Absolute Git working directory."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Credential-free Git remote URL for project detection."),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum decisions."),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(10),
			),
			mcplib.WithNumber("offset",
				mcplib.Description("Rows to skip without query."),
				mcplib.Min(0),
				mcplib.DefaultNumber(0),
			),
			mcplib.WithString("format",
				mcplib.Description(`concise (default) or full. Full search results nest each decision under "decision".`),
			),
		),
		s.handleQuery,
	)

	// akashi_stats — aggregate statistics about the decision trail.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_stats",
			mcplib.WithDescription(`Get organization-wide trace health, evidence coverage, conflict counts, agent count and the 30-day dismissal share among closed conflicts, including automatic closures. Zero can mean no closures.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
		),
		s.handleStats,
	)

	// akashi_conflicts — list and filter conflicts.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_conflicts",
			mcplib.WithDescription(`List conflict groups for review. In concise results, id identifies the group and conflict_id identifies the representative pair. Check the pair status and scoring_warning before acting. An empty list does not prove agreement.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("decision_type",
				mcplib.Description("Decision type, e.g. architecture."),
			),
			mcplib.WithString("agent_id",
				mcplib.Description("Either participating agent."),
			),
			mcplib.WithString("status",
				mcplib.Description("open (default), resolved, false_positive or all."),
			),
			mcplib.WithString("severity",
				mcplib.Description("critical, high, medium or low."),
			),
			mcplib.WithString("category",
				mcplib.Description("factual, assessment, strategic or temporal."),
			),
			mcplib.WithString("project",
				mcplib.Description(`Project name. Auto-detected if possible, otherwise all projects. "*" selects all.`),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Local stdio only. Absolute Git working directory."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Credential-free Git remote URL for project detection."),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum groups."),
				mcplib.Min(1),
				mcplib.Max(100),
				mcplib.DefaultNumber(10),
			),
			mcplib.WithString("format",
				mcplib.Description("concise (default) or full group objects."),
			),
		),
		s.handleConflicts,
	)

	// akashi_assess — record explicit outcome feedback for a prior decision.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_assess",
			mcplib.WithDescription(`Record an observed outcome for a decision in your organization. Each call appends a revision.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("decision_id",
				mcplib.Description("Decision UUID from akashi_trace, akashi_check or akashi_pending_assessments."),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description("correct, incorrect or partially_correct."),
				mcplib.Required(),
			),
			mcplib.WithString("notes",
				mcplib.Description("What you observed."),
			),
		),
		s.handleAssess,
	)

	// akashi_resolve — resolve or mark a conflict as false positive.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_resolve",
			mcplib.WithDescription(`Resolve a reviewed conflict or mark a false alarm only with authority. A group UUID affects every open pair in the group. Choosing a winner for one pair may also resolve similar pairs in that group.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("conflict_id",
				mcplib.Description("Prefer the reviewed pair UUID. Use the group UUID only for a group-wide ruling."),
				mcplib.Required(),
			),
			mcplib.WithString("status",
				mcplib.Description("resolved for a real conflict or false_positive for a false alarm."),
				mcplib.Required(),
			),
			mcplib.WithString("winning_decision_id",
				mcplib.Description("Only for resolved. Omit to close without endorsing either side. Use a participating decision UUID. For groups, its agent wins across open pairs. Resolve same-agent pairs individually."),
			),
			mcplib.WithString("false_positive_label",
				mcplib.Description("Only for false_positive. Use unrelated_false_positive (default) or related_not_contradicting."),
			),
			mcplib.WithString("resolution_note",
				mcplib.Description("Why this ruling applies."),
			),
		),
		s.handleResolve,
	)

	// akashi_reconcile — synthesize a new decision that retires both conflict sides.
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_reconcile",
			mcplib.WithDescription(`With authorization, replace both decisions atomically. This retires both originals and closes their other open conflicts, even outside the group. Bindings are not copied.`),
			mcplib.WithDestructiveHintAnnotation(false),
			mcplib.WithIdempotentHintAnnotation(false),
			mcplib.WithOpenWorldHintAnnotation(true),
			mcplib.WithString("conflict_id",
				mcplib.Description("Use the reviewed pair conflict_id. A group UUID selects its newest open pair across all filters."),
				mcplib.Required(),
			),
			mcplib.WithString("outcome",
				mcplib.Description("Decision replacing both sides."),
				mcplib.Required(),
			),
			mcplib.WithString("reasoning",
				mcplib.Description("Why the replacement fits."),
			),
		),
		s.handleReconcile,
	)

	// akashi_pending_assessments — surface decisions past their assessment window
	// that have no recorded assessment from any source (issue #716).
	s.mcpServer.AddTool(
		mcplib.NewTool("akashi_pending_assessments",
			mcplib.WithDescription(`Find decisions past their assessment window with no manual or automatic assessment. Use akashi_assess only after observing the outcome.`),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithIdempotentHintAnnotation(true),
			mcplib.WithOpenWorldHintAnnotation(false),
			mcplib.WithString("agent_id",
				mcplib.Description(`Defaults to you. "*" includes all accessible agents.`),
			),
			mcplib.WithString("decision_type",
				mcplib.Description("Types without a configured window return no results."),
			),
			mcplib.WithString("project",
				mcplib.Description(`Project name. Auto-detected if possible, otherwise all projects. "*" selects all.`),
			),
			mcplib.WithString("cwd",
				mcplib.Description("Local stdio only. Absolute Git working directory."),
			),
			mcplib.WithString("repo_url",
				mcplib.Description("Credential-free Git remote URL for project detection."),
			),
			mcplib.WithNumber("limit",
				mcplib.Description("Maximum decisions. Defaults to the server prompt limit."),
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

	// Even a failed lookup invalidates a previous recommendation.
	offeredHint := false
	if session := mcpserver.ClientSessionFromContext(ctx); session != nil && session.SessionID() != "" {
		defer func() { s.checkCache.Store(session.SessionID(), offeredHint) }()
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

	granted, err := authz.LoadGrantedSet(ctx, s.db, claims, s.grantCache)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}

	checkInput := decisions.CheckInput{
		Granted:      granted,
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

	authz.FilterCheckResponse(ctx, s.db, orgID, &resp, granted)

	s.decisionSvc.EnrichCheck(ctx, orgID, &resp, granted)

	var result any = resp
	if request.GetString("format", "concise") != "full" {
		concise := compact.CheckResult(resp, model.RoleAtLeast(claims.Role, model.RoleAgent))
		_, offeredHint = concise["precedent_ref_hint"]
		result = concise
	}
	resultData, err := json.Marshal(result)
	if err != nil {
		offeredHint = false
		return errorResult("could not encode check results"), nil
	}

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
