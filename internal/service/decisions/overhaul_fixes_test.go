package decisions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
)

// ---------------------------------------------------------------------------
// 1. Query-scoped conflicts in Check()
// ---------------------------------------------------------------------------

func TestCheck_QueryScopedConflicts_ZeroMatchedDecisionsReturnsNoUnrelatedConflicts(t *testing.T) {
	t.Parallel()
	proj := "akashi"
	ms := &checkStore{
		searchResults: nil, // query matched nothing
		conflicts: []model.DecisionConflict{
			{
				ID:          uuid.New(),
				DecisionAID: uuid.New(),
				DecisionBID: uuid.New(),
				Status:      "open",
				ProjectA:    &proj,
			},
		},
	}

	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		Query:   "totally unrelated topic",
		Project: proj,
		Limit:   5,
	})
	require.NoError(t, err)
	assert.False(t, resp.HasPrecedent)
	assert.Empty(t, resp.Conflicts, "query with no matched decisions must not surface unrelated project conflicts")
}

func TestCheck_QueryScopedConflicts_FallbackStoreFiltersByDecisionID(t *testing.T) {
	t.Parallel()
	matchedID := uuid.New()
	peerID := uuid.New()
	unrelatedA := uuid.New()
	unrelatedB := uuid.New()

	relevant := model.DecisionConflict{
		ID:          uuid.New(),
		DecisionAID: matchedID,
		DecisionBID: peerID,
		Status:      "open",
		DetectedAt:  time.Now(),
	}
	unrelated := model.DecisionConflict{
		ID:          uuid.New(),
		DecisionAID: unrelatedA,
		DecisionBID: unrelatedB,
		Status:      "open",
		DetectedAt:  time.Now().Add(time.Minute),
	}

	// checkStore does NOT implement decisionConflictsBatchLister, exercising the fallback path.
	ms := &checkStore{
		searchResults: []model.SearchResult{
			{Decision: model.Decision{ID: matchedID, Outcome: "use Redis"}, SimilarityScore: 0.85},
			{Decision: model.Decision{ID: peerID, Outcome: "use Memcached"}, SimilarityScore: 0.75},
		},
		conflicts: []model.DecisionConflict{relevant, unrelated},
	}

	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		Query: "caching",
		Limit: 5,
	})
	require.NoError(t, err)
	require.Len(t, resp.Conflicts, 1, "should deduplicate conflict involving both matched decisions and exclude unrelated conflicts")
	assert.Equal(t, relevant.ID, resp.Conflicts[0].ID)
}

// ---------------------------------------------------------------------------
// 2. SetStandardTypes
// ---------------------------------------------------------------------------

func TestSetStandardTypes_WiresCustomTypes(t *testing.T) {
	t.Parallel()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: uuid.New()},
		traceDecision: model.Decision{ID: uuid.New()},
	}
	svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), nil)

	// Custom standard type "migration_plan" — typo "migration_pln" (distance 1) should canonicalize.
	svc.SetStandardTypes([]string{"migration_plan", "rollout_policy"})
	assert.Equal(t, map[string]bool{"migration_plan": true, "rollout_policy": true}, svc.effectiveStandardTypes())

	params, _, alias, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "agent-1",
		Decision: model.TraceDecision{
			DecisionType: "migration_pln",
			Outcome:      "run blue-green migration",
			Confidence:   0.7,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "migration_plan", params.Decision.DecisionType)
	require.NotNil(t, alias)
	assert.Equal(t, "migration_plan", alias.Canonical)

	// Empty slice restores defaults.
	svc.SetStandardTypes(nil)
	assert.Equal(t, quality.DefaultStandardDecisionTypes, svc.effectiveStandardTypes())
}

// ---------------------------------------------------------------------------
// 3. Configurable ScoreTimeout & Bounded Async Concurrency
// ---------------------------------------------------------------------------

type deadlineCaptureScorer struct {
	mu           sync.Mutex
	deadlines    []time.Duration
	active       atomic.Int32
	maxActive    atomic.Int32
	holdDuration time.Duration
}

