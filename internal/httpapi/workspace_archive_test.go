package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The route reach table names every mounted route. The two archive routes sit
// behind the workspace capability guard, and the two routes for archived
// workspaces have their own class, because no workspace resolves for them.
func init() {
	fa2ddeReached = append(fa2ddeReached, struct {
		guards []core.Capability
		routes string
	}{[]core.Capability{core.CapabilityManageWorkspace}, `
		GET /v1/workspaces/{workspace_id}/archive-preview
		POST /v1/workspaces/{workspace_id}/archive`})
	fa2ddeLeftOut = append(fa2ddeLeftOut, struct{ reason, routes string }{"it acts only on archived workspaces that the caller operates", `
		GET /v1/archived-workspaces
		POST /v1/archived-workspaces/{workspace_id}/restore`})
}

// TestWorkspaceArchive drives the archive through the full router and the
// agent connection. Each refusal during the archive is compared with the
// answer of the same request before the archive and after the restore.
func TestWorkspaceArchive(t *testing.T) {
	t.Run("Routes", testArchiveRoutes)
	t.Run("Confirm", testArchiveConfirm)
	t.Run("Restore", testArchiveRestore)
	t.Run("RestoreConfig", testArchiveRestoreConfig)
	t.Run("Claim", testArchiveClaim)
	t.Run("Cache", testArchiveCache)
	t.Run("Open", testArchiveOpen)
	t.Run("Creator", testArchiveCreator)
	t.Run("Credentials", testArchiveCredentials)
}

const (
	archivePath        = "/v1/workspaces/alpha/archive"
	archivePreviewPath = "/v1/workspaces/alpha/archive-preview"
	archivedListPath   = "/v1/archived-workspaces"
	archiveRestorePath = "/v1/archived-workspaces/alpha/restore"
	archiveBody        = `{"name":"alpha"}`
)

type archiveHarness struct{ *forumHarness }

func newArchiveHarness(t *testing.T) archiveHarness {
	t.Helper()
	h := archiveHarness{newMCPForumHarness(t)}
	h.server.Deployment = &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}
	h.handler = h.server.Handler()
	return h
}

func (h archiveHarness) archive() {
	h.t.Helper()
	h.want(http.StatusOK, h.operator(), http.MethodPost, archivePath, archiveBody)
}

func (h archiveHarness) restore() {
	h.t.Helper()
	h.want(http.StatusOK, h.operator(), http.MethodPost, archiveRestorePath, "")
}

func (h archiveHarness) archived() bool {
	h.t.Helper()
	archived, err := h.st.WorkspaceArchived(h.t.Context(), "alpha")
	requireOKHTTP(h.t, err)
	return archived
}

func (h archiveHarness) cycle(probe func(phase string, archived bool)) {
	h.t.Helper()
	probe("before the archive", false)
	h.archive()
	probe("during the archive", true)
	h.restore()
	probe("after the restore", false)
}

// events counts the archive events of alpha.
func (h archiveHarness) events() int {
	h.t.Helper()
	events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), "")
	requireOKHTTP(h.t, err)
	count := 0
	for _, event := range events {
		if event.Kind == store.WorkspaceArchivedEvent || event.Kind == store.WorkspaceRestoredEvent {
			count++
		}
	}
	return count
}

func requireWorkspaceMissing(t *testing.T, what string, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() || response.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode {
		t.Fatalf("%s: status=%d body=%s, want the workspace 404", what, response.Code, response.Body)
	}
}

// failingArchive is a backend whose archive methods fail with a text that no
// answer may show.
type failingArchive struct{ store.Backend }

var errArchiveStore = errors.New("driver text that stays private")

func (failingArchive) ArchiveWorkspace(context.Context, string, string) (store.WorkspaceArchiveState, error) {
	return store.WorkspaceArchiveState{}, errArchiveStore
}
func (failingArchive) RestoreWorkspace(context.Context, string) (store.WorkspaceArchiveState, error) {
	return store.WorkspaceArchiveState{}, errArchiveStore
}
func (failingArchive) ListArchivedWorkspaces(context.Context) ([]store.ArchivedWorkspace, error) {
	return nil, errArchiveStore
}
func (failingArchive) WorkspaceArchivePreview(context.Context, string) (store.WorkspaceArchivePreview, error) {
	return store.WorkspaceArchivePreview{}, errArchiveStore
}

