package companions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// failingStore fails the named Companion read with a backend error.
type failingStore struct {
	store.CompanionStore
	fail string
}

var errBackend = errors.New("backend read failed")

func (s *failingStore) ListCompanionConnections(ctx context.Context, workspaceID string) ([]store.CompanionConnection, error) {
	if s.fail == "connections" {
		return nil, errBackend
	}
	return s.CompanionStore.ListCompanionConnections(ctx, workspaceID)
}

func (s *failingStore) ListCompanionAgents(ctx context.Context, workspaceID string) ([]store.CompanionAgent, error) {
	if s.fail == "agents" {
		return nil, errBackend
	}
	return s.CompanionStore.ListCompanionAgents(ctx, workspaceID)
}

func (s *failingStore) ListCompanionEvents(ctx context.Context, workspaceID, companionID, after string, limit int) (store.CompanionEventPage, error) {
	if s.fail == "events" {
		return store.CompanionEventPage{}, errBackend
	}
	return s.CompanionStore.ListCompanionEvents(ctx, workspaceID, companionID, after, limit)
}

func (s *failingStore) GetCompanionConnection(ctx context.Context, workspaceID, companionID string) (store.CompanionConnection, error) {
	if s.fail == "connection" {
		return store.CompanionConnection{}, errBackend
	}
	return s.CompanionStore.GetCompanionConnection(ctx, workspaceID, companionID)
}

func (s *failingStore) VerifyCompanionToken(ctx context.Context, token string) (store.CompanionConnection, error) {
	if s.fail == "verify" {
		return store.CompanionConnection{}, errBackend
	}
	return s.CompanionStore.VerifyCompanionToken(ctx, token)
}

func (s *failingStore) GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (store.CompanionAgent, error) {
	if s.fail == "agent" {
		return store.CompanionAgent{}, errBackend
	}
	return s.CompanionStore.GetCompanionAgent(ctx, workspaceID, companionID, handle)
}

type failingMembers struct{}

func (failingMembers) ListWorkspaceMembers(context.Context, string, string) ([]core.WorkspaceMembership, error) {
	return nil, errBackend
}

