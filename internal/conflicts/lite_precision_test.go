package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLiteSettingScope(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"migration boundary", "Enable writes — until migration begins.", "Disable writes — once migration begins.", false},
		{"operating hours", "Enable checkout — while the store is open.", "Disable checkout — while the store is closed.", false},
		{"opposite schedules", "Enable billing exports - outside office hours.", "Disable billing exports - inside office hours.", false},
		{"disjoint days", "Enable retries — weekdays only.", "Disable retries — weekends only.", false},
		{"matching migration", "Enable writes — until migration begins.", "Disable writes — until migration begins.", true},
		{"matching schedule", "Enable billing exports - inside office hours.", "Disable billing exports - inside office hours.", true},
		{"matching days", "Enable retries — weekdays only.", "Disable retries — weekdays only.", true},
		{"separate rationales", "Enable checkout — improve sales.", "Disable checkout — reduce risk.", true},
		{"violated per instance cap", "X=100 per service instance maximum", "X=120 per service instance", true},
		{"named value", "DB_ENGINE=postgres", "db_engine = mysql", true},
		{"same named value", "key = Same", "KEY=same", false},
		{"named and numeric", "limit = default", "limit = 30", false},
		{"independent choices", "cache.driver=memory", "auth.driver=external", false},
		{"plain statement", "It is running", "It is starting", false},
		{"prohibit", "Permit anonymous downloads.", "Prohibit anonymous downloads.", true},
		{"disallow", "Disallow logins.", "Allow logins.", true},
		{"opposite signs", "offset=-1", "offset=1", true},
		{"fractional threshold", "offset < -.5", "offset >= -0.50", true},
		{"negative duration", "drift=-250ms", "drift=-.25s", false},
		{"fractional duration", "drift=+.25s", "drift=25ms", true},
		{"signed zero", "offset=-0", "offset=+0.0", false},
		{"touching limits", "offset <= -.5", "offset >= -0.5", false},
		{"different variables", "offset=-1", "delay=1", false},
		{"signed units", "offset=-5%", "offset=-.5s", false},
		{"literal setting", "cache.policy=lru", "cache.policy=fifo", true},
		{"per instance", "Set connection limit to 3 per database instance — reduce load.", "Connection limit must be 6 per database instance — the pool needs headroom.", true},
		{"different denominator", "Set export limit to 15 per guest account.", "Set export limit to 5 per employee account.", false},
		{"compatible rates", "Set upload quota to 15 per customer account maximum.", "Set upload quota to at least 8 per customer account.", false},
		{"strict upper", "max_age < 1h", "max_age >= 60 minutes", true},
		{"inclusive upper", "age <= 1h", "age >= 60 minutes", false},
		{"exclusive lower", "Minimum spacing must be more than 2 seconds.", "Set minimum spacing to 2000ms.", true},
		{"non-overlap", "ttl <= 8h", "ttl > 0.5 days", true},
		{"overlap", "delay > 20ms", "delay < 21ms", false},
		{"unrelated numeric settings", "worker_timeout <= 15 seconds", "request_timeout >= 60 seconds", false},
		{"weaker bounds", "The authorization window must be less than 300 seconds.", "Set the authorization window to at most 2 minutes.", false},
		{"equivalent weeks", "Retain logs for 2 weeks.", "Keep logs for 14 days.", false},
		{"retention", "Keep audit events for 31 days.", "Retain audit events for 4 weeks maximum.", true},
		{"different units", "retry_limit < 10%", "retry_limit >= 12", false},
		{"word and symbol", "timeout >= 1 minute", "Set timeout to less than 60 seconds.", true},
		{"operator in condition", "If requests > 20, enable cache.", "If requests <= 20, disable cache.", false},
		{"mixed dimensions", "Retry delay must be at most 10 seconds.", "Retry delay must be 100 per active worker.", false},
		{"time scope", "Archive age must be less than 1 week in production.", "Archive age must be 14 days in test.", false},
		{"non-assignment", "Errors > 2 and errors < 4", "Errors > 5 and errors < 8", false},
		{"malformed double operator", "limit <= >= 15", "limit < 5", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pair := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
				a, b := pair[0], pair[1]
				topic, div, why := scoreClaimOverlap(liteClaims(a), liteClaims(b), a, b)
				assert.Equal(t, tc.want, meetsLiteThreshold(topic, div), "%s vs %s (%s)", a, b, why)
				assert.Equal(t, tc.want, explicitlyOppose(a, b), "%s vs %s", a, b)
			}
		})
	}
}

func TestCompoundScopeKeepsPartialOverlaps(t *testing.T) {
	a := "Turn on sync for draft and live reports."
	b := "For drafts, sync must be disabled."
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		x, y := parseDirective(normalizeInstruction(pair[0])), parseDirective(normalizeInstruction(pair[1]))
		_, known := compareDirectives(x, y)
		assert.False(t, known)
	}
}

