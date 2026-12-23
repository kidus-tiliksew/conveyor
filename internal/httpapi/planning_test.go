package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func TestPlanningHTTPAttachmentWithoutRequirementHasDurableSessionOwner(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Planning = &planning.Service{
		Store: st, Agent: planningHTTPAgent{output: `{"response_text":"Attachment received.","tool_calls":[]}`},
		Model: "planner", Prompt: planningHTTPPrompt,
	}
	handler := server.Handler()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-no-requirement"})
	if err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "brief.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte("durable planning context")); err != nil {
		t.Fatal(err)
	}
	if err = form.WriteField("planning_session_id", session.ID); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	upload := httptest.NewRequest(http.MethodPost, "/v1/artifacts", &body)
	upload.Header.Set("Authorization", "Bearer token")
	upload.Header.Set("Content-Type", form.FormDataContentType())
	uploadResponse := httptest.NewRecorder()
	handler.ServeHTTP(uploadResponse, upload)
	if uploadResponse.Code != http.StatusCreated {
		t.Fatalf("upload status=%d body=%s", uploadResponse.Code, uploadResponse.Body.String())
	}
	var artifact core.Artifact
	if err = json.Unmarshal(uploadResponse.Body.Bytes(), &artifact); err != nil {
		t.Fatal(err)
	}
	if artifact.PlanningSessionID != session.ID || artifact.RequirementID != "" || artifact.TaskID != "" {
		t.Fatalf("artifact owner=%+v", artifact)
	}

	chatBody := fmt.Sprintf(`{"message":{"role":"user","parts":[{"type":"text","text":"Use this file."},{"type":"file","artifactId":%q,"filename":"brief.txt","mediaType":"text/plain"}]}}`, artifact.ID)
	chat := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages", strings.NewReader(chatBody))
	chat.Header.Set("Authorization", "Bearer token")
	chatResponse := httptest.NewRecorder()
	handler.ServeHTTP(chatResponse, chat)
	if chatResponse.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", chatResponse.Code, chatResponse.Body.String())
	}

	listed, err := st.ListArtifacts(ctx)
	if err != nil || len(listed) != 1 || listed[0].PlanningSessionID != session.ID {
		t.Fatalf("listed artifacts=%+v err=%v", listed, err)
	}
	restored, content, err := st.GetArtifactForPlanningSession(ctx, artifact.ID, session.ID)
	if err != nil || restored.PlanningSessionID != session.ID || string(content) != "durable planning context" {
		t.Fatalf("restored artifact=%+v content=%q err=%v", restored, content, err)
	}

	other, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-other"})
	if err != nil {
		t.Fatal(err)
	}
	foreignChat := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+other.ID+"/messages", strings.NewReader(chatBody))
	foreignChat.Header.Set("Authorization", "Bearer token")
	foreignResponse := httptest.NewRecorder()
	handler.ServeHTTP(foreignResponse, foreignChat)
	if foreignResponse.Code != http.StatusBadRequest || !strings.Contains(foreignResponse.Body.String(), "is not owned") {
		t.Fatalf("foreign attachment status=%d body=%s", foreignResponse.Code, foreignResponse.Body.String())
	}
}

func TestPlanningHTTPAbandonPersistsReason(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-abandon-reason"})
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err = tw.WriteHeader(&tar.Header{Name: "root/file", Mode: 0600, Size: 4}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte("data"))
	tw.Close()
	gz.Close()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			http.Error(w, "auth", 401)
			return
		}
		w.Write(archive.Bytes())
	}))
	defer fixture.Close()
	manager := gitx.NewManager(github.NewSnapshotClient(fixture.Client(), fixture.URL), 0)
	manager.Root = filepath.Join(t.TempDir(), "snapshots")
	snapshot, err := manager.OpenSnapshot(github.WithCredential(ctx, "fixture", "test"), "demo", session.ID, "https://github.com/owner/repo", strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Planning = &planning.Service{Store: st, Git: manager}
	server.Workspace, server.BearerToken = "demo", "token"
	request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/abandon", strings.NewReader(`{"reason":"No longer needed"}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("abandon status=%d body=%s", response.Code, response.Body.String())
	}
	if _, statErr := os.Stat(snapshot.Repository); !os.IsNotExist(statErr) {
		t.Fatalf("abandoned snapshot remains: %v", statErr)
	}
	events, err := st.(interface {
		ListPlanningSessionEvents(context.Context, string) ([]core.Event, error)
	}).ListPlanningSessionEvents(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "planning_session.abandoned" && strings.Contains(string(event.Payload), `"reason":"No longer needed"`) {
			return
		}
	}
	t.Fatalf("abandon reason missing from events=%+v", events)
}

const planningHTTPPrompt = "test planning role"

type planningHTTPAgent struct {
	output string
}

type blockingPlanningHTTPAgent struct {
	started chan struct{}
	release chan struct{}
}

func (a *blockingPlanningHTTPAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	close(a.started)
	<-a.release
	return inprocess.Result{Output: `{"response_text":"First run complete.","tool_calls":[]}`}, nil
}

type failingPlanningHTTPAgent struct{}

func (failingPlanningHTTPAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	return inprocess.Result{}, errors.New("git cat-file secret-path: private stderr diagnostic")
}

func (a planningHTTPAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	return inprocess.Result{Output: a.output}, nil
}

