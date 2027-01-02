package config

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"gopkg.in/yaml.v3"
)

// preRiskContractJSON is the exact encoding a contract with these values had
// before risk review existed.
const preRiskContractJSON = `{"verify_stage":true,"max_bounces":3,"stage_timeouts":{"implement":"4h","review":"1h","spec":"30m","verify":"47m"},"review":{"seats":[{},{}],"fail_fast":true,"distinct_models":true},"refresh_review":"delta"}`

func riskContract(risk *riskpolicy.Policy) PolicyContract {
	return PolicyContract{
		VerifyStage: true, MaxBounces: 3,
		StageTimeouts: PolicyStageTimeouts{Spec: "30m", Implement: "4h", Review: "1h", Verify: "47m"},
		Review:        ReviewPanel{Seats: make([]ReviewSeat, 2), FailFast: true, DistinctModels: true},
		RefreshReview: RefreshReviewDelta, Risk: risk,
	}
}

// req-risk-based-review AC-1.1: an absent or off risk policy stores the same
// contract bytes as before this change, and a stored row of that shape reads
// back with no risk policy.
func TestRiskPolicyOffKeepsContractBytes(t *testing.T) {
	for name, risk := range map[string]*riskpolicy.Policy{
		"absent": nil,
		"off":    {Mode: riskpolicy.ModeOff, Tiers: riskpolicy.DefaultTable()},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(riskContract(risk))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != preRiskContractJSON {
				t.Fatalf("contract bytes changed:\n got %s\nwant %s", data, preRiskContractJSON)
			}
		})
	}
	var historical PolicyContract
	if err := json.Unmarshal([]byte(preRiskContractJSON), &historical); err != nil {
		t.Fatal(err)
	}
	if historical.Risk != nil || !historical.HasFrozenPolicy() {
		t.Fatalf("historical contract read as %+v", historical)
	}
	var storedOff PolicyContract
	if err := json.Unmarshal([]byte(withRisk(`"risk":{"mode":"off","tiers":{"low":{"agent_reviews":1,"human_approvals":0},"medium":{"agent_reviews":1,"human_approvals":1},"high":{"agent_reviews":2,"human_approvals":2}}}`)), &storedOff); err != nil {
		t.Fatal(err)
	}
	if storedOff.Risk != nil {
		t.Fatalf("a stored off policy decoded as %+v", storedOff.Risk)
	}
	cfg := validConfig()
	if frozen := cfg.FreezePolicy(); frozen.Risk != nil {
		t.Fatalf("a workspace without risk_policy froze %+v", frozen.Risk)
	}
	cfg.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeOff}
	if frozen := cfg.FreezePolicy(); frozen.Risk != nil {
		t.Fatalf("a workspace with mode off froze %+v", frozen.Risk)
	}
}

// AC-1.1: a workspace document without risk_policy marshals exactly as
// before, with no risk_policy key in YAML or JSON.
func TestWorkspaceDocumentWithoutRiskPolicyHasNoKey(t *testing.T) {
	cfg, err := normalizeDeployment(validConfig(), "test")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := MarshalPolicyDocument(cfg)
	if err != nil {
		t.Fatal(err)
	}
	served, err := json.Marshal(cfg.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("risk_policy")) || bytes.Contains(served, []byte("risk_policy")) {
		t.Fatalf("absent risk policy was written:\n%s\n%s", stored, served)
	}
	parsed, err := ParseWorkspaceDocument(stored, validConfig(), "round trip")
	if err != nil {
		t.Fatal(err)
	}
	again, err := MarshalPolicyDocument(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, again) || parsed.RiskPolicy != nil {
		t.Fatalf("round trip changed the stored document:\n%s\n%s", stored, again)
	}
}

