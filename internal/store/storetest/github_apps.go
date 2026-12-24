package storetest

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func runGitHubApps(t *testing.T, x Fixture) {
	runGitHubAppLifecycle(t, x)
	t.Run("WebhookSecretAndDeliveries", func(t *testing.T) { runGitHubWebhooks(t, x) })
}

func runGitHubAppLifecycle(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, _ := bootstrapOwner(t, x)
	key := bytes.Repeat([]byte{41}, 32)
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-fixture", ClientID: "client-fixture"}, PrivateKey: "conformance-app-private-key-material"}
	status, err := st.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.Connected {
		t.Fatal("new workspace connected")
	}
	st.ConfigureGitHubAppKeyEncryptionKey(nil)
	if _, err = st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app); !errors.Is(err, store.ErrGitHubAppKey) {
		t.Fatalf("missing key: %v", err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	if _, err = st.StoreWorkspaceGitHubApp(ctx, "absent", app); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent workspace: %v", err)
	}
	saved, err := st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	if !saved.Connected || saved.AppID != 41 || saved.WorkspaceID != x.Workspace || saved.ConnectedBy != store.ActorFromContext(ctx).ID || saved.ConnectedAt.IsZero() {
		t.Fatal("stored app metadata differs")
	}
	credential, err := st.GetWorkspaceGitHubAppForUse(ctx, x.Workspace)
	requireOK(t, err)
	if credential.PrivateKey != app.PrivateKey {
		t.Fatal("app key did not round trip")
	}
	status, err = st.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	if !reflect.DeepEqual(status, credential.WorkspaceGitHubAppStatus) {
		t.Fatal("status differs from use projection")
	}
	raw, err := json.Marshal(credential)
	requireOK(t, err)
	if strings.Contains(string(raw), app.PrivateKey) {
		t.Fatal("credential serializes key")
	}
	secrets, err := st.ListGitHubAppKeysForRedaction(ctx)
	requireOK(t, err)
	if !strings.Contains(strings.Join(secrets, "\n"), app.PrivateKey) {
		t.Fatal("stored app absent from restart redaction source")
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{42}, 32))
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, x.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err = st.ListGitHubAppKeysForRedaction(ctx); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("redaction must fail closed: %v", err)
	}
	_, err = st.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	st.ConfigureGitHubAppKeyEncryptionKey(nil)
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, x.Workspace); !errors.Is(err, store.ErrGitHubAppKey) {
		t.Fatalf("missing read key: %v", err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	if _, err = st.RecordWorkspaceGitHubAppInstallation(ctx, x.Workspace, 99, 12, "org"); !errors.Is(err, store.ErrGitHubAppChanged) {
		t.Fatalf("stale app: %v", err)
	}
	installed, err := st.RecordWorkspaceGitHubAppInstallation(ctx, x.Workspace, 41, 12, "org")
	requireOK(t, err)
	if installed.InstallationID != 12 || installed.InstallationAccount != "org" || installed.InstallationRecordedAt == nil {
		t.Fatal("installation metadata differs")
	}
	// A caller cannot mutate the store by keeping a returned timestamp pointer.
	*installed.InstallationRecordedAt = installed.ConnectedAt
	check, err := st.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	if check.InstallationRecordedAt == nil {
		t.Fatal("installation lost")
	}
	app.AppID = 42
	app.PrivateKey = "replacement-app-private-key-material"
	replacement, err := st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	if replacement.InstallationID != 0 || replacement.InstallationRecordedAt != nil || replacement.InstallationAccount != "" {
		t.Fatal("replacement retained old installation")
	}
	requireOK(t, st.DeleteWorkspaceGitHubApp(ctx, x.Workspace))
	requireOK(t, st.DeleteWorkspaceGitHubApp(ctx, x.Workspace))
	status, err = st.GetWorkspaceGitHubAppStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.Connected {
		t.Fatal("deleted app connected")
	}
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted use: %v", err)
	}

	// Task event readers do not expose workspace ledgers on durable backends.
	// Their native integration fixtures feed the same event assertions below.
	if !st.IsDurable() {
		events, err := st.ListEvents(ctx, "")
		requireOK(t, err)
		AssertGitHubAppEvents(t, events, x.Workspace, store.ActorFromContext(ctx).ID)
	}
}

