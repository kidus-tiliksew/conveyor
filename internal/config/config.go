// Package config loads Conveyor's immutable deployment settings and the
// mutable workspace document. Phase 4.7 deliberately keeps execution
// credentials out of both documents: conveyord uses CONVEYOR_LLM_API_KEY and
// MCP clients bring their own agent credentials (component-runtime;
// DEC-3).
package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"gopkg.in/yaml.v3"
)

// InstallTask is a read-only repository onboarding projection.
type InstallTask struct {
	ID    string `json:"id" yaml:"-"`
	State string `json:"state" yaml:"-"`
}

type Repo struct {
	// InstallConveyor is a write-time opt-in on a registration write. It is
	// never persisted or emitted on a read; legacy stored values still decode
	// (req-repository-onboarding AC-3.1; component-http-api invariant 31).
	InstallConveyor *bool        `yaml:"install_conveyor,omitempty" json:"install_conveyor,omitempty"`
	InstallTask     *InstallTask `yaml:"-" json:"install_task,omitempty"`
	Name            string       `yaml:"name" json:"name"`
	URL             string       `yaml:"url" json:"url"`
	GitHub          string       `yaml:"github,omitempty" json:"github"`
	Base            string       `yaml:"base" json:"base"`
	Checkout        string       `yaml:"checkout,omitempty" json:"checkout,omitempty"`
	// TrustedAuthors lists the user IDs of the people trusted to author a
	// change in this repository. It is read live, never frozen into a task:
	// an edit applies the next time a task's approvals are evaluated. An
	// empty list trusts every person who holds operate_gates
	// (req-risk-based-review REQ-9, AC-9.1, AC-9.3; component-risk-review,
	// Public surfaces, invariant 19).
	TrustedAuthors []string `yaml:"trusted_authors,omitempty" json:"trusted_authors,omitempty"`

	// Accepted only while canonicalizing pre-4.7 stored rows. These fields
	// are cleared by normalize and never cross the workspace API boundary.
	LegacyImage      string         `yaml:"image,omitempty" json:"-"`
	LegacySecretRefs []string       `yaml:"secret_refs,omitempty" json:"-"`
	LegacyToolPolicy map[string]any `yaml:"tool_policy,omitempty" json:"-"`
}

// MonitorConfig is explicit workspace/repository observation scope. It carries
// no credentials; the GitHub boundary uses the daemon's least-privilege
// environment and records only stable error categories (component-runtime).
type MonitorConfig struct {
	Enabled                bool          `yaml:"enabled" json:"enabled"`
	Repositories           []string      `yaml:"repositories,omitempty" json:"repositories"`
	PollInterval           time.Duration `yaml:"-" json:"-"`
	PollIntervalText       string        `yaml:"poll_interval" json:"poll_interval"`
	StartupWindow          time.Duration `yaml:"-" json:"-"`
	StartupWindowText      string        `yaml:"startup_window" json:"startup_window"`
	MergeDeferralBound     time.Duration `yaml:"-" json:"-"`
	MergeDeferralBoundText string        `yaml:"merge_deferral_bound,omitempty" json:"merge_deferral_bound,omitempty"`
}

func normalizeMonitorConfig(m *MonitorConfig) error {
	if m.PollIntervalText == "" {
		m.PollIntervalText = "1m"
	}
	poll, err := time.ParseDuration(m.PollIntervalText)
	if err != nil || poll <= 0 {
		return fmt.Errorf("monitor.poll_interval must be a positive duration")
	}
	m.PollInterval = poll
	if m.StartupWindowText == "" {
		m.StartupWindowText = "24h"
	}
	window, err := time.ParseDuration(m.StartupWindowText)
	if err != nil || window <= 0 {
		return fmt.Errorf("monitor.startup_window must be a positive duration")
	}
	m.StartupWindow = window
	const (
		defaultMergeDeferralBound = 10 * time.Minute
		mergeDeferralWindowSlack  = 5 * time.Second
	)
	derived := window - poll - mergeDeferralWindowSlack
	if derived > defaultMergeDeferralBound {
		derived = defaultMergeDeferralBound
	}
	if m.MergeDeferralBoundText == "" {
		if derived <= 0 {
			m.MergeDeferralBound = 0
			return nil
		}
		m.MergeDeferralBound = derived
		return nil
	}
	bound, err := time.ParseDuration(m.MergeDeferralBoundText)
	if err != nil || bound <= 0 {
		return fmt.Errorf("monitor.merge_deferral_bound must be a positive duration")
	}
	if bound+poll+mergeDeferralWindowSlack > window {
		return fmt.Errorf("monitor.merge_deferral_bound plus poll_interval plus 5s must not exceed monitor.startup_window")
	}
	m.MergeDeferralBound = bound
	return nil
}

// DatabaseForURL selects the durable backend for host-side CLI commands and
// configurations that omit an explicit backend. Driver validation stays in
// the selected backend. PostgreSQL keyword connection strings remain valid.
func DatabaseForURL(raw string) Database {
	name := "postgres"
	normalized := strings.TrimSpace(raw)
	if normalized == "" {
		name = "memory"
	} else if strings.HasPrefix(normalized, "singlestore://") || strings.HasPrefix(normalized, "mysql://") || strings.Contains(normalized, "@tcp(") || strings.Contains(normalized, "@unix(") {
		name = "singlestore"
	}
	return Database{Backend: name, URL: raw}
}

type Database struct {
	Backend string `yaml:"backend"`
	URL     string `yaml:"url"`
	// MaxConns is the deployment's PostgreSQL pool size; nil when absent.
	// The deployment loader validates it and applies the environment
	// fallback (component-runtime, Durable backend selection).
	MaxConns            *int64 `yaml:"max_conns,omitempty"`
	SingleStoreCompress *bool  `yaml:"singlestore_compress,omitempty"`
}

type ExecutionMode string

const (
	ExecutionInProcess ExecutionMode = "in_process"
	ExecutionMCP       ExecutionMode = "mcp"

	ControlPlaneModelEnv        = "CONVEYOR_CONTROL_PLANE_MODEL"
	TriageModelEnv              = "CONVEYOR_TRIAGE_MODEL"
	PlanningModelEnv            = "CONVEYOR_PLANNING_MODEL"
	OrganizationNameEnv         = "CONVEYOR_ORGANIZATION_NAME"
	FirstOperatorEmailEnv       = "CONVEYOR_FIRST_OPERATOR_EMAIL"
	FirstOperatorDisplayNameEnv = "CONVEYOR_FIRST_OPERATOR_DISPLAY_NAME"
	SMTPHostEnv                 = "CONVEYOR_SMTP_HOST"
	SMTPPortEnv                 = "CONVEYOR_SMTP_PORT"
	SMTPUsernameEnv             = "CONVEYOR_SMTP_USERNAME"
	SMTPPasswordEnv             = "CONVEYOR_SMTP_PASSWORD"
	SMTPFromEnv                 = "CONVEYOR_SMTP_FROM"
	PublicURLEnv                = "CONVEYOR_PUBLIC_URL"
	LLMAPIKeyEnv                = "CONVEYOR_LLM_API_KEY"
	LLMBaseURLEnv               = "CONVEYOR_LLM_BASE_URL"
	DeprecatedLLMAPIKeyEnv      = "CONVEYOR_API_KEY"
	DeprecatedLLMBaseURLEnv     = "CONVEYOR_API_BASE_URL"

	// GitHubAppKeyEncryptionKeyEnv names the process-only AES-256 key that
	// encrypts stored workspace GitHub App private keys (DEC-59 clause 2;
	// req-delivery-and-forge AC-1.11).
	GitHubAppKeyEncryptionKeyEnv = "CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY"
	// DeprecatedGitHubAppKeyEncryptionKeyEnv is the pre-rename name of the
	// same key, accepted as a deprecated alias.
	DeprecatedGitHubAppKeyEncryptionKeyEnv = "CONVEYOR_FORGE_TOKEN_ENCRYPTION_KEY"
)

// ErrGitHubAppKeyEncryptionKeyConflict reports that the canonical and
// deprecated variables carry different nonempty values. conveyord treats it
// as fatal, because either choice could strand App keys sealed under the
// other value.
var ErrGitHubAppKeyEncryptionKeyConflict = errors.New("conflicting GitHub App key encryption keys")

type gitHubAppKeyEncryptionKeyResolver struct {
	warnOnce sync.Once
}

var processGitHubAppKeyEncryptionKeyResolver gitHubAppKeyEncryptionKeyResolver

// GitHubAppKeyEncryptionKeyFromEnvironment resolves the process-only key that
// encrypts stored workspace GitHub App private keys (DEC-59 clause 2;
// req-delivery-and-forge AC-1.11). The value is deliberately not a Config
// field, so it cannot enter deployment or workspace documents.
//
// Empty and whitespace-only values count as absent. A canonical value
// supplies the key. A value only under the deprecated name supplies the key
// and emits one process-wide warning naming the replacement. Equal values
// under both names succeed without that warning. Different nonempty values
// fail with ErrGitHubAppKeyEncryptionKeyConflict before either is decoded.
// No error or warning includes a value.
func GitHubAppKeyEncryptionKeyFromEnvironment(getenv func(string) string, warnf func(string, ...any)) ([]byte, error) {
	return processGitHubAppKeyEncryptionKeyResolver.resolve(getenv, warnf)
}

func (r *gitHubAppKeyEncryptionKeyResolver) resolve(getenv func(string) string, warnf func(string, ...any)) ([]byte, error) {
	current := strings.TrimSpace(getenv(GitHubAppKeyEncryptionKeyEnv))
	deprecated := strings.TrimSpace(getenv(DeprecatedGitHubAppKeyEncryptionKeyEnv))
	name, value := GitHubAppKeyEncryptionKeyEnv, current
	switch {
	case current != "" && deprecated != "" && current != deprecated:
		return nil, fmt.Errorf("%w: %s and %s are both set to different values; unset %s or give it the same value", ErrGitHubAppKeyEncryptionKeyConflict, GitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv)
	case current == "" && deprecated != "":
		name, value = DeprecatedGitHubAppKeyEncryptionKeyEnv, deprecated
		if warnf != nil {
			r.warnOnce.Do(func() {
				warnf("%s is deprecated; rename it to %s and keep the same value", DeprecatedGitHubAppKeyEncryptionKeyEnv, GitHubAppKeyEncryptionKeyEnv)
			})
		}
	case current == "":
		return nil, fmt.Errorf("%s is required (%s is a deprecated alias)", GitHubAppKeyEncryptionKeyEnv, DeprecatedGitHubAppKeyEncryptionKeyEnv)
	}
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("%s must be standard base64 encoding exactly 32 bytes", name)
	}
	return key, nil
}

// LLMEnvironment is process-only provider configuration for in-process
// control-plane stages. It never enters deployment or workspace documents.
type LLMEnvironment struct {
	APIKey  string
	BaseURL string
}

type llmEnvironmentResolver struct {
	warnOnce sync.Once
}

var processLLMEnvironmentResolver llmEnvironmentResolver

// ResolveLLMEnvironment applies the process-wide deprecated-name fallback and
// emits at most one warning. Empty and whitespace-only new values allow the
// legacy value to supply compatibility during the deprecation window.
func ResolveLLMEnvironment(getenv func(string) string, warnf func(string, ...any)) LLMEnvironment {
	return processLLMEnvironmentResolver.resolve(getenv, warnf)
}

func (r *llmEnvironmentResolver) resolve(getenv func(string) string, warnf func(string, ...any)) LLMEnvironment {
	apiKey, apiKeyWarning := resolveLLMEnvironmentValue(getenv, LLMAPIKeyEnv, DeprecatedLLMAPIKeyEnv)
	baseURL, baseURLWarning := resolveLLMEnvironmentValue(getenv, LLMBaseURLEnv, DeprecatedLLMBaseURLEnv)
	warnings := make([]string, 0, 2)
	if apiKeyWarning != "" {
		warnings = append(warnings, apiKeyWarning)
	}
	if baseURLWarning != "" {
		warnings = append(warnings, baseURLWarning)
	}
	if len(warnings) > 0 && warnf != nil {
		r.warnOnce.Do(func() {
			warnf("deprecated LLM environment configuration: %s", strings.Join(warnings, "; "))
		})
	}
	return LLMEnvironment{APIKey: apiKey, BaseURL: baseURL}
}

