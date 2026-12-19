package compact_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
)

func strPtr(s string) *string        { return &s }
func f64Ptr(v float64) *float64      { return &v }
func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

func TestTruncate(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		maxLen int
		want   string
	}{
		{"empty", "", 10, ""},
		{"shorter than max", "hello", 10, "hello"},
		{"exact length", "hello", 5, "hello"},
		{"ascii truncated", "hello world", 5, "hello..."},
		{"cjk runes never split mid-byte", "日本語のテスト文字列", 4, "日本語の..."},
		{"emoji runes never split mid-byte", "🚀🔥🎯✅⚠️", 3, "🚀🔥🎯..."},
		{"zero maxLen non-empty", "abc", 0, "..."},
		{"zero maxLen empty", "", 0, ""},
		{"negative maxLen clamped to zero", "abc", -5, "..."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := compact.Truncate(tt.in, tt.maxLen)
			assert.Equal(t, tt.want, got)
			assert.True(t, utf8.ValidString(got), "truncated output must be valid UTF-8")
		})
	}
}

func TestDecision(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	id := uuid.New()
	precID := uuid.New()
	sessID := uuid.New()
	longReasoning := strings.Repeat("あ", compact.MaxCompactReasoning+25)

	d := model.Decision{
		ID:              id,
		AgentID:         "agent-1",
		DecisionType:    "architecture",
		Outcome:         "use PostgreSQL",
		Confidence:      0.92,
		CreatedAt:       now,
		AgreementCount:  3,
		ConflictCount:   1,
		Reasoning:       &longReasoning,
		PrecedentRef:    &precID,
		PrecedentReason: strPtr("matches existing stack"),
		SessionID:       &sessID,
		AgentContext: map[string]any{
			"tool":  "planner",
			"model": "claude-opus",
			"task":  "db-selection",
		},
		AssessmentSummary: &model.AssessmentSummary{
			Total:            3,
			Correct:          2,
			Incorrect:        0,
			PartiallyCorrect: 1,
		},
	}

	m := compact.Decision(d)
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "agent-1", m["agent_id"])
	assert.Equal(t, "architecture", m["decision_type"])
	assert.Equal(t, "use PostgreSQL", m["outcome"])
	assert.Equal(t, float32(0.92), m["confidence"])
	assert.Equal(t, now, m["created_at"])
	assert.Equal(t, 3, m["agreement_count"])
	assert.Equal(t, 1, m["conflict_count"])
	assert.Equal(t, &precID, m["precedent_ref"])
	assert.Equal(t, "matches existing stack", m["precedent_reason"])
	assert.Equal(t, sessID, m["session_id"])
	assert.Equal(t, "planner", m["tool"])
	assert.Equal(t, "claude-opus", m["model"])
	assert.Equal(t, "db-selection", m["task"])
	assert.Contains(t, m, "consensus_weight")
	assert.Contains(t, m, "assessment_summary")
	assert.Equal(t, "Assessed correct by 2 of 3 agent(s).", m["context_note"])

	reasoning, ok := m["reasoning"].(string)
	require.True(t, ok)
	assert.True(t, strings.HasSuffix(reasoning, "..."))
	assert.True(t, utf8.ValidString(reasoning))
	assert.Equal(t, compact.MaxCompactReasoning+3, len([]rune(reasoning)))
}

func TestDecision_MinimalOmitsOptionalFields(t *testing.T) {
	d := model.Decision{
		ID:           uuid.New(),
		AgentID:      "agent-min",
		DecisionType: "deploy",
		Outcome:      "ship",
		Confidence:   0.8,
		Reasoning:    strPtr(""),
	}
	m := compact.Decision(d)
	for _, key := range []string{
		"reasoning", "precedent_ref", "precedent_reason", "session_id",
		"tool", "model", "task", "consensus_weight", "assessment_summary", "context_note",
	} {
		_, exists := m[key]
		assert.False(t, exists, "expected %s to be omitted", key)
	}
}

