package decisions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
)

// pgDupKeyChecker is a minimal helper used by TestIsDuplicateKey.
// It mirrors the Postgres implementation of IsDuplicateKey without needing
// a full storage.DB (which requires a live connection pool).
type pgDupKeyChecker struct{}

func (pgDupKeyChecker) IsDuplicateKey(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func TestIsZeroVector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		vec      pgvector.Vector
		expected bool
	}{
		{
			name:     "all zeros",
			vec:      pgvector.NewVector([]float32{0, 0, 0, 0}),
			expected: true,
		},
		{
			name:     "first element nonzero",
			vec:      pgvector.NewVector([]float32{0.1, 0, 0, 0}),
			expected: false,
		},
		{
			name:     "last element nonzero",
			vec:      pgvector.NewVector([]float32{0, 0, 0, 0.01}),
			expected: false,
		},
		{
			name:     "all nonzero",
			vec:      pgvector.NewVector([]float32{0.5, 0.3, 0.2, 0.1}),
			expected: false,
		},
		{
			name:     "empty slice",
			vec:      pgvector.NewVector([]float32{}),
			expected: true,
		},
		{
			name:     "single zero",
			vec:      pgvector.NewVector([]float32{0}),
			expected: true,
		},
		{
			name:     "single nonzero",
			vec:      pgvector.NewVector([]float32{1.0}),
			expected: false,
		},
		{
			name:     "negative value",
			vec:      pgvector.NewVector([]float32{0, -0.5, 0}),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isZeroVector(tt.vec)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestValidateEmbeddingDims(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		dims      int
		vecLen    int
		expectErr bool
	}{
		{
			name:      "matching dimensions",
			dims:      1024,
			vecLen:    1024,
			expectErr: false,
		},
		{
			name:      "vector too short",
			dims:      1024,
			vecLen:    512,
			expectErr: true,
		},
		{
			name:      "vector too long",
			dims:      1024,
			vecLen:    2048,
			expectErr: true,
		},
		{
			name:      "zero-length vector with nonzero expected dims",
			dims:      1024,
			vecLen:    0,
			expectErr: true,
		},
		{
			name:      "single dimension match",
			dims:      1,
			vecLen:    1,
			expectErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			provider := embedding.NewNoopProvider(tt.dims)
			svc := &Service{embedder: provider}

			vec := pgvector.NewVector(make([]float32, tt.vecLen))
			err := svc.validateEmbeddingDims(vec)

			if tt.expectErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "embedding dimension mismatch")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsDuplicateKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name: "duplicate key violation 23505",
			err: &pgconn.PgError{
				Code:    "23505",
				Message: "duplicate key value violates unique constraint",
			},
			expected: true,
		},
		{
			name: "foreign key violation 23503",
			err: &pgconn.PgError{
				Code:    "23503",
				Message: "insert or update on table violates foreign key constraint",
			},
			expected: false,
		},
		{
			name: "check constraint violation 23514",
			err: &pgconn.PgError{
				Code:    "23514",
				Message: "new row violates check constraint",
			},
			expected: false,
		},
		{
			name:     "generic non-pg error",
			err:      assert.AnError,
			expected: false,
		},
	}

	checker := pgDupKeyChecker{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checker.IsDuplicateKey(tt.err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// ---------------------------------------------------------------------------
// cosineSimFloat32
// ---------------------------------------------------------------------------

func TestCosineSimFloat32(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		a, b     []float32
		expected float64
	}{
		{
			name:     "identical unit vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{1, 0, 0},
			expected: 1.0,
		},
		{
			name:     "orthogonal vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{0, 1, 0},
			expected: 0.0,
		},
		{
			name:     "opposite vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{-1, 0, 0},
			expected: -1.0,
		},
		{
			name:     "parallel scaled vectors",
			a:        []float32{1, 2, 3},
			b:        []float32{2, 4, 6},
			expected: 1.0,
		},
		{
			name:     "mismatched lengths returns 0",
			a:        []float32{1, 2},
			b:        []float32{1, 2, 3},
			expected: 0,
		},
		{
			name:     "both empty returns 0",
			a:        []float32{},
			b:        []float32{},
			expected: 0,
		},
		{
			name:     "a nil returns 0",
			a:        nil,
			b:        []float32{1, 2, 3},
			expected: 0,
		},
		{
			name:     "b nil returns 0",
			a:        []float32{1, 2, 3},
			b:        nil,
			expected: 0,
		},
		{
			name:     "both nil returns 0",
			a:        nil,
			b:        nil,
			expected: 0,
		},
		{
			name:     "a is zero vector returns 0",
			a:        []float32{0, 0, 0},
			b:        []float32{1, 2, 3},
			expected: 0,
		},
		{
			name:     "b is zero vector returns 0",
			a:        []float32{1, 2, 3},
			b:        []float32{0, 0, 0},
			expected: 0,
		},
		{
			name:     "both zero vectors returns 0",
			a:        []float32{0, 0, 0},
			b:        []float32{0, 0, 0},
			expected: 0,
		},
		{
			name:     "single element identical",
			a:        []float32{5},
			b:        []float32{5},
			expected: 1.0,
		},
		{
			name:     "negative vectors same direction",
			a:        []float32{-1, -2, -3},
			b:        []float32{-2, -4, -6},
			expected: 1.0,
		},
		{
			name: "known angle 45 degrees",
			// cos(45°) ≈ 0.7071
			a:        []float32{1, 0},
			b:        []float32{1, 1},
			expected: 1.0 / math.Sqrt(2),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := cosineSimFloat32(tt.a, tt.b)
			assert.InDelta(t, tt.expected, got, 1e-7, "cosineSimFloat32(%v, %v)", tt.a, tt.b)
		})
	}
}

// ---------------------------------------------------------------------------
// embeddingText
// ---------------------------------------------------------------------------

func TestEmbeddingText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    storage.UnembeddedDecision
		expected string
	}{
		{
			name: "type and outcome only",
			input: storage.UnembeddedDecision{
				DecisionType: "architecture",
				Outcome:      "chose PostgreSQL",
			},
			expected: "architecture: chose PostgreSQL",
		},
		{
			name: "type outcome and reasoning",
			input: storage.UnembeddedDecision{
				DecisionType: "framework",
				Outcome:      "selected React",
				Reasoning:    strPtr("better ecosystem"),
			},
			expected: "framework: selected React better ecosystem",
		},
		{
			name: "empty outcome",
			input: storage.UnembeddedDecision{
				DecisionType: "config",
				Outcome:      "",
			},
			expected: "config: ",
		},
		{
			name: "nil reasoning",
			input: storage.UnembeddedDecision{
				DecisionType: "deployment",
				Outcome:      "use Kubernetes",
				Reasoning:    nil,
			},
			expected: "deployment: use Kubernetes",
		},
		{
			name: "empty reasoning string",
			input: storage.UnembeddedDecision{
				DecisionType: "database",
				Outcome:      "use Postgres",
				Reasoning:    strPtr(""),
			},
			expected: "database: use Postgres ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := embeddingText(tt.input)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func strPtr(s string) *string { return &s }

// ---------------------------------------------------------------------------
// Setters: SetPercentileCache, SetReScoreMetrics, SetClaimExtractor
// ---------------------------------------------------------------------------

func TestSetPercentileCache(t *testing.T) {
	t.Parallel()
	svc := &Service{}
	assert.Nil(t, svc.percentileCache, "should start nil")

	cache := search.NewPercentileCache()
	svc.SetPercentileCache(cache)
	assert.Same(t, cache, svc.percentileCache, "setter should assign the cache")
}

func TestSetReScoreMetrics(t *testing.T) {
	t.Parallel()
	svc := &Service{}
	assert.Nil(t, svc.rescoreMetrics, "should start nil")

	m := &search.ReScoreMetrics{}
	svc.SetReScoreMetrics(m)
	assert.Same(t, m, svc.rescoreMetrics, "setter should assign the metrics")
}

// stubClaimExtractor implements conflicts.ClaimExtractor for testing SetClaimExtractor.
type stubClaimExtractor struct{}

func (stubClaimExtractor) ExtractClaims(_ context.Context, _ string) ([]conflicts.ExtractedClaim, error) {
	return nil, nil
}

func TestSetClaimExtractor(t *testing.T) {
	t.Parallel()
	svc := &Service{}
	assert.Nil(t, svc.claimExtractor, "should start nil")

	ext := stubClaimExtractor{}
	svc.SetClaimExtractor(ext)
	assert.NotNil(t, svc.claimExtractor, "setter should assign the extractor")
}

// ---------------------------------------------------------------------------
// Mock types for ConsensusScores / ConsensusScoresBatch / RetryFailedClaimEmbeddings
// ---------------------------------------------------------------------------

// mockStore implements the subset of storage.Store used by the functions under test.
// Unused methods panic to surface accidental calls immediately.
type mockStore struct {
	storage.Store // embed interface; unused methods panic

	conflictCount int

	conflictCounts     map[uuid.UUID]int
	conflictCountsErr  error
	embeddings         map[uuid.UUID][2]pgvector.Vector
	embeddingsErr      error
	neighbors          map[uuid.UUID]storage.ConsensusNeighbor
	neighborsErr       error
	neighborBatches    [][]uuid.UUID
	retriableFailures  []storage.ClaimRetryRef
	retriableErr       error
	decisionForScoring model.Decision
	decisionForScoErr  error
	hasClaims          bool
	hasClaimsErr       error
	insertClaimsErr    error
	markFailedErr      error
	clearFailureErr    error
	insertAuditErr     error

	// Tracking calls.
	markFailedCalls   []uuid.UUID
	clearFailureCalls []uuid.UUID
	insertClaimsCalls int
	insertAuditCalls  []storage.MutationAuditEntry
}

func (m *mockStore) ResolveDecisionTypeAlias(_ context.Context, _ uuid.UUID, _ string) (string, error) {
	return "", nil
}

func (m *mockStore) InsertMutationAudit(_ context.Context, entry storage.MutationAuditEntry) error {
	if m.insertAuditErr != nil {
		return m.insertAuditErr
	}
	m.insertAuditCalls = append(m.insertAuditCalls, entry)
	return nil
}

func (m *mockStore) GetConflictSignalsBatchScoped(_ context.Context, ids []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	result := make(map[uuid.UUID]storage.ConflictSignals)
	for _, id := range ids {
		n := m.conflictCount
		if m.conflictCounts != nil {
			n = m.conflictCounts[id]
		}
		result[id] = storage.ConflictSignals{Open: n}
	}
	return result, m.conflictCountsErr
}

func (m *mockStore) GetDecisionEmbeddings(_ context.Context, _ []uuid.UUID, _ uuid.UUID) (map[uuid.UUID][2]pgvector.Vector, error) {
	return m.embeddings, m.embeddingsErr
}

func (m *mockStore) GetConsensusNeighbors(_ context.Context, ids []uuid.UUID, _ uuid.UUID) (map[uuid.UUID]storage.ConsensusNeighbor, error) {
	m.neighborBatches = append(m.neighborBatches, ids)
	return m.neighbors, m.neighborsErr
}

// Supersedes-suggestion helpers default to empty / no-op so the Check path
// doesn't panic during unit tests that don't exercise the suggestion surface.
// Tests that care assert the wired behavior in the integration suite.
func (m *mockStore) ListSupersedesSuggestionsForCheck(_ context.Context, _ uuid.UUID, _ []uuid.UUID) ([]model.SupersedesSuggestion, error) {
	return nil, nil
}

func (m *mockStore) InsertSupersedesSuggestion(_ context.Context, _ storage.SupersedesSuggestionInsert) (bool, error) {
	return false, nil
}

func (m *mockStore) DeleteOldSupersedesSuggestions(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}

func (m *mockStore) FindRetriableClaimFailures(_ context.Context, _ int, _ int) ([]storage.ClaimRetryRef, error) {
	return m.retriableFailures, m.retriableErr
}

func (m *mockStore) GetDecisionForScoring(_ context.Context, id, _ uuid.UUID) (model.Decision, error) {
	if m.decisionForScoErr != nil {
		return model.Decision{}, m.decisionForScoErr
	}
	d := m.decisionForScoring
	d.ID = id
	return d, nil
}

func (m *mockStore) HasClaimsForDecision(_ context.Context, _ uuid.UUID, _ uuid.UUID) (bool, error) {
	return m.hasClaims, m.hasClaimsErr
}

func (m *mockStore) InsertClaims(_ context.Context, _ []storage.Claim) error {
	m.insertClaimsCalls++
	return m.insertClaimsErr
}

func (m *mockStore) MarkClaimEmbeddingFailed(_ context.Context, id, _ uuid.UUID) error {
	m.markFailedCalls = append(m.markFailedCalls, id)
	return m.markFailedErr
}

func (m *mockStore) ClearClaimEmbeddingFailure(_ context.Context, id, _ uuid.UUID) error {
	m.clearFailureCalls = append(m.clearFailureCalls, id)
	return m.clearFailureErr
}

func (m *mockStore) IsDuplicateKey(_ error) bool { return false }

// mockSearcher implements search.Searcher and optionally search.CandidateFinder.
type mockSearcher struct {
	healthy       error
	findResults   []search.Result
	findErr       error
	findCallCount atomic.Int32
}

func (m *mockSearcher) Search(_ context.Context, _ uuid.UUID, _ []float32, _ model.QueryFilters, _ int) ([]search.Result, error) {
	return nil, nil
}

func (m *mockSearcher) Healthy(_ context.Context) error {
	return m.healthy
}

func (m *mockSearcher) FindSimilar(_ context.Context, _ uuid.UUID, _ []float32, _ uuid.UUID, _ []string, _ int) ([]search.Result, error) {
	m.findCallCount.Add(1)
	return m.findResults, m.findErr
}

// nonCandidateSearcher implements only Searcher (not CandidateFinder).
type nonCandidateSearcher struct{}

func (nonCandidateSearcher) Search(_ context.Context, _ uuid.UUID, _ []float32, _ model.QueryFilters, _ int) ([]search.Result, error) {
	return nil, nil
}

func (nonCandidateSearcher) Healthy(_ context.Context) error { return nil }

// mockConflictScorer tracks ScoreForDecision calls.
type mockConflictScorer struct {
	calls []uuid.UUID
}

func (m *mockConflictScorer) ScoreForDecision(_ context.Context, decisionID, _ uuid.UUID) {
	m.calls = append(m.calls, decisionID)
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(nopWriter{}, &slog.HandlerOptions{Level: slog.LevelError}))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// newTestService builds a Service with mocked dependencies for unit tests.
// Uses fakeEmbedder so probe checks pass (NoopProvider returns ErrNoProvider).
func newTestService(db storage.Store, searcher search.Searcher, scorer ConflictScorer) *Service {
	svc := New(db, fakeEmbedder{dims: 3}, searcher, testLogger(), scorer)
	return svc
}

// ---------------------------------------------------------------------------
// ConsensusScores
// ---------------------------------------------------------------------------

func TestConsensusScores(t *testing.T) {
	t.Parallel()

	orgID := uuid.Nil
	decID := uuid.New()

	// Build embeddings: index 0 = decision embedding, index 1 = outcome embedding.
	makeEmb := func(v []float32) [2]pgvector.Vector {
		return [2]pgvector.Vector{
			pgvector.NewVector(v),
			pgvector.NewVector(v), // outcome = decision for simplicity
		}
	}

	t.Run("conflict count error propagates", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{conflictCountsErr: fmt.Errorf("db down")}
		svc := newTestService(ms, &mockSearcher{}, nil)
		err := svc.EnrichScopedConsensus(t.Context(), orgID, []model.Decision{model.Decision{ID: decID, AgentID: "author"}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "db down")
	})

	t.Run("searcher not CandidateFinder returns zero agreement", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{conflictCount: 3}
		svc := newTestService(ms, nonCandidateSearcher{}, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement)
		assert.Equal(t, 3, conflicts)
	})

	t.Run("searcher unhealthy returns zero agreement", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{conflictCount: 2}
		searcher := &mockSearcher{healthy: fmt.Errorf("qdrant down")}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement)
		assert.Equal(t, 2, conflicts)
	})

	t.Run("no embedding for decision returns zero agreement", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{
			conflictCount: 1,
			embeddings:    map[uuid.UUID][2]pgvector.Vector{}, // empty: no embedding
		}
		searcher := &mockSearcher{}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement)
		assert.Equal(t, 1, conflicts)
	})

	t.Run("no qdrant results returns zero agreement", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{
			conflictCount: 0,
			embeddings:    map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
		}
		searcher := &mockSearcher{findResults: nil}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement)
		assert.Equal(t, 0, conflicts)
	})

	t.Run("counts neighbors above 0.75 threshold", func(t *testing.T) {
		t.Parallel()

		neighborHigh := uuid.New() // outcome identical => cosine 1.0 >= 0.75
		neighborLow := uuid.New()  // outcome orthogonal => cosine 0 < 0.75
		neighborMid := uuid.New()  // outcome parallel => cosine 1.0 >= 0.75

		ms := &mockStore{
			conflictCount: 1,
			embeddings:    map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
			neighbors: map[uuid.UUID]storage.ConsensusNeighbor{
				neighborHigh: {AgentID: "alice", OutcomeEmbedding: pgvector.NewVector([]float32{1, 0, 0})},
				neighborLow:  {AgentID: "bob", OutcomeEmbedding: pgvector.NewVector([]float32{0, 1, 0})},
				neighborMid:  {AgentID: "carol", OutcomeEmbedding: pgvector.NewVector([]float32{2, 0, 0})},
			},
		}
		searcher := &mockSearcher{
			findResults: []search.Result{
				{DecisionID: neighborHigh, Score: 0.95},
				{DecisionID: neighborLow, Score: 0.90},
				{DecisionID: neighborMid, Score: 0.85},
			},
		}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 2, agreement, "neighborHigh and neighborMid have cosine >= 0.75")
		assert.Equal(t, 1, conflicts)
	})

	t.Run("counts each other owner at most once using current project", func(t *testing.T) {
		t.Parallel()
		project := "payments"
		high, low := pgvector.NewVector([]float32{1, 0}), pgvector.NewVector([]float32{0, 1})
		ms := &mockStore{
			embeddings: map[uuid.UUID][2]pgvector.Vector{decID: {high, high}},
			neighbors:  make(map[uuid.UUID]storage.ConsensusNeighbor),
		}
		searcher := &mockSearcher{}
		add := func(id uuid.UUID, owner, scope string, outcome pgvector.Vector) {
			ms.neighbors[id] = storage.ConsensusNeighbor{AgentID: owner, Project: scope, OutcomeEmbedding: outcome}
			searcher.findResults = append(searcher.findResults, search.Result{DecisionID: id})
		}
		add(decID, "different", project, high) // Even inconsistent ownership cannot make a decision its own peer.
		add(uuid.New(), "author", project, high)
		add(uuid.New(), "peer", project, low) // A non-match cannot veto a later match.
		add(uuid.New(), "peer", project, high)
		repeat := uuid.New()
		add(repeat, "peer", project, high)
		add(repeat, "peer", project, high)
		add(uuid.New(), "elsewhere", "catalog", high)
		add(uuid.New(), "untagged", "", high)
		add(uuid.New(), "", project, high)
		source := model.Decision{ID: decID, AgentID: "author", Project: &project}
		svc := newTestService(ms, searcher, nil)
		got, err := pageCounts(t, svc, orgID, []model.Decision{source, source})
		require.NoError(t, err)
		assert.Equal(t, [2]int{1, 0}, got[decID])
		assert.Equal(t, int32(1), searcher.findCallCount.Load())
		require.Len(t, ms.neighborBatches, 1)
		assert.Len(t, ms.neighborBatches[0], len(ms.neighbors))
	})

	t.Run("qdrant find similar error returns zero agreement gracefully", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{
			conflictCount: 0,
			embeddings:    map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
		}
		searcher := &mockSearcher{findErr: fmt.Errorf("qdrant timeout")}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement)
		assert.Equal(t, 0, conflicts)
	})

	t.Run("neighbor embeddings fetch error returns zero agreement gracefully", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{
			conflictCount: 2,
			embeddings:    map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
			neighborsErr:  fmt.Errorf("neighbor fetch failed"),
		}
		searcher := &mockSearcher{
			findResults: []search.Result{{DecisionID: uuid.New(), Score: 0.9}},
		}
		svc := newTestService(ms, searcher, nil)
		page := []model.Decision{model.Decision{ID: decID, AgentID: "author"}}
		err := svc.EnrichScopedConsensus(t.Context(), orgID, page, nil)
		agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
		require.NoError(t, err)
		assert.Equal(t, 0, agreement, "should gracefully return 0 on neighbor fetch error")
		assert.Equal(t, 2, conflicts)
		assert.Len(t, ms.neighborBatches, 1)
	})
}

