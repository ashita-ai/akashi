//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/testutil"
)

func TestSnapshot(t *testing.T) {
	tc := testutil.MustStartTimescaleDB()
	defer tc.Terminate()
	ctx := context.Background()
	db, err := tc.NewTestDB(ctx, testutil.TestLogger())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	t.Setenv("AKASHI_DB_DSN", tc.DSN)
	agent := "private-agent"
	runRow, err := db.CreateRun(ctx, model.CreateRunRequest{AgentID: agent})
	require.NoError(t, err)
	vec := make([]float32, 1024)
	vec[0] = 1
	embedding := pgvector.NewVector(vec)
	create := func(project, outcome string) model.Decision {
		d, err := db.CreateDecision(ctx, model.Decision{RunID: runRow.ID, AgentID: agent, DecisionType: "arch", Outcome: outcome, Confidence: .9,
			AgentContext: map[string]any{"project": project}, Embedding: &embedding})
		require.NoError(t, err)
		return d
	}
	a, b := create("safe", "one"), create("safe", "two")
	bridge := create("other", "private-decision")
	// Confirmed revisions linked through an excluded intermediate must stay
	// together without exporting the intermediate's ID or text.
	_, err = db.Pool().Exec(ctx, `INSERT INTO decision_supersedes(org_id,superseding_id,superseded_id) VALUES
        ($1,$2,$3),($1,$4,$3)`, uuid.Nil, a.ID, bridge.ID, b.ID)
	require.NoError(t, err)
	_, err = db.Pool().Exec(ctx, `INSERT INTO suppressed_pair_samples(org_id,decision_a_id,decision_b_id,rule)
        VALUES ($1,least($2::uuid,$3::uuid),greatest($2::uuid,$3::uuid),'confidence_floor')`, uuid.Nil, a.ID, b.ID)
	require.NoError(t, err)
	require.NoError(t, db.CreateBindingsBatch(ctx, []model.Binding{{
		OrgID: uuid.Nil, DecisionID: a.ID, Parameter: "cache_TTL", ParameterKey: "cache.ttl",
		Value: "5m", ValueKey: "5m", Provenance: "extracted",
	}, {
		OrgID: uuid.Nil, DecisionID: a.ID, Parameter: "offset", ParameterKey: "offset",
		Value: "-.5 Seconds", ValueKey: "5.seconds",
	}}))
	id, err := db.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: uuid.Nil, ConflictKind: model.ConflictKindSelfContradiction,
		DecisionAID: a.ID, DecisionBID: b.ID, AgentA: agent, AgentB: agent,
		DecisionTypeA: "arch", DecisionTypeB: "arch", OutcomeA: "one", OutcomeB: "two",
	})
	require.NoError(t, err)
	_, err = db.Pool().Exec(ctx, `INSERT INTO conflict_gold_labels(scored_conflict_id,org_id,label,method,labeled_by) VALUES ($1,$2,'contradiction','blind','private-rater')`, id, uuid.Nil)
	require.NoError(t, err)
	cfg := options{projects: []string{"safe"}, topK: 20, floor: .7}
	read := func() map[string]any {
		name := filepath.Join(t.TempDir(), "snapshot.json")
		var stderr bytes.Buffer
		args := []string{"-org", cfg.org.String(), "-projects", " safe ,  another-safe ", "-out", name}
		if cfg.historical {
			args = append(args, "-historical")
		}
		require.Equal(t, 0, command(args, &stderr), stderr.String())
		require.ErrorIs(t, run(cfg, name), os.ErrExist)
		info, err := os.Stat(name)
		require.NoError(t, err)
		assert.Zero(t, info.Mode().Perm()&0077)
		raw, err := os.ReadFile(filepath.Clean(name))
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "private-")
		assert.NotContains(t, string(raw), bridge.ID.String())
		var data map[string]any
		require.NoError(t, json.Unmarshal(raw, &data))
		return data
	}
	data := read()
	assert.Len(t, data["decisions"], 2)
	assert.Empty(t, data["gold"])
	assert.Len(t, data["lineage"], 1)
	assert.Len(t, data["rules"], 1)
	neighbors := 0
	bindings := 0
	for _, d := range data["decisions"].([]any) {
		item := d.(map[string]any)
		neighbors += len(item["neighbors"].([]any))
		if item["id"] == a.ID.String() {
			assert.Equal(t, []any{[]any{"cache.ttl", "5m", "extracted"}, []any{"offset", "-.5.seconds", "declared"}}, item["bindings"])
			bindings++
		}
	}
	assert.Equal(t, 1, neighbors)
	assert.Equal(t, 1, bindings)
	_, err = db.Pool().Exec(ctx, `UPDATE decisions SET valid_to=now() WHERE id=$1 AND org_id=$2`, a.ID, uuid.Nil)
	require.NoError(t, err)
	assert.Len(t, read()["decisions"], 1)
	cfg.historical = true
	assert.Len(t, read()["gold"], 1)
	cfg.org = uuid.New()
	assert.Empty(t, read()["decisions"])
}
