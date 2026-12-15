package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Canonicalization decides which parameters join. Too little and real
// collisions are missed; too much and unrelated parameters are merged, which
// manufactures conflicts and destroys the one property this feature has —
// that a detection built on a binding is certain.
func TestBindingCanonicalize_SpellingVariantsJoin(t *testing.T) {
	variants := []string{
		"qdrant.create_field_index_on_startup",
		"Qdrant.CreateFieldIndex_on_startup",
		"qdrant create field index on startup",
		"qdrant-create-field-index-on-startup",
		"  QDRANT/CREATE/FIELD/INDEX/ON/STARTUP  ",
	}
	var key string
	for _, v := range variants {
		b := Binding{Parameter: v, Value: "true"}
		require.NoError(t, b.Canonicalize(), "variant %q", v)
		if key == "" {
			key = b.ParameterKey
			continue
		}
		assert.Equal(t, key, b.ParameterKey, "variant %q must canonicalize like the others", v)
	}
	assert.Equal(t, "qdrant.create.field.index.on.startup", key)
}

// Values are compared, never interpreted. Deciding "5m" and "300s" are the
// same requires the parameter's type, which is not recorded, so treating them
// as equal would be a guess — and a guess that suppresses a real conflict.
func TestBindingCanonicalize_ValuesAreNotInterpreted(t *testing.T) {
	for _, pair := range [][2]string{
		{"5m", "300s"},
		{"true", "yes"},
		{"1", "1.0"},
	} {
		a := Binding{Parameter: "p", Value: pair[0]}
		b := Binding{Parameter: "p", Value: pair[1]}
		require.NoError(t, a.Canonicalize())
		require.NoError(t, b.Canonicalize())
		assert.NotEqual(t, a.ValueKey, b.ValueKey,
			"%q and %q must stay distinct — equating them needs a type we do not have", pair[0], pair[1])
	}
}

// Case and separator differences in a VALUE should not read as disagreement.
func TestBindingCanonicalize_ValueSpellingIsNormalized(t *testing.T) {
	a := Binding{Parameter: "p", Value: "PostgreSQL Only"}
	b := Binding{Parameter: "p", Value: "postgresql-only"}
	require.NoError(t, a.Canonicalize())
	require.NoError(t, b.Canonicalize())
	assert.Equal(t, a.ValueKey, b.ValueKey)
}

func TestBindingCanonicalize_Rejects(t *testing.T) {
	cases := map[string]Binding{
		"empty parameter":      {Parameter: "", Value: "x"},
		"blank parameter":      {Parameter: "   ", Value: "x"},
		"empty value":          {Parameter: "p", Value: ""},
		"separator-only param": {Parameter: "...", Value: "x"},
		"separator-only value": {Parameter: "p", Value: "___"},
		"over-long parameter":  {Parameter: strings.Repeat("a", maxBindingParameterLen+1), Value: "x"},
		"over-long value":      {Parameter: "p", Value: strings.Repeat("a", maxBindingValueLen+1)},
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, b.Canonicalize())
		})
	}
}

// A decision that binds the same parameter twice contradicts itself inside a
// single trace. That is a caller bug, and storing it would mean re-discovering
// it later as a conflict between a decision and itself.
func TestCanonicalizeBindings_RejectsIntraDecisionDuplicate(t *testing.T) {
	_, err := CanonicalizeBindings([]Binding{
		{Parameter: "cache.ttl", Value: "5m"},
		{Parameter: "Cache TTL", Value: "10m"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bound twice")
}

// Binding the same parameter to the same value twice is still a duplicate:
// the row is redundant and the unique constraint would reject it at insert.
func TestCanonicalizeBindings_RejectsDuplicateEvenWhenValuesAgree(t *testing.T) {
	_, err := CanonicalizeBindings([]Binding{
		{Parameter: "cache.ttl", Value: "5m"},
		{Parameter: "cache.ttl", Value: "5m"},
	})
	assert.Error(t, err)
}

func TestCanonicalizeBindings_EnforcesFanOutLimit(t *testing.T) {
	many := make([]Binding, MaxBindingsPerDecision+1)
	for i := range many {
		many[i] = Binding{Parameter: string(rune('a'+i%26)) + strings.Repeat("x", i), Value: "v"}
	}
	_, err := CanonicalizeBindings(many)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds the limit")
}

func TestCanonicalizeBindings_EmptyIsNotAnError(t *testing.T) {
	out, err := CanonicalizeBindings(nil)
	require.NoError(t, err)
	assert.Nil(t, out, "bindings are optional; absent must stay absent rather than becoming an empty slice")
}

func TestCanonicalizeBindings_PreservesRawSpelling(t *testing.T) {
	out, err := CanonicalizeBindings([]Binding{{Parameter: "  Cache TTL  ", Value: "  5 Minutes "}})
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, "Cache TTL", out[0].Parameter, "the agent's spelling is what a human reads back")
	assert.Equal(t, "5 Minutes", out[0].Value)
	assert.Equal(t, "cache.ttl", out[0].ParameterKey)
	assert.Equal(t, BindingProvenanceDeclared, out[0].Provenance)
}

func TestBindingCanonicalize_Provenance(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		want     string
		wantErr  bool
		errMatch string
	}{
		{
			name: "empty defaults to declared",
			in:   "",
			want: BindingProvenanceDeclared,
		},
		{
			name: "explicit declared accepted",
			in:   BindingProvenanceDeclared,
			want: BindingProvenanceDeclared,
		},
		{
			name: "explicit extracted accepted",
			in:   BindingProvenanceExtracted,
			want: BindingProvenanceExtracted,
		},
		{
			name:     "unknown provenance rejected",
			in:       "inferred",
			wantErr:  true,
			errMatch: "invalid provenance",
		},
		{
			name:     "uppercase provenance rejected",
			in:       "DECLARED",
			wantErr:  true,
			errMatch: "invalid provenance",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := Binding{Parameter: "cache.ttl", Value: "5m", Provenance: tc.in}
			err := b.Canonicalize()
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMatch)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, b.Provenance)
		})
	}
}

