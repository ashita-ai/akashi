//go:build !lite && integration

package conflicts

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/telemetry"
	"github.com/ashita-ai/akashi/internal/testutil"
)

var testDB *storage.DB

func TestMain(m *testing.M) {
	tc := testutil.MustStartTimescaleDB()

	ctx := context.Background()
	var err error
	testDB, err = tc.NewTestDB(ctx, testutil.TestLogger())
	if err != nil {
		tc.Terminate()
		fmt.Fprintf(os.Stderr, "test db: %v\n", err)
		os.Exit(1)
	}
	if err := testDB.EnsureDefaultOrg(ctx); err != nil {
		tc.Terminate()
		fmt.Fprintf(os.Stderr, "ensure default org: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()
	tc.Terminate()
	os.Exit(code)
}

func TestCosineSimilarity(t *testing.T) {
	// Identical vectors -> 1.0
	a := []float32{1, 0, 0}
	b := []float32{1, 0, 0}
	assert.InDelta(t, 1.0, cosineSimilarity(a, b), 1e-6)

	// Orthogonal -> 0
	c := []float32{1, 0, 0}
	d := []float32{0, 1, 0}
	assert.InDelta(t, 0.0, cosineSimilarity(c, d), 1e-6)

	// Opposite -> -1
	e := []float32{1, 0, 0}
	f := []float32{-1, 0, 0}
	assert.InDelta(t, -1.0, cosineSimilarity(e, f), 1e-6)

	// 45 degrees -> ~0.707
	g := []float32{1, 0, 0}
	h := []float32{1, 1, 0}
	sim := cosineSimilarity(g, h)
	assert.InDelta(t, 0.707, sim, 0.01)

	// Empty / mismatched -> 0
	assert.InDelta(t, 0.0, cosineSimilarity([]float32{}, []float32{}), 1e-6)
	assert.InDelta(t, 0.0, cosineSimilarity([]float32{1}, []float32{1, 2}), 1e-6)

	// Zero vector -> 0
	assert.InDelta(t, 0.0, cosineSimilarity([]float32{0, 0}, []float32{1, 1}), 1e-6)
}

func TestCosineSimilarity_NilSlices(t *testing.T) {
	// nil slices should return 0 (treated as empty by len check).
	assert.InDelta(t, 0.0, cosineSimilarity(nil, nil), 1e-6)
	assert.InDelta(t, 0.0, cosineSimilarity(nil, []float32{1, 0}), 1e-6)
	assert.InDelta(t, 0.0, cosineSimilarity([]float32{1, 0}, nil), 1e-6)
}

func TestCosineSimilarity_HighDimensional(t *testing.T) {
	// Two identical high-dimensional vectors should still yield 1.0.
	dims := 1024
	a := make([]float32, dims)
	b := make([]float32, dims)
	for i := range a {
		a[i] = float32(i) * 0.001
		b[i] = float32(i) * 0.001
	}
	// a[0] and b[0] are 0, but the rest are nonzero so norm is nonzero.
	assert.InDelta(t, 1.0, cosineSimilarity(a, b), 1e-5)

	// Negate b to get -1.0.
	for i := range b {
		b[i] = -b[i]
	}
	assert.InDelta(t, -1.0, cosineSimilarity(a, b), 1e-5)
}

func TestCosineSimilarity_BothZeroVectors(t *testing.T) {
	// Two zero vectors should return 0, not NaN.
	a := []float32{0, 0, 0}
	b := []float32{0, 0, 0}
	assert.InDelta(t, 0.0, cosineSimilarity(a, b), 1e-6)
}

func TestNewScorer_DefaultThreshold(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0, nil, 0, 0)
	assert.Equal(t, 0.30, scorer.threshold)

	scorer = NewScorer(nil, slog.Default(), -0.5, nil, 0, 0)
	assert.Equal(t, 0.30, scorer.threshold)

	scorer = NewScorer(nil, slog.Default(), 0.5, nil, 0, 0)
	assert.Equal(t, 0.5, scorer.threshold)
}

func TestNewScorer_DefaultScoringThresholds(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, 0.60, scorer.claimTopicSimFloor, "default claimTopicSimFloor")
	assert.Equal(t, 0.15, scorer.claimDivFloor, "default claimDivFloor")
	assert.Equal(t, 0.7, scorer.decisionTopicSimFloor, "default decisionTopicSimFloor")
}

func TestWithScoringThresholds(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0).
		WithScoringThresholds(0.55, 0.20, 0.65)
	assert.Equal(t, 0.55, scorer.claimTopicSimFloor)
	assert.Equal(t, 0.20, scorer.claimDivFloor)
	assert.Equal(t, 0.65, scorer.decisionTopicSimFloor)
}

func TestWithScoringThresholds_ZeroPreservesDefaults(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0).
		WithScoringThresholds(0, 0, 0)
	assert.Equal(t, 0.60, scorer.claimTopicSimFloor, "zero should preserve default")
	assert.Equal(t, 0.15, scorer.claimDivFloor, "zero should preserve default")
	assert.Equal(t, 0.7, scorer.decisionTopicSimFloor, "zero should preserve default")
}

func TestNewScorer_NotNil(t *testing.T) {
	scorer := NewScorer(testDB, slog.Default(), 0.4, stubConflictValidator{}, 0, 0)
	require.NotNil(t, scorer)
	assert.Equal(t, 0.4, scorer.threshold)
	assert.NotNil(t, scorer.db)
	assert.NotNil(t, scorer.logger)
}

func TestPtr(t *testing.T) {
	v := ptr(42)
	require.NotNil(t, v)
	assert.Equal(t, 42, *v)

	s := ptr("hello")
	require.NotNil(t, s)
	assert.Equal(t, "hello", *s)
}

func TestPtr_FloatAndBool(t *testing.T) {
	f := ptr(3.14)
	require.NotNil(t, f)
	assert.InDelta(t, 3.14, *f, 1e-9)

	b := ptr(true)
	require.NotNil(t, b)
	assert.True(t, *b)
}

// stubConflictValidator always returns "contradiction" like NoopValidator, but
// is a distinct type so the scorer does not apply the noop claim gate to it.
// Use this in tests that verify embedding math and expect conflicts to be
// inserted without claim-level confirmation.
type stubConflictValidator struct{}

func (stubConflictValidator) Validate(_ context.Context, _ ValidateInput) (ValidationResult, error) {
	return ValidationResult{
		Relationship: "contradiction",
		Category:     "strategic",
		Severity:     "medium",
	}, nil
}

// makeEmbedding creates a 1024-dim vector with value at position idx and zeroes elsewhere.
// This produces sparse, orthogonal-ish vectors for deterministic similarity testing.
func makeEmbedding(idx int, value float32) pgvector.Vector {
	v := make([]float32, 1024)
	v[idx%1024] = value
	return pgvector.NewVector(v)
}

// createRun creates an agent run for the given agent, required as a FK target for decisions.
func createRun(t *testing.T, agentID string, orgID uuid.UUID) model.AgentRun {
	t.Helper()
	run, err := testDB.CreateRun(context.Background(), model.CreateRunRequest{
		AgentID: agentID,
		OrgID:   orgID,
	})
	require.NoError(t, err)
	return run
}

func TestScoreForDecision(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	// Create an agent for the decisions.
	suffix := uuid.New().String()[:8]
	agentID := "scorer-agent-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID,
		OrgID:   orgID,
		Name:    agentID,
		Role:    model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	// Create two decisions with the same topic embedding (high topic similarity)
	// but different outcome embeddings (high outcome divergence).
	// This should produce a conflict with significance above threshold.
	topicEmb := makeEmbedding(0, 1.0)    // identical topic
	outcomeEmbA := makeEmbedding(1, 1.0) // outcome A: [0, 1, 0, ...]
	outcomeEmbB := makeEmbedding(2, 1.0) // outcome B: [0, 0, 1, ...] -- orthogonal to A
	decisionA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID:            runA.ID,
		AgentID:          agentID,
		OrgID:            orgID,
		DecisionType:     "architecture",
		Outcome:          "chose Redis for caching",
		Confidence:       0.8,
		Embedding:        &topicEmb,
		OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	decisionB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID:            runB.ID,
		AgentID:          agentID,
		OrgID:            orgID,
		DecisionType:     "architecture",
		Outcome:          "chose Memcached for caching",
		Confidence:       0.7,
		Embedding:        &topicEmb,
		OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Use a low threshold so the conflict is detected.
	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// Score for decisionB — it should find decisionA as a conflict.
	scorer.ScoreForDecision(ctx, decisionB.ID, orgID)

	// Verify that a conflict was inserted.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)

	// Find the conflict involving our two decisions.
	var found bool
	for _, c := range conflicts {
		aMatches := c.DecisionAID == decisionA.ID || c.DecisionBID == decisionA.ID
		bMatches := c.DecisionAID == decisionB.ID || c.DecisionBID == decisionB.ID
		if aMatches && bMatches {
			found = true
			assert.Equal(t, model.ConflictKindSelfContradiction, c.ConflictKind,
				"same agent should produce self_contradiction")
			assert.Equal(t, "llm_v2", c.ScoringMethod,
				"stubConflictValidator is a non-noop validator, so scoring method is llm_v2")
			require.NotNil(t, c.TopicSimilarity)
			assert.InDelta(t, 1.0, *c.TopicSimilarity, 0.01,
				"identical topic embeddings should yield ~1.0 topic similarity")
			require.NotNil(t, c.OutcomeDivergence)
			assert.InDelta(t, 1.0, *c.OutcomeDivergence, 0.01,
				"orthogonal outcome embeddings should yield ~1.0 outcome divergence")
			require.NotNil(t, c.Significance)
			assert.Greater(t, *c.Significance, 0.1,
				"significance should exceed the scorer threshold")
			break
		}
	}
	assert.True(t, found, "expected a conflict between decisionA and decisionB")
}

