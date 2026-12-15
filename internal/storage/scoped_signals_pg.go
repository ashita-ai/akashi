//go:build !lite

package storage

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// GetConflictSignalsBatchScoped reports visible open and resolved pairs.
func (db *DB) GetConflictSignalsBatchScoped(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]ConflictSignals, error) {
	if len(ids) == 0 || (granted != nil && len(granted) == 0) {
		return map[uuid.UUID]ConflictSignals{}, nil
	}
	q := ConflictGroupQuery{OrgID: orgID, Filters: ConflictGroupFilters{Granted: granted}}
	query, args := q.Signals(ids)
	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: conflict signals: %w", err)
	}
	defer rows.Close()
	return ScanConflictSignals(rows)
}