func resolveLLMEnvironmentValue(getenv func(string) string, current, deprecated string) (string, string) {
	currentValue := getenv(current)
	deprecatedValue := getenv(deprecated)
	currentSet := strings.TrimSpace(currentValue) != ""
	deprecatedSet := strings.TrimSpace(deprecatedValue) != ""
	if !deprecatedSet {
		return currentValue, ""
	}
	if currentSet {
		if currentValue != deprecatedValue {
			return currentValue, fmt.Sprintf("%s is deprecated; %s is set and takes precedence", deprecated, current)
		}
		return currentValue, fmt.Sprintf("%s is deprecated; use %s instead", deprecated, current)
	}
	return deprecatedValue, fmt.Sprintf("%s is deprecated; falling back to it because %s is empty", deprecated, current)
}

// InvitationDelivery is process-only configuration for sign-in links. It
// holds only the public URL that link, cookie, OAuth, GitHub App, and work
// order code reads. Outbound mail settings live in MailConfig
// (component-email-delivery; component-identity-membership invariant 26).
type InvitationDelivery struct {
	PublicURL string
}

func InvitationDeliveryFromEnvironment() InvitationDelivery {
	return InvitationDelivery{PublicURL: strings.TrimRight(strings.TrimSpace(os.Getenv(PublicURLEnv)), "/")}
}

// FirstOperatorIdentity is process-only bootstrap input. It is deliberately
// absent from Config and WorkspaceDocument so identity never enters persisted
// deployment or workspace configuration.
type FirstOperatorIdentity struct {
	OrganizationName string
	Email            string
	DisplayName      string
}

func FirstOperatorIdentityFromEnvironment() FirstOperatorIdentity {
	identity := FirstOperatorIdentity{
		OrganizationName: "Conveyor",
		Email:            "operator@localhost",
		DisplayName:      "Local Operator",
	}
	if value := strings.TrimSpace(os.Getenv(OrganizationNameEnv)); value != "" {
		identity.OrganizationName = value
	}
	if value := strings.TrimSpace(os.Getenv(FirstOperatorEmailEnv)); value != "" {
		identity.Email = strings.ToLower(value)
	}
	if value := strings.TrimSpace(os.Getenv(FirstOperatorDisplayNameEnv)); value != "" {
		identity.DisplayName = value
	}
	return identity
}

// ModelEnvironmentOverride is one non-persistent deployment override for an
// in-process control-plane model. It is deliberately separate from Config so
// workspace documents and their projections continue to describe stored state.
type ModelEnvironmentOverride struct {
	Variable string
	Model    string
}

// ActiveControlPlaneModelOverrides returns every non-empty process-level model
// override for startup observability. Whitespace-only values are unset.
func ActiveControlPlaneModelOverrides() []ModelEnvironmentOverride {
	overrides := make([]ModelEnvironmentOverride, 0, 3)
	for _, variable := range []string{ControlPlaneModelEnv, TriageModelEnv, PlanningModelEnv} {
		if model := strings.TrimSpace(os.Getenv(variable)); model != "" {
			overrides = append(overrides, ModelEnvironmentOverride{Variable: variable, Model: model})
		}
	}
	return overrides
}

// ControlPlaneModelOverride resolves stage-specific > general environment
// precedence without consulting or changing the stored workspace config.
func ControlPlaneModelOverride(stage string) (string, bool) {
	model := strings.TrimSpace(os.Getenv(ControlPlaneModelEnv))
	variable := ""
	switch strings.TrimSpace(stage) {
	case "triage":
		variable = TriageModelEnv
	case "planning":
		variable = PlanningModelEnv
	}
	if stageModel := strings.TrimSpace(os.Getenv(variable)); stageModel != "" {
		model = stageModel
	}
	return model, model != ""
}

// ResolveControlPlaneModel returns the process-effective model for an
// in-process invocation while preserving the supplied stored value unchanged.
func ResolveControlPlaneModel(stage, stored string) string {
	if model, ok := ControlPlaneModelOverride(stage); ok {
		return model
	}
	return stored
}

// StageRoute is one stage's pipeline route: its timeout and execution mode.
// It carries no harness, model, model policy, or effort; the person who
// starts an agent session chooses those (DEC-132(2); component-runtime
// invariant 14). Loaders drop the retired route keys by name before strict
// decoding (component-runtime invariants 13 and 15).
type StageRoute struct {
	Timeout     time.Duration `yaml:"-" json:"-"`
	TimeoutText string        `yaml:"timeout" json:"timeout"`
	Execution   ExecutionMode `yaml:"execution" json:"execution"`
}

// TriageRoute is the in-process triage invocation conveyord configures for
// itself from its deployment file: the model, effort, and timeout that triage,
// title generation, and requirement headlines use (DEC-132(3);
// component-runtime invariants 12 and 14). It is composed at runtime, never
// decoded from or written to a workspace document, and a
// CONVEYOR_*_MODEL override replaces its model only for one invocation.
type TriageRoute struct {
	Model       string        `yaml:"-" json:"-"`
	Effort      string        `yaml:"-" json:"-"`
	TimeoutText string        `yaml:"-" json:"-"`
	Timeout     time.Duration `yaml:"-" json:"-"`
}

// ReviewSeat is one seat of a review round. A seat holds no harness, model,
// or effort: the review seat count is the number of seats, and each seat's
// agent session reports its own model at claim (DEC-132(2), (4)).
type ReviewSeat struct{}

// ReviewPanel is the workspace review policy. FailFast opts a task into
// settling each review round on its first accepted changes-requested
// verdict instead of waiting for every seat; it defaults to false and freezes
// with the task's pipeline policy at intake (feature-review-seat-minimum;
// component-work-orders). DistinctModels opts a task into refusing a review
// seat claim whose reported model name repeats another seat of the round; it
// defaults to false and freezes the same way (req-review-gates-evidence
// AC-2.9; DEC-104(1), DEC-104(4)).
type ReviewPanel struct {
	Seats          []ReviewSeat `yaml:"seats,omitempty" json:"seats"`
	FailFast       bool         `yaml:"fail_fast,omitempty" json:"fail_fast,omitempty"`
	DistinctModels bool         `yaml:"distinct_models,omitempty" json:"distinct_models,omitempty"`
}

type ExecutionPolicy struct {
	VerifyStage       bool `yaml:"verify_stage" json:"verify_stage"`
	VerifyConcurrency int  `yaml:"verify_concurrency,omitempty" json:"verify_concurrency,omitempty"`
	// DefaultMode is deprecated (DEC-125(2)): parsed from legacy documents
	// and seeds for compatibility, never read for behavior, dropped on save.
	DefaultMode string `yaml:"default_mode,omitempty" json:"default_mode,omitempty"`
	// DefaultPlanState is the plan state intake gives a task filed with no
	// plan state and no plan: not_required or needed, and needed when unset.
	// SpecApproval is its legacy alias, read only when DefaultPlanState is
	// absent and never stored or served (component-runtime invariant 39;
	// req-task-plan-state AC-2.1).
	DefaultPlanState     string `yaml:"default_plan_state,omitempty" json:"default_plan_state,omitempty"`
	SpecApproval         *bool  `yaml:"spec_approval,omitempty" json:"spec_approval,omitempty"`
	MergeApproval        bool   `yaml:"merge_approval" json:"merge_approval"`
	ImplementConcurrency int    `yaml:"implement_concurrency" json:"implement_concurrency"`
	ReviewConcurrency    int    `yaml:"review_concurrency" json:"review_concurrency"`
	// FirstActivityTimeout is worker child-output liveness, independent of
	// the claim lease and fixed execution deadline (component-runtime).
	FirstActivityTimeout     time.Duration `yaml:"-" json:"-"`
	FirstActivityTimeoutText string        `yaml:"first_activity_timeout" json:"first_activity_timeout"`
	// ProgressReportIntervalText is how often a session that holds a claim
	// reports progress: 10m when absent or empty, 0 for no interval, or a
	// duration from 1m to 60m. It is live workspace policy that freezes into
	// no task, and every work-order read states it (component-runtime
	// invariant 42; req-delegated-execution AC-6.2).
	ProgressReportInterval     time.Duration `yaml:"-" json:"-"`
	ProgressReportIntervalText string        `yaml:"progress_report_interval" json:"progress_report_interval"`
}

// RetiredEvidenceToggleKey is the execution key of the retired
// workspace evidence toggle. No workspace setting refuses a submission for
// review because no verification-evidence artifact is attached
// (req-review-gates-evidence REQ-8/AC-8.3; DEC-53). Legacy deployment files,
// workspace documents, and stored rows that still carry the key keep loading:
// decoding drops it, so it is never consulted or re-emitted, and the first
// occurrence in a process is logged once.
const RetiredEvidenceToggleKey = "require_verification_evidence"

var (
	// retiredExecutionKeyWarning and retiredExecutionKeyLogf are the
	// process-scoped warning seam for the retired key; tests replace both.
	retiredExecutionKeyWarning = &sync.Once{}
	retiredExecutionKeyLogf    = log.Printf
	executionPolicyYAMLFields  = yamlFieldNames(reflect.TypeOf(ExecutionPolicy{}))
)

func warnRetiredExecutionKey() {
	retiredExecutionKeyWarning.Do(func() {
		retiredExecutionKeyLogf("config: ignoring retired execution.%s; verification evidence never gates review submission (DEC-53)", RetiredEvidenceToggleKey)
	})
}

// UnmarshalYAML drops the retired evidence key before decoding the execution
// block, including from mappings merged through YAML "<<" keys. Every other
// key, direct or merged, must name an ExecutionPolicy field, so an unrelated
// unknown key still fails with the decoder's own unknown-field error and line
// on every load path, including strict KnownFields decoders (DEC-53). The
// decoder keeps yaml.v3 merge precedence; shared anchors are never mutated.
// A recursive merge alias or excessive merge fan-out fails with yaml.v3's own
// error before decoding.
func (p *ExecutionPolicy) UnmarshalYAML(node *yaml.Node) error {
	walk := executionMergeWalk{seen: map[string]bool{}, active: map[*yaml.Node]bool{}}
	node, err := walk.mapping(node)
	if err != nil {
		return err
	}
	if walk.retired {
		warnRetiredExecutionKey()
	}
	if len(walk.unknown) != 0 {
		return &yaml.TypeError{Errors: walk.unknown}
	}
	type plain ExecutionPolicy
	return node.Decode((*plain)(p))
}

// maxExecutionMergeVisits bounds the mappings one execution block may expand
// through merges. Legitimate configuration stays far below it; alias fan-out
// that would expand exponentially fails instead.
const maxExecutionMergeVisits = 10000

// executionMergeWalk checks an execution mapping and the mappings it merges.
// active holds the mappings on the current merge path, so an alias back to
// one of them is a cycle; visits bounds total expansion.
type executionMergeWalk struct {
	seen    map[string]bool
	active  map[*yaml.Node]bool
	visits  int
	unknown []string
	retired bool
}

// mapping returns a copy of an execution mapping without the retired key,
// with merged mappings copied the same way. It records each unknown field
// name once, in yaml.v3's order: explicit keys first, then the merge value.
// A non-mapping node is returned unchanged for Decode to judge.
func (w *executionMergeWalk) mapping(node *yaml.Node) (*yaml.Node, error) {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		if w.active[node.Alias] {
			return nil, fmt.Errorf("yaml: line %d: anchor '%s' value contains itself", node.Line, node.Value)
		}
		if node.Alias.Kind == yaml.MappingNode {
			node = node.Alias
		}
	}
	if node.Kind != yaml.MappingNode {
		return node, nil
	}
	if w.visits++; w.visits > maxExecutionMergeVisits {
		return nil, fmt.Errorf("yaml: line %d: document contains excessive aliasing", node.Line)
	}
	w.active[node] = true
	defer delete(w.active, node)
	copied := *node
	copied.Content = make([]*yaml.Node, 0, len(node.Content))
	var merge *yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if isYAMLMergeKey(key) {
			merge = value
			copied.Content = append(copied.Content, key, value)
			continue
		}
		if key.Value == RetiredEvidenceToggleKey {
			w.retired = true
			continue
		}
		if !w.seen[key.Value] {
			w.seen[key.Value] = true
			if !executionPolicyYAMLFields[key.Value] {
				w.unknown = append(w.unknown, fmt.Sprintf("line %d: field %s not found in type config.ExecutionPolicy", key.Line, key.Value))
			}
		}
		copied.Content = append(copied.Content, key, value)
	}
	if merge == nil {
		return &copied, nil
	}
	var merged *yaml.Node
	if merge.Kind == yaml.SequenceNode {
		sequence := *merge
		sequence.Content = make([]*yaml.Node, len(merge.Content))
		for i, item := range merge.Content {
			checked, err := w.mapping(item)
			if err != nil {
				return nil, err
			}
			sequence.Content[i] = checked
		}
		merged = &sequence
	} else {
		checked, err := w.mapping(merge)
		if err != nil {
			return nil, err
		}
		merged = checked
	}
	for i := 0; i+1 < len(copied.Content); i += 2 {
		if copied.Content[i+1] == merge {
			copied.Content[i+1] = merged
		}
	}
	return &copied, nil
}