func TestPlanningHTTPStreamsAISDKProtocolAndRestoresDurableMessages(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Planning = &planning.Service{
		Store: st, Agent: planningHTTPAgent{
			output: `{"response_text":"Tell me the target repository.","tool_calls":[]}`,
		},
		Model: "planner", Prompt: planningHTTPPrompt,
	}
	handler := server.Handler()

	create := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions",
		strings.NewReader(`{"title":"Plan retries"}`))
	create.Header.Set("Authorization", "Bearer token")
	createdResponse := httptest.NewRecorder()
	handler.ServeHTTP(createdResponse, create)
	if createdResponse.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", createdResponse.Code, createdResponse.Body.String())
	}
	var session struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &session); err != nil || session.ID == "" {
		t.Fatalf("created session=%+v err=%v", session, err)
	}

	chat := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages",
		strings.NewReader(`{"message":{"role":"user","parts":[{"type":"text","text":"Plan a bounded retry policy."}]}}`))
	chat.Header.Set("Authorization", "Bearer token")
	stream := httptest.NewRecorder()
	handler.ServeHTTP(stream, chat)
	if stream.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", stream.Code, stream.Body.String())
	}
	if got := stream.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("content-type=%q", got)
	}
	if got := stream.Header().Get("X-Vercel-AI-UI-Message-Stream"); got != "v1" {
		t.Fatalf("protocol header=%q", got)
	}
	body := stream.Body.String()
	for _, marker := range []string{
		`"type":"start"`, `"type":"start-step"`, `"type":"text-start"`,
		`"type":"text-delta"`, `"type":"text-end"`, `"type":"finish-step"`,
		`"type":"finish"`, "data: [DONE]",
	} {
		if !strings.Contains(body, marker) {
			t.Errorf("stream missing %q:\n%s", marker, body)
		}
	}

	restore := httptest.NewRequest(http.MethodGet, "/v1/planning-sessions/"+session.ID+"/messages", nil)
	authenticatedMemoryRead(server, restore)
	restoredResponse := httptest.NewRecorder()
	handler.ServeHTTP(restoredResponse, restore)
	if restoredResponse.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", restoredResponse.Code, restoredResponse.Body.String())
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content string          `json:"content"`
		Parts   json.RawMessage `json:"parts"`
	}
	if err := json.Unmarshal(restoredResponse.Body.Bytes(), &messages); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].Role != "user" ||
		messages[0].Content != "Plan a bounded retry policy." ||
		messages[1].Role != "assistant" ||
		!strings.Contains(string(messages[1].Parts), `"text-delta"`) {
		t.Fatalf("restored messages=%+v", messages)
	}
}

