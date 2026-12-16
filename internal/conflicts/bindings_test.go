//go:build !lite

package conflicts

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type mockBindingStore struct {
	bindings       []model.Binding
	bindingsErr    error
	conflicting    []storage.ConflictingBinding
	conflictingErr error
	groupID        uuid.UUID
	groupErr       error
	groupCalls     int
	inserted       []model.DecisionConflict
	insertErr      error
	existing       bool
}

func (m *mockBindingStore) GetBindingsByDecision(_ context.Context, _, _ uuid.UUID) ([]model.Binding, error) {
	return m.bindings, m.bindingsErr
}

func (m *mockBindingStore) FindConflictingBindings(_ context.Context, _, _ uuid.UUID, _ []model.Binding) ([]storage.ConflictingBinding, error) {
	return m.conflicting, m.conflictingErr
}

func (m *mockBindingStore) FindOrCreateTopicGroup(_ context.Context, _ uuid.UUID, _, _ string, _ model.ConflictKind, _ string, _ pgvector.Vector, _ *time.Time) (uuid.UUID, error) {
	m.groupCalls++
	if m.groupErr != nil {
		return uuid.Nil, m.groupErr
	}
	return m.groupID, nil
}

func (m *mockBindingStore) UpsertScoredConflict(_ context.Context, c model.DecisionConflict) (uuid.UUID, bool, error) {
	if m.insertErr != nil {
		return uuid.Nil, false, m.insertErr
	}
	m.inserted = append(m.inserted, c)
	return uuid.New(), !m.existing, nil
}

func mustCanonicalBinding(t *testing.T, param, val string) model.Binding {
	t.Helper()
	b := model.Binding{Parameter: param, Value: val}
	require.NoError(t, b.Canonicalize())
	return b
}

