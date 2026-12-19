package conflicts

import (
	"fmt"
	"math/big"
	"strings"
	"unicode"

	"github.com/ashita-ai/akashi/internal/model"
)

// BindingValueKind classifies a parsed binding value at the probabilistic-to-
// deterministic membrane. Anything that does not unambiguously satisfy a typed
// grammar stays BindingValueRaw — parse, don't guess.
type BindingValueKind string

const (
	BindingValueRaw      BindingValueKind = "raw"
	BindingValueDuration BindingValueKind = "duration"
	BindingValueBytes    BindingValueKind = "bytes"
	BindingValuePercent  BindingValueKind = "percent"
)

// TypedBindingValue is the parsed intermediate representation of a binding
// value. Amount uses exact rational arithmetic (*big.Rat) in canonical base
// units (nanoseconds for durations, exact bytes for byte sizes, percentage
// points for percents) so comparisons never suffer IEEE-754 rounding drift.
type TypedBindingValue struct {
	Kind          BindingValueKind
	Amount        *big.Rat
	Unit          string
	AmbiguousUnit bool
	Raw           string
}

// Equal reports whether two typed values have the same non-raw kind and exact
// rational magnitude. Callers comparing values across a parameter should use
// TypedBindingValuesEquivalent so ambiguous units (like bare "m") are checked
// against the parameter namespace and the peer value.
func (v TypedBindingValue) Equal(other TypedBindingValue) bool {
	if v.Kind == BindingValueRaw || v.Kind != other.Kind {
		return false
	}
	if v.Amount == nil || other.Amount == nil {
		return false
	}
	return v.Amount.Cmp(other.Amount) == 0
}

// ParameterNamespace is the parsed canonical form of a binding parameter name.
type ParameterNamespace struct {
	Raw          string
	CanonicalKey string
	Segments     []string
	Scope        string
}

// BindingJoinStatus explains why two bindings joined as a conflict, agreed, or
// did not match.
type BindingJoinStatus string

const (
	JoinNoMatch                  BindingJoinStatus = "no_match"
	JoinEquivalentRaw            BindingJoinStatus = "equivalent_raw"
	JoinEquivalentTyped          BindingJoinStatus = "equivalent_typed"
	JoinNonContradictoryMismatch BindingJoinStatus = "non_contradictory_mismatch"
	JoinConflict                 BindingJoinStatus = "conflict"
)

// BindingJoinVerdict is the deterministic output of EvaluateBindingJoin.
type BindingJoinVerdict struct {
	Status       BindingJoinStatus
	ParameterKey string
	ValueA       TypedBindingValue
	ValueB       TypedBindingValue
}

const (
	maxTypedValueLen = 500
	maxDecimalDigits = 18
)

var (
	// Duration multipliers in exact nanoseconds.
	nsPerMicrosecond = big.NewInt(1_000)
	nsPerMillisecond = big.NewInt(1_000_000)
	nsPerSecond      = big.NewInt(1_000_000_000)
	nsPerMinute      = big.NewInt(60 * 1_000_000_000)
	nsPerHour        = big.NewInt(3600 * 1_000_000_000)
	nsPerDay         = big.NewInt(86400 * 1_000_000_000)
	nsPerWeek        = big.NewInt(7 * 86400 * 1_000_000_000)

	// Exact byte multipliers. SI (powers of 1000) and IEC (powers of 1024) are
	// deliberately distinct so 1 GB (1000^3) != 1 GiB (1024^3).
	bytesOne = big.NewInt(1)
	bytesKB  = big.NewInt(1_000)
	bytesMB  = big.NewInt(1_000_000)
	bytesGB  = big.NewInt(1_000_000_000)
	bytesTB  = big.NewInt(1_000_000_000_000)
	bytesPB  = big.NewInt(1_000_000_000_000_000)
	bytesKiB = big.NewInt(1 << 10)
	bytesMiB = big.NewInt(1 << 20)
	bytesGiB = big.NewInt(1 << 30)
	bytesTiB = big.NewInt(1 << 40)
	bytesPiB = big.NewInt(1 << 50)
)

// durationParameterSuffixes names canonical parameter-key suffixes that
// unambiguously denote a duration, allowing bare "m" (otherwise ambiguous
// between minutes, meters, and millions) to resolve as minutes.
var durationParameterSuffixes = map[string]bool{
	"timeout": true, "ttl": true, "interval": true, "delay": true,
	"window": true, "backoff": true, "period": true, "duration": true,
	"age": true, "retention": true, "grace": true, "expiry": true,
	"expiration": true, "cooldown": true, "latency": true, "deadline": true,
	"lease": true, "heartbeat": true, "poll": true, "refresh": true,
	"keepalive": true, "wait": true, "sleep": true, "maxage": true,
}

