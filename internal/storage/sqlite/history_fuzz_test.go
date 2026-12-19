package sqlite_test

import (
	"math"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// A new local trace must verify after reading it through either the
// temporal query or the offline report. Check the nanosecond before it too.
func FuzzLocalHistoryRoundTrip(f *testing.F) {
	f.Add("Archive receipts.", "Keep a record.", float32(.9), int64(0), int16(-420))
	f.Add("Archive 🌎", "Résumé", float32(.25), int64(100000001), int16(330))
	f.Add("a|b", "", float32(0), int64(-100000000), int16(0))
	f.Add("Recheck the label.", "", float32(math.Copysign(0, -1)), int64(1), int16(840))
	f.Fuzz(func(t *testing.T, outcome, reason string, confidence float32, ns int64, offset int16) {
		if len(outcome) == 0 || len(outcome)+len(reason) > 1024 || outcome == model.ErasedSentinel ||
			!utf8.ValidString(outcome) || !utf8.ValidString(reason) ||
			math.IsNaN(float64(confidence)) || confidence < 0 || confidence > 1 {
			t.Skip()
		}
		ctx := t.Context()
		db := newTestDB(t)
		require.NoError(t, db.EnsureDefaultOrg(ctx))
		at := time.Unix(1700000000, ns).In(time.FixedZone("", int(offset%841)*60))
		org := uuid.Nil
		d := model.Decision{DecisionType: "archive", Outcome: outcome, Confidence: confidence, ValidFrom: at, TransactionTime: at}
		if reason != "" {
			d.Reasoning = &reason
		}
		_, written, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: "owner", Decision: d})
		require.NoError(t, err)
		// Also exercise exported timestamps with trailing fractional zeros.
		if ns%2 == 0 {
			fixed := at.UTC().Format("2006-01-02T15:04:05.000000000Z")
			_, err = db.RawDB().ExecContext(ctx, "UPDATE decisions SET valid_from=?, transaction_time=? WHERE org_id=? AND id=?",
				fixed, fixed, org.String(), written.ID.String())
			require.NoError(t, err)
		}
		rows, err := db.QueryDecisionsTemporal(ctx, org, model.TemporalQueryRequest{AsOf: at.Add(-time.Nanosecond)})
		require.NoError(t, err)
		require.Empty(t, rows)
		rows, err = db.QueryDecisionsTemporal(ctx, org, model.TemporalQueryRequest{AsOf: at})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, written.ID, rows[0].ID)
		require.True(t, at.Equal(rows[0].ValidFrom))
		require.Equal(t, "verified", integrity.CheckDecision(rows[0]).Status)
		var stats []storage.HistoryScore
		require.NoError(t, db.HistoryScores(ctx, org, func(s storage.HistoryScore) error {
			stats = append(stats, s)
			return nil
		}))
		require.Len(t, stats, 1)
		require.Equal(t, "verified", stats[0].Integrity.Status)
		require.Equal(t, written.ContentHash, stats[0].Integrity.ContentHash)
	})
}
