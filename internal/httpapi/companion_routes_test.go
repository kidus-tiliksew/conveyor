package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// companionHarness drives the Companion routes through the full handler
// over the volatile backend with real tokens and role bindings
// (component-companions, Verification).
type companionHarness struct {
	t       *testing.T
	st      store.Backend
	handler http.Handler
	ctx     context.Context
	opCtx   context.Context
	tokens  map[core.WorkspaceRole]string
	users   map[core.WorkspaceRole]string
	foreign string
	ownerTx context.Context
}

func newCompanionHarness(t *testing.T) *companionHarness {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	system := store.WithActor(t.Context(), store.SystemActor())
	for _, workspace := range []string{"alpha", "beta"} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, workspace), &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
			t.Fatal(err)
		}
	}
	const ownerPAT = "companion-owner-token"
	if _, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Companions", Email: "owner@example.test", DisplayName: "Owner"}, ownerPAT); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(system, ownerPAT)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	h := &companionHarness{t: t, st: st, ctx: store.WithWorkspace(system, "alpha"), tokens: map[core.WorkspaceRole]string{}, users: map[core.WorkspaceRole]string{}, ownerTx: ownerCtx}
	member := func(email, workspace string, role core.WorkspaceRole) (string, string) {
		t.Helper()
		user, err := st.ProvisionIdentityUser(ownerCtx, email, "Name "+string(role))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.GrantWorkspaceRole(ownerCtx, email, workspace, role); err != nil {
			t.Fatal(err)
		}
		token, err := st.IssueOwnPersonalAccessToken(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "companion test")
		if err != nil {
			t.Fatal(err)
		}
		return user.ID, token.Value
	}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		h.users[role], h.tokens[role] = member(string(role)+"@example.test", "alpha", role)
	}
	_, h.foreign = member("foreign@example.test", "beta", core.WorkspaceRoleOperator)
	h.opCtx = store.WithWorkspace(store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "op", OwnerUserID: h.users[core.WorkspaceRoleOperator], Kind: core.CredentialUser}), store.Actor{ID: store.UserActorID(h.users[core.WorkspaceRoleOperator]), Role: core.ActorUser}), "alpha")
	server := NewServer(st)
	server.Workspaces, server.ConfigStore = st, st
	server.InvitationDelivery.PublicURL = oauthTestIssuer
	h.handler = server.Handler()
	return h
}

func (h *companionHarness) operator() string { return h.tokens[core.WorkspaceRoleOperator] }

func (h *companionHarness) do(token, method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

func (h *companionHarness) want(status int, token, method, path, body string) map[string]any {
	h.t.Helper()
	response := h.do(token, method, path, body)
	if response.Code != status {
		h.t.Fatalf("%s %s status=%d body=%s, want %d", method, path, response.Code, response.Body, status)
	}
	var decoded map[string]any
	if strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			h.t.Fatalf("%s %s body=%s: %v", method, path, response.Body, err)
		}
	}
	return decoded
}

func (h *companionHarness) wantError(status int, code, token, method, path, body string) {
	h.t.Helper()
	got := h.want(status, token, method, path, body)
	if got["error"] != code {
		h.t.Fatalf("%s %s error=%v, want %s", method, path, got, code)
	}
}

// create makes a connection through the route and returns its record and
// bearer token.
func (h *companionHarness) create(body string) (map[string]any, string) {
	h.t.Helper()
	got := h.want(http.StatusCreated, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", body)
	token, _ := got["bearer_token"].(string)
	return got["companion"].(map[string]any), token
}

// wantFieldRefusal requires the exact 422 body of a refusal with one field
// entry. An empty code means that the entry has no code key.
func (h *companionHarness) wantFieldRefusal(what, method, path, body, field, message, code string) {
	h.t.Helper()
	response := h.do(h.operator(), method, path, body)
	var refusal struct {
		Error   string                       `json:"error"`
		Message string                       `json:"message"`
		Fields  []map[string]json.RawMessage `json:"fields"`
	}
	var keys map[string]any
	if response.Code != http.StatusUnprocessableEntity || json.Unmarshal(response.Body.Bytes(), &refusal) != nil || json.Unmarshal(response.Body.Bytes(), &keys) != nil {
		h.t.Fatalf("%s: status=%d body=%s", what, response.Code, response.Body)
	}
	requireKeys(h.t, what, keys, "error", "message", "fields")
	if refusal.Error != "validation_failed" || refusal.Message != "A request field is not valid." || len(refusal.Fields) != 1 {
		h.t.Fatalf("%s: body=%s", what, response.Body)
	}
	entry := map[string]string{}
	for key, raw := range refusal.Fields[0] {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			h.t.Fatalf("%s: entry key %s holds %s: %v", what, key, raw, err)
		}
		entry[key] = value
	}
	if entry["field"] != field || entry["message"] != message {
		h.t.Fatalf("%s: entry=%v, want field %q and message %q", what, entry, field, message)
	}
	got, present := entry["code"]
	if code == "" && present {
		h.t.Fatalf("%s: unexpected code key %q in the field entry", what, got)
	}
	if code != "" && got != code {
		h.t.Fatalf("%s: code=%q, want %q", what, got, code)
	}
	want := 2
	if code != "" {
		want = 3
	}
	if len(entry) != want {
		h.t.Fatalf("%s: entry=%v holds an unknown key", what, entry)
	}
}

func requireKeys(t *testing.T, what string, object map[string]any, keys ...string) {
	t.Helper()
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	slices.Sort(got)
	want := slices.Clone(keys)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s keys = %v, want %v", what, got, want)
	}
}

