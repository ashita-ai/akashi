package conflicts

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type liteBindingMatch struct {
	decision   liteDecision
	collisions []bindingCollision
}

// A binding names the same setting even when decisions have different types
// or no common wording. Group before LIMIT so the cap applies to decisions,
// retaining every disagreement (at most 16) and reading each outcome once.
func (s *LiteScorer) bindingMatches(ctx context.Context, org uuid.UUID, src liteDecision, chain map[uuid.UUID]struct{}) ([]liteBindingMatch, error) {
	excluded, err := liteExcludedIDs(chain)
	if err != nil {
		return nil, err
	}
	// A Lite database usually has one org. Hint that org_id alone is not
	// selective and pin join order with CROSS JOIN. Without planner statistics,
	// SQLite can scan every binding and decision even for an unbound source.
	const q = `WITH scoped AS NOT MATERIALIZED (
   SELECT b.org_id,b.decision_id,b.parameter,b.parameter_key,b.value,b.provenance,
          ` + storage.BindingComparisonKeySQL + ` AS value_key
   FROM decision_bindings b WHERE likely(b.org_id=?)
 ), matches AS (
   SELECT d.id, json_group_array(json_object(
      'Parameter',mine.parameter,'Value',mine.value,'OtherValue',prior.value,
      'Provenance',mine.provenance,'OtherProvenance',prior.provenance
      ) ORDER BY mine.parameter_key) AS collisions
   FROM scoped mine
   CROSS JOIN scoped prior ON prior.org_id=mine.org_id AND prior.parameter_key=mine.parameter_key
     AND prior.value_key<>mine.value_key AND prior.decision_id<>mine.decision_id
   JOIN decisions d ON d.id=prior.decision_id AND d.org_id=prior.org_id
   WHERE mine.decision_id=? AND d.valid_to IS NULL AND d.project IS ?
     AND d.id NOT IN (SELECT value FROM json_each(?))
   GROUP BY d.id
   ORDER BY d.valid_from DESC,d.id
   LIMIT 100
 )
 SELECT ` + liteCandidateColumns + `, m.collisions FROM matches m CROSS JOIN decisions d ON d.id=m.id AND d.org_id=?`
	rows, err := s.db.QueryContext(ctx, q, org.String(), src.id.String(), src.project, excluded, org.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []liteBindingMatch
	for rows.Next() {
		var match liteBindingMatch
		var raw string
		if err := scanLiteCandidate(rows, &match.decision, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &match.collisions); err != nil {
			return nil, err
		}
		filtered := match.collisions[:0]
		for _, col := range match.collisions {
			paramKey := col.ParameterKey
			if paramKey == "" {
				probe := model.Binding{Parameter: col.Parameter, Value: col.Value}
				if err := probe.Canonicalize(); err == nil {
					paramKey = probe.ParameterKey
				}
			}
			if IsNonContradictoryBindingMismatch(paramKey, col.Value, col.OtherValue, src.outcome, match.decision.outcome) {
				continue
			}
			filtered = append(filtered, col)
		}
		if len(filtered) == 0 {
			continue
		}
		match.collisions = filtered
		result = append(result, match)
	}
	return result, rows.Err()
}
