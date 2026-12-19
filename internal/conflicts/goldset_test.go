//go:build !lite

package conflicts

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGoldRows struct {
	data [][]any
	idx  int
	err  error
}

func (r *fakeGoldRows) Close()                                       {}
func (r *fakeGoldRows) Err() error                                   { return r.err }
func (r *fakeGoldRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeGoldRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeGoldRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeGoldRows) Scan(dest ...any) error {
	row := r.data[r.idx-1]
	for i := range dest {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(row[i]))
	}
	return nil
}
func (r *fakeGoldRows) Values() ([]any, error) { return nil, nil }
func (r *fakeGoldRows) RawValues() [][]byte    { return nil }
func (r *fakeGoldRows) Conn() *pgx.Conn        { return nil }

type fakeGoldQuerier struct {
	rows pgx.Rows
}

func (q *fakeGoldQuerier) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return q.rows, nil
}

func TestLoadGoldPairs_PopulatesProductionEnrichmentFields(t *testing.T) {
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	ctxA := map[string]any{
		"client": map[string]any{
			"task":       "ARD-1001 implement cache",
			"git_branch": "feature/ard-1001-cache",
		},
	}
	ctxB := map[string]any{
		"client": map[string]any{
			"task":   "ARD-1001 review cache",
			"branch": "feature/ard-1001-review",
		},
	}

	q := &fakeGoldQuerier{
		rows: &fakeGoldRows{
			data: [][]any{
				{
					"12345678-1234-1234-1234-1234567890ab",
					"bbbbbbbb-0000-0000-0000-000000000002",
					"aaaaaaaa-0000-0000-0000-000000000001",
					GoldContradiction,
					"Use Redis for session cache",
					"Use Memcached for session cache",
					"architecture",
					"code_review",
					"agent-a",
					"agent-b",
					now,
					now.Add(time.Hour),
					"low latency",
					"simpler ops",
					"akashi",
					"akashi",
					"sess-a",
					"sess-b",
					0.88,
					ctxA,
					ctxB,
					true,
					0.25, // outcome_divergence → OutcomeSimilarity = 0.75
					"binding_extracted_v1",
				},
			},
		},
	}

	pairs, err := LoadGoldPairs(context.Background(), q, "org-1", 0)
	require.NoError(t, err)
	require.Len(t, pairs, 1)

	in := pairs[0].Input
	assert.Equal(t, "gold/contradiction/12345678", pairs[0].Label)
	assert.Equal(t, "aaaaaaaa-0000-0000-0000-000000000001", pairs[0].DecisionAID)
	assert.Equal(t, "bbbbbbbb-0000-0000-0000-000000000002", pairs[0].DecisionBID)
	assert.Equal(t, "contradiction", pairs[0].ExpectedRelationship)
	assert.Equal(t, "ARD-1001 implement cache", in.TaskA)
	assert.Equal(t, "ARD-1001 review cache", in.TaskB)
	assert.Equal(t, "feature/ard-1001-cache", in.BranchA)
	assert.Equal(t, "feature/ard-1001-review", in.BranchB)
	assert.Equal(t, []string{"ARD-1001"}, in.TicketRefsA)
	assert.Equal(t, []string{"ARD-1001"}, in.TicketRefsB)
	assert.True(t, in.PrecedentLinked)
	assert.InDelta(t, 0.75, in.OutcomeSimilarity, 1e-9)
	assert.Equal(t, "binding_extracted_v1", pairs[0].ScoringMethod)
}
