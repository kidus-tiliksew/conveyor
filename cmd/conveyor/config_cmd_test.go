package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"gopkg.in/yaml.v3"
)

func TestConfigExportImportRoundTripsContextualSettings(t *testing.T) {
	document := cliContextualWorkspaceDocument()
	var imported config.WorkspaceDocument
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret-token" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-Workspace-ID"); got != "demo" {
			t.Fatalf("X-Workspace-ID = %q", got)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspace/config":
			_ = json.NewEncoder(w).Encode(config.VersionedDocument{Document: document, Version: 7})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/workspace/config":
			if got := r.Header.Get("If-Match"); got != "7" {
				t.Fatalf("If-Match = %q", got)
			}
			var request struct {
				Document config.WorkspaceDocument `json:"document"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			imported = request.Document
			_ = json.NewEncoder(w).Encode(config.UpdateReceipt{VersionedDocument: config.VersionedDocument{Document: imported, Version: 8}, EventID: 9})
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	isolateConveyorEnv(t)
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
	previousWorkspace := workspaceFlag
	workspaceFlag = "demo"
	defer func() { workspaceFlag = previousWorkspace }()

	var exported bytes.Buffer
	export := configCmd()
	export.SetArgs([]string{"export"})
	export.SetOut(&exported)
	if err := export.Execute(); err != nil {
		t.Fatal(err)
	}
	var decoded config.WorkspaceDocument
	decoder := yaml.NewDecoder(strings.NewReader(exported.String()))
	decoder.KnownFields(true)
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	assertContextualCLIConfig(t, decoded, "export")

	var output bytes.Buffer
	importCommand := configCmd()
	importCommand.SetArgs([]string{"import", "-"})
	importCommand.SetIn(strings.NewReader(exported.String()))
	importCommand.SetOut(&output)
	if err := importCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "updated workspace config v7 -> v8 (event 9)") {
		t.Fatalf("import output = %q", output.String())
	}
	assertContextualCLIConfig(t, imported, "import")
}

func TestConfigImportRefusesInvalidRecovery(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"bound 11", "automatic_recoveries: 11\n  window: 24h", "between 0 and 10"},
		{"bound -1", "automatic_recoveries: -1\n  window: 24h", "between 0 and 10"},
		{"window 0s", "automatic_recoveries: 2\n  window: 0s", "positive duration"},
		{"window -1h", "automatic_recoveries: 2\n  window: -1h", "positive duration"},
		{"garbage window", "automatic_recoveries: 2\n  window: garbage", "positive duration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "workspace: demo\nmax_bounces: 2\nrecovery:\n  " + tc.yaml + "\n"
			command := configCmd()
			command.SetArgs([]string{"import", "-"})
			command.SetIn(strings.NewReader(body))
			command.SetOut(&bytes.Buffer{})
			err := command.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("import %s error=%v", tc.name, err)
			}
		})
	}
}

func cliContextualWorkspaceDocument() config.WorkspaceDocument {
	return config.WorkspaceDocument{
		Workspace: "demo", MaxBounces: 2, WorkOrderQueueTimeoutText: "24h",
		Recovery: config.RecoveryPolicy{AutomaticRecoveries: 2, WindowText: "24h"},
		ExecutionSettings: &config.ContextualExecutionSettings{
			ControlPlane: config.ControlPlaneSettings{
				Triage: config.ModelTimeoutSettings{Model: "gpt", TimeoutText: "20m"},
				Spec:   config.ModelTimeoutSettings{Model: "gpt", TimeoutText: "30m"},
			},
			Implementation: config.ImplementationSettings{TimeoutText: "2h"},
			Review:         config.ReviewExecutionSettings{Execution: config.ExecutionMCP, TimeoutText: "1h"},
		},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec":      {TimeoutText: "30m", Execution: config.ExecutionInProcess},
			"implement": {TimeoutText: "2h", Execution: config.ExecutionMCP},
			"review":    {TimeoutText: "1h", Execution: config.ExecutionMCP},
		}},

		Review: config.ReviewPanel{Seats: []config.ReviewSeat{
			{},
			{},
		}},
		Execution: config.ExecutionPolicy{DefaultMode: "manual", DefaultPlanState: "needed", MergeApproval: true, ImplementConcurrency: 1, ReviewConcurrency: 2},
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}
}

func assertContextualCLIConfig(t *testing.T, document config.WorkspaceDocument, step string) {
	t.Helper()
	if document.Recovery.AutomaticRecoveries != 2 || document.Recovery.WindowText != "24h" {
		t.Fatalf("%s lost recovery: %+v", step, document.Recovery)
	}
	if document.ExecutionSettings == nil || document.ExecutionSettings.Implementation.TimeoutText != "2h" || document.ExecutionSettings.Review.Execution != config.ExecutionMCP {
		t.Fatalf("%s lost execution_settings: %+v", step, document.ExecutionSettings)
	}
	if len(document.Review.Seats) != 2 {
		t.Fatalf("%s lost a review seat: %+v", step, document.Review.Seats)
	}
	if document.Routing.Stages["implement"].TimeoutText != "2h" || document.Routing.Stages["review"].TimeoutText != "1h" {
		t.Fatalf("%s lost compatibility routing: %+v", step, document.Routing.Stages)
	}
}

// cliInstallConfigStore holds one workspace's configuration for the real
// HTTP server and records what each update asked it to store.
type cliInstallConfigStore struct {
	mu      sync.Mutex
	record  config.VersionedDocument
	updates []*config.Config
}

func (s *cliInstallConfigStore) WorkspaceConfig(context.Context) (config.VersionedDocument, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record, nil
}

func (s *cliInstallConfigStore) UpdateWorkspaceConfig(_ context.Context, expected int64, next *config.Config) (config.UpdateReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected != s.record.Version {
		return config.UpdateReceipt{}, config.ErrVersionConflict
	}
	s.updates = append(s.updates, next)
	s.record = config.VersionedDocument{Document: next.PolicyDocument(), Version: expected + 1}
	return config.UpdateReceipt{VersionedDocument: s.record, EventID: 12}, nil
}

// config export never writes install_conveyor, even for a stored document
// that an earlier release wrote with true. config import sends an explicit
// true unchanged, and the server files the install task, stores no flag, and
// files nothing for an entry without it (req-repository-onboarding AC-3.1;
// component-http-api invariant 31).
func TestConfigExportImportInstallOptInEndToEnd(t *testing.T) {
	st := store.NewMemory()
	backend := &cliInstallConfigStore{record: config.VersionedDocument{Version: 5, Document: config.WorkspaceDocument{
		Workspace: "demo", MaxBounces: 2, WorkOrderQueueTimeoutText: "24h",
		StageTimeouts: map[string]string{"spec": "30m", "implement": "2h", "review": "1h"},
		Review:        config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		Execution:     config.ExecutionPolicy{DefaultMode: "manual", DefaultPlanState: "needed", MergeApproval: true, ImplementConcurrency: 1, ReviewConcurrency: 1},
		Repos:         []config.Repo{{Name: "legacy", URL: "https://github.com/owner/legacy", GitHub: "owner/legacy", Base: "main", InstallConveyor: config.InstallSwitch(true)}},
	}}}
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "secret-token"
	server.Deployment = &config.Config{Workspace: "demo", Database: config.Database{Backend: "memory"}}
	server.ConfigStore = backend
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		document := backend.record.Document
		return &config.Config{Workspace: "demo", Repos: document.Repos, Execution: document.Execution}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Install Conveyor", nil }
	handler := server.Handler()
	var putBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			putBodies = append(putBodies, string(body))
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	isolateConveyorEnv(t)
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
	previousWorkspace := workspaceFlag
	workspaceFlag = "demo"
	defer func() { workspaceFlag = previousWorkspace }()

	var exported bytes.Buffer
	export := configCmd()
	export.SetArgs([]string{"export"})
	export.SetOut(&exported)
	if err := export.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exported.String(), "install_conveyor") || !strings.Contains(exported.String(), "name: legacy") {
		t.Fatalf("export:\n%s", exported.String())
	}
	var document config.WorkspaceDocument
	decoder := yaml.NewDecoder(strings.NewReader(exported.String()))
	decoder.KnownFields(true)
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	document.Repos = append(document.Repos, config.Repo{Name: "fresh", URL: "https://github.com/owner/fresh", Base: "trunk", InstallConveyor: config.InstallSwitch(true)})
	data, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "install_conveyor: true") != 1 {
		t.Fatalf("import fixture:\n%s", data)
	}

	var output bytes.Buffer
	importCommand := configCmd()
	importCommand.SetArgs([]string{"import", "-"})
	importCommand.SetIn(bytes.NewReader(data))
	importCommand.SetOut(&output)
	if err := importCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "updated workspace config v5 -> v6 (event 12)") {
		t.Fatalf("import output = %q", output.String())
	}
	if len(putBodies) != 1 || strings.Count(putBodies[0], `"install_conveyor":true`) != 1 {
		t.Fatalf("import request bodies = %q", putBodies)
	}
	if len(backend.updates) != 1 {
		t.Fatalf("updates = %d", len(backend.updates))
	}
	for _, repo := range backend.updates[0].Repos {
		if repo.InstallConveyor != nil {
			t.Fatalf("store received an install opt-in: %+v", repo)
		}
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for repo, want := range map[string]int{"fresh": 1, "legacy": 0} {
		attempts, err := st.ListRepositoryInstallTasks(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != want {
			t.Fatalf("%s attempts = %+v, want %d", repo, attempts, want)
		}
	}

	exported.Reset()
	export = configCmd()
	export.SetArgs([]string{"export"})
	export.SetOut(&exported)
	if err := export.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exported.String(), "install_conveyor") || !strings.Contains(exported.String(), "name: fresh") {
		t.Fatalf("second export:\n%s", exported.String())
	}
}

// config import sends the risk policy that the file states and leaves its
// meaning to the server. The server stores a policy without a mode as record
// with its full table, stores no policy for a file without one, and refuses an
// invalid mode. A member that the file format does not know stops at the client.
func TestConfigImportRiskModePresence(t *testing.T) {
	const base = "workspace: demo\nmax_bounces: 2\nwork_order_queue_timeout: 24h\nstage_timeouts: {spec: 30m, implement: 2h, review: 1h}\nreview: {seats: [{}]}\nrepos: [{name: app, url: \"https://github.com/owner/app\", base: main}]\n"
	const customYAML = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 1}, high: {agent_reviews: 4, human_approvals: 2}}"
	const customJSON = `{"low":{"agent_reviews":2,"human_approvals":0},"medium":{"agent_reviews":3,"human_approvals":1},"high":{"agent_reviews":4,"human_approvals":2}}`
	const recordDefaults = `{"mode":"record","tiers":{"low":{"agent_reviews":1,"human_approvals":0},"medium":{"agent_reviews":1,"human_approvals":1},"high":{"agent_reviews":2,"human_approvals":2}}}`
	for _, tc := range []struct {
		name, policy string
		// sent and stored are the risk_policy members of the request and of the
		// stored document. Empty means no member.
		sent, stored string
		refusal      string
		requests     int
	}{
		{name: "no key", requests: 1},
		{name: "null policy", policy: "risk_policy: null\n", requests: 1},
		{name: "empty object", policy: "risk_policy: {}\n", sent: `{"mode":""}`, stored: recordDefaults, requests: 1},
		{name: "tiers only", policy: "risk_policy: {tiers: " + customYAML + "}\n", sent: `{"mode":"","tiers":` + customJSON + `}`, stored: `{"mode":"record","tiers":` + customJSON + `}`, requests: 1},
		{name: "empty mode", policy: "risk_policy: {mode: \"\"}\n", sent: `{"mode":""}`, stored: recordDefaults, requests: 1},
		{name: "null mode", policy: "risk_policy: {mode: null}\n", sent: `{"mode":""}`, stored: recordDefaults, requests: 1},
		{name: "invalid mode", policy: "risk_policy: {mode: strict}\n", sent: `{"mode":"strict"}`, refusal: "risk_policy.mode must be off, record, or enforce", requests: 1},
		{name: "unknown key", policy: "risk_policy: {mode: record, trusted: true}\n", refusal: "field trusted not found", requests: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &cliInstallConfigStore{record: config.VersionedDocument{Version: 5, Document: config.WorkspaceDocument{
				Workspace: "demo", MaxBounces: 9, StageTimeouts: map[string]string{"implement": "3h"},
				Repos: []config.Repo{{Name: "app", URL: "https://github.com/owner/before", Base: "main"}},
			}}}
			before := configRecordBytes(t, backend.record)
			server := httpapi.NewServer(store.NewMemory())
			server.Workspace, server.BearerToken = "demo", "secret-token"
			server.Deployment = &config.Config{Workspace: "demo", Database: config.Database{Backend: "memory"}}
			server.ConfigStore = backend
			handler := server.Handler()
			var sent [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					sent = append(sent, body)
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				handler.ServeHTTP(w, r)
			}))
			defer srv.Close()
			isolateConveyorEnv(t)
			t.Setenv("CONVEYOR_ADDR", srv.URL)
			t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
			previousWorkspace := workspaceFlag
			workspaceFlag = "demo"
			defer func() { workspaceFlag = previousWorkspace }()

			command := configCmd()
			command.SetArgs([]string{"import", "-"})
			command.SetIn(strings.NewReader(base + tc.policy))
			command.SetOut(&bytes.Buffer{})
			err := command.Execute()

			if len(sent) != tc.requests {
				t.Fatalf("import sent %d saves, want %d, err=%v", len(sent), tc.requests, err)
			}
			for _, body := range sent {
				requireRiskPolicyMember(t, "request", body, tc.sent)
			}
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("import err=%v, want %q", err, tc.refusal)
				}
				if after := configRecordBytes(t, backend.record); len(backend.updates) != 0 || !bytes.Equal(after, before) {
					t.Fatalf("a refused import changed the stored record: updates=%d\n%s\nwant:\n%s", len(backend.updates), after, before)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(backend.updates) != 1 || backend.record.Version != 6 || backend.record.Document.MaxBounces != 2 {
				t.Fatalf("import stored %d updates, record %+v", len(backend.updates), backend.record)
			}
			stored, err := json.Marshal(backend.record)
			if err != nil {
				t.Fatal(err)
			}
			requireRiskPolicyMember(t, "stored document", stored, tc.stored)
			returned, err := newClient().getWorkspaceConfig()
			if err != nil {
				t.Fatal(err)
			}
			read, err := json.Marshal(returned)
			if err != nil {
				t.Fatal(err)
			}
			requireRiskPolicyMember(t, "returned document", read, tc.stored)
		})
	}
}

// configRecordBytes returns a complete versioned record as bytes, which share no
// map, slice, or pointer with the store, so a later comparison also shows an
// edit in place. JSON leaves out the fields of older rows and YAML leaves out
// the install task, so the bytes hold both forms.
func configRecordBytes(t *testing.T, record config.VersionedDocument) []byte {
	t.Helper()
	asJSON, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	asYAML, err := yaml.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return append(append(asJSON, '\n'), asYAML...)
}

// requireRiskPolicyMember compares the document's risk_policy member with want,
// as plain JSON so that no policy code can fill in a missing value. An empty
// want means that the document has no member.
func requireRiskPolicyMember(t *testing.T, label string, body []byte, want string) {
	t.Helper()
	var envelope struct {
		Document map[string]json.RawMessage `json:"document"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || len(envelope.Document) == 0 {
		t.Fatalf("%s holds no document: %s, err=%v", label, body, err)
	}
	raw, present := envelope.Document["risk_policy"]
	if present != (want != "") {
		t.Fatalf("%s states risk_policy %s, want %q", label, raw, want)
	}
	if !present {
		return
	}
	var got, expected any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s states risk_policy %s, want %s", label, raw, want)
	}
}
