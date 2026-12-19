package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestCheckReadOnly(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	files := os.DirFS(dir)
	const filename = "local ?#%.db"
	path := filepath.Join(dir, filename)
	db, err := sqlite.New(ctx, path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, tc := range []struct{ project, outcome string }{
		{"shelf", "Archive receipts.\x1b[2J\n\u202e"},
		{"shelf", "Rotate book covers."},
		{"vault", "Archive hidden documents."},
	} {
		_, _, err = db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: "librarian",
			Decision: model.Decision{Project: &tc.project, DecisionType: "policy", Outcome: tc.outcome, Confidence: .8},
		})
		require.NoError(t, err)
	}
	db.Close(ctx)
	before, err := fs.ReadFile(files, filename)
	require.NoError(t, err)
	var out, errs bytes.Buffer
	code := dispatch([]string{"check", "--db", path, "--resume", "shelf", "receipts"}, &out, &errs)
	require.Equal(t, 0, code, errs.String())
	for _, s := range []string{"Archive receipts", "Recent activity", "Rotate book covers", "librarian"} {
		assert.Contains(t, out.String(), s)
	}
	for _, s := range []string{"hidden", "\x1b", "\u202e", "<nil>"} {
		assert.NotContains(t, out.String(), s)
	}
	t.Setenv("AKASHI_DB_PATH", path)
	out.Reset()
	code = dispatch([]string{"check", "--json", "shelf", "receipts"}, &out, &errs)
	require.Equal(t, 0, code, errs.String())
	var reply map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &reply))
	assert.NotContains(t, reply, "recent_activity")
	assert.Equal(t, true, reply["has_precedent"])
	require.Len(t, reply["decisions"], 1)
	assert.NotContains(t, out.String(), "hidden")
	out.Reset()
	code = runCheck([]string{"--json", "shelf", "-"}, strings.NewReader("receipts\nignored\n"), &out, &errs)
	require.Equal(t, 0, code, errs.String())
	var viaStdin map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &viaStdin))
	assert.Equal(t, reply, viaStdin)
	after, err := fs.ReadFile(files, filename)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after), "check must leave the database alone")
}

func TestCheckCommandUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	t.Setenv("AKASHI_DB_PATH", path)
	for _, args := range [][]string{{"check"}, {"check", "shelf"}, {"check", "*", "receipts"}, {"check", "--resume", uuid.NewString()}, {"check", strings.Repeat("f", 32)}, {"check", " ", "receipts"}, {"check", "shelf", " "}, {"check", "--unknown"}} {
		assert.Equal(t, 2, dispatch(args, io.Discard, io.Discard))
	}
	assert.Equal(t, 2, runCheck([]string{"shelf", "-"}, strings.NewReader("  \n"), io.Discard, io.Discard))
	var errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"check", "--help"}, io.Discard, io.Discard))
	assert.Equal(t, 1, dispatch([]string{"check", "shelf", "private query"}, io.Discard, &errBuf))
	require.NoFileExists(t, path)
	assert.NotContains(t, errBuf.String(), "private query")
}

func TestCheckShowsBothSidesOfHighestOpenConflict(t *testing.T) {
	high, critical := "high", "critical"
	id := uuid.New()
	result := compact.CheckResult(model.CheckResponse{Conflicts: []model.DecisionConflict{
		{ID: uuid.New(), Status: "resolved", Severity: &critical, OutcomeA: "obsolete"},
		{ID: uuid.New(), Status: "open", OutcomeA: "unranked"},
		{ID: id, Status: "open", Severity: &high, OutcomeA: "Keep exports.\x1b[2J", OutcomeB: "Remove\nexports."},
	}}, true)
	got := checkText("library", result)
	assert.Contains(t, got, "Open conflict / "+id.String())
	assert.Contains(t, got, "A  Keep exports.")
	assert.Contains(t, got, "B  Remove exports.")
	assert.NotContains(t, got, "obsolete")
	assert.NotContains(t, got, "unranked")
	assert.NotContains(t, got, "\x1b")
}

func TestCheckCanFollowPrintedCitation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := sqlite.New(ctx, path, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	project := "library"
	add := func(outcome string, prior *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: "writer", OrgID: uuid.Nil, Decision: model.Decision{DecisionType: "policy", Project: &project,
				Confidence: .8, Outcome: outcome, PrecedentRef: prior},
		})
		require.NoError(t, err)
		return d.ID
	}
	earlier := add("Keep the original ledger.", nil)
	add("Use scanned copies for display.", &earlier)
	db.Close(ctx)
	check := func(query string) string {
		t.Helper()
		var text, errs bytes.Buffer
		require.Zero(t, dispatch([]string{"check", "--db", path, project, query}, &text, &errs), errs.String())
		return text.String()
	}
	_, ref, ok := strings.Cut(check("scanned"), "Cites ")
	require.True(t, ok)
	id, _, _ := strings.Cut(ref, "\n")
	assert.Equal(t, earlier.String(), id)
	assert.Contains(t, check(id), "Keep the original ledger.")
	var text, errs bytes.Buffer
	require.Zero(t, dispatch([]string{"check", "--db", path, id}, &text, &errs), errs.String())
	assert.Contains(t, text.String(), "Akashi / library")
	assert.Contains(t, text.String(), "Keep the original ledger.")
}