func TestScoreForDecision_NoEmbeddings(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "no-emb-agent-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID,
		OrgID:   orgID,
		Name:    agentID,
		Role:    model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)

	// Create a decision without embeddings.
	d, err := testDB.CreateDecision(ctx, model.Decision{
		RunID:        run.ID,
		AgentID:      agentID,
		OrgID:        orgID,
		DecisionType: "code_review",
		Outcome:      "approved PR",
		Confidence:   0.9,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// Should return early without error (decision lacks embeddings).
	scorer.ScoreForDecision(ctx, d.ID, orgID)
	// No panic or error is the assertion; the function logs and returns.
}

func TestScoreForDecision_CrossAgent(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]

	// Create two different agents.
	agentA := "cross-a-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentA, OrgID: orgID, Name: agentA, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	agentB := "cross-b-" + suffix
	_, err = testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentB, OrgID: orgID, Name: agentB, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)

	// Same topic, divergent outcomes.
	topicEmb := makeEmbedding(10, 1.0)
	outcomeA := makeEmbedding(11, 1.0)
	outcomeB := makeEmbedding(12, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "deployment", Outcome: "deploy to us-east-1", Confidence: 0.8,
		Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "deployment", Outcome: "deploy to eu-west-1", Confidence: 0.7,
		Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, model.ConflictKindCrossAgent, c.ConflictKind,
				"different agents should produce cross_agent conflict")
			break
		}
	}
	assert.True(t, found, "expected a cross-agent conflict between dA and dB")
}

func TestBackfillScoring(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Use a dedicated org to isolate backfill from other tests' decisions.
	orgID := uuid.New()
	_, err := testDB.Pool().Exec(ctx,
		`INSERT INTO organizations (id, name, slug, plan, created_at, updated_at)
		 VALUES ($1, 'backfill-test', 'backfill-test', 'oss', NOW(), NOW())`, orgID)
	require.NoError(t, err)

	suffix := uuid.New().String()[:8]
	agentID := "backfill-scorer-" + suffix
	_, err = testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	// Create two decisions with identical topic but divergent outcomes.
	topicEmb := makeEmbedding(20, 1.0)
	outcomeA := makeEmbedding(21, 1.0)
	outcomeB := makeEmbedding(22, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use PostgreSQL for everything",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use MongoDB for everything",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// BackfillScoring should process both decisions and produce a conflict.
	// Use a large batch to ensure our decisions are included even when other
	// tests have queued unscored decisions ahead of ours (ordered by valid_from).
	processed, err := scorer.BackfillScoring(ctx, 10000)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, processed, 2, "should process at least the 2 decisions we created")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	// There should be at least one conflict between our two decisions.
	var found bool
	for _, c := range conflicts {
		if (c.OutcomeA == "use PostgreSQL for everything" && c.OutcomeB == "use MongoDB for everything") ||
			(c.OutcomeA == "use MongoDB for everything" && c.OutcomeB == "use PostgreSQL for everything") {
			found = true
			break
		}
	}
	assert.True(t, found, "backfill should produce a conflict between PostgreSQL and MongoDB decisions")
}

func TestBackfillScoring_EmptyDB(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	scorer := NewScorer(testDB, logger, 0.5, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// Should handle gracefully when there are decisions but none with
	// significance above the high threshold.
	processed, err := scorer.BackfillScoring(ctx, 100)
	require.NoError(t, err)
	// Will process whatever exists in the test DB; just verify no error.
	_ = processed
}

func TestScoreForDecision_SkipsRevisionChain(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "rev-excl-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)

	// Create decision A with embeddings (stays active — valid_to IS NULL).
	topicEmb := makeEmbedding(30, 1.0)
	outcomeEmbA := makeEmbedding(31, 1.0)
	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review", Outcome: "ReScore is bounded correctly",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	// Create decision B with supersedes_id pointing to A, but via CreateDecision
	// (not ReviseDecision) so A remains active. This simulates a trace API call
	// where an agent declares it supersedes a prior decision without invalidating it.
	outcomeEmbB := makeEmbedding(32, 1.0) // orthogonal to A — would normally trigger conflict
	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review", Outcome: "ReScore can exceed 1.0",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		SupersedesID: &dA.ID,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Verify NO conflict was inserted between A and B despite divergent outcomes.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			t.Fatalf("revision chain pair should NOT produce a conflict, but got: sig=%v method=%s",
				c.Significance, c.ScoringMethod)
		}
	}
}

func TestScoreForDecision_RevisionChainTransitive(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "rev-trans-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)

	// A -> B -> C revision chain via CreateDecision (all remain active).
	topicEmb := makeEmbedding(40, 1.0)
	outcomeA := makeEmbedding(41, 1.0)
	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use REST API",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	outcomeB := makeEmbedding(42, 1.0)
	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use GraphQL API",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
		SupersedesID: &dA.ID,
	})
	require.NoError(t, err)

	outcomeC := makeEmbedding(43, 1.0)
	dC, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use gRPC API",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeC,
		SupersedesID: &dB.ID,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// Score for C — should NOT conflict with A or B (transitive chain).
	scorer.ScoreForDecision(ctx, dC.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		cMatch := c.DecisionAID == dC.ID || c.DecisionBID == dC.ID
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if cMatch && (aMatch || bMatch) {
			t.Fatalf("transitive revision chain members should NOT produce a conflict: A=%s B=%s C=%s conflict=%s<->%s",
				dA.ID, dB.ID, dC.ID, c.DecisionAID, c.DecisionBID)
		}
	}
}

func TestBackfillScoring_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	cancel() // Cancel immediately.

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	processed, err := scorer.BackfillScoring(ctx, 100)

	// Either processes 0 or returns context.Canceled.
	if err != nil {
		assert.ErrorIs(t, err, context.Canceled)
	}
	_ = processed
}

// ---------------------------------------------------------------------------
// Claim-level scoring tests
// ---------------------------------------------------------------------------

// makeClaimVector creates a unit-length vector in a 2D subspace of R^1024.
// posA and posB identify the two dimensions used. cosSim controls the angle
// relative to the "reference" vector at (posA=1, posB=0). Returns a pair:
// the reference vector and a rotated vector with the desired cosine similarity.
func makeClaimVectorPair(posA, posB int, cosSim float64) (pgvector.Vector, pgvector.Vector) {
	ref := make([]float32, 1024)
	ref[posA%1024] = 1.0

	rotated := make([]float32, 1024)
	rotated[posA%1024] = float32(cosSim)
	rotated[posB%1024] = float32(math.Sqrt(1 - cosSim*cosSim))

	return pgvector.NewVector(ref), pgvector.NewVector(rotated)
}

func TestBestClaimConflict_AboveFloors(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-above-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)

	// Create two decisions (only need IDs for claim lookup).
	topicEmb := makeEmbedding(200, 1.0)
	outcomeA := makeEmbedding(201, 1.0)
	outcomeB := makeEmbedding(202, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Redis",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Memcached",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Insert claims with cosine similarity = 0.70 → div = 0.30.
	// Both floors satisfied: sim(0.70) >= 0.60 and div(0.30) >= 0.15.
	claimRefA, claimRotB := makeClaimVectorPair(300, 301, 0.70)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "Redis has pub/sub support.", Embedding: &claimRefA},
	})
	require.NoError(t, err)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "Memcached is simpler and faster.", Embedding: &claimRotB},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, slog.Default(), 0.1, stubConflictValidator{}, 0, 0)
	claims, err := testDB.FindScoringClaims(ctx, orgID, dA.ID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	sig, div, claimA, claimB := scorer.bestClaimConflict(claims[dA.ID], claims[dB.ID], 0.90)

	assert.Greater(t, sig, 0.0, "significance should be positive when both floors are satisfied")
	assert.InDelta(t, 0.30, div, 0.02, "divergence should be ~0.30 for cos sim 0.70")
	assert.Equal(t, "Redis has pub/sub support.", claimA)
	assert.Equal(t, "Memcached is simpler and faster.", claimB)
}

func TestRankClaimBatch(t *testing.T) {
	ctx := t.Context()
	agent := "batch-" + uuid.NewString()
	org := uuid.Nil
	run := createRun(t, agent, org)
	topic := makeEmbedding(201, 1)
	out := makeEmbedding(202, 1)
	one, two := makeClaimVectorPair(301, 302, 0.70)
	newDecision := func(text string) model.Decision {
		t.Helper()
		d, err := testDB.CreateDecision(ctx, model.Decision{RunID: run.ID, AgentID: agent, OrgID: org, DecisionType: "policy", Outcome: text, Confidence: 0.8, Embedding: &topic, OutcomeEmbedding: &out})
		require.NoError(t, err)
		d.Embedding, d.OutcomeEmbedding = &topic, &out
		return d
	}
	source := newDecision("Batches must complete within one hour.")
	first := newDecision("Complete the batch after three hours.")
	second := newDecision("Leave this batch for the next day.")
	missing := newDecision("Track batch duration.")
	require.NoError(t, testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: source.ID, OrgID: org, ClaimIdx: 0, ClaimText: "one hour", Embedding: &one},
		{DecisionID: first.ID, OrgID: org, ClaimIdx: 1, ClaimText: "tie", Embedding: &two},
		{DecisionID: first.ID, OrgID: org, ClaimIdx: 0, ClaimText: "three hours", Embedding: &two},
		{DecisionID: second.ID, OrgID: org, ClaimIdx: 0, ClaimText: "next day", Embedding: &two},
	}))
	s := NewScorer(testDB, slog.Default(), 0.1, nil, 1, 0)
	scores, _, err := s.scoreAndRankCandidates(ctx, source, org, []model.Decision{missing, first, second}, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, scores, 3)
	fragments := map[uuid.UUID]string{first.ID: "three hours", second.ID: "next day"}
	for _, sc := range scores[:2] {
		assert.Equal(t, "claim", sc.bestMethod)
		assert.InDelta(t, 0.24, sc.bestSig, 0.0001)
		require.NotNil(t, sc.claimFragB)
		assert.Equal(t, fragments[sc.cand.ID], *sc.claimFragB)
	}
	assert.Equal(t, missing.ID, scores[2].cand.ID)
	assert.Equal(t, "embedding", scores[2].bestMethod)
	for _, test := range []struct{ org, source uuid.UUID }{{uuid.New(), source.ID}, {org, missing.ID}} {
		got, err := testDB.FindScoringClaims(ctx, test.org, test.source, []uuid.UUID{first.ID})
		require.NoError(t, err)
		assert.Empty(t, got)
	}
	// Even if old claim vectors remain, retired or erased candidates
	// must contribute no text.
	_, err = testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to = now() WHERE org_id=$1 AND id=$2`, org, second.ID)
	require.NoError(t, err)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
		VALUES ($1,$2,'reviewer','previous','erased')`, first.ID, org)
	require.NoError(t, err)
	current, err := testDB.FindScoringClaims(ctx, org, source.ID, []uuid.UUID{first.ID, second.ID})
	require.NoError(t, err)
	require.Len(t, current, 1)
	assert.Contains(t, current, source.ID)

	// A canceled lookup is retryable. Revisions must not issue a read.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = s.scoreAndRankCandidates(canceled, source, org, []model.Decision{first}, nil, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = s.scoreAndRankCandidates(canceled, source, org, []model.Decision{first}, map[uuid.UUID]bool{first.ID: true}, nil, nil)
	require.NoError(t, err)
}