func TestBuildBindingConflicts(t *testing.T) {
	orgID := uuid.New()
	decA := uuid.New()
	decB := uuid.New()
	decC := uuid.New()
	proj := "akashi"
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	baseDecision := model.Decision{
		ID:              decA,
		OrgID:           orgID,
		AgentID:         "agent-a",
		DecisionType:    "architecture",
		Outcome:         "Use Redis with TTL 300s and pool size 20",
		Confidence:      0.9,
		Project:         &proj,
		TransactionTime: now,
	}

	tests := []struct {
		name      string
		bindings  []model.Binding
		raw       []storage.ConflictingBinding
		wantCount int
		check     func(t *testing.T, got []model.DecisionConflict)
	}{
		{
			name:     "same canonical key with different values produces one conflict with real type/outcome/severity",
			bindings: []model.Binding{mustCanonicalBinding(t, "cache_backend", "redis")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "CACHE-BACKEND", // different casing/separator, same canonical key
					Value:             "redis",
					OtherDecisionID:   decB,
					OtherValue:        "memcached",
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "deployment",
					OtherOutcome:      "Deploy Memcached cluster in us-east-1",
				},
			},
			wantCount: 1,
			check: func(t *testing.T, got []model.DecisionConflict) {
				c := got[0]
				assert.Equal(t, decA, c.DecisionAID)
				assert.Equal(t, decB, c.DecisionBID)
				assert.Equal(t, model.ConflictKindCrossAgent, c.ConflictKind)
				assert.Equal(t, "architecture", c.DecisionTypeA)
				assert.Equal(t, "deployment", c.DecisionTypeB, "must preserve real OtherDecisionType")
				assert.Equal(t, baseDecision.Outcome, c.OutcomeA)
				assert.Equal(t, "Deploy Memcached cluster in us-east-1", c.OutcomeB, "must preserve real OtherOutcome")
				assert.Equal(t, scoringMethodBinding, c.ScoringMethod)
				require.NotNil(t, c.Category)
				assert.Equal(t, "factual", *c.Category)
				require.NotNil(t, c.Severity, "binding conflict must have non-nil computed severity")
				assert.Equal(t, "high", *c.Severity, "tier-3 architecture/deployment + factual promotes medium→high")
				require.NotNil(t, c.DisputedQuestion)
				assert.Equal(t, "the value of cache_backend", *c.DisputedQuestion)
				require.NotNil(t, c.Explanation)
				assert.Contains(t, *c.Explanation, "cache_backend")
				assert.Contains(t, *c.Explanation, "redis")
				assert.Contains(t, *c.Explanation, "memcached")
			},
		},
		{
			name:      "numeric prefix survives a matching legacy key",
			bindings:  []model.Binding{mustCanonicalBinding(t, "offset", "-1")},
			raw:       []storage.ConflictingBinding{{Parameter: "offset", OtherDecisionID: decB, OtherValue: "1", OtherAgentID: "agent-b"}},
			wantCount: 1,
		},
		{
			name:     "same canonical key with same canonical value produces no conflict",
			bindings: []model.Binding{mustCanonicalBinding(t, "cache_backend", "Redis")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "cache-backend",
					Value:             "redis",
					OtherDecisionID:   decB,
					OtherValue:        "  redis  ",
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Use Redis for caching",
				},
			},
			wantCount: 0,
		},
		{
			name: "multi-parameter collisions between same decision pair aggregated into ONE conflict",
			bindings: []model.Binding{
				mustCanonicalBinding(t, "cache_ttl", "300s"),
				mustCanonicalBinding(t, "pool_size", "20"),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "pool-size",
					Value:             "20",
					OtherDecisionID:   decB,
					OtherValue:        "100",
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "trade_off",
					OtherOutcome:      "Set pool_size=100 and cache_ttl=60s",
				},
				{
					Parameter:         "cache_ttl",
					Value:             "300s",
					OtherDecisionID:   decB,
					OtherValue:        "60s",
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "trade_off",
					OtherOutcome:      "Set pool_size=100 and cache_ttl=60s",
				},
			},
			wantCount: 1,
			check: func(t *testing.T, got []model.DecisionConflict) {
				c := got[0]
				assert.Equal(t, decB, c.DecisionBID)
				assert.Equal(t, "trade_off", c.DecisionTypeB)
				assert.Equal(t, "Set pool_size=100 and cache_ttl=60s", c.OutcomeB)
				require.NotNil(t, c.DisputedQuestion)
				assert.Equal(t, "the values of cache_ttl, pool_size", *c.DisputedQuestion)
				require.NotNil(t, c.Explanation)
				assert.Contains(t, *c.Explanation, "cache_ttl")
				assert.Contains(t, *c.Explanation, "300s")
				assert.Contains(t, *c.Explanation, "60s")
				assert.Contains(t, *c.Explanation, "pool_size")
				assert.Contains(t, *c.Explanation, "20")
				assert.Contains(t, *c.Explanation, "100")
				require.NotNil(t, c.Severity)
				assert.NotEmpty(t, *c.Severity)
			},
		},
		{
			name:     "same agent sets conflicting value produces self_contradiction",
			bindings: []model.Binding{mustCanonicalBinding(t, "retry_limit", "3")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "retry_limit",
					Value:             "3",
					OtherDecisionID:   decC,
					OtherValue:        "10",
					OtherAgentID:      "agent-a",
					OtherProject:      &proj,
					OtherDecisionType: "code_review",
					OtherOutcome:      "Bump retry_limit to 10",
				},
			},
			wantCount: 1,
			check: func(t *testing.T, got []model.DecisionConflict) {
				c := got[0]
				assert.Equal(t, model.ConflictKindSelfContradiction, c.ConflictKind)
				assert.Equal(t, "code_review", c.DecisionTypeB)
				assert.Equal(t, "Bump retry_limit to 10", c.OutcomeB)
				require.NotNil(t, c.Explanation)
				assert.Contains(t, *c.Explanation, decA.String()+`) set retry_limit to "3"`)
				assert.Contains(t, *c.Explanation, decC.String()+`) set the same parameter to "10"`)
				require.NotNil(t, c.Severity)
				assert.Equal(t, "high", *c.Severity)
			},
		},
		{
			name:     "distinct other decisions produce separate conflicts",
			bindings: []model.Binding{mustCanonicalBinding(t, "region", "us-east-1")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "region",
					OtherDecisionID:   decB,
					OtherValue:        "eu-west-1",
					OtherAgentID:      "agent-b",
					OtherDecisionType: "deployment",
					OtherOutcome:      "Deploy to eu-west-1",
				},
				{
					Parameter:         "region",
					OtherDecisionID:   decC,
					OtherValue:        "ap-south-1",
					OtherAgentID:      "agent-c",
					OtherDecisionType: "deployment",
					OtherOutcome:      "Deploy to ap-south-1",
				},
			},
			wantCount: 2,
		},
		{
			name:     "prose elaboration on same binding skips binding_v1",
			bindings: []model.Binding{mustCanonicalBinding(t, "seedwire.WireVersion8", "PLAN with matviews declaration (lane F)")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "seedwire.WireVersion8",
					OtherDecisionID:   decB,
					OtherValue:        "lane F PLAN",
					OtherAgentID:      "planner",
					OtherDecisionType: "planning",
					OtherOutcome:      "Seedwire frame WireVersion8 goes to lane F",
				},
			},
			wantCount: 0,
		},
		{
			name:     "reversal prose binding still produces binding_v1",
			bindings: []model.Binding{mustCanonicalBinding(t, "byoc.ssm.default-parameter-tier", "unchanged (per-request Tier=Intelligent-Tiering)")},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "byoc.ssm.default-parameter-tier",
					OtherDecisionID:   decB,
					OtherValue:        "Intelligent-Tiering",
					OtherAgentID:      "coder",
					OtherDecisionType: "architecture",
					OtherOutcome:      "BYOC deploy sets SSM default-parameter-tier to Intelligent-Tiering",
				},
			},
			wantCount: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildBindingConflicts(baseDecision, orgID, tc.bindings, tc.raw)
			require.Len(t, got, tc.wantCount)
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

