//go:build !lite && integration

package storage_test

import (
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/migrations"
)

func TestEraseConflictCopies(t *testing.T) {
	for _, first := range []bool{false, true} {
		ctx := t.Context()
		org := isolatedTestOrg(t)
		trace := func(actor, outcome string) uuid.UUID {
			_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
				OrgID: org, AgentID: actor, Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Confidence: 0.9},
			})
			require.NoError(t, err)
			return d.ID
		}
		left, right := "private alpha", "private beta"
		a, b := trace("writer", left), trace("editor", right)
		reason, question := "alpha conflicts with beta", "should alpha replace beta?"
		c := model.DecisionConflict{OrgID: org, DecisionAID: a, DecisionBID: b, AgentA: "writer", AgentB: "editor",
			DecisionTypeA: "policy", DecisionTypeB: "policy", ConflictKind: model.ConflictKindCrossAgent,
			OutcomeA: left, OutcomeB: right, ClaimTextA: &left, ClaimTextB: &right, Explanation: &reason, DisputedQuestion: &question}
		id, err := testDB.InsertScoredConflict(ctx, c)
		require.NoError(t, err)
		_, err = testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{OrgID: org, SupersedingID: a, SupersededID: b, SuggestedBy: "detector:llm_supersession", Reason: reason})
		require.NoError(t, err)
		before, err := testDB.GetConflict(ctx, id, org)
		require.NoError(t, err)
		require.NotNil(t, before.GroupID)
		require.NotNil(t, before.Explanation)
		erase, keep := before.DecisionAID, before.DecisionBID
		if !first {
			erase, keep = keep, erase
		}
		_, err = testDB.EraseDecision(ctx, org, erase, "request", "owner", nil)
		require.NoError(t, err)
		after, err := testDB.GetConflict(ctx, id, org)
		require.NoError(t, err)
		assert.Equal(t, before.Status, after.Status)
		assert.Nil(t, after.Explanation)
		assert.Nil(t, after.DisputedQuestion)
		if first {
			assert.Equal(t, storage.ErasedSentinel, after.OutcomeA)
			assert.Nil(t, after.ClaimTextA)
			assert.Equal(t, before.OutcomeB, after.OutcomeB)
		} else {
			assert.Equal(t, storage.ErasedSentinel, after.OutcomeB)
			assert.Nil(t, after.ClaimTextB)
			assert.Equal(t, before.OutcomeA, after.OutcomeA)
		}
		var clean bool
		require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT group_topic IS NULL AND
       (SELECT suggested_reason IS NULL FROM decision_supersedes WHERE org_id=$1 AND superseding_id=$3 AND superseded_id=$4)
     FROM conflict_groups WHERE org_id=$1 AND id=$2`, org, *before.GroupID, a, b).Scan(&clean))
		assert.True(t, clean)
		_, inserted, err := testDB.UpsertScoredConflict(ctx, c)
		require.NoError(t, err)
		require.False(t, inserted)
		groups, err := testDB.ListConflictGroups(ctx, org, storage.ConflictGroupFilters{}, 10, 0)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.NotNil(t, groups[0].GroupTopic)
		remaining, err := testDB.GetDecision(ctx, org, keep, storage.GetDecisionOpts{})
		require.NoError(t, err)
		assert.Equal(t, remaining.Outcome, *groups[0].GroupTopic)
		_, err = testDB.EraseDecision(ctx, org, keep, "request", "owner", nil)
		require.NoError(t, err)
		groups, err = testDB.ListConflictGroups(ctx, org, storage.ConflictGroupFilters{}, 10, 0)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		assert.Nil(t, groups[0].GroupTopic)
	}
}

func TestConcurrentErasureIsIdempotent(t *testing.T) {
	pair := createScoringPair(t)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = testDB.EraseDecision(t.Context(), pair.OrgID, pair.SourceID, "request", "owner", nil)
		})
	}
	wg.Wait()
	successes := 0
	for _, err := range errs {
		if err == nil {
			successes++
			continue
		}
		assert.ErrorIs(t, err, storage.ErrAlreadyErased)
	}
	assert.Equal(t, 1, successes)
}

// Rehearse an upgrade with both sides already erased. Use the same decision
// IDs in another tenant to expose a missing organization join in the backfill.
func TestConflictErasureUpgrade(t *testing.T) {
	ctx := t.Context()
	db := migrationPool(t, 1)
	tx, err := db.Pool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
		CREATE TABLE organizations (id uuid PRIMARY KEY);
		CREATE TABLE decision_erasures (org_id uuid, decision_id uuid);
		CREATE TABLE conflict_groups (org_id uuid, group_topic text);
		CREATE TABLE scored_conflicts (org_id uuid, decision_a_id uuid, decision_b_id uuid,
			outcome_a text, outcome_b text, claim_text_a text, claim_text_b text,
			disputed_question text, explanation text);
		CREATE TABLE decision_supersedes (org_id uuid, superseding_id uuid, superseded_id uuid,
			relationship text, suggested_reason text);`)
	require.NoError(t, err)
	tenant, other, a, b := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, org := range []uuid.UUID{tenant, other} {
		_, err = tx.Exec(ctx, `WITH inserted AS (INSERT INTO organizations VALUES ($1)),
			g AS (INSERT INTO conflict_groups VALUES ($1,'old topic')),
			s AS (INSERT INTO decision_supersedes VALUES ($1,$2,$3,'suggested','old reason'))
			INSERT INTO scored_conflicts VALUES ($1,$2,$3,'A','B','A claim','B claim','question','reason')`, org, a, b)
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO decision_erasures VALUES ($1,$2),($1,$3)`, tenant, a, b)
	require.NoError(t, err)
	script, err := migrations.FS.ReadFile("116_conflict_erasure.sql")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(script))
	require.NoError(t, err)
	var scrubbed, untouched bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT outcome_a='[erased]' AND outcome_b='[erased]'
		AND claim_text_a IS NULL AND claim_text_b IS NULL AND disputed_question IS NULL AND explanation IS NULL
		AND (SELECT group_topic IS NULL FROM conflict_groups WHERE org_id=$1)
		AND (SELECT suggested_reason IS NULL FROM decision_supersedes WHERE org_id=$1)
		FROM scored_conflicts WHERE org_id=$1`, tenant).Scan(&scrubbed))
	assert.True(t, scrubbed)
	require.NoError(t, tx.QueryRow(ctx, `SELECT outcome_a='A' AND outcome_b='B' AND disputed_question='question'
		AND explanation='reason' AND (SELECT suggested_reason='old reason' FROM decision_supersedes WHERE org_id=$1)
		FROM scored_conflicts WHERE org_id=$1`, other).Scan(&untouched))
	assert.True(t, untouched)
}