func TestBestClaimConflict_BelowSimFloor(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-lowsim-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)
	topicEmb := makeEmbedding(210, 1.0)
	outcomeA := makeEmbedding(211, 1.0)
	outcomeB := makeEmbedding(212, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "unrelated A",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "unrelated B",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Cosine similarity = 0.50 → below claimTopicSimFloor (0.60).
	// These claims are about different things and should not constitute a conflict.
	claimRefA, claimRotB := makeClaimVectorPair(310, 311, 0.50)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "Claim about database design.", Embedding: &claimRefA},
	})
	require.NoError(t, err)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "Claim about UI framework.", Embedding: &claimRotB},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, slog.Default(), 0.1, stubConflictValidator{}, 0, 0)
	claims, err := testDB.FindScoringClaims(ctx, orgID, dA.ID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	sig, div, claimA, claimB := scorer.bestClaimConflict(claims[dA.ID], claims[dB.ID], 0.90)

	assert.Equal(t, 0.0, sig, "significance should be 0 when claim sim is below floor")
	assert.Equal(t, 0.0, div, "divergence should be 0 when no qualifying pairs exist")
	assert.Empty(t, claimA)
	assert.Empty(t, claimB)
}

func TestBestClaimConflict_BelowDivFloor(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-lowdiv-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)
	topicEmb := makeEmbedding(220, 1.0)
	outcomeA := makeEmbedding(221, 1.0)
	outcomeB := makeEmbedding(222, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "nearly identical A",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "nearly identical B",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Cosine similarity = 0.90 → div = 0.10 → below claimDivFloor (0.15).
	// Claims are about the same thing AND effectively agree — not a conflict.
	claimRefA, claimRotB := makeClaimVectorPair(320, 321, 0.90)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "PostgreSQL handles ACID transactions.", Embedding: &claimRefA},
	})
	require.NoError(t, err)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "PostgreSQL supports ACID compliance.", Embedding: &claimRotB},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, slog.Default(), 0.1, stubConflictValidator{}, 0, 0)
	claims, err := testDB.FindScoringClaims(ctx, orgID, dA.ID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	sig, div, claimA, claimB := scorer.bestClaimConflict(claims[dA.ID], claims[dB.ID], 0.90)

	assert.Equal(t, 0.0, sig, "significance should be 0 when claims effectively agree (div < floor)")
	assert.Equal(t, 0.0, div)
	assert.Empty(t, claimA)
	assert.Empty(t, claimB)
}

func TestBestClaimConflict_NoClaims(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-none-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)
	topicEmb := makeEmbedding(230, 1.0)
	outcomeA := makeEmbedding(231, 1.0)
	outcomeB := makeEmbedding(232, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "no claims A",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "no claims B",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// No claims inserted for either decision.
	scorer := NewScorer(testDB, slog.Default(), 0.1, stubConflictValidator{}, 0, 0)
	claims, err := testDB.FindScoringClaims(ctx, orgID, dA.ID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	sig, div, claimA, claimB := scorer.bestClaimConflict(claims[dA.ID], claims[dB.ID], 0.90)

	assert.Equal(t, 0.0, sig, "no claims means no claim-level conflict")
	assert.Equal(t, 0.0, div)
	assert.Empty(t, claimA)
	assert.Empty(t, claimB)
}

func TestBestClaimConflict_MultiplePairs_ReturnsBest(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-multi-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	run := createRun(t, agentID, orgID)
	topicEmb := makeEmbedding(240, 1.0)
	outcomeA := makeEmbedding(241, 1.0)
	outcomeB := makeEmbedding(242, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review", Outcome: "multi-claim review A",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review", Outcome: "multi-claim review B",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Claim pair 1: cos = 0.65 → div = 0.35 (moderate conflict)
	claimRef1, claimRot1 := makeClaimVectorPair(400, 401, 0.65)
	// Claim pair 2: cos = 0.70 → div = 0.30 (weaker conflict)
	claimRef2, claimRot2 := makeClaimVectorPair(402, 403, 0.70)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "ReScore can exceed 1.0.", Embedding: &claimRef1},
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 1, ClaimText: "Buffer flush is safe.", Embedding: &claimRef2},
	})
	require.NoError(t, err)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "ReScore is bounded within [0,1].", Embedding: &claimRot1},
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 1, ClaimText: "Buffer flush is mostly safe.", Embedding: &claimRot2},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, slog.Default(), 0.1, stubConflictValidator{}, 0, 0)
	claims, err := testDB.FindScoringClaims(ctx, orgID, dA.ID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	sig, div, claimA, claimB := scorer.bestClaimConflict(claims[dA.ID], claims[dB.ID], 0.90)

	assert.Greater(t, sig, 0.0, "should find a claim-level conflict")
	// The pair with higher divergence (0.35) should be selected as best.
	assert.InDelta(t, 0.35, div, 0.02, "best pair should have div ~0.35")
	assert.Equal(t, "ReScore can exceed 1.0.", claimA)
	assert.Equal(t, "ReScore is bounded within [0,1].", claimB)
}

func TestScoreForDecision_ClaimMethodWinsOverEmbedding(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil
	suffix := uuid.New().String()[:8]
	agentID := "claim-wins-" + suffix

	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	// High topic similarity (identical topic embeddings).
	topicEmb := makeEmbedding(250, 1.0)

	// VERY similar full-outcome embeddings (low outcome divergence for pass 1).
	// This makes the embedding-level significance low.
	outcomeA := make([]float32, 1024)
	outcomeA[251] = 1.0
	outcomeA[252] = 0.1
	outcomeB := make([]float32, 1024)
	outcomeB[251] = 1.0
	outcomeB[252] = 0.15
	outcomeEmbA := pgvector.NewVector(outcomeA)
	outcomeEmbB := pgvector.NewVector(outcomeB)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review",
		Outcome:      "Multi-topic review with a specific ReScore finding. Overall looks good.",
		Confidence:   0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review",
		Outcome:      "Multi-topic review with opposite ReScore finding. Overall looks good.",
		Confidence:   0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Insert claims with a strong specific disagreement (cos = 0.65 → div = 0.35).
	claimRef, claimRot := makeClaimVectorPair(500, 501, 0.65)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dA.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "ReScore formula can exceed 1.0 bounds.", Embedding: &claimRef},
	})
	require.NoError(t, err)

	err = testDB.InsertClaims(ctx, []storage.Claim{
		{DecisionID: dB.ID, OrgID: orgID, ClaimIdx: 0, ClaimText: "ReScore is correctly bounded within [0,1].", Embedding: &claimRot},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, nil, 0, 0) // NoopValidator: claim gate allows bestMethod=="claim" through
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Find the conflict between our two decisions.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, "claim", c.ScoringMethod,
				"claim method should win when it produces higher significance than embedding")
			// Full outcomes are always stored in outcome_a/outcome_b.
			assert.Contains(t, c.OutcomeA, "ReScore",
				"full outcomes should still be present")
			assert.Contains(t, c.OutcomeB, "ReScore",
				"full outcomes should still be present")
			// Claim fragments should be persisted in dedicated fields.
			require.NotNil(t, c.ClaimTextA, "claim_text_a should be populated when claim method wins")
			require.NotNil(t, c.ClaimTextB, "claim_text_b should be populated when claim method wins")
			// The canonical pair ordering may swap A/B, so check both claim texts
			// contain the expected fragments regardless of order.
			claims := []string{*c.ClaimTextA, *c.ClaimTextB}
			assert.Contains(t, claims, "ReScore formula can exceed 1.0 bounds.",
				"claim_text should contain the exact claim fragment from decision A")
			assert.Contains(t, claims, "ReScore is correctly bounded within [0,1].",
				"claim_text should contain the exact claim fragment from decision B")
			break
		}
	}
	assert.True(t, found, "expected a claim-level conflict between dA and dB")
}

// ---------------------------------------------------------------------------
// Pair cache tests
// ---------------------------------------------------------------------------

func TestNormalizePair_Canonical(t *testing.T) {
	a := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	b := uuid.MustParse("22222222-2222-2222-2222-222222222222")

	pair1 := normalizePair(a, b)
	pair2 := normalizePair(b, a)
	assert.Equal(t, pair1, pair2, "normalizePair should return the same order regardless of input order")
	assert.Equal(t, a, pair1[0], "smaller UUID should be first")
	assert.Equal(t, b, pair1[1], "larger UUID should be second")
}

func TestNormalizePair_Equal(t *testing.T) {
	a := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	pair := normalizePair(a, a)
	assert.Equal(t, a, pair[0])
	assert.Equal(t, a, pair[1])
}

func TestPairCache_CheckAndMark(t *testing.T) {
	cache := &pairCache{seen: make(map[[2]uuid.UUID]bool)}
	a := uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	b := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")

	// First check: not seen.
	assert.False(t, cache.checkAndMark(a, b), "first check should return false (not seen)")
	// Second check: already seen.
	assert.True(t, cache.checkAndMark(a, b), "second check should return true (already seen)")
	// Reversed order: still seen (canonical ordering).
	assert.True(t, cache.checkAndMark(b, a), "reversed order should still be seen")
}

func TestPairCache_DifferentPairs(t *testing.T) {
	cache := &pairCache{seen: make(map[[2]uuid.UUID]bool)}
	a := uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	b := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	c := uuid.MustParse("cccccccc-cccc-cccc-cccc-cccccccccccc")

	cache.checkAndMark(a, b)
	// (a, c) is a different pair — should not be seen.
	assert.False(t, cache.checkAndMark(a, c))
	// (b, c) is also different.
	assert.False(t, cache.checkAndMark(b, c))
}

func TestNewScorer_DefaultWorkers(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, 4, scorer.backfillWorkers, "0 should default to 4")

	scorer = NewScorer(nil, slog.Default(), 0.3, nil, -1, 0)
	assert.Equal(t, 4, scorer.backfillWorkers, "-1 should default to 4")

	scorer = NewScorer(nil, slog.Default(), 0.3, nil, 8, 0)
	assert.Equal(t, 8, scorer.backfillWorkers, "explicit value should be respected")
}

func TestNewScorer_DefaultCandidateLimit(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, 20, scorer.candidateLimit, "default should be 20")
}

func TestNewScorer_DefaultEarlyExitFloor(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, 0.25, scorer.earlyExitFloor, "default should be 0.25")
}