func (d *deadlineCaptureScorer) ScoreForDecision(ctx context.Context, _, _ uuid.UUID) {
	cur := d.active.Add(1)
	for {
		prev := d.maxActive.Load()
		if cur <= prev || d.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer d.active.Add(-1)

	if dl, ok := ctx.Deadline(); ok {
		d.mu.Lock()
		d.deadlines = append(d.deadlines, time.Until(dl))
		d.mu.Unlock()
	}
	if d.holdDuration > 0 {
		select {
		case <-time.After(d.holdDuration):
		case <-ctx.Done():
		}
	}
}

func TestSetScoreTimeout_AppliedInPostTraceAsync(t *testing.T) {
	t.Parallel()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: uuid.New()},
		traceDecision: model.Decision{ID: uuid.New()},
	}
	scorer := &deadlineCaptureScorer{}
	svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), scorer)
	assert.Equal(t, 5*time.Minute, svc.effectiveScoreTimeout(), "default score timeout should be 5m")

	svc.SetScoreTimeout(12 * time.Second)
	assert.Equal(t, 12*time.Second, svc.effectiveScoreTimeout())

	// Non-positive values are ignored.
	svc.SetScoreTimeout(0)
	svc.SetScoreTimeout(-time.Second)
	assert.Equal(t, 12*time.Second, svc.effectiveScoreTimeout())

	_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
		AgentID:  "agent-1",
		Decision: model.TraceDecision{DecisionType: "architecture", Outcome: "chose Postgres", Confidence: 0.8},
	})
	require.NoError(t, err)
	require.NoError(t, svc.DrainAsync(context.Background()))

	scorer.mu.Lock()
	defer scorer.mu.Unlock()
	require.Len(t, scorer.deadlines, 1)
	assert.Greater(t, scorer.deadlines[0], 9*time.Second)
	assert.LessOrEqual(t, scorer.deadlines[0], 13*time.Second)
}

func TestPostTraceAsync_BoundedConcurrency(t *testing.T) {
	t.Parallel()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: uuid.New()},
		traceDecision: model.Decision{ID: uuid.New()},
	}
	scorer := &deadlineCaptureScorer{holdDuration: 25 * time.Millisecond}
	svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), scorer)

	const burst = 20
	for i := range burst {
		_, err := svc.Trace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-burst",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      fmt.Sprintf("burst decision %d", i),
				Confidence:   0.7,
			},
		})
		require.NoError(t, err)
	}
	require.NoError(t, svc.DrainAsync(context.Background()))

	assert.LessOrEqual(t, int(scorer.maxActive.Load()), defaultMaxAsyncWorkers,
		"postTraceAsync must bound concurrent workers to defaultMaxAsyncWorkers")
	assert.GreaterOrEqual(t, int(scorer.maxActive.Load()), 2,
		"workers should still run concurrently up to the semaphore limit")
}

// ---------------------------------------------------------------------------
// 4. Batch Evidence Embeddings
// ---------------------------------------------------------------------------

type batchCountingEmbedder struct {
	dims       int
	embedCalls atomic.Int32
	batchCalls atomic.Int32
	mu         sync.Mutex
	batchSizes []int
	shortBatch bool // if true, return len(texts)-1 vectors
}

func (c *batchCountingEmbedder) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	c.embedCalls.Add(1)
	v := make([]float32, c.dims)
	v[0] = 1.0
	return pgvector.NewVector(v), nil
}

func (c *batchCountingEmbedder) EmbedBatch(_ context.Context, texts []string) ([]pgvector.Vector, error) {
	c.batchCalls.Add(1)
	c.mu.Lock()
	c.batchSizes = append(c.batchSizes, len(texts))
	c.mu.Unlock()

	n := len(texts)
	if c.shortBatch && n > 0 {
		n--
	}
	vecs := make([]pgvector.Vector, n)
	for i := range n {
		v := make([]float32, c.dims)
		v[0] = float32(i + 1)
		vecs[i] = pgvector.NewVector(v)
	}
	return vecs, nil
}

