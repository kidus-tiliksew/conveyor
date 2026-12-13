package httpapi

// REST routes for notification preferences and task subscriptions
// (req-operator-notifications AC-1.1 to AC-1.4, AC-2.4, AC-5.1;
// component-operator-notifications invariants 1 to 4 and 16; DEC-105(1),
// (3); DEC-163(1), (2), (5)). Every failure message holds a fixed label, a status
// code, a count, or a boolean. No message prints a body or an error text.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	notificationPath       = "/v1/me/notifications"
	notificationOwnerToken = "notifications-owner-token"
	notificationOrigin     = "http://example.com"
)

// notificationHarness serves the real router over a volatile backend. The
// owner is an operator of alpha and beta. The member is a viewer of alpha
// and a maintainer of beta. Nobody but the owner's own grant reaches gamma,
// where only the member is bound. The loner has no membership.
type notificationHarness struct {
	t                       *testing.T
	st                      store.Backend
	server                  *Server
	owner, member, loner    core.IdentityUser
	memberToken, lonerToken string
	ownerSession            string
	ownerCtx                context.Context
	mail                    *countingMailSender
}

// countingMailSender is the merged sender interface with a fake that sends
// nothing and counts each call, so no production mail leaves a test.
type countingMailSender struct{ sends atomic.Int64 }

func (s *countingMailSender) Send(context.Context, mailer.Message) (mailer.Receipt, error) {
	s.sends.Add(1)
	return mailer.Receipt{}, errors.New("test sender sends nothing")
}

func newNotificationHarness(t *testing.T) *notificationHarness {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	system := store.WithActor(t.Context(), store.SystemActor())
	must := func(label string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("harness: %s failed", label)
		}
	}
	for _, workspace := range []string{"alpha", "beta", "gamma"} {
		_, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, workspace), &config.Config{Workspace: workspace})
		must("bootstrap workspace", err)
	}
	_, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Notifications", Email: "owner@example.test", DisplayName: "Owner"}, notificationOwnerToken)
	must("bootstrap identity", err)
	owner, err := st.VerifyPersonalAccessToken(system, notificationOwnerToken)
	must("verify owner token", err)
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	member, err := st.ProvisionIdentityUser(ownerCtx, "member@example.test", "Member")
	must("provision member", err)
	loner, err := st.ProvisionIdentityUser(ownerCtx, "loner@example.test", "Loner")
	must("provision loner", err)
	for _, grant := range []struct {
		email, workspace string
		role             core.WorkspaceRole
	}{
		{owner.Email, "alpha", core.WorkspaceRoleOperator}, {owner.Email, "beta", core.WorkspaceRoleOperator},
		{member.Email, "alpha", core.WorkspaceRoleViewer}, {member.Email, "beta", core.WorkspaceRoleMaintainer},
		{member.Email, "gamma", core.WorkspaceRoleViewer},
	} {
		_, err := st.GrantWorkspaceRole(ownerCtx, grant.email, grant.workspace, grant.role)
		must("grant role", err)
	}
	token := func(user core.IdentityUser) string {
		issued, err := st.IssueOwnPersonalAccessToken(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "notifications test")
		must("issue token", err)
		return issued.Value
	}
	link, err := st.IssueSignInLink(system, owner.Email)
	must("issue sign-in link", err)
	session, _, err := st.RedeemSignInLink(system, link.Value)
	must("redeem sign-in link", err)
	server := NewServer(st)
	server.Workspaces = st
	server.ConfigStore = st
	mail := &countingMailSender{}
	t.Cleanup(func() {
		if n := mail.sends.Load(); n != 0 {
			t.Errorf("a notification preference route sent mail: count=%d", n)
		}
	})
	return &notificationHarness{t: t, st: st, server: server, owner: owner, member: member, loner: loner,
		memberToken: token(member), lonerToken: token(loner), ownerSession: session.Value, ownerCtx: ownerCtx, mail: mail}
}

type notificationRequest struct {
	method, body, token, session, query string
	header                              map[string]string
}

func (h *notificationHarness) call(r notificationRequest) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(r.method, notificationPath+r.query, strings.NewReader(r.body))
	if r.token != "" {
		request.Header.Set("Authorization", "Bearer "+r.token)
	}
	if r.session != "" {
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: r.session})
	}
	request.Header.Set("Content-Type", "application/json")
	for key, value := range r.header {
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, request)
	return response
}

func (h *notificationHarness) get(token string) notificationPreferencesJSON {
	h.t.Helper()
	return h.decode("GET", h.call(notificationRequest{method: http.MethodGet, token: token}))
}

func (h *notificationHarness) put(token, ifMatch, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.call(notificationRequest{method: http.MethodPut, token: token, body: body, header: map[string]string{"If-Match": ifMatch}})
}

func (h *notificationHarness) decode(label string, response *httptest.ResponseRecorder) notificationPreferencesJSON {
	h.t.Helper()
	if response.Code != http.StatusOK {
		h.t.Fatalf("%s: status=%d, want 200", label, response.Code)
	}
	var body notificationPreferencesJSON
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		h.t.Fatalf("%s: the response is not the preference JSON", label)
	}
	if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("ETag") != `"`+notificationVersionText(body.Version)+`"` {
		h.t.Fatalf("%s: no-store=%t etag matches version=%t", label, response.Header().Get("Cache-Control") == "no-store", response.Header().Get("ETag") == `"`+notificationVersionText(body.Version)+`"`)
	}
	return body
}

// storedVersion reads the stored version directly, so a test can prove a
// refused request wrote nothing.
func (h *notificationHarness) storedVersion(userID string) int64 {
	h.t.Helper()
	prefs, err := h.st.GetNotificationPreferences(h.t.Context(), userID)
	if err != nil {
		h.t.Fatal("read the stored set failed")
	}
	return prefs.Version
}

func notificationVersionText(v int64) string { return strconv.FormatInt(v, 10) }

func notificationBody(overrides string) string {
	return `{"categories":{"approvals":"digest","failures":"immediate","proposals":"off","feedback":"off","completions":"immediate","forum":"off"},` +
		`"default_task_scope":"subscribed","digest":{"cadence":"hourly","utc_hour":17},"workspace_task_scopes":` + overrides + `}`
}

var (
	operatorDefaults   = notificationCategoriesJSON{Approvals: "immediate", Failures: "immediate", Proposals: "digest", Feedback: "digest", Completions: "off", Forum: "digest"}
	maintainerDefaults = notificationCategoriesJSON{Approvals: "immediate", Failures: "immediate", Proposals: "off", Feedback: "digest", Completions: "off", Forum: "digest"}
	// viewerDefaults holds only the forum default of view_workspace
	// (component-operator-notifications v5 invariant 4; DEC-171(2)).
	viewerDefaults  = notificationCategoriesJSON{Approvals: "off", Failures: "off", Proposals: "off", Feedback: "off", Completions: "off", Forum: "digest"}
	allOff          = notificationCategoriesJSON{Approvals: "off", Failures: "off", Proposals: "off", Feedback: "off", Completions: "off", Forum: "off"}
	savedCategories = notificationCategoriesJSON{Approvals: "digest", Failures: "immediate", Proposals: "off", Feedback: "off", Completions: "immediate", Forum: "off"}
)

// TestNotificationRESTUnsavedDefaults covers AC-1.2 and the Public surfaces
// before the first save: version 0, role defaults per workspace, global
// defaults over every workspace, and all off with no membership.
func TestNotificationRESTUnsavedDefaults(t *testing.T) {
	h := newNotificationHarness(t)
	raw := h.call(notificationRequest{method: http.MethodGet, token: notificationOwnerToken})
	var shape map[string]any
	err := json.Unmarshal(raw.Body.Bytes(), &shape)
	updatedAt, hasUpdatedAt := shape["updated_at"]
	if err != nil || !hasUpdatedAt || updatedAt != nil || shape["saved"] != false {
		t.Fatalf("owner unsaved: updated_at present=%t null=%t saved false=%t", hasUpdatedAt, updatedAt == nil, shape["saved"] == false)
	}
	if scopes, ok := shape["workspace_task_scopes"].(map[string]any); !ok || len(scopes) != 0 {
		t.Fatal("owner unsaved: workspace_task_scopes must be an empty object")
	}
	owner := h.decode("owner unsaved", raw)
	if owner.Version != 0 || owner.Saved || owner.MailConfigured || owner.Categories != operatorDefaults || owner.DefaultTaskScope != "subscribed" ||
		owner.Digest != (notificationDigestJSON{Cadence: "daily", UTCHour: 9}) || len(owner.Workspaces) != 2 {
		t.Fatalf("owner unsaved: version=%d defaults=%t workspaces=%d", owner.Version, owner.Categories == operatorDefaults, len(owner.Workspaces))
	}
	for _, workspace := range owner.Workspaces {
		if workspace.Role != "operator" || workspace.EffectiveCategories != operatorDefaults || workspace.Name == "" {
			t.Fatalf("owner unsaved: workspace operator=%t defaults=%t", workspace.Role == "operator", workspace.EffectiveCategories == operatorDefaults)
		}
	}

	// The member's global categories take each default that any workspace
	// grants. Each workspace keeps its own.
	member := h.get(h.memberToken)
	if member.Categories != maintainerDefaults || len(member.Workspaces) != 3 {
		t.Fatalf("member unsaved: global maintainer defaults=%t workspaces=%d", member.Categories == maintainerDefaults, len(member.Workspaces))
	}
	want := map[string]struct {
		role       string
		categories notificationCategoriesJSON
	}{"alpha": {"viewer", viewerDefaults}, "beta": {"maintainer", maintainerDefaults}, "gamma": {"viewer", viewerDefaults}}
	for _, workspace := range member.Workspaces {
		if expected, ok := want[workspace.ID]; !ok || workspace.Role != expected.role || workspace.EffectiveCategories != expected.categories {
			t.Fatalf("member unsaved: workspace known=%t role matches=%t categories match=%t", ok, workspace.Role == expected.role, workspace.EffectiveCategories == expected.categories)
		}
	}

	// No active membership: every category is off, forum included, and the
	// list is empty.
	raw = h.call(notificationRequest{method: http.MethodGet, token: h.lonerToken})
	if err := json.Unmarshal(raw.Body.Bytes(), &shape); err != nil {
		t.Fatal("loner unsaved: the response is not JSON")
	}
	if list, ok := shape["workspaces"].([]any); !ok || len(list) != 0 {
		t.Fatal("loner unsaved: workspaces must be an empty array")
	}
	if loner := h.decode("loner unsaved", raw); loner.Categories != allOff {
		t.Fatal("loner unsaved: categories must all be off")
	}
	if h.storedVersion(h.owner.ID) != 0 || h.storedVersion(h.member.ID) != 0 {
		t.Fatal("a read wrote a preference set")
	}
}

// TestNotificationRESTMailConfigured covers AC-2.4: the flag follows the
// process's mail sender, and preferences stay readable and editable with
// mail off and on. The fake sender sends nothing.
func TestNotificationRESTMailConfigured(t *testing.T) {
	h := newNotificationHarness(t)
	if h.get(notificationOwnerToken).MailConfigured {
		t.Fatal("mail off: mail_configured=true")
	}
	if saved := h.decode("save with mail off", h.put(notificationOwnerToken, "0", notificationBody(`{}`))); saved.MailConfigured || saved.Version != 1 {
		t.Fatalf("save with mail off: mail_configured=%t version=%d", saved.MailConfigured, saved.Version)
	}
	h.server.MailSender = h.mail
	if !h.get(notificationOwnerToken).MailConfigured {
		t.Fatal("mail on: mail_configured=false")
	}
	if saved := h.decode("save with mail on", h.put(notificationOwnerToken, "1", notificationBody(`{}`))); !saved.MailConfigured || saved.Version != 2 {
		t.Fatalf("save with mail on: mail_configured=%t version=%d", saved.MailConfigured, saved.Version)
	}
}

