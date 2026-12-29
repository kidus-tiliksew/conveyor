package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	metadataLegacyContent = "# Area\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Old one.\n- id: REQ-2\n  statement: Old two.\n  acceptance_criteria:\n    - id: AC-2.1\n      statement: Old result.\n```"
	metadataStoryContent  = "# Area\n\n```conveyor:requirements\n- id: REQ-1\n  statement: A reader sees one story.\n  user_story:\n    as_a: reader\n    i_want: one story\n    so_that: it is clear\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The page shows one story.\n```"
)

// TestRequirementMetadataREST proposes, converts, and looks up requirements
// through the routes, and reads the same answers through get_document.
func TestRequirementMetadataREST(t *testing.T) {
	f := newDocumentReadFixture(t)
	reader := f.callers()[0]
	server := NewServer(f.store)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	call := func(want int, method, path string, body map[string]any, target any) string {
		t.Helper()
		encoded, _ := json.Marshal(body)
		request := httptest.NewRequest(method, path, strings.NewReader(string(encoded)))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("%s %s: status=%d, want %d, body=%s", method, path, response.Code, want, response.Body.String())
		}
		if target != nil {
			if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
				t.Fatalf("%v: %s", err, response.Body.String())
			}
		}
		return response.Body.String()
	}
	const post, get = http.MethodPost, http.MethodGet
	create := func(want int, id, content string, fields map[string]any) string {
		t.Helper()
		body := map[string]any{"id": id, "title": "Area " + id, "content": content}
		for k, v := range fields {
			body[k] = v
		}
		return call(want, post, "/v1/requirements", body, nil)
	}
	confirm := func(want int, id, version string) string {
		t.Helper()
		return call(want, post, "/v1/requirements/"+id+"/versions/"+version+"/confirm", nil, nil)
	}
	story := map[string]any{"format": "story"}

	twoLists := strings.TrimSuffix(metadataStoryContent, "```") + "---\n- id: REQ-2\n  statement: Hidden.\n  user_story: {as_a: writer, i_want: two, so_that: it hides}\n  acceptance_criteria: [{id: AC-2.1, statement: It hides.}]\n```"
	replace := func(old, new string) string { return strings.Replace(metadataStoryContent, old, new, 1) }
	for name, c := range map[string]struct {
		content string
		fields  map[string]any
	}{
		"no story":          {metadataLegacyContent, story},
		"incomplete story":  {replace("    so_that: it is clear\n", ""), story},
		"malformed story":   {replace("as_a: reader", "as_a: [reader]"), story},
		"duplicate story":   {replace("  acceptance_criteria:", "  user_story:\n    as_a: a\n    i_want: b\n    so_that: c\n  acceptance_criteria:"), story},
		"duplicate field":   {replace("    as_a: reader\n", "    as_a: reader\n    as_a: writer\n"), story},
		"second story":      {replace("      statement: The page shows one story.\n", "      statement: The page shows one story.\n- id: REQ-2\n  statement: Second.\n"), story},
		"no criteria":       {replace("  acceptance_criteria:\n    - id: AC-1.1\n      statement: The page shows one story.\n", ""), story},
		"blank criterion":   {replace("The page shows one story.", "\" \""), story},
		"second list":       {twoLists, story},
		"unknown field":     {replace("  acceptance_criteria:", "  second_story: hidden\n  acceptance_criteria:"), story},
		"unknown format":    {metadataStoryContent, map[string]any{"format": "epic"}},
		"legacy with links": {metadataLegacyContent, map[string]any{"legacy_replacements": []any{map[string]any{"source_id": "REQ-1", "target_requirement_id": "req-x"}}}},
		"wrong list type":   {metadataStoryContent, map[string]any{"related_requirement_ids": "req-x"}},
	} {
		if body := create(http.StatusBadRequest, "req-refused", c.content, c.fields); strings.TrimSpace(body) == "" {
			t.Fatalf("%s: a refusal without text", name)
		}
	}
	create(http.StatusNotFound, "req-refused", metadataStoryContent, map[string]any{"format": "story", "related_requirement_ids": []string{"req-absent"}})
	call(http.StatusNotFound, get, "/v1/requirements/req-refused", nil, nil)

	create(http.StatusCreated, "req-area", metadataLegacyContent, nil)
	confirm(http.StatusOK, "req-area", "1")
	create(http.StatusCreated, "req-other", metadataStoryContent, story)
	confirm(http.StatusOK, "req-other", "1")
	create(http.StatusCreated, "req-part", metadataStoryContent, map[string]any{"format": "story", "parent_id": "req-area"})
	confirm(http.StatusOK, "req-part", "1")

	entry := func(source, target, criterion string) map[string]any {
		return map[string]any{"source_id": source, "target_requirement_id": target, "target_criterion_id": criterion, "target_version": 42}
	}
	conversion := map[string]any{"content": metadataStoryContent, "format": "story", "related_requirement_ids": []string{"req-other"},
		"legacy_replacements": []any{entry("REQ-1", "req-area", ""), entry("REQ-2", "req-part", ""), entry("AC-2.1", "req-part", "AC-1.1")}}
	var version core.RequirementVersion
	call(http.StatusCreated, post, "/v1/requirements/req-area/versions", conversion, &version)
	if version.Format != core.RequirementFormatStory || len(version.LegacyReplacements) != 3 || version.LegacyReplacements[0].TargetVersion != 0 {
		t.Fatalf("proposal=%+v", version)
	}
	resolve := func(id, local, query string) core.RequirementResolution {
		t.Helper()
		var out core.RequirementResolution
		call(http.StatusOK, get, "/v1/requirements/"+id+"/resolve/"+local+query, nil, &out)
		args := map[string]any{"kind": "requirement", "workspace_id": "demo", "document_id": id, "local_id": local}
		if query != "" {
			args["version"] = 1
		}
		item := f.readItem(reader, "get_document", args)
		encoded, _ := json.Marshal(item["resolution"])
		var fromMCP core.RequirementResolution
		if err := json.Unmarshal(encoded, &fromMCP); err != nil || !reflect.DeepEqual(fromMCP, out) {
			t.Fatalf("get_document answers %s, want %+v", encoded, out)
		}
		if _, text := item["content"]; text {
			t.Fatalf("a lookup returned the document text: %v", item)
		}
		if _, claimed := item["active_authority"]; claimed {
			t.Fatalf("a lookup labels the asked requirement as authority: %v", item)
		}
		return out
	}
	if got := resolve("req-area", "REQ-2", ""); got.Replaced || got.TargetRequirementID != "req-area" || got.Statement == nil || got.Statement.Statement != "Old two." {
		t.Fatalf("a proposal changed the lookup: %+v", got)
	}
	confirm(http.StatusOK, "req-area", "2")
	if got := resolve("req-area", "REQ-2", ""); !got.Replaced || got.TargetRequirementID != "req-part" || got.TargetVersion != 1 || !got.ActiveAuthority || got.Statement == nil || got.Statement.UserStory == nil {
		t.Fatalf("statement=%+v", got)
	}
	if got := resolve("req-area", "AC-2.1", ""); !got.Replaced || got.TargetRequirementID != "req-part" || got.Criterion == nil || got.Criterion.ID != "AC-1.1" {
		t.Fatalf("criterion=%+v", got)
	}
	if got := resolve("req-area", "AC-2.1", "?version=1"); got.Replaced || got.ActiveAuthority || got.Criterion == nil || got.Criterion.Statement != "Old result." {
		t.Fatalf("historical criterion=%+v", got)
	}
	for path, want := range map[string]int{
		"/v1/requirements/req-area/resolve/REQ-9":             http.StatusNotFound,
		"/v1/requirements/req-absent/resolve/REQ-1":           http.StatusNotFound,
		"/v1/requirements/req-area/resolve/REQ-1?version=9":   http.StatusNotFound,
		"/v1/requirements/req-area/resolve/REQ-0":             http.StatusBadRequest,
		"/v1/requirements/req-area/resolve/overview":          http.StatusBadRequest,
		"/v1/requirements/req-area/resolve/REQ-1?version=0":   http.StatusBadRequest,
		"/v1/requirements/req-area/resolve/REQ-1?version=one": http.StatusBadRequest,
	} {
		call(want, get, path, nil, nil)
	}

	// The list states the format and the links, and the detail and the version
	// list also state the replacements.
	var list []struct {
		Requirement core.Requirement `json:"requirement"`
		Current     map[string]any   `json:"current_version"`
	}
	call(http.StatusOK, get, "/v1/requirements", nil, &list)
	found := false
	for _, item := range list {
		if item.Requirement.ID == "req-area" {
			found = item.Current["format"] == "story" && reflect.DeepEqual(item.Current["related_requirement_ids"], []any{"req-other"}) && item.Current["legacy_replacements"] == nil
		}
	}
	if !found {
		t.Fatalf("list=%+v", list)
	}
	var detail struct {
		Current core.RequirementVersion `json:"current_version"`
	}
	call(http.StatusOK, get, "/v1/requirements/req-area", nil, &detail)
	var versions []core.RequirementVersion
	call(http.StatusOK, get, "/v1/requirements/req-area/versions", nil, &versions)
	if len(detail.Current.LegacyReplacements) != 3 || !detail.Current.RequirementMetadata.Equal(versions[1].RequirementMetadata) || versions[0].Format != core.RequirementFormatLegacy {
		t.Fatalf("detail=%+v versions=%+v", detail.Current.RequirementMetadata, versions)
	}
	whole := f.readItem(reader, "get_document", map[string]any{"kind": "requirement", "workspace_id": "demo", "document_id": "req-area"})
	if whole["format"] != "story" || !reflect.DeepEqual(whole["related_requirement_ids"], []any{"req-other"}) {
		t.Fatalf("whole read=%v", whole)
	}

	// An absent or null field keeps the confirmed value. An empty list clears it.
	version = core.RequirementVersion{}
	call(http.StatusCreated, post, "/v1/requirements/req-area/versions", map[string]any{"content": metadataStoryContent, "related_requirement_ids": nil}, &version)
	if !version.RequirementMetadata.Equal(detail.Current.RequirementMetadata) {
		t.Fatalf("kept=%+v, want %+v", version.RequirementMetadata, detail.Current.RequirementMetadata)
	}
	version = core.RequirementVersion{}
	call(http.StatusCreated, post, "/v1/requirements/req-area/versions", map[string]any{"content": metadataStoryContent, "related_requirement_ids": []string{}}, &version)
	if len(version.RelatedRequirementIDs) != 0 || len(version.LegacyReplacements) != 3 {
		t.Fatalf("cleared=%+v", version.RequirementMetadata)
	}
	call(http.StatusBadRequest, post, "/v1/requirements/req-area/versions", map[string]any{"content": metadataLegacyContent, "format": "legacy"}, nil)
	for _, fields := range []map[string]any{{"content": twoLists}, {"content": twoLists, "format": "story"}} {
		if body := call(http.StatusBadRequest, post, "/v1/requirements/req-area/versions", fields, nil); !strings.Contains(body, "one YAML list") {
			t.Fatalf("second list: %q", body)
		}
	}

	// An archived replacement needs the same opt-in as an archived document.
	if err := f.store.ArchiveRequirement(f.ctx, "req-part", "operator", nil); err != nil {
		t.Fatal(err)
	}
	var archived core.RequirementResolution
	call(http.StatusOK, get, "/v1/requirements/req-area/resolve/REQ-2", nil, &archived)
	if !archived.Archived || archived.ActiveAuthority {
		t.Fatalf("archived target=%+v", archived)
	}
	args := map[string]any{"kind": "requirement", "workspace_id": "demo", "document_id": "req-area", "local_id": "REQ-2"}
	if text, isErr := f.call(reader.token, "get_document", args); !isErr || !strings.Contains(text, "include_archived") {
		t.Fatalf("archived target without the opt-in: %s", text)
	}
	args["include_archived"] = true
	f.readItem(reader, "get_document", args)
	for name, extra := range map[string]map[string]any{"another kind": {"kind": "system_design"}, "an outline": {"outline": true}, "a section": {"section_id": "s1"}, "a malformed ID": {"local_id": "REQ-0"}, "an unknown ID": {"local_id": "REQ-9"}} {
		bad := map[string]any{"kind": "requirement", "workspace_id": "demo", "document_id": "req-area", "local_id": "REQ-1"}
		for k, v := range extra {
			bad[k] = v
		}
		if text, isErr := f.call(reader.token, "get_document", bad); !isErr {
			t.Fatalf("%s is accepted: %s", name, text)
		}
	}
}