// isYAMLMergeKey matches yaml.v3's merge-key rule.
func isYAMLMergeKey(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Value == "<<" && (node.Tag == "" || node.Tag == "!" || node.Tag == "!!merge" || node.Tag == "tag:yaml.org,2002:merge")
}

// yamlFieldNames lists the YAML keys a struct type decodes.
func yamlFieldNames(value reflect.Type) map[string]bool {
	names := make(map[string]bool, value.NumField())
	for i := 0; i < value.NumField(); i++ {
		field := value.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "-" || !field.IsExported() {
			continue
		}
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		names[name] = true
	}
	return names
}

const (
	DefaultStageTimeout              = 2 * time.Hour
	DefaultFirstActivityTimeout      = 2 * time.Minute
	DefaultFirstActivityTimeoutText  = "2m"
	DefaultWorkOrderQueueTimeout     = 24 * time.Hour
	DefaultWorkOrderQueueTimeoutText = "24h"
	// DefaultProgressReportInterval applies when a workspace states no
	// progress report interval (req-delegated-execution AC-6.2).
	DefaultProgressReportInterval     = 10 * time.Minute
	DefaultProgressReportIntervalText = "10m"
	MinProgressReportInterval         = time.Minute
	MaxProgressReportInterval         = 60 * time.Minute
)

// Routing holds the pipeline stage routes and, apart from them, the
// deployment's in-process triage route. Triage is runtime composition only
// and never crosses a workspace document (DEC-132(3)).
type Routing struct {
	Stages map[string]StageRoute `yaml:"stages" json:"stages"`
	Triage TriageRoute           `yaml:"-" json:"-"`
}

type ModelTimeoutSettings struct {
	Model       string `yaml:"model" json:"model"`
	Effort      string `yaml:"effort,omitempty" json:"effort,omitempty"`
	TimeoutText string `yaml:"timeout" json:"timeout"`
}

const (
	DefaultPlanningExplorationOutputTokens = 10_000
	DefaultServedRequirementAuthorityNodes = 256
	MinServedRequirementAuthorityNodes     = 8
	// Depth is a reachability ceiling; the independent node cap remains the
	// conservative fan-out bound and may truncate wide graphs before depth five.
	DefaultLineageContextDepth           = 5
	DefaultLineageContextNodes           = 32
	DefaultLineageContextRenderableBytes = 256 << 10
	DefaultLineageContextArtifactRefs    = 64
	DefaultLineageContextLinksPerNode    = 4
)

// LineageContextSettings bounds the shared graph context assembled for both
// planning and delivery agents. Values are snapshotted when context is built;
// a workspace hot reload therefore cannot mutate an already returned payload.
type LineageContextSettings struct {
	Depth           int `yaml:"depth" json:"depth"`
	Nodes           int `yaml:"nodes" json:"nodes"`
	RenderableBytes int `yaml:"renderable_bytes" json:"renderable_bytes"`
	ArtifactRefs    int `yaml:"artifact_refs" json:"artifact_refs"`
	AuthorityNodes  int `yaml:"authority_nodes" json:"authority_nodes"`
	// OperatorReadDepth and OperatorReadNodes bound operator lineage reads
	// (HTTP, CLI, and MCP) separately from agent context assembly. Zero
	// takes the context depth or nodes; links stay nodes × 4
	// (component-lineage).
	OperatorReadDepth int `yaml:"operator_read_depth,omitempty" json:"operator_read_depth,omitempty"`
	OperatorReadNodes int `yaml:"operator_read_nodes,omitempty" json:"operator_read_nodes,omitempty"`
}

// The operator read budget stays bounded whatever the configuration says.
const (
	MaxLineageOperatorReadDepth = 16
	MaxLineageOperatorReadNodes = 1024
)

// LineageOperatorReadBudget returns the depth, node, and link caps of
// operator lineage reads: the configured operator values, else the context
// budget's (component-lineage).
func LineageOperatorReadBudget(cfg *Config) (depth, nodes, links int) {
	depth, nodes = DefaultLineageContextDepth, DefaultLineageContextNodes
	if cfg != nil && cfg.ExecutionSettings != nil {
		settings := cfg.ExecutionSettings.ControlPlane.Planning.Context
		if settings.Depth > 0 {
			depth = settings.Depth
		}
		if settings.Nodes > 0 {
			nodes = settings.Nodes
		}
		if settings.OperatorReadDepth > 0 {
			depth = settings.OperatorReadDepth
		}
		if settings.OperatorReadNodes > 0 {
			nodes = settings.OperatorReadNodes
		}
	}
	return depth, nodes, nodes * DefaultLineageContextLinksPerNode
}

type PlanningSettings struct {
	Model                   string                 `yaml:"model" json:"model"`
	Effort                  string                 `yaml:"effort,omitempty" json:"effort,omitempty"`
	TimeoutText             string                 `yaml:"timeout" json:"timeout"`
	ExplorationOutputTokens int                    `yaml:"exploration_output_tokens" json:"exploration_output_tokens"`
	Context                 LineageContextSettings `yaml:"context" json:"context"`
}

type ControlPlaneSettings struct {
	Triage   ModelTimeoutSettings `yaml:"triage" json:"triage"`
	Planning PlanningSettings     `yaml:"planning" json:"planning"`
	// Spec accepts pre-v1.34 documents. Normalization moves it into the
	// contextual spec execution settings and never emits it again (component-runtime).
	Spec ModelTimeoutSettings `yaml:"spec,omitempty" json:"spec,omitempty"`
}

// MarshalJSON keeps the canonical control-plane surface while the legacy spec
// field above remains readable for stored pre-v1.34 documents.
func (c ControlPlaneSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Triage   ModelTimeoutSettings `json:"triage"`
		Planning PlanningSettings     `json:"planning"`
	}{Triage: c.Triage, Planning: c.Planning})
}

// ImplementationSettings is a legacy agent stage's settings: only its
// timeout, which supplies the stage timeout policy (DEC-132(1)).
type ImplementationSettings struct {
	TimeoutText string `yaml:"timeout" json:"timeout"`
}

// ReviewExecutionSettings is the legacy review stage's settings: its timeout
// and execution mode.
type ReviewExecutionSettings struct {
	Execution   ExecutionMode `yaml:"execution" json:"execution"`
	TimeoutText string        `yaml:"timeout" json:"timeout"`
}

// ContextualExecutionSettings is the v1.18 canonical surface. Routing remains
// additive compatibility data and is never a second source of truth when this
// object is present (component-runtime).
type ContextualExecutionSettings struct {
	Verify         ImplementationSettings  `yaml:"verify,omitempty" json:"verify,omitempty"`
	ControlPlane   ControlPlaneSettings    `yaml:"control_plane" json:"control_plane"`
	Spec           ImplementationSettings  `yaml:"spec" json:"spec"`
	Implementation ImplementationSettings  `yaml:"implementation" json:"implementation"`
	Review         ReviewExecutionSettings `yaml:"review" json:"review"`
}

// PolicyStageTimeouts is the frozen per-stage execution timeout policy.
type PolicyStageTimeouts struct {
	Spec      string
	Implement string
	Review    string
	Verify    string
}

// PolicyContract is a task's frozen pipeline policy (DEC-104(1)): the verify
// stage toggle, bounce limit, stage timeouts, review seat count and
// fail-fast, refresh review mode, and later-round review scope. It is the type of core.Task's
// SetupContract and of a planning bundle member's contract. It carries no
// harness, model, effort, or setup selection (DEC-104(2); component-runtime).
type PolicyContract struct {
	VerifyStage   bool
	MaxBounces    int
	StageTimeouts PolicyStageTimeouts
	Review        ReviewPanel
	RefreshReview string
	// LaterRoundReview is the frozen scope of a review round that follows a
	// bounce: full or delta. A stored contract written before the member
	// existed holds no value, and LaterRoundReviewScope reads it as full
	// (feature-delta-review-rounds DR-1; req-review-gates-evidence AC-12.1).
	LaterRoundReview string
	// AdvisoryPolishSkipReview freezes whether an approved task's polish
	// push may skip a refresh review when the workspace allows it.
	AdvisoryPolishSkipReview bool
	// AdvisoryPolishMaxLines freezes the maximum total added and removed lines
	// allowed for an advisory-polish fast-close (default 200 when unset).
	AdvisoryPolishMaxLines int
	// Risk is the risk policy frozen by value at intake. It is nil when the
	// workspace had no risk policy or its mode was off, so such a contract
	// encodes exactly as it did before risk review existed
	// (req-risk-based-review REQ-1, AC-1.1, AC-1.5; component-runtime
	// invariant 19).
	Risk *riskpolicy.Policy
	// legacyNamed records that an earlier full-setup encoding named its
	// setup; such a stored row still counts as frozen policy.
	legacyNamed bool
}

type policyContractJSON struct {
	VerifyStage   bool              `json:"verify_stage,omitempty"`
	MaxBounces    int               `json:"max_bounces"`
	StageTimeouts map[string]string `json:"stage_timeouts"`
	Review        struct {
		Seats          *[]struct{} `json:"seats,omitempty"`
		FailFast       bool        `json:"fail_fast,omitempty"`
		DistinctModels bool        `json:"distinct_models,omitempty"`
	} `json:"review"`
	RefreshReview            string             `json:"refresh_review,omitempty"`
	LaterRoundReview         string             `json:"later_round_review,omitempty"`
	AdvisoryPolishSkipReview bool               `json:"advisory_polish_skip_review,omitempty"`
	AdvisoryPolishMaxLines   int                `json:"advisory_polish_max_lines,omitempty"`
	Risk                     *riskpolicy.Policy `json:"risk,omitempty"`
}

// MarshalJSON persists and serves the frozen policy in the policy_contract
// shape. Nil seats omit the seats key (no frozen seat count), distinct from an
// empty frozen panel; historical migration 099 reads an absent key as an
// empty array.
func (s PolicyContract) MarshalJSON() ([]byte, error) {
	var encoded policyContractJSON
	encoded.VerifyStage, encoded.MaxBounces, encoded.RefreshReview = s.VerifyStage, s.MaxBounces, s.RefreshReview
	encoded.LaterRoundReview = s.LaterRoundReview
	encoded.AdvisoryPolishSkipReview = s.AdvisoryPolishSkipReview
	encoded.AdvisoryPolishMaxLines = s.AdvisoryPolishMaxLines
	encoded.StageTimeouts = map[string]string{
		"verify":    s.StageTimeouts.Verify,
		"spec":      s.StageTimeouts.Spec,
		"implement": s.StageTimeouts.Implement,
		"review":    s.StageTimeouts.Review,
	}
	if s.Review.Seats != nil {
		frozen := make([]struct{}, len(s.Review.Seats))
		encoded.Review.Seats = &frozen
	}
	encoded.Review.FailFast = s.Review.FailFast
	encoded.Review.DistinctModels = s.Review.DistinctModels
	encoded.Risk = frozenRisk(s.Risk)
	return json.Marshal(encoded)
}

// legacySetupContract is the earlier full-setup encoding of a stored task
// contract. Only its policy members are read; harness, model, and effort
// members are ignored and never validated (DEC-104(2)).
type legacySetupContract struct {
	VerifyStage       bool   `json:"verify_stage"`
	Name              string `json:"name"`
	MaxBounces        int    `json:"max_bounces"`
	ExecutionSettings struct {
		Verify struct {
			TimeoutText string `json:"timeout"`
		} `json:"verify"`
		Spec struct {
			TimeoutText string `json:"timeout"`
		} `json:"spec"`
		Implementation struct {
			TimeoutText string `json:"timeout"`
		} `json:"implementation"`
		Review struct {
			TimeoutText string `json:"timeout"`
		} `json:"review"`
	} `json:"execution_settings"`
	Review struct {
		Seats    []struct{} `json:"seats"`
		FailFast bool       `json:"fail_fast"`
	} `json:"review"`
	RefreshReview            string `json:"refresh_review"`
	LaterRoundReview         string `json:"later_round_review"`
	AdvisoryPolishSkipReview bool   `json:"advisory_polish_skip_review"`
	AdvisoryPolishMaxLines   int    `json:"advisory_polish_max_lines"`
}

// errPolicyContractShape replaces encoding/json's text, which prints a number
// from the row (req-security-boundaries REQ-2).
var errPolicyContractShape = errors.New("policy contract JSON does not match the policy shape")

