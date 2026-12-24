package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// legacyVolatileGitHubAppKey is a sealed workspace GitHub App private key
// produced before the encryption identifiers were renamed (task
// 261007-f5c24c). The pre-rename volatile seal helper at commit
// af81464168820a37dfa6e879636439f990d3c94c sealed plaintext under the
// nonsecret key bytes 0x00 through 0x1f with AES-256-GCM, a random 12-byte
// nonce, and additional data "workspace-app:"+workspace. The bytes are frozen
// so the renamed helper cannot produce its own compatibility fixture.
var legacyVolatileGitHubAppKey = struct {
	workspace, plaintext   string
	key, nonce, ciphertext string
}{
	workspace:  "legacy-app-key-fixture",
	plaintext:  "legacy-github-app-private-key-fixture",
	key:        "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
	nonce:      "d5595ba253093ab47a7c75e4",
	ciphertext: "279d3707fef0559ec7b19dee8db1ba46d4a80522e7e264857160bcb561e6acddd03aa4415443cf28335d9b046b8c21fd44f91c9074",
}

func decodeLegacyHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

// DEC-59 clause 2; req-delivery-and-forge AC-1.11: an App key sealed before
// the rename decrypts through App-key retrieval and redaction recovery, and
// the refusal paths are unchanged.
func TestVolatileGitHubAppKeyDecryptsPreRenameRecord(t *testing.T) {
	fixture := legacyVolatileGitHubAppKey
	key := decodeLegacyHex(t, fixture.key)
	nonce := decodeLegacyHex(t, fixture.nonce)
	ciphertext := decodeLegacyHex(t, fixture.ciphertext)
	m := NewVolatileBackend().(*volatileMemory)
	seed := func(workspace, owner string, nonce, ciphertext []byte) {
		m.lock()
		defer m.unlock()
		if m.workspaceGitHubApps == nil {
			m.workspaceGitHubApps = map[string]workspaceAppRecord{}
		}
		m.workspaceGitHubApps[workspace] = workspaceAppRecord{
			status: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: workspace, AppID: 41, AppSlug: "legacy-app"},
			sealed: gitHubAppKeyRecord{Owner: owner, Nonce: nonce, Ciphertext: ciphertext, AppSlug: "legacy-app"},
		}
	}
	ctx := WithWorkspace(context.Background(), fixture.workspace)
	owner := "workspace-app:" + fixture.workspace
	seed(fixture.workspace, owner, nonce, ciphertext)

	m.ConfigureGitHubAppKeyEncryptionKey(key)
	credential, err := m.GetWorkspaceGitHubAppForUse(ctx, fixture.workspace)
	if err != nil || credential.PrivateKey != fixture.plaintext {
		t.Fatalf("pre-rename record: key matches=%v err=%v", credential.PrivateKey == fixture.plaintext, err)
	}
	secrets, err := m.ListGitHubAppKeysForRedaction(ctx)
	if err != nil || !slices.Contains(secrets, fixture.plaintext) {
		t.Fatalf("redaction source lacks the pre-rename key: err=%v", err)
	}

	m.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{42}, 32))
	if _, err = m.GetWorkspaceGitHubAppForUse(ctx, fixture.workspace); !errors.Is(err, ErrGitHubAppKeyDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err = m.ListGitHubAppKeysForRedaction(ctx); !errors.Is(err, ErrGitHubAppKeyDecrypt) {
		t.Fatalf("redaction with wrong key must fail closed: %v", err)
	}
	m.ConfigureGitHubAppKeyEncryptionKey(nil)
	if _, err = m.GetWorkspaceGitHubAppForUse(ctx, fixture.workspace); !errors.Is(err, ErrGitHubAppKey) {
		t.Fatalf("missing key: %v", err)
	}
	m.ConfigureGitHubAppKeyEncryptionKey(key)
	tampered := bytes.Clone(ciphertext)
	tampered[0] ^= 1
	for name, record := range map[string]struct {
		owner             string
		nonce, ciphertext []byte
	}{
		"other workspace additional data": {"workspace-app:" + fixture.workspace + "-other", nonce, ciphertext},
		"short nonce":                     {owner, nonce[:11], ciphertext},
		"tampered ciphertext":             {owner, nonce, tampered},
	} {
		seed(fixture.workspace, record.owner, record.nonce, record.ciphertext)
		if _, err = m.GetWorkspaceGitHubAppForUse(ctx, fixture.workspace); !errors.Is(err, ErrGitHubAppKeyDecrypt) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// slowClock shows each microsecond twice, as a fast caller sees a real clock.
type slowClock struct {
	mu       sync.Mutex
	at       time.Time
	repeated bool
}

func (c *slowClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.repeated {
		c.at = c.at.Add(time.Microsecond)
	}
	c.repeated = !c.repeated
	return c.at
}

// set moves the clock, which then shows at twice.
func (c *slowClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.repeated = at, false
}

// webhookRace is one connected App on the in-memory store under a slow clock.
type webhookRace struct {
	*testing.T
	m     *volatileMemory
	ctx   context.Context
	clock *slowClock
}

const webhookRaceWorkspace = "hook-race"

func newWebhookRace(t *testing.T) (*webhookRace, time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(WithWorkspace(WithActor(t.Context(), SystemActor()), webhookRaceWorkspace), 30*time.Second)
	t.Cleanup(cancel)
	r := &webhookRace{T: t, m: NewVolatileBackend().(*volatileMemory), ctx: ctx, clock: &slowClock{at: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}}
	r.m.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{48}, 32))
	r.m.gitHubAppClock = r.clock.now
	if _, err := r.m.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: webhookRaceWorkspace}); err != nil {
		t.Fatal(err)
	}
	return r, r.connect(1)
}

