//go:build !lite

package conflicts

import (
	"regexp"
	"strings"

	"github.com/ashita-ai/akashi/internal/model"
)

// ticketRefPattern matches ticket references like ARD-958, ENG-42.
// The 3-letter prefix floor avoids accidental matches on 2-letter prefixes, and
// ticketPrefixDenyList excludes standard technical acronyms (SHA-256, UTF-8,
// GPT-5, ADR-017, RFC-7234, EAST-2, etc.) that look superficially like tickets.
var ticketRefPattern = regexp.MustCompile(`(?i)\b([A-Z]{3,10})-(\d+)\b`)

// ticketPrefixDenyList contains standard technical acronyms, protocol names,
// cloud/region prefixes, and document series that must never be extracted as
// Jira/Linear ticket IDs.
var ticketPrefixDenyList = map[string]bool{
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

// extractTicketRef returns the canonical ticket reference for a decision, or
// "" if none can be inferred. Checks three sources in priority order:
//
//  1. agent_context.task   — agent-supplied free text (most explicit)
//  2. agent_context.git_branch — e.g. "evanvolgas/ard-958-snapshot-errors"
//  3. outcome text         — e.g. "ARD-958 S2 implemented..."
//
// Returns the canonical uppercase form ("ARD-958"). When multiple references
// appear in the same source, returns the first match — agents conventionally
// place the primary ticket first.
//
// Used by isSameAgentSameTicketRefinement and isCrossAgentPrecedentRefinement
// to suppress false-positive contradictions when an agent refines a prior
// decision on the same ticket — either implicitly (same-agent, no
// supersedes_id link) or explicitly (cross-agent, precedent_ref set).
func extractTicketRef(d model.Decision) string {
	refs := extractTicketRefs(d)
	if len(refs) == 0 {
		return ""
	}
	return refs[0]
}

// extractTicketRefs returns every canonical ticket reference visible in a
// decision, deduplicated and ordered by source priority then occurrence.
// Sources are walked in the same priority order as extractTicketRef
// (task → branch → outcome); within a single source, references are returned
// in the order they appear.
//
// Used by structural pre-filters that need to compare *sets* of tickets
// across two decisions — e.g. the disjoint-ticket filter and the PR-series
// layer-marker filter both need to recognise that a single outcome can
// legitimately mention several tickets and we should not throw away the
// non-primary ones.
//
// Returns nil when nothing is extractable from any source.
func extractTicketRefs(d model.Decision) []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(s string) {
		for _, m := range allTicketRefs(s) {
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	add(nestedContextString(d.AgentContext, "task"))
	add(nestedContextString(d.AgentContext, "git_branch"))
	add(d.Outcome)
	return out
}

// allTicketRefs returns every canonical ticket reference found in s, in the
// order they appear, excluding technical acronyms in ticketPrefixDenyList.
// Duplicates within a single string are preserved here — callers that want set
// semantics should dedupe across sources.
func allTicketRefs(s string) []string {
	if s == "" {
		return nil
	}
	matches := ticketRefPattern.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []string
	for _, m := range matches {
		prefix := strings.ToUpper(m[1])
		if ticketPrefixDenyList[prefix] {
			continue
		}
		out = append(out, prefix+"-"+m[2])
	}
	return out
}

// matchTicketRef applies ticketRefPattern to s and returns the first canonical
// uppercase ticket reference (e.g. "ARD-958") that is not in
// ticketPrefixDenyList, or "" if none found.
func matchTicketRef(s string) string {
	refs := allTicketRefs(s)
	if len(refs) == 0 {
		return ""
	}
	return refs[0]
}

// explicitPRRefPattern matches explicitly labeled PR/issue references such as
// "PR #1539", "pull #42", "issue #123456".
var explicitPRRefPattern = regexp.MustCompile(`(?i)\b(?:pr|pull|merge|issue)\s*#([1-9]\d{1,6})\b`)

// prRefPattern matches bare pull-request / issue references embedded in free
// text, e.g. "#1539", "(#1543)", "#42". Guards against CSS hex colors and URL
// fragments:
//   - Requires start-of-string, whitespace, or opening/grouping punctuation
//     before "#" (rejects "color:#000000", "https://host#1234").
//   - Requires a non-zero leading digit and 2-5 digits total (rejects "#000",
//     "#000000", 6-digit numeric hex colors like "#123456", and single-digit
//     enumerations like "finding #3").
//   - Trailing \b rejects alphanumeric hex tokens like "#1a2b3c".
var prRefPattern = regexp.MustCompile(`(?:^|[\s(\[/,])#([1-9]\d{1,4})\b`)

// cssColorContextWords are immediately preceding tokens that indicate a bare
// "#NNN" token is a CSS hex color rather than a PR/issue number.
var cssColorContextWords = map[string]bool{
	"color": true, "background": true, "background-color": true,
	"border": true, "border-color": true, "fill": true, "stroke": true,
	"hex": true, "palette": true, "swatch": true,
}

func extractPRRefsFromText(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, m := range explicitPRRefPattern.FindAllStringSubmatch(s, -1) {
		out = append(out, "PR-"+m[1])
	}
	for _, idx := range prRefPattern.FindAllStringSubmatchIndex(s, -1) {
		matchStart := idx[0]
		digits := s[idx[2]:idx[3]]
		// Skip bare 3-digit numbers immediately following CSS color property words
		// (e.g., "color: #333", "background: #555").
		if len(digits) == 3 && precededByCSSColorWord(s[:matchStart]) {
			continue
		}
		out = append(out, "PR-"+digits)
	}
	return out
}

func precededByCSSColorWord(prefix string) bool {
	fields := strings.Fields(strings.ToLower(prefix))
	if len(fields) == 0 {
		return false
	}
	last := strings.Trim(fields[len(fields)-1], ":;,()[]{}\"'")
	return cssColorContextWords[last]
}

// prNumberDigits extracts the numeric run from the structured
// agent_context.pr_number field, which agents may send as "1539", "#1539", or
// "PR-1539" — none of which the "#"-anchored prRefPattern reliably matches.
// The structured field is already known to be a PR/issue identifier, so a bare
// digit run is a safe signal there (unlike free text).
var prNumberDigits = regexp.MustCompile(`\d{2,7}`)

// canonicalPRRef normalizes a structured pr_number value to the canonical
// "PR-<digits>" form, or "" when it carries no digit run of the expected length.
func canonicalPRRef(s string) string {
	digits := prNumberDigits.FindString(s)
	if digits == "" {
		return ""
	}
	return "PR-" + digits
}

// extractWorkItemRefs returns every work-item identifier visible in a decision:
// ticket references (canonical "ARD-958") AND pull-request / issue references
// (canonical "PR-1539"). PR refs are sourced first from the structured
// agent_context.pr_number (most reliable), then parsed from the task and outcome
// free text as a fallback — the live trail carries them almost entirely in
// outcome prose ("recommended not merging PR #1539 ...").
//
// Used only by isDisjointWorkItem (cloud scorer), which treats two
// work-item-scoped decisions about entirely different work items as
// non-contradictory. Deliberately separate from extractTicketRefs so the
// ticket-only refinement filters — which join on an *identical* ticket key —
// are unaffected by PR-number parsing. A missed reference only costs a
// suppression (the safe, under-suppressing direction), never a false one.
//
// Returns nil when nothing is extractable from any source.
func extractWorkItemRefs(d model.Decision) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(s string) {
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, t := range extractTicketRefs(d) {
		add(t)
	}
	add(canonicalPRRef(nestedContextString(d.AgentContext, "pr_number")))
	for _, src := range []string{
		nestedContextString(d.AgentContext, "task"),
		d.Outcome,
	} {
		for _, ref := range extractPRRefsFromText(src) {
			add(ref)
		}
	}
	return out
}

// resourceRefPattern matches the structured infrastructure-resource identifiers
// that dominate live incident-recovery traces — "connector_57a42328",
// "org_54b2e846". These are regular tokens (a fixed prefix + a hex run), not
// the free-text customer names ("Trellis", "Akkari") that an earlier note in
// isOperationalStateProgression deemed too fragile to parse: the prefix anchors
// the match and the 6+ hex-char floor rejects method names ("connector_reset" —
// "reset" is not a hex run) and short fields ("org_id"). Hex is canonicalized to
// lowercase so the two casings collide in the disjoint-set namespace.
var resourceRefPattern = regexp.MustCompile(`(?i)\b(connector|org)_([0-9a-f]{6,})\b`)

// extractResourceRefs returns every infrastructure-resource identifier visible
// in a decision: connector references (canonical "CONNECTOR-57a42328") and org
// references (canonical "ORG-54b2e846"), parsed from the task and outcome free
// text where live operational traces name them.
//
// Used only by isDisjointResource (cloud scorer), which treats two
// operational/investigation decisions about entirely different resources as
// non-contradictory. Kept separate from extractWorkItemRefs because the two
// signals key different filters and must not cross-contaminate: a PR number and
// a connector id are different identity namespaces. A missed reference only
// costs a suppression (the safe, under-suppressing direction), never a false
// one. Customer names are deliberately NOT parsed — an unbounded, drifting
// free-text vocabulary is exactly the fragile signal to avoid.
//
// Returns nil when nothing is extractable from any source.
func extractResourceRefs(d model.Decision) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(prefix, hex string) {
		ref := strings.ToUpper(prefix) + "-" + strings.ToLower(hex)
		if _, dup := seen[ref]; dup {
			return
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	for _, src := range []string{
		nestedContextString(d.AgentContext, "task"),
		d.Outcome,
	} {
		for _, m := range resourceRefPattern.FindAllStringSubmatch(src, -1) {
			add(m[1], m[2])
		}
	}
	return out
}
