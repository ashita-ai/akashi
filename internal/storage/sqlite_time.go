package storage

import "time"

// ParseSQLiteTime reads our RFC3339 timestamps and SQLite's legacy datetime default.
// Missing or malformed timestamps have no known time.
func ParseSQLiteTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	t, _ := time.Parse("2006-01-02 15:04:05", s)
	return t
}

// SQLiteTime returns a sortable UTC expression for a trusted column name
// or numbered parameter. Match legacy SQLite seconds, RFC3339Nano, and
// fixed-width exports (.100000 == .1). Never trim zeros from whole seconds.
// Keep the project and Lite time indexes in sqlite/schema.sql in sync.
func SQLiteTime(column string) string {
	return "replace(substr(" + column + ",1,19),' ','T') || rtrim(rtrim(substr(" + column + ",20),'Z0'),'.')"
}

// SQLiteAssessmentOrder is SQLiteTime("a.created_at") with insertion
// order as the tiebreaker. Keep the assessment queries constant SQL.
const SQLiteAssessmentOrder = `replace(substr(a.created_at,1,19),' ','T') || rtrim(rtrim(substr(a.created_at,20),'Z0'),'.') DESC, a.rowid DESC`

// SQLiteDecisionOrder matches the local candidate and project indexes.
const SQLiteDecisionOrder = `replace(substr(d.valid_from,1,19),' ','T') || rtrim(rtrim(substr(d.valid_from,20),'Z0'),'.') DESC, d.id`
