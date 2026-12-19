package conflicts

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	sqlitestorage "github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestLiteRetrievalFiltersRevisionChainBeforeLimit(t *testing.T) {
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.Default())
	org, source, target := uuid.New(), uuid.New(), uuid.New()
	// Only the ordinary window recognizes this pair. The older exact
	// lookup cannot mask a revision taking up a slot before filtering.
	insertTestDecision(t, db, target, org, "a", "policy", mongoProjectOutcome)
	insertTestDecision(t, db, source, org, "b", "policy", pgProjectOutcome)
	for range liteRecentLimit {
		id := uuid.New()
		insertTestDecision(t, db, id, org, "a", "policy", mongoProjectOutcome)
		insertSupersedesEdge(t, db, source, id, org, "supersedes", false)
	}
	scorer.ScoreForDecision(t.Context(), source, org)
	var a, b string
	require.NoError(t, db.QueryRow("SELECT decision_a_id,decision_b_id FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&a, &b))
	assert.ElementsMatch(t, []string{source.String(), target.String()}, []string{a, b})
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&n))
	require.Equal(t, 1, n)
}

func TestLiteRetrievalBeyondRecentWindow(t *testing.T) {
	cases := []struct {
		name, source, older string
		want                bool
	}{
		{"attributed toggle", "Enable TLS.\n\nSigned-off-by: Sam <sam@example.org>", "Disable TLS.\r\nCo-authored-by: Lee <lee@example.org>", true},
		{"toggle", "Enable invoice watermarking.", "Disable invoice watermarking.", true},
		{"opposing toggles", "Release agents must enable branch protection.", "Release agents must disable branch protection.", true},
		{"other actor", "Guests must disable comments.", "Members must enable comments.", false},
		{"no change", "Agents must not disable rollups.", "Agents must not enable rollups.", false},
		{"setting", "MAIL_QUOTA=15", "MAIL_QUOTA=12", true},
		{"signed threshold", "drift >= -.5s", "drift < -500ms", true},
		{"equivalent offset", "drift = -.25s", "drift = -250ms", false},
		{"duration", "Set the spool timeout to 1 minute.", "Set the spool timeout to 61 seconds.", true},
		{"modal", "Jobs must export summaries.", "Jobs must not export summaries.", true},
		{"negated", "Do not collect addresses.", "Collect addresses.", true},
		{"positive", "Collect addresses.", "Don't collect addresses.", true},
		{"same value", "Spool timeout must be 1 minute.", "Spool timeout must be 60 seconds.", false},
		{"different target", "Enable invoice watermarking for guests.", "Disable invoice watermarking for registered users.", false},
		{"ambiguous qualifier", "Enable EDI receipt exports.", "Disable EDI receipt exports — only on staging.", false},
		{"fuzzy only", pgProjectOutcome, mongoProjectOutcome, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			db, err := sqlitestorage.New(ctx, ":memory:", logger)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close(ctx) })
			require.NoError(t, db.EnsureDefaultOrg(ctx))
			org := uuid.Nil
			run := uuid.NewString()
			tx, err := db.RawDB().BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			_, err = tx.Exec("INSERT INTO agent_runs (id,org_id,agent_id,started_at) VALUES (?,?,'a',datetime('now'))", run, org.String())
			require.NoError(t, err)
			n := 0
			insert := func(outcome, typ string, project any, orgID uuid.UUID, retired bool) uuid.UUID {
				t.Helper()
				id := uuid.New()
				n++
				timestamp := time.Date(2026, 12, 12, 0, 0, n, 0, time.UTC).Format(time.RFC3339Nano)
				var end any
				if retired {
					end = "2026-12-13T00:00:00Z"
				}
				_, err := tx.Exec(`INSERT INTO decisions(id,run_id,org_id,agent_id,decision_type,project,outcome,confidence,valid_from,valid_to)
                    VALUES(?,?,?,'a',?,?,?,.9,?,?)`, id.String(), run, orgID.String(), typ, project, outcome, timestamp, end)
				require.NoError(t, err)
				return id
			}
			var scope, other any = "orders", nil
			if tc.name == "setting" {
				scope, other = other, scope
			}
			target := insert(tc.older, "policy", scope, org, false)
			// Even an exact textual match outside this scope cannot be admitted.
			insert(tc.older, "review", scope, org, false)
			flood := 1
			if tc.name == "toggle" {
				flood = liteRecentLimit + liteOlderLimit + 1
			}
			for range flood {
				insert(tc.older, "policy", other, org, false)
				insert(tc.older, "policy", scope, uuid.New(), false)
			}
			insert(tc.older, "policy", scope, org, true)
			revision := insert(tc.older, "policy", scope, org, false)
			for i := 0; i < liteRecentLimit+15; i++ {
				text := fmt.Sprintf("Configure nightly export archive %d.", i)
				if tc.name == "toggle" {
					text = tc.source
				}
				insert(text, "policy", scope, org, false)
			}
			src := insert(tc.source, "policy", scope, org, false)
			_, err = tx.Exec(`INSERT INTO decision_supersedes(superseding_id,superseded_id,org_id,relationship,is_primary)
                    VALUES(?,?,?,'supersedes',false)`, src.String(), revision.String(), org.String())
			require.NoError(t, err)
			require.NoError(t, tx.Commit())

			scorer := NewLiteScorer(db.RawDB(), logger)
			for range 2 {
				scorer.ScoreForDecision(ctx, src, org)
			}
			var count int
			require.NoError(t, db.RawDB().QueryRow("SELECT count(*) FROM scored_conflicts").Scan(&count))
			if !tc.want {
				require.Zero(t, count)
				return
			}
			require.Equal(t, 1, count)
			var a, b string
			require.NoError(t, db.RawDB().QueryRow("SELECT decision_a_id,decision_b_id FROM scored_conflicts").Scan(&a, &b))
			assert.ElementsMatch(t, []string{src.String(), target.String()}, []string{a, b})
		})
	}
}

