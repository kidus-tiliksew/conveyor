package storetest

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runFindingLedger(t *testing.T, x Fixture) {
	task, orders := ffRound(t, x, 1, false)
	order := orders[0]
	session := ffClaim(t, x, order)

	// Refuses unknown reopens_finding_id without side effects.
	badReopen := ffDecision(order, "changes_requested", session)
	badReopen.Findings = []core.ReviewFinding{{
		Severity:         core.FindingSeverityP1,
		Problem:          "bad",
		RequestedFix:     "fix",
		ReopensFindingID: "F-99-1-1",
		ReopenEvidence:   "still failing",
	}}
	if err := ffAccept(x, badReopen); err == nil {
		t.Fatal("expected AcceptReviewDecisionCommand with unknown reopens_finding_id to fail")
	}

	// Accept verdict with P1 + P3 findings -> assigns F-1-1-1 and F-1-1-2.
	decision := ffDecision(order, "changes_requested", session)
	decision.Findings = []core.ReviewFinding{
		{
			Severity:     core.FindingSeverityP1,
			Location:     "internal/core/types.go:10",
			ACRef:        "AC-1.1",
			Problem:      "missing check",
			RequestedFix: "add check",
		},
		{
			Severity:     core.FindingSeverityP3,
			Location:     "internal/core/types.go:20",
			Problem:      "minor naming",
			RequestedFix: "rename helper",
		},
	}
	requireOK(t, ffAccept(x, decision))

	entries, err := x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if len(entries) != 2 {
		t.Fatalf("len(entries)=%d, want 2", len(entries))
	}
	if entries[0].FindingID != "F-1-1-1" || entries[1].FindingID != "F-1-1-2" {
		t.Fatalf("finding IDs = [%s, %s], want [F-1-1-1, F-1-1-2]", entries[0].FindingID, entries[1].FindingID)
	}

	plane := taskops.New(x.Backend)

	// Refuses accepted_advisory on P1 finding.
	if err := plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{{
		FindingID: "F-1-1-1",
		Status:    core.FindingDispositionAcceptedAdvisory,
	}}); err == nil {
		t.Fatal("expected accepted_advisory on p1 finding to be refused")
	}

	// Record valid dispositions: disputed on P1, accepted_advisory on P3.
	requireOK(t, plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{
		{
			FindingID: "F-1-1-1",
			Status:    core.FindingDispositionDisputed,
			Rationale: "check already exists upstream",
		},
		{
			FindingID: "F-1-1-2",
			Status:    core.FindingDispositionAcceptedAdvisory,
		},
	}))

	entries, err = x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if entries[0].Status != core.FindingLedgerDisputed || entries[1].Status != core.FindingLedgerResolved {
		t.Fatalf("statuses = [%s, %s], want [disputed, resolved]", entries[0].Status, entries[1].Status)
	}

	// Park task at GateKindFindingDispute and adjudicate F-1-1-1 as overruled + approve.
	currentTask, err := x.Backend.GetTask(x.Context, task.ID)
	requireOK(t, err)
	_, err = plane.Perform(x.Context, currentTask.ID, taskops.Command{
		Kind:      core.TaskOrderClaim,
		NextStage: core.StageImplement,
	})
	requireOK(t, err)
	_, err = plane.Perform(x.Context, currentTask.ID, taskops.Command{
		Kind:      core.TaskGateFindingDispute,
		NextStage: core.StageImplement,
	})
	requireOK(t, err)

	adjudicatedTask, err := plane.AdjudicateFindings(x.Context, task.ID, []core.FindingAdjudication{{
		FindingID:  "F-1-1-1",
		Resolution: core.AdjudicationOverruled,
		Rationale:  "verified upstream check is sufficient",
	}}, true)
	requireOK(t, err)
	if adjudicatedTask.State != core.TaskApproved {
		t.Fatalf("adjudicated task state=%s, want approved", adjudicatedTask.State)
	}
	entries, err = x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if entries[0].Status != core.FindingLedgerOperatorDecided || entries[0].OperatorResolution != string(core.AdjudicationOverruled) {
		t.Fatalf("entry[0] after adjudication = %+v", entries[0])
	}
}
