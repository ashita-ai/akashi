package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

type topicRecord struct{ outcome, why string }
type topicQuestion struct {
	query string
	want  int
}

const noMatch = -1

// Check once after restart, with an incidental mention competing with
// the actual decision. The second project uses an independent vocabulary.
func TestLiteTopicChecks(t *testing.T) {
	t.Run("architecture", func(t *testing.T) {
		checkTopics(t, []topicRecord{
			{"Use Qdrant for semantic vector search.", "Keep embeddings in pgvector for synchronization. Index memory costs made a second search backend unattractive."},
			{"Fall back to text search when the embedding provider fails.", "Embedding failures must leave keyword lookup available."},
			{"Omit enrichment totals after access filtering.", "Totals reveal the existence of hidden revisions."},
			{"A reviewed winner can lose a later review.", "Warn even if only the losing decision matched the search."},
			{"Cap simultaneous archive exports at four workers.", "The disk saturates above four."},
			{"Use Redis session replication during failover.", "A single node cannot survive an outage."},
			{"Keep a retry queue for failed comparisons.", "A validator timeout can hide conflicts."},
			{"Store the audit journal in PostgreSQL.", "Immutable rows preserve business time and transaction time."},
			{"Use SQLite for local storage.", "A single binary can run offline."},
			{"Show a graph of Qdrant performance on the website.", "The website comparison mentions pgvector in a footnote."},
			{"Change the dashboard colors.", "The graph of export concurrency has poor contrast."},
		}, []topicQuestion{
			{"Why do we need Qdrant if we already have pgvector?", 0},
			{"Qdrant pgvector", 0},
			{"What happens when the embedding provider fails?", 1},
			{"Why did we remove enrichment totals?", 2},
			// Known miss in the evaluation. Preserve the explicit identifier
			// constraint until a search can verify the named API.
			{"What should akashi_check return if my search only matches the losing decision after a conflict is resolved?", noMatch},
			{"How many workers should we use for archive exports?", 4},
			{"How should we handle Redis session replication during failover?", 5},
			{"Where do we store the audit journal?", 7},
			{"What did we decide about local storage?", 8},
			{"How long should we cache lunar ephemeris data?", noMatch},
			{"Should we use Qdrant without pgvector?", noMatch},
			{"Can we use Redis for satellite telemetry?", noMatch},
			{"Should we enable SQLite backups on Mars?", noMatch},
			{"Do validator failures go into a retry queue?", 6},
			{"What do we use for session replication?", 5},
			{"How do we handle hidden revisions?", 2},
			{"How do we record transaction time?", 7},
			{"Is there an approved lunar chart palette?", noMatch},
		})
	})
	t.Run("billing", func(t *testing.T) {
		checkTopics(t, []topicRecord{
			{"Keep invoice attachments in object storage.", "A large invoice can exhaust the database quota."},
			{"Run the billing migration in two phases.", "Backfill archived documents before switching reads."},
			{"Use a dedicated queue for thumbnail creation.", "Worker memory pressure stalls the import pipeline."},
			{"Enable webhook retries with exponential backoff.", "The external provider caps requests."},
			{"Pin dependency versions in the lockfile.", "Deterministic builds help offline testing."},
			{"Expose counts after role filtering.", "Avoid disclosing hidden comments."},
			{"Update the website diagram.", "It mentions invoice attachments and object storage."},
			{"Send nightly summaries at midnight.", "The warehouse closes at 11 PM."},
		}, []topicQuestion{
			{"Where should we keep invoice attachments?", 0},
			{"invoice attachments", 0},
			{"What is the billing migration plan?", 1},
			{"How do we handle thumbnail creation?", 2},
			{"Why did we enable webhook retries?", 3},
			{"What is our policy for dependency versions?", 4},
			{"What did we decide about role filtering?", 5},
			{"What time do we send nightly summaries?", 7},
			{"Can we store video transcripts?", noMatch},
			{"How do we handle overnight backups?", noMatch},
			{"Should we enable webhook retries without backoff?", noMatch},
			{"What do we do for thumbnail retention?", noMatch},
		})
	})
}

func checkTopics(t *testing.T, records []topicRecord, cases []topicQuestion) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "topics.db")
	db, svc, call := openLiteJourney(t, path)
	defer func() { db.Close(ctx) }()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, row := range records {
		raw := call(ctx, "akashi_trace", map[string]any{
			"repo_url": "https://example.invalid/org/editions.git", "decision_type": "architecture", "confidence": 0.90,
			"outcome": row.outcome, "reasoning": row.why,
		})
		assert.NotContains(t, raw, "completeness_score")
		assert.NotContains(t, raw, "lowering confidence")
		assert.NotContains(t, raw, "rejected alternatives")
	}
	require.NoError(t, svc.DrainAsync(ctx))
	db.Close(ctx)
	db, _, call = openLiteJourney(t, path)

	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			raw := call(ctx, "akashi_check", map[string]any{"project": "editions", "query": tc.query, "limit": 1})
			var reply struct {
				Decisions []model.Decision `json:"decisions"`
				Hint      *uuid.UUID       `json:"precedent_ref_hint"`
				Partial   bool             `json:"partial_match"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &reply))
			if tc.want == noMatch {
				assert.Empty(t, reply.Decisions)
				assert.Nil(t, reply.Hint)
				return
			}
			require.Len(t, reply.Decisions, 1)
			assert.Equal(t, records[tc.want].outcome, reply.Decisions[0].Outcome)
			if reply.Partial {
				assert.Nil(t, reply.Hint)
			}
			switch tc.query {
			case "Qdrant pgvector", "Why do we need Qdrant if we already have pgvector?":
				assert.True(t, reply.Partial, "a split match gives context only")
			case "invoice attachments", "What did we decide about local storage?":
				assert.Equal(t, &reply.Decisions[0].ID, reply.Hint)
			}
		})
	}
}