func TestWithEarlyExitFloor(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)

	scorer = scorer.WithEarlyExitFloor(0.15)
	assert.Equal(t, 0.15, scorer.earlyExitFloor, "should accept 0.15")

	scorer = scorer.WithEarlyExitFloor(0.5)
	assert.Equal(t, 0.5, scorer.earlyExitFloor, "should accept 0.5")

	scorer = scorer.WithEarlyExitFloor(0)
	assert.Equal(t, 0.0, scorer.earlyExitFloor, "0 should disable early exit")

	scorer = scorer.WithEarlyExitFloor(-0.1)
	assert.Equal(t, 0.0, scorer.earlyExitFloor, "negative should be ignored")
}

func TestWithCandidateLimit(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)

	scorer = scorer.WithCandidateLimit(20)
	assert.Equal(t, 20, scorer.candidateLimit, "should accept 20")

	scorer = scorer.WithCandidateLimit(200)
	assert.Equal(t, 200, scorer.candidateLimit, "should accept 200")

	scorer = scorer.WithCandidateLimit(0)
	assert.Equal(t, 200, scorer.candidateLimit, "0 should be ignored")

	scorer = scorer.WithCandidateLimit(-5)
	assert.Equal(t, 200, scorer.candidateLimit, "negative should be ignored")
}

func TestBackfillScoring_MarksDecisionsScored(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "backfill-mark-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(700, 1.0)
	outcomeA := makeEmbedding(701, 1.0)
	outcomeB := makeEmbedding(702, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use event sourcing",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use CRUD",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 2, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// First backfill should process decisions.
	n1, err := scorer.BackfillScoring(ctx, 500)
	require.NoError(t, err)
	assert.Greater(t, n1, 0, "first backfill should process decisions")

	// Second backfill should find no unscored decisions (all marked).
	n2, err := scorer.BackfillScoring(ctx, 500)
	require.NoError(t, err)
	assert.Equal(t, 0, n2, "second backfill should find no unscored decisions")
}

// ---------------------------------------------------------------------------
// Helper function tests
// ---------------------------------------------------------------------------

func TestAgentContextString(t *testing.T) {
	// nil map.
	assert.Equal(t, "", agentContextString(nil, "repo"))

	// Missing key.
	m := map[string]any{"tool": "claude-code"}
	assert.Equal(t, "", agentContextString(m, "repo"))

	// Wrong type (not a string).
	m2 := map[string]any{"repo": 42}
	assert.Equal(t, "", agentContextString(m2, "repo"))

	// Valid string value.
	m3 := map[string]any{"repo": "ashita-ai/akashi", "tool": "claude-code"}
	assert.Equal(t, "ashita-ai/akashi", agentContextString(m3, "repo"))
	assert.Equal(t, "claude-code", agentContextString(m3, "tool"))
}

func TestUuidString(t *testing.T) {
	// nil pointer.
	assert.Equal(t, "", uuidString(nil))

	// Valid UUID.
	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", uuidString(&id))
}

func TestDerefString(t *testing.T) {
	// nil pointer.
	assert.Equal(t, "", derefString(nil))

	// Valid pointer.
	s := "hello"
	assert.Equal(t, "hello", derefString(&s))

	// Empty string pointer.
	empty := ""
	assert.Equal(t, "", derefString(&empty))
}

func TestBackfillScoring_Parallel(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "backfill-parallel-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	// Create several decisions so parallelism actually exercises multiple goroutines.
	for i := 0; i < 6; i++ {
		run := createRun(t, agentID, orgID)
		topicEmb := makeEmbedding(800+i*3, 1.0)
		outcomeEmb := makeEmbedding(801+i*3, 1.0)
		_, err := testDB.CreateDecision(ctx, model.Decision{
			RunID: run.ID, AgentID: agentID, OrgID: orgID,
			DecisionType: "architecture",
			Outcome:      fmt.Sprintf("parallel decision %d", i),
			Confidence:   0.8,
			Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmb,
		})
		require.NoError(t, err)
	}

	// Use 3 workers to exercise parallel paths.
	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 3, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	processed, err := scorer.BackfillScoring(ctx, 500)
	require.NoError(t, err)
	assert.Greater(t, processed, 0, "parallel backfill should process decisions")

	// Verify all were marked scored (second run returns 0).
	n2, err := scorer.BackfillScoring(ctx, 500)
	require.NoError(t, err)
	assert.Equal(t, 0, n2, "all decisions should be marked scored after parallel backfill")
}

// TestScoreForDecision_DifferentReposSuppressConflict verifies that two decisions
// with identical topic embeddings and orthogonal outcome embeddings do NOT produce
// a conflict when they belong to different repos. This prevents cross-project false
// positives when multiple codebases share an org (e.g. reviewers working on
// "project-alpha" and "project-beta" in the same Akashi org).
func TestScoreForDecision_DifferentReposSuppressConflict(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentA := "repo-filter-a-" + suffix
	agentB := "repo-filter-b-" + suffix
	for _, ag := range []string{agentA, agentB} {
		_, err := testDB.CreateAgent(ctx, model.Agent{
			AgentID: ag, OrgID: orgID, Name: ag, Role: model.RoleAgent,
		})
		require.NoError(t, err)
	}

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)

	// Identical topic embeddings and orthogonal outcome embeddings: without the repo
	// filter these would produce a high-significance conflict.
	topicEmb := makeEmbedding(500, 1.0)
	outcomeEmbA := makeEmbedding(501, 1.0)
	outcomeEmbB := makeEmbedding(502, 1.0) // orthogonal to A

	// agent_context->>'repo' drives the generated `repo` column (migration 048).
	decisionA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "chose Redis for caching — project alpha",
		Confidence:   0.8,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		AgentContext: map[string]any{"repo": "project-alpha"},
	})
	require.NoError(t, err)

	decisionB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "chose Memcached for caching — project beta",
		Confidence:   0.7,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		AgentContext: map[string]any{"repo": "project-beta"},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, decisionA.ID, orgID)

	// Verify that NO conflict was created between the two decisions. The repo filter
	// should have excluded decisionB from the candidate set entirely.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 500, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		aInvolved := c.DecisionAID == decisionA.ID || c.DecisionBID == decisionA.ID
		bInvolved := c.DecisionAID == decisionB.ID || c.DecisionBID == decisionB.ID
		assert.False(t, aInvolved && bInvolved,
			"cross-repo decisions should not produce a conflict (got one between %s and %s)",
			decisionA.ID, decisionB.ID)
	}
}

// TestScoreForDecision_SameRepoAllowsConflict confirms the positive case: decisions
// from the same repo with conflicting embeddings DO produce a conflict. This guards
// against accidentally over-filtering when the repo filter is active.
func TestScoreForDecision_SameRepoAllowsConflict(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentA := "same-repo-a-" + suffix
	agentB := "same-repo-b-" + suffix
	for _, ag := range []string{agentA, agentB} {
		_, err := testDB.CreateAgent(ctx, model.Agent{
			AgentID: ag, OrgID: orgID, Name: ag, Role: model.RoleAgent,
		})
		require.NoError(t, err)
	}

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)

	topicEmb := makeEmbedding(510, 1.0)
	outcomeEmbA := makeEmbedding(511, 1.0)
	outcomeEmbB := makeEmbedding(512, 1.0) // orthogonal to A

	decisionA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "chose Redis — shared repo",
		Confidence:   0.8,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		AgentContext: map[string]any{"repo": "shared-project"},
	})
	require.NoError(t, err)

	decisionB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "chose Memcached — shared repo",
		Confidence:   0.7,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		AgentContext: map[string]any{"repo": "shared-project"},
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, decisionA.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 500, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aInvolved := c.DecisionAID == decisionA.ID || c.DecisionBID == decisionA.ID
		bInvolved := c.DecisionAID == decisionB.ID || c.DecisionBID == decisionB.ID
		if aInvolved && bInvolved {
			found = true
			break
		}
	}
	assert.True(t, found, "same-repo decisions with conflicting embeddings should produce a conflict")
}

// ---------------------------------------------------------------------------
// Cross-encoder reranking tests
// ---------------------------------------------------------------------------

// mockCrossEncoder records calls and returns a fixed score or error.
type mockCrossEncoder struct {
	score float64
	err   error
	calls int
}

func (m *mockCrossEncoder) ScoreContradiction(_ context.Context, _, _ string) (float64, error) {
	m.calls++
	return m.score, m.err
}

// scorerMockValidator records calls and returns a fixed result or error.
// Named differently from mockValidator in validator_test.go to avoid redeclaration.
type scorerMockValidator struct {
	mu     sync.Mutex
	result ValidationResult
	err    error
	calls  int
}

func (m *scorerMockValidator) Validate(_ context.Context, _ ValidateInput) (ValidationResult, error) {
	m.mu.Lock()
	m.calls++
	res, err := m.result, m.err
	m.mu.Unlock()
	return res, err
}

func TestScoreForDecision_CrossEncoderFilters(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ce-filter-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(600, 1.0)
	outcomeEmbA := makeEmbedding(601, 1.0)
	outcomeEmbB := makeEmbedding(602, 1.0) // orthogonal to A

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis CE filter test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached CE filter test",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Cross-encoder returns LOW score (below threshold) — pair should be filtered.
	ce := &mockCrossEncoder{score: 0.20}
	// LLM validator that should NOT be called.
	validator := &scorerMockValidator{
		result: ValidationResult{Relationship: "contradiction", Severity: "high"},
	}

	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer = scorer.WithCrossEncoder(ce, 0.50)
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Cross-encoder should have been called.
	assert.Greater(t, ce.calls, 0, "cross-encoder should be called for candidate pairs")
	// LLM validator should NOT have been called (cross-encoder filtered the pair).
	assert.Equal(t, 0, validator.calls, "LLM validator should not be called when cross-encoder filters the pair")

	// No conflict should be inserted.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		assert.False(t, aMatch && bMatch,
			"cross-encoder filtered pair should NOT produce a conflict")
	}
}

func TestScoreForDecision_CrossEncoderPasses(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ce-pass-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(610, 1.0)
	outcomeEmbA := makeEmbedding(611, 1.0)
	outcomeEmbB := makeEmbedding(612, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis CE pass test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached CE pass test",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Cross-encoder returns HIGH score (above threshold) — pair passes to LLM.
	ce := &mockCrossEncoder{score: 0.85}
	validator := &scorerMockValidator{
		result: ValidationResult{Relationship: "contradiction", Severity: "high", Category: "strategic"},
	}

	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer = scorer.WithCrossEncoder(ce, 0.50)
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Both cross-encoder and LLM should have been called.
	assert.Greater(t, ce.calls, 0, "cross-encoder should be called")
	assert.Greater(t, validator.calls, 0, "LLM validator should be called when cross-encoder passes the pair")

	// A conflict should be inserted with scoring_method "llm_v2".
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, "llm_v2", c.ScoringMethod,
				"scoring method should be llm_v2 when cross-encoder passes to LLM")
			break
		}
	}
	assert.True(t, found, "cross-encoder-passed pair should produce a conflict")
}