// ParseParameterNamespace parses a binding parameter name in a single pass,
// rejecting control characters, empty scopes, and unbalanced brackets before
// delegating canonicalization to model.Binding.
func ParseParameterNamespace(raw string) (ParameterNamespace, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParameterNamespace{}, fmt.Errorf("binding namespace: parameter is required")
	}
	if err := validateNamespaceSyntax(trimmed); err != nil {
		return ParameterNamespace{}, err
	}

	probe := model.Binding{Parameter: trimmed, Value: "x"}
	if err := probe.Canonicalize(); err != nil {
		return ParameterNamespace{}, err
	}

	key := probe.ParameterKey
	var scope string
	base := key
	if idx := strings.IndexByte(key, '['); idx >= 0 && strings.HasSuffix(key, "]") {
		base = key[:idx]
		scope = key[idx+1 : len(key)-1]
	}
	var segments []string
	for _, seg := range strings.Split(base, ".") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if len(segments) == 0 {
		return ParameterNamespace{}, fmt.Errorf("binding namespace: parameter %q has no segments", raw)
	}
	return ParameterNamespace{
		Raw:          trimmed,
		CanonicalKey: key,
		Segments:     segments,
		Scope:        scope,
	}, nil
}

func validateNamespaceSyntax(s string) error {
	var inSquare, inAngle bool
	squareStart, angleStart := -1, -1
	for i, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("binding namespace: control character in %q", s)
		}
		switch r {
		case '[':
			if inSquare || inAngle {
				return fmt.Errorf("binding namespace: nested or repeated '[' in %q", s)
			}
			inSquare = true
			squareStart = i
		case ']':
			if !inSquare {
				return fmt.Errorf("binding namespace: unmatched ']' in %q", s)
			}
			if i == squareStart+1 {
				return fmt.Errorf("binding namespace: empty scope '[]' in %q", s)
			}
			inSquare = false
		case '<':
			if inAngle || inSquare {
				return fmt.Errorf("binding namespace: nested '<' in %q", s)
			}
			inAngle = true
			angleStart = i
		case '>':
			if !inAngle {
				return fmt.Errorf("binding namespace: unmatched '>' in %q", s)
			}
			if i == angleStart+1 {
				return fmt.Errorf("binding namespace: empty template '<>' in %q", s)
			}
			inAngle = false
		}
	}
	if inSquare {
		return fmt.Errorf("binding namespace: unclosed '[' in %q", s)
	}
	if inAngle {
		return fmt.Errorf("binding namespace: unclosed '<' in %q", s)
	}
	return nil
}

// ParseTypedBindingValue parses raw into a TypedBindingValue in a single pass.
// Only values with explicit, unambiguous units (durations, byte sizes, or
// percentages) are promoted out of BindingValueRaw. Bare numbers, booleans,
// and prose stay raw so untyped settings are never conflated by guesswork.
func ParseTypedBindingValue(raw string) TypedBindingValue {
	trimmed := strings.TrimSpace(raw)
	rawVal := TypedBindingValue{Kind: BindingValueRaw, Raw: trimmed}
	if trimmed == "" || len(trimmed) > maxTypedValueLen {
		return rawVal
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return rawVal
		}
	}

	// Try compound Go-style durations first (e.g. "1h30m", "2m 15s").
	if dur, ok := parseCompoundDuration(trimmed); ok {
		return dur
	}

	// Single signed decimal + optional single space + explicit unit.
	numStr, rest, ok := scanSignedDecimal(trimmed)
	if !ok || rest == "" {
		return rawVal
	}
	if rest[0] == ' ' {
		rest = rest[1:]
		if rest == "" || rest[0] == ' ' {
			return rawVal
		}
	}
	unit := rest

	rat, ok := new(big.Rat).SetString(numStr)
	if !ok {
		return rawVal
	}

	if mult, ambig, ok := durationUnitMultiplier(unit); ok {
		amt := new(big.Rat).Mul(rat, new(big.Rat).SetInt(mult))
		return TypedBindingValue{
			Kind:          BindingValueDuration,
			Amount:        amt,
			Unit:          unit,
			AmbiguousUnit: ambig,
			Raw:           trimmed,
		}
	}

	if mult, ok := byteSizeUnitMultiplier(unit); ok {
		if rat.Sign() < 0 {
			return rawVal
		}
		amt := new(big.Rat).Mul(rat, new(big.Rat).SetInt(mult))
		return TypedBindingValue{
			Kind:   BindingValueBytes,
			Amount: amt,
			Unit:   unit,
			Raw:    trimmed,
		}
	}

	if isPercentUnit(unit) {
		return TypedBindingValue{
			Kind:   BindingValuePercent,
			Amount: rat,
			Unit:   unit,
			Raw:    trimmed,
		}
	}

	return rawVal
}