// ---------------------------------------------------------------------------
// ConsensusScoresBatch
// ---------------------------------------------------------------------------

func pageCounts(t *testing.T, svc *Service, org uuid.UUID, page []model.Decision) (map[uuid.UUID][2]int, error) {
	t.Helper()
	if err := svc.EnrichScopedConsensus(t.Context(), org, page, nil); err != nil {
		return nil, err
	}
	result := map[uuid.UUID][2]int{}
	for _, d := range page {
		result[d.ID] = [2]int{d.AgreementCount, d.ConflictCount}
	}
	return result, nil
}

func TestConsensusScoresBatch(t *testing.T) {
	t.Parallel()

	orgID := uuid.Nil

	makeEmb := func(v []float32) [2]pgvector.Vector {
		return [2]pgvector.Vector{
			pgvector.NewVector(v),
			pgvector.NewVector(v),
		}
	}

	t.Run("conflict counts error propagates", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{conflictCountsErr: fmt.Errorf("batch conflict error")}
		svc := newTestService(ms, &mockSearcher{}, nil)
		_, err := pageCounts(t, svc, orgID, []model.Decision{{ID: uuid.New()}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "batch conflict error")
	})

	t.Run("searcher not CandidateFinder returns conflict counts only", func(t *testing.T) {
		t.Parallel()
		id1, id2 := uuid.New(), uuid.New()
		ms := &mockStore{
			conflictCounts: map[uuid.UUID]int{id1: 2, id2: 0},
		}
		svc := newTestService(ms, nonCandidateSearcher{}, nil)
		result, err := pageCounts(t, svc, orgID, []model.Decision{{ID: id1}, {ID: id2}})
		require.NoError(t, err)
		assert.Equal(t, 2, result[id1][1], "id1 conflict count")
		assert.Equal(t, 0, result[id1][0], "id1 agreement count without CandidateFinder")
	})

	t.Run("searcher unhealthy skips agreement", func(t *testing.T) {
		t.Parallel()
		id := uuid.New()
		ms := &mockStore{
			conflictCounts: map[uuid.UUID]int{id: 5},
		}
		searcher := &mockSearcher{healthy: fmt.Errorf("qdrant down")}
		svc := newTestService(ms, searcher, nil)
		result, err := pageCounts(t, svc, orgID, []model.Decision{{ID: id}})
		require.NoError(t, err)
		assert.Equal(t, 5, result[id][1])
		assert.Equal(t, 0, result[id][0])
	})

	t.Run("no embeddings returns conflict counts only", func(t *testing.T) {
		t.Parallel()
		id := uuid.New()
		ms := &mockStore{
			conflictCounts: map[uuid.UUID]int{id: 1},
			embeddings:     map[uuid.UUID][2]pgvector.Vector{},
		}
		searcher := &mockSearcher{}
		svc := newTestService(ms, searcher, nil)
		result, err := pageCounts(t, svc, orgID, []model.Decision{{ID: id}})
		require.NoError(t, err)
		assert.Equal(t, 1, result[id][1])
		assert.Equal(t, 0, result[id][0])
	})

	t.Run("computes agreement for multiple decisions", func(t *testing.T) {
		t.Parallel()
		dec1, dec2 := uuid.New(), uuid.New()
		neighbor := uuid.New()

		ms := &mockStore{
			conflictCounts: map[uuid.UUID]int{dec1: 0, dec2: 1},
			embeddings: map[uuid.UUID][2]pgvector.Vector{
				dec1: makeEmb([]float32{1, 0, 0}),
				dec2: makeEmb([]float32{0, 1, 0}),
			},
			neighbors: map[uuid.UUID]storage.ConsensusNeighbor{
				neighbor: {AgentID: "alice", OutcomeEmbedding: pgvector.NewVector([]float32{1, 0, 0})},
			},
		}
		searcher := &mockSearcher{
			findResults: []search.Result{{DecisionID: neighbor, Score: 0.9}},
		}
		svc := newTestService(ms, searcher, nil)
		result, err := pageCounts(t, svc, orgID, []model.Decision{{ID: dec1, AgentID: "author"}, {ID: dec2, AgentID: "author"}})
		require.NoError(t, err)
		assert.Equal(t, [][]uuid.UUID{{neighbor}}, ms.neighborBatches)
		// dec1 outcome [1,0,0] vs neighbor [1,0,0] => cosine 1.0 >= 0.75 => agreement 1
		assert.Equal(t, 1, result[dec1][0], "dec1 agreement")
		assert.Equal(t, 0, result[dec1][1], "dec1 conflicts")
		// dec2 outcome [0,1,0] vs neighbor [1,0,0] => cosine 0 < 0.75 => agreement 0
		assert.Equal(t, 0, result[dec2][0], "dec2 agreement")
		assert.Equal(t, 1, result[dec2][1], "dec2 conflicts")
	})

	t.Run("empty input returns empty map", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{conflictCounts: map[uuid.UUID]int{}}
		svc := newTestService(ms, &mockSearcher{}, nil)
		result, err := pageCounts(t, svc, orgID, []model.Decision{})
		require.NoError(t, err)
		assert.Empty(t, result)
	})
}

