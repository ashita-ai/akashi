package decisions

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/suggest"
)

// TraceContext resolves a project for this trace only. HTTP and MCP collect
// different attribution fields but share alias, bootstrap and visibility rules.
// Return a client-facing rejection separately from failures reading storage.
func (s *Service) TraceContext(ctx context.Context, orgID uuid.UUID, claims *auth.Claims, server, client map[string]any, repo string) (map[string]any, string, error) {
	if client == nil {
		client = make(map[string]any)
	}
	submitted, _ := client["project"].(string)
	inferred, _ := server["project"].(string)
	canonical := inferred
	if canonical == "" {
		canonical = repo
	}
	if canonical == "" && submitted != "" {
		var err error
		canonical, err = s.db.ResolveProjectAlias(ctx, orgID, submitted)
		if err != nil {
			return nil, "", err
		}
	}
	switch {
	case canonical != "":
		if submitted != "" && canonical != submitted {
			client["project_submitted"] = submitted
		}
		if submitted != "" || inferred == "" {
			client["project"] = canonical
		}
	case submitted == "":
		known, err := s.db.HasAnyProjects(ctx, orgID)
		if err != nil {
			return nil, "", err
		}
		if known {
			return nil, "project is required: provide project, repo_url or a local MCP working directory", nil
		}
	default:
		allowed, err := s.db.ProjectKnownOrFirst(ctx, orgID, submitted)
		if err != nil {
			return nil, "", err
		}
		if !allowed {
			var suffix string
			if grants, err := authz.LoadGrantedSet(ctx, s.db, claims, nil); err == nil {
				if known, err := s.db.DistinctProjects(ctx, orgID, grants); err == nil {
					suffix = suggest.FormatRejectionSuffix(submitted, known)
				}
			}
			return nil, fmt.Sprintf("unknown project %q: provide repo_url or local MCP cwd, or ask an admin to create a project alias.%s", submitted, suffix), nil
		}
	}
	result := map[string]any{}
	if len(client) > 0 {
		result["client"] = client
	}
	if len(server) > 0 {
		result["server"] = server
	}
	return result, "", nil
}
