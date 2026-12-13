package authz_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// mockAuthzStore implements the subset of storage.Store exercised by internal/authz.
type mockAuthzStore struct {
	storage.Store

	agents       map[string]model.Agent
	getAgentErr  map[string]error
	tagMatches   []string
	tagMatchErr  error
	hasAccessFn  func(ctx context.Context, orgID, granteeID uuid.UUID, resourceType, resourceID, permission string) (bool, error)
	grantedIDs   map[string]bool
	grantedIDsEr error

	getAgentCalls  []string
	hasAccessCalls int
	listGrantCalls int
}

func (m *mockAuthzStore) GetAgentByAgentID(_ context.Context, _ uuid.UUID, agentID string) (model.Agent, error) {
	m.getAgentCalls = append(m.getAgentCalls, agentID)
	if err, ok := m.getAgentErr[agentID]; ok {
		return model.Agent{}, err
	}
	if a, ok := m.agents[agentID]; ok {
		return a, nil
	}
	return model.Agent{}, storage.ErrNotFound
}

func (m *mockAuthzStore) ListAgentIDsBySharedTags(_ context.Context, _ uuid.UUID, _ []string) ([]string, error) {
	if m.tagMatchErr != nil {
		return nil, m.tagMatchErr
	}
	return m.tagMatches, nil
}

func (m *mockAuthzStore) HasAccess(ctx context.Context, orgID, granteeID uuid.UUID, resourceType, resourceID, permission string) (bool, error) {
	m.hasAccessCalls++
	if m.hasAccessFn != nil {
		return m.hasAccessFn(ctx, orgID, granteeID, resourceType, resourceID, permission)
	}
	return false, nil
}

func (m *mockAuthzStore) ListGrantedAgentIDs(_ context.Context, _ uuid.UUID, _ uuid.UUID, selfAgentID string) (map[string]bool, error) {
	m.listGrantCalls++
	if m.grantedIDsEr != nil {
		return nil, m.grantedIDsEr
	}
	// Mirror real storage implementations (storage/grants.go and sqlite/authz.go),
	// which initialize the returned map with selfAgentID.
	out := map[string]bool{selfAgentID: true}
	for k, v := range m.grantedIDs {
		out[k] = v
	}
	return out, nil
}

func unitClaims(orgID, sub uuid.UUID, agentID string, role model.AgentRole) *auth.Claims {
	c := &auth.Claims{
		AgentID: agentID,
		OrgID:   orgID,
		Role:    role,
	}
	c.Subject = sub.String()
	return c
}

// ---------------------------------------------------------------------------
// CanAccessAgent unit tests
// ---------------------------------------------------------------------------

func TestUnit_CanAccessAgent_NilAndAdminRoles(t *testing.T) {
	ctx := context.Background()
	db := &mockAuthzStore{}
	orgID := uuid.New()

	ok, err := authz.CanAccessAgent(ctx, db, nil, "target")
	require.NoError(t, err)
	assert.False(t, ok)

	for _, role := range []model.AgentRole{model.RoleAdmin, model.RoleOrgOwner, model.RolePlatformAdmin} {
		claims := unitClaims(orgID, uuid.New(), "admin-a", role)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "any-target")
		require.NoError(t, err)
		assert.True(t, ok, "role %s should bypass grants", role)
	}
	assert.Equal(t, 0, db.hasAccessCalls)
}

func TestUnit_CanAccessAgent_EmptyAgentIDGuard(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()
	claims := unitClaims(orgID, sub, "", model.RoleAgent)

	t.Run("empty claims.AgentID does not match empty targetAgentID", func(t *testing.T) {
		db := &mockAuthzStore{}
		ok, err := authz.CanAccessAgent(ctx, db, claims, "")
		require.NoError(t, err)
		assert.False(t, ok, "unattributed caller must not implicitly match empty targetAgentID")
		assert.Empty(t, db.getAgentCalls, "must skip tag lookup for empty AgentID")
		assert.Equal(t, 1, db.hasAccessCalls)
	})

	t.Run("empty claims.AgentID still honors explicit grant via Subject", func(t *testing.T) {
		db := &mockAuthzStore{
			hasAccessFn: func(_ context.Context, _, granteeID uuid.UUID, resType, resID, perm string) (bool, error) {
				return granteeID == sub && resType == string(model.ResourceAgentTraces) && resID == "agent-b" && perm == string(model.PermissionRead), nil
			},
		}
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.NoError(t, err)
		assert.True(t, ok)
	})
}

