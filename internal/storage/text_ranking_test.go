package storage_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSQLiteTextRanking(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	other := uuid.New()
	_, err = db.RawDB().ExecContext(ctx, "INSERT INTO organizations (id, name, slug) VALUES (?, 'other', 'other')", other.String())
	require.NoError(t, err)
	// Invalid FTS5 syntax selects the literal LIKE path.
	checkTextRanking(t, db, uuid.Nil, other, "yardstick AND OR", func(id uuid.UUID) {
		_, err := db.RawDB().ExecContext(ctx, `INSERT INTO decision_assessments
			(id, decision_id, org_id, assessor_agent_id, outcome) VALUES (?, ?, ?, 'foreign', 'incorrect')`,
			uuid.NewString(), id.String(), other.String())
		require.NoError(t, err)
	})
}

// All candidates have identical text. Limit one tests the ordering inside
// the database, including both authorization and feedback before the cutoff.
func checkTextRanking(t *testing.T, db storage.Store, org, other uuid.UUID, literal string, addForeignAssessment func(uuid.UUID)) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	add := func(tenant uuid.UUID, agent, project string, age time.Duration, completeness float32) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: tenant, AgentID: agent,
			AgentContext: map[string]any{"client": map[string]any{"project": project}},
			Decision: model.Decision{DecisionType: "design", Confidence: 0.7,
				Outcome: "Invoice yardstick AND OR example", ValidFrom: now.Add(-age), CompletenessScore: completeness},
		})
		require.NoError(t, err)
		return d
	}
	assess := func(d model.Decision, reviewer string, outcome model.AssessmentOutcome, source string) {
		t.Helper()
		_, err := db.CreateAssessment(ctx, d.OrgID, model.DecisionAssessment{
			DecisionID: d.ID, AssessorAgentID: reviewer, Outcome: outcome, Source: source,
		})
		require.NoError(t, err)
	}
	project := "billing"
	older := add(org, "first", project, 2*time.Hour, 1)
	newer := add(org, "second", project, time.Hour, 0)
	for _, decoy := range []model.Decision{
		add(other, "first", project, 0, 1),
		add(org, "hidden", project, 0, 1),
		add(org, "first", "other-project", 0, 1),
	} {
		assess(decoy, "reviewer", model.AssessmentCorrect, model.AssessmentSourceManual)
	}
	filters := model.QueryFilters{Project: &project, AgentIDs: []string{"first", "second"}}
	first := func(f model.QueryFilters, want model.Decision) {
		t.Helper()
		for _, query := range []string{"yardstick", literal} {
			got, err := db.SearchDecisionsByText(ctx, org, query, f, 1)
			require.NoError(t, err)
			require.Len(t, got, 1, query)
			assert.Equal(t, query == "yardstick", got[0].FullTextMatch, query)
			assert.Equal(t, want.ID, got[0].Decision.ID, query)
			assert.Positive(t, got[0].SimilarityScore, query)
		}
	}

	first(filters, newer) // Completeness alone cannot change the winner.
	assess(older, "system:citation", model.AssessmentCorrect, model.AssessmentSourceCitation)
	first(filters, newer)
	rows, err := db.SearchDecisionsByText(ctx, org, "yardstick", filters, 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NotNil(t, rows[1].Decision.OutcomeScore)
	assert.Equal(t, float32(1), *rows[1].Decision.OutcomeScore, "keep the all-source cache in the response")

	// An assessment with the same decision ID in another tenant cannot
	// cancel the real review. Corrections replace each assessor's vote.
	addForeignAssessment(older.ID)
	assess(older, "reviewer", model.AssessmentCorrect, model.AssessmentSourceManual)
	first(filters, older)
	// Filter by source before selecting the latest verdict per reviewer.
	assess(older, "reviewer", model.AssessmentIncorrect, model.AssessmentSourceConflict)
	first(filters, older)
	assess(older, "reviewer", model.AssessmentIncorrect, model.AssessmentSourceManual)
	first(filters, newer)
	first(model.QueryFilters{Project: &project, AgentIDs: []string{"first"}}, older)

	assess(older, "observer", model.AssessmentCorrect, model.AssessmentSourceManual)
	first(filters, newer) // One correct and one incorrect tie the neutral default.
	assess(older, "reviewer", model.AssessmentPartiallyCorrect, model.AssessmentSourceManual)
	first(filters, older) // One correct plus half credit beats the neutral default.
	assess(older, "observer", model.AssessmentPartiallyCorrect, model.AssessmentSourceManual)
	first(filters, newer)
	assess(newer, "reviewer", model.AssessmentIncorrect, model.AssessmentSourceManual)
	first(filters, older)
}
