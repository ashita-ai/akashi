package conflicts

import (
	"database/sql"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func bindLiteSetting(t *testing.T, db *sql.DB, org, id uuid.UUID, param, val string) {
	t.Helper()
	b := model.Binding{Parameter: param, Value: val}
	require.NoError(t, b.Canonicalize())
	_, err := db.Exec("INSERT INTO decision_bindings (org_id,decision_id,parameter,parameter_key,value,value_key) VALUES(?,?,?,?,?,?)", org.String(), id.String(), b.Parameter, b.ParameterKey, b.Value, b.ValueKey)
	require.NoError(t, err)
}

func TestLiteBindingScope(t *testing.T) {
	db := openTestDB(t)
	db.SetMaxOpenConns(1)
	org := uuid.New()
	add := func(o uuid.UUID, project, setting, value string) uuid.UUID {
		id := uuid.New()
		insertTestDecisionWithProject(t, db, id, o, "worker", "policy", "Done", project)
		bindLiteSetting(t, db, o, id, setting, value)
		return id
	}
	source := add(org, "checkout", "cacheTTL", "3 days")
	add(org, "checkout", "cache.ttl", "3-DAYS")
	add(org, "checkout", "archive.ttl", "2 days")
	add(org, "search", "cache.ttl", "7 days")
	add(uuid.New(), "checkout", "cache.ttl", "8 days")
	retired := add(org, "checkout", "cache.ttl", "6 days")
	_, err := db.Exec("UPDATE decisions SET valid_to=datetime('now') WHERE id=?", retired.String())
	require.NoError(t, err)
	linked := add(org, "checkout", "cache.ttl", "4 days")
	insertSupersedesEdge(t, db, source, linked, org, "supersedes", false)
	scorer := NewLiteScorer(db, slog.Default())
	scorer.ScoreForDecision(t.Context(), source, org)
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts").Scan(&n))
	require.Zero(t, n)
	target := add(org, "checkout", "Cache_TTL", "1 day")
	bindLiteSetting(t, db, org, target, "Cache.Mode", "shared")
	bindLiteSetting(t, db, org, source, "cache-mode", "private")
	scorer.ScoreForDecision(t.Context(), source, org)
	var method, explanation, kind, category string
	var similarity sql.NullFloat64
	require.NoError(t, db.QueryRow("SELECT scoring_method,explanation,conflict_kind,category,topic_similarity FROM scored_conflicts").Scan(&method, &explanation, &kind, &category, &similarity))
	require.Equal(t, "binding_v1", method)
	require.Equal(t, "self_contradiction", kind)
	require.Equal(t, "factual", category)
	require.False(t, similarity.Valid)
	require.Contains(t, explanation, source.String()+`): "private"`)
	require.Contains(t, explanation, target.String()+`): "shared"`)
	for _, s := range []string{"private", "shared", "3 days", "1 day"} {
		require.Contains(t, explanation, s)
	}
}

func TestLiteBindingsBeforeTextAndAcrossProjects(t *testing.T) {
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.Default())
	org := uuid.New()
	for i, project := range []string{"checkout", "search", "checkout", "search"} {
		a, b := uuid.New(), uuid.New()
		insertTestDecisionWithProject(t, db, a, org, "left", "policy", fmt.Sprintf("Enable option %d", i), project)
		insertTestDecisionWithProject(t, db, b, org, "right", "policy", fmt.Sprintf("Disable option %d", i), project)
		if i < 2 {
			bindLiteSetting(t, db, org, a, "options.active", "true")
			bindLiteSetting(t, db, org, b, "options.active", "false")
		}
		scorer.ScoreForDecision(t.Context(), a, org)
		scorer.ScoreForDecision(t.Context(), b, org)
	}
	var n, groups, bindings int
	require.NoError(t, db.QueryRow("SELECT count(*),count(DISTINCT group_id),SUM(scoring_method='binding_v1') FROM scored_conflicts").Scan(&n, &groups, &bindings))
	require.Equal(t, 4, n)
	require.Equal(t, 4, groups)
	require.Equal(t, 2, bindings)
	_, err := db.Exec("UPDATE scored_conflicts SET status='resolved' WHERE scoring_method='binding_v1'")
	require.NoError(t, err)
	var id string
	require.NoError(t, db.QueryRow("SELECT decision_a_id FROM scored_conflicts WHERE scoring_method='binding_v1' LIMIT 1").Scan(&id))
	scorer.ScoreForDecision(t.Context(), uuid.MustParse(id), org)
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE status='resolved'").Scan(&n))
	require.Equal(t, 2, n)
}