var connectionKeys = []string{"id", "workspace_id", "name", "status", "owner_user_id", "owner_display_name", "capabilities", "allowed_stages", "subscribed_event_types",
	"webhook_url", "webhook_configured", "last_delivery_http_status", "last_delivery_error_class", "last_delivery_at", "last_delivery_id", "revoked_at", "created_at", "updated_at", "agents"}

// TestCompanionOperatorRoutes proves the operator surface and its Wire
// contract: exact envelopes and record keys, one-time secrets under
// no-store, the URL secret lifecycle, rotation that refuses the old token at
// once, revocation that is repeatable and refuses the token, the refusal
// codes, and that a non-operator and a Companion token are refused
// (req-companion-connections AC-1.1 to AC-1.4).
func TestCompanionOperatorRoutes(t *testing.T) {
	h := newCompanionHarness(t)
	response := h.do(h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Reviewer","capabilities":["claim_work","forum_participate"],"allowed_stages":["review","plan"]}`)
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body)
	}
	var created map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	requireKeys(t, "create envelope", created, "companion", "bearer_token")
	record := created["companion"].(map[string]any)
	requireKeys(t, "connection", record, connectionKeys...)
	token := created["bearer_token"].(string)
	id := record["id"].(string)
	if !strings.HasPrefix(token, "cv_cmp_"+id+"_") || record["status"] != "active" || record["owner_user_id"] != h.users[core.WorkspaceRoleOperator] ||
		record["owner_display_name"] != "Name operator" || record["webhook_url"] != nil || record["webhook_configured"] != false || record["revoked_at"] != nil {
		t.Fatalf("created = %v", created)
	}
	if got := record["allowed_stages"].([]any); len(got) != 2 || got[0] != "plan" || got[1] != "review" {
		t.Fatalf("allowed_stages = %v", got)
	}
	// A webhook URL returns its signing secret once.
	withURL := h.want(http.StatusCreated, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Hooked","webhook_url":"https://hooks.example.test/x","subscribed_event_types":["gate.resolved"]}`)
	requireKeys(t, "create with URL", withURL, "companion", "bearer_token", "webhook_secret")
	hookedID := withURL["companion"].(map[string]any)["id"].(string)

	// List serves no secret.
	list := h.do(h.operator(), http.MethodGet, "/v1/workspaces/alpha/companions", "")
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), token) || strings.Contains(list.Body.String(), withURL["webhook_secret"].(string)) ||
		strings.Contains(list.Body.String(), "token_hash") || strings.Contains(list.Body.String(), "ciphertext") {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body)
	}
	var listed map[string][]map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || len(listed["companions"]) != 2 {
		t.Fatalf("listed = %v err=%v", listed, err)
	}
	requireKeys(t, "listed connection", listed["companions"][0], connectionKeys...)

	// PATCH: adding a URL mints a secret, removing it deletes it.
	added := h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+id, `{"webhook_url":"https://hooks.example.test/r"}`)
	requireKeys(t, "URL add", added, "companion", "webhook_secret")
	removed := h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+id, `{"webhook_url":null,"name":"Reviewer two"}`)
	requireKeys(t, "URL removal", removed, "companion")
	if c := removed["companion"].(map[string]any); c["webhook_configured"] != false || c["name"] != "Reviewer two" {
		t.Fatalf("removed = %v", c)
	}
	h.wantError(http.StatusConflict, "name_conflict", h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+id, `{"name":"Hooked"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+id, `{"owner_user_id":"`+h.users[core.WorkspaceRoleMaintainer]+`"}`)
	// The feed admits only a Companion token: a person's is 401.
	h.wantError(http.StatusUnauthorized, "unauthorized", h.operator(), http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
	h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")

	// Token rotation refuses the previous token at once.
	rotated := h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+id+"/rotate-token", "")
	requireKeys(t, "token rotation", rotated, "companion", "bearer_token")
	h.wantError(http.StatusUnauthorized, "unauthorized", token, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
	newToken := rotated["bearer_token"].(string)
	h.want(http.StatusOK, newToken, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
	secret := h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+hookedID+"/rotate-webhook-secret", "{}")
	requireKeys(t, "secret rotation", secret, "companion", "webhook_secret")
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+id+"/rotate-webhook-secret", "")
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+id+"/rotate-token", `{"extra":1}`)

	// Revocation refuses the token, is repeatable, and blocks later changes.
	revoked := h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+id+"/revoke", "")
	requireKeys(t, "revocation", revoked, "companion")
	again := h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+id+"/revoke", "")
	if revoked["companion"].(map[string]any)["revoked_at"] != again["companion"].(map[string]any)["revoked_at"] || again["companion"].(map[string]any)["status"] != "revoked" {
		t.Fatalf("repeat revoke = %v", again)
	}
	h.wantError(http.StatusUnauthorized, "unauthorized", newToken, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
	for _, path := range []string{"", "/rotate-token", "/rotate-webhook-secret"} {
		method := http.MethodPost
		body := ""
		if path == "" {
			method, body = http.MethodPatch, `{"name":"Again"}`
		}
		h.wantError(http.StatusConflict, "companion_revoked", h.operator(), method, "/v1/workspaces/alpha/companions/"+id+path, body)
	}
	h.wantError(http.StatusNotFound, "companion_not_found", h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/cmp_000000000000000000000000/revoke", "")

	// A maintainer and a foreign operator are refused with the concealed
	// workspace answer; a Companion token is refused with 401.
	for _, refused := range []string{h.tokens[core.WorkspaceRoleMaintainer], h.tokens[core.WorkspaceRoleViewer], h.foreign} {
		got := h.do(refused, http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Nope"}`)
		if got.Code != http.StatusNotFound || !strings.Contains(got.Body.String(), "workspace_not_found") {
			t.Fatalf("a non-operator create status=%d body=%s", got.Code, got.Body)
		}
	}
	_, live := h.create(`{"name":"Live","capabilities":["claim_work"]}`)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/workspaces/alpha/companions"}, {http.MethodPost, "/v1/workspaces/alpha/companions"},
		{http.MethodPatch, "/v1/workspaces/alpha/companions/" + hookedID}, {http.MethodPost, "/v1/workspaces/alpha/companions/" + hookedID + "/rotate-token"},
		{http.MethodPost, "/v1/workspaces/alpha/companions/" + hookedID + "/rotate-webhook-secret"}, {http.MethodPost, "/v1/workspaces/alpha/companions/" + hookedID + "/revoke"},
	} {
		if got := h.do(live, route.method, route.path, `{"name":"Companion"}`); got.Code != http.StatusUnauthorized {
			t.Fatalf("a Companion token on %s %s status=%d", route.method, route.path, got.Code)
		}
	}
	if connection, err := h.st.GetCompanionConnection(h.ctx, "alpha", hookedID); err != nil || !connection.Active() || connection.Name != "Hooked" {
		t.Fatalf("a refused Companion request changed the connection: %+v err=%v", connection, err)
	}
}

