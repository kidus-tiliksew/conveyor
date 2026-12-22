package verification

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestKitPermissionLocalCoverage proves that only actions needing a host-local
// target require a local binding, and that a local binding covers an action
// only on equal kind, binding, and target (DEC-175(3);
// component-verification-runner invariants 1 and 3).
func TestKitPermissionLocalCoverage(t *testing.T) {
	root := t.TempDir()
	write := VerificationPermission{Kind: "filesystem_write", Binding: "repo", Target: filepath.Join(root, "output")}
	read := VerificationPermission{Kind: "filesystem_read", Binding: "repo", Target: filepath.Join(root, "input")}
	ui := VerificationPermission{Kind: "operator_interaction", Binding: "repo"}
	api := VerificationPermission{Kind: "network", Binding: "api", Target: "https://api.test:443"}
	key := VerificationPermission{Kind: "credential", Binding: "key", Target: "API_KEY"}
	use := VerificationPermission{Kind: "container_use", Binding: "db", Target: testDockerID}
	db := VerificationPermission{Kind: "database", Binding: "db", Target: "postgres://127.0.0.1:5432"}
	for _, tc := range []struct {
		name             string
		requested, local []VerificationPermission
		want             string
	}{
		{"no actions", []VerificationPermission{}, []VerificationPermission{}, ""},
		{"kit-relative filesystem and interaction need no local record", []VerificationPermission{write, read, ui}, []VerificationPermission{}, ""},
		{"external kinds covered", []VerificationPermission{api, key, use, db}, []VerificationPermission{db, use, key, api}, ""},
		{"extra local records are ignored", []VerificationPermission{write}, []VerificationPermission{api}, ""},
		{"network missing", []VerificationPermission{api}, []VerificationPermission{}, "local binding for network binding api"},
		{"credential missing", []VerificationPermission{key}, []VerificationPermission{api}, "local binding for credential binding key"},
		{"container_use missing", []VerificationPermission{use, db}, []VerificationPermission{db}, "local binding for container_use"},
		{"database missing", []VerificationPermission{use, db}, []VerificationPermission{use}, "local binding for database"},
		// DEC-248: neither the Docker socket nor a Docker address stands in
		// for the binding of a container.
		{"container_use covered by its own record", []VerificationPermission{use}, []VerificationPermission{use}, ""},
		{"Docker socket file for container_use", []VerificationPermission{use}, []VerificationPermission{{Kind: "filesystem_read", Binding: "db", Target: "/var/run/docker.sock"}}, "missing local binding for container_use binding db"},
		{"Docker address for container_use", []VerificationPermission{use}, []VerificationPermission{{Kind: "network", Binding: "db", Target: "http://127.0.0.1:2375"}}, "missing local binding for container_use binding db"},
		{"other origin", []VerificationPermission{api}, []VerificationPermission{{Kind: "network", Binding: "api", Target: "https://other.test"}}, "network"},
		{"other binding", []VerificationPermission{key}, []VerificationPermission{{Kind: "credential", Binding: "other", Target: "API_KEY"}}, "credential"},
		{"other handle", []VerificationPermission{key}, []VerificationPermission{{Kind: "credential", Binding: "key", Target: "OTHER"}}, "credential"},
		{"nil requested list", nil, []VerificationPermission{}, "explicit bounded list"},
		{"nil local list", []VerificationPermission{}, nil, "explicit bounded list"},
		{"unknown kind", []VerificationPermission{{Kind: "shell", Binding: "repo"}}, []VerificationPermission{}, "unknown action"},
		{"malformed local record", []VerificationPermission{write}, []VerificationPermission{{Kind: "network", Binding: "api", Target: "https://*.test"}}, "HTTP origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RequireVerificationPermissions(tc.requested, tc.local)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got == nil || len(got) != len(tc.requested) {
					t.Fatalf("effective = %#v, want the %d requested actions", got, len(tc.requested))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	for _, kind := range []string{"network", "container_use", "database", "credential"} {
		if !VerificationLocalBindingKind(kind) {
			t.Fatalf("%s needs a local binding", kind)
		}
	}
	for _, kind := range []string{"filesystem_read", "filesystem_write", "operator_interaction", ""} {
		if VerificationLocalBindingKind(kind) {
			t.Fatalf("%q needs no local binding", kind)
		}
	}
}

func TestVerificationHostLocalTarget(t *testing.T) {
	for _, tc := range []struct {
		kind, target string
		want         bool
	}{
		{"network", "http://127.0.0.2:8080", true},
		{"network", "http://[::1]:8080", true},
		{"network", "http://localhost:8080", false},
		{"network", "https://192.0.2.1:443", false},
		{"database", "postgres://127.0.0.1:5432", true},
		{"database", "postgres://localhost:5432", false},
		{"container_use", testDockerID, true},
		{"container_use", "docker-id:short", false},
		{"credential", "handle", false},
	} {
		if _, got := VerificationHostLocalResource(tc.kind, tc.target); got != tc.want {
			t.Errorf("%s %s: got %v, want %v", tc.kind, tc.target, got, tc.want)
		}
	}
}

func TestVerificationHostLocalResourceIdentity(t *testing.T) {
	for _, target := range []string{"http://[::1]:8080", "http://[0:0:0:0:0:0:0:1]:8080", "http://[::ffff:127.0.0.1]:8080", "http://127.0.0.2:8080", "https://127.0.0.1:8080", "http://127.0.0.1:08080"} {
		got, ok := VerificationHostLocalResource("network", target)
		if !ok || got != "tcp-loopback:8080" {
			t.Errorf("%s = %q, %v", target, got, ok)
		}
	}
	got, ok := VerificationHostLocalResource("database", "postgres://127.0.0.1:8080")
	if !ok || got != "tcp-loopback:8080" {
		t.Errorf("database = %q, %v", got, ok)
	}
}

func TestKitPermissionCanonicalOriginsAndHandles(t *testing.T) {
	for _, target := range []string{"https://*.example.test", "https://user:secret@example.test", "https://example.test/path", "https://example.test?token=value"} {
		if _, err := NormalizeVerificationPermissions([]VerificationPermission{{Kind: "network", Binding: "api", Target: target}}); err == nil {
			t.Fatalf("accepted %s", target)
		}
	}
	p, err := NormalizeVerificationPermissions([]VerificationPermission{{Kind: "network", Binding: "api", Target: "https://EXAMPLE.test/"}, {Kind: "network", Binding: "api", Target: "https://example.test:443"}})
	if err != nil || len(p) != 1 || p[0].Target != "https://example.test:443" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err = NormalizeVerificationPermissions([]VerificationPermission{{Kind: "credential", Binding: "api", Target: "secret=value"}}); err == nil {
		t.Fatal("accepted credential value")
	}
}

func TestKitPermissionSymlinkEscape(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../outside", "escape/new/file"} {
		if _, err := ResolvePermissionPath(root, path); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	got, err := ResolvePermissionPath(root, "new/file")
	if err != nil || got != filepath.Join(root, "new/file") {
		t.Fatalf("%s %v", got, err)
	}
}

func TestKitRequestedPermissionContract(t *testing.T) {
	e := Exercise{Permissions: []Permission{{Kind: "network", TargetBinding: "api"}}, Prerequisites: []Prerequisite{{Kind: "credential", EnvironmentBinding: "key"}}}
	actions := []VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test"}, {Kind: "credential", Binding: "key", Target: "CONVEYOR_KIT_SECRET_API"}}
	if err := ValidateRequestedActions(e, actions); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]VerificationPermission{actions[:1], actions[1:], append(append([]VerificationPermission{}, actions...), VerificationPermission{Kind: "filesystem_write", Binding: "repo", Target: "/"})} {
		if err := ValidateRequestedActions(e, invalid); err == nil {
			t.Fatal("missing or undeclared action accepted")
		}
	}
}

func TestKitRequestedFilesystemCannotExpandToParent(t *testing.T) {
	e := Exercise{Permissions: []Permission{{Kind: "filesystem_write", Path: "output"}}}
	if err := ValidateRequestedActions(e, []VerificationPermission{{Kind: "filesystem_write", Binding: "repo", Target: "/checkout"}}); err == nil {
		t.Fatal("requested child path expanded to parent")
	}
	if err := ValidateRequestedActions(e, []VerificationPermission{{Kind: "filesystem_write", Binding: "repo", Target: "/checkout/output"}}); err != nil {
		t.Fatal(err)
	}
}

// component-verification-runner: operator surfaces present the same action slots that
// ValidateRequestedActions enforces, with no machine-specific targets.
func TestActionRequirementsMatchValidation(t *testing.T) {
	e := Exercise{Kind: "hybrid", Permissions: []Permission{{Kind: "network", TargetBinding: "api"}, {Kind: "filesystem_write", Path: "out"}}, Prerequisites: []Prerequisite{{ID: "token", Kind: "credential", EnvironmentBinding: "api-token"}}, Inputs: []Input{{Name: "secret", Sensitive: true}, {Name: "plain"}}}
	want := []ActionRequirement{{Kind: "network", Binding: "api", Required: true}, {Kind: "filesystem_write", Path: "out", Required: true}, {Kind: "credential", Binding: "api-token", Required: true}, {Kind: "operator_interaction", Required: true}, {Kind: "credential", Binding: "secret"}}
	if got := ActionRequirements(e); !reflect.DeepEqual(got, want) {
		t.Fatalf("requirements: %+v", got)
	}
	actions := []VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.example.test:443"}, {Kind: "filesystem_write", Binding: "repo", Target: "/kits/out"}, {Kind: "credential", Binding: "api-token", Target: "CONVEYOR_KIT_SECRET_API"}, {Kind: "operator_interaction", Binding: "repo"}}
	if err := ValidateRequestedActions(e, actions); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRequestedActions(e, actions[1:]); err == nil {
		t.Fatal("missing required network action accepted")
	}
}

const testDockerID = "docker-id:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// component-verification-runner invariant 3: the container_use and database
// target grammars, with one named refusal per rule.
func TestKitPermissionBoundTargetsGrammar(t *testing.T) {
	accepted := []struct{ name, kind, target, want string }{
		{"BC-G1 full docker ID", "container_use", testDockerID, testDockerID},
		{"BC-G2 postgres IPv4 loopback", "database", "postgres://127.0.0.1:5432", "postgres://127.0.0.1:5432"},
		{"BC-G3 mysql IPv6 loopback", "database", "mysql://[::1]:3306", "mysql://[::1]:3306"},
		{"BC-G4 any 127/8 address", "database", "postgres://127.0.0.2:5432", "postgres://127.0.0.2:5432"},
		{"BC-G4 IPv4-mapped renders IPv4", "database", "postgres://[::ffff:127.0.0.1]:5432", "postgres://127.0.0.1:5432"},
		{"BC-G4 uppercase scheme canonicalizes", "database", "POSTGRES://127.0.0.1:5432", "postgres://127.0.0.1:5432"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeVerificationPermissions([]VerificationPermission{{Kind: tc.kind, Binding: "db", Target: tc.target}})
			if err != nil || len(got) != 1 || got[0].Target != tc.want {
				t.Fatalf("got %+v %v, want %s", got, err, tc.want)
			}
		})
	}
	const dbMsg = "permission database: postgres:// or mysql:// loopback IP literal with explicit port required"
	const idMsg = "permission container_use: docker-id:<64 lowercase hexadecimal> required"
	refused := []struct{ name, kind, target, want string }{
		{"BC-G5 container action", "container", testDockerID, "permission container: no kind admits a container"},
		{"BC-G6 user info", "database", "postgres://user:secret@127.0.0.1:5432", dbMsg},
		{"BC-G6 user without password", "database", "postgres://user@127.0.0.1:5432", dbMsg},
		{"BC-G7 path", "database", "postgres://127.0.0.1:5432/app", dbMsg},
		{"BC-G7 bare slash", "database", "postgres://127.0.0.1:5432/", dbMsg},
		{"BC-G8 query", "database", "postgres://127.0.0.1:5432?sslmode=disable", dbMsg},
		{"BC-G8 empty query", "database", "postgres://127.0.0.1:5432?", dbMsg},
		{"BC-G9 fragment", "database", "postgres://127.0.0.1:5432#main", dbMsg},
		{"BC-G9 empty fragment", "database", "postgres://127.0.0.1:5432#", dbMsg},
		{"BC-G10 host name localhost", "database", "postgres://localhost:5432", dbMsg},
		{"BC-G11 non-loopback address", "database", "postgres://10.0.0.1:5432", dbMsg},
		{"BC-G11 unspecified address", "database", "mysql://0.0.0.0:3306", dbMsg},
		{"BC-G12 missing port", "database", "postgres://127.0.0.1", dbMsg},
		{"BC-G12 empty port", "database", "postgres://127.0.0.1:", dbMsg},
		{"BC-G13 port zero", "database", "postgres://127.0.0.1:0", dbMsg},
		{"BC-G13 port above 65535", "database", "postgres://127.0.0.1:65536", dbMsg},
		{"BC-G13 leading zero", "database", "postgres://127.0.0.1:05432", dbMsg},
		{"BC-G14 http scheme", "database", "http://127.0.0.1:5432", dbMsg},
		{"BC-G14 postgresql scheme", "database", "postgresql://127.0.0.1:5432", dbMsg},
		{"BC-G14 redis scheme", "database", "redis://127.0.0.1:6379", dbMsg},
		{"BC-G14 opaque form", "database", "postgres:127.0.0.1:5432", dbMsg},
		{"BC-G15 zoned IPv6", "database", "postgres://[::1%25lo]:5432", dbMsg},
		{"BC-G16 63-character ID", "container_use", testDockerID[:len(testDockerID)-1], idMsg},
		{"BC-G16 65-character ID", "container_use", testDockerID + "0", idMsg},
		{"BC-G17 uppercase ID", "container_use", testDockerID[:len("docker-id:")] + strings.ToUpper(testDockerID[len("docker-id:"):]), idMsg},
		{"BC-G17 uppercase hex digit", "container_use", testDockerID[:len(testDockerID)-1] + "F", idMsg},
		{"BC-G18 container name", "container_use", "docker-id:postgres", idMsg},
		{"BC-G18 bare name", "container_use", "postgres", idMsg},
		{"Docker socket path", "container_use", "/var/run/docker.sock", idMsg},
		{"BC-G19 sha256 prefix", "container_use", "sha256:" + testDockerID[len("docker-id:"):], idMsg},
		{"BC-G19 no prefix", "container_use", testDockerID[len("docker-id:"):], idMsg},
		{"BC-G19 empty target", "container_use", "", idMsg},
		{"BC-G19 non-hex character", "container_use", testDockerID[:len(testDockerID)-1] + "g", idMsg},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeVerificationPermissions([]VerificationPermission{{Kind: tc.kind, Binding: "db", Target: tc.target}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v %v, want refusal %q", got, err, tc.want)
			}
		})
	}
}