func TestScoreForDecision_CrossEncoderFailOpen(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ce-failopen-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(620, 1.0)
	outcomeEmbA := makeEmbedding(621, 1.0)
	outcomeEmbB := makeEmbedding(622, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis CE failopen test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached CE failopen test",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Cross-encoder returns an error — should fail open and proceed to LLM.
	ce := &mockCrossEncoder{err: fmt.Errorf("connection refused")}
	validator := &scorerMockValidator{
		result: ValidationResult{Relationship: "contradiction", Severity: "medium"},
	}

	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer = scorer.WithCrossEncoder(ce, 0.50)
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Cross-encoder was attempted.
	assert.Greater(t, ce.calls, 0, "cross-encoder should be attempted even when it errors")
	// LLM should be called as fallback (fail-open).
	assert.Greater(t, validator.calls, 0,
		"LLM validator should be called when cross-encoder fails (fail-open)")
}

func TestScoreForDecision_CrossEncoderSkippedWithPairwiseScorer(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ce-skip-ps-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(630, 1.0)
	outcomeEmbA := makeEmbedding(631, 1.0)
	outcomeEmbB := makeEmbedding(632, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis CE skip ps test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached CE skip ps test",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Cross-encoder should NOT be called when pairwise scorer is active.
	ce := &mockCrossEncoder{score: 0.20}

	// Enterprise pairwise scorer that overrides the confirmation step.
	ps := &mockPairwiseScorer{score: 1.0, explanation: "enterprise says conflict"}

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer = scorer.WithCrossEncoder(ce, 0.50)
	scorer = scorer.WithPairwiseScorer(ps)
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Cross-encoder should NOT have been called.
	assert.Equal(t, 0, ce.calls,
		"cross-encoder should not be called when enterprise pairwise scorer is active")
}

// mockPairwiseScorer for testing cross-encoder + pairwise scorer interaction.
type mockPairwiseScorer struct {
	score       float32
	explanation string
	err         error
	calls       int
}

func (m *mockPairwiseScorer) ScorePair(_ context.Context, _, _ model.Decision) (float32, string, error) {
	m.calls++
	return m.score, m.explanation, m.err
}

func TestScoreForDecision_CrossEncoderSkippedWithNoopValidator(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ce-skip-noop-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(640, 1.0)
	outcomeEmbA := makeEmbedding(641, 1.0)
	outcomeEmbB := makeEmbedding(642, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis CE skip noop test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached CE skip noop test",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// Cross-encoder should NOT be called when using NoopValidator.
	ce := &mockCrossEncoder{score: 0.20}

	// NoopValidator (nil validator defaults to NoopValidator).
	// The noop claim gate filters pairs without claim-level confirmation,
	// and cross-encoder should also NOT be called (nothing to save).
	scorer := NewScorer(testDB, logger, 0.1, nil, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer = scorer.WithCrossEncoder(ce, 0.50)
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Cross-encoder should NOT have been called (NoopValidator = no LLM to save).
	assert.Equal(t, 0, ce.calls,
		"cross-encoder should not be called when using NoopValidator (nothing to save)")
}

func TestWithCrossEncoder(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, stubConflictValidator{}, 0, 0)
	assert.Nil(t, scorer.crossEncoder, "cross-encoder should be nil by default")

	ce := &mockCrossEncoder{score: 0.5}
	scorer = scorer.WithCrossEncoder(ce, 0.60)
	assert.Equal(t, ce, scorer.crossEncoder)
	assert.InDelta(t, 0.60, scorer.crossEncoderThreshold, 1e-9)
}

func TestScoreForDecision_EarlyExitSkipsLowSignificance(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "earlyexit-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)
	runC := createRun(t, agentID, orgID)

	// Use unique embedding indices to avoid cross-test contamination via PgCandidateFinder.
	topicEmb := makeEmbedding(800, 1.0)
	outcomeTarget := makeEmbedding(801, 1.0)

	target, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Redis",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeTarget,
	})
	require.NoError(t, err)

	// Candidate 1: high significance (orthogonal outcome, same topic).
	outcomeHigh := makeEmbedding(802, 1.0)
	highCand, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Memcached",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeHigh,
	})
	require.NoError(t, err)

	// Candidate 2: low significance (nearly identical outcome → low divergence).
	// outcome is same as target → outcomeSim ≈ 1.0, outcomeDiv ≈ 0.
	outcomeLow := makeEmbedding(801, 1.0)
	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runC.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "also chose Redis",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeLow,
	})
	require.NoError(t, err)

	// Set a high early exit floor. With NoopValidator, hasScorer is false,
	// so early exit will break (not continue). The high-significance candidate
	// should still produce a conflict, but the low-significance one should not
	// (it has significance ≈ 0 which is below the floor AND below the threshold).
	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0).
		WithCandidateFinder(storage.NewPgCandidateFinder(testDB)).
		WithEarlyExitFloor(0.3)

	scorer.ScoreForDecision(ctx, target.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)

	// Only the high-significance candidate should be detected.
	var foundHigh bool
	for _, c := range conflicts {
		aMatches := (c.DecisionAID == target.ID && c.DecisionBID == highCand.ID)
		bMatches := (c.DecisionAID == highCand.ID && c.DecisionBID == target.ID)
		if aMatches || bMatches {
			foundHigh = true
			break
		}
	}
	assert.True(t, foundHigh,
		"high-significance candidate should produce a conflict")
}

func TestScoreForDecision_PreSortProcessesMostSignificantFirst(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "presort-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)
	runC := createRun(t, agentID, orgID)

	// Use unique embedding indices to avoid cross-test contamination.
	topicEmb := makeEmbedding(810, 1.0)
	outcomeTarget := makeEmbedding(811, 1.0)

	target, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Redis",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeTarget,
	})
	require.NoError(t, err)

	// Candidate with moderate divergence (partial overlap with target outcome).
	outcomeMod := pgvector.NewVector(func() []float32 {
		v := make([]float32, 1024)
		v[811] = 0.5 // partial similarity to target outcome
		v[813] = 0.5 // partial divergence
		return v
	}())
	modCand, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "considered Redis but chose hybrid",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeMod,
	})
	require.NoError(t, err)

	// Candidate with high divergence (orthogonal).
	outcomeHigh := makeEmbedding(812, 1.0)
	highCand, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runC.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Memcached",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeHigh,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0).
		WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	scorer.ScoreForDecision(ctx, target.ID, orgID)

	// Both candidates should produce conflicts since they're above threshold.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)

	pairMatch := func(c model.DecisionConflict, a, b uuid.UUID) bool {
		return (c.DecisionAID == a && c.DecisionBID == b) || (c.DecisionAID == b && c.DecisionBID == a)
	}
	var highSig, modSig float64
	var foundHigh, foundMod bool
	for _, c := range conflicts {
		if pairMatch(c, target.ID, highCand.ID) && c.Significance != nil {
			foundHigh = true
			highSig = *c.Significance
		}
		if pairMatch(c, target.ID, modCand.ID) && c.Significance != nil {
			foundMod = true
			modSig = *c.Significance
		}
	}
	assert.True(t, foundHigh, "orthogonal candidate should produce a conflict")
	assert.True(t, foundMod, "moderate-divergence candidate should produce a conflict")

	// The orthogonal outcome should have higher significance than the partial one.
	if foundHigh && foundMod {
		assert.Greater(t, highSig, modSig,
			"orthogonal outcome (sig=%.3f) should have higher significance than partial (sig=%.3f)", highSig, modSig)
	}
}

func TestDerefOrUnknown(t *testing.T) {
	t.Run("nil returns unknown", func(t *testing.T) {
		assert.Equal(t, "unknown", derefOrUnknown(nil))
	})

	t.Run("non-nil returns value", func(t *testing.T) {
		s := "critical"
		assert.Equal(t, "critical", derefOrUnknown(&s))
	})

	t.Run("empty string returns empty", func(t *testing.T) {
		s := ""
		assert.Equal(t, "", derefOrUnknown(&s))
	})
}

func TestNormalizePair_Deterministic(t *testing.T) {
	for i := 0; i < 20; i++ {
		a := uuid.New()
		b := uuid.New()
		p1 := normalizePair(a, b)
		p2 := normalizePair(b, a)
		assert.Equal(t, p1, p2, "normalizePair should be deterministic regardless of input order")
	}
}

func TestNewScorer_ValidatorDefaults(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	_, isNoop := scorer.validator.(NoopValidator)
	assert.True(t, isNoop, "nil validator should default to NoopValidator")
	assert.Equal(t, "noop", scorer.validatorLabel)
}

func TestRecordResolution(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)

	// RecordResolution should not panic even without a real OTel provider.
	// The noop meter instruments accept writes silently.
	ctx := context.Background()
	scorer.RecordResolution(ctx, "resolved", "cross_agent", 1)
	scorer.RecordResolution(ctx, "false_positive", "self_contradiction", 3)
	scorer.RecordResolution(ctx, "resolved", "cross_agent", 0)
	// If we reach here without panic, the metrics instruments are properly initialized.
}

func TestRegisterMetrics_NoNilInstruments(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)

	// Verify none of the metric instruments are nil after initialization.
	assert.NotNil(t, scorer.metrics.detected)
	assert.NotNil(t, scorer.metrics.resolved)
	assert.NotNil(t, scorer.metrics.llmCalls)
	assert.NotNil(t, scorer.metrics.candidatesEvaluated)
	assert.NotNil(t, scorer.metrics.claimLevelWins)
	assert.NotNil(t, scorer.metrics.scoringDuration)
	assert.NotNil(t, scorer.metrics.llmCallDuration)
	assert.NotNil(t, scorer.metrics.significanceDist)
	assert.NotNil(t, scorer.metrics.candidatesExamined)
}

// ---------------------------------------------------------------------------
// ClearUnvalidatedConflicts tests
// ---------------------------------------------------------------------------

func TestClearUnvalidatedConflicts_NoConflicts(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)
	n, err := scorer.ClearUnvalidatedConflicts(ctx)
	require.NoError(t, err)
	// In a clean database (or after prior test runs that resolved everything),
	// we may get 0 or more. The key assertion is no error.
	assert.GreaterOrEqual(t, n, 0)
}

