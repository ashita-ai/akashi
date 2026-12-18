package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
	"github.com/ashita-ai/akashi/receipt"
)

func TestReceiptJourney(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "decision #1.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := sqlite.New(ctx, path, logger)
	require.NoError(t, err)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	project := "library"
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "catalog", Decision: model.Decision{Project: &project, DecisionType: "policy",
			Outcome: "Apply the archive policy on shelf 3.", Confidence: .8},
	})
	require.NoError(t, err)
	db.Close(ctx)
	files := os.DirFS(dir)
	before, err := fs.ReadFile(files, filepath.Base(path))
	require.NoError(t, err)
	write := func(name string, b []byte) string {
		file := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(file, b, 0600))
		return file
	}
	doc := func(name string, v any) string {
		b, err := json.MarshalIndent(v, "", "  ")
		require.NoError(t, err)
		return write(name, b)
	}
	p := receipt.Policy{Scope: receipt.Scope{Project: project, AgentID: d.AgentID, Action: "archive", Resource: "shelf/3"}, MaxSeconds: 600}
	var keys [4]ed25519.PrivateKey
	for i, dst := range []*ed25519.PublicKey{&p.Requester, &p.Approver, &p.Executor, &p.Observer} {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		*dst, keys[i] = pub, priv
	}
	args := []string{"--db", path, "--policy", doc("policy", p), "--operation", write("operation", []byte("archive A and C")),
		"--state", write("state", []byte("version 3")), "--expected", write("expected", []byte("shelf 3 now archived")), "--decision", d.ID.String(), "--request", uuid.NewString()}
	run := func(code int, mode string, extra ...string) []byte {
		t.Helper()
		var out, errs bytes.Buffer
		cmd := append([]string{"receipt", mode}, args...)
		require.Equal(t, code, dispatch(append(cmd, extra...), &out, &errs), errs.String())
		if code != 0 {
			assert.Empty(t, out.String())
			assert.NotContains(t, errs.String(), d.Outcome)
		}
		return out.Bytes()
	}
	var plan receipt.Plan
	require.NoError(t, json.Unmarshal(run(0, "plan"), &plan))
	require.Equal(t, d.ID, plan.DecisionID)
	require.Equal(t, d.ContentHash, plan.ContentHash)
	start := time.Now().Unix()
	intent, err := receipt.Request(plan, start, keys[0])
	require.NoError(t, err)
	grant, err := receipt.Approve(intent, start, start+300, keys[1])
	require.NoError(t, err)
	early, err := receipt.Request(plan, d.ValidFrom.Unix()-1, keys[0])
	require.NoError(t, err)
	backdated, err := receipt.Approve(early, start, start+300, keys[1])
	require.NoError(t, err)
	run(1, "check", doc("backdated", backdated))
	grantFile := doc("grant", grant)
	require.Contains(t, string(run(0, "check", grantFile)), "grant_matches")
	run(1, "check", doc("intent", intent))
	run(1, "check", doc("agent", d))
	result, obs := []byte("commit 99"), []byte("shelf 3 now archived")
	e, err := receipt.Record(grant, start, "applied", receipt.Digest(result), keys[2])
	require.NoError(t, err)
	trail, err := receipt.Observe(e, start, receipt.Digest(obs), keys[3])
	require.NoError(t, err)
	ledger, err := json.Marshal(plan)
	require.NoError(t, err)
	document, err := json.Marshal(trail)
	require.NoError(t, err)
	coverage := func(want int, input, records []byte) string {
		t.Helper()
		var out, diag bytes.Buffer
		cmd := []string{"receipt", "coverage", "--policy", filepath.Join(dir, "policy"), "--inventory", write("ledger", input), "--trails", write("records", records)}
		require.Equal(t, want, dispatch(cmd, &out, &diag), diag.String())
		if want != 0 {
			require.Empty(t, out.String())
		}
		return out.String()
	}
	require.Contains(t, coverage(0, ledger, document), `"matched":1`)
	require.Contains(t, coverage(0, ledger, nil), `"missing":1`)
	require.Contains(t, coverage(0, ledger, bytes.Join([][]byte{document, document}, []byte("\n"))), `"duplicate_trail":1`)
	coverage(1, nil, document)
	coverage(1, ledger, append(document, '\n', '{'))
	coverage(1, []byte("null"), document)
	audit := []string{"--output", write("result", result), "--observation", write("observed", obs), doc("trail", trail)}
	require.Contains(t, string(run(0, "audit", audit...)), "trail_verified")
	require.Contains(t, string(run(0, "audit", append([]string{"--require-applied"}, audit...)...)), `"observation_matches":true`)
	other := []byte("shelf 3 unchanged")
	disagreement, err := receipt.Observe(e, start, receipt.Digest(other), keys[3])
	require.NoError(t, err)
	bad := []string{"--output", audit[1], "--observation", write("other", other), doc("disagreement", disagreement)}
	require.Contains(t, string(run(0, "audit", bad...)), `"observation_matches":false`)
	run(1, "audit", append([]string{"--require-applied"}, bad...)...)
	run(1, "check", audit[4])
	run(2, "audit", audit[4])
	run(2, "check", audit...)
	for _, file := range []string{"operation", "state", "expected", "result", "observed", "policy"} {
		original, err := fs.ReadFile(files, file)
		require.NoError(t, err)
		write(file, []byte("different"))
		run(1, "audit", audit...)
		if file != "result" && file != "observed" {
			run(1, "check", grantFile)
		}
		write(file, original)
	}
	p.Revoked = []uuid.UUID{plan.RequestID}
	doc("policy", p)
	run(1, "check", grantFile)
	p.Revoked = nil
	doc("policy", p)
	after, err := fs.ReadFile(files, filepath.Base(path))
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after))
	db, err = sqlite.New(ctx, path, logger)
	require.NoError(t, err)
	defer db.Close(ctx)
	for _, change := range []struct {
		column string
		value  any
	}{
		{"content_hash", nil}, {"outcome", "changed"}, {"project", "other"}, {"agent_id", "stranger"},
		{"outcome", model.ErasedSentinel}, {"valid_to", "2026-01-01T00:00:00Z"},
	} {
		_, err = db.RawDB().ExecContext(ctx, "UPDATE decisions SET "+change.column+"=? WHERE id=? AND org_id=?", change.value, d.ID.String(), uuid.Nil.String())
		require.NoError(t, err)
		run(1, "check", grantFile)
		_, err = db.RawDB().ExecContext(ctx, "UPDATE decisions SET content_hash=?, outcome=?,project=?,agent_id=?,valid_to=NULL WHERE id=? AND org_id=?", d.ContentHash, d.Outcome, project, d.AgentID, d.ID.String(), uuid.Nil.String())
		require.NoError(t, err)
		run(0, "check", grantFile)
	}
}

func TestReceiptUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"approve"}, {"audit"}, {"plan", "--request", "invalid"}, {"check", "--badflag"}} {
		assert.Equal(t, 2, dispatch(append([]string{"receipt"}, args...), io.Discard, io.Discard))
	}
	assert.Zero(t, dispatch([]string{"receipt", "--help"}, io.Discard, io.Discard))
}

func TestReceiptInputs(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(name, nil, 0600))
	for _, path := range []string{dir, name, os.DevNull, filepath.Join(dir, "missing")} {
		_, err := fileDigest(path)
		require.Error(t, err)
		_, err = readReceipt[receipt.Policy](path)
		require.Error(t, err)
	}
}
