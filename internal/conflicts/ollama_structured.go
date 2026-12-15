package conflicts

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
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
	// Decode each key once. Unmarshaling directly into a map would let a
	// second relationship or question silently overwrite the first, including
	// when one key uses a JSON escape. Invalid replies should be retried.
	if !utf8.ValidString(content) {
		return ValidationResult{}, fmt.Errorf("ollama validator: invalid UTF-8 in verdict")
	}
	dec := json.NewDecoder(strings.NewReader(content))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return ValidationResult{}, fmt.Errorf("ollama validator: expected a verdict object")
	}

	var fields verdictFields
	remaining := map[string]*string{
		"relationship": &fields.relationship, "question": &fields.question, "replaces": &fields.replaces,
		"category": &fields.category, "severity": &fields.severity, "explanation": &fields.explanation,
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || remaining[key] == nil {
			return ValidationResult{}, fmt.Errorf("ollama validator: invalid or duplicate verdict field")
		}
		tok, err = dec.Token()
		value, ok := tok.(string)
		if err != nil || !ok || strings.ContainsRune(value, '\x00') {
			return ValidationResult{}, fmt.Errorf("ollama validator: invalid text in verdict field %s", key)
		}
		*remaining[key] = value
		delete(remaining, key)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return ValidationResult{}, fmt.Errorf("ollama validator: incomplete verdict object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return ValidationResult{}, fmt.Errorf("ollama validator: trailing data after verdict")
	}
	if len(remaining) != 0 || !validRelationships[fields.relationship] ||
		!validCategories[fields.category] || !validSeverities[fields.severity] {
		return ValidationResult{}, fmt.Errorf("ollama validator: verdict does not match schema")
	}

	// Never reinterpret text inside a JSON string as another field, even
	// when the explanation includes a newline and a verdict-like label.
	line := func(value string) string { return strings.Join(strings.Fields(value), " ") }
	fields.question = line(fields.question)
	fields.replaces = line(fields.replaces)
	fields.explanation = line(fields.explanation)
	return fields.result(), nil
}