// TestNotificationRESTReplacement covers AC-1.1 and AC-1.4: the first save
// at version 0, the saved set across workspaces, a stale write, and a second
// save that clears every override.
func TestNotificationRESTReplacement(t *testing.T) {
	h := newNotificationHarness(t)
	saved := h.decode("first save", h.put(notificationOwnerToken, "0", notificationBody(`{"alpha":"all"}`)))
	if saved.Version != 1 || !saved.Saved || saved.UpdatedAt == nil || saved.Categories != savedCategories || saved.DefaultTaskScope != "subscribed" ||
		saved.Digest != (notificationDigestJSON{Cadence: "hourly", UTCHour: 17}) || saved.WorkspaceTaskScopes["alpha"] != "all" || len(saved.WorkspaceTaskScopes) != 1 {
		t.Fatalf("first save: version=%d saved=%t categories match=%t", saved.Version, saved.Saved, saved.Categories == savedCategories)
	}
	at, err := time.Parse(time.RFC3339Nano, *saved.UpdatedAt)
	if err != nil || !strings.HasSuffix(*saved.UpdatedAt, "Z") || at.IsZero() {
		t.Fatal("first save: updated_at must be an RFC 3339 UTC time")
	}
	for _, workspace := range saved.Workspaces {
		if workspace.EffectiveCategories != savedCategories {
			t.Fatal("first save: a workspace does not use the saved categories")
		}
	}
	if read := h.get(notificationOwnerToken); read.Version != 1 || read.UpdatedAt == nil || *read.UpdatedAt != *saved.UpdatedAt || read.Categories != savedCategories {
		t.Fatalf("read after first save: version=%d same time=%t", read.Version, read.UpdatedAt != nil && *read.UpdatedAt == *saved.UpdatedAt)
	}

	stale := h.put(notificationOwnerToken, "0", notificationBody(`{}`))
	requireNotificationError(t, "stale save", stale, http.StatusPreconditionFailed, "version_conflict")
	if h.storedVersion(h.owner.ID) != 1 {
		t.Fatal("a stale save wrote")
	}

	cleared := h.decode("second save", h.put(notificationOwnerToken, "1", notificationBody(`{}`)))
	if cleared.Version != 2 || cleared.WorkspaceTaskScopes == nil || len(cleared.WorkspaceTaskScopes) != 0 {
		t.Fatalf("second save: version=%d overrides=%d", cleared.Version, len(cleared.WorkspaceTaskScopes))
	}
}

// requireNotificationError checks a refusal's status and JSON shape: 422
// carries fields and no top-level message, and every other refusal carries
// a message.
func requireNotificationError(t *testing.T, label string, response *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var body map[string]any
	if response.Code != status || json.Unmarshal(response.Body.Bytes(), &body) != nil || body["error"] != code {
		t.Fatalf("%s: status=%d want %d, code matches=%t", label, response.Code, status, body["error"] == code)
	}
	_, hasMessage := body["message"].(string)
	fields, hasFields := body["fields"].([]any)
	if status == http.StatusUnprocessableEntity {
		if hasMessage || !hasFields || len(fields) != 1 {
			t.Fatalf("%s: 422 has message=%t fields=%d", label, hasMessage, len(fields))
		}
		field, _ := fields[0].(map[string]any)
		if _, ok := field["field"].(string); !ok {
			t.Fatalf("%s: 422 field entry has no field name", label)
		}
		if message, ok := field["message"].(string); !ok || message == "" {
			t.Fatalf("%s: 422 field entry has no message", label)
		}
	} else if !hasMessage || hasFields {
		t.Fatalf("%s: has message=%t has fields=%t", label, hasMessage, hasFields)
	}
	return body
}

func refusedField(body map[string]any) string {
	field, _ := body["fields"].([]any)[0].(map[string]any)
	name, _ := field["field"].(string)
	return name
}

// paddedBody returns a valid body padded with spaces to exactly size bytes.
func paddedBody(size int) string {
	body := notificationBody(`{}`)
	return body[:len(body)-1] + strings.Repeat(" ", size-len(body)) + "}"
}

// TestNotificationRESTPreconditionsAndBodies covers AC-1.3, AC-1.4, and the
// stage preference request rules in one table: If-Match forms, the 64 KiB
// bound, missing fields, malformed JSON, and trailing data. Each refusal
// writes nothing.
func TestNotificationRESTPreconditionsAndBodies(t *testing.T) {
	h := newNotificationHarness(t)
	valid := notificationBody(`{}`)
	cases := []struct {
		label, ifMatch, body string
		omitIfMatch          bool
		status               int
		code, field          string
		version              int64
	}{
		{label: "missing If-Match", omitIfMatch: true, body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "blank If-Match", ifMatch: " ", body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "text If-Match", ifMatch: "latest", body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "negative If-Match", ifMatch: "-1", body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "fractional If-Match", ifMatch: "0.5", body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "unmatched opening quote", ifMatch: `"0`, body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "unmatched closing quote", ifMatch: `0"`, body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "weak unmatched quote", ifMatch: `W/"0`, body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "doubled quotes", ifMatch: `""0""`, body: valid, status: http.StatusPreconditionRequired, code: "if_match_required"},
		{label: "bare version 0", ifMatch: "0", body: valid, status: http.StatusOK, version: 1},
		{label: "quoted version 1", ifMatch: `"1"`, body: valid, status: http.StatusOK, version: 2},
		{label: "weak version 2", ifMatch: `W/"2"`, body: valid, status: http.StatusOK, version: 3},
		{label: "stale version", ifMatch: "1", body: valid, status: http.StatusPreconditionFailed, code: "version_conflict"},
		{label: "future version", ifMatch: "9", body: valid, status: http.StatusPreconditionFailed, code: "version_conflict"},
		{label: "body at 64 KiB", ifMatch: "3", body: paddedBody(64 << 10), status: http.StatusOK, version: 4},
		{label: "body over 64 KiB", ifMatch: "4", body: paddedBody(64<<10 + 1), status: http.StatusRequestEntityTooLarge, code: "body_too_large"},
		{label: "missing categories", ifMatch: "4", body: `{"default_task_scope":"all","digest":{"cadence":"daily","utc_hour":9},"workspace_task_scopes":{}}`, status: http.StatusUnprocessableEntity, code: "validation_failed", field: "categories"},
		{label: "missing digest hour", ifMatch: "4", body: strings.Replace(valid, `,"utc_hour":17`, ``, 1), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "digest.utc_hour"},
		{label: "hour out of range", ifMatch: "4", body: strings.Replace(valid, `"utc_hour":17`, `"utc_hour":24`, 1), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "digest.utc_hour"},
		{label: "unknown mode", ifMatch: "4", body: strings.Replace(valid, `"approvals":"digest"`, `"approvals":"weekly"`, 1), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "categories.approvals"},
		{label: "malformed JSON", ifMatch: "4", body: `{"categories":`, status: http.StatusUnprocessableEntity, code: "validation_failed", field: "body"},
		{label: "empty body", ifMatch: "4", body: ``, status: http.StatusUnprocessableEntity, code: "validation_failed", field: "body"},
		{label: "trailing data", ifMatch: "4", body: valid + ` {}`, status: http.StatusUnprocessableEntity, code: "validation_failed", field: "body"},
		{label: "repeated key", ifMatch: "4", body: strings.Replace(valid, `"default_task_scope":"subscribed"`, `"default_task_scope":"all","default_task_scope":"subscribed"`, 1), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "default_task_scope"},
		// The retired scope is refused with no write (AC-1.1, AC-1.3;
		// DEC-163(2)).
		{label: "retired default scope", ifMatch: "4", body: strings.Replace(valid, `"default_task_scope":"subscribed"`, `"default_task_scope":"assigned_to_me"`, 1), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "default_task_scope"},
		{label: "retired override scope", ifMatch: "4", body: notificationBody(`{"alpha":"assigned_to_me"}`), status: http.StatusUnprocessableEntity, code: "validation_failed", field: "workspace_task_scopes.alpha"},
	}
	for _, c := range cases {
		header := map[string]string{"If-Match": c.ifMatch}
		if c.omitIfMatch {
			header = nil
		}
		before := h.storedVersion(h.owner.ID)
		response := h.call(notificationRequest{method: http.MethodPut, token: notificationOwnerToken, body: c.body, header: header})
		if c.status == http.StatusOK {
			if got := h.decode(c.label, response); got.Version != c.version {
				t.Fatalf("%s: version=%d want %d", c.label, got.Version, c.version)
			}
			continue
		}
		body := requireNotificationError(t, c.label, response, c.status, c.code)
		if c.field != "" && refusedField(body) != c.field {
			t.Fatalf("%s: the refusal names another field", c.label)
		}
		if after := h.storedVersion(h.owner.ID); after != before {
			t.Fatalf("%s: a refused request wrote (version %d then %d)", c.label, before, after)
		}
	}
}

// TestNotificationRESTWorkspaceAccess covers AC-1.3 and invariant 2 for
// overrides, and invariant 4 for role changes and removal.
func TestNotificationRESTWorkspaceAccess(t *testing.T) {
	h := newNotificationHarness(t)
	for _, c := range []struct{ label, workspace string }{{"a workspace the owner is not bound to", "gamma"}, {"a workspace that does not exist", "nowhere"}} {
		response := h.put(notificationOwnerToken, "0", notificationBody(`{"alpha":"all","`+c.workspace+`":"subscribed"}`))
		body := requireNotificationError(t, c.label, response, http.StatusUnprocessableEntity, "validation_failed")
		if refusedField(body) != "workspace_task_scopes."+c.workspace {
			t.Fatalf("%s: the refusal names another field", c.label)
		}
	}
	if h.storedVersion(h.owner.ID) != 0 {
		t.Fatal("a refused override wrote")
	}
	if saved := h.decode("member override", h.put(h.memberToken, "0", notificationBody(`{"gamma":"subscribed"}`))); saved.WorkspaceTaskScopes["gamma"] != "subscribed" {
		t.Fatal("member override: gamma override not saved")
	}

	// A role change moves the unsaved defaults. The member saved a set
	// above, so the change is read on a person with none.
	lonerBefore := h.get(h.lonerToken)
	if len(lonerBefore.Workspaces) != 0 {
		t.Fatal("loner before a grant: a workspace is listed")
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerCtx, h.loner.Email, "alpha", core.WorkspaceRoleViewer); err != nil {
		t.Fatal("grant the loner viewer failed")
	}
	if viewer := h.get(h.lonerToken); len(viewer.Workspaces) != 1 || viewer.Workspaces[0].Role != "viewer" || viewer.Workspaces[0].EffectiveCategories != viewerDefaults || viewer.Categories != viewerDefaults {
		t.Fatalf("loner as viewer: workspaces=%d viewer defaults=%t", len(viewer.Workspaces), viewer.Categories == viewerDefaults)
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerCtx, h.loner.Email, "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal("change the loner's alpha role failed")
	}
	if operator := h.get(h.lonerToken); len(operator.Workspaces) != 1 || operator.Workspaces[0].Role != "operator" || operator.Workspaces[0].EffectiveCategories != operatorDefaults || operator.Categories != operatorDefaults {
		t.Fatalf("loner as operator: workspaces=%d operator defaults=%t", len(operator.Workspaces), operator.Categories == operatorDefaults)
	}

	// A removed member loses the workspace from the view and from overrides.
	if err := h.st.RevokeWorkspaceRole(h.ownerCtx, h.member.ID, "beta"); err != nil {
		t.Fatal("remove the member from beta failed")
	}
	member := h.get(h.memberToken)
	for _, workspace := range member.Workspaces {
		if workspace.ID == "beta" {
			t.Fatal("member after removal: beta is still listed")
		}
	}
	if len(member.Workspaces) != 2 {
		t.Fatalf("member after removal: workspaces=%d", len(member.Workspaces))
	}
	body := requireNotificationError(t, "override of a removed workspace", h.put(h.memberToken, "1", notificationBody(`{"beta":"all"}`)), http.StatusUnprocessableEntity, "validation_failed")
	if refusedField(body) != "workspace_task_scopes.beta" || h.storedVersion(h.member.ID) != 1 {
		t.Fatal("override of a removed workspace: wrong field or a write")
	}
}

// lateMemberships changes what the person's workspace list shows during a
// save. With onFirstList set, it runs that function right after the first
// list read, so the person joins a workspace between the projection read
// and the direct check of an override. With hidden set, every list read
// leaves that workspace out while the direct check still grants it.
type lateMemberships struct {
	store.MembershipStore
	lists       *atomic.Int64
	onFirstList func()
	hidden      string
}

func (m lateMemberships) ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error) {
	listed, err := m.MembershipStore.ListWorkspacesForUser(ctx, userID)
	if m.lists.Add(1) == 1 && m.onFirstList != nil {
		m.onFirstList()
	}
	if err != nil {
		return nil, err
	}
	shown := make([]core.Workspace, 0, len(listed))
	for _, workspace := range listed {
		if workspace.ID != m.hidden {
			shown = append(shown, workspace)
		}
	}
	return shown, nil
}

