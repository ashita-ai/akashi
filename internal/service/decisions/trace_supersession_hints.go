package decisions

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/compact"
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
	if input.SupersedesID != nil || len(input.SupersedesIDs) > 0 || model.IsAutoHook(input.AgentContext) {
		return nil
	}

	warnedIDs := make(map[uuid.UUID]bool)
	warnings := s.detectBindingSupersessionWarnings(ctx, orgID, decision, binds, warnedIDs)

	// Same-agent rapid revision in the same project (no bindings required).
	if decision.AgentID == "" || decision.Project == nil || strings.TrimSpace(*decision.Project) == "" {
		return warnings
	}
	terms, cue := revisionTerms(decision.Outcome)
	if len(terms) < 3 || (!cue && len(terms) < 4) {
		return warnings
	}
	now := decision.TransactionTime
	if now.IsZero() {
		now = time.Now().UTC()
	}
	windowStart := now.Add(-sameAgentRevisionWindow)
	// Limit within this project so a busy agent's other projects cannot
	// crowd out a revision. The hint never uses the full history count.
	recent, _, err := s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters: model.QueryFilters{AgentIDs: []string{decision.AgentID}, Project: decision.Project,
			TimeRange: &model.TimeRange{From: &windowStart, To: &now}},
		Limit: 10, SkipTotal: true,
	})
	if err != nil {
		s.logger.Debug("trace: recent same-agent supersession warning lookup failed", "error", err, "decision_id", decision.ID)
		return warnings
	}

	var best *model.Decision
	bestScore := 0.0
	for i := range recent {
		cand := &recent[i]
		if cand.ID == decision.ID || warnedIDs[cand.ID] || cand.ValidTo != nil || model.IsAutoHook(cand.AgentContext) {
			continue
		}
		if cand.AgentID != decision.AgentID || cand.Project == nil || *cand.Project != *decision.Project || cand.Outcome == decision.Outcome {
			continue
		}
		prior, _ := revisionTerms(cand.Outcome)
		shared := 0
		for term := range prior {
			if terms[term] {
				shared++
			}
		}
		overlap := float64(shared) / float64(len(terms)+len(prior)-shared)
		if overlap > bestScore && ((shared >= 4 && overlap >= .35) || (cue && shared >= 3 && overlap >= .14)) {
			bestScore, best = overlap, cand
		}
	}
	if best != nil {
		warnings = append(warnings, fmt.Sprintf(
			"Both decisions are active. This may revise %s (%q). Check which applies. Use supersedes_id=%s only for a complete replacement.",
			best.ID, compact.Truncate(strings.Join(strings.Fields(best.Outcome), " "), 80), best.ID,
		))
	}

	return warnings
}

func revisionTerms(text string) (map[string]bool, bool) {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	terms := make(map[string]bool, len(words))
	cue := false
	for i, word := range words {
		if traceRevisionCues[word] {
			if i < 12 {
				cue = true
			}
		} else if len(word) >= 3 && !traceOverlapStopwords[word] {
			terms[word] = true
		}
	}
	return terms, cue
}