// ---------------------------------------------------------------------------
// RetryFailedClaimEmbeddings
// ---------------------------------------------------------------------------

func TestRetryFailedClaimEmbeddings(t *testing.T) {
	t.Parallel()

	orgID := uuid.Nil

	t.Run("noop embedder returns 0", func(t *testing.T) {
		t.Parallel()
		// NoopProvider.Embed returns ErrNoProvider, so RetryFailedClaimEmbeddings
		// detects the absence of a real provider and returns 0 immediately.
		ms := &mockStore{}
		svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), nil)
		count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("no retriable failures returns 0", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{retriableFailures: nil}
		svc := newTestService(ms, nil, nil)
		count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("find retriable errors propagate", func(t *testing.T) {
		t.Parallel()
		ms := &mockStore{retriableErr: fmt.Errorf("db error")}
		svc := newTestService(ms, nil, nil)
		_, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "retry claims: find")
	})

	t.Run("successful retry clears failure and scores conflicts", func(t *testing.T) {
		t.Parallel()
		decID := uuid.New()
		scorer := &mockConflictScorer{}
		ms := &mockStore{
			retriableFailures: []storage.ClaimRetryRef{
				{ID: decID, OrgID: orgID, Attempts: 1},
			},
			decisionForScoring: model.Decision{Outcome: "chose Go"},
			hasClaims:          true, // claims already exist => generateClaims returns nil (skip)
		}
		svc := newTestService(ms, nil, scorer)
		count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
		require.NoError(t, err)
		assert.Equal(t, 1, count)
		assert.Len(t, ms.clearFailureCalls, 1, "should clear failure on success")
		assert.Equal(t, decID, ms.clearFailureCalls[0])
		assert.Len(t, scorer.calls, 1, "should trigger conflict scoring")
		assert.Equal(t, decID, scorer.calls[0])
	})

	t.Run("failed retry marks failure and increments counter", func(t *testing.T) {
		t.Parallel()
		decID := uuid.New()
		ms := &mockStore{
			retriableFailures: []storage.ClaimRetryRef{
				{ID: decID, OrgID: orgID, Attempts: 2},
			},
			decisionForScoErr: fmt.Errorf("decision not found"),
		}
		svc := newTestService(ms, nil, nil)
		count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
		require.NoError(t, err)
		assert.Equal(t, 0, count, "failed retry should not count as success")
	})

	t.Run("context cancellation stops iteration", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // cancel immediately
		ms := &mockStore{
			retriableFailures: []storage.ClaimRetryRef{
				{ID: uuid.New(), OrgID: orgID, Attempts: 0},
				{ID: uuid.New(), OrgID: orgID, Attempts: 0},
			},
			decisionForScoring: model.Decision{Outcome: "irrelevant"},
			hasClaims:          true,
		}
		svc := newTestService(ms, nil, nil)
		count, err := svc.RetryFailedClaimEmbeddings(ctx, 10, 5)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, count)
	})
}

// fakeEmbedder returns a fixed non-zero vector so the probe check in methods
// like RetryFailedClaimEmbeddings passes (NoopProvider returns ErrNoProvider,
// which causes early return).
type fakeEmbedder struct {
	dims int
}

func (f fakeEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	v := make([]float32, f.dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (f fakeEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs := make([]pgvector.Vector, len(texts))
	for i := range texts {
		v := make([]float32, f.dims)
		v[0] = 1.0
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (f fakeEmbedder) Dimensions() int { return f.dims }

type countingEmbedder struct {
	dims  int
	calls atomic.Int64
}

func (c *countingEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	c.calls.Add(1)
	v := make([]float32, c.dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (c *countingEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	c.calls.Add(int64(len(texts)))
	vecs := make([]pgvector.Vector, len(texts))
	for i := range texts {
		v := make([]float32, c.dims)
		v[0] = 1.0
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (c *countingEmbedder) Dimensions() int { return c.dims }

// ---------------------------------------------------------------------------
// isDuplicateKey (Service method — delegates to db.IsDuplicateKey)
// ---------------------------------------------------------------------------

func TestServiceIsDuplicateKey(t *testing.T) {
	t.Parallel()

	t.Run("delegates to store returning true", func(t *testing.T) {
		t.Parallel()
		ms := &mockStoreWithDupKey{isDup: true}
		svc := &Service{db: ms}
		assert.True(t, svc.isDuplicateKey(errors.New("some error")))
	})

	t.Run("delegates to store returning false", func(t *testing.T) {
		t.Parallel()
		ms := &mockStoreWithDupKey{isDup: false}
		svc := &Service{db: ms}
		assert.False(t, svc.isDuplicateKey(errors.New("some error")))
	})
}

// mockStoreWithDupKey overrides IsDuplicateKey to return a controlled value.
type mockStoreWithDupKey struct {
	mockStore
	isDup bool
}

func (m *mockStoreWithDupKey) IsDuplicateKey(_ error) bool { return m.isDup }

// ---------------------------------------------------------------------------
// ResolveOrCreateAgent — error paths
// ---------------------------------------------------------------------------

// mockAgentStore extends mockStore with agent-related methods for ResolveOrCreateAgent tests.
type mockAgentStore struct {
	mockStore

	getAgentErr   error
	getAgentAgent model.Agent

	createAgentErr   error
	createAgentAgent model.Agent

	createAgentWithAuditErr   error
	createAgentWithAuditAgent model.Agent

	isDup bool
}

func (m *mockAgentStore) GetAgentByAgentID(_ context.Context, _ uuid.UUID, _ string) (model.Agent, error) {
	return m.getAgentAgent, m.getAgentErr
}

func (m *mockAgentStore) CreateAgent(_ context.Context, agent model.Agent) (model.Agent, error) {
	return m.createAgentAgent, m.createAgentErr
}

func (m *mockAgentStore) CreateAgentWithAudit(_ context.Context, agent model.Agent, _ storage.MutationAuditEntry) (model.Agent, error) {
	return m.createAgentWithAuditAgent, m.createAgentWithAuditErr
}

func (m *mockAgentStore) IsDuplicateKey(_ error) bool { return m.isDup }

func TestResolveOrCreateAgent_DBLookupFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms := &mockAgentStore{
		getAgentErr: fmt.Errorf("connection refused"),
	}
	svc := &Service{db: ms, logger: testLogger()}

	_, err := svc.ResolveOrCreateAgent(ctx, uuid.Nil, "agent-x", model.RoleAdmin, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection refused",
		"non-ErrNotFound lookup errors should propagate directly")
}

func TestResolveOrCreateAgent_AutoRegisterFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms := &mockAgentStore{
		getAgentErr:    storage.ErrNotFound,
		createAgentErr: fmt.Errorf("disk full"),
		isDup:          false,
	}
	svc := &Service{db: ms, logger: testLogger()}

	_, err := svc.ResolveOrCreateAgent(ctx, uuid.Nil, "agent-x", model.RoleAdmin, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auto-register agent")
	assert.Contains(t, err.Error(), "disk full")
}

func TestResolveOrCreateAgent_DuplicateKeyRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms := &mockAgentStore{
		getAgentErr:    storage.ErrNotFound,
		createAgentErr: fmt.Errorf("unique constraint violation"),
		isDup:          true, // simulate concurrent creation race
	}
	svc := &Service{db: ms, logger: testLogger()}

	agent, err := svc.ResolveOrCreateAgent(ctx, uuid.Nil, "agent-x", model.RoleAdmin, nil)
	require.NoError(t, err, "duplicate key race should not return an error")
	assert.Equal(t, "", agent.AgentID, "should return zero-value agent on dup key race")
}

func TestResolveOrCreateAgent_WithAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	created := model.Agent{AgentID: "agent-new", OrgID: uuid.Nil, Name: "agent-new", Role: model.RoleAgent}
	ms := &mockAgentStore{
		getAgentErr:               storage.ErrNotFound,
		createAgentWithAuditAgent: created,
	}
	svc := &Service{db: ms, logger: testLogger()}

	audit := &storage.MutationAuditEntry{}
	agent, err := svc.ResolveOrCreateAgent(ctx, uuid.Nil, "agent-new", model.RolePlatformAdmin, audit)
	require.NoError(t, err)
	assert.Equal(t, "agent-new", agent.AgentID)
	assert.Equal(t, "agent_auto_registered", audit.Operation,
		"audit entry should be populated with auto-registration metadata")
	assert.Equal(t, "agent", audit.ResourceType)
}

func TestResolveOrCreateAgent_WithAuditFailureDupKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms := &mockAgentStore{
		getAgentErr:             storage.ErrNotFound,
		createAgentWithAuditErr: fmt.Errorf("unique constraint"),
		isDup:                   true,
	}
	svc := &Service{db: ms, logger: testLogger()}

	audit := &storage.MutationAuditEntry{}
	agent, err := svc.ResolveOrCreateAgent(ctx, uuid.Nil, "agent-dup", model.RoleAdmin, audit)
	require.NoError(t, err, "dup key via audit path should be treated as success")
	assert.Equal(t, "", agent.AgentID, "zero-value agent on dup key race")
}

// ---------------------------------------------------------------------------
// ResolveOrCreateAgent — additional role coverage
// ---------------------------------------------------------------------------

func TestResolveOrCreateAgent_ReaderRoleDenied(t *testing.T) {
	t.Parallel()
	ms := &mockAgentStore{getAgentErr: storage.ErrNotFound}
	svc := &Service{db: ms, logger: testLogger()}

	_, err := svc.ResolveOrCreateAgent(context.Background(), uuid.Nil, "agent-r", model.RoleReader, nil)
	assert.ErrorIs(t, err, ErrAgentNotFound)
}

func TestResolveOrCreateAgent_AgentRoleDenied(t *testing.T) {
	t.Parallel()
	ms := &mockAgentStore{getAgentErr: storage.ErrNotFound}
	svc := &Service{db: ms, logger: testLogger()}

	_, err := svc.ResolveOrCreateAgent(context.Background(), uuid.Nil, "agent-a", model.RoleAgent, nil)
	assert.ErrorIs(t, err, ErrAgentNotFound)
}

func TestResolveOrCreateAgent_ExistingAgentReturnsForAnyRole(t *testing.T) {
	t.Parallel()
	expected := model.Agent{AgentID: "existing", OrgID: uuid.Nil, Role: model.RoleAgent}
	ms := &mockAgentStore{getAgentAgent: expected}
	svc := &Service{db: ms, logger: testLogger()}

	agent, err := svc.ResolveOrCreateAgent(context.Background(), uuid.Nil, "existing", model.RoleReader, nil)
	require.NoError(t, err)
	assert.Equal(t, "existing", agent.AgentID)
}

func TestResolveOrCreateAgent_OrgOwnerCanAutoRegister(t *testing.T) {
	t.Parallel()
	ms := &mockAgentStore{
		getAgentErr:      storage.ErrNotFound,
		createAgentAgent: model.Agent{AgentID: "new-oo", Role: model.RoleAgent},
	}
	svc := &Service{db: ms, logger: testLogger()}

	agent, err := svc.ResolveOrCreateAgent(context.Background(), uuid.Nil, "new-oo", model.RoleOrgOwner, nil)
	require.NoError(t, err)
	assert.Equal(t, "new-oo", agent.AgentID)
}

func TestResolveOrCreateAgent_WithAuditNonDupError(t *testing.T) {
	t.Parallel()
	ms := &mockAgentStore{
		getAgentErr:             storage.ErrNotFound,
		createAgentWithAuditErr: fmt.Errorf("connection timeout"),
		isDup:                   false,
	}
	svc := &Service{db: ms, logger: testLogger()}

	_, err := svc.ResolveOrCreateAgent(context.Background(), uuid.Nil, "agent-fail", model.RoleAdmin, &storage.MutationAuditEntry{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auto-register agent")
}

// ---------------------------------------------------------------------------
// generateClaims — unit tests
// ---------------------------------------------------------------------------

func TestGenerateClaims_SkipsWhenClaimsExist(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: true}
	svc := newTestService(ms, nil, nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil, "some outcome")
	require.NoError(t, err)
	assert.Equal(t, 0, ms.insertClaimsCalls)
}

func TestGenerateClaims_HasClaimsCheckError(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaimsErr: fmt.Errorf("db error")}
	svc := newTestService(ms, nil, nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil, "some outcome")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "claims: check existing")
}

func TestGenerateClaims_RegexExtraction(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	svc := newTestService(ms, nil, nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil,
		"First claim about performance. Second claim about security. Third claim about reliability.")
	require.NoError(t, err)
	assert.Equal(t, 1, ms.insertClaimsCalls)
}

func TestGenerateClaims_InsertError(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false, insertClaimsErr: fmt.Errorf("insert failed")}
	svc := newTestService(ms, nil, nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil,
		"The system performance has degraded significantly under load. The database connection pool needs reconfiguration for production.")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "claims: insert")
}

func TestGenerateClaims_EmbedBatchError(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	svc := New(ms, &failingBatchEmbedder{dims: 3}, nil, testLogger(), nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil,
		"The system performance has degraded significantly under load. The database connection pool needs reconfiguration for production.")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "claims: embed batch")
}

