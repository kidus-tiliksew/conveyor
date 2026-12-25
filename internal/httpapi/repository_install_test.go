package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func installationServer(t *testing.T) (*Server, *fakeWorkspaceConfigStore, context.Context) {
	t.Helper()
	backend := store.NewMemory()
	s := NewServer(backend)
	s.Deployment = &config.Config{Workspace: "demo", Database: config.Database{Backend: "memory"}}
	f := &fakeWorkspaceConfigStore{record: config.VersionedDocument{Document: contextualWorkspaceDocument(), Version: 1}}
	s.ConfigStore = f
	s.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", Repos: f.record.Document.Repos, Execution: f.record.Document.Execution}, nil
	}
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Install Conveyor", nil }
	return s, f, store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "registrar", Role: core.ActorUser})
}

// documentJSONWithout renders the saved document as a JSON object without
// its repos member, so a test can splice raw repository JSON into it.
func documentJSONWithout(t *testing.T, document config.WorkspaceDocument) string {
	t.Helper()
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err = json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "repos")
	data, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func withMember(object, member string) string {
	return strings.TrimSuffix(object, "}") + "," + member + "}"
}

func putInstallationBody(t *testing.T, s *Server, f *fakeWorkspaceConfigStore, ctx context.Context, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPut, "/v1/workspaces/demo/config", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("If-Match", fmt.Sprint(f.record.Version))
	w := httptest.NewRecorder()
	s.putWorkspaceConfig(w, r)
	return w
}

func saveInstallation(t *testing.T, s *Server, f *fakeWorkspaceConfigStore, ctx context.Context, repos ...map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(repos)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"document":%s}`, withMember(documentJSONWithout(t, f.record.Document), `"repos":`+string(data)))
	return putInstallationBody(t, s, f, ctx, body)
}

func postInstall(t *testing.T, s *Server, ctx context.Context, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/workspace/repositories/"+name+"/install", strings.NewReader(body)).WithContext(ctx)
	route := chi.NewRouteContext()
	route.URLParams.Add("name", name)
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	w := httptest.NewRecorder()
	s.installWorkspaceRepository(w, r)
	return w
}

// assertJSONBody compares a response body with the exact JSON value want.
func assertJSONBody(t *testing.T, w *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d, want %d: %s", w.Code, status, w.Body)
	}
	var got, expected any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, w.Body)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("body=%s\nwant %s", w.Body, want)
	}
}

func installAttempts(t *testing.T, s *Server, ctx context.Context, repo string) []core.RepositoryInstallTask {
	t.Helper()
	attempts, err := s.Store.ListRepositoryInstallTasks(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	return attempts
}

func seedInstallTask(t *testing.T, s *Server, ctx context.Context, repo string, attempt int, state core.TaskState) core.Task {
	t.Helper()
	id := fmt.Sprintf("install-%s-%d", repo, attempt)
	if len(id) > 64 {
		id = fmt.Sprintf("install-long-%d", attempt)
	}
	task := core.Task{ID: id, Workspace: "demo", Repo: repo, Source: core.RepositoryRegistrationSource, RepositoryInstallAttempt: attempt, IntakeKey: store.RepositoryInstallKey("demo", repo, attempt), Title: "Install Conveyor", Branch: "conveyor/task-" + id, BaseBranch: "main", State: state}
	if err := s.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestRepositoryRegistrationValidationAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, url, slug, want string
		install               any
		files, reject         bool
	}{
		{name: "https omitted", url: "https://github.com/Owner/Repo.git", want: "owner/repo"},
		{name: "ssh opted in", url: "git@github.com:Owner/Repo.git", want: "owner/repo", install: true, files: true},
		{name: "explicit false", url: "https://github.com/owner/repo", want: "owner/repo", install: false},
		{name: "explicit null", url: "https://github.com/owner/repo", want: "owner/repo", install: json.RawMessage("null")},
		{name: "mismatch", url: "https://github.com/owner/repo", slug: "other/repo", want: "owner/repo", install: true, reject: true},
		{name: "non github", url: "https://git.example/owner/repo", slug: "ignored/repo", install: true, files: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, ctx := installationServer(t)
			repo := map[string]any{"name": "conveyor", "url": tc.url, "base": "develop", "github": tc.slug}
			if tc.install != nil {
				repo["install_conveyor"] = tc.install
			}
			w := saveInstallation(t, s, f, ctx, repo)
			if tc.reject {
				if w.Code != 422 || !strings.Contains(w.Body.String(), tc.slug) || !strings.Contains(w.Body.String(), tc.want) || f.updates != 0 {
					t.Fatalf("mismatch response=%d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != 200 {
				t.Fatalf("save=%d %s", w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), "install_conveyor") {
				t.Fatalf("save response emits install_conveyor: %s", w.Body)
			}
			stored := f.record.Document.Repos[0]
			if stored.GitHub != tc.want || stored.InstallConveyor != nil {
				t.Fatalf("stored=%+v", stored)
			}
			tasks, err := s.Store.ListTasks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.files {
				want = 1
			}
			if len(tasks) != want {
				t.Fatalf("tasks=%d, want %d", len(tasks), want)
			}
			if want == 1 {
				task := tasks[0]
				if task.Source != core.RepositoryRegistrationSource || task.NextStage != core.StageTriage || task.BaseBranch != "develop" || !task.SpecApproval || !task.MergeApproval {
					t.Fatalf("task=%+v", task)
				}
				assertInstallBody(t, task, "conveyor", "develop")
				events, err := s.Store.ListEvents(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(events) == 0 || events[0].ActorID != "registrar" {
					t.Fatalf("events=%+v", events)
				}
			}
		})
	}
}

func assertInstallBody(t *testing.T, task core.Task, repo, base string) {
	t.Helper()
	for _, text := range []string{"`" + repo + "`", "`" + base + "`", "conveyor repo init", "task worktree", "commit, push, and submit for review", "CONVEYOR_ADDR", "CONVEYOR_WORKSPACE", "--server", "--workspace", "immutable workspace ID", "authenticate and verify", "missing context"} {
		if !strings.Contains(task.Body, text) {
			t.Fatalf("body lacks %q: %s", text, task.Body)
		}
	}
}

func TestRepositoryRegistrationRetryAndRead(t *testing.T) {
	s, f, ctx := installationServer(t)
	repo := map[string]any{"name": "conveyor", "url": "https://github.com/owner/repo", "base": "main", "install_conveyor": true}
	for i := 0; i < 2; i++ {
		w := saveInstallation(t, s, f, ctx, repo)
		if w.Code != 200 {
			t.Fatalf("save=%d %s", w.Code, w.Body)
		}
	}
	attempts := installAttempts(t, s, ctx, "conveyor")
	if len(attempts) != 1 {
		t.Fatalf("attempts=%+v", attempts)
	}
	first := attempts[0].TaskID
	w := httptest.NewRecorder()
	s.getWorkspaceConfig(w, httptest.NewRequest(http.MethodGet, "/config", nil).WithContext(ctx))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"install_task":{"id":"`+first+`","state":"queued"}`) || strings.Contains(w.Body.String(), "install_conveyor") {
		t.Fatalf("read=%d %s", w.Code, w.Body)
	}
	_, err := taskops.New(s.Store).Cancel(ctx, core.Intervention{TaskID: first, Action: core.InterventionCancel, ReasonCode: "operator_cancel"})
	if err != nil {
		t.Fatal(err)
	}
	// An ordinary save after a closed attempt files nothing.
	delete(repo, "install_conveyor")
	if w := saveInstallation(t, s, f, ctx, repo); w.Code != 200 {
		t.Fatalf("plain save=%d %s", w.Code, w.Body)
	}
	if attempts = installAttempts(t, s, ctx, "conveyor"); len(attempts) != 1 {
		t.Fatalf("plain save filed: %+v", attempts)
	}
	repo["install_conveyor"] = true
	for i := 0; i < 2; i++ {
		w := saveInstallation(t, s, f, ctx, repo)
		if w.Code != 200 {
			t.Fatalf("refile=%d %s", w.Code, w.Body)
		}
	}
	attempts = installAttempts(t, s, ctx, "conveyor")
	if len(attempts) != 2 || attempts[1].Attempt != 2 || attempts[1].TaskID == first {
		t.Fatalf("attempts=%+v", attempts)
	}
	b, err := s.Store.GetTask(ctx, attempts[1].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if b.IntakeKey != "repo-install-demo-conveyor-2" {
		t.Fatalf("retry key=%q", b.IntakeKey)
	}
}

