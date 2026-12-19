package decisions

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/storage"
)

type projectStore struct {
	storage.Store
	populated bool
	err       error
}

func (db projectStore) HasAnyProjects(context.Context, uuid.UUID) (bool, error) {
	return db.populated, db.err
}
func (db projectStore) ProjectKnownOrFirst(_ context.Context, _ uuid.UUID, name string) (bool, error) {
	return !db.populated || name == "known", db.err
}
func (db projectStore) ResolveProjectAlias(_ context.Context, _ uuid.UUID, name string) (string, error) {
	if name == "old" {
		return "known", nil
	}
	return "", db.err
}
func (db projectStore) DistinctProjects(_ context.Context, _ uuid.UUID, granted map[string]bool) ([]string, error) {
	if granted == nil {
		return []string{"secret"}, nil
	}
	return []string{"known"}, nil
}

func TestTraceContext(t *testing.T) {
	for _, tc := range []struct{ name, submitted, server, repo, want, rejection string }{
		{"server takes precedence", "old", "inferred", "url", "inferred", ""},
		{"remote overrides alias", "old", "", "repo", "repo", ""},
		{"remote confirms new project", "new", "", "new", "new", ""},
		{"remote alone", "", "", "repo", "repo", ""},
		{"inference alone", "", "repo", "", "", ""},
		{"alias", "old", "", "", "known", ""},
		{"known", "known", "", "", "known", ""},
		{"missing", "", "", "", "", "project is required"},
		{"unknown", "knownn", "", "", "", "Did you mean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := Service{db: projectStore{populated: true}}
			client, server := map[string]any{}, map[string]any{}
			if tc.submitted != "" {
				client["project"] = tc.submitted
			}
			if tc.server != "" {
				server["project"] = tc.server
			}
			result, reason, err := svc.TraceContext(t.Context(), uuid.New(), nil, server, client, tc.repo)
			require.NoError(t, err)
			if tc.rejection != "" {
				require.Nil(t, result)
				assert.Contains(t, reason, tc.rejection)
				assert.NotContains(t, reason, "secret")
				return
			}
			assert.Empty(t, reason)
			if tc.want != "" {
				assert.Equal(t, tc.want, client["project"])
			} else {
				assert.NotContains(t, result, "client")
			}
			if tc.server != "" {
				assert.Equal(t, server, result["server"])
			}
			if tc.submitted != "" && tc.want != tc.submitted {
				assert.Equal(t, tc.submitted, client["project_submitted"])
			} else {
				assert.NotContains(t, client, "project_submitted")
			}
		})
	}
}

func TestTraceContextBootstrap(t *testing.T) {
	failure := errors.New("storage unavailable")
	for _, client := range []map[string]any{{}, {"project": "new"}} {
		svc := Service{db: projectStore{}}
		result, reason, err := svc.TraceContext(t.Context(), uuid.New(), nil, nil, client, "")
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Empty(t, reason)
		svc.db = projectStore{err: failure}
		result, reason, err = svc.TraceContext(t.Context(), uuid.New(), nil, nil, client, "")
		require.ErrorIs(t, err, failure)
		assert.Nil(t, result)
		assert.Empty(t, reason)
	}
}

func TestTraceContextRepositoryOnly(t *testing.T) {
	svc := Service{db: projectStore{populated: true}}
	got, reason, err := svc.TraceContext(t.Context(), uuid.New(), nil, nil, nil, "catalog")
	require.NoError(t, err)
	assert.Empty(t, reason)
	assert.Equal(t, map[string]any{"client": map[string]any{"project": "catalog"}}, got)
}
