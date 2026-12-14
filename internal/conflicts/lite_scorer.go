package conflicts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/storage"
)

// LiteScorer provides text-based conflict detection for lite-mode (no embeddings,
// no LLM). It compares decisions within the same org and decision_type by extracting
// claims from outcomes and measuring text overlap. When outcomes share the same topic
// but have divergent content, a conflict is created.
//
// This is intentionally simple — it catches obvious contradictions (different agents
// making different claims about the same topic) without requiring any external services.
// For more sophisticated conflict detection, use the full Scorer with embeddings + LLM.
type LiteScorer struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewLiteScorer creates a LiteScorer backed by the given sql.DB.
func NewLiteScorer(db *sql.DB, logger *slog.Logger) *LiteScorer {
	return &LiteScorer{db: db, logger: logger}
}

// ScoreForDecision finds and scores potential conflicts for a newly traced decision.
// It compares against recent same-type decisions from different agents.
func (s *LiteScorer) ScoreForDecision(ctx context.Context, decisionID, orgID uuid.UUID) {
	// 1. Load the source decision.
	src, err := s.loadDecision(ctx, decisionID, orgID)
	if err != nil {
		s.logger.Debug("lite conflict scorer: skip decision", "decision_id", decisionID, "error", err)
		return
	}

	// Extract claims from the source decision.
	srcClaims := SplitClaims(src.outcome)
	if len(srcClaims) == 0 {
		return
	}

	// Build the revision chain set for the source. Any candidate in this chain
	// is an intentional supersession (or a prior revision of the same line of
	// thought), not a conflict — exclude it explicitly. Today the trace pipeline
	// also sets valid_to on direct supersedes targets so loadCandidates would
	// filter them out anyway, but explicit chain consultation makes the contract
	// independent of that side effect (matches the full Scorer at scorer.go:414)
	// and is forward-compatible with multi-target supersedes (decision_supersedes
	// join table per ADR-016) and any future relationship that does not invalidate.
	revisionChain, err := queryRevisionChainIDs(ctx, s.db, decisionID, orgID)
	if err != nil {
		s.logger.Warn("lite conflict scorer: revision chain query failed", "decision_id", decisionID, "error", err)
		revisionChain = nil
	}

	// 2. Load recent same-type decisions from other agents (candidate pool).
	candidates, err := s.loadCandidates(ctx, orgID, src)
	if err != nil {
		s.logger.Warn("lite conflict scorer: load candidates failed", "decision_id", decisionID, "error", err)
		return
	}
	if len(candidates) == 0 {
		return
	}

	// 3. Score each candidate pair.
	for _, cand := range candidates {
		if _, inChain := revisionChain[cand.id]; inChain {
			continue
		}

		candClaims := SplitClaims(cand.outcome)
		if len(candClaims) == 0 {
			continue
		}

		topicSim, outcomeDivergence, explanation := scoreClaimOverlap(srcClaims, candClaims, src.outcome, cand.outcome)

		// Threshold: need meaningful topic overlap with outcome divergence.
		if topicSim < 0.3 || outcomeDivergence < 0.2 {
			continue
		}

		significance := topicSim * outcomeDivergence

		// Determine conflict kind.
		conflictKind := "cross_agent"
		if src.agentID == cand.agentID {
			conflictKind = "self_contradiction"
		}

		// Compute severity from decision metadata (type tier),
		// independent of the significance score. See ADR-015.
		severity := ComputeSeverity(SeverityInput{
			DecisionTypeA: src.decisionType,
			DecisionTypeB: cand.decisionType,
			// LiteScorer has no access to decision confidence; zero values
			// are treated as "unknown" by ComputeSeverity (no demotion).
		})
		if severity == "" {
			severity = "low"
		}

		inserted, err := s.insertConflict(ctx, orgID, conflictKind, src, cand, topicSim, outcomeDivergence, significance, severity, explanation)
		if err != nil {
			s.logger.Warn("lite conflict scorer: insert conflict", "error", err)
			continue
		}
		if !inserted {
			continue
		}
		s.logger.Info("lite conflict scored",
			"decision_a", decisionID,
			"decision_b", cand.id,
			"topic_similarity", topicSim,
			"outcome_divergence", outcomeDivergence,
			"significance", significance,
		)
	}
}

type liteDecision struct {
	id              uuid.UUID
	agentID         string
	decisionType    string
	outcome         string
	project         *string
	transactionTime time.Time
}

