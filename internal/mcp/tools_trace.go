package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage"
)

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

// traceDecision gives validation, persistence and completeness scoring the
// same set of fields. The service can normalize the decision type further.
func (a parsedTraceArgs) traceDecision() model.TraceDecision {
	return model.TraceDecision{
		DecisionType: a.decisionType,
		Outcome:      a.outcome,
		Confidence:   a.confidence,
		Reasoning:    a.reasoningPtr,
		Alternatives: a.alternatives,
		Bindings:     a.bindings,
		Evidence:     a.evidence,
	}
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
		Decision:        args.traceDecision(),
	})
	if err != nil {
		if idemOwned {
			s.clearTraceIdempotency(ctx, orgID, args.agentID, args.idemKey)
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

	resultData := s.formatTraceResponse(args, result)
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

	if args.decisionType == "" || strings.TrimSpace(args.outcome) == "" {
		return args, errorResult("decision_type and outcome are required")
	}
	if err := model.ValidateAgentID(args.agentID); err != nil {
		return args, errorResult(fmt.Sprintf("invalid agent_id: %v", err))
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
	s.parseTraceEvidence(request, &args)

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
	if value, supplied := request.GetArguments()["bindings"]; supplied {
		raw, ok := value.(string)
		if !ok || json.Unmarshal([]byte(raw), &args.bindings) != nil || args.bindings == nil {
			return args, errorResult(`bindings must be a JSON array of {"parameter":..., "value":...} objects encoded as a string`)
		}
	}
	if err := model.ValidateTraceDecision(args.traceDecision()); err != nil {
		return args, errorResult(err.Error())
	}

	// Parse precedent_ref, precedent_reason, and supersedes_id.
	if errRes := s.parseTraceLinkage(request, &args); errRes != nil {
		return args, errRes
	}

	return args, nil
}

// parseTraceEvidence combines the JSON and convenience inputs before validation.
func (s *Server) parseTraceEvidence(request mcplib.CallToolRequest, args *parsedTraceArgs) {
	if ev := request.GetString("evidence", ""); ev != "" {
		if parseErr := json.Unmarshal([]byte(ev), &args.evidence); parseErr != nil {
			s.logger.Warn("akashi_trace: ignoring unparseable evidence JSON",
				"error", parseErr, "agent_id", args.agentID)
			args.evidence = nil
			args.parseWarnings = append(args.parseWarnings,
				fmt.Sprintf("ignored malformed evidence JSON (expected JSON array of {source_type, content}): %v", parseErr))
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
}

// parseTraceLinkage parses precedent_ref, precedent_reason, and supersedes_id.
func (s *Server) parseTraceLinkage(request mcplib.CallToolRequest, args *parsedTraceArgs) *mcplib.CallToolResult {
	if pr := request.GetString("precedent_ref", ""); pr != "" {
		id, parseErr := uuid.Parse(pr)
		if parseErr == nil && id == uuid.Nil {
			parseErr = errors.New("UUID cannot be nil")
		}
		if parseErr == nil {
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
	sessionID, _ := decisionSession(ctx)
	serverCtx := map[string]any{}
	clientCtx := map[string]any{}

	if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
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
			if project := model.ProjectFromRemote(repoURL); project != "" {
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

	agentContext, rejection, err := s.decisionSvc.TraceContext(ctx, orgID, claims, serverCtx, clientCtx, "")
	if err != nil {
		s.logger.Error("project validation failed", "error", err)
		return nil, nil, errorResult("project validation failed, retry the trace")
	}
	if rejection != "" {
		return nil, nil, errorResult(rejection)
	}
	return sessionID, agentContext, nil
}
