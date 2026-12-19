package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// ResolutionScope limits reviewed history before pagination. Nil ID lists
// are unrestricted. Empty non-nil lists select nothing.
type ResolutionScope struct {
	DecisionType string
	Project      string
	AgentID      string
	DecisionIDs  []uuid.UUID
	Granted      map[string]bool
}

// Agents returns only allowed owners, preserving an empty allowlist.
func (s ResolutionScope) Agents() []string { return grantedAgentIDs(s.Granted) }

// ConflictGroupQuery keeps the page, total, representative and expanded rows
// on the same set of members across PostgreSQL and SQLite. A group can span
// several projects. Every member predicate must match the same pair.
type ConflictGroupQuery struct {
	OrgID   uuid.UUID
	Filters ConflictGroupFilters
	SQLite  bool
}

type groupArgs struct {
	sqlite bool
	values []any
}

func (a *groupArgs) bind(v any) string {
	a.values = append(a.values, v)
	if a.sqlite {
		return fmt.Sprintf("?%d", len(a.values))
	}
	return fmt.Sprintf("$%d", len(a.values))
}

func (q ConflictGroupQuery) args() *groupArgs {
	if q.SQLite {
		return &groupArgs{sqlite: true, values: []any{q.OrgID.String()}}
	}
	return &groupArgs{values: []any{q.OrgID}}
}

// grantScope checks both the group and the individual pair. A malformed
// member must never surface evidence about a third agent.
func (q ConflictGroupQuery) grantScope(a *groupArgs, alias string) string {
	if q.Filters.Granted == nil {
		return ""
	}
	agents := grantedAgentIDs(q.Filters.Granted)
	if len(agents) == 0 {
		return " AND FALSE"
	}
	var predicate string
	if q.SQLite {
		data, _ := json.Marshal(agents)
		predicate = " IN (SELECT value FROM json_each(" + a.bind(string(data)) + "))"
	} else {
		predicate = " = ANY(" + a.bind(agents) + "::text[])"
	}
	return " AND " + alias + ".agent_a" + predicate + " AND " + alias + ".agent_b" + predicate
}

func (q ConflictGroupQuery) memberScope(a *groupArgs) string {
	f := q.Filters
	clause := q.grantScope(a, "sc")
	if f.Granted != nil {
		// Old pairs may have had the names sorted independently from the
		// IDs. Verify both source owners before returning their evidence.
		clause += ` AND EXISTS (
			SELECT 1 FROM decisions source_a
			JOIN decisions source_b ON source_b.org_id = source_a.org_id AND source_b.id = sc.decision_b_id
			WHERE source_a.org_id = sc.org_id AND source_a.id = sc.decision_a_id
			  AND source_a.agent_id IN (sc.agent_a, sc.agent_b)
			  AND source_b.agent_id IN (sc.agent_a, sc.agent_b)
		)`
	}
	// A binding can span decision types. The group's type records only
	// one side, so filter the actual pair for both totals and evidence.
	if f.DecisionType != nil {
		kind := a.bind(*f.DecisionType)
		clause += " AND (LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM(" + kind + ")) OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM(" + kind + ")))"
	}
	if f.Project != nil {
		p := a.bind(*f.Project)
		clause += " AND (sc.project_a = " + p + " OR sc.project_b = " + p + ")"
	}
	if f.Severity != nil {
		clause += " AND sc.severity = " + a.bind(*f.Severity)
	}
	if f.Category != nil {
		clause += " AND sc.category = " + a.bind(*f.Category)
	}
	return clause
}

// SQLite stores UTC timestamps with either a space or a T separator
// and optional fractional seconds. datetime() would discard the fraction.
func (q ConflictGroupQuery) timestamp(column string) string {
	if q.SQLite {
		return SQLiteTime(column)
	}
	return column
}