func TestGenerateContextNote(t *testing.T) {
	tests := []struct {
		name string
		d    model.Decision
		want string
	}{
		{
			name: "visible win cannot endorse a blocked decision",
			d:    model.Decision{ConflictCitationBlocked: true, ConflictFate: model.ConflictFate{Won: 1}},
		},
		{
			name: "visible feedback still cautions about a blocked decision",
			d:    model.Decision{ConflictCitationBlocked: true, AssessmentSummary: &model.AssessmentSummary{Total: 1, Incorrect: 1}},
			want: "Assessed incorrect by 1 of 1 agent(s) — review carefully.",
		},
		{
			name: "majority assessed correct",
			d: model.Decision{
				AssessmentSummary: &model.AssessmentSummary{Total: 3, Correct: 2},
			},
			want: "Assessed correct by 2 of 3 agent(s).",
		},
		{
			name: "majority assessed incorrect",
			d: model.Decision{
				AssessmentSummary: &model.AssessmentSummary{Total: 3, Incorrect: 2},
			},
			want: "Assessed incorrect by 2 of 3 agent(s) — review carefully.",
		},
		{
			name: "backdated replacement is not a rapid revision",
			d:    model.Decision{SupersessionVelocityHours: f64Ptr(-3)},
			want: "The replacement has an earlier effective date. Check the revision history.",
		},
		{
			name: "revised quickly and never cited",
			d: model.Decision{
				SupersessionVelocityHours: f64Ptr(12),
				PrecedentCitationCount:    0,
			},
			want: "Revised within 12h and never cited as precedent — treat with caution.",
		},
		{
			name: "never superseded and cited twice",
			d: model.Decision{
				PrecedentCitationCount: 3,
			},
			want: "Cited as precedent 3 times.",
		},
		{
			name: "never superseded and won conflict",
			d: model.Decision{
				ConflictFate: model.ConflictFate{Won: 2},
			},
			want: "Won 2 conflict resolution(s).",
		},
		{
			name: "stood over 30 days before revision",
			d: model.Decision{
				SupersessionVelocityHours: f64Ptr(960), // 40 days
			},
			want: "Stood for 40 days before revision.",
		},
		{
			name: "overridden in conflict without wins",
			d: model.Decision{
				SupersessionVelocityHours: f64Ptr(100),
				ConflictFate:              model.ConflictFate{Lost: 2, Won: 0},
			},
			want: "Overridden in 2 conflict resolution(s).",
		},
		{
			name: "no signal fires",
			d:    model.Decision{},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, compact.GenerateContextNote(tt.d))
		})
	}
}

func TestConflict(t *testing.T) {
	now := time.Now().UTC()
	id := uuid.New()
	winID := uuid.New()
	reopenID := uuid.New()
	left, right := uuid.New(), uuid.New()

	c := model.DecisionConflict{
		ID:          id,
		DecisionAID: left, DecisionBID: right,
		AgentA:              "planner",
		AgentB:              "coder",
		Status:              "open",
		DetectedAt:          now,
		Category:            strPtr("strategic"),
		Severity:            strPtr("high"),
		Explanation:         strPtr("incompatible cache choices"),
		DisputedQuestion:    strPtr("Which cache backend should service sessions?"),
		ScoringMethod:       "llm",
		OutcomeA:            "use Redis",
		OutcomeB:            "use Memcached",
		WinningDecisionID:   uuidPtr(winID),
		ReopensResolutionID: uuidPtr(reopenID),
	}

	m := compact.Conflict(c, "Decision A has 3 corroborating decisions.")
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "planner", m["agent_a"])
	assert.Equal(t, "coder", m["agent_b"])
	assert.Equal(t, "open", m["status"])
	assert.Equal(t, now, m["detected_at"])
	assert.Equal(t, "strategic", m["category"])
	assert.Equal(t, "high", m["severity"])
	assert.Equal(t, "incompatible cache choices", m["explanation"])
	assert.Equal(t, "Which cache backend should service sessions?", m["disputed_question"])
	assert.Equal(t, "use Redis", m["outcome_a"])
	assert.Equal(t, "use Memcached", m["outcome_b"])
	assert.NotContains(t, m, "winning_decision_id", "an open pair cannot name a winner")
	assert.Equal(t, left.String(), m["decision_a_id"])
	assert.Equal(t, right.String(), m["decision_b_id"])
	assert.Equal(t, "Decision A has 3 corroborating decisions.", m["consensus_note"])
	assert.Equal(t, reopenID, m["reopens_resolution_id"])

	// Scoring internals remain dropped on compact.Conflict.
	_, hasMethod := m["scoring_method"]
	assert.False(t, hasMethod)

	// Empty disputed_question / explanation omitted.
	cEmpty := model.DecisionConflict{
		ID:               uuid.New(),
		Explanation:      strPtr(""),
		DisputedQuestion: strPtr(""),
		Status:           "open",
	}
	mEmpty := compact.Conflict(cEmpty, "")
	_, hasExpl := mEmpty["explanation"]
	_, hasDQ := mEmpty["disputed_question"]
	_, hasNote := mEmpty["consensus_note"]
	assert.False(t, hasExpl)
	assert.False(t, hasDQ)
	assert.False(t, hasNote)
}

func TestCompactPairWinner(t *testing.T) {
	a, b, other := uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		status string
		winner uuid.UUID
		valid  bool
	}{
		{"resolved", a, true},
		{"resolved", b, true},
		{"resolved", other, false},
		{"open", a, false},
		{"false_positive", b, false},
	} {
		c := model.DecisionConflict{Status: tc.status, DecisionAID: a, DecisionBID: b, WinningDecisionID: &tc.winner}
		pair := compact.Conflict(c, "")
		group := compact.ConflictGroup(model.ConflictGroup{Representative: &c})
		summary := compact.GenerateCheckSummary(nil, []model.DecisionConflict{c})
		if tc.valid {
			assert.Equal(t, tc.winner, pair["winning_decision_id"])
			assert.Equal(t, tc.winner, group["winning_decision_id"])
			assert.Contains(t, summary, "winner declared")
		} else {
			assert.NotContains(t, pair, "winning_decision_id")
			assert.NotContains(t, group, "winning_decision_id")
			assert.NotContains(t, summary, "winner declared")
		}
	}
}

