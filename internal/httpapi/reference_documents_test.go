package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func referenceDocumentUploadRequest(t *testing.T, path, name, filename, contentType string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if name != "" {
		if err := writer.WriteField("name", name); err != nil {
			t.Fatal(err)
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	header.Set("Content-Type", contentType)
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
	request := httptest.NewRequest(http.MethodPost, path+"?workspace_id=demo", &body)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

func TestReferenceDocumentUploadBoundary(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.BearerToken = "token"
	server.Workspace = "demo"

	tests := []struct {
		name        string
		filename    string
		contentType string
		content     []byte
		wantStatus  int
	}{
		{name: "browser octet stream", filename: "overview.md", contentType: "application/octet-stream", content: []byte("# Overview\n\nFacts."), wantStatus: http.StatusCreated},
		{name: "generic text", filename: "details.markdown", contentType: "text/plain", content: []byte("# Details"), wantStatus: http.StatusCreated},
		{name: "HTML comment", filename: "comment.md", contentType: "text/markdown", content: []byte("<!-- centered -->\n# Overview"), wantStatus: http.StatusCreated},
		{name: "HTML container", filename: "container.md", contentType: "text/markdown", content: []byte(`<div align="center">Overview</div>`), wantStatus: http.StatusCreated},
		{name: "invalid extension", filename: "overview.txt", contentType: "text/plain", content: []byte("# Overview"), wantStatus: http.StatusBadRequest},
		{name: "known bad media", filename: "overview.md", contentType: "application/pdf", content: []byte("content"), wantStatus: http.StatusBadRequest},
		{name: "pdf disguised as octet stream", filename: "overview.md", contentType: "application/octet-stream", content: []byte("%PDF-1.7\n"), wantStatus: http.StatusBadRequest},
		{name: "png disguised as markdown", filename: "overview.md", contentType: "application/octet-stream", content: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, wantStatus: http.StatusBadRequest},
		{name: "empty", filename: "overview.md", contentType: "text/markdown", content: nil, wantStatus: http.StatusBadRequest},
		{name: "malformed media", filename: "overview.md", contentType: "not a media type", content: []byte("# Overview"), wantStatus: http.StatusBadRequest},
		{name: "oversized", filename: "overview.md", contentType: "text/markdown", content: bytes.Repeat([]byte("a"), maxReferenceDocumentBytes+(1<<20)), wantStatus: http.StatusRequestEntityTooLarge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, referenceDocumentUploadRequest(t, "/v1/reference-documents", test.name, test.filename, test.contentType, test.content))
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d body=%s, want %d", response.Code, response.Body, test.wantStatus)
			}
		})
	}
}

func TestReferenceDocumentNameRejectsFenceCharacters(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.BearerToken = "token"
	server.Workspace = "demo"
	for _, name := range []string{"Overview ```", "Overview~~~"} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, referenceDocumentUploadRequest(t, "/v1/reference-documents", name, "overview.md", "text/markdown", []byte("# Overview")))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "backticks or tildes") {
			t.Fatalf("name=%q status=%d body=%q", name, response.Code, response.Body.String())
		}
	}
}

func TestReferenceDocumentUploadOverLimitDoesNotSpool(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)

	server := NewServer(store.NewMemory())
	server.BearerToken = "token"
	server.Workspace = "demo"
	request := referenceDocumentUploadRequest(
		t,
		"/v1/reference-documents",
		"Overview",
		"overview.md",
		"text/markdown",
		bytes.Repeat([]byte("a"), maxReferenceDocumentBytes+1),
	)
	if request.ContentLength >= maxReferenceUploadBytes {
		t.Fatalf("test request length=%d must exercise the parser below the body cap=%d", request.ContentLength, maxReferenceUploadBytes)
	}

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s, want %d", response.Code, response.Body, http.StatusRequestEntityTooLarge)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("multipart parser created temp files for an oversized upload: %v", entries)
	}
}

type failingReferenceDocumentStore struct{ store.Store }

func (failingReferenceDocumentStore) CreateReferenceDocument(context.Context, core.ReferenceDocument, core.ReferenceDocumentVersion) (core.ReferenceDocument, core.ReferenceDocumentVersion, error) {
	return core.ReferenceDocument{}, core.ReferenceDocumentVersion{}, errors.New("database password leaked")
}

