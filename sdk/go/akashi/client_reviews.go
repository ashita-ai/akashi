package akashi

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// PendingAssessment is a decision past its assessment window with no recorded outcome.
type PendingAssessment struct {
	DecisionID   uuid.UUID `json:"decision_id"`
	RunID        uuid.UUID `json:"run_id"`
	AgentID      string    `json:"agent_id"`
	DecisionType string    `json:"decision_type"`
	Outcome      string    `json:"outcome"`
	Confidence   float32   `json:"confidence"`
	Project      *string   `json:"project,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ValidFrom    time.Time `json:"valid_from"`
	AgeHours     float64   `json:"age_hours,omitempty"`
}

// PendingAssessmentsResponse is the output of Client.ListPendingAssessments.
type PendingAssessmentsResponse struct {
	Decisions []PendingAssessment `json:"decisions"`
	Count     int                 `json:"count"`
}

// PendingAssessmentsOptions filters GET /v1/decisions/pending-assessment.
type PendingAssessmentsOptions struct {
	AgentID      string
	DecisionType string
	Project      string
	Limit        int
}

// ResolutionPreviewRelated is a related conflict affected by a review action.
type ResolutionPreviewRelated struct {
	ConflictID        uuid.UUID  `json:"conflict_id"`
	DecisionAID       uuid.UUID  `json:"decision_a_id"`
	DecisionBID       uuid.UUID  `json:"decision_b_id"`
	AgentA            string     `json:"agent_a"`
	AgentB            string     `json:"agent_b"`
	OutcomeA          string     `json:"outcome_a"`
	OutcomeB          string     `json:"outcome_b"`
	Question          string     `json:"question,omitempty"`
	WinningDecisionID *uuid.UUID `json:"winning_decision_id,omitempty"`
	SimilarityA       *float64   `json:"similarity_a,omitempty"`
	SimilarityB       *float64   `json:"similarity_b,omitempty"`
}

// ResolutionPreview is the output of Client.PreviewConflictResolution.
type ResolutionPreview struct {
	Token   string                     `json:"token"`
	Related []ResolutionPreviewRelated `json:"related"`
}

// ReviewRecord summarizes a recorded conflict review batch.
type ReviewRecord struct {
	ID           uuid.UUID  `json:"id"`
	Mode         string     `json:"mode"`
	ConflictID   uuid.UUID  `json:"conflict_id"`
	Question     string     `json:"question,omitempty"`
	ActiveMS     int64      `json:"active_ms"`
	ResolutionMS int64      `json:"resolution_ms,omitempty"`
	ReviewedAt   time.Time  `json:"reviewed_at"`
	UndoneAt     *time.Time `json:"undone_at,omitempty"`
	Count        int        `json:"count"`
	Changed      int        `json:"changed"`
	Reopened     bool       `json:"reopened"`
	Confirmed    bool       `json:"confirmed"`
	Synthesis    bool       `json:"synthesis"`
}

// UndoReviewResponse is the output of Client.UndoResolutionBatch.
type UndoReviewResponse struct {
	Reopened int `json:"reopened"`
	Skipped  int `json:"skipped"`
}

// MerkleProofStep is one sibling hash in a Merkle inclusion proof.
type MerkleProofStep struct {
	Hash     string `json:"hash"`
	Position string `json:"position"`
}

// IntegrityProofResponse is the output of Client.GetIntegrityProof.
type IntegrityProofResponse struct {
	DecisionID  uuid.UUID         `json:"decision_id"`
	ContentHash string            `json:"content_hash"`
	ProofID     uuid.UUID         `json:"proof_id"`
	RootHash    string            `json:"root_hash"`
	BatchStart  time.Time         `json:"batch_start"`
	BatchEnd    time.Time         `json:"batch_end"`
	ProofPath   []MerkleProofStep `json:"proof_path"`
	Verified    bool              `json:"verified"`
}

// ListPendingAssessments returns decisions past their per-type assessment window
// with no recorded assessment.
func (c *Client) ListPendingAssessments(ctx context.Context, opts *PendingAssessmentsOptions) (*PendingAssessmentsResponse, error) {
	params := url.Values{}
	if opts != nil {
		if opts.AgentID != "" {
			params.Set("agent_id", opts.AgentID)
		}
		if opts.DecisionType != "" {
			params.Set("decision_type", opts.DecisionType)
		}
		if opts.Project != "" {
			params.Set("project", opts.Project)
		}
		if opts.Limit > 0 {
			params.Set("limit", strconv.Itoa(opts.Limit))
		}
	}
	path := "/v1/decisions/pending-assessment"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var resp PendingAssessmentsResponse
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetChanges returns the daily changes summary for a bounded [from, to) window
// (at most 26 hours, supporting DST transitions) and optional project filter.
func (c *Client) GetChanges(ctx context.Context, from, to time.Time, project string) (map[string]any, error) {
	params := url.Values{}
	params.Set("from", from.Format(time.RFC3339))
	params.Set("to", to.Format(time.RFC3339))
	if project != "" {
		params.Set("project", project)
	}
	var resp map[string]any
	if err := c.get(ctx, "/v1/changes?"+params.Encode(), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PreviewConflictResolution previews the cascade or replacement impact of
// resolving a conflict and returns a preview token for the subsequent write.
func (c *Client) PreviewConflictResolution(ctx context.Context, conflictID uuid.UUID, winningDecisionID *uuid.UUID, replaceBoth bool) (*ResolutionPreview, error) {
	body := map[string]any{}
	if winningDecisionID != nil {
		body["winning_decision_id"] = winningDecisionID.String()
	}
	if replaceBoth {
		body["replace_both"] = true
	}
	var resp ResolutionPreview
	if err := c.post(ctx, "/v1/conflicts/"+conflictID.String()+"/preview", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListResolutionBatches lists recent conflict review batches for the caller.
func (c *Client) ListResolutionBatches(ctx context.Context) ([]ReviewRecord, error) {
	var resp []ReviewRecord
	if err := c.get(ctx, "/v1/resolution-batches", &resp); err != nil {
		return nil, err
	}
	if resp == nil {
		return []ReviewRecord{}, nil
	}
	return resp, nil
}

// UndoResolutionBatch reopens conflicts resolved in a previous review batch.
func (c *Client) UndoResolutionBatch(ctx context.Context, batchID uuid.UUID) (*UndoReviewResponse, error) {
	var resp UndoReviewResponse
	if err := c.post(ctx, "/v1/resolution-batches/"+batchID.String()+"/undo", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListSupersedesSuggestions returns pending detector-inferred supersession suggestions.
func (c *Client) ListSupersedesSuggestions(ctx context.Context, limit int) ([]SupersedesSuggestion, error) {
	path := "/v1/supersedes-suggestions"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var resp []SupersedesSuggestion
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	if resp == nil {
		return []SupersedesSuggestion{}, nil
	}
	return resp, nil
}

// GetIntegrityProof returns the Merkle inclusion proof for a decision.
func (c *Client) GetIntegrityProof(ctx context.Context, decisionID uuid.UUID) (*IntegrityProofResponse, error) {
	var resp IntegrityProofResponse
	if err := c.get(ctx, "/v1/integrity/proof/"+decisionID.String(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
