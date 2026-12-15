package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
)

// ---------------------------------------------------------------------------
// Lightweight mock storage.Store for fast, deterministic MCP unit tests
// ---------------------------------------------------------------------------

type mcpMockStore struct {
	storage.Store // embed interface; unimplemented methods panic if unexpectedly called

	agents                map[string]model.Agent
	grantedAgents         map[string]bool
	hasWildcard           bool
	decisions             []model.Decision
	sessionDecisions      map[uuid.UUID][]model.Decision
	conflicts             map[uuid.UUID]*model.DecisionConflict
	groupConflicts        map[uuid.UUID][]model.DecisionConflict
	conflictGroups        []model.ConflictGroup
	lastGroupFilters      storage.ConflictGroupFilters
	updateConflictCalls   int
	resolveGroupCalls     int
	adjudicateCalls       int
	lastAdjudicateParams  storage.CreateTraceParams
	adjudicateErr         error
	createTraceDecision   *model.Decision
	lastTraceParams       storage.CreateTraceParams
	createAssessmentErr   error
	resolveTypeAlias      map[string]string
	hasAnyProjects        bool
	projectExists         map[string]bool
	resolveProjectAliases map[string]string
}

func newMCPMockStore() *mcpMockStore {
	return &mcpMockStore{
		agents:                make(map[string]model.Agent),
		grantedAgents:         make(map[string]bool),
		sessionDecisions:      make(map[uuid.UUID][]model.Decision),
		conflicts:             make(map[uuid.UUID]*model.DecisionConflict),
		groupConflicts:        make(map[uuid.UUID][]model.DecisionConflict),
		resolveTypeAlias:      make(map[string]string),
		projectExists:         make(map[string]bool),
		resolveProjectAliases: make(map[string]string),
	}
}

func (m *mcpMockStore) GetAgentByAgentID(_ context.Context, _ uuid.UUID, agentID string) (model.Agent, error) {
	if a, ok := m.agents[agentID]; ok {
		return a, nil
	}
	return model.Agent{}, storage.ErrNotFound
}

func (m *mcpMockStore) CreateAgentWithAudit(_ context.Context, agent model.Agent, _ storage.MutationAuditEntry) (model.Agent, error) {
	m.agents[agent.AgentID] = agent
	return agent, nil
}

func (m *mcpMockStore) HasAccess(_ context.Context, _ uuid.UUID, _ uuid.UUID, _, resourceID, _ string) (bool, error) {
	if resourceID == "*" {
		return m.hasWildcard, nil
	}
	return m.grantedAgents[resourceID], nil
}

func (m *mcpMockStore) ListGrantedAgentIDs(_ context.Context, _ uuid.UUID, _ uuid.UUID, selfAgentID string) (map[string]bool, error) {
	out := make(map[string]bool, len(m.grantedAgents)+1)
	if selfAgentID != "" {
		out[selfAgentID] = true
	}
	for k, v := range m.grantedAgents {
		out[k] = v
	}
	return out, nil
}

func (m *mcpMockStore) PrecedentExists(_ context.Context, orgID, id uuid.UUID, granted map[string]bool) (bool, error) {
	for _, d := range m.decisions {
		if d.OrgID == orgID && d.ID == id && d.Outcome != model.ErasedSentinel {
			return granted == nil || granted[d.AgentID], nil
		}
	}
	return false, nil
}

func (m *mcpMockStore) ResolveDecisionTypeAlias(_ context.Context, _ uuid.UUID, alias string) (string, error) {
	return m.resolveTypeAlias[alias], nil
}

func (m *mcpMockStore) CreateDecisionTypeAlias(_ context.Context, _ uuid.UUID, _, _, _ string) error {
	return nil
}

func (m *mcpMockStore) ResolveProjectAlias(_ context.Context, _ uuid.UUID, alias string) (string, error) {
	return m.resolveProjectAliases[alias], nil
}

func (m *mcpMockStore) ProjectKnownOrFirst(_ context.Context, _ uuid.UUID, project string) (bool, error) {
	return !m.hasAnyProjects || m.projectExists[project], nil
}

func (m *mcpMockStore) HasAnyProjects(_ context.Context, _ uuid.UUID) (bool, error) {
	return m.hasAnyProjects, nil
}

func (m *mcpMockStore) Notify(_ context.Context, _, _ string) error { return nil }

func (m *mcpMockStore) CreateTraceTx(_ context.Context, params storage.CreateTraceParams) (model.AgentRun, model.Decision, error) {
	m.lastTraceParams = params
	d := params.Decision
	d.ID = uuid.New()
	d.AgentID = params.AgentID
	if m.createTraceDecision != nil {
		d = *m.createTraceDecision
	}
	return model.AgentRun{ID: uuid.New()}, d, nil
}

func (m *mcpMockStore) CreateTraceAndAdjudicateConflictTx(_ context.Context, traceParams storage.CreateTraceParams, _ storage.AdjudicateConflictInTraceParams) (model.AgentRun, model.Decision, error) {
	m.adjudicateCalls++
	m.lastAdjudicateParams = traceParams
	if m.adjudicateErr != nil {
		return model.AgentRun{}, model.Decision{}, m.adjudicateErr
	}
	d := traceParams.Decision
	d.ID = uuid.New()
	d.AgentID = traceParams.AgentID
	return model.AgentRun{ID: uuid.New()}, d, nil
}

func (m *mcpMockStore) QueryDecisions(_ context.Context, _ uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error) {
	if req.Filters.SessionID != nil {
		decs := m.sessionDecisions[*req.Filters.SessionID]
		return decs, len(decs), nil
	}
	return m.decisions, len(m.decisions), nil
}

func (m *mcpMockStore) GetDecisionsByAgent(_ context.Context, _ uuid.UUID, agentID string, _, _ int, _, _ *time.Time) ([]model.Decision, int, error) {
	var out []model.Decision
	for _, d := range m.decisions {
		if d.AgentID == agentID {
			out = append(out, d)
		}
	}
	return out, len(out), nil
}

func (m *mcpMockStore) ListConflictGroups(_ context.Context, _ uuid.UUID, filters storage.ConflictGroupFilters, _, _ int) ([]model.ConflictGroup, error) {
	m.lastGroupFilters = filters
	return m.conflictGroups, nil
}

func (m *mcpMockStore) GetConflict(_ context.Context, id, _ uuid.UUID) (*model.DecisionConflict, error) {
	if c, ok := m.conflicts[id]; ok {
		return c, nil
	}
	return nil, nil
}

