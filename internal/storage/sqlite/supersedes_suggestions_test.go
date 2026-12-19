package sqlite_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestInsertSupersedesSuggestion_BasicAndIdempotent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "claude-code", "ARD-958 layer-2 implementation")
	b := createTestDecision(t, db, orgID, "claude-code", "ARD-958 layer-3 refinement")

	conf := float32(0.82)
	first := storage.SupersedesSuggestionInsert{
		OrgID:         orgID,
		SupersedingID: b.ID,
		SupersededID:  a.ID,
		SuggestedBy:   "detector:same_agent_same_ticket",
		Confidence:    &conf,
		Reason:        `same agent "claude-code", same ticket "ARD-958"`,
	}
	mustInsertSuggestion(t, db, ctx, first)

	got, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, b.ID, got[0].SupersedingID)
	assert.Equal(t, a.ID, got[0].SupersededID)
	assert.Equal(t, "detector:same_agent_same_ticket", got[0].SuggestedBy)
	require.NotNil(t, got[0].Confidence)
	assert.InDelta(t, 0.82, *got[0].Confidence, 0.001)
	assert.Equal(t, `same agent "claude-code", same ticket "ARD-958"`, got[0].Reason)

	// Re-insert is a no-op (ON CONFLICT DO NOTHING). Different reason on
	// retry is intentionally discarded — the first detector observation wins.
	second := first
	second.Reason = "noop on retry"
	mustInsertSuggestion(t, db, ctx, second)

	got, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	require.Len(t, got, 1, "duplicate insert must not create a second row")
	assert.Equal(t, `same agent "claude-code", same ticket "ARD-958"`, got[0].Reason,
		"first observation's reason is preserved on retry")
}

func TestInsertSupersedesSuggestion_RejectsEmptySource(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "first")
	b := createTestDecision(t, db, orgID, "agent", "second")

	_, err := db.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID:         orgID,
		SupersedingID: b.ID,
		SupersededID:  a.ID,
		SuggestedBy:   "",
	})
	require.Error(t, err, "empty suggested_by must be rejected")
}

func TestInsertSupersedesSuggestion_RejectsSelfReference(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "only")

	_, err := db.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID:         orgID,
		SupersedingID: a.ID,
		SupersededID:  a.ID,
		SuggestedBy:   "detector:test",
	})
	require.Error(t, err, "self-supersession must be rejected")
}

func TestListSupersedesSuggestionsForDecisions_FiltersByOrgAndIDs(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "a")
	b := createTestDecision(t, db, orgID, "agent", "b")
	c := createTestDecision(t, db, orgID, "agent", "c")

	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: b.ID, SupersededID: a.ID,
		SuggestedBy: "detector:t",
	})
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: c.ID, SupersededID: a.ID,
		SuggestedBy: "detector:t",
	})

	// Empty input → nil, no error.
	out, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, nil)
	require.NoError(t, err)
	assert.Empty(t, out)

	// Single ID returns its suggestion only.
	out, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{c.ID})
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, c.ID, out[0].SupersedingID)

	// Multiple IDs — both rows returned.
	out, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID, c.ID})
	require.NoError(t, err)
	require.Len(t, out, 2)

	// Check also needs incoming links. Both endpoints in the input still
	// produce just one copy of a given link.
	incoming, err := db.ListSupersedesSuggestionsForCheck(ctx, orgID, []uuid.UUID{a.ID})
	require.NoError(t, err)
	require.Equal(t, out, incoming)
	both, err := db.ListSupersedesSuggestionsForCheck(ctx, orgID, []uuid.UUID{a.ID, b.ID})
	require.NoError(t, err)
	require.Equal(t, out, both)
	otherOrg, err := db.ListSupersedesSuggestionsForCheck(ctx, uuid.New(), []uuid.UUID{a.ID, b.ID})
	require.NoError(t, err)
	require.Empty(t, otherOrg)

	// Unknown ID returns no results without error.
	out, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{uuid.New()})
	require.NoError(t, err)
	assert.Empty(t, out)
}

func TestListSupersedesSuggestions_ExcludesConfirmedRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "first")
	// Confirmed link via supersedes_id triggers the migration-104 trigger,
	// which inserts a 'supersedes' row, not a 'suggested' one.
	supersedesA := a.ID
	_, b, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "agent",
		OrgID:   orgID,
		Decision: model.Decision{
			DecisionType: "test-type",
			Outcome:      "explicit supersession",
			Confidence:   0.9,
			SupersedesID: &supersedesA,
		},
	})
	require.NoError(t, err)

	got, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	assert.Empty(t, got, "confirmed 'supersedes' rows must not appear in the suggestion list")
}