// TestRequirementResolutionPermissions proves that a lookup needs membership,
// and that another workspace's requirement answers like a missing one.
func TestRequirementResolutionPermissions(t *testing.T) {
	f := newSessionIntakeFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	if _, _, err := f.store.CreateRequirement(ctx, core.Requirement{ID: "req-seen", Title: "Seen"}, core.RequirementVersion{
		Content: "# Seen", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Members read it."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.ConfirmRequirementVersion(ctx, "req-seen", 1); err != nil {
		t.Fatal(err)
	}
	read := func(workspace, token string) (int, string) {
		request := httptest.NewRequest(http.MethodGet, "/v1/requirements/req-seen/resolve/REQ-1?workspace_id="+workspace, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		return response.Code, response.Body.String()
	}
	viewer := humanIntakeToken(core.WorkspaceRoleViewer)
	if code, body := read("alpha", viewer); code != http.StatusOK || !strings.Contains(body, "Members read it.") {
		t.Fatalf("viewer: status=%d body=%s", code, body)
	}
	for name, c := range map[string][2]string{"no credential": {"alpha", ""}, "another workspace": {"beta", viewer}} {
		if code, body := read(c[0], c[1]); code == http.StatusOK || strings.Contains(body, "Members read it.") {
			t.Fatalf("%s: status=%d body=%s", name, code, body)
		}
	}
}
