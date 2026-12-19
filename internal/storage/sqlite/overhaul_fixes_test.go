package sqlite_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestConflictGroupFilters_SeverityAndCategory(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	rawDB := db.RawDB()

	// Seed two groups:
	// - group1 has a critical/factual conflict
	// - group2 has a low/strategic conflict
	g1, g2 := uuid.New(), uuid.New()
	for _, g := range []struct {
		id  uuid.UUID
		typ string
		ts  string
	}{
		{g1, "arch", "2026-06-01T10:00:00Z"},
		{g2, "ops", "2026-06-01T12:00:00Z"}, // newer so without SQL filter it would take LIMIT 1
	} {
		_, err := rawDB.ExecContext(ctx,
			`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, conflict_kind, decision_type, first_detected_at, last_detected_at)
			 VALUES (?,?,?,?,?,?,?,?)`,
			g.id.String(), orgID.String(), "agent-a", "agent-b", "cross_agent", g.typ, g.ts, g.ts,
		)
		require.NoError(t, err)
	}

	a := createTestDecision(t, db, orgID, "agent-a", "use Redis")
	b := createTestDecision(t, db, orgID, "agent-b", "use Memcached")
	_, err := rawDB.ExecContext(ctx,
		`INSERT INTO scored_conflicts
		 (id, conflict_kind, decision_a_id, decision_b_id, org_id, agent_a, agent_b,
		  decision_type_a, decision_type_b, outcome_a, outcome_b, scoring_method,
		  severity, category, status, group_id, detected_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.New().String(), "cross_agent", a.ID.String(), b.ID.String(), orgID.String(),
		"agent-a", "agent-b", "arch", "arch", "use Redis", "use Memcached", "llm_v2",
		"critical", "factual", "open", g1.String(), "2026-06-01T10:00:00Z",
	)
	require.NoError(t, err)

	_, err = rawDB.ExecContext(ctx,
		`INSERT INTO scored_conflicts
		 (id, conflict_kind, decision_a_id, decision_b_id, org_id, agent_a, agent_b,
		  decision_type_a, decision_type_b, outcome_a, outcome_b, scoring_method,
		  severity, category, status, group_id, detected_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.New().String(), "cross_agent", uuid.New().String(), uuid.New().String(), orgID.String(),
		"agent-a", "agent-b", "arch", "arch", "option X", "option Y", "llm_v2",
		"low", "strategic", "open", g2.String(), "2026-06-01T12:00:00Z",
	)
	require.NoError(t, err)

	// Filtering by severity="critical" with limit=1 MUST return g1 (filtering happens BEFORE LIMIT).
	critGroups, err := db.ListConflictGroups(ctx, orgID, storage.ConflictGroupFilters{Severity: strPtr("critical")}, 1, 0)
	require.NoError(t, err)
	require.Len(t, critGroups, 1)
	assert.Equal(t, g1, critGroups[0].ID)

	critCount, err := db.CountConflictGroups(ctx, orgID, storage.ConflictGroupFilters{Severity: strPtr("critical")})
	require.NoError(t, err)
	assert.Equal(t, 1, critCount)

	// Filtering by category="strategic" returns g2 only.
	stratGroups, err := db.ListConflictGroups(ctx, orgID, storage.ConflictGroupFilters{Category: strPtr("strategic")}, 10, 0)
	require.NoError(t, err)
	require.Len(t, stratGroups, 1)
	assert.Equal(t, g2, stratGroups[0].ID)

	stratCount, err := db.CountConflictGroups(ctx, orgID, storage.ConflictGroupFilters{Category: strPtr("strategic")})
	require.NoError(t, err)
	assert.Equal(t, 1, stratCount)

	// Mismatched combination returns 0.
	noneCount, err := db.CountConflictGroups(ctx, orgID, storage.ConflictGroupFilters{
		Severity: strPtr("critical"),
		Category: strPtr("strategic"),
	})
	require.NoError(t, err)
	assert.Equal(t, 0, noneCount)

	// A single group can contain several projects and severities. All
	// filters must apply to one pair, including the displayed evidence.
	_, err = rawDB.ExecContext(ctx, `UPDATE scored_conflicts SET project_b = 'billing' WHERE org_id = ? AND group_id = ?`, orgID.String(), g1.String())
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `UPDATE scored_conflicts SET group_id = ?, project_b = 'other', significance = 0.99 WHERE org_id = ? AND group_id = ?`, g1.String(), orgID.String(), g2.String())
	require.NoError(t, err)
	f := storage.ConflictGroupFilters{Project: strPtr("billing"), Severity: strPtr("low"), Status: strPtr("open")}
	n, err := db.CountConflictGroups(ctx, orgID, f)
	require.NoError(t, err)
	require.Zero(t, n)
	empty, err := db.ListConflictGroups(ctx, orgID, f, 1, 0)
	require.NoError(t, err)
	require.Empty(t, empty)
	f.Severity = strPtr("critical")
	f.AgentID = strPtr("agent-b")
	page, err := db.ListConflictGroups(ctx, orgID, f, 1, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, 1, page[0].ConflictCount)
	require.Equal(t, 1, page[0].OpenCount)
	require.NotNil(t, page[0].Representative)
	require.Equal(t, "billing", *page[0].Representative.ProjectB)
	require.Len(t, page[0].OpenConflicts, 1)
	require.Equal(t, page[0].Representative.ID, page[0].OpenConflicts[0].ID)
	f.Granted = map[string]bool{"agent-b": true}
	n, err = db.CountConflictGroups(ctx, orgID, f)
	require.NoError(t, err)
	require.Zero(t, n)
	f.Granted["agent-a"] = true
	page, err = db.ListConflictGroups(ctx, orgID, f, 1, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Len(t, page[0].OpenConflicts, 1)
}

func TestListConflicts_StatusIn(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	rawDB := db.RawDB()

	for _, status := range []string{"open", "resolved", "false_positive"} {
		_, err := rawDB.ExecContext(ctx,
			`INSERT INTO scored_conflicts
			 (id, conflict_kind, decision_a_id, decision_b_id, org_id, agent_a, agent_b,
			  decision_type_a, decision_type_b, outcome_a, outcome_b, scoring_method, status)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			uuid.New().String(), "cross_agent", uuid.New().String(), uuid.New().String(), orgID.String(),
			"agent-a", "agent-b", "arch", "arch", "A", "B", "llm_v2", status,
		)
		require.NoError(t, err)
	}

	// StatusIn takes precedence over Status.
	got, err := db.ListConflicts(ctx, orgID, storage.ConflictFilters{
		Status:   strPtr("false_positive"),
		StatusIn: []string{"open", "resolved"},
	}, 10, 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
	statuses := map[string]bool{got[0].Status: true, got[1].Status: true}
	assert.True(t, statuses["open"])
	assert.True(t, statuses["resolved"])
	assert.False(t, statuses["false_positive"])
}

func TestConflictErrors_ReturnStorageErrNotFound(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	_, err := db.UpdateConflictStatusWithAudit(ctx, uuid.New(), orgID, "resolved", "admin", nil, nil, nil, storage.MutationAuditEntry{
		OrgID: orgID, ActorAgentID: "admin", ActorRole: "admin", Operation: "resolve", ResourceType: "conflict",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrNotFound)

	err = db.UpsertConflictLabel(ctx, storage.ConflictLabel{
		ScoredConflictID: uuid.New(),
		OrgID:            orgID,
		Label:            "genuine",
		LabeledBy:        "admin",
		LabeledAt:        time.Now().UTC(),
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrNotFound)
}

func TestResolveConflictGroup_SingleTimestampAndLabeling(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	rawDB := db.RawDB()

	for _, ag := range []string{"agent-a", "agent-b"} {
		_, err := db.CreateAgent(ctx, model.Agent{
			AgentID: ag, OrgID: orgID, Name: ag, Role: model.RoleAgent,
			Tags: []string{}, Metadata: map[string]any{},
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
	}

	_, dA, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "agent-a", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{DecisionType: "arch", Outcome: "use Postgres", Confidence: 0.8, Metadata: map[string]any{}},
	})
	require.NoError(t, err)
	_, dB, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "agent-b", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{DecisionType: "arch", Outcome: "use MySQL", Confidence: 0.7, Metadata: map[string]any{}},
	})
	require.NoError(t, err)

	groupID := uuid.New()
	_, err = rawDB.ExecContext(ctx,
		`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, conflict_kind, decision_type)
		 VALUES (?,?,?,?,?,?)`,
		groupID.String(), orgID.String(), "agent-a", "agent-b", "cross_agent", "arch",
	)
	require.NoError(t, err)

	conflictID := uuid.New()
	_, err = rawDB.ExecContext(ctx,
		`INSERT INTO scored_conflicts
		 (id, conflict_kind, decision_a_id, decision_b_id, org_id, agent_a, agent_b,
		  decision_type_a, decision_type_b, outcome_a, outcome_b, scoring_method, status, group_id)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		conflictID.String(), "cross_agent", dA.ID.String(), dB.ID.String(), orgID.String(),
		"agent-a", "agent-b", "arch", "arch", "use Postgres", "use MySQL", "llm_v2", "open", groupID.String(),
	)
	require.NoError(t, err)

	affected, err := db.ResolveConflictGroup(ctx, groupID, orgID, "resolved", "admin", strPtr("Postgres wins"), strPtr("agent-a"), strPtr("genuine"), storage.MutationAuditEntry{
		OrgID: orgID, ActorAgentID: "admin", ActorRole: "admin", Operation: "resolve_group", ResourceType: "conflict_group",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, affected)

	// Verify resolved_at and conflict_labels.labeled_at match identically (single bound timestamp).
	var resolvedAt, labeledAt, label string
	err = rawDB.QueryRowContext(ctx,
		`SELECT sc.resolved_at, cl.labeled_at, cl.label
		 FROM scored_conflicts sc
		 JOIN conflict_labels cl ON cl.scored_conflict_id = sc.id
		 WHERE sc.id = ?`, conflictID.String(),
	).Scan(&resolvedAt, &labeledAt, &label)
	require.NoError(t, err)
	assert.Equal(t, resolvedAt, labeledAt)
	assert.Equal(t, "genuine", label)
}

func TestGetDecisionForScoring_PopulatesPrecedentAndSupersedes(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	_, err := db.CreateAgent(ctx, model.Agent{
		AgentID: "score-links-agent", OrgID: orgID, Name: "S", Role: model.RoleAgent,
		Tags: []string{}, Metadata: map[string]any{},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	_, dPrec, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "score-links-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{DecisionType: "arch", Outcome: "precedent", Confidence: 0.8, Metadata: map[string]any{}},
	})
	require.NoError(t, err)

	_, dOld, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "score-links-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{DecisionType: "arch", Outcome: "v1", Confidence: 0.7, Metadata: map[string]any{}},
	})
	require.NoError(t, err)

	_, dNew, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "score-links-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "v2", Confidence: 0.9, Metadata: map[string]any{},
			PrecedentRef: &dPrec.ID,
			SupersedesID: &dOld.ID,
		},
	})
	require.NoError(t, err)

	got, err := db.GetDecisionForScoring(ctx, dNew.ID, orgID)
	require.NoError(t, err)
	require.NotNil(t, got.PrecedentRef)
	assert.Equal(t, dPrec.ID, *got.PrecedentRef)
	require.NotNil(t, got.SupersedesID)
	assert.Equal(t, dOld.ID, *got.SupersedesID)
}

