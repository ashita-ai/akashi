package mcp

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

// Interrupt the first request after the idempotency key has been reserved.
// Returning from CreateTraceTx successfully means the decision is durable.
type interruptedTraceStore struct {
	storage.Store
	cancel           context.CancelFunc
	beforeCommit     bool
	failFinalizeOnce bool
}

func (db *interruptedTraceStore) CreateTraceTx(ctx context.Context, p storage.CreateTraceParams) (model.AgentRun, model.Decision, error) {
	if db.beforeCommit {
		db.cancel()
		return model.AgentRun{}, model.Decision{}, ctx.Err()
	}
	run, decision, err := db.Store.CreateTraceTx(ctx, p)
	db.cancel()
	return run, decision, err
}

func (db *interruptedTraceStore) CompleteIdempotency(ctx context.Context, orgID uuid.UUID, agentID, endpoint, key string, statusCode int, responseData any) error {
	if db.failFinalizeOnce {
		db.failFinalizeOnce = false
		return errors.New("temporary failure writing response")
	}
	return db.Store.CompleteIdempotency(ctx, orgID, agentID, endpoint, key, statusCode, responseData)
}

type traceScoreCounter struct{ calls atomic.Int32 }

func (s *traceScoreCounter) ScoreForDecision(context.Context, uuid.UUID, uuid.UUID) {
	s.calls.Add(1)
}

func TestMCPTraceCancellationRecovery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		beforeCommit     bool
		failFinalizeOnce bool
	}{
		{name: "before commit", beforeCommit: true},
		{name: "after commit"},
		{name: "after commit with transient finalization failure", failFinalizeOnce: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)
			path := filepath.Join(t.TempDir(), "trace.db")
			ctx := ctxutil.WithClaims(t.Context(), &auth.Claims{AgentID: "local", OrgID: uuid.Nil, Role: model.RolePlatformAdmin})
			req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{
				Name: "akashi_trace",
				Arguments: map[string]any{
					"agent_id":        "reliability-test",
					"decision_type":   "architecture",
					"outcome":         "Use SQLite to persist local decisions across restarts",
					"confidence":      0.8,
					"project":         "reliability",
					"idempotency_key": uuid.NewString(),
				},
			}}
			scorer := &traceScoreCounter{}
			// Reopen the database for each request, like a restarted local MCP server.
			submit := func(interrupt bool) *mcplib.CallToolResult {
				t.Helper()
				db, err := sqlite.New(ctx, path, logger)
				require.NoError(t, err)
				defer db.Close(ctx)
				require.NoError(t, db.EnsureDefaultOrg(ctx))
				var store storage.Store = db
				reqCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				if interrupt {
					store = &interruptedTraceStore{Store: db, cancel: cancel, beforeCommit: tc.beforeCommit, failFinalizeOnce: tc.failFinalizeOnce}
				}
				svc := decisions.New(store, embedding.NewNoopProvider(1536), nil, logger, scorer)
				srv := New(store, svc, nil, logger, "test", 0.85, nil)
				res, err := srv.handleTrace(reqCtx, req)
				require.NoError(t, svc.DrainAsync(ctx))
				require.NoError(t, err)
				if interrupt {
					require.ErrorIs(t, reqCtx.Err(), context.Canceled)
				}
				require.Equal(t, interrupt && tc.beforeCommit, res.IsError, firstTextContent(res))
				var count int
				require.NoError(t, db.RawDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM decisions").Scan(&count))
				if res.IsError {
					require.Zero(t, count)
				} else {
					require.Equal(t, 1, count, "retry duplicated a committed trace")
				}
				return res
			}

			first := submit(true)
			retry := submit(false)
			if !tc.beforeCommit {
				require.JSONEq(t, firstTextContent(first), firstTextContent(retry))
			}
			replay := submit(false)
			require.JSONEq(t, firstTextContent(retry), firstTextContent(replay))
			require.Equal(t, int32(1), scorer.calls.Load(), "only a new decision should trigger scoring")
		})
	}
}
