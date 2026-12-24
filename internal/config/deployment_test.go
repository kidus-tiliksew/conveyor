package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// legacyInitShapedDeployment renders the deployment file that conveyor init
// wrote before DEC-56: control-plane models plus a full executor setup.
func legacyInitShapedDeployment(t *testing.T) []byte {
	t.Helper()
	settings := legacyExecutionSettingsYAML(
		map[string]any{
			"triage":   map[string]any{"model": "gpt-5.6-luna", "effort": "high", "timeout": "20m"},
			"planning": map[string]any{"model": "gpt-5.6-luna", "effort": "high", "timeout": "20m"},
		},
		map[string]any{
			"spec":           legacyStageYAML("gpt-5.6-sol", "30m"),
			"implementation": legacyStageYAML("gpt-5.6-sol", "4h"),
			"review":         map[string]any{"execution": "mcp", "timeout": "1h"},
		})
	review := legacyReviewYAML(map[string]any{"model": "gpt-5.6-terra", "harness": "codex", "effort": "high"})
	return withLegacyExecutorKeys(t, Config{
		Workspace: "default", MaxBounces: 7,
		WorkOrderQueueTimeoutText: DefaultWorkOrderQueueTimeoutText,
		Database:                  DatabaseForURL("postgres://conveyor@db.invalid/conveyor"),
		Execution:                 ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: false, ImplementConcurrency: 2, ReviewConcurrency: 1, FirstActivityTimeoutText: DefaultFirstActivityTimeoutText},
		Repos:                     []Repo{{Name: "conveyor", URL: "https://github.com/acme/conveyor.git", GitHub: "acme/conveyor", Base: "trunk", InstallConveyor: InstallSwitch(true)}},
		Monitor:                   MonitorConfig{PollIntervalText: "1m", StartupWindowText: "24h"},
	}, map[string]any{"execution_settings": settings, "review": review},
		[]map[string]any{legacySetupYAML("default", settings, review, RefreshReviewDelta)}, "default")
}

// legacyStageYAML is one agent stage's settings as earlier files wrote them,
// with the harness, model, model policy, and effort keys this release removes.
func legacyStageYAML(model, timeout string) map[string]any {
	return map[string]any{"harness": "codex", "model": model, "model_policy": "explicit", "effort": "high", "timeout": timeout}
}

// legacyExecutionSettingsYAML assembles an execution_settings block from its
// control-plane settings and its agent stages.
func legacyExecutionSettingsYAML(controlPlane map[string]any, stages map[string]any) map[string]any {
	settings := map[string]any{"control_plane": controlPlane}
	for name, stage := range stages {
		settings[name] = stage
	}
	return settings
}

// legacyReviewYAML is a review block whose seats still hold the model,
// harness, and effort keys this release removes.
func legacyReviewYAML(seats ...map[string]any) map[string]any {
	entries := make([]any, len(seats))
	for i, seat := range seats {
		entries[i] = seat
	}
	return map[string]any{"seats": entries}
}

// legacyHarnessYAML is one harness registry entry as earlier files wrote it.
// The registry is retired (DEC-104(2)); fixtures keep it only as authored YAML.
func legacyHarnessYAML() map[string]any {
	return map[string]any{
		"name": "codex", "mcp_transport": "toml_override",
		"command":       []any{"codex", "exec", "{prompt}", "{mcp_config}"},
		"probe_command": []any{"codex", "--version"}, "probe_timeout": "10s",
	}
}

// legacySetupYAML renders one execution setup entry as earlier files wrote it.
func legacySetupYAML(name string, settings, review map[string]any, refresh string) map[string]any {
	setup := map[string]any{"name": name, "execution_settings": settings, "review": review}
	if refresh != "" {
		setup["refresh_review"] = refresh
	}
	return setup
}