func TestLiteBindingsBoundDecisions(t *testing.T) {
	db := openTestDB(t)
	org, source := uuid.New(), uuid.New()
	insertTestDecision(t, db, source, org, "author", "policy", "OK")
	bindLiteSetting(t, db, org, source, "mode", "x")
	bindLiteSetting(t, db, org, source, "other", "A")
	for range 110 {
		id := uuid.New()
		insertTestDecision(t, db, id, org, "reviewer", "architecture", "Done")
		bindLiteSetting(t, db, org, id, "mode", "y")
		bindLiteSetting(t, db, org, id, "other", "B")
	}
	NewLiteScorer(db, slog.Default()).ScoreForDecision(t.Context(), source, org)
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE explanation LIKE '%mode%' AND explanation LIKE '%other%'").Scan(&n))
	require.Equal(t, 100, n)
}

func TestLiteBindingNumericPrefixes(t *testing.T) {
	db := openTestDB(t)
	org := uuid.New()
	scorer := NewLiteScorer(db, slog.Default())
	// All persisted value keys for each setting are identical. Keep the
	// original spellings when the conflict is surfaced in either direction.
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"-1", "1", true}, {".5", "5", true}, {"-.5", ".5", true}, {"-.5", "-5", true},
		{"-1s", "1s", true}, {"-1", "-1", false}, {"-.5", "-.5", false},
		{"-1 S", "-1-s", false}, {"3 DAYS", "3-days", false}, {".NET", "net", false},
	} {
		t.Run(tc.a+" vs "+tc.b, func(t *testing.T) {
			a, b := uuid.New(), uuid.New()
			param := uuid.NewString()
			for id, val := range map[uuid.UUID]string{a: tc.a, b: tc.b} {
				insertTestDecision(t, db, id, org, "agent", "config", "Done")
				bindLiteSetting(t, db, org, id, param, val)
			}
			for _, id := range []uuid.UUID{a, b} {
				d, err := scorer.loadDecision(t.Context(), id, org)
				require.NoError(t, err)
				matches, err := scorer.bindingMatches(t.Context(), org, d, nil)
				require.NoError(t, err)
				if !tc.want {
					require.Empty(t, matches)
					continue
				}
				require.Len(t, matches, 1)
				require.Len(t, matches[0].collisions, 1)
				got := matches[0].collisions[0]
				require.ElementsMatch(t, []string{tc.a, tc.b}, []string{got.Value, got.OtherValue})
			}
		})
	}
}

func TestLiteBindingOlderSignedDifference(t *testing.T) {
	db := openTestDB(t)
	org := uuid.New()
	add := func(value string) uuid.UUID {
		id := uuid.New()
		insertTestDecision(t, db, id, org, "agent", "config", "Done")
		bindLiteSetting(t, db, org, id, "offset", value)
		return id
	}
	older := add("1")
	_, err := db.Exec("UPDATE decisions SET valid_from='2000-01-01' WHERE id=?", older.String())
	require.NoError(t, err)
	for range 101 {
		add("-1")
	}
	NewLiteScorer(db, slog.Default()).ScoreForDecision(t.Context(), add("-1"), org)
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE scoring_method='binding_v1' AND ? IN (decision_a_id,decision_b_id)", older.String()).Scan(&count))
	require.Equal(t, 1, count)
}