func (s *LiteScorer) loadDecision(ctx context.Context, id, orgID uuid.UUID) (liteDecision, error) {
	var d liteDecision
	var idStr string
	var project sql.NullString
	var txTime string

	err := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id, decision_type, outcome, project, transaction_time
		 FROM decisions WHERE id = ? AND org_id = ? AND valid_to IS NULL`,
		id.String(), orgID.String(),
	).Scan(&idStr, &d.agentID, &d.decisionType, &d.outcome, &project, &txTime)
	if err != nil {
		return liteDecision{}, fmt.Errorf("load decision: %w", err)
	}
	d.id, _ = uuid.Parse(idStr)
	if project.Valid {
		d.project = &project.String
	}
	d.transactionTime, _ = time.Parse(time.RFC3339Nano, txTime)
	return d, nil
}

func (s *LiteScorer) loadCandidates(ctx context.Context, orgID uuid.UUID, src liteDecision) ([]liteDecision, error) {
	// Load recent same-type decisions (last 50) from any agent.
	// Excludes the source decision and superseded decisions.
	q := `SELECT id, agent_id, decision_type, outcome, project, transaction_time
	      FROM decisions
	      WHERE org_id = ? AND decision_type = ? AND id != ?
	        AND valid_to IS NULL`
	args := []any{orgID.String(), src.decisionType, src.id.String()}

	// Strict project scoping: a decision in project A is only scored against
	// other decisions in project A; a decision with no project is only scored
	// against other untagged decisions. This mirrors the cloud pre-filter in
	// internal/search/local.go:163-181 (and the qdrant/PgCandidateFinder paths)
	// shipped in #372, closing the cross-project FP gap (issue #714) for the
	// SQLite/MCP-stdio path. Lite mode has no project_links table, so there is
	// no opt-in for cross-project comparison here — the cloud Scorer handles
	// that case via storage.LinkedProjects.
	if src.project != nil {
		q += ` AND project = ?`
		args = append(args, *src.project)
	} else {
		q += ` AND project IS NULL`
	}

	q += ` ORDER BY valid_from DESC LIMIT 50`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []liteDecision
	for rows.Next() {
		var d liteDecision
		var idStr string
		var project sql.NullString
		var txTime string
		if err := rows.Scan(&idStr, &d.agentID, &d.decisionType, &d.outcome, &project, &txTime); err != nil {
			return nil, err
		}
		d.id, _ = uuid.Parse(idStr)
		if project.Valid {
			d.project = &project.String
		}
		d.transactionTime, _ = time.Parse(time.RFC3339Nano, txTime)
		out = append(out, d)
	}
	return out, rows.Err()
}

func nullableProject(project *string) sql.NullString {
	if project == nil || *project == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *project, Valid: true}
}

func (s *LiteScorer) insertConflict(ctx context.Context, orgID uuid.UUID, conflictKind string, a, b liteDecision, topicSim, outcomeDivergence, significance float32, severity, explanation string) (bool, error) {
	// The unique constraint is directional. Canonicalize both sides for new
	// writes and check both orders for databases populated by older versions.
	if a.id.String() > b.id.String() {
		a, b = b, a
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	conflictID := uuid.New()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// Find or create conflict group.
	groupID, err := findOrCreateLiteGroup(ctx, tx, orgID, a, b, conflictKind)
	if err != nil {
		return false, fmt.Errorf("find/create group: %w", err)
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO scored_conflicts (
			id, conflict_kind, decision_a_id, decision_b_id, org_id,
			agent_a, agent_b, decision_type_a, decision_type_b,
			outcome_a, outcome_b,
			topic_similarity, outcome_divergence, significance, scoring_method,
			explanation, detected_at, severity, status, group_id,
			project_a, project_b
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE (SELECT COUNT(*) FROM decisions WHERE org_id = ? AND id IN (?, ?) AND valid_to IS NULL) = 2
		  AND NOT EXISTS (
		      SELECT 1 FROM scored_conflicts WHERE org_id = ? AND decision_a_id = ? AND decision_b_id = ?
		  )
		ON CONFLICT(decision_a_id, decision_b_id) DO NOTHING`,
		conflictID.String(), conflictKind,
		a.id.String(), b.id.String(), orgID.String(),
		a.agentID, b.agentID,
		a.decisionType, b.decisionType,
		compact.Truncate(a.outcome, 500), compact.Truncate(b.outcome, 500),
		topicSim, outcomeDivergence, significance,
		"text_claims", explanation, now, severity, "open",
		groupID.String(), nullableProject(a.project), nullableProject(b.project),
		orgID.String(), a.id.String(), b.id.String(),
		orgID.String(), b.id.String(), a.id.String(),
	)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		// Roll back group creation or timestamp changes on a skipped pair.
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func findOrCreateLiteGroup(ctx context.Context, tx *sql.Tx, orgID uuid.UUID, a, b liteDecision, conflictKind string) (uuid.UUID, error) {
	// Normalize agent ordering for deterministic group lookup.
	agentA, agentB := a.agentID, b.agentID
	if agentA > agentB {
		agentA, agentB = agentB, agentA
	}

	var groupIDStr string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM conflict_groups
		 WHERE org_id = ? AND agent_a = ? AND agent_b = ? AND conflict_kind = ? AND decision_type = ?`,
		orgID.String(), agentA, agentB, conflictKind, a.decisionType,
	).Scan(&groupIDStr)

	if err == nil {
		// Update last_detected_at.
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx,
			`UPDATE conflict_groups SET last_detected_at = ? WHERE id = ? AND org_id = ?`,
			now, groupIDStr, orgID.String(),
		); err != nil {
			return uuid.Nil, err
		}
		return uuid.Parse(groupIDStr)
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, err
	}

	// Create new group. Use the later decision's transaction_time as
	// first_detected_at — a conflict can't exist before both decisions exist.
	groupID := uuid.New()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	firstDetected := now
	if !a.transactionTime.IsZero() && !b.transactionTime.IsZero() {
		earliest := a.transactionTime
		if b.transactionTime.After(earliest) {
			earliest = b.transactionTime
		}
		firstDetected = earliest.Format(time.RFC3339Nano)
	}
	topicLabel := storage.TruncateOutcome(a.outcome, 120)
	_, err = tx.ExecContext(ctx,
		`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, conflict_kind, decision_type, group_topic, first_detected_at, last_detected_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		groupID.String(), orgID.String(), agentA, agentB, conflictKind, a.decisionType, topicLabel, firstDetected, now,
	)
	if err != nil {
		return uuid.Nil, err
	}
	return groupID, nil
}

