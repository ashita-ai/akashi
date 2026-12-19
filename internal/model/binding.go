package model

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Binding is the named thing a decision sets, and the value it sets it to.
//
// It exists because contradiction detection over prose is a screening problem
// at a ~3% base rate, while two decisions binding the same parameter to
// different values is a join. Classifying the corpus's 93 gold contradictions
// by shape found 27% take exactly this form; the rest have no key to join on
// and still require the judge.
type Binding struct {
	ID         uuid.UUID `json:"id,omitempty"`
	DecisionID uuid.UUID `json:"decision_id,omitempty"`
	OrgID      uuid.UUID `json:"org_id,omitempty"`

	// Parameter as the agent wrote it, e.g. "qdrant.create_field_index_on_startup"
	// or "cache TTL". Preserved for display.
	Parameter string `json:"parameter"`
	// Value as the agent wrote it, e.g. "true" or "5 minutes".
	Value string `json:"value"`

	// ParameterKey and ValueKey are the stored canonical forms.
	// Compare values with ComparisonValueKey to preserve numeric prefixes.
	// Populated by Canonicalize; callers do not supply them.
	ParameterKey string `json:"parameter_key,omitempty"`
	ValueKey     string `json:"value_key,omitempty"`

	// Provenance records where the binding came from: "declared" (supplied by
	// the tracing agent) or "extracted" (inferred from decision text).
	// Empty defaults to BindingProvenanceDeclared in Canonicalize.
	Provenance string `json:"provenance,omitempty"`
}

const (
	// BindingProvenanceDeclared marks a binding explicitly supplied by the
	// tracing agent.
	BindingProvenanceDeclared = "declared"
	// BindingProvenanceExtracted marks a binding inferred from decision prose.
	BindingProvenanceExtracted = "extracted"
)

const (
	maxBindingParameterLen = 200
	maxBindingValueLen     = 500
	// MaxBindingsPerDecision bounds fan-out. A decision that claims to set
	// dozens of parameters is describing a changelog rather than a decision,
	// and each binding multiplies the join's candidate set.
	MaxBindingsPerDecision = 16
)

// separatorRun matches any run of characters that different agents use
// interchangeably between words of the same parameter name.
var separatorRun = regexp.MustCompile(`[\s._\-/:]+`)

// camelBoundary matches the seam between words in camelCase and PascalCase, so
// "CreateFieldIndex" and "create_field_index" reach the same key. The two
// alternations handle the ordinary seam (lower or digit, then upper) and the
// end of an acronym run ("HTTPServer" -> "http.server").
var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])|([A-Z]+)([A-Z][a-z])`)

// Match a literal path, optionally ending in a bracketed scope. A template
// segment such as <region> matches only that spelling, never an actual region.
const (
	settingSegment = `[._:/-](?:[A-Za-z0-9]+|<[A-Za-z][A-Za-z0-9]*>)`
	settingScope   = `\[[A-Za-z0-9]+(?:[._:/-][A-Za-z0-9]+)*\]`
)

var settingName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:` + settingSegment + `)*(?:` + settingScope + `)?$`)

// BindingSearchKey recognizes a single structured setting name. Reuse the
// write path's normalization, but leave free text and search operators alone.
func BindingSearchKey(query string) string {
	query = strings.TrimSpace(query)
	if len(query) > maxBindingParameterLen || !settingName.MatchString(query) {
		return ""
	}
	key := canonicalParameterKey(query)
	// Keep version strings like v1.2.3 on the ordinary search path.
	_, suffix, _ := strings.Cut(key, ".")
	if !strings.ContainsAny(suffix, "abcdefghijklmnopqrstuvwxyz") {
		return ""
	}
	return key
}

