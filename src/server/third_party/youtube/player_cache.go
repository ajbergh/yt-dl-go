package youtube

import (
	"crypto/sha256"
	"sync"
	"time"
)

const defaultCacheExpiration = time.Minute * time.Duration(15)

type playerCacheEntry struct {
	expiredAt time.Time
	config    playerConfig
	hash      [sha256.Size]byte
}

var sharedPlayerCache = struct {
	mu      sync.RWMutex
	entries map[string]playerCacheEntry
}{
	entries: make(map[string]playerCacheEntry),
}

// cachedPlayerConfigHash returns the precomputed SHA-256 digest when config
// aliases a cached playerConfig slice, avoiding re-hashing ~2.5 MiB base.js on
// every decodeNsig call.
func cachedPlayerConfigHash(config playerConfig) [sha256.Size]byte {
	if len(config) > 0 {
		ptr := &config[0]
		sharedPlayerCache.mu.RLock()
		for _, entry := range sharedPlayerCache.entries {
			if len(entry.config) == len(config) && &entry.config[0] == ptr {
				hash := entry.hash
				sharedPlayerCache.mu.RUnlock()
				return hash
			}
		}
		sharedPlayerCache.mu.RUnlock()
	}
	return sha256.Sum256(config)
}

type playerCache struct {
	key       string
	expiredAt time.Time
	config    playerConfig
}

// Get : get cache  when it has same video id and not expired
func (s playerCache) Get(key string) playerConfig {
	return s.GetCacheBefore(key, time.Now())
}

// GetCacheBefore : can pass time for testing
func (s playerCache) GetCacheBefore(key string, now time.Time) playerConfig {
	if key == s.key && s.expiredAt.After(now) {
		return s.config
	}
	sharedPlayerCache.mu.RLock()
	entry, ok := sharedPlayerCache.entries[key]
	sharedPlayerCache.mu.RUnlock()
	if ok && entry.expiredAt.After(now) {
		return entry.config
	}
	return nil
}

// Set : set cache with default expiration
func (s *playerCache) Set(key string, operations playerConfig) {
	s.setWithExpiredTime(key, operations, time.Now().Add(defaultCacheExpiration))
}

func (s *playerCache) setWithExpiredTime(key string, config playerConfig, expires time.Time) {
	s.key = key
	s.config = config
	s.expiredAt = expires
	sharedPlayerCache.mu.Lock()
	if len(sharedPlayerCache.entries) >= 16 {
		var oldestKey string
		var oldest time.Time
		for k, v := range sharedPlayerCache.entries {
			if oldestKey == "" || v.expiredAt.Before(oldest) {
				oldestKey, oldest = k, v.expiredAt
			}
		}
		if oldestKey != "" {
			delete(sharedPlayerCache.entries, oldestKey)
		}
	}
	sharedPlayerCache.entries[key] = playerCacheEntry{expiredAt: expires, config: config, hash: sha256.Sum256(config)}
	sharedPlayerCache.mu.Unlock()
}