// TestCompanionRequestValidation walks the request rules in one table:
// invalid JSON is 400 invalid_request, an unknown field and every invalid
// field is 422 validation_failed with fields, and nothing is stored
// (req-companion-connections AC-2.1; component-companions invariant 9).
func TestCompanionRequestValidation(t *testing.T) {
	h := newCompanionHarness(t)
	for _, c := range []struct {
		body, code, field string
		status            int
	}{
		{`{`, "invalid_request", "", http.StatusBadRequest},
		{`[]`, "invalid_request", "", http.StatusBadRequest},
		{`{"name":"A"} {}`, "invalid_request", "", http.StatusBadRequest},
		{`{"name":"A","cv_cmp_secret_name":true}`, "validation_failed", "request", http.StatusUnprocessableEntity},
		{`{}`, "validation_failed", "name", http.StatusUnprocessableEntity},
		{`{"name":5}`, "validation_failed", "name", http.StatusUnprocessableEntity},
		{`{"name":"A","capabilities":["operate_gates"]}`, "validation_failed", "capabilities", http.StatusUnprocessableEntity},
		{`{"name":"A","capabilities":["propose_documents"]}`, "validation_failed", "capabilities", http.StatusUnprocessableEntity},
		{`{"name":"A","allowed_stages":["merge"]}`, "validation_failed", "allowed_stages", http.StatusUnprocessableEntity},
		{`{"name":"A","subscribed_event_types":["x"]}`, "validation_failed", "subscribed_event_types", http.StatusUnprocessableEntity},
		{`{"name":"A","webhook_url":"http://hooks.example.test"}`, "validation_failed", "webhook_url", http.StatusUnprocessableEntity},
		{`{"name":"` + strings.Repeat("é", 121) + `"}`, "validation_failed", "name", http.StatusUnprocessableEntity},
	} {
		response := h.do(h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", c.body)
		var got struct {
			Error  string                  `json:"error"`
			Fields []companionFieldMessage `json:"fields"`
		}
		if response.Code != c.status || json.Unmarshal(response.Body.Bytes(), &got) != nil || got.Error != c.code {
			t.Fatalf("%s: status=%d body=%s", c.body, response.Code, response.Body)
		}
		if c.field != "" && (len(got.Fields) != 1 || got.Fields[0].Field != c.field || got.Fields[0].Message == "") {
			t.Fatalf("%s: fields=%+v", c.body, got.Fields)
		}
		if c.field == "" && got.Fields != nil {
			t.Fatalf("%s: a non-validation refusal carries fields", c.body)
		}
	}
	h.wantFieldRefusal("bad URL", http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"A","webhook_url":"http://hooks.example.test"}`,
		"webhook_url", "webhook_url must be an absolute https URL with a host and no user information", "")
	kept, _ := h.create(`{"name":"` + strings.Repeat("é", 120) + `"}`)
	h.wantError(http.StatusConflict, "name_conflict", h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"`+strings.Repeat("é", 120)+`"}`)
	// Without the process key a URL is refused on webhook_url, with the
	// plain message and the code a client branches on (DEC-255), and nothing
	// is stored.
	const keyMessage, keyCode = "webhook signing encryption is not configured", "signing_key_unavailable"
	h.st.ConfigureGitHubAppKeyEncryptionKey(nil)
	h.wantFieldRefusal("create without the key", http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Keyless","webhook_url":"https://hooks.example.test"}`,
		"webhook_url", keyMessage, keyCode)
	listed, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil || len(listed) != 1 || listed[0].ID != kept["id"] {
		t.Fatalf("refused requests stored %+v err=%v", listed, err)
	}
	h.wantFieldRefusal("first URL without the key", http.MethodPatch, "/v1/workspaces/alpha/companions/"+listed[0].ID, `{"webhook_url":"https://hooks.example.test"}`,
		"webhook_url", keyMessage, keyCode)
	// Rotation needs a connection that got its secret while the key was set.
	rotation := newCompanionHarness(t)
	hooked := rotation.want(http.StatusCreated, rotation.operator(), http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Hooked","webhook_url":"https://hooks.example.test"}`)
	if secret, _ := hooked["webhook_secret"].(string); secret == "" {
		t.Fatal("a create with the key issued no secret")
	}
	hookedID, _ := hooked["companion"].(map[string]any)["id"].(string)
	rotation.st.ConfigureGitHubAppKeyEncryptionKey(nil)
	rotation.wantFieldRefusal("rotation without the key", http.MethodPost, "/v1/workspaces/alpha/companions/"+hookedID+"/rotate-webhook-secret", "",
		"webhook_secret", keyMessage, keyCode)
	// PATCH rules: an empty update, a null list, and an unknown field.
	id := listed[0].ID
	for _, body := range []string{`{}`, `{"capabilities":null}`, `{"token_hash":"x"}`, `{"name":null}`} {
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+id, body)
	}
}

