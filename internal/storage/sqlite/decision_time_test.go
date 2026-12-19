package sqlite_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestDecisionTimeOrder(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	start := time.Date(2026, 1, 15, 11, 23, 14, 0, time.UTC)
	at := func(offset time.Duration) string { return start.Add(offset).Format(time.RFC3339Nano) }
	insert := func(valid, tx string, until any) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: "author",
			Decision: model.Decision{DecisionType: "policy", Outcome: "Keep the invoice archive.", Confidence: .8},
		})
		require.NoError(t, err)
		_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET valid_from=?,transaction_time=?,created_at=?,valid_to=? WHERE id=? AND org_id=?`, valid, tx, valid, until, d.ID.String(), uuid.Nil.String())
		require.NoError(t, err)
		return d.ID
	}
	// The archive has six fractional digits, even when the last is zero.
	whole := insert("2026-01-15T11:23:14.000000Z", at(0), nil)
	tenth, after := 100*time.Millisecond, 100*time.Millisecond+time.Nanosecond
	fraction := insert("2026-01-15T11:23:14.100000Z", "2026-01-15T11:23:14.100000Z", nil)
	newer := insert(at(after), at(after), nil)
	// SQLite defaults use a space in place of T.
	legacy := insert("2026-01-15 11:23:15", at(0), nil)
	tie := insert(at(time.Second), at(time.Second), nil)
	ordered := []uuid.UUID{legacy, tie}
	slices.SortFunc(ordered, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	ordered = append(ordered, newer, fraction, whole)
	ids := func(rows []model.Decision) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			out[i] = r.ID
		}
		return out
	}
	for _, order := range []string{"valid_from", "created_at", "VALID_FROM", "Created_At"} {
		for i, want := range ordered {
			page, n, err := db.QueryDecisions(ctx, uuid.Nil, model.QueryRequest{Limit: 1, Offset: i, OrderBy: order})
			require.NoError(t, err)
			require.Equal(t, len(ordered), n)
			assert.Equal(t, []uuid.UUID{want}, ids(page), "%s offset %d", order, i)
		}
		page, n, err := db.QueryDecisions(ctx, uuid.Nil, model.QueryRequest{Limit: 2, Offset: len(ordered), OrderBy: order})
		require.NoError(t, err)
		assert.Empty(t, page)
		assert.Equal(t, len(ordered), n)
	}
	end := start.Add(tenth)
	filter := model.QueryFilters{TimeRange: &model.TimeRange{From: &start, To: &end}}
	page, _, err := db.QueryDecisions(ctx, uuid.Nil, model.QueryRequest{Filters: filter})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{fraction, whole}, ids(page))
	for _, query := range []string{"invoice", "invoice archive."} {
		hits, err := db.SearchDecisionsByText(ctx, uuid.Nil, query, filter, 10)
		require.NoError(t, err)
		var got []uuid.UUID
		for _, hit := range hits {
			got = append(got, hit.Decision.ID)
		}
		assert.Equal(t, []uuid.UUID{fraction, whole}, got, query)
	}

	pending, err := db.ListPendingAssessments(ctx, uuid.Nil, storage.ListPendingAssessmentsOpts{
		Windows: []storage.PendingAssessmentWindow{{DecisionType: "policy", Cutoff: start.Add(after)}},
	})
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.Equal(t, whole, pending[0].DecisionID)
	assert.Equal(t, fraction, pending[1].DecisionID)

	// A backdated decision was recorded one nanosecond later, and a
	// historical decision ended exactly at the cutoff.
	insert(at(0), at(after), nil)
	expired := insert(at(-time.Second), at(-time.Second), "2026-01-15T11:23:14.100000Z")
	for _, tc := range []struct {
		asOf time.Time
		want []uuid.UUID
	}{
		{start, []uuid.UUID{whole, expired}},
		{end, []uuid.UUID{fraction, whole}},
	} {
		got, err := db.QueryDecisionsTemporal(ctx, uuid.Nil, model.TemporalQueryRequest{AsOf: tc.asOf})
		require.NoError(t, err)
		assert.Equal(t, tc.want, ids(got), tc.asOf.String())
	}
}