// failingBatchEmbedder succeeds on Embed (probe) but fails on EmbedBatch.
type failingBatchEmbedder struct {
	dims int
}

func (f *failingBatchEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	v := make([]float32, f.dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (f *failingBatchEmbedder) EmbedBatch(_ context.Context, _ []string) ([]pgvector.Vector, error) {
	return nil, fmt.Errorf("batch embedding unavailable")
}

func (f *failingBatchEmbedder) Dimensions() int { return f.dims }

func TestGenerateClaims_LLMExtractor(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	svc := newTestService(ms, nil, nil)
	svc.SetClaimExtractor(&successfulClaimExtractor{})

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil, "outcome text")
	require.NoError(t, err)
	assert.Equal(t, 1, ms.insertClaimsCalls)
}

// successfulClaimExtractor returns fixed claims.
type successfulClaimExtractor struct{}

func (successfulClaimExtractor) ExtractClaims(_ context.Context, _ string) ([]conflicts.ExtractedClaim, error) {
	return []conflicts.ExtractedClaim{
		{Text: "LLM extracted claim one", Category: "finding"},
		{Text: "LLM extracted claim two", Category: "recommendation"},
	}, nil
}

func TestGenerateClaims_LLMExtractorFallsBackToRegex(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	svc := newTestService(ms, nil, nil)
	svc.SetClaimExtractor(&failingClaimExtractor{})

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil,
		"The system performance has degraded significantly under heavy load conditions. The database connection pooling is misconfigured for production workloads.")
	require.NoError(t, err)
	assert.Equal(t, 1, ms.insertClaimsCalls, "should fall back to regex when LLM fails")
}

// failingClaimExtractor always returns an error.
type failingClaimExtractor struct{}

func (failingClaimExtractor) ExtractClaims(_ context.Context, _ string) ([]conflicts.ExtractedClaim, error) {
	return nil, fmt.Errorf("LLM unavailable")
}

func TestGenerateClaims_DimensionMismatchFailsBatch(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	svc := New(ms, &wrongDimsBatchEmbedder{dims: 3, batchDims: 5}, nil, testLogger(), nil)

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil,
		"The system performance has degraded significantly under load. The database connection pool needs reconfiguration for production.")
	require.ErrorIs(t, err, ErrEmbeddingDimMismatch)
	assert.Zero(t, ms.insertClaimsCalls)
}

// wrongDimsBatchEmbedder returns correct dims on Embed (probe) but wrong dims on EmbedBatch.
type wrongDimsBatchEmbedder struct {
	dims      int
	batchDims int
}

