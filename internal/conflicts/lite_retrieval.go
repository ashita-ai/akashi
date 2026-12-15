package conflicts

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	liteRecentLimit      = 50
	liteOlderLimit       = 128
	liteExtraLimit       = 12
	liteInstructionBytes = 512
)

const liteCandidateColumns = "d.id, d.agent_id, d.decision_type, d.outcome, d.project, d.transaction_time"

// SQLite's IS treats two NULL projects as equal, while tagged decisions
// require the same project. Apply both project and lineage before LIMIT so
// a long run of related revisions cannot evict an independent candidate.
const liteCandidateScope = `
 WHERE d.org_id = ? AND d.decision_type = ? AND d.project IS ?
   AND d.id != ? AND d.valid_to IS NULL`

// One bound value avoids SQLite's variable limit for wide revision graphs.
func liteExcludedIDs(chain map[uuid.UUID]struct{}) (string, error) {
	ids := make([]uuid.UUID, 0, len(chain))
	for id := range chain {
		ids = append(ids, id)
	}
	excluded, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("encode revision exclusions: %w", err)
	}
	return string(excluded), nil
}

func (s *LiteScorer) loadCandidates(ctx context.Context, orgID uuid.UUID, src liteDecision, chain map[uuid.UUID]struct{}) ([]liteDecision, error) {
	scope := liteCandidateScope
	args := []any{orgID.String(), src.decisionType, src.project, src.id.String()}
	if len(chain) > 0 {
		excluded, err := liteExcludedIDs(chain)
		if err != nil {
			return nil, err
		}
		scope += " AND d.id NOT IN (SELECT value FROM json_each(?))"
		args = append(args, excluded)
	}

	limit := liteRecentLimit
	if liteSingleInstruction(src.outcome) {
		limit += liteOlderLimit
	}
	q := "SELECT " + liteCandidateColumns + " FROM decisions d" + scope + " ORDER BY d.valid_from DESC, d.id LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	// The recent window retains normal claim scoring. Longer histories
	// get a bounded scan for exact opposites only. Never use corpus-wide
	// rank or global posting limits. Other projects cannot take a slot.
	var out []liteDecision
	scanned := 0
	for len(out) < liteRecentLimit+liteExtraLimit && rows.Next() {
		var d liteDecision
		if err := scanLiteCandidate(rows, &d); err != nil {
			return nil, err
		}
		scanned++
		if scanned > liteRecentLimit &&
			(!liteSingleInstruction(d.outcome) || !explicitlyOppose(src.outcome, d.outcome)) {
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Expanding a long or multi-clause decision outside the normal window can
// mistake an exception, qualifier or rationale for a standing instruction.
func liteSingleInstruction(raw string) bool {
	if len(raw) > liteInstructionBytes {
		return false
	}
	text := normalizeInstruction(raw)
	if text == "" || strings.Contains(text, "?") || instructionHead(text) != text {
		return false
	}
	claims := liteClaims(raw)
	return len(claims) == 1 && normalizeInstruction(claims[0]) == text
}

func scanLiteCandidate(rows *sql.Rows, d *liteDecision, extra ...any) error {
	var txTime string
	fields := []any{&d.id, &d.agentID, &d.decisionType, &d.outcome, &d.project, &txTime}
	if err := rows.Scan(append(fields, extra...)...); err != nil {
		return err
	}
	d.transactionTime, _ = time.Parse(time.RFC3339Nano, txTime)
	return nil
}
