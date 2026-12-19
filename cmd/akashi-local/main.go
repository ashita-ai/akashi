// Binary akashi-local runs a self-contained MCP server backed by SQLite.
//
// It requires no external infrastructure (no Docker, no Postgres, no Qdrant,
// no Ollama) and starts in under 3 seconds. The database is stored at
// ~/.akashi/local.db by default (configurable via AKASHI_DB_PATH).
//
// All MCP messages flow over stdin/stdout (stdio transport). Logs go to stderr.
//
// See ADR-009 for the architectural rationale.
package main

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/config"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/mcp"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/pendingassess"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

// version is set at build time via -ldflags.
var version = "dev"

func main() {
	os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func localService(db *sqlite.LiteDB, logger *slog.Logger) *decisions.Service {
	// Existing vectors can support consensus, even without a local embedder.
	return decisions.New(db, embedding.NewNoopProvider(1536), search.NewLocalSearcher(db.RawDB()), logger, conflicts.NewLiteScorer(db.RawDB(), logger))
}

func runServer() int {
	// Logs go to stderr — stdout is reserved for MCP JSON-RPC.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(os.Getenv("AKASHI_LOG_LEVEL")),
	}))
	slog.SetDefault(logger)

	ctx := context.Background()

	dbPath, err := resolveDBPath("", "")
	if err != nil {
		logger.Error("database path", "error", err)
		return 1
	}

	// Open SQLite database.
	db, err := sqlite.New(ctx, dbPath, logger)
	if err != nil {
		logger.Error("database open failed", "error", err)
		return 1
	}
	defer db.Close(ctx)

	if err := db.EnsureDefaultOrg(ctx); err != nil {
		logger.Error("ensure default org failed", "error", err)
		return 1
	}

	decisionSvc := localService(db, logger)
	// Outcome-assessment prompt service (issue #716).
	pendingAssess := pendingassess.New(db, config.DefaultAssessmentWindows(), 10)

	// nil grantCache: no caching needed for single-user local mode.
	mcpSrv := mcp.New(db, decisionSvc, nil, logger, version, 0.85, nil)
	mcpSrv.SetAllowLocalGit(true)

	mcpSrv.SetPendingAssessor(pendingAssess)

	// Fixed local identity: platform_admin on the default org.
	// This bypasses all RBAC checks and gives full access.
	claims := &auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: uuid.Nil.String(),
			Issuer:  "akashi-local",
		},
		AgentID: "local",
		OrgID:   uuid.Nil,
		Role:    model.RolePlatformAdmin,
	}

	logger.Info("akashi-local starting",
		"version", version,
		"db", dbPath,
	)

	// ServeStdio handles signal setup (SIGTERM, SIGINT) internally.
	if err := mcpserver.ServeStdio(
		mcpSrv.MCPServer(),
		mcpserver.WithStdioContextFunc(func(ctx context.Context) context.Context {
			return mcp.WithStdioSession(ctxutil.WithClaims(ctx, claims))
		}),
	); err != nil {
		logger.Error("stdio server error", "error", err)
		return 1
	}

	return 0
}
