package sqlite_test

import (
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestHistoryScoresReadOnly(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := sqlite.New(ctx, path, slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	add := func(outcome string, previous *uuid.UUID) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: "writer",
			Metadata: map[string]any{"original_confidence": .9, "confidence_adjustment_reasons": []string{"confidence >= 0.8 with no evidence: reduced by 0.15"}},
			Decision: model.Decision{DecisionType: "design", Outcome: outcome, Confidence: .75, SupersedesID: previous}})
		require.NoError(t, err)
		return d
	}
	first := add("Use versioned keys", nil)
	assess := func(reviewer, source string, verdict model.AssessmentOutcome) {
		t.Helper()
		_, err := db.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: first.ID, AssessorAgentID: reviewer, Source: source, Outcome: verdict})
		require.NoError(t, err)
	}
	assess("a", "manual", model.AssessmentCorrect)
	assess("a", "manual", model.AssessmentIncorrect)
	assess("b", "manual", model.AssessmentPartiallyCorrect)
	assess("a", model.AssessmentSourceCitation, model.AssessmentCorrect)
	second := add("Use immutable keys", &first.ID)
	erased := add(model.ErasedSentinel, nil)
	// Hidden decisions still make the run's original confidence ambiguous.
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET run_id=? WHERE org_id=? AND id=?`, first.RunID.String(), org.String(), erased.ID.String())
	require.NoError(t, err)
	reader, err := sqlite.OpenReadOnly(ctx, path, slog.Default())
	require.NoError(t, err)
	defer reader.Close(ctx)
	results := map[uuid.UUID]storage.HistoryScore{}
	emit := func(item storage.HistoryScore) error { results[item.DecisionID] = item; return nil }
	require.NoError(t, reader.HistoryScores(ctx, uuid.New(), emit))
	require.Empty(t, results)
	require.NoError(t, reader.HistoryScores(ctx, org, emit))
	require.Len(t, results, 2)
	before, after := results[first.ID], results[second.ID]
	assert.False(t, before.Current)
	assert.Nil(t, before.LegacyReportedConfidence)
	assert.True(t, after.Current)
	require.NotNil(t, before.ManualOutcomeScore)
	assert.Equal(t, float32(.25), *before.ManualOutcomeScore)
	assert.Nil(t, after.ManualOutcomeScore)
	require.NotNil(t, after.LegacyReportedConfidence)
	assert.InDelta(t, .9, *after.LegacyReportedConfidence, 1e-6)
	assert.Equal(t, float32(.75), after.StoredConfidence)
	assert.Equal(t, "verified", after.Integrity.Status)
	assert.Equal(t, second.ContentHash, after.Integrity.ContentHash)
	// Earlier local builds could leave the hash absent. Neither reading
	// the old content nor explaining a mismatch should repair it.
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET content_hash=NULL WHERE org_id=? AND id=?`, org.String(), second.ID.String())
	require.NoError(t, err)
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET outcome='Changed' WHERE org_id=? AND id=?`, org.String(), first.ID.String())
	require.NoError(t, err)
	require.NoError(t, reader.HistoryScores(ctx, org, emit))
	assert.Equal(t, "no_hash", results[second.ID].Integrity.Status)
	assert.Equal(t, "tampered", results[first.ID].Integrity.Status)
	hits, err := reader.SearchDecisionsByText(ctx, org, "immutable", model.QueryFilters{}, 5)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Empty(t, hits[0].Decision.ContentHash)

	stop := errors.New("stop")
	require.ErrorIs(t, reader.HistoryScores(ctx, org, func(storage.HistoryScore) error { return stop }), stop)
}
