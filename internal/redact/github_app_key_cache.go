package redact

import (
	"context"
	"reflect"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// gitHubAppKeyCacheTTL is the other-process window: this process drops the
// list immediately on a local store or delete, and another process sees a
// key change only when this TTL expires.
const gitHubAppKeyCacheTTL = 60 * time.Second

type gitHubAppKeyCacheEntry struct {
	generation uint64
	keys       []string
	redactor   *Redactor
	loadedAt   time.Time
}

var gitHubAppKeyCache = struct {
	sync.Mutex
	generation uint64
	entries    map[uintptr]gitHubAppKeyCacheEntry
}{entries: map[uintptr]gitHubAppKeyCacheEntry{}}

var gitHubAppKeyFlight singleflight.Group

// GitHubAppKeyGeneration is the process-local generation GET /events puts in
// its ETag. StoreWorkspaceGitHubApp and DeleteWorkspaceGitHubApp bump it so
// this process drops the cached key list before the next read.
func GitHubAppKeyGeneration() uint64 {
	gitHubAppKeyCache.Lock()
	defer gitHubAppKeyCache.Unlock()
	return gitHubAppKeyCache.generation
}

// BumpGitHubAppKeyGeneration drops the cached decrypted key list. Stores call
// it after a successful StoreWorkspaceGitHubApp or DeleteWorkspaceGitHubApp.
func BumpGitHubAppKeyGeneration() {
	gitHubAppKeyCache.Lock()
	defer gitHubAppKeyCache.Unlock()
	gitHubAppKeyCache.generation++
	gitHubAppKeyCache.entries = map[uintptr]gitHubAppKeyCacheEntry{}
}

// RegistryRevision is the process-secret registry revision GET /events puts
// in its ETag so a webhook secret registration changes the tag without a
// task event.
func RegistryRevision() uint64 {
	return registryRevision()
}

func secretSourceCacheKey(source SecretSource) (uintptr, bool) {
	if source == nil {
		return 0, false
	}
	value := reflect.ValueOf(source)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return 0, false
	}
	return value.Pointer(), true
}

func cachedGitHubAppKeys(ctx context.Context, source SecretSource) ([]string, *Redactor, error) {
	key, cacheable := secretSourceCacheKey(source)
	if !cacheable {
		stored, err := source.ListGitHubAppKeysForRedaction(ctx)
		if err != nil {
			return nil, nil, err
		}
		return stored, New(stored), nil
	}
	now := clock()
	gitHubAppKeyCache.Lock()
	generation := gitHubAppKeyCache.generation
	if entry, ok := gitHubAppKeyCache.entries[key]; ok && entry.generation == generation && now.Sub(entry.loadedAt) < gitHubAppKeyCacheTTL {
		keys, redactor := entry.keys, entry.redactor
		gitHubAppKeyCache.Unlock()
		return keys, redactor, nil
	}
	gitHubAppKeyCache.Unlock()

	loaded, err, _ := gitHubAppKeyFlight.Do(strconv.FormatUint(uint64(key), 10)+":"+strconv.FormatUint(generation, 10), func() (any, error) {
		now := clock()
		gitHubAppKeyCache.Lock()
		if entry, ok := gitHubAppKeyCache.entries[key]; ok && entry.generation == gitHubAppKeyCache.generation && now.Sub(entry.loadedAt) < gitHubAppKeyCacheTTL {
			cached := entry
			gitHubAppKeyCache.Unlock()
			return cached, nil
		}
		loadGeneration := gitHubAppKeyCache.generation
		gitHubAppKeyCache.Unlock()
		stored, err := source.ListGitHubAppKeysForRedaction(ctx)
		if err != nil {
			return nil, err
		}
		entry := gitHubAppKeyCacheEntry{generation: loadGeneration, keys: stored, redactor: New(stored), loadedAt: clock()}
		gitHubAppKeyCache.Lock()
		defer gitHubAppKeyCache.Unlock()
		if gitHubAppKeyCache.generation == loadGeneration {
			gitHubAppKeyCache.entries[key] = entry
		}
		return entry, nil
	})
	if err != nil {
		return nil, nil, err
	}
	entry := loaded.(gitHubAppKeyCacheEntry)
	return entry.keys, entry.redactor, nil
}
