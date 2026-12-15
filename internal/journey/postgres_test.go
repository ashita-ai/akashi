//go:build !lite && integration

package journey

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/trace"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/testutil"
	"github.com/ashita-ai/akashi/internal/testutil/containers"
	"github.com/ashita-ai/akashi/migrations"
)

// Keep topics disjoint in the index but map the same opposing outcomes to
// identical vectors in both rounds, exercising actual precedent retrieval.
type journeyVectors struct{}

func (journeyVectors) Dimensions() int { return 1024 }
func (journeyVectors) Embed(_ context.Context, text string) (pgvector.Vector, error) {
	v := make([]float32, 1024)
	switch {
	case strings.HasPrefix(text, "policy:"):
		v[0] = 1
	case strings.HasPrefix(text, "architecture:"):
		v[1] = 1
	case strings.Contains(text, "must not"):
		v[2] = 1
	default:
		v[3] = 1
	}
	return pgvector.NewVector(v), nil
}
func (e journeyVectors) EmbedBatch(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	out := make([]pgvector.Vector, len(texts))
	for i, text := range texts {
		v, err := e.Embed(ctx, text)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

type journeyValidator struct{ calls atomic.Int32 }

func (v *journeyValidator) Validate(_ context.Context, in conflicts.ValidateInput) (conflicts.ValidationResult, error) {
	v.calls.Add(1)
	if in.TypeA != in.TypeB || strings.Contains(in.OutcomeA, "must not") == strings.Contains(in.OutcomeB, "must not") {
		return conflicts.ValidationResult{Relationship: "complementary"}, nil
	}
	return conflicts.ValidationResult{Relationship: "contradiction", SharedQuestion: "Should workers log request bodies?", Explanation: "One mandates logging and the other forbids it.", Category: "factual", Severity: "high"}, nil
}

func TestPostgresConflictJourney(t *testing.T) {
	ctx := t.Context()
	logger := testutil.TestLogger()
	pg := testutil.MustStartTimescaleDB()
	defer pg.Terminate()
	db, err := storage.New(ctx, pg.DSN, pg.DSN, logger, storage.PoolOptions{})
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.RunMigrations(ctx, migrations.FS))
	container, err := containers.Start(ctx, testcontainers.ContainerRequest{
		Image: "qdrant/qdrant:v1.16.2", ExposedPorts: []string{"6334/tcp"},
		WaitingFor: wait.ForListeningPort("6334/tcp"),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, container.Terminate(ctx)) }()
	endpoint, err := container.PortEndpoint(ctx, "6334/tcp", "http")
	require.NoError(t, err)
	idx, err := search.NewQdrantIndex(search.QdrantConfig{URL: endpoint, Collection: "journey", Dims: 1024}, logger)
	require.NoError(t, err)
	defer func() { require.NoError(t, idx.Close()) }()
	require.NoError(t, idx.EnsureCollection(ctx))
	outbox := search.NewOutboxWorker(db.Pool(), idx, logger, 50*time.Millisecond, 100)
	outbox.Start(ctx)
	defer outbox.Drain(ctx)
	validator := new(journeyValidator)
	scorer := conflicts.NewScorer(db, logger, 0.3, validator, 1, 0).WithCandidateFinder(idx)
	svc := decisions.New(db, journeyVectors{}, idx, logger, scorer)
	buf := trace.NewBuffer(db, logger, 100, 50*time.Millisecond, nil)
	buf.Start(ctx)
	defer func() { require.NoError(t, buf.Drain(ctx)) }()
	jwt, err := auth.NewJWTManager("", "", time.Hour)
	require.NoError(t, err)
	broker := server.NewBroker(db, logger)
	// Register before starting the producer, even on a loaded CI worker.
	require.NoError(t, db.Listen(ctx, storage.ChannelConflicts))
	brokerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); broker.Start(brokerCtx) }()
	defer func() { stop(); <-done }()
	srv := server.New(server.ServerConfig{
		Broker: broker,
		DB:     db, JWTMgr: jwt, DecisionSvc: svc, Buffer: buf, Logger: logger, Searcher: idx,
		MaxRequestBodyBytes: 1 << 20, ConflictValidator: validator,
	})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	admin, err := db.CreateAgent(ctx, model.Agent{OrgID: org, AgentID: "reviewer", Name: "Reviewer", Role: model.RoleAdmin})
	require.NoError(t, err)
	token, _, err := jwt.IssueToken(admin)
	require.NoError(t, err)
	call := func(ctx context.Context, method, path string, input any) []byte {
		t.Helper()
		body, err := json.Marshal(input)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, method, httpSrv.URL+path, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpSrv.Client().Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.StatusCode, string(raw))
		return raw
	}
	client := journeyClient{
		trace: func(ctx context.Context, agent, scope string, decision model.TraceDecision) uuid.UUID {
			raw := call(ctx, "POST", "/v1/trace", model.TraceRequest{
				AgentID: agent, Decision: decision,
				Context: map[string]any{"project": "workspace-" + scope, "repo_url": "https://example.com/team/" + scope + ".git"},
			})
			var resp struct {
				Data model.TraceResponse `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &resp))
			require.False(t, resp.Data.EmbeddingSkipped)
			return resp.Data.DecisionID
		},
		resolve: func(ctx context.Context, id, winner uuid.UUID, note string) {
			cascade := false
			raw := call(ctx, "PATCH", "/v1/conflicts/"+id.String(), model.ConflictStatusUpdate{
				Status: "resolved", WinningDecisionID: &winner, ResolutionNote: &note, Cascade: &cascade,
			})
			var resp struct {
				Data model.DecisionConflict `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &resp))
			require.Equal(t, "resolved", resp.Data.Status)
			require.Equal(t, &winner, resp.Data.WinningDecisionID)
		},
		checkAudit: func(operation string, id uuid.UUID) {
			var n int
			require.NoError(t, db.Pool().QueryRow(ctx, `SELECT count(*) FROM mutation_audit_log
			WHERE org_id=$1 AND operation=$2 AND resource_id=$3`, uuid.Nil, operation, id.String()).Scan(&n))
			require.Equal(t, 1, n)
		},
		checkIndex: func(ctx context.Context, id uuid.UUID, scope string) {
			t.Helper()
			// The Postgres fallback can hide a broken outbox. Verify directly
			// in Qdrant, allowing the worker its full 30-second batch budget
			// within the existing journey deadline. Synchronous calls ensure
			// that no query outlives the index when the test tears down.
			query, err := journeyVectors{}.Embed(ctx, "policy:")
			require.NoError(t, err)
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				found, err := idx.FindSimilar(ctx, uuid.Nil, query.Slice(), uuid.Nil, []string{scope}, 10)
				if err == nil {
					for _, item := range found {
						if item.DecisionID == id {
							return
						}
					}
				}
				select {
				case <-ctx.Done():
					t.Fatalf("Qdrant did not return decision %s in %q before %v (last query returned %d results, error %v)",
						id, scope, ctx.Err(), len(found), err)
				case <-ticker.C:
				}
			}
		},
	}
	streamCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, "GET", httpSrv.URL+"/v1/subscribe", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	stream, err := httpSrv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = stream.Body.Close() }()
	require.Equal(t, http.StatusOK, stream.StatusCode)

	runJourney(t, db, svc, client)
	// Explicit citation detection also works with no remote index or judge.
	cited := decisions.New(db, embedding.NewNoopProvider(1024), nil, logger, nil)
	exerciseCitedReplacement(t, db, cited)
	require.EqualValues(t, 2, validator.calls.Load())
	events, err := db.ListConflictNotifications(ctx, uuid.Nil, 0, 10)
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.NotEqual(t, events[0].EventID, events[1].EventID)
	require.Contains(t, events[0].Payload, "conflict_detected")
	require.Contains(t, events[1].Payload, "conflict_reopened")

	// A duplicate live frame would occupy the second slot instead of the
	// genuine recurrence. Compare both live UUIDs to committed replay IDs.
	scanner := bufio.NewScanner(stream.Body)
	var live []string
	for scanner.Scan() {
		line := scanner.Text()
		if id, ok := strings.CutPrefix(line, "id: "); ok && id != uuid.Nil.String() {
			live = append(live, id)
			if len(live) == 2 {
				break
			}
		}
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, []string{events[0].EventID.String(), events[1].EventID.String()}, live)

	t.Run("time window before neighbor limit", func(t *testing.T) {
		testCandidateWindow(t, db, idx)
	})
}