func TestCreateReferenceDocumentMapsStoreErrors(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.BearerToken = "token"
	server.Workspace = "demo"

	create := func(name string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, referenceDocumentUploadRequest(t, "/v1/reference-documents", name, name+".md", "text/markdown", []byte("# Overview")))
		return response
	}
	if response := create("Overview"); response.Code != http.StatusCreated {
		t.Fatalf("first create status=%d body=%s", response.Code, response.Body)
	}
	if response := create("overview"); response.Code != http.StatusConflict || response.Body.String() != "a reference document with that name already exists\n" {
		t.Fatalf("conflict status=%d body=%q", response.Code, response.Body.String())
	}

	failing := NewServer(failingReferenceDocumentStore{Store: st})
	failing.BearerToken = "token"
	failing.Workspace = "demo"
	response := httptest.NewRecorder()
	failing.Handler().ServeHTTP(response, referenceDocumentUploadRequest(t, "/v1/reference-documents", "Failure", "failure.md", "text/markdown", []byte("# Failure")))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "password") {
		t.Fatalf("unexpected failure status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestReferenceDocumentNameConflictClassification(t *testing.T) {
	conflict := fmt.Errorf("wrapped: %w", store.ErrReferenceDocumentNameConflict)
	if !isReferenceDocumentNameConflict(conflict) {
		t.Fatal("production-store live-name conflict was not classified")
	}
	other := errors.New("reference document name already exists")
	if isReferenceDocumentNameConflict(other) {
		t.Fatal("unrelated unique violation was classified as a live-name conflict")
	}
}

// referenceDocumentRoleHarness serves the reference-document routes through
// real credential verification and the recording membership fixture, seeded
// with one live document in workspace demo.
type referenceDocumentRoleHarness struct {
	store       store.Store
	ctx         context.Context
	fixture     *membershipFixture
	credentials staticCredentialVerifier
	server      *Server
	document    core.ReferenceDocument
}

type referenceDocumentWrite struct {
	name       string
	wantStatus int
	request    func(token string) *http.Request
}

func newReferenceDocumentRoleHarness(t *testing.T) *referenceDocumentRoleHarness {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	document, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-overview", Name: "Overview"}, core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: "# One"})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{}}
	credentials := staticCredentialVerifier{}
	server := NewServer(st)
	server.Workspaces, server.Memberships, server.Credentials = fixture, fixture, credentials
	return &referenceDocumentRoleHarness{store: st, ctx: ctx, fixture: fixture, credentials: credentials, server: server, document: document}
}

// member binds a personal access token for a demo member holding role.
func (h *referenceDocumentRoleHarness) member(role core.WorkspaceRole) string {
	userID, token := string(role), string(role)+"-token"
	scope := core.CredentialScopeUser
	if role == core.WorkspaceRoleOperator {
		scope = core.CredentialScopeOperator
	}
	h.fixture.roles[userID] = map[string]core.WorkspaceRole{"demo": role}
	h.credentials[token] = core.AuthenticatedCredential{ID: "pat_" + userID, OwnerUserID: userID, Kind: core.CredentialUser, Scope: scope}
	return token
}

// writes returns valid create, supersede, and delete requests in lifecycle
// order, so an admitted caller creates "Created", revises the seeded document,
// and then removes it from the active set.
func (h *referenceDocumentRoleHarness) writes(t *testing.T) []referenceDocumentWrite {
	t.Helper()
	authorize := func(request *http.Request, token string) *http.Request {
		request.Header.Set("Authorization", "Bearer "+token)
		return request
	}
	return []referenceDocumentWrite{
		{name: "create", wantStatus: http.StatusCreated, request: func(token string) *http.Request {
			return authorize(referenceDocumentUploadRequest(t, "/v1/reference-documents", "Created", "created.md", "text/markdown", []byte("# Created")), token)
		}},
		{name: "supersede", wantStatus: http.StatusCreated, request: func(token string) *http.Request {
			return authorize(referenceDocumentUploadRequest(t, "/v1/reference-documents/"+h.document.ID+"/versions", "", "overview.md", "text/markdown", []byte("# Two")), token)
		}},
		{name: "delete", wantStatus: http.StatusNoContent, request: func(token string) *http.Request {
			return authorize(httptest.NewRequest(http.MethodDelete, "/v1/reference-documents/"+h.document.ID+"?workspace_id=demo", nil), token)
		}},
	}
}

func (h *referenceDocumentRoleHarness) serve(request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, request)
	return response
}

