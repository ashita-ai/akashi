package sqlite

import (
	"context"

	"github.com/google/uuid"
)

// ResolveProjectAlias returns "" in lite mode — project_links are not
// supported in the SQLite backend. Alias resolution is a server-mode
// feature backed by the PostgreSQL project_links table.
func (l *LiteDB) ResolveProjectAlias(_ context.Context, _ uuid.UUID, _ string) (string, error) {
	return "", nil
}

// ProjectKnownOrFirst always returns true in lite mode — project validation is
// a server-mode feature. Lite mode accepts any project name.
func (l *LiteDB) ProjectKnownOrFirst(_ context.Context, _ uuid.UUID, _ string) (bool, error) {
	return true, nil
}

// HasAnyProjects always returns false in lite mode — no project-level
// validation is performed.
func (l *LiteDB) HasAnyProjects(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, nil
}

// DistinctProjects returns nil in lite mode. Project suggestions are a
// server-mode feature; lite mode skips the validation that would surface them.
func (l *LiteDB) DistinctProjects(_ context.Context, _ uuid.UUID, _ map[string]bool) ([]string, error) {
	return nil, nil
}
