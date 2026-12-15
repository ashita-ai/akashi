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

// checkCache tracks whether the most recent akashi_check per MCP session
// offered a hint, so handleTrace can nudge the agent to cite precedents.
// Keyed by MCP session ID.
type checkCache struct {
	mu         sync.Mutex
	cache      map[string]time.Time
	maxEntries int
}

func newCheckCache() *checkCache {
	return &checkCache{
		cache:      make(map[string]time.Time),
		maxEntries: maxCheckCacheEntries,
	}
}

// Store saves whether a check offered a hint for the given session,
// replacing any previous entry. Evicts expired or oldest entries when at capacity.
func (cc *checkCache) Store(sessionID string, offeredHint bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if !offeredHint {
		delete(cc.cache, sessionID)
		return
	}
	now := time.Now()
	if _, exists := cc.cache[sessionID]; !exists && cc.maxEntries > 0 && len(cc.cache) >= cc.maxEntries {
		// Sweep expired entries first.
		for k, v := range cc.cache {
			if now.Sub(v) > checkCacheTTL {
				delete(cc.cache, k)
			}
		}
		// If still at capacity, evict the oldest entry.
		if len(cc.cache) >= cc.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range cc.cache {
				if first || v.Before(oldestTime) {
					oldestKey = k
					oldestTime = v
					first = false
				}
			}
			if !first {
				delete(cc.cache, oldestKey)
			}
		}
	}
	cc.cache[sessionID] = now
}

// TakeHint consumes the session's citation reminder on the first trace.
func (cc *checkCache) TakeHint(sessionID string) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	when, ok := cc.cache[sessionID]
	delete(cc.cache, sessionID)
	return ok && time.Since(when) <= checkCacheTTL
}