// TestNotificationRESTReplyKeepsDirectlyCheckedOverride covers the PUT reply
// for an override that passes only through the direct workspace check
// (component-operator-notifications Public surfaces and invariant 2). The
// reply holds the saved override and an entry for its workspace with the
// workspace's ID, name, role, and effective categories, also when every
// list read leaves the workspace out. A replacement made from the reply's
// editable fields with its version keeps both. The membership reads stay
// before the write. The test prints only labels, counts, and true/false
// values.
func TestNotificationRESTReplyKeepsDirectlyCheckedOverride(t *testing.T) {
	for _, c := range []struct {
		label      string
		joinOnList bool
	}{
		{label: "joined after the projection read", joinOnList: true},
		{label: "left out of every list read", joinOnList: false},
	} {
		h := newNotificationHarness(t)
		grantGamma := func() {
			if _, err := h.st.GrantWorkspaceRole(h.ownerCtx, h.owner.Email, "gamma", core.WorkspaceRoleMaintainer); err != nil {
				t.Fatalf("%s: grant the owner gamma failed", c.label)
			}
		}
		lists := &atomic.Int64{}
		late := lateMemberships{MembershipStore: h.server.Memberships, lists: lists}
		if c.joinOnList {
			late.onFirstList = grantGamma
		} else {
			grantGamma()
			late.hidden = "gamma"
		}
		h.server.Memberships = late
		record, err := h.st.GetWorkspace(t.Context(), "gamma")
		if err != nil || record.Name == "" {
			t.Fatalf("%s: read the gamma record failed=%t named=%t", c.label, err != nil, record.Name != "")
		}
		// gammaEntry finds gamma in a reply's workspaces and checks its ID,
		// name, role, and effective categories. The saved set's modes apply
		// in every workspace (Public surfaces), so they are savedCategories.
		gammaEntry := func(label string, reply notificationPreferencesJSON) {
			t.Helper()
			found := 0
			for _, workspace := range reply.Workspaces {
				if workspace.ID != "gamma" {
					continue
				}
				found++
				if workspace.Name != record.Name || workspace.Role != "maintainer" || workspace.EffectiveCategories != savedCategories {
					t.Fatalf("%s: gamma entry name=%t role=%t categories=%t", label, workspace.Name == record.Name, workspace.Role == "maintainer", workspace.EffectiveCategories == savedCategories)
				}
			}
			if found != 1 || len(reply.Workspaces) != 3 {
				t.Fatalf("%s: gamma entries=%d workspaces=%d", label, found, len(reply.Workspaces))
			}
		}

		saved := h.decode(c.label, h.put(notificationOwnerToken, "0", notificationBody(`{"alpha":"all","gamma":"subscribed"}`)))
		if saved.Version != 1 || saved.WorkspaceTaskScopes["gamma"] != "subscribed" || saved.WorkspaceTaskScopes["alpha"] != "all" || len(saved.WorkspaceTaskScopes) != 2 {
			t.Fatalf("%s: version=%d gamma override in reply=%t overrides=%d", c.label, saved.Version, saved.WorkspaceTaskScopes["gamma"] == "subscribed", len(saved.WorkspaceTaskScopes))
		}
		gammaEntry(c.label, saved)
		if lists.Load() != 1 || h.storedVersion(h.owner.ID) != 1 {
			t.Fatalf("%s: list reads=%d", c.label, lists.Load())
		}

		// The reply's editable fields, sent back whole with its version,
		// keep the override.
		editable, err := json.Marshal(map[string]any{
			"categories": saved.Categories, "default_task_scope": saved.DefaultTaskScope,
			"digest": saved.Digest, "workspace_task_scopes": saved.WorkspaceTaskScopes,
		})
		if err != nil {
			t.Fatalf("%s: encode the reply's editable fields failed", c.label)
		}
		again := h.decode(c.label+" sent back", h.put(notificationOwnerToken, notificationVersionText(saved.Version), string(editable)))
		stored, err := h.st.GetNotificationPreferences(t.Context(), h.owner.ID)
		if err != nil {
			t.Fatalf("%s: read the stored set failed", c.label)
		}
		if again.Version != 2 || again.WorkspaceTaskScopes["gamma"] != "subscribed" || stored.WorkspaceTaskScopes["gamma"] != "subscribed" || len(stored.WorkspaceTaskScopes) != 2 {
			t.Fatalf("%s sent back: version=%d gamma kept in reply=%t stored=%t", c.label, again.Version, again.WorkspaceTaskScopes["gamma"] == "subscribed", stored.WorkspaceTaskScopes["gamma"] == "subscribed")
		}
		gammaEntry(c.label+" sent back", again)
	}
}

// nulRefusingMemberships stands in for PostgreSQL, which cannot bind a
// workspace ID with a NUL character as text: such a lookup fails. It counts
// those lookups.
type nulRefusingMemberships struct {
	store.MembershipStore
	nulLookups *atomic.Int64
}

func (m nulRefusingMemberships) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	if strings.ContainsRune(workspaceID, 0) {
		m.nulLookups.Add(1)
		return nil, errors.New("invalid byte sequence for encoding UTF8: 0x00")
	}
	return m.MembershipStore.AuthorizeWorkspaceCapabilities(ctx, userID, workspaceID, capabilities)
}

// TestNotificationRESTNULOverrideKey covers AC-1.3 and invariant 2 for an
// override key with a JSON-escaped NUL character: no workspace has that ID,
// so the PUT answers the field-level 422 before any membership lookup and
// the saved set keeps its version.
func TestNotificationRESTNULOverrideKey(t *testing.T) {
	h := newNotificationHarness(t)
	if saved := h.decode("first save", h.put(notificationOwnerToken, "0", notificationBody(`{"alpha":"subscribed"}`))); saved.Version != 1 {
		t.Fatalf("first save: version=%d", saved.Version)
	}
	var nulLookups atomic.Int64
	h.server.Memberships = nulRefusingMemberships{MembershipStore: h.server.Memberships, nulLookups: &nulLookups}
	for _, key := range []string{`alpha\u0000`, `\u0000`, `al\u0000pha`} {
		response := h.put(notificationOwnerToken, "1", notificationBody(`{"alpha":"all","`+key+`":"subscribed"}`))
		body := requireNotificationError(t, "NUL override key", response, http.StatusUnprocessableEntity, "validation_failed")
		if field := refusedField(body); !strings.HasPrefix(field, "workspace_task_scopes.") || !strings.ContainsRune(field, 0) {
			t.Fatal("NUL override key: the refusal names another field")
		}
	}
	if n := nulLookups.Load(); n != 0 {
		t.Fatalf("NUL override key: membership lookups=%d want 0", n)
	}
	if got := h.storedVersion(h.owner.ID); got != 1 {
		t.Fatalf("NUL override key: stored version=%d want 1", got)
	}
	if view := h.get(notificationOwnerToken); view.Version != 1 || view.WorkspaceTaskScopes["alpha"] != "subscribed" || len(view.WorkspaceTaskScopes) != 1 {
		t.Fatalf("NUL override key: version=%d overrides=%d", view.Version, len(view.WorkspaceTaskScopes))
	}
}

// TestNotificationRESTCredentials covers invariant 1 and the self-service
// class: a session needs its mutation proof, a token needs none, no request
// value selects another person, and one person's save never reaches another.
func TestNotificationRESTCredentials(t *testing.T) {
	h := newNotificationHarness(t)
	body := notificationBody(`{}`)
	if response := h.call(notificationRequest{method: http.MethodGet}); response.Code != http.StatusUnauthorized {
		t.Fatalf("no credential: status=%d", response.Code)
	}
	if response := h.call(notificationRequest{method: http.MethodPut, body: body, header: map[string]string{"If-Match": "0"}}); response.Code != http.StatusUnauthorized {
		t.Fatalf("no credential PUT: status=%d", response.Code)
	}
	if response := h.call(notificationRequest{method: http.MethodPut, session: h.ownerSession, body: body, header: map[string]string{"If-Match": "0"}}); response.Code != http.StatusForbidden {
		t.Fatalf("session without proof: status=%d", response.Code)
	}
	if response := h.call(notificationRequest{method: http.MethodPut, session: h.ownerSession, body: body, header: map[string]string{"If-Match": "0", "X-Conveyor-CSRF": "1", "Origin": "https://attacker.example"}}); response.Code != http.StatusForbidden {
		t.Fatalf("session from a foreign origin: status=%d", response.Code)
	}
	if h.storedVersion(h.owner.ID) != 0 {
		t.Fatal("a refused session write wrote")
	}
	saved := h.decode("session save", h.call(notificationRequest{method: http.MethodPut, session: h.ownerSession, body: body, header: map[string]string{"If-Match": "0", "X-Conveyor-CSRF": "1", "Origin": notificationOrigin}}))
	if saved.Version != 1 {
		t.Fatalf("session save: version=%d", saved.Version)
	}
	if read := h.decode("session read", h.call(notificationRequest{method: http.MethodGet, session: h.ownerSession})); read.Version != 1 {
		t.Fatalf("session read: version=%d", read.Version)
	}

	// Query and header selectors change nothing: the member reads only the
	// member's own set.
	read := h.decode("member read with selectors", h.call(notificationRequest{method: http.MethodGet, token: h.memberToken, query: "?user_id=" + h.owner.ID + "&workspace_id=alpha", header: map[string]string{"X-Workspace-ID": "alpha"}}))
	if read.Version != 0 || read.Saved {
		t.Fatal("member read with selectors: the owner's set leaked")
	}
	refused := requireNotificationError(t, "body user selector", h.put(h.memberToken, "0", strings.Replace(body, `{"categories"`, `{"user_id":"`+h.owner.ID+`","categories"`, 1)), http.StatusUnprocessableEntity, "validation_failed")
	if refusedField(refused) != "user_id" {
		t.Fatal("body user selector: the refusal names another field")
	}
	memberSaved := h.decode("member save", h.put(h.memberToken, "0", strings.Replace(body, `"utc_hour":17`, `"utc_hour":3`, 1)))
	if memberSaved.Version != 1 || memberSaved.Digest.UTCHour != 3 {
		t.Fatal("member save: version or hour differs")
	}
	if owner := h.get(notificationOwnerToken); owner.Version != 1 || owner.Digest.UTCHour != 17 {
		t.Fatal("the member's save reached the owner")
	}
}

// failingNotifications fails every store call with a text that must never
// reach a response.
type failingNotifications struct{ store.NotificationStore }

func (failingNotifications) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, errors.New("pq: connection refused to secret-host")
}

func (failingNotifications) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, errors.New("pq: connection refused to secret-host")
}

func (failingNotifications) GetTaskSubscription(context.Context, string, string, string) (store.TaskSubscription, bool, error) {
	return store.TaskSubscription{}, false, errors.New("pq: connection refused to secret-host")
}

func (failingNotifications) SetTaskSubscription(context.Context, string, string, string, string, time.Time) (store.TaskSubscription, error) {
	return store.TaskSubscription{}, errors.New("pq: connection refused to secret-host")
}

// failingMemberships fails the membership list, which must be a 500, never a
// refusal.
type failingMemberships struct{ store.MembershipStore }

func (failingMemberships) ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error) {
	return nil, errors.New("pq: connection refused to secret-host")
}

type failingWorkspaces struct{ store.WorkspaceControlStore }

func (failingWorkspaces) GetWorkspace(context.Context, string) (core.Workspace, error) {
	return core.Workspace{}, errors.New("pq: connection refused to secret-host")
}

