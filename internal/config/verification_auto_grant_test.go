package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// parseAutoGrantDocument parses the policy projection of validConfig, whose
// only repository is "repo", with the setting stated; a nil setting omits it.
func parseAutoGrantDocument(t *testing.T, setting map[string][]string) (*Config, error) {
	t.Helper()
	base := validConfig()
	normalized, err := normalizeDeployment(base, "test")
	if err != nil {
		t.Fatal(err)
	}
	document := normalized.PolicyDocument()
	document.VerificationAutoGrant = setting
	raw, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return ParseWorkspaceDocument(raw, base, "auto-grant")
}

// component-verification-runner invariant 44: a repository no configured
// entry names, an empty list, a malformed kit ID, and `*` anywhere but as the
// whole list are refused with verification_auto_grant named; a valid setting
// is stored sorted and without duplicates.
func TestVerificationAutoGrantValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setting map[string][]string
		want    map[string][]string
		fail    bool
	}{
		{name: "absent", setting: nil, want: nil},
		{name: "empty map", setting: map[string][]string{}, want: nil},
		{name: "named kits are sorted and deduplicated", setting: map[string][]string{"repo": {"web", "api", "web"}}, want: map[string][]string{"repo": {"api", "web"}}},
		{name: "star alone", setting: map[string][]string{"repo": {"*"}}, want: map[string][]string{"repo": {"*"}}},
		{name: "unicode kit ID", setting: map[string][]string{"repo": {"kit-é"}}, want: map[string][]string{"repo": {"kit-é"}}},
		{name: "longest kit ID", setting: map[string][]string{"repo": {strings.Repeat("k", 128)}}, want: map[string][]string{"repo": {strings.Repeat("k", 128)}}},
		{name: "unconfigured repository", setting: map[string][]string{"other": {"api"}}, fail: true},
		{name: "unconfigured repository named like a field", setting: map[string][]string{"review-tools": {"api"}}, fail: true},
		{name: "empty list", setting: map[string][]string{"repo": {}}, fail: true},
		{name: "null list", setting: map[string][]string{"repo": nil}, fail: true},
		{name: "empty kit ID", setting: map[string][]string{"repo": {""}}, fail: true},
		{name: "kit ID with space", setting: map[string][]string{"repo": {"a b"}}, fail: true},
		{name: "kit ID with tab", setting: map[string][]string{"repo": {"a\tb"}}, fail: true},
		{name: "kit ID with control character", setting: map[string][]string{"repo": {"a\x00b"}}, fail: true},
		{name: "kit ID with no-break space", setting: map[string][]string{"repo": {"a\u00a0b"}}, fail: true},
		{name: "kit ID too long", setting: map[string][]string{"repo": {strings.Repeat("k", 129)}}, fail: true},
		{name: "star with another kit", setting: map[string][]string{"repo": {"*", "api"}}, fail: true},
		{name: "another kit then star", setting: map[string][]string{"repo": {"api", "*"}}, fail: true},
		{name: "star twice", setting: map[string][]string{"repo": {"*", "*"}}, fail: true},
		{name: "one valid and one invalid repository", setting: map[string][]string{"repo": {"api"}, "other": {"api"}}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := parseAutoGrantDocument(t, tc.setting)
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "verification_auto_grant") {
					t.Fatalf("err = %v, want a refusal naming verification_auto_grant", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(parsed.VerificationAutoGrant, tc.want) {
				t.Fatalf("VerificationAutoGrant = %v, want %v", parsed.VerificationAutoGrant, tc.want)
			}
		})
	}
}

// A document with no verification_auto_grant key serves and stores exactly as
// before the setting existed; a valid setting survives the served projection
// and the canonical persisted document, so a dashboard save keeps it.
func TestVerificationAutoGrantProjectionAndPersistence(t *testing.T) {
	absent, err := parseAutoGrantDocument(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	served, err := json.Marshal(absent.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := MarshalPolicyDocument(absent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(served), "verification_auto_grant") || strings.Contains(string(stored), "verification_auto_grant") {
		t.Fatalf("absent setting is written: served %s stored %s", served, stored)
	}

	parsed, err := parseAutoGrantDocument(t, map[string][]string{"repo": {"b", "a"}})
	if err != nil {
		t.Fatal(err)
	}
	served, err = json.Marshal(parsed.PolicyDocument())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(served), `"verification_auto_grant":{"repo":["a","b"]}`) {
		t.Fatalf("policy projection = %s", served)
	}
	stored, err = MarshalPolicyDocument(parsed)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := ParseWorkspaceDocument(stored, validConfig(), "reload")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]string{"repo": {"a", "b"}}; !reflect.DeepEqual(reloaded.VerificationAutoGrant, want) {
		t.Fatalf("reloaded setting = %v, want %v", reloaded.VerificationAutoGrant, want)
	}
}

// The setting is read live at every prepare, so no task policy contract
// carries it (component-verification-runner invariant 44).
func TestPolicyContractCarriesNoVerificationAutoGrant(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(PolicyContract{}), reflect.TypeOf(policyContractJSON{})} {
		for i := range typ.NumField() {
			if name := strings.ToLower(typ.Field(i).Name); strings.Contains(name, "grant") {
				t.Fatalf("%s carries %s", typ.Name(), typ.Field(i).Name)
			}
		}
	}
	parsed, err := parseAutoGrantDocument(t, map[string][]string{"repo": {"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(parsed.FreezePolicy()); err != nil || strings.Contains(string(encoded), "grant") {
		t.Fatalf("frozen policy = %s, err %v", encoded, err)
	}
}

func TestVerificationAutoGrantCovers(t *testing.T) {
	cfg := &Config{VerificationAutoGrant: map[string][]string{"all": {"*"}, "some": {"api"}}}
	for _, tc := range []struct {
		repo, kit string
		want      bool
	}{{"all", "anything", true}, {"some", "api", true}, {"some", "web", false}, {"none", "api", false}} {
		if got := cfg.VerificationAutoGrantCovers(tc.repo, tc.kit); got != tc.want {
			t.Fatalf("covers(%s,%s) = %v, want %v", tc.repo, tc.kit, got, tc.want)
		}
	}
	if (*Config)(nil).VerificationAutoGrantCovers("all", "api") {
		t.Fatal("nil config covers a kit")
	}
}