func (w *wrongDimsBatchEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	v := make([]float32, w.dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (w *wrongDimsBatchEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs := make([]pgvector.Vector, len(texts))
	for i := range texts {
		v := make([]float32, w.batchDims)
		v[0] = 1.0
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (w *wrongDimsBatchEmbedder) Dimensions() int { return w.dims }

// ---------------------------------------------------------------------------
// BackfillClaims — unit tests
// ---------------------------------------------------------------------------

// backfillClaimsStore extends mockStore for BackfillClaims tests.
type backfillClaimsStore struct {
	mockStore
	findMissingClaims []storage.DecisionRef
	findMissingErr    error
}

func (m *backfillClaimsStore) FindDecisionIDsMissingClaims(_ context.Context, _ int, _ string) ([]storage.DecisionRef, error) {
	return m.findMissingClaims, m.findMissingErr
}

func newTestServiceWithBackfillStore(ms *backfillClaimsStore) *Service {
	return New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
}

func TestBackfillClaims_FindError(t *testing.T) {
	t.Parallel()
	ms := &backfillClaimsStore{findMissingErr: fmt.Errorf("query failed")}
	svc := newTestServiceWithBackfillStore(ms)

	_, err := svc.BackfillClaims(context.Background(), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backfill claims: find")
}

func TestBackfillClaims_NoMissingClaims(t *testing.T) {
	t.Parallel()
	ms := &backfillClaimsStore{findMissingClaims: nil}
	svc := newTestServiceWithBackfillStore(ms)

	count, err := svc.BackfillClaims(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestBackfillClaims_GetDecisionError(t *testing.T) {
	t.Parallel()
	ms := &backfillClaimsStore{
		findMissingClaims: []storage.DecisionRef{{ID: uuid.New(), OrgID: uuid.Nil}},
	}
	ms.decisionForScoErr = fmt.Errorf("decision not found")
	svc := newTestServiceWithBackfillStore(ms)

	count, err := svc.BackfillClaims(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "failed get should skip, not error")
}

func TestBackfillClaims_ContextCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ms := &backfillClaimsStore{
		findMissingClaims: []storage.DecisionRef{
			{ID: uuid.New(), OrgID: uuid.Nil},
			{ID: uuid.New(), OrgID: uuid.Nil},
		},
	}
	ms.decisionForScoring = model.Decision{Outcome: "some outcome"}
	ms.hasClaims = true
	svc := newTestServiceWithBackfillStore(ms)

	count, err := svc.BackfillClaims(ctx, 10)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, count)
}

func TestBackfillClaims_SuccessfulBackfill(t *testing.T) {
	t.Parallel()
	ms := &backfillClaimsStore{
		findMissingClaims: []storage.DecisionRef{{ID: uuid.New(), OrgID: uuid.Nil}},
	}
	ms.decisionForScoring = model.Decision{
		Outcome: "First claim sentence. Second claim sentence.",
	}
	ms.hasClaims = false
	svc := newTestServiceWithBackfillStore(ms)

	count, err := svc.BackfillClaims(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestBackfillClaims_GenerateClaimsError(t *testing.T) {
	t.Parallel()
	ms := &backfillClaimsStore{
		findMissingClaims: []storage.DecisionRef{{ID: uuid.New(), OrgID: uuid.Nil}},
	}
	ms.decisionForScoring = model.Decision{
		Outcome: "The system performance has degraded significantly under load. The database connection pool needs reconfiguration for production.",
	}
	ms.hasClaims = false
	ms.insertClaimsErr = fmt.Errorf("insert failed")
	svc := newTestServiceWithBackfillStore(ms)

	count, err := svc.BackfillClaims(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "generate error should skip, not propagate")
	assert.Equal(t, []uuid.UUID{ms.findMissingClaims[0].ID}, ms.markFailedCalls)
}

// ---------------------------------------------------------------------------
// RetryFailedClaimEmbeddings — additional edge cases
// ---------------------------------------------------------------------------

func TestRetryFailedClaimEmbeddings_MarkFailedAlsoErrors(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &mockStore{
		retriableFailures: []storage.ClaimRetryRef{{ID: decID, OrgID: uuid.Nil, Attempts: 1}},
		decisionForScoErr: fmt.Errorf("decision not found"),
		markFailedErr:     fmt.Errorf("mark failed too"),
	}
	svc := newTestService(ms, nil, nil)

	count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestRetryFailedClaimEmbeddings_ClearFailureError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &mockStore{
		retriableFailures:  []storage.ClaimRetryRef{{ID: decID, OrgID: uuid.Nil, Attempts: 1}},
		decisionForScoring: model.Decision{Outcome: "short"},
		hasClaims:          true,
		clearFailureErr:    fmt.Errorf("clear failed"),
	}
	scorer := &mockConflictScorer{}
	svc := newTestService(ms, nil, scorer)

	count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "clear failure error should not affect count")
	assert.Len(t, scorer.calls, 1, "conflict scorer should still be called")
}

func TestRetryFailedClaimEmbeddings_NoConflictScorer(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &mockStore{
		retriableFailures:  []storage.ClaimRetryRef{{ID: decID, OrgID: uuid.Nil, Attempts: 0}},
		decisionForScoring: model.Decision{Outcome: "short"},
		hasClaims:          true,
	}
	svc := newTestService(ms, nil, nil)

	count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestRetryFailedClaimEmbeddings_GenerateFailsMarksFailed(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &mockStore{
		retriableFailures: []storage.ClaimRetryRef{{ID: decID, OrgID: uuid.Nil, Attempts: 2}},
		decisionForScoring: model.Decision{
			Outcome: "The system performance has degraded significantly under load. The database connection pool needs reconfiguration for production.",
		},
		hasClaims:       false,
		insertClaimsErr: fmt.Errorf("insert failed"),
	}
	svc := newTestService(ms, nil, nil)

	count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.Len(t, ms.markFailedCalls, 1, "should mark failure on generate error")
	assert.Equal(t, decID, ms.markFailedCalls[0])
}

func TestRetryFailedClaimEmbeddings_MultipleRefsPartialSuccess(t *testing.T) {
	t.Parallel()
	dec1, dec2, dec3 := uuid.New(), uuid.New(), uuid.New()
	ms := &mockStore{
		retriableFailures: []storage.ClaimRetryRef{
			{ID: dec1, OrgID: uuid.Nil, Attempts: 0},
			{ID: dec2, OrgID: uuid.Nil, Attempts: 1},
			{ID: dec3, OrgID: uuid.Nil, Attempts: 0},
		},
		decisionForScoring: model.Decision{Outcome: "short"},
		hasClaims:          true,
	}
	svc := newTestService(ms, nil, nil)

	count, err := svc.RetryFailedClaimEmbeddings(context.Background(), 10, 5)
	require.NoError(t, err)
	assert.Equal(t, 3, count)
}

// ---------------------------------------------------------------------------
// backfillBatch — unit tests
// ---------------------------------------------------------------------------

// backfillBatchStore provides mock methods needed by backfillBatch.
type backfillBatchStore struct {
	mockStore
	findUnembedded    []storage.UnembeddedDecision
	findUnembeddedErr error
	backfillErr       error
	backfillCalls     int
}

func (m *backfillBatchStore) FindUnembeddedDecisions(_ context.Context, _ int) ([]storage.UnembeddedDecision, error) {
	return m.findUnembedded, m.findUnembeddedErr
}

func (m *backfillBatchStore) BackfillEmbedding(_ context.Context, _ uuid.UUID, _ uuid.UUID, _ pgvector.Vector) error {
	m.backfillCalls++
	return m.backfillErr
}

func (m *backfillBatchStore) FindDecisionsMissingOutcomeEmbedding(_ context.Context, _ int) ([]storage.UnembeddedDecision, error) {
	return m.findUnembedded, m.findUnembeddedErr
}

func (m *backfillBatchStore) BackfillOutcomeEmbedding(_ context.Context, _ uuid.UUID, _ uuid.UUID, _ pgvector.Vector) error {
	m.backfillCalls++
	return m.backfillErr
}

func TestBackfillEmbeddings_FindError(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{findUnembeddedErr: fmt.Errorf("db error")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "find")
}

func TestBackfillEmbeddings_NoneFound(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{findUnembedded: nil}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	count, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestBackfillEmbeddings_EmbedBatchError(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{
		findUnembedded: []storage.UnembeddedDecision{
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "test", Outcome: "outcome"},
		},
	}
	svc := New(ms, &failingBatchEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "embed batch")
}

func TestBackfillEmbeddings_WriteError(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{
		findUnembedded: []storage.UnembeddedDecision{
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "test", Outcome: "outcome"},
		},
		backfillErr: fmt.Errorf("write error"),
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	count, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "write errors should be skipped")
}

func TestBackfillEmbeddings_DimensionMismatchSkips(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{
		findUnembedded: []storage.UnembeddedDecision{
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "test", Outcome: "outcome"},
		},
	}
	svc := New(ms, &wrongDimsBatchEmbedder{dims: 3, batchDims: 5}, nil, testLogger(), nil)

	count, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestBackfillEmbeddings_Success(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{
		findUnembedded: []storage.UnembeddedDecision{
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "chose Go"},
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "sec", Outcome: "chose mTLS"},
		},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	count, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assert.Equal(t, 2, ms.backfillCalls)
}

func TestBackfillOutcomeEmbeddings_FindError(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{findUnembeddedErr: fmt.Errorf("outcome query error")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.BackfillOutcomeEmbeddings(context.Background(), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "find")
}

// ---------------------------------------------------------------------------
// Check — unit tests via mock store
// ---------------------------------------------------------------------------

type textLookup struct {
	orgID   uuid.UUID
	query   string
	filters model.QueryFilters
	limit   int
}

// checkStore extends mockStore for Check path coverage.
type checkStore struct {
	mockStore
	queryDecisions    []model.Decision
	queryDecisionsErr error
	queryTotal        int
	textLookups       []textLookup
	searchResults     []model.SearchResult
	searchErr         error
	conflicts         []model.DecisionConflict
	conflictsErr      error
	resolvedConflicts []model.ConflictResolution
	resolutionProject string
	resolvedConflErr  error
}

func (m *checkStore) QueryDecisions(_ context.Context, _ uuid.UUID, _ model.QueryRequest) ([]model.Decision, int, error) {
	return m.queryDecisions, m.queryTotal, m.queryDecisionsErr
}

func (m *checkStore) SearchDecisionsByText(_ context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	m.textLookups = append(m.textLookups, textLookup{orgID, query, filters, limit})
	return m.searchResults, m.searchErr
}

func (m *checkStore) ListConflicts(_ context.Context, _ uuid.UUID, filters storage.ConflictFilters, _, _ int) ([]model.DecisionConflict, error) {
	if m.conflictsErr != nil {
		return nil, m.conflictsErr
	}
	result := m.conflicts
	if filters.DecisionIDs != nil {
		ids := make(map[uuid.UUID]bool, len(filters.DecisionIDs))
		for _, id := range filters.DecisionIDs {
			ids[id] = true
		}
		var matched []model.DecisionConflict
		for _, c := range result {
			if ids[c.DecisionAID] || ids[c.DecisionBID] {
				matched = append(matched, c)
			}
		}
		result = matched
	}
	// Respect StatusIn filter to match production SQL behavior.
	if len(filters.StatusIn) > 0 {
		allowed := make(map[string]bool, len(filters.StatusIn))
		for _, s := range filters.StatusIn {
			allowed[s] = true
		}
		var filtered []model.DecisionConflict
		for _, c := range result {
			if allowed[c.Status] {
				filtered = append(filtered, c)
			}
		}
		result = filtered
	}
	// Respect Project filter to match production SQL behavior.
	if filters.Project != nil {
		var filtered []model.DecisionConflict
		for _, c := range result {
			if (c.ProjectA != nil && *c.ProjectA == *filters.Project) ||
				(c.ProjectB != nil && *c.ProjectB == *filters.Project) {
				filtered = append(filtered, c)
			}
		}
		result = filtered
	}
	return result, nil
}

func (m *checkStore) ListCheckResolutions(_ context.Context, _ uuid.UUID, scope storage.ResolutionScope, _ int) ([]model.ConflictResolution, error) {
	m.resolutionProject = scope.Project
	return m.resolvedConflicts, m.resolvedConflErr
}

func TestCheck_QueryError(t *testing.T) {
	t.Parallel()
	ms := &checkStore{queryDecisionsErr: fmt.Errorf("query failed")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "arch", Limit: 5})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check: query")
}

func TestCheck_DeclaredSettingLookup(t *testing.T) {
	t.Parallel()
	ms := &checkStore{queryDecisionsErr: fmt.Errorf("binding lookup failed"),
		searchResults: []model.SearchResult{{Decision: model.Decision{Outcome: "Test cache.ttl parsing."}, FullTextMatch: true}},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	input := CheckInput{Project: "inventory", Query: "cache.ttl"}
	_, err := svc.Check(t.Context(), uuid.Nil, input)
	require.ErrorContains(t, err, "binding lookup failed")
	assert.Empty(t, ms.textLookups, "do not substitute a prose mention for a failed lookup")

	input.Project = ""
	r, err := svc.Check(t.Context(), uuid.Nil, input)
	require.NoError(t, err)
	assert.Empty(t, r.DeclaredBindingKey)
	require.Len(t, r.Decisions, 1)

	ms.queryDecisionsErr = nil
	input.Project = "inventory"
	r, err = svc.Check(t.Context(), uuid.Nil, input)
	require.NoError(t, err)
	assert.Empty(t, r.DeclaredBindingKey)
	require.Len(t, r.Decisions, 1, "preserve prose search when no declaration exists")
}

func TestCheck_ConflictListError(t *testing.T) {
	t.Parallel()
	ms := &checkStore{
		queryDecisions: []model.Decision{{Outcome: "chose Go"}},
		queryTotal:     1,
		conflictsErr:   fmt.Errorf("conflicts db error"),
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "arch", Limit: 5})
	require.NoError(t, err, "conflict list error should be non-fatal")
	assert.True(t, resp.HasPrecedent)
	assert.Empty(t, resp.Conflicts)
	assert.True(t, resp.ConflictsUnavailable, "should signal that conflict data is degraded")
}

func TestCheck_FiltersResolvedConflicts(t *testing.T) {
	t.Parallel()
	ms := &checkStore{
		queryTotal: 0,
		conflicts: []model.DecisionConflict{
			{Status: "open"},
			{Status: "resolved"},
			{Status: "open"},
			{Status: "false_positive"},
		},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "arch", Limit: 5})
	require.NoError(t, err)
	assert.Len(t, resp.Conflicts, 2)
	for _, c := range resp.Conflicts {
		assert.NotEqual(t, "resolved", c.Status)
		assert.NotEqual(t, "false_positive", c.Status)
	}
}

func TestCheck_PriorResolutionsError(t *testing.T) {
	t.Parallel()
	ms := &checkStore{resolvedConflErr: fmt.Errorf("resolution lookup failed")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "arch", Limit: 5})
	require.NoError(t, err, "resolution error should be non-fatal")
	assert.Nil(t, resp.PriorResolutions)
	assert.True(t, resp.ConflictsUnavailable)
	assert.NotNil(t, resp.Decisions, "empty checks must return an array")
}

func TestCheck_PriorResolutionsSuccess(t *testing.T) {
	t.Parallel()
	ms := &checkStore{
		resolvedConflicts: []model.ConflictResolution{{DecisionType: "arch"}},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "arch", Limit: 5})
	require.NoError(t, err)
	assert.Len(t, resp.PriorResolutions, 1)
}

func TestCheck_NoDecisionTypeSkipsPriorResolutions(t *testing.T) {
	t.Parallel()
	ms := &checkStore{}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{DecisionType: "", Limit: 5})
	require.NoError(t, err)
	assert.Nil(t, resp.PriorResolutions)
}

func TestCheck_SearchPathFiltersLowRelevance(t *testing.T) {
	t.Parallel()
	ms := &checkStore{
		searchResults: []model.SearchResult{
			{Decision: model.Decision{Outcome: "high"}, SimilarityScore: 0.8},
			{Decision: model.Decision{Outcome: "low"}, SimilarityScore: 0.1},
			{Decision: model.Decision{Outcome: "borderline"}, SimilarityScore: 0.3},
		},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{Query: "some query", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, resp.Decisions, 2, "should filter below 0.3 similarity")
}

func TestCheck_SearchPathError(t *testing.T) {
	t.Parallel()
	ms := &checkStore{searchErr: fmt.Errorf("search failed")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.Check(context.Background(), uuid.Nil, CheckInput{Query: "some query", Limit: 10})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check: search")
}

func TestCheck_WithProjectAndAgentFilters(t *testing.T) {
	t.Parallel()
	ms := &checkStore{
		queryDecisions: []model.Decision{{Outcome: "filtered result"}},
		queryTotal:     1,
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		DecisionType: "arch", Project: "my-project", AgentID: "agent-1", Limit: 5,
	})
	require.NoError(t, err)
	assert.True(t, resp.HasPrecedent)
	assert.Equal(t, "my-project", ms.resolutionProject)
}

func TestCheck_ProjectFilterAppliesToConflicts(t *testing.T) {
	t.Parallel()
	myProject := "my-project"
	otherProject := "other-project"
	ms := &checkStore{
		conflicts: []model.DecisionConflict{
			{Status: "open", ProjectA: &myProject, ProjectB: &myProject},
			{Status: "open", ProjectA: &otherProject, ProjectB: &otherProject},
			{Status: "open", ProjectA: &myProject, ProjectB: &otherProject},
		},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		DecisionType: "arch", Project: "my-project", Limit: 10,
	})
	require.NoError(t, err)
	// Should only return conflicts where at least one side matches "my-project" (2 of 3).
	assert.Len(t, resp.Conflicts, 2)
	for _, c := range resp.Conflicts {
		assert.True(t,
			(c.ProjectA != nil && *c.ProjectA == "my-project") ||
				(c.ProjectB != nil && *c.ProjectB == "my-project"),
			"conflict should involve my-project")
	}
}

func TestCheck_NoProjectFilterReturnsAllConflicts(t *testing.T) {
	t.Parallel()
	projA := "project-a"
	projB := "project-b"
	ms := &checkStore{
		conflicts: []model.DecisionConflict{
			{Status: "open", ProjectA: &projA, ProjectB: &projA},
			{Status: "open", ProjectA: &projB, ProjectB: &projB},
		},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		DecisionType: "arch", Limit: 10,
	})
	require.NoError(t, err)
	assert.Len(t, resp.Conflicts, 2, "without project filter, all conflicts should be returned")
}

// ---------------------------------------------------------------------------
// hydrateAndReScore — unit tests via mock store
// ---------------------------------------------------------------------------

// hydrateStore adds vector result hydration to the check store.
type hydrateStore struct {
	checkStore
	decisions      map[uuid.UUID]model.Decision
	decisionsErr   error
	signals        map[uuid.UUID]model.OutcomeSignals
	signalsErr     error
	assessments    map[uuid.UUID]storage.DecisionFeedback
	assessmentsErr error
}

func (m *hydrateStore) GetDecisionsByIDs(_ context.Context, _ uuid.UUID, _ []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	return m.decisions, m.decisionsErr
}

func (m *hydrateStore) GetDecisionOutcomeSignalsBatch(_ context.Context, _ []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	return m.signals, m.signalsErr
}

func (m *hydrateStore) GetDecisionFeedbackBatch(_ context.Context, _ uuid.UUID, _ []uuid.UUID) (map[uuid.UUID]storage.DecisionFeedback, error) {
	return m.assessments, m.assessmentsErr
}

type mockSearcherForHydrate struct {
	results []search.Result
	err     error
	healthy error
}

func (m *mockSearcherForHydrate) Search(_ context.Context, _ uuid.UUID, _ []float32, _ model.QueryFilters, _ int) ([]search.Result, error) {
	return m.results, m.err
}

func (m *mockSearcherForHydrate) Healthy(_ context.Context) error { return m.healthy }

type mockEmbedder struct {
	dims int
}

func (m *mockEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	v := make([]float32, m.dims)
	for i := range v {
		v[i] = 0.1
	}
	return pgvector.NewVector(v), nil
}

