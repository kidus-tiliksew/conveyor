package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// referenceFormRequest builds one multipart reference document write with any
// extra form fields, each field possibly repeated.
func referenceFormRequest(t *testing.T, path, token string, fields [][2]string, filename string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	header.Set("Content-Type", "text/markdown")
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path+"?workspace_id="+governanceWorkspace, &body)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

// referenceState is what a refused publication must leave unchanged.
type referenceState struct {
	documents int
	versions  map[string]int
	events    map[string]int
}

func (f *governanceAuthFixture) referenceState() referenceState {
	f.t.Helper()
	documents, err := f.store.ListReferenceDocuments(f.ctx, true)
	if err != nil {
		f.t.Fatal(err)
	}
	state := referenceState{documents: len(documents), versions: map[string]int{}, events: map[string]int{}}
	for _, document := range documents {
		versions, listErr := f.store.ListReferenceDocumentVersions(f.ctx, document.ID)
		if listErr != nil {
			f.t.Fatal(listErr)
		}
		events, listErr := f.store.ListReferenceDocumentEvents(f.ctx, document.ID)
		if listErr != nil {
			f.t.Fatal(listErr)
		}
		state.versions[document.ID], state.events[document.ID] = len(versions), len(events)
	}
	return state
}

func (f *governanceAuthFixture) seedReference(name string) core.ReferenceDocument {
	f.t.Helper()
	document, _, err := f.store.CreateReferenceDocument(f.ctx, core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: name}, core.ReferenceDocumentVersion{Filename: "seed.md", ContentType: "text/markdown", Content: "# Seed"})
	if err != nil {
		f.t.Fatal(err)
	}
	return document
}

// referenceClaimOrder is a queued order at stage whose task turns the verify
// stage on, so a verify order can be claimed too.
func (f *governanceAuthFixture) referenceClaimOrder(name string, stage core.Stage) string {
	f.t.Helper()
	taskID, orderID := "gov-task-"+name, "gov-order-"+name
	task := core.Task{ID: taskID, Workspace: governanceWorkspace, Repo: "conveyor", State: core.TaskRunning, NextStage: stage, CreatedAt: time.Now()}
	task.SetupContract.VerifyStage = true
	task.ReviewedHeadSHA = strings.Repeat("b", 40)
	if err := f.store.CreateTask(f.ctx, task); err != nil {
		f.t.Fatal(err)
	}
	plan, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: taskID, Content: "approved plan"})
	if err != nil {
		f.t.Fatal(err)
	}
	if err = f.store.ApproveSpecVersion(f.ctx, taskID, plan.Version); err != nil {
		f.t.Fatal(err)
	}
	if err = f.store.CreateJob(f.ctx, core.Job{ID: orderID, TaskID: taskID, Stage: stage, State: core.JobPending}); err != nil {
		f.t.Fatal(err)
	}
	if err = storetest.For(f.store).CreateWorkOrder(f.ctx, core.WorkOrder{ID: orderID, TaskID: taskID, JobID: orderID, Stage: stage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA}); err != nil {
		f.t.Fatal(err)
	}
	return orderID
}

func putReferenceArgs(target map[string]any, content string) map[string]any {
	args := map[string]any{"workspace_id": governanceWorkspace, "filename": "guide.md", "content_base64": base64.StdEncoding.EncodeToString([]byte(content))}
	for key, value := range target {
		args[key] = value
	}
	return args
}

