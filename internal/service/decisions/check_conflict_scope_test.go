package decisions_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestCheckConflictScopeLite(t *testing.T) {
	db, err := sqlite.New(t.Context(), ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(t.Context())
	require.NoError(t, db.EnsureDefaultOrg(t.Context()))
	checkConflictScope(t, db, func(c model.DecisionConflict) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := db.RawDB().ExecContext(t.Context(), `INSERT INTO scored_conflicts
			(id,org_id,decision_a_id,decision_b_id,agent_a,agent_b,decision_type_a,decision_type_b,project_a,project_b,detected_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id.String(), c.OrgID.String(), c.DecisionAID.String(), c.DecisionBID.String(),
			c.AgentA, c.AgentB, c.DecisionTypeA, c.DecisionTypeB, c.ProjectA, c.ProjectB, c.DetectedAt.Format(time.RFC3339))
		require.NoError(t, err)
		return id
	})
}

// A newer denied pair must not evict the visible pair from a one-row page.
// Exercise both real stores before the HTTP/MCP grants pass can hide mistakes.
func checkConflictScope(t *testing.T, db storage.Store, insert func(model.DecisionConflict) uuid.UUID) storage.ConflictFilters {
	t.Helper()
	ctx := t.Context()
	org := uuid.Nil
	project := "scope-" + uuid.NewString()[:8]
	author, reviewer := "author-"+project, "reviewer-"+project
	hidden, third := "hidden-"+project, "third-"+project
	trace := func(agent, kind, scope, outcome string) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent, AgentContext: map[string]any{"project": scope},
			Decision: model.Decision{Outcome: outcome, Confidence: 0.8, DecisionType: kind, Project: &scope},
		})
		require.NoError(t, err)
		d.Project = &scope
		return d
	}
	target := trace(author, "policy", project, "cobaltquorum")
	peer := trace(reviewer, "implementation", "other-"+project, "different rule")
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	pair := func(a, b model.Decision, minutes int) uuid.UUID {
		t.Helper()
		return insert(model.DecisionConflict{
			OrgID: org, ConflictKind: model.ConflictKindCrossAgent, ScoringMethod: "text",
			DecisionAID: a.ID, AgentA: a.AgentID, DecisionTypeA: a.DecisionType, ProjectA: a.Project,
			DecisionBID: b.ID, AgentB: b.AgentID, DecisionTypeB: b.DecisionType, ProjectB: b.Project,
			DetectedAt: now.Add(time.Duration(minutes) * time.Minute),
		})
	}
	eligible := pair(peer, target, 0)
	unrelated := pair(peer, trace(third, "policy", project, "another rule"), 1)
	pair(target, trace(hidden, "policy", project, "private"), 2)
	malformed := trace(hidden, "policy", project, "private owner")
	malformed.AgentID = reviewer // recorded labels look visible, actual owner is hidden
	pair(malformed, target, 3)
	pair(peer, trace(author, "policy", "other-"+project, "wrong project"), 4)
	pair(peer, trace(author, "implementation", project, "wrong type"), 5)

	svc := decisions.New(db, embedding.NewNoopProvider(1024), nil, slog.Default(), nil)
	grants := map[string]bool{author: true, reviewer: true, third: true, hidden: false}
	t.Run("page without total", func(t *testing.T) {
		req := model.QueryRequest{Filters: model.QueryFilters{Project: &project}, Limit: 1}
		for _, offset := range []int{1, 100} {
			req.Offset = offset
			req.SkipTotal = false
			want, n, err := db.QueryDecisions(ctx, org, req)
			require.NoError(t, err)
			require.Greater(t, n, 1)
			req.SkipTotal = true
			page, n, err := db.QueryDecisions(ctx, org, req)
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Equal(t, want, page)
		}
	})
	t.Run("resume", func(t *testing.T) {
		in := decisions.CheckInput{Granted: grants, Project: project, DecisionType: "policy", Query: "unrelatedquasar", Limit: 1, Resume: true}
		check := func(in decisions.CheckInput) model.CheckResponse {
			t.Helper()
			r, err := svc.Check(ctx, org, in)
			require.NoError(t, err)
			assert.Empty(t, r.Decisions)
			assert.False(t, r.HasPrecedent)
			assert.Empty(t, r.Conflicts)
			return r
		}
		r := check(in)
		require.Len(t, r.RecentActivity, 1)
		assert.Equal(t, third, r.RecentActivity[0].AgentID)
		in.AgentID = author
		r = check(in)
		require.Len(t, r.RecentActivity, 1)
		assert.Equal(t, target.ID, r.RecentActivity[0].ID)
		assert.EqualValues(t, 1, r.RecentActivity[0].ConflictCount, "hidden pair did not contribute")
		in.AgentID = hidden
		assert.Empty(t, check(in).RecentActivity)
		in.AgentID = ""
		in.Granted = map[string]bool{}
		assert.Empty(t, check(in).RecentActivity)
		for _, p := range []string{"", "*", "  "} {
			in.Project = p
			_, err := svc.Check(ctx, org, in)
			require.ErrorContains(t, err, "one project")
		}
		in.Project = project
		in.Query = " "
		_, err := svc.Check(ctx, org, in)
		require.ErrorContains(t, err, "query")
	})
	// The same pair can match both endpoints. Empty slices and grants
	// are explicit restrictions, unlike an omitted filter.
	kind := " POLICY "
	scope := storage.ConflictFilters{
		DecisionIDs: []uuid.UUID{peer.ID, target.ID, target.ID}, Granted: grants,
		DecisionType: &kind, AgentID: &author, Project: &project, StatusIn: []string{"open", "resolved"},
	}
	rows, err := db.ListConflicts(ctx, org, scope, 10, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, eligible, rows[0].ID)
	for _, denied := range []storage.ConflictFilters{
		{DecisionIDs: []uuid.UUID{}}, {Granted: map[string]bool{}}, {Granted: map[string]bool{author: false}},
	} {
		rows, err := db.ListConflicts(ctx, org, denied, 1, 0)
		require.NoError(t, err)
		require.Empty(t, rows)
	}

	for _, tc := range []struct {
		name, query, agent string
		want               uuid.UUID
	}{
		{"matched decision", "cobaltquorum", "", eligible},
		{"structured agent", "", author, eligible},
		{"structured project", "", "", unrelated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := svc.Check(ctx, org, decisions.CheckInput{
				Granted: grants, Query: tc.query, DecisionType: "policy", AgentID: tc.agent, Project: project, Limit: 1,
			})
			require.NoError(t, err)
			require.False(t, got.ConflictsUnavailable)
			require.Len(t, got.Conflicts, 1)
			require.Equal(t, tc.want, got.Conflicts[0].ID)
		})
	}
	t.Run("off-page winner", func(t *testing.T) {
		const query = "silverquorum"
		old := trace(author, "policy", project, query)
		chosen := trace(reviewer, "policy", project, "selected rule")
		challenger := trace(hidden, "policy", project, "challenge")
		review := func(id uuid.UUID, status string, winner *uuid.UUID) {
			t.Helper()
			_, err := db.UpdateConflictStatusWithAudit(ctx, id, org, status, reviewer, nil, winner, nil, storage.MutationAuditEntry{})
			require.NoError(t, err)
		}
		review(pair(old, chosen, 6), "resolved", &chosen.ID)
		warning := func(allowed map[string]bool) string {
			t.Helper()
			got, err := svc.Check(ctx, org, decisions.CheckInput{
				Granted: allowed, Query: query, DecisionType: "policy", Project: project, Limit: 1,
			})
			require.NoError(t, err)
			svc.EnrichCheck(ctx, org, &got, allowed)
			require.Len(t, got.Decisions, 1)
			require.Equal(t, old.ID, got.Decisions[0].ID)
			require.Len(t, got.PriorResolutions, 1)
			require.Equal(t, chosen.ID, got.PriorResolutions[0].WinningDecisionID)
			assert.False(t, got.ConflictsUnavailable)
			return got.PriorResolutions[0].WinnerWarning
		}
		visible := map[string]bool{author: true, reviewer: true, hidden: true}
		assert.Empty(t, warning(nil))
		id := pair(challenger, chosen, 7)
		assert.Contains(t, warning(visible), "open conflict")
		assert.Contains(t, warning(nil), "open conflict")
		assert.Empty(t, warning(grants))
		review(id, "resolved", nil)
		assert.Contains(t, warning(nil), "without a winner")
		assert.Empty(t, warning(grants))
		review(id, "resolved", &challenger.ID)
		assert.Contains(t, warning(visible), "overridden")
		assert.Contains(t, warning(nil), "overridden")
		assert.Empty(t, warning(grants))
		review(id, "false_positive", nil)
		assert.Empty(t, warning(visible))

		// A reviewer dismisses the original dispute between the two reads.
		// The old ruling must not pass as verified in the response.
		stale, err := svc.Check(ctx, org, decisions.CheckInput{
			Query: query, DecisionType: "policy", Project: project, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, stale.PriorResolutions, 1)
		review(stale.PriorResolutions[0].ID, "false_positive", nil)
		svc.EnrichCheck(ctx, org, &stale, nil)
		assert.True(t, stale.ConflictsUnavailable)
		assert.Contains(t, stale.PriorResolutions[0].WinnerWarning, "unavailable")
	})
	return scope
}