func TestPlanningHTTPRequiresMutationAuthAndKeepsWorkspaceScope(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()

	unauthorized := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions",
		strings.NewReader(`{"title":"No auth"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, unauthorized)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}

	conflict := httptest.NewRequest(http.MethodGet, "/v1/planning-sessions?workspace_id=demo", nil)
	authenticatedMemoryRead(server, conflict)
	conflict.Header.Set("X-Workspace-ID", "other")
	conflictResponse := httptest.NewRecorder()
	handler.ServeHTTP(conflictResponse, conflict)
	if conflictResponse.Code != http.StatusBadRequest ||
		!strings.Contains(conflictResponse.Body.String(), "workspace_conflict") {
		t.Fatalf("status=%d body=%s", conflictResponse.Code, conflictResponse.Body.String())
	}
}

func TestPlanningHTTPConcurrentRunReturnsConflictBeforeSSECommit(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-http-run-claim"})
	if err != nil {
		t.Fatal(err)
	}
	agent := &blockingPlanningHTTPAgent{started: make(chan struct{}), release: make(chan struct{})}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Planning = &planning.Service{Store: st, Agent: agent, Model: "planner", Prompt: planningHTTPPrompt}
	handler := server.Handler()

	firstRequest := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages",
		strings.NewReader(`{"content":"First message"}`))
	firstRequest.Header.Set("Authorization", "Bearer token")
	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		handler.ServeHTTP(firstResponse, firstRequest)
	}()
	select {
	case <-agent.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first planning run did not reach the model")
	}

	secondRequest := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages",
		strings.NewReader(`{"content":"Competing message"}`))
	secondRequest.Header.Set("Authorization", "Bearer token")
	secondResponse := httptest.NewRecorder()
	handler.ServeHTTP(secondResponse, secondRequest)
	if secondResponse.Code != http.StatusConflict ||
		strings.Contains(secondResponse.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("second response status=%d headers=%v body=%s",
			secondResponse.Code, secondResponse.Header(), secondResponse.Body.String())
	}
	close(agent.release)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first planning run did not finish")
	}
	if firstResponse.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", firstResponse.Code, firstResponse.Body.String())
	}
	messages, err := st.ListPlanningMessages(ctx, session.ID)
	if err != nil || len(messages) != 2 || messages[0].Content != "First message" {
		t.Fatalf("serialized messages=%+v err=%v", messages, err)
	}
}

func TestPlanningHTTPRedactsInternalRunErrors(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-http-redaction"})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Planning = &planning.Service{Store: st, Agent: failingPlanningHTTPAgent{}, Model: "planner", Prompt: planningHTTPPrompt}
	request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages",
		strings.NewReader(`{"content":"Trigger internal failure"}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Planning request failed") ||
		strings.Contains(response.Body.String(), "secret-path") || strings.Contains(response.Body.String(), "private stderr") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

// A failed turn shows a forge permission failure's own text, which names the
// repository and the remedy, and keeps the generic text for every other failure
// (req-delivery-and-forge AC-1.4, AC-1.8; component-planning invariant 20).
func TestPlanningHTTPTurnFailureText(t *testing.T) {
	const (
		generic = "Planning request failed. Please retry."
		token   = "ghs_planningfixturetoken"
		body    = "private-github-response-body"
		listAll = `{"response_text":"","tool_calls":[{"id":"call-1","name":"list_files","arguments_json":"{\"repo\":\"repo\",\"depth\":0}"}]}`
	)
	forgeAnswering := func(t *testing.T, status int, headers map[string]string) *gitx.Manager {
		t.Helper()
		forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for name, value := range headers {
				w.Header().Set(name, value)
			}
			w.WriteHeader(status)
			fmt.Fprint(w, body+" "+token)
		}))
		t.Cleanup(forge.Close)
		manager := gitx.NewManager(github.NewSnapshotClient(forge.Client(), forge.URL), 0)
		manager.Root = filepath.Join(t.TempDir(), "snapshots")
		return manager
	}
	withToken := func(ctx context.Context, _ string) (context.Context, error) {
		return github.WithCredential(ctx, token, github.AppIdentity("demo")), nil
	}
	for _, test := range []struct {
		name       string
		git        func(*testing.T) *gitx.Manager
		credential func(context.Context, string) (context.Context, error)
		agent      inprocess.Agent
		want       []string
	}{
		{
			name:  "no connected App names the repository and remedy",
			git:   func(*testing.T) *gitx.Manager { return gitx.NewManager(nil, 0) },
			agent: planningHTTPAgent{output: listAll},
			want:  []string{"workspace demo GitHub App", "planning/repo", "workspace settings"},
		},
		{
			name:       "uncovered repository names the repository and remedy",
			git:        func(t *testing.T) *gitx.Manager { return forgeAnswering(t, http.StatusNotFound, nil) },
			credential: withToken,
			agent:      planningHTTPAgent{output: listAll},
			want:       []string{"planning/repo", "workspace settings"},
		},
		{
			name:       "refused token names the repository and remedy",
			git:        func(t *testing.T) *gitx.Manager { return forgeAnswering(t, http.StatusForbidden, nil) },
			credential: withToken,
			agent:      planningHTTPAgent{output: listAll},
			want:       []string{"planning/repo", "workspace settings"},
		},
		{
			name:       "forge status failure keeps the generic text",
			git:        func(t *testing.T) *gitx.Manager { return forgeAnswering(t, http.StatusInternalServerError, nil) },
			credential: withToken,
			agent:      planningHTTPAgent{output: listAll},
			want:       []string{generic},
		},
		{
			name: "forge rate limit keeps the generic text",
			git: func(t *testing.T) *gitx.Manager {
				return forgeAnswering(t, http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"})
			},
			credential: withToken,
			agent:      planningHTTPAgent{output: listAll},
			want:       []string{generic},
		},
		{
			name:  "uncategorized failure keeps the generic text",
			git:   func(*testing.T) *gitx.Manager { return gitx.NewManager(nil, 0) },
			agent: failingPlanningHTTPAgent{},
			want:  []string{generic},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := store.NewMemory()
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-http-permission"})
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/planning/repo", Base: "main"}}}
			manager := test.git(t)
			manager.Root = filepath.Join(t.TempDir(), "snapshots")
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			server.Planning = &planning.Service{
				Store: st, Agent: test.agent, Model: "planner", Prompt: planningHTTPPrompt, Git: manager,
				CredentialContext: test.credential,
				ConfigProvider:    func(context.Context) (*config.Config, error) { return cfg, nil },
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages",
				strings.NewReader(`{"content":"Explore the repository"}`))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			text := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(text, `"type":"error"`) || !strings.HasSuffix(text, "data: [DONE]\n\n") {
				t.Fatalf("status=%d body=%s", response.Code, text)
			}
			for _, want := range test.want {
				if !strings.Contains(text, want) {
					t.Fatalf("body missing %q: %s", want, text)
				}
			}
			for _, absent := range []string{body, token, "secret-path", "private stderr", "infrastructure", "HTTP 500"} {
				if strings.Contains(text, absent) {
					t.Fatalf("body carries %q: %s", absent, text)
				}
			}
			if test.want[0] != generic && strings.Contains(text, generic) {
				t.Fatalf("permission failure kept the generic text: %s", text)
			}
		})
	}
}

// The creation route accepts the goal once and refuses an unknown one; the
// stored session carries the goal-derived provisional title.
func TestPlanningHTTPCreateDeclaresGoalAndProvisionalTitle(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()

	create := func(body string) (int, core.PlanningSession) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var session core.PlanningSession
		if response.Code == http.StatusCreated {
			if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
				t.Fatalf("decode %s: %v", response.Body.String(), err)
			}
		}
		return response.Code, session
	}

	code, drafting := create(`{"goal":"requirement"}`)
	if code != http.StatusCreated || drafting.Goal != core.PlanningGoalRequirement ||
		drafting.Title != "Drafting requirement · "+strings.TrimPrefix(drafting.ID, "session-") {
		t.Fatalf("requirement-goal create status=%d session=%+v", code, drafting)
	}
	// A second session of the same goal is told apart by its provisional title.
	code, second := create(`{"goal":"requirement"}`)
	if code != http.StatusCreated || second.Goal != core.PlanningGoalRequirement ||
		second.Title != "Drafting requirement · "+strings.TrimPrefix(second.ID, "session-") ||
		second.Title == drafting.Title {
		t.Fatalf("second requirement-goal create status=%d session=%+v, first title %q", code, second, drafting.Title)
	}
	// A caller-supplied title carries no weight: the session is named by its
	// goal and then by the artifact it produces.
	code, planning := create(`{"goal":"blueprint","title":"Bound the retry loop"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("blueprint-goal create status=%d session=%+v, want 400", code, planning)
	}
	// Omitting the goal stays compatible and reads back as open.
	code, compatible := create(`{}`)
	if code != http.StatusCreated || compatible.Goal != core.PlanningGoalOpen ||
		compatible.Title != "Exploring · "+strings.TrimPrefix(compatible.ID, "session-") {
		t.Fatalf("goal-less create status=%d session=%+v", code, compatible)
	}
	if code, _ = create(`{"goal":"epic"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown goal status=%d, want 400", code)
	}

	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	listed, err := st.ListPlanningSessions(ctx)
	if err != nil || len(listed) != 3 {
		t.Fatalf("listed=%d err=%v, want the three accepted sessions", len(listed), err)
	}
	// The goal is declared once: there is no update route for it.
	reread, err := st.GetPlanningSession(ctx, drafting.ID)
	if err != nil || reread.Goal != core.PlanningGoalRequirement {
		t.Fatalf("re-read session=%+v err=%v", reread, err)
	}
}