func TestMergeAndDeduplicateBindings(t *testing.T) {
	makeDistinct := func(prefix string, n int) []Binding {
		out := make([]Binding, n)
		for i := range n {
			out[i] = Binding{
				Parameter: prefix + "." + string(rune('a'+i%26)) + strings.Repeat("x", i/26),
				Value:     "val",
			}
		}
		return out
	}

	tests := []struct {
		name              string
		declared          []Binding
		extracted         []Binding
		wantParams        []string
		wantProvenances   []string
		wantCanonFailWith string
	}{
		{
			name:       "both empty returns nil",
			declared:   nil,
			extracted:  nil,
			wantParams: nil,
		},
		{
			name:            "declared only keeps declared provenance",
			declared:        []Binding{{Parameter: "cache.ttl", Value: "5m"}},
			extracted:       nil,
			wantParams:      []string{"cache.ttl"},
			wantProvenances: []string{BindingProvenanceDeclared},
		},
		{
			name:            "extracted only gets extracted provenance",
			declared:        nil,
			extracted:       []Binding{{Parameter: "retry.max", Value: "3"}},
			wantParams:      []string{"retry.max"},
			wantProvenances: []string{BindingProvenanceExtracted},
		},
		{
			name: "declared wins on canonical key collision with extracted",
			declared: []Binding{
				{Parameter: "Cache TTL", Value: "5m"},
			},
			extracted: []Binding{
				{Parameter: "cache_ttl", Value: "10m"},
				{Parameter: "retry.max", Value: "3"},
			},
			wantParams:      []string{"Cache TTL", "retry.max"},
			wantProvenances: []string{BindingProvenanceDeclared, BindingProvenanceExtracted},
		},
		{
			name:     "invalid extracted bindings are silently dropped",
			declared: []Binding{{Parameter: "cache.ttl", Value: "5m"}},
			extracted: []Binding{
				{Parameter: "", Value: "missing-param"},
				{Parameter: "missing.val", Value: "   "},
				{Parameter: "...", Value: "x"},
				{Parameter: "bad.prov", Value: "1", Provenance: "bogus"},
				{Parameter: strings.Repeat("a", maxBindingParameterLen+1), Value: "1"},
				{Parameter: "good.param", Value: "yes"},
			},
			wantParams:      []string{"cache.ttl", "good.param"},
			wantProvenances: []string{BindingProvenanceDeclared, BindingProvenanceExtracted},
		},
		{
			name:     "extracted self-contradiction drops ALL extracted entries for that canonical key",
			declared: nil,
			extracted: []Binding{
				{Parameter: "cache.ttl", Value: "5m"},
				{Parameter: "Cache TTL", Value: "10m"},
				{Parameter: "unique.key", Value: "on"},
			},
			wantParams:      []string{"unique.key"},
			wantProvenances: []string{BindingProvenanceExtracted},
		},
		{
			name:     "extracted duplicate with same value also drops ALL entries for that key",
			declared: nil,
			extracted: []Binding{
				{Parameter: "cache.ttl", Value: "5m"},
				{Parameter: "cache_ttl", Value: "5m"},
				{Parameter: "other.key", Value: "1"},
			},
			wantParams:      []string{"other.key"},
			wantProvenances: []string{BindingProvenanceExtracted},
		},
		{
			name: "duplicate declared bindings are preserved untouched so CanonicalizeBindings still hard-fails",
			declared: []Binding{
				{Parameter: "cache.ttl", Value: "5m"},
				{Parameter: "Cache TTL", Value: "10m"},
			},
			extracted: []Binding{
				{Parameter: "cache_ttl", Value: "15m"},
				{Parameter: "retry.max", Value: "3"},
			},
			wantParams:        []string{"cache.ttl", "Cache TTL", "retry.max"},
			wantProvenances:   []string{BindingProvenanceDeclared, BindingProvenanceDeclared, BindingProvenanceExtracted},
			wantCanonFailWith: "bound twice",
		},
		{
			name:      "all extracted invalid returns nil when declared empty",
			declared:  nil,
			extracted: []Binding{{Parameter: "", Value: ""}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MergeAndDeduplicateBindings(tc.declared, tc.extracted)
			if tc.wantParams == nil {
				assert.Nil(t, got)
				return
			}
			require.Len(t, got, len(tc.wantParams))
			for i := range got {
				assert.Equal(t, tc.wantParams[i], got[i].Parameter)
				assert.Equal(t, tc.wantProvenances[i], got[i].Provenance)
			}
			if tc.wantCanonFailWith != "" {
				_, err := CanonicalizeBindings(got)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantCanonFailWith)
			} else {
				canon, err := CanonicalizeBindings(got)
				require.NoError(t, err)
				assert.Len(t, canon, len(got))
			}
		})
	}

	t.Run("caps merged result at MaxBindingsPerDecision without dropping declared", func(t *testing.T) {
		declared := makeDistinct("decl", MaxBindingsPerDecision-2)
		extracted := makeDistinct("ext", 5)

		got := MergeAndDeduplicateBindings(declared, extracted)
		require.Len(t, got, MaxBindingsPerDecision)
		for i := range MaxBindingsPerDecision - 2 {
			assert.Equal(t, BindingProvenanceDeclared, got[i].Provenance)
		}
		for i := MaxBindingsPerDecision - 2; i < MaxBindingsPerDecision; i++ {
			assert.Equal(t, BindingProvenanceExtracted, got[i].Provenance)
		}
	})

	t.Run("never drops declared even when declared exceeds MaxBindingsPerDecision", func(t *testing.T) {
		declared := makeDistinct("decl", MaxBindingsPerDecision+2)
		extracted := makeDistinct("ext", 3)

		got := MergeAndDeduplicateBindings(declared, extracted)
		require.Len(t, got, MaxBindingsPerDecision+2)
		for _, b := range got {
			assert.Equal(t, BindingProvenanceDeclared, b.Provenance)
		}
		_, err := CanonicalizeBindings(got)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds the limit")
	})
}

