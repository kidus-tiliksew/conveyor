package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

func TestOperatorRequirementProposalRESTLifecycle(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	_, source, err := st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: "ref-api", Name: "API.md"},
		core.ReferenceDocumentVersion{Filename: "API.md", ContentType: "text/markdown", Content: "# API contract\n\nPinned source."})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("X-Conveyor-Actor", "headless-planner")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	content := "# Operator-authored intent.\n\n```conveyor:requirements\n- id: REQ-2\n  statement: The API remains authenticated.\n  user_story:\n    as_a: operator\n    i_want: to propose intent headlessly\n    so_that: confirmation stays explicit\n  acceptance_criteria:\n    - id: AC-2.1\n      statement: The proposal remains pending.\n```"
	body, _ := json.Marshal(map[string]any{
		"id": "req-api", "title": "Requirement proposal API", "content": content,
		"derived_from": map[string]any{"document_id": "ref-api", "version": source.Version, "section_anchor": "api-contract", "target_id": "AC-2.1"},
	})
	created := call(http.MethodPost, "/v1/requirements", string(body))
	if created.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", created.Code, created.Body.String())
	}
	var result struct {
		Requirement core.Requirement        `json:"requirement"`
		Version     core.RequirementVersion `json:"version"`
	}
	if err = json.Unmarshal(created.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Requirement.CurrentVersion != 0 || result.Version.Version != 1 || result.Version.Confirmed ||
		result.Version.Origin != core.RequirementOriginOperator || result.Version.OriginSessionID != "" ||
		result.Version.OriginDriftID != "" || result.Version.DerivedFrom == nil ||
		result.Version.DerivedFrom.SectionAnchor != "#api-contract" || len(result.Version.Statements) != 1 ||
		result.Version.Statements[0].UserStory == nil || len(result.Version.Statements[0].AcceptanceCriteria) != 1 {
		t.Fatalf("created proposal=%+v", result)
	}
	assertNoLineage := func(want int) {
		links, listErr := st.ListLineageLinks(ctx)
		if listErr != nil {
			t.Fatal(listErr)
		}
		got := 0
		for _, link := range links {
			if link.Kind == "derived_from" && link.SrcID == core.RequirementVersionLineageID("req-api", 1) {
				got++
			}
		}
		if got != want {
			t.Fatalf("derived_from links=%d want=%d", got, want)
		}
	}
	assertNoLineage(0)
	list := call(http.MethodGet, "/v1/requirements", "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"pending_version_count":1`) {
		t.Fatalf("pending list status=%d body=%s", list.Code, list.Body.String())
	}
	confirmed := call(http.MethodPost, "/v1/requirements/req-api/versions/1/confirm", "")
	if confirmed.Code != http.StatusOK {
		t.Fatalf("confirm status=%d body=%s", confirmed.Code, confirmed.Body.String())
	}
	assertNoLineage(1)

	revisionJSON, _ := json.Marshal(map[string]string{"content": "# Revised intent.\n\n```conveyor:requirements\n- id: REQ-3\n  statement: Revisions preserve high-water discipline.\n```"})
	revision := string(revisionJSON)
	revised := call(http.MethodPost, "/v1/requirements/req-api/versions", revision)
	if revised.Code != http.StatusCreated || !strings.Contains(revised.Body.String(), `"version":2`) || !strings.Contains(revised.Body.String(), `"origin":"operator"`) {
		t.Fatalf("revision status=%d body=%s", revised.Code, revised.Body.String())
	}

	for _, invalid := range []struct{ content, want string }{
		{historicalCLIAuthenticationV2, `line 1 is "CLI authentication (proposed v2)"`},
		{strings.TrimPrefix(historicalCLIAuthenticationV2, "CLI authentication (proposed v2)\n"), `requirement content line 57 is`},
		{"CLI authentication (proposed v2)\n" + content, `requirement content must begin with its "# <title>" heading; line 1 is "CLI authentication (proposed v2)"`},
		{content + "\nREQ-2: Duplicate.", `statement identifiers belong inside the conveyor:requirements fence`},
	} {
		payload, _ := json.Marshal(map[string]string{"content": invalid.content})
		response := call(http.MethodPost, "/v1/requirements/req-api/versions", string(payload))
		refusal := strings.TrimSpace(response.Body.String())
		_, parserErr := pipeline.ParseRequirementDocument(invalid.content)
		if response.Code != http.StatusBadRequest || parserErr == nil || refusal != parserErr.Error() || !strings.Contains(refusal, invalid.want) {
			t.Fatalf("refusal status=%d body=%s parser=%v", response.Code, response.Body.String(), parserErr)
		}
	}
	versions, err := st.ListRequirementVersions(ctx, "req-api")
	if err != nil || len(versions) != 2 {
		t.Fatalf("refused proposal wrote versions: %+v, %v", versions, err)
	}
	recycledJSON, _ := json.Marshal(map[string]string{"content": "# Bad reuse.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Recycled identity.\n```"})
	recycled := call(http.MethodPost, "/v1/requirements/req-api/versions", string(recycledJSON))
	if recycled.Code != http.StatusBadRequest || !strings.Contains(recycled.Body.String(), "reuses a retired identifier") {
		t.Fatalf("recycled status=%d body=%s", recycled.Code, recycled.Body.String())
	}
	invalidFence := call(http.MethodPost, "/v1/requirements/req-api/versions", `{"content":"# Missing machine block."}`)
	if invalidFence.Code != http.StatusBadRequest || !strings.Contains(invalidFence.Body.String(), "requires one conveyor:requirements block") {
		t.Fatalf("invalid fence status=%d body=%s", invalidFence.Code, invalidFence.Body.String())
	}
	multipleJSON, _ := json.Marshal(map[string]string{"content": content + "\n\n" + content})
	multipleFences := call(http.MethodPost, "/v1/requirements/req-api/versions", string(multipleJSON))
	if multipleFences.Code != http.StatusBadRequest || !strings.Contains(multipleFences.Body.String(), "exactly one conveyor:requirements block; found 2") {
		t.Fatalf("multiple fences status=%d body=%s", multipleFences.Code, multipleFences.Body.String())
	}
	spoofJSON, _ := json.Marshal(map[string]string{"content": "Spoof.\n\n```conveyor:requirements\n- id: REQ-3\n  statement: No spoofing.\n```", "origin": "chat", "origin_session_id": "forged"})
	spoof := call(http.MethodPost, "/v1/requirements/req-api/versions", string(spoofJSON))
	if spoof.Code != http.StatusBadRequest || !strings.Contains(spoof.Body.String(), "only operator origin") {
		t.Fatalf("spoof status=%d body=%s", spoof.Code, spoof.Body.String())
	}
	taskSpoofJSON, _ := json.Marshal(map[string]string{"content": "Task spoof.\n\n```conveyor:requirements\n- id: REQ-3\n  statement: No task spoofing.\n```", "origin": "operator", "origin_task_id": "forged-task"})
	taskSpoof := call(http.MethodPost, "/v1/requirements/req-api/versions", string(taskSpoofJSON))
	if taskSpoof.Code != http.StatusBadRequest || !strings.Contains(taskSpoof.Body.String(), "session, task, or drift") {
		t.Fatalf("task spoof status=%d body=%s", taskSpoof.Code, taskSpoof.Body.String())
	}
	badDerivation, _ := json.Marshal(map[string]any{
		"id": "req-bad-derivation", "title": "Bad derivation", "content": content,
		"derived_from": map[string]any{"document_id": "ref-api", "version": source.Version, "section_anchor": "api-contract", "target_id": "AC-9.9"},
	})
	invalidDerivation := call(http.MethodPost, "/v1/requirements", string(badDerivation))
	if invalidDerivation.Code != http.StatusBadRequest || !strings.Contains(invalidDerivation.Body.String(), "is not present in the proposed requirement version") {
		t.Fatalf("invalid derivation status=%d body=%s", invalidDerivation.Code, invalidDerivation.Body.String())
	}
	if _, getErr := st.GetRequirement(ctx, "req-bad-derivation"); !errors.Is(getErr, store.ErrNotFound) {
		t.Fatalf("invalid derivation persisted document: %v", getErr)
	}
	missing := call(http.MethodPost, "/v1/requirements/missing/versions", revision)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d body=%s", missing.Code, missing.Body.String())
	}
}

func TestHistoricalRequirementProposalREST(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	withoutPreamble := strings.TrimPrefix(historicalCLIAuthenticationV2, "CLI authentication (proposed v2)\n")
	corrected, _, _ := strings.Cut(withoutPreamble, "\nREQ-1:")
	for _, content := range []string{historicalCLIAuthenticationV2, withoutPreamble, corrected} {
		payload, err := json.Marshal(map[string]string{"id": "req-cli-authentication", "title": "CLI authentication", "content": content})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/requirements", bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		_, parserErr := pipeline.ParseRequirementDocument(content)
		if parserErr != nil {
			if response.Code != http.StatusBadRequest || strings.TrimSpace(response.Body.String()) != parserErr.Error() {
				t.Fatalf("status=%d body=%s, want %v", response.Code, response.Body.String(), parserErr)
			}
			documents, err := st.ListRequirements(ctx, false)
			if err != nil || len(documents) != 0 {
				t.Fatalf("refusal wrote documents=%+v err=%v", documents, err)
			}
		} else if response.Code != http.StatusCreated {
			t.Fatalf("corrected proposal status=%d body=%s", response.Code, response.Body.String())
		}
	}
}

func TestRequirementArchiveRESTLifecycle(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	document, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-archive-api", Title: "Archive API"}, core.RequirementVersion{Content: "# Archive API", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Archive safely."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, document.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	replacement, replacementVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-archive-replacement-api", Title: "Archive replacement API"}, core.RequirementVersion{Content: "# Archive replacement API", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Replace archived authority."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, replacement.ID, replacementVersion.Version); err != nil {
		t.Fatal(err)
	}
	archivedReplacement, archivedVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-archive-retired-api", Title: "Archived replacement API"}, core.RequirementVersion{Content: "# Archived replacement API", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Stay archived."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, archivedReplacement.ID, archivedVersion.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveRequirement(ctx, archivedReplacement.ID, "archive-operator", nil); err != nil {
		t.Fatal(err)
	}
	unconfirmed, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-archive-unconfirmed-api", Title: "Unconfirmed replacement API"}, core.RequirementVersion{Content: "# Unconfirmed replacement API", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Await confirmation."}}})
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
	if response := call(http.MethodPost, "/v1/requirements/"+document.ID+"/archive", archiveBody); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"superseded_by":["`+replacement.ID+`"]`) {
		t.Fatalf("archive status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/v1/requirements", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), document.ID) {
		t.Fatalf("default list status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/v1/requirements?include_archived=true", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"archived":true`) {
		t.Fatalf("archived list status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPost, "/v1/requirements/"+document.ID+"/versions/1/confirm", ""); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"requirement_archived"`) {
		t.Fatalf("confirm status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPost, "/v1/requirements/"+document.ID+"/archive", ""); response.Code != http.StatusOK {
		t.Fatalf("second archive status=%d", response.Code)
	}
	events, err := st.ListRequirementEvents(ctx, document.ID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Kind == "requirement.archived" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("archive events=%d", count)
	}
	if response := call(http.MethodPost, "/v1/requirements/"+document.ID+"/restore", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"archived":true`) {
		t.Fatalf("restore status=%d body=%s", response.Code, response.Body.String())
	}
	for _, test := range []struct{ id, reason string }{
		{"missing", "unknown in this workspace"},
		{document.ID, "document being archived"},
		{archivedReplacement.ID, "is archived"},
		{unconfirmed.ID, "has no confirmed version"},
	} {
		response := call(http.MethodPost, "/v1/requirements/"+document.ID+"/archive", `{"superseded_by":["`+test.id+`"]}`)
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"superseded_by_invalid"`) || !strings.Contains(response.Body.String(), `"document_id":"`+test.id+`"`) || !strings.Contains(response.Body.String(), test.reason) {
			t.Fatalf("invalid successor %s status=%d body=%s", test.id, response.Code, response.Body.String())
		}
	}
}

