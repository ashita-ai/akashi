//go:build !lite && integration

package conflicts

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// retryJudge returns one positive, one negative and a timeout in a single wave.
type retryJudge struct {
	mu      sync.Mutex
	version string
	calls   map[uuid.UUID]int
	failing bool
}

func (j *retryJudge) ScorerVersion() string { return j.version }

func (j *retryJudge) ScorePair(_ context.Context, _, b model.Decision) (float32, string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls[b.ID]++
	switch b.Outcome {
	case "Use HTTP":
		if j.failing {
			return 0, "", context.DeadlineExceeded
		}
	case "Use a proxy":
		return 0, "", nil
	}
	return 1, "Protocol incompatibility", nil
}

func TestScoringRetryDoesNotChargeSiblings(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	project := "retry-" + uuid.NewString()
	topic := makeEmbedding(713, 1)
	trace := func(i int, outcome string) uuid.UUID {
		t.Helper()
		agent := fmt.Sprintf("retry-%d-%s", i, uuid.NewString()[:8])
		_, err := testDB.CreateAgent(ctx, model.Agent{AgentID: agent, Name: agent, Role: model.RoleAgent, OrgID: orgID})
		require.NoError(t, err)
		vec := makeEmbedding(714+i, 1)
		d, err := testDB.CreateDecision(ctx, model.Decision{
			OrgID: orgID, RunID: createRun(t, agent, orgID).ID, AgentID: agent,
			DecisionType: "architecture", Outcome: outcome, Confidence: 0.9,
			AgentContext: map[string]any{"client": map[string]any{"project": project}},
			Embedding:    &topic, OutcomeEmbedding: &vec,
		})
		require.NoError(t, err)
		return d.ID
	}
	source, failed, positive, negative := trace(0, "Use gRPC"), trace(1, "Use HTTP"), trace(2, "Use SOAP"), trace(3, "Use a proxy")
	newScorer := func(j *retryJudge) *Scorer {
		return NewScorer(testDB, slog.Default(), 0.1, nil, 1, 0).
			WithCandidateFinder(storage.NewPgCandidateFinder(testDB)).
			WithPairwiseScorer(j).WithBackfillWindow(time.Nanosecond)
	}
	first := &retryJudge{version: project, calls: map[uuid.UUID]int{}, failing: true}
	scorer := newScorer(first)
	scorer.ScoreForDecision(ctx, source, orgID)
	scorer.ScoreForDecision(ctx, source, orgID)
	require.Equal(t, map[uuid.UUID]int{failed: 1, positive: 1, negative: 1}, first.calls)
	var status, reason string
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT status,last_error FROM conflict_scoring_pairs
		WHERE org_id=$1 AND scorer_version=$2 AND (decision_a_id=$3 OR decision_b_id=$3)`,
		orgID, scorer.scoringVersion(), failed).Scan(&status, &reason))
	assert.Equal(t, "retry", status)
	assert.Equal(t, "timeout", reason)
	tag, err := testDB.Pool().Exec(ctx, `
		UPDATE conflict_scoring_pairs SET next_attempt_at=now()
		WHERE org_id=$1 AND scorer_version=$2 AND status='retry'`, orgID, scorer.scoringVersion())
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())

	// Distinct scorer versions cannot take each other's outstanding work.
	alternative := &retryJudge{version: project + "-new", calls: map[uuid.UUID]int{}}
	n, err := newScorer(alternative).BackfillScoring(ctx, 1)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, alternative.calls)

	recovered := &retryJudge{version: project, calls: map[uuid.UUID]int{}}
	restarted := newScorer(recovered)
	n, err = restarted.BackfillScoring(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	restarted.ScoreForDecision(ctx, source, orgID)
	assert.Equal(t, map[uuid.UUID]int{failed: 1}, recovered.calls)
	var count int
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT count(*) FROM scored_conflicts WHERE org_id=$1 AND (decision_a_id=$2 OR decision_b_id=$2)
		AND status='open'`, orgID, source).Scan(&count))
	assert.Equal(t, 2, count, "positive sibling and recovered conflict")
}

func TestScoringRetriesRecheckScopeAndRetirements(t *testing.T) {
	ctx := context.Background()
	for _, move := range []bool{true, false} {
		t.Run(fmt.Sprintf("project-moved-%t", move), func(t *testing.T) {
			source, candidate, orgID := seedDisjointResourcePair(t, ctx)
			judge := &retryJudge{version: source.String(), calls: map[uuid.UUID]int{}}
			scorer := NewScorer(testDB, slog.Default(), 0.1, nil, 1, 0).WithPairwiseScorer(judge)
			pair := storage.ScoringPair{OrgID: orgID, SourceID: source, CandidateID: candidate, Version: scorer.scoringVersion()}
			attempt, err := testDB.BeginScoringPair(ctx, pair, false, 0)
			require.NoError(t, err)
			require.NotNil(t, attempt)
			_, err = testDB.Pool().Exec(ctx, `
				UPDATE conflict_scoring_pairs SET next_attempt_at=now()
				WHERE org_id=$1 AND scorer_version=$2`, orgID, pair.Version)
			require.NoError(t, err)
			if move {
				_, err = testDB.UpdateDecisionProject(ctx, orgID, candidate, "unrelated", nil)
			} else {
				err = testDB.RetractDecision(ctx, orgID, candidate, "stale", "reviewer", nil)
			}
			require.NoError(t, err)
			require.NoError(t, scorer.retryPair(ctx, pair))
			require.Empty(t, judge.calls)
			var status string
			require.NoError(t, testDB.Pool().QueryRow(ctx, `
				SELECT status FROM conflict_scoring_pairs WHERE org_id=$1 AND scorer_version=$2`, orgID, pair.Version).Scan(&status))
			require.Equal(t, "complete", status)
		})
	}
}

func TestForcedRescoreInvalidatesCurrentLedgerAndDiscovery(t *testing.T) {
	ctx := context.Background()
	source, candidate, orgID := seedDisjointResourcePair(t, ctx)
	judge := &retryJudge{version: source.String(), calls: map[uuid.UUID]int{}}
	scorer := NewScorer(testDB, slog.Default(), 0.1, nil, 1, 0).WithPairwiseScorer(judge)
	pair := storage.ScoringPair{OrgID: orgID, SourceID: source, CandidateID: candidate, Version: scorer.scoringVersion()}
	different := pair
	different.Version = uuid.NewString()
	for _, key := range []storage.ScoringPair{pair, different} {
		a, err := testDB.BeginScoringPair(ctx, key, false, 0)
		require.NoError(t, err)
		require.NotNil(t, a)
		_, err = testDB.FinishScoringPair(ctx, a, "")
		require.NoError(t, err)
	}
	require.NoError(t, testDB.MarkDecisionConflictScored(ctx, source, orgID))
	_, err := scorer.ClearAllConflicts(ctx)
	require.NoError(t, err)
	var pending bool
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT conflict_scored_at IS NULL FROM decisions WHERE id=$1 AND org_id=$2 AND valid_to IS NULL`,
		source, orgID).Scan(&pending))
	require.True(t, pending, "a forced rescore must rediscover the source")
	other, err := testDB.BeginScoringPair(ctx, different, false, 0)
	require.NoError(t, err)
	require.Nil(t, other, "an independent scorer's completed pair is unaffected")
	current, err := testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	require.NotNil(t, current, "the current scorer must be allowed to replace its previous result")
}