func TestDeleteOldSupersedesSuggestions(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "a")
	b := createTestDecision(t, db, orgID, "agent", "b")

	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: b.ID, SupersededID: a.ID,
		SuggestedBy: "detector:t",
	})

	// Cutoff in the past — no rows pruned.
	n, err := db.DeleteOldSupersedesSuggestions(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(0), n)

	out, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	require.Len(t, out, 1)

	// Cutoff in the future — row pruned.
	n, err = db.DeleteOldSupersedesSuggestions(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)

	out, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	assert.Empty(t, out)
}

func TestDeleteOldSupersedesSuggestions_DoesNotTouchConfirmedRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "first")
	supersedesA := a.ID
	_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "agent",
		OrgID:   orgID,
		Decision: model.Decision{
			DecisionType: "test-type",
			Outcome:      "explicit supersession",
			Confidence:   0.9,
			SupersedesID: &supersedesA,
		},
	})
	require.NoError(t, err)

	// Wide cutoff — would prune everything if the WHERE clause was wrong.
	n, err := db.DeleteOldSupersedesSuggestions(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(0), n, "confirmed rows must be untouched by the suggestion-only delete")
}

// TestTrigger_RetiresMatchingSuggestionOnConfirm verifies the SQLite mirror
// of migration 106's PG trigger extension: when an agent confirms a
// supersedes_id link, the matching latent suggestion from the same agent is
// dropped atomically with the confirmed-row insert.
func TestTrigger_RetiresMatchingSuggestionOnConfirm(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	earlier := createTestDecision(t, db, orgID, "claude-code", "ARD-958 layer-2")
	latent := createTestDecision(t, db, orgID, "claude-code", "ARD-958 layer-3")

	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID:         orgID,
		SupersedingID: latent.ID,
		SupersededID:  earlier.ID,
		SuggestedBy:   "detector:same_agent_same_ticket",
	})

	got, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{latent.ID})
	require.NoError(t, err)
	require.Len(t, got, 1, "precondition: suggestion visible before confirm")

	supersedesEarlier := earlier.ID
	_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "claude-code",
		OrgID:   orgID,
		Decision: model.Decision{
			DecisionType: "implementation",
			Outcome:      "ARD-958 explicit supersession",
			Confidence:   0.9,
			SupersedesID: &supersedesEarlier,
		},
	})
	require.NoError(t, err)

	got, err = db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{latent.ID})
	require.NoError(t, err)
	assert.Empty(t, got, "trigger must retire the latent suggestion on confirm")
}

// TestTrigger_RetireSuggestionScopedByAgent verifies the SQLite trigger only
// retires suggestions from the SAME agent that confirmed — suggestions from
// other agents pointing at the same predecessor must survive.
func TestTrigger_RetireSuggestionScopedByAgent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	earlier := createTestDecision(t, db, orgID, "agent-A", "shared predecessor")
	latentA := createTestDecision(t, db, orgID, "agent-A", "agent A latent")
	latentB := createTestDecision(t, db, orgID, "agent-B", "agent B latent")

	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: latentA.ID, SupersededID: earlier.ID,
		SuggestedBy: "detector:same_agent_same_ticket",
	})
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: latentB.ID, SupersededID: earlier.ID,
		SuggestedBy: "detector:same_agent_same_ticket",
	})

	supersedesEarlier := earlier.ID
	_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "agent-A",
		OrgID:   orgID,
		Decision: model.Decision{
			DecisionType: "implementation",
			Outcome:      "agent A explicit supersession",
			Confidence:   0.9,
			SupersedesID: &supersedesEarlier,
		},
	})
	require.NoError(t, err)

	gotA, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{latentA.ID})
	require.NoError(t, err)
	assert.Empty(t, gotA, "agent A's suggestion retired by their own confirm")

	gotB, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{latentB.ID})
	require.NoError(t, err)
	assert.Len(t, gotB, 1, "agent B's suggestion must survive — A's confirm is not B's")
}