// A new trace can commit after the binding read but before the current
// scorer finishes. Reveal a third record at that exact point without sleeps.
func TestLiteBindingPriorityAcrossInterleavedTraces(t *testing.T) {
	db := openTestDB(t)
	db.SetMaxOpenConns(1)
	scorer := NewLiteScorer(db, slog.Default())
	org, src, trigger, late := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	insertTestDecision(t, db, src, org, "local", "architecture", "Set backup.interval to 24h for backup1.")
	insertTestDecision(t, db, trigger, org, "local", "policy", "Schedule updates.")
	insertTestDecision(t, db, late, org, "local", "architecture", "Set backup.interval to 12h for backup1.")
	bindLiteSetting(t, db, org, src, "backup.interval", "24h")
	bindLiteSetting(t, db, org, late, "backup.interval", "12h")
	bindLiteSetting(t, db, org, src, "schedule.active", "yes")
	bindLiteSetting(t, db, org, trigger, "schedule.active", "no")
	_, err := db.Exec("UPDATE decisions SET valid_to = datetime('now') WHERE id = ?", late.String())
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TRIGGER reveal_late_trace AFTER INSERT ON scored_conflicts
		BEGIN UPDATE decisions SET valid_to = NULL WHERE valid_to IS NOT NULL; END`)
	require.NoError(t, err)
	scorer.ScoreForDecision(t.Context(), src, org)
	scorer.ScoreForDecision(t.Context(), late, org)
	var n, bound int
	require.NoError(t, db.QueryRow("SELECT COUNT(*),SUM(scoring_method='binding_v1') FROM scored_conflicts").Scan(&n, &bound))
	require.Equal(t, 2, n)
	require.Equal(t, 2, bound, "a wording-only alert cannot take the place of a binding collision")
}

// The 100-decision cap applies to actual mismatches. Recent entries for
// unrelated tickets can be different values without contradicting a rule.
func TestLiteBindingCapAfterExclusions(t *testing.T) {
	db := openTestDB(t)
	org := uuid.New()
	add := func(outcome, value string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		insertTestDecision(t, db, id, org, "author", "design", outcome)
		bindLiteSetting(t, db, org, id, "manual.section", value)
		return id
	}
	prior := add("CAT-123", "7")
	for n := range 102 {
		add(fmt.Sprintf("CAT-%d", 500+n), "8")
	}
	src := add("CAT-123", "9")
	scorer := NewLiteScorer(db, slog.Default())
	d, err := scorer.loadDecision(t.Context(), src, org)
	require.NoError(t, err)
	pairs, err := scorer.bindingMatches(t.Context(), org, d, nil)
	require.NoError(t, err)
	require.Len(t, pairs, 1)
	require.Equal(t, prior, pairs[0].decision.id)
	require.Len(t, pairs[0].collisions, 1)
	require.Equal(t, "manual.section", pairs[0].collisions[0].ParameterKey)
}

func TestLiteCandidateTimeOrderAndErasure(t *testing.T) {
	ctx := t.Context()
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.Default())
	org := uuid.New()
	add := func(value, when string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		insertTestDecision(t, db, id, org, "author", "design", "Done")
		bindLiteSetting(t, db, org, id, "export.limit", value)
		_, err := db.Exec("UPDATE decisions SET valid_from=?,transaction_time=? WHERE org_id=? AND id=?", when, when, org.String(), id.String())
		require.NoError(t, err)
		return id
	}
	const start = "2025-01-01T00:00:00"
	for range 100 {
		add("4", start+"Z")
	}
	newer := add("6", start+".000000001Z")
	erased := add("3", "2025-01-02 01:02:03")
	src := add("1", "2025-01-03 01:02:03")
	d, err := scorer.loadDecision(ctx, src, org)
	require.NoError(t, err)
	assert.Equal(t, 2025, d.transactionTime.Year())
	gone, err := scorer.loadDecision(ctx, erased, org)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE decisions SET outcome=? WHERE org_id=? AND id=?", model.ErasedSentinel, org.String(), erased.String())
	require.NoError(t, err)
	rows, err := scorer.loadCandidates(ctx, org, d, nil)
	require.NoError(t, err)
	require.Len(t, rows, liteRecentLimit)
	assert.Equal(t, newer, rows[0].id)
	pairs, err := scorer.bindingMatches(ctx, org, d, nil)
	require.NoError(t, err)
	require.Len(t, pairs, 100)
	var found bool
	for _, pair := range pairs {
		assert.NotEqual(t, erased, pair.decision.id)
		found = found || pair.decision.id == newer
	}
	assert.True(t, found, "newest visible disagreement omitted")
	// An erasure between retrieval and insert must prevent a new alert.
	require.NoError(t, scorer.persist(ctx, org, d, []liteMatch{{gone, liteEvidence{method: "binding_v1"}}}))
	scorer.ScoreForDecision(ctx, erased, org)
	var total int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&total))
	assert.Zero(t, total)
}