// withLegacyExecutorKeys adds the retired harnesses, setups, and
// default_setup keys to a marshaled document, after replacing its top-level
// keys with the authored YAML in legacy.
func withLegacyExecutorKeys(t *testing.T, document Config, legacy map[string]any, setups []map[string]any, defaultSetup string) []byte {
	t.Helper()
	root, ok := yamlValue(t, document).(map[string]any)
	if !ok {
		t.Fatal("document did not marshal to a mapping")
	}
	for key, value := range legacy {
		root[key] = value
	}
	root["harnesses"] = []any{legacyHarnessYAML()}
	entries := make([]any, len(setups))
	for i, setup := range setups {
		entries[i] = setup
	}
	root["setups"] = entries
	root["default_setup"] = defaultSetup
	data, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func yamlValue(t *testing.T, value any) any {
	t.Helper()
	data, err := yaml.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := yaml.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func writeDeploymentFixture(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type warningLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *warningLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *warningLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func assertNoExecutorDetail(t *testing.T, cfg *Config) {
	t.Helper()
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		if route := cfg.Routing.Stages[stage]; route.Execution != ExecutionMCP {
			t.Fatalf("deployment %s route execution = %q, want mcp", stage, route.Execution)
		}
	}
	if _, ok := cfg.Routing.Stages["triage"]; ok {
		t.Fatalf("deployment kept triage among the agent stage routes: %+v", cfg.Routing.Stages)
	}
	if cfg.ExecutionSettings == nil {
		t.Fatal("deployment lost its control-plane settings")
	}
	// The stage, route, and seat types hold no executor detail; the
	// pre-v1.34 control-plane spec settings are the one typed place left.
	if spec := cfg.ExecutionSettings.ControlPlane.Spec; spec.Model != "" || spec.Effort != "" {
		t.Fatalf("deployment kept control-plane spec executor settings: %+v", spec)
	}
}

// retiredValuesDeployment holds retired keys whose values the earlier validation
// would refuse.
const retiredValuesDeployment = `workspace: default
database: {url: "postgres://db.invalid/conveyor"}
execution_settings:
  control_plane:
    triage: {model: gpt-luna, timeout: 20m}
  spec: {harness: "not a harness!", model: "", model_policy: bogus, effort: extreme, timeout: 45m}
  implementation: {harness: missing, model_policy: harness_default, effort: maximal, timeout: 3h}
  review: {execution: sideways, fallback_harness: missing, timeout: 50m}
harnesses:
  - {name: "bad name!", mcp_transport: carrier-pigeon, command: []}
setups:
  - {name: ""}
default_setup: nope
review:
  seats:
    - {model: "", harness: missing, effort: extreme}
    - {}
routing:
  stages:
    triage: {harness: codex, execution: mcp}
    implement: {model: x, model_policy: nonsense, harness: missing, harnesses: [a], model_tier: big, execution: in_process}
repos: []
`

// sharedAnchorDeployment shares control-plane settings and a seat through anchors
// and merge keys.
const sharedAnchorDeployment = `workspace: default
database: {url: "postgres://db.invalid/conveyor"}
execution_settings:
  control_plane:
    triage: &control {model: gpt-luna, effort: high, timeout: 20m}
    planning: *control
  spec:
    <<: *control
    timeout: 45m
  implementation:
    <<: [*control]
    harness: codex
    timeout: 3h
review:
  seats:
    - &seat {model: gpt-terra, effort: high}
    - *seat
`

// DEC-56(2), DEC-56(3); component-runtime "Configuration scopes": a file in
// the pre-DEC-56 init shape loads with its executor keys ignored and named,
// its policy and control-plane settings kept, and unknown keys still refused.
func TestDeploymentLoadIgnoresLegacyExecutorKeys(t *testing.T) {
	t.Run("earlier init shape", func(t *testing.T) {
		var warnings warningLog
		cfg, err := LoadDeployment(writeDeploymentFixture(t, legacyInitShapedDeployment(t)), warnings.logf)
		if err != nil {
			t.Fatal(err)
		}
		assertNoExecutorDetail(t, cfg)
		if cfg.Workspace != "default" || cfg.MaxBounces != 7 || cfg.Database.URL != "postgres://conveyor@db.invalid/conveyor" || cfg.Database.Backend != "postgres" {
			t.Fatalf("deployment identity changed: workspace=%q bounces=%d database=%+v", cfg.Workspace, cfg.MaxBounces, cfg.Database)
		}
		if cfg.Execution.DefaultPlanState != "needed" || cfg.Execution.MergeApproval || cfg.Execution.ImplementConcurrency != 2 || cfg.Execution.ReviewConcurrency != 1 {
			t.Fatalf("legacy policy values changed: %+v", cfg.Execution)
		}
		if len(cfg.Review.Seats) != 1 {
			t.Fatalf("review seat count = %d, want 1", len(cfg.Review.Seats))
		}
		for stage, want := range map[string]string{"spec": "30m", "implement": "4h", "review": "1h", "verify": "1h"} {
			if got := cfg.Routing.Stages[stage].TimeoutText; got != want {
				t.Fatalf("%s timeout = %q, want %q", stage, got, want)
			}
		}
		triage := cfg.Routing.Triage
		if triage.Model != "gpt-5.6-luna" || triage.Effort != "high" || triage.TimeoutText != "20m" || triage.Timeout != 20*time.Minute {
			t.Fatalf("triage control-plane route = %+v", triage)
		}
		planning := cfg.ExecutionSettings.ControlPlane.Planning
		if planning.Model != "gpt-5.6-luna" || planning.Effort != "high" || planning.TimeoutText != "20m" {
			t.Fatalf("planning control-plane settings = %+v", planning)
		}
		if len(cfg.PlanningModels) != 1 || cfg.PlanningModels[0] != "gpt-5.6-luna" {
			t.Fatalf("planning models = %v", cfg.PlanningModels)
		}
		if len(cfg.Repos) != 1 || cfg.Repos[0].Base != "trunk" || cfg.Repos[0].GitHub != "acme/conveyor" {
			t.Fatalf("repositories = %+v", cfg.Repos)
		}
		lines := warnings.all()
		if len(lines) != 1 {
			t.Fatalf("warnings = %q, want one line", lines)
		}
		for _, name := range []string{"default_setup", "execution_settings.implementation.harness", "execution_settings.implementation.model", "execution_settings.implementation.model_policy", "execution_settings.implementation.effort", "execution_settings.spec.model", "execution_settings.review.execution", "harnesses", "review.seats[].effort", "review.seats[].harness", "review.seats[].model", "setups"} {
			if !strings.Contains(lines[0], name) {
				t.Fatalf("warning %q does not name %s", lines[0], name)
			}
		}
		for _, value := range []string{"gpt-5.6-sol", "gpt-5.6-terra", "codex", "explicit"} {
			if strings.Contains(lines[0], value) {
				t.Fatalf("warning %q echoes value %q", lines[0], value)
			}
		}
	})
	t.Run("invalid retired values never validate", func(t *testing.T) {
		data := []byte(retiredValuesDeployment)
		var warnings warningLog
		cfg, err := ParseDeployment(data, "inline.yaml", warnings.logf)
		if err != nil {
			t.Fatal(err)
		}
		assertNoExecutorDetail(t, cfg)
		if len(cfg.Review.Seats) != 2 {
			t.Fatalf("seat count = %d, want 2", len(cfg.Review.Seats))
		}
		if cfg.Routing.Stages["spec"].TimeoutText != "45m" || cfg.Routing.Stages["implement"].TimeoutText != "3h" || cfg.Routing.Stages["review"].TimeoutText != "50m" {
			t.Fatalf("stage timeouts were not kept: %+v", cfg.Routing.Stages)
		}
		if triage := cfg.Routing.Triage; triage.Model != "gpt-luna" || triage.Effort != "" {
			t.Fatalf("triage route = %+v", triage)
		}
		lines := warnings.all()
		if len(lines) != 1 || !strings.Contains(lines[0], "routing.stages.triage.harness") || !strings.Contains(lines[0], "routing.stages.implement.model_tier") {
			t.Fatalf("warnings = %q", lines)
		}
		for _, value := range []string{"not a harness!", "extreme", "maximal", "carrier-pigeon", "sideways", "nonsense"} {
			if strings.Contains(lines[0], value) {
				t.Fatalf("warning %q echoes value %q", lines[0], value)
			}
		}
	})
	t.Run("aliases and merge keys keep shared control-plane anchors", func(t *testing.T) {
		data := []byte(sharedAnchorDeployment)
		var warnings warningLog
		cfg, err := ParseDeployment(data, "aliases.yaml", warnings.logf)
		if err != nil {
			t.Fatal(err)
		}
		assertNoExecutorDetail(t, cfg)
		if triage := cfg.Routing.Triage; triage.Model != "gpt-luna" || triage.Effort != "high" || triage.TimeoutText != "20m" {
			t.Fatalf("shared anchor lost its control-plane values: %+v", triage)
		}
		if planning := cfg.ExecutionSettings.ControlPlane.Planning; planning.Model != "gpt-luna" || planning.Effort != "high" {
			t.Fatalf("aliased planning settings = %+v", planning)
		}
		if cfg.Routing.Stages["spec"].TimeoutText != "45m" || cfg.Routing.Stages["implement"].TimeoutText != "3h" || len(cfg.Review.Seats) != 2 {
			t.Fatalf("merged policy values = %+v seats=%d", cfg.Routing.Stages, len(cfg.Review.Seats))
		}
		lines := warnings.all()
		if len(lines) != 1 {
			t.Fatalf("warnings = %q", lines)
		}
		for _, name := range []string{"execution_settings.spec.model", "execution_settings.spec.effort", "execution_settings.implementation.harness", "review.seats[].model"} {
			if !strings.Contains(lines[0], name) {
				t.Fatalf("warning %q does not name %s", lines[0], name)
			}
		}
		if strings.Contains(lines[0], "control_plane.triage") || strings.Contains(lines[0], "control_plane.planning") {
			t.Fatalf("warning %q names a retained control-plane field", lines[0])
		}
	})
	t.Run("unknown keys still fail", func(t *testing.T) {
		for name, data := range map[string]string{
			"top level":      "workspace: default\nharnesses: []\nunexpected_key: 1\nexecution_settings: {control_plane: {triage: {model: m}}}\n",
			"stage route":    "workspace: default\nexecution_settings: {control_plane: {triage: {model: m}}}\nrouting: {stages: {implement: {budget_usd: 3}}}\n",
			"execution keys": "workspace: default\nexecution_settings: {control_plane: {triage: {model: m}}}\nexecution: {unknown_gate: true}\n",
		} {
			if _, err := ParseDeployment([]byte(data), name, nil); err == nil {
				t.Fatalf("%s: unknown key loaded", name)
			}
		}
	})
	t.Run("control-plane triage model is optional", func(t *testing.T) {
		cfg, err := ParseDeployment([]byte("workspace: default\nharnesses: []\n"), "missing.yaml", nil)
		if err != nil {
			t.Fatal(err)
		}
		requireHostSettings(t, cfg, hostSettings{triage: fallbackHostTriple, planning: fallbackHostTriple, stages: defaultHostStages})
	})
	t.Run("no warning without retired keys", func(t *testing.T) {
		data := []byte("workspace: default\nexecution_settings: {control_plane: {triage: {model: m}}}\n")
		if _, err := ParseDeployment(data, "clean.yaml", func(format string, args ...any) {
			t.Fatalf("unexpected warning: "+format, args...)
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// component-runtime "The client loader": LoadClient keeps only client-local
// settings of the same authored YAML that the deployment loader strips to
// policy, and neither loader validates a retired executor value.
func TestDeploymentAndClientLoadHaveSeparateSemantics(t *testing.T) {
	path := writeDeploymentFixture(t, legacyInitShapedDeployment(t))
	local, err := LoadClient(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if local.ExecutionSettings != nil || len(local.Routing.Stages) != 0 || len(local.Review.Seats) != 0 || len(local.PlanningModels) != 0 {
		t.Fatalf("client loader kept execution detail: settings=%+v routes=%+v seats=%+v", local.ExecutionSettings, local.Routing.Stages, local.Review.Seats)
	}
	deployment, err := LoadDeployment(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertNoExecutorDetail(t, deployment)
	invalid := strings.ReplaceAll(string(legacyInitShapedDeployment(t)), "model_policy: explicit", "model_policy: bogus")
	if invalid == string(legacyInitShapedDeployment(t)) {
		t.Fatal("fixture replacement did not apply")
	}
	if _, err := LoadClient(writeDeploymentFixture(t, []byte(invalid)), nil); err != nil {
		t.Fatalf("client loader validated a retired value: %v", err)
	}
	if _, err := ParseDeployment([]byte(invalid), "invalid.yaml", nil); err != nil {
		t.Fatalf("deployment loader validated a retired value: %v", err)
	}
}

// Concurrent deployment loads share no warning state (component-runtime).
func TestDeploymentLegacyWarningsConcurrent(t *testing.T) {
	path := writeDeploymentFixture(t, legacyInitShapedDeployment(t))
	const loads = 16
	logs := make([]warningLog, loads)
	var shared warningLog
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, loads)
	for i := 0; i < loads; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := LoadDeployment(path, func(format string, args ...any) {
				logs[i].logf(format, args...)
				shared.logf(format, args...)
			})
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(shared.all()); got != loads {
		t.Fatalf("shared warnings = %d, want one per load (%d)", got, loads)
	}
	first := logs[0].all()
	for i := range logs {
		lines := logs[i].all()
		if len(lines) != 1 || lines[0] != first[0] {
			t.Fatalf("load %d warnings = %q, want %q", i, lines, first)
		}
	}
}

// conveyor init writes MarshalDeployment output: no executor key at any path,
// and the file reloads without a warning.
func TestMarshalDeploymentRoundTripsPolicyOnly(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://conveyor@db.invalid/conveyor")
	legacy, err := ParseDeployment(legacyInitShapedDeployment(t), "legacy.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := MarshalDeployment(legacy)
	if err != nil {
		t.Fatal(err)
	}
	assertDeploymentYAMLHasNoExecutorDetail(t, data)
	reloaded, err := ParseDeployment(data, "rendered.yaml", func(format string, args ...any) {
		t.Fatalf("rendered deployment carried retired detail: "+format, args...)
	})
	if err != nil {
		t.Fatalf("rendered deployment does not reload: %v\n%s", err, data)
	}
	assertNoExecutorDetail(t, reloaded)
	if reloaded.Routing.Triage.Model != "gpt-5.6-luna" || reloaded.ExecutionSettings.ControlPlane.Planning.Model != "gpt-5.6-luna" {
		t.Fatalf("control-plane models were not rendered: %s", data)
	}
	if reloaded.Execution.DefaultPlanState != "needed" || reloaded.Execution.MergeApproval || len(reloaded.Review.Seats) != 1 || reloaded.MaxBounces != 7 {
		t.Fatalf("policy changed through the round trip: %s", data)
	}
	if reloaded.Routing.Stages["implement"].TimeoutText != "4h" {
		t.Fatalf("stage timeout changed through the round trip: %s", data)
	}
}

// assertDeploymentYAMLHasNoExecutorDetail walks every key path of a rendered
// deployment file. Model and effort keys are allowed only in the in-process
// control-plane settings (DEC-56(3)).
func assertDeploymentYAMLHasNoExecutorDetail(t *testing.T, data []byte) {
	t.Helper()
	var root any
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	forbiddenAnywhere := map[string]bool{
		"harness": true, "harnesses": true, "setups": true, "default_setup": true, "routing": true,
		"model_policy": true, "argv": true, "command": true, "model_args": true, "effort_args": true,
		"probe_command": true, "mcp_transport": true, "fallback_model": true, "fallback_harness": true,
		"first_activity_timeout": true,
	}
	var walk func(path string, node any)
	walk = func(path string, node any) {
		switch typed := node.(type) {
		case map[string]any:
			for key, child := range typed {
				childPath := key
				if path != "" {
					childPath = path + "." + key
				}
				if forbiddenAnywhere[key] {
					t.Fatalf("rendered deployment carries %s:\n%s", childPath, data)
				}
				if (key == "model" || key == "effort" || key == "model_tier") &&
					!strings.HasPrefix(childPath, "execution_settings.control_plane.triage.") &&
					!strings.HasPrefix(childPath, "execution_settings.control_plane.planning.") {
					t.Fatalf("rendered deployment carries executor %s:\n%s", childPath, data)
				}
				walk(childPath, child)
			}
		case []any:
			for _, child := range typed {
				walk(path+"[]", child)
			}
		}
	}
	walk("", root)
}

// The annotated example shows only supported deployment settings: it loads
// without a retired-key warning, states no agent harness, model, or effort
// anywhere, and keeps its policy and control-plane settings (DEC-132).
func TestDeploymentLoadsAnnotatedExample(t *testing.T) {
	path := filepath.Join("..", "..", "conveyor.example.yaml")
	var warnings warningLog
	cfg, err := LoadDeployment(path, warnings.logf)
	if err != nil {
		t.Fatal(err)
	}
	assertNoExecutorDetail(t, cfg)
	if lines := warnings.all(); len(lines) != 0 {
		t.Fatalf("the example carries retired execution detail: %q", lines)
	}
	example, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertDeploymentYAMLHasNoExecutorDetail(t, exampleWithoutFirstActivityTimeout(t, example))
	view := policyView(t, cfg)
	if !reflect.DeepEqual(view.StageTimeouts, map[string]string{"spec": "30m", "implement": "4h", "review": "1h", "verify": "1h"}) || view.ReviewSeats != 2 ||
		view.Triage != (TriageRoute{Model: "gpt-5.6-luna", TimeoutText: "20m"}) || view.Planning.Model != "gpt-5.6-luna" {
		t.Fatalf("example policy = %+v", view)
	}
	if _, err := LoadClient(path, nil); err != nil {
		t.Fatalf("client loader refused the annotated example: %v", err)
	}
}

// deploymentPolicyView is the policy and control-plane state a deployment
// value contributes at runtime: the workspace policy it seeds, parsed the way
// RuntimeConfig parses a stored document, plus the in-process stage settings.
type deploymentPolicyView struct {
	MaxBounces     int
	QueueTimeout   string
	StageTimeouts  map[string]string
	ReviewSeats    int
	Execution      ExecutionPolicy
	Repos          []Repo
	Monitor        MonitorConfig
	Triage         TriageRoute
	Planning       PlanningSettings
	PlanningModels []string
}

func policyView(t *testing.T, cfg *Config) deploymentPolicyView {
	t.Helper()
	stored, err := MarshalPolicyDocument(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runtime, _, err := ParseStoredWorkspaceDocument(stored, cfg, "policy view")
	if err != nil {
		t.Fatal(err)
	}
	view := deploymentPolicyView{
		MaxBounces: runtime.MaxBounces, QueueTimeout: runtime.WorkOrderQueueTimeoutText,
		StageTimeouts: map[string]string{}, ReviewSeats: len(runtime.Review.Seats),
		Execution: runtime.Execution, Repos: runtime.Repos, Monitor: runtime.Monitor,
		PlanningModels: cfg.PlanningModels,
	}
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		view.StageTimeouts[stage] = runtime.Routing.Stages[stage].TimeoutText
	}
	triage := runtime.Routing.Triage
	view.Triage = TriageRoute{Model: triage.Model, Effort: triage.Effort, TimeoutText: triage.TimeoutText}
	if cfg.ExecutionSettings != nil {
		view.Planning = cfg.ExecutionSettings.ControlPlane.Planning
	}
	return view
}

// legacySetupDeployment renders a pre-DEC-56 file whose authoritative
// settings live in the named default setup. withProjection adds a stale
// top-level projection and routing that disagree with that setup.
func legacySetupDeployment(t *testing.T, withProjection bool) []byte {
	t.Helper()
	fast := legacyExecutionSettingsYAML(
		map[string]any{
			"triage":   map[string]any{"model": "setup-triage-model", "effort": "medium", "timeout": "25m"},
			"planning": map[string]any{"model": "setup-planning-model", "effort": "low", "timeout": "35m", "exploration_output_tokens": 4000},
		},
		map[string]any{
			"spec":           legacyStageYAML("setup-spec-model", "45m"),
			"implementation": legacyStageYAML("setup-implement-model", "5h"),
			"verify":         legacyStageYAML("setup-verify-model", "90m"),
			"review":         map[string]any{"execution": "mcp", "timeout": "2h", "fallback_harness": "codex", "fallback_model": "setup-fallback-model"},
		})
	fastReview := legacyReviewYAML(map[string]any{"model": "seat-a"}, map[string]any{"model": "seat-b", "harness": "codex"}, map[string]any{"model": "seat-c", "effort": "high"})
	other := legacyExecutionSettingsYAML(
		map[string]any{"triage": map[string]any{"model": "other-triage-model", "timeout": "5m"}},
		map[string]any{
			"spec":           legacyStageYAML("other-spec-model", "11m"),
			"implementation": legacyStageYAML("other-implement-model", "12m"),
			"review":         map[string]any{"execution": "mcp", "timeout": "13m"},
		})
	document := Config{
		Workspace: "default", MaxBounces: 6,
		Database:  DatabaseForURL("postgres://conveyor@db.invalid/conveyor"),
		Execution: ExecutionPolicy{DefaultPlanState: "not_required", MergeApproval: true, VerifyStage: true, ImplementConcurrency: 3, ReviewConcurrency: 2},
		Repos:     []Repo{{Name: "conveyor", URL: "https://github.com/acme/conveyor.git", Base: "main"}},
	}
	legacy := map[string]any{}
	if withProjection {
		legacy["execution_settings"] = legacyExecutionSettingsYAML(
			map[string]any{
				"triage":   map[string]any{"model": "stale-triage-model", "timeout": "7m"},
				"planning": map[string]any{"model": "stale-triage-model", "timeout": "7m"},
			},
			map[string]any{
				"spec":           legacyStageYAML("stale-spec-model", "10m"),
				"implementation": legacyStageYAML("stale-implement-model", "1h"),
				"review":         map[string]any{"execution": "mcp", "timeout": "20m"},
			})
		legacy["review"] = legacyReviewYAML(map[string]any{"model": "stale-seat"})
		legacy["routing"] = map[string]any{"stages": map[string]any{
			"triage":    map[string]any{"model": "stale-routing-model", "timeout": "3m", "execution": "in_process"},
			"implement": map[string]any{"model": "stale-routing-implement", "harness": "codex", "timeout": "9m", "execution": "mcp"},
		}}
	}
	return withLegacyExecutorKeys(t, document, legacy, []map[string]any{
		legacySetupYAML("other", other, legacyReviewYAML(map[string]any{"model": "other-seat"}), ""),
		legacySetupYAML("fast", fast, fastReview, RefreshReviewFull),
	}, "fast")
}

// component-runtime "Configuration scopes": a pre-DEC-56 file keeps every
// policy and control-plane value the client loader resolved from it,
// including values held only in its named default setup, while all executor
// detail is dropped and the warning names fields without values.
func TestDeploymentLoadKeepsLegacyDefaultSetupPolicy(t *testing.T) {
	// Each want is what the file declares in the setup its default_setup
	// names; a stage without a timeout takes the policy default.
	type declared struct {
		data          []byte
		stageTimeouts map[string]string
		reviewSeats   int
		triage        TriageRoute
		planningModel string
	}
	fast := declared{stageTimeouts: map[string]string{"spec": "45m", "implement": "5h", "review": "2h", "verify": "90m"}, reviewSeats: 3,
		triage: TriageRoute{Model: "setup-triage-model", Effort: "medium", TimeoutText: "25m"}, planningModel: "setup-planning-model"}
	setupOnly, overriding := fast, fast
	setupOnly.data, overriding.data = legacySetupDeployment(t, false), legacySetupDeployment(t, true)
	fixtures := map[string]declared{
		"setup-only default setup":                    setupOnly,
		"default setup overriding a stale projection": overriding,
		"earlier init output": {data: legacyInitShapedDeployment(t), stageTimeouts: map[string]string{"spec": "30m", "implement": "4h", "review": "1h", "verify": "1h"}, reviewSeats: 1,
			triage: TriageRoute{Model: "gpt-5.6-luna", Effort: "high", TimeoutText: "20m"}, planningModel: "gpt-5.6-luna"},
	}
	for name, want := range fixtures {
		t.Run(name, func(t *testing.T) {
			path := writeDeploymentFixture(t, want.data)
			var warnings warningLog
			deployment, err := LoadDeployment(path, warnings.logf)
			if err != nil {
				t.Fatalf("deployment loader refused a previously valid file: %v", err)
			}
			assertNoExecutorDetail(t, deployment)
			got := policyView(t, deployment)
			if !reflect.DeepEqual(got.StageTimeouts, want.stageTimeouts) || got.ReviewSeats != want.reviewSeats || !reflect.DeepEqual(got.Triage, want.triage) || got.Planning.Model != want.planningModel {
				t.Fatalf("policy changed:\n got timeouts=%v seats=%d triage=%+v planning=%q\nwant timeouts=%v seats=%d triage=%+v planning=%q",
					got.StageTimeouts, got.ReviewSeats, got.Triage, got.Planning.Model, want.stageTimeouts, want.reviewSeats, want.triage, want.planningModel)
			}
			lines := warnings.all()
			if len(lines) != 1 || !strings.Contains(lines[0], "setups") || !strings.Contains(lines[0], "default_setup") {
				t.Fatalf("warnings = %q", lines)
			}
			for _, value := range []string{"setup-spec-model", "setup-fallback-model", "seat-a", "stale-spec-model", "fast", "codex", "gpt-5.6-sol"} {
				if strings.Contains(strings.TrimPrefix(lines[0], "config: "+path+":"), value) {
					t.Fatalf("warning %q echoes value %q", lines[0], value)
				}
			}
		})
	}
	t.Run("default setup values are the ones kept", func(t *testing.T) {
		deployment, err := ParseDeployment(legacySetupDeployment(t, true), "fast.yaml", nil)
		if err != nil {
			t.Fatal(err)
		}
		view := policyView(t, deployment)
		if view.StageTimeouts["spec"] != "45m" || view.StageTimeouts["implement"] != "5h" || view.StageTimeouts["review"] != "2h" || view.StageTimeouts["verify"] != "90m" || view.ReviewSeats != 3 {
			t.Fatalf("default setup timeouts or seat count lost: %+v", view)
		}
		if view.Triage.Model != "setup-triage-model" || view.Triage.Effort != "medium" || view.Triage.TimeoutText != "25m" || view.Planning.Model != "setup-planning-model" || view.Planning.ExplorationOutputTokens != 4000 {
			t.Fatalf("default setup control-plane settings lost: triage=%+v planning=%+v", view.Triage, view.Planning)
		}
		if view.MaxBounces != 6 || view.Execution.DefaultPlanState != "not_required" || !view.Execution.MergeApproval || !view.Execution.VerifyStage || view.Execution.ImplementConcurrency != 3 || view.Execution.ReviewConcurrency != 2 {
			t.Fatalf("top-level gates or bounce limit changed: %+v", view)
		}
	})
}

// req-security-boundaries REQ-2: the rendered file names the backend and never
// the URL, whatever the caller passes, and the loader restores the URL from the
// environment, so the daemon reaches the backend the file names.
func TestMarshalDeploymentOmitsDatabaseURL(t *testing.T) {
	const password = "fixture-render-pw-71c"
	for _, tc := range []struct{ raw, backend string }{
		{"postgres://fixture:" + password + "@db.invalid/conveyor", "postgres"},
		{"singlestore://fixture:" + password + "@db.invalid/conveyor", "singlestore"},
		{"fixture:" + password + "@tcp(db.invalid:3306)/conveyor", "singlestore"},
	} {
		rendered, err := MarshalDeployment(&Config{Database: DatabaseForURL(tc.raw)})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rendered), password) || strings.Contains(string(rendered), "url:") {
			t.Fatalf("%s: rendered file holds the URL or its key", tc.backend)
		}
		var document struct {
			Database map[string]any `yaml:"database"`
		}
		if err = yaml.Unmarshal(rendered, &document); err != nil {
			t.Fatal(err)
		}
		if len(document.Database) != 1 || document.Database["backend"] != tc.backend {
			t.Fatalf("%s: database node has %d keys, want backend only", tc.backend, len(document.Database))
		}
		holds, err := DeploymentHoldsDatabaseURL(rendered)
		if err != nil || holds {
			t.Fatalf("%s: holds=%t err=%v", tc.backend, holds, err)
		}
	}
}

func TestDeploymentHoldsDatabaseURL(t *testing.T) {
	for _, tc := range []struct {
		name, document string
		want           bool
	}{
		{"no database", "workspace: demo\n", false},
		{"backend only", "database: {backend: postgres}\n", false},
		{"empty url", "database: {backend: postgres, url: \"\"}\n", false},
		{"url", "database: {url: \"postgres://fixture:fixture-pw@db.invalid/conveyor\"}\n", true},
		{"url through an alias", "shared: &shared {url: \"postgres://fixture:fixture-pw@db.invalid/conveyor\"}\ndatabase: *shared\n", true},
		{"url through a merge key", "shared: &shared {url: \"postgres://fixture:fixture-pw@db.invalid/conveyor\"}\ndatabase: {<<: *shared}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DeploymentHoldsDatabaseURL([]byte(tc.document))
			if err != nil || got != tc.want {
				t.Fatalf("got %t err=%v, want %t", got, err, tc.want)
			}
		})
	}
	_, err := DeploymentHoldsDatabaseURL([]byte("database: {url: [\"postgres://fixture:fixture-pw@db.invalid/conveyor\"]}\n"))
	if err == nil {
		t.Fatal("a url that is not a string must fail")
	}
	if strings.Contains(err.Error(), "fixture-pw") {
		t.Fatal("the error repeats the document's password")
	}
}

// everyRemovedKeyDeployment is a deployment file that carries every
// agent-stage key this release removed from the configuration types beside
// its policy and control-plane settings, most with values the earlier
// validation would refuse (component-runtime invariant 13).
const everyRemovedKeyDeployment = `workspace: default
database: {url: "postgres://db.invalid/conveyor"}
execution_settings:
  control_plane:
    planning: {model: deploy-planner, timeout: 9m}
    spec: {model: "removed spec!", effort: extreme, timeout: 31m}
  spec: {harness: "bad harness!", model: "", model_policy: bogus, effort: extreme, timeout: 32m}
  implementation: {harness: missing, model: removed-impl, model_policy: explicit, effort: maximal, timeout: 3h}
  verify: {harness: missing, model: removed-verify, model_policy: harness_default, effort: high, timeout: 75m}
  review: {execution: sideways, timeout: 55m, fallback_model: removed-fallback, fallback_harness: missing}
routing:
  stages:
    triage: {model: route-triage, model_tier: route-tier, effort: low, timeout: 9m, execution: mcp, harness: missing}
    implement: {model: removed-route, model_policy: nonsense, harness: missing, effort: extreme, harnesses: [a, b], model_tier: big, timeout: 7h, execution: in_process}
    review: {model: removed-review, harness: missing, effort: high, timeout: 65m, execution: in_process}
review:
  distinct_models: true
  seats:
    - {model: removed-seat, harness: missing, effort: extreme}
    - {model: ""}
    - {}
planning_models: [deploy-planner]
`

// A deployment file with every removed key loads, names each retired key
// once without its value, and resolves the stage timeouts, seat count,
// distinct_models, and triage settings the earlier loader resolved; the
// legacy triage route spellings still supply the triage model and effort
// (component-runtime invariant 13; DEC-132(3)).
func TestDeploymentWithEveryRemovedKeyLoadsAndLogsNames(t *testing.T) {
	var warnings warningLog
	cfg, err := ParseDeployment([]byte(everyRemovedKeyDeployment), "every-key.yaml", warnings.logf)
	if err != nil {
		t.Fatal(err)
	}
	assertNoExecutorDetail(t, cfg)
	// Stage timeouts come from execution_settings first, then the routes,
	// as before; the route's own 7h implement timeout yields to 3h.
	for stage, want := range map[string]string{"spec": "32m", "implement": "3h", "review": "55m", "verify": "75m"} {
		if got := cfg.Routing.Stages[stage]; got.TimeoutText != want || got.Execution != ExecutionMCP {
			t.Fatalf("%s route = %+v, want timeout %s over MCP", stage, got, want)
		}
	}
	if len(cfg.Review.Seats) != 3 || !cfg.Review.DistinctModels {
		t.Fatalf("review = %+v, want three seats with distinct models", cfg.Review)
	}
	if want := (TriageRoute{Model: "route-triage", Effort: "low", TimeoutText: "9m", Timeout: 9 * time.Minute}); cfg.Routing.Triage != want {
		t.Fatalf("triage route = %+v, want %+v", cfg.Routing.Triage, want)
	}
	if triage := cfg.ExecutionSettings.ControlPlane.Triage; triage != (ModelTimeoutSettings{Model: "route-triage", Effort: "low", TimeoutText: "9m"}) {
		t.Fatalf("control-plane triage = %+v", triage)
	}
	if planning := cfg.ExecutionSettings.ControlPlane.Planning; planning.Model != "deploy-planner" || planning.TimeoutText != "9m" {
		t.Fatalf("planning = %+v", planning)
	}
	lines := warnings.all()
	if len(lines) != 1 {
		t.Fatalf("warnings = %q, want one line", lines)
	}
	for _, name := range []string{
		"execution_settings.control_plane.spec.model", "execution_settings.control_plane.spec.effort",
		"execution_settings.spec.harness", "execution_settings.spec.model", "execution_settings.spec.model_policy", "execution_settings.spec.effort",
		"execution_settings.implementation.harness", "execution_settings.implementation.model", "execution_settings.implementation.model_policy", "execution_settings.implementation.effort",
		"execution_settings.verify.harness", "execution_settings.verify.model", "execution_settings.verify.model_policy", "execution_settings.verify.effort",
		"execution_settings.review.execution", "execution_settings.review.fallback_model", "execution_settings.review.fallback_harness",
		"routing.stages.triage.execution", "routing.stages.triage.harness",
		"routing.stages.implement.model", "routing.stages.implement.model_policy", "routing.stages.implement.harness",
		"routing.stages.implement.effort", "routing.stages.implement.harnesses", "routing.stages.implement.model_tier", "routing.stages.implement.execution",
		"routing.stages.review.model", "routing.stages.review.harness", "routing.stages.review.effort", "routing.stages.review.execution",
		"review.seats[].model", "review.seats[].harness", "review.seats[].effort",
	} {
		if !strings.Contains(lines[0], name) {
			t.Fatalf("warning %q does not name %s", lines[0], name)
		}
	}
	// The triage spellings still apply, so they are moved, not retired.
	for _, adapted := range []string{"routing.stages.triage.model", "routing.stages.triage.effort"} {
		if strings.Contains(lines[0], adapted) {
			t.Fatalf("warning %q names %s, whose value still applies", lines[0], adapted)
		}
	}
	for _, value := range []string{"removed spec!", "extreme", "bad harness!", "bogus", "removed-impl", "maximal", "removed-verify", "sideways",
		"removed-fallback", "route-triage", "route-tier", "removed-route", "nonsense", "missing", "removed-review", "removed-seat"} {
		if strings.Contains(lines[0], value) {
			t.Fatalf("warning %q echoes value %q", lines[0], value)
		}
	}
}

type legacyTriageRouteCase struct{ document, model, effort string }

// legacyTriageRouteCases are the legacy triage route spellings with the model
// and effort each one resolves to.
func legacyTriageRouteCases() map[string]legacyTriageRouteCase {
	return map[string]legacyTriageRouteCase{
		"control plane wins": {
			document: "execution_settings: {control_plane: {triage: {model: control-model, effort: high}}}\nrouting: {stages: {triage: {model: route-model, model_tier: route-tier, effort: low}}}\n",
			model:    "control-model", effort: "high",
		},
		"route model": {
			document: "routing: {stages: {triage: {model: route-model, model_tier: route-tier, effort: low}}}\n",
			model:    "route-model", effort: "low",
		},
		"model tier alias": {
			document: "routing: {stages: {triage: {model_tier: route-tier}}}\n",
			model:    "route-tier",
		},
		"blank control-plane model takes the route": {
			document: "execution_settings: {control_plane: {triage: {model: \"\", effort: high}}}\nrouting: {stages: {triage: {model: route-model, effort: low}}}\n",
			model:    "route-model", effort: "high",
		},
		"route shared with an agent stage through an anchor": {
			document: "routing: {stages: {triage: &shared {model: anchored-model, effort: minimal, timeout: 4m}, spec: *shared}}\n",
			model:    "anchored-model", effort: "minimal",
		},
	}
}

// The legacy triage route keeps its earlier precedence: the control-plane
// triage settings win, the route's model comes next, and its model_tier
// alias supplies the model only when the route names none (DEC-132(3)).
func TestDeploymentLegacyTriageRoutePrecedence(t *testing.T) {
	for name, test := range legacyTriageRouteCases() {
		t.Run(name, func(t *testing.T) {
			data := "workspace: default\n" + test.document
			var warnings warningLog
			cfg, err := ParseDeployment([]byte(data), name+".yaml", warnings.logf)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Routing.Triage.Model != test.model || cfg.Routing.Triage.Effort != test.effort {
				t.Fatalf("triage route = %+v, want model %q effort %q", cfg.Routing.Triage, test.model, test.effort)
			}
			if got := cfg.ExecutionSettings.ControlPlane.Triage; got.Model != test.model || got.Effort != test.effort {
				t.Fatalf("control-plane triage = %+v", got)
			}
			for _, line := range warnings.all() {
				if strings.Contains(line, "routing.stages.triage.model") || strings.Contains(line, "routing.stages.triage.effort") {
					t.Fatalf("warning %q retires a triage spelling that still applies", line)
				}
			}
			if strings.Contains(test.document, "spec: *shared") {
				lines := warnings.all()
				if cfg.Routing.Stages["spec"].TimeoutText != "4m" || len(lines) != 1 || !strings.Contains(lines[0], "routing.stages.spec.model") || !strings.Contains(lines[0], "routing.stages.spec.effort") {
					t.Fatalf("aliased spec route = %+v warnings=%q", cfg.Routing.Stages["spec"], lines)
				}
			}
		})
	}
}

// exampleWithoutFirstActivityTimeout drops the example's first_activity_timeout,
// a policy key the rendered-file walk refuses only because conveyor init
// never writes it.
func exampleWithoutFirstActivityTimeout(t *testing.T, example []byte) []byte {
	t.Helper()
	var root map[string]any
	if err := yaml.Unmarshal(example, &root); err != nil {
		t.Fatal(err)
	}
	if execution, ok := root["execution"].(map[string]any); ok {
		delete(execution, "first_activity_timeout")
	}
	data, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A deployment file written before the write-time opt-in still decodes with
// install_conveyor. The value is no install trigger, and the server's
// persistence boundary strips it before storage (req-repository-onboarding
// AC-3.1; component-http-api invariant 31).
func TestDeploymentLegacyInstallConveyorDecodesAndIsNotPersisted(t *testing.T) {
	legacy := string(legacyInitShapedDeployment(t))
	if !strings.Contains(legacy, "install_conveyor: true") {
		t.Fatalf("legacy fixture carries no install_conveyor:\n%s", legacy)
	}
	for _, value := range []string{"true", "false"} {
		data := strings.ReplaceAll(legacy, "install_conveyor: true", "install_conveyor: "+value)
		cfg, err := LoadDeployment(writeDeploymentFixture(t, []byte(data)), nil)
		if err != nil {
			t.Fatalf("legacy install_conveyor %s: %v", value, err)
		}
		if len(cfg.Repos) != 1 || cfg.Repos[0].Name != "conveyor" {
			t.Fatalf("repositories = %+v", cfg.Repos)
		}
		stored, err := MarshalPolicyDocument(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(stored), "install_conveyor") {
			t.Fatalf("persisted document carries install_conveyor %s:\n%s", value, stored)
		}
		if strings.Contains(string(mustMarshalJSON(t, cfg.PolicyDocument())), "install_conveyor") {
			t.Fatalf("policy projection emits install_conveyor %s", value)
		}
	}
}

func mustMarshalJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The deployment file seeds a new workspace row as it stands. Every policy that
// a workspace save accepts therefore leaves the parser with its mode and its
// full table, in the parsed settings, the stored row, and the rendered file. A
// policy that a save refuses stops the parse with the file, the field, and the
// rule, and without the value.
func TestDeploymentRiskModePresence(t *testing.T) {
	const path = "deployment-fixture.yaml"
	const base = "workspace: demo\ndatabase: {backend: memory}\nexecution_settings: {control_plane: {triage: {model: fixture-model}}}\nrepos: []\n"
	for _, tc := range riskModeCases() {
		// The second shape carries retired detail, so the document is decoded
		// and rendered once more before the policy is read.
		for shape, prefix := range map[string]string{"current": "", "with retired detail": "harnesses: [{name: codex}]\n"} {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				cfg, err := ParseDeployment([]byte(prefix+base+tc.yaml), path, nil)
				if tc.refusal != "" {
					if cfg != nil || err == nil || !strings.HasPrefix(err.Error(), "parse "+path+": ") || !strings.Contains(err.Error(), tc.refusal) {
						t.Fatalf("config=%v err=%v, want a refusal naming %s and %q", cfg != nil, err, path, tc.refusal)
					}
					if strings.Contains(err.Error(), "strict") {
						t.Fatalf("the refusal repeats the supplied mode: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				stored, err := MarshalPolicyDocument(cfg)
				if err != nil {
					t.Fatal(err)
				}
				requireStatedRiskPolicy(t, "stored row", stored, tc.stored)
				rendered, err := MarshalDeployment(cfg)
				if err != nil {
					t.Fatal(err)
				}
				requireStatedRiskPolicy(t, "rendered deployment", rendered, tc.stored)
				again, err := ParseDeployment(rendered, path, nil)
				if err != nil {
					t.Fatalf("rendered deployment does not reload: %v", err)
				}
				if !reflect.DeepEqual(again.RiskPolicy, cfg.RiskPolicy) {
					t.Fatalf("reload changed the policy to %+v, want %+v", again.RiskPolicy, cfg.RiskPolicy)
				}
			})
		}
	}
}

// hostTriple is the model, effort, and time limit of one stage that runs inside
// the server.
type hostTriple struct{ model, effort, timeout string }

// hostSettings are the settings a deployment file gives the server: triage,
// planning, and the time limits of the spec, implement, review, and verify
// stages. exploration and models are the planning values a file can also state.
type hostSettings struct {
	triage, planning hostTriple
	stages           [4]string
	exploration      int
	models           []string
}

// The expected values are written out here. A test that read them from the
// constants under test would accept any change to those constants.
var (
	fallbackHostTriple = hostTriple{"gpt-5.6-luna", "high", "20m"}
	defaultHostStages  = [4]string{"30m", "4h", "1h", "1h"}
)

// setHostModelEnvironment sets every process model override and pins the other
// variables the loader reads, so a comparison depends on the file alone and
// shows that parsing ignores the overrides.
func setHostModelEnvironment(t *testing.T) {
	t.Helper()
	for name, value := range map[string]string{
		ControlPlaneModelEnv: "environment-general", TriageModelEnv: "environment-triage", PlanningModelEnv: "environment-planning",
		"CONVEYOR_DATABASE_URL": "postgres://conveyor@db.invalid/conveyor", "CONVEYOR_DATABASE_MAX_CONNS": "", "CONVEYOR_SINGLESTORE_COMPRESS": "",
	} {
		t.Setenv(name, value)
	}
}

// requireHostSettings compares the complete routing, execution settings, and
// planning models, and the time limits of the workspace row the file seeds.
func requireHostSettings(t *testing.T, cfg *Config, want hostSettings) {
	t.Helper()
	duration := func(text string) time.Duration {
		parsed, err := time.ParseDuration(text)
		if err != nil {
			t.Fatalf("expected duration %q: %v", text, err)
		}
		return parsed
	}
	stages := map[string]StageRoute{}
	limits := map[string]string{}
	for i, stage := range []string{"spec", "implement", "review", "verify"} {
		stages[stage] = StageRoute{Execution: ExecutionMCP, TimeoutText: want.stages[i], Timeout: duration(want.stages[i])}
		limits[stage] = want.stages[i]
	}
	routing := Routing{Stages: stages, Triage: TriageRoute{
		Model: want.triage.model, Effort: want.triage.effort, TimeoutText: want.triage.timeout, Timeout: duration(want.triage.timeout),
	}}
	exploration := want.exploration
	if exploration == 0 {
		exploration = 10000
	}
	settings := &ContextualExecutionSettings{
		ControlPlane: ControlPlaneSettings{
			Triage: ModelTimeoutSettings{Model: want.triage.model, Effort: want.triage.effort, TimeoutText: want.triage.timeout},
			Planning: PlanningSettings{
				Model: want.planning.model, Effort: want.planning.effort, TimeoutText: want.planning.timeout, ExplorationOutputTokens: exploration,
				Context: LineageContextSettings{Depth: 5, Nodes: 32, RenderableBytes: 262144, ArtifactRefs: 64, AuthorityNodes: 256},
			},
		},
		Spec:           ImplementationSettings{TimeoutText: want.stages[0]},
		Implementation: ImplementationSettings{TimeoutText: want.stages[1]},
		Review:         ReviewExecutionSettings{Execution: ExecutionMCP, TimeoutText: want.stages[2]},
		Verify:         ImplementationSettings{TimeoutText: want.stages[3]},
	}
	models := want.models
	if models == nil {
		models = []string{want.planning.model}
	}
	if !reflect.DeepEqual(cfg.Routing, routing) {
		t.Fatalf("routing = %+v, want %+v", cfg.Routing, routing)
	}
	if !reflect.DeepEqual(cfg.ExecutionSettings, settings) {
		t.Fatalf("execution settings = %+v, want %+v", cfg.ExecutionSettings, settings)
	}
	if !reflect.DeepEqual(cfg.PlanningModels, models) {
		t.Fatalf("planning models = %q, want %q", cfg.PlanningModels, models)
	}
	view := policyView(t, cfg)
	if !reflect.DeepEqual(view.StageTimeouts, limits) || view.Planning != settings.ControlPlane.Planning ||
		view.Triage != (TriageRoute{Model: want.triage.model, Effort: want.triage.effort, TimeoutText: want.triage.timeout}) {
		t.Fatalf("seeded policy = %+v, want limits %v and the same triage and planning", view, limits)
	}
}

// earlierInitDeployment is the file conveyor init wrote while it still stated
// the models and time limits, byte for byte.
const earlierInitDeployment = `database:
    backend: postgres
execution:
    default_plan_state: needed
    implement_concurrency: 1
    merge_approval: true
    progress_report_interval: ""
    review_concurrency: 1
    verify_stage: false
execution_settings:
    control_plane:
        planning:
            context:
                artifact_refs: 0
                authority_nodes: 0
                depth: 0
                nodes: 0
                renderable_bytes: 0
            effort: high
            exploration_output_tokens: 0
            model: gpt-5.6-luna
            timeout: 20m
        triage:
            effort: high
            model: gpt-5.6-luna
            timeout: 20m
    implementation:
        timeout: 4h
    review:
        timeout: 1h
    spec:
        timeout: 30m
max_bounces: 3
monitor:
    enabled: false
    poll_interval: 1m
    startup_window: 24h
repos:
    - base: main
      github: example/app
      name: app
      url: https://github.com/example/app
review:
    seats:
        - {}
work_order_queue_timeout: 24h
workspace: demo
`

// A file that already loads keeps every setting it gives the server. The
// expected values were recorded with the loader that still required a triage
// model, and the same test passes on that loader.
func TestDeploymentHostCompatibility(t *testing.T) {
	setHostModelEnvironment(t)
	example, err := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	inherited := func(triage hostTriple, stages [4]string) hostSettings {
		return hostSettings{triage: triage, planning: triage, stages: stages}
	}
	const file = "workspace: default\n"
	const fullRoute = "routing: {stages: {triage: {model: r, effort: low, timeout: 9m}}}\n"
	setup := hostSettings{
		triage: hostTriple{"setup-triage-model", "medium", "25m"}, planning: hostTriple{"setup-planning-model", "low", "35m"},
		stages: [4]string{"45m", "5h", "2h", "90m"}, exploration: 4000,
	}
	type row struct {
		name, data string
		want       hostSettings
	}
	rows := []row{
		{"annotated example", string(example), inherited(hostTriple{"gpt-5.6-luna", "", "20m"}, defaultHostStages)},
		{"earlier init output", earlierInitDeployment, inherited(fallbackHostTriple, defaultHostStages)},
		{"init output with executor keys", string(legacyInitShapedDeployment(t)), inherited(fallbackHostTriple, defaultHostStages)},
		{"init output that asks for no install", strings.ReplaceAll(string(legacyInitShapedDeployment(t)), "install_conveyor: true", "install_conveyor: false"), inherited(fallbackHostTriple, defaultHostStages)},
		{"setup only", string(legacySetupDeployment(t, false)), setup},
		{"setup over a stale projection", string(legacySetupDeployment(t, true)), setup},
		{"every removed key", everyRemovedKeyDeployment, hostSettings{
			triage: hostTriple{"route-triage", "low", "9m"}, planning: hostTriple{"deploy-planner", "low", "9m"}, stages: [4]string{"32m", "3h", "55m", "75m"}}},
		{"retired values", retiredValuesDeployment, inherited(hostTriple{"gpt-luna", "", "20m"}, [4]string{"45m", "3h", "50m", "1h"})},
		{"shared anchors", sharedAnchorDeployment, inherited(hostTriple{"gpt-luna", "high", "20m"}, [4]string{"45m", "3h", "1h", "1h"})},
		{"model only", file + "execution_settings: {control_plane: {triage: {model: m}}}\n", inherited(hostTriple{"m", "", "2h0m0s"}, defaultHostStages)},
		{"model with blank settings", file + "execution_settings: {control_plane: {triage: {model: m, effort: \"\", timeout: \"\"}, planning: {model: \"\", effort: \"\", timeout: \"\"}}}\n",
			inherited(hostTriple{"m", "", "2h0m0s"}, defaultHostStages)},
		{"model with a space as its limit", file + "execution_settings: {control_plane: {triage: {model: m, timeout: \" \"}}}\n", inherited(hostTriple{"m", "", "2h0m0s"}, defaultHostStages)},
		{"route model beside its alias", file + "routing: {stages: {triage: {model: r, model_tier: t}}}\n", inherited(hostTriple{"r", "", "2h0m0s"}, defaultHostStages)},
		{"route alias only", file + "routing: {stages: {triage: {model_tier: t}}}\n", inherited(hostTriple{"t", "", "2h0m0s"}, defaultHostStages)},
		{"explicit settings over a route", file + "execution_settings: {control_plane: {triage: {model: m, effort: high, timeout: 8m}}}\n" + fullRoute,
			inherited(hostTriple{"m", "high", "8m"}, defaultHostStages)},
		{"route under a blank model and limit", file + "execution_settings: {control_plane: {triage: {model: \"\", effort: high, timeout: \"\"}}}\n" + fullRoute,
			inherited(hostTriple{"r", "high", "9m"}, defaultHostStages)},
	}
	for name, test := range legacyTriageRouteCases() {
		want := inherited(hostTriple{test.model, test.effort, "2h0m0s"}, defaultHostStages)
		if strings.Contains(test.document, "timeout: 4m") {
			want = inherited(hostTriple{test.model, test.effort, "4m"}, [4]string{"4m", "4h", "1h", "1h"})
		}
		rows = append(rows, row{"legacy triage route/" + name, file + test.document, want})
	}
	for _, tc := range riskModeCases() {
		if tc.refusal != "" {
			continue
		}
		for shape, prefix := range map[string]string{"current": "", "with retired detail": "harnesses: [{name: codex}]\n"} {
			rows = append(rows, row{"risk policy/" + tc.name + "/" + shape,
				file + prefix + "execution_settings: {control_plane: {triage: {model: fixture-model}}}\n" + tc.yaml,
				inherited(hostTriple{"fixture-model", "", "2h0m0s"}, defaultHostStages)})
		}
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseDeployment([]byte(tc.data), "existing.yaml", nil)
			if err != nil {
				t.Fatal(err)
			}
			requireHostSettings(t, cfg, tc.want)
			// Rendering writes the settings out, and the written file gives
			// them again.
			rendered, err := MarshalDeployment(cfg)
			if err != nil {
				t.Fatal(err)
			}
			again, err := ParseDeployment(rendered, "rendered.yaml", nil)
			if err != nil {
				t.Fatalf("the rendered file does not load: %v", err)
			}
			requireHostSettings(t, again, tc.want)
		})
	}
}

// A file that names no triage model takes the built-in triage settings and keeps
// each setting it does state. A refusal of a stated value stays, with and
// without a model.
func TestDeploymentHostDefaults(t *testing.T) {
	setHostModelEnvironment(t)
	const file = "workspace: default\n"
	triage := func(body string) string {
		return file + "execution_settings: {control_plane: {triage: {" + body + "}}}\n"
	}
	planning := func(body string) string {
		return file + "execution_settings: {control_plane: {planning: {" + body + "}}}\n"
	}
	route := func(body string) string {
		return file + "routing: {stages: {triage: {" + body + "}}}\n"
	}
	with := func(triage, planning hostTriple) hostSettings {
		return hostSettings{triage: triage, planning: planning, stages: defaultHostStages}
	}
	low, sevenMinutes := hostTriple{"gpt-5.6-luna", "low", "20m"}, hostTriple{"gpt-5.6-luna", "high", "7m"}
	nineMinutes := hostTriple{"gpt-5.6-luna", "high", "9m"}
	for _, tc := range []struct {
		name, data string
		want       hostSettings
	}{
		{"nothing stated", file, with(fallbackHostTriple, fallbackHostTriple)},
		{"blank settings", triage(`model: "", effort: "", timeout: ""`), with(fallbackHostTriple, fallbackHostTriple)},
		{"spaces as settings", triage(`model: " ", effort: " ", timeout: " "`), with(fallbackHostTriple, fallbackHostTriple)},
		{"effort only", triage("effort: low"), with(low, low)},
		{"limit only", triage("timeout: 7m"), with(sevenMinutes, sevenMinutes)},
		{"planning only", planning("model: p, effort: medium, timeout: 8m"), with(fallbackHostTriple, hostTriple{"p", "medium", "8m"})},
		{"planning model and spec limit", file + "execution_settings: {control_plane: {planning: {model: p}}, spec: {timeout: 40m}}\n", hostSettings{
			triage: fallbackHostTriple, planning: hostTriple{"p", "high", "20m"}, stages: [4]string{"40m", "4h", "1h", "1h"}}},
		{"route effort only", route("effort: low"), with(low, low)},
		{"route limit only", route("timeout: 9m"), with(nineMinutes, nineMinutes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseDeployment([]byte(tc.data), "fallback.yaml", nil)
			if err != nil {
				t.Fatal(err)
			}
			requireHostSettings(t, cfg, tc.want)
		})
	}
	const triageLimit = "execution_settings.control_plane.triage.timeout must be a positive duration"
	const planningLimit = "execution_settings.control_plane.planning.timeout must be a positive duration"
	for _, tc := range []struct{ name, stage, setting, refusal string }{
		{"triage zero", "triage", "timeout: 0", triageLimit},
		{"triage zero seconds", "triage", "timeout: 0s", triageLimit},
		{"triage negative limit", "triage", "timeout: -5m", triageLimit},
		{"triage unknown effort", "triage", "effort: extreme", "execution_settings.control_plane.triage.effort must be minimal, low, medium, or high"},
		{"planning zero", "planning", "timeout: 0", planningLimit},
		{"planning zero seconds", "planning", "timeout: 0s", planningLimit},
		{"planning negative limit", "planning", "timeout: -5m", planningLimit},
		{"planning unknown effort", "planning", "effort: extreme", "execution_settings.control_plane.planning.effort must be minimal, low, medium, or high"},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			model := "triage: {model: m}, planning: {" + tc.setting + "}"
			if tc.stage == "triage" {
				model = "triage: {model: m, " + tc.setting + "}"
			}
			for _, data := range []string{
				file + "execution_settings: {control_plane: {" + tc.stage + ": {" + tc.setting + "}}}\n",
				file + "execution_settings: {control_plane: {" + model + "}}\n",
			} {
				if cfg, err := ParseDeployment([]byte(data), "refused.yaml", nil); cfg != nil || err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("%s: config=%v err=%v, want %q", data, cfg != nil, err, tc.refusal)
				}
			}
		})
	}
	// Only the stage route is a legacy spelling. A triage key directly under
	// routing was never one, and stays unknown.
	t.Run("routing.triage is unknown", func(t *testing.T) {
		_, err := ParseDeployment([]byte(file+"routing: {triage: {model: r}}\n"), "route.yaml", nil)
		if err == nil || !strings.Contains(err.Error(), "field triage not found") {
			t.Fatalf("err = %v, want the unknown-key refusal", err)
		}
	})
	t.Run("other callers still need a model", func(t *testing.T) {
		_, err := normalizeDeployment(&Config{Workspace: "default"}, "in code")
		if err == nil || !strings.Contains(err.Error(), "execution_settings.control_plane.triage.model is required") {
			t.Fatalf("err = %v", err)
		}
	})
}

// The process model variables apply when a stage runs, over the parsed value:
// the stage's own variable first, then the general one, then the file.
func TestDeploymentHostModelResolution(t *testing.T) {
	const general, triage, planning = ControlPlaneModelEnv, TriageModelEnv, PlanningModelEnv
	const file = "gpt-5.6-luna"
	for _, tc := range []struct {
		name                     string
		environment              map[string]string
		wantTriage, wantPlanning string
	}{
		{"no variable", nil, file, file},
		{"general only", map[string]string{general: "g"}, "g", "g"},
		{"triage over general", map[string]string{general: "g", triage: "t"}, "t", "g"},
		{"planning over general", map[string]string{general: "g", planning: "p"}, "g", "p"},
		{"both over general", map[string]string{general: "g", triage: "t", planning: "p"}, "t", "p"},
		{"both without general", map[string]string{triage: "t", planning: "p"}, "t", "p"},
		{"blank stage variables", map[string]string{general: "g", triage: " ", planning: " "}, "g", "g"},
		{"all blank", map[string]string{general: " ", triage: "", planning: " "}, file, file},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{general, triage, planning} {
				t.Setenv(name, tc.environment[name])
			}
			cfg, err := ParseDeployment([]byte("workspace: default\n"), "models.yaml", nil)
			if err != nil {
				t.Fatal(err)
			}
			requireHostSettings(t, cfg, hostSettings{triage: fallbackHostTriple, planning: fallbackHostTriple, stages: defaultHostStages})
			if got := ResolveControlPlaneModel("triage", cfg.Routing.Triage.Model); got != tc.wantTriage {
				t.Errorf("triage model = %q, want %q", got, tc.wantTriage)
			}
			if got := ResolveControlPlaneModel("planning", cfg.ExecutionSettings.ControlPlane.Planning.Model); got != tc.wantPlanning {
				t.Errorf("planning model = %q, want %q", got, tc.wantPlanning)
			}
		})
	}
}