func (c *batchCountingEmbedder) Dimensions() int { return c.dims }

func TestPrepareTrace_EvidenceUsesEmbedBatch(t *testing.T) {
	t.Parallel()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: uuid.New()},
		traceDecision: model.Decision{ID: uuid.New()},
	}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)

	params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
		AgentID: "agent-ev",
		Decision: model.TraceDecision{
			DecisionType: "architecture",
			Outcome:      "chose Redis",
			Confidence:   0.8,
			Evidence: []model.TraceEvidence{
				{SourceType: "document", Content: "evidence one"},
				{SourceType: "metrics", Content: ""},
				{SourceType: "tool_output", Content: "evidence two"},
				{SourceType: "document", Content: "evidence three"},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), emb.embedCalls.Load(), "only decision + outcome should call Embed()")
	assert.Equal(t, int32(1), emb.batchCalls.Load(), "all non-empty evidence items should share one EmbedBatch() call")
	assert.Equal(t, []int{3}, emb.batchSizes)

	require.Len(t, params.Evidence, 4)
	assert.NotNil(t, params.Evidence[0].Embedding)
	assert.Nil(t, params.Evidence[1].Embedding, "empty content evidence should have nil embedding")
	assert.NotNil(t, params.Evidence[2].Embedding)
	assert.NotNil(t, params.Evidence[3].Embedding)
}

// ---------------------------------------------------------------------------
// 5. Backfill Reliability (no probe API calls, chunking <= 64, bounds check)
// ---------------------------------------------------------------------------

func TestBackfill_NoProbeEmbedCalls(t *testing.T) {
	t.Parallel()
	emb := &batchCountingEmbedder{dims: 3}
	ms := &backfillBatchStore{findUnembedded: nil}
	svc := New(ms, emb, nil, testLogger(), nil)

	n, err := svc.BackfillEmbeddings(context.Background(), 50)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	n, err = svc.BackfillOutcomeEmbeddings(context.Background(), 50)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	cs := &backfillClaimsStore{}
	svcClaims := New(cs, emb, nil, testLogger(), nil)
	n, err = svcClaims.BackfillClaims(context.Background(), 50)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	n, err = svcClaims.RetryFailedClaimEmbeddings(context.Background(), 50, 3)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	assert.Equal(t, int32(0), emb.embedCalls.Load(), "backfill and retry loops must never issue paid Embed(\"probe\") calls")
	assert.Equal(t, int32(0), emb.batchCalls.Load(), "empty DB result must not call EmbedBatch")
}

func TestBackfillEmbeddings_SubBatchesAt64(t *testing.T) {
	t.Parallel()
	const total = 150
	decs := make([]storage.UnembeddedDecision, total)
	for i := range total {
		decs[i] = storage.UnembeddedDecision{
			ID:           uuid.New(),
			OrgID:        uuid.Nil,
			DecisionType: "architecture",
			Outcome:      fmt.Sprintf("decision %d", i),
		}
	}
	ms := &backfillBatchStore{findUnembedded: decs}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)

	n, err := svc.BackfillEmbeddings(context.Background(), total)
	require.NoError(t, err)
	assert.Equal(t, total, n)
	assert.Equal(t, total, ms.backfillCalls)
	assert.Equal(t, int32(0), emb.embedCalls.Load(), "no probe Embed calls")
	assert.Equal(t, []int{64, 64, 22}, emb.batchSizes, "should sub-batch into chunks of at most 64")
}

func TestBackfillEmbeddings_ShortEmbedBatchReturnsErrorWithoutPanic(t *testing.T) {
	t.Parallel()
	ms := &backfillBatchStore{
		findUnembedded: []storage.UnembeddedDecision{
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "one"},
			{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "two"},
		},
	}
	emb := &batchCountingEmbedder{dims: 3, shortBatch: true}
	svc := New(ms, emb, nil, testLogger(), nil)

	_, err := svc.BackfillEmbeddings(context.Background(), 10)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "returned 1 vectors for 2 inputs")
}