// UnmarshalJSON reads the policy_contract shape and, for task rows written
// before it, the policy members of the earlier full-setup encoding.
func (s *PolicyContract) UnmarshalJSON(data []byte) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return errPolicyContractShape
	}
	if _, policy := probe["stage_timeouts"]; !policy {
		var decoded legacySetupContract
		if err := json.Unmarshal(data, &decoded); err != nil {
			return errPolicyContractShape
		}
		var seats []ReviewSeat
		if decoded.Review.Seats != nil {
			seats = make([]ReviewSeat, len(decoded.Review.Seats))
		}
		*s = PolicyContract{
			VerifyStage: decoded.VerifyStage,
			MaxBounces:  decoded.MaxBounces,
			StageTimeouts: PolicyStageTimeouts{
				Spec:      decoded.ExecutionSettings.Spec.TimeoutText,
				Implement: decoded.ExecutionSettings.Implementation.TimeoutText,
				Review:    decoded.ExecutionSettings.Review.TimeoutText,
				Verify:    decoded.ExecutionSettings.Verify.TimeoutText,
			},
			Review:                   ReviewPanel{Seats: seats, FailFast: decoded.Review.FailFast},
			RefreshReview:            decoded.RefreshReview,
			LaterRoundReview:         decoded.LaterRoundReview,
			AdvisoryPolishSkipReview: decoded.AdvisoryPolishSkipReview,
			AdvisoryPolishMaxLines:   decoded.AdvisoryPolishMaxLines,
			legacyNamed:              decoded.Name != "",
		}
		return nil
	}
	var policy struct {
		VerifyStage   bool              `json:"verify_stage,omitempty"`
		MaxBounces    int               `json:"max_bounces"`
		StageTimeouts map[string]string `json:"stage_timeouts"`
		Review        struct {
			Seats          []struct{} `json:"seats"`
			FailFast       bool       `json:"fail_fast"`
			DistinctModels bool       `json:"distinct_models"`
		} `json:"review"`
		RefreshReview            string             `json:"refresh_review"`
		LaterRoundReview         string             `json:"later_round_review"`
		AdvisoryPolishSkipReview bool               `json:"advisory_polish_skip_review"`
		AdvisoryPolishMaxLines   int                `json:"advisory_polish_max_lines"`
		Risk                     *riskpolicy.Policy `json:"risk"`
	}
	if err := json.Unmarshal(data, &policy); err != nil {
		return errPolicyContractShape
	}
	if policy.AdvisoryPolishMaxLines < 0 {
		return errPolicyContractShape
	}
	if policy.Risk != nil && policy.Risk.Validate() != nil {
		return errPolicyContractShape
	}
	var seats []ReviewSeat
	if policy.Review.Seats != nil {
		seats = make([]ReviewSeat, len(policy.Review.Seats))
	}
	*s = PolicyContract{
		VerifyStage: policy.VerifyStage,
		MaxBounces:  policy.MaxBounces,
		StageTimeouts: PolicyStageTimeouts{
			Spec:      policy.StageTimeouts["spec"],
			Implement: policy.StageTimeouts["implement"],
			Review:    policy.StageTimeouts["review"],
			Verify:    policy.StageTimeouts["verify"],
		},
		Review:                   ReviewPanel{Seats: seats, FailFast: policy.Review.FailFast, DistinctModels: policy.Review.DistinctModels},
		RefreshReview:            policy.RefreshReview,
		LaterRoundReview:         policy.LaterRoundReview,
		AdvisoryPolishSkipReview: policy.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:   policy.AdvisoryPolishMaxLines,
		Risk:                     frozenRisk(policy.Risk),
	}
	return nil
}

// DefaultAdvisoryPolishMaxLines is the default maximum total added and
// removed lines permitted for an advisory-polish fast-close (DEC-180).
const DefaultAdvisoryPolishMaxLines = 200

// AdvisoryPolishLineCap returns the frozen maximum total added and removed
// lines permitted for an advisory-polish fast-close, defaulting to 200 when
// unset in a legacy or zero-valued policy contract.
func (s PolicyContract) AdvisoryPolishLineCap() int {
	if s.AdvisoryPolishMaxLines <= 0 {
		return DefaultAdvisoryPolishMaxLines
	}
	return s.AdvisoryPolishMaxLines
}

// LaterRoundReviewScope is the frozen later-round review scope: delta when
// the contract holds delta, and full otherwise, so a contract that predates
// the member reads as full and no existing task changes scope
// (feature-delta-review-rounds DR-1; req-review-gates-evidence AC-12.1).
func (s PolicyContract) LaterRoundReviewScope() string {
	if s.LaterRoundReview == LaterRoundReviewDelta {
		return LaterRoundReviewDelta
	}
	return LaterRoundReviewFull
}

// frozenRisk returns an independent copy of an enabled risk policy and nil
// for an absent or off one, so mode off never reaches a stored contract
// (req-risk-based-review AC-1.1).
func frozenRisk(policy *riskpolicy.Policy) *riskpolicy.Policy {
	if !policy.Enabled() {
		return nil
	}
	frozen := *policy
	return &frozen
}

// HasFrozenPolicy distinguishes a frozen contract from the zero value of a
// task that predates policy freezing. LaterRoundReview alone does not make a
// contract frozen: a per-task later_round_review change on such a task must
// not replace the workspace values of every other policy member with zero
// values (feature-delta-review-rounds DR-6).
func (s PolicyContract) HasFrozenPolicy() bool {
	return s.VerifyStage || s.legacyNamed || s.MaxBounces > 0 || s.StageTimeouts != (PolicyStageTimeouts{}) ||
		s.Review.Seats != nil || s.RefreshReview != "" || s.Risk.Enabled()
}

const (
	RefreshReviewDelta = "delta"
	RefreshReviewFull  = "full"
	RefreshReviewNone  = "none"
)

// Later-round review scopes (feature-delta-review-rounds DR-1;
// req-review-gates-evidence AC-12.1).
const (
	LaterRoundReviewFull  = "full"
	LaterRoundReviewDelta = "delta"
)

// ValidLaterRoundReview reports a later_round_review value a workspace or a
// per-task change may hold: full or delta.
func ValidLaterRoundReview(value string) bool {
	return value == LaterRoundReviewFull || value == LaterRoundReviewDelta
}

// ValidWorkspaceRefreshReview reports a refresh_review value a workspace may
// hold: delta or full. A stored task contract may still hold none, which no
// workspace save accepts (req-review-gates-evidence AC-4.2, AC-4.3).
func ValidWorkspaceRefreshReview(value string) bool {
	return value == RefreshReviewDelta || value == RefreshReviewFull
}

type WorkspaceDocument struct {
	Workspace                 string                       `yaml:"workspace" json:"workspace"`
	MaxBounces                int                          `yaml:"max_bounces" json:"max_bounces"`
	Recovery                  RecoveryPolicy               `yaml:"recovery,omitempty" json:"recovery,omitempty"`
	WorkOrderQueueTimeoutText string                       `yaml:"work_order_queue_timeout" json:"work_order_queue_timeout"`
	ExecutionSettings         *ContextualExecutionSettings `yaml:"execution_settings,omitempty" json:"execution_settings,omitempty"`
	Routing                   Routing                      `yaml:"routing" json:"routing"`
	Review                    ReviewPanel                  `yaml:"review" json:"review"`
	// LaterRoundReview and RefreshReview are the review scopes a task
	// freezes at intake: full or delta for a round that follows a bounce
	// (absent means delta), and delta or full for a refresh review (absent
	// means delta) (feature-delta-review-rounds DR-1;
	// req-review-gates-evidence AC-4.3, AC-12.1).
	LaterRoundReview         string           `yaml:"later_round_review,omitempty" json:"later_round_review,omitempty"`
	RefreshReview            string           `yaml:"refresh_review,omitempty" json:"refresh_review,omitempty"`
	AdvisoryPolishSkipReview bool             `yaml:"advisory_polish_skip_review,omitempty" json:"advisory_polish_skip_review,omitempty"`
	AdvisoryPolishMaxLines   int              `yaml:"advisory_polish_max_lines,omitempty" json:"advisory_polish_max_lines,omitempty"`
	Execution                ExecutionPolicy  `yaml:"execution" json:"execution"`
	Repos                    []Repo           `yaml:"repos" json:"repos"`
	Monitor                  MonitorConfig    `yaml:"monitor" json:"monitor"`
	IssuePublication         IssuePublication `yaml:"issue_publication,omitempty" json:"issue_publication"`
	PlanningModels           []string         `yaml:"planning_models,omitempty" json:"planning_models"`
	// DeleteMergedTaskBranch opts the workspace into deleting a task's
	// branch on GitHub after Conveyor confirms its merge. Repository base
	// branches and crate branches are never deleted; an absent key means
	// false (req-crates AC-8.1, AC-8.2; DEC-155(8)).
	DeleteMergedTaskBranch bool `yaml:"delete_merged_task_branch,omitempty" json:"delete_merged_task_branch"`
	// AutoCrateBranch opts the workspace into generating a crate/<slug>
	// branch for a new crate whose creation request omits branch. An absent
	// key means false, and a change alters no existing crate (req-crates
	// AC-7.5, AC-7.6; DEC-164(1)).
	AutoCrateBranch bool `yaml:"auto_crate_branch,omitempty" json:"auto_crate_branch"`
	// StageTimeouts is pipeline policy. Execution details are client-local;
	// legacy fields above remain decode-only upgrade inputs and are stripped
	// from the workspace API and canonical persisted document.
	StageTimeouts map[string]string `yaml:"stage_timeouts,omitempty" json:"stage_timeouts,omitempty"`
	// RiskPolicy is the workspace risk policy. An absent key rates nothing
	// and leaves the stored document unchanged (req-risk-based-review REQ-1,
	// AC-1.1; component-risk-review).
	RiskPolicy *riskpolicy.Settings `yaml:"risk_policy,omitempty" json:"risk_policy,omitempty"`

	// v1.3 compatibility input; never emitted after normalization.
	LegacyImage string `yaml:"image,omitempty" json:"-"`
}

// MarshalJSON gives the live policy projection a closed wire shape while
// retaining legacy JSON emission for upgrade fixtures that still carry
// execution settings. YAML remains the compatibility format for old rows.
func (d WorkspaceDocument) MarshalJSON() ([]byte, error) {
	policyOnly := d.StageTimeouts != nil && d.ExecutionSettings == nil && len(d.Routing.Stages) == 0 && len(d.PlanningModels) == 0
	if !policyOnly {
		type legacy WorkspaceDocument
		return json.Marshal(legacy(d))
	}
	return json.Marshal(struct {
		Workspace                 string               `json:"workspace"`
		MaxBounces                int                  `json:"max_bounces"`
		Recovery                  RecoveryPolicy       `json:"recovery"`
		WorkOrderQueueTimeoutText string               `json:"work_order_queue_timeout"`
		StageTimeouts             map[string]string    `json:"stage_timeouts"`
		Review                    ReviewPanel          `json:"review"`
		LaterRoundReview          string               `json:"later_round_review,omitempty"`
		RefreshReview             string               `json:"refresh_review,omitempty"`
		AdvisoryPolishSkipReview  bool                 `json:"advisory_polish_skip_review,omitempty"`
		AdvisoryPolishMaxLines    int                  `json:"advisory_polish_max_lines,omitempty"`
		Execution                 ExecutionPolicy      `json:"execution"`
		Repos                     []Repo               `json:"repos"`
		Monitor                   MonitorConfig        `json:"monitor"`
		IssuePublication          IssuePublication     `json:"issue_publication"`
		DeleteMergedTaskBranch    bool                 `json:"delete_merged_task_branch"`
		AutoCrateBranch           bool                 `json:"auto_crate_branch"`
		RiskPolicy                *riskpolicy.Settings `json:"risk_policy,omitempty"`
	}{d.Workspace, d.MaxBounces, d.Recovery, d.WorkOrderQueueTimeoutText, d.StageTimeouts, d.Review, d.LaterRoundReview, d.RefreshReview, d.AdvisoryPolishSkipReview, d.AdvisoryPolishMaxLines, d.Execution, d.Repos, d.Monitor, d.IssuePublication, d.DeleteMergedTaskBranch, d.AutoCrateBranch, d.RiskPolicy})
}

var ErrVersionConflict = errors.New("workspace config version conflict")

type VersionedDocument struct {
	Document WorkspaceDocument `json:"document"`
	Version  int64             `json:"version"`
}

type UpdateReceipt struct {
	VersionedDocument
	EventID  int64    `json:"event_id"`
	ActorID  string   `json:"actor_id"`
	Sections []string `json:"sections"`
}

