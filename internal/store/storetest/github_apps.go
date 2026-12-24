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

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func runGitHubApps(t *testing.T, x Fixture) {
	runGitHubAppLifecycle(t, x)
	t.Run("WebhookSecretAndDeliveries", func(t *testing.T) { runGitHubWebhooks(t, x) })
	t.Run("InstallationFacts", func(t *testing.T) { runGitHubInstallationFacts(t, x) })
}

// installationFactsFixture is one App connection in a workspace of its own, so
// that no case sees another case's values or adds to another ledger.
type installationFactsFixture struct {
	st        store.Backend
	ctx       context.Context
	workspace string
	app       core.WorkspaceGitHubAppCredential
	connected core.WorkspaceGitHubAppStatus
}

func newInstallationFactsFixture(t *testing.T, x Fixture) *installationFactsFixture {
	t.Helper()
	workspace := x.Workspace + "-facts-" + strings.ToLower(core.NewTaskID())
	f := &installationFactsFixture{st: x.Backend, workspace: workspace,
		ctx: store.WithWorkspace(store.WithActor(x.Context, store.SystemActor()), workspace),
		app: core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 61, AppSlug: "conveyor-facts-fixture", ClientID: "client-facts"}, PrivateKey: "facts-app-private-key-material"},
	}
	_, err := f.st.BootstrapWorkspaceConfig(f.ctx, &config.Config{Workspace: workspace})
	requireOK(t, err)
	f.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{45}, 32))
	f.connect(t)
	return f
}

// connect stores the App, which replaces an earlier connection.
func (f *installationFactsFixture) connect(t *testing.T) {
	t.Helper()
	connected, err := f.st.StoreWorkspaceGitHubApp(f.ctx, f.workspace, f.app)
	requireOK(t, err)
	f.connected = connected
}

func (f *installationFactsFixture) setup(t *testing.T, installationID int64, owner string) {
	t.Helper()
	_, err := f.st.RecordWorkspaceGitHubAppInstallation(f.ctx, f.workspace, f.app.AppID, installationID, owner)
	requireOK(t, err)
}

// message is what one signed installation message supplies under the current
// connection.
func (f *installationFactsFixture) message(beforeSetup bool, installationID int64, account string, events []string) core.GitHubInstallationFacts {
	return core.GitHubInstallationFacts{AppID: f.app.AppID, ConnectedAt: f.connected.ConnectedAt, BeforeSetup: beforeSetup, InstallationID: installationID, Account: account, Events: events}
}

func (f *installationFactsFixture) record(t *testing.T, facts core.GitHubInstallationFacts) {
	t.Helper()
	requireOK(t, f.st.RecordGitHubInstallationFacts(f.ctx, f.workspace, facts))
}

// require reads the installation through both projections. Nil events and an
// empty list differ.
func (f *installationFactsFixture) require(t *testing.T, label string, installationID int64, account string, events []string) {
	t.Helper()
	status, err := f.st.GetWorkspaceGitHubAppStatus(f.ctx, f.workspace)
	requireOK(t, err)
	credential, err := f.st.GetWorkspaceGitHubAppForUse(f.ctx, f.workspace)
	requireOK(t, err)
	if credential.PrivateKey != f.app.PrivateKey {
		t.Fatalf("%s: the App key changed", label)
	}
	for _, read := range []struct {
		name string
		got  core.WorkspaceGitHubAppStatus
	}{{"status", status}, {"use", credential.WorkspaceGitHubAppStatus}} {
		if read.got.InstallationID != installationID || read.got.InstallationAccount != account || !reflect.DeepEqual(read.got.InstallationEvents, events) {
			t.Fatalf("%s: %s read installation=%d account=%q events=%#v, want %d %q %#v", label, read.name, read.got.InstallationID, read.got.InstallationAccount, read.got.InstallationEvents, installationID, account, events)
		}
		if (read.got.InstallationRecordedAt != nil) != (installationID != 0) {
			t.Fatalf("%s: %s read recorded time=%v", label, read.name, read.got.InstallationRecordedAt)
		}
	}
}

