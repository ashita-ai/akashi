//go:build !lite && integration

package storage_test

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func createScoringPair(t *testing.T) storage.ScoringPair {
	t.Helper()
	trace := func() uuid.UUID {
		_, d, err := testDB.CreateTraceTx(context.Background(), storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: "pair-" + uuid.NewString()[:8],
			Decision: model.Decision{DecisionType: "architecture", Outcome: "a decision", Confidence: 0.9},
		})
		require.NoError(t, err)
		return d.ID
	}
	return storage.ScoringPair{OrgID: uuid.Nil, SourceID: trace(), CandidateID: trace(), Version: uuid.NewString()}
}

func makeAttemptDue(t *testing.T, pair storage.ScoringPair) {
	t.Helper()
	tag, err := testDB.Pool().Exec(context.Background(), `
		UPDATE conflict_scoring_pairs SET next_attempt_at=now()-interval '1 second'
		WHERE org_id=$1 AND scorer_version=$2 AND status IN ('retry','running')`, pair.OrgID, pair.Version)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

func TestScoringPairConcurrentClaimsAndRecovery(t *testing.T) {
	ctx := context.Background()
	pair := createScoringPair(t)
	foreign := pair
	foreign.OrgID = uuid.New()
	claim, err := testDB.BeginScoringPair(ctx, foreign, false, 0)
	require.NoError(t, err)
	require.Nil(t, claim)

	const workers = 8
	claims := make([]*storage.ScoringAttempt, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			p := pair
			if i%2 == 0 {
				p.SourceID, p.CandidateID = p.CandidateID, p.SourceID
			}
			claims[i], errs[i] = testDB.BeginScoringPair(ctx, p, false, 0)
		})
	}
	wg.Wait()
	var owner *storage.ScoringAttempt
	for i, got := range claims {
		require.NoError(t, errs[i])
		if got != nil {
			require.Nil(t, owner, "only one worker may pay for either orientation")
			owner = got
		}
	}
	require.NotNil(t, owner)
	require.Equal(t, 1, owner.Attempts)
	otherVersion := pair
	otherVersion.Version = uuid.NewString()
	other, err := testDB.BeginScoringPair(ctx, otherVersion, false, 0)
	require.NoError(t, err)
	require.NotNil(t, other)
	status, err := testDB.FinishScoringPair(ctx, other, "")
	require.NoError(t, err)
	require.Equal(t, "complete", status)

	// A lost process leaves a lease, not a permanently wedged row.
	makeAttemptDue(t, pair)
	due, err := testDB.DueScoringPairs(ctx, pair.Version, 10)
	require.NoError(t, err)
	require.Equal(t, []storage.ScoringPair{owner.ScoringPair}, due)
	next, err := testDB.BeginScoringPair(ctx, due[0], true, 0)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, 2, next.Attempts)
	require.ErrorIs(t, testDB.CheckScoringLease(ctx, owner, time.Minute), storage.ErrNotFound)
	require.NoError(t, testDB.CheckScoringLease(ctx, next, time.Minute))
	_, err = testDB.FinishScoringPair(ctx, owner, "")
	require.ErrorIs(t, err, storage.ErrNotFound, "a delayed worker cannot overwrite a newer attempt")
	second, err := testDB.BeginScoringPair(ctx, due[0], true, 0)
	require.NoError(t, err)
	require.Nil(t, second)
	_, err = testDB.FinishScoringPair(ctx, next, "")
	require.NoError(t, err)
	claim, err = testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	assert.Nil(t, claim, "success survives independent sweeps")
}

