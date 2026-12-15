package conflicts

import (
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"
)

func TestBoundedSetting(t *testing.T) {
	for _, tt := range []struct {
		a, b     string
		conflict bool
	}{
		{"Set the worker count to between 3 and 8 inclusive.", "Worker count must be at least 9.", true},
		{"Set the worker count to between 3 and 8 inclusive.", "Worker count must be 5.", false},
		{"Keep the worker count between 3 and 8.", "Set worker count to 9.", true},
		{"Queue size must be between 20 and 30.", "Queue size must be between 30 and 40.", false},
		{"Queue size must be between 20 and 30.", "Queue size must be between 31 and 40.", true},
		{"Set timeout to between 500 ms and 1 second.", "timeout > 1s", true},
		{"Set timeout to between 500 ms and 1 second.", "timeout >= 1s", false},
		{"Set timeout to between 1 and 2 minutes.", "timeout < 60 seconds", true},
		{"Set timeout to between 1 and 2 minutes.", "timeout = 120 seconds", false},
		{"Set offset to between -1 and -.25.", "offset > -.25", true},
		{"Set offset to between -1 and -.25.", "offset >= -0.2500", false},
		{"ratio must be between .01% and .02%.", "ratio=0.1%", true},
		{"ratio must be between .01% and .02%.", "ratio=0.1", false},
		{"window must be between 1 and 10 ms.", "window=5%", false},
		{"limit must be between 2 and 4 per account.", "limit=5 per account", true},
		{"limit must be between 2 and 4 per account.", "limit=5 per workspace", false},
		{"Set retry count to between 3 and 5.", "Set replica count to 7.", false},
		{"Keep logs for between 1 and 2 weeks.", "Retain logs for 15 days.", true},
		{"delay must be at least 5 seconds and at most 1 minute.", "delay=70s", true},
		{"delay must be at least 5 seconds and at most 1 minute.", "delay=60s", false},
		{"cache_age must be from 2 to 5 minutes.", "cache_age=301s", true},
		{"Set debounce to 250 to 500 ms.", "debounce < .25s", true},
		{"Set debounce to 250 to 500 ms.", "debounce = .25s", false},
		{"Window must be between 2 and 3 seconds in staging.", "Window must be 1 second in production.", false},
		{"Change timeout from 2 to 4 seconds.", "timeout=1s", false},
		{"Move workers between 2 and 4 queues.", "workers=1", false},
	} {
		t.Run(tt.a+" vs "+tt.b, func(t *testing.T) {
			for _, p := range [][2]string{{tt.a, tt.b}, {tt.b, tt.a}} {
				assert.Equal(t, tt.conflict, explicitlyOppose(p[0], p[1]))
				topic, div, reason := scoreClaimOverlap(liteClaims(p[0]), liteClaims(p[1]), p[0], p[1])
				assert.Equal(t, tt.conflict, meetsLiteThreshold(topic, div), reason)
			}
		})
	}
}

func TestSkipUnclearRanges(t *testing.T) {
	for _, v := range []string{"between 8 and 4", "between 800 ms and 0.1s", "between .1 and 1e3", "between 4% and 20ms", "between 1 minute and 2", "between 1 and at most 4", "at least 2 and 4", "between 1 and 3 or 5", "between 1 and 2 when active", "between 4 and 6 exclusive", "from 1 to 2 to 3", "between 1 to 2", "between between 1 and 2", "between 12345678901234567 and 100000000000000000"} {
		assert.Nil(t, parseSetting("limit must be "+v), v)
	}
}

// Compare the parser with a small independent oracle. For intervals
// with integer endpoints a half-unit grid always contains a witness if
// they overlap, including intersections consisting of one endpoint.
func TestIntervalEndpoints(t *testing.T) {
	type sample struct {
		text  string
		marks uint16
		value *setting
	}
	var intervals []sample
	for low := -2; low <= 2; low++ {
		for high := low; high <= 2; high++ {
			for _, left := range []string{"[", "("} {
				for _, right := range []string{"]", ")"} {
					text := fmt.Sprintf("offset must lie in %s%d, %d%s", left, low, high, right)
					var marks uint16
					for p := -4; p <= 4; p++ {
						if (2*low < p || 2*low == p && left == "[") && (2*high > p || 2*high == p && right == "]") {
							marks |= 1 << (p + 4)
						}
					}
					value := parseSetting(text)
					if marks == 0 {
						require.Nil(t, value, text)
						continue
					}
					require.NotNil(t, value, text)
					intervals = append(intervals, sample{text, marks, value})
				}
			}
		}
	}
	for _, a := range intervals {
		for _, b := range intervals {
			assert.Equal(t, a.marks&b.marks == 0, disjointSettings(a.value, b.value), "%s vs %s", a.text, b.text)
		}
	}
}

func TestBoundedSettingSQLite(t *testing.T) {
	db := openTestDB(t)
	scorer := NewLiteScorer(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, test := range []struct {
		a, b string
		want int
	}{
		{"Set jitter to a value in [-.25, .75).", "Jitter must be at least 0.75.", 1},
		{"Set jitter to a value in [-.25, .75].", "Jitter must be at least 0.75.", 0},
		{"Use between 2 and 6 seconds for tracker.interval.", "Cap tracker.interval at 1200ms.", 1},
		{"Minimum allowed burst is 12.", "Maximum allowed burst is 11.", 1},
		{"Require delta to be above 5.", "Delta must not exceed 5.", 1},
		{"Keep block size between 2 and 6 for mobile.", "Set block size between 8 and 12 for desktop.", 0},
		{"Keep block size between 2 and 6 for mobile.", "Set block size between 8 and 12 for mobile.", 1},
		{"Limit queue depth to 6.", "Set queue depth to at least 7.", 1},
		{"Set pacing to between 1 and 2 milliseconds.", "Pacing must be 1500 microseconds.", 0},
		{"Pin pacing to 999 microseconds.", "Pacing must be between 1 and 2 milliseconds.", 1},
		{"Timeout must fall between 1 and 3 hours.", "timeout must be no greater than 50 minutes.", 1},
	} {
		for _, reverse := range []bool{false, true} {
			org, a, b := uuid.New(), uuid.New(), uuid.New()
			insertTestDecision(t, db, a, org, "author-a", "settings", test.a)
			insertTestDecision(t, db, b, org, "author-b", "settings", test.b)
			if reverse {
				a = b
			}
			scorer.ScoreForDecision(t.Context(), a, org)
			var n int
			require.NoError(t, db.QueryRow("SELECT count(*) FROM scored_conflicts WHERE org_id = ?", org.String()).Scan(&n))
			assert.Equal(t, test.want, n, "%s / %s (reverse %v)", test.a, test.b, reverse)
		}
	}
}