// TestNotificationRESTStoreFailures covers DEC-105(1): a store or membership
// failure answers a generic 500 with no cause, a failed membership read
// writes nothing, and a server without the store answers 404.
func TestNotificationRESTStoreFailures(t *testing.T) {
	h := newNotificationHarness(t)
	generic := func(label string, response *httptest.ResponseRecorder) {
		t.Helper()
		// The body is exactly the generic message of component-http-api
		// invariant 16, so an empty 500 from a recovered panic fails.
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
			t.Fatalf("%s: status=%d generic body=%t", label, response.Code, response.Body.String() == "internal server error\n")
		}
	}
	backend := h.server.Notifications
	h.server.Notifications = failingNotifications{backend}
	generic("store GET", h.call(notificationRequest{method: http.MethodGet, token: notificationOwnerToken}))
	generic("store PUT", h.put(notificationOwnerToken, "0", notificationBody(`{}`)))
	h.server.Notifications = backend

	memberships := h.server.Memberships
	h.server.Memberships = failingMemberships{memberships}
	generic("membership GET", h.call(notificationRequest{method: http.MethodGet, token: notificationOwnerToken}))
	generic("membership PUT", h.put(notificationOwnerToken, "0", notificationBody(`{"alpha":"all"}`)))
	if h.storedVersion(h.owner.ID) != 0 {
		t.Fatal("a failed membership read was followed by a write")
	}
	h.server.Memberships = memberships

	// A failed workspace record read for a directly checked override is a
	// generic 500 with no write.
	if _, err := h.st.GrantWorkspaceRole(h.ownerCtx, h.owner.Email, "gamma", core.WorkspaceRoleViewer); err != nil {
		t.Fatal("grant the owner gamma failed")
	}
	workspaces := h.server.Workspaces
	h.server.Memberships = lateMemberships{MembershipStore: memberships, lists: &atomic.Int64{}, hidden: "gamma"}
	h.server.Workspaces = failingWorkspaces{workspaces}
	generic("workspace record PUT", h.put(notificationOwnerToken, "0", notificationBody(`{"gamma":"all"}`)))
	if h.storedVersion(h.owner.ID) != 0 {
		t.Fatal("a failed workspace record read was followed by a write")
	}
	h.server.Memberships, h.server.Workspaces = memberships, workspaces

	h.server.Notifications = nil
	if response := h.call(notificationRequest{method: http.MethodGet, token: notificationOwnerToken}); response.Code != http.StatusNotFound {
		t.Fatalf("no notification store: status=%d", response.Code)
	}
}

// The failing stores' errors name their cause with these texts. A log line
// must keep them after redaction, because they tell one cause from another.
const (
	notificationReadCause       = "read notification preferences: lock wait timed out on the preference row"
	notificationReplaceCause    = "replace notification preferences: connection reset during commit"
	notificationCredentialCause = "verify credential: session store unavailable"
)

// failingStoreCredentialBody is the body of failingStoreCredential, the
// part after its ghp_ prefix. A test checks it as well as the whole value,
// so a redaction that left part of the credential would fail.
var failingStoreCredentialBody = strings.TrimPrefix(failingStoreCredential, "ghp_")

// notificationRedactedAddress is the database address of the failing stores'
// errors as the shared redaction prints it: failingStoreCredential matches a
// credential pattern, so it becomes the pattern mark.
const notificationRedactedAddress = "postgres://conveyor:[REDACTED:pattern]@db.internal"

// leakingNotifications fails every store call with an error that holds, beside
// the text that names its cause:
//   - a credential, failingStoreCredential, inside a database address, the
//     same credential that the store failure tests of every other route use.
//     The shared redaction removes it, so no line may hold it or its body;
//   - the values the call received: the caller's user ID and, for a
//     replacement, each workspace that an override names. The shared
//     redaction does not remove these, so the cause shows them, as on every
//     other route (operator decision, 2026-12-08).
//
// The error wraps store.ErrBackendOperation, as a durable backend's error
// does, so it is a store error and not a raw driver error.
type leakingNotifications struct{ store.NotificationStore }

const notificationLogMarker = "notification-log-marker-4b7e"

func (leakingNotifications) GetNotificationPreferences(_ context.Context, userID string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, fmt.Errorf("%s for user %s at postgres://conveyor:%s@db.internal: %w", notificationReadCause, userID, failingStoreCredential, store.ErrBackendOperation)
}

func (leakingNotifications) PutNotificationPreferences(_ context.Context, userID string, _ int64, prefs store.NotificationPreferences) (store.NotificationPreferences, error) {
	workspaces := make([]string, 0, len(prefs.WorkspaceTaskScopes))
	for workspaceID := range prefs.WorkspaceTaskScopes {
		workspaces = append(workspaces, workspaceID)
	}
	sort.Strings(workspaces)
	return store.NotificationPreferences{}, fmt.Errorf("%s for user %s, workspaces %s, at postgres://conveyor:%s@db.internal: %w", notificationReplaceCause, userID, strings.Join(workspaces, ","), failingStoreCredential, store.ErrBackendOperation)
}

// notificationFailureLines returns the notification preference lines of a
// standard logger capture.
func notificationFailureLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "httpapi: notification preferences:") {
			lines = append(lines, line)
		}
	}
	return lines
}

// notificationLoggedCause returns the unquoted cause field of a line and
// whether the line has one.
func notificationLoggedCause(line string) (string, bool) {
	_, after, found := strings.Cut(line, " cause=")
	if !found {
		return "", false
	}
	cause, err := strconv.Unquote(after)
	return cause, err == nil
}

// notificationCaptureLog sends the standard logger to a buffer for the test
// and returns a function that takes the notification preference lines
// written since the last call.
func notificationCaptureLog(t *testing.T) func() []string {
	t.Helper()
	var captured strings.Builder
	var mu sync.Mutex
	previous := log.Writer()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return captured.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(previous) })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		lines := notificationFailureLines(captured.String())
		captured.Reset()
		return lines
	}
}

// TestNotificationRESTFailureLogRedactsCause covers component-http-api
// invariant 16 and DEC-105(1) on both routes and on their credential check.
// A failed request answers the generic 500 and logs one line with a fixed
// action, outcome, and class, the request ID that this server made, and the
// cause, redacted by the shared redactedErrorLogText as on every other
// route. Each logged cause is checked exactly:
//   - the text that names the cause stays, so two causes of one class log
//     two different causes;
//   - failingStoreCredential, a credential, is replaced by the pattern mark,
//     and neither it nor its body is anywhere in the line;
//   - the caller's user ID and the workspaces the request named, which the
//     store error repeats, stay in the cause, as on every other route
//     (operator decision, 2026-12-08);
//   - the caller's own request ID is not in the line (rounds 2 and 7).
//
// The test prints only labels and true/false values, never the capture.
func TestNotificationRESTFailureLogRedactsCause(t *testing.T) {
	h := newNotificationHarness(t)
	notifications := h.server.Notifications
	lines := notificationCaptureLog(t)

	callerID := "caller-" + notificationLogMarker
	cases := []struct {
		label, method, body, requestID, action, outcome, cause string
		fake, answer                                           string
	}{
		{label: "read with a server request ID", method: http.MethodGet, action: "read", outcome: "store_failure", fake: "store", answer: "internal server error\n",
			cause: fmt.Sprintf("%s for user %s at %s: database operation failed", notificationReadCause, h.owner.ID, notificationRedactedAddress)},
		{label: "read with a caller request ID", method: http.MethodGet, requestID: callerID, action: "read", outcome: "store_failure", fake: "store", answer: "internal server error\n",
			cause: fmt.Sprintf("%s for user %s at %s: database operation failed", notificationReadCause, h.owner.ID, notificationRedactedAddress)},
		{label: "replace with a caller request ID", method: http.MethodPut, body: notificationBody(`{"alpha":"all","beta":"subscribed"}`), requestID: callerID,
			action: "replace", outcome: "store_failure", fake: "store", answer: "internal server error\n",
			cause: fmt.Sprintf("%s for user %s, workspaces alpha,beta, at %s: database operation failed", notificationReplaceCause, h.owner.ID, notificationRedactedAddress)},
		{label: "credential check with a caller request ID", method: http.MethodGet, requestID: callerID, action: "authenticate", outcome: "credential_verification_failed", fake: "credentials",
			answer: "credential verification failed\n", cause: fmt.Sprintf("%s at %s: database operation failed", notificationCredentialCause, notificationRedactedAddress)},
	}
	causes := map[string]bool{}
	for _, c := range cases {
		h.server.Notifications = notifications
		credentials := h.server.Credentials
		if c.fake == "store" {
			h.server.Notifications = leakingNotifications{notifications}
		} else {
			h.server.Credentials = leakingCredentials{}
		}
		lines()
		header := map[string]string{"If-Match": "0"}
		if c.requestID != "" {
			header[middleware.RequestIDHeader] = c.requestID
		}
		response := h.call(notificationRequest{method: c.method, token: notificationOwnerToken, body: c.body, header: header})
		h.server.Credentials = credentials
		// The answer is the route's generic 500: the store failure body, or
		// the existing credential check's body.
		if response.Code != http.StatusInternalServerError || response.Body.String() != c.answer {
			t.Fatalf("%s: status=%d generic body=%t", c.label, response.Code, response.Body.String() == c.answer)
		}
		logged := lines()
		if len(logged) != 1 {
			t.Fatalf("%s: failure lines=%d, want 1", c.label, len(logged))
		}
		line := logged[0]
		fixed := strings.HasPrefix(line[strings.Index(line, "httpapi:"):], "httpapi: notification preferences: action="+c.action+" outcome="+c.outcome+" request_id=") &&
			strings.Contains(line, " failure=backend_operation cause=")
		_, after, _ := strings.Cut(line, "request_id=")
		requestID, _, _ := strings.Cut(after, " ")
		// Every case logs an ID this server made; a request that sent its
		// own X-Request-Id gets a new one, never the caller's value.
		serverID := notificationServerRequestID.MatchString(requestID)
		if !fixed || !serverID || requestID == c.requestID || strings.Contains(line, callerID) {
			t.Fatalf("%s: fixed fields=%t server ID=%t caller value=%t", c.label, fixed, serverID, requestID == c.requestID || strings.Contains(line, callerID))
		}
		cause, ok := notificationLoggedCause(line)
		credential := strings.Contains(line, failingStoreCredential) || strings.Contains(line, failingStoreCredentialBody)
		if !ok || cause != c.cause || credential {
			t.Fatalf("%s: cause is the expected redacted cause=%t credential or its body in the line=%t", c.label, ok && cause == c.cause, credential)
		}
		causes[cause] = true
	}
	if len(causes) != 3 {
		t.Fatalf("causes of one class: distinct logged causes=%d want 3", len(causes))
	}
}

// erroringMemberships fails the workspace list read with err, so a PUT
// reaches its store failure line before any override is checked.
type erroringMemberships struct {
	store.MembershipStore
	err error
}

func (m erroringMemberships) ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error) {
	return nil, m.err
}

// TestNotificationRESTCauseIgnoresRequestText covers the ninth review's two
// cases on the replace route. The cause is the shared redaction of the
// store error alone, so text in the request cannot change it:
//   - an override key equal to the whole safe cause leaves the cause as it is;
//   - override keys that overlap failingStoreCredential, its prefix and its
//     tail, leave the credential redacted, with neither the credential nor
//     its body in the line.
//
// The answer stays the generic 500 with no write. The test prints only
// labels and true/false values.
func TestNotificationRESTCauseIgnoresRequestText(t *testing.T) {
	h := newNotificationHarness(t)
	memberships := h.server.Memberships
	lines := notificationCaptureLog(t)
	for _, c := range []struct {
		label, overrides, cause string
		err                     error
	}{
		{"override key equal to the whole cause", `{"PostgreSQL database operation failed":"all"}`, "PostgreSQL database operation failed",
			fmt.Errorf("PostgreSQL %w", store.ErrBackendOperation)},
		{"override keys overlapping a credential", `{"ghp_abcdefghijklmn":"all","0123456789":"all"}`, "list memberships at " + notificationRedactedAddress + ": PostgreSQL database operation failed",
			fmt.Errorf("list memberships at postgres://conveyor:%s@db.internal: PostgreSQL %w", failingStoreCredential, store.ErrBackendOperation)},
	} {
		h.server.Memberships = erroringMemberships{MembershipStore: memberships, err: c.err}
		lines()
		response := h.put(notificationOwnerToken, "0", notificationBody(c.overrides))
		h.server.Memberships = memberships
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" || h.storedVersion(h.owner.ID) != 0 {
			t.Fatalf("%s: status=%d generic body=%t no write=%t", c.label, response.Code, response.Body.String() == "internal server error\n", h.storedVersion(h.owner.ID) == 0)
		}
		logged := lines()
		if len(logged) != 1 {
			t.Fatalf("%s: failure lines=%d, want 1", c.label, len(logged))
		}
		cause, ok := notificationLoggedCause(logged[0])
		credential := strings.Contains(logged[0], failingStoreCredential) || strings.Contains(logged[0], failingStoreCredentialBody)
		fixed := strings.Contains(logged[0], "action=replace outcome=store_failure request_id=") && strings.Contains(logged[0], " failure=backend_operation cause=")
		if !fixed || !ok || cause != c.cause || credential {
			t.Fatalf("%s: fixed fields=%t cause kept exactly=%t credential or its body in the line=%t", c.label, fixed, ok && cause == c.cause, credential)
		}
	}
}