// TestServiceLifecycle proves the operator operations end to end on the
// volatile backend: one-time secrets, owner display names, active roster
// agents, a name kept by a revoked connection, ErrRevoked after revocation,
// and the webhook URL secret lifecycle (req-companion-connections AC-1.1 to
// AC-1.4; component-companions, Public surfaces, invariants 4 and 9).
func TestServiceLifecycle(t *testing.T) {
	f := newFixture(t)
	service := &Service{Store: f.st, Members: f.st}
	issued, err := service.Create(f.opCtx, f.operator, "alpha", CreateInput{Name: "  Reviewer  ", Capabilities: []string{"claim_work"}, AllowedStages: []string{"review"}})
	if err != nil {
		t.Fatal(err)
	}
	c := issued.Connection
	if !strings.HasPrefix(issued.BearerToken, "cv_cmp_") || issued.WebhookSecret != "" || c.Name != "Reviewer" || c.Status != "active" || c.OwnerUserID != f.operator ||
		c.OwnerDisplayName != "Display operator@example.test" || c.WebhookURL != nil || c.WebhookConfigured || c.Agents == nil || c.LastDeliveryAt != nil {
		t.Fatalf("created = %+v", issued)
	}
	if _, err := f.st.ReplaceCompanionRoster(f.opCtx, "alpha", c.ID, []store.CompanionAgentInput{{Handle: "rev", DisplayName: "Rev"}}); err != nil {
		t.Fatal(err)
	}
	// Adding the first URL mints and returns a secret once; removing it
	// deletes the secret; changing a configured URL keeps it.
	url := "https://hooks.example.test/a"
	updated, err := service.Update(f.opCtx, f.operator, "alpha", c.ID, UpdateInput{WebhookURL: &url})
	if err != nil || updated.WebhookSecret == "" || !updated.Connection.WebhookConfigured || updated.BearerToken != "" {
		t.Fatalf("URL add = %+v err=%v", updated, err)
	}
	other := "https://hooks.example.test/b"
	if changed, err := service.Update(f.opCtx, f.operator, "alpha", c.ID, UpdateInput{WebhookURL: &other}); err != nil || changed.WebhookSecret != "" || !changed.Connection.WebhookConfigured {
		t.Fatalf("URL change = %+v err=%v", changed, err)
	}
	rotated, err := service.RotateWebhookSecret(f.opCtx, f.operator, "alpha", c.ID)
	if err != nil || rotated.WebhookSecret == "" || rotated.WebhookSecret == updated.WebhookSecret || rotated.BearerToken != "" {
		t.Fatalf("secret rotation = %+v err=%v", rotated, err)
	}
	none := ""
	if removed, err := service.Update(f.opCtx, f.operator, "alpha", c.ID, UpdateInput{WebhookURL: &none}); err != nil || removed.Connection.WebhookConfigured || removed.Connection.WebhookURL != nil {
		t.Fatalf("URL removal = %+v err=%v", removed, err)
	}
	var field *FieldError
	if _, err := service.RotateWebhookSecret(f.opCtx, f.operator, "alpha", c.ID); !errors.As(err, &field) || field.Field != "webhook_url" {
		t.Fatalf("a rotation without a URL err=%v", err)
	}
	token, err := service.RotateToken(f.opCtx, f.operator, "alpha", c.ID)
	if err != nil || token.BearerToken == "" || token.BearerToken == issued.BearerToken || token.WebhookSecret != "" {
		t.Fatalf("token rotation = %+v err=%v", token, err)
	}
	listed, err := service.List(f.opCtx, f.operator, "alpha")
	if err != nil || len(listed) != 1 || len(listed[0].Agents) != 1 || listed[0].Agents[0].Handle != "rev" {
		t.Fatalf("list = %+v err=%v", listed, err)
	}
	revoked, err := service.Revoke(f.opCtx, f.operator, "alpha", c.ID)
	if err != nil || revoked.Status != "revoked" || revoked.RevokedAt == nil || len(revoked.Agents) != 0 {
		t.Fatalf("revoked = %+v err=%v", revoked, err)
	}
	again, err := service.Revoke(f.opCtx, f.operator, "alpha", c.ID)
	if err != nil || *again.RevokedAt != *revoked.RevokedAt {
		t.Fatalf("repeat revoke = %+v err=%v", again, err)
	}
	name := "Renamed"
	for what, call := range map[string]func() error{
		"update": func() error {
			_, err := service.Update(f.opCtx, f.operator, "alpha", c.ID, UpdateInput{Name: &name})
			return err
		},
		"token rotation":  func() error { _, err := service.RotateToken(f.opCtx, f.operator, "alpha", c.ID); return err },
		"secret rotation": func() error { _, err := service.RotateWebhookSecret(f.opCtx, f.operator, "alpha", c.ID); return err },
	} {
		if err := call(); !errors.Is(err, ErrRevoked) {
			t.Fatalf("%s of a revoked connection err=%v", what, err)
		}
	}
	if _, err := service.Create(f.opCtx, f.operator, "alpha", CreateInput{Name: "Reviewer"}); !errors.Is(err, store.ErrCompanionNameConflict) {
		t.Fatalf("a revoked connection's name err=%v", err)
	}
	if _, err := service.RotateToken(f.opCtx, f.operator, "alpha", "cmp_000000000000000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing connection err=%v", err)
	}
	agents, err := service.Agents(f.opCtx, "alpha")
	if err != nil || len(agents) != 0 {
		t.Fatalf("a revoked connection's agents = %+v err=%v", agents, err)
	}
}

