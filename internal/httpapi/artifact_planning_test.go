package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// planningUploadRequest builds one planning file upload. fields adds or
// replaces form fields.
func planningUploadRequest(t *testing.T, fields map[string]string, filename, contentType string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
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
	request := httptest.NewRequest(http.MethodPost, "/v1/artifacts?workspace_id=demo", &body)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

// A planning file upload attaches to an open task or crate, the artifact list
// filters by owner, and every download carries the sandbox headers.
func TestPlanningFileUploadListAndSandboxedDownload(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "planning-api", Workspace: "demo", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	crate, err := st.(store.CrateStore).CreateCrate(ctx, store.CrateInput{Name: "Planning API crate"})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken = "token"
	server.Workspace = "demo"
	send := func(request *http.Request) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder
	}
	digest := func(content []byte) string {
		sum := sha256.Sum256(content)
		return hex.EncodeToString(sum[:])
	}
	suite := []byte(`{"cases":[{"id":"CASE-1"}]}`)
	mockup := []byte("<!doctype html><script>document.cookie</script><p>Mockup</p>")

	onTask := send(planningUploadRequest(t, map[string]string{"task_id": task.ID, "role": "planning_context", "name": "suite.cases.json", "sha256": digest(suite)}, "upload.bin", "application/json", suite))
	if onTask.Code != http.StatusCreated || !strings.Contains(onTask.Body.String(), `"role":"planning_context"`) || !strings.Contains(onTask.Body.String(), `"name":"suite.cases.json"`) {
		t.Fatalf("task upload status=%d body=%s", onTask.Code, onTask.Body)
	}
	// A crate upload without a role is a planning file.
	onCrate := send(planningUploadRequest(t, map[string]string{"crate_id": crate.ID}, "mockup.html", "text/html", mockup))
	if onCrate.Code != http.StatusCreated || !strings.Contains(onCrate.Body.String(), `"crate_id":"`+crate.ID+`"`) || !strings.Contains(onCrate.Body.String(), `"role":"planning_context"`) {
		t.Fatalf("crate upload status=%d body=%s", onCrate.Code, onCrate.Body)
	}
	var stored core.Artifact
	if err := json.Unmarshal(onCrate.Body.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}

	refusals := []struct {
		name    string
		request *http.Request
		status  int
		text    string
	}{
		{"digest mismatch", planningUploadRequest(t, map[string]string{"task_id": task.ID, "role": "planning_context", "sha256": digest([]byte("other"))}, "s.json", "application/json", suite), http.StatusBadRequest, "does not match"},
		{"invalid JSON", planningUploadRequest(t, map[string]string{"task_id": task.ID, "role": "planning_context"}, "s.json", "application/json", []byte("{nope")), http.StatusBadRequest, "valid JSON"},
		{"unaccepted type", planningUploadRequest(t, map[string]string{"task_id": task.ID, "role": "planning_context"}, "s.pdf", "application/pdf", []byte("%PDF-1.4")), http.StatusBadRequest, "not accepted"},
		{"missing crate", planningUploadRequest(t, map[string]string{"crate_id": "crate-000000-000000"}, "m.md", "text/markdown", []byte("# m")), http.StatusBadRequest, "not found"},
		{"task context on a crate", planningUploadRequest(t, map[string]string{"crate_id": crate.ID, "role": "task_context"}, "m.md", "text/markdown", []byte("# m")), http.StatusBadRequest, "only a planning file"},
	}
	for _, refusal := range refusals {
		answer := send(refusal.request)
		if answer.Code != refusal.status || !strings.Contains(answer.Body.String(), refusal.text) {
			t.Fatalf("%s: status=%d body=%s", refusal.name, answer.Code, answer.Body)
		}
	}

	list := func(query string) []core.Artifact {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/artifacts?workspace_id=demo&limit=50"+query, nil)
		request.Header.Set("Authorization", "Bearer token")
		answer := send(request)
		if answer.Code != http.StatusOK {
			t.Fatalf("list %s status=%d body=%s", query, answer.Code, answer.Body)
		}
		var artifacts []core.Artifact
		if err := json.Unmarshal(answer.Body.Bytes(), &artifacts); err != nil {
			t.Fatal(err)
		}
		if answer.Header().Get("X-Conveyor-Total") != fmt.Sprint(len(artifacts)) {
			t.Fatalf("list %s total=%s rows=%d", query, answer.Header().Get("X-Conveyor-Total"), len(artifacts))
		}
		return artifacts
	}
	if rows := list("&crate_id=" + crate.ID); len(rows) != 1 || rows[0].CrateID != crate.ID || rows[0].DownloadURL != "/v1/artifacts/"+stored.ID {
		t.Fatalf("crate list = %+v", rows)
	}
	if rows := list("&task_id=" + task.ID); len(rows) != 1 || rows[0].TaskID != task.ID {
		t.Fatalf("task list = %+v", rows)
	}
	if rows := list("&task_id=" + task.ID + "&crate_id=" + crate.ID); len(rows) != 2 {
		t.Fatalf("task and crate list = %+v", rows)
	}

	download := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+stored.ID+"?workspace_id=demo", nil)
	download.Header.Set("Authorization", "Bearer token")
	answer := send(download)
	if answer.Code != http.StatusOK || !bytes.Equal(answer.Body.Bytes(), mockup) {
		t.Fatalf("download status=%d body=%q", answer.Code, answer.Body)
	}
	for name, want := range map[string]string{
		"Content-Type":            "text/html",
		"Content-Disposition":     `attachment; filename="mockup.html"`,
		"Content-Security-Policy": "sandbox; default-src 'none'",
		"X-Content-Type-Options":  "nosniff",
	} {
		if got := answer.Header().Get(name); got != want {
			t.Fatalf("download header %s = %q, want %q", name, got, want)
		}
	}
}
