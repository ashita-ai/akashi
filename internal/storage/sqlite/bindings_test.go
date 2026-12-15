package sqlite_test

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func bindingTrace(t *testing.T) storage.CreateTraceParams {
	t.Helper()
	bindings, err := model.CanonicalizeBindings([]model.Binding{
		{ID: uuid.New(), Parameter: "cacheTTL", Value: "5 Minutes"},
		{Parameter: "cache/backend", Value: "Redis", Provenance: model.BindingProvenanceExtracted},
	})
	require.NoError(t, err)
	bindings[0].Provenance = "" // The writer must also default this to declared.
	return storage.CreateTraceParams{
		OrgID:    uuid.Nil,
		AgentID:  "config-agent",
		Decision: model.Decision{DecisionType: "config", Outcome: "Cache results for five minutes in Redis", Confidence: 0.9},
		Bindings: bindings,
	}
}

func TestCreateTraceTx_BindingsUpgradeAndReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "lite.db")
	open := func() *sqlite.LiteDB {
		t.Helper()
		db, err := sqlite.New(ctx, path, slog.Default())
		require.NoError(t, err)
		var version int
		require.NoError(t, db.RawDB().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
		require.Equal(t, 2, version)
		return db
	}
	p := bindingTrace(t)
	// Recreate an existing v1 database that predates binding storage.
	legacy := open()
	require.NoError(t, legacy.EnsureDefaultOrg(ctx))
	createTestAgent(t, legacy, p.OrgID, p.AgentID)
	old := createTestDecision(t, legacy, p.OrgID, p.AgentID, "Previous config")
	_, err := legacy.RawDB().ExecContext(ctx, `
		DROP TABLE decision_bindings;
		DROP INDEX idx_decisions_org_id;
		DROP TABLE conflict_groups;
		PRAGMA user_version = 1;`)
	require.NoError(t, err)
	legacy.Close(ctx)

	db := open()
	// Caller-supplied identity must never attach a binding to another decision or tenant.
	p.Bindings[0].OrgID = uuid.New()
	p.Bindings[0].DecisionID = old.ID
	_, d, err := db.CreateTraceTx(ctx, p)
	require.NoError(t, err)
	db.Close(ctx)

	reopened := open()
	defer reopened.Close(ctx)
	history, err := reopened.GetDecisionsByIDs(ctx, p.OrgID, []uuid.UUID{old.ID, d.ID})
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Len(t, d.Bindings, len(p.Bindings))
	for i, b := range p.Bindings {
		var got model.Binding
		err := reopened.RawDB().QueryRowContext(ctx, `
			SELECT id,org_id,decision_id,parameter,parameter_key,value,value_key,provenance
			FROM decision_bindings WHERE org_id=? AND decision_id=? AND parameter_key=?`,
			p.OrgID.String(), d.ID.String(), b.ParameterKey).
			Scan(&got.ID, &got.OrgID, &got.DecisionID, &got.Parameter, &got.ParameterKey, &got.Value, &got.ValueKey, &got.Provenance)
		require.NoError(t, err)
		if b.ID == uuid.Nil {
			require.NotEqual(t, uuid.Nil, got.ID)
			b.ID = got.ID
		}
		if b.Provenance == "" {
			b.Provenance = model.BindingProvenanceDeclared
		}
		b.OrgID, b.DecisionID = p.OrgID, d.ID
		require.Equal(t, b, got)
		require.Equal(t, got, d.Bindings[i])
	}
}

func TestCreateTraceTx_BindingFailureRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]model.Binding)
		want   string
	}{
		{"missing parameter key", func(bs []model.Binding) { bs[1].ParameterKey = "" }, "canonical key"},
		{"missing value key", func(bs []model.Binding) { bs[1].ValueKey = "" }, "canonical key"},
		{"duplicate parameter", func(bs []model.Binding) { bs[1].Parameter = "cache-ttl"; bs[1].ParameterKey = bs[0].ParameterKey }, "UNIQUE"},
		{"invalid provenance", func(bs []model.Binding) { bs[1].Provenance = "unknown" }, "CHECK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := newTestDB(t)
			require.NoError(t, db.EnsureDefaultOrg(ctx))
			p := bindingTrace(t)
			createTestAgent(t, db, p.OrgID, p.AgentID)
			tc.mutate(p.Bindings)
			_, _, err := db.CreateTraceTx(ctx, p)
			require.ErrorContains(t, err, tc.want)
			requireEmptyTrace(t, db, p.OrgID)
		})
	}
}

func TestCreateTraceTx_BindingsRollBackWithAdjudication(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	p := bindingTrace(t)
	createTestAgent(t, db, p.OrgID, p.AgentID)
	_, _, err := db.CreateTraceAndAdjudicateConflictTx(ctx, p, storage.AdjudicateConflictInTraceParams{ConflictID: uuid.New()})
	require.ErrorIs(t, err, storage.ErrNotFound)
	requireEmptyTrace(t, db, p.OrgID)
}

func requireEmptyTrace(t *testing.T, db *sqlite.LiteDB, orgID uuid.UUID) {
	t.Helper()
	var count int
	require.NoError(t, db.RawDB().QueryRowContext(t.Context(), `
		SELECT (SELECT COUNT(*) FROM agent_runs WHERE org_id=?1)
		     + (SELECT COUNT(*) FROM decisions WHERE org_id=?1)
		     + (SELECT COUNT(*) FROM decision_bindings WHERE org_id=?1)`, orgID.String()).Scan(&count))
	require.Zero(t, count)
}

func TestCreateTraceTx_BindingsEnforceOwnershipAndCascade(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	p := bindingTrace(t)
	createTestAgent(t, db, p.OrgID, p.AgentID)
	_, d, err := db.CreateTraceTx(ctx, p)
	require.NoError(t, err)
	otherOrg := uuid.New()
	_, err = db.RawDB().ExecContext(ctx, "INSERT INTO organizations(id,name,slug) VALUES(?,'other','other')", otherOrg.String())
	require.NoError(t, err)
	_, err = db.RawDB().ExecContext(ctx, "UPDATE decision_bindings SET org_id=? WHERE decision_id=? AND org_id=?", otherOrg.String(), d.ID.String(), p.OrgID.String())
	require.ErrorContains(t, err, "FOREIGN KEY")
	_, err = db.RawDB().ExecContext(ctx, "DELETE FROM decisions WHERE id=? AND org_id=?", d.ID.String(), p.OrgID.String())
	require.NoError(t, err)
	var count int
	require.NoError(t, db.RawDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM decision_bindings WHERE decision_id=? AND org_id=?", d.ID.String(), p.OrgID.String()).Scan(&count))
	require.Zero(t, count)
}