// LiteralBindingKey lets a free-form label such as "Cache lifetime" use the
// same index as an identifier. Callers must also match the original spelling.
// Version strings and task codes stay on their usual search path.
func LiteralBindingKey(query string) string {
	if len(query) > maxBindingParameterLen || settingName.MatchString(query) || !separatorRun.MatchString(query) {
		return ""
	}
	return canonicalParameterKey(query)
}

// Canonicalize fills ParameterKey and ValueKey, and validates the binding.
//
// Canonicalization is deliberately shallow: case, surrounding whitespace, and
// separator style only. It is tempting to go further — unit-normalize "5m" and
// "300s", coerce "yes" to "true" — and that temptation must be resisted,
// because deciding two values mean the same thing requires knowing the
// parameter's type, which is not recorded. Over-normalizing merges genuinely
// different parameters and manufactures conflicts out of nothing, which is a
// worse failure than missing one: this feature's entire value is that a
// detection it produces is certain.
//
// The same reasoning caps the other direction. Under-normalizing only loses
// matches, and the judge still sees those pairs.
func (b *Binding) Canonicalize() error {
	b.Parameter = strings.TrimSpace(b.Parameter)
	b.Value = strings.TrimSpace(b.Value)

	if b.Parameter == "" {
		return fmt.Errorf("binding: parameter is required")
	}
	if b.Value == "" {
		return fmt.Errorf("binding: value is required for parameter %q", b.Parameter)
	}
	if len(b.Parameter) > maxBindingParameterLen {
		return fmt.Errorf("binding: parameter exceeds %d characters", maxBindingParameterLen)
	}
	if len(b.Value) > maxBindingValueLen {
		return fmt.Errorf("binding: value for %q exceeds %d characters", b.Parameter, maxBindingValueLen)
	}

	if b.Provenance == "" {
		b.Provenance = BindingProvenanceDeclared
	}
	if b.Provenance != BindingProvenanceDeclared && b.Provenance != BindingProvenanceExtracted {
		return fmt.Errorf("binding: invalid provenance %q (must be %q or %q)",
			b.Provenance, BindingProvenanceDeclared, BindingProvenanceExtracted)
	}

	b.ParameterKey = canonicalParameterKey(b.Parameter)
	b.ValueKey = canonicalValueKey(b.Value)

	if b.ParameterKey == "" {
		return fmt.Errorf("binding: parameter %q normalizes to empty", b.Parameter)
	}
	if b.ValueKey == "" {
		return fmt.Errorf("binding: value %q normalizes to empty", b.Value)
	}
	return nil
}

// canonicalParameterKey lowercases, splits camel seams, and collapses
// separator runs to a single ".".
//
// "Qdrant.CreateFieldIndex_on_startup", "qdrant create field index on startup"
// and "qdrant-create-field-index-on-startup" all reduce to the same key, which
// is the realistic amount of spelling variation between two agents naming the
// same knob. Anything beyond that is guessing.
//
// Splitting camel seams is safe in a way that value normalization is not: the
// mapping is deterministic and structural, so it can merge two spellings of one
// name but cannot merge two different names.
func canonicalParameterKey(s string) string {
	// Split camel seams before lowercasing, since lowercasing destroys them.
	s = camelBoundary.ReplaceAllString(strings.TrimSpace(s), "${1}${3}.${2}${4}")
	return collapse(s)
}

// canonicalValueKey normalizes case and separators but deliberately does NOT
// split camel seams.
//
// Parameter names are identifier-like, so splitting them is safe and useful.
// Values are prose: a product name written "PostgreSQL Only" would split into
// "postgre.sql.only" while the equivalent "postgresql-only" would not, and the
// two would then read as a disagreement they are not. Values only need case and
// separator agreement.
func canonicalValueKey(s string) string {
	return collapse(strings.TrimSpace(s))
}

var numericValuePrefix = regexp.MustCompile(`^(-\.?|\.)[0-9]`)

