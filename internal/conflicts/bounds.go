package conflicts

import (
	"regexp"
	"strings"
)

// Keep scope words with the subject. Stripping "in production" or "per team"
// would make independent obligations look like contradictory assignments.
var intervalSubject = regexp.MustCompile(`^(?:keep|set|configure|constrain|choose|require|use|hold) (?:the |a )?(.+?) (between |at least |at most |more than |less than |above |below |at or above |at or below )(.+)$`)
var explicitCap = regexp.MustCompile(`^(?:cap (.+) at |limit (.+) to )(.+)$`)
var modalBound = regexp.MustCompile(`^(.+?) (must not exceed|must exceed|must lie in|to lie in|must fall between|must be|should be|to be) (.+)$`)

var identifierSetting = regexp.MustCompile(`^use (?:a value )?(.+) for ([a-z_][a-z0-9_.-]*)$`)
var namedLimit = regexp.MustCompile(`^(?:the )?(minimum|maximum)(?: allowed)? (?:value of )?(.+?) (?:is|must be) (.+)$`)
var intervalNotation = regexp.MustCompile(`^(?:a value )?(?:in )?(\[|\()([^,]+), *([^,]+)(\]|\))$`)

// parseProseBound recognizes a constraint that does not use the usual
// assignment separator. It never searches for a number inside a rationale.
func parseProseBound(text string) *setting {
	if m := identifierSetting.FindStringSubmatch(text); m != nil {
		return parseNumericConstraint(m[2], m[1])
	}
	if m := namedLimit.FindStringSubmatch(text); m != nil {
		op := ">="
		if m[1] == "maximum" {
			op = "<="
		}
		return numericSetting(m[2], m[3], op)
	}
	if m := modalBound.FindStringSubmatch(text); m != nil {
		subject := strings.TrimPrefix(m[1], "the ")
		switch m[2] {
		case "must not exceed":
			return numericSetting(subject, m[3], "<=")
		case "must exceed":
			return numericSetting(subject, m[3], ">")
		case "must fall between":
			return boundedSetting(subject, "between "+m[3])
		case "to be", "to lie in":
			verb, rest, ok := strings.Cut(subject, " ")
			if !ok || (verb != "require" && verb != "set" && verb != "configure") {
				return nil
			}
			subject = strings.TrimPrefix(rest, "the ")
		}
		return parseNumericConstraint(subject, m[3])
	}
	if m := intervalSubject.FindStringSubmatch(text); m != nil {
		if !strings.Contains(m[1], " and ") && !strings.HasSuffix(m[1], " for") && !strings.HasSuffix(m[1], " to") {
			return parseNumericConstraint(m[1], m[2]+m[3])
		}
	}
	if m := explicitCap.FindStringSubmatch(text); m != nil {
		return numericSetting(strings.TrimPrefix(m[1]+m[2], "the "), m[3], "<=")
	}

	return nil
}

func parseNumericConstraint(key, value string) *setting {
	if key == "" || strings.ContainsAny(key, "<>=!") {
		return nil
	}
	// A trailing scope narrows the named setting. Compare only to that
	// same scope and never discard a conditional tail.
	if amount, scope, ok := strings.Cut(value, " for "); ok {
		if scope == "" || strings.Contains(scope, " and ") || strings.ContainsAny(scope, ",;") {
			return nil
		}
		key += " for " + scope
		value = amount
	}
	if m := intervalNotation.FindStringSubmatch(value); m != nil {
		return intervalEndpoints(key, m[2], m[3], m[1] == "(", m[4] == ")")
	}
	if strings.Contains(value, " and ") || strings.Contains(value, " to ") {
		return boundedSetting(key, value)
	}
	return numericSetting(key, value, "")
}

// boundedSetting accepts inclusive limits only. A trailing unit may
// apply to both endpoints ("1 and 2 seconds"). If both are explicit,
// normalize them independently. Preserve the denominator on the key.
func boundedSetting(key, value string) *setting {
	if key == "" || strings.ContainsAny(key, "<>=!") {
		return nil
	}
	value = strings.TrimSuffix(strings.TrimSuffix(value, ", inclusive"), " inclusive")
	sep := " to "
	switch {
	case strings.HasPrefix(value, "between "):
		value, sep = strings.TrimPrefix(value, "between "), " and "
	case strings.HasPrefix(value, "at least "):
		value, sep = strings.TrimPrefix(value, "at least "), " and at most "
	default:
		value = strings.TrimPrefix(value, "from ")
	}
	left, right, ok := strings.Cut(value, sep)
	if !ok {
		return nil
	}
	return intervalEndpoints(key, left, right, false, false)
}

func intervalEndpoints(key, left, right string, minOpen, maxOpen bool) *setting {
	lo, hi := scalarSetting.FindStringSubmatch(left), scalarSetting.FindStringSubmatch(right)
	if lo == nil || hi == nil || lo[1] != "" || hi[1] != "" || lo[5] != "" || hi[5] != "" || lo[4] != "" {
		return nil
	}
	if lo[3] == "" {
		lo[3] = hi[3]
	}
	x, y := numericEndpoint(lo[2], lo[3]), numericEndpoint(hi[2], hi[3])
	if x == nil || y == nil || x.dimension != y.dimension {
		return nil
	}
	if order := x.minimum.Cmp(y.minimum); order > 0 || order == 0 && (minOpen || maxOpen) {
		return nil
	}
	x.key = key + hi[4]
	x.minOpen, x.maxOpen = minOpen, maxOpen
	x.maximum = y.minimum
	return x
}
