package verification

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
)

// VerificationPermission names an action in an operator-owned environment.
// Grants are admission authority, not a sandbox (component-verification-runner; req-verification-kits REQ-7/AC-7.3).
type VerificationPermission struct {
	Kind    string `json:"kind" yaml:"kind"`
	Binding string `json:"binding" yaml:"binding"`
	Target  string `json:"target,omitempty" yaml:"target,omitempty"`
}

func NormalizeVerificationPermissions(input []VerificationPermission) ([]VerificationPermission, error) {
	if input == nil || len(input) > 400 {
		return nil, fmt.Errorf("permissions: explicit bounded list required")
	}
	out := make([]VerificationPermission, 0, len(input))
	seen := map[VerificationPermission]bool{}
	for i, p := range input {
		// p.Kind is unchecked here and in the default case below, so those
		// refusals name the entry by index (req-security-boundaries REQ-2).
		if !VerificationBindingName(p.Binding) {
			return nil, fmt.Errorf("permission %d: invalid binding", i)
		}
		switch p.Kind {
		case "filesystem_read", "filesystem_write":
			if !filepath.IsAbs(p.Target) || strings.ContainsAny(p.Target, "\x00\r\n") {
				return nil, fmt.Errorf("permission %s: absolute filesystem root required", p.Kind)
			}
			p.Target = filepath.Clean(p.Target)
		case "network":
			u, err := url.Parse(p.Target)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || strings.ContainsAny(u.Host, "*%\\") {
				return nil, fmt.Errorf("permission network: explicit HTTP origin required")
			}
			host := strings.ToLower(u.Hostname())
			if strings.HasSuffix(host, ".") {
				host = strings.TrimSuffix(host, ".")
			}
			port := u.Port()
			if port == "" {
				if u.Scheme == "https" {
					port = "443"
				} else {
					port = "80"
				}
			}
			if _, err := net.LookupPort("tcp", port); err != nil {
				return nil, fmt.Errorf("permission network: invalid port")
			}
			p.Target = u.Scheme + "://" + net.JoinHostPort(host, port)
		case "credential":
			if !VerificationBindingName(p.Target) {
				return nil, fmt.Errorf("permission credential: handle required")
			}
		case "operator_interaction":
			if p.Target != "" {
				return nil, fmt.Errorf("permission operator_interaction: target forbidden")
			}
		case "container_use":
			if !dockerContainerID(p.Target) {
				return nil, fmt.Errorf("permission container_use: docker-id:<64 lowercase hexadecimal> required")
			}
		case "database":
			target, ok := loopbackDatabaseTarget(p.Target)
			if !ok {
				return nil, fmt.Errorf("permission database: postgres:// or mysql:// loopback IP literal with explicit port required")
			}
			p.Target = target
		case "container":
			return nil, fmt.Errorf("permission container: no kind admits a container the exercise creates or removes")
		default:
			return nil, fmt.Errorf("permission %d: unknown action", i)
		}
		if !seen[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Binding != b.Binding {
			return a.Binding < b.Binding
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Target < b.Target
	})
	return out, nil
}

// dockerContainerID accepts only docker-id: followed by a full 64-character
// lowercase hexadecimal container ID (component-verification-runner
// invariant 3). Short IDs, names, and other spellings are refused, never
// canonicalized.
func dockerContainerID(target string) bool {
	id, ok := strings.CutPrefix(target, "docker-id:")
	if !ok || len(id) != 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// loopbackDatabaseTarget returns the canonical postgres:// or mysql:// target
// for a loopback IP literal with an explicit port, refusing user info, a path,
// a query, a fragment, a host name, and a zoned or non-loopback address
// (component-verification-runner invariant 3).
func loopbackDatabaseTarget(target string) (string, bool) {
	if strings.ContainsAny(target, "?#") {
		return "", false
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "mysql") || u.Opaque != "" || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return "", false
	}
	port := u.Port()
	if port == "" || port[0] == '0' || len(port) > 5 {
		return "", false
	}
	n := 0
	for _, c := range port {
		if c < '0' || c > '9' {
			return "", false
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 || n > 65535 {
		return "", false
	}
	return u.Scheme + "://" + net.JoinHostPort(ip.String(), port), true
}

func VerificationBindingName(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return s != "." && s != ".."
}

func VerificationPermissionContains(grant, action VerificationPermission) bool {
	if grant.Kind != action.Kind || grant.Binding != action.Binding {
		return false
	}
	if grant.Kind == "filesystem_read" || grant.Kind == "filesystem_write" {
		rel, err := filepath.Rel(grant.Target, action.Target)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	return grant.Target == action.Target
}

// RequireVerificationPermissions returns the canonical requested subset only
// when both independently supplied authorities cover every action.
func RequireVerificationPermissions(requested, authorized, local []VerificationPermission) ([]VerificationPermission, error) {
	r, err := NormalizeVerificationPermissions(requested)
	if err != nil {
		return nil, err
	}
	a, err := NormalizeVerificationPermissions(authorized)
	if err != nil {
		return nil, err
	}
	l, err := NormalizeVerificationPermissions(local)
	if err != nil {
		return nil, err
	}
	for _, p := range r {
		for i, grants := range [][]VerificationPermission{a, l} {
			allowed := false
			for _, g := range grants {
				if VerificationPermissionContains(g, p) {
					allowed = true
					break
				}
			}
			if !allowed {
				source := "work-order authorization"
				if i == 1 {
					source = "local grant"
				}
				return nil, fmt.Errorf("missing %s for %s binding %s target %s", source, p.Kind, p.Binding, p.Target)
			}
		}
	}
	return r, nil
}

// ActionRequirement is one action slot of a frozen exercise contract. Binding
// is empty where any binding name is accepted; Path is the kit-relative path of
// a filesystem permission. Targets are machine-specific and never declared.
type ActionRequirement struct {
	Kind     string `json:"kind"`
	Binding  string `json:"binding"`
	Path     string `json:"path,omitempty"`
	Required bool   `json:"required"`
}

// ActionRequirements lists the closed action slots ValidateRequestedActions
// enforces, in declaration order. Operator grant surfaces present these slots
// with unresolved targets (component-verification-runner).
func ActionRequirements(e Exercise) []ActionRequirement {
	var out []ActionRequirement
	index := map[ActionRequirement]int{}
	add := func(kind, binding, path string, required bool) {
		key := ActionRequirement{Kind: kind, Binding: binding, Path: path}
		if i, ok := index[key]; ok {
			out[i].Required = required
			return
		}
		index[key] = len(out)
		key.Required = required
		out = append(out, key)
	}
	for _, p := range e.Permissions {
		add(p.Kind, p.TargetBinding, p.Path, true)
	}
	for _, p := range e.Prerequisites {
		if p.Kind == "credential" {
			add("credential", p.EnvironmentBinding, "", true)
		}
		if p.Kind == "operator_interaction" {
			add("operator_interaction", "", "", true)
		}
	}
	if e.Kind == "interactive" || e.Kind == "hybrid" {
		add("operator_interaction", "", "", true)
	}
	for _, input := range e.Inputs {
		if input.Sensitive {
			add("credential", input.Name, "", input.Required)
		}
	}
	return out
}

// ValidateRequestedActions checks the closed action kinds and bindings declared
// by the frozen contract. The host resolves paths and bindings; the server
// independently checks that those actions are covered by the exact grant.
func ValidateRequestedActions(e Exercise, actions []VerificationPermission) error {
	type identity struct{ kind, binding, path string }
	required := map[identity]bool{}
	for _, r := range ActionRequirements(e) {
		required[identity{r.Kind, r.Binding, r.Path}] = r.Required
	}
	matches := func(key identity, a VerificationPermission) bool {
		return actionFillsRequirement(ActionRequirement{Kind: key.kind, Binding: key.binding, Path: key.path}, a)
	}
	for key, needed := range required {
		if !needed {
			continue
		}
		found := false
		for _, a := range actions {
			if matches(key, a) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("missing requested action %s binding %s", key.kind, key.binding)
		}
	}
	for _, a := range actions {
		// Optional UI launch adds interactive admission to a script contract.
		found := a.Kind == "operator_interaction"
		for key := range required {
			if matches(key, a) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("undeclared requested action %s binding %s", a.Kind, a.Binding)
		}
	}
	return nil
}

// actionFillsRequirement reports whether an action fills one contract slot:
// the same kind, the slot's binding when it names one, and for a filesystem
// action the slot's kit-relative path as the target's suffix.
func actionFillsRequirement(r ActionRequirement, a VerificationPermission) bool {
	if a.Kind != r.Kind || (r.Binding != "" && a.Binding != r.Binding) {
		return false
	}
	if r.Kind == "filesystem_read" || r.Kind == "filesystem_write" {
		path := filepath.Clean(r.Path)
		if path != "." && !strings.HasSuffix(a.Target, string(filepath.Separator)+path) {
			return false
		}
	}
	return true
}

// RequireContractCoveredPermissions is RequireVerificationPermissions for a
// grant that covers the contract (an automatic grant). The grant leg passes
// when each requested action fills a slot of the frozen contract's
// ActionRequirements, with the same matching ValidateRequestedActions uses.
// The operator_interaction exception that lets an optional UI launch pass any
// contract does not fill a slot, so a contract that declares no interaction
// slot still needs an operator grant for it. The local leg is unchanged: the
// local record still supplies every target (component-verification-runner
// invariants 4 and 46).
func RequireContractCoveredPermissions(contract Exercise, requested, local []VerificationPermission) ([]VerificationPermission, error) {
	r, err := NormalizeVerificationPermissions(requested)
	if err != nil {
		return nil, err
	}
	l, err := NormalizeVerificationPermissions(local)
	if err != nil {
		return nil, err
	}
	slots := ActionRequirements(contract)
	for _, p := range r {
		covered := false
		for _, slot := range slots {
			if actionFillsRequirement(slot, p) {
				covered = true
				break
			}
		}
		if !covered {
			return nil, fmt.Errorf("missing work-order authorization for %s binding %s target %s", p.Kind, p.Binding, p.Target)
		}
		allowed := false
		for _, g := range l {
			if VerificationPermissionContains(g, p) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, fmt.Errorf("missing local grant for %s binding %s target %s", p.Kind, p.Binding, p.Target)
		}
	}
	return r, nil
}
