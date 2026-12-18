package ratelimit

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func closeLimiter(t *testing.T, m *MemoryLimiter) {
	t.Helper()
	if err := m.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
}

func TestMemoryLimiterAllowUnderBurst(t *testing.T) {
	m := NewMemoryLimiter(10, 5) // 10 rps, burst 5
	defer closeLimiter(t, m)

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		res, err := m.Allow(ctx, "k1")
		require.NoError(t, err, "request %d", i)
		assert.True(t, res.Allowed, "expected Allowed for request %d (within burst)", i)
		assert.Equal(t, 5, res.Limit, "Limit should equal burst")
		assert.GreaterOrEqual(t, res.Remaining, 0, "Remaining should be non-negative")
	}
}

func TestMemoryLimiterDenyAfterBurst(t *testing.T) {
	m := NewMemoryLimiter(10, 3) // 10 rps, burst 3
	defer closeLimiter(t, m)

	ctx := context.Background()
	// Exhaust the burst.
	for i := 0; i < 3; i++ {
		res, err := m.Allow(ctx, "k1")
		require.NoError(t, err)
		assert.True(t, res.Allowed, "expected Allowed for request %d", i)
	}

	// Next request should be denied.
	res, err := m.Allow(ctx, "k1")
	require.NoError(t, err)
	assert.False(t, res.Allowed, "expected denial after burst exhausted")
	assert.Equal(t, 0, res.Remaining, "Remaining should be 0 when denied")
	assert.False(t, res.ResetAt.IsZero(), "ResetAt should be set when denied")
}

func TestMemoryLimiterTokenRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMemoryLimiter(1000, 2)
		defer closeLimiter(t, m)
		check := func(want bool) {
			t.Helper()
			res, err := m.Allow(t.Context(), "k1")
			require.NoError(t, err)
			require.Equal(t, want, res.Allowed)
		}
		check(true)
		check(true)
		check(false)
		// One token per millisecond. A partial token must be preserved
		// across denied requests and must never be spendable on its own.
		time.Sleep(500 * time.Microsecond)
		check(false)
		time.Sleep(500 * time.Microsecond)
		check(true)
		check(false)
	})
}

func TestMemoryLimiterIndependentKeys(t *testing.T) {
	m := NewMemoryLimiter(10, 1) // burst 1
	defer closeLimiter(t, m)

	ctx := context.Background()
	// Exhaust key "a".
	res, _ := m.Allow(ctx, "a")
	assert.True(t, res.Allowed, "first request for 'a' should succeed")
	res, _ = m.Allow(ctx, "a")
	assert.False(t, res.Allowed, "second request for 'a' should be denied")

	// Key "b" should be unaffected.
	res, _ = m.Allow(ctx, "b")
	assert.True(t, res.Allowed, "first request for 'b' should succeed")
}

func TestMemoryLimiterConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Freeze time while the goroutines run. At 100 requests per second,
		// a scheduling delay of 10 ms would otherwise refill a token.
		m := NewMemoryLimiter(100, 50)
		defer closeLimiter(t, m)
		ctx := t.Context()
		var wg sync.WaitGroup
		var allowed [10]int
		for g := range allowed {
			wg.Go(func() {
				for range 10 {
					res, err := m.Allow(ctx, "shared")
					if err != nil {
						t.Errorf("goroutine %d: Allow error: %v", g, err)
						return
					}
					if res.Allowed {
						allowed[g]++
					}
				}
			})
		}
		wg.Wait()
		total := 0
		for _, n := range allowed {
			total += n
		}
		require.Equal(t, 50, total)
	})
}

func TestMemoryLimiterEvictStale(t *testing.T) {
	m := NewMemoryLimiter(10, 5)
	defer closeLimiter(t, m)

	ctx := context.Background()
	_, _ = m.Allow(ctx, "stale")

	// Manually backdate the bucket.
	m.mu.Lock()
	m.buckets["stale"].lastAccess = time.Now().Add(-15 * time.Minute)
	m.mu.Unlock()

	m.evictStale()

	m.mu.Lock()
	_, exists := m.buckets["stale"]
	m.mu.Unlock()

	assert.False(t, exists, "expected stale bucket to be evicted")
}

func TestMemoryLimiterEvictKeepsRecent(t *testing.T) {
	m := NewMemoryLimiter(10, 5)
	defer closeLimiter(t, m)

	ctx := context.Background()
	_, _ = m.Allow(ctx, "recent")

	m.evictStale()

	m.mu.Lock()
	_, exists := m.buckets["recent"]
	m.mu.Unlock()

	assert.True(t, exists, "expected recent bucket to survive eviction")
}

func TestMemoryLimiterCloseIdempotent(t *testing.T) {
	m := NewMemoryLimiter(10, 5)
	// Double close should not panic.
	require.NoError(t, m.Close(), "first Close")
	require.NoError(t, m.Close(), "second Close")
}

func TestNoopLimiterAlwaysAllows(t *testing.T) {
	var l NoopLimiter
	ctx := context.Background()
	for i := 0; i < 1000; i++ {
		res, err := l.Allow(ctx, "anything")
		require.NoError(t, err)
		assert.True(t, res.Allowed, "NoopLimiter should always return Allowed")
		assert.Equal(t, 0, res.Limit, "NoopLimiter Limit should be 0 (disabled)")
	}
	require.NoError(t, l.Close())
}

func TestMemoryLimiterTokensCapAtBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMemoryLimiter(1000, 3)
		defer closeLimiter(t, m)
		_, err := m.Allow(t.Context(), "k1")
		require.NoError(t, err)
		// Give this bucket time to earn many tokens without reaching eviction.
		time.Sleep(30 * time.Second)
		for i := range 4 {
			res, err := m.Allow(t.Context(), "k1")
			require.NoError(t, err)
			require.Equal(t, i < 3, res.Allowed, "request %d after idle period", i)
		}
	})
}

func TestMemoryLimiterResultHeaders(t *testing.T) {
	m := NewMemoryLimiter(10, 3) // 10 rps, burst 3
	defer closeLimiter(t, m)

	ctx := context.Background()

	// First request: 3 burst, 2 remaining after consuming one.
	res, err := m.Allow(ctx, "hdr")
	require.NoError(t, err)
	assert.True(t, res.Allowed)
	assert.Equal(t, 3, res.Limit)
	assert.Equal(t, 2, res.Remaining)

	// Second request: 1 remaining.
	res, err = m.Allow(ctx, "hdr")
	require.NoError(t, err)
	assert.True(t, res.Allowed)
	assert.Equal(t, 3, res.Limit)
	assert.Equal(t, 1, res.Remaining)

	// Third request: 0 remaining.
	res, err = m.Allow(ctx, "hdr")
	require.NoError(t, err)
	assert.True(t, res.Allowed)
	assert.Equal(t, 3, res.Limit)
	assert.Equal(t, 0, res.Remaining)

	// Fourth request: denied, ResetAt in the future.
	res, err = m.Allow(ctx, "hdr")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	assert.Equal(t, 0, res.Remaining)
	assert.True(t, res.ResetAt.After(time.Now()), "ResetAt should be in the future")
}