func (r *webhookRace) app(id int64) core.WorkspaceGitHubAppCredential {
	return core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: id, AppSlug: "race", ClientID: "client"}, PrivateKey: "race-private-key-material", WebhookSecret: "race-webhook-secret-material"}
}

// connect stores the App and returns its connection time.
func (r *webhookRace) connect(id int64) time.Time {
	r.Helper()
	status, err := r.m.StoreWorkspaceGitHubApp(r.ctx, webhookRaceWorkspace, r.app(id))
	if err != nil {
		r.Fatal(err)
	}
	return r.connection(status.ConnectedAt)
}

// connection requires that the App read and the secret read show at.
func (r *webhookRace) connection(at time.Time) time.Time {
	r.Helper()
	status, err := r.m.GetWorkspaceGitHubAppStatus(r.ctx, webhookRaceWorkspace)
	if err != nil {
		r.Fatal(err)
	}
	_, verified, err := r.m.GetWorkspaceGitHubWebhookSecretForUse(r.ctx, webhookRaceWorkspace)
	if err != nil || !status.ConnectedAt.Equal(at) || !verified.Equal(at) {
		r.Fatalf("connection reloaded=%s with the secret=%s err=%v, want %s", status.ConnectedAt, verified, err, at)
	}
	return at
}

func (r *webhookRace) record(id string, received, verified time.Time, want bool) {
	r.Helper()
	if accepted, err := r.m.RecordGitHubWebhookDelivery(r.ctx, webhookRaceWorkspace, id, "push", received, verified); err != nil || accepted != want {
		r.Fatalf("delivery %s accepted=%t err=%v, want %t", id, accepted, err, want)
	}
}

func (r *webhookRace) requireLast(label string, want time.Time) {
	r.Helper()
	status, err := r.m.GitHubWebhookStatus(r.ctx, webhookRaceWorkspace)
	if err != nil {
		r.Fatal(err)
	}
	if want.IsZero() && status.LastDeliveryAt != nil {
		r.Fatalf("%s: last delivery=%s, want none", label, status.LastDeliveryAt)
	}
	if !want.IsZero() && (status.LastDeliveryAt == nil || !status.LastDeliveryAt.Equal(want)) {
		r.Fatalf("%s: last delivery=%v, want %s", label, status.LastDeliveryAt, want)
	}
}