func TestUnit_CanAccessAgent_SelfMalformedTagsAndGrants(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()

	t.Run("self access short-circuits", func(t *testing.T) {
		db := &mockAuthzStore{}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-a")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Empty(t, db.getAgentCalls)
	})

	t.Run("malformed subject denies access", func(t *testing.T) {
		db := &mockAuthzStore{}
		claims := &auth.Claims{AgentID: "agent-a", OrgID: orgID, Role: model.RoleAgent}
		claims.Subject = "not-a-uuid"
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("tag overlap grants access", func(t *testing.T) {
		db := &mockAuthzStore{
			agents: map[string]model.Agent{
				"agent-a": {AgentID: "agent-a", Tags: []string{"team-1"}},
				"agent-b": {AgentID: "agent-b", Tags: []string{"team-2", "team-1"}},
			},
		}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleReader)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, 0, db.hasAccessCalls)
	})

	t.Run("caller lookup DB error propagates", func(t *testing.T) {
		dbErr := errors.New("db down")
		db := &mockAuthzStore{
			getAgentErr: map[string]error{"agent-a": dbErr},
		}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.Error(t, err)
		assert.ErrorIs(t, err, dbErr)
		assert.False(t, ok)
	})

	t.Run("target lookup DB error propagates", func(t *testing.T) {
		dbErr := errors.New("target lookup failed")
		db := &mockAuthzStore{
			agents:      map[string]model.Agent{"agent-a": {AgentID: "agent-a", Tags: []string{"team-1"}}},
			getAgentErr: map[string]error{"agent-b": dbErr},
		}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.Error(t, err)
		assert.ErrorIs(t, err, dbErr)
		assert.False(t, ok)
	})

	t.Run("target not found falls through to grant check", func(t *testing.T) {
		db := &mockAuthzStore{
			agents: map[string]model.Agent{"agent-a": {AgentID: "agent-a", Tags: []string{"team-1"}}},
			hasAccessFn: func(_ context.Context, _, _ uuid.UUID, _, resID, _ string) (bool, error) {
				return resID == "ghost-agent", nil
			},
		}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "ghost-agent")
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("HasAccess error propagates", func(t *testing.T) {
		dbErr := errors.New("grant query failed")
		db := &mockAuthzStore{
			hasAccessFn: func(_ context.Context, _, _ uuid.UUID, _, _, _ string) (bool, error) {
				return false, dbErr
			},
		}
		claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
		ok, err := authz.CanAccessAgent(ctx, db, claims, "agent-b")
		require.Error(t, err)
		assert.ErrorIs(t, err, dbErr)
		assert.False(t, ok)
	})
}

// ---------------------------------------------------------------------------
// LoadGrantedSet unit tests
// ---------------------------------------------------------------------------

func TestUnit_LoadGrantedSet_EmptyAgentIDGuard(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()
	claims := unitClaims(orgID, sub, "", model.RoleAgent)

	t.Run("empty AgentID without grants yields empty non-nil set", func(t *testing.T) {
		db := &mockAuthzStore{}
		granted, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.NoError(t, err)
		require.NotNil(t, granted)
		assert.Empty(t, granted, "empty string must never be added to granted set")
		assert.False(t, granted[""])
		assert.Empty(t, db.getAgentCalls)
	})

	t.Run("empty AgentID still retains explicitly granted targets", func(t *testing.T) {
		db := &mockAuthzStore{
			grantedIDs: map[string]bool{"agent-x": true},
		}
		granted, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.NoError(t, err)
		require.NotNil(t, granted)
		assert.Equal(t, map[string]bool{"agent-x": true}, granted)
		assert.False(t, granted[""])
	})
}

func TestUnit_LoadGrantedSet_WildcardGrant(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()
	claims := unitClaims(orgID, sub, "reader-1", model.RoleReader)

	t.Run("wildcard via HasAccess returns nil (unrestricted) and caches it", func(t *testing.T) {
		db := &mockAuthzStore{
			hasAccessFn: func(_ context.Context, gotOrg, gotGrantee uuid.UUID, resType, resID, perm string) (bool, error) {
				return gotOrg == orgID &&
					gotGrantee == sub &&
					resType == string(model.ResourceAgentTraces) &&
					resID == "*" &&
					perm == string(model.PermissionRead), nil
			},
		}
		cache := authz.NewGrantCache(time.Minute)
		defer cache.Close()

		granted, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Nil(t, granted, "wildcard read grant should yield unrestricted (nil) set")
		assert.Equal(t, 1, db.hasAccessCalls)
		assert.Equal(t, 0, db.listGrantCalls, "should short-circuit before ListGrantedAgentIDs")

		// Second call hits cache with zero DB queries.
		granted2, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Nil(t, granted2)
		assert.Equal(t, 1, db.hasAccessCalls)

		// Invalidating org forces re-evaluation.
		cache.InvalidateOrg(orgID.String())
		_, err = authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Equal(t, 2, db.hasAccessCalls)
	})

	t.Run("wildcard sentinel in ListGrantedAgentIDs returns nil and caches it", func(t *testing.T) {
		db := &mockAuthzStore{
			grantedIDs: map[string]bool{"*": true},
		}
		cache := authz.NewGrantCache(time.Minute)
		defer cache.Close()

		granted, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Nil(t, granted, "wildcard sentinel '*' from ListGrantedAgentIDs should yield unrestricted set")
		assert.Equal(t, 1, db.listGrantCalls)

		// Cached nil should be returned without hitting DB again.
		granted2, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Nil(t, granted2)
		assert.Equal(t, 1, db.listGrantCalls)
	})

	t.Run("wildcard HasAccess error propagates", func(t *testing.T) {
		dbErr := errors.New("wildcard check failed")
		db := &mockAuthzStore{
			hasAccessFn: func(_ context.Context, _, _ uuid.UUID, _, _, _ string) (bool, error) {
				return false, dbErr
			},
		}
		granted, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, dbErr)
		assert.Nil(t, granted)
	})
}