// notificationServerIDPattern matches a request ID in the form this server
// makes: the host name, a slash, ten random characters, a dash, and a
// counter.
const notificationServerIDPattern = `[A-Za-z0-9._-]{1,253}/[A-Za-z0-9]{10}-[0-9]{6,20}`

// TestNotificationRESTRequestIDsCorrelate covers component-http-api
// invariant 16 and DEC-105(1) for two failed requests that each send their
// own X-Request-Id. Each request gets its own ID that this server made. The
// access line and the failure line of one request carry the same ID, the
// two requests carry different IDs, and neither caller value is logged. The
// response stays the generic 500. The test prints only labels and
// true/false values.
func TestNotificationRESTRequestIDsCorrelate(t *testing.T) {
	var access, failures bytes.Buffer
	var mu sync.Mutex
	writer := func(buffer *bytes.Buffer) io.Writer {
		return writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buffer.Write(p)
		})
	}
	original := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(writer(&access), "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = original })
	previous := log.Writer()
	log.SetOutput(writer(&failures))
	t.Cleanup(func() { log.SetOutput(previous) })

	h := newNotificationHarness(t)
	h.server.Notifications = leakingNotifications{h.server.Notifications}
	accessID := regexp.MustCompile(`^\[(` + notificationServerIDPattern + `)\] "`)
	failureID := regexp.MustCompile(`outcome=store_failure request_id=(` + notificationServerIDPattern + `) failure=backend_operation cause=`)
	ids := make([]string, 0, 2)
	for _, c := range []struct{ label, method, callerID string }{
		{"first failed read", http.MethodGet, "rid-first-" + notificationLogMarker},
		{"second failed replace", http.MethodPut, "rid-second-" + notificationLogMarker},
	} {
		mu.Lock()
		access.Reset()
		failures.Reset()
		mu.Unlock()
		response := h.call(notificationRequest{method: c.method, token: notificationOwnerToken, body: notificationBody(`{}`),
			header: map[string]string{"If-Match": "0", middleware.RequestIDHeader: c.callerID}})
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
			t.Fatalf("%s: status=%d generic body=%t", c.label, response.Code, response.Body.String() == "internal server error\n")
		}
		mu.Lock()
		accessText, failureText := access.String(), failures.String()
		mu.Unlock()
		inAccess := accessID.FindStringSubmatch(strings.TrimSpace(accessText))
		inFailure := failureID.FindAllStringSubmatch(failureText, -1)
		if inAccess == nil || len(inFailure) != 1 || inAccess[1] != inFailure[0][1] {
			t.Fatalf("%s: access ID found=%t failure lines=%d same ID=%t", c.label, inAccess != nil, len(inFailure), inAccess != nil && len(inFailure) == 1 && inAccess[1] == inFailure[0][1])
		}
		if strings.Contains(accessText, c.callerID) || strings.Contains(failureText, c.callerID) || strings.Contains(accessText+failureText, notificationLogMarker) {
			t.Fatalf("%s: caller value in access=%t in failure=%t", c.label, strings.Contains(accessText, c.callerID), strings.Contains(failureText, c.callerID))
		}
		ids = append(ids, inAccess[1])
	}
	if ids[0] == ids[1] {
		t.Fatal("two failed requests: the same request ID")
	}
}

// notificationOutputMarker is the value a request to the notification
// preference routes carries in its request ID, query, Host header, body,
// and the failing stores' error text. No process output may hold it.
const notificationOutputMarker = "zq-output-marker-91c4"

// notificationOutputChildEnv runs TestNotificationRESTRequestOutputOmitsValues
// as the child process whose whole output the parent reads.
const notificationOutputChildEnv = "CONVEYOR_NOTIFICATION_OUTPUT_CHILD"

// leakingCredentials fails every credential verification with a store error
// that holds failingStoreCredential, a credential, beside the text that
// names its cause, so the credential failure line runs.
type leakingCredentials struct{}

func (leakingCredentials) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	return core.AuthenticatedCredential{}, fmt.Errorf("%s at postgres://conveyor:%s@db.internal: %w", notificationCredentialCause, failingStoreCredential, store.ErrBackendOperation)
}

// TestNotificationRESTRequestOutputOmitsValues checks every writer that a
// request to GET or PUT /v1/me/notifications can reach: chi's access logger,
// which writes to the process's stdout through a logger made at package
// init; the panic writer of chi's Recoverer, which writes to the process's
// stderr; and the standard logger, which the child sends to stderr. The
// test runs the requests in a child process of the same test binary and
// reads the child's whole stdout and stderr, so no writer can be missed by a
// redirect inside the process. Each request holds the marker in a
// caller-supplied request ID, the query, the Host header, and the body. The
// requests cover a success of each route, refused requests (a missing
// If-Match, a body over 64 KiB, and an unknown field), store failures of
// each route, a credential verification failure, store panics of each
// route, and a credential verification panic. A panic's recovered value
// holds the marker too. A last case makes an existing route panic and checks
// that chi's Recoverer still prints its value. The test prints only
// fixed labels, counts, and true/false values
// (component-http-api invariant 16; DEC-105(1)).
func TestNotificationRESTRequestOutputOmitsValues(t *testing.T) {
	if os.Getenv(notificationOutputChildEnv) == "1" {
		runNotificationOutputScenarios(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNotificationRESTRequestOutputOmitsValues$", "-test.count=1")
	cmd.Env = append(os.Environ(), notificationOutputChildEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if runErr != nil {
		t.Fatalf("child run: passed=false stdout bytes=%d stderr bytes=%d", stdout.Len(), stderr.Len())
	}
	out, errOut := stdout.String(), stderr.String()
	// Credentials: the failing stores' errors hold failingStoreCredential, and
	// every request presents notificationOwnerToken. Neither, nor the
	// credential's body, reaches stdout or stderr.
	for _, marker := range []string{failingStoreCredential, failingStoreCredentialBody, notificationOwnerToken} {
		if strings.Contains(out, marker) || strings.Contains(errOut, marker) {
			t.Fatalf("credential in child output: stdout=%t stderr=%t", strings.Contains(out, marker), strings.Contains(errOut, marker))
		}
	}
	// Request text: every request holds notificationOutputMarker in its
	// caller-supplied request ID, query, Host header, and body. It reaches
	// no access line, panic line, or request ID. The one place it appears is
	// the cause of the replace store failure, whose store error repeats the
	// request's override workspace, as on every other route (operator
	// decision, 2026-12-08).
	causeField := regexp.MustCompile(` cause="(?:[^"\\]|\\.)*"`)
	causes := strings.Join(causeField.FindAllString(errOut, -1), "\n")
	outsideCauses := causeField.ReplaceAllString(errOut, " cause=<checked apart>")
	if strings.Contains(out, notificationOutputMarker) || strings.Contains(outsideCauses, notificationOutputMarker) || strings.Count(causes, notificationOutputMarker) != 1 {
		t.Fatalf("request marker: stdout=%t stderr outside causes=%t in causes=%d want 1", strings.Contains(out, notificationOutputMarker), strings.Contains(outsideCauses, notificationOutputMarker), strings.Count(causes, notificationOutputMarker))
	}
	// Each request sent its own X-Request-Id, so each access line carries a
	// new ID this server made, one per request.
	accessID := regexp.MustCompile(`\[(` + notificationServerIDPattern + `)\] "(GET|PUT) http://conveyord/v1/me/notifications HTTP/1\.1"`)
	accessLines, guardedLines := 0, 0
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "/v1/me/notifications") {
			continue
		}
		accessLines++
		if match := accessID.FindStringSubmatch(line); match != nil && !seen[match[1]] {
			seen[match[1]] = true
			guardedLines++
		}
	}
	if accessLines != len(notificationOutputCases) || guardedLines != accessLines {
		t.Fatalf("access lines=%d guarded with distinct server IDs=%d want %d", accessLines, guardedLines, len(notificationOutputCases))
	}
	count := func(pattern string) int {
		return len(regexp.MustCompile(pattern).FindAllString(errOut, -1))
	}
	id := `request_id=` + notificationServerIDPattern
	cause := func(text string) string { return ` failure=backend_operation cause="` + regexp.QuoteMeta(text) + ` ` }
	handlerLines := count(`httpapi: notification preferences: action=read outcome=store_failure `+id+cause(notificationReadCause)) +
		count(`httpapi: notification preferences: action=replace outcome=store_failure `+id+cause(notificationReplaceCause))
	credentialLines := count(`httpapi: notification preferences: action=authenticate outcome=credential_verification_failed ` + id + cause(notificationCredentialCause))
	if handlerLines != 2 || credentialLines != 1 {
		t.Fatalf("standard logger lines: handler=%d credential=%d", handlerLines, credentialLines)
	}
	panicLines := count(`httpapi: notification preferences: action=read outcome=panic `+id+` failure=error`) +
		count(`httpapi: notification preferences: action=replace outcome=panic `+id+` failure=value`)
	if panicLines != 3 || strings.Count(errOut, "outcome=panic") != 3 {
		t.Fatalf("panic lines: fixed form=%d all=%d want 3", panicLines, strings.Count(errOut, "outcome=panic"))
	}
	// chi's Recoverer still prints an existing route's panic value to
	// stderr, so that route's panic output did not change.
	if !strings.Contains(errOut, notificationOtherRouteMarker) || strings.Contains(out, notificationOtherRouteMarker) {
		t.Fatalf("existing route panic: value on stderr=%t value on stdout=%t", strings.Contains(errOut, notificationOtherRouteMarker), strings.Contains(out, notificationOtherRouteMarker))
	}
}

type notificationOutputCase struct {
	label, method, ifMatch, body, store string
	status                              int
}

// notificationOutputCases is the request table of the child run. store names
// the failing store: notifications, credentials, or none.
var notificationOutputCases = []notificationOutputCase{
	{label: "read success", method: http.MethodGet, body: `{"probe":"` + notificationOutputMarker + `"}`, status: http.StatusOK},
	{label: "replace success", method: http.MethodPut, ifMatch: "0", body: notificationBody(`{"` + notificationOutputMarker + `":"subscribed"}`), status: http.StatusOK},
	{label: "replace without If-Match", method: http.MethodPut, body: notificationBody(`{"` + notificationOutputMarker + `":"all"}`), status: http.StatusPreconditionRequired},
	{label: "replace over 64 KiB", method: http.MethodPut, ifMatch: "1", body: notificationBody(`{"`+notificationOutputMarker+`":"all"}`) + strings.Repeat(" "+notificationOutputMarker, 64<<10/len(notificationOutputMarker)), status: http.StatusRequestEntityTooLarge},
	{label: "replace with an unknown field", method: http.MethodPut, ifMatch: "1", body: `{"` + notificationOutputMarker + `":1}`, status: http.StatusUnprocessableEntity},
	{label: "read store failure", method: http.MethodGet, body: notificationOutputMarker, store: "notifications", status: http.StatusInternalServerError},
	{label: "replace store failure", method: http.MethodPut, ifMatch: "1", body: notificationBody(`{"` + notificationOutputMarker + `":"all"}`), store: "notifications", status: http.StatusInternalServerError},
	{label: "credential verification failure", method: http.MethodGet, body: notificationOutputMarker, store: "credentials", status: http.StatusInternalServerError},
	{label: "read store panic", method: http.MethodGet, body: notificationOutputMarker, store: "panic-notifications", status: http.StatusInternalServerError},
	{label: "replace store panic", method: http.MethodPut, ifMatch: "1", body: notificationBody(`{"` + notificationOutputMarker + `":"all"}`), store: "panic-notifications", status: http.StatusInternalServerError},
	{label: "credential verification panic", method: http.MethodGet, body: notificationOutputMarker, store: "panic-credentials", status: http.StatusInternalServerError},
}

// notificationOtherRouteMarker is the panic value of the existing route's
// case. chi's Recoverer prints it, which proves that other routes keep
// their panic output.
const notificationOtherRouteMarker = "zq-other-route-panic-55d1"

// panickingNotifications panics in every store call with a value that holds
// the marker: an error on a read and a string on a replacement.
type panickingNotifications struct{ store.NotificationStore }

func (panickingNotifications) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	panic(errors.New("read panicked for " + notificationOutputMarker))
}

func (panickingNotifications) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	panic("replace panicked for " + notificationOutputMarker)
}