func TestConflictGroup(t *testing.T) {
	now := time.Now().UTC()
	groupID := uuid.New()
	conflictID := uuid.New()
	decAID := uuid.New()
	decBID := uuid.New()

	t.Run("group order cannot relabel the representative decisions", func(t *testing.T) {
		g := model.ConflictGroup{AgentA: "alpha", AgentB: "zeta", Representative: &model.DecisionConflict{
			DecisionAID: decAID, DecisionBID: decBID, AgentA: "zeta", AgentB: "alpha", OutcomeA: "Reuse cluster", OutcomeB: "Use dedicated cache",
		}}
		m := compact.ConflictGroup(g)
		assert.Equal(t, "zeta", m["agent_a"])
		assert.Equal(t, "alpha", m["agent_b"])
		assert.Equal(t, decAID.String(), m["decision_a_id"])
		assert.Equal(t, decBID.String(), m["decision_b_id"])
		assert.Equal(t, "Reuse cluster", m["outcome_a"])
		assert.Equal(t, "Use dedicated cache", m["outcome_b"])
	})

	t.Run("includes representative conflict_id, decision IDs, disputed_question, and scoring_method", func(t *testing.T) {
		longTopic := strings.Repeat("🔥", compact.MaxCompactReasoning+10)
		g := model.ConflictGroup{
			ID:              groupID,
			AgentA:          "agent-a",
			AgentB:          "agent-b",
			ConflictKind:    model.ConflictKindCrossAgent,
			DecisionType:    "architecture",
			GroupTopic:      &longTopic,
			ConflictCount:   4,
			OpenCount:       2,
			TimesReopened:   1,
			FirstDetectedAt: now.Add(-time.Hour),
			LastDetectedAt:  now,
			Representative: &model.DecisionConflict{
				ID:               conflictID,
				DecisionAID:      decAID,
				DecisionBID:      decBID,
				Severity:         strPtr("critical"),
				Category:         strPtr("factual"),
				Explanation:      strPtr("contradictory persistence choices"),
				DisputedQuestion: strPtr("Should we store sessions in Postgres or Redis?"),
				ScoringMethod:    "llm",
				OutcomeA:         "Store sessions in Postgres",
				OutcomeB:         "Store sessions in Redis",
				Status:           "open",
			},
		}

		m := compact.ConflictGroup(g)
		assert.Equal(t, groupID, m["id"])
		assert.Equal(t, conflictID.String(), m["conflict_id"])
		assert.Equal(t, decAID.String(), m["decision_a_id"])
		assert.Equal(t, decBID.String(), m["decision_b_id"])
		assert.Equal(t, "Should we store sessions in Postgres or Redis?", m["disputed_question"])
		assert.Equal(t, "llm", m["scoring_method"])
		assert.Equal(t, "critical", m["severity"])
		assert.Equal(t, "factual", m["category"])
		assert.Equal(t, "contradictory persistence choices", m["explanation"])
		assert.Equal(t, "Store sessions in Postgres", m["outcome_a"])
		assert.Equal(t, "Store sessions in Redis", m["outcome_b"])
		assert.Equal(t, "open", m["status"])
		assert.Equal(t, 1, m["times_reopened"])

		topic, ok := m["group_topic"].(string)
		require.True(t, ok)
		assert.True(t, utf8.ValidString(topic))
		assert.True(t, strings.HasSuffix(topic, "..."))
		assert.Equal(t, compact.MaxCompactReasoning+3, len([]rune(topic)))

		// Verify clean JSON serialization.
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded))
		assert.Equal(t, groupID.String(), decoded["id"])
		assert.Equal(t, conflictID.String(), decoded["conflict_id"])
		assert.Equal(t, decAID.String(), decoded["decision_a_id"])
		assert.Equal(t, decBID.String(), decoded["decision_b_id"])
		assert.Equal(t, "Should we store sessions in Postgres or Redis?", decoded["disputed_question"])
		assert.Equal(t, "llm", decoded["scoring_method"])
	})

	t.Run("omits optional representative fields when unset or empty", func(t *testing.T) {
		g := model.ConflictGroup{
			ID:           groupID,
			AgentA:       "a",
			AgentB:       "b",
			ConflictKind: model.ConflictKindSelfContradiction,
			DecisionType: "deploy",
			GroupTopic:   strPtr(""),
			Representative: &model.DecisionConflict{
				DisputedQuestion: strPtr(""),
				Explanation:      strPtr(""),
				OutcomeA:         "roll forward",
				OutcomeB:         "roll back",
				Status:           "open",
			},
		}

		m := compact.ConflictGroup(g)
		for _, key := range []string{
			"conflict_id", "decision_a_id", "decision_b_id",
			"disputed_question", "scoring_method", "explanation",
			"severity", "category", "group_topic", "times_reopened",
		} {
			_, exists := m[key]
			assert.False(t, exists, "expected %s to be omitted", key)
		}
	})

	t.Run("without representative omits all representative fields", func(t *testing.T) {
		g := model.ConflictGroup{
			ID:           groupID,
			AgentA:       "a",
			AgentB:       "b",
			ConflictKind: model.ConflictKindCrossAgent,
			DecisionType: "security",
		}
		m := compact.ConflictGroup(g)
		for _, key := range []string{
			"conflict_id", "decision_a_id", "decision_b_id",
			"disputed_question", "scoring_method", "status", "outcome_a", "outcome_b",
		} {
			_, exists := m[key]
			assert.False(t, exists, "expected %s to be omitted", key)
		}
	})
}

