package conflicts

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// Compare the two overlap paths, including repeated terms, disjoint rows
// and threshold boundaries. Reversing a decision can swap paths.
func TestLiteIndexedOverlap(t *testing.T) {
	var claims []*liteClaim
	for i := range 96 {
		claims = append(claims, &liteClaim{words: uniqueWords(fmt.Sprintf("item-%d region-%d scope-%d repeat repeat", i, i%4, i%9))})
	}
	index := newLiteOverlapIndex(claims)
	for _, query := range []string{"item-12 region-0 scope-3 repeat", "nothing matches", "repeat", "item-12 region-0 scope-3", "scope-7 item-95 region-3", ""} {
		words := uniqueWords(query)
		row := index.intersections(words)
		require.Len(t, row, len(claims))
		for i, count := range row {
			other := claims[i].words
			require.Equal(t, jaccardSimilarity(words, other), jaccardRatio(count, len(words), len(other)), "row %d query %s", i, query)
		}
	}
}

func BenchmarkLiteLongLists(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		a, c := make([]string, n), make([]string, n)
		for i := range n {
			a[i] = fmt.Sprintf("Record gate %04d in queue.", i)
			c[i] = fmt.Sprintf("Record gate %04d in batch.", i)
		}
		left, right := prepareLiteOutcome(a, "Record gate in queue."), prepareLiteOutcome(c, "Record gate in batch.")
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				scoreLiteOutcomes(left, right)
			}
		})
	}
}