// liteClaim retains word order for exact comparisons. A bag of words alone
// makes "must" and "must not" look nearly identical.
type liteClaim struct {
	text, affirmative, environment string
	words                          map[string]bool
}

func prepareLiteClaims(claims []string) ([]liteClaim, map[string]bool) {
	out := make([]liteClaim, 0, len(claims))
	texts := make(map[string]bool, len(claims))
	for _, raw := range claims {
		text := strings.TrimSuffix(strings.Join(strings.Fields(strings.ToLower(raw)), " "), ".")
		if text == "" || texts[text] {
			continue
		}
		texts[text] = true
		c := liteClaim{text: text, words: uniqueWords(text)}
		for _, env := range []string{"production", "staging", "development", "test"} {
			if strings.HasSuffix(text, " in "+env) {
				c.environment = env
				break
			}
		}
		switch {
		case strings.HasPrefix(text, "do not "):
			c.affirmative = strings.TrimPrefix(text, "do not ")
		case strings.Contains(text, " must not "), strings.Contains(text, " should not "):
			c.affirmative = strings.NewReplacer(" must not ", " must ", " should not ", " should ").Replace(text)
		}
		out = append(out, c)
	}
	return out, texts
}

// scoreClaimOverlap compares two sets of claims to estimate topic overlap and
// outcome divergence. Returns (topicSimilarity, outcomeDivergence, explanation).
//
// Topic similarity measures how many claims address the same subject.
// Outcome divergence measures how much the claims disagree once on the same topic.
func scoreClaimOverlap(claimsA, claimsB []string, outcomeA, outcomeB string) (topicSim, outcomeDivergence float32, explanation string) {
	if len(claimsA) == 0 || len(claimsB) == 0 {
		return 0, 0, ""
	}

	// Measure word-level overlap between outcomes for topic similarity.
	wordsA := uniqueWords(outcomeA)
	wordsB := uniqueWords(outcomeB)
	topicSim = jaccardSimilarity(wordsA, wordsB)

	if topicSim < 0.15 {
		return topicSim, 0, "topics too dissimilar"
	}

	// Identical claims in different order should not be compared against
	// each other as a Cartesian product of unrelated sentences.
	a, textsA := prepareLiteClaims(claimsA)
	b, textsB := prepareLiteClaims(claimsB)
	if maps.Equal(textsA, textsB) {
		return topicSim, 0, "same claims"
	}

	var matchingPairs, contradictions int
	for _, ca := range a {
		for _, cb := range b {
			if ca.environment != "" && cb.environment != "" && ca.environment != cb.environment {
				continue
			}
			if ca.affirmative == cb.text || cb.affirmative == ca.text {
				return topicSim, 1, "one decision explicitly negates the same instruction"
			}
			pairOverlap := jaccardSimilarity(ca.words, cb.words)
			if pairOverlap < 0.25 {
				continue // different topics
			}
			matchingPairs++
			// Same topic — check if the claims meaningfully differ.
			if pairOverlap < 0.7 {
				contradictions++
			}
		}
	}

	if matchingPairs == 0 {
		return topicSim, 0, "no matching claim pairs"
	}

	outcomeDivergence = float32(contradictions) / float32(matchingPairs)

	explanation = fmt.Sprintf("%d/%d claim pairs diverge (topic overlap %.2f)", contradictions, matchingPairs, topicSim)
	return topicSim, outcomeDivergence, explanation
}

