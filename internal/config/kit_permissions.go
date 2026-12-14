package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// KitPermissionGrant is client-local. It never enters WorkspaceDocument or
// the frozen pipeline policy (component-verification-runner; req-execution-configuration REQ-7/AC-7.1;
// req-verification-kits AC-7.3; component-verification-runner "Local
// kit_permissions").
type KitPermissionGrant struct {
	Server     string                                `yaml:"server" json:"server"`
	Workspace  string                                `yaml:"workspace" json:"workspace"`
	Repository string                                `yaml:"repository" json:"repository"`
	Binding    string                                `yaml:"binding" json:"binding"`
	Actions    []verification.VerificationPermission `yaml:"actions" json:"actions"`
}

func (g KitPermissionGrant) Validate() error {
	u, err := url.Parse(g.Server)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("kit_permissions: explicit server URL required")
	}
	if g.Workspace == "" || g.Repository == "" || !verification.VerificationBindingName(g.Binding) {
		return fmt.Errorf("kit_permissions: workspace, repository and binding required")
	}
	if _, err := verification.NormalizeVerificationPermissions(g.Actions); err != nil {
		return fmt.Errorf("kit_permissions: %w", err)
	}
	for _, a := range g.Actions {
		if a.Binding != g.Binding {
			return fmt.Errorf("kit_permissions: action binding differs from grant binding")
		}
	}
	return nil
}

// KitActions returns the normalized local actions for one server, workspace,
// and repository. Every record is validated first. No matching record is not
// an error: an exercise that declares no external target or credential binding
// needs no kit_permissions record, and the runner refuses an exercise whose
// declared binding finds no local action before any start (DEC-175(3);
// req-verification-kits AC-7.3).
func (c *Config) KitActions(server, workspace, repository string) ([]verification.VerificationPermission, error) {
	out := []verification.VerificationPermission{}
	for _, g := range c.KitPermissions {
		if err := g.Validate(); err != nil {
			return nil, err
		}
		if strings.TrimRight(g.Server, "/") == strings.TrimRight(server, "/") && g.Workspace == workspace && g.Repository == repository {
			out = append(out, g.Actions...)
		}
	}
	normalized, err := verification.NormalizeVerificationPermissions(out)
	if err != nil {
		return nil, fmt.Errorf("kit_permissions: %w", err)
	}
	return normalized, nil
}
