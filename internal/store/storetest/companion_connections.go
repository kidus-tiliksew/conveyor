package storetest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runCompanions holds every backend to the Companion connection contract
// (component-companions v2 invariants 1 to 9, State and failure;
// req-companion-connections REQ-1 to REQ-4; req-security-boundaries AC-1.7,
// AC-2.9; req-accounts-and-membership AC-3.5). store.Backend embeds
// store.CompanionStore, so every case calls the fixture's backend directly.
// Each case starts from a fresh fixture with a generated process key.
func runCompanions(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, companionFixture)
	}{
		{"CRUDAndValidation", runCompanionCRUDAndValidation},
		{"NameUnique", runCompanionNameUnique},
		{"ConcurrentNameCreate", runCompanionConcurrentNameCreate},
		{"LiveOwnerAndRotation", runCompanionLiveOwnerAndRotation},
		{"SecretIsolationAndDelivery", runCompanionSecretIsolationAndDelivery},
		{"WebhookURLLifecycle", runCompanionWebhookURLLifecycle},
		{"HandleConflictKeepsRoster", runCompanionHandleConflictKeepsRoster},
		{"DuplicateHandleWithinRoster", runCompanionDuplicateHandleWithinRoster},
		{"ConcurrentRosterConflict", runCompanionConcurrentRosterConflict},
		{"RevokeReleasesHandle", runCompanionRevokeReleasesHandle},
		{"ConcurrentEventAppendAndRead", runCompanionConcurrentEventAppendAndRead},
		{"CursorFilteringAndBounds", runCompanionCursorFilteringAndBounds},
		{"ClaimAttributionRoundTrip", runCompanionClaimAttributionRoundTrip},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, newCompanionFixture(t, factory)) })
	}
}

// companionFixture is a fresh fixture whose backend holds a generated
// process key and an active operator who owns the connections it creates.
type companionFixture struct {
	Fixture
	key      []byte
	operator string
	ctx      context.Context
	// emails maps each provisioned user ID to its email.
	emails map[string]string
}

func newCompanionFixture(t *testing.T, factory Factory) companionFixture {
	t.Helper()
	x := factory.fresh(t, nil)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	x.Backend.ConfigureGitHubAppKeyEncryptionKey(key)
	f := companionFixture{Fixture: x, key: key, emails: map[string]string{}}
	f.operator = f.member(t, x.Workspace, "operator", core.WorkspaceRoleOperator)
	f.ctx = f.as(f.operator)
	return f
}

// member provisions an active account with role in workspace and returns its
// user ID.
func (f *companionFixture) member(t *testing.T, workspace, name string, role core.WorkspaceRole) string {
	t.Helper()
	email := fmt.Sprintf("companion-%s-%d-%s@fixture-member.test", strings.Trim(fixtureEmailUnsafe.ReplaceAllString(strings.ToLower(workspace), "-"), "-"), len(f.emails)+1, name)
	user, err := f.Backend.ProvisionIdentityUser(f.Context, email, "Companion "+name)
	requireOK(t, err)
	f.emails[user.ID] = email
	f.grant(t, workspace, user.ID, email, role)
	return user.ID
}

