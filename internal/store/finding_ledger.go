package store

import (
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// AssignFindingIDs assigns deterministic server-side finding IDs
// (F-<round>-<seat>-<n>) to each finding on decision.
func AssignFindingIDs(decision *core.ReviewDecision) {
	if decision == nil || len(decision.Findings) == 0 {
		return
	}
	round := decision.ReviewRound
	if round <= 0 {
		round = 1
	}
	seat := decision.ReviewSeat
	if seat <= 0 {
		seat = 1
	}
	for i := range decision.Findings {
		decision.Findings[i].ID = fmt.Sprintf("F-%d-%d-%d", round, seat, i+1)
	}
}

// ValidateFindingReopens verifies that every reopens_finding_id references an
// existing finding on the task and carries non-empty reopen_evidence.
func ValidateFindingReopens(findings []core.ReviewFinding, existing map[string]core.FindingLedgerEntry) error {
	for _, f := range findings {
		if f.ReopensFindingID == "" {
			continue
		}
		if strings.TrimSpace(f.ReopenEvidence) == "" {
			return Refusef("finding %s: reopen_evidence is required when reopens_finding_id is set", f.ReopensFindingID)
		}
		if _, ok := existing[f.ReopensFindingID]; !ok {
			return Refusef("reopens_finding_id %q does not exist on this task", f.ReopensFindingID)
		}
	}
	return nil
}

// ValidateFindingDispositionsAgainstLedger checks that each disposition names
// an existing finding on the task and does not use accepted_advisory on p1/p2.
func ValidateFindingDispositionsAgainstLedger(dispositions []core.FindingDisposition, existing map[string]core.FindingLedgerEntry) error {
	for _, d := range dispositions {
		entry, ok := existing[d.FindingID]
		if !ok {
			return Refusef("finding_id %q does not exist on this task", d.FindingID)
		}
		if d.Status == core.FindingDispositionAcceptedAdvisory && entry.Severity.IsBlocking() {
			return Refusef("finding %s has severity %s and cannot be dismissed as accepted_advisory", d.FindingID, entry.Severity)
		}
	}
	return nil
}

// LedgerStatusForDisposition maps an implementer disposition status to its
// Finding and Decision Ledger status.
func LedgerStatusForDisposition(status core.FindingDispositionStatus) core.FindingLedgerStatus {
	switch status {
	case core.FindingDispositionFixed, core.FindingDispositionAcceptedAdvisory:
		return core.FindingLedgerResolved
	case core.FindingDispositionWontFix:
		return core.FindingLedgerWontFix
	case core.FindingDispositionDisputed:
		return core.FindingLedgerDisputed
	default:
		return core.FindingLedgerOpen
	}
}

// ValidateAdjudicationTask verifies the task is parked at the finding_dispute gate.
func ValidateAdjudicationTask(task core.Task) error {
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindFindingDispute {
		return Refusef("task %s is not waiting at the finding_dispute gate (state=%s gate=%s)", task.ID, task.State, task.GateKind)
	}
	return nil
}

// HasUnresolvedBlockingFindings reports whether any p1/p2 finding remains open,
// disputed, or upheld by an operator.
func HasUnresolvedBlockingFindings(entries []core.FindingLedgerEntry) bool {
	for _, e := range entries {
		if !e.Severity.IsBlocking() {
			continue
		}
		switch e.Status {
		case core.FindingLedgerOpen, core.FindingLedgerDisputed:
			return true
		case core.FindingLedgerOperatorDecided:
			if e.OperatorResolution == string(core.AdjudicationUpheld) {
				return true
			}
		}
	}
	return false
}

// NormalizeFindingPath strips line/anchor suffixes and leading slashes/dots
// from a finding location or changed path for matching.
func NormalizeFindingPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, "#"); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	return s
}

// MatchFindingLocationToPaths reports whether a finding's location matches any
// changed path in the current review comparison.
func MatchFindingLocationToPaths(location string, changedPaths []string) bool {
	loc := NormalizeFindingPath(location)
	if loc == "" || len(changedPaths) == 0 {
		return false
	}
	for _, p := range changedPaths {
		cp := NormalizeFindingPath(p)
		if cp == "" {
			continue
		}
		if loc == cp || strings.HasSuffix(cp, "/"+loc) || strings.HasSuffix(loc, "/"+cp) {
			return true
		}
	}
	return false
}
