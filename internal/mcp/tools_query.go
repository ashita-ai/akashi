package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/pendingassess"
	"github.com/ashita-ai/akashi/internal/storage"
)

func (s *Server) handleQuery(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}

	query := request.GetString("query", "")
	limit := request.GetInt("limit", 10)
	full := request.GetString("format", "concise") == "full"
	filters := model.QueryFilters{Project: s.resolveProjectFilter(ctx, request)}
	if confMin := float32(request.GetFloat("confidence_min", 0)); confMin > 0 {
		filters.ConfidenceMin = &confMin
	}

	// Search only accepts confidence and project. Structured filters apply
	// when retrieving recent decisions without a search string.
	if query == "" {
		if agentID := request.GetString("agent_id", ""); agentID != "" {
			filters.AgentIDs = []string{agentID}
		}
		if dt := strings.ToLower(strings.TrimSpace(request.GetString("decision_type", ""))); dt != "" {
			filters.DecisionType = &dt
		}
		if outcome := request.GetString("outcome", ""); outcome != "" {
			filters.Outcome = &outcome
		}
		if _, supplied := request.GetArguments()["session_id"]; supplied {
			sid, err := uuid.Parse(request.GetString("session_id", ""))
			if err != nil {
				return errorResult("session_id must be a valid UUID"), nil
			}
			filters.SessionID = &sid
		}
		if tool := request.GetString("tool", ""); tool != "" {
			filters.Tool = &tool
		}
		if m := request.GetString("model", ""); m != "" {
			filters.Model = &m
		}
	}

	granted, err := authz.LoadGrantedSet(ctx, s.db, claims, s.grantCache)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}
	if !authz.ScopeAgents(&filters, granted) {
		return queryResponse([]any{}, 0), nil
	}

	// Scope before ranking, counting and pagination. Also check each returned
	// owner against the same grant set in case a search index is stale.
	var rows []model.Decision
	var hits []model.SearchResult
	var total int
	if query != "" {
		hits, err = s.decisionSvc.SearchScoped(ctx, orgID, query, true, filters, limit, granted)
		if err != nil {
			return errorResult(fmt.Sprintf("search failed: %v", err)), nil
		}
		total = len(hits)
	} else {
		req := model.QueryRequest{
			Filters: filters, OrderBy: "valid_from", OrderDir: "desc",
			Limit: limit, Offset: request.GetInt("offset", 0),
		}
		if full {
			req.Include = []string{"alternatives"}
		}
		rows, total, err = s.decisionSvc.Query(ctx, orgID, req)
		if err != nil {
			return errorResult(fmt.Sprintf("query failed: %v", err)), nil
		}
	}

	// Use a common page of decision pointers so full search results retain
	// their scores and receive the same visible counts as structured rows.
	page := make([]*model.Decision, 0, len(rows)+len(hits))
	for i := range rows {
		page = append(page, &rows[i])
	}
	for i := range hits {
		page = append(page, &hits[i].Decision)
	}
	visible := make([]*model.Decision, 0, len(page))
	for _, d := range page {
		if granted == nil || granted[d.AgentID] {
			visible = append(visible, d)
		}
	}
	if len(visible) != len(page) {
		total = len(visible)
	}
	vector := len(hits) > 0 && hits[0].QdrantRank > 0
	if err := s.decisionSvc.EnrichHistoryPage(ctx, orgID, visible, granted, vector); err != nil {
		return errorResult(err.Error()), nil
	}
	items := make([]any, 0, len(visible))
	for i, d := range page {
		if granted != nil && !granted[d.AgentID] {
			continue
		}
		switch {
		case query != "" && full:
			items = append(items, &hits[i])
		case query != "":
			items = append(items, compact.SearchResult(hits[i]))
		case full:
			items = append(items, d)
		default:
			items = append(items, compact.Decision(*d))
		}
	}
	return queryResponse(items, total), nil
}

func queryResponse(items []any, total int) *mcplib.CallToolResult {
	data, err := json.Marshal(map[string]any{"decisions": items, "total": total})
	if err != nil {
		return errorResult("could not encode query results")
	}
	return mcplib.NewToolResultText(string(data))
}

