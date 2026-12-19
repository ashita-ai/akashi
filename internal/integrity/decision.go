package integrity

import "github.com/ashita-ai/akashi/internal/model"

// DecisionCheck holds the integrity verification result.
type DecisionCheck struct {
	Status      string `json:"status"`
	ContentHash string `json:"content_hash,omitempty"`
	Message     string `json:"message,omitempty"`
}

// CheckDecision compares current fields first. Migration 096 renamed some decision types
// without changing the hash. Metadata can explain a mismatch but must never
// make modified content pass verification.
func CheckDecision(d model.Decision) DecisionCheck {
	if d.ContentHash == "" {
		return DecisionCheck{Status: "no_hash", Message: "this decision was created before content hashing was enabled"}
	}
	matches := func(kind string) bool {
		return VerifyContentHash(d.ContentHash, d.ID, kind, d.Outcome, d.Confidence, d.Reasoning, d.ValidFrom)
	}
	result := DecisionCheck{ContentHash: d.ContentHash, Status: "tampered"}
	if matches(d.DecisionType) {
		result.Status = "verified"
	} else if original, _ := d.Metadata["original_decision_type"].(string); original != "" && matches(original) {
		result.Message = "The hash matches the original decision type in metadata. The current type differs."
	}
	return result
}