func TestSearchResult(t *testing.T) {
	d := model.Decision{
		ID:           uuid.New(),
		AgentID:      "agent-s",
		DecisionType: "architecture",
		Outcome:      "use gRPC",
		Confidence:   0.9,
	}
	m := compact.SearchResult(model.SearchResult{Decision: d, SimilarityScore: 0.91})
	assert.Equal(t, d.ID, m["id"])
	assert.Equal(t, float32(0.91), m["similarity_score"])
}

func TestBuildConsensusNote(t *testing.T) {
	idA, idB := uuid.New(), uuid.New()
	c := model.DecisionConflict{
		DecisionAID: idA,
		DecisionBID: idB,
		OutcomeA:    "use Redis",
		OutcomeB:    "use Memcached",
	}

	// Difference < 2 yields empty string.
	assert.Equal(t, "", compact.BuildConsensusNote(c, map[[16]byte]int{
		[16]byte(idA): 2,
		[16]byte(idB): 1,
	}))

	// Side A ahead by >= 2.
	noteA := compact.BuildConsensusNote(c, map[[16]byte]int{
		[16]byte(idA): 4,
		[16]byte(idB): 1,
	})
	assert.Contains(t, noteA, "A 4, B 1")
	assert.Contains(t, noteA, "Similarity alone cannot resolve")

	// Side B ahead by >= 2.
	noteB := compact.BuildConsensusNote(c, map[[16]byte]int{
		[16]byte(idA): 0,
		[16]byte(idB): 3,
	})
	assert.Contains(t, noteB, "Similarity alone cannot resolve")
	assert.Contains(t, noteB, "A 0, B 3")
}

func TestGenerateCheckSummaryAndHelpers(t *testing.T) {
	t.Run("no decisions and no conflicts", func(t *testing.T) {
		assert.Contains(t, compact.GenerateCheckSummary(nil, nil), "for this search")
	})

	t.Run("multiple types with signals and resolved conflicts with winner", func(t *testing.T) {
		winID := uuid.New()
		decs := []model.Decision{
			{
				ID:                     uuid.New(),
				DecisionType:           "architecture",
				Outcome:                "use PostgreSQL",
				Confidence:             0.9,
				PrecedentCitationCount: 3,
				AssessmentSummary:      &model.AssessmentSummary{Total: 2, Correct: 2},
			},
			{
				ID:           uuid.New(),
				DecisionType: "security",
				Outcome:      "enable mTLS",
				Confidence:   0.85,
			},
		}
		conflicts := []model.DecisionConflict{
			{Status: "resolved", DecisionAID: winID, DecisionBID: uuid.New(), WinningDecisionID: &winID},
		}
		summary := compact.GenerateCheckSummary(decs, conflicts)
		assert.Contains(t, summary, "2 prior decisions across 2 types.")
		assert.NotContains(t, summary, "never superseded")
		assert.NotContains(t, summary, "cited 3 times")
		assert.Contains(t, summary, "assessed correct 2/2")
		assert.Contains(t, summary, "1 conflict(s) resolved with winner declared.")
	})

	t.Run("resolved conflict without winner", func(t *testing.T) {
		summary := compact.GenerateCheckSummary(nil, []model.DecisionConflict{{Status: "false_positive"}})
		assert.Contains(t, summary, "1 conflict(s) resolved.")
	})

	t.Run("open conflict with consensus asymmetry", func(t *testing.T) {
		idA, idB := uuid.New(), uuid.New()
		decs := []model.Decision{
			{ID: idA, DecisionType: "architecture", Outcome: "use Redis", Confidence: 0.9, AgreementCount: 5},
			{ID: idB, DecisionType: "architecture", Outcome: "use Memcached", Confidence: 0.7, AgreementCount: 1},
		}
		conflicts := []model.DecisionConflict{
			{Status: "open", DecisionAID: idA, DecisionBID: idB, OutcomeA: "use Redis", OutcomeB: "use Memcached", Severity: strPtr("high")},
		}
		summary := compact.GenerateCheckSummary(decs, conflicts)
		assert.Contains(t, summary, "highest severity: high")
		assert.NotContains(t, summary, "in favor of")
		assert.NotContains(t, summary, "5-to-1")
		decs[0].AgreementCount = 1
		decs[1].AgreementCount = 4
		assert.Equal(t, summary, compact.GenerateCheckSummary(decs, conflicts))
	})

	t.Run("open conflict severity", func(t *testing.T) {
		assert.Equal(t, "2 open conflict(s).", compact.BuildOpenConflictSummary(2, ""))
		assert.Equal(t, "2 open conflict(s), highest severity: critical.", compact.BuildOpenConflictSummary(2, "critical"))
	})
}