func TestPlanningHTTPBundlePreviewAndOperatorApproval(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	var enqueued []string
	server.OnCreate = func(_ context.Context, taskID string) { enqueued = append(enqueued, taskID) }
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	requirement, first, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-http-bundle", Title: "HTTP bundle"}, core.RequirementVersion{Content: "# HTTP bundle", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Approve a bundle."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, first.Version); err != nil {
		t.Fatal(err)
	}
	pending, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: requirement.ID, Content: "# HTTP bundle v2", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Approve a bundle atomically."}}})
	if err != nil {
		t.Fatal(err)
	}
	session, _ := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-http-bundle", Goal: core.PlanningGoalBundle})
	bundle, err := st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: "bundle-http", SessionID: session.ID, Title: "HTTP", Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: requirement.ID, Version: pending.Version}}, Tasks: []core.PlanningBundleTask{{MemberID: "task", Title: "Task", Body: "Body", Repo: "conveyor", Context: core.PlanningBundleTaskContext{RequirementIDs: []string{requirement.ID}}}}})
	if err != nil {
		t.Fatal(err)
	}

	preview := httptest.NewRecorder()
	server.Handler().ServeHTTP(preview, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/planning-bundles", nil)))
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), bundle.ID) || !strings.Contains(preview.Body.String(), `"status":"pending"`) {
		t.Fatalf("preview status=%d body=%s", preview.Code, preview.Body.String())
	}
	approve := httptest.NewRequest(http.MethodPost, "/v1/planning-bundles/"+bundle.ID+"/approve", nil)
	approve.Header.Set("Authorization", "Bearer token")
	approved := httptest.NewRecorder()
	server.Handler().ServeHTTP(approved, approve)
	if approved.Code != http.StatusOK || !strings.Contains(approved.Body.String(), `"status":"approved"`) {
		t.Fatalf("approve status=%d body=%s", approved.Code, approved.Body.String())
	}
	if len(enqueued) != 1 || enqueued[0] != bundle.Tasks[0].CreatedTaskID {
		t.Fatalf("bundle enqueue callbacks=%v", enqueued)
	}
	repeated := httptest.NewRecorder()
	server.Handler().ServeHTTP(repeated, approve.Clone(approve.Context()))
	if repeated.Code != http.StatusOK || len(enqueued) != 1 {
		t.Fatalf("repeat approve status=%d enqueue callbacks=%v", repeated.Code, enqueued)
	}
	version, err := st.GetRequirementVersion(ctx, requirement.ID, pending.Version)
	if err != nil || version.Confirmed {
		t.Fatalf("approval changed document confirmation: %+v err=%v", version, err)
	}
}

