package config

import (
	"encoding/json"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"strings"
	"testing"
)

func TestKitPermissionLocalScope(t *testing.T) {
	c := &Config{KitPermissions: []KitPermissionGrant{{Server: "https://factory.test", Workspace: "demo", Repository: "repo", Binding: "api", Actions: []verification.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://API.test/"}}}}}
	got, err := c.KitActions("https://factory.test/", "demo", "repo")
	if err != nil || len(got) != 1 || got[0].Target != "https://api.test:443" {
		t.Fatalf("%+v %v", got, err)
	}
	// A foreign scope, or no record at all, is an empty non-nil list, not an
	// error (DEC-175(3)).
	for _, scope := range [][3]string{{"https://other.test", "demo", "repo"}, {"https://factory.test", "other", "repo"}, {"https://factory.test", "demo", "other"}} {
		got, err := c.KitActions(scope[0], scope[1], scope[2])
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("foreign scope %v: %#v %v", scope, got, err)
		}
	}
	if got, err := (&Config{}).KitActions("https://factory.test", "demo", "repo"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no records: %#v %v", got, err)
	}
	// An invalid record still refuses, even outside the requested scope.
	invalid := &Config{KitPermissions: append(append([]KitPermissionGrant{}, c.KitPermissions...), KitPermissionGrant{Server: "https://factory.test", Workspace: "other", Repository: "repo", Binding: "api", Actions: []verification.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://*.test"}}})}
	if _, err := invalid.KitActions("https://factory.test/", "demo", "repo"); err == nil {
		t.Fatal("invalid record accepted")
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "kit_permissions") || strings.Contains(string(encoded), "API.test") {
		t.Fatal("local grants escaped configuration projection")
	}
	c.KitPermissions[0].Actions[0].Binding = "other"
	if err := c.KitPermissions[0].Validate(); err == nil {
		t.Fatal("cross-binding grant accepted")
	}
}

// case: BC-26, BC-27 (a kit_permissions record accepts container_use and
// database on one binding, and refuses a malformed target or the container kind)
func TestKitPermissionBoundContainerTargets(t *testing.T) {
	id := strings.Repeat("a1", 32)
	grant := func(actions ...verification.VerificationPermission) KitPermissionGrant {
		return KitPermissionGrant{Server: "https://factory.test", Workspace: "demo", Repository: "repo", Binding: "pg", Actions: actions}
	}
	ok := grant(verification.VerificationPermission{Kind: "container_use", Binding: "pg", Target: "docker-id:" + id}, verification.VerificationPermission{Kind: "database", Binding: "pg", Target: "postgres://127.0.0.1:54322"})
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []verification.VerificationPermission{
		{Kind: "container_use", Binding: "pg", Target: "docker-id:" + id[:12]},
		{Kind: "container_use", Binding: "pg", Target: "docker-id:" + strings.ToUpper(id)},
		{Kind: "container_use", Binding: "pg", Target: "docker-id:pg-main"},
		{Kind: "container_use", Binding: "pg", Target: id},
		{Kind: "database", Binding: "pg", Target: "postgres://localhost:5432"},
		{Kind: "database", Binding: "pg", Target: "postgres://127.0.0.1"},
		{Kind: "database", Binding: "pg", Target: "postgres://u:p@127.0.0.1:5432"},
		{Kind: "database", Binding: "pg", Target: "postgres://127.0.0.1:5432/db"},
		{Kind: "database", Binding: "pg", Target: "postgres://10.0.0.5:5432"},
		{Kind: "database", Binding: "pg", Target: "redis://127.0.0.1:6379"},
		{Kind: "database", Binding: "pg", Target: "postgres://127.0.0.1:5432?x=1"},
		{Kind: "container", Binding: "pg", Target: "docker-id:" + id},
	} {
		if err := grant(bad).Validate(); err == nil {
			t.Errorf("malformed %s target %q accepted", bad.Kind, bad.Target)
		}
	}
}
