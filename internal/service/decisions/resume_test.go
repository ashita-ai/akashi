package decisions_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

// Pause after text search, before the second query reads recent activity.
type changeDuringResume struct {
	*sqlite.LiteDB
	change func()
}

func (s *changeDuringResume) QueryDecisions(ctx context.Context, org uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error) {
	if req.OrderBy == "valid_from" {
		s.change()
	}
	return s.LiteDB.QueryDecisions(ctx, org, req)
}

func TestResumeChangedMatch(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	project := "invoices"
	trace := func(outcome string, prev *uuid.UUID) (model.Decision, error) {
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: "writer", AgentContext: map[string]any{"project": project},
			Decision: model.Decision{Project: &project, DecisionType: "policy", Outcome: outcome, Confidence: .9, SupersedesID: prev}})
		return d, err
	}
	prev, err := trace("Keep receipts for a month.", nil)
	require.NoError(t, err)
	store := &changeDuringResume{LiteDB: db}
	var current model.Decision
	var writeErr error
	var once sync.Once
	store.change = func() { once.Do(func() { current, writeErr = trace("Keep invoices for one year.", &prev.ID) }) }
	svc := decisions.New(store, embedding.NewNoopProvider(3), nil, slog.Default(), nil)
	page, err := svc.Check(ctx, org, decisions.CheckInput{Project: project, Query: "receipts", Resume: true})
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, current.ID)
	assert.Empty(t, page.Decisions, "the matched rule was retired before the handoff")
	assert.False(t, page.HasPrecedent)
	require.Len(t, page.RecentActivity, 1)
	assert.Equal(t, current.ID, page.RecentActivity[0].ID)
	// A second change during the retry must fail instead of looping or
	// returning a mix of versions.
	writes := 0
	store.change = func() {
		writes++
		if writes > 2 {
			return
		}
		current, writeErr = trace("Keep invoices until the annual review.", &current.ID)
	}
	page, err = svc.Check(ctx, org, decisions.CheckInput{Project: project, Query: "invoices", Resume: true})
	require.NoError(t, writeErr)
	require.ErrorContains(t, err, "history changed")
	assert.Equal(t, 2, writes)
	assert.Empty(t, page.Decisions)
	assert.Empty(t, page.RecentActivity)

	// Once the writer stops, repeating the same request must see the
	// final revision. Neither the error nor the stale match is cached.
	store.change = func() {}
	page, err = svc.Check(ctx, org, decisions.CheckInput{Project: project, Query: "invoices", Resume: true})
	require.NoError(t, err)
	require.Len(t, page.Decisions, 1)
	assert.Equal(t, current.ID, page.Decisions[0].ID)
	assert.Empty(t, page.RecentActivity)
}
