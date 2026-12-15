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
	subject   string
	action    string
	negative  bool
	recurring bool
	setting   *setting
}

type setting struct {
	key, dimension string
	literal        string // set only for identifier assignments such as DB_DRIVER=postgres
	// A missing endpoint is unbounded.
	minimum, maximum *big.Rat
	minOpen, maxOpen bool
}

// Only explicit assignments or bounds are comparable. Do not
// infer a setting from arbitrary numbers in a decision or its rationale.
var symbolicBound = regexp.MustCompile(`^([a-z_][a-z0-9_.-]*) *(<=|>=|<|>) *(.+)$`)
var namedAssignment = regexp.MustCompile(`^([a-z_][a-z0-9_.-]*) *= *([a-z_][a-z0-9_.-]*)$`)
var scalarSetting = regexp.MustCompile(`^(at least |at most |more than |less than |no greater than |over |under |above |below |greater than |fewer than |no more than |no less than |at or above |at or below |exactly )?([+-]?(?:[0-9]{1,16}(?:\.[0-9]{1,6})?|\.[0-9]{1,6})) ?(%|ms|s|m|h|microseconds?|milliseconds?|seconds?|minutes?|hours?|days?|weeks?|characters?|entries|pixels?|threads?|connections?|workers?|sockets?|requests?|messages?)?( per [a-z][a-z-]*(?: [a-z][a-z-]*){0,2}?)?( minimum| maximum)?$`)

func parseSetting(text string) *setting {
	body := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(text, "set "), "configure "), "pin ")
	// Restrict symbolic bounds to identifiers. A condition such as
	// "if queue > 5, ..." is not an assignment to the queue.
	if m := symbolicBound.FindStringSubmatch(body); m != nil {
		return numericSetting(m[1], m[3], m[2])
	}
	if strings.ContainsAny(text, "0123456789") && !strings.ContainsAny(text, "<>=!") {
		if constraint := parseProseBound(text); constraint != nil {
			return constraint
		}
	}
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
	if strings.HasPrefix(key, "keep ") {
		key = "retain " + strings.TrimPrefix(key, "keep ")
	}
	switch value {
	case "on", "true", "enabled":
		one := big.NewRat(1, 1)
		return &setting{key: key, dimension: "boolean", minimum: one, maximum: one}
	case "off", "false", "disabled":
		zero := big.NewRat(0, 1)
		return &setting{key: key, dimension: "boolean", minimum: zero, maximum: zero}
	}
	// Only '=' between two identifiers can select a named value.
	// "the service is running" is a report, not a configuration choice.
	if m := namedAssignment.FindStringSubmatch(body); m != nil {
		return &setting{key: m[1], dimension: "name", literal: m[2]}
	}
	return parseNumericConstraint(key, value)
}

func numericSetting(key, value, op string) *setting {
	match := scalarSetting.FindStringSubmatch(value)
	if match == nil || (match[1] != "" && match[5] != "") ||
		(op != "" && (match[1] != "" || match[5] != "")) {
		return nil
	}
	result := numericEndpoint(match[2], match[3])
	if result == nil {
		return nil
	}
	result.key = key + match[4]
	// The validation above guarantees at most one bound marker.
	switch op + match[1] + match[5] {
	case ">", "more than ", "above ", "over ", "greater than ":
		result.maximum, result.minOpen = nil, true
	case "<", "less than ", "below ", "under ", "fewer than ":
		result.minimum, result.maxOpen = nil, true
	case ">=", "no less than ", "at or above ", "at least ", " minimum":
		result.maximum = nil
	case "<=", "no greater than ", "no more than ", "at or below ", "at most ", " maximum":
		result.minimum = nil
	case "", "exactly ":
		// Exact equality keeps both endpoints.
	default:
		return nil
	}
	return result
}