// TestServiceValidationTable refuses every invalid field before any write,
// names the field, and stores nothing (req-companion-connections AC-2.1;
// component-companions invariants 1, 4, and 9).
func TestServiceValidationTable(t *testing.T) {
	f := newFixture(t)
	service := &Service{Store: f.st, Members: f.st}
	long := strings.Repeat("界", 121)
	for _, c := range []struct {
		name  string
		input CreateInput
		field string
	}{
		{"capability outside the ceiling", CreateInput{Name: "A", Capabilities: []string{"manage_workspace"}}, "capabilities"},
		{"create_tasks", CreateInput{Name: "A", Capabilities: []string{"create_tasks"}}, "capabilities"},
		{"stage outside the set", CreateInput{Name: "A", AllowedStages: []string{"spec"}}, "allowed_stages"},
		{"event type outside the set", CreateInput{Name: "A", SubscribedEventTypes: []string{"task.created"}}, "subscribed_event_types"},
		{"empty name", CreateInput{Name: "   "}, "name"},
		{"121 code points", CreateInput{Name: long}, "name"},
		{"invalid UTF-8", CreateInput{Name: "\xff"}, "name"},
		{"http URL", CreateInput{Name: "A", WebhookURL: "http://hooks.example.test"}, "webhook_url"},
		{"URL user information", CreateInput{Name: "A", WebhookURL: "https://user:pass@hooks.example.test"}, "webhook_url"},
		{"URL over 2048 code points", CreateInput{Name: "A", WebhookURL: "https://hooks.example.test/" + strings.Repeat("a", 2030)}, "webhook_url"},
	} {
		var field *FieldError
		if _, err := service.Create(f.opCtx, f.operator, "alpha", c.input); !errors.As(err, &field) || field.Field != c.field || strings.Contains(field.Message, "pass") {
			t.Fatalf("%s: err=%v, want field %s", c.name, err, c.field)
		}
	}
	if issued, err := service.Create(f.opCtx, f.operator, "alpha", CreateInput{Name: strings.Repeat("界", 120)}); err != nil || issued.Connection.Name != strings.Repeat("界", 120) {
		t.Fatalf("120 code points err=%v", err)
	}
	// Without the process key a URL is refused and nothing is stored.
	f.st.ConfigureGitHubAppKeyEncryptionKey(nil)
	var field *FieldError
	if _, err := service.Create(f.opCtx, f.operator, "alpha", CreateInput{Name: "Keyless", WebhookURL: "https://hooks.example.test"}); !errors.As(err, &field) || field.Field != "webhook_url" || field.Message != SigningKeyMessage {
		t.Fatalf("a missing key err=%v", err)
	}
	listed, err := f.st.ListCompanionConnections(f.opCtx, "alpha")
	if err != nil || len(listed) != 1 {
		t.Fatalf("a refused create stored a connection: %d err=%v", len(listed), err)
	}
	// An empty update and an ineligible owner are refused on their fields.
	if _, err := service.Update(f.opCtx, f.operator, "alpha", listed[0].ID, UpdateInput{}); !errors.As(err, &field) || field.Field != "request" {
		t.Fatalf("an empty update err=%v", err)
	}
	maintainer := f.member(t, "maintainer@example.test", core.WorkspaceRoleMaintainer)
	if _, err := service.Update(f.opCtx, f.operator, "alpha", listed[0].ID, UpdateInput{OwnerUserID: &maintainer}); !errors.As(err, &field) || field.Field != "owner_user_id" {
		t.Fatalf("an ineligible owner err=%v", err)
	}
	// A roster entry over a limit is refused on agents; a repeated handle
	// is a handle conflict.
	if _, err := service.ReplaceRoster(f.opCtx, "alpha", listed[0].ID, []store.CompanionAgentInput{{Handle: "Bad Handle", DisplayName: "A"}}); !errors.As(err, &field) || field.Field != "agents" {
		t.Fatalf("an invalid handle err=%v", err)
	}
	if _, err := service.ReplaceRoster(f.opCtx, "alpha", listed[0].ID, []store.CompanionAgentInput{{Handle: "a", DisplayName: "A"}, {Handle: "a", DisplayName: "B"}}); !errors.Is(err, store.ErrCompanionHandleConflict) {
		t.Fatalf("a repeated handle err=%v", err)
	}
}

