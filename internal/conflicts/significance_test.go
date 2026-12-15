//go:build !lite

package conflicts

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestSignificanceReviewLookup(t *testing.T) {
	s := NewScorer(nil, slog.Default(), 0.30, nil, 1, 0)
	for _, tc := range []struct {
		name                 string
		significance, rate   float64
		direct, pass, lookup bool
	}{
		{"direct bypass", 0.10, 1, true, true, false},
		{"direct in band", 0.40, 1, true, true, false},
		{"below normal cutoff", 0.29, 0, false, false, false},
		{"at normal cutoff", 0.30, 0.80, false, true, true},
		{"strictly over eighty percent", 0.30, 0.81, false, false, true},
		{"below doubled cutoff", 0.59, 1, false, false, true},
		{"at doubled cutoff", 0.60, 1, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			lookup := func(a, b string) float64 {
				assert.Equal(t, "architecture", a)
				assert.Equal(t, "policy", b)
				called = true
				return tc.rate
			}
			sc := candidateScore{bestSig: tc.significance, cand: model.Decision{DecisionType: "policy"}}
			assert.Equal(t, tc.pass, s.passesSignificance(t.Context(), "architecture", sc, tc.direct, lookup))
			assert.Equal(t, tc.lookup, called)
		})
	}
}
