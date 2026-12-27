package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// DEC-59 clause 2; req-delivery-and-forge AC-1.11: the App key encryption key
// resolves from the canonical name or its deprecated alias, refuses
// conflicting values, and never echoes a value.
func TestGitHubAppKeyEncryptionKeyResolution(t *testing.T) {
	first := bytes.Repeat([]byte{7}, 32)
	second := bytes.Repeat([]byte{9}, 32)
	encodedFirst := base64.StdEncoding.EncodeToString(first)
	encodedSecond := base64.StdEncoding.EncodeToString(second)
	tests := []struct {
		name        string
		environment map[string]string
		want        []byte
		wantErr     []string
		conflict    bool
		wantWarning bool
	}{
		{name: "new only", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: encodedFirst}, want: first},
		{name: "new only with surrounding whitespace", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: " \t" + encodedFirst + "\n"}, want: first},
		{name: "old only", environment: map[string]string{DeprecatedGitHubAppKeyEncryptionKeyEnv: encodedFirst}, want: first, wantWarning: true},
		{name: "old only with whitespace-only new", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: "  ", DeprecatedGitHubAppKeyEncryptionKeyEnv: encodedFirst}, want: first, wantWarning: true},
		{name: "both equal", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: encodedFirst, DeprecatedGitHubAppKeyEncryptionKeyEnv: encodedFirst}, want: first},
		{name: "both equal after trimming", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: encodedFirst + " ", DeprecatedGitHubAppKeyEncryptionKeyEnv: "\t" + encodedFirst}, want: first},
		{name: "new with whitespace-only old", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: encodedFirst, DeprecatedGitHubAppKeyEncryptionKeyEnv: " "}, want: first},
		{name: "both different", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: encodedFirst, DeprecatedGitHubAppKeyEncryptionKeyEnv: encodedSecond}, conflict: true, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv}},
		{name: "both different and undecodable", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: "not-base64", DeprecatedGitHubAppKeyEncryptionKeyEnv: "also-not-base64"}, conflict: true, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv}},
		{name: "unset", environment: map[string]string{}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "required"}},
		{name: "whitespace only", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: " ", DeprecatedGitHubAppKeyEncryptionKeyEnv: "\t"}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "required"}},
		{name: "new malformed base64", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: "not-base64"}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "exactly 32 bytes"}},
		{name: "new raw URL base64 is not standard", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xfb}, 32))}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "exactly 32 bytes"}},
		{name: "new decodes to 31 bytes", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: base64.StdEncoding.EncodeToString(make([]byte, 31))}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "exactly 32 bytes"}},
		{name: "new decodes to 33 bytes", environment: map[string]string{GitHubAppKeyEncryptionKeyEnv: base64.StdEncoding.EncodeToString(make([]byte, 33))}, wantErr: []string{GitHubAppKeyEncryptionKeyEnv, "exactly 32 bytes"}},
		{name: "old malformed names the old variable", environment: map[string]string{DeprecatedGitHubAppKeyEncryptionKeyEnv: base64.StdEncoding.EncodeToString(make([]byte, 16))}, wantErr: []string{DeprecatedGitHubAppKeyEncryptionKeyEnv, "exactly 32 bytes"}, wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resolver gitHubAppKeyEncryptionKeyResolver
			var warnings []string
			warnf := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			key, err := resolver.resolve(func(name string) string { return tt.environment[name] }, warnf)
			if tt.wantErr == nil {
				if err != nil || !bytes.Equal(key, tt.want) {
					t.Fatalf("key=%x err=%v, want %x", key, err, tt.want)
				}
			} else {
				if err == nil || key != nil {
					t.Fatalf("key=%x err=%v, want error", key, err)
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q lacks %q", err, want)
					}
				}
				if errors.Is(err, ErrGitHubAppKeyEncryptionKeyConflict) != tt.conflict {
					t.Fatalf("conflict classification=%v, want %v: %v", !tt.conflict, tt.conflict, err)
				}
			}
			if tt.wantWarning {
				if len(warnings) != 1 || !strings.Contains(warnings[0], DeprecatedGitHubAppKeyEncryptionKeyEnv) || !strings.Contains(warnings[0], GitHubAppKeyEncryptionKeyEnv) {
					t.Fatalf("warnings=%q, want one naming both variables", warnings)
				}
			} else if len(warnings) != 0 {
				t.Fatalf("unexpected warnings=%q", warnings)
			}
			diagnostics := strings.Join(warnings, "\n")
			if err != nil {
				diagnostics += "\n" + err.Error()
			}
			for _, value := range tt.environment {
				if trimmed := strings.TrimSpace(value); trimmed != "" && strings.Contains(diagnostics, trimmed) {
					t.Fatalf("diagnostics echo a configured value: %q", diagnostics)
				}
			}
		})
	}
}