// BC-C1: a grant of either kind covers only an equal target of the same kind.
func TestKitPermissionBoundTargetsContain(t *testing.T) {
	other := "docker-id:" + strings.Repeat("f", 64)
	grants, err := NormalizeVerificationPermissions([]VerificationPermission{{Kind: "container_use", Binding: "db", Target: testDockerID}, {Kind: "database", Binding: "db", Target: "postgres://127.0.0.1:5432"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		action VerificationPermission
		want   bool
	}{
		{"equal docker ID", VerificationPermission{Kind: "container_use", Binding: "db", Target: testDockerID}, true},
		{"equal database target", VerificationPermission{Kind: "database", Binding: "db", Target: "postgres://127.0.0.1:5432"}, true},
		{"unequal docker ID", VerificationPermission{Kind: "container_use", Binding: "db", Target: other}, false},
		{"unequal database port", VerificationPermission{Kind: "database", Binding: "db", Target: "postgres://127.0.0.1:5433"}, false},
		{"unequal database scheme", VerificationPermission{Kind: "database", Binding: "db", Target: "mysql://127.0.0.1:5432"}, false},
		{"database grant never covers container_use", VerificationPermission{Kind: "container_use", Binding: "db", Target: "postgres://127.0.0.1:5432"}, false},
		{"container_use grant never covers database", VerificationPermission{Kind: "database", Binding: "db", Target: testDockerID}, false},
		{"other binding", VerificationPermission{Kind: "container_use", Binding: "cache", Target: testDockerID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := false
			for _, g := range grants {
				got = got || VerificationPermissionContains(g, tc.action)
			}
			if got != tc.want {
				t.Fatalf("covered = %v, want %v", got, tc.want)
			}
			_, err := RequireVerificationPermissions([]VerificationPermission{tc.action}, grants)
			if (err == nil) != tc.want {
				t.Fatalf("require err = %v, want covered %v", err, tc.want)
			}
		})
	}
}

// BC-S1 (step 4 of the task): container_use and database on one binding are
// two required slots, and an action of one kind never fills the other's slot.
func TestActionRequirementsBoundContainerSlots(t *testing.T) {
	e := Exercise{Kind: "script", Permissions: []Permission{{Kind: "container_use", TargetBinding: "db"}, {Kind: "database", TargetBinding: "db"}}}
	want := []ActionRequirement{{Kind: "container_use", Binding: "db", Required: true}, {Kind: "database", Binding: "db", Required: true}}
	if got := ActionRequirements(e); !reflect.DeepEqual(got, want) {
		t.Fatalf("requirements: %+v", got)
	}
	use := VerificationPermission{Kind: "container_use", Binding: "db", Target: testDockerID}
	db := VerificationPermission{Kind: "database", Binding: "db", Target: "postgres://127.0.0.1:5432"}
	if err := ValidateRequestedActions(e, []VerificationPermission{use, db}); err != nil {
		t.Fatalf("pair refused: %v", err)
	}
	for name, actions := range map[string][]VerificationPermission{
		"missing database":                     {use},
		"missing container_use":                {db},
		"container_use twice without database": {use, {Kind: "container_use", Binding: "db", Target: "docker-id:" + strings.Repeat("e", 64)}},
		"database on another binding":          {use, {Kind: "database", Binding: "cache", Target: db.Target}},
	} {
		if err := ValidateRequestedActions(e, actions); err == nil {
			t.Fatalf("%s: accepted %+v", name, actions)
		}
	}
}
