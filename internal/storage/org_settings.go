//go:build !lite

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// GetOrgSettings returns the settings for an org.
// Returns default empty settings if no row exists.
func (db *DB) GetOrgSettings(ctx context.Context, orgID uuid.UUID) (model.OrgSettings, error) {
	var s model.OrgSettings
	s.OrgID = orgID

	var raw []byte
	err := db.pool.QueryRow(ctx,
		`SELECT settings, updated_at, updated_by FROM org_settings WHERE org_id = $1`,
		orgID,
	).Scan(&raw, &s.UpdatedAt, &s.UpdatedBy)
	if err != nil {
		// No row → return empty defaults.
		if errors.Is(err, pgx.ErrNoRows) {
			return s, nil
		}
		return s, fmt.Errorf("storage: get org settings: %w", err)
	}
	if err := json.Unmarshal(raw, &s.Settings); err != nil {
		return s, fmt.Errorf("storage: unmarshal org settings: %w", err)
	}
	return s, nil
}

// UpsertOrgSettingsWithAudit inserts or updates the settings for an org,
// atomically recording a mutation audit entry in the same transaction.
// The before-state is captured under a FOR UPDATE lock so the audit
// accurately reflects what changed.
func (db *DB) UpsertOrgSettingsWithAudit(ctx context.Context, orgID uuid.UUID, settings model.OrgSettingsData, updatedBy string, audit MutationAuditEntry) error {
	return db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Read before-state under FOR UPDATE to prevent concurrent mutations
		// from producing an inconsistent audit trail.
		var beforeRaw []byte
		scanErr := tx.QueryRow(ctx,
			`SELECT settings FROM org_settings WHERE org_id = $1 FOR UPDATE`,
			orgID,
		).Scan(&beforeRaw)
		if scanErr != nil && !errors.Is(scanErr, pgx.ErrNoRows) {
			return fmt.Errorf("storage: read org settings before-state: %w", scanErr)
		}

		// Capture before-data for the audit entry. nil means first-time insert.
		if beforeRaw != nil {
			var beforeData model.OrgSettingsData
			if err := json.Unmarshal(beforeRaw, &beforeData); err != nil {
				return fmt.Errorf("storage: unmarshal org settings before-state: %w", err)
			}
			audit.BeforeData = beforeData
		}
		audit.AfterData = settings

		raw, err := json.Marshal(settings)
		if err != nil {
			return fmt.Errorf("storage: marshal org settings: %w", err)
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO org_settings (org_id, settings, updated_at, updated_by)
			 VALUES ($1, $2, now(), $3)
			 ON CONFLICT (org_id) DO UPDATE
			 SET settings = $2, updated_at = now(), updated_by = $3`,
			orgID, raw, updatedBy,
		)
		if err != nil {
			return fmt.Errorf("storage: upsert org settings: %w", err)
		}

		if err := InsertMutationAuditTx(ctx, tx, audit); err != nil {
			return fmt.Errorf("storage: audit org settings upsert: %w", err)
		}
		return nil
	})
}

// OrgAutoResolveConfig holds the parsed auto-resolution policy for an org.
type OrgAutoResolveConfig struct {
	OrgID  uuid.UUID
	Policy model.ConflictResolutionPolicy
}

// GetOrgsWithAutoResolution returns all orgs that have an auto-resolution policy configured.
func (db *DB) GetOrgsWithAutoResolution(ctx context.Context) ([]OrgAutoResolveConfig, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT org_id, settings
		 FROM org_settings
		 WHERE settings->'conflict_resolution' IS NOT NULL
		   AND settings->'conflict_resolution' != 'null'::jsonb`,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get orgs with auto resolution: %w", err)
	}
	defer rows.Close()

	var out []OrgAutoResolveConfig
	for rows.Next() {
		var c OrgAutoResolveConfig
		var raw []byte
		if err := rows.Scan(&c.OrgID, &raw); err != nil {
			return nil, fmt.Errorf("storage: scan org auto resolve config: %w", err)
		}
		var data model.OrgSettingsData
		if err := json.Unmarshal(raw, &data); err != nil {
			db.logger.Warn("storage: skipping malformed org settings row",
				"org_id", c.OrgID,
				"error", err,
			)
			continue
		}
		if data.ConflictResolution == nil {
			continue
		}
		c.Policy = *data.ConflictResolution
		out = append(out, c)
	}
	return out, rows.Err()
}

// AutoResolvableConflicts returns open conflicts that have been
// open longer than afterDays and whose severity is eligible for auto-resolution.
// Conflicts with NULL severity (unscored or binding_v1) are excluded.
func (db *DB) AutoResolvableConflicts(ctx context.Context, orgID uuid.UUID, maxSeverity string, neverSeverities []string, afterDays int) ([]model.DecisionConflict, error) {
	maxRank := model.SeverityRank(maxSeverity)
	if neverSeverities == nil {
		neverSeverities = []string{}
	}

	query := conflictSelectBase + `
		WHERE sc.org_id = $1
		  AND sc.status = 'open'
		  AND sc.detected_at < now() - ($2 * interval '1 day')
		  AND sc.severity IS NOT NULL
		  AND CASE sc.severity
		        WHEN 'low' THEN 1
		        WHEN 'medium' THEN 2
		        WHEN 'high' THEN 3
		        WHEN 'critical' THEN 4
		        ELSE 5
		      END <= $3
		  AND sc.severity != ALL($4)
		ORDER BY sc.detected_at ASC
		LIMIT 100`

	rows, err := db.pool.Query(ctx, query,
		orgID, afterDays, maxRank, neverSeverities,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: auto resolvable conflicts: %w", err)
	}
	defer rows.Close()

	return scanConflictRows(rows)
}