type manyClaimsExtractor struct {
	count int
}

func (m manyClaimsExtractor) ExtractClaims(_ context.Context, _ string) ([]conflicts.ExtractedClaim, error) {
	out := make([]conflicts.ExtractedClaim, m.count)
	for i := range m.count {
		out[i] = conflicts.ExtractedClaim{Text: fmt.Sprintf("claim %d", i), Category: "finding"}
	}
	return out, nil
}

func TestGenerateClaims_SubBatchesAt64AndBoundsChecks(t *testing.T) {
	t.Parallel()
	ms := &mockStore{hasClaims: false}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)
	svc.SetClaimExtractor(manyClaimsExtractor{count: 130})

	err := svc.GenerateClaims(context.Background(), uuid.New(), uuid.Nil, "many claims")
	require.NoError(t, err)
	assert.Equal(t, []int{64, 64, 2}, emb.batchSizes)
	assert.Equal(t, 1, ms.insertClaimsCalls)

	// Short vector slice must return an error instead of silently dropping claims.
	embShort := &batchCountingEmbedder{dims: 3, shortBatch: true}
	svcShort := New(ms, embShort, nil, testLogger(), nil)
	svcShort.SetClaimExtractor(manyClaimsExtractor{count: 3})
	err = svcShort.GenerateClaims(context.Background(), uuid.New(), uuid.Nil, "short batch")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "returned 2 vectors for 3 inputs")
}

// ---------------------------------------------------------------------------
// 6. BypassCompletenessGate
// ---------------------------------------------------------------------------

func TestPrepareTrace_BypassCompletenessGate(t *testing.T) {
	t.Parallel()
	ms := &traceStore{
		traceRun:      model.AgentRun{ID: uuid.New()},
		traceDecision: model.Decision{ID: uuid.New()},
	}
	svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), nil)
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode:      quality.GateModeReject,
		Threshold: 0.80,
	})

	input := TraceInput{
		AgentID: "agent-1",
		Decision: model.TraceDecision{
			DecisionType: "reconciliation",
			Outcome:      "synthesized reconciliation outcome",
			Confidence:   0.9,
		},
	}
	_, err := svc.Trace(context.Background(), uuid.Nil, input)
	require.ErrorIs(t, err, ErrCompletenessBelowThreshold)

	input.BypassCompletenessGate = true
	_, err = svc.Trace(context.Background(), uuid.Nil, input)
	require.NoError(t, err, "BypassCompletenessGate should allow reconciliation traces through reject-mode gate")
}

// ---------------------------------------------------------------------------
// 7. Avoid redundant Qdrant Healthy RPCs
// ---------------------------------------------------------------------------

type countingHealthySearcher struct {
	mockSearcher
	healthyCalls atomic.Int32
}

func (c *countingHealthySearcher) Healthy(ctx context.Context) error {
	c.healthyCalls.Add(1)
	return c.mockSearcher.Healthy(ctx)
}

func TestSearch_NoopEmbedderSkipsQdrantHealthyRPC(t *testing.T) {
	t.Parallel()
	ms := &checkStore{}
	srch := &countingHealthySearcher{}
	svc := New(ms, embedding.NewNoopProvider(3), srch, testLogger(), nil)

	_, err := svc.Search(context.Background(), uuid.Nil, "test query", true, model.QueryFilters{}, 5)
	require.NoError(t, err)
	assert.Equal(t, int32(0), srch.healthyCalls.Load(), "noop embedder should skip Qdrant Healthy() RPC")
}