func TestResolutionAndActionNeeded(t *testing.T) {
	now := time.Now().UTC()
	winID := uuid.New()
	res := model.ConflictResolution{
		ID:                uuid.New(),
		DecisionType:      "architecture",
		WinningDecisionID: winID,
		WinningAgent:      "agent-a",
		WinningOutcome:    "use Redis",
		LosingAgent:       "agent-b",
		LosingOutcome:     "use Memcached",
		ResolvedAt:        now,
		Explanation:       strPtr("Redis supports persistence"),
		ResolutionNote:    strPtr("adopted in Q4"),
	}
	m := compact.Resolution(res)
	assert.Equal(t, res.ID.String(), m["conflict_id"])
	assert.Equal(t, "architecture", m["decision_type"])
	assert.Equal(t, winID, m["winning_decision_id"])
	assert.Equal(t, "agent-a", m["winning_agent"])
	assert.Equal(t, "use Redis", m["winning_outcome"])
	assert.Equal(t, "agent-b", m["losing_agent"])
	assert.Equal(t, "use Memcached", m["losing_outcome"])
	assert.Equal(t, now, m["resolved_at"])
	assert.Equal(t, "Redis supports persistence", m["explanation"])
	assert.Equal(t, "adopted in Q4", m["resolution_note"])

	assert.False(t, compact.ActionNeeded(nil))
	assert.False(t, compact.ActionNeeded([]model.DecisionConflict{{Status: "resolved", Severity: strPtr("critical")}}))
	assert.False(t, compact.ActionNeeded([]model.DecisionConflict{{Status: "open", Severity: strPtr("medium")}}))
	assert.True(t, compact.ActionNeeded([]model.DecisionConflict{{Status: "open", Severity: strPtr("high")}}))
	assert.True(t, compact.ActionNeeded([]model.DecisionConflict{{Status: "open", Severity: strPtr("critical")}}))
}

func TestCheckResult(t *testing.T) {
	idOverCited := uuid.New()
	idHint := uuid.New()
	recordedAt := time.Now().UTC()
	resp := model.CheckResponse{
		HasPrecedent:         true,
		ConflictsUnavailable: true,
		Decisions: []model.Decision{
			{ID: idOverCited, AgentID: "a", DecisionType: "arch", Outcome: "old", Confidence: 0.9, PrecedentCitationCount: 6},
			{ID: idHint, AgentID: "b", DecisionType: "arch", Outcome: "new", Confidence: 0.8, PrecedentCitationCount: 2},
		},
		Conflicts: []model.DecisionConflict{
			{ID: uuid.New(), DecisionAID: idOverCited, DecisionBID: idHint, Status: "open", Severity: strPtr("low")},
		},
		SupersedesSuggestions: []model.SupersedesSuggestion{{
			SupersedingID: idHint, SupersededID: idOverCited,
			SuggestedBy: "judge", Reason: "replacement", RecordedAt: recordedAt,
		}},
		PriorResolutions: []model.ConflictResolution{
			{DecisionType: "arch", WinningDecisionID: idHint, WinningAgent: "b", WinningOutcome: "new"},
		},
	}

	out := compact.CheckResult(resp, true)
	assert.Equal(t, true, out["has_precedent"])
	assert.Equal(t, true, out["action_needed"], "ConflictsUnavailable should force action_needed=true")
	assert.Equal(t, true, out["conflicts_unavailable"])
	assert.Equal(t, 2, out["relevant_count"])
	assert.NotContains(t, out, "precedent_ref_hint")

	summary, ok := out["summary"].(string)
	require.True(t, ok)
	assert.Contains(t, summary, "Conflict data unavailable")
	assert.Contains(t, summary, "1 prior conflict(s) for this decision type were formally resolved")

	assert.Contains(t, summary, "1 supersedes_id suggestion")
	assert.Equal(t, []map[string]any{{
		"superseding_id": idHint.String(), "superseded_id": idOverCited.String(),
		"suggested_by": "judge", "reason": "replacement", "recorded_at": recordedAt,
	}}, out["supersedes_suggestions"])

	clean := model.CheckResponse{Decisions: resp.Decisions[1:]}
	assert.Equal(t, idHint.String(), compact.CheckResult(clean, true)["precedent_ref_hint"])
	assert.NotContains(t, compact.CheckResult(clean, false), "precedent_ref_hint")
}

