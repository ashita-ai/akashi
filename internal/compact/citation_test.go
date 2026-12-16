package compact_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestEvaluateCitationReasons(t *testing.T) {
	now := time.Now().UTC()
	id := uuid.New()
	winnerID := uuid.New()
	baseDecision := func() model.Decision {
		return model.Decision{ID: id, Outcome: "Use 15m TTL", Confidence: 0.9}
	}
	bindingDecision := func(decID uuid.UUID, val string) model.Decision {
		b := model.Binding{Parameter: "cache.ttl", Value: val}
		require.NoError(t, b.Canonicalize())
		return model.Decision{ID: decID, Outcome: "Set cache.ttl=" + val, Bindings: []model.Binding{b}}
	}

	tests := []struct {
		name           string
		resp           model.CheckResponse
		wantKind       compact.CheckKind
		wantReason     compact.CitationReason
		wantCandidate  uuid.UUID
		wantActionNeed bool
	}{
		{
			name:          "no decisions",
			resp:          model.CheckResponse{},
			wantKind:      compact.CheckKindTopic,
			wantReason:    compact.CitationNoDecisions,
			wantCandidate: uuid.Nil,
		},
		{
			name:          "clean topic match",
			resp:          model.CheckResponse{Decisions: []model.Decision{baseDecision()}},
			wantKind:      compact.CheckKindTopic,
			wantReason:    compact.CitationEligible,
			wantCandidate: id,
		},
		{
			name:           "scoring warning",
			resp:           model.CheckResponse{ScoringWarning: "pending", Decisions: []model.Decision{baseDecision()}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationScoringIncomplete,
			wantActionNeed: true,
		},
		{
			name:           "conflicts unavailable",
			resp:           model.CheckResponse{ConflictsUnavailable: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationConflictsUnavailable,
			wantActionNeed: true,
		},
		{
			name:       "signals unavailable",
			resp:       model.CheckResponse{PrecedentSignalsUnavailable: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:   compact.CheckKindTopic,
			wantReason: compact.CitationSignalsUnavailable,
		},
		{
			name:       "browse only",
			resp:       model.CheckResponse{BrowseOnly: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:   compact.CheckKindBrowse,
			wantReason: compact.CitationBrowseOnly,
		},
		{
			name:       "task reference lead",
			resp:       model.CheckResponse{TaskReferenceMatch: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:   compact.CheckKindTaskReference,
			wantReason: compact.CitationTaskReferenceLead,
		},
		{
			name:       "evidence path lead",
			resp:       model.CheckResponse{EvidencePathMatch: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:   compact.CheckKindEvidencePath,
			wantReason: compact.CitationEvidencePathLead,
		},
		{
			name:       "partial match",
			resp:       model.CheckResponse{PartialMatch: true, Decisions: []model.Decision{baseDecision()}},
			wantKind:   compact.CheckKindPartial,
			wantReason: compact.CitationPartialMatch,
		},
		{
			name:       "erased decision",
			resp:       model.CheckResponse{Decisions: []model.Decision{{ID: id, Outcome: model.ErasedSentinel}}},
			wantKind:   compact.CheckKindTopic,
			wantReason: compact.CitationErased,
		},
		{
			name: "overridden with hidden winner",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", ConflictFate: model.ConflictFate{Lost: 1, OverriddenBy: winnerID}},
			}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationOverriddenUnresolved,
			wantActionNeed: true,
		},
		{
			name: "overridden follows single visible winner",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", ConflictFate: model.ConflictFate{Lost: 1, OverriddenBy: winnerID}},
				{ID: winnerID, Outcome: "15m"},
			}},
			wantKind:      compact.CheckKindTopic,
			wantReason:    compact.CitationEligible,
			wantCandidate: winnerID,
		},
		{
			name: "resolved without winner",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", ConflictFate: model.ConflictFate{ResolvedNoWinner: 1}},
			}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationResolvedNoWinner,
			wantActionNeed: true,
		},
		{
			name: "under review via open conflict count",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", ConflictCount: 1},
			}},
			wantKind:   compact.CheckKindTopic,
			wantReason: compact.CitationUnderReview,
		},
		{
			name: "assessment unavailable",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", AssessmentUnavailable: true},
			}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationAssessmentUnavailable,
			wantActionNeed: true,
		},
		{
			name: "assessment needs review",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", AssessmentSummary: &model.AssessmentSummary{Total: 2, Correct: 1, Incorrect: 1}},
			}},
			wantKind:       compact.CheckKindTopic,
			wantReason:     compact.CitationAssessmentNeedsReview,
			wantActionNeed: true,
		},
		{
			name: "retired decision blocked",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", ValidTo: &now},
			}},
			wantKind:   compact.CheckKindTopic,
			wantReason: compact.CitationBlocked,
		},
		{
			name: "frequently cited topic match",
			resp: model.CheckResponse{Decisions: []model.Decision{
				{ID: id, Outcome: "60m", PrecedentCitationCount: 5},
			}},
			wantKind:   compact.CheckKindTopic,
			wantReason: compact.CitationFrequentlyCited,
		},
		{
			name: "declared binding disagreement",
			resp: model.CheckResponse{
				DeclaredBindingKey: "cache.ttl",
				Decisions:          []model.Decision{bindingDecision(id, "15"), bindingDecision(winnerID, "60")},
			},
			wantKind:       compact.CheckKindDeclaredSetting,
			wantReason:     compact.CitationBindingDisagreement,
			wantActionNeed: true,
		},
		{
			name: "declared binding incomplete page",
			resp: model.CheckResponse{
				DeclaredBindingKey:       "cache.ttl",
				BindingMatchesIncomplete: true,
				Decisions:                []model.Decision{bindingDecision(id, "15")},
			},
			wantKind:       compact.CheckKindDeclaredSetting,
			wantReason:     compact.CitationBindingIncomplete,
			wantActionNeed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			verdict := compact.EvaluateCitation(tc.resp)
			assert.Equal(t, tc.wantKind, verdict.Kind)
			assert.Equal(t, tc.wantReason, verdict.Reason)
			if tc.wantCandidate == uuid.Nil {
				assert.Nil(t, verdict.Candidate)
			} else {
				require.NotNil(t, verdict.Candidate)
				assert.Equal(t, tc.wantCandidate, verdict.Candidate.ID)
			}
			assert.Equal(t, tc.wantActionNeed, verdict.ActionNeeded(tc.resp))
		})
	}
}