func (m *mcpMockStore) ListConflicts(_ context.Context, _ uuid.UUID, filters storage.ConflictFilters, _, _ int) ([]model.DecisionConflict, error) {
	if filters.GroupID != nil {
		var out []model.DecisionConflict
		for _, c := range m.groupConflicts[*filters.GroupID] {
			if filters.Status != nil && c.Status != *filters.Status {
				continue
			}
			if id := filters.DecisionID; id != nil && *id != c.DecisionAID && *id != c.DecisionBID {
				continue
			}
			out = append(out, c)
		}
		return out, nil
	}
	return nil, nil
}

func (m *mcpMockStore) UpdateConflictStatusWithAudit(_ context.Context, _, _ uuid.UUID, _, _ string, _ *string, _ *uuid.UUID, _ *string, _ storage.MutationAuditEntry) (string, error) {
	m.updateConflictCalls++
	return "open", nil
}

func (m *mcpMockStore) ResolveConflictGroup(_ context.Context, _, _ uuid.UUID, _, _ string, _ *string, _ *string, _ *string, _ storage.MutationAuditEntry) (int, error) {
	m.resolveGroupCalls++
	return 1, nil
}

func (m *mcpMockStore) CreateAssessment(_ context.Context, _ uuid.UUID, a model.DecisionAssessment) (model.DecisionAssessment, error) {
	if m.createAssessmentErr != nil {
		return model.DecisionAssessment{}, m.createAssessmentErr
	}
	a.ID = uuid.New()
	a.CreatedAt = time.Now().UTC()
	return a, nil
}

func (m *mcpMockStore) IsDuplicateKey(_ error) bool { return false }

func newUnitMCPServer(ms *mcpMockStore) (*Server, *decisions.Service) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := decisions.New(ms, embedding.NewNoopProvider(3), nil, logger, nil)
	srv := New(ms, svc, nil, logger, "test", 0.85, nil)
	return srv, svc
}

func unitClaimsCtx(agentID string, role model.AgentRole) context.Context {
	c := &auth.Claims{
		AgentID: agentID,
		OrgID:   uuid.Nil,
		Role:    role,
	}
	c.Subject = uuid.New().String()
	return ctxutil.WithClaims(context.Background(), c)
}

type fakeClientSession struct {
	id string
}

func (f fakeClientSession) SessionID() string                                      { return f.id }
func (f fakeClientSession) NotificationChannel() chan<- mcplib.JSONRPCNotification { return nil }
func (f fakeClientSession) Initialize()                                            {}
func (f fakeClientSession) Initialized() bool                                      { return true }
func (f fakeClientSession) GetClientInfo() mcplib.Implementation                   { return mcplib.Implementation{} }
func (f fakeClientSession) SetClientInfo(mcplib.Implementation)                    {}
func (f fakeClientSession) GetClientCapabilities() mcplib.ClientCapabilities {
	return mcplib.ClientCapabilities{}
}
func (f fakeClientSession) SetClientCapabilities(mcplib.ClientCapabilities) {}

func withSession(ctx context.Context, sessionID string) context.Context {
	s := mcpserver.NewMCPServer("test", "0.0.1")
	return s.WithContext(ctx, fakeClientSession{id: sessionID})
}

func toolResultText(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	require.NotNil(t, res)
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			return tc.Text
		}
	}
	t.Fatal("no text content in CallToolResult")
	return ""
}

// ---------------------------------------------------------------------------
// 1. P0-3: Authentication, Role & Grant Checks
// ---------------------------------------------------------------------------

