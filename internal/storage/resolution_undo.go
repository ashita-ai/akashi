//go:build !lite

package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

type UndoResult struct {
	Reopened int `json:"reopened"`
	Skipped  int `json:"skipped"`
}

// History should not offer undo for a pair whose decisions have since
// retired. A replacement may restore only the originals it retired itself.
const unchangedReviewMember = `
	m.conflict_version=sc.xmin::text AND m.label_version=coalesce(l.xmin::text,'')
	AND sc.status<>'open'
	AND CASE WHEN da.id=ANY(b.retired_ids) THEN da.valid_to IS NOT NULL AND da.xmin=b.xmin ELSE da.valid_to IS NULL END
	AND CASE WHEN db.id=ANY(b.retired_ids) THEN db.valid_to IS NOT NULL AND db.xmin=b.xmin ELSE db.valid_to IS NULL END`

func (db *DB) UndoReview(ctx context.Context, org, batch uuid.UUID, actor string, granted map[string]bool, audit MutationAuditEntry) (UndoResult, error) {
	var result UndoResult
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var synthesis *uuid.UUID
		var retired []uuid.UUID
		var undone bool
		err := tx.QueryRow(ctx, `
			SELECT synthesis_id,retired_ids,undone_at IS NOT NULL FROM resolution_batches
			WHERE org_id=$1 AND id=$2 AND actor=$3 FOR UPDATE NOWAIT`, org, batch, actor).Scan(&synthesis, &retired, &undone)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if undone {
			return ErrReviewChanged
		}
		// Lock rows before reading the version guards. A new label must take
		// a foreign-key lock on the conflict, existing labels need their own lock.
		for _, q := range []string{
			`
				SELECT sc.id FROM resolution_members m JOIN scored_conflicts sc ON sc.org_id=m.org_id AND sc.id=m.conflict_id
				WHERE m.org_id=$1 AND m.batch_id=$2 ORDER BY sc.id FOR UPDATE OF sc NOWAIT`,
			`
				SELECT l.scored_conflict_id FROM resolution_members m JOIN conflict_labels l ON l.org_id=m.org_id AND l.scored_conflict_id=m.conflict_id
				WHERE m.org_id=$1 AND m.batch_id=$2 ORDER BY l.scored_conflict_id FOR UPDATE OF l NOWAIT`,
			// A separate statement below sees erasures committed while
			// acquiring the decision locks.
			`SELECT sc.id FROM resolution_members m
				JOIN scored_conflicts sc ON sc.org_id=m.org_id AND sc.id=m.conflict_id
				JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id
				JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id
				WHERE m.org_id=$1 AND m.batch_id=$2 ORDER BY sc.id FOR UPDATE OF da,db NOWAIT`,
		} {
			if _, err := tx.Exec(ctx, q, org, batch); err != nil {
				return err
			}
		}
		var total int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM resolution_members WHERE org_id=$1 AND batch_id=$2", org, batch).Scan(&total); err != nil {
			return err
		}
		// Authorize every member before choosing the unchanged subset. A
		// revoked grant must not silently turn a review into a partial undo.
		rows, err := tx.Query(ctx, `
			SELECT sc.id,da.agent_id,db.agent_id,m.created_label,
				`+unchangedReviewMember+`
				AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=m.org_id AND e.decision_id IN (da.id,db.id))
			FROM resolution_members m JOIN scored_conflicts sc ON sc.org_id=m.org_id AND sc.id=m.conflict_id
			JOIN resolution_batches b ON b.org_id=m.org_id AND b.id=m.batch_id
			JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id
			JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id
			LEFT JOIN conflict_labels l ON l.org_id=sc.org_id AND l.scored_conflict_id=sc.id
			WHERE m.org_id=$1 AND m.batch_id=$2
			ORDER BY sc.id`, org, batch)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids, labels []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			var a, b string
			var created, unchanged bool
			if err := rows.Scan(&id, &a, &b, &created, &unchanged); err != nil {
				return err
			}
			if granted != nil && (!granted[a] || !granted[b]) {
				return ErrReviewAccess
			}
			if !unchanged {
				continue
			}
			ids = append(ids, id)
			if created {
				labels = append(labels, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		result = UndoResult{Reopened: len(ids), Skipped: total - len(ids)}
		if len(ids) == 0 {
			return ErrReviewChanged
		}
		// A synthesis and its dependent members are indivisible. Reversing
		// a subset would leave a resolved conflict citing a retired synthesis.
		if synthesis != nil {
			if result.Skipped != 0 {
				return ErrReviewChanged
			}
			if err := undoSynthesis(ctx, tx, org, batch, *synthesis, retired, actor); err != nil {
				return err
			}
		}
		// The batch stores versions only. Archive the actual resolution
		// before clearing the reviewer, note, timestamp and winner.
		if _, err := tx.Exec(ctx, `
			INSERT INTO conflict_resolutions(conflict_id,org_id,resolved_by,resolved_at,resolution_note,winning_decision_id)
			SELECT id,org_id,resolved_by,resolved_at,resolution_note,winning_decision_id
			FROM scored_conflicts WHERE org_id=$1 AND id=ANY($2)`, org, ids); err != nil {
			return err
		}
		if len(labels) > 0 {
			if _, err := tx.Exec(ctx, "DELETE FROM conflict_labels WHERE org_id=$1 AND scored_conflict_id=ANY($2)", org, labels); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE scored_conflicts SET status='open',resolved_at=NULL,resolved_by=NULL,
			winning_decision_id=NULL,resolution_decision_id=NULL,resolution_note=NULL WHERE org_id=$1 AND id=ANY($2)`, org, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE resolution_batches SET undone_at=now() WHERE org_id=$1 AND id=$2", org, batch); err != nil {
			return err
		}
		audit.AfterData = map[string]any{"reopened": ids, "skipped": result.Skipped, "restored_decisions": retired, "retracted_synthesis": synthesis}
		return InsertMutationAuditTx(ctx, tx, audit)
	})
	if err != nil {
		return UndoResult{}, reviewLockError(err)
	}
	return result, nil
}

func undoSynthesis(ctx context.Context, tx pgx.Tx, org, batch, synthesis uuid.UUID, retired []uuid.UUID, actor string) error {
	var run uuid.UUID
	err := tx.QueryRow(ctx, `SELECT run_id FROM decisions WHERE org_id=$1 AND id=$2 AND valid_to IS NULL AND agent_id=$3 FOR UPDATE NOWAIT`, org, synthesis, actor).Scan(&run)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReviewChanged
	}
	if err != nil {
		return err
	}
	var dependent bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM decision_erasures WHERE org_id=$1 AND decision_id=$2)
		OR EXISTS(SELECT 1 FROM scored_conflicts WHERE org_id=$1 AND $2 IN(decision_a_id,decision_b_id))
		OR EXISTS(SELECT 1 FROM scored_conflicts sc WHERE sc.org_id=$1 AND sc.resolution_decision_id=$2
			AND NOT EXISTS(SELECT 1 FROM resolution_members m
				WHERE m.org_id=sc.org_id AND m.batch_id=$3 AND m.conflict_id=sc.id))
		OR EXISTS(SELECT 1 FROM decisions WHERE org_id=$1 AND (supersedes_id=$2 OR precedent_ref=$2))
		OR EXISTS(SELECT 1 FROM decision_assessments WHERE org_id=$1 AND decision_id=$2)
		OR EXISTS(SELECT 1 FROM decision_supersedes WHERE org_id=$1 AND relationship<>'suggested'
			AND (superseded_id=$2 OR (superseding_id=$2 AND NOT superseded_id=ANY($4))))`, org, synthesis, batch, retired).Scan(&dependent); err != nil {
		return err
	}
	if dependent {
		return ErrReviewChanged
	}
	if len(retired) > 0 {
		tag, err := tx.Exec(ctx, `
			UPDATE decisions d SET valid_to=NULL FROM resolution_batches b
			WHERE b.org_id=$1 AND b.id=$2 AND d.org_id=b.org_id AND d.id=ANY(b.retired_ids)
			 AND d.valid_to IS NOT NULL AND d.xmin=b.xmin
			 AND EXISTS(SELECT 1 FROM decision_supersedes s WHERE s.org_id=b.org_id AND s.superseding_id=b.synthesis_id AND s.superseded_id=d.id)`, org, batch)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != len(retired) {
			return ErrReviewChanged
		}
		for _, id := range retired {
			if err := replaceSearchOutboxIntent(ctx, tx, id, org, "upsert"); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2 AND valid_to IS NULL", org, synthesis); err != nil {
		return err
	}
	if err := replaceSearchOutboxIntent(ctx, tx, synthesis, org, "delete"); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_events(id,run_id,org_id,event_type,sequence_num,occurred_at,agent_id,payload,created_at)
		VALUES($1,$2,$3,$4,nextval('event_sequence_num_seq'),now(),$5,$6,now())`, uuid.New(), run, org, string(model.EventDecisionRetracted), actor, map[string]any{"decision_id": synthesis, "retracted_by": actor, "restored_decisions": retired, "resolution_batch_id": batch})
	return err
}

// ReviewRecord describes one batch that the actor still has permission to view.
type ReviewRecord struct {
	Question     string     `json:"question"`
	ResolutionMS int64      `json:"resolution_ms"`
	ID           uuid.UUID  `json:"id"`
	ConflictID   uuid.UUID  `json:"conflict_id"`
	Mode         string     `json:"mode"`
	ActiveMS     int        `json:"active_ms"`
	ReviewedAt   time.Time  `json:"reviewed_at"`
	UndoneAt     *time.Time `json:"undone_at,omitempty"`
	Count        int        `json:"count"`
	Changed      int        `json:"changed"`
	Reopened     bool       `json:"reopened"`
	Confirmed    bool       `json:"confirmed"`
	Synthesis    bool       `json:"synthesis"`
}

// Preserve the distinction between SQL NULL (unrestricted) and an empty
// array (no grants), including when the map contains explicit denials.
func (db *DB) ReviewHistory(ctx context.Context, org uuid.UUID, actor string, granted map[string]bool) ([]ReviewRecord, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT b.id,b.conflict_id,b.mode,b.active_ms,b.reviewed_at,b.undone_at,
		count(*),count(*) FILTER (WHERE NOT (`+unchangedReviewMember+`)
			OR (b.synthesis_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM decisions s WHERE s.org_id=b.org_id AND s.id=b.synthesis_id
				  AND s.agent_id=b.actor AND s.valid_to IS NULL))),
		bool_or(EXISTS(SELECT 1 FROM scored_conflicts newer
		 JOIN decisions na ON na.org_id=newer.org_id AND na.id=newer.decision_a_id
		 JOIN decisions nb ON nb.org_id=newer.org_id AND nb.id=newer.decision_b_id
		 WHERE newer.org_id=m.org_id AND newer.reopens_resolution_id=sc.id
		 AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=newer.org_id AND e.decision_id IN (na.id,nb.id))
		 AND newer.detected_at>=b.reviewed_at AND newer.detected_at<b.reviewed_at+interval '30 days'
		 AND ($3::text[] IS NULL OR (na.agent_id=ANY($3) AND nb.agent_id=ANY($3))))),
		bool_or(m.conflict_id=b.conflict_id AND l.label='genuine' IS TRUE AND sc.status='resolved'),
		b.synthesis_id IS NOT NULL,
		max(coalesce(nullif(sc.disputed_question,''),sc.decision_type_a || ' · ' || da.agent_id || ' / ' || db.agent_id)) FILTER(WHERE sc.id=b.conflict_id),
		greatest(0,extract(epoch FROM (b.reviewed_at-min(sc.detected_at) FILTER(WHERE sc.id=b.conflict_id)))*1000)::bigint
		FROM resolution_batches b JOIN resolution_members m ON m.batch_id=b.id AND m.org_id=b.org_id
		LEFT JOIN scored_conflicts sc ON sc.id=m.conflict_id AND sc.org_id=m.org_id
		LEFT JOIN decisions da ON da.id=sc.decision_a_id AND da.org_id=sc.org_id
		LEFT JOIN decisions db ON db.id=sc.decision_b_id AND db.org_id=sc.org_id
		LEFT JOIN conflict_labels l ON l.org_id=m.org_id AND l.scored_conflict_id=m.conflict_id
		WHERE b.org_id=$1 AND b.actor=$2
		  AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=b.org_id AND e.decision_id=b.synthesis_id)
		GROUP BY b.id HAVING bool_and(sc.id IS NOT NULL AND da.id IS NOT NULL AND db.id IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=b.org_id AND e.decision_id IN(sc.decision_a_id,sc.decision_b_id))
		AND ($3::text[] IS NULL OR (da.agent_id=ANY($3) AND db.agent_id=ANY($3))))
		ORDER BY b.reviewed_at DESC,b.id LIMIT 100`, org, actor, grantedAgentIDs(granted))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewRecord{}
	for rows.Next() {
		var item ReviewRecord
		if err := rows.Scan(&item.ID, &item.ConflictID, &item.Mode, &item.ActiveMS, &item.ReviewedAt, &item.UndoneAt, &item.Count, &item.Changed, &item.Reopened, &item.Confirmed, &item.Synthesis, &item.Question, &item.ResolutionMS); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
