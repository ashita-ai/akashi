//go:build !lite && integration

package storage_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// A binding conflict has no false-positive rate to estimate — it is a join, and
// its correctness is entirely in the scoping conditions. Each test here pins one
// of them, because a missing condition does not fail loudly: it produces a
// confident conflict that is wrong, which is worse than the judge being unsure.

func bindingDecision(t *testing.T, ctx context.Context, agentID, outcome string, project *string, bindings []model.Binding) model.Decision {
	t.Helper()
	run, err := testDB.CreateRun(ctx, model.CreateRunRequest{AgentID: agentID})
	require.NoError(t, err)

	// decisions.project is a generated column derived from agent_context
	// (migration 052), so project scoping is exercised by setting the context
	// rather than the column.
	agentCtx := map[string]any{}
	if project != nil {
		agentCtx["project"] = *project
	}
	d, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agentID, OrgID: uuid.Nil,
		DecisionType: "architecture", Outcome: outcome, Confidence: 0.8,
		AgentContext: agentCtx,
	})
	require.NoError(t, err)
	d.Project = project

	canon, err := model.CanonicalizeBindings(bindings)
	require.NoError(t, err)
	for i := range canon {
		canon[i].DecisionID = d.ID
		canon[i].OrgID = uuid.Nil
	}
	require.NoError(t, testDB.CreateBindingsBatch(ctx, canon))
	d.Bindings = canon
	return d
}

func bind(parameter, value string) model.Binding {
	return model.Binding{Parameter: parameter, Value: value}
}

func TestFindConflictingBindings_DifferentValueConflicts(t *testing.T) {
	ctx := context.Background()
	proj := "binding-test-" + uuid.New().String()[:8]
	param := "qdrant.create_field_index_on_startup." + uuid.New().String()[:8]

	first := bindingDecision(t, ctx, "planner", "run index creation at startup", &proj,
		[]model.Binding{bind(param, "true")})
	second := bindingDecision(t, ctx, "reviewer", "use versioned migrations instead", &proj,
		[]model.Binding{bind(param, "false")})

	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, first.ID, got[0].OtherDecisionID)
	assert.Equal(t, "true", got[0].OtherValue)
	assert.Equal(t, model.BindingProvenanceDeclared, got[0].OtherProvenance)
	assert.Equal(t, "architecture", got[0].OtherDecisionType)
	assert.Equal(t, "run index creation at startup", got[0].OtherOutcome)
}

func TestBindings_ProvenanceRoundTripAndExtractedConflictMethod(t *testing.T) {
	ctx := context.Background()
	proj := "binding-prov-" + uuid.New().String()[:8]
	param := "worker.concurrency." + uuid.New().String()[:8]

	first := bindingDecision(t, ctx, "planner", "set worker concurrency to 4", &proj,
		[]model.Binding{{Parameter: param, Value: "4", Provenance: model.BindingProvenanceExtracted}})
	second := bindingDecision(t, ctx, "reviewer", "set worker concurrency to 16", &proj,
		[]model.Binding{{Parameter: param, Value: "16", Provenance: model.BindingProvenanceDeclared}})

	stored, err := testDB.GetBindingsByDecision(ctx, first.ID, uuid.Nil)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, model.BindingProvenanceExtracted, stored[0].Provenance)

	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, first.ID, got[0].OtherDecisionID)
	assert.Equal(t, model.BindingProvenanceExtracted, got[0].OtherProvenance)

	// Migration 112 widens scored_conflicts_scoring_method_check to allow binding_extracted_v1.
	rel := "contradiction"
	q := "the value of " + param
	_, err = testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		ConflictKind:     model.ConflictKindCrossAgent,
		DecisionAID:      second.ID,
		DecisionBID:      first.ID,
		OrgID:            uuid.Nil,
		AgentA:           "reviewer",
		AgentB:           "planner",
		DecisionTypeA:    "architecture",
		DecisionTypeB:    "architecture",
		OutcomeA:         second.Outcome,
		OutcomeB:         first.Outcome,
		ScoringMethod:    "binding_extracted_v1",
		Relationship:     &rel,
		Status:           "open",
		DisputedQuestion: &q,
	})
	require.NoError(t, err)
}