// runGitHubInstallationFacts checks the account name and the events that signed
// installation messages supply, before and after setup records the
// installation.
func runGitHubInstallationFacts(t *testing.T, x Fixture) {
	known := []string{"pull_request", "deployment_status"}
	t.Run("RoundTrip", func(t *testing.T) {
		f := newInstallationFactsFixture(t, x)
		f.require(t, "before setup", 0, "", nil)
		f.setup(t, 12, "")
		f.require(t, "setup without an owner", 12, "", nil)
		f.record(t, f.message(false, 12, "org", []string{}))
		f.require(t, "known empty list", 12, "org", []string{})
		f.record(t, f.message(false, 12, "renamed", known))
		f.require(t, "known list", 12, "renamed", known)
		// A message without a login says nothing about the name.
		f.record(t, f.message(false, 12, "", nil))
		f.require(t, "no login and no events", 12, "renamed", nil)
		f.record(t, f.message(false, 12, "", known))
		// A caller cannot change the store through a returned slice.
		status, err := f.st.GetWorkspaceGitHubAppStatus(f.ctx, f.workspace)
		requireOK(t, err)
		status.InstallationEvents[0] = "changed"
		credential, err := f.st.GetWorkspaceGitHubAppForUse(f.ctx, f.workspace)
		requireOK(t, err)
		credential.InstallationEvents[0] = "changed"
		f.require(t, "after a caller changed its copy", 12, "renamed", known)
		// Nor through the slice it passed.
		passed := slices.Clone(known)
		f.record(t, f.message(false, 12, "", passed))
		passed[0] = "changed"
		f.require(t, "after a caller changed its argument", 12, "renamed", known)
		raw, err := json.Marshal(status)
		requireOK(t, err)
		if !strings.Contains(string(raw), "renamed") || strings.Contains(string(raw), "deployment_status") {
			t.Fatalf("status JSON=%s, want the account and no events", raw)
		}
	})
	t.Run("Conditional", func(t *testing.T) {
		f := newInstallationFactsFixture(t, x)
		f.setup(t, 12, "org")
		f.record(t, f.message(false, 12, "org", known))
		change := func(edit func(*core.GitHubInstallationFacts)) core.GitHubInstallationFacts {
			facts := f.message(false, 12, "stranger", []string{"push"})
			edit(&facts)
			return facts
		}
		for _, stale := range []struct {
			name  string
			facts core.GitHubInstallationFacts
		}{
			{"another installation", change(func(m *core.GitHubInstallationFacts) { m.InstallationID = 99 })},
			{"another installation read before setup", change(func(m *core.GitHubInstallationFacts) { m.InstallationID, m.BeforeSetup = 99, true })},
			{"another App", change(func(m *core.GitHubInstallationFacts) { m.AppID = 62 })},
			{"an earlier connection", change(func(m *core.GitHubInstallationFacts) { m.ConnectedAt = m.ConnectedAt.Add(-time.Second) })},
		} {
			f.record(t, stale.facts)
			f.require(t, stale.name, 12, "org", known)
		}
		// The binding is refused before any statement. The same collector then
		// counts the statement of the call that is allowed.
		collector := dbmetrics.NewCollector()
		counted := dbmetrics.WithCollector(f.ctx, collector)
		facts := change(func(*core.GitHubInstallationFacts) {})
		if err := f.st.RecordGitHubInstallationFacts(store.WithWorkspace(counted, ""), f.workspace, facts); !errors.Is(err, store.ErrWorkspaceRequired) {
			t.Fatalf("unbound context: %v", err)
		}
		if err := f.st.RecordGitHubInstallationFacts(store.WithWorkspace(counted, x.Workspace), f.workspace, facts); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("foreign context: %v", err)
		}
		if n := collector.Snapshot().Queries; n != 0 {
			t.Fatalf("refused writes sent %d statements, want 0", n)
		}
		f.require(t, "refused binding", 12, "org", known)
		requireOK(t, f.st.RecordGitHubInstallationFacts(counted, f.workspace, facts))
		if n := collector.Snapshot().Queries; f.st.IsDurable() && n == 0 {
			t.Fatal("the allowed write sent no counted statement")
		}
		f.require(t, "matching message", 12, "stranger", []string{"push"})
		// A message for an empty slot is held only when it was checked before
		// setup, and a workspace without an App gains none.
		g := newInstallationFactsFixture(t, x)
		g.record(t, g.message(false, 12, "org", known))
		g.setup(t, 12, "")
		g.require(t, "not an early message", 12, "", nil)
		requireOK(t, g.st.DeleteWorkspaceGitHubApp(g.ctx, g.workspace))
		g.record(t, g.message(true, 12, "org", known))
		status, err := g.st.GetWorkspaceGitHubAppStatus(g.ctx, g.workspace)
		requireOK(t, err)
		if status.Connected {
			t.Fatal("a message connected an App")
		}
	})
	t.Run("Reset", func(t *testing.T) {
		for _, reset := range []struct {
			name string
			act  func(*testing.T, *installationFactsFixture)
			// id and owner are the installation recorded after the reset.
			id    int64
			owner string
		}{
			{"another installation", func(t *testing.T, f *installationFactsFixture) { f.setup(t, 99, "other") }, 99, "other"},
			{"another installation without an owner", func(t *testing.T, f *installationFactsFixture) { f.setup(t, 99, "") }, 99, ""},
			{"another App", func(t *testing.T, f *installationFactsFixture) { f.app.AppID = 62; f.connect(t); f.setup(t, 12, "") }, 12, ""},
			{"the same App again", func(t *testing.T, f *installationFactsFixture) { f.connect(t); f.setup(t, 12, "") }, 12, ""},
			{"removal", func(t *testing.T, f *installationFactsFixture) {
				requireOK(t, f.st.DeleteWorkspaceGitHubApp(f.ctx, f.workspace))
				f.connect(t)
				f.setup(t, 12, "")
			}, 12, ""},
		} {
			f := newInstallationFactsFixture(t, x)
			f.setup(t, 12, "org")
			f.record(t, f.message(false, 12, "org", known))
			f.require(t, reset.name+": before", 12, "org", known)
			reset.act(t, f)
			f.require(t, reset.name, reset.id, reset.owner, nil)

			held := newInstallationFactsFixture(t, x)
			held.record(t, held.message(true, 12, "held", known))
			reset.act(t, held)
			held.require(t, reset.name+" with held values", reset.id, reset.owner, nil)
		}
		// Setup of the recorded installation is no reset.
		f := newInstallationFactsFixture(t, x)
		f.setup(t, 12, "org")
		f.record(t, f.message(false, 12, "org", known))
		f.setup(t, 12, "")
		f.require(t, "same installation without an owner", 12, "org", known)
		f.setup(t, 12, "renamed")
		f.require(t, "same installation with an owner", 12, "renamed", known)
	})
	t.Run("Pending", func(t *testing.T) {
		seed := func(t *testing.T) *installationFactsFixture {
			f := newInstallationFactsFixture(t, x)
			f.record(t, f.message(true, 12, "first", known))
			f.require(t, "first early message", 0, "", nil)
			f.record(t, f.message(true, 99, "second", []string{"push"}))
			f.require(t, "second early message", 0, "", nil)
			return f
		}
		f := seed(t)
		f.setup(t, 99, "")
		f.require(t, "setup of the held installation", 99, "second", []string{"push"})
		f = seed(t)
		f.setup(t, 99, "owner")
		f.require(t, "the held name wins over the resolved owner", 99, "second", []string{"push"})
		f = seed(t)
		f.setup(t, 12, "owner")
		f.require(t, "setup of the superseded installation", 12, "owner", nil)
		f = seed(t)
		f.record(t, f.message(true, 99, "", []string{}))
		f.setup(t, 99, "owner")
		f.require(t, "a held message without a login", 99, "owner", []string{})
	})
	t.Run("PendingOrders", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			id      int64
			account string
			// want is the end state, whichever writer goes first.
			wantAccount string
			wantEvents  []string
		}{
			{"same installation", 12, "held", "held", known},
			{"same installation without a login", 12, "", "owner", known},
			{"another installation", 99, "held", "owner", nil},
		} {
			for _, paused := range []string{"message", "setup", "neither"} {
				f := newInstallationFactsFixture(t, x)
				facts := f.message(true, c.id, c.account, known)
				writers := map[string]func() error{
					"message": func() error { return f.st.RecordGitHubInstallationFacts(f.ctx, f.workspace, facts) },
					"setup": func() error {
						_, err := f.st.RecordWorkspaceGitHubAppInstallation(f.ctx, f.workspace, f.app.AppID, 12, "owner")
						return err
					},
				}
				// The paused writer stops at the store's door until the other
				// one has committed. With neither paused both run at once.
				gate, entered, done := make(chan struct{}), make(chan string, 2), make(chan error, 2)
				for name, write := range writers {
					go func() {
						if name == paused {
							entered <- name
							<-gate
						}
						done <- write()
					}()
				}
				if paused != "neither" {
					if got := <-entered; got != paused {
						t.Fatalf("paused %s, want %s", got, paused)
					}
					requireOK(t, <-done)
					close(gate)
					requireOK(t, <-done)
				} else {
					requireOK(t, errors.Join(<-done, <-done))
				}
				f.require(t, c.name+", paused "+paused, 12, c.wantAccount, c.wantEvents)
			}
		}
	})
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
	runGitHubWebhookConnections(t, x)
	st := x.Backend
	ctx, _ := bootstrapOwner(t, x)
	key := bytes.Repeat([]byte{43}, 32)
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	const conversionSecret = "conversion-webhook-secret-material"
	const generatedSecret = "generated-webhook-secret-material"
	if _, err := st.SetWorkspaceGitHubWebhookSecret(ctx, x.Workspace, generatedSecret); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("secret without an App: %v", err)
	}
	if _, _, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("secret before any was set: %v", err)
	}
	status, err := st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.SecretConfigured || status.SecretSetAt != nil || status.HasWebhookDelivery() {
		t.Fatalf("new workspace webhook status=%+v", status)
	}
	absent := store.WithWorkspace(ctx, "absent")
	if _, err = st.GitHubWebhookStatus(absent, "absent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent workspace status: %v", err)
	}
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 51, AppSlug: "conveyor-webhook-fixture", ClientID: "client-webhook"}, PrivateKey: "webhook-app-private-key-material", WebhookSecret: conversionSecret}
	connected, err := st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	secret, verified, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace)
	requireOK(t, err)
	if secret != conversionSecret || !verified.Equal(connected.ConnectedAt) {
		t.Fatalf("conversion webhook secret round trip: secret matches=%t connection=%s, want %s", secret == conversionSecret, verified, connected.ConnectedAt)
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
		runSecretReaderBinding(t, x, ctx, key, secretReader[hookSecret]{
			read: func(ctx context.Context, workspace string) (hookSecret, error) {
				return readHookSecret(ctx, st, workspace)
			},
			issued: func(got hookSecret) bool {
				return got.secret == conversionSecret && got.connectedAt.Equal(connected.ConnectedAt)
			},
			emptyID:    store.ErrNotFound,
			missingKey: store.ErrGitHubAppKey,
			// Two statements could pair the secret of one App with the
			// connection of its replacement.
			statements: 1,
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
	secret, _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace)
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
	if _, _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)

	received := connected.ConnectedAt
	later := nextTick(t, ctx, received)
	accepted, err := st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", received, verified)
	requireOK(t, err)
	if !accepted {
		t.Fatal("first delivery refused")
	}
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", later, verified)
	requireOK(t, err)
	if accepted {
		t.Fatal("repeated delivery accepted")
	}
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-2", "check_suite", later, verified)
	requireOK(t, err)
	if !accepted {
		t.Fatal("second delivery refused")
	}
	if _, err = st.RecordGitHubWebhookDelivery(absent, "absent", "delivery-3", "push", later, verified); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent workspace delivery: %v", err)
	}
	if _, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "", "push", later, verified); err == nil {
		t.Fatal("delivery without an ID accepted")
	}
	status, err = st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if !status.HasWebhookDelivery() || !status.LastDeliveryAt.Equal(later) {
		t.Fatalf("last delivery=%v, want %v", status.LastDeliveryAt, later)
	}
	requireOK(t, st.ForgetGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1"))
	accepted, err = st.RecordGitHubWebhookDelivery(ctx, x.Workspace, "delivery-1", "pull_request", received, verified)
	requireOK(t, err)
	if !accepted {
		t.Fatal("forgotten delivery refused on redelivery")
	}

	// A replacement App without a conversion secret removes the earlier one,
	// and the earlier App's deliveries stop counting.
	app.AppID, app.PrivateKey, app.WebhookSecret = 52, "replacement-webhook-app-private-key", ""
	_, err = st.StoreWorkspaceGitHubApp(ctx, x.Workspace, app)
	requireOK(t, err)
	if _, _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("replacement kept the earlier secret: %v", err)
	}
	status, err = st.GitHubWebhookStatus(ctx, x.Workspace)
	requireOK(t, err)
	if status.SecretConfigured || status.HasWebhookDelivery() {
		t.Fatalf("replacement webhook status=%+v", status)
	}
	_, err = st.SetWorkspaceGitHubWebhookSecret(ctx, x.Workspace, generatedSecret)
	requireOK(t, err)
	requireOK(t, st.DeleteWorkspaceGitHubApp(ctx, x.Workspace))
	if _, _, err = st.GetWorkspaceGitHubWebhookSecretForUse(ctx, x.Workspace); !errors.Is(err, store.ErrNotFound) {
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
			if event.Kind == store.GitHubWebhookSecretSetEvent && strings.Contains(string(event.Payload), `"`+x.Workspace+`"`) {
				set++
			}
		}
		if set != 2 {
			t.Fatalf("secret events=%d, want 2", set)
		}
	}
}

