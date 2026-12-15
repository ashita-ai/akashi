//go:build !lite

package conflicts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
)

type mockCandidateFinder struct {
	results []search.Result
	err     error
}

func (m *mockCandidateFinder) FindSimilar(_ context.Context, _ uuid.UUID, _ []float32, _ uuid.UUID, _ []string, _ int) ([]search.Result, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.results, nil
}

type mockCandidateFetchStore struct {
	linkedProjects []string
	linkedErr      error

	embMap map[uuid.UUID][2]pgvector.Vector
	embErr error

	candMap map[uuid.UUID]model.Decision
	candErr error

	recentIDs []uuid.UUID
	recentErr error

	embeddingIDs     []uuid.UUID
	decisionIDs      []uuid.UUID
	recentCalled     bool
	capturedSince    time.Time
	capturedLimit    int
	capturedProjects []string
	capturedWindow   *search.CandidateWindow
}

func (m *mockCandidateFetchStore) LinkedProjects(_ context.Context, _ uuid.UUID, _, _ string) ([]string, error) {
	return m.linkedProjects, m.linkedErr
}

func (m *mockCandidateFetchStore) GetDecisionEmbeddings(_ context.Context, ids []uuid.UUID, _ uuid.UUID) (map[uuid.UUID][2]pgvector.Vector, error) {
	m.embeddingIDs = ids
	if m.embErr != nil {
		return nil, m.embErr
	}
	return m.embMap, nil
}

func (m *mockCandidateFetchStore) GetDecisionsByIDs(_ context.Context, _ uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	m.decisionIDs = ids
	if m.candErr != nil {
		return nil, m.candErr
	}
	return m.candMap, nil
}

func (m *mockCandidateFetchStore) FindRecentScoringIDs(_ context.Context, _, _ uuid.UUID, projects []string, since time.Time, limit int, window *search.CandidateWindow, _ bool) ([]uuid.UUID, bool, error) {
	m.recentCalled = true
	m.capturedSince = since
	m.capturedLimit = limit
	m.capturedProjects = projects
	m.capturedWindow = window
	return m.recentIDs, m.recentErr == nil, m.recentErr
}