// TestCompanionSecretAnswersStayUncompressed proves that every answer that
// issues a bearer token or a signing secret stays out of response
// compression, also when the client accepts gzip, while an ordinary answer
// keeps it negotiable.
func TestCompanionSecretAnswersStayUncompressed(t *testing.T) {
	h := newCompanionHarness(t)
	gzipDo := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+h.operator())
		request.Header.Set("Accept-Encoding", "gzip")
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}
	created := gzipDo(http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"`+strings.Repeat("Padded name ", 9)+`"}`)
	var body map[string]any
	if created.Code != http.StatusCreated || created.Header().Get("Content-Encoding") != "" || json.Unmarshal(created.Body.Bytes(), &body) != nil {
		t.Fatalf("create status=%d encoding=%q", created.Code, created.Header().Get("Content-Encoding"))
	}
	id := body["companion"].(map[string]any)["id"].(string)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/workspaces/alpha/companions/" + id + "/rotate-token", ""},
		{http.MethodPatch, "/v1/workspaces/alpha/companions/" + id, `{"webhook_url":"https://hooks.example.test/` + strings.Repeat("p", 900) + `"}`},
		{http.MethodPost, "/v1/workspaces/alpha/companions/" + id + "/rotate-webhook-secret", ""},
	} {
		if response := gzipDo(c.method, c.path, c.body); response.Code != http.StatusOK || response.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s %s status=%d encoding=%q", c.method, c.path, response.Code, response.Header().Get("Content-Encoding"))
		}
	}
}

// TestCompanionInvalidUTF8RefusedBeforeDecoding sends raw invalid UTF-8
// bytes and unpaired surrogate escapes, which encoding/json would replace
// with U+FFFD, to the create, PATCH, and roster routes. Each is 422
// validation_failed and writes nothing, and valid multi-byte text at the
// code-point limits still passes (approved plan, Validation and encryption:
// "Reject invalid UTF-8 rather than count replacement characters").
func TestCompanionInvalidUTF8RefusedBeforeDecoding(t *testing.T) {
	h := newCompanionHarness(t)
	record, token := h.create(`{"name":"Valid"}`)
	id := record["id"].(string)
	before, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, body, field string }{
		{http.MethodPost, "/v1/workspaces/alpha/companions", "{\"name\":\"bad\xffname\"}", "request"},
		{http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"lone \ud800 surrogate"}`, "name"},
		{http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"ok","capabilities":["\udfff"]}`, "capabilities"},
		{http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"ok","webhook_url":"https://hooks.example.test/\ud800"}`, "webhook_url"},
		{http.MethodPatch, "/v1/workspaces/alpha/companions/" + id, "{\"name\":\"\xc3\x28\"}", "request"},
		{http.MethodPatch, "/v1/workspaces/alpha/companions/" + id, `{"name":"\udc00"}`, "name"},
		// An escaped backslash before "ufffd" is text, not an escape, so
		// it cannot mask the lone surrogate after it.
		{http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"\\ufffd\ud800"}`, "name"},
		{http.MethodPatch, "/v1/workspaces/alpha/companions/" + id, `{"name":"\\ufffd\ud800"}`, "name"},
		{http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"high then text \ud83dx"}`, "name"},
	} {
		response := h.do(h.operator(), c.method, c.path, c.body)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), `"validation_failed"`) || !strings.Contains(response.Body.String(), `"field":"`+c.field+`"`) {
			t.Fatalf("%s %q status=%d body=%s", c.method, c.body, response.Code, response.Body)
		}
	}
	after, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil || len(after) != len(before) || after[0].Name != "Valid" || after[0].UpdatedAt != before[0].UpdatedAt {
		t.Fatalf("a refused request wrote: before=%+v after=%+v err=%v", before, after, err)
	}
	// Roster entries are refused the same way and keep the stored roster.
	h.want(http.StatusOK, token, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"kept","display_name":"Kept","role_summary":"","is_admin":false}]}`)
	for _, body := range []string{
		"{\"agents\":[{\"handle\":\"bad\",\"display_name\":\"\xff\",\"role_summary\":\"\",\"is_admin\":false}]}",
		"{\"agents\":[{\"handle\":\"bad\",\"display_name\":\"Bad\",\"role_summary\":\"\xfe\xff\",\"is_admin\":false}]}",
		`{"agents":[{"handle":"bad","display_name":"\ud83d","role_summary":"","is_admin":false}]}`,
		`{"agents":[{"handle":"bad","display_name":"Bad","role_summary":"\udfff","is_admin":false}]}`,
		`{"agents":[{"handle":"bad","display_name":"\\ufffd\ud800","role_summary":"","is_admin":false}]}`,
	} {
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", token, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", body)
	}
	agents, err := h.st.ListCompanionAgents(h.ctx, "alpha")
	if err != nil || len(agents) != 1 || agents[0].Handle != "kept" {
		t.Fatalf("a refused roster wrote: %+v err=%v", agents, err)
	}
	// Valid multi-byte text, a paired surrogate escape, and a U+FFFD the
	// client sends itself all pass.
	h.create(`{"name":"` + strings.Repeat("界", 120) + `"}`)
	h.create(`{"name":"emoji 😀 and �"}`)
	h.create(`{"name":"escaped \ud83d\ude00 pair, escaped \ufffd, and text \\ufffd"}`)
	h.want(http.StatusOK, token, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"wide","display_name":"`+strings.Repeat("é", 120)+`","role_summary":"`+strings.Repeat("界", 1000)+`","is_admin":false}]}`)
}