func TestClearUnvalidatedConflicts_DeletesNonLLMv2(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "clear-unval-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(900, 1.0)
	outcomeA := makeEmbedding(901, 1.0)
	outcomeB := makeEmbedding(902, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "clear unval test A " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "clear unval test B " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Insert a conflict with scoring_method = "embedding" (not llm_v2).
	_, err = testDB.Pool().Exec(ctx,
		`INSERT INTO scored_conflicts (decision_a_id, decision_b_id, org_id, agent_a, agent_b,
			conflict_kind, scoring_method, status, decision_type_a, decision_type_b,
			outcome_a, outcome_b, topic_similarity, outcome_divergence, significance)
		 VALUES ($1, $2, $3, $4, $4, 'self_contradiction', 'embedding', 'open',
			'architecture', 'architecture', 'test A', 'test B', 0.9, 0.8, 0.7)`,
		dA.ID, dB.ID, orgID, agentID)
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)
	n, err := scorer.ClearUnvalidatedConflicts(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1, "should delete at least the embedding-method conflict we just inserted")
}

// ---------------------------------------------------------------------------
// ClearAllConflicts tests
// ---------------------------------------------------------------------------

func TestClearAllConflicts_NoConflicts(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)
	n, err := scorer.ClearAllConflicts(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 0)
}

func TestClearAllConflicts_DeletesOpenConflicts(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "clear-all-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(910, 1.0)
	outcomeA := makeEmbedding(911, 1.0)
	outcomeB := makeEmbedding(912, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "clear all test A " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "clear all test B " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Insert an open conflict with llm_v2 method (ClearAll deletes regardless of method).
	_, err = testDB.Pool().Exec(ctx,
		`INSERT INTO scored_conflicts (decision_a_id, decision_b_id, org_id, agent_a, agent_b,
			conflict_kind, scoring_method, status, decision_type_a, decision_type_b,
			outcome_a, outcome_b, topic_similarity, outcome_divergence, significance)
		 VALUES ($1, $2, $3, $4, $4, 'self_contradiction', 'llm_v2', 'open',
			'architecture', 'architecture', 'test A', 'test B', 0.9, 0.8, 0.7)`,
		dA.ID, dB.ID, orgID, agentID)
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)
	n, err := scorer.ClearAllConflicts(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1, "should delete at least the open conflict we just inserted")
}

func TestClearAllConflicts_PreservesResolvedConflicts(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "clear-preserve-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(920, 1.0)
	outcomeA := makeEmbedding(921, 1.0)
	outcomeB := makeEmbedding(922, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "preserve test A " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "preserve test B " + suffix,
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeB,
	})
	require.NoError(t, err)

	// Insert a resolved conflict — should NOT be deleted.
	_, err = testDB.Pool().Exec(ctx,
		`INSERT INTO scored_conflicts (decision_a_id, decision_b_id, org_id, agent_a, agent_b,
			conflict_kind, scoring_method, status, decision_type_a, decision_type_b,
			outcome_a, outcome_b, topic_similarity, outcome_divergence, significance)
		 VALUES ($1, $2, $3, $4, $4, 'self_contradiction', 'llm_v2', 'resolved',
			'architecture', 'architecture', 'test A', 'test B', 0.9, 0.8, 0.7)`,
		dA.ID, dB.ID, orgID, agentID)
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.3, stubConflictValidator{}, 0, 0)
	_, err = scorer.ClearAllConflicts(ctx)
	require.NoError(t, err)

	// Verify the resolved conflict still exists.
	var count int
	err = testDB.Pool().QueryRow(ctx,
		`SELECT count(*) FROM scored_conflicts
		 WHERE decision_a_id = $1 AND decision_b_id = $2 AND status = 'resolved'`,
		dA.ID, dB.ID).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "resolved conflicts should be preserved by ClearAllConflicts")
}

// ---------------------------------------------------------------------------
// registerObservableGauges tests
// ---------------------------------------------------------------------------

// mockGaugeQuerier implements gaugeQuerier for testing observable gauge registration.
type mockGaugeQuerier struct {
	openCount            int64
	openErr              error
	unscoredCount        int64
	unscoredErr          error
	falsePositiveRate    float64
	falsePositiveRateErr error
}

func (m *mockGaugeQuerier) GetGlobalOpenConflictCount(_ context.Context) (int64, error) {
	return m.openCount, m.openErr
}

func (m *mockGaugeQuerier) CountUnscoredDecisions(_ context.Context) (int64, error) {
	return m.unscoredCount, m.unscoredErr
}

func (m *mockGaugeQuerier) GetGlobalFalsePositiveRate(_ context.Context) (float64, error) {
	return m.falsePositiveRate, m.falsePositiveRateErr
}

func TestRegisterObservableGauges_Success(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mock := &mockGaugeQuerier{openCount: 42, unscoredCount: 7}

	// registerObservableGauges should not panic with a valid meter and mock DB.
	// The noop OTel meter accepts all registrations silently.
	require.NotPanics(t, func() {
		registerObservableGauges(telemetry.Meter("test"), mock, logger)
	})
}

func TestRegisterObservableGauges_QueryErrors(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mock := &mockGaugeQuerier{
		openErr:     fmt.Errorf("connection refused"),
		unscoredErr: fmt.Errorf("timeout"),
	}

	// Even when queries fail, registration should not panic — errors are non-fatal.
	require.NotPanics(t, func() {
		registerObservableGauges(telemetry.Meter("test"), mock, logger)
	})
}

func TestRegisterObservableGauges_CallbacksInvoked(t *testing.T) {
	// Use a real SDK meter provider so callbacks are actually invoked during Collect().
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(context.Background()) }()

	meter := provider.Meter("test")
	mock := &mockGaugeQuerier{openCount: 42, unscoredCount: 7}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	registerObservableGauges(meter, mock, logger)

	// Trigger a collection to invoke the callbacks.
	var rm metricdata.ResourceMetrics
	err := reader.Collect(context.Background(), &rm)
	require.NoError(t, err)

	// Verify that we got metrics from the callbacks.
	require.NotEmpty(t, rm.ScopeMetrics, "should have at least one scope of metrics")

	// Find our gauges in the collected metrics.
	var foundOpen, foundBackfill bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "akashi.conflicts.open_total":
				foundOpen = true
				gauge, ok := m.Data.(metricdata.Gauge[int64])
				require.True(t, ok)
				require.NotEmpty(t, gauge.DataPoints)
				assert.Equal(t, int64(42), gauge.DataPoints[0].Value)
			case "akashi.conflicts.backfill_remaining":
				foundBackfill = true
				gauge, ok := m.Data.(metricdata.Gauge[int64])
				require.True(t, ok)
				require.NotEmpty(t, gauge.DataPoints)
				assert.Equal(t, int64(7), gauge.DataPoints[0].Value)
			}
		}
	}
	assert.True(t, foundOpen, "open_total gauge should be collected")
	assert.True(t, foundBackfill, "backfill_remaining gauge should be collected")
}

func TestRegisterObservableGauges_CallbackErrorsNonFatal(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(context.Background()) }()

	meter := provider.Meter("test")
	mock := &mockGaugeQuerier{
		openErr:     fmt.Errorf("connection refused"),
		unscoredErr: fmt.Errorf("timeout"),
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	registerObservableGauges(meter, mock, logger)

	// Collection should succeed even when the DB queries fail (errors are non-fatal).
	var rm metricdata.ResourceMetrics
	err := reader.Collect(context.Background(), &rm)
	require.NoError(t, err)
}

func TestIsComplementaryWorkflowPair_TemporalWorkflow(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		d        model.Decision
		cand     model.Decision
		expected bool
	}{
		{
			name: "code_review then bug_fix → filtered",
			d: model.Decision{
				DecisionType: "code_review", AgentID: "reviewer",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "bug_fix", AgentID: "coder",
				ValidFrom: now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "assessment then implementation → filtered",
			d: model.Decision{
				DecisionType: "assessment", AgentID: "analyst",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "implementation", AgentID: "coder",
				ValidFrom: now.Add(2 * time.Hour),
			},
			expected: true,
		},
		{
			name: "audit then refactor → filtered",
			d: model.Decision{
				DecisionType: "audit", AgentID: "auditor",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "refactor", AgentID: "coder",
				ValidFrom: now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "bug_fix then code_review → NOT filtered (wrong temporal order)",
			d: model.Decision{
				DecisionType: "bug_fix", AgentID: "coder",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "code_review", AgentID: "reviewer",
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "architecture vs architecture → NOT filtered (both same type)",
			d: model.Decision{
				DecisionType: "architecture", AgentID: "planner",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "code_review vs code_review → NOT filtered (both review types)",
			d: model.Decision{
				DecisionType: "code_review", AgentID: "reviewer-a",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "code_review", AgentID: "reviewer-b",
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "reversed order: cand is earlier review → filtered",
			d: model.Decision{
				DecisionType: "fix", AgentID: "coder",
				ValidFrom: now.Add(time.Hour),
			},
			cand: model.Decision{
				DecisionType: "review", AgentID: "reviewer",
				ValidFrom: now,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isComplementaryWorkflowPair(tt.d, tt.cand))
		})
	}
}

func TestIsComplementaryWorkflowPair_SameAgentRefinement(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		d        model.Decision
		cand     model.Decision
		expected bool
	}{
		{
			name: "same agent, later says 'implemented' → filtered",
			d: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "identified performance issue in query layer",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "implemented query optimization with batch processing",
				ValidFrom: now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same agent, later says 'fixed' → filtered",
			d: model.Decision{
				DecisionType: "assessment", AgentID: "coder",
				Outcome:   "found bug in auth middleware",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "assessment", AgentID: "coder",
				Outcome:   "Fixed the auth middleware bug by adding token validation",
				ValidFrom: now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same agent, later says 'resolved' → filtered",
			d: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "race condition in event buffer",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "resolved race condition with mutex guard",
				ValidFrom: now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "different agents, later says 'implemented' → NOT filtered",
			d: model.Decision{
				DecisionType: "architecture", AgentID: "planner",
				Outcome:   "design the caching layer",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "implemented the caching layer with Redis",
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "same agent, no refinement keywords → NOT filtered",
			d: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "use Redis for caching",
				ValidFrom: now,
			},
			cand: model.Decision{
				DecisionType: "architecture", AgentID: "coder",
				Outcome:   "use Memcached for caching instead",
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isComplementaryWorkflowPair(tt.d, tt.cand))
		})
	}
}

func TestIsComplementaryWorkflowPair_PrecedentChain(t *testing.T) {
	now := time.Now()
	idA := uuid.New()
	idB := uuid.New()

	tests := []struct {
		name     string
		d        model.Decision
		cand     model.Decision
		expected bool
	}{
		{
			name: "same agent: cand cites d via precedent_ref → filtered",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use REST", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use gRPC", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: true,
		},
		{
			name: "same agent: d cites cand via precedent_ref → filtered",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use gRPC", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idB,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use REST", ValidFrom: now,
			},
			expected: true,
		},
		{
			name: "cross agent: cand cites d via precedent_ref → NOT filtered here (left to isCrossAgentPrecedentRefinement)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "planner",
				Outcome: "use REST", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use gRPC", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: false,
		},
		{
			name: "no precedent_ref link → NOT filtered",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "planner",
				Outcome: "use REST", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use gRPC", ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "precedent_ref to unrelated decision → NOT filtered",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "planner",
				Outcome: "use REST", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "use gRPC", ValidFrom: now.Add(time.Hour),
				PrecedentRef: ptr(uuid.New()),
			},
			expected: false,
		},
		{
			name: "precedent-linked with supersession keyword 'switched' → NOT filtered (#452)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Chose Python for Mimir", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Switched to Go, superseding Python", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: false,
		},
		{
			name: "precedent-linked with supersession keyword 'replaced' → NOT filtered (#452)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Use dual database approach", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Replaced dual DB with PostgreSQL only", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: false,
		},
		{
			name: "precedent-linked with 'instead of' → NOT filtered (#452)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "agent-a",
				Outcome: "Use Redis for caching", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "agent-a",
				Outcome: "Use Memcached instead of Redis", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: false,
		},
		{
			name: "precedent-linked with 'no longer' → NOT filtered (#452)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "agent-a",
				Outcome: "Use microservices architecture", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "agent-a",
				Outcome: "No longer using microservices, consolidating to monolith", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: false,
		},
		{
			name: "precedent-linked d cites cand with supersession keyword → NOT filtered (#452)",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Reverted to REST after gRPC proved problematic", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idB,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Use gRPC for all services", ValidFrom: now,
			},
			expected: false,
		},
		{
			name: "same-agent precedent-linked refinement without supersession keywords → filtered",
			d: model.Decision{
				ID: idA, DecisionType: "architecture", AgentID: "coder",
				Outcome: "Use PostgreSQL with connection pooling", ValidFrom: now,
			},
			cand: model.Decision{
				ID: idB, DecisionType: "implementation", AgentID: "coder",
				Outcome: "Implemented PostgreSQL connection pooling with pgbouncer", ValidFrom: now.Add(time.Hour),
				PrecedentRef: &idA,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isComplementaryWorkflowPair(tt.d, tt.cand))
		})
	}
}