// mustInsertSuggestion inserts and asserts the write succeeded, for the call
// sites that are not exercising the inverse-link guard. Tests that care about
// the guard call InsertSupersedesSuggestion directly and assert on the returned
// inverseExists flag.
func mustInsertSuggestion(t *testing.T, db *sqlite.LiteDB, ctx context.Context, s storage.SupersedesSuggestionInsert) bool {
	t.Helper()
	inverseExists, err := db.InsertSupersedesSuggestion(ctx, s)
	require.NoError(t, err)
	return inverseExists
}

// Direction is no longer a function of stored data — it is whatever the judge
// answered on that pass, sampled at the provider's default temperature. The key
// is the ordered pair, so without this guard two passes that disagree about
// which decision retired which would both persist, leaving contradictory
// agent-facing claims with no reconciliation path.
func TestInsertSupersedesSuggestion_RefusesInverseLink(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil

	a := createTestDecision(t, db, orgID, "agent", "first")
	b := createTestDecision(t, db, orgID, "agent", "second")

	inverseExists := mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: b.ID, SupersededID: a.ID,
		SuggestedBy: "detector:llm_supersession",
	})
	assert.False(t, inverseExists, "first write has no inverse to contend with")

	// Same pair, opposite direction — the judge flipped its answer.
	inverseExists = mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: a.ID, SupersededID: b.ID,
		SuggestedBy: "detector:llm_supersession",
	})
	assert.True(t, inverseExists, "the opposing direction must be reported, not written")

	fromB, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{b.ID})
	require.NoError(t, err)
	assert.Len(t, fromB, 1, "the original link stands")

	fromA, err := db.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{a.ID})
	require.NoError(t, err)
	assert.Empty(t, fromA, "the contradicting inverse link must not have been written")
}

func TestListPendingSupersedesSuggestions_JoinsMetadataAndScopesOrg(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	otherOrgID := uuid.New()
	_, err := db.RawDB().ExecContext(ctx,
		`INSERT INTO organizations (id, name, slug, plan) VALUES (?, 'Other Org', 'other-org', 'oss')`,
		otherOrgID.String(),
	)
	require.NoError(t, err)

	oldA := createTestDecision(t, db, orgID, "agent-old", "use polling")
	newA := createTestDecision(t, db, orgID, "agent-new", "use webhooks")
	otherOld := createTestDecision(t, db, otherOrgID, "other-agent", "other old")
	otherNew := createTestDecision(t, db, otherOrgID, "other-agent", "other new")

	conf := float32(0.88)
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: newA.ID, SupersededID: oldA.ID,
		SuggestedBy: "detector:llm_supersession", Confidence: &conf, Reason: "replaces polling with webhooks",
	})
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: otherOrgID, SupersedingID: otherNew.ID, SupersededID: otherOld.ID,
		SuggestedBy: "detector:llm_supersession",
	})

	pending, err := db.ListPendingSupersedesSuggestions(ctx, orgID, 20)
	require.NoError(t, err)
	require.Len(t, pending, 1, "must stay strictly org-scoped")
	got := pending[0]
	assert.Equal(t, newA.ID, got.SupersedingID)
	assert.Equal(t, oldA.ID, got.SupersededID)
	assert.Equal(t, "use webhooks", got.SupersedingOutcome)
	assert.Equal(t, "agent-new", got.SupersedingAgentID)
	assert.Equal(t, "test-type", got.SupersedingDecisionType)
	assert.Equal(t, "use polling", got.SupersededOutcome)
	assert.Equal(t, "agent-old", got.SupersededAgentID)
	assert.Equal(t, "test-type", got.SupersededDecisionType)
}