func (f *companionFixture) grant(t *testing.T, workspace, userID, email string, role core.WorkspaceRole) {
	t.Helper()
	ctx := store.WithCredential(store.WithWorkspace(f.Context, workspace), core.AuthenticatedCredential{ID: "fixture-operator", OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	_, err := f.Backend.GrantWorkspaceRole(ctx, email, workspace, role)
	requireOK(t, err)
}

func (f *companionFixture) email(t *testing.T, userID string) string {
	t.Helper()
	email, ok := f.emails[userID]
	if !ok {
		t.Fatalf("user %s was not provisioned by the fixture", userID)
	}
	return email
}

// as binds a user actor for a store write.
func (f *companionFixture) as(userID string) context.Context {
	return store.WithActor(f.Context, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

// otherWorkspace creates a second workspace whose operator is the fixture
// operator.
func (f *companionFixture) otherWorkspace(t *testing.T, suffix string) string {
	t.Helper()
	other := f.Workspace + "-" + suffix
	systemCtx := store.WithActor(store.WithWorkspace(context.Background(), other), store.SystemActor())
	_, err := f.Backend.CreateWorkspace(systemCtx, other, "Companion "+suffix, &config.Config{Workspace: other})
	requireOK(t, err)
	f.grant(t, other, f.operator, f.email(t, f.operator), core.WorkspaceRoleOperator)
	return other
}

func (f *companionFixture) create(t *testing.T, name string, input store.CompanionConnectionInput) store.IssuedCompanionConnection {
	t.Helper()
	input.Name = name
	if input.OwnerUserID == "" {
		input.OwnerUserID = f.operator
	}
	issued, err := f.Backend.CreateCompanionConnection(f.ctx, f.Workspace, input)
	requireOK(t, err)
	return issued
}

// audits returns the Companion audit events of companionID in the fixture
// workspace, oldest first.
func (f *companionFixture) audits(t *testing.T, companionID string) []core.Event {
	t.Helper()
	events, err := f.WorkspaceEvents(store.WithWorkspace(f.Context, f.Workspace), "companion.")
	requireOK(t, err)
	var out []core.Event
	for _, event := range events {
		var audit store.CompanionEventAudit
		requireOK(t, json.Unmarshal(event.Payload, &audit))
		if audit.CompanionID == companionID {
			out = append(out, event)
		}
	}
	return out
}

func companionAuditKinds(events []core.Event) []string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// requireNoCompanionSecret fails when raw holds a secret value or a
// credential field name.
func requireNoCompanionSecret(t *testing.T, what string, raw []byte, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(string(raw), secret) {
			t.Fatalf("%s holds a secret value", what)
		}
	}
	for _, field := range []string{"token_salt", "token_hash", "ciphertext", "TokenSalt", "TokenHash", "WebhookSecretCiphertext"} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("%s names credential field %s", what, field)
		}
	}
}

func runCompanionCRUDAndValidation(t *testing.T, f companionFixture) {
	st := f.Backend
	before := time.Now().Add(-time.Second)
	issued := f.create(t, "  Review bot  ", store.CompanionConnectionInput{
		Capabilities:         []core.Capability{core.CapabilityRequestChanges, core.CapabilityClaimWork, core.CapabilityClaimWork},
		AllowedStages:        []string{"review", "plan"},
		SubscribedEventTypes: []string{store.CompanionEventGateResolved},
	})
	if !store.ValidCompanionID(issued.ID) || issued.Name != "Review bot" || issued.WorkspaceID != f.Workspace || issued.OwnerUserID != f.operator {
		t.Fatalf("created = %+v", issued.CompanionConnection)
	}
	if !slices.Equal(issued.Capabilities, []core.Capability{core.CapabilityClaimWork, core.CapabilityRequestChanges}) || !slices.Equal(issued.AllowedStages, []string{"plan", "review"}) {
		t.Fatalf("created lists = %v %v, want canonical subsets", issued.Capabilities, issued.AllowedStages)
	}
	if id, ok := store.ParseCompanionToken(issued.BearerToken); !ok || id != issued.ID || issued.WebhookSecret != "" || issued.WebhookConfigured {
		t.Fatalf("create returned token for %q ok=%v, webhook secret set=%v", id, ok, issued.WebhookSecret != "")
	}
	if issued.CreatedAt.Before(before) || !issued.Active() || len(issued.RosterHandles) != 0 {
		t.Fatalf("created timestamps or state = %+v", issued.CompanionConnection)
	}
	got, err := st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if got.ID != issued.ID || got.Name != issued.Name || !got.CreatedAt.Equal(issued.CreatedAt) || !slices.Equal(got.SubscribedEventTypes, issued.SubscribedEventTypes) {
		t.Fatalf("read = %+v, want %+v", got, issued.CompanionConnection)
	}
	raw, err := json.Marshal(got)
	requireOK(t, err)
	requireNoCompanionSecret(t, "the summary", raw, issued.BearerToken)
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); !slices.Equal(kinds, []string{store.CompanionCreatedEvent}) {
		t.Fatalf("audit = %v", kinds)
	}
	created := f.audits(t, issued.ID)[0]
	if created.ActorID != store.UserActorID(f.operator) || created.TaskID != "" {
		t.Fatalf("created audit actor=%q task=%q", created.ActorID, created.TaskID)
	}
	requireNoCompanionSecret(t, "the created audit", created.Payload, issued.BearerToken)

	// Update, list, and an unchanged update that writes nothing.
	name, stages := "Release bot", []string{"implement"}
	updated, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{Name: &name, AllowedStages: &stages})
	requireOK(t, err)
	if updated.Name != name || !slices.Equal(updated.AllowedStages, stages) || updated.WebhookSecret != "" || !updated.UpdatedAt.After(issued.UpdatedAt.Add(-time.Microsecond)) {
		t.Fatalf("updated = %+v", updated.CompanionConnection)
	}
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionUpdatedEvent}) {
		t.Fatalf("audit after updates = %v, want one update event", kinds)
	}
	second := f.create(t, "Second", store.CompanionConnectionInput{})
	if len(second.AllowedStages) != 0 || second.AllowedStages == nil || len(second.Capabilities) != 0 {
		t.Fatalf("absent lists = %#v %#v, want empty lists", second.AllowedStages, second.Capabilities)
	}
	list, err := st.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	// The list orders by creation time, then ID.
	want := []store.CompanionConnection{issued.CompanionConnection, second.CompanionConnection}
	store.SortCompanionConnections(want)
	if len(list) != 2 || list[0].ID != want[0].ID || list[1].ID != want[1].ID {
		t.Fatalf("list = %+v", list)
	}

	// Every invalid input stores nothing and appends nothing.
	supplementary := "\U0001F600"
	refusals := map[string]store.CompanionConnectionInput{
		"blank name":          {Name: "  "},
		"121 characters":      {Name: strings.Repeat(supplementary, 121)},
		"operator capability": {Name: "x1", Capabilities: []core.Capability{core.CapabilityManageWorkspace}},
		"gate capability":     {Name: "x2", Capabilities: []core.Capability{core.CapabilityOperateGates}},
		"task creation":       {Name: "x3", Capabilities: []core.Capability{core.CapabilityCreateTasks}},
		"proposal":            {Name: "x4", Capabilities: []core.Capability{core.CapabilityProposeDocuments}},
		"spec stage":          {Name: "x5", AllowedStages: []string{"spec"}},
		"event type":          {Name: "x6", SubscribedEventTypes: []string{"task.created"}},
		"http URL":            {Name: "x7", WebhookURL: "http://hooks.example.test/a"},
		"long URL":            {Name: "x8", WebhookURL: "https://hooks.example.test/" + strings.Repeat("a", 2049)},
		"invalid UTF-8":       {Name: "x9\xff"},
		"NUL in the name":     {Name: "Review\x00bot"},
	}
	for what, input := range refusals {
		input.OwnerUserID = f.operator
		if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, input); !errors.Is(err, store.ErrCompanionValidation) {
			t.Fatalf("%s: err=%v, want ErrCompanionValidation", what, err)
		}
	}
	if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: strings.Repeat(supplementary, 120), OwnerUserID: f.operator}); err != nil {
		t.Fatalf("a 120-character name is refused: %v", err)
	}
	bad := []core.Capability{core.CapabilityConfirmDocuments}
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{Capabilities: &bad}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("an update to an operator capability err=%v", err)
	}
	list, err = st.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	if len(list) != 3 {
		t.Fatalf("refused creates stored connections: %d", len(list))
	}
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); len(kinds) != 2 {
		t.Fatalf("a refused update appended audit: %v", kinds)
	}

	// Unknown connections, scope, and the actor rule.
	for _, id := range []string{"cmp_ffffffffffffffffffffffff", "not-an-id", ""} {
		if _, err := st.GetCompanionConnection(f.Context, f.Workspace, id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown %q err=%v", id, err)
		}
	}
	other := f.otherWorkspace(t, "crud")
	if _, err := st.GetCompanionConnection(f.Context, other, issued.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another workspace read the connection: %v", err)
	}
	if list, err := st.ListCompanionConnections(f.Context, other); err != nil || len(list) != 0 {
		t.Fatalf("another workspace lists %d connections err=%v", len(list), err)
	}
	actorless := store.WithWorkspace(context.Background(), f.Workspace)
	if _, err := st.CreateCompanionConnection(actorless, f.Workspace, store.CompanionConnectionInput{Name: "nobody", OwnerUserID: f.operator}); !errors.Is(err, store.ErrMissingActor) {
		t.Fatalf("an actorless create err=%v", err)
	}
	if _, err := st.RevokeCompanionConnection(actorless, f.Workspace, issued.ID); !errors.Is(err, store.ErrMissingActor) {
		t.Fatalf("an actorless revoke err=%v", err)
	}

	// The owner must be an active operator of the workspace.
	maintainer := f.member(t, f.Workspace, "maintainer", core.WorkspaceRoleMaintainer)
	if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: "maintained", OwnerUserID: maintainer}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("a maintainer owner err=%v", err)
	}
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{OwnerUserID: &maintainer}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("a maintainer reassignment err=%v", err)
	}
	if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: "ghost", OwnerUserID: "usr-missing"}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("an unknown owner err=%v", err)
	}
}

