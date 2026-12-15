package decisions_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

type suggestionCheckStore struct {
	*sqlite.LiteDB
	lookups      [][]uuid.UUID
	lookupErr    error
	beforeLookup func()
}

func (db *suggestionCheckStore) GetDecisionsByIDs(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	db.lookups = append(db.lookups, ids)
	if db.beforeLookup != nil {
		db.beforeLookup()
	}
	if db.lookupErr != nil {
		return nil, db.lookupErr
	}
	return db.LiteDB.GetDecisionsByIDs(ctx, orgID, ids)
}

func TestCheck_OnlySuggestsCurrentReplacements(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	store := &suggestionCheckStore{LiteDB: db}
	svc := decisions.New(store, embedding.NewNoopProvider(1024), nil, slog.Default(), nil)
	trace := func(agent, outcome string, supersedes *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent,
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Confidence: 0.8, SupersedesID: supersedes},
		})
		require.NoError(t, err)
		return d.ID
	}
	obsolete := trace("owner", "Buffer locally", nil)
	active := trace("owner", "Store events in Redis", nil)
	scrubbed := trace("owner", storage.ErasedSentinel, nil)
	replacement := trace("reviewer", "Persist events in PostgreSQL", nil)
	input := decisions.CheckInput{AgentID: "reviewer"}
	before, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Empty(t, before.SupersedesSuggestions)
	require.Empty(t, store.lookups, "no hydration without suggestions")

	for _, target := range []uuid.UUID{obsolete, active, scrubbed} {
		_, err := db.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
			OrgID: org, SupersedingID: replacement, SupersededID: target, SuggestedBy: "detector:llm_supersession",
		})
		require.NoError(t, err)
	}
	trace("owner", "Retire the local buffer", &obsolete)
	// The owner's revision preserves another agent's hint in storage.
	// Only the hint with two active, intact decisions belongs in Check.
	raw, err := db.ListSupersedesSuggestionsForDecisions(ctx, org, []uuid.UUID{replacement})
	require.NoError(t, err)
	require.Len(t, raw, 3)

	got, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	authz.FilterCheckResponse(ctx, db, org, &got, nil)
	require.Len(t, got.SupersedesSuggestions, 1)
	hint := got.SupersedesSuggestions[0]
	require.Equal(t, active, hint.SupersededID)
	require.Equal(t, "Store events in Redis", hint.SupersededOutcome)
	require.Equal(t, "Persist events in PostgreSQL", hint.SupersedingOutcome)
	require.Len(t, store.lookups, 1)
	require.ElementsMatch(t, []uuid.UUID{replacement, obsolete, active, scrubbed}, store.lookups[0])

	authz.FilterCheckResponse(ctx, db, org, &got, map[string]bool{"reviewer": true})
	require.Empty(t, got.SupersedesSuggestions, "the remaining hint still requires both grants")
	require.True(t, got.HasPrecedent)
	require.True(t, got.Decisions[0].PendingReplacement)
	require.NotContains(t, compact.CheckResult(got, true), "precedent_ref_hint")

	// Only the older decision matched. Suppress its citation privately,
	// without introducing a reverse suggestion or disclosing the other side.
	olderQuery := decisions.CheckInput{Query: "Redis"}
	prior, err := svc.Check(ctx, org, olderQuery)
	require.NoError(t, err)
	require.Empty(t, prior.SupersedesSuggestions)
	require.Len(t, prior.Decisions, 1)
	require.Equal(t, active, prior.Decisions[0].ID)
	require.True(t, prior.Decisions[0].PendingReplacement)
	concise := compact.CheckResult(prior, true)
	require.NotContains(t, concise, "precedent_ref_hint")
	for _, response := range []any{prior, concise} {
		raw, err := json.Marshal(response)
		require.NoError(t, err)
		require.NotContains(t, string(raw), replacement.String())
		require.NotContains(t, string(raw), "PostgreSQL")
		require.NotContains(t, string(raw), "PendingReplacement")
	}

	// A link with both sides on the page still appears only once.
	both, err := svc.Check(ctx, org, decisions.CheckInput{})
	require.NoError(t, err)
	require.Len(t, both.SupersedesSuggestions, 1)
	var pending []uuid.UUID
	for _, d := range both.Decisions {
		if d.PendingReplacement {
			pending = append(pending, d.ID)
		}
	}
	require.ElementsMatch(t, []uuid.UUID{active, replacement}, pending)

	store.lookupErr = errors.New("temporary lookup failure")
	degraded, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Empty(t, degraded.SupersedesSuggestions)
	require.True(t, degraded.PrecedentSignalsUnavailable)
	require.Len(t, degraded.Decisions, 1)
	require.Equal(t, replacement, degraded.Decisions[0].ID)

	// Retire the proposed replacement after the initial precedent query but
	// before checking the hint. Reusing that first query would miss the change.
	store.lookupErr = nil
	store.beforeLookup = func() { trace("reviewer", "Withdraw the PostgreSQL plan", &replacement) }
	changed, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Empty(t, changed.SupersedesSuggestions)
	store.beforeLookup = nil
	prior, err = svc.Check(ctx, org, olderQuery)
	require.NoError(t, err)
	require.Len(t, prior.Decisions, 1)
	require.False(t, prior.Decisions[0].PendingReplacement, "a retired replacement cannot block a citation")
	require.Equal(t, active.String(), compact.CheckResult(prior, true)["precedent_ref_hint"])
}

func TestCheck_MovedCitedReplacement(t *testing.T) {
	ctx, org := t.Context(), uuid.Nil
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	store := &suggestionCheckStore{LiteDB: db}
	svc := decisions.New(store, embedding.NewNoopProvider(1024), nil, slog.Default(), nil)
	trace := func(outcome string) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "owner", AgentContext: map[string]any{"project": "billing"},
			Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Confidence: .8},
		})
		require.NoError(t, err)
		return d.ID
	}
	old, next := trace("Buffer locally"), trace("Export on demand")
	_, err = db.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID: org, SupersedingID: next, SupersededID: old, SuggestedBy: "detector:cited_replacement",
	})
	require.NoError(t, err)
	input := decisions.CheckInput{Project: "billing", Query: "Export"}
	before, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Len(t, before.SupersedesSuggestions, 1)

	// Move the predecessor between reading the suggestion and hydrating its
	// two endpoints. Neither direction should block citation after the move.
	store.beforeLookup = func() {
		_, err := db.RawDB().ExecContext(ctx, "UPDATE decisions SET project='inventory' WHERE org_id=? AND id=?", org.String(), old.String())
		require.NoError(t, err)
	}
	after, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Len(t, after.Decisions, 1)
	require.Empty(t, after.SupersedesSuggestions)
	require.False(t, after.Decisions[0].PendingReplacement)
	store.beforeLookup = nil
	prior, err := svc.Check(ctx, org, decisions.CheckInput{Project: "inventory", Query: "Buffer"})
	require.NoError(t, err)
	require.Len(t, prior.Decisions, 1)
	require.False(t, prior.Decisions[0].PendingReplacement)
	rows, err := db.ListPendingSupersedesSuggestions(ctx, org, 10)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.ErrorIs(t, db.ConfirmSupersedesSuggestion(ctx, org, next, old), storage.ErrNotFound)
	live, err := db.GetDecisionsByIDs(ctx, org, []uuid.UUID{old, next})
	require.NoError(t, err)
	require.Len(t, live, 2)
}
