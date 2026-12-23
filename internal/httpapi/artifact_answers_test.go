package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

const (
	artifactAnswerRequestID = "artifact-answer-request"
	artifactAnswerNotFound  = "artifact not found\n"
	artifactAnswerGeneric   = "internal server error\n"
	artifactAnswerFormType  = "text/plain"
)

// artifactAnswerCall is one store call an artifact route made.
type artifactAnswerCall struct {
	Method    string
	Workspace string
	ID        string
	Artifact  core.Artifact
	Content   string
	Page      store.PageQuery
	Repair    store.ArtifactRepairRequest
}

// artifactAnswerStore records every call to the four store methods behind the
// artifact routes. It fails each call with failure when that is set, and
// otherwise passes the call to the wrapped store.
type artifactAnswerStore struct {
	store.Store
	failure error
	calls   []artifactAnswerCall
}

func (s *artifactAnswerStore) record(ctx context.Context, call artifactAnswerCall) error {
	call.Workspace, _ = store.WorkspaceFromContext(ctx)
	s.calls = append(s.calls, call)
	return s.failure
}

func (s *artifactAnswerStore) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	if err := s.record(ctx, artifactAnswerCall{Method: "GetArtifact", ID: id}); err != nil {
		return core.Artifact{}, nil, err
	}
	return s.Store.GetArtifact(ctx, id)
}

func (s *artifactAnswerStore) CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	if err := s.record(ctx, artifactAnswerCall{Method: "CreateArtifact", Artifact: artifact, Content: string(content)}); err != nil {
		return core.Artifact{}, err
	}
	return s.Store.CreateArtifact(ctx, artifact, content)
}

func (s *artifactAnswerStore) ListArtifactPage(ctx context.Context, page store.PageQuery) ([]core.Artifact, int, error) {
	if err := s.record(ctx, artifactAnswerCall{Method: "ListArtifactPage", Page: page}); err != nil {
		return nil, 0, err
	}
	return s.Store.ListArtifactPage(ctx, page)
}

func (s *artifactAnswerStore) RepairArtifactMetadata(ctx context.Context, request store.ArtifactRepairRequest) (store.ArtifactRepairResult, error) {
	if err := s.record(ctx, artifactAnswerCall{Method: "RepairArtifactMetadata", Repair: request}); err != nil {
		return store.ArtifactRepairResult{}, err
	}
	return s.Store.RepairArtifactMetadata(ctx, request)
}