func testArchiveRoutes(t *testing.T) {
	type route struct{ method, path, body string }
	workspace := []route{{http.MethodGet, archivePreviewPath, ""}, {http.MethodPost, archivePath, archiveBody}}
	class := []route{{http.MethodGet, archivedListPath, ""}, {http.MethodPost, archiveRestorePath, ""}}
	all := append(slices.Clone(workspace), class...)

	t.Run("credentials", func(t *testing.T) {
		h := newArchiveHarness(t)
		session := h.session("operator@example.test")
		for _, r := range all {
			for name, token := range map[string]string{"none": "", "unknown": "cv_pat_unknown", "OAuth": "cv_oat_0123456789abcdef_0123456789abcdef", "environment key": "cv_env_envkey_unknown_unknown", "Companion": h.companion} {
				if got := h.do(token, r.method, r.path, r.body); got.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s with %s credential: status=%d body=%s, want 401", r.method, r.path, name, got.Code, got.Body)
				}
			}
			if r.method != http.MethodPost {
				continue
			}
			for name, header := range map[string]map[string]string{"no proof": nil, "no origin": {"X-Conveyor-CSRF": "1"}, "foreign origin": {"X-Conveyor-CSRF": "1", "Origin": "https://elsewhere.test"}} {
				if got := h.doSession(session, r.method, r.path, r.body, header); got.Code != http.StatusForbidden {
					t.Fatalf("%s %s by a session with %s: status=%d body=%s, want 403", r.method, r.path, name, got.Code, got.Body)
				}
			}
		}
		if h.archived() || h.events() != 0 {
			t.Fatal("a refused credential archived the workspace")
		}
		// The same session passes with its proof on each route.
		proof := map[string]string{"X-Conveyor-CSRF": "1", "Origin": oauthTestIssuer}
		for _, r := range all {
			if got := h.doSession(session, r.method, r.path, r.body, proof); got.Code != http.StatusOK {
				t.Fatalf("%s %s by a proven session: status=%d body=%s", r.method, r.path, got.Code, got.Body)
			}
		}
	})

	t.Run("one refusal", func(t *testing.T) {
		h := newArchiveHarness(t)
		people := map[string]string{"viewer": h.tokens[core.WorkspaceRoleViewer], "executor": h.tokens[core.WorkspaceRoleExecutor], "contributor": h.tokens[core.WorkspaceRoleContributor], "maintainer": h.tokens[core.WorkspaceRoleMaintainer], "non-member": h.foreign}
		h.cycle(func(phase string, archived bool) {
			for name, token := range people {
				for _, r := range append(slices.Clone(workspace), route{http.MethodPost, archiveRestorePath, ""}, route{http.MethodPost, archivePath, `{`}, route{http.MethodPost, archivePath, strings.Repeat(" ", accountRouteBodyLimit+1)}) {
					requireWorkspaceMissing(t, fmt.Sprintf("%s: %s %s by the %s", phase, r.method, r.path, name), h.do(token, r.method, r.path, r.body))
				}
			}
			// The operator gets the same bytes for an unknown workspace, and for
			// the right one in the wrong state.
			for _, r := range []route{{http.MethodGet, "/v1/workspaces/unknown/archive-preview", ""}, {http.MethodPost, "/v1/workspaces/unknown/archive", archiveBody}, {http.MethodPost, "/v1/archived-workspaces/unknown/restore", ""}} {
				requireWorkspaceMissing(t, phase+": "+r.path, h.do(h.operator(), r.method, r.path, r.body))
			}
			if archived {
				for _, r := range workspace {
					requireWorkspaceMissing(t, phase+": "+r.path, h.do(h.operator(), r.method, r.path, r.body))
				}
			} else {
				requireWorkspaceMissing(t, phase+": "+archiveRestorePath, h.do(h.operator(), http.MethodPost, archiveRestorePath, ""))
			}
			if h.archived() != archived {
				t.Fatalf("%s: a refused request changed the state", phase)
			}
		})
		if got := h.events(); got != 2 {
			t.Fatalf("archive events=%d, want one archive and one restore", got)
		}
	})

	t.Run("selectors", func(t *testing.T) {
		h := newArchiveHarness(t)
		send := func(r route, header string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			request.Header.Set("Authorization", "Bearer "+h.operator())
			if header != "" {
				request.Header.Set("X-Workspace-ID", header)
			}
			response := httptest.NewRecorder()
			h.handler.ServeHTTP(response, request)
			return response
		}
		for _, r := range []route{workspace[0], workspace[1], class[1]} {
			byQuery := r
			byQuery.path += "?workspace_id=beta"
			for name, got := range map[string]*httptest.ResponseRecorder{"query": send(byQuery, ""), "header": send(r, "beta")} {
				if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `"error":"workspace_conflict"`) {
					t.Fatalf("%s with another workspace in the %s: status=%d body=%s, want 400", r.path, name, got.Code, got.Body)
				}
			}
			same := r
			same.path += "?workspace_id=alpha"
			if got := send(same, "alpha"); got.Code != http.StatusOK {
				t.Fatalf("%s with the same workspace three times: status=%d body=%s", r.path, got.Code, got.Body)
			}
		}
	})

	t.Run("failing store", func(t *testing.T) {
		h := newArchiveHarness(t)
		h.server.Workspaces = failingArchive{h.st}
		h.handler = h.server.Handler()
		for _, r := range all {
			got := h.do(h.operator(), r.method, r.path, r.body)
			if got.Code != http.StatusInternalServerError || got.Body.String() != "internal server error\n" {
				t.Fatalf("%s %s on a failing store: status=%d body=%s, want a generic 500", r.method, r.path, got.Code, got.Body)
			}
		}
		// A server whose registry has no archive state, or that has no registry
		// at all, never admits these routes.
		for name, registry := range map[string]store.WorkspaceControlStore{"no archive state": boundsPlainRegistry{h.st}, "no registry": nil} {
			h.server.Workspaces = registry
			h.handler = h.server.Handler()
			for _, r := range all {
				requireWorkspaceMissing(t, name+": "+r.path, h.do(h.operator(), r.method, r.path, r.body))
			}
		}
	})

	t.Run("answers", func(t *testing.T) {
		h := newArchiveHarness(t)
		h.claim(h.users[core.WorkspaceRoleOperator], "", "live-session")
		h.queuedOrder(core.StageImplement, "")
		h.claimIn("beta", h.betaUser, "", "beta-session")
		preview := h.do(h.operator(), http.MethodGet, archivePreviewPath, "")
		if preview.Code != http.StatusOK || strings.TrimSpace(preview.Body.String()) != `{"unfinished_tasks":2,"live_claims":1}` {
			t.Fatalf("preview: status=%d body=%s", preview.Code, preview.Body)
		}
		if got := h.do(h.operator(), http.MethodGet, archivedListPath, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `[]` {
			t.Fatalf("the empty archived list: status=%d body=%s, want []", got.Code, got.Body)
		}
		before := time.Now().UTC().Add(-time.Second)
		answer := h.want(http.StatusOK, h.operator(), http.MethodPost, archivePath, archiveBody)
		operator := h.users[core.WorkspaceRoleOperator]
		at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(answer["archived_at"]))
		if err != nil || at.Before(before) || at.Location() != time.UTC || len(answer) != 4 || answer["id"] != "alpha" || answer["archived"] != true || answer["archived_by"] != operator {
			t.Fatalf("archive answer = %v err=%v", answer, err)
		}
		// Two more archived workspaces of the same operator show the page rules.
		ctx := store.WithActor(store.WithCredential(h.t.Context(), core.AuthenticatedCredential{ID: "operator", OwnerUserID: operator, Kind: core.CredentialUser}), store.Actor{ID: store.UserActorID(operator), Role: core.ActorUser})
		for id, name := range map[string]string{"zeta": "Zeta", "quiet": "Beta quiet"} {
			_, err := h.st.CreateWorkspace(ctx, id, name, &config.Config{Workspace: id})
			requireOKHTTP(t, err)
			_, err = h.st.ArchiveWorkspace(ctx, id, name)
			requireOKHTTP(t, err)
		}
		list := func(query string) (*httptest.ResponseRecorder, []string) {
			got := h.do(h.operator(), http.MethodGet, archivedListPath+query, "")
			var rows []map[string]any
			if got.Code == http.StatusOK {
				requireOKHTTP(t, json.Unmarshal(got.Body.Bytes(), &rows))
			}
			var ids []string
			for _, row := range rows {
				if len(row) != 5 || row["archived_by"] != operator || row["archived_by_name"] != "Name operator" || !strings.HasSuffix(fmt.Sprint(row["archived_at"]), "Z") {
					t.Fatalf("archived row = %v, want five fields with the person's ID, name, and a UTC time", row)
				}
				ids = append(ids, fmt.Sprint(row["id"]))
			}
			return got, ids
		}
		if got, ids := list(""); !slices.Equal(ids, []string{"alpha", "quiet", "zeta"}) || got.Header().Get("X-Conveyor-Total") != "" {
			t.Fatalf("archived list = %v headers=%v", ids, got.Header())
		}
		if got, ids := list("?limit=1&offset=1"); !slices.Equal(ids, []string{"quiet"}) || got.Header().Get("X-Conveyor-Total") != "3" || got.Header().Get("X-Conveyor-Limit") != "1" || got.Header().Get("X-Conveyor-Offset") != "1" {
			t.Fatalf("archived page = %v headers=%v", ids, got.Header())
		}
		if got, _ := list("?limit=0"); got.Code != http.StatusBadRequest {
			t.Fatalf("a bad page: status=%d body=%s, want 400", got.Code, got.Body)
		}
		if got := h.do(h.operator(), http.MethodPost, archiveRestorePath, `{"id":"alpha"}`); got.Code != http.StatusBadRequest || !h.archived() {
			t.Fatalf("a restore with a body: status=%d body=%s archived=%t, want 400 and no change", got.Code, got.Body, h.archived())
		}
		if got := h.do(h.operator(), http.MethodPost, archiveRestorePath, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"id":"alpha","archived":false}` {
			t.Fatalf("restore: status=%d body=%s", got.Code, got.Body)
		}
	})
}

func testArchiveConfirm(t *testing.T) {
	h := newArchiveHarness(t)
	for _, body := range []string{`{"name":"Alpha"}`, `{"name":" alpha"}`, `{"name":"alpha "}`, `{"name":"beta"}`, `{"name":""}`, `{}`} {
		got := h.do(h.operator(), http.MethodPost, archivePath, body)
		if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `"error":"workspace_name_mismatch"`) || got.Header().Get(refusalErrorCodeHeader) != workspaceNameMismatchCode {
			t.Fatalf("the typed name %s: status=%d body=%s, want 400 workspace_name_mismatch", body, got.Code, got.Body)
		}
	}
	for _, body := range []string{``, `{`, `{"name":"alpha","force":true}`, `{"name":"alpha"} {}`} {
		if got := h.do(h.operator(), http.MethodPost, archivePath, body); got.Code != http.StatusBadRequest {
			t.Fatalf("the body %q: status=%d body=%s, want 400", body, got.Code, got.Body)
		}
	}
	if h.archived() || h.events() != 0 {
		t.Fatalf("a wrong name archived the workspace: archived=%t events=%d", h.archived(), h.events())
	}
	h.archive()
	if !h.archived() || h.events() != 1 {
		t.Fatalf("the exact name: archived=%t events=%d, want one archive", h.archived(), h.events())
	}
	requireWorkspaceMissing(t, "a second archive", h.do(h.operator(), http.MethodPost, archivePath, archiveBody))
	if h.events() != 1 {
		t.Fatalf("a second archive recorded an event: %d", h.events())
	}
}

func testArchiveRestore(t *testing.T) {
	h := newArchiveHarness(t)
	_, second := h.member("second-operator@example.test", "Second", "alpha", core.WorkspaceRoleOperator)
	list := func(token string) string {
		t.Helper()
		got := h.do(token, http.MethodGet, archivedListPath, "")
		if got.Code != http.StatusOK {
			t.Fatalf("archived list: status=%d body=%s", got.Code, got.Body)
		}
		return strings.TrimSpace(got.Body.String())
	}
	h.archive()
	for name, token := range map[string]string{"maintainer": h.tokens[core.WorkspaceRoleMaintainer], "contributor": h.tokens[core.WorkspaceRoleContributor], "viewer": h.tokens[core.WorkspaceRoleViewer], "non-member": h.foreign, "deployment owner": "forum-owner-token"} {
		if got := list(token); got != `[]` {
			t.Fatalf("the %s sees another person's row: %s, want []", name, got)
		}
		requireWorkspaceMissing(t, "a restore by the "+name, h.do(token, http.MethodPost, archiveRestorePath, ""))
	}
	if !h.archived() {
		t.Fatal("a refused restore made the workspace live")
	}
	if got := list(second); !strings.Contains(got, `"id":"alpha"`) || !strings.Contains(got, `"archived_by_name":"Name operator"`) {
		t.Fatalf("a second operator's list = %s, want the workspace and the person who archived it", got)
	}
	h.want(http.StatusOK, second, http.MethodPost, archiveRestorePath, "")
	requireWorkspaceMissing(t, "a second restore", h.do(second, http.MethodPost, archiveRestorePath, ""))
	if h.archived() || h.events() != 2 {
		t.Fatalf("archived=%t events=%d after the restore, want live and two events", h.archived(), h.events())
	}
}

// testArchiveClaim holds a live claim across an archive. The session and its
// client token are no credential, so the next call of each kind is refused.
func testArchiveClaim(t *testing.T) {
	h := newArchiveHarness(t)
	user := h.users[core.WorkspaceRoleExecutor]
	token := h.tokens[core.WorkspaceRoleExecutor]
	order := h.claim(user, "", "executor-session")
	companionOrder := h.claim(h.users[core.WorkspaceRoleOperator], h.companionID, "companion-session")
	args := func(workspace string, order core.WorkOrder, session string, extra map[string]any) map[string]any {
		out := map[string]any{"workspace_id": workspace, "work_order_id": order.ID, "session_id": session}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	tools := map[string]map[string]any{
		"renew_work_order": {"lease_seconds": 900}, "report_progress": {"message": "Still working."}, "get_work_order": nil,
		"report_usage": {"tokens_in": 1, "tokens_out": 1},
	}
	h.cycle(func(phase string, archived bool) {
		for name, extra := range tools {
			got := h.mcpCall(token, name, args("alpha", order, "executor-session", extra))
			if !archived {
				if got.status != http.StatusOK || got.isError {
					t.Fatalf("%s: %s = %+v, want the live claim to pass", phase, name, got)
				}
				continue
			}
			unknown := h.mcpCall(token, name, args("unknown", order, "executor-session", extra))
			if !got.isError || got.text != unknown.text || !strings.Contains(got.text, workspaceNotFoundCode) {
				t.Fatalf("%s: the claim's next call passed: %s = %+v, want the answer for an unknown workspace %q", phase, name, got, unknown.text)
			}
			// The Companion's own token is refused before any tool runs.
			if got := h.mcpCall(h.companion, name, args("alpha", companionOrder, "companion-session", extra)); got.status != http.StatusUnauthorized {
				t.Fatalf("%s: the Companion's %s = %+v, want 401", phase, name, got)
			}
		}
		rest := h.do(token, http.MethodPost, "/v1/work-orders/"+order.ID+"/context-refresh", `{"workspace_id":"alpha","session_id":"executor-session"}`)
		if archived {
			requireWorkspaceMissing(t, phase+": the REST call of the claim", rest)
		} else if rest.Code != http.StatusOK {
			t.Fatalf("%s: the REST call of the claim: status=%d body=%s", phase, rest.Code, rest.Body)
		}
		if stored := h.order(order.ID); stored.State != core.WorkOrderClaimed || stored.SessionID != "executor-session" {
			t.Fatalf("%s: the stored claim = %+v, want it kept", phase, stored)
		}
	})
	if got := h.mcpCall(h.companion, "renew_work_order", args("alpha", companionOrder, "companion-session", nil)); got.status != http.StatusOK || got.isError {
		t.Fatalf("the Companion's renewal after the restore = %+v", got)
	}
}

// testArchiveCache asks for answers that a cache could give without a new
// check: a conditional read, a saved page, and lists that hold the workspace.
func testArchiveCache(t *testing.T) {
	h := newArchiveHarness(t)
	viewer := h.tokens[core.WorkspaceRoleViewer]
	order := h.claim(h.users[core.WorkspaceRoleExecutor], "", "cache-session")
	h.queuedOrder(core.StageImplement, "")
	_, err := h.st.GrantWorkspaceRole(h.ownerTx, "viewer@example.test", "beta", core.WorkspaceRoleViewer)
	requireOKHTTP(t, err)
	get := func(path, tag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+viewer)
		if tag != "" {
			request.Header.Set("If-None-Match", tag)
		}
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}
	conditional := map[string]string{}
	for _, path := range []string{"/v1/tasks/" + order.TaskID + "/events?workspace_id=alpha", "/v1/board?workspace_id=alpha", "/v1/tasks/" + order.TaskID + "/next-action?workspace_id=alpha"} {
		first := get(path, "")
		if first.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, first.Code, first.Body)
		}
		if tag := first.Header().Get("ETag"); tag != "" {
			conditional[path] = tag
		}
	}
	events := "/v1/tasks/" + order.TaskID + "/events?workspace_id=alpha"
	if conditional[events] == "" || len(conditional) < 2 {
		t.Fatalf("conditional reads = %v, want the event page and another", conditional)
	}
	page := func(tool, workspace, snapshot string) mcpAnswer {
		args := map[string]any{"workspace_id": workspace, "limit": 1}
		if snapshot != "" {
			args["snapshot"], args["offset"] = snapshot, 1
		}
		return h.mcpCall(viewer, tool, args)
	}
	snapshot := func(tool, workspace string) string {
		var decoded struct {
			Snapshot string `json:"snapshot"`
			Total    int    `json:"total"`
		}
		answer := page(tool, workspace, "")
		if err := json.Unmarshal([]byte(answer.text), &decoded); err != nil || decoded.Snapshot == "" || decoded.Total < 2 {
			t.Fatalf("%s in %s = %+v err=%v, want a saved page of two rows", tool, workspace, answer, err)
		}
		return decoded.Snapshot
	}
	tasks, workspaces := snapshot("list_tasks", "alpha"), snapshot("list_workspaces", "beta")
	hidden := []string{"/v1/workspaces/alpha", "/v1/workspaces/alpha/config", "/v1/workspaces/alpha/members", "/v1/tasks?workspace_id=alpha", "/v1/tasks/" + order.TaskID + "?workspace_id=alpha", "/v1/workspaces/alpha/forum/threads", "/v1/me?workspace_id=alpha"}
	h.cycle(func(phase string, archived bool) {
		for path, tag := range conditional {
			got := get(path, tag)
			if archived {
				requireWorkspaceMissing(t, phase+": the conditional read "+path, got)
				continue
			}
			// The event page is the one whose rows nothing here changes.
			if path == events && got.Code != http.StatusNotModified {
				t.Fatalf("%s: %s: status=%d, want 304", phase, path, got.Code)
			}
		}
		for _, path := range hidden {
			got, unknown := get(path, ""), get(strings.ReplaceAll(path, "alpha", "unknown"), "")
			if archived {
				if got.Code != http.StatusNotFound || got.Body.String() != unknown.Body.String() || got.Code != unknown.Code {
					t.Fatalf("%s: %s: status=%d body=%s, want the answer for an unknown workspace %d %s", phase, path, got.Code, got.Body, unknown.Code, unknown.Body)
				}
			} else if got.Code != http.StatusOK {
				t.Fatalf("%s: %s: status=%d body=%s", phase, path, got.Code, got.Body)
			}
		}
		if got := page("list_tasks", "alpha", tasks); got.isError != archived || archived && !strings.Contains(got.text, workspaceNotFoundCode) {
			t.Fatalf("%s: the saved task page = %+v", phase, got)
		}
		if got := page("list_workspaces", "beta", workspaces); got.isError != archived || archived && got.text != "snapshot unavailable: restart read" {
			t.Fatalf("%s: the saved workspace page = %+v", phase, got)
		}
		fresh := h.mcpCall(viewer, "list_workspaces", map[string]any{"workspace_id": "beta"})
		if fresh.isError || strings.Contains(fresh.text, `"alpha"`) == archived || !strings.Contains(fresh.text, `"beta"`) {
			t.Fatalf("%s: the workspaces of the agent connection = %+v", phase, fresh)
		}
		for _, path := range []string{"/v1/workspaces", "/v1/me/notifications"} {
			if got := get(path, ""); got.Code != http.StatusOK || strings.Contains(got.Body.String(), `"alpha"`) == archived || !strings.Contains(got.Body.String(), `"beta"`) {
				t.Fatalf("%s: %s: status=%d body=%s, want alpha listed=%t beside beta", phase, path, got.Code, got.Body, !archived)
			}
		}
		// A person with one live workspace needs to name none, and a person whose
		// only workspace is archived has none.
		single := h.do(h.tokens[core.WorkspaceRoleMaintainer], http.MethodGet, "/v1/tasks", "")
		if archived && (single.Code != http.StatusConflict || !strings.Contains(single.Body.String(), "workspace_unavailable")) || !archived && single.Code != http.StatusOK {
			t.Fatalf("%s: the implicit workspace: status=%d body=%s", phase, single.Code, single.Body)
		}
	})
}

// archiveStateProbe answers the archive state itself, so a test can change it
// between two steps of one request.
type archiveStateProbe struct {
	store.Backend
	state func(context.Context, string) (bool, error)
}

func (p archiveStateProbe) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	return p.state(ctx, id)
}

// awaitArchiveStore runs onRead once, after the review wait read its events
// for the first time and before it waits.
type awaitArchiveStore struct {
	store.Backend
	onRead func()
}

func (s *awaitArchiveStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := s.Backend.ListCompactEvents(ctx, taskID)
	if run := s.onRead; run != nil {
		s.onRead = nil
		run()
	}
	return events, err
}

type archivingPlanningAgent struct {
	before func()
	err    error
}

func (a archivingPlanningAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	a.before()
	if a.err != nil {
		return inprocess.Result{}, a.err
	}
	return inprocess.Result{Output: `{"response_text":"A private answer.","tool_calls":[]}`}, nil
}

// hookedRecorder runs after with each chunk that was written.
type hookedRecorder struct {
	*httptest.ResponseRecorder
	after func(written string)
}

func (r *hookedRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(p)
	r.after(string(p))
	return n, err
}

// pausedWriter holds its first write until resume closes, as a slow client
// does, and keeps every frame.
type pausedWriter struct {
	writing, resume chan struct{}
	frames          []string
}

func (w *pausedWriter) Write(p []byte) (int, error) {
	if len(w.frames) == 0 {
		close(w.writing)
		<-w.resume
	}
	w.frames = append(w.frames, string(p))
	return len(p), nil
}

// countedEventPages counts the event pages that a stream reads.
type countedEventPages struct {
	taskEventStreamReader
	reads int
}

func (c *countedEventPages) ReadTaskEventStream(ctx context.Context, query store.TaskEventStreamQuery) (store.TaskEventStreamPage, error) {
	c.reads++
	return c.taskEventStreamReader.ReadTaskEventStream(ctx, query)
}

// testArchivePausedFrame changes the workspace while the first of two frames
// is held up in its write. Both events are in one page, or each in its own.
func testArchivePausedFrame(t *testing.T) {
	for _, pageSize := range []int{2, 1} {
		for _, change := range []string{"none", "archive", "unreadable state"} {
			t.Run(fmt.Sprintf("page of %d, %s", pageSize, change), func(t *testing.T) {
				h := newArchiveHarness(t)
				ctx := store.WithWorkspace(h.system, "alpha")
				const taskID = "paused-task"
				requireOKHTTP(t, h.st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "alpha", Repo: "app", State: core.TaskRunning, CreatedAt: time.Now().UTC()}))
				events, err := h.st.ListEvents(ctx, taskID)
				requireOKHTTP(t, err)
				for len(events) < 2 {
					requireOKHTTP(t, h.st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "archive.paused"}))
					events, err = h.st.ListEvents(ctx, taskID)
					requireOKHTTP(t, err)
				}
				if len(events) != 2 {
					t.Fatalf("the task has %d events, want two", len(events))
				}
				var readErr error
				h.server.Workspaces = archiveStateProbe{h.st, func(ctx context.Context, id string) (bool, error) {
					if readErr != nil {
						return false, readErr
					}
					return h.st.WorkspaceArchived(ctx, id)
				}}
				pages := &countedEventPages{taskEventStreamReader: h.st}
				stream := newTaskEventStream(pages, taskID, h.server.mcpReadRedactor)
				stream.pageSize, stream.admit = pageSize, h.server.requireOpenWorkspace
				out := &pausedWriter{writing: make(chan struct{}), resume: make(chan struct{})}
				done := make(chan error, 1)
				go func() { done <- stream.poll(ctx, out) }()
				limit := time.After(10 * time.Second)
				select {
				case <-out.writing:
				case err := <-done:
					t.Fatalf("the poll ended before its first write: %v", err)
				case <-limit:
					t.Fatal("the poll never reached its first write")
				}
				switch change {
				case "archive":
					h.archive()
				case "unreadable state":
					readErr = errArchiveStore
				}
				close(out.resume)
				select {
				case err = <-done:
				case <-limit:
					t.Fatal("the poll never ended")
				}
				if change == "none" {
					// Every event arrives once and in order, over as many pages
					// as the page size needs.
					if err != nil || len(out.frames) != 2 || pages.reads < 3-pageSize {
						t.Fatalf("a live workspace: frames=%q pages=%d err=%v, want both frames", out.frames, pages.reads, err)
					}
					for i, event := range events {
						if !strings.Contains(out.frames[i], fmt.Sprintf(`"id":%d,`, event.ID)) {
							t.Fatalf("frame %d = %q, want event %d", i, out.frames[i], event.ID)
						}
					}
					return
				}
				if len(out.frames) != 1 {
					t.Fatalf("a second frame was sent after the change: %q", out.frames)
				}
				if pages.reads != 1 {
					t.Fatalf("event pages read=%d, want no page read after the change", pages.reads)
				}
				want := errWorkspaceNotVisible
				if change == "archive" && !errors.Is(err, want) || change != "archive" && !errors.Is(err, errTaskEventStreamRead) {
					t.Fatalf("the poll ended with %v after the change", err)
				}
			})
		}
	}
}

func testArchiveOpen(t *testing.T) {
	// openStream opens path as the viewer and hands over its frames one by one.
	openStream := func(t *testing.T, h archiveHarness, path string) *notifyConnection {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		request := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+h.tokens[core.WorkspaceRoleViewer])
		connection := &notifyConnection{recorder: newSSERecorder(), cancel: cancel, done: make(chan struct{})}
		go func() {
			h.handler.ServeHTTP(connection.recorder, request)
			close(connection.done)
		}()
		return connection
	}
	frame := func(t *testing.T, connection *notifyConnection, want string) {
		t.Helper()
		select {
		case got := <-connection.recorder.flushes:
			if !strings.Contains(got, want) {
				t.Fatalf("frame=%q, want %q", got, want)
			}
		case <-connection.done:
			t.Fatalf("the stream ended with status %d before the frame %q", connection.recorder.code, want)
		}
	}
	// ends requires the stream to end by itself with no further frame but want.
	ends := func(t *testing.T, connection *notifyConnection, taskID, want string) {
		t.Helper()
		// The request has no deadline of its own, so only the archive can end
		// it, and a stream that stays open fails here.
		var frames []string
		limit := time.After(10 * time.Second)
		for {
			select {
			case got := <-connection.recorder.flushes:
				frames = append(frames, got)
				if strings.Contains(got, taskID) {
					t.Fatalf("protected ID emitted after the archive: %q", got)
				}
				if len(frames) > 3 {
					t.Fatalf("frames after the archive: %q", frames)
				}
			case <-limit:
				t.Fatalf("the stream stays open after the archive, with frames %q", frames)
			case <-connection.done:
				if got := strings.Join(frames, ""); got != want {
					t.Fatalf("frames after the archive: %q, want %q", got, want)
				}
				return
			}
		}
	}
	setup := func(t *testing.T) (archiveHarness, string, func(string)) {
		h := newArchiveHarness(t)
		taskID := h.queuedOrder(core.StageImplement, "").TaskID
		return h, taskID, func(kind string) {
			t.Helper()
			requireOKHTTP(t, h.st.AppendEvent(store.WithWorkspace(h.system, "alpha"), core.Event{TaskID: taskID, Kind: kind}))
		}
	}
	streams := []struct {
		name string
		path func(taskID string) string
		// open is what the stream sends before anything changes, and changed
		// what it sends for one more event.
		open, changed func(taskID string) string
	}{
		{"workspace", func(string) string { return "/v1/workspaces/alpha/changes" }, func(string) string { return "event: ready" }, func(id string) string { return id }},
		{"notify", func(id string) string { return "/v1/tasks/" + id + "/events/stream?mode=notify&workspace_id=alpha" }, func(string) string { return "event: ready" }, func(string) string { return "event: activity" }},
		{"task", func(id string) string { return "/v1/tasks/" + id + "/events/stream?workspace_id=alpha" }, func(id string) string { return id }, func(string) string { return "archive.control" }},
	}
	for _, s := range streams {
		t.Run(s.name, func(t *testing.T) {
			h, taskID, commit := setup(t)
			connection := openStream(t, h, s.path(taskID))
			frame(t, connection, s.open(taskID))
			commit("archive.control")
			frame(t, connection, s.changed(taskID))
			h.archive()
			commit("archive.hidden")
			ends(t, connection, taskID, "")
			// A new stream is refused, and the restore admits one again.
			refused := openStream(t, h, s.path(taskID))
			<-refused.done
			if refused.recorder.code != http.StatusNotFound {
				t.Fatalf("a new stream during the archive: status=%d, want 404", refused.recorder.code)
			}
			h.restore()
			again := openStream(t, h, s.path(taskID))
			frame(t, again, s.open(taskID))
			again.close()
		})
		// A state that cannot be read never counts as live. The client of a task
		// stream learns of the failure by the usual error frame, without the
		// store's text.
		t.Run(s.name+" with an unreadable state", func(t *testing.T) {
			h, taskID, commit := setup(t)
			fail := make(chan struct{})
			h.server.Workspaces = archiveStateProbe{h.st, func(context.Context, string) (bool, error) {
				select {
				case <-fail:
					return false, errArchiveStore
				default:
					return false, nil
				}
			}}
			h.handler = h.server.Handler()
			connection := openStream(t, h, s.path(taskID))
			frame(t, connection, s.open(taskID))
			close(fail)
			commit("archive.hidden")
			want := "event: error\ndata: {}\n\n"
			if s.name == "workspace" {
				want = ""
			}
			ends(t, connection, taskID, want)
		})
	}
	// The archive commits between the read of an event page and its output.
	for _, s := range []struct {
		name  string
		path  func(string) string
		open  func(string) string
		reads int
	}{{streams[1].name, streams[1].path, streams[1].open, 1}, {streams[2].name, streams[2].path, streams[2].open, 2}} {
		t.Run(s.name+" page read before the archive", func(t *testing.T) {
			h, taskID, commit := setup(t)
			armed, checks := make(chan struct{}), 0
			h.server.Workspaces = archiveStateProbe{h.st, func(context.Context, string) (bool, error) {
				select {
				case <-armed:
					checks++
					return checks > s.reads, nil
				default:
					return false, nil
				}
			}}
			h.handler = h.server.Handler()
			connection := openStream(t, h, s.path(taskID))
			frame(t, connection, s.open(taskID))
			close(armed)
			commit("archive.hidden")
			ends(t, connection, taskID, "")
			if checks != s.reads+1 {
				t.Fatalf("state checks=%d, want %d up to the read and one before the output", checks, s.reads)
			}
		})
	}

	t.Run("task frame paused in its write", func(t *testing.T) { testArchivePausedFrame(t) })

	// An archived workspace ends the stream in silence also when the redactor
	// cannot be built, and a live one reports that failure.
	t.Run("task stream without a redactor", func(t *testing.T) {
		for _, archiving := range []bool{false, true} {
			h := newArchiveHarness(t)
			if archiving {
				h.archive()
			}
			pages := &countedEventPages{taskEventStreamReader: h.st}
			stream := newTaskEventStream(pages, "any-task", func(context.Context) (*redact.Redactor, error) { return nil, errArchiveStore })
			stream.admit = h.server.requireOpenWorkspace
			var out strings.Builder
			err := stream.poll(store.WithWorkspace(h.system, "alpha"), &out)
			if errors.Is(err, errWorkspaceNotVisible) != archiving || errors.Is(err, errTaskEventStreamRead) == archiving || out.Len() != 0 || pages.reads != 0 {
				t.Fatalf("archived=%t: err=%v output=%q pages=%d, want the failure reported only in a live workspace", archiving, err, out.String(), pages.reads)
			}
		}
	})

	// The archive commits after the last part of the turn and before the end
	// marker, for a turn that ends well and for one that fails.
	t.Run("planning end marker", func(t *testing.T) {
		for part, failure := range map[string]error{`"type":"finish"}`: nil, `"type":"error"`: errors.New("the model failed")} {
			for _, archiving := range []bool{false, true} {
				h := newArchiveHarness(t)
				h.server.Planning = &planning.Service{Store: h.st, Model: "planner", Prompt: planningHTTPPrompt, Agent: archivingPlanningAgent{func() {}, failure}}
				h.handler = h.server.Handler()
				session := h.want(http.StatusCreated, h.operator(), http.MethodPost, "/v1/planning-sessions?workspace_id=alpha", `{"title":"Plan retries"}`)
				request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/planning-sessions/%v/messages?workspace_id=alpha", session["id"]), strings.NewReader(`{"message":{"role":"user","parts":[{"type":"text","text":"Plan a retry."}]}}`))
				request.Header.Set("Authorization", "Bearer "+h.operator())
				reached := false
				response := &hookedRecorder{httptest.NewRecorder(), func(written string) {
					if !strings.Contains(written, part) {
						return
					}
					reached = true
					if archiving {
						h.archive()
					}
				}}
				h.handler.ServeHTTP(response, request)
				body := response.Body.String()
				if !reached || !strings.Contains(body, part) {
					t.Fatalf("the turn never wrote %s: %s", part, body)
				}
				if strings.Contains(body, "[DONE]") == archiving {
					t.Fatalf("archived after the last part=%t, model failure=%v: body=%s, want an end marker only in a live workspace", archiving, failure, body)
				}
			}
		}
	})

	t.Run("planning", func(t *testing.T) {
		for _, failure := range []error{nil, errors.New("the model failed")} {
			answer := "A private answer."
			if failure != nil {
				answer = "Planning request failed. Please retry."
			}
			for _, archiving := range []bool{false, true} {
				h := newArchiveHarness(t)
				h.server.Planning = &planning.Service{Store: h.st, Model: "planner", Prompt: planningHTTPPrompt, Agent: archivingPlanningAgent{func() {
					if archiving {
						h.archive()
					}
				}, failure}}
				h.handler = h.server.Handler()
				session := h.want(http.StatusCreated, h.operator(), http.MethodPost, "/v1/planning-sessions?workspace_id=alpha", `{"title":"Plan retries"}`)
				got := h.do(h.operator(), http.MethodPost, fmt.Sprintf("/v1/planning-sessions/%v/messages?workspace_id=alpha", session["id"]), `{"message":{"role":"user","parts":[{"type":"text","text":"Plan a retry."}]}}`)
				body := got.Body.String()
				if got.Code != http.StatusOK || !strings.Contains(body, `"type":"start"`) {
					t.Fatalf("planning turn: status=%d body=%s", got.Code, body)
				}
				if answered := strings.Contains(body, answer); answered == archiving || strings.Contains(body, "[DONE]") == archiving {
					t.Fatalf("archived during the turn=%t, model failure=%v: body=%s, want an end of the turn only in a live workspace", archiving, failure, body)
				}
			}
		}
	})

	t.Run("await_review with an unreadable state", func(t *testing.T) {
		h := newArchiveHarness(t)
		order := h.claim(h.users[core.WorkspaceRoleExecutor], "", "await-session")
		var readErr error
		h.server.Workspaces = archiveStateProbe{h.st, func(context.Context, string) (bool, error) { return false, readErr }}
		h.handler = h.server.Handler()
		wait := func() mcpAnswer {
			return h.mcpCall(h.tokens[core.WorkspaceRoleExecutor], "await_review", map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": "await-session", "timeout_seconds": 0.05})
		}
		if got := wait(); got.isError || !strings.Contains(got.text, "pending") {
			t.Fatalf("a readable state = %+v, want the pending answer", got)
		}
		readErr = errArchiveStore
		got := wait()
		if !got.isError || strings.Contains(got.text, "pending") || strings.Contains(got.text, workspaceNotFoundCode) || strings.Contains(got.raw, errArchiveStore.Error()) {
			t.Fatalf("an unreadable state = %+v, want a store failure without the answer or the store's text", got)
		}
	})

	t.Run("await_review", func(t *testing.T) {
		for _, answer := range []string{"approved", "pending"} {
			for _, archiving := range []bool{false, true} {
				h := newArchiveHarness(t)
				user, token := h.users[core.WorkspaceRoleExecutor], h.tokens[core.WorkspaceRoleExecutor]
				order := h.claim(user, "", "await-session")
				ctx := store.WithWorkspace(h.system, "alpha")
				reached := false
				h.server.WorkOrders.Changes = h.st.Changes()
				h.server.WorkOrders.Store = &awaitArchiveStore{h.st, func() {
					reached = true
					if archiving {
						h.archive()
					}
					if answer == "approved" {
						requireOKHTTP(t, h.st.AppendEvent(ctx, core.Event{TaskID: order.TaskID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"verdict": "approved", "review_round": 1}), At: time.Now().Add(time.Second)}))
					}
				}}
				seconds := 20.0
				if answer == "pending" {
					seconds = 0.05
				}
				got := h.mcpCall(token, "await_review", map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": "await-session", "timeout_seconds": seconds})
				if !reached {
					t.Fatalf("the wait never read its task: %+v", got)
				}
				if archiving {
					if !got.isError || !strings.Contains(got.text, workspaceNotFoundCode) || strings.Contains(got.text, answer) {
						t.Fatalf("%s answer after the archive = %+v, want it withheld", answer, got)
					}
				} else if got.isError || !strings.Contains(got.text, answer) {
					t.Fatalf("%s answer in a live workspace = %+v", answer, got)
				}
			}
		}
	})
}

// testArchiveCreator separates the two rights to create a workspace: the owner
// of the deployment keeps it, and an ordinary operator has it only through a
// live workspace.
func testArchiveCreator(t *testing.T) {
	h := newArchiveHarness(t)
	_, control := h.member("control-operator@example.test", "Control", "alpha", core.WorkspaceRoleOperator)
	_, err := h.st.GrantWorkspaceRole(h.ownerTx, "owner@example.test", "alpha", core.WorkspaceRoleOperator)
	requireOKHTTP(t, err)
	const owner = "forum-owner-token"
	ordinary := h.operator()
	old := h.want(http.StatusCreated, ordinary, http.MethodPost, "/v1/tokens", `{"label":"before the archive"}`)["value"].(string)
	create := func(token, id, name string) *httptest.ResponseRecorder {
		return h.do(token, http.MethodPost, "/v1/workspaces", fmt.Sprintf(`{"id":%q,"name":%q}`, id, name))
	}
	may := func(phase, token string, want bool) {
		t.Helper()
		if got := h.want(http.StatusOK, token, http.MethodGet, "/v1/me", "")["can_create_workspaces"]; got != want {
			t.Fatalf("%s: can_create_workspaces=%v, want %t", phase, got, want)
		}
	}
	may("before", ordinary, true)
	if got := create(control, "control", "Control"); got.Code != http.StatusCreated {
		t.Fatalf("creation by an operator of a live workspace: status=%d body=%s", got.Code, got.Body)
	}
	h.archive()
	fresh := h.want(http.StatusCreated, ordinary, http.MethodPost, "/v1/tokens", `{"label":"during the archive"}`)["value"].(string)
	session := h.session("operator@example.test")
	for name, token := range map[string]string{"an older token": old, "a new token": fresh} {
		may(name, token, false)
		requireWorkspaceMissing(t, "creation by an archived-only operator with "+name, create(token, "refused", "Refused"))
	}
	bySession := h.doSession(session, http.MethodPost, "/v1/workspaces", `{"id":"refused","name":"Refused"}`, map[string]string{"X-Conveyor-CSRF": "1", "Origin": oauthTestIssuer})
	requireWorkspaceMissing(t, "creation by an archived-only operator's session", bySession)
	if _, err := h.st.GetWorkspace(h.system, "refused"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused creation stored a workspace: err=%v", err)
	}
	may("the deployment owner", owner, true)
	// An archived workspace keeps its ID and its name.
	for _, taken := range [][2]string{{"alpha", "Something else"}, {"other", "  ALPHA "}} {
		if got := create(owner, taken[0], taken[1]); got.Code != http.StatusConflict {
			t.Fatalf("creation of %q named %q: status=%d body=%s, want 409", taken[0], taken[1], got.Code, got.Body)
		}
	}
	if got := create(owner, "owned", "Owned"); got.Code != http.StatusCreated {
		t.Fatalf("creation by the deployment owner: status=%d body=%s", got.Code, got.Body)
	}
	// The archived-only operator restores the workspace and can create again.
	h.want(http.StatusOK, old, http.MethodPost, archiveRestorePath, "")
	may("after the restore", ordinary, true)
	if got := create(ordinary, "again", "Again"); got.Code != http.StatusCreated {
		t.Fatalf("creation after the restore: status=%d body=%s", got.Code, got.Body)
	}
}

// testArchiveCredentials sends the four credentials that carry no person's
// role through their public routes.
func testArchiveCredentials(t *testing.T) {
	t.Run("environment key", func(t *testing.T) {
		h := newFeedbackHarness(t)
		a := archiveHarness{&forumHarness{t: t, st: h.st, server: h.server, handler: h.handler, tokens: h.tokens}}
		rotated := h.issue(h.environment.ID)
		h.accept(feedbackMinimalSignal)
		h.acceptReport(reportBody(reportEntryJSON("before")))
		stored := h.stored()
		a.archive()
		h.advance(feedbackSignalWindow)
		for path, body := range map[string]string{environmentSignalPath: feedbackMinimalSignal, environmentReportPath: reportBody(reportEntryJSON("during"))} {
			got, unknown := h.do(h.key.Value, http.MethodPost, path, body), h.do(h.key.Value+"x", http.MethodPost, path, body)
			if got.Code != http.StatusUnauthorized || got.Body.String() != unknown.Body.String() {
				t.Fatalf("%s during the archive: status=%d body=%s, want the answer of an unknown key %s", path, got.Code, got.Body, unknown.Body)
			}
		}
		requireOKHTTP(t, h.st.RevokeEnvironmentKey(h.ctx, h.environment.ID, rotated.ID))
		a.restore()
		if after := h.stored(); strings.Contains(after, "during") {
			t.Fatalf("a refused key left a record:\nbefore %s\nafter  %s", stored, after)
		}
		h.accept(feedbackMinimalSignal)
		h.acceptReport(reportBody(reportEntryJSON("after")))
		if got := h.signal(rotated.Value, feedbackMinimalSignal); got.Code != http.StatusUnauthorized {
			t.Fatalf("a key revoked during the archive: status=%d, want 401", got.Code)
		}
	})

	t.Run("reply link", func(t *testing.T) {
		h := newReplyPublicHarness(t, 0, roomy)
		a := archiveHarness{&forumHarness{t: t, st: h.st, server: h.server, handler: h.handler, tokens: h.tokens}}
		lateCrate, late := h.newLink("Late")
		requireReplyStatus(t, "the form before", h.form(""), http.StatusOK)
		requireReplyStatus(t, "the message before", h.send(h.link.Value, "", "Before."), http.StatusAccepted)
		messages := len(h.openedEvents())
		a.archive()
		requireLikeUnclaimed(t, "the form opens during the archive", h.form(""), h.unclaimed())
		requireLikeUnclaimed(t, "the message during the archive", h.send(h.link.Value, "", "During."), h.unclaimed())
		if got := len(h.openedEvents()); got != messages {
			t.Fatalf("messages=%d during the archive, want %d", got, messages)
		}
		_, err := h.st.RevokeReplyLink(h.ctx, lateCrate.ID)
		requireOKHTTP(t, err)
		a.restore()
		requireReplyStatus(t, "the form after", h.form(""), http.StatusOK)
		requireReplyStatus(t, "the message after", h.send(h.link.Value, "", "After."), http.StatusAccepted)
		requireLikeUnclaimed(t, "a link revoked during the archive", h.send(late.Value, "", "Late."), h.unclaimed())
	})

	t.Run("GitHub delivery", func(t *testing.T) {
		h := newArchiveHarness(t)
		app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 7, AppSlug: "conveyor-alpha", ClientID: "client"}, PrivateKey: "archive-app-private-key", WebhookSecret: webhookTestSecret}
		_, err := h.st.StoreWorkspaceGitHubApp(store.WithWorkspace(h.system, "alpha"), "alpha", app)
		requireOKHTTP(t, err)
		applier := &fakeWebhookApplier{}
		h.server.GitHubWebhookApplier = applier
		body := []byte(`{"action":"closed","pull_request":{"number":1}}`)
		signature := signWebhook(webhookTestSecret, body)
		h.cycle(func(phase string, archived bool) {
			before := applier.count()
			for _, event := range []string{"pull_request", "installation"} {
				got := postWebhook(h.server, "alpha", signature, phase+event, event, body)
				if archived {
					unknown := postWebhook(h.server, "unknown", signature, phase+event, event, body)
					if got.Code != http.StatusUnauthorized || got.Body.String() != unknown.Body.String() || !strings.Contains(got.Body.String(), "invalid_signature") {
						t.Fatalf("%s: a signed %s: status=%d body=%s, want the answer for an unknown workspace %s", phase, event, got.Code, got.Body, unknown.Body)
					}
				}
			}
			if archived && applier.count() != before {
				t.Fatalf("%s: a refused delivery reached the applier", phase)
			}
			if !archived && applier.count() == before {
				t.Fatalf("%s: a signed delivery never reached the applier", phase)
			}
		})
		// The delivery that was refused left no receipt, so it is no duplicate.
		if got := postWebhook(h.server, "alpha", signature, "during the archivepull_request", "pull_request", body); got.Code != http.StatusAccepted {
			t.Fatalf("the refused delivery sent again: status=%d body=%s, want 202", got.Code, got.Body)
		}
	})

	// The two credentials of a person on the agent connection stay signed in
	// and reach every live workspace. Only the archived one is hidden.
	t.Run("person on the agent connection", func(t *testing.T) {
		h := newOAuthHarness(t)
		_, pair := h.grant()
		_, err := h.st.CreateWorkspace(store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "member", OwnerUserID: h.member.ID, Kind: core.CredentialUser}),
			store.Actor{ID: store.UserActorID(h.member.ID), Role: core.ActorUser}), "beta", "Beta", &config.Config{Workspace: "beta"})
		requireOKHTTP(t, err)
		act := func(path, body string) {
			t.Helper()
			if got := h.do(oauthRequest{method: http.MethodPost, path: path, body: body, bearer: h.memberPAT}); got.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", path, got.Code, got.Body)
			}
		}
		probe := func(phase string, archived bool) {
			t.Helper()
			for name, bearer := range map[string]string{"OAuth token": pair.AccessToken, "access token": h.memberPAT} {
				for workspace, hidden := range map[string]bool{"alpha": archived, "beta": false} {
					got := h.mcp(bearer, "list_workspaces", map[string]any{"workspace_id": workspace})
					if got.status != http.StatusOK || got.isError != hidden || hidden && got.text != h.mcp(bearer, "list_workspaces", map[string]any{"workspace_id": "unknown"}).text {
						t.Fatalf("%s: the %s in %s = %+v, want hidden=%t", phase, name, workspace, got, hidden)
					}
				}
			}
		}
		probe("before the archive", false)
		act(archivePath, archiveBody)
		probe("during the archive", true)
		act(archiveRestorePath, "")
		probe("after the restore", false)
	})

	t.Run("Companion token", func(t *testing.T) {
		h := newArchiveHarness(t)
		record, doomed := h.createCompanion(h.operator(), "alpha", `{"name":"Doomed","capabilities":["forum_participate"]}`)
		doomedID := fmt.Sprint(record["id"])
		h.cycle(func(phase string, archived bool) {
			for path, call := range map[string]func(string) (int, string){
				"REST": func(token string) (int, string) {
					got := h.do(token, http.MethodGet, "/v1/workspaces/alpha/companions/agents", "")
					return got.Code, got.Body.String()
				},
				"MCP": func(token string) (int, string) {
					got := h.mcpCall(token, "list_subforums", map[string]any{"workspace_id": "alpha"})
					if got.isError {
						t.Fatalf("%s: MCP tool refused: %+v", phase, got)
					}
					if got.status == http.StatusOK {
						return got.status, ""
					}
					return got.status, got.raw
				},
			} {
				status, body := call(h.companion)
				if archived {
					unknownStatus, unknown := call(h.companion + "0")
					if status != http.StatusUnauthorized || status != unknownStatus || body != unknown {
						t.Fatalf("%s: %s: status=%d body=%s, want the answer of an unknown token %d %s", phase, path, status, body, unknownStatus, unknown)
					}
				} else if status != http.StatusOK {
					t.Fatalf("%s: %s: status=%d body=%s", phase, path, status, body)
				}
			}
			if got := h.do(h.betaCompanion, http.MethodGet, "/v1/workspaces/beta/companions/agents", ""); got.Code != http.StatusOK {
				t.Fatalf("%s: a Companion of another workspace: status=%d body=%s", phase, got.Code, got.Body)
			}
			if archived {
				_, err := h.st.RevokeCompanionConnection(store.WithWorkspace(h.system, "alpha"), "alpha", doomedID)
				requireOKHTTP(t, err)
			}
		})
		if got := h.do(doomed, http.MethodGet, "/v1/workspaces/alpha/companions/agents", ""); got.Code != http.StatusUnauthorized {
			t.Fatalf("a token revoked during the archive: status=%d body=%s, want 401", got.Code, got.Body)
		}
	})
}

// testArchiveRestoreConfig restores a workspace whose stored settings this
// server cannot run. The restore is refused with one stable answer, changes
// nothing, and succeeds once the settings load.
func testArchiveRestoreConfig(t *testing.T) {
	h := newArchiveHarness(t)
	secret := "ghp_" + strings.Repeat("aB3", 12)
	// limit is the longest stage this server allows, and replaced stands in for
	// settings that an older release or a hand-made change left in the row.
	limit, replaced, checks := 24*time.Hour, "", 0
	h.server.CheckWorkspaceRestore = func(workspace string, configYAML []byte) error {
		checks++
		if workspace != "alpha" || !bytes.Contains(configYAML, []byte("workspace: alpha\n")) {
			t.Errorf("the check got %q for %q, want the stored settings of alpha", configYAML, workspace)
		}
		if replaced != "" {
			configYAML = []byte(replaced)
		}
		base := *h.server.Deployment
		base.Workspace = workspace
		cfg, err := config.ParseRuntimeWorkspaceDocument(configYAML, &base, "stored workspace config")
		if err != nil {
			return err
		}
		return dispatch.ValidateQueueRescueThreshold(workspace, cfg, limit)
	}
	h.archive()
	requireWorkspaceMissing(t, "a maintainer's restore", h.do(h.tokens[core.WorkspaceRoleMaintainer], http.MethodPost, archiveRestorePath, ""))
	if checks != 0 {
		t.Fatalf("the settings were checked %d times for a person who may not restore", checks)
	}
	list := func() string {
		t.Helper()
		return h.do(h.operator(), http.MethodGet, archivedListPath, "").Body.String()
	}
	archived, events := list(), h.events()
	notices := h.st.Changes().Subscribe("alpha", changes.Workspace)
	defer notices.Close()
	logged, _ := captureCrateLog(t)
	for _, c := range []struct {
		name, reason string
		arrange      func()
	}{
		{"malformed", "stored workspace config", func() { replaced = "schema_version: [" + secret }},
		{"excessive timeout", "must be strictly below rescue threshold", func() { replaced, limit = "", time.Second }},
	} {
		c.arrange()
		logged.Reset()
		got := h.do(h.operator(), http.MethodPost, archiveRestorePath, "")
		if got.Code != http.StatusConflict || got.Header().Get(refusalErrorCodeHeader) != "workspace_settings_not_loaded" {
			t.Fatalf("%s settings: status=%d code=%q body=%s, want 409 workspace_settings_not_loaded", c.name, got.Code, got.Header().Get(refusalErrorCodeHeader), got.Body)
		}
		var answer map[string]string
		requireOKHTTP(t, json.Unmarshal(got.Body.Bytes(), &answer))
		if want := map[string]string{"error": "workspace_settings_not_loaded", "message": "The workspace was not restored and stays archived. Its settings do not load on this server. The person who runs the server has to look at the server log."}; !reflect.DeepEqual(answer, want) {
			t.Fatalf("%s settings: answer=%v, want %v", c.name, answer, want)
		}
		if line := logged.String(); strings.Count(line, "\n") != 1 || !strings.Contains(line, "workspace=alpha") || !strings.Contains(line, c.reason) || strings.Contains(line, secret) {
			t.Fatalf("%s settings: log=%q, want one line with the workspace and the reason and no secret", c.name, line)
		}
		if !h.archived() || h.events() != events || list() != archived {
			t.Fatalf("%s settings: 409 leaves active row or event: archived=%t events=%d list=%s", c.name, h.archived(), h.events(), list())
		}
		select {
		case notice := <-notices.C():
			t.Fatalf("%s settings: the refusal raised %+v", c.name, notice)
		default:
		}
	}
	limit = 24 * time.Hour
	h.restore()
	if h.archived() || h.events() != events+1 || checks != 3 {
		t.Fatalf("after the correction: archived=%t events=%d checks=%d, want live, %d, and 3", h.archived(), h.events(), checks, events+1)
	}
	select {
	case <-notices.C():
	default:
		t.Fatal("the restore raised no notice")
	}
	// A failure of the store itself is no refusal of the settings.
	h.archive()
	h.server.Workspaces = failingArchive{h.st}
	if got := h.do(h.operator(), http.MethodPost, archiveRestorePath, ""); got.Code != http.StatusInternalServerError || strings.Contains(got.Body.String(), "workspace_settings_not_loaded") {
		t.Fatalf("a failed store: status=%d body=%s, want the usual 500", got.Code, got.Body)
	}
}

// archiveAtCheck is a live workspace until its state is read for the nth time.
// That read waits for the archive, which commits before it answers.
type archiveAtCheck struct {
	store.Backend
	mu     sync.Mutex
	left   int
	state  store.WorkspaceRunState
	asked  chan struct{}
	commit chan struct{}
}

func newArchiveAtCheck(backend store.Backend) *archiveAtCheck {
	return &archiveAtCheck{Backend: backend, asked: make(chan struct{}, 1), commit: make(chan struct{})}
}

// at makes the nth next state read the one that the archive overtakes.
func (a *archiveAtCheck) at(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.left = n
}

// set archives or restores the workspace. A restore raises its count.
func (a *archiveAtCheck) set(archived bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Archived && !archived {
		a.state.Restores++
	}
	a.state.Archived = archived
}

func (a *archiveAtCheck) cycle() {
	a.set(true)
	a.set(false)
}

func (a *archiveAtCheck) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	states, err := a.WorkspaceRunStates(ctx, id)
	return states[id].Archived, err
}

func (a *archiveAtCheck) WorkspaceRunStates(_ context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	states := map[string]store.WorkspaceRunState{}
	for _, id := range ids {
		if states[id] = (store.WorkspaceRunState{}); id == "alpha" {
			states[id] = a.read()
		}
	}
	return states, nil
}

func (a *archiveAtCheck) read() store.WorkspaceRunState {
	a.mu.Lock()
	a.left--
	overtaken := a.left == 0
	a.mu.Unlock()
	if overtaken {
		a.asked <- struct{}{}
		<-a.commit
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

// overtake changes the workspace while the background work reads its state.
func (a *archiveAtCheck) overtake(t *testing.T, change func()) {
	t.Helper()
	select {
	case <-a.asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the background work did not check the workspace")
	}
	change()
	a.commit <- struct{}{}
}

// enqueueFeedbackSignal hands over a signal as the signal route does once it has
// answered.
func (s *Server) enqueueFeedbackSignal(workspace string, signal store.FeedbackSignal) {
	if jobs, accepted := s.acceptFeedbackJobs(workspace); accepted {
		jobs.processSignal(workspace, signal)
	}
}

// detachedReader counts the reads that a background notification starts with.
type detachedReader struct {
	store.Backend
	reads atomic.Int32
}

func (r *detachedReader) ReadFeedbackReports(ctx context.Context, ids []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	r.reads.Add(1)
	return r.Backend.ReadFeedbackReports(ctx, ids)
}

func (r *detachedReader) CrateNames(context.Context, []string) (map[string]string, error) {
	r.reads.Add(1)
	return map[string]string{"crate": "Crate"}, nil
}

// Work that a request left in the background starts nothing once an archive
// committed, even when it was already queued. Each kind first runs in the live
// workspace, and runs again after the restore.
func TestArchiveDetachedWork(t *testing.T) {
	t.Run("feedback", func(t *testing.T) {
		commits := []string{readsCommit("a1a1a1a1a1a1"), readsCommit("b2b2b2b2b2b2"), readsCommit("c3c3c3c3c3c3")}
		h := newReadsHarness(t, commits...)
		state := newArchiveAtCheck(h.st)
		h.server.Workspaces = state
		signal := func(i int) {
			h.server.enqueueFeedbackSignal("alpha", store.FeedbackSignal{EnvironmentID: h.environment.ID, ArrivedAt: h.clock().Add(time.Duration(i) * time.Minute),
				Services: []store.FeedbackSignalService{{Name: "app", Repository: "app", Versions: []store.FeedbackSignalVersion{{Commit: commits[i]}}}}})
		}
		signal(0)
		h.settle()
		live := h.forge.count()
		if live == 0 {
			t.Fatal("the live signal made no GitHub call")
		}
		// The first read admits the job to the queue. The second comes when a
		// worker takes it, and a whole archive and restore can precede it.
		for _, change := range []func(){state.cycle, func() { state.set(true) }} {
			state.at(2)
			signal(1)
			state.overtake(t, change)
			h.settle()
		}
		// A dropped job claims nothing, so the version is due after the restore.
		inputs, err := h.st.ReadFeedbackInputs(h.ctx, []string{h.environment.ID})
		requireOKHTTP(t, err)
		if slices.ContainsFunc(inputs.Resolutions, func(r store.FeedbackResolution) bool { return strings.HasPrefix(commits[1], r.Commit) }) {
			t.Fatalf("queued feedback of the archived workspace claimed a version: %+v", inputs.Resolutions)
		}
		signal(2)
		h.settle()
		if got := h.forge.count(); got != live {
			t.Fatalf("queued feedback of the archived workspace called GitHub: %d calls, want %d", got, live)
		}
		worker := h.server.feedbackWorker()
		worker.mu.Lock()
		pending := len(worker.pending)
		worker.mu.Unlock()
		if pending != 0 {
			t.Fatalf("%d keys stay pending, so the same signal could not run after the restore", pending)
		}
		// The same signal can come again while the old job still waits for its
		// worker. The old job's key belongs to the ended run, so it does not
		// keep out the new job, and its end does not free the new job's key.
		state.set(false)
		state.at(2)
		signal(1)
		calls := 0
		state.overtake(t, func() {
			state.cycle()
			signal(1)
			reachedHTTP(t, "the signal of the restored workspace makes no GitHub call", func() bool { calls = h.forge.count(); return calls > live })
		})
		h.settle()
		if got := h.forge.count(); got != calls {
			t.Fatalf("the job of the ended run called GitHub: %d calls, want %d", got, calls)
		}
		inputs, err = h.st.ReadFeedbackInputs(h.ctx, []string{h.environment.ID})
		requireOKHTTP(t, err)
		if resolved := slices.DeleteFunc(inputs.Resolutions, func(r store.FeedbackResolution) bool { return !strings.HasPrefix(commits[1], r.Commit) }); len(resolved) != 1 || !resolved[0].Resolved() {
			t.Fatalf("the version after the restore = %+v, want it resolved once", resolved)
		}
	})
	t.Run("feedback requests", testArchiveFeedbackRequests)
	t.Run("answers", testArchiveAnswers)
	t.Run("model requests", testArchiveModelRequests)
	t.Run("notifications", func(t *testing.T) {
		h := newReadsHarness(t)
		notifier, _ := hookNotifier(h.st)
		h.server.Notifier = notifier
		reader := &detachedReader{Backend: h.st}
		reply := store.FeedbackReport{ID: "rpt-reply", Origin: store.FeedbackReportOrigin{Source: store.FeedbackSourceReplyLink}, Summary: "text"}
		if !reply.IsReplyMessage() {
			t.Fatal("the fixture is no reply message")
		}
		for name, start := range map[string]func(store.WorkspaceRun) bool{
			"report": func(run store.WorkspaceRun) bool {
				return h.server.dispatchFeedbackReportNotifications(run, reader, "alpha", h.environment.ID, []string{"rpt-1"})
			},
			"reply": func(run store.WorkspaceRun) bool {
				return h.server.dispatchReplyMessageNotification(run, reader, "alpha", reply, "crate")
			},
		} {
			state := newArchiveAtCheck(h.st)
			h.server.Workspaces = state
			run := func(phase string, want bool) {
				t.Helper()
				accepted, live := h.server.acceptBackgroundWork("alpha")
				if started := live && start(accepted); started != want {
					t.Fatalf("%s %s: a notification job started=%t, want %t", name, phase, started, want)
				}
				h.server.feedbackNotifier().wait()
				if got := reader.reads.Swap(0); got != 0 != want {
					t.Fatalf("%s %s: %d reads for a notification, want any=%t", name, phase, got, want)
				}
			}
			run("while live", true)
			state.set(true)
			run("during the archive", false)
			state.set(false)
			run("after the restore", true)
		}
		// The router checks again before it routes, in the run that accepted
		// the notification.
		for name, change := range map[string]func(*archiveAtCheck){
			"live":                func(*archiveAtCheck) {},
			"archive":             func(state *archiveAtCheck) { state.set(true) },
			"archive and restore": (*archiveAtCheck).cycle,
		} {
			state := newArchiveAtCheck(h.st)
			h.server.Workspaces = state
			routed := make(chan bool, 1)
			notifier.Open = func(ctx context.Context, id string) (bool, error) {
				change(state)
				open, err := store.WorkspaceOpen(ctx, state, id)
				routed <- open
				return open, err
			}
			run, _ := h.server.acceptBackgroundWork("alpha")
			if !h.server.dispatchReplyMessageNotification(run, reader, "alpha", reply, "crate") {
				t.Fatal("the job did not start")
			}
			h.server.feedbackNotifier().wait()
			if len(routed) != 1 {
				t.Fatalf("%s: the router checked %d times, want once", name, len(routed))
			}
			if got := <-routed; got != (name == "live") {
				t.Fatalf("%s after the acceptance: the notification is routed=%t", name, got)
			}
		}
	})
}

func reachedHTTP(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// archiveForge is GitHub behind the default HTTP transport, so every request of
// the feedback work reaches it, the token request included. It holds the answer
// of one request until release.
type archiveForge struct {
	mu       sync.Mutex
	requests []string
	at       int
	held     chan struct{}
	release  chan struct{}
	clock    func() time.Time
	heads    map[string]string
}

type archiveTransport func(*http.Request) (*http.Response, error)

func (f archiveTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f *archiveForge) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *archiveForge) serve(r *http.Request) *http.Response {
	request := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.requests = append(f.requests, request)
	waits := len(f.requests) == f.at
	f.mu.Unlock()
	if waits {
		f.held <- struct{}{}
		<-f.release
	}
	var body any = map[string]any{}
	switch rest := strings.TrimPrefix(r.URL.Path, "/repos/acme/app/"); {
	case strings.HasSuffix(rest, "/access_tokens"):
		body = map[string]any{"token": "feedback-installation-token", "expires_at": f.clock().Add(time.Hour - time.Second)}
	case strings.HasPrefix(rest, "commits/heads/"):
		body = map[string]any{"sha": f.heads[strings.TrimPrefix(rest, "commits/heads/")]}
	case strings.HasPrefix(rest, "commits/"):
		body = map[string]any{"sha": readsCommit(strings.TrimPrefix(rest, "commits/"))}
	case strings.HasPrefix(rest, "compare/"):
		body = map[string]any{"status": "ahead", "ahead_by": 0, "behind_by": 0, "total_commits": 0, "commits": []any{}, "merge_base_commit": map[string]any{"sha": readsCommit("a1a1a1a1a1a1")}}
	}
	w := httptest.NewRecorder()
	_ = json.NewEncoder(w).Encode(body)
	response := w.Result()
	response.Request = r
	return response
}

// newArchiveForge makes the harness ask GitHub as a server does, with the
// installation token of its App.
func newArchiveForge(t *testing.T, h *feedbackHarness, head string) (*archiveForge, *archiveAtCheck) {
	t.Helper()
	tokens := newTokenHarness(t)
	h.server.WorkspaceGitHubApps = tokens.server.WorkspaceGitHubApps
	h.server.GitHubApps = &github.AppClient{Now: h.clock}
	h.server.feedbackForge, h.server.feedbackForgeFor = nil, nil
	state := newArchiveAtCheck(h.st)
	h.server.Workspaces = state
	f := &archiveForge{held: make(chan struct{}, 1), release: make(chan struct{}), clock: h.clock, heads: map[string]string{"main": head, "next": head}}
	original := http.DefaultTransport
	http.DefaultTransport = archiveTransport(func(r *http.Request) (*http.Response, error) { return f.serve(r), nil })
	t.Cleanup(func() { http.DefaultTransport = original })
	return f, state
}

// Every GitHub request of a feedback job asks the stored state right before it
// goes out, also with a token that the job already holds. As for the other
// background work, each request of the live job is held in turn, the workspace
// is archived, and no other request follows. A refusal is no answer of GitHub,
// so no version and no report keeps a reason for it.
func testArchiveFeedbackRequests(t *testing.T) {
	commits := []string{readsCommit("a1a1a1a1a1a1"), readsCommit("b2b2b2b2b2b2"), readsCommit("c3c3c3c3c3c3")}
	for _, c := range []struct {
		name  string
		start func(*linkingHarness)
		least int
	}{
		{"signal", func(h *linkingHarness) { h.accept(feedbackSignalBody("app", commits[0], commits[1])) }, 3},
		{"answers that a read misses", func(h *linkingHarness) {
			h.server.requestFeedbackAnswers("alpha", feedback.Missing{
				Branches:    []feedback.BranchRef{{Slug: "acme/app", Branch: "main"}, {Slug: "acme/app", Branch: "next"}},
				Comparisons: []store.FeedbackComparisonKey{{Repository: "acme/app", Base: commits[0], Head: commits[1]}},
			})
		}, 4},
		{"report", func(h *linkingHarness) { h.acceptReport(reportBody(lineEntry("crash"))) }, 3},
		// The delivery reads the branch and compares, and the job that it asks
		// for goes on with the run that the delivery carries.
		{"deployment delivery and its job", func(h *linkingHarness) {
			run, _ := h.server.acceptBackgroundWork("alpha")
			h.server.feedbackWorker().running.Add(1)
			go func() {
				defer h.server.feedbackWorker().running.Done()
				_ = store.RunWorkspaceWork(store.WithWorkspaceRun(h.ctx, run), func(ctx context.Context) error {
					return h.server.FeedbackDeploymentReports()(ctx, "acme/app", github.DeploymentStatus{State: "success", Environment: "staging", Commit: commits[0], ReportedAt: h.clock()})
				})
			}()
		}, 4},
	} {
		run := func(t *testing.T, at int, change func(*archiveAtCheck)) []string {
			t.Helper()
			h := newLinkingHarness(t)
			forge, state := newArchiveForge(t, h.feedbackHarness, commits[2])
			forge.at = at
			if _, err := h.st.CreateEnvironment(h.ctx, store.EnvironmentInput{Name: "Staging", GitHubEnvironments: []string{"staging"}, TrackedBranches: map[string]string{"app": "main"}}); err != nil {
				t.Fatal(err)
			}
			c.start(h)
			if at > 0 {
				select {
				case <-forge.held:
				case <-time.After(10 * time.Second):
					t.Fatalf("the job sends no request %d", at)
				}
				change(state)
				close(forge.release)
			}
			h.settle()
			inputs, err := h.st.ReadFeedbackInputs(h.ctx, []string{h.environment.ID})
			requireOKHTTP(t, err)
			for _, resolution := range inputs.Resolutions {
				if !resolution.Resolved() && resolution.Reason != store.FeedbackReasonPending {
					t.Fatalf("a version keeps the reason %q of a request that never went out", resolution.Reason)
				}
			}
			return forge.seen()
		}
		live := run(t, 0, nil)
		if len(live) < c.least {
			t.Fatalf("%s: the live job made %v, want at least %d requests", c.name, live, c.least)
		}
		for at := 1; at < len(live); at++ {
			for name, change := range map[string]func(*archiveAtCheck){"archive": func(state *archiveAtCheck) { state.set(true) }, "archive and restore": (*archiveAtCheck).cycle} {
				if got := run(t, at, change); !slices.Equal(got, live[:at]) {
					t.Fatalf("%s, %s during %s: another request started after the archive: %v", c.name, name, live[at-1], got[min(at, len(got)):])
				}
			}
		}
	}

	// What GitHub answered before the refusal stays the version's outcome.
	answered := refusedFeedbackOutcomes{newFeedbackHarness(t).st.(store.FeedbackStore)}
	carried := store.WithWorkspaceRun(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"), store.WorkspaceRun{ID: "alpha", Restores: 7, State: newArchiveAtCheck(nil)})
	_ = store.RunWorkspaceWork(carried, func(ctx context.Context) error {
		if err := store.CheckWorkspaceRun(ctx); !store.WorkspaceWorkOver(err) {
			t.Fatalf("the check of an ended run = %v", err)
		}
		writes := context.WithoutCancel(ctx)
		if err := answered.RecordFeedbackResolution(writes, store.FeedbackResolution{Reason: string(github.ForgeRequest)}); !store.WorkspaceWorkOver(err) {
			t.Fatalf("the outcome of the refused request = %v, want it refused", err)
		}
		limited := store.FeedbackResolution{Reason: string(github.ForgeRateLimited), NextAttemptAt: time.Now().Add(time.Hour)}
		if err := answered.RecordFeedbackResolution(writes, limited); store.WorkspaceWorkOver(err) {
			t.Fatal("an answer of GitHub from before the refusal is refused")
		}
		return nil
	})

	// An unreadable state sends nothing. The work stays eligible, and no later
	// job waits for a token that nobody asked for.
	h := newLinkingHarness(t)
	forge, state := newArchiveForge(t, h.feedbackHarness, commits[2])
	failing := &unreadableArchive{archiveAtCheck: state}
	h.server.Workspaces = failing
	for _, readable := range []int64{0, 1, 2} {
		// The state is readable for the acceptance, and for the start of the job.
		failing.after.Store(readable)
		h.accept(feedbackSignalBody("app", commits[0]))
		h.settle()
		if got := forge.seen(); len(got) != 0 {
			t.Fatalf("unreadable after %d reads: requests=%v, want none", readable, got)
		}
	}
	failing.after.Store(1 << 30)
	h.accept(feedbackSignalBody("app", commits[1]))
	h.settle()
	if len(forge.seen()) < 2 {
		t.Fatalf("once the state is readable the next signal sends %v", forge.seen())
	}
}

// answeredRequest is a request whose answer runs a hook when it is complete:
// at its flush, or at its status for a route that does not flush.
type answeredRequest struct {
	*httptest.ResponseRecorder
	flushes bool
	then    func()
}

func (a *answeredRequest) Flush() {
	if a.flushes {
		a.then()
	}
}

func (a *answeredRequest) WriteHeader(status int) {
	a.ResponseRecorder.WriteHeader(status)
	if !a.flushes {
		a.then()
	}
}

// The background work of a request belongs to the run in which the request was
// answered. A whole archive and restore right after the answer ends all of it,
// and the next request starts work again.
func testArchiveAnswers(t *testing.T) {
	commit := readsCommit("a1a1a1a1a1a1")
	send := func(handler http.Handler, path, token, body string, flushes bool, then func()) int {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		answer := &answeredRequest{httptest.NewRecorder(), flushes, then}
		handler.ServeHTTP(answer, request)
		return answer.Code
	}
	none := func() {}

	h := newLinkingHarness(t)
	forge, state := newArchiveForge(t, h.feedbackHarness, commit)
	notifier, emails := hookNotifier(h.st)
	notifier.Open = func(ctx context.Context, id string) (bool, error) { return store.WorkspaceOpen(ctx, state, id) }
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
	h.server.Notifier = notifier
	for path, body := range map[string]func(int) string{
		environmentSignalPath: func(i int) string { return feedbackSignalBody("app", readsCommit(fmt.Sprintf("a%da1a1a1a1a1", i))) },
		environmentReportPath: func(i int) string { return reportBody(lineEntry(fmt.Sprintf("crash-%d", i))) },
	} {
		for i, step := range []struct {
			then  func()
			works bool
		}{{state.cycle, false}, {none, true}} {
			h.advance(feedbackSignalWindow)
			before, mails := len(forge.seen()), len(emails.emails())
			if code := send(h.handler, path, h.key.Value, body(i), true, step.then); code != http.StatusAccepted {
				t.Fatalf("%s: status=%d, want 202", path, code)
			}
			h.settle()
			waitFeedbackNotifications(t, h.server)
			if requests := forge.seen()[before:]; len(requests) != 0 != step.works {
				t.Fatalf("%s, request %d: the background work sent %v, want any=%t", path, i, requests, step.works)
			}
			if sent := len(emails.emails()) - mails; sent != 0 != (step.works && path == environmentReportPath) {
				t.Fatalf("%s, request %d: %d emails", path, i, sent)
			}
		}
	}

	replies := newReplyPublicHarness(t, 0, nil)
	state = newArchiveAtCheck(replies.st)
	replies.server.Workspaces = state
	notifier, emails = hookNotifier(replies.st)
	notifier.Open = func(ctx context.Context, id string) (bool, error) { return store.WorkspaceOpen(ctx, state, id) }
	feedbackImmediate(t, replies.environmentHarness, hookOperator(t, replies.environmentHarness))
	replies.server.Notifier = notifier
	for i, then := range []func(){state.cycle, none} {
		if code := send(replies.handler, "/v1/reply/messages", "", replyMessageBody(replies.link.Value, store.ReplyMessageProblem, fmt.Sprintf("Reply %d", i)), false, then); code != http.StatusAccepted {
			t.Fatalf("reply: status=%d, want 202", code)
		}
		waitFeedbackNotifications(t, replies.server)
		if got := len(emails.emails()); got != i {
			t.Fatalf("after reply %d there are %d emails, want %d", i, got, i)
		}
	}
	// With mail disabled a reply starts nothing, so it reads no state.
	notifier.MailEnabled = false
	state.at(1)
	if code := send(replies.handler, "/v1/reply/messages", "", replyMessageBody(replies.link.Value, store.ReplyMessageProblem, "No work"), false, none); code != http.StatusAccepted {
		t.Fatalf("reply without mail: status=%d, want 202", code)
	}
	if len(state.asked) != 0 {
		t.Fatal("a request that starts no background work reads the workspace state")
	}
}

// The briefing after a join asks the stored state right before each request to
// the model: after the read of its settings, and again before it tries a failed
// request again. A person's own request for a briefing is never asked.
func testArchiveModelRequests(t *testing.T) {
	for name, c := range map[string]struct {
		// atSettings and atAnswer change the workspace during the settings read
		// of the job, and during the first answer, which fails.
		atSettings, atAnswer func(*archiveAtCheck)
		requests             int
		stored               bool
		// status is the first answer, which is an error without it.
		status int
	}{
		"live":                                    {nil, nil, 2, true, 0},
		"live redirect":                           {nil, nil, 2, true, http.StatusTemporaryRedirect},
		"cycle during a redirect":                 {nil, (*archiveAtCheck).cycle, 1, false, http.StatusTemporaryRedirect},
		"archive during the settings read":        {func(state *archiveAtCheck) { state.set(true) }, nil, 0, false, 0},
		"cycle during the settings read":          {(*archiveAtCheck).cycle, nil, 0, false, 0},
		"archive during an answer that is failed": {nil, func(state *archiveAtCheck) { state.set(true) }, 1, false, 0},
		"cycle during an answer that is failed":   {nil, (*archiveAtCheck).cycle, 1, false, 0},
	} {
		h := newCrateBriefingHarness(t)
		state := newArchiveAtCheck(store.NewVolatileBackend())
		h.server.Workspaces = state
		var requests atomic.Int32
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == 1 {
				if c.atAnswer != nil {
					c.atAnswer(state)
				}
				if c.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/again")
				}
				w.WriteHeader(cmp.Or(c.status, http.StatusInternalServerError))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "served-model", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": h.reply(t)}}}}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
		}))
		h.install(&inprocess.OpenAI{APIKey: "sk-test", BaseURL: provider.URL, Client: provider.Client(), RetryDelay: time.Nanosecond}, config.TriageRoute{Model: "triage-model"})
		dispatcher := h.server.WorkOrders.Dispatcher
		settings := dispatcher.Cfg
		var reads atomic.Int32
		dispatcher.ConfigProvider = func(context.Context) (*config.Config, error) {
			// The join itself reads the settings first.
			if reads.Add(1) == 2 && c.atSettings != nil {
				c.atSettings(state)
			}
			return settings, nil
		}
		crate := h.createCrate(t, h.editor, map[string]any{"name": "Joined"})
		task := h.task(t, "")
		if status, raw := h.do(t, h.editor, http.MethodPut, "/v1/tasks/"+task.ID+"/crate", map[string]any{"crate_id": crate.ID}); status != http.StatusOK {
			t.Fatalf("%s: join status=%d body=%s", name, status, raw)
		}
		waitCrateBriefingJobs(t, h.server)
		_, stored := h.storedBriefingFor(t, crate.ID)
		if got := int(requests.Load()); got != c.requests || stored != c.stored || reads.Load() < 2 {
			t.Fatalf("%s: %d requests to the model, stored=%t, %d settings reads, want %d and %t", name, got, stored, reads.Load(), c.requests, c.stored)
		}
		if !c.stored {
			// The person's own request in the same workspace is not refused.
			requests.Store(1)
			if status, raw := h.do(t, h.editor, http.MethodPost, crateBriefingPath(crate.ID), nil); status != http.StatusOK {
				t.Fatalf("%s: a person's request: status=%d body=%s", name, status, raw)
			}
		}
		provider.Close()
	}
}

// unreadableArchive fails each state read after the given number of them.
type unreadableArchive struct {
	*archiveAtCheck
	after atomic.Int64
}

func (u *unreadableArchive) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	states, err := u.WorkspaceRunStates(ctx, id)
	return states[id].Archived, err
}

func (u *unreadableArchive) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	if u.after.Add(-1) < 0 {
		return nil, errors.New("state unavailable")
	}
	return u.archiveAtCheck.WorkspaceRunStates(ctx, ids...)
}
