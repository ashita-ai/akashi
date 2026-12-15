package storage

import (
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// ResolvedWinnerSQL projects only a participant selected in a closed pair.
// Legacy rows can retain a winner after dismissal or name an unrelated
// decision. A malformed resolution counts as closed without a winner.
const ResolvedWinnerSQL = `(CASE WHEN sc.status = 'resolved'
    AND sc.decision_a_id <> sc.decision_b_id
    AND sc.winning_decision_id IN (sc.decision_a_id, sc.decision_b_id)
    THEN sc.winning_decision_id END)`

// ConflictSignals includes only visible pairs. BlockCitation is internal:
// a hidden pair can block a recommendation without revealing its status.
type ConflictSignals struct {
	Open          int
	Fate          model.ConflictFate
	BlockCitation bool `json:"-"`
}

// Signals measures visible counts and checks for hidden blockers in the
// same snapshot. Never select a winner ID from an inaccessible pair.
func (q ConflictGroupQuery) Signals(ids any) (string, []any) {
	a := q.args()
	batch := a.bind(ids)
	org, matches := "$1", " = ANY("+batch+"::uuid[])"
	if q.SQLite {
		org, matches = "?1", " IN (SELECT value FROM json_each("+batch+"))"
	}
	// Select each side independently to preserve indexed batch lookups
	// and avoid scanning an org's entire history for every requested ID.
	visible := "TRUE" + q.memberScope(a)
	side := func(column string) string {
		return `SELECT ` + column + ` AS id, sc.status, ` + ResolvedWinnerSQL + ` AS winner,
		       ` + visible + ` AS visible
		FROM scored_conflicts sc
		WHERE sc.org_id = ` + org + ` AND sc.status IN ('open', 'resolved')
		  AND ` + column + matches
	}
	query := `WITH pairs AS MATERIALIZED (
		` + side("sc.decision_a_id") + `
		UNION ALL
		` + side("sc.decision_b_id") + ` AND sc.decision_b_id <> sc.decision_a_id
	)
	SELECT id,
	       COUNT(*) FILTER (WHERE visible AND status = 'open'),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner = id),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner <> id),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner IS NULL),
	       MIN(CAST(winner AS TEXT)) FILTER (WHERE visible AND status = 'resolved' AND winner <> id),
	       COUNT(*) FILTER (WHERE visible IS NOT TRUE AND (winner IS NULL OR winner <> id)) > 0
	FROM pairs GROUP BY id`
	return query, a.values
}

// ScanConflictSignals reads the common PostgreSQL and SQLite projection.
func ScanConflictSignals(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) (map[uuid.UUID]ConflictSignals, error) {
	result := make(map[uuid.UUID]ConflictSignals)
	for rows.Next() {
		var id uuid.UUID
		var sig ConflictSignals
		var winner uuid.NullUUID
		if err := rows.Scan(&id, &sig.Open, &sig.Fate.Won, &sig.Fate.Lost, &sig.Fate.ResolvedNoWinner, &winner, &sig.BlockCitation); err != nil {
			return nil, fmt.Errorf("storage: scan conflict signals: %w", err)
		}
		if sig.Fate.Lost == 1 && winner.Valid {
			sig.Fate.OverriddenBy = winner.UUID
		}
		result[id] = sig
	}
	return result, rows.Err()
}