func numericEndpoint(number, unit string) *setting {
	// Keep signs and leading decimal points (e.g. "-.5") on the value.
	// Exact decimal comparison avoids rounding both fractional durations
	// and counters larger than 2^53. The regexp bounds parsing work.
	n, ok := new(big.Rat).SetString(number)
	if !ok {
		return nil
	}
	if unit == "microsecond" || unit == "microseconds" {
		n.Quo(n, big.NewRat(1000, 1))
		unit = "duration"
	} else if millis := durationMillis(unit); millis != 0 {
		n.Mul(n, big.NewRat(millis, 1))
		unit = "duration"
	}
	return &setting{dimension: unit, minimum: n, maximum: n}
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
	case "week", "weeks":
		return 7 * 24 * 60 * 60 * 1000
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
	if x.dimension == "name" {
		return x.literal != y.literal
	}
	// Touching intervals overlap only if both admit the shared endpoint.
	before := func(a, b *setting) bool {
		if a.maximum == nil || b.minimum == nil {
			return false
		}
		cmp := a.maximum.Cmp(b.minimum)
		return cmp < 0 || cmp == 0 && (a.maxOpen || b.minOpen)
	}
	return before(x, y) || before(y, x)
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
	// Parse an upper bound before generic negation strips "not".
	if strings.Contains(d.subject, " must not exceed ") {
		if upper := parseSetting(d.subject); upper != nil {
			d.setting = upper
			return d
		}
	}
	if rest := prohibitedAction(head); rest != "" {
		d.subject = rest
		d.negative = true
	}
	for _, modal := range []string{"must", "should"} {
		if before, after, ok := strings.Cut(head, " "+modal+" always "); ok && !strings.HasPrefix(after, "not ") {
			d.subject = before + " " + modal + " " + after
		}
		for _, negation := range []string{" not ", " never ", "n't ", "n’t "} {
			if before, after, ok := strings.Cut(head, " "+modal+negation); ok && !strings.HasPrefix(after, "only ") {
				d.subject = before + " " + modal + " " + after
				d.negative = true
			}
		}
	}
	if d.negative || strings.HasPrefix(head, "always ") {
		d.subject, d.recurring = recurringSubject(d.subject)
	}
	if !d.negative {
		d.setting = parseSetting(d.subject)
	}
	verb, object, _ := strings.Cut(d.subject, " ")
	switch verb {
	case "enable", "disable":
		d.action = "enable"
		d.negative = d.negative != (verb == "disable")
	case "allow", "deny", "permit", "forbid", "prohibit", "disallow":
		d.action = "allow"
		d.negative = d.negative != (verb != "allow" && verb != "permit")
	}
	if d.action != "" {
		d.subject = object
	}
	return d
}

// Normalize frequency only for an explicit rule about a lifecycle event.
// "Never do X on every build" does not oppose an occasional/manual X.
// Keep any qualifier that could limit where or when the rule applies.
var recurringEvent = regexp.MustCompile(` (on|at|after|before) (?:every |each )?(startup|shutdown|boot|restart|build|deploy|deployment|login|logout|commit|merge|release|save|launch|request)\b`)
var expansion = regexp.MustCompile(`^ \(not (?:just|only) (?:at|on|before|after|during) [a-z -]+\)(?: to (?:avoid|ensure|prevent|keep|reduce|improve|backfill|support) [a-z -]+)?$`)
var limitingClause = regexp.MustCompile(`\b(if|unless|except|when|while|only|during|before|after|in|for|from|until|without)\b`)

func recurringSubject(subject string) (string, bool) {
	loc := recurringEvent.FindStringSubmatchIndex(subject)
	if loc == nil {
		return subject, false
	}
	tail := subject[loc[1]:]
	if tail != "" {
		// A parenthetical that explicitly broadens the rule is not a
		// condition. Do not drop arbitrary parentheticals or recipients.
		_, purpose, _ := strings.Cut(tail, ")")
		if !expansion.MatchString(tail) || limitingClause.MatchString(purpose) {
			return subject, true
		}
	}
	return subject[:loc[0]] + " " + subject[loc[2]:loc[3]] + " " + subject[loc[4]:loc[5]], true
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
	return false, a.action != "" || a.recurring || b.recurring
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
			// A trailing restriction can name an arbitrary cohort or day,
			// e.g. "weekends only" or "legacy tenants only".
			if strings.HasSuffix(tail, " only") {
				return text
			}
			switch word {
			case "if", "unless", "when", "for", "only", "on", "in", "except",
				"during", "after", "before", "until", "once", "while", "inside",
				"outside", "between", "from", "within", "without", "with", "under":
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
		label := i+1 < len(words) && strings.TrimRight(words[i+1], ",:") == "environment"
		if !label && i > 0 && words[i-1] != "in" && words[i-1] != "for" && words[i-1] != "on" && words[i-1] != "to" {
			continue
		}
		if !label && i == 0 && !strings.HasSuffix(word, ":") {
			continue
		}
		switch strings.TrimRight(word, ",:") {
		case "prod", "production":
			return "production"
		case "stage", "staging":
			return "staging"
		case "dev", "development":
			return "development"
		case "demo", "preview":
			return strings.TrimRight(word, ",:")
		case "test", "testing":
			return "test"
		}
	}
	return ""
}
