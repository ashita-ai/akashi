package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Compare legacy timestamps and UTC exports at full precision. Use
// the same expression when selecting and expiring suggestions.
const suggestionTime = `replace(substr(ds.recorded_at,1,19),' ','T') || rtrim(rtrim(substr(ds.recorded_at,20),'Z0'),'.')`

// InsertSupersedesSuggestion writes a detector-inferred supersedes link as a
// 'suggested' row in decision_supersedes. Mirrors the Postgres behavior:
// idempotent, no-op when a row already exists for (superseding_id,
// superseded_id) — confirmed links are never overwritten by suggestions.
// It also refuses to write when the INVERSE row exists, mirroring the Postgres
// guard: the key is the ordered pair, so (X,Y) and (Y,X) do not collide, and
// direction now comes from a sampled judge answer rather than from stored data.
// Guarding one backend and not the other is how the unguarded one silently
// becomes the divergence path.
func (l *LiteDB) InsertSupersedesSuggestion(ctx context.Context, s storage.SupersedesSuggestionInsert) (bool, error) {
	if s.SuggestedBy == "" {
		return false, errors.New("sqlite: suggested_by is required for supersedes suggestion")
	}
	if s.SupersedingID == s.SupersededID {
		return false, errors.New("sqlite: superseding_id and superseded_id must differ")
	}
	var inverseExists bool
	if err := l.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM decision_supersedes
		                 WHERE superseding_id = ? AND superseded_id = ? AND org_id = ?)`,
		uuidStr(s.SupersededID), uuidStr(s.SupersedingID), uuidStr(s.OrgID),
	).Scan(&inverseExists); err != nil {
		return false, fmt.Errorf("sqlite: check inverse supersedes suggestion: %w", err)
	}
	if inverseExists {
		return true, nil
	}
	var conf any
	if s.Confidence != nil {
		conf = *s.Confidence
	}
	var reason any
	if s.Reason != "" {
		reason = s.Reason
	}
	// Explicit recorded_at ensures the stored format (RFC 3339) matches what
	// DeleteOldSupersedesSuggestions writes when comparing — SQLite's default
	// datetime('now') uses a space-separated format that breaks lexicographic
	// comparison against RFC 3339 (' ' < 'T' in ASCII).
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO decision_supersedes
		    (superseding_id, superseded_id, org_id, relationship, is_primary,
		     suggested_by, suggested_confidence, suggested_reason, recorded_at)
		 VALUES (?, ?, ?, 'suggested', 0, ?, ?, ?, ?)
		 ON CONFLICT (superseding_id, superseded_id) DO NOTHING`,
		uuidStr(s.SupersedingID), uuidStr(s.SupersededID), uuidStr(s.OrgID),
		s.SuggestedBy, conf, reason, timeStr(time.Now().UTC()),
	)
	if err != nil {
		return false, fmt.Errorf("sqlite: insert supersedes suggestion: %w", err)
	}
	return false, nil
}

// ListSupersedesSuggestionsForDecisions returns suggested supersedes links
// where the superseding decision is in the supplied set, mirroring the
// Postgres ordering (superseding_id, recorded_at DESC).
func (l *LiteDB) ListSupersedesSuggestionsForDecisions(ctx context.Context, orgID uuid.UUID, supersedingIDs []uuid.UUID) ([]model.SupersedesSuggestion, error) {
	return l.listSupersedesSuggestions(ctx, orgID, supersedingIDs, false)
}

// ListSupersedesSuggestionsForCheck includes incoming links for citation safety.
// The check response still presents only suggestions from matching decisions.
func (l *LiteDB) ListSupersedesSuggestionsForCheck(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) ([]model.SupersedesSuggestion, error) {
	return l.listSupersedesSuggestions(ctx, orgID, ids, true)
}