func TestRecurringInstructions(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"recurrence", "Do not compact receipts on every shutdown.", "Always compact receipts on shutdown.", true},
		{"explicit expansion", "Never refresh the manifest on each build.", "Always refresh the manifest on build (not just on release) to keep records current.", true},
		{"different schedule", "Never refresh the manifest on deployment.", "Always refresh the manifest on build.", false},
		{"condition", "Do not clear the cache on every restart.", "Always clear the cache on restart if corruption is detected.", false},
		{"different recipients", "Do not send logs on shutdown to customers.", "Always send logs on shutdown to staff.", false},
		{"recipient in expansion", "Always publish logs on startup (not just on deploy) to the audit service.", "Do not publish logs on every startup.", false},
		{"limited expansion", "Never clear the cache on restart.", "Always clear the cache on restart (not just after a crash) to reduce latency when in staging.", false},
		{"frequency", "Do not sync every folder on every save.", "Sync every folder on occasional saves.", false},
		{"uncertain", "Never update the schema at startup.", "Should we update the schema at startup?", false},
		{"modal", "Writers must always append a checksum.", "Writers must never append a checksum.", true},
		{"opposite switches", "Release agents must enable automatic merging for protected branches.", "Release agents must disable automatic merging for protected branches.", true},
		{"modal negation", "Workers must never enable audit exports.", "Workers must always enable audit exports.", true},
		{"contracted", "Workers mustn’t disable the status panel.", "Workers must disable the status panel.", true},
		{"can leave untouched", "Workers must not enable previews.", "Workers must not disable previews.", false},
		{"phrasal prefix", "Turn on invoice editing.", "Disable invoice editing.", true},
		{"phrasal suffix", "Switch the display off.", "Turn on the display.", true},
		{"phrasal negation", "Do not turn on compact mode.", "Enable compact mode.", true},
		{"explicit state", "Keep new account alerts enabled.", "New account alerts must be disabled.", true},
		{"qualified switch", "Keep notifications on for active jobs.", "Disable notifications for active jobs.", true},
		{"qualified visibility", "Show the launch badge during setup.", "Leave the launch badge hidden during setup.", true},
		{"same visible state", "Show the editor toolbar while editing.", "Keep the editor toolbar visible while editing.", false},
		{"visibility ban", "Never show client names.", "Display client names.", true},
		{"visibility command", "Workers must display the status banner.", "Workers must hide the status banner.", true},
		{"qualified agreement", "Keep retry enabled for queued uploads.", "Do not disable retry for queued uploads.", false},
		{"same state", "Leave signups off.", "Signups must be disabled.", false},
		{"negated state", "Email previews must not be enabled.", "Disable email previews.", false},
		{"separate state", "Set autosave to on.", "Disable autosave during import.", false},
		{"phrasal and named", "Turn previews on.", "previews=false", true},
		{"no state changes", "Never enable test logging.", "Never disable test logging.", false},
		{"compatible negative", "Workers must not disable auditing.", "Workers must enable auditing.", false},
		{"different switches", "Agents must enable build logs.", "Agents must enable test logs.", false},
		{"different actors", "Maintainers must enable preview.", "Guests must disable preview.", false},
		{"different environments", "Agents must enable logs in staging.", "Agents must disable logs in production.", false},
		{"different times", "Workers must disable pruning before import.", "Workers must enable pruning after import.", false},
		{"different conditions", "Workers must enable snapshots if online.", "Workers must disable snapshots if offline.", false},
		{"permissions", "Editors must permit anonymous downloads.", "Editors must deny anonymous downloads.", true},
		{"different download rules", "Editors must forbid guest exports.", "Editors must allow owner exports.", false},
		{"permitted", "Workers must not deny public exports.", "Workers must allow public exports.", false},
		{"keep scope", "Workers should permit card payments for registered accounts.", "Workers should prohibit card payments for registered accounts.", true},
		{"negative match", "Never warm caches on startup.", "Do not warm caches on every startup.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, p := range [][2]string{{tt.a, tt.b}, {tt.b, tt.a}} {
				topic, div, why := scoreClaimOverlap(liteClaims(p[0]), liteClaims(p[1]), p[0], p[1])
				assert.Equal(t, tt.want, meetsLiteThreshold(topic, div), "%s / %s (%s)", p[0], p[1], why)
				assert.Equal(t, tt.want, explicitlyOppose(p[0], p[1]))
			}
		})
	}
}

func TestLiteSharedTopics(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"exclusive value", "Show only cached prices on the cart page.", "Show only live discounted prices on the cart page.", true},
		{"exclusive recipients", "Display the alert only for administrators.", "Display the alert for all users.", true},
		{"opposing partial scopes", "Show draft status in every editor.", "Hide draft status in the mobile editor.", true},
		{"visibility extension", "Show the progress count on review cards.", "Display the progress count on review cards and task headers.", false},
		{"complementary bans", "Never hide the labels in preview.", "Do not hide the labels or tooltips in preview.", false},
		{"separate schedules", "Start the overnight billing export at midnight on weekdays.", "Start the overnight billing export after lunch on weekends.", false},
		{"explicit negation", "Do not archive the audit logs on weekdays.", "Archive the audit logs on weekdays.", true},
		{"different environments by label", "Send all service health events to the shared preview environment.", "Do not send service health events to production.", false},
		{"different environments", "Send all service health events to production.", "Do not send service health events to preview.", false},
		{"parallel choices", "Use Redis for the invoice session cache to reduce database load.", "Use Memcached for the invoice session cache to simplify operations.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
				topic, div, reason := scoreClaimOverlap(liteClaims(p[0]), liteClaims(p[1]), p[0], p[1])
				assert.Equal(t, tc.want, meetsLiteThreshold(topic, div), "%s / %s (%s)", p[0], p[1], reason)
			}
		})
	}
}

func TestRejectMalformedSignedSettings(t *testing.T) {
	for _, s := range []string{"offset=--1", "offset=+-1", "offset=- 1", "offset=+.", "offset=.1234567", "offset=-1e6", "offset=+12345678901234567"} {
		assert.Nil(t, parseSetting(s), s)
	}
}