func TestPlanningBundleErrorMapping(t *testing.T) {
	for name, test := range map[string]struct {
		err        error
		status     int
		code       string
		notContain string
	}{
		"validation": {err: &store.TaskContextReferenceError{Kind: "requirement", ID: "missing", Reason: "was not found in this workspace"}, status: http.StatusBadRequest, code: "invalid_bundle_context"},
		"missing":    {err: fmt.Errorf("lookup: %w", store.ErrNotFound), status: http.StatusNotFound, code: "planning_bundle_not_found"},
		"conflict":   {err: &store.PlanningBundleConflictError{Message: "planning bundle bundle-1 is approved"}, status: http.StatusConflict, code: "planning_bundle_conflict"},
		"internal":   {err: errors.New("secret pg detail"), status: http.StatusInternalServerError, code: "planning_bundle_failed", notContain: "secret pg detail"},
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writePlanningBundleError(response, test.err)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) || (test.notContain != "" && strings.Contains(response.Body.String(), test.notContain)) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPlanningHTTPFallbackRejectsUncheckedPromotions(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	document, version, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-http-promotion", Name: "Overview"}, core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: "# Retry policy\nRetry twice."})
	if err != nil {
		t.Fatal(err)
	}
	create := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	for name, body := range map[string]string{
		"missing document": `{"goal":"requirement","promotion":{"document_id":"missing","version":1,"section_anchor":"#retry-policy","target_id":"REQ-1"}}`,
		"invalid anchor":   fmt.Sprintf(`{"goal":"requirement","promotion":{"document_id":%q,"version":%d,"section_anchor":"#missing","target_id":"REQ-1"}}`, document.ID, version.Version),
		"blueprint goal":   fmt.Sprintf(`{"goal":"blueprint","promotion":{"document_id":%q,"version":%d,"section_anchor":"#retry-policy","target_id":"REQ-1"}}`, document.ID, version.Version),
	} {
		t.Run(name, func(t *testing.T) {
			response := create(body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	valid := create(fmt.Sprintf(`{"goal":"requirement","promotion":{"document_id":%q,"version":%d,"section_anchor":"#retry-policy","target_id":"REQ-1"}}`, document.ID, version.Version))
	if valid.Code != http.StatusCreated {
		t.Fatalf("valid promotion status=%d body=%s", valid.Code, valid.Body.String())
	}
	sessions, err := st.ListPlanningSessions(ctx)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("persisted sessions=%+v err=%v", sessions, err)
	}
}

// planningHistoryRoute is one paged planning list. reads is the handler's own
// store reads in order, and rows counts the rows of its answer.
type planningHistoryRoute struct {
	name  string
	path  string
	reads []string
	// empty is the complete answer of a page without rows. total is what the
	// fixture holds.
	empty func(total int) string
}

const planningHistorySession = "session-history"

var planningHistoryRoutes = []planningHistoryRoute{
	{"sessions", "/v1/planning-sessions", []string{"ListPlanningSessionPage"}, func(int) string { return "[]\n" }},
	{"messages", "/v1/planning-sessions/" + planningHistorySession + "/messages", []string{"GetPlanningSession", "ListPlanningMessagePage"}, func(int) string { return "[]\n" }},
	{"bundles", "/v1/planning-bundles", []string{"ListPlanningBundlePage"}, func(int) string { return "[]\n" }},
	{"proposals", "/v1/pending-proposals", []string{"PendingProposalsProjectionPage", "CountOperatorAttention", "ListInboxFeedbackReports"}, func(total int) string {
		return fmt.Sprintf(`{"items":[],"attention":{"task_count":0,"pending_proposal_count":%d,"operator_decisions":%d,"total":%d}}`, total, total, total) + "\n"
	}},
}

// planningHistoryProbe records the reads of the planning lists in order. fail
// names one read that returns an error, and nilRows makes each page read
// return a nil slice and the count 0.
type planningHistoryProbe struct {
	store.Store
	store.ReportStore
	fail    string
	nilRows bool
	mu      sync.Mutex
	calls   []string
}

func (p *planningHistoryProbe) record(name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, name)
	if p.fail == name {
		return errors.New(failingStoreDriverText)
	}
	return nil
}

func planningHistoryProbePage[T any](p *planningHistoryProbe, name string, read func() ([]T, int, error)) ([]T, int, error) {
	if err := p.record(name); err != nil || p.nilRows {
		return nil, 0, err
	}
	return read()
}

func (p *planningHistoryProbe) GetPlanningSession(ctx context.Context, id string) (core.PlanningSession, error) {
	if err := p.record("GetPlanningSession"); err != nil {
		return core.PlanningSession{}, err
	}
	return p.Store.GetPlanningSession(ctx, id)
}

func (p *planningHistoryProbe) ListPlanningSessionPage(ctx context.Context, page store.PageQuery) ([]core.PlanningSession, int, error) {
	return planningHistoryProbePage(p, "ListPlanningSessionPage", func() ([]core.PlanningSession, int, error) { return p.Store.ListPlanningSessionPage(ctx, page) })
}

func (p *planningHistoryProbe) ListPlanningMessagePage(ctx context.Context, id string, page store.PageQuery) ([]core.PlanningMessage, int, error) {
	return planningHistoryProbePage(p, "ListPlanningMessagePage", func() ([]core.PlanningMessage, int, error) { return p.Store.ListPlanningMessagePage(ctx, id, page) })
}

func (p *planningHistoryProbe) ListPlanningBundlePage(ctx context.Context, page store.PageQuery) ([]core.PlanningBundle, int, error) {
	return planningHistoryProbePage(p, "ListPlanningBundlePage", func() ([]core.PlanningBundle, int, error) { return p.Store.ListPlanningBundlePage(ctx, page) })
}

func (p *planningHistoryProbe) PendingProposalsProjectionPage(ctx context.Context, page store.PageQuery) ([]core.PendingProposal, int, error) {
	return planningHistoryProbePage(p, "PendingProposalsProjectionPage", func() ([]core.PendingProposal, int, error) {
		return p.Store.PendingProposalsProjectionPage(ctx, page)
	})
}

func (p *planningHistoryProbe) CountOperatorAttention(ctx context.Context) (int, error) {
	if err := p.record("CountOperatorAttention"); err != nil {
		return 0, err
	}
	return p.Store.CountOperatorAttention(ctx)
}

func (p *planningHistoryProbe) ListInboxFeedbackReports(ctx context.Context, countOnly bool) (store.FeedbackReportPage, error) {
	if err := p.record("ListInboxFeedbackReports"); err != nil {
		return store.FeedbackReportPage{}, err
	}
	return p.ReportStore.ListInboxFeedbackReports(ctx, countOnly)
}

// planningHistoryFixture is a server over seeded lists. ctx is its workspace
// and other is a second one.
type planningHistoryFixture struct {
	t          *testing.T
	st         store.Store
	reports    store.ReportStore
	ctx, other context.Context
}

func newPlanningHistoryFixture(t *testing.T) planningHistoryFixture {
	reports := store.NewVolatileBackend()
	t.Cleanup(reports.Close)
	ctx := store.WithActor(t.Context(), store.Actor{ID: "planning-history", Role: core.ActorHuman})
	return planningHistoryFixture{t: t, st: store.NewMemory(), reports: reports, ctx: store.WithWorkspace(ctx, "demo"), other: store.WithWorkspace(ctx, "other")}
}

func (f planningHistoryFixture) probe() *planningHistoryProbe {
	return &planningHistoryProbe{Store: f.st, ReportStore: f.reports}
}

func (f planningHistoryFixture) server(st store.Store) *Server {
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	return server
}

func (f planningHistoryFixture) session(ctx context.Context, id string, messages int) {
	f.t.Helper()
	if _, err := f.st.CreatePlanningSession(ctx, core.PlanningSession{ID: id, Title: "History " + id, Goal: core.PlanningGoalBundle}); err != nil {
		f.t.Fatal(err)
	}
	for seq := 1; seq <= messages; seq++ {
		if _, err := f.st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: id, Role: core.PlanningMessageUser, Content: fmt.Sprintf("%s says %d", id, seq)}); err != nil {
			f.t.Fatal(err)
		}
	}
}

// proposal stores one pending requirement, which a bundle can name.
func (f planningHistoryFixture) proposal(id string) {
	f.t.Helper()
	if _, _, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: id, Title: "History " + id}, core.RequirementVersion{Content: "# History", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f planningHistoryFixture) bundle(id string, at time.Time) {
	f.t.Helper()
	if _, err := f.st.CreatePlanningBundle(f.ctx, core.PlanningBundle{ID: id, SessionID: planningHistorySession, Title: "History " + id, CreatedAt: at,
		Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: "req-history", Version: 1}},
		Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "Task", Body: "Body", Repo: "conveyor"}}}); err != nil {
		f.t.Fatal(err)
	}
}