func (r *webhookRace) requireMark(id string, want time.Time) {
	r.Helper()
	r.m.mu.RLock()
	defer r.m.mu.RUnlock()
	delivery, ok := r.m.gitHubWebhookDeliveries[webhookRaceWorkspace][id]
	if !ok || !delivery.verifiedConnectedAt.Equal(want) {
		r.Fatalf("delivery %s stored=%t with connection %s, want %s", id, ok, delivery.verifiedConnectedAt, want)
	}
}

// requireStale records a delivery of an earlier connection, which does not
// count, and then a fresh one, which does.
func (r *webhookRace) requireStale(id string, received, verified, current time.Time) {
	r.Helper()
	r.record(id, received, verified, true)
	r.requireMark(id, time.Time{})
	r.requireLast("a delivery verified under the replaced App", time.Time{})
	r.record(id, received, verified, false)
	fresh := current.Add(time.Minute)
	r.record("fresh", fresh, current, true)
	r.requireMark("fresh", current)
	r.requireLast("a fresh delivery", fresh)
}

// blocked holds the store's lock for reads, starts call, and returns once a
// writer waits for the lock. A waiting writer is the only thing that stops a
// second reader, so a refused read lock is the wait itself.
func (r *webhookRace) blocked(call func() error) (release func()) {
	r.Helper()
	r.m.mu.RLock()
	done := make(chan error, 1)
	go func() { done <- call() }()
	for r.m.mu.TryRLock() {
		r.m.mu.RUnlock()
		select {
		case err := <-done:
			r.m.mu.RUnlock()
			r.Fatalf("the call returned (%v) instead of waiting for the lock", err)
		case <-r.ctx.Done():
			r.m.mu.RUnlock()
			r.Fatal("the call never waited for the lock")
		default:
			runtime.Gosched()
		}
	}
	return func() {
		r.Helper()
		r.m.mu.RUnlock()
		select {
		case err := <-done:
			if err != nil {
				r.Fatal(err)
			}
		case <-r.ctx.Done():
			r.Fatal("the waiting call never finished")
		}
	}
}