// TypedBindingValuesEquivalent reports whether valA and valB represent the
// exact same physical quantity on paramKey. It is symmetric and conservative:
//   - Both sides must parse to the same non-raw BindingValueKind.
//   - Bare "m" (ambiguous between minutes, meters, and millions) is accepted as
//     minutes only when paired with an unambiguous duration unit (e.g. "300s")
//     or when paramKey ends in a duration-indicating segment (e.g. ".ttl").
//   - Exact rational equality is required (no tolerance rounding).
func TypedBindingValuesEquivalent(paramKey, valA, valB string) bool {
	a := ParseTypedBindingValue(valA)
	b := ParseTypedBindingValue(valB)
	if a.Kind == BindingValueRaw || a.Kind != b.Kind {
		return false
	}
	if a.Kind == BindingValueDuration && a.AmbiguousUnit && b.AmbiguousUnit && !isDurationParameterKey(paramKey) {
		return false
	}
	return a.Equal(b)
}

// EvaluateBindingJoin evaluates two bindings under the deterministic conflict-
// join contract. Both bindings are canonicalized; if their canonical parameter
// keys differ, JoinNoMatch is returned. Otherwise, raw equality, typed unit
// equality, and non-contradictory mismatch guards are evaluated in order.
func EvaluateBindingJoin(a, b model.Binding, outcomeA, outcomeB string) (BindingJoinVerdict, error) {
	ca := a
	if err := ca.Canonicalize(); err != nil {
		return BindingJoinVerdict{}, fmt.Errorf("binding A: %w", err)
	}
	cb := b
	if err := cb.Canonicalize(); err != nil {
		return BindingJoinVerdict{}, fmt.Errorf("binding B: %w", err)
	}
	va := ParseTypedBindingValue(ca.Value)
	vb := ParseTypedBindingValue(cb.Value)

	if ca.ParameterKey != cb.ParameterKey {
		return BindingJoinVerdict{
			Status: JoinNoMatch,
			ValueA: va,
			ValueB: vb,
		}, nil
	}
	verdict := BindingJoinVerdict{
		ParameterKey: ca.ParameterKey,
		ValueA:       va,
		ValueB:       vb,
	}
	if ca.ComparisonValueKey() == cb.ComparisonValueKey() {
		verdict.Status = JoinEquivalentRaw
		return verdict, nil
	}
	if TypedBindingValuesEquivalent(ca.ParameterKey, ca.Value, cb.Value) {
		verdict.Status = JoinEquivalentTyped
		return verdict, nil
	}
	if IsNonContradictoryBindingMismatch(ca.ParameterKey, ca.Value, cb.Value, outcomeA, outcomeB) {
		verdict.Status = JoinNonContradictoryMismatch
		return verdict, nil
	}
	verdict.Status = JoinConflict
	return verdict, nil
}

func isDurationParameterKey(paramKey string) bool {
	if paramKey == "" {
		return false
	}
	// Strip optional bracketed scope: "cache.ttl[us.east]" -> "cache.ttl".
	if idx := strings.IndexByte(paramKey, '['); idx >= 0 {
		paramKey = paramKey[:idx]
	}
	lastDot := strings.LastIndexByte(paramKey, '.')
	suffix := paramKey
	if lastDot >= 0 {
		suffix = paramKey[lastDot+1:]
	}
	return durationParameterSuffixes[strings.ToLower(suffix)]
}

// parseCompoundDuration parses multi-component durations such as "1h30m",
// "2m15s", or "1h 30m 500ms". Requires at least two components in strictly
// decreasing unit order (so "5m" goes through the single-unit path and retains
// its AmbiguousUnit marker).
func parseCompoundDuration(s string) (TypedBindingValue, bool) {
	rest := s
	neg := false
	if strings.HasPrefix(rest, "-") {
		neg = true
		rest = rest[1:]
	} else if strings.HasPrefix(rest, "+") {
		rest = rest[1:]
	}
	if rest == "" {
		return TypedBindingValue{}, false
	}

	total := new(big.Rat)
	var prevMult *big.Int
	components := 0

	for rest != "" {
		if components > 0 && rest[0] == ' ' {
			rest = rest[1:]
			if rest == "" || rest[0] == ' ' {
				return TypedBindingValue{}, false
			}
		}
		numStr, afterNum, ok := scanUnsignedDecimal(rest)
		if !ok || afterNum == "" {
			return TypedBindingValue{}, false
		}
		unitStr, afterUnit := scanUnitLetters(afterNum)
		if unitStr == "" {
			return TypedBindingValue{}, false
		}
		mult, _, ok := durationUnitMultiplier(unitStr)
		if !ok {
			return TypedBindingValue{}, false
		}
		if prevMult != nil && mult.Cmp(prevMult) >= 0 {
			// Require strictly decreasing units (e.g. h -> m -> s -> ms) to
			// reject duplicate or malformed tokens like "1s2s" or "1ms2h".
			return TypedBindingValue{}, false
		}
		rat, ok := new(big.Rat).SetString(numStr)
		if !ok {
			return TypedBindingValue{}, false
		}
		total.Add(total, new(big.Rat).Mul(rat, new(big.Rat).SetInt(mult)))
		prevMult = mult
		components++
		rest = afterUnit
	}

	if components < 2 {
		return TypedBindingValue{}, false
	}
	if neg {
		total.Neg(total)
	}
	return TypedBindingValue{
		Kind:          BindingValueDuration,
		Amount:        total,
		Unit:          "compound",
		AmbiguousUnit: false,
		Raw:           s,
	}, true
}