func TestBindingComparisonValueKey(t *testing.T) {
	for _, tc := range []struct{ value, stored, compared string }{
		{" -1 ", "1", "-1"}, {"1", "1", "1"}, {"-5", "5", "-5"},
		{".5", "5", ".5"}, {"-.5", "5", "-.5"}, {"-.25%", "25%", "-.25%"},
		{"-1s", "1s", "-1s"}, {"-1 S", "1.s", "-1.s"}, {"1.0", "1.0", "1.0"},
		{".NET", "net", "net"}, {"PostgreSQL Only", "postgresql.only", "postgresql.only"},
		{"postgresql-only", "postgresql.only", "postgresql.only"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			b := Binding{Parameter: "setting", Value: tc.value}
			require.NoError(t, b.Canonicalize())
			assert.Equal(t, tc.stored, b.ValueKey)
			assert.Equal(t, tc.compared, b.ComparisonValueKey())
			b.ValueKey = b.ComparisonValueKey()
			assert.Equal(t, tc.compared, b.ComparisonValueKey())
		})
	}
}

func TestBindingSearchKey(t *testing.T) {
	for _, q := range []string{"cache.ttl", " CacheTTL ", "cache_ttl", "CACHE-TTL", "cache:ttl", "cache/ttl"} {
		assert.Equal(t, "cache.ttl", BindingSearchKey(q), q)
	}
	for q, key := range map[string]string{
		"feature.issue.123":   "feature.issue.123",
		"worker.2.maxRetries": "worker.2.max.retries",
		"cache.ttl[zone_2a]":  "cache.ttl[zone.2a]",
		"cache.ttl[zone.2a]":  "cache.ttl[zone.2a]",
		"cache.<zone>.ttl":    "cache.<zone>.ttl",
	} {
		assert.Equal(t, key, BindingSearchKey(q), q)
	}
	for _, q := range []string{"v1.2.3", "x.2", "x.y[z", "x.y[]", "x.y[zone*]", "x.y>5", "x.<y", "x.<>.y", "x.y OR z"} {
		assert.Empty(t, BindingSearchKey(q), q)
	}
	for _, q := range []string{"", "cache", "cache ttl", "cache.ttl OR timeout", "-cache.ttl", "cache.ttl*", "cache.ttl?", "cache..ttl", "v1.2", strings.Repeat("x", 200) + ".y"} {
		assert.Empty(t, BindingSearchKey(q), q)
	}
}
