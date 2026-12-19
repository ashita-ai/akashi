package conflicts

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These examples are regression fixtures, not estimates of production quality.
// Run both orientations through SQLite so candidate retrieval, deduplication
// and the short-claim gate are all part of the measured result.
func TestLiteSemanticRegression(t *testing.T) {
	cases := []struct {
		name, a, b string
		conflict   bool
	}{
		{"migration boundary", "Enable writes — until migration begins.", "Disable writes — once migration begins.", false},
		{"operating hours", "Enable checkout — while the store is open.", "Disable checkout — while the store is closed.", false},
		{"opposite schedules", "Enable billing exports - outside office hours.", "Disable billing exports - inside office hours.", false},
		{"disjoint days", "Enable retries — weekdays only.", "Disable retries — weekends only.", false},
		{"matching migration", "Enable writes — until migration begins.", "Disable writes — until migration begins.", true},
		{"matching schedule", "Enable billing exports - inside office hours.", "Disable billing exports - inside office hours.", true},
		{"matching days", "Enable retries — weekdays only.", "Disable retries — weekdays only.", true},
		{"separate rationales", "Enable checkout — improve sales.", "Disable checkout — reduce risk.", true},
		{"short toggle", "Enable TLS.", "Disable TLS.", true},
		{"long toggle", "Enable detailed request logging for all public API endpoints.", "Disable detailed request logging for all public API endpoints.", true},
		{"deny", "Allow public access to customer invoice exports.", "Deny public access to customer invoice exports.", true},
		{"modal", "Workers must accept unsigned webhook deliveries.", "Workers must never accept unsigned webhook deliveries.", true},
		{"contraction", "Use local disk for worker state.", "Don't use local disk for worker state.", true},
		{"short imperative", "Store passwords.", "Do not store passwords.", true},
		{"assignment", "Set the gateway request timeout to 10 seconds.", "Set the gateway request timeout to 20 seconds.", true},
		{"compact assignment", "MAX_ATTEMPTS=3", "MAX_ATTEMPTS=4", true},
		{"boolean assignment", "allow_guest=false", "allow_guest=true", true},
		{"duration", "Set the billing retry delay to 60s.", "Set the billing retry delay to 2 minutes.", true},
		{"nested contradiction", "Use Redis for caching. Enable TLS for all client connections.", "Disable TLS for all client connections. Move database backups to the encrypted remote storage service with daily retention.", true},
		{"long subject", "Use PostgreSQL for the primary database with read replicas and connection pooling for high availability", "Use MongoDB for the primary database with sharding and replica sets for horizontal scalability", true},

		{"mixed lengths", "Enable TLS. Deploy in two stages to preserve availability.", "Disable TLS. Keep the previous binary for rollback.", true},
		{"explicit modal negation", "Audit logging must be enabled.", "Audit logging must not be enabled.", true},
		{"opposing bounds", "Retain backups for at most 10 days.", "Retain backups for 30 days minimum.", true},
		{"upper bound", "Set the worker timeout to 61 minutes.", "Set the worker timeout to 1 hour maximum.", true},
		{"lower bound", "Set the worker timeout to 10 minutes.", "Set the worker timeout to at least 1 hour.", true},
		{"large integer", "REQUEST_LIMIT=9007199254740993", "REQUEST_LIMIT=9007199254740992", true},
		{"always and never", "Always redact account numbers.", "Never redact account numbers.", true},

		{"distinct conditions", "Enable invoice caching — only for paid accounts.", "Disable invoice caching — only for trial accounts.", false},
		{"compatible prohibitions", "Policy: Do not run migrations on deploy - prefer manual upgrades.", "Never run migrations on every deploy — prefer scheduled migrations.", false},
		{"double negative", "Enable TLS for all billing endpoints.", "Do not disable TLS for all billing endpoints.", false},
		{"compatible lower bounds", "Retain backups for 90 days minimum.", "Retain backups for at least 30 days.", false},
		{"touching bounds", "Retain backups for 2 days maximum.", "Retain backups for 48 hours minimum.", false},
		{"different scales", "Set the error budget to 1%.", "Set the error budget to 100.", false},
		{"decimal equality", "Set service timeout to 1.500 seconds.", "Set service timeout to 1500 milliseconds.", false},
		{"different limits", "Quota must be 20 per agent.", "Quota must be 10 per project.", false},
		{"same duration", "Set the gateway timeout to 1 minute.", "Set the gateway timeout to 60 seconds.", false},
		{"different timer", "Set the request timeout to 10 seconds.", "Set the retry delay to 10 seconds.", false},
		{"different settings", "Set the maximum worker count to 200.", "Set the maximum connection count to 300.", false},
		{"same prohibition", "Never log private tokens.", "Do not log private tokens.", false},
		{"same action", "Enable logging for API requests.", "Enable logging for API requests in production with sensitive data redacted.", false},
		{"environment prefix", "In production, enable guest authentication.", "In staging, disable guest authentication.", false},
		{"environment alias", "Enable request logging in prod.", "Disable request logging in staging.", false},
		{"explicitly separate objects", "Enable hourly backups for billing.", "Disable hourly backups for analytics.", false},
		{"shared sentence and new detail", "Use Redis for session storage.", "Use Redis for session storage. Use Redis for caching frequently accessed data.", false},
		{"shared sentence and unrelated", "Use Redis for session storage. Send email notifications to moderators.", "Use Redis for session storage. Publish weekly reports for operators.", false},
		{"repeated", "Disable anonymous access to exports.", "Disable anonymous access to exports.", false},
		{"short boilerplate", "LGTM", "Approved", false},
	}
	var tp, fp, tn, fn int
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				org, a, b := uuid.New(), uuid.New(), uuid.New()
				insertTestDecision(t, db, a, org, "a", "policy", tc.a)
				insertTestDecision(t, db, b, org, "b", "policy", tc.b)
				if reverse {
					a, b = b, a
				}
				scorer.ScoreForDecision(t.Context(), a, org)
				var n int
				require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&n))
				assert.Equal(t, tc.conflict, n > 0)
				scorer.ScoreForDecision(t.Context(), b, org)
				var repeated int
				require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&repeated))
				require.Equal(t, n, repeated)
				if !reverse {
					switch {
					case n == 1 && tc.conflict:
						tp++
					case n == 1:
						fp++
					case tc.conflict:
						fn++
					default:
						tn++
					}
				}
			}
		})
	}
	t.Logf("n=%d TP=%d FP=%d TN=%d FN=%d", len(cases), tp, fp, tn, fn)
}

