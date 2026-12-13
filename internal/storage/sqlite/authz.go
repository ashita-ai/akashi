package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// HasAccess checks access grants. In lite mode, admin claims make this unreachable,
// but the implementation queries the grants table for correctness.
func (l *LiteDB) HasAccess(ctx context.Context, orgID uuid.UUID, granteeID uuid.UUID, resourceType, resourceID, permission string) (bool, error) {
	nowStr := timeStr(time.Now().UTC())
	var exists bool
	err := l.db.QueryRowContext(ctx,
		`SELECT EXISTS(
		     SELECT 1 FROM access_grants
		     WHERE org_id = ? AND grantee_id = ? AND resource_type = ?
		       AND (resource_id = ? OR resource_id IS NULL)
		       AND permission = ?
		       AND (expires_at IS NULL OR expires_at > ?)
		 )`,
		uuidStr(orgID), uuidStr(granteeID), resourceType, resourceID, permission, nowStr,
	).Scan(&exists)
	return exists, err
}

// HasWildcardAccess reports whether the grantee holds an active wildcard grant
// (resource_id IS NULL) for the given resourceType and permission within orgID.
func (l *LiteDB) HasWildcardAccess(ctx context.Context, orgID, granteeID uuid.UUID, resourceType, permission string) (bool, error) {
	nowStr := timeStr(time.Now().UTC())
	var exists bool
	err := l.db.QueryRowContext(ctx,
		`SELECT EXISTS(
		     SELECT 1 FROM access_grants
		     WHERE org_id = ? AND grantee_id = ? AND resource_type = ?
		       AND resource_id IS NULL
		       AND permission = ?
		       AND (expires_at IS NULL OR expires_at > ?)
		 )`,
		uuidStr(orgID), uuidStr(granteeID), resourceType, permission, nowStr,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("sqlite: check wildcard access: %w", err)
	}
	return exists, nil
}

// ListGrantedAgentIDs returns agent IDs accessible via grants.
// If the grantee holds an active wildcard grant (resource_id IS NULL), all
// agent_ids in the org are included. In lite mode, admin claims short-circuit
// before this is called, but the implementation is complete for correctness.
func (l *LiteDB) ListGrantedAgentIDs(ctx context.Context, orgID uuid.UUID, granteeID uuid.UUID, selfAgentID string) (map[string]bool, error) {
	wildcard, err := l.HasWildcardAccess(ctx, orgID, granteeID, "agent_traces", "read")
	if err != nil {
		return nil, err
	}

	granted := map[string]bool{selfAgentID: true}
	if wildcard {
		rows, err := l.db.QueryContext(ctx,
			`SELECT agent_id FROM agents WHERE org_id = ?
			 UNION
			 SELECT DISTINCT agent_id FROM decisions WHERE org_id = ?`,
			uuidStr(orgID), uuidStr(orgID),
		)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list wildcard granted agent ids: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			granted[id] = true
		}
		return granted, rows.Err()
	}

	nowStr := timeStr(time.Now().UTC())
	rows, err := l.db.QueryContext(ctx,
		`SELECT DISTINCT resource_id FROM access_grants
		 WHERE org_id = ? AND grantee_id = ?
		   AND resource_type = 'agent_traces' AND permission = 'read'
		   AND (expires_at IS NULL OR expires_at > ?)
		   AND resource_id IS NOT NULL`,
		uuidStr(orgID), uuidStr(granteeID), nowStr,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		granted[id] = true
	}
	return granted, rows.Err()
}
