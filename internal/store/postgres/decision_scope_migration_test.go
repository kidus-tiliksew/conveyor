package postgres

import (
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDecisionScopeKindDelta proves that the link change migration adds its
// one event kind to the rule before it and keeps every other kind and
// condition. A kind lost here would refuse events that Conveyor writes today.
func TestDecisionScopeKindDelta(t *testing.T) {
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
		if strings.HasSuffix(name, "_decision_scope_updated.sql") {
			if found == nil || !strings.Contains(string(text), "ALTER TABLE events DROP CONSTRAINT IF EXISTS events_scope_check;") {
				t.Fatalf("%s does not replace the event rule before it", name)
			}
			current = string(found[1])
			break
		}
		if found != nil {
			previous = string(found[1])
		}
	}
	if previous == "" || current == "" || strings.Contains(previous, "'"+store.DecisionScopeUpdatedEvent+"'") {
		t.Fatalf("rules before=%t after=%t", previous != "", current != "")
	}
	const adopted = "'" + store.DecisionAdoptedEvent + "',"
	if want := strings.Replace(previous, adopted, adopted+"'"+store.DecisionScopeUpdatedEvent+"',", 1); current != want {
		t.Fatal("the migration changes more of the event rule than the one kind")
	}
}
