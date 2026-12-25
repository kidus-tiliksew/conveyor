package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/connprobe"
	"gopkg.in/yaml.v3"
)

func TestReadInitAnswersUsesDefaultsAndRequiresRepositoryURL(t *testing.T) {
	t.Setenv(config.OrganizationNameEnv, "Example Org")
	input := strings.NewReader("\nOwner\nowner@example.test\ndemo\nDemo\napp\nhttps://github.com/example/app\nmain\n")
	var output strings.Builder
	answers, err := readInitAnswers(input, &output)
	if err != nil {
		t.Fatal(err)
	}
	if answers.Organization != "Example Org" || answers.WorkspaceID != "demo" || answers.RepositoryName != "app" {
		t.Fatalf("answers=%+v", answers)
	}
	if !strings.Contains(output.String(), "Organization name [Example Org]") || strings.Contains(strings.ToLower(output.String()), "clone") {
		t.Fatalf("prompts=%q", output.String())
	}
}

func TestDefaultInitConfigValidatesWithoutHandEditing(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://example")
	answers := initAnswers{WorkspaceID: "demo", RepositoryName: "app", RepositoryURL: "https://github.com/Example/App.git", BaseBranch: "main"}
	candidate, err := defaultInitConfig("postgres://example", answers)
	if err != nil {
		t.Fatal(err)
	}
	data, err := config.MarshalDeployment(&candidate)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err = os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadDeployment(path, func(format string, args ...any) {
		t.Fatalf("generated config carried retired execution detail: "+format, args...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Workspace != "demo" || len(loaded.Repos) != 1 || loaded.Repos[0].Name != "app" || loaded.Repos[0].URL != "https://github.com/Example/App.git" {
		t.Fatalf("config=%+v", loaded)
	}
	if loaded.PackDir != "" || loaded.Repos[0].Checkout != "" || loaded.Repos[0].GitHub != "example/app" || loaded.Repos[0].Base != "main" {
		t.Fatalf("generated paths and identity=%+v pack=%q", loaded.Repos[0], loaded.PackDir)
	}
	// The install opt-in is a write-time request, so init writes none
	// (req-repository-onboarding AC-3.1; DEC-168(1)).
	if strings.Contains(string(data), "install_conveyor") || loaded.Repos[0].InstallConveyor != nil {
		t.Fatalf("generated config carries install_conveyor:\n%s", data)
	}
	if _, err = pack.Load(loaded.PackDir); err != nil {
		t.Fatalf("load embedded pack for generated config: %v", err)
	}
}

// forbiddenInitConfigKeys returns the path of every key that a generated file
// must not hold: server models and time limits, and anything an agent session
// chooses for itself. It visits mappings and lists at any depth.
func forbiddenInitConfigKeys(path string, node any) []string {
	var found []string
	switch typed := node.(type) {
	case map[string]any:
		for key, child := range typed {
			childPath := strings.TrimPrefix(path+"."+key, ".")
			switch key {
			case "execution_settings", "routing", "model", "effort", "model_tier", "planning_models",
				"harness", "harnesses", "setups", "default_setup", "model_policy", "argv", "command",
				"model_args", "effort_args", "probe_command", "mcp_transport", "fallback_model", "fallback_harness",
				"first_activity_timeout", "verify_concurrency":
				found = append(found, childPath)
			}
			found = append(found, forbiddenInitConfigKeys(childPath, child)...)
		}
	case []any:
		for _, child := range typed {
			found = append(found, forbiddenInitConfigKeys(path+"[]", child)...)
		}
	}
	sort.Strings(found)
	return found
}

// initHostStage is the model, effort, and time limit of one stage that runs
// inside the server.
type initHostStage struct{ model, effort, timeout string }

// requireInitHostSettings checks the settings the server takes from a file:
// triage and planning, and the time limits of the four policy stages.
func requireInitHostSettings(t *testing.T, loaded *config.Config, triage, planning initHostStage) {
	t.Helper()
	gotTriage := initHostStage{loaded.Routing.Triage.Model, loaded.Routing.Triage.Effort, loaded.Routing.Triage.TimeoutText}
	stated := loaded.ExecutionSettings.ControlPlane.Planning
	if gotPlanning := (initHostStage{stated.Model, stated.Effort, stated.TimeoutText}); gotTriage != triage || gotPlanning != planning {
		t.Fatalf("triage=%+v planning=%+v, want %+v and %+v", gotTriage, gotPlanning, triage, planning)
	}
	if limit, err := time.ParseDuration(triage.timeout); err != nil || loaded.Routing.Triage.Timeout != limit {
		t.Fatalf("triage limit = %s, want %s", loaded.Routing.Triage.Timeout, triage.timeout)
	}
	for stage, want := range map[string]time.Duration{"spec": 30 * time.Minute, "implement": 4 * time.Hour, "review": time.Hour, "verify": time.Hour} {
		if got := loaded.Routing.Stages[stage].Timeout; got != want {
			t.Fatalf("%s limit = %s, want %s", stage, got, want)
		}
	}
}

// The file init writes holds policy alone. It loads without hand editing, and
// the server supplies the models and time limits that earlier files stated.
func TestDefaultInitConfigWritesPolicyOnly(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://init@db.invalid/conveyor")
	answers := initAnswers{WorkspaceID: "demo", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "trunk"}
	candidate, err := defaultInitConfig("postgres://init@db.invalid/conveyor", answers)
	if err != nil {
		t.Fatal(err)
	}
	data, err := config.MarshalDeployment(&candidate)
	if err != nil {
		t.Fatal(err)
	}
	assertDatabaseNodeIsBackendOnly(t, data, "postgres")
	decode := func() map[string]any {
		var root map[string]any
		if err := yaml.Unmarshal(data, &root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	root := decode()
	if found := forbiddenInitConfigKeys("", root); len(found) != 0 {
		t.Fatalf("generated file holds %v:\n%s", found, data)
	}
	// The same walk finds each kind of key when the file does hold it.
	for path, inject := range map[string]func(map[string]any){
		"execution_settings": func(root map[string]any) { root["execution_settings"] = map[string]any{} },
		"model":              func(root map[string]any) { root["model"] = "fixture" },
		"monitor.effort":     func(root map[string]any) { root["monitor"].(map[string]any)["effort"] = "high" },
		"repos[].model":      func(root map[string]any) { root["repos"].([]any)[0].(map[string]any)["model"] = "fixture" },
		"routing": func(root map[string]any) {
			root["routing"] = map[string]any{"stages": map[string]any{"spec": map[string]any{"timeout": "30m"}}}
		},
	} {
		control := decode()
		inject(control)
		if found := forbiddenInitConfigKeys("", control); !reflect.DeepEqual(found, []string{path}) {
			t.Fatalf("the walk found %v after %s was added", found, path)
		}
	}
	for path, want := range map[string]any{
		"workspace": "demo", "max_bounces": 3, "work_order_queue_timeout": "24h",
		"review":  map[string]any{"seats": []any{map[string]any{}}},
		"repos":   []any{map[string]any{"name": "app", "url": "https://github.com/example/app", "github": "example/app", "base": "trunk"}},
		"monitor": map[string]any{"enabled": false, "poll_interval": "1m", "startup_window": "24h"},
	} {
		if !reflect.DeepEqual(root[path], want) {
			t.Fatalf("generated %s = %#v, want %#v:\n%s", path, root[path], want, data)
		}
	}
	execution, _ := root["execution"].(map[string]any)
	for key, want := range map[string]any{"default_plan_state": "needed", "merge_approval": true, "implement_concurrency": 1, "review_concurrency": 1} {
		if execution[key] != want {
			t.Fatalf("generated execution.%s = %#v, want %#v:\n%s", key, execution[key], want, data)
		}
	}
	if _, present := execution["spec_approval"]; present {
		t.Fatalf("generated file holds the retired plan gate key:\n%s", data)
	}
	loaded, err := config.ParseDeployment(data, "generated.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	builtIn := initHostStage{"gpt-5.6-luna", "high", "20m"}
	requireInitHostSettings(t, loaded, builtIn, builtIn)
	if loaded.Execution.DefaultPlanState != "needed" || !loaded.Execution.MergeApproval || loaded.WorkOrderQueueTimeout != 24*time.Hour {
		t.Fatalf("loaded gates = %+v queue limit = %s", loaded.Execution, loaded.WorkOrderQueueTimeout)
	}
	if len(loaded.Review.Seats) != 1 || loaded.MaxBounces != 3 {
		t.Fatalf("loaded policy = seats %+v bounces %d", loaded.Review.Seats, loaded.MaxBounces)
	}
	if loaded.Database.URL != "postgres://init@db.invalid/conveyor" || loaded.Workspace != "demo" || loaded.Repos[0].Base != "trunk" || loaded.Repos[0].GitHub != "example/app" {
		t.Fatalf("deployment identity = database %+v workspace %q repos %+v", loaded.Database, loaded.Workspace, loaded.Repos)
	}
}

// A file an earlier init wrote with executor keys gives the server the same
// settings as before.
func TestInitLegacyExecutorConfigKeepsHostSettings(t *testing.T) {
	loaded, err := config.ParseDeployment(legacyExecutorInitConfig(t, initFixtureURL, initFixtureAnswers()), "legacy.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	stated := initHostStage{"gpt-5.6-luna", "high", "20m"}
	requireInitHostSettings(t, loaded, stated, stated)
}

// legacyExecutorInitConfig renders the configuration that init wrote before
// DEC-56, with a harness, a default setup, and executor models.
func legacyExecutorInitConfig(t *testing.T, databaseURL string, answers initAnswers) []byte {
	t.Helper()
	const harness = "codex"
	settings := config.ContextualExecutionSettings{
		ControlPlane: config.ControlPlaneSettings{
			Triage:   config.ModelTimeoutSettings{Model: "gpt-5.6-luna", Effort: "high", TimeoutText: "20m"},
			Planning: config.PlanningSettings{Model: "gpt-5.6-luna", Effort: "high", TimeoutText: "20m"},
		},
		Spec:           config.ImplementationSettings{TimeoutText: "30m"},
		Implementation: config.ImplementationSettings{TimeoutText: "4h"},
		Review:         config.ReviewExecutionSettings{Execution: config.ExecutionMCP, TimeoutText: "1h"},
	}
	review := config.ReviewPanel{Seats: []config.ReviewSeat{{}}}
	data, err := yaml.Marshal(config.Config{
		Workspace: answers.WorkspaceID, MaxBounces: 10,
		WorkOrderQueueTimeoutText: config.DefaultWorkOrderQueueTimeoutText,
		Database:                  config.DatabaseForURL(databaseURL),
		ExecutionSettings:         &settings,
		Review:                    review,
		Execution:                 config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true, ImplementConcurrency: 1, ReviewConcurrency: 1, FirstActivityTimeoutText: config.DefaultFirstActivityTimeoutText},
		Repos:                     []config.Repo{{Name: answers.RepositoryName, URL: answers.RepositoryURL, GitHub: initGitHubSlug(answers.RepositoryURL), Base: answers.BaseBranch}},
		Monitor:                   config.MonitorConfig{PollIntervalText: "1m", StartupWindowText: "24h"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The retired harness registry and setups stay authored YAML only.
	var root map[string]any
	if err = yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	asYAML := func(value any) any {
		encoded, marshalErr := yaml.Marshal(value)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var decoded any
		if marshalErr = yaml.Unmarshal(encoded, &decoded); marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return decoded
	}
	setting, panel := asYAML(settings), asYAML(review)
	root["harnesses"] = []any{map[string]any{"name": harness, "mcp_transport": "toml_override", "command": []any{"codex", "exec", "{prompt}", "{mcp_config}"}, "probe_command": []any{"codex", "--version"}, "probe_timeout": "10s"}}
	root["setups"] = []any{map[string]any{"name": "default", "execution_settings": setting, "review": panel, "refresh_review": config.RefreshReviewDelta}}
	root["default_setup"] = "default"
	if data, err = yaml.Marshal(root); err != nil {
		t.Fatal(err)
	}
	return data
}

// An existing file in the pre-DEC-56 init shape loads through the deployment
// loader, so the match check runs instead of a load failure, and the file is
// never rewritten.
func TestInitializeDeploymentLoadsLegacyExecutorConfig(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://example")
	t.Setenv("CONVEYOR_API_TOKEN", "operator-token")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "present")
	answers := initAnswers{WorkspaceID: "demo", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "main"}
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	legacy := legacyExecutorInitConfig(t, "postgres://example", initAnswers{WorkspaceID: "other", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "main"})
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	err := initializeDeployment(t.Context(), &strings.Builder{}, path, answers, nil)
	if err == nil || !strings.Contains(err.Error(), "does not match these initialization answers") {
		t.Fatalf("legacy config error = %v, want the mismatch refusal after a successful load", err)
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil || string(after) != string(legacy) {
		t.Fatalf("legacy config was rewritten: %v", readErr)
	}
	if _, loadErr := config.LoadClient(path, nil); loadErr != nil {
		t.Fatalf("legacy file no longer loads as a client document: %v", loadErr)
	}
}

func TestInitPrerequisitesAllowNoPackAndRequireConditionalAPIKey(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	parsed, err := config.ParseDeployment([]byte("workspace: demo\n"), "policy-only.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	prerequisites := initPrerequisites{
		getenv: func(string) string { return "" },
	}
	if err := checkInitPrerequisites(prerequisites, *parsed); err == nil || !strings.Contains(err.Error(), config.LLMAPIKeyEnv) {
		t.Fatalf("missing API key error=%v", err)
	}
	prerequisites.getenv = func(name string) string {
		if name == config.LLMAPIKeyEnv {
			return "present"
		}
		return ""
	}
	if err := checkInitPrerequisites(prerequisites, *parsed); err != nil {
		t.Fatalf("prerequisites without host repository tools or clone: %v", err)
	}
	warned := false
	prerequisites.warnf = func(string, ...any) { warned = true }
	prerequisites.getenv = func(name string) string {
		if name == config.DeprecatedLLMAPIKeyEnv {
			return "legacy-present"
		}
		return ""
	}
	if err := checkInitPrerequisites(prerequisites, *parsed); err != nil || !warned {
		t.Fatalf("legacy API key fallback: err=%v warned=%t", err, warned)
	}
	// Every agent stage of a parsed file runs over MCP, so its normalized
	// settings are what tells init that the server runs triage and planning.
	stages := func(modes ...config.ExecutionMode) config.Config {
		routes := map[string]config.StageRoute{}
		for i, mode := range modes {
			routes[fmt.Sprintf("stage-%d", i)] = config.StageRoute{Execution: mode}
		}
		return config.Config{Routing: config.Routing{Stages: routes}}
	}
	for _, tc := range []struct {
		name      string
		candidate config.Config
		want      bool
	}{
		{"normalized settings over MCP routes", *parsed, true},
		{"in-process route", stages(config.ExecutionMCP, config.ExecutionInProcess), true},
		{"route with no mode", stages(config.ExecutionMCP, ""), true},
		{"MCP routes only", stages(config.ExecutionMCP, config.ExecutionMCP), false},
		{"no routes", config.Config{}, false},
	} {
		if got := configUsesInProcessExecution(tc.candidate); got != tc.want {
			t.Errorf("%s: needs a key = %t, want %t", tc.name, got, tc.want)
		}
	}
	for stage, route := range parsed.Routing.Stages {
		if route.Execution != config.ExecutionMCP {
			t.Errorf("parsed %s route runs %q, want MCP", stage, route.Execution)
		}
	}
}

func TestInitializeDeploymentRejectsMissingAPIKeyBeforeWriting(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://example")
	t.Setenv("CONVEYOR_API_TOKEN", "operator-token")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "")
	t.Setenv(config.DeprecatedLLMAPIKeyEnv, "")
	configPath := filepath.Join(t.TempDir(), "nested", "conveyor.yaml")
	answers := initAnswers{WorkspaceID: "demo", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "main"}
	err := initializeDeployment(t.Context(), &strings.Builder{}, configPath, answers, nil)
	if err == nil || !strings.Contains(err.Error(), config.LLMAPIKeyEnv) {
		t.Fatalf("missing API key error=%v", err)
	}
	if _, statErr := os.Stat(filepath.Dir(configPath)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("configuration directory written before API-key failure: %v", statErr)
	}
}

// The generated file names the backend the URL selects and holds no URL, and
// the loader restores the URL from the environment (req-security-boundaries REQ-2).
func TestDefaultInitConfigSelectsSingleStore(t *testing.T) {
	const password = "fixture-singlestore-pw-41d"
	for _, raw := range []string{"singlestore://root:" + password + "@localhost/conveyor_test", "mysql://root:" + password + "@localhost/conveyor_test", "root:" + password + "@tcp(localhost:3306)/conveyor_test"} {
		cfg, err := defaultInitConfig(raw, initAnswers{WorkspaceID: "demo", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "main"})
		if err != nil || cfg.Database.Backend != "singlestore" || cfg.Database.URL != "" {
			t.Fatalf("init database backend=%q holds URL=%t err=%v", cfg.Database.Backend, cfg.Database.URL != "", err)
		}
		data, err := config.MarshalDeployment(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		assertDatabaseNodeIsBackendOnly(t, data, "singlestore")
		if strings.Contains(string(data), password) {
			t.Fatal("generated file holds the password")
		}
		t.Setenv("CONVEYOR_DATABASE_URL", raw)
		loaded, err := config.ParseDeployment(data, "generated.yaml", nil)
		if err != nil {
			t.Fatalf("generated file does not load: %v", err)
		}
		if loaded.Database.Backend != "singlestore" || loaded.Database.URL != raw {
			t.Fatalf("loaded backend=%q restored URL=%t", loaded.Database.Backend, loaded.Database.URL == raw)
		}
	}
}

// Fixture values are fake and keep the real shapes. A failure message names
// which value appeared and never repeats the text that held it.
const (
	initFixturePassword = "fixture-db-pw-5e1c"
	initFixtureUser     = "fixture-db-user"
	initFixtureHost     = "fixture-db-host.invalid"
	initFixtureDatabase = "fixture_db_name"
	initFixtureURL      = "postgres://" + initFixtureUser + ":" + initFixturePassword + "@" + initFixtureHost + "/" + initFixtureDatabase
	initFixtureToken    = "fixture-operator-token-9b2"

	initProcessHelperEnv     = "CONVEYOR_INIT_PROCESS_HELPER"
	initProcessHelperArgsEnv = "CONVEYOR_INIT_PROCESS_HELPER_ARGS"
)

func initFixtureAnswers() initAnswers {
	return initAnswers{
		Organization: "Fixture Org", OperatorName: "Fixture Operator", OperatorEmail: "owner@example.test",
		WorkspaceID: "demo", WorkspaceName: "Demo", RepositoryName: "app",
		RepositoryURL: "https://github.com/example/app", BaseBranch: "main",
	}
}

// assertNoInitSecret fails when text holds the database password, the URL, or
// any URL part, or the operator token. It reports the label and the part only.
func assertNoInitSecret(t *testing.T, label, text string) {
	t.Helper()
	for part, value := range map[string]string{
		"password": initFixturePassword, "URL": initFixtureURL, "user": initFixtureUser,
		"host": initFixtureHost, "database name": initFixtureDatabase, "operator token": initFixtureToken,
	} {
		if strings.Contains(text, value) {
			t.Errorf("%s holds the %s", label, part)
		}
	}
}

// assertDatabaseNodeIsBackendOnly requires the file's database node to name the
// backend and nothing else. It reports key counts, never values.
func assertDatabaseNodeIsBackendOnly(t *testing.T, data []byte, backend string) {
	t.Helper()
	var document struct {
		Database map[string]any `yaml:"database"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal("generated file is not YAML")
	}
	if _, holdsURL := document.Database["url"]; holdsURL {
		t.Fatal("generated file has a database.url key")
	}
	if len(document.Database) != 1 || document.Database["backend"] != backend {
		t.Fatalf("database node has %d keys, want only backend %q", len(document.Database), backend)
	}
}

// initFixtureStore shares one volatile store across init runs, and counts the
// sign-in links issued. calls records each open and each act init takes, with its
// argument or result, issued the links, and identities the first operators. Each
// hook replaces one store method with a failure.
type initFixtureStore struct {
	store.Backend
	calls            []string
	identities       []config.FirstOperatorIdentity
	issued           []core.IssuedSignInLink
	linksIssued      int
	failBootstrap    error
	failVerify       error
	failCreate       error
	failGetWorkspace error
	failIssue        error
}

func (s *initFixtureStore) Close() {}

func (s *initFixtureStore) record(call string) { s.calls = append(s.calls, call) }

func (s *initFixtureStore) BootstrapIdentity(ctx context.Context, identity config.FirstOperatorIdentity, token string) (bool, error) {
	s.record("bootstrap " + identity.Email)
	s.identities = append(s.identities, identity)
	if s.failBootstrap != nil {
		return false, s.failBootstrap
	}
	return s.Backend.BootstrapIdentity(ctx, identity, token)
}

func (s *initFixtureStore) VerifyPersonalAccessToken(ctx context.Context, token string) (core.IdentityUser, error) {
	if s.failVerify != nil {
		s.record("verify failed")
		return core.IdentityUser{}, s.failVerify
	}
	owner, err := s.Backend.VerifyPersonalAccessToken(ctx, token)
	s.record("verify " + owner.Email)
	return owner, err
}

func (s *initFixtureStore) CreateWorkspace(ctx context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	s.record("create " + id)
	if s.failCreate != nil {
		return core.Workspace{}, s.failCreate
	}
	return s.Backend.CreateWorkspace(ctx, id, name, cfg)
}

func (s *initFixtureStore) GetWorkspace(ctx context.Context, id string) (core.Workspace, error) {
	if s.failGetWorkspace != nil {
		return core.Workspace{}, s.failGetWorkspace
	}
	return s.Backend.GetWorkspace(ctx, id)
}

func (s *initFixtureStore) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	s.record("issue " + email)
	if s.failIssue != nil {
		return core.IssuedSignInLink{}, s.failIssue
	}
	s.linksIssued++
	link, err := s.Backend.IssueSignInLink(ctx, email)
	s.issued = append(s.issued, link)
	return link, err
}

func (s *initFixtureStore) RecordInvitationDelivery(ctx context.Context, email, outcome string) error {
	s.record("deliver " + email + " " + outcome)
	return s.Backend.RecordInvitationDelivery(ctx, email, outcome)
}

// useInitFixtureStore sets the environment init requires and opens the volatile
// store in place of the backend the URL selects. observe, when set, runs at the
// open, the moment a new configuration is staged on disk and not yet published.
func useInitFixtureStore(t *testing.T, observe func()) *initFixtureStore {
	t.Helper()
	t.Setenv("CONVEYOR_DATABASE_URL", initFixtureURL)
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	fixture := &initFixtureStore{Backend: store.NewVolatileBackend()}
	previous := initOpenStore
	initOpenStore = func(context.Context, config.Database) (store.Backend, error) {
		if observe != nil {
			observe()
		}
		fixture.record("open")
		return fixture, nil
	}
	t.Cleanup(func() { initOpenStore = previous })
	return fixture
}

// captureInitLog returns the standard logger's output, where init writes its
// warnings, so a test can check that stream too.
func captureInitLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buffer
}

// assertOnlyDirectoryEntries proves a run left no staged temporary file.
func assertOnlyDirectoryEntries(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("directory holds %v, want %v", names, want)
	}
}

// The success path: the staged file, the published file, the "Next" output, and
// the stored workspace document hold no secret, and a rerun with the same or a
// padded environment value passes and changes nothing (req-security-boundaries
// REQ-2; component-identity-membership invariant 14).
func TestInitGeneratedConfigHoldsNoDatabaseURL(t *testing.T) {
	for _, tc := range []struct{ name, raw, backend string }{
		{"postgres URL", initFixtureURL, "postgres"},
		{"postgres keyword string", "host=" + initFixtureHost + " user=" + initFixtureUser + " password=" + initFixturePassword + " dbname=" + initFixtureDatabase, "postgres"},
		{"singlestore URL", "singlestore://" + initFixtureUser + ":" + initFixturePassword + "@" + initFixtureHost + "/" + initFixtureDatabase, "singlestore"},
		{"mysql URL", "mysql://" + initFixtureUser + ":" + initFixturePassword + "@" + initFixtureHost + "/" + initFixtureDatabase, "singlestore"},
		{"mysql DSN", initFixtureUser + ":" + initFixturePassword + "@tcp(" + initFixtureHost + ":3306)/" + initFixtureDatabase, "singlestore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "conveyor.yaml")
			stagedFiles := 0
			fixture := useInitFixtureStore(t, func() {
				entries, err := os.ReadDir(directory)
				if err != nil {
					t.Error(err)
					return
				}
				for _, entry := range entries {
					if !strings.HasPrefix(entry.Name(), ".conveyor-init-") {
						continue
					}
					stagedFiles++
					staged, readErr := os.ReadFile(filepath.Join(directory, entry.Name()))
					if readErr != nil {
						t.Error(readErr)
						return
					}
					assertNoInitSecret(t, "staged temporary file", string(staged))
					assertDatabaseNodeIsBackendOnly(t, staged, tc.backend)
					info, statErr := entry.Info()
					if statErr != nil || info.Mode().Perm() != 0o600 {
						t.Errorf("staged file mode=%v err=%v, want 0600", info.Mode().Perm(), statErr)
					}
				}
			})
			t.Setenv("CONVEYOR_DATABASE_URL", tc.raw)
			logged := captureInitLog(t)
			var output strings.Builder
			if err := initializeDeployment(t.Context(), &output, path, initFixtureAnswers(), nil); err != nil {
				t.Fatalf("init failed: %v", err)
			}
			if stagedFiles != 1 {
				t.Fatalf("observed %d staged files, want 1", stagedFiles)
			}
			published, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			assertNoInitSecret(t, "published file", string(published))
			assertDatabaseNodeIsBackendOnly(t, published, tc.backend)
			assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
			if info, statErr := os.Stat(path); statErr != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("published file stat err=%v", statErr)
			}
			first := output.String()
			assertNoInitSecret(t, "init output", first)
			assertNoInitSecret(t, "init log", logged.String())
			for _, required := range []string{"Next: run `conveyord install --config " + path + "`", "CONVEYOR_DATABASE_URL", filepath.Join(directory, ".env"), "--env-file", "CONVEYOR_ENV_FILE"} {
				if !strings.Contains(first, required) {
					t.Errorf("init output lacks %q", required)
				}
			}
			if strings.Contains(first, "Notice:") {
				t.Error("a generated file drew the legacy URL notice")
			}
			if signInTokenFromOutput(t, first) == "" || fixture.linksIssued != 1 {
				t.Fatalf("first run issued %d links", fixture.linksIssued)
			}
			// conveyord loads this file: the loader takes the URL from the
			// environment and keeps the backend the file names.
			loaded, err := config.LoadDeployment(path, nil)
			if err != nil {
				t.Fatal("generated file does not load")
			}
			if loaded.Database.Backend != tc.backend || loaded.Database.URL != tc.raw {
				t.Fatalf("loaded backend=%q restored URL=%t", loaded.Database.Backend, loaded.Database.URL == tc.raw)
			}
			// The stored workspace document holds no secret either.
			document, err := fixture.WorkspaceConfig(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"))
			if err != nil {
				t.Fatalf("read stored workspace document: %v", err)
			}
			stored, err := yaml.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			assertNoInitSecret(t, "stored workspace document", string(stored))

			for _, rerun := range []struct{ name, value string }{{"same value", tc.raw}, {"padded value", "  " + tc.raw + " \n"}} {
				t.Setenv("CONVEYOR_DATABASE_URL", rerun.value)
				output.Reset()
				if err = initializeDeployment(t.Context(), &output, path, initFixtureAnswers(), nil); err != nil {
					t.Fatalf("%s rerun failed: %v", rerun.name, err)
				}
				assertNoInitSecret(t, rerun.name+" rerun output", output.String())
				assertNoInitSecret(t, rerun.name+" rerun log", logged.String())
				if !strings.Contains(output.String(), "already initialized; issuing a fresh") || signInTokenFromOutput(t, output.String()) == "" {
					t.Fatalf("%s rerun did not report the completed deployment and a fresh link", rerun.name)
				}
				if after, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(after, published) {
					t.Fatalf("%s rerun changed the file (read err %v)", rerun.name, readErr)
				}
			}
		})
	}
}

// A file an earlier init wrote still reruns, stays byte-equal, and draws a notice
// that says it holds a URL and prints no part of it.
func TestInitRerunOverLegacyURLFile(t *testing.T) {
	answers := initFixtureAnswers()
	base := legacyExecutorInitConfig(t, initFixtureURL, answers)
	withoutBackend := bytes.Replace(base, []byte("backend: postgres\n"), nil, 1)
	if bytes.Equal(base, withoutBackend) {
		t.Fatal("fixture has no explicit backend to remove")
	}
	for _, tc := range []struct {
		name  string
		file  []byte
		value string
	}{
		{"same URL", base, initFixtureURL},
		{"padded environment value", base, "\t" + initFixtureURL + "  \n"},
		{"backend inferred from the file's URL", withoutBackend, initFixtureURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "conveyor.yaml")
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			fixture := useInitFixtureStore(t, nil)
			t.Setenv("CONVEYOR_DATABASE_URL", tc.value)
			logged := captureInitLog(t)
			var output strings.Builder
			if err := initializeDeployment(t.Context(), &output, path, answers, nil); err != nil {
				t.Fatalf("legacy rerun failed: %v", err)
			}
			text := output.String()
			assertNoInitSecret(t, "legacy rerun output", text)
			assertNoInitSecret(t, "legacy rerun log", logged.String())
			if !strings.Contains(text, "Notice: "+path+" holds a database URL in database.url") {
				t.Error("legacy rerun printed no notice that the file holds a URL")
			}
			if !strings.Contains(text, "Next: run `conveyord install --config "+path+"`.") {
				t.Error("legacy rerun printed no next step")
			}
			if strings.Contains(text, "The config holds no database URL") {
				t.Error("legacy rerun claims the file holds no URL")
			}
			if signInTokenFromOutput(t, text) == "" || fixture.linksIssued != 1 {
				t.Fatalf("legacy rerun issued %d links", fixture.linksIssued)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, tc.file) {
				t.Fatalf("legacy file was rewritten (read err %v)", err)
			}
			assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
		})
	}
}

// Init stores the risk policy of an existing deployment file with its mode and
// its full table, and leaves the file as the person wrote it. A file that init
// generates states no policy. An invalid mode stops init before it opens the
// store, and the same store then takes a valid file under the same workspace ID.
func TestInitRiskModePresence(t *testing.T) {
	answers := initFixtureAnswers()
	generated, err := defaultInitConfig(initFixtureURL, answers)
	if err != nil {
		t.Fatal(err)
	}
	base, err := config.MarshalDeployment(&generated)
	if err != nil {
		t.Fatal(err)
	}
	const custom = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 1}, high: {agent_reviews: 4, human_approvals: 2}}"
	record := func(tiers riskpolicy.Table) *riskpolicy.Settings {
		return riskpolicy.SettingsFor(riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: tiers})
	}
	run := func(path string) error {
		return initializeDeployment(t.Context(), &strings.Builder{}, path, answers, nil)
	}
	stored := func(t *testing.T, fixture *initFixtureStore) *riskpolicy.Settings {
		t.Helper()
		row, err := fixture.WorkspaceConfig(store.WithWorkspace(t.Context(), answers.WorkspaceID))
		if err != nil {
			t.Fatal(err)
		}
		if row.Document.Workspace != answers.WorkspaceID {
			t.Fatalf("stored row is for workspace %q", row.Document.Workspace)
		}
		return row.Document.RiskPolicy
	}

	t.Run("generated file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		fixture := useInitFixtureStore(t, nil)
		captureInitLog(t)
		if err := run(path); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Contains(data, []byte("workspace: demo")) || bytes.Contains(data, []byte("risk_policy")) {
			t.Fatalf("generated file states a risk policy or no workspace: %s, err=%v", data, err)
		}
		if policy := stored(t, fixture); policy != nil {
			t.Fatalf("stored row holds risk policy %+v, want none", policy)
		}
	})
	for _, tc := range []struct {
		name, policy string
		want         *riskpolicy.Settings
	}{
		{"null policy", "risk_policy: null\n", nil},
		{"empty object", "risk_policy: {}\n", record(riskpolicy.DefaultTable())},
		{"tiers only", "risk_policy: {tiers: " + custom + "}\n", record(riskpolicy.Table{
			Low: riskpolicy.Requirement{AgentReviews: 2}, Medium: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 4, HumanApprovals: 2},
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "conveyor.yaml")
			opens := 0
			fixture := useInitFixtureStore(t, func() { opens++ })
			captureInitLog(t)

			invalid := append(append([]byte{}, base...), []byte("risk_policy: {mode: strict}\n")...)
			if err := os.WriteFile(path, invalid, 0o600); err != nil {
				t.Fatal(err)
			}
			err := run(path)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "risk_policy.mode must be off, record, or enforce") || strings.Contains(err.Error(), "strict") {
				t.Fatalf("invalid mode err=%v, want the file and the field without the value", err)
			}
			if opens != 0 {
				t.Fatalf("init opened the store %d times before it refused the file", opens)
			}
			if _, err := fixture.GetWorkspace(t.Context(), answers.WorkspaceID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("workspace after the refusal err=%v, want not found", err)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, invalid) {
				t.Fatalf("refused file was rewritten (read err %v)", err)
			}

			valid := append(append([]byte{}, base...), []byte(tc.policy)...)
			if err := os.WriteFile(path, valid, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(path); err != nil {
				t.Fatal(err)
			}
			if opens != 1 {
				t.Fatalf("init opened the store %d times for a valid file, want 1", opens)
			}
			if policy := stored(t, fixture); !reflect.DeepEqual(policy, tc.want) {
				t.Fatalf("stored row holds risk policy %+v, want %+v", policy, tc.want)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, valid) {
				t.Fatalf("existing file was rewritten (read err %v)", err)
			}
		})
	}
}

// Every refusal after the environment checks, with an existing file or a
// failing store: nonzero result, no secret in the error, output, or log, no
// staged file left behind, and an existing file unchanged.
func TestInitRefusalsHoldNoSecret(t *testing.T) {
	answers := initFixtureAnswers()
	legacy := func(databaseURL string, mutate func(*initAnswers)) []byte {
		fileAnswers := answers
		if mutate != nil {
			mutate(&fileAnswers)
		}
		return legacyExecutorInitConfig(t, databaseURL, fileAnswers)
	}
	const otherPassword = "fixture-other-pw-3f8a"
	otherURL := "postgres://" + initFixtureUser + ":" + otherPassword + "@" + initFixtureHost + "/" + initFixtureDatabase
	singleStoreURL := "singlestore://" + initFixtureUser + ":" + otherPassword + "@" + initFixtureHost + "/" + initFixtureDatabase
	// A driver error that repeats the connection string, as an unmasked driver would.
	driverText := func(kind string) error {
		return fmt.Errorf("%s: cannot reach `%s` with password %s", kind, initFixtureURL, initFixturePassword)
	}
	generatedForOtherBackend, err := defaultInitConfig(singleStoreURL, answers)
	if err != nil {
		t.Fatal(err)
	}
	urlLessOtherBackend, err := config.MarshalDeployment(&generatedForOtherBackend)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		existing []byte
		prepare  func(*initFixtureStore)
		want     string
		// published names the entries the directory must hold afterwards.
		published []string
		linksMade int
	}{
		{name: "file states a different URL", existing: legacy(otherURL, nil), want: "its database.url differs from CONVEYOR_DATABASE_URL"},
		{name: "file with no URL names a different backend", existing: urlLessOtherBackend, want: "does not match these initialization answers; refusing"},
		{name: "file with another URL names a different backend", existing: legacy(singleStoreURL, nil), want: "does not match these initialization answers; refusing"},
		{name: "file names a different workspace", existing: legacy(initFixtureURL, func(a *initAnswers) { a.WorkspaceID = "other" }), want: "does not match these initialization answers"},
		{name: "file names a different repository", existing: legacy(initFixtureURL, func(a *initAnswers) { a.RepositoryName = "other" }), want: "does not match these initialization answers"},
		{name: "file with a malformed pool size", existing: []byte("database: {url: \"" + initFixtureURL + "\", max_conns: \"" + initFixtureURL + "\"}\n"), want: "load existing deployment config"},
		{name: "file with an unknown backend", existing: []byte("database: {backend: bogus, url: \"" + initFixtureURL + "\"}\n"), want: "load existing deployment config"},
		{name: "file that is not YAML", existing: []byte("database: {url: \"" + initFixtureURL + "\"\n"), want: "load existing deployment config"},
		{name: "bootstrap failure", prepare: func(s *initFixtureStore) { s.failBootstrap = driverText("bootstrap") }, want: "bootstrap"},
		{name: "operator resolution failure", prepare: func(s *initFixtureStore) { s.failVerify = driverText("verify") }, want: "resolve first operator"},
		{name: "workspace creation failure", prepare: func(s *initFixtureStore) { s.failCreate = driverText("create") }, want: "create first workspace"},
		{name: "workspace read failure after a conflict", prepare: func(s *initFixtureStore) {
			s.failCreate = store.ErrWorkspaceConflict
			s.failGetWorkspace = driverText("read")
		}, want: "inspect existing workspace"},
		{name: "sign-in link failure", prepare: func(s *initFixtureStore) { s.failIssue = driverText("issue") }, want: "safe to retry", published: []string{"conveyor.yaml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "conveyor.yaml")
			if tc.existing != nil {
				if err := os.WriteFile(path, tc.existing, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			fixture := useInitFixtureStore(t, nil)
			if tc.prepare != nil {
				tc.prepare(fixture)
			}
			logged := captureInitLog(t)
			var output strings.Builder
			err := initializeDeployment(t.Context(), &output, path, answers, nil)
			if err == nil {
				t.Fatal("refusal returned no error")
			}
			assertNoInitSecret(t, "error", err.Error())
			if strings.Contains(err.Error(), otherPassword) || strings.Contains(output.String(), otherPassword) || strings.Contains(logged.String(), otherPassword) {
				t.Error("refusal repeats the password the file states")
			}
			assertNoInitSecret(t, "output", output.String())
			assertNoInitSecret(t, "log", logged.String())
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error does not contain %q", tc.want)
			}
			if fixture.linksIssued != tc.linksMade {
				t.Errorf("refusal issued %d sign-in links", fixture.linksIssued)
			}
			if signInTokenFromOutput(t, output.String()) != "" {
				t.Error("refusal printed a sign-in link")
			}
			switch {
			case tc.existing != nil:
				if after, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(after, tc.existing) {
					t.Errorf("existing file changed (read err %v)", readErr)
				}
				assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
			default:
				assertOnlyDirectoryEntries(t, directory, tc.published...)
			}
		})
	}
}

// The real backends refuse without a reachable database. A malformed or
// unreachable connection string reaches the operator through the driver's own
// error text, which must hold no password, and leaves no staged file.
func TestInitDriverFailuresHoldNoPassword(t *testing.T) {
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	const head, tail = "fixture-pw-head-a1", "fixture-pw-tail-b2"
	for _, tc := range []struct{ name, raw string }{
		{"postgres password with a colon in an unparseable URL", "postgres://" + initFixtureUser + ":" + head + ":" + tail + "@" + initFixtureHost + ":notaport/db"},
		{"postgres password with a slash", "postgres://" + initFixtureUser + ":" + head + "/" + tail + "@" + initFixtureHost + "/db"},
		{"postgres malformed keyword string", "host=" + initFixtureHost + " password='" + head + " " + tail + "' broken"},
		{"postgres unreachable", "postgres://" + initFixtureUser + ":" + head + "@127.0.0.1:1/db?connect_timeout=1"},
		{"singlestore unparseable URL", "singlestore://" + initFixtureUser + ":" + head + ":" + tail + "@" + initFixtureHost + ":notaport/db"},
		{"singlestore unreachable", "singlestore://" + initFixtureUser + ":" + head + "@127.0.0.1:1/db"},
		{"mysql malformed DSN", initFixtureUser + ":" + head + "@tcp(127.0.0.1:1/db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			t.Setenv("CONVEYOR_DATABASE_URL", tc.raw)
			logged := captureInitLog(t)
			var output strings.Builder
			err := initializeDeployment(t.Context(), &output, filepath.Join(directory, "conveyor.yaml"), initFixtureAnswers(), nil)
			if err == nil {
				t.Fatal("init reached a store through a broken connection string")
			}
			for _, part := range []string{head, tail} {
				if strings.Contains(err.Error(), part) || strings.Contains(output.String(), part) || strings.Contains(logged.String(), part) {
					t.Error("failure text holds part of the password")
				}
			}
			if strings.Contains(err.Error(), tc.raw) {
				t.Error("failure text holds the connection string")
			}
			assertOnlyDirectoryEntries(t, directory)
		})
	}
}

// A collision created nothing, so it must not look like success: no published
// file, no staged file, no sign-in link, and no "already initialized" line. The
// volatile store applies the same conflict rule as the two durable backends
// (runWorkspaceNameUniqueness); assertInitCollisionsRefused proves it on each.
func TestInitRefusesWorkspaceCollision(t *testing.T) {
	first := initFixtureAnswers()
	for _, tc := range []struct {
		name string
		id   string
		as   string
		want string
	}{
		{"taken name with a new ID", "other", first.WorkspaceName, "is taken by another workspace"},
		{"taken name in another case with a new ID", "other", strings.ToUpper(first.WorkspaceName), "is taken by another workspace"},
		{"same ID with a different name", first.WorkspaceID, "Renamed", "already exists with the name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := useInitFixtureStore(t, nil)
			logged := captureInitLog(t)
			var output strings.Builder
			if err := initializeDeployment(t.Context(), &output, filepath.Join(t.TempDir(), "conveyor.yaml"), first, nil); err != nil {
				t.Fatalf("first init failed: %v", err)
			}
			issuedBefore := fixture.linksIssued
			answers := first
			answers.WorkspaceID, answers.WorkspaceName = tc.id, tc.as
			directory := t.TempDir()
			path := filepath.Join(directory, "conveyor.yaml")
			output.Reset()
			err := initializeDeployment(t.Context(), &output, path, answers, nil)
			if err == nil {
				t.Fatal("collision returned no error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("collision error = %v", err)
			}
			assertNoInitSecret(t, "collision error", err.Error())
			assertNoInitSecret(t, "collision output", output.String())
			assertNoInitSecret(t, "collision log", logged.String())
			if output.String() != "" {
				t.Errorf("collision printed %d bytes, want nothing", output.Len())
			}
			if fixture.linksIssued != issuedBefore {
				t.Error("collision issued a sign-in link")
			}
			assertOnlyDirectoryEntries(t, directory)
			workspaces, err := fixture.ListWorkspaces(store.WithActor(t.Context(), store.SystemActor()))
			if err != nil || len(workspaces) != 1 || workspaces[0].ID != first.WorkspaceID || workspaces[0].Name != first.WorkspaceName {
				t.Fatalf("workspaces=%+v err=%v", workspaces, err)
			}
			// The same ID and name stays a safe rerun, even at a new config path.
			output.Reset()
			if err = initializeDeployment(t.Context(), &output, path, first, nil); err != nil {
				t.Fatalf("safe rerun after the refusal failed: %v", err)
			}
			if !strings.Contains(output.String(), "already initialized; issuing a fresh") || signInTokenFromOutput(t, output.String()) == "" {
				t.Fatal("safe rerun did not report the completed deployment and a fresh link")
			}
			if _, err = os.Stat(path); err != nil {
				t.Fatalf("safe rerun published no file: %v", err)
			}
			assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
		})
	}
}

// A workspace read that fails after a conflict is a failure to decide, never a
// collision answer and never a success.
func TestInitReportsWorkspaceReadFailureAfterConflict(t *testing.T) {
	fixture := useInitFixtureStore(t, nil)
	fixture.failCreate = store.ErrWorkspaceConflict
	fixture.failGetWorkspace = errors.New("connection reset")
	directory := t.TempDir()
	var output strings.Builder
	err := initializeDeployment(t.Context(), &output, filepath.Join(directory, "conveyor.yaml"), initFixtureAnswers(), nil)
	if err == nil || !strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "is taken") {
		t.Fatalf("error = %v", err)
	}
	if !errors.Is(err, fixture.failGetWorkspace) {
		t.Fatal("scrubbed error lost its cause")
	}
	if fixture.linksIssued != 0 || output.String() != "" {
		t.Fatalf("links=%d output bytes=%d", fixture.linksIssued, output.Len())
	}
	assertOnlyDirectoryEntries(t, directory)
}

func TestDatabaseURLSecretsCoversEachForm(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"postgres://u:plain@h/db", "plain"},
		{"postgres://u:a:b@h:bad/db", "a:b"},
		{"postgres://u:a%40b@h/db", "a@b"},
		{"postgres://u:a%40b@h/db", "a%40b"},
		{"postgres://u@h/db?password=query-pw&sslmode=disable", "query-pw"},
		{"host=h password='quoted pw' dbname=d", "quoted pw"},
		{"host=h password=plain-kw dbname=d", "plain-kw"},
		{"root:dsn-pw@tcp(h:3306)/db?param=a@b", "dsn-pw"},
		{"root:dsn:pw@unix(/tmp/s)/db", "dsn:pw"},
	} {
		found := false
		for _, value := range databaseURLSecrets(tc.raw) {
			found = found || value == tc.want
		}
		if !found {
			t.Errorf("no extracted value equals the expected form %q of a fixture password", tc.want)
		}
	}
	if values := databaseURLSecrets("  "); values != nil {
		t.Fatalf("blank string yields %d values", len(values))
	}
}

// TestInitProcessHelper runs the real CLI entry point in a child process, so a
// test can observe the exit status and both output streams.
func TestInitProcessHelper(t *testing.T) {
	if os.Getenv(initProcessHelperEnv) != "1" {
		t.Skip("child process helper")
	}
	os.Args = append([]string{"conveyor"}, strings.Split(os.Getenv(initProcessHelperArgsEnv), "\x1f")...)
	main()
	os.Exit(0)
}

// initCommandArgs gives every answer as a flag.
func initCommandArgs(configPath string, answers initAnswers) []string {
	return []string{
		"--config", configPath, "--organization", answers.Organization, "--operator-name", answers.OperatorName,
		"--operator-email", answers.OperatorEmail, "--workspace-id", answers.WorkspaceID, "--workspace-name", answers.WorkspaceName,
		"--repository-name", answers.RepositoryName, "--repository-url", answers.RepositoryURL, "--default-branch", answers.BaseBranch,
	}
}

// runInitProcess runs `conveyor init` in a child process with the parent's
// environment and returns its exit status and output streams.
func runInitProcess(t *testing.T, configPath string, answers initAnswers) (int, string, string) {
	t.Helper()
	args := append([]string{"init"}, initCommandArgs(configPath, answers)...)
	command := exec.Command(os.Args[0], "-test.run=^TestInitProcessHelper$")
	command.Dir = t.TempDir()
	home := t.TempDir()
	command.Env = append(os.Environ(), initProcessHelperEnv+"=1", initProcessHelperArgsEnv+"="+strings.Join(args, "\x1f"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	status := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		status = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("start init process: %v", err)
	}
	return status, stdout.String(), stderr.String()
}

// The installed binary reports a refusal as a nonzero exit with a secret-free
// stderr, here with a connection string no driver accepts.
func TestInitProcessExitsNonzeroWithoutPassword(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://"+initFixtureUser+":fixture-pw-head-a1:fixture-pw-tail-b2@"+initFixtureHost+":notaport/db")
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	directory := t.TempDir()
	status, stdout, stderr := runInitProcess(t, filepath.Join(directory, "conveyor.yaml"), initFixtureAnswers())
	if status != 1 {
		t.Fatalf("exit status = %d, want 1", status)
	}
	for _, part := range []string{"fixture-pw-head-a1", "fixture-pw-tail-b2"} {
		if strings.Contains(stdout, part) || strings.Contains(stderr, part) {
			t.Error("process output holds part of the password")
		}
	}
	if !strings.Contains(stderr, "error: initialize postgres store") {
		t.Errorf("stderr has %d bytes and no store error", len(stderr))
	}
	assertOnlyDirectoryEntries(t, directory)
}

// yamlUnrecognizedText is the config package's text for an unrecognized decoder
// error.
const yamlUnrecognizedText = "unrecognized YAML decode error"

// The installed binary reports an existing file's type error by line and
// expected type. The misplaced value stays out of stdout and stderr, whether
// yaml.v3 would print it in full or by its first 7 bytes
// (req-security-boundaries REQ-2).
func TestInitProcessTypeErrorDropsMisplacedValue(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", initFixtureURL)
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	for _, tc := range []struct{ name, value, printed string }{
		{name: "value yaml.v3 prints in full", value: "Zq7Kp3x-pw", printed: "Zq7Kp3x-pw"},
		{name: "value yaml.v3 prints by prefix", value: "Yt5Rm8w-fixture-secret-value", printed: "Yt5Rm8w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "conveyor.yaml")
			document := "workspace: demo\nmax_bounces: " + tc.value + "\n"
			if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
				t.Fatal(err)
			}
			status, stdout, stderr := runInitProcess(t, path, initFixtureAnswers())
			if status != 1 {
				t.Fatalf("exit status = %d, want 1", status)
			}
			if strings.Contains(stdout, tc.printed) || strings.Contains(stderr, tc.printed) {
				t.Fatal("process output holds the misplaced value")
			}
			for _, want := range []string{"load existing deployment config", "line 2:", "cannot unmarshal !!str into int"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != document {
				t.Error("existing file changed")
			}
		})
	}
}

// A tagged or aliased value takes yaml.v3's plain errors instead of its type
// errors, and the installed binary's output still holds no value. The control is
// the same file with a well-formed tagged value, which gets past the decoder.
func TestInitProcessTaggedValueDropsMisplacedValue(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", initFixtureURL)
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	const value = "Zq7Kp3x-pw"
	run := func(t *testing.T, line string) (int, string, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		if err := os.WriteFile(path, []byte("workspace: demo\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return runInitProcess(t, path, initFixtureAnswers())
	}
	for _, tc := range []struct{ name, line, want string }{
		{name: "int tag", line: "max_bounces: !!int " + value, want: "line 2: cannot decode !!str as a !!int (expected int)"},
		{name: "bool tag", line: "max_bounces: !!bool " + value, want: "line 2: cannot decode !!str as a !!bool (expected int)"},
		{name: "binary tag", line: "max_bounces: !!binary " + value, want: "line 2: !!binary value contains invalid base64 data (expected int)"},
		{name: "custom tag", line: "max_bounces: !" + value + " x", want: "line 2: cannot unmarshal value into int"},
		{name: "undefined alias", line: "max_bounces: *" + value, want: "line 2: unknown anchor referenced (expected int)"},
		{name: "time key", line: "issue_publication: {enabled_at: " + value + "}", want: "line 2: cannot unmarshal value into time.Time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, stdout, stderr := run(t, tc.line)
			if status != 1 {
				t.Fatalf("exit status = %d, want 1", status)
			}
			if strings.Contains(stdout, value) || strings.Contains(stderr, value) {
				t.Fatal("process output holds the misplaced value")
			}
			if !strings.Contains(stderr, "load existing deployment config") || !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr lacks %q: %s", tc.want, stderr)
			}
		})
	}
	t.Run("control", func(t *testing.T) {
		_, _, stderr := run(t, "max_bounces: !!int 3")
		for _, refused := range []string{"cannot decode", "cannot unmarshal", yamlUnrecognizedText} {
			if strings.Contains(stderr, refused) {
				t.Errorf("well-formed tagged value was refused by the decoder: %s", stderr)
			}
		}
	})
}

// A value that decodes and then breaks a validator rule stays out of the
// installed binary's stdout and stderr, for a site in internal/config/deployment.go
// and a site in internal/config/config.go, while the field path and rule remain.
// Each control states an accepted value beside a later refusal, so the rule judged
// the value and the output would show a printed one (req-security-boundaries REQ-2).
func TestInitProcessValidatorRefusalDropsMisplacedValue(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", initFixtureURL)
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	const value = "sk-live-FAKE0123456789"
	const effortRule = "must be minimal, low, medium, or high"
	run := func(t *testing.T, document string) (int, string, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		if err := os.WriteFile(path, []byte("workspace: demo\n"+document), 0o600); err != nil {
			t.Fatal(err)
		}
		return runInitProcess(t, path, initFixtureAnswers())
	}
	triage := func(body string) string {
		return "execution_settings: {control_plane: {triage: {model: fixture-model, " + body + "}}}\n"
	}
	planning := func(body string) string {
		return "execution_settings: {control_plane: {triage: {model: fixture-model}, planning: {" + body + "}}}\n"
	}
	for _, tc := range []struct{ name, document, want string }{
		{"deployment.go plain", triage("effort: " + value), "execution_settings.control_plane.triage.effort " + effortRule},
		{"deployment.go tagged", triage("effort: !!str " + value), "execution_settings.control_plane.triage.effort " + effortRule},
		{"deployment.go aliased", "pack_dir: &misplaced " + value + "\n" + triage("effort: *misplaced"), "execution_settings.control_plane.triage.effort " + effortRule},
		{"config.go plain", planning("effort: " + value), "execution_settings.control_plane.planning.effort " + effortRule},
		{"config.go tagged", planning("effort: !!str " + value), "execution_settings.control_plane.planning.effort " + effortRule},
		{"config.go aliased", "pack_dir: &misplaced " + value + "\n" + planning("effort: *misplaced"), "execution_settings.control_plane.planning.effort " + effortRule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, stdout, stderr := run(t, tc.document)
			if status != 1 {
				t.Fatalf("exit status = %d, want 1", status)
			}
			if strings.Contains(stdout, value) || strings.Contains(stderr, value) {
				t.Fatal("process output holds the misplaced value")
			}
			if !strings.Contains(stderr, "load existing deployment config") || !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr lacks %q: %s", tc.want, stderr)
			}
		})
	}
	for _, tc := range []struct{ name, document, later, rule string }{
		{"deployment.go control", triage("effort: low, timeout: not-a-duration"), "execution_settings.control_plane.triage.timeout must be a positive duration", "triage.effort"},
		{"config.go control", planning("effort: low, timeout: not-a-duration"), "execution_settings.control_plane.planning.timeout must be a positive duration", "planning.effort"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, stderr := run(t, tc.document)
			if strings.Contains(stderr, tc.rule) || !strings.Contains(stderr, tc.later) {
				t.Errorf("accepted value did not reach the later refusal: %s", stderr)
			}
		})
	}
}

// paddedHandoffCases are the connection strings the handoff tests run on each
// durable backend. Each names the identity the server must see.
func paddedHandoffCases() []struct {
	name, backendName string
	probe             func(*testing.T) *connprobe.Probe
	connection        func(addr string) string
} {
	return []struct {
		name, backendName string
		probe             func(*testing.T) *connprobe.Probe
		connection        func(addr string) string
	}{
		{"postgres", "postgres", connprobe.Postgres, func(addr string) string {
			return "postgres://" + initFixtureUser + ":" + initFixturePassword + "@" + addr + "/" + initFixtureDatabase + "?sslmode=disable&connect_timeout=2"
		}},
		{"singlestore URL", "singlestore", connprobe.MySQL, func(addr string) string {
			return "singlestore://" + initFixtureUser + ":" + initFixturePassword + "@" + addr + "/" + initFixtureDatabase
		}},
		{"singlestore DSN", "singlestore", connprobe.MySQL, func(addr string) string {
			return initFixtureUser + ":" + initFixturePassword + "@tcp(" + addr + ")/" + initFixtureDatabase
		}},
	}
}

// The handoff: init accepts a padded CONVEYOR_DATABASE_URL and publishes a file
// that names only the backend. Loading that file the way conveyord does and
// opening its Database, the call cmd/conveyord/main.go makes, reaches the same
// user and database as the URL init opened. The loader stays untrimmed
// (req-deployment-and-releases REQ-2, AC-2.3).
func TestInitGeneratedConfigWithPaddedURLReachesTheDatabaseInitUsed(t *testing.T) {
	want := connprobe.Handshake{User: initFixtureUser, Database: initFixtureDatabase}
	for _, tc := range paddedHandoffCases() {
		t.Run(tc.name, func(t *testing.T) {
			probe := tc.probe(t)
			raw := tc.connection(probe.Addr)
			padded := "  " + raw + " \n"
			path := filepath.Join(t.TempDir(), "conveyor.yaml")
			useInitFixtureStore(t, nil)
			var initDatabase config.Database
			fixtureOpen := initOpenStore
			initOpenStore = func(ctx context.Context, database config.Database) (store.Backend, error) {
				initDatabase = database
				return fixtureOpen(ctx, database)
			}
			t.Setenv("CONVEYOR_DATABASE_URL", padded)
			var output strings.Builder
			if err := initializeDeployment(t.Context(), &output, path, initFixtureAnswers(), nil); err != nil {
				t.Fatalf("init refused a padded URL: %v", err)
			}
			if initDatabase.URL != raw || initDatabase.Backend != tc.backendName {
				t.Fatalf("init opened backend %q with the trimmed URL=%t", initDatabase.Backend, initDatabase.URL == raw)
			}
			published, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			assertDatabaseNodeIsBackendOnly(t, published, tc.backendName)
			if strings.Contains(string(published), initFixturePassword) || strings.Contains(output.String(), initFixturePassword) {
				t.Fatal("the file or output holds the password")
			}
			loaded, err := config.LoadDeployment(path, nil)
			if err != nil {
				t.Fatal("generated file does not load")
			}
			if loaded.Database.URL != padded {
				t.Fatal("the loader no longer returns the environment value untrimmed")
			}
			ctx := store.WithActor(t.Context(), store.SystemActor())
			for label, database := range map[string]config.Database{"init's database": initDatabase, "the daemon's loaded database": loaded.Database} {
				_, _, openErr := backend.OpenWithStats(ctx, database)
				if openErr == nil {
					t.Fatalf("%s: the probe accepted no session, so the open must fail", label)
				}
				if strings.Contains(openErr.Error(), initFixturePassword) || strings.Contains(openErr.Error(), "connection string") {
					t.Fatalf("%s: the open stopped before connection setup or repeated the password", label)
				}
				probe.Require(t, label, want)
			}
		})
	}
}

// Each host-local command that reads the variable reaches connection setup
// through its real open path with a padded value, and prints no password.
func TestHostLocalCommandsReachConnectionSetupWithPaddedURL(t *testing.T) {
	t.Setenv("CONVEYOR_API_TOKEN", initFixtureToken)
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
	want := connprobe.Handshake{User: initFixtureUser, Database: initFixtureDatabase}
	for _, tc := range paddedHandoffCases() {
		t.Run(tc.name, func(t *testing.T) {
			probe := tc.probe(t)
			t.Setenv("CONVEYOR_DATABASE_URL", "\t"+tc.connection(probe.Addr)+"  \n")
			logged := captureInitLog(t)
			directory := t.TempDir()
			var initOutput strings.Builder
			initErr := initializeDeployment(t.Context(), &initOutput, filepath.Join(directory, "conveyor.yaml"), initFixtureAnswers(), nil)
			if initErr == nil {
				t.Fatal("init: the probe accepted no session, so the open must fail")
			}
			probe.Require(t, "init", want)
			assertOnlyDirectoryEntries(t, directory)
			command := userCmd()
			var userOutput strings.Builder
			command.SetOut(&userOutput)
			command.SetErr(&userOutput)
			command.SetArgs([]string{"issue-link", "owner@example.test"})
			command.SilenceErrors, command.SilenceUsage = true, true
			userErr := command.ExecuteContext(store.WithActor(t.Context(), store.SystemActor()))
			if userErr == nil {
				t.Fatal("user issue-link: the probe accepted no session, so the open must fail")
			}
			probe.Require(t, "user issue-link", want)
			for label, text := range map[string]string{"init error": initErr.Error(), "init output": initOutput.String(), "user error": userErr.Error(), "user output": userOutput.String(), "log": logged.String()} {
				if strings.Contains(text, initFixturePassword) {
					t.Errorf("%s holds the password", label)
				}
			}
		})
	}
}

// addressRefusal is written out here, so a change to the message the two host
// commands share shows up as a failure.
const addressRefusal = "Set --public-url or CONVEYOR_PUBLIC_URL to an absolute HTTP or HTTPS address with a host and no credentials, query or fragment."

// addressSecret stands for a password in a refused address. No refusal repeats it.
const addressSecret = "fixture-address-pw-6d0"

// publicAddressCase is one combination of the flag and the environment variable.
// A nil value means not given. base is what the link starts with, and is empty
// when the command must refuse.
type publicAddressCase struct {
	name           string
	flag, variable *string
	base           string
}

func publicAddressCases() []publicAddressCase {
	text := func(value string) *string { return &value }
	type source struct {
		name  string
		value *string
		base  string
	}
	flags := []source{
		{"absent", nil, ""}, {"empty", text(""), ""},
		{"invalid", text("https://person:" + addressSecret + "@flag.example"), ""},
		{"valid", text("https://flag.example/team/"), "https://flag.example/team"},
	}
	variables := []source{
		{"absent", nil, ""}, {"empty", text(""), ""},
		{"invalid", text("https://person:" + addressSecret + "@variable.example"), ""},
		{"valid", text("https://variable.example/"), "https://variable.example"},
	}
	var cases []publicAddressCase
	for _, flag := range flags {
		for _, variable := range variables {
			base := flag.base
			if flag.value == nil {
				base = variable.base
			}
			cases = append(cases, publicAddressCase{"flag " + flag.name + ", variable " + variable.name, flag.value, variable.value, base})
		}
	}
	valid := text("https://variable.example")
	refused := map[string]string{
		"whitespace only": " \t\n", "space inside": "https://h.example/a b", "space before the path": "https://h.example /", "tab inside": "https://h.exam\tple",
		"line break inside": "https://h.example/a\nb", "control character": "https://h.example/a\x01b", "delete character": "https://h.example/a\x7fb",
		"no-break space": "https://h.example/a\u00a0b", "direction mark": "https://h.example/\u202egro",
		"relative": "/conveyor", "no scheme": "h.example", "no scheme with a port": "h.example:8080", "scheme-relative": "//h.example",
		"scheme only": "https://", "no host": "https:///x", "port without a host": "https://:443", "opaque": "https:h.example", "ftp": "ftp://h.example", "javascript": "javascript:alert(1)",
		"user": "https://" + addressSecret + "@h.example", "user and password": "https://person:" + addressSecret + "@h.example", "empty user": "https://@h.example",
		"query": "https://h.example/?next=" + addressSecret, "bare question mark": "https://h.example/?", "bare question mark after the host": "https://h.example?",
		"fragment": "https://h.example/#" + addressSecret, "bare number sign": "https://h.example/#", "bare number sign after the host": "https://h.example#",
		"malformed escape": "https://h.example/%zz",
	}
	// Each of these hosts or ports is one that no browser opens. The path holds
	// the secret, so a refusal that repeats any part of the address shows.
	for name, host := range map[string]string{
		"name in brackets": "[example.com]", "IPv4 in brackets": "[1.2.3.4]", "empty brackets": "[]", "double brackets": "[[::1]]",
		"IPv6 with a zone": "[fe80::1%25eth0]", "open bracket": "[::1", "text after the bracket": "[::1]x",
		"repeated port": "example.com:443:443", "repeated port after IPv6": "[::1]:443:443", "IPv6 without brackets": "::1", "IPv6 without brackets with a port": "::1:443",
		"port above the limit": "h.example:65536", "very long port": "h.example:99999999999999999999", "port with a letter": "h.example:8a", "negative port": "h.example:-1",
		"less-than sign in the host": "h<.example", "greater-than sign in the host": "h>.example", "caret in the host": "h^.example", "vertical bar in the host": "h|.example",
		"backslash in the host": "h\\.example", "opening bracket in the host": "h[.example", "closing bracket in the host": "h].example",
		"percent sign in the host": "h%.example", "encoded percent sign in the host": "h%25.example", "encoded less-than sign in the host": "h%3C.example",
		"encoded control character in the host": "h%01.example", "encoded delete character in the host": "h%7F.example",
		"first IPv4 part too large": "256.1.1.1", "last IPv4 part too large": "1.2.3.256", "very long IPv4 part": "1.2.99999999999999999999.4",
	} {
		refused[name] = "https://" + host + "/" + addressSecret
	}
	for name, address := range refused {
		cases = append(cases,
			publicAddressCase{"refused/" + name + " by flag over a valid variable", text(address), valid, ""},
			publicAddressCase{"refused/" + name + " by variable", nil, text(address), ""})
	}
	for name, address := range map[string][2]string{
		"HTTP loopback address": {"http://127.0.0.1:8080", "http://127.0.0.1:8080"}, "HTTP loopback name": {"http://localhost:8080/", "http://localhost:8080"},
		"IPv6 host": {"http://[::1]:8080/", "http://[::1]:8080"}, "outer whitespace": {" \t https://h.example/ \n", "https://h.example"},
		"MCP path": {"https://h.example/mcp", "https://h.example/mcp"}, "escaped prefix and host case": {"https://Host.Example/a%2Fb/", "https://Host.Example/a%2Fb"},
		"repeated trailing slashes": {"https://h.example/team//", "https://h.example/team"},
		"IPv6 host without a port":  {"https://[2001:db8::1]", "https://[2001:db8::1]"}, "IPv6 host with a prefix": {"https://[2001:DB8::1]/team/", "https://[2001:DB8::1]/team"},
		"IPv6 host that holds an IPv4 address": {"https://[::ffff:1.2.3.4]", "https://[::ffff:1.2.3.4]"},
		"highest port":                         {"https://h.example:65535/", "https://h.example:65535"}, "highest IPv4 address": {"http://255.255.255.255", "http://255.255.255.255"},
		"large number in a longer name": {"https://1.2.3.256.example/", "https://1.2.3.256.example"},
		"hyphen":                        {"https://my-host.example", "https://my-host.example"}, "underscore": {"https://my_host.example", "https://my_host.example"},
		"non-ASCII letters": {"https://m\u00fcnchen.example/", "https://m\u00fcnchen.example"}, "encoded non-ASCII letters": {"https://m%C3%BCnchen.example", "https://m%C3%BCnchen.example"},
		"upper-case letters": {"HTTPS://HOST.EXAMPLE/Team/", "HTTPS://HOST.EXAMPLE/Team"},
	} {
		cases = append(cases,
			publicAddressCase{"accepted/" + name + " by flag", text(address[0]), valid, address[1]},
			publicAddressCase{"accepted/" + name + " by variable", nil, text(address[0]), address[1]})
	}
	return cases
}

// setPublicAddress sets or removes the variable for one test and returns the
// arguments that carry the flag.
func setPublicAddress(t *testing.T, tc publicAddressCase) []string {
	t.Helper()
	t.Setenv(config.PublicURLEnv, "")
	if tc.variable == nil {
		if err := os.Unsetenv(config.PublicURLEnv); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Setenv(config.PublicURLEnv, *tc.variable)
	}
	if tc.flag == nil {
		return nil
	}
	return []string{"--public-url", *tc.flag}
}

// requireAddressRefusal requires the shared message and nothing else, and checks
// that neither stream repeats the refused address or holds a link value.
func requireAddressRefusal(t *testing.T, err error, stdout, stderr string) {
	t.Helper()
	if err == nil || err.Error() != addressRefusal {
		if err != nil && strings.Contains(err.Error(), addressSecret) {
			t.Fatal("the refusal repeats the given address")
		}
		t.Fatalf("error = %v, want %q", err, addressRefusal)
	}
	for stream, text := range map[string]string{"standard output": stdout, "standard error": stderr} {
		if strings.Contains(text, addressSecret) {
			t.Fatalf("%s repeats the given address", stream)
		}
		if strings.Contains(text, "cv_signin_") || strings.Contains(text, "/sign-in#") {
			t.Fatalf("%s holds a sign-in link or its value", stream)
		}
	}
}

// requireOnlyFullLink requires exactly one complete link for email, and no other
// copy of its value on either stream. It never prints the value.
func requireOnlyFullLink(t *testing.T, stdout, stderr, email, base, value string) {
	t.Helper()
	if value == "" {
		t.Fatal("no link was issued")
	}
	encoded := url.QueryEscape(value)
	printed := "Sign-in link for " + email + ":\n" + base + "/sign-in#token=" + encoded + "\n"
	if count := strings.Count(stdout, printed); count != 1 {
		t.Fatalf("standard output holds the full link for %s under %s %d times, want 1", email, base, count)
	}
	rest := strings.Replace(stdout, printed, "", 1) + stderr
	if strings.Contains(rest, value) || strings.Contains(rest, encoded) || strings.Contains(rest, "cv_signin_") {
		t.Fatal("the output holds a link value outside the one full link")
	}
}

// runInitCommand runs the command in this process and returns both streams.
func runInitCommand(t *testing.T, input io.Reader, args ...string) (string, string, error) {
	t.Helper()
	command := initCmd()
	command.SetIn(input)
	var stdout, stderr strings.Builder
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	err := command.ExecuteContext(t.Context())
	return stdout.String(), stderr.String(), err
}

// Init needs the address before it writes anything, prints one full link under
// it, and sends that link to the account that owns the deployment token.
func TestInitPublicOwnerLink(t *testing.T) {
	answers := initFixtureAnswers()
	freshCalls := []string{"open", "bootstrap owner@example.test", "verify owner@example.test", "create demo", "issue owner@example.test", "deliver owner@example.test fallback"}
	valid := "https://flag.example/team/"
	overOther := publicAddressCase{flag: &valid, variable: new(string)}
	*overOther.variable = "https://variable.example/"
	for _, tc := range publicAddressCases() {
		t.Run(tc.name, func(t *testing.T) {
			fixture := useInitFixtureStore(t, nil)
			logged := captureInitLog(t)
			directory := filepath.Join(t.TempDir(), "nested")
			path := filepath.Join(directory, "conveyor.yaml")
			args, base := initCommandArgs(path, answers), tc.base
			stdout, stderr, err := runInitCommand(t, failingReader{t}, append(args, setPublicAddress(t, tc)...)...)
			if base == "" {
				requireAddressRefusal(t, err, stdout, stderr+logged.String())
				if _, statErr := os.Stat(directory); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("the refusal left the config directory: %v", statErr)
				}
				workspaces, listErr := fixture.ListWorkspaces(store.WithActor(t.Context(), store.SystemActor()))
				if len(fixture.calls) != 0 || listErr != nil || len(workspaces) != 0 {
					t.Fatalf("the refusal reached the store: calls=%q workspaces=%d err=%v", fixture.calls, len(workspaces), listErr)
				}
				// The same observers see a run that gets an address.
				base = "https://flag.example/team"
				stdout, stderr, err = runInitCommand(t, failingReader{t}, append(args, setPublicAddress(t, overOther)...)...)
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fixture.calls, freshCalls) {
				t.Fatalf("calls = %q, want %q", fixture.calls, freshCalls)
			}
			requireOnlyFullLink(t, stdout, stderr+logged.String(), "owner@example.test", base, fixture.issued[0].Value)
			assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
		})
	}
	t.Run("rerun", func(t *testing.T) {
		fixture := useInitFixtureStore(t, nil)
		captureInitLog(t)
		directory := t.TempDir()
		path := filepath.Join(directory, "conveyor.yaml")
		if _, _, err := runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...); err != nil {
			t.Fatal(err)
		}
		ctx := store.WithActor(t.Context(), store.SystemActor())
		owner, err := fixture.Backend.VerifyPersonalAccessToken(ctx, initFixtureToken)
		if err != nil {
			t.Fatal(err)
		}
		published, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before, err := fixture.ListWorkspaces(ctx)
		if err != nil || len(before) != 1 {
			t.Fatalf("workspaces=%d err=%v", len(before), err)
		}
		invalid := "https://h.example/?"
		stdout, stderr, err := runInitCommand(t, failingReader{t}, append(initCommandArgs(path, answers), "--public-url", invalid)...)
		requireAddressRefusal(t, err, stdout, stderr)
		after, listErr := fixture.ListWorkspaces(ctx)
		if !reflect.DeepEqual(fixture.calls, freshCalls) || listErr != nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("the refused rerun changed the records: calls=%q err=%v", fixture.calls, listErr)
		}
		if data, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(data, published) {
			t.Fatalf("the refused rerun changed the file (read err %v)", readErr)
		}
		assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")

		other := answers
		other.OperatorEmail = "someone-else@example.test"
		stdout, stderr, err = runInitCommand(t, failingReader{t}, initCommandArgs(path, other)...)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout, "already initialized; issuing a fresh") {
			t.Fatal("the rerun did not report the completed deployment")
		}
		want := append(append([]string{}, freshCalls...), "open", "bootstrap someone-else@example.test", "verify owner@example.test", "create demo", "issue owner@example.test", "deliver owner@example.test fallback")
		if !reflect.DeepEqual(fixture.calls, want) {
			t.Fatalf("calls = %q, want %q", fixture.calls, want)
		}
		if fixture.issued[1].Value == fixture.issued[0].Value {
			t.Fatal("the rerun printed the earlier link")
		}
		requireOnlyFullLink(t, stdout, stderr, "owner@example.test", "https://conveyor.example", fixture.issued[1].Value)
		_, redeemed, err := fixture.RedeemSignInLink(ctx, signInTokenFromOutput(t, stdout))
		if err != nil || redeemed.ID != owner.ID {
			t.Fatalf("the link signed in %q, want the owner %q: %v", redeemed.ID, owner.ID, err)
		}
	})
}

// A failed check of the deployment token leaves nobody to send the link to, so
// init stops before it creates a workspace, publishes a file, or issues a link.
func TestInitOwnerVerificationStopsLink(t *testing.T) {
	fixture := useInitFixtureStore(t, nil)
	captureInitLog(t)
	answers := initFixtureAnswers()
	if _, _, err := runInitCommand(t, failingReader{t}, initCommandArgs(filepath.Join(t.TempDir(), "conveyor.yaml"), answers)...); err != nil {
		t.Fatal(err)
	}
	answers.OperatorEmail = "someone-else@example.test"
	directory := t.TempDir()
	path := filepath.Join(directory, "conveyor.yaml")
	fixture.calls, fixture.issued, fixture.linksIssued = nil, nil, 0
	fixture.failVerify = errors.New("token check unavailable")
	stdout, stderr, err := runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...)
	if err == nil || !errors.Is(err, fixture.failVerify) {
		t.Fatalf("error = %v, want the failed token check", err)
	}
	if want := []string{"open", "bootstrap someone-else@example.test", "verify failed"}; fixture.linksIssued != 0 || !reflect.DeepEqual(fixture.calls, want) {
		t.Fatalf("links=%d calls=%q, want no link and %q", fixture.linksIssued, fixture.calls, want)
	}
	if strings.Contains(stdout+stderr, "Sign-in link") || strings.Contains(stdout+stderr, "cv_signin_") {
		t.Fatal("the failed run printed a link")
	}
	assertOnlyDirectoryEntries(t, directory)

	fixture.failVerify, fixture.calls = nil, nil
	stdout, stderr, err = runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"open", "bootstrap someone-else@example.test", "verify owner@example.test", "create demo", "issue owner@example.test", "deliver owner@example.test fallback"}; !reflect.DeepEqual(fixture.calls, want) {
		t.Fatalf("calls = %q, want %q", fixture.calls, want)
	}
	requireOnlyFullLink(t, stdout, stderr, "owner@example.test", "https://conveyor.example", fixture.issued[0].Value)
	assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
}

// endedInput fails the test when init reads again after the input ended.
type endedInput struct {
	t     *testing.T
	text  io.Reader
	ended bool
}

func (r *endedInput) Read(buffer []byte) (int, error) {
	if r.ended {
		r.t.Error("init read standard input after it ended")
	}
	count, err := r.text.Read(buffer)
	r.ended = errors.Is(err, io.EOF)
	return count, err
}

// The address flag is no answer, so init still prompts. Input that ends early
// gives the remaining answers their defaults, and the refusal names what is
// still missing before it looks at the environment.
func TestInitPublicFlagPrompts(t *testing.T) {
	const address = "https://flag.example"
	run := func(t *testing.T, path, input string) (string, string, error) {
		t.Helper()
		return runInitCommand(t, &endedInput{t: t, text: strings.NewReader(input)}, "--config", path, "--public-url", address)
	}
	fixture := useInitFixtureStore(t, nil)
	captureInitLog(t)
	directory := filepath.Join(t.TempDir(), "nested")
	path := filepath.Join(directory, "conveyor.yaml")
	t.Run("ends after two answers", func(t *testing.T) {
		for _, name := range []string{"CONVEYOR_DATABASE_URL", "CONVEYOR_API_TOKEN", config.PublicURLEnv, config.LLMAPIKeyEnv, config.DeprecatedLLMAPIKeyEnv} {
			t.Setenv(name, "")
		}
		stdout, _, err := run(t, path, "Prompt Org\nPrompt Operator\n")
		if err == nil || err.Error() != "missing required init answers: --repository-url (repository URL)" {
			t.Fatalf("error = %v, want only the repository URL named", err)
		}
		if !strings.Contains(stdout, "Organization name [") || !strings.Contains(stdout, "First operator email [") {
			t.Fatal("the address flag turned the prompts off")
		}
		if _, statErr := os.Stat(directory); !errors.Is(statErr, os.ErrNotExist) || len(fixture.calls) != 0 {
			t.Fatalf("the refusal wrote state: directory err=%v calls=%q", statErr, fixture.calls)
		}
	})
	complete := "Prompt Org\nPrompt Operator\nowner@example.test\nprompt\nPrompt\napp\nhttps://github.com/example/app"
	for _, tc := range []struct{ name, input, branch string }{
		{"last line without a line break", complete + "\ntrunk", "trunk"},
		{"ends in the repository URL", complete, "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := useInitFixtureStore(t, nil)
			target := path
			if tc.branch == "main" {
				target = filepath.Join(t.TempDir(), "conveyor.yaml")
			}
			stdout, stderr, err := run(t, target, tc.input)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := config.LoadDeployment(target, nil)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Workspace != "prompt" || loaded.Repos[0].URL != "https://github.com/example/app" || loaded.Repos[0].Base != tc.branch {
				t.Fatalf("written answers = workspace %q repository %+v, want branch %q", loaded.Workspace, loaded.Repos[0], tc.branch)
			}
			requireOnlyFullLink(t, stdout, stderr, "owner@example.test", address, own.issued[0].Value)
		})
	}
	t.Run("a read failure is not an end", func(t *testing.T) {
		broken := errors.New("input device failed")
		_, _, err := runInitCommand(t, io.MultiReader(strings.NewReader("Prompt Org\n"), iotest.ErrReader(broken)), "--config", filepath.Join(t.TempDir(), "conveyor.yaml"))
		if !errors.Is(err, broken) || !strings.Contains(err.Error(), "read first operator display name") {
			t.Fatalf("error = %v, want the read failure", err)
		}
	})
}

// One refusal names every empty answer in the order init asks for them.
func TestInitMissingFieldsInOrder(t *testing.T) {
	fields := append([]initAnswerField(nil), initAnswerFields()...)
	for i := range fields {
		switch fields[i].flag {
		case "organization", "operator-email", "workspace-name", "default-branch":
			fields[i].defaultValue = ""
		}
	}
	answers := initAnswers{}
	for _, field := range fields {
		*field.destination(&answers) = field.defaultValue
	}
	answers.OperatorName, answers.WorkspaceID, answers.RepositoryName = "Fixture Operator", "demo", "app"
	answers.WorkspaceName = " \t"
	err := missingInitAnswersInOrder(fields, answers)
	const want = "missing required init answers: --organization (organization name), --operator-email (first operator email), --workspace-name (workspace name), --repository-url (repository URL), --default-branch (default branch)"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if err := missingInitAnswersInOrder(fields, initFixtureAnswers()); err != nil {
		t.Fatalf("complete answers were refused: %v", err)
	}
}

// Init decides whether the server needs a model key from the settings the
// server will load, for a new file and for an existing one.
func TestInitLoadedHostKey(t *testing.T) {
	answers := initFixtureAnswers()
	generated, err := defaultInitConfig(initFixtureURL, answers)
	if err != nil {
		t.Fatal(err)
	}
	policyOnly, err := config.MarshalDeployment(&generated)
	if err != nil {
		t.Fatal(err)
	}
	explicit := append(append([]byte{}, policyOnly...), []byte("execution_settings: {control_plane: {triage: {model: fixture-triage}, planning: {model: fixture-planning}}}\n")...)
	for _, tc := range []struct {
		name     string
		existing []byte
	}{
		{"new file", nil}, {"existing file with policy only", policyOnly}, {"existing file with explicit models", explicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := useInitFixtureStore(t, nil)
			captureInitLog(t)
			t.Setenv(config.LLMAPIKeyEnv, "")
			t.Setenv(config.DeprecatedLLMAPIKeyEnv, "")
			directory := filepath.Join(t.TempDir(), "nested")
			path := filepath.Join(directory, "conveyor.yaml")
			if tc.existing != nil {
				if err := os.Mkdir(directory, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, tc.existing, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...)
			if err == nil || !strings.Contains(err.Error(), "CONVEYOR_LLM_API_KEY is required for in-process triage and planning") {
				t.Fatalf("error = %v, want the missing key", err)
			}
			if len(fixture.calls) != 0 {
				t.Fatalf("init reached the store without a key: %q", fixture.calls)
			}
			if tc.existing == nil {
				if _, statErr := os.Stat(directory); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("init staged a file without a key: %v", statErr)
				}
			} else {
				assertOnlyDirectoryEntries(t, directory, "conveyor.yaml")
			}
			t.Setenv(config.LLMAPIKeyEnv, "fixture-llm-key")
			if _, _, err = runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...); err != nil {
				t.Fatalf("init with a key: %v", err)
			}
			if len(fixture.calls) == 0 || fixture.calls[0] != "open" || fixture.linksIssued != 1 {
				t.Fatalf("calls with a key = %q", fixture.calls)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || (tc.existing != nil && !bytes.Equal(after, tc.existing)) {
				t.Fatalf("existing file changed (read err %v)", readErr)
			}
		})
	}
	t.Run("a file that does not load is reported first", func(t *testing.T) {
		fixture := useInitFixtureStore(t, nil)
		t.Setenv(config.LLMAPIKeyEnv, "")
		t.Setenv(config.DeprecatedLLMAPIKeyEnv, "")
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		if err := os.WriteFile(path, []byte("workspace: demo\nmax_bounces: many\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runInitCommand(t, failingReader{t}, initCommandArgs(path, answers)...)
		if err == nil || !strings.Contains(err.Error(), "load existing deployment config") || strings.Contains(err.Error(), "API_KEY") || len(fixture.calls) != 0 {
			t.Fatalf("error = %v calls=%q, want the file named before the key", err, fixture.calls)
		}
	})
}

// The setup guide shows one block that states the models. Added to the file init
// wrote, the published bytes load and take effect.
func TestInitGuideControlPlaneExample(t *testing.T) {
	useInitFixtureStore(t, nil)
	captureInitLog(t)
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if _, _, err := runInitCommand(t, failingReader{t}, initCommandArgs(path, initFixtureAnswers())...); err != nil {
		t.Fatal(err)
	}
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.ParseDeployment(generated, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	builtIn := initHostStage{"gpt-5.6-luna", "high", "20m"}
	requireInitHostSettings(t, loaded, builtIn, builtIn)
	var published []byte
	for _, guide := range []string{
		filepath.Join("..", "..", "docs", "playbooks", "conveyor-install.md"),
		filepath.Join("skills_assets", "conveyor-install", "conveyor-install.md"),
	} {
		text, err := os.ReadFile(guide)
		if err != nil {
			t.Fatal(err)
		}
		if published == nil {
			published = text
		} else if !bytes.Equal(text, published) {
			t.Fatal("the two copies of the setup guide differ")
		}
		_, section, found := strings.Cut(string(text), "\n### 6.3 ")
		section, _, ended := strings.Cut(section, "\n### 6.4 ")
		if !found || !ended {
			t.Fatalf("%s has no section 6.3 followed by 6.4", guide)
		}
		parts := strings.Split(section, "```yaml\n")
		if len(parts) != 2 {
			t.Fatalf("%s section 6.3 shows %d YAML blocks, want 1", guide, len(parts)-1)
		}
		block, _, closed := strings.Cut(parts[1], "```\n")
		if !closed {
			t.Fatalf("%s section 6.3 does not close its YAML block", guide)
		}
		edited, err := config.ParseDeployment(append(append([]byte{}, generated...), block...), path, nil)
		if err != nil {
			t.Fatalf("the file with the block from %s does not load: %v", guide, err)
		}
		requireInitHostSettings(t, edited, initHostStage{"your-triage-model", "low", "10m"}, initHostStage{"your-planning-model", "medium", "30m"})
	}
}

// initHuhQuestion is one question of the form with the default it must show.
type initHuhQuestion struct{ flag, label, shown string }

// initHuhPage is one page of the form.
type initHuhPage struct {
	title     string
	questions []initHuhQuestion
}

const (
	initHuhURL       = "https://github.com/example/app"
	initHuhEnter     = "\r"
	initHuhBack      = "\x1b[Z"
	initHuhEscape    = "\x1b"
	initHuhInterrupt = "\x03"
	initHuhClear     = "\x15"
	// initHuhPatience only ends a run that is stuck. No check waits for it.
	initHuhPatience = 20 * time.Second
	// initHuhLinePrompts is what the line prompts print when no answer is echoed.
	initHuhLinePrompts = "Organization name [Env Org]: First operator display name [Env Operator]: First operator email [env@example.test]: " +
		"Workspace id [default]: Workspace name [Default]: Repository name [fixture-repo]: Repository URL: Default branch [main]: "
)

// initHuhPages states the form apart from the table that builds it.
func initHuhPages() []initHuhPage {
	return []initHuhPage{
		{"Organization and first operator", []initHuhQuestion{
			{"organization", "Organization name", "Env Org"},
			{"operator-name", "First operator display name", "Env Operator"},
			{"operator-email", "First operator email", "env@example.test"},
		}},
		{"Workspace", []initHuhQuestion{
			{"workspace-id", "Workspace id", "default"},
			{"workspace-name", "Workspace name", "Default"},
		}},
		{"Repository", []initHuhQuestion{
			{"repository-name", "Repository name", "fixture-repo"},
			{"repository-url", "Repository URL", ""},
			{"default-branch", "Default branch", "main"},
		}},
	}
}

func initHuhQuestions() []initHuhQuestion {
	var questions []initHuhQuestion
	for _, page := range initHuhPages() {
		questions = append(questions, page.questions...)
	}
	return questions
}

// initHuhDefaults are the answers of a person who keeps every default and gives
// the repository URL.
func initHuhDefaults() initAnswers {
	return initAnswers{
		Organization: "Env Org", OperatorName: "Env Operator", OperatorEmail: "env@example.test",
		WorkspaceID: "default", WorkspaceName: "Default", RepositoryName: "fixture-repo",
		RepositoryURL: initHuhURL, BaseBranch: "main",
	}
}

func initHuhByFlag(answers initAnswers) map[string]string {
	return map[string]string{
		"organization": answers.Organization, "operator-name": answers.OperatorName, "operator-email": answers.OperatorEmail,
		"workspace-id": answers.WorkspaceID, "workspace-name": answers.WorkspaceName, "repository-name": answers.RepositoryName,
		"repository-url": answers.RepositoryURL, "default-branch": answers.BaseBranch,
	}
}

// useInitHuhEnvironment fixes everything a default is read from.
func useInitHuhEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	t.Setenv(config.OrganizationNameEnv, "Env Org")
	t.Setenv(config.FirstOperatorDisplayNameEnv, "Env Operator")
	t.Setenv(config.FirstOperatorEmailEnv, "env@example.test")
	directory := filepath.Join(t.TempDir(), "fixture-repo")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(directory)
}

// initHuhRun is one fresh place for init to write to, with its own store.
type initHuhRun struct {
	store        *initFixtureStore
	parent, path string
}

func newInitHuhRun(t *testing.T) initHuhRun {
	t.Helper()
	parent := t.TempDir()
	return initHuhRun{store: useInitFixtureStore(t, nil), parent: parent, path: filepath.Join(parent, "nested", "conveyor.yaml")}
}

// requireNothingWritten checks the directory, the store, and the output of a run
// that must stop before init writes.
func (r initHuhRun) requireNothingWritten(t *testing.T, stdout, stderr string) {
	t.Helper()
	assertOnlyDirectoryEntries(t, r.parent)
	workspaces, err := r.store.ListWorkspaces(store.WithActor(t.Context(), store.SystemActor()))
	if err != nil || len(workspaces) != 0 || len(r.store.calls) != 0 || len(r.store.issued) != 0 {
		t.Fatalf("the stopped run reached the store: calls=%q workspaces=%d links=%d err=%v", r.store.calls, len(workspaces), len(r.store.issued), err)
	}
	if text := stdout + stderr; strings.Contains(text, "/sign-in#") || strings.Contains(text, "cv_signin_") {
		t.Fatal("the stopped run printed a sign-in link")
	}
}

// requireWritten checks each answer where init puts it: the first operator, the
// workspace, and the published file. It returns the file.
func (r initHuhRun) requireWritten(t *testing.T, want initAnswers, base, stdout, stderr string) string {
	t.Helper()
	operator := config.FirstOperatorIdentity{OrganizationName: want.Organization, DisplayName: want.OperatorName, Email: want.OperatorEmail}
	if len(r.store.identities) != 1 || r.store.identities[0] != operator {
		t.Fatalf("init bootstrapped %+v, want only %+v", r.store.identities, operator)
	}
	wantCalls := []string{"open", "bootstrap " + want.OperatorEmail, "verify " + want.OperatorEmail, "create " + want.WorkspaceID, "issue " + want.OperatorEmail, "deliver " + want.OperatorEmail + " fallback"}
	if !reflect.DeepEqual(r.store.calls, wantCalls) {
		t.Fatalf("calls = %q, want %q", r.store.calls, wantCalls)
	}
	got := initAnswers{Organization: want.Organization, OperatorName: want.OperatorName, OperatorEmail: want.OperatorEmail}
	workspace, err := r.store.Backend.GetWorkspace(store.WithActor(t.Context(), store.SystemActor()), want.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	got.WorkspaceID, got.WorkspaceName = workspace.ID, workspace.Name
	loaded, err := config.LoadDeployment(r.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Workspace != want.WorkspaceID || len(loaded.Repos) != 1 {
		t.Fatalf("published file has workspace %q and %d repositories, want %q and 1", loaded.Workspace, len(loaded.Repos), want.WorkspaceID)
	}
	got.RepositoryName, got.RepositoryURL, got.BaseBranch = loaded.Repos[0].Name, loaded.Repos[0].URL, loaded.Repos[0].Base
	if got != want {
		t.Fatalf("init wrote %+v, want %+v", got, want)
	}
	requireOnlyFullLink(t, stdout, stderr, want.OperatorEmail, base, r.store.issued[0].Value)
	assertOnlyDirectoryEntries(t, filepath.Dir(r.path), "conveyor.yaml")
	published, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatal(err)
	}
	return string(published)
}

var (
	initHuhCodes      = regexp.MustCompile(`\x1b\[[0-9;?]*[@-~]`)
	initHuhLinePrompt = regexp.MustCompile(`(?:Organization name|First operator display name|First operator email|Workspace id|Workspace name|Repository name|Repository URL|Default branch)(?: \[[^\]]*\])?: `)
	initHuhFocus      = regexp.MustCompile(`┃ (Organization name|First operator display name|First operator email|Workspace id|Workspace name|Repository name|Repository URL|Default branch)`)
)

// initHuhScreen stands in for a terminal. It runs the command on real pipes,
// presses keys, and reads what the command draws. Each wait ends on a drawing
// that the last key caused, because a key press clears what was drawn before.
type initHuhScreen struct {
	t        *testing.T
	keys     *os.File
	drawn    chan string
	result   chan error
	stderr   *strings.Builder
	all      strings.Builder
	fresh    string
	ending   string
	deadline <-chan time.Time
	// refuse names what must never appear, and gets everything drawn so far.
	refuse func(all string) string
}

// startInitHuhScreen runs init with input, or with a new pipe when input is nil.
// Only the streams named as terminals count as terminals.
func startInitHuhScreen(t *testing.T, input *os.File, inputIsTerminal, outputIsTerminal bool, args ...string) *initHuhScreen {
	t.Helper()
	pipe := func() (*os.File, *os.File) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		return reader, writer
	}
	var keys *os.File
	if input == nil {
		input, keys = pipe()
	}
	screen, output := pipe()
	previous := streamIsTerminal
	streamIsTerminal = func(file *os.File) bool {
		switch file {
		case input:
			return inputIsTerminal
		case output:
			return outputIsTerminal
		}
		return previous(file)
	}
	s := &initHuhScreen{t: t, keys: keys, drawn: make(chan string), result: make(chan error, 1), stderr: &strings.Builder{}, ending: "the end of the command", deadline: time.After(initHuhPatience)}
	ctx, cancel := context.WithCancel(t.Context())
	command := initCmd()
	// The installed command prints no usage text after a refusal.
	command.SilenceUsage = true
	command.SetIn(input)
	command.SetOut(output)
	command.SetErr(s.stderr)
	command.SetArgs(args)
	go func() {
		err := command.ExecuteContext(ctx)
		output.Close()
		s.result <- err
		close(s.result)
	}()
	go func() {
		defer close(s.drawn)
		buffer := make([]byte, 64<<10)
		for {
			count, err := screen.Read(buffer)
			if count > 0 {
				s.drawn <- string(buffer[:count])
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		if keys != nil {
			keys.Close()
		}
		// The command can block on a full pipe, so take the rest of its output,
		// and join it before the terminal check is restored.
		for range s.drawn {
		}
		for range s.result {
		}
		screen.Close()
		// The library's key reader can outlive the form for a moment and still use
		// input, so input stays open until nothing refers to it.
		streamIsTerminal = previous
	})
	s.refuse = func(all string) string {
		if prompt := initHuhLinePrompt.FindString(all); prompt != "" {
			return fmt.Sprintf("init printed the line prompt %q in place of the form", prompt)
		}
		return ""
	}
	return s
}

// expectLines makes the screen refuse anything that departs from the line
// prompts, so a form in their place fails at its first drawing.
func (s *initHuhScreen) expectLines(transcript string) {
	s.refuse = func(all string) string {
		if !strings.HasPrefix(all, transcript) && !strings.HasPrefix(transcript, all) {
			return fmt.Sprintf("init printed %q in place of the line prompts %q", all, transcript)
		}
		return ""
	}
}

// read takes the next drawing and reports whether there was one.
func (s *initHuhScreen) read(waitingFor string) bool {
	s.t.Helper()
	select {
	case text, open := <-s.drawn:
		if !open {
			return false
		}
		s.all.WriteString(text)
		s.fresh += text
		if problem := s.refuse(initHuhCodes.ReplaceAllString(s.all.String(), "")); problem != "" {
			s.t.Fatal(problem)
		}
		return true
	case <-s.deadline:
		s.t.Fatalf("init did not reach %s before the deadline; last drawing: %q", waitingFor, initHuhCodes.ReplaceAllString(s.fresh, ""))
		return false
	}
}

func (s *initHuhScreen) press(keys string) {
	s.t.Helper()
	s.fresh, s.deadline = "", time.After(initHuhPatience)
	if _, err := s.keys.WriteString(keys); err != nil {
		s.t.Fatal(err)
	}
}

// await returns the drawing since the last key once it holds want. Focus on any
// question other than allowed fails at once and names that question.
func (s *initHuhScreen) await(want, allowed string) string {
	s.t.Helper()
	for {
		text := initHuhCodes.ReplaceAllString(s.fresh, "")
		for _, focused := range initHuhFocus.FindAllStringSubmatch(text, -1) {
			if focused[1] != allowed {
				s.t.Fatalf("%s got focus while the test waited for %q", focused[1], want)
			}
		}
		if strings.Contains(text, want) {
			return text
		}
		if !s.read(fmt.Sprintf("%q", want)) {
			s.t.Fatalf("init ended before it drew %q: %v", want, <-s.result)
		}
	}
}

func (s *initHuhScreen) awaitFocus(label string) string {
	s.t.Helper()
	return s.await("┃ "+label, label)
}

// answer replaces the focused question's value and waits until it is drawn.
func (s *initHuhScreen) answer(label, value string) {
	s.t.Helper()
	s.press(initHuhClear + value)
	s.await("┃ > "+value, label)
}

// finish waits for the end of the command.
func (s *initHuhScreen) finish() (string, string, error) {
	s.t.Helper()
	for s.read(s.ending) {
	}
	// The command writes its streams until it sends the result.
	err := <-s.result
	return s.all.String(), s.stderr.String(), err
}

// walk accepts every question from the focused one up to until.
func (s *initHuhScreen) walk(from, until string) {
	s.t.Helper()
	started := false
	for _, question := range initHuhQuestions() {
		if started {
			s.press(initHuhEnter)
			s.awaitFocus(question.label)
		}
		started = started || question.label == from
		if question.label == until {
			return
		}
	}
	s.t.Fatalf("no walk from %q to %q", from, until)
}

// walkBack goes back through every question from the focused one to until.
func (s *initHuhScreen) walkBack(from, until string) {
	s.t.Helper()
	questions := initHuhQuestions()
	started := false
	for i := len(questions) - 1; i >= 0; i-- {
		label := questions[i].label
		if started {
			s.press(initHuhBack)
			s.awaitFocus(label)
		}
		started = started || label == from
		if label == until {
			return
		}
	}
	s.t.Fatalf("no walk back from %q to %q", from, until)
}

// A person at a terminal gets one form, also when the only flag is the public
// address. Its pages follow the groups, and every question shows its default.
func TestInitHuhGroups(t *testing.T) {
	const address = "https://flag.example"
	useInitHuhEnvironment(t)
	captureInitLog(t)
	run := newInitHuhRun(t)
	screen := startInitHuhScreen(t, nil, true, true, "--config", run.path, "--public-url", address)
	pages := initHuhPages()
	for i, page := range pages {
		drawing := screen.awaitFocus(page.questions[0].label)
		position := strings.Index(drawing, page.title)
		if position < 0 {
			t.Fatalf("page %d lacks the title %q: %q", i+1, page.title, drawing)
		}
		// The page before can be drawn once more without its focus.
		shown := drawing[position:]
		for _, question := range page.questions {
			at := strings.Index(drawing[position:], " "+question.label)
			if at < 0 {
				t.Fatalf("the page %q lacks %q in order: %q", page.title, question.label, drawing)
			}
			position += at
			if line := strings.Split(drawing[position:], "\n")[1]; !strings.Contains(line, "> "+question.shown) {
				t.Fatalf("%s shows %q, want the default %q", question.label, line, question.shown)
			}
		}
		for j, other := range pages {
			if j == i {
				continue
			}
			for _, question := range other.questions {
				if strings.Contains(shown, question.label) {
					t.Fatalf("the page %q also holds %q", page.title, question.label)
				}
			}
		}
		if page.title == "Repository" {
			screen.walk("Repository name", "Repository URL")
			screen.answer("Repository URL", initHuhURL)
			screen.walk("Repository URL", "Default branch")
		} else {
			screen.walk(page.questions[0].label, page.questions[len(page.questions)-1].label)
		}
		screen.press(initHuhEnter)
	}
	stdout, stderr, err := screen.finish()
	if err != nil {
		t.Fatal(err)
	}
	run.requireWritten(t, initHuhDefaults(), address, stdout, stderr)
}

// A person can go back to any earlier question, also from a Repository URL that
// is still empty, and the changed answer is the one init uses.
func TestInitHuhBack(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	run := newInitHuhRun(t)
	screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
	screen.awaitFocus("Organization name")
	screen.walk("Organization name", "Workspace id")
	screen.press(initHuhBack)
	if drawing := screen.awaitFocus("First operator email"); !strings.Contains(drawing, "Organization and first operator") {
		t.Fatalf("going back from the workspace did not draw the first page again: %q", drawing)
	}
	screen.walkBack("First operator email", "Organization name")
	screen.answer("Organization name", "Revised Org")
	screen.walk("Organization name", "Repository URL")
	screen.walkBack("Repository URL", "Workspace name")
	screen.answer("Workspace name", "Revised Workspace")
	screen.walkBack("Workspace name", "Organization name")
	screen.walk("Organization name", "Repository URL")
	screen.answer("Repository URL", initHuhURL)
	screen.walk("Repository URL", "Default branch")
	screen.press(initHuhEnter)
	stdout, stderr, err := screen.finish()
	if err != nil {
		t.Fatal(err)
	}
	want := initHuhDefaults()
	want.Organization, want.WorkspaceName = "Revised Org", "Revised Workspace"
	run.requireWritten(t, want, "https://conveyor.example", stdout, stderr)
}

// Every question refuses an empty answer and an answer of spaces where it is
// given, and names itself.
func TestInitHuhRequired(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	run := newInitHuhRun(t)
	screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
	want := initFixtureAnswers()
	corrected := initHuhByFlag(want)
	for _, question := range initHuhQuestions() {
		screen.awaitFocus(question.label)
		for _, blank := range []string{"", "   "} {
			screen.press(initHuhClear + blank + initHuhEnter)
			screen.await("Enter a value for "+question.label+".", question.label)
			// The next key takes the error away, which draws the key help again.
			screen.press(initHuhClear)
			screen.await("enter ", question.label)
		}
		screen.answer(question.label, corrected[question.flag])
		screen.press(initHuhEnter)
	}
	stdout, stderr, err := screen.finish()
	if err != nil {
		t.Fatal(err)
	}
	run.requireWritten(t, want, "https://conveyor.example", stdout, stderr)
}

// The Repository URL has no default, so Enter alone is refused on that question.
func TestInitHuhURL(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	run := newInitHuhRun(t)
	screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
	screen.awaitFocus("Organization name")
	screen.walk("Organization name", "Repository URL")
	screen.press(initHuhEnter)
	screen.await("Enter a value for Repository URL.", "Repository URL")
	screen.answer("Repository URL", initHuhURL)
	screen.walk("Repository URL", "Default branch")
	screen.press(initHuhEnter)
	stdout, stderr, err := screen.finish()
	if err != nil {
		t.Fatal(err)
	}
	run.requireWritten(t, initHuhDefaults(), "https://conveyor.example", stdout, stderr)
}

// The form, the line prompts, and the flags give init the same answers.
func TestInitHuhParity(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	want := initFixtureAnswers()
	padded := initHuhByFlag(want)
	for flag, value := range padded {
		padded[flag] = "  " + value + "  "
	}
	written := map[string]string{}
	t.Run("flags", func(t *testing.T) {
		run := newInitHuhRun(t)
		args := []string{"--config", run.path}
		for _, question := range initHuhQuestions() {
			args = append(args, "--"+question.flag, padded[question.flag])
		}
		stdout, stderr, err := runInitCommand(t, failingReader{t}, args...)
		if err != nil {
			t.Fatal(err)
		}
		written["flags"] = run.requireWritten(t, want, "https://conveyor.example", stdout, stderr)
	})
	t.Run("lines", func(t *testing.T) {
		run := newInitHuhRun(t)
		var lines strings.Builder
		for _, question := range initHuhQuestions() {
			lines.WriteString(padded[question.flag] + "\n")
		}
		stdout, stderr, err := runInitCommand(t, strings.NewReader(lines.String()), "--config", run.path)
		if err != nil {
			t.Fatal(err)
		}
		written["lines"] = run.requireWritten(t, want, "https://conveyor.example", stdout, stderr)
	})
	form := func(t *testing.T, given map[string]string) string {
		t.Helper()
		run := newInitHuhRun(t)
		screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
		for _, question := range initHuhQuestions() {
			screen.awaitFocus(question.label)
			// The same text again would change nothing on the screen.
			if given[question.flag] != question.shown {
				screen.answer(question.label, given[question.flag])
			}
			screen.press(initHuhEnter)
		}
		stdout, stderr, err := screen.finish()
		if err != nil {
			t.Fatal(err)
		}
		return run.requireWritten(t, want, "https://conveyor.example", stdout, stderr)
	}
	t.Run("form", func(t *testing.T) { written["form"] = form(t, padded) })
	// Later checks refuse some padded answers and accept a padded organization, so
	// this answer reaches the store as the form gave it.
	t.Run("form with one padded answer", func(t *testing.T) {
		given := initHuhByFlag(want)
		given["organization"] = padded["organization"]
		form(t, given)
	})
	if written["flags"] == "" || written["lines"] != written["flags"] || written["form"] != written["flags"] {
		t.Fatalf("the published files differ: flags %q, lines %q, form %q", written["flags"], written["lines"], written["form"])
	}
}

// The form needs both of the command's own streams to be terminals that can
// redraw. Everything else gets the line prompts, where a blank line takes the
// default.
func TestInitHuhStreams(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	lines := strings.Repeat("\n", 6) + initHuhURL + "\n\n"
	for _, tc := range []struct {
		name          string
		input, output bool
		term          string
	}{
		{"both are pipes", false, false, "xterm-256color"},
		{"only the input is a terminal", true, false, "xterm-256color"},
		{"only the output is a terminal", false, true, "xterm-256color"},
		{"both are dumb terminals", true, true, "dumb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", tc.term)
			run := newInitHuhRun(t)
			screen := startInitHuhScreen(t, nil, tc.input, tc.output, "--config", run.path)
			screen.expectLines(initHuhLinePrompts)
			screen.press(lines)
			stdout, stderr, err := screen.finish()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(stdout, initHuhLinePrompts+"Initialized Conveyor organization") {
				t.Fatalf("line prompts = %q, want %q and then the result", stdout, initHuhLinePrompts)
			}
			run.requireWritten(t, initHuhDefaults(), "https://conveyor.example", stdout, stderr)
		})
	}
	t.Run("streams that are not files", func(t *testing.T) {
		run := newInitHuhRun(t)
		stdout, stderr, err := runInitCommand(t, strings.NewReader(lines), "--config", run.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(stdout, initHuhLinePrompts+"Initialized Conveyor organization") {
			t.Fatalf("line prompts = %q, want %q and then the result", stdout, initHuhLinePrompts)
		}
		run.requireWritten(t, initHuhDefaults(), "https://conveyor.example", stdout, stderr)
	})
	t.Run("both are terminals", func(t *testing.T) {
		run := newInitHuhRun(t)
		screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
		screen.awaitFocus("Organization name")
		screen.press(initHuhEscape)
		stdout, stderr, err := screen.finish()
		if err == nil {
			t.Fatal("the canceled form succeeded")
		}
		run.requireNothingWritten(t, stdout, stderr)
	})
}

// Line input that ends early gives the rest their defaults, and one refusal names
// what is missing. A read failure is not an end.
func TestInitHuhLines(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	broken := errors.New("input device failed")
	upToURL := strings.Repeat("\n", 6) + initHuhURL
	trunk := initHuhDefaults()
	trunk.BaseBranch = "trunk"
	for _, tc := range []struct {
		name    string
		input   io.Reader
		prompts string
		want    initAnswers
		message string
	}{
		{"ends after two answers", strings.NewReader("\n\n"), "Organization name [Env Org]: First operator display name [Env Operator]: First operator email [env@example.test]: ", initAnswers{}, "missing required init answers: --repository-url (repository URL)"},
		{"fails after one answer", io.MultiReader(strings.NewReader("\n"), iotest.ErrReader(broken)), "Organization name [Env Org]: First operator display name [Env Operator]: ", initAnswers{}, "read first operator display name: input device failed"},
		{"ends in the repository URL", strings.NewReader(upToURL), strings.TrimSuffix(initHuhLinePrompts, "Default branch [main]: "), initHuhDefaults(), ""},
		{"last line has no line break", strings.NewReader(upToURL + "\ntrunk"), initHuhLinePrompts, trunk, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newInitHuhRun(t)
			stdout, stderr, err := runInitCommand(t, tc.input, "--config", run.path)
			if tc.message != "" {
				if err == nil || err.Error() != tc.message {
					t.Fatalf("error = %v, want %q", err, tc.message)
				}
				if !strings.HasPrefix(stdout, tc.prompts+"Usage:") {
					t.Fatalf("line prompts = %q, want %q and then the usage text", stdout, tc.prompts)
				}
				run.requireNothingWritten(t, stdout, stderr)
				stdout, stderr, err = runInitCommand(t, strings.NewReader(upToURL+"\n\n"), "--config", run.path)
				tc.want, tc.prompts = initHuhDefaults(), initHuhLinePrompts
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(stdout, tc.prompts+"Initialized Conveyor organization") {
				t.Fatalf("line prompts = %q, want %q and then the result", stdout, tc.prompts)
			}
			run.requireWritten(t, tc.want, "https://conveyor.example", stdout, stderr)
		})
	}
}

// Any answer flag wins over the form and the line prompts, and init then reads no
// input, also at two terminals.
func TestInitHuhFlags(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	inputPath := filepath.Join(t.TempDir(), "answers")
	if err := os.WriteFile(inputPath, []byte(strings.Repeat("\n", 6)+initHuhURL+"\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// start opens the same valid lines for each run. The second value reads how
	// far init got, and comes from a handle that shares the position.
	start := func(t *testing.T, outputIsTerminal bool, args ...string) (*initHuhScreen, func() int64) {
		t.Helper()
		input, err := os.Open(inputPath)
		if err != nil {
			t.Fatal(err)
		}
		return startInitHuhScreen(t, input, true, outputIsTerminal, args...), func() int64 {
			t.Helper()
			offset, err := input.Seek(0, io.SeekCurrent)
			if err != nil {
				t.Fatal(err)
			}
			return offset
		}
	}
	// noQuestion refuses a form and a line prompt.
	noQuestion := func(screen *initHuhScreen) {
		linePrompt := screen.refuse
		screen.refuse = func(all string) string {
			if focused := initHuhFocus.FindString(all); focused != "" {
				return fmt.Sprintf("init drew the form at %q although an answer flag was given", focused)
			}
			return linePrompt(all)
		}
	}
	fixed := initFixtureAnswers()
	every := initHuhByFlag(fixed)
	type flagCase struct {
		name, message string
		args          []string
		want          initAnswers
	}
	const missingURL = "missing required init answers: --repository-url (repository URL)"
	urlOnly := initHuhDefaults()
	cases := []flagCase{
		{"every flag", "", initCommandArgs("", fixed)[2:], fixed},
		{"blank values", "missing required init answers: --operator-email (first operator email), --repository-url (repository URL), --default-branch (default branch)", []string{"--default-branch", "", "--operator-email", " "}, initAnswers{}},
	}
	for _, question := range initHuhQuestions() {
		tc := flagCase{"only " + question.flag, missingURL, []string{"--" + question.flag, every[question.flag]}, initAnswers{}}
		if question.flag == "repository-url" {
			tc.message, tc.want = "", urlOnly
		}
		cases = append(cases, tc)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := newInitHuhRun(t)
			screen, offset := start(t, true, append([]string{"--config", run.path}, tc.args...)...)
			noQuestion(screen)
			stdout, stderr, err := screen.finish()
			if at := offset(); at != 0 {
				t.Fatalf("init read %d bytes of standard input although an answer flag was given", at)
			}
			if tc.message != "" {
				if err == nil || err.Error() != tc.message {
					t.Fatalf("error = %v, want %q", err, tc.message)
				}
				if stdout != "" {
					t.Fatalf("the refusal printed %q on standard output", stdout)
				}
				run.requireNothingWritten(t, stdout, stderr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(stdout, "Initialized Conveyor organization") {
				t.Fatalf("init printed %q before the result", stdout)
			}
			run.requireWritten(t, tc.want, "https://conveyor.example", stdout, stderr)
		})
	}
	// The library cannot open a regular file as a terminal on every system, so
	// this run gives it a pipe that a form would draw on.
	t.Run("every flag at a terminal that can show the form", func(t *testing.T) {
		run := newInitHuhRun(t)
		screen := startInitHuhScreen(t, nil, true, true, initCommandArgs(run.path, fixed)...)
		noQuestion(screen)
		stdout, stderr, err := screen.finish()
		if err != nil {
			t.Fatal(err)
		}
		run.requireWritten(t, fixed, "https://conveyor.example", stdout, stderr)
	})
	t.Run("no flag reads the same input", func(t *testing.T) {
		run := newInitHuhRun(t)
		screen, offset := start(t, false, "--config", run.path)
		screen.expectLines(initHuhLinePrompts)
		stdout, stderr, err := screen.finish()
		if err != nil {
			t.Fatal(err)
		}
		if offset() == 0 {
			t.Fatal("the line prompts read nothing, so the position proves nothing about the flags")
		}
		run.requireWritten(t, initHuhDefaults(), "https://conveyor.example", stdout, stderr)
	})
}

// Ctrl+C and Escape stop init before it writes, also when every answer is given.
func TestInitHuhCancel(t *testing.T) {
	useInitHuhEnvironment(t)
	captureInitLog(t)
	for _, tc := range []struct{ name, key string }{{"Ctrl+C", initHuhInterrupt}, {"Escape", initHuhEscape}} {
		t.Run(tc.name, func(t *testing.T) {
			run := newInitHuhRun(t)
			fill := func() *initHuhScreen {
				screen := startInitHuhScreen(t, nil, true, true, "--config", run.path)
				screen.awaitFocus("Organization name")
				screen.walk("Organization name", "Repository URL")
				screen.answer("Repository URL", initHuhURL)
				screen.walk("Repository URL", "Default branch")
				return screen
			}
			screen := fill()
			screen.press(tc.key)
			screen.ending = "the cancellation by " + tc.name
			stdout, stderr, err := screen.finish()
			run.requireNothingWritten(t, stdout, stderr)
			if err == nil || err.Error() != "init canceled" {
				t.Fatalf("%s returned %v, want the error %q", tc.name, err, "init canceled")
			}
			if stderr != "Error: init canceled\n" {
				t.Fatalf("standard error = %q, want the cancellation", stderr)
			}
			// The same places show a run that the person submits.
			screen = fill()
			screen.press(initHuhEnter)
			stdout, stderr, err = screen.finish()
			if err != nil {
				t.Fatal(err)
			}
			run.requireWritten(t, initHuhDefaults(), "https://conveyor.example", stdout, stderr)
		})
	}
}