func (l *LiteDB) listSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, includeIncoming bool) ([]model.SupersedesSuggestion, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	// Look up both endpoints through their respective org/decision indexes.
	// UNION returns a link once when both endpoints are on the same page.
	const q = `WITH matched AS (SELECT value FROM json_each(?2))
	      SELECT superseding_id, superseded_id, suggested_by,
	             suggested_confidence, suggested_reason, recorded_at
	      FROM decision_supersedes ds
	      WHERE relationship = 'suggested' AND rowid IN (
	          SELECT rowid FROM decision_supersedes WHERE org_id = ?1 AND superseding_id IN matched
	          UNION
	          SELECT rowid FROM decision_supersedes WHERE ?3 AND org_id = ?1 AND superseded_id IN matched
	      )
	      AND ` + storage.SuggestionScopeSQL + `
	      ORDER BY superseding_id, ` + suggestionTime + ` DESC, superseded_id`
	rows, err := l.db.QueryContext(ctx, q, uuidStr(orgID), uuidSliceToJSON(ids), includeIncoming)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list supersedes suggestions: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	// No capacity hint: a single superseding decision can have multiple
	// suggested predecessors, so len(ids) is a poor lower bound.
	var out []model.SupersedesSuggestion
	for rows.Next() {
		var (
			supID, subID, suggestedBy, recordedAt string
			conf                                  sql.NullFloat64
			reason                                sql.NullString
		)
		if err := rows.Scan(&supID, &subID, &suggestedBy, &conf, &reason, &recordedAt); err != nil {
			return nil, fmt.Errorf("sqlite: scan supersedes suggestion: %w", err)
		}
		s := model.SupersedesSuggestion{
			SupersedingID: parseUUID(supID),
			SupersededID:  parseUUID(subID),
			SuggestedBy:   suggestedBy,
			RecordedAt:    parseTime(recordedAt),
		}
		if conf.Valid {
			f := float32(conf.Float64)
			s.Confidence = &f
		}
		if reason.Valid {
			s.Reason = reason.String
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate supersedes suggestions: %w", err)
	}
	return out, nil
}

// ListPendingSupersedesSuggestions returns pending ('suggested') supersedes
// suggestions for an org, joined with both active decisions (valid_to IS NULL)
// for display metadata. Mirrors the Postgres implementation.
func (l *LiteDB) ListPendingSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, limit int) ([]model.SupersedesSuggestion, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	const query = `SELECT ds.superseding_id, ds.superseded_id, ds.suggested_by,
		        ds.suggested_confidence, ds.suggested_reason, ds.recorded_at,
		        d_new.outcome, d_new.agent_id, d_new.decision_type, d_new.run_id,
		        d_old.outcome, d_old.agent_id, d_old.decision_type, d_old.run_id
		 FROM decision_supersedes ds
		 JOIN decisions d_new ON d_new.id = ds.superseding_id AND d_new.org_id = ds.org_id
		 JOIN decisions d_old ON d_old.id = ds.superseded_id AND d_old.org_id = ds.org_id
		 WHERE ds.org_id = ?
		   AND ds.relationship = 'suggested'
		   AND ` + storage.SuggestionScopeSQL + `
		   AND d_new.valid_to IS NULL
		   AND d_old.valid_to IS NULL
		 ORDER BY ` + suggestionTime + ` DESC, ds.superseding_id, ds.superseded_id
		 LIMIT ?`
	rows, err := l.db.QueryContext(ctx, query,
		uuidStr(orgID), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list pending supersedes suggestions: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var out []model.SupersedesSuggestion
	for rows.Next() {
		var (
			supID, subID, suggestedBy, recordedAt string
			conf                                  sql.NullFloat64
			reason                                sql.NullString
			s                                     model.SupersedesSuggestion
		)
		if err := rows.Scan(
			&supID, &subID, &suggestedBy, &conf, &reason, &recordedAt,
			&s.SupersedingOutcome, &s.SupersedingAgentID, &s.SupersedingDecisionType, &s.SupersedingRunID,
			&s.SupersededOutcome, &s.SupersededAgentID, &s.SupersededDecisionType, &s.SupersededRunID,
		); err != nil {
			return nil, fmt.Errorf("sqlite: scan pending supersedes suggestion: %w", err)
		}
		s.SupersedingID = parseUUID(supID)
		s.SupersededID = parseUUID(subID)
		s.SuggestedBy = suggestedBy
		s.RecordedAt = parseTime(recordedAt)
		if conf.Valid {
			f := float32(conf.Float64)
			s.Confidence = &f
		}
		if reason.Valid {
			s.Reason = reason.String
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate pending supersedes suggestions: %w", err)
	}
	return out, nil
}

// ConfirmSupersedesSuggestion promotes a pending ('suggested') supersedes link
// to confirmed 'supersedes' in a single org-scoped transaction. Mirrors the
// Postgres implementation.
func (l *LiteDB) ConfirmSupersedesSuggestion(ctx context.Context, orgID, supersedingID, supersededID uuid.UUID) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin confirm supersedes tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	const query = `UPDATE decision_supersedes AS ds
		 SET relationship = 'supersedes',
		     is_primary = 0,
		     suggested_by = NULL,
		     suggested_confidence = NULL,
		     suggested_reason = NULL
		 WHERE org_id = ?
		   AND superseding_id = ?
		   AND superseded_id = ?
		   AND relationship = 'suggested'
		   AND ` + storage.SuggestionScopeSQL + `
		   AND (SELECT count(*) FROM decisions d
		        WHERE d.org_id = ds.org_id
		          AND d.id IN (ds.superseding_id, ds.superseded_id)
		          AND d.valid_to IS NULL) = 2`
	res, err := tx.ExecContext(ctx, query,
		uuidStr(orgID), uuidStr(supersedingID), uuidStr(supersededID),
	)
	if err != nil {
		return fmt.Errorf("sqlite: confirm supersedes suggestion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: confirm rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: supersedes suggestion (%s -> %s): %w", supersedingID, supersededID, storage.ErrNotFound)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE decisions
		 SET supersedes_id = ?
		 WHERE id = ? AND org_id = ? AND supersedes_id IS NULL AND valid_to IS NULL`,
		uuidStr(supersededID), uuidStr(supersedingID), uuidStr(orgID),
	); err != nil {
		return fmt.Errorf("sqlite: set supersedes_id on confirm: %w", err)
	}

	if err := retireDecisionTx(ctx, tx, orgID, supersededID, supersedingID, time.Now().UTC()); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit confirm supersedes tx: %w", err)
	}
	return nil
}

// DismissSupersedesSuggestion deletes a pending ('suggested') supersedes link
// scoped to orgID. Confirmed rows are never deleted.
func (l *LiteDB) DismissSupersedesSuggestion(ctx context.Context, orgID, supersedingID, supersededID uuid.UUID) error {
	res, err := l.db.ExecContext(ctx,
		`DELETE FROM decision_supersedes
		 WHERE org_id = ?
		   AND superseding_id = ?
		   AND superseded_id = ?
		   AND relationship = 'suggested'`,
		uuidStr(orgID), uuidStr(supersedingID), uuidStr(supersededID),
	)
	if err != nil {
		return fmt.Errorf("sqlite: dismiss supersedes suggestion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: dismiss rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: supersedes suggestion (%s -> %s): %w", supersedingID, supersededID, storage.ErrNotFound)
	}
	return nil
}

// DeleteOldSupersedesSuggestions removes suggested rows older than cutoff.
// Mirrors the Postgres semantics: confirmed rows are untouched.
func (l *LiteDB) DeleteOldSupersedesSuggestions(ctx context.Context, before time.Time) (int64, error) {
	res, err := l.db.ExecContext(ctx,
		`DELETE FROM decision_supersedes AS ds
		 WHERE relationship = 'suggested' AND `+suggestionTime+` < rtrim(?,'Z')`,
		timeStr(before))
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete old supersedes suggestions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: rows affected: %w", err)
	}
	return n, nil
}
