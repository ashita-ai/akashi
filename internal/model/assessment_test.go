package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAssessmentSummary_OutcomeScore_NoAssessments(t *testing.T) {
	s := AssessmentSummary{Total: 0}
	assert.Nil(t, s.OutcomeScore(), "no assessments should return nil")
}

func TestAssessmentSummary_OutcomeScore_AllCorrect(t *testing.T) {
	s := AssessmentSummary{Total: 3, Correct: 3}
	score := s.OutcomeScore()
	assert.NotNil(t, score)
	assert.InDelta(t, float32(1.0), *score, 0.001)
}

func TestAssessmentSummary_OutcomeScore_AllIncorrect(t *testing.T) {
	s := AssessmentSummary{Total: 2, Incorrect: 2}
	score := s.OutcomeScore()
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.0), *score, 0.001)
}

func TestAssessmentSummary_OutcomeScore_Mixed(t *testing.T) {
	// 1 correct + 1 partial + 1 incorrect = (1 + 0.5) / 3 = 0.5
	s := AssessmentSummary{Total: 3, Correct: 1, PartiallyCorrect: 1, Incorrect: 1}
	score := s.OutcomeScore()
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.5), *score, 0.001)
}

func TestAssessmentSummary_OutcomeScore_AllPartial(t *testing.T) {
	// 4 partial = (0 + 0.5*4) / 4 = 0.5
	s := AssessmentSummary{Total: 4, PartiallyCorrect: 4}
	score := s.OutcomeScore()
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.5), *score, 0.001)
}