func scanSignedDecimal(s string) (num string, rest string, ok bool) {
	if s == "" {
		return "", s, false
	}
	i := 0
	if s[0] == '+' || s[0] == '-' {
		i = 1
	}
	unsigned, after, ok := scanUnsignedDecimal(s[i:])
	if !ok {
		return "", s, false
	}
	return s[:i] + unsigned, after, true
}

func scanUnsignedDecimal(s string) (num string, rest string, ok bool) {
	i := 0
	intDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		intDigits++
		if intDigits > maxDecimalDigits {
			return "", s, false
		}
	}
	fracDigits := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			fracDigits++
			if fracDigits > maxDecimalDigits {
				return "", s, false
			}
		}
		if fracDigits == 0 {
			return "", s, false
		}
	}
	if intDigits == 0 && fracDigits == 0 {
		return "", s, false
	}
	return s[:i], s[i:], true
}

func scanUnitLetters(s string) (unit string, rest string) {
	i := 0
	for i < len(s) {
		if s[i] == ' ' || (s[i] >= '0' && s[i] <= '9') || s[i] == '.' {
			break
		}
		i++
	}
	return s[:i], s[i:]
}

func durationUnitMultiplier(unit string) (mult *big.Int, ambiguous bool, ok bool) {
	// Keep case-sensitive check for bare "M" (often Mega/months, never minutes).
	if unit == "M" {
		return nil, false, false
	}
	switch strings.ToLower(unit) {
	case "ns", "nsec", "nsecs", "nanosecond", "nanoseconds":
		return nsPerUnit(1), false, true
	case "us", "µs", "μs", "usec", "usecs", "microsecond", "microseconds":
		return nsPerMicrosecond, false, true
	case "ms", "msec", "msecs", "millisecond", "milliseconds":
		return nsPerMillisecond, false, true
	case "s", "sec", "secs", "second", "seconds":
		return nsPerSecond, false, true
	case "min", "mins", "minute", "minutes":
		return nsPerMinute, false, true
	case "m":
		return nsPerMinute, true, true
	case "h", "hr", "hrs", "hour", "hours":
		return nsPerHour, false, true
	case "d", "day", "days":
		return nsPerDay, false, true
	case "w", "wk", "wks", "week", "weeks":
		return nsPerWeek, false, true
	default:
		return nil, false, false
	}
}

func nsPerUnit(n int64) *big.Int {
	return big.NewInt(n)
}

func byteSizeUnitMultiplier(unit string) (*big.Int, bool) {
	// Reject bare lowercase "b" and mixed-case SI bit symbols ("Kb", "Mb",
	// "Gb", "Tb", "Pb") so bit rates/sizes are never confused with bytes.
	switch unit {
	case "B", "byte", "bytes", "Byte", "Bytes":
		return bytesOne, true
	case "KB", "kB", "kb", "kilobyte", "kilobytes":
		return bytesKB, true
	case "MB", "mb", "megabyte", "megabytes":
		return bytesMB, true
	case "GB", "gb", "gigabyte", "gigabytes":
		return bytesGB, true
	case "TB", "tb", "terabyte", "terabytes":
		return bytesTB, true
	case "PB", "pb", "petabyte", "petabytes":
		return bytesPB, true
	case "KiB", "kib", "kibibyte", "kibibytes":
		return bytesKiB, true
	case "MiB", "mib", "mebibyte", "mebibytes":
		return bytesMiB, true
	case "GiB", "gib", "gibibyte", "gibibytes":
		return bytesGiB, true
	case "TiB", "tib", "tebibyte", "tebibytes":
		return bytesTiB, true
	case "PiB", "pib", "pebibyte", "pebibytes":
		return bytesPiB, true
	default:
		return nil, false
	}
}

func isPercentUnit(unit string) bool {
	switch strings.ToLower(unit) {
	case "%", "pct", "percent":
		return true
	default:
		return false
	}
}