// AC-1.2, AC-1.3: saving validates the policy and states the default table
// when none was given; the stored document round-trips the full table.
func TestParseWorkspaceDocumentRiskPolicy(t *testing.T) {
	parse := func(t *testing.T, risk string) (*Config, error) {
		t.Helper()
		cfg, err := normalizeDeployment(validConfig(), "test")
		if err != nil {
			t.Fatal(err)
		}
		document, err := yaml.Marshal(cfg.PolicyDocument())
		if err != nil {
			t.Fatal(err)
		}
		return ParseWorkspaceDocument(append(document, []byte(risk)...), validConfig(), "risk")
	}
	parsed, err := parse(t, "risk_policy:\n  mode: enforce\n")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := parsed.RiskPolicyValue()
	if err != nil || policy == nil || policy.Mode != riskpolicy.ModeEnforce || policy.Tiers != riskpolicy.DefaultTable() {
		t.Fatalf("default table policy=%+v err=%v", policy, err)
	}
	stored, err := MarshalPolicyDocument(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(stored, []byte("risk_policy:")) || !bytes.Contains(stored, []byte("agent_reviews: 2")) {
		t.Fatalf("stored document does not state the table:\n%s", stored)
	}
	reparsed, err := ParseWorkspaceDocument(stored, validConfig(), "stored")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := reparsed.RiskPolicyValue(); again == nil || *again != *policy {
		t.Fatalf("stored policy reparsed as %+v", again)
	}
	explicit, err := parse(t, "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 0}\n    high: {agent_reviews: 3, human_approvals: 1}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := explicit.RiskPolicyValue(); got == nil || got.Tiers.High != (riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 1}) {
		t.Fatalf("explicit table=%+v", got)
	}
	for name, risk := range map[string]string{
		"unknown mode":    "risk_policy:\n  mode: strict\n",
		"incomplete":      "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0}\n",
		"zero agents":     "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 0, human_approvals: 0}\n    medium: {agent_reviews: 1, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"decreasing":      "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 2, human_approvals: 0}\n    medium: {agent_reviews: 1, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"fraction":        "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1.5, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"unknown tier":    "risk_policy:\n  mode: record\n  tiers:\n    critical: {agent_reviews: 1, human_approvals: 0}\n",
		"one point zero":  "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1.0, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"exponent":        "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1e0, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"quoted":          "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: \"1\", human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"hex":             "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 0x1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"octal":           "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 0o1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"human fraction":  "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1.5}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"human quoted":    "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: '1'}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"human exponent":  "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1e0}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"unknown setting": "risk_policy:\n  mode: record\n  trusted: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse(t, risk); err == nil {
				t.Fatalf("invalid risk policy %q was accepted", risk)
			}
		})
	}
}

