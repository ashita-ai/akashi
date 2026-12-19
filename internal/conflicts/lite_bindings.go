package conflicts

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type liteBindingMatch struct {
	decision   liteDecision
	collisions []bindingCollision
}

// Rank in scope before reading the result. Exclude harmless differences
// before counting toward the cap, retaining all settings on the last pair.
func (s *LiteScorer) bindingMatches(ctx context.Context, org uuid.UUID, src liteDecision, chain map[uuid.UUID]struct{}) ([]liteBindingMatch, error) {
	excluded, err := liteExcludedIDs(chain)
	if err != nil {
		return nil, err
	}
	// Start with the source's declarations, then probe by parameter.
	// SQLite can otherwise scan the entire org even for an unbound source.
	const q = `WITH scoped AS NOT MATERIALIZED (
  SELECT b.org_id, b.decision_id, b.parameter, b.parameter_key, b.value, b.provenance,
         ` + storage.BindingComparisonKeySQL + ` AS value_key
  FROM decision_bindings b WHERE likely(b.org_id=?)
 )
 SELECT ` + liteCandidateColumns + `, json_group_array(json_object(
   'ParameterKey',mine.parameter_key,'Parameter',mine.parameter,
   'Value',mine.value,'OtherValue',prior.value,
   'Provenance',mine.provenance,'OtherProvenance',prior.provenance
 ) ORDER BY mine.parameter_key)
 FROM scoped mine
 CROSS JOIN scoped prior ON prior.org_id=mine.org_id AND prior.parameter_key=mine.parameter_key
   AND prior.value_key<>mine.value_key AND prior.decision_id<>mine.decision_id
 CROSS JOIN decisions d ON d.id=prior.decision_id AND d.org_id=prior.org_id
 WHERE mine.decision_id=? AND d.valid_to IS NULL AND d.outcome<>? AND d.project IS ?
   AND d.id NOT IN (SELECT value FROM json_each(?))
 GROUP BY d.id ORDER BY ` + storage.SQLiteDecisionOrder
	rows, err := s.db.QueryContext(ctx, q, org.String(), src.id.String(), model.ErasedSentinel, src.project, excluded)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []liteBindingMatch
	for len(result) < 100 && rows.Next() {
		var match liteBindingMatch
		var raw string
		if err := scanLiteCandidate(rows, &match.decision, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &match.collisions); err != nil {
			return nil, err
		}
		match.collisions = slices.DeleteFunc(match.collisions, func(c bindingCollision) bool {
			return IsNonContradictoryBindingMismatch(c.ParameterKey, c.Value, c.OtherValue, src.outcome, match.decision.outcome)
		})
		if len(match.collisions) > 0 {
			result = append(result, match)
		}
	}
	return result, rows.Err()
}