func TestRequirementReadsExposeImplementationOriginTask(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, initial, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-task-origin", Title: "Task origin"}, core.RequirementVersion{
		Content:    "# Task origin\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Reads expose provenance.\n```",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Reads expose provenance."}}, Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, initial.Version); err != nil {
		t.Fatal(err)
	}
	proposal, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: requirement.ID, Content: "# Task origin\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Reads expose task provenance.\n```",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Reads expose task provenance."}}, Origin: core.RequirementOriginImplementation, OriginTaskID: "task-proposer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, proposal.Version, initial.Version); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	for _, path := range []string{"/v1/requirements", "/v1/requirements/" + requirement.ID, "/v1/requirements/" + requirement.ID + "/versions"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"origin":"implementation"`) || !strings.Contains(response.Body.String(), `"origin_task_id":"task-proposer"`) {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
}

func TestRequirementConfirmationDistinguishesSupersededFromIfMatchConflict(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-confirm-errors", Title: "Confirmation errors"}, core.RequirementVersion{
		Content: "# First.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Errors are honest."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"Second.", "Third."} {
		if _, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{
			RequirementID: requirement.ID, Content: "# " + content, Origin: core.RequirementOriginOperator,
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Errors remain honest."}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 3); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	call := func(version int, expected string) (int, map[string]any) {
		request := httptest.NewRequest(http.MethodPost,
			fmt.Sprintf("/v1/requirements/%s/versions/%d/confirm", requirement.ID, version), nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("X-Conveyor-Actor", "operator")
		request.Header.Set("If-Match", expected)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		var body map[string]any
		if err = json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response %q: %v", response.Body.String(), err)
		}
		return response.Code, body
	}
	status, superseded := call(2, `"3"`)
	if status != http.StatusConflict || superseded["error"] != "requirement_version_superseded" || superseded["superseded_by_version"] != float64(3) {
		t.Fatalf("superseded status=%d body=%+v", status, superseded)
	}
	status, mismatch := call(3, `"1"`)
	if status != http.StatusConflict || mismatch["error"] != "requirement_current_version_mismatch" {
		t.Fatalf("mismatch status=%d body=%+v", status, mismatch)
	}
}

func TestCheckpointContextCandidatesREST(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, proposed, err := st.CreateRequirement(ctx,
		core.Requirement{ID: "req-confirmed", Title: "Confirmed intent"},
		core.RequirementVersion{
			Content:    "# Confirmed intent.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Paused tasks receive confirmed context.\n```",
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Paused tasks receive confirmed context."}},
			Origin:     core.RequirementOriginOperator,
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	task := core.Task{ID: "checkpoint-task", Workspace: "demo", Title: "Checkpoint task", State: core.TaskRunning, CreatedAt: now}
	job := core.Job{ID: "checkpoint-job", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
		ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		LastAttemptOutcome: core.WorkOrderOutcomeReleased,
		LastFailureMessage: core.WorkOrderReleaseReasonOperatorCheckpointReached,
		QueueEnteredAt:     now, QueueDeadline: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	request := httptest.NewRequest(http.MethodGet, "/v1/requirements/req-confirmed/checkpoint-context-candidates", nil)
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"checkpoint-task"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDeliveryReachabilityDoesNotCrossPlanningSessionBridge(t *testing.T) {
	links := []core.LineageLink{
		{Workspace: "demo", SrcType: core.LineagePlanningSession, SrcID: "session", DstType: core.LineageRequirement, DstID: "req", Kind: "produced_requirement", CreatedByEventID: 1},
		{Workspace: "demo", SrcType: core.LineagePlanningSession, SrcID: "session", DstType: core.LineageBlueprint, DstID: "unrelated", Kind: "produced_blueprint", CreatedByEventID: 2},
	}
	if got := deliveryReachableTasks(links, "req"); len(got) != 0 {
		t.Fatalf("planning bridge reached unrelated delivery: %v", got)
	}
}

func TestRequirementsHTTPReplacesFeatureTreeAndConfirmsVersions(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{
		ID: "session-requirement", Title: "Define retry intent",
	})
	if err != nil {
		t.Fatal(err)
	}
	requirement, proposed, err := st.CreateRequirement(ctx, core.Requirement{
		ID: "req-retries", Title: "Retry behavior",
	}, core.RequirementVersion{
		Content: "# Retries stay bounded.",
		Statements: []core.RequirementStatement{{
			ID: "REQ-1", Statement: "A retry policy has a finite attempt limit.",
		}},
		Origin: core.RequirementOriginChat, OriginSessionID: session.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := st.CreateArtifact(ctx, core.Artifact{
		Name: "context.txt", ContentType: "text/plain",
		Role: core.ArtifactRoleTaskContext, RequirementID: requirement.ID,
	}, []byte("operator context"))
	if err != nil {
		t.Fatal(err)
	}
	// A sibling workspace may use the same requirement identity; its audit
	// events must not leak through the in-memory global event stream.
	sibling := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "sibling")
	if _, err = st.CreatePlanningSession(sibling, core.PlanningSession{
		ID: "session-requirement", Title: "Sibling intent",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.CreateRequirement(sibling, core.Requirement{
		ID: requirement.ID, Title: "Sibling retries",
	}, core.RequirementVersion{
		Content: "# Sibling prose.",
		Statements: []core.RequirementStatement{{
			ID: "REQ-1", Statement: "Sibling statement.",
		}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-requirement",
	}); err != nil {
		t.Fatal(err)
	}

	guard := &requirementsScopedStore{Store: st}
	server := NewServer(guard)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
	}
	var summaries []requirementSummary
	if err = json.Unmarshal(response.Body.Bytes(), &summaries); err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Requirement.ID != requirement.ID ||
		summaries[0].CurrentVersion != nil || summaries[0].PendingVersionCount != 1 ||
		!summaries[0].ConfirmationEligible || summaries[0].Staleness.DeliveryAfterIntent {
		t.Fatalf("requirement summary=%+v", summaries)
	}
	for _, detailOnly := range []string{"pending_versions", "serving_blueprints", "planning_sessions", "artifacts", "lineage", "lineage_graph"} {
		if strings.Contains(response.Body.String(), `"`+detailOnly+`"`) {
			t.Fatalf("list includes detail-only field %q: %s", detailOnly, response.Body.String())
		}
	}
	if guard.fullLineage != 0 || guard.fullArtifacts != 0 || guard.neighborhood != 0 || guard.scopedArtifacts != 0 || guard.ownerArtifacts != 0 || guard.kindLinks != 0 {
		t.Fatalf("requirements queries full_lineage=%d full_artifacts=%d neighborhood=%d scoped_artifacts=%d owner_artifacts=%d kind_links=%d",
			guard.fullLineage, guard.fullArtifacts, guard.neighborhood, guard.scopedArtifacts, guard.ownerArtifacts, guard.kindLinks)
	}

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost,
		"/v1/requirements/"+requirement.ID+"/versions/1/confirm", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized confirmation status=%d", unauthorized.Code)
	}

	confirm := httptest.NewRequest(http.MethodPost,
		"/v1/requirements/"+requirement.ID+"/versions/1/confirm", nil)
	confirm.Header.Set("Authorization", "Bearer token")
	confirm.Header.Set("X-Conveyor-Actor", "requirements-reviewer")
	confirmed := httptest.NewRecorder()
	handler.ServeHTTP(confirmed, confirm)
	if confirmed.Code != http.StatusOK {
		t.Fatalf("confirm status=%d body=%s", confirmed.Code, confirmed.Body.String())
	}
	current, getErr := st.GetRequirement(ctx, requirement.ID)
	if getErr != nil || current.CurrentVersion != proposed.Version {
		t.Fatalf("confirmed requirement=%+v err=%v", current, getErr)
	}
	confirmedList := httptest.NewRecorder()
	handler.ServeHTTP(confirmedList, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
	if confirmedList.Code != http.StatusOK || !strings.Contains(confirmedList.Body.String(), `"current_version":{"requirement_id":"req-retries","version":1`) ||
		strings.Contains(confirmedList.Body.String(), `"content"`) || confirmedList.Body.Len() > 2048 {
		t.Fatalf("compact confirmed list status=%d bytes=%d body=%s", confirmedList.Code, confirmedList.Body.Len(), confirmedList.Body.String())
	}
	if guard.neighborhood != 0 || guard.scopedArtifacts != 0 || guard.ownerArtifacts != 0 || guard.kindLinks != 0 {
		t.Fatalf("confirmed list queries neighborhood=%d scoped_artifacts=%d owner_artifacts=%d kind_links=%d", guard.neighborhood, guard.scopedArtifacts, guard.ownerArtifacts, guard.kindLinks)
	}
	if guard.batchVersions != 2 || guard.batchEvents != 2 || guard.batchDelivery != 2 || guard.batchDeliveryEvents != 2 || guard.taskLists != 0 || guard.singleVersions != 0 || guard.singleEvents != 0 || guard.singleDelivery != 0 {
		t.Fatalf("confirmed list requirement reads batch_versions=%d batch_events=%d batch_delivery=%d batch_delivery_events=%d task_lists=%d single_versions=%d single_events=%d single_delivery=%d",
			guard.batchVersions, guard.batchEvents, guard.batchDelivery, guard.batchDeliveryEvents, guard.taskLists, guard.singleVersions, guard.singleEvents, guard.singleDelivery)
	}
	for name, calls := range map[string][][]string{
		"versions": guard.versionIDs, "events": guard.eventIDs, "delivery": guard.deliveryIDs,
	} {
		for _, ids := range calls {
			if !slices.Equal(ids, []string{requirement.ID}) {
				t.Fatalf("%s read IDs=%v, want [%s]", name, ids, requirement.ID)
			}
		}
	}
	for _, ids := range guard.deliveryTaskIDs {
		if len(ids) != 0 {
			t.Fatalf("delivery event task IDs=%v, want none for unlinked requirement", ids)
		}
	}

	detail := httptest.NewRecorder()
	handler.ServeHTTP(detail, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
		"/v1/requirements/"+requirement.ID, nil)))
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"current_version"`) ||
		strings.Contains(detail.Body.String(), `"pending_versions":[{`) {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(detail.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Artifacts) != 1 || view.Artifacts[0].ID != artifact.ID ||
		len(view.PlanningSessions) != 1 {
		t.Fatalf("detail requirement view=%+v", view)
	}
	assertDetailHasNoDocumentEvents(t, detail.Body.Bytes())
	// The detail reads only the requirement's own artifacts and its direct
	// serves links in both directions: no neighborhood walk, no lineage
	// artifact read, and no whole-workspace scan (component-lineage;
	// component-artifacts).
	if guard.neighborhood != 0 || guard.scopedArtifacts != 0 || guard.fullLineage != 0 || guard.fullArtifacts != 0 {
		t.Fatalf("detail queries neighborhood=%d scoped_artifacts=%d full_lineage=%d full_artifacts=%d", guard.neighborhood, guard.scopedArtifacts, guard.fullLineage, guard.fullArtifacts)
	}
	if guard.ownerArtifacts != 1 || !reflect.DeepEqual(guard.ownerReads, []store.ArtifactOwners{{RequirementIDs: []string{requirement.ID}}}) {
		t.Fatalf("detail artifact owner reads=%d owners=%+v", guard.ownerArtifacts, guard.ownerReads)
	}
	root := core.LineageNode{Type: core.LineageRequirement, ID: requirement.ID}
	if guard.kindLinks != 2 || !reflect.DeepEqual(guard.kindQueries, []core.LineageKindLinkQuery{
		{Nodes: []core.LineageNode{root}, Kind: "serves", FarType: core.LineageTask, Limit: requirementDetailServesReadLimit},
		{Nodes: []core.LineageNode{root}, Kind: "serves", Inbound: true, FarType: core.LineageTask, Limit: requirementDetailServesReadLimit},
	}) {
		t.Fatalf("detail kind-link reads=%d queries=%+v", guard.kindLinks, guard.kindQueries)
	}
	if guard.singleVersions != 1 || guard.singleEvents != 1 || guard.singleDelivery != 1 || guard.eventPages != 0 {
		t.Fatalf("detail requirement reads versions=%d events=%d delivery=%d event_pages=%d", guard.singleVersions, guard.singleEvents, guard.singleDelivery, guard.eventPages)
	}
	// The requirement's activity is served by the events route alone.
	events := httptest.NewRecorder()
	handler.ServeHTTP(events, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
		"/v1/requirements/"+requirement.ID+"/events", nil)))
	var page store.DocumentEventPage
	if events.Code != http.StatusOK || json.Unmarshal(events.Body.Bytes(), &page) != nil || len(page.Events) < 2 || guard.eventPages != 1 {
		t.Fatalf("requirement events status=%d event_pages=%d body=%s", events.Code, guard.eventPages, events.Body.String())
	}
}

type requirementsScopedStore struct {
	store.Store
	fullLineage, fullArtifacts, neighborhood, scopedArtifacts                 int
	ownerArtifacts, kindLinks                                                 int
	ownerReads                                                                []store.ArtifactOwners
	kindQueries                                                               []core.LineageKindLinkQuery
	batchVersions, batchEvents, batchDelivery, batchDeliveryEvents, taskLists int
	singleVersions, singleEvents, singleDelivery, eventPages                  int
	versionIDs, eventIDs, deliveryIDs, deliveryTaskIDs                        [][]string
	// readLog, when set, records each delivery read, in one order with the
	// reads of a monitor spy that shares it.
	readLog *[]string
}

func (st *requirementsScopedStore) logRead(read string) {
	if st.readLog != nil {
		*st.readLog = append(*st.readLog, read)
	}
}

func (st *requirementsScopedStore) ListDocumentEventPage(ctx context.Context, kind core.LineageNodeType, id string, query store.DocumentEventQuery) (store.DocumentEventPage, error) {
	st.eventPages++
	return st.Store.ListDocumentEventPage(ctx, kind, id, query)
}

func (st *requirementsScopedStore) ListRequirementVersionSummaries(ctx context.Context, selections []store.DocumentVersionSelection) (map[string][]core.RequirementVersion, error) {
	st.batchVersions++
	ids := make([]string, 0, len(selections))
	for _, selection := range selections {
		ids = append(ids, selection.ID)
	}
	st.versionIDs = append(st.versionIDs, ids)
	return st.Store.ListRequirementVersionSummaries(ctx, selections)
}

func (st *requirementsScopedStore) ListRequirementEventsForRequirements(ctx context.Context, ids []string) (map[string][]core.Event, error) {
	st.batchEvents++
	st.eventIDs = append(st.eventIDs, slices.Clone(ids))
	return st.Store.ListRequirementEventsForRequirements(ctx, ids)
}

func (st *requirementsScopedStore) ListRequirementVersions(ctx context.Context, requirementID string) ([]core.RequirementVersion, error) {
	st.singleVersions++
	return st.Store.ListRequirementVersions(ctx, requirementID)
}

func (st *requirementsScopedStore) ListRequirementEvents(ctx context.Context, requirementID string) ([]core.Event, error) {
	st.singleEvents++
	return st.Store.ListRequirementEvents(ctx, requirementID)
}

func (st *requirementsScopedStore) ListRequirementDeliveryLineageByRequirement(ctx context.Context, requirementIDs []string, budget core.LineageTraversalBudget) (map[string][]core.LineageLink, error) {
	st.batchDelivery++
	st.logRead("deliveries " + strings.Join(requirementIDs, " "))
	st.deliveryIDs = append(st.deliveryIDs, slices.Clone(requirementIDs))
	return st.Store.ListRequirementDeliveryLineageByRequirement(ctx, requirementIDs, budget)
}

func (st *requirementsScopedStore) ListRequirementDeliveryEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	st.batchDeliveryEvents++
	st.deliveryTaskIDs = append(st.deliveryTaskIDs, slices.Clone(taskIDs))
	return st.Store.ListRequirementDeliveryEventsForTasks(ctx, taskIDs)
}

func (st *requirementsScopedStore) ListTasks(ctx context.Context) ([]core.Task, error) {
	st.taskLists++
	return st.Store.ListTasks(ctx)
}

func (st *requirementsScopedStore) ListRequirementDeliveryLineage(ctx context.Context, requirementID string, budget core.LineageTraversalBudget) ([]core.LineageLink, error) {
	st.singleDelivery++
	st.logRead("delivery " + requirementID)
	return st.Store.ListRequirementDeliveryLineage(ctx, requirementID, budget)
}

func (st *requirementsScopedStore) ListLineageLinks(context.Context) ([]core.LineageLink, error) {
	st.fullLineage++
	return nil, fmt.Errorf("whole-workspace lineage scan forbidden")
}

func (st *requirementsScopedStore) ListArtifacts(context.Context) ([]core.Artifact, error) {
	st.fullArtifacts++
	return nil, fmt.Errorf("whole-workspace artifact scan forbidden")
}

func (st *requirementsScopedStore) ListLineageNeighborhood(ctx context.Context, roots []core.LineageNode, budget core.LineageTraversalBudget) ([]core.LineageLink, error) {
	st.neighborhood++
	return st.Store.ListLineageNeighborhood(ctx, roots, budget)
}

func (st *requirementsScopedStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	st.scopedArtifacts++
	return st.Store.ListArtifactsForLineage(ctx, nodes)
}

func (st *requirementsScopedStore) ListArtifactsForOwners(ctx context.Context, owners store.ArtifactOwners) ([]core.Artifact, error) {
	st.ownerArtifacts++
	st.ownerReads = append(st.ownerReads, owners)
	return st.Store.ListArtifactsForOwners(ctx, owners)
}

func (st *requirementsScopedStore) ListLineageKindLinks(ctx context.Context, query core.LineageKindLinkQuery) ([]core.LineageLink, error) {
	st.kindLinks++
	st.kindQueries = append(st.kindQueries, query)
	return st.Store.ListLineageKindLinks(ctx, query)
}

func TestRequirementStalenessFollowsLineageToChildMerge(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, proposed, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-linked-stale", Title: "Linked intent"}, core.RequirementVersion{
		Content: "# Linked intent", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery remains traceable."}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-linked-stale",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	blueprint := core.Task{ID: "blueprint-linked-stale", Workspace: "demo", Title: "Linked blueprint", Repo: "conveyor", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, blueprint); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: blueprint.ID, Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": requirement.ID})}); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: blueprint.ID, Kind: "spec.version_created", Payload: core.JSONPayload(map[string]any{"version": 1})}); err != nil {
		t.Fatal(err)
	}
	child := core.Task{ID: "child-linked-stale", Workspace: "demo", Title: "Linked child", Repo: "conveyor", ParentTaskID: blueprint.ID, OriginSpecVersion: 1, State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, child); err != nil {
		t.Fatal(err)
	}
	mergeAt := time.Now().UTC().Add(time.Minute)
	if err = st.AppendEvent(ctx, core.Event{TaskID: child.ID, Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": child.Title,
	})}); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{ID: "direct_push:conveyor:linked", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
		SourceURL: "https://example.test/commit/head", CommitSHA: "head", RequirementID: requirement.ID, TaskID: "monitor-linked-stale", DetectedAt: mergeAt.Add(time.Minute)}
	if _, fresh, recordErr := st.(monitor.Store).RecordDrift(ctx, drift); recordErr != nil || !fresh {
		t.Fatalf("record drift fresh=%t err=%v", fresh, recordErr)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{ExecutionSettings: &config.ContextualExecutionSettings{ControlPlane: config.ControlPlaneSettings{Planning: config.PlanningSettings{Context: config.LineageContextSettings{Depth: 1, Nodes: 4, RenderableBytes: 1024, ArtifactRefs: 2}}}}}, nil
	}
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 1 ||
		view.Staleness.Deliveries[0].TaskID != child.ID || view.Staleness.Deliveries[0].Label != child.Title ||
		!view.Staleness.Deliveries[0].At.Equal(mergeAt) || !view.Staleness.Deliveries[0].NeedsAttention ||
		!slices.Contains(view.Staleness.Deliveries[0].Reasons, "delivered through related work without serving this requirement") ||
		len(view.Staleness.ActiveDrift) != 1 || view.Staleness.ActiveDrift[0].ID != drift.ID {
		t.Fatalf("link-aware staleness=%+v", view.Staleness)
	}
	// The detail staleness proof above uses the deliberately small display budget.
	// The explorer independently follows its configured neighborhood budget.
	server.ConfigProvider = nil
	graphResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(graphResponse, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/lineage/requirement/"+requirement.ID, nil)))
	var graph core.LineageTraversal
	if graphResponse.Code != http.StatusOK {
		t.Fatal(graphResponse.Body.String())
	}
	if err := json.Unmarshal(graphResponse.Body.Bytes(), &graph); err != nil {
		t.Fatal(err)
	}
	foundMaterialization := false
	for _, link := range graph.Links {
		foundMaterialization = foundMaterialization || link.Kind == "materializes"
	}
	if !foundMaterialization {
		t.Fatalf("requirement graph does not reach child: %+v", graph)
	}
	labels := map[string]string{}
	for _, node := range graph.Nodes {
		labels[string(node.Type)+":"+node.ID] = node.Label
	}
	if labels["requirement:"+requirement.ID] != requirement.Title || labels["blueprint:"+blueprint.ID] != blueprint.Title || labels["task:"+child.ID] != child.Title {
		t.Fatalf("requirement graph labels=%v", labels)
	}
}

func TestDesignDriftCrossPostsPreserveSubjectAndResolveEverywhere(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	for _, id := range []string{"req-deployment", "req-lifecycle"} {
		requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{
			Content: "# Confirmed intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery stays aligned."}},
			Origin: core.RequirementOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	task := core.Task{ID: "shared-delivery", Workspace: "demo", Title: "Shared delivery", Repo: "conveyor", State: core.TaskMerged}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"req-deployment", "req-lifecycle"} {
		if _, err := st.ProposeRequirementServes(ctx, task.ID, id, core.RequirementServesOperator, false); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ConfirmRequirementServes(ctx, task.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	document, version, err := st.CreateSystemDesign(ctx,
		core.SystemDesign{ID: "design-system-architecture", Title: "System architecture", Category: "Architecture"},
		core.SystemDesignVersion{Content: "# System architecture\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{
		ID: "shared-design-drift", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.LineagedMerge,
		SourceURL: "https://example.test/pr/488", TaskID: task.ID, SystemDesignID: document.ID,
		SystemDesignVersion: version.Version, MatchingPaths: []string{"internal/store/storetest/task_operations.go"}, DetectedAt: time.Now().UTC(),
	}
	if _, fresh, err := st.(monitor.Store).RecordDrift(ctx, drift); err != nil || !fresh {
		t.Fatalf("record drift fresh=%t err=%v", fresh, err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	handler := server.Handler()
	list := func() []requirementView {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
		}
		var views []requirementView
		if err := json.Unmarshal(response.Body.Bytes(), &views); err != nil {
			t.Fatal(err)
		}
		return views
	}
	views := list()
	if len(views) != 2 {
		t.Fatalf("views=%+v", views)
	}
	for _, view := range views {
		if len(view.Staleness.ActiveDrift) != 1 || view.Staleness.ActiveDrift[0].ID != drift.ID ||
			view.Staleness.ActiveDrift[0].SystemDesignID != document.ID ||
			view.Staleness.ActiveDrift[0].SystemDesignVersion != version.Version {
			t.Fatalf("cross-posted drift for %s=%+v", view.Requirement.ID, view.Staleness.ActiveDrift)
		}
	}
	resolve := httptest.NewRequest(http.MethodPost, "/v1/monitor/drift/"+drift.ID+"/resolve", strings.NewReader(`{"outcome":"conflict_resolved"}`))
	resolve.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, resolve)
	if response.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", response.Code, response.Body.String())
	}
	for _, view := range list() {
		if len(view.Staleness.ActiveDrift) != 0 {
			t.Fatalf("resolved drift remained on %s: %+v", view.Requirement.ID, view.Staleness.ActiveDrift)
		}
	}
}

// Staleness walks delivery edges at task level.
// Task-centric delivery attaches the requirement to the task itself (change 3),
// so a merge on that task is the requirement's delivery — with no blueprint
// anywhere in the walk, and none invented to stand in for one.
func TestRequirementStalenessFollowsTaskLevelServesChain(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, proposed, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-task-chain", Title: "Task-chain intent"}, core.RequirementVersion{
		Content:    "# Delivery follows the task that serves the requirement.",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Task-level service is delivery authority."}},
		Origin:     core.RequirementOriginChat, OriginSessionID: "session-task-chain",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "task-chain-delivery", Workspace: "demo", Title: "Task-chain delivery", Repo: "conveyor", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{
		"id": requirement.ID, "version": proposed.Version,
	})}); err != nil {
		t.Fatal(err)
	}
	mergeAt := time.Now().UTC().Add(time.Minute)
	if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": task.Title,
	})}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 1 ||
		view.Staleness.Deliveries[0].TaskID != task.ID || view.Staleness.Deliveries[0].Label != task.Title ||
		!view.Staleness.Deliveries[0].At.Equal(mergeAt) || view.Staleness.Deliveries[0].NeedsAttention ||
		len(view.Staleness.Deliveries[0].Reasons) != 0 {
		t.Fatalf("task-chain staleness=%+v", view.Staleness)
	}
	if len(view.ServingBlueprints) != 0 {
		t.Fatalf("task-centric delivery invented a blueprint record: %+v", view.ServingBlueprints)
	}
	if len(view.ServingTasks) != 1 || view.ServingTasks[0].ID != task.ID {
		t.Fatalf("task-centric serving tasks = %+v", view.ServingTasks)
	}
}

func TestRequirementDeliveryClassificationNamesSuspectConditions(t *testing.T) {
	confirmedV1 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	confirmedV2 := confirmedV1.Add(time.Hour)
	mergeAt := confirmedV2.Add(time.Hour)
	versions := []core.RequirementVersion{
		{RequirementID: "req-versioned", Version: 1, Confirmed: true, ConfirmedAt: confirmedV1},
		{RequirementID: "req-versioned", Version: 2, Confirmed: true, ConfirmedAt: confirmedV2},
	}
	contextEvent := core.Event{TaskID: "delivery", Kind: store.TaskContextRequirementAdded, At: confirmedV1.Add(time.Minute), Payload: core.JSONPayload(map[string]any{
		"id": "req-versioned", "version": 1,
	})}

	t.Run("version skew", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			TaskID: "delivery", Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{"task_title": "Versioned delivery"}),
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, true)
		if len(deliveries) != 1 || !deliveries[0].NeedsAttention ||
			!slices.Contains(deliveries[0].Reasons, "planned against v1; v2 was current at merge") {
			t.Fatalf("version-skew delivery = %+v", deliveries)
		}
	})

	t.Run("explicit reviewed reconciliation", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{
				"head_sha": "reviewed-head", "approved_head_sha": "reviewed-head", "factory_review_validated": true,
			}),
		}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("reviewed reconciliation = %+v", deliveries)
		}
	})

	t.Run("explicit outside reconciliation", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{
				"head_sha": "outside-head", "approved_head_sha": "reviewed-head", "factory_review_validated": false,
			}),
		}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
		if len(deliveries) != 1 || !deliveries[0].NeedsAttention || !slices.Contains(deliveries[0].Reasons, "merged outside factory review") {
			t.Fatalf("outside reconciliation = %+v", deliveries)
		}
	})

	t.Run("legacy approved round matching reconciled head", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			ID: 10, TaskID: "delivery", Kind: "review.round_completed", At: mergeAt, Payload: core.JSONPayload(map[string]any{
				"verdict": "approve", "approved_head_sha": "reviewed-head",
			}),
		}, {
			ID: 20, TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{"head_sha": "reviewed-head"}),
		}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("legacy reviewed reconciliation = %+v", deliveries)
		}
	})

	t.Run("legacy evidence must precede and match merge", func(t *testing.T) {
		for _, review := range []core.Event{
			{ID: 10, TaskID: "delivery", Kind: "review.round_completed", At: mergeAt.Add(-time.Minute), Payload: core.JSONPayload(map[string]any{"verdict": "approve", "approved_head_sha": "other-head"})},
			{ID: 30, TaskID: "delivery", Kind: "review.round_completed", At: mergeAt, Payload: core.JSONPayload(map[string]any{"verdict": "approve", "approved_head_sha": "reviewed-head"})},
			{ID: 30, TaskID: "delivery", Kind: "review.round_completed", At: mergeAt.Add(time.Minute), Payload: core.JSONPayload(map[string]any{"verdict": "approve", "approved_head_sha": "reviewed-head"})},
		} {
			deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, review, {
				ID: 20, TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{"head_sha": "reviewed-head"}),
			}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
			if len(deliveries) != 1 || !deliveries[0].NeedsAttention || !slices.Contains(deliveries[0].Reasons, "merged outside factory review") {
				t.Fatalf("ambiguous reconciliation = %+v", deliveries)
			}
		}
	})

	t.Run("legacy per-seat approval remains ambiguous", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			ID: 10, TaskID: "delivery", Kind: "review.completed", At: mergeAt.Add(-time.Minute), Payload: core.JSONPayload(map[string]any{
				"verdict": "approve", "review_round": 0, "reviewed_commit_sha": "reviewed-head",
			}),
		}, {
			ID: 20, TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{"head_sha": "reviewed-head"}),
		}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
		if len(deliveries) != 1 || !deliveries[0].NeedsAttention ||
			!slices.Contains(deliveries[0].Reasons, "merged outside factory review") {
			t.Fatalf("ambiguous per-seat reconciliation = %+v", deliveries)
		}
	})

	t.Run("legacy reconciliation preserves other reasons", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			ID: 20, TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{"head_sha": "unknown-head"}),
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, false)
		if len(deliveries) != 1 || !deliveries[0].NeedsAttention ||
			!slices.Contains(deliveries[0].Reasons, "merged outside factory review") ||
			!slices.Contains(deliveries[0].Reasons, "planned against v1; v2 was current at merge") ||
			!slices.Contains(deliveries[0].Reasons, "delivered through related work without serving this requirement") {
			t.Fatalf("reconciled delivery = %+v", deliveries)
		}
	})

	t.Run("routine", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			TaskID: "delivery", Kind: "merge.confirmed", At: confirmedV1.Add(2 * time.Minute),
		}}, versions[:1], "req-versioned", requirementDeliveryWatermark{At: confirmedV1}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("routine delivery = %+v", deliveries)
		}
	})

	// An unrecoverable planned version is an incomplete evaluation: the
	// delivery stays neutral activity and no other branch adds a reason
	// (req-260811-228be6 AC-1.1, AC-1.4).
	t.Run("missing direct context is not evaluated", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{{
			ID: 44, TaskID: "delivery", Kind: "merge.confirmed", At: mergeAt,
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 ||
			deliveries[0].PinnedVersion != 0 || deliveries[0].CurrentVersion != 2 {
			t.Fatalf("missing-context delivery = %+v", deliveries)
		}
	})

	t.Run("missing direct context suppresses every reason on a reconciled delivery", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{{
			ID: 45, TaskID: "delivery", Kind: "merge.reconciled", At: mergeAt,
			Payload: core.JSONPayload(map[string]any{"head_sha": "outside-head", "approved_head_sha": "reviewed-head", "factory_review_validated": false}),
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("incomplete reconciled delivery = %+v", deliveries)
		}
	})

	t.Run("removed direct context is not evaluated", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{contextEvent, {
			ID: 46, TaskID: "delivery", Kind: store.TaskContextRequirementRemoved, At: confirmedV2.Add(time.Minute),
			Payload: core.JSONPayload(map[string]any{"id": "req-versioned"}),
		}, {
			ID: 47, TaskID: "delivery", Kind: "merge.confirmed", At: mergeAt,
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, true)
		if len(deliveries) != 1 || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("removed-context delivery = %+v", deliveries)
		}
	})

	t.Run("non-serving delivery without a pin stays suspect", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{{
			ID: 48, TaskID: "delivery", Kind: "merge.confirmed", At: mergeAt,
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, false)
		if len(deliveries) != 1 || !deliveries[0].NeedsAttention ||
			!slices.Contains(deliveries[0].Reasons, "delivered through related work without serving this requirement") {
			t.Fatalf("non-serving delivery = %+v", deliveries)
		}
	})

	t.Run("same timestamp context is event bounded", func(t *testing.T) {
		deliveries := classifyRequirementDeliveries("delivery", []core.Event{{
			ID: 101, TaskID: "delivery", Kind: "merge.confirmed", At: mergeAt,
		}, {
			ID: 102, TaskID: "delivery", Kind: store.TaskContextRequirementActive, At: mergeAt,
			Payload: core.JSONPayload(map[string]any{"id": "req-versioned", "version": 2}),
		}}, versions, "req-versioned", requirementDeliveryWatermark{At: confirmedV2}, true)
		if len(deliveries) != 1 || deliveries[0].PinnedVersion != 0 ||
			deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
			t.Fatalf("event-bounded delivery = %+v", deliveries)
		}
	})
}

func TestRequirementDeliveryReevaluatesReportedReconciliationSignal(t *testing.T) {
	confirmedAt := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	mergeAt := time.Date(2026, 8, 19, 7, 26, 26, 739471000, time.UTC)
	versions := []core.RequirementVersion{{
		RequirementID: "req-260811-0ee057", Version: 17, Confirmed: true, ConfirmedAt: confirmedAt,
	}}
	events := []core.Event{{
		ID: 281500, TaskID: "260819-1630df", Kind: store.TaskContextRequirementAdded, At: mergeAt.Add(-time.Hour),
		Payload: core.JSONPayload(map[string]any{"id": "req-260811-0ee057", "version": 17}),
	}, {
		ID: 282079, TaskID: "260819-1630df", Kind: "review.round_completed", At: time.Date(2026, 8, 19, 7, 26, 9, 52663000, time.UTC),
		Payload: core.JSONPayload(map[string]any{
			"review_round": 1, "verdict": "approve", "approved_head_sha": "b309532aa8c2ec66ce0e4f42fdf7dc5bdd1298b7",
		}),
	}, {
		ID: 282087, TaskID: "260819-1630df", Kind: "merge.reconciled", At: mergeAt,
		Payload: core.JSONPayload(map[string]any{
			"url":      "https://github.com/kidus-tiliksew/conveyor/pull/642",
			"head_sha": "b309532aa8c2ec66ce0e4f42fdf7dc5bdd1298b7",
		}),
	}}

	deliveries := classifyRequirementDeliveries("260819-1630df", events, versions, "req-260811-0ee057", requirementDeliveryWatermark{At: confirmedAt}, true)
	if len(deliveries) != 1 || deliveries[0].DeliveryEventID != 282087 || deliveries[0].URL != "https://github.com/kidus-tiliksew/conveyor/pull/642" || deliveries[0].NeedsAttention || len(deliveries[0].Reasons) != 0 {
		t.Fatalf("reported reconciliation re-evaluation = %+v", deliveries)
	}
}

func TestRequirementDeliveryReproducesSuppliedVersionSignal(t *testing.T) {
	confirmedV2 := time.Date(2026, 8, 8, 16, 48, 10, 669012000, time.UTC)
	contextAt := time.Date(2026, 8, 13, 16, 25, 11, 181114000, time.UTC)
	confirmedV3 := time.Date(2026, 8, 13, 16, 36, 59, 381747000, time.UTC)
	mergeAt := time.Date(2026, 8, 13, 16, 53, 15, 905326000, time.UTC)
	versions := []core.RequirementVersion{
		{RequirementID: "req-security-boundaries", Version: 2, Confirmed: true, ConfirmedAt: confirmedV2},
		{RequirementID: "req-security-boundaries", Version: 3, Confirmed: true, ConfirmedAt: confirmedV3},
	}
	events := []core.Event{{
		ID: 265646, TaskID: "260813-21d15e", Kind: store.TaskContextRequirementAdded, At: contextAt,
		Payload: core.JSONPayload(map[string]any{"id": "req-security-boundaries"}),
	}, {
		ID: 266166, TaskID: "260813-21d15e", Kind: "merge.confirmed", At: mergeAt,
		Payload: core.JSONPayload(map[string]any{"url": "https://github.com/kidus-tiliksew/conveyor/pull/529"}),
	}}
	deliveries := classifyRequirementDeliveries("260813-21d15e", events, versions, "req-security-boundaries", requirementDeliveryWatermark{At: confirmedV2}, true)
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %+v", deliveries)
	}
	delivery := deliveries[0]
	if delivery.SignalID != "efae210dca1db05af670a28445b532694f59c00c086966e9df595e9a8053f2cc" ||
		delivery.PinnedVersion != 2 || delivery.CurrentVersion != 3 || delivery.DeliveryEventID != 266166 ||
		delivery.URL != "https://github.com/kidus-tiliksew/conveyor/pull/529" ||
		!slices.Equal(delivery.Reasons, []string{"planned against v2; v3 was current at merge"}) {
		t.Fatalf("supplied delivery = %+v", delivery)
	}
}

func TestRequirementStalenessReproducesExecutionConfigurationV3V4Signal(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, proposed, err := st.CreateRequirement(ctx, core.Requirement{
		ID: "req-execution-configuration", Title: "Execution configuration: harnesses and setups",
	}, core.RequirementVersion{
		Content: "# Initial execution configuration.",
		Statements: []core.RequirementStatement{{
			ID: "REQ-6", Statement: "Serviceability remains advisory.",
		}}, Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(version core.RequirementVersion) core.RequirementVersion {
		t.Helper()
		_, confirmed, confirmErr := st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version)
		if confirmErr != nil {
			t.Fatal(confirmErr)
		}
		return confirmed
	}
	propose := func(content string, statements []core.RequirementStatement) core.RequirementVersion {
		t.Helper()
		version, proposeErr := st.ProposeRequirementVersion(ctx, core.RequirementVersion{
			RequirementID: requirement.ID, Content: "# " + content, Statements: statements, Origin: core.RequirementOriginOperator,
		})
		if proposeErr != nil {
			t.Fatal(proposeErr)
		}
		return version
	}
	statementsV3 := []core.RequirementStatement{{ID: "REQ-6", Statement: "Serviceability remains advisory and claimant-aware."}}
	confirm(proposed)
	confirm(propose("Execution configuration v2.", statementsV3))
	v3 := confirm(propose("Execution configuration v3.", statementsV3))

	delivery := core.Task{
		ID: "260815-4804be", Workspace: "demo", Title: "Add interactive local execution setup wizard",
		Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-260815-4804be", State: core.TaskMerged,
	}
	if err = st.CreateTask(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	// The historical event omitted an explicit version. Classification must
	// resolve that pin at the event instant rather than from today's task view.
	if err = st.AppendEvent(ctx, core.Event{
		TaskID: delivery.ID, Kind: store.TaskContextRequirementAdded, At: v3.ConfirmedAt,
		Payload: core.JSONPayload(map[string]any{"id": requirement.ID}),
	}); err != nil {
		t.Fatal(err)
	}
	statementsV4 := append(slices.Clone(statementsV3), core.RequirementStatement{
		ID: "REQ-7", Statement: "Workspace policy contains no execution detail.",
	})
	v4 := confirm(propose("Execution configuration v4 retires server execution detail.", statementsV4))
	mergeAt := v4.ConfirmedAt.Add(time.Second)
	if err = st.AppendEvent(ctx, core.Event{
		TaskID: delivery.ID, Kind: "merge.confirmed", At: mergeAt,
		Payload: core.JSONPayload(map[string]any{
			"url": "https://github.com/kidus-tiliksew/conveyor/pull/569", "pull_request": 569,
		}),
	}); err != nil {
		t.Fatal(err)
	}

	// A merge in the same workspace is not a delivery candidate without the
	// requirement's bounded serving/materialization lineage.
	unrelated := core.Task{ID: "unrelated-merge", Workspace: "demo", Title: "Unrelated merge", Repo: "conveyor", State: core.TaskMerged}
	if err = st.CreateTask(ctx, unrelated); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: unrelated.ID, Kind: "merge.confirmed", At: mergeAt}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	getView := func() requirementView {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
		}
		var view requirementView
		if unmarshalErr := json.Unmarshal(response.Body.Bytes(), &view); unmarshalErr != nil {
			t.Fatal(unmarshalErr)
		}
		return view
	}

	view := getView()
	if !view.Staleness.DeliveryAfterIntent || view.Staleness.PartialEvaluation || len(view.Staleness.Deliveries) != 1 {
		t.Fatalf("reported delivery staleness=%+v", view.Staleness)
	}
	signal := view.Staleness.Deliveries[0]
	if signal.TaskID != delivery.ID || signal.EventKind != "merge.confirmed" || !signal.At.Equal(mergeAt) ||
		signal.PinnedVersion != 3 || signal.CurrentVersion != 4 || !signal.NeedsAttention ||
		!slices.Equal(signal.Reasons, []string{"planned against v3; v4 was current at merge"}) ||
		signal.URL != "https://github.com/kidus-tiliksew/conveyor/pull/569" || signal.SignalID == "" {
		t.Fatalf("reported v3/v4 signal=%+v", signal)
	}
	if repeated := getView().Staleness.Deliveries[0]; repeated.SignalID != signal.SignalID {
		t.Fatalf("signal identity changed: first=%s repeated=%s", signal.SignalID, repeated.SignalID)
	}
}

func TestRequirementStalenessAcknowledgmentAndFollowUpLifecycle(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "alice", Role: core.ActorHuman})
	st := store.NewMemory()
	requirement, v1, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-actionable-staleness", Title: "Actionable staleness"}, core.RequirementVersion{
		Content: "# First intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery stays aligned."}}, Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, v1.Version); err != nil {
		t.Fatal(err)
	}
	deliveryTask := core.Task{ID: "stale-delivery", Workspace: "demo", Title: "Stale delivery", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-stale-delivery", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, deliveryTask); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: deliveryTask.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": requirement.ID, "version": v1.Version})}); err != nil {
		t.Fatal(err)
	}
	v2, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: requirement.ID, Content: "# Second intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery stays aligned with revisions."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, v2.Version); err != nil {
		t.Fatal(err)
	}
	firstMerge := time.Now().UTC().Add(time.Minute)
	if err = st.AppendEvent(ctx, core.Event{TaskID: deliveryTask.ID, Kind: "merge.confirmed", At: firstMerge, Payload: core.JSONPayload(map[string]any{
		"url": "https://example.test/pull/1", "task_title": deliveryTask.Title,
	})}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Investigate stale delivery", nil }
	handler := server.Handler()
	getView := func() requirementView {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("requirement status=%d body=%s", response.Code, response.Body.String())
		}
		var view requirementView
		if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	mutate := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("X-Conveyor-Actor", "alice")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	view := getView()
	if !view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 1 || view.Staleness.Deliveries[0].SignalID == "" || view.Staleness.Deliveries[0].URL == "" {
		t.Fatalf("initial signal=%+v", view.Staleness)
	}
	firstSignal := view.Staleness.Deliveries[0]
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
	var summaries []requirementSummary
	if listResponse.Code != http.StatusOK || json.Unmarshal(listResponse.Body.Bytes(), &summaries) != nil ||
		len(summaries) != 1 || len(summaries[0].Staleness.Deliveries) != 1 ||
		summaries[0].Staleness.Deliveries[0].SignalID != firstSignal.SignalID {
		t.Fatalf("list/detail causal delivery mismatch: status=%d summaries=%+v", listResponse.Code, summaries)
	}
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/v1/requirements/%s/staleness/%s/acknowledge", requirement.ID, firstSignal.SignalID), nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized acknowledgment status=%d", unauthorized.Code)
	}
	acknowledged := mutate(fmt.Sprintf("/v1/requirements/%s/staleness/%s/acknowledge", requirement.ID, firstSignal.SignalID))
	if acknowledged.Code != http.StatusCreated {
		t.Fatalf("acknowledge status=%d body=%s", acknowledged.Code, acknowledged.Body.String())
	}
	view = getView()
	if view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 0 {
		t.Fatalf("acknowledged signal remained raised: %+v", view.Staleness)
	}
	staleRetry := mutate(fmt.Sprintf("/v1/requirements/%s/staleness/%s/acknowledge", requirement.ID, firstSignal.SignalID))
	if staleRetry.Code != http.StatusConflict {
		t.Fatalf("stale acknowledgment retry status=%d body=%s", staleRetry.Code, staleRetry.Body.String())
	}
	ackEvents, err := st.ListRequirementEvents(ctx, requirement.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundAck := false
	for _, event := range ackEvents {
		foundAck = foundAck || (event.Kind == "requirement.staleness_acknowledged" && event.ActorID == "user:local-operator" && event.ActorRole == core.ActorUser)
	}
	if !foundAck {
		t.Fatalf("audited acknowledgment missing from requirement timeline: %+v", ackEvents)
	}

	// Event ID breaks a timestamp tie, so a later append at the same stored
	// instant still sits beyond the acknowledged-through watermark.
	secondMerge := firstMerge
	if err = st.AppendEvent(ctx, core.Event{TaskID: deliveryTask.ID, Kind: "merge.confirmed", At: secondMerge, Payload: core.JSONPayload(map[string]any{
		"url": "https://example.test/pull/2", "task_title": deliveryTask.Title,
	})}); err != nil {
		t.Fatal(err)
	}
	view = getView()
	if !view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 1 || view.Staleness.Deliveries[0].SignalID == firstSignal.SignalID {
		t.Fatalf("later delivery did not raise a fresh signal: %+v", view.Staleness)
	}
	secondSignal := view.Staleness.Deliveries[0]
	followUpPath := fmt.Sprintf("/v1/requirements/%s/staleness/%s/follow-up", requirement.ID, secondSignal.SignalID)
	created := mutate(followUpPath)
	if created.Code != http.StatusCreated {
		t.Fatalf("follow-up create status=%d body=%s", created.Code, created.Body.String())
	}
	var firstResult struct {
		Task    core.Task `json:"task"`
		Created bool      `json:"created"`
	}
	if err = json.Unmarshal(created.Body.Bytes(), &firstResult); err != nil {
		t.Fatal(err)
	}
	retried := mutate(followUpPath)
	if retried.Code != http.StatusOK {
		t.Fatalf("follow-up retry status=%d body=%s", retried.Code, retried.Body.String())
	}
	var retryResult struct {
		Task    core.Task `json:"task"`
		Created bool      `json:"created"`
	}
	if err = json.Unmarshal(retried.Body.Bytes(), &retryResult); err != nil {
		t.Fatal(err)
	}
	if firstResult.Task.ID == "" || firstResult.Task.ID != retryResult.Task.ID || !firstResult.Created || retryResult.Created {
		t.Fatalf("follow-up dedup first=%+v retry=%+v", firstResult, retryResult)
	}
	context, err := store.TaskContextForTask(ctx, st, firstResult.Task.ID)
	if err != nil || len(context.Requirements) != 1 || context.Requirements[0].ID != requirement.ID {
		t.Fatalf("follow-up requirement context=%+v err=%v", context, err)
	}
	view = getView()
	if view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 1 || view.Staleness.Deliveries[0].FollowUp == nil || view.Staleness.Deliveries[0].FollowUp.TaskID != firstResult.Task.ID {
		t.Fatalf("open follow-up did not replace attention: %+v", view.Staleness)
	}
	listResponse = httptest.NewRecorder()
	handler.ServeHTTP(listResponse, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
	summaries = nil
	if listResponse.Code != http.StatusOK || json.Unmarshal(listResponse.Body.Bytes(), &summaries) != nil ||
		len(summaries) != 1 || len(summaries[0].Staleness.Deliveries) != 1 ||
		summaries[0].Staleness.Deliveries[0].FollowUp == nil ||
		summaries[0].Staleness.Deliveries[0].FollowUp.TaskID != firstResult.Task.ID {
		t.Fatalf("linked causal delivery missing from list: status=%d summaries=%+v", listResponse.Code, summaries)
	}
}

// TestRequirementStalenessTreatsUnrecoverablePlannedVersionAsNotEvaluated
// covers req-260811-228be6 AC-1.1 and AC-1.4 through the HTTP read model: a
// directly serving delivery whose planned version cannot be recovered raises
// no stale signal on the list or detail view, while a complete suspect
// delivery on the same requirement still does.
func TestRequirementStalenessTreatsUnrecoverablePlannedVersionAsNotEvaluated(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "alice", Role: core.ActorHuman})
	st := store.NewMemory()
	requirement, v1, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-unrecoverable-pin", Title: "Unrecoverable pin"}, core.RequirementVersion{
		Content: "# Intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery stays aligned."}}, Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, v1.Version); err != nil {
		t.Fatal(err)
	}
	unpinned := core.Task{ID: "unpinned-delivery", Workspace: "demo", Title: "Unpinned delivery", Repo: "conveyor", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, unpinned); err != nil {
		t.Fatal(err)
	}
	// The context event predates every confirmed version and names none, so
	// the task directly serves the requirement but its planned version is
	// unrecoverable.
	if err = st.AppendEvent(ctx, core.Event{TaskID: unpinned.ID, Kind: store.TaskContextRequirementAdded, At: time.Now().UTC().Add(-time.Hour),
		Payload: core.JSONPayload(map[string]any{"id": requirement.ID})}); err != nil {
		t.Fatal(err)
	}
	mergeAt := time.Now().UTC().Add(time.Minute)
	if err = st.AppendEvent(ctx, core.Event{TaskID: unpinned.ID, Kind: "merge.reconciled", At: mergeAt, Payload: core.JSONPayload(map[string]any{
		"head_sha": "outside-head", "approved_head_sha": "reviewed-head", "factory_review_validated": false, "task_title": unpinned.Title,
	})}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	getView := func() requirementView {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("requirement status=%d body=%s", response.Code, response.Body.String())
		}
		var view requirementView
		if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	listSummaries := func() []requirementSummary {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)))
		var summaries []requirementSummary
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &summaries) != nil || len(summaries) != 1 {
			t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
		}
		return summaries
	}

	view := getView()
	if view.Staleness.DeliveryAfterIntent || view.Staleness.PartialEvaluation || len(view.Staleness.Deliveries) != 1 ||
		view.Staleness.Deliveries[0].TaskID != unpinned.ID || view.Staleness.Deliveries[0].NeedsAttention ||
		len(view.Staleness.Deliveries[0].Reasons) != 0 {
		t.Fatalf("unrecoverable pin raised staleness on detail: %+v", view.Staleness)
	}
	summaries := listSummaries()
	if summaries[0].Staleness.DeliveryAfterIntent || len(summaries[0].Staleness.Deliveries) != 1 || summaries[0].Staleness.Deliveries[0].NeedsAttention {
		t.Fatalf("unrecoverable pin raised staleness on list: %+v", summaries[0].Staleness)
	}
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/requirements/%s/staleness/%s/acknowledge", requirement.ID, view.Staleness.Deliveries[0].SignalID), nil)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("X-Conveyor-Actor", "alice")
	acknowledged := httptest.NewRecorder()
	handler.ServeHTTP(acknowledged, request)
	if acknowledged.Code == http.StatusCreated {
		t.Fatalf("not-evaluated delivery accepted an acknowledgment: %s", acknowledged.Body.String())
	}

	// Positive control: a complete delivery merged outside factory review on
	// the same requirement still raises the signal.
	pinned := core.Task{ID: "pinned-outside-delivery", Workspace: "demo", Title: "Pinned outside delivery", Repo: "conveyor", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, pinned); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: pinned.ID, Kind: store.TaskContextRequirementAdded,
		Payload: core.JSONPayload(map[string]any{"id": requirement.ID, "version": v1.Version})}); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: pinned.ID, Kind: "merge.reconciled", At: mergeAt.Add(time.Minute), Payload: core.JSONPayload(map[string]any{
		"head_sha": "outside-head", "approved_head_sha": "reviewed-head", "factory_review_validated": false, "task_title": pinned.Title,
	})}); err != nil {
		t.Fatal(err)
	}
	view = getView()
	suspect := 0
	for _, delivery := range view.Staleness.Deliveries {
		switch delivery.TaskID {
		case unpinned.ID:
			if delivery.NeedsAttention || len(delivery.Reasons) != 0 {
				t.Fatalf("unrecoverable pin became suspect: %+v", delivery)
			}
		case pinned.ID:
			if !delivery.NeedsAttention || !slices.Contains(delivery.Reasons, "merged outside factory review") {
				t.Fatalf("complete outside delivery lost its signal: %+v", delivery)
			}
			suspect++
		}
	}
	if !view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 2 || suspect != 1 {
		t.Fatalf("mixed staleness=%+v", view.Staleness)
	}
	summaries = listSummaries()
	listSuspect := 0
	for _, delivery := range summaries[0].Staleness.Deliveries {
		if delivery.NeedsAttention {
			listSuspect++
		}
	}
	if !summaries[0].Staleness.DeliveryAfterIntent || listSuspect != 1 {
		t.Fatalf("list counted the unrecoverable pin: %+v", summaries[0].Staleness)
	}
}

// displayOnlyServesStore answers the detail's inbound serves read with 300
// legacy task -serves-> requirement links. The delivery read never sees
// them.
type displayOnlyServesStore struct {
	store.Store
	links []core.LineageLink
}

func (st *displayOnlyServesStore) ListLineageKindLinks(ctx context.Context, query core.LineageKindLinkQuery) ([]core.LineageLink, error) {
	if query.Kind != "serves" || !query.Inbound || query.FarType != core.LineageTask {
		return st.Store.ListLineageKindLinks(ctx, query)
	}
	links := st.links
	if len(links) > query.Limit {
		links = links[:query.Limit]
	}
	return append([]core.LineageLink(nil), links...), nil
}

func TestRequirementStalenessIgnoresDisplayTruncation(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	base := store.NewMemory()
	requirement, proposed, err := base.CreateRequirement(ctx, core.Requirement{ID: "req-display-truncated", Title: "Bounded intent"}, core.RequirementVersion{
		Content: "# Bounded intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Display fan-out does not suppress staleness."}},
		Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = base.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "display-truncated-delivery", Workspace: "demo", Title: "Display-independent delivery", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-display-truncated-delivery", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err = base.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err = base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{
		"id": requirement.ID, "version": proposed.Version,
	})}); err != nil {
		t.Fatal(err)
	}
	mergeAt := time.Now().UTC().Add(time.Minute)
	if err = base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": task.Title,
	})}); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{ID: "direct_push:conveyor:display-independent", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
		SourceURL: "https://example.test/commit/head", CommitSHA: "head", TaskID: task.ID, DetectedAt: mergeAt.Add(time.Minute)}
	if _, fresh, recordErr := base.(monitor.Store).RecordDrift(ctx, drift); recordErr != nil || !fresh {
		t.Fatalf("record drift fresh=%t err=%v", fresh, recordErr)
	}
	// Display-only tasks reach the requirement only through legacy inbound
	// serves links. One of them merged after confirmation without holding
	// the requirement in its context, and a drift names it. Neither may
	// change the delivery result or the drift attribution.
	display := &displayOnlyServesStore{Store: base}
	for index := 0; index < 300; index++ {
		id := fmt.Sprintf("display-%03d", index)
		if err = base.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: "Display-only " + id, Repo: "conveyor", BaseBranch: "main",
			Branch: "conveyor/task-" + id, State: core.TaskMerged, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		display.links = append(display.links, core.LineageLink{Workspace: "demo", SrcType: core.LineageTask, SrcID: id,
			DstType: core.LineageRequirement, DstID: requirement.ID, Kind: "serves", CreatedByEventID: int64(1_000_000 + index), CreatedAt: time.Now().UTC()})
	}
	if err = base.AppendEvent(ctx, core.Event{TaskID: "display-000", Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "display-base", "head_sha": "display-head", "task_title": "Display-only display-000",
	})}); err != nil {
		t.Fatal(err)
	}
	displayDrift := monitor.Drift{ID: "direct_push:conveyor:display-only", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
		SourceURL: "https://example.test/commit/display-head", CommitSHA: "display-head", TaskID: "display-000", DetectedAt: mergeAt.Add(time.Minute)}
	if _, fresh, recordErr := base.(monitor.Store).RecordDrift(ctx, displayDrift); recordErr != nil || !fresh {
		t.Fatalf("record display drift fresh=%t err=%v", fresh, recordErr)
	}
	server := NewServer(display)
	server.Workspace = "demo"
	server.Monitor = &monitor.Service{Store: base.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Staleness.PartialEvaluation || view.Staleness.DeliveryAfterIntent ||
		len(view.Staleness.Deliveries) != 1 || view.Staleness.Deliveries[0].TaskID != task.ID ||
		view.Staleness.Deliveries[0].NeedsAttention || len(view.Staleness.ActiveDrift) != 1 || view.Staleness.ActiveDrift[0].ID != drift.ID {
		t.Fatalf("display-independent staleness=%+v", view.Staleness)
	}
	// The display-only tasks still list, capped at 255 with the delivery
	// task, and the cut adds no marker.
	ids := make([]string, 0, len(view.ServingTasks))
	for _, served := range view.ServingTasks {
		ids = append(ids, served.ID)
	}
	if len(ids) != requirementDetailServingTaskLimit || ids[0] != "display-000" || !sort.StringsAreSorted(ids) {
		t.Fatalf("display serving tasks = %d first=%v sorted=%t", len(ids), ids[:1], sort.StringsAreSorted(ids))
	}
}

type truncatedDeliveryLineageStore struct{ store.Store }

func (st *truncatedDeliveryLineageStore) ListRequirementDeliveryLineage(_ context.Context, requirementID string, _ core.LineageTraversalBudget) ([]core.LineageLink, error) {
	links := make([]core.LineageLink, 0, 300)
	for index := 0; index < 300; index++ {
		links = append(links, core.LineageLink{
			Workspace: "demo", SrcType: core.LineageRequirement, SrcID: requirementID,
			DstType: core.LineageTask, DstID: fmt.Sprintf("delivery-%03d", index), Kind: "serves", CreatedByEventID: int64(index + 1),
		})
	}
	return links, nil
}

func TestRequirementStalenessSurfacesTruncatedDeliveryEvaluation(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	base := store.NewMemory()
	requirement, proposed, err := base.CreateRequirement(ctx, core.Requirement{ID: "req-partial", Title: "Bounded delivery"}, core.RequirementVersion{
		Content: "# Bounded delivery.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Partial delivery evaluation is visible."}},
		Origin: core.RequirementOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = base.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	// Every delivery task exists, and one merged after confirmation without
	// holding the requirement in its context: a complete evaluation would
	// flag it.
	for index := 0; index < 300; index++ {
		id := fmt.Sprintf("delivery-%03d", index)
		if err = base.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: "Delivery " + id, Repo: "conveyor", BaseBranch: "main",
			Branch: "conveyor/task-" + id, State: core.TaskMerged, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if err = base.AppendEvent(ctx, core.Event{TaskID: "delivery-000", Kind: "merge.confirmed", At: time.Now().UTC().Add(time.Minute), Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": "Delivery delivery-000",
	})}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(&truncatedDeliveryLineageStore{Store: base})
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Staleness.PartialEvaluation || view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 0 {
		t.Fatalf("partial staleness = %+v", view.Staleness)
	}
	// The display reads serves links directly, and this stub adds delivery
	// links only, so the detail lists no serving task.
	if len(view.ServingTasks) != 0 {
		t.Fatalf("serving tasks = %d", len(view.ServingTasks))
	}
}

func TestRequirementStalenessIgnoresDismissedServesProjection(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, proposed, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-dismissed-stale", Title: "Dismissed intent"}, core.RequirementVersion{
		Content: "# Dismissed service must not create staleness.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Dismissed service is not authority."}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-dismissed-stale",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	blueprint := core.Task{ID: "blueprint-dismissed-stale", Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-blueprint-dismissed-stale", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, blueprint); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeRequirementServes(ctx, blueprint.ID, requirement.ID, core.RequirementServesPlanning, false); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: blueprint.ID, Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": requirement.ID})}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.DismissRequirementServes(ctx, blueprint.ID, requirement.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: blueprint.ID, Kind: "merge.confirmed", At: time.Now().UTC().Add(time.Minute), Payload: core.JSONPayload(map[string]any{
		"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": blueprint.Title,
	})}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Staleness.DeliveryAfterIntent || len(view.Staleness.Deliveries) != 0 {
		t.Fatalf("dismissed service created staleness: %+v", view.Staleness)
	}
}

func TestRequirementConfirmationRejectsStaleExpectedAndSupersededVersions(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-confirm-race", Title: "Confirm race"}, core.RequirementVersion{
		Content: "# First intent.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "First intent is explicit."}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-first",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: requirement.ID, Content: "# Second intent.",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Second intent is explicit."}},
		Origin:     core.RequirementOriginChat, OriginSessionID: "session-second",
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	confirm := func(version int, expected string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/requirements/%s/versions/%d/confirm", requirement.ID, version), nil)
		request.Header.Set("Authorization", "Bearer token")
		if expected != "" {
			request.Header.Set("If-Match", expected)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := confirm(1, `"1"`); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "requirement_current_version_mismatch") {
		t.Fatalf("stale initial confirm status=%d body=%s", response.Code, response.Body.String())
	}
	if response := confirm(1, `"0"`); response.Code != http.StatusOK {
		t.Fatalf("confirm v1 status=%d body=%s", response.Code, response.Body.String())
	}
	if response := confirm(2, `W/"0"`); response.Code != http.StatusConflict {
		t.Fatalf("stale v2 status=%d body=%s", response.Code, response.Body.String())
	}
	if response := confirm(2, `"1"`); response.Code != http.StatusOK {
		t.Fatalf("confirm v2 status=%d body=%s", response.Code, response.Body.String())
	}
	if response := confirm(1, ""); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "requirement_version_superseded") || !strings.Contains(response.Body.String(), `"current_version":2`) {
		t.Fatalf("superseded v1 status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestRequirementsHTTPDistinguishesMigratedSeedFromStaleConfirmableRevision(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	migrationCtx := store.WithActor(ctx, store.Actor{ID: "migration-050", Role: core.ActorSystem})
	seed, _, err := st.CreateRequirement(migrationCtx, core.Requirement{
		ID: "req-migrated", Title: "Migrated feature",
	}, core.RequirementVersion{
		Content: "Legacy feature prose.", Statements: []core.RequirementStatement{},
		Origin: core.RequirementOriginFeatureMigration,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(
		http.MethodGet, "/v1/requirements/"+seed.ID, nil,
	)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.MigratedSeed || view.ConfirmationEligible || view.Staleness.DeliveryAfterIntent ||
		len(view.PendingVersions) != 1 {
		t.Fatalf("migrated seed view=%+v", view)
	}
	assertDetailHasNoDocumentEvents(t, response.Body.Bytes())
	// The backfill annotation now reaches the History view through the
	// requirement events route.
	eventsResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(eventsResponse, authenticatedMemoryRead(server, httptest.NewRequest(
		http.MethodGet, "/v1/requirements/"+seed.ID+"/events", nil,
	)))
	var page store.DocumentEventPage
	if eventsResponse.Code != http.StatusOK || json.Unmarshal(eventsResponse.Body.Bytes(), &page) != nil || len(page.Events) != 2 {
		t.Fatalf("migrated seed events status=%d body=%s", eventsResponse.Code, eventsResponse.Body.String())
	}
	var backfilled bool
	for _, event := range page.Events {
		var payload map[string]any
		_ = json.Unmarshal(event.Payload, &payload)
		backfilled = backfilled || payload["backfilled"] == true
	}
	if !backfilled {
		t.Fatalf("migrated seed events lack backfilled annotation: %+v", page.Events)
	}
	if _, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: seed.ID,
		Content:       "# Deliberately revised intent.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The migrated behavior is now explicit.\n```",
		Statements:    []core.RequirementStatement{{ID: "REQ-1", Statement: "The migrated behavior is now explicit."}},
		Origin:        core.RequirementOriginChat, OriginSessionID: "session-deliberate-revision",
	}); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+seed.ID, nil)))
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.MigratedSeed || !view.ConfirmationEligible || len(view.PendingVersions) != 2 {
		t.Fatalf("revised seed view=%+v", view)
	}
}

