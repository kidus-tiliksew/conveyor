package config

import (
	"fmt"
	"slices"
	"sort"
	"unicode"
	"unicode/utf8"
)

// VerificationAutoGrantAll is the kit list that names every verify-stage kit
// of a repository. It is valid only as the whole list.
const VerificationAutoGrantAll = "*"

// maxVerificationKitIDBytes bounds a kit ID the verification_auto_grant
// setting can name. The manifest parser accepts any nonempty ID, so the
// setting states its own format (component-verification-runner invariant 44).
const maxVerificationKitIDBytes = 128

// VerificationAutoGrants returns the kit IDs the workspace setting names for
// one repository, or nil when it names none.
func (c *Config) VerificationAutoGrants(repository string) []string {
	if c == nil {
		return nil
	}
	return c.VerificationAutoGrant[repository]
}

// VerificationAutoGrantCovers reports whether the workspace setting grants
// the named kit of a repository, by name or by the `*` list.
func (c *Config) VerificationAutoGrantCovers(repository, kitID string) bool {
	kits := c.VerificationAutoGrants(repository)
	if len(kits) == 1 && kits[0] == VerificationAutoGrantAll {
		return true
	}
	return slices.Contains(kits, kitID)
}

// normalizeVerificationAutoGrant validates the verification_auto_grant
// setting against the configured repositories and returns its canonical
// form: duplicate kit IDs removed and each list sorted. An absent or empty
// map normalizes to nil, so a document without the key stays unchanged
// (req-verification-kits REQ-11; component-verification-runner invariant 44).
func normalizeVerificationAutoGrant(setting map[string][]string, repos []Repo) (map[string][]string, error) {
	if len(setting) == 0 {
		return nil, nil
	}
	configured := make(map[string]struct{}, len(repos))
	for _, repo := range repos {
		configured[repo.Name] = struct{}{}
	}
	names := make([]string, 0, len(setting))
	for name := range setting {
		names = append(names, name)
	}
	sort.Strings(names)
	next := make(map[string][]string, len(setting))
	for _, name := range names {
		if _, ok := configured[name]; !ok {
			return nil, fmt.Errorf("verification_auto_grant names repository %q, which no configured repository has", name)
		}
		kits := setting[name]
		if len(kits) == 0 {
			return nil, fmt.Errorf("verification_auto_grant for repository %q must list at least one kit ID", name)
		}
		for _, kit := range kits {
			if kit == VerificationAutoGrantAll {
				continue
			}
			if !validVerificationKitID(kit) {
				return nil, fmt.Errorf("verification_auto_grant for repository %q lists a malformed kit ID %q: use 1 to %d bytes of UTF-8 with no whitespace or control characters", name, kit, maxVerificationKitIDBytes)
			}
		}
		if slices.Contains(kits, VerificationAutoGrantAll) && (len(kits) != 1) {
			return nil, fmt.Errorf("verification_auto_grant for repository %q may use %q only as the whole list", name, VerificationAutoGrantAll)
		}
		canonical := slices.Clone(kits)
		sort.Strings(canonical)
		next[name] = slices.Compact(canonical)
	}
	return next, nil
}

func validVerificationKitID(id string) bool {
	if id == "" || len(id) > maxVerificationKitIDBytes || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func cloneVerificationAutoGrant(source map[string][]string) map[string][]string {
	if source == nil {
		return nil
	}
	next := make(map[string][]string, len(source))
	for name, kits := range source {
		next[name] = cloneStrings(kits)
	}
	return next
}