// seedEach stores two rows in each of the four lists.
func (f planningHistoryFixture) seedEach() {
	f.t.Helper()
	f.session(f.ctx, planningHistorySession, 2)
	f.session(f.ctx, "session-second", 0)
	f.proposal("req-history")
	f.proposal("req-second")
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f.bundle("bundle-history", at)
	f.bundle("bundle-second", at)
}

func requirePlanningHistoryPaging(t *testing.T, response *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	for i, name := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
		var values []string
		if want != nil {
			values = want[i : i+1]
		}
		if got := response.Result().Header.Values(name); !slices.Equal(got, values) {
			t.Fatalf("%s = %q, want %q", name, got, values)
		}
	}
}

// TestPlanningHistoryPages proves the default page of the three planning
// arrays: 101 rows answer 100 with the count 101, and limit=200 answers all of
// them, each in the order the fixture gives (DEC-197 rule 5;
// component-http-api).
func TestPlanningHistoryPages(t *testing.T) {
	const count = 101
	f := newPlanningHistoryFixture(t)
	f.session(f.ctx, planningHistorySession, count)
	f.session(f.ctx, "session-second", 3)
	f.proposal("req-history")
	keys := map[string][]string{}
	for i := 1; i <= count; i++ {
		keys["messages"] = append(keys["messages"], fmt.Sprintf("%s %d", planningHistorySession, i))
	}
	keys["sessions"] = []string{"session-second", planningHistorySession}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := range count {
		// Two bundles share each time, and their IDs order them.
		id := fmt.Sprintf("bundle-%03d", i)
		f.bundle(id, at.Add(-time.Duration(i/2)*time.Hour))
		keys["bundles"] = append(keys["bundles"], id)
		if i < count-2 {
			id = fmt.Sprintf("session-%03d", i)
			f.session(f.ctx, id, 0)
			// The latest changed session comes first.
			keys["sessions"] = slices.Insert(keys["sessions"], 0, id)
		}
	}
	server := f.server(f.st)
	// records reads one answer as the key and the complete JSON of each row,
	// and headers checks the paging headers of the same answer.
	var headers func(t *testing.T, want ...string)
	records := func(t *testing.T, path, query string) (ids, raw []string) {
		t.Helper()
		response := corpusPageGet(server, path, query, "token")
		var rows []json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &rows); response.Code != http.StatusOK || err != nil {
			t.Fatalf("status %d, body %.200q, err %v", response.Code, response.Body.String(), err)
		}
		for _, row := range rows {
			var key struct {
				ID        string `json:"id"`
				SessionID string `json:"session_id"`
				Seq       int    `json:"seq"`
			}
			if err := json.Unmarshal(row, &key); err != nil {
				t.Fatal(err)
			}
			if key.ID == "" {
				key.ID = fmt.Sprintf("%s %d", key.SessionID, key.Seq)
			}
			ids, raw = append(ids, key.ID), append(raw, string(row))
		}
		headers = func(t *testing.T, want ...string) { requirePlanningHistoryPaging(t, response, want...) }
		return ids, raw
	}
	sessions, sessionErr := f.st.ListPlanningSessions(f.ctx)
	messages, messageErr := f.st.ListPlanningMessages(f.ctx, planningHistorySession)
	bundles, bundleErr := f.st.ListPlanningBundles(f.ctx)
	if err := errors.Join(sessionErr, messageErr, bundleErr); err != nil {
		t.Fatal(err)
	}
	whole := map[string][]string{"sessions": corpusPageRows(t, sessions), "messages": corpusPageRows(t, messages), "bundles": corpusPageRows(t, bundles)}
	for _, route := range planningHistoryRoutes[:3] {
		t.Run(route.name, func(t *testing.T) {
			for _, page := range []struct {
				query  string
				rows   int
				paging []string
			}{{"", 100, []string{"101", "100", "0"}}, {"limit=200", count, []string{"101", "200", "0"}}} {
				ids, raw := records(t, route.path, page.query)
				if !slices.Equal(ids, keys[route.name][:page.rows]) {
					t.Fatalf("query %q answered %d rows %v, want %d rows %v", page.query, len(ids), ids, page.rows, keys[route.name][:page.rows])
				}
				if !slices.Equal(raw, whole[route.name][:page.rows]) {
					t.Fatalf("query %q changed a record: %v, want %v", page.query, raw, whole[route.name][:page.rows])
				}
				headers(t, page.paging...)
			}
			if route.name != "messages" {
				return
			}
			ids, _ := records(t, route.path, "limit=50&offset=50")
			if !slices.Equal(ids, keys["messages"][50:100]) {
				t.Fatalf("second window answered %v, want seq 51 to 100", ids)
			}
			headers(t, "101", "50", "50")
			ids, _ = records(t, "/v1/planning-sessions/session-second/messages", "")
			if !slices.Equal(ids, []string{"session-second 1", "session-second 2", "session-second 3"}) {
				t.Fatalf("second session answered %v", ids)
			}
			headers(t, "3", "100", "0")
		})
	}
}

