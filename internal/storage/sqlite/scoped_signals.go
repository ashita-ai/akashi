package sqlite

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/storage"
)

// GetConflictSignalsBatchScoped reports visible open and resolved pairs.
func (l *LiteDB) GetConflictSignalsBatchScoped(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	if len(ids) == 0 || (granted != nil && len(granted) == 0) {
		return map[uuid.UUID]storage.ConflictSignals{}, nil
	}
	q := storage.ConflictGroupQuery{OrgID: orgID, Filters: storage.ConflictGroupFilters{Granted: granted}, SQLite: true}
	query, args := q.Signals(uuidSliceToJSON(ids))
	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: conflict signals: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	return storage.ScanConflictSignals(rows)
}
