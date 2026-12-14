package storage

import (
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// ConflictSignals includes only visible pairs. BlockCitation is internal:
// an unseen open conflict or loss still makes an automatic citation unsafe.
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
	org, source := "$1", "SELECT DISTINCT unnest("+batch+"::uuid[]) AS id"
	if q.SQLite {
		org, source = "?1", "SELECT DISTINCT value AS id FROM json_each("+batch+")"
	}
	query := `WITH batch AS (` + source + `), pairs AS MATERIALIZED (
		SELECT b.id, sc.status, sc.winning_decision_id AS winner,
		       (sc.winning_decision_id IS NULL OR sc.winning_decision_id IN (sc.decision_a_id, sc.decision_b_id))
		       ` + q.memberScope(a) + ` AS visible
		FROM batch b JOIN scored_conflicts sc
		  ON (sc.decision_a_id = b.id OR sc.decision_b_id = b.id)
		WHERE sc.org_id = ` + org + ` AND sc.status IN ('open', 'resolved')
	)
	SELECT id,
	       COUNT(*) FILTER (WHERE visible AND status = 'open'),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner = id),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner <> id),
	       COUNT(*) FILTER (WHERE visible AND status = 'resolved' AND winner IS NULL),
	       MIN(CAST(winner AS TEXT)) FILTER (WHERE visible AND status = 'resolved' AND winner <> id),
	       COUNT(*) FILTER (WHERE visible IS NOT TRUE AND (status = 'open' OR winner <> id)) > 0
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