func TestScoringPairBackoffAndExhaustion(t *testing.T) {
	ctx := context.Background()
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("last-attempt-crash-%t", crash), func(t *testing.T) {
			pair := createScoringPair(t)
			for i := 1; i <= storage.MaxScoringAttempts; i++ {
				a, err := testDB.BeginScoringPair(ctx, pair, i > 1, 0)
				require.NoError(t, err)
				require.NotNil(t, a)
				require.Equal(t, i, a.Attempts)
				if crash && i == storage.MaxScoringAttempts {
					makeAttemptDue(t, pair)
					break
				}
				status, err := testDB.FinishScoringPair(ctx, a, "timeout")
				require.NoError(t, err)
				if i == storage.MaxScoringAttempts {
					require.Equal(t, "exhausted", status)
					break
				}
				require.Equal(t, "retry", status)
				var delay int
				require.NoError(t, testDB.Pool().QueryRow(ctx, `
					SELECT EXTRACT(EPOCH FROM next_attempt_at-updated_at)::int
					FROM conflict_scoring_pairs WHERE org_id=$1 AND scorer_version=$2`, pair.OrgID, pair.Version).Scan(&delay))
				assert.Equal(t, 60<<(i-1), delay)
				early, err := testDB.BeginScoringPair(ctx, pair, true, 0)
				require.NoError(t, err)
				require.Nil(t, early)
				makeAttemptDue(t, pair)
			}
			due, err := testDB.DueScoringPairs(ctx, pair.Version, 10)
			require.NoError(t, err)
			require.Empty(t, due)
			var status string
			require.NoError(t, testDB.Pool().QueryRow(ctx, `
				SELECT status FROM conflict_scoring_pairs WHERE org_id=$1 AND scorer_version=$2`, pair.OrgID, pair.Version).Scan(&status))
			require.Equal(t, "exhausted", status)
			t.Run("operator replay", func(t *testing.T) { testScoringReplay(t, pair) })
		})
	}
}

// Exercise the same psql script operators use, against the disposable DB.
func testScoringReplay(t *testing.T, pair storage.ScoringPair) {
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql not installed")
	}
	cfg := testDB.Pool().Config().ConnConfig
	run := func(org uuid.UUID, extra ...string) string {
		t.Helper()
		args := append([]string{"-X", "-w", "-v", "org_id=" + org.String()}, extra...)
		cmd := exec.CommandContext(context.Background(), psql, append(args, "-f", "../../scripts/scoring-retries.sql")...)
		// Never inherit an operator's PGHOSTADDR or PGSERVICE override.
		cmd.Env = []string{
			"PGHOST=" + cfg.Host, fmt.Sprintf("PGPORT=%d", cfg.Port), "PGDATABASE=" + cfg.Database,
			"PGUSER=" + cfg.User, "PGPASSWORD=" + cfg.Password, "PGSSLMODE=disable",
		}
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return string(output)
	}
	require.Contains(t, run(pair.OrgID), pair.Version)
	require.NotContains(t, run(uuid.New()), pair.Version)
	a, b := pair.SourceID.String(), pair.CandidateID.String()
	if a > b {
		a, b = b, a
	}
	args := []string{"-v", "replay=on", "-v", "decision_a_id=" + a, "-v", "decision_b_id=" + b, "-v", "scorer_version=" + pair.Version}
	replacement := pair
	replacement.Version = "v1-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	switchVersion := append(slices.Clone(args), "-v", "target_version="+replacement.Version)
	require.Contains(t, run(uuid.New(), switchVersion...), "INSERT 0 0")
	require.Contains(t, run(pair.OrgID, switchVersion...), "INSERT 0 1")
	require.Contains(t, run(pair.OrgID, switchVersion...), "INSERT 0 0")
	due, err := testDB.DueScoringPairs(t.Context(), replacement.Version, 10)
	require.NoError(t, err)
	require.Equal(t, []storage.ScoringPair{replacement}, due, "preserve input direction")
	require.Contains(t, run(pair.OrgID), pair.Version, "keep the original failure")
	require.Contains(t, run(uuid.New(), args...), "UPDATE 0")
	require.Contains(t, run(pair.OrgID, args...), "UPDATE 1")
	require.Contains(t, run(pair.OrgID, args...), "UPDATE 0")
	next, err := testDB.BeginScoringPair(context.Background(), pair, true, 0)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, 1, next.Attempts)
}