func TestAuth_NilClaimsRejectedOnStatsAndResources(t *testing.T) {
	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)
	ctx := context.Background()

	res, err := srv.handleStats(ctx, mcplib.CallToolRequest{})
	require.NoError(t, err)
	require.True(t, res.IsError)
	assert.Contains(t, toolResultText(t, res), "authentication required")

	_, err = srv.handleSessionCurrent(ctx, mcplib.ReadResourceRequest{
		Params: mcplib.ReadResourceParams{URI: "akashi://session/current"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication required")

	_, err = srv.handleDecisionsRecent(ctx, mcplib.ReadResourceRequest{
		Params: mcplib.ReadResourceParams{URI: "akashi://decisions/recent"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication required")

	_, err = srv.handleAgentHistory(ctx, mcplib.ReadResourceRequest{
		Params: mcplib.ReadResourceParams{URI: "akashi://agent/agent-a/history"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication required")
}

func TestAuth_ReaderRoleDeniedOnWriteTools(t *testing.T) {
	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)
	readerCtx := unitClaimsCtx("reader-1", model.RoleReader)

	t.Run("akashi_trace", func(t *testing.T) {
		res, err := srv.handleTrace(readerCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"decision_type": "architecture",
				"outcome":       "chose Redis",
				"confidence":    0.8,
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
	})

	t.Run("akashi_assess", func(t *testing.T) {
		res, err := srv.handleAssess(readerCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"decision_id": uuid.New().String(),
				"outcome":     "correct",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
	})

	t.Run("akashi_resolve", func(t *testing.T) {
		res, err := srv.handleResolve(readerCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": uuid.New().String(),
				"status":      "false_positive",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
	})

	t.Run("akashi_reconcile", func(t *testing.T) {
		res, err := srv.handleReconcile(readerCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": uuid.New().String(),
				"outcome":     "synthesized choice",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
	})
}

func TestResolveGroupRequiresUnambiguousOpenWinner(t *testing.T) {
	for _, tc := range []struct {
		name, status, agentB, want string
		unrelated                  bool
	}{
		{"not a group decision", "open", "beta", "not found in this group", true},
		{"already resolved", "resolved", "beta", "open conflict", false},
		{"same agent on both sides", "open", "alpha", "individual conflict ID", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := newMCPMockStore()
			groupID, winner := uuid.New(), uuid.New()
			member := model.DecisionConflict{
				ID: uuid.New(), GroupID: &groupID, Status: tc.status,
				AgentA: "alpha", AgentB: tc.agentB, DecisionAID: winner, DecisionBID: uuid.New(),
			}
			ms.groupConflicts[groupID] = []model.DecisionConflict{member}
			if tc.unrelated {
				winner = uuid.New()
			}
			srv, _ := newUnitMCPServer(ms)
			res, err := srv.handleResolve(unitClaimsCtx("admin", model.RoleAdmin), mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{Arguments: map[string]any{
					"conflict_id": groupID.String(), "status": "resolved", "winning_decision_id": winner.String(),
				}},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			assert.Contains(t, toolResultText(t, res), tc.want)
			assert.Zero(t, ms.resolveGroupCalls)
			assert.Zero(t, ms.updateConflictCalls)
		})
	}
}

func TestAuth_ResolveAndReconcileEnforceConflictGrants(t *testing.T) {
	ms := newMCPMockStore()
	conflictID := uuid.New()
	groupID := uuid.New()
	c := model.DecisionConflict{
		ID:          conflictID,
		GroupID:     &groupID,
		DecisionAID: uuid.New(),
		DecisionBID: uuid.New(),
		AgentA:      "agent-alpha",
		AgentB:      "agent-beta",
		Status:      "open",
	}
	ms.conflicts[conflictID] = &c
	ms.groupConflicts[groupID] = []model.DecisionConflict{c}
	ms.agents["agent-gamma"] = model.Agent{AgentID: "agent-gamma", Role: model.RoleAgent}

	srv, _ := newUnitMCPServer(ms)
	// Non-admin agent with no grants to agent-alpha or agent-beta.
	gammaCtx := unitClaimsCtx("agent-gamma", model.RoleAgent)

	t.Run("resolve single conflict denied without grant", func(t *testing.T) {
		res, err := srv.handleResolve(gammaCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": conflictID.String(),
				"status":      "false_positive",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
		assert.Equal(t, 0, ms.updateConflictCalls, "must not mutate conflict before authz passes")
	})

	t.Run("resolve conflict group denied without grant", func(t *testing.T) {
		res, err := srv.handleResolve(gammaCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": groupID.String(),
				"status":      "false_positive",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
		assert.Equal(t, 0, ms.resolveGroupCalls, "must not mutate conflict group before authz passes")
	})

	t.Run("reconcile conflict denied without grant", func(t *testing.T) {
		res, err := srv.handleReconcile(gammaCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": conflictID.String(),
				"outcome":     "synthesized approach",
			}},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolResultText(t, res), "insufficient permissions")
		assert.Equal(t, 0, ms.adjudicateCalls)
	})

	t.Run("resolve and reconcile allowed once grants exist for both agents", func(t *testing.T) {
		ms.grantedAgents["agent-alpha"] = true
		ms.grantedAgents["agent-beta"] = true

		res, err := srv.handleResolve(gammaCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": conflictID.String(),
				"status":      "false_positive",
			}},
		})
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(t, res))
		assert.Equal(t, 1, ms.updateConflictCalls)

		res2, err := srv.handleReconcile(gammaCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{
				"conflict_id": conflictID.String(),
				"outcome":     "synthesized approach after grant",
			}},
		})
		require.NoError(t, err)
		require.False(t, res2.IsError, toolResultText(t, res2))
		assert.Equal(t, 1, ms.adjudicateCalls)
	})
}

// ---------------------------------------------------------------------------
// 2. handleConflicts SQL Filtering & Nil Representative AuthZ
// ---------------------------------------------------------------------------

func TestHandleConflicts_PushesFiltersIntoSQLAndNormalizesType(t *testing.T) {
	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)

	res, err := srv.handleConflicts(unitClaimsCtx("admin-1", model.RoleAdmin), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_type": "  ArChiTeCtUrE  ",
			"severity":      "  HIGH ",
			"category":      " Strategic ",
			"project":       "akashi",
			"agent_id":      "agent-1",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)

	require.NotNil(t, ms.lastGroupFilters.DecisionType)
	assert.Equal(t, "architecture", *ms.lastGroupFilters.DecisionType)
	require.NotNil(t, ms.lastGroupFilters.Severity)
	assert.Equal(t, "high", *ms.lastGroupFilters.Severity)
	require.NotNil(t, ms.lastGroupFilters.Category)
	assert.Equal(t, "strategic", *ms.lastGroupFilters.Category)
	require.NotNil(t, ms.lastGroupFilters.Project)
	assert.Equal(t, "akashi", *ms.lastGroupFilters.Project)
	require.NotNil(t, ms.lastGroupFilters.AgentID)
	assert.Equal(t, "agent-1", *ms.lastGroupFilters.AgentID)
}

func TestHandleConflicts_AuthzDeniesNilRepresentative(t *testing.T) {
	ms := newMCPMockStore()
	ms.conflictGroups = []model.ConflictGroup{
		{
			ID:             uuid.New(),
			AgentA:         "agent-1",
			AgentB:         "agent-1",
			DecisionType:   "architecture",
			Representative: nil, // must be denied when authz filtering is active
		},
		{
			ID:           uuid.New(),
			AgentA:       "agent-1",
			AgentB:       "agent-1",
			DecisionType: "architecture",
			Representative: &model.DecisionConflict{
				ID:     uuid.New(),
				AgentA: "agent-1",
				AgentB: "agent-1",
			},
		},
	}
	srv, _ := newUnitMCPServer(ms)

	res, err := srv.handleConflicts(unitClaimsCtx("agent-1", model.RoleAgent), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{"project": "*"}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)

	var resp struct {
		Conflicts []map[string]any `json:"conflicts"`
		Total     int              `json:"total"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &resp))
	assert.Equal(t, 1, resp.Total, "nil-representative group must be denied under active authz filtering")
}

// ---------------------------------------------------------------------------
// 3. A receipt requires a committed assessment and outcome score
// ---------------------------------------------------------------------------

func TestHandleAssess_RequiresCommittedScore(t *testing.T) {
	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)

	res, err := srv.handleAssess(unitClaimsCtx("agent-1", model.RoleAgent), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_id": uuid.New().String(),
			"outcome":     "correct",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Contains(t, toolResultText(t, res), "assessment_id")
	ms.createAssessmentErr = fmt.Errorf("score write failed")
	res2, err := srv.handleAssess(unitClaimsCtx("agent-1", model.RoleAgent), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_id": uuid.New().String(),
			"outcome":     "correct",
		}},
	})
	require.NoError(t, err)
	require.True(t, res2.IsError)
	assert.NotContains(t, toolResultText(t, res2), "assessment_id")
}

// ---------------------------------------------------------------------------
// 4. handleReconcile: group ID, project inheritance, gate bypass, superseded err
// ---------------------------------------------------------------------------

func TestHandleReconcile_GroupID_ProjectInheritance_And_GateBypass(t *testing.T) {
	ms := newMCPMockStore()
	proj := "akashi"
	groupID := uuid.New()
	conflictID := uuid.New()
	c := model.DecisionConflict{
		ID:          conflictID,
		GroupID:     &groupID,
		DecisionAID: uuid.New(),
		DecisionBID: uuid.New(),
		AgentA:      "agent-a",
		AgentB:      "agent-b",
		ProjectA:    &proj,
		ProjectB:    &proj,
		Status:      "open",
	}
	ms.groupConflicts[groupID] = []model.DecisionConflict{c}
	ms.agents["admin-1"] = model.Agent{AgentID: "admin-1", Role: model.RoleAdmin}

	srv, svc := newUnitMCPServer(ms)
	// Configure strict reject-mode completeness gate that a reconciliation
	// trace (which cannot accept alternatives/evidence) would otherwise fail.
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode:      quality.GateModeReject,
		Threshold: 0.90,
	})

	// Pass the conflict_groups.id rather than scored_conflicts.id!
	res, err := srv.handleReconcile(unitClaimsCtx("admin-1", model.RoleAdmin), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"conflict_id": groupID.String(),
			"outcome":     "synthesized approach combining A and B",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(t, res))

	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &payload))
	assert.Equal(t, conflictID.String(), payload["conflict_id"], "should resolve group ID to representative conflict ID")

	// Verify inherited project and non-extreme confidence.
	serverCtx, ok := ms.lastAdjudicateParams.AgentContext["server"].(map[string]any)
	require.True(t, ok, "reconciliation decision should inherit server context with project")
	assert.Equal(t, "akashi", serverCtx["project"])
	assert.InDelta(t, 0.9, float64(ms.lastAdjudicateParams.Decision.Confidence), 0.2)
}

func TestHandleReconcile_BindingFollowUp(t *testing.T) {
	for _, method := range []string{"binding_v1", "binding_extracted_v1", "text_claims"} {
		t.Run(method, func(t *testing.T) {
			ms := newMCPMockStore()
			id := uuid.New()
			ms.conflicts[id] = &model.DecisionConflict{
				ID: id, Status: "open", ScoringMethod: method,
				AgentA: "agent-a", AgentB: "agent-b", DecisionAID: uuid.New(), DecisionBID: uuid.New(),
			}
			ms.agents["admin-1"] = model.Agent{AgentID: "admin-1", Role: model.RoleAdmin}
			srv, _ := newUnitMCPServer(ms)
			res, err := srv.handleReconcile(unitClaimsCtx("admin-1", model.RoleAdmin), mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{Arguments: map[string]any{
					"conflict_id": id.String(), "outcome": "Set the cache TTL to 5 minutes.",
				}},
			})
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(t, res))
			var receipt map[string]any
			require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &receipt))
			assert.Equal(t, "resolved", receipt["status"])
			assert.Len(t, receipt["supersedes"], 2)
			assert.Empty(t, ms.lastAdjudicateParams.Bindings)
			if method == "text_claims" {
				assert.NotContains(t, receipt, "warnings")
				return
			}
			warnings, ok := receipt["warnings"].([]any)
			require.True(t, ok)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "does not copy their bindings")
			assert.Contains(t, warnings[0], "akashi_trace in the same project")
			assert.Contains(t, warnings[0], "explicit bindings")
		})
	}
}

func TestInheritConflictProject(t *testing.T) {
	p1, p2 := "proj-a", "proj-b"
	assert.Equal(t, "proj-a", inheritConflictProject(&model.DecisionConflict{ProjectA: &p1, ProjectB: &p1}))
	assert.Equal(t, "proj-a", inheritConflictProject(&model.DecisionConflict{ProjectA: &p1, ProjectB: nil}))
	assert.Equal(t, "proj-b", inheritConflictProject(&model.DecisionConflict{ProjectA: nil, ProjectB: &p2}))
	assert.Equal(t, "", inheritConflictProject(&model.DecisionConflict{ProjectA: &p1, ProjectB: &p2}))
	assert.Equal(t, "", inheritConflictProject(&model.DecisionConflict{}))
}

func TestHandleReconcile_DistinguishesAlreadySupersededFromNotFound(t *testing.T) {
	ms := newMCPMockStore()
	conflictID := uuid.New()
	decA := uuid.New()
	ms.conflicts[conflictID] = &model.DecisionConflict{
		ID:          conflictID,
		DecisionAID: decA,
		DecisionBID: uuid.New(),
		AgentA:      "agent-a",
		AgentB:      "agent-b",
		Status:      "open",
	}
	ms.agents["admin-1"] = model.Agent{AgentID: "admin-1", Role: model.RoleAdmin}
	ms.adjudicateErr = fmt.Errorf("storage: superseded decision %s not found (or already superseded): %w", decA, storage.ErrNotFound)

	srv, _ := newUnitMCPServer(ms)
	res, err := srv.handleReconcile(unitClaimsCtx("admin-1", model.RoleAdmin), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"conflict_id": conflictID.String(),
			"outcome":     "synthesized approach",
		}},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	txt := toolResultText(t, res)
	assert.Contains(t, txt, "already been superseded")
	assert.NotContains(t, txt, "conflict not found")
}

// ---------------------------------------------------------------------------
// 5. Completeness Profiles (#765) & Exact Tip Math (#766)
// ---------------------------------------------------------------------------

func TestComputeMissingFields_CustomProfilesHonored(t *testing.T) {
	profiles, err := quality.ParseCompletenessProfiles(`{
		"architecture": {"min_evidence": 0, "alternatives_expected": false},
		"investigation": {"min_evidence": 2, "alternatives_expected": true}
	}`)
	require.NoError(t, err)

	longReasoning := strings.Repeat("detailed reasoning ", 8)

	// Overridden architecture suppresses alternatives and evidence tips.
	archTips := computeMissingFields("architecture", "chose Redis with 5min TTL", 0.7, &longReasoning, nil, nil, true, true, true, quality.DefaultStandardDecisionTypes, profiles)
	assert.Empty(t, archTips, "custom architecture profile should suppress alternatives and evidence tips")

	// Overridden investigation enables both alternatives and evidence tips.
	invTips := computeMissingFields("investigation", "root cause identified in pool", 0.7, &longReasoning, nil, nil, true, true, true, quality.DefaultStandardDecisionTypes, profiles)
	joined := strings.Join(invTips, "\n")
	assert.Contains(t, joined, "rejected alternatives")
	assert.Contains(t, joined, "Add evidence")
}

var tipPctPattern = regexp.MustCompile(`\+(\d+)%`)

func extractTipPct(t *testing.T, tip string) int {
	t.Helper()
	m := tipPctPattern.FindStringSubmatch(tip)
	require.Len(t, m, 2, "expected +N%% in tip: %q", tip)
	n, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	return n
}

func TestComputeMissingFields_EveryTipPercentageEqualsExactScoreDelta(t *testing.T) {
	longReasoning := strings.Repeat("r", 120)
	medReasoning := strings.Repeat("r", 70)
	shortReasoning := strings.Repeat("r", 30)
	tinyReasoning := "too short"
	substantiveRej := "this rejection reason is definitely longer than twenty chars"
	fullAlts := []model.TraceAlternative{
		{Label: "a1", RejectionReason: &substantiveRej},
		{Label: "a2", RejectionReason: &substantiveRej},
		{Label: "a3", RejectionReason: &substantiveRej},
	}
	fullEv := []model.TraceEvidence{
		{SourceType: "document", Content: "ev1"},
		{SourceType: "tool_output", Content: "ev2"},
	}

	type scenario struct {
		name           string
		decisionType   string
		before         model.TraceDecision
		beforeHasPrec  bool
		after          model.TraceDecision
		afterHasPrec   bool
		tipMatchSubstr string
	}

	cases := []scenario{
		{
			name:           "reasoning nil (architecture)",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Add reasoning",
		},
		{
			name:           "reasoning nil (planning — uniform scoring, not 65%)",
			decisionType:   "planning",
			before:         model.TraceDecision{DecisionType: "planning", Outcome: "split rollout into two phases", Confidence: 0.7},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "planning", Outcome: "split rollout into two phases", Confidence: 0.7, Reasoning: &longReasoning},
			afterHasPrec:   true,
			tipMatchSubstr: "Add reasoning",
		},
		{
			name:           "reasoning tiny <=20 chars",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &tinyReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Add reasoning",
		},
		{
			name:           "reasoning 30 chars (21-50 tier)",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &shortReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Expand reasoning",
		},
		{
			name:           "reasoning 70 chars (51-100 tier)",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &medReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Expand reasoning",
		},
		{
			name:           "0 substantive alternatives -> 3",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "rejected alternatives",
		},
		{
			name:           "1 substantive alternative -> 3",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts[:1], Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "rejected alternatives",
		},
		{
			name:           "2 substantive alternatives -> 3",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts[:2], Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "rejected alternatives",
		},
		{
			name:           "0 evidence -> 2",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Add evidence",
		},
		{
			name:           "1 evidence -> 2",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv[:1]},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Add 1 more evidence",
		},
		{
			name:           "confidence 1.0 -> 0.7",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 1.0, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Confidence is at an extreme",
		},
		{
			name:           "confidence 0.95 -> 0.7",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.95, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Confidence is at an extreme",
		},
		{
			name:           "precedent_ref absent -> present",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  false,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Set precedent_ref",
		},
		{
			name:           "short outcome <=20 chars -> concise",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: "use Redis", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Make outcome more specific",
		},
		{
			name:           "long outcome 350 chars -> concise",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: strings.Repeat("x", 350), Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Make outcome more concise",
		},
		{
			name:           "very long outcome 600 chars -> concise",
			decisionType:   "architecture",
			before:         model.TraceDecision{DecisionType: "architecture", Outcome: strings.Repeat("x", 600), Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			beforeHasPrec:  true,
			after:          model.TraceDecision{DecisionType: "architecture", Outcome: "chose Redis for sessions", Confidence: 0.7, Reasoning: &longReasoning, Alternatives: fullAlts, Evidence: fullEv},
			afterHasPrec:   true,
			tipMatchSubstr: "Make outcome more concise",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tips := computeMissingFields(
				tc.decisionType, tc.before.Outcome, tc.before.Confidence, tc.before.Reasoning,
				tc.before.Alternatives, tc.before.Evidence, tc.beforeHasPrec,
				true, true, quality.DefaultStandardDecisionTypes, nil,
			)
			var matched string
			for _, tip := range tips {
				if strings.Contains(tip, tc.tipMatchSubstr) {
					matched = tip
					break
				}
			}
			require.NotEmpty(t, matched, "expected tip containing %q in %v", tc.tipMatchSubstr, tips)

			statedPct := extractTipPct(t, matched)
			expectedDelta := quality.Score(tc.after, tc.afterHasPrec) - quality.Score(tc.before, tc.beforeHasPrec)
			expectedPct := int(math.Round(float64(expectedDelta) * 100))
			assert.Equal(t, expectedPct, statedPct, "tip %q stated +%d%% but actual Score delta is +%d%%", matched, statedPct, expectedPct)
		})
	}
}

func TestTraceReminderRequiresAnUnconsumedCitationHint(t *testing.T) {
	ms := newMCPMockStore()
	prior := uuid.New()
	ms.decisions = []model.Decision{{ID: prior, AgentID: "agent-1"}}
	ms.agents["agent-1"] = model.Agent{AgentID: "agent-1", Role: model.RoleAgent}
	srv, _ := newUnitMCPServer(ms)
	sid := uuid.NewString()
	ctx := withSession(unitClaimsCtx("agent-1", model.RoleAgent), sid)
	trace := func(outcome string, cite bool) string {
		t.Helper()
		args := map[string]any{"decision_type": "architecture", "outcome": outcome, "confidence": 0.7}
		if cite {
			args["precedent_ref"] = prior.String()
		}
		res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: args}})
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(t, res))
		return toolResultText(t, res)
	}
	assert.NotContains(t, trace("No recommendation was made", false), "precedent_ref")
	srv.checkCache.Store(sid, true)
	assert.NotContains(t, trace("Build on the recommended precedent", true), "precedent_ref_missed")
	assert.Equal(t, &prior, ms.lastTraceParams.Decision.PrecedentRef)
	assert.NotContains(t, trace("Independent decision after a citation", false), "precedent_ref")
	srv.checkCache.Store(sid, true)
	tip := trace("Review an earlier recommendation", false)
	assert.Contains(t, tip, "precedent_ref_missed")
	assert.Contains(t, tip, "only if this decision built on it")
	assert.NotContains(t, trace("One reminder per check", false), "precedent_ref")
}

func TestTraceReminderConsumedByReplacement(t *testing.T) {
	ms := newMCPMockStore()
	ms.agents["agent-1"] = model.Agent{AgentID: "agent-1", Role: model.RoleAgent}
	srv, _ := newUnitMCPServer(ms)
	sid := uuid.NewString()
	ctx := withSession(unitClaimsCtx("agent-1", model.RoleAgent), sid)
	srv.checkCache.Store(sid, true)
	res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
		"decision_type": "architecture", "outcome": "Replace the previous routing policy", "confidence": 0.7,
		"supersedes_id": uuid.NewString(),
	}}})
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(t, res))
	assert.NotContains(t, toolResultText(t, res), "precedent_ref")
	assert.False(t, srv.checkCache.TakeHint(sid), "a later trace should not inherit the reminder")
}

func TestTraceInvalidPrecedent(t *testing.T) {
	other := uuid.New()
	for name, id := range map[string]uuid.UUID{"zero": uuid.Nil, "missing": uuid.New(), "not granted": other} {
		t.Run(name, func(t *testing.T) {
			ms := newMCPMockStore()
			ms.agents["agent-1"] = model.Agent{AgentID: "agent-1", Role: model.RoleAgent}
			srv, _ := newUnitMCPServer(ms)
			ctx := unitClaimsCtx("agent-1", model.RoleAgent)
			ms.decisions = []model.Decision{{ID: other, AgentID: "other-agent"}}
			d := model.TraceDecision{DecisionType: "architecture", Outcome: "Keep the routing policy", Confidence: 0.7}
			res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
				"decision_type": d.DecisionType, "outcome": d.Outcome, "confidence": 0.7,
				"precedent_ref": id.String(), "precedent_reason": "Earlier analysis",
			}}})
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(t, res))
			var payload struct {
				CompletenessScore string   `json:"completeness_score"`
				Warnings          []string `json:"warnings"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &payload))
			require.Len(t, payload.Warnings, 1)
			if id == uuid.Nil {
				assert.Contains(t, payload.Warnings[0], "invalid precedent_ref UUID")
			} else {
				assert.Equal(t, "Ignored precedent_ref and precedent_reason because the referenced decision is unavailable.", payload.Warnings[0])
			}
			stored := ms.lastTraceParams.Decision
			assert.Nil(t, stored.PrecedentRef)
			assert.Nil(t, stored.PrecedentReason)
			want := quality.Score(d, false)
			assert.Equal(t, want, stored.CompletenessScore)
			assert.Equal(t, fmt.Sprintf("%.0f%%", want*100), payload.CompletenessScore)
		})
	}
}