// scope is shared by count and list. Keep groups without members visible
// when no member or lifecycle filter is applied.
func (q ConflictGroupQuery) scope(a *groupArgs) string {
	f := q.Filters
	s := " FROM conflict_groups cg LEFT JOIN scored_conflicts sc ON sc.group_id = cg.id AND sc.org_id = cg.org_id WHERE cg.org_id = "
	if q.SQLite {
		s += "?1"
	} else {
		s += "$1"
	}
	s += q.grantScope(a, "cg")
	if f.AgentID != nil {
		p := a.bind(*f.AgentID)
		s += " AND (cg.agent_a = " + p + " OR cg.agent_b = " + p + ")"
	}
	if f.ConflictKind != nil {
		s += " AND cg.conflict_kind = " + a.bind(*f.ConflictKind)
	}
	s += q.memberScope(a)
	if f.DetectedSince != nil {
		var since any = *f.DetectedSince
		if q.SQLite {
			since = f.DetectedSince.UTC().Format(time.RFC3339Nano)
		}
		s += " AND " + q.timestamp("cg.last_detected_at") + " >= " + q.timestamp(a.bind(since))
	}
	s += " GROUP BY cg.id"
	if f.Status != nil {
		switch *f.Status {
		case "resolved":
			s += " HAVING COUNT(sc.id) > 0 AND COUNT(*) FILTER (WHERE sc.status = 'open') = 0"
		case "false_positive":
			s += " HAVING COUNT(*) FILTER (WHERE sc.status = 'open') = 0 AND COUNT(*) FILTER (WHERE sc.status = 'false_positive') > 0"
		default:
			s += " HAVING COUNT(*) FILTER (WHERE sc.status = " + a.bind(*f.Status) + ") > 0"
		}
	}
	return s
}

func (q ConflictGroupQuery) Count() (string, []any) {
	a := q.args()
	s := "SELECT COUNT(*) FROM (SELECT cg.id" + q.scope(a) + ") AS groups"
	return s, a.values
}

func (q ConflictGroupQuery) Page(limit, offset int) (string, []any) {
	a := q.args()
	s := `SELECT cg.id, cg.org_id, cg.agent_a, cg.agent_b, cg.conflict_kind, cg.decision_type,
		cg.first_detected_at, cg.last_detected_at, COUNT(sc.id), COUNT(*) FILTER (WHERE sc.status = 'open')`
	if !q.SQLite {
		s += ", cg.times_reopened"
	}
	s += q.scope(a)
	s += " ORDER BY " + q.timestamp("cg.last_detected_at") + " DESC, cg.id LIMIT " + a.bind(limit) + " OFFSET " + a.bind(offset)
	return s, a.values
}

// Members returns a join for the existing conflict scanner. Rank only the
// groups on this page and fetch one closed representative or all open rows.
// SQLite binds group IDs as a JSON array, PostgreSQL as a UUID array.
func (q ConflictGroupQuery) Members(ids any) (string, []any) {
	a := q.args()
	batch := a.bind(ids)
	org, page := "$1", "sc.group_id = ANY("+batch+")"
	if q.SQLite {
		org, page = "?1", "sc.group_id IN (SELECT value FROM json_each("+batch+"))"
	}
	priority := "sc.status = 'open'"
	if q.Filters.Status != nil && *q.Filters.Status == "false_positive" {
		priority = "sc.status = 'false_positive'"
	}
	replacement := postgresReplacementJoin
	if q.SQLite {
		replacement = CurrentReplacementJoin
	}
	if q.Filters.Granted != nil {
		replacement += " AND replacement.agent_id" + a.oneOf(grantedAgentIDs(q.Filters.Granted))
	}
	s := replacement + `
		JOIN (
			SELECT sc.org_id, sc.id, row_number() OVER (
				PARTITION BY sc.group_id
				ORDER BY (` + priority + `) DESC, sc.significance DESC NULLS LAST, ` + q.timestamp("sc.detected_at") + ` DESC, sc.id
			) AS pos
			FROM scored_conflicts sc
			WHERE sc.org_id = ` + org + " AND " + page + q.memberScope(a) + `
		) ranked ON ranked.org_id = sc.org_id AND ranked.id = sc.id
		WHERE sc.status = 'open' OR ranked.pos = 1
		ORDER BY sc.group_id, ranked.pos`
	return s, a.values
}