func TestErasedDecisionRejectsLateScoringWork(t *testing.T) {
	ctx := t.Context()
	pair := createScoringPair(t)
	_, err := testDB.EraseDecision(ctx, pair.OrgID, pair.SourceID, "test", "admin", nil)
	require.NoError(t, err)
	_, err = testDB.GetDecisionForScoring(ctx, pair.SourceID, pair.OrgID)
	assert.ErrorIs(t, err, storage.ErrNotFound)
	claim, err := testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	assert.Nil(t, claim, "an erased decision must not start a paid validation")
	id, inserted, err := testDB.UpsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: pair.OrgID, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: pair.SourceID, DecisionBID: pair.CandidateID,
		AgentA: "before-erasure", AgentB: "other", DecisionTypeA: "architecture", DecisionTypeB: "architecture",
		OutcomeA: "pre-erasure text", OutcomeB: "other text",
	})
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, uuid.Nil, id)
	// A response to an embedding request made before erasure must neither
	// restore the vectors nor cause the decision to be indexed again.
	v := make([]float32, 1024)
	v[0] = 1
	vec := pgvector.NewVector(v)
	require.NoError(t, testDB.BackfillEmbedding(ctx, pair.SourceID, pair.OrgID, vec))
	require.NoError(t, testDB.BackfillOutcomeEmbedding(ctx, pair.SourceID, pair.OrgID, vec))
	batch := []storage.EmbeddingBackfillItem{
		{DecisionID: pair.SourceID, OrgID: pair.OrgID, Embedding: vec},
		{DecisionID: pair.CandidateID, OrgID: pair.OrgID, Embedding: vec},
	}
	for _, write := range []func(context.Context, []storage.EmbeddingBackfillItem) (int, error){testDB.BackfillEmbeddingsBatch, testDB.BackfillOutcomeEmbeddingsBatch} {
		n, err := write(ctx, batch)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	}
	var clear, queued bool
	require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT embedding IS NULL AND outcome_embedding IS NULL,
		EXISTS(SELECT 1 FROM search_outbox WHERE org_id=$1 AND decision_id=$2 AND operation='upsert')
		FROM decisions WHERE org_id=$1 AND id=$2`, pair.OrgID, pair.SourceID).Scan(&clear, &queued))
	assert.True(t, clear)
	assert.False(t, queued)
}

func TestUnfinishedScoringScopeAndRecovery(t *testing.T) {
	ctx := t.Context()
	pair := createScoringPair(t)
	var a, b string
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT a.agent_id, b.agent_id FROM decisions a JOIN decisions b ON a.org_id=b.org_id
		WHERE a.org_id=$1 AND a.id=$2 AND b.id=$3`, pair.OrgID, pair.SourceID, pair.CandidateID).Scan(&a, &b))
	f := storage.ConflictGroupFilters{AgentID: &a}
	check := func(want bool) {
		t.Helper()
		got, err := testDB.HasUnfinishedScoring(ctx, pair.OrgID, f)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	claim, err := testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	require.NotNil(t, claim)
	check(false)
	_, err = testDB.FinishScoringPair(ctx, claim, "model_unavailable")
	require.NoError(t, err)
	check(true)
	foreign, err := testDB.HasUnfinishedScoring(ctx, uuid.New(), f)
	require.NoError(t, err)
	assert.False(t, foreign)
	f.ScoringDecisionIDs = []uuid.UUID{uuid.New()}
	check(false)
	f.ScoringDecisionIDs = []uuid.UUID{pair.CandidateID}
	check(true)
	f.ScoringDecisionIDs = []uuid.UUID{pair.SourceID}
	f.Granted = map[string]bool{}
	check(false)
	f.Granted[a], f.Granted[b] = true, false
	check(false)
	f.Granted[b] = true
	check(true)
	other, kind, cross, self := "unrelated", "ARCHITECTURE", "cross_agent", "self_contradiction"
	f.Project = &other
	check(false)
	f.Project, f.DecisionType = nil, &other
	check(false)
	f.DecisionType, f.ConflictKind = &kind, &self
	check(false)
	f.ConflictKind = &cross
	check(true)
	// Completion of the same pair under a replacement version clears the
	// warning. The original failed record remains available for auditing.
	pair.Version = uuid.NewString()
	claim, err = testDB.BeginScoringPair(ctx, pair, false, 0)
	require.NoError(t, err)
	require.NotNil(t, claim)
	check(true)
	_, err = testDB.FinishScoringPair(ctx, claim, "")
	require.NoError(t, err)
	check(false)
}
