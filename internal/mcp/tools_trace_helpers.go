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

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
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
func (s *Server) formatTraceResponse(ctx context.Context, args parsedTraceArgs, agentContext map[string]any, result decisions.TraceResult) []byte {
	effectiveType := result.Decision.DecisionType
	if effectiveType == "" {
		effectiveType = args.decisionType
	}

	// Consume the hint even on a replacement. A trace cannot cite the same
	// decision it supersedes, and a later trace must not inherit the reminder.
	missedHint := false
	if session := mcpserver.ClientSessionFromContext(ctx); session != nil && session.SessionID() != "" {
		missedHint = s.checkCache.TakeHint(session.SessionID()) && args.precedentRef == nil && args.supersedesID == nil
	}

	hasModel := extractAgentContextString(agentContext, "model") != ""
	missing := computeMissingFields(
		effectiveType, args.outcome, args.confidence, args.reasoningPtr,
		args.alternatives, args.evidence, !missedHint,
		hasModel, args.task != "", s.standardTypes, s.completenessProfiles,
	)

	responseMap := map[string]any{
		"run_id":             result.RunID,
		"decision_id":        result.DecisionID,
		"status":             "recorded",
		"completeness_score": fmt.Sprintf("%.0f%%", result.Decision.CompletenessScore*100),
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
	if missedHint {
		responseMap["precedent_ref_missed"] = true
	}

	reasoningLen := len(strings.TrimSpace(args.reasoning))
	confAdj := quality.AdjustConfidence(args.confidence, len(args.evidence), len(args.alternatives), reasoningLen)
	if confAdj.WasAdjusted {
		responseMap["confidence_adjusted"] = true
		responseMap["original_confidence"] = formatTraceConfidence(confAdj.Original)
		responseMap["stored_confidence"] = formatTraceConfidence(confAdj.Adjusted)
		responseMap["confidence_reasons"] = confAdj.Reasons
	}

	resultData, _ := json.Marshal(responseMap)
	return resultData
}

// Keep the conventional two decimals on receipts without rounding a
// finer score up to a threshold the decision would fail to meet.
func formatTraceConfidence(score float32) string {
	s := strconv.FormatFloat(float64(score), 'f', -1, 32)
	if _, fraction, _ := strings.Cut(s, "."); len(fraction) < 2 {
		return fmt.Sprintf("%.2f", score)
	}
	return s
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
func computeMissingFields(decisionType, outcome string, confidence float32, reasoning *string, alternatives []model.TraceAlternative, evidence []model.TraceEvidence, skipPrecedentTip, hasModel, hasTask bool, standardTypes map[string]bool, completenessProfiles map[string]quality.CompletenessProfile) []string {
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
	if !skipPrecedentTip {
		gain := quality.PrecedentGain(false)
		tips = append(tips, fmt.Sprintf("Set precedent_ref to the akashi_check hint only if this decision built on it (+%d%%)", pctGain(gain)))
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
