package workorder

import (
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func TestVerificationCriteriaReadsTheFrozenStatements(t *testing.T) {
	statement := func(id string, criteria ...string) core.RequirementStatement {
		s := core.RequirementStatement{ID: id}
		for _, criterion := range criteria {
			s.AcceptanceCriteria = append(s.AcceptanceCriteria, core.AcceptanceCriterion{ID: criterion})
		}
		return s
	}
	got := verificationCriteria([]core.ServedRequirementContext{
		{ID: "req-a", Version: 3, Statements: []core.RequirementStatement{statement("REQ-1", "AC-1.1", "AC-1.1"), statement("REQ-2", "", "note", "AC-2.4")}},
		{ID: "req-b", Version: 1, Statements: []core.RequirementStatement{statement("REQ-1", "AC-1.1")}},
		{ID: "req-c", Version: 9},
	})
	pin := func(document string, version int, id string) verification.Pin {
		return verification.Pin{Kind: verification.PinAcceptanceCriterion, DocumentID: document, Version: version, AcceptanceCriterionID: id}
	}
	if want := []verification.Pin{pin("req-a", 3, "AC-1.1"), pin("req-a", 3, "AC-2.4"), pin("req-b", 1, "AC-1.1")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("criteria %+v, want %+v", got, want)
	}
}
