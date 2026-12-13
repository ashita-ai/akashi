package conflicts

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubStageValidator struct {
	result ValidationResult
	err    error
	calls  int
}

func (s *stubStageValidator) Validate(_ context.Context, _ ValidateInput) (ValidationResult, error) {
	s.calls++
	return s.result, s.err
}

func TestCascadingValidator(t *testing.T) {
	tests := []struct {
		name              string
		screenResult      ValidationResult
		screenErr         error
		confirmResult     ValidationResult
		confirmErr        error
		wantConfirmCalled bool
		wantRel           string
		wantErr           bool
	}{
		{
			name:              "complementary skips stage 2",
			screenResult:      ValidationResult{Relationship: "complementary", Explanation: "screened out"},
			confirmResult:     ValidationResult{Relationship: "contradiction"},
			wantConfirmCalled: false,
			wantRel:           "complementary",
		},
		{
			name:              "unrelated skips stage 2",
			screenResult:      ValidationResult{Relationship: "unrelated", Explanation: "different topics"},
			confirmResult:     ValidationResult{Relationship: "contradiction"},
			wantConfirmCalled: false,
			wantRel:           "unrelated",
		},
		{
			name:              "contradiction invokes stage 2 and returns stage 2 verdict",
			screenResult:      ValidationResult{Relationship: "contradiction", SharedQuestion: "which cache"},
			confirmResult:     ValidationResult{Relationship: "contradiction", SharedQuestion: "which cache", Severity: "high"},
			wantConfirmCalled: true,
			wantRel:           "contradiction",
		},
		{
			name:              "contradiction downgraded by stage 2 returns stage 2 verdict",
			screenResult:      ValidationResult{Relationship: "contradiction", SharedQuestion: "which cache"},
			confirmResult:     ValidationResult{Relationship: "complementary", Explanation: "compatible layers"},
			wantConfirmCalled: true,
			wantRel:           "complementary",
		},
		{
			name:              "supersession invokes stage 2",
			screenResult:      ValidationResult{Relationship: "supersession", SupersedingSide: "B"},
			confirmResult:     ValidationResult{Relationship: "supersession", SupersedingSide: "B", ReplacementEvidence: "replaced v1"},
			wantConfirmCalled: true,
			wantRel:           "supersession",
		},
		{
			name:              "refinement invokes stage 2 (ADR-017 retains refinement for recall)",
			screenResult:      ValidationResult{Relationship: "refinement"},
			confirmResult:     ValidationResult{Relationship: "contradiction", SharedQuestion: "startup index"},
			wantConfirmCalled: true,
			wantRel:           "contradiction",
		},
		{
			name:              "screen error fails safe without calling stage 2",
			screenErr:         errors.New("screen timeout"),
			confirmResult:     ValidationResult{Relationship: "contradiction"},
			wantConfirmCalled: false,
			wantErr:           true,
		},
		{
			name:              "confirm error propagates",
			screenResult:      ValidationResult{Relationship: "contradiction"},
			confirmErr:        errors.New("confirm 503"),
			wantConfirmCalled: true,
			wantErr:           true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			screen := &stubStageValidator{result: tc.screenResult, err: tc.screenErr}
			confirm := &stubStageValidator{result: tc.confirmResult, err: tc.confirmErr}
			cv := NewCascadingValidator(screen, confirm)

			got, err := cv.Validate(context.Background(), ValidateInput{
				OutcomeA: "use Redis",
				OutcomeB: "use Memcached",
			})
			assert.Equal(t, 1, screen.calls, "stage 1 screen must always be called once")
			if tc.wantConfirmCalled {
				assert.Equal(t, 1, confirm.calls, "stage 2 confirm should be called")
			} else {
				assert.Equal(t, 0, confirm.calls, "stage 2 confirm must be skipped")
			}
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRel, got.Relationship)
		})
	}
}

func TestCascadingValidator_NilFallbacks(t *testing.T) {
	t.Run("nil screen falls back to confirm", func(t *testing.T) {
		confirm := &stubStageValidator{result: ValidationResult{Relationship: "contradiction"}}
		got, err := NewCascadingValidator(nil, confirm).Validate(context.Background(), ValidateInput{})
		require.NoError(t, err)
		assert.Equal(t, 1, confirm.calls)
		assert.Equal(t, "contradiction", got.Relationship)
	})

	t.Run("nil confirm falls back to screen", func(t *testing.T) {
		screen := &stubStageValidator{result: ValidationResult{Relationship: "contradiction"}}
		got, err := NewCascadingValidator(screen, nil).Validate(context.Background(), ValidateInput{})
		require.NoError(t, err)
		assert.Equal(t, 1, screen.calls)
		assert.Equal(t, "contradiction", got.Relationship)
	})

	t.Run("both nil falls back to noop", func(t *testing.T) {
		got, err := NewCascadingValidator(nil, nil).Validate(context.Background(), ValidateInput{})
		require.NoError(t, err)
		assert.Equal(t, "unvalidated", got.Relationship)
	})
}