// uniqueWords extracts lowercased unique words of 3+ characters from text.
func uniqueWords(text string) map[string]bool {
	words := make(map[string]bool)
	for _, w := range strings.Fields(strings.ToLower(text)) {
		// Strip common punctuation.
		w = strings.Trim(w, ".,;:!?\"'()[]{}/-")
		if len(w) >= 3 {
			words[w] = true
		}
	}
	return words
}

// jaccardSimilarity computes |A ∩ B| / |A ∪ B|.
func jaccardSimilarity(a, b map[string]bool) float32 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	intersection := 0
	for w := range a {
		if b[w] {
			intersection++
		}
	}
	union := len(a) + len(b) - intersection
	if union == 0 {
		return 0
	}
	return float32(intersection) / float32(union)
}

// queryRevisionChainIDs returns all decision IDs in the same supersedes chain
// as the given decision, walking forward (decisions that supersede this one)
// and backward (decisions this one supersedes), capped at 100 hops in each
// direction. The result excludes the input ID itself. Mirrors the PostgreSQL
// helper at internal/storage/decisions.go:GetRevisionChainIDs so that lite mode
// has the same explicit chain-exclusion contract as full mode.
func queryRevisionChainIDs(ctx context.Context, db *sql.DB, id, orgID uuid.UUID) (map[uuid.UUID]struct{}, error) {
	const q = `
	WITH RECURSIVE
	edges AS (
		SELECT id AS superseding_id, supersedes_id AS superseded_id, org_id
		FROM decisions
		WHERE supersedes_id IS NOT NULL AND org_id = ?
		UNION
		SELECT superseding_id, superseded_id, org_id
		FROM decision_supersedes
		WHERE org_id = ?
		  AND relationship <> 'suggested'
	),
	forward_chain(id, supersedes_id, depth) AS (
		SELECT id, supersedes_id, 0 FROM decisions WHERE id = ? AND org_id = ?
		UNION ALL
		SELECT d.id, d.supersedes_id, fc.depth + 1
		FROM edges e
		INNER JOIN decisions d ON d.id = e.superseding_id AND d.org_id = e.org_id
		INNER JOIN forward_chain fc ON e.superseded_id = fc.id
		WHERE e.org_id = ? AND fc.depth < 100
	),
	backward_chain(id, supersedes_id, depth) AS (
		SELECT id, supersedes_id, 0 FROM decisions WHERE id = ? AND org_id = ?
		UNION ALL
		SELECT d.id, d.supersedes_id, bc.depth + 1
		FROM edges e
		INNER JOIN decisions d ON d.id = e.superseded_id AND d.org_id = e.org_id
		INNER JOIN backward_chain bc ON e.superseding_id = bc.id
		WHERE e.org_id = ? AND bc.depth < 100
	)
	SELECT DISTINCT chain_id FROM (
		SELECT id AS chain_id FROM forward_chain WHERE id != ?
		UNION
		SELECT id AS chain_id FROM backward_chain WHERE id != ?
	)`

	rows, err := db.QueryContext(ctx, q,
		orgID.String(),
		orgID.String(),
		id.String(), orgID.String(),
		orgID.String(),
		id.String(), orgID.String(),
		orgID.String(),
		id.String(), id.String(),
	)
	if err != nil {
		return nil, fmt.Errorf("query revision chain: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	chain := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var idStr string
		if err := rows.Scan(&idStr); err != nil {
			return nil, fmt.Errorf("scan revision chain id: %w", err)
		}
		cid, err := uuid.Parse(idStr)
		if err != nil {
			return nil, fmt.Errorf("parse revision chain id %q: %w", idStr, err)
		}
		chain[cid] = struct{}{}
	}
	return chain, rows.Err()
}