// A failed intake after the configuration write keeps the saved version and
// the 503 repository_install_pending answer (component-http-api invariant 33).
func TestRepositoryRegistrationRecoversIntakeFailure(t *testing.T) {
	s, f, ctx := installationServer(t)
	repo := map[string]any{"name": "conveyor", "url": "https://github.com/owner/repo", "base": "main", "install_conveyor": true}
	title := s.GenerateTaskTitle
	s.GenerateTaskTitle = nil
	w := saveInstallation(t, s, f, ctx, repo)
	assertJSONBody(t, w, 503, `{"error":"repository_install_pending","message":"Conveyor saved the configuration but did not file the install task. Retry with the repository install action, or save again with install_conveyor set to true.","version":2}`)
	if f.updates != 1 || f.record.Version != 2 {
		t.Fatalf("updates=%d version=%d", f.updates, f.record.Version)
	}
	s.GenerateTaskTitle = title
	// An ordinary save does not retry the install.
	delete(repo, "install_conveyor")
	if w = saveInstallation(t, s, f, ctx, repo); w.Code != 200 {
		t.Fatalf("plain save=%d %s", w.Code, w.Body)
	}
	if attempts := installAttempts(t, s, ctx, "conveyor"); len(attempts) != 0 {
		t.Fatalf("plain save filed: %+v", attempts)
	}
	repo["install_conveyor"] = true
	w = saveInstallation(t, s, f, ctx, repo)
	if w.Code != 200 {
		t.Fatalf("retry=%d %s", w.Code, w.Body)
	}
	attempts := installAttempts(t, s, ctx, "conveyor")
	if len(attempts) != 1 || attempts[0].Attempt != 1 {
		t.Fatalf("attempts=%+v", attempts)
	}
	if !strings.Contains(w.Body.String(), `"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}`) {
		t.Fatalf("retry response lacks the install task: %s", w.Body)
	}
}

func TestRepositoryRegistrationOffThenOnAndMergedReuse(t *testing.T) {
	s, f, ctx := installationServer(t)
	repo := map[string]any{"name": "conveyor", "url": "https://github.com/owner/repo", "base": "main", "install_conveyor": false}
	w := saveInstallation(t, s, f, ctx, repo)
	if w.Code != 200 {
		t.Fatalf("off=%d %s", w.Code, w.Body)
	}
	if tasks := installAttempts(t, s, ctx, "conveyor"); len(tasks) != 0 {
		t.Fatal("off filed a task")
	}
	repo["install_conveyor"] = true
	w = saveInstallation(t, s, f, ctx, repo)
	if w.Code != 200 {
		t.Fatalf("on=%d %s", w.Code, w.Body)
	}
	if tasks := installAttempts(t, s, ctx, "conveyor"); len(tasks) != 1 {
		t.Fatal("on did not file one task")
	}

	s, f, ctx = installationServer(t)
	merged := seedInstallTask(t, s, ctx, "conveyor", 1, core.TaskMerged)
	w = saveInstallation(t, s, f, ctx, repo)
	if w.Code != 200 {
		t.Fatalf("merged=%d %s", w.Code, w.Body)
	}
	tasks := installAttempts(t, s, ctx, "conveyor")
	if len(tasks) != 1 || tasks[0].TaskID != merged.ID {
		t.Fatalf("merged task refiled: %+v", tasks)
	}
}

