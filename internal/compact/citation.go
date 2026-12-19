package compact

import (
	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// CheckKind classifies how a CheckResponse was retrieved.
// Only CheckKindTopic and CheckKindDeclaredSetting can recommend a citation.
type CheckKind string

const (
	CheckKindTopic           CheckKind = "topic"
	CheckKindDeclaredSetting CheckKind = "declared_setting"
	CheckKindBrowse          CheckKind = "browse"
	CheckKindDecisionID      CheckKind = "decision_id"
	CheckKindTaskReference   CheckKind = "task_reference"
	CheckKindEvidencePath    CheckKind = "evidence_path"
	CheckKindPartial         CheckKind = "partial"
)

// CitationReason explains why a CheckResponse is eligible for a precedent_ref_hint
// or why citation advice was withheld.
type CitationReason string

const (
	CitationEligible              CitationReason = "eligible"
	CitationNoDecisions           CitationReason = "no_decisions"
	CitationScoringIncomplete     CitationReason = "scoring_incomplete"
	CitationConflictsUnavailable  CitationReason = "conflicts_unavailable"
	CitationSignalsUnavailable    CitationReason = "signals_unavailable"
	CitationBrowseOnly            CitationReason = "browse_only"
	CitationIDLookup              CitationReason = "decision_id_lookup"
	CitationTaskReferenceLead     CitationReason = "task_reference_lead"
	CitationEvidencePathLead      CitationReason = "evidence_path_lead"
	CitationPartialMatch          CitationReason = "partial_match"
	CitationErased                CitationReason = "erased"
	CitationOverriddenUnresolved  CitationReason = "overridden_unresolved"
	CitationResolvedNoWinner      CitationReason = "resolved_no_winner"
	CitationUnderReview           CitationReason = "under_review"
	CitationAssessmentUnavailable CitationReason = "assessment_unavailable"
	CitationAssessmentNeedsReview CitationReason = "assessment_needs_review"
	CitationBlocked               CitationReason = "blocked"
	CitationFrequentlyCited       CitationReason = "frequently_cited"
	CitationBindingIncomplete     CitationReason = "binding_incomplete"
	CitationBindingDisagreement   CitationReason = "binding_disagreement"
)

// CitationVerdict captures the single source of truth for whether a CheckResponse
// can recommend a citation, why it abstained if not, and whether the caller must
// verify the leading match before acting.
type CitationVerdict struct {
	Kind           CheckKind
	Candidate      *model.Decision
	Reason         CitationReason
	BindingWarning string
}

// VerifyTopMatch reports whether the leading match requires caller verification.
// When a clean reviewed winner replaces an overridden first result, the advice
// concerns that winner instead.
func (v CitationVerdict) VerifyTopMatch(resp model.CheckResponse) bool {
	if len(resp.Decisions) == 0 || v.Candidate != nil {
		return false
	}
	top := resp.Decisions[0]
	if top.ConflictFate.Lost > 0 {
		return true
	}
	if v.Kind == CheckKindBrowse || top.Outcome == model.ErasedSentinel {
		return false
	}
	return top.ConflictFate.ResolvedNoWinner > 0 || top.AssessmentUnavailable || top.AssessmentSummary.NeedsReview()
}

// ActionNeeded reports whether the check response requires human or agent
// verification before proceeding.
func (v CitationVerdict) ActionNeeded(resp model.CheckResponse) bool {
	return ActionNeeded(resp.Conflicts) ||
		resp.ConflictsUnavailable ||
		resp.ScoringWarning != "" ||
		v.VerifyTopMatch(resp) ||
		v.BindingWarning != ""
}

// EvaluateCitation inspects a CheckResponse once and returns an explicit verdict
// governing precedent_ref_hint, top-match description, and action_needed.
func EvaluateCitation(resp model.CheckResponse) CitationVerdict {
	kind := classifyCheck(resp)
	candidate, reason := selectCitationCandidate(resp, kind)

	var bindingWarning string
	if kind == CheckKindDeclaredSetting {
		var bindingReason CitationReason
		bindingReason, bindingWarning = verifyDeclaredBindings(resp, candidate)
		if bindingWarning != "" {
			candidate = nil
			if reason == CitationEligible {
				reason = bindingReason
			}
		}
	}

	return CitationVerdict{
		Kind:           kind,
		Candidate:      candidate,
		Reason:         reason,
		BindingWarning: bindingWarning,
	}
}

// classifyCheck determines the retrieval mode in precedence order.
func classifyCheck(resp model.CheckResponse) CheckKind {
	switch {
	case resp.BrowseOnly:
		return CheckKindBrowse
	case resp.DecisionIDLookup:
		return CheckKindDecisionID
	case resp.TaskReferenceMatch:
		return CheckKindTaskReference
	case resp.EvidencePathMatch:
		return CheckKindEvidencePath
	case resp.PartialMatch:
		return CheckKindPartial
	case resp.DeclaredBindingKey != "":
		return CheckKindDeclaredSetting
	default:
		return CheckKindTopic
	}
}

func hasDegradedSignals(resp model.CheckResponse) bool {
	return resp.ScoringWarning != "" || resp.ConflictsUnavailable || resp.PrecedentSignalsUnavailable
}

// selectCitationCandidate follows at most one recorded resolution. Never
// substitute an unrelated lower-ranked result, infer a winner from votes, or
// look outside the caller's already authorized results.
func selectCitationCandidate(resp model.CheckResponse, kind CheckKind) (*model.Decision, CitationReason) {
	if len(resp.Decisions) == 0 {
		return nil, CitationNoDecisions
	}
	switch {
	case resp.ScoringWarning != "":
		return nil, CitationScoringIncomplete
	case resp.ConflictsUnavailable:
		return nil, CitationConflictsUnavailable
	case resp.PrecedentSignalsUnavailable:
		return nil, CitationSignalsUnavailable
	case kind == CheckKindBrowse:
		return nil, CitationBrowseOnly
	case kind == CheckKindDecisionID:
		return nil, CitationIDLookup
	case kind == CheckKindTaskReference:
		return nil, CitationTaskReferenceLead
	case kind == CheckKindEvidencePath:
		return nil, CitationEvidencePathLead
	case kind == CheckKindPartial:
		return nil, CitationPartialMatch
	}

	d := &resp.Decisions[0]
	if d.Outcome == model.ErasedSentinel {
		return nil, CitationErased
	}
	if d.PendingReplacement || d.ConflictCitationBlocked {
		return nil, CitationBlocked
	}
	if d.ConflictFate.Lost > 0 {
		winnerID := directOverrideWinner(resp, *d)
		if winnerID == uuid.Nil {
			return nil, CitationOverriddenUnresolved
		}
		var winner *model.Decision
		for i := range resp.Decisions {
			if resp.Decisions[i].ID == winnerID {
				winner = &resp.Decisions[i]
				break
			}
		}
		if winner == nil {
			return nil, CitationOverriddenUnresolved
		}
		d = winner
	}

	if reason := decisionCitationBlocker(resp, *d); reason != CitationEligible {
		return nil, reason
	}

	// Limit generic suggestions for frequently cited decisions. For an exact
	// setting, a direct win over another visible declaration still answers the
	// question; verifyDeclaredBindings checks every other value.
	if d.PrecedentCitationCount >= 5 {
		if kind == CheckKindDeclaredSetting && hasDirectSettingWin(resp, d.ID) {
			return d, CitationEligible
		}
		return nil, CitationFrequentlyCited
	}
	return d, CitationEligible
}

func decisionCitationBlocker(resp model.CheckResponse, d model.Decision) CitationReason {
	switch {
	case d.Outcome == model.ErasedSentinel:
		return CitationErased
	case d.ID == uuid.Nil || d.PendingReplacement || d.ValidTo != nil ||
		d.SupersessionVelocityHours != nil || d.ConflictCitationBlocked:
		return CitationBlocked
	case d.ConflictFate.Lost > 0:
		return CitationOverriddenUnresolved
	case d.ConflictFate.ResolvedNoWinner > 0:
		return CitationResolvedNoWinner
	case needsReview(resp, d):
		return CitationUnderReview
	case d.AssessmentUnavailable:
		return CitationAssessmentUnavailable
	case d.AssessmentSummary.NeedsReview():
		return CitationAssessmentNeedsReview
	default:
		return CitationEligible
	}
}

// directOverrideWinner returns the unique visible winner that overrode d when d
// has no other pending, hidden, or open blockers. Shared by citation selection
// and declared-setting comparison so both result orders enforce identical rules.
func directOverrideWinner(resp model.CheckResponse, d model.Decision) uuid.UUID {
	if d.Outcome == model.ErasedSentinel || d.PendingReplacement || d.ConflictCitationBlocked || needsReview(resp, d) {
		return uuid.Nil
	}
	if d.ConflictFate.Lost != 1 || d.ConflictFate.OverriddenBy == uuid.Nil {
		return uuid.Nil
	}
	return d.ConflictFate.OverriddenBy
}

func hasDirectSettingWin(resp model.CheckResponse, winnerID uuid.UUID) bool {
	for _, other := range resp.Decisions {
		if directOverrideWinner(resp, other) == winnerID {
			return true
		}
	}
	return false
}

// verifyDeclaredBindings checks whether all visible declarations for
// DeclaredBindingKey agree (or were cleanly overridden by candidate). Detection
// can lag behind writes, so an empty conflict list alone cannot settle differing
// declarations.
func verifyDeclaredBindings(resp model.CheckResponse, candidate *model.Decision) (CitationReason, string) {
	var value string
	var disagreement, incomplete bool
	for _, d := range resp.Decisions {
		b, ok := matchedDeclaredBinding(d, resp.DeclaredBindingKey)
		if !ok {
			incomplete = true
			continue
		}
		// Ignore a different declaration only when it could refer us to the
		// same winner if returned first. A pending or disputed loser is still
		// evidence of disagreement, regardless of search order.
		if candidate != nil && directOverrideWinner(resp, d) == candidate.ID {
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
		return CitationBindingIncomplete, "More declarations match this setting. Increase the limit before choosing a value."
	case incomplete:
		return CitationBindingIncomplete, "Some declarations are unavailable. Verify the setting before use."
	case disagreement:
		return CitationBindingDisagreement, "Declared values differ. Verify which applies before acting."
	default:
		return CitationEligible, ""
	}
}

func matchedDeclaredBinding(d model.Decision, key string) (model.Binding, bool) {
	if len(d.Bindings) != 1 || d.Bindings[0].ParameterKey != key ||
		d.Bindings[0].Provenance != model.BindingProvenanceDeclared || d.Outcome == model.ErasedSentinel {
		return model.Binding{}, false
	}
	return d.Bindings[0], true
}

func attachDeclaredBindings(resp model.CheckResponse, rows []map[string]any) {
	if resp.DeclaredBindingKey == "" {
		return
	}
	for i, d := range resp.Decisions {
		b, ok := matchedDeclaredBinding(d, resp.DeclaredBindingKey)
		if !ok {
			continue
		}
		rows[i]["bindings"] = []map[string]string{{
			"parameter": b.Parameter, "value": b.Value, "provenance": b.Provenance,
		}}
	}
}