// ComparisonValueKey restores the leading minus or decimal point that collapse
// removes from values like "-1" and ".5". Use the trimmed original on read so
// existing rows and new writes agree. Keep in sync with storage.BindingComparisonKeySQL.
func (b Binding) ComparisonValueKey() string {
	if prefix := numericValuePrefix.FindStringSubmatch(b.Value); prefix != nil {
		return prefix[1] + strings.TrimLeft(b.ValueKey, "-.")
	}
	return b.ValueKey
}

func collapse(s string) string {
	s = strings.ToLower(s)
	s = separatorRun.ReplaceAllString(s, ".")
	return strings.Trim(s, ".")
}

// CanonicalizeBindings validates a decision's bindings and rejects duplicates.
//
// A decision binding the same parameter twice is contradicting itself within a
// single trace, which is a caller bug rather than a conflict to detect, so it
// is refused at the door instead of being stored and re-discovered later.
func CanonicalizeBindings(bindings []Binding) ([]Binding, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	if len(bindings) > MaxBindingsPerDecision {
		return nil, fmt.Errorf("binding: %d bindings exceeds the limit of %d for one decision",
			len(bindings), MaxBindingsPerDecision)
	}
	seen := make(map[string]string, len(bindings))
	out := make([]Binding, 0, len(bindings))
	for i := range bindings {
		b := bindings[i]
		if err := b.Canonicalize(); err != nil {
			return nil, err
		}
		if prev, dup := seen[b.ParameterKey]; dup {
			return nil, fmt.Errorf("binding: parameter %q bound twice in one decision (as %q and %q)",
				b.ParameterKey, prev, b.Parameter)
		}
		seen[b.ParameterKey] = b.Parameter
		out = append(out, b)
	}
	return out, nil
}

// MergeAndDeduplicateBindings combines agent-declared bindings with
// LLM-extracted bindings per issue #772:
//
//   - All declared bindings keep Provenance = BindingProvenanceDeclared and are
//     preserved untouched (including any intra-decision duplicates, so
//     CanonicalizeBindings still hard-fails on caller bugs).
//   - Any extracted binding that fails Canonicalize is silently dropped so
//     extractor noise never fails a trace.
//   - If an extracted binding collapses to the same canonical ParameterKey as
//     any declared binding, declared wins and the extracted binding is dropped.
//   - If two or more extracted bindings collapse to the same canonical
//     ParameterKey, ALL extracted bindings for that key are dropped (extractor
//     self-contradiction is not evidence).
//   - The merged slice is capped at MaxBindingsPerDecision without ever
//     dropping declared bindings.
func MergeAndDeduplicateBindings(declared, extracted []Binding) []Binding {
	out := make([]Binding, 0, len(declared)+len(extracted))
	declaredKeys := make(map[string]struct{}, len(declared))

	for i := range declared {
		b := declared[i]
		b.Provenance = BindingProvenanceDeclared
		key := b.ParameterKey
		if key == "" {
			key = canonicalParameterKey(b.Parameter)
		}
		if key != "" {
			declaredKeys[key] = struct{}{}
		}
		out = append(out, b)
	}

	if len(extracted) > 0 && len(out) < MaxBindingsPerDecision {
		validExtracted := make([]Binding, 0, len(extracted))
		extractedCounts := make(map[string]int, len(extracted))

		for i := range extracted {
			b := extracted[i]
			if b.Provenance == "" {
				b.Provenance = BindingProvenanceExtracted
			}
			if err := b.Canonicalize(); err != nil {
				continue
			}
			b.Provenance = BindingProvenanceExtracted
			if _, exists := declaredKeys[b.ParameterKey]; exists {
				continue
			}
			extractedCounts[b.ParameterKey]++
			validExtracted = append(validExtracted, b)
		}

		for i := range validExtracted {
			if len(out) >= MaxBindingsPerDecision {
				break
			}
			if extractedCounts[validExtracted[i].ParameterKey] != 1 {
				continue
			}
			out = append(out, validExtracted[i])
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}
