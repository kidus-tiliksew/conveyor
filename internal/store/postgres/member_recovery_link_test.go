package postgres

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// eventsScopeCheck matches the rule for events without a task, from its kinds
// to the end of the statement.
var eventsScopeCheck = regexp.MustCompile(`(?s)ALTER TABLE events ADD CONSTRAINT events_scope_check CHECK \((.*?)\) NOT VALID;`)

// TestMemberRecoveryKindDelta proves that the recovery link migration changes
// the event rule before it by exactly one admitted kind. A kind lost here
// would refuse events that Conveyor writes today.
func TestMemberRecoveryKindDelta(t *testing.T) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	var previous, current string
	for _, name := range names {
		text, err := fs.ReadFile(migrationFiles, name)
		if err != nil {
			t.Fatal(err)
		}
		found := eventsScopeCheck.FindSubmatch(text)
		if strings.HasSuffix(name, "_member_recovery_link.sql") {
			if found == nil {
				t.Fatalf("%s defines no event rule", name)
			}
			if !strings.Contains(string(text), "ALTER TABLE events DROP CONSTRAINT IF EXISTS events_scope_check;") {
				t.Fatalf("%s does not replace the rule before it", name)
			}
			current = string(found[1])
			break
		}
		if found != nil {
			previous = string(found[1])
		}
	}
	kinds := func(rule string) []string {
		var out []string
		for _, quoted := range quotedKind.FindAllStringSubmatch(rule, -1) {
			out = append(out, quoted[1])
		}
		slices.Sort(out)
		return out
	}
	earlier := kinds(previous)
	if !slices.Contains(earlier, "workspace.invitation_resent") || slices.Contains(earlier, store.EventMemberRecoveryLinkSent) {
		t.Fatalf("the rule before the migration admits %v", earlier)
	}
	want := append(slices.Clone(earlier), store.EventMemberRecoveryLinkSent)
	slices.Sort(want)
	if got := kinds(current); !slices.Equal(got, want) {
		t.Fatalf("the migration admits %v, want %v", got, want)
	}
	// The conditions around the kinds stay as they were.
	if strings.Replace(current, "'"+store.EventMemberRecoveryLinkSent+"',", "", 1) != previous {
		t.Fatal("the migration changes more of the event rule than the one kind")
	}
}

// TestMemberRecoveryStorableID proves which user IDs never reach a query,
// because PostgreSQL would answer them with an error instead of no row.
func TestMemberRecoveryStorableID(t *testing.T) {
	for id, want := range map[string]bool{"usr_member": true, "": true, "usr é": true, "usr_member\x00": false, "\x00": false, "usr_\xff": false} {
		if got := store.StorableID(id); got != want {
			t.Errorf("a database can hold %q: %v, want %v", id, got, want)
		}
	}
}