func TestConfirmAndDismissSupersedesSuggestion(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	orgID := uuid.Nil
	otherOrgID := uuid.New()

	a := createTestDecision(t, db, orgID, "agent", "v1")
	b := createTestDecision(t, db, orgID, "agent", "v2")
	c := createTestDecision(t, db, orgID, "agent", "v3")

	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: b.ID, SupersededID: a.ID,
		SuggestedBy: "detector:llm_supersession",
	})
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: c.ID, SupersededID: b.ID,
		SuggestedBy: "detector:llm_supersession",
	})

	// Cross-org confirm and dismiss must fail with ErrNotFound.
	err := db.ConfirmSupersedesSuggestion(ctx, otherOrgID, b.ID, a.ID)
	assert.ErrorIs(t, err, storage.ErrNotFound)
	err = db.DismissSupersedesSuggestion(ctx, otherOrgID, c.ID, b.ID)
	assert.ErrorIs(t, err, storage.ErrNotFound)

	// Dismiss (c -> b).
	require.NoError(t, db.DismissSupersedesSuggestion(ctx, orgID, c.ID, b.ID))
	// Second dismiss returns ErrNotFound.
	assert.ErrorIs(t, db.DismissSupersedesSuggestion(ctx, orgID, c.ID, b.ID), storage.ErrNotFound)

	// Confirm (b -> a).
	require.NoError(t, db.ConfirmSupersedesSuggestion(ctx, orgID, b.ID, a.ID))

	// Pending list is now empty.
	pending, err := db.ListPendingSupersedesSuggestions(ctx, orgID, 20)
	require.NoError(t, err)
	assert.Empty(t, pending)

	// Confirmed row cannot be dismissed or confirmed again.
	assert.ErrorIs(t, db.DismissSupersedesSuggestion(ctx, orgID, b.ID, a.ID), storage.ErrNotFound)
	assert.ErrorIs(t, db.ConfirmSupersedesSuggestion(ctx, orgID, b.ID, a.ID), storage.ErrNotFound)

	// Superseded decision a is now invalidated (valid_to IS NOT NULL) and b links to a.
	var validTo sql.NullString
	require.NoError(t, db.RawDB().QueryRowContext(ctx,
		`SELECT valid_to FROM decisions WHERE id = ?`, a.ID.String(),
	).Scan(&validTo))
	assert.True(t, validTo.Valid, "superseded decision should be soft-invalidated on confirm")

	var supersedesID sql.NullString
	require.NoError(t, db.RawDB().QueryRowContext(ctx,
		`SELECT supersedes_id FROM decisions WHERE id = ?`, b.ID.String(),
	).Scan(&supersedesID))
	assert.True(t, supersedesID.Valid)
	assert.Equal(t, a.ID.String(), supersedesID.String)
}

func TestConfirmSupersedesSuggestion_RequiresTwoCurrentDecisions(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	for _, stale := range []string{"successor", "predecessor"} {
		t.Run(stale, func(t *testing.T) {
			old := createTestDecision(t, db, org, "owner", "v1")
			next := createTestDecision(t, db, org, "reviewer", "v2")
			mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
				OrgID: org, SupersedingID: next.ID, SupersededID: old.ID, SuggestedBy: "detector:llm_supersession",
			})
			retire, active := next.ID, old.ID
			if stale == "predecessor" {
				retire, active = old.ID, next.ID
			}
			_, err := db.RawDB().ExecContext(ctx, "UPDATE decisions SET valid_to = datetime('now') WHERE id = ? AND org_id = ? AND valid_to IS NULL", retire.String(), org.String())
			require.NoError(t, err)
			require.ErrorIs(t, db.ConfirmSupersedesSuggestion(ctx, org, next.ID, old.ID), storage.ErrNotFound)
			d, err := db.GetDecisionForScoring(ctx, active, org)
			require.NoError(t, err)
			assert.Nil(t, d.SupersedesID)
			require.NoError(t, db.DismissSupersedesSuggestion(ctx, org, next.ID, old.ID))
		})
	}
}