func TestGitHubAppKeyEncryptionKeyDeprecatedWarningOncePerProcess(t *testing.T) {
	var resolver gitHubAppKeyEncryptionKeyResolver
	encoded := base64.StdEncoding.EncodeToString(make([]byte, 32))
	var warnings []string
	warnf := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	getenv := func(name string) string {
		if name == DeprecatedGitHubAppKeyEncryptionKeyEnv {
			return encoded
		}
		return ""
	}
	for range 3 {
		if _, err := resolver.resolve(getenv, warnf); err != nil {
			t.Fatal(err)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings=%q, want exactly one", warnings)
	}
}

func TestGitHubAppKeyEncryptionKeyStaysOutOfConfig(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
	t.Setenv(GitHubAppKeyEncryptionKeyEnv, encoded)
	t.Setenv(DeprecatedGitHubAppKeyEncryptionKeyEnv, encoded)
	key, err := GitHubAppKeyEncryptionKeyFromEnvironment(os.Getenv, nil)
	if err != nil || len(key) != 32 {
		t.Fatalf("key length=%d err=%v", len(key), err)
	}
	jsonConfig, err := json.Marshal(Config{})
	if err != nil {
		t.Fatal(err)
	}
	yamlConfig, err := yaml.Marshal(Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{encoded, GitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv} {
		if bytes.Contains(jsonConfig, []byte(needle)) || bytes.Contains(yamlConfig, []byte(needle)) {
			t.Fatalf("process-only App key configuration entered persisted configuration: %s", needle)
		}
	}
}

func TestLLMEnvironmentResolverPrecedenceFallbackAndWarnOnce(t *testing.T) {
	tests := []struct {
		name        string
		environment map[string]string
		want        LLMEnvironment
		wantWarning []string
	}{
		{
			name: "new names only",
			environment: map[string]string{
				LLMAPIKeyEnv:  "new-key",
				LLMBaseURLEnv: "https://new.example/v1",
			},
			want: LLMEnvironment{APIKey: "new-key", BaseURL: "https://new.example/v1"},
		},
		{
			name: "legacy fallback including empty new values",
			environment: map[string]string{
				LLMAPIKeyEnv:            " ",
				LLMBaseURLEnv:           "",
				DeprecatedLLMAPIKeyEnv:  "legacy-key",
				DeprecatedLLMBaseURLEnv: "https://legacy.example/v1",
			},
			want:        LLMEnvironment{APIKey: "legacy-key", BaseURL: "https://legacy.example/v1"},
			wantWarning: []string{DeprecatedLLMAPIKeyEnv, LLMAPIKeyEnv, DeprecatedLLMBaseURLEnv, LLMBaseURLEnv, "falling back"},
		},
		{
			name: "new values win conflicts",
			environment: map[string]string{
				LLMAPIKeyEnv:            "new-key",
				LLMBaseURLEnv:           "https://new.example/v1",
				DeprecatedLLMAPIKeyEnv:  "legacy-key",
				DeprecatedLLMBaseURLEnv: "https://legacy.example/v1",
			},
			want:        LLMEnvironment{APIKey: "new-key", BaseURL: "https://new.example/v1"},
			wantWarning: []string{DeprecatedLLMAPIKeyEnv, LLMAPIKeyEnv, DeprecatedLLMBaseURLEnv, LLMBaseURLEnv, "takes precedence"},
		},
		{
			name:        "empty base URL keeps provider default",
			environment: map[string]string{LLMAPIKeyEnv: "new-key"},
			want:        LLMEnvironment{APIKey: "new-key"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &llmEnvironmentResolver{}
			warnings := make([]string, 0, 1)
			getenv := func(name string) string { return test.environment[name] }
			warnf := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			if got := resolver.resolve(getenv, warnf); got != test.want {
				t.Fatalf("resolved=%+v, want %+v", got, test.want)
			}
			_ = resolver.resolve(getenv, warnf)
			if len(test.wantWarning) == 0 {
				if len(warnings) != 0 {
					t.Fatalf("warnings=%q, want none", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("warnings=%q, want exactly one", warnings)
			}
			for _, text := range test.wantWarning {
				if !strings.Contains(warnings[0], text) {
					t.Fatalf("warning=%q, want %q", warnings[0], text)
				}
			}
		})
	}
}

func TestWorkspaceDocumentEmitsEmptyCollectionsAsArrays(t *testing.T) {
	cfg := validConfig()
	cfg.Repos = nil
	cfg.Monitor.Repositories = nil
	document := cfg.WorkspaceDocument()
	if document.Repos == nil || document.Monitor.Repositories == nil {
		t.Fatalf("workspace document contains nil collections: %+v", document)
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"harnesses"`) || !strings.Contains(string(data), `"repos":[]`) || !strings.Contains(string(data), `"repositories":[]`) {
		t.Fatalf("workspace document JSON contains nullable collections: %s", data)
	}
}

func TestWorktreeRootIsNormalizedAndRemainsClientLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	example := exampleWithoutWorktreeLocation(t)

	writeAndLoad := func(t *testing.T, suffix string) (*Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		if err := os.WriteFile(path, append(append([]byte(nil), example...), []byte(suffix)...), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadDeploymentForTest(path)
	}

	unconfigured, err := writeAndLoad(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := unconfigured.ConfiguredWorktreeLocation(); ok || unconfigured.WorktreeRoot != "" {
		t.Fatalf("omitted location loaded as %+v (root %q), want unconfigured", location, unconfigured.WorktreeRoot)
	}

	configured, err := writeAndLoad(t, "\nworktree_root: ~/task-worktrees\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "task-worktrees"); configured.WorktreeRoot != want {
		t.Fatalf("configured worktree root = %q, want %q", configured.WorktreeRoot, want)
	}
	if location, ok := configured.ConfiguredWorktreeLocation(); !ok || location != (WorktreeLocation{Mode: WorktreeLocationMachine, Root: filepath.Join(home, "task-worktrees")}) {
		t.Fatalf("legacy worktree_root location = %+v, %v", location, ok)
	}
	workspaceJSON, err := json.Marshal(configured.WorkspaceDocument())
	if err != nil {
		t.Fatal(err)
	}
	policyYAML, err := MarshalPolicyDocument(configured)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(workspaceJSON, []byte("worktree_root")) || bytes.Contains(policyYAML, []byte("worktree_root")) {
		t.Fatalf("client-local worktree root crossed workspace projection: json=%s yaml=%s", workspaceJSON, policyYAML)
	}

	if _, err := writeAndLoad(t, "\nworktree_root: relative/worktrees\n"); err == nil || !strings.Contains(err.Error(), "worktree_root must be absolute") {
		t.Fatalf("relative worktree root error = %v", err)
	}
}

func TestFirstOperatorIdentityEnvironmentIsProcessOnly(t *testing.T) {
	t.Setenv(OrganizationNameEnv, "Example Organization")
	t.Setenv(FirstOperatorEmailEnv, " OWNER@EXAMPLE.TEST ")
	t.Setenv(FirstOperatorDisplayNameEnv, " Example Owner ")
	identity := FirstOperatorIdentityFromEnvironment()
	if identity.OrganizationName != "Example Organization" || identity.Email != "owner@example.test" || identity.DisplayName != "Example Owner" {
		t.Fatalf("identity=%+v", identity)
	}
	document, err := MarshalWorkspaceDocument(&Config{Workspace: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, secretOrIdentity := range []string{identity.OrganizationName, identity.Email, identity.DisplayName} {
		if strings.Contains(string(document), secretOrIdentity) {
			t.Fatalf("workspace document contains process-only identity value %q", secretOrIdentity)
		}
	}
}

func TestResolveControlPlaneModelEnvironmentPrecedence(t *testing.T) {
	t.Setenv(ControlPlaneModelEnv, " general ")
	t.Setenv(TriageModelEnv, " triage ")
	t.Setenv(PlanningModelEnv, " planning ")

	for _, test := range []struct {
		stage, want string
	}{
		{stage: "triage", want: "triage"},
		{stage: "planning", want: "planning"},
		{stage: "review", want: "general"},
	} {
		if got := ResolveControlPlaneModel(test.stage, "stored"); got != test.want {
			t.Fatalf("stage %s resolved model %q, want %q", test.stage, got, test.want)
		}
	}

	t.Setenv(TriageModelEnv, " \t")
	if got := ResolveControlPlaneModel("triage", "stored"); got != "general" {
		t.Fatalf("empty stage override resolved model %q, want general", got)
	}
	t.Setenv(ControlPlaneModelEnv, "")
	if got := ResolveControlPlaneModel("triage", "stored"); got != "stored" {
		t.Fatalf("empty overrides resolved model %q, want stored", got)
	}
}

func TestControlPlaneModelOverridesDoNotMutateWorkspaceConfig(t *testing.T) {
	cfg := validConfig()
	normalized, err := normalizeDeployment(cfg, "environment override")
	if err != nil {
		t.Fatal(err)
	}
	stored := normalized.Routing.Triage.Model
	t.Setenv(ControlPlaneModelEnv, "deployment-model")
	if got := ResolveControlPlaneModel("triage", stored); got != "deployment-model" {
		t.Fatalf("resolved model=%q", got)
	}
	if got := normalized.WorkspaceDocument().ExecutionSettings.ControlPlane.Triage.Model; got != stored {
		t.Fatalf("workspace document model=%q, want stored %q", got, stored)
	}
}

func TestPlanningConfigurationDefaultsValidatesAndRoundTrips(t *testing.T) {
	base := validConfig()
	normalized, err := normalizeDeployment(base, "planning defaults")
	if err != nil {
		t.Fatal(err)
	}
	planning := normalized.ExecutionSettings.ControlPlane.Planning
	if planning.Model != "gpt" || planning.ExplorationOutputTokens != DefaultPlanningExplorationOutputTokens ||
		planning.Context != (LineageContextSettings{Depth: DefaultLineageContextDepth, Nodes: DefaultLineageContextNodes, RenderableBytes: DefaultLineageContextRenderableBytes, ArtifactRefs: DefaultLineageContextArtifactRefs, AuthorityNodes: DefaultServedRequirementAuthorityNodes}) ||
		!reflect.DeepEqual(normalized.PlanningModels, []string{"gpt"}) {
		t.Fatalf("planning defaults=%+v allowlist=%v", planning, normalized.PlanningModels)
	}

	planning = PlanningSettings{Model: "planner", Effort: "high", TimeoutText: "15m", ExplorationOutputTokens: 2048,
		Context: LineageContextSettings{Depth: 4, Nodes: 48, RenderableBytes: 128 << 10, ArtifactRefs: 24, AuthorityNodes: 96}}
	allowlist := []string{"planner", "planner-alt"}
	withPlanning := func(settings PlanningSettings) *Config {
		candidate := validConfig()
		candidate.ExecutionSettings = &ContextualExecutionSettings{ControlPlane: ControlPlaneSettings{Planning: settings}}
		candidate.PlanningModels = append([]string(nil), allowlist...)
		return candidate
	}
	parsed, err := normalizeDeployment(withPlanning(planning), "planning round trip")
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.ExecutionSettings.ControlPlane.Planning; got != planning ||
		!reflect.DeepEqual(parsed.PlanningModels, allowlist) {
		t.Fatalf("planning=%+v allowlist=%v", got, parsed.PlanningModels)
	}

	for name, mutate := range map[string]func(*PlanningSettings){
		"non-positive cap": func(value *PlanningSettings) {
			value.ExplorationOutputTokens = -1
		},
		"off-allowlist default": func(value *PlanningSettings) {
			value.Model = "missing"
		},
		"non-positive context depth": func(value *PlanningSettings) {
			value.Context.Depth = -1
		},
		"non-positive context nodes": func(value *PlanningSettings) {
			value.Context.Nodes = -1
		},
		"non-positive context bytes": func(value *PlanningSettings) {
			value.Context.RenderableBytes = -1
		},
		"unsafe authority nodes": func(value *PlanningSettings) {
			value.Context.AuthorityNodes = MinServedRequirementAuthorityNodes - 1
		},
		"non-positive artifact refs": func(value *PlanningSettings) {
			value.Context.ArtifactRefs = -1
		},
		"negative operator read depth": func(value *PlanningSettings) {
			value.Context.OperatorReadDepth = -1
		},
		"unbounded operator read depth": func(value *PlanningSettings) {
			value.Context.OperatorReadDepth = MaxLineageOperatorReadDepth + 1
		},
		"unbounded operator read nodes": func(value *PlanningSettings) {
			value.Context.OperatorReadNodes = MaxLineageOperatorReadNodes + 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := planning
			mutate(&candidate)
			if _, err := normalizeDeployment(withPlanning(candidate), name); err == nil {
				t.Fatal("accepted invalid planning configuration")
			}
		})
	}
}

func TestMonitorConfigurationIsExplicitAndRepositoryScoped(t *testing.T) {
	cfg := validConfig()
	cfg.Monitor = MonitorConfig{
		Enabled: true, Repositories: []string{cfg.Repos[0].Name},
		PollIntervalText: "30s", StartupWindowText: "12h",
	}
	normalized, err := normalizeDeployment(cfg, "/tmp/conveyor.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !normalized.Monitor.Enabled || normalized.Monitor.PollInterval != 30*time.Second ||
		normalized.Monitor.StartupWindow != 12*time.Hour || normalized.Monitor.MergeDeferralBound != 10*time.Minute {
		t.Fatalf("monitor=%+v", normalized.Monitor)
	}
	short := validConfig()
	short.Monitor = MonitorConfig{StartupWindowText: "5m"}
	shortNorm, err := normalizeDeployment(short, "/tmp/conveyor.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := 5*time.Minute - time.Minute - 5*time.Second; shortNorm.Monitor.MergeDeferralBound != want {
		t.Fatalf("derived bound=%s want %s", shortNorm.Monitor.MergeDeferralBound, want)
	}
	equal := validConfig()
	equal.Monitor = MonitorConfig{StartupWindowText: "5m", MergeDeferralBoundText: "3m55s"}
	equalNorm, err := normalizeDeployment(equal, "/tmp/conveyor.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if equalNorm.Monitor.MergeDeferralBound != 3*time.Minute+55*time.Second {
		t.Fatalf("explicit derived bound=%s", equalNorm.Monitor.MergeDeferralBound)
	}

	disabled := validConfig()
	disabled.Monitor = MonitorConfig{PollIntervalText: "1m", StartupWindowText: "1m"}
	disabledNorm, err := normalizeDeployment(disabled, "/tmp/conveyor.yaml")
	if err != nil || disabledNorm.Monitor.MergeDeferralBound != 0 {
		t.Fatalf("deferral should disable: %+v err=%v", disabledNorm.Monitor, err)
	}
	for _, mutate := range []func(*Config){
		func(value *Config) { value.Monitor.Repositories = []string{"unknown"} },
		func(value *Config) { value.Monitor.Repositories = nil },
		func(value *Config) { value.Monitor.PollIntervalText = "0s" },
		func(value *Config) { value.Monitor.MergeDeferralBoundText = "0s" },
		func(value *Config) { value.Monitor.MergeDeferralBoundText = "24h" },
		func(value *Config) {
			value.Monitor.StartupWindowText = "10m"
			value.Monitor.MergeDeferralBoundText = "10m"
		},
		func(value *Config) {
			value.Monitor.PollIntervalText = "10m"
			value.Monitor.StartupWindowText = "15m"
			value.Monitor.MergeDeferralBoundText = "10m"
		},
	} {
		candidate := validConfig()
		candidate.Monitor = MonitorConfig{Enabled: true, Repositories: []string{candidate.Repos[0].Name}, PollIntervalText: "1m", StartupWindowText: "24h"}
		mutate(candidate)
		if _, err := normalizeDeployment(candidate, "/tmp/conveyor.yaml"); err == nil {
			t.Fatalf("accepted invalid monitor config %+v", candidate.Monitor)
		}
	}
}

// captureRetiredExecutionKeyWarnings replaces the process-scoped warning seam
// for one test and returns the recorded warnings.
func captureRetiredExecutionKeyWarnings(t *testing.T) *[]string {
	t.Helper()
	previousOnce, previousLogf := retiredExecutionKeyWarning, retiredExecutionKeyLogf
	warnings := []string{}
	retiredExecutionKeyWarning = &sync.Once{}
	retiredExecutionKeyLogf = func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { retiredExecutionKeyWarning, retiredExecutionKeyLogf = previousOnce, previousLogf })
	return &warnings
}

// withExecutionKey adds one scalar key to the document's execution block,
// creating the block when it is absent.
func withExecutionKey(t *testing.T, data []byte, key, value string) []byte {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	document := root.Content[0]
	execution := mappingValue(document, "execution")
	if execution == nil || execution.Kind != yaml.MappingNode {
		execution = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		removeDirectMappingKey(document, "execution")
		document.Content = append(document.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "execution"}, execution)
	}
	execution.Content = append(execution.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Value: value})
	out, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The retired evidence toggle loads ignored on the deployment, workspace, and
// stored-workspace paths, warns once per process, is never re-emitted, and
// sets no stored-row rewrite flag (req-review-gates-evidence AC-8.3; DEC-53).
func TestRetiredVerificationEvidenceKeyLoadsIgnoredAndWarnsOnce(t *testing.T) {
	warnings := captureRetiredExecutionKeyWarnings(t)
	t.Setenv("HOME", t.TempDir())
	example, err := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := loadDeploymentForTest("../../conveyor.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"true", "false"} {
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		if err = os.WriteFile(path, withExecutionKey(t, example, RetiredEvidenceToggleKey, value), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, loadErr := loadDeploymentForTest(path)
		if loadErr != nil {
			t.Fatalf("deployment file with retired key %s: %v", value, loadErr)
		}
		if loaded.Execution != baseline.Execution {
			t.Fatalf("deployment execution=%+v, want %+v", loaded.Execution, baseline.Execution)
		}
	}

	deployment, err := normalizeDeployment(validConfig(), "retired key deployment")
	if err != nil {
		t.Fatal(err)
	}
	full, err := MarshalWorkspaceDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range []struct {
		name string
		data []byte
	}{{"workspace", full}, {"policy", policy}} {
		want, parseErr := ParseWorkspaceDocument(document.data, deployment, "retired key baseline")
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		_, wantLegacy, parseErr := ParseStoredWorkspaceDocument(document.data, deployment, "retired key baseline")
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		for _, value := range []string{"true", "false"} {
			legacyData := withExecutionKey(t, document.data, RetiredEvidenceToggleKey, value)
			parsed, parseErr := ParseWorkspaceDocument(legacyData, deployment, "retired key workspace")
			if parseErr != nil {
				t.Fatalf("%s document with retired key %s: %v", document.name, value, parseErr)
			}
			if parsed.Execution != want.Execution {
				t.Fatalf("%s execution=%+v, want %+v", document.name, parsed.Execution, want.Execution)
			}
			stored, legacy, parseErr := ParseStoredWorkspaceDocument(legacyData, deployment, "retired key stored")
			if parseErr != nil {
				t.Fatalf("stored %s document with retired key %s: %v", document.name, value, parseErr)
			}
			if legacy != wantLegacy || stored.Execution != want.Execution {
				t.Fatalf("stored %s legacy=%t (want %t) execution=%+v", document.name, legacy, wantLegacy, stored.Execution)
			}
			var decoded WorkspaceDocument
			if decodeErr := decodeKnown(legacyData, &decoded); decodeErr != nil {
				t.Fatalf("strict stored-row decode of %s document: %v", document.name, decodeErr)
			}
			for _, written := range [][]byte{mustMarshalWorkspaceDocument(t, parsed), mustMarshalPolicyDocument(t, stored), mustJSON(t, parsed.WorkspaceDocument()), mustJSON(t, decoded)} {
				if bytes.Contains(written, []byte(RetiredEvidenceToggleKey)) {
					t.Fatalf("configuration write re-emitted the retired key: %s", written)
				}
			}
		}
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "execution."+RetiredEvidenceToggleKey) || !strings.Contains((*warnings)[0], "DEC-53") {
		t.Fatalf("retired key warnings=%q, want exactly one naming the key and DEC-53", *warnings)
	}
}

func mustMarshalWorkspaceDocument(t *testing.T, cfg *Config) []byte {
	t.Helper()
	data, err := MarshalWorkspaceDocument(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustMarshalPolicyDocument(t *testing.T, cfg *Config) []byte {
	t.Helper()
	data, err := MarshalPolicyDocument(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Dropping the retired key does not relax strict decoding: an unrelated
// unknown execution key still fails with its own line on every load path, and
// documents without the key never warn.
func TestExecutionBlockStillRejectsUnrelatedUnknownKeys(t *testing.T) {
	warnings := captureRetiredExecutionKeyWarnings(t)
	t.Setenv("HOME", t.TempDir())
	deployment, err := normalizeDeployment(validConfig(), "unknown key deployment")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{
		withExecutionKey(t, policy, "require_review_evidence", "true"),
		withExecutionKey(t, withExecutionKey(t, policy, RetiredEvidenceToggleKey, "true"), "require_review_evidence", "true"),
	} {
		if _, err = ParseWorkspaceDocument(data, deployment, "unknown key"); err == nil || !strings.Contains(err.Error(), "field require_review_evidence not found in type config.ExecutionPolicy") || !strings.Contains(err.Error(), "line ") {
			t.Fatalf("workspace unknown execution key error=%v", err)
		}
		if _, _, err = ParseStoredWorkspaceDocument(data, deployment, "unknown key"); err == nil || !strings.Contains(err.Error(), "field require_review_evidence not found") {
			t.Fatalf("stored unknown execution key error=%v", err)
		}
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		example, readErr := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err = os.WriteFile(path, withExecutionKey(t, example, "require_review_evidence", "true"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err = loadDeploymentForTest(path); err == nil || !strings.Contains(err.Error(), "field require_review_evidence not found") {
			t.Fatalf("deployment unknown execution key error=%v", err)
		}
	}
	if _, err = ParseWorkspaceDocument(policy, deployment, "no retired key"); err != nil {
		t.Fatal(err)
	}
	type aliased struct {
		Shared    map[string]any  `yaml:"shared"`
		Execution ExecutionPolicy `yaml:"execution"`
	}
	for _, document := range []string{
		"shared: &policy {spec_approval: true, require_review_evidence: true}\nexecution: *policy\n",
		"shared: &policy {spec_approval: true, " + RetiredEvidenceToggleKey + ": true}\nexecution: *policy\n",
	} {
		var decoded aliased
		err = decodeKnown([]byte(document), &decoded)
		if strings.Contains(document, "require_review_evidence") {
			if err == nil || !strings.Contains(err.Error(), "field require_review_evidence not found") {
				t.Fatalf("aliased unknown execution key error=%v", err)
			}
		} else if err != nil || decoded.Execution.SpecApproval == nil || !*decoded.Execution.SpecApproval {
			t.Fatalf("aliased retired key decode=%+v err=%v", decoded.Execution, err)
		}
	}
	var invalid WorkspaceDocument
	if err = decodeKnown(withExecutionKey(t, policy, "verify_concurrency", "many"), &invalid); err == nil || !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Fatalf("invalid execution value error=%v", err)
	}
	if len(*warnings) != 1 {
		t.Fatalf("warnings=%q, want one process-scoped warning", *warnings)
	}
}

// withExecutionBlock replaces the document's execution value with one parsed
// YAML node, so merge keys, anchors, and aliases inside it survive encoding.
func withExecutionBlock(t *testing.T, data []byte, block string) []byte {
	t.Helper()
	var root, value yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(block), &value); err != nil {
		t.Fatal(err)
	}
	document := root.Content[0]
	removeDirectMappingKey(document, "execution")
	document.Content = append(document.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "execution"}, value.Content[0])
	out, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// executionBlockLoaders loads an execution block through each path that
// decodes it: the deployment file, the workspace document, the stored
// workspace document, and the strict stored-row decoder the stores use.
func executionBlockLoaders(t *testing.T, example []byte, deployment *Config, policy []byte) map[string]func(block string) (ExecutionPolicy, error) {
	t.Helper()
	return map[string]func(block string) (ExecutionPolicy, error){
		"deployment": func(block string) (ExecutionPolicy, error) {
			path := filepath.Join(t.TempDir(), "conveyor.yaml")
			if err := os.WriteFile(path, withExecutionBlock(t, example, block), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadDeploymentForTest(path)
			if err != nil {
				return ExecutionPolicy{}, err
			}
			return cfg.Execution, nil
		},
		"workspace": func(block string) (ExecutionPolicy, error) {
			cfg, err := ParseWorkspaceDocument(withExecutionBlock(t, policy, block), deployment, "merge key workspace")
			if err != nil {
				return ExecutionPolicy{}, err
			}
			return cfg.Execution, nil
		},
		"stored workspace": func(block string) (ExecutionPolicy, error) {
			cfg, _, err := ParseStoredWorkspaceDocument(withExecutionBlock(t, policy, block), deployment, "merge key stored")
			if err != nil {
				return ExecutionPolicy{}, err
			}
			return cfg.Execution, nil
		},
		"strict stored row": func(block string) (ExecutionPolicy, error) {
			var document WorkspaceDocument
			if err := decodeKnown(withExecutionBlock(t, policy, block), &document); err != nil {
				return document.Execution, err
			}
			err := NormalizeDefaultPlanState(&document.Execution)
			return document.Execution, err
		},
	}
}

// YAML merge keys inside the execution block keep yaml.v3 semantics on every
// load path: explicit keys win, earlier sequence entries win, merged fields
// are checked strictly, and a merged retired key is ignored with the same
// single warning as a direct one (DEC-53).
func TestExecutionBlockMergeKeysKeepYAMLSemantics(t *testing.T) {
	warnings := captureRetiredExecutionKeyWarnings(t)
	t.Setenv("HOME", t.TempDir())
	example, err := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := normalizeDeployment(validConfig(), "merge key deployment")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		spec, merge     bool
		implement, view int
	}
	loaders := executionBlockLoaders(t, example, deployment, policy)
	accepted := []struct {
		name, block string
		want        outcome
	}{
		{"inline merge", "{<<: {spec_approval: true, merge_approval: false}, implement_concurrency: 3, review_concurrency: 2}", outcome{true, false, 3, 2}},
		{"anchored merge list, earlier entry wins", "{<<: [&a {spec_approval: true, merge_approval: false, review_concurrency: 4}, &b {spec_approval: false, merge_approval: true, implement_concurrency: 2}]}", outcome{true, false, 2, 4}},
		{"explicit key overrides merge", "{<<: {spec_approval: true, merge_approval: true, implement_concurrency: 2, review_concurrency: 2}, merge_approval: false}", outcome{true, false, 2, 2}},
		{"nested merge", "{<<: {<<: {spec_approval: true, review_concurrency: 3}, merge_approval: true, implement_concurrency: 2}}", outcome{true, true, 2, 3}},
		{"retired true through merge", "{<<: {spec_approval: true, require_verification_evidence: true, implement_concurrency: 2, review_concurrency: 2}, merge_approval: false}", outcome{true, false, 2, 2}},
		{"retired false through merge list", "{<<: [{merge_approval: true, implement_concurrency: 2, review_concurrency: 2}, {require_verification_evidence: false, spec_approval: false}]}", outcome{false, true, 2, 2}},
	}
	for loaderName, load := range loaders {
		for _, tc := range accepted {
			got, loadErr := load(tc.block)
			if loadErr != nil {
				t.Fatalf("%s %s: %v", loaderName, tc.name, loadErr)
			}
			if (got.DefaultPlanState == "needed") != tc.want.spec || got.MergeApproval != tc.want.merge || got.ImplementConcurrency != tc.want.implement || got.ReviewConcurrency != tc.want.view {
				t.Fatalf("%s %s execution=%+v, want %+v", loaderName, tc.name, got, tc.want)
			}
		}
		for _, block := range []string{
			"{<<: {spec_approval: true, require_review_evidence: true}}",
			"{<<: [{spec_approval: true}, {require_review_evidence: true}]}",
			"{<<: {<<: {require_review_evidence: true}}, merge_approval: true}",
			"{<<: {spec_approval: true, require_verification_evidence: true, require_review_evidence: true}}",
		} {
			if _, loadErr := load(block); loadErr == nil || !strings.Contains(loadErr.Error(), "field require_review_evidence not found in type config.ExecutionPolicy") || !strings.Contains(loadErr.Error(), "line ") {
				t.Fatalf("%s accepted an unknown merged field in %s: %v", loaderName, block, loadErr)
			}
		}
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "DEC-53") {
		t.Fatalf("merged retired key warnings=%q, want exactly one", *warnings)
	}
}

// A recursive merge alias fails with yaml.v3's "contains itself" error and
// the alias line on every load path, and alias fan-out fails with its
// excessive-aliasing error. Neither overflows the stack nor expands without
// bound; a deep or shared acyclic merge still loads.
func TestExecutionBlockRecursiveMergesFailCleanly(t *testing.T) {
	captureRetiredExecutionKeyWarnings(t)
	t.Setenv("HOME", t.TempDir())
	// Keep an accidental unbounded recursion a quick test failure instead of
	// a gigabyte-sized stack overflow.
	previousMaxStack := debug.SetMaxStack(64 << 20)
	t.Cleanup(func() { debug.SetMaxStack(previousMaxStack) })
	example, err := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := normalizeDeployment(validConfig(), "recursive merge deployment")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	var deep, fanOut strings.Builder
	deep.WriteString("{review_concurrency: 2, <<: ")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&deep, "&d%d {<<: ", i)
	}
	deep.WriteString("{spec_approval: true, merge_approval: true, implement_concurrency: 2}")
	deep.WriteString(strings.Repeat("}", 201))
	fanOut.WriteString("{<<: [&f0 {spec_approval: true}")
	for level := 1; level <= 8; level++ {
		fmt.Fprintf(&fanOut, ", &f%d {<<: [%s]}", level, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*f%d, ", level-1), 10), ", "))
	}
	fanOut.WriteString("]}")
	cycles := map[string]string{
		"direct self-reference":       "&e {<<: *e, spec_approval: true}",
		"indirect cycle a->b->a":      "&a {<<: &b {merge_approval: true, <<: *a}, spec_approval: true}",
		"cycle through a merge list":  "&e {<<: [{merge_approval: true}, *e], spec_approval: true}",
		"indirect cycle through list": "&a {<<: [&b {<<: [{review_concurrency: 2}, *a]}], spec_approval: true}",
	}
	for loaderName, load := range executionBlockLoaders(t, example, deployment, policy) {
		for name, block := range cycles {
			done := make(chan error, 1)
			go func() {
				_, loadErr := load(block)
				done <- loadErr
			}()
			select {
			case loadErr := <-done:
				// The deployment loader resolves aliases before strict
				// decoding, so its recursive-anchor error carries no line.
				if loadErr == nil || !strings.Contains(loadErr.Error(), "value contains itself") || (loaderName != "deployment" && !strings.Contains(loadErr.Error(), "line ")) {
					t.Fatalf("%s %s error=%v, want a recursive-anchor error with a line", loaderName, name, loadErr)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s %s did not return", loaderName, name)
			}
		}
		started := time.Now()
		if _, loadErr := load(fanOut.String()); loadErr == nil || !strings.Contains(loadErr.Error(), "excessive aliasing") {
			t.Fatalf("%s alias fan-out error=%v", loaderName, loadErr)
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("%s alias fan-out took %s", loaderName, elapsed)
		}
		for name, block := range map[string]string{
			"deep acyclic chain":   deep.String(),
			"shared acyclic alias": "{<<: [&base {spec_approval: true, implement_concurrency: 2}, {<<: *base, merge_approval: true, review_concurrency: 2}]}",
		} {
			got, loadErr := load(block)
			if loadErr != nil {
				t.Fatalf("%s %s: %v", loaderName, name, loadErr)
			}
			if got.DefaultPlanState != "needed" || !got.MergeApproval || got.ImplementConcurrency != 2 || got.ReviewConcurrency != 2 {
				t.Fatalf("%s %s execution=%+v", loaderName, name, got)
			}
		}
	}
}

// Aliased merges resolve against their anchors without mutating them: a
// retired key is ignored for the execution block but stays in the shared
// anchor that another field decodes (DEC-53).
func TestExecutionBlockAliasMergesLeaveAnchorsUnchanged(t *testing.T) {
	warnings := captureRetiredExecutionKeyWarnings(t)
	type anchored struct {
		Base      map[string]any  `yaml:"base"`
		Other     map[string]any  `yaml:"other"`
		Execution ExecutionPolicy `yaml:"execution"`
		Shared    map[string]any  `yaml:"shared"`
	}
	var decoded anchored
	err := decodeKnown([]byte("base: &a {spec_approval: true, "+RetiredEvidenceToggleKey+": true}\n"+
		"other: &b {spec_approval: false, merge_approval: true, review_concurrency: 2}\n"+
		"execution: {<<: [*a, *b], review_concurrency: 5}\n"+
		"shared: *a\n"), &decoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Execution.SpecApproval == nil || !*decoded.Execution.SpecApproval || !decoded.Execution.MergeApproval || decoded.Execution.ReviewConcurrency != 5 {
		t.Fatalf("alias merge execution=%+v", decoded.Execution)
	}
	if decoded.Shared[RetiredEvidenceToggleKey] != true || decoded.Base[RetiredEvidenceToggleKey] != true {
		t.Fatalf("shared anchor was mutated: base=%v shared=%v", decoded.Base, decoded.Shared)
	}
	if err = decodeKnown([]byte("base: &a {require_review_evidence: true}\nexecution: {<<: *a}\n"), &decoded); err == nil || !strings.Contains(err.Error(), "line 1: field require_review_evidence not found in type config.ExecutionPolicy") {
		t.Fatalf("unknown field through alias merge error=%v", err)
	}
	if len(*warnings) != 1 {
		t.Fatalf("warnings=%q, want one", *warnings)
	}
}

// An execution block holding only the retired key still means the shipped
// default: both approval gates on.
func TestRetiredKeyOnlyExecutionBlockKeepsShippedGateDefaults(t *testing.T) {
	captureRetiredExecutionKeyWarnings(t)
	t.Setenv("HOME", t.TempDir())
	deployment, err := normalizeDeployment(validConfig(), "gate defaults deployment")
	if err != nil {
		t.Fatal(err)
	}
	document := deployment.WorkspaceDocument()
	document.Execution = ExecutionPolicy{}
	data, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err = yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	removeDirectMappingKey(root.Content[0], "execution")
	absent, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	for name, candidate := range map[string][]byte{
		"absent block":      absent,
		"retired key only":  withExecutionKey(t, absent, RetiredEvidenceToggleKey, "true"),
		"retired key false": withExecutionKey(t, absent, RetiredEvidenceToggleKey, "false"),
	} {
		parsed, parseErr := ParseWorkspaceDocument(candidate, deployment, name)
		if parseErr != nil {
			t.Fatalf("%s: %v", name, parseErr)
		}
		if parsed.Execution.DefaultPlanState != "needed" || !parsed.Execution.MergeApproval {
			t.Fatalf("%s suppressed shipped gate defaults: %+v", name, parsed.Execution)
		}
	}
}

func TestLoadPhase47Config(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	data := `workspace: demo
pack_dir: pack
max_bounces: 2
work_order_queue_timeout: 36h
routing:
  stages:
    triage: {model: gpt-5.4, timeout: 20m, execution: in_process}
    spec: {model: gpt-5.4, timeout: 30m, execution: in_process}
    implement: {model: operator-owned, timeout: 4h, execution: mcp}
    review: {model: operator-owned, timeout: 1h, execution: mcp}
repos:
  - {name: conveyor, url: https://example.test/conveyor, base: main}
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadDeploymentForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.Stages["implement"].Execution != ExecutionMCP || cfg.Repos[0].Name != "conveyor" || cfg.WorkOrderQueueTimeout != 36*time.Hour {
		t.Fatalf("config=%+v", cfg)
	}
}

func TestLoadPreservesOmittedAndExplicitPackDirectory(t *testing.T) {
	base := `workspace: demo
routing:
  stages:
    triage: {model: gpt, timeout: 20m, execution: in_process}
    spec: {model: gpt, timeout: 30m, execution: in_process}
    implement: {model: operator, timeout: 4h, execution: mcp}
    review: {model: reviewer, timeout: 1h, execution: mcp}
repos:
  - {name: repo, url: https://example.test/repo, base: main}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "conveyor.yaml")
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadDeploymentForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PackDir != "" {
		t.Fatalf("omitted pack_dir resolved to %q, want embedded default marker", cfg.PackDir)
	}

	if err = os.WriteFile(path, []byte("pack_dir: custom-pack\n"+base), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadDeploymentForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "custom-pack")
	if cfg.PackDir != want {
		t.Fatalf("explicit pack_dir=%q, want %q", cfg.PackDir, want)
	}

	if err = os.WriteFile(path, []byte("pack_dir: \"\"\n"+base), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadDeploymentForTest(path); err == nil || !strings.Contains(err.Error(), "pack_dir override") {
		t.Fatalf("explicit empty pack_dir error=%v", err)
	}
}

func TestRepositoryNamesUseCheckoutSafeAlphabet(t *testing.T) {
	for _, name := range []string{"repo", "Repo-1.2_name", "a", "..."} {
		t.Run("accept/"+name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Repos[0].Name = name
			if _, err := normalizeDeployment(cfg, "repository name test"); err != nil {
				t.Fatalf("normalize repository name %q: %v", name, err)
			}
		})
	}

	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "dot", value: "."},
		{name: "dot-dot", value: ".."},
		{name: "slash", value: "repo/name"},
		{name: "backslash", value: `repo\name`},
		{name: "traversal", value: "../repo"},
		{name: "nul", value: "repo\x00name"},
		{name: "whitespace", value: "repo name"},
		{name: "punctuation", value: "repo@name"},
		{name: "non-ascii", value: "répo"},
	} {
		t.Run("reject/"+test.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Repos[0].Name = test.value
			if _, err := normalizeDeployment(cfg, "repository name test"); err == nil || !strings.Contains(err.Error(), "repo 0: name") {
				t.Fatalf("normalize repository name %q error = %v", test.value, err)
			}
		})
	}
}

func TestRepositoryCheckoutMustBeAbsoluteAndRoundTrips(t *testing.T) {
	cfg := validConfig()
	cfg.Repos[0].Checkout = "/opt/conveyor"
	normalized, err := normalizeDeployment(cfg, "repository checkout test")
	if err != nil {
		t.Fatal(err)
	}
	if got := normalized.WorkspaceDocument().Repos[0].Checkout; got != "/opt/conveyor" {
		t.Fatalf("checkout=%q", got)
	}
	cfg = validConfig()
	cfg.Repos[0].Checkout = "relative/repo"
	if _, err = normalizeDeployment(cfg, "repository checkout test"); err == nil || !strings.Contains(err.Error(), "checkout must be an absolute path") {
		t.Fatalf("relative checkout error=%v", err)
	}
}

func TestRepositoryNameValidationIsSharedByLoadAndWorkspaceWrites(t *testing.T) {
	cfg := validConfig()
	cfg.Repos[0].Name = "../outside"
	// The triage route is runtime-only, so a rendered file states its model
	// in the control-plane settings.
	cfg.ExecutionSettings = &ContextualExecutionSettings{ControlPlane: ControlPlaneSettings{Triage: ModelTimeoutSettings{Model: cfg.Routing.Triage.Model}}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDeploymentForTest(path); err == nil || !strings.Contains(err.Error(), "repo 0: name") {
		t.Fatalf("deployment load error = %v", err)
	}

	document := validConfig().WorkspaceDocument()
	document.Repos[0].Name = "repo/name"
	data, err = yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseWorkspaceDocument(data, validConfig(), "workspace config write"); err == nil || !strings.Contains(err.Error(), "repo 0: name") {
		t.Fatalf("workspace write error = %v", err)
	}
}

func TestWorkOrderQueueTimeoutDefaultsAndRejectsInvalidDuration(t *testing.T) {
	deployment := validConfig()
	data, err := yaml.Marshal(deployment.WorkspaceDocument())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseWorkspaceDocument(data, deployment, "test")
	if err != nil || parsed.WorkOrderQueueTimeout != DefaultWorkOrderQueueTimeout || parsed.WorkOrderQueueTimeoutText != DefaultWorkOrderQueueTimeoutText {
		t.Fatalf("parsed=%+v err=%v", parsed, err)
	}
	document := deployment.WorkspaceDocument()
	document.WorkOrderQueueTimeoutText = "never"
	invalid, marshalErr := yaml.Marshal(document)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if _, err = ParseWorkspaceDocument(invalid, deployment, "test"); err == nil || !strings.Contains(err.Error(), "work_order_queue_timeout") {
		t.Fatalf("invalid timeout error=%v", err)
	}
}

// auto_crate_branch reads false when the stored document omits it, emits
// false explicitly in the policy projection, and survives the policy
// document, YAML, and parse conversions when true (req-crates AC-7.5;
// DEC-164(1); component-runtime).
func TestAutoCrateBranchDefaultsFalseAndRoundTrips(t *testing.T) {
	deployment := validConfig()
	data, err := yaml.Marshal(deployment.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "auto_crate_branch") {
		t.Fatalf("false setting written to YAML:\n%s", data)
	}
	parsed, err := ParseWorkspaceDocument(data, deployment, "absent key")
	if err != nil || parsed.AutoCrateBranch {
		t.Fatalf("absent key parsed=%v err=%v", parsed != nil && parsed.AutoCrateBranch, err)
	}
	encoded, err := json.Marshal(parsed.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"auto_crate_branch":false`) {
		t.Fatalf("policy JSON omits the false setting: %s", encoded)
	}
	document := parsed.PolicyDocument()
	document.AutoCrateBranch = true
	data, err = yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := ParseWorkspaceDocument(data, deployment, "enabled")
	if err != nil || !enabled.AutoCrateBranch || !enabled.PolicyDocument().AutoCrateBranch {
		t.Fatalf("enabled parse err=%v config=%v", err, enabled != nil && enabled.AutoCrateBranch)
	}
	if deployment.AutoCrateBranch {
		t.Fatal("parsing changed the deployment configuration")
	}
	encoded, err = json.Marshal(enabled.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"auto_crate_branch":true`) {
		t.Fatalf("policy JSON omits the true setting: %s", encoded)
	}
	var decoded WorkspaceDocument
	if err := json.Unmarshal(encoded, &decoded); err != nil || !decoded.AutoCrateBranch {
		t.Fatalf("JSON decode err=%v value=%v", err, decoded.AutoCrateBranch)
	}
	if _, err := ParseWorkspaceDocument([]byte("auto_crate_branch: sometimes\n"), deployment, "malformed"); err == nil {
		t.Fatal("non-boolean auto_crate_branch parsed")
	}
}

func TestWorkspaceParsingDoesNotMutateDeploymentConfig(t *testing.T) {
	seed, err := normalizeDeployment(validConfig(), "deployment seed")
	if err != nil {
		t.Fatal(err)
	}
	policyData, err := MarshalPolicyDocument(seed)
	if err != nil {
		t.Fatal(err)
	}
	fullData, err := MarshalWorkspaceDocument(seed)
	if err != nil {
		t.Fatal(err)
	}

	parsers := []struct {
		name  string
		parse func([]byte, *Config) (*Config, error)
	}{
		{name: "ParseWorkspaceDocument", parse: func(data []byte, deployment *Config) (*Config, error) {
			return ParseWorkspaceDocument(data, deployment, "deployment isolation")
		}},
		{name: "ParseStoredWorkspaceDocument", parse: func(data []byte, deployment *Config) (*Config, error) {
			parsed, _, err := ParseStoredWorkspaceDocument(data, deployment, "stored deployment isolation")
			return parsed, err
		}},
	}
	documents := []struct {
		name string
		data []byte
	}{
		{name: "policy only", data: policyData},
		{name: "full workspace", data: fullData},
	}

	for _, parser := range parsers {
		for _, document := range documents {
			t.Run(parser.name+"/"+document.name, func(t *testing.T) {
				deployment, normalizeErr := normalizeDeployment(validConfig(), "shared deployment")
				if normalizeErr != nil {
					t.Fatal(normalizeErr)
				}
				enrichMutableConfigForIsolationTest(deployment)
				beforeValue := fmt.Sprintf("%#v", deployment)
				before, marshalErr := yaml.Marshal(deployment)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}

				parsed, parseErr := parser.parse(document.data, deployment)
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				after, marshalErr := yaml.Marshal(deployment)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				afterValue := fmt.Sprintf("%#v", deployment)
				if afterValue != beforeValue || !bytes.Equal(after, before) {
					t.Fatalf("deployment config changed during parsing\nbefore:\n%s\nafter:\n%s", before, after)
				}
				if parsed.Workspace != "demo" || parsed.Routing.Stages["implement"].TimeoutText != "4h" || parsed.Repos[0].Name != "repo" {
					t.Fatalf("effective config changed: %+v", parsed)
				}
			})
		}
	}
}

func TestParsePolicyDocumentConcurrentlyAgainstSharedDeployment(t *testing.T) {
	deployment, err := normalizeDeployment(validConfig(), "shared deployment")
	if err != nil {
		t.Fatal(err)
	}
	data, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}

	const goroutines = 32
	const parsesPerGoroutine = 50
	errs := make(chan error, goroutines)
	var wait sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for parse := 0; parse < parsesPerGoroutine; parse++ {
				parsed, parseErr := ParseWorkspaceDocument(data, deployment, "concurrent policy parse")
				if parseErr != nil {
					errs <- parseErr
					return
				}
				if parsed.Routing.Stages["implement"].TimeoutText != "4h" {
					errs <- fmt.Errorf("implement timeout = %q", parsed.Routing.Stages["implement"].TimeoutText)
					return
				}
			}
		}()
	}
	wait.Wait()
	close(errs)
	for parseErr := range errs {
		t.Fatal(parseErr)
	}
}

func enrichMutableConfigForIsolationTest(config *Config) {
	settings := *config.ExecutionSettings
	config.ExecutionSettings = &settings
	config.Review.Seats = []ReviewSeat{{}}
	config.Repos[0].LegacySecretRefs = []string{"legacy-secret"}
	config.Repos[0].LegacyToolPolicy = map[string]any{"nested": map[string]any{"allow": []any{"read", map[string]any{"path": "internal/config"}}}}
	config.Monitor.Repositories = []string{"repo"}
	config.PlanningModels = []string{"planner"}
}

func TestLoadRejectsRemovedBudgetConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	data := `workspace: demo
pack_dir: pack
routing:
  stages:
    triage: {model: gpt, timeout: 20m, execution: in_process}
    spec: {model: gpt, timeout: 30m, execution: in_process}
    implement: {model: operator, budget_usd: 10, timeout: 4h, execution: mcp}
    review: {model: operator, timeout: 1h, execution: mcp}
repos:
  - {name: repo, url: https://example.test/repo, base: main}
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := loadDeploymentForTest(path)
	if err == nil || !strings.Contains(err.Error(), "field budget_usd not found") {
		t.Fatalf("error=%v", err)
	}
}

func TestParseStoredWorkspaceDocumentRemovesLegacyBudget(t *testing.T) {
	data := `workspace: demo
max_bounces: 2
routing:
  stages:
    triage: {model: gpt, timeout: 20m, execution: in_process}
    spec: {model: gpt, timeout: 30m, execution: in_process}
    implement: {model: operator, budget_usd: 10, timeout: 4h, execution: mcp}
    review: {model: operator, timeout: 1h, execution: mcp}
repos:
  - {name: repo, url: https://example.test/repo, base: main}
`
	cfg, legacy, err := ParseStoredWorkspaceDocument([]byte(data), validConfig(), "stored")
	if err != nil || !legacy {
		t.Fatalf("legacy=%t err=%v", legacy, err)
	}
	canonical, err := MarshalWorkspaceDocument(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(canonical), "budget") {
		t.Fatalf("canonical config retained budget: %s", canonical)
	}
}

func TestLoadRejectsRetiredConfigSurface(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := os.WriteFile(path, []byte("workspace: demo\ncredentials: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := loadDeploymentForTest(path)
	if err == nil || !strings.Contains(err.Error(), "field credentials not found") {
		t.Fatalf("error=%v", err)
	}
}

func validConfig() *Config {
	return &Config{Workspace: "demo", PackDir: ".", MaxBounces: 2, Database: Database{Backend: "memory"}, Routing: Routing{Triage: TriageRoute{Model: "gpt", TimeoutText: "20m"}, Stages: map[string]StageRoute{"spec": {TimeoutText: "30m", Execution: ExecutionInProcess}, "implement": {TimeoutText: "4h", Execution: ExecutionMCP}, "review": {TimeoutText: "1h", Execution: ExecutionMCP}}}, Repos: []Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}
}

func TestPlanningSnapshotSizeCap(t *testing.T) {
	example, err := os.ReadFile("../../conveyor.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		suffix  string
		want    int64
		invalid bool
	}{
		{"", 512 << 20, false}, {"\nplanning_snapshot_max_bytes: 1024\n", 1024, false}, {"\nplanning_snapshot_max_bytes: -1\n", 0, true},
	} {
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err = os.WriteFile(file, append(append([]byte{}, example...), []byte(test.suffix)...), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadDeploymentForTest(file)
		if test.invalid {
			if err == nil || !strings.Contains(err.Error(), "planning_snapshot_max_bytes") {
				t.Fatalf("err=%v", err)
			}
			continue
		}
		if err != nil || cfg.PlanningSnapshotMaxBytes != test.want {
			t.Fatalf("cfg=%+v err=%v", cfg, err)
		}
	}
}

// TestLineageOperatorReadBudgetDefaultsToTheContextBudget proves the operator
// read budget falls back to the context depth and nodes and keeps links at
// nodes × 4 (component-lineage).
func TestLineageOperatorReadBudgetDefaultsToTheContextBudget(t *testing.T) {
	withContext := func(settings LineageContextSettings) *Config {
		return &Config{ExecutionSettings: &ContextualExecutionSettings{ControlPlane: ControlPlaneSettings{Planning: PlanningSettings{Context: settings}}}}
	}
	for name, test := range map[string]struct {
		cfg                 *Config
		depth, nodes, links int
	}{
		"no configuration":  {nil, DefaultLineageContextDepth, DefaultLineageContextNodes, DefaultLineageContextNodes * DefaultLineageContextLinksPerNode},
		"context budget":    {withContext(LineageContextSettings{Depth: 3, Nodes: 10}), 3, 10, 40},
		"operator override": {withContext(LineageContextSettings{Depth: 3, Nodes: 10, OperatorReadDepth: 8, OperatorReadNodes: 256}), 8, 256, 1024},
	} {
		depth, nodes, links := LineageOperatorReadBudget(test.cfg)
		if depth != test.depth || nodes != test.nodes || links != test.links {
			t.Fatalf("%s: budget=%d/%d/%d want %d/%d/%d", name, depth, nodes, links, test.depth, test.nodes, test.links)
		}
	}
}

// loadDeploymentForTest loads a deployment file without a warning sink; the
// full-document loader is retired (DEC-104(2); component-runtime).
func loadDeploymentForTest(path string) (*Config, error) {
	return LoadDeployment(path, nil)
}

// withoutExecutionBlock drops the execution block from a document, so a
// loader reads the defaults an absent block takes.
func withoutExecutionBlock(t *testing.T, data []byte) []byte {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	removeDirectMappingKey(root.Content[0], "execution")
	out, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The progress report interval defaults to 10m, accepts 0 and 1m through 60m,
// and every load path refuses any other value with an error that names the
// field and holds no value (component-runtime invariant 42;
// req-delegated-execution AC-6.2).
func TestProgressReportIntervalDefaultsRangeAndRefusals(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	example, err := os.ReadFile(filepath.Join("..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := normalizeDeployment(validConfig(), "progress interval deployment")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := MarshalPolicyDocument(deployment)
	if err != nil {
		t.Fatal(err)
	}
	loaders := executionBlockLoaders(t, example, deployment, policy)
	delete(loaders, "strict stored row")
	accepted := []struct {
		name, block, text string
		seconds           int64
	}{
		{"absent key", "{merge_approval: true}", "10m", 600},
		{"empty text", "{progress_report_interval: ''}", "10m", 600},
		{"blank text", "{progress_report_interval: '  '}", "10m", 600},
		{"zero", "{progress_report_interval: '0'}", "0", 0},
		{"zero seconds", "{progress_report_interval: 0s}", "0s", 0},
		{"lower bound", "{progress_report_interval: 1m}", "1m", 60},
		{"upper bound", "{progress_report_interval: 60m}", "60m", 3600},
		{"upper bound in hours", "{progress_report_interval: 1h}", "1h", 3600},
		{"five minutes", "{progress_report_interval: 5m}", "5m", 300},
		{"seconds inside the range", "{progress_report_interval: 90s}", "90s", 90},
	}
	refused := []struct{ name, block string }{
		{"not a duration", "{progress_report_interval: secret-interval-value}"},
		{"negative", "{progress_report_interval: -5m}"},
		{"below the lower bound", "{progress_report_interval: 30s}"},
		{"just below the lower bound", "{progress_report_interval: 59s}"},
		{"above the upper bound", "{progress_report_interval: 2h}"},
		{"just above the upper bound", "{progress_report_interval: 60m1s}"},
	}
	for loaderName, load := range loaders {
		for _, tc := range accepted {
			t.Run(loaderName+"/"+tc.name, func(t *testing.T) {
				execution, err := load(tc.block)
				if err != nil {
					t.Fatalf("load: %v", err)
				}
				if execution.ProgressReportIntervalText != tc.text || int64(execution.ProgressReportInterval/time.Second) != tc.seconds {
					t.Fatalf("interval = %q (%s), want %q (%ds)", execution.ProgressReportIntervalText, execution.ProgressReportInterval, tc.text, tc.seconds)
				}
			})
		}
		for _, tc := range refused {
			t.Run(loaderName+"/"+tc.name, func(t *testing.T) {
				_, err := load(tc.block)
				if err == nil {
					t.Fatal("value was accepted")
				}
				if !strings.Contains(err.Error(), "execution.progress_report_interval") || strings.Contains(err.Error(), "secret-interval-value") {
					t.Fatalf("refusal = %v, want the field name and no value", err)
				}
			})
		}
	}

	// A file load fails on a refused value.
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := os.WriteFile(path, withExecutionBlock(t, example, "{progress_report_interval: 2h}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDeployment(path, nil); err == nil || !strings.Contains(err.Error(), "execution.progress_report_interval") {
		t.Fatalf("file load = %v, want a refusal naming the field", err)
	}

	// No execution block reads the default on the file and document paths.
	if err := os.WriteFile(path, withoutExecutionBlock(t, example), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile, err := LoadDeployment(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	fromDocument, err := ParseWorkspaceDocument(withoutExecutionBlock(t, policy), deployment, "no execution block")
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*Config{"file": fromFile, "document": fromDocument} {
		if cfg.Execution.ProgressReportIntervalText != DefaultProgressReportIntervalText || ProgressReportIntervalSeconds(cfg) != 600 {
			t.Fatalf("%s without an execution block = %q (%ds), want 10m (600s)", name, cfg.Execution.ProgressReportIntervalText, ProgressReportIntervalSeconds(cfg))
		}
	}
}

// Every workspace read and export serves the effective interval, so a
// configuration that never set it reads 10m and an explicit 0 stays 0. The
// setting is live policy and never enters a task's frozen policy
// (req-delegated-execution AC-6.2).
func TestProgressReportIntervalProjections(t *testing.T) {
	unset := validConfig()
	if got := unset.WorkspaceDocument().Execution.ProgressReportIntervalText; got != "10m" {
		t.Fatalf("WorkspaceDocument interval = %q, want 10m", got)
	}
	if got := unset.PolicyDocument().Execution.ProgressReportIntervalText; got != "10m" {
		t.Fatalf("PolicyDocument interval = %q, want 10m", got)
	}
	exported, err := MarshalPolicyDocument(unset)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "progress_report_interval: 10m") {
		t.Fatalf("exported policy lacks the default interval:\n%s", exported)
	}
	served, err := json.Marshal(unset.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(served), `"progress_report_interval":"10m"`) {
		t.Fatalf("served policy lacks the default interval: %s", served)
	}
	if got := ProgressReportIntervalSeconds(unset); got != 600 {
		t.Fatalf("seconds for an unset interval = %d, want 600", got)
	}
	if got := ProgressReportIntervalSeconds(nil); got != 600 {
		t.Fatalf("seconds for no configuration = %d, want 600", got)
	}

	off := validConfig()
	off.Execution.ProgressReportIntervalText = "0"
	if got := off.PolicyDocument().Execution.ProgressReportIntervalText; got != "0" {
		t.Fatalf("PolicyDocument interval = %q, want 0", got)
	}
	if got := ProgressReportIntervalSeconds(off); got != 0 {
		t.Fatalf("seconds for a zero interval = %d, want 0", got)
	}
	set := validConfig()
	set.Execution.ProgressReportIntervalText = "5m"
	if got := ProgressReportIntervalSeconds(set); got != 300 {
		t.Fatalf("seconds for 5m = %d, want 300", got)
	}

	frozen, err := json.Marshal(set.FreezePolicy())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(frozen), "progress_report") {
		t.Fatalf("frozen policy carries the progress report interval: %s", frozen)
	}
}

// A repository without a base branch uses main, whichever way its settings are
// read, and a stated base stays as it was written.
func TestWorkspaceRepositoryWithoutBaseUsesMain(t *testing.T) {
	deployment, err := normalizeDeployment(validConfig(), "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, base, want string }{
		{"no key", "", "main"},
		{"empty", "    base: \"\"\n", "main"},
		{"null", "    base: null\n", "main"},
		{"spaces", "    base: \"  \"\n", "main"},
		{"tab", "    base: \"\\t\"\n", "main"},
		{"stated", "    base: develop\n", "develop"},
	} {
		// The repository under test is the second one, so a fix that reaches
		// only the first one, or a loop copy, does not pass.
		row := []byte("workspace: " + deployment.Workspace + "\nrepos:\n  - name: first\n    url: https://example.test/first\n    base: trunk\n  - name: second\n    url: https://example.test/second\n" + tc.base)
		saved, err := ParseWorkspaceDocument(row, deployment, "saved settings")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		stored, _, err := ParseStoredWorkspaceDocument(row, deployment, "stored row")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		running, err := ParseRuntimeWorkspaceDocument(row, deployment, "stored row")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for path, cfg := range map[string]*Config{"saved": saved, "stored": stored, "running": running} {
			if len(cfg.Repos) != 2 || cfg.Repos[0].Base != "trunk" || cfg.Repos[1].Base != tc.want {
				t.Fatalf("%s, %s: repositories %+v, want the bases trunk and %s", tc.name, path, cfg.Repos, tc.want)
			}
		}
		// A start compares the stored text with this text, so reading and
		// writing it again must not change it.
		text, err := MarshalPolicyDocument(saved)
		if err != nil {
			t.Fatal(err)
		}
		again, _, err := ParseStoredWorkspaceDocument(text, deployment, "stored row")
		if err != nil {
			t.Fatal(err)
		}
		if rewritten, err := MarshalPolicyDocument(again); err != nil || string(rewritten) != string(text) {
			t.Fatalf("%s: the saved text changed when it was read and written again: %v\n%s\n%s", tc.name, err, text, rewritten)
		}
	}
}