func TestUnit_LoadGrantedSet_TagsGrantsErrorsAndCache(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()
	claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)

	t.Run("nil claims returns empty non-nil map", func(t *testing.T) {
		granted, err := authz.LoadGrantedSet(ctx, &mockAuthzStore{}, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, granted)
		assert.Empty(t, granted)
	})

	t.Run("admin returns nil without DB calls", func(t *testing.T) {
		db := &mockAuthzStore{}
		granted, err := authz.LoadGrantedSet(ctx, db, unitClaims(orgID, sub, "admin", model.RoleAdmin), nil)
		require.NoError(t, err)
		assert.Nil(t, granted)
		assert.Equal(t, 0, db.hasAccessCalls)
	})

	t.Run("malformed subject returns empty non-nil map", func(t *testing.T) {
		bad := &auth.Claims{AgentID: "agent-a", OrgID: orgID, Role: model.RoleAgent}
		bad.Subject = "bad-uuid"
		granted, err := authz.LoadGrantedSet(ctx, &mockAuthzStore{}, bad, nil)
		require.NoError(t, err)
		require.NotNil(t, granted)
		assert.Empty(t, granted)
	})

	t.Run("combines self, shared tags, and grants, ignores empty and false entries", func(t *testing.T) {
		db := &mockAuthzStore{
			agents:     map[string]model.Agent{"agent-a": {AgentID: "agent-a", Tags: []string{"eng"}}},
			tagMatches: []string{"agent-tag", ""},
			grantedIDs: map[string]bool{"agent-grant": true, "denied-false": false, "": true},
		}
		cache := authz.NewGrantCache(time.Minute)
		defer cache.Close()

		granted, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{
			"agent-a":     true,
			"agent-tag":   true,
			"agent-grant": true,
		}, granted)

		// Second call served from cache.
		granted2, err := authz.LoadGrantedSet(ctx, db, claims, cache)
		require.NoError(t, err)
		assert.Equal(t, granted, granted2)
		assert.Equal(t, 1, db.listGrantCalls)
	})

	t.Run("GetAgentByAgentID DB error propagates", func(t *testing.T) {
		dbErr := errors.New("agent read error")
		db := &mockAuthzStore{getAgentErr: map[string]error{"agent-a": dbErr}}
		_, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.ErrorIs(t, err, dbErr)
	})

	t.Run("ListAgentIDsBySharedTags error propagates", func(t *testing.T) {
		dbErr := errors.New("tag query error")
		db := &mockAuthzStore{
			agents:      map[string]model.Agent{"agent-a": {AgentID: "agent-a", Tags: []string{"eng"}}},
			tagMatchErr: dbErr,
		}
		_, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.ErrorIs(t, err, dbErr)
	})

	t.Run("ListGrantedAgentIDs error propagates", func(t *testing.T) {
		dbErr := errors.New("grants query error")
		db := &mockAuthzStore{grantedIDsEr: dbErr}
		_, err := authz.LoadGrantedSet(ctx, db, claims, nil)
		require.ErrorIs(t, err, dbErr)
	})
}