func TestContainsSupersessionKeyword(t *testing.T) {
	tests := []struct {
		outcome  string
		expected bool
	}{
		{"Switched to Go, superseding Python", true},
		{"Replaced dual DB with PostgreSQL only", true},
		{"Reversed the earlier caching decision", true},
		{"Reverted to the original approach", true},
		{"Migrated from MySQL to PostgreSQL", true},
		{"Use Memcached instead of Redis", true},
		{"No longer using microservices", true},
		{"Abandoned the event-sourcing approach", true},
		{"Implemented the planned feature", false},
		{"Fixed the bug identified in review", false},
		{"Completed the migration to new schema", false},
		{"Added connection pooling as planned", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.outcome, func(t *testing.T) {
			assert.Equal(t, tt.expected, containsSupersessionKeyword(tt.outcome))
		})
	}
}

func TestIsPrecedentLinked(t *testing.T) {
	idA := uuid.New()
	idB := uuid.New()

	tests := []struct {
		name     string
		d        model.Decision
		cand     model.Decision
		expected bool
	}{
		{
			name:     "cand cites d",
			d:        model.Decision{ID: idA},
			cand:     model.Decision{ID: idB, PrecedentRef: &idA},
			expected: true,
		},
		{
			name:     "d cites cand",
			d:        model.Decision{ID: idA, PrecedentRef: &idB},
			cand:     model.Decision{ID: idB},
			expected: true,
		},
		{
			name:     "no link",
			d:        model.Decision{ID: idA},
			cand:     model.Decision{ID: idB},
			expected: false,
		},
		{
			name:     "cites unrelated",
			d:        model.Decision{ID: idA},
			cand:     model.Decision{ID: idB, PrecedentRef: ptr(uuid.New())},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isPrecedentLinked(tt.d, tt.cand))
		})
	}
}

func TestIsDirectionalWorkflowPair(t *testing.T) {
	// Exhaustive check of all expected review→implementation combinations.
	// ADR-019: "architecture" is excluded from implTypes because
	// architecture × code_review is the #1 contradiction cell (4.62x lift).
	reviewTypes := []string{"code_review", "assessment", "investigation", "review", "analysis", "audit"}
	implTypes := []string{"bug_fix", "fix", "implementation", "refactor"}

	for _, rt := range reviewTypes {
		for _, it := range implTypes {
			assert.True(t, isDirectionalWorkflowPair(rt, it),
				"expected %s → %s to be a workflow pair", rt, it)
			// Reverse direction should NOT match.
			assert.False(t, isDirectionalWorkflowPair(it, rt),
				"expected %s → %s (reverse) to NOT be a workflow pair", it, rt)
		}
		// ADR-019: review → architecture must never be suppressed.
		assert.False(t, isDirectionalWorkflowPair(rt, "architecture"),
			"ADR-019: expected %s → architecture to NOT be a workflow pair", rt)
	}

	// Same-category pairs should not match.
	assert.False(t, isDirectionalWorkflowPair("code_review", "assessment"))
	assert.False(t, isDirectionalWorkflowPair("architecture", "bug_fix"))
}

func TestNestedContextString(t *testing.T) {
	// nil map.
	assert.Equal(t, "", nestedContextString(nil, "commit_sha"))

	// Flat key (legacy layout).
	flat := map[string]any{"commit_sha": "abc123"}
	assert.Equal(t, "abc123", nestedContextString(flat, "commit_sha"))

	// Client namespace.
	client := map[string]any{
		"client": map[string]any{"commit_sha": "def456", "pr_number": "42"},
	}
	assert.Equal(t, "def456", nestedContextString(client, "commit_sha"))
	assert.Equal(t, "42", nestedContextString(client, "pr_number"))

	// Server namespace.
	server := map[string]any{
		"server": map[string]any{"branch": "feature/foo"},
	}
	assert.Equal(t, "feature/foo", nestedContextString(server, "branch"))

	// Client takes priority over server.
	both := map[string]any{
		"client": map[string]any{"commit_sha": "client-sha"},
		"server": map[string]any{"commit_sha": "server-sha"},
	}
	assert.Equal(t, "client-sha", nestedContextString(both, "commit_sha"))

	// Client takes priority over flat.
	clientAndFlat := map[string]any{
		"client":    map[string]any{"pr_number": "99"},
		"pr_number": "1",
	}
	assert.Equal(t, "99", nestedContextString(clientAndFlat, "pr_number"))

	// Server takes priority over flat.
	serverAndFlat := map[string]any{
		"server": map[string]any{"branch": "server-branch"},
		"branch": "flat-branch",
	}
	assert.Equal(t, "server-branch", nestedContextString(serverAndFlat, "branch"))

	// Missing key in all namespaces.
	empty := map[string]any{
		"client": map[string]any{"model": "gpt-4o"},
		"server": map[string]any{"tool": "claude-code"},
	}
	assert.Equal(t, "", nestedContextString(empty, "commit_sha"))

	// Wrong type (non-string value).
	wrongType := map[string]any{
		"client": map[string]any{"pr_number": 42},
	}
	assert.Equal(t, "", nestedContextString(wrongType, "pr_number"))

	// Empty string is treated as missing → falls through.
	emptyStr := map[string]any{
		"client": map[string]any{"commit_sha": ""},
		"server": map[string]any{"commit_sha": "server-sha"},
	}
	assert.Equal(t, "server-sha", nestedContextString(emptyStr, "commit_sha"))
}

func TestIsCoordinatedChange(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		d        model.Decision
		cand     model.Decision
		expected bool
	}{
		{
			name: "same commit_sha → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "different commit_sha → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "def456"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "same pr_number with project → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "501"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "501"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same pr_number flat layout with project → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"pr_number": "501"},
				Project:      strPtr("myrepo"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"pr_number": "501"},
				Project:      strPtr("myrepo"),
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same pr_number no project → not coordinated (can't distinguish repos)",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "501"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "501"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "different pr_number → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "501"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "502"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "same branch within 24h with project → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/status-simplification"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/status-simplification"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now.Add(12 * time.Hour),
			},
			expected: true,
		},
		{
			name: "same branch beyond 24h → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/status-simplification"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/status-simplification"}},
				Project:      strPtr("myrepo"),
				ValidFrom:    now.Add(48 * time.Hour),
			},
			expected: false,
		},
		{
			name: "same branch within 24h no project → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/foo"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/foo"}},
				ValidFrom:    now.Add(12 * time.Hour),
			},
			expected: false,
		},
		{
			name: "no agent_context → not coordinated",
			d: model.Decision{
				ValidFrom: now,
			},
			cand: model.Decision{
				ValidFrom: now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "one has commit_sha, other does not → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"model": "gpt-4o"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "commit_sha match across namespaces → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"commit_sha": "abc123"}, // flat layout
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same pr_number different project → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				Project:      strPtr("repo-alpha"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				Project:      strPtr("repo-beta"),
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "same pr_number same project → coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				Project:      strPtr("repo-alpha"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				Project:      strPtr("repo-alpha"),
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
		{
			name: "same pr_number both nil project → not coordinated (can't distinguish repos)",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"pr_number": "42"}},
				ValidFrom:    now.Add(time.Hour),
			},
			expected: false,
		},
		{
			name: "same branch different project within 24h → not coordinated",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "main"}},
				Project:      strPtr("repo-alpha"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"branch": "main"}},
				Project:      strPtr("repo-beta"),
				ValidFrom:    now.Add(12 * time.Hour),
			},
			expected: false,
		},
		{
			name: "commit_sha match ignores project difference (globally unique)",
			d: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				Project:      strPtr("repo-alpha"),
				ValidFrom:    now,
			},
			cand: model.Decision{
				AgentContext: map[string]any{"client": map[string]any{"commit_sha": "abc123"}},
				Project:      strPtr("repo-beta"),
				ValidFrom:    now.Add(time.Hour),
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isCoordinatedChange(tt.d, tt.cand))
		})
	}
}