// TestVolatileWebhookRace is the in-memory twin of the databases' race test. It
// also drives the clock, which the databases read from the system.
func TestVolatileWebhookRace(t *testing.T) {
	t.Run("Replacement", func(t *testing.T) {
		r, old := newWebhookRace(t)
		received := old.Add(time.Second)
		r.record("before", received, old, true)
		r.requireLast("before the replacement", received)
		r.clock.set(old.Add(2 * time.Second))
		var replaced core.WorkspaceGitHubAppStatus
		release := r.blocked(func() (err error) {
			replaced, err = r.m.StoreWorkspaceGitHubApp(r.ctx, webhookRaceWorkspace, r.app(2))
			return err
		})
		released := old.Add(3 * time.Second)
		r.clock.set(released)
		release()
		if !replaced.ConnectedAt.After(released) {
			t.Fatalf("connected at %s, before the lock was released at %s", replaced.ConnectedAt, released)
		}
		r.connection(replaced.ConnectedAt)
		r.requireStale("raced", received, old, replaced.ConnectedAt)
	})
	t.Run("Overlap", func(t *testing.T) {
		r, old := newWebhookRace(t)
		r.record("before", old, old, true)
		r.requireLast("before the replacement", old)
		var replaced core.WorkspaceGitHubAppStatus
		r.blocked(func() (err error) {
			replaced, err = r.m.StoreWorkspaceGitHubApp(r.ctx, webhookRaceWorkspace, r.app(2))
			return err
		})()
		r.requireStale("overlapping", replaced.ConnectedAt.Add(time.Second), old, r.connection(replaced.ConnectedAt))
	})
	t.Run("RecordWait", func(t *testing.T) {
		r, old := newWebhookRace(t)
		r.record("before", old, old, true)
		r.requireLast("before the replacement", old)
		staged := old.Add(time.Second)
		received := staged.Add(time.Second)
		var accepted bool
		release := r.blocked(func() (err error) {
			accepted, err = r.m.RecordGitHubWebhookDelivery(r.ctx, webhookRaceWorkspace, "waiting", "push", received, old)
			return err
		})
		// The recorder waits, so only this goroutine touches the App.
		record := r.m.workspaceGitHubApps[webhookRaceWorkspace]
		record.status.ConnectedAt = staged
		r.m.workspaceGitHubApps[webhookRaceWorkspace] = record
		release()
		if !accepted {
			t.Fatal("the waiting delivery was refused")
		}
		r.requireMark("waiting", time.Time{})
		r.requireLast("a delivery that waited for the replacement", time.Time{})
		r.record("waiting", received, old, false)
		r.record("fresh", received, r.connection(staged), true)
		r.requireMark("fresh", staged)
		r.requireLast("a fresh delivery", received)
	})
	t.Run("Clock", func(t *testing.T) {
		r, first := newWebhookRace(t)
		r.clock.set(first)
		second := r.connect(2)
		if !second.After(first) {
			t.Fatalf("a replacement in the same microsecond connected at %s, want later than %s", second, first)
		}
		// The deleted connection is gone, so only the wait past the first
		// reading keeps the next one apart from it.
		r.clock.set(second)
		if err := r.m.DeleteWorkspaceGitHubApp(r.ctx, webhookRaceWorkspace); err != nil {
			t.Fatal(err)
		}
		if third := r.connect(3); !third.After(second) {
			t.Fatalf("a new connection in the same microsecond connected at %s, want later than %s", third, second)
		}
		// The clock's own zone and nanoseconds never reach the stored time.
		local := time.FixedZone("east", 3*60*60)
		r.m.gitHubAppClock = func() time.Time { return r.clock.now().In(local).Add(123 * time.Nanosecond) }
		if got := r.connect(4); got.Location() != time.UTC || got.Nanosecond()%1000 != 0 {
			t.Fatalf("connected at %s, want whole microseconds in UTC", got)
		}
	})
	t.Run("StalledClock", func(t *testing.T) {
		r, first := newWebhookRace(t)
		r.record("before", first, first, true)
		before := r.m.workspaceGitHubApps[webhookRaceWorkspace]
		r.m.gitHubAppClock = func() time.Time { return first }
		if _, err := r.m.StoreWorkspaceGitHubApp(r.ctx, webhookRaceWorkspace, r.app(2)); !errors.Is(err, ErrRetryable) {
			t.Fatalf("stalled clock: err=%v, want %v", err, ErrRetryable)
		}
		cancelled, cancel := context.WithCancel(r.ctx)
		cancel()
		if _, err := r.m.StoreWorkspaceGitHubApp(cancelled, webhookRaceWorkspace, r.app(2)); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait: err=%v, want %v", err, context.Canceled)
		}
		if after := r.m.workspaceGitHubApps[webhookRaceWorkspace]; !reflect.DeepEqual(after, before) {
			t.Fatal("a refused connection changed the App")
		}
		r.requireLast("after the refused connections", first)
		r.m.gitHubAppClock = r.clock.now
		r.connect(2)
		r.requireLast("after the clock moved again", time.Time{})
	})
}

// TestWebhookMarkCompatibility models the rows that an upgrade leaves. The
// migrations themselves run only in the database tests.
func TestWebhookMarkCompatibility(t *testing.T) {
	r, at := newWebhookRace(t)
	eligible := at.Add(time.Minute)
	r.record("eligible", eligible, at, true)
	// The previous release stored no connection with a delivery.
	unmarked := func(id string, received time.Time) {
		r.m.lock()
		defer r.m.unlock()
		r.m.gitHubWebhookDeliveries[webhookRaceWorkspace][id] = gitHubWebhookDelivery{receivedAt: received}
	}
	unmarked("earlier", at.Add(-time.Minute))
	r.requireLast("beside an earlier unmarked delivery", eligible)
	newer := eligible.Add(time.Minute)
	unmarked("old-writer", newer)
	r.requireLast("beside a newer unmarked delivery", eligible)
	for _, id := range []string{"earlier", "eligible", "old-writer"} {
		r.record(id, newer, at, false)
	}
	r.requireLast("after the refused repetitions", eligible)
	fresh := newer.Add(time.Minute)
	r.record("fresh", fresh, at, true)
	r.requireLast("a fresh delivery", fresh)
}