func TestHandleTrace_PostNormalizedTypeUsedForTipsAndScoreMatchesDB(t *testing.T) {
	ms := newMCPMockStore()
	ms.agents["agent-1"] = model.Agent{AgentID: "agent-1", Role: model.RoleAgent}
	ms.resolveTypeAlias["investigating"] = "investigation"

	srv, _ := newUnitMCPServer(ms)
	sid := uuid.New().String()
	srv.checkCache.Store(sid, true) // agent checked and got results, then omitted precedent_ref

	ctx := withSession(unitClaimsCtx("agent-1", model.RoleAgent), sid)
	longReasoning := strings.Repeat("detailed root cause analysis ", 5)

	res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_type": "investigating", // aliases to "investigation"
			"outcome":       "root cause found in worker pool",
			"confidence":    0.7,
			"reasoning":     longReasoning,
			"model":         "claude-opus-4-6",
			"task":          "debugging",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(t, res))

	var payload struct {
		CompletenessScore string   `json:"completeness_score"`
		CompletenessTips  []string `json:"completeness_tips"`
		PrecedentMissed   bool     `json:"precedent_ref_missed"`
		Normalized        string   `json:"decision_type_normalized"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &payload))

	assert.Equal(t, "investigation", payload.Normalized)
	assert.True(t, payload.PrecedentMissed, "should still emit precedent_ref_missed nudge")

	// Score returned by MCP must match DB completeness_score exactly (no silent -5% subtraction).
	wantDBScore := fmt.Sprintf("%.0f%%", ms.lastTraceParams.Decision.CompletenessScore*100)
	assert.Equal(t, wantDBScore, payload.CompletenessScore, "MCP completeness_score must match stored DB completeness_score")

	// Tips must use post-normalization "investigation" profile (suppressing alternatives & evidence).
	for _, tip := range payload.CompletenessTips {
		assert.NotContains(t, tip, "rejected alternatives")
		assert.NotContains(t, tip, "Add evidence")
	}
}

// ---------------------------------------------------------------------------
// 6. P2-14: mcpTraceHash, UTF-8 truncation, malformed warnings, session filter, caches, gitRepoName, prompts
// ---------------------------------------------------------------------------

func TestMCPTraceHash_IncludesAllContextualAndBindingFields(t *testing.T) {
	base := mcpTraceHashInput{
		AgentID:      "agent-1",
		DecisionType: "architecture",
		Outcome:      "chose Redis",
		Confidence:   0.8,
		Reasoning:    "fast enough",
	}
	baseHash, err := mcpTraceHash(base)
	require.NoError(t, err)

	pr := "extends ADR-003"
	variants := []struct {
		name   string
		mutate func(*mcpTraceHashInput)
	}{
		{"bindings", func(in *mcpTraceHashInput) {
			in.Bindings = []model.TraceBinding{{Parameter: "cache.ttl", Value: "5m"}}
		}},
		{"project", func(in *mcpTraceHashInput) { in.Project = "akashi" }},
		{"task", func(in *mcpTraceHashInput) { in.Task = "caching redesign" }},
		{"model", func(in *mcpTraceHashInput) { in.Model = "claude-opus-4-6" }},
		{"git_branch", func(in *mcpTraceHashInput) { in.GitBranch = "feat/cache" }},
		{"precedent_reason", func(in *mcpTraceHashInput) { in.PrecedentReason = &pr }},
	}

	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			cp := base
			v.mutate(&cp)
			h, err := mcpTraceHash(cp)
			require.NoError(t, err)
			assert.NotEqual(t, baseHash, h, "changing %s must change mcpTraceHash", v.name)
		})
	}
}

func TestTruncateRunes_UTF8Safe(t *testing.T) {
	// Each CJK rune is 3 bytes; slicing by bytes at MaxPrecedentReasonLen would split a rune.
	s := strings.Repeat("決", model.MaxPrecedentReasonLen+25)
	got := truncateRunes(s, model.MaxPrecedentReasonLen)
	assert.True(t, utf8.ValidString(got), "truncated string must be valid UTF-8")
	assert.Equal(t, model.MaxPrecedentReasonLen, utf8.RuneCountInString(got))
}

func TestHandleTrace_InvalidDecisionFailsBeforeRegistration(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
		want  string
	}{
		{"outcome", "  ", "outcome"},
		{"bindings", `null`, "bindings"},
		{"bindings", 42, "bindings"},
		{"bindings", `[{"parameter":"cacheTTL","value":"5m"},{"parameter":"cache_ttl","value":"30s"}]`, "bound twice"},
		{"evidence_snippets", strings.Repeat("z", model.MaxEvidenceContentLen+1), "content exceeds"},
		{"alternatives", `[{"label":"` + strings.Repeat("z", model.MaxAlternativeLabelLen+1) + `"}]`, "label exceeds"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			store := newMCPMockStore()
			srv, _ := newUnitMCPServer(store)
			args := map[string]any{"agent_id": "new-agent", "decision_type": "deployment", "outcome": "cache for five minutes", "confidence": 0.8}
			args[tc.field] = tc.value
			res, err := srv.handleTrace(unitClaimsCtx("admin", model.RoleAdmin), mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{Arguments: args},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			assert.Contains(t, toolResultText(t, res), tc.want)
			assert.Empty(t, store.agents)
		})
	}
}

func TestHandleTrace_MalformedOptionalArgsSurfaceWarnings(t *testing.T) {
	ms := newMCPMockStore()
	ms.agents["agent-1"] = model.Agent{AgentID: "agent-1", Role: model.RoleAgent}
	srv, _ := newUnitMCPServer(ms)

	res, err := srv.handleTrace(unitClaimsCtx("agent-1", model.RoleAgent), mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_type": "architecture",
			"outcome":       "chose Redis with 5m TTL",
			"confidence":    0.7,
			"evidence":      "{not valid json",
			"alternatives":  "[not valid json",
			"precedent_ref": "not-a-uuid",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "malformed optional args should warn rather than fail the trace")

	var payload struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, res)), &payload))
	assert.Equal(t, "recorded", payload.Status)
	joined := strings.Join(payload.Warnings, "\n")
	assert.Contains(t, joined, "malformed evidence JSON")
	assert.Contains(t, joined, "malformed alternatives JSON")
	assert.Contains(t, joined, "invalid precedent_ref UUID")
}

func TestHandleSessionCurrent_FiltersBySessionWithFallback(t *testing.T) {
	ms := newMCPMockStore()
	sidWithData := uuid.New()
	sidEmpty := uuid.New()

	sessionDec := model.Decision{ID: uuid.New(), AgentID: "agent-1", Outcome: "from current session"}
	recentDec := model.Decision{ID: uuid.New(), AgentID: "agent-1", Outcome: "from earlier session"}
	ms.sessionDecisions[sidWithData] = []model.Decision{sessionDec}
	ms.decisions = []model.Decision{recentDec}

	srv, _ := newUnitMCPServer(ms)

	// 1. Session with decisions returns only that session's decisions.
	ctxWithData := withSession(unitClaimsCtx("agent-1", model.RoleAgent), sidWithData.String())
	contents, err := srv.handleSessionCurrent(ctxWithData, mcplib.ReadResourceRequest{
		Params: mcplib.ReadResourceParams{URI: "akashi://session/current"},
	})
	require.NoError(t, err)
	require.Len(t, contents, 1)
	var decs []model.Decision
	require.NoError(t, json.Unmarshal([]byte(contents[0].(mcplib.TextResourceContents).Text), &decs))
	require.Len(t, decs, 1)
	assert.Equal(t, "from current session", decs[0].Outcome)

	// 2. Session with 0 decisions falls back gracefully to recent accessible decisions.
	ctxEmpty := withSession(unitClaimsCtx("agent-1", model.RoleAgent), sidEmpty.String())
	contents2, err := srv.handleSessionCurrent(ctxEmpty, mcplib.ReadResourceRequest{
		Params: mcplib.ReadResourceParams{URI: "akashi://session/current"},
	})
	require.NoError(t, err)
	var decs2 []model.Decision
	require.NoError(t, json.Unmarshal([]byte(contents2[0].(mcplib.TextResourceContents).Text), &decs2))
	require.Len(t, decs2, 1)
	assert.Equal(t, "from earlier session", decs2[0].Outcome)
}

func TestCheckCache_BoundedEviction(t *testing.T) {
	cc := newCheckCache()
	cc.maxEntries = 3

	cc.Store("s1", true)
	time.Sleep(time.Millisecond)
	cc.Store("s2", true)
	time.Sleep(time.Millisecond)
	cc.Store("s3", true)
	time.Sleep(time.Millisecond)
	cc.Store("s4", true)

	cc.mu.Lock()
	size := len(cc.cache)
	_, hasOldest := cc.cache["s1"]
	_, hasNewest := cc.cache["s4"]
	cc.mu.Unlock()

	assert.Equal(t, 3, size, "checkCache must not exceed maxEntries")
	assert.False(t, hasOldest, "oldest entry should be evicted")
	assert.True(t, hasNewest, "newest entry should be retained")
}

func TestRootsCache_BoundedEviction(t *testing.T) {
	rc := newRootsCache()
	rc.maxEntries = 2

	rc.Set("s1", []mcplib.Root{{URI: "file:///a"}})
	time.Sleep(time.Millisecond)
	rc.Set("s2", []mcplib.Root{{URI: "file:///b"}})
	time.Sleep(time.Millisecond)
	rc.Set("s3", []mcplib.Root{{URI: "file:///c"}})

	rc.mu.RLock()
	cacheSize := len(rc.cache)
	rc.mu.RUnlock()
	assert.Equal(t, 2, cacheSize, "rootsCache.cache must not exceed maxEntries")
	_, ok := rc.Get("s1")
	assert.False(t, ok, "oldest roots entry should be evicted")
	_, ok = rc.Get("s3")
	assert.True(t, ok, "newest roots entry should be present")

	assert.True(t, rc.ShouldRetry("r1"))
	time.Sleep(time.Millisecond)
	assert.True(t, rc.ShouldRetry("r2"))
	time.Sleep(time.Millisecond)
	assert.True(t, rc.ShouldRetry("r3"))

	rc.mu.RLock()
	retriedSize := len(rc.retried)
	rc.mu.RUnlock()
	assert.Equal(t, 2, retriedSize, "rootsCache.retried must not exceed maxEntries")
}

func TestGitRepoName_SSHShortAndTrailingSlash(t *testing.T) {
	t.Run("SSH shorthand without org slash", func(t *testing.T) {
		dir := makeGitRepo(t, "git@host:my-repo.git")
		assert.Equal(t, "my-repo", gitRepoName(dir))
	})
	t.Run("HTTPS with trailing slash", func(t *testing.T) {
		dir := makeGitRepo(t, "https://github.com/org/my-repo.git/")
		assert.Equal(t, "my-repo", gitRepoName(dir))
	})
}

func TestPromptsAndInstructions_Updated(t *testing.T) {
	assert.Contains(t, serverInstructions, "akashi_pending_assessments")

	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)
	prompt, err := srv.handleAgentSetupPrompt(context.Background(), mcplib.GetPromptRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, prompt.Messages)
	txt := prompt.Messages[0].Content.(mcplib.TextContent).Text
	assert.Contains(t, txt, "akashi_pending_assessments")
	assert.NotContains(t, txt, "quality score bonus", "stale quality bonus claim must be removed")
}

// ---------------------------------------------------------------------------
// 7. Remote cwd git probing hardening (allowLocalGit default false)
// ---------------------------------------------------------------------------

func TestSanitizeLocalGitDir(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		wantOK bool
		want   string
	}{
		{"valid absolute path", "/Users/dev/repo", true, "/Users/dev/repo"},
		{"cleans trailing slash and dotdot", "/Users/dev/other/../repo/", true, "/Users/dev/repo"},
		{"empty rejected", "", false, ""},
		{"relative path rejected", "relative/repo", false, ""},
		{"dot rejected", ".", false, ""},
		{"dotdot rejected", "../repo", false, ""},
		{"root path rejected", "/", false, ""},
		{"nul byte rejected", "/Users/dev/repo\x00evil", false, ""},
		{"leading dash rejected", "-upload-pack=/bin/sh", false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := sanitizeLocalGitDir(tt.raw)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestServer_AllowLocalGitDefaultFalse_NeverExecutesGit(t *testing.T) {
	ms := newMCPMockStore()
	ms.agents["agent-remote"] = model.Agent{AgentID: "agent-remote", Role: model.RoleAgent}
	srv, _ := newUnitMCPServer(ms)

	var gitCalls atomic.Int32
	srv.gitExec = func(_ context.Context, args ...string) ([]byte, error) {
		gitCalls.Add(1)
		t.Errorf("unexpected git execution with allowLocalGit=false: args=%v", args)
		return nil, fmt.Errorf("git disabled")
	}

	// Real git repo on disk + cached MCP root pointing to it: remote server must NEVER probe it.
	gitDir := makeGitRepo(t, "git@github.com:org/local-secret-repo.git")
	sid := uuid.New().String()
	srv.rootsCache.Set(sid, []mcplib.Root{{URI: "file://" + gitDir}})
	ctx := withSession(unitClaimsCtx("agent-remote", model.RoleAgent), sid)

	// resolveProjectFilter with only cwd + roots -> returns nil, 0 git calls.
	got := srv.resolveProjectFilter(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{"cwd": gitDir}},
	})
	assert.Nil(t, got, "remote server must ignore cwd and file:// roots git probing")
	assert.Equal(t, int32(0), gitCalls.Load())

	// resolveProjectFilter with cwd + repo_url -> safely parses repo_url, 0 git calls.
	got = srv.resolveProjectFilter(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"cwd":      gitDir,
			"repo_url": "https://github.com/org/from-repo-url.git",
		}},
	})
	require.NotNil(t, got)
	assert.Equal(t, "from-repo-url", *got)
	assert.Equal(t, int32(0), gitCalls.Load())

	// handleTrace with cwd + cached roots + repo_url -> records roots URI & parses repo_url,
	// never invokes git for project or branch.
	res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_type": "architecture",
			"outcome":       "remote trace should never shell out to git",
			"confidence":    0.7,
			"cwd":           gitDir,
			"repo_url":      "git@github.com:org/from-repo-url.git",
		}},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(t, res))
	assert.Equal(t, int32(0), gitCalls.Load(), "handleTrace must never execute git when allowLocalGit=false")

	serverCtx, _ := ms.lastTraceParams.AgentContext["server"].(map[string]any)
	require.NotNil(t, serverCtx)
	assert.Equal(t, "from-repo-url", serverCtx["project"])
	assert.NotContains(t, serverCtx, "git_branch", "remote server must not probe local git branch")
	assert.Equal(t, []string{"file://" + gitDir}, serverCtx["roots"], "roots URIs should still be recorded as passive metadata")
}

func TestServer_AllowLocalGitEnabled_ProbesValidCwdAndRejectsUnsafePaths(t *testing.T) {
	ms := newMCPMockStore()
	ms.agents["agent-local"] = model.Agent{AgentID: "agent-local", Role: model.RoleAgent}
	srv, _ := newUnitMCPServer(ms)
	srv.SetAllowLocalGit(true)

	ctx := unitClaimsCtx("agent-local", model.RoleAgent)

	// Invalid cwd inputs must never reach git even when allowLocalGit=true.
	var invalidCalls atomic.Int32
	srv.gitExec = func(_ context.Context, args ...string) ([]byte, error) {
		invalidCalls.Add(1)
		return nil, fmt.Errorf("should not run for invalid cwd: %v", args)
	}
	for _, badCwd := range []string{".", "../repo", "relative/dir", "/", "/tmp/evil\x00path", "-c"} {
		got := srv.resolveProjectFilter(ctx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{"cwd": badCwd}},
		})
		assert.Nil(t, got, "invalid cwd %q should be rejected", badCwd)
	}
	assert.Equal(t, int32(0), invalidCalls.Load(), "invalid cwd paths must be rejected before spawning git")

	// Valid absolute git repo path succeeds when allowLocalGit=true.
	srv.gitExec = nil // restore real git runner
	gitDir := makeGitRepo(t, "git@github.com:org/local-repo.git")
	got := srv.resolveProjectFilter(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Arguments: map[string]any{"cwd": gitDir}},
	})
	require.NotNil(t, got)
	assert.Equal(t, "local-repo", *got)
}

type scoringWarningStore struct {
	*mcpMockStore
	pending bool
	err     error
}

func (s *scoringWarningStore) HasUnfinishedScoring(_ context.Context, _ uuid.UUID, f storage.ConflictGroupFilters) (bool, error) {
	if f.Project == nil || *f.Project != "akashi" {
		return false, nil
	}
	return s.pending, s.err
}

func TestHandleConflictsScoringWarning(t *testing.T) {
	ms := newMCPMockStore()
	srv, _ := newUnitMCPServer(ms)
	store := &scoringWarningStore{mcpMockStore: ms, pending: true}
	srv.db = store
	list := func(status, format string) string {
		t.Helper()
		res, err := srv.handleConflicts(unitClaimsCtx("admin-1", model.RoleAdmin), mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Arguments: map[string]any{"project": "akashi", "status": status, "format": format}},
		})
		require.NoError(t, err)
		require.False(t, res.IsError)
		return toolResultText(t, res)
	}
	assert.Contains(t, list("open", "concise"), "scoring_warning")
	assert.Contains(t, list("all", "full"), "failed check")
	assert.NotContains(t, list("resolved", "full"), "scoring_warning")
	store.pending = false
	assert.NotContains(t, list("open", "concise"), "scoring_warning")
	store.err = fmt.Errorf("private details")
	result := list("open", "concise")
	assert.Contains(t, result, "could not check")
	assert.NotContains(t, result, "private details")
}
