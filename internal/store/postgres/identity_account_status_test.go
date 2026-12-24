package postgres

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	deploymentKindCheck = regexp.MustCompile(`(?s)ADD CONSTRAINT deployment_events_kind_check CHECK \(kind IN \((.*?)\)\) NOT VALID;`)
	quotedKind          = regexp.MustCompile(`'([^']+)'`)
)

// TestAccountStatusKindDelta proves that the account status migration admits
// every deployment event kind that the check before it admits, and exactly the
// two new ones.
func TestAccountStatusKindDelta(t *testing.T) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	var previous, current []string
	for _, name := range names {
		text, err := fs.ReadFile(migrationFiles, name)
		if err != nil {
			t.Fatal(err)
		}
		found := deploymentKindCheck.FindSubmatch(text)
		if found == nil {
			continue
		}
		var kinds []string
		for _, quoted := range quotedKind.FindAllSubmatch(found[1], -1) {
			kinds = append(kinds, string(quoted[1]))
		}
		slices.Sort(kinds)
		if strings.HasSuffix(name, "_account_status_events.sql") {
			current = kinds
			break
		}
		previous = kinds
	}
	if len(previous) == 0 || len(current) == 0 {
		t.Fatalf("found %d kinds before the migration and %d in it", len(previous), len(current))
	}
	want := append(slices.Clone(previous), "identity.account_deactivated", "identity.account_reactivated")
	slices.Sort(want)
	if !slices.Equal(current, want) {
		t.Fatalf("the migration admits %v, want %v", current, want)
	}
}
