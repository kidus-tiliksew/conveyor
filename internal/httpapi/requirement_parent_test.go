package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const parentTestContent = "# Tree\n\n```conveyor:requirements\n- id: REQ-1\n  statement: One place in the tree.\n```"

// TestRequirementParentREST walks one requirement through the proposal and
// confirmation routes and reads its proposed and current parent from each read.
func TestRequirementParentREST(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	call := func(want int, method, path string, body map[string]any, headers ...string) string {
		t.Helper()
		encoded, _ := json.Marshal(body)
		request := httptest.NewRequest(method, path, strings.NewReader(string(encoded)))
		request.Header.Set("Authorization", "Bearer token")
		for i := 0; i+1 < len(headers); i += 2 {
			request.Header.Set(headers[i], headers[i+1])
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("%s %s: status=%d, want %d, body=%s", method, path, response.Code, want, response.Body.String())
		}
		return response.Body.String()
	}
	const post, get = http.MethodPost, http.MethodGet
	create := func(want int, id string, parent any) string {
		t.Helper()
		body := map[string]any{"id": id, "title": "Tree " + id, "content": parentTestContent}
		if parent != nil {
			body["parent_id"] = parent
		}
		return call(want, post, "/v1/requirements", body)
	}
	revise := func(want int, id string, parent any) string {
		t.Helper()
		body := map[string]any{"content": parentTestContent}
		if parent != nil {
			body["parent_id"] = parent
		}
		return call(want, post, "/v1/requirements/"+id+"/versions", body)
	}
	type result struct {
		Requirement core.Requirement        `json:"requirement"`
		Version     core.RequirementVersion `json:"version"`
	}
	decode := func(body string, target any) {
		t.Helper()
		if err := json.Unmarshal([]byte(body), target); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
	}
	// reads checks the current parent in the list and the detail, and the last
	// version's parent in the detail's proposals and the version list.
	reads := func(id, current, proposed string, pending bool) {
		t.Helper()
		var list []struct {
			Requirement core.Requirement `json:"requirement"`
		}
		decode(call(http.StatusOK, get, "/v1/requirements", nil), &list)
		found := false
		for _, item := range list {
			if item.Requirement.ID == id {
				found = item.Requirement.ParentID == current
			}
		}
		if !found {
			t.Fatalf("the list does not give %s the parent %q: %+v", id, current, list)
		}
		var detail struct {
			Requirement     core.Requirement          `json:"requirement"`
			PendingVersions []core.RequirementVersion `json:"pending_versions"`
		}
		decode(call(http.StatusOK, get, "/v1/requirements/"+id, nil), &detail)
		if detail.Requirement.ParentID != current || pending != (len(detail.PendingVersions) == 1) || pending && detail.PendingVersions[0].ParentID != proposed {
			t.Fatalf("detail of %s=%+v, want current %q and proposed %q", id, detail, current, proposed)
		}
		var versions []core.RequirementVersion
		decode(call(http.StatusOK, get, "/v1/requirements/"+id+"/versions", nil), &versions)
		if versions[len(versions)-1].ParentID != proposed {
			t.Fatalf("versions of %s=%+v, want last parent %q", id, versions, proposed)
		}
	}

	if body := create(http.StatusCreated, "req-root", nil); strings.Contains(body, "parent_id") {
		t.Fatalf("a root names a parent: %s", body)
	}
	call(http.StatusOK, post, "/v1/requirements/req-root/versions/1/confirm", nil)
	var created result
	decode(create(http.StatusCreated, "req-child", " req-root "), &created)
	if created.Requirement.ParentID != "" || created.Version.ParentID != "req-root" {
		t.Fatalf("created=%+v, want only a proposed parent", created)
	}
	reads("req-child", "", "req-root", true)
	// The body of a confirmation cannot choose the parent.
	var confirmed result
	decode(call(http.StatusOK, post, "/v1/requirements/req-child/versions/1/confirm", map[string]any{"parent_id": ""}), &confirmed)
	if confirmed.Requirement.ParentID != "req-root" || confirmed.Version.ParentID != "req-root" {
		t.Fatalf("confirmed=%+v, want parent req-root", confirmed)
	}
	reads("req-child", "req-root", "req-root", false)

	var version core.RequirementVersion
	decode(revise(http.StatusCreated, "req-child", nil), &version)
	if version.ParentID != "req-root" {
		t.Fatalf("a revision without parent_id=%+v, want parent req-root", version)
	}
	version = core.RequirementVersion{}
	decode(revise(http.StatusCreated, "req-child", ""), &version)
	if version.Version != 3 || version.ParentID != "" {
		t.Fatalf("a detached revision=%+v, want a root", version)
	}
	call(http.StatusConflict, post, "/v1/requirements/req-child/versions/3/confirm", nil, "If-Match", `"0"`)
	call(http.StatusOK, post, "/v1/requirements/req-child/versions/3/confirm", nil, "If-Match", `"1"`)
	reads("req-child", "", "", false)

	// Another workspace's requirement answers exactly like a missing one.
	foreign := store.WithWorkspace(ctx, "foreign")
	if _, _, err := st.CreateRequirement(foreign, core.Requirement{ID: "req-foreign", Title: "Foreign"}, core.RequirementVersion{
		Content: "# Foreign", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Stays hidden."}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{"req-absent", "req-foreign"} {
		want := "parent requirement " + parent + " not found\n"
		if body := create(http.StatusNotFound, "req-lost", parent); body != want {
			t.Fatalf("create under %s: %q, want %q", parent, body, want)
		}
		if body := revise(http.StatusNotFound, "req-child", parent); body != want {
			t.Fatalf("move under %s: %q, want %q", parent, body, want)
		}
	}
	for child, parent := range map[string]string{"req-child": "req-child", "req-self": "req-self"} {
		send := revise
		if child == "req-self" {
			send = create
		}
		if body := send(http.StatusBadRequest, child, parent); !strings.Contains(body, "requirement "+child+" cannot have parent "+parent+" because the link makes a cycle") {
			t.Fatalf("self link of %s: %q", child, body)
		}
	}
	for _, wrong := range []any{7, []string{"req-root"}} {
		create(http.StatusBadRequest, "req-typed", wrong)
	}

	// Two proposals that each fit now cannot both be confirmed.
	revise(http.StatusCreated, "req-child", "req-root")
	revise(http.StatusCreated, "req-root", "req-child")
	call(http.StatusOK, post, "/v1/requirements/req-child/versions/4/confirm", nil)
	if body := call(http.StatusConflict, post, "/v1/requirements/req-root/versions/2/confirm", nil); !strings.Contains(body, "requirement req-root cannot have parent req-child because the link makes a cycle") {
		t.Fatalf("closing confirmation: %q", body)
	}
	reads("req-root", "", "req-child", true)
}

// TestRequirementParentPermissions proves that a parent adds no right and needs
// none: a viewer cannot propose a link, and a proposer cannot confirm one.
func TestRequirementParentPermissions(t *testing.T) {
	f := newSessionIntakeFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	for _, id := range []string{"req-up", "req-down"} {
		if _, _, err := f.store.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Tree " + id}, core.RequirementVersion{
			Content: "# Tree", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "One place in the tree."}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.store.ConfirmRequirementVersion(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(map[string]any{"content": parentTestContent, "parent_id": "req-up"})
	propose, confirm := "/v1/requirements/req-down/versions", "/v1/requirements/req-down/versions/2/confirm"
	for _, step := range []struct {
		role         core.WorkspaceRole
		path, body   string
		want         int
		versions     int
		parentStored string
	}{
		{core.WorkspaceRoleViewer, propose, string(body), http.StatusNotFound, 1, ""},
		{core.WorkspaceRoleMaintainer, propose, string(body), http.StatusCreated, 2, ""},
		{core.WorkspaceRoleMaintainer, confirm, "", http.StatusNotFound, 2, ""},
		{core.WorkspaceRoleOperator, confirm, "", http.StatusOK, 2, "req-up"},
	} {
		request := httptest.NewRequest(http.MethodPost, step.path+"?workspace_id=alpha", strings.NewReader(step.body))
		request.Header.Set("Authorization", "Bearer "+humanIntakeToken(step.role))
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		if response.Code != step.want {
			t.Fatalf("%s %s: status=%d, want %d, body=%s", step.role, step.path, response.Code, step.want, response.Body.String())
		}
		requirement, err := f.store.GetRequirement(ctx, "req-down")
		if err != nil {
			t.Fatal(err)
		}
		versions, err := f.store.ListRequirementVersions(ctx, "req-down")
		if err != nil || len(versions) != step.versions || requirement.ParentID != step.parentStored {
			t.Fatalf("%s %s: %d versions, parent %q, err %v; want %d and %q", step.role, step.path, len(versions), requirement.ParentID, err, step.versions, step.parentStored)
		}
	}
}
