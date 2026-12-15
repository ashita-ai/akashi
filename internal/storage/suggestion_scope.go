package storage

// CitedReplacementSource is the detector whose proposals require one named
// project. Other detectors can legitimately compare linked projects.
const CitedReplacementSource = "detector:cited_replacement"

// SuggestionScopeSQL rechecks the current projects for decision_supersedes
// aliased as ds. Use before pagination and inside the confirmation write.
// A project correction leaves the proposal intact for audit and dismissal.
const SuggestionScopeSQL = `(ds.suggested_by <> '` + CitedReplacementSource + `' OR EXISTS (
	SELECT 1 FROM decisions newer
	JOIN decisions older ON older.org_id = newer.org_id AND older.id = ds.superseded_id
	WHERE newer.org_id = ds.org_id AND newer.id = ds.superseding_id
	  AND TRIM(newer.project) <> '' AND newer.project = older.project
))`