// AC-1.5; component-runtime invariant 19: an enabled policy freezes by value,
// round-trips through the stored contract, and a later workspace edit leaves
// the frozen policy and the task's projected configuration unchanged.
func TestRiskPolicyFreezesByValue(t *testing.T) {
	agents, humans := 3, 2
	cfg := validConfig()
	cfg.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeEnforce, Tiers: &riskpolicy.SettingsTable{
		Low:    &riskpolicy.SettingsRow{AgentReviews: intPtr(1), HumanApprovals: intPtr(0)},
		Medium: &riskpolicy.SettingsRow{AgentReviews: intPtr(2), HumanApprovals: intPtr(1)},
		High:   &riskpolicy.SettingsRow{AgentReviews: &agents, HumanApprovals: &humans},
	}}
	frozen := cfg.FreezePolicy()
	want := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.Table{
		Low: riskpolicy.Requirement{AgentReviews: 1}, Medium: riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 2},
	}}
	if frozen.Risk == nil || *frozen.Risk != want || !frozen.HasFrozenPolicy() {
		t.Fatalf("frozen risk=%+v", frozen.Risk)
	}
	data, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"risk":{"mode":"enforce","tiers":{"low":{"agent_reviews":1,"human_approvals":0}`)) {
		t.Fatalf("stored contract does not hold the policy: %s", data)
	}
	var restored PolicyContract
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Risk == nil || *restored.Risk != want {
		t.Fatalf("restored risk=%+v", restored.Risk)
	}
	// The workspace edits its policy in place and then replaces it.
	agents, humans = 9, 9
	cfg.RiskPolicy.Mode = riskpolicy.ModeRecord
	if *frozen.Risk != want || *restored.Risk != want {
		t.Fatalf("workspace edit reached the frozen policy: %+v %+v", frozen.Risk, restored.Risk)
	}
	cfg.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeOff}
	projected := cfg.WithPolicy(restored)
	got, err := projected.RiskPolicyValue()
	if err != nil || got == nil || *got != want {
		t.Fatalf("task projection read %+v, %v; want the frozen policy", got, err)
	}
	if legacy, _ := cfg.WithPolicy(PolicyContract{}).RiskPolicyValue(); legacy != nil {
		t.Fatalf("a contract without risk inherited the workspace policy %+v", legacy)
	}
	// Planning bundle members carry the same frozen value.
	cfg.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeRecord}
	member, ok := cfg.DefaultPolicy()
	if !ok || member.Risk == nil || member.Risk.Mode != riskpolicy.ModeRecord || member.Risk.Tiers != riskpolicy.DefaultTable() {
		t.Fatalf("default policy risk=%+v ok=%v", member.Risk, ok)
	}
}

// A stored contract whose risk policy fails validation is refused with the
// fixed shape error rather than read as a weaker policy.
func TestPolicyContractRefusesInvalidStoredRisk(t *testing.T) {
	invalid := withRisk(`"risk":{"mode":"enforce","tiers":{"low":{"agent_reviews":0,"human_approvals":0},"medium":{"agent_reviews":1,"human_approvals":1},"high":{"agent_reviews":2,"human_approvals":2}}}`)
	var decoded PolicyContract
	if err := json.Unmarshal([]byte(invalid), &decoded); err == nil || err.Error() != errPolicyContractShape.Error() {
		t.Fatalf("invalid stored risk err=%v", err)
	}
	// A frozen policy always states its mode, because intake resolves it first.
	// The default that a workspace policy takes therefore never applies here.
	// Each refusal has the same valid table as the record policy that decodes.
	const tiers = `"tiers":{"low":{"agent_reviews":1,"human_approvals":0},"medium":{"agent_reviews":2,"human_approvals":1},"high":{"agent_reviews":3,"human_approvals":2}}`
	for name, member := range map[string]string{
		"missing mode": `"risk":{` + tiers + `}`,
		"empty mode":   `"risk":{"mode":"",` + tiers + `}`,
		"null mode":    `"risk":{"mode":null,` + tiers + `}`,
		"invalid mode": `"risk":{"mode":"strict",` + tiers + `}`,
	} {
		var refused PolicyContract
		if err := json.Unmarshal([]byte(withRisk(member)), &refused); err == nil || err.Error() != errPolicyContractShape.Error() {
			t.Fatalf("frozen policy with %s: err=%v risk=%+v, want the shape refusal", name, err, refused.Risk)
		}
	}
	var valid PolicyContract
	if err := json.Unmarshal([]byte(withRisk(`"risk":{"mode":"record",`+tiers+`}`)), &valid); err != nil {
		t.Fatal(err)
	}
	want := riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.Table{
		Low: riskpolicy.Requirement{AgentReviews: 1}, Medium: riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 2},
	}}
	if valid.Risk == nil || *valid.Risk != want {
		t.Fatalf("frozen record policy decoded as %+v", valid.Risk)
	}
}

func intPtr(v int) *int { return &v }

// withRisk appends a risk member to the pre-risk contract encoding.
func withRisk(member string) string {
	return strings.TrimSuffix(preRiskContractJSON, "}") + "," + member + "}"
}

// A refused risk_policy count names the YAML tag and the expected type and
// never the value (req-security-boundaries REQ-2).
func TestRiskPolicyCountRefusalHoldsNoValue(t *testing.T) {
	cfg, err := normalizeDeployment(validConfig(), "test")
	if err != nil {
		t.Fatal(err)
	}
	document, err := yaml.Marshal(cfg.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"0x7f3a": "cannot unmarshal !!int into riskpolicy.DecimalInt",
		"7.25":   "cannot unmarshal !!float into int",
		`"731"`:  "cannot unmarshal !!str into int",
	} {
		risk := "risk_policy:\n  mode: record\n  tiers:\n    low: {agent_reviews: " + value + ", human_approvals: 0}\n    medium: {agent_reviews: 2, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n"
		_, err := ParseWorkspaceDocument(append(append([]byte{}, document...), []byte(risk)...), validConfig(), "risk")
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), strings.Trim(value, `"`)) {
			t.Fatalf("%s: err=%v, want %q without the value", value, err, want)
		}
	}
}

// customRiskTiers is a complete table in which every count differs from the
// default table's, except the zero that both start from.
const customRiskTiers = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 2}, high: {agent_reviews: 4, human_approvals: 3}}"

// riskModeCase is one way to write risk_policy and what the stored row states
// for it. A nil stored value means that the row has no risk_policy key.
type riskModeCase struct {
	name, yaml string
	stored     map[string]any
	refusal    string
}

