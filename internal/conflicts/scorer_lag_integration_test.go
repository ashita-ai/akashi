//go:build !lite && integration

package conflicts

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Simulate an upsert completing just after ANN returned its empty snapshot.
type finishingIndex struct {
	afterSearch func()
}

func (f finishingIndex) FindSimilar(context.Context, uuid.UUID, []float32, uuid.UUID, []string, int) ([]search.Result, error) {
	f.afterSearch()
	return nil, nil
}

func TestScoringDuringIndexLag(t *testing.T) {
	ctx := t.Context()
	newOrg := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := testDB.Pool().Exec(ctx, `INSERT INTO organizations (id, name, slug) VALUES ($1,$2,$2)`, id, "lag-"+id.String())
		require.NoError(t, err)
		return id
	}
	org, other := newOrg(), newOrg()
	_, err := testDB.Pool().Exec(ctx, `INSERT INTO project_links (org_id,project_a,project_b,created_by)
		VALUES ($1,'api','worker','reviewer')`, org)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-time.Hour)
	trace := func(tenant uuid.UUID, project string, created, valid time.Time) uuid.UUID {
		t.Helper()
		agent := uuid.NewString()
		topic, outcome := makeEmbedding(710, 1), makeEmbedding(711, 1)
		d, err := testDB.CreateDecision(ctx, model.Decision{
			OrgID: tenant, RunID: createRun(t, agent, tenant).ID, AgentID: agent,
			DecisionType: "architecture", Outcome: "Use a queue", Confidence: .9,
			AgentContext: map[string]any{"client": map[string]any{"project": project}},
			Embedding:    &topic, OutcomeEmbedding: &outcome, CreatedAt: created, ValidFrom: valid,
		})
		require.NoError(t, err)
		return d.ID
	}
	source := trace(org, "api", old, old)
	queued := trace(org, "api", old, old)
	linked := trace(org, "worker", now, old.Add(time.Minute))
	indexed := trace(org, "api", old, old)
	_, err = testDB.Pool().Exec(ctx, `DELETE FROM search_outbox WHERE org_id=$1 AND decision_id IN ($2,$3)`, org, linked, indexed)
	require.NoError(t, err)
	trace(other, "api", old, old)
	trace(org, "other", now, old)
	erased := trace(org, "api", old, old)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
		VALUES ($1,$2,'admin','old','erased')`, erased, org)
	require.NoError(t, err)
	// More recent out-of-window candidates must not fill all SQL slots.
	for range hotZoneCandidateLimit {
		trace(org, "api", now, old.Add(time.Minute+time.Second))
	}

	d, err := testDB.GetDecisionForScoring(ctx, source, org)
	require.NoError(t, err)
	scorer := NewScorer(testDB, slog.Default(), 0.1, nil, 1, 0).WithMaxGap(time.Minute)
	lookup := func() []uuid.UUID {
		t.Helper()
		candidates, complete := scorer.fetchCandidatesWithStore(ctx, testDB, d, source, org, now)
		require.True(t, complete)
		var ids []uuid.UUID
		for _, c := range candidates {
			ids = append(ids, c.ID)
		}
		return ids
	}
	scorer.WithCandidateFinder(&mockCandidateFinder{})
	assert.ElementsMatch(t, []uuid.UUID{queued, linked}, lookup())

	scorer.WithCandidateFinder(finishingIndex{afterSearch: func() {
		_, err := testDB.Pool().Exec(ctx, `DELETE FROM search_outbox WHERE org_id=$1 AND decision_id=$2`, org, queued)
		require.NoError(t, err)
	}})
	assert.ElementsMatch(t, []uuid.UUID{queued, linked}, lookup(), "pending work must be captured before ANN")

	// Overflow must not mark a decision scored until the remaining upserts
	// are visible to ANN. A direct PostgreSQL finder has no such dependency.
	for range hotZoneCandidateLimit + 1 {
		trace(org, "api", old, old)
	}
	scorer.WithCandidateFinder(&mockCandidateFinder{})
	candidates, complete := scorer.fetchCandidates(ctx, d, source, org)
	require.False(t, complete)
	require.Len(t, candidates, hotZoneCandidateLimit)
	require.False(t, scorer.scoreForDecision(ctx, source, org, nil))
	isScored := func() bool {
		t.Helper()
		var scored bool
		require.NoError(t, testDB.Pool().QueryRow(ctx,
			`SELECT conflict_scored_at IS NOT NULL FROM decisions WHERE org_id=$1 AND id=$2`, org, source).Scan(&scored))
		return scored
	}
	require.False(t, isScored())

	scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	_, complete = scorer.fetchCandidates(ctx, d, source, org)
	require.True(t, complete)

	_, err = testDB.Pool().Exec(ctx, `DELETE FROM search_outbox WHERE org_id=$1`, org)
	require.NoError(t, err)
	judge := &retryJudge{version: source.String(), calls: map[uuid.UUID]int{}}
	scorer.WithCandidateFinder(&mockCandidateFinder{results: []search.Result{{DecisionID: queued}, {DecisionID: linked}}}).
		WithPairwiseScorer(judge)
	require.True(t, scorer.scoreForDecision(ctx, source, org, nil))
	require.True(t, isScored())
	assert.Equal(t, map[uuid.UUID]int{queued: 1, linked: 1}, judge.calls)
}
