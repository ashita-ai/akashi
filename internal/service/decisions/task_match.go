package decisions

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ashita-ai/akashi/internal/model"
)

// Only broaden prose. Leave quoted phrases, explicit search operators,
// exclusions, numeric constraints and code identifiers to literal search.
var constrainedTask = regexp.MustCompile("[0-9`\"_+*/=<>]|[.][[:alnum:]]|(?:^|\\s)-|\\b(?:AND|OR|NOT|NEAR)\\b|(?i:\\b(?:never|not|without|except|exclude|no)\\b|n['’]t\\b)")

func taskTerms(query string) []string {
	if len(query) > 2048 || len(strings.Fields(query)) < 7 || constrainedTask.MatchString(query) {
		return nil
	}
	var terms []string
	for _, word := range words(query) {
		if len(word) < 3 || len(word) > 48 || slices.Contains(terms, word) {
			continue
		}
		switch word {
		case "the", "for", "and", "are", "can", "how", "why", "our", "you", "what", "who", "has", "had", "did", "does", "will", "would", "could", "should", "which", "when", "where", "with", "from", "about", "have", "this", "that", "there", "their", "they", "then", "than", "into", "its", "was", "but", "also", "only", "use", "using", "need", "want", "make", "decide", "decision", "please":
			continue
		}
		terms = append(terms, word)
		if len(terms) == 16 {
			break
		}
	}
	if len(terms) < 3 {
		return nil
	}
	return terms
}

func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Require three distinct terms from the outcome or rationale. In a larger
// candidate set, discount repeated boilerplate. A single common term
// may name the topic itself, so it still counts. An incidental
// match must not outweigh the actual subject of the request.
func taskMatches(results []model.SearchResult, terms []string, limit int) []model.Decision {
	type hit struct {
		decision model.Decision
		overlap  int
	}
	var hits []hit
	frequencies := make([]int, len(terms))
	for _, r := range results {
		if !r.FullTextMatch || r.Decision.Outcome == model.ErasedSentinel {
			continue
		}
		text := r.Decision.Outcome
		if r.Decision.Reasoning != nil {
			text += " " + *r.Decision.Reasoning
		}
		tokens := words(text)
		overlap := 0
		for i, term := range terms {
			if slices.Contains(tokens, term) {
				overlap++
				frequencies[i]++
			}
		}
		hits = append(hits, hit{r.Decision, overlap})
	}
	common := 0
	if len(hits) >= 5 {
		for _, count := range frequencies {
			if count == len(hits) {
				common++
			}
		}
	}
	minimum := 3
	if common >= 2 {
		minimum += common
	}
	// Preserve full-text rank on ties. A second weaker decision adds
	// context and can misdirect an agent that needs a single clear lead.
	var out []model.Decision
	for _, h := range hits {
		if h.overlap < minimum {
			continue
		}
		if h.overlap > minimum {
			out = out[:0]
			minimum = h.overlap
		}
		if len(out) < min(2, limit) {
			out = append(out, h.decision)
		}
	}
	return out
}