func riskModeCases() []riskModeCase {
	table := func(mode string, counts [6]int) map[string]any {
		row := func(agents, humans int) map[string]any {
			return map[string]any{"agent_reviews": agents, "human_approvals": humans}
		}
		return map[string]any{"mode": mode, "tiers": map[string]any{
			"low": row(counts[0], counts[1]), "medium": row(counts[2], counts[3]), "high": row(counts[4], counts[5]),
		}}
	}
	defaults, custom := [6]int{1, 0, 1, 1, 2, 2}, [6]int{2, 0, 3, 2, 4, 3}
	const modeRule = "risk_policy.mode must be off, record, or enforce"
	return []riskModeCase{
		{name: "no key"},
		{name: "null policy", yaml: "risk_policy: null\n"},
		{name: "empty object", yaml: "risk_policy: {}\n", stored: table("record", defaults)},
		{name: "tiers only", yaml: "risk_policy: {tiers: " + customRiskTiers + "}\n", stored: table("record", custom)},
		{name: "empty mode", yaml: "risk_policy: {mode: \"\"}\n", stored: table("record", defaults)},
		{name: "null mode", yaml: "risk_policy: {mode: null}\n", stored: table("record", defaults)},
		{name: "record", yaml: "risk_policy: {mode: record}\n", stored: table("record", defaults)},
		{name: "record with tiers", yaml: "risk_policy: {mode: record, tiers: " + customRiskTiers + "}\n", stored: table("record", custom)},
		{name: "enforce", yaml: "risk_policy: {mode: enforce}\n", stored: table("enforce", defaults)},
		{name: "enforce with tiers", yaml: "risk_policy: {mode: enforce, tiers: " + customRiskTiers + "}\n", stored: table("enforce", custom)},
		{name: "off", yaml: "risk_policy: {mode: \"off\"}\n", stored: table("off", defaults)},
		{name: "off with tiers", yaml: "risk_policy: {mode: \"off\", tiers: " + customRiskTiers + "}\n", stored: table("off", custom)},
		{name: "invalid mode", yaml: "risk_policy: {mode: strict}\n", refusal: modeRule},
		{name: "blank mode", yaml: "risk_policy: {mode: \" \"}\n", refusal: modeRule},
		{name: "incomplete tiers", yaml: "risk_policy: {tiers: {low: {agent_reviews: 1, human_approvals: 0}}}\n", refusal: "risk_policy.tiers.medium is required when a table is stated"},
		{name: "unknown key", yaml: "risk_policy: {mode: record, trusted: true}\n", refusal: "field trusted not found"},
	}
}

// statedRiskPolicy returns the risk_policy node that a YAML document states,
// read as plain data so that no policy code can fill in a missing value.
func statedRiskPolicy(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	node, present := root["risk_policy"]
	if !present {
		return nil
	}
	policy, ok := node.(map[string]any)
	if !ok {
		t.Fatalf("risk_policy is %T, want a mapping", node)
	}
	return policy
}

func requireStatedRiskPolicy(t *testing.T, label string, data []byte, want map[string]any) {
	t.Helper()
	got := statedRiskPolicy(t, data)
	if (got == nil) != (want == nil) || (want != nil && !reflect.DeepEqual(got, want)) {
		t.Fatalf("%s states risk_policy %v, want %v", label, got, want)
	}
}