// TestPlanningHistoryReadOrder proves the order of each planning list's
// request: the credential, the page, the session a message list belongs to,
// the page read, and the paging headers after every read succeeded (DEC-197
// rules 1, 4 and 5; component-http-api).
func TestPlanningHistoryReadOrder(t *testing.T) {
	f := newPlanningHistoryFixture(t)
	f.seedEach()
	f.session(f.other, "session-foreign", 2)
	const limitRange, offsetRange = "limit must be between 1 and 200\n", "offset must be between 0 and 2147483647\n"
	// admitted is the control: the second of the list's two rows.
	admitted := func(t *testing.T, route planningHistoryRoute, probe *planningHistoryProbe) {
		t.Helper()
		probe.calls = nil
		response := corpusPageGet(f.server(probe), route.path, "limit=1&offset=1", "token")
		if response.Code != http.StatusOK || response.Body.Len() <= len(route.empty(2)) || !slices.Equal(probe.calls, route.reads) {
			t.Fatalf("control: status %d, body %q, reads %v, want %v", response.Code, response.Body.String(), probe.calls, route.reads)
		}
		requirePlanningHistoryPaging(t, response, "2", "1", "1")
	}
	each := func(t *testing.T, run func(t *testing.T, route planningHistoryRoute)) {
		for _, route := range planningHistoryRoutes {
			t.Run(route.name, func(t *testing.T) { run(t, route) })
		}
	}
	t.Run("admission", func(t *testing.T) {
		each(t, func(t *testing.T, route planningHistoryRoute) {
			probe := f.probe()
			for _, query := range []string{"", "limit=0"} {
				response := corpusPageGet(f.server(probe), route.path, query, "")
				requireCorpusPageAnswer(t, "no credential "+query, response, probe.calls, corpusArrayPageAnswer{status: http.StatusUnauthorized, body: "unauthorized\n"})
			}
			response := corpusPageGet(f.server(probe), route.path, "limit=0", "token")
			requireCorpusPageAnswer(t, "admitted limit=0", response, probe.calls, corpusArrayPageAnswer{status: http.StatusBadRequest, body: limitRange})
			admitted(t, route, probe)
		})
	})
	t.Run("invalid", func(t *testing.T) {
		each(t, func(t *testing.T, route planningHistoryRoute) {
			// The counting store sees every store call of the request, so it
			// also shows that admission itself reads nothing here.
			counting := newTaskDetailCountingStore(f.st)
			server := f.server(counting)
			paths := []string{route.path}
			if route.name == "messages" {
				// A missing or foreign session answers a bad page as a bad page.
				paths = []string{"/v1/planning-sessions/session-absent/messages", "/v1/planning-sessions/session-foreign/messages", route.path}
			}
			for _, path := range paths {
				for _, bad := range []struct{ query, body string }{
					{"limit=0", limitRange}, {"limit=201", limitRange}, {"limit=-1", limitRange}, {"limit=ten", limitRange}, {"limit=", limitRange},
					{"limit=1&limit=2", "limit must be supplied once\n"},
					{"offset=0", "offset requires limit\n"}, {"offset=1", "offset requires limit\n"},
					{"limit=1&offset=-1", offsetRange}, {"limit=1&offset=2147483648", offsetRange}, {"limit=1&offset=ten", offsetRange},
					{"limit=1&offset=0&offset=1", "offset must be supplied once\n"},
				} {
					counting.reset()
					response := corpusPageGet(server, path, bad.query, "token")
					requireCorpusPageAnswer(t, path+"?"+bad.query, response, nil, corpusArrayPageAnswer{status: http.StatusBadRequest, body: bad.body})
					if calls := counting.reset(); len(calls) != 0 {
						t.Fatalf("%s?%s: store reads %v, want none", path, bad.query, calls)
					}
				}
			}
			// The same recorder sees the reads of an admitted page.
			if response := corpusPageGet(server, route.path, "limit=1&offset=1", "token"); response.Code != http.StatusOK {
				t.Fatalf("control: status %d, body %q", response.Code, response.Body.String())
			}
			calls := counting.reset()
			for _, name := range route.reads {
				if name != "ListInboxFeedbackReports" && calls[name] != 1 {
					t.Fatalf("control: store reads %v, want %s once", calls, name)
				}
			}
		})
	})
	t.Run("parent", func(t *testing.T) {
		if rows, err := f.st.ListPlanningMessages(f.other, "session-foreign"); err != nil || len(rows) != 2 {
			t.Fatalf("the other workspace's session holds %v, err %v", rows, err)
		}
		probe := f.probe()
		for _, id := range []string{"session-absent", "session-foreign"} {
			probe.calls = nil
			response := corpusPageGet(f.server(probe), "/v1/planning-sessions/"+id+"/messages", "", "token")
			requireCorpusPageAnswer(t, id, response, probe.calls, corpusArrayPageAnswer{status: http.StatusNotFound, body: "planning session " + id + " not found\n", calls: []string{"GetPlanningSession"}})
		}
		admitted(t, planningHistoryRoutes[1], probe)
	})
	t.Run("failure", func(t *testing.T) {
		each(t, func(t *testing.T, route planningHistoryRoute) {
			for i, name := range route.reads {
				if name == "GetPlanningSession" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					captured := captureStandardLog(t)
					probe := f.probe()
					probe.fail = name
					request := httptest.NewRequest(http.MethodGet, route.path, nil)
					request.Header.Set("Authorization", "Bearer token")
					request.Header.Set("X-Request-Id", "planning-history-request")
					response := httptest.NewRecorder()
					f.server(probe).Handler().ServeHTTP(response, request)
					requireCorpusPageAnswer(t, name, response, probe.calls, corpusArrayPageAnswer{status: http.StatusInternalServerError, body: "internal server error\n", calls: route.reads[:i+1]})
					logged := captured.String()
					if !strings.Contains(logged, `store failure: request_id="planning-history-request"`) || !strings.Contains(logged, `relation \"tasks\" does not exist`) || strings.Contains(logged, failingStoreCredential) {
						t.Fatalf("log lacks the request ID or the cause, or carries the credential: %q", logged)
					}
					admitted(t, route, f.probe())
				})
			}
		})
	})
	t.Run("empty", func(t *testing.T) {
		each(t, func(t *testing.T, route planningHistoryRoute) {
			probe := f.probe()
			probe.nilRows = true
			requireCorpusPageAnswer(t, "nil rows", corpusPageGet(f.server(probe), route.path, "", "token"), probe.calls,
				corpusArrayPageAnswer{status: http.StatusOK, body: route.empty(0), paging: []string{"0", "100", "0"}, calls: route.reads})
			probe = f.probe()
			for _, offset := range []string{"2", "2147483647"} {
				probe.calls = nil
				requireCorpusPageAnswer(t, "past the end", corpusPageGet(f.server(probe), route.path, "limit=1&offset="+offset, "token"), probe.calls,
					corpusArrayPageAnswer{status: http.StatusOK, body: route.empty(2), paging: []string{"2", "1", offset}, calls: route.reads})
			}
			admitted(t, route, probe)
		})
	})
}