func TestCheckResultExcerptsSecondaryLeadsOnly(t *testing.T) {
	long := strings.Repeat("樹", compact.MaxCompactReasoning+5) + " except on weekends."
	resp := model.CheckResponse{PartialMatch: true, HasPrecedent: true, Decisions: []model.Decision{
		{ID: uuid.New(), Outcome: long},
		{ID: uuid.New(), Outcome: long, PrecedentRef: uuidPtr(uuid.New()), PrecedentReason: &long, ConflictCount: 1},
		{ID: uuid.New(), Outcome: "Do not allow retries."},
	}}
	result := compact.CheckResult(resp, true)
	rows := result["decisions"].([]map[string]any)
	assert.Equal(t, long, rows[0]["outcome"])
	assert.NotContains(t, rows[0], "outcome_truncated")
	assert.Equal(t, compact.Truncate(long, compact.MaxCompactReasoning), rows[1]["outcome"])
	assert.Equal(t, true, rows[1]["outcome_truncated"])
	assert.Equal(t, compact.Truncate(long, compact.MaxCompactReasoning), rows[1]["precedent_reason"])
	assert.Equal(t, resp.Decisions[1].ID, rows[1]["id"])
	assert.Equal(t, 1, rows[1]["conflict_count"])
	assert.NotContains(t, rows[2], "outcome_truncated")
	assert.Contains(t, result["summary"], "full format")
	assert.NotContains(t, result, "precedent_ref_hint")
	assert.Equal(t, long, resp.Decisions[1].Outcome)
	resp.PartialMatch = false
	direct := compact.CheckResult(resp, true)["decisions"].([]map[string]any)
	assert.Equal(t, long, direct[1]["outcome"])
	assert.Equal(t, long, direct[1]["precedent_reason"])
}

func TestCheckResultBoundsReplacementExcerpts(t *testing.T) {
	text := strings.Repeat("字", 181)
	out := compact.CheckResult(model.CheckResponse{SupersedesSuggestions: []model.SupersedesSuggestion{
		{SupersedingOutcome: text, SupersededOutcome: "before"},
		{SupersedingOutcome: "missing peer"},
	}}, true)
	rows := out["supersedes_suggestions"].([]map[string]any)
	require.Len(t, rows, 2)
	assert.Equal(t, strings.Repeat("字", 180)+"...", rows[0]["superseding_outcome"])
	assert.Equal(t, "before", rows[0]["superseded_outcome"])
	assert.NotContains(t, rows[1], "superseding_outcome")
	assert.NotContains(t, rows[1], "superseded_outcome")
	assert.Contains(t, out["summary"], "Both decisions remain active")
}

func TestCitationRequiresSafeTopMatchOrItsExactWinner(t *testing.T) {
	winner, loser := uuid.New(), uuid.New()
	positive := &model.AssessmentSummary{Total: 3, Correct: 3}
	d := model.Decision{ID: loser, Outcome: "60m", PrecedentCitationCount: 4, AssessmentSummary: positive,
		ConflictFate: model.ConflictFate{Won: 2, Lost: 1, OverriddenBy: winner}}
	other := model.Decision{ID: uuid.New(), Outcome: "different policy", ConflictFate: model.ConflictFate{Won: 10}}
	resp := model.CheckResponse{Decisions: []model.Decision{d, other}}
	assert.Contains(t, compact.GenerateContextNote(d), "Overridden")
	for _, v := range []any{resp, compact.CheckResult(resp, true)} {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		assert.NotContains(t, string(data), winner.String(), "out-of-scope winner must remain private")
		assert.NotContains(t, string(data), "precedent_ref_hint")
	}

	resp.Decisions = append(resp.Decisions, model.Decision{ID: winner, Outcome: "15m"})
	got := compact.CheckResult(resp, true)
	assert.Equal(t, winner.String(), got["precedent_ref_hint"])
	assert.Contains(t, got["summary"], "overridden")
	assert.Contains(t, got["summary"], "15m")
	assert.NotContains(t, got["summary"], "never superseded")
	resp.Decisions[2].Outcome = model.ErasedSentinel
	erased := compact.CheckResult(resp, true)
	assert.NotContains(t, erased, "precedent_ref_hint")
	assert.NotContains(t, erased["summary"], model.ErasedSentinel)
	resp.Decisions[2].Outcome = "15m"
	resp.Decisions[0].ConflictCount = 1
	assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint", "reopened dispute")
	resp.Decisions[0].ConflictCount = 0
	resp.Decisions[0].ConflictFate.Lost++
	assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint")
	resp.Decisions[0].ConflictFate.Lost--
	resp.Decisions[2].ConflictFate = model.ConflictFate{Lost: 1, OverriddenBy: other.ID}
	assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint", "do not follow chains")
}