// Maintainers manage informative reference documents over REST: upload,
// supersede, and remove, with live-name uniqueness and retained history
// unchanged (req-accounts-and-membership AC-2.7; req-260805-3f9a04 AC-1.4).
func TestReferenceDocumentLifecycleForManagingRoles(t *testing.T) {
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		t.Run(string(role), func(t *testing.T) {
			harness := newReferenceDocumentRoleHarness(t)
			token := harness.member(role)
			read := func(path string, into any) {
				t.Helper()
				request := httptest.NewRequest(http.MethodGet, path+"?workspace_id=demo", nil)
				request.Header.Set("Authorization", "Bearer "+token)
				response := harness.serve(request)
				if response.Code != http.StatusOK {
					t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body)
				}
				if err := json.Unmarshal(response.Body.Bytes(), into); err != nil {
					t.Fatal(err)
				}
			}
			upload := func(path, name, content string) *httptest.ResponseRecorder {
				request := referenceDocumentUploadRequest(t, path, name, "guide.md", "text/markdown", []byte(content))
				request.Header.Set("Authorization", "Bearer "+token)
				return harness.serve(request)
			}

			response := upload("/v1/reference-documents", "Guide", "# Guide one")
			if response.Code != http.StatusCreated {
				t.Fatalf("create status=%d body=%s", response.Code, response.Body)
			}
			var created struct {
				Document core.ReferenceDocument        `json:"document"`
				Version  core.ReferenceDocumentVersion `json:"version"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			if created.Document.Name != "Guide" || created.Document.CurrentVersion != 1 || created.Version.Version != 1 || created.Version.CreatedBy != store.UserActorID(string(role)) {
				t.Fatalf("created=%+v", created)
			}
			if response = upload("/v1/reference-documents", "guide", "# Duplicate"); response.Code != http.StatusConflict {
				t.Fatalf("live-name conflict status=%d body=%s", response.Code, response.Body)
			}

			versionsPath := "/v1/reference-documents/" + created.Document.ID + "/versions"
			if response = upload(versionsPath, "", "# Guide two"); response.Code != http.StatusCreated {
				t.Fatalf("supersede status=%d body=%s", response.Code, response.Body)
			}
			var superseded core.ReferenceDocumentVersion
			if err := json.Unmarshal(response.Body.Bytes(), &superseded); err != nil {
				t.Fatal(err)
			}
			if superseded.Version != 2 || superseded.SupersedesVersion != 1 || superseded.Content != "# Guide two" {
				t.Fatalf("superseded=%+v", superseded)
			}

			request := httptest.NewRequest(http.MethodDelete, "/v1/reference-documents/"+created.Document.ID+"?workspace_id=demo", nil)
			request.Header.Set("Authorization", "Bearer "+token)
			if response = harness.serve(request); response.Code != http.StatusNoContent {
				t.Fatalf("delete status=%d body=%s", response.Code, response.Body)
			}
			var active []core.ReferenceDocument
			read("/v1/reference-documents", &active)
			for _, document := range active {
				if document.ID == created.Document.ID {
					t.Fatalf("removed document still active: %+v", active)
				}
			}
			var history []core.ReferenceDocumentVersion
			read(versionsPath, &history)
			if len(history) != 2 || history[0].Content != "# Guide one" || history[1].Content != "# Guide two" {
				t.Fatalf("retained history=%+v", history)
			}
			if response = upload(versionsPath, "", "# Guide three"); response.Code != http.StatusNotFound {
				t.Fatalf("supersede removed document status=%d body=%s", response.Code, response.Body)
			}
			// Removal frees only the live name; the retained document stays readable.
			if response = upload("/v1/reference-documents", "Guide", "# Guide again"); response.Code != http.StatusCreated {
				t.Fatalf("recreate after removal status=%d body=%s", response.Code, response.Body)
			}
		})
	}
}

// corpusReferencePageStore records the two reference list reads. Another
// document ID reaches the memory store, so a missing document gets its answer.
type corpusReferencePageStore struct {
	store.Store
	documents []core.ReferenceDocument
	versions  []core.ReferenceDocumentVersion
	err       error
	calls     []string
}

const corpusPageReference = "ref-array-pages"

func (st *corpusReferencePageStore) ListReferenceDocumentPage(_ context.Context, includeDeleted bool, page store.PageQuery) ([]core.ReferenceDocument, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListReferenceDocumentPage", includeDeleted, page))
	return corpusFixturePage(st.documents, page, st.err)
}

func (st *corpusReferencePageStore) ListReferenceDocumentVersionPage(ctx context.Context, id string, page store.PageQuery) ([]core.ReferenceDocumentVersion, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListReferenceDocumentVersionPage", id, page))
	if id != corpusPageReference {
		return st.Store.ListReferenceDocumentVersionPage(ctx, id, page)
	}
	return corpusFixturePage(st.versions, page, st.err)
}

// listedDocumentJSON states one row of the document list as the wire carries it.
// It is written out here, so a field that the server renames, drops, or leaves
// out when it is false changes no expectation with it.
func listedDocumentJSON(document core.ReferenceDocument, deleted bool) string {
	return fmt.Sprintf(`{"id":%q,"workspace":%q,"name":%q,"current_version":%d,"deleted_at":%q,"created_at":%q,"updated_at":%q,"deleted":%t}`,
		document.ID, document.Workspace, document.Name, document.CurrentVersion,
		document.DeletedAt.Format(time.RFC3339Nano), document.CreatedAt.Format(time.RFC3339Nano), document.UpdatedAt.Format(time.RFC3339Nano), deleted)
}

// TestReferenceArrayPages also pins that these two routes answer a nil list
// with an empty array, as the other document lists do.
func TestReferenceArrayPages(t *testing.T) {
	documents := []core.ReferenceDocument{
		{ID: "ref-b", Name: "Second", CurrentVersion: 1},
		{ID: "ref-c", Name: "Third", CurrentVersion: 1},
		{ID: "ref-a", Name: "First", CurrentVersion: 1},
	}
	documentRows := make([]string, len(documents))
	for i, document := range documents {
		documentRows[i] = listedDocumentJSON(document, false)
	}
	versions := []core.ReferenceDocumentVersion{
		{DocumentID: corpusPageReference, Version: 2, Content: "second"},
		{DocumentID: corpusPageReference, Version: 3, Content: "third"},
		{DocumentID: corpusPageReference, Version: 1, Content: "first"},
	}
	serve := func(nilRows bool, failure error) (*Server, func() []string) {
		st := &corpusReferencePageStore{Store: store.NewMemory(), documents: documents, versions: versions, err: failure}
		if nilRows || failure != nil {
			st.documents, st.versions = nil, nil
		}
		server := NewServer(st)
		server.Workspace, server.BearerToken = "demo", "token"
		return server, func() []string { return st.calls }
	}
	documentVersions := corpusArrayPageRoute{
		name: "reference versions", path: "/v1/reference-documents/" + corpusPageReference + "/versions", rows: corpusPageRows(t, versions),
		readCalls: []string{"ListReferenceDocumentVersionPage " + corpusPageReference}, defaultPage: true, serve: serve,
	}
	for _, route := range []corpusArrayPageRoute{
		{name: "reference documents", path: "/v1/reference-documents", rows: documentRows, readCalls: []string{"ListReferenceDocumentPage false"}, defaultPage: true, serve: serve},
		documentVersions,
	} {
		t.Run(route.name, func(t *testing.T) { requireCorpusArrayPages(t, route, "token") })
	}
	t.Run("missing document", func(t *testing.T) {
		server, calls := serve(false, nil)
		requireCorpusPageAnswer(t, "missing", corpusPageGet(server, "/v1/reference-documents/ref-absent/versions", "", "token"), calls(), corpusArrayPageAnswer{status: http.StatusNotFound, body: "resource not found: reference document ref-absent\n", calls: []string{"ListReferenceDocumentVersionPage ref-absent 100 0"}})
		requireCorpusSecondRow(t, documentVersions, "token")
	})
}

func TestCorpusWindowReferences(t *testing.T) {
	version := func(n int) core.ReferenceDocumentVersion {
		return core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: fmt.Sprintf("# Window %d", n)}
	}
	for _, route := range []corpusWindowRoute{
		{
			name: "reference documents", path: "/v1/reference-documents", reads: []string{"ListReferenceDocumentPage"}, key: corpusWindowRowKey("id"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				keys := corpusWindowKeys("ref-window-%03d")
				for _, id := range slices.Backward(keys) {
					if _, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: id, Name: id}, version(1)); err != nil {
						t.Fatal(err)
					}
				}
				return keys
			},
		},
		{
			name: "reference versions", path: "/v1/reference-documents/ref-window/versions", reads: []string{"ListReferenceDocumentVersionPage"},
			key: corpusWindowRowKey("document_id", "version"),
			seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
				if _, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-window", Name: "Window"}, version(1)); err != nil {
					t.Fatal(err)
				}
				for n := 2; n <= corpusWindowRowCount; n++ {
					if _, err := st.SupersedeReferenceDocument(ctx, "ref-window", version(n)); err != nil {
						t.Fatal(err)
					}
				}
				return corpusWindowKeys("ref-window v%d")
			},
			missing:       "/v1/reference-documents/ref-absent/versions",
			missingAnswer: corpusArrayPageAnswer{status: http.StatusNotFound, body: "resource not found: reference document ref-absent\n"},
		},
	} {
		t.Run(route.name, func(t *testing.T) { requireCorpusWindow(t, route) })
	}
}

// deletedOverviewPageSpy records each page read of the overview list and of a
// version history, and answers it from the store behind it.
type deletedOverviewPageSpy struct {
	store.Store
	calls []string
}

func (st *deletedOverviewPageSpy) ListReferenceDocumentPage(ctx context.Context, includeDeleted bool, page store.PageQuery) ([]core.ReferenceDocument, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListReferenceDocumentPage", includeDeleted, page))
	return st.Store.ListReferenceDocumentPage(ctx, includeDeleted, page)
}

func (st *deletedOverviewPageSpy) ListReferenceDocumentVersionPage(ctx context.Context, id string, page store.PageQuery) ([]core.ReferenceDocumentVersion, int, error) {
	st.calls = append(st.calls, corpusPageCall("ListReferenceDocumentVersionPage", id, page))
	return st.Store.ListReferenceDocumentVersionPage(ctx, id, page)
}

// A person who may only read the workspace can ask the list for the deleted
// overviews too and can read every saved version of one. The list without that
// choice keeps its members.
func TestDeletedOverviewListPages(t *testing.T) {
	const listPath, deletedID, namesakeID = "/v1/reference-documents", "ref-overview", "ref-overview-again"
	harness := newReferenceDocumentRoleHarness(t)
	viewer := harness.member(core.WorkspaceRoleViewer)
	version := func(content string) core.ReferenceDocumentVersion {
		return core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: content}
	}
	for _, content := range []string{"# Two", "# Three"} {
		if _, err := harness.store.SupersedeReferenceDocument(harness.ctx, deletedID, version(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := harness.store.DeleteReferenceDocument(harness.ctx, deletedID); err != nil {
		t.Fatal(err)
	}
	for _, live := range []core.ReferenceDocument{{ID: namesakeID, Name: "Overview"}, {ID: "ref-personas", Name: "Personas"}} {
		if _, _, err := harness.store.CreateReferenceDocument(harness.ctx, live, version("# "+live.Name)); err != nil {
			t.Fatal(err)
		}
	}

	// saved reads the whole stored state past the spy.
	saved := func() ([]core.ReferenceDocument, map[string][]core.ReferenceDocumentVersion) {
		t.Helper()
		documents, _, err := harness.store.ListReferenceDocumentPage(harness.ctx, true, store.PageQuery{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		versions := map[string][]core.ReferenceDocumentVersion{}
		for _, document := range documents {
			if versions[document.ID], err = harness.store.ListReferenceDocumentVersions(harness.ctx, document.ID); err != nil {
				t.Fatal(err)
			}
		}
		return documents, versions
	}
	documents, versions := saved()
	if len(documents) != 3 || documents[0].ID != deletedID || documents[0].DeletedAt.IsZero() || documents[1].ID != namesakeID || documents[1].Name != documents[0].Name {
		t.Fatalf("fixture = %+v, want the deleted overview first, then its live namesake, then one more", documents)
	}
	deletedRow, namesakeRow, personasRow := listedDocumentJSON(documents[0], true), listedDocumentJSON(documents[1], false), listedDocumentJSON(documents[2], false)

	spy := &deletedOverviewPageSpy{Store: harness.store}
	harness.server.Store = spy
	get := func(path, query, bearer string) (*httptest.ResponseRecorder, []string) {
		before := len(spy.calls)
		response := corpusPageGet(harness.server, path, query, bearer)
		return response, slices.Clone(spy.calls[before:])
	}
	served := func(includeDeleted bool, total, limit, offset string, rows ...string) corpusArrayPageAnswer {
		return corpusArrayPageAnswer{
			status: http.StatusOK, body: corpusPageBody(rows...), paging: []string{total, limit, offset},
			calls: []string{fmt.Sprintf("ListReferenceDocumentPage %t %s %s", includeDeleted, limit, offset)},
		}
	}
	require := func(t *testing.T, label, path, query string, want corpusArrayPageAnswer) {
		t.Helper()
		response, calls := get(path, query, viewer)
		requireCorpusPageAnswer(t, label, response, calls, want)
	}

	for _, row := range []struct {
		name, query string
		want        corpusArrayPageAnswer
	}{
		{"no choice", "", served(false, "2", "100", "0", namesakeRow, personasRow)},
		{"false", "include_deleted=false", served(false, "2", "100", "0", namesakeRow, personasRow)},
		{"another parameter with an encoding error", "note=%zz", served(false, "2", "100", "0", namesakeRow, personasRow)},
		{"true", "include_deleted=true", served(true, "3", "100", "0", deletedRow, namesakeRow, personasRow)},
		{"true, first row", "include_deleted=true&limit=1", served(true, "3", "1", "0", deletedRow)},
		{"true, second row", "include_deleted=true&limit=1&offset=1", served(true, "3", "1", "1", namesakeRow)},
		{"true, past the end", "include_deleted=true&limit=1&offset=3", served(true, "3", "1", "3")},
	} {
		t.Run(row.name, func(t *testing.T) { require(t, row.name, listPath, row.query, row.want) })
	}

	const literal, once, encoding = "include_deleted must be true or false\n", "include_deleted must be supplied once\n", "include_deleted cannot be read because the query is not encoded correctly\n"
	for _, row := range []struct{ name, query, body string }{
		{"one", "include_deleted=1", literal},
		{"zero", "include_deleted=0", literal},
		{"capitals", "include_deleted=TRUE", literal},
		{"space before the value", "include_deleted=%20true", literal},
		{"another word", "include_deleted=yes", literal},
		{"no value", "include_deleted", literal},
		{"empty value", "include_deleted=", literal},
		{"the same value twice", "include_deleted=true&include_deleted=true", once},
		{"two values", "include_deleted=true&include_deleted=false", once},
		{"value with an encoding error", "include_deleted=%zz", encoding},
		{"encoded name, value with an encoding error", "include%5Fdeleted=%zz", encoding},
		{"valid value beside an encoding error", "include_deleted=true&include_deleted=%zz", encoding},
		{"semicolon", "include_deleted=true;limit=1", encoding},
		{"page checked first", "include_deleted=1&limit=0", "limit must be between 1 and 200\n"},
	} {
		t.Run("refused "+row.name, func(t *testing.T) {
			require(t, "control", listPath, "include_deleted=true&limit=1", served(true, "3", "1", "0", deletedRow))
			require(t, row.name, listPath, row.query, corpusArrayPageAnswer{status: http.StatusBadRequest, body: row.body})
		})
	}
	t.Run("refused no credential", func(t *testing.T) {
		require(t, "control", listPath, "include_deleted=true&limit=1", served(true, "3", "1", "0", deletedRow))
		response, calls := get(listPath, "include_deleted=1", "")
		requireCorpusPageAnswer(t, "no credential", response, calls, corpusArrayPageAnswer{status: http.StatusUnauthorized, body: "unauthorized\n"})
	})

	t.Run("history of the deleted overview", func(t *testing.T) {
		history := versions[deletedID]
		contents := make([]string, len(history))
		for i, version := range history {
			contents[i] = version.Content
		}
		if !slices.Equal(contents, []string{"# One", "# Two", "# Three"}) {
			t.Fatalf("fixture history = %q", contents)
		}
		require(t, "history", listPath+"/"+deletedID+"/versions", "", corpusArrayPageAnswer{
			status: http.StatusOK, body: corpusPageBody(corpusPageRows(t, history)...), paging: []string{"3", "100", "0"},
			calls: []string{"ListReferenceDocumentVersionPage " + deletedID + " 100 0"},
		})
	})

	documentsAfter, versionsAfter := saved()
	if !reflect.DeepEqual(documentsAfter, documents) || !reflect.DeepEqual(versionsAfter, versions) {
		t.Fatalf("the reads changed the store: documents %+v, want %+v; versions %+v, want %+v", documentsAfter, documents, versionsAfter, versions)
	}
}
