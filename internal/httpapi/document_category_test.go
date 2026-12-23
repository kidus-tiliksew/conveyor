package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type categoryFixture struct {
	t       *testing.T
	st      store.Store
	handler http.Handler
}

// newCategoryFixture seeds a confirmed requirement and design in "demo" and in
// "other". "operator-token" can confirm documents; "maintainer-token" cannot.
func newCategoryFixture(t *testing.T) *categoryFixture {
	t.Helper()
	st := store.NewMemory()
	for _, workspace := range []string{"demo", "other"} {
		ctx := categoryContext(t, workspace)
		id := "req-" + workspace
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Billing " + workspace, Category: "Billing"},
			core.RequirementVersion{Content: "# Billing " + workspace, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bill."}}})
		requireOKHTTP(t, err)
		_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
		requireOKHTTP(t, err)
		design := "component-" + workspace
		content := "# Tracking " + workspace + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/" + workspace + "/**\n```"
		_, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: design, Title: "Tracking " + workspace, Category: "Tracking"},
			core.SystemDesignVersion{DocumentID: design, Content: content, Origin: core.SystemDesignOriginOperator})
		requireOKHTTP(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, design, designVersion.Version)
		requireOKHTTP(t, err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	memberships := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}, {ID: "other"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"operator":   {"demo": core.WorkspaceRoleOperator},
			"maintainer": {"demo": core.WorkspaceRoleMaintainer},
		},
	}
	server.Workspaces, server.Memberships = memberships, memberships
	server.Credentials = staticCredentialVerifier{
		"operator-token":   {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"maintainer-token": {ID: "pat_maintainer", OwnerUserID: "maintainer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	return &categoryFixture{t: t, st: st, handler: server.Handler()}
}

func categoryContext(t *testing.T, workspace string) context.Context {
	return store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
}

func (f *categoryFixture) call(token, method, path, body string) (int, map[string]any) {
	f.t.Helper()
	request := httptest.NewRequest(method, path+"?workspace_id=demo", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	var answer map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &answer)
	return response.Code, answer
}

// state returns the stored category and the number of category events.
func (f *categoryFixture) state(workspace, id string) (string, int) {
	f.t.Helper()
	ctx := categoryContext(f.t, workspace)
	var category, kind string
	var events []core.Event
	if strings.HasPrefix(id, "req-") {
		document, err := f.st.GetRequirement(ctx, id)
		requireOKHTTP(f.t, err)
		category, kind = document.Category, store.RequirementCategoryChangedEvent
		events, err = f.st.ListRequirementEvents(ctx, id)
		requireOKHTTP(f.t, err)
	} else {
		document, err := f.st.GetSystemDesign(ctx, id)
		requireOKHTTP(f.t, err)
		category, kind = document.Category, store.SystemDesignCategoryChangedEvent
		events, err = f.st.ListSystemDesignEvents(ctx, id)
		requireOKHTTP(f.t, err)
	}
	changes := 0
	for _, event := range events {
		if event.Kind == kind {
			changes++
		}
	}
	return category, changes
}

func TestDocumentCategoryRoutesChangeAndRepeat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, route, id, document, category string }{
		{"requirement", "/v1/requirements/req-demo", "req-demo", "requirement", "Payments"},
		{"system design", "/v1/system-designs/component-demo", "component-demo", "document", "Ingestion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCategoryFixture(t)
			body := `{"category":"  ` + tc.category + ` "}`
			for attempt, changed := range []bool{true, false} {
				status, answer := f.call("operator-token", http.MethodPut, tc.route+"/category", body)
				if status != http.StatusOK || answer["changed"] != changed {
					t.Fatalf("attempt %d status=%d answer=%v, want changed=%v", attempt, status, answer, changed)
				}
				if got := answer[tc.document].(map[string]any)["category"]; got != tc.category {
					t.Fatalf("attempt %d category=%v, want %q", attempt, got, tc.category)
				}
				// The answer is the GET document with one more field.
				getStatus, read := f.call("operator-token", http.MethodGet, tc.route, "")
				delete(answer, "changed")
				if getStatus != http.StatusOK || !reflect.DeepEqual(answer, read) {
					t.Fatalf("attempt %d PUT answer differs from GET (%d):\n%v\n%v", attempt, getStatus, answer, read)
				}
			}
			if category, events := f.state("demo", tc.id); category != tc.category || events != 1 {
				t.Fatalf("stored category=%q events=%d, want %q and 1", category, events, tc.category)
			}
		})
	}
}

func TestDocumentCategoryRoutesClearOnlyRequirements(t *testing.T) {
	t.Parallel()
	f := newCategoryFixture(t)
	status, answer := f.call("operator-token", http.MethodPut, "/v1/requirements/req-demo/category", `{"category":""}`)
	if status != http.StatusOK || answer["changed"] != true {
		t.Fatalf("clear status=%d answer=%v", status, answer)
	}
	if category, events := f.state("demo", "req-demo"); category != "" || events != 1 {
		t.Fatalf("requirement category=%q events=%d, want empty and 1", category, events)
	}
	status, answer = f.call("operator-token", http.MethodPut, "/v1/system-designs/component-demo/category", `{"category":"  "}`)
	if status != http.StatusBadRequest || answer["error"] != "invalid_category" {
		t.Fatalf("empty design category status=%d answer=%v", status, answer)
	}
	if category, events := f.state("demo", "component-demo"); category != "Tracking" || events != 0 {
		t.Fatalf("design category=%q events=%d, want unchanged", category, events)
	}
}

func TestDocumentCategoryRoutesRefuseBadBodies(t *testing.T) {
	t.Parallel()
	f := newCategoryFixture(t)
	for _, body := range []string{
		``, `{}`, `{"category":null}`, `{"category":7}`, `{"category":["Billing"]}`, `null`,
		`{"category":"Payments","title":"New"}`, `{"category":"Payments"}{}`, `{"category":"Pay\nments"}`,
		`{"category":"` + strings.Repeat("x", core.MaxDocumentCategoryLength+1) + `"}`,
	} {
		for route, id := range map[string]string{"/v1/requirements/req-demo": "req-demo", "/v1/system-designs/component-demo": "component-demo"} {
			status, answer := f.call("operator-token", http.MethodPut, route+"/category", body)
			if status != http.StatusBadRequest || answer["error"] != "invalid_category" {
				t.Fatalf("%s body %q status=%d answer=%v", route, body, status, answer)
			}
			if category, events := f.state("demo", id); category == "" || category == "Payments" || events != 0 {
				t.Fatalf("%s body %q changed category=%q events=%d", route, body, category, events)
			}
		}
	}
}

func TestDocumentCategoryRoutesRefuseCallerAndForeignDocument(t *testing.T) {
	t.Parallel()
	f := newCategoryFixture(t)
	for _, tc := range []struct{ token, route, workspace, id, category string }{
		// Without confirm_documents the workspace guard answers as for an
		// unknown workspace.
		{"maintainer-token", "/v1/requirements/req-demo", "demo", "req-demo", "Billing"},
		{"maintainer-token", "/v1/system-designs/component-demo", "demo", "component-demo", "Tracking"},
		{"operator-token", "/v1/requirements/req-other", "other", "req-other", "Billing"},
		{"operator-token", "/v1/system-designs/component-other", "other", "component-other", "Tracking"},
	} {
		status, _ := f.call(tc.token, http.MethodPut, tc.route+"/category", `{"category":"Payments"}`)
		if status != http.StatusNotFound {
			t.Fatalf("%s %s status=%d, want 404", tc.token, tc.route, status)
		}
		if category, events := f.state(tc.workspace, tc.id); category != tc.category || events != 0 {
			t.Fatalf("%s %s category=%q events=%d, want unchanged", tc.token, tc.route, category, events)
		}
	}
}

func TestCreateRequirementStoresCategory(t *testing.T) {
	t.Parallel()
	f := newCategoryFixture(t)
	create := func(id, category string) (int, map[string]any) {
		t.Helper()
		body := `{"id":"` + id + `","title":"` + id + `","content":"# ` + id + `\n\n` + "```conveyor:requirements" + `\n- id: REQ-1\n  statement: Bill.\n` + "```" + `"` + category + `}`
		return f.call("operator-token", http.MethodPost, "/v1/requirements", body)
	}
	status, answer := create("req-labelled", `,"category":" Payments "`)
	if status != http.StatusCreated || answer["requirement"].(map[string]any)["category"] != "Payments" {
		t.Fatalf("create status=%d answer=%v", status, answer)
	}
	if status, answer = create("req-plain", ""); status != http.StatusCreated || answer["requirement"].(map[string]any)["category"] != "" {
		t.Fatalf("create without category status=%d answer=%v", status, answer)
	}
	status, answer = create("req-refused", `,"category":"Pay\nments"`)
	if status != http.StatusBadRequest || answer["error"] != "invalid_category" {
		t.Fatalf("invalid category status=%d answer=%v", status, answer)
	}
	if _, err := f.st.GetRequirement(categoryContext(t, "demo"), "req-refused"); err == nil {
		t.Fatal("a refused create stored the requirement")
	}
}

func TestMCPListDocumentsReturnsCategory(t *testing.T) {
	t.Parallel()
	f := newCategoryFixture(t)
	server := NewServer(f.st)
	ctx := categoryContext(t, "demo")
	for kind, want := range map[string]string{"requirement": "Billing", "system_design": "Tracking"} {
		rows, err := server.mcpDocumentList(ctx, map[string]any{"kind": kind})
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s rows=%v err=%v", kind, rows, err)
		}
		if got := rows[0].(map[string]any)["category"]; got != want {
			t.Fatalf("%s category=%v, want %q", kind, got, want)
		}
	}
}
