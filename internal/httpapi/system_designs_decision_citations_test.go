package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// citationReadRecorder records the page of each decision citation read, and
// every unpaged, per-document or decision read the handler might make instead,
// so the test proves one store call per request (component-document-corpus,
// Decision citations). err fails the page read, and nilRows answers an empty
// page with a nil slice.
type citationReadRecorder struct {
	store.Store
	pages      []store.PageQuery
	otherReads []string
	err        error
	nilRows    bool
}

func (r *citationReadRecorder) ListDecisionCitationPage(ctx context.Context, page store.PageQuery) ([]core.DecisionCitation, int, error) {
	r.pages = append(r.pages, page)
	if r.err != nil {
		return nil, 0, r.err
	}
	rows, total, err := r.Store.ListDecisionCitationPage(ctx, page)
	if r.nilRows && len(rows) == 0 {
		rows = nil
	}
	return rows, total, err
}

func (r *citationReadRecorder) ListDecisionCitations(ctx context.Context) ([]core.DecisionCitation, error) {
	r.otherReads = append(r.otherReads, "ListDecisionCitations")
	return r.Store.ListDecisionCitations(ctx)
}

func (r *citationReadRecorder) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	r.otherReads = append(r.otherReads, "ListDecisions")
	return r.Store.ListDecisions(ctx)
}

func (r *citationReadRecorder) GetDecision(ctx context.Context, id string) (core.Decision, error) {
	r.otherReads = append(r.otherReads, "GetDecision")
	return r.Store.GetDecision(ctx, id)
}

func (r *citationReadRecorder) ListRequirements(ctx context.Context, includeArchived bool) ([]core.Requirement, error) {
	r.otherReads = append(r.otherReads, "ListRequirements")
	return r.Store.ListRequirements(ctx, includeArchived)
}

func (r *citationReadRecorder) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	r.otherReads = append(r.otherReads, "GetRequirement")
	return r.Store.GetRequirement(ctx, id)
}

func (r *citationReadRecorder) GetRequirementVersion(ctx context.Context, id string, version int) (core.RequirementVersion, error) {
	r.otherReads = append(r.otherReads, "GetRequirementVersion")
	return r.Store.GetRequirementVersion(ctx, id, version)
}

func (r *citationReadRecorder) ListRequirementVersions(ctx context.Context, id string) ([]core.RequirementVersion, error) {
	r.otherReads = append(r.otherReads, "ListRequirementVersions")
	return r.Store.ListRequirementVersions(ctx, id)
}

func (r *citationReadRecorder) ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error) {
	r.otherReads = append(r.otherReads, "ListSystemDesigns")
	return r.Store.ListSystemDesigns(ctx, includeArchived)
}

func (r *citationReadRecorder) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	r.otherReads = append(r.otherReads, "GetSystemDesign")
	return r.Store.GetSystemDesign(ctx, id)
}

func (r *citationReadRecorder) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	r.otherReads = append(r.otherReads, "GetSystemDesignVersion")
	return r.Store.GetSystemDesignVersion(ctx, id, version)
}

func (r *citationReadRecorder) ListSystemDesignVersions(ctx context.Context, id string) ([]core.SystemDesignVersion, error) {
	r.otherReads = append(r.otherReads, "ListSystemDesignVersions")
	return r.Store.ListSystemDesignVersions(ctx, id)
}

// seedDecisionCitations writes two confirmed decisions, two requirements, and
// one System Design into workspace. The requirement titled Alpha and the
// System Design titled Alpha share a title, so the order proves that tier
// sorts before title.
func seedDecisionCitations(t *testing.T, st store.Store, workspace string) {
	t.Helper()
	ctx := insightWorkspaceContext(t.Context(), workspace)
	for range 2 {
		decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Citation fixture.", Context: "Fixture context.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
	}
	requirement := func(id, title, body string) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title}, core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	requirement("req-beta", "Beta", "Follows DEC-2 and DEC-1.")
	requirement("req-alpha", "Alpha", "Follows DEC-1; DEC-10 is not a decision here.")
	_, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-alpha", Title: "Alpha", Category: "Component design"}, core.SystemDesignVersion{Content: insightDesignContent("# Alpha\n\nFollows DEC-1."), Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, "design-alpha", version.Version); err != nil {
		t.Fatal(err)
	}
}

