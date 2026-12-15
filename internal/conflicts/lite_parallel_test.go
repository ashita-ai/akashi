package conflicts

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLiteParallelInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, left, right string
		want              bool
	}{
		{"parallel tasks", "Check invoice replication during regional outages", "Check ledger backups during regional outages", false},
		{"different systems", "Apply wallet token rotation during the staged recovery", "Apply order index cleanup during the staged recovery", false},
		{"shared operation", "Monitor login failures after the migration completes", "Monitor delivery failures after the migration completes", false},
		{"exclusive", "Apply synchronous primary replication during recovery from regional outages", "Apply asynchronous replication only during recovery from regional outages", true},
		{"prohibition", "Apply a mandatory global write ban during recovery from regional outages", "Apply unconditional write permission during recovery from regional outages", true},
		{"other clause opposes", "Check invoice replication during regional outages. Enable TLS.", "Check ledger backups during regional outages. Disable TLS.", true},
		{"same role", "Use Redis for invoice sessions during global failover to reduce latency", "Use Memcached for invoice sessions during global failover to save memory", true},
		{"opposite", "Apply order index cleanup during the staged recovery", "Never apply order index cleanup during the staged recovery", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := prepareLiteOutcome(liteClaims(tc.left), tc.left)
			b := prepareLiteOutcome(liteClaims(tc.right), tc.right)
			for _, ev := range []liteEvidence{scoreLiteOutcomes(a, b), scoreLiteOutcomes(b, a)} {
				assert.Equal(t, tc.want, meetsLiteThreshold(ev.topic, ev.divergence), ev.explanation)
			}
		})
	}
}

func TestLiteTemplateDoesNotCreateConflictClique(t *testing.T) {
	var cases []liteOutcome
	for _, team := range []string{"retail", "shipping", "accounts"} {
		for _, system := range []string{"portal", "invoice", "catalog", "warehouse"} {
			for _, task := range []string{"replication", "rotation", "archiving"} {
				text := fmt.Sprintf("Apply %s %s %s during recovery from regional outages.", team, system, task)
				cases = append(cases, prepareLiteOutcome(liteClaims(text), text))
			}
		}
	}
	for i, a := range cases {
		for j, b := range cases {
			if i == j {
				continue
			}
			ev := scoreLiteOutcomes(a, b)
			assert.False(t, meetsLiteThreshold(ev.topic, ev.divergence), "%s / %s", a.claims[0].text, b.claims[0].text)
		}
	}
}