func TestCitationAbstainsWithoutSubstitutingUnrelatedDecisions(t *testing.T) {
	id := uuid.New()
	for name, change := range map[string]func(*model.CheckResponse){
		"unavailable": func(r *model.CheckResponse) { r.ConflictsUnavailable = true },
		"open on left": func(r *model.CheckResponse) {
			r.Conflicts = []model.DecisionConflict{{DecisionAID: id, Status: "open"}}
		},
		"open on right": func(r *model.CheckResponse) {
			r.Conflicts = []model.DecisionConflict{{DecisionBID: id, Status: "open"}}
		},
		"open outside page": func(r *model.CheckResponse) { r.Decisions[0].ConflictCount = 1 },
		"pending old": func(r *model.CheckResponse) {
			r.SupersedesSuggestions = []model.SupersedesSuggestion{{SupersededID: id}}
		},
		"pending new": func(r *model.CheckResponse) {
			r.SupersedesSuggestions = []model.SupersedesSuggestion{{SupersedingID: id}}
		},
		"revised": func(r *model.CheckResponse) { r.Decisions[0].SupersessionVelocityHours = f64Ptr(12) },
		"incorrect": func(r *model.CheckResponse) {
			r.Decisions[0].AssessmentSummary = &model.AssessmentSummary{Total: 3, Incorrect: 2}
		},
		"citation cap": func(r *model.CheckResponse) { r.Decisions[0].PrecedentCitationCount = 5 },
	} {
		t.Run(name, func(t *testing.T) {
			r := model.CheckResponse{HasPrecedent: true, Decisions: []model.Decision{{ID: id}, {ID: uuid.New()}}}
			change(&r)
			out := compact.CheckResult(r, true)
			assert.NotContains(t, out, "precedent_ref_hint")
			assert.Equal(t, true, out["has_precedent"])
		})
	}
}

func TestNoAdviceForErasedOrIncompleteMatch(t *testing.T) {
	d := model.Decision{ID: uuid.New(), Outcome: model.ErasedSentinel, PrecedentCitationCount: 3}
	resp := model.CheckResponse{Decisions: []model.Decision{d}}
	out := compact.CheckResult(resp, true)
	assert.NotContains(t, out, "precedent_ref_hint")
	assert.Contains(t, out["summary"], "erased")
	assert.NotContains(t, out["summary"], "never superseded")
	assert.Empty(t, compact.GenerateContextNote(d))
	resp.Decisions[0].Outcome = "Visible"
	resp.PrecedentSignalsUnavailable = true
	out = compact.CheckResult(resp, true)
	assert.NotContains(t, out, "precedent_ref_hint")
	assert.Contains(t, out["summary"], "Retry before citing")
}

func TestCheckedSettingNeedsAnUnambiguousValue(t *testing.T) {
	row := func(v string) model.Decision {
		b := model.Binding{Parameter: "cache.ttl", Value: v}
		require.NoError(t, b.Canonicalize())
		return model.Decision{ID: uuid.New(), Outcome: "Inventory policy.", Bindings: []model.Binding{b}}
	}
	resp := model.CheckResponse{HasPrecedent: true, DeclaredBindingKey: "cache.ttl", Decisions: []model.Decision{row("1"), row("-1")}}
	result := compact.CheckResult(resp, true)
	assert.NotContains(t, result, "precedent_ref_hint", "even before conflict detection runs")
	assert.Equal(t, true, result["action_needed"])
	assert.Contains(t, result["summary"], "Declared values differ")
	resp.Decisions[1].ConflictFate.Lost = 1
	resp.Decisions[1].ConflictFate.OverriddenBy = resp.Decisions[0].ID
	result = compact.CheckResult(resp, true)
	assert.Equal(t, resp.Decisions[0].ID.String(), result["precedent_ref_hint"])
	winner := resp.Decisions[0].ID.String()
	resp.Decisions[0].PrecedentCitationCount = 5
	for range 2 {
		result = compact.CheckResult(resp, true)
		assert.Equal(t, false, result["action_needed"])
		assert.Equal(t, winner, result["precedent_ref_hint"])
		resp.Decisions[0], resp.Decisions[1] = resp.Decisions[1], resp.Decisions[0]
	}
	resp.Decisions = append(resp.Decisions, row("3"))
	assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint", "third declaration still disagrees")
	resp.Decisions = resp.Decisions[:1]
	resp.BindingMatchesIncomplete = true
	result = compact.CheckResult(resp, true)
	assert.NotContains(t, result, "precedent_ref_hint")
	assert.Contains(t, result["summary"], "Increase the limit")
	resp.DeclaredBindingKey = ""
	result = compact.CheckResult(resp, true)
	assert.NotContains(t, result["decisions"].([]map[string]any)[0], "bindings")
}