// artifactAnswerServer serves st to one signed-in operator of workspace demo,
// whose token is "token".
func artifactAnswerServer(st store.Store) *Server {
	members := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"demo": core.WorkspaceRoleOperator}},
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.Workspaces, server.Memberships = members, members
	server.Credentials = staticCredentialVerifier{"token": {ID: "operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	return server
}

func artifactAnswerServe(server *Server, request *http.Request) *httptest.ResponseRecorder {
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("X-Request-Id", artifactAnswerRequestID)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

func artifactAnswerDigest(content []byte) string { return fmt.Sprintf("%x", sha256.Sum256(content)) }

// artifactAnswerRoute is one artifact route with a valid request, the one store
// call that request makes, and the answer when the store succeeds.
type artifactAnswerRoute struct {
	request func(t *testing.T) *http.Request
	call    artifactAnswerCall
	success int
}

// artifactAnswerCause is one injected store error. marker names it alone, and
// its text also holds a credential.
func artifactAnswerCause(marker, format string, sentinels ...any) error {
	return fmt.Errorf(marker+" at postgres://conveyor:"+failingStoreCredential+"@db.internal: "+format, sentinels...)
}

// TestArtifactRouteAnswers: each artifact route answers a refusal with its own
// status and text, and every other store error with the generic 500. No
// injected text reaches a not-found answer or a 500, and the log holds the
// redacted cause of each 500 with its request ID.
func TestArtifactRouteAnswers(t *testing.T) {
	fileBytes := testimage.JPEG("artifact answers")
	fileID := artifactAnswerDigest(fileBytes)
	uploadBytes := []byte("artifact answers upload")
	routes := map[string]artifactAnswerRoute{
		"download": {
			request: func(*testing.T) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+fileID+"?workspace_id=demo", nil)
			},
			call: artifactAnswerCall{Method: "GetArtifact", ID: fileID}, success: http.StatusOK,
		},
		"upload": {
			request: func(t *testing.T) *http.Request {
				return artifactUploadRequest(t, "task-answers", core.ArtifactRoleTaskContext, "notes.txt", artifactAnswerFormType, uploadBytes)
			},
			call: artifactAnswerCall{Method: "CreateArtifact", Content: string(uploadBytes), Artifact: core.Artifact{
				ID: artifactAnswerDigest(uploadBytes), Name: "notes.txt", ContentType: artifactAnswerFormType,
				SizeBytes: int64(len(uploadBytes)), Role: core.ArtifactRoleTaskContext, TaskID: "task-answers",
			}}, success: http.StatusCreated,
		},
		"list": {
			request: func(*testing.T) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/v1/artifacts?workspace_id=demo&limit=7&offset=0", nil)
			},
			call: artifactAnswerCall{Method: "ListArtifactPage", Page: store.PageQuery{Limit: 7}}, success: http.StatusOK,
		},
		"repair": {
			request: func(*testing.T) *http.Request {
				return httptest.NewRequest(http.MethodPost, "/v1/artifacts/"+fileID+"/metadata-repair?workspace_id=demo",
					strings.NewReader(`{"expected_old_content_type":"application/binary","new_content_type":"image/jpeg","request_id":"repair-answers","dry_run":true}`))
			},
			call: artifactAnswerCall{Method: "RepairArtifactMetadata", Repair: store.ArtifactRepairRequest{
				ArtifactID: fileID, ExpectedOldContentType: "application/binary", NewContentType: "image/jpeg", RequestID: "repair-answers", DryRun: true,
			}}, success: http.StatusOK,
		},
	}
	newStore := func(t *testing.T) *artifactAnswerStore {
		t.Helper()
		st := &artifactAnswerStore{Store: store.NewMemory()}
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
		if err := st.Store.CreateTask(ctx, core.Task{ID: "task-answers", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Store.CreateArtifact(ctx, core.Artifact{Name: "answers.bin", ContentType: "application/binary"}, fileBytes); err != nil {
			t.Fatal(err)
		}
		return st
	}

	outage := func(m string) error { return artifactAnswerCause(m, "connection reset") }
	backend := func(m string) error { return artifactAnswerCause(m, "PostgreSQL %w", store.ErrBackendOperation) }
	retryable := func(m string) error { return artifactAnswerCause(m, "%w", store.ErrRetryable) }
	canceled := func(m string) error { return artifactAnswerCause(m, "%w", context.Canceled) }
	deadline := func(m string) error { return artifactAnswerCause(m, "%w", context.DeadlineExceeded) }
	wrapped := func(cause error) func(string) error {
		return func(m string) error { return artifactAnswerCause(m, "%w", cause) }
	}
	const generic, failed = artifactAnswerGeneric, http.StatusInternalServerError
	answers := map[string]*httptest.ResponseRecorder{}
	for _, row := range []struct {
		name, route string
		cause       func(marker string) error
		status      int
		body        string
	}{
		{"missing", "download", wrapped(store.ErrNotFound), http.StatusNotFound, artifactAnswerNotFound},
		{"typed", "download", wrapped(store.ErrVerificationAccess), http.StatusNotFound, artifactAnswerNotFound},
		{"readFailure/outage", "download", outage, failed, generic},
		{"readFailure/backend", "download", backend, failed, generic},
		{"readFailure/retryable", "download", retryable, failed, generic},
		{"readFailure/canceled", "download", canceled, failed, generic},
		{"readFailure/deadline", "download", deadline, failed, generic},

		{"refused/target", "upload", wrapped(store.RefuseArtifact(errors.New("artifact attachment does not belong to workspace demo"))), http.StatusBadRequest, "artifact attachment does not belong to workspace demo\n"},
		{"refused/missingOwner", "upload", wrapped(store.RefuseArtifact(fmt.Errorf("%w: artifact attachment gone", store.ErrNotFound))), http.StatusBadRequest, "resource not found: artifact attachment gone\n"},
		{"access", "upload", wrapped(store.ErrVerificationAccess), http.StatusBadRequest, "verification access refused\n"},
		{"createFailure/outage", "upload", outage, failed, generic},
		{"createFailure/retryable", "upload", retryable, failed, generic},
		{"createFailure/canceled", "upload", canceled, failed, generic},
		{"createFailure/deadline", "upload", deadline, failed, generic},
		{"createFailure/unmarkedNotFound", "upload", wrapped(store.ErrNotFound), failed, generic},
		{"createFailure/refusalText", "upload", func(m string) error {
			return artifactAnswerCause(m, "artifact attachment does not belong to workspace demo")
		}, failed, generic},
		{"wrappedBackend/plain", "upload", backend, failed, generic},
		{"wrappedBackend/insideRefusal", "upload", func(m string) error { return store.RefuseArtifact(backend(m)) }, failed, generic},
		{"wrappedBackend/besideAccess", "upload", func(m string) error { return errors.Join(store.ErrVerificationAccess, backend(m)) }, failed, generic},

		{"page", "list", outage, failed, generic},
		{"repair/outage", "repair", outage, failed, generic},
		{"repair/backend", "repair", backend, failed, generic},
		{"repair/missing", "repair", wrapped(store.ErrNotFound), http.StatusNotFound, artifactAnswerNotFound},

		// Every route logs the redacted cause of its 500.
		{"failures/download", "download", outage, failed, generic},
		{"failures/upload", "upload", outage, failed, generic},
		{"failures/list", "list", outage, failed, generic},
		{"failures/repair", "repair", outage, failed, generic},
	} {
		t.Run(row.name, func(t *testing.T) {
			artifactAnswerRow(t, newStore(t), routes[row.route], row.cause, row.status, row.body, func(response *httptest.ResponseRecorder) { answers[row.name] = response })
		})
	}

	t.Run("sameNotFound", func(t *testing.T) {
		artifactAnswerRequireSame(t, answers["missing"], answers["typed"])
	})
	t.Run("repairRefusals", func(t *testing.T) {
		// The refusals of a repair keep their status and their reason.
		for _, refusal := range []struct {
			cause  error
			status int
		}{{store.ErrArtifactRepairInvalid, http.StatusBadRequest}, {store.ErrArtifactRepairConflict, http.StatusConflict}} {
			st := newStore(t)
			st.failure = refusal.cause
			response := artifactAnswerServe(artifactAnswerServer(st), routes["repair"].request(t))
			artifactAnswerRequireCall(t, st, routes["repair"].call)
			if response.Code != refusal.status || response.Body.String() != refusal.cause.Error()+"\n" {
				t.Fatalf("status=%d body=%q, want %d %q", response.Code, response.Body, refusal.status, refusal.cause)
			}
		}
	})
	t.Run("workspaceMismatch", artifactAnswerWorkspaceMismatch)
}

// artifactAnswerRequireSame proves that two answers are equal in status, in
// every header, and in every body byte.
func artifactAnswerRequireSame(t *testing.T, first, second *httptest.ResponseRecorder) {
	t.Helper()
	if first == nil || second == nil {
		t.Fatal("a compared answer was never recorded")
	}
	if first.Code != second.Code || !reflect.DeepEqual(first.Result().Header, second.Result().Header) || !bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) {
		t.Fatalf("the answers differ:\n%d %v %q\n%d %v %q", first.Code, first.Result().Header, first.Body, second.Code, second.Result().Header, second.Body)
	}
}