// hookSecret is one answer of the webhook secret reader: the secret and the App
// connection it belongs to.
type hookSecret struct {
	secret      string
	connectedAt time.Time
}

func readHookSecret(ctx context.Context, st store.Backend, workspace string) (hookSecret, error) {
	secret, connectedAt, err := st.GetWorkspaceGitHubWebhookSecretForUse(ctx, workspace)
	return hookSecret{secret, connectedAt}, err
}

// nextTick waits for the clock to show a later microsecond than after and
// returns it, so that two times of one case are never equal.
func nextTick(t *testing.T, ctx context.Context, after time.Time) time.Time {
	t.Helper()
	at, err := store.NextGitHubAppConnectedAt(ctx, time.Now, after)
	requireOK(t, err)
	return at
}

// hookFixture is one connected App with a webhook secret in a workspace of its
// own.
type hookFixture struct {
	t         *testing.T
	st        store.Backend
	ctx       context.Context
	workspace string
	app       core.WorkspaceGitHubAppCredential
	connected core.WorkspaceGitHubAppStatus
	// used is the pair read for the current connection.
	used hookSecret
	// last is the latest time a delivery of this fixture was received.
	last time.Time
}

func newHookFixture(t *testing.T, x Fixture, appID int64) *hookFixture {
	t.Helper()
	workspace := x.Workspace + "-hook-" + strings.ToLower(core.NewTaskID())
	f := &hookFixture{t: t, st: x.Backend, workspace: workspace,
		ctx: store.WithWorkspace(store.WithActor(x.Context, store.SystemActor()), workspace),
		app: core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: appID, AppSlug: "conveyor-hook-fixture", ClientID: "client-hook"},
			PrivateKey: "hook-private-key-of-" + workspace, WebhookSecret: "hook-secret-of-" + workspace},
	}
	_, err := f.st.BootstrapWorkspaceConfig(f.ctx, &config.Config{Workspace: workspace})
	requireOK(t, err)
	f.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{46}, 32))
	f.connect()
	return f
}