func TestRepositoryRegistrationConcurrentSave(t *testing.T) {
	s, f, ctx := installationServer(t)
	repo := map[string]any{"name": "conveyor", "url": "https://github.com/owner/repo", "base": "main", "install_conveyor": true}
	started, finish := make(chan struct{}), make(chan struct{})
	count := 0
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) {
		count++
		close(started)
		<-finish
		return "Install Conveyor", nil
	}
	body := fmt.Sprintf(`{"document":%s}`, withMember(documentJSONWithout(t, f.record.Document), `"repos":[{"name":"conveyor","url":"https://github.com/owner/repo","base":"main","install_conveyor":true}]`))
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- saveInstallation(t, s, f, ctx, repo) }()
	<-started
	// The first write has committed its configuration but not yet its task.
	second := make(chan *httptest.ResponseRecorder, 1)
	r := httptest.NewRequest(http.MethodPut, "/config", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("If-Match", "2")
	go func() { w := httptest.NewRecorder(); s.putWorkspaceConfig(w, r); second <- w }()
	close(finish)
	for _, ch := range []chan *httptest.ResponseRecorder{first, second} {
		w := <-ch
		if w.Code != 200 {
			t.Fatalf("save=%d %s", w.Code, w.Body)
		}
	}
	tasks := installAttempts(t, s, ctx, "conveyor")
	if len(tasks) != 1 || count != 1 {
		t.Fatalf("tasks=%+v titles=%d", tasks, count)
	}
}

// The opt-in is read from the typed request the decoder produces, so case
// variants and repeated keys follow encoding/json, and the filed tasks always
// agree with the persisted repositories (component-http-api invariant 31).
func TestRepositoryRegistrationOptInFollowsTypedDecoding(t *testing.T) {
	entry := func(flag string) string {
		return `{"name":"conveyor","url":"https://github.com/owner/repo","base":"main"` + flag + `}`
	}
	yes, no := true, false
	for _, tc := range []struct {
		name string
		// body renders the request from the document JSON without repos.
		body func(document string) string
		// want is the expected opt-in when it does not depend on how the
		// decoder merges repeated objects; nil reads it from the decoder.
		want *bool
	}{
		{"lowercase", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true`)+`]`) + `}`
		}, &yes},
		{"uppercase", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"INSTALL_CONVEYOR":true`)+`]`) + `}`
		}, &yes},
		{"mixed case", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"Install_Conveyor":true`)+`]`) + `}`
		}, &yes},
		{"case varied envelope", func(d string) string {
			return `{"DOCUMENT":` + withMember(d, `"Repos":[`+entry(`,"install_conveyor":true`)+`]`) + `}`
		}, &yes},
		{"duplicate true then false", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true,"install_conveyor":false`)+`]`) + `}`
		}, &no},
		{"duplicate false then true", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":false,"Install_Conveyor":true`)+`]`) + `}`
		}, &yes},
		{"duplicate true then null", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true,"INSTALL_CONVEYOR":null`)+`]`) + `}`
		}, &no},
		{"duplicate null then true", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":null,"install_conveyor":true`)+`]`) + `}`
		}, &yes},
		{"repeated repos opted then plain", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true`)+`],"repos":[`+entry(``)+`]`) + `}`
		}, nil},
		{"repeated repos plain then opted", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(``)+`],"Repos":[`+entry(`,"install_conveyor":true`)+`]`) + `}`
		}, &yes},
		{"repeated document opted then plain", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true`)+`]`) + `,"Document":{"repos":[` + entry(``) + `]}}`
		}, nil},
		{"repeated document plain then opted", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(``)+`]`) + `,"document":{"repos":[` + entry(`,"install_conveyor":true`) + `]}}`
		}, &yes},
		{"repeated document opted then flag false", func(d string) string {
			return `{"document":` + withMember(d, `"repos":[`+entry(`,"install_conveyor":true`)+`]`) + `,"DOCUMENT":{"repos":[` + entry(`,"install_conveyor":false`) + `]}}`
		}, &no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, ctx := installationServer(t)
			body := tc.body(documentJSONWithout(t, f.record.Document))
			var typed workspaceConfigRequest
			decoder := json.NewDecoder(strings.NewReader(body))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&typed); err != nil {
				t.Fatalf("fixture does not decode: %v", err)
			}
			if len(typed.Document.Repos) != 1 {
				t.Fatalf("decoder repositories=%+v", typed.Document.Repos)
			}
			decoded := typed.Document.Repos[0].InstallEnabled()
			if tc.want != nil && decoded != *tc.want {
				t.Fatalf("decoder opt-in=%v, want %v", decoded, *tc.want)
			}
			w := putInstallationBody(t, s, f, ctx, body)
			if w.Code != 200 {
				t.Fatalf("save=%d %s", w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), "install_conveyor") || f.record.Document.Repos[0].InstallConveyor != nil {
				t.Fatalf("opt-in persisted or emitted: %s %+v", w.Body, f.record.Document.Repos)
			}
			if f.record.Document.Repos[0].Name != typed.Document.Repos[0].Name || f.record.Document.Repos[0].Base != typed.Document.Repos[0].Base {
				t.Fatalf("persisted %+v, decoder %+v", f.record.Document.Repos[0], typed.Document.Repos[0])
			}
			attempts := installAttempts(t, s, ctx, "conveyor")
			if filed := len(attempts) == 1; filed != decoded || len(attempts) > 1 {
				t.Fatalf("attempts=%+v, decoder opt-in=%v", attempts, decoded)
			}
		})
	}
	for _, value := range []string{`"yes"`, `1`, `{}`} {
		s, f, ctx := installationServer(t)
		body := `{"document":` + withMember(documentJSONWithout(t, f.record.Document), `"repos":[`+entry(`,"install_conveyor":`+value)+`]`) + `}`
		if w := putInstallationBody(t, s, f, ctx, body); w.Code != 422 || f.updates != 0 {
			t.Fatalf("install_conveyor %s: %d %s", value, w.Code, w.Body)
		}
	}
}