// artifactAnswerWorkspaceMismatch: when the configuration read fails, the
// upload falls back to the server's own workspace. The store then finds a
// mismatch that the server caused, so the person gets the generic 500 and no
// workspace keeps a file.
func artifactAnswerWorkspaceMismatch(t *testing.T) {
	const fallback = "fallback"
	content := []byte("workspace mismatch upload")
	id := artifactAnswerDigest(content)
	st := &artifactAnswerStore{Store: store.NewMemory()}
	scope := func(workspace string) context.Context {
		return store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	}
	stored := map[string][]core.Artifact{}
	for _, workspace := range []string{"demo", fallback} {
		ctx := scope(workspace)
		if err := st.Store.CreateTask(ctx, core.Task{ID: "task-" + workspace, Workspace: workspace, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Store.CreateArtifact(ctx, core.Artifact{Name: "earlier.txt", ContentType: "text/plain", TaskID: "task-" + workspace}, []byte("earlier "+workspace)); err != nil {
			t.Fatal(err)
		}
		before, err := st.Store.ListArtifacts(ctx)
		if err != nil || len(before) != 1 {
			t.Fatalf("workspace %s starts with %+v, %v", workspace, before, err)
		}
		stored[workspace] = before
	}
	server := artifactAnswerServer(st)
	server.Workspace = fallback
	reads := 0
	readErr := errors.New("configuration read refused")
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		reads++
		if readErr != nil {
			return nil, readErr
		}
		return &config.Config{Workspace: "demo"}, nil
	}
	upload := func() *httptest.ResponseRecorder {
		t.Helper()
		reads, st.calls = 0, nil
		response := artifactAnswerServe(server, artifactUploadRequest(t, "task-demo", core.ArtifactRoleTaskContext, "mismatch.txt", "text/plain", content))
		if reads == 0 || len(st.calls) != 1 || st.calls[0].Method != "CreateArtifact" || st.calls[0].Workspace != "demo" || st.calls[0].Content != string(content) {
			t.Fatalf("configuration reads=%d store calls=%+v, want a read and one create for the bound workspace", reads, st.calls)
		}
		return response
	}

	captured := captureStandardLog(t)
	refused := upload()
	if got := st.calls[0].Artifact.Workspace; got != fallback {
		t.Fatalf("the upload named workspace %q, want the fallback", got)
	}
	if refused.Code != http.StatusInternalServerError || refused.Body.String() != artifactAnswerGeneric {
		t.Fatalf("status=%d body=%q, want the generic 500", refused.Code, refused.Body)
	}
	logged := 0
	for line := range strings.Lines(captured.String()) {
		if strings.Contains(line, "artifact workspace mismatch") && strings.Contains(line, fmt.Sprintf("request_id=%q", artifactAnswerRequestID)) {
			logged++
		}
	}
	if logged != 1 {
		t.Fatalf("the log names the mismatch %d times with the request ID: %q", logged, captured.String())
	}
	for workspace, before := range stored {
		if _, raw, err := st.Store.GetArtifact(scope(workspace), id); !errors.Is(err, store.ErrNotFound) || raw != nil {
			t.Fatalf("workspace %s holds the refused file: %d bytes, %v", workspace, len(raw), err)
		}
		if after, err := st.Store.ListArtifacts(scope(workspace)); err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("workspace %s changed: %+v, %v", workspace, after, err)
		}
	}

	readErr = nil
	if accepted := upload(); accepted.Code != http.StatusCreated {
		t.Fatalf("control status=%d body=%q", accepted.Code, accepted.Body)
	}
	artifact, raw, err := st.Store.GetArtifact(scope("demo"), id)
	if err != nil || artifact.TaskID != "task-demo" || !bytes.Equal(raw, content) {
		t.Fatalf("the accepted file is %+v with %d bytes, %v", artifact, len(raw), err)
	}
	if after, err := st.Store.ListArtifacts(scope("demo")); err != nil || len(after) != 2 {
		t.Fatalf("workspace demo links=%+v, %v", after, err)
	}
	if after, err := st.Store.ListArtifacts(scope(fallback)); err != nil || !reflect.DeepEqual(stored[fallback], after) {
		t.Fatalf("the fallback workspace changed: %+v, %v", after, err)
	}
}