func runCompanionNameUnique(t *testing.T, f companionFixture) {
	st := f.Backend
	first := f.create(t, "Bot", store.CompanionConnectionInput{})
	for _, name := range []string{"Bot", " Bot ", "Bot\t"} {
		if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: name, OwnerUserID: f.operator}); !errors.Is(err, store.ErrCompanionNameConflict) {
			t.Fatalf("name %q err=%v, want ErrCompanionNameConflict", name, err)
		}
	}
	// Exact, case-sensitive comparison.
	lower := f.create(t, "bot", store.CompanionConnectionInput{})
	taken := "Bot"
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, lower.ID, store.CompanionConnectionUpdate{Name: &taken}); !errors.Is(err, store.ErrCompanionNameConflict) {
		t.Fatalf("a rename onto a taken name err=%v", err)
	}
	// Revocation does not free the name.
	_, err := st.RevokeCompanionConnection(f.ctx, f.Workspace, first.ID)
	requireOK(t, err)
	if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: "Bot", OwnerUserID: f.operator}); !errors.Is(err, store.ErrCompanionNameConflict) {
		t.Fatalf("a revoked connection's name was reused: %v", err)
	}
	// Another workspace may use the name.
	other := f.otherWorkspace(t, "names")
	elsewhere, err := st.CreateCompanionConnection(f.ctx, other, store.CompanionConnectionInput{Name: "Bot", OwnerUserID: f.operator})
	if err != nil {
		t.Fatalf("another workspace cannot use the name: %v", err)
	}
	// Each workspace's audit events stay in that workspace.
	for _, c := range []struct {
		workspace, holds, lacks string
	}{{f.Workspace, first.ID, elsewhere.ID}, {other, elsewhere.ID, first.ID}} {
		events, err := f.WorkspaceEvents(store.WithWorkspace(f.Context, c.workspace), "companion.")
		requireOK(t, err)
		holds := false
		for _, event := range events {
			var audit store.CompanionEventAudit
			requireOK(t, json.Unmarshal(event.Payload, &audit))
			if audit.WorkspaceID != c.workspace || audit.CompanionID == c.lacks {
				t.Fatalf("workspace %s reads audit %+v", c.workspace, audit)
			}
			holds = holds || audit.CompanionID == c.holds
		}
		if !holds {
			t.Fatalf("workspace %s lacks its own audit", c.workspace)
		}
	}
	list, err := st.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	if len(list) != 2 {
		t.Fatalf("list holds %d connections, want 2", len(list))
	}
}

