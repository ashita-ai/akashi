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
// Apply the protected-tier exclusions before LIMIT so old, ineligible
// conflicts cannot permanently occupy all 100 slots.
func (db *DB) AutoResolvableConflicts(ctx context.Context, orgID uuid.UUID, maxSeverity string, neverSeverities []string, afterDays int) ([]model.DecisionConflict, error) {
	maxRank := model.SeverityRank(maxSeverity)
	if neverSeverities == nil {
		neverSeverities = []string{}
	}

	query := conflictSelectBase + `
		WHERE sc.org_id = $1
		  AND sc.status = 'open'
		  AND sc.reopens_resolution_id IS NULL
		  AND da.org_id = $1 AND da.valid_to IS NULL
		  AND db.org_id = $1 AND db.valid_to IS NULL
		  AND NOT (sc.severity IN ('high', 'critical') AND da.confidence > 0.8 AND db.confidence > 0.8)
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

// AutoResolveConflictWithAudit applies a policy decision only while the
// reviewed row is still open and its eligibility has not changed. The caller
// can spend several queries computing a winner after loading the batch.
// Automated outcomes never contribute a ground-truth label.
func (db *DB) AutoResolveConflictWithAudit(ctx context.Context, orgID uuid.UUID, candidate model.DecisionConflict, note string, winner *uuid.UUID, audit MutationAuditEntry) (bool, error) {
	if winner != nil && *winner != candidate.DecisionAID && *winner != candidate.DecisionBID {
		return false, ErrWinningDecisionNotInConflict
	}
	var changed bool
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE scored_conflicts
			SET status = 'resolved', resolved_by = 'system:auto_resolve', resolved_at = now(),
			    resolution_note = $3, winning_decision_id = $4
			WHERE id = $1 AND org_id = $2 AND status = 'open'
			  AND severity = $5 AND scoring_method = $6 AND reopens_resolution_id IS NULL
			  AND decision_a_id = $7 AND decision_b_id = $8`,
			candidate.ID, orgID, note, winner, candidate.Severity, candidate.ScoringMethod,
			candidate.DecisionAID, candidate.DecisionBID)
		if err != nil {
			return fmt.Errorf("storage: auto-resolve conflict: %w", err)
		}
		changed = tag.RowsAffected() == 1
		if !changed {
			return nil
		}
		audit.BeforeData = map[string]any{"status": "open"}
		after := map[string]any{"status": "resolved", "resolved_by": "system:auto_resolve"}
		if winner != nil {
			after["winning_decision_id"] = winner.String()
		}
		audit.AfterData = after
		return InsertMutationAuditTx(ctx, tx, audit)
	})
	return changed && err == nil, err
}
