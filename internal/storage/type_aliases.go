//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ResolveDecisionTypeAlias returns the canonical decision type for the given
// alias. Returns "" if no alias mapping exists for this org.
func (db *DB) ResolveDecisionTypeAlias(ctx context.Context, orgID uuid.UUID, alias string) (string, error) {
	var canonical string
	err := db.pool.QueryRow(ctx,
		`SELECT canonical FROM decision_type_aliases WHERE org_id = $1 AND alias = $2`,
		orgID, alias,
	).Scan(&canonical)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("storage: resolve decision type alias: %w", err)
	}
	return canonical, nil
}
