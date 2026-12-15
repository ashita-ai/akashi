// Package compact provides shared compaction functions for reducing decision
// and conflict payloads. Used by both the MCP tool layer and the HTTP API
// when callers request format=concise.
package compact

import (
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// MaxCompactReasoning is the character limit for reasoning/outcome fields in compact format.
const MaxCompactReasoning = 200

// setIfPresent sets m[key] = *ptr when ptr is non-nil.
func setIfPresent[T any](m map[string]any, key string, ptr *T) {
	if ptr != nil {
		m[key] = *ptr
	}
}

// Decision returns a minimal representation of a decision.
// Drops internal bookkeeping (content_hash, transaction_time, valid_from/to,
// completeness_score, org_id, run_id, metadata, embedding fields) that agents don't act on.
// Includes consensus scoring and outcome signals when populated.
func Decision(d model.Decision) map[string]any {
	m := map[string]any{
		"id":              d.ID,
		"agent_id":        d.AgentID,
		"decision_type":   d.DecisionType,
		"outcome":         d.Outcome,
		"confidence":      d.Confidence,
		"created_at":      d.CreatedAt,
		"agreement_count": d.AgreementCount,
		"conflict_count":  d.ConflictCount,
	}
	if d.Reasoning != nil && *d.Reasoning != "" {
		m["reasoning"] = Truncate(*d.Reasoning, MaxCompactReasoning)
	}
	if d.PrecedentRef != nil {
		m["precedent_ref"] = d.PrecedentRef
		if d.PrecedentReason != nil && *d.PrecedentReason != "" {
			m["precedent_reason"] = *d.PrecedentReason
		}
	}
	setIfPresent(m, "session_id", d.SessionID)

	// Prefer the same normalized fields used for filtering. MCP traces put
	// caller and client information in separate namespaces. Older records
	// can still carry flat string fields. Never copy arbitrary context.
	server, _ := d.AgentContext["server"].(map[string]any)
	client, _ := d.AgentContext["client"].(map[string]any)
	attribution := func(key string, normalized *string, sources ...map[string]any) {
		if normalized != nil && *normalized != "" {
			m[key] = *normalized
			return
		}
		for _, source := range sources {
			if value, ok := source[key].(string); ok && value != "" {
				m[key] = Truncate(value, MaxCompactReasoning)
				return
			}
		}
	}
	attribution("project", d.Project, client, server, d.AgentContext)
	attribution("tool", d.Tool, server, d.AgentContext)
	attribution("model", d.Model, client, server, d.AgentContext)
	attribution("task", nil, client, d.AgentContext)

	// Consensus weight: [0.5, 1.0]; only include when there's meaningful data.
	if cw := model.ComputeConsensusWeight(d.AgreementCount, d.ConflictCount); cw != nil {
		m["consensus_weight"] = *cw
	}

	if d.AssessmentUnavailable {
		m["assessment_unavailable"] = true
	}
	// Assessment summary: explicit correctness feedback from agents.
	if d.AssessmentSummary != nil && d.AssessmentSummary.Total > 0 {
		a := d.AssessmentSummary
		m["assessment_summary"] = map[string]any{
			"total":             a.Total,
			"correct":           a.Correct,
			"incorrect":         a.Incorrect,
			"partially_correct": a.PartiallyCorrect,
		}
	}

	// Outcome-based context note (rule-based, not LLM).
	if note := GenerateContextNote(d); note != "" {
		m["context_note"] = note
	}

	return m
}

// GenerateContextNote produces a human-readable signal note for a decision.
// Rules are evaluated in priority order; first match wins. Returns "" when no rule fires.
// A recorded loss must remain visible even when the decision was popular.
func GenerateContextNote(d model.Decision) string {
	if d.Outcome == model.ErasedSentinel {
		return ""
	}
	vel := d.SupersessionVelocityHours

	if d.ConflictFate.Lost > 0 {
		return fmt.Sprintf("Overridden in %d conflict resolution(s).", d.ConflictFate.Lost)
	}

	if d.ConflictFate.ResolvedNoWinner > 0 {
		return "A conflict closed without a winner. Verify the applicable rule before using this decision."
	}

	if d.AssessmentUnavailable {
		return "Feedback unavailable. Verify the decision before relying on it."
	}
	if a := d.AssessmentSummary; a != nil && a.Total > 0 {
		switch {
		case a.Incorrect > a.Total/2:
			return fmt.Sprintf("Assessed incorrect by %d of %d agent(s) — review carefully.", a.Incorrect, a.Total)
		case a.PartiallyCorrect == a.Total:
			return "Assessed partially correct. Verify which parts still apply."
		case a.NeedsReview():
			return "Feedback is mixed. Verify the disputed details before acting."
		case a.Total >= 2 && !d.ConflictCitationBlocked:
			return fmt.Sprintf("Assessed correct by %d of %d agent(s).", a.Correct, a.Total)
		}
	}

	// Keep warnings derived from visible evidence, but never describe a
	// hidden pair or promote a decision whose citation is blocked.
	if d.ConflictCitationBlocked {
		return ""
	}
	switch {
	case vel != nil && *vel < 0:
		return "The replacement has an earlier effective date. Check the revision history."
	case vel != nil && *vel < 48 && d.PrecedentCitationCount == 0:
		return fmt.Sprintf("Revised within %.0fh and never cited as precedent — treat with caution.", *vel)

	case vel == nil && d.PrecedentCitationCount >= 2:
		return fmt.Sprintf("Never superseded. Cited as precedent %d times.", d.PrecedentCitationCount)

	case vel == nil && d.ConflictFate.Won >= 1:
		return fmt.Sprintf("Never superseded. Won %d conflict resolution(s).", d.ConflictFate.Won)

	case vel != nil && *vel > 720: // > 30 days
		days := int(math.Round(*vel / 24))
		return fmt.Sprintf("Stood for %d days before revision.", days)
	}
	return ""
}

// Only a resolved pair can establish a winner. Keep the same rule for
// individual rows, flattened representatives and summary counts.
func pairWinner(c *model.DecisionConflict) *uuid.UUID {
	id := c.WinningDecisionID
	if c.Status != "resolved" || id == nil || c.DecisionAID == c.DecisionBID ||
		(*id != c.DecisionAID && *id != c.DecisionBID) {
		return nil
	}
	return id
}

// Binding explanations written by older versions ended with an assertion
// that both records were current. That can go stale after a review. Keep
// the stored record intact and show only the comparison in concise results.
func conflictEvidence(m map[string]any, c *model.DecisionConflict) {
	var text string
	if c.Explanation != nil {
		text = *c.Explanation
	}
	switch c.ScoringMethod {
	case "binding_v1", "binding_extracted_v1":
		m["scoring_method"] = c.ScoringMethod
		text = strings.TrimSuffix(text, " Both decisions are current, so a reader has no way to know which value holds.")
		text = strings.TrimSuffix(text, " Both decisions are current, so a reader has no way to know which values hold.")
	}
	if text != "" {
		m["explanation"] = text
	}
	if c.DisputedQuestion != nil && *c.DisputedQuestion != "" {
		m["disputed_question"] = *c.DisputedQuestion
	}
}

// Conflict returns a minimal representation of a conflict.
// Drops scoring internals (topic_similarity, outcome_divergence, significance,
// confidence_weight, temporal_decay) but identifies declared and extracted settings.
// consensusNote is the optional asymmetry framing string (may be "").
func Conflict(c model.DecisionConflict, consensusNote string) map[string]any {
	m := map[string]any{
		"id":          c.ID,
		"agent_a":     c.AgentA,
		"agent_b":     c.AgentB,
		"status":      c.Status,
		"detected_at": c.DetectedAt,
	}
	setIfPresent(m, "category", c.Category)
	setIfPresent(m, "severity", c.Severity)
	conflictEvidence(m, &c)
	// Include brief outcome summaries so agents understand what the conflict is about.
	m["outcome_a"] = Truncate(c.OutcomeA, MaxCompactReasoning)
	m["outcome_b"] = Truncate(c.OutcomeB, MaxCompactReasoning)

	// Preserve pair orientation even when both sides have the same author.
	if c.DecisionAID != uuid.Nil {
		m["decision_a_id"] = c.DecisionAID.String()
	}
	if c.DecisionBID != uuid.Nil {
		m["decision_b_id"] = c.DecisionBID.String()
	}
	setIfPresent(m, "winning_decision_id", pairWinner(&c))

	// Describe similar outcomes separately from the review result.
	if consensusNote != "" {
		m["consensus_note"] = consensusNote
	}

	// Precedent-aware escalation: flag when this conflict reopens a prior resolution.
	setIfPresent(m, "reopens_resolution_id", c.ReopensResolutionID)

	return m
}

// ConflictGroup renders a ConflictGroup for the concise format.
// Shows the group identity (agents, type, count) and key fields from the
// representative conflict so agents understand what the disagreement is about
// without scanning N×M pairwise rows.
func ConflictGroup(g model.ConflictGroup) map[string]any {
	m := map[string]any{
		"id":             g.ID,
		"agent_a":        g.AgentA,
		"agent_b":        g.AgentB,
		"conflict_kind":  g.ConflictKind,
		"decision_type":  g.DecisionType,
		"conflict_count": g.ConflictCount,
		"open_count":     g.OpenCount,
		"first_detected": g.FirstDetectedAt,
		"last_detected":  g.LastDetectedAt,
	}
	if g.TimesReopened > 0 {
		m["times_reopened"] = g.TimesReopened
	}
	if g.GroupTopic != nil && *g.GroupTopic != "" {
		m["group_topic"] = Truncate(*g.GroupTopic, MaxCompactReasoning)
	}
	if g.Representative != nil {
		r := g.Representative
		// Group participants are sorted independently of decisions. The
		// concise response flattens both, so use the pair's orientation.
		if r.AgentA != "" && r.AgentB != "" {
			m["agent_a"], m["agent_b"] = r.AgentA, r.AgentB
		}
		if r.ID != uuid.Nil {
			m["conflict_id"] = r.ID.String()
		}
		if r.DecisionAID != uuid.Nil {
			m["decision_a_id"] = r.DecisionAID.String()
		}
		if r.DecisionBID != uuid.Nil {
			m["decision_b_id"] = r.DecisionBID.String()
		}
		setIfPresent(m, "severity", r.Severity)
		setIfPresent(m, "category", r.Category)
		conflictEvidence(m, r)
		if r.ScoringMethod != "" {
			m["scoring_method"] = r.ScoringMethod
		}
		m["outcome_a"] = Truncate(r.OutcomeA, MaxCompactReasoning)
		m["outcome_b"] = Truncate(r.OutcomeB, MaxCompactReasoning)
		m["status"] = r.Status
		// This is the result of the representative pair, not a group-wide vote.
		if r.Status == "resolved" {
			setIfPresent(m, "winning_decision_id", pairWinner(r))
			setIfPresent(m, "resolution_decision_id", r.ResolutionDecisionID)
			if r.ResolutionNote != nil && *r.ResolutionNote != "" {
				m["resolution_note"] = Truncate(*r.ResolutionNote, MaxCompactReasoning)
			}
		}
	}
	return m
}

// SearchResult wraps a search result with its similarity score.
func SearchResult(r model.SearchResult) map[string]any {
	m := Decision(r.Decision)
	m["similarity_score"] = r.SimilarityScore
	return m
}

// BuildConsensusNote describes the source of the counts without implying a vote.
func BuildConsensusNote(c model.DecisionConflict, agreementCounts map[[16]byte]int) string {
	aID := [16]byte(c.DecisionAID)
	bID := [16]byte(c.DecisionBID)
	countA, haveA := agreementCounts[aID]
	countB, haveB := agreementCounts[bID]
	if !haveA || !haveB {
		return ""
	}
	diff := countA - countB
	if diff < 0 {
		diff = -diff
	}
	if diff < 2 {
		return ""
	}
	return fmt.Sprintf("Similar outcomes from other agents (A %d, B %d). Similarity alone cannot resolve this conflict.", countA, countB)
}

// GenerateCheckSummary creates a 1-3 sentence human-readable synthesis of check results.
// Template-based, no LLM dependency. Includes consensus framing when material.
func GenerateCheckSummary(decisions []model.Decision, conflicts []model.DecisionConflict) string {
	resp := model.CheckResponse{Decisions: decisions, Conflicts: conflicts}
	return checkSummary(resp, precedentCandidate(resp))
}

func describeTopMatch(resp model.CheckResponse, candidate *model.Decision) string {
	// Semantic results are ranked by relevance, not necessarily by time.
	d := resp.Decisions[0]
	switch {
	case d.Outcome == model.ErasedSentinel:
		return "The top match was erased. Try a more specific search."
	case d.ConflictFate.Lost > 0 && candidate != nil:
		return fmt.Sprintf("The top match was overridden. The recorded winner was %q.", strings.TrimSuffix(Truncate(candidate.Outcome, 100), "."))
	case d.ConflictFate.Lost > 0:
		return "The top match was overridden. Do not apply or cite it. Defer the choice until you verify the winner in the resolved conflict."
	case d.ConflictFate.ResolvedNoWinner > 0:
		return "A conflict involving the top match closed without a winner. Verify the rule before acting or citing it."
	case resp.ScoringWarning != "":
		return "Verify the top match before applying it."
	case resp.ConflictsUnavailable:
		return "Check the conflict history again before citing a decision."
	case needsReview(resp, d):
		return "The top match is under review. Check both sides before acting."
	case d.AssessmentUnavailable:
		return "Feedback on the top match is unavailable. Verify the rule before acting."
	case d.ConflictCitationBlocked:
		return "Verify that the top match still applies before relying on it."
	case resp.BrowseOnly:
		return "Ordered by recency. Cite only a decision that directly governs your task."
	case resp.TaskReferenceMatch:
		return "These decisions mention the identifier in their text, task or branch. Verify which one applies before citing it."
	case resp.EvidencePathMatch:
		return "These decisions reference this file. Verify which part of the code each decision covers before citing it."
	case resp.PartialMatch:
		return "Partial text match only. Verify that the decision covers this task before relying on it."
	}

	if a := d.AssessmentSummary; a.NeedsReview() {
		switch {
		case a.Incorrect > a.Total/2:
			return "The top match was assessed incorrect. Verify the current rule before acting."
		case a.PartiallyCorrect == a.Total:
			return "The top match was assessed partially correct. Verify which parts still apply."
		default:
			return "Feedback on the top match is mixed. Verify the disputed details before acting."
		}
	}
	signals := []string{fmt.Sprintf("%.0f%% reported confidence", d.Confidence*100)}
	if d.SupersessionVelocityHours == nil {
		signals = append(signals, "never superseded")
	}
	if d.PrecedentCitationCount >= 2 {
		signals = append(signals, fmt.Sprintf("cited %d times", d.PrecedentCitationCount))
	}
	if a := d.AssessmentSummary; a != nil && a.Total > 0 {
		signals = append(signals, fmt.Sprintf("assessed correct %d/%d", a.Correct, a.Total))
	}
	return fmt.Sprintf("Top match: %q (%s).", Truncate(d.Outcome, 100), strings.Join(signals, ", "))
}

func checkSummary(resp model.CheckResponse, candidate *model.Decision) string {
	decisions, conflicts := resp.Decisions, resp.Conflicts
	var parts []string

	// Decision summary.
	if len(decisions) == 0 {
		parts = append(parts, "No prior decisions found for this search. Try fewer terms or check recent project decisions.")
	} else {
		types := map[string]int{}
		for _, d := range decisions {
			types[d.DecisionType]++
		}

		if len(types) == 1 {
			parts = append(parts, fmt.Sprintf("%d prior decision(s) found.", len(decisions)))
		} else {
			parts = append(parts, fmt.Sprintf("%d prior decisions across %d types.", len(decisions), len(types)))
		}

		parts = append(parts, describeTopMatch(resp, candidate))
	}

	// Conflict summary with review status.
	if len(conflicts) > 0 {
		open := 0
		var maxSeverity string
		severityRank := map[string]int{"critical": 4, "high": 3, "medium": 2, "low": 1}
		maxRank := 0
		resolved := 0
		resolvedWithWinner := 0

		for _, c := range conflicts {
			switch c.Status {
			case "open":
				open++
				if c.Severity != nil {
					if r := severityRank[*c.Severity]; r > maxRank {
						maxRank = r
						maxSeverity = *c.Severity
					}
				}
			case "resolved", "false_positive":
				resolved++
				if pairWinner(&c) != nil {
					resolvedWithWinner++
				}
			}
		}

		switch {
		case open > 0:
			conflictPart := BuildOpenConflictSummary(open, maxSeverity)
			parts = append(parts, conflictPart)
		case resolvedWithWinner > 0:
			parts = append(parts, fmt.Sprintf("%d conflict(s) resolved with winner declared.", resolvedWithWinner))
		case resolved > 0:
			parts = append(parts, fmt.Sprintf("%d conflict(s) resolved.", resolved))
		}
	}

	return strings.Join(parts, " ")
}

// BuildOpenConflictSummary keeps the handoff neutral until a reviewer chooses.
func BuildOpenConflictSummary(open int, maxSeverity string) string {
	if maxSeverity != "" {
		return fmt.Sprintf("%d open conflict(s), highest severity: %s.", open, maxSeverity)
	}
	return fmt.Sprintf("%d open conflict(s).", open)
}

// Resolution returns a minimal representation of a ConflictResolution.
// Truncates long outcomes so agents get a clear signal without being buried in text.
func Resolution(r model.ConflictResolution) map[string]any {
	m := map[string]any{
		"decision_type":       r.DecisionType,
		"winning_decision_id": r.WinningDecisionID,
		"winning_agent":       r.WinningAgent,
		"winning_outcome":     Truncate(r.WinningOutcome, MaxCompactReasoning),
		"losing_agent":        r.LosingAgent,
		"losing_outcome":      Truncate(r.LosingOutcome, MaxCompactReasoning),
		"resolved_at":         r.ResolvedAt,
	}
	if r.ID != uuid.Nil {
		m["conflict_id"] = r.ID.String()
	}
	if r.WinnerWarning != "" {
		m["winner_warning"] = r.WinnerWarning
	}
	if r.Explanation != nil && *r.Explanation != "" {
		m["explanation"] = *r.Explanation
	}
	if r.ResolutionNote != nil && *r.ResolutionNote != "" {
		m["resolution_note"] = *r.ResolutionNote
	}
	return m
}

// ActionNeeded returns true if there are open critical/high conflicts.
func ActionNeeded(conflicts []model.DecisionConflict) bool {
	for _, c := range conflicts {
		if c.Status != "open" {
			continue
		}
		if c.Severity != nil && (*c.Severity == "critical" || *c.Severity == "high") {
			return true
		}
	}
	return false
}

// Truncate shortens a string to maxLen runes, appending "..." if truncated.
func Truncate(s string, maxLen int) string {
	if maxLen < 0 {
		maxLen = 0
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// CheckResult builds the concise check response map from full decision and conflict data.
// This is shared between the MCP tool layer and the HTTP API format=concise path.
func CheckResult(resp model.CheckResponse, canSuggestPrecedent bool) map[string]any {
	originalCount := len(resp.Decisions)
	rows, repeats := groupRepeatedStatements(resp)
	resp.Decisions = rows
	// Build agreement count lookup for consensus note generation.
	agreementCounts := make(map[[16]byte]int, len(resp.Decisions))
	for _, d := range resp.Decisions {
		agreementCounts[[16]byte(d.ID)] = d.AgreementCount
	}

	compactDecs := make([]map[string]any, len(resp.Decisions))
	for i, d := range resp.Decisions {
		compactDecs[i] = Decision(d)
		if n := repeats[d.ID]; n > 0 {
			compactDecs[i]["occurrences"] = n + 1
		}
	}
	compactConfs := make([]map[string]any, len(resp.Conflicts))
	for i, c := range resp.Conflicts {
		note := BuildConsensusNote(c, agreementCounts)
		compactConfs[i] = Conflict(c, note)
	}
	compactResolutions := make([]map[string]any, len(resp.PriorResolutions))
	var winnerWarning bool
	for i, r := range resp.PriorResolutions {
		compactResolutions[i] = Resolution(r)
		winnerWarning = winnerWarning || r.WinnerWarning != ""
	}

	compactSuggestions := make([]map[string]any, len(resp.SupersedesSuggestions))
	for i, sug := range resp.SupersedesSuggestions {
		entry := map[string]any{
			"superseding_id": sug.SupersedingID.String(),
			"superseded_id":  sug.SupersededID.String(),
			"suggested_by":   sug.SuggestedBy,
			"recorded_at":    sug.RecordedAt,
		}
		if sug.Confidence != nil {
			entry["confidence"] = *sug.Confidence
		}
		if sug.Reason != "" {
			entry["reason"] = sug.Reason
		}
		// Show both sides as proposals. A similarity score is not a
		// probability that one decision replaced another.
		if sug.SupersededOutcome != "" && sug.SupersedingOutcome != "" {
			entry["superseded_outcome"] = Truncate(sug.SupersededOutcome, 180)
			entry["superseding_outcome"] = Truncate(sug.SupersedingOutcome, 180)
		}
		compactSuggestions[i] = entry
	}

	candidate := precedentCandidate(resp)
	bindingWarning := compactCheckedBindings(resp, compactDecs, candidate)
	if bindingWarning != "" {
		candidate = nil
	}
	summary := checkSummary(resp, candidate)
	if omitted := originalCount - len(rows); omitted > 0 {
		word := "repeats"
		if omitted == 1 {
			word = "repeat"
		}
		summary += fmt.Sprintf(" Grouped %d %s on this page. Use full format for individual IDs.", omitted, word)
	}
	if bindingWarning != "" {
		summary += " " + bindingWarning
	}
	if resp.ConflictsUnavailable {
		summary += " ⚠ Conflict data unavailable due to a transient error — treat conflict list as incomplete."
	}
	if resp.PrecedentSignalsUnavailable {
		summary += " Citation checks were incomplete. Retry before citing."
	}
	if len(resp.PriorResolutions) > 0 {
		summary += fmt.Sprintf(" %d prior conflict(s) for this decision type were formally resolved. Check prior_resolutions for scope.", len(resp.PriorResolutions))
	}

	if winnerWarning {
		summary += " Check winner_warning before relying on a past ruling."
	}
	if len(resp.SupersedesSuggestions) > 0 {
		summary += fmt.Sprintf(" %d supersedes_id suggestion(s) pending review. Both decisions remain active. Confirm only if the proposed replacement covers the entire earlier decision.", len(resp.SupersedesSuggestions))
	}

	// A rejected or poorly assessed match needs verification. If a safe
	// winner replaces the first result, the advice concerns that winner.
	verifyMatch := false
	if len(resp.Decisions) > 0 && candidate == nil {
		top := resp.Decisions[0]
		verifyMatch = top.ConflictFate.Lost > 0 || (!resp.BrowseOnly && top.Outcome != model.ErasedSentinel &&
			(top.ConflictFate.ResolvedNoWinner > 0 || top.AssessmentUnavailable || top.AssessmentSummary.NeedsReview()))
	}
	result := map[string]any{
		"supersedes_suggestions": compactSuggestions,
		"has_precedent":          resp.HasPrecedent,
		"summary":                summary,
		"action_needed":          ActionNeeded(resp.Conflicts) || resp.ConflictsUnavailable || verifyMatch || bindingWarning != "",
		"relevant_count":         len(resp.Decisions),
		"decisions":              compactDecs,
		"conflicts":              compactConfs,
		"prior_resolutions":      compactResolutions,
	}

	if resp.ConflictsUnavailable {
		result["conflicts_unavailable"] = true
	}
	if resp.ScoringWarning != "" {
		result["scoring_warning"] = resp.ScoringWarning
		result["action_needed"] = true
	}

	if resp.PartialMatch {
		result["partial_match"] = true
	}
	if canSuggestPrecedent && candidate != nil {
		result["precedent_ref_hint"] = candidate.ID.String()
	}

	return result
}

// compactCheckedBindings shows just the requested setting. Detection can
// lag behind writes, so an empty conflict list alone cannot settle a choice
// between different declarations. Require a direct, visible resolution.
func compactCheckedBindings(resp model.CheckResponse, rows []map[string]any, candidate *model.Decision) string {
	if resp.DeclaredBindingKey == "" {
		return ""
	}
	var value string
	var disagreement, incomplete bool
	for i, d := range resp.Decisions {
		if len(d.Bindings) != 1 || d.Bindings[0].ParameterKey != resp.DeclaredBindingKey ||
			d.Bindings[0].Provenance != model.BindingProvenanceDeclared || d.Outcome == model.ErasedSentinel {
			incomplete = true
			continue
		}
		b := d.Bindings[0]
		rows[i]["bindings"] = []map[string]string{{
			"parameter": b.Parameter, "value": b.Value, "provenance": b.Provenance,
		}}
		// Ignore a different declaration only when it could refer us to
		// the same winner if returned first. A pending or disputed loser
		// is still evidence of disagreement, regardless of search order.
		if candidate != nil && d.ConflictFate.Lost == 1 && d.ConflictFate.OverriddenBy == candidate.ID &&
			!d.PendingReplacement && !d.ConflictCitationBlocked && !needsReview(resp, d) {
			continue
		}
		key := b.ComparisonValueKey()
		if value != "" && key != value {
			disagreement = true
		}
		value = key
	}
	switch {
	case resp.BindingMatchesIncomplete:
		return "More declarations match this setting. Increase the limit before choosing a value."
	case incomplete:
		return "Some declarations are unavailable. Verify the setting before use."
	case disagreement:
		return "Declared values differ. Verify which applies before acting."
	}
	return ""
}

// precedentCandidate follows at most one recorded resolution. Never substitute
// an unrelated lower-ranked result, infer a winner from votes, or look outside
// the caller's already authorized results.
func precedentCandidate(resp model.CheckResponse) *model.Decision {
	if resp.ScoringWarning != "" || resp.BrowseOnly || resp.PartialMatch || resp.ConflictsUnavailable || resp.PrecedentSignalsUnavailable || len(resp.Decisions) == 0 {
		return nil
	}
	d := &resp.Decisions[0]
	if d.Outcome == model.ErasedSentinel || d.PendingReplacement || d.ConflictCitationBlocked {
		return nil
	}
	if fate := d.ConflictFate; fate.Lost > 0 {
		if fate.Lost != 1 || fate.OverriddenBy == uuid.Nil || needsReview(resp, *d) {
			return nil
		}
		for i := range resp.Decisions {
			if resp.Decisions[i].ID == fate.OverriddenBy {
				d = &resp.Decisions[i]
				break
			}
		}
	}
	if d.ID == uuid.Nil || d.PendingReplacement || d.Outcome == model.ErasedSentinel || d.ValidTo != nil || d.SupersessionVelocityHours != nil ||
		d.ConflictFate.Lost > 0 || d.ConflictCitationBlocked || needsReview(resp, *d) {
		return nil
	}
	if d.AssessmentUnavailable || d.AssessmentSummary.NeedsReview() {
		return nil
	}
	// Limit generic suggestions for frequently cited decisions. For an
	// exact setting, a direct win over another visible declaration still
	// answers the question. compactCheckedBindings checks every other value.
	if d.PrecedentCitationCount >= 5 {
		if resp.DeclaredBindingKey != "" {
			for _, other := range resp.Decisions {
				if other.ConflictFate.Lost == 1 && other.ConflictFate.OverriddenBy == d.ID {
					return d
				}
			}
		}
		return nil
	}
	return d
}

func needsReview(resp model.CheckResponse, d model.Decision) bool {
	if d.ConflictCount > 0 || d.ConflictFate.ResolvedNoWinner > 0 {
		return true
	}
	for _, c := range resp.Conflicts {
		if c.Status == "open" && (c.DecisionAID == d.ID || c.DecisionBID == d.ID) {
			return true
		}
	}
	for _, s := range resp.SupersedesSuggestions {
		if s.SupersedingID == d.ID || s.SupersededID == d.ID {
			return true
		}
	}
	return false
}
