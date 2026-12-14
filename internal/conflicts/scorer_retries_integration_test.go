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
	for _, change := range []string{"project-moved", "retired", "erased", "new-revision"} {
		t.Run(change, func(t *testing.T) {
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
			switch change {
			case "project-moved":
				_, err = testDB.UpdateDecisionProject(ctx, orgID, candidate, "unrelated", nil)
			case "retired":
				err = testDB.RetractDecision(ctx, orgID, candidate, "stale", "reviewer", nil)
			case "erased":
				_, err = testDB.EraseDecision(ctx, orgID, candidate, "test", "reviewer", nil)
			case "new-revision":
				_, err = testDB.Pool().Exec(ctx, `
					INSERT INTO decision_supersedes (org_id,superseding_id,superseded_id,relationship,is_primary)
					VALUES ($1,$2,$3,'supersedes',false)`, orgID, source, candidate)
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

func TestScoringRetryOnFailedSupersessionWrite(t *testing.T) {
	ctx := t.Context()
	src, cand, org := seedDisjointResourcePair(t, ctx)
	scorer := NewScorer(testDB, slog.Default(), 0.1, &scorerMockValidator{}, 1, 0)
	pair := storage.ScoringPair{OrgID: org, SourceID: src, CandidateID: cand, Version: scorer.scoringVersion()}
	attempt, err := testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	// PostgreSQL text rejects NUL bytes. Trigger a real failed suggestion
	// insert without disrupting any other operation on the shared database.
	result := validatedCandidate{
		attempt:   attempt,
		candidate: candidateToValidate{sc: candidateScore{cand: model.Decision{ID: cand, OrgID: org}}},
		verdict:   validationVerdict{supersession: &ValidationResult{Relationship: "supersession", SupersedingSide: "A", ReplacementEvidence: "invalid\x00text"}},
	}
	saved, err := scorer.commitValidation(ctx, model.Decision{ID: src, OrgID: org}, nil, result)
	require.NoError(t, err)
	require.False(t, saved)
	var status, reason string
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT status,last_error FROM conflict_scoring_pairs WHERE org_id=$1 AND scorer_version=$2
		AND (decision_a_id=$3 OR decision_b_id=$3)`, org, pair.Version, src).Scan(&status, &reason))
	assert.Equal(t, "retry", status)
	assert.Equal(t, "persistence", reason)
}

func TestScoringSendsExactOppositesToJudge(t *testing.T) {
	ctx := t.Context()
	for _, verdict := range []string{"contradiction", "complementary"} {
		t.Run(verdict, func(t *testing.T) {
			org := uuid.Nil
			project := "directive-" + uuid.NewString()
			trace := func(outcome string, axis int) uuid.UUID {
				t.Helper()
				agent := "directive-" + uuid.NewString()[:8]
				_, err := testDB.CreateAgent(ctx, model.Agent{OrgID: org, AgentID: agent, Name: agent, Role: model.RoleAgent})
				require.NoError(t, err)
				topic, body := makeEmbedding(axis, 1), makeEmbedding(402, 1)
				d, err := testDB.CreateDecision(ctx, model.Decision{OrgID: org, AgentID: agent, RunID: createRun(t, agent, org).ID,
					DecisionType: "policy", Outcome: outcome, Confidence: 0.9,
					AgentContext: map[string]any{"client": map[string]any{"project": project}},
					Embedding:    &topic, OutcomeEmbedding: &body})
				require.NoError(t, err)
				return d.ID
			}
			source := trace("Enable TLS for workers.", 400)
			trace("Disable TLS for workers.", 401)
			trace("Disable TLS for analytics.", 401)
			validator := &scorerMockValidator{result: ValidationResult{Relationship: verdict, SharedQuestion: "Should workers use TLS?"}}
			scorer := NewScorer(testDB, slog.Default(), 0.3, validator, 1, 0).WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
			scorer.ScoreForDecision(ctx, source, org)
			scorer.ScoreForDecision(ctx, source, org)
			assert.Equal(t, 1, validator.calls, "only the exact match reaches the judge and replay is deduplicated")
			var count int
			require.NoError(t, testDB.Pool().QueryRow(ctx, `
				SELECT count(*) FROM scored_conflicts WHERE org_id=$1 AND (decision_a_id=$2 OR decision_b_id=$2)
				AND status='open'`, org, source).Scan(&count))
			assert.Equal(t, verdict == "contradiction", count == 1, "judge decides whether an open conflict exists")
		})
	}
}

func TestScoringDropsInFlightVerdictAfterErasure(t *testing.T) {
	ctx := t.Context()
	a, b, org := seedDisjointResourcePair(t, ctx)
	d, err := testDB.GetDecisionForScoring(ctx, a, org)
	require.NoError(t, err)
	other, err := testDB.GetDecisionForScoring(ctx, b, org)
	require.NoError(t, err)
	scorer := NewScorer(testDB, slog.Default(), 0.1, &scorerMockValidator{}, 1, 0)
	pair := storage.ScoringPair{OrgID: org, SourceID: a, CandidateID: b, Version: uuid.NewString()}
	attempt, err := testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	_, err = testDB.EraseDecision(ctx, org, a, "test", "admin", nil)
	require.NoError(t, err)
	saved, err := scorer.commitValidation(ctx, d, nil, validatedCandidate{
		attempt: attempt, candidate: candidateToValidate{sc: candidateScore{cand: other}},
		verdict: validationVerdict{method: "llm_v2"}, isConflict: true,
	})
	require.NoError(t, err)
	require.False(t, saved)
	var status string
	var leaked bool
	require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT status,EXISTS(
		SELECT 1 FROM conflict_groups WHERE org_id=$1 AND group_topic=$3 AND $4 IN(agent_a,agent_b))
		FROM conflict_scoring_pairs WHERE org_id=$1 AND scorer_version=$2`, org, pair.Version, storage.TruncateOutcome(d.Outcome, 120), d.AgentID).Scan(&status, &leaked))
	require.Equal(t, "complete", status)
	require.False(t, leaked)
}