// Every way to write a workspace risk policy reaches the same result through a
// save and through a stored row. A policy without a mode is record with its full
// table, no policy stays no policy, and an invalid policy is refused.
func TestWorkspaceRiskModePresence(t *testing.T) {
	base, err := normalizeDeployment(validConfig(), "test")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := MarshalPolicyDocument(base)
	if err != nil {
		t.Fatal(err)
	}
	// The deployment states a policy of its own, so a workspace without one
	// shows that it inherits nothing when its document is read.
	deployment := func() *Config {
		cfg := validConfig()
		cfg.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeEnforce}
		return cfg
	}
	for _, tc := range riskModeCases() {
		t.Run(tc.name, func(t *testing.T) {
			row := append(append([]byte{}, plain...), []byte(tc.yaml)...)
			for path, parse := range map[string]func() (*Config, error){
				"save": func() (*Config, error) { return ParseWorkspaceDocument(row, deployment(), "save") },
				"stored row": func() (*Config, error) {
					cfg, _, err := ParseStoredWorkspaceDocument(row, deployment(), "stored row")
					return cfg, err
				},
			} {
				cfg, err := parse()
				if tc.refusal != "" {
					if err == nil || !strings.Contains(err.Error(), tc.refusal) {
						t.Fatalf("%s err=%v, want %q", path, err, tc.refusal)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				stored, err := MarshalPolicyDocument(cfg)
				if err != nil {
					t.Fatal(err)
				}
				requireStatedRiskPolicy(t, path, stored, tc.stored)
				served, err := json.Marshal(cfg.PolicyDocument())
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(served, []byte(`"risk_policy"`)) != (tc.stored != nil) {
					t.Fatalf("%s served document presence differs from the stored row: %s", path, served)
				}
				frozen := cfg.FreezePolicy().Risk
				if rates := tc.stored != nil && tc.stored["mode"] != "off"; (frozen != nil) != rates {
					t.Fatalf("%s froze %+v, want a frozen policy: %t", path, frozen, rates)
				}
				if frozen != nil && string(frozen.Mode) != tc.stored["mode"] {
					t.Fatalf("%s froze mode %q, want %q", path, frozen.Mode, tc.stored["mode"])
				}
			}
		})
	}
}

// Startup rewrites a row that ParseStoredWorkspaceDocument reports as legacy. A
// stated policy with no mode is never reported, also beside another old field,
// so startup stores no mode that a person did not save. Every other row keeps
// the report it had.
func TestStoredRiskPolicyWithoutModeIsNotRewritten(t *testing.T) {
	base, err := normalizeDeployment(validConfig(), "test")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := MarshalPolicyDocument(base)
	if err != nil {
		t.Fatal(err)
	}
	const oldField = "harnesses: [{name: codex}]\n"
	for _, tc := range []struct {
		name, yaml string
		rewrite    bool
	}{
		{"empty object", "risk_policy: {}\n", false},
		{"tiers only", "risk_policy: {tiers: " + customRiskTiers + "}\n", false},
		{"null mode", "risk_policy: {mode: null}\n", false},
		{"empty object beside an old field", oldField + "risk_policy: {}\n", false},
		{"no key", "", true},
		{"null policy", "risk_policy: null\n", true},
		{"record", "risk_policy: {mode: record}\n", true},
		{"no key beside an old field", oldField, true},
		{"record beside an old field", oldField + "risk_policy: {mode: record}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, rewrite, err := ParseStoredWorkspaceDocument(append(append([]byte{}, plain...), []byte(tc.yaml)...), validConfig(), "stored row")
			if err != nil {
				t.Fatal(err)
			}
			if rewrite != tc.rewrite {
				t.Fatalf("rewrite=%t, want %t", rewrite, tc.rewrite)
			}
			if states := strings.Contains(tc.yaml, "risk_policy: {"); states != (cfg.RiskPolicy != nil) || (states && cfg.RiskPolicy.Mode != riskpolicy.ModeRecord) {
				t.Fatalf("row loaded with policy %+v", cfg.RiskPolicy)
			}
		})
	}
}

// A tier's verification scope survives the workspace document, its save, the
// freeze into a task contract, and the stored contract. A table that narrows
// the scope at a higher tier, or names an unknown scope, is refused.
func TestRiskPolicyVerificationScopeRoundTrip(t *testing.T) {
	parse := func(t *testing.T, risk string) (*Config, error) {
		t.Helper()
		cfg, err := normalizeDeployment(validConfig(), "test")
		if err != nil {
			t.Fatal(err)
		}
		document, err := yaml.Marshal(cfg.PolicyDocument())
		if err != nil {
			t.Fatal(err)
		}
		return ParseWorkspaceDocument(append(document, []byte(risk)...), validConfig(), "risk")
	}
	parsed, err := parse(t, "risk_policy:\n  mode: enforce\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0, verification_scope: narrow}\n    medium: {agent_reviews: 1, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2, verification_scope: full}\n")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := parsed.RiskPolicyValue()
	if err != nil || policy.Tiers.Low.VerificationScope != riskpolicy.ScopeNarrow || policy.Tiers.Medium.VerificationScope != "" || policy.Tiers.High.VerificationScope != riskpolicy.ScopeFull {
		t.Fatalf("parsed policy=%+v err=%v", policy, err)
	}
	stored, err := MarshalPolicyDocument(parsed)
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := ParseWorkspaceDocument(stored, validConfig(), "stored")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := reparsed.RiskPolicyValue(); again == nil || *again != *policy {
		t.Fatalf("stored policy reparsed as %+v, want %+v", again, policy)
	}
	frozen := reparsed.FreezePolicy()
	data, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var restored PolicyContract
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Risk == nil || *restored.Risk != *policy {
		t.Fatalf("frozen contract restored %+v, want %+v", restored.Risk, policy)
	}
	for name, risk := range map[string]string{
		"narrower higher tier": "risk_policy:\n  mode: enforce\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0, verification_scope: full}\n    medium: {agent_reviews: 1, human_approvals: 1, verification_scope: standard}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
		"unknown scope":        "risk_policy:\n  mode: enforce\n  tiers:\n    low: {agent_reviews: 1, human_approvals: 0, verification_scope: wide}\n    medium: {agent_reviews: 1, human_approvals: 1}\n    high: {agent_reviews: 2, human_approvals: 2}\n",
	} {
		if _, err := parse(t, risk); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}
