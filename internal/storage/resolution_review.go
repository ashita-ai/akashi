//go:build !lite

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrReviewChanged = errors.New("conflict review is out of date")

// ErrReviewScopeConflict identifies a batch that cannot safely be applied
// even with a fresh preview. The caller can still review one pair.
var ErrReviewScopeConflict = fmt.Errorf("%w: incompatible resolution scope", ErrReviewChanged)

const CascadeThreshold = 0.80

type ReviewImpact struct {
	ID          uuid.UUID  `json:"conflict_id"`
	A           uuid.UUID  `json:"decision_a_id"`
	B           uuid.UUID  `json:"decision_b_id"`
	AgentA      string     `json:"agent_a"`
	AgentB      string     `json:"agent_b"`
	OutcomeA    string     `json:"outcome_a"`
	OutcomeB    string     `json:"outcome_b"`
	Question    string     `json:"question,omitempty"`
	Winner      *uuid.UUID `json:"winning_decision_id,omitempty"`
	SimilarityA *float64   `json:"similarity_a,omitempty"`
	SimilarityB *float64   `json:"similarity_b,omitempty"`
}

type ReviewPreview struct {
	Token   string         `json:"token"`
	Related []ReviewImpact `json:"related"`
}

type reviewPlan struct {
	ReviewPreview
	review    *ResolutionReview
	org, root uuid.UUID
	hadLabel  bool
	retired   []uuid.UUID
	project   string
}

func (p *reviewPlan) annotate(audit *MutationAuditEntry) {
	if audit.Metadata == nil {
		audit.Metadata = make(map[string]any)
	}
	audit.Metadata["resolution_batch_id"] = p.review.ID
	audit.Metadata["affected_conflicts"] = p.ids()
}

// Resolve the project from the two locked decisions. Older conflicts can
// carry missing or stale project hints. Preserve unrelated trace context and
// clear all project fallbacks used by the generated column (migration 052).
func (p *reviewPlan) applySynthesisProject(params *CreateTraceParams) {
	src := params.AgentContext
	if src == nil {
		src = params.Decision.AgentContext
	}
	ctx := maps.Clone(src)
	if ctx == nil {
		ctx = make(map[string]any)
	}
	delete(ctx, "project")
	delete(ctx, "repo")
	for _, key := range []string{"client", "server"} {
		if fields, ok := ctx[key].(map[string]any); ok {
			cloned := maps.Clone(fields)
			delete(cloned, "project")
			delete(cloned, "repo")
			ctx[key] = cloned
		}
	}
	params.Decision.Project = nil
	if p.project != "" {
		server, _ := ctx["server"].(map[string]any)
		if server == nil {
			server = make(map[string]any)
			ctx["server"] = server
		}
		server["project"] = p.project
		params.Decision.Project = &p.project
	}
	params.AgentContext = ctx
}

func (p *reviewPlan) ids() []uuid.UUID {
	ids := []uuid.UUID{p.root}
	for _, r := range p.Related {
		ids = append(ids, r.ID)
	}
	return ids
}

func (db *DB) PreviewResolution(ctx context.Context, org, root uuid.UUID, winner *uuid.UUID, review *ResolutionReview) (ReviewPreview, error) {
	// The root, related pairs and labels must come from the same snapshot.
	var out ReviewPreview
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, db.pool, opts, func(tx pgx.Tx) error {
		p, err := loadReviewPlan(ctx, tx, org, root, winner, review, false)
		if err == nil {
			out = p.ReviewPreview
		}
		return err
	})
	return out, err
}

func beginReview(ctx context.Context, tx pgx.Tx, org, root uuid.UUID, winner *uuid.UUID, r *ResolutionReview) (*reviewPlan, error) {
	if r == nil {
		return nil, nil
	}
	p, err := loadReviewPlan(ctx, tx, org, root, winner, r, true)
	if err != nil {
		return nil, reviewLockError(err)
	}
	if (r.Cascade || r.Replace || r.Token != "") && p.Token != r.Token {
		return nil, ErrReviewChanged
	}
	return p, nil
}

// Two overlapping batches can have different roots. A concurrent writer
// holding any member or label should produce a conflict, not a deadlock.
func reviewLockError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return ErrReviewChanged
	}
	return err
}