// Authorized create and supersession through the agent tool return the stored
// identity and consecutive versions, keep the prior text, and raise no inbox
// proposal or authority change. A personal call without claim fields succeeds
// while the same credential holds a live claim in another session.
func TestPutReferenceDocumentPublishesWithoutProposal(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	token := f.user("ref-maintainer", core.WorkspaceRoleMaintainer)
	f.claimRun(f.order("ref-independent", core.StageImplement), "ref-maintainer", "session-elsewhere")
	authorityBefore := f.snapshot("")

	text, isError := f.call(token, mcpPutReferenceDocument, putReferenceArgs(map[string]any{"name": "Guide"}, "# Guide one\n"))
	if isError {
		t.Fatalf("create refused: %s", text)
	}
	var created struct {
		DocumentID        string `json:"document_id"`
		Version           int    `json:"version"`
		SupersedesVersion int    `json:"supersedes_version"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil || created.Version != 1 || created.SupersedesVersion != 0 || !strings.HasPrefix(created.DocumentID, "ref-") {
		t.Fatalf("created=%s err=%v", text, err)
	}
	text, isError = f.call(token, mcpPutReferenceDocument, putReferenceArgs(map[string]any{"document_id": created.DocumentID}, "# Guide two — ünïcode\n"))
	if isError {
		t.Fatalf("supersede refused: %s", text)
	}
	var next struct {
		DocumentID        string `json:"document_id"`
		Version           int    `json:"version"`
		SupersedesVersion int    `json:"supersedes_version"`
	}
	if err := json.Unmarshal([]byte(text), &next); err != nil || next.DocumentID != created.DocumentID || next.Version != 2 || next.SupersedesVersion != 1 {
		t.Fatalf("superseded=%s err=%v", text, err)
	}
	history, err := f.store.ListReferenceDocumentVersions(f.ctx, created.DocumentID)
	if err != nil || len(history) != 2 || history[0].Content != "# Guide one" || history[1].Content != "# Guide two — ünïcode" ||
		history[1].ContentType != "text/markdown" || history[1].CreatedBy != store.UserActorID("ref-maintainer") {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	if authorityAfter := f.snapshot(""); !reflect.DeepEqual(authorityAfter, authorityBefore) {
		t.Fatalf("authority changed: before=%+v after=%+v", authorityBefore, authorityAfter)
	}
}

// Every live work stage refuses a publication that names its claim, through
// the agent tool and both REST writes, and nothing changes.
func TestReferenceDocumentWritesRefuseNamedLiveClaim(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	token := f.user("ref-claimant", core.WorkspaceRoleMaintainer)
	document := f.seedReference("Claimed guide")
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk} {
		orderID := f.referenceClaimOrder("ref-live-"+string(stage), stage)
		session := "session-" + string(stage)
		f.claimRun(orderID, "ref-claimant", session)
		before := f.referenceState()
		claim := map[string]any{"work_order_id": orderID, "session_id": session}
		for _, target := range []map[string]any{{"name": "New " + string(stage)}, {"document_id": document.ID}} {
			args := putReferenceArgs(target, "# Claimed")
			for key, value := range claim {
				args[key] = value
			}
			if text, isError := f.call(token, mcpPutReferenceDocument, args); !isError || !strings.Contains(text, namedClaimLiveCode) {
				t.Fatalf("%s tool with live claim: error=%v text=%s", stage, isError, text)
			}
		}
		fields := [][2]string{{"work_order_id", orderID}, {"session_id", session}}
		for _, write := range []struct {
			path   string
			fields [][2]string
		}{
			{"/v1/reference-documents", append([][2]string{{"name", "New " + string(stage)}}, fields...)},
			{"/v1/reference-documents/" + document.ID + "/versions", fields},
		} {
			response := httptest.NewRecorder()
			f.handler.ServeHTTP(response, referenceFormRequest(t, write.path, token, write.fields, "guide.md", []byte("# Claimed")))
			if response.Code != http.StatusForbidden || response.Header().Get(refusalErrorCodeHeader) != namedClaimLiveCode {
				t.Fatalf("%s REST %s status=%d code=%q body=%s", stage, write.path, response.Code, response.Header().Get(refusalErrorCodeHeader), response.Body)
			}
		}
		if after := f.referenceState(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("%s refusal changed reference documents: before=%+v after=%+v", stage, before, after)
		}
	}
}

// failingOrderLookupStore fails the one keyed order read that the guard makes.
type failingOrderLookupStore struct{ store.Store }

func (failingOrderLookupStore) GetWorkOrderWithoutSnapshots(context.Context, string) (core.WorkOrder, error) {
	return core.WorkOrder{}, errors.New("order read failed")
}

// The claim guard fails closed on pairs it cannot match and admits only
// claims that have ended. Each row is one named pair and its answer.
func TestReferenceDocumentNamedClaimGuardCases(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	token := f.user("ref-owner", core.WorkspaceRoleMaintainer)
	f.user("ref-other", core.WorkspaceRoleMaintainer)
	live := f.order("ref-guard-live", core.StageImplement)
	f.claimRun(live, "ref-owner", "session-live")
	foreign := f.order("ref-guard-foreign", core.StageImplement)
	f.claimRun(foreign, "ref-other", "session-foreign")
	expired := f.order("ref-guard-expired", core.StageImplement)
	if _, err := storetest.For(f.store).ClaimWorkOrder(f.ctx, expired, core.WorkOrderClaim{SessionID: "session-expired", ClientToken: "secret-expired", ClaimantID: core.TaskRunClaimantID("ref-owner"), OwnerUserID: "ref-owner", Agent: "codex", Model: "model", Lease: time.Millisecond, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	released := f.order("ref-guard-released", core.StageImplement)
	f.claimRun(released, "ref-owner", "session-released")
	if text, isError := f.call(token, "release_work_order", governanceCallArgs("release_work_order", governanceWorkspace, released, "session-released")); isError {
		t.Fatalf("release: %s", text)
	}
	releasedOther := f.order("ref-guard-released-other", core.StageImplement)
	f.claimRun(releasedOther, "ref-other", "session-released-other")
	if text, isError := f.call(f.user("ref-other", core.WorkspaceRoleMaintainer), "release_work_order", governanceCallArgs("release_work_order", governanceWorkspace, releasedOther, "session-released-other")); isError {
		t.Fatalf("release other: %s", text)
	}
	neverClaimed := f.order("ref-guard-never", core.StageImplement)
	time.Sleep(20 * time.Millisecond)

	for index, test := range []struct {
		name    string
		claim   map[string]any
		wantErr string
	}{
		{name: "no pair", claim: nil},
		{name: "only order", claim: map[string]any{"work_order_id": live}, wantErr: "sent together"},
		{name: "only session", claim: map[string]any{"session_id": "session-live"}, wantErr: "sent together"},
		{name: "blank session", claim: map[string]any{"work_order_id": live, "session_id": " "}, wantErr: "nonblank identifier"},
		{name: "non-string order", claim: map[string]any{"work_order_id": 7, "session_id": "session-live"}, wantErr: "must be a string"},
		{name: "live own claim", claim: map[string]any{"work_order_id": live, "session_id": "session-live"}, wantErr: namedClaimLiveCode},
		{name: "forged session", claim: map[string]any{"work_order_id": live, "session_id": "session-forged"}, wantErr: namedClaimUnverifiedCode},
		{name: "another owner's claim", claim: map[string]any{"work_order_id": foreign, "session_id": "session-foreign"}, wantErr: namedClaimUnverifiedCode},
		{name: "missing order", claim: map[string]any{"work_order_id": "gov-order-missing", "session_id": "session-live"}, wantErr: namedClaimUnverifiedCode},
		{name: "expired claim", claim: map[string]any{"work_order_id": expired, "session_id": "session-expired"}},
		{name: "released claim", claim: map[string]any{"work_order_id": released, "session_id": "session-released"}},
		{name: "never claimed order", claim: map[string]any{"work_order_id": neverClaimed, "session_id": "session-invented"}, wantErr: namedClaimUnverifiedCode},
		{name: "released claim under another session", claim: map[string]any{"work_order_id": released, "session_id": "session-invented"}, wantErr: namedClaimUnverifiedCode},
		{name: "another owner's released claim", claim: map[string]any{"work_order_id": releasedOther, "session_id": "session-released-other"}, wantErr: namedClaimUnverifiedCode},
	} {
		before := f.referenceState()
		args := putReferenceArgs(map[string]any{"name": fmt.Sprintf("Guard %d", index)}, "# Guard")
		for key, value := range test.claim {
			args[key] = value
		}
		text, isError := f.call(token, mcpPutReferenceDocument, args)
		if test.wantErr == "" {
			if isError {
				t.Fatalf("%s: refused: %s", test.name, text)
			}
			continue
		}
		if !isError || !strings.Contains(text, test.wantErr) {
			t.Fatalf("%s: error=%v text=%s, want %q", test.name, isError, text, test.wantErr)
		}
		if after := f.referenceState(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("%s: refusal changed reference documents", test.name)
		}
	}

	// The REST create route gives the same answer for every pair that a form
	// can carry.
	for index, test := range []struct {
		name       string
		fields     [][2]string
		wantStatus int
		wantCode   string
	}{
		{"live own claim", [][2]string{{"work_order_id", live}, {"session_id", "session-live"}}, http.StatusForbidden, namedClaimLiveCode},
		{"forged session", [][2]string{{"work_order_id", live}, {"session_id", "session-forged"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"another owner's claim", [][2]string{{"work_order_id", foreign}, {"session_id", "session-foreign"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"missing order", [][2]string{{"work_order_id", "gov-order-missing"}, {"session_id", "session-live"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"never claimed order", [][2]string{{"work_order_id", neverClaimed}, {"session_id", "session-invented"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"released claim under another session", [][2]string{{"work_order_id", released}, {"session_id", "session-invented"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"another owner's released claim", [][2]string{{"work_order_id", releasedOther}, {"session_id", "session-released-other"}}, http.StatusForbidden, namedClaimUnverifiedCode},
		{"expired claim", [][2]string{{"work_order_id", expired}, {"session_id", "session-expired"}}, http.StatusCreated, ""},
		{"released claim", [][2]string{{"work_order_id", released}, {"session_id", "session-released"}}, http.StatusCreated, ""},
	} {
		before := f.referenceState()
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, referenceFormRequest(t, "/v1/reference-documents", token, append([][2]string{{"name", fmt.Sprintf("REST guard %d", index)}}, test.fields...), "guide.md", []byte("# Guard")))
		if response.Code != test.wantStatus || response.Header().Get(refusalErrorCodeHeader) != test.wantCode {
			t.Fatalf("REST %s: status=%d code=%q body=%s", test.name, response.Code, response.Header().Get(refusalErrorCodeHeader), response.Body)
		}
		if test.wantStatus != http.StatusCreated && fmt.Sprint(f.referenceState()) != fmt.Sprint(before) {
			t.Fatalf("REST %s: refusal changed reference documents", test.name)
		}
	}

	// A failed order read never reads as permission.
	failing := NewServer(failingOrderLookupStore{Store: f.store})
	failing.Workspace, failing.Workspaces, failing.Memberships, failing.Credentials = f.server.Workspace, f.server.Workspaces, f.server.Memberships, f.server.Credentials
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), governanceWorkspace)
	if err := failing.refuseNamedLiveClaim(ctx, namedClaim{WorkOrderID: live, SessionID: "session-live"}); err == nil || strings.Contains(err.Error(), namedClaimLiveCode) {
		t.Fatalf("lookup failure err=%v, want the store failure", err)
	}
	response := httptest.NewRecorder()
	failing.Handler().ServeHTTP(response, referenceFormRequest(t, "/v1/reference-documents", token, [][2]string{{"name", "Lookup failure"}, {"work_order_id", live}, {"session_id", "session-live"}}, "guide.md", []byte("# Guide")))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "order read failed") {
		t.Fatalf("REST lookup failure status=%d body=%s", response.Code, response.Body)
	}
}

// Callers without the capability, in another workspace, or naming an invalid
// target are refused, and every refusal leaves documents and events as they
// were. The byte limit counts raw bytes, before trimming.
func TestPutReferenceDocumentInputAndPermissionRefusals(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	maintainer := f.user("ref-writer", core.WorkspaceRoleMaintainer)
	viewer := f.user("ref-viewer", core.WorkspaceRoleViewer)
	existing := f.seedReference("Existing")
	exact := strings.Repeat("é", core.MaxReferenceDocumentBytes/2)
	if text, isError := f.call(maintainer, mcpPutReferenceDocument, putReferenceArgs(map[string]any{"name": "Exact"}, exact)); isError {
		t.Fatalf("exact 2 MiB multibyte body refused: %s", text)
	}
	overByTrim := strings.Repeat("a", core.MaxReferenceDocumentBytes) + "\n"
	for _, test := range []struct {
		name    string
		token   string
		args    map[string]any
		wantErr string
	}{
		{"viewer", viewer, putReferenceArgs(map[string]any{"name": "Viewer"}, "# Viewer"), "cannot open this workspace"},
		{"other workspace", maintainer, func() map[string]any {
			args := putReferenceArgs(map[string]any{"name": "Beta"}, "# Beta")
			args["workspace_id"] = "beta"
			return args
		}(), "cannot open this workspace"},
		{"one byte over before trimming", maintainer, putReferenceArgs(map[string]any{"name": "Over"}, overByTrim), "exceeds 2 MiB"},
		{"not markdown filename", maintainer, func() map[string]any {
			args := putReferenceArgs(map[string]any{"name": "Text"}, "# Text")
			args["filename"] = "notes.txt"
			return args
		}(), ".md or .markdown"},
		{"binary content", maintainer, putReferenceArgs(map[string]any{"name": "Binary"}, "%PDF-1.7\x00"), "must contain text"},
		{"unpadded base64", maintainer, func() map[string]any {
			args := putReferenceArgs(map[string]any{"name": "Unpadded"}, "")
			args["content_base64"] = base64.RawStdEncoding.EncodeToString([]byte("# AB"))
			return args
		}(), "standard base64"},
		{"not base64", maintainer, func() map[string]any {
			args := putReferenceArgs(map[string]any{"name": "Garbage"}, "")
			args["content_base64"] = "!!!!"
			return args
		}(), "standard base64"},
		{"missing target", maintainer, putReferenceArgs(map[string]any{"document_id": "ref-missing"}, "# Missing"), "not found"},
		{"duplicate name", maintainer, putReferenceArgs(map[string]any{"name": "existing"}, "# Duplicate"), "already exists"},
		{"both targets", maintainer, putReferenceArgs(map[string]any{"name": "Both", "document_id": existing.ID}, "# Both"), "exactly one"},
		{"no target", maintainer, putReferenceArgs(nil, "# None"), "exactly one"},
		{"unknown argument", maintainer, func() map[string]any {
			args := putReferenceArgs(map[string]any{"name": "Extra"}, "# Extra")
			args["content_type"] = "text/plain"
			return args
		}(), "not an argument"},
	} {
		before := f.referenceState()
		text, isError := f.call(test.token, mcpPutReferenceDocument, test.args)
		if !isError || !strings.Contains(text, test.wantErr) {
			t.Fatalf("%s: error=%v text=%s, want %q", test.name, isError, text, test.wantErr)
		}
		if after := f.referenceState(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("%s: refusal changed reference documents", test.name)
		}
	}
}

// Every caller sees the same tool list, whatever its role.
func TestPutReferenceDocumentDiscoveryIsIdentical(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	list := func(token string) string {
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		return response.Body.String()
	}
	viewer, maintainer := list(f.user("list-viewer", core.WorkspaceRoleViewer)), list(f.user("list-maintainer", core.WorkspaceRoleMaintainer))
	if viewer != maintainer || !strings.Contains(viewer, `"name":"put_reference_document"`) {
		t.Fatalf("discovery differs or lacks the tool: viewer=%d bytes maintainer=%d bytes", len(viewer), len(maintainer))
	}
}

// The version write appends only onto the named predecessor, and a malformed
// or repeated field is refused before any write.
func TestReferenceDocumentVersionBaseAndFieldChecks(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	token := f.user("ref-base", core.WorkspaceRoleMaintainer)
	document := f.seedReference("Based")
	path := "/v1/reference-documents/" + document.ID + "/versions"
	for _, test := range []struct {
		name       string
		fields     [][2]string
		wantStatus int
		wantBody   string
	}{
		{"stale base", [][2]string{{"base_version", "2"}}, http.StatusConflict, "newer version"},
		{"zero base", [][2]string{{"base_version", "0"}}, http.StatusBadRequest, "positive version"},
		{"text base", [][2]string{{"base_version", "one"}}, http.StatusBadRequest, "positive version"},
		{"repeated base", [][2]string{{"base_version", "1"}, {"base_version", "1"}}, http.StatusBadRequest, "sent once"},
		{"repeated session", [][2]string{{"work_order_id", "a"}, {"session_id", "b"}, {"session_id", "c"}}, http.StatusBadRequest, "sent once"},
		{"partial pair", [][2]string{{"session_id", "b"}}, http.StatusBadRequest, "sent together"},
		{"current base", [][2]string{{"base_version", "1"}}, http.StatusCreated, `"supersedes_version":1`},
		{"legacy append", nil, http.StatusCreated, `"supersedes_version":2`},
	} {
		before := f.referenceState()
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, referenceFormRequest(t, path, token, test.fields, "guide.md", []byte("# Based "+test.name)))
		if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantBody) {
			t.Fatalf("%s: status=%d body=%s, want %d %q", test.name, response.Code, response.Body, test.wantStatus, test.wantBody)
		}
		if test.wantStatus != http.StatusCreated && fmt.Sprint(f.referenceState()) != fmt.Sprint(before) {
			t.Fatalf("%s: refusal changed reference documents", test.name)
		}
	}
	// A pair in the query string that conflicts with the form is refused.
	request := referenceFormRequest(t, path, token, [][2]string{{"work_order_id", "a"}, {"session_id", "b"}}, "guide.md", []byte("# Conflict"))
	request.URL.RawQuery += "&session_id=c"
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "sent once") {
		t.Fatalf("conflicting pair status=%d body=%s", response.Code, response.Body)
	}
}
