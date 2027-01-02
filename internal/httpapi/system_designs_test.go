package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestSystemDesignViewSerializesDriftDetectedAt(t *testing.T) {
	detectedAt := time.Date(2026, 8, 26, 7, 0, 0, 0, time.UTC)
	view := buildSystemDesignView(core.SystemDesign{ID: "design-monitor"}, nil, []monitor.Drift{{
		ID: "drift-1", SystemDesignID: "design-monitor", DetectedAt: detectedAt,
	}})
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Drift []map[string]json.RawMessage `json:"drift"`
	}
	if err = json.Unmarshal(raw, &response); err != nil || len(response.Drift) != 1 || len(response.Drift[0]["detected_at"]) == 0 {
		t.Fatalf("system design drift detected_at missing: json=%s err=%v", raw, err)
	}
}

func TestSystemDesignArchiveRESTLifecycle(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	document, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archive-api", Title: "Archive API", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Archive\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	replacement, replacementVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archive-replacement-api", Title: "Archive replacement API", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, replacement.ID, replacementVersion.Version); err != nil {
		t.Fatal(err)
	}
	archivedReplacement, archivedVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archive-retired-api", Title: "Archived replacement API", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Archived replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, archivedReplacement.ID, archivedVersion.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveSystemDesign(ctx, archivedReplacement.ID, "archive-operator", nil); err != nil {
		t.Fatal(err)
	}
	unconfirmed, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archive-unconfirmed-api", Title: "Unconfirmed replacement API", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Unconfirmed replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Conveyor-Actor", "archive-operator")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	archiveBody := `{"superseded_by":["` + replacement.ID + `"]}`
	if response := call(http.MethodPost, "/v1/system-designs/"+document.ID+"/archive", archiveBody); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"superseded_by":["`+replacement.ID+`"]`) {
		t.Fatalf("archive status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/v1/system-designs", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), document.ID) {
		t.Fatalf("default list status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/v1/system-designs?include_archived=true", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"archived":true`) {
		t.Fatalf("archived list status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPost, "/v1/system-designs/"+document.ID+"/versions/1/confirm", ""); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"system_design_archived"`) {
		t.Fatalf("confirm status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPost, "/v1/system-designs/"+document.ID+"/restore", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"archived":true`) || strings.Contains(response.Body.String(), `"superseded_by"`) {
		t.Fatalf("restore status=%d body=%s", response.Code, response.Body.String())
	}
	for _, test := range []struct{ id, reason string }{
		{"missing", "unknown in this workspace"},
		{document.ID, "document being archived"},
		{archivedReplacement.ID, "is archived"},
		{unconfirmed.ID, "has no confirmed version"},
	} {
		response := call(http.MethodPost, "/v1/system-designs/"+document.ID+"/archive", `{"superseded_by":["`+test.id+`"]}`)
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"superseded_by_invalid"`) || !strings.Contains(response.Body.String(), `"document_id":"`+test.id+`"`) || !strings.Contains(response.Body.String(), test.reason) {
			t.Fatalf("invalid successor %s status=%d body=%s", test.id, response.Code, response.Body.String())
		}
	}
}

type countingSystemDesignStore struct {
	store.Store
	lists, wholeLists, versionBatches, driftCounts, wholeDriftCounts, singularVersions, singularEvents int
	selections                                                                                         []store.DocumentVersionSelection
	driftIDs                                                                                           []string
	driftErr                                                                                           error
}

func (s *countingSystemDesignStore) ListSystemDesignPage(ctx context.Context, includeArchived bool, page store.PageQuery) ([]core.SystemDesign, int, error) {
	s.lists++
	return s.Store.ListSystemDesignPage(ctx, includeArchived, page)
}
func (s *countingSystemDesignStore) ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error) {
	s.wholeLists++
	return s.Store.ListSystemDesigns(ctx, includeArchived)
}
func (s *countingSystemDesignStore) ListSystemDesignVersionSummaries(ctx context.Context, selections []store.DocumentVersionSelection) (map[string][]core.SystemDesignVersion, error) {
	s.versionBatches++
	s.selections = append(s.selections, selections...)
	return s.Store.ListSystemDesignVersionSummaries(ctx, selections)
}
func (s *countingSystemDesignStore) ListPageDesignDriftCounts(ctx context.Context, designIDs []string) (map[string]int, error) {
	s.driftCounts++
	s.driftIDs = append(s.driftIDs, designIDs...)
	if s.driftErr != nil {
		return nil, s.driftErr
	}
	return s.Store.ListPageDesignDriftCounts(ctx, designIDs)
}
func (s *countingSystemDesignStore) ListActiveSystemDesignDriftCounts(ctx context.Context) (map[string]int, error) {
	s.wholeDriftCounts++
	return s.Store.ListActiveSystemDesignDriftCounts(ctx)
}
func (s *countingSystemDesignStore) ListSystemDesignVersions(ctx context.Context, id string) ([]core.SystemDesignVersion, error) {
	s.singularVersions++
	return s.Store.ListSystemDesignVersions(ctx, id)
}
func (s *countingSystemDesignStore) ListSystemDesignEvents(ctx context.Context, id string) ([]core.Event, error) {
	s.singularEvents++
	return s.Store.ListSystemDesignEvents(ctx, id)
}

func TestListSystemDesignsUsesBoundedStoreRounds(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	base := store.NewMemory()
	for _, id := range []string{"design-a", "design-b", "design-c"} {
		document, version, err := base.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Architecture"}, core.SystemDesignVersion{
			Content: "# " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = base.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	monitors := base.(monitor.Store)
	for i, designID := range []string{"design-a", "design-b", "design-b", "design-c"} {
		if _, _, err := monitors.RecordDrift(ctx, monitor.Drift{ID: fmt.Sprintf("bounded-%d", i), WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush, SystemDesignID: designID, SystemDesignVersion: 1, TaskID: "bounded", DetectedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(monitored bool, driftErr error) (*countingSystemDesignStore, *httptest.ResponseRecorder) {
		counting := &countingSystemDesignStore{Store: base, driftErr: driftErr}
		server := NewServer(counting)
		server.Workspace = "demo"
		if monitored {
			server.Monitor = &monitor.Service{Store: monitors, WorkspaceID: "demo", Enabled: true}
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/system-designs?limit=2&offset=1", nil)))
		return counting, response
	}
	// The page holds the second and third designs. Each joined read runs once
	// and names those two alone, and no read covers the whole workspace.
	pageIDs := []string{"design-b", "design-c"}
	pagePairs := []store.DocumentVersionSelection{{ID: "design-b", CurrentVersion: 1}, {ID: "design-c", CurrentVersion: 1}}
	for _, monitored := range []bool{true, false} {
		counting, response := read(monitored, nil)
		var views []systemDesignSummary
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &views) != nil || len(views) != 2 {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		wantDrift, wantRounds, wantIDs := []int{2, 1}, 1, pageIDs
		if !monitored {
			wantDrift, wantRounds, wantIDs = []int{0, 0}, 0, nil
		}
		for i, view := range views {
			if view.Document.ID != pageIDs[i] || view.CurrentVersion == nil || view.DriftCount != wantDrift[i] {
				t.Fatalf("monitored=%t row %d = %+v, want %s with drift count %d", monitored, i, view, pageIDs[i], wantDrift[i])
			}
		}
		if counting.lists != 1 || counting.versionBatches != 1 || counting.driftCounts != wantRounds || counting.wholeLists != 0 || counting.wholeDriftCounts != 0 || counting.singularVersions != 0 || counting.singularEvents != 0 {
			t.Fatalf("store rounds lists=%d version_batches=%d drift_counts=%d whole_lists=%d whole_drift_counts=%d singular_versions=%d singular_events=%d", counting.lists, counting.versionBatches, counting.driftCounts, counting.wholeLists, counting.wholeDriftCounts, counting.singularVersions, counting.singularEvents)
		}
		if !slices.Equal(counting.selections, pagePairs) || !slices.Equal(counting.driftIDs, wantIDs) {
			t.Fatalf("joined reads named versions %+v and drift of %v, want %+v and %v", counting.selections, counting.driftIDs, pagePairs, wantIDs)
		}
	}
	captureStandardLog(t)
	_, response := read(true, errors.New("private drift cause"))
	requireCorpusPageAnswer(t, "failed drift count", response, nil, corpusArrayPageAnswer{status: http.StatusInternalServerError, body: "internal server error\n"})
}

func TestSystemDesignAndDecisionHTTPConfirmationContracts(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	document, first, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-dispatch", Title: "Dispatch", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Dispatch\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	sibling := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "sibling")
	if _, _, err = st.CreateSystemDesign(sibling, core.SystemDesign{ID: document.ID, Title: "Sibling", Category: "Operations"}, core.SystemDesignVersion{
		Content: "# Sibling\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - cmd/**\n```", Origin: core.SystemDesignOriginOperator,
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()

	list := httptest.NewRecorder()
	handler.ServeHTTP(list, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/system-designs", nil)))
	var views []systemDesignSummary
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &views) != nil || len(views) != 1 || views[0].Document.Title != "Dispatch" || len(views[0].PendingVersions) != 1 {
		t.Fatalf("list status=%d views=%+v body=%s", list.Code, views, list.Body.String())
	}
	if strings.Contains(list.Body.String(), "# Dispatch") || strings.Contains(list.Body.String(), `"lineage"`) || strings.Contains(list.Body.String(), `"versions"`) {
		t.Fatalf("collection leaked detail payload: %s", list.Body.String())
	}
	detail := httptest.NewRecorder()
	handler.ServeHTTP(detail, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/system-designs/design-dispatch", nil)))
	var detailView systemDesignView
	if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &detailView) != nil || detailView.PendingVersions[0].Content == "" {
		t.Fatalf("detail status=%d view=%+v body=%s", detail.Code, detailView, detail.Body.String())
	}
	assertDetailHasNoDocumentEvents(t, detail.Body.Bytes())
	// The workspace's own two events reach History through the events route;
	// the sibling workspace's same-ID document contributes none.
	events := httptest.NewRecorder()
	handler.ServeHTTP(events, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/system-designs/design-dispatch/events", nil)))
	var eventPage store.DocumentEventPage
	if events.Code != http.StatusOK || json.Unmarshal(events.Body.Bytes(), &eventPage) != nil || len(eventPage.Events) != 2 || eventPage.Total != 2 {
		t.Fatalf("events status=%d page=%+v body=%s", events.Code, eventPage, events.Body.String())
	}

	confirm := func(version, expected int) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/system-designs/design-dispatch/versions/"+strconv.Itoa(version)+"/confirm", nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("If-Match", `"`+strconv.Itoa(expected)+`"`)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := confirm(first.Version, 0); response.Code != http.StatusOK {
		t.Fatalf("confirm status=%d body=%s", response.Code, response.Body.String())
	}
	second, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: "# Dispatch v2\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n    - internal/workorder/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if response := confirm(second.Version, 0); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"current_version":1`) {
		t.Fatalf("stale confirm status=%d body=%s", response.Code, response.Body.String())
	}
	if response := confirm(second.Version, 1); response.Code != http.StatusOK {
		t.Fatalf("second confirm status=%d body=%s", response.Code, response.Body.String())
	}
	third, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: "# Dispatch v3\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: "# Dispatch v4\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n    - internal/workorder/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if response := confirm(fourth.Version, second.Version); response.Code != http.StatusOK {
		t.Fatalf("later confirm status=%d body=%s", response.Code, response.Body.String())
	}
	if skipped, getErr := st.GetSystemDesignVersion(ctx, document.ID, third.Version); getErr != nil || !skipped.Dismissed || skipped.Confirmed {
		t.Fatalf("skipped version=%+v err=%v", skipped, getErr)
	}

	propose := func(body string) core.Decision {
		request := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusCreated {
			t.Fatalf("propose decision status=%d body=%s", response.Code, response.Body.String())
		}
		var decision core.Decision
		if err := json.Unmarshal(response.Body.Bytes(), &decision); err != nil {
			t.Fatal(err)
		}
		return decision
	}
	firstDecision := propose(`{"statement":"Keep dispatch event-derived.","context":"Lineage rebuilds from history.","alternatives_rejected":"Mutable edges lose provenance.","origin":"operator"}`)
	confirmDecision := httptest.NewRequest(http.MethodPost, "/v1/decisions/"+firstDecision.ID+"/confirm", nil)
	confirmDecision.Header.Set("Authorization", "Bearer token")
	confirmedDecision := httptest.NewRecorder()
	handler.ServeHTTP(confirmedDecision, confirmDecision)
	if confirmedDecision.Code != http.StatusOK || !strings.Contains(confirmedDecision.Body.String(), `"status":"confirmed"`) {
		t.Fatalf("confirm decision status=%d body=%s", confirmedDecision.Code, confirmedDecision.Body.String())
	}
	secondDecision := propose(`{"statement":"Project governance from the event log.","context":"All edges need provenance.","alternatives_rejected":"A mutable graph can drift.","origin":"operator","supersedes":"` + firstDecision.ID + `"}`)
	if firstDecision.ID != "DEC-1" || secondDecision.ID != "DEC-2" {
		t.Fatalf("decision identities first=%s second=%s", firstDecision.ID, secondDecision.ID)
	}
	dismissDecision := httptest.NewRequest(http.MethodPost, "/v1/decisions/"+secondDecision.ID+"/dismiss", nil)
	dismissDecision.Header.Set("Authorization", "Bearer token")
	dismissDecision.Header.Set("X-Conveyor-Actor", "dashboard-operator")
	dismissedDecision := httptest.NewRecorder()
	handler.ServeHTTP(dismissedDecision, dismissDecision)
	if dismissedDecision.Code != http.StatusOK || !strings.Contains(dismissedDecision.Body.String(), `"status":"dismissed"`) || !strings.Contains(dismissedDecision.Body.String(), `"dismissed_by":"user:local-operator"`) {
		t.Fatalf("dismiss decision status=%d body=%s", dismissedDecision.Code, dismissedDecision.Body.String())
	}
	confirmDismissed := httptest.NewRequest(http.MethodPost, "/v1/decisions/"+secondDecision.ID+"/confirm", nil)
	confirmDismissed.Header.Set("Authorization", "Bearer token")
	confirmDismissedResponse := httptest.NewRecorder()
	handler.ServeHTTP(confirmDismissedResponse, confirmDismissed)
	if confirmDismissedResponse.Code != http.StatusConflict {
		t.Fatalf("confirm dismissed decision status=%d body=%s", confirmDismissedResponse.Code, confirmDismissedResponse.Body.String())
	}

	spoof := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(`{"statement":"Spoof.","context":"Bad provenance.","alternatives_rejected":"Server binding.","origin":"planning_session","origin_session_id":"forged"}`))
	spoof.Header.Set("Authorization", "Bearer token")
	spoofResponse := httptest.NewRecorder()
	handler.ServeHTTP(spoofResponse, spoof)
	if spoofResponse.Code != http.StatusBadRequest {
		t.Fatalf("spoofed decision status=%d body=%s", spoofResponse.Code, spoofResponse.Body.String())
	}
	badID := httptest.NewRequest(http.MethodPost, "/v1/system-designs", strings.NewReader("{\"id\":\"bad/id\",\"title\":\"Bad\",\"category\":\"Architecture\",\"content\":\"# Bad\\n\\n```conveyor:governs\\n- repo: conveyor\\n  paths:\\n    - internal/**\\n```\"}"))
	badID.Header.Set("Authorization", "Bearer token")
	badIDResponse := httptest.NewRecorder()
	handler.ServeHTTP(badIDResponse, badID)
	if badIDResponse.Code != http.StatusBadRequest {
		t.Fatalf("unsafe design id status=%d body=%s", badIDResponse.Code, badIDResponse.Body.String())
	}
}