func loadReviewPlan(ctx context.Context, tx pgx.Tx, org, root uuid.UUID, winner *uuid.UUID, r *ResolutionReview, lock bool) (*reviewPlan, error) {
	p := &reviewPlan{org: org, root: root, review: r, retired: []uuid.UUID{}, ReviewPreview: ReviewPreview{Related: []ReviewImpact{}}}
	var a, b uuid.UUID
	var group *uuid.UUID
	var agentA, agentB, projectA, projectB, version string
	var sameOwners bool
	// Lock originals before discovering dependents. A concurrent scorer takes
	// shared locks on these rows before it can publish a new conflict.
	q := `
		SELECT sc.decision_a_id, sc.decision_b_id, sc.group_id, da.agent_id, db.agent_id,
		coalesce(da.project,''), coalesce(db.project,''),
		(da.agent_id,db.agent_id) IN ((sc.agent_a,sc.agent_b),(sc.agent_b,sc.agent_a)),
		concat_ws(':', sc.xmin, da.xmin, db.xmin)
		FROM scored_conflicts sc
		JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id AND da.valid_to IS NULL
		JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id AND db.valid_to IS NULL
		WHERE sc.org_id=$1 AND sc.id=$2 AND sc.status='open'
		AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=$1 AND e.decision_id IN(da.id,db.id))`
	if lock {
		q += " FOR UPDATE OF da,db,sc NOWAIT"
	}
	err := tx.QueryRow(ctx, q, org, root).Scan(&a, &b, &group, &agentA, &agentB, &projectA, &projectB, &sameOwners, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM scored_conflicts WHERE org_id=$1 AND id=$2)`, org, root).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, ErrNotFound
		}
		return nil, ErrReviewChanged
	}
	if err != nil {
		return nil, err
	}
	if !r.canRead(agentA, agentB) {
		return nil, ErrReviewAccess
	}
	if r.Cascade && winner == nil || r.Replace && winner != nil {
		return nil, ErrWinningDecisionNotInConflict
	}
	if winner != nil && *winner != a && *winner != b {
		return nil, ErrWinningDecisionNotInConflict
	}
	// The group can outlive project corrections or changes to a decision
	// link. A direct review is still possible, but propagation must stay
	// within the actual pair's project and (for cascades) its two owners.
	if ((r.Cascade || r.Replace) && projectA != projectB) || (r.Cascade && !sameOwners) {
		return nil, ErrReviewScopeConflict
	}
	switch {
	case projectA == projectB || projectB == "":
		p.project = projectA
	case projectA == "":
		p.project = projectB
	}
	if r.Replace {
		p.retired = []uuid.UUID{a, b}
		var unavailable bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scored_conflicts sc
			JOIN decision_erasures e ON e.org_id=sc.org_id AND e.decision_id IN(sc.decision_a_id,sc.decision_b_id)
			WHERE sc.org_id=$1 AND sc.status='open'
			  AND (sc.decision_a_id=ANY($2) OR sc.decision_b_id=ANY($2))
		)`, org, p.retired).Scan(&unavailable); err != nil {
			return nil, err
		}
		if unavailable {
			return nil, ErrReviewAccess
		}
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	if err := enc.Encode([]any{org, root, winner, r.Replace, r.Cascade, version}); err != nil {
		return nil, err
	}
	if r.Replace || r.Cascade && group != nil {
		sql := `
			SELECT sc.id, sc.decision_a_id, sc.decision_b_id, da.agent_id, db.agent_id,
			da.outcome, db.outcome, coalesce(sc.disputed_question,''), concat_ws(':', sc.xmin, da.xmin, db.xmin),
			NULL::float8,NULL::float8,
			da.valid_to IS NULL AND db.valid_to IS NULL AND coalesce(da.project,'')=coalesce(db.project,'')
			FROM scored_conflicts sc
			JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id
			JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id
			WHERE sc.org_id=$1 AND sc.id<>$2 AND sc.status='open'
			AND (sc.decision_a_id=ANY($3) OR sc.decision_b_id=ANY($3))`
		args := []any{org, root, p.retired}
		if r.Cascade {
			sql = cascadeCandidatesSQL + `
				SELECT sc.id, sc.decision_a_id, sc.decision_b_id, da.agent_id, db.agent_id,
				da.outcome,db.outcome,coalesce(sc.disputed_question,''),concat_ws(':', sc.xmin, da.xmin, db.xmin), c.sim_a, c.sim_b, true
				FROM candidates c JOIN scored_conflicts sc ON sc.id=c.id AND sc.org_id=$2
				JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id AND da.valid_to IS NULL
				JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id AND db.valid_to IS NULL
				WHERE sc.status='open'`
			args = []any{winner, org, group, root, CascadeThreshold}
		}
		sql += ` AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id=sc.org_id
			AND e.decision_id IN (da.id,db.id)) ORDER BY sc.id`
		if lock {
			sql += " FOR UPDATE OF sc NOWAIT FOR SHARE OF da,db NOWAIT"
		}
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var m ReviewImpact
			var eligible bool
			if err := rows.Scan(&m.ID, &m.A, &m.B, &m.AgentA, &m.AgentB, &m.OutcomeA, &m.OutcomeB, &m.Question, &version, &m.SimilarityA, &m.SimilarityB, &eligible); err != nil {
				return nil, err
			}
			if !r.canRead(m.AgentA, m.AgentB) {
				return nil, ErrReviewAccess
			}
			// Replacement closes every open reference to either original.
			// Omitting an unsafe pair from the preview would hide that write.
			if !eligible {
				return nil, ErrReviewScopeConflict
			}
			if r.Cascade {
				m.Winner = &m.A
				if *m.SimilarityB > *m.SimilarityA {
					m.Winner = &m.B
				}
			}
			if err := enc.Encode([]any{version, m}); err != nil {
				return nil, err
			}
			p.Related = append(p.Related, m)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Publishing a new label takes a foreign-key lock on its parent. Once
	// the conflict rows are locked, use a fresh snapshot to include labels
	// committed during acquisition and lock any existing labels themselves.
	labels := `SELECT scored_conflict_id, xmin::text FROM conflict_labels
		WHERE org_id=$1 AND scored_conflict_id=ANY($2) ORDER BY scored_conflict_id`
	if lock {
		// At READ COMMITTED an erasure can commit after a query takes
		// its snapshot but before it locks the decision. Check again
		// once all affected decisions are locked, including single saves
		// without a preview token.
		var erased bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scored_conflicts sc
			JOIN decision_erasures e ON e.org_id=sc.org_id AND e.decision_id IN(sc.decision_a_id,sc.decision_b_id)
			WHERE sc.org_id=$1 AND sc.id=ANY($2)
		)`, org, p.ids()).Scan(&erased); err != nil {
			return nil, err
		}
		if erased {
			return nil, ErrReviewChanged
		}
		labels += " FOR UPDATE NOWAIT"
	}
	rows, err := tx.Query(ctx, labels, org, p.ids())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var labelVersion string
		if err := rows.Scan(&id, &labelVersion); err != nil {
			return nil, err
		}
		if id == root {
			p.hadLabel = true
		}
		if err := enc.Encode([]any{id, labelVersion}); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	p.Token = fmt.Sprintf("%x", hash.Sum(nil))
	return p, nil
}

func (r *ResolutionReview) canRead(a, b string) bool {
	return r.Granted == nil || r.Granted[a] && r.Granted[b]
}

func (p *reviewPlan) finish(ctx context.Context, tx pgx.Tx, actor, status string, synthesis *uuid.UUID) error {
	r := p.review
	mode := "single"
	switch {
	case r.Replace:
		mode = "replace"
	case r.Cascade:
		mode = "cascade"
		for _, m := range p.Related {
			tag, err := tx.Exec(ctx, `
				UPDATE scored_conflicts SET status='resolved',resolved_by='cascade',
				resolved_at=now(),winning_decision_id=$3,resolution_note=$4
				WHERE org_id=$1 AND id=$2 AND status='open'`, p.org, m.ID, m.Winner, "Reviewed cascade from conflict "+p.root.String())
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrReviewChanged
			}
		}
	case synthesis != nil:
		mode = "synthesis"
	case status == "false_positive":
		mode = "dismiss"
	}
	// A winner chosen during adjudication is explicit feedback too. Never
	// label the inferred winners of other members in the batch.
	if synthesis != nil && !p.hadLabel {
		if _, err := tx.Exec(ctx, `INSERT INTO conflict_labels(scored_conflict_id,org_id,label,labeled_by)
			SELECT id,org_id,'genuine',$3 FROM scored_conflicts
			WHERE org_id=$1 AND id=$2 AND winning_decision_id IS NOT NULL
			ON CONFLICT (scored_conflict_id) DO NOTHING`, p.org, p.root, actor); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO resolution_batches(id,org_id,actor,conflict_id,mode,synthesis_id,retired_ids,active_ms)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, r.ID, p.org, actor, p.root, mode, synthesis, p.retired, r.ActiveMS)
	if err != nil {
		return err
	}
	// xmin is a conservative edit guard. Any later change, even an amended
	// note or independently revised label, disqualifies that member from undo.
	tag, err := tx.Exec(ctx, `
		INSERT INTO resolution_members
		(org_id,batch_id,conflict_id,conflict_version,label_version,created_label)
		SELECT sc.org_id,$2,sc.id,sc.xmin::text,coalesce(l.xmin::text,''),
		sc.id=$4 AND NOT $5 AND l.label IS NOT NULL AND l.xmin = sc.xmin
		FROM scored_conflicts sc LEFT JOIN conflict_labels l ON l.org_id=sc.org_id AND l.scored_conflict_id=sc.id
		WHERE sc.org_id=$1 AND sc.id=ANY($3) AND sc.status<>'open'`, p.org, r.ID, p.ids(), p.root, p.hadLabel)
	if err != nil {
		return err
	}
	if int(tag.RowsAffected()) != len(p.Related)+1 {
		return ErrReviewChanged
	}
	return nil
}
