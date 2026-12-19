//go:build !lite

package conflicts

import (
	"context"
	"fmt"
)

// LoadCandidateAuditObservations loads blind-labeled surviving pairs from
// conflict_gold_labels and blind-labeled suppressed pairs from
// suppressed_pair_samples, keying every observation on canonical unordered
// (decision_a_id, decision_b_id) so end-to-end IPW recall can be computed
// alongside surviving-queue precision.
//
// If a pair appears in both tables (for example, suppressed once and surfaced
// after a later rescore), the surviving observation takes precedence so each
// candidate pair is counted exactly once.
func LoadCandidateAuditObservations(ctx context.Context, db goldQuerier, orgID string, suppressionRate float64) ([]CandidateAuditObservation, error) {
	if suppressionRate <= 0 || suppressionRate > 1 {
		return nil, fmt.Errorf("load candidate audit observations: suppressionRate must be in (0, 1], got %v", suppressionRate)
	}

	const survivingQuery = `
SELECT sc.decision_a_id::text, sc.decision_b_id::text,
       g.label, COALESCE(sc.relationship, '')
FROM conflict_gold_labels g
JOIN scored_conflicts sc ON sc.id = g.scored_conflict_id
WHERE g.org_id = $1 AND g.label <> $2
ORDER BY sc.detected_at`

	survRows, err := db.Query(ctx, survivingQuery, orgID, GoldInsufficient)
	if err != nil {
		return nil, fmt.Errorf("load candidate audit surviving pairs: %w", err)
	}
	defer survRows.Close()

	seen := make(map[string]struct{})
	var out []CandidateAuditObservation
	for survRows.Next() {
		var decA, decB, label, rel string
		if err := survRows.Scan(&decA, &decB, &label, &rel); err != nil {
			return nil, fmt.Errorf("load candidate audit surviving pairs: scan: %w", err)
		}
		a, b := CanonicalPairKey(decA, decB)
		key := a + "|" + b
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, CandidateAuditObservation{
			DecisionAID:            a,
			DecisionBID:            b,
			Stratum:                StratumSurviving,
			InclusionProb:          1.0,
			Split:                  AssignGoldSplit(a, b),
			ExpectedContradiction:  label == GoldContradiction,
			PredictedContradiction: rel == GoldContradiction,
		})
	}
	if err := survRows.Err(); err != nil {
		return nil, fmt.Errorf("load candidate audit surviving pairs: iterate: %w", err)
	}

	const suppressedQuery = `
SELECT decision_a_id::text, decision_b_id::text, rule, label
FROM suppressed_pair_samples
WHERE org_id = $1 AND label IS NOT NULL AND label <> $2
ORDER BY sampled_at`

	suppRows, err := db.Query(ctx, suppressedQuery, orgID, GoldInsufficient)
	if err != nil {
		return nil, fmt.Errorf("load candidate audit suppressed pairs: %w", err)
	}
	defer suppRows.Close()

	for suppRows.Next() {
		var decA, decB, rule, label string
		if err := suppRows.Scan(&decA, &decB, &rule, &label); err != nil {
			return nil, fmt.Errorf("load candidate audit suppressed pairs: scan: %w", err)
		}
		a, b := CanonicalPairKey(decA, decB)
		key := a + "|" + b
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, CandidateAuditObservation{
			DecisionAID:            a,
			DecisionBID:            b,
			Stratum:                StratumSuppressed,
			InclusionProb:          suppressionRate,
			FilterRule:             rule,
			Split:                  AssignGoldSplit(a, b),
			ExpectedContradiction:  label == GoldContradiction,
			PredictedContradiction: false,
		})
	}
	if err := suppRows.Err(); err != nil {
		return nil, fmt.Errorf("load candidate audit suppressed pairs: iterate: %w", err)
	}

	return out, nil
}