// TestPairedEscapes covers the escape rule on raw JSON values: a lone or
// reversed surrogate escape is refused, wherever it sits, and an escaped
// backslash never starts an escape.
func TestPairedEscapes(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want bool
	}{
		{`"plain"`, true},
		{`"\ufffd"`, true},
		{"\"\uFFFD\"", true},
		{`"\ud83d\ude00"`, true},
		{`"\uD83D\uDE00"`, true},
		{`"\\ufffd"`, true},
		{`"\\ud800"`, true},
		{`"\\\\\ud83d\ude00"`, true},
		{`["a","\u00e9"]`, true},
		{`"\ud800"`, false},
		{`"\udfff"`, false},
		{`"\\ufffd\ud800"`, false},
		{`"\ud83dx"`, false},
		{`"\ud83d\u0041"`, false},
		{`"\ude00\ud83d"`, false},
		{`["ok","\udc00"]`, false},
	} {
		if got := pairedEscapes(json.RawMessage(c.raw)); got != c.want {
			t.Errorf("pairedEscapes(%s) = %v, want %v", c.raw, got, c.want)
		}
	}
}

// TestCompanionOversizedBodyAnswers413 sends a body one byte over the 4 MiB
// bound to every body-reading Companion route, with a declared length and
// with an unknown (chunked) length. Each answers 413 body_too_large, as the
// shared bounded read decides, and writes nothing; an ordinary field-limit
// violation still answers 422 (component-http-api invariant 17;
// component-companions invariant 9).
func TestCompanionOversizedBodyAnswers413(t *testing.T) {
	h := newCompanionHarness(t)
	record, token := h.create(`{"name":"Bounded","webhook_url":"https://hooks.example.test/bounded"}`)
	id := record["id"].(string)
	roster := "/v1/workspaces/alpha/companions/self/roster"
	h.want(http.StatusOK, token, http.MethodPut, roster, `{"agents":[{"handle":"kept","display_name":"Kept","role_summary":"","is_admin":false}]}`)
	before, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	over := `{"name":"` + strings.Repeat("a", companionBodyLimit-len(`{"name":""}`)+1) + `"}`
	if len(over) != companionBodyLimit+1 {
		t.Fatalf("oversized body is %d bytes, want %d", len(over), companionBodyLimit+1)
	}
	base := "/v1/workspaces/alpha/companions"
	for _, c := range []struct{ name, token, method, path string }{
		{"create", h.operator(), http.MethodPost, base},
		{"update", h.operator(), http.MethodPatch, base + "/" + id},
		{"rotate token", h.operator(), http.MethodPost, base + "/" + id + "/rotate-token"},
		{"rotate webhook secret", h.operator(), http.MethodPost, base + "/" + id + "/rotate-webhook-secret"},
		{"revoke", h.operator(), http.MethodPost, base + "/" + id + "/revoke"},
		{"roster", token, http.MethodPut, roster},
	} {
		for _, chunked := range []bool{false, true} {
			request := httptest.NewRequest(c.method, c.path, strings.NewReader(over))
			if chunked {
				request.ContentLength = -1
			}
			request.Header.Set("Authorization", "Bearer "+c.token)
			response := httptest.NewRecorder()
			h.handler.ServeHTTP(response, request)
			if response.Code != http.StatusRequestEntityTooLarge || strings.TrimSpace(response.Body.String()) != `{"error":"body_too_large","message":"The request body exceeds the size limit."}` {
				t.Fatalf("%s (chunked=%v): status=%d body=%.200s, want 413 body_too_large", c.name, chunked, response.Code, response.Body)
			}
		}
	}
	after, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil || len(after) != len(before) {
		t.Fatalf("connections after oversized bodies = %d err=%v, want %d", len(after), err, len(before))
	}
	for i := range before {
		if after[i].ID != before[i].ID || after[i].Name != before[i].Name || after[i].UpdatedAt != before[i].UpdatedAt || !after[i].Active() {
			t.Fatalf("an oversized body wrote: before=%+v after=%+v", before[i], after[i])
		}
	}
	agents, err := h.st.ListCompanionAgents(h.ctx, "alpha")
	if err != nil || len(agents) != 1 || agents[0].Handle != "kept" {
		t.Fatalf("an oversized roster wrote: %+v err=%v", agents, err)
	}
	// The original token still works, so no rotation or revocation ran.
	h.want(http.StatusOK, token, http.MethodGet, base+"/agents", "")
	// An ordinary field-limit violation keeps its 422 answer.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPost, base, `{"name":"`+strings.Repeat("a", 121)+`"}`)
}

// listFailingStore fails the connection list read with a backend error.
type listFailingStore struct {
	store.CompanionStore
}

