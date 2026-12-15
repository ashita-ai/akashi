package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLiteReviewConclusions(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"same findings reordered", "Reviewed session: no issues found. Reviewed session: found 1 bug.", "Reviewed session: found 1 bug. Reviewed session: no issues found.", false},
		{"finding", "Code review of checkout: no issues found, all tests pass.", "Reviewed checkout — found 2 major issues: double charging and slow reads.", true},
		{"noun", "Review of invoice export: found a critical bug.", "Review of invoice export: no issues found.", true},
		{"score", "Billing API assessment: aggregate score 9/10. Ready for launch.", "Billing API assessment: aggregate score 6/10. Needs work.", true},
		{"same verdict", "Reviewed payment handling — no issues found, coverage is good.", "Reviewed payment handling — no issues found, tests all passed.", false},
		{"different target", "Review of receipt upload: no issues found.", "Review of receipt download: found 2 issues.", false},
		{"different build", "Review of client build 124: no issues found.", "Review of client build 123: found 2 issues.", false},
		{"different rubric", "Billing API assessment: safety score 8/10.", "Billing API assessment: quality score 4/10.", false},
		{"different denominator", "Billing API assessment: quality score 8/10.", "Billing API assessment: quality score 4/5.", false},
		{"finding subsets", "Reviewed checkout — found 2 major issues.", "Reviewed checkout — found 3 minor issues.", false},
		{"qualified", "Review of checkout: no major issues found.", "Review of checkout: found 3 minor issues.", false},
		{"exception", "Review of checkout: no issues found, except for one crash.", "Review of checkout: found a critical bug.", false},
		{"unrelated number", "Reviewed flight search — 15 flights found.", "Reviewed flight search — 23 tickets sold.", false},
		{"separate task", "Reviewed email handler — no issues found in the sender.", "Reviewed email handler — found 2 issues in the receiver.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, p := range [][2]string{{tt.a, tt.b}, {tt.b, tt.a}} {
				topic, div, why := scoreClaimOverlap(liteClaims(p[0]), liteClaims(p[1]), p[0], p[1])
				assert.Equal(t, tt.want, meetsLiteThreshold(topic, div), "%s / %s (%s)", p[0], p[1], why)
			}
		})
	}
}