func TestRequirementsHTTPSurfacesBlueprintSpecGateHandoffAndRemovesFeatureMutations(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirementSession, err := st.CreatePlanningSession(ctx, core.PlanningSession{
		ID: "session-requirement", Title: "Capture intent",
	})
	if err != nil {
		t.Fatal(err)
	}
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{
		ID: "req-planning", Title: "Planning",
	}, core.RequirementVersion{
		Content: "# Plan in Conveyor.",
		Statements: []core.RequirementStatement{{
			ID: "REQ-1", Statement: "Blueprints enter the ordinary specification gate.",
		}},
		Origin: core.RequirementOriginChat, OriginSessionID: requirementSession.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 1); err != nil {
		t.Fatal(err)
	}
	blueprintSession, err := st.CreatePlanningSession(ctx, core.PlanningSession{
		ID: "session-blueprint", Title: "Plan work", RequirementContextID: requirement.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	task := core.Task{
		ID: "blueprint-task", Workspace: "demo", Title: "Blueprint delivery",
		State: core.TaskAwaiting, NextStage: core.StageSpec, SpecApproval: true,
	}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: task.ID, Content: "# Blueprint\n\n## Acceptance Criteria\n\n- AC-1: ship it.",
	})
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := st.CreateArtifact(ctx, core.Artifact{
		Name: "planning.json", ContentType: "application/json",
		Role: core.ArtifactRoleGeneratedAudit, TaskID: task.ID,
	}, []byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeRequirementServes(ctx, task.ID, requirement.ID, core.RequirementServesPlanning, false); err != nil {
		t.Fatal(err)
	}
	if _, err = st.FinalizePlanningSession(ctx, store.PlanningFinalizeRequest{
		SessionID: blueprintSession.ID, TaskID: task.ID,
		TranscriptArtifactID: transcript.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmRequirementServes(ctx, task.ID, requirement.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{
		TaskID: task.ID, Kind: "merge.confirmed", At: time.Now().UTC().Add(time.Minute),
		Payload: core.JSONPayload(map[string]any{"title": "Blueprint delivery"}),
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
		"/v1/requirements/"+requirement.ID, nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var view requirementView
	if err = json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.ServingBlueprints) != 1 ||
		view.ServingBlueprints[0].Task.ID != task.ID ||
		view.ServingBlueprints[0].Spec == nil ||
		view.ServingBlueprints[0].Spec.Version != spec.Version ||
		view.ServingBlueprints[0].Spec.Approved || view.Staleness.DeliveryAfterIntent ||
		len(view.Staleness.Deliveries) != 1 || view.Staleness.Deliveries[0].Label != "Blueprint delivery" ||
		view.Staleness.Deliveries[0].NeedsAttention ||
		slices.Contains(view.Staleness.Deliveries[0].Reasons, "delivered through related work without serving this requirement") {
		t.Fatalf("blueprint handoff=%+v staleness=%+v", view.ServingBlueprints, view.Staleness)
	}

	for _, legacy := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/features", `{"name":"retired"}`},
		{http.MethodGet, "/v1/features", ""},
		{http.MethodGet, "/v1/features/retired", ""},
		{http.MethodPut, "/v1/tasks/" + task.ID + "/feature", `{"feature_id":"retired"}`},
	} {
		request := httptest.NewRequest(legacy.method, legacy.path, strings.NewReader(legacy.body))
		request.Header.Set("Authorization", "Bearer token")
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		if result.Code != http.StatusNotFound && result.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s status=%d body=%s", legacy.method, legacy.path, result.Code, result.Body.String())
		}
	}
	// The retired features entity has no MCP tool either (task 261007-9d50e0).
	for _, tool := range mcpTools() {
		if name, _ := tool["name"].(string); strings.Contains(name, "feature") {
			t.Fatalf("retired feature MCP tool %q is still registered", name)
		}
	}
}

// Exact malformed proposal attached to task 260910-fa029e (demo, 2026-09-09).

const historicalCLIAuthenticationV2 = "CLI authentication (proposed v2)\n" +
	"# CLI authentication\n" +
	"\n" +
	"A user who works from a terminal wants to log their machine into the factory once and then have every `conveyor` command, and every agent tool that talks to the factory, work without a token living in a shell profile. Automation that already passes a token through the environment should keep working unchanged.\n" +
	"\n" +
	"The CLI offers an explicit login that verifies a pasted personal access token against the server and stores it per server URL in a credential file only the owner can read. A status act reports who is logged in without revealing the token, and logout removes the stored entry, revoking the token on request. A token-print act emits the stored credential for command substitution, so agent and MCP configurations can reference it without a second copy.\n" +
	"\n" +
	"A user may also store a default workspace per server. Both the credential and the workspace resolve in the same order everywhere: an explicit flag first, then the environment, then the stored value. A connection act detects the agent tooling present on the machine and writes each tool's native MCP registration for the logged-in server, referencing the credential through the token-print bridge rather than inlining it.\n" +
	"\n" +
	"When verification fails at login, nothing is stored. When no credential resolves, a command reports that it is not logged in and names the login act.\n" +
	"\n" +
	"```conveyor:requirements\n" +
	"- id: REQ-1\n" +
	"  statement: The CLI shall authenticate through an explicit login act that verifies a pasted personal access token against the server and stores it per server URL in an owner-only credential file.\n" +
	"  user_story:\n" +
	"    as_a: user\n" +
	"    i_want: to log my machine into the factory once\n" +
	"    so_that: tokens stop living in my shell profile and every conveyor command just works\n" +
	"  acceptance_criteria:\n" +
	"    - id: AC-1.1\n" +
	"      statement: When a user logs in, the CLI shall verify the token against the server before storing it and shall report the authenticated identity on success.\n" +
	"    - id: AC-1.2\n" +
	"      statement: When verification fails, the CLI shall store nothing.\n" +
	"    - id: AC-1.3\n" +
	"      statement: When a token is stored, it shall be keyed by server URL in a file readable and writable only by its owner, and the CLI shall never write it to a shell profile.\n" +
	"    - id: AC-1.4\n" +
	"      statement: When a command needs a credential, it shall resolve an explicit flag first, then the environment, then the stored credential; an environment token shall be the credential only for its environment server, the normalized `CONVEYOR_ADDR` or `http://localhost:8080` when unset, and any other resolved server shall fall back to that server's stored credential, so that environment-based automation is unchanged.\n" +
	"- id: REQ-2\n" +
	"  statement: The CLI shall provide status, logout, and token-print acts over the stored credential.\n" +
	"  acceptance_criteria:\n" +
	"    - id: AC-2.1\n" +
	"      statement: When a user runs the status act, it shall report the stored identity and server without revealing the credential.\n" +
	"    - id: AC-2.2\n" +
	"      statement: When a user logs out, the CLI shall remove the stored entry for that server, and when the user requests it shall also revoke the token server-side through the token self-service surface.\n" +
	"    - id: AC-2.3\n" +
	"      statement: When a user runs the token-print act, it shall emit the stored credential for command substitution so agent and MCP configurations can consume it without a second copy.\n" +
	"    - id: AC-2.4\n" +
	"      statement: When a command resolves a credential or receives an authentication rejection, it shall report the credential source, and when it ignores an environment token for a mismatched server it shall say so with a redacted explanation that never exposes a credential value.\n" +
	"- id: REQ-3\n" +
	"  statement: The CLI shall store a default workspace per server and resolve workspace context identically across every command.\n" +
	"  acceptance_criteria:\n" +
	"    - id: AC-3.1\n" +
	"      statement: When a user runs the workspace configuration act, the CLI shall store the chosen default workspace keyed by server URL.\n" +
	"    - id: AC-3.2\n" +
	"      statement: When any command needs a workspace, it shall resolve an explicit flag first, then the environment, then the stored per-server default, then the singleton-workspace fallback.\n" +
	"- id: REQ-4\n" +
	"  statement: The CLI shall provide a connection act that writes each detected agent tool's native MCP registration for the logged-in server.\n" +
	"  acceptance_criteria:\n" +
	"    - id: AC-4.1\n" +
	"      statement: When a user runs the connection act, the CLI shall detect the agent tooling present on the machine and write each tool's registration in the shape that tool honors.\n" +
	"    - id: AC-4.2\n" +
	"      statement: When a registration is written, it shall reference the credential through the token-print bridge and shall never inline a token value.\n" +
	"    - id: AC-4.3\n" +
	"      statement: When the connection act runs again for the same server, it shall update only the entries it marked as its own, keyed per server, leaving other entries unchanged.\n" +
	"    - id: AC-4.4\n" +
	"      statement: When the user passes the tool-selection flag, the connection act shall write the registration for that one tool only.\n" +
	"```\n" +
	"REQ-1: The CLI shall authenticate through an explicit login act that verifies a pasted personal access token against the server and stores it per server URL in an owner-only credential file.\n" +
	"REQ-2: The CLI shall provide status, logout, and token-print acts over the stored credential.\n" +
	"REQ-3: The CLI shall store a default workspace per server and resolve workspace context identically across every command.\n" +
	"REQ-4: The CLI shall provide a connection act that writes each detected agent tool's native MCP registration for the logged-in server."

func TestRequirementOnlyProposalDismissalArchiveHTTP(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	id := "only-proposal"
	_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{Content: "# Proposal", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Preserve history."}}})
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
	base := "/v1/requirements/" + id
	response := call(http.MethodPost, base+"/versions/1/dismiss", `{"note":"No longer needed"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("dismiss=%d %s", response.Code, response.Body)
	}
	var body map[string]json.RawMessage
	if err = json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = json.Unmarshal(body["requirement"], &doc); err != nil {
		t.Fatal(err)
	}
	if doc["archived"] != true || doc["archive_reason"] != core.ArchiveReasonOnlyProposalDismissed || doc["archive_note"] != "No longer needed" {
		t.Fatalf("projection=%v", doc)
	}
	response = call(http.MethodGet, base, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"archive_reason":"only_proposal_dismissed"`) {
		t.Fatalf("get=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/requirements", "")
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), id) {
		t.Fatalf("live list=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/requirements?include_archived=true", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) {
		t.Fatalf("archive list=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodPost, base+"/restore", "")
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "no confirmed version to restore to") {
		t.Fatalf("restore=%d %s", response.Code, response.Body)
	}
	// A new proposal reopens the dismissed draft, by the version route and by
	// the create route.
	response = call(http.MethodPost, base+"/versions", `{"content":"# Second try\n\n`+"`"+``+"`"+``+"`"+`conveyor:requirements\n- id: REQ-1\n  statement: The system tries again.\n`+"`"+``+"`"+``+"`"+`"}`)
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), `"version":2`) {
		t.Fatalf("propose again=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/requirements", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) {
		t.Fatalf("live list after the reopening=%d %s", response.Code, response.Body)
	}
	if response = call(http.MethodPost, base+"/versions/2/dismiss", ""); response.Code != http.StatusOK {
		t.Fatalf("dismiss again=%d %s", response.Code, response.Body)
	}
	response = call(http.MethodPost, "/v1/requirements", `{"id":"`+id+`","title":"Second try","content":"# Second try\n\n`+"`"+``+"`"+``+"`"+`conveyor:requirements\n- id: REQ-1\n  statement: The system tries again.\n`+"`"+``+"`"+``+"`"+`"}`)
	var created map[string]map[string]any
	if err = json.Unmarshal(response.Body.Bytes(), &created); response.Code != http.StatusCreated || err != nil {
		t.Fatalf("create again=%d %s err=%v", response.Code, response.Body, err)
	}
	if document := created["requirement"]; document["id"] != id || document["archived"] != false || document["title"] != "Second try" || document["archive_reason"] != nil || created["version"]["version"] != float64(3) {
		t.Fatalf("created=%v", created)
	}
}

// sizeWarningsByVersion reads the pending versions of a detail response and
// returns each version's size_warnings. A version without the key maps to nil,
// and a key that is present but null or empty fails the test.
func sizeWarningsByVersion(t *testing.T, body []byte) map[int][]string {
	t.Helper()
	var detail struct {
		PendingVersions []map[string]json.RawMessage `json:"pending_versions"`
	}
	if err := json.Unmarshal(body, &detail); err != nil || detail.PendingVersions == nil {
		t.Fatalf("decode pending versions err=%v body=%s", err, body)
	}
	byVersion := map[int][]string{}
	for _, raw := range detail.PendingVersions {
		var version int
		if err := json.Unmarshal(raw["version"], &version); err != nil {
			t.Fatalf("decode pending version err=%v body=%s", err, body)
		}
		byVersion[version] = nil
		if warnings, ok := raw["size_warnings"]; ok {
			var sentences []string
			if err := json.Unmarshal(warnings, &sentences); err != nil || len(sentences) == 0 {
				t.Fatalf("version %d size_warnings=%s err=%v", version, warnings, err)
			}
			byVersion[version] = sentences
		}
	}
	return byVersion
}

// A sentence of 40 words, which passes the 35-word sentence guideline.
var sizeWarningsLongSentence = strings.TrimSpace(strings.Repeat("word ", 39)) + " end."

// The requirement detail read carries the shared size measure's sentences on
// each pending version that passes a limit, and on nothing else
// (req-short-documents REQ-3; DEC-188).
func TestRequirementDetailSizeWarnings(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	oversized := func() []core.RequirementStatement {
		statements := []core.RequirementStatement{{ID: "REQ-1", Statement: sizeWarningsLongSentence}}
		for index := 2; index <= 8; index++ {
			statements = append(statements, core.RequirementStatement{ID: fmt.Sprintf("REQ-%d", index), Statement: "Records stay intact."})
		}
		return statements
	}
	short := []core.RequirementStatement{{ID: "REQ-1", Statement: "Records stay intact."}}
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-size", Title: "Sizes"}, core.RequirementVersion{
		Content: "# Sizes", Origin: core.RequirementOriginOperator, Statements: oversized(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, statements := range [][]core.RequirementStatement{oversized(), short, oversized()} {
		if _, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{
			RequirementID: requirement.ID, Content: "# Sizes", Origin: core.RequirementOriginOperator, Statements: statements,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Version 4 passes the limits too, and its dismissal leaves no note.
	if _, _, err = st.DismissRequirementVersion(ctx, requirement.ID, 4); err != nil {
		t.Fatal(err)
	}
	want := core.DocumentSizeWarnings(core.SizeKindRequirement, core.SizeContent{Markdown: "# Sizes", Statements: oversized()})
	if !reflect.DeepEqual(want, []string{
		"This requirement has 8 statements (guideline: 7). Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria.",
		"1 sentence has over 35 words (longest: 40). Split run-on sentences for clarity rather than compressing into shorthand.",
	}) {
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

	detail := read("/v1/requirements/req-size")
	if got := sizeWarningsByVersion(t, detail); !reflect.DeepEqual(got, map[int][]string{2: want, 3: nil}) {
		t.Fatalf("pending size warnings=%q body=%s", got, detail)
	}
	// The oversized confirmed version 1 and the dismissed version 4 carry none.
	if count := bytes.Count(detail, []byte(`"size_warnings"`)); count != 1 {
		t.Fatalf("size_warnings keys=%d want 1 body=%s", count, detail)
	}
	for _, path := range []string{"/v1/requirements", "/v1/requirements/req-size/versions", "/v1/requirements/req-size/events"} {
		if body := read(path); bytes.Contains(body, []byte("size_warnings")) {
			t.Fatalf("GET %s carries size_warnings: %s", path, body)
		}
	}

	// Confirming version 3 supersedes version 2, so no version carries a note.
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 3); err != nil {
		t.Fatal(err)
	}
	detail = read("/v1/requirements/req-size")
	if got := sizeWarningsByVersion(t, detail); len(got) != 0 || bytes.Contains(detail, []byte("size_warnings")) {
		t.Fatalf("after confirmation pending=%q body=%s", got, detail)
	}
}

// corpusArrayPageRoute is one plain-array list route. serve builds a fresh
// server whose list read returns three rows in an order that no sort gives, no
// rows when nilRows is set, or failure. calls states the store reads so far,
// each with its argument. defaultPage marks a document list, which has a
// default page and reads it from the store, so its last read also states the
// page. A token list has neither.
type corpusArrayPageRoute struct {
	name        string
	path        string
	rows        []string // each row's JSON, in store order
	nilBody     string   // the unpaged answer to a nil list
	readCalls   []string // the store reads of one admitted request
	defaultPage bool
	serve       func(nilRows bool, failure error) (server *Server, calls func() []string)
}

// reads states the store reads of one admitted request for a page.
func (route corpusArrayPageRoute) reads(limit, offset string) []string {
	if !route.defaultPage {
		return route.readCalls
	}
	calls := slices.Clone(route.readCalls)
	calls[len(calls)-1] += " " + limit + " " + offset
	return calls
}

// corpusFixturePage serves a fixture's rows as a paged store read does.
func corpusFixturePage[T any](rows []T, page store.PageQuery, failure error) ([]T, int, error) {
	if failure != nil {
		return nil, 0, failure
	}
	start := min(page.Offset, len(rows))
	return rows[start:min(start+page.Limit, len(rows))], len(rows), nil
}

func corpusPageCall(name string, argument any, page store.PageQuery) string {
	return fmt.Sprintf("%s %v %d %d", name, argument, page.Limit, page.Offset)
}

type corpusArrayPageAnswer struct {
	status int
	body   string
	paging []string // X-Conveyor-Total, -Limit and -Offset, or nil for none
	calls  []string
}

func corpusPageRows[T any](t *testing.T, rows []T) []string {
	t.Helper()
	encoded := make([]string, len(rows))
	for i, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		encoded[i] = string(raw)
	}
	return encoded
}

func corpusPageBody(rows ...string) string { return "[" + strings.Join(rows, ",") + "]\n" }

func corpusPageGet(server *Server, path, query, bearer string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, withQuery(path, query), nil)
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

// requireCorpusPageAnswer compares the status, the complete body, the paging
// headers or their absence, and then the store reads.
func requireCorpusPageAnswer(t *testing.T, label string, response *httptest.ResponseRecorder, calls []string, want corpusArrayPageAnswer) {
	t.Helper()
	if response.Code != want.status {
		t.Fatalf("%s: status = %d, want %d: body %q", label, response.Code, want.status, response.Body.String())
	}
	if got := response.Body.String(); got != want.body {
		t.Fatalf("%s: body = %q, want %q", label, got, want.body)
	}
	header := response.Result().Header
	for i, name := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
		var wantValues []string
		if want.paging != nil {
			wantValues = []string{want.paging[i]}
		}
		if got := header.Values(name); !slices.Equal(got, wantValues) {
			t.Fatalf("%s: %s = %q, want %q", label, name, got, wantValues)
		}
	}
	if !slices.Equal(calls, want.calls) {
		t.Fatalf("%s: store reads = %q, want %q", label, calls, want.calls)
	}
}

// requireCorpusSecondRow is the admitted control beside each refused or empty
// answer: the same route on a fresh fixture serves its second row.
func requireCorpusSecondRow(t *testing.T, route corpusArrayPageRoute, bearer string) {
	t.Helper()
	server, calls := route.serve(false, nil)
	response := corpusPageGet(server, route.path, "limit=1&offset=1", bearer)
	requireCorpusPageAnswer(t, "control limit=1&offset=1", response, calls(), corpusArrayPageAnswer{
		status: http.StatusOK, body: corpusPageBody(route.rows[1]), paging: []string{"3", "1", "1"}, calls: route.reads("1", "1"),
	})
}

// requireCorpusArrayPages walks the shared page parameters over one route
// (DEC-197 rules 4 and 5).
func requireCorpusArrayPages(t *testing.T, route corpusArrayPageRoute, bearer string) {
	t.Helper()
	const limitRange, offsetRange = "limit must be between 1 and 200\n", "offset must be between 0 and 2147483647\n"
	refused := func(body string) corpusArrayPageAnswer {
		return corpusArrayPageAnswer{status: http.StatusBadRequest, body: body}
	}
	served := func(body string, paging ...string) corpusArrayPageAnswer {
		if paging == nil {
			return corpusArrayPageAnswer{status: http.StatusOK, body: body, calls: route.readCalls}
		}
		return corpusArrayPageAnswer{status: http.StatusOK, body: body, paging: paging, calls: route.reads(paging[1], paging[2])}
	}
	noPage, nilList := served(corpusPageBody(route.rows...)), served(route.nilBody)
	if route.defaultPage {
		noPage, nilList = served(corpusPageBody(route.rows...), "3", "100", "0"), served(corpusPageBody(), "0", "100", "0")
	}
	for _, row := range []struct {
		name    string
		query   string
		nilRows bool
		want    corpusArrayPageAnswer
	}{
		{name: "no page", want: noPage},
		{name: "second row", query: "limit=1&offset=1", want: served(corpusPageBody(route.rows[1]), "3", "1", "1")},
		{name: "short last page", query: "limit=200&offset=1", want: served(corpusPageBody(route.rows[1:]...), "3", "200", "1")},
		{name: "past the end", query: "limit=1&offset=2147483647", want: served(corpusPageBody(), "3", "1", "2147483647")},
		{name: "nil list", nilRows: true, want: nilList},
		{name: "nil list paged", query: "limit=1", nilRows: true, want: served(corpusPageBody(), "0", "1", "0")},
		{name: "limit=0", query: "limit=0", want: refused(limitRange)},
		{name: "limit=201", query: "limit=201", want: refused(limitRange)},
		{name: "offset=-1 alone", query: "offset=-1", want: refused("offset requires limit\n")},
		{name: "offset=-1 with limit", query: "limit=1&offset=-1", want: refused(offsetRange)},
		{name: "offset without limit", query: "offset=1", want: refused("offset requires limit\n")},
		{name: "repeated limit", query: "limit=1&limit=2", want: refused("limit must be supplied once\n")},
	} {
		t.Run(row.name, func(t *testing.T) {
			server, calls := route.serve(row.nilRows, nil)
			response := corpusPageGet(server, route.path, row.query, bearer)
			requireCorpusPageAnswer(t, row.name, response, calls(), row.want)
			requireCorpusSecondRow(t, route, bearer)
		})
	}
	t.Run("credential before page", func(t *testing.T) {
		server, calls := route.serve(false, nil)
		requireCorpusPageAnswer(t, "admitted limit=0", corpusPageGet(server, route.path, "limit=0", bearer), calls(), refused(limitRange))
		server, calls = route.serve(false, nil)
		requireCorpusPageAnswer(t, "no credential limit=0", corpusPageGet(server, route.path, "limit=0", ""), calls(), corpusArrayPageAnswer{status: http.StatusUnauthorized, body: "unauthorized\n"})
		requireCorpusSecondRow(t, route, bearer)
	})
	t.Run("failed list", func(t *testing.T) {
		captureStandardLog(t)
		server, calls := route.serve(false, errors.New("list read failed"))
		response := corpusPageGet(server, route.path, "limit=1&offset=1", bearer)
		if response.Code < http.StatusBadRequest || strings.Contains(response.Body.String(), route.rows[1]) {
			t.Fatalf("failed list: status = %d, body %q, want an error with no row", response.Code, response.Body.String())
		}
		failed := corpusArrayPageAnswer{status: response.Code, body: response.Body.String(), calls: route.reads("1", "1")}
		if route.defaultPage {
			failed.status, failed.body = http.StatusInternalServerError, "internal server error\n"
		}
		requireCorpusPageAnswer(t, "failed list", response, calls(), failed)
		requireCorpusSecondRow(t, route, bearer)
	})
}

// corpusRequirementPageStore records the requirement list read and the two
// reads of the version list. Another ID reaches the memory store, so a missing
// document gets its answer.
type corpusRequirementPageStore struct {
	store.Store
	requirements []core.Requirement
	versions     []core.RequirementVersion
	err          error
	calls        []string
}

func (st *corpusRequirementPageStore) ListRequirementPage(_ context.Context, includeArchived bool, page store.PageQuery) ([]core.Requirement, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListRequirementPage", includeArchived, page))
	return corpusFixturePage(st.requirements, page, st.err)
}

const corpusPageRequirement = "req-array-pages"

func (st *corpusRequirementPageStore) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	st.calls = append(st.calls, "GetRequirement "+id)
	if id != corpusPageRequirement {
		return st.Store.GetRequirement(ctx, id)
	}
	return core.Requirement{ID: id}, nil
}

func (st *corpusRequirementPageStore) ListRequirementVersionPage(ctx context.Context, id string, page store.PageQuery) ([]core.RequirementVersion, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListRequirementVersionPage", id, page))
	if id != corpusPageRequirement {
		return st.Store.ListRequirementVersionPage(ctx, id, page)
	}
	return corpusFixturePage(st.versions, page, st.err)
}

func TestRequirementVersionArrayPages(t *testing.T) {
	versions := []core.RequirementVersion{
		{RequirementID: corpusPageRequirement, Version: 2, Content: "second"},
		{RequirementID: corpusPageRequirement, Version: 3, Content: "third"},
		{RequirementID: corpusPageRequirement, Version: 1, Content: "first"},
	}
	requirements := []core.Requirement{{ID: "req-b", Title: "Second"}, {ID: "req-c", Title: "Third"}, {ID: "req-a", Title: "First"}}
	summaries := make([]requirementSummary, len(requirements))
	for i, requirement := range requirements {
		summaries[i] = requirementSummary{Requirement: requirement, ServingTasks: []requirementTaskSummary{},
			Staleness: requirementStaleness{Deliveries: []requirementDelivery{}, ActiveDrift: []monitor.Drift{}}}
	}
	serve := func(nilRows bool, failure error) (*Server, func() []string) {
		st := &corpusRequirementPageStore{Store: store.NewMemory(), requirements: requirements, versions: versions, err: failure}
		if nilRows || failure != nil {
			st.requirements, st.versions = nil, nil
		}
		server := NewServer(st)
		server.Workspace, server.BearerToken = "demo", "token"
		return server, func() []string { return st.calls }
	}
	t.Run("requirements", func(t *testing.T) {
		requireCorpusArrayPages(t, corpusArrayPageRoute{
			name: "requirements", path: "/v1/requirements", rows: corpusPageRows(t, summaries),
			readCalls: []string{"ListRequirementPage false"}, defaultPage: true, serve: serve,
		}, "token")
	})
	for _, route := range []corpusArrayPageRoute{{
		name:        "requirement versions",
		path:        "/v1/requirements/" + corpusPageRequirement + "/versions",
		rows:        corpusPageRows(t, versions),
		readCalls:   []string{"GetRequirement " + corpusPageRequirement, "ListRequirementVersionPage " + corpusPageRequirement},
		defaultPage: true,
		serve:       serve,
	}} {
		t.Run(route.name, func(t *testing.T) {
			requireCorpusArrayPages(t, route, "token")
			t.Run("missing document", func(t *testing.T) {
				const missing = "/v1/requirements/req-absent/versions"
				server, calls := serve(false, nil)
				requireCorpusPageAnswer(t, "missing limit=0", corpusPageGet(server, missing, "limit=0", "token"), calls(), corpusArrayPageAnswer{status: http.StatusBadRequest, body: "limit must be between 1 and 200\n"})
				server, calls = serve(false, nil)
				requireCorpusPageAnswer(t, "missing", corpusPageGet(server, missing, "", "token"), calls(), corpusArrayPageAnswer{status: http.StatusNotFound, body: "resource not found: requirement req-absent\n", calls: []string{"GetRequirement req-absent"}})
				requireCorpusSecondRow(t, route, "token")
			})
		})
	}
}

// corpusWindowRoute is one document list with 101 rows, one more than the
// default page, on the memory store.
type corpusWindowRoute struct {
	name string
	path string
	// reads names the handler's own store reads before any joined read.
	reads []string
	// seed writes the 101 rows and returns their keys in the served order.
	seed func(t *testing.T, ctx context.Context, st store.Store) []string
	key  func(t *testing.T, row json.RawMessage) string
	// missing is the same route for an absent document, and missingAnswer is
	// what it answers. A list with no parent has neither.
	missing       string
	missingAnswer corpusArrayPageAnswer
}

const corpusWindowRowCount = 101

// corpusWindowRowKey reads one reader key out of a served row, such as
// "requirement.id" or "requirement_id version".
func corpusWindowRowKey(fields ...string) func(*testing.T, json.RawMessage) string {
	return func(t *testing.T, row json.RawMessage) string {
		t.Helper()
		parts := make([]string, len(fields))
		for i, field := range fields {
			value := row
			for _, name := range strings.Split(field, ".") {
				var object map[string]json.RawMessage
				if err := json.Unmarshal(value, &object); err != nil || object[name] == nil {
					t.Fatalf("row %s has no %s: %v", row, field, err)
				}
				value = object[name]
			}
			parts[i] = strings.Trim(string(value), `"`)
		}
		return strings.Join(parts, " v")
	}
}

// requireCorpusWindow proves the default page of one document list: the first
// 100 rows with the count of all 101, the whole list at the page limit, the
// second page, and an empty array past the end. A refused request reads
// nothing (DEC-197 rules 4 and 5).
func requireCorpusWindow(t *testing.T, route corpusWindowRoute) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "corpus-window-operator", Role: core.ActorHuman}), "demo")
	st := newTaskDetailCountingStore(store.NewMemory())
	keys := route.seed(t, ctx, st)
	if len(keys) != corpusWindowRowCount {
		t.Fatalf("fixture holds %d rows, want %d", len(keys), corpusWindowRowCount)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	// known holds the complete row of each position that an earlier page served.
	known := map[int]json.RawMessage{}
	for _, page := range []struct {
		name, query string
		start, end  int
		paging      []string
	}{
		{"default page", "", 0, 100, []string{"101", "100", "0"}},
		{"whole list", "limit=200", 0, 101, []string{"101", "200", "0"}},
		{"second page", "limit=100&offset=100", 100, 101, []string{"101", "100", "100"}},
		{"past the end", "limit=100&offset=101", 101, 101, []string{"101", "100", "101"}},
	} {
		st.reset()
		response := corpusPageGet(server, route.path, page.query, "token")
		calls := st.reset()
		var rows []json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &rows); response.Code != http.StatusOK || err != nil || rows == nil {
			t.Fatalf("%s: status %d, body %.200q, err %v", page.name, response.Code, response.Body.String(), err)
		}
		served := make([]string, len(rows))
		for i, row := range rows {
			served[i] = route.key(t, row)
		}
		if !slices.Equal(served, keys[page.start:page.end]) {
			t.Fatalf("%s: %d rows %v, want %d rows %v", page.name, len(served), served, page.end-page.start, keys[page.start:page.end])
		}
		for i, row := range rows {
			if earlier, ok := known[page.start+i]; ok && !bytes.Equal(row, earlier) {
				t.Fatalf("%s: row %s = %s, want %s", page.name, served[i], row, earlier)
			}
			known[page.start+i] = row
		}
		for i, name := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
			if got := response.Result().Header.Values(name); !slices.Equal(got, page.paging[i:i+1]) {
				t.Fatalf("%s: %s = %q, want %q", page.name, name, got, page.paging[i])
			}
		}
		for _, name := range route.reads {
			if calls[name] != 1 {
				t.Fatalf("%s: store reads %v, want %s once", page.name, calls, name)
			}
		}
	}

	// The same recorder saw the reads of each admitted page above.
	refuse := func(name, path, query, bearer string, want corpusArrayPageAnswer) {
		t.Helper()
		st.reset()
		response := corpusPageGet(server, path, query, bearer)
		requireCorpusPageAnswer(t, name, response, nil, want)
		if calls := st.reset(); want.status != http.StatusNotFound && len(calls) != 0 {
			t.Fatalf("%s: store reads %v, want none", name, calls)
		}
	}
	limitRange := corpusArrayPageAnswer{status: http.StatusBadRequest, body: "limit must be between 1 and 200\n"}
	refuse("no credential", route.path, "limit=0", "", corpusArrayPageAnswer{status: http.StatusUnauthorized, body: "unauthorized\n"})
	refuse("limit=0", route.path, "limit=0", "token", limitRange)
	refuse("limit=201", route.path, "limit=201", "token", limitRange)
	refuse("offset alone", route.path, "offset=1", "token", corpusArrayPageAnswer{status: http.StatusBadRequest, body: "offset requires limit\n"})
	if route.missing != "" {
		refuse("missing document, limit=0", route.missing, "limit=0", "token", limitRange)
		response := corpusPageGet(server, route.missing, "", "token")
		requireCorpusPageAnswer(t, "missing document", response, nil, route.missingAnswer)
	}
}

