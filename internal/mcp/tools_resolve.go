package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage"
)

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

	granted, err := authz.LoadGrantedSet(ctx, s.db, claims, nil)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}
	if granted != nil && (!granted[conflict.AgentA] || !granted[conflict.AgentB]) {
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
		Granted:       granted,
		ConflictID:    conflictID,
		ResolvedBy:    resolvedBy,
		ResNote:       &note,
		Audit:         conflictAudit,
		SupersedesIDs: supersedesIDs,
		Relationship:  "reconciles",
	})
	if err != nil {
		if errors.Is(err, storage.ErrReviewAccess) {
			return errorResult("insufficient permissions: you need access to every affected conflict"), nil
		}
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

	receipt := map[string]any{
		"conflict_id":       conflictID,
		"decision_id":       result.DecisionID,
		"decision_type":     decisionType,
		"status":            "resolved",
		"resolved_by":       resolvedBy,
		"supersedes":        supersedesIDs,
		"embedding_skipped": result.EmbeddingSkipped,
	}
	switch conflict.ScoringMethod {
	case "binding_v1", "binding_extracted_v1":
		receipt["warnings"] = []string{
			"Both original decisions are retired. The synthesis does not copy their bindings. " +
				"To check future decisions against the new settings, call akashi_trace in the same project " +
				"with explicit bindings encoded as a JSON array string of parameter and value pairs.",
		}
	}
	resultData, _ := json.MarshalIndent(receipt, "", "  ")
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
	allowed, err := authz.FilterConflicts(ctx, s.db, claims, []model.DecisionConflict{*conflict}, nil)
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
	// A group winner propagates to every open pair. An unrelated decision
	// by the same agent cannot justify resolving this group. Scope membership
	// in storage so a later page is just as eligible as the representative.
	var winningAgent *string
	if winningDecisionID != nil {
		open := "open"
		members, err := s.db.ListConflicts(ctx, orgID, storage.ConflictFilters{
			GroupID: &groupID, DecisionID: winningDecisionID, Status: &open,
		}, 1, 0)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to check winning decision membership: %v", err)), nil
		}
		if len(members) == 0 {
			return errorResult("winning_decision_id not found in this group or not a participant in an open conflict"), nil
		}
		if members[0].AgentA == members[0].AgentB {
			return errorResult("both decisions belong to the same agent. Resolve each conflict by its individual conflict ID to choose a winner"), nil
		}
		// Read ownership from the current decision. Older conflict rows
		// may have sorted agent names independently of decision IDs.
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

	if winningDecisionID != nil {
		audit.Metadata["winning_decision_id"] = winningDecisionID.String()
	}

	affected, err := s.db.ResolveConflictGroup(ctx, groupID, orgID, status, resolvedBy, resolutionNote, winningAgent, resolutionLabel, audit)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return errorResult("conflict not found (no scored_conflict or conflict_group matches this ID)"), nil
		}
		if errors.Is(err, storage.ErrWinningAgentNotInGroup) {
			return errorResult("winning_decision_id belongs to an agent that is not a participant in this conflict group"), nil
		}
		if errors.Is(err, storage.ErrReviewScopeConflict) {
			return errorResult("This group spans projects. Resolve each pair using its individual conflict ID."), nil
		}
		if errors.Is(err, storage.ErrRevisedDecisions) {
			return errorResult(fmt.Sprintf("cannot resolve group: %v", err)), nil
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
