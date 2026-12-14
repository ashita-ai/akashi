package conflicts

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Keep this opt-in. Some Ollama servers do not accept a schema, and
// constraining the model's token choices can change its classification.
const ollamaVerdictInstruction = "\nReturn exactly one JSON object with lowercase keys matching these fields. Keep every value on one line. No markdown."

const ollamaVerdictSchema = `{
	"type": "object",
	"properties": {
		"relationship": {"type": "string", "enum": ["contradiction", "supersession", "complementary", "refinement", "unrelated"]},
		"question": {"type": "string"},
		"replaces": {"type": "string"},
		"category": {"type": "string", "enum": ["factual", "assessment", "strategic", "temporal"]},
		"severity": {"type": "string", "enum": ["critical", "high", "medium", "low"]},
		"explanation": {"type": "string"}
	},
	"required": ["relationship", "question", "replaces", "category", "severity", "explanation"],
	"additionalProperties": false
}`

func parseOllamaVerdict(content string) (ValidationResult, error) {
	// A server may ignore format or send nulls. Reject incomplete replies
	// so the scorer retries these pairs.
	var fields map[string]*string
	if err := json.Unmarshal([]byte(content), &fields); err != nil {
		return ValidationResult{}, fmt.Errorf("ollama validator: decode verdict: %w", err)
	}
	keys := [...]string{"relationship", "question", "replaces", "category", "severity", "explanation"}
	for _, key := range keys {
		if fields[key] == nil {
			return ValidationResult{}, fmt.Errorf("ollama validator: missing verdict field %s", key)
		}
	}
	if len(fields) != len(keys) || !validRelationships[*fields["relationship"]] ||
		!validCategories[*fields["category"]] || !validSeverities[*fields["severity"]] {
		return ValidationResult{}, fmt.Errorf("ollama validator: verdict does not match schema")
	}

	// Never reinterpret text inside a JSON string as another field, even
	// when the explanation includes a newline and a verdict-like label.
	line := func(key string) string { return strings.Join(strings.Fields(*fields[key]), " ") }
	return verdictFields{
		relationship: *fields["relationship"], category: *fields["category"], severity: *fields["severity"],
		question: line("question"), replaces: line("replaces"), explanation: line("explanation"),
	}.result(), nil
}