// TestServiceReadsPropagateErrors injects a backend error into every new
// read and requires the error with no partial result.
func TestServiceReadsPropagateErrors(t *testing.T) {
	f := newFixture(t)
	issued := f.create(t, "Reader", store.CompanionConnectionInput{})
	for _, fail := range []string{"connections", "agents", "members", "events", "connection", "verify", "agent"} {
		failing := &failingStore{CompanionStore: f.st, fail: fail}
		service := &Service{Store: failing, Members: f.st}
		if fail == "members" {
			service.Members = failingMembers{}
		}
		switch fail {
		case "connections", "agents", "members":
			if listed, err := service.List(f.opCtx, f.operator, "alpha"); !errors.Is(err, errBackend) || listed != nil {
				t.Fatalf("list with %s failing = %v err=%v", fail, listed, err)
			}
			if fail == "agents" {
				if agents, err := service.Agents(f.opCtx, "alpha"); !errors.Is(err, errBackend) || agents != nil {
					t.Fatalf("agents read = %v err=%v", agents, err)
				}
			}
		case "events":
			if page, err := service.Events(f.opCtx, "alpha", issued.ID, "", 10); !errors.Is(err, errBackend) || page.Events != nil {
				t.Fatalf("events read = %+v err=%v", page, err)
			}
		case "connection":
			if _, err := service.RotateToken(f.opCtx, f.operator, "alpha", issued.ID); !errors.Is(err, errBackend) {
				t.Fatalf("a failed connection read err=%v", err)
			}
		case "verify":
			if connection, err := Authenticate(f.opCtx, failing, issued.BearerToken); !errors.Is(err, errBackend) || connection.ID != "" {
				t.Fatalf("a failed verification = %+v err=%v", connection, err)
			}
		case "agent":
			connection, err := Authenticate(f.opCtx, f.st, issued.BearerToken)
			if err != nil {
				t.Fatal(err)
			}
			if actor, err := Actor(f.opCtx, failing, connection, "bot"); !errors.Is(err, errBackend) || actor.ID != "" {
				t.Fatalf("a failed roster read = %+v err=%v", actor, err)
			}
		}
	}
}

// TestServiceKeepsSecretsWhenAnswerReadFails proves that a committed write
// that minted a one-time secret still returns it when the follow-up owner
// read fails, and that a write without a secret propagates the failure.
func TestServiceKeepsSecretsWhenAnswerReadFails(t *testing.T) {
	f := newFixture(t)
	service := &Service{Store: f.st, Members: failingMembers{}}
	issued, err := service.Create(f.opCtx, f.operator, "alpha", CreateInput{Name: "Kept", WebhookURL: "https://hooks.example.test/k"})
	if err != nil || issued.BearerToken == "" || issued.WebhookSecret == "" || issued.Connection.ID == "" || issued.Connection.Agents == nil {
		t.Fatalf("create = %+v err=%v", issued, err)
	}
	rotated, err := service.RotateToken(f.opCtx, f.operator, "alpha", issued.Connection.ID)
	if err != nil || rotated.BearerToken == "" {
		t.Fatalf("rotation = %+v err=%v", rotated, err)
	}
	name := "Renamed"
	if _, err := service.Update(f.opCtx, f.operator, "alpha", issued.Connection.ID, UpdateInput{Name: &name}); !errors.Is(err, errBackend) {
		t.Fatalf("an update without a secret err=%v", err)
	}
}

// TestServiceKeepsSecretsWhenAgentReadFails proves the same for a failed
// agent read on a connection with a registered roster: the secret is
// returned and the failure is not reported as an error.
func TestServiceKeepsSecretsWhenAgentReadFails(t *testing.T) {
	f := newFixture(t)
	issued := f.create(t, "Rostered", store.CompanionConnectionInput{})
	if _, err := f.st.ReplaceCompanionRoster(f.opCtx, "alpha", issued.ID, []store.CompanionAgentInput{{Handle: "kept", DisplayName: "Kept"}}); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: &failingStore{CompanionStore: f.st, fail: "agents"}, Members: f.st}
	rotated, err := service.RotateToken(f.opCtx, f.operator, "alpha", issued.ID)
	if err != nil || rotated.BearerToken == "" || rotated.Connection.ID != issued.ID {
		t.Fatalf("rotation with a failed agent read = %+v err=%v", rotated, err)
	}
	if _, err := Authenticate(f.opCtx, f.st, rotated.BearerToken); err != nil {
		t.Fatalf("the returned token is refused: %v", err)
	}
}