// artifactAnswerRow proves one row: the route answers 2xx on the wrapped
// store, and the same request answers status and body once the store call fails
// with cause. keep receives that answer before any check of it.
func artifactAnswerRow(t *testing.T, st *artifactAnswerStore, route artifactAnswerRoute, cause func(string) error, status int, body string, keep func(*httptest.ResponseRecorder)) {
	t.Helper()
	server := artifactAnswerServer(st)
	control := artifactAnswerServe(server, route.request(t))
	if control.Code != route.success {
		t.Fatalf("control status=%d body=%q, want %d", control.Code, control.Body, route.success)
	}
	artifactAnswerRequireCall(t, st, route.call)

	marker := "injected-cause-" + strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name()))
	st.failure = cause(marker)
	captured := captureStandardLog(t)
	response := artifactAnswerServe(server, route.request(t))
	keep(response)
	artifactAnswerRequireCall(t, st, route.call)
	if response.Code != status || response.Body.String() != body {
		t.Fatalf("status=%d body=%q, want %d %q", response.Code, response.Body, status, body)
	}
	for _, private := range []string{marker, failingStoreCredential, "db.internal"} {
		if strings.Contains(response.Body.String(), private) || strings.Contains(fmt.Sprint(response.Header()), private) {
			t.Fatalf("the answer holds %q: %v %q", private, response.Header(), response.Body)
		}
	}
	artifactAnswerRequireLog(t, captured.String(), marker, status == http.StatusInternalServerError)
}