func TestQueryDecisionsTemporal_ReturnsSupersededAndChecksValidFrom(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	_, err := db.CreateAgent(ctx, model.Agent{
		AgentID: "temp-agent", OrgID: orgID, Name: "T", Role: model.RoleAgent,
		Tags: []string{}, Metadata: map[string]any{},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	t1 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	tFuture := time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC)

	_, d1, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "temp-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "v1", Confidence: 0.7,
			ValidFrom: t1, TransactionTime: t1, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)

	// Supersede d1 with d2 at t2 (sets d1.valid_to = t2).
	_, d2, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "temp-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "v2", Confidence: 0.9,
			SupersedesID: &d1.ID, ValidFrom: t2, TransactionTime: t2, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)
	// Create a future-effective decision (transaction_time = t1, valid_from = tFuture).
	_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "temp-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "future-v3", Confidence: 0.8,
			ValidFrom: tFuture, TransactionTime: t1, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)

	// As of t1 + 1h: d1 was active (even though it is now superseded!), d2 and future-v3 are NOT valid yet.
	midTime := t1.Add(1 * time.Hour)
	resMid, err := db.QueryDecisionsTemporal(ctx, orgID, model.TemporalQueryRequest{AsOf: midTime, Limit: 10})
	require.NoError(t, err)
	require.Len(t, resMid, 1, "should return historical superseded d1 and exclude future valid_from")
	assert.Equal(t, d1.ID, resMid[0].ID)

	// As of t2: d2 is active, d1 is expired, future-v3 is still not valid_from yet.
	afterT2 := t2
	resAfter, err := db.QueryDecisionsTemporal(ctx, orgID, model.TemporalQueryRequest{AsOf: afterT2, Limit: 10})
	require.NoError(t, err)
	require.Len(t, resAfter, 1)
	assert.Equal(t, d2.ID, resAfter[0].ID)
}