func TestFetchCandidatesWithStore_MergesAndDeduplicates60sHotZone(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	decID := uuid.New()
	qdrantOnlyID := uuid.New()
	overlapID := uuid.New()
	hotZoneOnlyID := uuid.New()
	nilEmbID := uuid.New()
	proj := "akashi"
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	topicVec := pgvector.NewVector([]float32{1, 0, 0, 0})
	outVecA := pgvector.NewVector([]float32{1, 0, 0, 0})
	outVecB := pgvector.NewVector([]float32{0, 1, 0, 0})
	hotTopicVec := pgvector.NewVector([]float32{0.8, 0.6, 0, 0})

	d := model.Decision{
		ID:               decID,
		OrgID:            orgID,
		AgentID:          "agent-a",
		DecisionType:     "architecture",
		Outcome:          "Use Redis for session store",
		Confidence:       0.9,
		Project:          &proj,
		ValidFrom:        now,
		Embedding:        &topicVec,
		OutcomeEmbedding: &outVecA,
	}

	store := &mockCandidateFetchStore{
		embMap: map[uuid.UUID][2]pgvector.Vector{
			qdrantOnlyID:  {topicVec, outVecB},
			overlapID:     {topicVec, outVecB},
			hotZoneOnlyID: {hotTopicVec, outVecB},
		},
		candMap: map[uuid.UUID]model.Decision{
			qdrantOnlyID: {
				ID: qdrantOnlyID, AgentID: "agent-b", DecisionType: "architecture",
				Project: &proj, Outcome: "From Qdrant only", Confidence: 0.9, ValidFrom: now,
			},
			overlapID: {
				ID: overlapID, AgentID: "agent-b", DecisionType: "architecture",
				Project: &proj, Outcome: "Current SQL outcome", Confidence: 0.9, ValidFrom: now,
			},
			hotZoneOnlyID: {
				ID: hotZoneOnlyID, AgentID: "agent-c", DecisionType: "architecture", Project: &proj,
				Outcome: "Use Memcached for session store", Confidence: 0.9, ValidFrom: now,
			},
			nilEmbID: {ID: nilEmbID, Project: &proj, Outcome: "Unembedded decision"},
		},
		recentIDs: []uuid.UUID{decID, overlapID, hotZoneOnlyID, nilEmbID},
	}

	finder := &mockCandidateFinder{
		results: []search.Result{
			{DecisionID: qdrantOnlyID, Score: 0.95},
			{DecisionID: overlapID, Score: 0.90},
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scorer := NewScorer(nil, logger, 0.3, NoopValidator{}, 1, 0).WithCandidateFinder(finder)

	cands, ok := scorer.fetchCandidatesWithStore(ctx, store, d, decID, orgID, now)
	require.True(t, ok)
	require.True(t, store.recentCalled)
	assert.Equal(t, now.Add(-60*time.Second), store.capturedSince, "hot-zone query must look back 60s")
	assert.Equal(t, 20, store.capturedLimit, "hot-zone query limit must be 20")
	assert.Equal(t, []string{proj}, store.capturedProjects)

	require.Len(t, cands, 3)
	assert.Equal(t, qdrantOnlyID, cands[0].ID)
	assert.Equal(t, overlapID, cands[1].ID)
	assert.Equal(t, "Current SQL outcome", cands[1].Outcome)
	wantIDs := []uuid.UUID{qdrantOnlyID, overlapID, hotZoneOnlyID, nilEmbID}
	assert.Equal(t, wantIDs, store.embeddingIDs)
	assert.Equal(t, wantIDs, store.decisionIDs)
	assert.Equal(t, hotZoneOnlyID, cands[2].ID)
	assert.Equal(t, "Use Memcached for session store", cands[2].Outcome)

	// Verify scoreAndRankCandidates computes local cosine similarity for the
	// hot-zone decision cleanly.
	ranked, _, rankErr := scorer.scoreAndRankCandidates(ctx, d, orgID, cands, nil, nil, nil)
	require.NoError(t, rankErr)
	require.Len(t, ranked, 3)
	var foundHotZone bool
	for _, r := range ranked {
		if r.cand.ID == hotZoneOnlyID {
			foundHotZone = true
			assert.InDelta(t, 0.8, r.topicSim, 1e-6, "hot-zone topic cosine similarity must be computed locally")
		}
	}
	assert.True(t, foundHotZone)
}

func TestFetchCandidatesWithStore_EmptyQdrantStillReturnsHotZone(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	decID := uuid.New()
	hotID := uuid.New()
	proj := "akashi"
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	topicVec := pgvector.NewVector([]float32{1, 0, 0, 0})
	outVecA := pgvector.NewVector([]float32{1, 0, 0, 0})
	outVecB := pgvector.NewVector([]float32{0, 1, 0, 0})

	d := model.Decision{
		ID: decID, OrgID: orgID, Project: &proj,
		Embedding: &topicVec, OutcomeEmbedding: &outVecA,
	}

	store := &mockCandidateFetchStore{
		recentIDs: []uuid.UUID{hotID},
		embMap:    map[uuid.UUID][2]pgvector.Vector{hotID: {topicVec, outVecB}},
		candMap: map[uuid.UUID]model.Decision{hotID: {
			ID: hotID, AgentID: "agent-b", DecisionType: "architecture", Project: &proj,
			Outcome: "Contradicting decision traced 500ms ago", Confidence: 0.9, ValidFrom: now,
		}},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scorer := NewScorer(nil, logger, 0.3, NoopValidator{}, 1, 0).
		WithCandidateFinder(&mockCandidateFinder{results: nil})

	cands, ok := scorer.fetchCandidatesWithStore(ctx, store, d, decID, orgID, now)
	require.True(t, ok)
	require.Len(t, cands, 1, "recent Postgres candidate must be returned even when Qdrant returns 0 results")
	assert.Equal(t, hotID, cands[0].ID)
}

func TestFetchCandidatesWithStore_HotZoneErrorLeavesDiscoveryPending(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	decID := uuid.New()
	qdrantID := uuid.New()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	topicVec := pgvector.NewVector([]float32{1, 0, 0, 0})
	outVec := pgvector.NewVector([]float32{0, 1, 0, 0})
	d := model.Decision{ID: decID, OrgID: orgID, Embedding: &topicVec, OutcomeEmbedding: &outVec}

	store := &mockCandidateFetchStore{
		embMap:    map[uuid.UUID][2]pgvector.Vector{qdrantID: {topicVec, outVec}},
		candMap:   map[uuid.UUID]model.Decision{qdrantID: {ID: qdrantID, Outcome: "Qdrant result"}},
		recentErr: errors.New("temporary postgres timeout"),
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scorer := NewScorer(nil, logger, 0.3, NoopValidator{}, 1, 0).
		WithCandidateFinder(&mockCandidateFinder{results: []search.Result{{DecisionID: qdrantID, Score: 0.9}}})

	cands, ok := scorer.fetchCandidatesWithStore(ctx, store, d, decID, orgID, now)
	require.False(t, ok, "keep usable ANN results but leave discovery pending for retry")
	require.Len(t, cands, 1)
	assert.Equal(t, qdrantID, cands[0].ID)

	scorer.WithCandidateFinder(&mockCandidateFinder{})
	cands, ok = scorer.fetchCandidatesWithStore(ctx, store, d, decID, orgID, now)
	assert.False(t, ok, "a failed fallback and empty ANN result must never mark the source scored")
	assert.Empty(t, cands)
}

type parallelTestValidator struct {
	validate func(ctx context.Context, in ValidateInput) (ValidationResult, error)
}

func (v *parallelTestValidator) Validate(ctx context.Context, in ValidateInput) (ValidationResult, error) {
	return v.validate(ctx, in)
}

func TestValidateCandidatesParallel_ConcurrentBoundedAndDeterministicOrder(t *testing.T) {
	const total = 8

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var started atomic.Int32
	barrier := make(chan struct{})
	var closeOnce sync.Once

	validator := &parallelTestValidator{
		validate: func(_ context.Context, in ValidateInput) (ValidationResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			// Wait until at least 2 goroutines are concurrently inside Validate
			// (proving parallel execution without flaky wall-clock sleeps), then
			// release the barrier.
			if started.Add(1) >= 2 {
				closeOnce.Do(func() { close(barrier) })
			}
			select {
			case <-barrier:
			case <-time.After(2 * time.Second):
			}

			// Make earlier-ranked candidates finish SLOWER than later-ranked
			// candidates to verify output order still matches input order.
			if in.OutcomeB == "cand-0" {
				time.Sleep(40 * time.Millisecond)
			}
			// Inject a transient error on cand-2: must skip ONLY cand-2 and
			// never cancel sibling validations.
			if in.OutcomeB == "cand-2" {
				return ValidationResult{}, errors.New("transient LLM 503")
			}
			// Return a supersession on cand-4: must populate verdict.supersession
			// without touching DB inside the parallel pool.
			if in.OutcomeB == "cand-4" {
				return ValidationResult{
					Relationship:        "supersession",
					SupersedingSide:     "A",
					ReplacementEvidence: "replaces older policy",
					Explanation:         "A replaces B",
				}, nil
			}
			return ValidationResult{
				Relationship:   "contradiction",
				SharedQuestion: "which value for " + in.OutcomeB,
				Explanation:    "conflict on " + in.OutcomeB,
				Category:       "factual",
				Severity:       "high",
			}, nil
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scorer := NewScorer(nil, logger, 0.3, validator, 1, 0)

	now := time.Now().UTC()
	d := model.Decision{
		ID:           uuid.New(),
		AgentID:      "agent-a",
		DecisionType: "architecture",
		Outcome:      "Use Redis",
		ValidFrom:    now,
	}

	survivors := make([]candidateToValidate, total)
	for i := range total {
		name := fmt.Sprintf("cand-%d", i)
		survivors[i] = candidateToValidate{
			sc: candidateScore{
				cand: model.Decision{
					ID:           uuid.New(),
					AgentID:      "agent-b",
					DecisionType: "architecture",
					Outcome:      name,
					ValidFrom:    now,
				},
				topicSim: 0.9,
				bestSig:  float64(total-i) * 0.1,
				bestOutA: d.Outcome,
				bestOutB: name,
			},
		}
	}

	results := scorer.validateCandidatesParallel(context.Background(), d, survivors, nil, false, nil)
	require.Len(t, results, total)

	peak := maxInFlight.Load()
	assert.GreaterOrEqual(t, peak, int32(2), "candidate validation must execute concurrently")
	assert.LessOrEqual(t, peak, int32(maxConcurrentValidations), "concurrency must be bounded by maxConcurrentValidations")

	// Verify exact deterministic ranked ordering is preserved despite cand-0
	// finishing last and cand-2 failing.
	for i, res := range results {
		wantName := fmt.Sprintf("cand-%d", i)
		assert.Equal(t, wantName, res.candidate.sc.cand.Outcome, "result %d must preserve original ranked order", i)
		switch i {
		case 2:
			require.Error(t, res.err)
			assert.False(t, res.isConflict, "transient validator error must skip only that pair")
			assert.Nil(t, res.verdict.supersession)
		case 4:
			require.NoError(t, res.err)
			assert.False(t, res.isConflict)
			require.NotNil(t, res.verdict.supersession, "supersession verdict must be returned for sequential persistence")
			assert.Equal(t, "supersession", res.verdict.supersession.Relationship)
			assert.Equal(t, "A", res.verdict.supersession.SupersedingSide)
		default:
			assert.True(t, res.isConflict, "sibling candidate %d must succeed despite cand-2 error", i)
			assert.Equal(t, "llm_v2", res.verdict.method)
			require.NotNil(t, res.verdict.disputedQuestion)
			assert.Equal(t, "which value for "+wantName, *res.verdict.disputedQuestion)
		}
	}
}

func TestFetchCandidatesRechecksProjectAfterANN(t *testing.T) {
	own, linked, unrelated := "billing", "billing-worker", "analytics"
	vec := pgvector.NewVector([]float32{1, 0})
	store := &mockCandidateFetchStore{linkedProjects: []string{linked}, candMap: make(map[uuid.UUID]model.Decision), embMap: make(map[uuid.UUID][2]pgvector.Vector)}
	finder := &mockCandidateFinder{}
	for _, project := range []*string{&own, &linked, &unrelated, nil} {
		id := uuid.New()
		store.candMap[id] = model.Decision{ID: id, Project: project}
		store.embMap[id] = [2]pgvector.Vector{vec, vec}
		finder.results = append(finder.results, search.Result{DecisionID: id})
	}
	source := model.Decision{ID: uuid.New(), OrgID: uuid.New(), Project: &own, Embedding: &vec}
	scorer := NewScorer(nil, slog.Default(), 0.3, NoopValidator{}, 1, 0).WithCandidateFinder(finder)
	fetch := func() ([]model.Decision, bool) {
		return scorer.fetchCandidatesWithStore(t.Context(), store, source, source.ID, source.OrgID, time.Now())
	}
	rows, ok := fetch()
	require.True(t, ok)
	require.Len(t, rows, 2)
	assert.Equal(t, own, *rows[0].Project)
	assert.Equal(t, linked, *rows[1].Project)
	store.linkedErr = errors.New("transient scope failure")
	_, ok = fetch()
	assert.False(t, ok, "incomplete project discovery must be retried")
	source.Project = nil
	rows, ok = fetch()
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Project)
}

type windowFinder struct {
	mockCandidateFinder
	window           *search.CandidateWindow
	projects         []string
	limit            int
	orgID, excludeID uuid.UUID
}

func (f *windowFinder) FindSimilarInWindow(_ context.Context, orgID uuid.UUID, _ []float32, excludeID uuid.UUID, projects []string, limit int, window *search.CandidateWindow) ([]search.Result, error) {
	f.window, f.projects, f.limit, f.orgID, f.excludeID = window, projects, limit, orgID, excludeID
	return f.results, f.err
}

func TestFetchCandidatesUsesDecisionTimeBeforeRanking(t *testing.T) {
	const gap = 72 * time.Hour
	anchor := time.Unix(1700000000, 500_000_000).UTC()
	vec := pgvector.NewVector([]float32{1, 0})
	own := "billing"
	d := model.Decision{ID: uuid.New(), OrgID: uuid.New(), ValidFrom: anchor, Project: &own, Embedding: &vec, OutcomeEmbedding: &vec, Confidence: 0.9}
	finder := &windowFinder{}
	store := &mockCandidateFetchStore{linkedProjects: []string{"billing-worker"}, candMap: make(map[uuid.UUID]model.Decision), embMap: make(map[uuid.UUID][2]pgvector.Vector)}
	for _, delta := range []time.Duration{-gap, gap, -gap - time.Microsecond, gap + time.Microsecond} {
		id := uuid.New()
		store.candMap[id] = model.Decision{ID: id, Project: &own, ValidFrom: anchor.Add(delta), Confidence: 0.9}
		store.embMap[id] = [2]pgvector.Vector{vec, vec}
		finder.results = append(finder.results, search.Result{DecisionID: id})
	}
	scorer := NewScorer(nil, slog.Default(), 0.3, NoopValidator{}, 1, 0).WithCandidateFinder(finder).WithCandidateLimit(4)
	fetch := func() ([]model.Decision, bool) {
		return scorer.fetchCandidatesWithStore(t.Context(), store, d, d.ID, d.OrgID, anchor.Add(365*24*time.Hour))
	}
	rows, ok := fetch()
	require.True(t, ok)
	assert.Len(t, rows, 4)
	assert.Nil(t, finder.window, "disabled gap uses the original finder")

	scorer.WithMaxGap(gap)
	rows, ok = fetch()
	require.True(t, ok)
	assert.Equal(t, &search.CandidateWindow{From: anchor.Add(-gap), To: anchor.Add(gap)}, finder.window)
	assert.Equal(t, []string{own, "billing-worker"}, finder.projects)
	assert.Equal(t, finder.projects, store.capturedProjects)
	assert.Equal(t, finder.window, store.capturedWindow)
	assert.Equal(t, d.OrgID, finder.orgID)
	assert.Equal(t, d.ID, finder.excludeID)
	assert.Equal(t, 4, finder.limit)
	assertBoundaries := func(rows []model.Decision) {
		t.Helper()
		// Qdrant stores whole seconds, so each boundary may include a point
		// that exceeds the exact window by a microsecond.
		ranked, _, rankErr := scorer.scoreAndRankCandidates(t.Context(), d, d.OrgID, rows, nil, nil, nil)
		require.NoError(t, rankErr)
		require.Len(t, ranked, 2)
		assert.ElementsMatch(t, []time.Time{anchor.Add(-gap), anchor.Add(gap)}, []time.Time{ranked[0].cand.ValidFrom, ranked[1].cand.ValidFrom})
	}
	assertBoundaries(rows)

	finder.err = errors.New("window query failed")
	_, ok = fetch()
	assert.False(t, ok, "failed retrieval should leave the decision available for retry")
	scorer.WithCandidateFinder(&mockCandidateFinder{results: finder.results})
	rows, ok = fetch()
	require.True(t, ok, "custom finders still use the original contract")
	assertBoundaries(rows)
}

type repetitionOverride struct{}

func (repetitionOverride) ScorePair(context.Context, model.Decision, model.Decision) (float32, string, error) {
	return 0, "", nil
}

func TestRepeatedDecisionDoesNotReachSemanticScoring(t *testing.T) {
	t.Parallel()
	v := pgvector.NewVector([]float32{1, 0})
	d := model.Decision{ID: uuid.New(), OrgID: uuid.New(), AgentID: "runner", DecisionType: "policy",
		Confidence: 0.9, Outcome: "Use a 15m cache.", Embedding: &v, OutcomeEmbedding: &v, ValidFrom: time.Now()}
	rep := d
	rep.ID = uuid.New()
	rep.ValidFrom = d.ValidFrom.Add(time.Hour)
	s := NewScorer(nil, slog.Default(), 0.1, nil, 1, 0)
	rank := func() int {
		scored, _, rankErr := s.scoreAndRankCandidates(t.Context(), d, d.OrgID, []model.Decision{rep}, nil, nil, nil)
		require.NoError(t, rankErr)
		return len(scored)
	}
	assert.True(t, isRepeatedDecision(d, rep))
	assert.Zero(t, rank())
	s.WithPairwiseScorer(repetitionOverride{})
	assert.Equal(t, 1, rank(), "custom scorer sees repetitions")
	id := uuid.New()
	other := "other"
	for name, mutate := range map[string]func(*model.Decision){
		"value":     func(x *model.Decision) { x.Outcome = "Use a 16m cache." },
		"negation":  func(x *model.Decision) { x.Outcome = "Do not use a 15m cache." },
		"reason":    func(x *model.Decision) { x.Reasoning = &other },
		"actor":     func(x *model.Decision) { x.AgentID = other },
		"project":   func(x *model.Decision) { x.Project = &other },
		"type":      func(x *model.Decision) { x.DecisionType = other },
		"branch":    func(x *model.Decision) { x.AgentContext = map[string]any{"git_branch": other} },
		"task":      func(x *model.Decision) { x.AgentContext = map[string]any{"client": map[string]any{"task": other}} },
		"session":   func(x *model.Decision) { x.SessionID = &id },
		"precedent": func(x *model.Decision) { x.PrecedentRef = &id },
		"revision":  func(x *model.Decision) { x.SupersedesID = &id },
	} {
		changed := rep
		mutate(&changed)
		assert.False(t, isRepeatedDecision(d, changed), name)
		assert.False(t, isRepeatedDecision(changed, d), name)
	}
}