// connect stores the App, which replaces an earlier connection. It first waits
// past the last receipt, so an earlier delivery is older than the connection.
func (f *hookFixture) connect() {
	f.t.Helper()
	if !f.last.IsZero() {
		nextTick(f.t, f.ctx, f.last)
	}
	connected, err := f.st.StoreWorkspaceGitHubApp(f.ctx, f.workspace, f.app)
	requireOK(f.t, err)
	if !connected.ConnectedAt.After(f.last) || !connected.ConnectedAt.After(f.connected.ConnectedAt) || !connected.ConnectedAt.Equal(connected.ConnectedAt.Truncate(time.Microsecond)) {
		f.t.Fatalf("connected at %s, want a whole microsecond after the receipt %s and the connection %s", connected.ConnectedAt, f.last, f.connected.ConnectedAt)
	}
	f.connected = connected
	f.used, err = readHookSecret(f.ctx, f.st, f.workspace)
	requireOK(f.t, err)
	reloaded := f.appStatus()
	if f.used.secret != f.app.WebhookSecret || !f.used.connectedAt.Equal(connected.ConnectedAt) || !reloaded.ConnectedAt.Equal(connected.ConnectedAt) {
		f.t.Fatalf("connection returned=%s reloaded=%s with the secret=%s, want one time", connected.ConnectedAt, reloaded.ConnectedAt, f.used.connectedAt)
	}
}

func (f *hookFixture) appStatus() core.WorkspaceGitHubAppStatus {
	f.t.Helper()
	status, err := f.st.GetWorkspaceGitHubAppStatus(f.ctx, f.workspace)
	requireOK(f.t, err)
	return status
}

func (f *hookFixture) status() core.GitHubWebhookStatus {
	f.t.Helper()
	status, err := f.st.GitHubWebhookStatus(f.ctx, f.workspace)
	requireOK(f.t, err)
	return status
}

// record stores one delivery and requires the answer.
func (f *hookFixture) record(id string, received, verified time.Time, want bool) {
	f.t.Helper()
	accepted, err := f.st.RecordGitHubWebhookDelivery(f.ctx, f.workspace, id, "pull_request", received, verified)
	requireOK(f.t, err)
	if accepted != want {
		f.t.Fatalf("delivery %s accepted=%t, want %t", id, accepted, want)
	}
}

// deliver stores a delivery received now and verified under the current
// connection, and requires that the status shows it.
func (f *hookFixture) deliver(id string) time.Time {
	f.t.Helper()
	after := f.connected.ConnectedAt
	if f.last.After(after) {
		after = f.last
	}
	f.last = nextTick(f.t, f.ctx, after)
	f.record(id, f.last, f.used.connectedAt, true)
	f.requireLast("delivery "+id, f.last)
	return f.last
}

func (f *hookFixture) requireLast(label string, want time.Time) {
	f.t.Helper()
	if status := f.status(); !status.HasWebhookDelivery() || !status.LastDeliveryAt.Equal(want) {
		f.t.Fatalf("%s: last delivery=%v, want %s", label, status.LastDeliveryAt, want)
	}
}

func (f *hookFixture) requireNone(label string) {
	f.t.Helper()
	status := f.status()
	if status.HasWebhookDelivery() {
		f.t.Fatalf("%s: a webhook delivery still counts, last delivery=%v", label, status.LastDeliveryAt)
	}
	if status.LastDeliveryAt != nil {
		f.t.Fatalf("%s: last delivery=%s, want none", label, status.LastDeliveryAt)
	}
}