// Exercise both stores on the same records. An older decision and a future
// decision are exact vector matches. They take both slots without a window.
func testCandidateWindow(t *testing.T, db *storage.DB, idx *search.QdrantIndex) {
	t.Helper()
	ctx := t.Context()
	anchor := time.Unix(1_700_000_000, 500_000_000).UTC()
	window := &search.CandidateWindow{From: anchor.Add(-72 * time.Hour), To: anchor.Add(72 * time.Hour)}
	run, err := db.CreateRun(ctx, model.CreateRunRequest{OrgID: org, AgentID: "reviewer"})
	require.NoError(t, err)
	var points []search.Point
	add := func(project string, when time.Time, x, y float32) uuid.UUID {
		t.Helper()
		vec := make([]float32, 1024)
		vec[0], vec[1] = x, y
		embedding := pgvector.NewVector(vec)
		var agentContext map[string]any
		if project != "" {
			agentContext = map[string]any{"client": map[string]any{"project": project}}
		}
		d, err := db.CreateDecision(ctx, model.Decision{
			OrgID: org, AgentID: run.AgentID, RunID: run.ID, DecisionType: "policy",
			Outcome: "candidate in " + project, Confidence: 0.9, ValidFrom: when,
			AgentContext: agentContext,
			Embedding:    &embedding, OutcomeEmbedding: &embedding,
		})
		require.NoError(t, err)
		points = append(points, search.Point{ID: d.ID, OrgID: org, AgentID: d.AgentID, DecisionType: d.DecisionType, ValidFrom: when, Project: project, Embedding: vec})
		return d.ID
	}
	source := add("window", anchor, 1, 0)
	old := add("window", window.From.Add(-time.Second), 1, 0)
	future := add("window", window.To.Add(time.Second), 1, 0)
	pastEdge := add("window", window.From, 4, 3)
	futureEdge := add("window", window.To, 3, 4)
	linked := add("linked", anchor, 1, 0)
	add("unrelated", anchor, 1, 0)
	untagged := add("", anchor, 1, 0)
	require.NoError(t, idx.Upsert(ctx, points))

	for name, finder := range map[string]search.WindowedCandidateFinder{"postgres": storage.NewPgCandidateFinder(db), "qdrant": idx} {
		t.Run(name, func(t *testing.T) {
			query := points[0].Embedding
			project := []string{"window"}
			results, err := finder.FindSimilar(ctx, org, query, source, project, 2)
			require.NoError(t, err)
			require.Len(t, results, 2)
			require.ElementsMatch(t, []uuid.UUID{old, future}, []uuid.UUID{results[0].DecisionID, results[1].DecisionID})
			results, err = finder.FindSimilarInWindow(ctx, org, query, source, project, 2, window)
			require.NoError(t, err)
			require.Len(t, results, 2)
			require.Equal(t, pastEdge, results[0].DecisionID)
			require.Equal(t, futureEdge, results[1].DecisionID)
			results, err = finder.FindSimilarInWindow(ctx, org, query, source, []string{"window", "linked"}, 1, window)
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Equal(t, linked, results[0].DecisionID)
			for _, projects := range [][]string{nil, {}} {
				results, err = finder.FindSimilarInWindow(ctx, org, query, source, projects, 2, window)
				require.NoError(t, err)
				require.Len(t, results, 1)
				require.Equal(t, untagged, results[0].DecisionID)
			}
			results, err = finder.FindSimilarInWindow(ctx, uuid.New(), query, source, project, 2, window)
			require.NoError(t, err)
			require.Empty(t, results)
		})
	}
}