func runCompanionConcurrentNameCreate(t *testing.T, f companionFixture) {
	const racers = 6
	var wg sync.WaitGroup
	results := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = f.Backend.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: "Racer", OwnerUserID: f.operator})
		}()
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		switch {
		case err == nil:
			winners++
		case !errors.Is(err, store.ErrCompanionNameConflict):
			t.Fatalf("a racing create failed with %v", err)
		}
	}
	list, err := f.Backend.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	if winners != 1 || len(list) != 1 {
		t.Fatalf("winners=%d stored=%d, want exactly one", winners, len(list))
	}
	if audits := f.audits(t, list[0].ID); len(audits) != 1 {
		t.Fatalf("the winner has %d audit events", len(audits))
	}
}

func runCompanionLiveOwnerAndRotation(t *testing.T, f companionFixture) {
	st := f.Backend
	backup := f.member(t, f.Workspace, "backup", core.WorkspaceRoleOperator)
	issued := f.create(t, "Owner bot", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}})
	verified, err := st.VerifyCompanionToken(f.Context, issued.BearerToken)
	requireOK(t, err)
	if verified.ID != issued.ID || verified.WorkspaceID != f.Workspace || verified.OwnerUserID != f.operator {
		t.Fatalf("verified = %+v", verified)
	}
	for _, refused := range []string{"", "cv_cmp_", issued.BearerToken + "0", strings.Replace(issued.BearerToken, issued.ID, "cmp_ffffffffffffffffffffffff", 1)} {
		if _, err := st.VerifyCompanionToken(f.Context, refused); !errors.Is(err, store.ErrCompanionUnauthorized) {
			t.Fatalf("a forged token err=%v", err)
		}
	}

	// A demoted owner is refused, and restoring the binding restores access.
	ownerEmail := f.email(t, f.operator)
	f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleMaintainer)
	if _, err := st.VerifyCompanionToken(f.Context, issued.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a demoted owner's token err=%v", err)
	}
	f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleOperator)
	if _, err := st.VerifyCompanionToken(f.Context, issued.BearerToken); err != nil {
		t.Fatalf("a restored owner's token is refused: %v", err)
	}

	// Rotation refuses the previous token at once.
	rotated, err := st.RotateCompanionToken(f.ctx, f.Workspace, issued.ID)
	requireOK(t, err)
	if rotated.BearerToken == "" || rotated.BearerToken == issued.BearerToken || rotated.WebhookSecret != "" {
		t.Fatal("rotation returned no new token")
	}
	if _, err := st.VerifyCompanionToken(f.Context, issued.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("the previous token err=%v after rotation", err)
	}
	if _, err := st.VerifyCompanionToken(f.Context, rotated.BearerToken); err != nil {
		t.Fatalf("the rotated token is refused: %v", err)
	}

	// Reassigning ownership to another operator, then deactivating the
	// first owner, leaves the connection live under its new owner.
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{OwnerUserID: &backup}); err != nil {
		t.Fatal(err)
	}
	deactivateUser(t, f.Fixture, f.Context, f.operator)
	if verified, err := st.VerifyCompanionToken(f.Context, rotated.BearerToken); err != nil || verified.OwnerUserID != backup {
		t.Fatalf("a reassigned connection = %+v err=%v", verified, err)
	}
	// A connection still owned by the deactivated account is refused.
	stale := f.create(t, "Stale owner bot", store.CompanionConnectionInput{OwnerUserID: backup})
	backupCtx := f.as(backup)
	if _, err := st.UpdateCompanionConnection(backupCtx, f.Workspace, stale.ID, store.CompanionConnectionUpdate{OwnerUserID: &f.operator}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("a reassignment to a deactivated account err=%v", err)
	}
	deactivateUser(t, f.Fixture, f.Context, backup)
	for _, token := range []string{rotated.BearerToken, stale.BearerToken} {
		if _, err := st.VerifyCompanionToken(f.Context, token); !errors.Is(err, store.ErrCompanionUnauthorized) {
			t.Fatalf("a token of a deactivated owner err=%v", err)
		}
	}

	// Revocation refuses every later use and takes no rotation.
	live := f.member(t, f.Workspace, "live", core.WorkspaceRoleOperator)
	liveCtx := f.as(live)
	revocable, err := st.CreateCompanionConnection(liveCtx, f.Workspace, store.CompanionConnectionInput{Name: "Revocable", OwnerUserID: live})
	requireOK(t, err)
	revoked, err := st.RevokeCompanionConnection(liveCtx, f.Workspace, revocable.ID)
	requireOK(t, err)
	if revoked.Active() || revoked.RevokedAt == nil {
		t.Fatalf("revoked = %+v", revoked)
	}
	if _, err := st.VerifyCompanionToken(f.Context, revocable.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a revoked token err=%v", err)
	}
	if _, err := st.RotateCompanionToken(liveCtx, f.Workspace, revocable.ID); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("a revoked rotation err=%v", err)
	}
	again, err := st.RevokeCompanionConnection(liveCtx, f.Workspace, revocable.ID)
	requireOK(t, err)
	if !again.RevokedAt.Equal(*revoked.RevokedAt) {
		t.Fatal("a second revocation changed the record")
	}
	kinds := companionAuditKinds(f.audits(t, issued.ID))
	if !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionTokenRotatedEvent, store.CompanionUpdatedEvent}) {
		t.Fatalf("audit = %v", kinds)
	}
	if kinds := companionAuditKinds(f.audits(t, revocable.ID)); !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionRevokedEvent}) {
		t.Fatalf("revocation audit = %v, want one revoked event", kinds)
	}
	for _, event := range f.audits(t, issued.ID) {
		requireNoCompanionSecret(t, event.Kind+" audit", event.Payload, issued.BearerToken, rotated.BearerToken)
	}
}