func TestConsensusScoresBatch_EmptyIDsSkipsHealthyRPC(t *testing.T) {
	t.Parallel()
	ms := &mockStore{}
	srch := &countingHealthySearcher{}
	svc := New(ms, fakeEmbedder{dims: 3}, srch, testLogger(), nil)

	res, err := svc.ConsensusScoresBatch(context.Background(), nil, uuid.Nil)
	require.NoError(t, err)
	assert.Empty(t, res)
	assert.Equal(t, int32(0), srch.healthyCalls.Load(), "empty ids should skip Qdrant Healthy() RPC")
}

// ---------------------------------------------------------------------------
// 8. Backfill fallback when storage backend does not support batch writes
// ---------------------------------------------------------------------------

func TestBackfillOutcomeEmbeddings_FallbackPerRow(t *testing.T) {
	t.Parallel()
	decs := []storage.UnembeddedDecision{
		{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "one"},
		{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "two"},
		{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "three"},
	}
	// backfillBatchStore intentionally does not implement batchOutcomeEmbeddingBackfiller.
	ms := &backfillBatchStore{findUnembedded: decs}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)

	n, err := svc.BackfillOutcomeEmbeddings(context.Background(), 10)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, 3, ms.backfillCalls, "fallback store should invoke per-row BackfillOutcomeEmbedding")
}

// ---------------------------------------------------------------------------
// 9. Automatic write-time binding extraction hook (Issue #772)
// ---------------------------------------------------------------------------

type stubBindingExtractor struct {
	bindings      []model.Binding
	err           error
	calls         atomic.Int32
	lastOutcome   string
	lastReasoning string
	hasDeadline   bool
	deadlineUntil time.Duration
}