func (listFailingStore) ListCompanionConnections(context.Context, string) ([]store.CompanionConnection, error) {
	return nil, errors.New("list read failed")
}

// TestCompanionRefusalsCarryMessage drives every JSON refusal the new
// handlers write and checks the plan v5 body: exactly error and its fixed
// message, plus fields for validation_failed, with no token or store error
// text (component-http-api invariant 15).
func TestCompanionRefusalsCarryMessage(t *testing.T) {
	h := newCompanionHarness(t)
	record, token := h.create(`{"name":"Messages"}`)
	id := record["id"].(string)
	revoked, _ := h.create(`{"name":"Revoked"}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revoked["id"].(string)+"/revoke", "")
	_, other := h.create(`{"name":"Other"}`)
	roster := "/v1/workspaces/alpha/companions/self/roster"
	h.want(http.StatusOK, other, http.MethodPut, roster, `{"agents":[{"handle":"taken","display_name":"Taken","role_summary":"","is_admin":false}]}`)
	failing := NewServer(h.st)
	failing.Workspaces, failing.ConfigStore = h.st, h.st
	failing.Companions = &companions.Service{Store: listFailingStore{CompanionStore: h.st}, Members: failing.Memberships}
	base := "/v1/workspaces/alpha/companions"
	for _, c := range []struct {
		code, token, method, path, body string
		header                          map[string]string
		handler                         http.Handler
		status                          int
	}{
		{code: "unauthorized", method: http.MethodPut, path: roster, body: `{"agents":[]}`, status: http.StatusUnauthorized},
		{code: "invalid_request", token: h.operator(), method: http.MethodPost, path: base, body: `{"name":`, status: http.StatusBadRequest},
		{code: "invalid_cursor", token: token, method: http.MethodGet, path: base + "/events?after=not-a-cursor", status: http.StatusBadRequest},
		{code: "companion_not_found", token: h.operator(), method: http.MethodPost, path: base + "/cmp_000000000000000000000000/revoke", status: http.StatusNotFound},
		{code: "companion_revoked", token: h.operator(), method: http.MethodPost, path: base + "/" + revoked["id"].(string) + "/rotate-token", status: http.StatusConflict},
		{code: "name_conflict", token: h.operator(), method: http.MethodPost, path: base, body: `{"name":"Messages"}`, status: http.StatusConflict},
		{code: "handle_conflict", token: token, method: http.MethodPut, path: roster, body: `{"agents":[{"handle":"taken","display_name":"T","role_summary":"","is_admin":false}]}`, status: http.StatusConflict},
		{code: "validation_failed", token: h.operator(), method: http.MethodPatch, path: base + "/" + id, body: `{"name":"` + strings.Repeat("a", 121) + `"}`, status: http.StatusUnprocessableEntity},
		{code: "workspace_conflict", token: token, method: http.MethodGet, path: base + "/events", header: map[string]string{"X-Workspace-ID": "beta"}, status: http.StatusBadRequest},
		{code: "body_too_large", token: h.operator(), method: http.MethodPost, path: base, body: `{"name":"` + strings.Repeat("a", companionBodyLimit) + `"}`, status: http.StatusRequestEntityTooLarge},
		{code: "internal_error", token: h.operator(), method: http.MethodGet, path: base, handler: failing.Handler(), status: http.StatusInternalServerError},
	} {
		request := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		if c.token != "" {
			request.Header.Set("Authorization", "Bearer "+c.token)
		}
		for key, value := range c.header {
			request.Header.Set(key, value)
		}
		handler := h.handler
		if c.handler != nil {
			handler = c.handler
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var body map[string]any
		if response.Code != c.status || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: status=%d body=%.300s, want %d", c.code, response.Code, response.Body, c.status)
		}
		keys := []string{"error", "message"}
		if c.code == "validation_failed" {
			keys = append(keys, "fields")
		}
		requireKeys(t, c.code, body, keys...)
		message, _ := body["message"].(string)
		if body["error"] != c.code || message == "" || message != companionRefusalMessages[c.code] {
			t.Fatalf("%s: body=%v, want the fixed message %q", c.code, body, companionRefusalMessages[c.code])
		}
		for _, secret := range []string{token, other, "list read failed"} {
			if strings.Contains(response.Body.String(), secret) {
				t.Fatalf("%s: the body carries a token or store error text: %s", c.code, response.Body)
			}
		}
	}
}

// TestCompanionListRoutesPage covers the two list routes under the shared
// page parameters with no default page: without limit the whole list and no
// paging header, with limit and offset that slice and the three headers,
// and a page parameter violation 400 in the shared reader's plain-text
// shape (approved plan v5; component-http-api invariant 19).
func TestCompanionListRoutesPage(t *testing.T) {
	h := newCompanionHarness(t)
	_, first := h.create(`{"name":"First"}`)
	_, second := h.create(`{"name":"Second"}`)
	_, third := h.create(`{"name":"Third"}`)
	roster := "/v1/workspaces/alpha/companions/self/roster"
	for handle, token := range map[string]string{"one": first, "two": second, "three": third} {
		h.want(http.StatusOK, token, http.MethodPut, roster, `{"agents":[{"handle":"`+handle+`","display_name":"A","role_summary":"","is_admin":false}]}`)
	}
	headers := []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"}
	for _, route := range []struct{ name, token, path, key string }{
		{"connections", h.operator(), "/v1/workspaces/alpha/companions", "companions"},
		{"agents (person)", h.operator(), "/v1/workspaces/alpha/companions/agents", "agents"},
		{"agents (companion)", first, "/v1/workspaces/alpha/companions/agents", "agents"},
	} {
		whole := h.do(route.token, http.MethodGet, route.path, "")
		var all map[string][]map[string]any
		if whole.Code != http.StatusOK || json.Unmarshal(whole.Body.Bytes(), &all) != nil || len(all[route.key]) != 3 {
			t.Fatalf("%s without limit: status=%d body=%s", route.name, whole.Code, whole.Body)
		}
		for _, header := range headers {
			if whole.Header().Get(header) != "" {
				t.Fatalf("%s without limit set %s", route.name, header)
			}
		}
		paged := h.do(route.token, http.MethodGet, route.path+"?limit=1&offset=1", "")
		var slice map[string][]map[string]any
		if paged.Code != http.StatusOK || json.Unmarshal(paged.Body.Bytes(), &slice) != nil || len(slice[route.key]) != 1 {
			t.Fatalf("%s with limit and offset: status=%d body=%s", route.name, paged.Code, paged.Body)
		}
		if got, want := slice[route.key][0], all[route.key][1]; got["handle"] != want["handle"] || got["id"] != want["id"] {
			t.Fatalf("%s page = %v, want the second item %v", route.name, got, want)
		}
		if paged.Header().Get("X-Conveyor-Total") != "3" || paged.Header().Get("X-Conveyor-Limit") != "1" || paged.Header().Get("X-Conveyor-Offset") != "1" {
			t.Fatalf("%s paging headers = %v", route.name, paged.Header())
		}
		for _, query := range []string{"limit=0", "limit=201", "limit=x", "offset=1", "limit=1&limit=2"} {
			refused := h.do(route.token, http.MethodGet, route.path+"?"+query, "")
			if refused.Code != http.StatusBadRequest || !strings.HasPrefix(refused.Header().Get("Content-Type"), "text/plain") {
				t.Fatalf("%s ?%s: status=%d body=%s, want the shared 400", route.name, query, refused.Code, refused.Body)
			}
		}
	}
}

// TestCompanionRoutesUseSharedAdmission checks the admission rules the
// Companion routes take from the shared guards (component-http-api
// invariants 4, 7, 8, and 9): a session needs its proof on a mutation, a
// Bearer header is judged alone and never falls back to the session cookie,
// a refused bearer carries the Bearer challenge, the refusal order is
// credential, session proof, workspace, and another workspace's connection
// answers as a missing one (invariant 13). No refused request writes.
func TestCompanionRoutesUseSharedAdmission(t *testing.T) {
	h := newCompanionHarness(t)
	system := store.WithActor(t.Context(), store.SystemActor())
	link, err := h.st.IssueSignInLink(system, "operator@example.test")
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := h.st.RedeemSignInLink(system, link.Value)
	if err != nil {
		t.Fatal(err)
	}
	base := "/v1/workspaces/alpha/companions"
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session.Value}) }
	proof := func(r *http.Request) {
		r.Header.Set("X-Conveyor-CSRF", "1")
		r.Header.Set("Origin", oauthTestIssuer)
	}
	for _, c := range []struct {
		name, method, path, body string
		prepare                  []func(*http.Request)
		status                   int
		challenge                bool
	}{
		{"session without proof", http.MethodPost, base, `{"name":"No proof"}`, []func(*http.Request){cookie}, http.StatusForbidden, false},
		{"session proof before workspace", http.MethodPost, "/v1/workspaces/beta/companions", `{"name":"Beta"}`, []func(*http.Request){cookie}, http.StatusForbidden, false},
		{"no credential before workspace", http.MethodPost, "/v1/workspaces/beta/companions", `{"name":"Beta"}`, nil, http.StatusUnauthorized, true},
		{"bad person bearer beside a session", http.MethodPost, base, `{"name":"Fallback"}`, []func(*http.Request){cookie, proof, func(r *http.Request) { r.Header.Set("Authorization", "Bearer not-a-token") }}, http.StatusUnauthorized, true},
		{"bad person bearer on agents beside a session", http.MethodGet, base + "/agents", "", []func(*http.Request){cookie, func(r *http.Request) { r.Header.Set("Authorization", "Bearer not-a-token") }}, http.StatusUnauthorized, true},
		{"bad companion bearer on agents beside a session", http.MethodGet, base + "/agents", "", []func(*http.Request){cookie, func(r *http.Request) { r.Header.Set("Authorization", "Bearer cv_cmp_unknown_secret") }}, http.StatusUnauthorized, true},
		{"bad companion bearer on roster beside a session", http.MethodPut, base + "/self/roster", `{"agents":[]}`, []func(*http.Request){cookie, proof, func(r *http.Request) { r.Header.Set("Authorization", "Bearer cv_cmp_unknown_secret") }}, http.StatusUnauthorized, true},
		{"session with proof", http.MethodPost, base, `{"name":"By session"}`, []func(*http.Request){cookie, proof}, http.StatusCreated, false},
	} {
		request := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		for _, prepare := range c.prepare {
			prepare(request)
		}
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		if response.Code != c.status {
			t.Fatalf("%s: status=%d body=%s, want %d", c.name, response.Code, response.Body, c.status)
		}
		if c.challenge && response.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s: WWW-Authenticate=%q, want Bearer", c.name, response.Header().Get("WWW-Authenticate"))
		}
	}
	connections, err := h.st.ListCompanionConnections(h.ctx, "alpha")
	if err != nil || len(connections) != 1 || connections[0].Name != "By session" {
		t.Fatalf("connections = %+v err=%v, want only the admitted session's", connections, err)
	}
	// Another workspace's connection answers exactly as a missing one of
	// this workspace (invariant 13), and stays unchanged.
	foreign := h.want(http.StatusCreated, h.foreign, http.MethodPost, "/v1/workspaces/beta/companions", `{"name":"Beta owned"}`)
	foreignID := foreign["companion"].(map[string]any)["id"].(string)
	for _, act := range []struct{ method, suffix, body string }{
		{http.MethodPatch, "", `{"name":"Taken over"}`},
		{http.MethodPost, "/rotate-token", ""},
		{http.MethodPost, "/rotate-webhook-secret", ""},
		{http.MethodPost, "/revoke", ""},
	} {
		h.wantError(http.StatusNotFound, "companion_not_found", h.operator(), act.method, base+"/"+foreignID+act.suffix, act.body)
		h.wantError(http.StatusNotFound, "companion_not_found", h.operator(), act.method, base+"/cmp_000000000000000000000000"+act.suffix, act.body)
	}
	betaConnections, err := h.st.ListCompanionConnections(store.WithWorkspace(system, "beta"), "beta")
	if err != nil || len(betaConnections) != 1 || betaConnections[0].Name != "Beta owned" || !betaConnections[0].Active() {
		t.Fatalf("beta connections = %+v err=%v", betaConnections, err)
	}
}

// harnessMember provisions a member of alpha with role and returns its user
// ID and personal access token.
func (h *companionHarness) harnessMember(email string, role core.WorkspaceRole) (string, string) {
	h.t.Helper()
	user, err := h.st.ProvisionIdentityUser(h.ownerTx, email, "Name "+string(role))
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, email, "alpha", role); err != nil {
		h.t.Fatal(err)
	}
	token, err := h.st.IssueOwnPersonalAccessToken(store.WithActor(h.t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "companion test")
	if err != nil {
		h.t.Fatal(err)
	}
	return user.ID, token.Value
}

// TestAssignableCompanionsRoute proves GET
// /v1/workspaces/{id}/companions/assignable (component-companions, Public
// surfaces): it requires set_assignee, so a maintainer reads it without
// manage_workspace and a contributor, a viewer, a Companion token, and a
// member of another workspace are refused. Each row holds id and name only,
// in name order, and revoked connections and connections without claim_work
// are left out before paging, so the total counts only assignable rows. Without limit it is the whole list.
func TestAssignableCompanionsRoute(t *testing.T) {
	h := newCompanionHarness(t)
	path := "/v1/workspaces/alpha/companions/assignable"
	empty := h.want(http.StatusOK, h.tokens[core.WorkspaceRoleMaintainer], http.MethodGet, path, "")
	if rows, ok := empty["companions"].([]any); !ok || len(rows) != 0 {
		t.Fatalf("empty workspace = %v", empty)
	}
	zulu, zuluToken := h.create(`{"name":"Zulu","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	alpha, _ := h.create(`{"name":"Alpha","capabilities":["claim_work","forum_participate"]}`)
	h.create(`{"name":"Forum only","capabilities":["forum_participate"]}`)
	revoked, _ := h.create(`{"name":"Revoked","capabilities":["claim_work"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revoked["id"].(string)+"/revoke", "")
	_, contributor := h.harnessMember("contributor@example.test", core.WorkspaceRoleContributor)
	for _, token := range []string{h.tokens[core.WorkspaceRoleMaintainer], h.operator()} {
		response := h.do(token, http.MethodGet, path, "")
		var body map[string][]map[string]any
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("assignable read status=%d body=%s", response.Code, response.Body)
		}
		rows := body["companions"]
		if len(rows) != 2 || rows[0]["id"] != alpha["id"] || rows[0]["name"] != "Alpha" || rows[1]["id"] != zulu["id"] || rows[1]["name"] != "Zulu" {
			t.Fatalf("assignable rows = %v", rows)
		}
		for _, row := range rows {
			requireKeys(t, "assignable row", row, "id", "name")
		}
		if response.Header().Get("X-Conveyor-Total") != "" {
			t.Fatalf("an unpaged answer set paging headers: %v", response.Header())
		}
	}
	paged := h.do(h.operator(), http.MethodGet, path+"?limit=1&offset=1", "")
	var page map[string][]map[string]any
	if paged.Code != http.StatusOK || json.Unmarshal(paged.Body.Bytes(), &page) != nil || len(page["companions"]) != 1 || page["companions"][0]["name"] != "Zulu" ||
		paged.Header().Get("X-Conveyor-Total") != "2" || paged.Header().Get("X-Conveyor-Limit") != "1" || paged.Header().Get("X-Conveyor-Offset") != "1" {
		t.Fatalf("paged assignable status=%d headers=%v body=%s", paged.Code, paged.Header(), paged.Body)
	}
	for _, query := range []string{"limit=0", "limit=x", "offset=1"} {
		if refused := h.do(h.operator(), http.MethodGet, path+"?"+query, ""); refused.Code != http.StatusBadRequest {
			t.Fatalf("?%s status=%d", query, refused.Code)
		}
	}
	for name, token := range map[string]string{"contributor": contributor, "viewer": h.tokens[core.WorkspaceRoleViewer], "companion": zuluToken, "foreign": h.foreign} {
		if response := h.do(token, http.MethodGet, path, ""); response.Code == http.StatusOK {
			t.Fatalf("%s read the assignable list: %s", name, response.Body)
		}
	}
}