func (m *mockEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs := make([]pgvector.Vector, len(texts))
	for i := range vecs {
		v := make([]float32, m.dims)
		for j := range v {
			v[j] = 0.1
		}
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (m *mockEmbedder) Dimensions() int { return m.dims }

func TestHydrateAndReScore_GetDecisionsError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &hydrateStore{decisionsErr: fmt.Errorf("decisions lookup failed")}
	srch := &mockSearcherForHydrate{
		results: []search.Result{{DecisionID: decID, Score: 0.9}},
	}
	svc := New(ms, &mockEmbedder{dims: 3}, srch, testLogger(), nil)

	_, err := svc.Search(context.Background(), uuid.Nil, "test", true, model.QueryFilters{}, 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hydrate decisions")
}

func TestHydrateAndReScore_OutcomeSignalsError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &hydrateStore{
		decisions:  map[uuid.UUID]model.Decision{decID: {ID: decID, Outcome: "test"}},
		signalsErr: fmt.Errorf("signals lookup failed"),
	}
	srch := &mockSearcherForHydrate{
		results: []search.Result{{DecisionID: decID, Score: 0.9}},
	}
	svc := New(ms, &mockEmbedder{dims: 3}, srch, testLogger(), nil)

	_, err := svc.Search(context.Background(), uuid.Nil, "test", true, model.QueryFilters{}, 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outcome signals")
}

func TestHydrateAndReScore_AssessmentErrorNonFatal(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &hydrateStore{
		decisions:      map[uuid.UUID]model.Decision{decID: {ID: decID, Outcome: "test"}},
		signals:        map[uuid.UUID]model.OutcomeSignals{decID: {PrecedentCitationCount: 3}},
		assessmentsErr: fmt.Errorf("assessments unavailable"),
	}
	srch := &mockSearcherForHydrate{
		results: []search.Result{{DecisionID: decID, Score: 0.9}},
	}
	svc := New(ms, &mockEmbedder{dims: 3}, srch, testLogger(), nil)

	results, err := svc.Search(context.Background(), uuid.Nil, "test", true, model.QueryFilters{}, 10)
	require.NoError(t, err, "assessment error should be non-fatal")
	require.Len(t, results, 1)
	row := compact.SearchResult(results[0])
	assert.Equal(t, true, row["assessment_unavailable"])
	assert.Contains(t, row["context_note"], "unavailable")
	assert.NotContains(t, row["context_note"], "Cited")
}

func TestHydrateAndReScore_WithSignalsAndAssessments(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	prior, current := float32(1), float32(2.0/3)
	velHours := float64(48.0)
	ms := &hydrateStore{
		decisions: map[uuid.UUID]model.Decision{decID: {ID: decID, Outcome: "test", OutcomeScore: &prior}},
		signals: map[uuid.UUID]model.OutcomeSignals{
			decID: {
				SupersessionVelocityHours: &velHours,
				PrecedentCitationCount:    3,
				AgreementCount:            5,
				ConflictCount:             1,
			},
		},
		assessments: map[uuid.UUID]storage.DecisionFeedback{
			decID: {AssessmentSummary: model.AssessmentSummary{Total: 3, Correct: 2, Incorrect: 1}, StoredScore: &current},
		},
	}
	srch := &mockSearcherForHydrate{
		results: []search.Result{{DecisionID: decID, Score: 0.9}},
	}
	svc := New(ms, &mockEmbedder{dims: 3}, srch, testLogger(), nil)

	results, err := svc.Search(context.Background(), uuid.Nil, "test", true, model.QueryFilters{}, 10)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, decID, results[0].Decision.ID)
	assert.Equal(t, &current, results[0].Decision.OutcomeScore)
	assert.Equal(t, 1, results[0].Decision.AssessmentSummary.Incorrect)
}

// ---------------------------------------------------------------------------
// ConsensusScoresBatch — additional edge cases
// ---------------------------------------------------------------------------

func TestConsensusScoresBatch_FindSimilarError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	makeEmb := func(v []float32) [2]pgvector.Vector {
		return [2]pgvector.Vector{pgvector.NewVector(v), pgvector.NewVector(v)}
	}
	ms := &mockStore{
		conflictCounts: map[uuid.UUID]int{decID: 1},
		embeddings:     map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
	}
	srch := &mockSearcher{findErr: fmt.Errorf("qdrant down")}
	svc := newTestService(ms, srch, nil)

	result, err := pageCounts(t, svc, uuid.Nil, []model.Decision{{ID: decID, AgentID: "author"}})
	require.NoError(t, err)
	assert.Equal(t, 0, result[decID][0], "agreement should be 0 on qdrant error")
	assert.Equal(t, 1, result[decID][1])
}

func TestConsensusScoresBatch_EmbeddingsError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	ms := &mockStore{
		conflictCounts: map[uuid.UUID]int{decID: 2},
		embeddingsErr:  fmt.Errorf("embeddings unavailable"),
	}
	srch := &mockSearcher{}
	svc := newTestService(ms, srch, nil)

	result, err := pageCounts(t, svc, uuid.Nil, []model.Decision{{ID: decID, AgentID: "author"}})
	require.NoError(t, err)
	assert.Equal(t, 0, result[decID][0])
	assert.Equal(t, 2, result[decID][1])
}

func TestConsensusScoresBatch_NeighborEmbeddingsError(t *testing.T) {
	t.Parallel()
	decID := uuid.New()
	neighborID := uuid.New()
	makeEmb := func(v []float32) [2]pgvector.Vector {
		return [2]pgvector.Vector{pgvector.NewVector(v), pgvector.NewVector(v)}
	}
	ms := &mockStore{
		conflictCounts: map[uuid.UUID]int{decID: 3},
		embeddings:     map[uuid.UUID][2]pgvector.Vector{decID: makeEmb([]float32{1, 0, 0})},
		neighborsErr:   fmt.Errorf("neighbor fetch failed"),
	}
	srch := &mockSearcher{findResults: []search.Result{{DecisionID: neighborID, Score: 0.9}}}
	svc := newTestService(ms, srch, nil)

	result, err := pageCounts(t, svc, uuid.Nil, []model.Decision{{ID: decID, AgentID: "author"}})
	require.NoError(t, err)
	assert.Equal(t, [2]int{0, 3}, result[decID])
	assert.Equal(t, [][]uuid.UUID{{neighborID}}, ms.neighborBatches)
}

func TestConsensusScores_EmbeddingsFetchError(t *testing.T) {
	t.Parallel()
	ms := &mockStore{conflictCount: 1, embeddingsErr: fmt.Errorf("unavailable")}
	svc := newTestService(ms, &mockSearcher{}, nil)

	page := []model.Decision{model.Decision{ID: uuid.New()}}
	err := svc.EnrichScopedConsensus(t.Context(), uuid.Nil, page, nil)
	agreement, conflicts := page[0].AgreementCount, page[0].ConflictCount
	require.NoError(t, err)
	assert.Equal(t, 0, agreement)
	assert.Equal(t, 1, conflicts)
}

// ---------------------------------------------------------------------------
// AdjudicateConflictWithTrace — mock tests
// ---------------------------------------------------------------------------

// adjudicateStore extends mockStore for AdjudicateConflictWithTrace.
type adjudicateStore struct {
	mockStore
	traceRun      model.AgentRun
	traceDecision model.Decision
	traceErr      error
	notifyErr     error
}

func (m *adjudicateStore) CreateTraceAndAdjudicateConflictTx(_ context.Context, _ storage.CreateTraceParams, _ storage.AdjudicateConflictInTraceParams) (model.AgentRun, model.Decision, error) {
	return m.traceRun, m.traceDecision, m.traceErr
}

func (m *adjudicateStore) Notify(_ context.Context, _, _ string) error {
	return m.notifyErr
}

func TestAdjudicateConflictWithTrace_Success(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &adjudicateStore{
		traceRun:      model.AgentRun{ID: runID},
		traceDecision: model.Decision{ID: decID, Outcome: "adjudication outcome"},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.AdjudicateConflictWithTrace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "adj", Decision: model.TraceDecision{
			DecisionType: "adjudication", Outcome: "chose A", Confidence: 0.9,
		},
	}, storage.AdjudicateConflictInTraceParams{ConflictID: uuid.New(), ResolvedBy: "adj"})
	require.NoError(t, err)
	assert.Equal(t, runID, result.RunID)
	assert.Equal(t, decID, result.DecisionID)
}

func TestAdjudicateConflictWithTrace_TxError(t *testing.T) {
	t.Parallel()
	ms := &adjudicateStore{traceErr: fmt.Errorf("serialization failure")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.AdjudicateConflictWithTrace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "adj", Decision: model.TraceDecision{
			DecisionType: "adjudication", Outcome: "chose A", Confidence: 0.9,
		},
	}, storage.AdjudicateConflictInTraceParams{ConflictID: uuid.New(), ResolvedBy: "adj"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace+adjudicate")
}

// ---------------------------------------------------------------------------
// postTraceAsync — Trace with mock store for coverage
// ---------------------------------------------------------------------------

// traceStore extends mockStore for Trace tests.
type traceStore struct {
	mockStore
	traceRun      model.AgentRun
	traceDecision model.Decision
	traceErr      error
	notifyErr     error
}

func (m *traceStore) CreateTraceTx(_ context.Context, _ storage.CreateTraceParams) (model.AgentRun, model.Decision, error) {
	return m.traceRun, m.traceDecision, m.traceErr
}

func (m *traceStore) Notify(_ context.Context, _, _ string) error {
	return m.notifyErr
}

func TestTrace_PostTraceAsync_NotifyError(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: runID},
		traceDecision: model.Decision{ID: decID, Outcome: "test"},
		notifyErr:     fmt.Errorf("pg_notify failed"),
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.NoError(t, err, "notify error should be non-fatal")
	assert.Equal(t, decID, result.DecisionID)
}

func TestTrace_PostTraceAsync_WithEmbeddingAndScorer(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	emb := pgvector.NewVector([]float32{1, 0, 0})
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: runID},
		traceDecision: model.Decision{ID: decID, Outcome: "test", Embedding: &emb},
	}
	ms.hasClaims = true
	scorer := &mockConflictScorer{}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), scorer)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, decID, result.DecisionID)
	// Allow goroutines to run.
	time.Sleep(200 * time.Millisecond)
}

func TestTrace_PostTraceAsync_NoEmbeddingWithScorer(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: runID},
		traceDecision: model.Decision{ID: decID, Outcome: "test", Embedding: nil},
	}
	scorer := &mockConflictScorer{}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), scorer)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, decID, result.DecisionID)
	time.Sleep(200 * time.Millisecond)
}

func TestTrace_TxError(t *testing.T) {
	t.Parallel()
	ms := &traceStore{traceErr: fmt.Errorf("serialization failure")}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace:")
}

// ---------------------------------------------------------------------------
// prepareTrace — edge cases
// ---------------------------------------------------------------------------

func TestPrepareTrace_CompletenessRejectSkipsEmbedding(t *testing.T) {
	t.Parallel()
	embedder := &countingEmbedder{dims: 3}
	svc := New(&traceStore{}, embedder, nil, testLogger(), nil)
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode:      quality.GateModeReject,
		Threshold: 0.30,
	})

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent",
		Decision: model.TraceDecision{
			DecisionType: "code_review",
			Outcome:      "short",
			Confidence:   0.5,
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCompletenessBelowThreshold)
	assert.Equal(t, int64(0), embedder.calls.Load(), "reject mode should gate before embedding work")
}

func TestPrepareTrace_CustomTypeStillSubjectToGlobalGate(t *testing.T) {
	t.Parallel()
	ms := &traceStore{}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode:      quality.GateModeReject,
		Threshold: 0.30,
	})

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent",
		Decision: model.TraceDecision{
			DecisionType: "code_reveiw", // Levenshtein typo for code_review.
			Outcome:      "short",
			Confidence:   0.5,
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCompletenessBelowThreshold)

}

func TestPrepareTrace_CompletenessRejectWritesAudit(t *testing.T) {
	t.Parallel()
	ms := &traceStore{}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode:      quality.GateModeReject,
		Threshold: 0.30,
	})
	orgID := uuid.New()
	apiKeyID := uuid.New()

	_, err := svc.Trace(context.Background(), orgID, TraceInput{
		AgentID:  "test-agent",
		APIKeyID: &apiKeyID,
		AuditMeta: &ctxutil.AuditMeta{
			RequestID:    "req-rejected",
			OrgID:        orgID,
			ActorAgentID: "caller-agent",
			ActorRole:    "agent",
			HTTPMethod:   "MCP",
			Endpoint:     "akashi_trace",
		},
		Decision: model.TraceDecision{
			DecisionType: "code_review",
			Outcome:      "short",
			Confidence:   0.5,
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCompletenessBelowThreshold)
	require.Len(t, ms.insertAuditCalls, 1, "rejected traces need a durable audit row")

	audit := ms.insertAuditCalls[0]
	assert.Equal(t, "req-rejected", audit.RequestID)
	assert.Equal(t, orgID, audit.OrgID)
	assert.Equal(t, "caller-agent", audit.ActorAgentID)
	assert.Equal(t, "trace_decision_rejected", audit.Operation)
	assert.Equal(t, "decision_trace", audit.ResourceType)
	assert.Equal(t, "code_review", audit.Metadata["decision_type"])
	assert.InDelta(t, 0.30, audit.Metadata["required_min"], 0.0001)

	after, ok := audit.AfterData.(map[string]any)
	require.True(t, ok, "after_data should capture the rejected trace summary")
	assert.Equal(t, "rejected", after["status"])
	assert.Equal(t, "short", after["outcome"])
	assert.Equal(t, &apiKeyID, after["api_key_id"])
}

func TestPrepareTrace_EvidenceEmbeddingDimMismatch(t *testing.T) {
	t.Parallel()
	ms := &traceStore{}
	// nthCallWrongDimsEmbedder returns correct dims on the first two Embed calls
	// (decision + outcome) but wrong dims on subsequent calls (evidence).
	svc := New(ms, &nthCallWrongDimsEmbedder{dims: 3, wrongDims: 5, wrongAfter: 2}, nil, testLogger(), nil)

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
			Evidence: []model.TraceEvidence{{SourceType: "document", Content: "evidence text"}},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "evidence")
	assert.Contains(t, err.Error(), "embedding dimension mismatch")
}