func TestDecisionSupersessionSweepHTTPProjectionAndDismissal(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	createRequirement := func(id, content string) {
		t.Helper()
		requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{
			Content: "# " + content, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep decision citations current."}}, Origin: core.RequirementOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	createRequirement("req-stale", "DEC-1 governs this requirement.")
	createRequirement("req-boundary", "DEC-18 governs this requirement.")
	first, err := st.ProposeDecision(ctx, core.Decision{Statement: "Use the first mechanism.", Context: "The corpus needs a stable choice.", AlternativesRejected: "No decision loses traceability.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if first, err = st.ConfirmDecision(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := st.ProposeDecision(ctx, core.Decision{Statement: "Use the replacement mechanism.", Context: "The prior choice is retired.", AlternativesRejected: "Keeping both choices live is ambiguous.", Origin: core.DecisionOriginOperator, Supersedes: first.ID})
	if err != nil {
		t.Fatal(err)
	}
	if second, err = st.ConfirmDecision(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if second.Supersedes != first.ID || len(second.Sweep.Entries) != 1 || second.Sweep.Entries[0].DocumentID != "req-stale" || second.Sweep.Clean {
		t.Fatalf("confirmed replacement=%+v", second)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	for _, path := range []string{"/v1/decisions", "/v1/decisions/" + second.ID} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"supersedes":"`+first.ID+`"`) || !strings.Contains(response.Body.String(), `"document_id":"req-stale"`) || strings.Contains(response.Body.String(), `"document_id":"req-boundary"`) {
			t.Fatalf("read %s status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	predecessor := httptest.NewRecorder()
	handler.ServeHTTP(predecessor, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/decisions/"+first.ID, nil)))
	if predecessor.Code != http.StatusOK || !strings.Contains(predecessor.Body.String(), `"superseded_by":"`+second.ID+`"`) {
		t.Fatalf("predecessor status=%d body=%s", predecessor.Code, predecessor.Body.String())
	}

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+second.ID+"/sweep/requirement/req-stale/dismiss", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized dismissal status=%d body=%s", unauthorized.Code, unauthorized.Body.String())
	}
	dismiss := httptest.NewRequest(http.MethodPost, "/v1/decisions/"+second.ID+"/sweep/requirement/req-stale/dismiss", nil)
	dismiss.Header.Set("Authorization", "Bearer token")
	dismissed := httptest.NewRecorder()
	handler.ServeHTTP(dismissed, dismiss)
	if dismissed.Code != http.StatusOK || !strings.Contains(dismissed.Body.String(), `"status":"dismissed"`) || !strings.Contains(dismissed.Body.String(), `"resolved_by":"user:local-operator"`) {
		t.Fatalf("dismissal status=%d body=%s", dismissed.Code, dismissed.Body.String())
	}
	detail := httptest.NewRecorder()
	handler.ServeHTTP(detail, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/decisions/"+second.ID, nil)))
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"clean":true`) {
		t.Fatalf("clean detail status=%d body=%s", detail.Code, detail.Body.String())
	}
}

func TestSystemDesignOnlyProposalDismissalArchiveHTTP(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	id := "only-proposal"
	_, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Architecture"}, core.SystemDesignVersion{Content: "# Proposal\n\n```conveyor:governs\n- repo: conveyor\n  paths: [internal/**]\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.Workspace, s.BearerToken = "demo", "token"
	handler := s.Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	base := "/v1/system-designs/" + id
	response := call(http.MethodPost, base+"/versions/1/dismiss", `{"note":"No longer needed"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("dismiss=%d %s", response.Code, response.Body)
	}
	var body map[string]json.RawMessage
	if err = json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = json.Unmarshal(body["document"], &doc); err != nil {
		t.Fatal(err)
	}
	if doc["archived"] != true || doc["archive_reason"] != core.ArchiveReasonOnlyProposalDismissed || doc["archive_note"] != "No longer needed" {
		t.Fatalf("projection=%v", doc)
	}
	response = call(http.MethodGet, base, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"archive_reason":"only_proposal_dismissed"`) {
		t.Fatalf("get=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/system-designs", "")
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), id) {
		t.Fatalf("live list=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/system-designs?include_archived=true", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) {
		t.Fatalf("archive list=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodPost, base+"/restore", "")
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "no confirmed version to restore to") {
		t.Fatalf("restore=%d %s", response.Code, response.Body)
	}
	// A new proposal reopens the dismissed draft.
	response = call(http.MethodPost, base+"/versions", `{"content":"# Second try\n\n`+"```"+`conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/drafts/**\n`+"```"+`"}`)
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), `"version":2`) {
		t.Fatalf("propose again=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/system-designs", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) {
		t.Fatalf("live list after the reopening=%d %s", response.Code, response.Body)
	}
	if response = call(http.MethodPost, base+"/versions/2/dismiss", ""); response.Code != http.StatusOK {
		t.Fatalf("dismiss again=%d %s", response.Code, response.Body)
	}
	// The create route never reopens it. Only the version route does.
	response = call(http.MethodPost, "/v1/system-designs", `{"id":"`+id+`","title":"Second try","category":"Architecture","content":"# Second try\n\n`+"```"+`conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/drafts/**\n`+"```"+`"}`)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"system_design_creation_disabled"`) {
		t.Fatalf("create again=%d %s", response.Code, response.Body)
	}
	if document, getErr := st.GetSystemDesign(ctx, id); getErr != nil || !document.Archived {
		t.Fatalf("document after the refused create=%+v err=%v", document, getErr)
	}
}

// A valid new design is refused before any write: no document, version, event,
// or proposal email. A request that is wrong in itself keeps its own answer.
func TestSystemDesignCreationIsRefused(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	content := "# Fresh\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	for _, test := range []struct {
		name  string
		body  map[string]string
		code  int
		wants string
	}{
		{"valid", map[string]string{"id": "design-fresh", "title": "Fresh", "category": "Architecture", "content": content}, http.StatusConflict, `"error":"system_design_creation_disabled"`},
		{"held ID", map[string]string{"id": "design-held", "title": "Fresh", "category": "Architecture", "content": content}, http.StatusConflict, `"error":"system_design_creation_disabled"`},
		{"no title", map[string]string{"id": "design-fresh", "category": "Architecture", "content": content}, http.StatusBadRequest, "title"},
		{"unsafe ID", map[string]string{"id": "bad/id", "title": "Fresh", "category": "Architecture", "content": content}, http.StatusBadRequest, "id"},
		{"no governs block", map[string]string{"id": "design-fresh", "title": "Fresh", "category": "Architecture", "content": "# Fresh"}, http.StatusBadRequest, "invalid system design content"},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := store.NewMemory()
			if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-held", Title: "Held", Category: "Architecture"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator}); err != nil {
				t.Fatal(err)
			}
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			wire, err := json.Marshal(test.body)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/system-designs", strings.NewReader(string(wire)))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.code || !strings.Contains(response.Body.String(), test.wants) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			designs, err := st.ListSystemDesigns(ctx, true)
			if err != nil || len(designs) != 1 {
				t.Fatalf("designs=%+v err=%v, want only the held one", designs, err)
			}
			versions, err := st.ListSystemDesignVersions(ctx, "design-held")
			if err != nil || len(versions) != 1 {
				t.Fatalf("held versions=%+v err=%v", versions, err)
			}
			if _, err = st.GetSystemDesign(ctx, "design-fresh"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("read of the refused design: %v", err)
			}
		})
	}
}

// decisionReadFault fails one of the reads behind the archive advice.
type decisionReadFault struct {
	store.Store
	version, decisions error
}

func (s *decisionReadFault) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	if s.version != nil {
		return core.SystemDesignVersion{}, s.version
	}
	return s.Store.GetSystemDesignVersion(ctx, id, version)
}

func (s *decisionReadFault) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	if s.decisions != nil {
		return nil, s.decisions
	}
	return s.Store.ListDecisions(ctx)
}

// Archiving a design warns about the active decisions that its confirmed text
// cites and that name no requirement and no code path. The warning never stops
// the archive, and a failed check says so instead of showing an empty list.
// case: AC-6.1
func TestSystemDesignArchiveWarnsAboutUnlinkedDecisions(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	text := func(prose string) string {
		return "# Retired\n\n" + prose + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	}
	broken := errors.New("read failed with Bearer abcdefghijklmnop1234567890")
	for _, test := range []struct {
		name string
		// confirmed and pending are the texts of the design's versions.
		confirmed, pending string
		fault              decisionReadFault
		want               []string
		unchecked          bool
	}{
		{name: "sorted, repeated and mixed", confirmed: "Follows DEC-10, DEC-2, DEC-10, DEC-3, DEC-4, DEC-5, DEC-6, DEC-7 and DEC-99.", want: []string{"DEC-2", "DEC-10"}},
		{name: "similar number", confirmed: "Follows DEC-100 and DEC-1x.", want: nil},
		{name: "requirement link alone", confirmed: "Follows DEC-3.", want: nil},
		{name: "code path alone", confirmed: "Follows DEC-4.", want: nil},
		{name: "no citation", confirmed: "Follows nothing.", want: nil},
		{name: "pending text", confirmed: "Follows DEC-2.", pending: "Follows DEC-10.", want: []string{"DEC-2"}},
		{name: "no confirmed version", pending: "Follows DEC-2.", want: nil},
		{name: "failed version read", confirmed: "Follows DEC-2.", fault: decisionReadFault{version: broken}, unchecked: true},
		{name: "failed decision read", confirmed: "Follows DEC-2.", fault: decisionReadFault{decisions: broken}, unchecked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := store.NewMemory()
			if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-link", Title: "Link"}, core.RequirementVersion{Content: "# Link", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Link."}}, Origin: core.RequirementOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.ConfirmRequirementVersion(ctx, "req-link", 1); err != nil {
				t.Fatal(err)
			}
			propose := func(ctx context.Context, decision core.Decision, confirm bool) {
				t.Helper()
				decision.Statement, decision.Context, decision.AlternativesRejected, decision.Origin = "Choose "+decision.ID+".", "Because.", "None.", core.DecisionOriginOperator
				if len(decision.RequirementIDs) > 0 || len(decision.Governs) > 0 {
					decision.Summary = "Choose."
				}
				if _, err := st.ProposeDecision(ctx, decision); err != nil {
					t.Fatal(err)
				}
				if confirm {
					if _, err := st.ConfirmDecision(ctx, decision.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			propose(ctx, core.Decision{ID: "DEC-1"}, true)
			propose(ctx, core.Decision{ID: "DEC-2"}, true)
			propose(ctx, core.Decision{ID: "DEC-3", RequirementIDs: []string{"req-link"}}, true)
			propose(ctx, core.Decision{ID: "DEC-4", Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/**"}}}}, true)
			propose(ctx, core.Decision{ID: "DEC-5"}, false)
			propose(ctx, core.Decision{ID: "DEC-6"}, true)
			propose(ctx, core.Decision{ID: "DEC-8", Supersedes: "DEC-6"}, true)
			propose(ctx, core.Decision{ID: "DEC-10"}, true)
			// DEC-7 is active only in another workspace.
			propose(store.WithWorkspace(ctx, "other"), core.Decision{ID: "DEC-7"}, true)

			first := cmp.Or(test.confirmed, test.pending)
			if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-retired", Title: "Retired", Category: "Architecture"}, core.SystemDesignVersion{Content: text(first), Origin: core.SystemDesignOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if test.confirmed != "" {
				if _, _, err := st.ConfirmSystemDesignVersion(ctx, "design-retired", 1); err != nil {
					t.Fatal(err)
				}
				if test.pending != "" {
					if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: "design-retired", Content: text(test.pending), Origin: core.SystemDesignOriginOperator}); err != nil {
						t.Fatal(err)
					}
				}
			}
			fault := test.fault
			fault.Store = st
			server := NewServer(&fault)
			server.Workspace, server.BearerToken = "demo", "token"
			call := func(action, body string) (int, map[string]any) {
				t.Helper()
				request := httptest.NewRequest(http.MethodPost, "/v1/system-designs/design-retired/"+action, strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer token")
				request.Header.Set("X-Request-Id", "archive-advice-1")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, request)
				var answer map[string]any
				if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
					t.Fatalf("%s status=%d body=%s: %v", action, response.Code, response.Body.String(), err)
				}
				return response.Code, answer
			}
			advice := func(answer map[string]any) (ids []string, unchecked bool) {
				if listed, held := answer["unlinked_decision_ids"].([]any); held {
					for _, id := range listed {
						ids = append(ids, id.(string))
					}
				}
				return ids, answer["decision_links_unchecked"] != nil
			}

			// A refused archive gives no advice, because nothing was archived.
			status, answer := call("archive", `{"superseded_by":["design-retired"]}`)
			if ids, unchecked := advice(answer); status != http.StatusConflict || len(ids) != 0 || unchecked {
				t.Fatalf("invalid successor status=%d answer=%v", status, answer)
			}
			captured, restoreLog := captureCrateLog(t)
			status, answer = call("archive", `{}`)
			restoreLog()
			ids, unchecked := advice(answer)
			// A failed check leaves one line that names its request and cause,
			// without the credential that the cause holds.
			var lines []string
			for _, line := range strings.Split(captured.String(), "\n") {
				if strings.Contains(line, "without a check of its decision links") {
					lines = append(lines, line)
				}
			}
			if test.unchecked {
				if len(lines) != 1 || !strings.Contains(lines[0], `request_id="archive-advice-1"`) || !strings.Contains(lines[0], "read failed") || strings.Contains(lines[0], "abcdefghijklmnop") {
					t.Fatalf("log of the failed check = %q", lines)
				}
			} else if len(lines) != 0 {
				t.Fatalf("log = %q, want no failed check", lines)
			}
			if status != http.StatusOK || !slices.Equal(ids, test.want) || unchecked != test.unchecked {
				t.Fatalf("archive status=%d answer=%v, want IDs %v and unchecked %t", status, answer, test.want, test.unchecked)
			}
			// The document stays flat beside the advice.
			if answer["id"] != "design-retired" || answer["archived"] != true || answer["title"] == nil || answer["SystemDesign"] != nil {
				t.Fatalf("archive answer=%v", answer)
			}
			if _, held := answer["unlinked_decision_ids"]; held != (len(test.want) > 0) {
				t.Fatalf("archive answer=%v, want the list only when it has an ID", answer)
			}
			if document, err := st.GetSystemDesign(ctx, "design-retired"); err != nil || !document.Archived {
				t.Fatalf("document after the archive=%+v err=%v", document, err)
			}
			if decision, err := st.GetDecision(ctx, "DEC-2"); err != nil || !decision.IsActive() || decision.Linked() {
				t.Fatalf("the archive changed DEC-2: %+v err=%v", decision, err)
			}
			if test.confirmed != "" {
				status, answer = call("restore", "")
				if ids, unchecked := advice(answer); status != http.StatusOK || answer["archived"] != false || len(ids) != 0 || unchecked {
					t.Fatalf("restore status=%d answer=%v", status, answer)
				}
			}
		})
	}
}

// sizeWarningsDesign returns a design body with the given numbers of steps and
// rules. Its governs block is fenced, so the measure drops it.
func sizeWarningsDesign(steps, rules int) string {
	var body strings.Builder
	body.WriteString("# Sizes\n\nThe part keeps records.\n\n## How it works\n\n")
	for index := 1; index <= steps; index++ {
		fmt.Fprintf(&body, "%d. Step %d runs.\n", index, index)
	}
	body.WriteString("\n## Rules\n\n")
	for index := 1; index <= rules; index++ {
		fmt.Fprintf(&body, "%d. Rule %d holds.\n", index, index)
	}
	body.WriteString("\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```")
	return body.String()
}

// The System Design detail read carries the shared size measure's sentences
// on each pending version that passes a limit, and never on current_version,
// versions, a dismissed version, or another read (req-short-documents REQ-3;
// DEC-188).
func TestSystemDesignDetailSizeWarnings(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	oversized, short := sizeWarningsDesign(9, 11), sizeWarningsDesign(2, 2)
	document, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-size", Title: "Sizes", Category: "Architecture"}, core.SystemDesignVersion{Content: oversized, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{oversized, short, oversized} {
		if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: content, Origin: core.SystemDesignOriginOperator}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err = st.DismissSystemDesignVersion(ctx, document.ID, 4); err != nil {
		t.Fatal(err)
	}
	want := core.DocumentSizeWarnings(core.SizeKindSystemDesign, core.SizeContent{Markdown: oversized})
	if !reflect.DeepEqual(want, []string{"This design has 9 steps (guideline: 8). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria.", "This design has 11 rules (guideline: 10). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."}) {
		t.Fatalf("shared measure sentences=%q", want)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	handler := server.Handler()
	read := func(path string) []byte {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}

	detail := read("/v1/system-designs/design-size")
	if got := sizeWarningsByVersion(t, detail); !reflect.DeepEqual(got, map[int][]string{2: want, 3: nil}) {
		t.Fatalf("pending size warnings=%q body=%s", got, detail)
	}
	// versions lists version 2 again, and current_version is oversized, but
	// only the pending entry carries the key.
	if count := strings.Count(string(detail), `"size_warnings"`); count != 1 {
		t.Fatalf("size_warnings keys=%d want 1 body=%s", count, detail)
	}
	for _, path := range []string{"/v1/system-designs", "/v1/system-designs/design-size/versions", "/v1/system-designs/design-size/events"} {
		if body := read(path); strings.Contains(string(body), "size_warnings") {
			t.Fatalf("GET %s carries size_warnings: %s", path, body)
		}
	}

	// Confirming version 3 dismisses the earlier proposal, version 2.
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, 3); err != nil {
		t.Fatal(err)
	}
	detail = read("/v1/system-designs/design-size")
	if got := sizeWarningsByVersion(t, detail); len(got) != 0 || strings.Contains(string(detail), "size_warnings") {
		t.Fatalf("after confirmation pending=%q body=%s", got, detail)
	}
}

// The decision detail read carries the shared size measure's sentences only
// while the decision is proposed (req-short-documents REQ-3; DEC-188).
func TestDecisionDetailSizeWarnings(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	var statement strings.Builder
	for index := 1; index <= 6; index++ {
		fmt.Fprintf(&statement, "%d. Rule %d holds.\n", index, index)
	}
	oversized := core.Decision{Statement: statement.String(), Context: "Records stay intact.", AlternativesRejected: "Mutable rows.", Origin: core.DecisionOriginOperator}
	short := core.Decision{Statement: "Keep events append-only.", Context: "Records stay intact.", AlternativesRejected: "Mutable rows.", Origin: core.DecisionOriginOperator}
	want := core.DocumentSizeWarnings(core.SizeKindDecision, core.SizeContent{Decision: oversized})
	if !reflect.DeepEqual(want, []string{"This decision has 6 rules (guideline: 5). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."}) {
		t.Fatalf("shared measure sentences=%q", want)
	}
	propose := func(decision core.Decision) core.Decision {
		proposed, err := st.ProposeDecision(ctx, decision)
		if err != nil {
			t.Fatal(err)
		}
		return proposed
	}
	// The person who confirms sees the architecture limit, and a diagram adds
	// nothing to the count.
	architecture := short
	architecture.Context = strings.Repeat("Short words stay easy. ", 197) + "\n\n```mermaid\n" + strings.Repeat("one --> two\n", 500) + "```\n\n## Target state\n\n## Transition rules\n\n## Rollback plan"
	overArchitecture := architecture
	overArchitecture.Context += "\n\nOne more."
	wantArchitecture := []string{"This architecture decision has 801 words (guideline: 800). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."}
	pending, quiet, confirmed, dismissed := propose(oversized), propose(short), propose(oversized), propose(oversized)
	pendingArchitecture, pendingOverArchitecture := propose(architecture), propose(overArchitecture)
	if _, err := st.ConfirmDecision(ctx, confirmed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DismissDecision(ctx, dismissed.ID); err != nil {
		t.Fatal(err)
	}
	superseded := propose(oversized)
	if _, err := st.ConfirmDecision(ctx, superseded.ID); err != nil {
		t.Fatal(err)
	}
	successor := short
	successor.Supersedes = superseded.ID
	if _, err := st.ConfirmDecision(ctx, propose(successor).ID); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	handler := server.Handler()
	read := func(path string) []byte {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	for _, check := range []struct {
		id     string
		status core.DecisionStatus
		want   []string
	}{
		{pending.ID, core.DecisionProposed, want},
		{quiet.ID, core.DecisionProposed, nil},
		{pendingArchitecture.ID, core.DecisionProposed, nil},
		{pendingOverArchitecture.ID, core.DecisionProposed, wantArchitecture},
		{confirmed.ID, core.DecisionConfirmed, nil},
		{dismissed.ID, core.DecisionDismissed, nil},
		{superseded.ID, core.DecisionSuperseded, nil},
	} {
		body := read("/v1/decisions/" + check.id)
		var raw map[string]json.RawMessage
		var decision core.Decision
		if err := json.Unmarshal(body, &raw); err != nil || json.Unmarshal(body, &decision) != nil || decision.Status != check.status {
			t.Fatalf("decision %s status=%q want %q err=%v body=%s", check.id, decision.Status, check.status, err, body)
		}
		warnings, present := raw["size_warnings"]
		if check.want == nil {
			if present {
				t.Fatalf("decision %s (%s) carries size_warnings: %s", check.id, check.status, body)
			}
			continue
		}
		var got []string
		if err := json.Unmarshal(warnings, &got); err != nil || !reflect.DeepEqual(got, check.want) {
			t.Fatalf("decision %s size_warnings=%s want %q err=%v", check.id, warnings, check.want, err)
		}
	}
	for _, path := range []string{"/v1/decisions", "/v1/pending-proposals"} {
		if body := read(path); strings.Contains(string(body), "size_warnings") {
			t.Fatalf("GET %s carries size_warnings: %s", path, body)
		}
	}
}

// corpusDesignPageStore records the design, design version and decision list
// reads. Another design ID reaches the memory store, so a missing design gets
// its answer.
type corpusDesignPageStore struct {
	store.Store
	designs   []core.SystemDesign
	versions  []core.SystemDesignVersion
	decisions []core.Decision
	err       error
	calls     []string
}

const corpusPageDesign = "component-array-pages"

func (st *corpusDesignPageStore) ListSystemDesignPage(_ context.Context, includeArchived bool, page store.PageQuery) ([]core.SystemDesign, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListSystemDesignPage", includeArchived, page))
	return corpusFixturePage(st.designs, page, st.err)
}

func (st *corpusDesignPageStore) ListSystemDesignVersionPage(ctx context.Context, id string, page store.PageQuery) ([]core.SystemDesignVersion, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListSystemDesignVersionPage", id, page))
	if id != corpusPageDesign {
		return st.Store.ListSystemDesignVersionPage(ctx, id, page)
	}
	return corpusFixturePage(st.versions, page, st.err)
}

func (st *corpusDesignPageStore) ListDecisionPage(_ context.Context, page store.PageQuery, filter store.DecisionPageFilter) ([]core.Decision, int, error) {
	scope := "all"
	if filter.OriginTaskID != "" {
		scope = "task:" + filter.OriginTaskID
	}
	st.calls = append(st.calls, corpusPageCall("ListDecisionPage", scope, page))
	return corpusFixturePage(st.decisions, page, st.err)
}

// TestDecisionListOriginTaskFilter covers the origin_task_id parameter of the
// decision list. The route passes the trimmed task ID to the store, counts only
// that task's decisions in X-Conveyor-Total, and refuses a repeated or blank
// value before any store read. Without the parameter it still serves every
// decision of the workspace.
func TestDecisionListOriginTaskFilter(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "decision-filter-operator", Role: core.ActorHuman}), "demo")
	for _, decision := range []core.Decision{
		{ID: "DEC-1", Origin: core.DecisionOriginOperator},
		{ID: "DEC-2", Origin: core.DecisionOriginImplementation, OriginTaskID: "task-a"},
		{ID: "DEC-3", Origin: core.DecisionOriginImplementation, OriginTaskID: "task-b"},
		{ID: "DEC-10", Origin: core.DecisionOriginImplementation, OriginTaskID: "task-a"},
		{ID: "DEC-4", Origin: core.DecisionOriginImplementation, OriginTaskID: "task-a"},
	} {
		decision.Statement, decision.Context, decision.AlternativesRejected = "Filter "+decision.ID+".", "Fixture.", "None."
		if _, err := st.ProposeDecision(ctx, decision); err != nil {
			t.Fatal(err)
		}
	}
	recorder := &decisionFilterRecorder{Store: st}
	server := NewServer(recorder)
	server.Workspace, server.BearerToken = "demo", "token"
	for _, c := range []struct {
		name   string
		query  string
		status int
		ids    []string
		paging []string
		calls  []string
	}{
		{name: "unfiltered", status: http.StatusOK, ids: []string{"DEC-1", "DEC-2", "DEC-3", "DEC-4", "DEC-10"}, paging: []string{"5", "100", "0"}, calls: []string{"ListDecisionPage all 100 0"}},
		{name: "one task", query: "origin_task_id=task-a", status: http.StatusOK, ids: []string{"DEC-2", "DEC-4", "DEC-10"}, paging: []string{"3", "100", "0"}, calls: []string{"ListDecisionPage task:task-a 100 0"}},
		{name: "one task paged", query: "origin_task_id=task-a&limit=2&offset=1", status: http.StatusOK, ids: []string{"DEC-4", "DEC-10"}, paging: []string{"3", "2", "1"}, calls: []string{"ListDecisionPage task:task-a 2 1"}},
		{name: "trimmed", query: "origin_task_id=%20task-b%20", status: http.StatusOK, ids: []string{"DEC-3"}, paging: []string{"1", "100", "0"}, calls: []string{"ListDecisionPage task:task-b 100 0"}},
		{name: "no decisions", query: "origin_task_id=task-absent", status: http.StatusOK, ids: []string{}, paging: []string{"0", "100", "0"}, calls: []string{"ListDecisionPage task:task-absent 100 0"}},
		{name: "repeated", query: "origin_task_id=task-a&origin_task_id=task-b", status: http.StatusBadRequest},
		{name: "empty", query: "origin_task_id=", status: http.StatusBadRequest},
		{name: "blank", query: "origin_task_id=%20%20", status: http.StatusBadRequest},
	} {
		recorder.calls = nil
		response := corpusPageGet(server, "/v1/decisions", c.query, "token")
		if response.Code != c.status {
			t.Fatalf("%s: status %d, want %d: %s", c.name, response.Code, c.status, response.Body)
		}
		if c.status != http.StatusOK {
			if len(recorder.calls) != 0 {
				t.Fatalf("%s: refused request read the store: %v", c.name, recorder.calls)
			}
			continue
		}
		var rows []core.Decision
		if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
			t.Fatalf("%s: body %s: %v", c.name, response.Body, err)
		}
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		paging := []string{response.Header().Get("X-Conveyor-Total"), response.Header().Get("X-Conveyor-Limit"), response.Header().Get("X-Conveyor-Offset")}
		if !slices.Equal(ids, c.ids) || !slices.Equal(paging, c.paging) || !slices.Equal(recorder.calls, c.calls) {
			t.Fatalf("%s: rows %v paging %v calls %v, want %v %v %v", c.name, ids, paging, recorder.calls, c.ids, c.paging, c.calls)
		}
	}
}

// decisionFilterRecorder records each decision page read, with its filter,
// and answers it from the store beneath.
type decisionFilterRecorder struct {
	store.Store
	calls []string
}

func (st *decisionFilterRecorder) ListDecisionPage(ctx context.Context, page store.PageQuery, filter store.DecisionPageFilter) ([]core.Decision, int, error) {
	scope := "all"
	if filter.OriginTaskID != "" {
		scope = "task:" + filter.OriginTaskID
	}
	st.calls = append(st.calls, corpusPageCall("ListDecisionPage", scope, page))
	return st.Store.ListDecisionPage(ctx, page, filter)
}

func TestDesignAndDecisionArrayPages(t *testing.T) {
	versions := []core.SystemDesignVersion{
		{DocumentID: corpusPageDesign, Version: 2, Content: "second"},
		{DocumentID: corpusPageDesign, Version: 3, Content: "third"},
		{DocumentID: corpusPageDesign, Version: 1, Content: "first"},
	}
	decisions := []core.Decision{
		{ID: "DEC-2", Statement: "second"},
		{ID: "DEC-3", Statement: "third"},
		{ID: "DEC-1", Statement: "first"},
	}
	designs := []core.SystemDesign{{ID: "design-b", Title: "Second"}, {ID: "design-c", Title: "Third"}, {ID: "design-a", Title: "First"}}
	summaries := make([]systemDesignSummary, len(designs))
	for i, design := range designs {
		summaries[i] = systemDesignSummary{Document: design, PendingVersions: []systemDesignVersionSummary{}}
	}
	serve := func(nilRows bool, failure error) (*Server, func() []string) {
		st := &corpusDesignPageStore{Store: store.NewMemory(), designs: designs, versions: versions, decisions: decisions, err: failure}
		if nilRows || failure != nil {
			st.designs, st.versions, st.decisions = nil, nil, nil
		}
		server := NewServer(st)
		server.Workspace, server.BearerToken = "demo", "token"
		return server, func() []string { return st.calls }
	}
	designVersions := corpusArrayPageRoute{
		name: "design versions", path: "/v1/system-designs/" + corpusPageDesign + "/versions", rows: corpusPageRows(t, versions),
		readCalls: []string{"ListSystemDesignVersionPage " + corpusPageDesign}, defaultPage: true, serve: serve,
	}
	for _, route := range []corpusArrayPageRoute{
		designVersions,
		{name: "designs", path: "/v1/system-designs", rows: corpusPageRows(t, summaries), readCalls: []string{"ListSystemDesignPage false"}, defaultPage: true, serve: serve},
		{name: "decisions", path: "/v1/decisions", rows: corpusPageRows(t, decisions), readCalls: []string{"ListDecisionPage all"}, defaultPage: true, serve: serve},
	} {
		t.Run(route.name, func(t *testing.T) { requireCorpusArrayPages(t, route, "token") })
	}
	t.Run("missing design", func(t *testing.T) {
		server, calls := serve(false, nil)
		requireCorpusPageAnswer(t, "missing", corpusPageGet(server, "/v1/system-designs/component-absent/versions", "", "token"), calls(), corpusArrayPageAnswer{status: http.StatusOK, body: "[]\n", paging: []string{"0", "100", "0"}, calls: []string{"ListSystemDesignVersionPage component-absent 100 0"}})
		requireCorpusSecondRow(t, designVersions, "token")
	})
}

func TestCorpusWindowDesigns(t *testing.T) {
	version := func(n int) core.SystemDesignVersion {
		return core.SystemDesignVersion{DocumentID: "design-window", Origin: core.SystemDesignOriginOperator,
			Content: fmt.Sprintf("# Window\n\nVersion %d.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", n)}
	}
	for _, route := range []corpusWindowRoute{
		{
			name: "designs", path: "/v1/system-designs", reads: []string{"ListSystemDesignPage"}, key: corpusWindowRowKey("document.id"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				keys := corpusWindowKeys("design-window-%03d")
				for _, id := range slices.Backward(keys) {
					if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Architecture"}, version(1)); err != nil {
						t.Fatal(err)
					}
				}
				return keys
			},
		},
		{
			name: "design versions", path: "/v1/system-designs/design-window/versions", reads: []string{"ListSystemDesignVersionPage"},
			key: corpusWindowRowKey("document_id", "version"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-window", Title: "Window", Category: "Architecture"}, version(1)); err != nil {
					t.Fatal(err)
				}
				for n := 2; n <= corpusWindowRowCount; n++ {
					if _, err := st.ProposeSystemDesignVersion(ctx, version(n)); err != nil {
						t.Fatal(err)
					}
				}
				return corpusWindowKeys("design-window v%d")
			},
			missing:       "/v1/system-designs/design-absent/versions",
			missingAnswer: corpusArrayPageAnswer{status: http.StatusOK, body: "[]\n", paging: []string{"0", "100", "0"}},
		},
		{
			name: "decisions", path: "/v1/decisions", reads: []string{"ListDecisionPage"}, key: corpusWindowRowKey("id"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				keys := corpusWindowKeys("DEC-%d")
				for _, id := range keys {
					if _, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: id, Context: "Window.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
						t.Fatal(err)
					}
				}
				return keys
			},
		},
	} {
		t.Run(route.name, func(t *testing.T) { requireCorpusWindow(t, route) })
	}
}