// artifactAnswerRequireCall proves that the last request made exactly the one
// store call want, and clears the record.
func artifactAnswerRequireCall(t *testing.T, st *artifactAnswerStore, want artifactAnswerCall) {
	t.Helper()
	want.Workspace = "demo"
	if want.Method == "CreateArtifact" {
		want.Artifact.Workspace = "demo"
	}
	got := st.calls
	st.calls = nil
	if len(got) == 1 && want.Method == "CreateArtifact" {
		if got[0].Artifact.CreatedAt.IsZero() {
			t.Fatal("the upload carries no creation time")
		}
		got[0].Artifact.CreatedAt = time.Time{}
	}
	if !reflect.DeepEqual(got, []artifactAnswerCall{want}) {
		t.Fatalf("store calls=%+v, want only %+v", got, want)
	}
}

// artifactAnswerRequireLog proves that the log holds the marked cause once, in
// a line with the request ID and without the credential, exactly when want is
// set.
func artifactAnswerRequireLog(t *testing.T, logged, marker string, want bool) {
	t.Helper()
	lines := []string{}
	for line := range strings.Lines(logged) {
		if strings.Contains(line, marker) {
			lines = append(lines, line)
		}
	}
	if !want && len(lines) != 0 {
		t.Fatalf("a refusal was logged as a failure: %q", lines)
	}
	if want && (len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("request_id=%q", artifactAnswerRequestID))) {
		t.Fatalf("failure log lines=%q, want one with the request ID", lines)
	}
	if strings.Contains(logged, failingStoreCredential) {
		t.Fatalf("the log holds the credential: %q", logged)
	}
	if want && !strings.Contains(lines[0], "[REDACTED") {
		t.Fatalf("the log line shows no redaction: %q", lines[0])
	}
}