func TestStatsWindowIncludesFractionalSeconds(t *testing.T) {
	db, ctx := newTestDB(t), t.Context()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	from := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Second)
	for _, at := range []time.Time{from, from.Add(time.Nanosecond), to, to.Add(time.Millisecond)} {
		_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{AgentID: "writer", OrgID: uuid.Nil, Decision: model.Decision{DecisionType: "test", Outcome: "Use UTC", Confidence: .8, ValidFrom: at}})
		require.NoError(t, err)
	}
	report, err := db.GetOutcomeSignalsSummary(ctx, uuid.Nil, &from, &to)
	require.NoError(t, err)
	assert.Equal(t, 2, report.DecisionsTotal)
	quality, err := db.GetDecisionQualityStats(ctx, uuid.Nil, &from, nil)
	require.NoError(t, err)
	assert.Equal(t, 4, quality.Total)
	coverage, err := db.GetEvidenceCoverageStats(ctx, uuid.Nil, nil, &to)
	require.NoError(t, err)
	assert.Equal(t, 2, coverage.TotalDecisions)
}

func TestTraceHealth_CountsSupersededDecisionsAndUsesUTC(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	_, err := db.CreateAgent(ctx, model.Agent{
		AgentID: "th-agent", OrgID: orgID, Name: "TH", Role: model.RoleAgent,
		Tags: []string{}, Metadata: map[string]any{},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Hour) // revised within 48h

	_, d1, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "th-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "initial", Confidence: 0.90,
			ValidFrom: t0, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)

	_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "th-agent", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "arch", Outcome: "revised", Confidence: 0.90,
			SupersedesID: &d1.ID, ValidFrom: t1, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)

	summary, err := db.GetOutcomeSignalsSummary(ctx, orgID, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.DecisionsTotal)
	assert.Equal(t, 1, summary.NeverSuperseded)
	assert.Equal(t, 1, summary.RevisedWithin48h)

	// Pass non-UTC timezone bounds to verify .UTC() conversion works accurately.
	pst := time.FixedZone("PST", -8*3600)
	fromPST := t0.Add(-1 * time.Hour).In(pst)
	toPST := t1.Add(1 * time.Hour).In(pst)

	summary, err = db.GetOutcomeSignalsSummary(ctx, orgID, &fromPST, &toPST)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.DecisionsTotal)
	assert.Equal(t, 1, summary.RevisedWithin48h)
	quality, err := db.GetDecisionQualityStats(ctx, orgID, &fromPST, &toPST)
	require.NoError(t, err)
	assert.Equal(t, 1, quality.Total, "quality stats count only current decisions")
}