// nthCallWrongDimsEmbedder returns correct dims for the first N Embed calls,
// then returns wrong dims for subsequent calls. This allows testing the evidence
// embedding dim mismatch path without triggering the decision embedding check first.
type nthCallWrongDimsEmbedder struct {
	dims       int
	wrongDims  int
	wrongAfter int
	callCount  int
	mu         sync.Mutex
}

func (n *nthCallWrongDimsEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	n.mu.Lock()
	n.callCount++
	count := n.callCount
	n.mu.Unlock()

	dims := n.dims
	if count > n.wrongAfter {
		dims = n.wrongDims
	}
	v := make([]float32, dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (n *nthCallWrongDimsEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs := make([]pgvector.Vector, len(texts))
	for i := range texts {
		v := make([]float32, n.wrongDims)
		v[0] = 1.0
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (n *nthCallWrongDimsEmbedder) Dimensions() int { return n.dims }

func TestPrepareTrace_WithAuditMeta(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
		AuditMeta: &ctxutil.AuditMeta{
			RequestID: "req-123", OrgID: uuid.Nil, ActorAgentID: "test-agent",
			ActorRole: "admin", HTTPMethod: "POST", Endpoint: "/v1/trace",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, decID, result.DecisionID)
}

func TestPrepareTrace_WithTraceID(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	traceID := "my-trace-id"
	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", TraceID: &traceID, Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, decID, result.DecisionID)
}

func TestPrepareTrace_DecisionEmbeddingDimMismatch(t *testing.T) {
	t.Parallel()
	ms := &traceStore{}
	svc := New(ms, &wrongDimsSingleEmbedder{reportedDims: 3, actualDims: 5}, nil, testLogger(), nil)

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "embedding dimension mismatch")
}

// wrongDimsSingleEmbedder returns vectors of actualDims but reports reportedDims.
type wrongDimsSingleEmbedder struct {
	reportedDims int
	actualDims   int
}

func (w *wrongDimsSingleEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	v := make([]float32, w.actualDims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (w *wrongDimsSingleEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs := make([]pgvector.Vector, len(texts))
	for i := range texts {
		v := make([]float32, w.actualDims)
		v[0] = 1.0
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (w *wrongDimsSingleEmbedder) Dimensions() int { return w.reportedDims }

func TestTraceSkipsUnconfiguredEmbedding(t *testing.T) {
	for _, provider := range []embedding.Provider{embedding.NewNoopProvider(3), nil, &failingSingleEmbedder{dims: 3}} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		svc := New(&traceStore{}, provider, nil, logger, nil)
		params, _, err := svc.prepareTrace(t.Context(), uuid.Nil, TraceInput{AgentID: "owner", Decision: model.TraceDecision{DecisionType: "policy", Outcome: "Archive receipts", Confidence: 0.8}})
		require.NoError(t, err)
		assert.Nil(t, params.Decision.Embedding)
		assert.Nil(t, params.Decision.OutcomeEmbedding)
		if _, fails := provider.(*failingSingleEmbedder); fails {
			assert.Contains(t, logs.String(), "embedding unavailable")
		} else {
			assert.Empty(t, logs.String())
		}
	}
}

func TestPrepareTrace_EmbeddingFailureWarnsButContinues(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	svc := New(ms, &failingSingleEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
		},
	})
	require.NoError(t, err, "embedding failure should warn but not error")
	assert.Equal(t, decID, result.DecisionID)
}

// failingSingleEmbedder fails on all Embed calls.
type failingSingleEmbedder struct {
	dims int
}

func (f *failingSingleEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	return pgvector.Vector{}, fmt.Errorf("embedding unavailable")
}

func (f *failingSingleEmbedder) EmbedBatch(_ context.Context, _ []string) ([]pgvector.Vector, error) {
	return nil, fmt.Errorf("embedding unavailable")
}

func (f *failingSingleEmbedder) Dimensions() int { return f.dims }

func TestPrepareTrace_EvidenceEmptyContentSkipsEmbedding(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
			Evidence: []model.TraceEvidence{{SourceType: "document", Content: ""}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, result.EventCount, "1 decision + 1 evidence")
}

func TestPrepareTrace_EvidenceEmbeddingFailureWarns(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	// Use an embedder that succeeds on the first two calls (decision + outcome)
	// but fails on evidence. failingSingleEmbedder fails all calls, so decision
	// embedding will also fail — but that's non-fatal.
	svc := New(ms, &failingSingleEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
			Evidence: []model.TraceEvidence{{SourceType: "document", Content: "some content"}},
		},
	})
	// Both decision and evidence embedding fail, but both are non-fatal.
	require.NoError(t, err)
	assert.Equal(t, decID, result.DecisionID)
}

func TestTrace_WithAlternatives(t *testing.T) {
	t.Parallel()
	runID, decID := uuid.New(), uuid.New()
	ms := &traceStore{
		traceRun: model.AgentRun{ID: runID}, traceDecision: model.Decision{ID: decID},
	}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)

	result, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "test-agent", Decision: model.TraceDecision{
			DecisionType: "test", Outcome: "test", Confidence: 0.5,
			Alternatives: []model.TraceAlternative{
				{Label: "A"},
				{Label: "B"},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 3, result.EventCount, "1 decision + 2 alternatives")
}

// GenerateClaims exposes generateClaims for testing from within the package.
func (s *Service) GenerateClaims(ctx context.Context, decisionID, orgID uuid.UUID, outcome string) error {
	_, err := s.generateClaims(ctx, decisionID, orgID, outcome)
	return err
}

// ---------------------------------------------------------------------------
// bootstrapMetadata tests
// ---------------------------------------------------------------------------

func TestBootstrapMetadata_NilAgentContext(t *testing.T) {
	input := &TraceInput{AgentContext: nil}
	bootstrapMetadata(input)
	assert.Nil(t, input.Metadata, "nil context should not create metadata")
}

func TestBootstrapMetadata_SessionID(t *testing.T) {
	sid := uuid.New()
	input := &TraceInput{SessionID: &sid}
	bootstrapMetadata(input)
	require.NotNil(t, input.Metadata)
	assert.Equal(t, sid.String(), input.Metadata["session_id"])
}

func TestBootstrapMetadata_ExtractsToolAndModel(t *testing.T) {
	input := &TraceInput{
		AgentContext: map[string]any{
			"server": map[string]any{"tool": "claude-code"},
			"client": map[string]any{"model": "claude-opus-4-6"},
		},
	}
	bootstrapMetadata(input)
	require.NotNil(t, input.Metadata)
	assert.Equal(t, "claude-code", input.Metadata["tool"])
	assert.Equal(t, "claude-opus-4-6", input.Metadata["model"])
}

func TestBootstrapMetadata_DoesNotOverwriteExisting(t *testing.T) {
	input := &TraceInput{
		Metadata: map[string]any{"tool": "user-supplied"},
		AgentContext: map[string]any{
			"server": map[string]any{"tool": "server-derived"},
		},
	}
	bootstrapMetadata(input)
	assert.Equal(t, "user-supplied", input.Metadata["tool"], "agent-supplied metadata must not be overwritten")
}

func TestBootstrapMetadata_MissingNestedKeys(t *testing.T) {
	// server exists but has no "tool" key; client is missing entirely.
	input := &TraceInput{
		AgentContext: map[string]any{
			"server": map[string]any{"version": "1.0"},
		},
	}
	bootstrapMetadata(input)
	assert.Nil(t, input.Metadata, "no extractable fields should not create metadata")
}

func TestBootstrapMetadata_WrongTypeNested(t *testing.T) {
	// server is a string instead of map[string]any — should not panic.
	input := &TraceInput{
		AgentContext: map[string]any{
			"server": "not-a-map",
			"client": 42,
		},
	}
	bootstrapMetadata(input)
	assert.Nil(t, input.Metadata, "wrong type should silently skip")
}

func TestSearch_StaleVectorResultsFallBackToText(t *testing.T) {
	t.Parallel()
	current := model.Decision{ID: uuid.New(), Outcome: "use current settings"}
	store := &hydrateStore{
		decisions:  map[uuid.UUID]model.Decision{},
		signalsErr: fmt.Errorf("should not enrich missing decisions"),
		checkStore: checkStore{searchResults: []model.SearchResult{{Decision: current, SimilarityScore: 0.9}}},
	}
	index := &mockSearcherForHydrate{
		results: []search.Result{{DecisionID: uuid.New(), Score: 0.99}},
	}
	svc := New(store, &mockEmbedder{dims: 3}, index, testLogger(), nil)
	got, err := svc.Search(context.Background(), uuid.Nil, "settings", true, model.QueryFilters{}, 10)
	require.NoError(t, err)
	assert.Equal(t, store.searchResults, got)
}

func TestCheck_RetryFullTextAfterWeakVectors(t *testing.T) {
	t.Parallel()
	orgID := uuid.New()
	input := CheckInput{Query: "Redis sessions", DecisionType: "architecture", AgentID: "author", Project: "checkout", Limit: 3}
	wantLookup := textLookup{orgID, input.Query, model.QueryFilters{
		DecisionType: &input.DecisionType, AgentIDs: []string{input.AgentID}, Project: &input.Project,
	}, 20}
	// Even a perfect vector match falls below 0.3 after the recency adjustment.
	old := model.Decision{
		ID: uuid.New(), ValidFrom: time.Now().Add(-100 * 24 * time.Hour),
		AgentID: input.AgentID, Project: &input.Project, DecisionType: input.DecisionType,
	}
	recent := old
	recent.ID, recent.ValidFrom = uuid.New(), time.Now()
	weak := []search.Result{{DecisionID: old.ID, Score: 1}}
	exact := model.SearchResult{Decision: old, FullTextMatch: true, SimilarityScore: 0.01}
	loose := model.SearchResult{Decision: recent, SimilarityScore: 0.9}
	lookupErr := errors.New("text search unavailable")
	for _, tc := range []struct {
		name     string
		vectors  []search.Result
		text     model.SearchResult
		err      error
		want     uuid.UUID
		skipText bool
	}{
		{name: "recover literal match", vectors: weak, text: exact, want: old.ID},
		{name: "exclude loose substring on retry", vectors: weak, text: loose},
		{name: "propagate retry failure", vectors: weak, err: lookupErr},
		{name: "accepted vector skips retry", vectors: []search.Result{{DecisionID: recent.ID, Score: 1}}, skipText: true, want: recent.ID},
		{name: "weak text fallback runs once", text: model.SearchResult{Decision: old, SimilarityScore: 0.1}},
		{name: "ordinary text fallback retains substring behavior", text: loose, want: recent.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &hydrateStore{
				decisions:  map[uuid.UUID]model.Decision{old.ID: old, recent.ID: recent},
				checkStore: checkStore{searchResults: []model.SearchResult{tc.text}, searchErr: tc.err},
			}
			index := &mockSearcherForHydrate{results: tc.vectors}
			svc := New(store, &mockEmbedder{dims: 3}, index, testLogger(), nil)
			got, err := svc.Check(t.Context(), orgID, input)
			if tc.skipText {
				assert.Empty(t, store.textLookups)
			} else {
				assert.Equal(t, []textLookup{wantLookup}, store.textLookups)
			}
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want != uuid.Nil, got.HasPrecedent)
			if tc.want == uuid.Nil {
				assert.Empty(t, got.Decisions)
				return
			}
			require.Len(t, got.Decisions, 1)
			assert.Equal(t, tc.want, got.Decisions[0].ID)
		})
	}
}