// corpusWindowKeys numbers the 101 rows of a fixture as format does.
func corpusWindowKeys(format string) []string {
	keys := make([]string, corpusWindowRowCount)
	for i := range keys {
		keys[i] = fmt.Sprintf(format, i+1)
	}
	return keys
}

func TestCorpusWindowRequirements(t *testing.T) {
	version := func(n int) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: "req-window", Content: fmt.Sprintf("# Window\n\nVersion %d.", n), Origin: core.RequirementOriginOperator,
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The list has a default page."}}}
	}
	for _, route := range []corpusWindowRoute{
		{
			name: "requirements", path: "/v1/requirements", reads: []string{"ListRequirementPage"}, key: corpusWindowRowKey("requirement.id"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				keys := corpusWindowKeys("req-window-%03d")
				// The last row is written first, so the write order is not the
				// served order.
				for _, id := range slices.Backward(keys) {
					if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, version(1)); err != nil {
						t.Fatal(err)
					}
				}
				return keys
			},
		},
		{
			name: "requirement versions", path: "/v1/requirements/req-window/versions", reads: []string{"GetRequirement", "ListRequirementVersionPage"},
			key: corpusWindowRowKey("requirement_id", "version"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-window", Title: "Window"}, version(1)); err != nil {
					t.Fatal(err)
				}
				for n := 2; n <= corpusWindowRowCount; n++ {
					if _, err := st.ProposeRequirementVersion(ctx, version(n)); err != nil {
						t.Fatal(err)
					}
				}
				return corpusWindowKeys("req-window v%d")
			},
			missing:       "/v1/requirements/req-absent/versions",
			missingAnswer: corpusArrayPageAnswer{status: http.StatusNotFound, body: "resource not found: requirement req-absent\n"},
		},
	} {
		t.Run(route.name, func(t *testing.T) { requireCorpusWindow(t, route) })
	}
}