// The intake key bound uses the actual next attempt, so a ninth closed
// attempt can push a key past 200 characters. Only an opted-in entry is
// checked, and the refusal precedes the write.
func TestRepositoryRegistrationKeyBoundUsesNextAttempt(t *testing.T) {
	name := strings.Repeat("r", 200-len(store.RepositoryInstallKey("demo", "", 1)))
	if len(store.RepositoryInstallKey("demo", name, 9)) != 200 || len(store.RepositoryInstallKey("demo", name, 10)) != 201 {
		t.Fatal("fixture name does not sit on the boundary")
	}
	repo := map[string]any{"name": name, "url": "https://github.com/owner/repo", "base": "main"}

	s, f, ctx := installationServer(t)
	seedInstallTask(t, s, ctx, name, 9, core.TaskClosed)
	if w := saveInstallation(t, s, f, ctx, repo); w.Code != 200 || f.updates != 1 {
		t.Fatalf("omitted entry was checked: %d %s", w.Code, w.Body)
	}
	repo["install_conveyor"] = true
	w := saveInstallation(t, s, f, ctx, repo)
	assertJSONBody(t, w, 422, `{"error":"validation_failed","fields":[{"field":"repos[0].name","message":"repository install idempotency key exceeds the intake limit of 200 characters"}]}`)
	if f.updates != 1 {
		t.Fatalf("refused save wrote: updates=%d", f.updates)
	}

	s, f, ctx = installationServer(t)
	seedInstallTask(t, s, ctx, name, 8, core.TaskClosed)
	if w := saveInstallation(t, s, f, ctx, repo); w.Code != 200 {
		t.Fatalf("attempt 9 refused: %d %s", w.Code, w.Body)
	}
	attempts := installAttempts(t, s, ctx, name)
	if len(attempts) != 2 || attempts[1].Attempt != 9 {
		t.Fatalf("attempts=%+v", attempts)
	}
}