func (e *stubBindingExtractor) ExtractBindings(ctx context.Context, outcome, reasoning string) ([]model.Binding, error) {
	e.calls.Add(1)
	e.lastOutcome = outcome
	e.lastReasoning = reasoning
	if dl, ok := ctx.Deadline(); ok {
		e.hasDeadline = true
		e.deadlineUntil = time.Until(dl)
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.bindings, nil
}

func TestPrepareTrace_BindingExtraction(t *testing.T) {
	t.Parallel()

	newSvc := func(be BindingExtractor) *Service {
		ms := &traceStore{
			traceRun:      model.AgentRun{ID: uuid.New()},
			traceDecision: model.Decision{ID: uuid.New()},
		}
		svc := New(ms, embedding.NewNoopProvider(3), nil, testLogger(), nil)
		if be != nil {
			svc.SetBindingExtractor(be)
		}
		return svc
	}

	t.Run("nil extractor keeps declared behavior unchanged", func(t *testing.T) {
		t.Parallel()
		svc := newSvc(nil)
		params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "set cache TTL to 5m",
				Confidence:   0.8,
				Bindings:     []model.TraceBinding{{Parameter: "cache_ttl", Value: "5m"}},
			},
		})
		require.NoError(t, err)
		require.Len(t, params.Bindings, 1)
		assert.Equal(t, "cache.ttl", params.Bindings[0].ParameterKey)
		assert.Equal(t, "5m", params.Bindings[0].ValueKey)
		assert.Equal(t, model.BindingProvenanceDeclared, params.Bindings[0].Provenance)
	})

	t.Run("extractor derives bindings from prose with extracted provenance and bounded timeout", func(t *testing.T) {
		t.Parallel()
		ext := &stubBindingExtractor{
			bindings: []model.Binding{
				{Parameter: "cache_ttl", Value: "5m"},
				{Parameter: "max_connections", Value: "64"},
			},
		}
		svc := newSvc(ext)
		reasoning := "Measured p99 under 64 connections with 5m TTL."
		params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "Set cache TTL to 5m and max connections to 64",
				Reasoning:    &reasoning,
				Confidence:   0.8,
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), ext.calls.Load())
		assert.Equal(t, "Set cache TTL to 5m and max connections to 64", ext.lastOutcome)
		assert.Equal(t, reasoning, ext.lastReasoning)
		assert.True(t, ext.hasDeadline, "extraction context must carry a bounded timeout")
		assert.Greater(t, ext.deadlineUntil, 5*time.Second)
		assert.LessOrEqual(t, ext.deadlineUntil, defaultBindingExtractTimeout+time.Second)

		require.Len(t, params.Bindings, 2)
		assert.Equal(t, "cache.ttl", params.Bindings[0].ParameterKey)
		assert.Equal(t, model.BindingProvenanceExtracted, params.Bindings[0].Provenance)
		assert.Equal(t, "max.connections", params.Bindings[1].ParameterKey)
		assert.Equal(t, model.BindingProvenanceExtracted, params.Bindings[1].Provenance)
	})

	t.Run("declared wins over extracted on same canonical key", func(t *testing.T) {
		t.Parallel()
		ext := &stubBindingExtractor{
			bindings: []model.Binding{
				{Parameter: "cache.ttl", Value: "10m"}, // collides with declared cache_ttl
				{Parameter: "retry_limit", Value: "3"}, // distinct key, kept
			},
		}
		svc := newSvc(ext)
		params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "Set cache TTL to 5m with 3 retries",
				Confidence:   0.8,
				Bindings:     []model.TraceBinding{{Parameter: "cache_ttl", Value: "5m"}},
			},
		})
		require.NoError(t, err)
		require.Len(t, params.Bindings, 2)
		assert.Equal(t, "cache.ttl", params.Bindings[0].ParameterKey)
		assert.Equal(t, "5m", params.Bindings[0].Value)
		assert.Equal(t, model.BindingProvenanceDeclared, params.Bindings[0].Provenance)
		assert.Equal(t, "retry.limit", params.Bindings[1].ParameterKey)
		assert.Equal(t, "3", params.Bindings[1].Value)
		assert.Equal(t, model.BindingProvenanceExtracted, params.Bindings[1].Provenance)
	})

	t.Run("duplicate declared bindings still hard fail trace", func(t *testing.T) {
		t.Parallel()
		ext := &stubBindingExtractor{
			bindings: []model.Binding{{Parameter: "other_key", Value: "1"}},
		}
		svc := newSvc(ext)
		_, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "conflicting declared bindings",
				Confidence:   0.8,
				Bindings: []model.TraceBinding{
					{Parameter: "cache_ttl", Value: "5m"},
					{Parameter: "cache-ttl", Value: "10m"},
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bound twice")
	})

	t.Run("conflicting extracted bindings on same key are both dropped", func(t *testing.T) {
		t.Parallel()
		ext := &stubBindingExtractor{
			bindings: []model.Binding{
				{Parameter: "pool_size", Value: "10"},
				{Parameter: "pool-size", Value: "20"},
				{Parameter: "log_level", Value: "info"},
			},
		}
		svc := newSvc(ext)
		params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "ambiguous pool size, info logging",
				Confidence:   0.8,
			},
		})
		require.NoError(t, err)
		require.Len(t, params.Bindings, 1)
		assert.Equal(t, "log.level", params.Bindings[0].ParameterKey)
		assert.Equal(t, model.BindingProvenanceExtracted, params.Bindings[0].Provenance)
	})

	t.Run("extractor error is non-fatal and keeps declared bindings", func(t *testing.T) {
		t.Parallel()
		ext := &stubBindingExtractor{
			err: errors.New("llm timeout"),
		}
		svc := newSvc(ext)
		params, _, _, err := svc.prepareTrace(context.Background(), uuid.Nil, TraceInput{
			AgentID: "agent-1",
			Decision: model.TraceDecision{
				DecisionType: "architecture",
				Outcome:      "use Postgres with 5m cache TTL",
				Confidence:   0.8,
				Bindings:     []model.TraceBinding{{Parameter: "cache_ttl", Value: "5m"}},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), ext.calls.Load())
		require.Len(t, params.Bindings, 1)
		assert.Equal(t, "cache.ttl", params.Bindings[0].ParameterKey)
		assert.Equal(t, model.BindingProvenanceDeclared, params.Bindings[0].Provenance)
	})
}