func TestSupersessionClosesOnlyOpenConflicts(t *testing.T) {
	for _, flow := range []string{"trace", "confirm", "reconcile"} {
		t.Run(flow, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.EnsureDefaultOrg(ctx))
			org := uuid.Nil
			a := createTestDecision(t, db, org, "agent-a", "v1")
			b := createTestDecision(t, db, org, "agent-b", "v2")
			c := createTestDecision(t, db, org, "agent-c", "v3")
			open := insertConflict(t, db, org, c.ID, a.ID, nil)
			closed := insertConflict(t, db, org, a.ID, b.ID, map[string]string{"status": "false_positive"})
			params := storage.CreateTraceParams{OrgID: org, AgentID: "reviewer",
				Decision: model.Decision{DecisionType: "implementation", Outcome: "replacement", Confidence: 0.9, SupersedesID: &a.ID},
			}
			var replacement model.Decision
			var err error
			switch flow {
			case "trace":
				_, replacement, err = db.CreateTraceTx(ctx, params)
			case "confirm":
				mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
					OrgID: org, SupersedingID: b.ID, SupersededID: a.ID, SuggestedBy: "detector:llm_supersession",
				})
				err = db.ConfirmSupersedesSuggestion(ctx, org, b.ID, a.ID)
				replacement = b
			case "reconcile":
				target := insertConflict(t, db, org, b.ID, c.ID, nil)
				params.Decision.SupersedesID = &b.ID
				_, replacement, err = db.CreateTraceAndAdjudicateConflictTx(ctx, params,
					storage.AdjudicateConflictInTraceParams{
						ConflictID: target, ResolvedBy: "reviewer", SupersedesIDs: []uuid.UUID{b.ID, c.ID}, Relationship: "reconciles",
						Audit: storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "agent", Operation: "adjudicate", ResourceType: "conflict"},
					})
				require.NoError(t, err)
				direct, getErr := db.GetConflict(ctx, target, org)
				require.NoError(t, getErr)
				require.NotNil(t, direct)
				assert.Equal(t, strPtr("reviewer"), direct.ResolvedBy)
				params.Decision.SupersedesID = &c.ID
			}
			require.NoError(t, err)
			got, err := db.GetConflict(ctx, open, org)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, "resolved", got.Status)
			assert.Equal(t, &replacement.ID, got.ResolutionDecisionID)
			assert.Nil(t, got.WinningDecisionID)
			assert.Equal(t, strPtr("system:revision"), got.ResolvedBy)
			require.NotNil(t, got.ResolutionNote)
			assert.NotContains(t, *got.ResolutionNote, replacement.ID.String())
			before, err := db.GetConflict(ctx, closed, org)
			require.NoError(t, err)
			require.NotNil(t, before)
			assert.Equal(t, "false_positive", before.Status)

			// A second attempt to retire the same decision must roll back the trace.
			_, _, err = db.CreateTraceTx(ctx, params)
			assert.ErrorIs(t, err, storage.ErrNotFound)
		})
	}
}

func TestAdjudicationRequiresAccessToEveryRetiredPair(t *testing.T) {
	db := newTestDB(t)
	ctx := t.Context()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	a := createTestDecision(t, db, org, "app", "Use a queue")
	b := createTestDecision(t, db, org, "infra", "Use a cron job")
	c := createTestDecision(t, db, org, "platform", "Schedule jobs directly")
	root := insertConflict(t, db, org, a.ID, b.ID, nil)
	other := insertConflict(t, db, org, b.ID, c.ID, nil)
	params := storage.CreateTraceParams{OrgID: org, AgentID: "reviewer", Decision: model.Decision{DecisionType: "implementation", Outcome: "Schedule the queue", Confidence: 0.95}}
	req := storage.AdjudicateConflictInTraceParams{
		Granted:    map[string]bool{"app": true, "infra": true},
		ConflictID: root, ResolvedBy: "reviewer", SupersedesIDs: []uuid.UUID{a.ID, b.ID}, Relationship: "reconciles",
		Audit: storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "agent", Operation: "adjudicate", ResourceType: "conflict"},
	}
	_, _, err := db.CreateTraceAndAdjudicateConflictTx(ctx, params, req)
	require.ErrorIs(t, err, storage.ErrReviewAccess)
	for _, id := range []uuid.UUID{root, other} {
		pair, err := db.GetConflict(ctx, id, org)
		require.NoError(t, err)
		require.Equal(t, "open", pair.Status)
	}
	req.Granted["platform"] = true
	_, _, err = db.CreateTraceAndAdjudicateConflictTx(ctx, params, req)
	require.NoError(t, err)
}

func TestSuggestionTimeBoundary(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	current := createTestDecision(t, db, uuid.Nil, "agent", "current")
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
	var newest uuid.UUID
	for _, stamp := range []string{"2026-01-01T00:00:00Z", cutoff.Format(time.RFC3339Nano)} {
		old := createTestDecision(t, db, uuid.Nil, "agent", "previous")
		mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{OrgID: uuid.Nil, SupersedingID: current.ID, SupersededID: old.ID, SuggestedBy: "test"})
		_, err := db.RawDB().ExecContext(ctx, "UPDATE decision_supersedes SET recorded_at=? WHERE org_id=? AND superseded_id=?", stamp, uuid.Nil.String(), old.ID.String())
		require.NoError(t, err)
		newest = old.ID
	}
	pending, err := db.ListPendingSupersedesSuggestions(ctx, uuid.Nil, 1)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, newest, pending[0].SupersededID)
	rows, err := db.ListSupersedesSuggestionsForCheck(ctx, uuid.Nil, []uuid.UUID{current.ID})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, newest, rows[0].SupersededID)
	n, err := db.DeleteOldSupersedesSuggestions(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	rows, err = db.ListPendingSupersedesSuggestions(ctx, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, newest, rows[0].SupersededID)
}
