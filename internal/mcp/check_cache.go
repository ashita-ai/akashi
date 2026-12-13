package mcp

import (
	"sync"
	"time"
)

// checkCacheTTL is the maximum age of a cached check result before it is
// discarded. If an agent takes longer than this between akashi_check and
// akashi_trace, the check result is stale and won't be consulted.
const checkCacheTTL = 5 * time.Minute

// maxCheckCacheEntries bounds memory growth across long-running servers with
// many ephemeral MCP sessions.
const maxCheckCacheEntries = 4096

// checkCacheEntry records whether a check returned results for a session.
type checkCacheEntry struct {
	hadResults bool // true when the check returned at least one decision
	capturedAt time.Time
}

// checkCache tracks whether the most recent akashi_check per MCP session
// returned results, so handleTrace can nudge the agent to cite precedents.
// Keyed by MCP session ID.
type checkCache struct {
	mu         sync.Mutex
	cache      map[string]checkCacheEntry
	maxEntries int
}

func newCheckCache() *checkCache {
	return &checkCache{
		cache:      make(map[string]checkCacheEntry),
		maxEntries: maxCheckCacheEntries,
	}
}

// Store saves whether a check returned results for the given session,
// replacing any previous entry. Evicts expired or oldest entries when at capacity.
func (cc *checkCache) Store(sessionID string, hadResults bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	now := time.Now()
	if _, exists := cc.cache[sessionID]; !exists && cc.maxEntries > 0 && len(cc.cache) >= cc.maxEntries {
		// Sweep expired entries first.
		for k, v := range cc.cache {
			if now.Sub(v.capturedAt) > checkCacheTTL {
				delete(cc.cache, k)
			}
		}
		// If still at capacity, evict the oldest entry.
		if len(cc.cache) >= cc.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range cc.cache {
				if first || v.capturedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.capturedAt
					first = false
				}
			}
			if !first {
				delete(cc.cache, oldestKey)
			}
		}
	}
	cc.cache[sessionID] = checkCacheEntry{
		hadResults: hadResults,
		capturedAt: now,
	}
}

// HadResults returns whether the cached check for this session returned
// decisions and removes the entry. Consume-on-read ensures the precedent
// penalty in handleTrace fires at most once per check-then-trace cycle.
func (cc *checkCache) HadResults(sessionID string) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	entry, ok := cc.cache[sessionID]
	if !ok {
		return false
	}
	delete(cc.cache, sessionID)
	if time.Since(entry.capturedAt) > checkCacheTTL {
		return false
	}
	return entry.hadResults
}