func mustCanonicalBindingWithProvenance(t *testing.T, param, val, provenance string) model.Binding {
	t.Helper()
	b := model.Binding{Parameter: param, Value: val, Provenance: provenance}
	require.NoError(t, b.Canonicalize())
	return b
}

func TestBuildBindingConflicts_ScoringMethodByProvenance(t *testing.T) {
	orgID := uuid.New()
	decA := uuid.New()
	decB := uuid.New()
	proj := "akashi"
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	baseDecision := model.Decision{
		ID:              decA,
		OrgID:           orgID,
		AgentID:         "agent-a",
		DecisionType:    "architecture",
		Outcome:         "Set llm_timeout to 120s and max_conns to 20",
		Confidence:      0.9,
		Project:         &proj,
		TransactionTime: now,
	}

	tests := []struct {
		name       string
		bindings   []model.Binding
		raw        []storage.ConflictingBinding
		wantMethod string
	}{
		{
			name: "declared x declared produces binding_v1",
			bindings: []model.Binding{
				mustCanonicalBindingWithProvenance(t, "llm_timeout", "120s", model.BindingProvenanceDeclared),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "llm_timeout",
					OtherDecisionID:   decB,
					OtherValue:        "30s",
					OtherProvenance:   model.BindingProvenanceDeclared,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s",
				},
			},
			wantMethod: scoringMethodBinding,
		},
		{
			name: "declared x extracted produces binding_extracted_v1",
			bindings: []model.Binding{
				mustCanonicalBindingWithProvenance(t, "llm_timeout", "120s", model.BindingProvenanceDeclared),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "llm_timeout",
					OtherDecisionID:   decB,
					OtherValue:        "30s",
					OtherProvenance:   model.BindingProvenanceExtracted,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s",
				},
			},
			wantMethod: scoringMethodBindingExtracted,
		},
		{
			name: "extracted x declared produces binding_extracted_v1",
			bindings: []model.Binding{
				mustCanonicalBindingWithProvenance(t, "llm_timeout", "120s", model.BindingProvenanceExtracted),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "llm_timeout",
					OtherDecisionID:   decB,
					OtherValue:        "30s",
					OtherProvenance:   model.BindingProvenanceDeclared,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s",
				},
			},
			wantMethod: scoringMethodBindingExtracted,
		},
		{
			name: "extracted x extracted produces binding_extracted_v1",
			bindings: []model.Binding{
				mustCanonicalBindingWithProvenance(t, "llm_timeout", "120s", model.BindingProvenanceExtracted),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "llm_timeout",
					OtherDecisionID:   decB,
					OtherValue:        "30s",
					OtherProvenance:   model.BindingProvenanceExtracted,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s",
				},
			},
			wantMethod: scoringMethodBindingExtracted,
		},
		{
			name: "mixed multi-parameter collision with one extracted binding produces binding_extracted_v1",
			bindings: []model.Binding{
				mustCanonicalBindingWithProvenance(t, "llm_timeout", "120s", model.BindingProvenanceDeclared),
				mustCanonicalBindingWithProvenance(t, "max_conns", "20", model.BindingProvenanceDeclared),
			},
			raw: []storage.ConflictingBinding{
				{
					Parameter:         "llm_timeout",
					OtherDecisionID:   decB,
					OtherValue:        "30s",
					OtherProvenance:   model.BindingProvenanceDeclared,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s and max_conns to 50",
				},
				{
					Parameter:         "max_conns",
					OtherDecisionID:   decB,
					OtherValue:        "50",
					OtherProvenance:   model.BindingProvenanceExtracted,
					OtherAgentID:      "agent-b",
					OtherProject:      &proj,
					OtherDecisionType: "architecture",
					OtherOutcome:      "Set llm_timeout to 30s and max_conns to 50",
				},
			},
			wantMethod: scoringMethodBindingExtracted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildBindingConflicts(baseDecision, orgID, tc.bindings, tc.raw)
			require.Len(t, got, 1)
			assert.Equal(t, tc.wantMethod, got[0].ScoringMethod)
		})
	}
}

