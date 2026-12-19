package sqlite

import (
	"context"

	"github.com/google/uuid"
)

// ResolveDecisionTypeAlias returns "" in lite mode — decision type aliases
// are not supported in the SQLite backend.
func (l *LiteDB) ResolveDecisionTypeAlias(_ context.Context, _ uuid.UUID, _ string) (string, error) {
	return "", nil
}
