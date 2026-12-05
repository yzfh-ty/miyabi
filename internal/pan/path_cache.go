package pan

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"
)

const (
	dirPathCacheTTL   = 30 * time.Minute
	dirPathCacheLimit = 4096
)

type dirPathCacheEntry struct {
	scope   string
	path    []Directory
	expires time.Time
}

// dirPathCache caches 115 directory ID -> ancestor path mappings across polls
// (matching p115strmhelper's idpathcacher) so Info() avoids redundant List(parent, 0, 1) calls.
type dirPathCache struct {
	mu      sync.Mutex
	entries map[string]dirPathCacheEntry
}

func cookieScope(cookie string) string {
	if uid := cookieUserID(cookie); uid != "" {
		return "u:" + uid
	}
	sum := sha256.Sum256([]byte(cookie))
	return "c:" + hex.EncodeToString(sum[:8])
}

func dirPathKey(scope, dirID string) string {
	return scope + ":" + dirID
}

func (c *dirPathCache) get(scope, dirID string, now time.Time) ([]Directory, bool) {
	if dirID == "" {
		return nil, false
	}
	key := dirPathKey(scope, dirID)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return slices.Clone(entry.path), true
}

func (c *dirPathCache) put(scope string, path []Directory, now time.Time) {
	if len(path) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]dirPathCacheEntry)
	}
	expires := now.Add(dirPathCacheTTL)
	for i := range path {
		id := path[i].ID
		if id == "" {
			continue
		}
		key := dirPathKey(scope, id)
		if _, exists := c.entries[key]; !exists && len(c.entries) >= dirPathCacheLimit {
			c.evictLocked(now)
		}
		c.entries[key] = dirPathCacheEntry{
			scope:   scope,
			path:    slices.Clone(path[:i+1]),
			expires: expires,
		}
	}
}

func (c *dirPathCache) cacheChild(scope, parentID string, child Directory, now time.Time) {
	if parentID == "" || child.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	parent, ok := c.entries[dirPathKey(scope, parentID)]
	if !ok || !now.Before(parent.expires) {
		return
	}
	key := dirPathKey(scope, child.ID)
	if _, exists := c.entries[key]; !exists && len(c.entries) >= dirPathCacheLimit {
		c.evictLocked(now)
	}
	full := make([]Directory, len(parent.path)+1)
	copy(full, parent.path)
	full[len(parent.path)] = child
	c.entries[key] = dirPathCacheEntry{
		scope:   scope,
		path:    full,
		expires: parent.expires,
	}
}

func (c *dirPathCache) invalidate(scope string, ids ...string) {
	if len(ids) == 0 {
		return
	}
	targets := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id != "" {
			targets[id] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if entry.scope != scope {
			continue
		}
		for _, dir := range entry.path {
			if _, hit := targets[dir.ID]; hit {
				delete(c.entries, key)
				break
			}
		}
	}
}

func (c *dirPathCache) evictLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
	if len(c.entries) < dirPathCacheLimit {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for key, entry := range c.entries {
		if oldestKey == "" || entry.expires.Before(oldestTime) {
			oldestKey, oldestTime = key, entry.expires
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
	}
}