// Config combines immutable deployment settings with the current workspace
// snapshot. WorktreeLocation and the legacy WorktreeRoot are client-local
// filesystem settings; they do not cross the workspace API boundary.
type Config struct {
	KitPermissions            []KitPermissionGrant    `yaml:"kit_permissions,omitempty" json:"-"`
	VerificationToolchains    []VerificationToolchain `yaml:"verification_toolchains,omitempty" json:"-"`
	Workspace                 string                  `yaml:"workspace"`
	PackDir                   string                  `yaml:"pack_dir,omitempty"`
	packDirSet                bool                    `yaml:"-"`
	MaxBounces                int                     `yaml:"max_bounces"`
	Recovery                  RecoveryPolicy          `yaml:"recovery,omitempty" json:"recovery,omitempty"`
	WorkOrderQueueTimeout     time.Duration           `yaml:"-"`
	WorkOrderQueueTimeoutText string                  `yaml:"work_order_queue_timeout"`
	PlanningSnapshotMaxBytes  int64                   `yaml:"planning_snapshot_max_bytes,omitempty"`
	WorktreeLocation          *WorktreeLocation       `yaml:"worktree_location,omitempty" json:"-"`
	// WorktreeRoot is the legacy machine-mode spelling, read as
	// worktree_location mode machine; it is never defaulted.
	WorktreeRoot      string                       `yaml:"worktree_root,omitempty" json:"-"`
	Database          Database                     `yaml:"database"`
	Runtime           RuntimeSettings              `yaml:"runtime,omitempty"`
	ExecutionSettings *ContextualExecutionSettings `yaml:"execution_settings,omitempty"`
	Routing           Routing                      `yaml:"routing"`
	Review            ReviewPanel                  `yaml:"review"`
	// LaterRoundReview and RefreshReview are workspace review scopes. Only a
	// workspace document sets them; the deployment file never does
	// (feature-delta-review-rounds DR-1).
	LaterRoundReview         string           `yaml:"-"`
	RefreshReview            string           `yaml:"-"`
	AdvisoryPolishSkipReview bool             `yaml:"-"`
	AdvisoryPolishMaxLines   int              `yaml:"-"`
	Execution                ExecutionPolicy  `yaml:"execution"`
	Repos                    []Repo           `yaml:"repos"`
	Monitor                  MonitorConfig    `yaml:"monitor"`
	IssuePublication         IssuePublication `yaml:"issue_publication,omitempty"`
	PlanningModels           []string         `yaml:"planning_models,omitempty"`
	// DeleteMergedTaskBranch is the workspace opt-in for post-merge task
	// branch deletion (req-crates AC-8.1; DEC-155(8)).
	DeleteMergedTaskBranch bool `yaml:"delete_merged_task_branch,omitempty"`
	// AutoCrateBranch is the workspace opt-in for generated crate branches
	// (req-crates AC-7.5; DEC-164(1)).
	AutoCrateBranch bool `yaml:"auto_crate_branch,omitempty"`
	// RiskPolicy is the validated workspace risk policy, stated with its full
	// table, or nil when the workspace has none (req-risk-based-review REQ-1).
	RiskPolicy *riskpolicy.Settings `yaml:"risk_policy,omitempty"`
}

func ParseWorkspaceDocument(data []byte, deployment *Config, source string) (*Config, error) {
	var document WorkspaceDocument
	if err := decodeKnown(data, &document); err != nil {
		return nil, fmt.Errorf("parse %s: %w", source, err)
	}
	if document.Workspace != "" && document.Workspace != deployment.Workspace {
		return nil, fmt.Errorf("workspace must remain %q", deployment.Workspace)
	}
	next := cloneConfig(deployment)
	if document.Workspace == "" {
		document.Workspace = deployment.Workspace
	}
	next.Workspace = document.Workspace
	next.MaxBounces = document.MaxBounces
	next.WorkOrderQueueTimeoutText = document.WorkOrderQueueTimeoutText
	next.Recovery = document.Recovery
	// Every document parses as policy. A legacy document's execution
	// settings and routes supply only the stage timeouts that stage_timeouts
	// omits; no harness, setup, model, or effort is read (DEC-104(1), DEC-104(2)).
	legacyShape := document.ExecutionSettings != nil || len(document.Routing.Stages) != 0
	document.StageTimeouts = legacyStageTimeouts(document)
	if next.Routing.Stages == nil {
		next.Routing.Stages = map[string]StageRoute{}
	}
	next.Execution = document.Execution
	if legacyShape {
		// A legacy document keeps the merge-gate default its earlier full
		// parse applied: an absent block means the merge gate on (DEC-125(1)).
		defaultLegacyExecution(&next.Execution)
	}
	if err := NormalizeDefaultPlanState(&next.Execution); err != nil {
		return nil, err
	}
	if err := NormalizeProgressReportInterval(&next.Execution); err != nil {
		return nil, err
	}
	next.Repos = document.Repos
	next.Monitor = document.Monitor
	next.IssuePublication = document.IssuePublication
	next.DeleteMergedTaskBranch = document.DeleteMergedTaskBranch
	next.AutoCrateBranch = document.AutoCrateBranch
	riskPolicy, err := normalizeRiskPolicy(document.RiskPolicy)
	if err != nil {
		return nil, err
	}
	next.RiskPolicy = riskPolicy
	return normalizePolicy(&next, document)
}

// normalizeRiskPolicy validates a workspace risk policy under
// req-risk-based-review AC-1.2 and states it with its full table, the
// AC-1.3 defaults when none was stated. Nil stays nil.
func normalizeRiskPolicy(settings *riskpolicy.Settings) (*riskpolicy.Settings, error) {
	if settings == nil {
		return nil, nil
	}
	policy, err := settings.Resolve()
	if err != nil {
		return nil, err
	}
	return riskpolicy.SettingsFor(policy), nil
}

// RiskPolicyValue returns the workspace's validated risk policy, or nil when it has
// none. Mode off is returned as stated; FreezePolicy drops it.
func (c *Config) RiskPolicyValue() (*riskpolicy.Policy, error) {
	if c == nil || c.RiskPolicy == nil {
		return nil, nil
	}
	policy, err := c.RiskPolicy.Resolve()
	if err != nil {
		return nil, err
	}
	return &policy, nil
}

func defaultLegacyExecution(execution *ExecutionPolicy) {
	if execution.mergeDefaultApplies() {
		execution.MergeApproval = true
	}
	execution.DefaultMode = ""
	if execution.VerifyConcurrency == 0 {
		execution.VerifyConcurrency = 1
	}
	if execution.ImplementConcurrency == 0 {
		execution.ImplementConcurrency = 1
	}
	if execution.ReviewConcurrency == 0 {
		execution.ReviewConcurrency = 1
	}
}

// legacyStageTimeouts returns the document's stage timeouts, filling a stage
// that stage_timeouts omits from a legacy document's execution settings (the
// pre-v1.34 control_plane.spec timeout supplies spec) and then its routes.
func legacyStageTimeouts(document WorkspaceDocument) map[string]string {
	if document.ExecutionSettings == nil && len(document.Routing.Stages) == 0 {
		return document.StageTimeouts
	}
	timeouts := make(map[string]string, 4)
	for stage, timeout := range document.StageTimeouts {
		timeouts[stage] = timeout
	}
	fill := func(stage, timeout string) {
		if strings.TrimSpace(timeouts[stage]) == "" && strings.TrimSpace(timeout) != "" {
			timeouts[stage] = timeout
		}
	}
	if settings := document.ExecutionSettings; settings != nil {
		fill("spec", settings.Spec.TimeoutText)
		fill("spec", settings.ControlPlane.Spec.TimeoutText)
		fill("implement", settings.Implementation.TimeoutText)
		fill("review", settings.Review.TimeoutText)
		fill("verify", settings.Verify.TimeoutText)
	}
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		fill(stage, document.Routing.Stages[stage].TimeoutText)
	}
	return timeouts
}

// cloneConfig isolates every mutable container reachable from a deployment
// config before workspace overlays and normalization. RuntimeConfig callers
// parse concurrently, so even compatibility-only fields must not alias the
// long-lived deployment value (component-runtime).
func cloneConfig(source *Config) Config {
	next := *source
	if source.ExecutionSettings != nil {
		settings := *source.ExecutionSettings
		next.ExecutionSettings = &settings
	}
	if source.Routing.Stages != nil {
		next.Routing.Stages = make(map[string]StageRoute, len(source.Routing.Stages))
		for stage, route := range source.Routing.Stages {
			next.Routing.Stages[stage] = route
		}
	}
	next.Review.Seats = cloneSlice(source.Review.Seats)
	if source.Repos != nil {
		next.Repos = make([]Repo, len(source.Repos))
		for i, repo := range source.Repos {
			repo.LegacySecretRefs = cloneStrings(repo.LegacySecretRefs)
			repo.LegacyToolPolicy = cloneAnyMap(repo.LegacyToolPolicy)
			repo.TrustedAuthors = cloneStrings(repo.TrustedAuthors)
			next.Repos[i] = repo
		}
	}
	next.Monitor.Repositories = cloneStrings(source.Monitor.Repositories)
	next.PlanningModels = cloneStrings(source.PlanningModels)
	next.RiskPolicy = source.RiskPolicy.Clone()
	return next
}

func cloneStrings(source []string) []string {
	return cloneSlice(source)
}

func cloneSlice[T any](source []T) []T {
	if source == nil {
		return nil
	}
	next := make([]T, len(source))
	copy(next, source)
	return next
}

func cloneAnyMap(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	next := make(map[string]any, len(source))
	for key, value := range source {
		next[key] = cloneAny(value)
	}
	return next
}

func cloneAny(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneAnyMap(value)
	case []any:
		next := make([]any, len(value))
		for i, item := range value {
			next[i] = cloneAny(item)
		}
		return next
	case []string:
		return cloneStrings(value)
	case map[string]string:
		next := make(map[string]string, len(value))
		for key, item := range value {
			next[key] = item
		}
		return next
	default:
		return value
	}
}

func normalizePolicy(next *Config, document WorkspaceDocument) (*Config, error) {
	if next.MaxBounces == 0 {
		next.MaxBounces = 3
	}
	if next.MaxBounces < 1 {
		return nil, fmt.Errorf("max_bounces must be at least 1")
	}
	if next.WorkOrderQueueTimeoutText == "" {
		next.WorkOrderQueueTimeoutText = DefaultWorkOrderQueueTimeoutText
	}
	queueTimeout, err := time.ParseDuration(next.WorkOrderQueueTimeoutText)
	if err != nil || queueTimeout <= 0 {
		return nil, fmt.Errorf("work_order_queue_timeout must be a positive duration")
	}
	next.WorkOrderQueueTimeout = queueTimeout
	if err = next.Recovery.Normalize(); err != nil {
		return nil, err
	}
	if next.Routing.Stages == nil {
		next.Routing.Stages = map[string]StageRoute{}
	}
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		timeout := strings.TrimSpace(document.StageTimeouts[stage])
		if timeout == "" {
			timeout = map[string]string{"spec": "30m", "implement": "4h", "review": "1h", "verify": "1h"}[stage]
		}
		parsed, parseErr := time.ParseDuration(timeout)
		if parseErr != nil || parsed <= 0 {
			return nil, fmt.Errorf("stage_timeouts.%s must be a positive duration", stage)
		}
		route := next.Routing.Stages[stage]
		route.Execution, route.TimeoutText, route.Timeout = ExecutionMCP, timeout, parsed
		next.Routing.Stages[stage] = route
	}
	next.ExecutionSettings, next.PlanningModels = nil, nil
	next.Review = document.Review
	if next.Review.Seats == nil {
		next.Review.Seats = []ReviewSeat{{}}
	}
	// A refusal names the member and never the value (feature-delta-review-rounds
	// DR-1; req-review-gates-evidence AC-4.3, AC-12.1).
	next.LaterRoundReview = document.LaterRoundReview
	if next.LaterRoundReview == "" {
		next.LaterRoundReview = LaterRoundReviewDelta
	}
	if !ValidLaterRoundReview(next.LaterRoundReview) {
		return nil, fmt.Errorf("later_round_review must be full or delta")
	}
	next.RefreshReview = document.RefreshReview
	if next.RefreshReview == "" {
		next.RefreshReview = RefreshReviewDelta
	}
	if !ValidWorkspaceRefreshReview(next.RefreshReview) {
		return nil, fmt.Errorf("refresh_review must be delta or full")
	}
	next.AdvisoryPolishSkipReview = document.AdvisoryPolishSkipReview
	if document.AdvisoryPolishMaxLines < 0 {
		return nil, fmt.Errorf("advisory_polish_max_lines must be at least 1")
	}
	next.AdvisoryPolishMaxLines = document.AdvisoryPolishMaxLines
	if next.AdvisoryPolishMaxLines == 0 {
		next.AdvisoryPolishMaxLines = DefaultAdvisoryPolishMaxLines
	}
	if err = normalizeMonitorConfig(&next.Monitor); err != nil {
		return nil, err
	}
	// A refusal names the field, the index, and the rule, and never the value,
	// because its text reaches API responses (req-security-boundaries REQ-2).
	seen := make(map[string]int, len(next.Repos))
	for i, repo := range next.Repos {
		if strings.TrimSpace(repo.Name) == "" || strings.TrimSpace(repo.URL) == "" {
			return nil, fmt.Errorf("repo %d: name and url are required", i)
		}
		if !safePathSegment(repo.Name) {
			return nil, fmt.Errorf("repo %d: name must use only ASCII letters, digits, '.', '_', or '-' and must not be '.' or '..'", i)
		}
		if first, duplicate := seen[repo.Name]; duplicate {
			return nil, fmt.Errorf("repo %d: name duplicates repo %d", i, first)
		}
		seen[repo.Name] = i
	}
	return next, nil
}