// TestArtifactTypedListMetadata: the artifact list names a file with a typed
// evidence link by its metadata only. The scoped evidence read still serves
// the file's bytes, and the general download answers as for a missing file.
func TestArtifactTypedListMetadata(t *testing.T) {
	evidence := newVerificationEvidenceDownload(t)
	get := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, target, nil).WithContext(evidence.ctx)
		request.Header.Set("X-Workspace-ID", "demo")
		response := httptest.NewRecorder()
		evidence.handler.ServeHTTP(response, request)
		return response
	}
	if scoped := get(evidence.path); scoped.Code != http.StatusOK || !bytes.Equal(scoped.Body.Bytes(), evidence.content) {
		t.Fatalf("scoped evidence read status=%d body=%q", scoped.Code, scoped.Body)
	}
	id := artifactAnswerDigest(evidence.content)
	list := get("/v1/artifacts")
	if list.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%q", list.Code, list.Body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	typed := []map[string]any{}
	for _, row := range rows {
		if row["id"] == id {
			typed = append(typed, row)
		}
	}
	if len(typed) != 1 {
		t.Fatalf("the list holds %d rows of the evidence file %s: %q", len(typed), id, list.Body)
	}
	row := typed[0]
	if got, want := slices.Sorted(maps.Keys(row)), []string{"content_type", "created_at", "download_url", "id", "name", "role", "size_bytes", "task_id", "workspace"}; !slices.Equal(got, want) {
		t.Fatalf("the row has the fields %q, want %q", got, want)
	}
	if row["role"] != string(core.ArtifactRoleTypedVerificationEvidence) || row["name"] != "capture.json" || row["content_type"] != "application/json" ||
		row["size_bytes"] != float64(len(evidence.content)) || row["workspace"] != "demo" || row["download_url"] != "/v1/artifacts/"+id {
		t.Fatalf("typed evidence row=%v", row)
	}
	for _, payload := range []string{"evidence value", base64.StdEncoding.EncodeToString(evidence.content), base64.URLEncoding.EncodeToString(evidence.content)} {
		if strings.Contains(list.Body.String(), payload) {
			t.Fatalf("the list holds file content: %q", list.Body)
		}
	}
	reserved := get("/v1/artifacts/" + id)
	if reserved.Code != http.StatusNotFound || reserved.Body.String() != artifactAnswerNotFound {
		t.Fatalf("download of reserved evidence status=%d body=%q", reserved.Code, reserved.Body)
	}
	artifactAnswerRequireSame(t, get("/v1/artifacts/"+artifactAnswerDigest([]byte("never stored"))), reserved)
}

// TestArtifactStoredDownloadHeaders: a download sends the type the store holds,
// not one inferred from the bytes, and always as an attachment.
func TestArtifactStoredDownloadHeaders(t *testing.T) {
	const declared = "application/vnd.conveyor.answers+json"
	content := []byte("<html><body>stored type</body></html>")
	if inferred := http.DetectContentType(content); strings.HasPrefix(inferred, declared) || !strings.HasPrefix(inferred, "text/html") {
		t.Fatalf("the fixture's inferred type is %q", inferred)
	}
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := st.CreateTask(ctx, core.Task{ID: "task-headers", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	server := artifactAnswerServer(st)
	uploaded := artifactAnswerServe(server, artifactUploadRequest(t, "task-headers", core.ArtifactRoleTaskContext, "answers.json", declared, content))
	if uploaded.Code != http.StatusCreated {
		t.Fatalf("upload status=%d body=%q", uploaded.Code, uploaded.Body)
	}
	response := artifactAnswerServe(server, httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+artifactAnswerDigest(content)+"?workspace_id=demo", nil))
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), content) {
		t.Fatalf("download status=%d body=%q", response.Code, response.Body)
	}
	if got := response.Header().Get("Content-Type"); got != declared {
		t.Fatalf("content type=%q, want the stored %q", got, declared)
	}
	if got := response.Header().Get("Content-Disposition"); got != `attachment; filename="answers.json"` {
		t.Fatalf("content disposition=%q, want an attachment", got)
	}
}
