package authz

import (
	"strings"
	"sync"
	"time"
)

// GrantCache is a short-TTL in-memory cache for LoadGrantedSet results.
// It eliminates 2-3 DB queries per request for non-admin users by caching
// the set of agent_ids each caller can access.
//
// Key: "org_id:subject_uuid" (from JWT claims).
// Value: map[string]bool (set of accessible agent_ids) + expiry time.
// A nil map value means unrestricted (admin).
type GrantCache struct {
	mu        sync.RWMutex
	entries   map[string]cachedEntry
	ttl       time.Duration
	done      chan struct{}
	closeOnce sync.Once
}

type cachedEntry struct {
	granted   map[string]bool
	expiresAt time.Time
}

// NewGrantCache creates a new cache with the given TTL.
// Call Close to stop the background eviction goroutine.
func NewGrantCache(ttl time.Duration) *GrantCache {
	c := &GrantCache{
		entries: make(map[string]cachedEntry),
		ttl:     ttl,
		done:    make(chan struct{}),
	}
	go c.evictLoop()
	return c
}

// Get returns the cached granted set and true if a valid entry exists.
// Returns nil, false on miss or expiry.
func (c *GrantCache) Get(key string) (map[string]bool, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return cloneGrantedSet(entry.granted), true
}

// Set stores a granted set with the configured TTL.
func (c *GrantCache) Set(key string, granted map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.entries[key] = cachedEntry{
		granted:   cloneGrantedSet(granted),
		expiresAt: time.Now().Add(c.ttl),
	}
}

func cloneGrantedSet(src map[string]bool) map[string]bool {
	if src == nil {
		return nil
	}
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// Invalidate removes a specific cache entry. Call this when a grant is created
// or deleted to ensure the affected grantee's access set is recomputed on the
// next request rather than served stale from cache.
func (c *GrantCache) Invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// InvalidateOrg removes all cache entries belonging to orgID (keys prefixed
// with "orgID:"). Call this when org-wide membership or tag overlap changes
// (for example, updating agent tags or deleting an agent) so stale tag-overlap
// sets are not served for other callers in the same org.
func (c *GrantCache) InvalidateOrg(orgID string) {
	if orgID == "" {
		return
	}
	prefix := orgID + ":"
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
}

// Close stops the background eviction goroutine.
func (c *GrantCache) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
	})
}

// evictLoop removes expired entries every minute.
func (c *GrantCache) evictLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			c.evictExpired()
		}
	}
}

func (c *GrantCache) evictExpired() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	for k, v := range c.entries {
		if now.After(v.expiresAt) {
			delete(c.entries, k)
		}
	}
}