// Repositories saved under the earlier default-on rule keep their install
// tasks and file nothing more on an ordinary save; an explicit install
// action after a closed attempt adds exactly one attempt.
func TestRepositoryRegistrationLegacySavedRepositoriesFileNothing(t *testing.T) {
	s, f, ctx := installationServer(t)
	f.record.Document.Repos = []config.Repo{
		{Name: "conveyor", URL: "https://github.com/owner/conveyor", GitHub: "owner/conveyor", Base: "main", InstallConveyor: config.InstallSwitch(true)},
		{Name: "second", URL: "https://github.com/owner/second", GitHub: "owner/second", Base: "trunk", InstallConveyor: config.InstallSwitch(true)},
		{Name: "third", URL: "https://github.com/owner/third", GitHub: "owner/third", Base: "main", InstallConveyor: config.InstallSwitch(true)},
	}
	closed := seedInstallTask(t, s, ctx, "conveyor", 1, core.TaskClosed)
	open := seedInstallTask(t, s, ctx, "second", 1, core.TaskQueued)

	read := httptest.NewRecorder()
	s.getWorkspaceConfig(read, httptest.NewRequest(http.MethodGet, "/config", nil).WithContext(ctx))
	if read.Code != 200 || strings.Contains(read.Body.String(), "install_conveyor") {
		t.Fatalf("read=%d %s", read.Code, read.Body)
	}
	var response struct {
		Document json.RawMessage `json:"document"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w := putInstallationBody(t, s, f, ctx, `{"document":`+string(response.Document)+`}`); w.Code != 200 {
		t.Fatalf("save read document=%d %s", w.Code, w.Body)
	}
	for repo, want := range map[string][]string{"conveyor": {closed.ID}, "second": {open.ID}, "third": nil} {
		attempts := installAttempts(t, s, ctx, repo)
		var got []string
		for _, attempt := range attempts {
			got = append(got, attempt.TaskID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s attempts=%v, want %v", repo, got, want)
		}
	}
	for _, task := range []core.Task{closed, open} {
		current, err := s.Store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State != task.State || current.IntakeKey != task.IntakeKey {
			t.Fatalf("legacy task changed: %+v", current)
		}
	}

	w := postInstall(t, s, ctx, "conveyor", "")
	attempts := installAttempts(t, s, ctx, "conveyor")
	if len(attempts) != 2 || attempts[1].Attempt != 2 {
		t.Fatalf("retry attempts=%+v", attempts)
	}
	assertJSONBody(t, w, 201, `{"install_task":{"id":"`+attempts[1].TaskID+`","state":"queued"}}`)
	w = postInstall(t, s, ctx, "second", "")
	assertJSONBody(t, w, 409, `{"error":"repository_install_exists","message":"An install task for this repository is open or merged.","install_task":{"id":"`+open.ID+`","state":"queued"}}`)
}

// POST /v1/workspace/repositories/{name}/install answers each outcome with
// the exact wire object the dashboard reads (req-repository-onboarding
// AC-3.3, AC-3.5, AC-3.6; component-http-api invariants 33 and 35).
func TestRepositoryInstallActionOutcomes(t *testing.T) {
	t.Run("201 fresh uses saved repository and actor", func(t *testing.T) {
		s, f, ctx := installationServer(t)
		f.record.Document.Repos = []config.Repo{{Name: "conveyor", URL: "https://github.com/owner/conveyor", GitHub: "owner/conveyor", Base: "develop"}}
		// A body cannot choose the repository, base, or actor.
		w := postInstall(t, s, ctx, "conveyor", `{"name":"other","base":"evil","actor":"intruder","repo":"other"}`)
		attempts := installAttempts(t, s, ctx, "conveyor")
		if len(attempts) != 1 || attempts[0].Attempt != 1 {
			t.Fatalf("attempts=%+v", attempts)
		}
		assertJSONBody(t, w, 201, `{"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
		task, err := s.Store.GetTask(ctx, attempts[0].TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Repo != "conveyor" || task.BaseBranch != "develop" || task.Source != core.RepositoryRegistrationSource || task.IntakeKey != "repo-install-demo-conveyor-1" || task.RepositoryInstallAttempt != 1 || task.NextStage != core.StageTriage || task.State != core.TaskQueued || task.Assignee != nil {
			t.Fatalf("task=%+v", task)
		}
		assertInstallBody(t, task, "conveyor", "develop")
		events, err := s.Store.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) == 0 || events[0].Kind != "task.created" || events[0].ActorID != "registrar" {
			t.Fatalf("events=%+v", events)
		}
		if f.updates != 0 {
			t.Fatalf("install action wrote configuration: updates=%d", f.updates)
		}
		if other := installAttempts(t, s, ctx, "other"); len(other) != 0 {
			t.Fatalf("body chose a repository: %+v", other)
		}
	})
	t.Run("201 retry after closed", func(t *testing.T) {
		s, _, ctx := installationServer(t)
		first := postInstall(t, s, ctx, "conveyor", "")
		if first.Code != 201 {
			t.Fatalf("first=%d %s", first.Code, first.Body)
		}
		attempts := installAttempts(t, s, ctx, "conveyor")
		if _, err := taskops.New(s.Store).Cancel(ctx, core.Intervention{TaskID: attempts[0].TaskID, Action: core.InterventionCancel, ReasonCode: "operator_cancel"}); err != nil {
			t.Fatal(err)
		}
		w := postInstall(t, s, ctx, "conveyor", "")
		attempts = installAttempts(t, s, ctx, "conveyor")
		if len(attempts) != 2 || attempts[0].State != core.TaskClosed || attempts[1].Attempt != 2 {
			t.Fatalf("attempts=%+v", attempts)
		}
		assertJSONBody(t, w, 201, `{"install_task":{"id":"`+attempts[1].TaskID+`","state":"queued"}}`)
		task, err := s.Store.GetTask(ctx, attempts[1].TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.IntakeKey != "repo-install-demo-conveyor-2" {
			t.Fatalf("key=%q", task.IntakeKey)
		}
	})
	t.Run("409 open", func(t *testing.T) {
		s, _, ctx := installationServer(t)
		if w := postInstall(t, s, ctx, "conveyor", ""); w.Code != 201 {
			t.Fatalf("first=%d %s", w.Code, w.Body)
		}
		attempts := installAttempts(t, s, ctx, "conveyor")
		w := postInstall(t, s, ctx, "conveyor", "")
		assertJSONBody(t, w, 409, `{"error":"repository_install_exists","message":"An install task for this repository is open or merged.","install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
		if after := installAttempts(t, s, ctx, "conveyor"); len(after) != 1 {
			t.Fatalf("refusal filed: %+v", after)
		}
	})
	t.Run("409 merged", func(t *testing.T) {
		s, _, ctx := installationServer(t)
		seedInstallTask(t, s, ctx, "conveyor", 1, core.TaskClosed)
		merged := seedInstallTask(t, s, ctx, "conveyor", 2, core.TaskMerged)
		w := postInstall(t, s, ctx, "conveyor", "")
		assertJSONBody(t, w, 409, `{"error":"repository_install_exists","message":"An install task for this repository is open or merged.","install_task":{"id":"`+merged.ID+`","state":"merged"}}`)
		if after := installAttempts(t, s, ctx, "conveyor"); len(after) != 2 {
			t.Fatalf("refusal filed: %+v", after)
		}
	})
	t.Run("404 unknown repository", func(t *testing.T) {
		s, _, ctx := installationServer(t)
		w := postInstall(t, s, ctx, "missing", "")
		assertJSONBody(t, w, 404, `{"error":"repository_not_found","message":"The repository is not registered in this workspace."}`)
		tasks, err := s.Store.ListTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 0 {
			t.Fatalf("tasks=%+v", tasks)
		}
	})
	t.Run("422 next attempt key overflow", func(t *testing.T) {
		s, f, ctx := installationServer(t)
		name := strings.Repeat("r", 200-len(store.RepositoryInstallKey("demo", "", 1)))
		f.record.Document.Repos = []config.Repo{{Name: name, URL: "https://github.com/owner/repo", GitHub: "owner/repo", Base: "main"}}
		seedInstallTask(t, s, ctx, name, 9, core.TaskClosed)
		w := postInstall(t, s, ctx, name, "")
		assertJSONBody(t, w, 422, `{"error":"validation_failed","fields":[{"field":"name","message":"repository install idempotency key exceeds the intake limit of 200 characters"}]}`)
		if after := installAttempts(t, s, ctx, name); len(after) != 1 {
			t.Fatalf("refusal filed: %+v", after)
		}
	})
	t.Run("intake failure uses the ordinary intake answer", func(t *testing.T) {
		s, _, ctx := installationServer(t)
		s.GenerateTaskTitle = nil
		w := postInstall(t, s, ctx, "conveyor", "")
		if w.Code < 400 || installAttempts(t, s, ctx, "conveyor") != nil {
			t.Fatalf("failed intake=%d %s", w.Code, w.Body)
		}
	})
}

// workspaceConfigStores serves one fake configuration per workspace, so a
// routed request reads only its own workspace's saved document.
type workspaceConfigStores map[string]*fakeWorkspaceConfigStore

func (m workspaceConfigStores) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	id, _ := store.WorkspaceFromContext(ctx)
	if f, ok := m[id]; ok {
		return f.WorkspaceConfig(ctx)
	}
	return config.VersionedDocument{}, store.ErrNotFound
}

func (m workspaceConfigStores) UpdateWorkspaceConfig(ctx context.Context, expected int64, next *config.Config) (config.UpdateReceipt, error) {
	id, _ := store.WorkspaceFromContext(ctx)
	if f, ok := m[id]; ok {
		return f.UpdateWorkspaceConfig(ctx, expected, next)
	}
	return config.UpdateReceipt{}, store.ErrNotFound
}

// The install action is mounted in the named-capability class: it needs
// manage_workspace, a dashboard session needs CSRF and origin proof, and the
// lookup is scoped to the request's workspace (component-http-api invariant
// 33).
func TestRepositoryInstallActionRouteAdmission(t *testing.T) {
	members := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}, {ID: "beta"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"viewer":     {"alpha": core.WorkspaceRoleViewer},
			"maintainer": {"alpha": core.WorkspaceRoleMaintainer},
			"operator":   {"alpha": core.WorkspaceRoleOperator, "beta": core.WorkspaceRoleOperator},
		},
	}
	alpha := contextualWorkspaceDocument()
	alpha.Workspace = "alpha"
	alpha.Repos = []config.Repo{{Name: "app", URL: "https://github.com/owner/app", GitHub: "owner/app", Base: "main"}}
	beta := contextualWorkspaceDocument()
	beta.Workspace = "beta"
	beta.Repos = []config.Repo{{Name: "other", URL: "https://github.com/owner/other", GitHub: "owner/other", Base: "main"}}
	configs := workspaceConfigStores{
		"alpha": {record: config.VersionedDocument{Document: alpha, Version: 1}},
		"beta":  {record: config.VersionedDocument{Document: beta, Version: 1}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = members, members
	verifier := staticCredentialVerifier{}
	for user := range members.roles {
		verifier[user+"-token"] = core.AuthenticatedCredential{ID: "pat_" + user, OwnerUserID: user, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	}
	server.Credentials = verifier
	server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "session_operator", OwnerUserID: "operator", Kind: core.CredentialUser,
		Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession,
	}}
	server.Deployment = &config.Config{Workspace: "alpha", Database: config.Database{Backend: "memory"}}
	server.ConfigStore = configs
	server.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		id, _ := store.WorkspaceFromContext(ctx)
		document := configs[id].record.Document
		return &config.Config{Workspace: id, Repos: document.Repos, Execution: document.Execution}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Install Conveyor", nil }
	handler := server.Handler()
	call := func(workspace, repo, bearer string, session map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		members.capabilityCalls = nil
		request := httptest.NewRequest(http.MethodPost, "/v1/workspace/repositories/"+repo+"/install?workspace_id="+workspace, nil)
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		if session != nil {
			request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
			for key, value := range session {
				request.Header.Set(key, value)
			}
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	alphaCtx := store.WithWorkspace(t.Context(), "alpha")
	betaCtx := store.WithWorkspace(t.Context(), "beta")
	listed := func(ctx context.Context, repo string) []core.RepositoryInstallTask {
		t.Helper()
		attempts, err := server.Store.ListRepositoryInstallTasks(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return attempts
	}

	for _, user := range []string{"viewer", "maintainer"} {
		response := call("alpha", "app", user+"-token", nil)
		if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("%s install status=%d body=%q", user, response.Code, response.Body.String())
		}
		if len(members.capabilityCalls) == 0 || members.capabilityCalls[len(members.capabilityCalls)-1] != core.CapabilityManageWorkspace {
			t.Fatalf("%s capability calls=%v", user, members.capabilityCalls)
		}
	}
	if response := call("alpha", "app", "", nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d body=%q", response.Code, response.Body.String())
	}
	for proof, headers := range map[string]map[string]string{
		"missing CSRF":   {"Origin": "http://example.com"},
		"foreign origin": {"X-Conveyor-CSRF": "1", "Origin": "http://attacker.test"},
	} {
		if response := call("alpha", "app", "", headers); response.Code != http.StatusForbidden {
			t.Fatalf("session %s status=%d body=%q", proof, response.Code, response.Body.String())
		}
	}
	if attempts := listed(alphaCtx, "app"); len(attempts) != 0 {
		t.Fatalf("refused calls filed: %+v", attempts)
	}

	// The saved repository of one workspace is not found in another.
	response := call("beta", "app", "operator-token", nil)
	assertJSONBody(t, response, 404, `{"error":"repository_not_found","message":"The repository is not registered in this workspace."}`)

	response = call("alpha", "app", "", map[string]string{"X-Conveyor-CSRF": "1", "Origin": "http://example.com"})
	attempts := listed(alphaCtx, "app")
	if len(attempts) != 1 {
		t.Fatalf("alpha attempts=%+v", attempts)
	}
	assertJSONBody(t, response, 201, `{"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
	task, err := server.Store.GetTask(alphaCtx, attempts[0].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Workspace != "alpha" || task.IntakeKey != "repo-install-alpha-app-1" {
		t.Fatalf("task=%+v", task)
	}

	// An open alpha task does not block the same repository name in beta.
	configs["beta"].record.Document.Repos = append(configs["beta"].record.Document.Repos, config.Repo{Name: "app", URL: "https://github.com/owner/app", GitHub: "owner/app", Base: "trunk"})
	response = call("beta", "app", "operator-token", nil)
	betaAttempts := listed(betaCtx, "app")
	if len(betaAttempts) != 1 {
		t.Fatalf("beta attempts=%+v", betaAttempts)
	}
	assertJSONBody(t, response, 201, `{"install_task":{"id":"`+betaAttempts[0].TaskID+`","state":"queued"}}`)
	betaTask, err := server.Store.GetTask(betaCtx, betaAttempts[0].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if betaTask.Workspace != "beta" || betaTask.BaseBranch != "trunk" || betaTask.IntakeKey != "repo-install-beta-app-1" {
		t.Fatalf("beta task=%+v", betaTask)
	}
	if attempts := listed(alphaCtx, "app"); len(attempts) != 1 {
		t.Fatalf("beta install changed alpha: %+v", attempts)
	}
	response = call("alpha", "app", "operator-token", nil)
	assertJSONBody(t, response, 409, `{"error":"repository_install_exists","message":"An install task for this repository is open or merged.","install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
}

type installLabel struct{}

func withInstallLabel(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, installLabel{}, label)
}

func installLabelOf(ctx context.Context) string {
	label, _ := ctx.Value(installLabel{}).(string)
	return label
}

// installTrace records, in order, what each labeled request did under the
// repository registration lock.
type installTrace struct {
	mu        sync.Mutex
	events    []string
	attempted map[string]chan struct{}
}

func (r *installTrace) record(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *installTrace) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// lockTracingStore records each lock attempt, entry, and exit by request
// label and signals the label's attempted channel before it waits.
type lockTracingStore struct {
	store.Store
	trace *installTrace
}

func (s lockTracingStore) WithTaskSideEffectLock(ctx context.Context, key string, fn func(context.Context) error) error {
	label := installLabelOf(ctx)
	s.trace.record("lock-attempt:" + label + ":" + key)
	if signal, ok := s.trace.attempted[label]; ok {
		close(signal)
	}
	return s.Store.WithTaskSideEffectLock(ctx, key, func(locked context.Context) error {
		s.trace.record("lock-enter:" + label)
		err := fn(locked)
		s.trace.record("lock-exit:" + label)
		return err
	})
}

type tracingConfigStore struct {
	*fakeWorkspaceConfigStore
	trace    *installTrace
	onUpdate func(context.Context)
}

func (s tracingConfigStore) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	s.trace.record("read:" + installLabelOf(ctx))
	return s.fakeWorkspaceConfigStore.WorkspaceConfig(ctx)
}

func (s tracingConfigStore) UpdateWorkspaceConfig(ctx context.Context, expected int64, next *config.Config) (config.UpdateReceipt, error) {
	s.trace.record("update:" + installLabelOf(ctx))
	if s.onUpdate != nil {
		s.onUpdate(ctx)
	}
	return s.fakeWorkspaceConfigStore.UpdateWorkspaceConfig(ctx, expected, next)
}

func awaitSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock guard: %s did not happen", what)
	}
}

func awaitResponse(t *testing.T, done <-chan *httptest.ResponseRecorder, what string) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case w := <-done:
		return w
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock guard: %s did not finish", what)
	}
	return nil
}

func assertOrder(t *testing.T, events []string, ordered ...string) {
	t.Helper()
	last := -1
	for _, want := range ordered {
		index := -1
		for i, event := range events {
			if event == want {
				index = i
				break
			}
		}
		if index < 0 || index < last {
			t.Fatalf("event %q is missing or out of order in %v", want, events)
		}
		last = index
	}
}

func tracedInstallationServer(t *testing.T) (*Server, *fakeWorkspaceConfigStore, *tracingConfigStore, *installTrace, context.Context) {
	t.Helper()
	s, f, ctx := installationServer(t)
	trace := &installTrace{attempted: map[string]chan struct{}{}}
	s.Store = lockTracingStore{Store: s.Store, trace: trace}
	traced := &tracingConfigStore{fakeWorkspaceConfigStore: f, trace: trace}
	s.ConfigStore = traced
	return s, f, traced, trace, ctx
}

// PUT /v1/workspace/config and the install action take one workspace lock,
// so neither interleaves with the other's configuration write and intake
// (component-http-api invariant 34).
func TestRepositoryInstallActionSerializesWithConfigurationSave(t *testing.T) {
	t.Run("save holds the lock while the install action waits", func(t *testing.T) {
		s, f, traced, trace, ctx := tracedInstallationServer(t)
		entered, release := make(chan struct{}), make(chan struct{})
		traced.onUpdate = func(ctx context.Context) {
			if installLabelOf(ctx) == "put" {
				close(entered)
				<-release
			}
		}
		s.GenerateTaskTitle = func(ctx context.Context, task core.Task) (string, error) {
			trace.record("intake:" + installLabelOf(ctx) + ":" + task.Repo)
			return "Install Conveyor", nil
		}
		trace.attempted["post"] = make(chan struct{})
		put := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			put <- saveInstallation(t, s, f, withInstallLabel(ctx, "put"),
				map[string]any{"name": "conveyor", "url": "https://example.com/conveyor", "base": "develop"},
				map[string]any{"name": "fresh", "url": "https://example.com/fresh", "base": "main", "install_conveyor": true})
		}()
		awaitSignal(t, entered, "the save's configuration write")
		post := make(chan *httptest.ResponseRecorder, 1)
		go func() { post <- postInstall(t, s, withInstallLabel(ctx, "post"), "conveyor", "") }()
		awaitSignal(t, trace.attempted["post"], "the install action's lock attempt")
		for _, event := range trace.snapshot() {
			if event == "lock-enter:post" || event == "read:post" {
				t.Fatalf("install action entered while the save held the lock: %v", trace.snapshot())
			}
		}
		close(release)
		saved := awaitResponse(t, put, "the save")
		installed := awaitResponse(t, post, "the install action")
		if saved.Code != 200 {
			t.Fatalf("save=%d %s", saved.Code, saved.Body)
		}
		events := trace.snapshot()
		assertOrder(t, events, "lock-attempt:put:repository-registration", "lock-enter:put", "update:put", "intake:put:fresh", "lock-exit:put", "lock-enter:post", "read:post", "intake:post:conveyor", "lock-exit:post")
		assertOrder(t, events, "update:put", "lock-attempt:post:repository-registration", "lock-exit:put")
		attempts := installAttempts(t, s, ctx, "conveyor")
		if len(attempts) != 1 {
			t.Fatalf("conveyor attempts=%+v", attempts)
		}
		assertJSONBody(t, installed, 201, `{"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
		task, err := s.Store.GetTask(ctx, attempts[0].TaskID)
		if err != nil {
			t.Fatal(err)
		}
		// The install action read the base the save wrote.
		if task.BaseBranch != "develop" || f.record.Document.Repos[0].Base != "develop" {
			t.Fatalf("task base=%q saved=%+v", task.BaseBranch, f.record.Document.Repos)
		}
		if fresh := installAttempts(t, s, ctx, "fresh"); len(fresh) != 1 {
			t.Fatalf("fresh attempts=%+v", fresh)
		}
	})
	t.Run("install action holds the lock while the save waits", func(t *testing.T) {
		s, f, _, trace, ctx := tracedInstallationServer(t)
		entered, release := make(chan struct{}), make(chan struct{})
		s.GenerateTaskTitle = func(ctx context.Context, task core.Task) (string, error) {
			trace.record("intake:" + installLabelOf(ctx) + ":" + task.Repo)
			if installLabelOf(ctx) == "post" {
				close(entered)
				<-release
			}
			return "Install Conveyor", nil
		}
		trace.attempted["put"] = make(chan struct{})
		post := make(chan *httptest.ResponseRecorder, 1)
		go func() { post <- postInstall(t, s, withInstallLabel(ctx, "post"), "conveyor", "") }()
		awaitSignal(t, entered, "the install action's intake")
		put := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			put <- saveInstallation(t, s, f, withInstallLabel(ctx, "put"),
				map[string]any{"name": "conveyor", "url": "https://example.com/conveyor", "base": "develop", "install_conveyor": true})
		}()
		awaitSignal(t, trace.attempted["put"], "the save's lock attempt")
		for _, event := range trace.snapshot() {
			if event == "lock-enter:put" || event == "update:put" {
				t.Fatalf("save entered while the install action held the lock: %v", trace.snapshot())
			}
		}
		close(release)
		installed := awaitResponse(t, post, "the install action")
		saved := awaitResponse(t, put, "the save")
		events := trace.snapshot()
		assertOrder(t, events, "lock-enter:post", "read:post", "intake:post:conveyor", "lock-exit:post", "lock-enter:put", "update:put", "lock-exit:put")
		assertOrder(t, events, "intake:post:conveyor", "lock-attempt:put:repository-registration", "lock-exit:post")
		attempts := installAttempts(t, s, ctx, "conveyor")
		if len(attempts) != 1 {
			t.Fatalf("attempts=%+v", attempts)
		}
		assertJSONBody(t, installed, 201, `{"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}}`)
		if saved.Code != 200 || !strings.Contains(saved.Body.String(), `"install_task":{"id":"`+attempts[0].TaskID+`","state":"queued"}`) {
			t.Fatalf("save=%d %s", saved.Code, saved.Body)
		}
		for _, event := range events {
			if event == "intake:put:conveyor" {
				t.Fatalf("save filed a second task: %v", events)
			}
		}
		task, err := s.Store.GetTask(ctx, attempts[0].TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.BaseBranch != "main" || f.record.Document.Repos[0].Base != "develop" {
			t.Fatalf("task base=%q saved=%+v", task.BaseBranch, f.record.Document.Repos)
		}
	})
}

// TestAdmissionInstall files the same install task in two workspaces with
// opposite defaults. Each task takes the default of its own workspace, so the
// request that files it states no plan state, plan, approval or assignee.
func TestAdmissionInstall(t *testing.T) {
	s, f, ctx := installationServer(t)
	defaults := map[string]config.ExecutionPolicy{
		"demo":  {DefaultPlanState: string(core.PlanNeeded), MergeApproval: true},
		"other": {DefaultPlanState: string(core.PlanNotRequired), MergeApproval: false},
	}
	s.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		return &config.Config{Workspace: workspace, Repos: f.record.Document.Repos, Execution: defaults[workspace]}, nil
	}
	read := func(ctx context.Context, id string) (core.Task, bool) {
		t.Helper()
		task, err := s.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		_, planned, err := s.Store.GetLatestSpecVersion(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return task, planned
	}
	for workspace, policy := range defaults {
		ctx := store.WithWorkspace(ctx, workspace)
		if w := postInstall(t, s, ctx, "conveyor", ""); w.Code != http.StatusCreated {
			t.Fatalf("%s: install=%d %s", workspace, w.Code, w.Body)
		}
		attempts := installAttempts(t, s, ctx, "conveyor")
		if len(attempts) != 1 {
			t.Fatalf("%s: attempts=%+v, want its own one", workspace, attempts)
		}
		task, planned := read(ctx, attempts[0].TaskID)
		if string(task.PlanState) != policy.DefaultPlanState || task.SpecApproval != (task.PlanState == core.PlanNeeded) || task.MergeApproval != policy.MergeApproval {
			t.Fatalf("%s: plan state %q, plan approval %t and merge approval %t, want the workspace's own default %+v", workspace, task.PlanState, task.SpecApproval, task.MergeApproval, policy)
		}
		if planned || task.Assignee != nil {
			t.Fatalf("%s: the task has a plan=%t and assignee %+v, want neither", workspace, planned, task.Assignee)
		}
		if task.Workspace != workspace || task.Source != core.RepositoryRegistrationSource || task.BaseBranch != "main" {
			t.Fatalf("%s: task=%+v", workspace, task)
		}
		assertInstallBody(t, task, "conveyor", "main")
	}
	// A task that has a plan and an assignee shows both through the same reads.
	control := core.Task{ID: "control", Workspace: "demo", Repo: "conveyor", State: core.TaskQueued, PlanState: core.PlanAwaitingApproval,
		IntakePlan: &core.IntakePlan{Content: fa2ddePlan}, Assignee: &core.TaskAssignee{UserID: "registrar"}}
	if err := s.Store.CreateTask(ctx, control); err != nil {
		t.Fatal(err)
	}
	if task, planned := read(ctx, "control"); !planned || task.Assignee == nil {
		t.Fatalf("the control shows a plan=%t and assignee %+v, want both", planned, task.Assignee)
	}
}