func TestLiteRetrievalCapsWork(t *testing.T) {
	for _, n := range []int{liteRecentLimit + liteOlderLimit - 1, liteRecentLimit + liteOlderLimit} {
		db := openTestDB(t)
		scorer := NewLiteScorer(db, slog.Default())
		org, src, target := uuid.New(), uuid.New(), uuid.New()
		insertTestDecision(t, db, target, org, "a", "policy", "Disable TLS.")
		for range n {
			insertTestDecision(t, db, uuid.New(), org, "a", "policy", "Use a different policy.")
		}
		insertTestDecision(t, db, src, org, "b", "policy", "Enable TLS.")
		source, err := scorer.loadDecision(t.Context(), src, org)
		require.NoError(t, err)
		rows, err := scorer.loadCandidates(t.Context(), org, source, nil)
		require.NoError(t, err)
		if n == liteRecentLimit+liteOlderLimit {
			require.Len(t, rows, liteRecentLimit)
		} else {
			require.Len(t, rows, liteRecentLimit+1)
			require.Equal(t, target, rows[liteRecentLimit].id)
		}
	}
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.Default())
	org, src := uuid.New(), uuid.New()
	for range liteRecentLimit + liteOlderLimit {
		insertTestDecision(t, db, uuid.New(), org, "a", "policy", "Disable TLS.")
	}
	insertTestDecision(t, db, src, org, "b", "policy", "Enable TLS.")
	source, err := scorer.loadDecision(t.Context(), src, org)
	require.NoError(t, err)
	rows, err := scorer.loadCandidates(t.Context(), org, source, nil)
	require.NoError(t, err)
	require.Len(t, rows, liteRecentLimit+liteExtraLimit)
	source.outcome = strings.Repeat("é", liteInstructionBytes/2+1)
	rows, err = scorer.loadCandidates(t.Context(), org, source, nil)
	require.NoError(t, err)
	require.Len(t, rows, liteRecentLimit)
}

func TestLiteAttributionKeepsBindingAndOriginalEvidence(t *testing.T) {
	db := openTestDB(t)
	org, a, b := uuid.New(), uuid.New(), uuid.New()
	const one = "Co-Authored-By: Example Service Worker <alice@example.org>"
	const two = "Co-Authored-By: Example Service Worker <bob@example.org>"
	insertTestDecision(t, db, a, org, "left", "policy", one)
	insertTestDecision(t, db, b, org, "right", "policy", two)
	scorer := NewLiteScorer(db, slog.Default())
	require.NoError(t, scorer.ScoreLocal(t.Context(), a, org))
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&count))
	require.Zero(t, count)
	bindLiteSetting(t, db, org, a, "options.active", "true")
	bindLiteSetting(t, db, org, b, "options.active", "false")
	require.NoError(t, scorer.ScoreLocal(t.Context(), b, org))
	var x, y, method string
	require.NoError(t, db.QueryRow("SELECT outcome_a,outcome_b,scoring_method FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&x, &y, &method))
	assert.Equal(t, "binding_v1", method)
	assert.ElementsMatch(t, []string{one, two}, []string{x, y})
}

func TestLiteComparisonText(t *testing.T) {
	const byline = "Co-authored-by: Sam <sam@example.org>"
	for raw, want := range map[string]string{
		byline: "",
		"Enable TLS.\r\n\r\n" + byline + "\nSigned-off-by: Lee <lee@example.org>\n": "Enable TLS.",
		"Require " + byline:              "Require " + byline,
		byline + "\nEnable TLS.":         byline + "\nEnable TLS.",
		"Reviewed-by: enable TLS":        "Reviewed-by: enable TLS",
		"Signed-off-by: team <required>": "Signed-off-by: team <required>",
	} {
		assert.Equal(t, want, model.WithoutGitTrailers(raw))
	}
}
