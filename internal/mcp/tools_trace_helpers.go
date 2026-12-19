package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/suggest"
)

const traceIdempotencyEndpoint = "MCP:akashi_trace"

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
	lookup, beginErr := s.db.BeginIdempotency(ctx, orgID, args.agentID, traceIdempotencyEndpoint, args.idemKey, payloadHash)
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
func (s *Server) formatTraceResponse(args parsedTraceArgs, result decisions.TraceResult) []byte {
	effectiveType := result.Decision.DecisionType
	if effectiveType == "" {
		effectiveType = args.decisionType
	}

	missing := s.traceReminders(effectiveType, args)

	responseMap := map[string]any{
		"run_id":      result.RunID,
		"decision_id": result.DecisionID,
		"status":      "recorded",
	}
	if effectiveType != args.decisionType {
		responseMap["decision_type_normalized"] = effectiveType
		responseMap["original_decision_type"] = args.decisionType
	}
	if len(missing) > 0 {
		responseMap["completeness_tips"] = missing
	}

	warnings := model.HighConfidenceWarnings(args.confidence, len(args.evidence), s.highConfidenceWarnThreshold)
	warnings = append(warnings, result.Warnings...)
	warnings = append(warnings, args.parseWarnings...)
	if len(warnings) > 0 {
		responseMap["warnings"] = warnings
	}
	resultData, _ := json.Marshal(responseMap)
	return resultData
}

// Once the transaction commits, a disconnect must not discard its replay
// record. Match the bounded write and retry policy for HTTP mutations.
func (s *Server) completeTraceIdempotency(ctx context.Context, orgID uuid.UUID, agentID, idemKey string, resultData []byte) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var err error
retry:
	for _, delay := range [...]time.Duration{0, 50 * time.Millisecond, 100 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-writeCtx.Done():
				break retry
			}
		}
		err = s.db.CompleteIdempotency(writeCtx, orgID, agentID, traceIdempotencyEndpoint, idemKey, 200, json.RawMessage(resultData))
		if err == nil {
			return
		}
	}

	// Keep the existing fallback for persistent failures (#73). Completed
	// records survive cleanup if the database wrote the response but lost the ACK.
	s.logger.Error("failed to finalize MCP trace idempotency record — clearing key to unblock retries",
		"error", err, "org_id", orgID, "agent_id", agentID)
	s.clearTraceIdempotency(ctx, orgID, agentID, idemKey)
}

func (s *Server) clearTraceIdempotency(ctx context.Context, orgID uuid.UUID, agentID, idemKey string) {
	// A canceled request can itself be the reason the trace failed.
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.db.ClearInProgressIdempotency(clearCtx, orgID, agentID, traceIdempotencyEndpoint, idemKey); err != nil {
		s.logger.Error("failed to clear stuck MCP idempotency key",
			"error", err, "org_id", orgID, "agent_id", agentID)
	}
}

// Suggest verifiable sources, never a target length, score or citation quota.
// An explicit operator profile can request additional context.
func (s *Server) traceReminders(kind string, args parsedTraceArgs) []string {
	var tips []string
	profile := quality.ProfileFor(kind, s.completenessProfiles)
	_, configured := s.completenessProfiles[kind]
	if len(args.evidence) == 0 {
		// HighConfidenceWarnings already explains missing evidence above this threshold.
		if args.confidence <= s.highConfidenceWarnThreshold && (profile.MinEvidence > 0 || args.confidence > profile.MaxConfidenceNoEvidence) {
			tips = append(tips, "If available, link the source with evidence_files or evidence_urls.")
		}
	} else if configured && len(args.evidence) < profile.MinEvidence {
		tips = append(tips, "Include other sources you used, if available.")
	}
	if configured && profile.AlternativesExpected && len(args.alternatives) == 0 {
		tips = append(tips, "If you rejected an alternative, record why.")
	}
	if suggestion := suggest.DecisionType(kind, s.standardTypes, 3); suggestion != "" {
		tips = append(tips, fmt.Sprintf("Did you mean %q instead of %q?", suggestion, kind))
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