// corpusWindowDriftSpy records the drift reads of the requirement views in the
// log that requirementsScopedStore writes its delivery reads to, so a test sees
// that the drift read follows them.
type corpusWindowDriftSpy struct {
	monitor.Store
	log *[]string
}

func (s corpusWindowDriftSpy) ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]monitor.Drift, error) {
	*s.log = append(*s.log, fmt.Sprintf("drift requirements=%v tasks=%v", requirementIDs, taskIDs))
	return s.Store.ListRequirementPageDrift(ctx, requirementIDs, taskIDs)
}

func (s corpusWindowDriftSpy) ListUnresolvedDrift(ctx context.Context) ([]monitor.Drift, error) {
	*s.log = append(*s.log, "whole workspace drift")
	return s.Store.ListUnresolvedDrift(ctx)
}

// TestCorpusWindowReachableDrift proves that the requirement list and every
// single-requirement caller read the drift of their own requirements and of
// the tasks reachable from them, after the reachable set is complete
// (component-http-api; component-monitor-drift).
func TestCorpusWindowReachableDrift(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "corpus-window-operator", Role: core.ActorHuman}), "demo")
	base := store.NewMemory()
	mergeAt := time.Now().UTC().Add(time.Minute)
	task := func(task core.Task, events ...core.Event) {
		t.Helper()
		task.Workspace, task.Title, task.Repo, task.CreatedAt = "demo", task.ID, "conveyor", mergeAt
		if err := base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			event.TaskID = task.ID
			if err := base.AppendEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The titles order the list: linked, quiet, off, retired.
	for i, id := range []string{"req-linked", "req-quiet", "req-off", "req-retired"} {
		_, version, err := base.CreateRequirement(ctx, core.Requirement{ID: id, Title: fmt.Sprintf("%d %s", i, id)}, core.RequirementVersion{
			Content: fmt.Sprintf("# %d %s", i, id), Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Drift stays on its page."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = base.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	serves := func(requirementID string) core.Event {
		return core.Event{Kind: "requirement.serves_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": requirementID})}
	}
	// A blueprint serves the first requirement and the archived one, and its
	// two child tasks are reachable from both only through the walk.
	task(core.Task{ID: "drift-blueprint", State: core.TaskRunning}, serves("req-linked"), serves("req-retired"),
		core.Event{Kind: "spec.version_created", Payload: core.JSONPayload(map[string]any{"version": 1})})
	for _, id := range []string{"drift-child", "drift-cousin"} {
		task(core.Task{ID: id, ParentTaskID: "drift-blueprint", OriginSpecVersion: 1, State: core.TaskMerged},
			core.Event{Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{"repository": "kidus/conveyor", "base_sha": "base", "head_sha": "head", "task_title": id})})
	}
	if err := base.ArchiveRequirement(ctx, "req-retired", "corpus-window-operator", nil); err != nil {
		t.Fatal(err)
	}
	monitors := base.(monitor.Store)
	for _, drift := range []monitor.Drift{
		{ID: "names-both", RequirementID: "req-linked", TaskID: "drift-child"},
		{ID: "names-child", TaskID: "drift-child"},
		{ID: "names-off-page", RequirementID: "req-off", TaskID: "elsewhere"},
		{ID: "names-requirement", RequirementID: "req-linked", TaskID: "elsewhere"},
		{ID: "names-resolved", RequirementID: "req-linked", TaskID: "drift-child"},
		{ID: "names-retired", RequirementID: "req-retired", TaskID: "elsewhere"},
	} {
		// Every record has the same time, so the ID orders them.
		drift.WorkspaceID, drift.Repository, drift.Kind, drift.DetectedAt = "demo", "conveyor", monitor.DirectPush, mergeAt
		if _, _, err := monitors.RecordDrift(ctx, drift); err != nil {
			t.Fatal(err)
		}
	}

	var log []string
	server := NewServer(&requirementsScopedStore{Store: base, readLog: &log})
	server.Workspace, server.BearerToken = "demo", "token"
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Investigate stale delivery", nil }
	server.Monitor = &monitor.Service{Store: corpusWindowDriftSpy{Store: monitors, log: &log}, WorkspaceID: "demo", Enabled: true}
	send := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		log = nil
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	requireReads := func(name string, want ...string) {
		t.Helper()
		if !slices.Equal(log, want) {
			t.Fatalf("%s: reads %q, want %q", name, log, want)
		}
	}
	driftIDs := func(staleness requirementStaleness) []string {
		ids := make([]string, len(staleness.ActiveDrift))
		for i, drift := range staleness.ActiveDrift {
			ids[i] = drift.ID
		}
		return ids
	}
	list := func(name, query string, want map[string][]string) {
		t.Helper()
		response := send(http.MethodGet, "/v1/requirements?"+query)
		var rows []requirementSummary
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rows) != nil || len(rows) != len(want) {
			t.Fatalf("%s: status %d body %s", name, response.Code, response.Body.String())
		}
		for _, row := range rows {
			if got, wanted := driftIDs(row.Staleness), want[row.Requirement.ID]; wanted == nil || !slices.Equal(got, wanted) {
				t.Fatalf("%s: %s drift %v, want %v", name, row.Requirement.ID, got, wanted)
			}
		}
	}
	const linkedDrift = "drift requirements=[req-linked] tasks=[drift-blueprint drift-child drift-cousin]"

	list("before the resolution", "limit=1", map[string][]string{"req-linked": {"names-both", "names-child", "names-requirement", "names-resolved"}})
	if _, err := monitors.ResolveDrift(ctx, "names-resolved", "change_reverted", ""); err != nil {
		t.Fatal(err)
	}
	open := []string{"names-both", "names-child", "names-requirement"}
	list("first page", "limit=1", map[string][]string{"req-linked": open})
	requireReads("first page", "deliveries req-linked", linkedDrift)
	// A requirement with no reachable task selects no drift by task.
	list("no reachable task", "limit=1&offset=1", map[string][]string{"req-quiet": {}})
	requireReads("no reachable task", "deliveries req-quiet", "drift requirements=[req-quiet] tasks=[]")
	list("other page", "limit=1&offset=2", map[string][]string{"req-off": {"names-off-page"}})
	requireReads("other page", "deliveries req-off", "drift requirements=[req-off] tasks=[]")
	// The archived requirement shares the live task and shows no drift.
	list("with the archived requirement", "include_archived=true", map[string][]string{"req-linked": open, "req-quiet": {}, "req-off": {"names-off-page"}, "req-retired": {}})
	requireReads("with the archived requirement", "deliveries req-linked req-quiet req-off req-retired", "drift requirements=[req-linked req-off req-quiet] tasks=[drift-blueprint drift-child drift-cousin]")
	list("archived requirement alone", "include_archived=true&limit=1&offset=3", map[string][]string{"req-retired": {}})
	requireReads("archived requirement alone", "deliveries req-retired", "drift requirements=[] tasks=[]")

	detail := send(http.MethodGet, "/v1/requirements/req-linked")
	requireReads("detail", "delivery req-linked", linkedDrift)
	var view requirementView
	if err := json.Unmarshal(detail.Body.Bytes(), &view); detail.Code != http.StatusOK || err != nil || !slices.Equal(driftIDs(view.Staleness), open) || len(view.Staleness.Deliveries) != 2 {
		t.Fatalf("detail status %d staleness %+v, err %v", detail.Code, view.Staleness, err)
	}
	// The older delivery is acknowledged first, which leaves the newer signal
	// open for its follow-up task.
	for _, step := range []struct {
		act      string
		delivery int
	}{{"acknowledge", 1}, {"follow-up", 0}} {
		response := send(http.MethodPost, "/v1/requirements/req-linked/staleness/"+view.Staleness.Deliveries[step.delivery].SignalID+"/"+step.act)
		if response.Code != http.StatusCreated {
			t.Fatalf("%s status %d body %s", step.act, response.Code, response.Body.String())
		}
		requireReads(step.act, "delivery req-linked", linkedDrift)
	}

	// The scope resolves before the drift read, and its failure ends the read.
	captureStandardLog(t)
	server.Monitor.ResolveScope = func(context.Context) (string, bool, map[string]struct{}, error) {
		return "", false, nil, errors.New("private scope cause")
	}
	response := send(http.MethodGet, "/v1/requirements?limit=1&offset=2")
	requireCorpusPageAnswer(t, "failed scope", response, nil, corpusArrayPageAnswer{status: http.StatusInternalServerError, body: "internal server error\n"})
	requireReads("failed scope", "deliveries req-off")
	server.Monitor.ResolveScope = func(context.Context) (string, bool, map[string]struct{}, error) {
		return "demo", true, nil, nil
	}
	list("resolved scope", "limit=1&offset=2", map[string][]string{"req-off": {"names-off-page"}})
	requireReads("resolved scope", "deliveries req-off", "drift requirements=[req-off] tasks=[]")
}