// RunGitHubAppConformance allows native integration fixtures to check the
// encrypted row and workspace ledger alongside the shared public contract.
func RunGitHubAppConformance(t *testing.T, x Fixture) { runGitHubAppLifecycle(t, x) }

// runGitHubWebhooks checks the webhook secret and delivery records
// (component-identity-membership, The webhook secret; req-quiet-idle-runtime
// AC-3.2, AC-3.3, AC-3.6).
func runGitHubWebhooks(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, _ := bootstrapOwner(t, x)
	key := bytes.Repeat([]byte{43}, 32)
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	const conversionSecret = "conversion-webhook-secret-material"
	const generatedSecret = "generated-webhook-secret-material"
	if _, err := st.SetWorkspaceGitHubWebhookSecret(ctx, x.Workspace, generatedSecret); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("secret without an App: %v", err)
	}
	if _, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("secret before any was set: %v", err)
	}
	status, err := st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.SecretConfigured || status.SecretSetAt != nil || status.HasWebhookDelivery() {
		t.Fatalf("new workspace webhook status=%+v", status)
	}
	if _, err = st.GitHubWebhookStatus(ctx, "absent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent workspace status: %v", err)
	}
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 51, AppSlug: "conveyor-webhook-fixture", ClientID: "client-webhook"}, PrivateKey: "webhook-app-private-key-material", WebhookSecret: conversionSecret}
	_, err = st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	secret, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace)
	requireOK(t, err)
	if secret != conversionSecret {
		t.Fatal("conversion webhook secret did not round trip")
	}
	t.Run("AppReaderBinding", func(t *testing.T) {
		runSecretReaderBinding(t, x, ctx, key, secretReader[core.WorkspaceGitHubAppCredential]{
			read: st.GetWorkspaceGitHubAppForUse,
			issued: func(got core.WorkspaceGitHubAppCredential) bool {
				return got.PrivateKey == app.PrivateKey && got.Connected && got.WorkspaceID == x.Workspace && got.AppID == app.AppID && got.AppSlug == app.AppSlug && got.ClientID == app.ClientID
			},
			emptyID:    store.ErrNotFound,
			missingKey: store.ErrGitHubAppKey,
		})
	})
	t.Run("HookReaderBinding", func(t *testing.T) {
		runSecretReaderBinding(t, x, ctx, key, secretReader[string]{
			read:       st.GetWorkspaceGitHubWebhookSecretForUse,
			issued:     func(got string) bool { return got == conversionSecret },
			emptyID:    store.ErrNotFound,
			missingKey: store.ErrGitHubAppKey,
		})
	})
	raw, err := json.Marshal(app)
	requireOK(t, err)
	if strings.Contains(string(raw), conversionSecret) {
		t.Fatal("credential serializes the webhook secret")
	}
	setAt, err := st.SetWorkspaceGitHubWebhookSecret(ctx, x.Workspace, generatedSecret)
	requireOK(t, err)
	if setAt.IsZero() {
		t.Fatal("secret set time is zero")
	}
	secret, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace)
	requireOK(t, err)
	if secret != generatedSecret {
		t.Fatal("regenerated webhook secret did not replace the conversion secret")
	}
	status, err = st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if !status.SecretConfigured || status.SecretSetAt == nil || status.HasWebhookDelivery() {
		t.Fatalf("configured webhook status=%+v", status)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{44}, 32))
	if _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)

	received := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	accepted, err := st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", received)
	requireOK(t, err)
	if !accepted {
		t.Fatal("first delivery refused")
	}
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", received.Add(time.Second))
	requireOK(t, err)
	if accepted {
		t.Fatal("repeated delivery accepted")
	}
	later := received.Add(30 * time.Second)
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-2", "check_suite", later)
	requireOK(t, err)
	if !accepted {
		t.Fatal("second delivery refused")
	}
	if _, err = st.RecordGitHubWebhookDelivery(ctx, "absent", "delivery-3", "push", later); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent workspace delivery: %v", err)
	}
	if _, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "", "push", later); err == nil {
		t.Fatal("delivery without an ID accepted")
	}
	status, err = st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if !status.HasWebhookDelivery() || !status.LastDeliveryAt.Equal(later) {
		t.Fatalf("last delivery=%v, want %v", status.LastDeliveryAt, later)
	}
	requireOK(t, st.ForgetGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1"))
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", received)
	requireOK(t, err)
	if !accepted {
		t.Fatal("forgotten delivery refused on redelivery")
	}

	// A replacement App without a conversion secret removes the earlier one;
	// recorded deliveries stay.
	app.AppID, app.PrivateKey, app.WebhookSecret = 52, "replacement-webhook-app-private-key", ""
	_, err = st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	if _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("replacement kept the earlier secret: %v", err)
	}
	status, err = st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.SecretConfigured || !status.HasWebhookDelivery() {
		t.Fatalf("replacement webhook status=%+v", status)
	}
	_, err = st.SetWorkspaceGitHubWebhookSecret(ctx, x.Workspace, generatedSecret)
	requireOK(t, err)
	requireOK(t, st.DeleteWorkspaceGitHubApp(ctx, x.Workspace))
	if _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("secret outlived its App: %v", err)
	}
	if !st.IsDurable() {
		events, err := st.ListEvents(ctx, "")
		requireOK(t, err)
		set := 0
		for _, event := range events {
			if strings.Contains(string(event.Payload), conversionSecret) || strings.Contains(string(event.Payload), generatedSecret) {
				t.Fatalf("event %s carries the webhook secret", event.Kind)
			}
			if event.Kind == store.GitHubWebhookSecretSetEvent {
				set++
			}
		}
		if set != 2 {
			t.Fatalf("secret events=%d, want 2", set)
		}
	}
}

