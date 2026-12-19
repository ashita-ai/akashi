//go:build !lite

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestAuditInput(t *testing.T) {
	// A missing local path must never fall through to an ambient server.
	t.Setenv("DATABASE_URL", "postgres://example.invalid/%zz")
	missing := filepath.Join(t.TempDir(), "missing.db")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "invalid DATABASE_URL"},
		{[]string{"-sqlite", ""}, "SQLite path"},
		{[]string{"-sqlite=  "}, "SQLite path"},
		{[]string{"-sqlite", missing}, "sqlite"},
		{[]string{"extra"}, "organization UUID"},
	} {
		var out bytes.Buffer
		err := run(append([]string{"-org", uuid.Nil.String()}, tc.args...), &out)
		require.Error(t, err)
		assert.ErrorContains(t, err, tc.want)
		assert.NotContains(t, err.Error(), "example.invalid")
		assert.Empty(t, out.String())
	}
	assert.NoFileExists(t, missing)
	var usage bytes.Buffer
	require.NoError(t, run([]string{"-h"}, &usage))
	assert.Contains(t, usage.String(), "-sqlite")
}

func TestAuditLocal(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://example.invalid/%zz")
	dir := t.TempDir()
	files := os.DirFS(dir)
	const filename = "history.db"
	path := filepath.Join(dir, filename)
	ctx := t.Context()
	db, err := sqlite.New(ctx, path, slog.Default())
	require.NoError(t, err)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "writer",
		Decision: model.Decision{Outcome: "Use immutable keys", DecisionType: "design", Confidence: .7},
	})
	db.Close(ctx)
	require.NoError(t, err)
	before, err := fs.ReadFile(files, filename)
	require.NoError(t, err)
	var out bytes.Buffer
	args := []string{"-sqlite", path, "-org", uuid.Nil.String()}
	require.NoError(t, run(args, &out))
	var record storage.HistoryScore
	require.NoError(t, json.Unmarshal(out.Bytes(), &record))
	assert.Equal(t, d.ID, record.DecisionID)
	assert.Nil(t, record.ManualOutcomeScore)
	assert.NotContains(t, out.String(), d.Outcome)
	out.Reset()
	args[3] = uuid.NewString()
	require.ErrorContains(t, run(args, &out), "no readable decisions")
	assert.Empty(t, out.String())
	after, err := fs.ReadFile(files, filename)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

type auditWriter func([]byte) (int, error)

func (w auditWriter) Write(p []byte) (int, error) { return w(p) }

func TestLocalAuditReleasesSnapshotBeforeOutput(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := sqlite.New(ctx, path, slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	_, err = db.RawDB().ExecContext(ctx, "PRAGMA busy_timeout=0")
	require.NoError(t, err)
	add := func() {
		t.Helper()
		_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: uuid.Nil, AgentID: "writer", Decision: model.Decision{Outcome: "Keep ledger entries.", DecisionType: "policy", Confidence: .8}})
		require.NoError(t, err)
	}
	add()
	add()
	args := []string{"-sqlite", path, "-org", uuid.Nil.String()}
	err = run(args, auditWriter(func([]byte) (int, error) {
		// The report consumer can stop indefinitely. Another client must
		// be able to write and recycle the WAL while waiting for output.
		add()
		var busy, logFrames, written int
		require.NoError(t, db.RawDB().QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &written))
		assert.Zero(t, busy)
		return 0, io.ErrClosedPipe
	}))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	assert.ErrorContains(t, err, "after 0 decisions")
}