// panickingCredentials panics in credential verification with an error
// that holds the marker.
type panickingCredentials struct{}

func (panickingCredentials) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	panic(errors.New("verify panicked for " + notificationOutputMarker))
}

// panickingOtherRouteCredentials makes an existing route panic in
// credential verification with notificationOtherRouteMarker.
type panickingOtherRouteCredentials struct{}

func (panickingOtherRouteCredentials) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	panic("credential verification panicked for " + notificationOtherRouteMarker)
}

// runNotificationOutputScenarios is the child side. It sends the standard
// logger to stderr, leaves chi's access logger and Recoverer writer as the
// package made them, and checks each status. It prints only labels and
// status codes.
func runNotificationOutputScenarios(t *testing.T) {
	log.SetOutput(os.Stderr)
	h := newNotificationHarness(t)
	system := store.WithActor(t.Context(), store.SystemActor())
	if _, err := h.st.BootstrapWorkspaceConfig(store.WithWorkspace(system, notificationOutputMarker), &config.Config{Workspace: notificationOutputMarker}); err != nil {
		t.Fatal("child: bootstrap the marker workspace failed")
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerCtx, h.owner.Email, notificationOutputMarker, core.WorkspaceRoleOperator); err != nil {
		t.Fatal("child: grant the marker workspace failed")
	}
	notifications, credentials := h.server.Notifications, h.server.Credentials
	for _, c := range notificationOutputCases {
		h.server.Notifications, h.server.Credentials = notifications, credentials
		switch c.store {
		case "notifications":
			h.server.Notifications = leakingNotifications{notifications}
		case "credentials":
			h.server.Credentials = leakingCredentials{}
		case "panic-notifications":
			h.server.Notifications = panickingNotifications{notifications}
		case "panic-credentials":
			h.server.Credentials = panickingCredentials{}
		}
		request := httptest.NewRequest(c.method, notificationPath+"?probe="+notificationOutputMarker, strings.NewReader(c.body))
		request.Host = "host-" + notificationOutputMarker
		request.Header.Set("Authorization", "Bearer "+notificationOwnerToken)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(middleware.RequestIDHeader, "rid-"+notificationOutputMarker)
		if c.ifMatch != "" {
			request.Header.Set("If-Match", c.ifMatch)
		}
		response := httptest.NewRecorder()
		h.server.Handler().ServeHTTP(response, request)
		if response.Code != c.status {
			t.Fatalf("child: %s: status=%d want %d", c.label, response.Code, c.status)
		}
	}

	// An existing route that panics still goes through chi's Recoverer.
	h.server.Notifications = notifications
	h.server.Credentials = panickingOtherRouteCredentials{}
	request := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	request.Header.Set("Authorization", "Bearer "+notificationOwnerToken)
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("child: existing route panic: status=%d want %d", response.Code, http.StatusInternalServerError)
	}
}

// recordingAccessLogger stands in for the router's access logger and records
// the request it was given.
type recordingAccessLogger struct{ seen *http.Request }

func (l *recordingAccessLogger) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.seen = r
		next.ServeHTTP(w, r)
	})
}

// TestNotificationAccessLogLeavesOtherRoutesUnchanged proves that the
// access log line of every other route stays as it was. The guard hands
// the access logger the same request it received, and the logger's next
// handler receives it too, for each path in a table. Through the full
// router, an existing route's access line still prints the caller's request
// ID, Host, and query exactly in chi's format, and only the elapsed time is
// left out of the comparison. A notification request reaches its handler
// with its own URL and Host. The test prints only labels and true/false
// values.
func TestNotificationAccessLogLeavesOtherRoutesUnchanged(t *testing.T) {
	for _, path := range []string{"/v1/version", "/v1/me", "/v1/me/stage-preferences", "/v1/me/notifications/", "/v1/workspaces/alpha/github-app", "/healthz"} {
		recorder := &recordingAccessLogger{}
		var reached *http.Request
		handler := notificationAccessLog(recorder.wrap)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { reached = r }))
		request := httptest.NewRequest(http.MethodGet, path+"?probe="+notificationOutputMarker, nil)
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if recorder.seen != request || reached != request {
			t.Fatalf("other route: logger got the same request=%t next got the same request=%t", recorder.seen == request, reached == request)
		}
	}

	recorder := &recordingAccessLogger{}
	var reached *http.Request
	handler := notificationAccessLog(recorder.wrap)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { reached = r }))
	request := httptest.NewRequest(http.MethodPut, notificationPath+"?probe="+notificationOutputMarker, nil)
	request.Host = "host-" + notificationOutputMarker
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if reached == nil || reached.Host != request.Host || reached.URL.RawQuery != request.URL.RawQuery || recorder.seen == nil || recorder.seen.Host != notificationLoggedHost || recorder.seen.RequestURI != notificationPreferencePath {
		t.Fatalf("notification route: handler keeps the request=%t logger sees fixed fields=%t", reached != nil && reached.Host == request.Host, recorder.seen != nil && recorder.seen.Host == notificationLoggedHost)
	}

	var logs bytes.Buffer
	var mu sync.Mutex
	original := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	}), "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = original })
	h := newNotificationHarness(t)
	existing := httptest.NewRequest(http.MethodGet, "/v1/version?probe="+notificationOutputMarker, nil)
	existing.Header.Set(middleware.RequestIDHeader, "rid-"+notificationOutputMarker)
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, existing)
	mu.Lock()
	line := strings.TrimSpace(logs.String())
	mu.Unlock()
	want := "[rid-" + notificationOutputMarker + "] \"GET http://example.com/v1/version?probe=" + notificationOutputMarker + " HTTP/1.1\" from 192.0.2.1:1234 - 200 " + strconv.Itoa(response.Body.Len()) + "B in "
	if response.Code != http.StatusOK || strings.Count(line, "\n") != 0 || !strings.HasPrefix(line, want) || strings.Contains(line[len(want):], " ") {
		t.Fatalf("existing route access line: status=%d one line=%t unchanged=%t", response.Code, strings.Count(line, "\n") == 0, strings.HasPrefix(line, want))
	}
}

// TestNotificationRecovererLeavesOtherRoutesUnchanged proves that every
// other path reaches the router's recoverer with the same request, and that
// a notification request recovers with 500 and an empty body, also when it
// asks for a connection upgrade, and passes http.ErrAbortHandler on. The test prints only labels and
// true/false values (component-http-api invariant 1).
func TestNotificationRecovererLeavesOtherRoutesUnchanged(t *testing.T) {
	for _, path := range []string{"/v1/version", "/v1/me", "/v1/me/stage-preferences", "/v1/me/notifications/", "/healthz"} {
		recorder := &recordingAccessLogger{}
		var reached *http.Request
		handler := notificationRecoverer(recorder.wrap)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { reached = r }))
		request := httptest.NewRequest(http.MethodGet, path, nil)
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if recorder.seen != request || reached != request {
			t.Fatalf("other route: recoverer got the same request=%t next got the same request=%t", recorder.seen == request, reached == request)
		}
	}

	recorder := &recordingAccessLogger{}
	panicking := notificationRecoverer(recorder.wrap)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(errors.New("panicked for " + notificationOutputMarker))
	}))
	previous := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(previous) })
	response := httptest.NewRecorder()
	panicking.ServeHTTP(response, httptest.NewRequest(http.MethodPut, notificationPath, nil))
	if recorder.seen != nil || response.Code != http.StatusInternalServerError || response.Body.Len() != 0 {
		t.Fatalf("notification panic: chi recoverer used=%t status=%d empty body=%t", recorder.seen != nil, response.Code, response.Body.Len() == 0)
	}
	upgrade := httptest.NewRequest(http.MethodGet, notificationPath, nil)
	upgrade.Header.Set("Connection", "Upgrade")
	response = httptest.NewRecorder()
	panicking.ServeHTTP(response, upgrade)
	if response.Code != http.StatusInternalServerError || response.Body.Len() != 0 {
		t.Fatalf("notification panic on upgrade: status=%d empty body=%t", response.Code, response.Body.Len() == 0)
	}
	aborting := notificationRecoverer(recorder.wrap)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	passedOn := func() (passed bool) {
		defer func() { passed = recover() == http.ErrAbortHandler }()
		aborting.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, notificationPath, nil))
		return false
	}()
	if !passedOn {
		t.Fatal("notification abort: http.ErrAbortHandler was not passed on")
	}
}

// TestNotificationRESTPanicOnUpgradeAnswers500 covers component-http-api
// invariant 1 through the real router: a store panic on either route and a
// credential panic answer 500 with an empty body when the request asks for
// a connection upgrade, because these routes never upgrade. The test prints
// only labels and status codes.
func TestNotificationRESTPanicOnUpgradeAnswers500(t *testing.T) {
	previous := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(previous) })
	h := newNotificationHarness(t)
	notifications, credentials := h.server.Notifications, h.server.Credentials
	for _, c := range []struct{ label, method, fake string }{
		{"read store panic", http.MethodGet, "store"},
		{"replace store panic", http.MethodPut, "store"},
		{"read credential panic", http.MethodGet, "credentials"},
		{"replace credential panic", http.MethodPut, "credentials"},
	} {
		h.server.Notifications, h.server.Credentials = notifications, credentials
		if c.fake == "store" {
			h.server.Notifications = panickingNotifications{notifications}
		} else {
			h.server.Credentials = panickingCredentials{}
		}
		response := h.call(notificationRequest{method: c.method, token: notificationOwnerToken, body: notificationBody(`{}`),
			header: map[string]string{"If-Match": "0", "Connection": "Upgrade", "Upgrade": "websocket"}})
		if response.Code != http.StatusInternalServerError || response.Body.Len() != 0 {
			t.Fatalf("%s on upgrade: status=%d empty body=%t", c.label, response.Code, response.Body.Len() == 0)
		}
	}
}

// brokenMethodsError is an error whose every method panics. Recovery names
// its class without calling any of them.
type brokenMethodsError struct{}

func (brokenMethodsError) Error() string { panic("Error called") }
func (brokenMethodsError) Unwrap() error { panic("Unwrap called") }
func (brokenMethodsError) As(any) bool   { panic("As called") }
func (brokenMethodsError) Is(error) bool { panic("Is called") }
func (brokenMethodsError) RuntimeError() {}

// TestNotificationPanicClass checks the panic class by dynamic type only.
func TestNotificationPanicClass(t *testing.T) {
	runtimeErr := func() (recovered any) {
		defer func() { recovered = recover() }()
		var values []int
		_ = values[len(values)]
		return nil
	}()
	for _, c := range []struct {
		label     string
		recovered any
		want      string
	}{
		{"runtime error", runtimeErr, "runtime_error"},
		{"runtime error type with broken methods", brokenMethodsError{}, "runtime_error"},
		{"plain error", errors.New("plain"), "error"},
		{"wrapped runtime error", fmt.Errorf("wrapped: %w", runtimeErr.(error)), "error"},
		{"string", "text", "value"},
		{"number", 7, "value"},
	} {
		if got := notificationPanicClass(c.recovered); got != c.want {
			t.Fatalf("%s: class=%s want %s", c.label, got, c.want)
		}
	}
}

// TestNotificationRESTRemovedWorkspaceOverride covers a stored override of a
// workspace the person lost: the view leaves it out, so sending the view
// back as the whole set passes the workspace check and drops it
// (component-operator-notifications Public surfaces and invariant 2). The
// test prints only labels, counts, status codes, and true/false values.
func TestNotificationRESTRemovedWorkspaceOverride(t *testing.T) {
	h := newNotificationHarness(t)
	saved := h.decode("member save", h.put(h.memberToken, "0", notificationBody(`{"beta":"subscribed","gamma":"all"}`)))
	if len(saved.WorkspaceTaskScopes) != 2 {
		t.Fatalf("member save: overrides=%d", len(saved.WorkspaceTaskScopes))
	}
	if err := h.st.RevokeWorkspaceRole(h.ownerCtx, h.member.ID, "beta"); err != nil {
		t.Fatal("remove the member from beta failed")
	}
	view := h.get(h.memberToken)
	if _, listed := view.WorkspaceTaskScopes["beta"]; listed || view.WorkspaceTaskScopes["gamma"] != "all" || len(view.WorkspaceTaskScopes) != 1 {
		t.Fatalf("view after removal: beta listed=%t overrides=%d", listed, len(view.WorkspaceTaskScopes))
	}
	body, err := json.Marshal(map[string]any{
		"categories": view.Categories, "default_task_scope": view.DefaultTaskScope,
		"digest": view.Digest, "workspace_task_scopes": view.WorkspaceTaskScopes,
	})
	if err != nil {
		t.Fatal("encode the view as a replacement failed")
	}
	resaved := h.decode("save the view back", h.put(h.memberToken, "1", string(body)))
	stored, err := h.st.GetNotificationPreferences(h.t.Context(), h.member.ID)
	if err != nil {
		t.Fatal("read the stored set failed")
	}
	if _, kept := stored.WorkspaceTaskScopes["beta"]; resaved.Version != 2 || kept || len(stored.WorkspaceTaskScopes) != 1 {
		t.Fatalf("save the view back: version=%d removed override kept=%t overrides=%d", resaved.Version, kept, len(stored.WorkspaceTaskScopes))
	}
}

