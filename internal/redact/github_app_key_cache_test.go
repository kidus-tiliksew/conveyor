package redact

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"
)

type countingKeySource struct {
	mu     sync.Mutex
	n      int
	keys   []string
	err    error
	onList func()
}

func (s *countingKeySource) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	if s.onList != nil {
		s.onList()
	}
	return s.keys, s.err
}

func (s *countingKeySource) lists() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func isolateKeyCache(t *testing.T) {
	t.Helper()
	BumpGitHubAppKeyGeneration()
	t.Cleanup(func() {
		clock = time.Now
		BumpGitHubAppKeyGeneration()
	})
}

func TestGitHubAppKeyCacheDropsOnSameProcessBump(t *testing.T) {
	// case: EVT-001
	isolateKeyCache(t)
	source := &countingKeySource{keys: []string{"first-key"}}
	if _, err := WithSecrets(t.Context(), source, nil); err != nil {
		t.Fatal(err)
	}
	source.keys = []string{"second-key"}
	BumpGitHubAppKeyGeneration()
	redactor, err := WithSecrets(t.Context(), source, nil)
	if err != nil {
		t.Fatal(err)
	}
	if source.lists() != 2 {
		t.Fatalf("lists=%d, want 2 after same-process invalidation", source.lists())
	}
	clean, _ := redactor.Redact("keep first-key hide second-key")
	if strings.Contains(clean, "second-key") || !strings.Contains(clean, "first-key") {
		t.Fatalf("redacted=%q", clean)
	}
}

func TestGitHubAppKeyCacheReloadsAfterTTL(t *testing.T) {
	// case: EVT-002
	isolateKeyCache(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock = func() time.Time { return now }
	source := &countingKeySource{keys: []string{"ttl-key"}}
	if _, err := WithSecrets(t.Context(), source, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(59 * time.Second)
	if _, err := WithSecrets(t.Context(), source, nil); err != nil {
		t.Fatal(err)
	}
	if source.lists() != 1 {
		t.Fatalf("lists=%d before TTL, want 1", source.lists())
	}
	now = now.Add(2 * time.Second)
	if _, err := WithSecrets(t.Context(), source, nil); err != nil {
		t.Fatal(err)
	}
	if source.lists() != 2 {
		t.Fatalf("lists=%d after TTL, want 2", source.lists())
	}
}

func TestGitHubAppKeyCacheFailsClosedAfterExpiry(t *testing.T) {
	// case: EVT-003
	isolateKeyCache(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock = func() time.Time { return now }
	loadErr := errors.New("GitHub App key decryption failed")
	source := &countingKeySource{keys: []string{"stale-key"}}
	if _, err := WithSecrets(t.Context(), source, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(gitHubAppKeyCacheTTL + time.Second)
	source.err = loadErr
	source.keys = nil
	redactor, err := WithSecrets(t.Context(), source, nil)
	if !errors.Is(err, loadErr) || redactor != nil {
		t.Fatalf("after expiry err=%v redactor=%v", err, redactor)
	}
	again, err := WithSecrets(t.Context(), source, nil)
	if !errors.Is(err, loadErr) || again != nil {
		t.Fatalf("stale retry err=%v redactor=%v", err, again)
	}
}

func TestGitHubAppKeyCacheStillRedactsAdditionalSecrets(t *testing.T) {
	isolateKeyCache(t)
	source := &countingKeySource{keys: []string{"cached-key"}}
	redactor, err := WithSecrets(t.Context(), source, []string{"extra-secret"})
	if err != nil {
		t.Fatal(err)
	}
	clean, stats := redactor.Redact("hide extra-secret and cached-key")
	if strings.Contains(clean, "extra-secret") || strings.Contains(clean, "cached-key") || stats.Exact != 2 {
		t.Fatalf("clean=%q stats=%+v", clean, stats)
	}
	if _, err = WithSecrets(t.Context(), source, []string{"extra-secret"}); err != nil {
		t.Fatal(err)
	}
	if source.lists() != 1 {
		t.Fatalf("lists=%d, want cached keys reused with additional secrets", source.lists())
	}
}

func plantCollectedSource(t *testing.T, source SecretSource, keys []string) {
	t.Helper()
	_, key, ok := sourceCacheIdentity(source)
	if !ok {
		t.Fatal("pointer source not cacheable")
	}
	gitHubAppKeyCache.Lock()
	gitHubAppKeyCache.entries[key] = gitHubAppKeyCacheEntry{
		source: weak.Pointer[struct{}]{}, identity: 1, generation: gitHubAppKeyCache.generation,
		keys: keys, redactor: New(keys), loadedAt: clock(),
	}
	gitHubAppKeyCache.Unlock()
}

func TestReplacedSourceLoadsItsOwnKeys(t *testing.T) {
	isolateKeyCache(t)
	source := &countingKeySource{keys: []string{"rotated-key"}}
	plantCollectedSource(t, source, []string{"old-key"})
	redactor, err := WithSecrets(context.Background(), source, nil)
	if err != nil {
		t.Fatal(err)
	}
	if source.lists() != 1 {
		t.Fatalf("lists=%d, want a load for the replacement source", source.lists())
	}
	clean, _ := redactor.Redact("keep rotated-key hide old-key")
	if strings.Contains(clean, "rotated-key") || !strings.Contains(clean, "old-key") {
		t.Fatalf("redacted=%q", clean)
	}
}

func TestReplacedSourceLoadErrorDoesNotReuseCollectedKeys(t *testing.T) {
	isolateKeyCache(t)
	loadErr := errors.New("key load failed")
	source := &countingKeySource{err: loadErr}
	plantCollectedSource(t, source, []string{"old-key"})
	redactor, err := WithSecrets(context.Background(), source, nil)
	if !errors.Is(err, loadErr) || redactor != nil {
		t.Fatalf("err=%v redactor=%v", err, redactor)
	}
	if source.lists() != 1 {
		t.Fatalf("lists=%d, want the replacement load attempted", source.lists())
	}
	if _, err = WithSecrets(context.Background(), source, nil); !errors.Is(err, loadErr) || source.lists() != 2 {
		t.Fatalf("retry err=%v lists=%d", err, source.lists())
	}
}