// ParseStoredWorkspaceDocument canonicalizes both the v1.4 document and the
// superseded Phase 4.5 fields accepted by the compatibility members above.
// Legacy harness, setup, default-setup, and executor keys are dropped before
// strict decoding, so such a row loads without validation and is never
// rewritten only because it carries them (DEC-104(1); component-runtime).
func ParseStoredWorkspaceDocument(data []byte, deployment *Config, source string) (*Config, bool, error) {
	document, hadRetired, err := decodeStoredWorkspaceDocument(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", source, err)
	}
	legacy := hadRetired || document.LegacyImage != "" || document.WorkOrderQueueTimeoutText == "" ||
		document.Execution.FirstActivityTimeoutText == "" || document.Review.Seats == nil ||
		document.ExecutionSettings == nil
	for _, repo := range document.Repos {
		legacy = legacy || repo.LegacyImage != "" || len(repo.LegacySecretRefs) != 0 || len(repo.LegacyToolPolicy) != 0
	}
	StoredRepositoryDefaults(document.Repos)
	canonicalData, err := yaml.Marshal(document)
	if err != nil {
		return nil, false, err
	}
	cfg, err := ParseWorkspaceDocument(canonicalData, deployment, source)
	return cfg, legacy, err
}

// DecodeStoredWorkspaceDocument strictly decodes a stored workspace row after
// dropping the legacy budget, harness, setup, default-setup, and executor keys
// an earlier release wrote. The input is never modified (component-runtime;
// component-persistence).
// The execution block's legacy spec_approval resolves into
// default_plan_state, so a workspace read serves only default_plan_state
// (component-runtime invariant 39).
func DecodeStoredWorkspaceDocument(data []byte) (WorkspaceDocument, error) {
	document, _, err := decodeStoredWorkspaceDocument(data)
	if err != nil {
		return document, err
	}
	err = NormalizeDefaultPlanState(&document.Execution)
	return document, err
}

// decodeStoredWorkspaceDocument reports whether the row held a retired key:
// the legacy budget or any execution detail. It logs the removed execution
// detail by name, never a value, and leaves the row itself untouched
// (component-runtime invariants 13 and 15).
func decodeStoredWorkspaceDocument(data []byte) (WorkspaceDocument, bool, error) {
	canonicalData, hadBudget, err := stripLegacyBudgetFields(data)
	if err != nil {
		return WorkspaceDocument{}, false, locatedYAMLError[WorkspaceDocument](data, err)
	}
	stripped, ignored, _, err := stripExecutionDetail(canonicalData, false)
	if err != nil {
		return WorkspaceDocument{}, false, locatedYAMLError[WorkspaceDocument](canonicalData, err)
	}
	logStoredExecutionDetail(ignored)
	canonicalData = DropRetiredPlanApprovalSetting(stripped)
	var document WorkspaceDocument
	if err := decodeKnown(canonicalData, &document); err != nil {
		return WorkspaceDocument{}, false, err
	}
	return document, hadBudget || len(ignored) != 0, nil
}

// storedExecutionDetailLog is the stored-row logging seam. A stored row is
// read on every runtime composition, so each distinct set of removed names
// is logged once per process. Its mutex makes concurrent reads and a test's
// replacement of logf safe.
var storedExecutionDetailLog = struct {
	sync.Mutex
	logf   func(string, ...any)
	logged map[string]bool
}{logf: log.Printf, logged: map[string]bool{}}

// logStoredExecutionDetail names the execution detail removed from a stored
// workspace row. The names are field paths from a fixed vocabulary, so the
// line never carries a stored value (component-runtime invariant 13;
// req-security-boundaries REQ-2).
func logStoredExecutionDetail(ignored []string) {
	if len(ignored) == 0 {
		return
	}
	logStoredNamesOnce("config: stored workspace configuration: ignoring retired execution detail (DEC-132): %s", strings.Join(ignored, ", "))
}

// logStoredNamesOnce logs one line for each distinct set of removed names.
func logStoredNamesOnce(format, names string) {
	storedExecutionDetailLog.Lock()
	defer storedExecutionDetailLog.Unlock()
	if storedExecutionDetailLog.logged[names] {
		return
	}
	storedExecutionDetailLog.logged[names] = true
	if storedExecutionDetailLog.logf != nil {
		storedExecutionDetailLog.logf(format, names)
	}
}

// retiredPlanApprovalSetting is the tier setting that once let a risk rating
// approve a plan. Only a person approves a plan now.
const retiredPlanApprovalSetting = "auto_approve_plan"

// DropRetiredPlanApprovalSetting returns a stored workspace row without the
// retired setting in its tier rows, so the row still loads and a person can
// still save the workspace. A new save and a deployment file never pass
// through here, so both refuse the key by name. The drop is not reported as a
// legacy shape, because that report makes startup rewrite the row. The log
// line holds the fixed setting name and no stored value.
//
// Any other row comes back as the same bytes, one that is not valid YAML
// included. The caller's own decode then answers it as before.
func DropRetiredPlanApprovalSetting(data []byte) []byte {
	var root yaml.Node
	if err := unmarshalYAML(data, &root); err != nil {
		return data
	}
	document := &root
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		document = root.Content[0]
	}
	tiers := mappingValue(mappingValue(document, "risk_policy"), "tiers")
	removed := false
	for _, tier := range riskpolicy.Tiers {
		removed = removeDirectMappingKey(mappingValue(tiers, string(tier)), retiredPlanApprovalSetting) || removed
	}
	if !removed {
		return data
	}
	stripped, err := yaml.Marshal(&root)
	if err != nil {
		return data
	}
	logStoredNamesOnce("config: stored workspace configuration: ignoring retired setting: %s", "risk_policy.tiers.<tier>."+retiredPlanApprovalSetting)
	return stripped
}

// stripLegacyBudgetFields lets an existing v1.5 Postgres workspace document
// boot once and be rewritten in the v1.6 shape. New deployment
// files and API writes still reject budget_usd as an unknown field.
func stripLegacyBudgetFields(data []byte) ([]byte, bool, error) {
	var root yaml.Node
	if err := unmarshalYAML(data, &root); err != nil {
		return nil, false, err
	}
	document := &root
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		document = root.Content[0]
	}
	routing := mappingValue(document, "routing")
	stages := mappingValue(routing, "stages")
	removed := false
	if stages != nil {
		for i := 1; i < len(stages.Content); i += 2 {
			removed = removeDirectMappingKey(stages.Content[i], "budget_usd") || removed
		}
	}
	if !removed {
		return data, false, nil
	}
	canonical, err := yaml.Marshal(&root)
	return canonical, true, err
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func removeDirectMappingKey(node *yaml.Node, key string) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			node.Content = append(node.Content[:i], node.Content[i+2:]...)
			return true
		}
	}
	return false
}

func decodeKnown(data []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	return redactYAMLError(decoder.Decode(target), data, target)
}

// contextualExecutionSettings projects the routes into the execution
// settings shape: the triage route's model, effort, and timeout as the
// control-plane triage and planning defaults, and each agent stage's timeout.
// A spec route without a timeout takes the implement timeout, as before.
func contextualExecutionSettings(routing Routing) *ContextualExecutionSettings {
	triage := routing.Triage
	spec := routing.Stages["spec"]
	implement := routing.Stages["implement"]
	if spec.TimeoutText == "" {
		spec.TimeoutText = implement.TimeoutText
	}
	verify := routing.Stages["verify"]
	review := routing.Stages["review"]
	return &ContextualExecutionSettings{
		ControlPlane: ControlPlaneSettings{
			Triage: ModelTimeoutSettings{Model: triage.Model, Effort: triage.Effort, TimeoutText: triage.TimeoutText},
			Planning: PlanningSettings{
				Model: triage.Model, Effort: triage.Effort, TimeoutText: triage.TimeoutText,
				ExplorationOutputTokens: DefaultPlanningExplorationOutputTokens,
			},
		},
		Verify:         ImplementationSettings{TimeoutText: verify.TimeoutText},
		Spec:           ImplementationSettings{TimeoutText: spec.TimeoutText},
		Implementation: ImplementationSettings{TimeoutText: implement.TimeoutText},
		Review:         ReviewExecutionSettings{Execution: review.Execution, TimeoutText: review.TimeoutText},
	}
}

func stageName(stage string) string {
	if stage == "implement" {
		return "implementation"
	}
	return stage
}

// normalizeDeploymentScalars validates and defaults the settings that the
// client loader and the deployment loader share: pack, bounce and queue
// limits, monitor, planning snapshot, worktree root, database, and the
// execution policy (component-runtime).
func normalizeDeploymentScalars(c *Config, path string) error {
	if c.PackDir != "" {
		c.packDirSet = true
	}
	if c.packDirSet && strings.TrimSpace(c.PackDir) == "" {
		return errors.New("pack_dir override is empty")
	}
	if c.packDirSet && !filepath.IsAbs(c.PackDir) {
		configDir, err := filepath.Abs(filepath.Dir(path))
		if err != nil {
			return err
		}
		c.PackDir = filepath.Join(configDir, c.PackDir)
	}
	if c.MaxBounces == 0 {
		c.MaxBounces = 3
	}
	if c.MaxBounces < 1 {
		return fmt.Errorf("max_bounces must be at least 1")
	}
	if c.WorkOrderQueueTimeoutText == "" {
		c.WorkOrderQueueTimeout = DefaultWorkOrderQueueTimeout
		c.WorkOrderQueueTimeoutText = DefaultWorkOrderQueueTimeoutText
	} else {
		parsed, parseErr := time.ParseDuration(c.WorkOrderQueueTimeoutText)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("work_order_queue_timeout must be a positive duration")
		}
		c.WorkOrderQueueTimeout = parsed
	}
	if err := c.Recovery.Normalize(); err != nil {
		return err
	}
	if err := normalizeMonitorConfig(&c.Monitor); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if c.PlanningSnapshotMaxBytes == 0 {
		c.PlanningSnapshotMaxBytes = 512 << 20
	}
	if c.PlanningSnapshotMaxBytes < 0 {
		return fmt.Errorf("planning_snapshot_max_bytes must be positive")
	}
	if err := c.normalizeWorktreeLocation(home); err != nil {
		return err
	}
	if c.Database.URL == "" {
		c.Database.URL = os.Getenv("CONVEYOR_DATABASE_URL")
	}
	if c.Database.Backend == "" {
		c.Database.Backend = DatabaseForURL(c.Database.URL).Backend
	}
	if c.Database.Backend != "postgres" && c.Database.Backend != "memory" && c.Database.Backend != "singlestore" {
		return fmt.Errorf("database.backend must be %q, %q or %q", "postgres", "memory", "singlestore")
	}
	if (c.Database.Backend == "postgres" || c.Database.Backend == "singlestore") && c.Database.URL == "" {
		return fmt.Errorf("database.url or CONVEYOR_DATABASE_URL is required for %s backend (postgres:// for PostgreSQL; singlestore://, mysql:// or a MySQL DSN for SingleStore)", c.Database.Backend)
	}
	// An absent execution block means the shipped merge-gate default: on
	// (DEC-125(1); component-task-lifecycle). There is no mode axis
	// (DEC-125(2)). A block that carried only the retired evidence key decodes
	// empty and keeps this default (DEC-53). The default plan state is needed
	// whenever neither plan-state key is present (component-runtime
	// invariant 39).
	if c.Execution.mergeDefaultApplies() {
		c.Execution.MergeApproval = true
	}
	if err := NormalizeDefaultPlanState(&c.Execution); err != nil {
		return err
	}
	if c.Execution.DefaultMode != "" && c.Execution.DefaultMode != "auto" && c.Execution.DefaultMode != "manual" {
		return fmt.Errorf("execution.default_mode is deprecated (DEC-125) and must be auto or manual when present")
	}
	// Legacy documents keep their stored value readable, but it is never
	// re-emitted or consulted; normalization drops it.
	c.Execution.DefaultMode = ""
	if c.Execution.VerifyConcurrency == 0 {
		c.Execution.VerifyConcurrency = 1
	}
	if c.Execution.VerifyConcurrency < 1 {
		return fmt.Errorf("execution.verify_concurrency must be at least 1")
	}
	if c.Execution.ImplementConcurrency == 0 {
		c.Execution.ImplementConcurrency = 1
	}
	if c.Execution.ReviewConcurrency == 0 {
		c.Execution.ReviewConcurrency = 1
	}
	if c.Execution.ImplementConcurrency < 1 {
		return fmt.Errorf("execution.implement_concurrency must be at least 1")
	}
	if c.Execution.ReviewConcurrency < 1 {
		return fmt.Errorf("execution.review_concurrency must be at least 1")
	}
	if c.Execution.FirstActivityTimeoutText == "" {
		c.Execution.FirstActivityTimeout = DefaultFirstActivityTimeout
		c.Execution.FirstActivityTimeoutText = DefaultFirstActivityTimeoutText
	} else {
		parsed, parseErr := time.ParseDuration(c.Execution.FirstActivityTimeoutText)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("execution.first_activity_timeout must be a positive duration")
		}
		c.Execution.FirstActivityTimeout = parsed
	}
	return NormalizeProgressReportInterval(&c.Execution)
}