func (q ConflictGroupQuery) Attach(groups []model.ConflictGroup, members []model.DecisionConflict) {
	byID := make(map[uuid.UUID]*model.ConflictGroup, len(groups))
	for i := range groups {
		byID[groups[i].ID] = &groups[i]
	}
	for i := range members {
		m := &members[i]
		if m.GroupID == nil {
			continue
		}
		g := byID[*m.GroupID]
		if g == nil || g.OrgID != q.OrgID || m.OrgID != q.OrgID {
			continue
		}
		if g.Representative == nil {
			g.Representative = m
			// A cached group topic can outlive an erasure or come from a
			// project the reader cannot see. Use only the selected pair.
			g.GroupTopic = m.DisputedQuestion
			if !q.SQLite && (g.GroupTopic == nil || *g.GroupTopic == "") {
				for _, outcome := range []string{m.OutcomeA, m.OutcomeB} {
					if outcome != "" && outcome != ErasedSentinel {
						label := TruncateOutcome(outcome, 120)
						g.GroupTopic = &label
						break
					}
				}
			}
		}
		if m.Status == "open" {
			g.OpenConflicts = append(g.OpenConflicts, *m)
		}
	}
}

// oneOf binds a UUID or string slice once, even when testing both sides.
func (a *groupArgs) oneOf(values any) string {
	if a.sqlite {
		data, _ := json.Marshal(values)
		return " IN (SELECT value FROM json_each(" + a.bind(string(data)) + "))"
	}
	return " = ANY(" + a.bind(values) + ")"
}

// PairWhere scopes individual conflicts before counting or pagination.
// Use the same member predicates as the group list, including both actual
// decision owners. Matching either endpoint selects a pair exactly once.
func (f ConflictFilters) PairWhere(orgID uuid.UUID, sqlite bool) (string, []any) {
	q := ConflictGroupQuery{OrgID: orgID, SQLite: sqlite, Filters: ConflictGroupFilters{
		Granted: f.Granted, DecisionType: f.DecisionType, Project: f.Project,
		Severity: f.Severity, Category: f.Category,
	}}
	a := q.args()
	// SQLite otherwise favors scanning the whole org and status index
	// over the selective indexes on each decision in a check.
	broad := func(expr string) string {
		if sqlite && (f.DecisionID != nil || f.DecisionIDs != nil) {
			return "likely(" + expr + ")"
		}
		return expr
	}
	org := "$1"
	if sqlite {
		org = "?1"
	}
	s := " WHERE " + broad("sc.org_id = "+org) + q.memberScope(a)
	if f.AgentID != nil {
		p := a.bind(*f.AgentID)
		s += " AND (sc.agent_a = " + p + " OR sc.agent_b = " + p + ")"
	}
	if f.ConflictKind != nil {
		s += " AND sc.conflict_kind = " + a.bind(*f.ConflictKind)
	}
	switch {
	case len(f.StatusIn) == 1:
		s += " AND " + broad("sc.status = "+a.bind(f.StatusIn[0]))
	case len(f.StatusIn) > 1:
		s += " AND " + broad("sc.status"+a.oneOf(f.StatusIn))
	case f.Status != nil:
		s += " AND " + broad("sc.status = "+a.bind(*f.Status))
	}
	if f.DecisionID != nil {
		p := a.bind(*f.DecisionID)
		s += " AND (sc.decision_a_id = " + p + " OR sc.decision_b_id = " + p + ")"
	}
	if f.DecisionIDs != nil {
		p := a.oneOf(f.DecisionIDs)
		s += " AND (sc.decision_a_id" + p + " OR sc.decision_b_id" + p + ")"
	}
	if f.GroupID != nil {
		s += " AND sc.group_id = " + a.bind(*f.GroupID)
	}
	return s, a.values
}
