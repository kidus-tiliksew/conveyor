package redact

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strconv"
	"strings"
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

// RedactionSnapshot is the redaction material one response was built from.
// Source is a digest of the stored keys inside that redactor, so a TTL reload
// of a different key set changes the tag even when the process generation
// does not. Generation and registry are the counters observed with that
// redactor, not a later read.
type RedactionSnapshot struct {
	Generation uint64
	Registry   uint64
	Source     string
	// Process identifies this process lifetime. Two daemons can share stored
	// keys, generation, and registry counters while holding different live
	// secrets, so a tag must not match across process lifetimes.
	Process string
}

// SnapshotOf captures the redaction material r will apply.
func SnapshotOf(r *Redactor) RedactionSnapshot {
	snap := RedactionSnapshot{Generation: GitHubAppKeyGeneration(), Registry: RegistryRevision(), Process: ProcessIdentity()}
	if r == nil {
		return snap
	}
	sum := sha256.Sum256([]byte(strings.Join(r.source, "\x00")))
	snap.Source = hex.EncodeToString(sum[:])
	return snap
}

// Moved reports that the process key generation or secret registry moved
// after this snapshot was captured. A conditional read must not admit a tag
// built from a later counter onto a body redacted with this snapshot.
func (s RedactionSnapshot) Moved() bool {
	return s.Generation != GitHubAppKeyGeneration() || s.Registry != RegistryRevision() || s.Process != ProcessIdentity()
}

// SetClockForTest replaces the key-cache clock until the test ends.
func SetClockForTest(t testingT, now func() time.Time) {
	clock = now
	t.Cleanup(func() { clock = time.Now })
}

// processIdentity is chosen once per process. It is not a secret. It only
// keeps one daemon's event tag from validating another daemon's body.
var processIdentity = newProcessIdentity()

func newProcessIdentity() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf[:])
}

// ProcessIdentity is the nonce GET /events puts in its ETag.
func ProcessIdentity() string {
	return processIdentity
}

// SetProcessIdentityForTest replaces the process nonce until the test ends.
func SetProcessIdentityForTest(t testingT, identity string) {
	previous := processIdentity
	processIdentity = identity
	t.Cleanup(func() { processIdentity = previous })
}

// testingT is the cleanup half of *testing.T, so this file stays free of the
// testing import.
type testingT interface {
	Cleanup(func())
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