// Agreement is not conflict. Two agents independently setting a parameter the
// same way is the system working.
func TestFindConflictingBindings_SameValueIsNotAConflict(t *testing.T) {
	ctx := context.Background()
	proj := "binding-agree-" + uuid.New().String()[:8]
	param := "cache.ttl." + uuid.New().String()[:8]

	bindingDecision(t, ctx, "planner", "cache for five minutes", &proj, []model.Binding{bind(param, "5m")})
	second := bindingDecision(t, ctx, "reviewer", "confirmed five minute cache", &proj,
		[]model.Binding{bind(param, "5m")})

	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Spelling variants of one parameter name must join, or two agents describing
// the same knob differently silently never conflict.
func TestFindConflictingBindings_SpellingVariantsJoin(t *testing.T) {
	ctx := context.Background()
	proj := "binding-spelling-" + uuid.New().String()[:8]
	suffix := uuid.New().String()[:8]

	bindingDecision(t, ctx, "planner", "camel spelling", &proj,
		[]model.Binding{bind("cacheEvictionPolicy"+suffix, "lru")})
	second := bindingDecision(t, ctx, "reviewer", "snake spelling", &proj,
		[]model.Binding{bind("cache_eviction_policy"+suffix, "lfu")})

	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	assert.Len(t, got, 1, "camelCase and snake_case spellings of one parameter must join")
}

// Two services can legitimately set a parameter of the same name to different
// values. Cross-project collision was the leading false-positive source before
// projects were recorded, and it must not come back through this path.
func TestFindConflictingBindings_DifferentProjectsDoNotConflict(t *testing.T) {
	ctx := context.Background()
	param := "log.level." + uuid.New().String()[:8]
	projA := "svc-a-" + uuid.New().String()[:8]
	projB := "svc-b-" + uuid.New().String()[:8]

	bindingDecision(t, ctx, "planner", "service A logs at debug", &projA, []model.Binding{bind(param, "debug")})
	second := bindingDecision(t, ctx, "planner", "service B logs at info", &projB, []model.Binding{bind(param, "info")})

	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	assert.Empty(t, got, "the same parameter name in two projects is not one parameter")
}

// A superseded decision no longer binds anything. Without the valid_to filter a
// decision would conflict with the very decision that replaced it, which is the
// most confusing possible output: the fix reported as the problem.
func TestFindConflictingBindings_SupersededDecisionsExcluded(t *testing.T) {
	ctx := context.Background()
	proj := "binding-superseded-" + uuid.New().String()[:8]
	param := "retry.max." + uuid.New().String()[:8]

	first := bindingDecision(t, ctx, "planner", "retry three times", &proj, []model.Binding{bind(param, "3")})
	_, err := testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to = now() WHERE id = $1`, first.ID)
	require.NoError(t, err)

	second := bindingDecision(t, ctx, "planner", "retry five times", &proj, []model.Binding{bind(param, "5")})
	got, err := testDB.FindConflictingBindings(ctx, second.ID, uuid.Nil, second.Bindings)
	require.NoError(t, err)
	assert.Empty(t, got, "a retired decision must not conflict with its own replacement")
}

// Re-tracing a decision must not make it conflict with itself.
func TestFindConflictingBindings_ExcludesSelf(t *testing.T) {
	ctx := context.Background()
	proj := "binding-self-" + uuid.New().String()[:8]
	param := "flag." + uuid.New().String()[:8]

	d := bindingDecision(t, ctx, "planner", "set the flag", &proj, []model.Binding{bind(param, "on")})
	got, err := testDB.FindConflictingBindings(ctx, d.ID, uuid.Nil, d.Bindings)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Decisions with no project recorded form their own scope; they must not match
// project-scoped decisions, since "unknown project" is not a wildcard.
func TestFindConflictingBindings_NullProjectIsItsOwnScope(t *testing.T) {
	ctx := context.Background()
	param := "timeout." + uuid.New().String()[:8]
	proj := "known-" + uuid.New().String()[:8]

	bindingDecision(t, ctx, "planner", "no project recorded", nil, []model.Binding{bind(param, "10s")})
	withProject := bindingDecision(t, ctx, "planner", "project recorded", &proj, []model.Binding{bind(param, "30s")})

	got, err := testDB.FindConflictingBindings(ctx, withProject.ID, uuid.Nil, withProject.Bindings)
	require.NoError(t, err)
	assert.Empty(t, got, "an unrecorded project must not act as a wildcard")

	// But two project-less decisions do share a scope.
	otherNull := bindingDecision(t, ctx, "reviewer", "also no project", nil, []model.Binding{bind(param, "60s")})
	got, err = testDB.FindConflictingBindings(ctx, otherNull.ID, uuid.Nil, otherNull.Bindings)
	require.NoError(t, err)
	assert.Len(t, got, 1, "two project-less decisions share the project-less scope")
}

// The unique constraint is what stops a decision contradicting itself in one
// trace; CanonicalizeBindings refuses it earlier, so this pins the backstop.
func TestCreateBindingsBatch_RejectsDuplicateParameterPerDecision(t *testing.T) {
	ctx := context.Background()
	proj := "binding-dup-" + uuid.New().String()[:8]
	d := bindingDecision(t, ctx, "planner", "first binding", &proj,
		[]model.Binding{bind("dup.param."+uuid.New().String()[:8], "a")})

	dup := d.Bindings[0]
	dup.ID = uuid.New()
	dup.Value, dup.ValueKey = "b", "b"
	err := testDB.CreateBindingsBatch(ctx, []model.Binding{dup})
	assert.Error(t, err, "the unique constraint must reject a second value for one parameter on one decision")
}

// A binding written without canonical keys would be stored blank and never
// join, failing silently. The writer refuses it instead.
func TestCreateBindingsBatch_RefusesUncanonicalizedBinding(t *testing.T) {
	ctx := context.Background()
	err := testDB.CreateBindingsBatch(ctx, []model.Binding{{
		ID: uuid.New(), DecisionID: uuid.New(), OrgID: uuid.Nil,
		Parameter: "p", Value: "v", // no ParameterKey / ValueKey
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "canonical key")
}

// A binding conflict is the one case where the disputed question is exact
// rather than a model's best statement of what the disagreement is about: the
// parameter itself is the question. Verifying it round-trips here keeps the
// binding path and the judge path reporting the same field.
func TestBindingConflict_CarriesDisputedQuestion(t *testing.T) {
	ctx := context.Background()
	proj := "binding-dq-" + uuid.New().String()[:8]
	param := "cache.ttl." + uuid.New().String()[:8]

	first := bindingDecision(t, ctx, "planner", "cache five minutes", &proj, []model.Binding{bind(param, "5m")})
	second := bindingDecision(t, ctx, "reviewer", "cache ten minutes", &proj, []model.Binding{bind(param, "10m")})

	question := "the value of " + param
	relationship := "contradiction"
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		ConflictKind:     model.ConflictKindCrossAgent,
		DecisionAID:      second.ID,
		DecisionBID:      first.ID,
		OrgID:            uuid.Nil,
		AgentA:           "reviewer",
		AgentB:           "planner",
		DecisionTypeA:    "architecture",
		DecisionTypeB:    "architecture",
		OutcomeA:         second.Outcome,
		OutcomeB:         first.Outcome,
		ScoringMethod:    "binding_v1",
		Relationship:     &relationship,
		Status:           "open",
		DisputedQuestion: &question,
	})
	require.NoError(t, err)

	conflicts, err := testDB.ListConflicts(ctx, uuid.Nil, storage.ConflictFilters{}, 200, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		if c.ID == id {
			require.NotNil(t, c.DisputedQuestion)
			assert.Equal(t, question, *c.DisputedQuestion)
			assert.Equal(t, "binding_v1", c.ScoringMethod,
				"binding conflicts must stay distinguishable from judge verdicts")
			return
		}
	}
	t.Fatal("binding conflict not found")
}

func TestBindingLookupRequiresActiveSource(t *testing.T) {
	ctx := t.Context()
	param := "scoped." + uuid.NewString()
	bindingDecision(t, ctx, "same-org", "old", nil, []model.Binding{bind(param, "old")})
	source := bindingDecision(t, ctx, "source", "new", nil, []model.Binding{bind(param, "new")})
	require.NoError(t, testDB.RetractDecision(ctx, uuid.Nil, source.ID, "retired", "reviewer", nil))
	for _, id := range []uuid.UUID{uuid.New(), source.ID} {
		got, err := testDB.FindConflictingBindings(ctx, id, uuid.Nil, source.Bindings)
		require.NoError(t, err)
		require.Empty(t, got, "a missing or retired source is not a null-project decision")
	}
}

func TestBindingLookupKeepsWholePairs(t *testing.T) {
	ctx := t.Context()
	project := "binding-cap-" + uuid.NewString()
	var mine, other []model.Binding
	for i := range model.MaxBindingsPerDecision {
		param := fmt.Sprintf("database.parameter.%d", i)
		mine = append(mine, bind(param, "a"))
		other = append(other, bind(param, "b"))
	}
	source := bindingDecision(t, ctx, "planner", "original", &project, mine)
	// Seven complete matches exceed the old 100-row cap even though the
	// number of distinct conflicting decisions is small.
	for range 7 {
		bindingDecision(t, ctx, "other", "opposite", &project, other)
	}
	got, err := testDB.FindConflictingBindings(ctx, source.ID, uuid.Nil, source.Bindings)
	require.NoError(t, err)
	counts := map[uuid.UUID]int{}
	for _, match := range got {
		counts[match.OtherDecisionID]++
	}
	require.Len(t, counts, 7)
	for _, n := range counts {
		require.Equal(t, model.MaxBindingsPerDecision, n)
	}
	again, err := testDB.FindConflictingBindings(ctx, source.ID, uuid.Nil, source.Bindings)
	require.NoError(t, err)
	require.Equal(t, got, again)
}

func TestCreateBindingsBatchRejectsWrongTenantAndErasure(t *testing.T) {
	ctx := t.Context()
	owner := bindingDecision(t, ctx, "planner", "source", nil, nil)
	otherOrg := uuid.New()
	_, err := testDB.Pool().Exec(ctx, "INSERT INTO organizations(id,name,slug) VALUES($1,$2,$2)", otherOrg, otherOrg.String())
	require.NoError(t, err)
	bs, err := model.CanonicalizeBindings([]model.Binding{bind("cache.ttl", "5s")})
	require.NoError(t, err)
	bs[0].DecisionID = owner.ID
	bs[0].OrgID = otherOrg
	require.ErrorIs(t, testDB.CreateBindingsBatch(ctx, bs), storage.ErrNotFound)
	_, err = testDB.EraseDecision(ctx, uuid.Nil, owner.ID, "test", "reviewer", nil)
	require.NoError(t, err)
	bs[0].OrgID = uuid.Nil
	require.ErrorIs(t, testDB.CreateBindingsBatch(ctx, bs), storage.ErrNotFound)
}

func TestFindConflictingBindingsNumericPrefixes(t *testing.T) {
	ctx := t.Context()
	project := "binding-sign-" + uuid.NewString()
	a := bindingDecision(t, ctx, "planner", "first", &project, []model.Binding{
		bind("offset", "-1"), bind("scale", ".5"), bind("rate", "-.5"),
		bind("limit", "-1 S"), bind("driver", "PostgreSQL Only"), bind("runtime", ".NET"),
	})
	b := bindingDecision(t, ctx, "reviewer", "second", &project, []model.Binding{
		bind("offset", "1"), bind("scale", "5"), bind("rate", "-5"),
		bind("limit", "-1-s"), bind("driver", "postgresql-only"), bind("runtime", "net"),
	})
	for _, d := range []model.Decision{a, b} {
		stored, err := testDB.GetBindingsByDecision(ctx, d.ID, d.OrgID)
		require.NoError(t, err)
		for _, row := range stored {
			if row.Parameter == "offset" {
				require.Equal(t, "1", row.ValueKey, "the persisted key is unchanged")
			}
		}
		got, err := testDB.FindConflictingBindings(ctx, d.ID, d.OrgID, stored)
		require.NoError(t, err)
		var keys []string
		for _, item := range got {
			keys = append(keys, item.Parameter)
		}
		require.ElementsMatch(t, []string{"offset", "scale", "rate"}, keys)
	}
}