func TestAuthz_RFC3339ExpiryAndWildcardGrants(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	otherOrgID := uuid.New()
	rawDB := db.RawDB()

	_, err := rawDB.ExecContext(ctx,
		`INSERT INTO organizations (id, name, slug, plan) VALUES (?, 'Other', 'other', 'oss')`,
		otherOrgID.String(),
	)
	require.NoError(t, err)

	for _, a := range []struct {
		id  string
		org uuid.UUID
	}{
		{"agent-1", orgID},
		{"agent-2", orgID},
		{"other-org-agent", otherOrgID},
	} {
		_, err := db.CreateAgent(ctx, model.Agent{
			AgentID: a.id, OrgID: a.org, Name: a.id, Role: model.RoleAgent,
			Tags: []string{}, Metadata: map[string]any{},
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
	}

	granteeExpired := uuid.New()
	// Expired 1 second ago on the SAME calendar date in RFC3339 UTC format ('T' separator).
	// Previously failed because 'T' > ' ' against datetime('now').
	expiredAt := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339Nano)
	_, err = rawDB.ExecContext(ctx,
		`INSERT INTO access_grants (id, org_id, grantor_id, grantee_id, resource_type, resource_id, permission, expires_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		uuid.New().String(), orgID.String(), uuid.New().String(), granteeExpired.String(),
		"agent_traces", "agent-1", "read", expiredAt,
	)
	require.NoError(t, err)

	has, err := db.HasAccess(ctx, orgID, granteeExpired, "agent_traces", "agent-1", "read")
	require.NoError(t, err)
	assert.False(t, has, "recently expired RFC3339 grant must be denied")

	ids, err := db.ListGrantedAgentIDs(ctx, orgID, granteeExpired, "self")
	require.NoError(t, err)
	assert.False(t, ids["agent-1"], "recently expired RFC3339 grant must not be listed")

	// Wildcard grant (resource_id IS NULL) with future RFC3339 expiry.
	granteeWildcard := uuid.New()
	futureAt := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339Nano)
	_, err = rawDB.ExecContext(ctx,
		`INSERT INTO access_grants (id, org_id, grantor_id, grantee_id, resource_type, resource_id, permission, expires_at)
		 VALUES (?,?,?,?,?,NULL,?,?)`,
		uuid.New().String(), orgID.String(), uuid.New().String(), granteeWildcard.String(),
		"agent_traces", "read", futureAt,
	)
	require.NoError(t, err)

	hasWildcard, err := db.HasWildcardAccess(ctx, orgID, granteeWildcard, "agent_traces", "read")
	require.NoError(t, err)
	assert.True(t, hasWildcard)

	wildIDs, err := db.ListGrantedAgentIDs(ctx, orgID, granteeWildcard, "self")
	require.NoError(t, err)
	assert.True(t, wildIDs["self"])
	assert.True(t, wildIDs["agent-1"])
	assert.True(t, wildIDs["agent-2"])
	assert.False(t, wildIDs["other-org-agent"], "wildcard grant must stay strictly scoped to org_id")
}

func TestCreateAssessment_VerifiesOrgAndActive(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	otherOrgID := uuid.New()

	_, err := db.CreateAgent(ctx, model.Agent{
		AgentID: "assess-check", OrgID: orgID, Name: "A", Role: model.RoleAgent,
		Tags: []string{}, Metadata: map[string]any{},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	_, d1, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "assess-check", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{DecisionType: "test", Outcome: "v1", Confidence: 0.7, Metadata: map[string]any{}},
	})
	require.NoError(t, err)

	// 1. Nonexistent decision -> ErrNotFound.
	_, err = db.CreateAssessment(ctx, orgID, model.DecisionAssessment{
		DecisionID: uuid.New(), AssessorAgentID: "assess-check", Outcome: model.AssessmentCorrect,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrNotFound)

	// 2. Wrong org -> ErrNotFound.
	_, err = db.CreateAssessment(ctx, otherOrgID, model.DecisionAssessment{
		DecisionID: d1.ID, AssessorAgentID: "assess-check", Outcome: model.AssessmentCorrect,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrNotFound)

	// 3. Supersede d1 -> assessing superseded d1 must return ErrNotFound.
	_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "assess-check", OrgID: orgID, Metadata: map[string]any{},
		Decision: model.Decision{
			DecisionType: "test", Outcome: "v2", Confidence: 0.8,
			SupersedesID: &d1.ID, Metadata: map[string]any{},
		},
	})
	require.NoError(t, err)

	_, err = db.CreateAssessment(ctx, orgID, model.DecisionAssessment{
		DecisionID: d1.ID, AssessorAgentID: "assess-check", Outcome: model.AssessmentIncorrect,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrNotFound)
}

func TestQueryDecisions_OffsetPastTotalReturnsTrueTotal(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	_, err := db.CreateAgent(ctx, model.Agent{
		AgentID: "page-agent", OrgID: orgID, Name: "P", Role: model.RoleAgent,
		Tags: []string{}, Metadata: map[string]any{},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	for i, typ := range []string{"arch", "arch", "ops"} {
		_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: "page-agent", OrgID: orgID, Metadata: map[string]any{},
			Decision: model.Decision{
				DecisionType: typ,
				Outcome:      "decision-" + string(rune('a'+i)),
				Confidence:   0.8,
				Metadata:     map[string]any{},
			},
		})
		require.NoError(t, err)
	}

	// offset == total: empty page, true total == 3.
	rows, total, err := db.QueryDecisions(ctx, orgID, model.QueryRequest{Limit: 10, Offset: 3})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 3, total)

	// offset > total: empty page, true total == 3.
	rows, total, err = db.QueryDecisions(ctx, orgID, model.QueryRequest{Limit: 10, Offset: 100})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 3, total)

	// Filtered query with offset > filtered total: returns filtered total (2), not unfiltered (3).
	archType := "arch"
	rows, total, err = db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters: model.QueryFilters{DecisionType: &archType},
		Limit:   10,
		Offset:  5,
	})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 2, total)

	// GetDecisionsByAgent with offset >= total also returns true total.
	rows, total, err = db.GetDecisionsByAgent(ctx, orgID, "page-agent", 10, 50, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 3, total)

	// Query matching zero rows with offset > 0 still returns 0.
	missingType := "nonexistent"
	rows, total, err = db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters: model.QueryFilters{DecisionType: &missingType},
		Limit:   10,
		Offset:  5,
	})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 0, total)
}

func TestResolveConflictGroup_RejectsAmbiguousWinningAgent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	groupID := uuid.New()
	_, err := db.RawDB().ExecContext(ctx,
		`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, conflict_kind, decision_type)
		 VALUES (?, ?, 'author', 'author', 'self_contradiction', 'test-type')`,
		groupID.String(), org.String())
	require.NoError(t, err)
	a := createTestDecision(t, db, org, "author", "A")
	b := createTestDecision(t, db, org, "author", "B")
	id := insertConflict(t, db, org, a.ID, b.ID, map[string]string{
		"group_id": groupID.String(), "agent_a": "author", "agent_b": "author", "kind": "self_contradiction",
	})
	affected, err := db.ResolveConflictGroup(ctx, groupID, org, "resolved", "admin", nil, strPtr("author"), strPtr("genuine"), storage.MutationAuditEntry{})
	require.ErrorIs(t, err, storage.ErrAmbiguousWinningAgent)
	assert.Zero(t, affected)
	got, err := db.GetConflict(ctx, id, org)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "open", got.Status)
	assert.Nil(t, got.WinningDecisionID)
}

func TestGetResolvedConflictsByType_UsesBothSidesAndActiveWinner(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	winner := createTestDecision(t, db, uuid.Nil, "a", "redis")
	loser := createTestDecision(t, db, uuid.Nil, "b", "memcached")
	id := insertConflict(t, db, uuid.Nil, winner.ID, loser.ID, map[string]string{
		"status": "resolved", "winning_decision_id": winner.ID.String(),
		"agent_a": "b", "agent_b": "a", // legacy pair ordered independently of the decisions
		"decision_type_a": "architecture", "decision_type_b": "Infrastructure",
	})
	_, err := db.RawDB().ExecContext(ctx, "UPDATE scored_conflicts SET project_b = 'one' WHERE id = ? AND org_id = ?", id.String(), uuid.Nil.String())
	require.NoError(t, err)
	unrelated, err := db.GetResolvedConflictsByType(ctx, uuid.Nil, "architecture", "two", 10)
	require.NoError(t, err)
	assert.Empty(t, unrelated)
	matches, err := db.GetResolvedConflictsByType(ctx, uuid.Nil, " infrastructure ", "one", 10)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "Infrastructure", matches[0].DecisionType)
	assert.Equal(t, winner.ID, matches[0].WinningDecisionID)
	assert.Equal(t, "a", matches[0].WinningAgent)
	assert.Equal(t, "b", matches[0].LosingAgent)
	scope := storage.ResolutionScope{DecisionType: "architecture", DecisionIDs: []uuid.UUID{loser.ID}, Granted: map[string]bool{"a": true, "b": true}}
	rows, err := db.ListCheckResolutions(ctx, uuid.Nil, scope, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, id, rows[0].ID)
	scope.Granted = map[string]bool{"b": true}
	rows, err = db.ListCheckResolutions(ctx, uuid.Nil, scope, 1)
	require.NoError(t, err)
	assert.Empty(t, rows)
	scope.Granted = nil
	scope.DecisionIDs = []uuid.UUID{}
	rows, err = db.ListCheckResolutions(ctx, uuid.Nil, scope, 1)
	require.NoError(t, err)
	assert.Empty(t, rows)
	pair, err := db.GetConflict(ctx, id, uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, winner.ID, pair.DecisionAID)
	assert.Equal(t, "a", pair.AgentA)
	assert.Equal(t, "b", pair.AgentB)

	_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "a",
		Decision: model.Decision{DecisionType: "architecture", Outcome: "valkey", Confidence: 0.8, SupersedesID: &winner.ID},
	})
	require.NoError(t, err)
	matches, err = db.GetResolvedConflictsByType(ctx, uuid.Nil, "architecture", "", 10)
	require.NoError(t, err)
	assert.Empty(t, matches, "retired winners should no longer be recommended")
}