func TestScoreBindingsWithStore_GroupsAndSkipsInLLMScoring(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	decA := uuid.New()
	decCollided := uuid.New()
	decOther := uuid.New()
	groupID := uuid.New()
	proj := "akashi"
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)

	embTopic := pgvector.NewVector([]float32{1, 0, 0, 0})
	embOutA := pgvector.NewVector([]float32{1, 0, 0, 0})
	embOutB := pgvector.NewVector([]float32{0, 1, 0, 0})

	d := model.Decision{
		ID:               decA,
		OrgID:            orgID,
		AgentID:          "agent-a",
		DecisionType:     "architecture",
		Outcome:          "Set db_pool_max=20 and statement_timeout=5s",
		Confidence:       0.9,
		Project:          &proj,
		ValidFrom:        now,
		TransactionTime:  now,
		Embedding:        &embTopic,
		OutcomeEmbedding: &embOutA,
	}

	store := &mockBindingStore{
		bindings: []model.Binding{
			mustCanonicalBinding(t, "db_pool_max", "20"),
			mustCanonicalBinding(t, "statement_timeout", "5s"),
		},
		conflicting: []storage.ConflictingBinding{
			{
				Parameter:         "db_pool_max",
				OtherDecisionID:   decCollided,
				OtherValue:        "50",
				OtherAgentID:      "agent-b",
				OtherProject:      &proj,
				OtherDecisionType: "deployment",
				OtherOutcome:      "Use db_pool_max=50 and statement_timeout=30s",
			},
			{
				Parameter:         "statement_timeout",
				OtherDecisionID:   decCollided,
				OtherValue:        "30s",
				OtherAgentID:      "agent-b",
				OtherProject:      &proj,
				OtherDecisionType: "deployment",
				OtherOutcome:      "Use db_pool_max=50 and statement_timeout=30s",
			},
		},
		groupID: groupID,
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scorer := NewScorer(nil, logger, 0.3, NoopValidator{}, 1, 0)

	collided, complete := scorer.scoreBindingsWithStore(ctx, store, d, orgID)
	require.True(t, complete)
	require.Len(t, collided, 1)
	_, ok := collided[decCollided]
	assert.True(t, ok, "scoreBindings must return colliding OtherDecisionIDs")

	require.Len(t, store.inserted, 1, "two colliding parameters on the same pair must insert ONE aggregated conflict")
	inserted := store.inserted[0]
	assert.Equal(t, scoringMethodBinding, inserted.ScoringMethod)
	assert.Equal(t, "deployment", inserted.DecisionTypeB)
	assert.Equal(t, "Use db_pool_max=50 and statement_timeout=30s", inserted.OutcomeB)
	require.NotNil(t, inserted.Severity)
	assert.Equal(t, "high", *inserted.Severity)
	require.NotNil(t, inserted.GroupID)
	assert.Equal(t, groupID, *inserted.GroupID)
	assert.Equal(t, 1, store.groupCalls)

	store.existing = true
	replayed, complete := scorer.scoreBindingsWithStore(ctx, store, d, orgID)
	require.True(t, complete)
	assert.Equal(t, collided, replayed)

	store.insertErr = context.DeadlineExceeded
	failed, complete := scorer.scoreBindingsWithStore(ctx, store, d, orgID)
	assert.False(t, complete)
	assert.Equal(t, collided, failed, "don't send a known collision to the LLM on a database error")

	// Verify binding-collided pairs are skipped in candidate ranking/LLM scoring
	// while non-colliding candidates still proceed.
	candidates := []model.Decision{
		{
			ID:               decCollided,
			AgentID:          "agent-b",
			DecisionType:     "deployment",
			Outcome:          "Use db_pool_max=50",
			Confidence:       0.9,
			ValidFrom:        now,
			Embedding:        &embTopic,
			OutcomeEmbedding: &embOutB,
		},
		{
			ID:               decOther,
			AgentID:          "agent-c",
			DecisionType:     "architecture",
			Outcome:          "Switch to SQLite",
			Confidence:       0.9,
			ValidFrom:        now,
			Embedding:        &embTopic,
			OutcomeEmbedding: &embOutB,
		},
	}

	ranked, _, rankErr := scorer.scoreAndRankCandidates(ctx, d, orgID, candidates, nil, collided, nil)
	require.NoError(t, rankErr)
	require.Len(t, ranked, 1, "binding-collided candidate must be skipped from Qdrant/LLM scoring")
	assert.Equal(t, decOther, ranked[0].cand.ID)
}
