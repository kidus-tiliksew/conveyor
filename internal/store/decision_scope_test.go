package store

import (
	"context"
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// scopeRows is the part of DecisionRows that a link change uses. The embedded
// interface is nil, so any other call fails the test loudly.
type scopeRows struct {
	DecisionRows
	decision core.Decision
	saved    int
	eventErr error
}

func (r *scopeRows) LockDecision(string) (core.Decision, error) {
	return r.decision.WithDefaults(), nil
}
func (r *scopeRows) CheckRequirement(string) error         { return nil }
func (r *scopeRows) SaveDecisionLinks(core.Decision) error { r.saved++; return nil }
func (r *scopeRows) AppendDecisionEvent(string, any) error { return r.eventErr }

// A link change returns the event's failure, so the transaction that holds the
// link write rolls it back with the event. Memory cannot fail to append.
func TestSetDecisionScopeReturnsEventFailure(t *testing.T) {
	person := WithActor(context.Background(), Actor{ID: "user:one", Role: core.ActorUser})
	links := core.DecisionLinks{RequirementIDs: []string{"req-a"}}
	active := core.Decision{ID: "DEC-1", Status: core.DecisionConfirmed}
	failed := errors.New("event log unavailable")
	rows := &scopeRows{decision: active, eventErr: failed}
	if _, err := SetDecisionScope(person, rows, active.ID, links); !errors.Is(err, failed) || rows.saved != 1 {
		t.Fatalf("error=%v saved=%d, want the event failure after one write", err, rows.saved)
	}
	// A refusal writes nothing.
	for name, rows := range map[string]*scopeRows{
		"inactive":  {decision: core.Decision{ID: "DEC-2", Status: core.DecisionProposed}},
		"replaced":  {decision: core.Decision{ID: "DEC-3", Status: core.DecisionConfirmed, SupersededBy: "DEC-4"}},
		"unchanged": {decision: core.Decision{ID: "DEC-5", Status: core.DecisionConfirmed, RequirementIDs: []string{"req-a"}}},
	} {
		_, err := SetDecisionScope(person, rows, rows.decision.ID, links)
		if rows.saved != 0 || (name == "unchanged") != (err == nil) {
			t.Errorf("%s: error=%v saved=%d", name, err, rows.saved)
		}
	}
}

// A link change alters what task context and decision reads serve, so its
// commit drops every memo of the workspace, as an adoption does.
func TestDecisionScopeChangeRaisesWorkspaceNotice(t *testing.T) {
	if !WorkspaceEventRaisesNotice(DecisionScopeUpdatedEvent) || !WorkspaceEventRaisesNotice(DecisionAdoptedEvent) {
		t.Fatal("a decision link change raises no workspace notice")
	}
}
