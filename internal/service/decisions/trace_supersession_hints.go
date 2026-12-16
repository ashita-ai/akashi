package decisions

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

const (
	sameAgentRevisionWindow = 2 * time.Hour
	maxBindingTraceWarnings = 3
)

var traceRevisionCues = map[string]bool{
	"updated": true, "update": true, "replaced": true, "replace": true,
	"reworked": true, "rework": true, "rewritten": true, "rewrite": true,
	"revised": true, "revise": true, "reverted": true, "revert": true,
	"shelved": true, "shelve": true, "paused": true, "retired": true,
	"retire": true, "superseded": true, "supersedes": true, "supersede": true,
	"switched": true, "changed": true, "rebased": true, "dropped": true,
}

var traceOverlapStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "into": true, "only": true, "using": true,
	"use": true, "used": true, "keep": true, "kept": true, "all": true,
	"not": true, "are": true, "was": true, "were": true, "has": true,
	"have": true, "had": true, "will": true, "would": true, "should": true,
	"can": true, "could": true, "but": true, "its": true, "our": true,
	"their": true, "then": true, "than": true, "when": true, "where": true,
	"which": true, "while": true, "over": true, "under": true, "after": true,
	"before": true, "about": true, "between": true, "through": true,
}

func isAutoHookTrace(agentContext map[string]any) bool {
	if agentContext == nil {
		return false
	}
	if src, ok := agentContext["source"].(string); ok && src == "auto-hook" {
		return true
	}
	if client, ok := agentContext["client"].(map[string]any); ok {
		if src, ok := client["source"].(string); ok && src == "auto-hook" {
			return true
		}
	}
	return false
}

// detectTraceSupersessionWarnings returns immediate, best-effort warnings when
// a newly recorded trace omits supersedes_id but collides with a live binding
// or looks like a rapid revision of the same agent's recent live decision.
// Lookups are read-only and never fail a committed trace.
func (s *Service) detectTraceSupersessionWarnings(
	ctx context.Context,
	orgID uuid.UUID,
	input TraceInput,
	decision model.Decision,
	binds []model.Binding,
) []string {
	if input.SupersedesID != nil || len(input.SupersedesIDs) > 0 || isAutoHookTrace(input.AgentContext) {
		return nil
	}

	warnedIDs := make(map[uuid.UUID]bool)
	warnings := s.detectBindingSupersessionWarnings(ctx, orgID, decision, binds, warnedIDs)

	// Same-agent rapid revision in the same project (no bindings required).
	if decision.AgentID == "" || decision.Project == nil || strings.TrimSpace(*decision.Project) == "" {
		return warnings
	}
	now := decision.TransactionTime
	if now.IsZero() {
		now = time.Now().UTC()
	}
	windowStart := now.Add(-sameAgentRevisionWindow)
	recent, _, err := s.db.GetDecisionsByAgent(ctx, orgID, decision.AgentID, 10, 0, &windowStart, nil)
	if err != nil {
		s.logger.Debug("trace: recent same-agent supersession warning lookup failed", "error", err, "decision_id", decision.ID)
		return warnings
	}

	hasCue := hasTraceRevisionCue(decision.Outcome)
	var best *model.Decision
	bestScore := 0.0
	for i := range recent {
		cand := recent[i]
		if cand.ID == decision.ID || cand.ValidTo != nil || warnedIDs[cand.ID] {
			continue
		}
		if cand.Project == nil || *cand.Project != *decision.Project {
			continue
		}
		shared, jaccard := outcomeTokenOverlap(decision.Outcome, cand.Outcome)
		matched := (shared >= 4 && jaccard >= 0.35) || (hasCue && shared >= 3 && jaccard >= 0.14)
		if !matched {
			continue
		}
		if jaccard > bestScore {
			bestScore = jaccard
			copyCand := cand
			best = &copyCand
		}
	}
	if best != nil {
		warnings = append(warnings, fmt.Sprintf(
			"This looks like a revision of your recent live decision %s (%q). If it replaces that decision, pass supersedes_id=%s so both do not remain open as a conflict.",
			best.ID, truncateTraceSnippet(best.Outcome, 80), best.ID,
		))
	}

	return warnings
}

func hasTraceRevisionCue(outcome string) bool {
	tokens := splitLowerAlphaNum(outcome)
	limit := min(len(tokens), 12)
	for i := range limit {
		if traceRevisionCues[tokens[i]] {
			return true
		}
	}
	return false
}

func outcomeTokenOverlap(a, b string) (shared int, jaccard float64) {
	setA := significantOutcomeTokens(a)
	setB := significantOutcomeTokens(b)
	if len(setA) == 0 || len(setB) == 0 {
		return 0, 0
	}
	for tok := range setA {
		if setB[tok] {
			shared++
		}
	}
	union := len(setA) + len(setB) - shared
	if union == 0 {
		return 0, 0
	}
	return shared, float64(shared) / float64(union)
}

func significantOutcomeTokens(text string) map[string]bool {
	raw := splitLowerAlphaNum(text)
	out := make(map[string]bool, len(raw))
	for _, tok := range raw {
		if len(tok) < 3 || traceOverlapStopwords[tok] || traceRevisionCues[tok] {
			continue
		}
		out[tok] = true
	}
	return out
}

func splitLowerAlphaNum(s string) []string {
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

func truncateTraceSnippet(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}