// runGitHubWebhookConnections checks which deliveries the status counts after
// the App is replaced, reconnected or disconnected. Each case has a workspace
// of its own and shows a delivery that counts beside the ones that do not.
func runGitHubWebhookConnections(t *testing.T, x Fixture) {
	t.Run("Window", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		at := f.connected.ConnectedAt
		f.record("before", at.Add(-time.Microsecond), at, true)
		f.requireNone("one microsecond before the connection")
		f.record("first", at, at, true)
		f.requireLast("at the connection", at)
		second := nextTick(t, f.ctx, at)
		third := nextTick(t, f.ctx, second)
		f.record("third", third, at, true)
		f.requireLast("a later delivery", third)
		f.record("second", second, at, true)
		f.requireLast("an earlier delivery stored last", third)
	})
	t.Run("Reset", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		f.deliver("before")
		f.app.AppID, f.app.WebhookSecret = 72, f.app.WebhookSecret+"-replacement"
		f.connect()
		f.requireNone("after the replacement")
		f.deliver("after")
		// A row marked with the first connection must stay out whatever its
		// receipt time is, so this one is received after the replacement.
		g := newHookFixture(t, x, 71)
		ahead := g.connected.ConnectedAt.Add(time.Hour)
		g.record("ahead", ahead, g.used.connectedAt, true)
		g.requireLast("a marked delivery of the first App", ahead)
		g.connect()
		if !ahead.After(g.connected.ConnectedAt) {
			t.Fatal("the probe is not later than the replacement")
		}
		g.requireNone("a marked delivery of the replaced App")
		g.deliver("fresh")
	})
	t.Run("Reconnect", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		f.deliver("before")
		requireOK(t, f.st.DeleteWorkspaceGitHubApp(f.ctx, f.workspace))
		f.requireNone("while disconnected")
		f.connect()
		f.requireNone("after the new connection")
		f.deliver("after")
	})
	t.Run("Duplicate", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		received := f.deliver("old")
		f.record("old", nextTick(t, f.ctx, received), f.used.connectedAt, false)
		f.requireLast("a refused repetition", received)
		f.connect()
		f.record("old", nextTick(t, f.ctx, f.connected.ConnectedAt), f.used.connectedAt, false)
		f.requireNone("a repetition after the replacement")
		f.deliver("new")
	})
	t.Run("Installation", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		f.deliver("before")
		before := f.status()
		nextTick(t, f.ctx, f.last)
		installed, err := f.st.RecordWorkspaceGitHubAppInstallation(f.ctx, f.workspace, 71, 12, "org")
		requireOK(t, err)
		if installed.InstallationID != 12 || installed.InstallationAccount != "org" || f.appStatus().InstallationID != 12 {
			t.Fatalf("recorded installation=%+v", installed)
		}
		if after := f.status(); !reflect.DeepEqual(after, before) {
			t.Fatalf("the installation changed the webhook status: %+v, want %+v", after, before)
		}
		if !installed.ConnectedAt.Equal(f.connected.ConnectedAt) {
			t.Fatalf("the installation moved the connection to %s, want %s", installed.ConnectedAt, f.connected.ConnectedAt)
		}
	})
	t.Run("Rotation", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		f.deliver("before")
		app, before := f.appStatus(), f.status()
		nextTick(t, f.ctx, f.last)
		rotated := f.app.WebhookSecret + "-rotated"
		setAt, err := f.st.SetWorkspaceGitHubWebhookSecret(f.ctx, f.workspace, rotated)
		requireOK(t, err)
		got, err := readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		if got.secret != rotated {
			t.Fatal("the new secret did not replace the earlier one")
		}
		if !got.connectedAt.Equal(f.connected.ConnectedAt) {
			t.Fatalf("the new secret moved the connection to %s, want %s", got.connectedAt, f.connected.ConnectedAt)
		}
		if after := f.appStatus(); !reflect.DeepEqual(after, app) {
			t.Fatalf("the new secret changed the App: %+v, want %+v", after, app)
		}
		after := f.status()
		if after.SecretSetAt == nil || before.SecretSetAt == nil || !after.SecretSetAt.After(*before.SecretSetAt) || !after.SecretSetAt.Equal(setAt) {
			t.Fatalf("secret set at %v, want %s, later than %v", after.SecretSetAt, setAt, before.SecretSetAt)
		}
		after.SecretSetAt = before.SecretSetAt
		if !reflect.DeepEqual(after, before) {
			t.Fatalf("the new secret changed the delivery status: %+v, want %+v", after, before)
		}
	})
	t.Run("TwoWorkspaces", func(t *testing.T) {
		f, g := newHookFixture(t, x, 71), newHookFixture(t, x, 72)
		if f.used.secret == g.used.secret || f.used.connectedAt.Equal(g.used.connectedAt) || f.appStatus().AppID == g.appStatus().AppID {
			t.Fatal("the two workspaces share an App, a secret or a connection")
		}
		for _, c := range []struct{ own, other *hookFixture }{{f, g}, {g, f}} {
			got, err := readHookSecret(c.own.ctx, c.own.st, c.other.workspace)
			if !errors.Is(err, store.ErrNotFound) || got != (hookSecret{}) {
				t.Fatalf("a read of the other workspace: err=%v, returned a secret or a connection=%t", err, got != (hookSecret{}))
			}
			own, err := readHookSecret(c.own.ctx, c.own.st, c.own.workspace)
			requireOK(t, err)
			if own.secret != c.own.app.WebhookSecret || !own.connectedAt.Equal(c.own.connected.ConnectedAt) {
				t.Fatal("a workspace's own read did not return its own secret and connection")
			}
		}
		// The connection of the other workspace never makes a delivery count.
		f.record("crossed", nextTick(t, f.ctx, g.used.connectedAt), g.used.connectedAt, true)
		f.requireNone("a delivery verified in the other workspace")
		f.deliver("own")
		g.requireNone("the other workspace")

		// The status, the recorder and the forget act refuse a caller that is
		// bound to another workspace or to none, before any statement.
		g.deliver("kept")
		own, other := f.status(), g.status()
		received := nextTick(t, g.ctx, g.last)
		for _, c := range []struct {
			name string
			ctx  context.Context
			want error
		}{
			{"another workspace bound", f.ctx, store.ErrNotFound},
			{"no binding", store.WithWorkspace(g.ctx, ""), store.ErrWorkspaceRequired},
		} {
			collector := dbmetrics.NewCollector()
			counted := dbmetrics.WithCollector(c.ctx, collector)
			if status, err := g.st.GitHubWebhookStatus(counted, g.workspace); !errors.Is(err, c.want) || !reflect.DeepEqual(status, core.GitHubWebhookStatus{}) {
				t.Fatalf("status with %s: %+v err=%v, want %v and no value", c.name, status, err, c.want)
			}
			if accepted, err := g.st.RecordGitHubWebhookDelivery(counted, g.workspace, "shared", "pull_request", received, g.used.connectedAt); !errors.Is(err, c.want) || accepted {
				t.Fatalf("recording with %s: accepted=%t err=%v, want %v", c.name, accepted, err, c.want)
			}
			if err := g.st.ForgetGitHubWebhookDelivery(counted, g.workspace, "kept"); !errors.Is(err, c.want) {
				t.Fatalf("forgetting with %s: err=%v, want %v", c.name, err, c.want)
			}
			if sent := collector.Snapshot().Queries; sent != 0 {
				t.Fatalf("the refusals with %s sent %d statements, want 0", c.name, sent)
			}
			if got := g.status(); !reflect.DeepEqual(got, other) {
				t.Fatalf("the refusals with %s changed the status: %+v, want %+v", c.name, got, other)
			}
		}
		g.record("kept", received, g.used.connectedAt, false)
		// The refused ID is still free. Each workspace records it for itself,
		// and only its own status changes.
		g.record("shared", received, g.used.connectedAt, true)
		g.requireLast("the own recording of a refused ID", received)
		if got := f.status(); !reflect.DeepEqual(got, own) {
			t.Fatalf("a recording of the other workspace changed the status: %+v, want %+v", got, own)
		}
		other = g.status()
		collector := dbmetrics.NewCollector()
		f.last = nextTick(t, f.ctx, received)
		if accepted, err := f.st.RecordGitHubWebhookDelivery(dbmetrics.WithCollector(f.ctx, collector), f.workspace, "shared", "pull_request", f.last, f.used.connectedAt); err != nil || !accepted {
			t.Fatalf("the same ID in the first workspace: accepted=%t err=%v", accepted, err)
		}
		if x.Backend.IsDurable() && collector.Snapshot().Queries == 0 {
			t.Fatal("the counter saw no statement of a successful recording")
		}
		f.requireLast("the same ID in the first workspace", f.last)
		if got := g.status(); !reflect.DeepEqual(got, other) {
			t.Fatalf("the first workspace changed the other status: %+v, want %+v", got, other)
		}
		requireOK(t, g.st.ForgetGitHubWebhookDelivery(g.ctx, g.workspace, "shared"))
		g.record("shared", nextTick(t, g.ctx, received), g.used.connectedAt, true)
		f.record("shared", f.last, f.used.connectedAt, false)
	})
	t.Run("Orphan", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		f.deliver("connected")
		requireOK(t, f.st.DeleteWorkspaceGitHubApp(f.ctx, f.workspace))
		received := nextTick(t, f.ctx, f.last)
		f.record("orphan", received, f.used.connectedAt, true)
		f.record("orphan", received, f.used.connectedAt, false)
		f.record("unverified", received, time.Time{}, true)
		f.last = received
		f.requireNone("without an App")
		f.connect()
		f.requireNone("deliveries stored without an App")
		f.record("orphan", nextTick(t, f.ctx, f.connected.ConnectedAt), f.used.connectedAt, false)
		f.deliver("fresh")
	})
	t.Run("Forget", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		first := f.deliver("first")
		f.deliver("second")
		requireOK(t, f.st.ForgetGitHubWebhookDelivery(f.ctx, f.workspace, "second"))
		f.requireLast("after the latest delivery was forgotten", first)
		f.deliver("second")
		f.connect()
		requireOK(t, f.st.ForgetGitHubWebhookDelivery(f.ctx, f.workspace, "second"))
		f.requireNone("a forgotten delivery of the replaced App")
		f.deliver("second")
		f.record("first", f.last, f.used.connectedAt, false)
	})
	t.Run("Notice", func(t *testing.T) {
		f := newHookFixture(t, x, 71)
		notices := f.st.Changes().Subscribe(f.workspace, changes.Workspace)
		defer notices.Close()
		// A commit publishes before its write returns, so an empty channel
		// after a write proves that the write raised nothing.
		requireNoNotice := func(label string) {
			t.Helper()
			select {
			case n := <-notices.C():
				t.Fatalf("%s raised %+v", label, n)
			default:
			}
		}
		requireOK(t, f.st.DeleteWorkspaceGitHubApp(f.ctx, f.workspace))
		requireNoNotice("the disconnect")
		requireStored := func(label string, appID int64) {
			t.Helper()
			n := awaitNotice(t, notices, "workspace notice after "+label)
			if n.Workspace != f.workspace || n.Kind != changes.Workspace {
				t.Fatalf("%s raised %+v", label, n)
			}
			if got := f.appStatus(); got.AppID != appID || !got.ConnectedAt.Equal(f.connected.ConnectedAt) {
				t.Fatalf("%s: App %d connected at %s, want App %d at %s", label, got.AppID, got.ConnectedAt, appID, f.connected.ConnectedAt)
			}
			requireNoNotice("a second read of " + label)
		}
		f.connect()
		requireStored("the connection", 71)
		f.app.AppID = 72
		f.connect()
		requireStored("the replacement", 72)
		f.deliver("counting")
		app, status := f.appStatus(), f.status()
		// An event needs an actor, so this write fails after the App row is
		// written and must leave nothing behind.
		refused := f.app
		refused.AppID, refused.WebhookSecret = 73, "refused-webhook-secret-material"
		if _, err := f.st.StoreWorkspaceGitHubApp(store.WithWorkspace(context.Background(), f.workspace), f.workspace, refused); err == nil {
			t.Fatal("an App was stored without an actor")
		}
		requireNoNotice("the refused write")
		kept, err := readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		if kept != f.used || !reflect.DeepEqual(f.appStatus(), app) || !reflect.DeepEqual(f.status(), status) {
			t.Fatal("the refused write changed the App, its secret or the webhook status")
		}
		f.app.AppID = 74
		f.connect()
		requireStored("the next replacement", 74)
	})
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
	// statements is the exact number of statements of one successful read on a
	// durable store. Zero accepts any number above zero.
	statements uint64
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
				if x.Backend.IsDurable() && reader.statements != 0 && statements != reader.statements {
					t.Fatalf("%s: a successful read sent %d statements, want %d", name, statements, reader.statements)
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

// RunUnreadableInstallationEvents: when the stored events of an App cannot be
// read, its key is still a secret as soon as it is open, and Disconnect still
// removes the App and the cached key list. seed stores the key, sealed, and the
// unreadable events in the workspace's App row.
func RunUnreadableInstallationEvents(t *testing.T, st store.Backend, ctx context.Context, workspace string, seed func(t *testing.T, key, events string)) {
	t.Helper()
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "unreadable-events", ClientID: "client"}, PrivateKey: "placeholder-app-private-key-material"}
	_, err := st.StoreWorkspaceGitHubApp(ctx, workspace, app)
	requireOK(t, err)
	key := "opaque key of " + workspace
	hidden := func() bool {
		t.Helper()
		clean, _, err := redact.Text(ctx, nil, "before "+key+" after")
		requireOK(t, err)
		return !strings.Contains(clean, key)
	}
	seed(t, key, "{")
	if hidden() {
		t.Fatal("the redactor hides the key before any read")
	}
	if _, err = st.GetWorkspaceGitHubAppForUse(ctx, workspace); err == nil || strings.Contains(err.Error(), key) {
		t.Fatal("unreadable events were served, or the error holds the key")
	}
	if !hidden() {
		t.Fatal("an opened App key escaped redaction")
	}
	generation := redact.GitHubAppKeyGeneration()
	if err = st.DeleteWorkspaceGitHubApp(ctx, workspace); err != nil {
		t.Fatalf("disconnect with unreadable events: %v", err)
	}
	if redact.GitHubAppKeyGeneration() == generation {
		t.Fatal("disconnect kept the cached key list")
	}
	status, err := st.GetWorkspaceGitHubAppStatus(ctx, workspace)
	requireOK(t, err)
	if status.Connected {
		t.Fatal("the App is still connected")
	}
	// The same row with readable events is served, so only they were at fault.
	_, err = st.StoreWorkspaceGitHubApp(ctx, workspace, app)
	requireOK(t, err)
	seed(t, key, `["push"]`)
	readable, err := st.GetWorkspaceGitHubAppForUse(ctx, workspace)
	requireOK(t, err)
	if readable.PrivateKey != key || !slices.Equal(readable.InstallationEvents, []string{"push"}) {
		t.Fatalf("readable events: %v", readable.InstallationEvents)
	}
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