// requireFallbackReadsRecorded calls each read the handler must not make once,
// so an empty record later means that none ran. It then clears the record.
func (r *citationReadRecorder) requireFallbackReadsRecorded(t *testing.T, ctx context.Context, requirementID string) {
	t.Helper()
	reads := []func() error{
		func() error { _, err := r.ListDecisionCitations(ctx); return err },
		func() error { _, err := r.ListDecisions(ctx); return err },
		func() error { _, err := r.GetDecision(ctx, "DEC-1"); return err },
		func() error { _, err := r.ListRequirements(ctx, false); return err },
		func() error { _, err := r.GetRequirement(ctx, requirementID); return err },
		func() error { _, err := r.GetRequirementVersion(ctx, requirementID, 1); return err },
		func() error { _, err := r.ListRequirementVersions(ctx, requirementID); return err },
		func() error { _, err := r.ListSystemDesigns(ctx, false); return err },
		func() error { _, err := r.GetSystemDesign(ctx, "design-absent"); return ignoreNotFound(err) },
		func() error { _, err := r.GetSystemDesignVersion(ctx, "design-absent", 1); return ignoreNotFound(err) },
		func() error { _, err := r.ListSystemDesignVersions(ctx, "design-absent"); return ignoreNotFound(err) },
	}
	r.otherReads = nil
	for i, read := range reads {
		if err := read(); err != nil {
			t.Fatal(err)
		}
		if len(r.otherReads) != i+1 {
			t.Fatalf("the recorder holds %v after %d reads", r.otherReads, i+1)
		}
	}
	r.otherReads = nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// seedDecisionCitationWindow writes two confirmed decisions into workspace and
// 101 requirements that each cite the first one. It returns the 101 citations
// in the order the route serves them. The requirements are written last first,
// so insertion order cannot pass for the served order.
func seedDecisionCitationWindow(t *testing.T, st store.Store, workspace string) []core.DecisionCitation {
	t.Helper()
	ctx := insightWorkspaceContext(t.Context(), workspace)
	for _, id := range []string{"DEC-1", "DEC-2"} {
		if _, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Window fixture.", Context: "Window context.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ConfirmDecision(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	citations := make([]core.DecisionCitation, 101)
	for i := range citations {
		citations[i] = core.DecisionCitation{DecisionID: "DEC-1", Tier: core.DecisionSweepTierRequirement, DocumentID: fmt.Sprintf("req-window-%03d", i+1), Title: fmt.Sprintf("Window %03d", i+1), Version: 1}
	}
	for _, citation := range slices.Backward(citations) {
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: citation.DocumentID, Title: citation.Title}, core.RequirementVersion{Content: "# " + citation.Title + "\n\nFollows DEC-1.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, citation.DocumentID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	return citations
}

// TestDecisionCitationDefaultWindow covers the page of
// GET /v1/decision-citations: one decision that 101 documents cite and one that
// none cites (DEC-197 rule 5; component-http-api).
func TestDecisionCitationDefaultWindow(t *testing.T) {
	inner := store.NewMemory()
	want := seedDecisionCitationWindow(t, inner, "demo")
	recorder := &citationReadRecorder{Store: inner}
	server := NewServer(recorder)
	server.Workspace, server.BearerToken = "demo", "token"
	get := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/decision-citations"+query, nil)
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	read := func(query string) ([]core.DecisionCitation, []string) {
		t.Helper()
		response := get(query)
		if response.Code != http.StatusOK {
			t.Fatalf("%q: status=%d body=%s", query, response.Code, response.Body.String())
		}
		var body map[string][]core.DecisionCitation
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body) != 1 || body["items"] == nil {
			t.Fatalf("%q: body %.200s, err %v, want only items", query, response.Body.String(), err)
		}
		header := response.Header()
		return body["items"], []string{header.Get("X-Conveyor-Total"), header.Get("X-Conveyor-Limit"), header.Get("X-Conveyor-Offset")}
	}

	rows, paging := read("")
	if len(rows) != 100 {
		t.Fatalf("default page: %d rows, want 100", len(rows))
	}
	if !reflect.DeepEqual(rows, want[:100]) {
		t.Fatalf("default page = %+v\nwant %+v", rows, want[:100])
	}
	if !slices.Equal(paging, []string{"101", "100", "0"}) {
		t.Fatalf("default page: total, limit, offset = %q", paging)
	}

	first, paging := read("?limit=1")
	if !reflect.DeepEqual(first, want[:1]) || !slices.Equal(paging, []string{"101", "1", "0"}) {
		t.Fatalf("limit=1: %+v, total, limit, offset = %q, want %+v", first, paging, want[:1])
	}
	last, paging := read("?limit=100&offset=100")
	if !reflect.DeepEqual(last, want[100:]) || !slices.Equal(paging, []string{"101", "100", "100"}) {
		t.Fatalf("limit=100&offset=100: %+v, total, limit, offset = %q, want %+v", last, paging, want[100:])
	}
	if first[0].DecisionID != last[0].DecisionID {
		t.Fatalf("the first citation is of %s and the last of %s, want one decision", first[0].DecisionID, last[0].DecisionID)
	}
	joined := append(slices.Clone(rows), last...)
	if !reflect.DeepEqual(joined, want) {
		t.Fatalf("the two pages hold %d citations, want the %d seeded ones in order", len(joined), len(want))
	}
	// DEC-2 is a decision of this workspace that no document cites.
	if decision, err := inner.GetDecision(insightWorkspaceContext(t.Context(), "demo"), "DEC-2"); err != nil || decision.ID != "DEC-2" {
		t.Fatalf("uncited decision = %+v, err %v", decision, err)
	}
	if slices.ContainsFunc(joined, func(citation core.DecisionCitation) bool { return citation.DecisionID == "DEC-2" }) {
		t.Fatal("the uncited decision is on a page")
	}

	for _, nilRows := range []bool{false, true} {
		recorder.nilRows = nilRows
		past := get("?limit=200&offset=101")
		if past.Code != http.StatusOK || past.Body.String() != "{\"items\":[]}\n" || past.Header().Get("X-Conveyor-Total") != "101" {
			t.Fatalf("past the end, nil rows %t: status=%d total=%q body=%q", nilRows, past.Code, past.Header().Get("X-Conveyor-Total"), past.Body.String())
		}
	}
	recorder.nilRows = false

	// A valid request reads one page and nothing else.
	recorder.requireFallbackReadsRecorded(t, insightWorkspaceContext(t.Context(), "demo"), "req-window-001")
	recorder.pages = nil
	read("?limit=2&offset=3")
	if !slices.Equal(recorder.pages, []store.PageQuery{{Limit: 2, Offset: 3}}) || len(recorder.otherReads) != 0 {
		t.Fatalf("valid page: page reads %+v, other reads %v, want one page read", recorder.pages, recorder.otherReads)
	}
	recorder.pages = nil
	for _, query := range []string{
		"limit=0", "limit=201", "limit=-1", "limit=many", "limit=", "limit=1&limit=2", "offset=1",
		"limit=1&offset=-1", "limit=1&offset=2147483648", "limit=1&offset=many", "limit=1&offset=1&offset=2",
	} {
		response := get("?" + query)
		if response.Code != http.StatusBadRequest || response.Header().Get("X-Conveyor-Total") != "" {
			t.Fatalf("%s: status=%d headers=%v body=%s, want 400 without paging", query, response.Code, response.Header(), response.Body.String())
		}
		if len(recorder.pages) != 0 || len(recorder.otherReads) != 0 {
			t.Fatalf("%s: page reads %+v, other reads %v, want none", query, recorder.pages, recorder.otherReads)
		}
	}
}

// TestDecisionCitationsHTTP covers GET /v1/decision-citations: the response
// shape and order, the empty list, workspace scoping, the view_workspace
// capability, one store read per request, and a store failure
// (component-document-corpus, Decision citations;
// req-document-operating-surfaces AC-7.1, AC-8.5).
func TestDecisionCitationsHTTP(t *testing.T) {
	inner := store.NewMemory()
	seedDecisionCitations(t, inner, "demo")
	otherCtx := insightWorkspaceContext(t.Context(), "other")
	decision, err := inner.ProposeDecision(otherCtx, core.Decision{Statement: "Other fixture.", Context: "Other context.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	_, version, err := inner.CreateRequirement(otherCtx, core.Requirement{ID: "req-other", Title: "Other"}, core.RequirementVersion{Content: "# Other\n\nFollows " + decision.ID + ".", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = inner.ConfirmRequirementVersion(otherCtx, "req-other", version.Version); err != nil {
		t.Fatal(err)
	}

	recorder := &citationReadRecorder{Store: inner}
	server := NewServer(recorder)
	members := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}, {ID: "other"}, {ID: "empty"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"viewer":   {"demo": core.WorkspaceRoleViewer, "other": core.WorkspaceRoleViewer, "empty": core.WorkspaceRoleViewer},
			"outsider": {"other": core.WorkspaceRoleViewer},
		},
	}
	server.Workspaces, server.Memberships = members, members
	server.Credentials = staticCredentialVerifier{
		"viewer":   {ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"outsider": {ID: "pat_outsider", OwnerUserID: "outsider", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	call := func(token, workspace string, page ...string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/decision-citations?workspace_id="+workspace+strings.Join(page, ""), nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	decode := func(response *httptest.ResponseRecorder) []map[string]any {
		t.Helper()
		var body map[string]json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("body %s: %v", response.Body.String(), err)
		}
		if len(body) != 1 || body["items"] == nil {
			t.Fatalf("body keys = %s, want only items", response.Body.String())
		}
		var items []map[string]any
		if err := json.Unmarshal(body["items"], &items); err != nil {
			t.Fatal(err)
		}
		return items
	}

	members.capabilityCalls = nil
	response := call("viewer", "demo")
	if response.Code != http.StatusOK {
		t.Fatalf("viewer status=%d body=%s", response.Code, response.Body.String())
	}
	// Workspace resolution checks membership, then the route checks
	// view_workspace; durable stores answer both from one memoized binding.
	if !reflect.DeepEqual(members.capabilityCalls, []core.Capability{core.CapabilityViewWorkspace, core.CapabilityViewWorkspace}) {
		t.Fatalf("capability calls = %v, want only view_workspace", members.capabilityCalls)
	}
	item := func(decisionID, tier, documentID, title string) map[string]any {
		return map[string]any{"decision_id": decisionID, "tier": tier, "document_id": documentID, "title": title, "version": float64(1)}
	}
	want := []map[string]any{
		item("DEC-1", "requirement", "req-alpha", "Alpha"),
		item("DEC-1", "requirement", "req-beta", "Beta"),
		item("DEC-1", "system_design", "design-alpha", "Alpha"),
		item("DEC-2", "requirement", "req-beta", "Beta"),
	}
	if got := decode(response); !reflect.DeepEqual(got, want) {
		t.Fatalf("demo items = %v\nwant %v", got, want)
	}
	if !slices.Equal(recorder.pages, []store.PageQuery{{Limit: 100}}) || len(recorder.otherReads) != 0 {
		t.Fatalf("store reads: pages=%+v others=%v, want one citation page and no other", recorder.pages, recorder.otherReads)
	}
	recorder.requireFallbackReadsRecorded(t, insightWorkspaceContext(t.Context(), "demo"), "req-alpha")

	// Workspace scoping: the other workspace sees only its own citation, and
	// a workspace with no document answers an empty list, never null.
	if got := decode(call("viewer", "other")); !reflect.DeepEqual(got, []map[string]any{item(decision.ID, "requirement", "req-other", "Other")}) {
		t.Fatalf("other items = %v", got)
	}
	empty := call("viewer", "empty")
	if empty.Code != http.StatusOK || empty.Body.String() != "{\"items\":[]}\n" {
		t.Fatalf("empty status=%d body=%q", empty.Code, empty.Body.String())
	}

	// Without view_workspace in the workspace, or without a credential, the
	// read is refused before any store read. The refusal comes before the page
	// check too, so a bad page tells an outsider nothing.
	members.capabilityCalls, recorder.pages = nil, nil
	if refused := call("viewer", "demo", "&limit=0"); refused.Code != http.StatusBadRequest {
		t.Fatalf("viewer bad page status=%d body=%s", refused.Code, refused.Body.String())
	}
	viewerCalls := slices.Clone(members.capabilityCalls)
	for _, page := range []string{"&limit=0", ""} {
		if refused := call("outsider", "demo", page); refused.Code != http.StatusNotFound || refused.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("outsider %q status=%d body=%s", page, refused.Code, refused.Body.String())
		}
		if refused := call("", "demo", page); refused.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %q status=%d body=%s", page, refused.Code, refused.Body.String())
		}
	}
	if !slices.Equal(viewerCalls, []core.Capability{core.CapabilityViewWorkspace, core.CapabilityViewWorkspace}) {
		t.Fatalf("bad page capability calls = %v, want view_workspace checked first", viewerCalls)
	}
	if len(recorder.pages) != 0 || len(recorder.otherReads) != 0 {
		t.Fatalf("refused requests read pages %+v and %v", recorder.pages, recorder.otherReads)
	}

	// A failed read answers a generic error without a count. The same request
	// carries the paging headers when the read works.
	paging := []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"}
	served := call("viewer", "demo", "&limit=2&offset=1")
	for i, value := range []string{"4", "2", "1"} {
		if got := served.Header().Get(paging[i]); served.Code != http.StatusOK || got != value {
			t.Fatalf("status=%d %s=%q, want %q", served.Code, paging[i], got, value)
		}
	}
	recorder.pages, recorder.err = nil, errors.New("database unavailable")
	failed := call("viewer", "demo", "&limit=2&offset=1")
	if !slices.Equal(recorder.pages, []store.PageQuery{{Limit: 2, Offset: 1}}) {
		t.Fatalf("failed read pages = %+v, want one", recorder.pages)
	}
	if failed.Code != http.StatusInternalServerError || failed.Body.String() != "internal server error\n" {
		t.Fatalf("store failure status=%d body=%q", failed.Code, failed.Body.String())
	}
	for _, header := range paging {
		if values := failed.Header().Values(header); len(values) != 0 {
			t.Fatalf("store failure carries %s = %q", header, values)
		}
	}
}