// TestNotificationRESTLegacyScopeRead covers AC-1.1 and invariant 2 for a
// set stored before migrations 192 and 0062: the read serves subscribed for
// the assigned_to_me default and workspace override, the effective scope of
// a task subscription is subscribed, and neither read writes the stored set.
func TestNotificationRESTLegacyScopeRead(t *testing.T) {
	h := newNotificationHarness(t)
	legacy := store.NotificationPreferences{Categories: map[string]string{"approvals": "digest", "failures": "immediate", "proposals": "off", "feedback": "off", "completions": "immediate"},
		DefaultTaskScope: "assigned_to_me", DigestCadence: "hourly", DigestUTCHour: 17, WorkspaceTaskScopes: map[string]string{"alpha": "assigned_to_me", "beta": "all"}}
	stored, err := h.st.PutNotificationPreferences(h.ownerCtx, h.owner.ID, 0, legacy)
	if err != nil || stored.Version != 1 || stored.UpdatedAt == nil {
		t.Fatal("seed the legacy set failed")
	}
	view := h.get(notificationOwnerToken)
	if view.Version != 1 || view.DefaultTaskScope != "subscribed" || len(view.WorkspaceTaskScopes) != 2 || view.WorkspaceTaskScopes["alpha"] != "subscribed" || view.WorkspaceTaskScopes["beta"] != "all" {
		t.Fatalf("legacy read: version=%d default subscribed=%t alpha subscribed=%t beta all=%t", view.Version, view.DefaultTaskScope == "subscribed", view.WorkspaceTaskScopes["alpha"] == "subscribed", view.WorkspaceTaskScopes["beta"] == "all")
	}
	alphaTask := h.task("alpha")
	if sub := h.decodeSubscription("legacy effective scope in alpha", h.subscription(http.MethodGet, alphaTask, "alpha", notificationOwnerToken, "", nil)); sub.EffectiveScope != "subscribed" || sub.Subscribed {
		t.Fatalf("legacy effective scope in alpha: scope subscribed=%t subscribed=%t", sub.EffectiveScope == "subscribed", sub.Subscribed)
	}
	betaTask := h.task("beta")
	if sub := h.decodeSubscription("legacy effective scope in beta", h.subscription(http.MethodGet, betaTask, "beta", notificationOwnerToken, "", nil)); sub.EffectiveScope != "all" || !sub.Subscribed {
		t.Fatalf("legacy effective scope in beta: scope all=%t subscribed=%t", sub.EffectiveScope == "all", sub.Subscribed)
	}
	after, err := h.st.GetNotificationPreferences(h.t.Context(), h.owner.ID)
	if err != nil || after.Version != 1 || after.DefaultTaskScope != "assigned_to_me" || after.WorkspaceTaskScopes["alpha"] != "assigned_to_me" || !after.UpdatedAt.Equal(*stored.UpdatedAt) {
		t.Fatal("a legacy read changed the stored set")
	}
}

// task creates a task in workspace and returns its ID.
func (h *notificationHarness) task(workspace string) string {
	h.t.Helper()
	id := core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(h.t.Context(), store.SystemActor()), workspace)
	if err := h.st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: "Subscription", State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
		h.t.Fatal("create a task failed")
	}
	return id
}

// subscription calls the task subscription route of taskID in workspace.
func (h *notificationHarness) subscription(method, taskID, workspace, token, body string, header map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	path := "/v1/tasks/" + taskID + "/subscription"
	if workspace != "" {
		path += "?workspace_id=" + workspace
	}
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Content-Type", "application/json")
	for key, value := range header {
		if key == "Cookie" {
			request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: value})
			continue
		}
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, request)
	return response
}

func (h *notificationHarness) putSubscription(taskID, workspace, token, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.subscription(http.MethodPut, taskID, workspace, token, body, nil)
}

// decodeSubscription requires 200 with the exact subscription view: the four
// fields, state null or one of the two states, and no-store caching.
func (h *notificationHarness) decodeSubscription(label string, response *httptest.ResponseRecorder) taskSubscriptionJSON {
	h.t.Helper()
	if response.Code != http.StatusOK {
		h.t.Fatalf("%s: status=%d, want 200", label, response.Code)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &shape); err != nil || len(shape) != 4 {
		h.t.Fatalf("%s: the response is not the four-field subscription view (fields=%d)", label, len(shape))
	}
	for _, field := range []string{"task_id", "state", "effective_scope", "subscribed"} {
		if _, ok := shape[field]; !ok {
			h.t.Fatalf("%s: the view lacks %s", label, field)
		}
	}
	var body taskSubscriptionJSON
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		h.t.Fatalf("%s: the response is not the subscription view", label)
	}
	if body.State != nil && *body.State != "subscribed" && *body.State != "unsubscribed" {
		h.t.Fatalf("%s: state is outside the closed set", label)
	}
	if body.EffectiveScope != "all" && body.EffectiveScope != "subscribed" {
		h.t.Fatalf("%s: effective_scope is outside the closed set", label)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		h.t.Fatalf("%s: the view is cacheable", label)
	}
	return body
}

// storedSubscription reads the caller's row directly, so a test can prove a
// refused request wrote nothing.
func (h *notificationHarness) storedSubscription(workspace, taskID, userID string) (store.TaskSubscription, bool) {
	h.t.Helper()
	row, held, err := h.st.GetTaskSubscription(h.t.Context(), workspace, taskID, userID)
	if err != nil {
		h.t.Fatal("read the stored subscription failed")
	}
	return row, held
}

func stateText(state *string) string {
	if state == nil {
		return "null"
	}
	return *state
}

// TestTaskSubscriptionRESTScopesAndStates covers AC-5.1, the Public surfaces
// view, and invariant 16: each effective scope crossed with an absent,
// subscribed, and unsubscribed row, a workspace override, and a PUT that
// replaces the caller's own state and answers the GET view.
func TestTaskSubscriptionRESTScopesAndStates(t *testing.T) {
	h := newNotificationHarness(t)
	absent, subscribed, unsubscribed := h.task("alpha"), h.task("alpha"), h.task("alpha")

	// Before any save, the effective scope is subscribed and no row exists.
	view := h.decodeSubscription("unsaved absent", h.subscription(http.MethodGet, absent, "alpha", notificationOwnerToken, "", nil))
	if view.TaskID != absent || view.State != nil || view.EffectiveScope != "subscribed" || view.Subscribed {
		t.Fatalf("unsaved absent: task matches=%t state=%s scope=%s subscribed=%t", view.TaskID == absent, stateText(view.State), view.EffectiveScope, view.Subscribed)
	}
	if raw := h.subscription(http.MethodGet, absent, "alpha", notificationOwnerToken, "", nil); !strings.Contains(raw.Body.String(), `"state":null`) {
		t.Fatal("unsaved absent: state is not null")
	}
	for _, c := range []struct{ taskID, state string }{{subscribed, "subscribed"}, {unsubscribed, "unsubscribed"}} {
		put := h.decodeSubscription("put "+c.state, h.putSubscription(c.taskID, "alpha", notificationOwnerToken, `{"state":"`+c.state+`"}`))
		if put.TaskID != c.taskID || stateText(put.State) != c.state || put.EffectiveScope != "subscribed" || put.Subscribed != (c.state == "subscribed") {
			t.Fatalf("put %s: the reply view differs", c.state)
		}
		if row, held := h.storedSubscription("alpha", c.taskID, h.owner.ID); !held || row.State != c.state {
			t.Fatalf("put %s: stored held=%t", c.state, held)
		}
	}
	if h.storedVersion(h.owner.ID) != 0 {
		t.Fatal("a subscription write wrote a preference set")
	}

	// Each scope crossed with each row: subscribed is true for a subscribed
	// row, or for no row under all.
	cases := []struct {
		label, scope, overrides string
		taskID                  string
		state                   string
		want                    bool
	}{
		{"subscribed scope, absent", "subscribed", `{}`, absent, "null", false},
		{"subscribed scope, subscribed", "subscribed", `{}`, subscribed, "subscribed", true},
		{"subscribed scope, unsubscribed", "subscribed", `{}`, unsubscribed, "unsubscribed", false},
		{"all scope, absent", "all", `{}`, absent, "null", true},
		{"all scope, subscribed", "all", `{}`, subscribed, "subscribed", true},
		{"all scope, unsubscribed", "all", `{}`, unsubscribed, "unsubscribed", false},
		{"all override over a subscribed default, absent", "subscribed", `{"alpha":"all"}`, absent, "null", true},
		{"subscribed override over an all default, absent", "all", `{"alpha":"subscribed"}`, absent, "null", false},
	}
	for _, c := range cases {
		version := h.storedVersion(h.owner.ID)
		body := strings.Replace(notificationBody(c.overrides), `"default_task_scope":"subscribed"`, `"default_task_scope":"`+c.scope+`"`, 1)
		h.decode(c.label+" save", h.put(notificationOwnerToken, notificationVersionText(version), body))
		wantScope := c.scope
		if c.overrides != `{}` {
			wantScope = map[string]string{`{"alpha":"all"}`: "all", `{"alpha":"subscribed"}`: "subscribed"}[c.overrides]
		}
		got := h.decodeSubscription(c.label, h.subscription(http.MethodGet, c.taskID, "alpha", notificationOwnerToken, "", nil))
		if got.TaskID != c.taskID || stateText(got.State) != c.state || got.EffectiveScope != wantScope || got.Subscribed != c.want {
			t.Errorf("%s: state=%s scope=%s subscribed=%t, want %s %s %t", c.label, stateText(got.State), got.EffectiveScope, got.Subscribed, c.state, wantScope, c.want)
		}
	}

	// A PUT replaces the caller's state and answers the GET view.
	replaced := h.decodeSubscription("replace", h.putSubscription(unsubscribed, "alpha", notificationOwnerToken, `{"state":"subscribed"}`))
	again := h.decodeSubscription("read after replace", h.subscription(http.MethodGet, unsubscribed, "alpha", notificationOwnerToken, "", nil))
	same := replaced.TaskID == again.TaskID && stateText(replaced.State) == stateText(again.State) && replaced.EffectiveScope == again.EffectiveScope && replaced.Subscribed == again.Subscribed
	if stateText(replaced.State) != "subscribed" || !replaced.Subscribed || !same {
		t.Fatalf("replace: reply state=%s, read matches reply=%t", stateText(replaced.State), same)
	}
}

