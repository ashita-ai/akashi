package storage

import (
	"time"

	"github.com/google/uuid"
)

// SQLiteAssessmentOrder is the newest verdict first for assessment alias a.
// Sort both SQLite UTC datetimes and UTC RFC3339Nano values chronologically.
// A whole second must precede its fractions. Break ties by insertion order.
const SQLiteAssessmentOrder = `replace(rtrim(a.created_at,'Z'),' ','T') DESC, a.rowid DESC`

// ReviewedCitations counts later active citing decisions, not rulings. A
// citation records a reference. It need not imply agreement or adoption.
type ReviewedCitations struct {
	Selected        int `json:"selected"`
	Overridden      int `json:"overridden"`
	Mixed           int `json:"mixed"`
	OtherAgent      int `json:"other_agent"`
	DistinctTargets int `json:"distinct_targets"`
	// These counts concern the citing decision, not the precedent.
	Assessed        int `json:"assessed"`
	MajorityCorrect int `json:"majority_correct"`
}

// ReviewOutcomeQuery counts current resolutions by review date and later
// references by citing decision. The ordinary report
// window still applies to the citing decision's effective date. A backdated
// decision recorded after review is a later citation, not evidence that the
// author knew of the ruling on the earlier date.
func ReviewOutcomeQuery(orgID uuid.UUID, from, to *time.Time, sqlite bool) (string, []any) {
	a := &groupArgs{sqlite: sqlite}
	var org string
	if sqlite {
		org = a.bind(orgID.String())
	} else {
		org = a.bind(orgID)
	}
	erased := a.bind(ErasedSentinel)
	stamp := func(column string) string {
		if sqlite {
			// Stored UTC RFC3339Nano and legacy SQLite whole-second UTC times.
			// Strip the suffix so a whole second sorts before its fractions.
			return "replace(rtrim(" + column + ",'Z'),' ','T')"
		}
		return column
	}
	boundary := func(t time.Time) string {
		if sqlite {
			return stamp(a.bind(t.UTC().Format(time.RFC3339Nano)))
		}
		return a.bind(t)
	}
	window := func(column string) string {
		var clause string
		if from != nil {
			clause += " AND " + stamp(column) + " >= " + boundary(*from)
		}
		if to != nil {
			clause += " AND " + stamp(column) + " < " + boundary(*to)
		}
		return clause
	}
	// Use the same tie-break as each engine's direct assessment summary.
	feedbackOrder := "a.created_at DESC, a.id DESC"
	if sqlite {
		feedbackOrder = SQLiteAssessmentOrder
	}
	visible := ""
	if !sqlite {
		visible = ` AND NOT EXISTS (SELECT 1 FROM decision_erasures e
   WHERE e.org_id=d.org_id AND e.decision_id IN (d.id,sc.decision_a_id,sc.decision_b_id))`
	}
	// Collapse every applicable review before counting a citation. Reopened
	// disputes and withdrawn rulings are not evidence of a current choice.
	q := `WITH refs AS (
  SELECT d.org_id, d.id, d.precedent_ref, d.agent_id <> p.agent_id AS other_author,
         MAX(CASE WHEN sc.winning_decision_id = p.id THEN 1 ELSE 0 END) AS won,
         MAX(CASE WHEN sc.winning_decision_id <> p.id THEN 1 ELSE 0 END) AS lost
  FROM decisions d
  JOIN decisions p ON p.id = d.precedent_ref AND p.org_id = d.org_id
  JOIN scored_conflicts sc ON sc.org_id = d.org_id AND p.id IN (sc.decision_a_id, sc.decision_b_id)
  JOIN decisions peer ON peer.org_id = sc.org_id AND peer.id =
    CASE WHEN p.id = sc.decision_a_id THEN sc.decision_b_id ELSE sc.decision_a_id END
  WHERE d.org_id = ` + org + ` AND d.valid_to IS NULL AND d.id <> p.id
    AND d.outcome <> ` + erased + ` AND p.outcome <> ` + erased + ` AND peer.outcome <> ` + erased + `
    AND sc.status = 'resolved' AND sc.decision_a_id <> sc.decision_b_id
    AND sc.winning_decision_id IN (sc.decision_a_id, sc.decision_b_id)
    AND ` + stamp("sc.resolved_at") + " < " + stamp("d.transaction_time") + visible + window("d.valid_from") + `
  GROUP BY d.org_id, d.id, d.precedent_ref, d.agent_id, p.agent_id
 ), feedback AS (
  SELECT org_id, decision_id, COUNT(*) FILTER (WHERE outcome='correct') * 2 > COUNT(*) AS majority_correct
  FROM (
   SELECT a.org_id, a.decision_id, a.outcome,
          ROW_NUMBER() OVER (PARTITION BY a.org_id, a.decision_id, a.assessor_agent_id
                             ORDER BY ` + feedbackOrder + `) AS rn
   FROM refs r JOIN decision_assessments a ON a.org_id=r.org_id AND a.decision_id=r.id
   WHERE a.org_id=` + org + ` AND a.source='manual'
  ) latest WHERE rn=1
  GROUP BY org_id, decision_id
 ), rulings AS (
  SELECT COUNT(*) FILTER (WHERE ` + ResolvedWinnerSQL + ` IS NOT NULL) AS decided,
         COUNT(*) FILTER (WHERE ` + ResolvedWinnerSQL + ` IS NULL) AS no_winner
  FROM scored_conflicts sc
  WHERE sc.org_id = ` + org + ` AND sc.status = 'resolved'` + window("sc.resolved_at") + `
 )
 SELECT rulings.decided, rulings.no_winner, citations.*
 FROM rulings CROSS JOIN (
 SELECT COUNT(*) FILTER (WHERE won=1 AND lost=0),
        COUNT(*) FILTER (WHERE won=0 AND lost=1),
        COUNT(*) FILTER (WHERE won=1 AND lost=1),
        COUNT(*) FILTER (WHERE other_author),
        COUNT(DISTINCT precedent_ref),
        COUNT(f.decision_id),
        COUNT(*) FILTER (WHERE f.majority_correct)
 FROM refs r LEFT JOIN feedback f ON f.org_id=r.org_id AND f.decision_id=r.id
 ) citations`
	return q, a.values
}

// ScanReviewOutcomes counts one win and one loss per decided pair.
func (s *OutcomeSignalsSummary) ScanReviewOutcomes(row interface{ Scan(...any) error }) error {
	c := &s.ReviewedCitations
	if err := row.Scan(&s.ConflictsWon, &s.ConflictsNoWinner, &c.Selected, &c.Overridden, &c.Mixed, &c.OtherAgent, &c.DistinctTargets,
		&c.Assessed, &c.MajorityCorrect); err != nil {
		return err
	}
	s.ConflictsLost = s.ConflictsWon
	return nil
}