// secretReader is one reader of a stored secret, with the answers in which the
// readers differ.
type secretReader[T any] struct {
	read func(ctx context.Context, workspace string) (T, error)
	// issued reports whether a result is the complete stored secret.
	issued func(T) bool
	// emptyID is the answer to a bound caller that names no workspace.
	emptyID error
	// trimsID is true when a padded workspace ID still names its workspace.
	trimsID    bool
	missingKey error
}

// runSecretReaderBinding holds the arguments and the actor still and varies
// only the bound workspace around one readable secret. A refusal answers the
// zero value and, on a durable store, sends no statement; the matching reads
// before and after it prove that the secret stayed readable and that the
// counter sees this reader's statements. The system actor gets no exception.
// Failures never print a result, because a wrong one holds the secret.
func runSecretReaderBinding[T any](t *testing.T, x Fixture, ctx context.Context, key []byte, reader secretReader[T]) {
	t.Helper()
	other := x.Workspace + "-other"
	for _, actor := range []struct {
		name string
		ctx  context.Context
	}{
		{"person", ctx},
		{"system", store.WithActor(ctx, store.SystemActor())},
	} {
		t.Run(actor.name, func(t *testing.T) {
			collector := dbmetrics.NewCollector()
			counted := dbmetrics.WithCollector(actor.ctx, collector)
			matching := store.WithWorkspace(counted, x.Workspace)
			unbound := store.WithWorkspace(counted, "")
			foreign := store.WithWorkspace(counted, other)
			var first *T
			read := func(name string, ctx context.Context, workspace string, want error) {
				t.Helper()
				before := collector.Snapshot().Queries
				got, err := reader.read(ctx, workspace)
				statements := collector.Snapshot().Queries - before
				if want != nil {
					if !errors.Is(err, want) {
						t.Fatalf("%s: err=%v, want %v", name, err, want)
					}
					var zero T
					if !reflect.DeepEqual(got, zero) {
						t.Fatalf("%s: a refusal returned a nonzero result", name)
					}
					if statements != 0 {
						t.Fatalf("%s: a refusal sent %d statements, want 0", name, statements)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s: err=%v, want the stored secret", name, err)
				}
				if !reader.issued(got) {
					t.Fatalf("%s: the result is not the stored secret", name)
				}
				if first == nil {
					first = &got
				} else if !reflect.DeepEqual(got, *first) {
					t.Fatalf("%s: the result differs from the first read", name)
				}
				if x.Backend.IsDurable() && statements == 0 {
					t.Fatalf("%s: the counter saw no statement of a successful read", name)
				}
			}
			read("matching binding", matching, x.Workspace, nil)
			read("no binding", unbound, x.Workspace, store.ErrWorkspaceRequired)
			read("another workspace bound", foreign, x.Workspace, store.ErrNotFound)
			read("matching binding after the refusals", matching, x.Workspace, nil)

			read("no binding and an empty ID", unbound, "", store.ErrWorkspaceRequired)
			read("an empty ID", matching, "", reader.emptyID)
			read("a blank ID", matching, "  ", reader.emptyID)
			var padded error = store.ErrNotFound
			if reader.trimsID {
				padded = nil
			}
			read("a padded ID", matching, " "+x.Workspace+" ", padded)
			read("another workspace bound and a padded ID", foreign, " "+x.Workspace+" ", store.ErrNotFound)

			// Without the key only a caller in scope learns that it is missing.
			x.Backend.ConfigureGitHubAppKeyEncryptionKey(nil)
			defer x.Backend.ConfigureGitHubAppKeyEncryptionKey(key)
			read("another workspace bound without the key", foreign, x.Workspace, store.ErrNotFound)
			read("no binding without the key", unbound, x.Workspace, store.ErrWorkspaceRequired)
			var zero T
			if got, err := reader.read(matching, x.Workspace); !errors.Is(err, reader.missingKey) || !reflect.DeepEqual(got, zero) {
				t.Fatalf("matching binding without the key: err=%v, want %v and no result", err, reader.missingKey)
			}
			x.Backend.ConfigureGitHubAppKeyEncryptionKey(key)
			read("matching binding with the key restored", matching, x.Workspace, nil)
		})
	}
}

func AssertGitHubAppEvents(t *testing.T, events []core.Event, workspace, actor string) {
	t.Helper()
	kinds := []string{}
	for _, event := range events {
		if !strings.HasPrefix(event.Kind, "workspace.github_app_") {
			continue
		}
		kinds = append(kinds, event.Kind)
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if len(payload) != 5 || payload["workspace_id"] != workspace || event.ActorID != actor {
			t.Fatal("app event contains unexpected fields or actor")
		}
		if strings.Contains(string(event.Payload), "private-key") {
			t.Fatal("app secret in event")
		}
	}
	want := []string{"workspace.github_app_connected", "workspace.github_app_installation_recorded", "workspace.github_app_replaced", "workspace.github_app_disconnected"}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("app event lifecycle: %v", kinds)
	}
}