// WebhookConnectionHold is a transaction of its own that holds one workspace's
// lock.
type WebhookConnectionHold struct {
	// Blocked starts call and returns once the database reports that the call's
	// workspace lock waits for this transaction. finish waits for the call.
	Blocked func(call func() error) (finish func() error)
	Commit  func()
}

// WebhookConnectionRace is what a database adds to RunWebhookConnectionRace.
type WebhookConnectionRace struct {
	Fixture
	// Hold locks the workspace. With a connection time it also moves the stored
	// App to that connection, as an uncommitted replacement does.
	Hold func(t *testing.T, workspace string, connectedAt time.Time) WebhookConnectionHold
	// Mark reads the stored connection of one delivery, nil when it has none.
	Mark func(t *testing.T, workspace, deliveryID string) *time.Time
}

// RunWebhookConnectionRace runs an App replacement against a delivery that was
// verified under the replaced App. Every wait is one that the database itself
// reports, and each case has a workspace of its own.
func RunWebhookConnectionRace(t *testing.T, r WebhookConnectionRace) {
	requireMark := func(t *testing.T, f *hookFixture, id string, want *time.Time) {
		t.Helper()
		got := r.Mark(t, f.workspace, id)
		if (got == nil) != (want == nil) || (got != nil && !got.Equal(*want)) {
			t.Fatalf("delivery %s is stored with connection %v, want %v", id, got, want)
		}
	}
	// requireStale records a delivery verified under an earlier connection. Its
	// ID is stored, it does not count, and a fresh delivery then does.
	requireStale := func(t *testing.T, f *hookFixture, id string, received, verified time.Time) {
		t.Helper()
		f.record(id, received, verified, true)
		requireMark(t, f, id, nil)
		f.requireNone("a delivery verified under the replaced App")
		f.record(id, received, verified, false)
		f.deliver("fresh")
		requireMark(t, f, "fresh", &f.connected.ConnectedAt)
	}
	t.Run("Replacement", func(t *testing.T) {
		f := newHookFixture(t, r.Fixture, 81)
		f.deliver("before")
		notices := f.st.Changes().Subscribe(f.workspace, changes.Workspace)
		defer notices.Close()
		old := f.used
		hold := r.Hold(t, f.workspace, time.Time{})
		f.app.AppID, f.app.WebhookSecret = 82, f.app.WebhookSecret+"-replacement"
		var replaced core.WorkspaceGitHubAppStatus
		finish := hold.Blocked(func() (err error) {
			replaced, err = f.st.StoreWorkspaceGitHubApp(f.ctx, f.workspace, f.app)
			return err
		})
		// The replacement waits, so this delivery still sees the old secret.
		received := nextTick(t, f.ctx, f.last)
		verified, err := readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		if verified != old {
			t.Fatal("the waiting replacement is already visible")
		}
		released := nextTick(t, f.ctx, received)
		hold.Commit()
		requireOK(t, finish())
		if !replaced.ConnectedAt.After(released) {
			t.Fatalf("connected at %s, before the lock was released at %s", replaced.ConnectedAt, released)
		}
		f.connected = replaced
		f.used, err = readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		if f.used.secret != f.app.WebhookSecret || !f.used.connectedAt.Equal(replaced.ConnectedAt) || !f.appStatus().ConnectedAt.Equal(replaced.ConnectedAt) {
			t.Fatalf("connection returned=%s reloaded=%s with the secret=%s, want one time", replaced.ConnectedAt, f.appStatus().ConnectedAt, f.used.connectedAt)
		}
		awaitNotice(t, notices, "workspace notice after the replacement")
		select {
		case n := <-notices.C():
			t.Fatalf("one replacement raised a second notice %+v", n)
		default:
		}
		requireStale(t, f, "raced", received, old.connectedAt)
	})
	t.Run("Overlap", func(t *testing.T) {
		f := newHookFixture(t, r.Fixture, 81)
		f.deliver("before")
		old := f.used
		hold := r.Hold(t, f.workspace, time.Time{})
		f.app.AppID = 82
		finish := hold.Blocked(func() (err error) {
			f.connected, err = f.st.StoreWorkspaceGitHubApp(f.ctx, f.workspace, f.app)
			return err
		})
		hold.Commit()
		requireOK(t, finish())
		var err error
		f.used, err = readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		// The receipt is later than the new connection, so its time alone would
		// let it count. Only the connection it was verified under keeps it out.
		received := nextTick(t, f.ctx, f.connected.ConnectedAt)
		f.last = received
		requireStale(t, f, "overlapping", received, old.connectedAt)
	})
	t.Run("RecordWait", func(t *testing.T) {
		f := newHookFixture(t, r.Fixture, 81)
		f.deliver("before")
		old := f.used
		staged := nextTick(t, f.ctx, f.last)
		hold := r.Hold(t, f.workspace, staged)
		received := nextTick(t, f.ctx, staged)
		var accepted bool
		finish := hold.Blocked(func() (err error) {
			accepted, err = f.st.RecordGitHubWebhookDelivery(f.ctx, f.workspace, "waiting", "pull_request", received, old.connectedAt)
			return err
		})
		hold.Commit()
		requireOK(t, finish())
		if !accepted {
			t.Fatal("the waiting delivery was refused")
		}
		if got := f.appStatus().ConnectedAt; !got.Equal(staged) {
			t.Fatalf("connected at %s, want the staged %s", got, staged)
		}
		requireMark(t, f, "waiting", nil)
		f.requireNone("a delivery that waited for the replacement")
		f.record("waiting", received, old.connectedAt, false)
		f.connected.ConnectedAt, f.last = staged, received
		var err error
		f.used, err = readHookSecret(f.ctx, f.st, f.workspace)
		requireOK(t, err)
		f.deliver("fresh")
		requireMark(t, f, "fresh", &staged)
	})
}

