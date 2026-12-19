package conflicts

import (
	"regexp"
	"strings"
	"unicode"
)

// bindingContradictionQualifiers marks tokens whose presence in the extra words
// of a longer binding value signals reversal, negation, restriction, or
// non-change rather than a harmless elaboration of the shorter value.
var bindingContradictionQualifiers = map[string]bool{
	"not": true, "no": true, "never": true, "none": true, "null": true,
	"nil": true, "false": true, "off": true, "disabled": true, "disable": true,
	"unchanged": true, "reverted": true, "revert": true, "without": true,
	"instead": true, "except": true, "unless": true, "removed": true,
	"remove": true, "dropped": true, "drop": true, "retired": true,
	"retire": true, "deprecated": true, "replaced": true, "replace": true,
	"only": true, "cannot": true, "cant": true, "dont": true, "wont": true,
	"blocked": true, "skipped": true, "skip": true, "avoid": true,
	"omit": true, "omitted": true, "exclude": true, "excluded": true,
	"disallowed": true, "forbidden": true, "prohibited": true,
}

// appendOnlyCounterSuffixes names final parameter-key segments that represent
// sequential document/catalog slots rather than shared configuration values.
// Two disjoint tickets adding section 22 and section 23 to REQUIREMENTS are
// appending sequential entries, not disputing a single setting.
var appendOnlyCounterSuffixes = map[string]bool{
	"section": true, "entry": true, "item": true, "finding": true,
	"adr": true, "chapter": true, "line": true, "row": true,
	"paragraph": true, "clause": true, "appendix": true,
}

var (
	bindingTicketRefRe = regexp.MustCompile(`(?i)\b([A-Z]{3,10})-(\d+)\b`)
	bindingTicketDeny  = map[string]bool{
		"UTF": true, "SHA": true, "ISO": true, "RFC": true, "ADR": true,
		"GPT": true, "AES": true, "RSA": true, "TLS": true, "ARM": true,
		"AMD": true, "HTTP": true, "HTTPS": true, "ERR": true, "CVE": true,
		"TCP": true, "UDP": true, "DNS": true, "SQL": true, "AWS": true,
		"GCP": true, "IAM": true, "KMS": true, "EBS": true, "RDS": true,
		"VPC": true, "EKS": true, "ECS": true, "SSH": true, "SSL": true,
		"JWT": true, "API": true, "URL": true, "URI": true, "SDK": true,
		"CLI": true, "CPU": true, "GPU": true, "RAM": true, "SSD": true,
		"ENV": true, "LOG": true, "UTC": true, "EOF": true, "OOM": true,
		"WAL": true, "LSN": true, "EAST": true, "WEST": true, "NORTH": true,
		"SOUTH": true, "BASE": true, "UUID": true, "JSON": true, "YAML": true,
		"HTML": true, "CSS": true, "GRPC": true, "OTEL": true,
	}
)

// IsNonContradictoryBindingMismatch reports whether two differing binding
// values on the same canonical parameter key are a known string-equality false
// positive that should not be forced into a deterministic binding_v1 conflict:
//
//  1. Typed unit equivalence: both values parse unambiguously to the same
//     physical quantity via exact rational arithmetic (e.g. "15s" vs "15000ms",
//     "5m" vs "300s", "1024 MiB" vs "1 GiB", "50%" vs "50.0%").
//  2. Prose elaboration: both values are multi-word prose, every token of the
//     shorter value appears in the longer value, and the extra tokens carry no
//     negation/reversal qualifiers and no numeric tokens (e.g. "lane F PLAN" vs
//     "PLAN with matviews declaration (lane F)").
//  3. Append-only counter across disjoint tickets: the parameter key ends in a
//     document-slot suffix (e.g. ".section", ".entry"), both values are plain
//     unsigned integers, and the two outcomes reference disjoint work tickets
//     (e.g. ARD-2471 adding REQUIREMENTS 22 vs ARD-2467 adding REQUIREMENTS 23).
//
// In Cloud mode, pairs skipped here are not added to bindingCollided, so they
// remain eligible for the LLM judge if semantically close.
func IsNonContradictoryBindingMismatch(paramKey, valA, valB, outcomeA, outcomeB string) bool {
	if TypedBindingValuesEquivalent(paramKey, valA, valB) {
		return true
	}
	if isProseElaborationMatch(valA, valB) {
		return true
	}
	return isAppendOnlyCounterCollision(paramKey, valA, valB, outcomeA, outcomeB)
}

func isProseElaborationMatch(a, b string) bool {
	toksA := bindingWordTokens(a)
	toksB := bindingWordTokens(b)
	if len(toksA) < 2 || len(toksB) < 2 || len(toksA) == len(toksB) {
		return false
	}
	shorter, longer := toksA, toksB
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	longSet := make(map[string]bool, len(longer))
	for _, t := range longer {
		longSet[t] = true
	}
	shortSet := make(map[string]bool, len(shorter))
	for _, t := range shorter {
		if !longSet[t] {
			return false
		}
		shortSet[t] = true
	}
	for _, t := range longer {
		if shortSet[t] {
			continue
		}
		if bindingContradictionQualifiers[t] || containsDigit(t) {
			return false
		}
	}
	return true
}

func isAppendOnlyCounterCollision(paramKey, valA, valB, outcomeA, outcomeB string) bool {
	if !isPlainUnsignedInt(strings.TrimSpace(valA)) || !isPlainUnsignedInt(strings.TrimSpace(valB)) {
		return false
	}
	lastDot := strings.LastIndexByte(paramKey, '.')
	suffix := paramKey
	if lastDot >= 0 {
		suffix = paramKey[lastDot+1:]
	}
	if !appendOnlyCounterSuffixes[suffix] {
		return false
	}
	refsA := extractBindingTicketRefs(outcomeA)
	refsB := extractBindingTicketRefs(outcomeB)
	if len(refsA) == 0 || len(refsB) == 0 {
		return false
	}
	for r := range refsA {
		if refsB[r] {
			return false
		}
	}
	return true
}

func bindingWordTokens(s string) []string {
	var out []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			out = append(out, buf.String())
			buf.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func containsDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func isPlainUnsignedInt(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractBindingTicketRefs(text string) map[string]bool {
	matches := bindingTicketRefRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make(map[string]bool, len(matches))
	for _, m := range matches {
		prefix := strings.ToUpper(m[1])
		if bindingTicketDeny[prefix] {
			continue
		}
		out[prefix+"-"+m[2]] = true
	}
	return out
}