// LegacyGitHubAppKeyFixture is a sealed workspace GitHub App private key
// produced before the encryption identifiers were renamed (task
// 261007-f5c24c). The pre-rename SingleStore encryption helper at commit
// af81464168820a37dfa6e879636439f990d3c94c sealed Plaintext under Key
// (the nonsecret bytes 0x00 through 0x1f) with AES-256-GCM, a random 12-byte
// nonce, and additional data "workspace-app:"+Workspace. The renamed code
// must decrypt these bytes unchanged, so they are frozen here rather than
// produced by the renamed helper at test time (DEC-59 clause 2;
// req-delivery-and-forge AC-1.11).
var LegacyGitHubAppKeyFixture = struct {
	Workspace  string
	Plaintext  string
	Key        []byte
	Nonce      []byte
	Ciphertext []byte
}{
	Workspace:  "legacy-app-key-fixture",
	Plaintext:  "legacy-github-app-private-key-fixture",
	Key:        mustHex("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"),
	Nonce:      mustHex("e64da4613eb2859889852526"),
	Ciphertext: mustHex("9a53490767dff3a3c7401474a19cba031272038da47f39a489729e94380a448212cbf27bbda8615de2195881bbcf97b72e391eaf0a"),
}

func mustHex(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

// RunLegacyGitHubAppKeyRecovery proves that an App key sealed before the
// rename still decrypts through GetWorkspaceGitHubAppForUse and
// ListGitHubAppKeysForRedaction, and that wrong keys, another workspace's
// additional data, a short nonce, and tampered ciphertext still refuse. seed
// overwrites the stored nonce and ciphertext of an existing App row through
// backend-specific SQL and returns the database error, if any. A schema that
// refuses to store a short nonce (PostgreSQL migration 123 checks for 12
// bytes) satisfies the short-nonce refusal at the storage boundary.
func RunLegacyGitHubAppKeyRecovery(t *testing.T, st store.Backend, ctx context.Context, seed func(t *testing.T, workspace string, nonce, ciphertext []byte) error) {
	t.Helper()
	fixture := LegacyGitHubAppKeyFixture
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "legacy-app", ClientID: "legacy-client"}, PrivateKey: "placeholder-app-private-key-material"}
	other := fixture.Workspace + "-other"
	// Each scope comes from the caller's context, so no read borrows the
	// other workspace's binding.
	target := store.WithWorkspace(ctx, other)
	ctx = store.WithWorkspace(ctx, fixture.Workspace)
	for _, workspace := range []string{fixture.Workspace, other} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{99}, 32))
	_, err := st.StoreWorkspaceGitHubApp(ctx, fixture.Workspace, app)
	requireOK(t, err)
	requireOK(t, seed(t, fixture.Workspace, fixture.Nonce, fixture.Ciphertext))

	st.ConfigureGitHubAppKeyEncryptionKey(fixture.Key)
	credential, err := st.GetWorkspaceGitHubAppForUse(ctx, fixture.Workspace)
	requireOK(t, err)
	if credential.PrivateKey != fixture.Plaintext || credential.AppID != app.AppID {
		t.Fatal("legacy App key ciphertext did not decrypt to its pre-rename plaintext")
	}
	secrets, err := st.ListGitHubAppKeysForRedaction(ctx)
	requireOK(t, err)
	if !slices.Contains(secrets, fixture.Plaintext) {
		t.Fatal("legacy App key absent from the redaction source")
	}

	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{42}, 32))
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, fixture.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err = st.ListGitHubAppKeysForRedaction(ctx); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("redaction with wrong key must fail closed: %v", err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(fixture.Key)
	if seedErr := seed(t, fixture.Workspace, fixture.Nonce[:11], fixture.Ciphertext); seedErr != nil {
		t.Logf("schema refuses a short nonce: %v", seedErr)
	} else if _, err = st.GetWorkspaceGitHubAppForUse(ctx, fixture.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("short nonce: %v", err)
	}
	tampered := bytes.Clone(fixture.Ciphertext)
	tampered[0] ^= 1
	requireOK(t, seed(t, fixture.Workspace, fixture.Nonce, tampered))
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, fixture.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("tampered ciphertext: %v", err)
	}
	requireOK(t, seed(t, fixture.Workspace, fixture.Nonce, fixture.Ciphertext))

	// The same bytes under another workspace fail the additional-data check.
	_, err = st.StoreWorkspaceGitHubApp(target, other, app)
	requireOK(t, err)
	requireOK(t, seed(t, other, fixture.Nonce, fixture.Ciphertext))
	if _, err = st.GetWorkspaceGitHubAppForUse(target, other); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("cross-workspace legacy replay: %v", err)
	}
	requireOK(t, st.DeleteWorkspaceGitHubApp(target, other))
	credential, err = st.GetWorkspaceGitHubAppForUse(ctx, fixture.Workspace)
	requireOK(t, err)
	if credential.PrivateKey != fixture.Plaintext {
		t.Fatal("legacy App key changed after refusals")
	}
}
