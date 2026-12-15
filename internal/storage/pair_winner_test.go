package storage_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestPairWinnerSQLite(t *testing.T) {
	ctx, org := t.Context(), uuid.Nil
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	id, group := uuid.New(), uuid.New()
	_, err = db.RawDB().ExecContext(ctx, `INSERT INTO conflict_groups (id,org_id,agent_a,agent_b,decision_type)
 VALUES(?,?,'alpha','beta','policy')`, group.String(), org.String())
	require.NoError(t, err)
	a, b, c := winnerInputs(t, db, org)
	_, err = db.RawDB().ExecContext(ctx, `INSERT INTO scored_conflicts
 (id,group_id,org_id,agent_a,agent_b,decision_a_id,decision_b_id,decision_type_a,decision_type_b)
 VALUES(?,?,?,'alpha','beta',?,?,'policy','policy')`, id.String(), group.String(), org.String(), a.String(), b.String())
	require.NoError(t, err)
	checkPairWinner(t, db, org, id, a, b, c, func(t *testing.T, tc pairWinnerCase) {
		t.Helper()
		_, err := db.RawDB().ExecContext(ctx, `UPDATE scored_conflicts
			SET status=?, winning_decision_id=?, resolved_at='2026-01-01 00:00:00'
			WHERE org_id=? AND id=?`, tc.status, tc.recorded.String(), org.String(), id.String())
		require.NoError(t, err)
	})
}

func winnerInputs(t *testing.T, db storage.Store, org uuid.UUID) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	trace := func(agent string) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(t.Context(), storage.CreateTraceParams{
			OrgID: org, AgentID: agent, Decision: model.Decision{DecisionType: "policy", Confidence: 0.9, Outcome: "Rule from " + agent},
		})
		require.NoError(t, err)
		return d.ID
	}
	return trace("alpha"), trace("beta"), trace("gamma")
}

type pairWinnerCase struct {
	name, status string
	recorded     uuid.UUID
	winner       *uuid.UUID
	fate         model.ConflictFate
	open         int
	block        bool
}

// A historical pair can name an unrelated decision, even an otherwise
// legitimate hit in the same search. Never redirect the agent to that hit.
func checkPairWinner(t *testing.T, db storage.Store, org, id, a, b, c uuid.UUID, set func(*testing.T, pairWinnerCase)) {
	t.Helper()
	ctx := t.Context()
	grants := map[string]bool{"alpha": true, "beta": true}
	for _, tc := range []pairWinnerCase{
		{"unrelated", "resolved", c, nil, model.ConflictFate{ResolvedNoWinner: 1}, 0, true},
		{"dismissed win", "false_positive", a, nil, model.ConflictFate{}, 0, false},
		{"dismissed loss", "false_positive", b, nil, model.ConflictFate{}, 0, false},
		{"reopened", "open", a, nil, model.ConflictFate{}, 1, true},
		{"first wins", "resolved", a, &a, model.ConflictFate{Won: 1}, 0, false},
		{"second wins", "resolved", b, &b, model.ConflictFate{Lost: 1, OverriddenBy: b}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set(t, tc)
			before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			after := before.Add(time.Hour)
			summary, err := db.GetOutcomeSignalsSummary(ctx, org, &before, &after)
			require.NoError(t, err)
			won := tc.fate.Won + tc.fate.Lost
			assert.Equal(t, won, summary.ConflictsWon)
			assert.Equal(t, won, summary.ConflictsLost)
			assert.Equal(t, tc.fate.ResolvedNoWinner, summary.ConflictsNoWinner)
			high, err := db.GetHighConfOutcomeSignals(ctx, org, nil, nil)
			require.NoError(t, err)
			assert.Equal(t, won, high.ConflictsLost)
			for _, window := range [][2]*time.Time{{&after, nil}, {nil, &before}} {
				outside, err := db.GetOutcomeSignalsSummary(ctx, org, window[0], window[1])
				require.NoError(t, err)
				assert.Zero(t, outside.ConflictsWon+outside.ConflictsLost+outside.ConflictsNoWinner)
			}
			pair, err := db.GetConflict(ctx, id, org)
			require.NoError(t, err)
			require.NotNil(t, pair)
			assert.Equal(t, tc.winner, pair.WinningDecisionID)
			groups, err := db.ListConflictGroups(ctx, org, storage.ConflictGroupFilters{Granted: grants}, 1, 0)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.NotNil(t, groups[0].Representative)
			assert.Equal(t, tc.winner, groups[0].Representative.WinningDecisionID)
			history, err := db.ListCheckResolutions(ctx, org, storage.ResolutionScope{DecisionType: "policy"}, 5)
			require.NoError(t, err)
			if tc.winner == nil {
				assert.Empty(t, history)
			} else {
				require.Len(t, history, 1)
				assert.Equal(t, *tc.winner, history[0].WinningDecisionID)
			}
			ids := []uuid.UUID{a, c, a}
			batch, err := db.GetDecisionOutcomeSignalsBatch(ctx, ids, org, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.fate, batch[a].ConflictFate)
			assert.Equal(t, tc.open, batch[a].ConflictCount)
			assert.Zero(t, batch[c].ConflictFate)
			scoped, err := db.GetConflictSignalsBatchScoped(ctx, ids, org, grants)
			require.NoError(t, err)
			assert.Equal(t, tc.fate, scoped[a].Fate)
			assert.Equal(t, tc.open, scoped[a].Open)
			hidden, err := db.GetConflictSignalsBatchScoped(ctx, ids, org, map[string]bool{"alpha": true})
			require.NoError(t, err)
			assert.Equal(t, storage.ConflictSignals{BlockCitation: tc.block}, hidden[a])
			if tc.recorded == c {
				got := compact.CheckResult(model.CheckResponse{Decisions: []model.Decision{
					{ID: a, Outcome: "early rule", ConflictFate: batch[a].ConflictFate}, {ID: c, Outcome: "another rule"},
				}}, true)
				assert.NotContains(t, got, "precedent_ref_hint")
				assert.Equal(t, true, got["action_needed"])
			}
		})
	}
}