// ---------------------------------------------------------------------------
// Filter* unit tests (including wildcard grants, empty AgentID, errors, lineage)
// ---------------------------------------------------------------------------

func TestUnit_FilterFunctions(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	sub := uuid.New()
	claims := unitClaims(orgID, sub, "agent-a", model.RoleAgent)
	adminClaims := unitClaims(orgID, sub, "admin", model.RoleAdmin)

	restrictedDB := &mockAuthzStore{
		grantedIDs: map[string]bool{"agent-b": true},
	}
	wildcardDB := &mockAuthzStore{
		hasAccessFn: func(_ context.Context, _, _ uuid.UUID, _, resID, _ string) (bool, error) {
			return resID == "*", nil
		},
	}
	errDB := &mockAuthzStore{
		grantedIDsEr: errors.New("boom"),
	}

	t.Run("FilterDecisions", func(t *testing.T) {
		decs := []model.Decision{
			{AgentID: "agent-a"},
			{AgentID: "agent-b"},
			{AgentID: "agent-c"},
			{AgentID: ""},
		}

		// Restricted: only self + granted (not agent-c, not "").
		got, err := authz.FilterDecisions(ctx, restrictedDB, claims, decs, nil)
		require.NoError(t, err)
		assert.Len(t, got, 2)

		// Unattributed caller (empty AgentID) must not see empty-AgentID decisions.
		emptyAgentClaims := unitClaims(orgID, sub, "", model.RoleAgent)
		gotEmpty, err := authz.FilterDecisions(ctx, &mockAuthzStore{}, emptyAgentClaims, decs, nil)
		require.NoError(t, err)
		assert.Empty(t, gotEmpty)

		// Wildcard grant sees all decisions.
		gotWild, err := authz.FilterDecisions(ctx, wildcardDB, claims, decs, nil)
		require.NoError(t, err)
		assert.Len(t, gotWild, 4)

		// Error propagates.
		_, err = authz.FilterDecisions(ctx, errDB, claims, decs, nil)
		require.Error(t, err)
	})

	t.Run("FilterSearchResults", func(t *testing.T) {
		results := []model.SearchResult{
			{Decision: model.Decision{AgentID: "agent-a"}, SimilarityScore: 0.9},
			{Decision: model.Decision{AgentID: "agent-c"}, SimilarityScore: 0.8},
		}

		got, err := authz.FilterSearchResults(ctx, restrictedDB, claims, results, nil)
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.Equal(t, "agent-a", got[0].Decision.AgentID)

		gotWild, err := authz.FilterSearchResults(ctx, wildcardDB, claims, results, nil)
		require.NoError(t, err)
		assert.Len(t, gotWild, 2)

		_, err = authz.FilterSearchResults(ctx, errDB, claims, results, nil)
		require.Error(t, err)
	})

	t.Run("FilterConflicts", func(t *testing.T) {
		conflicts := []model.DecisionConflict{
			{AgentA: "agent-a", AgentB: "agent-b"},
			{AgentA: "agent-a", AgentB: "agent-c"},
		}

		got, err := authz.FilterConflicts(ctx, restrictedDB, claims, conflicts, nil)
		require.NoError(t, err)
		assert.Len(t, got, 1)

		gotWild, err := authz.FilterConflicts(ctx, wildcardDB, claims, conflicts, nil)
		require.NoError(t, err)
		assert.Len(t, gotWild, 2)

		_, err = authz.FilterConflicts(ctx, errDB, claims, conflicts, nil)
		require.Error(t, err)
	})

	t.Run("FilterConflictGroups", func(t *testing.T) {
		groups := []model.ConflictGroup{
			{AgentA: "agent-a", AgentB: "agent-b"},
			{AgentA: "agent-b", AgentB: "agent-c"},
		}

		got, err := authz.FilterConflictGroups(ctx, restrictedDB, claims, groups, nil)
		require.NoError(t, err)
		assert.Len(t, got, 1)

		gotWild, err := authz.FilterConflictGroups(ctx, wildcardDB, claims, groups, nil)
		require.NoError(t, err)
		assert.Len(t, gotWild, 2)

		_, err = authz.FilterConflictGroups(ctx, errDB, claims, groups, nil)
		require.Error(t, err)
	})

	t.Run("FilterLineage", func(t *testing.T) {
		lineage := storage.DecisionLineage{
			DecisionID: uuid.New(),
			PrecededBy: &storage.LineageEntry{AgentID: "agent-c"},
			CitedBy: []storage.LineageEntry{
				{AgentID: "agent-a"},
				{AgentID: "agent-c"},
			},
			CitedByMore: true,
		}

		// Restricted caller loses inaccessible PrecededBy and CitedBy, and CitedByMore is cleared.
		got, err := authz.FilterLineage(ctx, restrictedDB, claims, lineage, nil)
		require.NoError(t, err)
		assert.Nil(t, got.PrecededBy)
		assert.Len(t, got.CitedBy, 1)
		assert.Equal(t, "agent-a", got.CitedBy[0].AgentID)
		assert.False(t, got.CitedByMore, "CitedByMore must be cleared when any citation is filtered")

		// When all citations are accessible, CitedByMore is preserved.
		allAllowedLineage := storage.DecisionLineage{
			DecisionID:  uuid.New(),
			PrecededBy:  &storage.LineageEntry{AgentID: "agent-b"},
			CitedBy:     []storage.LineageEntry{{AgentID: "agent-a"}, {AgentID: "agent-b"}},
			CitedByMore: true,
		}
		gotAll, err := authz.FilterLineage(ctx, restrictedDB, claims, allAllowedLineage, nil)
		require.NoError(t, err)
		require.NotNil(t, gotAll.PrecededBy)
		assert.Len(t, gotAll.CitedBy, 2)
		assert.True(t, gotAll.CitedByMore)

		// Admin and wildcard grant keep everything untouched.
		gotAdmin, err := authz.FilterLineage(ctx, restrictedDB, adminClaims, lineage, nil)
		require.NoError(t, err)
		assert.NotNil(t, gotAdmin.PrecededBy)
		assert.Len(t, gotAdmin.CitedBy, 2)
		assert.True(t, gotAdmin.CitedByMore)

		gotWild, err := authz.FilterLineage(ctx, wildcardDB, claims, lineage, nil)
		require.NoError(t, err)
		assert.NotNil(t, gotWild.PrecededBy)
		assert.Len(t, gotWild.CitedBy, 2)
		assert.True(t, gotWild.CitedByMore)

		_, err = authz.FilterLineage(ctx, errDB, claims, lineage, nil)
		require.Error(t, err)
	})
}