func (s *Server) handleConflicts(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	orgID := ctxutil.OrgIDFromContext(ctx)
	claims := ctxutil.ClaimsFromContext(ctx)

	if claims == nil {
		return errorResult("authentication required"), nil
	}

	limit := min(100, max(1, request.GetInt("limit", 10)))
	format := request.GetString("format", "concise")

	// Build group filters. Default to showing only groups with open conflicts,
	// since that's the actionable signal. Pass status="all" to see everything,
	// or status="resolved"/"false_positive" to narrow differently.
	statusFilter := request.GetString("status", "")
	groupFilters := storage.ConflictGroupFilters{}
	if statusFilter == "" {
		statusFilter = "open"
	}
	if statusFilter != "all" {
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

	granted, err := authz.LoadGrantedSet(ctx, s.db, claims, nil)
	if err != nil {
		return errorResult(fmt.Sprintf("authorization check failed: %v", err)), nil
	}
	groupFilters.Granted = granted
	// Fetch one extra group in the same scoped snapshot. Apply the
	// response limit only after the final grant check.
	groups, err := s.db.ListConflictGroups(ctx, orgID, groupFilters, limit+1, 0)
	if err != nil {
		return errorResult(fmt.Sprintf("list conflict groups failed: %v", err)), nil
	}

	// Access filtering: when authz is active (granted != nil), keep only groups
	// with a non-nil representative whose participating agents are all accessible.
	if len(groups) > 0 {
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

	more := len(groups) > limit
	if more {
		groups = groups[:limit]
	}
	open := 0
	for _, g := range groups {
		open += g.OpenCount
	}
	// An empty result should explain scope without exposing a resolved
	// alias, local directory or remote URL.
	scope := "all"
	if groupFilters.Project != nil {
		scope = "explicit"
		if request.GetString("project", "") == "" {
			scope = "inferred"
		}
	}
	payload := map[string]any{
		"conflicts": groups, "total": len(groups), "has_more": more,
		"open_pairs_in_groups": open, "project_scope": scope, "status_filter": statusFilter,
	}
	if warning := storage.ConflictScoringWarning(ctx, s.db, orgID, groupFilters); warning != "" {
		payload["scoring_warning"] = warning
	}
	if format != "full" {
		items := make([]map[string]any, len(groups))
		for i, g := range groups {
			items[i] = compact.ConflictGroup(g)
		}
		payload["conflicts"] = items
	}

	resultData, err := json.Marshal(payload)
	if err != nil {
		return errorResult("could not encode conflict groups"), nil
	}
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

type pendingDecision struct {
	model.PendingAssessment
	ConflictCount int    `json:"conflict_count,omitempty"`
	ContextNote   string `json:"context_note,omitempty"`
}

// The queue defaults to the caller. Review context can include any
// visible counterpart, even when the queue is limited to one author.
func (s *Server) handlePendingAssessments(ctx context.Context, request mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	claims := ctxutil.ClaimsFromContext(ctx)
	if claims == nil {
		return errorResult("authentication required"), nil
	}
	if s.pendingAssessor == nil {
		return mcplib.NewToolResultText(`{"decisions":[],"count":0,"hint":"pending-assessment prompting is not configured on this server"}`), nil
	}

	orgID := ctxutil.OrgIDFromContext(ctx)
	requested := request.GetString("agent_id", "")
	in := pendingassess.ListInput{
		AgentIDs:     []string{claims.AgentID},
		DecisionType: strings.ToLower(strings.TrimSpace(request.GetString("decision_type", ""))),
		Limit:        request.GetInt("limit", 0),
	}
	var granted map[string]bool
	var err error
	if requested != "" {
		granted, err = authz.LoadGrantedSet(ctx, s.db, claims, s.grantCache)
		if err != nil {
			s.logger.Warn("pending assessments: authorization", "error", err)
			return errorResult("authorization check failed"), nil
		}
		var filter model.QueryFilters
		if requested != "*" {
			filter.AgentIDs = []string{requested}
		}
		if authz.ScopeAgents(&filter, granted) {
			in.AgentIDs = filter.AgentIDs
		} else {
			in.AgentIDs = []string{} // nil would select every author
		}
	}
	in.Project = s.resolveProjectFilter(ctx, request)
	rows, err := s.pendingAssessor.ListPending(ctx, orgID, in)
	if err != nil {
		s.logger.Warn("pending assessments: lookup", "error", err)
		return errorResult("pending-assessment lookup failed"), nil
	}

	var signals map[uuid.UUID]storage.ConflictSignals
	if len(rows) > 0 {
		// Reading the caller's own queue does not depend on reading grants.
		if requested == "" {
			granted, err = authz.LoadGrantedSet(ctx, s.db, claims, s.grantCache)
		}
		if err == nil {
			ids := make([]uuid.UUID, len(rows))
			for i, row := range rows {
				ids[i] = row.DecisionID
			}
			signals, err = s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
		}
		if err != nil {
			s.logger.Warn("pending assessments: conflict history", "error", err)
		}
	}
	return pendingAssessmentResult(rows, signals, err != nil), nil
}

func pendingAssessmentResult(rows []model.PendingAssessment, signals map[uuid.UUID]storage.ConflictSignals, unavailable bool) *mcplib.CallToolResult {
	items := make([]pendingDecision, len(rows))
	for i, row := range rows {
		items[i].PendingAssessment = row
		if !unavailable {
			sig := signals[row.DecisionID]
			items[i].ConflictCount = sig.Open
			items[i].ContextNote = pendingReviewNote(sig)
		}
	}
	payload := map[string]any{"decisions": items, "count": len(items)}
	if len(items) > 0 {
		hint := "Use akashi_assess only for observed outcomes. Describe the evidence in notes. A review alone is not evidence. Leave unknowns pending."
		if unavailable {
			payload["conflicts_unavailable"] = true
			hint = "Conflict history unavailable. " + hint
		}
		payload["hint"] = hint
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return errorResult("could not encode pending assessments")
	}
	return mcplib.NewToolResultText(string(data))
}

// A review describes a choice. Only observed results can validate it.
// Omit endorsements, hidden blockers and any counterpart identifiers.
func pendingReviewNote(sig storage.ConflictSignals) string {
	var notes []string
	if sig.Fate.Lost > 0 {
		notes = append(notes, "Overridden in review.")
	}
	if sig.Open > 0 {
		notes = append(notes, "Open conflict.")
	}
	if sig.Fate.ResolvedNoWinner > 0 {
		notes = append(notes, "A conflict closed without a winner.")
	}
	return strings.Join(notes, " ")
}
