package conflicts

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLiteScorer_FailureHandling(t *testing.T) {
	type conflict struct{ candidate, method string }
	org, src, bound, textOnly := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		setup string
		args  []any
		want  []conflict
	}{
		{
			name: "healthy control",
			want: []conflict{{"bound", "binding_v1"}, {"text", "text_claims"}},
		},
		{
			name:  "retired source skips both paths",
			setup: "UPDATE decisions SET valid_to=datetime('now') WHERE org_id=? AND id=?",
			args:  []any{org.String(), src.String()},
		},
		{
			name:  "unavailable revision chain stops both paths",
			setup: "DROP TABLE decision_supersedes",
		},
		{
			name: "malformed text candidate preserves binding evidence",
			// Scan the malformed UUID after the valid candidates. A failed
			// scan must discard even the valid part of the text result.
			setup: `INSERT INTO decisions (id,org_id,agent_id,decision_type,outcome,confidence,valid_from)
				VALUES ('invalid',?,'other','policy','Disable TLS.',0.9,'2000-01-01')`,
			args: []any{org.String()},
			want: []conflict{{"bound", "binding_v1"}},
		},
		{
			name:  "unavailable bindings allow text scoring",
			setup: "DROP TABLE decision_bindings",
			want:  []conflict{{"bound", "text_claims"}, {"text", "text_claims"}},
		},
		{
			name: "failed binding insert rolls back its group and allows other pairs",
			setup: `CREATE TRIGGER reject_binding BEFORE INSERT ON scored_conflicts
				WHEN NEW.scoring_method='binding_v1'
				BEGIN SELECT RAISE(ABORT, 'rejected binding'); END`,
			want: []conflict{{"text", "text_claims"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			insertTestDecision(t, db, src, org, "source", "policy", "Enable TLS.")
			insertTestDecision(t, db, bound, org, "bound", "policy", "Disable TLS.")
			insertTestDecision(t, db, textOnly, org, "text", "policy", "Disable TLS.")
			bindLiteSetting(t, db, org, src, "tls.enabled", "true")
			bindLiteSetting(t, db, org, bound, "tls.enabled", "false")
			if tc.setup != "" {
				_, err := db.Exec(tc.setup, tc.args...)
				require.NoError(t, err)
			}

			NewLiteScorer(db, slog.New(slog.DiscardHandler)).ScoreForDecision(t.Context(), src, org)

			rows, err := db.Query(`SELECT CASE WHEN agent_a='source' THEN agent_b ELSE agent_a END, scoring_method
				FROM scored_conflicts WHERE org_id=?`, org.String())
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			var got []conflict
			for rows.Next() {
				var c conflict
				require.NoError(t, rows.Scan(&c.candidate, &c.method))
				got = append(got, c)
			}
			require.NoError(t, rows.Err())
			require.ElementsMatch(t, tc.want, got)

			var groups int
			require.NoError(t, db.QueryRow("SELECT count(*) FROM conflict_groups WHERE org_id=?", org.String()).Scan(&groups))
			require.Equal(t, len(tc.want), groups, "one group per distinct agent pair")
		})
	}
}

func TestLiteAlertBatchKeepsIndependentPairs(t *testing.T) {
	db := openTestDB(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	org := uuid.New()
	scorer := NewLiteScorer(db, slog.New(slog.DiscardHandler))
	add := func(agent string) liteDecision {
		t.Helper()
		id := uuid.New()
		insertTestDecision(t, db, id, org, agent, "policy", "Review export policy")
		d, err := scorer.loadDecision(ctx, id, org)
		require.NoError(t, err)
		return d
	}
	src := add("source")
	good, bad, later := add("first"), add("ignored"), add("later")
	// Failure after a pair has been inserted must not leave an orphan.
	_, err := db.Exec(`CREATE TRIGGER skip_group BEFORE INSERT ON conflict_groups
        WHEN 'ignored' IN (NEW.agent_a,NEW.agent_b)
        BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	e := litePatternMatch("opposite instructions")
	matches := []liteMatch{{good, e}, {bad, e}, {later, e}, {good, e}}
	require.Error(t, scorer.persist(ctx, org, src, matches))
	var pairs, groups, joined int
	require.NoError(t, db.QueryRow(`SELECT
        (SELECT count(*) FROM scored_conflicts WHERE org_id=?1),
        (SELECT count(*) FROM conflict_groups WHERE org_id=?1),
        (SELECT count(*) FROM scored_conflicts sc JOIN conflict_groups cg ON cg.id=sc.group_id AND cg.org_id=sc.org_id WHERE sc.org_id=?1)`,
		org.String()).Scan(&pairs, &groups, &joined))
	require.Equal(t, []int{2, 2, 2}, []int{pairs, groups, joined})
}
