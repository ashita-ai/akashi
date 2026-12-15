package conflicts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/storage"
)

// LiteScorer checks explicit bindings and text in the same project without
// external services. Only the text path requires matching decision types.
type LiteScorer struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewLiteScorer creates a LiteScorer backed by the given sql.DB.
func NewLiteScorer(db *sql.DB, logger *slog.Logger) *LiteScorer {
	return &LiteScorer{db: db, logger: logger}
}

// ScoreForDecision finds and scores potential conflicts for a newly traced decision.
func (s *LiteScorer) ScoreForDecision(ctx context.Context, decisionID, orgID uuid.UUID) {
	// 1. Load the source decision.
	src, err := s.loadDecision(ctx, decisionID, orgID)
	if err != nil {
		s.logger.Debug("akashi-local skipped conflict scoring for decision", "decision_id", decisionID, "error", err)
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
		s.logger.Warn("akashi-local failed to query the revision chain", "decision_id", decisionID, "error", err)
		return
	}

	// Read text candidates first, but score bindings first. A trace that
	// commits after the binding read must not enter this pass as a text
	// candidate and claim the unique pair before its own binding check.
	srcClaims := prepareLiteOutcome(liteClaims(src.outcome), src.outcome)
	var candidates []liteDecision
	if len(srcClaims.claims) > 0 {
		candidates, err = s.loadCandidates(ctx, orgID, src, revisionChain)
		if err != nil {
			s.logger.Warn("akashi-local failed to load conflict candidates", "decision_id", decisionID, "error", err)
			candidates = nil
		}
	}

	// Binding evidence takes priority and can stand alone on short outcomes.
	pairs, err := s.bindingMatches(ctx, orgID, src, revisionChain)
	if err != nil {
		s.logger.Warn("akashi-local failed to load bindings", "error", err)
	}
	bound := make(map[uuid.UUID]bool, len(pairs))
	for _, pair := range pairs {
		if ctx.Err() != nil {
			return
		}
		cand := pair.decision
		bound[cand.id] = true
		question, reason := formatBindingCollisionText(src.agentID, cand.agentID, src.id, cand.id, pair.collisions)
		s.persist(ctx, orgID, src, cand, liteEvidence{
			method: bindingConflictScoringMethod(pair.collisions), explanation: reason, topicLabel: question,
		})
	}

	// Score remaining text candidates only.
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		if bound[cand.id] {
			continue
		}
		candClaims := liteClaims(cand.outcome)
		if len(candClaims) == 0 {
			continue
		}

		e := scoreLiteOutcomes(srcClaims, prepareLiteOutcome(candClaims, cand.outcome))
		if meetsLiteThreshold(e.topic, e.divergence) {
			s.persist(ctx, orgID, src, cand, e)
		}
	}
}

// These distinguish the reasons for text alerts without changing the
// persisted scoring method or interpreting the human-readable explanation.
const (
	LitePattern     = "pattern"
	LiteWordOverlap = "word_overlap"
)

type liteEvidence struct {
	method, explanation, topicLabel string
	topic, divergence               float32
	basis                           string
}

func litePatternMatch(reason string) liteEvidence {
	return liteEvidence{method: "text_claims", topic: 1, divergence: 1, explanation: reason, basis: LitePattern}
}

