package config

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// install_conveyor is a write-time opt-in that is never persisted or emitted
// on a read (req-repository-onboarding AC-3.1; DEC-168(1); component-http-api
// invariant 31).
func TestRepositoryInstallOptInIsWriteTimeOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		enabled bool
	}{
		{name: "omitted", data: `{"name":"repo","url":"https://example.test/repo","base":"main"}`},
		{name: "null", data: `{"name":"repo","url":"https://example.test/repo","base":"main","install_conveyor":null}`},
		{name: "false", data: `{"name":"repo","url":"https://example.test/repo","base":"main","install_conveyor":false}`},
		{name: "true", data: `{"name":"repo","url":"https://example.test/repo","base":"main","install_conveyor":true}`, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var repo Repo
			if err := json.Unmarshal([]byte(tc.data), &repo); err != nil {
				t.Fatal(err)
			}
			if repo.InstallEnabled() != tc.enabled {
				t.Fatalf("InstallEnabled()=%v, want %v", repo.InstallEnabled(), tc.enabled)
			}
			before := repo.InstallConveyor
			cfg := &Config{Workspace: "demo", Repos: []Repo{repo}}
			stored, err := MarshalPolicyDocument(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(stored), "install_conveyor") {
				t.Fatalf("persisted document carries the opt-in:\n%s", stored)
			}
			projected := cfg.PolicyDocument()
			if projected.Repos[0].InstallConveyor != nil {
				t.Fatalf("policy projection kept the opt-in: %+v", projected.Repos[0])
			}
			read, err := json.Marshal(projected)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(read), "install_conveyor") {
				t.Fatalf("policy projection emits the opt-in: %s", read)
			}
			// The projections copy the repositories; the caller's value is unchanged.
			if cfg.Repos[0].InstallConveyor != before || (before != nil && *before != tc.enabled) {
				t.Fatalf("projection mutated its source: %+v", cfg.Repos[0])
			}
		})
	}
	encoded, err := json.Marshal(Repo{Name: "repo"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "install_conveyor") {
		t.Fatalf("a cleared repository emits the opt-in: %s", encoded)
	}
	encoded, err = yaml.Marshal(Repo{Name: "repo"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "install_conveyor") {
		t.Fatalf("a cleared repository serializes the opt-in: %s", encoded)
	}
}

// A stored document that an earlier release wrote with install_conveyor
// decodes cleanly and reads without it, including a legacy true.
func TestRepositoryInstallLegacyStoredDocumentsDecodeAndClear(t *testing.T) {
	for _, value := range []string{"", "    install_conveyor: true\n", "    install_conveyor: false\n"} {
		data := "workspace: demo\nrepos:\n  - name: repo\n    url: https://example.test/repo\n    base: main\n" + value
		document, err := DecodeStoredWorkspaceDocument([]byte(data))
		if err != nil {
			t.Fatalf("decode %q: %v", value, err)
		}
		StoredRepositoryDefaults(document.Repos)
		if document.Repos[0].InstallConveyor != nil {
			t.Fatalf("stored read kept %q: %+v", value, document.Repos[0])
		}
		read, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(read), "install_conveyor") {
			t.Fatalf("stored read emits %q: %s", value, read)
		}
		cfg, _, err := ParseStoredWorkspaceDocument([]byte(data), &Config{Workspace: "demo", Database: Database{Backend: "memory"}}, "legacy")
		if err != nil {
			t.Fatalf("parse stored %q: %v", value, err)
		}
		if cfg.Repos[0].InstallConveyor != nil || cfg.Repos[0].InstallEnabled() {
			t.Fatalf("stored parse kept %q: %+v", value, cfg.Repos[0])
		}
		runtime, err := ParseRuntimeWorkspaceDocument([]byte(data), &Config{Workspace: "demo", Database: Database{Backend: "memory"}}, "legacy")
		if err != nil {
			t.Fatalf("parse runtime %q: %v", value, err)
		}
		if runtime.Repos[0].InstallConveyor != nil {
			t.Fatalf("runtime composition kept %q: %+v", value, runtime.Repos[0])
		}
	}
}
