package conflicts

import (
	"math/big"
	"regexp"
	"strings"
)

// directive recognizes a narrow class of statements where changing one token
// can reverse the instruction without materially changing the embedding.
// Its subject includes qualifiers, so "enable A" cannot oppose "disable B".
type directive struct {
	subject  string
	action   string
	negative bool
	setting  *setting
}

type setting struct {
	key, dimension string
	// Inclusive endpoints. A missing endpoint is unbounded.
	minimum, maximum *big.Rat
}

// Only explicit assignments or one-sided constraints are comparable. Do not
// infer a setting from arbitrary numbers in a decision or its rationale.
var scalarSetting = regexp.MustCompile(`^(at least |at most )?([0-9]{1,16}(?:\.[0-9]{1,6})?) ?(%|ms|s|m|h|milliseconds?|seconds?|minutes?|hours?|days?)?( per [a-z][a-z-]*)?( minimum| maximum)?$`)

func parseSetting(text string) *setting {
	body := strings.TrimPrefix(strings.TrimPrefix(text, "set "), "configure ")
	var key, value string
	for _, sep := range []string{"=", " must be ", " should be ", " is ", " to ", " for "} {
		if sep == " to " && body == text {
			continue
		}
		if sep == " for " && !strings.HasPrefix(body, "retain ") && !strings.HasPrefix(body, "keep ") {
			continue
		}
		if k, v, ok := strings.Cut(body, sep); ok {
			key, value = strings.TrimSpace(k), strings.TrimSpace(v)
			break
		}
	}
	if key == "" || strings.ContainsAny(key, "<>=!") {
		return nil
	}
	key = strings.TrimPrefix(key, "the ")
	switch value {
	case "on", "true", "enabled":
		one := big.NewRat(1, 1)
		return &setting{key, "boolean", one, one}
	case "off", "false", "disabled":
		zero := big.NewRat(0, 1)
		return &setting{key, "boolean", zero, zero}
	}
	match := scalarSetting.FindStringSubmatch(value)
	if match == nil || (match[1] != "" && match[5] != "") {
		return nil
	}
	number, unit := match[2], match[3]
	// Exact decimal comparison avoids rounding both fractional durations
	// and counters larger than 2^53. The regexp bounds parsing work.
	n, ok := new(big.Rat).SetString(number)
	if !ok {
		return nil
	}
	if millis := durationMillis(unit); millis != 0 {
		n.Mul(n, big.NewRat(millis, 1))
		unit = "duration"
	}
	result := &setting{key + match[4], unit, n, n}
	switch {
	case match[1] == "at least " || match[5] == " minimum":
		result.maximum = nil
	case match[1] == "at most " || match[5] == " maximum":
		result.minimum = nil
	}
	return result
}

func durationMillis(unit string) int64 {
	switch unit {
	case "ms", "millisecond", "milliseconds":
		return 1
	case "s", "second", "seconds":
		return 1000
	case "m", "minute", "minutes":
		return 60 * 1000
	case "h", "hour", "hours":
		return 60 * 60 * 1000
	case "day", "days":
		return 24 * 60 * 60 * 1000
	default:
		return 0
	}
}

func disjointSettings(x, y *setting) bool {
	if x.key != y.key || x.dimension != y.dimension {
		return false
	}
	return x.maximum != nil && y.minimum != nil && x.maximum.Cmp(y.minimum) < 0 ||
		y.maximum != nil && x.minimum != nil && y.maximum.Cmp(x.minimum) < 0
}

func normalizeInstruction(raw string) string {
	return strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(raw)), " "), ".!")
}

func parseDirective(text string) directive {
	if strings.HasSuffix(text, "?") {
		return directive{}
	}
	// Keep rationale out of the equality check. Do not discard a subject,
	// scope or condition in the instruction itself.
	head := instructionHead(text)
	d := directive{subject: strings.TrimPrefix(head, "always ")}
	if rest := prohibitedAction(head); rest != "" {
		d.subject = rest
		d.negative = true
	}
	for _, modal := range []string{"must", "should"} {
		for _, negation := range []string{" not ", " never ", "n't ", "n’t "} {
			if before, after, ok := strings.Cut(head, " "+modal+negation); ok && !strings.HasPrefix(after, "only ") {
				d.subject = before + " " + modal + " " + after
				d.negative = true
			}
		}
	}
	if !d.negative {
		d.setting = parseSetting(d.subject)
	}
	verb, object, _ := strings.Cut(d.subject, " ")
	switch verb {
	case "enable", "disable":
		d.action = "enable"
		d.negative = d.negative != (verb == "disable")
	case "allow", "deny", "permit", "forbid":
		d.action = "allow"
		d.negative = d.negative != (verb == "deny" || verb == "forbid")
	}
	if d.action != "" {
		d.subject = object
	}
	return d
}

// compareDirectives distinguishes a definite contradiction, an agreement
// or independently scoped settings, and an unknown that needs other signals.
func compareDirectives(a, b directive) (opposed, known bool) {
	if x, y := a.setting, b.setting; x != nil && y != nil {
		return disjointSettings(x, y), true
	}
	if a.subject == "" || b.subject == "" || a.action != b.action {
		return false, false
	}
	if a.subject == b.subject && (a.negative || b.negative || a.action != "") {
		return a.negative != b.negative, true
	}
	// Both are explicit toggles or access rules with different targets.
	return false, a.action != ""
}

// explicitlyOppose is deliberately limited to whole instructions. A partial
// match inside a longer decision still goes through normal candidate ranking.
func explicitlyOppose(a, b string) bool {
	a, b = normalizeInstruction(a), normalizeInstruction(b)
	if !sameEnvironment(instructionEnvironment(a), instructionEnvironment(b)) {
		return false
	}
	opposed, _ := compareDirectives(parseDirective(a), parseDirective(b))
	return opposed
}

func sameEnvironment(a, b string) bool {
	return a == "" || b == "" || a == b
}

// A rationale may vary between otherwise identical commands. Retain trailing
// conditions because different conditions can make opposite actions compatible.
func instructionHead(text string) string {
	for _, sep := range []string{" — ", " - "} {
		if head, tail, ok := strings.Cut(text, sep); ok {
			word, _, _ := strings.Cut(tail, " ")
			switch word {
			case "if", "unless", "when", "for", "only", "on", "in", "except", "during", "after", "before":
				return text
			}
			return head
		}
	}
	return text
}

func prohibitedAction(head string) string {
	for _, prefix := range []string{"do not ", "don't ", "don’t ", "never "} {
		if rest, ok := strings.CutPrefix(head, prefix); ok && !strings.HasPrefix(rest, "only ") {
			return rest
		}
	}
	return ""
}

// Normalize labels and quantifiers only to recognize compatible prohibitions.
// "Never run migrations on deploy" and "Policy: Do not run migrations on
// every deploy" may differ in strength, but can both be followed.
func prohibitionKey(text string) string {
	head := instructionHead(text)
	if _, body, ok := strings.Cut(head, ": "); ok {
		head = body
	}
	return strings.ReplaceAll(prohibitedAction(head), " on every ", " on ")
}

func instructionEnvironment(text string) string {
	words := strings.Fields(text)
	for i, word := range words {
		if i > 0 && words[i-1] != "in" && words[i-1] != "for" && words[i-1] != "on" {
			continue
		}
		if i == 0 && !strings.HasSuffix(word, ":") {
			continue
		}
		switch strings.TrimRight(word, ",:") {
		case "prod", "production":
			return "production"
		case "stage", "staging":
			return "staging"
		case "dev", "development":
			return "development"
		case "test", "testing":
			return "test"
		}
	}
	return ""
}
