package decisions

import (
	"io/fs"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ashita-ai/akashi/internal/model"
)

// Limit this lookup to an explicit identifier. Ordinary hyphenated prose
// and version numbers should retain their normal search behavior.
const taskKey = `[A-Z][A-Z0-9]{1,11}-[0-9]{1,10}`

var taskReference = regexp.MustCompile("^" + taskKey + "$")

// Match one work item in a project. Never discard a second number,
// an exclusion, a repository prefix (other/repo#42) or a version suffix.
var workItem = regexp.MustCompile(`(?:^|[\s(])(` + taskKey + `|(?:#|(?i:issue-))[1-9][0-9]{0,9})(?:$|[\s),:?!]|\.$)`)

func workReference(query string) string {
	if len(query) > 512 {
		return ""
	}
	match := workItem.FindStringSubmatchIndex(query)
	if match == nil {
		return ""
	}
	rest := query[:match[2]] + query[match[3]:]
	if strings.Contains(rest, "#") || constrainedTask.MatchString(rest) {
		return ""
	}
	return strings.ToUpper(query[match[2]:match[3]])
}

// A line link narrows where to read. Evidence is recorded for the file.
var fileLocation = regexp.MustCompile(`(:[1-9][0-9]{0,8}(:[1-9][0-9]{0,8})?|#L[1-9][0-9]{0,8}(-L[1-9][0-9]{0,8})?)$`)

// repositoryPath recognizes a repository-relative reference without touching
// the filesystem. Bare dotted names can also be settings. In that case only
// an actual document match should change ordinary search behavior.
func repositoryPath(query string) (name string, explicit bool) {
	raw := strings.TrimSpace(query)
	if len(raw) > 1024 {
		return "", false
	}
	name = strings.TrimPrefix(fileLocation.ReplaceAllString(raw, ""), "./")
	first, _, dir := strings.Cut(name, "/")
	if name == "." || !fs.ValidPath(name) || strings.IndexFunc(first, unicode.IsSpace) >= 0 ||
		strings.ContainsAny(name, `:\*?`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", false
	}
	if !dir && !strings.Contains(name, ".") && !strings.HasPrefix(raw, "./") {
		return "", false
	}
	return name, dir || name != raw
}

// A single file in a question can identify evidence even when the
// decision text never mentions it. Require a directory to distinguish
// settings. Only an exact document hit takes priority over topic search.
func fileInQuestion(query string) string {
	if len(query) > 1024 || !strings.Contains(query, "/") {
		return ""
	}
	for _, field := range strings.Fields(query) {
		if !strings.Contains(field, "/") {
			continue
		}
		before, after, _ := strings.Cut(query, field)
		rest := before + after
		if constrainedTask.MatchString(rest) || strings.Contains(rest, "#") {
			return ""
		}
		raw := strings.TrimRight(field, "?,.")
		if len(raw) > 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
			raw = raw[1 : len(raw)-1]
		}
		name, _ := repositoryPath(raw)
		if strings.Contains(name, "/") && !strings.ContainsAny(name, "#`") {
			return name
		}
		break
	}
	return ""
}

// referenceFallback rejects a substring of a different file or work ID.
// Keep other search results as leads. A string such as SHA-256 may name
// a technical subject rather than a ticket.
func referenceFallback(query string, rows []model.Decision) []model.Decision {
	ref := strings.TrimSpace(query)
	boundary := `[^a-zA-Z0-9]`
	if _, explicit := repositoryPath(ref); explicit {
		boundary = `[^\pL\pN_./-]`
	}
	// A final period can end a sentence as well as begin a file suffix.
	exact := regexp.MustCompile(`(?i)(^|` + boundary + `)` + regexp.QuoteMeta(ref) + `($|` + boundary + `|\.(\s|$))`)
	needle := strings.ToLower(ref)
	return slices.DeleteFunc(rows, func(d model.Decision) bool {
		text := d.Outcome
		if d.Reasoning != nil {
			text += " " + *d.Reasoning
		}
		return strings.Contains(strings.ToLower(text), needle) && !exact.MatchString(text)
	})
}

// Only broaden prose. Leave quoted phrases, explicit search operators,
// exclusions, numeric constraints and code identifiers to literal search.
var constrainedTask = regexp.MustCompile("[0-9`\"_+*/=<>]|[.][[:alnum:]]|(?:^|\\s)-|\\b(?:AND|OR|NOT|NEAR)\\b|(?i:\\b(?:never|not|without|except|exclude|no)\\b|n['’]t\\b)")

func taskTerms(query string) []string {
	if len(query) > 2048 || len(strings.Fields(query)) < 2 || constrainedTask.MatchString(query) {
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
	if len(terms) < 2 {
		return nil
	}
	return terms
}

func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Prefer a decision about the subject to a passing reference in its
// rationale. Keep the database's feedback-aware order for direct matches.
// When all hits are indirect, use the first mention in the outcome as a
// tie-breaker. A lead is still a lead regardless of its position.
func promoteTopic(rows []model.Decision, terms []string) (partial bool) {
	if len(rows) == 0 || len(terms) == 0 {
		return false
	}
	best, most, earliest := 0, 0, math.MaxInt
	for i := range rows {
		tokens := words(rows[i].Outcome)
		count, first := 0, math.MaxInt
		for _, term := range terms {
			if pos := slices.Index(tokens, term); pos >= 0 {
				count++
				first = min(first, pos)
			}
		}
		if count > most || (count == most && first < earliest) {
			best, most, earliest = i, count, first
			if most == len(terms) {
				break
			}
		}
	}
	// Move only the leading hit, preserving the order of all other rows.
	if best > 0 {
		top := rows[best]
		copy(rows[1:], rows[:best])
		rows[0] = top
	}
	return most < len(terms)
}

// Require two distinct terms for short topics, three otherwise. In a larger
// candidate set, discount repeated boilerplate. A single common term
// may name the topic itself, so it still counts. An incidental
// match must not outweigh the actual subject of the request.
func taskMatches(results []model.SearchResult, terms []string, limit int) []model.Decision {
	type hit struct {
		decision       model.Decision
		overlap, title int
	}
	var hits []hit
	best := 0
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
		client, _ := r.Decision.AgentContext["client"].(map[string]any)
		task, _ := client["task"].(string)
		if task == "" {
			task, _ = r.Decision.AgentContext["task"].(string)
		}
		title := words(task)
		overlap, inTitle := 0, 0
		for i, term := range terms {
			inTask := slices.Contains(title, term)
			if inTask {
				inTitle++
			}
			if inTask || slices.Contains(tokens, term) {
				overlap++
				frequencies[i]++
			}
		}
		best = max(best, overlap)
		hits = append(hits, hit{r.Decision, overlap, inTitle})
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
	if len(terms) <= 3 {
		minimum = 2
	}
	if common >= 2 {
		minimum += common
	}
	// Keep backend order within each tier. When the task title confirms
	// the subject, keep additional leads even if the wording differs.
	var out, related []model.Decision
	for _, h := range hits {
		if h.overlap < minimum {
			continue
		}
		if h.overlap == best {
			out = append(out, h.decision)
		} else if common < 2 && h.title >= 2 {
			related = append(related, h.decision)
		}
	}
	promoteTopic(out, terms)
	out = append(out, related...)
	return out[:min(5, limit, len(out))]
}