func TestEnrichCheckUnavailableHistory(t *testing.T) {
	id := uuid.New()
	for _, name := range []string{"counts", "fate", "missing row", "assessment", "complete"} {
		t.Run(name, func(t *testing.T) {
			db := &checkWinnerStore{}
			db.signals = map[uuid.UUID]model.OutcomeSignals{id: {ConflictCount: 1, ConflictFate: model.ConflictFate{Lost: 1}}}
			var grants map[string]bool
			switch name {
			case "counts":
				grants = map[string]bool{"owner": true}
				db.historyErr = errors.New("counts")
			case "fate":
				db.signalsErr = errors.New("fate")
			case "missing row":
				db.signals = nil
			case "assessment":
				db.assessmentsErr = errors.New("assessment")
			}
			svc := newTestService(db, nil, nil)
			stale := 24.0
			r := model.CheckResponse{Decisions: []model.Decision{{
				ID: id, AgentID: "owner", AgreementCount: 3, ConflictCount: 9,
				PrecedentCitationCount: 8, SupersessionVelocityHours: &stale,
				ConflictFate: model.ConflictFate{Won: 2}, ConsensusWeight: model.ComputeConsensusWeight(3, 9),
			}}}
			svc.EnrichCheck(t.Context(), uuid.Nil, &r, grants)
			d := r.Decisions[0]
			assert.Zero(t, d.AgreementCount)
			assert.Nil(t, d.ConsensusWeight)
			assert.Zero(t, d.PrecedentCitationCount)
			assert.Nil(t, d.SupersessionVelocityHours)
			if r.ConflictsUnavailable {
				assert.True(t, d.ConflictCitationBlocked)
				assert.Zero(t, d.ConflictFate)
				assert.Zero(t, d.ConflictCount)
				assert.NotContains(t, compact.CheckResult(r, true), "precedent_ref_hint")
			}
			assert.Equal(t, name != "complete" && name != "assessment", r.ConflictsUnavailable)
			assert.Equal(t, name == "assessment", r.PrecedentSignalsUnavailable)
			if name == "complete" {
				assert.Equal(t, 1, r.Decisions[0].ConflictFate.Lost)
				assert.Equal(t, 1, r.Decisions[0].ConflictCount)
			}
		})
	}
}

type checkWinnerStore struct {
	hydrateStore

	outcomes, scoped [][]uuid.UUID
	visible          map[uuid.UUID]storage.ConflictSignals
	historyErr       error
}

func (m *checkWinnerStore) GetConflictSignalsBatchScoped(_ context.Context, ids []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	m.scoped = append(m.scoped, ids)
	return m.visible, m.historyErr
}

func (m *checkWinnerStore) GetDecisionOutcomeSignalsBatch(_ context.Context, ids []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	m.outcomes = append(m.outcomes, ids)
	return m.signals, m.signalsErr
}

func TestEnrichCheckHistoryOnly(t *testing.T) {
	winner := uuid.New()
	db := &checkWinnerStore{}
	db.visible = map[uuid.UUID]storage.ConflictSignals{winner: {Fate: model.ConflictFate{Won: 1}}}
	db.assessments = map[uuid.UUID]storage.DecisionFeedback{
		winner: {AssessmentSummary: model.AssessmentSummary{Total: 2, Correct: 1, Incorrect: 1}},
	}
	svc := newTestService(db, nil, nil)
	resp := model.CheckResponse{PriorResolutions: []model.ConflictResolution{{WinningDecisionID: winner}}}
	svc.EnrichCheck(t.Context(), uuid.Nil, &resp, nil)
	assert.Contains(t, resp.PriorResolutions[0].WinnerWarning, "mixed")
	assert.False(t, resp.PrecedentSignalsUnavailable)
	assert.False(t, resp.ConflictsUnavailable)
	assert.Empty(t, db.outcomes)
	assert.Equal(t, [][]uuid.UUID{{winner}}, db.scoped)
	db.assessmentsErr = errors.New("unavailable")
	svc.EnrichCheck(t.Context(), uuid.Nil, &resp, nil)
	assert.Contains(t, resp.PriorResolutions[0].WinnerWarning, "unavailable")
	assert.True(t, resp.PrecedentSignalsUnavailable)
	db.assessmentsErr = nil
	db.historyErr = errors.New("missing history")
	svc.EnrichCheck(t.Context(), uuid.Nil, &resp, nil)
	assert.True(t, resp.ConflictsUnavailable)
	assert.Contains(t, resp.PriorResolutions[0].WinnerWarning, "Conflict history unavailable")
	assert.Contains(t, resp.PriorResolutions[0].WinnerWarning, "mixed")
}

func TestEnrichCheckSharedWinnerBatch(t *testing.T) {
	onPage, offPage := uuid.New(), uuid.New()
	won := model.ConflictFate{Won: 1}
	for _, tc := range []struct {
		name    string
		grants  map[string]bool
		history bool
	}{
		{"decisions only", nil, false},
		{"past winners", nil, true},
		{"restricted", map[string]bool{"owner": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &checkWinnerStore{}
			db.signals = map[uuid.UUID]model.OutcomeSignals{onPage: {ConflictCount: 2, ConflictFate: won}, offPage: {ConflictCount: 1, ConflictFate: won}}
			if tc.grants != nil {
				db.signals = map[uuid.UUID]model.OutcomeSignals{onPage: {}}
				db.visible = map[uuid.UUID]storage.ConflictSignals{onPage: {Open: 2, Fate: won}, offPage: {Open: 1, Fate: won}}
			}
			resp := model.CheckResponse{Decisions: []model.Decision{{ID: onPage, AgentID: "owner"}}}
			if tc.history {
				resp.PriorResolutions = []model.ConflictResolution{
					{WinningDecisionID: offPage}, {WinningDecisionID: onPage}, {WinningDecisionID: offPage},
				}
			}
			newTestService(db, nil, nil).EnrichCheck(t.Context(), uuid.Nil, &resp, tc.grants)

			wantIDs := []uuid.UUID{onPage}
			if tc.history && tc.grants == nil {
				wantIDs = append(wantIDs, offPage)
			}
			assert.Equal(t, [][]uuid.UUID{wantIDs}, db.outcomes)
			if tc.grants == nil {
				assert.Empty(t, db.scoped)
			} else {
				assert.Equal(t, [][]uuid.UUID{{onPage, offPage}}, db.scoped)
			}
			assert.False(t, resp.ConflictsUnavailable)
			assert.Equal(t, 2, resp.Decisions[0].ConflictCount)
			for _, r := range resp.PriorResolutions {
				assert.Contains(t, r.WinnerWarning, "open conflict")
			}
		})
	}
}

func TestEnrichCheckMissingWinner(t *testing.T) {
	onPage, offPage := uuid.New(), uuid.New()
	for _, grants := range []map[string]bool{nil, {"owner": true}} {
		db := &checkWinnerStore{}
		db.signals = map[uuid.UUID]model.OutcomeSignals{onPage: {}}
		svc := newTestService(db, nil, nil)
		for _, partial := range []bool{false, true} {
			if partial {
				db.signals[offPage] = model.OutcomeSignals{}
				db.visible = map[uuid.UUID]storage.ConflictSignals{offPage: {}}
			}
			resp := model.CheckResponse{
				Decisions:        []model.Decision{{ID: onPage, AgentID: "owner", Outcome: "relevant"}},
				PriorResolutions: []model.ConflictResolution{{WinningDecisionID: offPage}},
			}
			svc.EnrichCheck(t.Context(), uuid.Nil, &resp, grants)
			assert.True(t, resp.ConflictsUnavailable)
			assert.Contains(t, resp.PriorResolutions[0].WinnerWarning, "unavailable")
			assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint")
		}
	}
}

type unfinishedScoringStore struct {
	*hydrateStore
	filter storage.ConflictGroupFilters
}

func (db *unfinishedScoringStore) HasUnfinishedScoring(_ context.Context, _ uuid.UUID, f storage.ConflictGroupFilters) (bool, error) {
	db.filter = f
	return true, nil
}

func TestEnrichCheckScopesScoringWarning(t *testing.T) {
	id, winner, other := uuid.New(), uuid.New(), uuid.New()
	db := &unfinishedScoringStore{hydrateStore: &hydrateStore{signals: map[uuid.UUID]model.OutcomeSignals{
		id: {ConflictFate: model.ConflictFate{Lost: 1, OverriddenBy: winner}}, winner: {}, other: {},
	}}}
	svc := newTestService(db, nil, nil)
	resp := model.CheckResponse{Decisions: []model.Decision{{ID: id}, {ID: other}}}
	svc.EnrichCheck(t.Context(), uuid.Nil, &resp, nil)
	assert.Equal(t, []uuid.UUID{id}, db.filter.ScoringDecisionIDs)
	assert.NotEmpty(t, resp.ScoringWarning)
	resp.Decisions = append(resp.Decisions, model.Decision{ID: winner})
	svc.EnrichCheck(t.Context(), uuid.Nil, &resp, nil)
	assert.Equal(t, []uuid.UUID{id, winner}, db.filter.ScoringDecisionIDs)
}

type scopedRankStore struct {
	hydrateStore
	old, selected uuid.UUID
}

func (s *scopedRankStore) GetConflictSignalsBatchScoped(_ context.Context, _ []uuid.UUID, _ uuid.UUID, granted map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	visible := map[uuid.UUID]storage.ConflictSignals{s.selected: {Fate: model.ConflictFate{Won: 1}}}
	if granted["third"] {
		visible[s.old] = storage.ConflictSignals{Fate: model.ConflictFate{Lost: 1}}
	}
	return visible, nil
}

func TestSearchScoped_OnlyVisibleLossRemovesCitationBoost(t *testing.T) {
	now := time.Now()
	old, selected := uuid.New(), uuid.New()
	db := &scopedRankStore{old: old, selected: selected}
	db.decisions = map[uuid.UUID]model.Decision{
		old:      {ID: old, ValidFrom: now, AgentID: "first"},
		selected: {ID: selected, ValidFrom: now, AgentID: "second"},
	}
	db.signals = map[uuid.UUID]model.OutcomeSignals{
		old:      {PrecedentCitationCount: 5, ConflictFate: model.ConflictFate{Lost: 1}},
		selected: {ConflictFate: model.ConflictFate{Won: 1}},
	}
	engine := &mockSearcherForHydrate{results: []search.Result{{DecisionID: old, Score: 1}, {DecisionID: selected, Score: 1, QdrantRank: 1}}}
	svc := New(db, &mockEmbedder{dims: 3}, engine, testLogger(), nil)
	top := func(grants map[string]bool) uuid.UUID {
		t.Helper()
		found, err := svc.SearchScoped(t.Context(), uuid.Nil, "setting", true, model.QueryFilters{}, 1, grants)
		require.NoError(t, err)
		require.Len(t, found, 1)
		return found[0].Decision.ID
	}
	assert.Equal(t, selected, top(nil))
	assert.Equal(t, old, top(map[string]bool{"first": true, "second": true}))
	assert.Equal(t, selected, top(map[string]bool{"first": true, "second": true, "third": true}))
}

// Neither batch depends on the other. Use a rendezvous instead of
// asserting timings, which vary considerably under the race detector.
type overlappingCheckStore struct {
	checkWinnerStore
	feedbackStarted chan struct{}
}

func (db *overlappingCheckStore) GetDecisionOutcomeSignalsBatch(ctx context.Context, ids []uuid.UUID, org uuid.UUID, g map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	select {
	case <-db.feedbackStarted:
		return db.checkWinnerStore.GetDecisionOutcomeSignalsBatch(ctx, ids, org, g)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (db *overlappingCheckStore) GetDecisionFeedbackBatch(ctx context.Context, org uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]storage.DecisionFeedback, error) {
	close(db.feedbackStarted)
	return db.checkWinnerStore.GetDecisionFeedbackBatch(ctx, org, ids)
}
func TestCheckReadsFeedbackAlongsideOutcomes(t *testing.T) {
	id := uuid.New()
	db := &overlappingCheckStore{feedbackStarted: make(chan struct{})}
	db.signals = map[uuid.UUID]model.OutcomeSignals{id: {ConflictCount: 1}}
	db.assessments = map[uuid.UUID]storage.DecisionFeedback{id: {AssessmentSummary: model.AssessmentSummary{Total: 1, Incorrect: 1}}}
	resp := model.CheckResponse{Decisions: []model.Decision{{ID: id, AgentID: "owner"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	newTestService(db, nil, nil).EnrichCheck(ctx, uuid.Nil, &resp, nil)
	assert.False(t, resp.ConflictsUnavailable)
	assert.Equal(t, 1, resp.Decisions[0].ConflictCount)
	require.NotNil(t, resp.Decisions[0].AssessmentSummary)
	assert.Equal(t, 1, resp.Decisions[0].AssessmentSummary.Incorrect)
	assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint")
}
