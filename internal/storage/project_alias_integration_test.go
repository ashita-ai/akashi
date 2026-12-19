//go:build integration && !lite

package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestProjectAliasWrites(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	save := func(tenant uuid.UUID, from, to, actor string) (model.ProjectLink, error) {
		return testDB.CreateProjectLinkWithAudit(ctx, model.ProjectLink{OrgID: tenant, ProjectA: from, ProjectB: to, LinkType: "alias", CreatedBy: actor}, storage.MutationAuditEntry{OrgID: tenant, ResourceType: "project_link", Endpoint: "/v1/project-links", ActorAgentID: actor, ActorRole: "admin"})
	}
	first, err := save(org, "workspace", "repo", "one")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, first.ID)
	same, err := save(org, "workspace", "repo", "two")
	require.NoError(t, err)
	assert.Equal(t, first, same)
	updated, err := save(org, "workspace", "new", "two")
	require.NoError(t, err)
	assert.Equal(t, first.ID, updated.ID)
	assert.Equal(t, first.CreatedAt, updated.CreatedAt)
	assert.Equal(t, "two", updated.CreatedBy)
	assert.Equal(t, "new", updated.ProjectB)
	resolved, err := testDB.ResolveProjectAlias(ctx, org, "workspace")
	require.NoError(t, err)
	assert.Equal(t, "new", resolved)
	for _, edge := range [][2]string{{"new", "another"}, {"another", "workspace"}, {"new", "workspace"}} {
		_, err = save(org, edge[0], edge[1], "one")
		require.ErrorIs(t, err, storage.ErrAliasChain)
	}
	_, err = save(isolatedTestOrg(t), "new", "workspace", "other")
	require.NoError(t, err)
	var count int
	err = testDB.Pool().QueryRow(ctx, `SELECT count(*) FROM mutation_audit_log WHERE org_id=$1 AND resource_id=$2`, org, first.ID.String()).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	var old, author, after string
	err = testDB.Pool().QueryRow(ctx, `SELECT before_data->>'project_b',before_data->>'created_by', after_data->>'project_b'
 FROM mutation_audit_log WHERE org_id=$1 AND resource_id=$2 AND operation='update' AND actor_role='admin'`, org, first.ID.String()).Scan(&old, &author, &after)
	require.NoError(t, err)
	assert.Equal(t, "repo", old)
	assert.Equal(t, "one", author)
	assert.Equal(t, "new", after)

	results := make(chan error, 2)
	for _, edge := range [][2]string{{"a", "b"}, {"b", "c"}} {
		go func() { _, err := save(org, edge[0], edge[1], "admin"); results <- err }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, storage.ErrAliasChain)
}

func TestCurrentProjectPrecedesWorkspaceAlias(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	_, err := testDB.CreateProjectLinkWithAudit(ctx, model.ProjectLink{OrgID: org, ProjectA: "books", ProjectB: "inventory", LinkType: "alias", CreatedBy: "operator"}, storage.MutationAuditEntry{OrgID: org, ResourceType: "project_link", ActorAgentID: "operator", ActorRole: "admin"})
	require.NoError(t, err)
	check := func(want string) {
		t.Helper()
		name, err := testDB.ResolveProjectAlias(ctx, org, "books")
		require.NoError(t, err)
		assert.Equal(t, want, name)
	}
	trace := func(tenant uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: tenant, AgentID: "writer", AgentContext: map[string]any{"project": "books"}, Decision: model.Decision{DecisionType: "policy", Outcome: "Keep book records.", Confidence: 0.8}})
		require.NoError(t, err)
		return d.ID
	}
	trace(isolatedTestOrg(t))
	check("inventory")
	id := trace(org)
	check("")
	_, err = testDB.Pool().Exec(ctx, "UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2", org, id)
	require.NoError(t, err)
	check("inventory")
}