func runCompanionSecretIsolationAndDelivery(t *testing.T, f companionFixture) {
	st := f.Backend
	issued := f.create(t, "Hook bot", store.CompanionConnectionInput{WebhookURL: "https://hooks.example.test/a", SubscribedEventTypes: []string{store.CompanionEventGateResolved, store.CompanionEventForumThreadCreated}})
	if issued.WebhookSecret == "" || !issued.WebhookConfigured || issued.WebhookURL != "https://hooks.example.test/a" {
		t.Fatalf("a webhook connection = %+v secret set=%v", issued.CompanionConnection, issued.WebhookSecret != "")
	}
	secret, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if secret != issued.WebhookSecret {
		t.Fatal("the secret for use differs from the issued secret")
	}
	t.Run("CompanionReaderBinding", func(t *testing.T) {
		runSecretReaderBinding(t, f.Fixture, f.ctx, f.key, secretReader[string]{
			read: func(ctx context.Context, workspace string) (string, error) {
				return st.GetCompanionWebhookSecretForUse(ctx, workspace, issued.ID)
			},
			issued:     func(got string) bool { return got == issued.WebhookSecret },
			emptyID:    store.ErrWorkspaceRequired,
			trimsID:    true,
			missingKey: store.ErrCompanionSigningKeyUnavailable,
		})
		// The scope answers before the connection ID, so a caller with no
		// workspace learns nothing about the ID.
		for _, id := range []string{"", "not-a-connection"} {
			if value, err := st.GetCompanionWebhookSecretForUse(store.WithWorkspace(f.Context, ""), f.Workspace, id); !errors.Is(err, store.ErrWorkspaceRequired) || value != "" {
				t.Fatalf("no binding and the invalid ID %q: err=%v", id, err)
			}
			if value, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, id); !errors.Is(err, store.ErrNotFound) || value != "" {
				t.Fatalf("the invalid ID %q: err=%v", id, err)
			}
		}
	})
	// The stored form opens only under the key that sealed it: another key
	// or no key opens nothing, so the secret is not stored in plaintext.
	other := make([]byte, 32)
	if _, err := rand.Read(other); err != nil {
		t.Fatal(err)
	}
	f.Backend.ConfigureGitHubAppKeyEncryptionKey(other)
	if value, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); !errors.Is(err, store.ErrCompanionSigningKeyUnavailable) || value != "" {
		t.Fatalf("another key opened the secret: err=%v", err)
	}
	f.Backend.ConfigureGitHubAppKeyEncryptionKey(nil)
	if value, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); !errors.Is(err, store.ErrCompanionSigningKeyUnavailable) || value != "" {
		t.Fatalf("no key opened the secret: err=%v", err)
	}
	// Without the key a request that would store a secret stores nothing.
	if _, err := st.CreateCompanionConnection(f.ctx, f.Workspace, store.CompanionConnectionInput{Name: "Keyless", OwnerUserID: f.operator, WebhookURL: "https://hooks.example.test/b"}); !errors.Is(err, store.ErrCompanionSigningKeyUnavailable) {
		t.Fatalf("a keyless webhook create err=%v", err)
	}
	if _, err := st.RotateCompanionWebhookSecret(f.ctx, f.Workspace, issued.ID); !errors.Is(err, store.ErrCompanionSigningKeyUnavailable) {
		t.Fatalf("a keyless rotation err=%v", err)
	}
	list, err := st.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	if len(list) != 1 {
		t.Fatalf("a keyless create stored a connection: %d", len(list))
	}
	f.Backend.ConfigureGitHubAppKeyEncryptionKey(f.key)

	// Rotation returns a new secret once; summaries, lists, and audit
	// events never hold one.
	rotated, err := st.RotateCompanionWebhookSecret(f.ctx, f.Workspace, issued.ID)
	requireOK(t, err)
	if rotated.WebhookSecret == "" || rotated.WebhookSecret == issued.WebhookSecret || rotated.BearerToken != "" {
		t.Fatal("rotation returned no new signing secret")
	}
	if secret, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); err != nil || secret != rotated.WebhookSecret {
		t.Fatalf("the secret for use is not the rotated one: err=%v", err)
	}
	secrets := []string{issued.BearerToken, issued.WebhookSecret, rotated.WebhookSecret}
	got, err := st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	for what, value := range map[string]any{"summary": got, "list": list, "rotated summary": rotated.CompanionConnection} {
		raw, err := json.Marshal(value)
		requireOK(t, err)
		requireNoCompanionSecret(t, what, raw, secrets...)
	}
	for _, event := range f.audits(t, issued.ID) {
		requireNoCompanionSecret(t, event.Kind+" audit", event.Payload, secrets...)
	}
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionWebhookSecretRotatedEvent}) {
		t.Fatalf("audit = %v", kinds)
	}

	// Webhook targets: active, live owner, URL, and a matching subscription.
	quiet := f.create(t, "Quiet bot", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	narrow := f.create(t, "Narrow bot", store.CompanionConnectionInput{WebhookURL: "https://hooks.example.test/c", SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable}})
	targets, err := st.ListCompanionWebhookTargets(f.Context, f.Workspace, store.CompanionEventGateResolved)
	requireOK(t, err)
	if len(targets) != 1 || targets[0].ID != issued.ID {
		t.Fatalf("gate.resolved targets = %+v", targets)
	}
	raw, err := json.Marshal(targets)
	requireOK(t, err)
	requireNoCompanionSecret(t, "the target list", raw, secrets...)
	if targets, err := st.ListCompanionWebhookTargets(f.Context, f.Workspace, store.CompanionEventWorkOrderClaimable); err != nil || len(targets) != 1 || targets[0].ID != narrow.ID {
		t.Fatalf("work_order.claimable targets = %+v err=%v", targets, err)
	}
	if _, err := st.ListCompanionWebhookTargets(f.Context, f.Workspace, "task.created"); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("an unknown event type err=%v", err)
	}
	if _, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, quiet.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a connection without a webhook answered a secret: %v", err)
	}

	// The delivery summary round-trips and changes nothing else.
	at := time.Now().UTC().Truncate(time.Second)
	requireOK(t, st.RecordCompanionWebhookDelivery(f.Context, f.Workspace, issued.ID, store.CompanionDeliveryStatus{HTTPStatus: 503, ErrorClass: "http_status", At: at, DeliveryID: "dlv_1"}))
	got, err = st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if got.LastDelivery == nil || got.LastDelivery.HTTPStatus != 503 || got.LastDelivery.ErrorClass != "http_status" || !got.LastDelivery.At.Equal(at) || got.LastDelivery.DeliveryID != "dlv_1" || !got.UpdatedAt.Equal(rotated.UpdatedAt) {
		t.Fatalf("delivery summary = %+v updated=%s", got.LastDelivery, got.UpdatedAt)
	}
	requireOK(t, st.RecordCompanionWebhookDelivery(f.Context, f.Workspace, issued.ID, store.CompanionDeliveryStatus{HTTPStatus: 204, At: at.Add(time.Second), DeliveryID: "dlv_2"}))
	got, err = st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if got.LastDelivery == nil || got.LastDelivery.ErrorClass != "" || got.LastDelivery.DeliveryID != "dlv_2" {
		t.Fatalf("the second delivery summary = %+v", got.LastDelivery)
	}
	if err := st.RecordCompanionWebhookDelivery(f.Context, f.Workspace, issued.ID, store.CompanionDeliveryStatus{ErrorClass: "dial tcp: refused", At: at, DeliveryID: "dlv_3"}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("raw error text err=%v", err)
	}
	// A delayed, older result never replaces the newer one.
	requireOK(t, st.RecordCompanionWebhookDelivery(f.Context, f.Workspace, issued.ID, store.CompanionDeliveryStatus{HTTPStatus: 503, ErrorClass: "http_status", At: at.Add(-time.Second), DeliveryID: "dlv_old"}))
	got, err = st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if got.LastDelivery == nil || got.LastDelivery.DeliveryID != "dlv_2" {
		t.Fatalf("an older delivery replaced the newer one: %+v", got.LastDelivery)
	}
	if err := st.RecordCompanionWebhookDelivery(f.Context, f.Workspace, "cmp_ffffffffffffffffffffffff", store.CompanionDeliveryStatus{HTTPStatus: 204, At: at, DeliveryID: "dlv_4"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown connection's delivery err=%v", err)
	}
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); len(kinds) != 2 {
		t.Fatalf("a delivery record appended audit: %v", kinds)
	}

	// A revoked connection is no target and answers no secret.
	_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, issued.ID)
	requireOK(t, err)
	if targets, err := st.ListCompanionWebhookTargets(f.Context, f.Workspace, store.CompanionEventGateResolved); err != nil || len(targets) != 0 {
		t.Fatalf("a revoked connection is a target: %+v err=%v", targets, err)
	}
	if _, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a revoked connection's secret err=%v", err)
	}
	// An owner who is no longer an operator makes the connection no target.
	ownerEmail := f.email(t, f.operator)
	f.member(t, f.Workspace, "backup", core.WorkspaceRoleOperator)
	f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleExecutor)
	if targets, err := st.ListCompanionWebhookTargets(f.Context, f.Workspace, store.CompanionEventWorkOrderClaimable); err != nil || len(targets) != 0 {
		t.Fatalf("a demoted owner's connection is a target: %+v err=%v", targets, err)
	}
	if _, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, narrow.ID); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a demoted owner's secret err=%v", err)
	}
}