// TestDecisionScopeAndAdoptionHTTP covers what the decision routes accept from a
// caller, who may adopt, and what the agent reads then show.
func TestDecisionScopeAndAdoptionHTTP(t *testing.T) {
	server, ctx := newMCPReadFixture(t)
	st := server.Store
	membership := server.Memberships.(*membershipFixture)
	membership.roles["reader"]["demo"], membership.roles["other"]["demo"] = core.WorkspaceRoleOperator, core.WorkspaceRoleViewer
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-scope", Title: "Scope"}, core.RequirementVersion{Content: "# Scope", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Scope."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	post := func(token, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path+"?workspace_id=demo", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	const text = `"statement":"Use one queue.","context":"C.","alternatives_rejected":"A."`
	const scope = `,"summary":"One queue for all work.","requirement_ids":["req-scope"]`
	for name, body := range map[string]string{
		"forged author":       scope + `,"author_kind":"factory"`,
		"forged owner":        scope + `,"owner_kind":"factory"`,
		"forged adoption":     scope + `,"adopted_by":"user:x"`,
		"forged time":         scope + `,"adopted_at":"2026-01-01T00:00:00Z"`,
		"forged lifecycle":    scope + `,"lifecycle":"active"`,
		"forged task":         scope + `,"origin_task_id":"task-1"`,
		"forged origin":       scope + `,"origin":"implementation_deliberation"`,
		"blank summary":       `,"summary":""`,
		"unknown kind":        scope + `,"kind":"major"`,
		"unknown requirement": `,"summary":"S.","requirement_ids":["req-elsewhere"]`,
	} {
		if got := post("reader", "/v1/decisions", "{"+text+body+"}"); got.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d body=%s", name, got.Code, got.Body)
		}
	}
	if all, _ := st.ListDecisions(ctx); len(all) != 0 {
		t.Fatalf("refused proposals stored %+v", all)
	}
	var human core.Decision
	if got := post("reader", "/v1/decisions", "{"+text+scope+`,"governs":[{"repository":"conveyor","paths":["internal/queue/**"]}]}`); got.Code != http.StatusCreated || json.Unmarshal(got.Body.Bytes(), &human) != nil ||
		human.AuthorKind != core.DecisionHuman || human.Lifecycle != core.DecisionPending || human.Summary != "One queue for all work." || len(human.Governs) != 1 {
		t.Fatalf("scoped proposal status=%d body=%s", got.Code, got.Body)
	}
	if got := post("reader", "/v1/decisions", "{"+text+"}"); got.Code != http.StatusCreated || !strings.Contains(got.Body.String(), `"kind":"standard"`) {
		t.Fatalf("older client status=%d body=%s", got.Code, got.Body)
	}

	allowed := store.WithDecisionPolicySource(ctx, func(context.Context, string, core.Decision) (core.DecisionPolicy, error) {
		return core.DecisionPolicy{Modes: core.DecisionModes{Workspace: core.DecisionModeAuto}, SafetyAssessed: true}, nil
	})
	factory, err := st.ActivateInitialDecision(allowed, core.Decision{Statement: "Factory choice.", Context: "C.", AlternativesRejected: "A.", Summary: "Chosen at the start.",
		Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cmd/**"}}}, Origin: core.DecisionOriginPlanning, OriginSessionID: "private-session"})
	if err != nil {
		t.Fatal(err)
	}
	adopt := "/v1/decisions/" + factory.ID + "/adopt"
	if got := post("other", adopt, ""); got.Code == http.StatusOK {
		t.Fatalf("a viewer adopted: %s", got.Body)
	}
	if got, _ := st.GetDecision(ctx, factory.ID); got.OwnerKind != core.DecisionFactory {
		t.Fatalf("a refused adoption changed %+v", got)
	}
	if got := post("reader", "/v1/decisions/DEC-404/adopt", ""); got.Code != http.StatusNotFound {
		t.Fatalf("missing decision status=%d", got.Code)
	}
	if got := post("reader", "/v1/decisions/"+human.ID+"/adopt", ""); got.Code != http.StatusConflict {
		t.Fatalf("human decision status=%d body=%s", got.Code, got.Body)
	}
	for range 2 {
		var adopted core.Decision
		if got := post("reader", adopt, ""); got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &adopted) != nil ||
			adopted.AuthorKind != core.DecisionFactory || adopted.OwnerKind != core.DecisionHuman || adopted.AdoptedBy != "user:reader" {
			t.Fatalf("adoption status=%d body=%s", got.Code, got.Body)
		}
	}

	list := func(args map[string]any) []string {
		args["workspace_id"] = "demo"
		page := mustRead(t, server, "list_decisions", args)
		ids := []string{}
		for i := range page.Items {
			item := readItem(t, page, i)
			ids = append(ids, item["id"].(string))
			if item["active_authority"] != (item["lifecycle"] == "active") {
				t.Fatalf("authority and lifecycle disagree: %v", item)
			}
		}
		return ids
	}
	for name, test := range map[string]struct {
		args map[string]any
		want []string
	}{
		"active only":       {map[string]any{}, []string{factory.ID}},
		"by summary":        {map[string]any{"query": "AT THE START"}, []string{factory.ID}},
		"by path":           {map[string]any{"query": "cmd/"}, []string{factory.ID}},
		"by requirement":    {map[string]any{"query": "req-scope", "include_history": true}, []string{human.ID}},
		"pending is hidden": {map[string]any{"query": "req-scope"}, []string{}},
	} {
		if got := list(test.args); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: decisions=%v want %v", name, got, test.want)
		}
	}
	page := mustRead(t, server, "get_decision", map[string]any{"workspace_id": "demo", "decision_id": factory.ID})
	decision := readItem(t, page, 0)["decision"].(map[string]any)
	if decision["author_kind"] != "factory" || decision["owner_kind"] != "human" || decision["adopted_by"] != "user:reader" || decision["lifecycle"] != "active" || decision["summary"] != "Chosen at the start." {
		t.Fatalf("agent read=%v", decision)
	}
	if encoded, _ := json.Marshal(page.Items); strings.Contains(string(encoded), "private-session") {
		t.Fatalf("the agent read names the session: %s", encoded)
	}
}

// TestDecisionScopeChangeHTTP covers who can replace a decision's links, what
// body the route accepts, what it answers, and that no agent tool reaches it.
func TestDecisionScopeChangeHTTP(t *testing.T) {
	server, ctx := newMCPReadFixture(t)
	st := server.Store
	membership := server.Memberships.(*membershipFixture)
	membership.roles["reader"]["demo"], membership.roles["other"]["demo"] = core.WorkspaceRoleOperator, core.WorkspaceRoleViewer
	for _, id := range []string{"req-scope-a", "req-scope-b"} {
		requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Scope " + id}, core.RequirementVersion{Content: "# Scope", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Scope."}}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	confirmed := func(statement string) core.Decision {
		t.Helper()
		decision, err := st.ProposeDecision(ctx, core.Decision{Statement: statement, Context: "C.", AlternativesRejected: "A.", Origin: core.DecisionOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if decision, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
		return decision
	}
	legacy, other := confirmed("Use one queue."), confirmed("Keep one store.")
	pending, err := st.ProposeDecision(ctx, core.Decision{Statement: "Later.", Context: "C.", AlternativesRejected: "A.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	call := func(token, method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path+"?workspace_id=demo", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	scopePath := "/v1/decisions/" + legacy.ID + "/scope"
	scopeEvents := func() int {
		events, err := st.ListEvents(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Kind == store.DecisionScopeUpdatedEvent {
				count++
			}
		}
		return count
	}
	unchanged := func(label string) {
		t.Helper()
		if got, _ := st.GetDecision(ctx, legacy.ID); got.Linked() || scopeEvents() != 0 {
			t.Fatalf("%s changed %+v", label, got)
		}
	}

	// Archiving a design that cites an unlinked decision warns about it.
	archive := func() []any {
		t.Helper()
		if got := call("reader", http.MethodPost, "/v1/system-designs/design-scope/archive", `{}`); got.Code != http.StatusOK {
			t.Fatalf("archive status=%d body=%s", got.Code, got.Body)
		} else {
			var answer map[string]any
			_ = json.Unmarshal(got.Body.Bytes(), &answer)
			ids, _ := answer["unlinked_decision_ids"].([]any)
			return ids
		}
		return nil
	}
	if _, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-scope", Title: "Scope design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Scope\n\nFollows " + legacy.ID + " and " + other.ID + ".\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, "design-scope", 1); err != nil {
		t.Fatal(err)
	}
	if ids := archive(); len(ids) != 2 {
		t.Fatalf("archive warned about %v, want both decisions", ids)
	}
	if got := call("reader", http.MethodPost, "/v1/system-designs/design-scope/restore", ``); got.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", got.Code, got.Body)
	}

	// The shared store tests refuse an unknown repository. This store has no
	// workspace settings to check one against.
	for name, body := range map[string]string{
		"not JSON":               `links`,
		"not an object":          `[]`,
		"missing requirements":   `{"governs":[]}`,
		"missing paths":          `{"requirement_ids":["req-scope-a"]}`,
		"null requirements":      `{"requirement_ids":null,"governs":[]}`,
		"null paths":             `{"requirement_ids":["req-scope-a"],"governs":null}`,
		"unknown field":          `{"requirement_ids":["req-scope-a"],"governs":[],"statement":"New."}`,
		"unknown nested field":   `{"requirement_ids":[],"governs":[{"repository":"conveyor","paths":["web/**"],"exclude":["web/x"]}]}`,
		"trailing data":          `{"requirement_ids":["req-scope-a"],"governs":[]} {}`,
		"empty scope":            `{"requirement_ids":[],"governs":[]}`,
		"unknown requirement":    `{"requirement_ids":["req-elsewhere"],"governs":[]}`,
		"escaping path":          `{"requirement_ids":[],"governs":[{"repository":"conveyor","paths":["../secrets"]}]}`,
		"valid beside a bad one": `{"requirement_ids":["req-scope-a","req-elsewhere"],"governs":[{"repository":"conveyor","paths":["web/**"]}]}`,
	} {
		if got := call("reader", http.MethodPost, scopePath, body); got.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d body=%s", name, got.Code, got.Body)
		}
	}
	unchanged("a refused body")
	const body = `{"requirement_ids":["req-scope-b"," req-scope-a"],"governs":[{"repository":"conveyor","paths":["web/**","internal/queue/**"]}]}`
	if got := call("other", http.MethodPost, scopePath, body); got.Code == http.StatusOK {
		t.Fatalf("a viewer changed the links: %s", got.Body)
	}
	if got := call("denied", http.MethodPost, scopePath, body); got.Code == http.StatusOK {
		t.Fatalf("a non-member changed the links: %s", got.Body)
	}
	// A person's token beside a work order's client token acts for the agent.
	claimed := httptest.NewRequest(http.MethodPost, scopePath+"?workspace_id=demo", strings.NewReader(body))
	claimed.Header.Set("Authorization", "Bearer reader")
	claimed.Header.Set("X-Conveyor-Client-Token", "held")
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, claimed)
	if refused.Code != http.StatusForbidden || !strings.Contains(refused.Body.String(), "person_required") {
		t.Fatalf("a claim-bearing request status=%d body=%s", refused.Code, refused.Body)
	}
	unchanged("a refused caller")
	if got := call("reader", http.MethodPost, "/v1/decisions/DEC-404/scope", body); got.Code != http.StatusNotFound {
		t.Fatalf("missing decision status=%d body=%s", got.Code, got.Body)
	}
	if got := call("reader", http.MethodPost, "/v1/decisions/"+pending.ID+"/scope", body); got.Code != http.StatusConflict {
		t.Fatalf("pending decision status=%d body=%s", got.Code, got.Body)
	}

	want := core.DecisionLinks{RequirementIDs: []string{"req-scope-a", "req-scope-b"}, Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/queue/**", "web/**"}}}}
	// A retry after a lost answer changes nothing more.
	for range 2 {
		var answer core.Decision
		if got := call("reader", http.MethodPost, scopePath, body); got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &answer) != nil ||
			answer.ID != legacy.ID || !answer.Links().Equal(want) || answer.Statement != legacy.Statement || !answer.IsActive() {
			t.Fatalf("scope change status=%d body=%s", got.Code, got.Body)
		}
	}
	if count := scopeEvents(); count != 1 {
		t.Fatalf("%d link change events, want 1", count)
	}
	var read core.Decision
	if got := call("reader", http.MethodGet, "/v1/decisions/"+legacy.ID, ""); got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &read) != nil || !read.Links().Equal(want) {
		t.Fatalf("decision read status=%d body=%s", got.Code, got.Body)
	}
	// The linked decision leaves the warning, and the other one stays in it.
	if ids := archive(); len(ids) != 1 || ids[0] != other.ID {
		t.Fatalf("archive warned about %v, want only %s", ids, other.ID)
	}

	// No agent tool lists or runs the change.
	wire := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	list := call("reader", http.MethodPost, "/mcp", wire)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "decision_scope\"") || strings.Contains(list.Body.String(), "set_decision") {
		t.Fatalf("tools/list status=%d mentions a link change tool", list.Code)
	}
	run := call("reader", http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"set_decision_scope","arguments":{"workspace_id":"demo","decision_id":"`+other.ID+`","requirement_ids":["req-scope-a"],"governs":[]}}}`)
	if !strings.Contains(run.Body.String(), "unknown tool") {
		t.Fatalf("an MCP call reached the change: %d %s", run.Code, run.Body)
	}
	if got, _ := st.GetDecision(ctx, other.ID); got.Linked() {
		t.Fatalf("an MCP call linked %+v", got)
	}
}
