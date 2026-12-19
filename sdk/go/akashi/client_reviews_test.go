package akashi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestGetDecisionLineageAndTraceHealth(t *testing.T) {
	decisionID := uuid.New()
	precededID := uuid.New()
	citedID := uuid.New()
	runID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	srv := mockServer(t, map[string]http.HandlerFunc{
		"GET /v1/decisions/" + decisionID.String() + "/lineage": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"decision_id": decisionID,
					"preceded_by": map[string]any{
						"id":            precededID,
						"run_id":        runID,
						"agent_id":      "agent-a",
						"decision_type": "architecture",
						"outcome":       "earlier rule",
						"confidence":    0.9,
						"created_at":    now,
						"valid_from":    now,
					},
					"cited_by": []map[string]any{
						{
							"id":            citedID,
							"run_id":        runID,
							"agent_id":      "agent-b",
							"decision_type": "architecture",
							"outcome":       "later rule",
							"confidence":    0.8,
							"created_at":    now,
							"valid_from":    now,
						},
					},
					"cited_by_has_more": true,
				},
			})
		},
		"GET /v1/trace-health": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"status": "healthy",
					"completeness": map[string]any{
						"total_decisions":  12,
						"avg_completeness": 0.85,
					},
					"evidence": map[string]any{
						"total_decisions": 12,
						"coverage_pct":    75.0,
					},
					"conflicts": map[string]any{
						"total_groups": 2,
						"open_groups":  1,
					},
					"gaps": []string{},
				},
			})
		},
	})
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	lineage, err := client.GetDecisionLineage(context.Background(), decisionID)
	if err != nil {
		t.Fatalf("GetDecisionLineage failed: %v", err)
	}
	if lineage.PrecededBy == nil || lineage.PrecededBy.ID != precededID {
		t.Fatalf("unexpected preceded_by: %+v", lineage.PrecededBy)
	}
	if len(lineage.CitedBy) != 1 || lineage.CitedBy[0].ID != citedID || !lineage.CitedByHasMore {
		t.Fatalf("unexpected cited_by: %+v has_more=%v", lineage.CitedBy, lineage.CitedByHasMore)
	}

	health, err := client.GetTraceHealth(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetTraceHealth failed: %v", err)
	}
	if health.Status != "healthy" || health.Completeness == nil || health.Completeness.TotalDecisions != 12 {
		t.Fatalf("unexpected trace health: %+v", health)
	}
	if health.Evidence == nil || health.Evidence.CoveragePct != 75.0 {
		t.Fatalf("unexpected evidence metrics: %+v", health.Evidence)
	}
}

func TestNewReviewAndIntegrityEndpoints(t *testing.T) {
	conflictID := uuid.New()
	winnerID := uuid.New()
	batchID := uuid.New()
	decisionID := uuid.New()
	proofID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	srv := mockServer(t, map[string]http.HandlerFunc{
		"GET /v1/decisions/pending-assessment": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("project") != "core" {
				t.Errorf("expected project=core, got %q", r.URL.Query().Get("project"))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"decisions": []map[string]any{{
						"decision_id":   decisionID,
						"run_id":        uuid.New(),
						"agent_id":      "agent-1",
						"decision_type": "architecture",
						"outcome":       "use sqlite",
						"confidence":    0.8,
						"created_at":    now,
						"valid_from":    now,
					}},
					"count": 1,
				},
			})
		},
		"GET /v1/changes": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("from") == "" || r.URL.Query().Get("to") == "" {
				t.Errorf("expected from and to query params")
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"decisions": []any{}}})
		},
		"POST /v1/conflicts/" + conflictID.String() + "/preview": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["winning_decision_id"] != winnerID.String() {
				t.Errorf("unexpected preview body: %+v", body)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{"token": "tok-preview", "related": []any{}},
			})
		},
		"GET /v1/resolution-batches": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": []map[string]any{{
					"id":          batchID,
					"mode":        "single",
					"conflict_id": conflictID,
					"active_ms":   1200,
					"reviewed_at": now,
					"count":       1,
					"changed":     1,
				}},
			})
		},
		"POST /v1/resolution-batches/" + batchID.String() + "/undo": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{"reopened": 1, "skipped": 0},
			})
		},
		"GET /v1/supersedes-suggestions": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": []map[string]any{{
					"superseding_id": decisionID,
					"superseded_id":  winnerID,
					"suggested_by":   "llm",
					"recorded_at":    now,
				}},
			})
		},
		"GET /v1/integrity/proof/" + decisionID.String(): func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"decision_id":  decisionID,
					"content_hash": "abc",
					"proof_id":     proofID,
					"root_hash":    "root",
					"batch_start":  now,
					"batch_end":    now,
					"proof_path":   []map[string]any{{"hash": "sib", "position": "right"}},
					"verified":     true,
				},
			})
		},
	})
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	ctx := context.Background()

	pending, err := client.ListPendingAssessments(ctx, &PendingAssessmentsOptions{Project: "core", Limit: 5})
	if err != nil || pending.Count != 1 {
		t.Fatalf("ListPendingAssessments: %+v err=%v", pending, err)
	}
	changes, err := client.GetChanges(ctx, now.Add(-time.Hour), now, "core")
	if err != nil || changes == nil {
		t.Fatalf("GetChanges: %+v err=%v", changes, err)
	}
	preview, err := client.PreviewConflictResolution(ctx, conflictID, &winnerID, false)
	if err != nil || preview.Token != "tok-preview" {
		t.Fatalf("PreviewConflictResolution: %+v err=%v", preview, err)
	}
	batches, err := client.ListResolutionBatches(ctx)
	if err != nil || len(batches) != 1 || batches[0].ID != batchID {
		t.Fatalf("ListResolutionBatches: %+v err=%v", batches, err)
	}
	undo, err := client.UndoResolutionBatch(ctx, batchID)
	if err != nil || undo.Reopened != 1 {
		t.Fatalf("UndoResolutionBatch: %+v err=%v", undo, err)
	}
	sugs, err := client.ListSupersedesSuggestions(ctx, 10)
	if err != nil || len(sugs) != 1 {
		t.Fatalf("ListSupersedesSuggestions: %+v err=%v", sugs, err)
	}
	proof, err := client.GetIntegrityProof(ctx, decisionID)
	if err != nil || !proof.Verified || len(proof.ProofPath) != 1 {
		t.Fatalf("GetIntegrityProof: %+v err=%v", proof, err)
	}
}