// TestTaskSubscriptionRESTIsolationAndAccess covers invariant 16 and
// DEC-19: a person reads and writes only that person's own row, a task of
// another workspace or no task answers 404 with no write, a person who
// cannot view the workspace is refused, and a session PUT needs its
// mutation proof.
func TestTaskSubscriptionRESTIsolationAndAccess(t *testing.T) {
	h := newNotificationHarness(t)
	alphaTask, betaTask := h.task("alpha"), h.task("beta")
	h.decodeSubscription("owner unsubscribes", h.putSubscription(alphaTask, "alpha", notificationOwnerToken, `{"state":"unsubscribed"}`))

	// The member's row is the member's own: no selector in the query, a
	// header, or the body reaches the owner's row.
	member := h.decodeSubscription("member read", h.subscription(http.MethodGet, alphaTask, "alpha&user_id="+h.owner.ID, h.memberToken, "", map[string]string{"X-User-ID": h.owner.ID}))
	if member.State != nil {
		t.Fatal("member read: the owner's row leaked")
	}
	h.decodeSubscription("member subscribes", h.putSubscription(alphaTask, "alpha&user_id="+h.owner.ID, h.memberToken, `{"state":"subscribed"}`))
	if row, held := h.storedSubscription("alpha", alphaTask, h.owner.ID); !held || row.State != "unsubscribed" {
		t.Fatal("the member's write reached the owner's row")
	}
	if row, held := h.storedSubscription("alpha", alphaTask, h.member.ID); !held || row.State != "subscribed" {
		t.Fatal("the member's write is not the member's row")
	}
	refused := requireNotificationError(t, "body user selector", h.putSubscription(alphaTask, "alpha", h.memberToken, `{"user_id":"`+h.owner.ID+`","state":"unsubscribed"}`), http.StatusUnprocessableEntity, "validation_failed")
	if refusedField(refused) != "user_id" {
		t.Fatal("body user selector: the refusal names another field")
	}

	// A task outside the resolved workspace, or no task, answers 404 with no
	// write.
	missing := core.NewTaskID()
	for _, c := range []struct{ label, taskID, workspace string }{
		{"a beta task under alpha", betaTask, "alpha"},
		{"an alpha task under beta", alphaTask, "beta"},
		{"no task", missing, "alpha"},
	} {
		if response := h.subscription(http.MethodGet, c.taskID, c.workspace, notificationOwnerToken, "", nil); response.Code != http.StatusNotFound {
			t.Fatalf("%s GET: status=%d", c.label, response.Code)
		}
		if response := h.putSubscription(c.taskID, c.workspace, notificationOwnerToken, `{"state":"subscribed"}`); response.Code != http.StatusNotFound {
			t.Fatalf("%s PUT: status=%d", c.label, response.Code)
		}
		if _, held := h.storedSubscription(c.workspace, c.taskID, h.owner.ID); held && c.taskID != alphaTask {
			t.Fatalf("%s: a refused PUT wrote", c.label)
		}
	}
	if row, held := h.storedSubscription("beta", alphaTask, h.owner.ID); held {
		t.Fatalf("an alpha task under beta: a refused PUT wrote state %s", row.State)
	}

	// No credential is refused, and a person who cannot view the workspace
	// reads and writes nothing there.
	if response := h.subscription(http.MethodGet, alphaTask, "alpha", "", "", nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("no credential: status=%d", response.Code)
	}
	gammaTask := h.task("gamma")
	for _, c := range []struct{ label, token, taskID, workspace, userID string }{
		{"loner in alpha", h.lonerToken, alphaTask, "alpha", h.loner.ID},
		{"owner in gamma", notificationOwnerToken, gammaTask, "gamma", h.owner.ID},
	} {
		if response := h.subscription(http.MethodGet, c.taskID, c.workspace, c.token, "", nil); response.Code == http.StatusOK {
			t.Fatalf("%s GET: status=200", c.label)
		}
		if response := h.putSubscription(c.taskID, c.workspace, c.token, `{"state":"subscribed"}`); response.Code == http.StatusOK {
			t.Fatalf("%s PUT: status=200", c.label)
		}
		if _, held := h.storedSubscription(c.workspace, c.taskID, c.userID); held {
			t.Fatalf("%s: a refused PUT wrote", c.label)
		}
	}
	// A viewer in gamma, the member, may subscribe there.
	h.decodeSubscription("member in gamma", h.putSubscription(gammaTask, "gamma", h.memberToken, `{"state":"subscribed"}`))

	// A dashboard session PUT needs the mutation proof. A session GET does
	// not.
	sessionTask := h.task("alpha")
	put := func(header map[string]string) *httptest.ResponseRecorder {
		header["Cookie"] = h.ownerSession
		return h.subscription(http.MethodPut, sessionTask, "alpha", "", `{"state":"subscribed"}`, header)
	}
	if response := put(map[string]string{}); response.Code != http.StatusForbidden {
		t.Fatalf("session without proof: status=%d", response.Code)
	}
	if response := put(map[string]string{"X-Conveyor-CSRF": "1", "Origin": "https://attacker.example"}); response.Code != http.StatusForbidden {
		t.Fatalf("session from a foreign origin: status=%d", response.Code)
	}
	if _, held := h.storedSubscription("alpha", sessionTask, h.owner.ID); held {
		t.Fatal("a refused session write wrote")
	}
	h.decodeSubscription("session put", put(map[string]string{"X-Conveyor-CSRF": "1", "Origin": notificationOrigin}))
	if read := h.decodeSubscription("session read", h.subscription(http.MethodGet, sessionTask, "alpha", "", "", map[string]string{"Cookie": h.ownerSession})); stateText(read.State) != "subscribed" {
		t.Fatalf("session read: state=%s", stateText(read.State))
	}
}

// TestTaskSubscriptionRESTBodies covers invariant 16 and DEC-105(3): every
// refused body answers 422 validation_failed naming the field, or 413 over
// 64 KiB, and writes nothing.
func TestTaskSubscriptionRESTBodies(t *testing.T) {
	h := newNotificationHarness(t)
	taskID := h.task("alpha")
	cases := []struct {
		label, body, field string
		status             int
		code               string
	}{
		{"unknown key", `{"state":"subscribed","muted":true}`, "muted", http.StatusUnprocessableEntity, "validation_failed"},
		{"missing state", `{}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"null state", `{"state":null}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"unknown state", `{"state":"muted"}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"retired scope as a state", `{"state":"assigned_to_me"}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"upper-case state", `{"state":"Subscribed"}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"blank state", `{"state":""}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"numeric state", `{"state":1}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"boolean state", `{"state":true}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"repeated key", `{"state":"unsubscribed","state":"subscribed"}`, "state", http.StatusUnprocessableEntity, "validation_failed"},
		{"a list body", `["subscribed"]`, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"a text body", `"subscribed"`, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"a null body", `null`, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"an empty body", ``, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"malformed JSON", `{"state":`, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"trailing data", `{"state":"subscribed"} {}`, "body", http.StatusUnprocessableEntity, "validation_failed"},
		{"body over 64 KiB", `{"state":"subscribed"` + strings.Repeat(" ", 64<<10) + `}`, "", http.StatusRequestEntityTooLarge, "body_too_large"},
	}
	for _, c := range cases {
		body := requireNotificationError(t, c.label, h.putSubscription(taskID, "alpha", notificationOwnerToken, c.body), c.status, c.code)
		if c.field != "" && refusedField(body) != c.field {
			t.Fatalf("%s: the refusal names another field", c.label)
		}
		if _, held := h.storedSubscription("alpha", taskID, h.owner.ID); held {
			t.Fatalf("%s: a refused PUT wrote", c.label)
		}
	}
	// A body at the bound is accepted.
	atBound := `{"state":"subscribed"`
	atBound += strings.Repeat(" ", 64<<10-len(atBound)-1) + `}`
	if got := h.decodeSubscription("body at 64 KiB", h.putSubscription(taskID, "alpha", notificationOwnerToken, atBound)); stateText(got.State) != "subscribed" {
		t.Fatal("body at 64 KiB: not recorded")
	}
}

// TestTaskSubscriptionRESTMailAndFailures covers AC-5.1, invariants 11 and
// 16, and DEC-105(1): both routes answer the same with outbound mail off and
// on and send no mail, a store failure answers a generic 500 with no cause,
// and a server without the store answers 404.
func TestTaskSubscriptionRESTMailAndFailures(t *testing.T) {
	h := newNotificationHarness(t)
	for _, mailOn := range []bool{false, true} {
		h.server.MailSender = nil
		if mailOn {
			h.server.MailSender = h.mail
		}
		taskID := h.task("alpha")
		if got := h.decodeSubscription(fmt.Sprintf("read with mail on=%t", mailOn), h.subscription(http.MethodGet, taskID, "alpha", notificationOwnerToken, "", nil)); got.State != nil || got.Subscribed {
			t.Fatalf("read with mail on=%t: the view differs", mailOn)
		}
		for _, state := range []string{"unsubscribed", "subscribed"} {
			got := h.decodeSubscription(fmt.Sprintf("put %s with mail on=%t", state, mailOn), h.putSubscription(taskID, "alpha", notificationOwnerToken, `{"state":"`+state+`"}`))
			if stateText(got.State) != state || got.Subscribed != (state == "subscribed") {
				t.Fatalf("put %s with mail on=%t: the view differs", state, mailOn)
			}
		}
	}

	taskID := h.task("alpha")
	h.server.Notifications = failingNotifications{}
	for _, response := range []*httptest.ResponseRecorder{
		h.subscription(http.MethodGet, taskID, "alpha", notificationOwnerToken, "", nil),
		h.putSubscription(taskID, "alpha", notificationOwnerToken, `{"state":"subscribed"}`),
	} {
		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "secret-host") {
			t.Fatalf("store failure: status=%d, cause in the body=%t", response.Code, strings.Contains(response.Body.String(), "secret-host"))
		}
	}
	h.server.Notifications = nil
	for _, response := range []*httptest.ResponseRecorder{
		h.subscription(http.MethodGet, taskID, "alpha", notificationOwnerToken, "", nil),
		h.putSubscription(taskID, "alpha", notificationOwnerToken, `{"state":"subscribed"}`),
	} {
		if response.Code != http.StatusNotFound {
			t.Fatalf("no store: status=%d", response.Code)
		}
	}
}

// TestNotificationRESTForumCategory covers the sixth category on the REST
// surface (req-operator-notifications AC-1.1, AC-1.2, AC-1.3;
// component-operator-notifications v5, Public surfaces, invariant 4, State
// and failure; DEC-171(2)): a set saved before the forum category reads
// forum as digest with no write, a PUT that omits forum or names an
// unknown forum mode answers 422 with no write, and a six-key PUT saves
// forum at the next version.
func TestNotificationRESTForumCategory(t *testing.T) {
	h := newNotificationHarness(t)
	legacy := store.NotificationPreferences{Categories: map[string]string{"approvals": "digest", "failures": "immediate", "proposals": "off", "feedback": "off", "completions": "immediate"},
		DefaultTaskScope: "all", DigestCadence: "daily", DigestUTCHour: 9, WorkspaceTaskScopes: map[string]string{}}
	stored, err := h.st.PutNotificationPreferences(h.ownerCtx, h.owner.ID, 0, legacy)
	if err != nil || stored.Version != 1 {
		t.Fatal("seed the legacy set failed")
	}
	view := h.get(notificationOwnerToken)
	want := notificationCategoriesJSON{Approvals: "digest", Failures: "immediate", Proposals: "off", Feedback: "off", Completions: "immediate", Forum: "digest"}
	if view.Version != 1 || view.Categories != want {
		t.Fatalf("legacy read: version=%d forum digest=%t", view.Version, view.Categories.Forum == "digest")
	}
	for _, workspace := range view.Workspaces {
		if workspace.EffectiveCategories != want {
			t.Fatal("legacy read: a workspace reads another forum mode")
		}
	}
	after, err := h.st.GetNotificationPreferences(h.t.Context(), h.owner.ID)
	if _, held := after.Categories["forum"]; err != nil || held || after.Version != 1 {
		t.Fatal("a legacy read wrote a forum key or a version")
	}

	five := `{"categories":{"approvals":"digest","failures":"immediate","proposals":"off","feedback":"off","completions":"immediate"},"default_task_scope":"all","digest":{"cadence":"daily","utc_hour":9},"workspace_task_scopes":{}}`
	unknown := strings.Replace(notificationBody(`{}`), `"forum":"off"`, `"forum":"weekly"`, 1)
	for _, c := range []struct{ label, body, field string }{
		{"a five-key set", five, "categories.forum"},
		{"an unknown forum mode", unknown, "categories.forum"},
	} {
		response := h.put(notificationOwnerToken, "1", c.body)
		var refused struct {
			Error  string `json:"error"`
			Fields []struct {
				Field string `json:"field"`
			} `json:"fields"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &refused)
		if response.Code != http.StatusUnprocessableEntity || refused.Error != "validation_failed" || len(refused.Fields) != 1 || refused.Fields[0].Field != c.field {
			t.Fatalf("%s: status=%d names forum=%t", c.label, response.Code, len(refused.Fields) == 1 && refused.Fields[0].Field == c.field)
		}
		if h.storedVersion(h.owner.ID) != 1 {
			t.Fatalf("%s: the refused write changed the version", c.label)
		}
	}
	saved := h.decode("six-key save", h.put(notificationOwnerToken, "1", strings.Replace(notificationBody(`{}`), `"forum":"off"`, `"forum":"immediate"`, 1)))
	if saved.Version != 2 || saved.Categories.Forum != "immediate" {
		t.Fatalf("six-key save: version=%d forum immediate=%t", saved.Version, saved.Categories.Forum == "immediate")
	}
}
