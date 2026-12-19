package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestParseParameterNamespace(t *testing.T) {
	t.Run("normalizes spelling variants and preserves scope", func(t *testing.T) {
		ns, err := ParseParameterNamespace("  CacheTTL[us_east_1] ")
		require.NoError(t, err)
		assert.Equal(t, "cache.ttl[us.east.1]", ns.CanonicalKey)
		assert.Equal(t, []string{"cache", "ttl"}, ns.Segments)
		assert.Equal(t, "us.east.1", ns.Scope)
	})

	t.Run("accepts template segments", func(t *testing.T) {
		ns, err := ParseParameterNamespace("cache.<region>.ttl")
		require.NoError(t, err)
		assert.Equal(t, "cache.<region>.ttl", ns.CanonicalKey)
		assert.Equal(t, []string{"cache", "<region>", "ttl"}, ns.Segments)
		assert.Empty(t, ns.Scope)
	})

	t.Run("rejects malformed namespace syntax", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"   ",
			"cache.ttl[]",
			"cache.ttl[unclosed",
			"cache.ttl]extra",
			"cache.<>.ttl",
			"cache.<unclosed.ttl",
			"cache.ttl\x00evil",
			"cache.ttl\nline2",
			"...",
		} {
			_, err := ParseParameterNamespace(bad)
			assert.Error(t, err, "expected error for %q", bad)
		}
	})
}

func TestTypedBindingValuesEquivalent(t *testing.T) {
	tests := []struct {
		name     string
		paramKey string
		valA     string
		valB     string
		want     bool
	}{
		// Exact duration equivalence (including the study-plan example).
		{"15s equals 15000ms", "conflict.llm.timeout", "15s", "15000ms", true},
		{"15 seconds equals 15000 ms", "conflict.llm.timeout", "15 seconds", "15000 ms", true},
		{"5m equals 300s (unambiguous peer establishes duration)", "cache.setting", "5m", "300s", true},
		{"5m equals 5.0m on duration param", "cache.ttl", "5m", "5.0m", true},
		{"5m vs 5.0m on non-duration param stays distinct", "budget.cap", "5m", "5.0m", false},
		{"5M is not minutes", "cache.ttl", "5M", "300s", false},
		{"compound duration equals single unit", "request.timeout", "1m30s", "90s", true},
		{"compound duration with spaces equals single unit", "request.timeout", "1h 30m", "5400s", true},
		{"microsecond unicode and ascii agree", "db.latency", "500µs", "0.5ms", true},
		{"1 day equals 24 hours", "session.retention", "1 day", "24h", true},
		{"1 week equals 7 days", "audit.retention", "1w", "7 days", true},
		{"different durations conflict", "conflict.llm.timeout", "15s", "120s", false},
		{"compound reversed order rejected as raw", "request.timeout", "30s1m", "90s", false},

		// Exact byte-size equivalence (SI vs IEC strictly separated, bits rejected).
		{"1024 MiB equals 1 GiB", "memory.limit", "1024 MiB", "1 GiB", true},
		{"1000 MB equals 1 GB", "disk.quota", "1000 MB", "1 GB", true},
		{"1024 B equals 1 KiB", "buffer.size", "1024 B", "1 KiB", true},
		{"1000 bytes equals 1 KB", "buffer.size", "1000 bytes", "1 KB", true},
		{"SI 1 GB does NOT equal IEC 1 GiB", "memory.limit", "1 GB", "1 GiB", false},
		{"megabits Mb stays raw and does not match MB", "bandwidth.cap", "100 Mb", "100 MB", false},
		{"bare lowercase b stays raw", "buffer.size", "1024b", "1KiB", false},
		{"different byte sizes conflict", "memory.limit", "512 MiB", "1 GiB", false},

		// Percentages.
		{"50% equals 50.0 percent", "sampling.rate", "50%", "50.0 percent", true},
		{"50% equals 50 pct", "sampling.rate", "50%", "50 pct", true},
		{"50% does NOT equal bare 0.5", "sampling.rate", "50%", "0.5", false},
		{"5% vs 10% conflict", "sampling.rate", "5%", "10%", false},

		// Bare numbers, booleans, and prose stay uninterpreted.
		{"bare 1 vs 1.0 stay distinct", "schema.version", "1", "1.0", false},
		{"true vs yes stay distinct", "feature.enabled", "true", "yes", false},
		{"duration vs byte size never match", "setting", "1s", "1GB", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, TypedBindingValuesEquivalent(tc.paramKey, tc.valA, tc.valB))
			// Symmetry invariant: order of arguments must never change the result.
			assert.Equal(t, tc.want, TypedBindingValuesEquivalent(tc.paramKey, tc.valB, tc.valA), "asymmetric result")
		})
	}
}