func runCompanionWebhookURLLifecycle(t *testing.T, f companionFixture) {
	st := f.Backend
	issued := f.create(t, "Lifecycle bot", store.CompanionConnectionInput{})
	if _, err := st.RotateCompanionWebhookSecret(f.ctx, f.Workspace, issued.ID); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("rotating a missing secret err=%v", err)
	}
	// Absent to present mints one secret, returned once.
	url := "https://hooks.example.test/first"
	set, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{WebhookURL: &url})
	requireOK(t, err)
	if set.WebhookSecret == "" || !set.WebhookConfigured || set.WebhookURL != url {
		t.Fatalf("setting a URL = %+v secret set=%v", set.CompanionConnection, set.WebhookSecret != "")
	}
	if secret, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); err != nil || secret != set.WebhookSecret {
		t.Fatalf("the minted secret is not stored: err=%v", err)
	}
	// Changing a configured URL keeps the secret and returns none.
	changed := "https://hooks.example.test/second"
	moved, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{WebhookURL: &changed})
	requireOK(t, err)
	if moved.WebhookSecret != "" || moved.WebhookURL != changed {
		t.Fatalf("changing the URL = %+v returned a secret=%v", moved.CompanionConnection, moved.WebhookSecret != "")
	}
	if secret, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); err != nil || secret != set.WebhookSecret {
		t.Fatalf("changing the URL replaced the secret: err=%v", err)
	}
	// Present to absent deletes the secret.
	empty := ""
	cleared, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{WebhookURL: &empty})
	requireOK(t, err)
	if cleared.WebhookConfigured || cleared.WebhookURL != "" || cleared.WebhookSecret != "" {
		t.Fatalf("removing the URL = %+v", cleared.CompanionConnection)
	}
	if _, err := st.GetCompanionWebhookSecretForUse(f.Context, f.Workspace, issued.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a removed secret answered: %v", err)
	}
	// Without the key, setting a URL again stores nothing.
	f.Backend.ConfigureGitHubAppKeyEncryptionKey(nil)
	if _, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{WebhookURL: &url}); !errors.Is(err, store.ErrCompanionSigningKeyUnavailable) {
		t.Fatalf("a keyless URL update err=%v", err)
	}
	got, err := st.GetCompanionConnection(f.Context, f.Workspace, issued.ID)
	requireOK(t, err)
	if got.WebhookConfigured || got.WebhookURL != "" {
		t.Fatalf("a keyless URL update stored %+v", got)
	}
	f.Backend.ConfigureGitHubAppKeyEncryptionKey(f.key)
	again, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, issued.ID, store.CompanionConnectionUpdate{WebhookURL: &url})
	requireOK(t, err)
	if again.WebhookSecret == "" || again.WebhookSecret == set.WebhookSecret {
		t.Fatal("setting the URL again minted no fresh secret")
	}
	kinds := companionAuditKinds(f.audits(t, issued.ID))
	if !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionUpdatedEvent, store.CompanionUpdatedEvent, store.CompanionUpdatedEvent, store.CompanionUpdatedEvent}) {
		t.Fatalf("audit = %v", kinds)
	}
	for _, event := range f.audits(t, issued.ID) {
		requireNoCompanionSecret(t, event.Kind+" audit", event.Payload, set.WebhookSecret, again.WebhookSecret, issued.BearerToken)
	}
}