// finishNormalization resolves the control-plane planning settings and
// validates repositories, planning models, and monitor scope. Both loaders
// call it after their routes are settled.
//
// A refusal names the field, the index, and the rule, and never the value,
// because its text reaches conveyor init output and the conveyord startup log
// (req-security-boundaries REQ-2).
func finishNormalization(c *Config, requestedPlanning PlanningSettings) (*Config, error) {
	normalizedSettings := contextualExecutionSettings(c.Routing)
	planning := requestedPlanning
	if planning.Model == "" {
		planning.Model = normalizedSettings.ControlPlane.Triage.Model
	}
	if planning.Effort == "" {
		planning.Effort = normalizedSettings.ControlPlane.Triage.Effort
	}
	if planning.TimeoutText == "" {
		planning.TimeoutText = normalizedSettings.ControlPlane.Triage.TimeoutText
	}
	if planning.ExplorationOutputTokens == 0 {
		planning.ExplorationOutputTokens = DefaultPlanningExplorationOutputTokens
	}
	defaultLineageContextSettings(&planning.Context)
	planning.Model = strings.TrimSpace(planning.Model)
	planning.Effort = strings.TrimSpace(planning.Effort)
	if planning.Model == "" {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.model is required")
	}
	if planning.Effort != "" && !validResponsesEffort(planning.Effort) {
		return nil, errors.New("execution_settings.control_plane.planning.effort must be minimal, low, medium, or high")
	}
	if parsed, parseErr := time.ParseDuration(planning.TimeoutText); parseErr != nil || parsed <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.timeout must be a positive duration")
	}
	if planning.ExplorationOutputTokens <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.exploration_output_tokens must be positive")
	}
	if planning.Context.Depth <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.depth must be positive")
	}
	if planning.Context.Nodes <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.nodes must be positive")
	}
	if planning.Context.RenderableBytes <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.renderable_bytes must be positive")
	}
	if planning.Context.ArtifactRefs <= 0 {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.artifact_refs must be positive")
	}
	if planning.Context.AuthorityNodes < MinServedRequirementAuthorityNodes {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.authority_nodes must be at least %d", MinServedRequirementAuthorityNodes)
	}
	if planning.Context.OperatorReadDepth < 0 || planning.Context.OperatorReadDepth > MaxLineageOperatorReadDepth {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.operator_read_depth must be between 0 and %d", MaxLineageOperatorReadDepth)
	}
	if planning.Context.OperatorReadNodes < 0 || planning.Context.OperatorReadNodes > MaxLineageOperatorReadNodes {
		return nil, fmt.Errorf("execution_settings.control_plane.planning.context.operator_read_nodes must be between 0 and %d", MaxLineageOperatorReadNodes)
	}
	normalizedSettings.ControlPlane.Planning = planning
	c.ExecutionSettings = normalizedSettings
	repoNames := make(map[string]int, len(c.Repos))
	for i := range c.Repos {
		repo := &c.Repos[i]
		if repo.Name == "" || repo.URL == "" {
			return nil, fmt.Errorf("repo %d: name and url are required", i)
		}
		if first, duplicate := repoNames[repo.Name]; duplicate {
			return nil, fmt.Errorf("repo %d: name duplicates repo %d", i, first)
		}
		repoNames[repo.Name] = i
		// Repository names become part of the implicit sibling worktree name,
		// so keep them to the server-generated task ID alphabet (component-runtime).
		if !validRepoName(repo.Name) {
			return nil, fmt.Errorf("repo %d: name must use only ASCII letters, digits, '.', '_', or '-' and must not be '.' or '..'", i)
		}
		if repo.Base == "" {
			repo.Base = "main"
		}
		if repo.Checkout != "" {
			if !filepath.IsAbs(repo.Checkout) {
				return nil, fmt.Errorf("repo %d: checkout must be an absolute path", i)
			}
			repo.Checkout = filepath.Clean(repo.Checkout)
		}
		trusted, err := normalizeTrustedAuthors(repo.TrustedAuthors)
		if err != nil {
			return nil, fmt.Errorf("repo %d: %w", i, err)
		}
		repo.TrustedAuthors = trusted
		repo.LegacyImage = ""
		repo.LegacySecretRefs = nil
		repo.LegacyToolPolicy = nil
	}
	if len(c.PlanningModels) == 0 {
		c.PlanningModels = []string{planning.Model}
	}
	seenPlanningModels := make(map[string]int, len(c.PlanningModels))
	defaultAllowed := false
	for i, model := range c.PlanningModels {
		model = strings.TrimSpace(model)
		if model == "" {
			return nil, fmt.Errorf("planning_models[%d] is required", i)
		}
		if first, duplicate := seenPlanningModels[model]; duplicate {
			return nil, fmt.Errorf("planning_models[%d] duplicates planning_models[%d]", i, first)
		}
		seenPlanningModels[model] = i
		defaultAllowed = defaultAllowed || model == planning.Model
		c.PlanningModels[i] = model
	}
	if !defaultAllowed {
		return nil, errors.New("execution_settings.control_plane.planning.model must be included in planning_models")
	}
	seenMonitorRepo := make(map[string]int, len(c.Monitor.Repositories))
	for i, name := range c.Monitor.Repositories {
		name = strings.TrimSpace(name)
		if _, ok := repoNames[name]; !ok {
			return nil, fmt.Errorf("monitor.repositories[%d] names an unknown repo", i)
		}
		if first, duplicate := seenMonitorRepo[name]; duplicate {
			return nil, fmt.Errorf("monitor.repositories[%d] duplicates monitor.repositories[%d]", i, first)
		}
		seenMonitorRepo[name] = i
		c.Monitor.Repositories[i] = name
	}
	if c.Monitor.Enabled && len(c.Monitor.Repositories) == 0 {
		return nil, fmt.Errorf("monitor.repositories is required when monitor is enabled")
	}
	return c, nil
}

func defaultLineageContextSettings(settings *LineageContextSettings) {
	if settings.Depth == 0 {
		settings.Depth = DefaultLineageContextDepth
	}
	if settings.Nodes == 0 {
		settings.Nodes = DefaultLineageContextNodes
	}
	if settings.RenderableBytes == 0 {
		settings.RenderableBytes = DefaultLineageContextRenderableBytes
	}
	if settings.ArtifactRefs == 0 {
		settings.ArtifactRefs = DefaultLineageContextArtifactRefs
	}
	if settings.AuthorityNodes == 0 {
		settings.AuthorityNodes = DefaultServedRequirementAuthorityNodes
	}
}

func ServedRequirementAuthorityNodes(cfg *Config) int {
	if cfg != nil && cfg.ExecutionSettings != nil {
		if limit := cfg.ExecutionSettings.ControlPlane.Planning.Context.AuthorityNodes; limit > 0 {
			return limit
		}
	}
	return DefaultServedRequirementAuthorityNodes
}

func (c *Config) WorkspaceDocument() WorkspaceDocument {
	reviewSeats := append(make([]ReviewSeat, 0, len(c.Review.Seats)), c.Review.Seats...)
	execution := c.Execution
	if execution.FirstActivityTimeoutText == "" {
		execution.FirstActivityTimeout = DefaultFirstActivityTimeout
		execution.FirstActivityTimeoutText = DefaultFirstActivityTimeoutText
	}
	if strings.TrimSpace(execution.ProgressReportIntervalText) == "" {
		execution.ProgressReportInterval = DefaultProgressReportInterval
		execution.ProgressReportIntervalText = DefaultProgressReportIntervalText
	}
	executionSettings := contextualExecutionSettings(c.Routing)
	if c.ExecutionSettings != nil {
		executionSettings.ControlPlane.Planning = c.ExecutionSettings.ControlPlane.Planning
	}
	document := WorkspaceDocument{
		Workspace: c.Workspace, MaxBounces: c.MaxBounces,
		Recovery:                  c.Recovery,
		WorkOrderQueueTimeoutText: c.WorkOrderQueueTimeoutText,
		ExecutionSettings:         executionSettings,
		Routing:                   Routing{Stages: make(map[string]StageRoute, len(c.Routing.Stages))},
		Review:                    ReviewPanel{Seats: reviewSeats, FailFast: c.Review.FailFast, DistinctModels: c.Review.DistinctModels},
		LaterRoundReview:          c.laterRoundReview(),
		RefreshReview:             c.refreshReview(),
		AdvisoryPolishSkipReview:  c.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:    c.advisoryPolishMaxLines(),
		Execution:                 execution,
		Repos:                     append(make([]Repo, 0, len(c.Repos)), c.Repos...),
		Monitor:                   c.Monitor,
		IssuePublication:          c.IssuePublication,
		DeleteMergedTaskBranch:    c.DeleteMergedTaskBranch,
		AutoCrateBranch:           c.AutoCrateBranch,
		PlanningModels:            append([]string(nil), c.PlanningModels...),
		RiskPolicy:                c.RiskPolicy.Clone(),
	}
	document.StageTimeouts = make(map[string]string, 3)
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		if timeout := c.Routing.Stages[stage].TimeoutText; timeout != "" {
			document.StageTimeouts[stage] = timeout
		}
	}
	document.Monitor.PollInterval = 0
	document.Monitor.StartupWindow = 0
	document.Monitor.MergeDeferralBound = 0
	document.Monitor.Repositories = append(make([]string, 0, len(c.Monitor.Repositories)), c.Monitor.Repositories...)
	for stage, route := range c.Routing.Stages {
		route.Timeout = 0
		document.Routing.Stages[stage] = route
	}
	return document
}

// PolicyDocument is the sole live workspace configuration projection. It
// intentionally contains no setup, harness, model, argv, effort, or routing
// data (req-execution-configuration REQ-7/REQ-8; DEC-56).
func (c *Config) PolicyDocument() WorkspaceDocument {
	document := c.WorkspaceDocument()
	// WorkspaceDocument copies the repositories, so clearing the install
	// opt-in here leaves the source configuration unchanged.
	document.Repos = append([]Repo(nil), document.Repos...)
	StoredRepositoryDefaults(document.Repos)
	document.ExecutionSettings = nil
	document.Routing = Routing{}
	document.PlanningModels = nil
	document.Execution.VerifyConcurrency = 0
	document.Execution.FirstActivityTimeout = 0
	document.Execution.FirstActivityTimeoutText = ""
	return document
}

// FreezePolicy projects the current workspace policy into a task's frozen
// policy contract without retaining execution selection or routing detail.
func (c *Config) FreezePolicy() PolicyContract {
	verifyTimeout := c.Routing.Stages["verify"].TimeoutText
	if verifyTimeout == "" {
		verifyTimeout = "1h"
	}
	policy, ok := c.DefaultPolicy()
	if !ok {
		policy.StageTimeouts.Spec = c.Routing.Stages["spec"].TimeoutText
		policy.StageTimeouts.Implement = c.Routing.Stages["implement"].TimeoutText
		policy.StageTimeouts.Review = c.Routing.Stages["review"].TimeoutText
		policy.Review = c.Review
		policy.RefreshReview = c.refreshReview()
		policy.LaterRoundReview = c.laterRoundReview()
	}
	return PolicyContract{
		VerifyStage: c.Execution.VerifyStage,
		MaxBounces:  c.MaxBounces,
		StageTimeouts: PolicyStageTimeouts{
			Verify:    verifyTimeout,
			Spec:      policy.StageTimeouts.Spec,
			Implement: policy.StageTimeouts.Implement,
			Review:    policy.StageTimeouts.Review,
		},
		// Fail-fast and distinct seat models are workspace review policy.
		Review:                   ReviewPanel{Seats: make([]ReviewSeat, len(policy.Review.Seats)), FailFast: c.Review.FailFast, DistinctModels: c.Review.DistinctModels},
		RefreshReview:            policy.RefreshReview,
		LaterRoundReview:         policy.LaterRoundReview,
		AdvisoryPolishSkipReview: c.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:   c.advisoryPolishMaxLines(),
		Risk:                     policy.Risk,
	}
}

