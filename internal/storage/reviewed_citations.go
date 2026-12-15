package storage

import (
	"time"

	"github.com/google/uuid"
)

// ReviewedCitations counts later active citing decisions, not rulings. A
// citation records a reference. It need not imply agreement or adoption.
type ReviewedCitations struct {
	Selected        int `json:"selected"`
	Overridden      int `json:"overridden"`
	Mixed           int `json:"mixed"`
	OtherAgent      int `json:"other_agent"`
	DistinctTargets int `json:"distinct_targets"`
}

// ReviewedCitationQuery compares recording times. The ordinary report
// window still applies to the citing decision's effective date. A backdated
// decision recorded after review is a later citation, not evidence that the
// author knew of the ruling on the earlier date.
func ReviewedCitationQuery(orgID uuid.UUID, from, to *time.Time, sqlite bool) (string, []any) {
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
	window := ""
	if from != nil {
		window += " AND " + stamp("d.valid_from") + " >= " + boundary(*from)
	}
	if to != nil {
		window += " AND " + stamp("d.valid_from") + " < " + boundary(*to)
	}
	visible := ""
	if !sqlite {
		visible = ` AND NOT EXISTS (SELECT 1 FROM decision_erasures e
   WHERE e.org_id=d.org_id AND e.decision_id IN (d.id,sc.decision_a_id,sc.decision_b_id))`
	}
	// Collapse every applicable review before counting a citation. Reopened
	// disputes and withdrawn rulings are not evidence of a current choice.
	q := `WITH refs AS (
  SELECT d.id, d.precedent_ref, d.agent_id <> p.agent_id AS other_author,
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
    AND ` + stamp("sc.resolved_at") + " < " + stamp("d.transaction_time") + visible + window + `
  GROUP BY d.id, d.precedent_ref, d.agent_id, p.agent_id
 )
 SELECT COUNT(*) FILTER (WHERE won=1 AND lost=0),
        COUNT(*) FILTER (WHERE won=0 AND lost=1),
        COUNT(*) FILTER (WHERE won=1 AND lost=1),
        COUNT(*) FILTER (WHERE other_author),
        COUNT(DISTINCT precedent_ref)
 FROM refs`
	return q, a.values
}

// Scan decodes the shared PostgreSQL and SQLite projection.
func (c *ReviewedCitations) Scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&c.Selected, &c.Overridden, &c.Mixed, &c.OtherAgent, &c.DistinctTargets)
}