func TestWithOutcomeSimFloor(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, defaultOutcomeSimFloor, scorer.outcomeSimFloor, "default should be 0.85")

	scorer = scorer.WithOutcomeSimFloor(0.90)
	assert.Equal(t, 0.90, scorer.outcomeSimFloor, "should accept 0.90")

	scorer = scorer.WithOutcomeSimFloor(0)
	assert.Equal(t, 0.0, scorer.outcomeSimFloor, "0 should disable")

	scorer = scorer.WithOutcomeSimFloor(-0.1)
	assert.Equal(t, 0.0, scorer.outcomeSimFloor, "negative should be ignored")
}

func TestNewScorer_DefaultOutcomeSimFloor(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.Equal(t, 0.85, scorer.outcomeSimFloor, "default outcome sim floor should be 0.85")
}

func strPtr(s string) *string { return &s }

// --- Tests for the four new FP suppression layers ---

func TestScoreForDecision_ConfidenceFloorFilters(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "conffloor-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(900, 1.0)
	outcomeEmbA := makeEmbedding(901, 1.0)
	outcomeEmbB := makeEmbedding(902, 1.0) // orthogonal to A

	// Both decisions have very low confidence (0.1 * 0.1 = 0.01 < 0.0225).
	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "exploratory: maybe use Redis conffloor test",
		Confidence: 0.1, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "exploratory: maybe use Memcached conffloor test",
		Confidence: 0.1, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Verify no conflict was inserted (confidence too low).
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			t.Fatal("expected no conflict between low-confidence decisions, but found one")
		}
	}
}

func TestScoreForDecision_ConfidenceFloorPasses(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "confpass-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(905, 1.0)
	outcomeEmbA := makeEmbedding(906, 1.0)
	outcomeEmbB := makeEmbedding(907, 1.0)

	// One decision has moderate confidence — product 0.8 * 0.3 = 0.24 > 0.0225.
	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis confpass test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached confpass test",
		Confidence: 0.3, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)
	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			break
		}
	}
	assert.True(t, found, "expected conflict when confidence product exceeds floor")
}

func TestScoreForDecision_NoopClaimGateFilters(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "noopgate-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(910, 1.0)
	outcomeEmbA := makeEmbedding(911, 1.0)
	outcomeEmbB := makeEmbedding(912, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis noopgate test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached noopgate test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// NoopValidator (nil) without claims: the noop claim gate should filter
	// this pair because bestMethod will be "embedding", not "claim".
	scorer := NewScorer(testDB, logger, 0.1, nil, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			t.Fatal("expected no conflict with NoopValidator and no claim-level confirmation")
		}
	}
}

func TestScoreForDecision_NoopClaimGateDoesNotPanic(t *testing.T) {
	// Verify the noop claim gate path doesn't panic — the metric counter
	// increments without error even with the global noop meter.
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "noopnopanic-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(915, 1.0)
	outcomeEmbA := makeEmbedding(916, 1.0)
	outcomeEmbB := makeEmbedding(917, 1.0)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Redis noop-no-panic test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use Memcached noop-no-panic test",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	scorer := NewScorer(testDB, logger, 0.1, nil, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	// Should not panic — the noop claim gate increments the metric and skips.
	require.NotPanics(t, func() {
		scorer.ScoreForDecision(ctx, dB.ID, orgID)
	})
}

func TestConfidenceFloorProduct(t *testing.T) {
	// Verify the constant is correct: sqrt(0.0225) = 0.15.
	assert.InDelta(t, 0.15, math.Sqrt(confidenceFloorProduct), 1e-9)
}

func TestBenchmarkDataset_HasFPCategories(t *testing.T) {
	pairs := BenchmarkDataset()
	// Original: 10 genuine + 10 related + 10 unrelated = 30.
	// New: + 30 FP category pairs = 60 total.
	assert.Equal(t, 60, len(pairs), "expected 60 benchmark pairs after FP category expansion")

	// Count labels.
	labelCounts := make(map[string]int)
	for _, p := range pairs {
		labelCounts[p.Label]++
	}
	assert.Equal(t, 10, labelCounts["genuine"])
	assert.Equal(t, 40, labelCounts["related_not_contradicting"], "10 original + 30 FP category pairs")
	assert.Equal(t, 10, labelCounts["unrelated_false_positive"])
}

// TestScoreForDecision_SameAgentSameTicketSuggestion verifies that when the
// same-agent same-ticket refinement filter fires, the scorer (a) does NOT
// emit a conflict for the pair and (b) writes a 'suggested' row to
// decision_supersedes that akashi_check can later surface to the agent.
// See PR-2 of #708 (issue #710).
func TestScoreForDecision_SameAgentSameTicketSuggestion(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "ssr-suggest-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	// Same topic embedding (high topic similarity). Outcome embeddings differ
	// enough that the pair would otherwise be flagged a conflict — but the
	// ticket reference matches via agent_context.task on both sides, so the
	// filter must catch it before the LLM ever runs.
	topicEmb := makeEmbedding(0, 1.0)
	outcomeEmbA := makeEmbedding(1, 1.0)
	outcomeEmbB := makeEmbedding(2, 1.0)

	taskCtx := func(task, branch string) map[string]any {
		return map[string]any{"client": map[string]any{"task": task, "git_branch": branch}}
	}

	earlier, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "implementation",
		Outcome:      "ARD-958 layer-2 implementation",
		Confidence:   0.8,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		AgentContext: taskCtx("ARD-958 PR-1", "evanvolgas/ard-958-layer-2"),
		ValidFrom:    time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	later, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "implementation",
		Outcome:      "ARD-958 layer-3 follow-up",
		Confidence:   0.85,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		AgentContext: taskCtx("ARD-958 PR-2", "evanvolgas/ard-958-layer-3"),
		ValidFrom:    time.Now(),
	})
	require.NoError(t, err)

	// Use a non-noop validator so the directToScorer bypass doesn't kick in
	// before our filter — the filter must run regardless.
	scorer := NewScorer(testDB, logger, 0.1, stubConflictValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))

	scorer.ScoreForDecision(ctx, later.ID, orgID)

	// Assert: no conflict was inserted for this pair.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 100, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aIs := c.DecisionAID == earlier.ID || c.DecisionBID == earlier.ID
		bIs := c.DecisionAID == later.ID || c.DecisionBID == later.ID
		assert.Falsef(t, aIs && bIs,
			"same-agent same-ticket pair must be suppressed (got conflict %s)", c.ID)
	}

	// Assert: a suggestion row was written, with later as the superseding side.
	suggestions, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{later.ID})
	require.NoError(t, err)
	require.Len(t, suggestions, 1, "expected exactly one suggestion for the later decision")
	assert.Equal(t, later.ID, suggestions[0].SupersedingID)
	assert.Equal(t, earlier.ID, suggestions[0].SupersededID)
	assert.Equal(t, "detector:same_agent_same_ticket", suggestions[0].SuggestedBy)
	require.NotNil(t, suggestions[0].Confidence)
	assert.InDelta(t, 1.0, *suggestions[0].Confidence, 0.01,
		"identical topic embeddings should yield confidence ≈ 1.0")
	assert.Contains(t, suggestions[0].Reason, "ARD-958")
	assert.Contains(t, suggestions[0].Reason, agentID)
}

func TestScoreForDecision_ConfirmedConflictPersistsTicketContext(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentA := "ticket-context-a-" + suffix
	agentB := "ticket-context-b-" + suffix
	for _, agentID := range []string{agentA, agentB} {
		_, err := testDB.CreateAgent(ctx, model.Agent{
			AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
		})
		require.NoError(t, err)
	}

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)
	project := "ticket-context-project-" + suffix
	topicEmb := makeEmbedding(940, 1.0)
	outcomeEmbA := makeEmbedding(941, 1.0)
	outcomeEmbB := makeEmbedding(942, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID:        runA.ID,
		AgentID:      agentA,
		OrgID:        orgID,
		DecisionType: "architecture",
		Outcome:      "ARD-1429 keeps pgstream snapshot/WAL parity at schema-level only",
		Confidence:   0.9,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		Project: &project,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID:        runB.ID,
		AgentID:      agentB,
		OrgID:        orgID,
		DecisionType: "architecture",
		Outcome:      "ARD-1430 moves pgstream snapshot/WAL parity to table-level patterns",
		Confidence:   0.9,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		Project: &project,
	})
	require.NoError(t, err)

	validator := &scorerMockValidator{
		result: ValidationResult{
			Relationship: "contradiction",
			Category:     "strategic",
			Severity:     "high",
			Explanation:  "The two agents chose incompatible parity scopes for the same mechanism.",
		},
	}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.calls, 0, "disjoint-ticket same-question pairs must reach validation")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)
	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			require.NotNil(t, c.Explanation)
			assert.Contains(t, *c.Explanation, "The two agents chose incompatible parity scopes")
			assert.Contains(t, *c.Explanation, "Ticket context")
			assert.Contains(t, *c.Explanation, "ARD-1429")
			assert.Contains(t, *c.Explanation, "ARD-1430")
			assert.Contains(t, *c.Explanation, "Non-overlapping ticket references")
			break
		}
	}
	assert.True(t, found, "validator-confirmed conflict should retain a durable conflict record")
}

func TestScoreForDecision_SameBranchCrossAgentMechanicalReachesValidator(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentA := "same-branch-mech-a-" + suffix
	agentB := "same-branch-mech-b-" + suffix
	for _, agentID := range []string{agentA, agentB} {
		_, err := testDB.CreateAgent(ctx, model.Agent{
			AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
		})
		require.NoError(t, err)
	}

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)
	project := "same-branch-mechanical-" + suffix
	branch := "feature/same-branch-mechanical-" + suffix
	agentCtx := map[string]any{"client": map[string]any{"git_branch": branch}}

	topicEmb := makeEmbedding(930, 1.0)
	outcomeEmbA := makeEmbedding(931, 1.0)
	outcomeEmbB := makeEmbedding(932, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "bug_fix",
		Outcome:      "Resolved merge conflicts by keeping migration 101 before 102",
		Confidence:   0.9,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		AgentContext: agentCtx,
		Project:      &project,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "bug_fix",
		Outcome:      "Resolved merge conflicts by keeping migration 102 before 101",
		Confidence:   0.9,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		AgentContext: agentCtx,
		Project:      &project,
	})
	require.NoError(t, err)

	validator := &scorerMockValidator{
		result: ValidationResult{Relationship: "contradiction", Severity: "high", Category: "factual"},
	}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.calls, 0,
		"same-branch cross-agent mechanical pairs must reach validation, not a hard suppression")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)
	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, "llm_v2", c.ScoringMethod)
			break
		}
	}
	assert.True(t, found, "validator-confirmed mechanical disagreement should retain a durable conflict record")
}