func TestLiteRechecksMovedProjectBeforeWriting(t *testing.T) {
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.Default())
	org, one, two := uuid.New(), uuid.New(), uuid.New()
	insertTestDecisionWithProject(t, db, one, org, "a", "policy", "Enable TLS", "billing")
	insertTestDecisionWithProject(t, db, two, org, "b", "policy", "Disable TLS", "billing")
	a, err := scorer.loadDecision(t.Context(), one, org)
	require.NoError(t, err)
	b, err := scorer.loadDecision(t.Context(), two, org)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE decisions SET project=? WHERE org_id=? AND id=?", "analytics", org.String(), two.String())
	require.NoError(t, err)
	require.NoError(t, scorer.persist(t.Context(), org, a, []liteMatch{{b, liteEvidence{method: "text_claims", topic: 1, divergence: 1, explanation: "test"}}}))
	var pairs int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM scored_conflicts WHERE org_id=?", org.String()).Scan(&pairs))
	require.Zero(t, pairs)
	var groups int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM conflict_groups WHERE org_id=?", org.String()).Scan(&groups))
	require.Zero(t, groups)
}

func TestLiteRevisionChainHandlesMergedBranches(t *testing.T) {
	db := openTestDB(t)
	org, root := uuid.New(), uuid.New()
	insertTestDecision(t, db, root, org, "a", "policy", "Root")
	// Every level doubles the number of paths but adds only two decisions.
	previous := []uuid.UUID{root}
	const levels = 25
	for range levels {
		next := []uuid.UUID{uuid.New(), uuid.New()}
		for _, n := range next {
			insertTestDecision(t, db, n, org, "a", "policy", "Merged")
			for _, prev := range previous {
				insertSupersedesEdge(t, db, n, prev, org, "supersedes", false)
			}
		}
		previous = next
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	chain, err := queryRevisionChainIDs(ctx, db, root, org)
	require.NoError(t, err)
	require.Len(t, chain, 2*levels)
}
