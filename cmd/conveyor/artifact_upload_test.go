package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func setArtifactCLIServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	t.Setenv("CONVEYOR_API_TOKEN", "planning-token")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	oldWorkspace, oldServer := workspaceFlag, serverFlag
	workspaceFlag, serverFlag = "", ""
	t.Cleanup(func() { workspaceFlag, serverFlag = oldWorkspace, oldServer })
}

// The upload sends the file with its declared type, the planning role, the
// owner, and the file's digest, and prints the stored artifact.
func TestArtifactUploadCLISendsPlanningFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "suite.cases.json")
	content := []byte(`{"cases":[]}`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	calls := 0
	setArtifactCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/v1/artifacts" || r.Header.Get("X-Workspace-ID") != "demo" || r.Header.Get("Authorization") != "Bearer planning-token" {
			t.Errorf("request: %s %s headers=%v", r.Method, r.URL.Path, r.Header)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"role": "planning_context", "crate_id": "crate-1", "task_id": "", "name": "suite.cases.json", "sha256": hex.EncodeToString(sum[:])} {
			if got := r.FormValue(name); got != want {
				t.Errorf("field %s = %q, want %q", name, got, want)
			}
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(file)
		if !bytes.Equal(body, content) || header.Header.Get("Content-Type") != "application/json" || header.Filename != "suite.cases.json" {
			t.Errorf("file part = %q type=%q name=%q", body, header.Header.Get("Content-Type"), header.Filename)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(core.Artifact{ID: hex.EncodeToString(sum[:]), Name: "suite.cases.json", ContentType: "application/json", SizeBytes: int64(len(content)), Role: core.ArtifactRolePlanningContext, CrateID: "crate-1"})
	})
	cmd := artifactCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"upload", "--file", path, "--crate", "crate-1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.Contains(out.String(), "Attached suite.cases.json to crate crate-1 as artifact "+hex.EncodeToString(sum[:])) {
		t.Fatalf("calls=%d output=%s", calls, &out)
	}
}

// The upload refuses a missing or double owner and an unknown extension
// before it sends anything.
func TestArtifactUploadCLIRefusesBeforeSending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.bin")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	setArtifactCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"upload", "--file", path}, "exactly one of --task or --crate"},
		{[]string{"upload", "--file", path, "--task", "t", "--crate", "c"}, "exactly one of --task or --crate"},
		{[]string{"upload", "--task", "t"}, "--file is required"},
		{[]string{"upload", "--file", path, "--task", "t"}, "pass --content-type"},
	} {
		cmd := artifactCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: err = %v, want %q", tc.args, err, tc.want)
		}
	}
	for _, tc := range []struct{ declared, name, want string }{
		{"", "mockup.HTML", "text/html"},
		{"", "note.md", "text/markdown"},
		{"", "shot.jpeg", "image/jpeg"},
		{"", "shot.webp", "image/webp"},
		{"text/plain", "suite.json", "text/plain"},
	} {
		if got, err := planningContentType(tc.declared, tc.name); err != nil || got != tc.want {
			t.Fatalf("planningContentType(%q, %q) = %q, %v; want %q", tc.declared, tc.name, got, err, tc.want)
		}
	}
}

// The list reads every page and passes the owner filters.
func TestArtifactListCLIReadsEveryPage(t *testing.T) {
	calls := 0
	setArtifactCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		query := r.URL.Query()
		if r.URL.Path != "/v1/artifacts" || query.Get("task_id") != "task-1" || query.Get("crate_id") != "" || query.Get("limit") != "200" {
			t.Errorf("request %s", r.URL)
		}
		w.Header().Set("X-Conveyor-Total", "201")
		page := []core.Artifact{}
		if query.Get("offset") == "0" {
			for range 200 {
				page = append(page, core.Artifact{ID: "a", Name: "a.md", TaskID: "task-1", Role: core.ArtifactRolePlanningContext})
			}
		} else {
			page = append(page, core.Artifact{ID: "b", Name: "b.md", TaskID: "task-1", Role: core.ArtifactRolePlanningContext})
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	cmd := artifactCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--task", "task-1", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var listed []core.Artifact
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(listed) != 201 || listed[200].ID != "b" {
		t.Fatalf("calls=%d listed=%d", calls, len(listed))
	}
}