func (s *LiteScorer) persist(ctx context.Context, orgID uuid.UUID, src, cand liteDecision, e liteEvidence) {
	inserted, err := s.insertConflict(ctx, orgID, src, cand, e)
	if err != nil {
		s.logger.Warn("akashi-local failed to insert conflict", "error", err)
	} else if inserted {
		s.logger.Info("akashi-local scored conflict", "decision_a", src.id, "decision_b", cand.id, "method", e.method)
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

func nullableProject(project *string) sql.NullString {
	if project == nil || *project == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *project, Valid: true}
}

func (s *LiteScorer) insertConflict(ctx context.Context, orgID uuid.UUID, a, b liteDecision, e liteEvidence) (bool, error) {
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

	kind := "cross_agent"
	if a.agentID == b.agentID {
		kind = "self_contradiction"
	}
	// Never co-resolve unrelated projects or a different binding collision.
	// Keep legacy unscoped groups separate from all new comparisons.
	scope := "text:"
	if a.project != nil {
		scope += *a.project
	}
	var topic, divergence, significance *float32
	var category, relationship string
	if e.method == "text_claims" {
		product := e.topic * e.divergence
		topic, divergence, significance = &e.topic, &e.divergence, &product
		e.topicLabel = a.outcome
	} else {
		scope = "binding:" + a.id.String() + ":" + b.id.String()
		category, relationship = "factual", "contradiction"
	}
	severity := ComputeSeverity(SeverityInput{DecisionTypeA: a.decisionType, DecisionTypeB: b.decisionType, Category: category})
	if severity == "" {
		severity = "low"
	}
	groupID, err := findOrCreateLiteGroup(ctx, tx, orgID, a, b, kind, scope, e.topicLabel)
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
			project_a, project_b, category, relationship
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, '')
		WHERE (SELECT COUNT(*) FROM decisions WHERE org_id = ? AND id IN (?, ?) AND valid_to IS NULL
		           AND COALESCE(project, '') = COALESCE(?, '')) = 2
		  AND NOT EXISTS (
		      SELECT 1 FROM scored_conflicts WHERE org_id = ? AND decision_a_id = ? AND decision_b_id = ?
		  )
		ON CONFLICT(decision_a_id, decision_b_id) DO NOTHING`,
		conflictID.String(), kind,
		a.id.String(), b.id.String(), orgID.String(),
		a.agentID, b.agentID,
		a.decisionType, b.decisionType,
		compact.Truncate(a.outcome, 500), compact.Truncate(b.outcome, 500),
		topic, divergence, significance,
		e.method, e.explanation, now, severity, "open",
		groupID.String(), nullableProject(a.project), nullableProject(b.project), category, relationship,
		orgID.String(), a.id.String(), b.id.String(), nullableProject(a.project),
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

func findOrCreateLiteGroup(ctx context.Context, tx *sql.Tx, orgID uuid.UUID, a, b liteDecision, conflictKind, scope, label string) (uuid.UUID, error) {
	// Normalize agent ordering for deterministic group lookup.
	agentA, agentB := a.agentID, b.agentID
	if agentA > agentB {
		agentA, agentB = agentB, agentA
	}

	var groupIDStr string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM conflict_groups
		 WHERE org_id = ? AND agent_a = ? AND agent_b = ? AND conflict_kind = ? AND decision_type = ? AND scope_key=?`,
		orgID.String(), agentA, agentB, conflictKind, a.decisionType, scope,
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
	topicLabel := storage.TruncateOutcome(label, 120)
	_, err = tx.ExecContext(ctx,
		`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, conflict_kind, decision_type, scope_key, group_topic, first_detected_at, last_detected_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		groupID.String(), orgID.String(), agentA, agentB, conflictKind, a.decisionType, scope, topicLabel, firstDetected, now,
	)
	if err != nil {
		return uuid.Nil, err
	}
	return groupID, nil
}

// Short directives like "Enable TLS" are useful for exact comparison but
// should not be treated as general embedding claims or loose text matches.
func liteClaims(outcome string) []string {
	return splitClaimFragments(outcome, 1)
}

func meetsLiteThreshold(topicSim, outcomeDivergence float32) bool {
	return topicSim >= 0.3 && outcomeDivergence >= 0.2
}

type liteClaim struct {
	operation                      *liteOperation
	schedule                       string
	text, environment, prohibition string
	directive                      directive
	words                          map[string]bool
}

type liteOutcome struct {
	review       *liteReview
	claims       []liteClaim
	texts, words map[string]bool
}

// Parse the source once per scoring pass, even with a full candidate window.
func prepareLiteOutcome(claims []string, outcome string) liteOutcome {
	out := liteOutcome{
		claims: make([]liteClaim, 0, len(claims)),
		texts:  make(map[string]bool, len(claims)),
		words:  uniqueWords(outcome),
	}
	for _, raw := range claims {
		text := normalizeInstruction(raw)
		if text == "" || out.texts[text] {
			continue
		}
		if len(out.claims) == 0 {
			out.review = parseLiteReview(text)
		}
		out.texts[text] = true
		claim := liteClaim{text: text, directive: parseDirective(text), environment: instructionEnvironment(text)}
		// Shared vocabulary alone is especially misleading for questions
		// and independently conditioned instructions. Keep exact checks.
		if len(raw) >= 20 && !strings.HasSuffix(text, "?") &&
			!strings.HasPrefix(text, "if ") && !strings.HasPrefix(text, "when ") && !strings.HasPrefix(text, "unless ") {
			claim.operation = parseLiteOperation(text)
			claim.words = uniqueWords(text)
			claim.schedule = weeklySchedule(claim.words)
			claim.prohibition = prohibitionKey(text)
		}
		out.claims = append(out.claims, claim)
	}
	return out
}

// scoreLiteOutcomes compares exact instructions before using the general
// word-overlap heuristic. An explicit contradiction in one sentence remains
// evidence even when two decisions give very different rationales.
func scoreLiteOutcomes(a, b liteOutcome) liteEvidence {
	if len(a.claims) == 0 || len(b.claims) == 0 {
		return liteEvidence{}
	}
	// Shared findings are agreement, even if they were reordered.
	if !a.texts[b.claims[0].text] && !b.texts[a.claims[0].text] {
		if reason := compareLiteReviews(a.review, b.review); reason != "" {
			return litePatternMatch(reason)
		}
	}
	topicSim := jaccardSimilarity(a.words, b.words)

	// Index exact comparisons by subject so many short commands do not
	// introduce a quadratic scan. Only substantial claims need fuzzy matching.
	bySubject := make(map[string][]*liteClaim)
	bySetting := make(map[string][]*liteClaim)
	var longer []*liteClaim
	for i := range b.claims {
		cb := &b.claims[i]
		// Cancel identical claims before pairing any additional details.
		if a.texts[cb.text] {
			continue
		}
		if subject := cb.directive.subject; subject != "" {
			bySubject[subject] = append(bySubject[subject], cb)
		}
		if setting := cb.directive.setting; setting != nil {
			bySetting[setting.key] = append(bySetting[setting.key], cb)
		}
		if cb.words != nil {
			longer = append(longer, cb)
		}
	}
	useOverlap := topicSim >= 0.15 && (a.review == nil || b.review == nil)
	var index liteOverlapIndex
	const directPairLimit = 4096
	if useOverlap && len(a.claims)*len(longer) > directPairLimit {
		index = newLiteOverlapIndex(longer)
	}
	var matchingPairs, contradictions int
	for _, ca := range a.claims {
		if b.texts[ca.text] {
			continue
		}
		if x := ca.directive.setting; x != nil {
			for _, cb := range bySetting[x.key] {
				if sameEnvironment(ca.environment, cb.environment) && disjointSettings(x, cb.directive.setting) {
					return litePatternMatch("incompatible values for the same setting")
				}
			}
		}
		for _, cb := range bySubject[ca.directive.subject] {
			if opposed, _ := compareDirectives(ca.directive, cb.directive); opposed && sameEnvironment(ca.environment, cb.environment) {
				return litePatternMatch("opposite instructions for the same subject")
			}
		}
		if useOverlap && ca.words != nil {
			matched, divergent := index.compare(&ca, longer)
			matchingPairs += matched
			contradictions += divergent
		}
	}
	e := liteEvidence{method: "text_claims", topic: topicSim}
	switch {
	case topicSim < 0.15:
		e.explanation = "topics too dissimilar"
	case matchingPairs == 0:
		e.explanation = "no divergent claim pairs"
	default:
		e.divergence = float32(contradictions) / float32(matchingPairs)
		// Overlap is lexical. Two policies can use similar words and
		// still apply to different conditions or different actions.
		if meetsLiteThreshold(e.topic, e.divergence) {
			e.basis = LiteWordOverlap
			e.explanation = "Possible conflict based on wording alone. Check whether both decisions can apply together."
		} else {
			e.explanation = "word overlap below the alert threshold"
		}
	}
	return e
}

func (index liteOverlapIndex) compare(ca *liteClaim, longer []*liteClaim) (matchingPairs, contradictions int) {
	counts := index.intersections(ca.words)
	for i, cb := range longer {
		if counts != nil && counts[i] == 0 {
			continue
		}
		if !sameEnvironment(ca.environment, cb.environment) ||
			ca.schedule != "" && cb.schedule != "" && ca.schedule != cb.schedule {
			continue
		}
		if ca.prohibition != "" && ca.prohibition == cb.prohibition {
			continue
		}
		if _, known := compareDirectives(ca.directive, cb.directive); known {
			continue
		}
		var pairOverlap float32
		if counts != nil {
			pairOverlap = jaccardRatio(counts[i], len(ca.words), len(cb.words))
		} else {
			pairOverlap = jaccardSimilarity(ca.words, cb.words)
		}
		if pairOverlap < 0.25 {
			continue
		}
		matchingPairs++
		// Keep the denominator unchanged. Removing a matching pair could
		// otherwise turn a second weak claim into a new alert.
		if pairOverlap < 0.7 && !parallelOperations(ca.operation, cb.operation) {
			contradictions++
		}
	}
	return matchingPairs, contradictions
}

// A shared event can dominate short independent instructions ("Check X
// during rollout" and "Check Y during rollout"). Compare objects only for
// additive operations with the same verb and the exact same event. Choices
// such as "Use X for Y", values and qualified actions keep normal scoring.
type liteOperation struct {
	verb, event string
	objects     map[string]bool
}

func parseLiteOperation(text string) *liteOperation {
	verb, rest, _ := strings.Cut(text, " ")
	switch verb {
	case "apply", "audit", "check", "collect", "inspect", "log", "monitor", "record", "test", "track", "verify":
	default:
		return nil
	}
	for _, sep := range []string{" during ", " after ", " before ", " while ", " when "} {
		objects, event, ok := strings.Cut(rest, sep)
		if !ok {
			continue
		}
		if event == "" || strings.Trim(objects, "abcdefghijklmnopqrstuvwxyz ") != "" {
			return nil
		}
		words := uniqueWords(objects)
		// Restrict the exception to short, plain objects. A qualifier,
		// bound or alternative can change the meaning of the instruction.
		if len(words) < 2 || len(words) > 3 || len(words) != len(strings.Fields(objects)) {
			return nil
		}
		for word := range words {
			switch word {
			case "only", "except", "not", "never", "without", "instead", "must", "always", "unless",
				"for", "with", "from", "than", "and", "ban", "allow", "deny", "block", "require", "prohibit",
				"mandatory", "optional", "permission", "exclusive", "default", "maximum", "minimum":
				return nil
			}
		}
		return &liteOperation{verb, sep + event, words}
	}
	return nil
}

func parallelOperations(a, b *liteOperation) bool {
	if a == nil || b == nil || a.verb != b.verb || a.event != b.event {
		return false
	}
	// Apply the same overlap floor to the objects themselves.
	return jaccardSimilarity(a.objects, b.objects) < 0.25
}

// Weekdays and weekends describe disjoint schedules. Avoid inferring a
// restriction from negative or combined descriptions.
func weeklySchedule(words map[string]bool) string {
	if words["except"] || words["not"] || words["never"] || words["excluding"] {
		return ""
	}
	weekday, weekend := words["weekday"] || words["weekdays"], words["weekend"] || words["weekends"]
	if weekday == weekend {
		return ""
	}
	if weekday {
		return "weekdays"
	}
	return "weekends"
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
	return jaccardRatio(intersection, len(a), len(b))
}

func jaccardRatio(intersection, a, b int) float32 {
	return float32(intersection) / float32(a+b-intersection)
}

// Large lists repeatedly look up the same words across thousands of claim
// pairs. Index one side and reuse a row of intersection counts. The zero
// value keeps short decisions on the direct path without allocating.
type liteOverlapIndex struct {
	positions map[string][]int
	counts    []int
}

func newLiteOverlapIndex(claims []*liteClaim) liteOverlapIndex {
	positions := make(map[string][]int)
	for i, claim := range claims {
		for word := range claim.words {
			positions[word] = append(positions[word], i)
		}
	}
	return liteOverlapIndex{positions: positions, counts: make([]int, len(claims))}
}

func (idx liteOverlapIndex) intersections(words map[string]bool) []int {
	if idx.counts == nil {
		return nil
	}
	clear(idx.counts)
	for word := range words {
		for _, i := range idx.positions[word] {
			idx.counts[i]++
		}
	}
	return idx.counts
}

// queryRevisionChainIDs returns all decision IDs in the same supersedes chain
// as the given decision, walking forward (decisions that supersede this one)
// and backward (decisions this one supersedes), capped at 100 hops in each
// direction. The result excludes the input ID itself. Mirrors the PostgreSQL
// helper at internal/storage/decisions.go:GetRevisionChainIDs so that lite mode
// has the same explicit chain-exclusion contract as full mode. UNION avoids
// revisiting each path to the same decision at a given depth in a merged DAG.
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
		UNION
		SELECT d.id, d.supersedes_id, fc.depth + 1
		FROM edges e
		INNER JOIN decisions d ON d.id = e.superseding_id AND d.org_id = e.org_id
		INNER JOIN forward_chain fc ON e.superseded_id = fc.id
		WHERE e.org_id = ? AND fc.depth < 100
	),
	backward_chain(id, supersedes_id, depth) AS (
		SELECT id, supersedes_id, 0 FROM decisions WHERE id = ? AND org_id = ?
		UNION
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