// requireHistoryPageFailure proves that a list whose store read fails answers
// the generic 500 with no paging header and no row, and logs the redacted cause
// with the request ID. get requests the list from the failing store.
func requireHistoryPageFailure(t *testing.T, name string, get func(failure error) *httptest.ResponseRecorder) {
	t.Helper()
	const secret = "hunter2hunter2hunter2hunter2"
	var captured bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&captured)
	response := get(errors.New("driver refused the page password=" + secret))
	log.SetOutput(previous)
	requireCorpusPageAnswer(t, name, response, nil, corpusArrayPageAnswer{status: http.StatusInternalServerError, body: "internal server error\n"})
	logged := captured.String()
	if strings.Contains(logged, secret) || !strings.Contains(logged, "driver refused the page") || !strings.Contains(logged, "request_id=") || strings.Contains(logged, `request_id=""`) {
		t.Fatalf("%s: log %q, want the redacted cause with its request ID", name, logged)
	}
}

// historyArtifactStore fails the page read when failure is set.
type historyArtifactStore struct {
	store.Store
	failure error
}

func (s *historyArtifactStore) ListArtifactPage(ctx context.Context, page store.PageQuery) ([]core.Artifact, int, error) {
	if s.failure != nil {
		return nil, 0, s.failure
	}
	return s.Store.ListArtifactPage(ctx, page)
}

// TestArtifactHistoryPage: GET /v1/artifacts serves 101 links one page at a
// time. A file with two owners is two rows, which the default page separates,
// and every row carries its download path (DEC-197 rule 5; component-http-api).
func TestArtifactHistoryPage(t *testing.T) {
	requireCorpusWindow(t, corpusWindowRoute{
		name: "artifacts", path: "/v1/artifacts", reads: []string{"ListArtifactPage"},
		key: func(t *testing.T, raw json.RawMessage) string {
			t.Helper()
			var row core.Artifact
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.DownloadURL != "/v1/artifacts/"+row.ID {
				t.Fatalf("row %s has the download path %q", row.ID, row.DownloadURL)
			}
			return row.Name + " " + row.TaskID
		},
		seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
			at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
			for _, id := range []string{"task-a", "task-b"} {
				if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskQueued, CreatedAt: at}); err != nil {
					t.Fatal(err)
				}
			}
			save := func(n int, owner string) string {
				name := fmt.Sprintf("file-%03d.txt", n)
				if _, err := st.CreateArtifact(ctx, core.Artifact{Name: name, ContentType: "text/plain", TaskID: owner, CreatedAt: at.Add(time.Duration(n) * time.Minute)}, []byte(name)); err != nil {
					t.Fatal(err)
				}
				return name + " " + owner
			}
			// The last file has two links, rows 100 and 101, and the later
			// owner is stored first.
			last, beforeLast := save(100, "task-b"), save(100, "task-a")
			keys := []string{}
			for n := 1; n < 100; n++ {
				keys = append(keys, save(n, "task-a"))
			}
			return append(keys, beforeLast, last)
		},
	})

	st := &historyArtifactStore{Store: store.NewMemory()}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	requireCorpusPageAnswer(t, "no file", corpusPageGet(server, "/v1/artifacts", "", "token"), nil,
		corpusArrayPageAnswer{status: http.StatusOK, body: "[]\n", paging: []string{"0", "100", "0"}})
	requireHistoryPageFailure(t, "failed page", func(failure error) *httptest.ResponseRecorder {
		st.failure = failure
		return corpusPageGet(server, "/v1/artifacts", "", "token")
	})
}