func TestEvaluateBindingJoin(t *testing.T) {
	t.Run("different parameters do not match", func(t *testing.T) {
		v, err := EvaluateBindingJoin(
			model.Binding{Parameter: "llm.timeout", Value: "15s"},
			model.Binding{Parameter: "db.timeout", Value: "30s"},
			"", "",
		)
		require.NoError(t, err)
		assert.Equal(t, JoinNoMatch, v.Status)
	})

	t.Run("spelling variants with equivalent raw value agree", func(t *testing.T) {
		v, err := EvaluateBindingJoin(
			model.Binding{Parameter: "ConflictLLMTimeout", Value: "15s"},
			model.Binding{Parameter: "conflict_llm_timeout", Value: "15s"},
			"", "",
		)
		require.NoError(t, err)
		assert.Equal(t, JoinEquivalentRaw, v.Status)
		assert.Equal(t, "conflict.llm.timeout", v.ParameterKey)
	})

	t.Run("equivalent duration units join as typed agreement, not conflict", func(t *testing.T) {
		v, err := EvaluateBindingJoin(
			model.Binding{Parameter: "conflict_llm_timeout", Value: "15s"},
			model.Binding{Parameter: "conflict.llm.timeout", Value: "15000ms"},
			"", "",
		)
		require.NoError(t, err)
		assert.Equal(t, JoinEquivalentTyped, v.Status)
		assert.Equal(t, BindingValueDuration, v.ValueA.Kind)
		assert.Equal(t, BindingValueDuration, v.ValueB.Kind)
	})

	t.Run("distinct durations produce deterministic conflict", func(t *testing.T) {
		v, err := EvaluateBindingJoin(
			model.Binding{Parameter: "conflict_llm_timeout", Value: "15s"},
			model.Binding{Parameter: "conflict.llm.timeout", Value: "120s"},
			"", "",
		)
		require.NoError(t, err)
		assert.Equal(t, JoinConflict, v.Status)
	})

	t.Run("prose elaboration stays non-contradictory mismatch", func(t *testing.T) {
		v, err := EvaluateBindingJoin(
			model.Binding{Parameter: "seedwire.wire.version8", Value: "lane F PLAN"},
			model.Binding{Parameter: "seedwire.wire.version8", Value: "PLAN with matviews declaration (lane F)"},
			"", "",
		)
		require.NoError(t, err)
		assert.Equal(t, JoinNonContradictoryMismatch, v.Status)
	})

	t.Run("wired into IsNonContradictoryBindingMismatch for both Cloud and Lite scorers", func(t *testing.T) {
		assert.True(t, IsNonContradictoryBindingMismatch("conflict.llm.timeout", "15s", "15000ms", "", ""))
		assert.True(t, IsNonContradictoryBindingMismatch("memory.limit", "1024 MiB", "1 GiB", "", ""))
		assert.False(t, IsNonContradictoryBindingMismatch("conflict.llm.timeout", "15s", "120s", "", ""))
		assert.False(t, IsNonContradictoryBindingMismatch("memory.limit", "1 GB", "1 GiB", "", ""))
	})
}

func FuzzParseTypedBindingValue(f *testing.F) {
	for _, seed := range []string{
		"15s", "15000ms", "5m", "300s", "1h30m", "1024 MiB", "1 GiB", "1000 MB", "1 GB",
		"50%", "-1s", "+0.5ms", "999999999999999999999999s", "1m2m", "0ns", "", " ", "true",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		v := ParseTypedBindingValue(raw)
		v2 := ParseTypedBindingValue(raw)
		if v.Kind != BindingValueRaw {
			require.NotNil(t, v.Amount)
			assert.True(t, v.Equal(v2), "reflexivity failed for %q", raw)
		}
		assert.Equal(t,
			TypedBindingValuesEquivalent("cache.ttl", raw, "15s"),
			TypedBindingValuesEquivalent("cache.ttl", "15s", raw),
			"symmetry failed for %q", raw,
		)
	})
}
