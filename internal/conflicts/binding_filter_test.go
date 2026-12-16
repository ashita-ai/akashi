package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsNonContradictoryBindingMismatch(t *testing.T) {
	tests := []struct {
		name     string
		paramKey string
		valA     string
		valB     string
		outcomeA string
		outcomeB string
		wantSkip bool
	}{
		{
			name:     "prose elaboration agreeing on same lane F PLAN is skipped",
			paramKey: "seedwire.wire.version8",
			valA:     "PLAN with matviews declaration (lane F)",
			valB:     "lane F PLAN",
			wantSkip: true,
		},
		{
			name:     "prose containing reversal qualifier unchanged is kept",
			paramKey: "byoc.ssm.default.parameter.tier",
			valA:     "unchanged (per-request Tier=Intelligent-Tiering)",
			valB:     "Intelligent-Tiering",
			wantSkip: false,
		},
		{
			name:     "prose adding negation qualifier without is kept",
			paramKey: "redis.tls.mode",
			valA:     "redis cluster without tls",
			valB:     "redis cluster",
			wantSkip: false,
		},
		{
			name:     "prose adding numeric difference is kept",
			paramKey: "pool.config",
			valA:     "pool size 20 max 40",
			valB:     "pool size 20",
			wantSkip: false,
		},
		{
			name:     "scalar token mismatch is kept",
			paramKey: "swsem.version.ard.2489",
			valA:     "swsem-v58",
			valB:     "swsem-v57",
			wantSkip: false,
		},
		{
			name:     "single word vs phrase is kept",
			paramKey: "ci.test.pr.supabase.host.ports.reserved",
			valA:     "first-step sysctl",
			valB:     "true",
			wantSkip: false,
		},
		{
			name:     "append-only section counter across disjoint tickets is skipped",
			paramKey: "ardent.data.plane.requirements.section",
			valA:     "22",
			valB:     "23",
			outcomeA: "ARD-2471 (build/V6-1-ipv4-first): Data-plane REQUIREMENTS 22",
			outcomeB: "ARD-2467 (build/V6-2-capture-dual-stack): Data-plane REQUIREMENTS 23",
			wantSkip: true,
		},
		{
			name:     "same ticket changing section counter is kept",
			paramKey: "ardent.data.plane.requirements.section",
			valA:     "22",
			valB:     "23",
			outcomeA: "ARD-2471: Data-plane REQUIREMENTS 22",
			outcomeB: "ARD-2471 rebased: Data-plane REQUIREMENTS 23",
			wantSkip: false,
		},
		{
			name:     "disjoint tickets differing on non-counter numeric config size is kept",
			paramKey: "kiketsu.evalset.v1.size",
			valA:     "100",
			valB:     "250",
			outcomeA: "ARD-100: evalset size 100",
			outcomeB: "ARD-200: evalset size 250",
			wantSkip: false,
		},
		{
			name:     "section counter without ticket refs on both sides is kept",
			paramKey: "ardent.data.plane.requirements.section",
			valA:     "22",
			valB:     "23",
			outcomeA: "Data-plane REQUIREMENTS 22",
			outcomeB: "Data-plane REQUIREMENTS 23",
			wantSkip: false,
		},
		{
			name:     "technical acronyms like SHA-256 or ADR-017 are not treated as tickets",
			paramKey: "docs.requirements.section",
			valA:     "22",
			valB:     "23",
			outcomeA: "ADR-017 using SHA-256",
			outcomeB: "ADR-018 using TLS-13",
			wantSkip: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := IsNonContradictoryBindingMismatch(tc.paramKey, tc.valA, tc.valB, tc.outcomeA, tc.outcomeB)
			assert.Equal(t, tc.wantSkip, got)
		})
	}
}