func TestCitationRequiresMajorityCorrectWhenAssessed(t *testing.T) {
	for _, test := range []struct {
		name     string
		feedback *model.AssessmentSummary
		warning  string
	}{
		{"unassessed", nil, ""},
		{"empty", &model.AssessmentSummary{}, ""},
		{"correct", &model.AssessmentSummary{Total: 1, Correct: 1}, ""},
		{"majority correct", &model.AssessmentSummary{Total: 3, Correct: 2, Incorrect: 1}, ""},
		{"negative", &model.AssessmentSummary{Total: 1, Incorrect: 1}, "assessed incorrect"},
		{"partial", &model.AssessmentSummary{Total: 1, PartiallyCorrect: 1}, "partially correct"},
		{"split", &model.AssessmentSummary{Total: 2, Correct: 1, Incorrect: 1}, "mixed"},
		{"uncertain", &model.AssessmentSummary{Total: 2, Correct: 1, PartiallyCorrect: 1}, "mixed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			top := model.Decision{ID: uuid.New(), Outcome: "Use ledger", AssessmentSummary: test.feedback, PrecedentCitationCount: 3}
			if test.warning != "" {
				note := compact.GenerateContextNote(top)
				assert.Contains(t, strings.ToLower(note), test.warning)
				assert.NotContains(t, note, "Cited")
			}
			resp := model.CheckResponse{HasPrecedent: true, Decisions: []model.Decision{top, {ID: uuid.New(), Outcome: "Other subject"}}}
			got := compact.CheckResult(resp, true)
			assert.Equal(t, true, got["has_precedent"])
			assert.Equal(t, test.warning != "", got["action_needed"])
			if test.warning == "" {
				assert.Equal(t, top.ID.String(), got["precedent_ref_hint"])
			} else {
				assert.NotContains(t, got, "precedent_ref_hint")
				assert.Contains(t, got["summary"], test.warning)
				assert.Contains(t, got["summary"], "Verify")
			}
			resp.BrowseOnly = true
			assert.Equal(t, false, compact.CheckResult(resp, true)["action_needed"])
			resp.BrowseOnly = false
			// A winner is checked on its own merits, independent of feedback on the loser.
			resp.Decisions[1] = model.Decision{ID: uuid.New(), Outcome: "Rejected", ConflictFate: model.ConflictFate{Lost: 1, OverriddenBy: top.ID}}
			resp.Decisions[0], resp.Decisions[1] = resp.Decisions[1], resp.Decisions[0]
			got = compact.CheckResult(resp, true)
			assert.Equal(t, test.warning != "", got["action_needed"])
			if test.warning == "" {
				assert.Equal(t, top.ID.String(), got["precedent_ref_hint"])
			} else {
				assert.NotContains(t, got, "precedent_ref_hint")
				assert.Contains(t, got["summary"], "overridden")
			}
		})
	}
}

func TestUnfinishedScoringWithholdsCitation(t *testing.T) {
	d := model.Decision{ID: uuid.New(), Outcome: "Set the deadline to 10s"}
	response := model.CheckResponse{HasPrecedent: true, Decisions: []model.Decision{d}}
	assert.Equal(t, d.ID.String(), compact.CheckResult(response, true)["precedent_ref_hint"])
	response.ScoringWarning = "Comparison pending."
	result := compact.CheckResult(response, true)
	assert.Equal(t, true, result["action_needed"])
	assert.Equal(t, true, result["has_precedent"])
	assert.Equal(t, response.ScoringWarning, result["scoring_warning"])
	assert.NotContains(t, result, "precedent_ref_hint")
	assert.Contains(t, result["summary"], "Verify the top match")
}

func TestBindingEvidenceInConciseResults(t *testing.T) {
	for _, tc := range []struct{ method, tail string }{
		{"binding_v1", " Both decisions are current, so a reader has no way to know which value holds."},
		{"binding_extracted_v1", " Both decisions are current, so a reader has no way to know which values hold."},
	} {
		evidence := "Original comparison."
		raw := evidence + tc.tail
		c := model.DecisionConflict{ScoringMethod: tc.method, Explanation: &raw, Status: "open"}
		for _, m := range []map[string]any{compact.Conflict(c, ""), compact.ConflictGroup(model.ConflictGroup{Representative: &c})} {
			assert.Equal(t, tc.method, m["scoring_method"])
			assert.Equal(t, evidence, m["explanation"])
		}
		assert.Equal(t, evidence+tc.tail, *c.Explanation)
		c.ScoringMethod = "llm"
		assert.Equal(t, raw, compact.Conflict(c, "")["explanation"])
	}
}

func TestReferenceSummaryWarnsAboutFeedback(t *testing.T) {
	for _, page := range []model.CheckResponse{
		{PartialMatch: true}, {EvidencePathMatch: true, PartialMatch: true}, {TaskReferenceMatch: true, PartialMatch: true},
	} {
		page.Decisions = []model.Decision{{ID: uuid.New(), Outcome: "Use this option.", AssessmentSummary: &model.AssessmentSummary{Total: 1, Incorrect: 1}}}
		result := compact.CheckResult(page, true)
		assert.Contains(t, result["summary"], "assessed incorrect")
		assert.Equal(t, true, result["action_needed"])
		assert.NotContains(t, result, "precedent_ref_hint")
	}
}

func TestBrowseSummary(t *testing.T) {
	resp := model.CheckResponse{BrowseOnly: true}
	summary := func() string { return compact.CheckResult(resp, true)["summary"].(string) }
	assert.Contains(t, summary(), "No visible decisions")
	assert.NotContains(t, summary(), "terms")
	d := model.Decision{ID: uuid.New(), Outcome: "Archive paid invoices.", CreatedAt: time.Date(2026, 4, 11, 22, 30, 0, 0, time.FixedZone("PDT", -7*3600))}
	resp.Decisions = []model.Decision{d}
	assert.Contains(t, summary(), "2026-04-12")
	assert.Contains(t, summary(), "recency")
	resp.Decisions[0].AssessmentSummary = &model.AssessmentSummary{Total: 1, Incorrect: 1}
	assert.Contains(t, summary(), "assessed incorrect")
	assert.Contains(t, summary(), "2026-04-12")
	resp.BrowseOnly = false
	assert.NotContains(t, summary(), "recency")
}
