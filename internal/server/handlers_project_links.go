package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/ashita-ai/akashi/internal/model"
)

// normalizeProjectLink validates link_type against the allowlist and normalizes
// project ordering. Bidirectional "conflict_scope" links are sorted so (A,B) and
// (B,A) map to the same unique key; unidirectional "alias" links preserve
// project_a (alias) -> project_b (canonical) direction.
func normalizeProjectLink(projectA, projectB, linkType string) (string, string, string, error) {
	if projectA == "" || projectB == "" {
		return "", "", "", errors.New("project_a and project_b are required")
	}
	if projectA == projectB {
		return "", "", "", errors.New("project_a and project_b must be different")
	}
	if linkType == "" {
		linkType = "conflict_scope"
	}
	switch linkType {
	case "conflict_scope":
		if projectA > projectB {
			projectA, projectB = projectB, projectA
		}
	case "alias":
		// Preserve alias (project_a) -> canonical (project_b) direction.
	default:
		return "", "", "", errors.New("link_type must be one of: conflict_scope, alias")
	}
	return projectA, projectB, linkType, nil
}

// HandleCreateProjectLink handles POST /v1/project-links (admin-only).
func (h *Handlers) HandleCreateProjectLink(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.CreateProjectLinkRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	projectA, projectB, linkType, err := normalizeProjectLink(req.ProjectA, req.ProjectB, req.LinkType)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	if linkType == "alias" {
		// Prevent alias chains in both directions:
		// 1. projectB (canonical) must not itself be an alias source (B -> C).
		existingCanonical, err := h.db.ResolveProjectAlias(r.Context(), orgID, projectB)
		if err != nil {
			h.writeInternalError(w, r, "failed to check alias target", err)
			return
		}
		if existingCanonical != "" {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict,
				"cannot create alias chain: project_b is already an alias for "+existingCanonical)
			return
		}
		// 2. projectA (alias) must not already be a canonical target (X -> A).
		isTarget, err := h.db.IsAliasTarget(r.Context(), orgID, projectA)
		if err != nil {
			h.writeInternalError(w, r, "failed to check alias source", err)
			return
		}
		if isTarget {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict,
				"cannot create alias chain: project_a is already a canonical target of another alias")
			return
		}

		if err := h.db.CreateProjectAlias(r.Context(), orgID, projectA, projectB, claims.AgentID); err != nil {
			h.writeInternalError(w, r, "failed to create project alias", err)
			return
		}

		pl := model.ProjectLink{
			OrgID:     orgID,
			ProjectA:  projectA,
			ProjectB:  projectB,
			LinkType:  linkType,
			CreatedBy: claims.AgentID,
			CreatedAt: time.Now().UTC(),
		}
		// Best-effort lookup to return the persisted ID and timestamp.
		if links, _, listErr := h.db.ListProjectLinks(r.Context(), orgID, 50, 0); listErr == nil {
			for _, candidate := range links {
				if candidate.LinkType == "alias" && candidate.ProjectA == projectA && candidate.ProjectB == projectB {
					pl = candidate
					break
				}
			}
		}
		writeJSON(w, r, http.StatusCreated, pl)
		return
	}

	audit := h.buildAuditEntry(r, orgID, "create_project_link", "project_link", "", nil, nil, nil)
	pl, err := h.db.CreateProjectLinkWithAudit(r.Context(), model.ProjectLink{
		OrgID:     orgID,
		ProjectA:  projectA,
		ProjectB:  projectB,
		LinkType:  linkType,
		CreatedBy: claims.AgentID,
	}, audit)
	if err != nil {
		if isDuplicateKeyError(err) {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "project link already exists")
			return
		}
		h.writeInternalError(w, r, "failed to create project link", err)
		return
	}

	writeJSON(w, r, http.StatusCreated, pl)
}

// HandleListProjectLinks handles GET /v1/project-links (admin-only).
func (h *Handlers) HandleListProjectLinks(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	limit := queryLimit(r, 50)
	offset := queryOffset(r)

	links, total, err := h.db.ListProjectLinks(r.Context(), orgID, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list project links", err)
		return
	}

	ptotal := total
	writeListJSON(w, r, links, &ptotal, offset+len(links) < total, limit, offset)
}

// HandleDeleteProjectLink handles DELETE /v1/project-links/{id} (admin-only).
func (h *Handlers) HandleDeleteProjectLink(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid id")
		return
	}

	// Verify the link exists before deleting (for audit before_data).
	pl, err := h.db.GetProjectLink(r.Context(), orgID, id)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "project link not found")
			return
		}
		h.writeInternalError(w, r, "failed to get project link", err)
		return
	}

	audit := h.buildAuditEntry(r, orgID, "delete_project_link", "project_link", pl.ID.String(), pl, nil, nil)
	if err := h.db.DeleteProjectLinkWithAudit(r.Context(), orgID, id, audit); err != nil {
		h.writeInternalError(w, r, "failed to delete project link", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleGrantAllProjectLinks handles POST /v1/project-links/grant-all (admin-only).
// Creates bidirectional conflict_scope links between all distinct projects in the org.
func (h *Handlers) HandleGrantAllProjectLinks(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.GrantAllProjectLinksRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	linkType := req.LinkType
	if linkType == "" {
		linkType = "conflict_scope"
	}
	if linkType != "conflict_scope" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "link_type must be conflict_scope")
		return
	}

	audit := h.buildAuditEntry(r, orgID, "grant_all_project_links", "project_link", "", nil, nil, nil)
	created, err := h.db.GrantAllProjectLinks(r.Context(), orgID, claims.AgentID, linkType, audit)
	if err != nil {
		h.writeInternalError(w, r, "failed to grant all project links", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.GrantAllProjectLinksResponse{
		LinksCreated: created,
	})
}
