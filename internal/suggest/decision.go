package suggest

import "unicode/utf8"

// DecisionType returns the closest standard type if the edit distance
// is <= maxDist, or empty string if no close match exists. Exact matches
// (distance 0) are not returned since they need no suggestion.
func DecisionType(input string, standardTypes map[string]bool, maxDist int) string {
	// Short inputs produce false matches: "bug" (3 chars) is within distance 2
	// of "build" (5 chars). Require the input to be long enough that a match
	// represents a plausible typo, not a coincidence.
	if standardTypes[input] || utf8.RuneCountInString(input) < maxDist+3 {
		return ""
	}
	best := ""
	bestDist := maxDist + 1
	for std := range standardTypes {
		d := levenshtein(input, std)
		if d == bestDist {
			best = "" // Ambiguous spelling. Avoid a suggestion based on map order.
		} else if d < bestDist {
			bestDist = d
			best = std
		}
	}
	return best
}

// levenshtein computes the Levenshtein edit distance between two strings.
// It operates on runes (Unicode code points) so that multi-byte characters
// such as CJK or accented text are counted as single edits.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}

	// Reuse both rows for the full comparison.
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}

	for i := range len(ra) {
		curr[0] = i + 1
		for j := range len(rb) {
			cost := 1
			if ra[i] == rb[j] {
				cost = 0
			}
			curr[j+1] = min(
				curr[j]+1,    // insertion
				prev[j+1]+1,  // deletion
				prev[j]+cost, // substitution
			)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