// WebhookConnectionUpgrade is one database at the schema of the previous
// release, with the App of Workspace connected by the current code.
type WebhookConnectionUpgrade struct {
	Fixture
	// Insert writes one delivery as the previous release does, without the
	// connection column.
	Insert func(t *testing.T, workspace, deliveryID string, receivedAt time.Time)
	// Migrate runs a daemon start's migrations.
	Migrate func(t *testing.T)
	// Marks reads the stored connection of every delivery of a workspace.
	Marks func(t *testing.T, workspace string) map[string]*time.Time
}

// RunWebhookConnectionUpgrade stores deliveries under the previous schema, runs
// the real migrations, and then lets a server of the previous release write once
// more before the next start.
func RunWebhookConnectionUpgrade(t *testing.T, u WebhookConnectionUpgrade) {
	st, ctx := u.Backend, u.Context
	orphan := u.Workspace + "-orphan"
	_, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, orphan), &config.Config{Workspace: orphan})
	requireOK(t, err)
	app, err := st.GetWorkspaceGitHubAppStatus(ctx, u.Workspace)
	requireOK(t, err)
	if !app.Connected {
		t.Fatal("the upgrade starts without an App")
	}
	at := app.ConnectedAt
	eligible := at.Add(2 * time.Second)
	u.Insert(t, u.Workspace, "earlier", at.Add(-time.Second))
	u.Insert(t, u.Workspace, "equal", at)
	u.Insert(t, u.Workspace, "eligible", eligible)
	u.Insert(t, orphan, "orphan", eligible)
	u.Migrate(t)
	requireMarks := func(label, workspace string, want map[string]*time.Time) {
		t.Helper()
		got := u.Marks(t, workspace)
		if len(got) != len(want) {
			t.Fatalf("%s: %s holds %d deliveries, want %d", label, workspace, len(got), len(want))
		}
		for id, mark := range want {
			stored, ok := got[id]
			if !ok || (stored == nil) != (mark == nil) || (stored != nil && !stored.Equal(*mark)) {
				t.Fatalf("%s: delivery %s is stored=%t with connection %v, want %v", label, id, ok, stored, mark)
			}
		}
	}
	requireLast := func(label, workspace string, want *time.Time) {
		t.Helper()
		status, err := st.GitHubWebhookStatus(store.WithWorkspace(ctx, workspace), workspace)
		requireOK(t, err)
		if (status.LastDeliveryAt == nil) != (want == nil) || (want != nil && !status.LastDeliveryAt.Equal(*want)) {
			t.Fatalf("%s: last delivery of %s=%v, want %v", label, workspace, status.LastDeliveryAt, want)
		}
	}
	marks := map[string]*time.Time{"earlier": nil, "equal": &at, "eligible": &at}
	requireLast("upgrade", u.Workspace, &eligible)
	requireMarks("upgrade", u.Workspace, marks)
	requireLast("upgrade", orphan, nil)
	requireMarks("upgrade", orphan, map[string]*time.Time{"orphan": nil})

	// A server of the previous release writes a newer delivery. The next start
	// leaves it alone, because the version is already recorded.
	newer := eligible.Add(time.Second)
	u.Insert(t, u.Workspace, "old-writer", newer)
	u.Migrate(t)
	marks["old-writer"] = nil
	requireLast("restart", u.Workspace, &eligible)
	requireMarks("restart", u.Workspace, marks)
	for _, id := range []string{"earlier", "eligible", "old-writer"} {
		accepted, err := st.RecordGitHubWebhookDelivery(ctx, u.Workspace, id, "pull_request", newer, at)
		requireOK(t, err)
		if accepted {
			t.Fatalf("delivery %s of the previous release was accepted again", id)
		}
	}
	requireMarks("refused repetitions", u.Workspace, marks)
	fresh := newer.Add(time.Second)
	accepted, err := st.RecordGitHubWebhookDelivery(ctx, u.Workspace, "fresh", "pull_request", fresh, at)
	requireOK(t, err)
	if !accepted {
		t.Fatal("a fresh delivery was refused")
	}
	marks["fresh"] = &at
	requireLast("fresh delivery", u.Workspace, &fresh)
	requireMarks("fresh delivery", u.Workspace, marks)
}