func (c *Config) advisoryPolishMaxLines() int {
	if c.AdvisoryPolishMaxLines <= 0 {
		return DefaultAdvisoryPolishMaxLines
	}
	return c.AdvisoryPolishMaxLines
}

// laterRoundReview is the workspace later-round review scope, delta when the
// value holds none (feature-delta-review-rounds DR-1).
func (c *Config) laterRoundReview() string {
	if c.LaterRoundReview == "" {
		return LaterRoundReviewDelta
	}
	return c.LaterRoundReview
}

// refreshReview is the workspace refresh review scope, delta when the value
// holds none (req-review-gates-evidence AC-4.3).
func (c *Config) refreshReview() string {
	if c.RefreshReview == "" {
		return RefreshReviewDelta
	}
	return c.RefreshReview
}

// frozenWorkspaceRisk returns the workspace risk policy a task freezes at
// intake: an independent copy when its mode is record or enforce, and nil
// otherwise. A configuration value that fails validation freezes nothing;
// ParseWorkspaceDocument refuses such a value before any task reads it
// (req-risk-based-review AC-1.1, AC-1.5).
func (c *Config) frozenWorkspaceRisk() *riskpolicy.Policy {
	policy, err := c.RiskPolicyValue()
	if err != nil {
		return nil
	}
	return frozenRisk(policy)
}

// DefaultPolicy derives the workspace default policy that a planning bundle
// member carries: the composed stage timeouts, the workspace review panel,
// and the workspace refresh and later-round review scopes. It reports false when the value holds neither
// execution settings nor stage routes (component-runtime; component-planning).
func (c *Config) DefaultPolicy() (PolicyContract, bool) {
	settings := c.ExecutionSettings
	if settings == nil && len(c.Routing.Stages) != 0 {
		settings = contextualExecutionSettings(c.Routing)
	}
	if settings == nil {
		return PolicyContract{Risk: c.frozenWorkspaceRisk()}, false
	}
	return PolicyContract{
		StageTimeouts: PolicyStageTimeouts{
			Spec:      settings.Spec.TimeoutText,
			Implement: settings.Implementation.TimeoutText,
			Review:    settings.Review.TimeoutText,
			Verify:    settings.Verify.TimeoutText,
		},
		Review:                   c.Review,
		RefreshReview:            c.refreshReview(),
		LaterRoundReview:         c.laterRoundReview(),
		AdvisoryPolishSkipReview: c.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:   c.advisoryPolishMaxLines(),
		Risk:                     c.frozenWorkspaceRisk(),
	}, true
}

// WithPolicy overlays a task's frozen pipeline policy without replacing the
// deployment's control-plane routes.
func (c *Config) WithPolicy(policy PolicyContract) *Config {
	next := *c
	next.Execution.VerifyStage = policy.VerifyStage
	if policy.MaxBounces > 0 {
		next.MaxBounces = policy.MaxBounces
	}
	next.Routing = Routing{Stages: make(map[string]StageRoute, len(c.Routing.Stages)), Triage: c.Routing.Triage}
	for stage, route := range c.Routing.Stages {
		next.Routing.Stages[stage] = route
	}
	timeouts := map[string]string{
		"verify":    policy.StageTimeouts.Verify,
		"spec":      policy.StageTimeouts.Spec,
		"implement": policy.StageTimeouts.Implement,
		"review":    policy.StageTimeouts.Review,
	}
	for stage, timeout := range timeouts {
		if timeout == "" {
			continue
		}
		route := next.Routing.Stages[stage]
		route.TimeoutText = timeout
		if stage == "verify" {
			route.Execution = ExecutionMCP
		}
		route.Timeout, _ = time.ParseDuration(timeout)
		next.Routing.Stages[stage] = route
	}
	if policy.Review.Seats != nil {
		seats := make([]ReviewSeat, len(policy.Review.Seats))
		copy(seats, c.Review.Seats)
		next.Review = c.Review
		next.Review.Seats = seats
	}
	// The frozen values always win over the workspace's current settings.
	next.Review.FailFast = policy.Review.FailFast
	next.Review.DistinctModels = policy.Review.DistinctModels
	next.AdvisoryPolishSkipReview = policy.AdvisoryPolishSkipReview
	if policy.AdvisoryPolishMaxLines > 0 {
		next.AdvisoryPolishMaxLines = policy.AdvisoryPolishMaxLines
	}
	// The frozen risk policy replaces the workspace's current one, so a later
	// workspace edit never reaches a filed task (req-risk-based-review
	// AC-1.5).
	next.RiskPolicy = nil
	if frozen := frozenRisk(policy.Risk); frozen != nil {
		next.RiskPolicy = riskpolicy.SettingsFor(*frozen)
	}
	return &next
}

func validEffort(effort string) bool {
	return effort == "low" || effort == "medium" || effort == "high"
}

func validResponsesEffort(effort string) bool {
	return effort == "minimal" || validEffort(effort)
}

func MarshalWorkspaceDocument(c *Config) ([]byte, error) {
	document := c.WorkspaceDocument()
	// Client-local execution setup files retain their established shape;
	// stage_timeouts is the server policy projection of the same route data.
	document.StageTimeouts = nil
	data, err := yaml.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("marshal workspace config: %w", err)
	}
	return data, nil
}

// MarshalPolicyDocument is the server persistence boundary. The legacy
// workspace marshal remains available to client-local execution setup files.
func MarshalPolicyDocument(c *Config) ([]byte, error) {
	document := c.PolicyDocument()
	data, err := yaml.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("marshal workspace policy: %w", err)
	}
	return data, nil
}

func (c *Config) Repo(name string) (Repo, bool) {
	for _, repo := range c.Repos {
		if repo.Name == name {
			return repo, true
		}
	}
	return Repo{}, false
}

func (c *Config) RepoNames() []string {
	names := make([]string, len(c.Repos))
	for i, repo := range c.Repos {
		names[i] = repo.Name
	}
	return names
}

func expandDefault(value, home, fallback string) string {
	if value == "" {
		return fallback
	}
	if value == "~" || strings.HasPrefix(value, "~/") {
		return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(value, "~"), "/"))
	}
	return value
}

// DefaultWorktreeRoot returns the suggested root for machine-mode worktree
// locations. It applies only after a user chooses machine mode; an
// unconfigured location is never defaulted (component-runtime).
func DefaultWorktreeRoot(home string) string {
	return filepath.Join(home, ".conveyor", "worktrees")
}

func safePathSegment(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00")
}

func validRepoName(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for i := 0; i < len(value); i++ {
		character := value[i]
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

// Default plan state values (component-runtime invariant 39).
const (
	DefaultPlanStateNeeded      = "needed"
	DefaultPlanStateNotRequired = "not_required"
)

// mergeDefaultApplies keeps the merge gate's shipped default exactly as the
// release before the plan state computed it: the gate turns on only for an
// execution block whose decoded value is the zero value. That release decoded
// spec_approval as a plain boolean, so spec_approval true counted as a set
// field and spec_approval false did not. Each plan-state spelling counts as
// the legacy value it means, so default_plan_state needed counts as
// spec_approval true and default_plan_state not_required as spec_approval
// false, and renaming the key never changes the merge gate (DEC-125(1);
// component-task-lifecycle invariant 18; req-review-gates-evidence REQ-1).
func (e ExecutionPolicy) mergeDefaultApplies() bool {
	if e.SpecApproval != nil && *e.SpecApproval {
		return false
	}
	if strings.TrimSpace(e.DefaultPlanState) == DefaultPlanStateNeeded {
		return false
	}
	probe := e
	probe.DefaultPlanState, probe.SpecApproval = "", nil
	return probe == (ExecutionPolicy{})
}

// NormalizeProgressReportInterval resolves execution.progress_report_interval.
// Absent or empty text is 10m, zero means that no interval applies, and any
// other value must be a duration from 1m to 60m. The text stays as written,
// so an explicit zero stays distinct from an absent value. A refusal names the
// field and never the value (component-runtime invariant 42;
// req-delegated-execution AC-6.2; req-security-boundaries REQ-2).
func NormalizeProgressReportInterval(execution *ExecutionPolicy) error {
	text := strings.TrimSpace(execution.ProgressReportIntervalText)
	if text == "" {
		execution.ProgressReportInterval = DefaultProgressReportInterval
		execution.ProgressReportIntervalText = DefaultProgressReportIntervalText
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil || parsed < 0 || (parsed != 0 && (parsed < MinProgressReportInterval || parsed > MaxProgressReportInterval)) {
		return fmt.Errorf("execution.progress_report_interval must be 0 or a duration from 1m to 60m")
	}
	execution.ProgressReportInterval = parsed
	execution.ProgressReportIntervalText = text
	return nil
}

// ProgressReportIntervalSeconds is the workspace's progress report interval
// in whole seconds, 0 when no interval applies, and the 10-minute default for
// a nil configuration or unresolved text (component-work-orders invariant 67;
// req-delegated-execution AC-6.1).
func ProgressReportIntervalSeconds(cfg *Config) int64 {
	if cfg == nil {
		return int64(DefaultProgressReportInterval / time.Second)
	}
	execution := cfg.Execution
	if err := NormalizeProgressReportInterval(&execution); err != nil {
		return int64(DefaultProgressReportInterval / time.Second)
	}
	return int64(execution.ProgressReportInterval / time.Second)
}

// NormalizeDefaultPlanState resolves execution.default_plan_state: a stated
// value must be not_required or needed, the legacy spec_approval is read only
// when it is absent (true as needed, false as not_required), both keys with
// different meanings are refused, and absent both it is needed. Afterwards
// only default_plan_state remains, so a write stores and every read and
// export serves only it (component-runtime invariant 39; req-task-plan-state
// AC-2.1; DEC-125(6)).
func NormalizeDefaultPlanState(execution *ExecutionPolicy) error {
	state := strings.TrimSpace(execution.DefaultPlanState)
	if state != "" && state != DefaultPlanStateNeeded && state != DefaultPlanStateNotRequired {
		return fmt.Errorf("execution.default_plan_state must be %s or %s", DefaultPlanStateNotRequired, DefaultPlanStateNeeded)
	}
	if execution.SpecApproval != nil {
		alias := DefaultPlanStateNotRequired
		if *execution.SpecApproval {
			alias = DefaultPlanStateNeeded
		}
		if state != "" && state != alias {
			return fmt.Errorf("execution.default_plan_state %s disagrees with the legacy execution.spec_approval %t; send only execution.default_plan_state", state, *execution.SpecApproval)
		}
		state = alias
	}
	if state == "" {
		state = DefaultPlanStateNeeded
	}
	execution.DefaultPlanState, execution.SpecApproval = state, nil
	return nil
}

// maxTrustedAuthors bounds one repository's trusted_authors list.
const maxTrustedAuthors = 1000

// normalizeTrustedAuthors refuses a blank, multi-line, oversized, or
// duplicate user ID in a repository's trusted_authors list and returns the
// list unchanged otherwise (req-risk-based-review REQ-9).
func normalizeTrustedAuthors(list []string) ([]string, error) {
	if len(list) == 0 {
		return nil, nil
	}
	if len(list) > maxTrustedAuthors {
		return nil, fmt.Errorf("trusted_authors holds at most %d user IDs", maxTrustedAuthors)
	}
	seen := make(map[string]int, len(list))
	out := make([]string, 0, len(list))
	for i, userID := range list {
		if strings.TrimSpace(userID) == "" || userID != strings.TrimSpace(userID) || strings.ContainsAny(userID, " \t\r\n") || len(userID) > 191 {
			return nil, fmt.Errorf("trusted_authors[%d] must be one user ID without spaces", i)
		}
		if first, duplicate := seen[userID]; duplicate {
			return nil, fmt.Errorf("trusted_authors[%d] duplicates trusted_authors[%d]", i, first)
		}
		seen[userID] = i
		out = append(out, userID)
	}
	return out, nil
}
