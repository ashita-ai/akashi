//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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

	t.Run("recorded queue includes closed pairs, counts unavailable evidence", func(t *testing.T) {
		const start = "2020-01-01T00:00:00Z"
		const end = "2020-02-01T00:00:00Z"
		add := func(left, right model.Decision, at string) uuid.UUID {
			t.Helper()
			key, err := db.InsertScoredConflict(ctx, model.DecisionConflict{
				OrgID: uuid.Nil, ConflictKind: model.ConflictKindSelfContradiction,
				DecisionAID: left.ID, DecisionBID: right.ID, AgentA: agent, AgentB: agent,
				DecisionTypeA: "arch", DecisionTypeB: "arch", OutcomeA: left.Outcome, OutcomeB: right.Outcome,
			})
			require.NoError(t, err)
			_, err = db.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at=$3::timestamptz WHERE id=$1 AND org_id=$2`, key, uuid.Nil, at)
			require.NoError(t, err)
			return key
		}
		_, err = db.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at=$3::timestamptz,status='false_positive' WHERE id=$1 AND org_id=$2`, id, uuid.Nil, start)
		require.NoError(t, err)
		middle := add(b, create("safe", "three"), "2020-01-20T00:00:00Z")
		add(b, create("safe", "private-outside-time"), end)
		add(b, bridge, start)
		add(create("excluded", "private-left"), create("excluded", "private-right"), start)
		add(b, create("safe", " \t\n"), start)
		hidden := create("safe", "private-erased")
		add(b, hidden, start)
		_, err = db.EraseDecision(ctx, uuid.Nil, hidden.ID, "exercise", "owner", nil)
		require.NoError(t, err)
		audit := func(org uuid.UUID, size, seed string) map[string]any {
			t.Helper()
			file := filepath.Join(t.TempDir(), "frozen.json")
			args := []string{"-org", org.String(), "-projects", "safe,other", "-queue-from", start, "-queue-until", end, "-queue-seed", seed, "-queue-size", size, "-out", file}
			var diag bytes.Buffer
			require.Zero(t, command(args, &diag), diag.String())
			raw, err := os.ReadFile(filepath.Clean(file))
			require.NoError(t, err)
			for _, secret := range []string{"private-", "false_positive", bridge.ID.String(), hidden.ID.String(), "contradiction", "scoring_method", "status", "explanation"} {
				require.NotContains(t, string(raw), secret)
			}
			var got map[string]any
			require.NoError(t, json.Unmarshal(raw, &got))
			return got
		}
		all := audit(uuid.Nil, "200", "first")
		require.Equal(t, float64(4), all["recorded"])
		require.Equal(t, float64(2), all["reviewable"])
		require.Len(t, all["rows"], 2)
		for _, r := range all["rows"].([]any) {
			require.Contains(t, []string{id.String(), middle.String()}, r.(map[string]any)["pair_id"])
		}
		// Check the rank independently. Stable ordering alone would pass even
		// if the query silently ignored the prespecified random seed.
		seen := make(map[uuid.UUID]bool)
		for i := 0; i < 128 && len(seen) < 2; i++ {
			seed := strconv.Itoa(i)
			left := sha256.Sum256([]byte(seed + "/" + id.String()))
			right := sha256.Sum256([]byte(seed + "/" + middle.String()))
			want := id
			if bytes.Compare(left[:], right[:]) > 0 {
				want = middle
			}
			if seen[want] {
				continue
			}
			seen[want] = true
			sample := audit(uuid.Nil, "1", seed)
			require.Len(t, sample["rows"], 1)
			assert.Equal(t, want.String(), sample["rows"].([]any)[0].(map[string]any)["pair_id"])
			assert.Equal(t, sample, audit(uuid.Nil, "1", seed))
		}
		require.Len(t, seen, 2)
		other := audit(uuid.New(), "200", "first")
		assert.Empty(t, other["rows"])
		assert.Equal(t, float64(0), other["recorded"])
		assert.Equal(t, float64(0), other["reviewable"])

		var diag bytes.Buffer
		out := filepath.Join(t.TempDir(), "future.json")
		args := []string{"-org", uuid.Nil.String(), "-projects", "safe", "-queue-from", start,
			"-queue-until", "2999-01-01T00:00:00Z", "-queue-seed", "first", "-out", out}
		assert.Equal(t, 1, command(args, &diag))
		assert.Contains(t, diag.String(), "has not ended")
		assert.NoFileExists(t, out)
	})
}
